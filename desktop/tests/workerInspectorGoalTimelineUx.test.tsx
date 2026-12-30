import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { act, fireEvent, render, screen, within } from '@testing-library/react';
import {
  RightInspector,
  hasWorkerInspectorDetails,
} from '../src/components/RightInspector';
import { BUILTIN_MESSAGES, useI18nStore } from '../src/i18n';
import { useWorkbenchStore } from '../src/store/workbenchStore';
import type { SessionInspector } from '../src/types/protocol';

describe('PR #32: Workspace Overview i18n cleanup & Worker Inspector Goal / Steps / Timeline', () => {
  beforeEach(() => {
    localStorage.clear();
    useI18nStore.getState().resetI18nState();
    useWorkbenchStore.setState({
      mode: 'live',
      activeServerId: 'srv-1',
      selectedServerId: 'srv-1',
      activeSessionName: 'w-remote-agy',
      serverOrder: ['srv-1'],
      rightInspectorOpen: true,
      servers: {
        'srv-1': {
          profile: { id: 'srv-1', name: 'local', kind: 'local' },
          connectionStatus: 'connected',
          state: {
            server: {
              server_id: 'srv-1',
              hostname: 'devbox',
              platform: 'linux',
              version: 'v1',
              home: '/home/dev/.curia',
            },
            sessions: [
              {
                name: 'secretary',
                role: 'secretary',
                engine: 'agy',
                status: 'idle',
                dir: '/home/dev/repo',
              },
              {
                name: 'w-remote-agy',
                role: 'worker',
                engine: 'agy',
                model: 'gemini-4-neon-high',
                status: 'running',
                dir: '/home/dev/repo',
                host: 'gpu-box',
              },
            ],
            decisions: [],
            todos: [],
            reminders: [],
            updated_at: '2026-12-30T06:00:00Z',
          },
        },
      },
      turnsCache: {},
      inspectorCache: {},
    });
  });

  afterEach(() => {
    useI18nStore.getState().resetI18nState();
  });

  it('renames secretary inspector to 工作区概览 / Workspace Overview and removes awkward 下钻 phrasing in zh-CN', () => {
    expect(BUILTIN_MESSAGES['zh-CN']['inspector.secretaryAria']).toBe('工作区概览');
    expect(BUILTIN_MESSAGES['zh-CN']['inspector.childrenTitle']).toBe(
      '下属 / 委托 Worker（点击查看）',
    );
    expect(BUILTIN_MESSAGES['zh-CN']['shortcuts.groupNav']).toBe('会话切换');
    expect(BUILTIN_MESSAGES.en['inspector.secretaryAria']).toBe('Workspace Overview');
    expect(BUILTIN_MESSAGES.en['inspector.childrenTitle']).toBe(
      'Sub-Workers (click to view)',
    );
    expect(BUILTIN_MESSAGES.en['shortcuts.groupNav']).toBe('Session Switching');

    // No awkward "下钻" remains anywhere in zh-CN catalog
    for (const [k, v] of Object.entries(BUILTIN_MESSAGES['zh-CN'])) {
      expect(v, `zh-CN key ${k} should not contain 下钻`).not.toContain('下钻');
    }
  });

  it('keeps non-secretary worker RightInspector visible even when steps/subtasks/children/leftovers are all empty', () => {
    const emptyStepsInspector: SessionInspector = {
      session: 'w-remote-agy',
      worker_meta: {
        name: 'w-remote-agy',
        role: 'worker',
        engine: 'agy',
        host: 'gpu-box',
      },
      goal: null,
      steps: [],
      timeline: [],
      subtasks: [],
      children: [],
      git_diff: { repo_dir: '/home/dev/repo', files: [] },
      reports: [],
      leftovers: [],
    };

    expect(hasWorkerInspectorDetails(emptyStepsInspector)).toBe(true);
    expect(hasWorkerInspectorDetails(undefined)).toBe(false);

    useWorkbenchStore.setState({
      inspectorCache: {
        'srv-1::w-remote-agy': emptyStepsInspector,
      },
    });

    render(<RightInspector />);
    const aside = screen.getByLabelText('Worker 检查器');
    expect(aside).toBeInTheDocument();
    expect(within(aside).getByTestId('inspector-goal-block')).toHaveTextContent(
      '暂无任务说明。',
    );
    expect(within(aside).getByTestId('inspector-steps-list')).toHaveTextContent(
      '执行步骤 (0/0)',
    );
    expect(within(aside).getByTestId('inspector-steps-list')).toHaveTextContent(
      '暂未上报执行步骤。',
    );
    expect(within(aside).getByTestId('inspector-timeline-list')).toHaveTextContent(
      '暂无进展汇报记录。',
    );
  });

  it('renders collapsible Goal, Steps, and Progress Timeline sections and handles live WS updates', () => {
    useWorkbenchStore.setState({
      inspectorCache: {
        'srv-1::w-remote-agy': {
          session: 'w-remote-agy',
          worker_meta: {
            name: 'w-remote-agy',
            role: 'worker',
            engine: 'agy',
            host: 'gpu-box',
          },
          goal: {
            title: '补齐 Worker 右侧栏目标与过程进展',
            summary: '扩展 inspector API 返回 goal / steps / timeline 并在前端常驻展示。',
            source: 'initial.md',
          },
          steps: [
            { title: '提取 initial.md 任务目标', status: 'done' },
            { title: '同步远端 agy update_steps', status: 'in_progress' },
          ],
          timeline: [
            {
              timestamp: '2026-12-30T14:20:00Z',
              type: 'PROGRESS',
              direction: 'worker→secretary',
              summary: '后端 inspector 字段与远端 HostMux 缓存已完成',
            },
            {
              timestamp: '2026-12-30T14:05:00Z',
              type: 'WAITING',
              direction: 'worker→secretary',
              summary: '等待 CI 跑完检查',
            },
          ],
          subtasks: [],
          children: [],
          git_diff: { repo_dir: '/home/dev/repo', files: [] },
          reports: [],
          leftovers: [],
        },
      },
    });

    render(<RightInspector />);
    const aside = screen.getByLabelText('Worker 检查器');

    // Goal section
    const goalBlock = within(aside).getByTestId('inspector-goal-block');
    expect(goalBlock).toHaveTextContent('任务目标');
    expect(goalBlock).toHaveTextContent('补齐 Worker 右侧栏目标与过程进展');
    expect(goalBlock).toHaveTextContent('扩展 inspector API 返回 goal / steps / timeline');

    // Steps section
    const stepsBlock = within(aside).getByTestId('inspector-steps-list');
    expect(stepsBlock).toHaveTextContent('执行步骤 (1/2)');
    expect(stepsBlock).toHaveTextContent('同步远端 agy update_steps');

    // Timeline section
    const timelineBlock = within(aside).getByTestId('inspector-timeline-list');
    expect(timelineBlock).toHaveTextContent('过程进展');
    expect(within(timelineBlock).getAllByTestId('inspector-timeline-item')).toHaveLength(2);
    expect(timelineBlock).toHaveTextContent('PROGRESS');
    expect(timelineBlock).toHaveTextContent('后端 inspector 字段与远端 HostMux 缓存已完成');

    // Collapse & re-expand Goal, Steps, Timeline independently
    fireEvent.click(within(goalBlock).getByTestId('inspector-goal-toggle'));
    expect(goalBlock).not.toHaveTextContent('补齐 Worker 右侧栏目标与过程进展');
    fireEvent.click(within(goalBlock).getByTestId('inspector-goal-toggle'));
    expect(goalBlock).toHaveTextContent('补齐 Worker 右侧栏目标与过程进展');

    fireEvent.click(within(timelineBlock).getByTestId('inspector-timeline-toggle'));
    expect(within(timelineBlock).queryAllByTestId('inspector-timeline-item')).toHaveLength(0);
    fireEvent.click(within(timelineBlock).getByTestId('inspector-timeline-toggle'));
    expect(within(timelineBlock).getAllByTestId('inspector-timeline-item')).toHaveLength(2);

    // Live WS inspector.updated merges goal + steps + timeline
    act(() => {
      useWorkbenchStore.getState().handleWsEvent('srv-1', {
        type: 'inspector.updated',
        session: 'w-remote-agy',
        payload: {
          session: 'w-remote-agy',
          steps: [
            { title: '提取 initial.md 任务目标', status: 'done' },
            { title: '同步远端 agy update_steps', status: 'done' },
          ],
          timeline: [
            {
              timestamp: '2026-12-30T14:35:00Z',
              type: 'DONE',
              direction: 'worker→secretary',
              summary: '全量验证通过，PR 已提交',
            },
          ],
        },
      });
    });

    expect(stepsBlock).toHaveTextContent('执行步骤 (2/2)');
    expect(timelineBlock).toHaveTextContent('DONE');
    expect(timelineBlock).toHaveTextContent('全量验证通过，PR 已提交');
  });

  it('immediately refreshes topbar ctx % metrics when turns.updated WS event carries updated metrics', () => {
    useWorkbenchStore.setState((s) => ({
      activeSessionName: 'secretary',
      servers: {
        ...s.servers,
        'srv-1': {
          ...s.servers['srv-1'],
          state: {
            ...s.servers['srv-1'].state!,
            sessions: s.servers['srv-1'].state!.sessions.map((sess) =>
              sess.name === 'secretary'
                ? {
                    ...sess,
                    context_pct: 42.0,
                    context_tokens: 215040,
                    context_window: 512000,
                    cache_hit_rate: 80.5,
                  }
                : sess,
            ),
          },
        },
      },
      turnsCache: {
        'srv-1::secretary': {
          session: 'secretary',
          engine: 'agy',
          turns: [],
          tui_state: { status: 'idle' },
          live_metrics: {
            context_pct: 42.0,
            context_tokens: 215040,
            context_window: 512000,
            cache_hit_rate: 80.5,
          },
        },
      },
    }));

    act(() => {
      useWorkbenchStore.getState().handleWsEvent('srv-1', {
        type: 'turns.updated',
        session: 'secretary',
        payload: {
          session: 'secretary',
          reason: 'fswatch',
          metrics: {
            context_pct: 75.9,
            context_tokens: 388383,
            context_window: 512000,
            cache_hit_rate: 91.2,
            tokens_total: 420000,
          },
        },
      });
    });

    const state = useWorkbenchStore.getState();
    const secSess = state.servers['srv-1']?.state?.sessions.find(
      (x) => x.name === 'secretary',
    );
    expect(secSess?.context_pct).toBe(75.9);
    expect(secSess?.context_tokens).toBe(388383);
    expect(secSess?.context_window).toBe(512000);
    expect(secSess?.cache_hit_rate).toBe(91.2);
    expect(state.turnsCache['srv-1::secretary']?.live_metrics?.context_pct).toBe(75.9);
  });
});
