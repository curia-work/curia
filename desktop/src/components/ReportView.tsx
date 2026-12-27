import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useShallow } from 'zustand/react/shallow';
import { FileText, ListTree, PanelLeftClose, PanelLeftOpen, X } from 'lucide-react';
import { useI18n } from '../i18n';
import { buildCommentAnchor, getDomRangeTextOffsets } from '../review/anchoring';
import {
  applyCssReviewHighlights,
  clearCssReviewHighlights,
  scrollToResolvedAnnotation,
  type ResolvedHighlightEntry,
} from '../review/highlights';
import { formatCircledNumber, makeDraftKey, useReviewStore } from '../review/reviewStore';
import { getDaemonClient, useWorkbenchStore } from '../store/workbenchStore';
import type { ReportFileMeta } from '../types/protocol';
import { MarkdownRenderer } from './MarkdownRenderer';
import {
  SelectionAnnotationOverlay,
  type PendingSelection,
} from './SelectionAnnotationOverlay';

export const REPORT_LIST_OPEN_STORAGE_KEY = 'curia.desktop.report_list';

export interface ReportOutlineHeadingItem {
  id: string;
  headingIndex: number;
  level: 1 | 2 | 3;
  label: string;
}

const FENCE_OPEN_RE = /^ {0,3}(`{3,}|~{3,})([^\n]*)$/;
const ATX_HEADING_RE = /^ {0,3}(#{1,3})(?:[ \t]+(.*))?$/;

function isFenceCloseLine(line: string, fenceChar: string, fenceLen: number): boolean {
  let lead = 0;
  while (lead < line.length && lead < 4 && line[lead] === ' ') {
    lead += 1;
  }
  if (lead > 3 || lead >= line.length || line[lead] !== fenceChar) return false;
  let count = 0;
  while (lead + count < line.length && line[lead + count] === fenceChar) {
    count += 1;
  }
  if (count < fenceLen) return false;
  for (let i = lead + count; i < line.length; i += 1) {
    const ch = line[i];
    if (ch !== ' ' && ch !== '\t') return false;
  }
  return true;
}

function cleanHeadingInlineMarkdown(raw: string): string {
  // Strip optional CommonMark closing `#` sequence preceded by whitespace (or all `#`).
  let s = raw.trim().replace(/(?:^|[ \t]+)#+[ \t]*$/, '').trim();
  if (!s) return '';
  // Images ![alt](url) -> alt, Links [text](url) -> text
  s = s.replace(/!\[([^\]]*)\]\([^)]*\)/g, '$1');
  s = s.replace(/\[([^\]]+)\]\([^)]*\)/g, '$1');
  // Inline code spans `` `code` `` -> `code`
  s = s.replace(/`+([^`]+?)`+/g, '$1');
  // Emphasis / strikethrough wrappers (**text**, __text__, *text*, _text_, ~~text~~)
  s = s.replace(/\*\*([^*]+)\*\*/g, '$1');
  s = s.replace(/__([^_]+)__/g, '$1');
  s = s.replace(/~~([^~]+)~~/g, '$1');
  s = s.replace(/(^|\s)\*([^*]+)\*(?=\s|$)/g, '$1$2');
  s = s.replace(/(^|\s)_([^_]+)_(?=\s|$)/g, '$1$2');
  // Backslash escapes
  s = s.replace(/\\([\\`*_{}[\]()#+\-.!])/g, '$1');
  return s.replace(/\s+/g, ' ').trim();
}

function normalizeHeadingMatchText(text: string): string {
  return String(text || '').replace(/\s+/g, ' ').trim();
}

/**
 * Extract `#` / `##` / `###` ATX headings from a Markdown report document in document order,
 * strictly skipping fenced code blocks (` ``` ` and `~~~`).
 */
export function extractReportOutlineHeadings(markdown: string): ReportOutlineHeadingItem[] {
  const raw = String(markdown || '');
  if (!raw.trim()) return [];
  const lines = raw.replace(/\r\n/g, '\n').split('\n');
  const items: ReportOutlineHeadingItem[] = [];

  let inFence = false;
  let fenceChar = '';
  let fenceLen = 0;

  for (const line of lines) {
    if (inFence) {
      if (isFenceCloseLine(line, fenceChar, fenceLen)) {
        inFence = false;
        fenceChar = '';
        fenceLen = 0;
      }
      continue;
    }

    const fenceMatch = FENCE_OPEN_RE.exec(line);
    if (fenceMatch) {
      const marker = fenceMatch[1];
      const info = fenceMatch[2] || '';
      if (!(marker[0] === '`' && info.includes('`'))) {
        inFence = true;
        fenceChar = marker[0];
        fenceLen = marker.length;
        continue;
      }
    }

    const headingMatch = ATX_HEADING_RE.exec(line);
    if (!headingMatch) continue;
    const hashes = headingMatch[1];
    const rest = headingMatch[2] ?? '';
    const label = cleanHeadingInlineMarkdown(rest);
    if (!label) continue;

    const headingIndex = items.length;
    items.push({
      id: `report-heading-${headingIndex}`,
      headingIndex,
      level: hashes.length as 1 | 2 | 3,
      label,
    });
  }

  return items;
}

/**
 * Display the Report TOC only when the report has >= 2 distinct headings.
 */
export function shouldDisplayReportOutline(headings: ReportOutlineHeadingItem[]): boolean {
  if (headings.length < 2) return false;
  const distinct = new Set(headings.map((h) => h.label.trim().toLowerCase()));
  return distinct.size >= 2;
}

function prefersReducedMotion(): boolean {
  try {
    if (
      typeof window !== 'undefined' &&
      typeof window.matchMedia === 'function' &&
      window.matchMedia('(prefers-reduced-motion: reduce)').matches
    ) {
      return true;
    }
  } catch {
    // ignore matchMedia errors in non-browser environments
  }
  return false;
}

function pad2(n: number): string {
  return String(n).padStart(2, '0');
}

export function formatReportMtime(rawMtime?: string): string {
  const s = (rawMtime || '').trim();
  if (!s) return '';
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

export function loadReportListOpen(): boolean {
  try {
    const v = localStorage.getItem(REPORT_LIST_OPEN_STORAGE_KEY);
    if (v === 'false') return false;
    if (v === 'true') return true;
  } catch {
    // ignore storage errors
  }
  return true;
}

export function saveReportListOpen(open: boolean): void {
  try {
    localStorage.setItem(REPORT_LIST_OPEN_STORAGE_KEY, String(open));
  } catch {
    // ignore storage errors
  }
}

interface ReportViewProps {
  serverId: string;
  sessionName: string;
  reports: ReportFileMeta[];
}

export const ReportView: React.FC<ReportViewProps> = ({
  serverId,
  sessionName,
  reports,
}) => {
  const { t } = useI18n();
  const {
    selectedReportPath,
    outlineOpen,
    toggleOutline,
    selectReport,
    sendMessage,
    uploadAttachment,
  } = useWorkbenchStore(
    useShallow((s) => ({
      selectedReportPath: s.selectedReportPath,
      outlineOpen: s.outlineOpen,
      toggleOutline: s.toggleOutline,
      selectReport: s.selectReport,
      sendMessage: s.sendMessage,
      uploadAttachment: s.uploadAttachment,
    })),
  );

  const draftKey = makeDraftKey(serverId, sessionName);
  const draft = useReviewStore((s) => s.drafts[draftKey]);
  const focusedItemId = useReviewStore((s) => s.focusedItemId);
  const focusNonce = useReviewStore((s) => s.focusNonce);
  const addItem = useReviewStore((s) => s.addItem);
  const setFocusedItemId = useReviewStore((s) => s.setFocusedItemId);

  const activePath = selectedReportPath || reports[0]?.path || '';
  const contentObj = useWorkbenchStore((s) =>
    activePath ? s.fileCache[`${serverId}::${activePath}`] : undefined,
  );
  const scrollPaneRef = useRef<HTMLDivElement>(null);
  const contentRef = useRef<HTMLDivElement>(null);
  const resolvedRef = useRef<Map<string, ResolvedHighlightEntry>>(new Map());
  const [pendingSelection, setPendingSelection] = useState<PendingSelection | null>(null);
  const [reportListOpen, setReportListOpen] = useState<boolean>(() =>
    loadReportListOpen(),
  );

  const toggleReportList = useCallback(() => {
    setReportListOpen((prev) => {
      const next = !prev;
      saveReportListOpen(next);
      return next;
    });
  }, []);

  useEffect(() => {
    setPendingSelection(null);
  }, [serverId, sessionName, activePath]);

  useEffect(() => {
    if (activePath && !contentObj) {
      void selectReport(activePath);
    }
  }, [activePath, contentObj, selectReport]);

  const reportMarkdown = contentObj?.content ?? '';
  const outlineHeadings = useMemo(
    () => extractReportOutlineHeadings(reportMarkdown),
    [reportMarkdown],
  );
  const hasMeaningfulOutline = useMemo(
    () => shouldDisplayReportOutline(outlineHeadings),
    [outlineHeadings],
  );

  const handleTocClick = useCallback(
    (item: ReportOutlineHeadingItem) => {
      const root = contentRef.current;
      if (!root) return;
      const domHeadings = Array.from(root.querySelectorAll<HTMLElement>('h1, h2, h3'));
      if (domHeadings.length === 0) return;

      const targetLabelNorm = normalizeHeadingMatchText(item.label);
      let targetEl: HTMLElement | undefined = domHeadings[item.headingIndex];

      // Verify exact ordinal match (handles duplicates cleanly); if Setext/HTML headings shifted indices,
      // fall back to the Nth DOM heading with the same normalized text.
      if (
        !targetEl ||
        normalizeHeadingMatchText(targetEl.textContent || '') !== targetLabelNorm
      ) {
        let occurrenceIdx = 0;
        for (let i = 0; i < item.headingIndex && i < outlineHeadings.length; i += 1) {
          if (normalizeHeadingMatchText(outlineHeadings[i].label) === targetLabelNorm) {
            occurrenceIdx += 1;
          }
        }
        const matched = domHeadings.filter(
          (el) => normalizeHeadingMatchText(el.textContent || '') === targetLabelNorm,
        );
        if (matched[occurrenceIdx]) {
          targetEl = matched[occurrenceIdx];
        } else if (matched[0]) {
          targetEl = matched[0];
        }
      }

      if (!targetEl) return;
      const behavior: ScrollBehavior = prefersReducedMotion() ? 'auto' : 'smooth';
      const pane = scrollPaneRef.current;
      if (
        pane &&
        typeof pane.scrollTo === 'function' &&
        typeof pane.getBoundingClientRect === 'function' &&
        typeof targetEl.getBoundingClientRect === 'function'
      ) {
        const paneRect = pane.getBoundingClientRect();
        const targetRect = targetEl.getBoundingClientRect();
        if (paneRect.height > 0 || targetRect.top !== 0) {
          const top = Math.max(0, pane.scrollTop + (targetRect.top - paneRect.top) - 12);
          pane.scrollTo({ top, behavior });
          return;
        }
      }
      if (typeof targetEl.scrollIntoView === 'function') {
        targetEl.scrollIntoView({ behavior, block: 'start' });
      }
    },
    [outlineHeadings],
  );

  const reportItems = useMemo(
    () =>
      (draft?.items ?? []).filter(
        (i) => i.anchor.source_type === 'report_file' && i.anchor.file_path === activePath,
      ),
    [draft, activePath],
  );

  useEffect(() => {
    if (!contentRef.current || !activePath) return;
    const resolved = applyCssReviewHighlights(
      [
        {
          element: contentRef.current,
          matchesAnchor: (item) =>
            item.anchor.source_type === 'report_file' &&
            item.anchor.file_path === activePath,
        },
      ],
      reportItems,
      focusedItemId,
    );
    const map = new Map<string, ResolvedHighlightEntry>();
    for (const e of resolved) map.set(e.item.id, e);
    resolvedRef.current = map;
    return () => clearCssReviewHighlights();
  }, [activePath, contentObj?.content, reportItems, focusedItemId]);

  useEffect(() => {
    if (!focusedItemId) return;
    const hit = resolvedRef.current.get(focusedItemId);
    if (hit?.range) scrollToResolvedAnnotation(hit.range);
  }, [focusedItemId, focusNonce, activePath, contentObj?.content]);

  const handleMouseUp = () => {
    const sel = window.getSelection();
    if (!sel || sel.isCollapsed || sel.rangeCount === 0 || !contentRef.current || !activePath) return;
    if (!sel.toString().trim()) return;
    const range = sel.getRangeAt(0);
    const offsets = getDomRangeTextOffsets(contentRef.current, range);
    if (!offsets) return;
    const rect = range.getBoundingClientRect();
    const anchor = buildCommentAnchor({
      sourceType: 'report_file',
      fullText: offsets.fullText,
      startOffset: offsets.start,
      endOffset: offsets.end,
      filePath: activePath,
    });
    setPendingSelection({
      anchor,
      rect: {
        top: rect.top || 120,
        left: rect.left || 240,
        bottom: rect.bottom || (rect.top || 120) + 20,
      },
      range: typeof range.cloneRange === 'function' ? range.cloneRange() : range,
    });
  };

  if (reports.length === 0) {
    return (
      <div className="scroll-pane" style={{ color: 'var(--text-muted)', textAlign: 'center' }}>
        {t('report.empty')}
      </div>
    );
  }

  return (
    <div className={`diff-layout ${reportListOpen ? '' : 'report-list-collapsed'}`}>
      {reportListOpen && (
        <div className="diff-file-list" aria-label={t('report.listAria')}>
          <div className="group-heading report-list-heading">
            <span>{t('report.listTitle')}</span>
            <button
              type="button"
              className="btn btn-ghost btn-sm pane-collapse-btn"
              aria-label={t('report.collapseAria')}
              title={t('report.collapseAria')}
              onClick={toggleReportList}
            >
              <PanelLeftClose size={13} />
            </button>
          </div>
          {reports.map((r) => (
            <button
              key={r.path}
              type="button"
              className={`diff-file-btn ${r.path === activePath ? 'active' : ''}`}
              onClick={() => void selectReport(r.path)}
            >
              <span style={{ display: 'inline-flex', alignItems: 'center', gap: 5, fontWeight: 600 }}>
                <FileText size={12} />
                <span>{r.title}</span>
              </span>
              <span
                className="mono"
                style={{ fontSize: 10.5, color: 'var(--text-muted)' }}
                title={r.mtime}
              >
                {formatReportMtime(r.mtime)}
              </span>
            </button>
          ))}
        </div>
      )}

      <div className="report-reader-with-toc">
        <div
          ref={scrollPaneRef}
          className="scroll-pane"
          data-testid="report-scroll-pane"
          onMouseUp={handleMouseUp}
        >
          <div className="report-header-bar">
            {!reportListOpen && (
              <button
                type="button"
                className="btn btn-ghost btn-sm report-expand-btn"
                aria-label={t('report.expandAria')}
                title={t('report.expandAria')}
                onClick={toggleReportList}
              >
                <PanelLeftOpen size={13} />
                <span>{t('report.expandLabel', { count: reports.length })}</span>
              </button>
            )}
            <span className="mono report-header-path" title={activePath}>
              {activePath}
            </span>
          </div>

          <div ref={contentRef} style={{ maxWidth: reportListOpen ? 820 : 1040 }}>
            <MarkdownRenderer markdown={contentObj?.content ?? t('report.loading')} />
          </div>

          {reportItems.length > 0 && (
            <div className="block-badges" style={{ marginTop: 14 }}>
              {reportItems.map((ann) => (
                <button
                  key={ann.id}
                  type="button"
                  className={`annotation-badge-chip ${
                    focusedItemId === ann.id ? 'focused' : ''
                  }`}
                  onClick={() => setFocusedItemId(ann.id)}
                >
                  <span>{formatCircledNumber(ann.index)}</span>
                  <span>{ann.comment}</span>
                </button>
              ))}
            </div>
          )}
        </div>

        {!outlineOpen && hasMeaningfulOutline && (
          <button
            type="button"
            className="btn btn-sm toc-expand-pill"
            aria-label={t('stream.tocExpandAria')}
            title={t('stream.tocExpandAria')}
            onClick={toggleOutline}
          >
            <ListTree size={12} />
            <span>{t('stream.tocExpandLabel', { count: outlineHeadings.length })}</span>
          </button>
        )}

        {outlineOpen && hasMeaningfulOutline && (
          <aside className="toc-sidebar" aria-label={t('stream.tocAria')}>
            <div className="toc-header-row">
              <span className="toc-title" style={{ marginBottom: 0 }}>
                {t('stream.tocTitle')}
              </span>
              <button
                type="button"
                className="btn btn-ghost btn-sm icon-only-btn"
                aria-label={t('stream.tocCollapseAria')}
                title={t('stream.tocCollapseTitle')}
                onClick={toggleOutline}
              >
                <X size={12} />
              </button>
            </div>
            {outlineHeadings.map((h) => (
              <button
                key={h.id}
                type="button"
                className={`toc-link toc-level-${h.level}`}
                title={h.label}
                onClick={() => handleTocClick(h)}
              >
                {h.label}
              </button>
            ))}
          </aside>
        )}
      </div>

      <SelectionAnnotationOverlay
        pending={pendingSelection}
        onDismiss={() => {
          setPendingSelection(null);
          window.getSelection()?.removeAllRanges();
        }}
        onAddAnnotation={(anchor, comment, attachments) => {
          addItem(
            serverId,
            sessionName,
            anchor,
            comment,
            attachments,
            getDaemonClient(serverId),
          );
        }}
        onAskImmediately={(anchor) => {
          void sendMessage(
            t('report.askImmediatelyPrompt', {
              path: activePath,
              quote: anchor.quote.exact,
            }),
          );
        }}
        onUploadAttachment={(req) => uploadAttachment(req)}
      />
    </div>
  );
};
