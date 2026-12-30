import React, { useState } from 'react';
import {
  ChevronDown,
  ChevronRight,
  ExternalLink,
  Layers,
  Loader2,
  X,
} from 'lucide-react';
import { useI18n } from '../i18n';
import type { LocalContextCardEntry } from '../store/workbenchStore';
import {
  formatExactPct,
  formatTokenCount,
  getCacheHitSeverity,
  getContextSeverity,
} from '../utils/metrics';
import { formatCompactModelChip } from './ComposerBar';

interface LocalContextCardProps {
  entry: LocalContextCardEntry;
  onInspectPopover: () => void;
  onDismiss: () => void;
}

function isFiniteNum(v: unknown): v is number {
  return typeof v === 'number' && Number.isFinite(v);
}

function formatClock(iso: string): string {
  const dt = new Date(iso);
  if (Number.isNaN(dt.getTime())) return '';
  const p = (n: number) => String(n).padStart(2, '0');
  return `${p(dt.getHours())}:${p(dt.getMinutes())}:${p(dt.getSeconds())}`;
}

function formatCostUsd(usd: number): string {
  if (usd < 0.01 && usd > 0) return `$${usd.toFixed(4)}`;
  return `$${usd.toFixed(2)}`;
}

export const LocalContextCard: React.FC<LocalContextCardProps> = React.memo(
  ({ entry, onInspectPopover, onDismiss }) => {
    const { t } = useI18n();
    const [expanded, setExpanded] = useState(false);

    const { data, loading, source, createdAt, sessionName } = entry;
    const ctxPct = isFiniteNum(data.context_pct) ? data.context_pct : null;
    const ctxTokens = isFiniteNum(data.context_tokens) ? data.context_tokens : null;
    const ctxWindow = isFiniteNum(data.context_window) ? data.context_window : null;
    const remainingTokens = isFiniteNum(data.remaining_tokens)
      ? data.remaining_tokens
      : ctxTokens !== null && ctxWindow !== null && ctxWindow > 0
        ? Math.max(0, ctxWindow - ctxTokens)
        : null;
    const cacheHit = isFiniteNum(data.cache_hit_rate) ? data.cache_hit_rate : null;
    const tokensTotal = isFiniteNum(data.tokens_total) ? data.tokens_total : null;
    const estCost = isFiniteNum(data.estimated_cost_usd)
      ? data.estimated_cost_usd
      : null;
    const bd = data.token_breakdown ?? null;

    const hasAnyData = Boolean(
      ctxPct !== null ||
        ctxTokens !== null ||
        tokensTotal !== null ||
        cacheHit !== null,
    );
    const ctxSeverity = ctxPct !== null ? getContextSeverity(ctxPct) : 'normal';
    const clampedPct = ctxPct !== null ? Math.max(0, Math.min(100, ctxPct)) : 0;
    const barColor =
      ctxSeverity === 'danger'
        ? 'var(--red)'
        : ctxSeverity === 'warn'
          ? 'var(--amber)'
          : 'var(--accent)';
    const cacheSeverity = cacheHit !== null ? getCacheHitSeverity(cacheHit) : 'good';
    const modelRaw = (data.model || '').trim();
    const modelLabel = modelRaw ? formatCompactModelChip(modelRaw) : '';
    const sid = (data.session_id || '').trim();
    const clock = formatClock(createdAt);

    return (
      <div
        className="turn-row system local-context-turn-row"
        data-testid="local-context-card"
        data-session={sessionName}
        data-source={source}
      >
        <article className="local-context-card" aria-label={t('context.popoverAria')}>
          <div className="local-context-header">
            <div className="local-context-title-group">
              <Layers size={13} className="context-popover-icon" aria-hidden="true" />
              <code className="local-context-cmd mono">/context</code>
              <span className="local-context-badge">{t('context.localBadge')}</span>
              {source === 'fallback' && !loading && (
                <span className="local-context-badge subtle">
                  {t('context.fallbackBadge')}
                </span>
              )}
              {clock && <span className="local-context-time mono">{clock}</span>}
            </div>
            <div className="local-context-actions">
              {(bd || sid) && (
                <button
                  type="button"
                  className="local-context-action-btn"
                  data-testid="local-context-toggle-breakdown"
                  aria-expanded={expanded}
                  onClick={() => setExpanded((v) => !v)}
                >
                  {expanded ? <ChevronDown size={12} /> : <ChevronRight size={12} />}
                  <span>
                    {expanded
                      ? t('context.collapseBreakdown')
                      : t('context.expandBreakdown')}
                  </span>
                </button>
              )}
              <button
                type="button"
                className="local-context-action-btn"
                data-testid="local-context-open-popover"
                onClick={onInspectPopover}
              >
                <ExternalLink size={11} aria-hidden="true" />
                <span>{t('context.openPopover')}</span>
              </button>
              <button
                type="button"
                className="local-context-dismiss-btn"
                data-testid="local-context-dismiss"
                aria-label={t('context.dismissCard')}
                title={t('context.dismissCard')}
                onClick={onDismiss}
              >
                <X size={12} aria-hidden="true" />
              </button>
            </div>
          </div>

          {loading && !hasAnyData ? (
            <div className="local-context-loading" data-testid="local-context-loading">
              <Loader2 size={13} className="is-spinning" aria-hidden="true" />
              <span>{t('context.loading')}</span>
            </div>
          ) : !hasAnyData ? (
            <div className="local-context-empty" data-testid="local-context-empty">
              <div className="local-context-empty-title">{t('context.emptyTitle')}</div>
              <div className="local-context-empty-hint">{t('context.emptyHint')}</div>
            </div>
          ) : (
            <div className="local-context-body">
              <div className="local-context-primary">
                <div className="local-context-ratio-row">
                  <span className="mono local-context-ratio">
                    {ctxTokens !== null && ctxWindow !== null && ctxWindow > 0
                      ? `${formatTokenCount(ctxTokens)} / ${formatTokenCount(ctxWindow)}`
                      : ctxTokens !== null
                        ? formatTokenCount(ctxTokens)
                        : '—'}
                    {ctxPct !== null && (
                      <span
                        className={`local-context-pct ctx-${ctxSeverity}`}
                        data-testid="local-context-pct"
                      >
                        {' '}
                        ({formatExactPct(ctxPct)})
                      </span>
                    )}
                  </span>
                  {remainingTokens !== null && (
                    <span
                      className="mono local-context-remaining"
                      data-testid="local-context-remaining"
                    >
                      {t('context.remaining', {
                        remaining: formatTokenCount(remainingTokens),
                      })}
                    </span>
                  )}
                </div>

                {ctxPct !== null && (
                  <div
                    className="progress-track context-popover-track"
                    role="progressbar"
                    aria-label={t('context.popoverTitle')}
                    aria-valuenow={Math.round(clampedPct)}
                    aria-valuemin={0}
                    aria-valuemax={100}
                  >
                    <div
                      className="progress-fill"
                      style={{ width: `${clampedPct}%`, background: barColor }}
                    />
                  </div>
                )}
              </div>

              <div className="local-context-chips mono">
                {cacheHit !== null && (
                  <span className={`local-context-chip cache-${cacheSeverity}`}>
                    {t('context.statCacheHit')}: {formatExactPct(cacheHit)}
                  </span>
                )}
                {tokensTotal !== null && (
                  <span className="local-context-chip">
                    {t('context.statTotalTokens')}: {formatTokenCount(tokensTotal)}
                  </span>
                )}
                {estCost !== null && (
                  <span className="local-context-chip">
                    {t('context.statEstCost')}: {formatCostUsd(estCost)}
                  </span>
                )}
                {modelLabel && (
                  <span className="local-context-chip" title={modelRaw}>
                    {modelLabel}
                  </span>
                )}
              </div>

              {expanded && (bd || sid) && (
                <div
                  className="local-context-details"
                  data-testid="local-context-breakdown"
                >
                  {bd && (
                    <div className="local-context-breakdown-grid mono">
                      <span>
                        {t('context.breakdownInput')}:{' '}
                        <strong>{formatTokenCount(bd.input_tokens)}</strong>
                      </span>
                      <span>
                        {t('context.breakdownCacheRead')}:{' '}
                        <strong>{formatTokenCount(bd.cache_read_tokens)}</strong>
                      </span>
                      {bd.cache_creation_tokens > 0 && (
                        <span>
                          {t('context.breakdownCacheWrite')}:{' '}
                          <strong>{formatTokenCount(bd.cache_creation_tokens)}</strong>
                          {typeof bd.cache_creation_5m_tokens === 'number' &&
                            bd.cache_creation_5m_tokens > 0 &&
                            ` (5m ${formatTokenCount(bd.cache_creation_5m_tokens)})`}
                          {typeof bd.cache_creation_1h_tokens === 'number' &&
                            bd.cache_creation_1h_tokens > 0 &&
                            ` (1h ${formatTokenCount(bd.cache_creation_1h_tokens)})`}
                        </span>
                      )}
                      <span>
                        {t('context.breakdownOutput')}:{' '}
                        <strong>{formatTokenCount(bd.output_tokens)}</strong>
                      </span>
                    </div>
                  )}
                  {sid && (
                    <div className="local-context-sid mono" title={sid}>
                      {t('context.metaSessionId')}: {sid}
                    </div>
                  )}
                </div>
              )}
            </div>
          )}
        </article>
      </div>
    );
  },
);
LocalContextCard.displayName = 'LocalContextCard';
