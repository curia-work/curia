import { normalizeSessionStatus } from '../api/client';
import type {
  ServerRuntimeEntry,
  SessionSummary,
  SessionTurnsResponse,
} from '../types/protocol';

const TERMINAL_TIDY_STATES = new Set([
  'DONE',
  'SHELVED',
  'CLOSED',
  'ARCHIVED',
  'EXITED',
  'FAILED',
]);

const ACTIVE_TIDY_RAW_STATES = new Set([
  '',
  'STARTING',
  'PROGRESS',
  'WORKING',
  'RUNNING',
  'WAITING',
  'WAITING_PERMISSION',
  'DISCUSS',
  'DISCUSSING',
  'NEED_DECISION',
  'BLOCKED',
  'API_ERROR',
]);

const ACTIVE_TIDY_NORMALIZED_STATUSES = new Set([
  'running',
  'starting',
  'waiting_permission',
  'discussing',
  'blocked',
  'needs_attention',
]);

const ACTIVE_TIDY_TUI_STATUSES = new Set([
  'thinking',
  'tool_running',
  'streaming',
  'waiting_permission',
]);

/**
 * Unified active-worker predicate shared by TidyMemoryConfirmDialog and MockServerAdapter.
 * Mirrors backend `isActiveWorkerForTidy` so UI warnings and rotation decisions always agree.
 */
export function isActiveWorkerForTidy(
  session: SessionSummary,
  turnsResp?: SessionTurnsResponse,
): boolean {
  if (session.role === 'secretary' || session.name === 'secretary') {
    return false;
  }

  const rawStateUpper = String(session.raw_state || '').trim().toUpperCase();
  const rawStatusUpper = String(session.status || '').trim().toUpperCase();
  if (
    TERMINAL_TIDY_STATES.has(rawStateUpper) ||
    TERMINAL_TIDY_STATES.has(rawStatusUpper)
  ) {
    return false;
  }

  if (session.discuss) {
    return true;
  }

  if (
    (rawStateUpper && ACTIVE_TIDY_RAW_STATES.has(rawStateUpper)) ||
    ACTIVE_TIDY_RAW_STATES.has(rawStatusUpper)
  ) {
    return true;
  }

  const normalized = normalizeSessionStatus(session);
  if (ACTIVE_TIDY_NORMALIZED_STATUSES.has(String(normalized.status || '').toLowerCase())) {
    return true;
  }

  const tuiStatus = String(turnsResp?.tui_state?.status || '').trim().toLowerCase();
  if (ACTIVE_TIDY_TUI_STATUSES.has(tuiStatus)) {
    return true;
  }

  return false;
}

export type SecretaryTidyUnavailableReason =
  | null
  | 'disconnected'
  | 'starting'
  | 'exited';

export function getSecretaryTidyUnavailableReason(
  entry?: ServerRuntimeEntry,
): SecretaryTidyUnavailableReason {
  if (!entry || entry.connectionStatus !== 'connected') {
    return 'disconnected';
  }
  const sec = entry.state?.sessions.find(
    (sess) => sess.role === 'secretary' || sess.name === 'secretary',
  );
  if (!sec) {
    return 'exited';
  }
  const st = String(sec.status || '').trim().toLowerCase();
  if (st === 'starting') {
    return 'starting';
  }
  if (st === 'exited') {
    return 'exited';
  }
  return null;
}
