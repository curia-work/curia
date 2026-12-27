import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../src/App';
import { HttpDaemonClient } from '../src/api/client';
import { BUILTIN_MESSAGES, type BuiltinLocaleId, useI18nStore } from '../src/i18n';
import { useReviewStore } from '../src/review/reviewStore';
import { getDaemonClient, useWorkbenchStore } from '../src/store/workbenchStore';
import type { SessionTurnsResponse, Turn } from '../src/types/protocol';

describe('Workbench 7-Item Polish UX & Real-Time Sync', () => {
  beforeEach(() => {
    localStorage.clear();
    useI18nStore.getState().resetI18nState();
    useReviewStore.getState().resetAll();
    delete window.desktopBridge;
    useWorkbenchStore.setState({
      settingsModalOpen: false,
      settingsTab: 'appearance',
      leftSidebarOpen: true,
      rightInspectorOpen: true,
      outlineOpen: true,
      focusOnly: false,
      memoryInsightsOpen: false,
      simModalOpen: false,
      addServerModalOpen: false,
      terminalMode: 'closed',
      preferredTerminalMode: 'bottom',
      themePreference: 'dark',
      theme: 'dark',
    });
  });

  afterEach(() => {
    vi.restoreAllMocks();
    delete window.desktopBridge;
  });

  it('Req 1: turns.updated WS event incrementally syncs new turns without jitter and refetches full turns on transcript path rollover', async () => {
    await useWorkbenchStore.getState().enterDemoMode();
    const state0 = useWorkbenchStore.getState();
    const sid = state0.selectedServerId;
    const client = getDaemonClient(sid)!;
    const key = `${sid}::secretary`;

    const existingTurn: Turn = {
      turn_id: 't-1',
      role: 'user',
      timestamp: '2026-12-27T10:00:00Z',
      blocks: [{ block_index: 0, type: 'markdown', raw_markdown: 'Hi secretary' }],
    };
    const initialCache: SessionTurnsResponse = {
      session: 'secretary',
      engine: 'agy',
      path: '/tmp/agy/brain/conv-1/transcript.jsonl',
      turns: [existingTurn],
      tui_state: { status: 'idle' },
      next_after: 'offset:100',
      offset: 100,
    };

    useWorkbenchStore.setState((s) => ({
      activeSessionName: 'secretary',
      turnsCache: { ...s.turnsCache, [key]: initialCache },
    }));

    const replyTurn: Turn = {
      turn_id: 't-2',
      role: 'assistant',
      timestamp: '2026-12-27T10:00:02Z',
      blocks: [{ block_index: 0, type: 'markdown', raw_markdown: '实时回复已送达' }],
    };

    const getTurnsSpy = vi
      .spyOn(client, 'getSessionTurns')
      .mockResolvedValueOnce({
        session: 'secretary',
        engine: 'agy',
        path: '/tmp/agy/brain/conv-1/transcript.jsonl',
        turns: [replyTurn],
        tui_state: { status: 'idle' },
        next_after: 'offset:240',
        offset: 240,
      });

    // Trigger turns.updated WS event
    useWorkbenchStore.getState().handleWsEvent(sid, {
      type: 'turns.updated',
      session: 'secretary',
      payload: { session: 'secretary', reason: 'fswatch' },
    });

    await waitFor(() => {
      expect(getTurnsSpy).toHaveBeenCalledWith('secretary', { after: 'offset:100' });
    });
    await waitFor(() => {
      const updated = useWorkbenchStore.getState().turnsCache[key];
      expect(updated?.turns).toHaveLength(2);
      // Structural sharing: unchanged first turn keeps exact object identity (zero jitter)
      expect(updated?.turns[0]).toBe(existingTurn);
      expect(updated?.turns[1]).toEqual(replyTurn);
      expect(updated?.next_after).toBe('offset:240');
    });

    // Rollover to a new transcript path: delta returns new path -> store performs full refetch without `after`
    const rolloverFullTurn: Turn = {
      turn_id: 't-new-1',
      role: 'assistant',
      timestamp: '2026-12-27T10:05:00Z',
      blocks: [{ block_index: 0, type: 'markdown', raw_markdown: '新会话第一条消息' }],
    };
    getTurnsSpy
      .mockResolvedValueOnce({
        session: 'secretary',
        engine: 'agy',
        path: '/tmp/agy/brain/conv-2/transcript.jsonl',
        turns: [],
        tui_state: { status: 'idle' },
        next_after: 'offset:300',
        offset: 300,
      })
      .mockResolvedValueOnce({
        session: 'secretary',
        engine: 'agy',
        path: '/tmp/agy/brain/conv-2/transcript.jsonl',
        turns: [rolloverFullTurn],
        tui_state: { status: 'idle' },
        next_after: 'offset:300',
        offset: 300,
      });

    useWorkbenchStore.getState().handleWsEvent(sid, {
      type: 'turns.updated',
      session: 'secretary',
      payload: { session: 'secretary', reason: 'stat' },
    });

    await waitFor(() => {
      const rolled = useWorkbenchStore.getState().turnsCache[key];
      expect(rolled?.path).toBe('/tmp/agy/brain/conv-2/transcript.jsonl');
      expect(rolled?.turns).toEqual([rolloverFullTurn]);
    });
    expect(getTurnsSpy).toHaveBeenLastCalledWith('secretary');
  });

  it('Req 2: BottomStatusBar and RightInspector render 5h/7d remaining % and reset time from structured quota.buckets and flat fields', async () => {
    render(<App />);
    await screen.findByTestId('bottom-statusbar');

    const sid = useWorkbenchStore.getState().selectedServerId;

    // 1. Structured quota.buckets ONLY (no flat agy_5h_used_pct / agy_7d_used_pct)
    act(() => {
      const cur = useWorkbenchStore.getState().servers[sid];
      useWorkbenchStore.setState({
        servers: {
          ...useWorkbenchStore.getState().servers,
          [sid]: {
            ...cur,
            state: {
              ...cur.state!,
              cost: {
                today_usd: 1.25,
                quota: {
                  engine: 'agy',
                  stale: false,
                  buckets: [
                    {
                      id: 'gemini-5h',
                      label: '5h',
                      remaining_fraction: 0.72,
                      remaining_pct: 72,
                      reset_time: '2026-12-27T18:30:00Z',
                    },
                    {
                      id: 'gemini-weekly',
                      label: '7d',
                      remaining_fraction: 0.22,
                      remaining_pct: 22,
                      reset_time: '2027-01-03T00:00:00Z',
                    },
                  ],
                },
              },
            },
          },
        },
      });
    });

    await waitFor(() => {
      expect(screen.getByTestId('statusbar-quota-5h-pct')).toHaveTextContent('72%');
      expect(screen.getByTestId('statusbar-quota-7d-pct')).toHaveTextContent('22%');
    });
    expect(screen.getByTestId('statusbar-quota-5h')).toHaveAttribute('data-severity', 'good');
    expect(screen.getByTestId('statusbar-quota-7d')).toHaveAttribute('data-severity', 'warn');

    const insp5h = screen.getByTestId('inspector-quota-5h');
    const insp7d = screen.getByTestId('inspector-quota-7d');
    expect(insp5h).toHaveTextContent('72%');
    expect(insp5h).toHaveTextContent('重置');
    expect(insp7d).toHaveTextContent('22%');
    expect(insp7d).toHaveTextContent('重置');

    // 2. Flat fields via cost_today fallback (cost undefined)
    act(() => {
      const cur = useWorkbenchStore.getState().servers[sid];
      useWorkbenchStore.setState({
        servers: {
          ...useWorkbenchStore.getState().servers,
          [sid]: {
            ...cur,
            state: {
              ...cur.state!,
              cost: undefined as unknown as NonNullable<typeof cur.state>['cost'],
              cost_today: {
                today_usd: 2.5,
                agy_5h_used_pct: 90,
                agy_5h_reset_at: '2026-12-27T19:00:00Z',
                agy_7d_used_pct: 35,
                agy_7d_reset_at: '2027-01-03T00:00:00Z',
              },
            },
          },
        },
      });
    });

    await waitFor(() => {
      expect(screen.getByTestId('statusbar-quota-5h-pct')).toHaveTextContent('10%');
      expect(screen.getByTestId('statusbar-quota-7d-pct')).toHaveTextContent('65%');
    });
    expect(screen.getByTestId('statusbar-quota-5h')).toHaveAttribute('data-severity', 'low');
    expect(screen.getByTestId('inspector-quota-5h')).toHaveTextContent('10%');
    expect(screen.getByTestId('inspector-quota-7d')).toHaveTextContent('65%');
  });

  it('Req 3: ChatImageThumb builds tokenized /api/files/image preview URL and opens Lightbox on click', async () => {
    const httpClient = new HttpDaemonClient({
      serverId: 'srv-img',
      baseUrl: 'http://127.0.0.1:17830',
      token: 'tok-secret-99',
    });
    const agyImgPath = '/home/dev/.gemini/antigravity-cli/brain/conv-abc/.user_uploaded/screenshot.png';
    const previewUrl = httpClient.getImagePreviewUrl(agyImgPath);
    expect(previewUrl).toBe(
      `http://127.0.0.1:17830/api/files/image?path=${encodeURIComponent(agyImgPath)}&token=tok-secret-99`,
    );

    render(<App />);
    await screen.findByTestId('bottom-statusbar');

    const sid = useWorkbenchStore.getState().selectedServerId;
    const client = getDaemonClient(sid)!;
    const origGetImagePreviewUrl = client.getImagePreviewUrl;
    client.getImagePreviewUrl = (p: string) => httpClient.getImagePreviewUrl(p);

    try {
      const key = `${sid}::secretary`;
      act(() => {
        const cur = useWorkbenchStore.getState().turnsCache[key];
        useWorkbenchStore.setState({
          turnsCache: {
            ...useWorkbenchStore.getState().turnsCache,
            [key]: {
              ...(cur ?? {
                session: 'secretary',
                engine: 'agy',
                turns: [],
                tui_state: { status: 'idle' },
              }),
              turns: [
                {
                  turn_id: 't-img-1',
                  role: 'user',
                  timestamp: '2026-12-27T11:00:00Z',
                  blocks: [
                    {
                      block_index: 0,
                      type: 'markdown',
                      raw_markdown: `看这张截图\n\n附图：\n- ${agyImgPath}`,
                    },
                  ],
                },
              ],
            },
          },
        });
      });

      const thumbBtn = await screen.findByRole('button', { name: /预览附图 screenshot\.png/ });
      const imgEl = within(thumbBtn).getByRole('img', { name: 'screenshot.png' });
      expect(imgEl).toHaveAttribute('src', previewUrl);

      // Click thumbnail -> opens Lightbox modal with zoomed image
      fireEvent.click(thumbBtn);
      const lightbox = await screen.findByRole('dialog');
      expect(within(lightbox).getByRole('img', { name: 'screenshot.png' })).toHaveAttribute(
        'src',
        previewUrl,
      );
    } finally {
      client.getImagePreviewUrl = origGetImagePreviewUrl;
    }
  });

  it('Req 4 & Req 5: Decision Queue shows default-collapsed Backlog/Notes with 4-locale i18n, and To-Do card starts collapsed with badge and complete button', async () => {
    // Verify 4-locale i18n keys for Backlog, Notes, and Quota remaining
    const locales: BuiltinLocaleId[] = ['zh-CN', 'en', 'fr', 'ru'];
    for (const loc of locales) {
      const dict = BUILTIN_MESSAGES[loc];
      expect(dict['inspector.queueBacklogTitle']).toBeTruthy();
      expect(dict['inspector.queueIdeasTitle']).toBeTruthy();
      expect(dict['inspector.quotaRemaining']).toBeTruthy();
    }
    expect(BUILTIN_MESSAGES['zh-CN']['inspector.queueBacklogTitle']).toBe('搁置');
    expect(BUILTIN_MESSAGES['zh-CN']['inspector.queueIdeasTitle']).toBe('记录');

    render(<App />);
    await screen.findByTestId('bottom-statusbar');

    const sid = useWorkbenchStore.getState().selectedServerId;
    act(() => {
      const cur = useWorkbenchStore.getState().servers[sid];
      useWorkbenchStore.setState({
        servers: {
          ...useWorkbenchStore.getState().servers,
          [sid]: {
            ...cur,
            state: {
              ...cur.state!,
              queue: {
                todo: [],
                doing: [],
                later: [
                  { num: 21, worker: 'w-cache', text: '评估 Redis 缓存分片' },
                  { num: 22, text: '重构旧日志格式' },
                ],
                ideas: [{ num: 31, text: '考虑支持键盘宏快捷键' }],
              },
              todos: [
                {
                  id: 'todo-99',
                  number: 99,
                  text: '确认发版说明',
                  status: 'open',
                },
              ],
            },
          },
        },
      });
    });

    // Req 4: Backlog & Notes start collapsed under Decision Queue
    const backlogToggle = await screen.findByTestId('decision-backlog-toggle');
    const ideasToggle = screen.getByTestId('decision-ideas-toggle');
    expect(backlogToggle).toHaveAttribute('aria-expanded', 'false');
    expect(backlogToggle).toHaveTextContent('搁置');
    expect(backlogToggle).toHaveTextContent('(2)');
    expect(ideasToggle).toHaveAttribute('aria-expanded', 'false');
    expect(ideasToggle).toHaveTextContent('记录');
    expect(ideasToggle).toHaveTextContent('(1)');
    expect(screen.queryByTestId('decision-backlog-list')).not.toBeInTheDocument();
    expect(screen.queryByTestId('decision-ideas-list')).not.toBeInTheDocument();

    // Expand & collapse Backlog
    fireEvent.click(backlogToggle);
    expect(backlogToggle).toHaveAttribute('aria-expanded', 'true');
    expect(screen.getByTestId('decision-backlog-list')).toHaveTextContent('评估 Redis 缓存分片');
    fireEvent.click(backlogToggle);
    expect(screen.queryByTestId('decision-backlog-list')).not.toBeInTheDocument();

    // Expand Notes
    fireEvent.click(ideasToggle);
    expect(ideasToggle).toHaveAttribute('aria-expanded', 'true');
    expect(screen.getByTestId('decision-ideas-list')).toHaveTextContent('考虑支持键盘宏快捷键');

    // Req 5: To-Do card starts collapsed, keeps count badge visible, expands to reveal item & complete check button
    const todosToggle = screen.getByTestId('inspector-todos-toggle');
    expect(todosToggle).toHaveAttribute('aria-expanded', 'false');
    expect(todosToggle).toHaveTextContent('1');
    expect(screen.queryByText('确认发版说明')).not.toBeInTheDocument();

    fireEvent.click(todosToggle);
    expect(todosToggle).toHaveAttribute('aria-expanded', 'true');
    expect(screen.getByText('确认发版说明')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '完成待办 #99' })).toBeInTheDocument();

    fireEvent.click(todosToggle);
    expect(todosToggle).toHaveAttribute('aria-expanded', 'false');
    expect(screen.queryByText('确认发版说明')).not.toBeInTheDocument();
  });

  it('Req 6: createShellTab resolves undefined cwd ($HOME) for secretary / ~/.curia state dir and project dir for regular workers', async () => {
    await useWorkbenchStore.getState().enterDemoMode();
    const sid = useWorkbenchStore.getState().selectedServerId;
    const client = getDaemonClient(sid)!;
    const createShellSpy = vi.spyOn(client, 'createShell');

    const cur = useWorkbenchStore.getState().servers[sid];
    const baseSess = cur.state!.sessions[0];
    useWorkbenchStore.setState({
      servers: {
        ...useWorkbenchStore.getState().servers,
        [sid]: {
          ...cur,
          state: {
            ...cur.state!,
            server: { ...cur.state!.server, home: '/home/dev/.curia' },
            sessions: [
              {
                ...baseSess,
                name: 'secretary',
                role: 'secretary',
                engine: 'agy',
                status: 'idle',
                dir: '/home/dev/.curia',
              },
              {
                ...baseSess,
                name: 'w-proj',
                role: 'worker',
                engine: 'claude',
                status: 'running',
                dir: '/home/dev/github/curia',
              },
              {
                ...baseSess,
                name: 'w-state-dir',
                role: 'worker',
                engine: 'claude',
                status: 'idle',
                dir: '/home/dev/.curia',
              },
            ],
          },
        },
      },
    });

    // 1. Secretary session -> cwd: undefined (daemon resolves to $HOME)
    useWorkbenchStore.setState({ activeSessionName: 'secretary' });
    await useWorkbenchStore.getState().createShellTab();
    expect(createShellSpy).toHaveBeenLastCalledWith(
      expect.objectContaining({ cwd: undefined }),
    );

    // 2. Worker whose dir equals ~/.curia state dir -> cwd: undefined
    useWorkbenchStore.setState({ activeSessionName: 'w-state-dir' });
    await useWorkbenchStore.getState().createShellTab();
    expect(createShellSpy).toHaveBeenLastCalledWith(
      expect.objectContaining({ cwd: undefined }),
    );

    // 3. Regular project worker -> keeps project directory
    useWorkbenchStore.setState({ activeSessionName: 'w-proj' });
    await useWorkbenchStore.getState().createShellTab();
    expect(createShellSpy).toHaveBeenLastCalledWith(
      expect.objectContaining({ cwd: '/home/dev/github/curia' }),
    );
  });
});
