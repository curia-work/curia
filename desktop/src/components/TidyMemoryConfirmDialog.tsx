import React, { useEffect } from 'react';
import { useShallow } from 'zustand/react/shallow';
import { AlertTriangle, Loader2, Sparkles, X } from 'lucide-react';
import { useI18n } from '../i18n';
import {
  resolveEffectiveSessionStatus,
  sessionCacheKey,
  useWorkbenchStore,
} from '../store/workbenchStore';

export const TidyMemoryConfirmDialog: React.FC = () => {
  const { t } = useI18n();
  const {
    open,
    targetServerId,
    submitting,
    runningWorkersCount,
    setOpen,
    tidySecretaryMemory,
  } = useWorkbenchStore(
    useShallow((s) => {
      const sid = s.tidyMemoryDialogServerId || s.selectedServerId || s.serverOrder[0] || '';
      const entry = sid ? s.servers[sid] : undefined;
      const sessions = entry?.state?.sessions ?? [];
      let running = 0;
      for (const sess of sessions) {
        if (sess.role === 'secretary' || sess.name === 'secretary') continue;
        const effStatus = resolveEffectiveSessionStatus(
          sess,
          s.turnsCache[sessionCacheKey(sid, sess.name)],
        );
        if (
          effStatus === 'running' ||
          effStatus === 'starting' ||
          effStatus === 'waiting_permission' ||
          effStatus === 'discussing'
        ) {
          running += 1;
        }
      }
      return {
        open: s.tidyMemoryDialogOpen,
        targetServerId: sid,
        submitting: s.tidyMemorySubmitting,
        runningWorkersCount: running,
        setOpen: s.setTidyMemoryDialogOpen,
        tidySecretaryMemory: s.tidySecretaryMemory,
      };
    }),
  );

  useEffect(() => {
    if (!open) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.preventDefault();
        e.stopPropagation();
        if (!submitting) {
          setOpen(false);
        }
      }
    };
    window.addEventListener('keydown', onKeyDown, true);
    return () => window.removeEventListener('keydown', onKeyDown, true);
  }, [open, submitting, setOpen]);

  if (!open) return null;

  const handleClose = () => {
    if (!submitting) {
      setOpen(false);
    }
  };

  const handleConfirm = async () => {
    if (submitting) return;
    try {
      await tidySecretaryMemory(targetServerId || undefined, { rotate_session: true });
    } catch {
      // Error toast is already displayed by store action
    }
  };

  return (
    <div
      className="modal-backdrop tidy-memory-modal-backdrop"
      onClick={handleClose}
    >
      <div
        className="modal-card tidy-memory-modal-card"
        role="dialog"
        aria-modal="true"
        aria-labelledby="tidy-memory-dialog-title"
        data-testid="tidy-memory-confirm-dialog"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="tidy-memory-modal-header">
          <div className="tidy-memory-modal-title-wrap">
            <Sparkles size={16} className="tidy-memory-accent-icon" />
            <h3 id="tidy-memory-dialog-title" className="tidy-memory-modal-title">
              {t('memory.tidyDialogTitle')}
            </h3>
          </div>
          <button
            type="button"
            className="btn btn-sm btn-ghost icon-only-btn"
            aria-label={t('common.close')}
            disabled={submitting}
            onClick={handleClose}
          >
            <X size={15} />
          </button>
        </div>

        <p className="tidy-memory-modal-intro">{t('memory.tidyDialogIntro')}</p>

        <ol className="tidy-memory-checklist">
          <li>{t('memory.tidyDialogStep1')}</li>
          <li>{t('memory.tidyDialogStep2')}</li>
          <li>{t('memory.tidyDialogStep3')}</li>
        </ol>

        {runningWorkersCount > 0 && (
          <div
            className="tidy-memory-warning-banner"
            role="status"
            data-testid="tidy-memory-active-workers-notice"
          >
            <AlertTriangle size={14} className="tidy-memory-warning-icon" />
            <span>
              {t('memory.tidyDialogActiveWorkersNotice', {
                count: runningWorkersCount,
              })}
            </span>
          </div>
        )}

        <div className="tidy-memory-modal-actions">
          <button
            type="button"
            className="btn btn-sm"
            data-testid="tidy-memory-cancel-btn"
            disabled={submitting}
            onClick={handleClose}
          >
            {t('common.cancel')}
          </button>
          <button
            type="button"
            className="btn btn-sm btn-primary"
            data-testid="tidy-memory-confirm-btn"
            disabled={submitting}
            onClick={() => void handleConfirm()}
          >
            {submitting ? (
              <Loader2 size={13} className="spin" />
            ) : (
              <Sparkles size={13} />
            )}
            <span>
              {submitting
                ? t('memory.tidyDialogSubmitting')
                : t('memory.tidyDialogConfirm')}
            </span>
          </button>
        </div>
      </div>
    </div>
  );
};
