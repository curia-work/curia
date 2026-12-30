import React, { useCallback, useEffect, useMemo, useState } from 'react';
import { useShallow } from 'zustand/react/shallow';
import {
  CheckCheck,
  ChevronDown,
  ChevronRight,
  CornerDownRight,
  Filter,
  FolderGit2,
  GitBranch,
  GitFork,
  PanelLeftClose,
  Search,
  ShieldAlert,
  Sparkles,
  X,
} from 'lucide-react';
import { useI18n } from '../i18n';
import {
  getAllVisibleSessions,
  isClosableDoneWorker,
  isRemoteServerProfile,
  isSessionNeedsFocus,
  resolveEffectiveSessionStatus,
  sessionCacheKey,
  useWorkbenchStore,
} from '../store/workbenchStore';
import {
  isEditableTarget,
  isImeComposingEvent,
  isTerminalTarget,
} from '../utils/keyboard';
import { getPendingDecisions } from '../utils/decisions';
import type { SessionStatus, SessionSummary } from '../types/protocol';

export const STATUS_LABELS: Record<SessionStatus, string> = {
  needs_attention: '等你处理',
  waiting_permission: '等待审批',
  blocked: '阻塞中',
  starting: '启动中',
  running: '运行中',
  discussing: '讨论中',
  done: '已完结',
  idle: '待命',
  shelved: '已搁置',
  exited: '已退出',
};

export const STATUS_ORDER: SessionStatus[] = [
  'waiting_permission',
  'blocked',
  'needs_attention',
  'starting',
  'running',
  'discussing',
  'done',
  'idle',
  'exited',
  'shelved',
];

export const COLLAPSED_PROJECTS_STORAGE_KEY = 'curia.desktop.collapsed_projects';
export const SHELVED_COLLAPSED_STORAGE_KEY = 'curia.desktop.shelved_collapsed';

export function loadCollapsedProjects(): Set<string> {
  try {
    const raw = localStorage.getItem(COLLAPSED_PROJECTS_STORAGE_KEY);
    if (raw === null) {
      return new Set<string>();
    }
    const parsed: unknown = JSON.parse(raw);
    if (Array.isArray(parsed)) {
      return new Set<string>(
        parsed.filter((v): v is string => typeof v === 'string' && v.length > 0),
      );
    }
  } catch {
    // ignore storage errors and fall back to default (expanded)
  }
  return new Set<string>();
}

export function saveCollapsedProjects(collapsed: ReadonlySet<string>): void {
  try {
    localStorage.setItem(
      COLLAPSED_PROJECTS_STORAGE_KEY,
      JSON.stringify(Array.from(collapsed)),
    );
  } catch {
    // ignore storage errors
  }
}

export function loadShelvedCollapsed(): boolean {
  try {
    const raw = localStorage.getItem(SHELVED_COLLAPSED_STORAGE_KEY);
    if (raw === 'false') return false;
    if (raw === 'true') return true;
  } catch {
    // ignore storage errors
  }
  return true;
}

export function saveShelvedCollapsed(collapsed: boolean): void {
  try {
    localStorage.setItem(SHELVED_COLLAPSED_STORAGE_KEY, collapsed ? 'true' : 'false');
  } catch {
    // ignore storage errors
  }
}

export function getStatusDotTooltip(
  status: string,
  translate: (key: string) => string,
): string {
  const normalized = (status || 'idle') as SessionStatus;
  if (normalized in STATUS_LABELS) {
    const tipKey = `status.tooltip.${normalized}`;
    const tip = translate(tipKey);
    if (tip && tip !== tipKey) return tip;
    const labelKey = `status.${normalized}`;
    const label = translate(labelKey);
    if (label && label !== labelKey) return label;
    return STATUS_LABELS[normalized];
  }
  return translate('status.tooltip.idle') || STATUS_LABELS.idle;
}

export function statusPriorityIndex(status: string): number {
  const idx = STATUS_ORDER.indexOf(status as SessionStatus);
  return idx === -1 ? STATUS_ORDER.length : idx;
}

export function resolveProjectName(session: SessionSummary): string {
  const repo = (session.repo_name || '').trim();
  if (repo) return repo;
  const rawPath = (session.repo_root || session.dir || '')
    .trim()
    .replace(/[\\/]+$/, '');
  if (rawPath) {
    const parts = rawPath.split(/[\\/]/).filter(Boolean);
    if (parts.length > 0) {
      return parts[parts.length - 1];
    }
  }
  return 'workspace';
}

interface GroupedItem {
  serverId: string;
  serverName: string;
  session: SessionSummary;
  effectiveStatus: SessionStatus;
  depth?: number;
}

interface ProjectTreeGroup {
  id: string;
  label: string;
  items: GroupedItem[];
  collapsed: boolean;
  prefCollapsed: boolean;
  topPriority: number;
  attentionCount: number;
  activeCount: number;
}

const ATTENTION_STATUSES = new Set<SessionStatus>([
  'waiting_permission',
  'blocked',
  'needs_attention',
]);

const ACTIVE_STATUSES = new Set<SessionStatus>([
  'starting',
  'running',
  'discussing',
]);

function getWorkerParentName(session: SessionSummary): string {
  const p = (session.delegated_by || '').trim();
  return p && p !== 'secretary' ? p : '';
}

function sortItemsByPriority(items: GroupedItem[]): GroupedItem[] {
  return [...items].sort((a, b) => {
    const pa = statusPriorityIndex(a.effectiveStatus);
    const pb = statusPriorityIndex(b.effectiveStatus);
    if (pa !== pb) return pa - pb;
    const ta = a.session.last_activity_at || '';
    const tb = b.session.last_activity_at || '';
    if (ta && tb && ta !== tb) return tb.localeCompare(ta);
    return a.session.name.localeCompare(b.session.name);
  });
}

/**
 * Order items inside a project group so delegated sub-workers appear directly beneath
 * their parent worker with tree depth >= 1 (gracefully keeping orphans at depth 0).
 */
function orderGroupHierarchy(items: GroupedItem[]): GroupedItem[] {
  const sorted = sortItemsByPriority(items);
  const byKey = new Map<string, GroupedItem>();
  const childrenByParent = new Map<string, GroupedItem[]>();
  for (const item of sorted) {
    byKey.set(`${item.serverId}::${item.session.name}`, item);
  }
  const roots: GroupedItem[] = [];
  for (const item of sorted) {
    const parentName = getWorkerParentName(item.session);
    const parentKey = parentName ? `${item.serverId}::${parentName}` : '';
    if (parentKey && byKey.has(parentKey) && parentKey !== `${item.serverId}::${item.session.name}`) {
      const list = childrenByParent.get(parentKey) ?? [];
      list.push(item);
      childrenByParent.set(parentKey, list);
    } else {
      roots.push(item);
    }
  }
  const ordered: GroupedItem[] = [];
  const visited = new Set<string>();
  const visit = (item: GroupedItem, depth: number) => {
    const k = `${item.serverId}::${item.session.name}`;
    if (visited.has(k)) return;
    visited.add(k);
    ordered.push({ ...item, depth });
    for (const child of childrenByParent.get(k) ?? []) {
      visit(child, Math.min(depth + 1, 3));
    }
  };
  for (const root of roots) {
    visit(root, 0);
  }
  for (const item of sorted) {
    const k = `${item.serverId}::${item.session.name}`;
    if (!visited.has(k)) {
      visit(item, 0);
    }
  }
  return ordered;
}

function matchesSidebarQuery(
  item: GroupedItem,
  normalizedQuery: string,
  translate: (key: string) => string,
): boolean {
  if (!normalizedQuery) return true;
  const s = item.session;
  const effectiveStatus = item.effectiveStatus;
  const statusLabel =
    translate(`status.${effectiveStatus}`) ||
    STATUS_LABELS[effectiveStatus] ||
    effectiveStatus;
  const projectLabel = resolveProjectName(s);
  const haystack = [
    s.name,
    s.summary || '',
    s.repo_name || '',
    projectLabel,
    s.worktree_name || '',
    s.branch || '',
    s.host || '',
    s.engine || '',
    s.model || '',
    s.delegated_by || '',
    item.serverName,
    statusLabel,
    STATUS_LABELS[effectiveStatus] || '',
    effectiveStatus,
  ]
    .join(' ')
    .toLowerCase();
  return haystack.includes(normalizedQuery);
}

function isSecretarySession(session: SessionSummary): boolean {
  return session.role === 'secretary' || session.name === 'secretary';
}

function buildProjectTreeGroups(
  workers: GroupedItem[],
  collapsedProjects: ReadonlySet<string>,
  hasActiveSearch: boolean,
): ProjectTreeGroup[] {
  const map = new Map<string, GroupedItem[]>();
  for (const item of workers) {
    const projectKey = resolveProjectName(item.session);
    const list = map.get(projectKey) ?? [];
    list.push(item);
    map.set(projectKey, list);
  }

  const groups: ProjectTreeGroup[] = Array.from(map.entries()).map(([label, items]) => {
    const ordered = orderGroupHierarchy(items);
    let topPriority = STATUS_ORDER.length;
    let attentionCount = 0;
    let activeCount = 0;
    for (const it of ordered) {
      const p = statusPriorityIndex(it.effectiveStatus);
      if (p < topPriority) topPriority = p;
      if (ATTENTION_STATUSES.has(it.effectiveStatus) || it.session.pending_dialog) {
        attentionCount += 1;
      } else if (ACTIVE_STATUSES.has(it.effectiveStatus)) {
        activeCount += 1;
      }
    }
    const prefCollapsed = collapsedProjects.has(label);
    const collapsed = hasActiveSearch ? false : prefCollapsed;
    return {
      id: label,
      label,
      items: ordered,
      collapsed,
      prefCollapsed,
      topPriority,
      attentionCount,
      activeCount,
    };
  });

  groups.sort((a, b) => {
    if (a.topPriority !== b.topPriority) return a.topPriority - b.topPriority;
    if (a.attentionCount !== b.attentionCount) return b.attentionCount - a.attentionCount;
    if (a.activeCount !== b.activeCount) return b.activeCount - a.activeCount;
    return a.label.toLowerCase().localeCompare(b.label.toLowerCase());
  });

  return groups;
}

export const SessionSidebar: React.FC = React.memo(() => {
  const { t } = useI18n();
  const {
    mode,
    servers,
    serverOrder,
    activeServerId,
    selectedServerId,
    activeSessionName,
    focusOnly,
    turnsCache,
    inspectorCache,
    toggleFocusOnly,
    toggleLeftSidebar,
    closeDoneWorkers,
    selectSession,
    setCommandPaletteOpen,
  } = useWorkbenchStore(
    useShallow((s) => ({
      mode: s.mode,
      servers: s.servers,
      serverOrder: s.serverOrder,
      activeServerId: s.activeServerId,
      selectedServerId: s.selectedServerId,
      activeSessionName: s.activeSessionName,
      focusOnly: s.focusOnly,
      turnsCache: s.turnsCache,
      inspectorCache: s.inspectorCache,
      toggleFocusOnly: s.toggleFocusOnly,
      toggleLeftSidebar: s.toggleLeftSidebar,
      closeDoneWorkers: s.closeDoneWorkers,
      selectSession: s.selectSession,
      setCommandPaletteOpen: s.setCommandPaletteOpen,
    })),
  );

  const [focusedIdx, setFocusedIdx] = useState<number>(-1);
  const [closingDone, setClosingDone] = useState(false);
  const [filterQuery, setFilterQuery] = useState('');
  const [collapsedProjects, setCollapsedProjects] = useState<Set<string>>(() =>
    loadCollapsedProjects(),
  );
  const [shelvedPrefCollapsed, setShelvedPrefCollapsed] = useState<boolean>(() =>
    loadShelvedCollapsed(),
  );

  const normalizedQuery = filterQuery.trim().toLowerCase();
  const hasActiveSearch = normalizedQuery.length > 0;

  const toggleProjectGroup = useCallback((projectId: string) => {
    setCollapsedProjects((prev) => {
      const next = new Set(prev);
      if (next.has(projectId)) {
        next.delete(projectId);
      } else {
        next.add(projectId);
      }
      saveCollapsedProjects(next);
      return next;
    });
  }, []);

  const toggleShelvedSection = useCallback(() => {
    setShelvedPrefCollapsed((prev) => {
      const next = !prev;
      saveShelvedCollapsed(next);
      return next;
    });
  }, []);

  const activeSid =
    (activeServerId && activeServerId !== 'all' ? activeServerId : '') ||
    selectedServerId ||
    serverOrder[0] ||
    '';
  const activeEntry = activeSid ? servers[activeSid] : undefined;
  const isRemote = isRemoteServerProfile(activeEntry?.profile);

  const pendingDecisionsCount = useMemo(
    () => getPendingDecisions(activeEntry?.state).length,
    [activeEntry?.state],
  );

  const allEnrichedSessions = useMemo<GroupedItem[]>(() => {
    return getAllVisibleSessions(servers, serverOrder, activeSid).map((item) => {
      const key = sessionCacheKey(item.serverId, item.session.name);
      return {
        ...item,
        effectiveStatus: resolveEffectiveSessionStatus(item.session, turnsCache[key]),
      };
    });
  }, [servers, serverOrder, activeSid, turnsCache]);

  const closableDoneCount = useMemo(() => {
    let count = 0;
    const state = activeEntry?.state;
    const serverSessions = state?.sessions ?? [];
    const decisions = getPendingDecisions(state);
    for (const s of serverSessions) {
      if (
        isClosableDoneWorker(s, serverSessions, {
          serverId: activeSid,
          turnsCache,
          decisions,
        })
      ) {
        count += 1;
      }
    }
    return count;
  }, [activeEntry?.state, activeSid, turnsCache]);

  // Secretary is ALWAYS pinned at the top and NEVER filtered out by search or Focus mode.
  const { pinnedSecretaries, allWorkerSessions } = useMemo(() => {
    const secretaries: GroupedItem[] = [];
    const workers: GroupedItem[] = [];
    for (const item of allEnrichedSessions) {
      if (isSecretarySession(item.session)) {
        secretaries.push(item);
      } else {
        workers.push(item);
      }
    }
    return { pinnedSecretaries: secretaries, allWorkerSessions: workers };
  }, [allEnrichedSessions]);

  const filteredWorkerSessions = useMemo(() => {
    let list = allWorkerSessions;
    if (focusOnly) {
      list = list.filter((item) => {
        const key = sessionCacheKey(item.serverId, item.session.name);
        return isSessionNeedsFocus(
          item.session,
          turnsCache[key],
          servers[item.serverId]?.state,
        );
      });
    }
    if (normalizedQuery) {
      list = list.filter((item) => matchesSidebarQuery(item, normalizedQuery, t));
    }
    return list;
  }, [allWorkerSessions, focusOnly, normalizedQuery, turnsCache, servers, t]);

  const { activeWorkers, shelvedWorkers } = useMemo(() => {
    const active: GroupedItem[] = [];
    const shelved: GroupedItem[] = [];
    for (const item of filteredWorkerSessions) {
      if (item.effectiveStatus === 'shelved') {
        shelved.push(item);
      } else {
        active.push(item);
      }
    }
    return { activeWorkers: active, shelvedWorkers: shelved };
  }, [filteredWorkerSessions]);

  const activeProjectGroups = useMemo(
    () => buildProjectTreeGroups(activeWorkers, collapsedProjects, hasActiveSearch),
    [activeWorkers, collapsedProjects, hasActiveSearch],
  );

  const shelvedProjectGroups = useMemo(
    () => buildProjectTreeGroups(shelvedWorkers, new Set<string>(), false),
    [shelvedWorkers],
  );

  const shelvedCollapsed = hasActiveSearch ? false : shelvedPrefCollapsed;

  const shelvedVisibleItems = useMemo(
    () => (shelvedCollapsed ? [] : shelvedProjectGroups.flatMap((g) => g.items)),
    [shelvedCollapsed, shelvedProjectGroups],
  );

  const orderedFlat = useMemo<GroupedItem[]>(
    () => [
      ...pinnedSecretaries,
      ...activeProjectGroups.flatMap((g) => (g.collapsed ? [] : g.items)),
      ...shelvedVisibleItems,
    ],
    [pinnedSecretaries, activeProjectGroups, shelvedVisibleItems],
  );

  const focusedSessionKey =
    focusedIdx >= 0 && orderedFlat[focusedIdx]
      ? `${orderedFlat[focusedIdx].serverId}::${orderedFlat[focusedIdx].session.name}`
      : '';

  useEffect(() => {
    setFocusedIdx((prev) =>
      prev >= orderedFlat.length ? orderedFlat.length - 1 : prev,
    );
  }, [orderedFlat.length]);

  // j / k / ArrowUp / ArrowDown / Enter keyboard navigation when not typing in an input or terminal
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.defaultPrevented || isImeComposingEvent(e)) return;
      if (isTerminalTarget(e.target)) return;
      const target = e.target as HTMLElement | null;
      if (isEditableTarget(target)) {
        return;
      }
      const st = useWorkbenchStore.getState();
      if (
        st.commandPaletteOpen ||
        st.settingsModalOpen ||
        st.addServerModalOpen ||
        st.memoryInsightsOpen ||
        st.tidyMemoryDialogOpen ||
        st.simModalOpen ||
        st.modelPickerOpen
      ) {
        return;
      }
      if (e.metaKey || e.ctrlKey || e.altKey) return;

      const inSidebar = Boolean(
        target &&
          typeof target.closest === 'function' &&
          target.closest('.session-sidebar, .sidebar, [data-sidebar-nav="true"]'),
      );

      if (e.key === 'j' || (e.key === 'ArrowDown' && inSidebar)) {
        e.preventDefault();
        setFocusedIdx((prev) => Math.min(orderedFlat.length - 1, prev + 1));
      } else if (e.key === 'k' || (e.key === 'ArrowUp' && inSidebar)) {
        e.preventDefault();
        setFocusedIdx((prev) => Math.max(0, prev - 1));
      } else if (e.key === 'Enter' && focusedIdx >= 0 && orderedFlat[focusedIdx]) {
        if (
          target &&
          target !== document.body &&
          target !== document.documentElement &&
          !inSidebar &&
          typeof target.closest === 'function' &&
          target.closest('button, a, [role="button"], [role="tab"], [role="menuitem"]')
        ) {
          return;
        }
        e.preventDefault();
        const item = orderedFlat[focusedIdx];
        void selectSession(item.serverId, item.session.name, { resetBreadcrumbs: true });
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [focusedIdx, orderedFlat, selectSession]);

  const handleCloseDone = async () => {
    if (closingDone || closableDoneCount === 0) return;
    setClosingDone(true);
    try {
      await closeDoneWorkers();
    } catch {
      // toast handled in store
    } finally {
      setClosingDone(false);
    }
  };

  const renderSecretaryHeroCard = (item: GroupedItem) => {
    const itemKey = `${item.serverId}::${item.session.name}`;
    const isActive =
      item.serverId === selectedServerId && item.session.name === activeSessionName;
    const isKeyboardFocused = focusedSessionKey === itemKey;
    const key = sessionCacheKey(item.serverId, item.session.name);
    const turnsResp = turnsCache[key];
    const tui = turnsResp?.tui_state;
    const effectiveStatus = item.effectiveStatus;
    const liveModel = (turnsResp?.live_model || item.session.model || '').trim();

    const isAlertStatus =
      effectiveStatus === 'starting' || effectiveStatus === 'exited';

    let dotClass: string = effectiveStatus;
    if (
      !isAlertStatus &&
      effectiveStatus !== 'waiting_permission' &&
      effectiveStatus !== 'blocked' &&
      effectiveStatus !== 'needs_attention' &&
      (tui?.status === 'thinking' || tui?.status === 'tool' || tui?.status === 'streaming')
    ) {
      dotClass = 'running';
    }

    const liveStatusLabel = (() => {
      if (tui?.status === 'waiting_permission') return t('topbar.tuiWaitingPermission');
      if (tui?.status === 'thinking') return t('topbar.tuiThinking');
      if (tui?.status === 'tool') return t('topbar.tuiTool');
      if (tui?.status === 'streaming') return t('topbar.tuiStreaming');
      if (tui?.status === 'error') return t('topbar.tuiError');
      if (effectiveStatus in STATUS_LABELS) return t(`status.${effectiveStatus}`);
      return t('status.idle');
    })();

    const isBusyTui =
      !isAlertStatus &&
      (tui?.status === 'thinking' || tui?.status === 'tool' || tui?.status === 'streaming');

    return (
      <button
        key={itemKey}
        type="button"
        className={`secretary-hero-card ${isActive ? 'active' : ''}`}
        data-testid="secretary-hero-card"
        style={
          isKeyboardFocused && !isActive
            ? { borderColor: 'var(--accent)' }
            : undefined
        }
        onClick={() =>
          void selectSession(item.serverId, item.session.name, {
            resetBreadcrumbs: true,
          })
        }
      >
        <div className="secretary-hero-top">
          <span className="session-name">
            <span
              className={`status-dot ${dotClass}`}
              title={getStatusDotTooltip(dotClass, t)}
              data-status={dotClass}
              aria-hidden="true"
            />
            <span className="session-name-text" title={item.session.name}>
              {item.session.name}
            </span>
            <span
              className="tag session-badge secretary-role-tag"
              title={t('sidebar.secretaryTag')}
            >
              <Sparkles size={10} aria-hidden="true" />
              <span>{t('sidebar.secretaryControlTag')}</span>
            </span>
          </span>

          <span className="secretary-hero-status">
            {item.session.pending_dialog ? (
              <span className="tag warn session-badge" title={t('sidebar.approvalTitle')}>
                <ShieldAlert size={11} style={{ flexShrink: 0 }} />
                <span>{t('sidebar.approvalTag')}</span>
              </span>
            ) : effectiveStatus === 'starting' ? (
              <span
                className="tag starting session-badge"
                data-testid="session-status-badge"
                title={t('status.starting')}
              >
                {t('status.starting')}
              </span>
            ) : effectiveStatus === 'exited' ? (
              <span
                className="tag exited session-badge"
                data-testid="session-status-badge"
                title={t('status.exited')}
              >
                {t('status.exited')}
              </span>
            ) : (
              <span
                className={`secretary-live-status ${isBusyTui ? 'busy' : effectiveStatus}`}
                data-testid="secretary-live-status"
              >
                {liveStatusLabel}
              </span>
            )}
          </span>
        </div>

        {pendingDecisionsCount > 0 && (
          <div className="secretary-hero-badges" data-testid="secretary-hero-badges">
            <span
              className="tag warn session-badge secretary-decisions-badge"
              data-testid="secretary-decisions-badge"
              title={t('sidebar.pendingDecisionsTitle', {
                count: pendingDecisionsCount,
              })}
            >
              {t('sidebar.pendingDecisionsBadge', { count: pendingDecisionsCount })}
            </span>
          </div>
        )}

        <div className="secretary-hero-meta">
          <span className="secretary-engine-chip">{item.session.engine}</span>
          {liveModel && (
            <span className="secretary-model-text mono" title={liveModel}>
              {liveModel}
            </span>
          )}
          {item.session.host && (
            <span className="tag host">--host {item.session.host}</span>
          )}
        </div>

        {item.session.summary && (
          <div className="session-summary secretary-hero-summary">
            {item.session.summary}
          </div>
        )}
      </button>
    );
  };

  const renderWorkerNode = (item: GroupedItem, showProjectTag = false) => {
    const itemKey = `${item.serverId}::${item.session.name}`;
    const isActive =
      item.serverId === selectedServerId && item.session.name === activeSessionName;
    const isKeyboardFocused = focusedSessionKey === itemKey;
    const parentWorker = getWorkerParentName(item.session);
    const depth = item.depth ?? 0;
    const key = sessionCacheKey(item.serverId, item.session.name);
    const effectiveStatus = item.effectiveStatus;
    const insp = inspectorCache[key];
    const delegatedChildCount = item.session.children?.length ?? 0;
    const internalSubtaskCount = Math.max(
      item.session.subtask_count ?? 0,
      insp?.subtasks?.length ?? 0,
      turnsCache[key]?.live_subtasks?.length ?? 0,
    );
    const totalSubtaskCount = delegatedChildCount + internalSubtaskCount;
    const hasRunningSubtask =
      (item.session.active_subtask_count ?? 0) > 0 ||
      Boolean(insp?.subtasks?.some((st) => st.status === 'running')) ||
      Boolean(turnsCache[key]?.live_subtasks?.some((st) => st.status === 'running'));
    const projectLabel = showProjectTag ? resolveProjectName(item.session) : '';

    return (
      <div
        key={itemKey}
        className={`tree-node-row ${depth > 0 ? 'is-nested' : ''}`}
        data-tree-depth={depth}
        style={depth > 0 ? { paddingLeft: depth * 14 } : undefined}
      >
        <button
          type="button"
          className={`session-item tree-worker-item ${isActive ? 'active' : ''} ${
            depth > 0 ? 'is-subtask' : ''
          }`}
          data-delegated-by={parentWorker || undefined}
          style={
            isKeyboardFocused && !isActive
              ? { borderColor: 'var(--accent)' }
              : undefined
          }
          onClick={() =>
            void selectSession(item.serverId, item.session.name, {
              resetBreadcrumbs: true,
            })
          }
        >
          <div className="session-item-top">
            <span className="session-name">
              {depth > 0 && (
                <CornerDownRight
                  size={11}
                  className="subtask-tree-icon"
                  aria-hidden="true"
                />
              )}
              <span
                className={`status-dot ${effectiveStatus}`}
                title={getStatusDotTooltip(effectiveStatus, t)}
                data-status={effectiveStatus}
                aria-hidden="true"
              />
              <span className="session-name-text" title={item.session.name}>
                {item.session.name}
              </span>
            </span>
            {item.session.pending_dialog ? (
              <span className="tag warn session-badge" title={t('sidebar.approvalTitle')}>
                <ShieldAlert size={11} style={{ flexShrink: 0 }} />
                <span>{t('sidebar.approvalTag')}</span>
              </span>
            ) : effectiveStatus === 'blocked' ? (
              <span
                className="tag danger session-badge"
                title={t('status.blocked')}
              >
                {t('status.blocked')}
              </span>
            ) : effectiveStatus === 'starting' ? (
              <span
                className="tag starting session-badge"
                data-testid="session-status-badge"
                title={t('status.starting')}
              >
                {t('status.starting')}
              </span>
            ) : effectiveStatus === 'exited' ? (
              <span
                className="tag exited session-badge"
                data-testid="session-status-badge"
                title={t('status.exited')}
              >
                {t('status.exited')}
              </span>
            ) : item.session.status === 'done' ||
              item.session.raw_state?.toUpperCase() === 'DONE' ? (
              <span className="tag ok session-badge" title={t('sidebar.doneTitle')}>
                DONE
              </span>
            ) : null}
          </div>

          <div className="session-meta-row">
            <span>{item.session.engine}</span>
            {projectLabel && (
              <span className="tag tree-project-chip">
                <FolderGit2 size={9} style={{ verticalAlign: -1, marginRight: 2 }} />
                {projectLabel}
              </span>
            )}
            {parentWorker && (
              <span className="tag subtask-parent-tag">
                <CornerDownRight size={9} style={{ verticalAlign: -1, marginRight: 2 }} />
                {t('sidebar.delegatedByTag', { parent: parentWorker })}
              </span>
            )}
            {totalSubtaskCount > 0 && (
              <span
                className={`tag subtask-count-tag ${hasRunningSubtask ? 'running' : ''}`}
                title={t('sidebar.subtasksTitle', { count: totalSubtaskCount })}
              >
                <GitFork size={9} style={{ verticalAlign: -1, marginRight: 2 }} />
                {t('sidebar.subtasksBadge', { count: totalSubtaskCount })}
              </span>
            )}
            {(item.session.worktree_name || item.session.branch) && (
              <span className="tag mono">
                <GitBranch size={10} style={{ verticalAlign: -1, marginRight: 2 }} />
                {item.session.worktree_name || item.session.branch}
              </span>
            )}
            {item.session.host && (
              <span className="tag host">--host {item.session.host}</span>
            )}
          </div>

          {item.session.summary && (
            <div className="session-summary">{item.session.summary}</div>
          )}
        </button>
      </div>
    );
  };

  const renderProjectGroup = (group: ProjectTreeGroup) => {
    return (
      <div
        key={group.id}
        className={`sidebar-group project-tree-group ${
          group.collapsed ? 'collapsed' : 'expanded'
        }`}
        data-project-group={group.id}
        data-collapsed={group.collapsed ? 'true' : 'false'}
      >
        <button
          type="button"
          className={`group-heading group-heading-btn project-tree-heading ${
            group.collapsed ? 'collapsed' : 'expanded'
          }`}
          aria-expanded={!group.collapsed}
          aria-label={`${group.label} ${group.items.length}`}
          title={
            group.collapsed
              ? t('sidebar.projectExpandTitle', { label: group.label })
              : t('sidebar.projectCollapseTitle', { label: group.label })
          }
          onClick={() => toggleProjectGroup(group.id)}
        >
          <span className="group-heading-left">
            {group.collapsed ? (
              <ChevronRight size={12} className="group-chevron" aria-hidden="true" />
            ) : (
              <ChevronDown size={12} className="group-chevron" aria-hidden="true" />
            )}
            <FolderGit2 size={12} className="project-folder-icon" aria-hidden="true" />
            <span className="group-heading-label" title={group.label}>
              {group.label}
            </span>
            {hasActiveSearch && group.prefCollapsed && (
              <span className="group-search-hint">{t('sidebar.searchHit')}</span>
            )}
          </span>
          <span className="project-heading-right">
            {group.attentionCount > 0 ? (
              <span
                className="project-state-dot attention"
                title={t('sidebar.projectDotAttentionTitle', {
                  count: group.attentionCount,
                })}
                aria-hidden="true"
              />
            ) : group.activeCount > 0 ? (
              <span
                className="project-state-dot running"
                title={t('sidebar.projectDotRunningTitle', {
                  count: group.activeCount,
                })}
                aria-hidden="true"
              />
            ) : null}
            <span className="group-count-badge">{group.items.length}</span>
          </span>
        </button>

        {!group.collapsed && (
          <div className="project-tree-children" role="group" aria-label={group.label}>
            {group.items.map((item) => renderWorkerNode(item))}
          </div>
        )}
      </div>
    );
  };

  const hasEmptySearch =
    hasActiveSearch && activeWorkers.length === 0 && shelvedWorkers.length === 0;
  const hasEmptyFocus =
    !hasActiveSearch &&
    focusOnly &&
    activeWorkers.length === 0 &&
    shelvedWorkers.length === 0;
  const hasEmptyActiveTree =
    !hasActiveSearch && !focusOnly && activeProjectGroups.length === 0;

  return (
    <aside
      className="session-sidebar"
      data-sidebar-nav="true"
      aria-label={t('sidebar.ariaLabel')}
    >
      <div className="sidebar-header-top">
        <div className="sidebar-title-row">
          <div className="sidebar-title">
            <span>
              {isRemote && activeEntry?.profile.name
                ? activeEntry.profile.name
                : t('common.workspace')}
            </span>
            {mode === 'demo' && <span className="demo-chip">{t('common.demo')}</span>}
          </div>
          <button
            type="button"
            className="btn btn-ghost btn-sm pane-collapse-btn"
            aria-label={t('sidebar.collapseAria')}
            title={t('sidebar.collapseTitle')}
            onClick={toggleLeftSidebar}
          >
            <PanelLeftClose size={13} />
          </button>
        </div>
      </div>

      {pinnedSecretaries.length > 0 && (
        <div
          className="sidebar-pinned-secretary"
          aria-label={t('sidebar.pinnedSecretaryAria')}
          data-testid="pinned-secretary-section"
        >
          {pinnedSecretaries.map(renderSecretaryHeroCard)}
        </div>
      )}

      <div className="sidebar-controls">
        <div className="sidebar-search-row">
          <Search size={13} className="sidebar-search-icon" aria-hidden="true" />
          <input
            type="search"
            className="sidebar-filter-input"
            aria-label={t('sidebar.filterAria')}
            placeholder={t('sidebar.filterPlaceholder')}
            value={filterQuery}
            onChange={(e) => setFilterQuery(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Escape' && filterQuery) {
                e.stopPropagation();
                setFilterQuery('');
              }
            }}
          />
          {filterQuery ? (
            <button
              type="button"
              className="sidebar-filter-clear"
              aria-label={t('sidebar.clearFilterAria')}
              title={t('sidebar.clearFilter')}
              onClick={() => setFilterQuery('')}
            >
              <X size={12} />
            </button>
          ) : (
            <button
              type="button"
              className="kbd sidebar-palette-trigger"
              aria-label={t('sidebar.openPaletteAria')}
              title={t('sidebar.openPaletteTitle')}
              onClick={() => setCommandPaletteOpen(true)}
            >
              ⌘K
            </button>
          )}
        </div>

        <div className="sidebar-attention-controls">
          <button
            type="button"
            className={`btn btn-sm focus-toggle-btn ${focusOnly ? 'active' : ''}`}
            aria-pressed={focusOnly}
            onClick={toggleFocusOnly}
            title={t('sidebar.focusOnlyTitle')}
          >
            <Filter size={12} />
            <span>{t('sidebar.focusOnly')}</span>
          </button>

          <button
            type="button"
            className="btn btn-sm close-done-btn"
            disabled={closableDoneCount === 0 || closingDone}
            onClick={() => void handleCloseDone()}
            title={t('sidebar.closeDoneTitle')}
          >
            <CheckCheck size={12} />
            <span>
              {closableDoneCount > 0
                ? t('sidebar.closeDoneCount', { count: closableDoneCount })
                : t('sidebar.closeDone')}
            </span>
          </button>
        </div>
      </div>

      <div className="sidebar-list">
        {hasEmptySearch && (
          <div className="sidebar-empty-focus">
            <div>{t('sidebar.emptySearch', { query: filterQuery.trim() })}</div>
            <button
              type="button"
              className="btn btn-sm btn-ghost"
              onClick={() => setFilterQuery('')}
            >
              {t('sidebar.clearFilter')}
            </button>
          </div>
        )}

        {hasEmptyFocus && (
          <div className="sidebar-empty-focus">
            <div>{t('sidebar.emptyFocus')}</div>
            <button
              type="button"
              className="btn btn-sm btn-ghost"
              onClick={toggleFocusOnly}
            >
              {t('sidebar.showAllSessions')}
            </button>
          </div>
        )}

        {hasEmptyActiveTree && (
          <div
            className="sidebar-empty-active"
            data-testid="sidebar-empty-active"
          >
            {t('sidebar.emptyActiveProjects')}
          </div>
        )}

        {activeProjectGroups.length > 0 && (
          <div
            className="sidebar-project-tree"
            aria-label={t('sidebar.projectTreeAria')}
            data-testid="project-tree-section"
          >
            {activeProjectGroups.map(renderProjectGroup)}
          </div>
        )}

        {shelvedWorkers.length > 0 && (
          <div
            className={`sidebar-shelved-section ${
              activeProjectGroups.length > 0 || hasEmptyActiveTree ? 'has-divider' : ''
            }`}
            aria-label={t('sidebar.shelvedSectionAria')}
            data-testid="shelved-tree-section"
            data-collapsed={shelvedCollapsed ? 'true' : 'false'}
          >
            <button
              type="button"
              className={`group-heading group-heading-btn shelved-tree-heading ${
                shelvedCollapsed ? 'collapsed' : 'expanded'
              }`}
              aria-expanded={!shelvedCollapsed}
              aria-label={`${t('status.shelved')} (${shelvedWorkers.length})`}
              title={
                shelvedCollapsed
                  ? t('sidebar.shelvedExpandTitle')
                  : t('sidebar.shelvedCollapseTitle')
              }
              onClick={toggleShelvedSection}
            >
              <span className="group-heading-left">
                {shelvedCollapsed ? (
                  <ChevronRight size={12} className="group-chevron" aria-hidden="true" />
                ) : (
                  <ChevronDown size={12} className="group-chevron" aria-hidden="true" />
                )}
                <span
                  className="status-dot shelved"
                  title={getStatusDotTooltip('shelved', t)}
                  data-status="shelved"
                  aria-hidden="true"
                />
                <span className="group-heading-label">{t('status.shelved')}</span>
                {hasActiveSearch && shelvedPrefCollapsed && (
                  <span className="group-search-hint">{t('sidebar.searchHit')}</span>
                )}
              </span>
              <span className="group-count-badge">{shelvedWorkers.length}</span>
            </button>

            {!shelvedCollapsed && (
              <div className="shelved-tree-body">
                {shelvedProjectGroups.length > 1 ? (
                  shelvedProjectGroups.map((subGroup) => (
                    <div
                      key={subGroup.id}
                      className="shelved-subproject-group"
                      data-shelved-project={subGroup.id}
                    >
                      <div className="shelved-subproject-heading">
                        <FolderGit2
                          size={11}
                          className="project-folder-icon"
                          aria-hidden="true"
                        />
                        <span className="group-heading-label" title={subGroup.label}>
                          {subGroup.label}
                        </span>
                        <span className="shelved-subproject-count">
                          {subGroup.items.length}
                        </span>
                      </div>
                      <div className="project-tree-children">
                        {subGroup.items.map((item) => renderWorkerNode(item))}
                      </div>
                    </div>
                  ))
                ) : (
                  <div className="project-tree-children">
                    {shelvedProjectGroups[0]?.items.map((item) =>
                      renderWorkerNode(item, true),
                    )}
                  </div>
                )}
              </div>
            )}
          </div>
        )}
      </div>
    </aside>
  );
});
SessionSidebar.displayName = 'SessionSidebar';
