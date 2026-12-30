import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../src/App';
import { MainWorkspace } from '../src/components/MainWorkspace';
import {
  PluginSidebarWidgets,
  PluginStatusbarWidgets,
  usePluginWidgetsStore,
} from '../src/components/PluginWidgets';
import { useI18nStore } from '../src/i18n';
import { useWorkbenchStore } from '../src/store/workbenchStore';
import type { PluginWidgetEntry } from '../src/types/protocol';

const SAMPLE_HOST_WIDGET: PluginWidgetEntry = {
  plugin: 'host-load',
  plugin_version: '1.1.0',
  id: 'remote-hosts',
  title: 'Remote Hosts',
  slots: ['sidebar', 'statusbar'],
  refresh_seconds: 60,
  timeout_ms: 10000,
  loading: false,
  stale: false,
  updated_at: '2026-12-30T07:10:00Z',
  data: {
    title: 'Remote Hosts',
    subtitle: '1/2 online',
    status: 'warn',
    badge: '1/2 online',
    summary: 'dev-box 12.5% · 25%',
    statusbar: {
      text: 'dev-box 12.5% · 25%',
      status: 'warn',
      tooltip: 'dev-box: CPU 12.5%, Mem 25% · down-node: OFFLINE',
    },
    items: [
      {
        id: 'dev-box',
        title: 'dev-box',
        subtitle: 'up 7d 12h',
        status: 'ok',
        badge: 'ONLINE',
        metrics: [
          { label: 'Load', value: '0.35 / 0.28 / 0.21', status: 'ok' },
          { label: 'CPU', value: '4c 12.5%', percent: 12.5, status: 'ok' },
          { label: 'Mem', value: '4.0G / 16.0G', percent: 25, status: 'ok' },
          { label: 'Disk', value: '25G / 100G', percent: 25, status: 'ok' },
        ],
      },
      {
        id: 'down-node',
        title: 'down-node',
        status: 'offline',
        badge: 'OFFLINE',
        error: 'Connection timed out',
      },
    ],
  },
};

describe('Declarative Plugin UI Widgets (Sidebar + Statusbar)', () => {
  beforeEach(() => {
    usePluginWidgetsStore.getState().resetPluginWidgets();
    useWorkbenchStore.setState({
      mode: 'live',
      activeServerId: 'local',
      selectedServerId: 'local',
      serverOrder: ['local'],
      rightInspectorOpen: true,
      servers: {
        local: {
          profile: {
            id: 'local',
            name: 'Local Daemon',
            kind: 'local',
            url: 'http://127.0.0.1:17830',
            token: 'test-token',
          },
          connectionStatus: 'connected',
        },
      },
    });
  });

  afterEach(() => {
    usePluginWidgetsStore.getState().resetPluginWidgets();
    useI18nStore.getState().resetI18nState();
    delete window.desktopBridge;
    vi.restoreAllMocks();
  });

  it('renders zero DOM placeholders when no plugin widgets are installed', () => {
    const { container: sidebarContainer } = render(<PluginSidebarWidgets />);
    const { container: statusbarContainer } = render(<PluginStatusbarWidgets />);
    expect(sidebarContainer.innerHTML).toBe('');
    expect(statusbarContainer.innerHTML).toBe('');
  });

  it('renders declarative sidebar cards, progress bars, offline hosts, and escapes HTML as plain text', () => {
    const xssProbe: PluginWidgetEntry = {
      ...SAMPLE_HOST_WIDGET,
      data: {
        ...SAMPLE_HOST_WIDGET.data!,
        subtitle: '<img src=x onerror=alert(1)>',
      },
    };
    usePluginWidgetsStore.getState().setWidgetsForServer('local', [xssProbe]);

    const { container } = render(<PluginSidebarWidgets />);
    expect(screen.getByTestId('plugin-widget-sidebar-host-load-remote-hosts')).toBeInTheDocument();
    expect(screen.getByTestId('plugin-widget-item-dev-box')).toBeInTheDocument();
    expect(screen.getByTestId('plugin-widget-item-down-node')).toBeInTheDocument();
    expect(screen.getByText('ONLINE')).toBeInTheDocument();
    expect(screen.getByText('OFFLINE')).toBeInTheDocument();
    expect(screen.getByText('Connection timed out')).toBeInTheDocument();
    expect(screen.getAllByRole('progressbar')).toHaveLength(3);

    // Pure declarative rendering: HTML strings appear as inert text, never injected as DOM nodes.
    expect(container.querySelector('img')).toBeNull();
    expect(screen.getByText('<img src=x onerror=alert(1)>')).toBeInTheDocument();
  });

  it('renders statusbar pill, opens detail popover on click, triggers manual refresh, and closes on Escape', async () => {
    const refreshSpy = vi
      .spyOn(usePluginWidgetsStore.getState(), 'refreshWidget')
      .mockResolvedValue();

    usePluginWidgetsStore.getState().setWidgetsForServer('local', [SAMPLE_HOST_WIDGET]);

    render(<PluginStatusbarWidgets />);
    const pill = screen.getByTestId('plugin-widget-statusbar-host-load-remote-hosts');
    expect(pill).toHaveTextContent('dev-box 12.5% · 25%');

    fireEvent.click(pill);
    expect(
      screen.getByTestId('plugin-widget-popover-host-load-remote-hosts'),
    ).toBeInTheDocument();

    const refreshBtn = screen.getByTestId('plugin-widget-refresh-host-load-remote-hosts');
    fireEvent.click(refreshBtn);
    await waitFor(() => {
      expect(refreshSpy).toHaveBeenCalledWith('local', 'host-load', 'remote-hosts');
    });

    act(() => {
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    });
    expect(
      screen.queryByTestId('plugin-widget-popover-host-load-remote-hosts'),
    ).not.toBeInTheDocument();
  });

  it('keeps right inspector expand button and avoids duplicate Web mode more menu for inspector-empty worker when sidebar plugin widget exists', () => {
    // Non-Electron Web mode (no window.desktopBridge)
    delete window.desktopBridge;
    useI18nStore.getState().setLocale('en');

    // Worker session with NO worker inspector details (no goal/steps/timeline/subtasks/meta)
    useWorkbenchStore.setState({
      mode: 'live',
      activeServerId: 'local',
      selectedServerId: 'local',
      activeSessionName: 'worker-empty',
      serverOrder: ['local'],
      leftSidebarOpen: true,
      rightInspectorOpen: false,
      navStack: [{ serverId: 'local', sessionName: 'worker-empty' }],
      inspectorCache: {},
      turnsCache: {},
      servers: {
        local: {
          profile: {
            id: 'local',
            name: 'Local Daemon',
            kind: 'local',
            url: 'http://127.0.0.1:17830',
            token: 'test-token',
          },
          connectionStatus: 'connected',
          state: {
            server: { host: 'local', pid: 1 },
            sessions: [
              {
                name: 'worker-empty',
                role: 'worker',
                engine: 'claude',
                status: 'running',
                dir: '/tmp/repo',
                repo_name: 'curia',
              },
            ],
            reports: [],
            pending_decisions: [],
            reminders: [],
          } as never,
        },
      },
    });

    // 1. Without sidebar plugin widgets, expand button is hidden for inspector-empty worker.
    const { rerender, unmount } = render(<MainWorkspace />);
    expect(screen.queryByRole('button', { name: 'Expand right inspector' })).not.toBeInTheDocument();

    // 2. With a sidebar plugin widget and rightInspectorOpen=false, expand button MUST appear
    //    and clicking it re-opens the right inspector.
    act(() => {
      usePluginWidgetsStore.getState().setWidgetsForServer('local', [SAMPLE_HOST_WIDGET]);
    });
    rerender(<MainWorkspace />);
    const expandBtn = screen.getByRole('button', { name: 'Expand right inspector' });
    expect(expandBtn).toBeInTheDocument();
    fireEvent.click(expandBtn);
    expect(useWorkbenchStore.getState().rightInspectorOpen).toBe(true);
    unmount();

    // 3. In Web mode with rightInspectorOpen=true and sidebar plugin widget present,
    //    App renders RightInspector (which hosts the "⋮" menu) and MainWorkspace must NOT
    //    render a duplicate "⋮" SessionMoreMenu button.
    vi.spyOn(useWorkbenchStore.getState(), 'bootstrap').mockResolvedValue();
    render(<App />);
    expect(screen.getByTestId('plugin-widget-sidebar-host-load-remote-hosts')).toBeInTheDocument();
    expect(screen.getAllByRole('button', { name: 'More & Settings' })).toHaveLength(1);

    // 4. Collapsing the right inspector in Web mode moves the single "⋮" menu back to
    //    MainWorkspace and reveals the expand button so the user can reopen the plugin sidebar.
    act(() => {
      useWorkbenchStore.getState().toggleRightInspector();
    });
    expect(
      screen.queryByTestId('plugin-widget-sidebar-host-load-remote-hosts'),
    ).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Expand right inspector' })).toBeInTheDocument();
    expect(screen.getAllByRole('button', { name: 'More & Settings' })).toHaveLength(1);
  });
});
