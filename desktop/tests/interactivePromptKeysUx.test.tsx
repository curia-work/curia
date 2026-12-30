import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  HttpDaemonClient,
  normalizeDaemonState,
  type DaemonClient,
} from '../src/api/client';
import { AskQuestionDialog } from '../src/components/AskQuestionDialog';
import { AttentionTriageBar } from '../src/components/AttentionTriageBar';
import { PermissionBanner } from '../src/components/PermissionBanner';
import { useI18nStore } from '../src/i18n';
import {
  getDaemonClient,
  sessionCacheKey,
  useWorkbenchStore,
} from '../src/store/workbenchStore';
import type {
  DaemonState,
  SessionDialogAnswerRequest,
  TuiPromptDialog,
  TuiState,
} from '../src/types/protocol';
import {
  normalizePromptDialog,
  normalizeTuiKeys,
  normalizeTuiState,
} from '../src/utils/tuiKeys';

function makeBaseState(dialog: TuiPromptDialog | null): DaemonState {
  return {
    server: {
      server_id: 'srv-local',
      hostname: 'devbox',
      platform: 'linux',
      version: 'v1',
      home: '/home/dev/.curia',
    },
    sessions: [
      {
        name: 'worker-agy',
        role: 'worker',
        engine: 'agy',
        model: 'gemini-4-neon-high',
        status: dialog ? 'waiting_permission' : 'running',
        pending_dialog: Boolean(dialog),
        prompt_dialog: dialog,
        needs_user: Boolean(dialog),
        dir: '/home/dev/repo',
      },
    ],
    decisions: [],
    todos: [],
    reminders: [],
    updated_at: new Date().toISOString(),
  };
}

describe('Interactive prompt keys normalization & end-to-end key dispatch', () => {
  const originalFetch = globalThis.fetch;

  beforeEach(() => {
    localStorage.clear();
    useI18nStore.getState().setLocale('zh-CN');
  });

  afterEach(() => {
    globalThis.fetch = originalFetch;
    vi.restoreAllMocks();
  });

  it('normalizes string, space-delimited string, array, and nullish key inputs safely', () => {
    expect(normalizeTuiKeys('Enter')).toEqual(['Enter']);
    expect(normalizeTuiKeys('Escape')).toEqual(['Escape']);
    expect(normalizeTuiKeys('Down Enter')).toEqual(['Down', 'Enter']);
    expect(normalizeTuiKeys('  Up   Up   Enter  ')).toEqual(['Up', 'Up', 'Enter']);
    expect(normalizeTuiKeys(['Down', 'Enter'])).toEqual(['Down', 'Enter']);
    expect(normalizeTuiKeys(['Down Enter'])).toEqual(['Down', 'Enter']);
    expect(normalizeTuiKeys('')).toEqual([]);
    expect(normalizeTuiKeys(null)).toEqual([]);
    expect(normalizeTuiKeys(undefined)).toEqual([]);
    expect(normalizeTuiKeys(42 as unknown as string)).toEqual([]);

    const wireDialog: TuiPromptDialog = {
      kind: 'choice',
      title: 'Confirm action?',
      command_or_detail: 'Proceed with update',
      options: [
        { label: 'Confirm (Enter)', keys: 'Enter' },
        { label: 'Cancel (Esc)', keys: 'Escape' },
        { label: 'Option 2', keys: 'Down Enter' },
      ],
    };
    const norm = normalizePromptDialog(wireDialog);
    expect(norm?.options.map((o) => o.keys)).toEqual([
      ['Enter'],
      ['Escape'],
      ['Down', 'Enter'],
    ]);

    const normTui = normalizeTuiState({
      status: 'waiting_permission',
      prompt_dialog: wireDialog,
    });
    expect(normTui?.prompt_dialog?.options[0].keys).toEqual(['Enter']);
    expect(normTui?.prompt_dialog?.options[2].keys).toEqual(['Down', 'Enter']);
  });

  it('clicks Confirm (Enter), Cancel (Esc), and multi-key choice on PermissionBanner with Go wire string keys without crashing', async () => {
    const fetchCalls: Array<{ url: string; body: unknown }> = [];
    const wireDialog: TuiPromptDialog = {
      kind: 'choice',
      title: 'Select mode',
      command_or_detail: 'Choose an option below',
      options: [
        { label: 'Confirm (Enter)', keys: 'Enter' },
        { label: 'Cancel (Esc)', keys: 'Escape' },
        { label: 'Switch option', keys: 'Down Enter' },
      ],
    };

    globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith('/tui-action')) {
        const parsed = init?.body ? JSON.parse(String(init.body)) : null;
        fetchCalls.push({ url, body: parsed });
        return new Response(
          JSON.stringify({
            ok: true,
            tui_state: { status: 'thinking', prompt_dialog: null },
            prompt_dialog: null,
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } },
        );
      }
      if (url.includes('/turns')) {
        return new Response(
          JSON.stringify({
            session: 'worker-agy',
            engine: 'agy',
            turns: [],
            tui_state: { status: 'waiting_permission', prompt_dialog: wireDialog },
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } },
        );
      }
      return new Response(JSON.stringify({ ok: true }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }) as typeof fetch;

    const httpClient = new HttpDaemonClient({
      serverId: 'srv-local',
      baseUrl: 'http://127.0.0.1:18765',
      token: 'tok',
    });

    // Verify getSessionTurns normalizes Go string keys into string[]
    const turns = await httpClient.getSessionTurns('worker-agy');
    expect(turns.tui_state.prompt_dialog?.options.map((o) => o.keys)).toEqual([
      ['Enter'],
      ['Escape'],
      ['Down', 'Enter'],
    ]);

    // Verify HttpDaemonClient.sendTuiAction normalizes both string & array inputs to string[]
    await httpClient.sendTuiAction('worker-agy', 'Enter' as unknown as string[]);
    await httpClient.sendTuiAction('worker-agy', 'Escape' as unknown as string[]);
    await httpClient.sendTuiAction('worker-agy', 'Down Enter' as unknown as string[]);
    expect(fetchCalls.map((c) => c.body)).toEqual([
      { keys: ['Enter'] },
      { keys: ['Escape'] },
      { keys: ['Down', 'Enter'] },
    ]);

    // Test PermissionBanner clicking Confirm (Enter), Cancel (Esc), and Switch option with raw wire string keys
    const sentToClient: Array<{ session: string; keys: string[] }> = [];
    const fakeClient: Pick<DaemonClient, 'sendTuiAction'> = {
      sendTuiAction: vi.fn(async (sessionName, keys) => {
        sentToClient.push({ session: sessionName, keys });
        return httpClient.sendTuiAction(sessionName, keys);
      }),
    };

    const bannerCalls: string[][] = [];
    render(
      <PermissionBanner
        dialog={wireDialog}
        onAction={async (keys) => {
          bannerCalls.push(keys);
          await fakeClient.sendTuiAction('worker-agy', keys);
        }}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Confirm (Enter)' }));
    await waitFor(() => expect(bannerCalls).toHaveLength(1));
    expect(bannerCalls[0]).toEqual(['Enter']);

    fireEvent.click(screen.getByRole('button', { name: 'Cancel (Esc)' }));
    await waitFor(() => expect(bannerCalls).toHaveLength(2));
    expect(bannerCalls[1]).toEqual(['Escape']);

    fireEvent.click(screen.getByRole('button', { name: 'Switch option' }));
    await waitFor(() => expect(bannerCalls).toHaveLength(3));
    expect(bannerCalls[2]).toEqual(['Down', 'Enter']);

    expect(sentToClient.map((c) => c.keys)).toEqual([
      ['Enter'],
      ['Escape'],
      ['Down', 'Enter'],
    ]);
  });

  it('sendTuiActionForSession handles wire string keys without "join is not a function" and shows success toast', async () => {
    await useWorkbenchStore.getState().enterDemoMode();
    const serverId = 'demo-syd';
    const client = getDaemonClient(serverId);
    expect(client).toBeDefined();
    const sendSpy = vi.spyOn(client!, 'sendTuiAction');

    // Simulate untyped/runtime string keys slipping into sendTuiActionForSession
    await useWorkbenchStore
      .getState()
      .sendTuiActionForSession(serverId, 'secretary', 'Enter' as unknown as string[]);
    expect(useWorkbenchStore.getState().toast?.kind).toBe('success');
    expect(useWorkbenchStore.getState().toast?.message).toContain('Enter');

    await useWorkbenchStore
      .getState()
      .sendTuiActionForSession(serverId, 'secretary', 'Escape' as unknown as string[]);
    expect(useWorkbenchStore.getState().toast?.kind).toBe('success');
    expect(useWorkbenchStore.getState().toast?.message).toContain('Escape');

    await useWorkbenchStore
      .getState()
      .sendTuiActionForSession(serverId, 'secretary', 'Down Enter' as unknown as string[]);
    expect(useWorkbenchStore.getState().toast?.kind).toBe('success');
    expect(useWorkbenchStore.getState().toast?.message).toContain('Down Enter');

    expect(sendSpy.mock.calls.map((c) => c[1])).toEqual([
      ['Enter'],
      ['Escape'],
      ['Down', 'Enter'],
    ]);
  });

  it('normalizes wire string keys in normalizeDaemonState, AttentionTriageBar, WS tui.state dedup, and AskQuestionDialog multi-select', async () => {
    const wireDialog: TuiPromptDialog = {
      kind: 'permission',
      title: 'Run shell command?',
      command_or_detail: 'npm test',
      options: [
        { label: 'Allow once', keys: '1' },
        { label: 'Cancel (Esc)', keys: 'Escape' },
      ],
    };

    const normalizedState = normalizeDaemonState(
      makeBaseState(wireDialog) as unknown as Record<string, unknown>,
      'srv-norm',
    );
    expect(normalizedState.sessions[0].prompt_dialog?.options[0].keys).toEqual(['1']);
    expect(normalizedState.sessions[0].prompt_dialog?.options[1].keys).toEqual(['Escape']);

    // AttentionTriageBar quick-approve with unnormalized wire string keys
    const triageSpy = vi.fn().mockResolvedValue(undefined);
    const key = sessionCacheKey('srv-triage', 'worker-agy');
    useWorkbenchStore.setState({
      mode: 'live',
      selectedServerId: 'srv-triage',
      activeServerId: 'srv-triage',
      activeSessionName: 'worker-agy',
      serverOrder: ['srv-triage'],
      servers: {
        'srv-triage': {
          profile: { id: 'srv-triage', name: 'Local', kind: 'local' },
          connectionStatus: 'connected',
          state: makeBaseState(wireDialog),
        },
      },
      turnsCache: {
        [key]: {
          session: 'worker-agy',
          engine: 'agy',
          turns: [],
          tui_state: { status: 'waiting_permission', prompt_dialog: wireDialog },
        },
      },
      sendTuiActionForSession: triageSpy,
    });

    render(<AttentionTriageBar />);
    fireEvent.click(screen.getByRole('button', { name: /批准|Approve/i }));
    await waitFor(() => expect(triageSpy).toHaveBeenCalledTimes(1));
    expect(triageSpy).toHaveBeenCalledWith('srv-triage', 'worker-agy', ['1']);

    // WS tui.state event arriving twice with Go string keys must not throw in arePromptDialogsEqual
    const wsTui: TuiState = {
      status: 'waiting_permission',
      prompt_dialog: {
        kind: 'choice',
        title: 'Confirm?',
        command_or_detail: 'Proceed',
        options: [
          { label: 'Confirm (Enter)', keys: 'Enter' },
          { label: 'Cancel (Esc)', keys: 'Escape' },
        ],
      },
    };
    expect(() => {
      useWorkbenchStore.getState().handleWsEvent('srv-triage', {
        type: 'tui.state',
        session: 'worker-agy',
        payload: { tui_state: wsTui },
      });
      useWorkbenchStore.getState().handleWsEvent('srv-triage', {
        type: 'tui.state',
        session: 'worker-agy',
        payload: { tui_state: wsTui },
      });
    }).not.toThrow();
    expect(
      useWorkbenchStore.getState().turnsCache[key]?.tui_state.prompt_dialog?.options[0].keys,
    ).toEqual(['Enter']);

    // AskQuestionDialog multi-select with Go wire string keys
    const multiPayloads: SessionDialogAnswerRequest[] = [];
    const multiDialog: TuiPromptDialog = {
      kind: 'question',
      title: 'Select metrics to export',
      command_or_detail: '',
      question_index: 1,
      question_total: 1,
      selected_index: 0,
      is_multi_select: true,
      has_write_in: false,
      can_skip: true,
      options: [
        { label: 'Latency histogram', keys: 'Enter', index: 0, checked: false },
        { label: 'Cache hit ratio', keys: 'Down Enter', index: 1, checked: false },
        { label: 'Memory pressure', keys: 'Down Down Enter', index: 2, checked: false },
      ],
    };

    render(
      <AskQuestionDialog
        sessionName="worker-agy"
        dialog={multiDialog}
        onAnswer={async (payload) => {
          multiPayloads.push(payload);
        }}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: /Latency histogram/ }));
    fireEvent.click(screen.getByRole('button', { name: /Memory pressure/ }));
    fireEvent.click(screen.getByRole('button', { name: /提交|Submit/i }));

    await waitFor(() => expect(multiPayloads).toHaveLength(1));
    expect(multiPayloads[0]).toEqual({
      action: 'multi_select',
      selected_indices: [0, 2],
    });
  });
});
