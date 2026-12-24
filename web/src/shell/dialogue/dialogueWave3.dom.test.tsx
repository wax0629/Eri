// @vitest-environment happy-dom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  WorkbenchStateContext,
  type ActionItem,
  type Message,
  type Session,
  type WorkbenchStateContextValue,
} from '../../types/eri';
import { buildDialogueMessages, classifyWebError } from '../workbench/adapters';
import { ActionSlotDispatcher, TurnActionsList } from './ActionBlocks';
import { summarizeActionRow } from './actionSummary';
import { DialogueView } from './DialogueView';
import { groupDialogueTurns } from './turnGrouper';

vi.mock('../../api/tasks', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../api/tasks')>();
  return {
    ...actual,
    getTask: vi.fn(),
    readTaskOutput: vi.fn(),
    stopTask: vi.fn(),
    writeTaskInput: vi.fn(),
  };
});

import { getTask, readTaskOutput, stopTask, writeTaskInput } from '../../api/tasks';

const getTaskMock = vi.mocked(getTask);
const readTaskOutputMock = vi.mocked(readTaskOutput);
const stopTaskMock = vi.mocked(stopTask);
const writeTaskInputMock = vi.mocked(writeTaskInput);

function makeSession(overrides: Partial<Session> = {}): Session {
  return {
    id: 'ses_w3',
    projectId: 'prj_w3',
    title: 'Wave 3 Session',
    updatedAt: '12:00',
    modelId: 'mock/eval',
    status: 'idle',
    bindingMode: 'bound_repo',
    localDir: '/tmp/repo',
    activeRunId: '',
    ...overrides,
  };
}

function makeWorkbench(overrides: Partial<WorkbenchStateContextValue> = {}): WorkbenchStateContextValue {
  const session = overrides.activeSession ?? makeSession();
  const messages = overrides.activeMessages ?? [];
  return {
    theme: 'light',
    setTheme: vi.fn(),
    toggleTheme: vi.fn(),
    models: [{ id: 'mock/eval', label: 'Mock Eval Model', provider: 'mock', wireProtocol: 'OpenAI Responses', contextWindow: '128K' }],
    projects: [],
    sessions: [session],
    activeSessionId: session.id,
    activeSession: session,
    selectSession: vi.fn(),
    setSessionModel: vi.fn(),
    inboxPausedBySession: {},
    toggleSessionPause: vi.fn(),
    messagesBySession: { [session.id]: messages },
    activeMessages: messages,
    isRunActive: false,
    isRunPaused: false,
    runStateBySession: { [session.id]: 'idle' },
    queuedSteers: [],
    cancelQueuedSteer: vi.fn(),
    flushQueuedSteerNow: vi.fn(),
    abortActiveRun: vi.fn(),
    resumeActiveRun: vi.fn(),
    sendUserMessage: vi.fn(),
    resolveUnknownAction: vi.fn(),
    forkSessionFromStep: vi.fn(),
    forkSessionAtMessage: vi.fn(async () => null),
    packs: [],
    enabledPacks: { coding: true, inspector: false, automation: false },
    togglePack: vi.fn(),
    applyPackPreset: vi.fn(),
    sidebarPrefs: [],
    setSidebarViewVisible: vi.fn(),
    moveSidebarView: vi.fn(),
    rightSidebarCollapsed: true,
    setRightSidebarCollapsed: vi.fn(),
    activeSidebarTabId: null,
    setActiveSidebarTabId: vi.fn(),
    focusedDiffActionId: null,
    focusedFilePath: null,
    inspectActionInFiles: vi.fn(),
    activeStageMode: 'dialogue',
    setActiveStageMode: vi.fn(),
    runtimeCapabilities: null,
    runtimeConnected: true,
    settingsOpen: false,
    settingsInitialTab: 'general',
    openSettings: vi.fn(),
    closeSettings: vi.fn(),
    toastMessage: null,
    notify: vi.fn(),
    ...overrides,
  };
}

describe('Wave 3 dialogue aggregation, unified disclosure, synthetic notes & web errors', () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(() => {
    (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
    container = document.createElement('div');
    document.body.appendChild(container);
    root = createRoot(container);
    getTaskMock.mockReset();
    readTaskOutputMock.mockReset();
    stopTaskMock.mockReset();
    writeTaskInputMock.mockReset();
  });

  afterEach(() => {
    act(() => {
      root.unmount();
    });
    container.remove();
  });

  it('aggregates multi-step Run under 1 Eri header, folds process while preserving final prose & UNKNOWN, and supports per-step Fork', () => {
    const forkSpy = vi.fn(async () => null);
    const msgs: Message[] = [
      {
        id: 'm_u1',
        sessionId: 'ses_w3',
        role: 'user',
        stepNumber: 0,
        seq: 1,
        runId: 'run_1',
        timestamp: '10:00',
        content: 'Run two tools and summarize.',
      },
      {
        id: 'm_a1',
        renderKey: 'assistant:run_1:1',
        sessionId: 'ses_w3',
        role: 'assistant',
        stepNumber: 1,
        seq: 2,
        runId: 'run_1',
        timestamp: '10:00',
        createdAtMs: 1_000,
        modelLabel: 'Mock Eval Model',
        thinking: { content: 'First check with bash.', durationSec: 0.6 },
        content: '',
        actions: [
          {
            id: 'act_bash',
            toolName: 'bash',
            category: 'side_effect',
            state: 'ACCEPTED',
            title: 'bash · echo step-one-done',
            targetPath: 'echo step-one-done',
            argsSummary: 'echo step-one-done',
            argsJson: { command: 'echo step-one-done' },
            durationMs: 400,
            execMeta: { tool: 'bash', command: 'echo step-one-done', status: 'exited', exitCode: 0, output: 'step-one-done\n' },
          },
        ],
        metrics: { costUsd: 0.0012, costStatus: 'exact' },
      },
      {
        id: 'm_a2',
        renderKey: 'assistant:run_1:2',
        sessionId: 'ses_w3',
        role: 'assistant',
        stepNumber: 2,
        seq: 4,
        runId: 'run_1',
        timestamp: '10:00',
        createdAtMs: 2_200,
        modelLabel: 'Mock Eval Model',
        content: '',
        actions: [
          {
            id: 'act_read',
            toolName: 'read',
            category: 'read_only',
            state: 'ACCEPTED',
            title: 'read · sample.txt',
            targetPath: 'sample.txt',
            argsSummary: 'sample.txt',
            argsJson: { path: 'sample.txt' },
            durationMs: 120,
            readMeta: { path: 'sample.txt', startLine: 1, endLine: 10, totalLines: 10 },
          },
          {
            id: 'act_unknown',
            toolName: 'bash',
            category: 'side_effect',
            state: 'UNKNOWN',
            title: 'bash · rm -rf tmp',
            targetPath: 'rm -rf tmp',
            argsSummary: 'rm -rf tmp',
            argsJson: { command: 'rm -rf tmp' },
          },
        ],
        metrics: { costUsd: 0.0008, costStatus: 'exact' },
      },
      {
        id: 'm_a3',
        renderKey: 'assistant:run_1:3',
        sessionId: 'ses_w3',
        role: 'assistant',
        stepNumber: 3,
        seq: 6,
        runId: 'run_1',
        timestamp: '10:01',
        createdAtMs: 3_500,
        modelLabel: 'Mock Eval Model',
        content: 'Multi-step tools aggregated cleanly.',
        metrics: { costUsd: 0.001, costStatus: 'exact' },
      },
    ];

    const ctx = makeWorkbench({ activeMessages: msgs, forkSessionAtMessage: forkSpy });
    act(() => {
      root.render(
        <WorkbenchStateContext.Provider value={ctx}>
          <DialogueView />
        </WorkbenchStateContext.Provider>
      );
    });

    const eriHeaders = [...container.querySelectorAll('article span')].filter(
      (el) => el.textContent?.trim() === 'Eri'
    );
    expect(eriHeaders).toHaveLength(1);
    expect(container.querySelector('[data-action-id="act_bash"]')?.textContent).toContain('echo step-one-done');
    expect(container.querySelector('[data-action-id="act_read"]')?.textContent).toContain('已读取 sample.txt');
    expect(container.textContent).toContain('Multi-step tools aggregated cleanly.');
    expect(container.querySelector('[data-assistant-footer="true"]')?.textContent).toContain('$0.0030');

    const step1ForkBtn = [...container.querySelectorAll('button')].find(
      (b) => b.textContent?.includes('从第 1 步 Fork')
    );
    expect(step1ForkBtn).toBeTruthy();
    act(() => {
      step1ForkBtn!.click();
    });
    expect(forkSpy).toHaveBeenCalledWith(msgs[1]);

    const processToggle = container.querySelector('[data-testid="turn-process-toggle"]') as HTMLButtonElement;
    expect(processToggle).toBeTruthy();
    expect(processToggle.getAttribute('aria-expanded')).toBe('true');

    act(() => {
      processToggle.click();
    });
    expect(processToggle.getAttribute('aria-expanded')).toBe('false');
    expect(container.querySelector('[data-action-id="act_bash"]')).toBeNull();
    expect(container.querySelector('[data-action-id="act_read"]')).toBeNull();
    expect(container.querySelector('[data-action-id="act_unknown"][data-action-state="UNKNOWN"]')).toBeTruthy();
    expect(container.textContent).toContain('Multi-step tools aggregated cleanly.');
  });

  it('keeps mid-run human Steer as a separate user bubble and preserves historical turn references', () => {
    const u1: Message = { id: 'u1', sessionId: 's', role: 'user', stepNumber: 0, seq: 1, runId: 'r1', timestamp: '10:00', content: 'start' };
    const a1: Message = { id: 'a1', sessionId: 's', role: 'assistant', stepNumber: 1, seq: 2, runId: 'r1', timestamp: '10:00', content: 'step 1' };
    const steer: Message = { id: 'u2', sessionId: 's', role: 'user', stepNumber: 2, seq: 3, runId: 'r1', timestamp: '10:00', content: '[插话引导] change direction' };
    const a2: Message = { id: 'a2', sessionId: 's', role: 'assistant', stepNumber: 2, seq: 4, runId: 'r1', timestamp: '10:01', content: 'step 2' };

    const turns1 = groupDialogueTurns([u1, a1, steer, a2]);
    expect(turns1.map((t) => t.kind)).toEqual(['user', 'assistant_turn', 'user', 'assistant_turn']);

    const cache = new Map(turns1.map((t) => [t.key, t]));
    const a3: Message = { id: 'a3', sessionId: 's', role: 'assistant', stepNumber: 1, seq: 5, runId: 'r2', timestamp: '10:02', content: 'next run' };
    const turns2 = groupDialogueTurns([u1, a1, steer, a2, a3], cache);
    expect(turns2[0]).toBe(turns1[0]);
    expect(turns2[1]).toBe(turns1[1]);
    expect(turns2[2]).toBe(turns1[2]);
    expect(turns2[3]).toBe(turns1[3]);
  });

  it('renders synthetic length_continue / completion_check / handoff as collapsed light notes with zero user bubble or Fork', () => {
    const rawMessages = buildDialogueMessages(
      'ses_w3',
      [
        {
          id: 'm1',
          session_id: 'ses_w3',
          seq: 1,
          run_id: 'run_len',
          step_no: 0,
          role: 'user',
          content: [{ type: 'text', text: 'human prompt' }],
          metadata: { synthetic: 'true', source: 'completion_check' },
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
          created_at: '2026-12-20T10:00:00Z',
        },
        {
          id: 'm2',
          session_id: 'ses_w3',
          seq: 2,
          run_id: 'run_len',
          step_no: 1,
          role: 'assistant',
          provider: 'mock',
          model: 'eval',
          stop_reason: 'length',
          content: [{ type: 'text', text: 'First truncated part...' }],
          metadata: {},
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
          created_at: '2026-12-20T10:00:01Z',
        },
        {
          id: 'm3',
          session_id: 'ses_w3',
          seq: 3,
          run_id: 'run_len',
          step_no: 2,
          role: 'user',
          content: [{ type: 'text', text: 'Continue seamlessly from where the previous message was truncated.' }],
          metadata: { synthetic: true, source: 'length_continue' },
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
          created_at: '2026-12-20T10:00:02Z',
        },
        {
          id: 'm4',
          session_id: 'ses_w3',
          seq: 4,
          run_id: 'run_len',
          step_no: 2,
          role: 'assistant',
          provider: 'mock',
          model: 'eval',
          stop_reason: 'stop',
          content: [{ type: 'text', text: 'Second completed part.' }],
          metadata: {},
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
          created_at: '2026-12-20T10:00:03Z',
        },
      ],
      [],
      [],
      {},
      [{ id: 'mock/eval', label: 'Mock Eval Model', provider: 'mock', wireProtocol: 'OpenAI Responses', contextWindow: '128K' }]
    );

    expect(rawMessages[0].synthetic).toBeUndefined();
    expect(rawMessages[0].forkTarget).toEqual({ up_to_seq: 1 });
    expect(rawMessages[2].synthetic).toBe(true);
    expect(rawMessages[2].syntheticSource).toBe('length_continue');
    expect(rawMessages[2].forkTarget).toBeUndefined();

    const ctx = makeWorkbench({ activeMessages: rawMessages });
    act(() => {
      root.render(
        <WorkbenchStateContext.Provider value={ctx}>
          <DialogueView />
        </WorkbenchStateContext.Provider>
      );
    });

    const userBubbles = container.querySelectorAll('article.items-end');
    expect(userBubbles).toHaveLength(1);
    expect(userBubbles[0].textContent).toContain('human prompt');

    const eriHeaders = [...container.querySelectorAll('article span')].filter(
      (el) => el.textContent?.trim() === 'Eri'
    );
    expect(eriHeaders).toHaveLength(1);

    const noteEl = container.querySelector('[data-synthetic-note="true"]') as HTMLElement;
    expect(noteEl).toBeTruthy();
    expect(noteEl.textContent).not.toContain('Continue seamlessly');
    expect(noteEl.textContent).not.toContain('从此处 Fork');

    const trigger = noteEl.querySelector('button[aria-expanded="false"]') as HTMLButtonElement;
    act(() => {
      trigger.click();
    });
    expect(trigger.getAttribute('aria-expanded')).toBe('true');
    expect(noteEl.textContent).toContain('Continue seamlessly from where the previous message was truncated.');
    expect(noteEl.textContent).not.toContain('从此处 Fork');

    act(() => {
      trigger.click();
    });
    expect(trigger.getAttribute('aria-expanded')).toBe('false');
    expect(noteEl.textContent).not.toContain('Continue seamlessly');
  });

  it('prefers bash tool_input.description without doubled verbs, surfaces exit code on failure, and runs background task controls safely', async () => {
    const descAction: ActionItem = {
      id: 'act_desc',
      toolName: 'bash',
      category: 'side_effect',
      state: 'ACCEPTED',
      isError: true,
      title: 'bash · go test ./...',
      targetPath: 'go test ./...',
      argsSummary: 'go test ./...',
      argsJson: { command: 'go test ./...', description: '运行核心单元测试' },
      durationMs: 1200,
      execMeta: {
        tool: 'bash',
        command: 'go test ./...',
        description: '运行核心单元测试',
        status: 'failed',
        exitCode: 1,
        output: 'FAIL pkg/core\n',
      },
    };
    const summary = summarizeActionRow(descAction);
    expect(summary.label).toBe('运行核心单元测试');
    expect(summary.label).not.toContain('运行 运行');
    expect(summary.dangerSuffix).toBe('退出码 1');

    const bgAction: ActionItem = {
      id: 'act_bg',
      toolName: 'bash',
      category: 'side_effect',
      state: 'ACCEPTED',
      title: 'bash · npm run dev',
      targetPath: 'npm run dev',
      argsSummary: 'npm run dev',
      argsJson: { command: 'npm run dev', daemon: true },
      execMeta: {
        tool: 'bash',
        command: 'npm run dev',
        taskId: 'tsk_42',
        status: 'running',
        daemon: true,
        backgrounded: true,
        nextOffset: 5,
        totalBytes: 5,
        output: 'init\n',
      },
    };

    readTaskOutputMock.mockResolvedValueOnce({
      task_id: 'tsk_42',
      status: 'running',
      output: 'ready\n',
      offset: 5,
      next_offset: 11,
      total_bytes: 11,
      eof: false,
      truncated: false,
    });
    writeTaskInputMock.mockResolvedValueOnce({
      task_id: 'tsk_42',
      status: 'running',
      bytes_written: 5,
    });
    stopTaskMock.mockResolvedValueOnce({
      task_id: 'tsk_42',
      kind: 'bash',
      session_id: 'ses_w3',
      command: 'npm run dev',
      cwd: '/tmp/repo',
      status: 'stopped',
      daemon: true,
      output_bytes: 11,
      duration_ms: 3000,
      started_at: '2026-12-20T10:00:00Z',
    });

    const ctx = makeWorkbench();
    act(() => {
      root.render(
        <WorkbenchStateContext.Provider value={ctx}>
          <TurnActionsList actions={[descAction, bgAction]} session={ctx.activeSession} />
        </WorkbenchStateContext.Provider>
      );
    });

    const descNode = container.querySelector('[data-action-id="act_desc"]')!;
    expect(descNode.textContent).toContain('运行核心单元测试');
    expect(descNode.textContent).toContain('退出码 1');
    act(() => {
      (descNode.querySelector('button[aria-expanded]') as HTMLButtonElement).click();
    });
    expect(descNode.querySelector('[data-testid="exec-command-line"]')?.textContent).toContain('go test ./...');
    expect(descNode.querySelector('[data-testid="exec-output-pre"]')?.textContent).toContain('FAIL pkg/core');

    const bgNode = container.querySelector('[data-action-id="act_bg"]')!;
    const refreshBtn = [...bgNode.querySelectorAll('button')].find((b) => b.textContent?.includes('刷新输出'))!;
    await act(async () => {
      refreshBtn.click();
    });
    expect(readTaskOutputMock).toHaveBeenCalledWith('tsk_42', { offset: 5 }, expect.any(AbortSignal));
    expect(bgNode.querySelector('[data-testid="exec-output-pre"]')?.textContent).toBe('init\nready\n');

    const stdinInput = bgNode.querySelector('input[aria-label="向任务写入标准输入"]') as HTMLInputElement;
    expect(stdinInput).toBeTruthy();
    const stopBtn = [...bgNode.querySelectorAll('button')].find((b) => b.textContent?.includes('停止任务'))!;
    await act(async () => {
      stopBtn.click();
    });
    expect(stopTaskMock).toHaveBeenCalledWith('tsk_42');
    expect(bgNode.textContent).toContain('已停止');
  });

  it('never stops a running background task on unmount (#7 U6)', () => {
    const bgAction: ActionItem = {
      id: 'act_bg_keep',
      toolName: 'bash',
      category: 'side_effect',
      state: 'ACCEPTED',
      title: 'bash · sleep 60',
      argsSummary: 'sleep 60',
      argsJson: { command: 'sleep 60' },
      execMeta: { tool: 'bash', command: 'sleep 60', taskId: 'tsk_keep', status: 'running', backgrounded: true },
    };
    const ctx = makeWorkbench();
    act(() => {
      root.render(
        <WorkbenchStateContext.Provider value={ctx}>
          <ActionSlotDispatcher action={bgAction} session={ctx.activeSession} />
        </WorkbenchStateContext.Provider>
      );
    });
    act(() => {
      root.unmount();
    });
    expect(stopTaskMock).not.toHaveBeenCalled();
    root = createRoot(container);
  });

  it('classifies HTTP 202 anti-bot, 429 rate-limit, and upstream search failures truthfully without misreporting Web 能力未启用 (W6a)', () => {
    expect(
      classifyWebError(
        'capability_unavailable',
        'capability unavailable: web search unavailable: search endpoint returned HTTP 202 (unexpected HTTP status: HTTP 202 Accepted for http://127.0.0.1:9999); cannot search web:search:eri'
      )
    ).toEqual({ errorKind: 'anti_bot', httpStatus: 202 });

    expect(
      classifyWebError(
        'search_failed',
        'web search failed for "q": web search unavailable: unexpected HTTP status: HTTP 429 Too Many Requests'
      )
    ).toEqual({ errorKind: 'rate_limited', httpStatus: 429 });

    expect(
      classifyWebError(
        'search_failed',
        'web search failed for "q": web search unavailable: all 2 search providers failed (tavily: tavily API key is not configured; ddg: HTTP 202)'
      )
    ).toEqual({ errorKind: 'upstream_error', httpStatus: 202 });

    expect(classifyWebError('search_failed', 'web search unavailable')).toEqual({
      errorKind: 'upstream_error',
    });

    expect(
      classifyWebError('search_failed', 'web search unavailable: search provider is disabled')
    ).toEqual({ errorKind: 'capability_unavailable' });

    expect(classifyWebError('capability_unavailable', 'anything')).toEqual({
      errorKind: 'capability_unavailable',
    });

    const search202Action: ActionItem = {
      id: 'act_202',
      toolName: 'search',
      category: 'read_only',
      state: 'ACCEPTED',
      isError: true,
      title: 'search · eri antibot challenge check',
      targetPath: 'eri antibot challenge check',
      argsSummary: 'eri antibot challenge check',
      argsJson: { query: 'eri antibot challenge check' },
      webMeta: {
        kind: 'search',
        query: 'eri antibot challenge check',
        errorCode: 'search_failed',
        errorKind: 'anti_bot',
        httpStatus: 202,
        errorMessage: 'web search unavailable: search endpoint returned HTTP 202 (HTTP 202 Accepted)',
      },
    };

    const unsafeSearchAction: ActionItem = {
      id: 'act_hits',
      toolName: 'search',
      category: 'read_only',
      state: 'ACCEPTED',
      title: 'search · go docs',
      argsSummary: 'go docs',
      argsJson: { query: 'go docs' },
      webMeta: {
        kind: 'search',
        query: 'go docs',
        hits: [
          { title: 'Go Spec', url: 'https://go.dev/ref/spec', domain: 'go.dev' },
          { title: 'Evil', url: 'javascript:alert(1)', domain: '' },
        ],
      },
    };

    const ctx = makeWorkbench();
    act(() => {
      root.render(
        <WorkbenchStateContext.Provider value={ctx}>
          <TurnActionsList actions={[search202Action, unsafeSearchAction]} session={ctx.activeSession} />
        </WorkbenchStateContext.Provider>
      );
    });

    const node202 = container.querySelector('[data-action-id="act_202"]')!;
    expect(node202.textContent).toContain('eri antibot challenge check');
    expect(node202.textContent).toContain('HTTP 202');
    expect(node202.textContent).not.toContain('Web 能力未启用');

    const toggle202 = node202.querySelector('button[aria-expanded]') as HTMLButtonElement;
    act(() => {
      toggle202.click();
    });
    expect(toggle202.getAttribute('aria-expanded')).toBe('true');
    expect(node202.textContent).not.toContain('Web 能力未启用');
    expect(node202.textContent).toMatch(/HTTP\s*202|202\s*Accepted|反爬/i);

    const nodeHits = container.querySelector('[data-action-id="act_hits"]')!;
    act(() => {
      (nodeHits.querySelector('button[aria-expanded]') as HTMLButtonElement).click();
    });
    const links = nodeHits.querySelectorAll('a[href]');
    expect(links).toHaveLength(1);
    expect(links[0].getAttribute('href')).toBe('https://go.dev/ref/spec');
    expect(nodeHits.querySelector('[data-testid="web-filtered-notice"]')?.textContent).toContain('已过滤 1 条');
  });
});
