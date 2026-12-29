import type {
  ClipboardImageResult,
  LocalBootstrapState,
  LocalDaemonInfo,
  LocalVoiceDetection,
  NativeNotificationPayload,
  NavigatePayload,
  OpenLocalPathOptions,
  OpenLocalPathResult,
  PickedFileAttachment,
  QuitContext,
  QuitExecutionMode,
  ServerConnectionResult,
  ServerProfile,
  SshHostEntry,
  VoiceSettingsPublic,
  VoiceSettingsUpdate,
  VoiceTranscribeRequest,
  VoiceTranscribeResult,
  WindowActivityState,
  WorkbenchDesktopBridge,
} from '../types/protocol';
import { normalizeLocalPathInput } from '../utils/url';

const WORKBENCH_API_PREFIX = '/api/v1/workbench';

export type TauriInvokeFn = <T = unknown>(
  cmd: string,
  args?: Record<string, unknown>,
) => Promise<T>;

export type TauriListenFn = <T = unknown>(
  event: string,
  handler: (event: { payload: T }) => void,
) => Promise<() => void>;

export interface TauriBridgeOptions {
  invokeFn?: TauriInvokeFn;
  listenFn?: TauriListenFn;
  fetchImpl?: typeof fetch;
  platform?: string;
}

interface TauriInternals {
  invoke?: TauriInvokeFn;
}

export function isTauriRuntime(): boolean {
  if (typeof window === 'undefined') return false;
  const w = window as unknown as {
    __TAURI_INTERNALS__?: TauriInternals;
    __TAURI__?: unknown;
  };
  return Boolean(w.__TAURI_INTERNALS__?.invoke || w.__TAURI__);
}

function guessPlatform(): string {
  if (typeof navigator === 'undefined') return 'linux';
  const plat = (navigator.platform || '').toLowerCase();
  if (plat.includes('mac') || plat.includes('darwin')) return 'darwin';
  if (plat.includes('win')) return 'win32';
  return 'linux';
}

async function defaultInvoke<T = unknown>(
  cmd: string,
  args?: Record<string, unknown>,
): Promise<T> {
  const core = await import('@tauri-apps/api/core');
  return core.invoke<T>(cmd, args);
}

async function defaultListen<T = unknown>(
  event: string,
  handler: (ev: { payload: T }) => void,
): Promise<() => void> {
  const evApi = await import('@tauri-apps/api/event');
  return evApi.listen<T>(event, handler);
}

export function resolveQuitPlanSummary(ctx: QuitContext): {
  requiresConfirmation: boolean;
  activeWorkerNames: string[];
  defaultAction: QuitExecutionMode;
} {
  if (ctx.workerQueryError !== undefined) {
    return {
      requiresConfirmation: true,
      activeWorkerNames: [],
      defaultAction: 'shell_only',
    };
  }
  const names = (ctx.activeWorkers ?? [])
    .map((w) => String(w.name || '').trim())
    .filter(Boolean);
  if (!ctx.daemonRunning && names.length === 0) {
    return {
      requiresConfirmation: false,
      activeWorkerNames: [],
      defaultAction: 'shell_only',
    };
  }
  return {
    requiresConfirmation: true,
    activeWorkerNames: names,
    defaultAction: 'shell_only',
  };
}

export function createTauriBridge(
  options: TauriBridgeOptions = {},
): WorkbenchDesktopBridge {
  const invokeFn: TauriInvokeFn = options.invokeFn ?? defaultInvoke;
  const listenFn: TauriListenFn = options.listenFn ?? defaultListen;
  const getFetch = (): typeof fetch | undefined =>
    options.fetchImpl ??
    (typeof globalThis.fetch === 'function' ? globalThis.fetch.bind(globalThis) : undefined);

  const navigateListeners = new Set<(payload: NavigatePayload) => void>();
  let cachedDaemon: LocalDaemonInfo | null = null;
  let bootstrapInFlight: Promise<LocalBootstrapState> | null = null;

  const updateDaemonCache = (info: Partial<LocalDaemonInfo> | null) => {
    if (!info || !info.url) return;
    cachedDaemon = {
      found: Boolean(info.found),
      url: info.url.replace(/\/+$/, ''),
      port: info.port ?? 17830,
      token: info.token ?? '',
      pid: info.pid,
    };
  };

  async function ensureDaemonEndpoint(): Promise<LocalDaemonInfo | null> {
    if (cachedDaemon?.found && cachedDaemon.url) {
      return cachedDaemon;
    }
    if (bootstrapInFlight) {
      try {
        await bootstrapInFlight;
      } catch {
        // ignore bootstrap error; fall through to live probe
      }
      if (cachedDaemon?.found && cachedDaemon.url) {
        return cachedDaemon;
      }
    }
    try {
      const info = await invokeFn<LocalDaemonInfo>('get_daemon_info');
      if (info) {
        updateDaemonCache(info);
        if (info.found) return cachedDaemon;
      }
    } catch {
      // daemon not ready yet
    }
    return null;
  }

  async function workbenchRequest<T>(
    subpath: string,
    init?: RequestInit,
  ): Promise<{ ok: boolean; status: number; data?: T }> {
    const fetchFn = getFetch();
    const daemon = await ensureDaemonEndpoint();
    if (!fetchFn || !daemon?.found) {
      return { ok: false, status: 0 };
    }
    try {
      const method = (init?.method || 'GET').toUpperCase();
      const isWrite = method !== 'GET' && method !== 'HEAD';
      const resp = await fetchFn(`${daemon.url}${WORKBENCH_API_PREFIX}${subpath}`, {
        ...init,
        headers: {
          ...(daemon.token ? { Authorization: `Bearer ${daemon.token}` } : {}),
          ...(init?.body || isWrite ? { 'Content-Type': 'application/json' } : {}),
          ...(init?.headers ?? {}),
        },
      });
      const contentType = resp.headers?.get?.('content-type') || '';
      if (!contentType.includes('application/json')) {
        return { ok: false, status: resp.status };
      }
      const data = (await resp.json()) as T;
      return { ok: resp.ok, status: resp.status, data };
    } catch {
      return { ok: false, status: 0 };
    }
  }

  function subscribeTauriEvent<T>(
    eventName: string,
    handler: (payload: T) => void,
  ): () => void {
    let active = true;
    let unlisten: (() => void) | null = null;
    void listenFn<T>(eventName, (ev) => {
      if (active) {
        handler(ev.payload);
      }
    })
      .then((fn) => {
        if (!active) {
          fn();
        } else {
          unlisten = fn;
        }
      })
      .catch(() => {
        // ignore event registration failure outside Tauri
      });
    return () => {
      active = false;
      unlisten?.();
      unlisten = null;
    };
  }

  const bridge: WorkbenchDesktopBridge = {
    isElectron: true,
    isTauri: true,
    hasCustomTitlebar: false,
    supportsWorkbenchApi: true,
    platform: options.platform ?? guessPlatform(),

    async detectWorkbenchHost() {
      const daemon = await ensureDaemonEndpoint();
      return Boolean(daemon?.found);
    },

    syncWindowTitle(title: string) {
      const clean = typeof title === 'string' ? title.trim() : '';
      if (!clean) return;
      if (typeof document !== 'undefined') {
        document.title = clean;
      }
      void invokeFn('set_window_title', { title: clean }).catch(() => {});
    },

    async getAppInfo() {
      try {
        const info = await invokeFn<{ platform: string; version: string; runtime: string }>(
          'get_app_info',
        );
        if (info?.platform) {
          bridge.platform = info.platform;
        }
        return {
          platform: info?.platform || bridge.platform || 'linux',
          version: info?.version || '0.1.0',
          electronVersion: info?.runtime || 'tauri-2',
        };
      } catch {
        return {
          platform: bridge.platform || 'linux',
          version: '0.1.0',
          electronVersion: 'tauri-2',
        };
      }
    },

    async listServers() {
      const res = await workbenchRequest<{ profiles?: ServerProfile[] }>('/servers', {
        method: 'GET',
      });
      if (res.ok && Array.isArray(res.data?.profiles)) {
        return res.data.profiles;
      }
      return [];
    },

    async getActiveServerId() {
      const res = await workbenchRequest<{ activeServerId?: string | null }>('/servers/active', {
        method: 'GET',
      });
      if (res.ok && res.data) {
        const id = (res.data.activeServerId || '').trim();
        return id && id !== 'all' ? id : null;
      }
      return null;
    },

    async saveServer(profile: ServerProfile) {
      const res = await workbenchRequest<{ profiles?: ServerProfile[] }>('/servers', {
        method: 'POST',
        body: JSON.stringify(profile),
      });
      if (res.ok && Array.isArray(res.data?.profiles)) {
        return res.data.profiles;
      }
      return [];
    },

    async removeServer(serverId: string) {
      const res = await workbenchRequest<{ profiles?: ServerProfile[] }>(
        `/servers/${encodeURIComponent(serverId)}`,
        { method: 'DELETE' },
      );
      if (res.ok && Array.isArray(res.data?.profiles)) {
        return res.data.profiles;
      }
      return [];
    },

    async detectLocalDaemon(): Promise<LocalDaemonInfo> {
      try {
        const info = await invokeFn<LocalDaemonInfo>('get_daemon_info');
        updateDaemonCache(info);
        return info;
      } catch {
        return {
          found: false,
          url: 'http://127.0.0.1:17830',
          port: 17830,
          token: '',
        };
      }
    },

    async bootstrapLocal(): Promise<LocalBootstrapState> {
      if (bootstrapInFlight) {
        return bootstrapInFlight;
      }
      const p = invokeFn<LocalBootstrapState>('ensure_daemon_ready_cmd').then((state) => {
        if (state.daemonRunning) {
          updateDaemonCache({
            found: true,
            url: state.daemonUrl,
            port: state.daemonPort,
            token: state.token,
          });
        }
        return state;
      });
      bootstrapInFlight = p;
      try {
        return await p;
      } finally {
        if (bootstrapInFlight === p) {
          bootstrapInFlight = null;
        }
      }
    },

    async getBootstrapState(): Promise<LocalBootstrapState> {
      const cached = await invokeFn<LocalBootstrapState | null>('get_bootstrap_state');
      if (cached) {
        if (cached.daemonRunning) {
          updateDaemonCache({
            found: true,
            url: cached.daemonUrl,
            port: cached.daemonPort,
            token: cached.token,
          });
        }
        return cached;
      }
      const local = await bridge.detectLocalDaemon();
      return {
        phase: local.found ? 'ready' : 'idle',
        daemonRunning: local.found,
        secretaryRunning: local.found,
        daemonUrl: local.url,
        daemonPort: local.port,
        token: local.token,
        updatedAt: Date.now(),
      };
    },

    onBootstrapStateChange(listener) {
      return subscribeTauriEvent<LocalBootstrapState>('curia://bootstrap-state', (state) => {
        if (state.daemonRunning) {
          updateDaemonCache({
            found: true,
            url: state.daemonUrl,
            port: state.daemonPort,
            token: state.token,
          });
        }
        listener(state);
      });
    },

    async restartLocalDaemon(): Promise<LocalBootstrapState> {
      cachedDaemon = null;
      const p = invokeFn<LocalBootstrapState>('restart_daemon_cmd').then((state) => {
        if (state.daemonRunning) {
          updateDaemonCache({
            found: true,
            url: state.daemonUrl,
            port: state.daemonPort,
            token: state.token,
          });
        }
        return state;
      });
      bootstrapInFlight = p;
      try {
        return await p;
      } finally {
        if (bootstrapInFlight === p) {
          bootstrapInFlight = null;
        }
      }
    },

    async getQuitContext(): Promise<QuitContext> {
      return invokeFn<QuitContext>('get_quit_context');
    },

    async requestQuit(): Promise<void> {
      await invokeFn('request_quit');
    },

    async executeQuit(mode: QuitExecutionMode): Promise<void> {
      if (mode === 'cancel') return;
      await invokeFn('execute_quit', { mode });
    },

    async importSshConfig(): Promise<SshHostEntry[]> {
      const res = await workbenchRequest<{ hosts?: SshHostEntry[] }>('/ssh-hosts', {
        method: 'GET',
      });
      if (res.ok && Array.isArray(res.data?.hosts)) {
        return res.data.hosts;
      }
      return [];
    },

    async connectServer(profile: ServerProfile): Promise<ServerConnectionResult> {
      const res = await workbenchRequest<ServerConnectionResult>('/servers/connect', {
        method: 'POST',
        body: JSON.stringify(profile),
      });
      if (res.data && typeof res.data.connected === 'boolean') {
        return res.data;
      }
      if (profile.kind === 'local') {
        const local = await bridge.detectLocalDaemon();
        const url = (local.url || profile.url || 'http://127.0.0.1:17830').replace(/\/+$/, '');
        return {
          serverId: profile.id,
          connected: local.found,
          localUrl: url,
          wsBaseUrl: url.replace(/^http/i, 'ws'),
          token: local.token || profile.token || '',
          remotePort: local.port,
          ...(local.found ? {} : { error: 'Local Curia daemon is not running' }),
        };
      }
      return {
        serverId: profile.id,
        connected: false,
        localUrl: '',
        wsBaseUrl: '',
        token: '',
        error: 'Local Curia daemon workbench API is unavailable',
      };
    },

    async disconnectServer(serverId: string) {
      await workbenchRequest<{ ok?: boolean }>('/servers/disconnect', {
        method: 'POST',
        body: JSON.stringify({ serverId }),
      });
      return { ok: true };
    },

    async readClipboardImage(): Promise<ClipboardImageResult | null> {
      try {
        const res = await invokeFn<ClipboardImageResult | null>('read_clipboard_image');
        return res ?? null;
      } catch {
        return null;
      }
    },

    async writeClipboardText(text: string) {
      try {
        const ok = await invokeFn<boolean>('write_clipboard_text', { text });
        return { ok: Boolean(ok) };
      } catch {
        return { ok: false };
      }
    },

    async pickFiles(): Promise<PickedFileAttachment[]> {
      try {
        const files = await invokeFn<PickedFileAttachment[]>('pick_files');
        return Array.isArray(files) ? files : [];
      } catch {
        return [];
      }
    },

    async showNotification(payload: NativeNotificationPayload) {
      try {
        const ok = await invokeFn<boolean>('show_native_notification', {
          title: payload.title,
          body: payload.body,
        });
        return { ok: Boolean(ok) };
      } catch {
        return { ok: false };
      }
    },

    async openExternal(url: string) {
      if (!/^https?:\/\//i.test(url.trim())) {
        return { ok: false };
      }
      try {
        const ok = await invokeFn<boolean>('open_external_url', { url: url.trim() });
        return { ok: Boolean(ok) };
      } catch {
        return { ok: false };
      }
    },

    async openLocalPath(
      path: string,
      opts?: OpenLocalPathOptions,
    ): Promise<OpenLocalPathResult> {
      const normalized = normalizeLocalPathInput(path);
      if (!normalized) {
        return { ok: false, error: 'Invalid local path' };
      }
      try {
        const res = await invokeFn<OpenLocalPathResult>('open_local_path', {
          path: normalized,
          reveal: Boolean(opts?.reveal),
        });
        return {
          ok: Boolean(res?.ok),
          ...(res?.revealed !== undefined ? { revealed: Boolean(res.revealed) } : {}),
          ...(res?.downgraded !== undefined ? { downgraded: Boolean(res.downgraded) } : {}),
          ...(res?.error ? { error: String(res.error) } : {}),
        };
      } catch (err) {
        const message =
          typeof err === 'string'
            ? err
            : err instanceof Error
              ? err.message
              : String(err || 'Failed to open local path');
        return { ok: false, error: message };
      }
    },

    onNavigate(listener) {
      navigateListeners.add(listener);
      return () => {
        navigateListeners.delete(listener);
      };
    },

    async minimizeWindow() {
      try {
        const ok = await invokeFn<boolean>('minimize_window');
        return { ok: Boolean(ok) };
      } catch {
        return { ok: false };
      }
    },

    async toggleMaximizeWindow() {
      try {
        const maximized = await invokeFn<boolean>('toggle_maximize_window');
        return { maximized: Boolean(maximized) };
      } catch {
        return { maximized: false };
      }
    },

    async closeWindow() {
      try {
        const ok = await invokeFn<boolean>('hide_window_to_tray');
        return { ok: Boolean(ok) };
      } catch {
        return { ok: false };
      }
    },

    async isWindowMaximized() {
      try {
        return Boolean(await invokeFn<boolean>('is_window_maximized'));
      } catch {
        return false;
      }
    },

    onWindowMaximizedChange(listener) {
      return subscribeTauriEvent<boolean>('curia://window-maximized', listener);
    },

    onWindowActivityChange(listener: (state: WindowActivityState) => void) {
      return subscribeTauriEvent<WindowActivityState>('curia://window-activity', listener);
    },

    async getVoiceSettings(): Promise<VoiceSettingsPublic> {
      const res = await workbenchRequest<VoiceSettingsPublic>('/voice/settings', {
        method: 'GET',
      });
      if (res.ok && res.data) {
        return res.data;
      }
      return {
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
      };
    },

    async saveVoiceSettings(update: VoiceSettingsUpdate): Promise<VoiceSettingsPublic> {
      const res = await workbenchRequest<VoiceSettingsPublic>('/voice/settings', {
        method: 'PUT',
        body: JSON.stringify(update),
      });
      if (res.ok && res.data) {
        return res.data;
      }
      return bridge.getVoiceSettings!();
    },

    async detectLocalVoice(): Promise<LocalVoiceDetection> {
      const res = await workbenchRequest<LocalVoiceDetection>('/voice/detect', {
        method: 'GET',
      });
      if (res.ok && res.data) {
        return res.data;
      }
      return {
        available: false,
        backends: [],
        hint: 'Local daemon voice service unavailable.',
      };
    },

    async transcribeVoice(req: VoiceTranscribeRequest): Promise<VoiceTranscribeResult> {
      const res = await workbenchRequest<VoiceTranscribeResult>('/voice/transcribe', {
        method: 'POST',
        body: JSON.stringify(req),
      });
      if (res.data && typeof res.data.ok === 'boolean') {
        return res.data;
      }
      return {
        ok: false,
        error: 'Local daemon voice transcription is unavailable.',
      };
    },
  };

  return bridge;
}
