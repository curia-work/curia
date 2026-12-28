import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { DaemonHttpError } from '../src/api/client';
import { MemoryInsightsDrawer } from '../src/components/MemoryInsightsDrawer';
import { SessionMoreMenu } from '../src/components/SessionMoreMenu';
import { TidyMemoryConfirmDialog } from '../src/components/TidyMemoryConfirmDialog';
import { useI18nStore } from '../src/i18n';
import { useReviewStore } from '../src/review/reviewStore';
import {
  clearAllPendingOutgoingTimers,
  clearAllPendingReplyTimers,
  getDaemonClient,
  useWorkbenchStore,
} from '../src/store/workbenchStore';
import type { SessionSummary, TidySecretaryMemoryResponse } from '../src/types/protocol';

function setSessionsOnActiveServer(sessions: SessionSummary[]): string {
  const st = useWorkbenchStore.getState();
  const sid = st.selectedServerId;
  const entry = st.servers[sid];
  useWorkbenchStore.setState({
    servers: {
      ...st.servers,
      [sid]: {
        ...entry,
        connectionStatus: 'connected',
        state: {
          ...entry.state!,
          sessions,
        },
      },
    },
  });
  return sid;
}

describe('One-click tidy secretary memory UX (2A dual entry + confirm dialog)', () => {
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
  });

  it('opens confirm dialog from MemoryInsightsDrawer header, supports Esc and Cancel without closing drawer', async () => {
    setSessionsOnActiveServer([
      { name: 'secretary', role: 'secretary', engine: 'agy', status: 'idle', dir: '/tmp/home' },
      { name: 'w-done', role: 'worker', engine: 'claude', status: 'done', dir: '/tmp/proj' },
    ]);

    act(() => {
      useWorkbenchStore.getState().openMemoryInsights('memory');
    });

    render(
      <>
        <MemoryInsightsDrawer />
        <TidyMemoryConfirmDialog />
      </>,
    );

    const tidyBtn = screen.getByTestId('memory-tidy-btn');
    expect(tidyBtn).not.toBeDisabled();
    fireEvent.click(tidyBtn);

    const dialog = screen.getByTestId('tidy-memory-confirm-dialog');
    expect(dialog).toHaveAttribute('role', 'dialog');
    expect(dialog).toHaveAttribute('aria-modal', 'true');
    expect(within(dialog).getByText(/GEMINI\.md/)).toBeInTheDocument();
    expect(within(dialog).getByText(/secretary-notes\.md/)).toBeInTheDocument();
    expect(within(dialog).getByText(/curia start --new -d/)).toBeInTheDocument();
    expect(screen.queryByTestId('tidy-memory-active-workers-notice')).not.toBeInTheDocument();

    // Esc closes ONLY the confirm dialog, keeping MemoryInsightsDrawer open
    fireEvent.keyDown(window, { key: 'Escape' });
    expect(screen.queryByTestId('tidy-memory-confirm-dialog')).not.toBeInTheDocument();
    expect(useWorkbenchStore.getState().memoryInsightsOpen).toBe(true);

    // Re-open and cancel via Cancel button
    fireEvent.click(screen.getByTestId('memory-tidy-btn'));
    expect(screen.getByTestId('tidy-memory-confirm-dialog')).toBeInTheDocument();
    fireEvent.click(screen.getByTestId('tidy-memory-cancel-btn'));
    expect(screen.queryByTestId('tidy-memory-confirm-dialog')).not.toBeInTheDocument();
    expect(useWorkbenchStore.getState().memoryInsightsOpen).toBe(true);
  });

  it('opens confirm dialog from SessionMoreMenu and displays running worker warning notice', () => {
    setSessionsOnActiveServer([
      { name: 'secretary', role: 'secretary', engine: 'agy', status: 'idle', dir: '/tmp/home' },
      { name: 'w-run-1', role: 'worker', engine: 'claude', status: 'running', dir: '/tmp/proj' },
      { name: 'w-wait-2', role: 'worker', engine: 'agy', status: 'needs_attention', raw_state: 'WAITING', dir: '/tmp/proj' },
      { name: 'w-done', role: 'worker', engine: 'claude', status: 'done', dir: '/tmp/proj' },
    ]);

    render(
      <>
        <SessionMoreMenu />
        <TidyMemoryConfirmDialog />
      </>,
    );

    // Open More menu
    fireEvent.click(screen.getByLabelText('更多与设置'));
    const menuItem = screen.getByTestId('more-menu-tidy-memory');
    expect(menuItem).not.toBeDisabled();

    fireEvent.click(menuItem);

    const dialog = screen.getByTestId('tidy-memory-confirm-dialog');
    expect(dialog).toBeInTheDocument();

    const notice = screen.getByTestId('tidy-memory-active-workers-notice');
    expect(notice).toHaveTextContent('当前检测到 2 个在跑 Worker');
    expect(notice).toHaveTextContent('不会自动换新会话');
  });

  it('dispatches tidy on confirm, closes drawer, switches active session to secretary, and shows rotate toast', async () => {
    const sid = setSessionsOnActiveServer([
      { name: 'secretary', role: 'secretary', engine: 'agy', status: 'idle', dir: '/tmp/home' },
      { name: 'w-other', role: 'worker', engine: 'claude', status: 'done', dir: '/tmp/proj' },
    ]);
    // Start user on worker session inside MemoryInsightsDrawer
    await act(async () => {
      await useWorkbenchStore.getState().selectSession(sid, 'w-other');
      useWorkbenchStore.getState().openMemoryInsights('memory');
    });

    const client = getDaemonClient(sid)!;
    const tidySpy = vi.spyOn(client, 'tidySecretaryMemory').mockResolvedValue({
      ok: true,
      dispatched: true,
      rotate_session: true,
      active_workers: 0,
      will_rotate: true,
      session: 'secretary',
      via: 'umb',
    });

    render(
      <>
        <MemoryInsightsDrawer />
        <TidyMemoryConfirmDialog />
      </>,
    );

    fireEvent.click(screen.getByTestId('memory-tidy-btn'));
    fireEvent.click(screen.getByTestId('tidy-memory-confirm-btn'));

    await waitFor(() => {
      expect(tidySpy).toHaveBeenCalledWith({ rotate_session: true });
    });

    await waitFor(() => {
      const st = useWorkbenchStore.getState();
      expect(st.tidyMemoryDialogOpen).toBe(false);
      expect(st.memoryInsightsOpen).toBe(false);
      expect(st.activeSessionName).toBe('secretary');
      expect(st.toast?.kind).toBe('success');
      expect(st.toast?.message).toContain('自动换新会话');
    });
  });

  it('shows active-workers toast when backend returns will_rotate=false with active_workers > 0', async () => {
    const sid = setSessionsOnActiveServer([
      { name: 'secretary', role: 'secretary', engine: 'agy', status: 'idle', dir: '/tmp/home' },
      { name: 'w-1', role: 'worker', engine: 'claude', status: 'running', dir: '/tmp/proj' },
      { name: 'w-2', role: 'worker', engine: 'claude', status: 'running', dir: '/tmp/proj' },
    ]);

    const client = getDaemonClient(sid)!;
    vi.spyOn(client, 'tidySecretaryMemory').mockResolvedValue({
      ok: true,
      dispatched: true,
      rotate_session: true,
      active_workers: 2,
      will_rotate: false,
      session: 'secretary',
      via: 'umb',
    });

    act(() => {
      useWorkbenchStore.getState().openTidyMemoryDialog(sid);
    });

    render(<TidyMemoryConfirmDialog />);
    fireEvent.click(screen.getByTestId('tidy-memory-confirm-btn'));

    await waitFor(() => {
      const toast = useWorkbenchStore.getState().toast;
      expect(toast?.kind).toBe('success');
      expect(toast?.message).toContain('检测到 2 个在跑任务');
      expect(toast?.message).toContain('暂不换会话');
    });
  });

  it('disables both entry buttons with clear hint when secretary is exited or server disconnected', () => {
    const sid = setSessionsOnActiveServer([
      { name: 'secretary', role: 'secretary', engine: 'agy', status: 'exited', dir: '/tmp/home' },
    ]);
    act(() => {
      useWorkbenchStore.getState().openMemoryInsights('memory');
    });

    render(
      <>
        <SessionMoreMenu />
        <MemoryInsightsDrawer />
      </>,
    );

    const drawerBtn = screen.getByTestId('memory-tidy-btn');
    expect(drawerBtn).toBeDisabled();
    expect(drawerBtn).toHaveAttribute('title', '秘书未运行');

    // Close drawer so More menu can open cleanly
    act(() => {
      useWorkbenchStore.getState().setMemoryInsightsOpen(false);
    });
    fireEvent.click(screen.getByLabelText('更多与设置'));
    const menuItem = screen.getByTestId('more-menu-tidy-memory');
    expect(menuItem).toBeDisabled();
    expect(menuItem).toHaveAttribute('title', '秘书未运行');
    expect(within(menuItem).getByText('秘书未运行')).toBeInTheDocument();

    // Now test disconnected server state
    act(() => {
      const st = useWorkbenchStore.getState();
      useWorkbenchStore.setState({
        servers: {
          ...st.servers,
          [sid]: {
            ...st.servers[sid],
            connectionStatus: 'disconnected',
            state: {
              ...st.servers[sid].state!,
              sessions: [
                { name: 'secretary', role: 'secretary', engine: 'agy', status: 'idle', dir: '/tmp/home' },
              ],
            },
          },
        },
      });
    });

    const disconnectedMenuItem = screen.getByTestId('more-menu-tidy-memory');
    expect(disconnectedMenuItem).toBeDisabled();
    expect(disconnectedMenuItem).toHaveAttribute('title', '当前服务器未连接');
  });

  it('handles 409 secretary_not_running and 409 tidy_already_in_progress gracefully with friendly toasts', async () => {
    const sid = setSessionsOnActiveServer([
      { name: 'secretary', role: 'secretary', engine: 'agy', status: 'idle', dir: '/tmp/home' },
    ]);
    const client = getDaemonClient(sid)!;

    // 1. 409 secretary_not_running
    vi.spyOn(client, 'tidySecretaryMemory').mockRejectedValueOnce(
      new DaemonHttpError(
        409,
        '/api/memory/tidy',
        JSON.stringify({ ok: false, code: 'secretary_not_running', error: 'secretary is not running' }),
      ),
    );

    act(() => {
      useWorkbenchStore.getState().openTidyMemoryDialog(sid);
    });
    render(<TidyMemoryConfirmDialog />);
    fireEvent.click(screen.getByTestId('tidy-memory-confirm-btn'));

    await waitFor(() => {
      const st = useWorkbenchStore.getState();
      expect(st.tidyMemoryDialogOpen).toBe(false);
      expect(st.toast?.kind).toBe('error');
      expect(st.toast?.message).toContain('秘书当前未运行');
    });

    // 2. 409 tidy_already_in_progress
    vi.spyOn(client, 'tidySecretaryMemory').mockRejectedValueOnce(
      new DaemonHttpError(
        409,
        '/api/memory/tidy',
        JSON.stringify({ ok: false, code: 'tidy_already_in_progress', error: 'recently triggered' }),
      ),
    );

    act(() => {
      useWorkbenchStore.getState().openTidyMemoryDialog(sid);
    });
    fireEvent.click(screen.getByTestId('tidy-memory-confirm-btn'));

    await waitFor(() => {
      const st = useWorkbenchStore.getState();
      expect(st.tidyMemoryDialogOpen).toBe(false);
      expect(st.toast?.kind).toBe('error');
      expect(st.toast?.message).toContain('刚刚已触发');
    });
  });

  it('disables confirm button and displays loading text while dispatch is in flight', async () => {
    const sid = setSessionsOnActiveServer([
      { name: 'secretary', role: 'secretary', engine: 'agy', status: 'idle', dir: '/tmp/home' },
    ]);
    const client = getDaemonClient(sid)!;

    let resolveReq!: (v: TidySecretaryMemoryResponse) => void;
    const pendingPromise = new Promise<TidySecretaryMemoryResponse>((resolve) => {
      resolveReq = resolve;
    });
    vi.spyOn(client, 'tidySecretaryMemory').mockReturnValue(pendingPromise);

    act(() => {
      useWorkbenchStore.getState().openTidyMemoryDialog(sid);
    });

    render(<TidyMemoryConfirmDialog />);
    const confirmBtn = screen.getByTestId('tidy-memory-confirm-btn');
    fireEvent.click(confirmBtn);

    await waitFor(() => {
      expect(screen.getByTestId('tidy-memory-confirm-btn')).toBeDisabled();
      expect(screen.getByTestId('tidy-memory-confirm-btn')).toHaveTextContent('派发中...');
    });

    await act(async () => {
      resolveReq({
        ok: true,
        dispatched: true,
        rotate_session: true,
        active_workers: 0,
        will_rotate: true,
        session: 'secretary',
      });
      await pendingPromise;
    });

    await waitFor(() => {
      expect(useWorkbenchStore.getState().tidyMemorySubmitting).toBe(false);
      expect(useWorkbenchStore.getState().tidyMemoryDialogOpen).toBe(false);
    });
  });

  it('counts blocked and NEED_DECISION workers consistently across dialog and MockServerAdapter while excluding FAILED/DONE', async () => {
    // 1. Verify Demo mode dialog count strictly equals MockServerAdapter active_workers
    const demoSid = useWorkbenchStore.getState().selectedServerId;
    const demoClient = getDaemonClient(demoSid)!;
    act(() => {
      useWorkbenchStore.getState().openTidyMemoryDialog(demoSid);
    });
    const { unmount } = render(<TidyMemoryConfirmDialog />);
    const demoNotice = screen.getByTestId('tidy-memory-active-workers-notice');
    const demoRes = await demoClient.tidySecretaryMemory({ rotate_session: true });
    expect(demoNotice).toHaveTextContent(`当前检测到 ${demoRes.active_workers} 个在跑 Worker`);
    unmount();

    // 2. Verify blocked, NEED_DECISION, WAITING_PERMISSION, DISCUSS are counted while FAILED/DONE/SHELVED are excluded
    setSessionsOnActiveServer([
      { name: 'secretary', role: 'secretary', engine: 'agy', status: 'idle', dir: '/tmp/home' },
      { name: 'w-blocked', role: 'worker', engine: 'claude', status: 'blocked', dir: '/tmp/proj' },
      { name: 'w-need-dec', role: 'worker', engine: 'claude', status: 'needs_attention', raw_state: 'NEED_DECISION', dir: '/tmp/proj' },
      { name: 'w-discuss', role: 'worker', engine: 'claude', status: 'idle', discuss: true, dir: '/tmp/proj' },
      { name: 'w-failed', role: 'worker', engine: 'claude', status: 'needs_attention', raw_state: 'FAILED', dir: '/tmp/proj' },
      { name: 'w-done', role: 'worker', engine: 'claude', status: 'done', dir: '/tmp/proj' },
      { name: 'w-shelved', role: 'worker', engine: 'claude', status: 'shelved', dir: '/tmp/proj' },
    ]);
    act(() => {
      useWorkbenchStore.getState().openTidyMemoryDialog(demoSid);
    });
    render(<TidyMemoryConfirmDialog />);
    expect(screen.getByTestId('tidy-memory-active-workers-notice')).toHaveTextContent(
      '当前检测到 3 个在跑 Worker',
    );
  });

  it('disables both entry buttons with clear hints when secretary is missing or starting', () => {
    // 1. Secretary starting
    setSessionsOnActiveServer([
      { name: 'secretary', role: 'secretary', engine: 'agy', status: 'starting', dir: '/tmp/home' },
    ]);
    act(() => {
      useWorkbenchStore.getState().openMemoryInsights('memory');
    });
    render(
      <>
        <SessionMoreMenu />
        <MemoryInsightsDrawer />
      </>,
    );
    expect(screen.getByTestId('memory-tidy-btn')).toBeDisabled();
    expect(screen.getByTestId('memory-tidy-btn')).toHaveAttribute('title', '秘书正在启动中，请稍候');

    act(() => {
      useWorkbenchStore.getState().setMemoryInsightsOpen(false);
    });
    fireEvent.click(screen.getByLabelText('更多与设置'));
    const startingMenuItem = screen.getByTestId('more-menu-tidy-memory');
    expect(startingMenuItem).toBeDisabled();
    expect(startingMenuItem).toHaveAttribute('title', '秘书正在启动中，请稍候');
    expect(within(startingMenuItem).getByText('启动中')).toBeInTheDocument();

    // 2. Secretary missing from sessions list
    act(() => {
      setSessionsOnActiveServer([
        { name: 'w-only', role: 'worker', engine: 'claude', status: 'done', dir: '/tmp/proj' },
      ]);
      useWorkbenchStore.getState().openMemoryInsights('memory');
    });
    expect(screen.getByTestId('memory-tidy-btn')).toBeDisabled();
    expect(screen.getByTestId('memory-tidy-btn')).toHaveAttribute('title', '秘书未运行');

    act(() => {
      useWorkbenchStore.getState().setMemoryInsightsOpen(false);
    });
    fireEvent.click(screen.getByLabelText('更多与设置'));
    const missingMenuItem = screen.getByTestId('more-menu-tidy-memory');
    expect(missingMenuItem).toBeDisabled();
    expect(missingMenuItem).toHaveAttribute('title', '秘书未运行');
  });
});
