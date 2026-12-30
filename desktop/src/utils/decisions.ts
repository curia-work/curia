import type {
  DaemonQueueSnapshot,
  DaemonState,
  DecisionItem,
  QueueSectionItem,
} from '../types/protocol';

const CLOSED_DECISION_STATUSES = new Set(['answered', 'done', 'closed', 'resolved']);

const NON_PENDING_SECTIONS = new Set([
  'done',
  '已处理',
  '已决定',
  'later',
  'backlog',
  '搁置',
  'ideas',
  'idea',
  'notes',
  '记录',
]);

const DOING_SECTION_ALIASES = new Set([
  'doing',
  'asked',
  '待答',
  '已问未答',
  'waiting',
]);

export type DecisionStage = 'doing' | 'todo';

export function isPendingDecision(
  item: Partial<DecisionItem> | null | undefined,
): boolean {
  if (!item) return false;
  const st = String(item.status ?? '').trim().toLowerCase();
  if (CLOSED_DECISION_STATUSES.has(st)) {
    return false;
  }
  const sec = String(item.section ?? '').trim().toLowerCase();
  if (sec && NON_PENDING_SECTIONS.has(sec)) {
    return false;
  }
  return true;
}

export function getDecisionStage(
  item: Partial<DecisionItem> | null | undefined,
): DecisionStage {
  if (!item) return 'todo';
  const sec = String(item.section ?? '').trim().toLowerCase();
  const st = String(item.status ?? '').trim().toLowerCase();
  if (
    DOING_SECTION_ALIASES.has(sec) ||
    st === 'doing' ||
    st === 'asked' ||
    Boolean(String(item.asked_at ?? '').trim())
  ) {
    return 'doing';
  }
  return 'todo';
}

export function normalizeDecisionItem(
  raw: Partial<DecisionItem> & Record<string, unknown>,
): DecisionItem {
  const numCandidate = raw.number ?? raw.num;
  const number =
    typeof numCandidate === 'number' && Number.isFinite(numCandidate)
      ? numCandidate
      : Number(numCandidate) || 0;

  const question =
    typeof raw.question === 'string' && raw.question.trim().length > 0
      ? raw.question
      : typeof raw.text === 'string'
        ? raw.text
        : '';

  const text =
    typeof raw.text === 'string' && raw.text.trim().length > 0
      ? raw.text
      : question;

  const rawStatus = String(raw.status ?? '').trim().toLowerCase();
  const status: DecisionItem['status'] =
    rawStatus === 'answered' || rawStatus === 'done'
      ? 'answered'
      : rawStatus === 'doing' ||
          rawStatus === 'todo' ||
          rawStatus === 'pending' ||
          rawStatus === 'open' ||
          rawStatus === 'asked'
        ? (rawStatus as DecisionItem['status'])
        : 'pending';

  const rawSection = typeof raw.section === 'string' ? raw.section.trim() : '';
  const askedAt =
    typeof raw.asked_at === 'string' && raw.asked_at.trim().length > 0
      ? raw.asked_at.trim()
      : undefined;
  const section =
    rawSection ||
    (rawStatus === 'doing' || rawStatus === 'asked' || askedAt
      ? 'doing'
      : rawStatus === 'todo'
        ? 'todo'
        : undefined);

  const worker =
    typeof raw.worker === 'string' && raw.worker.trim().length > 0
      ? raw.worker.trim()
      : undefined;
  const priority =
    typeof raw.priority === 'string' && raw.priority.trim().length > 0
      ? raw.priority.trim()
      : undefined;
  const createdAt =
    typeof raw.created_at === 'string' && raw.created_at.trim().length > 0
      ? raw.created_at.trim()
      : undefined;
  const answer =
    typeof raw.answer === 'string' && raw.answer.trim().length > 0
      ? raw.answer.trim()
      : undefined;

  const id =
    typeof raw.id === 'string' && raw.id.trim().length > 0
      ? raw.id.trim()
      : number > 0
        ? `q-${number}`
        : `q-${question.slice(0, 24)}`;

  return {
    id,
    number,
    status,
    ...(section ? { section } : {}),
    question,
    ...(text && text !== question ? { text } : {}),
    details: Array.isArray(raw.details) ? (raw.details as string[]) : [],
    options: Array.isArray(raw.options) ? (raw.options as DecisionItem['options']) : [],
    ...(worker ? { worker } : {}),
    ...(priority ? { priority } : {}),
    ...(askedAt ? { asked_at: askedAt } : {}),
    ...(createdAt ? { created_at: createdAt } : {}),
    ...(answer ? { answer } : {}),
  };
}

export function normalizeDecisionList(rawList: unknown): DecisionItem[] {
  if (!Array.isArray(rawList)) return [];
  return rawList
    .filter((item): item is Partial<DecisionItem> & Record<string, unknown> =>
      Boolean(item && typeof item === 'object'),
    )
    .map(normalizeDecisionItem);
}

function queueItemToDecision(
  item: QueueSectionItem,
  section: DecisionStage,
): DecisionItem {
  const numCandidate = item.number ?? item.num;
  const number =
    typeof numCandidate === 'number' && Number.isFinite(numCandidate)
      ? numCandidate
      : Number(numCandidate) || 0;
  const worker =
    typeof item.worker === 'string' && item.worker.trim().length > 0
      ? item.worker.trim()
      : undefined;
  const askedAt =
    typeof item.asked_at === 'string' && item.asked_at.trim().length > 0
      ? item.asked_at.trim()
      : undefined;
  const priority =
    typeof item.priority === 'string' && item.priority.trim().length > 0
      ? item.priority.trim()
      : undefined;

  return {
    id: number > 0 ? `q-${number}` : `q-${section}-${(item.text || '').slice(0, 24)}`,
    number,
    status: 'pending',
    section,
    question: item.text || '',
    details: [],
    options: [],
    ...(worker ? { worker } : {}),
    ...(priority ? { priority } : {}),
    ...(askedAt ? { asked_at: askedAt } : {}),
  };
}

/**
 * Single source of truth for all pending decision items (both `doing` / 待答 and `todo` / 待问).
 * Consumes `state.decisions` (normalizing raw/legacy daemon shapes) and fills in any unrepresented
 * items from `state.queue.doing` / `state.queue.todo` so sidebar count & right inspector stay
 * 100% consistent with `curia queue list`.
 */
export function getPendingDecisions(
  state?: Pick<DaemonState, 'decisions' | 'queue'> | null,
): DecisionItem[] {
  const rawDecisions = Array.isArray(state?.decisions) ? state!.decisions : [];
  const seenNumbers = new Set<number>();
  const seenIds = new Set<string>();
  const out: DecisionItem[] = [];

  for (const raw of rawDecisions) {
    if (!raw || typeof raw !== 'object') continue;
    const norm = normalizeDecisionItem(
      raw as Partial<DecisionItem> & Record<string, unknown>,
    );
    if (norm.number > 0) seenNumbers.add(norm.number);
    if (norm.id) seenIds.add(norm.id);
    if (isPendingDecision(norm)) {
      out.push(norm);
    }
  }

  const q: DaemonQueueSnapshot | undefined = state?.queue;
  const appendFromQueue = (
    items: QueueSectionItem[] | undefined,
    sec: DecisionStage,
  ) => {
    if (!Array.isArray(items)) return;
    for (const qItem of items) {
      const dec = queueItemToDecision(qItem, sec);
      if (dec.number > 0 && seenNumbers.has(dec.number)) continue;
      if (dec.id && seenIds.has(dec.id)) continue;
      if (dec.number > 0) seenNumbers.add(dec.number);
      if (dec.id) seenIds.add(dec.id);
      out.push(dec);
    }
  };

  appendFromQueue(q?.doing, 'doing');
  appendFromQueue(q?.todo, 'todo');

  return out;
}
