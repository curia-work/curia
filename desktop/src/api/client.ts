import type {
  DaemonLocaleItemResponse,
  DaemonLocaleListResponse,
} from '../i18n/types';
import { normalizeDecisionList } from '../utils/decisions';
import type {
  AttachmentUploadRequest,
  CreateReminderRequest,
  CreateShellRequest,
  DaemonState,
  FileContentResponse,
  InsightsResponse,
  InteractiveShellSession,
  MemoryBriefRequest,
  MemoryBriefResponse,
  MemoryItemContentResponse,
  MemoryListResponse,
  MemoryQueryParams,
  ModelsCatalogResponse,
  ParseReminderRequest,
  ParseReminderResponse,
  PluginWidgetRefreshResponse,
  PluginWidgetsResponse,
  ReminderItem,
  ReviewDraft,
  ReviewSubmitPayload,
  ServerInfo,
  SessionCommandsResponse,
  SessionContextResponse,
  SessionDialogAnswerRequest,
  SessionDialogAnswerResponse,
  SessionInspector,
  SessionSummary,
  SessionTurnsResponse,
  SessionVoiceResponse,
  ShellCreateResponse,
  ShellDeleteResponse,
  ShellListResponse,
  SimRunRequest,
  SimRunResponse,
  SpawnSessionRequest,
  TidySecretaryMemoryRequest,
  TidySecretaryMemoryResponse,
  TodoItem,
  TuiPromptDialog,
  TuiState,
  UploadedAttachment,
  WorkerControlAction,
  WsEventMessage,
} from '../types/protocol';
import { isAutoHandledWorkspaceTrustDialog } from '../utils/dialogNotifications';
import {
  normalizePromptDialog,
  normalizeTuiKeys,
  normalizeTuiState,
} from '../utils/tuiKeys';

export class DaemonHttpError extends Error {
  readonly status: number;
  readonly path: string;
  readonly body: string;
  readonly payload?: Record<string, unknown>;
  readonly code?: string;
  readonly reason?: string;
  readonly errorDetail?: string;

  constructor(status: number, path: string, body: string) {
    super(`HTTP ${status} ${path}: ${body}`);
    this.name = 'DaemonHttpError';
    this.status = status;
    this.path = path;
    this.body = body;
    try {
      const parsed: unknown = JSON.parse(body);
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        const rec = parsed as Record<string, unknown>;
        this.payload = rec;
        if (typeof rec.code === 'string' && rec.code.trim()) {
          this.code = rec.code.trim();
        }
        if (typeof rec.reason === 'string' && rec.reason.trim()) {
          this.reason = rec.reason.trim();
        }
        if (typeof rec.error === 'string' && rec.error.trim()) {
          this.errorDetail = rec.error.trim();
        }
      }
    } catch {
      // non-JSON response body
    }
  }
}

export interface PtyPaneSizeInfo {
  cols: number;
  rows: number;
  resizedByDrawer: boolean;
}

export interface PtyStreamHandle {
  sendInput(data: string): void;
  sendResize(cols: number, rows: number): void;
  close(): void;
  onOutput(listener: (chunk: string) => void): () => void;
  onClose(listener: () => void): () => void;
  onOpen?(listener: () => void): () => void;
  onPaneSize?(listener: (info: PtyPaneSizeInfo) => void): () => void;
}

export interface ShellStreamHandle {
  sendInput(data: string | Uint8Array): void;
  sendResize(cols: number, rows: number): void;
  close(): void;
  onOutput(listener: (chunk: string | Uint8Array) => void): () => void;
  onClose(listener: () => void): () => void;
  onOpen?(listener: () => void): () => void;
  onExit?(listener: (exitCode: number | null) => void): () => void;
  onReady?(listener: (shell: InteractiveShellSession) => void): () => void;
}

export interface PtyCursorState {
  visible?: boolean;
  cursor_flag?: number;
  x?: number;
  y?: number;
  alternate_on?: boolean;
  pane_width?: number;
  pane_height?: number;
}

export interface FormatPtySnapshotOptions {
  cursor?: PtyCursorState | null;
  cols?: number;
  rows?: number;
}

const ANSI_OSC_RE = /\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)/g;
const ANSI_CSI_RE = /\x1b\[[0-?]*[ -/]*[@-~]/g;
const ANSI_SINGLE_RE = /\x1b[@-Z\\-_]/g;
const LEADING_ALT_SCREEN_RE = /^\x1b\[\?1049([hl])/;
const TRAILING_CURSOR_SYNC_RE = /(?:\x1b\[\d+;\d+H)?\x1b\[\?25[hl]$/;

function isWideCodePoint(cp: number): boolean {
  return (
    cp >= 0x1100 &&
    (cp <= 0x115f ||
      cp === 0x2329 ||
      cp === 0x232a ||
      (cp >= 0x2e80 && cp <= 0xa4cf && cp !== 0x303f) ||
      (cp >= 0xac00 && cp <= 0xd7a3) ||
      (cp >= 0xf900 && cp <= 0xfaff) ||
      (cp >= 0xfe10 && cp <= 0xfe19) ||
      (cp >= 0xfe30 && cp <= 0xfe6f) ||
      (cp >= 0xff00 && cp <= 0xff60) ||
      (cp >= 0xffe0 && cp <= 0xffe6) ||
      (cp >= 0x1f300 && cp <= 0x1f64f) ||
      (cp >= 0x1f900 && cp <= 0x1f9ff) ||
      (cp >= 0x20000 && cp <= 0x3fffd))
  );
}

function visibleCellWidth(line: string): number {
  const plain = line
    .replace(ANSI_OSC_RE, '')
    .replace(ANSI_CSI_RE, '')
    .replace(ANSI_SINGLE_RE, '');
  let width = 0;
  for (const ch of plain) {
    const cp = ch.codePointAt(0) ?? 0;
    if (cp < 0x20 || cp === 0x7f) continue;
    width += isWideCodePoint(cp) ? 2 : 1;
  }
  return width;
}

export function formatPtySnapshotChunk(
  raw: string,
  opts?: FormatPtySnapshotOptions,
): string {
  const rawStr = String(raw ?? '');
  const cursor = opts?.cursor ?? null;

  if (!cursor) {
    const altMatch = LEADING_ALT_SCREEN_RE.exec(rawStr);
    const bodyRaw = altMatch ? rawStr.slice(altMatch[0].length) : rawStr;
    const prefix = altMatch
      ? altMatch[1] === 'h'
        ? '\x1b[?1049h\x1b[2J\x1b[H'
        : '\x1b[?1049l\x1b[2J\x1b[3J\x1b[H'
      : '\x1b[2J\x1b[3J\x1b[H';
    const trimmed = bodyRaw.replace(/(?:\r?\n[ \t]*)+$/, '');
    if (!trimmed) {
      return prefix;
    }
    const normalized = trimmed.replace(/\r?\n/g, '\r\n');
    return `${prefix}${normalized}`;
  }

  const hasVisible =
    typeof cursor.visible === 'boolean' || typeof cursor.cursor_flag === 'number';
  const isVisible =
    typeof cursor.visible === 'boolean'
      ? cursor.visible
      : cursor.cursor_flag !== 0;
  const hasCoords =
    typeof cursor.x === 'number' &&
    Number.isFinite(cursor.x) &&
    typeof cursor.y === 'number' &&
    Number.isFinite(cursor.y);

  // Native PtyDaemonHost raw ring buffer snapshots (no explicit tmux x/y coordinates):
  // preserve raw stream positioning and only enforce DECTCEM cursor visibility.
  if (!hasCoords) {
    const trimmed = rawStr.replace(/(?:\r?\n[ \t]*)+$/, '');
    const normalized = trimmed ? trimmed.replace(/\r?\n/g, '\r\n') : '';
    let result = `\x1b[2J\x1b[3J\x1b[H${normalized}`;
    if (hasVisible) {
      const visSeq = isVisible ? '\x1b[?25h' : '\x1b[?25l';
      if (!result.endsWith(visSeq)) {
        result += visSeq;
      }
    }
    return result;
  }

  const cols =
    typeof opts?.cols === 'number' && Number.isFinite(opts.cols) && opts.cols > 0
      ? Math.floor(opts.cols)
      : 0;
  const rows =
    typeof opts?.rows === 'number' && Number.isFinite(opts.rows) && opts.rows > 0
      ? Math.floor(opts.rows)
      : 0;

  let cleanBody = rawStr.replace(LEADING_ALT_SCREEN_RE, '');
  cleanBody = cleanBody.replace(TRAILING_CURSOR_SYNC_RE, '');

  const rawLines = cleanBody ? cleanBody.split(/\r?\n/) : [];
  const cursorLineIdx = Math.max(0, Math.floor(cursor.y!));
  const cursorCol0 = Math.max(0, Math.floor(cursor.x!));

  let lastNonEmpty = -1;
  for (let i = rawLines.length - 1; i >= 0; i--) {
    if (rawLines[i].trim()) {
      lastNonEmpty = i;
      break;
    }
  }
  const keepCount = isVisible
    ? Math.max(lastNonEmpty + 1, Math.min(rawLines.length, cursorLineIdx + 1))
    : lastNonEmpty + 1;
  const lines = keepCount > 0 ? rawLines.slice(0, keepCount) : [];

  const visualRowsPerLine = lines.map((ln) => {
    if (cols <= 0) return 1;
    const w = visibleCellWidth(ln);
    return w > cols ? Math.ceil(w / cols) : 1;
  });
  const totalVisualRows = visualRowsPerLine.reduce((acc, n) => acc + n, 0);

  let cursorVisualRow0 = 0;
  const limit = Math.min(cursorLineIdx, lines.length);
  for (let i = 0; i < limit; i++) {
    cursorVisualRow0 += visualRowsPerLine[i];
  }
  if (cursorLineIdx > lines.length) {
    cursorVisualRow0 += cursorLineIdx - lines.length;
  }

  let targetCol = cursorCol0 + 1;
  if (cols > 0 && cursorCol0 >= cols) {
    cursorVisualRow0 += Math.floor(cursorCol0 / cols);
    targetCol = (cursorCol0 % cols) + 1;
  }
  if (cols > 0) {
    targetCol = Math.max(1, Math.min(cols, targetCol));
  }

  const scrolled = rows > 0 && totalVisualRows > rows ? totalVisualRows - rows : 0;
  const cursorAboveViewport = rows > 0 && cursorVisualRow0 < scrolled;
  let targetRow = cursorVisualRow0 - scrolled + 1;
  if (rows > 0) {
    targetRow = Math.max(1, Math.min(rows, targetRow));
  } else {
    targetRow = Math.max(1, targetRow);
  }

  const useAltScreen =
    cursor.alternate_on === true && (rows <= 0 || totalVisualRows <= rows);
  const prefix = useAltScreen
    ? '\x1b[?1049h\x1b[2J\x1b[H'
    : typeof cursor.alternate_on === 'boolean'
      ? '\x1b[?1049l\x1b[2J\x1b[3J\x1b[H'
      : '\x1b[2J\x1b[3J\x1b[H';

  const normalizedBody = lines.join('\r\n');
  const effectiveVisible = isVisible && !cursorAboveViewport;
  const visSeq = hasVisible || cursorAboveViewport ? (effectiveVisible ? '\x1b[?25h' : '\x1b[?25l') : '';
  const suffix = `\x1b[${targetRow};${targetCol}H${visSeq}`;
  return `${prefix}${normalizedBody}${suffix}`;
}

export interface DaemonClient {
  readonly serverId: string;
  getServerInfo(): Promise<ServerInfo>;
  getState(): Promise<DaemonState>;
  getModels(opts?: {
    engine?: string;
    refresh?: boolean;
  }): Promise<ModelsCatalogResponse>;
  getSessionTurns(
    sessionName: string,
    opts?: { after?: string; limit?: number },
  ): Promise<SessionTurnsResponse>;
  getSessionContext?(sessionName: string): Promise<SessionContextResponse>;
  getSessionInspector(sessionName: string): Promise<SessionInspector>;
  getFileContent(filePath: string): Promise<FileContentResponse>;
  getImagePreviewUrl?(filePath: string): string;
  sendMessage(
    sessionName: string,
    payload: { text: string; attachments?: UploadedAttachment[]; force?: boolean },
  ): Promise<{
    ok: boolean;
    via?: string;
    delivery?: string;
    slash_command?: string;
    command?: string;
    attachments?: string[];
    reply?: string;
    reason?: string;
    error?: string;
    secretary_autostart?: boolean;
    secretary_status?: string;
  }>;
  getSessionCommands?(sessionName: string): Promise<SessionCommandsResponse>;
  triggerSessionVoice?(
    sessionName: string,
    payload?: {
      action?: 'start' | 'stop' | 'toggle' | 'mute';
      mode?: 'default' | 'dictate' | 'live';
      force?: boolean;
    },
  ): Promise<SessionVoiceResponse>;
  sendTuiAction(
    sessionName: string,
    keys: string[],
  ): Promise<{ ok: boolean; tui_state?: TuiState; prompt_dialog?: TuiPromptDialog | null }>;
  answerSessionDialog(
    sessionName: string,
    payload: SessionDialogAnswerRequest,
  ): Promise<SessionDialogAnswerResponse>;
  controlSession(
    sessionName: string,
    action: WorkerControlAction,
    extra?: { model?: string; force?: boolean; note?: string },
  ): Promise<{ ok: boolean; model?: string; raw_model?: string; via?: string }>;
  spawnSession(req: SpawnSessionRequest): Promise<{ ok: boolean; session?: string }>;
  decideQueueItem(num: number, answer: string): Promise<{ ok: boolean }>;
  completeNotice(num: number): Promise<{ ok: boolean }>;
  createReminder(
    req: CreateReminderRequest,
  ): Promise<{ ok: boolean; id?: string; reminder?: ReminderItem }>;
  parseReminder?(
    req: ParseReminderRequest,
    opts?: { signal?: AbortSignal },
  ): Promise<ParseReminderResponse>;
  cancelReminder(rid: string): Promise<{ ok: boolean; id?: string }>;
  getReviewDraft(target: string): Promise<ReviewDraft | null>;
  saveReviewDraft(target: string, draft: ReviewDraft): Promise<{ ok: boolean }>;
  submitReview(payload: ReviewSubmitPayload): Promise<{
    ok: boolean;
    routed_to?: string;
    review_id?: string;
    formatted_text?: string;
    full_markdown?: string;
    secretary_autostart?: boolean;
    secretary_status?: string;
  }>;
  uploadAttachment(req: AttachmentUploadRequest): Promise<UploadedAttachment>;
  getMemory(params?: MemoryQueryParams): Promise<MemoryListResponse>;
  getMemoryItem(file: string): Promise<MemoryItemContentResponse>;
  getMemoryBrief(req: MemoryBriefRequest): Promise<MemoryBriefResponse>;
  tidySecretaryMemory(req?: TidySecretaryMemoryRequest): Promise<TidySecretaryMemoryResponse>;
  getInsights(): Promise<InsightsResponse>;
  runSimulation(req: SimRunRequest): Promise<SimRunResponse>;
  listLocales?(opts?: { includeMessages?: boolean }): Promise<DaemonLocaleListResponse>;
  getLocale?(localeId: string): Promise<DaemonLocaleItemResponse>;
  saveLocale?(
    localeId: string,
    payload: {
      name?: string;
      baseLocale?: string;
      messages: Record<string, string>;
    },
  ): Promise<DaemonLocaleItemResponse>;
  deleteLocale?(localeId: string): Promise<{ ok: boolean; id: string }>;
  getPluginWidgets?(opts?: {
    slot?: string;
    refresh?: boolean;
  }): Promise<PluginWidgetsResponse>;
  refreshPluginWidget?(
    plugin: string,
    widgetId: string,
  ): Promise<PluginWidgetRefreshResponse>;
  subscribeEvents(
    onEvent: (event: WsEventMessage) => void,
    onStatusChange?: (connected: boolean) => void,
  ): () => void;
  reconnectNow?(override?: {
    baseUrl?: string;
    wsBaseUrl?: string;
    token?: string;
  }): void;
  openPtyStream(sessionName: string, cols: number, rows: number): PtyStreamHandle;
  listShells?(): Promise<ShellListResponse>;
  createShell?(req?: CreateShellRequest): Promise<ShellCreateResponse>;
  deleteShell?(shellId: string): Promise<ShellDeleteResponse>;
  openShellStream?(
    shellId: string,
    cols: number,
    rows: number,
    opts?: { replay?: boolean },
  ): ShellStreamHandle;
}

function inferRepoName(dir: string): string {
  if (!dir) return 'workspace';
  const clean = dir.replace(/\/+$/, '');
  const parts = clean.split('/');
  const leaf = parts[parts.length - 1] || 'workspace';
  return leaf.replace(/-wt-[a-zA-Z0-9._-]+$/, '');
}

function isFiniteNumber(v: unknown): v is number {
  return typeof v === 'number' && Number.isFinite(v);
}

/**
 * Flatten nested Go daemon `session.metrics` (`SessionMetrics`) onto top-level
 * `SessionSummary` fields while preserving any valid top-level metrics already set.
 */
export function flattenSessionMetrics(session: SessionSummary): SessionSummary {
  const m = session.metrics;
  if (!m || typeof m !== 'object') {
    return session;
  }

  const pickNum = (
    topVal: number | null | undefined,
    nestedVal: number | null | undefined,
  ): number | null | undefined => {
    if (isFiniteNumber(topVal)) return topVal;
    if (isFiniteNumber(nestedVal)) return nestedVal;
    return topVal !== undefined ? topVal : nestedVal;
  };

  const context_pct = pickNum(session.context_pct, m.context_pct);
  const context_tokens = pickNum(session.context_tokens, m.context_tokens);
  const context_window = pickNum(session.context_window, m.context_window);
  const cache_hit_rate = pickNum(session.cache_hit_rate, m.cache_hit_rate);
  const tokens_total = pickNum(session.tokens_total, m.tokens_total);
  const token_breakdown =
    session.token_breakdown !== undefined && session.token_breakdown !== null
      ? session.token_breakdown
      : (m.token_breakdown ?? session.token_breakdown);

  if (
    context_pct === session.context_pct &&
    context_tokens === session.context_tokens &&
    context_window === session.context_window &&
    cache_hit_rate === session.cache_hit_rate &&
    tokens_total === session.tokens_total &&
    token_breakdown === session.token_breakdown
  ) {
    return session;
  }

  return {
    ...session,
    ...(context_pct !== undefined ? { context_pct } : {}),
    ...(context_tokens !== undefined ? { context_tokens } : {}),
    ...(context_window !== undefined ? { context_window } : {}),
    ...(cache_hit_rate !== undefined ? { cache_hit_rate } : {}),
    ...(tokens_total !== undefined ? { tokens_total } : {}),
    ...(token_breakdown !== undefined ? { token_breakdown } : {}),
  };
}

export function normalizeSessionStatus(rawSession: SessionSummary): SessionSummary {
  const flattened = flattenSessionMetrics(rawSession);
  const normalizedDialog = flattened.prompt_dialog
    ? normalizePromptDialog(flattened.prompt_dialog)
    : flattened.prompt_dialog;
  const session =
    normalizedDialog !== flattened.prompt_dialog
      ? { ...flattened, prompt_dialog: normalizedDialog }
      : flattened;
  const statusStr = String(session.status || '').trim().toLowerCase();
  const rawUpper = String(session.raw_state || '').trim().toUpperCase();
  const isAutoHandledDialog = Boolean(
    session.prompt_dialog && isAutoHandledWorkspaceTrustDialog(session.prompt_dialog, session),
  );
  const hasDialog = isAutoHandledDialog
    ? false
    : Boolean(session.pending_dialog || session.prompt_dialog);
  const needsUser = isAutoHandledDialog ? false : Boolean(session.needs_user);

  const canonicalStatus = ((): SessionSummary['status'] => {
    switch (statusStr) {
      case 'exited':
      case 'archived':
        return 'exited';
      case 'shelved':
      case 'closed':
        return 'shelved';
      case 'starting':
        return 'starting';
      case 'waiting_permission':
        return 'waiting_permission';
      case 'blocked':
        return 'blocked';
      case 'need_decision':
      case 'api_error':
      case 'failed':
      case 'error':
      case 'stuck':
      case 'needs_attention':
        return 'needs_attention';
      case 'discussing':
        return 'discussing';
      case 'running':
      case 'working':
      case 'progress':
      case 'busy':
        return 'running';
      case 'done':
        return 'done';
      case 'idle':
        return 'idle';
      default:
        return session.status;
    }
  })();

  if (isAutoHandledDialog) {
    const isTerminal = canonicalStatus === 'shelved' || canonicalStatus === 'exited';
    const nextStatus: SessionSummary['status'] = isTerminal
      ? canonicalStatus
      : canonicalStatus === 'waiting_permission' ||
          (canonicalStatus === 'needs_attention' &&
            (rawUpper === '' ||
              rawUpper === 'STARTING' ||
              rawUpper === 'WORKING' ||
              rawUpper === 'RUNNING' ||
              rawUpper === 'WAITING' ||
              rawUpper === 'PROGRESS'))
        ? session.discuss
          ? 'discussing'
          : 'running'
        : canonicalStatus;
    return {
      ...session,
      pending_dialog: false,
      needs_user: false,
      status: nextStatus,
    };
  }

  if (
    (statusStr === 'waiting' ||
      (canonicalStatus === 'needs_attention' && rawUpper === 'WAITING')) &&
    !hasDialog &&
    !needsUser
  ) {
    return {
      ...session,
      status: session.discuss ? 'discussing' : 'running',
    };
  }
  const isTerminal = canonicalStatus === 'shelved' || canonicalStatus === 'exited';
  const isAttention =
    canonicalStatus === 'waiting_permission' ||
    canonicalStatus === 'needs_attention' ||
    canonicalStatus === 'blocked';
  if (!isTerminal && !isAttention && (hasDialog || needsUser)) {
    return {
      ...session,
      status: hasDialog ? 'waiting_permission' : 'needs_attention',
    };
  }
  if (canonicalStatus !== session.status) {
    return {
      ...session,
      status: canonicalStatus,
    };
  }
  return session;
}

/**
 * Normalize both Daemon v1 `/api/state` and legacy Phase-1 `/api/state` payloads
 * into a single unified `DaemonState` shape.
 */
export function normalizeDaemonState(
  raw: Record<string, unknown>,
  fallbackServerId: string,
): DaemonState {
  if (Array.isArray(raw.sessions) && raw.server && typeof raw.server === 'object') {
    const state = raw as unknown as DaemonState;
    return {
      ...state,
      sessions: state.sessions.map(normalizeSessionStatus),
      decisions: normalizeDecisionList(state.decisions),
    };
  }

  const daemon = (raw.daemon as Record<string, unknown> | undefined) ?? {};
  const legacyWorkers = Array.isArray(raw.workers)
    ? (raw.workers as Array<Record<string, unknown>>)
    : [];

  const sessions: SessionSummary[] = [
    {
      name: 'secretary',
      role: 'secretary',
      engine: 'claude',
      model: String((raw.secretary as Record<string, unknown> | undefined)?.model || ''),
      status: (raw.secretary as Record<string, unknown> | undefined)?.busy ? 'running' : 'idle',
      dir: String(daemon.home || '~/.curia'),
      repo_name: 'curia',
      has_pty: false,
      summary: 'Secretary coordinator',
    },
    ...legacyWorkers.map((w): SessionSummary => {
      const dir = String(w.dir || '');
      const rawState = String(w.state || 'running');
      const stateStr = rawState.toLowerCase();
      const needsUser = Boolean(w.needs_user);
      const pendingDialog = Boolean(w.pending_dialog);
      let status: SessionSummary['status'] = 'running';
      if (stateStr === 'shelved' || stateStr === 'closed') status = 'shelved';
      else if (stateStr === 'exited' || stateStr === 'archived') status = 'exited';
      else if (stateStr === 'waiting_permission' || pendingDialog) status = 'waiting_permission';
      else if (
        needsUser ||
        stateStr === 'need_decision' ||
        stateStr === 'api_error' ||
        stateStr === 'failed' ||
        stateStr === 'error' ||
        stateStr === 'stuck' ||
        stateStr === 'needs_attention'
      ) {
        status = 'needs_attention';
      } else if (stateStr === 'blocked') status = 'blocked';
      else if (w.discuss) status = 'discussing';
      else if (
        stateStr === 'waiting' ||
        stateStr === 'progress' ||
        stateStr === 'starting' ||
        stateStr === 'working' ||
        stateStr === 'running'
      ) {
        status = 'running';
      } else if (stateStr === 'done') status = 'done';
      else if (!w.alive) status = 'idle';
      return {
        name: String(w.name || 'worker'),
        role: 'worker',
        engine: String(w.agent || 'claude'),
        model: String(w.model || ''),
        status,
        raw_state: rawState,
        ...(needsUser ? { needs_user: true } : {}),
        ...(pendingDialog ? { pending_dialog: true } : {}),
        dir,
        repo_name: inferRepoName(dir),
        ...(w.host ? { host: String(w.host) } : {}),
        ...(w.host_alias ? { host_alias: String(w.host_alias) } : {}),
        discuss: Boolean(w.discuss),
        delegated_by: String(w.delegated_by || ''),
        has_pty: Boolean(w.has_pty),
      };
    }),
  ];

  const decisions = normalizeDecisionList(raw.decisions);
  const todos = Array.isArray(raw.todos) ? (raw.todos as TodoItem[]) : [];

  return {
    server: {
      server_id: fallbackServerId,
      hostname: String(daemon.host || fallbackServerId),
      platform: 'linux',
      version: 'v1-compat',
      home: String(daemon.home || '~/.curia'),
      daemon_url: String(daemon.url || ''),
    },
    sessions,
    decisions,
    todos,
    reminders: Array.isArray(raw.reminders) ? (raw.reminders as DaemonState['reminders']) : [],
    updated_at: new Date().toISOString(),
  };
}

export class HttpDaemonClient implements DaemonClient {
  readonly serverId: string;
  private baseUrl: string;
  private wsBaseUrl: string;
  private token: string;
  private activeReconnectNow: ((forceReplace?: boolean) => void) | null = null;

  constructor(params: {
    serverId: string;
    baseUrl: string;
    wsBaseUrl?: string;
    token: string;
  }) {
    this.serverId = params.serverId;
    this.baseUrl = params.baseUrl.replace(/\/+$/, '');
    this.wsBaseUrl = (params.wsBaseUrl || this.baseUrl.replace(/^http/i, 'ws')).replace(
      /\/+$/,
      '',
    );
    this.token = params.token;
  }

  private async request<T>(
    method: 'GET' | 'POST' | 'PUT' | 'DELETE',
    path: string,
    body?: unknown,
    opts?: { signal?: AbortSignal },
  ): Promise<T> {
    const headers: Record<string, string> = {};
    if (this.token) {
      headers.Authorization = `Bearer ${this.token}`;
    }
    if (body !== undefined) {
      headers['Content-Type'] = 'application/json';
    }
    const resp = await fetch(`${this.baseUrl}${path}`, {
      method,
      headers,
      body: body !== undefined ? JSON.stringify(body) : undefined,
      signal: opts?.signal,
    });
    if (!resp.ok) {
      const text = await resp.text().catch(() => resp.statusText);
      throw new DaemonHttpError(resp.status, path, text);
    }
    return (await resp.json()) as T;
  }

  async getServerInfo(): Promise<ServerInfo> {
    return this.request<ServerInfo>('GET', '/api/server/info');
  }

  async getState(): Promise<DaemonState> {
    const raw = await this.request<Record<string, unknown>>('GET', '/api/state');
    return normalizeDaemonState(raw, this.serverId);
  }

  async getModels(opts?: {
    engine?: string;
    refresh?: boolean;
  }): Promise<ModelsCatalogResponse> {
    const qs = new URLSearchParams();
    if (opts?.engine) qs.set('engine', opts.engine);
    if (opts?.refresh) qs.set('refresh', '1');
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    return this.request<ModelsCatalogResponse>('GET', `/api/models${suffix}`);
  }

  async getSessionTurns(
    sessionName: string,
    opts?: { after?: string; limit?: number },
  ): Promise<SessionTurnsResponse> {
    const qs = new URLSearchParams();
    if (opts?.after) qs.set('after', opts.after);
    if (opts?.limit) qs.set('limit', String(opts.limit));
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    const res = await this.request<SessionTurnsResponse>(
      'GET',
      `/api/sessions/${encodeURIComponent(sessionName)}/turns${suffix}`,
    );
    const nextTui = normalizeTuiState(res.tui_state);
    if (nextTui && nextTui !== res.tui_state) {
      return { ...res, tui_state: nextTui };
    }
    return res;
  }

  async getSessionContext(sessionName: string): Promise<SessionContextResponse> {
    return this.request<SessionContextResponse>(
      'GET',
      `/api/sessions/${encodeURIComponent(sessionName)}/context`,
    );
  }

  async getSessionInspector(sessionName: string): Promise<SessionInspector> {
    return this.request<SessionInspector>(
      'GET',
      `/api/sessions/${encodeURIComponent(sessionName)}/inspector`,
    );
  }

  async getFileContent(filePath: string): Promise<FileContentResponse> {
    return this.request<FileContentResponse>(
      'GET',
      `/api/files/content?path=${encodeURIComponent(filePath)}`,
    );
  }

  getImagePreviewUrl(filePath: string): string {
    const clean = String(filePath || '').trim();
    if (!clean) return '';
    if (/^(?:data:image\/(?:png|jpe?g|webp|gif);|blob:)/i.test(clean)) return clean;
    if (/^data:/i.test(clean)) return '';
    const qs = new URLSearchParams({ path: clean });
    if (this.token) {
      qs.set('token', this.token);
    }
    return `${this.baseUrl}/api/files/image?${qs.toString()}`;
  }

  async sendMessage(
    sessionName: string,
    payload: { text: string; attachments?: UploadedAttachment[]; force?: boolean },
  ): Promise<{
    ok: boolean;
    via?: string;
    delivery?: string;
    slash_command?: string;
    command?: string;
    attachments?: string[];
    reply?: string;
    reason?: string;
    error?: string;
  }> {
    return this.request<{
      ok: boolean;
      via?: string;
      delivery?: string;
      slash_command?: string;
      command?: string;
      attachments?: string[];
      reply?: string;
      reason?: string;
      error?: string;
      secretary_autostart?: boolean;
      secretary_status?: string;
    }>(
      'POST',
      `/api/sessions/${encodeURIComponent(sessionName)}/send`,
      payload,
    );
  }

  async getSessionCommands(sessionName: string): Promise<SessionCommandsResponse> {
    return this.request<SessionCommandsResponse>(
      'GET',
      `/api/sessions/${encodeURIComponent(sessionName)}/commands`,
    );
  }

  async triggerSessionVoice(
    sessionName: string,
    payload?: {
      action?: 'start' | 'stop' | 'toggle' | 'mute';
      mode?: 'default' | 'dictate' | 'live';
      force?: boolean;
    },
  ): Promise<SessionVoiceResponse> {
    return this.request<SessionVoiceResponse>(
      'POST',
      `/api/sessions/${encodeURIComponent(sessionName)}/voice`,
      payload ?? { action: 'toggle' },
    );
  }

  async sendTuiAction(
    sessionName: string,
    keys: string[],
  ): Promise<{ ok: boolean; tui_state?: TuiState; prompt_dialog?: TuiPromptDialog | null }> {
    const normalizedKeys = normalizeTuiKeys(keys);
    const res = await this.request<{ ok: boolean; tui_state?: TuiState; prompt_dialog?: TuiPromptDialog | null }>(
      'POST',
      `/api/sessions/${encodeURIComponent(sessionName)}/tui-action`,
      { keys: normalizedKeys },
    );
    return {
      ...res,
      ...(res.tui_state ? { tui_state: normalizeTuiState(res.tui_state) } : {}),
      ...(res.prompt_dialog !== undefined
        ? { prompt_dialog: normalizePromptDialog(res.prompt_dialog) }
        : {}),
    };
  }

  async answerSessionDialog(
    sessionName: string,
    payload: SessionDialogAnswerRequest,
  ): Promise<SessionDialogAnswerResponse> {
    const normalizedPayload: SessionDialogAnswerRequest =
      payload.keys !== undefined
        ? { ...payload, keys: normalizeTuiKeys(payload.keys) }
        : payload;
    const res = await this.request<SessionDialogAnswerResponse>(
      'POST',
      `/api/sessions/${encodeURIComponent(sessionName)}/dialog`,
      normalizedPayload,
    );
    return {
      ...res,
      ...(res.tui_state ? { tui_state: normalizeTuiState(res.tui_state) } : {}),
      ...(res.prompt_dialog !== undefined
        ? { prompt_dialog: normalizePromptDialog(res.prompt_dialog) }
        : {}),
    };
  }

  async controlSession(
    sessionName: string,
    action: WorkerControlAction,
    extra?: { model?: string; force?: boolean; note?: string },
  ): Promise<{ ok: boolean; model?: string; raw_model?: string; via?: string }> {
    return this.request<{ ok: boolean; model?: string; raw_model?: string; via?: string }>(
      'POST',
      `/api/sessions/${encodeURIComponent(sessionName)}/control`,
      { action, ...(extra ?? {}) },
    );
  }

  async spawnSession(req: SpawnSessionRequest): Promise<{ ok: boolean; session?: string }> {
    return this.request<{ ok: boolean; session?: string }>('POST', '/api/sessions/spawn', req);
  }

  async decideQueueItem(num: number, answer: string): Promise<{ ok: boolean }> {
    return this.request<{ ok: boolean }>('POST', `/api/queue/${num}/decide`, { answer });
  }

  async completeNotice(num: number): Promise<{ ok: boolean }> {
    return this.request<{ ok: boolean }>('POST', `/api/notices/${num}/done`, {});
  }

  async createReminder(
    req: CreateReminderRequest,
  ): Promise<{ ok: boolean; id?: string; reminder?: ReminderItem }> {
    return this.request<{ ok: boolean; id?: string; reminder?: ReminderItem }>(
      'POST',
      '/api/reminders',
      req,
    );
  }

  async parseReminder(
    req: ParseReminderRequest,
    opts?: { signal?: AbortSignal },
  ): Promise<ParseReminderResponse> {
    return this.request<ParseReminderResponse>(
      'POST',
      '/api/reminders/parse',
      req,
      opts,
    );
  }

  async cancelReminder(rid: string): Promise<{ ok: boolean; id?: string }> {
    return this.request<{ ok: boolean; id?: string }>(
      'DELETE',
      `/api/reminders/${encodeURIComponent(rid)}`,
    );
  }

  async getReviewDraft(target: string): Promise<ReviewDraft | null> {
    try {
      const resp = await this.request<{ draft?: ReviewDraft | null } | ReviewDraft>(
        'GET',
        `/api/reviews/drafts?target=${encodeURIComponent(target)}`,
      );
      if ('draft' in resp) return resp.draft ?? null;
      return resp as ReviewDraft;
    } catch {
      return null;
    }
  }

  async saveReviewDraft(target: string, draft: ReviewDraft): Promise<{ ok: boolean }> {
    return this.request<{ ok: boolean }>(
      'PUT',
      `/api/reviews/drafts/${encodeURIComponent(target)}`,
      draft,
    );
  }

  async submitReview(payload: ReviewSubmitPayload): Promise<{
    ok: boolean;
    routed_to?: string;
    review_id?: string;
    formatted_text?: string;
    full_markdown?: string;
    secretary_autostart?: boolean;
    secretary_status?: string;
  }> {
    return this.request<{
      ok: boolean;
      routed_to?: string;
      review_id?: string;
      formatted_text?: string;
      full_markdown?: string;
      secretary_autostart?: boolean;
      secretary_status?: string;
    }>(
      'POST',
      '/api/reviews/submit',
      payload,
    );
  }

  async uploadAttachment(req: AttachmentUploadRequest): Promise<UploadedAttachment> {
    return this.request<UploadedAttachment>('POST', '/api/attachments', req);
  }

  async getMemory(params?: MemoryQueryParams): Promise<MemoryListResponse> {
    const qs = new URLSearchParams();
    if (params?.q) qs.set('q', params.q);
    if (params?.project) qs.set('project', params.project);
    if (params?.type) qs.set('type', params.type);
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    return this.request<MemoryListResponse>('GET', `/api/memory${suffix}`);
  }

  async getMemoryItem(file: string): Promise<MemoryItemContentResponse> {
    return this.request<MemoryItemContentResponse>(
      'GET',
      `/api/memory/item?file=${encodeURIComponent(file)}`,
    );
  }

  async getMemoryBrief(req: MemoryBriefRequest): Promise<MemoryBriefResponse> {
    return this.request<MemoryBriefResponse>('POST', '/api/memory/brief', req);
  }

  async tidySecretaryMemory(
    req?: TidySecretaryMemoryRequest,
  ): Promise<TidySecretaryMemoryResponse> {
    return this.request<TidySecretaryMemoryResponse>('POST', '/api/memory/tidy', {
      rotate_session: req?.rotate_session ?? true,
    });
  }

  async getInsights(): Promise<InsightsResponse> {
    return this.request<InsightsResponse>('GET', '/api/insights');
  }

  async runSimulation(req: SimRunRequest): Promise<SimRunResponse> {
    return this.request<SimRunResponse>('POST', '/api/sim/run', req);
  }

  async listLocales(opts?: {
    includeMessages?: boolean;
  }): Promise<DaemonLocaleListResponse> {
    const suffix = opts?.includeMessages ? '?include_messages=1' : '';
    return this.request<DaemonLocaleListResponse>('GET', `/api/locales${suffix}`);
  }

  async getLocale(localeId: string): Promise<DaemonLocaleItemResponse> {
    return this.request<DaemonLocaleItemResponse>(
      'GET',
      `/api/locales/${encodeURIComponent(localeId)}`,
    );
  }

  async saveLocale(
    localeId: string,
    payload: {
      name?: string;
      baseLocale?: string;
      messages: Record<string, string>;
    },
  ): Promise<DaemonLocaleItemResponse> {
    return this.request<DaemonLocaleItemResponse>(
      'PUT',
      `/api/locales/${encodeURIComponent(localeId)}`,
      payload,
    );
  }

  async deleteLocale(localeId: string): Promise<{ ok: boolean; id: string }> {
    return this.request<{ ok: boolean; id: string }>(
      'DELETE',
      `/api/locales/${encodeURIComponent(localeId)}`,
    );
  }

  reconnectNow(override?: {
    baseUrl?: string;
    wsBaseUrl?: string;
    token?: string;
  }): void {
    let endpointChanged = false;
    if (override?.baseUrl) {
      const nextBase = override.baseUrl.replace(/\/+$/, '');
      const nextWs = (
        override.wsBaseUrl || nextBase.replace(/^http/i, 'ws')
      ).replace(/\/+$/, '');
      if (nextBase !== this.baseUrl || nextWs !== this.wsBaseUrl) {
        this.baseUrl = nextBase;
        this.wsBaseUrl = nextWs;
        endpointChanged = true;
      }
    } else if (override?.wsBaseUrl) {
      const nextWs = override.wsBaseUrl.replace(/\/+$/, '');
      if (nextWs !== this.wsBaseUrl) {
        this.wsBaseUrl = nextWs;
        endpointChanged = true;
      }
    }
    if (override?.token !== undefined && override.token !== this.token) {
      this.token = override.token;
      endpointChanged = true;
    }
    this.activeReconnectNow?.(endpointChanged);
  }

  subscribeEvents(
    onEvent: (event: WsEventMessage) => void,
    onStatusChange?: (connected: boolean) => void,
  ): () => void {
    let closed = false;
    let ws: WebSocket | null = null;
    let sinceId = '';
    let lastDaemonInstanceId = '';
    let retryMs = 1000;
    let timer: ReturnType<typeof setTimeout> | null = null;

    const scheduleReconnect = () => {
      if (closed) return;
      if (timer) {
        clearTimeout(timer);
        timer = null;
      }
      timer = setTimeout(() => {
        timer = null;
        retryMs = Math.min(retryMs * 1.8, 15000);
        connect();
      }, retryMs);
    };

    const connect = () => {
      if (closed) return;
      if (timer) {
        clearTimeout(timer);
        timer = null;
      }
      const qs = new URLSearchParams();
      if (sinceId) qs.set('since_id', sinceId);
      if (this.token) qs.set('token', this.token);
      const url = `${this.wsBaseUrl}/ws/events?${qs.toString()}`;

      let sock: WebSocket;
      try {
        sock = new WebSocket(url);
      } catch {
        onStatusChange?.(false);
        scheduleReconnect();
        return;
      }
      ws = sock;
      let sockClosed = false;

      sock.onopen = () => {
        if (closed || ws !== sock) return;
        retryMs = 1000;
        onStatusChange?.(true);
      };

      sock.onmessage = (ev) => {
        if (closed || ws !== sock) return;
        try {
          const parsed = JSON.parse(String(ev.data)) as WsEventMessage;
          if (parsed.type === 'hello') {
            const payload =
              parsed.payload && typeof parsed.payload === 'object'
                ? (parsed.payload as Record<string, unknown>)
                : null;
            const incomingInstanceId =
              typeof payload?.daemon_instance_id === 'string'
                ? payload.daemon_instance_id.trim()
                : '';
            const isReset = payload?.reset === true;
            const instanceChanged = Boolean(
              lastDaemonInstanceId &&
                incomingInstanceId &&
                incomingInstanceId !== lastDaemonInstanceId,
            );
            if (incomingInstanceId) {
              lastDaemonInstanceId = incomingInstanceId;
            }
            if (isReset || instanceChanged) {
              sinceId = '';
            } else if (parsed.id !== undefined) {
              sinceId = String(parsed.id);
            }
            onEvent(parsed);
            return;
          }
          if (parsed.id !== undefined) {
            sinceId = String(parsed.id);
          }
          onEvent(parsed);
        } catch {
          // ignore malformed event frame
        }
      };

      sock.onclose = () => {
        if (sockClosed) return;
        sockClosed = true;
        if (closed || ws !== sock) return;
        ws = null;
        onStatusChange?.(false);
        scheduleReconnect();
      };

      sock.onerror = () => {
        if (closed || ws !== sock) return;
        try {
          sock.close();
        } catch {
          // ignore
        }
      };
    };

    const triggerReconnectNow = (forceReplace = false) => {
      if (closed) return;
      if (timer) {
        clearTimeout(timer);
        timer = null;
      }
      retryMs = 1000;
      sinceId = '';
      if (ws) {
        const cur = ws;
        if (
          !forceReplace &&
          (cur.readyState === WebSocket.OPEN || cur.readyState === WebSocket.CONNECTING)
        ) {
          return;
        }
        ws = null;
        try {
          cur.close();
        } catch {
          // ignore
        }
      }
      connect();
    };

    this.activeReconnectNow = triggerReconnectNow;
    connect();

    return () => {
      closed = true;
      if (this.activeReconnectNow === triggerReconnectNow) {
        this.activeReconnectNow = null;
      }
      if (timer) {
        clearTimeout(timer);
        timer = null;
      }
      const cur = ws;
      ws = null;
      cur?.close();
    };
  }

  openPtyStream(sessionName: string, cols: number, rows: number): PtyStreamHandle {
    let currentCols = Number.isFinite(cols) && cols > 0 ? Math.floor(cols) : 110;
    let currentRows = Number.isFinite(rows) && rows > 0 ? Math.floor(rows) : 24;
    let lastSentCols = currentCols;
    let lastSentRows = currentRows;
    let pendingResize = false;

    const qs = new URLSearchParams({
      cols: String(currentCols),
      rows: String(currentRows),
    });
    if (this.token) qs.set('token', this.token);
    const url = `${this.wsBaseUrl}/ws/pty/${encodeURIComponent(sessionName)}?${qs.toString()}`;

    const outListeners = new Set<(chunk: string) => void>();
    const closeListeners = new Set<() => void>();
    const openListeners = new Set<() => void>();
    const paneSizeListeners = new Set<(info: PtyPaneSizeInfo) => void>();
    const ws = new WebSocket(url);

    ws.onopen = () => {
      if (pendingResize && ws.readyState === WebSocket.OPEN) {
        pendingResize = false;
        if (currentCols !== lastSentCols || currentRows !== lastSentRows) {
          lastSentCols = currentCols;
          lastSentRows = currentRows;
          ws.send(JSON.stringify({ type: 'resize', cols: currentCols, rows: currentRows }));
        }
      }
      for (const l of openListeners) l();
    };

    ws.onmessage = (ev) => {
      if (typeof ev.data === 'string') {
        try {
          const parsed = JSON.parse(ev.data) as {
            type?: string;
            data?: string;
            cursor?: PtyCursorState | null;
            cols?: number;
            rows?: number;
            resized_by_drawer?: boolean;
            session?: {
              pane_cols?: number;
              pane_rows?: number;
              resized_by_drawer?: boolean;
            } | null;
          };
          if (parsed && parsed.type === 'pane_size') {
            const pc = Number(parsed.cols);
            const pr = Number(parsed.rows);
            if (Number.isFinite(pc) && pc > 0 && Number.isFinite(pr) && pr > 0) {
              const info: PtyPaneSizeInfo = {
                cols: Math.floor(pc),
                rows: Math.floor(pr),
                resizedByDrawer: Boolean(parsed.resized_by_drawer),
              };
              for (const l of paneSizeListeners) l(info);
            }
            return;
          }
          if (parsed && typeof parsed.data === 'string') {
            if (parsed.type === 'snapshot') {
              const rawPaneCols = parsed.session?.pane_cols ?? parsed.cursor?.pane_width;
              const rawPaneRows = parsed.session?.pane_rows ?? parsed.cursor?.pane_height;
              const paneCols =
                typeof rawPaneCols === 'number' && Number.isFinite(rawPaneCols) && rawPaneCols > 0
                  ? Math.floor(rawPaneCols)
                  : 0;
              const paneRows =
                typeof rawPaneRows === 'number' && Number.isFinite(rawPaneRows) && rawPaneRows > 0
                  ? Math.floor(rawPaneRows)
                  : 0;
              const resizedByDrawer =
                typeof parsed.session?.resized_by_drawer === 'boolean'
                  ? parsed.session.resized_by_drawer
                  : true;
              if (paneCols > 0 && paneRows > 0) {
                const info: PtyPaneSizeInfo = {
                  cols: paneCols,
                  rows: paneRows,
                  resizedByDrawer,
                };
                for (const l of paneSizeListeners) l(info);
              }
              const snapCols = !resizedByDrawer && paneCols > 0 ? paneCols : currentCols;
              const snapRows = !resizedByDrawer && paneRows > 0 ? paneRows : currentRows;
              const formatted = formatPtySnapshotChunk(parsed.data, {
                cursor: parsed.cursor ?? null,
                cols: snapCols,
                rows: snapRows,
              });
              for (const l of outListeners) l(formatted);
              return;
            }
            if (parsed.type === 'output') {
              for (const l of outListeners) l(parsed.data);
              return;
            }
          }
        } catch {
          // raw text frame fallback
        }
        for (const l of outListeners) l(ev.data);
      }
    };

    ws.onclose = () => {
      pendingResize = false;
      const toNotify = Array.from(closeListeners);
      outListeners.clear();
      openListeners.clear();
      paneSizeListeners.clear();
      closeListeners.clear();
      ws.onopen = null;
      ws.onmessage = null;
      ws.onclose = null;
      for (const l of toNotify) l();
    };

    return {
      sendInput(data: string) {
        if (ws.readyState === WebSocket.OPEN) {
          ws.send(JSON.stringify({ type: 'input', data }));
        }
      },
      sendResize(nextCols: number, nextRows: number) {
        if (
          !Number.isFinite(nextCols) ||
          !Number.isFinite(nextRows) ||
          nextCols <= 0 ||
          nextRows <= 0
        ) {
          return;
        }
        const safeCols = Math.floor(nextCols);
        const safeRows = Math.floor(nextRows);
        currentCols = safeCols;
        currentRows = safeRows;
        if (ws.readyState === WebSocket.OPEN) {
          pendingResize = false;
          if (safeCols === lastSentCols && safeRows === lastSentRows) {
            return;
          }
          lastSentCols = safeCols;
          lastSentRows = safeRows;
          ws.send(JSON.stringify({ type: 'resize', cols: safeCols, rows: safeRows }));
        } else if (ws.readyState === WebSocket.CONNECTING) {
          pendingResize = safeCols !== lastSentCols || safeRows !== lastSentRows;
        }
      },
      close() {
        pendingResize = false;
        ws.close();
      },
      onOutput(listener) {
        outListeners.add(listener);
        return () => outListeners.delete(listener);
      },
      onClose(listener) {
        closeListeners.add(listener);
        return () => closeListeners.delete(listener);
      },
      onOpen(listener) {
        openListeners.add(listener);
        if (ws.readyState === WebSocket.OPEN) {
          listener();
        }
        return () => openListeners.delete(listener);
      },
      onPaneSize(listener) {
        paneSizeListeners.add(listener);
        return () => paneSizeListeners.delete(listener);
      },
    };
  }

  async listShells(): Promise<ShellListResponse> {
    return this.request<ShellListResponse>('GET', '/api/shells');
  }

  async createShell(req: CreateShellRequest = {}): Promise<ShellCreateResponse> {
    return this.request<ShellCreateResponse>('POST', '/api/shells', req);
  }

  async deleteShell(shellId: string): Promise<ShellDeleteResponse> {
    return this.request<ShellDeleteResponse>(
      'DELETE',
      `/api/shells/${encodeURIComponent(shellId)}`,
    );
  }

  async getPluginWidgets(opts?: {
    slot?: string;
    refresh?: boolean;
  }): Promise<PluginWidgetsResponse> {
    const qs = new URLSearchParams();
    if (opts?.slot) qs.set('slot', opts.slot);
    if (opts?.refresh) qs.set('refresh', '1');
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    return this.request<PluginWidgetsResponse>('GET', `/api/plugins/widgets${suffix}`);
  }

  async refreshPluginWidget(
    plugin: string,
    widgetId: string,
  ): Promise<PluginWidgetRefreshResponse> {
    return this.request<PluginWidgetRefreshResponse>(
      'POST',
      `/api/plugins/widgets/${encodeURIComponent(plugin)}/${encodeURIComponent(widgetId)}/refresh`,
      {},
    );
  }

  openShellStream(
    shellId: string,
    cols: number,
    rows: number,
    opts?: { replay?: boolean },
  ): ShellStreamHandle {
    const qs = new URLSearchParams({
      cols: String(cols),
      rows: String(rows),
    });
    if (opts?.replay === false) {
      qs.set('replay', '0');
    }
    if (this.token) qs.set('token', this.token);
    const url = `${this.wsBaseUrl}/ws/shell/${encodeURIComponent(shellId)}?${qs.toString()}`;

    const outListeners = new Set<(chunk: string | Uint8Array) => void>();
    const closeListeners = new Set<() => void>();
    const openListeners = new Set<() => void>();
    const exitListeners = new Set<(exitCode: number | null) => void>();
    const readyListeners = new Set<(shell: InteractiveShellSession) => void>();
    const ws = new WebSocket(url);
    ws.binaryType = 'arraybuffer';
    const encoder = new TextEncoder();

    ws.onopen = () => {
      for (const l of openListeners) l();
    };

    ws.onmessage = (ev) => {
      if (ev.data instanceof ArrayBuffer) {
        const bytes = new Uint8Array(ev.data);
        for (const l of outListeners) l(bytes);
        return;
      }
      if (typeof ev.data === 'string') {
        try {
          const parsed = JSON.parse(ev.data) as {
            type?: string;
            data?: string;
            shell?: InteractiveShellSession;
            exit_code?: number | null;
          };
          if (parsed?.type === 'ready' && parsed.shell) {
            for (const l of readyListeners) l(parsed.shell);
            return;
          }
          if (parsed?.type === 'exit') {
            const code = typeof parsed.exit_code === 'number' ? parsed.exit_code : null;
            for (const l of exitListeners) l(code);
            return;
          }
          if (parsed?.type === 'pong') {
            return;
          }
          if (parsed && typeof parsed.data === 'string') {
            if (parsed.type === 'output' || parsed.type === 'snapshot') {
              for (const l of outListeners) l(parsed.data);
              return;
            }
          }
        } catch {
          // raw text frame fallback
        }
        for (const l of outListeners) l(ev.data);
      }
    };

    ws.onclose = () => {
      for (const l of closeListeners) l();
    };

    return {
      sendInput(data: string | Uint8Array) {
        if (ws.readyState !== WebSocket.OPEN) return;
        if (data instanceof Uint8Array) {
          ws.send(data);
        } else {
          ws.send(encoder.encode(data));
        }
      },
      sendResize(nextCols: number, nextRows: number) {
        if (ws.readyState === WebSocket.OPEN) {
          ws.send(JSON.stringify({ type: 'resize', cols: nextCols, rows: nextRows }));
        }
      },
      close() {
        ws.close();
      },
      onOutput(listener) {
        outListeners.add(listener);
        return () => outListeners.delete(listener);
      },
      onClose(listener) {
        closeListeners.add(listener);
        return () => closeListeners.delete(listener);
      },
      onOpen(listener) {
        openListeners.add(listener);
        if (ws.readyState === WebSocket.OPEN) {
          listener();
        }
        return () => openListeners.delete(listener);
      },
      onExit(listener) {
        exitListeners.add(listener);
        return () => exitListeners.delete(listener);
      },
      onReady(listener) {
        readyListeners.add(listener);
        return () => readyListeners.delete(listener);
      },
    };
  }
}
