import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { renderToStaticMarkup } from 'react-dom/server';
import type { EriEvent } from '../../api/sync';
import type * as DTO from '../../api/types';
import {
  WorkbenchStateContext,
  type ActionItem,
  type PackDefinition,
  type Project,
  type Session,
  type WorkbenchStateContextValue,
} from '../../types/eri';
import {
  buildFileTreeIndex,
  mergeFileContentPages,
  normalizeFileLookupPath,
  resolveFilesBrowseTarget,
} from '../../modules/coding/filesModel';
import { FilesPanel } from '../../modules/coding/FilesPanel';
import { InlineActionDiffCard } from '../../modules/coding/InlineActionDiffCard';
import { AppShell } from '../AppShell';
import { TopBar } from '../TopBar';
import {
  describeWorkspaceCapsule,
  WorkspaceHeaderCapsule,
  WorkspacePopoverBody,
} from '../WorkspaceControls';
import { ActionSlotDispatcher, GenericActionCard, TurnActionsList } from '../dialogue/ActionBlocks';
import { DialogueView } from '../dialogue/DialogueView';
import { buildDialogueMessages, stripWorkspaceTargetPrefix } from './adapters';
import { WorkbenchController } from './controller';
import { DEFAULT_SIDEBAR_PREFS, EMPTY_DRAFT_SESSION, EMPTY_GROUPED_MODELS } from './defaults';

class FakeEventSource extends EventTarget {
  static CLOSED = 2;
  static instances: FakeEventSource[] = [];
  readyState = 1;
  onopen?: () => void;
  onerror?: () => void;
  close = vi.fn(() => {
    this.readyState = FakeEventSource.CLOSED;
  });

  constructor(readonly url: string) {
    super();
    FakeEventSource.instances.push(this);
  }

  emit(type: EriEvent['type'], seq: number, fields: Record<string, unknown> = {}) {
    const parsed = new URL(this.url, 'http://localhost');
    const instance_id =
      (fields.instance_id as string | undefined) ?? parsed.searchParams.get('instance_id') ?? 'eb_ws';
    const event = {
      instance_id,
      type,
      seq,
      timestamp: '2026-12-15T10:00:00Z',
      ...fields,
    };
    this.dispatchEvent(new MessageEvent(type, { data: JSON.stringify(event) }));
  }
}

let wsInstanceCounter = 0;
let wsInstanceId = 'eb_ws_1';

function jsonRes(body: unknown, opts: { status?: number; seq?: number } = {}) {
  const { status = 200, seq = 1 } = opts;
  const headers = {
    'X-Eri-Event-Instance': wsInstanceId,
    'X-Eri-Snapshot-Seq': String(seq),
  };
  return status === 204 ? new Response(null, { status, headers }) : Response.json(body, { status, headers });
}

function pageBody<T>(items: T[]): DTO.Page<T> {
  return { items, next_marker: '', has_more: false };
}

function makeWorkbench(
  overrides: Partial<WorkbenchStateContextValue> = {}
): WorkbenchStateContextValue {
  const activeSession: Session = overrides.activeSession ?? {
    ...EMPTY_DRAFT_SESSION,
    id: 'ses_1',
    projectId: 'prj_1',
    title: '工作区会话',
    modelId: 'anthropic/claude-sonnet-4-5',
  };
  return {
    theme: 'light',
    setTheme: vi.fn(),
    toggleTheme: vi.fn(),
    models: [],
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
    projectWorkspaces: {},
    sessionWorkspaces: {},
    workspaceRevision: 0,
    bindProjectWorkspace: vi.fn(),
    unbindProjectWorkspace: vi.fn(),
    bindSessionWorkspace: vi.fn(),
    unbindSessionWorkspace: vi.fn(),
    refreshActiveWorkspace: vi.fn(),
    openWorkspaceBinding: vi.fn(),
    closeWorkspaceBinding: vi.fn(),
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
    enabledPacks: { coding: true, inspector: false, automation: false },
    togglePack: vi.fn(),
    applyPackPreset: vi.fn(),
    sidebarPrefs: DEFAULT_SIDEBAR_PREFS,
    setSidebarViewVisible: vi.fn(),
    moveSidebarView: vi.fn(),
    rightSidebarCollapsed: true,
    setRightSidebarCollapsed: vi.fn(),
    activeSidebarTabId: 'files',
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
    runtimeCapabilities: {
      version: '0.1.0',
      webui_embedded: false,
      modules: ['core', 'pkg/modules/workspace'],
      packs: [],
    },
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

describe('Workspace binding controller flow (root_path-only contract)', () => {
  let stop: (() => void) | undefined;

  beforeEach(() => {
    wsInstanceId = `eb_ws_${++wsInstanceCounter}`;
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);
  });

  afterEach(() => {
    stop?.();
    stop = undefined;
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('loads scratch workspace, binds/switches/unbinds project & session dirs sending only root_path, and refreshes on write/edit SSE', async () => {
    let projectBoundDir: string | null = null;
    let sessionBoundDir: string | null = null;
    const putPayloads: Array<{ url: string; body: unknown }> = [];

    const projectStatus = (): DTO.WorkspaceStatus =>
      projectBoundDir
        ? {
            project_id: 'prj_1',
            bound: true,
            source: 'project',
            root_path: projectBoundDir,
            dir_ready: true,
            dedicated: false,
            blocking_reason: '',
            binding: {
              scope: 'project',
              scope_id: 'prj_1',
              project_id: 'prj_1',
              root_path: projectBoundDir,
              created_at: '2026-12-15T10:00:00Z',
              updated_at: '2026-12-15T10:00:00Z',
            },
          }
        : {
            project_id: 'prj_1',
            bound: false,
            source: '',
            root_path: '',
            dir_ready: false,
            dedicated: false,
            blocking_reason: 'workspace_unbound',
            binding: null,
          };

    const sessionStatus = (): DTO.WorkspaceStatus => {
      if (sessionBoundDir) {
        return {
          session_id: 'ses_1',
          bound: true,
          source: 'session',
          root_path: sessionBoundDir,
          dir_ready: true,
          dedicated: true,
          blocking_reason: '',
          binding: {
            scope: 'session',
            scope_id: 'ses_1',
            session_id: 'ses_1',
            root_path: sessionBoundDir,
            created_at: '2026-12-15T10:00:00Z',
            updated_at: '2026-12-15T10:00:00Z',
          },
        };
      }
      if (projectBoundDir) {
        return {
          session_id: 'ses_1',
          bound: true,
          source: 'project',
          root_path: projectBoundDir,
          dir_ready: true,
          dedicated: false,
          blocking_reason: '',
          binding: projectStatus().binding,
        };
      }
      return {
        session_id: 'ses_1',
        bound: false,
        source: 'scratch',
        root_path: '/tmp/eri/scratch/ses_1',
        dir_ready: false,
        dedicated: false,
        blocking_reason: '',
        binding: null,
      };
    };

    const seq = 5;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? 'GET';
      if (url === '/api/capabilities') {
        return jsonRes(
          { version: '0.1.0', webui_embedded: false, modules: ['core', 'pkg/modules/workspace'], packs: [] },
          { seq }
        );
      }
      if (url === '/api/models') return jsonRes(EMPTY_GROUPED_MODELS, { seq });
      if (url.startsWith('/api/projects?')) {
        return jsonRes(
          pageBody([
            {
              id: 'prj_1',
              name: 'Demo Repo',
              repo_ref: '',
              metadata: {},
              created_at: '2026-12-15T09:00:00Z',
              updated_at: '2026-12-15T09:00:00Z',
            },
          ]),
          { seq }
        );
      }
      if (url.startsWith('/api/sessions?')) {
        return jsonRes(
          pageBody([
            {
              id: 'ses_1',
              project_id: 'prj_1',
              parent_session_id: '',
              forked_up_to_seq: 0,
              title: '调试会话',
              active_model: '',
              thinking_level: '',
              paused: false,
              archived_at: null,
              version: 1,
              metadata: {},
              created_at: '2026-12-15T09:00:00Z',
              updated_at: '2026-12-15T09:00:00Z',
            },
          ]),
          { seq }
        );
      }
      if (url.startsWith('/api/sessions/ses_1/messages') || url.startsWith('/api/sessions/ses_1/runs')) {
        return jsonRes(pageBody([]), { seq });
      }
      if (method === 'GET' && url === '/api/projects/prj_1/workspace') {
        return jsonRes(projectStatus(), { seq });
      }
      if (method === 'PUT' && url === '/api/projects/prj_1/workspace') {
        const body = JSON.parse(String(init?.body ?? '{}'));
        putPayloads.push({ url, body });
        projectBoundDir = body.root_path;
        return jsonRes(projectStatus(), { seq: seq + 1 });
      }
      if (method === 'PATCH' && url === '/api/projects/prj_1') {
        const body = JSON.parse(String(init?.body ?? '{}'));
        return jsonRes(
          {
            id: 'prj_1',
            name: body.name,
            repo_ref: '',
            metadata: {},
            created_at: '2026-12-15T09:00:00Z',
            updated_at: '2026-12-15T10:05:00Z',
          },
          { seq: seq + 1 }
        );
      }
      if (method === 'DELETE' && url === '/api/projects/prj_1/workspace') {
        projectBoundDir = null;
        return jsonRes(undefined, { status: 204, seq: seq + 2 });
      }
      if (method === 'GET' && url === '/api/sessions/ses_1/workspace') {
        return jsonRes(sessionStatus(), { seq });
      }
      if (method === 'PUT' && url === '/api/sessions/ses_1/workspace') {
        const body = JSON.parse(String(init?.body ?? '{}'));
        putPayloads.push({ url, body });
        sessionBoundDir = body.root_path;
        return jsonRes(sessionStatus(), { seq: seq + 3 });
      }
      if (method === 'DELETE' && url === '/api/sessions/ses_1/workspace') {
        sessionBoundDir = null;
        return jsonRes(undefined, { status: 204, seq: seq + 4 });
      }
      throw new Error(`Unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    const controller = new WorkbenchController();
    stop = controller.start();

    await vi.waitFor(() => expect(FakeEventSource.instances.length).toBeGreaterThan(0), {
      interval: 5,
    });
    const es = FakeEventSource.instances[0];

    // 1. Initial unbound project session defaults seamlessly to scratch
    expect(controller.getSnapshot().activeSession.bindingMode).toBe('scratch');
    expect(controller.getSnapshot().sessionWorkspaces.ses_1?.source).toBe('scratch');
    expect(controller.getSnapshot().projects[0].defaultLocalDir).toBeNull();

    // 2. Bind project default directory (only root_path sent)
    const bindProj = await controller.bindProjectWorkspace('prj_1', '/Users/demo/repo-a');
    expect(bindProj.error).toBeUndefined();
    expect(controller.getSnapshot().projects[0].defaultLocalDir).toBe('/Users/demo/repo-a');
    expect(controller.getSnapshot().activeSession.bindingMode).toBe('bound_repo');
    expect(controller.getSnapshot().activeSession.localDir).toBe('/Users/demo/repo-a');

    // 3. Switch project directory to a new path and verify renameProject keeps defaultLocalDir (P2-2)
    await controller.bindProjectWorkspace('prj_1', '/Users/demo/repo-b');
    expect(controller.getSnapshot().projects[0].defaultLocalDir).toBe('/Users/demo/repo-b');
    expect(controller.getSnapshot().activeSession.localDir).toBe('/Users/demo/repo-b');
    const renamed = await controller.renameProject('prj_1', 'Demo Repo v2');
    expect(renamed?.name).toBe('Demo Repo v2');
    expect(renamed?.defaultLocalDir).toBe('/Users/demo/repo-b');

    // 4. Bind dedicated session directory (overrides project default)
    await controller.bindSessionWorkspace('ses_1', '/Users/demo/.worktrees/pr-42');
    expect(controller.getSnapshot().activeSession.worktreePath).toBe('/Users/demo/.worktrees/pr-42');
    expect(controller.getSnapshot().sessionWorkspaces.ses_1?.dedicated).toBe(true);

    // 5. Unbind dedicated session directory -> smoothly restores project default directory
    const unbindSess = await controller.unbindSessionWorkspace('ses_1');
    expect(unbindSess.ok).toBe(true);
    expect(controller.getSnapshot().sessionWorkspaces.ses_1?.source).toBe('project');
    expect(controller.getSnapshot().activeSession.localDir).toBe('/Users/demo/repo-b');
    expect(controller.getSnapshot().activeSession.worktreePath).toBeNull();

    // 6. Unbind project default directory -> smoothly returns to automatic scratch directory
    const unbindProj = await controller.unbindProjectWorkspace('prj_1');
    expect(unbindProj.ok).toBe(true);
    expect(controller.getSnapshot().projects[0].defaultLocalDir).toBeNull();
    expect(controller.getSnapshot().activeSession.bindingMode).toBe('scratch');
    expect(controller.getSnapshot().sessionWorkspaces.ses_1?.source).toBe('scratch');

    // Every PUT body must strictly contain only { root_path }
    expect(putPayloads).toEqual([
      { url: '/api/projects/prj_1/workspace', body: { root_path: '/Users/demo/repo-a' } },
      { url: '/api/projects/prj_1/workspace', body: { root_path: '/Users/demo/repo-b' } },
      { url: '/api/sessions/ses_1/workspace', body: { root_path: '/Users/demo/.worktrees/pr-42' } },
    ]);

    // 7. SSE write completion bumps workspaceRevision and marks scratch dir ready
    const revBefore = controller.getSnapshot().workspaceRevision;
    es.emit('action.updated', seq + 5, {
      session_id: 'ses_1',
      run_id: 'run_1',
      step_no: 1,
      data: {
        action_id: 'act_w1',
        action_index: 0,
        tool_use_id: 'tu_w1',
        tool_name: 'write',
        resolved_target: 'workspace:hello.ts',
        side_effect: true,
        state: 'ACCEPTED',
        edit_diff_ref: 'diff:create:abc123',
      },
    });
    expect(controller.getSnapshot().workspaceRevision).toBe(revBefore + 1);
    expect(controller.getSnapshot().sessionWorkspaces.ses_1?.dir_ready).toBe(true);
  });
});

describe('Core Shell workspace UI & missing directory guidance (#7 §2.3 / U2 / U7)', () => {
  it('renders calm scratch capsule with zero DialogueView banner and restrained missing notices without thick left borders', () => {
    const scratchStatus: DTO.WorkspaceStatus = {
      session_id: 'ses_scratch',
      bound: false,
      source: 'scratch',
      root_path: '/tmp/eri/scratch/ses_scratch',
      dir_ready: false,
      dedicated: false,
      blocking_reason: '',
      binding: null,
    };

    const scratchSession: Session = {
      ...EMPTY_DRAFT_SESSION,
      id: 'ses_scratch',
      projectId: '',
      title: '自由对话',
      bindingMode: 'scratch',
      localDir: scratchStatus.root_path,
      workspaceStatus: scratchStatus,
    };

    const scratchCapsuleHtml = renderWithWorkbench(
      {
        activeSession: scratchSession,
        activeSessionId: scratchSession.id,
        sessionWorkspaces: { ses_scratch: scratchStatus },
      },
      <WorkspaceHeaderCapsule />
    );
    expect(scratchCapsuleHtml).toContain('无目录');
    expect(scratchCapsuleHtml).toContain('eri-capsule-neutral');
    expect(scratchCapsuleHtml).toContain('data-workspace-state="scratch"');

    const scratchDialogueHtml = renderWithWorkbench(
      {
        activeSession: scratchSession,
        activeSessionId: scratchSession.id,
        sessionWorkspaces: { ses_scratch: scratchStatus },
      },
      <DialogueView />
    );
    expect(scratchDialogueHtml).not.toContain('workspace-missing-notice');

    const dedicatedMissing: DTO.WorkspaceStatus = {
      session_id: 'ses_miss',
      bound: true,
      source: 'session',
      root_path: '/tmp/deleted-worktree',
      dir_ready: false,
      dedicated: true,
      blocking_reason: 'dedicated_workspace_missing',
      binding: {
        scope: 'session',
        scope_id: 'ses_miss',
        session_id: 'ses_miss',
        root_path: '/tmp/deleted-worktree',
        created_at: '2026-12-15T10:00:00Z',
        updated_at: '2026-12-15T10:00:00Z',
      },
    };
    const missingSession: Session = {
      ...EMPTY_DRAFT_SESSION,
      id: 'ses_miss',
      projectId: 'prj_1',
      title: '失效 Worktree',
      bindingMode: 'worktree_missing',
      worktreePath: '/tmp/deleted-worktree',
      workspaceStatus: dedicatedMissing,
    };

    const missingTopBarHtml = renderWithWorkbench(
      {
        activeSession: missingSession,
        activeSessionId: missingSession.id,
        sessionWorkspaces: { ses_miss: dedicatedMissing },
      },
      <TopBar
        leftCollapsed={false}
        onToggleLeft={vi.fn()}
        availableSidebarCount={1}
        visibleSidebarCount={1}
        collapsedSidebarLabel="Files"
      />
    );
    expect(missingTopBarHtml).toContain('专用目录缺失');
    expect(missingTopBarHtml).toContain('eri-capsule-warning');
    expect(missingTopBarHtml).toContain('Files');

    const missingDialogueHtml = renderWithWorkbench(
      {
        activeSession: missingSession,
        activeSessionId: missingSession.id,
        sessionWorkspaces: { ses_miss: dedicatedMissing },
      },
      <DialogueView />
    );
    expect(missingDialogueHtml).toContain('data-testid="workspace-missing-notice"');
    expect(missingDialogueHtml).toContain('/tmp/deleted-worktree');
    expect(missingDialogueHtml).toContain('重绑或解绑目录');
    expect(missingDialogueHtml).not.toContain('border-l-2');
    expect(missingDialogueHtml).not.toContain('border-l-4');

    const projectMissing: DTO.WorkspaceStatus = {
      session_id: 'ses_proj_miss',
      bound: true,
      source: 'project',
      root_path: '/tmp/deleted-repo',
      dir_ready: false,
      dedicated: false,
      blocking_reason: 'workspace_missing',
      binding: {
        scope: 'project',
        scope_id: 'prj_1',
        project_id: 'prj_1',
        root_path: '/tmp/deleted-repo',
        created_at: '2026-12-15T10:00:00Z',
        updated_at: '2026-12-15T10:00:00Z',
      },
    };
    const desc = describeWorkspaceCapsule({
      status: projectMissing,
      hasLiveSession: true,
      hasProject: true,
    });
    expect(desc).toMatchObject({
      visible: true,
      label: '项目目录缺失',
      tone: 'warning',
      kind: 'missing',
      defaultScope: 'project',
    });

    const boundProjectDesc = describeWorkspaceCapsule({
      status: {
        project_id: 'prj_1',
        bound: true,
        source: 'project',
        root_path: '/Users/dev/nested/eri-demo',
        dir_ready: true,
        dedicated: false,
        blocking_reason: '',
        binding: null,
      },
      gitStatus: {
        project_id: 'prj_1',
        is_git_repo: true,
        root_path: '/Users/dev/nested/eri-demo',
        repo_root: '/Users/dev/nested/eri-demo',
        branch: 'main',
        head_sha: 'abc1234',
        detached: false,
        is_worktree: false,
        managed_worktree: false,
        ahead: 0,
        behind: 0,
        clean: true,
        entries: [],
      },
      hasLiveSession: true,
      hasProject: true,
    });
    expect(boundProjectDesc).toMatchObject({
      label: 'eri-demo',
      branchBadge: 'main',
      kind: 'project',
      worktreeState: 'none',
    });
    expect(boundProjectDesc.tooltip).toContain('/Users/dev/nested/eri-demo');

    const boundSessionPlainDesc = describeWorkspaceCapsule({
      status: {
        session_id: 'ses_plain',
        bound: true,
        source: 'session',
        root_path: '/Users/dev/deep/custom-folder',
        dir_ready: true,
        dedicated: true,
        blocking_reason: '',
        binding: null,
      },
      hasLiveSession: true,
      hasProject: false,
    });
    expect(boundSessionPlainDesc).toMatchObject({
      label: 'custom-folder',
      branchBadge: undefined,
      kind: 'session',
    });
    expect(boundSessionPlainDesc.tooltip).toContain('/Users/dev/deep/custom-folder');
  });

  it('renders WorkspacePopoverBody cleanly across bound, edit, missing, and worktree states', () => {
    const project: Project = {
      id: 'prj_1',
      name: 'Eri Core',
      syncStatus: 'local_only',
      originDevice: '本机',
      defaultLocalDir: '/abs/repo',
    };
    const projectStatus: DTO.WorkspaceStatus = {
      project_id: 'prj_1',
      bound: true,
      source: 'project',
      root_path: '/abs/repo',
      dir_ready: true,
      dedicated: false,
      blocking_reason: '',
      binding: {
        scope: 'project',
        scope_id: 'prj_1',
        project_id: 'prj_1',
        root_path: '/abs/repo',
        created_at: '2026-12-15T10:00:00Z',
        updated_at: '2026-12-15T10:00:00Z',
      },
    };
    const session = { ...EMPTY_DRAFT_SESSION, id: 'ses_1', projectId: 'prj_1', title: '调试' };

    const boundHtml = renderToStaticMarkup(
      <WorkspacePopoverBody
        editScope="project"
        editingPath={false}
        onToggleEditingPath={vi.fn()}
        project={project}
        session={session}
        projectStatus={projectStatus}
        sessionStatus={{ ...projectStatus, session_id: 'ses_1' }}
        onCreateWorktree={vi.fn()}
        pathDraft="/abs/repo"
        onPathDraftChange={vi.fn()}
        busy={false}
        error={null}
        onSubmitBind={vi.fn()}
        onUnbind={vi.fn()}
      />
    );
    expect(boundHtml).toContain('更改');
    expect(boundHtml).toContain('Git Worktree 隔离');
    expect(boundHtml).not.toContain('eri-workspace-root-path');
    expect(boundHtml).not.toContain('解绑项目目录');
    expect(boundHtml).not.toContain('会话专用目录');
    expect(boundHtml).not.toContain('role="tablist"');
    expect(boundHtml).not.toContain('role="switch"');
    expect(boundHtml).not.toContain('type="checkbox"');

    const editHtml = renderToStaticMarkup(
      <WorkspacePopoverBody
        editScope="project"
        editingPath
        onToggleEditingPath={vi.fn()}
        project={project}
        session={session}
        projectStatus={projectStatus}
        sessionStatus={{ ...projectStatus, session_id: 'ses_1' }}
        pathDraft="/abs/repo"
        onPathDraftChange={vi.fn()}
        busy={false}
        error={null}
        onSubmitBind={vi.fn()}
        onUnbind={vi.fn()}
      />
    );
    expect(editHtml).toContain('收起');
    expect(editHtml).toContain('保存目录');
    expect(editHtml).not.toContain('解绑项目目录');

    const missingHtml = renderToStaticMarkup(
      <WorkspacePopoverBody
        editScope="project"
        editingPath={false}
        onToggleEditingPath={vi.fn()}
        project={project}
        session={session}
        projectStatus={{ ...projectStatus, dir_ready: false, blocking_reason: 'workspace_missing' }}
        sessionStatus={{ ...projectStatus, session_id: 'ses_1', dir_ready: false, blocking_reason: 'workspace_missing' }}
        pathDraft="/abs/repo"
        onPathDraftChange={vi.fn()}
        busy={false}
        error={null}
        onSubmitBind={vi.fn()}
        onUnbind={vi.fn()}
      />
    );
    expect(missingHtml).toContain('重新绑定');
    expect(missingHtml).toContain('解绑项目目录');

    const worktreeHtml = renderToStaticMarkup(
      <WorkspacePopoverBody
        editScope="project"
        editingPath={false}
        onToggleEditingPath={vi.fn()}
        project={project}
        session={session}
        projectStatus={projectStatus}
        sessionStatus={{
          session_id: 'ses_1',
          bound: true,
          source: 'session',
          root_path: '/tmp/eri/worktrees/ses_1/feat-x',
          dir_ready: true,
          dedicated: true,
          blocking_reason: '',
          binding: null,
        }}
        sessionGitStatus={{
          session_id: 'ses_1',
          is_git_repo: true,
          root_path: '/tmp/eri/worktrees/ses_1/feat-x',
          repo_root: '/abs/repo',
          branch: 'feat/x',
          head_sha: 'abc1234',
          detached: false,
          is_worktree: true,
          managed_worktree: true,
          ahead: 0,
          behind: 0,
          clean: true,
          entries: [],
        }}
        onRemoveWorktree={vi.fn()}
        pathDraft=""
        onPathDraftChange={vi.fn()}
        busy={false}
        error={null}
        onSubmitBind={vi.fn()}
        onUnbind={vi.fn()}
      />
    );
    expect(worktreeHtml).toContain('移除 Worktree');
    expect(worktreeHtml).not.toContain('解绑专用目录');
    expect(worktreeHtml).not.toContain('workspace-edit-path-toggle');
    expect(worktreeHtml).not.toContain('eri-workspace-root-path');
    expect(worktreeHtml).toContain('title="Worktree · feat/x"');
    expect(worktreeHtml).toContain('/tmp/<wbr/>eri/<wbr/>worktrees/<wbr/>ses_1/<wbr/>feat-x');
    expect(worktreeHtml).not.toContain('break-all');
  });
});

describe('Files panel model & real workspace states', () => {
  it('resolves scratch sessions to /api/sessions/{id}/files*, builds leaf/empty-dir tree index, and merges paginated content', () => {
    const scratchSession: Session = {
      ...EMPTY_DRAFT_SESSION,
      id: 'ses_unassigned',
      projectId: '',
      bindingMode: 'scratch',
    };
    const scratchTarget = resolveFilesBrowseTarget({
      activeSession: scratchSession,
      sessionWorkspaces: {
        ses_unassigned: {
          session_id: 'ses_unassigned',
          bound: false,
          source: 'scratch',
          root_path: '/tmp/eri/scratch/ses_unassigned',
          dir_ready: false,
          dedicated: false,
          blocking_reason: '',
          binding: null,
        },
      },
    });
    expect(scratchTarget).toMatchObject({
      kind: 'session',
      sessionId: 'ses_unassigned',
      source: 'scratch',
    });

    const missingTarget = resolveFilesBrowseTarget({
      activeSession: { ...EMPTY_DRAFT_SESSION, id: 'ses_bad', projectId: 'prj_1' },
      sessionWorkspaces: {
        ses_bad: {
          session_id: 'ses_bad',
          bound: true,
          source: 'session',
          root_path: '/tmp/gone',
          dir_ready: false,
          dedicated: true,
          blocking_reason: 'dedicated_workspace_missing',
          binding: null,
        },
      },
    });
    expect(missingTarget).toMatchObject({
      kind: 'missing',
      reason: 'dedicated_workspace_missing',
      rootPath: '/tmp/gone',
    });

    const treeIndex = buildFileTreeIndex([
      {
        name: 'src',
        rel_path: 'src',
        resolved_target: 'workspace:src',
        is_dir: true,
        is_symlink: false,
        size_bytes: 0,
        mod_time: '2026-12-15T10:00:00Z',
      },
      {
        name: 'empty',
        rel_path: 'empty',
        resolved_target: 'workspace:empty',
        is_dir: true,
        is_symlink: false,
        size_bytes: 0,
        mod_time: '2026-12-15T10:00:00Z',
      },
      {
        name: 'main.go',
        rel_path: 'src/main.go',
        resolved_target: 'workspace:src/main.go',
        is_dir: false,
        is_symlink: false,
        size_bytes: 120,
        mod_time: '2026-12-15T10:00:00Z',
      },
    ]);
    expect(treeIndex.paths).toEqual(['src/main.go', 'empty/']);
    expect(treeIndex.filesByPath.has('src/main.go')).toBe(true);
    expect(normalizeFileLookupPath('workspace:./src/main.go')).toBe('src/main.go');

    const merged = mergeFileContentPages(
      {
        session_id: 'ses_1',
        rel_path: 'big.log',
        resolved_target: 'workspace:big.log',
        content: 'line1\nline2',
        version: 'sha256:v1',
        total_lines: 4,
        start_line: 1,
        end_line: 2,
        next_offset: 3,
        size_bytes: 30,
        is_binary: false,
        truncated: true,
        wrapped_long_lines: true,
      },
      {
        session_id: 'ses_1',
        rel_path: 'big.log',
        resolved_target: 'workspace:big.log',
        content: 'line3\nline4',
        version: 'sha256:v1',
        total_lines: 4,
        start_line: 3,
        end_line: 4,
        next_offset: 0,
        size_bytes: 30,
        is_binary: false,
        truncated: false,
      }
    );
    expect(merged.start_line).toBe(1);
    expect(merged.end_line).toBe(4);
    expect(merged.content).toBe('line1\nline2\nline3\nline4');
    expect(merged.wrapped_long_lines).toBe(true);
  });

  it('renders scratch annotation with quick project bind trigger and missing workspace prompt in FilesPanel', () => {
    const scratchStatus: DTO.WorkspaceStatus = {
      session_id: 'ses_1',
      bound: false,
      source: 'scratch',
      root_path: '/tmp/eri/scratch/ses_1',
      dir_ready: false,
      dedicated: false,
      blocking_reason: '',
      binding: null,
    };
    const scratchHtml = renderWithWorkbench(
      {
        activeSession: {
          ...EMPTY_DRAFT_SESSION,
          id: 'ses_1',
          projectId: 'prj_1',
          bindingMode: 'scratch',
          workspaceStatus: scratchStatus,
        },
        sessionWorkspaces: { ses_1: scratchStatus },
      },
      <FilesPanel />
    );
    expect(scratchHtml).toContain('data-testid="files-workspace-bar"');
    expect(scratchHtml).toContain('data-workspace-source="scratch"');
    expect(scratchHtml).toContain('会话草稿目录 (scratch)');
    expect(scratchHtml).toContain('绑定项目目录');

    const missingStatus: DTO.WorkspaceStatus = {
      session_id: 'ses_2',
      bound: true,
      source: 'session',
      root_path: '/tmp/missing-wt',
      dir_ready: false,
      dedicated: true,
      blocking_reason: 'dedicated_workspace_missing',
      binding: null,
    };
    const missingHtml = renderWithWorkbench(
      {
        activeSession: {
          ...EMPTY_DRAFT_SESSION,
          id: 'ses_2',
          projectId: 'prj_1',
          bindingMode: 'worktree_missing',
          worktreePath: '/tmp/missing-wt',
          workspaceStatus: missingStatus,
        },
        sessionWorkspaces: { ses_2: missingStatus },
      },
      <FilesPanel />
    );
    expect(missingHtml).toContain('data-testid="files-missing-workspace"');
    expect(missingHtml).toContain('会话专用目录在磁盘缺失');
    expect(missingHtml).toContain('重绑或解绑目录');
  });
});

describe('Inline read / write / edit tool rendering (#7 §2.2 / U3 / U7)', () => {
  it('adapts real backend read, write (created/overwritten), edit (unified diff), and tool errors accurately', () => {
    const longContent = Array.from({ length: 14 }, (_, i) => `export const line${i + 1} = ${i + 1};`).join('\n') + '\n';
    const messages = buildDialogueMessages(
      'ses_1',
      [
        {
          id: 'msg_a1',
          session_id: 'ses_1',
          seq: 1,
          run_id: 'run_1',
          step_no: 1,
          role: 'assistant',
          content: [
            {
              type: 'tool_use',
              tool_use_id: 'tu_read',
              tool_name: 'read',
              tool_input: { path: 'src/app.ts', offset: 1, limit: 50 },
            },
            {
              type: 'tool_use',
              tool_use_id: 'tu_write',
              tool_name: 'write',
              tool_input: { path: 'src/new_file.ts', content: longContent, create_only: true },
            },
            {
              type: 'tool_use',
              tool_use_id: 'tu_edit',
              tool_name: 'edit',
              tool_input: { path: 'src/app.ts', old_text: 'const v = 1;', new_text: 'const v = 2;' },
            },
            {
              type: 'tool_use',
              tool_use_id: 'tu_edit_err',
              tool_name: 'edit',
              tool_input: { path: 'src/app.ts', old_text: 'missing', new_text: 'x' },
            },
          ],
          created_at: '2026-12-15T10:00:00Z',
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
        },
        {
          id: 'msg_tr1',
          session_id: 'ses_1',
          seq: 2,
          run_id: 'run_1',
          step_no: 1,
          role: 'tool_result',
          content: [
            {
              type: 'tool_result',
              tool_use_id: 'tu_read',
              tool_output:
                'target: workspace:src/app.ts\nversion: sha256:aaa\nlines: 1-40 / 80 (truncated; pass offset=41 to continue)\n---\nconst v = 1;\n',
            },
            {
              type: 'tool_result',
              tool_use_id: 'tu_write',
              tool_output:
                'status: created\ntarget: workspace:src/new_file.ts\nversion: sha256:bbb\nbytes_written: 320\nlines: 14\nedit_diff_ref: diff:create:111\ndiff_summary: +14/-0 lines',
            },
            {
              type: 'tool_result',
              tool_use_id: 'tu_edit',
              tool_output:
                'status: edited\ntarget: workspace:src/app.ts\nversion: sha256:ccc\nreplacements: 1\nedit_diff_ref: diff:edit:222\ndiff_summary: +1/-1 lines\n---\n--- a/src/app.ts\n+++ b/src/app.ts\n@@ -1,3 +1,3 @@\n // header\n-const v = 1;\n+const v = 2;\n // footer\n',
            },
            {
              type: 'tool_result',
              tool_use_id: 'tu_edit_err',
              tool_output: 'old_text was not found in workspace:src/app.ts',
              is_error: true,
            },
          ],
          created_at: '2026-12-15T10:00:01Z',
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
        },
      ],
      [],
      [],
      {},
      []
    );

    const actions = messages[0].actions ?? [];
    expect(actions).toHaveLength(4);

    // read
    expect(actions[0].toolName).toBe('read');
    expect(actions[0].category).toBe('read_only');
    expect(actions[0].readMeta).toMatchObject({
      path: 'src/app.ts',
      startLine: 1,
      endLine: 40,
      totalLines: 80,
      truncated: true,
      nextOffset: 41,
    });

    // write (new file -> silent <File /> with 14 lines > 10 line fold threshold)
    expect(actions[1].diff).toMatchObject({
      filePath: 'src/new_file.ts',
      operation: 'write',
      isNewFile: true,
      addedLines: 14,
      removedLines: 0,
      oldContent: '',
    });

    // edit (reconstructed single-hunk context from unified diff)
    expect(actions[2].diff).toMatchObject({
      filePath: 'src/app.ts',
      operation: 'edit',
      isNewFile: false,
      addedLines: 1,
      removedLines: 1,
      oldContent: '// header\nconst v = 1;\n// footer\n',
      newContent: '// header\nconst v = 2;\n// footer\n',
    });

    // failed edit must NOT attach a fake diff
    expect(actions[3].isError).toBe(true);
    expect(actions[3].diff).toBeUndefined();

    // Render read disclosure row
    const readHtml = renderWithWorkbench(
      {},
      <GenericActionCard action={actions[0]} session={makeWorkbench().activeSession} />
    );
    expect(readHtml).toContain('已读取 app.ts');
    expect(readHtml).toContain('L1–40 / 80');
    expect(readHtml).toContain('aria-expanded="false"');

    // Render silent <File /> card for >10-line write
    const writeHtml = renderWithWorkbench(
      {},
      <InlineActionDiffCard action={actions[1]} session={makeWorkbench().activeSession} />
    );
    expect(writeHtml).toContain('data-render-mode="file"');
    expect(writeHtml).toContain('已创建');
    expect(writeHtml).toContain('new_file.ts');
    expect(writeHtml).toContain('展开全部 14 行');
    expect(writeHtml).toContain('max-height:194px');
    expect(writeHtml).not.toContain('>Split<');

    // Render <MultiFileDiff /> card for edit with Split / Unified toggle
    const editHtml = renderWithWorkbench(
      {},
      <InlineActionDiffCard action={actions[2]} session={makeWorkbench().activeSession} />
    );
    expect(editHtml).toContain('data-render-mode="diff"');
    expect(editHtml).toContain('已修改');
    expect(editHtml).toContain('app.ts');
    expect(editHtml).toContain('>Split<');
    expect(editHtml).toContain('在 Files 中查看');

    // Render failed edit via ActionSlotDispatcher -> falls back to GenericActionCard
    const errorSlotHtml = renderWithWorkbench(
      {
        packs: [
          {
            id: 'coding',
            name: 'Coding Pack',
            tagline: '',
            description: '',
            category: 'builtin',
            backendModules: ['pkg/modules/workspace'],
            contributedSlots: ['message-renderer'],
            messageRenderers: {
              edit: () => <div>SHOULD_NOT_RENDER_ON_ERROR</div>,
            },
          },
        ],
      },
      <ActionSlotDispatcher action={actions[3]} session={makeWorkbench().activeSession} />
    );
    expect(errorSlotHtml).toContain('修改失败 · app.ts');
    expect(errorSlotHtml).not.toContain('SHOULD_NOT_RENDER_ON_ERROR');

    // Consecutive read actions collapse into quiet single-line summary
    const groupedHtml = renderWithWorkbench(
      {},
      <TurnActionsList
        actions={[actions[0], { ...actions[0], id: 'read_2', targetPath: 'src/other.ts' }]}
        session={makeWorkbench().activeSession}
      />
    );
    expect(groupedHtml).toContain('已读取 2 个文件');
  });

  it('keeps distinct ActionDiff IDs across forked multi-turn calls reusing tool_use_id=call_0 and strips canonical file: prefixes (P1-5, P2-2)', () => {
    const msgs = buildDialogueMessages(
      'ses_forked',
      [
        {
          id: 'msg_fork_1',
          session_id: 'ses_forked',
          seq: 1,
          step_no: 0,
          role: 'assistant',
          content: [
            {
              type: 'tool_use',
              tool_use_id: 'call_0',
              tool_name: 'write',
              tool_input: { path: 'file:/tmp/demo/first.ts', content: 'export const a = 1;\n' },
            },
          ],
          created_at: '2026-12-15T10:00:00Z',
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
        },
        {
          id: 'msg_fork_1_res',
          session_id: 'ses_forked',
          seq: 2,
          step_no: 0,
          role: 'tool_result',
          content: [
            {
              type: 'tool_result',
              tool_use_id: 'call_0',
              tool_name: 'write',
              tool_output: 'status: ok\ntarget: file:/tmp/demo/first.ts\ncreated: true\n',
            },
          ],
          created_at: '2026-12-15T10:00:01Z',
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
        },
        {
          id: 'msg_fork_2',
          session_id: 'ses_forked',
          seq: 3,
          step_no: 0,
          role: 'assistant',
          content: [
            {
              type: 'tool_use',
              tool_use_id: 'call_0',
              tool_name: 'write',
              tool_input: { path: 'file:~/notes/second.md', content: '# second\n' },
            },
          ],
          created_at: '2026-12-15T10:01:00Z',
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
        },
        {
          id: 'msg_fork_2_res',
          session_id: 'ses_forked',
          seq: 4,
          step_no: 0,
          role: 'tool_result',
          content: [
            {
              type: 'tool_result',
              tool_use_id: 'call_0',
              tool_name: 'write',
              tool_output: 'status: ok\ntarget: file:~/notes/second.md\ncreated: true\n',
            },
          ],
          created_at: '2026-12-15T10:01:01Z',
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
        },
      ],
      [],
      [],
      {},
      []
    );

    const diff1 = msgs[0]?.actions?.[0]?.diff;
    const diff2 = msgs[1]?.actions?.[0]?.diff;
    expect(diff1).toBeDefined();
    expect(diff2).toBeDefined();
    expect(diff1?.actionId).toBe('msg_fork_1:tool:0');
    expect(diff2?.actionId).toBe('msg_fork_2:tool:0');
    expect(diff1?.actionId).not.toBe(diff2?.actionId);
    expect(diff1?.filePath).toBe('/tmp/demo/first.ts');
    expect(diff2?.filePath).toBe('~/notes/second.md');

    expect(stripWorkspaceTargetPrefix('workspace:src/main.go')).toBe('src/main.go');
    expect(stripWorkspaceTargetPrefix('file:/etc/hosts')).toBe('/etc/hosts');
    expect(stripWorkspaceTargetPrefix('file:///etc/hosts')).toBe('/etc/hosts');
    expect(stripWorkspaceTargetPrefix('file:~/todo.md')).toBe('~/todo.md');
    expect(stripWorkspaceTargetPrefix('dir/file:v1.txt')).toBe('dir/file:v1.txt');
    expect(normalizeFileLookupPath('file:/etc/hosts')).toBe('/etc/hosts');
  });
});

describe('Pure dialogue zero-sidebar unmount (U1) and lazy-load guard (U5)', () => {
  it('unmounts right sidebar DOM and never triggers Files or Diff lazy loaders on pure dialogue first screen', () => {
    const filesRenderSpy = vi.fn(() => <div>LAZY_FILES_LOADED</div>);
    const diffRenderSpy = vi.fn(() => <div>LAZY_DIFF_LOADED</div>);

    const probePack: PackDefinition = {
      id: 'coding',
      name: 'Coding Pack',
      tagline: '',
      description: '',
      category: 'builtin',
      backendModules: ['pkg/modules/workspace'],
      contributedSlots: ['sidebar', 'message-renderer'],
      sidebarViews: [{ id: 'files', title: 'Files', render: filesRenderSpy }],
      messageRenderers: {
        write: diffRenderSpy,
        edit: diffRenderSpy,
      },
    };

    const readAction: ActionItem = {
      id: 'act_r1',
      toolName: 'read',
      category: 'read_only',
      state: 'ACCEPTED',
      title: 'read · README.md',
      targetPath: 'README.md',
      argsSummary: 'README.md',
      argsJson: { path: 'README.md' },
      readMeta: { path: 'README.md', startLine: 1, endLine: 20, totalLines: 20 },
    };

    const pureChatHtml = renderWithWorkbench(
      {
        packs: [probePack],
        enabledPacks: { coding: true, inspector: false, automation: false },
        rightSidebarCollapsed: true,
        activeMessages: [
          {
            id: 'm1',
            sessionId: 'ses_1',
            role: 'assistant',
            stepNumber: 1,
            timestamp: '10:00',
            content: '纯对话回复内容',
            actions: [readAction],
          },
        ],
      },
      <AppShell />
    );

    // U1: zero right-sidebar DOM when collapsed
    expect(pureChatHtml).not.toContain('aria-label="侧栏视图"');
    expect(pureChatHtml).not.toContain('LAZY_FILES_LOADED');
    // U5: neither Files nor Diff lazy renderer invoked on pure dialogue with read action
    expect(filesRenderSpy).not.toHaveBeenCalled();
    expect(diffRenderSpy).not.toHaveBeenCalled();
    // Single concise sidebar re-open button is shown in TopBar because Files is ready
    expect(pureChatHtml).toContain('Files');

    // Expanding sidebar mounts Files view cleanly
    const expandedHtml = renderWithWorkbench(
      {
        packs: [probePack],
        enabledPacks: { coding: true, inspector: false, automation: false },
        rightSidebarCollapsed: false,
      },
      <AppShell />
    );
    expect(expandedHtml).toContain('aria-label="侧栏视图"');
    expect(expandedHtml).toContain('LAZY_FILES_LOADED');
    expect(filesRenderSpy).toHaveBeenCalledTimes(1);
  });
});
