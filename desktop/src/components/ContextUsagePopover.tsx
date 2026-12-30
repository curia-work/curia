import React, { useCallback, useEffect, useState } from 'react';
import { Check, Copy, Layers, RefreshCw, X } from 'lucide-react';
import { useI18n } from '../i18n';
import type { SessionContextResponse } from '../types/protocol';
import { copyTextToClipboard } from '../utils/clipboard';
import {
  formatExactPct,
  formatTokenCount,
  getCacheHitSeverity,
  getContextSeverity,
} from '../utils/metrics';
import { formatCompactModelChip } from './ComposerBar';

export interface ContextUsagePopoverProps {
  id?: string;
  sessionName: string;
  data: SessionContextResponse;
  loading: boolean;
  style?: React.CSSProperties;
  popoverRef: React.RefObject<HTMLDivElement | null>;
  onRefresh: () => void;
  onClose: () => void;
}

function isFiniteNum(v: unknown): v is number {
  return typeof v === 'number' && Number.isFinite(v);
}

function formatExactCount(n: number): string {
  return Math.round(n).toLocaleString();
}

function formatShortSessionId(sid: string): string {
  const clean = sid.trim();
  if (clean.length <= 16) return clean;
  return `${clean.slice(0, 8)}…${clean.slice(-6)}`;
}

function formatLocalClock(iso?: string): string {
  const s = (iso || '').trim();
  if (!s) return '';
  const dt = new Date(s);
  if (Number.isNaN(dt.getTime())) return '';
  const p = (n: number) => String(n).padStart(2, '0');
  return `${p(dt.getHours())}:${p(dt.getMinutes())}:${p(dt.getSeconds())}`;
}

function formatCostUsd(usd: number): string {
  if (usd < 0.01 && usd > 0) return `$${usd.toFixed(4)}`;
  return `$${usd.toFixed(2)}`;
}

export const ContextUsagePopover: React.FC<ContextUsagePopoverProps> = React.memo(
  ({
    id = 'topbar-context-popover',
    sessionName,
    data,
    loading,
    style,
    popoverRef,
    onRefresh,
    onClose,
  }) => {
    const { t } = useI18n();
    const [copiedId, setCopiedId] = useState(false);

    useEffect(() => {
      setCopiedId(false);
    }, [data.session_id, sessionName]);

    const handleCopySessionId = useCallback(async () => {
      const sid = (data.session_id || '').trim();
      if (!sid) return;
      const ok = await copyTextToClipboard(sid);
      if (ok) {
        setCopiedId(true);
        setTimeout(() => setCopiedId(false), 1600);
      }
    }, [data.session_id]);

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
    const estCost = isFiniteNum(data.estimated_cost_usd) ? data.estimated_cost_usd : null;
    const bd = data.token_breakdown ?? null;

    const hasAnyData = Boolean(
      ctxPct !== null ||
        ctxTokens !== null ||
        tokensTotal !== null ||
        cacheHit !== null,
    );

    const ctxSeverity = ctxPct !== null ? getContextSeverity(ctxPct) : 'normal';
    const clampedCtxPct = ctxPct !== null ? Math.max(0, Math.min(100, ctxPct)) : 0;
    const cacheSeverity = cacheHit !== null ? getCacheHitSeverity(cacheHit) : 'good';

    const barColor =
      ctxSeverity === 'danger'
        ? 'var(--red)'
        : ctxSeverity === 'warn'
          ? 'var(--amber)'
          : 'var(--accent)';

    const breakdownTotal = bd
      ? Math.max(
          0,
          (bd.input_tokens || 0) +
            (bd.cache_read_tokens || 0) +
            (bd.cache_creation_tokens || 0) +
            (bd.output_tokens || 0),
        )
      : 0;

    const hasCacheWriteSplit = Boolean(
      bd &&
        ((typeof bd.cache_creation_5m_tokens === 'number' &&
          bd.cache_creation_5m_tokens > 0) ||
          (typeof bd.cache_creation_1h_tokens === 'number' &&
            bd.cache_creation_1h_tokens > 0)),
    );

    const modelRaw = (data.model || '').trim();
    const modelLabel = modelRaw ? formatCompactModelChip(modelRaw) : '—';
    const engineLabel = (data.engine || '').trim();
    const sid = (data.session_id || '').trim();
    const updatedClock = formatLocalClock(data.updated_at);

    return (
      <div
        ref={popoverRef}
        id={id}
        role="dialog"
        aria-label={t('context.popoverAria')}
        className="context-usage-popover"
        data-testid="context-usage-popover"
        style={style}
      >
        <div className="context-popover-header">
          <div className="context-popover-title-wrap">
            <Layers size={13} className="context-popover-icon" aria-hidden="true" />
            <span className="context-popover-title">{t('context.popoverTitle')}</span>
            <span className="context-popover-session-pill mono">{sessionName}</span>
          </div>
          <div className="context-popover-header-actions">
            <button
              type="button"
              className="quota-popover-close"
              data-testid="context-popover-refresh"
              aria-label={t('context.refreshTitle')}
              title={t('context.refreshTitle')}
              disabled={loading}
              onClick={onRefresh}
            >
              <RefreshCw
                size={12}
                className={loading ? 'is-spinning' : undefined}
                aria-hidden="true"
              />
            </button>
            <button
              type="button"
              className="quota-popover-close"
              data-testid="context-popover-close"
              aria-label={t('common.close')}
              onClick={onClose}
            >
              <X size={12} aria-hidden="true" />
            </button>
          </div>
        </div>

        {!hasAnyData ? (
          <div className="context-popover-empty" data-testid="context-popover-empty">
            <div className="context-popover-empty-title">{t('context.emptyTitle')}</div>
            <div className="context-popover-empty-hint">{t('context.emptyHint')}</div>
          </div>
        ) : (
          <>
            {/* Primary progress bar & ratio */}
            <div className="context-popover-hero" data-testid="context-popover-hero">
              <div className="context-popover-hero-top">
                <span className="context-popover-ratio mono">
                  {ctxTokens !== null && ctxWindow !== null && ctxWindow > 0 ? (
                    <>
                      <span title={formatExactCount(ctxTokens)}>
                        {formatTokenCount(ctxTokens)}
                      </span>
                      <span className="context-popover-slash"> / </span>
                      <span title={formatExactCount(ctxWindow)}>
                        {formatTokenCount(ctxWindow)}
                      </span>
                    </>
                  ) : ctxTokens !== null ? (
                    <span title={formatExactCount(ctxTokens)}>
                      {formatTokenCount(ctxTokens)}
                    </span>
                  ) : (
                    '—'
                  )}
                </span>
                {ctxPct !== null && (
                  <span
                    className={`context-popover-pct mono ctx-${ctxSeverity}`}
                    data-testid="context-popover-pct"
                    data-severity={ctxSeverity}
                  >
                    {formatExactPct(ctxPct)}
                  </span>
                )}
              </div>

              {ctxPct !== null && (
                <div
                  className="progress-track context-popover-track"
                  role="progressbar"
                  aria-label={t('context.popoverTitle')}
                  aria-valuenow={Math.round(clampedCtxPct)}
                  aria-valuemin={0}
                  aria-valuemax={100}
                >
                  <div
                    className="progress-fill"
                    data-testid="context-popover-bar-fill"
                    style={{
                      width: `${clampedCtxPct}%`,
                      background: barColor,
                    }}
                  />
                </div>
              )}

              <div className="context-popover-hero-sub">
                {remainingTokens !== null ? (
                  <span
                    className="mono context-popover-remaining"
                    data-testid="context-popover-remaining"
                    title={formatExactCount(remainingTokens)}
                  >
                    {t('context.remaining', {
                      remaining: formatTokenCount(remainingTokens),
                    })}
                  </span>
                ) : (
                  <span />
                )}
                {ctxSeverity !== 'normal' && (
                  <span className={`context-popover-severity-tag ctx-${ctxSeverity}`}>
                    {ctxSeverity === 'danger'
                      ? t('context.severityDanger')
                      : t('context.severityWarn')}
                  </span>
                )}
              </div>
            </div>

            {/* Core metrics grid */}
            <div className="context-popover-stats" data-testid="context-popover-stats">
              <div className="context-stat-tile">
                <span className="context-stat-label">{t('context.statCurrent')}</span>
                <span
                  className="context-stat-val mono"
                  title={ctxTokens !== null ? formatExactCount(ctxTokens) : undefined}
                >
                  {ctxTokens !== null ? formatTokenCount(ctxTokens) : '—'}
                </span>
              </div>
              <div className="context-stat-tile">
                <span className="context-stat-label">{t('context.statWindow')}</span>
                <span
                  className="context-stat-val mono"
                  title={ctxWindow !== null ? formatExactCount(ctxWindow) : undefined}
                >
                  {ctxWindow !== null && ctxWindow > 0
                    ? formatTokenCount(ctxWindow)
                    : '—'}
                </span>
              </div>
              <div className="context-stat-tile">
                <span className="context-stat-label">{t('context.statCacheHit')}</span>
                <span
                  className={`context-stat-val mono${
                    cacheHit !== null ? ` cache-${cacheSeverity}` : ''
                  }`}
                >
                  {cacheHit !== null ? formatExactPct(cacheHit) : '—'}
                </span>
              </div>
              <div className="context-stat-tile">
                <span className="context-stat-label">
                  {estCost !== null
                    ? t('context.statEstCost')
                    : t('context.statTotalTokens')}
                </span>
                <span
                  className="context-stat-val mono"
                  title={
                    tokensTotal !== null ? formatExactCount(tokensTotal) : undefined
                  }
                >
                  {estCost !== null ? (
                    <>
                      <span>{formatCostUsd(estCost)}</span>
                      {tokensTotal !== null && (
                        <span className="context-stat-sub">
                          {' · '}
                          {formatTokenCount(tokensTotal)}
                        </span>
                      )}
                    </>
                  ) : tokensTotal !== null ? (
                    formatTokenCount(tokensTotal)
                  ) : (
                    '—'
                  )}
                </span>
              </div>
            </div>

            {/* Token Breakdown */}
            {bd && breakdownTotal > 0 && (
              <div
                className="context-popover-breakdown"
                data-testid="context-popover-breakdown"
              >
                <div className="context-breakdown-head">
                  <span className="context-breakdown-title">
                    {t('context.breakdownTitle')}
                  </span>
                  {tokensTotal !== null && (
                    <span
                      className="context-breakdown-total mono"
                      title={formatExactCount(tokensTotal)}
                    >
                      {formatTokenCount(tokensTotal)}
                    </span>
                  )}
                </div>

                <div className="context-breakdown-bar" aria-hidden="true">
                  {bd.cache_read_tokens > 0 && (
                    <span
                      className="context-seg seg-cache-read"
                      style={{
                        width: `${(bd.cache_read_tokens / breakdownTotal) * 100}%`,
                      }}
                    />
                  )}
                  {bd.input_tokens > 0 && (
                    <span
                      className="context-seg seg-input"
                      style={{
                        width: `${(bd.input_tokens / breakdownTotal) * 100}%`,
                      }}
                    />
                  )}
                  {bd.cache_creation_tokens > 0 && (
                    <span
                      className="context-seg seg-cache-write"
                      style={{
                        width: `${(bd.cache_creation_tokens / breakdownTotal) * 100}%`,
                      }}
                    />
                  )}
                  {bd.output_tokens > 0 && (
                    <span
                      className="context-seg seg-output"
                      style={{
                        width: `${(bd.output_tokens / breakdownTotal) * 100}%`,
                      }}
                    />
                  )}
                </div>

                <div className="context-breakdown-list">
                  <div className="context-breakdown-row">
                    <span className="context-breakdown-key">
                      <span className="context-dot seg-input" aria-hidden="true" />
                      <span>{t('context.breakdownInput')}</span>
                    </span>
                    <span
                      className="context-breakdown-val mono"
                      title={formatExactCount(bd.input_tokens)}
                    >
                      {formatTokenCount(bd.input_tokens)}
                    </span>
                  </div>
                  <div className="context-breakdown-row">
                    <span className="context-breakdown-key">
                      <span className="context-dot seg-cache-read" aria-hidden="true" />
                      <span>{t('context.breakdownCacheRead')}</span>
                    </span>
                    <span
                      className="context-breakdown-val mono"
                      title={formatExactCount(bd.cache_read_tokens)}
                    >
                      {formatTokenCount(bd.cache_read_tokens)}
                    </span>
                  </div>
                  {(bd.cache_creation_tokens > 0 || hasCacheWriteSplit) && (
                    <>
                      <div className="context-breakdown-row">
                        <span className="context-breakdown-key">
                          <span
                            className="context-dot seg-cache-write"
                            aria-hidden="true"
                          />
                          <span>{t('context.breakdownCacheWrite')}</span>
                        </span>
                        <span
                          className="context-breakdown-val mono"
                          title={formatExactCount(bd.cache_creation_tokens)}
                        >
                          {formatTokenCount(bd.cache_creation_tokens)}
                        </span>
                      </div>
                      {hasCacheWriteSplit && (
                        <div className="context-breakdown-subrow mono">
                          {typeof bd.cache_creation_5m_tokens === 'number' &&
                            bd.cache_creation_5m_tokens > 0 && (
                              <span
                                title={formatExactCount(bd.cache_creation_5m_tokens)}
                              >
                                {t('context.breakdownCacheWrite5m')}{' '}
                                {formatTokenCount(bd.cache_creation_5m_tokens)}
                              </span>
                            )}
                          {typeof bd.cache_creation_1h_tokens === 'number' &&
                            bd.cache_creation_1h_tokens > 0 && (
                              <span
                                title={formatExactCount(bd.cache_creation_1h_tokens)}
                              >
                                {t('context.breakdownCacheWrite1h')}{' '}
                                {formatTokenCount(bd.cache_creation_1h_tokens)}
                              </span>
                            )}
                        </div>
                      )}
                    </>
                  )}
                  <div className="context-breakdown-row">
                    <span className="context-breakdown-key">
                      <span className="context-dot seg-output" aria-hidden="true" />
                      <span>{t('context.breakdownOutput')}</span>
                    </span>
                    <span
                      className="context-breakdown-val mono"
                      title={formatExactCount(bd.output_tokens)}
                    >
                      {formatTokenCount(bd.output_tokens)}
                    </span>
                  </div>
                </div>
              </div>
            )}
          </>
        )}

        {/* Meta Footer */}
        <div className="context-popover-meta" data-testid="context-popover-meta">
          <div className="context-meta-row">
            <span className="context-meta-label">{t('context.metaModel')}</span>
            <span className="context-meta-val mono" title={modelRaw || undefined}>
              {engineLabel ? `${engineLabel} · ` : ''}
              {modelLabel}
            </span>
          </div>
          {sid && (
            <div className="context-meta-row">
              <span className="context-meta-label">{t('context.metaSessionId')}</span>
              <button
                type="button"
                className="context-session-id-btn mono"
                data-testid="context-popover-copy-sid"
                title={
                  copiedId
                    ? t('context.copied')
                    : `${t('context.copySessionIdTitle')}: ${sid}`
                }
                onClick={() => void handleCopySessionId()}
              >
                <span>{formatShortSessionId(sid)}</span>
                {copiedId ? (
                  <Check size={11} style={{ color: 'var(--green)' }} aria-hidden="true" />
                ) : (
                  <Copy size={11} aria-hidden="true" />
                )}
              </button>
            </div>
          )}
          {updatedClock && (
            <div className="context-meta-updated mono">
              {loading
                ? t('context.refreshing')
                : t('context.metaUpdatedAt', { time: updatedClock })}
            </div>
          )}
        </div>
      </div>
    );
  },
);
ContextUsagePopover.displayName = 'ContextUsagePopover';
