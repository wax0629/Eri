import { describe, expect, it, vi } from 'vitest';
import { renderToStaticMarkup } from 'react-dom/server';
import {
  WorkbenchStateContext,
  type ActionItem,
  type Message,
  type Session,
  type WorkbenchStateContextValue,
} from '../../types/eri';
import { GenericActionCard } from '../dialogue/ActionBlocks';
import { ComposerBar, buildCatalogProviderGroups } from '../dialogue/ComposerBar';
import { DialogueView } from '../dialogue/DialogueView';
import { LeftNav } from '../LeftNav';
import { TopBar } from '../TopBar';
import { buildDialogueMessages } from './adapters';
import { EMPTY_DRAFT_SESSION, EMPTY_GROUPED_MODELS } from './defaults';

function makeWorkbench(
  overrides: Partial<WorkbenchStateContextValue> = {}
): WorkbenchStateContextValue {
  const activeSession: Session = overrides.activeSession ?? {
    ...EMPTY_DRAFT_SESSION,
    id: 'ses_1',
    title: '核心会话',
    modelId: 'anthropic/claude-sonnet-4-5',
  };
  return {
    theme: 'light',
    setTheme: vi.fn(),
    toggleTheme: vi.fn(),
    models: [
      {
        id: 'anthropic/claude-sonnet-4-5',
        label: 'Claude Sonnet 4.5',
        provider: 'anthropic',
        wireProtocol: 'Anthropic Messages',
        contextWindow: '200K',
      },
    ],
    groupedModels: EMPTY_GROUPED_MODELS,
    projects: [],
    sessions: activeSession.id ? [activeSession] : [],
    activeSessionId: activeSession.id,
    activeSession,
    draftProjectId: '',
    selectSession: vi.fn(),
    startDraftSession: vi.fn(),
    createProject: vi.fn(),
    renameSession: vi.fn(),
    archiveSession: vi.fn(),
    deleteSession: vi.fn(),
    setSessionModel: vi.fn(),
    inboxPausedBySession: {},
    toggleSessionPause: vi.fn(),
    messagesBySession: {},
    activeMessages: [],
    isRunActive: false,
    isRunPaused: false,
    runStateBySession: {},
    queuedSteers: [],
    cancelQueuedSteer: vi.fn(),
    flushQueuedSteerNow: vi.fn(),
    abortActiveRun: vi.fn(),
    resumeActiveRun: vi.fn(),
    sendUserMessage: vi.fn(),
    forkSessionFromStep: vi.fn(),
    packs: [],
    enabledPacks: { coding: false, inspector: false, automation: false },
    togglePack: vi.fn(),
    applyPackPreset: vi.fn(),
    sidebarPrefs: [],
    setSidebarViewVisible: vi.fn(),
    moveSidebarView: vi.fn(),
    rightSidebarCollapsed: false,
    setRightSidebarCollapsed: vi.fn(),
    activeSidebarTabId: null,
    setActiveSidebarTabId: vi.fn(),
    focusedDiffActionId: null,
    focusedFilePath: null,
    inspectActionInFiles: vi.fn(),
    activeStageMode: 'dialogue',
    setActiveStageMode: vi.fn(),
    settingsOpen: false,
    settingsInitialTab: 'models',
    openSettings: vi.fn(),
    closeSettings: vi.fn(),
    runtimeCapabilities: { version: '0.1.0', webui_embedded: false, modules: ['core'], packs: [] },
    runtimeConnected: true,
    toastMessage: null,
    notify: vi.fn(),
    ...overrides,
  };
}

function renderWithWorkbench(
  overrides: Partial<WorkbenchStateContextValue>,
  node: React.ReactNode
): string {
  return renderToStaticMarkup(
    <WorkbenchStateContext.Provider value={makeWorkbench(overrides)}>
      {node}
    </WorkbenchStateContext.Provider>
  );
}

describe('Core Shell UI invariants', () => {
  it('never renders $0.0000 when cost_usd is null or costStatus is unknown (#5 §3.2 #6)', () => {
    const unknownMsg: Message = {
      id: 'm_unknown',
      sessionId: 'ses_1',
      role: 'assistant',
      stepNumber: 1,
      timestamp: '10:00',
      modelLabel: 'Claude Sonnet 4.5',
      content: '计费未知时绝不伪造零元。',
      metrics: { costUsd: null, costStatus: 'unknown' },
    };
    const unknownHtml = renderWithWorkbench({ activeMessages: [unknownMsg] }, <DialogueView />);
    expect(unknownHtml).toContain('计费未知时绝不伪造零元。');
    expect(unknownHtml).not.toContain('$0.0000');

    const exactMsg: Message = {
      ...unknownMsg,
      id: 'm_exact',
      metrics: { costUsd: 0.0123, costStatus: 'exact' },
    };
    const exactHtml = renderWithWorkbench({ activeMessages: [exactMsg] }, <DialogueView />);
    expect(exactHtml).toContain('$0.0123');
  });

  it('renders UNKNOWN action as read-only 1px warning card with single-line scrollable command and no fake mutation buttons (#7 U4)', () => {
    const unknownAction: ActionItem = {
      id: 'act_unknown',
      toolName: 'bash',
      category: 'side_effect',
      state: 'UNKNOWN',
      title: 'bash · go test ./pkg/core/...',
      targetPath: 'go test ./pkg/core/...',
      argsSummary: 'go test ./pkg/core/...',
      argsJson: { cmd: 'go test -race ./pkg/core/...' },
      recoveryHint: '进程在副作用执行期间中断，不会自动重跑。',
    };
    const html = renderWithWorkbench(
      {},
      <GenericActionCard action={unknownAction} session={makeWorkbench().activeSession} />
    );
    expect(html).toContain('data-action-state="UNKNOWN"');
    expect(html).toContain('border:1px solid var(--status-warning-border)');
    expect(html).toContain('overflow-x-auto whitespace-nowrap font-mono');
    expect(html).toContain('go test -race ./pkg/core/...');
    expect(html).toContain('执行期间进程意外中断，系统未自动重跑，可直接继续对话让模型检查现状');
    expect(html).not.toContain('Slice 2');
    expect(html).not.toContain('已核对正常，标记完成');
    expect(html).not.toContain('放弃并跳过');
  });

  it('renders centered welcome canvas regardless of model setup, shows optional project hint, fork lineage, and 720px stable-gutter geometry', () => {
    const emptyModelsHtml = renderWithWorkbench(
      { models: [], activeSession: EMPTY_DRAFT_SESSION, activeSessionId: '', sessions: [] },
      <DialogueView />
    );
    expect(emptyModelsHtml).toContain('data-empty-state="welcome"');
    expect(emptyModelsHtml).toContain('justify-center');
    expect(emptyModelsHtml).toContain('今天想做点什么？');
    expect(emptyModelsHtml).not.toContain('尚未配置可用模型');
    expect(emptyModelsHtml).not.toContain('>配置模型<');
    expect(emptyModelsHtml).not.toContain('新建会话');
    expect(emptyModelsHtml).toContain('max-w-[720px]');
    expect(emptyModelsHtml).toContain('scrollbar-gutter:stable');

    const readyDraftHtml = renderWithWorkbench(
      {
        projects: [
          {
            id: 'prj_1',
            name: 'Eri Core',
            syncStatus: 'local_only',
            originDevice: '本机',
            defaultLocalDir: null,
          },
        ],
        activeSession: EMPTY_DRAFT_SESSION,
        activeSessionId: '',
        draftProjectId: 'prj_1',
        sessions: [],
      },
      <DialogueView />
    );
    expect(readyDraftHtml).toContain('data-empty-state="welcome"');
    expect(readyDraftHtml).toContain('今天想做点什么？');
    expect(readyDraftHtml).toContain('归属项目 · Eri Core');
    expect(readyDraftHtml).not.toContain('新建会话');

    const parent = { ...EMPTY_DRAFT_SESSION, id: 'ses_parent', title: '原始架构会话' };
    const forked = {
      ...EMPTY_DRAFT_SESSION,
      id: 'ses_child',
      title: '分叉实验',
      parentSessionId: 'ses_parent',
      forkedUpToSeq: 4,
    };
    const forkHtml = renderWithWorkbench(
      { sessions: [forked, parent], activeSession: forked, activeSessionId: forked.id },
      <DialogueView />
    );
    expect(forkHtml).toContain('原始架构会话');
    expect(forkHtml).toContain('消息 #4');
  });

  it('slims TopBar controls: no Pause Queue button, no Packs button, no duplicated session overflow menu, settings icon only when left nav is collapsed', () => {
    const expandedDraftHtml = renderWithWorkbench(
      { activeSession: EMPTY_DRAFT_SESSION, activeSessionId: '', sessions: [] },
      <TopBar
        leftCollapsed={false}
        onToggleLeft={vi.fn()}
        availableSidebarCount={0}
        visibleSidebarCount={0}
      />
    );
    expect(expandedDraftHtml).not.toContain('暂停队列');
    expect(expandedDraftHtml).not.toContain('扩展 Packs');
    expect(expandedDraftHtml).not.toContain('aria-label="当前会话操作"');
    expect(expandedDraftHtml).not.toContain('aria-label="打开工作台设置"');

    const expandedLiveHtml = renderWithWorkbench(
      {},
      <TopBar
        leftCollapsed={false}
        onToggleLeft={vi.fn()}
        availableSidebarCount={0}
        visibleSidebarCount={0}
      />
    );
    expect(expandedLiveHtml).not.toContain('暂停队列');
    expect(expandedLiveHtml).not.toContain('扩展 Packs');
    expect(expandedLiveHtml).not.toContain('aria-label="当前会话操作"');
    expect(expandedLiveHtml).not.toContain('aria-label="打开工作台设置"');

    const collapsedLiveHtml = renderWithWorkbench(
      {},
      <TopBar
        leftCollapsed
        onToggleLeft={vi.fn()}
        availableSidebarCount={0}
        visibleSidebarCount={0}
      />
    );
    expect(collapsedLiveHtml).not.toContain('aria-label="当前会话操作"');
    expect(collapsedLiveHtml).toContain('aria-label="打开工作台设置"');
  });

  it('renders real Abort stop button (no fake Play resume) and event_id-bound floating Steer chips in ComposerBar', () => {
    const html = renderWithWorkbench(
      {
        isRunActive: true,
        isRunPaused: false,
        queuedSteers: [
          {
            id: 'evt_steer_live',
            sessionId: 'ses_1',
            content: '优先处理边界用例',
            createdAt: '待并入',
            status: 'pending',
          },
        ],
        inboxPausedBySession: { ses_1: true },
      },
      <ComposerBar />
    );
    expect(html).toContain('aria-label="停止当前运行"');
    expect(html).not.toContain('aria-label="继续执行"');
    expect(html).toContain('data-steer-event-id="evt_steer_live"');
    expect(html).toContain('优先处理边界用例');
    expect(html).toContain('aria-label="立即打断并切入执行此 Steer"');
    expect(html).toContain('aria-label="撤回此 Steer 并回填至输入框"');
    expect(html).toContain('会话队列已暂停，新消息与定时任务将暂缓执行');
    expect(html).not.toContain('WAL Inbox');
    expect(html).not.toContain('TransformMessages');
    expect(html).toContain('恢复队列');
  });

  it('renders 48x48 brand mark, full-width new chat, projects eyebrow with right +, and preserves x=22px / x=44px axis classes in LeftNav', () => {
    const html = renderWithWorkbench(
      {
        projects: [
          {
            id: 'prj_1',
            name: 'Eri Core',
            syncStatus: 'local_only',
            originDevice: '本机',
            defaultLocalDir: null,
          },
        ],
        sessions: [
          { ...EMPTY_DRAFT_SESSION, id: 'ses_p', projectId: 'prj_1', title: '项目内会话' },
          { ...EMPTY_DRAFT_SESSION, id: 'ses_u', projectId: '', title: '独立临时会话' },
        ],
        activeSessionId: 'ses_p',
      },
      <LeftNav />
    );
    expect(html).toContain('width="48"');
    expect(html).toContain('height="48"');
    expect(html).toContain('新建会话');
    expect(html).toContain('data-testid="left-nav-new-session-btn"');
    expect(html).not.toContain('lucide-folder-plus');
    expect(html).toContain('>项目<');
    expect(html).toContain('aria-label="新建项目"');
    expect(html).not.toContain('>新建项目<');
    expect(html).toContain('Eri Core');
    expect(html).toContain('项目内会话');
    expect(html).toContain('独立会话');
    expect(html).toContain('独立临时会话');
    expect(html).toContain('px-[10px]');
    expect(html).toContain('pl-[32px]');
  });

  it('scopes repeated tool_use_id per step/turn for actions, results, fork boundaries, and deduplicates committed drafts', () => {
    const messages = buildDialogueMessages(
      'ses_forked',
      [
        // Inherited forked turn 1 (no run_id) using call_0
        {
          id: 'm_a1',
          session_id: 'ses_forked',
          seq: 1,
          step_no: 0,
          role: 'assistant',
          content: [{ type: 'tool_use', tool_use_id: 'call_0', tool_name: 'read_file', tool_input: { path: 'a.go' } }],
          created_at: '2026-04-01T10:00:00Z',
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
        },
        {
          id: 'm_r1',
          session_id: 'ses_forked',
          seq: 2,
          step_no: 0,
          role: 'tool_result',
          content: [{ type: 'tool_result', tool_use_id: 'call_0', tool_output: 'content-of-a' }],
          created_at: '2026-04-01T10:00:01Z',
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
        },
        // Inherited forked turn 2 (no run_id) reusing call_0
        {
          id: 'm_a2',
          session_id: 'ses_forked',
          seq: 3,
          step_no: 0,
          role: 'assistant',
          content: [{ type: 'tool_use', tool_use_id: 'call_0', tool_name: 'read_file', tool_input: { path: 'b.go' } }],
          created_at: '2026-04-01T10:00:02Z',
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
        },
        {
          id: 'm_r2',
          session_id: 'ses_forked',
          seq: 4,
          step_no: 0,
          role: 'tool_result',
          content: [{ type: 'tool_result', tool_use_id: 'call_0', tool_output: 'content-of-b' }],
          created_at: '2026-04-01T10:00:03Z',
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
        },
        // Live committed step 1 of run_new reusing call_0
        {
          id: 'm_live_1',
          session_id: 'ses_forked',
          seq: 5,
          run_id: 'run_new',
          step_no: 1,
          role: 'assistant',
          content: [
            { type: 'text', text: '已落盘回复' },
            { type: 'tool_use', tool_use_id: 'call_0', tool_name: 'exec', tool_input: { cmd: 'ls' } },
          ],
          created_at: '2026-04-01T10:00:04Z',
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
        },
      ],
      [
        {
          id: 'act_live_1',
          session_id: 'ses_forked',
          run_id: 'run_new',
          step_no: 1,
          message_id: 'm_live_1',
          tool_use_id: 'call_0',
          tool_name: 'exec',
          state: 'ACCEPTED',
          side_effect: false,
          action_index: 0,
          result_summary: 'ls-output',
        },
      ],
      [
        // Stale draft for already-committed step 1 -> must be skipped
        {
          session_id: 'ses_forked',
          run_id: 'run_new',
          step_no: 1,
          content: [{ type: 'text', text: '已落盘回复' }],
        },
        // New streaming step 2 reusing call_0 -> must NOT inherit act_live_1
        {
          session_id: 'ses_forked',
          run_id: 'run_new',
          step_no: 2,
          content: [{ type: 'tool_use', tool_use_id: 'call_0', tool_name: 'exec', arguments_delta: '{"cmd":"pwd"}' }],
        },
      ],
      {},
      []
    );

    // 3 committed assistants + 1 uncommitted draft (step 1 draft deduplicated)
    expect(messages).toHaveLength(4);
    // Turn 1 keeps its own result and fork boundary at seq 2 (not polluted by seq 4!)
    expect(messages[0].actions?.[0].outputPreview).toBe('content-of-a');
    expect(messages[0].actions?.[0].toolName).toBe('read_file');
    expect(messages[0].forkTarget).toEqual({ up_to_seq: 2 });
    // Turn 2 keeps its own result and fork boundary at seq 4
    expect(messages[1].actions?.[0].outputPreview).toBe('content-of-b');
    expect(messages[1].forkTarget).toEqual({ up_to_seq: 4 });
    // Live committed step 1 matches act_live_1
    expect(messages[2].actions?.[0].id).toBe('act_live_1');
    expect(messages[2].actions?.[0].state).toBe('ACCEPTED');
    // Streaming step 2 draft does NOT cross-bind act_live_1 from step 1
    expect(messages[3].isStreaming).toBe(true);
    expect(messages[3].actions?.[0].id).not.toBe('act_live_1');
    expect(messages[3].actions?.[0].state).toBe('running');
  });

  it('blocks automatic remote image requests in assistant Markdown replies until explicitly loaded', () => {
    const html = renderWithWorkbench(
      {
        activeMessages: [
          {
            id: 'msg_img',
            sessionId: 'ses_1',
            role: 'assistant',
            stepNumber: 1,
            timestamp: '10:05',
            content: '请查看示意图：![架构图](https://evil.example/tracker.png)',
          },
        ],
      },
      <DialogueView />
    );

    expect(html).not.toContain('<img src="https://evil.example/tracker.png"');
    expect(html).toContain('data-blocked-remote-image="true"');
    expect(html).toContain('加载图片');
    expect(html).toContain('架构图');
  });

  it('places assistant Fork action and turn metadata below output text rather than in header (#7 §2.2/§2.3)', () => {
    const html = renderWithWorkbench(
      {
        activeMessages: [
          {
            id: 'msg_a1',
            sessionId: 'ses_1',
            role: 'assistant',
            stepNumber: 1,
            timestamp: '10:44',
            modelLabel: 'DeepSeek-V4.1-Flash',
            content: '这是模型完整输出的最终结论段落。',
            metrics: { costUsd: 0.0002, costStatus: 'exact' },
          },
        ],
      },
      <DialogueView />
    );

    const bodyIdx = html.indexOf('这是模型完整输出的最终结论段落。');
    const footerIdx = html.indexOf('data-assistant-footer="true"');
    const forkIdx = html.indexOf('从此处 Fork');
    const timeIdx = html.indexOf('10:44');

    expect(bodyIdx).toBeGreaterThan(-1);
    expect(footerIdx).toBeGreaterThan(bodyIdx);
    expect(forkIdx).toBeGreaterThan(footerIdx);
    expect(timeIdx).toBeGreaterThan(footerIdx);
  });

  it('reserves hover padding on LeftNav session rows and avoids low-contrast --text-faint on readable labels', () => {
    const html = renderWithWorkbench(
      {
        projects: [],
        sessions: [
          {
            ...EMPTY_DRAFT_SESSION,
            id: 'ses_long',
            title: '一个非常非常长的会话标题用于验证悬停时不会与更多操作菜单重叠',
          },
        ],
        activeSessionId: 'ses_long',
        activeSession: {
          ...EMPTY_DRAFT_SESSION,
          id: 'ses_long',
          title: '一个非常非常长的会话标题用于验证悬停时不会与更多操作菜单重叠',
        },
      },
      <LeftNav />
    );

    const title = '一个非常非常长的会话标题用于验证悬停时不会与更多操作菜单重叠';
    const sessionButton = Array.from(html.matchAll(/<button\b[\s\S]*?<\/button>/g)).find((m) =>
      m[0].includes(title)
    )?.[0];
    expect(sessionButton).toBeDefined();
    expect(sessionButton).toContain('group-hover:pr-[32px]');
    expect(sessionButton).toContain('group-focus-within:pr-[32px]');
    expect(html).not.toContain('color:var(--text-faint)');
  });

  it('shows inline English thinking tier on ComposerBar model trigger only for reasoning models with mapped tiers', () => {
    const reasoningGrouped = {
      favorites: [],
      providers: [
        {
          provider_id: 'openai',
          provider_name: 'OpenAI',
          models: [
            {
              ref: 'openai/gpt-5',
              provider_id: 'openai',
              spec: {
                provider: 'openai',
                model: 'gpt-5',
                display_name: 'GPT-5',
                wire_api: 'openai-responses' as const,
                reasoning: true,
                default_thinking: 'medium' as const,
                thinking_level_map: {
                  off: 'none',
                  low: 'low',
                  medium: 'medium',
                  high: 'high',
                },
              },
            },
            {
              ref: 'openai/gpt-4o-mini',
              provider_id: 'openai',
              spec: {
                provider: 'openai',
                model: 'gpt-4o-mini',
                display_name: 'GPT-4o mini',
                wire_api: 'openai-responses' as const,
                reasoning: false,
                default_thinking: 'off' as const,
              },
            },
          ],
        },
      ],
    };

    const models = [
      {
        id: 'openai/gpt-5',
        label: 'GPT-5',
        provider: 'openai',
        wireProtocol: 'OpenAI Responses',
        contextWindow: '400K',
        reasoning: true,
        defaultThinking: 'medium' as const,
        thinkingLevelMap: { off: 'none', low: 'low', medium: 'medium', high: 'high' },
      },
      {
        id: 'openai/gpt-4o-mini',
        label: 'GPT-4o mini',
        provider: 'openai',
        wireProtocol: 'OpenAI Responses',
        contextWindow: '128K',
        reasoning: false,
        defaultThinking: 'off' as const,
      },
    ];

    // 1. Reasoning model with default thinking_level="" renders inline English tier ("Medium") directly.
    const defaultHtml = renderWithWorkbench(
      {
        models,
        groupedModels: reasoningGrouped,
        activeSession: {
          ...EMPTY_DRAFT_SESSION,
          id: 'ses_r1',
          modelId: 'openai/gpt-5',
          thinkingLevel: '',
        },
      },
      <ComposerBar />
    );
    expect(defaultHtml).toContain('data-testid="model-selector-trigger"');
    expect(defaultHtml).toContain('data-testid="model-selector-thinking"');
    expect(defaultHtml).toContain('>Medium<');
    expect(defaultHtml).not.toContain('thinking-level-trigger');
    expect(defaultHtml).not.toContain('active:scale');
    expect(defaultHtml).not.toContain('background-color:transparent');

    // 2. Explicit thinking_level="high" renders inline "High".
    const highHtml = renderWithWorkbench(
      {
        models,
        groupedModels: reasoningGrouped,
        activeSession: {
          ...EMPTY_DRAFT_SESSION,
          id: 'ses_r2',
          modelId: 'openai/gpt-5',
          thinkingLevel: 'high',
        },
      },
      <ComposerBar />
    );
    expect(highHtml).toContain('data-testid="model-selector-thinking"');
    expect(highHtml).toContain('>High<');

    // 3. Non-reasoning model omits the inline thinking tier completely.
    const plainHtml = renderWithWorkbench(
      {
        models,
        groupedModels: reasoningGrouped,
        activeSession: {
          ...EMPTY_DRAFT_SESSION,
          id: 'ses_plain',
          modelId: 'openai/gpt-4o-mini',
          thinkingLevel: '',
        },
      },
      <ComposerBar />
    );
    expect(plainHtml).toContain('data-testid="model-selector-trigger"');
    expect(plainHtml).not.toContain('data-testid="model-selector-thinking"');
  });

  it('renders Markdown formatting inside ThinkingBlock summaries cleanly', () => {
    const html = renderWithWorkbench(
      {
        activeMessages: [
          {
            id: 'm_think_md',
            sessionId: 'ses_1',
            role: 'assistant',
            stepNumber: 1,
            timestamp: '13:45',
            modelLabel: 'Gemini 4 Hydrogen',
            isStreaming: true,
            thinking: {
              content: '**Analyzing Classifications**\n\nChecking *Uma Musume* lyrics with `code`.',
            },
            content: '',
          },
        ],
      },
      <DialogueView />
    );

    expect(html).toContain('<strong');
    expect(html).toContain('Analyzing Classifications');
    expect(html).toContain('<em');
    expect(html).toContain('Uma Musume');
    expect(html).toContain('<code');
    expect(html).not.toContain('**Analyzing Classifications**');
  });

  it('merges favorited models back into owning provider groups without hiding all-favorited providers', () => {
    const claudeFav = {
      ref: 'anthropic/claude-sonnet-4-5',
      provider_id: 'anthropic',
      spec: {
        provider: 'anthropic',
        model: 'claude-sonnet-4-5',
        display_name: 'Claude Sonnet 4.5',
        wire_api: 'anthropic-messages' as const,
      },
    };
    const o3Fav = {
      ref: 'openai/o3',
      provider_id: 'openai',
      spec: {
        provider: 'openai',
        model: 'o3',
        display_name: 'o3',
        wire_api: 'openai-responses' as const,
      },
    };
    const gpt5Fav = {
      ref: 'openai/gpt-5',
      provider_id: 'openai',
      spec: {
        provider: 'openai',
        model: 'gpt-5',
        display_name: 'GPT-5',
        wire_api: 'openai-responses' as const,
      },
    };
    const gpt4oMini = {
      ref: 'openai/gpt-4o-mini',
      provider_id: 'openai',
      spec: {
        provider: 'openai',
        model: 'gpt-4o-mini',
        display_name: 'GPT-4o mini',
        wire_api: 'openai-responses' as const,
      },
    };

    const groups = buildCatalogProviderGroups({
      favorites: [claudeFav, o3Fav, gpt5Fav],
      providers: [
        {
          provider_id: 'openai',
          provider_name: 'OpenAI',
          models: [gpt4oMini, gpt5Fav],
        },
      ],
    });

    expect(groups).toEqual([
      {
        provider_id: 'openai',
        provider_name: 'OpenAI',
        models: [o3Fav, gpt4oMini, gpt5Fav],
      },
      {
        provider_id: 'anthropic',
        provider_name: 'anthropic',
        models: [claudeFav],
      },
    ]);
  });
});
