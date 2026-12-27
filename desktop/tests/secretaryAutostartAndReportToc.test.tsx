import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { normalizeSessionStatus } from '../src/api/client';
import { MainWorkspace } from '../src/components/MainWorkspace';
import {
  ReportView,
  extractReportOutlineHeadings,
  shouldDisplayReportOutline,
} from '../src/components/ReportView';
import { SessionSidebar } from '../src/components/SessionSidebar';
import { StreamView } from '../src/components/StreamView';
import { BUILTIN_MESSAGES, useI18nStore, type BuiltinLocaleId } from '../src/i18n';
import { useReviewStore } from '../src/review/reviewStore';
import {
  clearAllPendingOutgoingTimers,
  clearAllPendingReplyTimers,
  getDaemonClient,
  sessionCacheKey,
  useWorkbenchStore,
} from '../src/store/workbenchStore';
import type { ReportFileMeta, SessionSummary, Turn } from '../src/types/protocol';

describe('Secretary EXITED / STARTING status & autostart feedback UX', () => {
  beforeEach(async () => {
    localStorage.clear();
    clearAllPendingReplyTimers();
    clearAllPendingOutgoingTimers();
    useReviewStore.getState().resetAll();
    useI18nStore.getState().resetI18nState();
    await useWorkbenchStore.getState().enterDemoMode();
  });

  afterEach(() => {
    clearAllPendingReplyTimers();
    clearAllPendingOutgoingTimers();
    vi.restoreAllMocks();
  });

  it('normalizes uppercase EXITED / STARTING statuses from backend and updates live via sessions_updated WS events', () => {
    const exitedSess = normalizeSessionStatus({
      name: 'secretary',
      role: 'secretary',
      engine: 'agy',
      status: 'EXITED' as SessionSummary['status'],
      dir: '/tmp/home',
    });
    expect(exitedSess.status).toBe('exited');

    const startingSess = normalizeSessionStatus({
      name: 'secretary',
      role: 'secretary',
      engine: 'agy',
      status: 'STARTING' as SessionSummary['status'],
      dir: '/tmp/home',
    });
    expect(startingSess.status).toBe('starting');

    const serverId = useWorkbenchStore.getState().selectedServerId;
    render(
      <>
        <SessionSidebar />
        <MainWorkspace />
      </>,
    );

    // Broadcast sessions_updated with EXITED secretary
    act(() => {
      useWorkbenchStore.getState().handleWsEvent(serverId, {
        type: 'sessions_updated',
        session: 'secretary',
        payload: {
          sessions: [
            {
              name: 'secretary',
              role: 'secretary',
              engine: 'agy',
              status: 'EXITED',
              dir: '/tmp/home',
            },
          ],
        },
      });
    });

    const topbarCapsule = screen.getByTestId('topbar-status-capsule');
    expect(topbarCapsule).toHaveAttribute('data-status', 'exited');
    expect(topbarCapsule).toHaveTextContent('已退出');

    const pinnedSec = screen.getByTestId('pinned-secretary-section');
    expect(within(pinnedSec).getByTestId('session-status-badge')).toHaveTextContent('已退出');
    expect(pinnedSec.querySelector('.status-dot.exited')).not.toBeNull();

    // Transition to STARTING via sessions_updated
    act(() => {
      useWorkbenchStore.getState().handleWsEvent(serverId, {
        type: 'sessions_updated',
        session: 'secretary',
        payload: {
          sessions: [
            {
              name: 'secretary',
              role: 'secretary',
              engine: 'agy',
              status: 'STARTING',
              dir: '/tmp/home',
            },
          ],
        },
      });
    });

    expect(screen.getByTestId('topbar-status-capsule')).toHaveAttribute('data-status', 'starting');
    expect(screen.getByTestId('topbar-status-capsule')).toHaveTextContent('启动中');
    expect(within(pinnedSec).getByTestId('session-status-badge')).toHaveTextContent('启动中');
    expect(pinnedSec.querySelector('.status-dot.starting')).not.toBeNull();

    // Transition to IDLE once secretary comes alive
    act(() => {
      useWorkbenchStore.getState().handleWsEvent(serverId, {
        type: 'sessions_updated',
        session: 'secretary',
        payload: {
          sessions: [
            {
              name: 'secretary',
              role: 'secretary',
              engine: 'agy',
              status: 'IDLE',
              dir: '/tmp/home',
            },
          ],
        },
      });
    });

    expect(screen.getByTestId('topbar-status-capsule')).toHaveAttribute('data-status', 'idle');
    expect(screen.getByTestId('topbar-status-capsule')).toHaveTextContent('待命');
    expect(within(pinnedSec).queryByTestId('session-status-badge')).not.toBeInTheDocument();
  });

  it('shows "排队中，正在拉起秘书…" on pending outgoing bubble when sending to an exited secretary triggers autostart', async () => {
    const serverId = useWorkbenchStore.getState().selectedServerId;
    const sessionName = 'secretary';
    const key = sessionCacheKey(serverId, sessionName);
    const client = getDaemonClient(serverId)!;

    // Put secretary into EXITED state
    act(() => {
      useWorkbenchStore.getState().handleWsEvent(serverId, {
        type: 'sessions_updated',
        session: 'secretary',
        payload: {
          sessions: [
            {
              name: 'secretary',
              role: 'secretary',
              engine: 'agy',
              status: 'EXITED',
              dir: '/tmp/home',
            },
          ],
        },
      });
    });

    vi.spyOn(client, 'sendMessage').mockResolvedValueOnce({
      ok: true,
      via: 'umb',
      secretary_autostart: true,
      secretary_status: 'STARTING',
    });
    vi.spyOn(client, 'getSessionTurns').mockImplementation(async () => ({
      ...(useWorkbenchStore.getState().turnsCache[key] ?? {
        session: sessionName,
        engine: 'agy',
        turns: [],
        tui_state: { status: 'idle' },
      }),
    }));

    const turns = useWorkbenchStore.getState().turnsCache[key]?.turns ?? [];
    render(
      <>
        <MainWorkspace />
        <StreamView serverId={serverId} sessionName={sessionName} turns={turns} />
      </>,
    );

    await act(async () => {
      await useWorkbenchStore.getState().sendMessage('离线唤醒测试消息');
    });

    const bubbles = screen.getAllByTestId('pending-outgoing-bubble');
    expect(bubbles.length).toBeGreaterThan(0);
    expect(bubbles[0]).toHaveAttribute('data-pending-status', 'queued');
    expect(bubbles[0]).toHaveAttribute('data-autostarting', 'true');
    expect(within(bubbles[0]).getByTestId('pending-outgoing-status')).toHaveTextContent(
      '排队中，正在拉起秘书…',
    );
    expect(screen.getByTestId('topbar-status-capsule')).toHaveTextContent('启动中');
  });

  it('keeps required status.starting, stream.outgoingStartingSecretary, and report TOC keys aligned across all 4 locales', () => {
    const locales: BuiltinLocaleId[] = ['zh-CN', 'en', 'fr', 'ru'];
    for (const loc of locales) {
      const cat = BUILTIN_MESSAGES[loc];
      expect(cat['status.starting']?.trim().length, `${loc}:status.starting`).toBeGreaterThan(0);
      expect(cat['status.exited']?.trim().length, `${loc}:status.exited`).toBeGreaterThan(0);
      expect(
        cat['stream.outgoingStartingSecretary']?.trim().length,
        `${loc}:stream.outgoingStartingSecretary`,
      ).toBeGreaterThan(0);
      expect(cat['settings.toggleOutline']?.trim().length, `${loc}:settings.toggleOutline`).toBeGreaterThan(0);
      expect(cat['topbar.menuOutline']?.trim().length, `${loc}:topbar.menuOutline`).toBeGreaterThan(0);
    }
    expect(BUILTIN_MESSAGES['zh-CN']['settings.toggleOutline']).toContain('报告');
    expect(BUILTIN_MESSAGES['zh-CN']['topbar.menuOutline']).toContain('报告');
    expect(BUILTIN_MESSAGES.en['settings.toggleOutline'].toLowerCase()).toContain('report');
    expect(BUILTIN_MESSAGES.en['topbar.menuOutline'].toLowerCase()).toContain('report');
  });
});

describe('ReportView TOC migration & StreamView TOC removal', () => {
  const reportA: ReportFileMeta = {
    path: '/repo/reports/architecture-audit.md',
    title: 'architecture-audit.md',
    mtime: '2026-12-27T08:00:00Z',
  };
  const reportB: ReportFileMeta = {
    path: '/repo/reports/short-note.md',
    title: 'short-note.md',
    mtime: '2026-12-27T08:05:00Z',
  };

  const reportAMarkdown = [
    '# 架构设计总览',
    '',
    '一些引言说明。',
    '',
    '```bash',
    '# 这是代码块里的注释，绝不能进目录',
    '## 同样不能进入目录',
    '```',
    '',
    '~~~python',
    '### tilde fence 注释也不应进入目录',
    '~~~',
    '',
    '## `deliverToSessionPrepared()` 流程',
    '',
    '说明正文。',
    '',
    '### 总结',
    '',
    '第一个总结段落。',
    '',
    '## 验证与回归',
    '',
    '测试说明。',
    '',
    '### 总结',
    '',
    '第二个同名总结段落。',
  ].join('\n');

  const reportBMarkdown = '# 单独标题\n\n正文只有一段。';

  beforeEach(() => {
    localStorage.clear();
    useReviewStore.getState().resetAll();
    useWorkbenchStore.setState({
      outlineOpen: true,
      selectedReportPath: reportA.path,
      fileCache: {
        [`srv-1::${reportA.path}`]: {
          path: reportA.path,
          content: reportAMarkdown,
        },
        [`srv-1::${reportB.path}`]: {
          path: reportB.path,
          content: reportBMarkdown,
        },
      },
    });
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('extracts #/##/### headings while skipping fenced code blocks and handling Chinese, inline code, and duplicate headings', () => {
    const headings = extractReportOutlineHeadings(reportAMarkdown);
    expect(headings.map((h) => ({ level: h.level, label: h.label }))).toEqual([
      { level: 1, label: '架构设计总览' },
      { level: 2, label: 'deliverToSessionPrepared() 流程' },
      { level: 3, label: '总结' },
      { level: 2, label: '验证与回归' },
      { level: 3, label: '总结' },
    ]);
    expect(shouldDisplayReportOutline(headings)).toBe(true);

    const single = extractReportOutlineHeadings(reportBMarkdown);
    expect(single).toHaveLength(1);
    expect(shouldDisplayReportOutline(single)).toBe(false);

    const dupOnly = extractReportOutlineHeadings('## 重复\n\n## 重复');
    expect(shouldDisplayReportOutline(dupOnly)).toBe(false);
  });

  it('never renders TOC in StreamView for multi-heading secretary or worker dialogues', () => {
    const multiHeadingTurns: Turn[] = [
      {
        turn_id: 't-1',
        role: 'assistant',
        timestamp: '10:00:00',
        blocks: [
          { block_index: 0, type: 'markdown', section_heading: '一、背景', raw_markdown: '## 一、背景\n内容' },
          { block_index: 1, type: 'markdown', section_heading: '二、方案', raw_markdown: '## 二、方案\n内容' },
          { block_index: 2, type: 'markdown', section_heading: '三、结论', raw_markdown: '## 三、结论\n内容' },
        ],
      },
    ];

    const { rerender } = render(
      <StreamView serverId="srv-1" sessionName="secretary" turns={multiHeadingTurns} />,
    );
    expect(screen.queryByLabelText('章节大纲')).not.toBeInTheDocument();
    expect(document.querySelector('.toc-sidebar')).toBeNull();
    expect(document.querySelector('.toc-expand-pill')).toBeNull();

    rerender(<StreamView serverId="srv-1" sessionName="worker-1" turns={multiHeadingTurns} />);
    expect(screen.queryByLabelText('章节大纲')).not.toBeInTheDocument();
    expect(document.querySelector('.toc-sidebar')).toBeNull();
    expect(document.querySelector('.toc-expand-pill')).toBeNull();
  });

  it('renders collapsible TOC in ReportView, scrolls accurately to Chinese / inline-code / duplicate headings, and refreshes on report switch', () => {
    const { container } = render(
      <ReportView
        serverId="srv-1"
        sessionName="secretary"
        reports={[reportA, reportB]}
      />,
    );

    const toc = screen.getByLabelText('章节大纲');
    expect(toc).toBeInTheDocument();
    const tocButtons = within(toc).getAllByRole('button').filter((b) => b.classList.contains('toc-link'));
    expect(tocButtons.map((b) => b.textContent)).toEqual([
      '架构设计总览',
      'deliverToSessionPrepared() 流程',
      '总结',
      '验证与回归',
      '总结',
    ]);

    // Verify fenced code block comments did NOT appear in TOC
    expect(toc.textContent).not.toContain('代码块里的注释');
    expect(toc.textContent).not.toContain('tilde fence');

    // Attach spies to rendered DOM headings (including both duplicate "总结" h3 nodes)
    const renderedHeadings = Array.from(container.querySelectorAll('h1, h2, h3')) as HTMLElement[];
    expect(renderedHeadings).toHaveLength(5);
    const spies = renderedHeadings.map((el) => {
      const fn = vi.fn();
      el.scrollIntoView = fn;
      return fn;
    });

    // Click inline-code heading (#1)
    fireEvent.click(tocButtons[1]);
    expect(spies[1]).toHaveBeenCalledTimes(1);

    // Click 1st "总结" (#2) vs 2nd "总结" (#4) -> each targets its own exact DOM heading!
    fireEvent.click(tocButtons[2]);
    expect(spies[2]).toHaveBeenCalledTimes(1);
    expect(spies[4]).toHaveBeenCalledTimes(0);

    fireEvent.click(tocButtons[4]);
    expect(spies[4]).toHaveBeenCalledTimes(1);
    expect(spies[2]).toHaveBeenCalledTimes(1);

    // Verify smooth container scrollTo path when bounding rects have layout geometry
    const scrollPane = screen.getByTestId('report-scroll-pane');
    const scrollToSpy = vi.fn();
    scrollPane.scrollTo = scrollToSpy;
    scrollPane.scrollTop = 100;
    vi.spyOn(scrollPane, 'getBoundingClientRect').mockReturnValue({
      top: 50,
      bottom: 650,
      left: 0,
      right: 800,
      width: 800,
      height: 600,
      x: 0,
      y: 50,
      toJSON: () => ({}),
    });
    vi.spyOn(renderedHeadings[3], 'getBoundingClientRect').mockReturnValue({
      top: 412,
      bottom: 440,
      left: 0,
      right: 500,
      width: 500,
      height: 28,
      x: 0,
      y: 412,
      toJSON: () => ({}),
    });

    fireEvent.click(tocButtons[3]);
    expect(scrollToSpy).toHaveBeenCalledWith({ top: 450, behavior: 'smooth' });

    // Collapse & expand TOC using shared outlineOpen preference
    fireEvent.click(within(toc).getByRole('button', { name: '收起章节目录' }));
    expect(screen.queryByLabelText('章节大纲')).not.toBeInTheDocument();
    expect(useWorkbenchStore.getState().outlineOpen).toBe(false);

    const expandPill = screen.getByRole('button', { name: '展开章节目录' });
    expect(expandPill).toHaveTextContent('目录 (5)');
    fireEvent.click(expandPill);
    expect(screen.getByLabelText('章节大纲')).toBeInTheDocument();
    expect(useWorkbenchStore.getState().outlineOpen).toBe(true);

    // Switching to reportB (only 1 heading) refreshes TOC and hides it cleanly
    act(() => {
      useWorkbenchStore.setState({ selectedReportPath: reportB.path });
    });
    expect(screen.queryByLabelText('章节大纲')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '展开章节目录' })).not.toBeInTheDocument();
  });
});
