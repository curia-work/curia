import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  PluginSidebarWidgets,
  PluginStatusbarWidgets,
  usePluginWidgetsStore,
} from '../src/components/PluginWidgets';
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
});
