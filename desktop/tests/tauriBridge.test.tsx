import { cleanup, fireEvent, render } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../src/App';
import { getDesktopBridge, resetBrowserBridgeCache } from '../src/api/bridge';
import {
  createTauriBridge,
  isTauriRuntime,
  resolveQuitPlanSummary,
  type TauriInvokeFn,
  type TauriListenFn,
} from '../src/api/tauriBridge';
import { formatRuntimeLabel } from '../src/components/SettingsModal';
import { useWorkbenchStore } from '../src/store/workbenchStore';
import type { DesktopBridge, LocalBootstrapState, ServerProfile } from '../src/types/protocol';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('TauriBridge & native close/quit lifecycle', () => {
  const originalDesktopBridge = window.desktopBridge;
  const originalCuriaDesktop = window.curiaDesktop;
  const originalTauriInternals = (window as unknown as Record<string, unknown>).__TAURI_INTERNALS__;
  const originalTitle = document.title;

  beforeEach(() => {
    localStorage.clear();
    delete window.desktopBridge;
    delete window.curiaDesktop;
    delete (window as unknown as Record<string, unknown>).__TAURI_INTERNALS__;
    resetBrowserBridgeCache();
  });

  afterEach(() => {
    cleanup();
    window.desktopBridge = originalDesktopBridge;
    window.curiaDesktop = originalCuriaDesktop;
    if (originalTauriInternals === undefined) {
      delete (window as unknown as Record<string, unknown>).__TAURI_INTERNALS__;
    } else {
      (window as unknown as Record<string, unknown>).__TAURI_INTERNALS__ = originalTauriInternals;
    }
    document.title = originalTitle;
    resetBrowserBridgeCache();
    vi.restoreAllMocks();
  });

  it('detects Tauri runtime and switches getDesktopBridge() automatically without affecting BrowserBridge', () => {
    expect(isTauriRuntime()).toBe(false);
    expect(getDesktopBridge().isTauri).toBeUndefined();

    resetBrowserBridgeCache();
    (window as unknown as Record<string, unknown>).__TAURI_INTERNALS__ = {
      invoke: vi.fn(),
    };
    expect(isTauriRuntime()).toBe(true);
    const bridge = getDesktopBridge();
    expect(bridge.isTauri).toBe(true);
    expect(bridge.isElectron).toBe(true);
    expect(bridge.hasCustomTitlebar).toBe(false);
    expect(bridge.supportsWorkbenchApi).toBe(true);
  });

  it('bootstraps local Go daemon via Rust IPC and delegates workbench API calls with Bearer token', async () => {
    const invoked: Array<{ cmd: string; args?: Record<string, unknown> }> = [];
    const eventHandlers = new Map<string, (ev: { payload: unknown }) => void>();

    const invokeFn: TauriInvokeFn = vi.fn(async (cmd, args) => {
      invoked.push({ cmd, args });
      switch (cmd) {
        case 'get_app_info':
          return { platform: 'linux', version: '0.1.0', runtime: 'tauri-2.13.1' };
        case 'ensure_daemon_ready_cmd':
          return {
            phase: 'ready',
            daemonRunning: true,
            secretaryRunning: true,
            daemonUrl: 'http://127.0.0.1:17830',
            daemonPort: 17830,
            token: 'secret-daemon-tok',
            startedDaemon: true,
            updatedAt: Date.now(),
          } satisfies LocalBootstrapState;
        case 'get_daemon_info':
          return {
            found: true,
            url: 'http://127.0.0.1:17830',
            port: 17830,
            token: 'secret-daemon-tok',
            pid: 4242,
          };
        case 'show_native_notification':
        case 'write_clipboard_text':
        case 'open_external_url':
        case 'minimize_window':
        case 'hide_window_to_tray':
          return true;
        case 'toggle_maximize_window':
          return true;
        case 'is_window_maximized':
          return false;
        case 'read_clipboard_image':
          return {
            filename: 'clipboard-1.png',
            mime_type: 'image/png',
            data_base64: 'iVBORw0KGgo=',
            width: 10,
            height: 10,
          };
        case 'pick_files':
          return [
            {
              filename: 'design.md',
              mime_type: 'text/markdown',
              data_base64: btoa('# hi'),
              size: 4,
            },
          ];
        default:
          return undefined;
      }
    }) as TauriInvokeFn;

    const listenFn: TauriListenFn = vi.fn(async (event, handler) => {
      eventHandlers.set(event, handler as (ev: { payload: unknown }) => void);
      return () => {
        eventHandlers.delete(event);
      };
    }) as TauriListenFn;

    const sshProfile: ServerProfile = {
      id: 'remote-gpu',
      name: 'GPU Box',
      kind: 'ssh',
      ssh: { hostName: '10.0.0.5', user: 'dev', port: 22 },
    };

    const fetchCalls: Array<{ url: string; auth: string | null }> = [];
    const fetchImpl = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const hdrs = new Headers(init?.headers);
      fetchCalls.push({ url, auth: hdrs.get('Authorization') });
      if (url.endsWith('/api/v1/workbench/servers')) {
        return jsonResponse({ profiles: [sshProfile] });
      }
      if (url.endsWith('/api/v1/workbench/ssh-hosts')) {
        return jsonResponse({ hosts: [{ alias: 'gpu', hostName: '10.0.0.5', port: 22, identityFiles: [], proxyJump: [] }] });
      }
      if (url.endsWith('/api/v1/workbench/servers/connect')) {
        return jsonResponse({
          serverId: 'remote-gpu',
          connected: true,
          localUrl: 'http://127.0.0.1:49999',
          wsBaseUrl: 'ws://127.0.0.1:49999',
          token: 'remote-tok',
        });
      }
      if (url.endsWith('/api/v1/workbench/voice/detect')) {
        return jsonResponse({ available: true, backends: [{ id: 'whisper-cli', label: 'whisper-cli' }] });
      }
      return jsonResponse({ ok: true });
    }) as unknown as typeof fetch;

    const bridge = createTauriBridge({ invokeFn, listenFn, fetchImpl, platform: 'linux' });

    const info = await bridge.getAppInfo();
    expect(info.electronVersion).toBe('tauri-2.13.1');

    const boot = await bridge.bootstrapLocal?.();
    expect(boot?.phase).toBe('ready');
    expect(boot?.token).toBe('secret-daemon-tok');

    // Workbench API calls route through local Go daemon with Bearer token
    const servers = await bridge.listServers();
    expect(servers).toHaveLength(1);
    expect(servers[0].id).toBe('remote-gpu');
    expect(fetchCalls[0].url).toBe('http://127.0.0.1:17830/api/v1/workbench/servers');
    expect(fetchCalls[0].auth).toBe('Bearer secret-daemon-tok');

    const hosts = await bridge.importSshConfig();
    expect(hosts[0].alias).toBe('gpu');

    const conn = await bridge.connectServer(sshProfile);
    expect(conn.connected).toBe(true);
    expect(conn.localUrl).toBe('http://127.0.0.1:49999');

    const voice = await bridge.detectLocalVoice?.();
    expect(voice?.available).toBe(true);

    // Native capabilities
    expect((await bridge.showNotification({ title: 'Done', body: 'ok', serverId: 'local' })).ok).toBe(true);
    expect((await bridge.readClipboardImage())?.filename).toBe('clipboard-1.png');
    expect((await bridge.writeClipboardText('hello')).ok).toBe(true);
    expect((await bridge.pickFiles())[0].filename).toBe('design.md');
    expect((await bridge.openExternal('https://curia.work')).ok).toBe(true);
    expect((await bridge.openExternal('javascript:alert(1)')).ok).toBe(false);

    // Window title sync and close-to-tray (distinct from quit!)
    bridge.syncWindowTitle?.('secretary — Curia Workbench');
    expect(document.title).toBe('secretary — Curia Workbench');
    expect(invoked.some((c) => c.cmd === 'set_window_title')).toBe(true);

    expect((await bridge.closeWindow()).ok).toBe(true);
    expect(invoked.some((c) => c.cmd === 'hide_window_to_tray')).toBe(true);
    expect(invoked.some((c) => c.cmd === 'request_quit')).toBe(false);

    // Window activity event forwarding
    const activitySpy = vi.fn();
    const unsub = bridge.onWindowActivityChange?.(activitySpy);
    await Promise.resolve();
    eventHandlers.get('curia://window-activity')?.({
      payload: { focused: false, minimized: false, visible: false },
    });
    expect(activitySpy).toHaveBeenCalledWith({ focused: false, minimized: false, visible: false });
    unsub?.();
  });

  it('distinguishes Close vs Quit and validates 3-way sub-worker quit confirmation logic', async () => {
    const invoked: Array<{ cmd: string; args?: Record<string, unknown> }> = [];
    const invokeFn: TauriInvokeFn = vi.fn(async (cmd, args) => {
      invoked.push({ cmd, args });
      if (cmd === 'get_quit_context') {
        return {
          daemonRunning: true,
          daemonStartedByShell: true,
          activeWorkers: [
            { name: 'w-alpha', status: 'running', engine: 'claude' },
            { name: 'w-beta', status: 'waiting_permission', engine: 'codex' },
          ],
        };
      }
      return undefined;
    }) as TauriInvokeFn;

    const bridge = createTauriBridge({ invokeFn });

    // Daemon running even with 0 active sub workers -> still requires 3-way confirmation
    expect(
      resolveQuitPlanSummary({
        daemonRunning: true,
        daemonStartedByShell: true,
        activeWorkers: [],
      }),
    ).toEqual({
      requiresConfirmation: true,
      activeWorkerNames: [],
      defaultAction: 'shell_only',
    });

    // Only when daemon is NOT running -> immediate quiet exit
    expect(
      resolveQuitPlanSummary({
        daemonRunning: false,
        daemonStartedByShell: false,
        activeWorkers: [],
      }),
    ).toEqual({
      requiresConfirmation: false,
      activeWorkerNames: [],
      defaultAction: 'shell_only',
    });

    // Active sub workers present -> requires 3-way confirmation listing names
    const ctx = await bridge.getQuitContext!();
    expect(resolveQuitPlanSummary(ctx)).toEqual({
      requiresConfirmation: true,
      activeWorkerNames: ['w-alpha', 'w-beta'],
      defaultAction: 'shell_only',
    });

    // Cancel does NOT invoke execute_quit
    await bridge.executeQuit!('cancel');
    expect(invoked.some((c) => c.cmd === 'execute_quit')).toBe(false);

    // Quit shell only vs stop all invoke explicit modes
    await bridge.executeQuit!('shell_only');
    await bridge.executeQuit!('stop_all');
    expect(invoked.filter((c) => c.cmd === 'execute_quit')).toEqual([
      { cmd: 'execute_quit', args: { mode: 'shell_only' } },
      { cmd: 'execute_quit', args: { mode: 'stop_all' } },
    ]);

    // Ctrl+Q in App triggers bridge.requestQuit() (never closeWindow!)
    const requestQuitSpy = vi.fn(async () => {});
    const fakeBridge: DesktopBridge = {
      ...bridge,
      listServers: vi.fn(async () => []),
      detectLocalDaemon: vi.fn(async () => ({ found: false, url: 'http://127.0.0.1:17830', port: 17830, token: '' })),
      bootstrapLocal: vi.fn(async (): Promise<LocalBootstrapState> => ({
        phase: 'idle',
        daemonRunning: false,
        secretaryRunning: false,
        daemonUrl: 'http://127.0.0.1:17830',
        daemonPort: 17830,
        token: '',
        updatedAt: Date.now(),
      })),
      getBootstrapState: vi.fn(async (): Promise<LocalBootstrapState> => ({
        phase: 'idle',
        daemonRunning: false,
        secretaryRunning: false,
        daemonUrl: 'http://127.0.0.1:17830',
        daemonPort: 17830,
        token: '',
        updatedAt: Date.now(),
      })),
      onBootstrapStateChange: vi.fn(() => () => {}),
      onWindowActivityChange: vi.fn(() => () => {}),
      requestQuit: requestQuitSpy,
    };
    window.desktopBridge = fakeBridge;

    render(<App />);
    fireEvent.keyDown(window, { key: 'q', ctrlKey: true });
    // Key repeat while holding Ctrl+Q must not spam requestQuit
    fireEvent.keyDown(window, { key: 'q', ctrlKey: true, repeat: true });
    expect(requestQuitSpy).toHaveBeenCalledTimes(1);

    // Fail-closed quit summary when worker query failed / timed out
    expect(
      resolveQuitPlanSummary({
        daemonRunning: true,
        daemonStartedByShell: true,
        activeWorkers: [],
        workerQueryError: 'request timed out after 4s',
      }),
    ).toEqual({
      requiresConfirmation: true,
      activeWorkerNames: [],
      defaultAction: 'shell_only',
    });
  });

  it('restores savedProfiles and activeServerId after cold-start bootstrapLocal brings daemon up', async () => {
    let daemonUp = false;
    const savedRemote: ServerProfile = {
      id: 'ssh-prod',
      name: 'Prod GPU',
      kind: 'ssh',
      ssh: { hostName: '10.0.0.8', user: 'dev', port: 22 },
      autoConnect: true,
    };
    const savedLocal: ServerProfile = {
      id: 'local',
      name: 'Local Daemon',
      kind: 'local',
      url: 'http://127.0.0.1:17830',
      autoConnect: true,
    };

    const invokeFn: TauriInvokeFn = vi.fn(async (cmd) => {
      switch (cmd) {
        case 'get_daemon_info':
          return daemonUp
            ? {
                found: true,
                url: 'http://127.0.0.1:17830',
                port: 17830,
                token: 'cold-start-tok',
                pid: 9001,
              }
            : {
                found: false,
                url: 'http://127.0.0.1:17830',
                port: 17830,
                token: '',
              };
        case 'get_bootstrap_state':
          return null;
        case 'ensure_daemon_ready_cmd':
          daemonUp = true;
          return {
            phase: 'ready',
            daemonRunning: true,
            secretaryRunning: true,
            daemonUrl: 'http://127.0.0.1:17830',
            daemonPort: 17830,
            token: 'cold-start-tok',
            startedDaemon: true,
            updatedAt: Date.now(),
          } satisfies LocalBootstrapState;
        default:
          return undefined;
      }
    }) as TauriInvokeFn;

    const listenFn: TauriListenFn = vi.fn(async () => () => {}) as TauriListenFn;

    const fetchImpl = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith('/api/v1/workbench/servers')) {
        return jsonResponse({ profiles: [savedLocal, savedRemote] });
      }
      if (url.endsWith('/api/v1/workbench/servers/active')) {
        return jsonResponse({ activeServerId: 'ssh-prod' });
      }
      if (url.endsWith('/api/v1/workbench/voice/settings')) {
        return jsonResponse({
          enabled: false,
          mode: 'local',
          language: 'auto',
          localModel: 'small',
          localEndpoint: '',
          localCommand: '',
          apiEndpoint: 'https://api.openai.com/v1/audio/transcriptions',
          apiModel: 'whisper-1',
          hasApiKey: false,
          apiKeyMask: '',
        });
      }
      return jsonResponse({ ok: true });
    }) as unknown as typeof fetch;

    const bridge = createTauriBridge({ invokeFn, listenFn, fetchImpl, platform: 'linux' });
    window.desktopBridge = bridge;

    const switchServerSpy = vi.fn(async () => {});
    const prevSwitchServer = useWorkbenchStore.getState().switchServer;
    useWorkbenchStore.setState({
      savedProfiles: [],
      activeServerId: undefined,
      localBootstrap: null,
      switchServer: switchServerSpy as typeof prevSwitchServer,
    });

    try {
      await useWorkbenchStore.getState().bootstrap();
      const state = useWorkbenchStore.getState();
      expect(state.savedProfiles.map((p) => p.id)).toEqual(['local', 'ssh-prod']);
      expect(state.savedProfiles.find((p) => p.id === 'local')?.token).toBe('cold-start-tok');
      expect(switchServerSpy).toHaveBeenCalledTimes(1);
      expect(switchServerSpy).toHaveBeenCalledWith(
        expect.objectContaining({ id: 'ssh-prod', kind: 'ssh' }),
        { skipAutoBootstrap: true },
      );
    } finally {
      useWorkbenchStore.setState({ switchServer: prevSwitchServer });
    }
  });

  it('waits for in-flight bootstrapLocal inside ensureDaemonEndpoint before calling workbench API', async () => {
    let resolveBootstrap!: (state: LocalBootstrapState) => void;
    const bootPromise = new Promise<LocalBootstrapState>((resolve) => {
      resolveBootstrap = resolve;
    });

    const invokeFn: TauriInvokeFn = vi.fn(async (cmd) => {
      if (cmd === 'ensure_daemon_ready_cmd') {
        return bootPromise;
      }
      if (cmd === 'get_daemon_info') {
        return { found: false, url: 'http://127.0.0.1:17830', port: 17830, token: '' };
      }
      return undefined;
    }) as TauriInvokeFn;

    const fetchImpl = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith('/api/v1/workbench/servers')) {
        return jsonResponse({
          profiles: [{ id: 'remote-1', name: 'Remote 1', kind: 'direct_url', url: 'http://127.0.0.1:19999' }],
        });
      }
      if (url.endsWith('/api/v1/workbench/servers/active')) {
        return jsonResponse({ activeServerId: 'remote-1' });
      }
      return jsonResponse({ ok: true });
    }) as unknown as typeof fetch;

    const bridge = createTauriBridge({ invokeFn, fetchImpl, platform: 'linux' });

    const pendingBoot = bridge.bootstrapLocal!();
    const pendingList = bridge.listServers();
    const pendingActive = bridge.getActiveServerId!();

    resolveBootstrap({
      phase: 'ready',
      daemonRunning: true,
      secretaryRunning: true,
      daemonUrl: 'http://127.0.0.1:17830',
      daemonPort: 17830,
      token: 'inflight-tok',
      startedDaemon: true,
      updatedAt: Date.now(),
    });

    const [boot, servers, activeId] = await Promise.all([pendingBoot, pendingList, pendingActive]);
    expect(boot.phase).toBe('ready');
    expect(servers.map((s) => s.id)).toEqual(['remote-1']);
    expect(activeId).toBe('remote-1');
  });

  it('formats About runtime label without hardcoded Electron prefix in Tauri mode', () => {
    expect(
      formatRuntimeLabel({ platform: 'linux', version: '0.1.0', electronVersion: 'tauri-2.13.1' }, true),
    ).toBe('Tauri 2.13.1 (linux)');
    expect(
      formatRuntimeLabel({ platform: 'darwin', version: '0.1.0', electronVersion: 'tauri-2' }, false),
    ).toBe('Tauri 2 (darwin)');
    expect(
      formatRuntimeLabel({ platform: 'darwin', version: '0.1.0', electronVersion: '34.0.0' }, false),
    ).toBe('Electron 34.0.0 (darwin)');
    expect(formatRuntimeLabel(null, true)).toBe('Web / Renderer Mode');
  });
});
