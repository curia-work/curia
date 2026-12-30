import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { HttpDaemonClient } from '../src/api/client';
import {
  LOCAL_DAEMON_RECOVERY_DISCONNECT_THRESHOLD,
  sessionCacheKey,
  useWorkbenchStore,
} from '../src/store/workbenchStore';
import type {
  DaemonState,
  DesktopBridge,
  LocalBootstrapState,
  ServerProfile,
  SessionTurnsResponse,
  WsEventMessage,
} from '../src/types/protocol';

class FakeWebSocket {
  static CONNECTING = 0;
  static OPEN = 1;
  static CLOSING = 2;
  static CLOSED = 3;
  static instances: FakeWebSocket[] = [];

  readonly url: string;
  readyState = FakeWebSocket.CONNECTING;
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;

  constructor(url: string) {
    this.url = url;
    FakeWebSocket.instances.push(this);
  }

  emitOpen(): void {
    this.readyState = FakeWebSocket.OPEN;
    this.onopen?.(new Event('open'));
  }

  emitMessage(data: WsEventMessage | Record<string, unknown>): void {
    this.onmessage?.(new MessageEvent('message', { data: JSON.stringify(data) }));
  }

  emitClose(): void {
    if (this.readyState === FakeWebSocket.CLOSED) return;
    this.readyState = FakeWebSocket.CLOSED;
    this.onclose?.(new Event('close') as CloseEvent);
  }

  close(): void {
    this.emitClose();
  }

  send(_data: string | Uint8Array): void {
    // no-op
  }
}

function makeDaemonState(overrides: Partial<DaemonState> = {}): DaemonState {
  return {
    server: {
      server_id: 'local',
      hostname: 'devbox',
      platform: 'linux',
      version: '1.0',
      home: '/home/dev/.curia',
    },
    sessions: [
      {
        name: 'secretary',
        role: 'secretary',
        engine: 'agy',
        session_id: 'sec-session-1',
        status: 'idle',
        dir: '/home/dev/.curia',
        has_pty: true,
        summary: 'Initial summary',
      },
    ],
    decisions: [],
    todos: [],
    reminders: [],
    updated_at: '2026-12-30T10:00:00Z',
    ...overrides,
  };
}

function makeTurnsResponse(overrides: Partial<SessionTurnsResponse> = {}): SessionTurnsResponse {
  return {
    session: 'secretary',
    engine: 'agy',
    path: '/tmp/transcript-v1.jsonl',
    offset: 100,
    next_after: '100',
    turns: [
      {
        turn_id: 't-1',
        role: 'assistant',
        timestamp: '2026-12-30T10:00:00Z',
        blocks: [{ block_index: 0, type: 'markdown', raw_markdown: 'Initial message' }],
      },
    ],
    tui_state: { status: 'idle' },
    ...overrides,
  };
}

function createFakeBridge(overrides: Partial<DesktopBridge> = {}): DesktopBridge {
  let saved: ServerProfile[] = [];
  return {
    isElectron: true,
    isTauri: true,
    platform: 'linux',
    getAppInfo: vi.fn(async () => ({
      platform: 'linux',
      version: '0.1.0',
      electronVersion: 'tauri-2',
    })),
    listServers: vi.fn(async () => saved),
    saveServer: vi.fn(async (profile: ServerProfile) => {
      saved = [...saved.filter((p) => p.id !== profile.id), profile];
      return saved;
    }),
    removeServer: vi.fn(async (id: string) => {
      saved = saved.filter((p) => p.id !== id);
      return saved;
    }),
    detectLocalDaemon: vi.fn(async () => ({
      found: true,
      url: 'http://127.0.0.1:17830',
      port: 17830,
      token: 'tok-initial',
      pid: 1001,
    })),
    bootstrapLocal: vi.fn(async (): Promise<LocalBootstrapState> => ({
      phase: 'ready',
      daemonRunning: true,
      secretaryRunning: true,
      daemonUrl: 'http://127.0.0.1:17830',
      daemonPort: 17830,
      token: 'tok-recovered',
      startedDaemon: true,
      updatedAt: Date.now(),
    })),
    getBootstrapState: vi.fn(async (): Promise<LocalBootstrapState> => ({
      phase: 'ready',
      daemonRunning: true,
      secretaryRunning: true,
      daemonUrl: 'http://127.0.0.1:17830',
      daemonPort: 17830,
      token: 'tok-initial',
      updatedAt: Date.now(),
    })),
    onBootstrapStateChange: vi.fn(() => () => {}),
    importSshConfig: vi.fn(async () => []),
    connectServer: vi.fn(async (profile) => ({
      serverId: profile.id,
      connected: true,
      localUrl: profile.url || 'http://127.0.0.1:17830',
      wsBaseUrl: (profile.url || 'http://127.0.0.1:17830').replace(/^http/i, 'ws'),
      token: profile.token || 'tok-initial',
      remotePort: 17830,
    })),
    disconnectServer: vi.fn(async () => ({ ok: true })),
    readClipboardImage: vi.fn(async () => null),
    writeClipboardText: vi.fn(async () => ({ ok: true })),
    pickFiles: vi.fn(async () => []),
    showNotification: vi.fn(async () => ({ ok: true })),
    openExternal: vi.fn(async () => ({ ok: true })),
    onNavigate: vi.fn(() => () => {}),
    minimizeWindow: vi.fn(async () => ({ ok: true })),
    toggleMaximizeWindow: vi.fn(async () => ({ maximized: false })),
    closeWindow: vi.fn(async () => ({ ok: true })),
    isWindowMaximized: vi.fn(async () => false),
    onWindowMaximizedChange: vi.fn(() => () => {}),
    ...overrides,
  };
}

async function flushMicrotasks(rounds = 32): Promise<void> {
  for (let i = 0; i < rounds; i += 1) {
    await Promise.resolve();
  }
}

describe('WS reconnect full sync, daemon_instance_id cursor reset, and local auto-recovery', () => {
  const originalWebSocket = globalThis.WebSocket;
  const originalFetch = globalThis.fetch;

  beforeEach(() => {
    vi.useFakeTimers();
    FakeWebSocket.instances = [];
    globalThis.WebSocket = FakeWebSocket as unknown as typeof WebSocket;
    localStorage.clear();
  });

  afterEach(async () => {
    await useWorkbenchStore.getState().disconnectActiveServer();
    delete window.desktopBridge;
    globalThis.WebSocket = originalWebSocket;
    globalThis.fetch = originalFetch;
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('clears stale sinceId when hello carries reset=true or a changed daemon_instance_id', () => {
    const client = new HttpDaemonClient({
      serverId: 'local',
      baseUrl: 'http://127.0.0.1:17830',
      token: 'tok-1',
    });
    const events: WsEventMessage[] = [];
    const statuses: boolean[] = [];
    const unsub = client.subscribeEvents(
      (ev) => events.push(ev),
      (connected) => statuses.push(connected),
    );

    // 1. Initial connection receives hello(inst-1) + event id=42.
    expect(FakeWebSocket.instances).toHaveLength(1);
    const ws1 = FakeWebSocket.instances[0];
    expect(new URL(ws1.url).searchParams.get('since_id')).toBeNull();
    ws1.emitOpen();
    ws1.emitMessage({
      id: 10,
      type: 'hello',
      payload: { daemon_instance_id: 'inst-1', version: 'v1' },
    });
    ws1.emitMessage({
      id: 42,
      type: 'state.updated',
      payload: {},
    });

    // 2. Disconnect & reconnect sends since_id=42.
    ws1.emitClose();
    vi.advanceTimersByTime(1100);
    expect(FakeWebSocket.instances).toHaveLength(2);
    const ws2 = FakeWebSocket.instances[1];
    expect(new URL(ws2.url).searchParams.get('since_id')).toBe('42');

    // Server indicates reset=true + new daemon_instance_id=inst-2 -> clears old sinceId!
    ws2.emitOpen();
    ws2.emitMessage({
      id: 0,
      type: 'hello',
      payload: { daemon_instance_id: 'inst-2', reset: true },
    });

    // If connection drops before any new event, reconnect must NOT carry stale since_id=42.
    ws2.emitClose();
    vi.advanceTimersByTime(1100);
    expect(FakeWebSocket.instances).toHaveLength(3);
    const ws3 = FakeWebSocket.instances[2];
    expect(new URL(ws3.url).searchParams.get('since_id')).toBeNull();

    // Receive event id=50 on inst-2, then daemon restarts again and already reached seq 600 (no reset flag, only instance_id change).
    ws3.emitOpen();
    ws3.emitMessage({ id: 50, type: 'umb_event', payload: {} });
    ws3.emitClose();
    vi.advanceTimersByTime(1100);
    const ws4 = FakeWebSocket.instances[3];
    expect(new URL(ws4.url).searchParams.get('since_id')).toBe('50');

    ws4.emitOpen();
    ws4.emitMessage({
      id: 600,
      type: 'hello',
      payload: { daemon_instance_id: 'inst-3' },
    });
    ws4.emitClose();
    vi.advanceTimersByTime(1100);
    const ws5 = FakeWebSocket.instances[4];
    expect(new URL(ws5.url).searchParams.get('since_id')).toBeNull();

    // New event after reset/change sets fresh since_id=601.
    ws5.emitOpen();
    ws5.emitMessage({ id: 601, type: 'umb_event', payload: {} });
    ws5.emitClose();
    vi.advanceTimersByTime(1100);
    const ws6 = FakeWebSocket.instances[5];
    expect(new URL(ws6.url).searchParams.get('since_id')).toBe('601');

    expect(events.some((e) => e.type === 'hello' && e.payload?.reset === true)).toBe(true);
    expect(statuses[0]).toBe(true);
    unsub();
  });

  it('refreshes /api/state and syncActiveSessionTurns() on WS reconnect and on hello reset / instance change', async () => {
    let currentState = makeDaemonState();
    let currentTurns = makeTurnsResponse();
    let stateFetchCount = 0;
    let turnsFetchCount = 0;

    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes('/api/state')) {
        stateFetchCount += 1;
        return new Response(JSON.stringify(currentState), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      if (url.includes('/turns')) {
        turnsFetchCount += 1;
        return new Response(JSON.stringify(currentTurns), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      if (url.includes('/inspector')) {
        return new Response(
          JSON.stringify({
            session: 'secretary',
            worker_meta: { name: 'secretary', role: 'secretary', engine: 'agy', status: 'idle' },
            steps: [],
            children: [],
            git_diff: { repo_dir: '', files: [] },
            reports: [],
            leftovers: [],
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } },
        );
      }
      return new Response(JSON.stringify({ ok: true, locales: [], draft: null }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }) as unknown as typeof fetch;

    window.desktopBridge = createFakeBridge();
    const localProfile: ServerProfile = {
      id: 'local',
      name: 'Local Daemon',
      kind: 'local',
      url: 'http://127.0.0.1:17830',
      token: 'tok-initial',
    };

    await useWorkbenchStore.getState().switchServer(localProfile);
    await flushMicrotasks();

    expect(FakeWebSocket.instances).toHaveLength(1);
    const ws1 = FakeWebSocket.instances[0];
    ws1.emitOpen();
    ws1.emitMessage({
      id: 1,
      type: 'hello',
      payload: { daemon_instance_id: 'inst-A' },
    });
    await flushMicrotasks();

    const initialStateFetches = stateFetchCount;
    const initialTurnsFetches = turnsFetchCount;

    // Simulate disconnect during which secretary rotated to a fresh session with new turns.
    ws1.emitClose();
    expect(useWorkbenchStore.getState().servers.local?.connectionStatus).toBe('disconnected');

    currentState = makeDaemonState({
      sessions: [
        {
          name: 'secretary',
          role: 'secretary',
          engine: 'agy',
          session_id: 'sec-session-2',
          status: 'running',
          dir: '/home/dev/.curia',
          has_pty: true,
          summary: 'Rotated secretary session',
        },
      ],
      updated_at: '2026-12-30T10:05:00Z',
    });
    currentTurns = makeTurnsResponse({
      path: '/tmp/transcript-v2.jsonl',
      offset: 40,
      next_after: '40',
      turns: [
        {
          turn_id: 't-new-1',
          role: 'assistant',
          timestamp: '2026-12-30T10:05:00Z',
          blocks: [{ block_index: 0, type: 'markdown', raw_markdown: 'Fresh session greeting' }],
        },
      ],
    });

    // Reconnect fires onStatusChange(true) -> triggers /api/state + syncActiveSessionTurns().
    vi.advanceTimersByTime(1100);
    expect(FakeWebSocket.instances).toHaveLength(2);
    const ws2 = FakeWebSocket.instances[1];
    ws2.emitOpen();
    await flushMicrotasks();

    expect(useWorkbenchStore.getState().servers.local?.connectionStatus).toBe('connected');
    expect(stateFetchCount).toBeGreaterThan(initialStateFetches);
    expect(turnsFetchCount).toBeGreaterThan(initialTurnsFetches);

    const syncedSession = useWorkbenchStore
      .getState()
      .servers.local?.state?.sessions.find((s) => s.name === 'secretary');
    expect(syncedSession?.session_id).toBe('sec-session-2');
    const cachedTurns =
      useWorkbenchStore.getState().turnsCache[sessionCacheKey('local', 'secretary')];
    expect(cachedTurns?.path).toBe('/tmp/transcript-v2.jsonl');
    expect(cachedTurns?.turns.map((t) => t.turn_id)).toEqual(['t-new-1']);

    // Now test hello with changed daemon_instance_id triggering full resync even without a new disconnect.
    const fetchesBeforeInstanceChange = stateFetchCount;
    const turnsBeforeInstanceChange = turnsFetchCount;
    currentState = makeDaemonState({
      sessions: [
        {
          name: 'secretary',
          role: 'secretary',
          engine: 'agy',
          session_id: 'sec-session-3',
          status: 'idle',
          dir: '/home/dev/.curia',
          has_pty: true,
        },
      ],
      updated_at: '2026-12-30T10:06:00Z',
    });
    ws2.emitMessage({
      id: 0,
      type: 'hello',
      payload: { daemon_instance_id: 'inst-B', reset: true },
    });
    await flushMicrotasks();

    expect(stateFetchCount).toBeGreaterThan(fetchesBeforeInstanceChange);
    expect(turnsFetchCount).toBeGreaterThan(turnsBeforeInstanceChange);
    const syncedAfterHello = useWorkbenchStore
      .getState()
      .servers.local?.state?.sessions.find((s) => s.name === 'secretary');
    expect(syncedAfterHello?.session_id).toBe('sec-session-3');
  });

  it('auto-invokes Tauri ensure_daemon_ready (bootstrapLocal) after consecutive local WS disconnects and recovers', async () => {
    const state = makeDaemonState();
    const turns = makeTurnsResponse();
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes('/api/state')) {
        return new Response(JSON.stringify(state), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      if (url.includes('/turns')) {
        return new Response(JSON.stringify(turns), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      if (url.includes('/inspector')) {
        return new Response(
          JSON.stringify({
            session: 'secretary',
            worker_meta: { name: 'secretary', role: 'secretary', engine: 'agy', status: 'idle' },
            steps: [],
            children: [],
            git_diff: { repo_dir: '', files: [] },
            reports: [],
            leftovers: [],
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } },
        );
      }
      return new Response(JSON.stringify({ ok: true, locales: [], draft: null }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }) as unknown as typeof fetch;

    let resolveRecovery!: (val: LocalBootstrapState) => void;
    const bootstrapLocalMock = vi.fn(
      () =>
        new Promise<LocalBootstrapState>((resolve) => {
          resolveRecovery = resolve;
        }),
    );
    window.desktopBridge = createFakeBridge({
      bootstrapLocal: bootstrapLocalMock,
    });

    const localProfile: ServerProfile = {
      id: 'local',
      name: 'Local Daemon',
      kind: 'local',
      url: 'http://127.0.0.1:17830',
      token: 'tok-initial',
    };

    await useWorkbenchStore.getState().switchServer(localProfile);
    await flushMicrotasks();

    // Initial open then consecutive disconnects (threshold = 3).
    const ws1 = FakeWebSocket.instances[0];
    ws1.emitOpen();
    ws1.emitClose(); // disconnect #1
    expect(bootstrapLocalMock).not.toHaveBeenCalled();

    vi.advanceTimersByTime(1100);
    const ws2 = FakeWebSocket.instances[1];
    ws2.emitClose(); // disconnect #2
    expect(bootstrapLocalMock).not.toHaveBeenCalled();

    vi.advanceTimersByTime(2000);
    const ws3 = FakeWebSocket.instances[2];
    ws3.emitClose(); // disconnect #3 -> hits threshold!
    expect(LOCAL_DAEMON_RECOVERY_DISCONNECT_THRESHOLD).toBe(3);
    expect(bootstrapLocalMock).toHaveBeenCalledTimes(1);

    // Resolve Tauri ensure_daemon_ready with recovered local daemon info (new token).
    resolveRecovery({
      phase: 'ready',
      daemonRunning: true,
      secretaryRunning: true,
      daemonUrl: 'http://127.0.0.1:17830',
      daemonPort: 17830,
      token: 'tok-recovered',
      startedDaemon: true,
      updatedAt: Date.now(),
    });
    await flushMicrotasks();

    // Client immediately reconnects with recovered token (without waiting for 15s backoff).
    expect(FakeWebSocket.instances.length).toBeGreaterThanOrEqual(4);
    const recoveredWs = FakeWebSocket.instances[FakeWebSocket.instances.length - 1];
    expect(new URL(recoveredWs.url).searchParams.get('token')).toBe('tok-recovered');

    recoveredWs.emitOpen();
    await flushMicrotasks();
    expect(useWorkbenchStore.getState().servers.local?.connectionStatus).toBe('connected');
    expect(useWorkbenchStore.getState().servers.local?.token).toBe('tok-recovered');
  });

  it('does NOT call local bootstrapLocal on consecutive disconnects for remote SSH servers', async () => {
    const state = makeDaemonState({
      server: {
        server_id: 'ssh-prod',
        hostname: 'prod-box',
        platform: 'linux',
        version: '1.0',
        home: '/home/dev/.curia',
      },
    });
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes('/api/state')) {
        return new Response(JSON.stringify(state), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      if (url.includes('/turns')) {
        return new Response(JSON.stringify(makeTurnsResponse()), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      return new Response(JSON.stringify({ ok: true, locales: [], draft: null }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }) as unknown as typeof fetch;

    const bootstrapLocalMock = vi.fn();
    window.desktopBridge = createFakeBridge({
      bootstrapLocal: bootstrapLocalMock,
    });

    const sshProfile: ServerProfile = {
      id: 'ssh-prod',
      name: 'Prod Box',
      kind: 'ssh',
      ssh: { hostName: 'prod.example.com' },
    };

    await useWorkbenchStore.getState().switchServer(sshProfile);
    await flushMicrotasks();

    FakeWebSocket.instances[0].emitOpen();
    FakeWebSocket.instances[0].emitClose();
    vi.advanceTimersByTime(1100);
    FakeWebSocket.instances[1].emitClose();
    vi.advanceTimersByTime(2000);
    FakeWebSocket.instances[2].emitClose();
    await flushMicrotasks();

    expect(bootstrapLocalMock).not.toHaveBeenCalled();
  });
});
