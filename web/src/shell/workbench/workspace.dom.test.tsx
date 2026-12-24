// @vitest-environment happy-dom
import React, { act, useRef, useSyncExternalStore } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError } from '../../api/transport';
import type * as DTO from '../../api/types';
import {
  WorkbenchStateContext,
  useWorkbench,
  type ActionItem,
  type Session,
  type WorkbenchStateContextValue,
} from '../../types/eri';
import { WorkbenchProvider } from '../../App';
import { WorkspaceHeaderCapsule } from '../WorkspaceControls';
import { ActionSlotDispatcher } from '../dialogue/ActionBlocks';
import { DEFAULT_SIDEBAR_PREFS, EMPTY_DRAFT_SESSION, EMPTY_GROUPED_MODELS } from './defaults';
import { WorkbenchController } from './controller';

// React 19 act environment flag for createRoot + act in Vitest
(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

/* ============================================================================
 * Lightweight mock for @pierre/trees & @pierre/diffs in happy-dom
 * (avoids Shadow DOM / Shiki WASM worker startup while preserving real
 *  useFileTree / useFileTreeSelector / resetPaths / select semantics)
 * ============================================================================ */
const treeListeners = new Set<() => void>();
const selectedPathsByModel = new WeakMap<object, string[]>();
const pathsByModel = new WeakMap<object, string[]>();
const searchByModel = new WeakMap<object, string>();
const selectSpy = vi.fn();

vi.mock('@pierre/trees', () => ({
  prepareFileTreeInput: (paths: string[]) => ({ paths: [...paths] }),
  themeToTreeStyles: () => ({}),
}));

vi.mock('@pierre/trees/react', () => {
  const createModel = (initialPaths: string[], initialSelected: string[]) => {
    const model = {
      getSelectedPaths: () => selectedPathsByModel.get(model) ?? [],
      getFocusedPath: () => null as string | null,
      getSearchValue: () => searchByModel.get(model) ?? '',
      setSearch: (v: string) => {
        searchByModel.set(model, v);
        treeListeners.forEach((fn) => fn());
      },
      closeSearch: () => {
        searchByModel.set(model, '');
        treeListeners.forEach((fn) => fn());
      },
      resetPaths: ({ preparedInput }: { preparedInput: { paths: string[] } }) => {
        pathsByModel.set(model, [...preparedInput.paths]);
        selectedPathsByModel.set(model, []);
        treeListeners.forEach((fn) => fn());
      },
      getItem: (path: string) => {
        const current = pathsByModel.get(model) ?? [];
        if (!current.includes(path)) return null;
        return {
          isDirectory: () => path.endsWith('/'),
          select: () => {
            selectSpy(path);
            selectedPathsByModel.set(model, [path]);
            treeListeners.forEach((fn) => fn());
          },
        };
      },
      scrollToPath: vi.fn(),
    };
    pathsByModel.set(model, [...initialPaths]);
    selectedPathsByModel.set(model, [...initialSelected]);
    searchByModel.set(model, '');
    return model;
  };

  return {
    useFileTree: (opts: {
      preparedInput: { paths: string[] };
      initialSelectedPaths?: string[];
    }) => {
      const ref = useRef<ReturnType<typeof createModel> | null>(null);
      if (!ref.current) {
        ref.current = createModel(
          opts.preparedInput.paths,
          opts.initialSelectedPaths ?? []
        );
      }
      return { model: ref.current };
    },
    useFileTreeSelector: <T,>(model: unknown, selector: (m: unknown) => T): T =>
      useSyncExternalStore(
        (listener) => {
          treeListeners.add(listener);
          return () => treeListeners.delete(listener);
        },
        () => selector(model),
        () => selector(model)
      ),
    FileTree: ({ model }: { model: ReturnType<typeof createModel> }) => {
      const paths = pathsByModel.get(model) ?? [];
      const selected = model.getSelectedPaths()[0] ?? '';
      return (
        <div data-testid="mock-file-tree" data-selected-path={selected}>
          {paths.map((p) => (
            <button
              key={p}
              type="button"
              data-testid={`tree-node-${p}`}
              data-selected={selected === p ? 'true' : undefined}
              onClick={() => model.getItem(p)?.select()}
            >
              {p}
            </button>
          ))}
        </div>
      );
    },
  };
});

vi.mock('@pierre/diffs/react', () => ({
  File: ({ file }: { file: { name: string; contents: string } }) => (
    <pre data-testid="mock-pierre-file" data-file-name={file.name}>
      {file.contents}
    </pre>
  ),
  MultiFileDiff: ({
    oldFile,
    newFile,
  }: {
    oldFile: { name: string; contents: string };
    newFile: { name: string; contents: string };
  }) => (
    <div data-testid="mock-pierre-diff" data-file-name={newFile.name}>
      <span data-testid="diff-old">{oldFile.contents}</span>
      <span data-testid="diff-new">{newFile.contents}</span>
    </div>
  ),
}));

import { FilesPanel, type FilesWorkspaceApi } from '../../modules/coding/FilesPanel';

/* ============================================================================
 * Helpers: FakeEventSource + JSON response + mounted root harness
 * ============================================================================ */
let domInstanceCounter = 0;

class FakeEventSource extends EventTarget {
  static CLOSED = 2;
  static instances: FakeEventSource[] = [];
  readyState = 1;
  readonly url: string;
  onopen: ((ev: Event) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;

  constructor(url: string) {
    super();
    this.url = url;
    FakeEventSource.instances.push(this);
  }

  emit(type: string, payload: unknown): void {
    this.dispatchEvent(new MessageEvent(type, { data: JSON.stringify(payload) }));
  }

  close(): void {
    this.readyState = FakeEventSource.CLOSED;
  }
}

function jsonResponse(
  body: unknown,
  opts: { status?: number; instanceId?: string; seq?: number } = {}
): Response {
  const { status = 200, instanceId = 'eb_dom', seq = 1 } = opts;
  const headers = {
    'Content-Type': 'application/json',
    'X-Eri-Event-Instance': instanceId,
    'X-Eri-Snapshot-Seq': String(seq),
  };
  return status === 204
    ? new Response(null, { status, headers })
    : new Response(JSON.stringify(body), { status, headers });
}

function pageBody<T>(items: T[]): DTO.Page<T> {
  return { items, next_marker: '', has_more: false };
}

async function flushMicrotasks(rounds = 10): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await Promise.resolve();
  }
}

function setNativeInputValue(input: HTMLInputElement, value: string): void {
  const proto = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value');
  proto?.set?.call(input, value);
  input.dispatchEvent(new Event('input', { bubbles: true }));
}

function makeBaseContext(
  overrides: Partial<WorkbenchStateContextValue> = {}
): WorkbenchStateContextValue {
  const activeSession: Session = overrides.activeSession ?? {
    ...EMPTY_DRAFT_SESSION,
    id: 'ses_A',
    projectId: 'prj_A',
    title: '会话 A',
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
    refreshActiveWorkspace: vi.fn(async () => null),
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
    resolveUnknownAction: vi.fn(),
    forkSessionFromStep: vi.fn(),
    packs: [],
    enabledPacks: { coding: true, inspector: false, automation: false },
    togglePack: vi.fn(),
    applyPackPreset: vi.fn(),
    sidebarPrefs: DEFAULT_SIDEBAR_PREFS,
    setSidebarViewVisible: vi.fn(),
    moveSidebarView: vi.fn(),
    rightSidebarCollapsed: false,
    setRightSidebarCollapsed: vi.fn(),
    activeSidebarTabId: 'files',
    setActiveSidebarTabId: vi.fn(),
    focusedDiffActionId: null,
    focusedFilePath: null,
    filesInspectRequest: null,
    consumeFilesInspectRequest: vi.fn(),
    setFocusedDiffActionId: vi.fn(),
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

let container: HTMLDivElement;
let root: Root;

beforeEach(() => {
  selectSpy.mockReset();
  FakeEventSource.instances = [];
  container = document.createElement('div');
  document.body.appendChild(container);
  root = createRoot(container);
  if (typeof globalThis.ResizeObserver === 'undefined') {
    vi.stubGlobal(
      'ResizeObserver',
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      }
    );
  }
});

afterEach(async () => {
  await act(async () => {
    root.unmount();
  });
  container.remove();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe('WorkspaceHeaderCapsule mounted interactions via real WorkbenchProvider', () => {
  it('isolates controlled target open from activeSession and preserves edit draft across SSE streaming', async () => {
    const instanceId = `eb_dom_${++domInstanceCounter}`;
    let projABoundDir: string | null = '/Users/dev/proj-a';
    const projBBoundDir = '/Users/dev/proj-b';

    const makeProjectStatus = (pid: string, dir: string | null): DTO.WorkspaceStatus =>
      dir
        ? {
            project_id: pid,
            bound: true,
            source: 'project',
            root_path: dir,
            dir_ready: true,
            dedicated: false,
            blocking_reason: '',
            binding: {
              scope: 'project',
              scope_id: pid,
              project_id: pid,
              root_path: dir,
              created_at: '2026-12-15T10:00:00Z',
              updated_at: '2026-12-15T10:00:00Z',
            },
          }
        : {
            project_id: pid,
            bound: false,
            source: '',
            root_path: '',
            dir_ready: false,
            dedicated: false,
            blocking_reason: 'workspace_unbound',
            binding: null,
          };

    const makeSessionAStatus = (): DTO.WorkspaceStatus =>
      projABoundDir
        ? {
            session_id: 'ses_A',
            bound: true,
            source: 'project',
            root_path: projABoundDir,
            dir_ready: true,
            dedicated: false,
            blocking_reason: '',
            binding: makeProjectStatus('prj_A', projABoundDir).binding,
          }
        : {
            session_id: 'ses_A',
            bound: false,
            source: 'scratch',
            root_path: '/tmp/eri/scratch/ses_A',
            dir_ready: false,
            dedicated: false,
            blocking_reason: '',
            binding: null,
          };

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'http://127.0.0.1:8080');
      const method = (init?.method ?? 'GET').toUpperCase();

      if (url.pathname === '/api/capabilities') {
        return jsonResponse(
          {
            version: '0.1.0',
            webui_embedded: false,
            modules: ['core', 'pkg/modules/workspace'],
            packs: [],
          },
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/models') {
        return jsonResponse(EMPTY_GROUPED_MODELS, { instanceId, seq: 1 });
      }
      if (url.pathname === '/api/projects') {
        return jsonResponse(
          pageBody([
            { id: 'prj_A', name: '项目 A', repo_ref: '', metadata: {}, created_at: '2026-12-15T10:00:00Z', updated_at: '2026-12-15T10:00:00Z' },
            { id: 'prj_B', name: '项目 B', repo_ref: '', metadata: {}, created_at: '2026-12-15T10:00:00Z', updated_at: '2026-12-15T10:00:00Z' },
          ]),
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/sessions') {
        return jsonResponse(
          pageBody([
            {
              id: 'ses_A',
              project_id: 'prj_A',
              parent_session_id: '',
              forked_up_to_seq: 0,
              title: '会话 A',
              active_model: 'anthropic/claude-sonnet-4-5',
              thinking_level: '',
              paused: false,
              archived_at: null,
              version: 1,
              metadata: {},
              created_at: '2026-12-15T10:00:00Z',
              updated_at: '2026-12-15T10:00:00Z',
            },
          ]),
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/projects/prj_A/workspace' && method === 'GET') {
        return jsonResponse(makeProjectStatus('prj_A', projABoundDir), { instanceId, seq: 1 });
      }
      if (url.pathname === '/api/projects/prj_B/workspace' && method === 'GET') {
        return jsonResponse(makeProjectStatus('prj_B', projBBoundDir), { instanceId, seq: 1 });
      }
      if (url.pathname === '/api/projects/prj_A/workspace' && method === 'DELETE') {
        projABoundDir = null;
        return jsonResponse(null, { status: 204, instanceId, seq: 2 });
      }
      if (url.pathname === '/api/sessions/ses_A/workspace' && method === 'GET') {
        return jsonResponse(makeSessionAStatus(), { instanceId, seq: 1 });
      }
      if (url.pathname === '/api/sessions/ses_A/messages') {
        return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      }
      if (url.pathname === '/api/sessions/ses_A/runs') {
        return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      }
      if (url.pathname === '/api/sessions/ses_A/inbox') {
        return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      }
      return jsonResponse({ error: { code: 'not_found', message: url.pathname } }, { status: 404, instanceId, seq: 1 });
    });

    vi.stubGlobal('fetch', fetchMock);
    vi.stubGlobal('EventSource', FakeEventSource);

    const ctxRef: { current: WorkbenchStateContextValue | null } = { current: null };
    function ContextBridge() {
      ctxRef.current = useWorkbench();
      return <WorkspaceHeaderCapsule />;
    }

    await act(async () => {
      root.render(
        <WorkbenchProvider>
          <ContextBridge />
        </WorkbenchProvider>
      );
      await flushMicrotasks(14);
    });

    // Part 1 (P1-1): Open Project B from LeftNav menu while activeSession is ses_A (in Project A)
    await act(async () => {
      ctxRef.current?.openWorkspaceBinding?.({ scope: 'project', projectId: 'prj_B' });
      await flushMicrotasks();
    });

    const summaryB = document.body.querySelector('[data-testid="workspace-effective-summary"]');
    expect(summaryB?.textContent).toContain('项目 B');
    expect(summaryB?.textContent).toContain('/Users/dev/proj-b');
    expect(summaryB?.textContent).not.toContain('会话 A');
    expect(document.body.querySelector('[role="tablist"]')).toBeNull();

    // Close Project B dialog
    await act(async () => {
      ctxRef.current?.closeWorkspaceBinding?.();
      await flushMicrotasks();
    });

    const capsule = container.querySelector('[data-testid="workspace-header-capsule"]') as HTMLButtonElement;
    expect(capsule).toBeTruthy();
    await act(async () => {
      capsule.click();
      await flushMicrotasks();
    });

    expect(document.body.querySelector('[role="tablist"]')).toBeNull();
    expect(document.body.querySelector('#eri-workspace-root-path')).toBeNull();
    expect(document.body.textContent).not.toContain('解绑项目目录');

    const editToggle = document.body.querySelector(
      '[data-testid="workspace-edit-path-toggle"]'
    ) as HTMLButtonElement;
    expect(editToggle).toBeTruthy();

    await act(async () => {
      editToggle.click();
      await flushMicrotasks();
    });

    const input = document.body.querySelector('#eri-workspace-root-path') as HTMLInputElement;
    expect(input).toBeTruthy();
    await act(async () => {
      setNativeInputValue(input, '/Users/dev/new-path');
      await flushMicrotasks();
    });
    expect(input.value).toBe('/Users/dev/new-path');

    const es = FakeEventSource.instances[FakeEventSource.instances.length - 1];
    expect(es).toBeTruthy();
    await act(async () => {
      for (let i = 1; i <= 3; i++) {
        es.emit('run.stream', {
          type: 'run.stream',
          seq: i + 1,
          instance_id: instanceId,
          timestamp: '2026-12-15T10:01:00Z',
          session_id: 'ses_A',
          run_id: 'run_1',
          step_no: 1,
          stream: { type: 'text_delta', delta: `chunk-${i} ` },
        });
      }
      await flushMicrotasks();
    });

    expect((document.body.querySelector('#eri-workspace-root-path') as HTMLInputElement).value).toBe(
      '/Users/dev/new-path'
    );
    expect(
      document.body.querySelector('[data-testid="workspace-edit-path-toggle"]')?.textContent
    ).toContain('收起');
  });

  it('refreshes project workspace status on popover open so restored disk directory unlocks worktree creation', async () => {
    const instanceId = `eb_ws_refresh_${++domInstanceCounter}`;
    let diskReady = false;

    const makeProjectStatus = (): DTO.WorkspaceStatus => ({
      project_id: 'prj_A',
      bound: true,
      source: 'project',
      root_path: '/Users/dev/proj-a',
      dir_ready: diskReady,
      dedicated: false,
      blocking_reason: diskReady ? '' : 'workspace_missing',
      binding: {
        scope: 'project',
        scope_id: 'prj_A',
        project_id: 'prj_A',
        root_path: '/Users/dev/proj-a',
        created_at: '2026-12-15T10:00:00Z',
        updated_at: '2026-12-15T10:00:00Z',
      },
    });

    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://127.0.0.1:8080');
      if (url.pathname === '/api/capabilities') {
        return jsonResponse(
          { version: '0.1.0', webui_embedded: false, modules: ['core', 'pkg/modules/workspace'], packs: [] },
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/models') return jsonResponse(EMPTY_GROUPED_MODELS, { instanceId, seq: 1 });
      if (url.pathname === '/api/projects') {
        return jsonResponse(
          pageBody([
            { id: 'prj_A', name: '项目 A', repo_ref: '', metadata: {}, created_at: '2026-12-15T10:00:00Z', updated_at: '2026-12-15T10:00:00Z' },
          ]),
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/sessions') {
        return jsonResponse(
          pageBody([
            {
              id: 'ses_A',
              project_id: 'prj_A',
              parent_session_id: '',
              forked_up_to_seq: 0,
              title: '会话 A',
              active_model: 'anthropic/claude-sonnet-4-5',
              thinking_level: '',
              paused: false,
              archived_at: null,
              version: 1,
              metadata: {},
              created_at: '2026-12-15T10:00:00Z',
              updated_at: '2026-12-15T10:00:00Z',
            },
          ]),
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/projects/prj_A/workspace') {
        return jsonResponse(makeProjectStatus(), { instanceId, seq: 1 });
      }
      if (url.pathname === '/api/sessions/ses_A/workspace') {
        return jsonResponse({ ...makeProjectStatus(), session_id: 'ses_A' }, { instanceId, seq: 1 });
      }
      if (url.pathname === '/api/sessions/ses_A/messages') return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      if (url.pathname === '/api/sessions/ses_A/runs') return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      if (url.pathname === '/api/sessions/ses_A/inbox') return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      return jsonResponse({ error: { code: 'not_found', message: url.pathname } }, { status: 404, instanceId, seq: 1 });
    });

    vi.stubGlobal('fetch', fetchMock);
    vi.stubGlobal('EventSource', FakeEventSource);

    await act(async () => {
      root.render(
        <WorkbenchProvider>
          <WorkspaceHeaderCapsule />
        </WorkbenchProvider>
      );
      await flushMicrotasks(14);
    });

    const capsule = container.querySelector('[data-testid="workspace-header-capsule"]') as HTMLButtonElement;
    expect(capsule.getAttribute('data-workspace-state')).toBe('missing');

    diskReady = true;
    await act(async () => {
      capsule.click();
      await flushMicrotasks(14);
    });

    expect(capsule.getAttribute('data-workspace-state')).toBe('project');
    expect(document.body.querySelector('[data-testid="worktree-create-section"]')).toBeTruthy();
    expect(document.body.textContent).not.toContain('解绑项目目录');
  });

  it('pauses submit instead of redirecting to project scope when async refresh flips binding during editing', async () => {
    const instanceId = `eb_ws_drift_${++domInstanceCounter}`;
    let sessionDedicated = true;
    let delaySessionGet = false;
    let resolveDelayedGet: ((res: Response) => void) | null = null;
    const putCalls: string[] = [];

    const makeProjectStatus = (): DTO.WorkspaceStatus => ({
      project_id: 'prj_A',
      bound: true,
      source: 'project',
      root_path: '/Users/dev/demo',
      dir_ready: true,
      dedicated: false,
      blocking_reason: '',
      binding: {
        scope: 'project',
        scope_id: 'prj_A',
        project_id: 'prj_A',
        root_path: '/Users/dev/demo',
        created_at: '2026-12-15T10:00:00Z',
        updated_at: '2026-12-15T10:00:00Z',
      },
    });
    const makeSessionStatus = (): DTO.WorkspaceStatus =>
      sessionDedicated
        ? {
            session_id: 'ses_A',
            bound: true,
            source: 'session',
            root_path: '/Users/dev/garden',
            dir_ready: true,
            dedicated: true,
            blocking_reason: '',
            binding: {
              scope: 'session',
              scope_id: 'ses_A',
              session_id: 'ses_A',
              root_path: '/Users/dev/garden',
              created_at: '2026-12-15T10:00:00Z',
              updated_at: '2026-12-15T10:00:00Z',
            },
          }
        : { ...makeProjectStatus(), session_id: 'ses_A' };

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'http://127.0.0.1:8080');
      const method = (init?.method ?? 'GET').toUpperCase();
      if (method === 'PUT') {
        putCalls.push(url.pathname);
        return jsonResponse(makeProjectStatus(), { instanceId, seq: 3 });
      }
      if (url.pathname === '/api/capabilities') {
        return jsonResponse(
          { version: '0.1.0', webui_embedded: false, modules: ['core', 'pkg/modules/workspace'], packs: [] },
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/models') return jsonResponse(EMPTY_GROUPED_MODELS, { instanceId, seq: 1 });
      if (url.pathname === '/api/projects') {
        return jsonResponse(
          pageBody([
            { id: 'prj_A', name: '项目 A', repo_ref: '', metadata: {}, created_at: '2026-12-15T10:00:00Z', updated_at: '2026-12-15T10:00:00Z' },
          ]),
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/sessions') {
        return jsonResponse(
          pageBody([
            {
              id: 'ses_A',
              project_id: 'prj_A',
              parent_session_id: '',
              forked_up_to_seq: 0,
              title: '会话 A',
              active_model: 'anthropic/claude-sonnet-4-5',
              thinking_level: '',
              paused: false,
              archived_at: null,
              version: 1,
              metadata: {},
              created_at: '2026-12-15T10:00:00Z',
              updated_at: '2026-12-15T10:00:00Z',
            },
          ]),
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/projects/prj_A/workspace') {
        return jsonResponse(makeProjectStatus(), { instanceId, seq: 1 });
      }
      if (url.pathname === '/api/sessions/ses_A/workspace') {
        if (delaySessionGet) {
          delaySessionGet = false;
          return new Promise<Response>((resolve) => {
            resolveDelayedGet = resolve;
          });
        }
        return jsonResponse(makeSessionStatus(), { instanceId, seq: 1 });
      }
      if (url.pathname === '/api/sessions/ses_A/git/status') {
        return jsonResponse(
          {
            session_id: 'ses_A',
            is_git_repo: false,
            root_path: '/Users/dev/garden',
            repo_root: '',
            branch: '',
            head_sha: '',
            detached: false,
            is_worktree: false,
            managed_worktree: false,
            ahead: 0,
            behind: 0,
            clean: true,
            entries: [],
          },
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/sessions/ses_A/messages') return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      if (url.pathname === '/api/sessions/ses_A/runs') return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      if (url.pathname === '/api/sessions/ses_A/inbox') return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      return jsonResponse({ error: { code: 'not_found', message: url.pathname } }, { status: 404, instanceId, seq: 1 });
    });

    vi.stubGlobal('fetch', fetchMock);
    vi.stubGlobal('EventSource', FakeEventSource);

    await act(async () => {
      root.render(
        <WorkbenchProvider>
          <WorkspaceHeaderCapsule />
        </WorkbenchProvider>
      );
      await flushMicrotasks(16);
    });

    delaySessionGet = true;
    const capsule = container.querySelector('[data-testid="workspace-header-capsule"]') as HTMLButtonElement;
    await act(async () => {
      capsule.click();
      await flushMicrotasks(4);
    });

    const editToggle = document.body.querySelector(
      '[data-testid="workspace-edit-path-toggle"]'
    ) as HTMLButtonElement;
    expect(editToggle).toBeTruthy();
    await act(async () => {
      editToggle.click();
      await flushMicrotasks();
    });

    const input = document.body.querySelector('#eri-workspace-root-path') as HTMLInputElement;
    await act(async () => {
      setNativeInputValue(input, '/Users/dev/dedicated');
      await flushMicrotasks();
    });

    sessionDedicated = false;
    await act(async () => {
      resolveDelayedGet?.(jsonResponse(makeSessionStatus(), { instanceId, seq: 2 }));
      await flushMicrotasks(10);
    });

    expect(document.body.querySelector('[data-testid="workspace-binding-drift-warning"]')).toBeTruthy();
    const form = input.closest('form') as HTMLFormElement;
    const submitBtn = form.querySelector('button[type="submit"]') as HTMLButtonElement;
    expect(submitBtn.disabled).toBe(true);

    await act(async () => {
      form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      await flushMicrotasks(8);
    });
    expect(putCalls).toEqual([]);

    const syncBtn = document.body.querySelector(
      '[data-testid="workspace-sync-latest-btn"]'
    ) as HTMLButtonElement;
    expect(syncBtn).toBeTruthy();
    await act(async () => {
      syncBtn.click();
      await flushMicrotasks();
    });
    expect(document.body.querySelector('[data-testid="workspace-binding-drift-warning"]')).toBeNull();
  });

  it('drops stale open-time project GET that settles after saving a new project directory', async () => {
    const instanceId = `eb_ws_stale_get_${++domInstanceCounter}`;
    let currentDir = '/Users/dev/demo';
    let delayNextProjectGet = false;
    let resolveDelayedGet: ((res: Response) => void) | null = null;

    const makeProjectStatus = (dir: string): DTO.WorkspaceStatus => ({
      project_id: 'prj_A',
      bound: true,
      source: 'project',
      root_path: dir,
      dir_ready: true,
      dedicated: false,
      blocking_reason: '',
      binding: {
        scope: 'project',
        scope_id: 'prj_A',
        project_id: 'prj_A',
        root_path: dir,
        created_at: '2026-12-15T10:00:00Z',
        updated_at: '2026-12-15T10:00:00Z',
      },
    });

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'http://127.0.0.1:8080');
      const method = (init?.method ?? 'GET').toUpperCase();
      if (url.pathname === '/api/capabilities') {
        return jsonResponse(
          { version: '0.1.0', webui_embedded: false, modules: ['core', 'pkg/modules/workspace'], packs: [] },
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/models') return jsonResponse(EMPTY_GROUPED_MODELS, { instanceId, seq: 1 });
      if (url.pathname === '/api/projects') {
        return jsonResponse(
          pageBody([
            { id: 'prj_A', name: '项目 A', repo_ref: '', metadata: {}, created_at: '2026-12-15T10:00:00Z', updated_at: '2026-12-15T10:00:00Z' },
          ]),
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/sessions') return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      if (url.pathname === '/api/projects/prj_A/workspace' && method === 'GET') {
        if (delayNextProjectGet) {
          delayNextProjectGet = false;
          const staleDir = currentDir;
          return new Promise<Response>((resolve) => {
            resolveDelayedGet = (override?: Response) =>
              resolve(override ?? jsonResponse(makeProjectStatus(staleDir), { instanceId, seq: 1 }));
          });
        }
        return jsonResponse(makeProjectStatus(currentDir), { instanceId, seq: 1 });
      }
      if (url.pathname === '/api/projects/prj_A/workspace' && method === 'PUT') {
        const body = JSON.parse(String(init?.body ?? '{}')) as { root_path: string };
        currentDir = body.root_path;
        return jsonResponse(makeProjectStatus(currentDir), { instanceId, seq: 2 });
      }
      return jsonResponse({ error: { code: 'not_found', message: url.pathname } }, { status: 404, instanceId, seq: 1 });
    });

    vi.stubGlobal('fetch', fetchMock);
    vi.stubGlobal('EventSource', FakeEventSource);

    const ctxRef: { current: WorkbenchStateContextValue | null } = { current: null };
    function DraftBridge() {
      ctxRef.current = useWorkbench();
      return <WorkspaceHeaderCapsule />;
    }

    await act(async () => {
      root.render(
        <WorkbenchProvider>
          <DraftBridge />
        </WorkbenchProvider>
      );
      await flushMicrotasks(14);
    });

    await act(async () => {
      ctxRef.current?.startDraftSession?.('prj_A');
      await flushMicrotasks(6);
    });

    const capsule = container.querySelector('[data-testid="workspace-header-capsule"]') as HTMLButtonElement;
    expect(capsule.textContent).toContain('demo');

    delayNextProjectGet = true;
    await act(async () => {
      capsule.click();
      await flushMicrotasks(4);
    });

    const editToggle = document.body.querySelector(
      '[data-testid="workspace-edit-path-toggle"]'
    ) as HTMLButtonElement;
    await act(async () => {
      editToggle.click();
      await flushMicrotasks();
    });

    const input = document.body.querySelector('#eri-workspace-root-path') as HTMLInputElement;
    await act(async () => {
      setNativeInputValue(input, '/Users/dev/garden');
      await flushMicrotasks();
    });

    const submitBtn = input.closest('form')!.querySelector('button[type="submit"]') as HTMLButtonElement;
    await act(async () => {
      submitBtn.click();
      await flushMicrotasks(14);
    });

    expect(capsule.textContent).toContain('garden');

    await act(async () => {
      resolveDelayedGet?.(jsonResponse(makeProjectStatus('/Users/dev/demo'), { instanceId, seq: 1 }));
      await flushMicrotasks(12);
    });

    expect(capsule.textContent).toContain('garden');
    expect(capsule.textContent).not.toContain('demo');
  });
});

/* ============================================================================
 * Test Suite 2 (P0-2):
 * Real WorkbenchProvider (App.tsx) + FilesPanel.
 * Cross-slot "在 Files 中查看" navigation is one-shot consumable and completely
 * isolated from Toast auto-dismiss, unrelated notifications, and sidebar remounts.
 * ============================================================================ */
describe('FilesPanel cross-slot navigation & Toast isolation via real WorkbenchProvider (P0-2)', () => {
  it('stays on file tree after Toast auto-dismiss, unrelated notify(), and sidebar collapse/reopen, while allowing repeatable clicks', async () => {
    vi.useFakeTimers();
    const instanceId = `eb_nav_${++domInstanceCounter}`;

    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://127.0.0.1:8080');
      if (url.pathname === '/api/capabilities') {
        return jsonResponse(
          {
            version: '0.1.0',
            webui_embedded: false,
            modules: ['core', 'pkg/modules/workspace'],
            packs: [],
          },
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/models') return jsonResponse(EMPTY_GROUPED_MODELS, { instanceId, seq: 1 });
      if (url.pathname === '/api/projects') return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      if (url.pathname === '/api/sessions') {
        return jsonResponse(
          pageBody([
            {
              id: 'ses_nav',
              project_id: '',
              parent_session_id: '',
              forked_up_to_seq: 0,
              title: '导航测试会话',
              active_model: 'anthropic/claude-sonnet-4-5',
              thinking_level: '',
              paused: false,
              archived_at: null,
              version: 1,
              metadata: {},
              created_at: '2026-12-15T10:00:00Z',
              updated_at: '2026-12-15T10:00:00Z',
            },
          ]),
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/sessions/ses_nav/workspace') {
        return jsonResponse(
          {
            session_id: 'ses_nav',
            bound: true,
            source: 'project',
            root_path: '/Users/dev/proj-a',
            dir_ready: true,
            dedicated: false,
            blocking_reason: '',
            binding: null,
          },
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/sessions/ses_nav/messages') {
        return jsonResponse(
          pageBody([
            {
              id: 'msg_1',
              session_id: 'ses_nav',
              run_id: 'run_1',
              step_no: 1,
              seq: 1,
              role: 'assistant',
              content: [
                {
                  type: 'tool_use',
                  tool_use_id: 'tu_edit_1',
                  tool_name: 'edit',
                  tool_input: { path: 'src/app.ts', old_text: 'const x = 1;', new_text: 'const x = 2;' },
                },
              ],
              created_at: '2026-12-15T10:00:00Z',
              usage: null,
              cost: { status: 'unknown', cost_usd: null },
            },
            {
              id: 'msg_2',
              session_id: 'ses_nav',
              run_id: 'run_1',
              step_no: 1,
              seq: 2,
              role: 'tool_result',
              content: [
                {
                  type: 'tool_result',
                  tool_use_id: 'tu_edit_1',
                  tool_name: 'edit',
                  tool_output:
                    'status: ok\ntarget: workspace:src/app.ts\n---\n--- a/src/app.ts\n+++ b/src/app.ts\n@@ -1 +1 @@\n-const x = 1;\n+const x = 2;\n',
                },
              ],
              created_at: '2026-12-15T10:00:01Z',
              usage: null,
              cost: { status: 'unknown', cost_usd: null },
            },
          ]),
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/sessions/ses_nav/runs') {
        return jsonResponse(
          pageBody([
            {
              id: 'run_1',
              session_id: 'ses_nav',
              status: 'completed',
              current_step: 1,
              epoch: 1,
              created_at: '2026-12-15T10:00:00Z',
              updated_at: '2026-12-15T10:00:02Z',
            },
          ]),
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/runs/run_1/actions') {
        return jsonResponse(
          {
            run_id: 'run_1',
            actions: [
              {
                id: 'act_edit_1',
                session_id: 'ses_nav',
                run_id: 'run_1',
                step_no: 1,
                message_id: 'msg_1',
                action_index: 0,
                tool_use_id: 'tu_edit_1',
                tool_name: 'edit',
                side_effect: true,
                state: 'ACCEPTED',
                resolved_target: 'workspace:src/app.ts',
                result_is_error: false,
              },
            ],
          },
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/sessions/ses_nav/inbox') return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      return jsonResponse({ error: { code: 'not_found', message: url.pathname } }, { status: 404, instanceId, seq: 1 });
    });

    vi.stubGlobal('fetch', fetchMock);
    vi.stubGlobal('EventSource', FakeEventSource);

    const workspaceApi: FilesWorkspaceApi = {
      listProjectWorkspaceFiles: vi.fn(),
      readProjectWorkspaceFileContent: vi.fn(),
      listSessionWorkspaceFiles: vi.fn(async () => ({
        session_id: 'ses_nav',
        source: 'project' as const,
        root_path: '/Users/dev/proj-a',
        rel_path: '.',
        resolved_target: 'workspace:.',
        entries: [
          {
            rel_path: 'src/app.ts',
            resolved_target: 'workspace:src/app.ts',
            name: 'app.ts',
            is_dir: false,
            is_symlink: false,
            size_bytes: 32,
            mod_time: '2026-12-15T10:00:00Z',
          },
          {
            rel_path: 'src/other.ts',
            resolved_target: 'workspace:src/other.ts',
            name: 'other.ts',
            is_dir: false,
            is_symlink: false,
            size_bytes: 28,
            mod_time: '2026-12-15T10:00:00Z',
          },
        ],
        truncated: false,
      })),
      readSessionWorkspaceFileContent: vi.fn(async (_sid, q) => ({
        session_id: 'ses_nav',
        source: 'project' as const,
        root_path: '/Users/dev/proj-a',
        rel_path: q.path,
        resolved_target: `workspace:${q.path}`,
        content: `// content of ${q.path}\n`,
        start_line: 1,
        end_line: 1,
        total_lines: 1,
        truncated: false,
        next_offset: 0,
        size_bytes: 24,
        is_binary: false,
        version: `sha256:${q.path}`,
      })),
    };

    const ctxRef: { current: WorkbenchStateContextValue | null } = { current: null };
    function FilesNavView() {
      const ctx = useWorkbench();
      ctxRef.current = ctx;
      return !ctx.rightSidebarCollapsed ? <FilesPanel workspaceApi={workspaceApi} /> : null;
    }

    await act(async () => {
      root.render(
        <WorkbenchProvider>
          <FilesNavView />
        </WorkbenchProvider>
      );
      await flushMicrotasks(16);
    });

    // Pure dialogue starts collapsed (U1)
    expect(ctxRef.current?.rightSidebarCollapsed).toBe(true);
    expect(container.querySelector('[data-testid="files-panel"]')).toBeNull();

    // 1. Trigger real App.tsx inspectActionInFiles -> opens FilesPanel on Action Diff tab + Toast
    await act(async () => {
      ctxRef.current?.inspectActionInFiles('act_edit_1', 'src/app.ts');
      await flushMicrotasks(12);
    });

    const getTab = (label: string) =>
      Array.from(container.querySelectorAll('[role="tab"]')).find((el) =>
        el.textContent?.includes(label)
      ) as HTMLButtonElement | undefined;

    expect(ctxRef.current?.toastMessage).toContain('act_edit_1');
    expect(getTab('Action Diff')?.getAttribute('aria-selected')).toBe('true');

    // 2. Switch to 「文件树」 tab and select src/other.ts
    await act(async () => {
      getTab('文件树')?.click();
      await flushMicrotasks(10);
    });
    expect(getTab('文件树')?.getAttribute('aria-selected')).toBe('true');

    const otherNode = container.querySelector('[data-testid="tree-node-src/other.ts"]') as HTMLButtonElement;
    expect(otherNode).toBeTruthy();
    await act(async () => {
      otherNode.click();
      await flushMicrotasks(10);
    });
    expect(
      container.querySelector('[data-testid="mock-pierre-file"]')?.getAttribute('data-file-name')
    ).toBe('src/other.ts');

    // 3. Advance 3500ms -> real App.tsx Toast timer expires (toastMessage -> null); must NOT hijack back!
    await act(async () => {
      vi.advanceTimersByTime(3500);
      await flushMicrotasks();
    });
    expect(ctxRef.current?.toastMessage).toBeNull();
    expect(getTab('文件树')?.getAttribute('aria-selected')).toBe('true');
    expect(
      container.querySelector('[data-testid="mock-pierre-file"]')?.getAttribute('data-file-name')
    ).toBe('src/other.ts');

    // 4. Fire unrelated notify('已切换模型') and let it expire -> still stays on file tree & src/other.ts
    await act(async () => {
      ctxRef.current?.notify('已切换模型');
      await flushMicrotasks();
    });
    expect(ctxRef.current?.toastMessage).toBe('已切换模型');
    expect(getTab('文件树')?.getAttribute('aria-selected')).toBe('true');

    await act(async () => {
      vi.advanceTimersByTime(3500);
      await flushMicrotasks();
    });
    expect(getTab('文件树')?.getAttribute('aria-selected')).toBe('true');
    expect(
      container.querySelector('[data-testid="mock-pierre-file"]')?.getAttribute('data-file-name')
    ).toBe('src/other.ts');

    // 5. Collapse sidebar (U1 unmount) and reopen -> defaults to 「文件树」, NOT stale Action Diff
    await act(async () => {
      ctxRef.current?.setRightSidebarCollapsed(true);
      await flushMicrotasks();
    });
    expect(container.querySelector('[data-testid="files-panel"]')).toBeNull();

    await act(async () => {
      ctxRef.current?.setRightSidebarCollapsed(false);
      await flushMicrotasks(12);
    });
    expect(getTab('文件树')?.getAttribute('aria-selected')).toBe('true');

    // 6. Clicking "在 Files 中查看" again on the SAME actionId still navigates cleanly
    await act(async () => {
      ctxRef.current?.inspectActionInFiles('act_edit_1', 'src/app.ts');
      await flushMicrotasks(10);
    });
    expect(getTab('Action Diff')?.getAttribute('aria-selected')).toBe('true');
  });
});

/* ============================================================================
 * Test Suite 3 (P1-2, P1-3, P1-4, P2-1):
 * - Live multi-tool SSE step error falls back before tool_result arrives
 * - FilesPanel cross-version "加载更多" reloads from offset=1 instead of dropping L1..500
 * - FilesPanel 422 missing workspace keeps loading while refreshing & terminates on transient failure
 * ============================================================================ */
describe('FilesPanel pagination, 422 recovery & multi-tool SSE error (P1-2, P1-3, P1-4, P2-1)', () => {
  it('reloads from offset 1 when file version changes during load-more and syncs tree highlight after async resetPaths', async () => {
    const readCalls: Array<{ path: string; offset?: number }> = [];
    let pageCalls = 0;

    const workspaceApi: FilesWorkspaceApi = {
      listProjectWorkspaceFiles: vi.fn(),
      readProjectWorkspaceFileContent: vi.fn(),
      listSessionWorkspaceFiles: vi.fn(async () => ({
        session_id: 'ses_A',
        source: 'project' as const,
        root_path: '/Users/dev/proj-a',
        rel_path: '.',
        resolved_target: 'workspace:.',
        entries: [
          {
            rel_path: 'big.ts',
            resolved_target: 'workspace:big.ts',
            name: 'big.ts',
            is_dir: false,
            is_symlink: false,
            size_bytes: 20480,
            mod_time: '2026-12-15T10:00:00Z',
          },
        ],
        truncated: false,
      })),
      readSessionWorkspaceFileContent: vi.fn(async (_sid, q) => {
        readCalls.push({ path: q.path, offset: q.offset });
        pageCalls += 1;
        if (pageCalls === 1) {
          return {
            session_id: 'ses_A',
            source: 'project' as const,
            root_path: '/Users/dev/proj-a',
            rel_path: 'big.ts',
            resolved_target: 'workspace:big.ts',
            content: 'v1-line-1\nv1-line-2\n',
            start_line: 1,
            end_line: 500,
            total_lines: 1000,
            truncated: true,
            next_offset: 501,
            size_bytes: 20480,
            is_binary: false,
            version: 'sha256:v1',
          };
        }
        if (q.offset === 501) {
          return {
            session_id: 'ses_A',
            source: 'project' as const,
            root_path: '/Users/dev/proj-a',
            rel_path: 'big.ts',
            resolved_target: 'workspace:big.ts',
            content: 'v2-line-501\n',
            start_line: 501,
            end_line: 1000,
            total_lines: 1000,
            truncated: false,
            next_offset: 0,
            size_bytes: 20500,
            is_binary: false,
            version: 'sha256:v2',
          };
        }
        return {
          session_id: 'ses_A',
          source: 'project' as const,
          root_path: '/Users/dev/proj-a',
          rel_path: 'big.ts',
          resolved_target: 'workspace:big.ts',
          content: 'v2-line-1\nv2-line-2\n',
          start_line: 1,
          end_line: 500,
          total_lines: 1000,
          truncated: true,
          next_offset: 501,
          size_bytes: 20500,
          is_binary: false,
          version: 'sha256:v2',
        };
      }),
    };

    const ctx = makeBaseContext({
      sessionWorkspaces: {
        ses_A: {
          session_id: 'ses_A',
          bound: true,
          source: 'project',
          root_path: '/Users/dev/proj-a',
          dir_ready: true,
          dedicated: false,
          blocking_reason: '',
          binding: null,
        },
      },
    });

    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider value={ctx}>
          <FilesPanel workspaceApi={workspaceApi} />
        </WorkbenchStateContext.Provider>
      );
      await flushMicrotasks(10);
    });

    // P2-1: async resetPaths synced highlight to the auto-previewed file
    expect(selectSpy).toHaveBeenCalledWith('big.ts');
    expect(container.querySelector('[data-testid="mock-pierre-file"]')?.textContent).toContain(
      'v1-line-1'
    );

    // Click 「加载更多」 -> encounters version v2 -> must auto-reload from offset 1
    const loadMoreBtn = Array.from(container.querySelectorAll('button')).find((b) =>
      b.textContent?.includes('加载更多')
    ) as HTMLButtonElement;
    expect(loadMoreBtn).toBeTruthy();

    await act(async () => {
      loadMoreBtn.click();
      await flushMicrotasks(10);
    });

    expect(readCalls).toEqual([
      { path: 'big.ts', offset: 1 },
      { path: 'big.ts', offset: 501 },
      { path: 'big.ts', offset: 1 },
    ]);
    const previewText = container.querySelector('[data-testid="mock-pierre-file"]')?.textContent ?? '';
    expect(previewText).toContain('v2-line-1');
    expect(previewText).not.toContain('v2-line-501');
  });

  it('never flashes empty-dir on 422 workspace_missing while refreshing and terminates cleanly if refresh fails (P1-4)', async () => {
    let resolveRefresh: ((val: DTO.WorkspaceStatus | null) => void) | null = null;
    const refreshMock = vi.fn(
      () =>
        new Promise<DTO.WorkspaceStatus | null>((resolve) => {
          resolveRefresh = resolve;
        })
    );

    const listMock = vi.fn(async () => {
      throw new ApiError(422, 'workspace_missing', 'directory missing on disk');
    });

    const workspaceApi: FilesWorkspaceApi = {
      listProjectWorkspaceFiles: vi.fn(),
      readProjectWorkspaceFileContent: vi.fn(),
      listSessionWorkspaceFiles: listMock,
      readSessionWorkspaceFileContent: vi.fn(),
    };

    const ctx = makeBaseContext({
      refreshActiveWorkspace: refreshMock,
      sessionWorkspaces: {
        ses_A: {
          session_id: 'ses_A',
          bound: true,
          source: 'project',
          root_path: '/Users/dev/deleted-dir',
          dir_ready: true,
          dedicated: false,
          blocking_reason: '',
          binding: null,
        },
      },
    });

    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider value={ctx}>
          <FilesPanel workspaceApi={workspaceApi} />
        </WorkbenchStateContext.Provider>
      );
      await flushMicrotasks(8);
    });

    // While refreshActiveWorkspace is in flight, must keep loading indicator and NEVER flash "目录为空"
    expect(container.textContent).toContain('正在加载目录树');
    expect(container.textContent).not.toContain('当前工作区目录为空');
    expect(refreshMock).toHaveBeenCalledTimes(1);

    // Resolve refresh as null (transient 503) -> shows error cleanly, does NOT loop
    await act(async () => {
      resolveRefresh?.(null);
      await flushMicrotasks(8);
    });

    expect(container.textContent).toContain('目标目录在本机不存在或不可访问');
    expect(container.textContent).not.toContain('当前工作区目录为空');
    expect(listMock).toHaveBeenCalledTimes(1);
  });

  it('treats live SSE action.updated(ACCEPTED) with error_message as error before tool_result arrives and skips workspaceRevision bump (P1-2)', async () => {
    const instanceId = `eb_sse_err_${++domInstanceCounter}`;
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://127.0.0.1:8080');
      if (url.pathname === '/api/capabilities') {
        return jsonResponse(
          {
            version: '0.1.0',
            webui_embedded: false,
            modules: ['core', 'pkg/modules/workspace'],
            packs: [],
          },
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/models') return jsonResponse(EMPTY_GROUPED_MODELS, { instanceId, seq: 1 });
      if (url.pathname === '/api/projects') return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      if (url.pathname === '/api/sessions') {
        return jsonResponse(
          pageBody([
            {
              id: 'ses_err',
              project_id: '',
              parent_session_id: '',
              forked_up_to_seq: 0,
              title: '多工具失败测试',
              active_model: 'anthropic/claude-sonnet-4-5',
              thinking_level: '',
              paused: false,
              archived_at: null,
              version: 1,
              metadata: {},
              created_at: '2026-12-15T10:00:00Z',
              updated_at: '2026-12-15T10:00:00Z',
            },
          ]),
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/sessions/ses_err/workspace') {
        return jsonResponse(
          {
            session_id: 'ses_err',
            bound: false,
            source: 'scratch',
            root_path: '/tmp/eri/scratch/ses_err',
            dir_ready: false,
            dedicated: false,
            blocking_reason: '',
            binding: null,
          },
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/sessions/ses_err/messages') return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      if (url.pathname === '/api/sessions/ses_err/runs') return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      if (url.pathname === '/api/sessions/ses_err/inbox') return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      return jsonResponse({ error: { code: 'not_found', message: url.pathname } }, { status: 404, instanceId, seq: 1 });
    });

    vi.stubGlobal('fetch', fetchMock);
    vi.stubGlobal('EventSource', FakeEventSource);

    const controller = new WorkbenchController();
    const stop = controller.start();
    try {
      await vi.waitFor(() => expect(FakeEventSource.instances.length).toBeGreaterThan(0), {
        interval: 5,
      });
      await flushMicrotasks(12);
      const beforeRevision = controller.getSnapshot().workspaceRevision;
      const es = FakeEventSource.instances[FakeEventSource.instances.length - 1];

      // Step has 2 tools: edit (fails first) + slow read (still running -> no tool_result message yet)
      es.emit('message.appended', {
        type: 'message.appended',
        seq: 2,
        instance_id: instanceId,
        timestamp: '2026-12-15T10:01:00Z',
        session_id: 'ses_err',
        run_id: 'run_1',
        step_no: 1,
        data: {
          message_id: 'msg_a1',
          session_id: 'ses_err',
          run_id: 'run_1',
          step_no: 1,
          seq: 1,
          role: 'assistant',
          content: [
            {
              type: 'tool_use',
              tool_use_id: 'tu_1',
              tool_name: 'edit',
              tool_input: { path: 'src/app.ts', old_text: 'missing', new_text: 'new' },
            },
            {
              type: 'tool_use',
              tool_use_id: 'tu_2',
              tool_name: 'read',
              tool_input: { path: 'src/app.ts' },
            },
          ],
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
        },
      });

      es.emit('action.updated', {
        type: 'action.updated',
        seq: 3,
        instance_id: instanceId,
        timestamp: '2026-12-15T10:01:01Z',
        session_id: 'ses_err',
        run_id: 'run_1',
        step_no: 1,
        data: {
          action_id: 'act_fail_1',
          action_index: 0,
          tool_use_id: 'tu_1',
          tool_name: 'edit',
          side_effect: true,
          state: 'ACCEPTED',
          resolved_target: 'workspace:src/app.ts',
          error_message: 'old_text not found in src/app.ts',
        },
      });

      const snap = controller.getSnapshot();
      // Must NOT bump workspaceRevision or flip scratch dir_ready to true on failed edit
      expect(snap.workspaceRevision).toBe(beforeRevision);
      expect(snap.sessionWorkspaces['ses_err']?.dir_ready).toBe(false);

      const editAction = snap.activeMessages[0]?.actions?.[0] as ActionItem;
      expect(editAction.isError).toBe(true);
      expect(editAction.diff).toBeUndefined();

      // ActionSlotDispatcher must NOT delegate failed edit to InlineActionDiffCard
      const editRendererSpy = vi.fn(() => <div>SHOULD_NOT_RENDER_DIFF</div>);
      const ctx = makeBaseContext({
        activeSession: snap.activeSession,
        packs: [
          {
            id: 'coding',
            name: 'Coding Pack',
            tagline: '',
            description: '',
            category: 'builtin',
            backendModules: ['pkg/modules/workspace'],
            contributedSlots: ['message-renderer'],
            messageRenderers: { edit: editRendererSpy },
          },
        ],
      });

      await act(async () => {
        root.render(
          <WorkbenchStateContext.Provider value={ctx}>
            <ActionSlotDispatcher action={editAction} session={snap.activeSession} />
          </WorkbenchStateContext.Provider>
        );
        await flushMicrotasks();
      });

      expect(editRendererSpy).not.toHaveBeenCalled();
      expect(container.textContent).toContain('修改失败 · app.ts');
    } finally {
      stop();
    }
  });
});
