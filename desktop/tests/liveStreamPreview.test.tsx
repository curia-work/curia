import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, render, screen } from '@testing-library/react';
import { StreamView } from '../src/components/StreamView';
import { useI18nStore } from '../src/i18n';
import { useReviewStore } from '../src/review/reviewStore';
import { HttpDaemonClient } from '../src/api/client';
import {
  clearAllPendingReplyTimers,
  getDaemonClient,
  isLiveStreamCoveredByTurns,
  resolveLiveStreamPreview,
  sessionCacheKey,
  useWorkbenchStore,
} from '../src/store/workbenchStore';
import type { SessionSummary, TuiState, Turn } from '../src/types/protocol';

function makeSession(overrides: Partial<SessionSummary> = {}): SessionSummary {
  return {
    name: 'secretary',
    role: 'secretary',
    engine: 'agy',
    status: 'running',
    dir: '/home/dev/github/curia',
    has_pty: true,
    ...overrides,
  };
}

function makeBaseTurns(): Turn[] {
  return [
    {
      turn_id: 'u-1',
      role: 'user',
      timestamp: '14:00:00',
      blocks: [{ block_index: 0, type: 'markdown', raw_markdown: '帮我看下构建结果' }],
    },
  ];
}

function seedLiveStreamStore(opts: {
  serverId?: string;
  session?: SessionSummary;
  tuiState?: TuiState;
  turns?: Turn[];
  liveStreamText?: string;
  liveStreamUpdatedAt?: string;
}) {
  const serverId = opts.serverId ?? 'srv-live';
  const session = opts.session ?? makeSession();
  const turns = opts.turns ?? makeBaseTurns();
  const key = sessionCacheKey(serverId, session.name);

  useWorkbenchStore.setState({
    mode: 'live',
    selectedServerId: serverId,
    activeServerId: serverId,
    activeSessionName: session.name,
    serverOrder: [serverId],
    servers: {
      [serverId]: {
        profile: {
          id: serverId,
          name: 'Local Daemon',
          kind: 'local',
          url: 'http://127.0.0.1:17830',
        },
        connectionStatus: 'connected',
        state: {
          server: {
            server_id: serverId,
            hostname: 'devbox',
            platform: 'linux',
            version: '2.0.0',
            home: '/home/dev/.curia',
          },
          sessions: [session],
          decisions: [],
          todos: [],
          reminders: [],
          updated_at: '2026-12-29T09:00:00Z',
        },
      },
    },
    turnsCache: {
      [key]: {
        session: session.name,
        engine: session.engine,
        turns,
        tui_state: opts.tuiState ?? { status: 'thinking' },
        live_stream_text: opts.liveStreamText ?? '',
        live_stream_updated_at: opts.liveStreamUpdatedAt ?? '',
      },
    },
    pendingReplyBySession: {},
    pendingOutgoingBySession: {},
  });

  return { serverId, session, turns, key };
}

describe('Agy Real-Time Live Stream Preview', () => {
  beforeEach(() => {
    localStorage.clear();
    clearAllPendingReplyTimers();
    useI18nStore.getState().resetI18nState();
    useReviewStore.getState().resetAll();
    useWorkbenchStore.setState({
      servers: {},
      serverOrder: [],
      turnsCache: {},
      pendingReplyBySession: {},
      pendingOutgoingBySession: {},
    });
  });

  afterEach(() => {
    clearAllPendingReplyTimers();
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  describe('resolveLiveStreamPreview classification & anti-duplication', () => {
    it('returns preview text only during active generation and suppresses idle/dialog/persisted states', () => {
      const baseTurns = makeBaseTurns();

      expect(
        resolveLiveStreamPreview({
          session: makeSession({ status: 'running' }),
          tuiState: { status: 'thinking' },
          turns: baseTurns,
          liveStreamText: '正在检查构建日志...',
        }),
      ).toBe('正在检查构建日志...');

      // Empty text returns empty
      expect(
        resolveLiveStreamPreview({
          session: makeSession({ status: 'running' }),
          tuiState: { status: 'thinking' },
          turns: baseTurns,
          liveStreamText: '   ',
        }),
      ).toBe('');

      // Idle TUI returns empty even if stale text remains
      expect(
        resolveLiveStreamPreview({
          session: makeSession({ status: 'idle' }),
          tuiState: { status: 'idle' },
          turns: baseTurns,
          liveStreamText: '残留文本',
        }),
      ).toBe('');

      // Permission dialog suppresses preview
      expect(
        resolveLiveStreamPreview({
          session: makeSession({ status: 'running' }),
          tuiState: {
            status: 'waiting_permission',
            prompt_dialog: {
              kind: 'permission',
              title: 'Run command?',
              command_or_detail: 'rm -rf /tmp/x',
              options: [],
            },
          },
          turns: baseTurns,
          liveStreamText: 'Do you want to proceed?',
        }),
      ).toBe('');

      // Already persisted in tail assistant turn -> suppressed to guarantee zero duplication!
      const persistedTurns: Turn[] = [
        ...baseTurns,
        {
          turn_id: 'a-1',
          role: 'assistant',
          timestamp: '14:00:05',
          blocks: [
            {
              block_index: 0,
              type: 'markdown',
              raw_markdown: '构建已完成，全部测试通过！',
            },
          ],
        },
      ];
      expect(
        resolveLiveStreamPreview({
          session: makeSession({ status: 'running' }),
          tuiState: { status: 'streaming' },
          turns: persistedTurns,
          liveStreamText: '构建已完成，全部测试通过！',
        }),
      ).toBe('');
    });
  });

  describe('StreamView incremental streaming & atomic handoff', () => {
    it('transitions from ThinkingBubble to incremental LiveStreamBubble and swaps atomically on PLANNER_RESPONSE DONE with zero duplicates', () => {
      const { serverId, session, turns } = seedLiveStreamStore({
        tuiState: { status: 'thinking' },
        liveStreamText: '',
      });

      const { rerender } = render(
        <StreamView serverId={serverId} sessionName={session.name} turns={turns} />,
      );

      // Phase 1: Pure thinking -> shows ThinkingBubble, no LiveStreamBubble yet
      expect(screen.getByTestId('thinking-bubble')).toBeTruthy();
      expect(screen.queryByTestId('live-stream-bubble')).toBeNull();

      // Phase 2: First incremental live_stream.updated WS frame arrives
      act(() => {
        useWorkbenchStore.getState().handleWsEvent(serverId, {
          type: 'live_stream.updated',
          session: session.name,
          payload: {
            session: session.name,
            live_stream_text: '构建日志分析完毕，核心结论如下：',
            live_stream_updated_at: '2026-12-29T09:00:02Z',
            tui_state: { status: 'thinking' },
          },
        });
      });

      expect(screen.queryByTestId('thinking-bubble')).toBeNull();
      const liveBubble = screen.getByTestId('live-stream-bubble');
      expect(liveBubble.textContent).toContain('构建日志分析完毕，核心结论如下：');
      expect(screen.getByTestId('live-stream-cursor')).toBeTruthy();

      // Phase 3: Second incremental chunk with Markdown code block arrives
      const fullReply =
        '构建日志分析完毕，核心结论如下：\n\n```go\nfunc ok() bool { return true }\n```';
      act(() => {
        useWorkbenchStore.getState().handleWsEvent(serverId, {
          type: 'live_stream.updated',
          session: session.name,
          payload: {
            session: session.name,
            live_stream_text: fullReply,
            live_stream_updated_at: '2026-12-29T09:00:04Z',
            tui_state: { status: 'streaming' },
          },
        });
      });

      expect(screen.getByTestId('live-stream-bubble').textContent).toContain(
        'func ok() bool { return true }',
      );

      // Phase 4: Official persisted PLANNER_RESPONSE DONE turn arrives -> atomic swap, ZERO duplicate!
      const persistedTurn: Turn = {
        turn_id: 'agy-step-2',
        role: 'assistant',
        author: 'secretary',
        timestamp: '14:00:06',
        blocks: [
          {
            block_index: 0,
            type: 'markdown',
            raw_markdown: fullReply,
          },
        ],
      };

      act(() => {
        useWorkbenchStore.getState().handleWsEvent(serverId, {
          type: 'turn.appended',
          session: session.name,
          payload: {
            turn: persistedTurn,
          },
        });
      });

      const updatedTurns =
        useWorkbenchStore.getState().turnsCache[sessionCacheKey(serverId, session.name)]
          ?.turns ?? [];
      rerender(
        <StreamView
          serverId={serverId}
          sessionName={session.name}
          turns={updatedTurns}
        />,
      );

      // LiveStreamBubble MUST be gone and the reply text MUST appear exactly ONCE!
      expect(screen.queryByTestId('live-stream-bubble')).toBeNull();
      expect(screen.getAllByText(/构建日志分析完毕，核心结论如下：/)).toHaveLength(1);
    });

    it('gracefully clears preview when session returns to idle or is interrupted without persisting', () => {
      const { serverId, session, turns } = seedLiveStreamStore({
        tuiState: { status: 'streaming' },
        liveStreamText: '一半未落盘的草稿内容',
        liveStreamUpdatedAt: '2026-12-29T09:00:03Z',
      });

      render(
        <StreamView serverId={serverId} sessionName={session.name} turns={turns} />,
      );

      expect(screen.getByTestId('live-stream-bubble').textContent).toContain(
        '一半未落盘的草稿内容',
      );

      // Session transitions to idle (e.g. Esc cancel) via tui.state
      act(() => {
        useWorkbenchStore.getState().handleWsEvent(serverId, {
          type: 'tui.state',
          session: session.name,
          payload: {
            tui_state: { status: 'idle' },
          },
        });
      });

      expect(screen.queryByTestId('live-stream-bubble')).toBeNull();
      expect(screen.queryByTestId('thinking-bubble')).toBeNull();
      const cached =
        useWorkbenchStore.getState().turnsCache[sessionCacheKey(serverId, session.name)];
      expect(cached?.live_stream_text).toBe('');
    });

    it('does not hijack scrollbar when user scrolled up during streaming, and shows jump-bottom button', () => {
      const { serverId, session, turns } = seedLiveStreamStore({
        tuiState: { status: 'streaming' },
        liveStreamText: '第一段流式输出',
      });

      render(
        <StreamView serverId={serverId} sessionName={session.name} turns={turns} />,
      );

      const pane = screen.getByTestId('stream-scroll-pane');
      Object.defineProperty(pane, 'scrollHeight', { value: 1200, configurable: true });
      Object.defineProperty(pane, 'clientHeight', { value: 400, configurable: true });
      pane.scrollTop = 100;
      fireEvent.scroll(pane);

      // New streaming chunk arrives while user is scrolled up
      act(() => {
        useWorkbenchStore.getState().handleWsEvent(serverId, {
          type: 'live_stream.updated',
          session: session.name,
          payload: {
            session: session.name,
            live_stream_text: '第一段流式输出\n\n第二段流式输出',
            live_stream_updated_at: '2026-12-29T09:00:05Z',
            tui_state: { status: 'streaming' },
          },
        });
      });

      // Scroll position must remain untouched (not forced to bottom 1200)
      expect(pane.scrollTop).toBe(100);
      expect(screen.getByRole('button', { name: /最新消息|Latest|Jump to bottom/i })).toBeTruthy();
    });

    it('auto-follows bottom smoothly when user is near the bottom as streaming text grows', () => {
      const { serverId, session, turns } = seedLiveStreamStore({
        tuiState: { status: 'streaming' },
        liveStreamText: '流式首句',
      });

      render(
        <StreamView serverId={serverId} sessionName={session.name} turns={turns} />,
      );

      const pane = screen.getByTestId('stream-scroll-pane');
      let currentHeight = 800;
      Object.defineProperty(pane, 'scrollHeight', {
        get: () => currentHeight,
        configurable: true,
      });
      Object.defineProperty(pane, 'clientHeight', { value: 400, configurable: true });
      const scrollToSpy = vi.fn((opts?: ScrollToOptions | number) => {
        if (typeof opts === 'object' && opts && typeof opts.top === 'number') {
          pane.scrollTop = opts.top;
        }
      });
      pane.scrollTo = scrollToSpy as unknown as typeof pane.scrollTo;
      pane.scrollTop = 390; // within NEAR_BOTTOM_THRESHOLD_PX (96px)
      fireEvent.scroll(pane);

      currentHeight = 960;
      act(() => {
        useWorkbenchStore.getState().handleWsEvent(serverId, {
          type: 'live_stream.updated',
          session: session.name,
          payload: {
            session: session.name,
            live_stream_text: '流式首句\n\n继续增量输出更多内容...',
            live_stream_updated_at: '2026-12-29T09:00:07Z',
            tui_state: { status: 'streaming' },
          },
        });
      });

      expect(pane.scrollTop).toBe(960);
    });
  });

  describe('P1-4 precise deduplication & active-turn bypass', () => {
    it('replaces broad substring includes with exact match or >=24-char anchored prefix/suffix', () => {
      const persistedTurns: Turn[] = [
        ...makeBaseTurns(),
        {
          turn_id: 'a-1',
          role: 'assistant',
          timestamp: '14:00:05',
          blocks: [
            {
              block_index: 0,
              type: 'markdown',
              raw_markdown:
                '好的，我已经完成了 internal/daemon/live_stream.go 的代码检查，接下来准备运行全套单元测试验证修复效果。',
            },
          ],
        },
      ];

      // Short substring must NOT be considered covered
      expect(isLiveStreamCoveredByTurns('好的', persistedTurns)).toBe(false);
      expect(isLiveStreamCoveredByTurns('单元测试', persistedTurns)).toBe(false);
      // Short prefix (<24 chars) must NOT be considered covered
      expect(isLiveStreamCoveredByTurns('好的，我已经完成了', persistedTurns)).toBe(false);
      // Long non-anchored middle substring (>=24 chars) must NOT be considered covered
      expect(
        isLiveStreamCoveredByTurns(
          '我已经完成了 internal/daemon/live_stream.go 的代码检查，接下来准备',
          persistedTurns,
        ),
      ).toBe(false);

      // Exact short match IS covered
      const exactShortTurns: Turn[] = [
        ...makeBaseTurns(),
        {
          turn_id: 'a-short',
          role: 'assistant',
          timestamp: '14:00:06',
          blocks: [{ block_index: 0, type: 'markdown', raw_markdown: '好的' }],
        },
      ];
      expect(isLiveStreamCoveredByTurns('好的', exactShortTurns)).toBe(true);

      // Long anchored prefix (>=24 chars) IS covered
      expect(
        isLiveStreamCoveredByTurns(
          '好的，我已经完成了 internal/daemon/live_stream.go 的代码检查',
          persistedTurns,
        ),
      ).toBe(true);

      // Long anchored suffix (>=24 chars) IS covered
      expect(
        isLiveStreamCoveredByTurns(
          'internal/daemon/live_stream.go 的代码检查，接下来准备运行全套单元测试验证修复效果。',
          persistedTurns,
        ),
      ).toBe(true);
    });

    it('bypasses coverage check when pendingReply is on baselineAssistantTurnId or tailTurn has a running tool call', () => {
      const prevRoundTurns: Turn[] = [
        ...makeBaseTurns(),
        {
          turn_id: 'a-prev',
          role: 'assistant',
          timestamp: '14:00:05',
          blocks: [{ block_index: 0, type: 'markdown', raw_markdown: '好的' }],
        },
      ];

      // Without pendingReply/baselineAssistantTurnId, exact match with tail turn is suppressed
      expect(
        resolveLiveStreamPreview({
          session: makeSession({ status: 'running' }),
          tuiState: { status: 'streaming' },
          turns: prevRoundTurns,
          liveStreamText: '好的',
        }),
      ).toBe('');

      // With pendingReply active and tail assistant turn still equal to baselineAssistantTurnId,
      // consecutive identical short reply ("好的") MUST NOT be swallowed!
      expect(
        resolveLiveStreamPreview({
          session: makeSession({ status: 'running' }),
          tuiState: { status: 'streaming' },
          turns: prevRoundTurns,
          liveStreamText: '好的',
          pendingReply: true,
          baselineAssistantTurnId: 'a-prev',
        }),
      ).toBe('好的');

      // Multi-step turn with a running tool call MUST NOT be swallowed by coverage check
      const runningToolTurns: Turn[] = [
        ...makeBaseTurns(),
        {
          turn_id: 'a-running',
          role: 'assistant',
          timestamp: '14:00:08',
          blocks: [
            { block_index: 0, type: 'markdown', raw_markdown: '好的' },
            {
              block_index: 1,
              type: 'tool_group',
              raw_markdown: '',
              tool_calls: [
                {
                  id: 'tc-1',
                  name: 'run_command',
                  summary: 'go test ./...',
                  status: 'running',
                },
              ],
            },
          ],
        },
      ];
      expect(
        resolveLiveStreamPreview({
          session: makeSession({ status: 'running' }),
          tuiState: { status: 'tool_running' },
          turns: runningToolTurns,
          liveStreamText: '好的',
        }),
      ).toBe('好的');

      // Also verify WS live_stream.updated respects baselineAssistantTurnId bypass
      const { serverId, session, key } = seedLiveStreamStore({
        tuiState: { status: 'streaming' },
        turns: prevRoundTurns,
        liveStreamText: '',
      });
      useWorkbenchStore.setState({
        pendingReplyBySession: {
          [key]: {
            sentAt: Date.now(),
            baselineAssistantTurnId: 'a-prev',
            sawActiveTui: true,
          },
        },
      });
      act(() => {
        useWorkbenchStore.getState().handleWsEvent(serverId, {
          type: 'live_stream.updated',
          session: session.name,
          payload: {
            session: session.name,
            live_stream_text: '好的',
            live_stream_updated_at: '2026-12-29T09:00:10Z',
            tui_state: { status: 'streaming' },
          },
        });
      });
      expect(useWorkbenchStore.getState().turnsCache[key]?.live_stream_text).toBe('好的');
    });
  });

  describe('P2-2 settle poll stability, disconnect/control cleanup & smooth scroll guard', () => {
    it('does not reset settle poll timer on incremental live_stream chunks and pauses when disconnected', () => {
      vi.useFakeTimers();
      const { serverId, session, turns } = seedLiveStreamStore({
        tuiState: { status: 'streaming' },
        liveStreamText: '初始片段',
      });
      const syncSpy = vi.fn().mockResolvedValue(undefined);
      useWorkbenchStore.setState({
        syncActiveSessionTurns: syncSpy,
      });

      render(
        <StreamView serverId={serverId} sessionName={session.name} turns={turns} />,
      );

      // Stream chunks arrive every 600ms (< 1800ms settle poll interval).
      // Because the effect depends on boolean hasLiveStreamPreview rather than the string,
      // the interval MUST NOT reset and MUST fire once at 1800ms.
      act(() => {
        vi.advanceTimersByTime(600);
        useWorkbenchStore.getState().handleWsEvent(serverId, {
          type: 'live_stream.updated',
          session: session.name,
          payload: {
            session: session.name,
            live_stream_text: '初始片段 + 增量 1',
            live_stream_updated_at: '2026-12-29T09:00:01Z',
            tui_state: { status: 'streaming' },
          },
        });
        vi.advanceTimersByTime(600);
        useWorkbenchStore.getState().handleWsEvent(serverId, {
          type: 'live_stream.updated',
          session: session.name,
          payload: {
            session: session.name,
            live_stream_text: '初始片段 + 增量 2',
            live_stream_updated_at: '2026-12-29T09:00:02Z',
            tui_state: { status: 'streaming' },
          },
        });
        vi.advanceTimersByTime(700);
      });

      expect(syncSpy).toHaveBeenCalledTimes(1);

      // When server disconnects, settle poll MUST pause immediately (0 calls while disconnected).
      act(() => {
        useWorkbenchStore.setState((s) => ({
          servers: {
            ...s.servers,
            [serverId]: {
              ...s.servers[serverId],
              connectionStatus: 'disconnected',
            },
          },
        }));
      });
      act(() => {
        vi.advanceTimersByTime(6000);
      });

      expect(syncSpy).toHaveBeenCalledTimes(1);
    });

    it('uses smooth scroll only when live-stream bubble first appears and sets scrollTop directly on incremental chunks', () => {
      const { serverId, session, turns } = seedLiveStreamStore({
        tuiState: { status: 'thinking' },
        liveStreamText: '',
      });

      render(
        <StreamView serverId={serverId} sessionName={session.name} turns={turns} />,
      );

      const pane = screen.getByTestId('stream-scroll-pane');
      let currentHeight = 800;
      Object.defineProperty(pane, 'scrollHeight', {
        get: () => currentHeight,
        configurable: true,
      });
      Object.defineProperty(pane, 'clientHeight', { value: 400, configurable: true });
      const scrollToSpy = vi.fn((opts?: ScrollToOptions | number) => {
        if (typeof opts === 'object' && opts && typeof opts.top === 'number') {
          pane.scrollTop = opts.top;
        }
      });
      pane.scrollTo = scrollToSpy as unknown as typeof pane.scrollTo;
      pane.scrollTop = 390;
      fireEvent.scroll(pane);

      // First appearance: '' -> non-empty should use smooth scroll once.
      currentHeight = 900;
      act(() => {
        useWorkbenchStore.getState().handleWsEvent(serverId, {
          type: 'live_stream.updated',
          session: session.name,
          payload: {
            session: session.name,
            live_stream_text: '第一段流式正文',
            live_stream_updated_at: '2026-12-29T09:00:02Z',
            tui_state: { status: 'streaming' },
          },
        });
      });

      expect(scrollToSpy).toHaveBeenCalledTimes(1);
      expect(scrollToSpy).toHaveBeenCalledWith({ top: 900, behavior: 'smooth' });

      // Incremental chunk: non-empty -> non-empty should NOT call scrollTo smooth again,
      // and should directly set el.scrollTop = el.scrollHeight.
      scrollToSpy.mockClear();
      currentHeight = 1050;
      act(() => {
        useWorkbenchStore.getState().handleWsEvent(serverId, {
          type: 'live_stream.updated',
          session: session.name,
          payload: {
            session: session.name,
            live_stream_text: '第一段流式正文\n\n第二段增量内容',
            live_stream_updated_at: '2026-12-29T09:00:04Z',
            tui_state: { status: 'streaming' },
          },
        });
      });

      expect(scrollToSpy).not.toHaveBeenCalled();
      expect(pane.scrollTop).toBe(1050);
    });

    it('immediately clears live_stream_text on controlSession interrupt/shelve/close and WS disconnect', async () => {
      // 1. controlSession('interrupt' | 'shelve' | 'close') clears live_stream_text immediately
      await useWorkbenchStore.getState().enterDemoMode();
      const demoServerId = useWorkbenchStore.getState().selectedServerId;
      const demoKey = sessionCacheKey(demoServerId, 'secretary');
      const client = getDaemonClient(demoServerId)!;

      for (const action of ['interrupt', 'shelve', 'close'] as const) {
        useWorkbenchStore.setState((s) => ({
          activeSessionName: 'secretary',
          turnsCache: {
            ...s.turnsCache,
            [demoKey]: {
              ...(s.turnsCache[demoKey] ?? {
                session: 'secretary',
                engine: 'agy',
                turns: makeBaseTurns(),
                tui_state: { status: 'streaming' },
              }),
              tui_state: { status: 'streaming' },
              live_stream_text: `正在生成的回复 (${action})`,
              live_stream_updated_at: '2026-12-29T09:00:05Z',
            },
          },
        }));
        vi.spyOn(client, 'controlSession').mockResolvedValueOnce({ ok: true });

        await useWorkbenchStore.getState().controlSession(action);

        const cached = useWorkbenchStore.getState().turnsCache[demoKey];
        expect(cached?.live_stream_text).toBe('');
        expect(cached?.live_stream_updated_at).toBe('');
      }

      // 2. WS disconnect callback clears live_stream_text for all cached sessions on that server
      let capturedStatusCb: ((connected: boolean) => void) | undefined;
      vi.spyOn(HttpDaemonClient.prototype, 'getState').mockResolvedValue({
        server: {
          server_id: 'srv-ws-drop',
          hostname: 'devbox',
          platform: 'linux',
          version: '2.0.0',
          home: '/home/dev/.curia',
        },
        sessions: [makeSession()],
        decisions: [],
        todos: [],
        reminders: [],
        updated_at: '2026-12-29T09:00:00Z',
      });
      vi.spyOn(HttpDaemonClient.prototype, 'getSessionTurns').mockResolvedValue({
        session: 'secretary',
        engine: 'agy',
        turns: makeBaseTurns(),
        tui_state: { status: 'streaming' },
        live_stream_text: '断线前的流式预览',
        live_stream_updated_at: '2026-12-29T09:00:06Z',
      });
      vi.spyOn(HttpDaemonClient.prototype, 'getSessionInspector').mockResolvedValue({
        session: 'secretary',
        worker_meta: { name: 'secretary' },
        steps: [],
        subtasks: [],
        children: [],
        git_diff: { repo_dir: '/tmp', files: [] },
        reports: [],
        leftovers: [],
      });
      vi.spyOn(HttpDaemonClient.prototype, 'subscribeEvents').mockImplementation(
        (_onEvent, onStatus) => {
          capturedStatusCb = onStatus;
          return () => {};
        },
      );

      await useWorkbenchStore.getState().switchServer(
        {
          id: 'srv-ws-drop',
          name: 'WS Drop Test',
          kind: 'direct_url',
          url: 'http://127.0.0.1:17830',
          token: 'tok',
        },
        { skipAutoBootstrap: true },
      );

      const wsKey = sessionCacheKey('srv-ws-drop', 'secretary');
      useWorkbenchStore.setState((s) => ({
        turnsCache: {
          ...s.turnsCache,
          [wsKey]: {
            ...(s.turnsCache[wsKey] ?? {
              session: 'secretary',
              engine: 'agy',
              turns: makeBaseTurns(),
              tui_state: { status: 'streaming' },
            }),
            live_stream_text: '断线前的流式预览',
            live_stream_updated_at: '2026-12-29T09:00:06Z',
          },
        },
      }));
      expect(capturedStatusCb).toBeDefined();
      expect(useWorkbenchStore.getState().turnsCache[wsKey]?.live_stream_text).toBe(
        '断线前的流式预览',
      );

      // Fire WS disconnect -> connectionStatus becomes disconnected and live_stream_text clears!
      act(() => {
        capturedStatusCb?.(false);
      });

      expect(
        useWorkbenchStore.getState().servers['srv-ws-drop']?.connectionStatus,
      ).toBe('disconnected');
      expect(useWorkbenchStore.getState().turnsCache[wsKey]?.live_stream_text).toBe('');
      expect(
        useWorkbenchStore.getState().turnsCache[wsKey]?.live_stream_updated_at,
      ).toBe('');
    });
  });
});
