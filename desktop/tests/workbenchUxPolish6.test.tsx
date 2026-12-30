import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, render, screen } from '@testing-library/react';
import { SessionSidebar, getStatusDotTooltip } from '../src/components/SessionSidebar';
import {
  StreamView,
  isSilentAssistantTurn,
} from '../src/components/StreamView';
import { BUILTIN_MESSAGES, useI18nStore } from '../src/i18n';
import { useReviewStore } from '../src/review/reviewStore';
import {
  clearAllPendingOutgoingTimers,
  clearAllPendingReplyTimers,
  getDaemonClient,
  reconcilePendingOutgoing,
  sessionCacheKey,
  useWorkbenchStore,
  type PendingOutgoingMessage,
} from '../src/store/workbenchStore';
import type { SessionStatus, SessionSummary, Turn, UploadedAttachment } from '../src/types/protocol';

const SERVER_ID = 'srv-ux-polish';

function makeTurn(overrides: Partial<Turn> & Pick<Turn, 'turn_id' | 'role'>): Turn {
  return {
    timestamp: '2026-12-29T10:00:00Z',
    blocks: [
      {
        block_index: 0,
        type: 'markdown',
        raw_markdown: 'Default text',
      },
    ],
    ...overrides,
  };
}

describe('Workbench UX Polish 6-item regressions', () => {
  beforeEach(async () => {
    localStorage.clear();
    clearAllPendingReplyTimers();
    clearAllPendingOutgoingTimers();
    useReviewStore.getState().resetAll();
    useI18nStore.getState().resetI18nState();
    await useWorkbenchStore.getState().enterDemoMode();
  });

  afterEach(() => {
    clearAllPendingReplyTimers();
    clearAllPendingOutgoingTimers();
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  it('Issue 2: keeps consecutive pure-screenshot and caption+screenshot messages ordered and never cross-matches or drops the first message', async () => {
    const baseMs = Date.parse('2026-12-29T10:10:00Z');

    // A. Two pure-screenshot messages sharing generic clipboard filename `image.png` but distinct paths/ids
    const shot1: UploadedAttachment = {
      id: 'att-shot-1',
      filename: 'image.png',
      mime_type: 'image/png',
      path: '/home/dev/.curia/attachments/att-shot-1-image.png',
      remote_path: '/home/dev/.curia/attachments/att-shot-1-image.png',
      preview_data_url: 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAAB',
    };
    const shot2: UploadedAttachment = {
      id: 'att-shot-2',
      filename: 'image.png',
      mime_type: 'image/png',
      path: '/home/dev/.curia/attachments/att-shot-2-image.png',
      remote_path: '/home/dev/.curia/attachments/att-shot-2-image.png',
      preview_data_url: 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAAC',
    };

    const p1: PendingOutgoingMessage = {
      clientId: 'p-img-1',
      text: '',
      attachments: [shot1],
      createdAt: baseMs,
      status: 'queued',
      baselineTurnIds: ['u-old'],
    };
    const p2: PendingOutgoingMessage = {
      clientId: 'p-img-2',
      text: '',
      attachments: [shot2],
      createdAt: baseMs + 500,
      status: 'queued',
      baselineTurnIds: ['u-old'],
    };

    const tOld = makeTurn({
      turn_id: 'u-old',
      role: 'user',
      timestamp: new Date(baseMs - 60_000).toISOString(),
      blocks: [{ block_index: 0, type: 'markdown', raw_markdown: '早前的消息' }],
    });
    const tShot2 = makeTurn({
      turn_id: 'agy-step-202',
      role: 'user',
      timestamp: new Date(baseMs + 1_200).toISOString(),
      blocks: [
        {
          block_index: 0,
          type: 'markdown',
          raw_markdown: '[Attachments]\n- /home/dev/.curia/attachments/att-shot-2-image.png',
        },
      ],
    });
    const tAsstAfterShot2 = makeTurn({
      turn_id: 'agy-step-203',
      role: 'assistant',
      timestamp: new Date(baseMs + 2_000).toISOString(),
      blocks: [{ block_index: 0, type: 'markdown', raw_markdown: '收到第二张图' }],
    });

    // If only shot2 arrives (even with an assistant reply), p1 (shot1) MUST NOT be falsely matched or removed by Fallback A!
    const keptAfterShot2 = reconcilePendingOutgoing(
      [tOld, tShot2, tAsstAfterShot2],
      [p1, p2],
      baseMs + 2_500,
    );
    expect(keptAfterShot2.map((x) => x.clientId)).toEqual(['p-img-1']);

    // B. Two caption+screenshot messages with identical short caption "看下" but different attachments
    const pc1: PendingOutgoingMessage = {
      clientId: 'p-cap-1',
      text: '看下',
      attachments: [shot1],
      createdAt: baseMs,
      status: 'queued',
      baselineTurnIds: ['u-old'],
    };
    const pc2: PendingOutgoingMessage = {
      clientId: 'p-cap-2',
      text: '看下',
      attachments: [shot2],
      createdAt: baseMs + 400,
      status: 'queued',
      baselineTurnIds: ['u-old'],
    };
    const tCap2 = makeTurn({
      turn_id: 'agy-step-302',
      role: 'user',
      timestamp: new Date(baseMs + 1_500).toISOString(),
      blocks: [
        {
          block_index: 0,
          type: 'markdown',
          raw_markdown: '看下\n\n[Attachments]\n- /home/dev/.curia/attachments/att-shot-2-image.png',
        },
      ],
    });
    const keptAfterCap2 = reconcilePendingOutgoing([tOld, tCap2], [pc1, pc2], baseMs + 2_000);
    expect(keptAfterCap2.map((x) => x.clientId)).toEqual(['p-cap-1']);

    // C. End-to-end StreamView flow: user sends 2 consecutive screenshot+caption messages -> both visible before, during, and after reply!
    const serverId = useWorkbenchStore.getState().selectedServerId;
    const sessionName = 'secretary';
    const key = sessionCacheKey(serverId, sessionName);
    const client = getDaemonClient(serverId)!;

    vi.spyOn(client, 'sendMessage')
      .mockResolvedValueOnce({ ok: true, via: 'umb', attachments: [shot1.path!] })
      .mockResolvedValueOnce({ ok: true, via: 'umb', attachments: [shot2.path!] });
    vi.spyOn(client, 'getSessionTurns').mockImplementation(async () => ({
      ...(useWorkbenchStore.getState().turnsCache[key] ?? {
        session: sessionName,
        engine: 'agy',
        turns: [],
        tui_state: { status: 'idle' },
      }),
    }));

    const initTurns = useWorkbenchStore.getState().turnsCache[key]?.turns ?? [];
    const { rerender } = render(
      <StreamView serverId={serverId} sessionName={sessionName} turns={initTurns} />,
    );

    await act(async () => {
      await useWorkbenchStore.getState().sendMessage('第一条带图消息', [shot1]);
      await useWorkbenchStore.getState().sendMessage('第二条带图消息', [shot2]);
    });

    // Before secretary replies: BOTH pending bubbles visible in order
    const pendingBefore = screen.getAllByTestId('pending-outgoing-bubble');
    expect(pendingBefore).toHaveLength(2);
    expect(pendingBefore[0]).toHaveTextContent('第一条带图消息');
    expect(pendingBefore[1]).toHaveTextContent('第二条带图消息');

    // During reply: message #1 lands in transcript while message #2 stays queued -> BOTH visible in order
    const realM1 = makeTurn({
      turn_id: 'agy-step-901',
      role: 'user',
      timestamp: new Date().toISOString(),
      blocks: [
        {
          block_index: 0,
          type: 'markdown',
          raw_markdown: `第一条带图消息\n\n[Attachments]\n- ${shot1.path}`,
        },
      ],
    });
    act(() => {
      useWorkbenchStore.getState().handleWsEvent(serverId, {
        type: 'turn.appended',
        session: sessionName,
        payload: { turn: realM1 },
      });
    });
    rerender(
      <StreamView
        serverId={serverId}
        sessionName={sessionName}
        turns={useWorkbenchStore.getState().turnsCache[key]?.turns ?? []}
      />,
    );
    expect(screen.getAllByText('第一条带图消息')).toHaveLength(1);
    expect(screen.getAllByTestId('pending-outgoing-bubble')).toHaveLength(1);
    expect(screen.getByTestId('pending-outgoing-bubble')).toHaveTextContent('第二条带图消息');

    // After message #2 lands and assistant replies -> BOTH user turns + assistant reply all visible in order, zero pending left!
    const realM2 = makeTurn({
      turn_id: 'agy-step-902',
      role: 'user',
      timestamp: new Date().toISOString(),
      blocks: [
        {
          block_index: 0,
          type: 'markdown',
          raw_markdown: `第二条带图消息\n\n[Attachments]\n- ${shot2.path}`,
        },
      ],
    });
    const realReply = makeTurn({
      turn_id: 'agy-step-903',
      role: 'assistant',
      timestamp: new Date().toISOString(),
      blocks: [{ block_index: 0, type: 'markdown', raw_markdown: '两条带图消息都收到了！' }],
    });
    act(() => {
      useWorkbenchStore.getState().handleWsEvent(serverId, {
        type: 'turn.appended',
        session: sessionName,
        payload: { turn: realM2 },
      });
      useWorkbenchStore.getState().handleWsEvent(serverId, {
        type: 'turn.appended',
        session: sessionName,
        payload: { turn: realReply },
      });
    });
    rerender(
      <StreamView
        serverId={serverId}
        sessionName={sessionName}
        turns={useWorkbenchStore.getState().turnsCache[key]?.turns ?? []}
      />,
    );
    expect(screen.queryByTestId('pending-outgoing-bubble')).not.toBeInTheDocument();
    expect(screen.getAllByText('第一条带图消息')).toHaveLength(1);
    expect(screen.getAllByText('第二条带图消息')).toHaveLength(1);
    expect(screen.getByText('两条带图消息都收到了！')).toBeInTheDocument();
  });

  it('Issue 3: renders accurate localized zh-CN and en tooltips on every sidebar status dot without harming accessibility', () => {
    const allStatuses: SessionStatus[] = [
      'running',
      'done',
      'needs_attention',
      'waiting_permission',
      'starting',
      'blocked',
      'discussing',
      'idle',
      'shelved',
      'exited',
    ];

    const sessions: SessionSummary[] = [
      {
        name: 'secretary',
        role: 'secretary',
        engine: 'agy',
        status: 'running',
        dir: '/repo/curia',
        repo_name: 'curia',
      },
      ...allStatuses.map((status) => ({
        name: `w-${status.replace(/_/g, '-')}`,
        role: 'worker' as const,
        engine: 'claude',
        status,
        dir: '/repo/curia',
        repo_name: 'curia',
      })),
    ];

    // Expand shelved section so the shelved worker dot is rendered too
    localStorage.setItem('curia.desktop.shelved_collapsed', 'false');

    useWorkbenchStore.setState({
      mode: 'live',
      activeServerId: SERVER_ID,
      selectedServerId: SERVER_ID,
      activeSessionName: 'secretary',
      serverOrder: [SERVER_ID],
      turnsCache: {},
      inspectorCache: {},
      servers: {
        [SERVER_ID]: {
          profile: {
            id: SERVER_ID,
            name: 'Local Daemon',
            kind: 'local',
            url: 'http://127.0.0.1:17830',
          },
          connectionStatus: 'connected',
          state: {
            server: {
              server_id: SERVER_ID,
              hostname: 'localhost',
              platform: 'linux',
              version: '1.0.0',
              home: '/home/dev',
            },
            sessions,
            decisions: [],
            todos: [],
            reminders: [],
            cost: { today_usd: 0, tokens_today: 0 },
            updated_at: '2026-12-29T10:00:00Z',
          },
        },
      },
    });

    const { rerender } = render(<SessionSidebar />);

    // Verify zh-CN tooltips on every rendered status dot
    for (const st of allStatuses) {
      const expectedZh = BUILTIN_MESSAGES['zh-CN'][`status.tooltip.${st}`];
      expect(getStatusDotTooltip(st, (k) => BUILTIN_MESSAGES['zh-CN'][k] ?? k)).toBe(expectedZh);
      const dots = document.querySelectorAll(`.status-dot.${st}[title="${expectedZh}"]`);
      expect(dots.length, `zh-CN tooltip missing for status=${st}`).toBeGreaterThanOrEqual(1);
      for (const dot of dots) {
        expect(dot).toHaveAttribute('aria-hidden', 'true');
      }
    }

    // Switch to English and verify en tooltips update cleanly
    act(() => {
      useI18nStore.getState().setLocale('en');
    });
    rerender(<SessionSidebar />);

    for (const st of allStatuses) {
      const expectedEn = BUILTIN_MESSAGES.en[`status.tooltip.${st}`];
      const dots = document.querySelectorAll(`.status-dot.${st}[title="${expectedEn}"]`);
      expect(dots.length, `en tooltip missing for status=${st}`).toBeGreaterThanOrEqual(1);
    }
  });

  it('Issue 4 & Issue 5: hides curia silent background turns, preserves normal replies, and renders reply button ONLY on assistant bubbles', () => {
    const userTurn = makeTurn({
      turn_id: 'u-1',
      role: 'user',
      blocks: [{ block_index: 0, type: 'markdown', raw_markdown: '帮我看下 CI 状态' }],
    });
    const normalReply = makeTurn({
      turn_id: 'a-1',
      role: 'assistant',
      blocks: [{ block_index: 0, type: 'markdown', raw_markdown: 'CI 已经全绿通过了。' }],
    });
    const explicitSilentTurn = makeTurn({
      turn_id: 'a-silent-flag',
      role: 'assistant',
      silent: true,
      blocks: [{ block_index: 0, type: 'markdown', raw_markdown: '（已静默处理后台派单）' }],
    });
    const bgSysWake = makeTurn({
      turn_id: 'sys-bg',
      role: 'system',
      blocks: [{ block_index: 0, type: 'markdown', raw_markdown: '[后台事件] 收到 worker 汇报（w1 · PROGRESS）' }],
    });
    const toolSilentTurn = makeTurn({
      turn_id: 'a-silent-tool',
      role: 'assistant',
      blocks: [
        { block_index: 0, type: 'markdown', raw_markdown: '（静默收尾）' },
        {
          block_index: 1,
          type: 'tool_group',
          raw_markdown: '',
          tool_calls: [
            {
              id: 'tc-s',
              name: 'run_command',
              summary: '/home/dev/.curia-remote/bin/curia silent',
              status: 'done',
            },
          ],
        },
      ],
    });
    // Real Go daemon JSON shape: NO `summary`, only `detail` + `args.CommandLine` (or `args.command`)
    const daemonJsonSilentTurn = makeTurn({
      turn_id: 'a-silent-daemon-json',
      role: 'assistant',
      blocks: [
        { block_index: 0, type: 'markdown', raw_markdown: '（Go daemon JSON 静默结束）' },
        {
          block_index: 1,
          type: 'tool_group',
          raw_markdown: '',
          tool_calls: [
            {
              id: 'tc-daemon-1',
              name: 'run_command',
              detail: 'Run curia silent',
              args: { CommandLine: '/home/dev/.curia-remote/bin/curia silent' },
              status: 'done',
            },
          ],
        },
      ],
    });
    const daemonDetailOnlySilentTurn = makeTurn({
      turn_id: 'a-silent-daemon-detail',
      role: 'assistant',
      blocks: [
        { block_index: 0, type: 'markdown', raw_markdown: '（仅 detail 静默）' },
        {
          block_index: 1,
          type: 'tool_group',
          raw_markdown: '',
          tool_calls: [
            {
              id: 'tc-daemon-2',
              name: 'run_command',
              detail: '/usr/local/bin/curia silent',
              status: 'done',
            },
          ],
        },
      ],
    });
    const daemonArgsLowerCmdSilentTurn = makeTurn({
      turn_id: 'a-silent-daemon-cmd',
      role: 'assistant',
      blocks: [
        { block_index: 0, type: 'markdown', raw_markdown: '（bash command 静默）' },
        {
          block_index: 1,
          type: 'tool_group',
          raw_markdown: '',
          tool_calls: [
            {
              id: 'tc-daemon-3',
              name: 'bash',
              args: { command: 'curia silent' },
              status: 'done',
            },
          ],
        },
      ],
    });
    const directUserReplyWithSilentWord = makeTurn({
      turn_id: 'u-2',
      role: 'user',
      blocks: [{ block_index: 0, type: 'markdown', raw_markdown: '怎么静默结束一轮？' }],
    });
    const directAsstAnswer = makeTurn({
      turn_id: 'a-2',
      role: 'assistant',
      blocks: [
        {
          block_index: 0,
          type: 'markdown',
          raw_markdown: '运行 `curia silent` 即可静默结束后台轮次。',
        },
        {
          block_index: 1,
          type: 'tool_group',
          raw_markdown: '',
          tool_calls: [
            {
              id: 'tc-direct',
              name: 'run_command',
              detail: 'Run curia silent',
              args: { CommandLine: '/home/dev/.curia-remote/bin/curia silent' },
              status: 'done',
            },
          ],
        },
      ],
    });

    // Unit-check helper directly (both mock `summary` and real Go daemon `detail` / `args` JSON)
    expect(isSilentAssistantTurn(explicitSilentTurn, userTurn)).toBe(true);
    expect(isSilentAssistantTurn(toolSilentTurn, bgSysWake)).toBe(true);
    expect(isSilentAssistantTurn(daemonJsonSilentTurn, bgSysWake)).toBe(true);
    expect(isSilentAssistantTurn(daemonDetailOnlySilentTurn, bgSysWake)).toBe(true);
    expect(isSilentAssistantTurn(daemonArgsLowerCmdSilentTurn, bgSysWake)).toBe(true);
    expect(isSilentAssistantTurn(directAsstAnswer, directUserReplyWithSilentWord)).toBe(false);
    expect(isSilentAssistantTurn(normalReply, userTurn)).toBe(false);

    render(
      <StreamView
        serverId={SERVER_ID}
        sessionName="secretary"
        turns={[
          userTurn,
          normalReply,
          explicitSilentTurn,
          bgSysWake,
          toolSilentTurn,
          daemonJsonSilentTurn,
          daemonDetailOnlySilentTurn,
          daemonArgsLowerCmdSilentTurn,
          directUserReplyWithSilentWord,
          directAsstAnswer,
        ]}
      />,
    );

    // Issue 4: all silent background bubbles (including real Go daemon JSON shapes) are hidden; normal replies & direct user Q&A remain visible
    expect(screen.queryByText('（已静默处理后台派单）')).not.toBeInTheDocument();
    expect(screen.queryByText('（静默收尾）')).not.toBeInTheDocument();
    expect(screen.queryByText('（Go daemon JSON 静默结束）')).not.toBeInTheDocument();
    expect(screen.queryByText('（仅 detail 静默）')).not.toBeInTheDocument();
    expect(screen.queryByText('（bash command 静默）')).not.toBeInTheDocument();
    expect(screen.getByText('CI 已经全绿通过了。')).toBeInTheDocument();
    expect(screen.getByText(/即可静默结束后台轮次/)).toBeInTheDocument();

    // Issue 5: Reply button ONLY appears on the 2 visible assistant bubbles, NEVER on the 2 user bubbles!
    const replyBtns = screen.getAllByTestId('turn-reply-btn');
    expect(replyBtns).toHaveLength(2);
    expect(
      document.querySelector('[data-turn-id="u-1"] [data-testid="turn-reply-btn"]'),
    ).toBeNull();
    expect(
      document.querySelector('[data-turn-id="u-2"] [data-testid="turn-reply-btn"]'),
    ).toBeNull();
    expect(
      document.querySelector('[data-turn-id="a-1"] [data-testid="turn-reply-btn"]'),
    ).not.toBeNull();
    expect(
      document.querySelector('[data-turn-id="a-2"] [data-testid="turn-reply-btn"]'),
    ).not.toBeNull();
  });
});
