import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { resetBrowserBridgeCache } from '../src/api/bridge';
import { BootstrapStatusOverlay } from '../src/components/BootstrapStatusOverlay';
import { SettingsModal } from '../src/components/SettingsModal';
import { useI18nStore } from '../src/i18n';
import {
  isDemoModeAvailable,
  setDemoModeAvailableForTest,
  useWorkbenchStore,
} from '../src/store/workbenchStore';
import type { DesktopBridge, ServerProfile } from '../src/types/protocol';

describe('Production build Demo mode safety guards', () => {
  beforeEach(() => {
    localStorage.clear();
    resetBrowserBridgeCache();
    delete window.desktopBridge;
    useI18nStore.getState().setLocale('zh-CN');
    setDemoModeAvailableForTest(false);
  });

  afterEach(() => {
    setDemoModeAvailableForTest(null);
    delete window.desktopBridge;
    resetBrowserBridgeCache();
    useWorkbenchStore.setState({
      settingsModalOpen: false,
      addServerModalOpen: false,
      localBootstrap: null,
    });
    cleanup();
    vi.restoreAllMocks();
  });

  it('enterDemoMode() returns early without throwing or disconnecting active live server in production', async () => {
    expect(isDemoModeAvailable()).toBe(false);

    const disconnectServer = vi.fn().mockResolvedValue({ ok: true });
    window.desktopBridge = {
      isElectron: false,
      getAppInfo: vi.fn().mockResolvedValue({ platform: 'web', version: '0.1.0', electronVersion: 'browser' }),
      listServers: vi.fn().mockResolvedValue([]),
      saveServer: vi.fn().mockResolvedValue([]),
      removeServer: vi.fn().mockResolvedValue([]),
      detectLocalDaemon: vi.fn().mockResolvedValue({ found: false, url: '', port: 17830, token: '' }),
      importSshConfig: vi.fn().mockResolvedValue([]),
      connectServer: vi.fn(),
      disconnectServer,
      readClipboardImage: vi.fn().mockResolvedValue(null),
      writeClipboardText: vi.fn().mockResolvedValue({ ok: true }),
      pickFiles: vi.fn().mockResolvedValue([]),
      showNotification: vi.fn().mockResolvedValue({ ok: true }),
      openExternal: vi.fn().mockResolvedValue({ ok: true }),
      onNavigate: vi.fn(() => () => {}),
      minimizeWindow: vi.fn().mockResolvedValue({ ok: false }),
      toggleMaximizeWindow: vi.fn().mockResolvedValue({ maximized: false }),
      closeWindow: vi.fn().mockResolvedValue({ ok: false }),
      isWindowMaximized: vi.fn().mockResolvedValue(false),
      onWindowMaximizedChange: vi.fn(() => () => {}),
    } as DesktopBridge;

    const liveProfile: ServerProfile = {
      id: 'live-prod',
      name: 'Production Box',
      kind: 'direct_url',
      url: 'http://127.0.0.1:17830',
      token: 'tok-live',
    };

    useWorkbenchStore.setState({
      mode: 'live',
      activeServerId: 'live-prod',
      selectedServerId: 'live-prod',
      serverOrder: ['live-prod'],
      savedProfiles: [liveProfile],
      servers: {
        'live-prod': {
          profile: liveProfile,
          connectionStatus: 'connected',
          localUrl: 'http://127.0.0.1:17830',
          wsBaseUrl: 'ws://127.0.0.1:17830',
          token: 'tok-live',
        },
      },
    });

    await expect(useWorkbenchStore.getState().enterDemoMode()).resolves.toBeUndefined();

    expect(disconnectServer).not.toHaveBeenCalled();
    expect(useWorkbenchStore.getState().mode).toBe('live');
    expect(useWorkbenchStore.getState().activeServerId).toBe('live-prod');
    expect(useWorkbenchStore.getState().servers['live-prod']?.connectionStatus).toBe('connected');
  });

  it('bootstrap() in production cold start without local daemon opens connection modal instead of throwing or entering demo', async () => {
    window.desktopBridge = {
      isElectron: false,
      getAppInfo: vi.fn().mockResolvedValue({ platform: 'web', version: '0.1.0', electronVersion: 'browser' }),
      listServers: vi.fn().mockResolvedValue([]),
      saveServer: vi.fn().mockResolvedValue([]),
      removeServer: vi.fn().mockResolvedValue([]),
      detectLocalDaemon: vi.fn().mockResolvedValue({ found: false, url: 'http://127.0.0.1:17830', port: 17830, token: '' }),
      importSshConfig: vi.fn().mockResolvedValue([]),
      connectServer: vi.fn(),
      disconnectServer: vi.fn().mockResolvedValue({ ok: true }),
      readClipboardImage: vi.fn().mockResolvedValue(null),
      writeClipboardText: vi.fn().mockResolvedValue({ ok: true }),
      pickFiles: vi.fn().mockResolvedValue([]),
      showNotification: vi.fn().mockResolvedValue({ ok: true }),
      openExternal: vi.fn().mockResolvedValue({ ok: true }),
      onNavigate: vi.fn(() => () => {}),
      minimizeWindow: vi.fn().mockResolvedValue({ ok: false }),
      toggleMaximizeWindow: vi.fn().mockResolvedValue({ maximized: false }),
      closeWindow: vi.fn().mockResolvedValue({ ok: false }),
      isWindowMaximized: vi.fn().mockResolvedValue(false),
      onWindowMaximizedChange: vi.fn(() => () => {}),
    } as DesktopBridge;

    useWorkbenchStore.setState({
      mode: 'live',
      servers: {},
      serverOrder: [],
      savedProfiles: [],
      activeServerId: '',
      selectedServerId: '',
      addServerModalOpen: false,
    });

    await expect(useWorkbenchStore.getState().bootstrap()).resolves.toBeUndefined();

    const state = useWorkbenchStore.getState();
    expect(state.mode).toBe('live');
    expect(state.addServerModalOpen).toBe(true);
    expect(state.servers['demo-syd']).toBeUndefined();
  });

  it('hides Demo switch in SettingsModal and Demo button in BootstrapStatusOverlay when demo mode is disabled', () => {
    useWorkbenchStore.setState({
      mode: 'live',
      settingsModalOpen: true,
      settingsTab: 'servers',
      localBootstrap: {
        phase: 'error',
        daemonRunning: false,
        secretaryRunning: false,
        daemonUrl: 'http://127.0.0.1:17830',
        daemonPort: 17830,
        token: '',
        error: 'daemon not found',
        updatedAt: Date.now(),
      },
    });

    render(
      <>
        <SettingsModal />
        <BootstrapStatusOverlay />
      </>,
    );

    expect(screen.queryByRole('switch', { name: /演示|demo/i })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /演示|demo/i })).not.toBeInTheDocument();
  });
});
