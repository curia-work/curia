import { fireEvent, render, screen } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { MarkdownRenderer, parseFencedCodeBlock } from '../src/components/MarkdownRenderer';
import { StreamView } from '../src/components/StreamView';
import { useReviewStore } from '../src/review/reviewStore';
import type { Turn } from '../src/types/protocol';

describe('MarkdownRenderer link interception & fenced code block parsing', () => {
  beforeEach(() => {
    localStorage.clear();
    useReviewStore.getState().resetAll();
    delete window.desktopBridge;
  });

  it('prevents default navigation on relative/empty/file links while allowing #hash and opening https externally', () => {
    const openExternal = vi.fn().mockResolvedValue({ ok: true });
    window.desktopBridge = {
      isElectron: true,
      getAppInfo: vi.fn(),
      listServers: vi.fn(),
      saveServer: vi.fn(),
      removeServer: vi.fn(),
      detectLocalDaemon: vi.fn(),
      importSshConfig: vi.fn(),
      connectServer: vi.fn(),
      disconnectServer: vi.fn(),
      readClipboardImage: vi.fn(),
      writeClipboardText: vi.fn(),
      pickFiles: vi.fn(),
      showNotification: vi.fn(),
      openExternal,
      onNavigate: vi.fn(() => () => {}),
      minimizeWindow: vi.fn().mockResolvedValue({ ok: true }),
      toggleMaximizeWindow: vi.fn().mockResolvedValue({ maximized: false }),
      closeWindow: vi.fn().mockResolvedValue({ ok: true }),
      isWindowMaximized: vi.fn().mockResolvedValue(false),
      onWindowMaximizedChange: vi.fn(() => () => {}),
    };

    const md = [
      '[External](https://example.com/docs)',
      '[Relative](./evil.html)',
      '[Empty]()',
      '[LocalFile](file:///etc/passwd)',
      '[InPage](#section-2)',
    ].join('\n\n');

    render(<MarkdownRenderer markdown={md} />);

    // External https -> prevented + openExternal called
    const extLink = screen.getByRole('link', { name: 'External' });
    const extNotPrevented = fireEvent.click(extLink);
    expect(extNotPrevented).toBe(false);
    expect(openExternal).toHaveBeenCalledWith('https://example.com/docs');

    openExternal.mockClear();

    // Relative link -> prevented + openExternal NOT called
    const relLink = screen.getByRole('link', { name: 'Relative' });
    expect(fireEvent.click(relLink)).toBe(false);
    expect(openExternal).not.toHaveBeenCalled();

    // Empty href="" -> prevented + openExternal NOT called
    const emptyLink = screen.getByText('Empty').closest('a')!;
    expect(fireEvent.click(emptyLink)).toBe(false);
    expect(openExternal).not.toHaveBeenCalled();

    // file:// link -> prevented + openExternal NOT called
    const fileLink = screen.getByText('LocalFile').closest('a')!;
    expect(fireEvent.click(fileLink)).toBe(false);
    expect(openExternal).not.toHaveBeenCalled();

    // In-page #hash -> NOT prevented + openExternal NOT called
    const hashLink = screen.getByRole('link', { name: 'InPage' });
    expect(fireEvent.click(hashLink)).toBe(true);
    expect(openExternal).not.toHaveBeenCalled();
  });

  it('strips markdown fences and extracts language from backend split_markdown_blocks code blocks', () => {
    expect(parseFencedCodeBlock('```python\ndef hi():\n    return 42\n```')).toEqual({
      language: 'python',
      code: 'def hi():\n    return 42',
    });

    expect(parseFencedCodeBlock('~~~bash\necho hello\n~~~')).toEqual({
      language: 'bash',
      code: 'echo hello',
    });

    // Unclosed streaming fence
    expect(parseFencedCodeBlock('```rust\nfn main() {')).toEqual({
      language: 'rust',
      code: 'fn main() {',
    });

    // Plain unfenced code keeps fallback language
    expect(parseFencedCodeBlock('const a = 1;', 'typescript')).toEqual({
      language: 'typescript',
      code: 'const a = 1;',
    });
  });

  it('renders fenced code blocks in StreamView without leaking backticks and with extracted language', () => {
    const turns: Turn[] = [
      {
        turn_id: 'turn-code-1',
        role: 'assistant',
        timestamp: '14:20:00',
        blocks: [
          {
            block_index: 0,
            type: 'code',
            raw_markdown: '```python\nprint("curia-ok")\n```',
          },
        ],
      },
    ];

    const { container } = render(
      <StreamView serverId="demo-syd" sessionName="secretary" turns={turns} />,
    );

    expect(screen.getByText('python')).toBeInTheDocument();
    const codeEl = container.querySelector('pre code');
    expect(codeEl?.textContent).toBe('print("curia-ok")');
    expect(codeEl?.textContent).not.toContain('```');
  });
});
