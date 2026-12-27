import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { normalizeSessionStatus } from '../src/api/client';
import { MainWorkspace } from '../src/components/MainWorkspace';
import {
  ReportView,
  extractReportOutlineHeadings,
  shouldDisplayReportOutline,
} from '../src/components/ReportView';
import { ReviewDraftTray } from '../src/components/ReviewDraftTray';
import { SessionMoreMenu } from '../src/components/SessionMoreMenu';
import { SessionSidebar } from '../src/components/SessionSidebar';
import { SettingsModal } from '../src/components/SettingsModal';
import { StreamView } from '../src/components/StreamView';
import { BUILTIN_MESSAGES, useI18nStore, type BuiltinLocaleId } from '../src/i18n';
import { buildCommentAnchor } from '../src/review/anchoring';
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
    const secKey = sessionCacheKey(serverId, 'secretary');
    // Seed a pendingReply entry so we also verify P2-2 clears it when sessions_updated pushes EXITED
    useWorkbenchStore.setState((s) => ({
      pendingReplyBySession: {
        ...s.pendingReplyBySession,
        [secKey]: {
          sentAt: Date.now(),
          baselineAssistantTurnId: null,
          sawActiveTui: false,
        },
      },
    }));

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

    expect(useWorkbenchStore.getState().pendingReplyBySession[secKey]).toBeUndefined();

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

  it('shows "排队中，正在拉起秘书…" on autostart and immediately stops spinning when autostart fails back to EXITED', async () => {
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

    // Simulate backend autostart failure broadcasting EXITED -> bubble MUST stop spinning immediately!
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

    const afterFailBubbles = screen.getAllByTestId('pending-outgoing-bubble');
    expect(afterFailBubbles[0]).not.toHaveAttribute('data-autostarting');
    expect(within(afterFailBubbles[0]).getByTestId('pending-outgoing-status')).toHaveTextContent(
      '排队中，等待处理…',
    );
    expect(afterFailBubbles[0].querySelector('.is-spinning')).toBeNull();
    expect(screen.getByTestId('topbar-status-capsule')).toHaveTextContent('已退出');
  });

  it('triggers starting status & autostart bubble when submitReview routes a review to an offline secretary', async () => {
    const serverId = useWorkbenchStore.getState().selectedServerId;
    const workerSession = 'worker-review-src';
    const secKey = sessionCacheKey(serverId, 'secretary');
    const client = getDaemonClient(serverId)!;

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

    const anchor = buildCommentAnchor({
      sourceType: 'report_file',
      fullText: 'Offline review quote target text',
      startOffset: 0,
      endOffset: 20,
      filePath: '/repo/report.md',
    });
    useReviewStore.getState().addItem(serverId, workerSession, anchor, '转交离线秘书处理');
    useReviewStore.getState().setRouteMode(serverId, workerSession, 'via_secretary');

    vi.spyOn(client, 'submitReview').mockResolvedValueOnce({
      ok: true,
      routed_to: 'secretary',
      review_id: 'rev-offline-1',
      secretary_autostart: true,
      secretary_status: 'STARTING',
    });
    vi.spyOn(client, 'getSessionTurns').mockImplementation(async () => ({
      ...(useWorkbenchStore.getState().turnsCache[secKey] ?? {
        session: 'secretary',
        engine: 'agy',
        turns: [],
        tui_state: { status: 'idle' },
      }),
    }));

    render(
      <>
        <StreamView
          serverId={serverId}
          sessionName="secretary"
          turns={useWorkbenchStore.getState().turnsCache[secKey]?.turns ?? []}
        />
        <ReviewDraftTray serverId={serverId} sessionName={workerSession} />
      </>,
    );

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: /打包转交秘书 \(1\)/ }));
      await Promise.resolve();
    });

    const bubble = screen.getByTestId('pending-outgoing-bubble');
    expect(bubble).toHaveAttribute('data-autostarting', 'true');
    expect(within(bubble).getByTestId('pending-outgoing-status')).toHaveTextContent(
      '排队中，正在拉起秘书…',
    );
    const secSess = useWorkbenchStore
      .getState()
      .servers[serverId]?.state?.sessions.find((s) => s.name === 'secretary');
    expect(secSess?.status).toBe('starting');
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
    '> ## 引用块内的标题不应进入目录',
    '',
    '## `foo__bar__baz` 流程',
    '',
    '说明正文。',
    '',
    '## 中文*斜体*标题',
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
      settingsModalOpen: false,
      settingsTab: 'appearance',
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

  it('extracts #/##/### headings while skipping fenced code blocks and preserving inline code underscores & CJK emphasis', () => {
    const headings = extractReportOutlineHeadings(reportAMarkdown);
    expect(headings.map((h) => ({ level: h.level, label: h.label }))).toEqual([
      { level: 1, label: '架构设计总览' },
      { level: 2, label: 'foo__bar__baz 流程' },
      { level: 2, label: '中文斜体标题' },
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
    expect(document.querySelector('.stream-with-toc')).toBeNull();

    rerender(<StreamView serverId="srv-1" sessionName="worker-1" turns={multiHeadingTurns} />);
    expect(screen.queryByLabelText('章节大纲')).not.toBeInTheDocument();
    expect(document.querySelector('.toc-sidebar')).toBeNull();
    expect(document.querySelector('.toc-expand-pill')).toBeNull();
  });

  it('renders DOM-aligned collapsible TOC in ReportView (excluding blockquote headings), scrolls accurately, resets scroll on switch, and syncs with SettingsModal & SessionMoreMenu', () => {
    const { container } = render(
      <>
        <SessionMoreMenu />
        <SettingsModal />
        <ReportView
          serverId="srv-1"
          sessionName="secretary"
          reports={[reportA, reportB]}
        />
      </>,
    );

    const toc = screen.getByLabelText('章节大纲');
    expect(toc).toBeInTheDocument();
    const tocButtons = within(toc)
      .getAllByRole('button')
      .filter((b) => b.classList.contains('toc-link'));
    expect(tocButtons.map((b) => b.textContent)).toEqual([
      '架构设计总览',
      'foo__bar__baz 流程',
      '中文斜体标题',
      '总结',
      '验证与回归',
      '总结',
    ]);

    // Fenced code blocks & blockquote headings MUST NOT enter TOC
    expect(toc.textContent).not.toContain('代码块里的注释');
    expect(toc.textContent).not.toContain('tilde fence');
    expect(toc.textContent).not.toContain('引用块内的标题');

    // Attach spies to non-blockquote DOM headings (exact 1-to-1 match with TOC items!)
    const renderedHeadings = Array.from(container.querySelectorAll('h1, h2, h3')).filter(
      (el) => !el.closest('blockquote'),
    ) as HTMLElement[];
    expect(renderedHeadings).toHaveLength(6);
    const spies = renderedHeadings.map((el) => {
      const fn = vi.fn();
      el.scrollIntoView = fn;
      return fn;
    });

    // Click inline-code underscore heading (#1) & CJK emphasis heading (#2)
    fireEvent.click(tocButtons[1]);
    expect(spies[1]).toHaveBeenCalledTimes(1);
    fireEvent.click(tocButtons[2]);
    expect(spies[2]).toHaveBeenCalledTimes(1);

    // Click 1st "总结" (#3) vs 2nd "总结" (#5) -> each targets its own exact DOM heading!
    fireEvent.click(tocButtons[3]);
    expect(spies[3]).toHaveBeenCalledTimes(1);
    expect(spies[5]).toHaveBeenCalledTimes(0);

    fireEvent.click(tocButtons[5]);
    expect(spies[5]).toHaveBeenCalledTimes(1);
    expect(spies[3]).toHaveBeenCalledTimes(1);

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
    vi.spyOn(renderedHeadings[4], 'getBoundingClientRect').mockReturnValue({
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

    fireEvent.click(tocButtons[4]);
    expect(scrollToSpy).toHaveBeenCalledWith({ top: 450, behavior: 'smooth' });

    // Collapse TOC -> expand pill sits INSIDE .report-header-bar (never floating over path)
    fireEvent.click(within(toc).getByRole('button', { name: '收起章节目录' }));
    expect(screen.queryByLabelText('章节大纲')).not.toBeInTheDocument();
    expect(useWorkbenchStore.getState().outlineOpen).toBe(false);

    const expandPill = screen.getByRole('button', { name: '展开章节目录' });
    expect(expandPill).toHaveTextContent('目录 (6)');
    expect(expandPill.closest('.report-header-bar')).not.toBeNull();

    // Toggle back ON via SessionMoreMenu
    fireEvent.click(screen.getByRole('button', { name: '更多与设置' }));
    fireEvent.click(screen.getByRole('menuitem', { name: /报告页自动显示章节目录/ }));
    expect(useWorkbenchStore.getState().outlineOpen).toBe(true);
    expect(screen.getByLabelText('章节大纲')).toBeInTheDocument();

    // Toggle OFF via SettingsModal checkbox -> ReportView TOC hides immediately
    act(() => {
      useWorkbenchStore.setState({ settingsModalOpen: true, settingsTab: 'appearance' });
    });
    const settingsToggle = screen.getByLabelText('报告页自动显示章节目录');
    expect(settingsToggle).toBeChecked();
    fireEvent.click(settingsToggle);
    expect(useWorkbenchStore.getState().outlineOpen).toBe(false);
    expect(screen.queryByLabelText('章节大纲')).not.toBeInTheDocument();

    // Switching to reportB resets scrollTop back to 0 and hides TOC (only 1 heading)
    scrollPane.scrollTop = 340;
    act(() => {
      useWorkbenchStore.setState({ selectedReportPath: reportB.path, outlineOpen: true });
    });
    expect(scrollPane.scrollTop).toBe(0);
    expect(screen.queryByLabelText('章节大纲')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '展开章节目录' })).not.toBeInTheDocument();
  });

  it('extracts TOC headings when reports transition from empty to non-empty with cached file content', () => {
    const { rerender } = render(
      <ReportView serverId="srv-1" sessionName="secretary" reports={[]} />,
    );
    expect(screen.queryByLabelText('章节大纲')).not.toBeInTheDocument();

    rerender(
      <ReportView serverId="srv-1" sessionName="secretary" reports={[reportA]} />,
    );
    const toc = screen.getByLabelText('章节大纲');
    expect(toc).toBeInTheDocument();
    const tocButtons = within(toc)
      .getAllByRole('button')
      .filter((b) => b.classList.contains('toc-link'));
    expect(tocButtons).toHaveLength(6);
  });
});
