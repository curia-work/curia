import fs from 'node:fs';
import path from 'node:path';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../src/App';
import { useI18nStore } from '../src/i18n';
import { useReviewStore } from '../src/review/reviewStore';
import { useWorkbenchStore } from '../src/store/workbenchStore';

describe('BottomStatusBar Single-Secretary Minimalist UX', () => {
  beforeEach(() => {
    localStorage.clear();
    useI18nStore.getState().resetI18nState();
    useReviewStore.getState().resetAll();
    delete window.desktopBridge;
    useWorkbenchStore.setState({
      settingsModalOpen: false,
      settingsTab: 'appearance',
      leftSidebarOpen: true,
      rightInspectorOpen: true,
      outlineOpen: true,
      focusOnly: false,
      memoryInsightsOpen: false,
      simModalOpen: false,
      addServerModalOpen: false,
      terminalMode: 'closed',
      preferredTerminalMode: 'bottom',
      themePreference: 'dark',
      theme: 'dark',
    });
  });

  afterEach(() => {
    vi.restoreAllMocks();
    delete window.desktopBridge;
  });

  it('removes ServerRail and statusbar multi-server popover, keeping full-width BottomStatusBar fixed at the bottom of app-frame', async () => {
    const { container } = render(<App />);

    await screen.findByRole('heading', { name: '并行战线总览' });

    // Neither ServerRail nor multi-server switcher popover exists anywhere in the DOM
    expect(container.querySelector('.server-rail')).toBeNull();
    expect(screen.queryByTestId('statusbar-server-trigger')).not.toBeInTheDocument();
    expect(screen.queryByTestId('statusbar-server-popover')).not.toBeInTheDocument();
    expect(screen.queryByLabelText('显示极左服务器图标栏 (Server Rail)')).not.toBeInTheDocument();

    const shell = container.querySelector('.workbench-shell') as HTMLElement;
    expect(shell).not.toBeNull();
    expect(shell.style.gridTemplateColumns).toBe('264px minmax(0, 1fr) 316px');

    const appFrame = container.querySelector('.app-frame') as HTMLElement;
    const statusbar = screen.getByTestId('bottom-statusbar');
    expect(statusbar.tagName).toBe('FOOTER');
    expect(appFrame.lastElementChild).toBe(statusbar);

    // Verify CSS layout & stacking invariants
    const cssPath = path.resolve(__dirname, '../src/styles/theme.css');
    const css = fs.readFileSync(cssPath, 'utf8');
    const getRuleBody = (selector: string): string => {
      const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
      const m = css.match(new RegExp(`${escaped}\\s*\\{([^}]*)\\}`));
      return m ? m[1] : '';
    };

    expect(getRuleBody('.server-rail')).toBe('');
    expect(getRuleBody('.statusbar-server-popover')).toBe('');
    const barRule = getRuleBody('.bottom-statusbar');
    expect(barRule).toContain('height: 24px');
    expect(barRule).toContain('flex-shrink: 0');
    expect(barRule).toContain('z-index: 115');

    const backdropRule = getRuleBody('.modal-backdrop');
    expect(backdropRule).toContain('bottom: 24px');
    const drawerRule = getRuleBody('.drawer-backdrop');
    expect(drawerRule).toContain('top: var(--titlebar-height, 36px)');
    expect(drawerRule).toContain('bottom: 24px');
    const toastRule = getRuleBody('.toast');
    expect(toastRule).toContain('top: calc(var(--titlebar-height, 36px) + 56px)');
    expect(toastRule).toContain('max-width: min(520px, calc(100vw - 32px))');
    expect(toastRule).toContain('overflow-wrap: anywhere');
  });

  it('hides server chrome for local daemon and shows minimal remote indicator for remote SSH secretary that opens Connection settings', async () => {
    render(<App />);
    await screen.findByRole('heading', { name: '并行战线总览' });

    // Demo mode center status items
    expect(screen.getByTestId('statusbar-demo-badge')).toHaveTextContent('离线演示');
    expect(screen.getByTestId('statusbar-workers-status')).toHaveTextContent(/\d+ 运行中/);
    const costGlance = screen.getByTestId('statusbar-cost-glance');
    expect(costGlance).toHaveTextContent(/\d+\.\d{2}/);
    expect(costGlance).toHaveTextContent(/5h \d+%/);
    expect(costGlance).toHaveTextContent(/7d \d+%/);
    expect(screen.getByTestId('statusbar-quota-5h')).toHaveAttribute('data-remaining-pct', '62');
    expect(screen.getByTestId('statusbar-quota-7d')).toHaveAttribute('data-remaining-pct', '76');

    // Local Daemon mode: NO remote badge, NO server switcher, clean single connection status
    useWorkbenchStore.setState({
      mode: 'live',
      serverOrder: ['local'],
      activeServerId: 'local',
      selectedServerId: 'local',
      servers: {
        local: {
          profile: {
            id: 'local',
            name: 'Local Daemon',
            kind: 'local',
            url: 'http://127.0.0.1:17830',
            color: '#22c55e',
          },
          connectionStatus: 'connected',
          state: {
            server: {
              server_id: 'local',
              hostname: 'devbox',
              platform: 'linux',
              version: 'v1',
              home: '/home/dev',
            },
            sessions: [
              {
                name: 'secretary',
                role: 'secretary',
                engine: 'agy',
                status: 'idle',
                dir: '/repo',
              },
              {
                name: 'worker-a',
                role: 'worker',
                engine: 'claude',
                status: 'running',
                dir: '/repo',
              },
            ],
            decisions: [],
            todos: [],
            reminders: [],
            updated_at: '2026-12-24T00:00:00Z',
          },
        },
      },
    });

    await waitFor(() => {
      expect(screen.queryByTestId('statusbar-demo-badge')).not.toBeInTheDocument();
    });
    expect(screen.queryByTestId('statusbar-remote-badge')).not.toBeInTheDocument();
    expect(screen.queryByTestId('topbar-remote-badge')).not.toBeInTheDocument();
    expect(screen.getByTestId('statusbar-conn-status')).toHaveTextContent('已连接');
    expect(screen.getByTestId('statusbar-workers-status')).toHaveTextContent('1 运行中');
    expect(screen.queryByTestId('statusbar-cost-glance')).not.toBeInTheDocument();

    // Remote SSH mode: shows compact remote badge in statusbar & topbar; clicking opens Settings -> Connection
    useWorkbenchStore.setState({
      mode: 'live',
      serverOrder: ['ssh-prod'],
      activeServerId: 'ssh-prod',
      selectedServerId: 'ssh-prod',
      servers: {
        'ssh-prod': {
          profile: {
            id: 'ssh-prod',
            name: 'prod-gpu-01',
            kind: 'ssh',
            ssh: { alias: 'prod-gpu-01', hostName: '10.0.0.9' },
            color: '#3b82f6',
          },
          connectionStatus: 'connected',
          state: {
            server: {
              server_id: 'ssh-prod',
              hostname: 'prod-gpu-01',
              platform: 'linux',
              version: 'v1',
              home: '/home/dev',
            },
            sessions: [
              {
                name: 'secretary',
                role: 'secretary',
                engine: 'agy',
                status: 'idle',
                dir: '/repo',
              },
            ],
            decisions: [],
            todos: [],
            reminders: [],
            updated_at: '2026-12-24T00:00:00Z',
          },
        },
      },
    });

    await waitFor(() => {
      expect(screen.getByTestId('statusbar-remote-badge')).toHaveTextContent('prod-gpu-01');
      expect(screen.getByTestId('topbar-remote-badge')).toHaveTextContent('prod-gpu-01');
    });

    fireEvent.click(screen.getByTestId('statusbar-remote-badge'));
    const dialog = await screen.findByRole('dialog', { name: '设置中心' });
    expect(within(dialog).getByRole('tab', { name: '连接' })).toHaveAttribute(
      'aria-selected',
      'true',
    );
  });

  it('triggers Memory, Theme toggle, and Settings from bottom-right buttons and keeps bottom TerminalDrawer above BottomStatusBar', async () => {
    const { container } = render(<App />);
    await screen.findByRole('heading', { name: '并行战线总览' });

    const statusbar = screen.getByTestId('bottom-statusbar');

    // Theme toggle switches dark <-> light
    const themeBtn = within(statusbar).getByRole('button', { name: '切换主题' });
    expect(document.documentElement.getAttribute('data-theme')).toBe('dark');
    fireEvent.click(themeBtn);
    expect(document.documentElement.getAttribute('data-theme')).toBe('light');
    fireEvent.click(themeBtn);
    expect(document.documentElement.getAttribute('data-theme')).toBe('dark');

    // Memory button toggles drawer open & closed
    const memoryBtn = within(statusbar).getByRole('button', { name: '记忆与洞察' });
    expect(memoryBtn).toHaveAttribute('aria-pressed', 'false');
    fireEvent.click(memoryBtn);
    expect(memoryBtn).toHaveAttribute('aria-pressed', 'true');
    expect(await screen.findByRole('dialog', { name: '记忆与洞察中心' })).toBeInTheDocument();
    fireEvent.click(memoryBtn);
    expect(screen.queryByRole('dialog', { name: '记忆与洞察中心' })).not.toBeInTheDocument();

    // Settings button toggles modal open & closed and has no obsolete ServerRail layout toggle
    const settingsBtn = within(statusbar).getByRole('button', { name: '设置' });
    fireEvent.click(settingsBtn);
    const settingsDialog = await screen.findByRole('dialog', { name: '设置中心' });
    expect(within(settingsDialog).queryByText(/Server Rail/)).not.toBeInTheDocument();
    fireEvent.click(settingsBtn);
    expect(screen.queryByRole('dialog', { name: '设置中心' })).not.toBeInTheDocument();

    // Open Unified Bottom Terminal Drawer via Ctrl+J -> renders inside workbench-shell ABOVE bottom-statusbar
    fireEvent.keyDown(window, { key: 'j', ctrlKey: true });
    await waitFor(() => {
      expect(screen.getByTestId('shell-drawer')).toBeInTheDocument();
      expect(screen.getByTestId('terminal-session-tab')).toHaveAttribute('aria-selected', 'true');
    });
    const shell = container.querySelector('.workbench-shell') as HTMLElement;
    const termDrawer = screen.getByTestId('shell-drawer');
    expect(shell.contains(termDrawer)).toBe(true);
    expect(statusbar.contains(termDrawer)).toBe(false);
    expect(
      shell.compareDocumentPosition(statusbar) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
  });

  it('prevents multi-overlay stacking conflicts between modals, drawers, and command palette', async () => {
    render(<App />);
    await screen.findByRole('heading', { name: '并行战线总览' });

    const statusbar = screen.getByTestId('bottom-statusbar');
    const settingsBtn = within(statusbar).getByRole('button', { name: '设置' });
    const memoryBtn = within(statusbar).getByRole('button', { name: '记忆与洞察' });

    // Settings open -> clicking Memory closes Settings cleanly
    fireEvent.click(settingsBtn);
    expect(await screen.findByRole('dialog', { name: '设置中心' })).toBeInTheDocument();

    fireEvent.click(memoryBtn);
    expect(screen.queryByRole('dialog', { name: '设置中心' })).not.toBeInTheDocument();
    expect(await screen.findByRole('dialog', { name: '记忆与洞察中心' })).toBeInTheDocument();

    // Memory open -> keyboard Ctrl+, closes Memory and opens SettingsModal
    fireEvent.keyDown(window, { key: ',', ctrlKey: true });
    expect(screen.queryByRole('dialog', { name: '记忆与洞察中心' })).not.toBeInTheDocument();
    expect(await screen.findByRole('dialog', { name: '设置中心' })).toBeInTheDocument();

    // SettingsModal open -> keyboard Ctrl+K closes SettingsModal and opens CommandPalette
    fireEvent.keyDown(window, { key: 'k', ctrlKey: true });
    expect(screen.queryByRole('dialog', { name: '设置中心' })).not.toBeInTheDocument();
    const paletteDialog = await screen.findByRole('dialog', { name: '全局快速跳转' });
    fireEvent.keyDown(within(paletteDialog).getByRole('textbox'), { key: 'Escape' });
    expect(screen.queryByRole('dialog', { name: '全局快速跳转' })).not.toBeInTheDocument();

    // AddServerModal closes on Escape
    useWorkbenchStore.getState().setAddServerModalOpen(true);
    expect(await screen.findByRole('dialog', { name: /添加|SSH/i })).toBeInTheDocument();
    fireEvent.keyDown(window, { key: 'Escape' });
    expect(screen.queryByRole('dialog', { name: /添加|SSH/i })).not.toBeInTheDocument();
  });

  it('handles zero-server, connecting, and error tooltip states cleanly without multi-server noise', async () => {
    render(<App />);
    await screen.findByRole('heading', { name: '并行战线总览' });

    // Zero servers -> shows clean clickable "未连接服务器" status
    useWorkbenchStore.setState({
      mode: 'live',
      serverOrder: [],
      activeServerId: '',
      selectedServerId: '',
      servers: {},
    });
    await waitFor(() => {
      expect(screen.getByTestId('statusbar-conn-status')).toHaveTextContent('未连接服务器');
    });
    expect(screen.queryByTestId('statusbar-remote-badge')).not.toBeInTheDocument();

    // Single local server connecting -> amber conn-connecting + "连接中"
    useWorkbenchStore.setState({
      mode: 'live',
      serverOrder: ['local'],
      activeServerId: 'local',
      selectedServerId: 'local',
      servers: {
        local: {
          profile: {
            id: 'local',
            name: 'Local Daemon',
            kind: 'local',
            url: 'http://127.0.0.1:17830',
            color: '#22c55e',
          },
          connectionStatus: 'connecting',
          state: undefined,
        },
      },
    });
    await waitFor(() => {
      expect(screen.getByTestId('statusbar-conn-status')).toHaveTextContent('连接中');
    });
    expect(screen.getByTestId('statusbar-conn-status').className).toContain('conn-connecting');
    expect(screen.queryByTestId('statusbar-remote-badge')).not.toBeInTheDocument();

    // Single remote server error -> shows remote badge + error tooltip on status
    useWorkbenchStore.setState({
      mode: 'live',
      serverOrder: ['ssh-prod'],
      activeServerId: 'ssh-prod',
      selectedServerId: 'ssh-prod',
      servers: {
        'ssh-prod': {
          profile: {
            id: 'ssh-prod',
            name: 'prod-box',
            kind: 'ssh',
            ssh: { hostName: '10.0.0.9' },
            color: '#4f8cff',
          },
          connectionStatus: 'error',
          error: 'SSH handshake timeout',
          state: undefined,
        },
      },
    });
    await waitFor(() => {
      expect(screen.getByTestId('statusbar-remote-badge')).toHaveTextContent('prod-box');
    });
    const connStatus = screen.getByTestId('statusbar-conn-status');
    expect(connStatus).toHaveTextContent('连接异常');
    expect(connStatus.className).toContain('conn-error');
    expect(connStatus).toHaveAttribute('title', 'SSH handshake timeout');
  });

  it('removes duplicate RightInspector cost/quota card and opens interactive BottomStatusBar QuotaPopover with Escape & outside-click dismissal, 3P windows, and empty-state fallback', async () => {
    render(<App />);
    await screen.findByRole('heading', { name: '并行战线总览' });

    // RightInspector must NOT render the duplicate cost/quota card
    const inspector = screen.getByLabelText('秘书与下钻工作台');
    expect(within(inspector).queryByText(/今日花费 & agy 额度/)).not.toBeInTheDocument();
    expect(screen.queryByTestId('inspector-quota-5h')).not.toBeInTheDocument();
    expect(screen.queryByTestId('inspector-quota-7d')).not.toBeInTheDocument();
    expect(screen.queryByTestId('inspector-today-cache')).not.toBeInTheDocument();

    // Trigger in BottomStatusBar has proper dialog button ARIA attributes
    const trigger = screen.getByTestId('statusbar-cost-glance');
    expect(trigger.tagName).toBe('BUTTON');
    expect(trigger).toHaveAttribute('aria-haspopup', 'dialog');
    expect(trigger).toHaveAttribute('aria-expanded', 'false');
    expect(trigger).toHaveAttribute('aria-label', '查看今日花费与 agy 额度详情');
    expect(screen.queryByTestId('statusbar-quota-popover')).not.toBeInTheDocument();

    // Click trigger -> opens Popover dialog with spend, cache hit, tokens, breakdown, 5h & 7d windows
    fireEvent.click(trigger);
    expect(trigger).toHaveAttribute('aria-expanded', 'true');
    const popover = await screen.findByTestId('statusbar-quota-popover');
    expect(popover).toHaveAttribute('role', 'dialog');
    expect(popover).toHaveAttribute('aria-label', '今日花费 & agy 额度');
    expect(within(popover).getByTestId('quota-popover-spend')).toHaveTextContent('$4.82 / $15');
    expect(within(popover).getByTestId('quota-popover-today-cache')).toHaveTextContent('89%');
    expect(within(popover).getByTestId('quota-popover-today-cache')).toHaveTextContent('8.45M tok');
    expect(within(popover).getByTestId('quota-popover-token-breakdown')).toHaveTextContent('7.09M');
    expect(within(popover).getByTestId('quota-popover-bucket-agy-5h')).toHaveTextContent('剩余 62%');
    expect(within(popover).getByTestId('quota-popover-bucket-agy-5h')).toHaveTextContent('重置 2h 14m');
    expect(within(popover).getByTestId('quota-popover-bucket-agy-7d')).toHaveTextContent('剩余 76%');
    expect(within(popover).getByTestId('quota-popover-bucket-agy-7d')).toHaveTextContent('重置 4d 11h');

    // Escape closes popover and returns focus to trigger
    fireEvent.keyDown(window, { key: 'Escape' });
    expect(screen.queryByTestId('statusbar-quota-popover')).not.toBeInTheDocument();
    expect(trigger).toHaveAttribute('aria-expanded', 'false');
    expect(document.activeElement).toBe(trigger);

    // Reopen and dismiss via outside click
    fireEvent.click(trigger);
    expect(await screen.findByTestId('statusbar-quota-popover')).toBeInTheDocument();
    fireEvent.mouseDown(inspector);
    expect(screen.queryByTestId('statusbar-quota-popover')).not.toBeInTheDocument();
    expect(trigger).toHaveAttribute('aria-expanded', 'false');

    // Seed multi-group buckets (Gemini + 3P third-party models) + stale flag
    const sid = useWorkbenchStore.getState().selectedServerId;
    useWorkbenchStore.setState((s) => ({
      servers: {
        ...s.servers,
        [sid]: {
          ...s.servers[sid],
          state: {
            ...s.servers[sid].state!,
            cost: {
              today_usd: 2.08,
              tokens_today: 5_800_000,
              cache_hit_rate: 94.2,
              quota: {
                engine: 'agy',
                stale: true,
                buckets: [
                  {
                    id: 'gemini-5h',
                    label: '5h',
                    remaining_fraction: 0.98,
                    remaining_pct: 98,
                    reset_time: '2026-12-29T19:00:00Z',
                  },
                  {
                    id: 'gemini-weekly',
                    label: '7d',
                    remaining_fraction: 0.975,
                    remaining_pct: 97.5,
                    reset_time: '2027-01-05T00:00:00Z',
                  },
                  {
                    id: '3p-5h',
                    label: '5h',
                    remaining_fraction: 0.24,
                    remaining_pct: 24,
                    reset_in_seconds: 5400,
                  },
                  {
                    id: '3p-weekly',
                    label: '7d',
                    remaining_fraction: 0.11,
                    remaining_pct: 11,
                    reset_time: '2027-01-04T12:00:00Z',
                  },
                ],
              },
            },
          },
        },
      },
    }));

    fireEvent.click(screen.getByTestId('statusbar-cost-glance'));
    const multiPop = await screen.findByTestId('statusbar-quota-popover');
    expect(within(multiPop).getByTestId('quota-popover-stale-badge')).toHaveTextContent('缓存数据');
    const geminiGroup = within(multiPop).getByTestId('quota-popover-group-gemini');
    expect(geminiGroup).toHaveTextContent('Gemini 模型');
    expect(within(geminiGroup).getByTestId('quota-popover-bucket-gemini-5h')).toHaveTextContent('剩余 98%');
    expect(within(geminiGroup).getByTestId('quota-popover-bucket-gemini-weekly')).toHaveTextContent('剩余 97.5%');

    const thirdPartyGroup = within(multiPop).getByTestId('quota-popover-group-3p');
    expect(thirdPartyGroup).toHaveTextContent('第三方模型 (3P)');
    const p5h = within(thirdPartyGroup).getByTestId('quota-popover-bucket-3p-5h');
    expect(p5h).toHaveAttribute('data-severity', 'warn');
    expect(p5h).toHaveTextContent('剩余 24%');
    expect(p5h).toHaveTextContent('重置 1h 30m');
    const p7d = within(thirdPartyGroup).getByTestId('quota-popover-bucket-3p-weekly');
    expect(p7d).toHaveAttribute('data-severity', 'low');
    expect(p7d).toHaveTextContent('剩余 11%');

    // Verify EN & FR translations inside Popover
    useI18nStore.getState().setLocale('en');
    await waitFor(() => {
      expect(within(multiPop).getByText('3P Models')).toBeInTheDocument();
    });
    expect(within(multiPop).getByText('Gemini Models')).toBeInTheDocument();
    expect(within(multiPop).getByText('Cached')).toBeInTheDocument();

    useI18nStore.getState().setLocale('fr');
    await waitFor(() => {
      expect(within(multiPop).getByText('Modèles tiers (3P)')).toBeInTheDocument();
    });
    expect(within(multiPop).getByText('Modèles Gemini')).toBeInTheDocument();
    useI18nStore.getState().setLocale('zh-CN');

    // Graceful empty state when quota buckets have not been fetched yet (and NaN today_usd guard)
    useWorkbenchStore.setState((s) => ({
      servers: {
        ...s.servers,
        [sid]: {
          ...s.servers[sid],
          state: {
            ...s.servers[sid].state!,
            cost: {
              today_usd: Number.NaN,
              buckets: [],
            },
          },
        },
      },
    }));

    await waitFor(() => {
      expect(screen.getByTestId('quota-popover-empty')).toHaveTextContent('暂未拉取到 agy 额度数据');
    });
    expect(screen.getByTestId('statusbar-quota-popover').textContent).not.toContain('NaN');
    expect(screen.getByTestId('statusbar-cost-spend')).toHaveTextContent('—');

    // Verify Popover positioning & theme CSS invariants
    const cssPath = path.resolve(__dirname, '../src/styles/theme.css');
    const css = fs.readFileSync(cssPath, 'utf8');
    const popMatch = css.match(/\.statusbar-quota-popover\s*\{([^}]*)\}/);
    expect(popMatch).not.toBeNull();
    const popRule = popMatch![1];
    expect(popRule).toContain('position: absolute');
    expect(popRule).toContain('bottom: 100%');
    expect(popRule).toContain('margin-bottom: 6px');
    expect(popRule).toContain('z-index: 140');
    expect(popRule).toContain('max-width: calc(100vw - 16px)');
    expect(popRule).toContain('background: var(--bg-surface)');
  });
});
