import type { TuiDialogOption, TuiPromptDialog, TuiState } from '../types/protocol';

export type TuiKeyInput = string | readonly string[] | null | undefined;

/**
 * Normalize interactive TUI key sequences from either:
 * - Go daemon wire format: space-separated string (e.g. `"Enter"`, `"Escape"`, `"Down Enter"`)
 * - Frontend / mock array format: `string[]` (e.g. `["Enter"]`, `["Down", "Enter"]`)
 *
 * Always returns a clean `string[]` of non-empty key tokens so callers can safely
 * send them to `/api/sessions/:name/tui-action` and format them with `.join(...)`.
 */
export function normalizeTuiKeys(raw: TuiKeyInput): string[] {
  if (Array.isArray(raw)) {
    const out: string[] = [];
    for (const item of raw) {
      if (typeof item !== 'string') continue;
      const trimmed = item.trim();
      if (!trimmed) continue;
      for (const tok of trimmed.split(/\s+/)) {
        if (tok) out.push(tok);
      }
    }
    return out;
  }
  if (typeof raw === 'string') {
    const trimmed = raw.trim();
    if (!trimmed) return [];
    return trimmed.split(/\s+/).filter(Boolean);
  }
  return [];
}

function normalizeDialogOption(opt: TuiDialogOption): TuiDialogOption {
  const normalized = normalizeTuiKeys(opt.keys);
  if (
    Array.isArray(opt.keys) &&
    opt.keys.length === normalized.length &&
    opt.keys.every((k, i) => k === normalized[i])
  ) {
    return opt;
  }
  return {
    ...opt,
    keys: normalized,
  };
}

export function normalizePromptDialog(
  dialog: TuiPromptDialog | null | undefined,
): TuiPromptDialog | null {
  if (!dialog) return null;
  const rawOptions = Array.isArray(dialog.options) ? dialog.options : [];
  let changed = !Array.isArray(dialog.options);
  const nextOptions = rawOptions.map((opt) => {
    const norm = normalizeDialogOption(opt);
    if (norm !== opt) changed = true;
    return norm;
  });
  if (!changed) return dialog;
  return {
    ...dialog,
    options: nextOptions,
  };
}

export function normalizeTuiState(
  tui: TuiState | null | undefined,
): TuiState | undefined {
  if (!tui) return undefined;
  if (!tui.prompt_dialog) return tui;
  const nextDialog = normalizePromptDialog(tui.prompt_dialog);
  if (nextDialog === tui.prompt_dialog) return tui;
  return {
    ...tui,
    prompt_dialog: nextDialog,
  };
}
