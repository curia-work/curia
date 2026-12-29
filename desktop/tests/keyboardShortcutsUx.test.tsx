import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { App } from '../src/App';
import { ComposerBar, extractSessionUserHistory } from '../src/components/ComposerBar';
import { SessionSidebar } from '../src/components/SessionSidebar';
import { useI18nStore } from '../src/i18n';
import { useReviewStore } from '../src/review/reviewStore';
import {
  getDaemonClient,
  sessionCacheKey,
  useWorkbenchStore,
} from '../src/store/workbenchStore';
import type { ServerProfile, Turn } from '../src/types/protocol';
import {
  isCaretOnFirstLine,
  isCaretOnLastLine,
  isEditableTarget,
  isTerminalTarget,
} from '../src/utils/keyboard';

const xtermFocusCalls: Array<{ target: string }> = [];

vi.mock('@xterm/xterm', () => {
  class FakeTerminal {
    cols = 100;
    rows = 24;
    options: Record<string, unknown> = { cursorBlink: true };
    element: HTMLElement | null = null;
    textarea: HTMLTextAreaElement | null = null;
    private onDataCb: ((data: string) => void) | null = null;

    loadAddon() {}
    open(container: HTMLElement) {
      const root = document.createElement('div');
      root.className = 'xterm';
      const screenEl = document.createElement('div');
      screenEl.className = 'xterm-screen';
      const helper = document.createElement('textarea');
      helper.className = 'xterm-helper-textarea';
      root.appendChild(screenEl);
      root.appendChild(helper);
      container.appendChild(root);
      this.element = root;
      this.textarea = helper;
    }
    focus() {
      xtermFocusCalls.push({
        target: this.element?.closest('[data-testid]')?.getAttribute('data-testid') || 'xterm',
      });
      this.textarea?.focus();
    }
    write() {}
    paste(text: string) {
      this.onDataCb?.(text);
    }
    resize(c: number, r: number) {
      this.cols = c;
      this.rows = r;
    }
    getSelection() {
      return '';
    }
    attachCustomKeyEventHandler(_fn: (ev: KeyboardEvent) => boolean) {}
    onData(cb: (data: string) => void) {
      this.onDataCb = cb;
      return { dispose: () => { this.onDataCb = null; } };
    }
    onResize(_cb: (sz: { cols: number; rows: number }) => void) {
      return { dispose: () => {} };
    }
    dispose() {
      this.element?.remove();
    }
  }
  return { Terminal: FakeTerminal };
});

vi.mock('@xterm/addon-fit', () => ({
  FitAddon: class {
    fit() {}
    proposeDimensions() {
      return { cols: 100, rows: 24 };
    }
  },
}));

vi.mock('@xterm/addon-web-links', () => ({
  WebLinksAddon: class {},
}));

const TEST_SERVER_ID = 'srv-kbd-test';

function makeProfile(id = TEST_SERVER_ID): ServerProfile {
  return {
    id,
    name: 'Local Test',
    kind: 'local',
    url: 'http://127.0.0.1:17830',
    autoConnect: true,
    color: '#22c55e',
  };
}

function makeUserTurn(id: string, text: string): Turn {
  return {
    turn_id: id,
    role: 'user',
    timestamp: '10:00:00',
    blocks: [{ block_index: 0, type: 'markdown', raw_markdown: text }],
  };
}

function makeAssistantTurn(id: string, text: string): Turn {
  return {
    turn_id: id,
    role: 'assistant',
    timestamp: '10:00:05',
    blocks: [{ block_index: 0, type: 'markdown', raw_markdown: text }],
  };
}

describe('Keyboard helpers & history extraction', () => {
  it('detects terminal targets across .xterm, helper textarea, mount divs, and activeElement fallback', () => {
    const drawer = document.createElement('section');
    drawer.className = 'shell-drawer';
    drawer.setAttribute('data-terminal-surface', 'true');
    const mount = document.createElement('div');
    mount.className = 'terminal-mount';
    const xterm = document.createElement('div');
    xterm.className = 'xterm';
    const helper = document.createElement('textarea');
    helper.className = 'xterm-helper-textarea';
    xterm.appendChild(helper);
    mount.appendChild(xterm);
    drawer.appendChild(mount);
    document.body.appendChild(drawer);

    try {
      expect(isTerminalTarget(xterm)).toBe(true);
      expect(isTerminalTarget(helper)).toBe(true);
      expect(isTerminalTarget(mount)).toBe(true);
      expect(isTerminalTarget(drawer)).toBe(true);
      expect(isTerminalTarget(document.body, xterm)).toBe(true);
      expect(isTerminalTarget(window, helper)).toBe(true);
      expect(isTerminalTarget(document.body, document.body)).toBe(false);
    } finally {
      drawer.remove();
    }
  });

  it('detects editable targets and line-boundary caret helpers accurately', () => {
    const input = document.createElement('input');
    const textarea = document.createElement('textarea');
    const div = document.createElement('div');
    expect(isEditableTarget(input)).toBe(true);
    expect(isEditableTarget(textarea)).toBe(true);
    expect(isEditableTarget(div)).toBe(false);

    expect(isCaretOnFirstLine('line1\nline2\nline3', 0, 0)).toBe(true);
    expect(isCaretOnFirstLine('line1\nline2\nline3', 5, 5)).toBe(true);
    expect(isCaretOnFirstLine('line1\nline2\nline3', 6, 6)).toBe(false);
    expect(isCaretOnFirstLine('line1\nline2', 0, 3)).toBe(false);

    expect(isCaretOnLastLine('line1\nline2\nline3', 12, 12)).toBe(true);
    expect(isCaretOnLastLine('line1\nline2\nline3', 17, 17)).toBe(true);
    expect(isCaretOnLastLine('line1\nline2\nline3', 6, 6)).toBe(false);
    expect(isCaretOnLastLine('line1\nline2', 6, 9)).toBe(false);
  });

  it('extracts user turns chronologically and collapses consecutive duplicates', () => {
    const turns: Turn[] = [
      makeUserTurn('u1', 'first msg'),
      makeAssistantTurn('a1', 'reply 1'),
      makeUserTurn('u2', 'second msg'),
      makeUserTurn('u3', 'second msg'),
      makeUserTurn('u4', 'multi\nline msg'),
    ];
    expect(extractSessionUserHistory(turns, ['multi\nline msg', 'fresh sent'])).toEqual([
      'first msg',
      'second msg',
      'multi\nline msg',
      'fresh sent',
    ]);
  });
});

describe('ComposerBar ↑/↓ history, Esc interrupt priority stack, and send/newline shortcuts', () => {
  beforeEach(() => {
    localStorage.clear();
    useI18nStore.getState().resetI18nState();
    useReviewStore.getState().resetAll();
    xtermFocusCalls.length = 0;
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  function setupComposerStore(opts?: {
    sessionName?: string;
    sessionStatus?: 'idle' | 'running';
    tuiStatus?: 'idle' | 'thinking' | 'tool' | 'streaming';
    turns?: Turn[];
    sendTuiActionSpy?: ReturnType<typeof vi.fn>;
    sendMessageSpy?: ReturnType<typeof vi.fn>;
  }) {
    const sessionName = opts?.sessionName ?? 'worker-kbd';
    const key = sessionCacheKey(TEST_SERVER_ID, sessionName);
    const sendTuiActionMock =
      opts?.sendTuiActionSpy ?? vi.fn().mockResolvedValue(undefined);
    const sendMessageMock = opts?.sendMessageSpy ?? vi.fn().mockResolvedValue(undefined);

    useWorkbenchStore.setState({
      selectedServerId: TEST_SERVER_ID,
      activeServerId: TEST_SERVER_ID,
      activeSessionName: sessionName,
      sendShortcut: 'enter',
      settingsModalOpen: false,
      commandPaletteOpen: false,
      addServerModalOpen: false,
      memoryInsightsOpen: false,
      tidyMemoryDialogOpen: false,
      simModalOpen: false,
      modelPickerOpen: false,
      toast: null,
      replyTargetBySession: {},
      pendingReplyBySession: {},
      voiceActiveBySession: {},
      servers: {
        [TEST_SERVER_ID]: {
          profile: makeProfile(),
          connectionStatus: 'connected',
          state: {
            server: {
              server_id: TEST_SERVER_ID,
              hostname: 'test-host',
              platform: 'linux',
              version: '1.0.0',
              home: '/tmp',
            },
            sessions: [
              {
                name: sessionName,
                role: 'worker',
                engine: 'agy',
                model: 'gemini-4-neon-high',
                status: opts?.sessionStatus ?? 'idle',
                dir: '/tmp/repo',
              },
            ],
            decisions: [],
            todos: [],
            reminders: [],
            updated_at: new Date().toISOString(),
          },
        },
      },
      turnsCache: {
        [key]: {
          session: sessionName,
          engine: 'agy',
          turns: opts?.turns ?? [],
          tui_state: { status: opts?.tuiStatus ?? 'idle' },
        },
      },
      sendMessage: sendMessageMock,
      sendTuiActionForSession: async (
        srvId: string,
        sess: string,
        keys: string[],
        actionOpts?: { toastMessage?: string; toastKind?: 'info' | 'success' | 'error'; clearPendingReply?: boolean },
      ) => {
        await sendTuiActionMock(srvId, sess, keys, actionOpts);
        if (actionOpts?.toastMessage) {
          useWorkbenchStore
            .getState()
            .showToast(actionOpts.toastMessage, actionOpts.toastKind ?? 'info');
        }
      },
    });

    return { sessionName, sendTuiActionMock, sendMessageMock };
  }

  it('navigates session history with ↑/↓, stashes/restores unsent draft, and never breaks multi-line editing', async () => {
    const { sessionName, sendMessageMock } = setupComposerStore({
      turns: [
        makeUserTurn('u1', 'alpha command'),
        makeAssistantTurn('a1', 'ok'),
        makeUserTurn('u2', 'line one\nline two'),
        makeUserTurn('u3', 'gamma latest'),
      ],
    });

    render(<ComposerBar sessionName={sessionName} />);
    const textarea = screen.getByRole('textbox') as HTMLTextAreaElement;

    // 1. Type an unsent single-line draft, press ↑ -> stashes draft and recalls newest ('gamma latest')
    fireEvent.change(textarea, { target: { value: 'unsent draft' } });
    textarea.setSelectionRange(12, 12);
    fireEvent.keyDown(textarea, { key: 'ArrowUp' });
    expect(textarea.value).toBe('gamma latest');

    // 2. Press ↑ again -> recalls multi-line message ('line one\nline two') with caret on first line
    fireEvent.keyDown(textarea, { key: 'ArrowUp' });
    expect(textarea.value).toBe('line one\nline two');
    expect(textarea.selectionStart).toBe('line one'.length);

    // 3. While caret is on line 1 of recalled multi-line message, pressing ↓ must NOT jump forward in history
    const downOnLine1 = new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true, cancelable: true });
    textarea.dispatchEvent(downOnLine1);
    expect(downOnLine1.defaultPrevented).toBe(false);
    expect(textarea.value).toBe('line one\nline two');

    // 4. Press ↑ again from line 1 -> recalls oldest ('alpha command')
    fireEvent.keyDown(textarea, { key: 'ArrowUp' });
    expect(textarea.value).toBe('alpha command');

    // 5. Walk forward with ↓ -> back to multi-line (caret at end/last line) -> gamma -> restored draft!
    fireEvent.keyDown(textarea, { key: 'ArrowDown' });
    expect(textarea.value).toBe('line one\nline two');
    expect(textarea.selectionStart).toBe('line one\nline two'.length);

    fireEvent.keyDown(textarea, { key: 'ArrowDown' });
    expect(textarea.value).toBe('gamma latest');

    fireEvent.keyDown(textarea, { key: 'ArrowDown' });
    expect(textarea.value).toBe('unsent draft');

    // 6. Unsent multi-line draft: ↑ must NOT hijack cursor navigation
    fireEvent.change(textarea, { target: { value: 'draft line 1\ndraft line 2' } });
    textarea.setSelectionRange(16, 16);
    const upInMultiline = new KeyboardEvent('keydown', { key: 'ArrowUp', bubbles: true, cancelable: true });
    textarea.dispatchEvent(upInMultiline);
    expect(upInMultiline.defaultPrevented).toBe(false);
    expect(textarea.value).toBe('draft line 1\ndraft line 2');

    // 7. Newly sent message is immediately recallable on ↑ even before turnsCache refreshes
    fireEvent.change(textarea, { target: { value: 'brand new prompt' } });
    fireEvent.keyDown(textarea, { key: 'Enter' });
    await waitFor(() => {
      expect(sendMessageMock).toHaveBeenCalledWith('brand new prompt', [], undefined);
    });
    expect(textarea.value).toBe('');

    fireEvent.keyDown(textarea, { key: 'ArrowUp' });
    expect(textarea.value).toBe('brand new prompt');
  });

  it('keeps slash menu ↑/↓ higher priority than history navigation', () => {
    const { sessionName } = setupComposerStore({
      turns: [makeUserTurn('u1', 'old prompt')],
    });
    render(<ComposerBar sessionName={sessionName} />);
    const textarea = screen.getByRole('textbox') as HTMLTextAreaElement;

    fireEvent.change(textarea, { target: { value: '/' } });
    expect(screen.getByTestId('composer-slash-menu')).toBeInTheDocument();

    fireEvent.keyDown(textarea, { key: 'ArrowUp' });
    // Still '/' with slash menu active, NOT overwritten by 'old prompt'
    expect(textarea.value).toBe('/');
    expect(screen.getByTestId('composer-slash-menu')).toBeInTheDocument();
  });

  it('sends Escape interrupt via sendTuiAction when running/thinking and strictly respects Esc priority stack', async () => {
    const sendTuiActionSpy = vi
      .fn()
      .mockResolvedValue({ ok: true, tui_state: { status: 'idle' } });
    const { sessionName } = setupComposerStore({
      sessionStatus: 'running',
      tuiStatus: 'thinking',
      sendTuiActionSpy,
    });
    const popSpy = vi.fn().mockResolvedValue(true);
    useWorkbenchStore.setState({ popBreadcrumb: popSpy });

    render(<ComposerBar sessionName={sessionName} />);
    const textarea = screen.getByRole('textbox') as HTMLTextAreaElement;

    // Layer 1: Upper modal open -> Esc must NOT interrupt session
    act(() => {
      useWorkbenchStore.setState({ settingsModalOpen: true });
    });
    fireEvent.keyDown(textarea, { key: 'Escape' });
    expect(sendTuiActionSpy).not.toHaveBeenCalled();

    // Layer 2: Slash menu open -> Esc closes slash menu first, does NOT interrupt
    act(() => {
      useWorkbenchStore.setState({ settingsModalOpen: false });
    });
    fireEvent.change(textarea, { target: { value: '/help' } });
    expect(screen.getByTestId('composer-slash-menu')).toBeInTheDocument();
    fireEvent.keyDown(textarea, { key: 'Escape' });
    expect(screen.queryByTestId('composer-slash-menu')).not.toBeInTheDocument();
    expect(sendTuiActionSpy).not.toHaveBeenCalled();

    // Layer 3: Reply target with empty text -> Esc clears reply quote first, does NOT interrupt
    fireEvent.change(textarea, { target: { value: '' } });
    act(() => {
      useWorkbenchStore.getState().setReplyTarget(TEST_SERVER_ID, sessionName, {
        turnId: 't-1',
        role: 'assistant',
        excerpt: 'quoted snippet',
      });
    });
    expect(screen.getByTestId('composer-reply-bar')).toBeInTheDocument();
    fireEvent.keyDown(textarea, { key: 'Escape' });
    expect(screen.queryByTestId('composer-reply-bar')).not.toBeInTheDocument();
    expect(sendTuiActionSpy).not.toHaveBeenCalled();

    // Layer 4: No upper overlays -> Esc interrupts running/thinking session and shows toast without popBreadcrumb
    fireEvent.keyDown(textarea, { key: 'Escape' });
    await waitFor(() => {
      expect(sendTuiActionSpy).toHaveBeenCalledTimes(1);
      expect(sendTuiActionSpy).toHaveBeenCalledWith(
        TEST_SERVER_ID,
        sessionName,
        ['Escape'],
        expect.objectContaining({
          toastMessage: '已发送中断信号 (Esc)',
          clearPendingReply: true,
        }),
      );
    });
    expect(popSpy).not.toHaveBeenCalled();
    expect(useWorkbenchStore.getState().toast?.message).toBe('已发送中断信号 (Esc)');
  });

  it('does NOT send Escape interrupt when session is idle', () => {
    const sendTuiActionSpy = vi.fn().mockResolvedValue({ ok: true });
    const { sessionName } = setupComposerStore({
      sessionStatus: 'idle',
      tuiStatus: 'idle',
      sendTuiActionSpy,
    });
    render(<ComposerBar sessionName={sessionName} />);
    const textarea = screen.getByRole('textbox') as HTMLTextAreaElement;

    fireEvent.keyDown(textarea, { key: 'Escape' });
    expect(sendTuiActionSpy).not.toHaveBeenCalled();
  });

  it('supports Ctrl/Cmd+Enter send in Enter mode and Alt+Enter explicit newline', async () => {
    const { sessionName, sendMessageMock } = setupComposerStore();
    render(<ComposerBar sessionName={sessionName} />);
    const textarea = screen.getByRole('textbox') as HTMLTextAreaElement;

    // Alt+Enter inserts newline at caret without sending
    fireEvent.change(textarea, { target: { value: 'hello world' } });
    textarea.setSelectionRange(5, 5);
    fireEvent.keyDown(textarea, { key: 'Enter', altKey: true });
    expect(sendMessageMock).not.toHaveBeenCalled();
    expect(textarea.value).toBe('hello\n world');

    // Ctrl+Enter sends even when sendShortcut === 'enter'
    fireEvent.keyDown(textarea, { key: 'Enter', ctrlKey: true });
    await waitFor(() => {
      expect(sendMessageMock).toHaveBeenCalledWith('hello\n world', [], undefined);
    });

    // Cmd+Enter also sends when sendShortcut === 'enter'
    sendMessageMock.mockClear();
    fireEvent.change(textarea, { target: { value: 'cmd enter in enter mode' } });
    fireEvent.keyDown(textarea, { key: 'Enter', metaKey: true });
    await waitFor(() => {
      expect(sendMessageMock).toHaveBeenCalledWith('cmd enter in enter mode', [], undefined);
    });
  });
});

describe('Terminal focus isolation, focus restoration, and sidebar/global shortcuts', () => {
  beforeEach(() => {
    localStorage.clear();
    useI18nStore.getState().resetI18nState();
    useReviewStore.getState().resetAll();
    xtermFocusCalls.length = 0;
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('never intercepts Escape, ArrowUp/Down, j/k, Enter, or terminal Ctrl keys when focus is inside terminal surface', async () => {
    render(<App />);
    await waitFor(() => {
      expect(screen.getByRole('heading', { name: '并行战线总览' })).toBeInTheDocument();
    });

    // Drill into child worker so navStack.length > 1 (popBreadcrumb would fire if Esc were stolen!)
    const sidebar = screen.getByLabelText('项目与会话列表');
    fireEvent.click(within(sidebar).getByRole('button', { name: /^as-tmux-core\b/ }));
    await waitFor(() => {
      expect(screen.getByTestId('worker-subtasks-inspector')).toBeInTheDocument();
    });
    fireEvent.click(
      within(screen.getByTestId('worker-subtasks-inspector')).getByRole('button', {
        name: /as-tmux-cc-parser/,
      }),
    );
    await waitFor(() => {
      expect(screen.getByRole('button', { name: '返回' })).toBeInTheDocument();
    });

    // Also attach a reply target so we verify ComposerBar's capture-phase Esc listener yields to terminal!
    const { selectedServerId, activeSessionName } = useWorkbenchStore.getState();
    act(() => {
      useWorkbenchStore.getState().setReplyTarget(selectedServerId, activeSessionName, {
        turnId: 't-reply',
        role: 'assistant',
        excerpt: 'keep me alive when Esc is pressed in terminal',
      });
    });

    // Open bottom terminal drawer via Ctrl+`
    fireEvent.keyDown(window, { key: '`', code: 'Backquote', ctrlKey: true });
    const drawer = await screen.findByTestId('shell-drawer');
    const xtermDiv = await waitFor(() => {
      const el = drawer.querySelector('.xterm');
      expect(el).not.toBeNull();
      return el as HTMLElement;
    });

    // Dispatch Escape directly on `.xterm` div (NOT helper textarea!) -> must NOT popBreadcrumb and must NOT clear replyTarget
    const escEv = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true });
    xtermDiv.dispatchEvent(escEv);
    expect(escEv.defaultPrevented).toBe(false);
    expect(screen.getByRole('button', { name: '返回' })).toBeInTheDocument();
    expect(screen.getByTestId('composer-reply-bar')).toBeInTheDocument();

    // Dispatch terminal keys (ArrowUp, ArrowDown, j, k, Tab, Shift+Tab, Ctrl+C/D/R/L/U/W/A/E, Ctrl+K, Ctrl+B, F1)
    const terminalKeys: KeyboardEventInit[] = [
      { key: 'ArrowUp' },
      { key: 'ArrowDown' },
      { key: 'ArrowLeft' },
      { key: 'ArrowRight' },
      { key: 'Tab' },
      { key: 'Tab', shiftKey: true },
      { key: 'j' },
      { key: 'k' },
      { key: 'Enter' },
      { key: 'c', ctrlKey: true },
      { key: 'd', ctrlKey: true },
      { key: 'r', ctrlKey: true },
      { key: 'l', ctrlKey: true },
      { key: 'u', ctrlKey: true },
      { key: 'w', ctrlKey: true },
      { key: 'a', ctrlKey: true },
      { key: 'e', ctrlKey: true },
      { key: 'k', ctrlKey: true },
      { key: 'b', ctrlKey: true },
      { key: 'F1' },
    ];
    for (const init of terminalKeys) {
      const ev = new KeyboardEvent('keydown', { ...init, bubbles: true, cancelable: true });
      xtermDiv.dispatchEvent(ev);
      expect(ev.defaultPrevented, `key ${JSON.stringify(init)} should not be prevented inside terminal`).toBe(false);
    }

    // CommandPalette, SettingsModal must stay closed and LeftSidebar must stay open
    expect(useWorkbenchStore.getState().commandPaletteOpen).toBe(false);
    expect(useWorkbenchStore.getState().settingsModalOpen).toBe(false);
    expect(useWorkbenchStore.getState().leftSidebarOpen).toBe(true);

    // Explicit global toggle Ctrl+` STILL toggles drawer closed even when dispatched from inside terminal!
    fireEvent.keyDown(xtermDiv, { key: '`', code: 'Backquote', ctrlKey: true });
    expect(useWorkbenchStore.getState().shellDrawerOpen).toBe(false);
  });

  it('restores xterm focus when clicking terminal tabs or toolbar buttons and switches tabs with Ctrl+PageDown/PageUp', async () => {
    render(<App />);
    await waitFor(() => {
      expect(screen.getByRole('heading', { name: '并行战线总览' })).toBeInTheDocument();
    });

    // Open terminal drawer and verify live DemoClient is wired
    const { selectedServerId } = useWorkbenchStore.getState();
    expect(getDaemonClient(selectedServerId)).toBeDefined();

    fireEvent.keyDown(window, { key: '`', code: 'Backquote', ctrlKey: true });
    const drawer = await screen.findByTestId('shell-drawer');
    await waitFor(() => {
      expect(drawer.querySelector('.xterm')).not.toBeNull();
    });

    // Create an OS shell tab via '+' button
    fireEvent.click(screen.getByTestId('shell-new-tab-btn'));
    await waitFor(() => {
      expect(useWorkbenchStore.getState().shellTabs.length).toBe(1);
    });
    const shellTabId = useWorkbenchStore.getState().shellTabs[0].id;
    expect(useWorkbenchStore.getState().activeShellTabId).toBe(shellTabId);

    // Click session tab -> switches to null and refocuses xterm
    xtermFocusCalls.length = 0;
    fireEvent.click(screen.getByTestId('terminal-session-tab'));
    expect(useWorkbenchStore.getState().activeShellTabId).toBeNull();
    await waitFor(() => {
      expect(xtermFocusCalls.length).toBeGreaterThan(0);
    });

    // Click already-active session tab -> bumps focusNonce and refocuses xterm again
    xtermFocusCalls.length = 0;
    fireEvent.click(screen.getByTestId('terminal-session-tab'));
    await waitFor(() => {
      expect(xtermFocusCalls.length).toBeGreaterThan(0);
    });

    // Click maximize button -> refocuses xterm
    xtermFocusCalls.length = 0;
    fireEvent.click(screen.getByTestId('shell-maximize-btn'));
    await waitFor(() => {
      expect(xtermFocusCalls.length).toBeGreaterThan(0);
    });

    // Ctrl+PageDown cycles from session tab (null) to shell tab, Ctrl+PageUp cycles back
    fireEvent.keyDown(drawer, { key: 'PageDown', ctrlKey: true });
    expect(useWorkbenchStore.getState().activeShellTabId).toBe(shellTabId);

    fireEvent.keyDown(drawer, { key: 'PageUp', ctrlKey: true });
    expect(useWorkbenchStore.getState().activeShellTabId).toBeNull();
  });

  it('supports ArrowUp/ArrowDown + Enter navigation inside SessionSidebar and lists all new shortcuts in SettingsModal', async () => {
    render(<App />);
    await waitFor(() => {
      expect(screen.getByRole('heading', { name: '并行战线总览' })).toBeInTheDocument();
    });

    // Sidebar ArrowDown/ArrowUp + Enter navigation when focus is inside sidebar
    const sidebar = screen.getByLabelText('项目与会话列表');
    const secBtn = within(sidebar).getByRole('button', { name: /^secretary\b/ });
    secBtn.focus();
    fireEvent.keyDown(secBtn, { key: 'ArrowDown' });
    fireEvent.keyDown(secBtn, { key: 'ArrowDown' });
    fireEvent.keyDown(secBtn, { key: 'Enter' });
    await waitFor(() => {
      expect(useWorkbenchStore.getState().activeSessionName).not.toBe('secretary');
    });

    // Open shortcuts tab via F1 and verify all newly added shortcut rows render
    fireEvent.keyDown(window, { key: 'F1' });
    const dialog = await screen.findByRole('dialog', { name: '设置中心' });
    expect(dialog).toHaveTextContent('回溯当前会话历史消息');
    expect(dialog).toHaveTextContent('发送中断信号');
    expect(dialog).toHaveTextContent('无论 Enter 发送模式如何');
    expect(dialog).toHaveTextContent('Ctrl + Shift + C / V');
    expect(dialog).toHaveTextContent('Ctrl + PageUp / PageDown');

    // Escape closes SettingsModal cleanly
    fireEvent.keyDown(window, { key: 'Escape' });
    expect(useWorkbenchStore.getState().settingsModalOpen).toBe(false);
  });

  it('does not steal sidebar j/k keys when CommandPalette is open', () => {
    useWorkbenchStore.setState({
      selectedServerId: TEST_SERVER_ID,
      activeServerId: TEST_SERVER_ID,
      commandPaletteOpen: true,
      servers: {
        [TEST_SERVER_ID]: {
          profile: makeProfile(),
          connectionStatus: 'connected',
          state: {
            server: {
              server_id: TEST_SERVER_ID,
              hostname: 'h',
              platform: 'linux',
              version: '1',
              home: '/tmp',
            },
            sessions: [
              { name: 'secretary', role: 'secretary', engine: 'agy', status: 'idle', dir: '/tmp' },
              { name: 'w1', role: 'worker', engine: 'claude', status: 'idle', dir: '/tmp' },
            ],
            decisions: [],
            todos: [],
            reminders: [],
            updated_at: new Date().toISOString(),
          },
        },
      },
    });
    render(<SessionSidebar />);
    const ev = new KeyboardEvent('keydown', { key: 'j', bubbles: true, cancelable: true });
    window.dispatchEvent(ev);
    expect(ev.defaultPrevented).toBe(false);
  });
});
