/**
 * Legacy DOM copy fallback (`document.execCommand('copy')`) for non-HTTPS
 * browsers or WebViews where `navigator.clipboard.writeText` is unavailable
 * or denied. Preserves active element focus and textarea/input selection.
 *
 * Kept in a standalone leaf module so both `api/bridge.ts` and
 * `utils/clipboard.ts` can depend on it without forming a circular import.
 */
export function copyViaLegacyExecCommand(text: string): boolean {
  if (!text) return false;
  if (typeof document === 'undefined' || !document.body) return false;
  if (typeof document.execCommand !== 'function') return false;

  const activeEl = document.activeElement as HTMLElement | null;
  const prevSelectionStart =
    activeEl instanceof HTMLTextAreaElement || activeEl instanceof HTMLInputElement
      ? activeEl.selectionStart
      : null;
  const prevSelectionEnd =
    activeEl instanceof HTMLTextAreaElement || activeEl instanceof HTMLInputElement
      ? activeEl.selectionEnd
      : null;

  const helper = document.createElement('textarea');
  helper.value = text;
  helper.setAttribute('readonly', '');
  helper.style.position = 'fixed';
  helper.style.top = '-9999px';
  helper.style.left = '-9999px';
  helper.style.opacity = '0';
  helper.style.pointerEvents = 'none';
  document.body.appendChild(helper);

  let copied = false;
  try {
    helper.focus({ preventScroll: true });
    helper.select();
    helper.setSelectionRange(0, text.length);
    copied = Boolean(document.execCommand('copy'));
  } catch {
    copied = false;
  } finally {
    if (helper.parentNode) {
      helper.parentNode.removeChild(helper);
    }
    if (activeEl && activeEl.isConnected && typeof activeEl.focus === 'function') {
      activeEl.focus({ preventScroll: true });
      if (
        (activeEl instanceof HTMLTextAreaElement || activeEl instanceof HTMLInputElement) &&
        prevSelectionStart !== null &&
        prevSelectionEnd !== null
      ) {
        try {
          activeEl.setSelectionRange(prevSelectionStart, prevSelectionEnd);
        } catch {
          // Ignore selection restore errors
        }
      }
    }
  }
  return copied;
}
