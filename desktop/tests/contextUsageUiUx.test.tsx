import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../src/App';
import type { DaemonClient } from '../src/api/client';
import { ComposerBar } from '../src/components/ComposerBar';
import { useI18nStore } from '../src/i18n';
import { useReviewStore } from '../src/review/reviewStore';
import {
  DEFAULT_VOICE_SETTINGS_PUBLIC,
  isLocalContextSlashCommand,
  sessionCacheKey,
  setDaemonClientForTest,
  useWorkbenchStore,
} from '../src/store/workbenchStore';
import type { SessionContextResponse } from '../src/types/protocol';

function createMockLiveClient(overrides: Partial<DaemonClient> = {}): DaemonClient {
  return {
    serverId: 'local',
    getServerInfo: vi.fn().mockResolvedValue({
      server_id: 'local',
      hostname: 'devbox',
      platform: 'linux',
      version: 'v1',
      home: '/home/dev/.curia',
    }),
    getState: vi.fn().mockResolvedValue({
      server: {
        server_id: 'local',
        hostname: 'devbox',
        platform: 'linux',
        version: 'v1',
        home: '/home/dev/.curia',
      },
      sessions: [],
      decisions: [],
      todos: [],
      reminders: [],
      updated_at: '2026-12-30T07:00:00Z',
    }),
    getModels: vi.fn().mockResolvedValue({ ok: true, engines: {} }),
    getSessionTurns: vi.fn().mockResolvedValue({
      session: 'secretary',
      engine: 'agy',
      turns: [],
      tui_state: { status: 'idle' },
    }),
    getSessionContext: vi.fn().mockResolvedValue({
      ok: true,
      session: 'secretary',
      engine: 'agy',
      model: 'gemini-4-neon-high',
      session_id: 'conv-sec-live-1234567890',
      updated_at: '2026-12-30T07:05:00Z',
      has_data: true,
      context_pct: 36.4,
      context_tokens: 186_368,
      context_window: 512_000,
      remaining_tokens: 325_632,
      cache_hit_rate: 91.5,
      tokens_total: 1_240_000,
      estimated_cost_usd: 0.4215,
      token_breakdown: {
        input_tokens: 90_000,
        cache_creation_tokens: 12_000,
        cache_creation_5m_tokens: 8_000,
        cache_creation_1h_tokens: 4_000,
        cache_read_tokens: 1_088_000,
        output_tokens: 50_000,
      },
    } satisfies SessionContextResponse),
    getSessionInspector: vi.fn().mockResolvedValue({
      session: 'secretary',
      worker_meta: { name: 'secretary', role: 'secretary', engine: 'agy' },
      steps: [],
      children: [],
      git_diff: { repo_dir: '/repo', files: [] },
      reports: [],
      leftovers: [],
    }),
    getFileContent: vi.fn().mockResolvedValue({ path: '', content: '' }),
    sendMessage: vi.fn().mockResolvedValue({ ok: true, via: 'umb' }),
    sendTuiAction: vi.fn().mockResolvedValue({ ok: true }),
    answerSessionDialog: vi.fn().mockResolvedValue({ ok: true }),
    controlSession: vi.fn().mockResolvedValue({ ok: true }),
    spawnSession: vi.fn().mockResolvedValue({ ok: true }),
    decideQueueItem: vi.fn().mockResolvedValue({ ok: true }),
    completeNotice: vi.fn().mockResolvedValue({ ok: true }),
    createReminder: vi.fn().mockResolvedValue({ ok: true }),
    cancelReminder: vi.fn().mockResolvedValue({ ok: true }),
    getReviewDraft: vi.fn().mockResolvedValue(null),
    saveReviewDraft: vi.fn().mockResolvedValue({ ok: true }),
    submitReview: vi.fn().mockResolvedValue({ ok: true }),
    uploadAttachment: vi.fn().mockResolvedValue({
      id: 'att-1',
      filename: 'a.png',
      mime_type: 'image/png',
    }),
    getMemory: vi.fn().mockResolvedValue({
      items: [],
      health: { total: 0, indexed: 0, orphans: 0, broken_links: 0, duplicates: 0 },
      categories: {},
    }),
    getMemoryItem: vi.fn().mockResolvedValue({ content: '' }),
    getMemoryBrief: vi.fn().mockResolvedValue({
      project_dir: '/repo',
      items: [],
      markdown_brief: '',
    }),
    tidySecretaryMemory: vi.fn().mockResolvedValue({
      ok: true,
      dispatched: true,
      rotate_session: false,
      active_workers: 0,
      will_rotate: false,
      session: 'secretary',
    }),
    getInsights: vi.fn().mockResolvedValue({} as never),
    runSimulation: vi.fn().mockResolvedValue({ ok: true } as never),
    subscribeEvents: vi.fn().mockReturnValue(() => {}),
    openPtyStream: vi.fn() as never,
    ...overrides,
  };
}

function seedWorkbench(opts?: {
  activeSession?: string;
  secMetrics?: boolean;
  workerMetrics?: boolean;
}) {
  const activeSession = opts?.activeSession ?? 'secretary';
  const secHasMetrics = opts?.secMetrics ?? true;
  const workerHasMetrics = opts?.workerMetrics ?? false;

  useWorkbenchStore.setState({
    mode: 'live',
    serverOrder: ['local'],
    activeServerId: 'local',
    selectedServerId: 'local',
    activeSessionName: activeSession,
    navStack: [{ serverId: 'local', sessionName: activeSession }],
    viewTab: 'stream',
    sendShortcut: 'enter',
    contextPopoverOpen: false,
    sessionContextCache: {},
    sessionContextLoading: {},
    localContextCardsBySession: {},
    pendingOutgoingBySession: {},
    pendingReplyBySession: {},
    turnsCache: {
      [sessionCacheKey('local', 'secretary')]: {
        session: 'secretary',
        engine: 'agy',
        turns: [
          {
            turn_id: 't-1',
            role: 'user',
            timestamp: '10:00:00',
            blocks: [{ block_index: 0, type: 'markdown', raw_markdown: '你好' }],
          },
        ],
        tui_state: { status: 'idle' },
      },
      [sessionCacheKey('local', 'w-empty')]: {
        session: 'w-empty',
        engine: 'claude',
        turns: [],
        tui_state: { status: 'idle' },
      },
    },
    servers: {
      local: {
        profile: {
          id: 'local',
          name: 'Local Daemon',
          kind: 'local',
          url: 'http://127.0.0.1:17830',
          color: '#22c55e',
        },
        connectionStatus: 'connected',
        state: {
          server: {
            server_id: 'local',
            hostname: 'devbox',
            platform: 'linux',
            version: 'v1',
            home: '/home/dev/.curia',
          },
          sessions: [
            {
              name: 'secretary',
              role: 'secretary',
              engine: 'agy',
              model: 'gemini-4-neon-high',
              session_id: 'conv-sec-fallback-001',
              status: 'idle',
              dir: '/repo',
              ...(secHasMetrics
                ? {
                    context_pct: 28.4,
                    context_tokens: 145_408,
                    context_window: 512_000,
                    cache_hit_rate: 89.2,
                    tokens_total: 980_000,
                    token_breakdown: {
                      input_tokens: 80_000,
                      cache_creation_tokens: 10_000,
                      cache_read_tokens: 850_000,
                      output_tokens: 40_000,
                    },
                  }
                : {
                    context_pct: null,
                    context_tokens: null,
                    context_window: null,
                    cache_hit_rate: null,
                    tokens_total: null,
                    token_breakdown: null,
                  }),
            },
            {
              name: 'w-empty',
              role: 'worker',
              engine: 'claude',
              model: 'claude-sonnet-4-6',
              session_id: 'sess-worker-empty',
              status: 'running',
              dir: '/repo',
              ...(workerHasMetrics
                ? {
                    context_pct: 52.0,
                    context_tokens: 104_000,
                    context_window: 200_000,
                    cache_hit_rate: 84.0,
                    tokens_total: 420_000,
                  }
                : {
                    context_pct: null,
                    context_tokens: null,
                    context_window: null,
                    cache_hit_rate: null,
                    tokens_total: null,
                    token_breakdown: null,
                  }),
            },
          ],
          decisions: [],
          todos: [],
          reminders: [],
          updated_at: '2026-12-30T07:00:00Z',
        },
      },
    },
  });
}

describe('/context local interception & Topbar Context Usage Popover', () => {
  beforeEach(() => {
    localStorage.clear();
    useI18nStore.getState().resetI18nState();
    useReviewStore.getState().resetAll();
    delete window.desktopBridge;
    useWorkbenchStore.setState({
      settingsModalOpen: false,
      leftSidebarOpen: true,
      rightInspectorOpen: true,
      memoryInsightsOpen: false,
      simModalOpen: false,
      addServerModalOpen: false,
      modelPickerOpen: false,
      contextPopoverOpen: false,
      terminalMode: 'closed',
      voiceSettings: { ...DEFAULT_VOICE_SETTINGS_PUBLIC },
      commandsCache: {},
    });
  });

  afterEach(() => {
    setDaemonClientForTest(null);
    vi.restoreAllMocks();
    delete window.desktopBridge;
  });

  it('matches exact /context with optional whitespace (case-sensitive, no attachments)', () => {
    expect(isLocalContextSlashCommand('/context')).toBe(true);
    expect(isLocalContextSlashCommand('  /context \t ')).toBe(true);
    expect(isLocalContextSlashCommand('/CONTEXT')).toBe(false);
    expect(isLocalContextSlashCommand('/context extra')).toBe(false);
    expect(isLocalContextSlashCommand('/compact')).toBe(false);
    expect(
      isLocalContextSlashCommand('/context', [
        { id: '1', filename: 'a.png', mime_type: 'image/png' },
      ]),
    ).toBe(false);
  });

  it('intercepts /context locally without calling backend send API and renders a local receipt card without mutating server turns', async () => {
    const client = createMockLiveClient();
    render(<App />);
    await screen.findByRole('heading', { name: '并行战线总览' });

    act(() => {
      setDaemonClientForTest('local', client);
      seedWorkbench({ activeSession: 'secretary', secMetrics: true });
    });

    const textarea = await screen.findByPlaceholderText(/发消息给 secretary/);
    fireEvent.change(textarea, { target: { value: '  /context  ' } });
    fireEvent.keyDown(textarea, { key: 'Enter' });

    const card = await screen.findByTestId('local-context-card');
    expect(card).toHaveTextContent('/context');
    expect(card).toHaveTextContent('本地查询 · 零消耗');
    expect(card).toHaveTextContent('186K / 512K');
    expect(card).toHaveTextContent('36.4%');
    expect(card).toHaveTextContent('剩余 326K');
    expect(card).toHaveTextContent('91.5%');
    expect(card).toHaveTextContent('$0.42');

    // Must NEVER hit backend sendMessage or enqueue optimistic outgoing / pending reply
    expect(client.sendMessage).not.toHaveBeenCalled();
    expect(client.getSessionContext).toHaveBeenCalledWith('secretary');
    expect(
      useWorkbenchStore.getState().pendingOutgoingBySession[
        sessionCacheKey('local', 'secretary')
      ],
    ).toBeUndefined();
    expect(
      useWorkbenchStore.getState().turnsCache[sessionCacheKey('local', 'secretary')]
        ?.turns,
    ).toHaveLength(1);

    // Expanding breakdown reveals exact real token splits including 5m / 1h cache writes
    fireEvent.click(within(card).getByTestId('local-context-toggle-breakdown'));
    const breakdown = within(card).getByTestId('local-context-breakdown');
    expect(breakdown).toHaveTextContent('90K');
    expect(breakdown).toHaveTextContent('1.09M');
    expect(breakdown).toHaveTextContent('12K');
    expect(breakdown).toHaveTextContent('5m 8K');
    expect(breakdown).toHaveTextContent('1h 4K');
    expect(breakdown).toHaveTextContent('50K');
    expect(breakdown).toHaveTextContent('conv-sec-live-1234567890');

    // Dismiss button removes the local receipt cleanly
    fireEvent.click(within(card).getByTestId('local-context-dismiss'));
    expect(screen.queryByTestId('local-context-card')).not.toBeInTheDocument();
  });

  it('falls back to store sessionMeta metrics when getSessionContext fails on /context', async () => {
    const client = createMockLiveClient({
      getSessionContext: vi.fn().mockRejectedValue(new Error('HTTP 404')),
    });
    render(<App />);
    await screen.findByRole('heading', { name: '并行战线总览' });

    act(() => {
      setDaemonClientForTest('local', client);
      seedWorkbench({ activeSession: 'secretary', secMetrics: true });
    });

    const textarea = await screen.findByPlaceholderText(/发消息给 secretary/);
    fireEvent.change(textarea, { target: { value: '/context' } });
    fireEvent.keyDown(textarea, { key: 'Enter' });

    const card = await screen.findByTestId('local-context-card');
    await waitFor(() => {
      expect(card).toHaveAttribute('data-source', 'fallback');
    });
    expect(client.sendMessage).not.toHaveBeenCalled();
    expect(card).toHaveTextContent('145K / 512K');
    expect(card).toHaveTextContent('28.4%');
    expect(card).toHaveTextContent('89.2%');
    expect(card).toHaveTextContent('缓存快照');
  });

  it('opens Context Usage Popover on topbar ctx badge click, supports refresh, Esc close, outside click close, and closes on session switch', async () => {
    const getSessionContext = vi
      .fn()
      .mockResolvedValueOnce({
        ok: true,
        session: 'secretary',
        engine: 'agy',
        model: 'gemini-4-neon-high',
        session_id: 'conv-pop-1',
        updated_at: '2026-12-30T07:10:00Z',
        has_data: true,
        context_pct: 40.0,
        context_tokens: 204_800,
        context_window: 512_000,
        remaining_tokens: 307_200,
        cache_hit_rate: 92.3,
        tokens_total: 1_500_000,
        estimated_cost_usd: 0.55,
        token_breakdown: {
          input_tokens: 100_000,
          cache_creation_tokens: 0,
          cache_read_tokens: 1_350_000,
          output_tokens: 50_000,
        },
      } satisfies SessionContextResponse)
      .mockResolvedValueOnce({
        ok: true,
        session: 'secretary',
        engine: 'agy',
        model: 'gemini-4-neon-high',
        session_id: 'conv-pop-1',
        updated_at: '2026-12-30T07:12:00Z',
        has_data: true,
        context_pct: 78.5,
        context_tokens: 401_920,
        context_window: 512_000,
        remaining_tokens: 110_080,
        cache_hit_rate: 94.1,
        tokens_total: 2_100_000,
        estimated_cost_usd: 0.72,
        token_breakdown: {
          input_tokens: 120_000,
          cache_creation_tokens: 0,
          cache_read_tokens: 1_900_000,
          output_tokens: 80_000,
        },
      } satisfies SessionContextResponse);

    const client = createMockLiveClient({ getSessionContext });
    render(<App />);
    await screen.findByRole('heading', { name: '并行战线总览' });

    act(() => {
      setDaemonClientForTest('local', client);
      seedWorkbench({ activeSession: 'secretary', secMetrics: true });
    });

    const ctxBtn = await screen.findByTestId('topbar-ctx-badge');
    expect(ctxBtn.tagName).toBe('BUTTON');
    expect(ctxBtn).toHaveAttribute('aria-expanded', 'false');
    expect(ctxBtn).toHaveAttribute('aria-haspopup', 'dialog');
    expect(ctxBtn.getAttribute('title')).toContain('点击查看上下文详情');

    // Click badge -> opens popover and triggers live fetch
    fireEvent.click(ctxBtn);
    expect(ctxBtn).toHaveAttribute('aria-expanded', 'true');
    const popover = await screen.findByTestId('context-usage-popover');
    await waitFor(() => {
      expect(within(popover).getByTestId('context-popover-pct')).toHaveTextContent('40%');
    });
    expect(within(popover).getByTestId('context-popover-hero')).toHaveTextContent('205K / 512K');
    expect(within(popover).getByTestId('context-popover-remaining')).toHaveTextContent('剩余 307K');
    expect(within(popover).getByTestId('context-popover-breakdown')).toHaveTextContent('1.35M');
    expect(within(popover).getByTestId('context-popover-meta')).toHaveTextContent('Neon (High)');

    // Click refresh button -> fetches updated metrics and switches severity to warn (>=75%)
    fireEvent.click(within(popover).getByTestId('context-popover-refresh'));
    await waitFor(() => {
      expect(within(popover).getByTestId('context-popover-pct')).toHaveTextContent('78.5%');
    });
    expect(within(popover).getByTestId('context-popover-pct')).toHaveAttribute('data-severity', 'warn');
    expect(getSessionContext).toHaveBeenCalledTimes(2);

    // Pressing Esc cleanly closes popover
    fireEvent.keyDown(window, { key: 'Escape' });
    await waitFor(() => {
      expect(screen.queryByTestId('context-usage-popover')).not.toBeInTheDocument();
    });
    expect(screen.getByTestId('topbar-ctx-badge')).toHaveAttribute('aria-expanded', 'false');

    // Reopen and close via clicking outside
    fireEvent.click(screen.getByTestId('topbar-ctx-badge'));
    expect(await screen.findByTestId('context-usage-popover')).toBeInTheDocument();
    fireEvent.mouseDown(document.body);
    await waitFor(() => {
      expect(screen.queryByTestId('context-usage-popover')).not.toBeInTheDocument();
    });

    // Reopen and verify switching session automatically closes popover
    fireEvent.click(screen.getByTestId('topbar-ctx-badge'));
    expect(await screen.findByTestId('context-usage-popover')).toBeInTheDocument();
    act(() => {
      useWorkbenchStore.setState({ activeSessionName: 'w-empty' });
    });
    await waitFor(() => {
      expect(screen.queryByTestId('context-usage-popover')).not.toBeInTheDocument();
    });
  });

  it('shows friendly empty states for sessions without context metrics on /context and detail popover', async () => {
    const client = createMockLiveClient({
      getSessionContext: vi.fn().mockResolvedValue({
        ok: true,
        session: 'w-empty',
        engine: 'claude',
        model: 'claude-sonnet-4-6',
        session_id: 'sess-worker-empty',
        updated_at: '2026-12-30T07:15:00Z',
        has_data: false,
        context_pct: null,
        context_tokens: null,
        context_window: null,
        remaining_tokens: null,
        cache_hit_rate: null,
        tokens_total: null,
        estimated_cost_usd: null,
        token_breakdown: null,
      } satisfies SessionContextResponse),
    });

    render(<App />);
    await screen.findByRole('heading', { name: '并行战线总览' });

    act(() => {
      setDaemonClientForTest('local', client);
      seedWorkbench({ activeSession: 'w-empty', workerMetrics: false });
    });

    expect(screen.queryByTestId('topbar-ctx-badge')).not.toBeInTheDocument();

    const textarea = await screen.findByPlaceholderText(/发消息给 w-empty/);
    fireEvent.change(textarea, { target: { value: '/context' } });
    fireEvent.keyDown(textarea, { key: 'Enter' });

    const card = await screen.findByTestId('local-context-card');
    await waitFor(() => {
      expect(within(card).getByTestId('local-context-empty')).toBeInTheDocument();
    });
    expect(card).toHaveTextContent('暂无上下文用量数据');
    expect(client.sendMessage).not.toHaveBeenCalled();

    // Clicking "查看详情" on empty receipt still opens ContextUsagePopover cleanly in empty state
    fireEvent.click(within(card).getByTestId('local-context-open-popover'));
    const popover = await screen.findByTestId('context-usage-popover');
    expect(within(popover).getByTestId('context-popover-empty')).toHaveTextContent(
      '暂无上下文用量数据',
    );
    expect(within(popover).getByTestId('context-popover-meta')).toHaveTextContent(
      'claude-sonnet-4-6',
    );
  });

  it('shows /context in slash autocomplete for both agy and claude sessions', () => {
    seedWorkbench({ activeSession: 'secretary' });
    const { rerender } = render(<ComposerBar sessionName="secretary" />);
    const secInput = screen.getByPlaceholderText(/发消息给 secretary/);
    fireEvent.change(secInput, { target: { value: '/con' } });
    expect(
      within(screen.getByTestId('composer-slash-menu')).getByText('/context'),
    ).toBeInTheDocument();

    act(() => {
      useWorkbenchStore.setState({ activeSessionName: 'w-empty' });
    });
    rerender(<ComposerBar sessionName="w-empty" />);
    const claudeInput = screen.getByPlaceholderText(/发消息给 w-empty/);
    fireEvent.change(claudeInput, { target: { value: '/con' } });
    expect(
      within(screen.getByTestId('composer-slash-menu')).getByText('/context'),
    ).toBeInTheDocument();
  });

  it('hides the topbar status capsule when idle and shows it for active/non-idle states', async () => {
    render(<App />);
    await screen.findByRole('heading', { name: '并行战线总览' });

    act(() => {
      seedWorkbench({ activeSession: 'secretary', secMetrics: true });
    });

    // Idle (explicit tui_state.status === 'idle') -> hidden
    expect(screen.queryByTestId('topbar-status-capsule')).not.toBeInTheDocument();

    const secKey = sessionCacheKey('local', 'secretary');

    // Idle with missing tui_state -> also hidden
    act(() => {
      useWorkbenchStore.setState({
        turnsCache: {},
      });
    });
    expect(screen.queryByTestId('topbar-status-capsule')).not.toBeInTheDocument();

    // Thinking -> visible
    act(() => {
      useWorkbenchStore.setState({
        turnsCache: {
          [secKey]: {
            session: 'secretary',
            engine: 'agy',
            turns: [],
            tui_state: { status: 'thinking' },
          },
        },
      });
    });
    expect(screen.getByTestId('topbar-status-capsule')).toHaveAttribute(
      'data-status',
      'thinking',
    );
    expect(screen.getByTestId('topbar-status-capsule')).toHaveTextContent('思考中');

    // Tool / Streaming -> visible
    act(() => {
      useWorkbenchStore.setState({
        turnsCache: {
          [secKey]: {
            session: 'secretary',
            engine: 'agy',
            turns: [],
            tui_state: { status: 'tool', active_tool: 'run_command' },
          },
        },
      });
    });
    expect(screen.getByTestId('topbar-status-capsule')).toHaveAttribute(
      'data-status',
      'tool',
    );

    act(() => {
      useWorkbenchStore.setState({
        turnsCache: {
          [secKey]: {
            session: 'secretary',
            engine: 'agy',
            turns: [],
            tui_state: { status: 'streaming' },
          },
        },
      });
    });
    expect(screen.getByTestId('topbar-status-capsule')).toHaveAttribute(
      'data-status',
      'streaming',
    );

    // Waiting permission -> visible
    act(() => {
      useWorkbenchStore.setState({
        turnsCache: {
          [secKey]: {
            session: 'secretary',
            engine: 'agy',
            turns: [],
            tui_state: { status: 'waiting_permission' },
          },
        },
      });
    });
    expect(screen.getByTestId('topbar-status-capsule')).toHaveAttribute(
      'data-status',
      'waiting_permission',
    );
    expect(screen.getByTestId('topbar-status-capsule')).toHaveTextContent('待审批');

    // Starting -> visible
    act(() => {
      const cur = useWorkbenchStore.getState().servers.local;
      useWorkbenchStore.setState({
        turnsCache: {
          [secKey]: {
            session: 'secretary',
            engine: 'agy',
            turns: [],
            tui_state: { status: 'idle' },
          },
        },
        servers: {
          local: {
            ...cur,
            state: {
              ...cur.state!,
              sessions: cur.state!.sessions.map((s) =>
                s.name === 'secretary' ? { ...s, status: 'starting' as const } : s,
              ),
            },
          },
        },
      });
    });
    expect(screen.getByTestId('topbar-status-capsule')).toHaveAttribute(
      'data-status',
      'starting',
    );
    expect(screen.getByTestId('topbar-status-capsule')).toHaveTextContent('启动中');

    // Exited -> visible
    act(() => {
      const cur = useWorkbenchStore.getState().servers.local;
      useWorkbenchStore.setState({
        turnsCache: {
          [secKey]: {
            session: 'secretary',
            engine: 'agy',
            turns: [],
            tui_state: { status: 'idle' },
          },
        },
        servers: {
          local: {
            ...cur,
            state: {
              ...cur.state!,
              sessions: cur.state!.sessions.map((s) =>
                s.name === 'secretary' ? { ...s, status: 'exited' as const } : s,
              ),
            },
          },
        },
      });
    });
    expect(screen.getByTestId('topbar-status-capsule')).toHaveAttribute(
      'data-status',
      'exited',
    );
    expect(screen.getByTestId('topbar-status-capsule')).toHaveTextContent('已退出');
  });
});
