// @vitest-environment happy-dom
import React, { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { FsApi, HostDirsResponse } from '../../api/fs';
import { ApiError } from '../../api/transport';
import type * as DTO from '../../api/types';
import type { WorktreeInfo } from '../../api/worktree';
import { WorkbenchProvider } from '../../App';
import { useWorkbench, type WorkbenchStateContextValue } from '../../types/eri';
import { LeftNav } from '../LeftNav';
import { LocalDirBrowser, LocalDirPickerDialog, splitPathForCompletion } from '../LocalDirBrowser';
import { WorkspaceHeaderCapsule } from '../WorkspaceControls';
import { ComposerBar } from '../dialogue/ComposerBar';
import { EMPTY_GROUPED_MODELS } from './defaults';

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

let uxInstanceCounter = 0;

class FakeEventSource extends EventTarget {
  static CLOSED = 2;
  readyState = 1;
  onopen: ((ev: Event) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  constructor(readonly url: string) {
    super();
  }
  close(): void {
    this.readyState = FakeEventSource.CLOSED;
  }
}

const jsonRes = (body: unknown, instanceId: string, status = 200, seq = 1) =>
  status === 204
    ? new Response(null, {
        status,
        headers: { 'X-Eri-Event-Instance': instanceId, 'X-Eri-Snapshot-Seq': String(seq) },
      })
    : new Response(JSON.stringify(body), {
        status,
        headers: {
          'Content-Type': 'application/json',
          'X-Eri-Event-Instance': instanceId,
          'X-Eri-Snapshot-Seq': String(seq),
        },
      });

const pageBody = <T,>(items: T[]): DTO.Page<T> => ({ items, next_marker: '', has_more: false });

async function flush(rounds = 14): Promise<void> {
  for (let i = 0; i < rounds; i++) await Promise.resolve();
}

function setInput(el: HTMLInputElement | HTMLTextAreaElement, value: string): void {
  const proto =
    el instanceof HTMLTextAreaElement
      ? Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value')
      : Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value');
  proto?.set?.call(el, value);
  el.dispatchEvent(new Event('input', { bubbles: true }));
}

function makeProjectDTO(id: string, name: string): DTO.Project {
  return {
    id,
    name,
    repo_ref: '',
    metadata: {},
    created_at: '2026-12-24T10:00:00Z',
    updated_at: '2026-12-24T10:00:00Z',
  };
}

function makeSessionDTO(id: string, projectId: string, title: string): DTO.Session {
  return {
    id,
    project_id: projectId,
    parent_session_id: '',
    forked_up_to_seq: 0,
    title,
    active_model: '',
    thinking_level: '',
    paused: false,
    archived_at: null,
    version: 1,
    metadata: {},
    created_at: '2026-12-24T10:00:00Z',
    updated_at: '2026-12-24T10:00:00Z',
  };
}

function installBaseFetch(
  instanceId: string,
  handler: (url: URL, method: string, init?: RequestInit) => Response | Promise<Response> | undefined
) {
  let seq = 1;
  vi.stubGlobal('EventSource', FakeEventSource);
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'http://127.0.0.1:8080');
      const method = (init?.method ?? 'GET').toUpperCase();
      const custom = handler(url, method, init);
      if (custom) return custom;
      if (url.pathname === '/api/capabilities') {
        return jsonRes(
          { version: '0.1.0', webui_embedded: false, modules: ['core', 'pkg/modules/workspace'], packs: [] },
          instanceId,
          200,
          seq
        );
      }
      if (url.pathname === '/api/models') return jsonRes(EMPTY_GROUPED_MODELS, instanceId, 200, seq);
      if (url.pathname.endsWith('/messages') || url.pathname.endsWith('/runs')) {
        return jsonRes(pageBody([]), instanceId, 200, seq);
      }
      return jsonRes({ error: { code: 'not_found', message: url.pathname } }, instanceId, 404, ++seq);
    })
  );
}

let container: HTMLDivElement;
let root: Root;

beforeEach(() => {
  container = document.createElement('div');
  document.body.appendChild(container);
  root = createRoot(container);
  if (typeof globalThis.ResizeObserver === 'undefined') {
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} });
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

describe('LocalDirBrowser interactions & stale response guards', () => {
  it('parses absolute and tilde paths for prefix completion', () => {
    expect(splitPathForCompletion('/Users/alice/pro')).toEqual({ parentPath: '/Users/alice', prefix: 'pro' });
    expect(splitPathForCompletion('/Users/alice/projects/')).toEqual({ parentPath: '/Users/alice/projects', prefix: '' });
    expect(splitPathForCompletion('~/er')).toEqual({ parentPath: '~', prefix: 'er' });
    expect(splitPathForCompletion('relative/path')).toBeNull();
  });

  it('drops stale autocomplete responses and supports hidden toggle + inline mkdir with error mapping', async () => {
    vi.useFakeTimers();
    let resolveSlow!: (res: HostDirsResponse) => void;
    let resolveFast!: (res: HostDirsResponse) => void;
    let createMode: 'ok' | 'conflict' | 'forbidden' | 'invalid' = 'conflict';
    const entries: HostDirsResponse['entries'] = [
      { name: 'eri', path: '/Users/alice/projects/eri', is_git_repo: true, is_symlink: false, hidden: false },
    ];

    const fsClient: FsApi = {
      listHostDirs: vi.fn((params) => {
        if (params?.prefix === 'e') return new Promise<HostDirsResponse>((r) => { resolveSlow = r; });
        if (params?.prefix === 'er') return new Promise<HostDirsResponse>((r) => { resolveFast = r; });
        return Promise.resolve<HostDirsResponse>({
          path: params?.path || '/Users/alice/projects',
          parent_path: '/Users/alice',
          home_path: '/Users/alice',
          is_git_repo: false,
          shortcuts: [{ label: 'Home', path: '/Users/alice', kind: 'home' as const }],
          entries: params?.show_hidden
            ? [...entries, { name: '.hidden', path: '/Users/alice/projects/.hidden', is_git_repo: false, is_symlink: false, hidden: true }]
            : entries,
          truncated: false,
        });
      }),
      createHostDir: vi.fn(async (input) => {
        if (createMode === 'conflict') throw new ApiError(409, 'conflict', 'exists');
        if (createMode === 'forbidden') throw new ApiError(403, 'forbidden', 'denied');
        if (createMode === 'invalid') throw new ApiError(400, 'invalid_input', 'bad');
        const nextPath = `${input.parent_path}/${input.name}`;
        entries.push({ name: input.name, path: nextPath, is_git_repo: false, is_symlink: false, hidden: false });
        return { name: input.name, path: nextPath, parent_path: input.parent_path, is_git_repo: false };
      }),
    };

    const onSelect = vi.fn();
    await act(async () => {
      root.render(<LocalDirBrowser onSelect={onSelect} fsClient={fsClient} />);
      await flush(8);
    });
    expect(container.textContent).toContain('主目录');
    expect(container.textContent).toContain('Git');

    const pathInput = container.querySelector('input[aria-label="本机目录路径"]') as HTMLInputElement;
    await act(async () => {
      setInput(pathInput, '/Users/alice/projects/e');
      vi.advanceTimersByTime(170);
      await flush(6);
      setInput(pathInput, '/Users/alice/projects/er');
      vi.advanceTimersByTime(170);
      await flush(6);
    });

    await act(async () => {
      resolveFast({
        path: '/Users/alice/projects',
        parent_path: '/Users/alice',
        home_path: '/Users/alice',
        is_git_repo: false,
        shortcuts: [],
        entries: [{ name: 'eri-latest', path: '/Users/alice/projects/eri-latest', is_git_repo: true, is_symlink: false, hidden: false }],
        truncated: false,
      });
      await flush(6);
      resolveSlow({
        path: '/Users/alice/projects',
        parent_path: '/Users/alice',
        home_path: '/Users/alice',
        is_git_repo: false,
        shortcuts: [],
        entries: [{ name: 'stale-folder', path: '/Users/alice/projects/stale-folder', is_git_repo: false, is_symlink: false, hidden: false }],
        truncated: false,
      });
      await flush(6);
    });

    const suggestText = container.querySelector('[data-testid="dir-browser-suggestions"]')?.textContent ?? '';
    expect(suggestText).toContain('eri-latest');
    expect(suggestText).not.toContain('stale-folder');

    // Editing input immediately dismisses stale suggestions so Enter navigates to the newly typed path.
    await act(async () => {
      setInput(pathInput, '/Users/alice/projects');
      pathInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
      await flush(6);
    });
    expect(container.querySelector('[data-testid="dir-browser-suggestions"]')).toBeNull();
    expect(onSelect).toHaveBeenLastCalledWith({ path: '/Users/alice/projects', isGitRepo: false });

    await act(async () => {
      (container.querySelector('[data-testid="dir-browser-toggle-hidden"]') as HTMLButtonElement).click();
      await flush(6);
    });
    expect(container.textContent).toContain('.hidden');

    await act(async () => {
      (container.querySelector('[data-testid="dir-browser-new-folder-btn"]') as HTMLButtonElement).click();
      await flush(6);
    });
    const dirInput = container.querySelector('[data-testid="dir-browser-new-folder-input"]') as HTMLInputElement;
    const submitBtn = container.querySelector('[data-testid="dir-browser-new-folder-submit"]') as HTMLButtonElement;
    await act(async () => {
      setInput(dirInput, 'fresh-app');
      await flush(4);
    });

    for (const [mode, expected] of [['conflict', '已存在'], ['forbidden', '无权'], ['invalid', '无效']] as const) {
      createMode = mode;
      await act(async () => { submitBtn.click(); await flush(6); });
      expect(container.querySelector('[data-testid="dir-browser-new-folder-error"]')?.textContent).toContain(expected);
    }

    createMode = 'ok';
    await act(async () => { submitBtn.click(); await flush(8); });
    expect(container.querySelector('[data-testid="dir-browser-new-folder-bar"]')).toBeNull();
    expect(onSelect).toHaveBeenLastCalledWith({ path: '/Users/alice/projects/fresh-app', isGitRepo: false });
  });
});

describe('Unified New Project, Draft Workspace Bar & TopBar Q4 flows', () => {
  it('rolls back project on workspace bind failure and enters draft chat on success', async () => {
    const instanceId = `eb_ux_proj_${++uxInstanceCounter}`;
    let failBind = true;
    let projectSeq = 0;
    const projects: DTO.Project[] = [];
    const deleted: string[] = [];

    installBaseFetch(instanceId, (url, method, init) => {
      if (url.pathname === '/api/projects' && method === 'GET') return jsonRes(pageBody(projects), instanceId);
      if (url.pathname === '/api/sessions' && method === 'GET') return jsonRes(pageBody([]), instanceId);
      if (url.pathname === '/api/fs/dirs' && method === 'GET') {
        return jsonRes(
          {
            path: '/Users/alice/projects',
            parent_path: '/Users/alice',
            home_path: '/Users/alice',
            is_git_repo: false,
            shortcuts: [{ label: 'Home', path: '/Users/alice', kind: 'home' }],
            entries: [{ name: 'alpha-repo', path: '/Users/alice/projects/alpha-repo', is_git_repo: true, is_symlink: false, hidden: false }],
            truncated: false,
          },
          instanceId
        );
      }
      if (url.pathname === '/api/projects' && method === 'POST') {
        const body = JSON.parse(String(init?.body ?? '{}')) as { name: string };
        const p = makeProjectDTO(`prj_${++projectSeq}`, body.name);
        projects.push(p);
        return jsonRes(p, instanceId, 201, 2);
      }
      if (url.pathname.endsWith('/workspace') && method === 'PUT') {
        if (failBind) return jsonRes({ error: { code: 'workspace_missing', message: 'missing' } }, instanceId, 422, 3);
        const pid = url.pathname.split('/')[3];
        const body = JSON.parse(String(init?.body ?? '{}')) as { root_path: string };
        return jsonRes(
          { project_id: pid, bound: true, source: 'project', root_path: body.root_path, dir_ready: true, dedicated: false, blocking_reason: '', binding: null },
          instanceId,
          200,
          4
        );
      }
      if (url.pathname.startsWith('/api/projects/') && method === 'DELETE') {
        const pid = url.pathname.split('/')[3];
        deleted.push(pid);
        const idx = projects.findIndex((p) => p.id === pid);
        if (idx >= 0) projects.splice(idx, 1);
        return jsonRes(null, instanceId, 204, 5);
      }
      return undefined;
    });

    const ctxRef: { current: WorkbenchStateContextValue | null } = { current: null };
    function Harness() {
      ctxRef.current = useWorkbench();
      return <LeftNav />;
    }

    await act(async () => {
      root.render(<WorkbenchProvider><Harness /></WorkbenchProvider>);
      await flush(16);
    });

    await act(async () => {
      (container.querySelector('[data-testid="left-nav-new-project-btn"]') as HTMLButtonElement).click();
      await flush(14);
    });

    const dialog = document.body.querySelector('[data-testid="new-project-dialog"]')!;
    expect(dialog.querySelector('[data-testid="new-project-selected-path"]')).toBeNull();
    expect(dialog.querySelector('[data-testid="dir-browser-list"]')?.className).toContain('h-[224px]');
    const folderBtn = Array.from(dialog.querySelectorAll('button')).find((b) => b.textContent?.includes('alpha-repo'))!;
    await act(async () => { folderBtn.click(); await flush(6); });
    expect((document.body.querySelector('#eri-new-project-name') as HTMLInputElement).value).toBe('alpha-repo');
    expect(dialog.querySelector('[data-testid="new-project-selected-path"]')).toBeNull();

    const submitBtn = document.body.querySelector('[data-testid="new-project-submit-btn"]') as HTMLButtonElement;
    await act(async () => { submitBtn.click(); await flush(16); });
    expect(deleted).toEqual(['prj_1']);
    expect(ctxRef.current?.projects).toHaveLength(0);
    expect(document.body.querySelector('[data-testid="new-project-error"]')?.textContent).toContain('不存在');

    failBind = false;
    await act(async () => { submitBtn.click(); await flush(16); });
    expect(document.body.querySelector('[data-testid="new-project-dialog"]')).toBeNull();
    expect(ctxRef.current?.projects.map((p) => p.id)).toEqual(['prj_2']);
    expect(ctxRef.current?.activeSessionId).toBe('');
    expect(ctxRef.current?.draftProjectId).toBe('prj_2');
  });

  it('sequences first message from Draft ad-hoc Git dir + Worktree and rolls back session on Worktree failure', async () => {
    const instanceId = `eb_ux_draft_${++uxInstanceCounter}`;
    let failWorktree = true;
    const callLog: string[] = [];
    const createdProjects: DTO.Project[] = [];
    const createdSessions: DTO.Session[] = [];

    installBaseFetch(instanceId, (url, method, init) => {
      if (url.pathname === '/api/projects' && method === 'GET') return jsonRes(pageBody(createdProjects), instanceId);
      if (url.pathname === '/api/sessions' && method === 'GET') return jsonRes(pageBody(createdSessions), instanceId);
      if (url.pathname === '/api/fs/dirs' && method === 'GET') {
        return jsonRes(
          { path: '/Users/alice/projects/demo-git', parent_path: '/Users/alice/projects', home_path: '/Users/alice', is_git_repo: true, shortcuts: [], entries: [], truncated: false },
          instanceId
        );
      }
      if (url.pathname === '/api/projects' && method === 'POST') {
        callLog.push('POST /api/projects');
        const p = makeProjectDTO('prj_auto_1', JSON.parse(String(init?.body ?? '{}')).name);
        createdProjects.push(p);
        return jsonRes(p, instanceId, 201, 2);
      }
      if (url.pathname === '/api/projects/prj_auto_1/workspace' && method === 'PUT') {
        callLog.push('PUT /api/projects/prj_auto_1/workspace');
        const root_path = JSON.parse(String(init?.body ?? '{}')).root_path;
        return jsonRes({ project_id: 'prj_auto_1', bound: true, source: 'project', root_path, dir_ready: true, dedicated: false, blocking_reason: '', binding: null }, instanceId, 200, 3);
      }
      if (url.pathname === '/api/sessions' && method === 'POST') {
        const sid = `ses_draft_${createdSessions.length + 1}`;
        callLog.push(`POST /api/sessions:${sid}`);
        const body = JSON.parse(String(init?.body ?? '{}'));
        const s = makeSessionDTO(sid, body.project_id ?? '', body.title ?? '');
        createdSessions.push(s);
        return jsonRes(s, instanceId, 201, 4);
      }
      if (url.pathname.endsWith('/worktree') && method === 'POST') {
        const sid = url.pathname.split('/')[3];
        callLog.push(`POST /api/sessions/${sid}/worktree`);
        if (failWorktree) return jsonRes({ error: { code: 'not_git_repo', message: 'no commits' } }, instanceId, 422, 5);
        const info: WorktreeInfo = {
          session_id: sid,
          project_id: 'prj_auto_1',
          repo_root: '/Users/alice/projects/demo-git',
          path: `/tmp/eri/worktrees/${sid}/feat-draft`,
          branch: 'feat/draft',
          head_sha: 'abc1234',
          binding: { scope: 'session', scope_id: sid, session_id: sid, root_path: `/tmp/eri/worktrees/${sid}/feat-draft`, created_at: '2026-12-24T10:00:00Z', updated_at: '2026-12-24T10:00:00Z' },
        };
        return jsonRes(info, instanceId, 201, 6);
      }
      if (url.pathname.startsWith('/api/sessions/') && method === 'DELETE') {
        const sid = url.pathname.split('/')[3];
        callLog.push(`DELETE /api/sessions/${sid}`);
        return jsonRes(null, instanceId, 204, 7);
      }
      if (url.pathname.endsWith('/workspace') && method === 'GET') {
        const sid = url.pathname.split('/')[3];
        return jsonRes({ session_id: sid, bound: true, source: 'session', root_path: `/tmp/eri/worktrees/${sid}/feat-draft`, dir_ready: true, dedicated: true, blocking_reason: '', binding: null }, instanceId, 200, 8);
      }
      if (url.pathname.endsWith('/git/status') && method === 'GET') {
        const sid = url.pathname.split('/')[3];
        return jsonRes({ session_id: sid, is_git_repo: true, root_path: `/tmp/eri/worktrees/${sid}/feat-draft`, repo_root: '/Users/alice/projects/demo-git', branch: 'feat/draft', head_sha: 'abc1234', detached: false, is_worktree: true, managed_worktree: true, ahead: 0, behind: 0, clean: true, entries: [] }, instanceId, 200, 9);
      }
      if (url.pathname.endsWith('/messages') && method === 'POST') {
        const sid = url.pathname.split('/')[3];
        callLog.push(`POST /api/sessions/${sid}/messages`);
        return jsonRes({ event_id: 'evt_1', idempotency_key: 'k1', session_id: sid, run_id: 'run_1', status: 'pending', deduplicated: false }, instanceId, 202, 10);
      }
      return undefined;
    });

    const ctxRef: { current: WorkbenchStateContextValue | null } = { current: null };
    function Harness() {
      ctxRef.current = useWorkbench();
      return <ComposerBar />;
    }

    await act(async () => {
      root.render(<WorkbenchProvider><Harness /></WorkbenchProvider>);
      await flush(16);
    });

    await act(async () => {
      ctxRef.current?.setDraftWorkspaceTarget?.({
        kind: 'local_dir',
        localDirPath: '/Users/alice/projects/demo-git',
        isGitRepo: true,
        runMode: 'worktree',
        worktreeBranch: 'feat/draft',
      });
      await flush(6);
    });

    const draftBar = container.querySelector('[data-testid="draft-workspace-bar"]') as HTMLElement;
    expect(draftBar.className).not.toContain('px-0.5');
    expect(container.querySelector('[data-testid="draft-run-mode-toggle"]')).toBeTruthy();
    const textarea = container.querySelector('textarea') as HTMLTextAreaElement;
    await act(async () => { setInput(textarea, '在隔离分支上排查问题'); await flush(4); });

    const sendBtn = container.querySelector('button[aria-label="发送消息"]') as HTMLButtonElement;
    await act(async () => { sendBtn.click(); await flush(18); });
    expect(ctxRef.current?.activeSessionId).toBe('');
    expect(textarea.value).toBe('在隔离分支上排查问题');

    failWorktree = false;
    await act(async () => { sendBtn.click(); await flush(20); });
    expect(callLog).toEqual([
      'POST /api/projects',
      'PUT /api/projects/prj_auto_1/workspace',
      'POST /api/sessions:ses_draft_1',
      'POST /api/sessions/ses_draft_1/worktree',
      'DELETE /api/sessions/ses_draft_1',
      'POST /api/sessions:ses_draft_2',
      'POST /api/sessions/ses_draft_2/worktree',
      'POST /api/sessions/ses_draft_2/messages',
    ]);
    expect(ctxRef.current?.activeSessionId).toBe('ses_draft_2');
  });

  it('hides manual single-session bind form on standalone scratch sessions in TopBar popover (Q4)', async () => {
    const instanceId = `eb_ux_q4_${++uxInstanceCounter}`;
    installBaseFetch(instanceId, (url) => {
      if (url.pathname === '/api/projects') return jsonRes(pageBody([]), instanceId);
      if (url.pathname === '/api/sessions') return jsonRes(pageBody([makeSessionDTO('ses_solo', '', '纯对话会话')]), instanceId);
      if (url.pathname === '/api/sessions/ses_solo/workspace') {
        return jsonRes({ session_id: 'ses_solo', bound: false, source: 'scratch', root_path: '/tmp/eri/scratch/ses_solo', dir_ready: false, dedicated: false, blocking_reason: '', binding: null }, instanceId);
      }
      return undefined;
    });

    await act(async () => {
      root.render(<WorkbenchProvider><WorkspaceHeaderCapsule /></WorkbenchProvider>);
      await flush(16);
    });

    await act(async () => {
      (container.querySelector('[data-testid="workspace-header-capsule"]') as HTMLButtonElement).click();
      await flush(10);
    });

    expect(document.body.querySelector('[data-testid="workspace-standalone-note"]')).toBeTruthy();
    expect(document.body.querySelector('#eri-workspace-root-path')).toBeNull();
    expect(document.body.querySelector('[data-testid="local-dir-browser"]')).toBeNull();
  });

  it('resolves pasted/tilde paths on submit without pressing Enter in NewProjectDialog, LocalDirPickerDialog, and TopBar popover', async () => {
    const instanceId = `eb_ux_tilde_${++uxInstanceCounter}`;
    const boundPaths: string[] = [];
    installBaseFetch(instanceId, (url, method, init) => {
      if (url.pathname === '/api/projects' && method === 'GET') {
        return jsonRes(pageBody([makeProjectDTO('prj_top', 'TopProj')]), instanceId);
      }
      if (url.pathname === '/api/sessions' && method === 'GET') {
        return jsonRes(pageBody([]), instanceId);
      }
      if (url.pathname === '/api/projects' && method === 'POST') {
        const body = JSON.parse(String(init?.body ?? '{}')) as { name: string };
        return jsonRes(makeProjectDTO('prj_pasted', body.name), instanceId, 201);
      }
      if (url.pathname === '/api/projects/prj_top/workspace' && method === 'GET') {
        return jsonRes({ project_id: 'prj_top', bound: false, source: 'none', root_path: '', dir_ready: false, dedicated: false, blocking_reason: '', binding: null }, instanceId);
      }
      if ((url.pathname === '/api/projects/prj_pasted/workspace' || url.pathname === '/api/projects/prj_top/workspace') && method === 'PUT') {
        const body = JSON.parse(String(init?.body ?? '{}')) as { root_path: string };
        boundPaths.push(`${url.pathname}:${body.root_path}`);
        return jsonRes({
          project_id: url.pathname.includes('prj_pasted') ? 'prj_pasted' : 'prj_top',
          bound: true,
          source: 'project',
          root_path: body.root_path,
          dir_ready: true,
          dedicated: false,
          blocking_reason: '',
          binding: null,
        }, instanceId);
      }
      if (url.pathname === '/api/fs/dirs' && method === 'GET') {
        const p = url.searchParams.get('path') ?? '';
        if (p === '~/projects/eri') {
          return jsonRes({
            path: '/Users/me/projects/eri',
            parent_path: '/Users/me/projects',
            home_path: '/Users/me',
            is_git_repo: true,
            entries: [],
            shortcuts: [],
            truncated: false,
          }, instanceId);
        }
        return jsonRes({
          path: '/Users/me',
          parent_path: '/Users',
          home_path: '/Users/me',
          is_git_repo: false,
          entries: [],
          shortcuts: [{ label: 'me', path: '/Users/me', kind: 'home' }],
          truncated: false,
        }, instanceId);
      }
      return undefined;
    });

    const ctxBox: { current: WorkbenchStateContextValue | null } = { current: null };
    function Capture() {
      ctxBox.current = useWorkbench();
      return null;
    }

    await act(async () => {
      root.render(
        <WorkbenchProvider>
          <Capture />
          <LeftNav />
          <WorkspaceHeaderCapsule />
        </WorkbenchProvider>
      );
      await flush(16);
    });

    await act(async () => {
      (container.querySelector('[data-testid="left-nav-new-project-btn"]') as HTMLButtonElement).click();
      await flush(14);
    });
    const dialogPathInput = document.body.querySelector(
      '[data-testid="new-project-dialog"] [data-testid="local-dir-browser"] input[aria-label="本机目录路径"]'
    ) as HTMLInputElement;
    await act(async () => {
      setInput(dialogPathInput, '~/projects/eri');
      await flush(4);
    });
    await act(async () => {
      (document.body.querySelector('[data-testid="new-project-submit-btn"]') as HTMLButtonElement).click();
      await flush(20);
    });

    expect(boundPaths).toContain('/api/projects/prj_pasted/workspace:/Users/me/projects/eri');
    expect(document.body.querySelector('[data-testid="new-project-dialog"]')).toBeNull();

    let pickedDir: { path: string; isGitRepo: boolean } | null = null;
    const pickerHost = document.createElement('div');
    document.body.appendChild(pickerHost);
    const pickerRoot = createRoot(pickerHost);
    await act(async () => {
      pickerRoot.render(
        <LocalDirPickerDialog
          open
          onOpenChange={() => {}}
          onConfirm={(sel) => {
            pickedDir = sel;
          }}
        />
      );
      await flush(14);
    });
    const pickerInput = document.body.querySelector(
      '[data-testid="draft-dir-picker-dialog"] input[aria-label="本机目录路径"]'
    ) as HTMLInputElement;
    await act(async () => {
      setInput(pickerInput, '~/projects/eri');
      await flush(4);
    });
    await act(async () => {
      (document.body.querySelector('[data-testid="draft-dir-picker-confirm"]') as HTMLButtonElement).click();
      await flush(16);
    });
    expect(pickedDir).toEqual({ path: '/Users/me/projects/eri', isGitRepo: true });
    await act(async () => {
      pickerRoot.unmount();
    });
    pickerHost.remove();

    await act(async () => {
      ctxBox.current?.startDraftSession?.('prj_top');
      await flush(10);
    });
    await act(async () => {
      (container.querySelector('[data-testid="workspace-header-capsule"]') as HTMLButtonElement).click();
      await flush(12);
    });
    const topBarInput = document.body.querySelector('#eri-workspace-root-path') as HTMLInputElement;
    await act(async () => {
      setInput(topBarInput, '~/projects/eri');
      await flush(4);
    });
    const topBarSubmit = topBarInput
      .closest('form')
      ?.querySelector('button[type="submit"]') as HTMLButtonElement | null;
    expect(topBarSubmit).toBeTruthy();
    await act(async () => {
      topBarSubmit?.click();
      await flush(20);
    });
    expect(boundPaths).toContain('/api/projects/prj_top/workspace:/Users/me/projects/eri');
  });

  it('keeps failed draft isolated from other sessions when switching mid-flight and does not lock unrelated sessions', async () => {
    const instanceId = `eb_ux_draft_iso_${++uxInstanceCounter}`;
    let resolveWorktree!: (res: Response) => void;
    let deletedTempId = '';
    installBaseFetch(instanceId, (url, method) => {
      if (url.pathname === '/api/projects' && method === 'GET') return jsonRes(pageBody([makeProjectDTO('prj_wt', 'Repo')]), instanceId);
      if (url.pathname === '/api/projects/prj_wt/workspace' && method === 'GET') {
        return jsonRes({ project_id: 'prj_wt', bound: true, source: 'project', root_path: '/Users/me/repo', dir_ready: true, dedicated: false, blocking_reason: '', binding: null }, instanceId);
      }
      if (url.pathname === '/api/sessions' && method === 'GET') {
        return jsonRes(pageBody([makeSessionDTO('ses_other', 'prj_wt', '已有会话 B')]), instanceId);
      }
      if (url.pathname === '/api/sessions/ses_other/workspace' && method === 'GET') {
        return jsonRes({ session_id: 'ses_other', bound: true, source: 'project', root_path: '/Users/me/repo', dir_ready: true, dedicated: false, blocking_reason: '', binding: null }, instanceId);
      }
      if (url.pathname === '/api/fs/dirs' && method === 'GET') {
        return jsonRes({ path: '/Users/me/repo', parent_path: '/Users/me', home_path: '/Users/me', is_git_repo: true, entries: [], shortcuts: [], truncated: false }, instanceId);
      }
      if (url.pathname === '/api/sessions' && method === 'POST') {
        return jsonRes(makeSessionDTO('ses_tmp_wt', 'prj_wt', '新草稿消息'), instanceId, 201);
      }
      if (url.pathname === '/api/sessions/ses_tmp_wt/worktree' && method === 'POST') {
        return new Promise<Response>((resolve) => {
          resolveWorktree = resolve;
        });
      }
      if (url.pathname === '/api/sessions/ses_tmp_wt' && method === 'DELETE') {
        deletedTempId = 'ses_tmp_wt';
        return jsonRes(null, instanceId, 204);
      }
      return undefined;
    });

    const ctxBox: { current: WorkbenchStateContextValue | null } = { current: null };
    function Capture() {
      ctxBox.current = useWorkbench();
      return null;
    }

    await act(async () => {
      root.render(
        <WorkbenchProvider>
          <Capture />
          <ComposerBar />
        </WorkbenchProvider>
      );
      await flush(16);
    });

    await act(async () => {
      ctxBox.current?.startDraftSession?.('prj_wt');
      await flush(8);
      ctxBox.current?.setDraftWorkspaceTarget?.({ kind: 'project', projectId: 'prj_wt', isGitRepo: true, runMode: 'worktree' });
      await flush(8);
    });

    const textarea = container.querySelector('textarea') as HTMLTextAreaElement;
    await act(async () => {
      setInput(textarea, '留在草稿里的首条消息');
      await flush(4);
    });

    await act(async () => {
      (container.querySelector('button[aria-label="发送消息"]') as HTMLButtonElement).click();
      await flush(8);
    });

    await act(async () => {
      ctxBox.current?.selectSession('ses_other');
      await flush(8);
    });

    const otherTextarea = container.querySelector('textarea') as HTMLTextAreaElement;
    expect(otherTextarea.value).toBe('');
    await act(async () => {
      setInput(otherTextarea, '会话 B 自己的输入');
      await flush(4);
    });
    const otherSendBtn = container.querySelector('button[aria-label="发送消息"]') as HTMLButtonElement;
    expect(otherSendBtn.disabled).toBe(false);

    await act(async () => {
      resolveWorktree(jsonRes({ error: { code: 'worktree_exists', message: '分支冲突' } }, instanceId, 409));
      await flush(20);
    });

    expect(deletedTempId).toBe('ses_tmp_wt');
    expect((container.querySelector('textarea') as HTMLTextAreaElement).value).toBe('会话 B 自己的输入');

    await act(async () => {
      ctxBox.current?.startDraftSession?.('prj_wt');
      await flush(8);
    });
    expect((container.querySelector('textarea') as HTMLTextAreaElement).value).toBe('留在草稿里的首条消息');
  });

  it('auto-downgrades draft worktree mode back to local when project workspace becomes non-git or unbound', async () => {
    const instanceId = `eb_ux_downgrade_${++uxInstanceCounter}`;
    let projectRoot = '/Users/me/git-repo';
    let worktreeCalls = 0;
    let messageSent = 0;
    installBaseFetch(instanceId, (url, method, init) => {
      if (url.pathname === '/api/projects' && method === 'GET') return jsonRes(pageBody([makeProjectDTO('prj_flip', 'Flip')]), instanceId);
      if (url.pathname === '/api/sessions' && method === 'GET') return jsonRes(pageBody([]), instanceId);
      if (url.pathname === '/api/projects/prj_flip/workspace' && method === 'GET') {
        return jsonRes({ project_id: 'prj_flip', bound: true, source: 'project', root_path: projectRoot, dir_ready: true, dedicated: false, blocking_reason: '', binding: null }, instanceId);
      }
      if (url.pathname === '/api/projects/prj_flip/workspace' && method === 'PUT') {
        projectRoot = (JSON.parse(String(init?.body ?? '{}')) as { root_path: string }).root_path;
        return jsonRes({ project_id: 'prj_flip', bound: true, source: 'project', root_path: projectRoot, dir_ready: true, dedicated: false, blocking_reason: '', binding: null }, instanceId);
      }
      if (url.pathname === '/api/fs/dirs' && method === 'GET') {
        const p = url.searchParams.get('path') ?? projectRoot;
        return jsonRes({
          path: p,
          parent_path: '/Users/me',
          home_path: '/Users/me',
          is_git_repo: p === '/Users/me/git-repo',
          entries: [],
          shortcuts: [],
          truncated: false,
        }, instanceId);
      }
      if (url.pathname === '/api/sessions' && method === 'POST') {
        return jsonRes(makeSessionDTO('ses_after_downgrade', 'prj_flip', '测试降级'), instanceId, 201);
      }
      if (url.pathname === '/api/sessions/ses_after_downgrade/worktree' && method === 'POST') {
        worktreeCalls += 1;
        return jsonRes({ error: { code: 'not_git_repo', message: 'not a git repo' } }, instanceId, 422);
      }
      if (url.pathname === '/api/sessions/ses_after_downgrade/messages' && method === 'POST') {
        messageSent += 1;
        return jsonRes({ message_id: 'msg_1', run_id: 'run_1' }, instanceId, 202);
      }
      return undefined;
    });

    const ctxBox: { current: WorkbenchStateContextValue | null } = { current: null };
    function Capture() {
      ctxBox.current = useWorkbench();
      return null;
    }

    await act(async () => {
      root.render(
        <WorkbenchProvider>
          <Capture />
          <ComposerBar />
        </WorkbenchProvider>
      );
      await flush(16);
    });

    await act(async () => {
      ctxBox.current?.startDraftSession?.('prj_flip');
      await flush(14);
    });
    await act(async () => {
      (container.querySelector('[data-testid="draft-mode-worktree"]') as HTMLButtonElement).click();
      await flush(6);
    });
    expect(ctxBox.current?.draftWorkspaceTarget?.runMode).toBe('worktree');

    await act(async () => {
      await ctxBox.current?.bindProjectWorkspace?.('prj_flip', '/Users/me/plain-dir');
      await flush(16);
    });
    expect(ctxBox.current?.draftWorkspaceTarget?.runMode).toBe('local');
    expect(container.querySelector('[data-testid="draft-run-mode-toggle"]')).toBeNull();

    const textarea = container.querySelector('textarea') as HTMLTextAreaElement;
    await act(async () => {
      setInput(textarea, '降级后首条消息');
      await flush(4);
    });
    await act(async () => {
      (container.querySelector('button[aria-label="发送消息"]') as HTMLButtonElement).click();
      await flush(20);
    });
    expect(worktreeCalls).toBe(0);
    expect(messageSent).toBe(1);
  });

  it('reuses already-created project on retry when bind fails and rollback delete also fails', async () => {
    const instanceId = `eb_ux_idem_${++uxInstanceCounter}`;
    let postProjectCalls = 0;
    let bindCalls = 0;
    const projects: DTO.Project[] = [];
    installBaseFetch(instanceId, (url, method, init) => {
      if (url.pathname === '/api/projects' && method === 'GET') {
        return jsonRes(pageBody(projects), instanceId);
      }
      if (url.pathname === '/api/sessions' && method === 'GET') {
        return jsonRes(pageBody([]), instanceId);
      }
      if (url.pathname === '/api/projects' && method === 'POST') {
        postProjectCalls += 1;
        const body = JSON.parse(String(init?.body ?? '{}')) as { name: string };
        const p = makeProjectDTO(`prj_retry_${postProjectCalls}`, body.name);
        projects.push(p);
        return jsonRes(p, instanceId, 201);
      }
      if (url.pathname === '/api/projects/prj_retry_1/workspace' && method === 'PUT') {
        bindCalls += 1;
        const body = JSON.parse(String(init?.body ?? '{}')) as { root_path: string };
        if (bindCalls === 1) {
          return jsonRes({ error: { code: 'workspace_missing', message: '目录不可访问' } }, instanceId, 422);
        }
        return jsonRes({
          project_id: 'prj_retry_1',
          bound: true,
          source: 'project',
          root_path: body.root_path,
          dir_ready: true,
          dedicated: false,
          blocking_reason: '',
          binding: null,
        }, instanceId);
      }
      if (url.pathname === '/api/projects/prj_retry_1' && method === 'DELETE') {
        return jsonRes({ error: { code: 'conflict', message: 'delete failed' } }, instanceId, 409);
      }
      if (url.pathname === '/api/fs/dirs' && method === 'GET') {
        const p = url.searchParams.get('path') ?? '/Users/me';
        if (p === '/Users/me/valid-dir') {
          return jsonRes({ path: '/Users/me/valid-dir', parent_path: '/Users/me', home_path: '/Users/me', is_git_repo: false, entries: [], shortcuts: [], truncated: false }, instanceId);
        }
        return jsonRes({
          path: '/Users/me',
          parent_path: '/Users',
          home_path: '/Users/me',
          is_git_repo: false,
          entries: [{ name: 'valid-dir', path: '/Users/me/valid-dir', is_git_repo: false, is_symlink: false, hidden: false }],
          shortcuts: [],
          truncated: false,
        }, instanceId);
      }
      return undefined;
    });

    await act(async () => {
      root.render(<WorkbenchProvider><LeftNav /></WorkbenchProvider>);
      await flush(16);
    });

    await act(async () => {
      (container.querySelector('[data-testid="left-nav-new-project-btn"]') as HTMLButtonElement).click();
      await flush(14);
    });
    const nameInput = document.body.querySelector('#eri-new-project-name') as HTMLInputElement;
    await act(async () => {
      setInput(nameInput, 'IdemProj');
      await flush(4);
    });
    await act(async () => {
      (document.body.querySelector('[data-testid="new-project-submit-btn"]') as HTMLButtonElement).click();
      await flush(20);
    });

    expect(postProjectCalls).toBe(1);
    expect(document.body.querySelector('[data-testid="new-project-pending-retry-notice"]')).toBeTruthy();
    expect(document.body.querySelector('[data-testid="new-project-submit-btn"]')?.textContent).toContain('重试绑定目录');

    const rowBtn = document.body.querySelector('[data-dir-path="/Users/me/valid-dir"] button') as HTMLButtonElement;
    await act(async () => {
      rowBtn.click();
      await flush(6);
    });
    await act(async () => {
      (document.body.querySelector('[data-testid="new-project-submit-btn"]') as HTMLButtonElement).click();
      await flush(20);
    });

    expect(postProjectCalls).toBe(1);
    expect(bindCalls).toBe(2);
    expect(document.body.querySelector('[data-testid="new-project-dialog"]')).toBeNull();
  });

  it('clears stale missing path on 404 fallback and lets users select an empty current directory', async () => {
    const instanceId = `eb_ux_miss_clear_${++uxInstanceCounter}`;
    installBaseFetch(instanceId, (url, method) => {
      if (url.pathname === '/api/projects' && method === 'GET') return jsonRes(pageBody([makeProjectDTO('prj_miss', 'MissingProj')]), instanceId);
      if (url.pathname === '/api/projects/prj_miss/workspace' && method === 'GET') {
        return jsonRes({
          project_id: 'prj_miss',
          bound: true,
          source: 'project',
          root_path: '/Users/me/empty-parent/gone',
          dir_ready: false,
          dedicated: false,
          blocking_reason: 'workspace_missing',
          binding: null,
        }, instanceId);
      }
      if (url.pathname === '/api/sessions' && method === 'GET') return jsonRes(pageBody([makeSessionDTO('ses_miss', 'prj_miss', '缺失测试')]), instanceId);
      if (url.pathname === '/api/sessions/ses_miss/workspace' && method === 'GET') {
        return jsonRes({
          session_id: 'ses_miss',
          bound: true,
          source: 'project',
          root_path: '/Users/me/empty-parent/gone',
          dir_ready: false,
          dedicated: false,
          blocking_reason: 'workspace_missing',
          binding: null,
        }, instanceId);
      }
      if (url.pathname === '/api/fs/dirs' && method === 'GET') {
        const p = url.searchParams.get('path') ?? '';
        if (p === '/Users/me/empty-parent/gone') {
          return jsonRes({ error: { code: 'not_found', message: 'directory not found' } }, instanceId, 404);
        }
        return jsonRes({
          path: '/Users/me/empty-parent',
          parent_path: '/Users/me',
          home_path: '/Users/me',
          is_git_repo: false,
          entries: [],
          shortcuts: [],
          truncated: false,
        }, instanceId);
      }
      return undefined;
    });

    await act(async () => {
      root.render(<WorkbenchProvider><WorkspaceHeaderCapsule /></WorkbenchProvider>);
      await flush(16);
    });

    await act(async () => {
      (container.querySelector('[data-testid="workspace-header-capsule"]') as HTMLButtonElement).click();
      await flush(16);
    });

    const pathInput = document.body.querySelector('#eri-workspace-root-path') as HTMLInputElement;
    const submitBtn = pathInput.closest('form')?.querySelector('button[type="submit"]') as HTMLButtonElement;
    expect(pathInput.value).toBe('');
    expect(submitBtn.disabled).toBe(true);

    const selectCurrentBtn = document.body.querySelector('[data-testid="dir-browser-select-current-btn"]') as HTMLButtonElement;
    expect(selectCurrentBtn).toBeTruthy();
    await act(async () => {
      selectCurrentBtn.click();
      await flush(6);
    });
    expect(pathInput.value).toBe('/Users/me/empty-parent');
    expect(submitBtn.disabled).toBe(false);
  });
});
