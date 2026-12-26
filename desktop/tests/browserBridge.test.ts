import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  createBrowserBridge,
  getDesktopBridge,
  resetBrowserBridgeCache,
} from '../src/api/bridge';
import { hasClipboardImageData } from '../src/utils/attachments';
import type { DesktopBridge, ServerProfile } from '../src/types/protocol';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('BrowserBridge & host compatibility', () => {
  const originalDesktopBridge = window.desktopBridge;
  const originalCuriaDesktop = window.curiaDesktop;
  const originalTitle = document.title;

  beforeEach(() => {
    localStorage.clear();
    delete window.desktopBridge;
    delete window.curiaDesktop;
    resetBrowserBridgeCache();
  });

  afterEach(() => {
    window.desktopBridge = originalDesktopBridge;
    window.curiaDesktop = originalCuriaDesktop;
    document.title = originalTitle;
    resetBrowserBridgeCache();
    vi.restoreAllMocks();
  });

  it('preserves 100% backward compatibility with window.desktopBridge and window.curiaDesktop', () => {
    const electronStub = { isElectron: true, platform: 'linux' } as DesktopBridge;
    window.desktopBridge = electronStub;
    expect(getDesktopBridge()).toBe(electronStub);

    delete window.desktopBridge;
    const tauriStub = { isElectron: true, platform: 'darwin' } as DesktopBridge;
    window.curiaDesktop = tauriStub;
    expect(getDesktopBridge()).toBe(tauriStub);
  });

  it('routes server profiles, SSH tunnels, SSH hosts, voice, and openExternal via /api/v1/workbench/*', async () => {
    const calls: Array<{ url: string; method: string; contentType: string | null }> = [];
    const sshProfile: ServerProfile = {
      id: 'srv-ssh',
      name: 'GPU Node',
      kind: 'ssh',
      token: 'plaintext-secret-token',
      ssh: { hostName: '10.0.0.9', user: 'dev', port: 22 },
    };

    const mockFetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = (init?.method || 'GET').toUpperCase();
      const hdrs = new Headers(init?.headers);
      calls.push({ url, method, contentType: hdrs.get('content-type') });

      if (url.endsWith('/api/v1/workbench/info')) {
        return jsonResponse({
          ok: true,
          mode: 'workbench-go',
          platform: 'linux',
          version: '0.1.0-phase3a',
          daemonUrl: 'http://127.0.0.1:17830',
        });
      }
      if (url.endsWith('/api/v1/workbench/servers') && method === 'GET') {
        return jsonResponse({ profiles: [sshProfile], activeServerId: 'srv-ssh' });
      }
      if (url.endsWith('/api/v1/workbench/servers/active')) {
        return jsonResponse({ activeServerId: 'srv-ssh' });
      }
      if (url.endsWith('/api/v1/workbench/servers') && method === 'POST') {
        return jsonResponse({ profiles: [sshProfile] });
      }
      if (url.endsWith('/api/v1/workbench/servers/srv-ssh') && method === 'DELETE') {
        return jsonResponse({ profiles: [] });
      }
      if (url.endsWith('/api/v1/workbench/servers/local')) {
        return jsonResponse({
          found: true,
          url: 'http://127.0.0.1:17830',
          port: 17830,
          token: 'local-tok',
        });
      }
      if (url.endsWith('/api/v1/workbench/ssh-hosts')) {
        return jsonResponse({
          hosts: [
            {
              alias: 'gpu-01',
              hostName: '10.0.0.9',
              user: 'dev',
              port: 22,
              identityFiles: [],
              proxyJump: [],
            },
          ],
        });
      }
      if (url.endsWith('/api/v1/workbench/servers/connect')) {
        return jsonResponse({
          serverId: 'srv-ssh',
          connected: true,
          localUrl: 'http://127.0.0.1:45678',
          wsBaseUrl: 'ws://127.0.0.1:45678',
          token: 'remote-tok',
          remotePort: 17830,
        });
      }
      if (url.endsWith('/api/v1/workbench/servers/disconnect')) {
        return jsonResponse({ ok: true });
      }
      if (url.endsWith('/api/v1/workbench/voice/settings') && method === 'GET') {
        return jsonResponse({
          enabled: true,
          mode: 'local',
          language: 'zh',
          localModel: 'small',
          localEndpoint: 'http://127.0.0.1:8000/v1/audio/transcriptions',
          localCommand: '',
          apiEndpoint: 'https://api.openai.com/v1/audio/transcriptions',
          apiModel: 'whisper-1',
          hasApiKey: false,
          apiKeyMask: '',
        });
      }
      if (url.endsWith('/api/v1/workbench/voice/transcribe')) {
        return jsonResponse({ ok: true, text: '你好 Curia', engine: 'local_endpoint' });
      }
      if (url.endsWith('/api/v1/workbench/open-external')) {
        return jsonResponse({ ok: true });
      }
      return jsonResponse({ error: 'not found' }, 404);
    });

    const bridge = createBrowserBridge({
      apiBase: 'http://127.0.0.1:17831',
      fetchImpl: mockFetch as unknown as typeof fetch,
    });

    expect(await bridge.detectWorkbenchHost?.()).toBe(true);
    expect(bridge.supportsWorkbenchApi).toBe(true);

    const info = await bridge.getAppInfo();
    expect(info.electronVersion).toBe('web-pwa');
    expect(info.platform).toBe('linux');

    const servers = await bridge.listServers();
    expect(servers).toHaveLength(1);
    expect(servers[0].id).toBe('srv-ssh');
    expect(await bridge.getActiveServerId?.()).toBe('srv-ssh');

    const local = await bridge.detectLocalDaemon();
    expect(local.found).toBe(true);
    expect(local.token).toBe('local-tok');

    const hosts = await bridge.importSshConfig();
    expect(hosts).toHaveLength(1);
    expect(hosts[0].alias).toBe('gpu-01');

    const conn = await bridge.connectServer(sshProfile);
    expect(conn.connected).toBe(true);
    expect(conn.localUrl).toBe('http://127.0.0.1:45678');

    expect((await bridge.disconnectServer('srv-ssh')).ok).toBe(true);
    expect((await bridge.saveServer(sshProfile)).length).toBe(1);
    expect((await bridge.removeServer('srv-ssh')).length).toBe(0);

    // Go workbench backend is available: server profiles with plaintext tokens MUST NOT be mirrored to localStorage
    expect(localStorage.getItem('curia.desktop.servers.v1')).toBeNull();
    // Write requests including DELETE must send application/json Content-Type for CSRF protection
    const delCall = calls.find((c) => c.method === 'DELETE' && c.url.endsWith('/api/v1/workbench/servers/srv-ssh'));
    expect(delCall?.contentType).toBe('application/json');

    const voice = await bridge.getVoiceSettings?.();
    expect(voice?.enabled).toBe(true);
    const tx = await bridge.transcribeVoice?.({
      audioBase64: btoa('audio'),
      mimeType: 'audio/wav',
    });
    expect(tx?.ok).toBe(true);
    expect(tx?.text).toBe('你好 Curia');

    expect((await bridge.openExternal('https://curia.work')).ok).toBe(true);
    expect((await bridge.openExternal('javascript:alert(1)')).ok).toBe(false);
    expect(calls.some((c) => c.url.endsWith('/api/v1/workbench/open-external'))).toBe(true);
  });

  it('supports browser Notification API navigation, clipboard image reading, and PWA title sync', async () => {
    const bridge = createBrowserBridge({
      fetchImpl: vi.fn().mockRejectedValue(new Error('offline')) as unknown as typeof fetch,
    });

    // 1. PWA window title sync
    bridge.syncWindowTitle?.('secretary · prod — Curia Workbench');
    expect(document.title).toBe('secretary · prod — Curia Workbench');

    // 2. Notification API with onclick -> onNavigate
    const createdNotifications: Array<{ onclick: (() => void) | null }> = [];
    class MockNotification {
      static permission: NotificationPermission = 'granted';
      static requestPermission = vi.fn().mockResolvedValue('granted');
      onclick: (() => void) | null = null;
      constructor(public title: string, public opts?: NotificationOptions) {
        createdNotifications.push(this);
      }
    }
    vi.stubGlobal('Notification', MockNotification);

    const navSpy = vi.fn();
    const unsub = bridge.onNavigate(navSpy);
    const notifRes = await bridge.showNotification({
      title: 'Worker done',
      body: 'Ready for review',
      serverId: 'local',
      sessionName: 'w-1',
    });
    expect(notifRes.ok).toBe(true);
    expect(createdNotifications).toHaveLength(1);
    createdNotifications[0].onclick?.();
    expect(navSpy).toHaveBeenCalledWith({
      serverId: 'local',
      sessionName: 'w-1',
      decisionId: undefined,
    });
    unsub();

    // 3. Clipboard image reading via navigator.clipboard.read()
    const pngBytes = new Uint8Array([137, 80, 78, 71]);
    const mockClipboard = {
      read: vi.fn().mockResolvedValue([
        {
          types: ['image/png'],
          getType: vi.fn().mockResolvedValue({
            arrayBuffer: async () => pngBytes.buffer,
          }),
        },
      ]),
      writeText: vi.fn().mockResolvedValue(undefined),
    };
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: mockClipboard,
    });

    const img = await bridge.readClipboardImage();
    expect(img).not.toBeNull();
    expect(img?.mime_type).toBe('image/png');
    expect(img?.data_base64).toBe(btoa(String.fromCharCode(...pngBytes)));
    expect(img?.filename).toMatch(/^clipboard-\d+\.png$/);
  });

  it('gracefully falls back to localStorage when workbench backend is unreachable', async () => {
    const bridge = createBrowserBridge({
      fetchImpl: vi.fn().mockResolvedValue(new Response('not found', { status: 404 })) as unknown as typeof fetch,
    });

    expect(await bridge.detectWorkbenchHost?.()).toBe(false);
    expect(bridge.supportsWorkbenchApi).toBe(false);

    const saved = await bridge.saveServer({
      id: 'local-1',
      name: 'Local',
      kind: 'local',
      url: 'http://127.0.0.1:17830',
    });
    expect(saved).toHaveLength(1);
    expect((await bridge.listServers())[0].id).toBe('local-1');
  });

  it('detects clipboard image hints without triggering navigator.clipboard.read() on plain text', () => {
    const plainTextTransfer = {
      types: ['text/plain', 'text/html'],
      items: [{ kind: 'string', type: 'text/plain' }],
    } as unknown as DataTransfer;
    expect(hasClipboardImageData(plainTextTransfer)).toBe(false);

    const imageTypeTransfer = {
      types: ['image/png'],
      items: [],
    } as unknown as DataTransfer;
    expect(hasClipboardImageData(imageTypeTransfer)).toBe(true);

    const imageItemTransfer = {
      types: ['Files'],
      items: [{ kind: 'file', type: 'image/webp' }],
    } as unknown as DataTransfer;
    expect(hasClipboardImageData(imageItemTransfer)).toBe(true);

    expect(hasClipboardImageData(null)).toBe(false);
  });
});
