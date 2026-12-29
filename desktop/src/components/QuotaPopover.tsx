import React, { useMemo } from 'react';
import { DollarSign, Gauge, X } from 'lucide-react';
import { useI18n } from '../i18n';
import type { CostQuotaSummary } from '../types/protocol';
import {
  buildCacheHitTooltip,
  buildQuotaTooltip,
  formatExactPct,
  formatMetricPct,
  formatQuotaResetTime,
  formatTokenCount,
  getCacheHitSeverity,
  resolveAllQuotaBuckets,
  type QuotaBucketGroup,
  type ResolvedQuotaBucket,
} from '../utils/metrics';

export interface QuotaPopoverProps {
  id?: string;
  cost: CostQuotaSummary;
  style?: React.CSSProperties;
  popoverRef: React.RefObject<HTMLDivElement | null>;
  onClose: () => void;
}

function getBucketWindowLabel(
  bucket: ResolvedQuotaBucket,
  grouped: boolean,
  t: (key: string, params?: Record<string, string | number>) => string,
): string {
  if (bucket.window === '5h') {
    return grouped ? t('statusbar.quotaWindow5hShort') : t('statusbar.quota5h');
  }
  if (bucket.window === '7d') {
    return grouped ? t('statusbar.quotaWindow7dShort') : t('statusbar.quota7d');
  }
  return bucket.label || bucket.id;
}

function getGroupTitle(
  group: QuotaBucketGroup,
  t: (key: string, params?: Record<string, string | number>) => string,
): string {
  if (group === 'gemini') return t('statusbar.quotaGroupGemini');
  if (group === '3p') return t('statusbar.quotaGroup3p');
  return t('statusbar.quotaGroupOther');
}

export const QuotaPopover: React.FC<QuotaPopoverProps> = React.memo(
  ({ id = 'statusbar-quota-popover', cost, style, popoverRef, onClose }) => {
    const { t } = useI18n();

    const safeTodayUsd =
      typeof cost.today_usd === 'number' && Number.isFinite(cost.today_usd)
        ? cost.today_usd
        : null;
    const safeDailyBudget =
      typeof cost.daily_budget_usd === 'number' &&
      Number.isFinite(cost.daily_budget_usd) &&
      cost.daily_budget_usd > 0
        ? cost.daily_budget_usd
        : null;
    const budgetPct =
      safeTodayUsd !== null && safeDailyBudget !== null
        ? Math.max(0, Math.min(100, (safeTodayUsd / safeDailyBudget) * 100))
        : null;

    const hasTodayCache =
      typeof cost.cache_hit_rate === 'number' && Number.isFinite(cost.cache_hit_rate);
    const todayCacheRate = hasTodayCache ? cost.cache_hit_rate! : 0;
    const hasTodayTokens =
      typeof cost.tokens_today === 'number' &&
      Number.isFinite(cost.tokens_today) &&
      cost.tokens_today > 0;

    const buckets = useMemo(() => resolveAllQuotaBuckets(cost), [cost]);

    const groupedBuckets = useMemo(() => {
      const groups: Array<{ group: QuotaBucketGroup; items: ResolvedQuotaBucket[] }> = [];
      for (const bucket of buckets) {
        const last = groups[groups.length - 1];
        if (last && last.group === bucket.group) {
          last.items.push(bucket);
        } else {
          groups.push({ group: bucket.group, items: [bucket] });
        }
      }
      return groups;
    }, [buckets]);

    const showGroupHeaders =
      groupedBuckets.length > 1 ||
      groupedBuckets.some((g) => g.group === '3p');

    const isStale = Boolean(cost.quota?.stale);

    return (
      <div
        ref={popoverRef}
        id={id}
        role="dialog"
        aria-label={t('statusbar.quotaPopoverTitle')}
        className="statusbar-quota-popover"
        data-testid="statusbar-quota-popover"
        style={style}
      >
        <div className="quota-popover-header">
          <span className="quota-popover-title">
            <DollarSign size={13} style={{ color: 'var(--green)' }} aria-hidden="true" />
            <span>{t('statusbar.quotaPopoverTitle')}</span>
          </span>
          <button
            type="button"
            className="quota-popover-close"
            aria-label={t('common.close')}
            onClick={onClose}
          >
            <X size={12} aria-hidden="true" />
          </button>
        </div>

        {/* Today's Spend */}
        <div className="quota-popover-section" data-testid="quota-popover-spend">
          <div className="quota-popover-row">
            <span className="quota-popover-label">{t('statusbar.quotaTodaySpend')}</span>
            <span className="mono quota-popover-spend-val">
              {safeTodayUsd !== null ? `$${safeTodayUsd.toFixed(2)}` : '—'}
              {safeDailyBudget !== null ? ` / $${safeDailyBudget.toFixed(0)}` : ''}
            </span>
          </div>
          {budgetPct !== null && (
            <div className="progress-track">
              <div
                className="progress-fill"
                style={{
                  width: `${budgetPct}%`,
                  background:
                    budgetPct >= 100
                      ? 'var(--red)'
                      : budgetPct >= 80
                        ? 'var(--amber)'
                        : 'var(--green)',
                }}
              />
            </div>
          )}
        </div>

        {/* Today's Cache Hit Rate & Tokens */}
        {(hasTodayCache || hasTodayTokens) && (
          <div
            className="quota-popover-section"
            data-testid="quota-popover-today-cache"
            title={buildCacheHitTooltip(t, {
              cache_hit_rate: hasTodayCache ? todayCacheRate : null,
              tokens_total: hasTodayTokens ? cost.tokens_today : null,
              token_breakdown: cost.token_breakdown_today,
            })}
          >
            <div className="quota-popover-row">
              <span className="quota-popover-label">
                {hasTodayCache
                  ? t('statusbar.quotaTodayCacheHit')
                  : t('statusbar.quotaTodayTokens')}
              </span>
              <span
                className="mono quota-popover-cache-val"
                data-testid="quota-popover-today-cache-val"
              >
                {hasTodayCache && (
                  <span
                    className={`quota-popover-cache-pct cache-${getCacheHitSeverity(
                      todayCacheRate,
                    )}`}
                    data-testid="quota-popover-today-cache-pct"
                  >
                    {formatMetricPct(todayCacheRate)}
                  </span>
                )}
                {hasTodayTokens && (
                  <span className="quota-popover-tokens-sub">
                    {hasTodayCache ? ' · ' : ''}
                    {t('metrics.todayTokens', {
                      total: formatTokenCount(cost.tokens_today),
                    })}
                  </span>
                )}
              </span>
            </div>
            {hasTodayCache && (
              <div className="progress-track">
                <div
                  className="progress-fill"
                  style={{
                    width: `${Math.max(0, Math.min(100, todayCacheRate))}%`,
                    background:
                      getCacheHitSeverity(todayCacheRate) === 'good'
                        ? 'var(--green)'
                        : getCacheHitSeverity(todayCacheRate) === 'warn'
                          ? 'var(--amber)'
                          : 'var(--red)',
                  }}
                />
              </div>
            )}
            {cost.token_breakdown_today && (
              <div
                className="quota-popover-breakdown mono"
                data-testid="quota-popover-token-breakdown"
              >
                {t('metrics.tokenBreakdown', {
                  read: formatTokenCount(cost.token_breakdown_today.cache_read_tokens),
                  input: formatTokenCount(cost.token_breakdown_today.input_tokens),
                  write: formatTokenCount(cost.token_breakdown_today.cache_creation_tokens),
                  output: formatTokenCount(cost.token_breakdown_today.output_tokens),
                })}
              </div>
            )}
          </div>
        )}

        {/* agy Quota Windows */}
        <div className="quota-popover-section quota-popover-windows">
          <div className="quota-popover-section-head">
            <span className="quota-popover-section-title">
              <Gauge size={11} aria-hidden="true" />
              <span>{t('statusbar.quotaWindowsTitle')}</span>
            </span>
            {isStale && (
              <span className="tag" data-testid="quota-popover-stale-badge">
                {t('statusbar.quotaStaleBadge')}
              </span>
            )}
          </div>

          {buckets.length === 0 ? (
            <div className="quota-popover-empty" data-testid="quota-popover-empty">
              {t('statusbar.quotaEmpty')}
            </div>
          ) : (
            <div className="quota-popover-groups">
              {groupedBuckets.map(({ group, items }) => (
                <div
                  key={group}
                  className="quota-popover-group"
                  data-testid={`quota-popover-group-${group}`}
                >
                  {showGroupHeaders && (
                    <div className="quota-popover-group-title">
                      {getGroupTitle(group, t)}
                    </div>
                  )}
                  {items.map((bucket) => {
                    const resetDisplay = formatQuotaResetTime(
                      bucket.resetAt,
                      bucket.resetInSeconds,
                    );
                    const windowLabel = getBucketWindowLabel(bucket, showGroupHeaders, t);
                    const tooltip = buildQuotaTooltip(t, {
                      windowLabel: bucket.label || bucket.id,
                      usedPct: bucket.usedPct,
                      resetTime: resetDisplay,
                    });
                    return (
                      <div
                        key={bucket.id}
                        className="quota-popover-bucket"
                        data-testid={`quota-popover-bucket-${bucket.id}`}
                        data-bucket-id={bucket.id}
                        data-bucket-group={bucket.group}
                        data-severity={bucket.severity}
                        data-remaining-pct={bucket.roundedPct}
                        title={tooltip}
                      >
                        <div className="quota-popover-row">
                          <span className="quota-popover-bucket-label">
                            <span>{windowLabel}</span>
                            {showGroupHeaders && (
                              <span className="mono quota-popover-bucket-id">
                                {bucket.id}
                              </span>
                            )}
                          </span>
                          <span
                            className="mono quota-popover-bucket-meta"
                            title={bucket.resetAt || undefined}
                          >
                            <span className={`quota-popover-rem quota-${bucket.severity}`}>
                              {t('statusbar.quotaRemaining', {
                                pct: formatExactPct(bucket.remainingPct),
                              })}
                            </span>
                            {resetDisplay
                              ? ` · ${t('statusbar.quotaReset', { time: resetDisplay })}`
                              : ''}
                          </span>
                        </div>
                        <div className="progress-track">
                          <div
                            className="progress-fill"
                            data-testid={`quota-popover-bucket-${bucket.id}-fill`}
                            style={{
                              width: `${Math.min(100, bucket.remainingPct)}%`,
                              background:
                                bucket.severity === 'good'
                                  ? 'var(--green)'
                                  : bucket.severity === 'warn'
                                    ? 'var(--amber)'
                                    : 'var(--red)',
                            }}
                          />
                        </div>
                      </div>
                    );
                  })}
                </div>
              ))}
            </div>
          )}
        </div>
      </div>
    );
  },
);
QuotaPopover.displayName = 'QuotaPopover';
