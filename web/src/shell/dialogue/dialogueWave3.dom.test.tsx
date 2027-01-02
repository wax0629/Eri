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
import {
  buildDialogueMessages,
  classifyWebError,
  sanitizeClickableWebUrl,
} from '../workbench/adapters';
import { buildWebReadMeta, buildWebSearchMeta } from '../workbench/webActionAdapter';
import { ActionSlotDispatcher, ThinkingBlock, TurnActionsList } from './ActionBlocks';
import { deriveFallbackExecMeta, summarizeActionRow } from './actionSummary';
import { buildForkCandidates, ForkSessionDialog } from './ContextControls';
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

  it('aggregates multi-step Run under 1 Eri header, nests process steps in indented tree with trailing chevron, keeps UNKNOWN full-width, and routes per-step Fork via /fork', async () => {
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

    expect(
      [...container.querySelectorAll('button')].some((b) =>
        b.textContent?.includes('从第 1 步 Fork')
      )
    ).toBe(false);

    const processToggle = container.querySelector('[data-testid="turn-process-toggle"]') as HTMLButtonElement;
    expect(processToggle).toBeTruthy();
    expect(processToggle.getAttribute('aria-expanded')).toBe('true');
    expect(processToggle.textContent).toBe('已工作 2.5s · 3 项操作');
    expect(processToggle.firstElementChild?.tagName).toBe('SPAN');
    expect(processToggle.lastElementChild?.tagName.toLowerCase()).toBe('svg');

    const processTree = container.querySelector('[data-testid="turn-process-tree"]');
    expect(processTree).toBeTruthy();
    expect(processTree?.querySelector('[data-action-id="act_bash"]')).toBeTruthy();
    expect(processTree?.querySelector('[data-action-id="act_read"]')).toBeTruthy();
    expect(processTree?.querySelector('[data-action-id="act_unknown"]')).toBeNull();
    expect(container.querySelector('[data-action-id="act_unknown"][data-action-state="UNKNOWN"]')).toBeTruthy();

    act(() => {
      processToggle.click();
    });
    expect(processToggle.getAttribute('aria-expanded')).toBe('false');
    expect(container.querySelector('[data-testid="turn-process-tree"]')).toBeNull();
    expect(container.querySelector('[data-action-id="act_bash"]')).toBeNull();
    expect(container.querySelector('[data-action-id="act_read"]')).toBeNull();
    expect(container.querySelector('[data-action-id="act_unknown"][data-action-state="UNKNOWN"]')).toBeTruthy();
    expect(container.textContent).toContain('Multi-step tools aggregated cleanly.');

    const forkCandidates = buildForkCandidates(msgs);
    expect(forkCandidates.candidates.map((c) => [c.message.id, c.stepTag])).toEqual([
      ['m_u1', '第 1 轮'],
      ['m_a1', '第 1 步'],
    ]);
    expect(forkCandidates.filteredCount).toBe(2);

    act(() => {
      root.render(
        <ForkSessionDialog
          open
          onOpenChange={vi.fn()}
          sessionTitle="Wave 3 Session"
          messages={msgs}
          busy={false}
          onFork={forkSpy}
        />
      );
    });
    const step1DialogItem = document.querySelector(
      '[data-fork-candidate-id="m_a1"]'
    ) as HTMLButtonElement;
    expect(step1DialogItem).toBeTruthy();
    expect(document.querySelector('[data-fork-candidate-id="m_a2"]')).toBeNull();
    await act(async () => {
      step1DialogItem.click();
    });
    expect(forkSpy).toHaveBeenCalledWith(msgs[1]);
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
    const nativeValueSetter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')?.set;
    await act(async () => {
      nativeValueSetter?.call(stdinInput, 'hello');
      stdinInput.dispatchEvent(new Event('input', { bubbles: true }));
    });
    const stdinForm = stdinInput.closest('form')!;
    await act(async () => {
      stdinForm.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    });
    expect(writeTaskInputMock).toHaveBeenCalledWith('tsk_42', { data: 'hello', append_newline: true });
    expect(stdinInput.value).toBe('');

    const stopBtn = [...bgNode.querySelectorAll('button')].find((b) => b.textContent?.includes('停止任务'))!;
    await act(async () => {
      stopBtn.click();
    });
    expect(stopTaskMock).toHaveBeenCalledWith('tsk_42');
    expect(bgNode.textContent).toContain('已停止');
  });

  it('strips structured exec protocol headers when failed bash error_message equals result_content while keeping plain executor errors', () => {
    const rawFailedEnvelope = [
      'status: failed',
      'target: bash:go test ./pkg/core/...',
      'task_id: tsk_fail_01',
      'exit_code: 1',
      'duration_ms: 420',
      'cwd: /workspace/eri',
      '---',
      '--- FAIL: TestBroken (0.01s)',
      'FAIL\tgithub.com/wax0629/eri/pkg/core\t0.123s',
    ].join('\n');

    const adapted = buildDialogueMessages(
      'ses_w3',
      [
        {
          id: 'm_bash_err',
          session_id: 'ses_w3',
          seq: 1,
          run_id: 'run_err',
          step_no: 1,
          role: 'assistant',
          content: [
            {
              type: 'tool_use',
              tool_use_id: 'tu_bash_fail',
              tool_name: 'bash',
              tool_input: { command: 'go test ./pkg/core/...', description: '运行核心单测' },
            },
            {
              type: 'tool_use',
              tool_use_id: 'tu_bash_perm',
              tool_name: 'bash',
              tool_input: { command: './deploy.sh' },
            },
          ],
          metadata: {},
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
          created_at: '2026-12-20T10:00:00Z',
        },
      ],
      [
        {
          id: 'act_bash_envelope_fail',
          session_id: 'ses_w3',
          run_id: 'run_err',
          step_no: 1,
          message_id: 'm_bash_err',
          action_index: 0,
          tool_use_id: 'tu_bash_fail',
          tool_name: 'bash',
          side_effect: true,
          state: 'ACCEPTED',
          resolved_target: 'bash:go test ./pkg/core/...',
          result_is_error: true,
          result_content: rawFailedEnvelope,
          error_message: rawFailedEnvelope,
        },
        {
          id: 'act_bash_plain_fail',
          session_id: 'ses_w3',
          run_id: 'run_err',
          step_no: 1,
          message_id: 'm_bash_err',
          action_index: 1,
          tool_use_id: 'tu_bash_perm',
          tool_name: 'bash',
          side_effect: true,
          state: 'ACCEPTED',
          resolved_target: 'bash:./deploy.sh',
          result_is_error: true,
          result_content: '',
          error_message: 'permission denied: dedicated workspace is missing',
        },
      ],
      [],
      {},
      []
    );

    const actions = adapted[0]?.actions ?? [];
    expect(actions).toHaveLength(2);
    expect(actions[0].execMeta?.errorMessage).toBeUndefined();
    expect(actions[1].execMeta?.errorMessage).toBe('permission denied: dedicated workspace is missing');

    const ctx = makeWorkbench();
    act(() => {
      root.render(
        <WorkbenchStateContext.Provider value={ctx}>
          <TurnActionsList actions={actions} session={ctx.activeSession} />
        </WorkbenchStateContext.Provider>
      );
    });

    const failNode = container.querySelector('[data-action-id="act_bash_envelope_fail"]')!;
    act(() => {
      (failNode.querySelector('button[aria-expanded]') as HTMLButtonElement).click();
    });
    const outputPre = failNode.querySelector('[data-testid="exec-output-pre"]');
    expect(outputPre?.textContent).toContain('--- FAIL: TestBroken');
    expect(outputPre?.textContent).not.toContain('status: failed');
    expect(outputPre?.textContent).not.toContain('task_id:');
    expect(failNode.querySelector('[data-testid="exec-error-message"]')).toBeNull();
    expect(failNode.textContent).not.toContain('status: failed');
    expect(failNode.textContent).not.toContain('tsk_fail_01');

    const plainNode = container.querySelector('[data-action-id="act_bash_plain_fail"]')!;
    act(() => {
      (plainNode.querySelector('button[aria-expanded]') as HTMLButtonElement).click();
    });
    expect(plainNode.querySelector('[data-testid="exec-empty-output"]')?.textContent).toBe(
      'permission denied: dedicated workspace is missing'
    );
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

  it('preserves non-tool prose across length_continue and completion_check when collapsing process overview', () => {
    const messages: Message[] = [
      {
        id: 'u_len',
        renderKey: 'u_len',
        sessionId: 'ses_w3',
        role: 'user',
        stepNumber: 0,
        seq: 1,
        runId: 'run_len',
        timestamp: '12:00',
        content: 'Write a full report',
      },
      {
        id: 'a_len_1',
        renderKey: 'assistant:run_len:1',
        sessionId: 'ses_w3',
        role: 'assistant',
        stepNumber: 1,
        seq: 2,
        runId: 'run_len',
        timestamp: '12:00',
        modelLabel: 'Mock Eval Model',
        stopReason: 'length',
        thinking: { content: 'First-half reasoning', durationSec: 1.1 },
        content: 'First half of formal answer that must stay visible.',
      },
      {
        id: 'u_synth_len',
        renderKey: 'u_synth_len',
        sessionId: 'ses_w3',
        role: 'user',
        stepNumber: 1,
        seq: 3,
        runId: 'run_len',
        timestamp: '12:00',
        synthetic: true,
        syntheticSource: 'length_continue',
        content: 'Please continue from where you stopped.',
      },
      {
        id: 'a_len_2',
        renderKey: 'assistant:run_len:2',
        sessionId: 'ses_w3',
        role: 'assistant',
        stepNumber: 2,
        seq: 4,
        runId: 'run_len',
        timestamp: '12:01',
        modelLabel: 'Mock Eval Model',
        stopReason: 'stop',
        content: 'Second half of formal answer.',
      },
    ];

    act(() => {
      root.render(
        <WorkbenchStateContext.Provider value={makeWorkbench({ activeMessages: messages })}>
          <DialogueView />
        </WorkbenchStateContext.Provider>
      );
    });

    const toggle = container.querySelector('[data-testid="turn-process-toggle"]') as HTMLButtonElement;
    expect(toggle).toBeTruthy();
    act(() => {
      toggle.click();
    });
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
    expect(container.textContent).toContain('First half of formal answer that must stay visible.');
    expect(container.textContent).toContain('Second half of formal answer.');
    expect(container.querySelector('[data-synthetic-note="true"]')).toBeTruthy();
    expect(container.textContent).not.toContain('已思考 1.1 秒');
  });

  it('re-aggregates forked child session turns without run_id while keeping unrelated turns separate', () => {
    const forkedMessages: Message[] = [
      {
        id: 'f_u1',
        renderKey: 'f_u1',
        sessionId: 'ses_fork',
        role: 'user',
        stepNumber: 0,
        seq: 1,
        runId: '',
        timestamp: '12:00',
        content: 'Inspect repo',
      },
      {
        id: 'f_a1',
        renderKey: 'f_a1',
        sessionId: 'ses_fork',
        role: 'assistant',
        stepNumber: 1,
        seq: 2,
        runId: '',
        timestamp: '12:00',
        modelLabel: 'Mock Eval Model',
        stopReason: 'toolUse',
        content: '',
        actions: [
          {
            id: 'f_act_1',
            toolName: 'bash',
            category: 'side_effect',
            state: 'ACCEPTED',
            title: 'bash · ls',
            argsSummary: 'ls',
            argsJson: { command: 'ls' },
            execMeta: { tool: 'bash', command: 'ls', status: 'exited', exitCode: 0 },
          },
        ],
      },
      {
        id: 'f_a2',
        renderKey: 'f_a2',
        sessionId: 'ses_fork',
        role: 'assistant',
        stepNumber: 2,
        seq: 3,
        runId: '',
        timestamp: '12:00',
        modelLabel: 'Mock Eval Model',
        stopReason: 'length',
        content: 'Part 1',
      },
      {
        id: 'f_synth',
        renderKey: 'f_synth',
        sessionId: 'ses_fork',
        role: 'user',
        stepNumber: 2,
        seq: 4,
        runId: '',
        timestamp: '12:00',
        synthetic: true,
        syntheticSource: 'length_continue',
        content: 'Continue.',
      },
      {
        id: 'f_a3',
        renderKey: 'f_a3',
        sessionId: 'ses_fork',
        role: 'assistant',
        stepNumber: 3,
        seq: 5,
        runId: '',
        timestamp: '12:01',
        modelLabel: 'Mock Eval Model',
        stopReason: 'stop',
        content: 'Part 2',
      },
      {
        id: 'f_handoff',
        renderKey: 'f_handoff',
        sessionId: 'ses_fork',
        role: 'user',
        stepNumber: 3,
        seq: 6,
        runId: '',
        timestamp: '12:01',
        synthetic: true,
        syntheticSource: 'handoff',
        content: 'Context summary handoff.',
      },
      {
        id: 'f_standalone',
        renderKey: 'f_standalone',
        sessionId: 'ses_fork',
        role: 'assistant',
        stepNumber: 1,
        seq: 7,
        runId: '',
        timestamp: '12:02',
        modelLabel: 'Mock Eval Model',
        stopReason: 'stop',
        content: 'Independent reply',
      },
    ];

    const turns = groupDialogueTurns(forkedMessages);
    expect(turns.map((t) => t.kind)).toEqual(['user', 'assistant_turn', 'synthetic', 'assistant_turn']);
    const firstTurn = turns[1];
    expect(firstTurn.kind).toBe('assistant_turn');
    if (firstTurn.kind === 'assistant_turn') {
      expect(firstTurn.steps.map((s) => s.id)).toEqual(['f_a1', 'f_a2', 'f_synth', 'f_a3']);
    }
  });

  it('omits mid-tree step Fork rows while exposing completed Step 1 and blocking UNKNOWN Step 2 in ForkSessionDialog', () => {
    const messages: Message[] = [
      {
        id: 'a_unk_1',
        renderKey: 'assistant:run_unk:1',
        sessionId: 'ses_w3',
        role: 'assistant',
        stepNumber: 1,
        seq: 1,
        runId: 'run_unk',
        timestamp: '12:00',
        modelLabel: 'Mock Eval Model',
        stopReason: 'toolUse',
        content: '',
        actions: [
          {
            id: 'act_ok',
            toolName: 'bash',
            category: 'side_effect',
            state: 'ACCEPTED',
            title: 'bash · echo ok',
            argsSummary: 'echo ok',
            argsJson: { command: 'echo ok' },
            execMeta: { tool: 'bash', command: 'echo ok', status: 'exited', exitCode: 0 },
          },
        ],
      },
      {
        id: 'a_unk_2',
        renderKey: 'assistant:run_unk:2',
        sessionId: 'ses_w3',
        role: 'assistant',
        stepNumber: 2,
        seq: 2,
        runId: 'run_unk',
        timestamp: '12:00',
        modelLabel: 'Mock Eval Model',
        stopReason: 'toolUse',
        content: '',
        actions: [
          {
            id: 'act_unk',
            toolName: 'bash',
            category: 'side_effect',
            state: 'UNKNOWN',
            title: 'bash · deploy',
            argsSummary: 'deploy',
            argsJson: { command: 'deploy' },
          },
        ],
      },
      {
        id: 'a_unk_3',
        renderKey: 'assistant:run_unk:3',
        sessionId: 'ses_w3',
        role: 'assistant',
        stepNumber: 3,
        seq: 3,
        runId: 'run_unk',
        timestamp: '12:01',
        modelLabel: 'Mock Eval Model',
        stopReason: 'stop',
        content: 'Waiting for verification.',
      },
    ];

    act(() => {
      root.render(
        <WorkbenchStateContext.Provider value={makeWorkbench({ activeMessages: messages })}>
          <DialogueView />
        </WorkbenchStateContext.Provider>
      );
    });

    const processToggle = container.querySelector('[data-testid="turn-process-toggle"]');
    expect(processToggle?.textContent).toBe('已执行 2 项操作');
    expect(
      [...container.querySelectorAll('button')].some(
        (b) => b.textContent?.includes('从第 1 步 Fork') || b.textContent?.includes('从第 2 步 Fork')
      )
    ).toBe(false);
    expect(container.querySelector('[data-assistant-footer="true"] button')).toBeNull();

    const { candidates, filteredCount } = buildForkCandidates(messages);
    expect(candidates.map((c) => [c.message.id, c.stepTag])).toEqual([['a_unk_1', '第 1 步']]);
    expect(filteredCount).toBe(2);
  });

  it('preserves step 1 disclosure state across single-to-multi-step live transition and auto-collapses ThinkingBlock when streaming ends', () => {
    const step1: Message = {
      id: 'a_live_1',
      renderKey: 'assistant:run_live:1',
      sessionId: 'ses_w3',
      role: 'assistant',
      stepNumber: 1,
      seq: 1,
      runId: 'run_live',
      timestamp: '12:00',
      modelLabel: 'Mock Eval Model',
      stopReason: 'toolUse',
      content: '',
      actions: [
        {
          id: 'act_live_1',
          toolName: 'bash',
          category: 'side_effect',
          state: 'ACCEPTED',
          title: 'bash · echo hi',
          argsSummary: 'echo hi',
          argsJson: { command: 'echo hi' },
          execMeta: { tool: 'bash', command: 'echo hi', status: 'exited', exitCode: 0, output: 'hi\n' },
        },
      ],
    };

    act(() => {
      root.render(
        <WorkbenchStateContext.Provider value={makeWorkbench({ activeMessages: [step1], isRunActive: true })}>
          <DialogueView />
        </WorkbenchStateContext.Provider>
      );
    });

    const toggle1 = container.querySelector('[data-action-id="act_live_1"] button[aria-expanded]') as HTMLButtonElement;
    act(() => {
      toggle1.click();
    });
    expect(toggle1.getAttribute('aria-expanded')).toBe('true');

    const step2: Message = {
      id: 'draft:run_live:2',
      renderKey: 'assistant:run_live:2',
      sessionId: 'ses_w3',
      role: 'assistant',
      stepNumber: 2,
      runId: 'run_live',
      timestamp: '生成中',
      modelLabel: 'Mock Eval Model',
      isStreaming: true,
      content: 'Summarizing...',
    };

    act(() => {
      root.render(
        <WorkbenchStateContext.Provider
          value={makeWorkbench({ activeMessages: [step1, step2], isRunActive: true })}
        >
          <DialogueView />
        </WorkbenchStateContext.Provider>
      );
    });

    const streamingToggle = container.querySelector('[data-testid="turn-process-toggle"]');
    expect(streamingToggle).toBeTruthy();
    expect(streamingToggle?.textContent).toBe('正在执行 · 1 项操作');
    const toggle1After = container.querySelector(
      '[data-action-id="act_live_1"] button[aria-expanded]'
    ) as HTMLButtonElement;
    expect(toggle1After.getAttribute('aria-expanded')).toBe('true');

    act(() => {
      root.render(<ThinkingBlock content="Streaming thought" isStreaming />);
    });
    expect(container.querySelector('button[aria-expanded]')?.getAttribute('aria-expanded')).toBe('true');

    act(() => {
      root.render(<ThinkingBlock content="Streaming thought" isStreaming={false} durationSec={0.8} />);
    });
    expect(container.querySelector('button[aria-expanded]')?.getAttribute('aria-expanded')).toBe('false');
  });

  it('converges running background task overlay to terminal state when later steps report failure', async () => {
    readTaskOutputMock.mockResolvedValueOnce({
      task_id: 'tsk_conv',
      status: 'running',
      output: 'booting\n',
      offset: 0,
      next_offset: 8,
      total_bytes: 8,
      eof: false,
      truncated: false,
    });

    const runningAction: ActionItem = {
      id: 'act_conv',
      toolName: 'bash',
      category: 'side_effect',
      state: 'ACCEPTED',
      title: 'bash · run worker',
      argsSummary: 'run worker',
      argsJson: { command: 'run worker' },
      execMeta: {
        tool: 'bash',
        command: 'run worker',
        taskId: 'tsk_conv',
        status: 'running',
        backgrounded: true,
        output: '',
        nextOffset: 0,
      },
    };
    const ctx = makeWorkbench();
    act(() => {
      root.render(
        <WorkbenchStateContext.Provider value={ctx}>
          <ActionSlotDispatcher action={runningAction} session={ctx.activeSession} />
        </WorkbenchStateContext.Provider>
      );
    });

    const refreshBtn = [...container.querySelectorAll('button')].find((b) =>
      b.textContent?.includes('刷新输出')
    )!;
    await act(async () => {
      refreshBtn.click();
    });
    expect(container.querySelector('[data-testid="exec-output-pre"]')?.textContent).toBe('booting\n');
    expect([...container.querySelectorAll('button')].some((b) => b.textContent?.includes('停止任务'))).toBe(true);

    const convergedAction: ActionItem = {
      ...runningAction,
      execMeta: {
        ...runningAction.execMeta!,
        status: 'failed',
        exitCode: 1,
        durationMs: 1800,
        errorMessage: 'process exited with code 1',
        totalBytes: 8,
      },
    };
    act(() => {
      root.render(
        <WorkbenchStateContext.Provider value={ctx}>
          <ActionSlotDispatcher action={convergedAction} session={ctx.activeSession} />
        </WorkbenchStateContext.Provider>
      );
    });

    expect(container.textContent).toContain('退出码 1');
    expect([...container.querySelectorAll('button')].some((b) => b.textContent?.includes('停止任务'))).toBe(false);
    expect(container.querySelector('input[aria-label="向任务写入标准输入"]')).toBeNull();
    expect(container.querySelector('[data-testid="exec-output-pre"]')?.textContent).toBe('booting\n');

    expect(
      deriveFallbackExecMeta({
        id: 'act_fb',
        toolName: 'bash',
        category: 'side_effect',
        state: 'ACCEPTED',
        title: 'bash',
        argsSummary: '',
        argsJson: {},
        targetPath: 'bash:daemon:npm run dev',
      }).command
    ).toBe('npm run dev');
  });

  it('prevents query keyword hijacking on disabled search, classifies malformed upstream responses, deduplicates redirects, and disables private/local web links', () => {
    expect(
      classifyWebError(
        'capability_unavailable',
        'web search is not enabled in this runtime; cannot search web:search:fix HTTP 429 timeout ssrf'
      )
    ).toEqual({ errorKind: 'capability_unavailable' });

    expect(
      classifyWebError(
        'search_failed',
        'web search failed for "q": invalid upstream search response: unexpected EOF'
      )
    ).toEqual({ errorKind: 'upstream_error' });

    const dedupRead = buildWebReadMeta(
      { path: 'https://example.com' },
      {
        id: 'a_dedup',
        session_id: 'ses_w3',
        run_id: 'run_w3',
        step_no: 1,
        state: 'ACCEPTED',
        result_metadata: { url: 'https://example.com', final_url: 'https://example.com/' },
      },
      { headers: {}, body: 'hello', hasSeparator: true },
      '',
      'ACCEPTED',
      false
    );
    expect(dedupRead.finalUrl).toBeUndefined();

    const midFlightSearch = buildWebSearchMeta(
      { query: 'golang' },
      undefined,
      { headers: {}, body: '', hasSeparator: false },
      '',
      'ACCEPTED',
      false
    );
    expect(midFlightSearch.hits).toBeUndefined();
    expect(midFlightSearch.resultCount).toBeUndefined();

    expect(sanitizeClickableWebUrl('https://docs.example.com/guide')).toBe('https://docs.example.com/guide');
    expect(sanitizeClickableWebUrl('http://localhost:8080/api')).toBeNull();
    expect(sanitizeClickableWebUrl('http://127.0.0.1:9000/status')).toBeNull();
    expect(sanitizeClickableWebUrl('http://192.168.1.10/admin')).toBeNull();
    expect(sanitizeClickableWebUrl('http://169.254.169.254/latest/meta-data')).toBeNull();
    expect(sanitizeClickableWebUrl('http://[::1]:8080/')).toBeNull();
    expect(sanitizeClickableWebUrl('http://[::ffff:127.0.0.1]/')).toBeNull();

    const runningRead: ActionItem = {
      id: 'act_web_run',
      toolName: 'read',
      category: 'read_only',
      state: 'running',
      title: 'read · http://127.0.0.1:8080/secret',
      argsSummary: 'http://127.0.0.1:8080/secret',
      argsJson: { path: 'http://127.0.0.1:8080/secret' },
      webMeta: { kind: 'web_read', url: 'http://127.0.0.1:8080/secret', domain: '127.0.0.1' },
    };
    const disabledRead: ActionItem = {
      id: 'act_web_dis',
      toolName: 'read',
      category: 'read_only',
      state: 'ACCEPTED',
      isError: true,
      title: 'read · https://example.com/docs',
      argsSummary: 'https://example.com/docs',
      argsJson: { path: 'https://example.com/docs' },
      webMeta: {
        kind: 'web_read',
        url: 'https://example.com/docs',
        domain: 'example.com',
        errorCode: 'capability_unavailable',
        errorKind: 'capability_unavailable',
        errorMessage: 'web read is not enabled in this runtime; cannot read web:https://example.com/docs',
      },
    };
    const localHitSearch: ActionItem = {
      id: 'act_local_hit',
      toolName: 'search',
      category: 'read_only',
      state: 'ACCEPTED',
      title: 'search · internal',
      argsSummary: 'internal',
      argsJson: { query: 'internal' },
      webMeta: {
        kind: 'search',
        query: 'internal',
        hits: [
          { title: 'Local Admin', url: 'http://127.0.0.1:8080/admin', domain: '127.0.0.1' },
          { title: 'Public Docs', url: 'https://go.dev/doc/', domain: 'go.dev' },
        ],
      },
    };

    const ctx = makeWorkbench();
    act(() => {
      root.render(
        <WorkbenchStateContext.Provider value={ctx}>
          <TurnActionsList
            actions={[runningRead, disabledRead, localHitSearch]}
            session={ctx.activeSession}
          />
        </WorkbenchStateContext.Provider>
      );
    });

    for (const id of ['act_web_run', 'act_web_dis', 'act_local_hit']) {
      const node = container.querySelector(`[data-action-id="${id}"]`)!;
      act(() => {
        (node.querySelector('button[aria-expanded]') as HTMLButtonElement).click();
      });
    }

    expect(container.querySelectorAll('[data-action-id="act_web_run"] a[href]')).toHaveLength(0);
    expect(container.querySelectorAll('[data-action-id="act_web_dis"] a[href]')).toHaveLength(0);
    const hitLinks = container.querySelectorAll('[data-action-id="act_local_hit"] a[href]');
    expect(hitLinks).toHaveLength(1);
    expect(hitLinks[0].getAttribute('href')).toBe('https://go.dev/doc/');
    expect(container.querySelector('[data-action-id="act_local_hit"]')?.textContent).toContain('Local Admin');
  });
});
