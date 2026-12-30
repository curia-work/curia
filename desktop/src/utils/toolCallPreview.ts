import type { ToolCallItem } from '../types/protocol';

export type NormalizedToolStatus = 'running' | 'done' | 'error';

export type ToolCategory =
  | 'shell'
  | 'read'
  | 'write'
  | 'edit'
  | 'search'
  | 'subagent'
  | 'plan'
  | 'other';

export type ToolTranslateFn = (
  key: string,
  params?: Record<string, string | number>,
) => string;

export interface ResolvedToolCallDisplay {
  status: NormalizedToolStatus;
  category: ToolCategory;
  toolTag: string;
  purpose: string;
  hasExplicitPurpose: boolean;
  detail: string;
  fullDetail: string;
  isDetailTruncated: boolean;
  outputPreview: string;
  isSubtask: boolean;
  rawName: string;
}

const MAX_INLINE_DETAIL_CHARS = 120;
const MAX_INLINE_PATH_CHARS = 80;

const SUBTASK_TOOL_NAMES = new Set([
  'invoke_subagent',
  'agent',
  'task',
  'delegate',
  'spawn_agent',
  'subagent',
  'swarm',
]);

const SHELL_TOOL_NAMES = new Set([
  'run_command',
  'bash',
  'shell',
  'shell_command',
  'exec_command',
  'local_shell_call',
]);

const READ_TOOL_NAMES = new Set([
  'read_file',
  'read',
  'view_file',
  'view_file_outline',
  'view_code_item',
]);

const WRITE_TOOL_NAMES = new Set([
  'write_file',
  'write',
  'write_to_file',
  'create_file',
]);

const EDIT_TOOL_NAMES = new Set([
  'edit_file',
  'edit',
  'multi_edit',
  'replace_file_content',
  'multi_replace_file_content',
  'apply_patch',
]);

const SEARCH_WEB_TOOL_NAMES = new Set([
  'search_web',
  'websearch',
  'web_search',
]);

const GREP_TOOL_NAMES = new Set(['grep', 'grep_search', 'ripgrep']);

const GLOB_TOOL_NAMES = new Set(['glob', 'find_by_name']);

const LIST_DIR_TOOL_NAMES = new Set(['list_dir', 'ls']);

const FETCH_URL_TOOL_NAMES = new Set([
  'webfetch',
  'web_fetch',
  'read_url_content',
]);

const PLAN_TOOL_NAMES = new Set([
  'update_steps',
  'todowrite',
  'update_plan',
  'taskcreate',
  'taskupdate',
]);

// Canonical English default purposes produced by the backend so the UI translates them
// cleanly into the active locale without hardcoding English labels.
const CANONICAL_PURPOSE_TO_I18N_KEY: Record<string, string> = {
  'run command': 'stream.toolActionRunCommand',
  'read file': 'stream.toolActionReadFile',
  'write file': 'stream.toolActionWriteFile',
  'edit file': 'stream.toolActionEditFile',
  'search web': 'stream.toolActionSearchWeb',
  'search content': 'stream.toolActionSearchContent',
  'find files': 'stream.toolActionFindFiles',
  'list directory': 'stream.toolActionListDir',
  'fetch url': 'stream.toolActionFetchUrl',
  'invoke subagent': 'stream.toolActionSubagent',
  'run subagent': 'stream.toolActionSubagent',
  swarm: 'stream.toolActionSwarm',
  'update steps': 'stream.toolActionUpdateSteps',
  'update plan': 'stream.toolActionUpdatePlan',
  'create task': 'stream.toolActionCreateTask',
  'update task': 'stream.toolActionUpdateTask',
  'schedule task': 'stream.toolActionSchedule',
  'run workflow': 'stream.toolActionWorkflow',
  'send message': 'stream.toolActionSendMessage',
  'ask user': 'stream.toolActionAskQuestion',
  'manage task': 'stream.toolActionManageTask',
};

const REDACT_QUOTED_SINGLE_HEADER_RE =
  /(')(Authorization\s*:\s*(?:(?:Bearer|Basic|Token)\s+)?|(?:X-API-Key|Private-Token|Cookie)\s*:\s*)[^']+(')/gi;
const REDACT_QUOTED_DOUBLE_HEADER_RE =
  /(")(Authorization\s*:\s*(?:(?:Bearer|Basic|Token)\s+)?|(?:X-API-Key|Private-Token|Cookie)\s*:\s*)[^"]+(")/gi;
const REDACT_HEADER_RE =
  /\b(Authorization\s*:\s*(?:(?:Bearer|Basic|Token)\s+)?|(?:X-API-Key|Private-Token|Cookie)\s*:\s*)(?:'[^']*'|"[^"]*"|[^\s;'"]+)/gi;
const REDACT_BEARER_RE = /\b(Bearer)(\s+)[A-Za-z0-9._~+/=-]{8,}/gi;
const REDACT_CURL_USER_RE =
  /(^|\s)(-u|--user)(?:\s+|=)(?:'[^':]*:(?:[^'/]|\/[^'/])[^']*'|"[^":]*:(?:[^"/]|\/[^"/])[^"]*"|[^\s'":]+:(?:[^/\s'"]|\/[^/\s'"])[^\s'"]*)/gi;
const REDACT_SENSITIVE_KV_RE =
  /(^|[\s;&|?(])([A-Za-z0-9_]*(?:TOKEN|SECRET|API_?KEY|PASSWORD|PASSWD|AUTH_?KEY|ACCESS_?KEY|PRIVATE_?KEY|SECRET_?KEY|COOKIE)(?:_?(?:VALUE|VAL))?)(\s*=\s*)(?:'[^']*'|"[^"]*"|[^\s;&|'")]+)/gi;
const REDACT_FLAG_SECRET_RE =
  /(--(?:token|api-key|apikey|secret|password|passwd|auth-token|access-token|private-token|bearer|cookie))(?:\s+|=)(?:'[^']*'|"[^"]*"|[^\s;&|'"]+)/gi;
const REDACT_KNOWN_KEY_RE =
  /(?:\bsk-[A-Za-z0-9_-]{12,}|\bgh[pousr]_[A-Za-z0-9_]{12,}|\bgithub_pat_[A-Za-z0-9_]{12,}|\bglpat-[A-Za-z0-9_-]{12,}|\bAIza[0-9A-Za-z_-]{20,}|\bxox[baprs]-[0-9A-Za-z-]{10,})/g;
const REDACT_URL_CREDS_RE =
  /([A-Za-z][A-Za-z0-9+.-]*:\/\/)([^/\s:@'"]*):([^/\s@'"]+)@/g;

export function canonicalToolBaseName(name: string): string {
  const n = String(name || '').trim().toLowerCase();
  const colonIdx = n.lastIndexOf(':');
  if (colonIdx >= 0 && colonIdx + 1 < n.length) {
    return n.slice(colonIdx + 1);
  }
  return n;
}

export function isSubtaskToolName(name: string): boolean {
  return SUBTASK_TOOL_NAMES.has(canonicalToolBaseName(name));
}

export function normalizeToolCallStatus(tc: ToolCallItem): NormalizedToolStatus {
  if (tc.is_error === true) return 'error';
  const raw = String(tc.status || '').trim().toLowerCase();
  switch (raw) {
    case 'error':
    case 'failed':
    case 'fail':
    case 'cancelled':
    case 'canceled':
      return 'error';
    case 'done':
    case 'completed':
    case 'complete':
    case 'success':
    case 'ok':
      return 'done';
    case 'running':
    case 'in_progress':
    case 'pending':
    case 'started':
    case 'executing':
      return 'running';
    default:
      return tc.output_preview || tc.result_preview ? 'done' : 'running';
  }
}

export function classifyToolCategory(name: string): ToolCategory {
  const base = canonicalToolBaseName(name);
  if (SHELL_TOOL_NAMES.has(base)) return 'shell';
  if (READ_TOOL_NAMES.has(base)) return 'read';
  if (WRITE_TOOL_NAMES.has(base)) return 'write';
  if (EDIT_TOOL_NAMES.has(base)) return 'edit';
  if (
    SEARCH_WEB_TOOL_NAMES.has(base) ||
    GREP_TOOL_NAMES.has(base) ||
    GLOB_TOOL_NAMES.has(base) ||
    LIST_DIR_TOOL_NAMES.has(base) ||
    FETCH_URL_TOOL_NAMES.has(base)
  ) {
    return 'search';
  }
  if (SUBTASK_TOOL_NAMES.has(base)) return 'subagent';
  if (PLAN_TOOL_NAMES.has(base)) return 'plan';
  return 'other';
}

export function collapseInlineWhitespace(raw: string): string {
  return String(raw || '').replace(/\s+/g, ' ').trim();
}

export function redactSensitiveText(raw: string): string {
  const s = collapseInlineWhitespace(raw);
  if (!s) return '';
  return s
    .replace(REDACT_QUOTED_SINGLE_HEADER_RE, '$1$2[REDACTED]$3')
    .replace(REDACT_QUOTED_DOUBLE_HEADER_RE, '$1$2[REDACTED]$3')
    .replace(REDACT_HEADER_RE, '$1[REDACTED]')
    .replace(REDACT_BEARER_RE, '$1$2[REDACTED]')
    .replace(REDACT_CURL_USER_RE, '$1$2 [REDACTED]')
    .replace(REDACT_SENSITIVE_KV_RE, '$1$2$3[REDACTED]')
    .replace(REDACT_FLAG_SECRET_RE, '$1 [REDACTED]')
    .replace(REDACT_KNOWN_KEY_RE, '[REDACTED]')
    .replace(REDACT_URL_CREDS_RE, '$1[REDACTED]@');
}

export function truncateInline(raw: string, maxChars: number): {
  text: string;
  truncated: boolean;
} {
  const chars = Array.from(raw);
  if (chars.length <= maxChars) {
    return { text: raw, truncated: false };
  }
  return {
    text: `${chars.slice(0, Math.max(1, maxChars - 1)).join('').trimEnd()}…`,
    truncated: true,
  };
}

export function shortenToolPath(rawPath: string): string {
  const s = String(rawPath || '').trim().replace(/\\/g, '/');
  if (!s) return '';
  const trimmed = s.replace(/\/+$/, '');
  if (!trimmed) return '/';
  const parts = trimmed.split('/').filter((p) => p !== '' && p !== '.');
  if (parts.length === 0) return trimmed;
  let out = parts[parts.length - 1];
  if (parts.length >= 2) {
    const two = `${parts[parts.length - 2]}/${parts[parts.length - 1]}`;
    if (Array.from(two).length <= MAX_INLINE_PATH_CHARS) {
      out = two;
    }
  }
  return truncateInline(out, MAX_INLINE_PATH_CHARS).text;
}

function getArgsRecord(tc: ToolCallItem): Record<string, unknown> | null {
  const raw = tc.args ?? tc.input;
  if (raw && typeof raw === 'object' && !Array.isArray(raw)) {
    return raw;
  }
  return null;
}

function pickArgString(
  args: Record<string, unknown> | null,
  keys: string[],
): string {
  if (!args) return '';
  for (const key of keys) {
    const v = args[key];
    if (typeof v === 'string' && v.trim()) {
      return v.trim();
    }
    if (Array.isArray(v) && v.length > 0) {
      const joined = v
        .map((item) => String(item ?? '').trim())
        .filter(Boolean)
        .join(' ');
      if (joined) return joined;
    }
  }
  return '';
}

function defaultActionLabel(name: string, t: ToolTranslateFn): string {
  const base = canonicalToolBaseName(name);
  if (SHELL_TOOL_NAMES.has(base)) return t('stream.toolActionRunCommand');
  if (READ_TOOL_NAMES.has(base)) return t('stream.toolActionReadFile');
  if (WRITE_TOOL_NAMES.has(base)) return t('stream.toolActionWriteFile');
  if (EDIT_TOOL_NAMES.has(base)) return t('stream.toolActionEditFile');
  if (SEARCH_WEB_TOOL_NAMES.has(base)) return t('stream.toolActionSearchWeb');
  if (GREP_TOOL_NAMES.has(base)) return t('stream.toolActionSearchContent');
  if (GLOB_TOOL_NAMES.has(base)) return t('stream.toolActionFindFiles');
  if (LIST_DIR_TOOL_NAMES.has(base)) return t('stream.toolActionListDir');
  if (FETCH_URL_TOOL_NAMES.has(base)) return t('stream.toolActionFetchUrl');
  if (base === 'swarm') return t('stream.toolActionSwarm');
  if (SUBTASK_TOOL_NAMES.has(base)) return t('stream.toolActionSubagent');
  if (base === 'update_plan') return t('stream.toolActionUpdatePlan');
  if (base === 'taskcreate') return t('stream.toolActionCreateTask');
  if (base === 'taskupdate') return t('stream.toolActionUpdateTask');
  if (PLAN_TOOL_NAMES.has(base)) return t('stream.toolActionUpdateSteps');
  if (base === 'schedule') return t('stream.toolActionSchedule');
  if (base === 'run_workflow') return t('stream.toolActionWorkflow');
  if (base === 'send_message') return t('stream.toolActionSendMessage');
  if (base === 'ask_question') return t('stream.toolActionAskQuestion');
  if (
    base === 'manage_task' ||
    base === 'manage_subagents' ||
    base === 'taskstop' ||
    base === 'killshell'
  ) {
    return t('stream.toolActionManageTask');
  }
  return '';
}

function categoryTagLabel(
  category: ToolCategory,
  rawName: string,
  t: ToolTranslateFn,
): string {
  switch (category) {
    case 'shell':
      return t('stream.toolTagShell');
    case 'read':
      return t('stream.toolTagRead');
    case 'write':
      return t('stream.toolTagWrite');
    case 'edit':
      return t('stream.toolTagEdit');
    case 'search':
      return t('stream.toolTagSearch');
    case 'subagent':
      return t('stream.toolTagSubagent');
    case 'plan':
      return t('stream.toolTagPlan');
    default:
      return rawName || t('stream.toolTagTool');
  }
}

function isFileCategory(category: ToolCategory): boolean {
  return category === 'read' || category === 'write' || category === 'edit';
}

export function resolveToolCallDisplay(
  tc: ToolCallItem,
  t: ToolTranslateFn,
): ResolvedToolCallDisplay {
  const rawName = String(tc.name || '').trim();
  const status = normalizeToolCallStatus(tc);
  const category = classifyToolCategory(rawName);
  const isSubtask = isSubtaskToolName(rawName);
  const args = getArgsRecord(tc);
  const outputPreview = String(tc.output_preview || tc.result_preview || '').trim();

  // 1. Extract raw full detail (full command or full path or key arg)
  const rawFullPath =
    String(tc.target_path || '').trim() ||
    (isFileCategory(category)
      ? pickArgString(args, ['Path', 'path', 'file_path', 'TargetFile', 'AbsolutePath', 'File'])
      : '');
  const rawArgCommand =
    category === 'shell'
      ? pickArgString(args, ['CommandLine', 'command', 'cmd'])
      : category === 'search'
        ? pickArgString(args, ['query', 'Query', 'pattern', 'Pattern', 'url', 'Url', 'path', 'Path'])
        : isSubtask
          ? pickArgString(args, ['Prompt', 'prompt', 'brief', 'TypeName', 'subagent_type'])
          : '';

  const rawExplicitArgPurpose = pickArgString(args, [
    'toolSummary',
    'description',
    'justification',
  ]);
  const rawBackendPurpose = String(tc.purpose || '').trim();
  const rawBackendSummary = String(tc.summary || '').trim();
  const rawBackendCommand = String(tc.command || '').trim();
  const rawBackendDetail = String(tc.detail || '').trim();

  // Determine the full (redacted) detail string and concise inline detail
  let fullDetail = '';
  let inlineDetail = '';

  if (isFileCategory(category)) {
    fullDetail = rawFullPath || rawBackendCommand || rawBackendDetail;
    inlineDetail = rawFullPath
      ? shortenToolPath(rawFullPath)
      : rawBackendCommand
        ? shortenToolPath(rawBackendCommand)
        : rawBackendDetail
          ? shortenToolPath(rawBackendDetail)
          : '';
  } else if (category === 'shell') {
    const rawCmd = rawArgCommand || rawBackendCommand || rawBackendDetail;
    fullDetail = redactSensitiveText(rawCmd);
    inlineDetail = fullDetail;
  } else {
    const candidate = rawBackendCommand || rawArgCommand || rawBackendDetail;
    fullDetail = redactSensitiveText(candidate);
    inlineDetail = fullDetail;
  }

  // 2. Resolve purpose (bold intent label) without hardcoded English
  let purpose = '';
  let hasExplicitPurpose = false;

  const explicitPurposeCandidate =
    rawExplicitArgPurpose || rawBackendPurpose;

  if (explicitPurposeCandidate) {
    const canonicalKey =
      CANONICAL_PURPOSE_TO_I18N_KEY[explicitPurposeCandidate.toLowerCase()];
    if (canonicalKey) {
      purpose = t(canonicalKey);
      hasExplicitPurpose = false;
    } else {
      purpose = redactSensitiveText(explicitPurposeCandidate);
      hasExplicitPurpose = Boolean(purpose);
    }
  } else if (rawBackendSummary) {
    const redactedSummary = redactSensitiveText(rawBackendSummary);
    const canonicalKey =
      CANONICAL_PURPOSE_TO_I18N_KEY[redactedSummary.toLowerCase()];
    if (canonicalKey) {
      purpose = t(canonicalKey);
      hasExplicitPurpose = false;
    } else if (
      inlineDetail &&
      redactedSummary.toLowerCase() === inlineDetail.toLowerCase()
    ) {
      // Backend populated summary == command (e.g. run_command without toolSummary).
      // Use localized action verb as purpose and keep command in the mono detail slot.
      purpose = defaultActionLabel(rawName, t) || rawName;
      hasExplicitPurpose = false;
    } else {
      purpose = redactedSummary;
      hasExplicitPurpose = true;
    }
  }

  if (!purpose) {
    purpose = defaultActionLabel(rawName, t) || rawName || t('stream.toolActionGeneric');
  }

  // Avoid showing identical text in both purpose and detail slots
  if (
    inlineDetail &&
    purpose.toLowerCase() === inlineDetail.toLowerCase()
  ) {
    inlineDetail = '';
    if (fullDetail.toLowerCase() === purpose.toLowerCase()) {
      fullDetail = '';
    }
  }

  const truncatedDetail = inlineDetail
    ? truncateInline(inlineDetail, MAX_INLINE_DETAIL_CHARS)
    : { text: '', truncated: false };
  const isDetailTruncated =
    truncatedDetail.truncated ||
    (Boolean(fullDetail) &&
      fullDetail !== truncatedDetail.text &&
      fullDetail.length > truncatedDetail.text.length);

  return {
    status,
    category,
    toolTag: categoryTagLabel(category, rawName, t),
    purpose,
    hasExplicitPurpose,
    detail: truncatedDetail.text,
    fullDetail: fullDetail || truncatedDetail.text,
    isDetailTruncated,
    outputPreview,
    isSubtask,
    rawName,
  };
}

export interface ToolGroupHeaderSummary {
  text: string;
  title: string;
  runningCount: number;
  hasError: boolean;
}

function formatCompactActionExcerpt(d: ResolvedToolCallDisplay): string {
  if (d.hasExplicitPurpose) {
    return truncateInline(d.purpose, 48).text;
  }
  if (d.detail) {
    const combined = `${d.purpose} ${d.detail}`;
    return truncateInline(combined, 52).text;
  }
  return truncateInline(d.purpose, 48).text;
}

/**
 * Build a concise, non-repetitive collapsed header summary for a tool group.
 * Never repeats bare tool names like `run_command · run_command · run_command`.
 */
export function buildToolGroupHeaderSummary(
  calls: ToolCallItem[],
  t: ToolTranslateFn,
): ToolGroupHeaderSummary {
  if (calls.length === 0) {
    return { text: '', title: '', runningCount: 0, hasError: false };
  }

  const resolved = calls.map((c) => resolveToolCallDisplay(c, t));
  let runningCount = 0;
  let hasError = false;
  let activeRunning: ResolvedToolCallDisplay | null = null;

  for (const r of resolved) {
    if (r.status === 'running') {
      runningCount += 1;
      activeRunning = r;
    } else if (r.status === 'error') {
      hasError = true;
    }
  }

  // Preserve subtask preview format (`name: summary`) for subtask-containing groups
  const subtaskPairs = calls
    .map((c, idx) => ({ raw: c, disp: resolved[idx] }))
    .filter(({ disp }) => disp.isSubtask);
  if (subtaskPairs.length > 0) {
    const parts = subtaskPairs.slice(0, 2).map(({ raw, disp }) => {
      const label = raw.summary || disp.purpose || disp.detail;
      return label && label !== raw.name ? `${raw.name}: ${label}` : raw.name;
    });
    const text = parts.join(' · ');
    return { text, title: text, runningCount, hasError };
  }

  // If any tool is currently running, spotlight the latest running action immediately
  if (activeRunning) {
    const primary = formatCompactActionExcerpt(activeRunning);
    const fullParts = [activeRunning.purpose, activeRunning.fullDetail].filter(Boolean);
    const text =
      calls.length > 1
        ? t('stream.toolHeaderRunningMore', {
            action: primary,
            otherCount: calls.length - 1,
          })
        : primary;
    return {
      text,
      title: fullParts.join(' — ') || text,
      runningCount,
      hasError,
    };
  }

  // Otherwise collect unique meaningful action summaries (preferring most recent distinct items)
  const uniqueExcerpts: string[] = [];
  const seenExcerpts = new Set<string>();
  const hasAnyRichInfo = resolved.some((r) => r.hasExplicitPurpose || Boolean(r.detail));

  if (hasAnyRichInfo) {
    for (let i = resolved.length - 1; i >= 0; i -= 1) {
      const excerpt = formatCompactActionExcerpt(resolved[i]);
      const norm = excerpt.toLowerCase();
      if (!excerpt || seenExcerpts.has(norm)) continue;
      seenExcerpts.add(norm);
      uniqueExcerpts.unshift(excerpt);
      if (uniqueExcerpts.length >= 2) break;
    }
    const text = uniqueExcerpts.join(' · ');
    const fullTitle = resolved
      .map((r) => (r.detail ? `${r.purpose}: ${r.fullDetail}` : r.purpose))
      .join('\n');
    return { text, title: fullTitle, runningCount, hasError };
  }

  // Fallback when calls carry ONLY bare names (no args/summary/detail): deduplicate with counts
  const counts = new Map<string, number>();
  for (const r of resolved) {
    const label = r.purpose || r.rawName;
    counts.set(label, (counts.get(label) ?? 0) + 1);
  }
  const grouped = Array.from(counts.entries())
    .slice(0, 3)
    .map(([label, count]) => (count > 1 ? `${label} ×${count}` : label));
  const text = grouped.join(' · ');
  return { text, title: text, runningCount, hasError };
}
