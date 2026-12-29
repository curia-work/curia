import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createBrowserBridge, resetBrowserBridgeCache } from '../src/api/bridge';
import { createTauriBridge, type TauriInvokeFn } from '../src/api/tauriBridge';
import { MarkdownRenderer } from '../src/components/MarkdownRenderer';
import { useI18nStore } from '../src/i18n';
import { useWorkbenchStore } from '../src/store/workbenchStore';
import type { DesktopBridge, OpenLocalPathResult } from '../src/types/protocol';
import {
  isSafeExternalHttpUrl,
  normalizeLocalPathInput,
  parseLocalFileUrl,
  validateLocalFilePath,
} from '../src/utils/url';

function makeBridgeStub(overrides: Partial<DesktopBridge> = {}): DesktopBridge {
  return {
    isElectron: true,
    isTauri: true,
    getAppInfo: vi.fn(),
    listServers: vi.fn(),
    saveServer: vi.fn(),
    removeServer: vi.fn(),
    detectLocalDaemon: vi.fn(),
    importSshConfig: vi.fn(),
    connectServer: vi.fn(),
    disconnectServer: vi.fn(),
    readClipboardImage: vi.fn(),
    writeClipboardText: vi.fn().mockResolvedValue({ ok: true }),
    pickFiles: vi.fn(),
    showNotification: vi.fn(),
    openExternal: vi.fn().mockResolvedValue({ ok: true }),
    openLocalPath: vi.fn().mockResolvedValue({ ok: true, revealed: false }),
    onNavigate: vi.fn(() => () => {}),
    minimizeWindow: vi.fn().mockResolvedValue({ ok: true }),
    toggleMaximizeWindow: vi.fn().mockResolvedValue({ maximized: false }),
    closeWindow: vi.fn().mockResolvedValue({ ok: true }),
    isWindowMaximized: vi.fn().mockResolvedValue(false),
    onWindowMaximizedChange: vi.fn(() => () => {}),
    ...overrides,
  };
}

describe('local file:// URL parsing & validation', () => {
  it('parses Unix, Windows, UTF-8/CJK, space-encoded, query, and #L10-L20 file:// URLs', () => {
    expect(
      parseLocalFileUrl('file:///home/mr/.curia/reports/claude-opus56-refusal-9x16.mp4'),
    ).toBe('/home/mr/.curia/reports/claude-opus56-refusal-9x16.mp4');

    expect(
      parseLocalFileUrl('file:///home/mr/my%20video%20%E6%B5%8B%E8%AF%95.mp4#L10-L20'),
    ).toBe('/home/mr/my video 测试.mp4');

    expect(
      parseLocalFileUrl('file:///home/mr/报告/notes.md?raw=1#L10-L20'),
    ).toBe('/home/mr/报告/notes.md');

    expect(parseLocalFileUrl('FILE://localhost/tmp/file%231.txt#L5')).toBe('/tmp/file#1.txt');

    expect(
      parseLocalFileUrl('file:///C:/Users/mr/My%20Docs/report.pdf#L10-L20'),
    ).toBe('C:/Users/mr/My Docs/report.pdf');

    expect(parseLocalFileUrl('file:///c%3A/Users/mr/notes.md')).toBe('c:/Users/mr/notes.md');

    expect(normalizeLocalPathInput('/home/mr/plain.md')).toBe('/home/mr/plain.md');
    expect(normalizeLocalPathInput('file:///home/mr/plain.md#L3')).toBe('/home/mr/plain.md');
    expect(validateLocalFilePath('/tmp/foo..bar/..hidden')).toBe('/tmp/foo..bar/..hidden');
  });

  it('rejects malformed, relative, traversal, NUL/control, UNC, remote-host, and non-file URLs', () => {
    const badInputs = [
      '',
      '   ',
      'https://example.com/a.mp4',
      'javascript:alert(1)',
      './relative.md',
      '../etc/passwd',
      'file://evil.example.com/share/a.exe',
      'file:////server/share/a.exe',
      'file://localhost',
      'file:///tmp/../etc/passwd',
      'file:///tmp/%2e%2e/etc/passwd',
      'file:///tmp/%2E./etc/passwd',
      'file:///tmp/a%00b.txt',
      'file:///tmp/a\nb.txt',
      'file:///C:',
      'file:///tmp/%ZZ',
    ];
    for (const bad of badInputs) {
      expect(parseLocalFileUrl(bad), `expected null for ${JSON.stringify(bad)}`).toBeNull();
    }
    expect(validateLocalFilePath('//server/share/a.txt')).toBeNull();
    expect(validateLocalFilePath('/tmp/a\0b')).toBeNull();
    expect(validateLocalFilePath('C:relative.txt')).toBeNull();
    expect(isSafeExternalHttpUrl('file:///etc/passwd')).toBe(false);
  });
});

describe('bridge.openLocalPath (TauriBridge & BrowserBridge)', () => {
  it('TauriBridge validates and forwards openLocalPath to Rust open_local_path IPC', async () => {
    const invokeFn: TauriInvokeFn = vi.fn(async (cmd, args) => {
      if (cmd === 'open_local_path') {
        if (args?.path === '/tmp/deploy.sh') {
          return { ok: true, revealed: true, downgraded: true } satisfies OpenLocalPathResult;
        }
        if (args?.path === '/tmp/missing.mp4') {
          throw 'Local path does not exist: /tmp/missing.mp4';
        }
        return { ok: true, revealed: Boolean(args?.reveal) } satisfies OpenLocalPathResult;
      }
      return undefined;
    }) as TauriInvokeFn;

    const bridge = createTauriBridge({ invokeFn, platform: 'linux' });

    const okOpen = await bridge.openLocalPath!(
      'file:///home/mr/my%20video.mp4#L10-L20',
      { reveal: false },
    );
    expect(okOpen).toEqual({ ok: true, revealed: false });
    expect(invokeFn).toHaveBeenCalledWith('open_local_path', {
      path: '/home/mr/my video.mp4',
      reveal: false,
    });

    const downgraded = await bridge.openLocalPath!('/tmp/deploy.sh', { reveal: false });
    expect(downgraded).toEqual({ ok: true, revealed: true, downgraded: true });

    const missing = await bridge.openLocalPath!('/tmp/missing.mp4');
    expect(missing).toEqual({
      ok: false,
      error: 'Local path does not exist: /tmp/missing.mp4',
    });

    const invalid = await bridge.openLocalPath!('file:///tmp/../etc/passwd');
    expect(invalid.ok).toBe(false);
    expect(invokeFn).not.toHaveBeenCalledWith(
      'open_local_path',
      expect.objectContaining({ path: expect.stringContaining('passwd') }),
    );
  });

  it('BrowserBridge reports unsupported for valid local paths and rejects invalid paths', async () => {
    const bridge = createBrowserBridge();
    const res = await bridge.openLocalPath!('/home/mr/video.mp4');
    expect(res.ok).toBe(false);
    expect(res.unsupported).toBe(true);

    const invalid = await bridge.openLocalPath!('../etc/passwd');
    expect(invalid.ok).toBe(false);
    expect(invalid.unsupported).toBeUndefined();
  });
});

describe('MarkdownRenderer file:// link interactions', () => {
  const originalDesktopBridge = window.desktopBridge;
  const originalCuriaDesktop = window.curiaDesktop;

  beforeEach(() => {
    localStorage.clear();
    useI18nStore.getState().resetI18nState();
    useWorkbenchStore.setState({ toast: null });
    delete window.desktopBridge;
    delete window.curiaDesktop;
    resetBrowserBridgeCache();
  });

  afterEach(() => {
    cleanup();
    window.desktopBridge = originalDesktopBridge;
    window.curiaDesktop = originalCuriaDesktop;
    useWorkbenchStore.setState({ toast: null });
    resetBrowserBridgeCache();
    vi.restoreAllMocks();
  });

  it('left-click opens decoded file path, Alt/Shift-click and reveal icon open containing folder', async () => {
    const openLocalPath = vi.fn().mockResolvedValue({ ok: true, revealed: false });
    const openExternal = vi.fn().mockResolvedValue({ ok: true });
    window.desktopBridge = makeBridgeStub({ openLocalPath, openExternal });

    const md =
      '[Demo Video](file:///home/mr/my%20reports/%E6%BC%94%E7%A4%BA%20clip.mp4#L10-L20)';
    render(<MarkdownRenderer markdown={md} />);

    const link = screen.getByRole('link', { name: 'Demo Video' });
    const notPrevented = fireEvent.click(link);
    expect(notPrevented).toBe(false);

    await waitFor(() => {
      expect(openLocalPath).toHaveBeenCalledWith(
        '/home/mr/my reports/演示 clip.mp4',
        { reveal: false },
      );
    });
    expect(openExternal).not.toHaveBeenCalled();

    // Alt-click reveals containing folder
    openLocalPath.mockClear();
    fireEvent.click(link, { altKey: true });
    await waitFor(() => {
      expect(openLocalPath).toHaveBeenCalledWith(
        '/home/mr/my reports/演示 clip.mp4',
        { reveal: true },
      );
    });

    // Shift-click reveals containing folder
    openLocalPath.mockClear();
    fireEvent.click(link, { shiftKey: true });
    await waitFor(() => {
      expect(openLocalPath).toHaveBeenCalledWith(
        '/home/mr/my reports/演示 clip.mp4',
        { reveal: true },
      );
    });

    // Dedicated reveal-in-folder icon button next to the link
    openLocalPath.mockClear();
    const revealBtn = screen.getByRole('button', { name: '打开所在目录' });
    fireEvent.click(revealBtn);
    await waitFor(() => {
      expect(openLocalPath).toHaveBeenCalledWith(
        '/home/mr/my reports/演示 clip.mp4',
        { reveal: true },
      );
    });
  });

  it('autolinks bare file:/// URLs in prose while leaving inline code untouched', async () => {
    const openLocalPath = vi.fn().mockResolvedValue({ ok: true, revealed: false });
    window.desktopBridge = makeBridgeStub({ openLocalPath });

    const md = [
      '结果视频：file:///home/mr/.curia/reports/claude-opus56-refusal-9x16.mp4。',
      '',
      '代码片段：`file:///home/mr/not-a-link.mp4`',
    ].join('\n');

    render(<MarkdownRenderer markdown={md} />);

    const bareLink = screen.getByRole('link', {
      name: 'file:///home/mr/.curia/reports/claude-opus56-refusal-9x16.mp4',
    });
    fireEvent.click(bareLink);
    await waitFor(() => {
      expect(openLocalPath).toHaveBeenCalledWith(
        '/home/mr/.curia/reports/claude-opus56-refusal-9x16.mp4',
        { reveal: false },
      );
    });

    // Only one reveal button (the inline-code file:// must not become a link)
    expect(screen.getAllByRole('button', { name: '打开所在目录' })).toHaveLength(1);
  });

  it('trims trailing Chinese full-width closing paren while preserving balanced inner parens', async () => {
    const openLocalPath = vi.fn().mockResolvedValue({ ok: true, revealed: false });
    window.desktopBridge = makeBridgeStub({ openLocalPath });

    const md = [
      '报告已生成（见 file:///tmp/report.pdf）。',
      '',
      '带括号文件名（见 file:///tmp/报告（终版）.pdf）',
    ].join('\n');

    render(<MarkdownRenderer markdown={md} />);

    const plainLink = screen.getByRole('link', { name: 'file:///tmp/report.pdf' });
    fireEvent.click(plainLink);
    await waitFor(() => {
      expect(openLocalPath).toHaveBeenCalledWith('/tmp/report.pdf', { reveal: false });
    });

    openLocalPath.mockClear();
    const balancedLink = screen.getByRole('link', {
      name: 'file:///tmp/报告（终版）.pdf',
    });
    fireEvent.click(balancedLink);
    await waitFor(() => {
      expect(openLocalPath).toHaveBeenCalledWith('/tmp/报告（终版）.pdf', { reveal: false });
    });
  });

  it('shows clear feedback on safety downgrade, open failure, and copies path in pure browser mode', async () => {
    // 1. Executable safety downgrade -> toast informs user folder was opened instead
    const openLocalPath = vi
      .fn()
      .mockResolvedValueOnce({ ok: true, revealed: true, downgraded: true })
      .mockResolvedValueOnce({ ok: false, error: 'Local path does not exist: /tmp/gone.mp4' });
    window.desktopBridge = makeBridgeStub({ openLocalPath });

    const { rerender } = render(
      <MarkdownRenderer markdown="[Script](file:///tmp/deploy.sh)" />,
    );
    fireEvent.click(screen.getByRole('link', { name: 'Script' }));

    await waitFor(() => {
      expect(useWorkbenchStore.getState().toast?.message).toContain('可执行文件');
      expect(useWorkbenchStore.getState().toast?.kind).toBe('info');
    });

    // 2. Missing file / desktop open error -> error toast with detail
    useWorkbenchStore.setState({ toast: null });
    rerender(<MarkdownRenderer markdown="[Gone](file:///tmp/gone.mp4)" />);
    fireEvent.click(screen.getByRole('link', { name: 'Gone' }));

    await waitFor(() => {
      expect(useWorkbenchStore.getState().toast?.message).toContain(
        'Local path does not exist: /tmp/gone.mp4',
      );
      expect(useWorkbenchStore.getState().toast?.kind).toBe('error');
    });

    // 3. Pure browser mode -> auto-copies decoded path & shows copied toast
    useWorkbenchStore.setState({ toast: null });
    delete window.desktopBridge;
    resetBrowserBridgeCache();
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText },
    });

    rerender(<MarkdownRenderer markdown="[Report](file:///home/mr/my%20report.pdf#L4)" />);
    fireEvent.click(screen.getByRole('link', { name: 'Report' }));

    await waitFor(() => {
      expect(writeText).toHaveBeenCalledWith('/home/mr/my report.pdf');
      expect(useWorkbenchStore.getState().toast?.message).toContain('/home/mr/my report.pdf');
      expect(useWorkbenchStore.getState().toast?.kind).toBe('info');
    });
  });

  it('blocks malicious traversal/remote file:// links and never allows file:// in img src', () => {
    const openLocalPath = vi.fn();
    const openExternal = vi.fn();
    window.desktopBridge = makeBridgeStub({ openLocalPath, openExternal });

    const md = [
      '[Traversal](file:///home/mr/../etc/passwd)',
      '[Remote](file://evil.example.com/share/a.exe)',
      '![Img](file:///home/mr/photo.png)',
    ].join('\n\n');

    const { container } = render(<MarkdownRenderer markdown={md} />);

    expect(screen.queryByRole('button', { name: '打开所在目录' })).toBeNull();

    const traversalLink = screen.getByText('Traversal').closest('a')!;
    expect(fireEvent.click(traversalLink)).toBe(false);
    const remoteLink = screen.getByText('Remote').closest('a')!;
    expect(fireEvent.click(remoteLink)).toBe(false);

    expect(openLocalPath).not.toHaveBeenCalled();
    expect(openExternal).not.toHaveBeenCalled();

    const img = container.querySelector('img');
    expect(img?.getAttribute('src') ?? '').toBe('');
  });
});
