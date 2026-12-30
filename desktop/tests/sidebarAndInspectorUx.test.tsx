import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { App } from '../src/App';
import { normalizeDaemonState } from '../src/api/client';
import { AttentionTriageBar } from '../src/components/AttentionTriageBar';
import { BottomStatusBar } from '../src/components/BottomStatusBar';
import {
  REPORT_LIST_OPEN_STORAGE_KEY,
  ReportView,
  formatReportMtime,
} from '../src/components/ReportView';
import { RightInspector } from '../src/components/RightInspector';
import {
  COLLAPSED_PROJECTS_STORAGE_KEY,
  SHELVED_COLLAPSED_STORAGE_KEY,
  SessionSidebar,
} from '../src/components/SessionSidebar';
import { useI18nStore } from '../src/i18n';
import { useReviewStore } from '../src/review/reviewStore';
import {
  isSessionNeedsFocus,
  resolveEffectiveSessionStatus,
  SERVER_ALIASES_STORAGE_KEY,
  useWorkbenchStore,
} from '../src/store/workbenchStore';
import type { DesktopBridge, SessionSummary } from '../src/types/protocol';

function makeSession(overrides: Partial<SessionSummary>): SessionSummary {
  return {
    name: 'worker-1',
    role: 'worker',
    engine: 'claude',
    status: 'running',
    dir: '/home/dev/repo',
    repo_name: 'curia',
    ...overrides,
  };
}

function createLiveBridge(overrides?: Partial<DesktopBridge>): DesktopBridge {
  return {
    isElectron: true,
    platform: 'linux',
    getAppInfo: vi.fn().mockResolvedValue({
      platform: 'linux',
      version: '0.1.0',
      electronVersion: '43.10.1',
    }),
    listServers: vi.fn().mockResolvedValue([]),
    saveServer: vi.fn().mockResolvedValue([]),
    removeServer: vi.fn().mockResolvedValue([]),
    detectLocalDaemon: vi.fn().mockResolvedValue({
      found: true,
      url: 'http://127.0.0.1:17830',
      port: 17830,
      token: 'tok-local',
    }),
    importSshConfig: vi.fn().mockResolvedValue([]),
    connectServer: vi.fn().mockResolvedValue({
      serverId: 'local',
      connected: true,
      localUrl: 'http://127.0.0.1:17830',
      wsBaseUrl: 'ws://127.0.0.1:17830',
      token: 'tok-local',
    }),
    disconnectServer: vi.fn().mockResolvedValue({ ok: true }),
    readClipboardImage: vi.fn().mockResolvedValue(null),
    writeClipboardText: vi.fn().mockResolvedValue({ ok: true }),
    pickFiles: vi.fn().mockResolvedValue([]),
    showNotification: vi.fn().mockResolvedValue({ ok: true }),
    openExternal: vi.fn().mockResolvedValue({ ok: true }),
    onNavigate: vi.fn(() => () => {}),
    minimizeWindow: vi.fn().mockResolvedValue({ ok: true }),
    toggleMaximizeWindow: vi.fn().mockResolvedValue({ maximized: false }),
    closeWindow: vi.fn().mockResolvedValue({ ok: true }),
    isWindowMaximized: vi.fn().mockResolvedValue(false),
    onWindowMaximizedChange: vi.fn(() => () => {}),
    ...overrides,
  };
}

function getRenderedProjectOrder(container: HTMLElement): string[] {
  return Array.from(container.querySelectorAll<HTMLElement>('[data-project-group]')).map(
    (el) => el.dataset.projectGroup || '',
  );
}

describe('Sidebar Pinned Secretary, Collapsible Project Tree, Shelved Sink, Server Rename & Right Inspector', () => {
  beforeEach(() => {
    localStorage.clear();
    useI18nStore.getState().resetI18nState();
    useReviewStore.getState().resetAll();
    delete window.desktopBridge;
    useWorkbenchStore.setState({
      groupBy: 'project',
      focusOnly: false,
      settingsModalOpen: false,
      settingsTab: 'appearance',
      leftSidebarOpen: true,
      rightInspectorOpen: true,
      memoryInsightsOpen: false,
      simModalOpen: false,
    });
  });

  afterEach(() => {
    useI18nStore.getState().resetI18nState();
    vi.restoreAllMocks();
    delete window.desktopBridge;
  });

  it('pins secretary hero card above search/controls (immune to search & Focus), removes Project/Status tabs, renders collapsible persistent project tree with delegated sub-workers, and sinks shelved workers to bottom collapsed section', () => {
    useWorkbenchStore.setState({
      mode: 'live',
      activeServerId: 'srv-1',
      selectedServerId: 'srv-1',
      activeSessionName: 'secretary',
      serverOrder: ['srv-1'],
      // Legacy 'status' value in store must gracefully degrade to project tree without error
      groupBy: 'status',
      servers: {
        'srv-1': {
          profile: {
            id: 'srv-1',
            name: 'syd',
            kind: 'local',
          },
          connectionStatus: 'connected',
          state: {
            server: {
              server_id: 'srv-1',
              hostname: 'syd-box',
              platform: 'linux',
              version: 'v1',
              home: '/home/dev/.curia',
            },
            sessions: [
              makeSession({
                name: 'secretary',
                role: 'secretary',
                engine: 'agy',
                model: 'gemini-4-neon-high',
                status: 'idle',
                summary: '主秘书在线待命',
              }),
              // Project: curia (has waiting_permission + running + delegated child + done)
              makeSession({
                name: 'w-done',
                status: 'done',
                repo_name: 'curia',
              }),
              makeSession({
                name: 'w-run',
                status: 'running',
                repo_name: 'curia',
              }),
              makeSession({
                name: 'w-sub',
                status: 'running',
                repo_name: 'curia',
                delegated_by: 'w-run',
                summary: '子 worker 测试',
              }),
              makeSession({
                name: 'w-perm',
                status: 'waiting_permission',
                pending_dialog: true,
                repo_name: 'curia',
              }),
              // Project: infra-ops (only idle/exited -> lower priority than curia)
              makeSession({
                name: 'w-ops-idle',
                status: 'idle',
                repo_name: 'infra-ops',
              }),
              // Shelved workers across 2 projects -> unified bottom collapsed section
              makeSession({
                name: 'w-shelved-1',
                status: 'shelved',
                repo_name: 'ipad',
                summary: 'ipad 草稿',
              }),
              makeSession({
                name: 'w-shelved-2',
                status: 'shelved',
                repo_name: 'ccsync',
                summary: 'ccsync 备忘',
              }),
            ],
            decisions: [
              {
                id: 'dec-1',
                number: 1,
                status: 'pending',
                question: '是否合并 PR？',
                details: [],
                options: [],
              },
              {
                id: 'dec-2',
                number: 2,
                status: 'todo',
                question: '是否发布 Beta？',
                details: [],
                options: [],
              },
            ],
            todos: [],
            reminders: [],
            updated_at: '2026-12-23T15:00:00Z',
          },
        },
      },
      turnsCache: {
        'srv-1::secretary': {
          session: 'secretary',
          engine: 'agy',
          turns: [],
          tui_state: { status: 'thinking' },
          live_model: 'gemini-4-neon-high',
        },
      },
    });

    const { container, unmount } = render(<SessionSidebar />);

    // 1. No Project / Status segmented tablist remains
    expect(screen.queryByRole('tablist', { name: '分组维度' })).not.toBeInTheDocument();

    // 2. Secretary hero card is fixed ABOVE search/controls and OUTSIDE .sidebar-list
    const sidebarAside = container.querySelector('aside.session-sidebar')!;
    const pinned = screen.getByTestId('pinned-secretary-section');
    const controls = container.querySelector('.sidebar-controls')!;
    const sidebarList = container.querySelector('.sidebar-list')!;
    expect(pinned.parentElement).toBe(sidebarAside);
    expect(sidebarList.contains(pinned)).toBe(false);
    expect(pinned.nextElementSibling).toBe(controls);
    expect(controls.nextElementSibling).toBe(sidebarList);

    // Secretary hero card shows live thinking status, engine+model, and pending decisions badge
    expect(within(pinned).getByText('secretary')).toBeInTheDocument();
    expect(within(pinned).getByTestId('secretary-live-status')).toHaveTextContent('思考中');
    expect(within(pinned).getByTestId('secretary-decisions-badge')).toHaveTextContent('2 待拍板');
    expect(within(pinned).getByText('gemini-4-neon-high')).toBeInTheDocument();

    // 3. Active project tree orders active/attention project first, sorts workers by priority, and nests delegated child
    expect(getRenderedProjectOrder(container)).toEqual(['curia', 'infra-ops']);
    const curiaGroup = container.querySelector('[data-project-group="curia"]') as HTMLElement;
    const curiaWorkerNames = Array.from(
      curiaGroup.querySelectorAll('.tree-worker-item .session-name-text'),
    ).map((el) => el.textContent);
    expect(curiaWorkerNames).toEqual(['w-perm', 'w-run', 'w-sub', 'w-done']);
    const subNodeRow = curiaGroup.querySelector('[data-tree-depth="1"]') as HTMLElement;
    expect(subNodeRow).toBeTruthy();
    expect(within(subNodeRow).getByText('w-sub')).toBeInTheDocument();

    // 4. Shelved workers are NOT in the active project tree; sunk to bottom & collapsed by default
    const projectTree = screen.getByTestId('project-tree-section');
    expect(within(projectTree).queryByText('w-shelved-1')).not.toBeInTheDocument();
    expect(within(projectTree).queryByText('w-shelved-2')).not.toBeInTheDocument();

    const shelvedSection = screen.getByTestId('shelved-tree-section');
    expect(shelvedSection).toHaveAttribute('data-collapsed', 'true');
    const shelvedBtn = within(shelvedSection).getByRole('button', { name: /已搁置 \(2\)/ });
    expect(shelvedBtn).toHaveAttribute('aria-expanded', 'false');
    expect(screen.queryByText('w-shelved-1')).not.toBeInTheDocument();

    // 5. Collapse 'curia' project node -> hides its children & persists to localStorage
    const curiaToggle = within(curiaGroup).getByRole('button', { name: /curia 4/ });
    fireEvent.click(curiaToggle);
    expect(curiaGroup).toHaveAttribute('data-collapsed', 'true');
    expect(within(curiaGroup).queryByText('w-perm')).not.toBeInTheDocument();
    expect(
      JSON.parse(localStorage.getItem(COLLAPSED_PROJECTS_STORAGE_KEY) || '[]'),
    ).toEqual(['curia']);

    // 6. Search hitting collapsed project OR collapsed shelved auto-expands temporarily, while secretary stays visible
    const filterInput = screen.getByLabelText('筛选会话');
    fireEvent.change(filterInput, { target: { value: 'ipad' } });
    expect(within(pinned).getByText('secretary')).toBeInTheDocument();
    expect(screen.getByText('w-shelved-1')).toBeInTheDocument();
    expect(within(shelvedSection).getByText('搜索命中')).toBeInTheDocument();
    expect(screen.queryByText('w-ops-idle')).not.toBeInTheDocument();

    // Non-matching search query still keeps secretary visible!
    fireEvent.change(filterInput, { target: { value: 'zzz-nothing-matches' } });
    expect(within(pinned).getByText('secretary')).toBeInTheDocument();
    expect(screen.getByText(/未找到匹配/)).toBeInTheDocument();

    // Clear search -> curia and shelved return to their persisted collapsed state
    fireEvent.click(within(controls as HTMLElement).getByRole('button', { name: '清空筛选' }));
    expect(screen.queryByText('w-shelved-1')).not.toBeInTheDocument();
    expect(container.querySelector('[data-project-group="curia"]')).toHaveAttribute(
      'data-collapsed',
      'true',
    );

    // 7. Focus-only filter keeps secretary pinned & visible, hides non-attention workers
    fireEvent.click(screen.getByRole('button', { name: /仅看需我介入/ }));
    expect(within(pinned).getByText('secretary')).toBeInTheDocument();
    expect(container.querySelector('[data-project-group="infra-ops"]')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: /仅看需我介入/ }));

    // 8. Expand shelved section manually -> groups multi-project shelved workers by sub-project & persists
    const currentShelvedSection = screen.getByTestId('shelved-tree-section');
    fireEvent.click(
      within(currentShelvedSection).getByRole('button', { name: /已搁置 \(2\)/ }),
    );
    expect(currentShelvedSection).toHaveAttribute('data-collapsed', 'false');
    expect(currentShelvedSection.querySelector('[data-shelved-project="ipad"]')).toBeTruthy();
    expect(currentShelvedSection.querySelector('[data-shelved-project="ccsync"]')).toBeTruthy();
    expect(screen.getByText('w-shelved-1')).toBeInTheDocument();
    expect(localStorage.getItem(SHELVED_COLLAPSED_STORAGE_KEY)).toBe('false');

    // 9. Keyboard navigation (j / k / Enter) skips collapsed curia workers, hits visible infra-ops & expanded shelved
    fireEvent.keyDown(window, { key: 'j' }); // idx 0 -> secretary
    fireEvent.keyDown(window, { key: 'j' }); // idx 1 -> w-ops-idle (curia collapsed -> skipped!)
    fireEvent.keyDown(window, { key: 'Enter' });
    expect(useWorkbenchStore.getState().activeSessionName).toBe('w-ops-idle');

    // 10. Simulate reload (unmount + remount) -> persisted project & shelved collapse states restored cleanly
    unmount();
    const { container: reloaded } = render(<SessionSidebar />);
    expect(
      reloaded.querySelector('[data-project-group="curia"]'),
    ).toHaveAttribute('data-collapsed', 'true');
    expect(screen.getByTestId('shelved-tree-section')).toHaveAttribute(
      'data-collapsed',
      'false',
    );
    expect(screen.getByText('w-shelved-1')).toBeInTheDocument();
  });

  it('renders calm empty active-tree notice alongside pinned secretary and bottom collapsed shelved section when 0 active workers and 7 shelved workers exist', () => {
    const shelvedSeven = Array.from({ length: 7 }, (_, i) =>
      makeSession({
        name: `shelved-worker-${i + 1}`,
        status: 'shelved',
        repo_name: i < 4 ? 'curia' : 'other-repo',
      }),
    );

    useWorkbenchStore.setState({
      mode: 'live',
      activeServerId: 'srv-1',
      selectedServerId: 'srv-1',
      activeSessionName: 'secretary',
      serverOrder: ['srv-1'],
      servers: {
        'srv-1': {
          profile: { id: 'srv-1', name: 'syd', kind: 'local' },
          connectionStatus: 'connected',
          state: {
            server: {
              server_id: 'srv-1',
              hostname: 'syd-box',
              platform: 'linux',
              version: 'v1',
              home: '/home/dev/.curia',
            },
            sessions: [
              makeSession({
                name: 'secretary',
                role: 'secretary',
                status: 'idle',
              }),
              ...shelvedSeven,
            ],
            decisions: [],
            todos: [],
            reminders: [],
            updated_at: '2026-12-28T00:00:00Z',
          },
        },
      },
    });

    render(<SessionSidebar />);

    expect(within(screen.getByTestId('pinned-secretary-section')).getByText('secretary')).toBeInTheDocument();
    expect(screen.getByTestId('sidebar-empty-active')).toHaveTextContent('暂无进行中的项目任务');
    expect(screen.queryByTestId('project-tree-section')).not.toBeInTheDocument();

    const shelvedSection = screen.getByTestId('shelved-tree-section');
    expect(shelvedSection).toHaveAttribute('data-collapsed', 'true');
    expect(within(shelvedSection).getByRole('button', { name: /已搁置 \(7\)/ })).toBeInTheDocument();
    expect(screen.queryByText('shelved-worker-1')).not.toBeInTheDocument();
  });

  it('hides Decision Queue, Reminders, and Todos in RightInspector on non-secretary workers, omits duplicate Cost card, and collapses empty worker inspector cleanly', async () => {
    render(<App />);

    // On secretary window: Decision Queue, Todos, and Reminders are visible; duplicate Cost card and steps/sub-worker tree are removed
    await waitFor(() => {
      expect(screen.getByRole('heading', { name: '并行战线总览' })).toBeInTheDocument();
    });
    expect(screen.getByText('决策队列')).toBeInTheDocument();
    expect(screen.getByText('待办事项')).toBeInTheDocument();
    expect(screen.getByRole('region', { name: '定时任务' })).toBeInTheDocument();
    expect(screen.queryByText(/今日花费 & agy 额度/)).not.toBeInTheDocument();
    expect(screen.queryByTestId('worker-subtasks-inspector')).not.toBeInTheDocument();
    expect(screen.queryByText('步骤与子 Worker 树')).not.toBeInTheDocument();

    // Switch to worker WITH steps/children (as-tmux-core) via sidebar
    const sidebar = screen.getByLabelText('项目与会话列表');
    fireEvent.click(within(sidebar).getByRole('button', { name: /^as-tmux-core\b/ }));
    await waitFor(() => {
      expect(useWorkbenchStore.getState().activeSessionName).toBe('as-tmux-core');
    });

    // Global secretary panels MUST be hidden
    expect(screen.queryByText('决策队列')).not.toBeInTheDocument();
    expect(screen.queryByText('待办事项')).not.toBeInTheDocument();
    expect(screen.queryByRole('region', { name: '定时任务' })).not.toBeInTheDocument();
    expect(screen.queryByText(/今日花费 & agy 额度/)).not.toBeInTheDocument();

    // Worker's own steps/children inspector remains visible
    expect(screen.getByLabelText('Worker 检查器')).toBeInTheDocument();
    expect(screen.getByTestId('worker-subtasks-inspector')).toBeInTheDocument();
    expect(screen.getByText('步骤与子 Worker 树')).toBeInTheDocument();
    expect(screen.getByText(/封装 tmux -CC 控制通道状态机/)).toBeInTheDocument();

    // Switch to shelved worker WITHOUT any steps/children/leftovers -> RightInspector stays visible via worker_meta (Goal / Steps / Timeline)
    fireEvent.click(within(sidebar).getByRole('button', { name: /已搁置/ }));
    fireEvent.click(within(sidebar).getByRole('button', { name: /docs-cleanup/ }));
    await waitFor(() => {
      expect(useWorkbenchStore.getState().activeSessionName).toBe('docs-cleanup');
    });
    // Ensure docs-cleanup inspector has worker_meta even with empty steps/children/leftovers
    act(() => {
      useWorkbenchStore.setState((s) => ({
        inspectorCache: {
          ...s.inspectorCache,
          'demo-syd::docs-cleanup': {
            session: 'docs-cleanup',
            worker_meta: { name: 'docs-cleanup', role: 'worker', engine: 'claude' },
            steps: [],
            children: [],
            leftovers: [],
            reports: [],
            git_diff: { repo_dir: '/home/dev/github/claudesec', branch: 'main', files: [] },
          },
        },
      }));
    });
    await waitFor(() => {
      const workerInsp = screen.getByLabelText('Worker 检查器');
      expect(workerInsp).toBeInTheDocument();
      expect(within(workerInsp).getByTestId('inspector-goal-block')).toBeInTheDocument();
      expect(within(workerInsp).getByTestId('inspector-steps-list')).toHaveTextContent('执行步骤 (0/0)');
      expect(within(workerInsp).getByTestId('inspector-timeline-list')).toBeInTheDocument();
      expect(screen.queryByLabelText('工作区概览')).not.toBeInTheDocument();
    });

    // Return to pinned secretary -> global panels immediately reappear, while duplicate cost card and worker tree stay hidden
    const pinned = screen.getByTestId('pinned-secretary-section');
    fireEvent.click(within(pinned).getAllByRole('button', { name: /secretary/ })[0]);
    await waitFor(() => {
      expect(screen.getByText('决策队列')).toBeInTheDocument();
      expect(screen.getByRole('region', { name: '定时任务' })).toBeInTheDocument();
      expect(screen.getByText('待办事项')).toBeInTheDocument();
    });
    expect(screen.queryByText(/今日花费 & agy 额度/)).not.toBeInTheDocument();
    expect(screen.queryByTestId('worker-subtasks-inspector')).not.toBeInTheDocument();
    expect(screen.queryByText('步骤与子 Worker 树')).not.toBeInTheDocument();
  });

  it('supports inline server renaming for Local Daemon and SSH servers with persistence, Esc cancel, default restore, and live sync across UI', async () => {
    const fetchMock = vi.fn().mockImplementation(async (input: string) => {
      const url = String(input);
      if (url.endsWith('/api/state')) {
        return {
          ok: true,
          json: async () => ({
            server: { hostname: 'local-host', version: 'v1' },
            sessions: [
              {
                name: 'secretary',
                role: 'secretary',
                engine: 'agy',
                status: 'idle',
                dir: '/home/dev/repo',
              },
              {
                name: 'w-build',
                role: 'worker',
                engine: 'claude',
                status: 'running',
                dir: '/home/dev/repo',
              },
            ],
            decisions: [],
            todos: [],
            reminders: [],
          }),
        };
      }
      if (url.includes('/turns')) {
        return {
          ok: true,
          json: async () => ({
            session: 'secretary',
            engine: 'agy',
            turns: [],
            tui_state: { status: 'idle', prompt_dialog: null },
          }),
        };
      }
      if (url.includes('/inspector')) {
        return {
          ok: true,
          json: async () => ({
            session: 'secretary',
            worker_meta: {},
            steps: [],
            children: [],
            leftovers: [],
            reports: [],
            git_diff: { repo_dir: '/home/dev/repo', branch: 'main', files: [] },
          }),
        };
      }
      return { ok: true, json: async () => ({ items: [] }) };
    });
    vi.stubGlobal('fetch', fetchMock);

    const saveServerSpy = vi.fn().mockResolvedValue([]);
    window.desktopBridge = createLiveBridge({
      saveServer: saveServerSpy,
      listServers: vi.fn().mockResolvedValue([
        {
          id: 'local',
          name: 'Local Daemon',
          kind: 'local',
          url: 'http://127.0.0.1:17830',
          token: 'tok-local',
          autoConnect: true,
        },
        {
          id: 'ssh-tokyo',
          name: 'tokyo-gpu',
          kind: 'ssh',
          ssh: { alias: 'tokyo-gpu', hostName: '10.0.0.8' },
          autoConnect: true,
        },
      ]),
      connectServer: vi.fn().mockImplementation(async (p) => ({
        serverId: p.id,
        connected: true,
        localUrl: 'http://127.0.0.1:17830',
        wsBaseUrl: 'ws://127.0.0.1:17830',
        token: 'tok-local',
      })),
    });

    const { unmount } = render(<App />);
    await waitFor(() => {
      expect(useWorkbenchStore.getState().mode).toBe('live');
      // Single active secretary invariant: only local connects on startup while ssh-tokyo stays in savedProfiles
      expect(useWorkbenchStore.getState().serverOrder).toEqual(['local']);
      expect(useWorkbenchStore.getState().activeServerId).toBe('local');
      expect(useWorkbenchStore.getState().savedProfiles.map((p) => p.id)).toEqual([
        'local',
        'ssh-tokyo',
      ]);
    });

    // Open Settings -> 连接
    fireEvent.keyDown(window, { key: ',', ctrlKey: true });
    const dialog = await screen.findByRole('dialog', { name: '设置中心' });
    fireEvent.click(within(dialog).getByRole('tab', { name: '连接' }));

    // Press Esc during rename -> cancels rename WITHOUT closing Settings dialog
    fireEvent.click(within(dialog).getByRole('button', { name: '重命名服务器 Local Daemon' }));
    const cancelInput = within(dialog).getByLabelText('编辑服务器名称');
    fireEvent.change(cancelInput, { target: { value: 'Temp Name' } });
    fireEvent.keyDown(cancelInput, { key: 'Escape' });
    expect(screen.getByRole('dialog', { name: '设置中心' })).toBeInTheDocument();
    expect(useWorkbenchStore.getState().servers.local.profile.name).toBe('Local Daemon');

    // Rename Local Daemon -> "我的主力本" via Enter
    fireEvent.click(within(dialog).getByRole('button', { name: '重命名服务器 Local Daemon' }));
    const localInput = within(dialog).getByLabelText('编辑服务器名称');
    fireEvent.change(localInput, { target: { value: '我的主力本' } });
    fireEvent.keyDown(localInput, { key: 'Enter' });

    await waitFor(() => {
      expect(useWorkbenchStore.getState().servers.local.profile.name).toBe('我的主力本');
    });
    expect(useWorkbenchStore.getState().servers.local.profile.id).toBe('local');
    expect(saveServerSpy).toHaveBeenCalledWith(
      expect.objectContaining({ id: 'local', name: '我的主力本' }),
    );
    expect(
      JSON.parse(localStorage.getItem(SERVER_ALIASES_STORAGE_KEY) || '{}'),
    ).toMatchObject({ local: '我的主力本' });

    // Rename saved inactive SSH profile tokyo-gpu -> "东京训练机"
    fireEvent.click(within(dialog).getByRole('button', { name: '重命名服务器 tokyo-gpu' }));
    const sshInput = within(dialog).getByLabelText('编辑服务器名称');
    fireEvent.change(sshInput, { target: { value: '东京训练机' } });
    fireEvent.click(within(dialog).getByRole('button', { name: '保存服务器名称' }));

    await waitFor(() => {
      expect(
        useWorkbenchStore.getState().savedProfiles.find((p) => p.id === 'ssh-tokyo')?.name,
      ).toBe('东京训练机');
    });

    // Clear rename on Local Daemon -> restores default name ("Local Daemon")
    fireEvent.click(within(dialog).getByRole('button', { name: '重命名服务器 我的主力本' }));
    const resetInput = within(dialog).getByLabelText('编辑服务器名称');
    fireEvent.change(resetInput, { target: { value: '   ' } });
    fireEvent.keyDown(resetInput, { key: 'Enter' });

    await waitFor(() => {
      expect(useWorkbenchStore.getState().servers.local.profile.name).toBe('Local Daemon');
    });
    expect(
      JSON.parse(localStorage.getItem(SERVER_ALIASES_STORAGE_KEY) || '{}'),
    ).toEqual({ 'ssh-tokyo': '东京训练机' });

    // Switch to renamed SSH server "东京训练机" -> topbar, sidebar & statusbar remote badge sync live
    fireEvent.click(within(dialog).getByRole('button', { name: /东京训练机.*切换/ }));
    await waitFor(() => {
      expect(useWorkbenchStore.getState().activeServerId).toBe('ssh-tokyo');
      expect(useWorkbenchStore.getState().serverOrder).toEqual(['ssh-tokyo']);
      expect(screen.getByTestId('statusbar-remote-badge')).toHaveTextContent('东京训练机');
      expect(screen.getByTestId('topbar-remote-badge')).toHaveTextContent('东京训练机');
    });

    // Unmount and remount -> remembers last active ssh-tokyo & persists alias from localStorage
    unmount();
    render(<App />);
    await waitFor(() => {
      expect(useWorkbenchStore.getState().servers['ssh-tokyo']?.profile.name).toBe(
        '东京训练机',
      );
    });
  });

  it('creates a natural-language reminder in RightInspector with live preview and gracefully falls back to AI parse when local regex cannot match', async () => {
    render(<App />);
    await waitFor(() => {
      expect(screen.getByRole('region', { name: '定时任务' })).toBeInTheDocument();
    });

    fireEvent.click(screen.getByRole('button', { name: '新建提醒' }));
    const nlInput = screen.getByLabelText('自然语言提醒');
    const submitBtn = screen.getByRole('button', { name: '创建提醒' });

    // Input not matched locally -> enters non-blocking AI fallback pending state, then shows error after AI parse fails
    fireEvent.change(nlInput, { target: { value: '记得买咖啡' } });
    expect(screen.getByTestId('reminder-parse-pending')).toBeInTheDocument();
    expect(submitBtn).toBeEnabled();
    fireEvent.click(screen.getByRole('button', { name: '智能解析' }));
    await waitFor(() => {
      expect(screen.getByTestId('reminder-parse-error')).toHaveTextContent(/未能识别触发时间/);
    });
    expect(submitBtn).toBeDisabled();

    // Valid natural-language input -> shows live parse preview immediately (Tier 1) and enables submit
    fireEvent.change(nlInput, {
      target: { value: '明早9点半提醒我给支付宝打电话' },
    });
    expect(screen.getByTestId('reminder-parse-preview')).toHaveTextContent(
      '解析结果：明天 09:30 · 仅一次 · 提醒 secretary：给支付宝打电话',
    );
    expect(submitBtn).toBeEnabled();

    fireEvent.click(submitBtn);
    await waitFor(() => {
      expect(screen.getByText('给支付宝打电话')).toBeInTheDocument();
    });
    expect(screen.queryByLabelText('自然语言提醒')).not.toBeInTheDocument();
  });

  it('supports collapsing/expanding left sidebar, right inspector, and report list sidebar with localStorage persistence and local-time mtime formatting', async () => {
    // 1. Report UTC +00:00 / Z timestamps format cleanly to local time without raw +00:00 or Z
    const formattedUtcOffset = formatReportMtime('2026-12-23T06:00:12+00:00');
    expect(formattedUtcOffset).not.toContain('+00:00');
    expect(formattedUtcOffset).not.toContain('T');
    expect(formattedUtcOffset).toMatch(/^\d{2,4}-\d{2}(?:-\d{2})?\s\d{2}:\d{2}$/);
    expect(formatReportMtime('2026-12-23T06:00:12Z')).toBe(formattedUtcOffset);
    expect(formatReportMtime('14:01')).toBe('14:01');

    // 2. Left sidebar & right inspector collapse/expand via topbar buttons + Ctrl+B / Ctrl+Shift+B and persist to localStorage
    render(<App />);
    await waitFor(() => {
      expect(screen.getByRole('heading', { name: '并行战线总览' })).toBeInTheDocument();
    });

    const topbar = document.querySelector('header.topbar') as HTMLElement;
    const sidebar = screen.getByLabelText('项目与会话列表');
    const rightInspector = screen.getByLabelText('工作区概览');
    expect(sidebar).toBeInTheDocument();
    expect(rightInspector).toBeInTheDocument();

    // Left sidebar expanded: strictly 1 collapse button total (inside SessionSidebar, 0 in MainWorkspace topbar)
    expect(screen.getAllByRole('button', { name: '收起左侧会话栏' })).toHaveLength(1);
    expect(within(sidebar).getByRole('button', { name: '收起左侧会话栏' })).toBeInTheDocument();
    expect(within(topbar).queryByRole('button', { name: '收起左侧会话栏' })).not.toBeInTheDocument();
    expect(within(topbar).queryByRole('button', { name: '展开左侧会话栏' })).not.toBeInTheDocument();

    // Right inspector expanded: strictly 1 collapse button total (inside RightInspector, 0 in MainWorkspace topbar - symmetric with left sidebar)
    expect(screen.getAllByRole('button', { name: '收起右侧信息栏' })).toHaveLength(1);
    expect(within(rightInspector).getByRole('button', { name: '收起右侧信息栏' })).toBeInTheDocument();
    expect(within(topbar).queryByRole('button', { name: /右侧信息栏/ })).not.toBeInTheDocument();

    // Collapse left sidebar via sidebar header button -> persisted, and topbar now reveals single expand button
    fireEvent.click(within(sidebar).getByRole('button', { name: '收起左侧会话栏' }));
    expect(screen.queryByLabelText('项目与会话列表')).not.toBeInTheDocument();
    expect(localStorage.getItem('curia.desktop.left_sidebar')).toBe('false');
    expect(screen.queryByRole('button', { name: '收起左侧会话栏' })).not.toBeInTheDocument();
    const expandLeftBtn = within(topbar).getByRole('button', { name: '展开左侧会话栏' });
    expect(expandLeftBtn).toBeInTheDocument();

    // Clicking topbar expand button restores SessionSidebar and removes topbar button again (no duplicate!)
    fireEvent.click(expandLeftBtn);
    expect(screen.getByLabelText('项目与会话列表')).toBeInTheDocument();
    expect(localStorage.getItem('curia.desktop.left_sidebar')).toBe('true');
    expect(screen.getAllByRole('button', { name: '收起左侧会话栏' })).toHaveLength(1);
    expect(within(topbar).queryByRole('button', { name: /左侧会话栏/ })).not.toBeInTheDocument();

    // Collapse & re-expand left sidebar via Ctrl+B shortcut -> persisted
    fireEvent.keyDown(window, { key: 'b', ctrlKey: true });
    expect(screen.queryByLabelText('项目与会话列表')).not.toBeInTheDocument();
    expect(within(topbar).getByRole('button', { name: '展开左侧会话栏' })).toBeInTheDocument();
    fireEvent.keyDown(window, { key: 'b', ctrlKey: true });
    expect(screen.getByLabelText('项目与会话列表')).toBeInTheDocument();
    expect(localStorage.getItem('curia.desktop.left_sidebar')).toBe('true');

    // Collapse right inspector via RightInspector topbar button -> persisted, topbar reveals single expand button
    fireEvent.click(within(rightInspector).getByRole('button', { name: '收起右侧信息栏' }));
    expect(screen.queryByLabelText('工作区概览')).not.toBeInTheDocument();
    expect(localStorage.getItem('curia.desktop.right_inspector')).toBe('false');
    expect(screen.queryByRole('button', { name: '收起右侧信息栏' })).not.toBeInTheDocument();
    const expandRightBtn = within(topbar).getByRole('button', { name: '展开右侧信息栏' });
    expect(expandRightBtn).toBeInTheDocument();

    // Clicking topbar expand button restores RightInspector and moves collapse button back inside RightInspector
    fireEvent.click(expandRightBtn);
    const restoredInspector = screen.getByLabelText('工作区概览');
    expect(restoredInspector).toBeInTheDocument();
    expect(localStorage.getItem('curia.desktop.right_inspector')).toBe('true');
    expect(within(restoredInspector).getByRole('button', { name: '收起右侧信息栏' })).toBeInTheDocument();
    expect(within(topbar).queryByRole('button', { name: /右侧信息栏/ })).not.toBeInTheDocument();

    // Collapse & re-expand right inspector via Ctrl+Shift+B shortcut -> persisted
    fireEvent.keyDown(window, { key: 'b', ctrlKey: true, shiftKey: true });
    expect(screen.queryByLabelText('工作区概览')).not.toBeInTheDocument();
    expect(within(topbar).getByRole('button', { name: '展开右侧信息栏' })).toBeInTheDocument();
    fireEvent.keyDown(window, { key: 'b', ctrlKey: true, shiftKey: true });
    const reexpandedInspector = screen.getByLabelText('工作区概览');
    expect(reexpandedInspector).toBeInTheDocument();
    expect(localStorage.getItem('curia.desktop.right_inspector')).toBe('true');
    expect(screen.getAllByRole('button', { name: '收起右侧信息栏' })).toHaveLength(1);
    expect(within(reexpandedInspector).getByRole('button', { name: '收起右侧信息栏' })).toBeInTheDocument();
    expect(within(topbar).queryByRole('button', { name: /右侧信息栏/ })).not.toBeInTheDocument();

    // 3. Report list sidebar collapses/expands and persists across remount
    fireEvent.click(within(topbar).getByRole('tab', { name: /报告/ }));
    await waitFor(() => {
      expect(screen.getByLabelText('关联报告列表')).toBeInTheDocument();
    });

    fireEvent.click(screen.getByRole('button', { name: '收起关联报告栏' }));
    expect(screen.queryByLabelText('关联报告列表')).not.toBeInTheDocument();
    expect(localStorage.getItem(REPORT_LIST_OPEN_STORAGE_KEY)).toBe('false');

    // Expand button appears in report header bar
    const expandReportBtn = screen.getByRole('button', { name: '展开关联报告栏' });
    expect(expandReportBtn).toHaveTextContent(/关联报告 \(\d+\)/);

    // Remounting ReportView restores collapsed state from localStorage
    const { unmount } = render(
      <ReportView
        serverId="demo-syd"
        sessionName="secretary"
        reports={[
          {
            path: '/tmp/sample.md',
            title: 'Sample Report',
            mtime: '2026-12-23T06:00:12+00:00',
          },
        ]}
      />,
    );
    expect(screen.queryByLabelText('关联报告列表')).not.toBeInTheDocument();

    // Expand report list -> persists 'true' and renders formatted local mtime (no +00:00)
    fireEvent.click(screen.getAllByRole('button', { name: '展开关联报告栏' })[1]);
    expect(screen.getByLabelText('关联报告列表')).toBeInTheDocument();
    expect(localStorage.getItem(REPORT_LIST_OPEN_STORAGE_KEY)).toBe('true');
    expect(screen.queryByText(/\+00:00/)).not.toBeInTheDocument();
    unmount();
  });

  it('localizes the SessionSidebar Workspace heading across all 4 built-in locales when connected locally', () => {
    useWorkbenchStore.setState({
      mode: 'live',
      activeServerId: 'srv-1',
      selectedServerId: 'srv-1',
      activeSessionName: 'secretary',
      serverOrder: ['srv-1'],
      servers: {
        'srv-1': {
          profile: { id: 'srv-1', name: 'Local Daemon', kind: 'local' },
          connectionStatus: 'connected',
          state: {
            server: {
              server_id: 'srv-1',
              hostname: 'syd-box',
              platform: 'linux',
              version: 'v1',
              home: '/home/dev/.curia',
            },
            sessions: [makeSession({ name: 'secretary', role: 'secretary', status: 'idle' })],
            decisions: [],
            todos: [],
            reminders: [],
            updated_at: '2026-12-24T00:00:00Z',
          },
        },
      },
    });

    const { container } = render(<SessionSidebar />);
    const titleEl = () => container.querySelector('.sidebar-title') as HTMLElement;

    // Local mode renders localized Workspace heading (never "All Servers" or "Local Daemon")
    expect(titleEl()).toHaveTextContent('工作区');
    expect(titleEl().textContent).not.toContain('Local Daemon');

    act(() => {
      useI18nStore.getState().setLocale('en');
    });
    expect(titleEl()).toHaveTextContent('Workspace');

    act(() => {
      useI18nStore.getState().setLocale('fr');
    });
    expect(titleEl()).toHaveTextContent('Espace de travail');

    act(() => {
      useI18nStore.getState().setLocale('ru');
    });
    expect(titleEl()).toHaveTextContent('Рабочая область');
  });

  it('preserves original case for remote server/project/session names and keeps subtask kind badge single-line without uppercase CSS transforms', () => {
    useWorkbenchStore.setState({
      mode: 'live',
      activeServerId: 'srv-ubuntu',
      selectedServerId: 'srv-ubuntu',
      activeSessionName: 'w-AgentLodge',
      serverOrder: ['srv-ubuntu'],
      groupBy: 'project',
      servers: {
        'srv-ubuntu': {
          profile: {
            id: 'srv-ubuntu',
            name: 'Ubuntu',
            kind: 'ssh',
            ssh: { hostName: '10.0.0.5' },
          },
          connectionStatus: 'connected',
          state: {
            server: {
              server_id: 'srv-ubuntu',
              hostname: 'Ubuntu',
              platform: 'linux',
              version: 'v1',
              home: '/home/dev/.curia',
            },
            sessions: [
              makeSession({ name: 'secretary', role: 'secretary', status: 'idle', repo_name: 'claudesec' }),
              makeSession({ name: 'w-AgentLodge', status: 'running', repo_name: 'AgentLodge' }),
              makeSession({ name: 'w-claudesec', status: 'running', repo_name: 'claudesec' }),
              makeSession({ name: 'w-ipad', status: 'running', repo_name: 'ipad' }),
            ],
            decisions: [],
            todos: [],
            reminders: [],
            updated_at: '2026-12-24T14:00:00Z',
          },
        },
      },
      inspectorCache: {
        'srv-ubuntu::w-AgentLodge': {
          session: 'w-AgentLodge',
          worker_meta: { name: 'w-AgentLodge', role: 'worker', engine: 'agy' },
          steps: [{ title: '校验大小写保留', status: 'done' }],
          subtasks: [
            {
              id: 'bg-1',
              kind: 'background_task',
              title: 'watch-worker-events-long-command-name',
              status: 'running',
            },
          ],
          children: [],
          leftovers: [],
          reports: [],
          git_diff: { repo_dir: '/home/dev/github/claudesec', branch: 'main', files: [] },
        },
      },
    });

    // 1. Sidebar remote title & project group headings preserve exact case (Ubuntu / AgentLodge / claudesec / ipad)
    const { container: sidebarContainer } = render(<SessionSidebar />);
    const sidebarTitle = sidebarContainer.querySelector('.sidebar-title')?.textContent || '';
    expect(sidebarTitle).toContain('Ubuntu');
    expect(sidebarTitle).not.toContain('UBUNTU');

    const projectHeadings = Array.from(
      sidebarContainer.querySelectorAll('.group-heading'),
    ).map((el) => el.textContent || '');
    expect(projectHeadings.some((t) => t.includes('AgentLodge'))).toBe(true);
    expect(projectHeadings.some((t) => t.includes('claudesec'))).toBe(true);
    expect(projectHeadings.some((t) => t.includes('ipad'))).toBe(true);
    expect(projectHeadings.some((t) => /AGENTLODGE|CLAUDESEC|IPAD/.test(t))).toBe(false);

    // 2. RightInspector preserves exact worker session name case ("w-AgentLodge") and gives "后台任务" badge nowrap class
    const { container: inspectorContainer } = render(<RightInspector />);
    const workerSection = within(inspectorContainer).getByTestId('worker-subtasks-inspector');
    const headingEl = workerSection.querySelector('.inspector-heading') as HTMLElement;
    expect(headingEl.textContent).toContain('w-AgentLodge');
    expect(headingEl.textContent).not.toContain('W-AGENTLODGE');
    const bgTag = within(workerSection).getByText('后台任务');
    expect(bgTag).toHaveClass('tag', 'subtask-kind-tag');

    // 3. theme.css must NOT apply `text-transform: uppercase` to group/inspector headings
    //    and must keep `.subtask-kind-tag` single-line (`white-space: nowrap; flex-shrink: 0;`)
    const themeCss = readFileSync(
      resolve(__dirname, '../src/styles/theme.css'),
      'utf8',
    );
    expect(themeCss).not.toMatch(/text-transform\s*:\s*uppercase/i);
    const subtaskTagRule = themeCss.match(/\.subtask-kind-tag\s*\{[^}]*\}/);
    expect(subtaskTagRule?.[0]).toMatch(/white-space\s*:\s*nowrap/);
    expect(subtaskTagRule?.[0]).toMatch(/flex-shrink\s*:\s*0/);
  });

  it('classifies normal WAITING workers under Running rather than Needs Attention across sidebar, focus filter, triage bar, status bar, and daemon state normalization', () => {
    const waitingBgWorker = makeSession({
      name: 'install-wowtype',
      status: 'running',
      raw_state: 'WAITING',
      summary: '等待后台任务：TMPDIR=$(mktemp -d)',
    });
    // Defensive case: older daemon payload sending status='needs_attention' with raw_state='WAITING' and no dialog/needs_user
    const legacyWaitingWorker = makeSession({
      name: 'ci-watch-worker',
      status: 'needs_attention',
      raw_state: 'WAITING',
      summary: '等待 CI 完成',
    });
    // WAITING worker that genuinely hits a permission dialog MUST stay in attention/triage
    const waitingWithDialog = makeSession({
      name: 'waiting-dialog-worker',
      status: 'waiting_permission',
      raw_state: 'WAITING',
      pending_dialog: true,
      summary: '等待批准写入',
    });
    // WAITING worker with explicit needs_user=true MUST stay in needs_attention
    const waitingNeedsUser = makeSession({
      name: 'waiting-needs-user',
      status: 'needs_attention',
      raw_state: 'WAITING',
      needs_user: true,
      summary: '需要用户拍板',
    });
    const blockedWorker = makeSession({
      name: 'blocked-worker',
      status: 'blocked',
      raw_state: 'BLOCKED',
      summary: '缺少生产凭据',
    });

    expect(resolveEffectiveSessionStatus(waitingBgWorker)).toBe('running');
    expect(resolveEffectiveSessionStatus(legacyWaitingWorker)).toBe('running');
    expect(resolveEffectiveSessionStatus(waitingWithDialog)).toBe('waiting_permission');
    expect(resolveEffectiveSessionStatus(waitingNeedsUser)).toBe('needs_attention');
    expect(isSessionNeedsFocus(waitingBgWorker)).toBe(false);
    expect(isSessionNeedsFocus(legacyWaitingWorker)).toBe(false);
    expect(isSessionNeedsFocus(waitingWithDialog)).toBe(true);
    expect(isSessionNeedsFocus(waitingNeedsUser)).toBe(true);
    expect(isSessionNeedsFocus(blockedWorker)).toBe(true);

    // normalizeDaemonState normalizes both v1 and legacy payloads for WAITING
    const normalizedV1 = normalizeDaemonState(
      {
        server: { server_id: 'srv-1', hostname: 'box', platform: 'linux', version: 'v1', home: '/tmp' },
        sessions: [legacyWaitingWorker, waitingNeedsUser],
        decisions: [],
        todos: [],
        reminders: [],
        updated_at: '2026-12-24T00:00:00Z',
      },
      'srv-1',
    );
    expect(normalizedV1.sessions[0].status).toBe('running');
    expect(normalizedV1.sessions[1].status).toBe('needs_attention');

    const normalizedLegacy = normalizeDaemonState(
      {
        daemon: { host: 'box', home: '/tmp' },
        workers: [
          { name: 'w-wait', state: 'WAITING', alive: false, dir: '/repo' },
          { name: 'w-fail', state: 'FAILED', alive: false, dir: '/repo' },
        ],
      },
      'srv-1',
    );
    const byNameLegacy = Object.fromEntries(normalizedLegacy.sessions.map((s) => [s.name, s]));
    expect(byNameLegacy['w-wait'].status).toBe('running');
    expect(byNameLegacy['w-fail'].status).toBe('needs_attention');

    useWorkbenchStore.setState({
      mode: 'live',
      activeServerId: 'srv-1',
      selectedServerId: 'srv-1',
      activeSessionName: 'secretary',
      serverOrder: ['srv-1'],
      groupBy: 'status',
      focusOnly: false,
      servers: {
        'srv-1': {
          profile: { id: 'srv-1', name: 'syd', kind: 'local' },
          connectionStatus: 'connected',
          state: {
            server: {
              server_id: 'srv-1',
              hostname: 'syd-box',
              platform: 'linux',
              version: 'v1',
              home: '/home/dev/.curia',
            },
            sessions: [
              makeSession({ name: 'secretary', role: 'secretary', status: 'idle' }),
              waitingBgWorker,
              legacyWaitingWorker,
              waitingNeedsUser,
              blockedWorker,
            ],
            decisions: [],
            todos: [],
            reminders: [],
            updated_at: '2026-12-24T00:00:00Z',
          },
        },
      },
    });

    const { container } = render(
      <>
        <SessionSidebar />
        <AttentionTriageBar />
        <BottomStatusBar />
      </>,
    );

    // Project tree: BOTH normal WAITING workers render with `running` status dot (sorted after blocked & needs_attention)
    const curiaTree = container.querySelector('[data-project-group="curia"]') as HTMLElement;
    expect(curiaTree).toBeTruthy();
    const wowBtn = within(curiaTree).getByRole('button', { name: /install-wowtype/ });
    const ciBtn = within(curiaTree).getByRole('button', { name: /ci-watch-worker/ });
    const needsUserBtn = within(curiaTree).getByRole('button', { name: /waiting-needs-user/ });
    const blockedBtn = within(curiaTree).getByRole('button', { name: /blocked-worker/ });
    expect(wowBtn.querySelector('.status-dot.running')).not.toBeNull();
    expect(ciBtn.querySelector('.status-dot.running')).not.toBeNull();
    expect(needsUserBtn.querySelector('.status-dot.needs_attention')).not.toBeNull();
    expect(blockedBtn.querySelector('.status-dot.blocked')).not.toBeNull();
    const renderedNames = Array.from(
      curiaTree.querySelectorAll('.tree-worker-item .session-name-text'),
    ).map((el) => el.textContent);
    expect(renderedNames.indexOf('blocked-worker')).toBeLessThan(
      renderedNames.indexOf('install-wowtype'),
    );
    expect(renderedNames.indexOf('waiting-needs-user')).toBeLessThan(
      renderedNames.indexOf('ci-watch-worker'),
    );

    // BottomStatusBar counts the 2 WAITING workers under 运行中 (2) and only blocked + waitingNeedsUser under 待处理 (2)
    expect(screen.getByTestId('statusbar-workers-status')).toHaveTextContent('2 运行中');
    expect(screen.getByTestId('statusbar-attention-status')).toHaveTextContent('2 待处理');

    // AttentionTriageBar shows only blocked-worker, NEVER install-wowtype or ci-watch-worker
    const triage = screen.getByLabelText('注意力焦点栏');
    expect(triage).toHaveTextContent('blocked-worker');
    expect(triage).not.toHaveTextContent('install-wowtype');
    expect(triage).not.toHaveTextContent('ci-watch-worker');

    // Focus-only filter hides normal WAITING workers while keeping blocked & needs_user workers
    const sidebar = screen.getByLabelText('项目与会话列表');
    fireEvent.click(within(sidebar).getByRole('button', { name: /仅看需我介入/ }));
    expect(within(sidebar).queryByText('install-wowtype')).not.toBeInTheDocument();
    expect(within(sidebar).queryByText('ci-watch-worker')).not.toBeInTheDocument();
    expect(within(sidebar).getByText('blocked-worker')).toBeInTheDocument();
    expect(within(sidebar).getByText('waiting-needs-user')).toBeInTheDocument();

    // WAITING worker reported as running that later hits a live turnsResp permission dialog or needs_user flag
    const runningWaitingWithDialog = makeSession({
      name: 'running-waiting-dialog',
      status: 'running',
      raw_state: 'WAITING',
    });
    const runningWaitingNeedsUser = makeSession({
      name: 'running-waiting-needs-user',
      status: 'running',
      raw_state: 'WAITING',
      needs_user: true,
    });
    expect(
      resolveEffectiveSessionStatus(runningWaitingWithDialog, {
        session: 'running-waiting-dialog',
        engine: 'agy',
        turns: [],
        tui_state: { status: 'waiting_permission', prompt_dialog: null },
      }),
    ).toBe('waiting_permission');
    expect(resolveEffectiveSessionStatus(runningWaitingNeedsUser)).toBe('needs_attention');
    expect(isSessionNeedsFocus(runningWaitingNeedsUser)).toBe(true);

    // WS state.updated event normalizes legacy needs_attention + raw_state=WAITING into running
    act(() => {
      useWorkbenchStore.getState().handleWsEvent('srv-1', {
        type: 'state.updated',
        payload: {
          state: {
            server: {
              server_id: 'srv-1',
              hostname: 'syd-box',
              platform: 'linux',
              version: 'v1',
              home: '/home/dev/.curia',
            },
            sessions: [
              makeSession({ name: 'secretary', role: 'secretary', status: 'idle' }),
              legacyWaitingWorker,
              runningWaitingNeedsUser,
            ],
            decisions: [],
            todos: [],
            reminders: [],
            updated_at: '2026-12-24T00:01:00Z',
          },
        },
      });
    });
    const updatedSessions = useWorkbenchStore.getState().servers['srv-1']?.state?.sessions ?? [];
    expect(updatedSessions.find((s) => s.name === 'ci-watch-worker')?.status).toBe('running');
    expect(
      updatedSessions.find((s) => s.name === 'running-waiting-needs-user')?.status,
    ).toBe('needs_attention');
  });

  it('wraps long URLs in RightInspector To-Dos & Decisions without clipping the complete button and prevents topbar overlap of the first card', async () => {
    render(<App />);
    await screen.findByRole('heading', { name: '并行战线总览' });

    const sid = useWorkbenchStore.getState().selectedServerId;
    const longUrl = 'https://tether.curia.work/oauth/callback/google?scope=openid+email+profile&state=very_long_unbroken_token_1234567890';

    act(() => {
      const cur = useWorkbenchStore.getState().servers[sid];
      useWorkbenchStore.setState({
        servers: {
          ...useWorkbenchStore.getState().servers,
          [sid]: {
            ...cur,
            state: {
              ...cur.state!,
              decisions: [
                {
                  id: 'dec-url',
                  number: 88,
                  status: 'pending',
                  question: `确认回调地址 ${longUrl}`,
                  details: [],
                  options: [
                    { label: 'A', description: `使用 ${longUrl}`, recommended: true },
                  ],
                  worker: 'secretary',
                },
              ],
              todos: [
                {
                  id: 'todo-url',
                  number: 99,
                  text: `把 ${longUrl} 加进 Google Cloud OAuth 授权重定向 URI`,
                  status: 'open',
                  url: longUrl,
                  from_worker: 'secretary',
                },
              ],
            },
          },
        },
      });
    });

    // Expand To-Dos and verify long URL row has wrapping classes and non-shrinking ✓ complete button
    fireEvent.click(screen.getByTestId('inspector-todos-toggle'));
    const todoRow = await screen.findByTestId('inspector-todo-item-99');
    expect(todoRow.className).toContain('inspector-todo-item');
    const todoBody = todoRow.querySelector('.inspector-todo-body');
    const todoText = todoRow.querySelector('.inspector-todo-text');
    const completeBtn = within(todoRow).getByRole('button', { name: '完成待办 #99' });
    expect(todoBody).not.toBeNull();
    expect(todoText).not.toBeNull();
    expect(todoText).toHaveTextContent(longUrl);
    expect(completeBtn.className).toContain('inspector-todo-complete-btn');

    // Decision card question has wrapping class
    const inspector = screen.getByLabelText('工作区概览');
    const decisionQuestion = inspector.querySelector('.decision-question');
    expect(decisionQuestion).not.toBeNull();
    expect(decisionQuestion).toHaveTextContent(longUrl);

    // Switching sessions resets inspector-body scrollTop to 0 so the first card is never clipped
    const inspectorBody = screen.getByTestId('inspector-body');
    inspectorBody.scrollTop = 42;
    const sidebar = screen.getByLabelText('项目与会话列表');
    fireEvent.click(within(sidebar).getByRole('button', { name: /^as-tmux-core\b/ }));
    await waitFor(() => {
      expect(useWorkbenchStore.getState().activeSessionName).toBe('as-tmux-core');
    });
    expect(screen.getByTestId('inspector-body').scrollTop).toBe(0);

    // Verify CSS layout & wrapping invariants in theme.css
    const cssPath = resolve(__dirname, '../src/styles/theme.css');
    const css = readFileSync(cssPath, 'utf8');
    const getRule = (sel: string): string => {
      const escaped = sel.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
      const m = css.match(new RegExp(`${escaped}\\s*\\{([^}]*)\\}`));
      return m ? m[1] : '';
    };

    expect(getRule('.workbench-shell')).toContain('grid-template-rows: minmax(0, 1fr)');
    expect(getRule('.inspector-topbar')).toContain('flex-shrink: 0');
    const bodyRule = getRule('.inspector-body');
    expect(bodyRule).toContain('flex: 1 1 0%');
    expect(bodyRule).toContain('min-height: 0');
    expect(bodyRule).toContain('overflow-y: auto');
    expect(bodyRule).toContain('justify-content: flex-start');
    expect(bodyRule).toContain('padding: 12px');
    expect(bodyRule).not.toContain('justify-content: center');
    expect(getRule('.inspector-section')).toContain('flex-shrink: 0');
    expect(getRule('.inspector-section')).toContain('min-width: 0');

    const todoBodyRule = getRule('.inspector-todo-body');
    expect(todoBodyRule).toContain('min-width: 0');
    expect(todoBodyRule).toContain('overflow-wrap: anywhere');
    expect(todoBodyRule).toContain('word-break: break-word');
    expect(getRule('.inspector-todo-complete-btn')).toContain('flex-shrink: 0');

    const decQRule = getRule('.decision-question');
    expect(decQRule).toContain('min-width: 0');
    expect(decQRule).toContain('overflow-wrap: anywhere');
    expect(decQRule).toContain('word-break: break-word');
  });

  it('renders ## 待答 (doing/asked) and ## 待问 (todo) items consistently in RightInspector and SessionSidebar, including legacy open/text daemon payloads, and prevents secretary hero badge overflow', () => {
    const rawDaemonState = normalizeDaemonState(
      {
        server: {
          server_id: 'srv-queue',
          hostname: 'devbox',
          platform: 'linux',
          version: 'v1',
          home: '/home/dev/.curia',
        },
        sessions: [
          makeSession({
            name: 'secretary',
            role: 'secretary',
            engine: 'agy',
            model: 'gemini-4-neon-high',
            status: 'running',
            summary: '正在等待用户拍板 #162',
          }),
          makeSession({
            name: 'curia',
            role: 'worker',
            engine: 'agy',
            status: 'done',
          }),
        ],
        queue: {
          doing: [
            {
              num: 162,
              worker: 'curia',
              text: '是否发布 1.0 正式版？',
              asked_at: '2026-12-30',
            },
          ],
          todo: [
            {
              num: 163,
              worker: 'curia',
              text: '是否开启夜间自动归档？',
              priority: 'high',
            },
          ],
          later: [{ num: 151, text: '稍后再议' }],
          ideas: [{ num: 150, text: '灵感备忘' }],
          done: [],
        },
        // Simulate legacy Go daemon payload (`status: "open"`, `text` without `question`)
        // to ensure both new and old daemons render cleanly without missing ## 待答 items.
        decisions: [
          {
            id: 'q-162',
            num: 162,
            number: 162,
            section: 'doing',
            worker: 'curia',
            text: '是否发布 1.0 正式版？',
            asked_at: '2026-12-30',
            status: 'open',
          },
          {
            id: 'q-163',
            num: 163,
            number: 163,
            section: 'todo',
            worker: 'curia',
            text: '是否开启夜间自动归档？',
            priority: 'high',
            status: 'open',
          },
        ],
        todos: [],
        reminders: [],
        updated_at: '2026-12-30T15:30:00Z',
      },
      'srv-queue',
    );

    useWorkbenchStore.setState({
      mode: 'live',
      activeServerId: 'srv-queue',
      selectedServerId: 'srv-queue',
      activeSessionName: 'secretary',
      serverOrder: ['srv-queue'],
      rightInspectorOpen: true,
      servers: {
        'srv-queue': {
          profile: { id: 'srv-queue', name: 'local', kind: 'local' },
          connectionStatus: 'connected',
          state: rawDaemonState,
        },
      },
    });

    const { unmount } = render(
      <>
        <SessionSidebar />
        <RightInspector />
      </>,
    );

    // 1. Left sidebar count === Right inspector count === rendered decision cards (2 = 1 待答 + 1 待问)
    const heroCard = screen.getByTestId('secretary-hero-card');
    const sidebarBadge = within(heroCard).getByTestId('secretary-decisions-badge');
    expect(sidebarBadge).toHaveTextContent('2 待拍板');

    const inspectorCount = screen.getByTestId('inspector-decisions-count');
    expect(inspectorCount).toHaveTextContent('2');
    expect(screen.queryByText('暂无待拍板决策。')).not.toBeInTheDocument();

    // 2. #162 (doing / 待答) and #163 (todo / 待问) both render with distinct stage labels
    const card162 = screen.getByTestId('decision-card-162');
    expect(card162).toHaveAttribute('data-decision-stage', 'doing');
    expect(card162).toHaveTextContent('#162');
    expect(card162).toHaveTextContent('是否发布 1.0 正式版？');
    expect(within(card162).getByTestId('decision-stage-badge-162')).toHaveTextContent('待答（已问）');
    expect(within(card162).getByTestId('decision-stage-badge-162')).toHaveAttribute(
      'title',
      '已于 2026-12-30 提问，等待拍板',
    );

    const card163 = screen.getByTestId('decision-card-163');
    expect(card163).toHaveAttribute('data-decision-stage', 'todo');
    expect(card163).toHaveTextContent('#163');
    expect(card163).toHaveTextContent('是否开启夜间自动归档？');
    expect(within(card163).getByTestId('decision-stage-badge-163')).toHaveTextContent('待问');

    // Focus/unresolved check also recognizes daemon `open` / `doing` decisions for worker `curia`
    const curiaSess = rawDaemonState.sessions.find((s) => s.name === 'curia')!;
    expect(isSessionNeedsFocus(curiaSess, undefined, rawDaemonState)).toBe(true);

    // 3. Left sidebar secretary hero card prevents horizontal overflow by placing `N 待拍板`
    // in its own `.secretary-hero-badges` row separate from `.secretary-hero-top` (`• secretary` + `总控` + `运行中`).
    const heroTop = heroCard.querySelector('.secretary-hero-top') as HTMLElement;
    const heroBadgesRow = within(heroCard).getByTestId('secretary-hero-badges');
    const liveStatus = within(heroCard).getByTestId('secretary-live-status');
    expect(heroTop).not.toBeNull();
    expect(heroTop).toHaveTextContent('secretary');
    expect(heroTop).toHaveTextContent('总控');
    expect(heroTop.contains(liveStatus)).toBe(true);
    expect(liveStatus).toHaveTextContent('运行中');
    expect(heroTop.contains(sidebarBadge)).toBe(false);
    expect(heroBadgesRow.contains(sidebarBadge)).toBe(true);

    // 4. Verify queue.doing fallback when `decisions` is empty keeps sidebar & right inspector in sync
    act(() => {
      const cur = useWorkbenchStore.getState().servers['srv-queue'];
      useWorkbenchStore.setState({
        servers: {
          ...useWorkbenchStore.getState().servers,
          'srv-queue': {
            ...cur,
            state: {
              ...cur.state!,
              decisions: [],
              queue: {
                doing: [
                  {
                    num: 162,
                    worker: 'curia',
                    text: '仅存在于 queue.doing 的待答条目',
                    asked_at: '2026-12-30',
                  },
                ],
                todo: [],
                later: [{ num: 151, text: '稍后再议' }],
                ideas: [{ num: 150, text: '灵感备忘' }],
              },
            },
          },
        },
      });
    });

    expect(screen.getByTestId('secretary-decisions-badge')).toHaveTextContent('1 待拍板');
    expect(screen.getByTestId('inspector-decisions-count')).toHaveTextContent('1');
    expect(screen.getByTestId('decision-card-162')).toHaveTextContent(
      '仅存在于 queue.doing 的待答条目',
    );
    expect(screen.getByTestId('decision-stage-badge-162')).toHaveTextContent('待答（已问）');

    // 5. Verify theme.css anti-overflow invariants on secretary hero card & badge rows
    const cssPath = resolve(__dirname, '../src/styles/theme.css');
    const css = readFileSync(cssPath, 'utf8');
    const getRule = (sel: string): string => {
      const escaped = sel.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
      const m = css.match(new RegExp(`${escaped}\\s*\\{([^}]*)\\}`));
      return m ? m[1] : '';
    };

    const heroCardRule = getRule('.secretary-hero-card');
    expect(heroCardRule).toContain('box-sizing: border-box');
    expect(heroCardRule).toContain('max-width: 100%');
    expect(heroCardRule).toContain('min-width: 0');
    expect(heroCardRule).toContain('overflow: hidden');

    const heroTopRule = getRule('.secretary-hero-top');
    expect(heroTopRule).toContain('flex-wrap: wrap');
    expect(heroTopRule).toContain('max-width: 100%');
    expect(heroTopRule).toContain('min-width: 0');

    const heroBadgesRule = getRule('.secretary-hero-badges');
    expect(heroBadgesRule).toContain('flex-wrap: wrap');
    expect(heroBadgesRule).toContain('max-width: 100%');
    expect(heroBadgesRule).toContain('min-width: 0');

    const heroTopNameRule = getRule('.secretary-hero-top .session-name');
    expect(heroTopNameRule).toContain('min-width: 0');
    expect(heroTopNameRule).toContain('overflow: hidden');

    unmount();
  });
});
