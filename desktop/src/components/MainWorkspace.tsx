import React, { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import { useShallow } from 'zustand/react/shallow';
import {
  ArrowLeft,
  FileCode2,
  FileText,
  Globe,
  MessageSquare,
  PanelLeftOpen,
  PanelRightOpen,
} from 'lucide-react';
import { getDesktopBridge } from '../api/bridge';
import { useI18n } from '../i18n';
import {
  buildFallbackSessionContext,
  formatShortServerName,
  getSessionPromptDialog,
  isRemoteServerProfile,
  resolveEffectiveSessionStatus,
  sessionCacheKey,
  useWorkbenchStore,
  type ViewTab,
} from '../store/workbenchStore';
import { handleTitlebarDoubleClick } from '../utils/windowTitlebar';
import {
  buildCacheHitTooltip,
  buildContextTooltip,
  formatMetricPct,
  getCacheHitSeverity,
  getContextSeverity,
} from '../utils/metrics';
import { AskQuestionDialog } from './AskQuestionDialog';
import { AttentionTriageBar } from './AttentionTriageBar';
import { BootstrapStatusOverlay } from './BootstrapStatusOverlay';
import { ComposerBar, formatCompactModelChip } from './ComposerBar';
import { ContextUsagePopover } from './ContextUsagePopover';
import { GitDiffView } from './GitDiffView';
import { PermissionBanner } from './PermissionBanner';
import { useHasSidebarPluginWidgets } from './PluginWidgets';
import { ReportView } from './ReportView';
import {
  hasWorkerInspectorDetails,
  isSecretaryActiveSession,
} from './RightInspector';
import { ReviewDraftTray } from './ReviewDraftTray';
import { SessionMoreMenu } from './SessionMoreMenu';
import { ShellDrawer } from './ShellDrawer';
import { StreamView } from './StreamView';
import type { ReportFileMeta, SessionMetrics, SessionSummary, Turn } from '../types/protocol';

export { formatCompactModelChip };

function isFiniteMetric(v: unknown): v is number {
  return typeof v === 'number' && Number.isFinite(v);
}

export function resolveDisplaySessionMetrics(
  sessionMeta?: SessionSummary,
  liveMetrics?: SessionMetrics | null,
): SessionMetrics {
  const metaNested = sessionMeta?.metrics ?? null;
  const pickMetaNum = (
    topVal: number | null | undefined,
    nestedVal: number | null | undefined,
  ): number | null | undefined =>
    isFiniteMetric(topVal) ? topVal : isFiniteMetric(nestedVal) ? nestedVal : null;

  const metaFlat: SessionMetrics = {
    context_pct: pickMetaNum(sessionMeta?.context_pct, metaNested?.context_pct),
    context_tokens: pickMetaNum(sessionMeta?.context_tokens, metaNested?.context_tokens),
    context_window: pickMetaNum(sessionMeta?.context_window, metaNested?.context_window),
    cache_hit_rate: pickMetaNum(sessionMeta?.cache_hit_rate, metaNested?.cache_hit_rate),
    tokens_total: pickMetaNum(sessionMeta?.tokens_total, metaNested?.tokens_total),
    token_breakdown:
      sessionMeta?.token_breakdown ?? metaNested?.token_breakdown ?? null,
  };

  if (!liveMetrics || typeof liveMetrics !== 'object') {
    return metaFlat;
  }

  const liveTotal = isFiniteMetric(liveMetrics.tokens_total)
    ? liveMetrics.tokens_total
    : null;
  const metaTotal = isFiniteMetric(metaFlat.tokens_total)
    ? metaFlat.tokens_total
    : null;
  const preferLive =
    (liveTotal !== null && (metaTotal === null || liveTotal >= metaTotal)) ||
    (liveTotal === null &&
      isFiniteMetric(liveMetrics.context_pct) &&
      !isFiniteMetric(metaFlat.context_pct));

  const pick = (
    metaVal: number | null | undefined,
    liveVal: number | null | undefined,
  ): number | null => {
    if (preferLive) {
      if (isFiniteMetric(liveVal)) return liveVal;
      if (isFiniteMetric(metaVal)) return metaVal;
      return null;
    }
    if (isFiniteMetric(metaVal)) return metaVal;
    if (isFiniteMetric(liveVal)) return liveVal;
    return null;
  };

  return {
    context_pct: pick(metaFlat.context_pct, liveMetrics.context_pct),
    context_tokens: pick(metaFlat.context_tokens, liveMetrics.context_tokens),
    context_window: pick(metaFlat.context_window, liveMetrics.context_window),
    cache_hit_rate: pick(metaFlat.cache_hit_rate, liveMetrics.cache_hit_rate),
    tokens_total: pick(metaFlat.tokens_total, liveMetrics.tokens_total),
    token_breakdown: preferLive
      ? (liveMetrics.token_breakdown ?? metaFlat.token_breakdown ?? null)
      : (metaFlat.token_breakdown ?? liveMetrics.token_breakdown ?? null),
  };
}

const EMPTY_TURNS: Turn[] = [];
const EMPTY_REPORTS: ReportFileMeta[] = [];
const EMPTY_SESSIONS: SessionSummary[] = [];

export const MainWorkspace: React.FC = React.memo(() => {
  const { t } = useI18n();
  const bridge = getDesktopBridge();
  const isElectron = bridge.hasCustomTitlebar ?? bridge.isElectron;
  const {
    selectedServerId,
    activeSessionName,
    navStack,
    viewTab,
    shellDrawerOpen,
    shellDrawerMaximized,
    leftSidebarOpen,
    rightInspectorOpen,
    serverEntry,
    turnsResp,
    inspector,
    contextPopoverOpen,
    sessionContextCached,
    sessionContextLoading,
    anyModalOverlayOpen,
    popBreadcrumb,
    jumpBreadcrumb,
    setViewTab,
    toggleLeftSidebar,
    toggleRightInspector,
    openSettingsModal,
    sendTuiAction,
    answerDialog,
    setContextPopoverOpen,
    fetchSessionContext,
  } = useWorkbenchStore(
    useShallow((s) => {
      const cacheKey = sessionCacheKey(s.selectedServerId, s.activeSessionName);
      return {
        selectedServerId: s.selectedServerId,
        activeSessionName: s.activeSessionName,
        navStack: s.navStack,
        viewTab: s.viewTab,
        shellDrawerOpen: s.shellDrawerOpen,
        shellDrawerMaximized: s.shellDrawerMaximized,
        leftSidebarOpen: s.leftSidebarOpen,
        rightInspectorOpen: s.rightInspectorOpen,
        serverEntry: s.servers[s.selectedServerId],
        turnsResp: s.turnsCache[cacheKey],
        inspector: s.inspectorCache[cacheKey],
        contextPopoverOpen: s.contextPopoverOpen,
        sessionContextCached: s.sessionContextCache[cacheKey],
        sessionContextLoading: Boolean(s.sessionContextLoading[cacheKey]),
        anyModalOverlayOpen:
          s.memoryInsightsOpen ||
          s.settingsModalOpen ||
          s.commandPaletteOpen ||
          s.addServerModalOpen ||
          s.simModalOpen ||
          s.helpModalOpen ||
          s.spawnModalOpen,
        popBreadcrumb: s.popBreadcrumb,
        jumpBreadcrumb: s.jumpBreadcrumb,
        setViewTab: s.setViewTab,
        toggleLeftSidebar: s.toggleLeftSidebar,
        toggleRightInspector: s.toggleRightInspector,
        openSettingsModal: s.openSettingsModal,
        sendTuiAction: s.sendTuiAction,
        answerDialog: s.answerDialog,
        setContextPopoverOpen: s.setContextPopoverOpen,
        fetchSessionContext: s.fetchSessionContext,
      };
    }),
  );

  const sessionMeta = serverEntry?.state?.sessions.find(
    (s) => s.name === activeSessionName,
  );
  const tui = turnsResp?.tui_state;
  const effectiveSessionStatus = sessionMeta
    ? resolveEffectiveSessionStatus(sessionMeta, turnsResp)
    : undefined;
  const activeDialog = sessionMeta
    ? getSessionPromptDialog(sessionMeta, turnsResp)
    : (tui?.prompt_dialog ?? null);

  const serverSessions = serverEntry?.state?.sessions ?? EMPTY_SESSIONS;
  const isDrilledIn = navStack.length > 1;
  const hasSidebarPluginWidgets = useHasSidebarPluginWidgets();
  const canShowRightInspector =
    hasSidebarPluginWidgets ||
    isSecretaryActiveSession(activeSessionName, sessionMeta) ||
    hasWorkerInspectorDetails(inspector, {
      activeSessionName,
      turnsResp,
      serverSessions,
    });
  const rightInspectorShown = rightInspectorOpen && canShowRightInspector;
  const isRemote = isRemoteServerProfile(serverEntry?.profile);
  const remoteLabel = isRemote
    ? formatShortServerName(serverEntry?.profile.name) ||
      serverEntry?.state?.server.ssh_host_label ||
      serverEntry?.profile.ssh?.alias ||
      serverEntry?.profile.ssh?.hostName ||
      selectedServerId
    : '';

  const tuiCapsuleClass = (() => {
    if (effectiveSessionStatus === 'exited') return 'exited';
    if (effectiveSessionStatus === 'starting') return 'starting';
    if (tui?.status === 'tool_running') return 'tool';
    return tui?.status || 'idle';
  })();
  const showTuiCapsule = tuiCapsuleClass !== 'idle';

  const tuiStatusLabel = (() => {
    if (effectiveSessionStatus === 'exited') return t('status.exited');
    if (effectiveSessionStatus === 'starting') return t('status.starting');
    if (!tui) return t('topbar.tuiIdle');
    if (tui.status === 'waiting_permission') return t('topbar.tuiWaitingPermission');
    if (tui.status === 'thinking') return t('topbar.tuiThinking');
    if (tui.status === 'tool' || tui.status === 'tool_running') return t('topbar.tuiTool');
    if (tui.status === 'streaming') return t('topbar.tuiStreaming');
    if (tui.status === 'error') return t('topbar.tuiError');
    return t('topbar.tuiIdle');
  })();

  const tuiTooltip = (() => {
    if (effectiveSessionStatus === 'exited' || effectiveSessionStatus === 'starting') {
      return tuiStatusLabel;
    }
    const parts: string[] = [tuiStatusLabel];
    if (tui?.active_tool) parts.push(t('topbar.tuiToolDetail', { tool: tui.active_tool }));
    if (tui?.spinner_text) parts.push(tui.spinner_text);
    if (tui?.stream_tokens !== undefined && tui.stream_tokens > 0) {
      parts.push(t('topbar.tuiTokens', { tokens: tui.stream_tokens.toLocaleString() }));
    }
    return parts.join(' · ');
  })();

  const diffCount = inspector?.git_diff?.files?.length ?? 0;
  const reportCount = inspector?.reports?.length ?? 0;
  const activeEngine = sessionMeta?.engine || turnsResp?.engine || 'claude';
  const activeModel = turnsResp?.live_model || sessionMeta?.model || '';

  const sessionDetailsTooltip = [
    remoteLabel,
    sessionMeta?.repo_name,
    activeSessionName,
    activeModel ? `${activeEngine} · ${activeModel}` : activeEngine,
    sessionMeta?.branch ? `branch: ${sessionMeta.branch}` : '',
    sessionMeta?.host ? `--host ${sessionMeta.host}` : '',
  ]
    .filter(Boolean)
    .join(' / ');

  const parentCrumbIdx = navStack.length >= 2 ? navStack.length - 2 : -1;
  const currentCrumbIdx = navStack.length >= 1 ? navStack.length - 1 : -1;
  const parentCrumb = parentCrumbIdx >= 0 ? navStack[parentCrumbIdx] : null;
  const currentCrumb = currentCrumbIdx >= 0 ? navStack[currentCrumbIdx] : null;

  const displayMetrics = resolveDisplaySessionMetrics(
    sessionMeta,
    turnsResp?.live_metrics,
  );
  const hasCtxPct =
    typeof displayMetrics.context_pct === 'number' &&
    Number.isFinite(displayMetrics.context_pct);
  const hasCacheHit =
    typeof displayMetrics.cache_hit_rate === 'number' &&
    Number.isFinite(displayMetrics.cache_hit_rate);
  const ctxSeverity = hasCtxPct
    ? getContextSeverity(displayMetrics.context_pct!)
    : 'normal';
  const cacheSeverity = hasCacheHit
    ? getCacheHitSeverity(displayMetrics.cache_hit_rate!)
    : 'good';
  const ctxTooltip = hasCtxPct ? buildContextTooltip(t, displayMetrics) : '';
  const ctxButtonTitle = ctxTooltip
    ? `${ctxTooltip} · ${t('context.clickToInspect')}`
    : t('context.clickToInspect');
  const cacheTooltip = hasCacheHit ? buildCacheHitTooltip(t, displayMetrics) : '';

  const topbarRef = useRef<HTMLElement | null>(null);
  const ctxTriggerRef = useRef<HTMLButtonElement | null>(null);
  const ctxPopoverRef = useRef<HTMLDivElement | null>(null);
  const [ctxPopoverStyle, setCtxPopoverStyle] = useState<React.CSSProperties | undefined>(
    undefined,
  );

  const closeContextPopover = useCallback(
    (restoreFocus = false) => {
      setContextPopoverOpen(false);
      if (restoreFocus) {
        ctxTriggerRef.current?.focus();
      }
    },
    [setContextPopoverOpen],
  );

  // Close popover when switching server/session or opening a full-screen modal
  useEffect(() => {
    if (anyModalOverlayOpen && contextPopoverOpen) {
      setContextPopoverOpen(false);
    }
  }, [anyModalOverlayOpen, contextPopoverOpen, setContextPopoverOpen]);

  const prevCtxTargetRef = useRef(`${selectedServerId}::${activeSessionName}`);
  useEffect(() => {
    const nextTarget = `${selectedServerId}::${activeSessionName}`;
    if (prevCtxTargetRef.current !== nextTarget) {
      prevCtxTargetRef.current = nextTarget;
      if (contextPopoverOpen) {
        setContextPopoverOpen(false);
      }
    }
  }, [selectedServerId, activeSessionName, contextPopoverOpen, setContextPopoverOpen]);

  // Dismiss popover on outside click or Escape key
  useEffect(() => {
    if (!contextPopoverOpen) return;

    const onPointerDown = (e: MouseEvent) => {
      const target = e.target as Node | null;
      if (!target) return;
      if (
        ctxPopoverRef.current?.contains(target) ||
        ctxTriggerRef.current?.contains(target)
      ) {
        return;
      }
      setContextPopoverOpen(false);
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
      closeContextPopover(true);
    };

    document.addEventListener('mousedown', onPointerDown);
    window.addEventListener('keydown', onKeyDown, true);
    return () => {
      document.removeEventListener('mousedown', onPointerDown);
      window.removeEventListener('keydown', onKeyDown, true);
    };
  }, [contextPopoverOpen, closeContextPopover, setContextPopoverOpen]);

  const updateCtxPopoverPosition = useCallback(() => {
    const anchorEl = ctxTriggerRef.current ?? topbarRef.current;
    if (!anchorEl) return;
    const rect = anchorEl.getBoundingClientRect();
    const vw = typeof window !== 'undefined' ? window.innerWidth : 1200;
    const vh = typeof window !== 'undefined' ? window.innerHeight : 800;
    const edgePad = 10;
    const popEl = ctxPopoverRef.current;
    const popWidth =
      popEl && popEl.getBoundingClientRect().width > 0
        ? popEl.getBoundingClientRect().width
        : Math.min(344, Math.max(240, vw - edgePad * 2));
    const anchorLeft = ctxTriggerRef.current
      ? rect.left
      : rect.left + Math.min(220, rect.width * 0.25);
    const maxLeft = Math.max(edgePad, vw - popWidth - edgePad);
    const clampedLeft = Math.max(edgePad, Math.min(Math.round(anchorLeft), maxLeft));
    const top = Math.max(edgePad, Math.round(rect.bottom + 6));
    const maxHeight = Math.max(180, Math.floor(vh - top - edgePad));
    setCtxPopoverStyle({
      position: 'fixed',
      top: `${top}px`,
      left: `${clampedLeft}px`,
      maxHeight: `${maxHeight}px`,
    });
  }, []);

  useLayoutEffect(() => {
    if (!contextPopoverOpen) {
      setCtxPopoverStyle(undefined);
      return;
    }
    updateCtxPopoverPosition();
    window.addEventListener('resize', updateCtxPopoverPosition);
    window.addEventListener('scroll', updateCtxPopoverPosition, true);
    return () => {
      window.removeEventListener('resize', updateCtxPopoverPosition);
      window.removeEventListener('scroll', updateCtxPopoverPosition, true);
    };
  }, [contextPopoverOpen, updateCtxPopoverPosition, hasCtxPct]);

  const handleToggleContextPopover = useCallback(() => {
    if (contextPopoverOpen) {
      setContextPopoverOpen(false);
      return;
    }
    setContextPopoverOpen(true);
    void fetchSessionContext(selectedServerId, activeSessionName);
  }, [
    contextPopoverOpen,
    setContextPopoverOpen,
    fetchSessionContext,
    selectedServerId,
    activeSessionName,
  ]);

  const handleRefreshContextPopover = useCallback(() => {
    void fetchSessionContext(selectedServerId, activeSessionName);
  }, [fetchSessionContext, selectedServerId, activeSessionName]);

  const resolvedPopoverContextData = useMemo(() => {
    if (sessionContextCached && sessionContextCached.session === activeSessionName) {
      const hasLive =
        isFiniteMetric(displayMetrics.context_pct) ||
        isFiniteMetric(displayMetrics.context_tokens) ||
        isFiniteMetric(displayMetrics.tokens_total);
      const cachedTotal = isFiniteMetric(sessionContextCached.tokens_total)
        ? sessionContextCached.tokens_total
        : null;
      const dispTotal = isFiniteMetric(displayMetrics.tokens_total)
        ? displayMetrics.tokens_total
        : null;
      if (hasLive && dispTotal !== null && (cachedTotal === null || dispTotal > cachedTotal)) {
        const ctxTokens = displayMetrics.context_tokens ?? sessionContextCached.context_tokens ?? null;
        const ctxWindow = displayMetrics.context_window ?? sessionContextCached.context_window ?? null;
        return {
          ...sessionContextCached,
          model: activeModel || sessionContextCached.model || '',
          engine: activeEngine || sessionContextCached.engine || '',
          context_pct: displayMetrics.context_pct ?? sessionContextCached.context_pct ?? null,
          context_tokens: ctxTokens,
          context_window: ctxWindow,
          remaining_tokens:
            isFiniteMetric(ctxTokens) && isFiniteMetric(ctxWindow) && ctxWindow > 0
              ? Math.max(0, ctxWindow - ctxTokens)
              : sessionContextCached.remaining_tokens ?? null,
          cache_hit_rate:
            displayMetrics.cache_hit_rate ?? sessionContextCached.cache_hit_rate ?? null,
          tokens_total: dispTotal,
          token_breakdown:
            displayMetrics.token_breakdown ?? sessionContextCached.token_breakdown ?? null,
          has_data: true,
        };
      }
      return sessionContextCached;
    }
    return buildFallbackSessionContext(
      selectedServerId,
      activeSessionName,
      useWorkbenchStore.getState(),
    );
  }, [
    sessionContextCached,
    activeSessionName,
    selectedServerId,
    displayMetrics,
    activeModel,
    activeEngine,
  ]);

  return (
    <main className="main-workspace" aria-label={t('topbar.workspaceAria')}>
      {/* Slim Modern Single-Row Top Bar (fixed 48px, zero wrap, zero overlap) */}
      <header
        ref={topbarRef}
        className="topbar"
        onDoubleClick={(e) => handleTitlebarDoubleClick(e)}
      >
        <div className="topbar-left">
          {!leftSidebarOpen && (
            <button
              type="button"
              className="btn btn-sm btn-ghost icon-only-btn"
              aria-label={t('sidebar.expandAria')}
              aria-pressed={false}
              title={t('sidebar.expandTitle')}
              onClick={toggleLeftSidebar}
            >
              <PanelLeftOpen size={14} />
            </button>
          )}

          {isDrilledIn && (
            <button
              type="button"
              className="btn btn-sm topbar-back-btn"
              onClick={() => void popBreadcrumb()}
              aria-label={t('common.back')}
              title={t('topbar.backTitle')}
            >
              <ArrowLeft size={13} />
              <span>{t('common.back')}</span>
            </button>
          )}

          {isRemote && remoteLabel && (
            <button
              type="button"
              className="topbar-remote-badge mono"
              data-testid="topbar-remote-badge"
              title={t('topbar.remoteBadgeTitle', { name: remoteLabel })}
              aria-label={t('topbar.remoteBadgeAria', { name: remoteLabel })}
              onClick={() => openSettingsModal('servers')}
            >
              <Globe size={11} aria-hidden="true" />
              <span>{remoteLabel}</span>
            </button>
          )}

          <nav
            className="breadcrumbs"
            aria-label={t('topbar.breadcrumbsAria')}
            title={sessionDetailsTooltip}
          >
            {isDrilledIn && parentCrumb && currentCrumb ? (
              <>
                <button
                  type="button"
                  className="crumb-btn"
                  onClick={() => void jumpBreadcrumb(parentCrumbIdx)}
                >
                  {parentCrumb.sessionName}
                </button>
                <span className="crumb-sep" aria-hidden="true">
                  /
                </span>
                <button
                  type="button"
                  className="crumb-btn current"
                  onClick={() => void jumpBreadcrumb(currentCrumbIdx)}
                >
                  {currentCrumb.sessionName}
                </button>
              </>
            ) : (
              <button
                type="button"
                className="crumb-btn current"
                onClick={() => {
                  if (currentCrumbIdx >= 0) {
                    void jumpBreadcrumb(currentCrumbIdx);
                  }
                }}
              >
                {currentCrumb?.sessionName || activeSessionName}
              </button>
            )}
          </nav>

          {/* Compact single-line status indicator (hidden when idle) */}
          {showTuiCapsule && (
            <div
              className={`tui-capsule ${tuiCapsuleClass}`}
              data-testid="topbar-status-capsule"
              data-status={tuiCapsuleClass}
              title={tuiTooltip}
            >
              <span className="tui-dot" aria-hidden="true" />
              <span>{tuiStatusLabel}</span>
            </div>
          )}

          {(hasCtxPct || hasCacheHit) && (
            <div
              className="topbar-session-metrics"
              data-testid="topbar-session-metrics"
            >
              {hasCtxPct && (
                <button
                  ref={ctxTriggerRef}
                  type="button"
                  className={`topbar-metric-pill topbar-ctx-trigger mono ctx-${ctxSeverity}${
                    contextPopoverOpen ? ' active' : ''
                  }`}
                  data-testid="topbar-ctx-badge"
                  data-severity={ctxSeverity}
                  aria-expanded={contextPopoverOpen}
                  aria-haspopup="dialog"
                  aria-controls={
                    contextPopoverOpen ? 'topbar-context-popover' : undefined
                  }
                  title={ctxButtonTitle}
                  onClick={handleToggleContextPopover}
                >
                  {t('metrics.ctxBadge', {
                    pct: formatMetricPct(displayMetrics.context_pct!),
                  })}
                </button>
              )}
              {hasCacheHit && (
                <span
                  className={`topbar-metric-pill mono cache-${cacheSeverity}`}
                  data-testid="topbar-cache-badge"
                  data-severity={cacheSeverity}
                  title={cacheTooltip}
                >
                  {t('metrics.cacheBadge', {
                    pct: formatMetricPct(displayMetrics.cache_hit_rate!),
                  })}
                </span>
              )}
            </div>
          )}
        </div>

        <div className="topbar-right">
          <div className="view-tabs" role="tablist" aria-label={t('topbar.viewTabsAria')}>
            {(
              [
                ['stream', t('topbar.tabStream'), MessageSquare, null],
                ['report', t('topbar.tabReport'), FileText, reportCount],
                ['diff', t('topbar.tabDiff'), FileCode2, diffCount],
              ] as Array<[ViewTab, string, typeof MessageSquare, number | null]>
            ).map(([tab, label, Icon, count]) => (
              <button
                key={tab}
                type="button"
                role="tab"
                aria-selected={viewTab === tab}
                className={viewTab === tab ? 'active' : ''}
                onClick={() => setViewTab(tab)}
              >
                <Icon size={13} />
                <span>{label}</span>
                {count !== null && count > 0 && (
                  <span className="view-tab-count mono">{count}</span>
                )}
              </button>
            ))}
          </div>

          {canShowRightInspector && !rightInspectorOpen && (
            <button
              type="button"
              className="btn btn-sm btn-ghost icon-only-btn"
              aria-label={t('topbar.rightExpandAria')}
              aria-pressed={false}
              title={t('topbar.rightExpandTitle')}
              onClick={toggleRightInspector}
            >
              <PanelRightOpen size={14} />
            </button>
          )}

          {/* In Web mode (no Electron WindowTitleBar), when RightInspector is hidden,
              MainWorkspace topbar reaches the far right edge of the window so "⋮" sits here. */}
          {!isElectron && !rightInspectorShown && <SessionMoreMenu />}
        </div>
      </header>

      {/* Restrained single-row urgent permission bar (hidden when 0 blocked) */}
      <AttentionTriageBar />

      {/* Main Content + Unified Bottom Terminal Drawer */}
      <div className="workspace-body">
        <div
          className={`content-column ${
            shellDrawerOpen && shellDrawerMaximized ? 'shell-maximized' : ''
          }`}
        >
          <BootstrapStatusOverlay />
          {viewTab === 'stream' && (
            <StreamView
              serverId={selectedServerId}
              sessionName={activeSessionName}
              turns={turnsResp?.turns ?? EMPTY_TURNS}
            />
          )}
          {viewTab === 'report' && (
            <ReportView
              serverId={selectedServerId}
              sessionName={activeSessionName}
              reports={inspector?.reports ?? EMPTY_REPORTS}
            />
          )}
          {viewTab === 'diff' && (
            <GitDiffView
              serverId={selectedServerId}
              sessionName={activeSessionName}
              gitDiff={inspector?.git_diff}
            />
          )}

          {activeDialog && activeDialog.kind === 'question' && (
            <AskQuestionDialog
              sessionName={activeSessionName}
              dialog={activeDialog}
              onAnswer={(payload) => answerDialog(payload).catch(() => {})}
            />
          )}

          {activeDialog && activeDialog.kind !== 'question' && (
            <PermissionBanner
              dialog={activeDialog}
              onAction={(keys) => sendTuiAction(keys).catch(() => {})}
            />
          )}

          <ReviewDraftTray
            serverId={selectedServerId}
            sessionName={activeSessionName}
          />

          <ComposerBar
            sessionName={activeSessionName}
            activeDialog={activeDialog}
          />

          <ShellDrawer />
        </div>
      </div>
      {contextPopoverOpen &&
        (() => {
          const popoverNode = (
            <ContextUsagePopover
              sessionName={activeSessionName}
              data={resolvedPopoverContextData}
              loading={sessionContextLoading}
              popoverRef={ctxPopoverRef}
              style={ctxPopoverStyle}
              onRefresh={handleRefreshContextPopover}
              onClose={() => closeContextPopover(true)}
            />
          );
          return typeof document !== 'undefined'
            ? createPortal(popoverNode, document.body)
            : popoverNode;
        })()}
    </main>
  );
});
MainWorkspace.displayName = 'MainWorkspace';
