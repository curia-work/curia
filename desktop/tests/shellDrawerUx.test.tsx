import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import type { DaemonClient } from '../src/api/client';
import { App } from '../src/App';
import {
  isShellToggleShortcut,
  isTerminalToggleShortcut,
} from '../src/components/ShellDrawer';
import { BUILTIN_MESSAGES, type BuiltinLocaleId } from '../src/i18n';
import { useReviewStore } from '../src/review/reviewStore';
import { getDaemonClient, useWorkbenchStore } from '../src/store/workbenchStore';

interface MockTerminalRecord {
  id: number;
  disposed: boolean;
  focusCalls: number;
  writes: Array<string | Uint8Array>;
  resizes: Array<{ cols: number; rows: number }>;
  customKeyHandler: ((ev: KeyboardEvent) => boolean) | null;
  selection: string;
  options: Record<string, unknown>;
}

const terminalRecords: MockTerminalRecord[] = [];
const fitCalls: number[] = [];

vi.mock('@xterm/xterm', () => ({
  Terminal: class MockTerminal {
    cols = 120;
    rows = 24;
    buffer = { active: { cursorY: 34 } };
    record: MockTerminalRecord;
    private resizeListeners: Array<(sz: { cols: number; rows: number }) => void> = [];
    constructor(options: Record<string, unknown> = {}) {
      this.record = {
        id: terminalRecords.length + 1,
        disposed: false,
        focusCalls: 0,
        writes: [],
        resizes: [],
        customKeyHandler: null,
        selection: '',
        options,
      };
      terminalRecords.push(this.record);
    }
    loadAddon() {}
    open() {}
    resize(cols: number, rows: number) {
      this.cols = cols;
      this.rows = rows;
      this.record.resizes.push({ cols, rows });
      for (const l of this.resizeListeners) {
        l({ cols, rows });
      }
    }
    write(chunk: string | Uint8Array, cb?: () => void) {
      this.record.writes.push(chunk);
      cb?.();
    }
    focus() {
      this.record.focusCalls += 1;
    }
    getSelection() {
      return this.record.selection;
    }
    attachCustomKeyEventHandler(fn: (ev: KeyboardEvent) => boolean) {
      this.record.customKeyHandler = fn;
    }
    onData() {
      return { dispose() {} };
    }
    onResize(cb: (sz: { cols: number; rows: number }) => void) {
      this.resizeListeners.push(cb);
      return { dispose() {} };
    }
    dispose() {
      this.record.disposed = true;
    }
  },
}));

vi.mock('@xterm/addon-fit', () => ({
  FitAddon: class MockFitAddon {
    fit() {
      fitCalls.push(Date.now());
    }
    proposeDimensions() {
      return { cols: 95, rows: 12 };
    }
  },
}));

vi.mock('@xterm/addon-web-links', () => ({
  WebLinksAddon: class MockWebLinksAddon {},
}));

vi.mock('@xterm/addon-webgl', () => ({
  WebglAddon: class MockWebglAddon {
    onContextLoss() {}
    dispose() {}
  },
}));

describe('Unified Bottom Terminal Drawer (Plan A: Pinned Session PTY Tab 0 + On-Demand OS Shells)', () => {
  beforeEach(() => {
    localStorage.clear();
    terminalRecords.length = 0;
    fitCalls.length = 0;
    useReviewStore.getState().resetAll();
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('matches exact Ctrl+` and Cmd/Ctrl+J shortcuts while rejecting Alt/Shift/plain keys', () => {
    expect(
      isShellToggleShortcut({
        ctrlKey: true,
        altKey: false,
        metaKey: false,
        code: 'Backquote',
        key: '`',
      }),
    ).toBe(true);
    expect(
      isShellToggleShortcut({
        ctrlKey: true,
        altKey: false,
        metaKey: false,
        code: 'Backquote',
        key: 'Dead',
      }),
    ).toBe(true);
    expect(
      isShellToggleShortcut({
        ctrlKey: true,
        altKey: true,
        metaKey: false,
        code: 'Backquote',
        key: '`',
      }),
    ).toBe(false);
    expect(
      isShellToggleShortcut({
        ctrlKey: true,
        altKey: false,
        metaKey: true,
        code: 'Backquote',
        key: '`',
      }),
    ).toBe(false);
    expect(
      isShellToggleShortcut({
        ctrlKey: false,
        altKey: false,
        metaKey: false,
        code: 'Backquote',
        key: '`',
      }),
    ).toBe(false);

    // Unified toggle accepts Ctrl+`, Ctrl+J, and Cmd+J
    expect(
      isTerminalToggleShortcut({
        ctrlKey: true,
        altKey: false,
        metaKey: false,
        key: 'j',
      }),
    ).toBe(true);
    expect(
      isTerminalToggleShortcut({
        ctrlKey: false,
        altKey: false,
        metaKey: true,
        key: 'j',
      }),
    ).toBe(true);
    expect(
      isTerminalToggleShortcut({
        ctrlKey: true,
        altKey: false,
        metaKey: false,
        shiftKey: true,
        key: 'J',
      }),
    ).toBe(false);
    expect(
      isTerminalToggleShortcut({
        ctrlKey: false,
        altKey: false,
        metaKey: false,
        key: 'j',
      }),
    ).toBe(false);
    // Reject simultaneous Ctrl+Meta+J and IME composing events (P2-5)
    expect(
      isTerminalToggleShortcut({
        ctrlKey: true,
        altKey: false,
        metaKey: true,
        key: 'j',
      }),
    ).toBe(false);
    expect(
      isTerminalToggleShortcut({
        ctrlKey: true,
        altKey: false,
        metaKey: false,
        isComposing: true,
        key: 'j',
      }),
    ).toBe(false);
    expect(
      isTerminalToggleShortcut({
        ctrlKey: true,
        altKey: false,
        metaKey: false,
        keyCode: 229,
        code: 'Backquote',
        key: '`',
      }),
    ).toBe(false);
    expect(
      isShellToggleShortcut({
        ctrlKey: true,
        altKey: false,
        metaKey: false,
        isComposing: true,
        code: 'Backquote',
        key: '`',
      }),
    ).toBe(false);
  });

  it('removes duplicate topbar terminal button, opens Tab 0 (current session PTY) by default on Ctrl+` / Cmd+J without auto-creating OS Shell, and follows session switching', async () => {
    render(<App />);
    await screen.findByRole('heading', { name: '并行战线总览' });

    // Topbar MUST NOT have the old duplicate >_ terminal toggle button
    const topbar = document.querySelector('.topbar') as HTMLElement;
    expect(topbar).toBeTruthy();
    expect(within(topbar).queryByLabelText('切换终端面板')).not.toBeInTheDocument();

    // Bottom statusbar shows single unified "终端" button
    const statusbarBtn = screen.getByTestId('statusbar-shell-btn');
    expect(statusbarBtn).toHaveTextContent('终端');

    const serverId = useWorkbenchStore.getState().selectedServerId;
    const client = getDaemonClient(serverId)!;
    const createShellSpy = vi.spyOn(client, 'createShell');
    const openedPtySessions: string[] = [];
    const closedPtySessions: string[] = [];
    const origOpenPty = client.openPtyStream.bind(client);
    vi.spyOn(client, 'openPtyStream').mockImplementation((session, cols, rows) => {
      openedPtySessions.push(session);
      const handle = origOpenPty(session, cols, rows);
      const origClose = handle.close.bind(handle);
      handle.close = () => {
        closedPtySessions.push(session);
        origClose();
      };
      return handle;
    });

    // Initially closed and not mounted
    expect(screen.queryByTestId('shell-drawer')).not.toBeInTheDocument();
    expect(useWorkbenchStore.getState().shellDrawerOpen).toBe(false);

    const textarea = document.querySelector('textarea');
    expect(textarea).toBeTruthy();
    textarea!.focus();

    // Verify IME composing Ctrl+` / Ctrl+J does NOT toggle drawer open
    const composingEvt = new KeyboardEvent('keydown', {
      key: 'j',
      ctrlKey: true,
      isComposing: true,
      cancelable: true,
    });
    textarea!.dispatchEvent(composingEvt);
    expect(useWorkbenchStore.getState().shellDrawerOpen).toBe(false);

    // Press Ctrl+` while focus is inside the composer textarea -> opens on Tab 0 (current session PTY)
    fireEvent.keyDown(textarea!, {
      key: '`',
      code: 'Backquote',
      ctrlKey: true,
      altKey: false,
      metaKey: false,
    });

    await waitFor(() => {
      expect(screen.getByTestId('shell-drawer')).toBeInTheDocument();
      expect(openedPtySessions).toEqual(['secretary']);
    });

    // MUST NOT auto-create an empty standalone OS shell
    expect(createShellSpy).not.toHaveBeenCalled();
    expect(useWorkbenchStore.getState().shellTabs.length).toBe(0);

    // Tab 0 is pinned (no close button) and selected
    const sessionTab = screen.getByTestId('terminal-session-tab');
    expect(sessionTab).toHaveAttribute('aria-selected', 'true');
    expect(sessionTab).toHaveTextContent('当前会话 · secretary');
    expect(within(sessionTab).queryByRole('button')).not.toBeInTheDocument();

    await waitFor(() => {
      expect(terminalRecords.length).toBe(1);
      expect(terminalRecords[0].focusCalls).toBeGreaterThanOrEqual(1);
    });
    // xterm custom key handler lets both Ctrl+` and Cmd/Ctrl+J pass through
    expect(
      terminalRecords[0].customKeyHandler?.(
        new KeyboardEvent('keydown', { key: '`', code: 'Backquote', ctrlKey: true }),
      ),
    ).toBe(false);
    expect(
      terminalRecords[0].customKeyHandler?.(
        new KeyboardEvent('keydown', { key: 'j', metaKey: true }),
      ),
    ).toBe(false);

    // Switch session in sidebar -> Tab 0 automatically disconnects secretary PTY and follows worker PTY
    const sidebar = screen.getByLabelText('项目与会话列表');
    fireEvent.click(within(sidebar).getByRole('button', { name: /^as-tmux-core\b/ }));

    await waitFor(() => {
      expect(screen.getByTestId('terminal-session-tab')).toHaveTextContent(
        '当前会话 · as-tmux-core',
      );
      expect(closedPtySessions).toContain('secretary');
      expect(openedPtySessions).toEqual(['secretary', 'as-tmux-core']);
    });

    // Repeated Ctrl+` keydown must be suppressed without closing drawer
    const repeatEvent = new KeyboardEvent('keydown', {
      key: '`',
      code: 'Backquote',
      ctrlKey: true,
      repeat: true,
      cancelable: true,
    });
    window.dispatchEvent(repeatEvent);
    expect(repeatEvent.defaultPrevented).toBe(true);
    expect(useWorkbenchStore.getState().shellDrawerOpen).toBe(true);

    // Press Cmd+J -> collapses drawer AND disconnects /ws/pty to free tmux window size!
    fireEvent.keyDown(window, { key: 'j', metaKey: true });
    await waitFor(() => {
      expect(useWorkbenchStore.getState().shellDrawerOpen).toBe(false);
      expect(closedPtySessions).toContain('as-tmux-core');
    });
    expect(screen.queryByTestId('shell-drawer')).not.toBeInTheDocument();

    // Press Ctrl+J -> re-opens unified drawer directly on Tab 0 for current session
    fireEvent.keyDown(window, { key: 'j', ctrlKey: true });
    await waitFor(() => {
      expect(useWorkbenchStore.getState().shellDrawerOpen).toBe(true);
      expect(screen.getByTestId('terminal-session-tab')).toHaveAttribute('aria-selected', 'true');
      expect(openedPtySessions).toEqual(['secretary', 'as-tmux-core', 'as-tmux-core']);
    });
    expect(createShellSpy).not.toHaveBeenCalled();
  });

  it('creates standalone OS Shell tabs only on `+`, disconnects Tab 0 PTY when on Shell tab, keeps Shell tabs alive when hidden, and falls back to Tab 0 on close', async () => {
    render(<App />);
    await screen.findByRole('heading', { name: '并行战线总览' });

    const serverId = useWorkbenchStore.getState().selectedServerId;
    const client = getDaemonClient(serverId)!;
    const createSpy = vi.spyOn(client, 'createShell');
    const deleteSpy = vi.spyOn(client, 'deleteShell');
    const ptyCloseSpy = vi.fn();
    const origOpenPty = client.openPtyStream.bind(client);
    vi.spyOn(client, 'openPtyStream').mockImplementation((session, cols, rows) => {
      const handle = origOpenPty(session, cols, rows);
      const origClose = handle.close.bind(handle);
      handle.close = () => {
        ptyCloseSpy(session);
        origClose();
      };
      return handle;
    });

    // Click bottom statusbar unified Terminal button -> opens on Tab 0 without creating any OS shell
    fireEvent.click(screen.getByTestId('statusbar-shell-btn'));
    await waitFor(() => {
      expect(screen.getByTestId('shell-drawer')).toBeInTheDocument();
      expect(screen.getByTestId('terminal-session-pane')).toBeInTheDocument();
      expect(terminalRecords.length).toBe(1);
    });
    expect(createSpy).not.toHaveBeenCalled();
    expect(useWorkbenchStore.getState().shellTabs.length).toBe(0);

    // Click `+` -> creates first standalone OS shell tab and disconnects Tab 0 PTY!
    fireEvent.click(screen.getByTestId('shell-new-tab-btn'));
    await waitFor(() => {
      expect(createSpy).toHaveBeenCalledTimes(1);
      expect(useWorkbenchStore.getState().shellTabs.length).toBe(1);
      expect(ptyCloseSpy).toHaveBeenCalledWith('secretary');
      expect(screen.queryByTestId('terminal-session-pane')).not.toBeInTheDocument();
    });

    // Click `+` again -> creates second standalone OS shell tab
    fireEvent.click(screen.getByTestId('shell-new-tab-btn'));
    await waitFor(() => {
      expect(useWorkbenchStore.getState().shellTabs.length).toBe(2);
    });

    const [tab1, tab2] = useWorkbenchStore.getState().shellTabs;
    expect(useWorkbenchStore.getState().activeShellTabId).toBe(tab2.id);
    expect(screen.getByTestId(`shell-pane-${tab2.id}`)).toHaveStyle({ display: 'flex' });
    expect(screen.getByTestId(`shell-pane-${tab1.id}`)).toHaveStyle({ display: 'none' });

    // Switch back to Tab 1 -> Tab 2 stays mounted and NOT disposed
    const tab1Record = terminalRecords[1];
    const tab2Record = terminalRecords[2];
    fireEvent.click(screen.getByTestId(`shell-tab-${tab1.id}`));
    expect(useWorkbenchStore.getState().activeShellTabId).toBe(tab1.id);
    expect(screen.getByTestId(`shell-pane-${tab1.id}`)).toHaveStyle({ display: 'flex' });
    expect(screen.getByTestId(`shell-pane-${tab2.id}`)).toHaveStyle({ display: 'none' });
    expect(tab1Record.disposed).toBe(false);
    expect(tab2Record.disposed).toBe(false);

    // Hide drawer while on Tab 1 -> keeps Tab 1 & Tab 2 alive (no deleteShell, no dispose)
    fireEvent.keyDown(window, { key: '`', code: 'Backquote', ctrlKey: true });
    await waitFor(() => {
      expect(useWorkbenchStore.getState().shellDrawerOpen).toBe(false);
    });
    expect(screen.getByTestId('shell-drawer')).toHaveClass('is-hidden');
    expect(deleteSpy).not.toHaveBeenCalled();
    expect(tab1Record.disposed).toBe(false);
    expect(tab2Record.disposed).toBe(false);

    // Reopen drawer -> restores previously active standalone Tab 1 without creating new shell
    fireEvent.keyDown(window, { key: '`', code: 'Backquote', ctrlKey: true });
    await waitFor(() => {
      expect(useWorkbenchStore.getState().shellDrawerOpen).toBe(true);
    });
    expect(useWorkbenchStore.getState().activeShellTabId).toBe(tab1.id);
    expect(createSpy).toHaveBeenCalledTimes(2);

    // Toggle maximize / restore
    fireEvent.click(screen.getByTestId('shell-maximize-btn'));
    expect(screen.getByTestId('shell-drawer')).toHaveClass('maximized');
    fireEvent.click(screen.getByTestId('shell-maximize-btn'));
    expect(screen.getByTestId('shell-drawer')).not.toHaveClass('maximized');

    // Drag resize handle persists height to localStorage ONLY on mouseup, not during mousemove (P2-6)
    const setItemSpy = vi.spyOn(Storage.prototype, 'setItem');
    const resizeHandle = screen.getByRole('separator', { name: '拖拽调整终端面板高度' });
    fireEvent.mouseDown(resizeHandle, { clientY: 500 });
    fireEvent.mouseMove(window, { clientY: 460 });
    fireEvent.mouseMove(window, { clientY: 420 });
    expect(setItemSpy).not.toHaveBeenCalledWith('curia.desktop.shell_height', expect.any(String));
    fireEvent.mouseUp(window, { clientY: 420 });
    expect(setItemSpy).toHaveBeenCalledTimes(1);
    expect(setItemSpy).toHaveBeenCalledWith('curia.desktop.shell_height', expect.any(String));
    setItemSpy.mockRestore();

    // Close Tab 2 via `×` -> calls DELETE /api/shells/<tab2.id> & disposes only Tab 2
    fireEvent.click(screen.getByTestId(`shell-tab-close-${tab2.id}`));
    await waitFor(() => {
      expect(deleteSpy).toHaveBeenCalledWith(tab2.id);
      expect(useWorkbenchStore.getState().shellTabs.length).toBe(1);
    });
    expect(tab2Record.disposed).toBe(true);
    expect(tab1Record.disposed).toBe(false);

    // Close last remaining OS Shell Tab 1 -> calls DELETE, keeps unified panel open and falls back to Tab 0!
    fireEvent.click(screen.getByTestId(`shell-tab-close-${tab1.id}`));
    await waitFor(() => {
      expect(deleteSpy).toHaveBeenCalledWith(tab1.id);
      expect(useWorkbenchStore.getState().shellTabs.length).toBe(0);
      expect(useWorkbenchStore.getState().activeShellTabId).toBeNull();
      expect(useWorkbenchStore.getState().shellDrawerOpen).toBe(true);
      expect(screen.getByTestId('terminal-session-tab')).toHaveAttribute('aria-selected', 'true');
      expect(screen.getByTestId('terminal-session-pane')).toBeInTheDocument();
    });
    expect(tab1Record.disposed).toBe(true);
  });

  it('passes active session remote host, host_alias, and cwd when creating a shell on a --host worker, and keeps local secretary/worker shells local', async () => {
    await useWorkbenchStore.getState().enterDemoMode();
    const state = useWorkbenchStore.getState();
    const serverId = state.selectedServerId;
    const remoteSession = state.servers[serverId]?.state?.sessions.find((s) => Boolean(s.host));
    expect(remoteSession).toBeTruthy();

    // Inject an aliased remote worker and a direct user@host remote worker with empty dir
    act(() => {
      useWorkbenchStore.setState((cur) => {
        const entry = cur.servers[serverId];
        if (!entry?.state) return cur;
        return {
          servers: {
            ...cur.servers,
            [serverId]: {
              ...entry,
              state: {
                ...entry.state,
                sessions: [
                  ...entry.state.sessions,
                  {
                    name: 'scholarpedia',
                    role: 'worker',
                    engine: 'agy',
                    status: 'running',
                    dir: '/home/dev/scholarpedia-bilingual',
                    host: 'dev@51.161.160.169',
                  },
                  {
                    name: 'gce-alias-worker',
                    role: 'worker',
                    engine: 'claude',
                    status: 'running',
                    dir: '/home/dev/curia',
                    host: 'gce-dev',
                    host_alias: 'gce',
                  },
                  {
                    name: 'remote-no-dir',
                    role: 'worker',
                    engine: 'claude',
                    status: 'running',
                    dir: '',
                    host: 'dev@51.161.160.169',
                  },
                ],
              },
            },
          },
        };
      });
    });

    const client = getDaemonClient(serverId)!;
    const createSpy = vi.spyOn(client, 'createShell');

    // 1. Direct user@host remote worker with remote cwd
    await act(async () => {
      await useWorkbenchStore.getState().selectSession(serverId, 'scholarpedia');
      await useWorkbenchStore.getState().createShellTab();
    });
    expect(createSpy).toHaveBeenLastCalledWith(
      expect.objectContaining({
        cwd: '/home/dev/scholarpedia-bilingual',
        host: 'dev@51.161.160.169',
        host_alias: undefined,
      }),
    );
    const directTab = useWorkbenchStore.getState().shellTabs.at(-1)!;
    expect(directTab.remote).toBe(true);
    expect(directTab.shellName).toBe('ssh');
    expect(directTab.host).toBe('dev@51.161.160.169');
    expect(directTab.title).toBe('ssh · dev@51.161.160.169:scholarpedia-bilingual');

    // 2. Aliased remote worker passes both host and host_alias
    await act(async () => {
      await useWorkbenchStore.getState().selectSession(serverId, 'gce-alias-worker');
      await useWorkbenchStore.getState().createShellTab();
    });
    expect(createSpy).toHaveBeenLastCalledWith(
      expect.objectContaining({
        cwd: '/home/dev/curia',
        host: 'gce-dev',
        host_alias: 'gce',
      }),
    );
    const aliasTab = useWorkbenchStore.getState().shellTabs.at(-1)!;
    expect(aliasTab.remote).toBe(true);
    expect(aliasTab.host).toBe('gce-dev');
    expect(aliasTab.hostAlias).toBe('gce');
    expect(aliasTab.title).toBe('ssh · gce:curia');

    // 3. Remote worker with empty dir does NOT leak local home/username into title or cwd
    await act(async () => {
      await useWorkbenchStore.getState().selectSession(serverId, 'remote-no-dir');
      await useWorkbenchStore.getState().createShellTab();
    });
    const noDirTab = useWorkbenchStore.getState().shellTabs.at(-1)!;
    expect(noDirTab.remote).toBe(true);
    expect(noDirTab.cwd).toBe('');
    expect(noDirTab.title).toBe('ssh · dev@51.161.160.169');

    // 4. Local secretary opens a local shell with empty cwd (falls back to local $HOME on backend)
    await act(async () => {
      await useWorkbenchStore.getState().selectSession(serverId, 'secretary');
      await useWorkbenchStore.getState().createShellTab();
    });
    expect(createSpy).toHaveBeenLastCalledWith(
      expect.objectContaining({
        cwd: undefined,
        host: undefined,
        host_alias: undefined,
      }),
    );
    const secTab = useWorkbenchStore.getState().shellTabs.at(-1)!;
    expect(secTab.remote).toBe(false);
    expect(secTab.host).toBe('');

    // 5. Local worker opens a local shell in its own working directory
    const localWorker = useWorkbenchStore
      .getState()
      .servers[serverId]?.state?.sessions.find((s) => s.role === 'worker' && !s.host && Boolean(s.dir));
    expect(localWorker).toBeTruthy();
    await act(async () => {
      await useWorkbenchStore.getState().selectSession(serverId, localWorker!.name);
      await useWorkbenchStore.getState().createShellTab();
    });
    expect(createSpy).toHaveBeenLastCalledWith(
      expect.objectContaining({
        cwd: localWorker!.dir,
        host: undefined,
        host_alias: undefined,
      }),
    );
    const localTab = useWorkbenchStore.getState().shellTabs.at(-1)!;
    expect(localTab.remote).toBe(false);
    expect(localTab.host).toBe('');
    expect(localTab.cwd).toBe(localWorker!.dir);
  });

  it('supports Ctrl+Shift+C / Ctrl+Shift+V clipboard copy/paste on OS shell tabs and keeps dark scrollbar CSS in Light theme', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    const readText = vi.fn().mockResolvedValue('echo copied');
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText, readText },
    });

    render(<App />);
    await screen.findByRole('heading', { name: '并行战线总览' });

    const serverId = useWorkbenchStore.getState().selectedServerId;
    const client = getDaemonClient(serverId)! as DaemonClient &
      Required<Pick<DaemonClient, 'openShellStream'>>;
    const sentInputs: Array<string | Uint8Array> = [];
    const origOpen = client.openShellStream.bind(client);
    vi.spyOn(client, 'openShellStream').mockImplementation((id, cols, rows, opts) => {
      const handle = origOpen(id, cols, rows, opts);
      const origSend = handle.sendInput.bind(handle);
      handle.sendInput = (d) => {
        sentInputs.push(d);
        origSend(d);
      };
      return handle;
    });

    act(() => {
      useWorkbenchStore.getState().setThemePreference('light');
    });
    await act(async () => {
      await useWorkbenchStore.getState().createShellTab();
    });
    await waitFor(() => {
      expect(terminalRecords.length).toBe(1);
    });

    terminalRecords[0].selection = 'selected terminal text';
    const copyRes = terminalRecords[0].customKeyHandler?.(
      new KeyboardEvent('keydown', { key: 'C', ctrlKey: true, shiftKey: true }),
    );
    expect(copyRes).toBe(false);
    expect(writeText).toHaveBeenCalledWith('selected terminal text');

    // In Tauri desktop runtime without navigator.clipboard, Ctrl+Shift+C routes through native bridge
    const origDesktopBridge = window.desktopBridge;
    const origClipboard = navigator.clipboard;
    const nativeWrite = vi.fn().mockResolvedValue({ ok: true });
    try {
      window.desktopBridge = {
        isTauri: true,
        isElectron: true,
        writeClipboardText: nativeWrite,
      } as unknown as typeof window.desktopBridge;
      Object.defineProperty(navigator, 'clipboard', {
        configurable: true,
        value: undefined,
      });
      terminalRecords[0].selection = 'tauri wayland shell selection';
      const tauriCopyRes = terminalRecords[0].customKeyHandler?.(
        new KeyboardEvent('keydown', { key: 'C', ctrlKey: true, shiftKey: true }),
      );
      expect(tauriCopyRes).toBe(false);
      await waitFor(() => {
        expect(nativeWrite).toHaveBeenCalledWith('tauri wayland shell selection');
      });
    } finally {
      window.desktopBridge = origDesktopBridge;
      Object.defineProperty(navigator, 'clipboard', {
        configurable: true,
        value: origClipboard,
      });
    }

    const pasteRes = terminalRecords[0].customKeyHandler?.(
      new KeyboardEvent('keydown', { key: 'V', ctrlKey: true, shiftKey: true }),
    );
    expect(pasteRes).toBe(false);
    await waitFor(() => {
      expect(sentInputs).toContain('echo copied');
    });

    // Verify theme.css enforces dark background and dark scrollbars for .shell-drawer & .shell-mount
    const css = readFileSync(resolve(__dirname, '../src/styles/theme.css'), 'utf8');
    expect(css).toContain('.shell-drawer');
    expect(css).toContain('color-scheme: dark;');
    expect(css).toContain('.shell-mount .xterm-viewport');
    expect(css).toContain('background-color: #0a0c10 !important;');
  });

  it('locks xterm to external tmux pane dimensions without fit distortion, shows size badge, and prevents Ctrl+` backtick leakage on keydown/keypress', async () => {
    render(<App />);
    await screen.findByRole('heading', { name: '并行战线总览' });

    const serverId = useWorkbenchStore.getState().selectedServerId;
    const client = getDaemonClient(serverId)!;
    const sentResizes: Array<{ cols: number; rows: number }> = [];
    let emitPaneSize: ((info: { cols: number; rows: number; resizedByDrawer: boolean }) => void) | null = null;
    let emitOutput: ((chunk: string) => void) | null = null;

    vi.spyOn(client, 'openPtyStream').mockImplementation(() => ({
      sendInput() {},
      sendResize(cols, rows) {
        sentResizes.push({ cols, rows });
      },
      close() {},
      onOutput(l) {
        emitOutput = l;
        return () => {};
      },
      onClose() {
        return () => {};
      },
      onOpen(l) {
        setTimeout(() => l(), 0);
        return () => {};
      },
      onPaneSize(l) {
        emitPaneSize = l;
        return () => {};
      },
    }));

    act(() => {
      useWorkbenchStore.getState().setShellDrawerOpen(true);
    });

    await waitFor(() => {
      expect(terminalRecords.length).toBe(1);
      expect(emitPaneSize).not.toBeNull();
    });

    // External interactive client owns 142x37 pane -> xterm must lock to 142x37 and NOT bounce sendResize(142, 37)
    act(() => {
      emitPaneSize?.({ cols: 142, rows: 37, resizedByDrawer: false });
      emitOutput?.('agy prompt line');
    });

    await waitFor(() => {
      expect(screen.getByTestId('pty-pane-size-badge')).toHaveTextContent('142×37');
    });
    expect(terminalRecords[0].resizes).toContainEqual({ cols: 142, rows: 37 });
    expect(sentResizes.some((r) => r.cols === 142 && r.rows === 37)).toBe(false);
    const mountEl = document.querySelector('.terminal-mount') as HTMLElement;
    expect(mountEl).toHaveAttribute('data-pane-locked', 'true');
    expect(mountEl.className).toContain('pane-locked');

    // Ctrl+` must call preventDefault() on BOTH keydown and keypress to stop WebKit2GTK leaking '`'
    const kd = new KeyboardEvent('keydown', {
      key: '`',
      code: 'Backquote',
      ctrlKey: true,
      cancelable: true,
    });
    expect(terminalRecords[0].customKeyHandler?.(kd)).toBe(false);
    expect(kd.defaultPrevented).toBe(true);

    const kp = new KeyboardEvent('keypress', {
      key: '`',
      code: 'Backquote',
      ctrlKey: true,
      cancelable: true,
    });
    expect(terminalRecords[0].customKeyHandler?.(kp)).toBe(false);
    expect(kp.defaultPrevented).toBe(true);

    // When external client detaches and backend grants drawer sizing, unlock and hide badge
    const fitsBeforeUnlock = fitCalls.length;
    act(() => {
      emitPaneSize?.({ cols: 95, rows: 12, resizedByDrawer: true });
    });
    await waitFor(() => {
      expect(screen.queryByTestId('pty-pane-size-badge')).not.toBeInTheDocument();
    });
    expect(mountEl).toHaveAttribute('data-pane-locked', 'false');
    await waitFor(() => {
      expect(fitCalls.length).toBeGreaterThan(fitsBeforeUnlock);
    });
  });

  it('preserves user scrollTop in locked external pane across drawer resize and unchanged pane_size echoes, only auto-scrolling on initial lock or real dimension change', async () => {
    render(<App />);
    await screen.findByRole('heading', { name: '并行战线总览' });

    const serverId = useWorkbenchStore.getState().selectedServerId;
    const client = getDaemonClient(serverId)!;
    let emitPaneSize: ((info: { cols: number; rows: number; resizedByDrawer: boolean }) => void) | null = null;
    let emitOutput: ((chunk: string) => void) | null = null;

    vi.spyOn(client, 'openPtyStream').mockImplementation(() => ({
      sendInput() {},
      sendResize() {},
      close() {},
      onOutput(l) {
        emitOutput = l;
        return () => {};
      },
      onClose() {
        return () => {};
      },
      onOpen(l) {
        setTimeout(() => l(), 0);
        return () => {};
      },
      onPaneSize(l) {
        emitPaneSize = l;
        return () => {};
      },
    }));

    act(() => {
      useWorkbenchStore.getState().setShellDrawerOpen(true);
    });

    await waitFor(() => {
      expect(terminalRecords.length).toBe(1);
      expect(emitPaneSize).not.toBeNull();
    });

    const mountEl = document.querySelector('.terminal-mount') as HTMLElement;
    Object.defineProperty(mountEl, 'scrollHeight', { configurable: true, value: 1200 });
    Object.defineProperty(mountEl, 'clientHeight', { configurable: true, value: 300 });
    mountEl.scrollTop = 0;

    // 1. Initial lock entry (!wasLocked) scrolls to cursor/bottom
    await act(async () => {
      emitPaneSize?.({ cols: 142, rows: 37, resizedByDrawer: false });
      emitOutput?.('initial locked content');
      await new Promise((r) => setTimeout(r, 30));
    });
    expect(mountEl.scrollTop).toBeGreaterThan(0);

    // 2. User scrolls up to inspect earlier history
    mountEl.scrollTop = 120;

    // 3. Resizing drawer (triggers runFitNow via window resize & layout) must keep user scrollTop
    await act(async () => {
      window.dispatchEvent(new Event('resize'));
      await new Promise((r) => setTimeout(r, 30));
    });
    expect(mountEl.scrollTop).toBe(120);

    // 4. Unchanged pane_size echo + subsequent output must NOT reset scrollTop or set pendingScrollAfterWrite
    await act(async () => {
      emitPaneSize?.({ cols: 142, rows: 37, resizedByDrawer: false });
      emitOutput?.('streamed line while scrolled up');
      await new Promise((r) => setTimeout(r, 30));
    });
    expect(mountEl.scrollTop).toBe(120);

    // 5. Actual external pane dimension change (142x37 -> 160x45) DOES re-scroll to cursor/bottom
    await act(async () => {
      emitPaneSize?.({ cols: 160, rows: 45, resizedByDrawer: false });
      await new Promise((r) => setTimeout(r, 30));
    });
    expect(mountEl.scrollTop).toBeGreaterThan(120);
  });

  it('aligns all unified bottom terminal & shell keys and placeholders across zh-CN, en, fr, and ru', () => {
    const unifiedKeys = [
      'terminal.sessionTabLabel',
      'terminal.sessionTabTitle',
      'terminal.externalSizeTitle',
      'shell.ariaLabel',
      'shell.resizeAria',
      'shell.resizeTitle',
      'shell.tabsAria',
      'shell.closeTabAria',
      'shell.closeTabTitle',
      'shell.newTabAria',
      'shell.newTabTitle',
      'shell.maximizeAria',
      'shell.maximizeTitle',
      'shell.restoreAria',
      'shell.restoreTitle',
      'shell.hideAria',
      'shell.hideTitle',
      'shell.starting',
      'shell.createFirst',
      'shell.exitedBanner',
      'shell.disconnectedBanner',
      'statusbar.shellAria',
      'statusbar.shellLabel',
      'statusbar.shellOpenTitle',
      'statusbar.shellHideTitle',
      'palette.cmdTerminalLabel',
      'palette.cmdTerminalSub',
      'palette.cmdShellLabel',
      'palette.cmdShellSub',
      'shortcuts.globalTerminal',
      'shortcuts.globalShell',
      'toast.shellUnavailable',
      'toast.shellCreateFailed',
    ];
    const locales: BuiltinLocaleId[] = ['zh-CN', 'en', 'fr', 'ru'];
    const extractVars = (s: string) => (s.match(/\{[a-zA-Z0-9_]+\}/g) ?? []).sort();

    for (const key of unifiedKeys) {
      const baseVars = extractVars(BUILTIN_MESSAGES['zh-CN'][key]);
      for (const loc of locales) {
        const val = BUILTIN_MESSAGES[loc][key];
        expect(typeof val, `${loc}:${key}`).toBe('string');
        expect(val.trim().length, `${loc}:${key}`).toBeGreaterThan(0);
        expect(extractVars(val), `${loc}:${key} placeholders`).toEqual(baseVars);
      }
    }

    expect(BUILTIN_MESSAGES['zh-CN']['statusbar.shellLabel']).toBe('终端');
    expect(BUILTIN_MESSAGES.en['statusbar.shellLabel']).toBe('Terminal');
    expect(BUILTIN_MESSAGES.fr['statusbar.shellLabel']).toBe('Terminal');
    expect(BUILTIN_MESSAGES.ru['statusbar.shellLabel']).toBe('Терминал');
  });
});
