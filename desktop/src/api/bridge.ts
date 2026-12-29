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
import { createTauriBridge, isTauriRuntime } from './tauriBridge';
import { copyViaLegacyExecCommand } from '../utils/clipboardLegacy';
import { normalizeLocalPathInput } from '../utils/url';

const STORAGE_KEY = 'curia.desktop.servers.v1';
const ACTIVE_SERVER_STORAGE_KEY = 'curia.desktop.active_server_id';
const VOICE_STORAGE_KEY = 'curia.desktop.voice.v1';
const WORKBENCH_AUTH_TOKEN_KEY = 'curia.workbench.auth_token.v1';
const WORKBENCH_API_PREFIX = '/api/v1/workbench';

const DEFAULT_WEB_VOICE_SETTINGS: VoiceSettingsPublic = {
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

interface WorkbenchHostInfo {
  ok: boolean;
  mode: string;
  platform?: string;
  version?: string;
  daemonUrl?: string;
  daemonFound?: boolean;
}

export interface BrowserBridgeOptions {
  /** Optional base URL for `/api/v1/workbench/*` (defaults to same-origin relative URLs). */
  apiBase?: string;
  /** Optional Bearer token for authenticated `/api/v1/workbench/*` hosts (e.g. embedded in Go Daemon). */
  authToken?: string;
  /** Optional custom fetch implementation (primarily for unit tests). */
  fetchImpl?: typeof fetch;
  /** When true, treat the Go workbench API as available without waiting for initial probe. */
  assumeWorkbenchApi?: boolean;
}

function resolveBrowserWorkbenchAuthToken(explicitToken?: string): string {
  if (explicitToken && explicitToken.trim()) {
    return explicitToken.trim();
  }
  if (typeof window === 'undefined' || typeof window.location === 'undefined') {
    return '';
  }
  let token = '';
  try {
    const hash = window.location.hash || '';
    if (hash.startsWith('#')) {
      const params = new URLSearchParams(hash.slice(1));
      const fromHash = (params.get('token') || '').trim();
      if (fromHash) {
        token = fromHash;
        params.delete('token');
        const nextHash = params.toString() ? `#${params.toString()}` : '';
        window.history?.replaceState?.(
          null,
          '',
          `${window.location.pathname}${window.location.search}${nextHash}`,
        );
      }
    }
    if (!token && window.location.search) {
      const params = new URLSearchParams(window.location.search);
      const fromQuery = (params.get('token') || '').trim();
      if (fromQuery) {
        token = fromQuery;
        params.delete('token');
        const nextSearch = params.toString() ? `?${params.toString()}` : '';
        window.history?.replaceState?.(
          null,
          '',
          `${window.location.pathname}${nextSearch}${window.location.hash || ''}`,
        );
      }
    }
    if (token) {
      window.sessionStorage?.setItem(WORKBENCH_AUTH_TOKEN_KEY, token);
      return token;
    }
    return (window.sessionStorage?.getItem(WORKBENCH_AUTH_TOKEN_KEY) || '').trim();
  } catch {
    return token;
  }
}

function arrayBufferToBase64(buffer: ArrayBuffer): string {
  const bytes = new Uint8Array(buffer);
  const chunkSize = 0x8000;
  let binary = '';
  for (let i = 0; i < bytes.length; i += chunkSize) {
    const slice = bytes.subarray(i, i + chunkSize);
    binary += String.fromCharCode(...slice);
  }
  return btoa(binary);
}

function extensionForImageMime(mime: string): string {
  const low = mime.toLowerCase();
  if (low.includes('jpeg') || low.includes('jpg')) return 'jpg';
  if (low.includes('webp')) return 'webp';
  if (low.includes('gif')) return 'gif';
  return 'png';
}

function canAttemptWorkbenchFetch(explicitApiBase?: string): boolean {
  if (explicitApiBase && /^https?:\/\//i.test(explicitApiBase)) {
    return true;
  }
  if (typeof window === 'undefined' || typeof window.location === 'undefined') {
    return false;
  }
  const proto = window.location.protocol;
  return proto === 'http:' || proto === 'https:';
}

export function createBrowserBridge(
  options: BrowserBridgeOptions = {},
): WorkbenchDesktopBridge {
  const listeners = new Set<(payload: NavigatePayload) => void>();
  const apiBase = (options.apiBase || '').replace(/\/+$/, '');
  const workbenchAuthToken = resolveBrowserWorkbenchAuthToken(options.authToken);
  const getFetch = (): typeof fetch | undefined =>
    options.fetchImpl ?? (typeof globalThis.fetch === 'function' ? globalThis.fetch.bind(globalThis) : undefined);

  let workbenchAvailable: boolean | null = options.assumeWorkbenchApi ? true : null;
  let probePromise: Promise<boolean> | null = null;
  let hostInfo: WorkbenchHostInfo | null = null;

  const loadServersLocal = (): ServerProfile[] => {
    try {
      const raw = localStorage.getItem(STORAGE_KEY);
      if (raw) {
        const parsed = JSON.parse(raw) as ServerProfile[];
        if (Array.isArray(parsed)) return parsed;
      }
    } catch {
      // ignore
    }
    return [];
  };

  const saveServersLocal = (list: ServerProfile[]) => {
    try {
      localStorage.setItem(STORAGE_KEY, JSON.stringify(list));
    } catch {
      // ignore
    }
  };

  const loadWebVoiceSettings = (): VoiceSettingsPublic => {
    try {
      const raw = localStorage.getItem(VOICE_STORAGE_KEY);
      if (raw) {
        const parsed = JSON.parse(raw) as Partial<VoiceSettingsPublic>;
        if (parsed && typeof parsed === 'object') {
          return {
            ...DEFAULT_WEB_VOICE_SETTINGS,
            ...parsed,
            enabled: Boolean(parsed.enabled),
            mode:
              parsed.mode === 'api' || parsed.mode === 'cli' || parsed.mode === 'local'
                ? parsed.mode
                : 'local',
          };
        }
      }
    } catch {
      // ignore
    }
    return { ...DEFAULT_WEB_VOICE_SETTINGS };
  };

  const saveWebVoiceSettings = (update: VoiceSettingsUpdate): VoiceSettingsPublic => {
    const cur = loadWebVoiceSettings();
    const next: VoiceSettingsPublic = {
      enabled: typeof update.enabled === 'boolean' ? update.enabled : cur.enabled,
      mode:
        update.mode === 'api' || update.mode === 'cli' || update.mode === 'local'
          ? update.mode
          : cur.mode,
      language:
        typeof update.language === 'string' && update.language.trim()
          ? update.language.trim()
          : cur.language,
      localModel:
        typeof update.localModel === 'string' && update.localModel.trim()
          ? update.localModel.trim()
          : cur.localModel,
      localEndpoint:
        typeof update.localEndpoint === 'string'
          ? update.localEndpoint.trim()
          : cur.localEndpoint,
      localCommand:
        typeof update.localCommand === 'string'
          ? update.localCommand.trim()
          : cur.localCommand,
      apiEndpoint:
        typeof update.apiEndpoint === 'string' && update.apiEndpoint.trim()
          ? update.apiEndpoint.trim()
          : cur.apiEndpoint,
      apiModel:
        typeof update.apiModel === 'string' && update.apiModel.trim()
          ? update.apiModel.trim()
          : cur.apiModel,
      hasApiKey:
        typeof update.apiKey === 'string'
          ? update.apiKey.trim().length > 0
          : cur.hasApiKey,
      apiKeyMask:
        typeof update.apiKey === 'string'
          ? update.apiKey.trim().length > 8
            ? `${update.apiKey.trim().slice(0, 3)}••••${update.apiKey.trim().slice(-4)}`
            : update.apiKey.trim()
              ? '••••'
              : ''
          : cur.apiKeyMask,
    };
    try {
      localStorage.setItem(VOICE_STORAGE_KEY, JSON.stringify(next));
    } catch {
      // ignore
    }
    return next;
  };

  const apiUrl = (subpath: string): string => `${apiBase}${WORKBENCH_API_PREFIX}${subpath}`;

  async function apiRequest<T>(
    subpath: string,
    init?: RequestInit,
  ): Promise<{ ok: boolean; status: number; data?: T }> {
    const fetchFn = getFetch();
    if (!fetchFn) {
      return { ok: false, status: 0 };
    }
    try {
      const method = (init?.method || 'GET').toUpperCase();
      const isWrite = method !== 'GET' && method !== 'HEAD';
      const resp = await fetchFn(apiUrl(subpath), {
        ...init,
        headers: {
          ...(workbenchAuthToken ? { Authorization: `Bearer ${workbenchAuthToken}` } : {}),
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

  async function detectWorkbenchHost(): Promise<boolean> {
    if (workbenchAvailable !== null) {
      return workbenchAvailable;
    }
    if (probePromise) {
      return probePromise;
    }
    if (!canAttemptWorkbenchFetch(options.apiBase) || !getFetch()) {
      workbenchAvailable = false;
      bridge.supportsWorkbenchApi = false;
      return false;
    }
    probePromise = (async () => {
      const res = await apiRequest<WorkbenchHostInfo>('/info', { method: 'GET' });
      const detected = Boolean(res.ok && res.data?.ok && res.data?.mode === 'workbench-go');
      workbenchAvailable = detected;
      bridge.supportsWorkbenchApi = detected;
      if (detected && res.data) {
        hostInfo = res.data;
      }
      return detected;
    })();
    return probePromise;
  }

  const bridge: WorkbenchDesktopBridge = {
    isElectron: false,
    supportsWorkbenchApi: Boolean(options.assumeWorkbenchApi),
    platform: (typeof navigator !== 'undefined' && navigator.platform) || 'web',

    detectWorkbenchHost,

    syncWindowTitle(title: string) {
      if (typeof document !== 'undefined' && typeof title === 'string' && title.trim()) {
        document.title = title.trim();
      }
    },

    async getAppInfo() {
      const hasHost = await detectWorkbenchHost();
      if (hasHost && hostInfo) {
        return {
          platform: hostInfo.platform || (typeof navigator !== 'undefined' && navigator.platform) || 'web',
          version: hostInfo.version || '0.1.0',
          electronVersion: 'web-pwa',
        };
      }
      return {
        platform: (typeof navigator !== 'undefined' && navigator.platform) || 'web',
        version: '0.1.0',
        electronVersion: 'browser',
      };
    },

    async listServers() {
      if (await detectWorkbenchHost()) {
        const res = await apiRequest<{ profiles?: ServerProfile[] }>('/servers', { method: 'GET' });
        if (res.ok && Array.isArray(res.data?.profiles)) {
          return res.data.profiles;
        }
        return [];
      }
      return loadServersLocal();
    },

    async getActiveServerId() {
      if (await detectWorkbenchHost()) {
        const res = await apiRequest<{ activeServerId?: string | null }>('/servers/active', {
          method: 'GET',
        });
        if (res.ok && res.data) {
          const id = (res.data.activeServerId || '').trim();
          return id && id !== 'all' ? id : null;
        }
      }
      try {
        const raw = (localStorage.getItem(ACTIVE_SERVER_STORAGE_KEY) || '').trim();
        return raw && raw !== 'all' ? raw : null;
      } catch {
        return null;
      }
    },

    async saveServer(profile: ServerProfile) {
      if (await detectWorkbenchHost()) {
        const res = await apiRequest<{ profiles?: ServerProfile[] }>('/servers', {
          method: 'POST',
          body: JSON.stringify(profile),
        });
        if (res.ok && Array.isArray(res.data?.profiles)) {
          return res.data.profiles;
        }
        return [];
      }
      const list = loadServersLocal();
      const idx = list.findIndex((s) => s.id === profile.id);
      if (idx >= 0) list[idx] = profile;
      else list.push(profile);
      saveServersLocal(list);
      return list;
    },

    async removeServer(serverId: string) {
      if (await detectWorkbenchHost()) {
        const res = await apiRequest<{ profiles?: ServerProfile[] }>(
          `/servers/${encodeURIComponent(serverId)}`,
          { method: 'DELETE' },
        );
        if (res.ok && Array.isArray(res.data?.profiles)) {
          return res.data.profiles;
        }
        return [];
      }
      const next = loadServersLocal().filter((s) => s.id !== serverId);
      saveServersLocal(next);
      return next;
    },

    async detectLocalDaemon(): Promise<LocalDaemonInfo> {
      if (await detectWorkbenchHost()) {
        const res = await apiRequest<LocalDaemonInfo>('/servers/local', { method: 'GET' });
        if (res.ok && res.data) {
          return res.data;
        }
      }
      return {
        found: false,
        url: 'http://127.0.0.1:17830',
        port: 17830,
        token: '',
      };
    },

    async bootstrapLocal(): Promise<LocalBootstrapState> {
      const local = await bridge.detectLocalDaemon();
      return {
        phase: local.found ? 'ready' : 'idle',
        daemonRunning: local.found,
        secretaryRunning: false,
        daemonUrl: local.url,
        daemonPort: local.port,
        token: local.token,
        updatedAt: Date.now(),
      };
    },

    async getBootstrapState(): Promise<LocalBootstrapState> {
      const local = await bridge.detectLocalDaemon();
      return {
        phase: local.found ? 'ready' : 'idle',
        daemonRunning: local.found,
        secretaryRunning: false,
        daemonUrl: local.url,
        daemonPort: local.port,
        token: local.token,
        updatedAt: Date.now(),
      };
    },

    onBootstrapStateChange() {
      return () => {};
    },

    async importSshConfig(): Promise<SshHostEntry[]> {
      if (await detectWorkbenchHost()) {
        const res = await apiRequest<{ hosts?: SshHostEntry[] }>('/ssh-hosts', { method: 'GET' });
        if (res.ok && Array.isArray(res.data?.hosts)) {
          return res.data.hosts;
        }
      }
      return [];
    },

    async connectServer(profile: ServerProfile): Promise<ServerConnectionResult> {
      if (await detectWorkbenchHost()) {
        const res = await apiRequest<ServerConnectionResult>('/servers/connect', {
          method: 'POST',
          body: JSON.stringify(profile),
        });
        if (res.data && typeof res.data.connected === 'boolean') {
          return res.data;
        }
      }
      if (profile.kind === 'ssh') {
        return {
          serverId: profile.id,
          connected: false,
          localUrl: '',
          wsBaseUrl: '',
          token: '',
          error: 'SSH tunneling requires curia ui or the desktop runtime',
        };
      }
      const cleanUrl = (profile.url || 'http://127.0.0.1:17830').replace(/\/+$/, '');
      return {
        serverId: profile.id,
        connected: true,
        localUrl: cleanUrl,
        wsBaseUrl: cleanUrl.replace(/^http/i, 'ws'),
        token: profile.token || '',
      };
    },

    async disconnectServer(serverId: string) {
      if (await detectWorkbenchHost()) {
        await apiRequest<{ ok?: boolean }>('/servers/disconnect', {
          method: 'POST',
          body: JSON.stringify({ serverId }),
        });
      }
      return { ok: true };
    },

    async readClipboardImage(): Promise<ClipboardImageResult | null> {
      if (
        typeof navigator === 'undefined' ||
        !navigator.clipboard ||
        typeof navigator.clipboard.read !== 'function'
      ) {
        return null;
      }
      try {
        const items = await navigator.clipboard.read();
        for (const item of items) {
          const imgType = item.types.find((t) => t.startsWith('image/'));
          if (!imgType) continue;
          const blob = await item.getType(imgType);
          const buf = await blob.arrayBuffer();
          if (buf.byteLength === 0) continue;
          const ext = extensionForImageMime(imgType);
          return {
            filename: `clipboard-${Date.now()}.${ext}`,
            mime_type: imgType,
            data_base64: arrayBufferToBase64(buf),
            width: 0,
            height: 0,
          };
        }
      } catch {
        // Permission denied or clipboard does not contain an image
      }
      return null;
    },

    async writeClipboardText(text: string) {
      if (!text) {
        return { ok: false };
      }
      if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
        try {
          await navigator.clipboard.writeText(text);
          return { ok: true };
        } catch {
          // Fall through to legacy execCommand('copy') fallback
        }
      }
      return { ok: copyViaLegacyExecCommand(text) };
    },

    async pickFiles(): Promise<PickedFileAttachment[]> {
      return [];
    },

    async showNotification(payload: NativeNotificationPayload) {
      if (typeof Notification === 'undefined') {
        return { ok: false };
      }
      const emit = () => {
        const n = new Notification(payload.title, { body: payload.body });
        n.onclick = () => {
          if (typeof window !== 'undefined' && typeof window.focus === 'function') {
            window.focus();
          }
          for (const l of listeners) {
            l({
              serverId: payload.serverId,
              sessionName: payload.sessionName,
              decisionId: payload.decisionId,
            });
          }
        };
      };
      if (Notification.permission === 'granted') {
        emit();
        return { ok: true };
      }
      if (
        Notification.permission === 'default' &&
        typeof Notification.requestPermission === 'function'
      ) {
        try {
          const perm = await Notification.requestPermission();
          if (perm === 'granted') {
            emit();
            return { ok: true };
          }
        } catch {
          return { ok: false };
        }
      }
      return { ok: false };
    },

    async openExternal(url: string) {
      if (!/^https?:\/\//i.test(url)) {
        return { ok: false };
      }
      if (await detectWorkbenchHost()) {
        const res = await apiRequest<{ ok?: boolean }>('/open-external', {
          method: 'POST',
          body: JSON.stringify({ url }),
        });
        if (res.ok && res.data?.ok) {
          return { ok: true };
        }
      }
      if (typeof window !== 'undefined' && typeof window.open === 'function') {
        window.open(url, '_blank', 'noopener,noreferrer');
        return { ok: true };
      }
      return { ok: false };
    },

    async openLocalPath(
      path: string,
      _opts?: OpenLocalPathOptions,
    ): Promise<OpenLocalPathResult> {
      const normalized = normalizeLocalPathInput(path);
      if (!normalized) {
        return { ok: false, error: 'Invalid local path' };
      }
      return {
        ok: false,
        unsupported: true,
        error: 'Opening local files directly is not supported in browser mode',
      };
    },

    onNavigate(listener) {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },

    async minimizeWindow() {
      return { ok: false };
    },

    async toggleMaximizeWindow() {
      return { maximized: false };
    },

    async closeWindow() {
      return { ok: false };
    },

    async isWindowMaximized() {
      return false;
    },

    onWindowMaximizedChange() {
      return () => {};
    },

    onWindowActivityChange(listener: (state: WindowActivityState) => void) {
      if (typeof window === 'undefined' || typeof document === 'undefined') {
        return () => {};
      }
      let focused = typeof document.hasFocus === 'function' ? document.hasFocus() : true;
      const notify = () => {
        listener({
          focused,
          minimized: false,
          visible: !document.hidden,
        });
      };
      const onFocus = () => {
        focused = true;
        notify();
      };
      const onBlur = () => {
        focused = false;
        notify();
      };
      const onVis = () => {
        notify();
      };
      window.addEventListener('focus', onFocus);
      window.addEventListener('blur', onBlur);
      document.addEventListener('visibilitychange', onVis);
      return () => {
        window.removeEventListener('focus', onFocus);
        window.removeEventListener('blur', onBlur);
        document.removeEventListener('visibilitychange', onVis);
      };
    },

    async getVoiceSettings(): Promise<VoiceSettingsPublic> {
      if (await detectWorkbenchHost()) {
        const res = await apiRequest<VoiceSettingsPublic>('/voice/settings', { method: 'GET' });
        if (res.ok && res.data) {
          return res.data;
        }
      }
      return loadWebVoiceSettings();
    },

    async saveVoiceSettings(update: VoiceSettingsUpdate): Promise<VoiceSettingsPublic> {
      if (await detectWorkbenchHost()) {
        const res = await apiRequest<VoiceSettingsPublic>('/voice/settings', {
          method: 'PUT',
          body: JSON.stringify(update),
        });
        if (res.ok && res.data) {
          return res.data;
        }
      }
      return saveWebVoiceSettings(update);
    },

    async detectLocalVoice(): Promise<LocalVoiceDetection> {
      if (await detectWorkbenchHost()) {
        const res = await apiRequest<LocalVoiceDetection>('/voice/detect', { method: 'GET' });
        if (res.ok && res.data) {
          return res.data;
        }
      }
      return {
        available: false,
        backends: [],
        hint: 'Local speech-to-text detection requires curia ui or the desktop app.',
      };
    },

    async transcribeVoice(req: VoiceTranscribeRequest): Promise<VoiceTranscribeResult> {
      if (await detectWorkbenchHost()) {
        const res = await apiRequest<VoiceTranscribeResult>('/voice/transcribe', {
          method: 'POST',
          body: JSON.stringify(req),
        });
        if (res.data && typeof res.data.ok === 'boolean') {
          return res.data;
        }
      }
      return {
        ok: false,
        error:
          'Audio transcription requires curia ui or the desktop app (or switch Voice Dictation to Local CLI /voice mode).',
      };
    },
  };

  return bridge;
}

let cachedFallback: WorkbenchDesktopBridge | null = null;

export function resetBrowserBridgeCache(): void {
  cachedFallback = null;
}

export function getDesktopBridge(): WorkbenchDesktopBridge {
  if (typeof window !== 'undefined') {
    if (window.desktopBridge) {
      return window.desktopBridge;
    }
    if (window.curiaDesktop) {
      return window.curiaDesktop;
    }
  }
  if (!cachedFallback) {
    cachedFallback = isTauriRuntime() ? createTauriBridge() : createBrowserBridge();
  }
  return cachedFallback;
}
