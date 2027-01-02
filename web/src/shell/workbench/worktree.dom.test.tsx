// @vitest-environment happy-dom
import React, { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type * as DTO from '../../api/types';
import type { GitStatus, WorktreeInfo } from '../../api/worktree';
import { WorkbenchProvider } from '../../App';
import {
  useWorkbench,
  WorkbenchStateContext,
  type WorkbenchStateContextValue,
} from '../../types/eri';
import { TopBar } from '../TopBar';
import {
  describeWorkspaceCapsule,
  WorkspaceHeaderCapsule,
} from '../WorkspaceControls';
import { WorkbenchController } from './controller';
import { DEFAULT_SIDEBAR_PREFS, EMPTY_GROUPED_MODELS } from './defaults';

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

let instanceCounter = 0;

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
  const { status = 200, instanceId = 'eb_wt_dom', seq = 1 } = opts;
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

async function flushMicrotasks(rounds = 12): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await Promise.resolve();
  }
}

function setNativeInputValue(input: HTMLInputElement, value: string): void {
  const proto = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value');
  proto?.set?.call(input, value);
  input.dispatchEvent(new Event('input', { bubbles: true }));
}

interface MockRepoState {
  projectRoot: string;
  worktree: {
    path: string;
    branch: string;
    dirty: boolean;
    missing: boolean;
  } | null;
  createError: { status: number; code: string; message: string } | null;
  deleteCalls: Array<{ url: string; force: boolean }>;
  createBodies: unknown[];
}

function installWorktreeBackendMock(state: MockRepoState, instanceId: string) {
  let seq = 1;

  const projectStatus = (): DTO.WorkspaceStatus => ({
    project_id: 'prj_1',
    bound: true,
    source: 'project',
    root_path: state.projectRoot,
    dir_ready: true,
    dedicated: false,
    blocking_reason: '',
    binding: {
      scope: 'project',
      scope_id: 'prj_1',
      project_id: 'prj_1',
      root_path: state.projectRoot,
      created_at: '2026-12-17T10:00:00Z',
      updated_at: '2026-12-17T10:00:00Z',
    },
  });

  const sessionStatus = (): DTO.WorkspaceStatus => {
    if (state.worktree) {
      return {
        session_id: 'ses_1',
        bound: true,
        source: 'session',
        root_path: state.worktree.path,
        dir_ready: !state.worktree.missing,
        dedicated: true,
        blocking_reason: state.worktree.missing ? 'dedicated_workspace_missing' : '',
        binding: {
          scope: 'session',
          scope_id: 'ses_1',
          session_id: 'ses_1',
          root_path: state.worktree.path,
          created_at: '2026-12-17T10:00:00Z',
          updated_at: '2026-12-17T10:00:00Z',
        },
      };
    }
    return {
      session_id: 'ses_1',
      bound: true,
      source: 'project',
      root_path: state.projectRoot,
      dir_ready: true,
      dedicated: false,
      blocking_reason: '',
      binding: projectStatus().binding,
    };
  };

  const gitStatus = (): GitStatus => {
    if (state.worktree) {
      return {
        session_id: 'ses_1',
        is_git_repo: true,
        root_path: state.worktree.path,
        repo_root: state.worktree.path,
        branch: state.worktree.branch,
        head_sha: 'a1b2c3d4e5f60708091011121314151617181920',
        detached: false,
        is_worktree: true,
        managed_worktree: true,
        ahead: 0,
        behind: 0,
        clean: !state.worktree.dirty,
        entries: state.worktree.dirty
          ? [{ path: 'calc.go', code: ' M', staged: false, unstaged: true, untracked: false }]
          : [],
      };
    }
    return {
      session_id: 'ses_1',
      is_git_repo: true,
      root_path: state.projectRoot,
      repo_root: state.projectRoot,
      branch: 'main',
      head_sha: 'a1b2c3d4e5f60708091011121314151617181920',
      detached: false,
      is_worktree: false,
      managed_worktree: false,
      ahead: 0,
      behind: 0,
      clean: true,
      entries: [],
    };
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
        { instanceId, seq }
      );
    }
    if (url.pathname === '/api/models') {
      return jsonResponse(EMPTY_GROUPED_MODELS, { instanceId, seq });
    }
    if (url.pathname === '/api/projects') {
      return jsonResponse(
        pageBody([
          {
            id: 'prj_1',
            name: 'Demo Repo',
            repo_ref: '',
            metadata: {},
            created_at: '2026-12-17T10:00:00Z',
            updated_at: '2026-12-17T10:00:00Z',
          },
        ]),
        { instanceId, seq }
      );
    }
    if (url.pathname === '/api/sessions') {
      return jsonResponse(
        pageBody([
          {
            id: 'ses_1',
            project_id: 'prj_1',
            parent_session_id: '',
            forked_up_to_seq: 0,
            title: 'Worktree 联调会话',
            active_model: 'anthropic/claude-sonnet-4-5',
            thinking_level: '',
            paused: false,
            archived_at: null,
            version: 1,
            metadata: {},
            created_at: '2026-12-17T10:00:00Z',
            updated_at: '2026-12-17T10:00:00Z',
          },
        ]),
        { instanceId, seq }
      );
    }
    if (url.pathname === '/api/sessions/ses_1/messages') {
      return jsonResponse(pageBody([]), { instanceId, seq });
    }
    if (url.pathname === '/api/sessions/ses_1/runs') {
      return jsonResponse(pageBody([]), { instanceId, seq });
    }
    if (url.pathname === '/api/projects/prj_1/workspace' && method === 'GET') {
      return jsonResponse(projectStatus(), { instanceId, seq });
    }
    if (url.pathname === '/api/sessions/ses_1/workspace' && method === 'GET') {
      return jsonResponse(sessionStatus(), { instanceId, seq });
    }
    if (url.pathname === '/api/sessions/ses_1/git/status' && method === 'GET') {
      if (state.worktree?.missing) {
        return jsonResponse(
          { error: { code: 'dedicated_workspace_missing', message: 'dedicated workspace is missing' } },
          { status: 422, instanceId, seq }
        );
      }
      return jsonResponse(gitStatus(), { instanceId, seq });
    }
    if (url.pathname === '/api/sessions/ses_1/worktree' && method === 'POST') {
      const body = init?.body ? JSON.parse(String(init.body)) : {};
      state.createBodies.push(body);
      if (state.createError) {
        return jsonResponse(
          { error: { code: state.createError.code, message: state.createError.message } },
          { status: state.createError.status, instanceId, seq: ++seq }
        );
      }
      const branch =
        typeof body.branch === 'string' && body.branch.trim()
          ? body.branch.trim()
          : 'eri/ses1-auto';
      const slug = branch.replace(/[^a-zA-Z0-9_-]+/g, '-');
      const path = `/tmp/eri-home/worktrees/ses_1/${slug}`;
      state.worktree = { path, branch, dirty: false, missing: false };
      const info: WorktreeInfo = {
        session_id: 'ses_1',
        project_id: 'prj_1',
        repo_root: state.projectRoot,
        path,
        branch,
        base_ref: 'HEAD',
        head_sha: 'a1b2c3d4e5f60708091011121314151617181920',
        binding: {
          scope: 'session',
          scope_id: 'ses_1',
          session_id: 'ses_1',
          root_path: path,
          created_at: '2026-12-17T10:01:00Z',
          updated_at: '2026-12-17T10:01:00Z',
        },
      };
      return jsonResponse(info, { status: 201, instanceId, seq: ++seq });
    }
    if (url.pathname === '/api/sessions/ses_1/worktree' && method === 'DELETE') {
      const force = url.searchParams.get('force') === 'true';
      state.deleteCalls.push({ url: `${url.pathname}${url.search}`, force });
      if (state.worktree?.dirty && !force && !state.worktree.missing) {
        return jsonResponse(
          { error: { code: 'worktree_dirty', message: 'worktree has uncommitted changes' } },
          { status: 409, instanceId, seq: ++seq }
        );
      }
      state.worktree = null;
      return jsonResponse(null, { status: 204, instanceId, seq: ++seq });
    }

    return jsonResponse(
      { error: { code: 'not_found', message: url.pathname } },
      { status: 404, instanceId, seq }
    );
  });

  vi.stubGlobal('fetch', fetchMock);
  vi.stubGlobal('EventSource', FakeEventSource);
  return fetchMock;
}

let container: HTMLDivElement;
let root: Root;

beforeEach(() => {
  FakeEventSource.instances = [];
  container = document.createElement('div');
  document.body.appendChild(container);
  root = createRoot(container);
});

afterEach(async () => {
  await act(async () => {
    root.unmount();
  });
  container.remove();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function WorktreeWorkbenchHarness() {
  return (
    <WorkbenchProvider>
      <TopBar
        leftCollapsed={false}
        onToggleLeft={vi.fn()}
        availableSidebarCount={0}
        visibleSidebarCount={0}
      />
    </WorkbenchProvider>
  );
}

describe('Managed Git Worktree end-to-end UI flows (Issue #174)', () => {
  it('shows unbound capsule in scratch state, creates a managed worktree, and renders compact topbar dir + branch capsule', async () => {
    const scratchDesc = describeWorkspaceCapsule({
      sessionId: 'ses_scratch',
      hasLiveSession: true,
      hasProject: false,
      status: {
        session_id: 'ses_scratch',
        bound: false,
        source: 'scratch',
        root_path: '/tmp/eri/scratch/ses_scratch',
        dir_ready: false,
        dedicated: false,
        blocking_reason: '',
        binding: null,
      },
    });
    expect(scratchDesc.label).toBe('无目录');
    expect(scratchDesc.worktreeState).toBe('none');

    const state: MockRepoState = {
      projectRoot: '/Users/dev/demo-repo',
      worktree: null,
      createError: null,
      deleteCalls: [],
      createBodies: [],
    };
    installWorktreeBackendMock(state, `eb_wt_create_${++instanceCounter}`);

    await act(async () => {
      root.render(<WorktreeWorkbenchHarness />);
      await flushMicrotasks(16);
    });

    const wsCapsule = container.querySelector(
      '[data-testid="workspace-header-capsule"]'
    ) as HTMLButtonElement;
    expect(wsCapsule).toBeTruthy();
    expect(wsCapsule.textContent).toContain('demo-repo');
    expect(wsCapsule.querySelector('[data-testid="workspace-branch-badge"]')?.textContent).toBe('main');
    expect(wsCapsule.getAttribute('data-worktree-state')).toBe('none');

    await act(async () => {
      wsCapsule.click();
      await flushMicrotasks(14);
    });

    const branchInput = document.body.querySelector(
      '[data-testid="worktree-branch-input"]'
    ) as HTMLInputElement;
    const createBtn = document.body.querySelector(
      '[data-testid="worktree-create-btn"]'
    ) as HTMLButtonElement;
    expect(branchInput).toBeTruthy();
    expect(createBtn).toBeTruthy();

    await act(async () => {
      setNativeInputValue(branchInput, 'feat/fix-calc');
      await flushMicrotasks();
    });

    await act(async () => {
      createBtn.click();
      await flushMicrotasks(18);
    });

    expect(state.createBodies).toEqual([{ branch: 'feat/fix-calc' }]);

    const updatedCapsule = container.querySelector(
      '[data-testid="workspace-header-capsule"]'
    ) as HTMLButtonElement;
    expect(updatedCapsule).toBeTruthy();
    expect(updatedCapsule.textContent).toContain('demo-repo');
    expect(updatedCapsule.textContent).toContain('feat/fix-calc');
    expect(updatedCapsule.querySelector('[data-testid="workspace-branch-badge"]')?.textContent).toBe(
      'feat/fix-calc'
    );
    expect(updatedCapsule.getAttribute('data-worktree-state')).toBe('clean');
    expect(updatedCapsule.className).toContain('eri-capsule-neutral');
  });

  it('surfaces clear localized errors for 409 worktree_exists, 422 not_git_repo, and 503 git_unavailable', async () => {
    const state: MockRepoState = {
      projectRoot: '/Users/dev/not-git-dir',
      worktree: null,
      createError: { status: 409, code: 'worktree_exists', message: 'branch already exists' },
      deleteCalls: [],
      createBodies: [],
    };
    installWorktreeBackendMock(state, `eb_wt_err_${++instanceCounter}`);

    await act(async () => {
      root.render(<WorktreeWorkbenchHarness />);
      await flushMicrotasks(16);
    });

    const wsCapsule = container.querySelector(
      '[data-testid="workspace-header-capsule"]'
    ) as HTMLButtonElement;
    await act(async () => {
      wsCapsule.click();
      await flushMicrotasks(14);
    });

    const submitCreate = async () => {
      const btn = document.body.querySelector(
        '[data-testid="worktree-create-btn"]'
      ) as HTMLButtonElement;
      await act(async () => {
        btn.click();
        await flushMicrotasks(14);
      });
      return document.body.querySelector('[data-testid="worktree-error"]')?.textContent ?? '';
    };

    // 409 worktree_exists
    expect(await submitCreate()).toContain('已存在');

    // 422 not_git_repo
    state.createError = { status: 422, code: 'not_git_repo', message: 'not a git repository' };
    expect(await submitCreate()).toContain('Git 仓库');

    // 503 git_unavailable
    state.createError = { status: 503, code: 'git_unavailable', message: 'git unavailable' };
    expect(await submitCreate()).toContain('Git 环境');

    expect(
      container.querySelector('[data-testid="workspace-header-capsule"]')?.getAttribute('data-worktree-state')
    ).toBe('none');
  });

  it('requires explicit second confirmation with ?force=true when DELETE returns 409 worktree_dirty', async () => {
    const state: MockRepoState = {
      projectRoot: '/Users/dev/demo-repo',
      worktree: {
        path: '/tmp/eri-home/worktrees/ses_1/feat-dirty-wt',
        branch: 'feat/dirty-wt',
        dirty: true,
        missing: false,
      },
      createError: null,
      deleteCalls: [],
      createBodies: [],
    };
    installWorktreeBackendMock(state, `eb_wt_dirty_${++instanceCounter}`);

    await act(async () => {
      root.render(<WorktreeWorkbenchHarness />);
      await flushMicrotasks(18);
    });

    const wtCapsule = container.querySelector(
      '[data-testid="workspace-header-capsule"]'
    ) as HTMLButtonElement;
    expect(wtCapsule).toBeTruthy();
    expect(wtCapsule.textContent).toContain('feat/dirty-wt');
    expect(wtCapsule.getAttribute('data-worktree-state')).toBe('dirty');
    expect(wtCapsule.querySelector('[data-testid="worktree-dirty-dot"]')).toBeTruthy();

    // Open management dialog from TopBar capsule
    await act(async () => {
      wtCapsule.click();
      await flushMicrotasks(14);
    });

    expect(document.body.querySelector('[data-testid="worktree-active-section"]')).toBeTruthy();
    expect(document.body.querySelector('[data-testid="worktree-active-branch"]')?.textContent).toBe(
      'feat/dirty-wt'
    );

    // Step 1: Click safe remove -> backend returns 409 worktree_dirty
    const removeBtn = document.body.querySelector(
      '[data-testid="worktree-remove-btn"]'
    ) as HTMLButtonElement;
    await act(async () => {
      removeBtn.click();
      await flushMicrotasks(14);
    });

    expect(state.deleteCalls).toEqual([{ url: '/api/sessions/ses_1/worktree', force: false }]);
    const dirtyConfirm = document.body.querySelector('[data-testid="worktree-dirty-confirm"]');
    expect(dirtyConfirm).toBeTruthy();
    expect(dirtyConfirm?.textContent).toContain('未提交或未跟踪改动');
    // Worktree must still be intact before confirmation
    expect(state.worktree).not.toBeNull();

    // Keyboard focus must land on safe default Cancel button
    const cancelBtn = document.body.querySelector(
      '[data-testid="worktree-force-cancel-btn"]'
    ) as HTMLButtonElement;
    expect(document.activeElement).toBe(cancelBtn);

    // Cancel must dismiss confirmation without calling ?force=true and restore focus to Remove button
    await act(async () => {
      cancelBtn.click();
      await flushMicrotasks();
    });
    expect(document.body.querySelector('[data-testid="worktree-dirty-confirm"]')).toBeNull();
    expect(state.deleteCalls).toHaveLength(1);
    const removeBtnAfterCancel = document.body.querySelector(
      '[data-testid="worktree-remove-btn"]'
    ) as HTMLButtonElement;
    expect(document.activeElement).toBe(removeBtnAfterCancel);

    // Step 2: Click remove again -> confirm force delete -> sends ?force=true
    const removeBtnAgain = document.body.querySelector(
      '[data-testid="worktree-remove-btn"]'
    ) as HTMLButtonElement;
    await act(async () => {
      removeBtnAgain.click();
      await flushMicrotasks(14);
    });

    const forceBtn = document.body.querySelector(
      '[data-testid="worktree-force-remove-btn"]'
    ) as HTMLButtonElement;
    expect(forceBtn).toBeTruthy();
    await act(async () => {
      forceBtn.click();
      await flushMicrotasks(18);
    });

    expect(state.deleteCalls).toEqual([
      { url: '/api/sessions/ses_1/worktree', force: false },
      { url: '/api/sessions/ses_1/worktree', force: false },
      { url: '/api/sessions/ses_1/worktree?force=true', force: true },
    ]);
    expect(state.worktree).toBeNull();

    const restoredWsCapsule = container.querySelector('[data-testid="workspace-header-capsule"]');
    expect(restoredWsCapsule?.textContent).toContain('demo-repo');
    expect(restoredWsCapsule?.getAttribute('data-worktree-state')).toBe('none');
  });

  it('shows restrained warning for dedicated_workspace_missing without falling back to main repo and allows prune-unbind', async () => {
    const state: MockRepoState = {
      projectRoot: '/Users/dev/demo-repo',
      worktree: {
        path: '/tmp/eri-home/worktrees/ses_1/feat-gone',
        branch: 'feat/gone',
        dirty: false,
        missing: true,
      },
      createError: null,
      deleteCalls: [],
      createBodies: [],
    };
    installWorktreeBackendMock(state, `eb_wt_missing_${++instanceCounter}`);

    await act(async () => {
      root.render(<WorktreeWorkbenchHarness />);
      await flushMicrotasks(16);
    });

    const wtCapsule = container.querySelector(
      '[data-testid="workspace-header-capsule"]'
    ) as HTMLButtonElement;
    expect(wtCapsule).toBeTruthy();
    expect(wtCapsule.textContent).toContain('Worktree 缺失');
    expect(wtCapsule.getAttribute('data-worktree-state')).toBe('missing');
    expect(wtCapsule.className).toContain('eri-capsule-warning');
    expect(wtCapsule.textContent).not.toContain('demo-repo');

    // Open dialog -> shows missing warning + prune-and-unbind action
    await act(async () => {
      wtCapsule.click();
      await flushMicrotasks(14);
    });

    const missingWarning = document.body.querySelector('[data-testid="worktree-missing-warning"]');
    expect(missingWarning).toBeTruthy();
    expect(missingWarning?.textContent).toContain('已拒绝静默回退到项目主仓库');

    const pruneBtn = document.body.querySelector(
      '[data-testid="worktree-prune-remove-btn"]'
    ) as HTMLButtonElement;
    expect(pruneBtn).toBeTruthy();

    await act(async () => {
      pruneBtn.click();
      await flushMicrotasks(18);
    });

    expect(state.deleteCalls).toEqual([{ url: '/api/sessions/ses_1/worktree', force: false }]);
    const restored = container.querySelector('[data-testid="workspace-header-capsule"]');
    expect(restored?.textContent).toContain('demo-repo');
    expect(restored?.getAttribute('data-worktree-state')).toBe('none');
    expect(document.activeElement).not.toBe(document.body);
  });

  it('falls back to manual missing recovery form when worktree prune returns 422 worktree_not_managed', async () => {
    const instanceId = `eb_wt_not_managed_${++instanceCounter}`;
    const state: MockRepoState = {
      projectRoot: '/Users/dev/demo-repo',
      worktree: {
        path: '/Users/dev/custom/worktrees/ses_1/manual-dir',
        branch: 'manual',
        dirty: false,
        missing: true,
      },
      createError: null,
      deleteCalls: [],
      createBodies: [],
    };
    const baseFetch = installWorktreeBackendMock(state, instanceId);
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = new URL(String(input), 'http://127.0.0.1:8080');
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.pathname === '/api/sessions/ses_1/worktree' && method === 'DELETE') {
          return jsonResponse(
            { error: { code: 'worktree_not_managed', message: 'not a managed worktree' } },
            { status: 422, instanceId, seq: 3 }
          );
        }
        return baseFetch(input, init);
      })
    );

    await act(async () => {
      root.render(<WorktreeWorkbenchHarness />);
      await flushMicrotasks(16);
    });

    const capsule = container.querySelector('[data-testid="workspace-header-capsule"]') as HTMLButtonElement;
    await act(async () => {
      capsule.click();
      await flushMicrotasks(14);
    });

    const pruneBtn = document.body.querySelector(
      '[data-testid="worktree-prune-remove-btn"]'
    ) as HTMLButtonElement;
    expect(pruneBtn).toBeTruthy();

    await act(async () => {
      pruneBtn.click();
      await flushMicrotasks(14);
    });

    expect(document.body.querySelector('[data-testid="worktree-missing-section"]')).toBeNull();
    expect(document.body.querySelector('#eri-workspace-root-path')).toBeTruthy();
    expect(document.body.textContent).toContain('解绑专用目录');
  });

  it('never borrows a rebound project repo name for a managed worktree whose origin repo_root is unknown', () => {
    const desc = describeWorkspaceCapsule({
      sessionId: 'ses_rebound',
      hasProject: true,
      status: {
        session_id: 'ses_rebound',
        bound: true,
        source: 'session',
        root_path: '/tmp/eri/worktrees/ses_rebound/feat-demo',
        dir_ready: true,
        dedicated: true,
        blocking_reason: '',
        binding: null,
      },
      gitStatus: {
        session_id: 'ses_rebound',
        is_git_repo: true,
        root_path: '/tmp/eri/worktrees/ses_rebound/feat-demo',
        repo_root: '/tmp/eri/worktrees/ses_rebound/feat-demo',
        branch: 'feat/demo',
        head_sha: 'abc1234',
        detached: false,
        is_worktree: true,
        managed_worktree: true,
        ahead: 0,
        behind: 0,
        clean: true,
        entries: [],
      },
    });
    expect(desc.label).toBe('feat/demo');
    expect(desc.branchBadge).toBeUndefined();
    expect(desc.tooltip).toContain('/tmp/eri/worktrees/ses_rebound/feat-demo');
  });

  it('refreshes worktree dirty indicator after ACCEPTED bash action SSE (#185 integration)', async () => {
    const instanceId = `eb_wt_bash_${++instanceCounter}`;
    const state: MockRepoState = {
      projectRoot: '/Users/dev/demo-repo',
      worktree: {
        path: '/tmp/eri-home/worktrees/ses_1/feat-bash',
        branch: 'feat/bash',
        dirty: false,
        missing: false,
      },
      createError: null,
      deleteCalls: [],
      createBodies: [],
    };
    installWorktreeBackendMock(state, instanceId);

    await act(async () => {
      root.render(<WorktreeWorkbenchHarness />);
      await flushMicrotasks(18);
    });

    const wtCapsule = container.querySelector(
      '[data-testid="workspace-header-capsule"]'
    ) as HTMLButtonElement;
    expect(wtCapsule).toBeTruthy();
    expect(wtCapsule.getAttribute('data-worktree-state')).toBe('clean');
    expect(wtCapsule.querySelector('[data-testid="worktree-dirty-dot"]')).toBeNull();

    state.worktree!.dirty = true;
    const es = FakeEventSource.instances[FakeEventSource.instances.length - 1];
    expect(es).toBeTruthy();

    await act(async () => {
      es.emit('action.updated', {
        instance_id: instanceId,
        type: 'action.updated',
        seq: 2,
        timestamp: '2026-12-17T10:02:00Z',
        session_id: 'ses_1',
        run_id: 'run_1',
        step_no: 1,
        data: {
          action_id: 'act_bash_1',
          action_index: 0,
          tool_use_id: 'tu_bash_1',
          tool_name: 'bash',
          resolved_target: 'bash:touch dirty.txt',
          side_effect: true,
          state: 'ACCEPTED',
        },
      });
      await flushMicrotasks(16);
    });

    const updatedCapsule = container.querySelector(
      '[data-testid="workspace-header-capsule"]'
    ) as HTMLButtonElement;
    expect(updatedCapsule.getAttribute('data-worktree-state')).toBe('dirty');
    expect(updatedCapsule.querySelector('[data-testid="worktree-dirty-dot"]')).toBeTruthy();
  });

  it('drops stale in-flight GET /git/status response after unbindSessionWorkspace or bindSessionWorkspace', async () => {
    const instanceId = `eb_wt_race_${++instanceCounter}`;
    let resolvePendingGitStatus!: (status: GitStatus) => void;
    const pendingGitStatus = new Promise<GitStatus>((resolve) => {
      resolvePendingGitStatus = resolve;
    });

    let sessionDedicatedPath: string | null = '/tmp/eri-home/worktrees/ses_1/feat-race';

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
      if (url.pathname === '/api/projects') return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      if (url.pathname === '/api/sessions') {
        return jsonResponse(
          pageBody([
            {
              id: 'ses_1',
              project_id: '',
              parent_session_id: '',
              forked_up_to_seq: 0,
              title: '竞态回归会话',
              active_model: '',
              thinking_level: '',
              paused: false,
              archived_at: null,
              version: 1,
              metadata: {},
              created_at: '2026-12-17T10:00:00Z',
              updated_at: '2026-12-17T10:00:00Z',
            },
          ]),
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/sessions/ses_1/messages' || url.pathname === '/api/sessions/ses_1/runs') {
        return jsonResponse(pageBody([]), { instanceId, seq: 1 });
      }
      if (url.pathname === '/api/sessions/ses_1/workspace' && method === 'GET') {
        return jsonResponse(
          sessionDedicatedPath
            ? {
                session_id: 'ses_1',
                bound: true,
                source: 'session',
                root_path: sessionDedicatedPath,
                dir_ready: true,
                dedicated: true,
                blocking_reason: '',
                binding: {
                  scope: 'session',
                  scope_id: 'ses_1',
                  session_id: 'ses_1',
                  root_path: sessionDedicatedPath,
                  created_at: '2026-12-17T10:00:00Z',
                  updated_at: '2026-12-17T10:00:00Z',
                },
              }
            : {
                session_id: 'ses_1',
                bound: false,
                source: 'scratch',
                root_path: '/tmp/eri/scratch/ses_1',
                dir_ready: false,
                dedicated: false,
                blocking_reason: '',
                binding: null,
              },
          { instanceId, seq: 1 }
        );
      }
      if (url.pathname === '/api/sessions/ses_1/workspace' && method === 'PUT') {
        const body = JSON.parse(String(init?.body ?? '{}')) as { root_path: string };
        sessionDedicatedPath = body.root_path;
        return jsonResponse(
          {
            session_id: 'ses_1',
            bound: true,
            source: 'session',
            root_path: sessionDedicatedPath,
            dir_ready: true,
            dedicated: true,
            blocking_reason: '',
            binding: {
              scope: 'session',
              scope_id: 'ses_1',
              session_id: 'ses_1',
              root_path: sessionDedicatedPath,
              created_at: '2026-12-17T10:00:00Z',
              updated_at: '2026-12-17T10:00:00Z',
            },
          },
          { instanceId, seq: 2 }
        );
      }
      if (url.pathname === '/api/sessions/ses_1/workspace' && method === 'DELETE') {
        sessionDedicatedPath = null;
        return jsonResponse(null, { status: 204, instanceId, seq: 3 });
      }
      return jsonResponse({ error: { code: 'not_found', message: url.pathname } }, { status: 404, instanceId, seq: 1 });
    });

    vi.stubGlobal('fetch', fetchMock);
    vi.stubGlobal('EventSource', FakeEventSource);

    const controller = new WorkbenchController({
      worktreeClient: {
        getSessionGitStatus: vi.fn(() => pendingGitStatus),
        createSessionWorktree: vi.fn(),
        removeSessionWorktree: vi.fn(),
      },
    });
    const stop = controller.start();
    try {
      await flushMicrotasks(16);

      // Start an in-flight git/status request while bound to managed worktree
      const staleRefresh = controller.refreshSessionWorktreeStatus('ses_1');

      // Switch dedicated directory to a manual path before git/status resolves
      const bindRes = await controller.bindSessionWorkspace('ses_1', '/Users/dev/manual-dir');
      expect(bindRes.error).toBeUndefined();

      // Now the stale git/status resolves with managed_worktree: true -> MUST be ignored
      resolvePendingGitStatus({
        session_id: 'ses_1',
        is_git_repo: true,
        root_path: '/tmp/eri-home/worktrees/ses_1/feat-race',
        repo_root: '/tmp/eri-home/worktrees/ses_1/feat-race',
        branch: 'feat/race-old',
        head_sha: 'deadbeef',
        detached: false,
        is_worktree: true,
        managed_worktree: true,
        ahead: 0,
        behind: 0,
        clean: true,
        entries: [],
      });
      await staleRefresh;

      expect(controller.getSnapshot().sessionGitStatuses.ses_1).toBeUndefined();
      expect(controller.isManagedWorktreeSession('ses_1')).toBe(false);
    } finally {
      stop();
    }
  });

  it('ignores stale worktree create completion if dialog is closed and reopened for another target', async () => {
    const instanceId = `eb_wt_dlg_race_${++instanceCounter}`;
    let resolveCreate!: (res: Response) => void;
    const createPromise = new Promise<Response>((resolve) => {
      resolveCreate = resolve;
    });

    const state: MockRepoState = {
      projectRoot: '/Users/dev/demo-repo',
      worktree: null,
      createError: null,
      deleteCalls: [],
      createBodies: [],
    };
    const baseFetch = installWorktreeBackendMock(state, instanceId);
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = new URL(String(input), 'http://127.0.0.1:8080');
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.pathname === '/api/sessions/ses_1/worktree' && method === 'POST') {
          return createPromise;
        }
        return baseFetch(input, init);
      })
    );

    const ctxRef: { current: WorkbenchStateContextValue | null } = { current: null };
    function Bridge() {
      ctxRef.current = useWorkbench();
      return (
        <TopBar
          leftCollapsed={false}
          onToggleLeft={vi.fn()}
          availableSidebarCount={0}
          visibleSidebarCount={0}
        />
      );
    }

    await act(async () => {
      root.render(
        <WorkbenchProvider>
          <Bridge />
        </WorkbenchProvider>
      );
      await flushMicrotasks(16);
    });

    // Open dialog for session and start creating a worktree
    await act(async () => {
      ctxRef.current?.openWorkspaceBinding?.({ scope: 'session', projectId: 'prj_1', sessionId: 'ses_1' });
      await flushMicrotasks(14);
    });

    const createBtn = document.body.querySelector(
      '[data-testid="worktree-create-btn"]'
    ) as HTMLButtonElement;
    expect(createBtn).toBeTruthy();

    await act(async () => {
      createBtn.click();
      await flushMicrotasks(6);
    });

    // Before POST settles, close dialog and reopen it targeting project scope
    await act(async () => {
      ctxRef.current?.closeWorkspaceBinding?.();
      await flushMicrotasks(4);
      ctxRef.current?.openWorkspaceBinding?.({ scope: 'project', projectId: 'prj_1' });
      await flushMicrotasks(8);
    });
    expect(document.body.querySelector('[data-testid="workspace-effective-summary"]')).toBeTruthy();

    // Now the earlier POST fails with 409 -> MUST NOT pollute or close the newly opened dialog
    await act(async () => {
      resolveCreate(
        jsonResponse(
          { error: { code: 'worktree_exists', message: 'branch already exists' } },
          { status: 409, instanceId, seq: 5 }
        )
      );
      await flushMicrotasks(14);
    });

    expect(document.body.querySelector('[data-testid="workspace-effective-summary"]')).toBeTruthy();
    expect(document.body.querySelector('[data-testid="worktree-error"]')).toBeNull();
  });

  it('uses context sessionGitStatuses consistently across capsules without refreshSessionWorktreeStatus', async () => {
    const fetchSpy = vi.fn();
    vi.stubGlobal('fetch', fetchSpy);

    const worktreeStatus: DTO.WorkspaceStatus = {
      session_id: 'ses_snap',
      bound: true,
      source: 'session',
      root_path: '/tmp/eri/worktrees/ses_snap/feat-ctx',
      dir_ready: true,
      dedicated: true,
      blocking_reason: '',
      binding: {
        scope: 'session',
        scope_id: 'ses_snap',
        session_id: 'ses_snap',
        root_path: '/tmp/eri/worktrees/ses_snap/feat-ctx',
        created_at: '2026-12-23T00:00:00Z',
        updated_at: '2026-12-23T00:00:00Z',
      },
    };
    const gitStatus: GitStatus = {
      session_id: 'ses_snap',
      is_git_repo: true,
      root_path: worktreeStatus.root_path,
      repo_root: '/tmp/repo',
      branch: 'feat/ctx',
      head_sha: 'abc1234',
      detached: false,
      is_worktree: true,
      managed_worktree: true,
      ahead: 0,
      behind: 0,
      clean: true,
      entries: [],
    };
    const activeSession = {
      id: 'ses_snap',
      projectId: 'prj_1',
      title: 'Snapshot Session',
      updatedAt: '10:00',
      modelId: 'openai/gpt-5',
      status: 'idle' as const,
      bindingMode: 'bound_repo' as const,
      localDir: worktreeStatus.root_path,
      worktreePath: worktreeStatus.root_path,
      workspaceStatus: worktreeStatus,
      activeRunId: '',
    };

    const ctx: WorkbenchStateContextValue = {
      theme: 'light',
      setTheme: vi.fn(),
      toggleTheme: vi.fn(),
      models: [],
      groupedModels: EMPTY_GROUPED_MODELS,
      projects: [],
      sessions: [activeSession],
      activeSessionId: activeSession.id,
      activeSession,
      selectSession: vi.fn(),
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
      enabledPacks: { coding: true, inspector: true, automation: true },
      togglePack: vi.fn(),
      applyPackPreset: vi.fn(),
      sidebarPrefs: DEFAULT_SIDEBAR_PREFS,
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
      runtimeCapabilities: {
        version: 'test',
        webui_embedded: false,
        modules: ['pkg/modules/workspace'],
        packs: [],
      },
      runtimeConnected: true,
      settingsOpen: false,
      settingsInitialTab: 'models',
      openSettings: vi.fn(),
      closeSettings: vi.fn(),
      toastMessage: null,
      notify: vi.fn(),
      sessionWorkspaces: { [activeSession.id]: worktreeStatus },
      sessionGitStatuses: { [activeSession.id]: gitStatus },
    };

    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider value={ctx}>
          <WorkspaceHeaderCapsule />
        </WorkbenchStateContext.Provider>
      );
      await flushMicrotasks(8);
    });

    const capsule = container.querySelector('[data-testid="workspace-header-capsule"]');
    expect(capsule).toBeTruthy();
    expect(capsule?.textContent).toContain('feat/ctx');
    expect(capsule?.getAttribute('data-worktree-state')).toBe('clean');
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('ignores stale context git snapshot and re-queries when root_path changes without refreshSessionWorktreeStatus', async () => {
    const plainDirStatus: DTO.WorkspaceStatus = {
      session_id: 'ses_switch',
      bound: true,
      source: 'session',
      root_path: '/tmp/plain-dedicated',
      dir_ready: true,
      dedicated: true,
      blocking_reason: '',
      binding: {
        scope: 'session',
        scope_id: 'ses_switch',
        session_id: 'ses_switch',
        root_path: '/tmp/plain-dedicated',
        created_at: '2026-12-23T00:05:00Z',
        updated_at: '2026-12-23T00:05:00Z',
      },
    };
    const staleWorktreeGit: GitStatus = {
      session_id: 'ses_switch',
      is_git_repo: true,
      root_path: '/tmp/eri/worktrees/ses_switch/feat-old',
      repo_root: '/tmp/repo',
      branch: 'feat/old',
      head_sha: 'abc1234',
      detached: false,
      is_worktree: true,
      managed_worktree: true,
      ahead: 0,
      behind: 0,
      clean: true,
      entries: [],
    };
    const freshPlainGit: GitStatus = {
      session_id: 'ses_switch',
      is_git_repo: false,
      root_path: '/tmp/plain-dedicated',
      detached: false,
      is_worktree: false,
      managed_worktree: false,
      ahead: 0,
      behind: 0,
      clean: true,
      entries: [],
    };

    const fetchSpy = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/sessions/ses_switch/git/status') {
        return jsonResponse(freshPlainGit, { instanceId: 'eb_wt_stale_ctx', seq: 2 });
      }
      throw new Error(`Unexpected fetch: ${url}`);
    });
    vi.stubGlobal('fetch', fetchSpy);

    const activeSession = {
      id: 'ses_switch',
      projectId: 'prj_1',
      title: 'Switched Session',
      updatedAt: '10:05',
      modelId: 'openai/gpt-5',
      status: 'idle' as const,
      bindingMode: 'bound_repo' as const,
      localDir: plainDirStatus.root_path,
      worktreePath: plainDirStatus.root_path,
      workspaceStatus: plainDirStatus,
      activeRunId: '',
    };

    const ctx: WorkbenchStateContextValue = {
      theme: 'light',
      setTheme: vi.fn(),
      toggleTheme: vi.fn(),
      models: [],
      groupedModels: EMPTY_GROUPED_MODELS,
      projects: [],
      sessions: [activeSession],
      activeSessionId: activeSession.id,
      activeSession,
      selectSession: vi.fn(),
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
      enabledPacks: { coding: true, inspector: true, automation: true },
      togglePack: vi.fn(),
      applyPackPreset: vi.fn(),
      sidebarPrefs: DEFAULT_SIDEBAR_PREFS,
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
      runtimeCapabilities: {
        version: 'test',
        webui_embedded: false,
        modules: ['pkg/modules/workspace'],
        packs: [],
      },
      runtimeConnected: true,
      settingsOpen: false,
      settingsInitialTab: 'models',
      openSettings: vi.fn(),
      closeSettings: vi.fn(),
      toastMessage: null,
      notify: vi.fn(),
      sessionWorkspaces: { [activeSession.id]: plainDirStatus },
      sessionGitStatuses: { [activeSession.id]: staleWorktreeGit },
      workspaceDialogTarget: {
        scope: 'session',
        sessionId: activeSession.id,
        openNonce: 1,
      },
    };

    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider value={ctx}>
          <WorkspaceHeaderCapsule />
        </WorkbenchStateContext.Provider>
      );
      await flushMicrotasks(12);
    });

    expect(fetchSpy).toHaveBeenCalledWith(
      '/api/sessions/ses_switch/git/status',
      expect.anything()
    );
    const wsCapsule = container.querySelector('[data-testid="workspace-header-capsule"]');
    expect(wsCapsule).toBeTruthy();
    expect(wsCapsule?.getAttribute('data-worktree-state')).toBe('none');
    expect(wsCapsule?.textContent).not.toContain('feat/old');
    expect(document.body.querySelector('[data-testid="worktree-remove-btn"]')).toBeNull();
  });
});
