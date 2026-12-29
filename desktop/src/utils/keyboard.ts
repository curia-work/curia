import type React from 'react';

export const TERMINAL_SURFACE_SELECTOR =
  '[data-terminal-surface="true"], .xterm, .xterm-helper-textarea, .terminal-mount, .shell-mount, .terminal-drawer, .shell-drawer';

function elementFromTarget(target: EventTarget | null): Element | null {
  if (!target || typeof target !== 'object') return null;
  if (typeof Element !== 'undefined' && target instanceof Element) {
    return target;
  }
  if (typeof Node !== 'undefined' && target instanceof Node) {
    return target.parentElement;
  }
  return null;
}

/**
 * Returns true when a keyboard event originates from inside any terminal
 * surface (xterm canvas/screen, helper textarea, mount container, or terminal
 * drawer), including fallback to `document.activeElement` when the event is
 * dispatched on `window` / `document` / `document.body`.
 */
export function isTerminalTarget(
  target: EventTarget | null,
  activeElement?: Element | null,
): boolean {
  const el = elementFromTarget(target);
  if (el && typeof el.closest === 'function' && el.closest(TERMINAL_SURFACE_SELECTOR)) {
    return true;
  }

  // If the event target is a non-specific container (window/document/body/html),
  // fall back to the currently focused DOM element so terminal focus is never bypassed.
  const isGenericTarget =
    !el ||
    (typeof document !== 'undefined' &&
      (el === document.body || el === document.documentElement));
  if (isGenericTarget) {
    const active =
      activeElement !== undefined
        ? activeElement
        : typeof document !== 'undefined'
          ? document.activeElement
          : null;
    if (
      active &&
      typeof active.closest === 'function' &&
      active.closest(TERMINAL_SURFACE_SELECTOR)
    ) {
      return true;
    }
  }
  return false;
}

/**
 * Returns true when the event target is a standard editable form control
 * (`INPUT`, `TEXTAREA`, `SELECT`, or `contentEditable`).
 */
export function isEditableTarget(target: EventTarget | null): boolean {
  const el = elementFromTarget(target) as HTMLElement | null;
  if (!el) return false;
  const tag = el.tagName;
  if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') {
    return true;
  }
  if (el.isContentEditable) return true;
  return Boolean(
    typeof el.closest === 'function' && el.closest('[contenteditable="true"]'),
  );
}

/**
 * Unified IME composition guard supporting both DOM KeyboardEvent and React SyntheticEvent.
 */
export function isImeComposingEvent(
  e: KeyboardEvent | React.KeyboardEvent,
  composingRefCurrent = false,
): boolean {
  const nativeEv = ('nativeEvent' in e ? e.nativeEvent : e) as KeyboardEvent & {
    keyCode?: number;
  };
  return (
    composingRefCurrent ||
    Boolean(nativeEv?.isComposing) ||
    ('isComposing' in e && Boolean((e as KeyboardEvent).isComposing)) ||
    e.keyCode === 229 ||
    nativeEv?.keyCode === 229 ||
    e.key === 'Process'
  );
}

/**
 * True when there is no active text selection and the caret sits on the first line.
 */
export function isCaretOnFirstLine(
  value: string,
  selectionStart: number | null,
  selectionEnd: number | null,
): boolean {
  if (
    selectionStart !== null &&
    selectionEnd !== null &&
    selectionStart !== selectionEnd
  ) {
    return false;
  }
  if (selectionStart === null) return true;
  return !value.slice(0, selectionStart).includes('\n');
}

/**
 * True when there is no active text selection and the caret sits on the last line.
 */
export function isCaretOnLastLine(
  value: string,
  selectionStart: number | null,
  selectionEnd: number | null,
): boolean {
  if (
    selectionStart !== null &&
    selectionEnd !== null &&
    selectionStart !== selectionEnd
  ) {
    return false;
  }
  if (selectionStart === null) return true;
  return !value.slice(selectionStart).includes('\n');
}
