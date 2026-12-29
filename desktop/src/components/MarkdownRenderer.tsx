import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import hljs from 'highlight.js/lib/common';
import { Check, Copy, FolderOpen } from 'lucide-react';
import ReactMarkdown, { defaultUrlTransform, type Components } from 'react-markdown';
import remarkGfm from 'remark-gfm';
import { getDesktopBridge } from '../api/bridge';
import { copyTextToClipboard } from '../utils/clipboard';
import { useI18n } from '../i18n';
import { useWorkbenchStore } from '../store/workbenchStore';
import { formatMessageMarkdown } from '../utils/messageFormatting';
import { isSafeExternalHttpUrl, parseLocalFileUrl } from '../utils/url';

interface CodeBlockProps {
  language?: string;
  code: string;
}

/**
 * Strip outer Markdown code fences (```lang ... ``` or ~~~lang ... ~~~)
 * produced by backend `split_markdown_blocks`, extracting the language identifier.
 * Plain (unfenced) code is returned unchanged with `fallbackLanguage`.
 */
export function parseFencedCodeBlock(
  rawMarkdown: string,
  fallbackLanguage?: string,
): { language?: string; code: string } {
  const normalized = rawMarkdown.replace(/\r\n/g, '\n');
  const lines = normalized.split('\n');
  if (lines.length === 0) {
    return { language: fallbackLanguage, code: rawMarkdown };
  }
  const openMatch = /^ {0,3}(`{3,}|~{3,})([^\n]*)$/.exec(lines[0]);
  if (!openMatch) {
    return { language: fallbackLanguage, code: rawMarkdown };
  }
  const fence = openMatch[1];
  const fenceChar = fence[0];
  const fenceLen = fence.length;
  const info = openMatch[2].trim();
  // CommonMark: backtick fence info strings cannot contain backticks
  if (fenceChar === '`' && info.includes('`')) {
    return { language: fallbackLanguage, code: rawMarkdown };
  }

  const extractedLang = info.split(/\s+/)[0] || undefined;
  const bodyLines = lines.slice(1);

  if (bodyLines.length > 0) {
    let lastIdx = bodyLines.length - 1;
    while (lastIdx >= 0 && bodyLines[lastIdx].trim() === '') {
      lastIdx -= 1;
    }
    if (lastIdx >= 0) {
      const closeRe = new RegExp(`^ {0,3}${fenceChar}{${fenceLen},}[ \\t]*$`);
      if (closeRe.test(bodyLines[lastIdx])) {
        bodyLines.splice(lastIdx);
      }
    }
  }

  return {
    language: fallbackLanguage || extractedLang,
    code: bodyLines.join('\n'),
  };
}

const HighlightedCodeBlockImpl: React.FC<CodeBlockProps> = ({ language, code }) => {
  const { t } = useI18n();
  const [copyState, setCopyState] = useState<'idle' | 'copied' | 'failed'>('idle');
  const mountedRef = useRef(true);
  const copyTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (copyTimerRef.current !== null) {
        clearTimeout(copyTimerRef.current);
      }
    };
  }, []);

  const highlightedHtml = useMemo(() => {
    try {
      if (language && hljs.getLanguage(language)) {
        return hljs.highlight(code, { language }).value;
      }
      return hljs.highlightAuto(code).value;
    } catch {
      return null;
    }
  }, [code, language]);

  const handleCopy = useCallback(async () => {
    const ok = await copyTextToClipboard(code);
    if (!mountedRef.current) return;
    setCopyState(ok ? 'copied' : 'failed');
    if (copyTimerRef.current !== null) {
      clearTimeout(copyTimerRef.current);
    }
    copyTimerRef.current = setTimeout(
      () => {
        copyTimerRef.current = null;
        if (mountedRef.current) {
          setCopyState('idle');
        }
      },
      ok ? 1500 : 2400,
    );
  }, [code]);

  return (
    <div className="code-block-card">
      <div className="code-block-header">
        <span className="mono">{language || 'text'}</span>
        <button
          type="button"
          className="btn btn-ghost btn-sm"
          onClick={() => void handleCopy()}
          aria-label={t('markdown.copyCodeAria')}
        >
          {copyState === 'copied' ? <Check size={13} /> : <Copy size={13} />}
          <span>
            {copyState === 'copied'
              ? t('common.copied')
              : copyState === 'failed'
                ? t('common.copyFailed')
                : t('common.copy')}
          </span>
        </button>
      </div>
      <pre>
        {highlightedHtml ? (
          <code
            className="hljs"
            dangerouslySetInnerHTML={{ __html: highlightedHtml }}
          />
        ) : (
          <code>{code}</code>
        )}
      </pre>
    </div>
  );
};

export const HighlightedCodeBlock = React.memo(HighlightedCodeBlockImpl);
HighlightedCodeBlock.displayName = 'HighlightedCodeBlock';

interface MdastNode {
  type: string;
  value?: string;
  url?: string;
  children?: MdastNode[];
}

const BARE_FILE_URL_RE = /file:\/\/[^\s<>'"`]+/gi;
const TRAILING_PUNCT_RE = /[.,;:!?。，；：！？、」』】》]+$/;
const SKIP_AUTOLINK_PARENTS = new Set([
  'link',
  'linkReference',
  'definition',
  'code',
  'inlineCode',
  'html',
]);

function trimBareFileUrlCandidate(raw: string): string {
  let candidate = raw;
  while (candidate.length > 0) {
    const before = candidate;
    candidate = candidate.replace(TRAILING_PUNCT_RE, '');
    const pairs: Array<[string, string]> = [
      ['(', ')'],
      ['[', ']'],
      ['{', '}'],
      ['（', '）'],
    ];
    for (const [open, close] of pairs) {
      while (candidate.endsWith(close)) {
        const opens = candidate.split(open).length - 1;
        const closes = candidate.split(close).length - 1;
        if (closes > opens) {
          candidate = candidate.slice(0, -1);
        } else {
          break;
        }
      }
    }
    if (candidate === before) {
      break;
    }
  }
  return candidate;
}

/**
 * Turns bare `file:///...` URLs inside plain Markdown text nodes into link
 * nodes (matching how remark-gfm autolinks `https://...`), while strictly
 * skipping code blocks, inline code, and existing Markdown links.
 */
function remarkAutolinkFileUrls() {
  return (tree: MdastNode) => {
    const walk = (node: MdastNode): void => {
      if (SKIP_AUTOLINK_PARENTS.has(node.type)) return;
      if (!Array.isArray(node.children) || node.children.length === 0) return;

      const nextChildren: MdastNode[] = [];
      let changed = false;

      for (const child of node.children) {
        if (
          child.type === 'text' &&
          typeof child.value === 'string' &&
          /file:\/\//i.test(child.value)
        ) {
          const text = child.value;
          BARE_FILE_URL_RE.lastIndex = 0;
          let lastIndex = 0;
          let matchedAny = false;
          let match: RegExpExecArray | null;

          while ((match = BARE_FILE_URL_RE.exec(text)) !== null) {
            const rawMatch = match[0];
            const candidate = trimBareFileUrlCandidate(rawMatch);
            if (!candidate || parseLocalFileUrl(candidate) === null) {
              continue;
            }
            const start = match.index;
            if (start > lastIndex) {
              nextChildren.push({ type: 'text', value: text.slice(lastIndex, start) });
            }
            nextChildren.push({
              type: 'link',
              url: candidate,
              children: [{ type: 'text', value: candidate }],
            });
            lastIndex = start + candidate.length;
            matchedAny = true;
          }

          if (matchedAny) {
            if (lastIndex < text.length) {
              nextChildren.push({ type: 'text', value: text.slice(lastIndex) });
            }
            changed = true;
          } else {
            nextChildren.push(child);
          }
        } else {
          walk(child);
          nextChildren.push(child);
        }
      }

      if (changed) {
        node.children = nextChildren;
      }
    };

    walk(tree);
  };
}

interface LocalFileLinkProps {
  href: string;
  localPath: string;
  children: React.ReactNode;
}

const LocalFileLinkImpl: React.FC<LocalFileLinkProps> = ({ href, localPath, children }) => {
  const { t } = useI18n();
  const [busy, setBusy] = useState(false);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const triggerOpen = useCallback(
    async (reveal: boolean) => {
      if (busy) return;
      setBusy(true);
      const showToast = useWorkbenchStore.getState().showToast;
      try {
        const bridge = getDesktopBridge();
        if (typeof bridge.openLocalPath !== 'function') {
          const copied = await copyTextToClipboard(localPath);
          showToast(
            copied
              ? t('markdown.fileLinkBrowserCopied', { path: localPath })
              : t('markdown.fileLinkBrowserUnsupported', { path: localPath }),
            copied ? 'info' : 'error',
          );
          return;
        }
        const res = await bridge.openLocalPath(localPath, { reveal });
        if (res.ok) {
          if (!reveal && (res.downgraded || res.revealed)) {
            showToast(t('markdown.fileLinkDowngradedToFolder'), 'info');
          }
          return;
        }
        if (res.unsupported) {
          const copied = await copyTextToClipboard(localPath);
          showToast(
            copied
              ? t('markdown.fileLinkBrowserCopied', { path: localPath })
              : t('markdown.fileLinkBrowserUnsupported', { path: localPath }),
            copied ? 'info' : 'error',
          );
          return;
        }
        showToast(
          t('markdown.fileLinkOpenFailed', { error: res.error || localPath }),
          'error',
        );
      } catch (err) {
        const msg = err instanceof Error ? err.message : String(err || localPath);
        showToast(t('markdown.fileLinkOpenFailed', { error: msg }), 'error');
      } finally {
        if (mountedRef.current) {
          setBusy(false);
        }
      }
    },
    [busy, localPath, t],
  );

  const revealLabel = t('markdown.revealInFolder');

  return (
    <span className="md-file-link-wrap">
      <a
        href={href}
        className="md-file-link"
        title={t('markdown.fileLinkOpenTitle', { path: localPath })}
        onClick={(e) => {
          e.preventDefault();
          const reveal = e.altKey || e.shiftKey;
          void triggerOpen(reveal);
        }}
        style={{ color: 'var(--accent)' }}
      >
        {children}
      </a>
      <button
        type="button"
        className="md-file-reveal-btn"
        title={revealLabel}
        aria-label={revealLabel}
        disabled={busy}
        onClick={(e) => {
          e.preventDefault();
          e.stopPropagation();
          void triggerOpen(true);
        }}
      >
        <FolderOpen size={12} aria-hidden="true" />
      </button>
    </span>
  );
};

const LocalFileLink = React.memo(LocalFileLinkImpl);
LocalFileLink.displayName = 'LocalFileLink';

function stripTrailingHorizontalWhitespace(value: string): string {
  let end = value.length;
  while (end > 0 && (value[end - 1] === ' ' || value[end - 1] === '\t')) {
    end -= 1;
  }
  return end === value.length ? value : value.slice(0, end);
}

/**
 * Zero-dependency remark plugin equivalent to `remark-breaks`:
 * turns single newlines (`\n`) inside Markdown `text` nodes into `{ type: 'break' }`
 * (`<br />`) so multi-line chat messages and reports never collapse into one line,
 * while leaving `code`, `inlineCode`, URLs, and tables completely untouched.
 */
function remarkSoftBreaks() {
  return (tree: MdastNode) => {
    const walk = (node: MdastNode): void => {
      if (!Array.isArray(node.children) || node.children.length === 0) return;

      const nextChildren: MdastNode[] = [];
      let changed = false;

      for (const child of node.children) {
        if (
          child.type === 'text' &&
          typeof child.value === 'string' &&
          child.value.includes('\n')
        ) {
          const parts = child.value.split(/\r?\n/);
          for (let i = 0; i < parts.length; i += 1) {
            const segment =
              i < parts.length - 1
                ? stripTrailingHorizontalWhitespace(parts[i])
                : parts[i];
            if (segment) {
              nextChildren.push({ type: 'text', value: segment });
            }
            if (i < parts.length - 1) {
              nextChildren.push({ type: 'break' });
            }
          }
          changed = true;
        } else {
          walk(child);
          nextChildren.push(child);
        }
      }

      if (changed) {
        node.children = nextChildren;
      }
    };

    walk(tree);
  };
}

/**
 * Module-level stable plugin, URL transform & component registries so
 * `react-markdown` never invalidates its pipeline or rebuilds the AST on
 * unrelated re-renders.
 */
const REMARK_PLUGINS = [remarkGfm, remarkAutolinkFileUrls, remarkSoftBreaks];

function transformMarkdownUrl(
  url: string,
  key: string,
  node: Readonly<{ tagName?: string }>,
): string {
  if (key === 'href' && node?.tagName === 'a' && parseLocalFileUrl(url) !== null) {
    return url.trim();
  }
  return defaultUrlTransform(url);
}

const MARKDOWN_COMPONENTS: Components = {
  code(props) {
    const { className, children, ...rest } = props;
    const match = /language-([\w-]+)/.exec(className || '');
    const text = String(children ?? '').replace(/\n$/, '');
    const isBlock = Boolean(match) || text.includes('\n');
    if (isBlock) {
      return <HighlightedCodeBlock language={match?.[1]} code={text} />;
    }
    return (
      <code className={className} {...rest}>
        {children}
      </code>
    );
  },
  pre({ children }) {
    return <>{children}</>;
  },
  table({ children, ...rest }) {
    return (
      <div className="md-table-wrap">
        <table {...rest}>{children}</table>
      </div>
    );
  },
  a({ href, children }) {
    const trimmedHref = (href ?? '').trim();
    const localPath = parseLocalFileUrl(trimmedHref);
    if (localPath !== null) {
      return (
        <LocalFileLink href={trimmedHref} localPath={localPath}>
          {children}
        </LocalFileLink>
      );
    }

    const isInPageHash = trimmedHref.startsWith('#') && trimmedHref.length > 1;
    return (
      <a
        href={href}
        onClick={(e) => {
          if (isInPageHash) {
            return;
          }
          e.preventDefault();
          if (isSafeExternalHttpUrl(trimmedHref)) {
            try {
              const parsed = new URL(trimmedHref);
              void getDesktopBridge()
                .openExternal(parsed.toString())
                .catch(() => {});
            } catch {
              // ignore invalid URL
            }
          }
        }}
        style={{ color: 'var(--accent)' }}
      >
        {children}
      </a>
    );
  },
};

interface MarkdownRendererProps {
  markdown: string;
}

const MarkdownRendererImpl: React.FC<MarkdownRendererProps> = ({ markdown }) => {
  const formattedMarkdown = useMemo(
    () => formatMessageMarkdown(markdown),
    [markdown],
  );

  return (
    <div className="md-body">
      <ReactMarkdown
        remarkPlugins={REMARK_PLUGINS}
        urlTransform={transformMarkdownUrl}
        components={MARKDOWN_COMPONENTS}
      >
        {formattedMarkdown}
      </ReactMarkdown>
    </div>
  );
};

export const MarkdownRenderer = React.memo(MarkdownRendererImpl);
MarkdownRenderer.displayName = 'MarkdownRenderer';
