import React, { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { create } from 'zustand';
import { useShallow } from 'zustand/react/shallow';
import {
  AlertTriangle,
  PanelRightOpen,
  Puzzle,
  RefreshCw,
  X,
} from 'lucide-react';
import { useI18n } from '../i18n';
import { getDaemonClient, useWorkbenchStore } from '../store/workbenchStore';
import type {
  PluginWidgetEntry,
  PluginWidgetItem,
  PluginWidgetMetric,
  PluginWidgetStatus,
} from '../types/protocol';

const EMPTY_WIDGETS: PluginWidgetEntry[] = [];
const MIN_POLL_SECONDS = 15;
const EMPTY_POLL_MS = 5 * 60 * 1000;
const LOADING_FOLLOWUP_MS = 1500;

export function pluginWidgetKey(plugin: string, widgetId: string): string {
  return `${plugin}:${widgetId}`;
}

interface PluginWidgetsStoreState {
  widgetsByServer: Record<string, PluginWidgetEntry[]>;
  refreshingKeys: Record<string, boolean>;
  fetchWidgets: (serverId: string, opts?: { refresh?: boolean }) => Promise<void>;
  refreshWidget: (serverId: string, plugin: string, widgetId: string) => Promise<void>;
  setWidgetsForServer: (serverId: string, widgets: PluginWidgetEntry[]) => void;
  resetPluginWidgets: () => void;
}

export const usePluginWidgetsStore = create<PluginWidgetsStoreState>((set) => ({
  widgetsByServer: {},
  refreshingKeys: {},

  setWidgetsForServer(serverId, widgets) {
    if (!serverId) return;
    set((s) => ({
      widgetsByServer: {
        ...s.widgetsByServer,
        [serverId]: widgets,
      },
    }));
  },

  async fetchWidgets(serverId, opts) {
    if (!serverId) return;
    const client = getDaemonClient(serverId);
    if (!client || typeof client.getPluginWidgets !== 'function') {
      return;
    }
    try {
      const resp = await client.getPluginWidgets(opts);
      if (resp && Array.isArray(resp.widgets)) {
        set((s) => ({
          widgetsByServer: {
            ...s.widgetsByServer,
            [serverId]: resp.widgets,
          },
        }));
      }
    } catch {
      // Silently tolerate older daemons or transient offline periods.
    }
  },

  async refreshWidget(serverId, plugin, widgetId) {
    if (!serverId || !plugin || !widgetId) return;
    const client = getDaemonClient(serverId);
    if (!client || typeof client.refreshPluginWidget !== 'function') {
      return;
    }
    const key = `${serverId}::${pluginWidgetKey(plugin, widgetId)}`;
    set((s) => ({
      refreshingKeys: { ...s.refreshingKeys, [key]: true },
    }));
    try {
      const resp = await client.refreshPluginWidget(plugin, widgetId);
      if (resp?.widget) {
        const updated = resp.widget;
        set((s) => {
          const cur = s.widgetsByServer[serverId] ?? [];
          let found = false;
          const next = cur.map((w) => {
            if (w.plugin === updated.plugin && w.id === updated.id) {
              found = true;
              return updated;
            }
            return w;
          });
          if (!found) next.push(updated);
          return {
            widgetsByServer: {
              ...s.widgetsByServer,
              [serverId]: next,
            },
          };
        });
      }
    } catch {
      // Keep last known widget snapshot intact.
    } finally {
      set((s) => {
        const next = { ...s.refreshingKeys };
        delete next[key];
        return { refreshingKeys: next };
      });
    }
  },

  resetPluginWidgets() {
    set({ widgetsByServer: {}, refreshingKeys: {} });
  },
}));

/**
 * Called by workbenchStore.handleWsEvent when the daemon broadcasts
 * `plugin.widgets.updated` so connected UIs update immediately.
 */
export function notifyPluginWidgetsUpdated(serverId: string): void {
  if (!serverId) return;
  void usePluginWidgetsStore.getState().fetchWidgets(serverId);
}

function resolveActiveServerId(state: {
  activeServerId: string;
  selectedServerId: string;
  serverOrder: string[];
}): string {
  return (
    (state.activeServerId && state.activeServerId !== 'all' ? state.activeServerId : '') ||
    state.selectedServerId ||
    state.serverOrder[0] ||
    ''
  );
}

export function useHasSidebarPluginWidgets(): boolean {
  const serverId = useWorkbenchStore(resolveActiveServerId);
  return usePluginWidgetsStore((s) => {
    const list = serverId ? s.widgetsByServer[serverId] : undefined;
    if (!list || list.length === 0) return false;
    return list.some((w) => Array.isArray(w.slots) && w.slots.includes('sidebar'));
  });
}

function normalizeStatusClass(status?: PluginWidgetStatus | string): string {
  switch ((status || '').toLowerCase()) {
    case 'ok':
      return 'ok';
    case 'warn':
      return 'warn';
    case 'error':
      return 'error';
    case 'offline':
      return 'offline';
    case 'info':
      return 'info';
    default:
      return 'unknown';
  }
}

function formatWidgetUpdatedTime(iso?: string): string {
  if (!iso) return '';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' });
}

function clampPct(pct?: number | null): number | null {
  if (typeof pct !== 'number' || !Number.isFinite(pct)) return null;
  return Math.max(0, Math.min(100, pct));
}

function getStatusbarLabel(w: PluginWidgetEntry): string {
  const sbText = w.data?.statusbar?.text?.trim();
  if (sbText) return sbText;
  const summary = w.data?.summary?.trim();
  if (summary) return summary;
  const badge = w.data?.badge?.trim();
  if (badge) return `${w.data?.title || w.title} ${badge}`;
  return w.data?.title || w.title;
}

function getStatusbarStatus(w: PluginWidgetEntry): string {
  if (w.circuit_open || w.error) return 'error';
  return normalizeStatusClass(w.data?.statusbar?.status || w.data?.status);
}

/**
 * Coordinates demand-driven polling of `/api/plugins/widgets` for the active
 * connected daemon. Mounted once inside BottomStatusBar.
 */
export function usePluginWidgetsSync(): void {
  const { mode, serverId, connected } = useWorkbenchStore(
    useShallow((s) => {
      const sid = resolveActiveServerId(s);
      const entry = sid ? s.servers[sid] : undefined;
      return {
        mode: s.mode,
        serverId: sid,
        connected: entry?.connectionStatus === 'connected',
      };
    }),
  );
  const widgets = usePluginWidgetsStore(
    (s) => (serverId ? s.widgetsByServer[serverId] : undefined) ?? EMPTY_WIDGETS,
  );
  const fetchWidgets = usePluginWidgetsStore((s) => s.fetchWidgets);

  // Initial fetch when connected or switching servers.
  useEffect(() => {
    if (mode === 'demo' || !serverId || !connected) return;
    void fetchWidgets(serverId);
  }, [mode, serverId, connected, fetchWidgets]);

  // Low-frequency refresh loop respecting widget refresh_seconds & tab visibility.
  useEffect(() => {
    if (mode === 'demo' || !serverId || !connected) return;

    const anyLoading = widgets.some((w) => w.loading);
    const intervalMs = anyLoading
      ? LOADING_FOLLOWUP_MS
      : widgets.length === 0
        ? EMPTY_POLL_MS
        : Math.max(
            MIN_POLL_SECONDS,
            Math.min(
              ...widgets.map((w) =>
                typeof w.refresh_seconds === 'number' && w.refresh_seconds >= MIN_POLL_SECONDS
                  ? w.refresh_seconds
                  : 60,
              ),
            ),
          ) * 1000;

    const timer = window.setInterval(() => {
      if (typeof document !== 'undefined' && document.visibilityState === 'hidden') {
        return;
      }
      void fetchWidgets(serverId);
    }, intervalMs);

    return () => {
      window.clearInterval(timer);
    };
  }, [mode, serverId, connected, widgets, fetchWidgets]);
}

// ---------------------------------------------------------------------------
// Pure Declarative Widget Body Renderer (Zero HTML / Zero JS execution)
// ---------------------------------------------------------------------------

const MetricRow: React.FC<{ metric: PluginWidgetMetric }> = React.memo(({ metric }) => {
  const pct = clampPct(metric.percent);
  const statusClass = normalizeStatusClass(metric.status);
  return (
    <div className="plugin-widget-metric">
      <div className="plugin-widget-metric-top">
        <span className="plugin-widget-metric-label">{metric.label}</span>
        <span className={`plugin-widget-metric-value mono status-${statusClass}`}>
          {metric.value}
        </span>
      </div>
      {pct !== null && (
        <div
          className="plugin-widget-bar-track"
          role="progressbar"
          aria-label={metric.label}
          aria-valuenow={Math.round(pct)}
          aria-valuemin={0}
          aria-valuemax={100}
        >
          <div
            className={`plugin-widget-bar-fill status-${statusClass}`}
            style={{ width: `${pct}%` }}
          />
        </div>
      )}
    </div>
  );
});
MetricRow.displayName = 'MetricRow';

const WidgetItemCard: React.FC<{ item: PluginWidgetItem }> = React.memo(({ item }) => {
  const statusClass = normalizeStatusClass(item.status);
  return (
    <div
      className={`plugin-widget-item status-${statusClass}`}
      data-testid={item.id ? `plugin-widget-item-${item.id}` : undefined}
    >
      <div className="plugin-widget-item-header">
        <div className="plugin-widget-item-title-wrap">
          <span
            className={`plugin-widget-dot status-${statusClass}`}
            aria-hidden="true"
          />
          <span className="plugin-widget-item-title mono">{item.title}</span>
          {item.subtitle && (
            <span className="plugin-widget-item-subtitle mono">{item.subtitle}</span>
          )}
        </div>
        {item.badge && (
          <span className={`plugin-widget-badge status-${statusClass}`}>{item.badge}</span>
        )}
      </div>

      {item.error && (
        <div className="plugin-widget-item-error" title={item.error}>
          {item.error}
        </div>
      )}

      {item.metrics && item.metrics.length > 0 && (
        <div className="plugin-widget-metrics-grid">
          {item.metrics.map((m, idx) => (
            <MetricRow key={`${m.label}-${idx}`} metric={m} />
          ))}
        </div>
      )}
    </div>
  );
});
WidgetItemCard.displayName = 'WidgetItemCard';

interface WidgetCardProps {
  serverId: string;
  widget: PluginWidgetEntry;
  compact?: boolean;
  onFocusSidebar?: () => void;
  onClose?: () => void;
}

const PluginWidgetCard: React.FC<WidgetCardProps> = React.memo(
  ({ serverId, widget, compact = false, onFocusSidebar, onClose }) => {
    const { t } = useI18n();
    const key = `${serverId}::${pluginWidgetKey(widget.plugin, widget.id)}`;
    const isRefreshing = usePluginWidgetsStore((s) => Boolean(s.refreshingKeys[key]));
    const refreshWidget = usePluginWidgetsStore((s) => s.refreshWidget);

    const spinning = isRefreshing || widget.loading;
    const displayTitle = widget.data?.title || widget.title;
    const statusClass = normalizeStatusClass(widget.data?.status);
    const updatedLabel = formatWidgetUpdatedTime(widget.data?.updated_at || widget.updated_at);
    const hasMetrics = Boolean(widget.data?.metrics && widget.data.metrics.length > 0);
    const hasItems = Boolean(widget.data?.items && widget.data.items.length > 0);

    return (
      <div className={`plugin-widget-card${compact ? ' compact' : ''}`}>
        <div className="plugin-widget-header">
          <div className="plugin-widget-title-wrap">
            <Puzzle size={13} className="plugin-widget-icon" aria-hidden="true" />
            <span className="plugin-widget-title">{displayTitle}</span>
            {widget.data?.badge && (
              <span className={`plugin-widget-badge status-${statusClass}`}>
                {widget.data.badge}
              </span>
            )}
          </div>
          <div className="plugin-widget-actions">
            {updatedLabel && (
              <span
                className="plugin-widget-updated mono"
                title={t('plugins.widgetUpdatedAt', { time: updatedLabel })}
              >
                {updatedLabel}
              </span>
            )}
            <button
              type="button"
              className="plugin-widget-icon-btn"
              data-testid={`plugin-widget-refresh-${widget.plugin}-${widget.id}`}
              aria-label={t('plugins.widgetRefreshAria', { title: displayTitle })}
              title={t('plugins.widgetRefreshTitle', { title: displayTitle })}
              disabled={spinning}
              onClick={() => void refreshWidget(serverId, widget.plugin, widget.id)}
            >
              <RefreshCw size={12} className={spinning ? 'spin' : undefined} aria-hidden="true" />
            </button>
            {onFocusSidebar && (
              <button
                type="button"
                className="plugin-widget-icon-btn"
                aria-label={t('plugins.widgetFocusSidebar')}
                title={t('plugins.widgetFocusSidebar')}
                onClick={onFocusSidebar}
              >
                <PanelRightOpen size={12} aria-hidden="true" />
              </button>
            )}
            {onClose && (
              <button
                type="button"
                className="plugin-widget-icon-btn"
                aria-label={t('common.close')}
                title={t('common.close')}
                onClick={onClose}
              >
                <X size={12} aria-hidden="true" />
              </button>
            )}
          </div>
        </div>

        {widget.data?.subtitle && widget.data.subtitle !== widget.data.badge && (
          <div className="plugin-widget-subtitle">{widget.data.subtitle}</div>
        )}

        {widget.circuit_open && (
          <div className="plugin-widget-error-banner" role="status">
            <AlertTriangle size={12} aria-hidden="true" />
            <span>{t('plugins.widgetCircuitOpen')}</span>
          </div>
        )}

        {!widget.circuit_open && (widget.error || widget.data?.error) && (
          <div className="plugin-widget-error-banner" role="status">
            <AlertTriangle size={12} aria-hidden="true" />
            <span>{widget.error || widget.data?.error}</span>
          </div>
        )}

        {hasMetrics && (
          <div className="plugin-widget-metrics-grid">
            {widget.data!.metrics!.map((m, idx) => (
              <MetricRow key={`${m.label}-${idx}`} metric={m} />
            ))}
          </div>
        )}

        {hasItems && (
          <div className="plugin-widget-items">
            {widget.data!.items!.map((item, idx) => (
              <WidgetItemCard key={item.id || `${item.title}-${idx}`} item={item} />
            ))}
          </div>
        )}

        {!hasMetrics && !hasItems && (
          <div className="plugin-widget-empty">
            {spinning
              ? t('plugins.widgetLoading')
              : widget.data?.empty_text || t('plugins.widgetEmpty')}
          </div>
        )}
      </div>
    );
  },
);
PluginWidgetCard.displayName = 'PluginWidgetCard';

// ---------------------------------------------------------------------------
// Slot 1: Sidebar Mount Point (RightInspector)
// ---------------------------------------------------------------------------

export const PluginSidebarWidgets: React.FC = React.memo(() => {
  const serverId = useWorkbenchStore(resolveActiveServerId);
  const widgets = usePluginWidgetsStore(
    (s) => (serverId ? s.widgetsByServer[serverId] : undefined) ?? EMPTY_WIDGETS,
  );

  const sidebarWidgets = useMemo(
    () => widgets.filter((w) => Array.isArray(w.slots) && w.slots.includes('sidebar')),
    [widgets],
  );

  // Zero-widget guarantee: render nothing so default Workbench layout is untouched.
  if (!serverId || sidebarWidgets.length === 0) {
    return null;
  }

  return (
    <>
      {sidebarWidgets.map((w) => (
        <section
          key={pluginWidgetKey(w.plugin, w.id)}
          id={`plugin-widget-sidebar-${w.plugin}-${w.id}`}
          className="inspector-section plugin-widget-section"
          data-testid={`plugin-widget-sidebar-${w.plugin}-${w.id}`}
        >
          <PluginWidgetCard serverId={serverId} widget={w} />
        </section>
      ))}
    </>
  );
});
PluginSidebarWidgets.displayName = 'PluginSidebarWidgets';

// ---------------------------------------------------------------------------
// Slot 2: Statusbar Mount Point (BottomStatusBar)
// ---------------------------------------------------------------------------

export const PluginStatusbarWidgets: React.FC<{
  footerRef?: React.RefObject<HTMLElement | null>;
}> = React.memo(({ footerRef }) => {
  usePluginWidgetsSync();

  const { t } = useI18n();
  const { serverId, settingsModalOpen, memoryInsightsOpen, rightInspectorOpen, toggleRightInspector } =
    useWorkbenchStore(
      useShallow((s) => ({
        serverId: resolveActiveServerId(s),
        settingsModalOpen: s.settingsModalOpen,
        memoryInsightsOpen: s.memoryInsightsOpen,
        rightInspectorOpen: s.rightInspectorOpen,
        toggleRightInspector: s.toggleRightInspector,
      })),
    );
  const widgets = usePluginWidgetsStore(
    (s) => (serverId ? s.widgetsByServer[serverId] : undefined) ?? EMPTY_WIDGETS,
  );

  const statusbarWidgets = useMemo(
    () => widgets.filter((w) => Array.isArray(w.slots) && w.slots.includes('statusbar')),
    [widgets],
  );

  const [openKey, setOpenKey] = useState<string | null>(null);
  const [popoverLeft, setPopoverLeft] = useState<number | null>(null);
  const triggerRefs = useRef<Record<string, HTMLButtonElement | null>>({});
  const popoverRef = useRef<HTMLDivElement | null>(null);

  const activeWidget = useMemo(
    () => statusbarWidgets.find((w) => pluginWidgetKey(w.plugin, w.id) === openKey) ?? null,
    [statusbarWidgets, openKey],
  );

  const closePopover = useCallback(
    (restoreFocus = false) => {
      const prevKey = openKey;
      setOpenKey(null);
      if (restoreFocus && prevKey) {
        triggerRefs.current[prevKey]?.focus();
      }
    },
    [openKey],
  );

  useEffect(() => {
    if (!activeWidget || settingsModalOpen || memoryInsightsOpen) {
      setOpenKey(null);
    }
  }, [activeWidget, settingsModalOpen, memoryInsightsOpen]);

  useEffect(() => {
    if (!openKey) return;

    const onPointerDown = (e: MouseEvent) => {
      const target = e.target as Node | null;
      if (!target) return;
      if (
        popoverRef.current?.contains(target) ||
        triggerRefs.current[openKey]?.contains(target)
      ) {
        return;
      }
      setOpenKey(null);
    };

    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key !== 'Escape' || e.defaultPrevented) return;
      if (
        typeof document !== 'undefined' &&
        document.querySelector('[aria-modal="true"]')
      ) {
        return;
      }
      e.preventDefault();
      e.stopPropagation();
      closePopover(true);
    };

    document.addEventListener('mousedown', onPointerDown);
    window.addEventListener('keydown', onKeyDown, true);
    return () => {
      document.removeEventListener('mousedown', onPointerDown);
      window.removeEventListener('keydown', onKeyDown, true);
    };
  }, [openKey, closePopover]);

  const updatePopoverPosition = useCallback(() => {
    if (!openKey) return;
    const footerEl = footerRef?.current;
    const triggerEl = triggerRefs.current[openKey];
    const popEl = popoverRef.current;
    if (!footerEl || !triggerEl) return;
    const footerRect = footerEl.getBoundingClientRect();
    const triggerRect = triggerEl.getBoundingClientRect();
    if (footerRect.width <= 0 || triggerRect.width <= 0) return;

    const edgePad = 8;
    const popWidth =
      popEl && popEl.getBoundingClientRect().width > 0
        ? popEl.getBoundingClientRect().width
        : Math.min(340, Math.max(220, footerRect.width - edgePad * 2));
    const triggerCenter = triggerRect.left - footerRect.left + triggerRect.width / 2;
    const maxLeft = Math.max(edgePad, footerRect.width - popWidth - edgePad);
    const clampedLeft = Math.max(
      edgePad,
      Math.min(Math.round(triggerCenter - popWidth / 2), maxLeft),
    );
    setPopoverLeft(clampedLeft);
  }, [openKey, footerRef]);

  useLayoutEffect(() => {
    if (!openKey) {
      setPopoverLeft(null);
      return;
    }
    updatePopoverPosition();
    window.addEventListener('resize', updatePopoverPosition);
    return () => {
      window.removeEventListener('resize', updatePopoverPosition);
    };
  }, [openKey, updatePopoverPosition]);

  // Zero-widget guarantee: render nothing when no statusbar widgets are present.
  if (!serverId || statusbarWidgets.length === 0) {
    return null;
  }

  return (
    <>
      {statusbarWidgets.map((w) => {
        const key = pluginWidgetKey(w.plugin, w.id);
        const isOpen = openKey === key;
        const statusClass = getStatusbarStatus(w);
        const label = getStatusbarLabel(w);
        const tooltip = w.data?.statusbar?.tooltip || `${w.data?.title || w.title}: ${label}`;
        return (
          <button
            key={key}
            ref={(el) => {
              triggerRefs.current[key] = el;
            }}
            type="button"
            className={`statusbar-item mono statusbar-clickable plugin-statusbar-pill status-${statusClass}${
              isOpen ? ' active' : ''
            }`}
            data-testid={`plugin-widget-statusbar-${w.plugin}-${w.id}`}
            aria-label={t('plugins.widgetStatusbarAria', { title: w.data?.title || w.title })}
            aria-expanded={isOpen}
            aria-haspopup="dialog"
            title={tooltip}
            onClick={() => setOpenKey((cur) => (cur === key ? null : key))}
          >
            <span
              className={`plugin-widget-dot status-${statusClass}`}
              aria-hidden="true"
            />
            <span className="plugin-statusbar-text">{label}</span>
          </button>
        );
      })}

      {activeWidget && (
        <div
          ref={popoverRef}
          role="dialog"
          aria-label={activeWidget.data?.title || activeWidget.title}
          className="plugin-widget-popover"
          data-testid={`plugin-widget-popover-${activeWidget.plugin}-${activeWidget.id}`}
          style={popoverLeft != null ? { left: `${popoverLeft}px` } : undefined}
        >
          <PluginWidgetCard
            serverId={serverId}
            widget={activeWidget}
            compact
            onFocusSidebar={
              activeWidget.slots.includes('sidebar')
                ? () => {
                    if (!rightInspectorOpen) {
                      toggleRightInspector();
                    }
                    setOpenKey(null);
                    window.requestAnimationFrame(() => {
                      const el = document.getElementById(
                        `plugin-widget-sidebar-${activeWidget.plugin}-${activeWidget.id}`,
                      );
                      el?.scrollIntoView?.({ behavior: 'smooth', block: 'nearest' });
                    });
                  }
                : undefined
            }
            onClose={() => closePopover(true)}
          />
        </div>
      )}
    </>
  );
});
PluginStatusbarWidgets.displayName = 'PluginStatusbarWidgets';
