import { getDesktopBridge } from '../api/bridge';

/**
 * Legacy DOM copy fallback (`document.execCommand('copy')`) for non-HTTPS
 * browsers or WebViews where `navigator.clipboard.writeText` is unavailable
 * or denied. Preserves active element focus and textarea/input selection.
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

/**
 * Unified text clipboard writer across Tauri desktop (Linux Wayland/X11 GTK,
 * macOS, Windows), Electron, and Web/PWA runtimes.
 *
 * Returns `true` ONLY when an underlying clipboard channel confirms success.
 * Never fakes success when all channels fail.
 */
export async function copyTextToClipboard(text: string): Promise<boolean> {
  if (!text) return false;

  const bridge = getDesktopBridge();
  // TauriBridge sets both isTauri: true and isElectron: true for compatibility.
  if (
    (bridge.isTauri || bridge.isElectron) &&
    typeof bridge.writeClipboardText === 'function'
  ) {
    try {
      const res = await bridge.writeClipboardText(text);
      if (res?.ok === true) {
        return true;
      }
    } catch {
      // Fall through to browser Clipboard API / legacy execCommand
    }
  }

  if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // Fall through to legacy execCommand('copy') fallback
    }
  }

  return copyViaLegacyExecCommand(text);
}
