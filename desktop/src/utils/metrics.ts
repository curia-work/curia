import type { CostQuotaSummary, QuotaBucket, TokenBreakdown } from '../types/protocol';

export type ContextSeverity = 'normal' | 'warn' | 'danger';
export type CacheHitSeverity = 'good' | 'warn' | 'low';
export type QuotaRemainingSeverity = 'good' | 'warn' | 'low';

/** Compact token count formatter aligned with CLI `short_count` / statusline (`116K`, `1.2M`). */
export function formatTokenCount(n: number | null | undefined): string {
  if (typeof n !== 'number' || !Number.isFinite(n) || n < 0) return '0';
  if (n >= 1_000_000_000) {
    const v = n / 1_000_000_000;
    return `${v < 10 ? v.toFixed(1).replace(/\.0$/, '') : Math.round(v)}B`;
  }
  if (n >= 1_000_000) {
    const v = n / 1_000_000;
    return `${v < 10 ? v.toFixed(2).replace(/\.?0+$/, '') : v.toFixed(1).replace(/\.0$/, '')}M`;
  }
  if (n >= 1_000) {
    const v = n / 1_000;
    return `${v < 100 ? v.toFixed(1).replace(/\.0$/, '') : Math.round(v)}K`;
  }
  return String(Math.round(n));
}

/** Compact percentage formatter (`0.4%`, `28%`, `92%`). */
export function formatMetricPct(pct: number | null | undefined): string {
  if (typeof pct !== 'number' || !Number.isFinite(pct)) return '';
  const clamped = Math.max(0, Math.min(100, pct));
  if (clamped > 0 && clamped < 1) {
    return `${clamped.toFixed(1)}%`;
  }
  return `${Math.round(clamped)}%`;
}

/** Context usage alert tier: >=90% red (danger), >=75% orange/amber (warn), else normal. */
export function getContextSeverity(pct: number): ContextSeverity {
  if (pct >= 90) return 'danger';
  if (pct >= 75) return 'warn';
  return 'normal';
}

/** Cache hit rate tier: >=80% green (good), >=50% amber (warn), else red (low). */
export function getCacheHitSeverity(pct: number): CacheHitSeverity {
  if (pct >= 80) return 'good';
  if (pct >= 50) return 'warn';
  return 'low';
}

/**
 * Convert backend `agy_*_used_pct` (0–100 used percentage from `core/daemon.py`)
 * into remaining percentage (0–100, 1-decimal precision) matching `agy` CLI & `curia status`.
 */
export function computeQuotaRemainingPct(usedPct: number | null | undefined): number | null {
  if (typeof usedPct !== 'number' || !Number.isFinite(usedPct)) return null;
  const clampedUsed = Math.max(0, Math.min(100, usedPct));
  return Math.round((100 - clampedUsed) * 10) / 10;
}

export interface ResolvedQuotaWindow {
  window: '5h' | '7d';
  remainingPct: number;
  usedPct: number;
  resetAt?: string;
  stale?: boolean;
}

function pad2(n: number): string {
  return String(n).padStart(2, '0');
}

/** Compact relative duration formatter for `reset_in_seconds` fallbacks (`2h 15m`, `3d 4h`). */
export function formatResetInSeconds(seconds: number | null | undefined): string {
  if (typeof seconds !== 'number' || !Number.isFinite(seconds) || seconds <= 0) {
    return '';
  }
  const totalMins = Math.max(1, Math.round(seconds / 60));
  const days = Math.floor(totalMins / (60 * 24));
  const hours = Math.floor((totalMins % (60 * 24)) / 60);
  const mins = totalMins % 60;
  if (days > 0) {
    return hours > 0 ? `${days}d ${hours}h` : `${days}d`;
  }
  if (hours > 0) {
    return mins > 0 ? `${hours}h ${mins}m` : `${hours}h`;
  }
  return `${mins}m`;
}

/** Format an ISO reset timestamp into local `MM-DD HH:mm` (or pass through relative durations like `2h 14m`). */
export function formatQuotaResetTime(
  rawReset?: string,
  resetInSeconds?: number,
): string {
  const s = (rawReset || '').trim();
  if (s) {
    if (/^\d{4}-\d{2}-\d{2}[T ]/.test(s)) {
      const d = new Date(s);
      if (!Number.isNaN(d.getTime())) {
        const now = new Date();
        const mmdd = `${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}`;
        const hhmm = `${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
        return d.getFullYear() !== now.getFullYear()
          ? `${d.getFullYear()}-${mmdd} ${hhmm}`
          : `${mmdd} ${hhmm}`;
      }
    }
    return s;
  }
  return formatResetInSeconds(resetInSeconds);
}

export type QuotaBucketGroup = 'gemini' | '3p' | 'other';

export interface ResolvedQuotaBucket {
  id: string;
  label: string;
  group: QuotaBucketGroup;
  window: '5h' | '7d' | 'other';
  remainingPct: number;
  usedPct: number;
  roundedPct: number;
  severity: QuotaRemainingSeverity;
  resetAt?: string;
  resetInSeconds?: number;
  stale?: boolean;
}

function classifyQuotaBucketGroup(id: string): QuotaBucketGroup {
  const low = id.trim().toLowerCase();
  if (
    low.startsWith('3p-') ||
    low.startsWith('3p_') ||
    low.includes('3p') ||
    low.includes('claude') ||
    low.includes('gpt') ||
    low.includes('third')
  ) {
    return '3p';
  }
  if (
    low.startsWith('gemini-') ||
    low.startsWith('gemini_') ||
    low.includes('gemini') ||
    low.startsWith('agy-')
  ) {
    return 'gemini';
  }
  return 'other';
}

function classifyQuotaBucketWindow(id: string, label: string): '5h' | '7d' | 'other' {
  const lbl = label.trim().toLowerCase();
  const lowId = id.trim().toLowerCase();
  if (lbl === '5h' || lowId.includes('5h')) return '5h';
  if (lbl === '7d' || lowId.includes('weekly') || lowId.includes('7d')) return '7d';
  return 'other';
}

function extractBucketRemainingPct(
  bucket: QuotaBucket & { remaining?: number },
): number | null {
  if (typeof bucket.remaining_pct === 'number' && Number.isFinite(bucket.remaining_pct)) {
    return Math.round(Math.max(0, Math.min(100, bucket.remaining_pct)) * 10) / 10;
  }
  if (
    typeof bucket.remaining_fraction === 'number' &&
    Number.isFinite(bucket.remaining_fraction)
  ) {
    return Math.round(Math.max(0, Math.min(1, bucket.remaining_fraction)) * 1000) / 10;
  }
  if (typeof bucket.remaining === 'number' && Number.isFinite(bucket.remaining)) {
    const val = bucket.remaining <= 1 ? bucket.remaining * 100 : bucket.remaining;
    return Math.round(Math.max(0, Math.min(100, val)) * 10) / 10;
  }
  return null;
}

function findQuotaBucket(
  cost: CostQuotaSummary | undefined,
  window: '5h' | '7d',
): QuotaBucket | undefined {
  const candidates = [
    ...(cost?.quota?.buckets ?? []),
    ...(cost?.buckets ?? []),
  ];
  let fallback: QuotaBucket | undefined;
  for (const b of candidates) {
    if (!b) continue;
    const w = classifyQuotaBucketWindow(String(b.id || ''), String(b.label || ''));
    if (w !== window) continue;
    if (classifyQuotaBucketGroup(String(b.id || '')) !== '3p') {
      return b;
    }
    if (!fallback) fallback = b;
  }
  return fallback;
}

/**
 * Resolve all available quota buckets (including `gemini-5h`, `gemini-weekly`, `3p-5h`,
 * `3p-weekly`, and legacy flat `agy_5h_*` / `agy_7d_*` fallbacks) in a stable display order.
 */
export function resolveAllQuotaBuckets(
  cost: CostQuotaSummary | undefined,
): ResolvedQuotaBucket[] {
  if (!cost) return [];
  const stale = cost.quota?.stale;
  const rawList: Array<QuotaBucket & { remaining?: number }> = [
    ...(cost.quota?.buckets ?? []),
    ...(cost.buckets ?? []),
  ];

  const seen = new Set<string>();
  const resolved: ResolvedQuotaBucket[] = [];

  for (const b of rawList) {
    if (!b) continue;
    const rawId = String(b.id || b.label || '').trim();
    if (!rawId) continue;
    const dedupKey = rawId.toLowerCase();
    if (seen.has(dedupKey)) continue;

    const remainingPct = extractBucketRemainingPct(b);
    if (remainingPct === null) continue;

    seen.add(dedupKey);
    const label = String(b.label || '').trim() || rawId;
    const window = classifyQuotaBucketWindow(rawId, label);
    const group = classifyQuotaBucketGroup(rawId);
    const usedPct = Math.round((100 - remainingPct) * 10) / 10;
    const resetAt =
      (b.reset_time || '').trim() ||
      (window === '5h' && group !== '3p' ? (cost.agy_5h_reset_at || '').trim() : '') ||
      (window === '7d' && group !== '3p' ? (cost.agy_7d_reset_at || '').trim() : '') ||
      undefined;
    const resetInSeconds =
      typeof b.reset_in_seconds === 'number' &&
      Number.isFinite(b.reset_in_seconds) &&
      b.reset_in_seconds > 0
        ? b.reset_in_seconds
        : undefined;

    resolved.push({
      id: rawId,
      label,
      group,
      window,
      remainingPct,
      usedPct,
      roundedPct: Math.round(remainingPct),
      severity: getQuotaRemainingSeverity(remainingPct),
      resetAt,
      resetInSeconds,
      stale,
    });
  }

  if (!resolved.some((b) => b.window === '5h')) {
    const w5 = resolveQuotaWindow(cost, '5h');
    if (w5) {
      resolved.push({
        id: 'agy-5h',
        label: '5h',
        group: 'gemini',
        window: '5h',
        remainingPct: w5.remainingPct,
        usedPct: w5.usedPct,
        roundedPct: Math.round(w5.remainingPct),
        severity: getQuotaRemainingSeverity(w5.remainingPct),
        resetAt: w5.resetAt,
        stale: w5.stale,
      });
    }
  }
  if (!resolved.some((b) => b.window === '7d')) {
    const w7 = resolveQuotaWindow(cost, '7d');
    if (w7) {
      resolved.push({
        id: 'agy-7d',
        label: '7d',
        group: 'gemini',
        window: '7d',
        remainingPct: w7.remainingPct,
        usedPct: w7.usedPct,
        roundedPct: Math.round(w7.remainingPct),
        severity: getQuotaRemainingSeverity(w7.remainingPct),
        resetAt: w7.resetAt,
        stale: w7.stale,
      });
    }
  }

  const groupOrder: Record<QuotaBucketGroup, number> = {
    gemini: 0,
    '3p': 1,
    other: 2,
  };
  const windowOrder: Record<'5h' | '7d' | 'other', number> = {
    '5h': 0,
    '7d': 1,
    other: 2,
  };
  resolved.sort((a, b) => {
    const gd = groupOrder[a.group] - groupOrder[b.group];
    if (gd !== 0) return gd;
    const wd = windowOrder[a.window] - windowOrder[b.window];
    if (wd !== 0) return wd;
    return a.id.localeCompare(b.id);
  });

  return resolved;
}

/**
 * Resolve 5h / 7d quota remaining & used percentages from either flat fields
 * (`agy_5h_used_pct` / `agy_7d_used_pct`) or structured `quota.buckets` / `buckets`.
 */
export function resolveQuotaWindow(
  cost: CostQuotaSummary | undefined,
  window: '5h' | '7d',
): ResolvedQuotaWindow | null {
  if (!cost) return null;
  const flatUsed = window === '5h' ? cost.agy_5h_used_pct : cost.agy_7d_used_pct;
  const flatRem =
    window === '5h' ? cost.agy_5h_remaining_pct : cost.agy_7d_remaining_pct;
  const flatReset = window === '5h' ? cost.agy_5h_reset_at : cost.agy_7d_reset_at;
  const bucket = findQuotaBucket(cost, window);
  const resetAt = flatReset || bucket?.reset_time || undefined;
  const stale = cost.quota?.stale;

  if (typeof flatUsed === 'number' && Number.isFinite(flatUsed)) {
    const remainingPct = computeQuotaRemainingPct(flatUsed)!;
    const clampedUsed = Math.max(0, Math.min(100, flatUsed));
    return {
      window,
      remainingPct,
      usedPct: Math.round(clampedUsed * 10) / 10,
      resetAt,
      stale,
    };
  }

  if (typeof flatRem === 'number' && Number.isFinite(flatRem)) {
    const remainingPct = Math.round(Math.max(0, Math.min(100, flatRem)) * 10) / 10;
    const usedPct = Math.round((100 - remainingPct) * 10) / 10;
    return {
      window,
      remainingPct,
      usedPct,
      resetAt,
      stale,
    };
  }

  if (bucket) {
    let remainingPct: number | null = null;
    if (typeof bucket.remaining_pct === 'number' && Number.isFinite(bucket.remaining_pct)) {
      remainingPct = Math.round(Math.max(0, Math.min(100, bucket.remaining_pct)) * 10) / 10;
    } else if (
      typeof bucket.remaining_fraction === 'number' &&
      Number.isFinite(bucket.remaining_fraction)
    ) {
      remainingPct =
        Math.round(Math.max(0, Math.min(1, bucket.remaining_fraction)) * 1000) / 10;
    }
    if (remainingPct !== null) {
      const usedPct = Math.round((100 - remainingPct) * 10) / 10;
      return {
        window,
        remainingPct,
        usedPct,
        resetAt,
        stale,
      };
    }
  }

  return null;
}

/** Quota remaining battery tier: >30% green (good), 15%–30% amber (warn), <15% red (low). */
export function getQuotaRemainingSeverity(remainingPct: number): QuotaRemainingSeverity {
  if (remainingPct > 30) return 'good';
  if (remainingPct >= 15) return 'warn';
  return 'low';
}

/** Exact percentage string with at most 1 decimal place (`2.6%`, `97.4%`, `68%`). */
export function formatExactPct(pct: number): string {
  if (!Number.isFinite(pct)) return '0%';
  const clamped = Math.max(0, Math.min(100, pct));
  return `${(Math.round(clamped * 10) / 10).toFixed(1).replace(/\.0$/, '')}%`;
}

type TranslateFn = (key: string, params?: Record<string, string | number>) => string;

export function buildQuotaTooltip(
  t: TranslateFn,
  opts: {
    windowLabel: string;
    usedPct: number;
    resetTime?: string;
  },
): string {
  const remaining = computeQuotaRemainingPct(opts.usedPct);
  if (remaining === null) return '';
  const remainingStr = formatExactPct(remaining);
  const usedStr = formatExactPct(opts.usedPct);
  const reset = opts.resetTime?.trim() ?? '';
  if (reset) {
    return t('metrics.quotaTooltip', {
      window: opts.windowLabel,
      remaining: remainingStr,
      used: usedStr,
      reset,
    });
  }
  return t('metrics.quotaTooltipNoReset', {
    window: opts.windowLabel,
    remaining: remainingStr,
    used: usedStr,
  });
}

export function buildContextTooltip(
  t: TranslateFn,
  opts: {
    context_pct?: number | null;
    context_tokens?: number | null;
    context_window?: number | null;
  },
): string {
  if (typeof opts.context_pct !== 'number' || !Number.isFinite(opts.context_pct)) {
    return '';
  }
  const pctStr = `${opts.context_pct.toFixed(1).replace(/\.0$/, '')}%`;
  if (
    typeof opts.context_tokens === 'number' &&
    Number.isFinite(opts.context_tokens) &&
    opts.context_tokens > 0 &&
    typeof opts.context_window === 'number' &&
    Number.isFinite(opts.context_window) &&
    opts.context_window > 0
  ) {
    return t('metrics.ctxTooltip', {
      used: formatTokenCount(opts.context_tokens),
      window: formatTokenCount(opts.context_window),
      pct: pctStr,
    });
  }
  return t('metrics.ctxTooltipPctOnly', { pct: pctStr });
}

export function buildCacheHitTooltip(
  t: TranslateFn,
  opts: {
    cache_hit_rate?: number | null;
    tokens_total?: number | null;
    token_breakdown?: TokenBreakdown | null;
  },
): string {
  if (typeof opts.cache_hit_rate !== 'number' || !Number.isFinite(opts.cache_hit_rate)) {
    return '';
  }
  const pctStr = `${opts.cache_hit_rate.toFixed(1).replace(/\.0$/, '')}%`;
  const parts: string[] = [];
  if (opts.token_breakdown) {
    parts.push(
      t('metrics.tokenBreakdown', {
        read: formatTokenCount(opts.token_breakdown.cache_read_tokens),
        input: formatTokenCount(opts.token_breakdown.input_tokens),
        write: formatTokenCount(opts.token_breakdown.cache_creation_tokens),
        output: formatTokenCount(opts.token_breakdown.output_tokens),
      }),
    );
  }
  if (
    typeof opts.tokens_total === 'number' &&
    Number.isFinite(opts.tokens_total) &&
    opts.tokens_total > 0
  ) {
    parts.push(
      t('metrics.tokensTotal', {
        total: formatTokenCount(opts.tokens_total),
      }),
    );
  }
  if (parts.length > 0) {
    return t('metrics.cacheTooltip', {
      pct: pctStr,
      detail: parts.join(' · '),
    });
  }
  return t('metrics.cacheTooltipPctOnly', { pct: pctStr });
}
