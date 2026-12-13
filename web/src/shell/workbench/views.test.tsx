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
import { ComposerBar } from '../dialogue/ComposerBar';
import { DialogueView } from '../dialogue/DialogueView';
import { LeftNav } from '../LeftNav';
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
    selectSession: vi.fn(),
    setSessionBindingMode: vi.fn(),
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
    resolveUnknownAction: vi.fn(),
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
    expect(html).toContain('只读待核对');
    expect(html).not.toContain('已核对正常，标记完成');
    expect(html).not.toContain('放弃并跳过');
  });

  it('renders empty-model guidance, accurate fork lineage banner, and 720px stable-gutter geometry', () => {
    const emptyModelsHtml = renderWithWorkbench(
      { models: [], activeSession: EMPTY_DRAFT_SESSION, activeSessionId: '', sessions: [] },
      <DialogueView />
    );
    expect(emptyModelsHtml).toContain('尚未配置可用模型');
    expect(emptyModelsHtml).toContain('前往配置模型与协议');
    expect(emptyModelsHtml).toContain('max-w-[720px]');
    expect(emptyModelsHtml).toContain('scrollbar-gutter:stable');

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
    expect(html).toContain('恢复队列');
  });

  it('renders projects and unassigned sessions in LeftNav with x=22px / x=44px axis classes preserved', () => {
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
    expect(html).toContain('Eri Core');
    expect(html).toContain('项目内会话');
    expect(html).toContain('独立会话');
    expect(html).toContain('独立临时会话');
    expect(html).toContain('px-[10px]');
    expect(html).toContain('pl-[32px]');
  });
});
