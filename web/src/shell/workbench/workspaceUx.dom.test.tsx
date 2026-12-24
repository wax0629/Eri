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
import { LocalDirBrowser, splitPathForCompletion } from '../LocalDirBrowser';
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
  handler: (url: URL, method: string, init?: RequestInit) => Response | undefined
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
    const folderBtn = Array.from(dialog.querySelectorAll('button')).find((b) => b.textContent?.includes('alpha-repo'))!;
    await act(async () => { folderBtn.click(); await flush(6); });
    expect((document.body.querySelector('#eri-new-project-name') as HTMLInputElement).value).toBe('alpha-repo');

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
});
