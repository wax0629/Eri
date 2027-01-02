// @vitest-environment happy-dom
import React, { act, useRef, useSyncExternalStore } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { GitApi, GitDiff, GitStatus } from '../../api/git';
import { ApiError, type ApiErrorCode } from '../../api/transport';
import {
  WorkbenchStateContext,
  type Message,
  type PackDefinition,
  type Session,
  type WorkbenchStateContextValue,
} from '../../types/eri';
import { AppShell } from '../../shell/AppShell';
import { DEFAULT_SIDEBAR_PREFS, EMPTY_DRAFT_SESSION, EMPTY_GROUPED_MODELS } from '../../shell/workbench/defaults';
import {
  buildGitChangeGroups,
  formatGitBranchLabel,
  formatGitShortSha,
  resolveGitDiffRenderMode,
  splitRelativePath,
} from './filesModel';

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

/* Lightweight mocks for @pierre/trees & @pierre/diffs in happy-dom */
const treeListeners = new Set<() => void>();
const selectedPathsByModel = new WeakMap<object, string[]>();
const pathsByModel = new WeakMap<object, string[]>();
const searchByModel = new WeakMap<object, string>();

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
        ref.current = createModel(opts.preparedInput.paths, opts.initialSelectedPaths ?? []);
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
        () => selector(model),
      ),
    FileTree: ({ model }: { model: ReturnType<typeof createModel> }) => {
      const paths = pathsByModel.get(model) ?? [];
      return (
        <div data-testid="mock-file-tree">
          {paths.map((p) => (
            <button key={p} type="button" onClick={() => model.getItem(p)?.select()}>
              {p}
            </button>
          ))}
        </div>
      );
    },
  };
});

vi.mock('@pierre/diffs/react', () => ({
  File: ({
    file,
    options,
  }: {
    file: { name: string; contents: string };
    options?: { overflow?: string };
  }) => (
    <pre
      data-testid="mock-pierre-file"
      data-file-name={file.name}
      data-overflow={options?.overflow ?? 'scroll'}
    >
      {file.contents}
    </pre>
  ),
  MultiFileDiff: ({
    oldFile,
    newFile,
    options,
  }: {
    oldFile: { name: string; contents: string };
    newFile: { name: string; contents: string };
    options?: { diffStyle?: string; overflow?: string };
  }) => (
    <div
      data-testid="mock-pierre-diff"
      data-file-name={newFile.name}
      data-diff-style={options?.diffStyle ?? 'unified'}
      data-overflow={options?.overflow ?? 'scroll'}
    >
      <span data-testid="diff-old">{oldFile.contents}</span>
      <span data-testid="diff-new">{newFile.contents}</span>
    </div>
  ),
}));

import { FilesPanel, type FilesWorkspaceApi } from './FilesPanel';

async function flushMicrotasks(rounds = 12): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await Promise.resolve();
  }
}

function makeGitError(status: number, code: string, message: string): ApiError {
  return new ApiError(status, code as ApiErrorCode, message);
}

function makeWorkspaceApi(): FilesWorkspaceApi {
  return {
    listProjectWorkspaceFiles: vi.fn(async () => ({
      project_id: 'prj_A',
      source: 'project' as const,
      root_path: '/tmp/repo',
      rel_path: '.',
      resolved_target: 'workspace:.',
      entries: [
        {
          rel_path: 'src/app.ts',
          resolved_target: 'workspace:src/app.ts',
          name: 'app.ts',
          is_dir: false,
          is_symlink: false,
          size_bytes: 42,
          mod_time: '2026-12-17T08:00:00Z',
        },
      ],
      truncated: false,
    })),
    readProjectWorkspaceFileContent: vi.fn(async () => ({
      project_id: 'prj_A',
      source: 'project' as const,
      root_path: '/tmp/repo',
      rel_path: 'src/app.ts',
      resolved_target: 'workspace:src/app.ts',
      content: 'export const app = 1;\n',
      start_line: 1,
      end_line: 1,
      total_lines: 1,
      truncated: false,
      next_offset: 0,
      size_bytes: 22,
      is_binary: false,
      version: 'sha256:1',
    })),
    listSessionWorkspaceFiles: vi.fn(async () => ({
      session_id: 'ses_A',
      source: 'project' as const,
      root_path: '/tmp/repo',
      rel_path: '.',
      resolved_target: 'workspace:.',
      entries: [
        {
          rel_path: 'src/app.ts',
          resolved_target: 'workspace:src/app.ts',
          name: 'app.ts',
          is_dir: false,
          is_symlink: false,
          size_bytes: 42,
          mod_time: '2026-12-17T08:00:00Z',
        },
      ],
      truncated: false,
    })),
    readSessionWorkspaceFileContent: vi.fn(async () => ({
      session_id: 'ses_A',
      source: 'project' as const,
      root_path: '/tmp/repo',
      rel_path: 'src/app.ts',
      resolved_target: 'workspace:src/app.ts',
      content: 'export const app = 1;\n',
      start_line: 1,
      end_line: 1,
      total_lines: 1,
      truncated: false,
      next_offset: 0,
      size_bytes: 22,
      is_binary: false,
      version: 'sha256:1',
    })),
  };
}

function makeBaseContext(
  overrides: Partial<WorkbenchStateContextValue> = {},
): WorkbenchStateContextValue {
  const activeSession: Session = overrides.activeSession ?? {
    ...EMPTY_DRAFT_SESSION,
    id: 'ses_A',
    projectId: 'prj_A',
    title: 'Git 会话',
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
    sessionWorkspaces: {
      ses_A: {
        session_id: 'ses_A',
        bound: true,
        source: 'project',
        root_path: '/tmp/repo',
        dir_ready: true,
        dedicated: false,
        blocking_reason: '',
        binding: null,
      },
    },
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
  container = document.createElement('div');
  document.body.appendChild(container);
  root = createRoot(container);
});

afterEach(() => {
  act(() => {
    root.unmount();
  });
  container.remove();
});

function clickTab(label: string) {
  const tab = Array.from(container.querySelectorAll<HTMLButtonElement>('[role="tab"]')).find(
    (b) => b.textContent?.includes(label),
  );
  if (!tab) throw new Error(`Tab not found: ${label}`);
  tab.click();
}

describe('filesModel git helpers', () => {
  it('groups Staged / Unstaged / Untracked entries and splits dual-modified MM files into both groups', () => {
    const groups = buildGitChangeGroups([
      { path: 'src/both.ts', code: 'MM', staged: true, unstaged: true, untracked: false },
      { path: 'src/staged-only.ts', code: 'A ', staged: true, unstaged: false, untracked: false },
      { path: 'src/unstaged-only.ts', code: ' D', staged: false, unstaged: true, untracked: false },
      { path: 'src/conflict-ud.ts', code: 'UD', staged: false, unstaged: true, untracked: false },
      { path: 'src/conflict-aa.ts', code: 'AA', staged: false, unstaged: true, untracked: false },
      { path: 'notes.md', code: '??', staged: false, unstaged: false, untracked: true },
    ]);

    expect(groups.map((g) => g.key)).toEqual(['staged', 'unstaged', 'untracked']);
    expect(groups.map((g) => g.label)).toEqual(['已暂存', '未暂存', '未跟踪']);
    expect(groups[0].items.map((i) => [i.path, i.badge, i.staged])).toEqual([
      ['src/both.ts', 'M', true],
      ['src/staged-only.ts', 'A', true],
    ]);
    expect(groups[1].items.map((i) => [i.path, i.badge, i.badgeLabel, i.staged])).toEqual([
      ['src/both.ts', 'M', '已修改', false],
      ['src/unstaged-only.ts', 'D', '已删除', false],
      ['src/conflict-ud.ts', 'U', '存在冲突', false],
      ['src/conflict-aa.ts', 'U', '存在冲突', false],
    ]);
    expect(groups[2].items.map((i) => [i.path, i.badge, i.staged])).toEqual([
      ['notes.md', '?', false],
    ]);
  });

  it('formats branch labels, short SHAs, relative paths and render modes accurately', () => {
    expect(formatGitBranchLabel({ branch: 'feat/2b', head_sha: '1234567890', detached: false })).toBe('feat/2b');
    expect(formatGitBranchLabel({ branch: '', head_sha: '1234567890', detached: true })).toBe('游离 HEAD');
    expect(formatGitBranchLabel({ branch: '', head_sha: '', detached: false })).toBe('无初始提交');
    expect(formatGitShortSha('a1b2c3d4e5f6')).toBe('a1b2c3d');
    expect(splitRelativePath('pkg/a/b.go')).toEqual({ dir: 'pkg/a', base: 'b.go' });
    expect(splitRelativePath('README.md')).toEqual({ dir: '', base: 'README.md' });

    const baseDiff: GitDiff = {
      path: 'a.ts',
      staged: false,
      patch: '@@ -1 +1 @@',
      old_content: 'old\n',
      new_content: 'new\n',
      is_binary: false,
      is_new_file: false,
      is_deleted: false,
      added_lines: 1,
      removed_lines: 1,
      truncated: false,
    };
    expect(resolveGitDiffRenderMode(baseDiff, { group: 'unstaged' })).toBe('diff');
    expect(resolveGitDiffRenderMode({ ...baseDiff, is_binary: true }, { group: 'unstaged' })).toBe('binary');
    expect(
      resolveGitDiffRenderMode(
        { ...baseDiff, is_new_file: true, old_content: '', new_content: 'hello\n' },
        { group: 'untracked' },
      ),
    ).toBe('silent-file');
    expect(
      resolveGitDiffRenderMode(
        { ...baseDiff, is_new_file: true, old_content: '', new_content: '' },
        { group: 'untracked' },
      ),
    ).toBe('empty-file');
    expect(
      resolveGitDiffRenderMode(
        { ...baseDiff, is_deleted: true, old_content: '', new_content: '' },
        { group: 'unstaged' },
      ),
    ).toBe('deleted-empty');
    expect(
      resolveGitDiffRenderMode(
        { ...baseDiff, patch: '', old_content: 'same\n', new_content: 'same\n' },
        { group: 'unstaged' },
      ),
    ).toBe('no-text-diff');
  });
});

describe('FilesPanel Git 变更 integration', () => {
  it('renders Git header, grouped Staged/Unstaged/Untracked list, distinguishes staged=true/false diffs, silent File for Untracked, and Split/Wrap toggles', async () => {
    const statusData: GitStatus = {
      session_id: 'ses_A',
      is_git_repo: true,
      root_path: '/tmp/repo',
      repo_root: '/tmp/repo',
      branch: 'feat/git-panel',
      head_sha: 'a1b2c3d4e5f60708091011121314151617181920',
      detached: false,
      is_worktree: false,
      managed_worktree: false,
      ahead: 2,
      behind: 1,
      clean: false,
      entries: [
        { path: 'src/staged.ts', code: 'M ', staged: true, unstaged: false, untracked: false },
        { path: 'src/unstaged.ts', code: ' M', staged: false, unstaged: true, untracked: false },
        { path: 'src/newfile.ts', code: '??', staged: false, unstaged: false, untracked: true },
      ],
    };

    const gitApi: GitApi = {
      getProjectGitStatus: vi.fn(),
      getSessionGitStatus: vi.fn(async () => statusData),
      getProjectGitDiff: vi.fn(),
      getSessionGitDiff: vi.fn(async (_sid, q) => {
        if (q.path === 'src/staged.ts') {
          return {
            session_id: 'ses_A',
            path: 'src/staged.ts',
            staged: true,
            patch: '@@ -1 +1 @@\n-oldStaged\n+newStaged\n',
            old_content: 'oldStaged\n',
            new_content: 'newStaged\n',
            is_binary: false,
            is_new_file: false,
            is_deleted: false,
            added_lines: 1,
            removed_lines: 1,
            truncated: false,
          };
        }
        if (q.path === 'src/unstaged.ts') {
          return {
            session_id: 'ses_A',
            path: 'src/unstaged.ts',
            staged: false,
            patch: '@@ -1 +1 @@\n-oldUnstaged\n+newUnstaged\n',
            old_content: 'oldUnstaged\n',
            new_content: 'newUnstaged\n',
            is_binary: false,
            is_new_file: false,
            is_deleted: false,
            added_lines: 1,
            removed_lines: 1,
            truncated: false,
          };
        }
        return {
          session_id: 'ses_A',
          path: 'src/newfile.ts',
          staged: false,
          patch: '@@ -0,0 +1 @@\n+export const fresh = true;\n',
          old_content: '',
          new_content: 'export const fresh = true;\n',
          is_binary: false,
          is_new_file: true,
          is_deleted: false,
          added_lines: 1,
          removed_lines: 0,
          truncated: false,
        };
      }),
    };

    const ctx = makeBaseContext();
    const workspaceApi = makeWorkspaceApi();

    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider value={ctx}>
          <FilesPanel workspaceApi={workspaceApi} gitApi={gitApi} />
        </WorkbenchStateContext.Provider>,
      );
      await flushMicrotasks();
    });

    expect(gitApi.getSessionGitStatus).not.toHaveBeenCalled();
    expect(container.querySelector('[data-testid="mock-file-tree"]')).toBeTruthy();
    expect(container.querySelector('[data-testid="mock-pierre-file"]')).toBeNull();

    const treeFileBtn = Array.from(
      container.querySelectorAll<HTMLButtonElement>('[data-testid="mock-file-tree"] button'),
    ).find((b) => b.textContent === 'src/app.ts');
    expect(treeFileBtn).toBeTruthy();
    await act(async () => {
      treeFileBtn!.click();
      await flushMicrotasks();
    });
    expect(container.querySelector('[data-testid="mock-file-tree"]')).toBeNull();
    expect(container.textContent).toContain('L1–1 / 1');
    expect(container.textContent).toContain('·');
    expect(container.textContent).toContain('22 B');

    await act(async () => {
      clickTab('Git 变更');
    });
    await act(async () => {
      await import('./GitChangesView');
      await flushMicrotasks(20);
    });
    expect(gitApi.getSessionGitStatus).toHaveBeenCalledTimes(1);

    expect(container.querySelector('[data-testid="git-change-list"]')).toBeNull();
    expect(container.querySelector('[data-testid="git-diff-subheader"]')?.textContent).toContain('3 项变更');
    expect(container.querySelector('[data-testid="git-diff-subheader"]')?.textContent).toContain('已暂存');

    expect(gitApi.getSessionGitDiff).toHaveBeenCalledWith(
      'ses_A',
      { path: 'src/staged.ts', staged: true },
      expect.any(AbortSignal),
    );
    const diffViewer = container.querySelector('[data-testid="git-diff-viewer"]');
    expect(diffViewer?.getAttribute('data-render-mode')).toBe('diff');
    expect(container.querySelector('[data-testid="mock-pierre-diff"]')).toBeTruthy();

    const splitBtn = Array.from(container.querySelectorAll('button')).find(
      (b) => b.textContent?.trim() === 'Split',
    );
    expect(splitBtn).toBeTruthy();
    await act(async () => {
      splitBtn!.click();
      await flushMicrotasks();
    });
    expect(container.querySelector('[data-testid="mock-pierre-diff"]')?.getAttribute('data-diff-style')).toBe(
      'split',
    );

    const wrapBtn = Array.from(container.querySelectorAll('button')).find(
      (b) => b.textContent?.trim() === 'Wrap',
    );
    expect(wrapBtn).toBeTruthy();
    await act(async () => {
      wrapBtn!.click();
      await flushMicrotasks();
    });
    expect(container.querySelector('[data-testid="mock-pierre-diff"]')?.getAttribute('data-overflow')).toBe(
      'wrap',
    );

    const toggleListBtn = container.querySelector<HTMLButtonElement>('[data-testid="git-toggle-list"]');
    expect(toggleListBtn).toBeTruthy();
    await act(async () => {
      toggleListBtn!.click();
      await flushMicrotasks();
    });

    expect(container.querySelector('[data-testid="git-branch-name"]')?.textContent).toBe('feat/git-panel');
    expect(container.querySelector('[data-testid="git-head-sha"]')?.textContent).toBe('a1b2c3d');
    expect(container.querySelector('[data-testid="git-ahead-behind"]')?.textContent).toContain('↑2');
    expect(container.querySelector('[data-testid="git-ahead-behind"]')?.textContent).toContain('↓1');
    expect(container.querySelector('[data-testid="git-group-staged"]')?.textContent).toContain('已暂存');
    expect(container.querySelector('[data-testid="git-group-unstaged"]')?.textContent).toContain('未暂存');
    expect(container.querySelector('[data-testid="git-group-untracked"]')?.textContent).toContain('未跟踪');

    const unstagedBtn = container.querySelector<HTMLButtonElement>(
      '[data-testid="git-change-item"][data-group="unstaged"][data-path="src/unstaged.ts"]',
    );
    expect(unstagedBtn).toBeTruthy();
    await act(async () => {
      unstagedBtn!.click();
      await flushMicrotasks();
    });
    expect(container.querySelector('[data-testid="git-change-list"]')).toBeNull();
    expect(gitApi.getSessionGitDiff).toHaveBeenCalledWith(
      'ses_A',
      { path: 'src/unstaged.ts', staged: false },
      expect.any(AbortSignal),
    );
    expect(container.querySelector('[data-testid="diff-new"]')?.textContent).toContain('newUnstaged');

    await act(async () => {
      container.querySelector<HTMLButtonElement>('[data-testid="git-toggle-list"]')!.click();
      await flushMicrotasks();
    });
    const untrackedBtn = container.querySelector<HTMLButtonElement>(
      '[data-testid="git-change-item"][data-group="untracked"][data-path="src/newfile.ts"]',
    );
    expect(untrackedBtn).toBeTruthy();
    await act(async () => {
      untrackedBtn!.click();
      await flushMicrotasks();
    });
    expect(container.querySelector('[data-testid="git-change-list"]')).toBeNull();
    expect(gitApi.getSessionGitDiff).toHaveBeenCalledWith(
      'ses_A',
      { path: 'src/newfile.ts', staged: false },
      expect.any(AbortSignal),
    );
    expect(container.querySelector('[data-testid="git-diff-viewer"]')?.getAttribute('data-render-mode')).toBe(
      'file',
    );
    expect(container.querySelector('[data-testid="mock-pierre-file"]')?.textContent).toBe(
      'export const fresh = true;',
    );
    expect(container.querySelector('[data-testid="mock-pierre-diff"]')).toBeNull();
    expect(
      Array.from(container.querySelectorAll('button')).some(
        (b) => b.textContent?.trim() === 'Unified' || b.textContent?.trim() === 'Split',
      ),
    ).toBe(false);

    const refreshBtn = container.querySelector<HTMLButtonElement>('button[aria-label="刷新 Git 状态"]');
    expect(refreshBtn).toBeTruthy();
    await act(async () => {
      refreshBtn!.click();
      await flushMicrotasks();
    });
    expect(gitApi.getSessionGitStatus).toHaveBeenCalledTimes(2);
  });

  it('shows restrained degradation notices for non-Git repo (200 & 422), scratch dir, git_unavailable, binary, truncated diff, and dedicated_workspace_missing', async () => {
    const workspaceApi = makeWorkspaceApi();

    // 1) Non-Git repo (422 not_git_repo)
    const notRepoApi: GitApi = {
      getProjectGitStatus: vi.fn(),
      getSessionGitStatus: vi.fn(async () => {
        throw makeGitError(422, 'not_git_repo', 'not a git repository');
      }),
      getProjectGitDiff: vi.fn(),
      getSessionGitDiff: vi.fn(),
    };
    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider value={makeBaseContext()}>
          <FilesPanel workspaceApi={workspaceApi} gitApi={notRepoApi} />
        </WorkbenchStateContext.Provider>,
      );
      await flushMicrotasks();
    });
    await act(async () => {
      clickTab('Git 变更');
      await flushMicrotasks(20);
    });
    expect(container.querySelector('[data-testid="git-not-repo"]')).toBeTruthy();
    expect(container.textContent).toContain('当前目录不是 Git 仓库');

    // 2) Scratch directory (200 is_git_repo: false)
    const scratchApi: GitApi = {
      getProjectGitStatus: vi.fn(),
      getSessionGitStatus: vi.fn(async () => ({
        session_id: 'ses_scratch',
        is_git_repo: false,
        root_path: '/tmp/eri/scratch/ses_scratch',
        detached: false,
        is_worktree: false,
        managed_worktree: false,
        ahead: 0,
        behind: 0,
        clean: false,
        entries: [],
      })),
      getProjectGitDiff: vi.fn(),
      getSessionGitDiff: vi.fn(),
    };
    const scratchCtx = makeBaseContext({
      activeSession: {
        ...EMPTY_DRAFT_SESSION,
        id: 'ses_scratch',
        projectId: 'prj_A',
        title: '草稿会话',
        bindingMode: 'scratch',
      },
      sessionWorkspaces: {
        ses_scratch: {
          session_id: 'ses_scratch',
          bound: false,
          source: 'scratch',
          root_path: '/tmp/eri/scratch/ses_scratch',
          dir_ready: true,
          dedicated: false,
          blocking_reason: '',
          binding: null,
        },
      },
    });
    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider value={scratchCtx}>
          <FilesPanel workspaceApi={workspaceApi} gitApi={scratchApi} />
        </WorkbenchStateContext.Provider>,
      );
      await flushMicrotasks();
    });
    await act(async () => {
      clickTab('Git 变更');
      await flushMicrotasks(20);
    });
    expect(container.querySelector('[data-testid="git-not-repo"]')?.getAttribute('data-git-reason')).toBe(
      'scratch',
    );
    expect(container.textContent).toContain('草稿目录');

    // 3) 503 git_unavailable
    const unavailApi: GitApi = {
      getProjectGitStatus: vi.fn(),
      getSessionGitStatus: vi.fn(async () => {
        throw makeGitError(503, 'git_unavailable', 'git command unavailable');
      }),
      getProjectGitDiff: vi.fn(),
      getSessionGitDiff: vi.fn(),
    };
    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider
          value={makeBaseContext({
            activeSession: { ...EMPTY_DRAFT_SESSION, id: 'ses_unavail', projectId: 'prj_A' },
            sessionWorkspaces: {
              ses_unavail: {
                session_id: 'ses_unavail',
                bound: true,
                source: 'project',
                root_path: '/tmp/repo',
                dir_ready: true,
                dedicated: false,
                blocking_reason: '',
                binding: null,
              },
            },
          })}
        >
          <FilesPanel workspaceApi={workspaceApi} gitApi={unavailApi} />
        </WorkbenchStateContext.Provider>,
      );
      await flushMicrotasks();
    });
    await act(async () => {
      clickTab('Git 变更');
      await flushMicrotasks(20);
    });
    expect(container.querySelector('[data-testid="git-unavailable"]')).toBeTruthy();
    expect(container.textContent).toContain('本机未检测到可用 git');

    // 4) dedicated_workspace_missing -> explicit warning and NEVER queries project repo
    const missingApi: GitApi = {
      getProjectGitStatus: vi.fn(),
      getSessionGitStatus: vi.fn(),
      getProjectGitDiff: vi.fn(),
      getSessionGitDiff: vi.fn(),
    };
    const missingCtx = makeBaseContext({
      activeSession: {
        ...EMPTY_DRAFT_SESSION,
        id: 'ses_missing',
        projectId: 'prj_A',
        bindingMode: 'worktree_missing',
        worktreePath: '/tmp/eri/worktrees/ses_missing/feat',
      },
      sessionWorkspaces: {
        ses_missing: {
          session_id: 'ses_missing',
          bound: true,
          source: 'session',
          root_path: '/tmp/eri/worktrees/ses_missing/feat',
          dir_ready: false,
          dedicated: true,
          blocking_reason: 'dedicated_workspace_missing',
          binding: null,
        },
      },
    });
    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider value={missingCtx}>
          <FilesPanel workspaceApi={workspaceApi} gitApi={missingApi} />
        </WorkbenchStateContext.Provider>,
      );
      await flushMicrotasks();
    });
    await act(async () => {
      clickTab('Git 变更');
      await flushMicrotasks(20);
    });
    expect(
      container.querySelector('[data-testid="git-missing-workspace"]')?.getAttribute('data-missing-reason'),
    ).toBe('dedicated_workspace_missing');
    expect(container.textContent).toContain('已拒绝静默回退');
    expect(missingApi.getProjectGitStatus).not.toHaveBeenCalled();
    expect(missingApi.getSessionGitStatus).not.toHaveBeenCalled();

    // 5) Binary & truncated diff notices
    const edgeDiffApi: GitApi = {
      getProjectGitStatus: vi.fn(),
      getSessionGitStatus: vi.fn(async () => ({
        session_id: 'ses_edge',
        is_git_repo: true,
        root_path: '/tmp/repo',
        branch: 'main',
        head_sha: '1122334455',
        detached: false,
        is_worktree: false,
        managed_worktree: false,
        ahead: 0,
        behind: 0,
        clean: false,
        entries: [
          { path: 'logo.png', code: ' M', staged: false, unstaged: true, untracked: false },
          { path: 'huge.log', code: ' M', staged: false, unstaged: true, untracked: false },
        ],
      })),
      getProjectGitDiff: vi.fn(),
      getSessionGitDiff: vi.fn(async (_sid, q) => {
        if (q.path === 'logo.png') {
          return {
            session_id: 'ses_edge',
            path: 'logo.png',
            staged: false,
            patch: '',
            old_content: '',
            new_content: '',
            is_binary: true,
            is_new_file: false,
            is_deleted: false,
            added_lines: 0,
            removed_lines: 0,
            truncated: false,
          };
        }
        return {
          session_id: 'ses_edge',
          path: 'huge.log',
          staged: false,
          patch: '@@ -1 +1 @@\n-a\n+b\n',
          old_content: 'a\n',
          new_content: 'b\n',
          is_binary: false,
          is_new_file: false,
          is_deleted: false,
          added_lines: 10000,
          removed_lines: 5,
          truncated: true,
        };
      }),
    };
    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider
          value={makeBaseContext({
            activeSession: { ...EMPTY_DRAFT_SESSION, id: 'ses_edge', projectId: 'prj_A' },
            sessionWorkspaces: {
              ses_edge: {
                session_id: 'ses_edge',
                bound: true,
                source: 'project',
                root_path: '/tmp/repo',
                dir_ready: true,
                dedicated: false,
                blocking_reason: '',
                binding: null,
              },
            },
          })}
        >
          <FilesPanel workspaceApi={workspaceApi} gitApi={edgeDiffApi} />
        </WorkbenchStateContext.Provider>,
      );
      await flushMicrotasks();
    });
    await act(async () => {
      clickTab('Git 变更');
      await flushMicrotasks(20);
    });
    expect(container.querySelector('[data-testid="git-diff-binary"]')).toBeTruthy();
    expect(container.textContent).toContain('二进制文件');

    await act(async () => {
      container.querySelector<HTMLButtonElement>('[data-testid="git-toggle-list"]')!.click();
      await flushMicrotasks();
    });
    const hugeBtn = container.querySelector<HTMLButtonElement>(
      '[data-testid="git-change-item"][data-path="huge.log"]',
    );
    await act(async () => {
      hugeBtn!.click();
      await flushMicrotasks();
    });
    expect(container.querySelector('[data-testid="git-diff-truncated"]')).toBeTruthy();
    expect(container.textContent).toContain('截断');
    expect(container.querySelector('[data-testid="mock-pierre-diff"]')).toBeTruthy();
  });

  it('switches repeatedly across 文件树 ↔ Git 变更 ↔ 本轮改动 with zero infinite re-renders', async () => {
    const workspaceApi = makeWorkspaceApi();
    const gitApi: GitApi = {
      getProjectGitStatus: vi.fn(),
      getSessionGitStatus: vi.fn(async () => ({
        session_id: 'ses_switch',
        is_git_repo: true,
        root_path: '/tmp/repo',
        branch: 'main',
        head_sha: '9988776655',
        detached: false,
        is_worktree: false,
        managed_worktree: false,
        ahead: 0,
        behind: 0,
        clean: true,
        entries: [],
      })),
      getProjectGitDiff: vi.fn(),
      getSessionGitDiff: vi.fn(),
    };
    const msg: Message = {
      id: 'msg_1',
      sessionId: 'ses_switch',
      role: 'assistant',
      stepNumber: 1,
      timestamp: '10:00',
      content: 'updated',
      actions: [
        {
          id: 'act_1',
          toolName: 'edit',
          category: 'side_effect',
          title: 'edit src/app.ts',
          argsSummary: 'src/app.ts',
          argsJson: { path: 'src/app.ts' },
          state: 'ACCEPTED',
          diff: {
            actionId: 'act_1',
            filePath: 'src/app.ts',
            language: 'typescript',
            operation: 'edit',
            stepNumber: 1,
            summary: 'updated app.ts',
            addedLines: 1,
            removedLines: 1,
            oldContent: 'export const app = 0;\n',
            newContent: 'export const app = 1;\n',
            unifiedPatch: '@@ -1 +1 @@\n-export const app = 0;\n+export const app = 1;\n',
            timestamp: '10:00',
          },
        },
      ],
    };

    const ctx = makeBaseContext({
      activeSession: { ...EMPTY_DRAFT_SESSION, id: 'ses_switch', projectId: 'prj_A' },
      activeMessages: [msg],
      sessionWorkspaces: {
        ses_switch: {
          session_id: 'ses_switch',
          bound: true,
          source: 'project',
          root_path: '/tmp/repo',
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
          <FilesPanel workspaceApi={workspaceApi} gitApi={gitApi} />
        </WorkbenchStateContext.Provider>,
      );
      await flushMicrotasks();
    });

    for (let i = 0; i < 3; i++) {
      await act(async () => {
        clickTab('Git 变更');
        await flushMicrotasks();
      });
      expect(container.querySelector('[data-testid="git-clean-state"]')).toBeTruthy();

      await act(async () => {
        clickTab('本轮改动');
        await flushMicrotasks();
      });
      expect(container.querySelector('[data-testid="mock-pierre-diff"]')).toBeTruthy();

      await act(async () => {
        clickTab('文件树');
        await flushMicrotasks();
      });
      expect(container.querySelector('[data-testid="mock-file-tree"]')).toBeTruthy();
    }

    expect(gitApi.getSessionGitStatus).toHaveBeenCalledTimes(3);
  });

  it('uses project git endpoints in draft project mode and handles dynamic 422 dedicated_workspace_missing without fallback', async () => {
    const workspaceApi = makeWorkspaceApi();
    const projectGitApi: GitApi = {
      getProjectGitStatus: vi.fn(async () => ({
        project_id: 'prj_draft',
        is_git_repo: true,
        root_path: '/tmp/proj-draft',
        branch: 'main',
        head_sha: 'deadbeef1234',
        detached: false,
        is_worktree: false,
        managed_worktree: false,
        ahead: 0,
        behind: 0,
        clean: false,
        entries: [{ path: 'README.md', code: ' M', staged: false, unstaged: true, untracked: false }],
      })),
      getSessionGitStatus: vi.fn(),
      getProjectGitDiff: vi.fn(async () => ({
        project_id: 'prj_draft',
        path: 'README.md',
        staged: false,
        patch: '@@ -1 +1 @@\n-a\n+b\n',
        old_content: 'a\n',
        new_content: 'b\n',
        is_binary: false,
        is_new_file: false,
        is_deleted: false,
        added_lines: 1,
        removed_lines: 1,
        truncated: false,
      })),
      getSessionGitDiff: vi.fn(),
    };

    const draftCtx = makeBaseContext({
      activeSession: { ...EMPTY_DRAFT_SESSION, id: '', projectId: 'prj_draft' },
      activeSessionId: '',
      draftProjectId: 'prj_draft',
      sessionWorkspaces: {},
      projectWorkspaces: {
        prj_draft: {
          project_id: 'prj_draft',
          bound: true,
          source: 'project',
          root_path: '/tmp/proj-draft',
          dir_ready: true,
          dedicated: false,
          blocking_reason: '',
          binding: null,
        },
      },
    });

    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider value={draftCtx}>
          <FilesPanel workspaceApi={workspaceApi} gitApi={projectGitApi} />
        </WorkbenchStateContext.Provider>,
      );
      await flushMicrotasks();
    });

    await act(async () => {
      clickTab('Git 变更');
    });
    await act(async () => {
      await import('./GitChangesView');
      await flushMicrotasks(20);
    });
    expect(projectGitApi.getProjectGitStatus).toHaveBeenCalledWith(
      'prj_draft',
      undefined,
      expect.any(AbortSignal),
    );
    expect(projectGitApi.getProjectGitDiff).toHaveBeenCalledWith(
      'prj_draft',
      { path: 'README.md', staged: false },
      expect.any(AbortSignal),
    );
    expect(projectGitApi.getSessionGitStatus).not.toHaveBeenCalled();

    // Dynamic 422 dedicated_workspace_missing from /git/status when refreshActiveWorkspace fails
    const refreshMock = vi.fn(async () => null);
    const dynamicMissingApi: GitApi = {
      getProjectGitStatus: vi.fn(),
      getSessionGitStatus: vi.fn(async () => {
        throw makeGitError(422, 'dedicated_workspace_missing', 'worktree removed');
      }),
      getProjectGitDiff: vi.fn(),
      getSessionGitDiff: vi.fn(),
    };
    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider
          value={makeBaseContext({
            activeSession: { ...EMPTY_DRAFT_SESSION, id: 'ses_dyn_miss', projectId: 'prj_A' },
            refreshActiveWorkspace: refreshMock,
            sessionWorkspaces: {
              ses_dyn_miss: {
                session_id: 'ses_dyn_miss',
                bound: true,
                source: 'session',
                root_path: '/tmp/eri/worktrees/ses_dyn_miss/feat',
                dir_ready: true,
                dedicated: true,
                blocking_reason: '',
                binding: null,
              },
            },
          })}
        >
          <FilesPanel workspaceApi={workspaceApi} gitApi={dynamicMissingApi} />
        </WorkbenchStateContext.Provider>,
      );
      await flushMicrotasks();
    });
    await act(async () => {
      clickTab('Git 变更');
      await flushMicrotasks(20);
    });
    expect(refreshMock).toHaveBeenCalledTimes(1);
    expect(
      container.querySelector('[data-testid="git-missing-workspace"]')?.getAttribute('data-missing-reason'),
    ).toBe('dedicated_workspace_missing');
    expect(dynamicMissingApi.getProjectGitStatus).not.toHaveBeenCalled();
  });

  it('guards against out-of-order responses during rapid MM staged/unstaged switching, session switching, and transient refresh failures', async () => {
    function deferred<T>() {
      let resolve!: (value: T) => void;
      let reject!: (reason?: unknown) => void;
      const promise = new Promise<T>((res, rej) => {
        resolve = res;
        reject = rej;
      });
      return { promise, resolve, reject };
    }

    const workspaceApi = makeWorkspaceApi();
    const stagedDiffDeferred = deferred<GitDiff>();
    const unstagedDiffDeferred = deferred<GitDiff>();
    const otherFileDiffDeferred = deferred<GitDiff>();
    const signals: AbortSignal[] = [];

    let statusCall = 0;
    const raceGitApi: GitApi = {
      getProjectGitStatus: vi.fn(),
      getSessionGitStatus: vi.fn(async (sid) => {
        statusCall++;
        if (sid === 'ses_race' && statusCall === 2) {
          throw makeGitError(500, 'internal_error', 'transient git timeout');
        }
        return {
          session_id: sid,
          is_git_repo: true,
          root_path: '/tmp/repo',
          branch: 'feat/race',
          head_sha: 'aaaa1111bbbb',
          detached: false,
          is_worktree: false,
          managed_worktree: false,
          ahead: 0,
          behind: 0,
          clean: false,
          entries: [
            { path: 'src/dual.ts', code: 'MM', staged: true, unstaged: true, untracked: false },
            { path: 'src/other.ts', code: ' M', staged: false, unstaged: true, untracked: false },
          ],
        };
      }),
      getProjectGitDiff: vi.fn(),
      getSessionGitDiff: vi.fn((_sid, q, signal) => {
        if (signal) signals.push(signal);
        if (q.path === 'src/dual.ts' && q.staged) {
          return stagedDiffDeferred.promise;
        }
        if (q.path === 'src/dual.ts' && !q.staged) {
          return unstagedDiffDeferred.promise;
        }
        return otherFileDiffDeferred.promise;
      }),
    };

    const raceCtx = makeBaseContext({
      activeSession: { ...EMPTY_DRAFT_SESSION, id: 'ses_race', projectId: 'prj_A' },
      sessionWorkspaces: {
        ses_race: {
          session_id: 'ses_race',
          bound: true,
          source: 'project',
          root_path: '/tmp/repo',
          dir_ready: true,
          dedicated: false,
          blocking_reason: '',
          binding: null,
        },
      },
    });

    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider value={raceCtx}>
          <FilesPanel workspaceApi={workspaceApi} gitApi={raceGitApi} />
        </WorkbenchStateContext.Provider>,
      );
      await flushMicrotasks();
    });

    // Open Git 变更 -> auto-selects Staged src/dual.ts (staged=true), which stays pending
    await act(async () => {
      clickTab('Git 变更');
      await flushMicrotasks(20);
    });
    expect(raceGitApi.getSessionGitDiff).toHaveBeenCalledWith(
      'ses_race',
      { path: 'src/dual.ts', staged: true },
      expect.any(AbortSignal),
    );

    await act(async () => {
      container.querySelector<HTMLButtonElement>('[data-testid="git-toggle-list"]')!.click();
      await flushMicrotasks();
    });
    const unstagedDualBtn = container.querySelector<HTMLButtonElement>(
      '[data-testid="git-change-item"][data-group="unstaged"][data-path="src/dual.ts"]',
    );
    expect(unstagedDualBtn).toBeTruthy();
    await act(async () => {
      unstagedDualBtn!.click();
      await flushMicrotasks();
    });
    expect(signals[0]?.aborted).toBe(true);
    expect(raceGitApi.getSessionGitDiff).toHaveBeenCalledWith(
      'ses_race',
      { path: 'src/dual.ts', staged: false },
      expect.any(AbortSignal),
    );

    // Newer unstaged diff resolves first
    await act(async () => {
      unstagedDiffDeferred.resolve({
        session_id: 'ses_race',
        path: 'src/dual.ts',
        staged: false,
        patch: '@@ -1 +1 @@\n-index\n+worktree\n',
        old_content: 'index\n',
        new_content: 'worktree\n',
        is_binary: false,
        is_new_file: false,
        is_deleted: false,
        added_lines: 1,
        removed_lines: 1,
        truncated: false,
      });
      await flushMicrotasks();
    });
    expect(container.querySelector('[data-testid="diff-new"]')?.textContent).toContain('worktree');

    // Late stale staged diff resolves AFTERWARDS -> must NOT overwrite worktree diff
    await act(async () => {
      stagedDiffDeferred.resolve({
        session_id: 'ses_race',
        path: 'src/dual.ts',
        staged: true,
        patch: '@@ -1 +1 @@\n-head\n+stale-index\n',
        old_content: 'head\n',
        new_content: 'stale-index\n',
        is_binary: false,
        is_new_file: false,
        is_deleted: false,
        added_lines: 1,
        removed_lines: 1,
        truncated: false,
      });
      await flushMicrotasks();
    });
    expect(container.querySelector('[data-testid="diff-new"]')?.textContent).toContain('worktree');
    expect(container.querySelector('[data-testid="diff-new"]')?.textContent).not.toContain('stale-index');

    // Trigger manual refresh that fails transiently -> stale list stays visible and clicking src/other.ts still works
    const refreshBtn = container.querySelector<HTMLButtonElement>('button[aria-label="刷新 Git 状态"]');
    await act(async () => {
      refreshBtn!.click();
      await flushMicrotasks(20);
    });
    expect(container.textContent).toContain('transient git timeout');
    expect(container.querySelector('[data-testid="diff-new"]')?.textContent).toContain('worktree');

    await act(async () => {
      container.querySelector<HTMLButtonElement>('[data-testid="git-toggle-list"]')!.click();
      await flushMicrotasks();
    });
    const otherBtn = container.querySelector<HTMLButtonElement>(
      '[data-testid="git-change-item"][data-path="src/other.ts"]',
    );
    await act(async () => {
      otherBtn!.click();
      await flushMicrotasks();
    });
    await act(async () => {
      otherFileDiffDeferred.resolve({
        session_id: 'ses_race',
        path: 'src/other.ts',
        staged: false,
        patch: '@@ -1 +1 @@\n-oldOther\n+newOther\n',
        old_content: 'oldOther\n',
        new_content: 'newOther\n',
        is_binary: false,
        is_new_file: false,
        is_deleted: false,
        added_lines: 1,
        removed_lines: 1,
        truncated: false,
      });
      await flushMicrotasks();
    });
    expect(container.querySelector('[data-testid="diff-new"]')?.textContent).toContain('newOther');

    // Session switch race: slow status for ses_old must be aborted and never leak into ses_new
    const oldStatusDeferred = deferred<GitStatus>();
    const newStatusDeferred = deferred<GitStatus>();
    let oldStatusSignal: AbortSignal | undefined;
    const switchGitApi: GitApi = {
      getProjectGitStatus: vi.fn(),
      getSessionGitStatus: vi.fn((sid, signal) => {
        if (sid === 'ses_old') {
          oldStatusSignal = signal;
          return oldStatusDeferred.promise;
        }
        return newStatusDeferred.promise;
      }),
      getProjectGitDiff: vi.fn(),
      getSessionGitDiff: vi.fn(),
    };

    const makeSessCtx = (id: string) =>
      makeBaseContext({
        activeSession: { ...EMPTY_DRAFT_SESSION, id, projectId: 'prj_A' },
        sessionWorkspaces: {
          [id]: {
            session_id: id,
            bound: true,
            source: 'project',
            root_path: `/tmp/${id}`,
            dir_ready: true,
            dedicated: false,
            blocking_reason: '',
            binding: null,
          },
        },
      });

    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider value={makeSessCtx('ses_old')}>
          <FilesPanel workspaceApi={workspaceApi} gitApi={switchGitApi} />
        </WorkbenchStateContext.Provider>,
      );
      await flushMicrotasks();
    });
    await act(async () => {
      clickTab('Git 变更');
      await flushMicrotasks();
    });
    expect(oldStatusSignal?.aborted).toBe(false);

    // Switch to ses_new before ses_old status resolves
    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider value={makeSessCtx('ses_new')}>
          <FilesPanel workspaceApi={workspaceApi} gitApi={switchGitApi} />
        </WorkbenchStateContext.Provider>,
      );
      await flushMicrotasks();
    });
    expect(oldStatusSignal?.aborted).toBe(true);

    await act(async () => {
      clickTab('Git 变更');
      await flushMicrotasks();
    });

    await act(async () => {
      newStatusDeferred.resolve({
        session_id: 'ses_new',
        is_git_repo: true,
        root_path: '/tmp/ses_new',
        branch: 'branch-new',
        head_sha: '222222222222',
        detached: false,
        is_worktree: false,
        managed_worktree: false,
        ahead: 0,
        behind: 0,
        clean: true,
        entries: [],
      });
      oldStatusDeferred.resolve({
        session_id: 'ses_old',
        is_git_repo: true,
        root_path: '/tmp/ses_old',
        branch: 'branch-old-leaked',
        head_sha: '111111111111',
        detached: false,
        is_worktree: false,
        managed_worktree: false,
        ahead: 0,
        behind: 0,
        clean: true,
        entries: [],
      });
      await flushMicrotasks();
    });

    expect(container.querySelector('[data-testid="git-branch-name"]')?.textContent).toBe('branch-new');
    expect(container.textContent).not.toContain('branch-old-leaked');
  });

  it('supports full-height tree ⇄ reader cycling (including same-file re-click), quick file switcher Popover, inline truncated hint, multi-diff Popover, and AppShell single-header merge', async () => {
    const makeEntry = (rel_path: string, size_bytes: number) => ({
      rel_path,
      resolved_target: `workspace:${rel_path}`,
      name: rel_path.split('/').at(-1)!,
      is_dir: false,
      is_symlink: false,
      size_bytes,
      mod_time: '2026-12-17T08:00:00Z',
    });
    const workspaceApi: FilesWorkspaceApi = {
      listProjectWorkspaceFiles: vi.fn(),
      readProjectWorkspaceFileContent: vi.fn(),
      listSessionWorkspaceFiles: vi.fn(async () => ({
        session_id: 'ses_A',
        source: 'project' as const,
        root_path: '/tmp/repo',
        rel_path: '.',
        resolved_target: 'workspace:.',
        entries: [makeEntry('src/app.ts', 42), makeEntry('src/utils/math.ts', 64)],
        truncated: true,
      })),
      readSessionWorkspaceFileContent: vi.fn(async (_sid, q) => ({
        session_id: 'ses_A',
        source: 'project' as const,
        root_path: '/tmp/repo',
        rel_path: q.path,
        resolved_target: `workspace:${q.path}`,
        content: `// file: ${q.path}\n`,
        start_line: 1,
        end_line: 1,
        total_lines: 1,
        truncated: false,
        next_offset: 0,
        size_bytes: q.path.includes('math') ? 64 : 42,
        is_binary: false,
        version: `sha256:${q.path}`,
      })),
    };

    const makeDiffAct = (
      id: string,
      operation: 'edit' | 'write',
      filePath: string,
      stepNumber: number,
      oldContent: string,
      newContent: string,
    ) => ({
      id,
      toolName: operation,
      category: 'side_effect' as const,
      title: `${operation} ${filePath}`,
      argsSummary: filePath,
      argsJson: { path: filePath },
      state: 'ACCEPTED' as const,
      diff: {
        actionId: id,
        filePath,
        language: 'typescript',
        operation,
        stepNumber,
        summary: `${operation} ${filePath}`,
        addedLines: 2,
        removedLines: oldContent ? 1 : 0,
        oldContent,
        newContent,
        unifiedPatch: '',
        timestamp: '10:00',
      },
    });

    const twoDiffMsg: Message = {
      id: 'msg_diffs',
      sessionId: 'ses_A',
      role: 'assistant',
      stepNumber: 1,
      timestamp: '10:00',
      content: 'edited two files',
      actions: [
        makeDiffAct('act_d1', 'edit', 'src/app.ts', 1, 'const a = 1;\n', 'const a = 2;\n'),
        makeDiffAct('act_d2', 'write', 'src/utils/math.ts', 2, '', 'export const add = 1;\n'),
      ],
    };

    const filesPack: PackDefinition = {
      id: 'coding',
      name: 'Coding Pack',
      tagline: '',
      description: '',
      category: 'builtin',
      backendModules: ['pkg/modules/workspace'],
      contributedSlots: ['sidebar'],
      sidebarViews: [
        {
          id: 'files',
          title: 'Files',
          render: () => <FilesPanel workspaceApi={workspaceApi} />,
        },
      ],
    };

    if (typeof globalThis.ResizeObserver === 'undefined') {
      vi.stubGlobal(
        'ResizeObserver',
        class {
          observe() {}
          unobserve() {}
          disconnect() {}
        },
      );
    }

    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider
          value={makeBaseContext({
            packs: [filesPack],
            activeMessages: [twoDiffMsg],
          })}
        >
          <AppShell />
        </WorkbenchStateContext.Provider>,
      );
      await flushMicrotasks(12);
    });

    const sidebarAside = container.querySelector('aside[aria-label="侧栏视图"]')!;
    expect(sidebarAside).toBeTruthy();
    expect(sidebarAside.querySelectorAll('[role="tablist"]')).toHaveLength(1);
    expect(sidebarAside.querySelectorAll('button[aria-label="收起右侧面板"]')).toHaveLength(1);

    expect(container.querySelector('[data-testid="files-truncated-hint"]')?.textContent).toBe('前 2 项');
    expect(container.textContent).not.toContain('目录条目较多，已展示前');
    expect(container.querySelector('[data-testid="mock-file-tree"]')).toBeTruthy();
    expect(container.querySelector('[data-testid="mock-pierre-file"]')).toBeNull();

    const clickTreeFile = async (path: string) => {
      const btn = Array.from(
        container.querySelectorAll<HTMLButtonElement>('[data-testid="mock-file-tree"] button'),
      ).find((b) => b.textContent === path);
      expect(btn).toBeTruthy();
      await act(async () => {
        btn!.click();
        await flushMicrotasks();
      });
    };

    await clickTreeFile('src/app.ts');
    expect(container.querySelector('[data-testid="mock-file-tree"]')).toBeNull();
    expect(
      container.querySelector('[data-testid="mock-pierre-file"]')?.getAttribute('data-file-name'),
    ).toBe('src/app.ts');

    await act(async () => {
      container.querySelector<HTMLButtonElement>('[data-testid="files-back-to-tree"]')!.click();
      await flushMicrotasks();
    });
    expect(container.querySelector('[data-testid="mock-file-tree"]')).toBeTruthy();
    expect(container.querySelector('[data-testid="files-return-to-reader"]')?.textContent).toContain(
      '返回 app.ts',
    );

    await clickTreeFile('src/app.ts');
    expect(container.querySelector('[data-testid="mock-file-tree"]')).toBeNull();
    expect(
      container.querySelector('[data-testid="mock-pierre-file"]')?.getAttribute('data-file-name'),
    ).toBe('src/app.ts');

    await act(async () => {
      container.querySelector<HTMLButtonElement>('[data-testid="files-quick-switcher-trigger"]')!.click();
      await flushMicrotasks();
    });
    const switcherPopover = document.body.querySelector('[data-testid="files-quick-switcher-popover"]');
    expect(switcherPopover).toBeTruthy();
    const mathOption = document.body.querySelector<HTMLButtonElement>(
      '[data-testid="files-quick-switcher-item"][data-path="src/utils/math.ts"]',
    );
    expect(mathOption).toBeTruthy();
    await act(async () => {
      mathOption!.click();
      await flushMicrotasks();
    });
    expect(
      container.querySelector('[data-testid="mock-pierre-file"]')?.getAttribute('data-file-name'),
    ).toBe('src/utils/math.ts');

    await act(async () => {
      clickTab('本轮改动');
      await flushMicrotasks();
    });
    const actionSwitcherTrigger = container.querySelector<HTMLButtonElement>(
      '[data-testid="action-diffs-switcher-trigger"]',
    );
    expect(actionSwitcherTrigger?.textContent).toContain('2 处改动');
    await act(async () => {
      actionSwitcherTrigger!.click();
      await flushMicrotasks();
    });
    const secondDiffOpt = document.body.querySelector<HTMLButtonElement>(
      '[data-testid="action-diff-option"][data-action-id="act_d2"]',
    );
    expect(secondDiffOpt).toBeTruthy();
    await act(async () => {
      secondDiffOpt!.click();
      await flushMicrotasks();
    });
    expect(
      container.querySelector('[data-testid="mock-pierre-file"]')?.getAttribute('data-file-name'),
    ).toBe('src/utils/math.ts');

    const openCurrentBtn = Array.from(container.querySelectorAll('button')).find((b) =>
      b.textContent?.includes('打开当前文件'),
    );
    expect(openCurrentBtn).toBeTruthy();
    await act(async () => {
      openCurrentBtn!.click();
      await flushMicrotasks();
    });
    expect(container.querySelector('[data-testid="files-reader-header"]')).toBeTruthy();
    expect(
      container.querySelector('[data-testid="mock-pierre-file"]')?.getAttribute('data-file-name'),
    ).toBe('src/utils/math.ts');

    const multiViewPack: PackDefinition = {
      ...filesPack,
      sidebarViews: [
        ...filesPack.sidebarViews!,
        { id: 'extra', title: 'Extra', render: () => <div>extra</div> },
      ],
    };
    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider
          value={makeBaseContext({
            packs: [multiViewPack],
            sidebarPrefs: [
              ...DEFAULT_SIDEBAR_PREFS,
              { viewId: 'extra', packId: 'coding', title: 'Extra', visible: true, order: 1 },
            ],
          })}
        >
          <AppShell />
        </WorkbenchStateContext.Provider>,
      );
      await flushMicrotasks(8);
    });
    const multiAside = container.querySelector('aside[aria-label="侧栏视图"]')!;
    expect(multiAside.querySelectorAll('[role="tablist"]')).toHaveLength(2);
    expect(multiAside.querySelectorAll('button[aria-label="收起右侧面板"]')).toHaveLength(1);
  });
});
