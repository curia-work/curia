import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, render, screen } from '@testing-library/react';
import { StreamView } from '../src/components/StreamView';
import { useI18nStore } from '../src/i18n';
import { useReviewStore } from '../src/review/reviewStore';
import {
  clearAllPendingReplyTimers,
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
});
