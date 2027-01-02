// @vitest-environment happy-dom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ApiClient } from '../../api/client';
import type { EriEvent, EventState } from '../../api/sync';
import type * as DTO from '../../api/types';
import {
  WorkbenchStateContext,
  type ActionItem,
  type Message,
  type Session,
  type WorkbenchStateContextValue,
} from '../../types/eri';
import { WorkbenchController } from '../workbench/controller';
import { UnknownActionCard } from './ActionBlocks';
import { DialogueView } from './DialogueView';

const makeSession = (overrides: Partial<Session> = {}): Session => ({
  id: 'ses_w4a', projectId: '', title: 'Wave 4A Session', updatedAt: '14:00',
  modelId: 'openai/gpt-5', status: 'idle', bindingMode: 'unbound_chat', localDir: null, activeRunId: '',
  ...overrides,
});

function makeWorkbench(overrides: Partial<WorkbenchStateContextValue> = {}): WorkbenchStateContextValue {
  const session = overrides.activeSession ?? makeSession();
  const messages = overrides.activeMessages ?? [];
  return {
    theme: 'light', setTheme: vi.fn(), toggleTheme: vi.fn(),
    models: [
      { id: 'openai/gpt-5', label: 'GPT-5', provider: 'openai', wireProtocol: 'OpenAI Responses', contextWindow: '200K' },
      { id: 'google/gemini-2.5-pro', label: 'Gemini 2.5 Pro', provider: 'google', wireProtocol: 'Google Gemini', contextWindow: '1M' },
    ],
    projects: [], sessions: [session], activeSessionId: session.id, activeSession: session,
    selectSession: vi.fn(), setSessionModel: vi.fn(), inboxPausedBySession: {}, toggleSessionPause: vi.fn(),
    messagesBySession: { [session.id]: messages }, activeMessages: messages,
    isRunActive: false, isRunPaused: false, runStateBySession: { [session.id]: 'idle' },
    queuedSteers: [], cancelQueuedSteer: vi.fn(), flushQueuedSteerNow: vi.fn(),
    abortActiveRun: vi.fn(), resumeActiveRun: vi.fn(), sendUserMessage: vi.fn(async () => true),
    contextActionBusy: null, compactSession: vi.fn(async () => ({ compacted: true })),
    handoffSession: vi.fn(async () => null), forkSessionFromStep: vi.fn(async () => null),
    forkSessionAtMessage: vi.fn(async () => makeSession({ id: 'ses_forked' })),
    packs: [], enabledPacks: { coding: true, inspector: false, automation: false },
    togglePack: vi.fn(), applyPackPreset: vi.fn(), sidebarPrefs: [],
    setSidebarViewVisible: vi.fn(), moveSidebarView: vi.fn(), rightSidebarCollapsed: true,
    setRightSidebarCollapsed: vi.fn(), activeSidebarTabId: null, setActiveSidebarTabId: vi.fn(),
    focusedDiffActionId: null, focusedFilePath: null, inspectActionInFiles: vi.fn(),
    activeStageMode: 'dialogue', setActiveStageMode: vi.fn(),
    runtimeCapabilities: { version: '0.4.0', webui_embedded: false, modules: ['core', 'pkg/modules/context', 'pkg/modules/telemetry'], packs: [] },
    runtimeConnected: true, settingsOpen: false, settingsInitialTab: 'models',
    openSettings: vi.fn(), closeSettings: vi.fn(), toastMessage: null, notify: vi.fn(),
    ...overrides,
  };
}

function setTextarea(el: HTMLTextAreaElement, value: string) {
  Object.getOwnPropertyDescriptor(window.HTMLTextAreaElement.prototype, 'value')?.set?.call(el, value);
  el.dispatchEvent(new Event('input', { bubbles: true }));
}

const pressKey = (el: HTMLElement, key: string) =>
  el.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true }));

describe('Wave 4A UNKNOWN read-only card, slash commands, fork dialog & context_exhausted', () => {
  let container: HTMLDivElement;
  let root: Root;

  const renderDialogue = (overrides: Partial<WorkbenchStateContextValue> = {}) =>
    act(() => {
      root.render(
        <WorkbenchStateContext.Provider value={makeWorkbench(overrides)}>
          <DialogueView />
        </WorkbenchStateContext.Provider>
      );
    });

  beforeEach(() => {
    (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
    container = document.createElement('div');
    document.body.appendChild(container);
    root = createRoot(container);
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
  });

  it('renders clean read-only UNKNOWN card without manual confirm buttons or stale Slice 2 copy', () => {
    const action: ActionItem = {
      id: 'act_unk_1', toolName: 'bash', category: 'side_effect', state: 'UNKNOWN',
      title: 'bash · rm -rf tmp', argsSummary: 'rm -rf tmp',
      argsJson: { command: 'echo crash-interrupted-command --flag=1' },
      recoveryHint: 'run interrupted by unexpected process termination before completion',
    };
    act(() => root.render(<UnknownActionCard action={action} theme="light" />));

    const text = container.textContent ?? '';
    expect(text).toContain('执行期间进程意外中断，系统未自动重跑，可直接继续对话让模型检查现状');
    expect(text).toContain('echo crash-interrupted-command --flag=1');
    expect(text).not.toMatch(/Slice 2|核对接口|不伪造本地状态|已核对正常|标记完成|放弃跳过/);

    const buttons = [...container.querySelectorAll('button')];
    expect(buttons).toHaveLength(1);
    act(() => buttons[0].click());
    expect(container.querySelector('pre')?.textContent).toContain('crash-interrupted-command');
  });

  it('opens slash menu only at input start, autocompletes on Tab, executes on Enter, and preserves/restores draft on guard or failure', async () => {
    const compactSession = vi.fn().mockResolvedValueOnce(null).mockResolvedValueOnce({ compacted: true });
    const handoffSession = vi.fn(async () => makeSession({ id: 'ses_next' }));
    const sendUserMessage = vi.fn(async () => true);
    renderDialogue({ compactSession, handoffSession, sendUserMessage });

    const textarea = container.querySelector('textarea') as HTMLTextAreaElement;
    act(() => setTextarea(textarea, '帮我检查根目录 /'));
    expect(container.querySelector('[data-testid="slash-command-menu"]')).toBeNull();
    act(() => setTextarea(textarea, '看看路由 /ha'));
    expect(container.querySelector('[data-testid="slash-command-menu"]')).toBeNull();

    act(() => setTextarea(textarea, '/'));
    expect([...container.querySelectorAll('[data-slash-command]')].map((el) => el.getAttribute('data-slash-command'))).toEqual(['compact', 'handoff', 'fork']);
    expect(container.textContent).not.toMatch(/\/memory|\/skills/);

    act(() => pressKey(textarea, 'ArrowDown'));
    expect(container.querySelector('[data-slash-command="handoff"]')?.getAttribute('aria-selected')).toBe('true');

    act(() => pressKey(textarea, 'Escape'));
    expect(container.querySelector('[data-testid="slash-command-menu"]')).toBeNull();

    act(() => setTextarea(textarea, '/ha'));
    expect([...container.querySelectorAll('[data-slash-command]')].map((el) => el.getAttribute('data-slash-command'))).toEqual(['handoff']);

    await act(async () => { pressKey(textarea, 'Tab'); await Promise.resolve(); });
    expect(handoffSession).not.toHaveBeenCalled();
    expect(textarea.value).toBe('/handoff ');

    act(() => setTextarea(textarea, '/handoff 保留迁移约束'));
    await act(async () => { pressKey(textarea, 'Enter'); await Promise.resolve(); });
    expect(handoffSession).toHaveBeenCalledWith({ instructions: '保留迁移约束' });
    expect(textarea.value).toBe('');

    act(() => setTextarea(textarea, '/compact 保留核心约束'));
    await act(async () => { pressKey(textarea, 'Enter'); await Promise.resolve(); });
    expect(compactSession).toHaveBeenCalledWith('保留核心约束');
    expect(textarea.value).toBe('/compact 保留核心约束');

    renderDialogue({ isRunActive: true, compactSession, handoffSession, sendUserMessage });
    await act(async () => { pressKey(textarea, 'Enter'); await Promise.resolve(); });
    expect(compactSession).toHaveBeenCalledTimes(1);
    expect(textarea.value).toBe('/compact 保留核心约束');
    expect(sendUserMessage).not.toHaveBeenCalled();
  });

  it('filters UNKNOWN steps in /fork & inline hover Fork, allows aborted partial tool_use, and distinguishes handoff vs forked-from-handoff origin', async () => {
    const forkSessionAtMessage = vi.fn(async () => makeSession({ id: 'ses_child' }));
    const selectSession = vi.fn();
    const messages: Message[] = [
      { id: 'm_handoff', sessionId: 'ses_w4a', role: 'user', stepNumber: 0, seq: 1, timestamp: '14:00', synthetic: true, syntheticSource: 'handoff', content: 'Handoff summary' },
      { id: 'm_u0', sessionId: 'ses_w4a', role: 'user', stepNumber: 0, seq: 2, timestamp: '14:00', content: '## 阶段一\n\n> 先看 **构建配置** 与 `vite.config.ts`，参考 [设计规范](https://example.com/spec)', forkTarget: { up_to_seq: 2 } },
      {
        id: 'm_aborted', sessionId: 'ses_w4a', role: 'assistant', stepNumber: 1, seq: 3, runId: 'run_0', timestamp: '14:00', stopReason: 'aborted', content: '',
        forkTarget: { run_id: 'run_0', step_no: 1 },
        actions: [{ id: 'm_aborted:tool:0', toolName: 'read', category: 'read_only', state: 'running', title: 'read · a.go', argsSummary: 'a.go', argsJson: { path: 'a.go' } }],
      },
      { id: 'm_u1', sessionId: 'ses_w4a', role: 'user', stepNumber: 0, seq: 11, timestamp: '14:01', content: '检查构建配置', forkTarget: { up_to_seq: 11 } },
      { id: 'm_a1', sessionId: 'ses_w4a', role: 'assistant', stepNumber: 1, seq: 12, runId: 'run_1', timestamp: '14:01', content: '已完成构建检查。', forkTarget: { run_id: 'run_1', step_no: 1 } },
      {
        id: 'm_a2_unk', sessionId: 'ses_w4a', role: 'assistant', stepNumber: 2, seq: 15, runId: 'run_1', timestamp: '14:02', content: '',
        actions: [{ id: 'act_unk', toolName: 'bash', category: 'side_effect', state: 'UNKNOWN', title: 'bash · deploy', argsSummary: 'deploy', argsJson: { command: 'deploy' } }],
      },
      { id: 'm_u2_after_unk', sessionId: 'ses_w4a', role: 'user', stepNumber: 0, seq: 16, timestamp: '14:03', content: '继续检查现场', forkTarget: { up_to_seq: 16 } },
    ];
    const forkedFromHandoff = makeSession({ parentSessionId: 'ses_B', forkedUpToSeq: 6 });
    renderDialogue({
      activeSession: forkedFromHandoff,
      sessions: [
        forkedFromHandoff,
        makeSession({ id: 'ses_B', title: '交接会话 B' }),
        makeSession({ id: 'ses_A', title: '最早会话 A' }),
      ],
      activeMessages: messages,
      forkSessionAtMessage,
      selectSession,
    });

    expect(container.textContent).toContain('Fork 自');
    expect(container.textContent).toContain('交接会话 B');
    expect(container.textContent).not.toContain('交接自');

    // Hover Fork buttons must be hidden on post-UNKNOWN messages while preserved before UNKNOWN.
    const userArticles = [...container.querySelectorAll('article')].filter((el) => el.textContent?.includes('继续检查现场'));
    expect(userArticles[0]?.textContent).not.toContain('从此处 Fork');
    const preUnkArticles = [...container.querySelectorAll('article')].filter((el) => el.textContent?.includes('检查构建配置'));
    expect(preUnkArticles[0]?.textContent).toContain('从此处 Fork');

    // Cross-tab SSE handoff session (parentSessionId + handoff first msg, no forkedUpToSeq) shows 交接自.
    const sseHandoffChild = makeSession({ parentSessionId: 'ses_B' });
    renderDialogue({
      activeSession: sseHandoffChild,
      sessions: [sseHandoffChild, makeSession({ id: 'ses_B', title: '交接会话 B' })],
      activeMessages: messages,
      forkSessionAtMessage,
    });
    expect(container.textContent).toContain('交接自');
    expect(container.querySelectorAll('[data-synthetic-source="handoff"]')).toHaveLength(1);

    const textarea = container.querySelector('textarea') as HTMLTextAreaElement;
    act(() => setTextarea(textarea, '/fork'));
    await act(async () => { pressKey(textarea, 'Enter'); await Promise.resolve(); });

    const dialog = document.querySelector('[data-testid="fork-session-dialog"]');
    expect(dialog).not.toBeNull();
    expect([...dialog!.querySelectorAll('[data-fork-candidate-id]')].map((el) => el.getAttribute('data-fork-candidate-id'))).toEqual(['m_u0', 'm_aborted', 'm_u1', 'm_a1']);
    expect(dialog!.textContent).toContain('已自动过滤 2 个未完成或含中断（UNKNOWN）动作的不可分叉步骤');
    const u0RowText = dialog!.querySelector('[data-fork-candidate-id="m_u0"]')?.textContent ?? '';
    const u1RowText = dialog!.querySelector('[data-fork-candidate-id="m_u1"]')?.textContent ?? '';
    expect(u0RowText).toContain('第 1 轮');
    expect(u0RowText).not.toContain('#2');
    expect(u0RowText).toContain('阶段一 先看 构建配置 与 vite.config.ts，参考 设计规范');
    expect(u0RowText).not.toMatch(/##|\*\*|`|https:\/\/example\.com/);
    expect(u1RowText).toContain('第 2 轮');
    expect(u1RowText).not.toContain('#11');

    await act(async () => {
      (dialog!.querySelector('[data-fork-candidate-id="m_a1"]') as HTMLButtonElement).click();
      await Promise.resolve();
    });
    expect(forkSessionAtMessage).toHaveBeenCalledWith(expect.objectContaining({ id: 'm_a1' }));
    expect(document.querySelector('[data-testid="fork-session-dialog"]')).toBeNull();
  });

  it('renders context_exhausted card with handoff, fork, and switch-model rescue actions', async () => {
    const handoffSession = vi.fn(async () => null);
    const openSettings = vi.fn();
    renderDialogue({
      models: [{ id: 'openai/gpt-5', label: 'GPT-5', provider: 'openai', wireProtocol: 'OpenAI Responses', contextWindow: '200K' }],
      activeSession: makeSession({
        latestRunStatus: 'failed',
        latestRunErrorMessage: 'context_exhausted: compacted context still exceeds hard model input limit',
      }),
      activeMessages: [{ id: 'm_u1', sessionId: 'ses_w4a', role: 'user', stepNumber: 0, seq: 1, timestamp: '14:00', content: '分析超长日志', forkTarget: { up_to_seq: 1 } }],
      handoffSession,
      openSettings,
    });

    const card = container.querySelector('[data-testid="context-exhausted-card"]');
    expect(card?.textContent).toContain('上下文窗口已达上限');
    const buttons = [...card!.querySelectorAll('button')];
    expect(buttons).toHaveLength(3);

    await act(async () => { buttons[0].click(); await Promise.resolve(); });
    expect(handoffSession).toHaveBeenCalledTimes(1);

    await act(async () => { buttons[1].click(); await Promise.resolve(); });
    expect(document.querySelector('[data-testid="fork-session-dialog"]')).not.toBeNull();
    await act(async () => { (document.querySelector('[aria-label="关闭分叉选择弹窗"]') as HTMLButtonElement).click(); });

    await act(async () => { buttons[2].click(); await Promise.resolve(); });
    expect(openSettings).toHaveBeenCalledWith('models');

    // Bare context_exhausted shows card; subsequent aborted run clears it even if old message had error.
    renderDialogue({
      activeSession: makeSession({ latestRunStatus: 'failed', latestRunErrorMessage: 'context_exhausted' }),
      activeMessages: [{ id: 'm_old', sessionId: 'ses_w4a', role: 'assistant', stepNumber: 1, seq: 1, timestamp: '14:00', content: '', errorMessage: 'context_exhausted: old' }],
    });
    expect(container.querySelector('[data-testid="context-exhausted-card"]')).not.toBeNull();

    renderDialogue({
      activeSession: makeSession({ latestRunStatus: 'aborted', latestRunErrorMessage: '' }),
      activeMessages: [{ id: 'm_old', sessionId: 'ses_w4a', role: 'assistant', stepNumber: 1, seq: 1, timestamp: '14:00', content: '', errorMessage: 'context_exhausted: old' }],
    });
    expect(container.querySelector('[data-testid="context-exhausted-card"]')).toBeNull();
  });

  it('wires compactSession, handoffSession (incl. background navigation guard), fractional-sec run ordering, and fork-of-handoff metadata in WorkbenchController', async () => {
    const notices: string[] = [];
    let emitEvent!: (state: EventState, event: EriEvent) => void;
    let currentState!: EventState;
    let resolveBgHandoff!: (v: DTO.HandoffSessionResponse) => void;

    const srcSession: DTO.Session = {
      id: 'ses_1', project_id: '', parent_session_id: '', forked_up_to_seq: 0, title: '源会话',
      active_model: 'openai/gpt-5', thinking_level: '', paused: false, archived_at: null, version: 1,
      metadata: {}, created_at: '2026-12-24T10:00:00Z', updated_at: '2026-12-24T10:00:00Z',
    };
    const nextSession: DTO.Session = {
      ...srcSession, id: 'ses_2', parent_session_id: 'ses_1',
      metadata: { handoff_parent_session_id: 'ses_1', handoff_up_to_seq: 2 }, updated_at: '2026-12-24T10:05:00Z',
    };
    const forkedChildOfHandoff: DTO.Session = {
      ...nextSession, id: 'ses_3', parent_session_id: 'ses_2', forked_up_to_seq: 4,
      metadata: { handoff_parent_session_id: 'ses_1', handoff_up_to_seq: 2 }, updated_at: '2026-12-24T10:06:00Z',
    };
    const bgHandoffChild: DTO.Session = {
      ...nextSession, id: 'ses_4', parent_session_id: 'ses_2',
      metadata: { handoff_parent_session_id: 'ses_2', handoff_up_to_seq: 3 }, updated_at: '2026-12-24T10:07:00Z',
    };
    const handoffFirstMsg: DTO.Message = {
      id: 'msg_handoff_1', session_id: 'ses_2', seq: 1, step_no: 0, role: 'user',
      content: [{ type: 'text', text: '## Current Goal\nContinue work' }],
      usage: null, cost: { status: 'unknown', cost_usd: null },
      metadata: { synthetic: true, source: 'handoff', parent_session_id: 'ses_1' }, created_at: '2026-12-24T10:05:00Z',
    };
    const client = {
      compactSession: vi.fn()
        .mockResolvedValueOnce({ compacted: false, reason: 'nothing_to_compact' })
        .mockResolvedValueOnce({ compacted: true, before_tokens: 12000, after_tokens: 3000 }),
      handoffSession: vi.fn()
        .mockResolvedValueOnce({ session: nextSession, handoff_summary: '## Current Goal' })
        .mockImplementationOnce(() => new Promise<DTO.HandoffSessionResponse>((r) => { resolveBgHandoff = r; })),
      listMessages: vi.fn(async (sid: string) => ({ items: sid === 'ses_2' ? [handoffFirstMsg] : [], next_marker: '', has_more: false })),
      listRuns: vi.fn(async () => ({ items: [], next_marker: '', has_more: false })),
      listActions: vi.fn(async () => ({ run_id: '', actions: [] })),
    } as unknown as ApiClient;

    const controller = new WorkbenchController({
      client,
      onNotify: (msg) => notices.push(msg),
      subscribeEvents: ({ onSnapshot, onChange }) => {
        emitEvent = onChange;
        currentState = {
          cursor: { instance_id: 'inst_1', seq: 1 },
          sessions: new Map([['ses_1', srcSession], ['ses_3', forkedChildOfHandoff]]),
          runs: new Map([
            ['run_old_1', { id: 'run_old_1', session_id: 'ses_1', status: 'failed', current_step: 1, error_message: 'context_exhausted: old', created_at: '2026-12-24T10:00:00.5Z' }],
            ['run_newer_2', { id: 'run_newer_2', session_id: 'ses_1', status: 'completed', current_step: 1, error_message: '', created_at: '2026-12-24T10:00:00.51Z' }],
          ]),
          actions: new Map(), inboxCoverage: 'unknown', inbox: new Map(), messages: new Map(), drafts: new Map(), committedSteps: new Set(),
        };
        onSnapshot(currentState, {
          capabilities: { version: '0.4.0', webui_embedded: false, modules: ['core', 'pkg/modules/context'], packs: [] },
          models: { favorites: [], providers: [] }, projects: [], projectWorkspaces: {}, sessionWorkspaces: {},
          sessions: [srcSession, forkedChildOfHandoff], messages: [], runs: [], actions: [], inbox: [],
          loadedSessionId: 'ses_1', checkedInboxIds: [], selectionEpochAtStart: 0, projectEpochAtStart: 0, workspaceEpochAtStart: 0,
        } as unknown as Parameters<typeof onSnapshot>[1]);
        return () => {};
      },
    });
    controller.start();

    expect(controller.getSnapshot().activeSession.latestRunStatus).toBe('completed');
    const ses3 = controller.getSnapshot().sessions.find((s) => s.id === 'ses_3');
    expect(ses3?.parentSessionId).toBe('ses_2');
    expect(ses3?.handoffParentSessionId).toBeUndefined();

    const nextRuns = new Map(currentState.runs);
    nextRuns.set('run_exhausted', { id: 'run_exhausted', session_id: 'ses_1', status: 'failed', current_step: 1, error_message: 'context_exhausted: compaction failed 2 consecutive times' });
    currentState = { ...currentState, runs: nextRuns };
    emitEvent(currentState, {
      instance_id: 'inst_1', seq: 2, timestamp: '2026-12-24T10:02:00Z',
      session_id: 'ses_1', run_id: 'run_exhausted', type: 'run.finished',
      data: {
        run_id: 'run_exhausted', session_id: 'ses_1', status: 'failed', current_step: 1, epoch: 1,
        error_message: 'context_exhausted: compaction failed 2 consecutive times',
        usage_total: {
          tokens: { uncached_input_tokens: 0, cache_read_tokens: 0, cache_write_tokens: 0, output_tokens: 0, reasoning_tokens: 0 },
          cost: { status: 'unknown', cost_usd: null }, known_cost_usd: 0, unknown_cost_count: 0,
          main_cache_read_tokens: 0, main_cache_input_tokens: 0, main_cache_hit_rate: null, call_count: 0,
        },
      },
    });
    expect(controller.getSnapshot().activeSession.latestRunStatus).toBe('failed');

    await controller.compactSession();
    expect(notices.at(-1)).toBe('当前会话暂无可压缩的历史上下文');
    await controller.compactSession('focus on API');
    expect(notices.at(-1)).toContain('已完成上下文压缩');

    const switched = await controller.handoffSession();
    expect(switched?.id).toBe('ses_2');
    expect(controller.getSnapshot().activeSessionId).toBe('ses_2');
    expect(controller.getSnapshot().activeSession.handoffParentSessionId).toBe('ses_1');
    expect(controller.getSnapshot().activeMessages[0]).toMatchObject({ id: 'msg_handoff_1', synthetic: true, syntheticSource: 'handoff' });

    // Switching to draft while a slow handoff is in flight must not hijack active screen.
    const bgPromise = controller.handoffSession();
    controller.startDraftSession('');
    resolveBgHandoff({ session: bgHandoffChild, handoff_summary: 'bg' });
    await bgPromise;
    expect(controller.getSnapshot().activeSessionId).toBe('');
    expect(controller.getSnapshot().sessions.some((s) => s.id === 'ses_4')).toBe(true);
    expect(notices.at(-1)).toContain('已添加到左侧列表');
  });
});
