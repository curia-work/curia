import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createBrowserBridge, resetBrowserBridgeCache } from '../src/api/bridge';
import { MarkdownRenderer } from '../src/components/MarkdownRenderer';
import {
  SelectionAnnotationOverlay,
  type PendingSelection,
} from '../src/components/SelectionAnnotationOverlay';
import { SessionMoreMenu } from '../src/components/SessionMoreMenu';
import { useI18nStore } from '../src/i18n';
import { useWorkbenchStore } from '../src/store/workbenchStore';
import type { DesktopBridge } from '../src/types/protocol';
import { copyTextToClipboard } from '../src/utils/clipboard';

function createPendingSelection(quote = 'Wayland 剪贴板测试原文'): PendingSelection {
  return {
    anchor: {
      source_type: 'turn',
      turn_id: 'turn-clip-1',
      block_index: 0,
      quote: { exact: quote, prefix: '前缀 ', suffix: ' 后缀' },
    },
    rect: { top: 200, left: 260, bottom: 222 },
  };
}

describe('Unified clipboard copy utility & honest UI feedback across all copy entry points', () => {
  const originalDesktopBridge = window.desktopBridge;
  const originalClipboard = navigator.clipboard;
  const originalExecCommand = document.execCommand;

  beforeEach(async () => {
    localStorage.clear();
    useI18nStore.getState().resetI18nState();
    delete window.desktopBridge;
    resetBrowserBridgeCache();
    await useWorkbenchStore.getState().enterDemoMode();
  });

  afterEach(() => {
    vi.restoreAllMocks();
    window.desktopBridge = originalDesktopBridge;
    resetBrowserBridgeCache();
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      writable: true,
      value: originalClipboard,
    });
    Object.defineProperty(document, 'execCommand', {
      configurable: true,
      writable: true,
      value: originalExecCommand,
    });
  });

  it('prefers Tauri/desktop native bridge, falls through on failure, and never fakes success', async () => {
    const nativeWrite = vi.fn().mockResolvedValue({ ok: true });
    const browserWrite = vi.fn().mockResolvedValue(undefined);
    const execCommand = vi.fn().mockReturnValue(true);

    window.desktopBridge = {
      isTauri: true,
      isElectron: true,
      writeClipboardText: nativeWrite,
    } as unknown as DesktopBridge;
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      writable: true,
      value: { writeText: browserWrite },
    });
    Object.defineProperty(document, 'execCommand', {
      configurable: true,
      writable: true,
      value: execCommand,
    });

    // Empty text returns false without calling any channel
    expect(await copyTextToClipboard('')).toBe(false);
    expect(nativeWrite).not.toHaveBeenCalled();

    // 1. Native bridge succeeds -> short-circuits browser clipboard API
    expect(await copyTextToClipboard('native-wayland-quote')).toBe(true);
    expect(nativeWrite).toHaveBeenCalledWith('native-wayland-quote');
    expect(browserWrite).not.toHaveBeenCalled();

    // 2. Native bridge returns { ok: false } -> falls back to navigator.clipboard.writeText
    nativeWrite.mockResolvedValueOnce({ ok: false });
    expect(await copyTextToClipboard('fallback-browser')).toBe(true);
    expect(browserWrite).toHaveBeenCalledWith('fallback-browser');

    // 3. Native bridge returns undefined (malformed) + browser rejects -> falls back to execCommand
    nativeWrite.mockResolvedValueOnce(undefined);
    browserWrite.mockRejectedValueOnce(new Error('NotAllowedError'));
    expect(await copyTextToClipboard('fallback-exec')).toBe(true);
    expect(execCommand).toHaveBeenCalledWith('copy');

    // 4. All channels fail -> returns false honestly
    nativeWrite.mockResolvedValueOnce({ ok: false });
    browserWrite.mockRejectedValueOnce(new Error('NotAllowedError'));
    execCommand.mockReturnValueOnce(false);
    expect(await copyTextToClipboard('all-fail')).toBe(false);
  });

  it('BrowserBridge.writeClipboardText falls back to execCommand and returns ok:false when unavailable', async () => {
    const execCommand = vi.fn().mockReturnValue(false);
    Object.defineProperty(document, 'execCommand', {
      configurable: true,
      writable: true,
      value: execCommand,
    });
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      writable: true,
      value: undefined,
    });

    const bridge = createBrowserBridge({
      fetchImpl: vi.fn().mockRejectedValue(new Error('offline')) as unknown as typeof fetch,
    });

    // When both navigator.clipboard and execCommand fail, MUST return { ok: false }
    expect(await bridge.writeClipboardText('test')).toEqual({ ok: false });
    expect(execCommand).toHaveBeenCalledWith('copy');

    // When execCommand succeeds, returns { ok: true }
    execCommand.mockReturnValueOnce(true);
    expect(await bridge.writeClipboardText('test')).toEqual({ ok: true });
  });

  it('SelectionAnnotationOverlay shows green copied state on Tauri native success and clear failure hint when all channels fail', async () => {
    const nativeWrite = vi.fn().mockResolvedValue({ ok: true });
    window.desktopBridge = {
      isTauri: true,
      isElectron: true,
      writeClipboardText: nativeWrite,
    } as unknown as DesktopBridge;
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      writable: true,
      value: undefined,
    });
    Object.defineProperty(document, 'execCommand', {
      configurable: true,
      writable: true,
      value: vi.fn().mockReturnValue(false),
    });

    const quote = 'const clipboardOk = true;';
    const { rerender } = render(
      <SelectionAnnotationOverlay
        pending={createPendingSelection(quote)}
        onDismiss={vi.fn()}
        onAddAnnotation={vi.fn()}
        onUploadAttachment={vi.fn()}
      />,
    );

    const copyBtn = screen.getByRole('button', { name: '复制选中原文 (Ctrl/Cmd+C)' });
    fireEvent.click(copyBtn);

    await waitFor(() => {
      expect(nativeWrite).toHaveBeenCalledWith(quote);
    });
    expect(screen.getByText('已复制原文')).toBeInTheDocument();

    // Now simulate native failure + no browser fallback -> MUST show failure hint and NOT "已复制原文"
    nativeWrite.mockResolvedValueOnce({ ok: false });
    rerender(
      <SelectionAnnotationOverlay
        pending={createPendingSelection('failing-quote')}
        onDismiss={vi.fn()}
        onAddAnnotation={vi.fn()}
        onUploadAttachment={vi.fn()}
      />,
    );

    const copyBtn2 = screen.getByRole('button', { name: '复制选中原文 (Ctrl/Cmd+C)' });
    fireEvent.click(copyBtn2);

    await waitFor(() => {
      expect(
        screen.getByText('复制失败，请检查系统剪贴板权限或手动复制'),
      ).toBeInTheDocument();
    });
    expect(screen.queryByText('已复制原文')).not.toBeInTheDocument();
  });

  it('MarkdownRenderer code block copy reflects real clipboard success and failure honestly', async () => {
    const nativeWrite = vi.fn().mockResolvedValue({ ok: true });
    window.desktopBridge = {
      isTauri: true,
      isElectron: true,
      writeClipboardText: nativeWrite,
    } as unknown as DesktopBridge;
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      writable: true,
      value: undefined,
    });
    Object.defineProperty(document, 'execCommand', {
      configurable: true,
      writable: true,
      value: vi.fn().mockReturnValue(false),
    });

    render(<MarkdownRenderer markdown={'```ts\nconst answer = 42;\n```'} />);

    const copyBtn = screen.getByRole('button', { name: '复制代码' });
    fireEvent.click(copyBtn);

    await waitFor(() => {
      expect(nativeWrite).toHaveBeenCalledWith('const answer = 42;');
    });
    expect(screen.getByText('已复制')).toBeInTheDocument();

    // When copy fails, button must display "复制失败", not "已复制"
    nativeWrite.mockResolvedValueOnce({ ok: false });
    fireEvent.click(copyBtn);
    await waitFor(() => {
      expect(screen.getByText('复制失败')).toBeInTheDocument();
    });
    expect(screen.queryByText('已复制')).not.toBeInTheDocument();
  });

  it('SessionMoreMenu copy attach command shows success or error toast based on real clipboard result', async () => {
    const nativeWrite = vi.fn().mockResolvedValue({ ok: false });
    window.desktopBridge = {
      isTauri: true,
      isElectron: true,
      writeClipboardText: nativeWrite,
    } as unknown as DesktopBridge;
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      writable: true,
      value: undefined,
    });
    Object.defineProperty(document, 'execCommand', {
      configurable: true,
      writable: true,
      value: vi.fn().mockReturnValue(false),
    });

    render(<SessionMoreMenu />);

    // Open more menu and click "复制 ssh + tmux 命令" while clipboard fails
    fireEvent.click(screen.getByRole('button', { name: '更多与设置' }));
    fireEvent.click(screen.getByText('复制 ssh + tmux 命令'));

    await waitFor(() => {
      expect(nativeWrite).toHaveBeenCalledTimes(1);
    });
    expect(useWorkbenchStore.getState().toast).toEqual(
      expect.objectContaining({
        kind: 'error',
        message: '复制到剪贴板失败',
      }),
    );

    // Now succeed -> shows success toast
    nativeWrite.mockResolvedValueOnce({ ok: true });
    fireEvent.click(screen.getByRole('button', { name: '更多与设置' }));
    fireEvent.click(screen.getByText('复制 ssh + tmux 命令'));

    await waitFor(() => {
      expect(useWorkbenchStore.getState().toast?.kind).toBe('success');
    });
  });
});
