import { getDesktopBridge } from '../api/bridge';
import { copyViaLegacyExecCommand } from './clipboardLegacy';

export { copyViaLegacyExecCommand };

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
