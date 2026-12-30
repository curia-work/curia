import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { StreamView } from '../src/components/StreamView';
import { t, useI18nStore } from '../src/i18n';
import { sessionCacheKey, useWorkbenchStore } from '../src/store/workbenchStore';
import type { SessionSummary, Turn } from '../src/types/protocol';
import {
  buildToolGroupHeaderSummary,
  normalizeToolCallStatus,
  redactSensitiveText,
  resolveToolCallDisplay,
} from '../src/utils/toolCallPreview';

function makeSession(overrides: Partial<SessionSummary> = {}): SessionSummary {
  return {
    name: 'secretary',
    role: 'secretary',
    engine: 'agy',
    model: 'Gemini Neon (High)',
    status: 'running',
    dir: '/home/dev/github/curia',
    repo_name: 'curia',
    has_pty: true,
    ...overrides,
  };
}

describe('Tool call preview cards (purpose + concise command/path + live running state)', () => {
  beforeEach(() => {
    useI18nStore.getState().setLocale('zh-CN');
    useWorkbenchStore.setState({
      selectedServerId: 'srv-tool',
      activeSessionName: 'secretary',
      servers: {
        'srv-tool': {
          profile: {
            id: 'srv-tool',
            name: 'Local',
            kind: 'local',
            url: 'http://127.0.0.1:17830',
          },
          connectionStatus: 'connected',
          state: {
            server: {
              server_id: 'srv-tool',
              hostname: 'dev',
              platform: 'linux',
              version: '1.0.0',
              home: '/home/dev/.curia',
              daemon_url: 'http://127.0.0.1:17830',
            },
            sessions: [makeSession()],
            decisions: [],
            todos: [],
            reminders: [],
            updated_at: '2026-12-30T10:00:00Z',
          },
        },
      },
      turnsCache: {},
      pendingReplyBySession: {},
      pendingOutgoingBySession: {},
      localContextCardsBySession: {},
    });
  });

  afterEach(() => {
    useI18nStore.getState().setLocale('zh-CN');
  });

  it('renders purpose and concise command/short path for both running and completed tools, normalizing uppercase Go statuses', () => {
    const turns: Turn[] = [
      {
        turn_id: 'a-tools-1',
        role: 'assistant',
        timestamp: '2026-12-30T10:01:00Z',
        blocks: [
          {
            block_index: 0,
            type: 'tool_group',
            raw_markdown: '[3 tool calls]',
            tool_calls: [
              {
                id: 'tc-1',
                name: 'run_command',
                purpose: '检查仓库状态',
                summary: '检查仓库状态',
                command: 'git status -sb',
                detail: 'git status -sb',
                status: 'DONE',
                result_preview: '## main...origin/main',
              },
              {
                id: 'tc-2',
                name: 'write_file',
                purpose: 'Write file',
                command: 'components/StreamView.tsx',
                target_path: '/home/dev/github/curia/desktop/src/components/StreamView.tsx',
                status: 'DONE',
              },
              {
                id: 'tc-3',
                name: 'run_command',
                purpose: '跑后端竞态单测',
                command: 'go test -race ./internal/...',
                status: 'RUNNING',
              },
            ],
          },
        ],
      },
    ];

    render(
      <StreamView serverId="srv-tool" sessionName="secretary" turns={turns} />,
    );

    const group = screen.getByTestId('tool-group-block');
    expect(group).toHaveClass('is-running');

    // Collapsed header spotlights the active running action instead of repeating `run_command · run_command`
    const headerSummary = within(group).getByTestId('tool-group-header-summary');
    expect(headerSummary.textContent).toContain('跑后端竞态单测');
    expect(headerSummary.textContent).not.toMatch(/run_command\s*·\s*run_command/);

    // Expand group and verify each row
    fireEvent.click(within(group).getByRole('button', { name: /执行工具（3 项）/ }));

    const items = within(group).getAllByTestId('tool-call-item');
    expect(items).toHaveLength(3);

    // Row 0: DONE uppercase normalized to 'done', shows bold purpose + mono command + Go result_preview
    expect(items[0]).toHaveAttribute('data-tool-status', 'done');
    expect(within(items[0]).getByTestId('tool-call-purpose')).toHaveTextContent('检查仓库状态');
    expect(within(items[0]).getByTestId('tool-call-command')).toHaveTextContent('git status -sb');
    expect(within(items[0]).getByText('## main...origin/main')).toBeInTheDocument();

    // Row 1: Canonical backend 'Write file' localized in zh-CN to '写入文件', short path shown, full path in tooltip
    expect(items[1]).toHaveAttribute('data-tool-status', 'done');
    expect(within(items[1]).getByTestId('tool-call-purpose')).toHaveTextContent('写入文件');
    const pathEl = within(items[1]).getByTestId('tool-call-command');
    expect(pathEl).toHaveTextContent('components/StreamView.tsx');
    expect(pathEl).toHaveAttribute(
      'title',
      '/home/dev/github/curia/desktop/src/components/StreamView.tsx',
    );

    // Row 2: RUNNING uppercase normalized to 'running', immediately renders purpose + command while spinning
    expect(items[2]).toHaveAttribute('data-tool-status', 'running');
    expect(within(items[2]).getByTestId('tool-call-purpose')).toHaveTextContent('跑后端竞态单测');
    expect(within(items[2]).getByTestId('tool-call-command')).toHaveTextContent(
      'go test -race ./internal/...',
    );
  });

  it('never repeats bare run_command in collapsed header and deduplicates bare-name fallback counts', () => {
    const bareTurns: Turn[] = [
      {
        turn_id: 'a-bare-1',
        role: 'assistant',
        timestamp: '2026-12-30T10:02:00Z',
        blocks: [
          {
            block_index: 0,
            type: 'tool_group',
            raw_markdown: '',
            tool_calls: [
              { id: '1', name: 'run_command', status: 'DONE' },
              { id: '2', name: 'run_command', status: 'DONE' },
              { id: '3', name: 'run_command', status: 'DONE' },
              { id: '4', name: 'write_file', status: 'DONE' },
            ],
          },
        ],
      },
    ];

    render(
      <StreamView serverId="srv-tool" sessionName="secretary" turns={bareTurns} />,
    );

    const headerSummary = screen.getByTestId('tool-group-header-summary');
    expect(headerSummary.textContent).toBe('执行命令 ×3 · 写入文件');
    expect(headerSummary.textContent).not.toContain('run_command · run_command');
  });

  it('truncates overlong commands, redacts credentials, and expands full sanitized detail on click', () => {
    const veryLongCmd =
      "curl -H 'Authorization: Bearer secret_abc_123456' https://example.com/api?TOKEN=my_tok_999 && " +
      'echo ' +
      'x'.repeat(160);

    const turns: Turn[] = [
      {
        turn_id: 'a-long-1',
        role: 'assistant',
        timestamp: '2026-12-30T10:03:00Z',
        blocks: [
          {
            block_index: 0,
            type: 'tool_group',
            raw_markdown: '',
            tool_calls: [
              {
                id: 'tc-long',
                name: 'run_command',
                args: {
                  toolSummary: '拉取接口状态',
                  CommandLine: veryLongCmd,
                },
                status: 'DONE',
              },
              {
                id: 'tc-fallback',
                name: 'custom_mcp_tool',
                status: 'ERROR',
                is_error: true,
              },
            ],
          },
        ],
      },
    ];

    render(
      <StreamView serverId="srv-tool" sessionName="secretary" turns={turns} />,
    );

    fireEvent.click(screen.getByRole('button', { name: /执行工具（2 项）/ }));

    const items = screen.getAllByTestId('tool-call-item');
    const cmdBtn = within(items[0]).getByTestId('tool-call-command');
    expect(cmdBtn.textContent?.endsWith('…')).toBe(true);
    expect(cmdBtn.textContent).not.toContain('secret_abc_123456');
    expect(cmdBtn.textContent).not.toContain('my_tok_999');
    expect(cmdBtn.textContent).toContain('[REDACTED]');

    // Clicking the truncated command button expands full redacted command inline
    expect(within(items[0]).queryByTestId('tool-call-full-detail')).not.toBeInTheDocument();
    fireEvent.click(cmdBtn);
    const fullBox = within(items[0]).getByTestId('tool-call-full-detail');
    expect(fullBox.textContent).toContain('[REDACTED]');
    expect(fullBox.textContent).toContain('x'.repeat(100));
    expect(fullBox.textContent).not.toContain('secret_abc_123456');

    // Graceful fallback for unknown error tool
    expect(items[1]).toHaveAttribute('data-tool-status', 'error');
    expect(within(items[1]).getByTestId('tool-call-purpose')).toHaveTextContent('custom_mcp_tool');
  });

  it('renders live-streaming agy tool calls via WS live_stream.updated and clears them when idle', () => {
    const key = sessionCacheKey('srv-tool', 'secretary');
    useWorkbenchStore.setState({
      turnsCache: {
        [key]: {
          session: 'secretary',
          engine: 'agy',
          turns: [],
          tui_state: { status: 'tool_running' },
          live_stream_text: '',
          live_stream_tools: [],
        },
      },
    });

    render(<StreamView serverId="srv-tool" sessionName="secretary" turns={[]} />);

    act(() => {
      useWorkbenchStore.getState().handleWsEvent('srv-tool', {
        type: 'live_stream.updated',
        session: 'secretary',
        payload: {
          session: 'secretary',
          live_stream_text: '',
          live_stream_tools: [
            {
              id: 'live-tc-0',
              name: 'run_command',
              purpose: '运行构建检查',
              command: 'go vet ./...',
              detail: 'go vet ./...',
              status: 'RUNNING',
            },
          ],
          live_stream_updated_at: '2026-12-30T10:04:00Z',
          tui_state: { status: 'tool_running' },
        },
      });
    });

    const liveTools = screen.getByTestId('live-stream-tools');
    expect(liveTools).toHaveTextContent('运行构建检查');
    expect(liveTools).toHaveTextContent('go vet ./...');

    // When session transitions back to idle, live preview tool card clears immediately
    act(() => {
      useWorkbenchStore.getState().handleWsEvent('srv-tool', {
        type: 'live_stream.updated',
        session: 'secretary',
        payload: {
          session: 'secretary',
          live_stream_text: '',
          live_stream_tools: [],
          live_stream_updated_at: '',
          tui_state: { status: 'idle' },
        },
      });
    });

    expect(screen.queryByTestId('live-stream-tools')).not.toBeInTheDocument();
  });

  it('localizes canonical tool action labels across zh-CN, en, fr, and ru without hardcoded English', () => {
    const tc = {
      id: 'tc-read',
      name: 'read_file',
      purpose: 'Read file',
      command: 'daemon/live_stream.go',
      status: 'DONE',
    };

    const expectations: Array<{ locale: 'zh-CN' | 'en' | 'fr' | 'ru'; purpose: string }> = [
      { locale: 'zh-CN', purpose: '读取文件' },
      { locale: 'en', purpose: 'Read file' },
      { locale: 'fr', purpose: 'Lire le fichier' },
      { locale: 'ru', purpose: 'Чтение файла' },
    ];

    for (const { locale, purpose } of expectations) {
      useI18nStore.getState().setLocale(locale);
      const resolved = resolveToolCallDisplay(tc, t);
      expect(resolved.purpose, `locale ${locale}`).toBe(purpose);
      expect(resolved.detail).toBe('daemon/live_stream.go');
    }

    expect(normalizeToolCallStatus({ name: 'run_command', status: 'RUNNING' })).toBe('running');
    expect(normalizeToolCallStatus({ name: 'run_command', status: 'DONE' })).toBe('done');
    expect(normalizeToolCallStatus({ name: 'run_command', status: 'ERROR' })).toBe('error');
    expect(redactSensitiveText('API_KEY=abc1234567890 echo hi')).toBe('API_KEY=[REDACTED] echo hi');

    useI18nStore.getState().setLocale('en');
    const hdr = buildToolGroupHeaderSummary(
      [
        { name: 'run_command', purpose: 'Check git status', command: 'git status', status: 'DONE' },
        { name: 'edit_file', purpose: 'Edit file', command: 'src/App.tsx', status: 'DONE' },
      ],
      t,
    );
    expect(hdr.text).toBe('Check git status · Edit file src/App.tsx');
  });
});
