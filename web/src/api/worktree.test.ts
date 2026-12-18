import { afterEach, describe, expect, it, vi } from 'vitest';
import { ApiError } from './transport';
import {
  createSessionWorktree,
  formatWorktreeError,
  getSessionGitStatus,
  getWorktreeErrorCode,
  isLikelyManagedWorktreePath,
  isWorktreeErrorCode,
  removeSessionWorktree,
  type GitStatus,
  type WorktreeInfo,
} from './worktree';

function jsonResponse(body: unknown, status = 200, seq = 1): Response {
  const headers = {
    'X-Eri-Event-Instance': 'eb_wt_api',
    'X-Eri-Snapshot-Seq': String(seq),
  };
  return status === 204
    ? new Response(null, { status, headers })
    : Response.json(body, { status, headers });
}

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('worktree API client', () => {
  it('creates managed worktrees with optional branch/base_ref and omits empty fields', async () => {
    const calls: Array<{ method: string; url: string; body: unknown }> = [];
    const info: WorktreeInfo = {
      session_id: 'ses/1',
      project_id: 'prj_1',
      repo_root: '/tmp/repo',
      path: '/tmp/eri/worktrees/ses_1/feat-calc',
      branch: 'feat/calc',
      base_ref: 'main',
      head_sha: 'abc1234567890',
      binding: {
        scope: 'session',
        scope_id: 'ses/1',
        session_id: 'ses/1',
        root_path: '/tmp/eri/worktrees/ses_1/feat-calc',
        created_at: '2026-12-17T10:00:00Z',
        updated_at: '2026-12-17T10:00:00Z',
      },
    };

    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      calls.push({
        method: init?.method ?? 'GET',
        url: String(input),
        body: init?.body ? JSON.parse(String(init.body)) : undefined,
      });
      return jsonResponse(info, 201, calls.length);
    });

    const autoRes = await createSessionWorktree('ses/1', { branch: '   ', base_ref: '' });
    expect(autoRes.branch).toBe('feat/calc');

    const namedRes = await createSessionWorktree('ses/1', {
      branch: ' feat/calc ',
      base_ref: ' main ',
    });
    expect(namedRes.path).toBe('/tmp/eri/worktrees/ses_1/feat-calc');

    expect(calls).toEqual([
      { method: 'POST', url: '/api/sessions/ses%2F1/worktree', body: {} },
      {
        method: 'POST',
        url: '/api/sessions/ses%2F1/worktree',
        body: { branch: 'feat/calc', base_ref: 'main' },
      },
    ]);
  });

  it('removes managed worktree with default safe mode and explicit force=true', async () => {
    const calls: Array<{ method: string; url: string }> = [];
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      calls.push({ method: init?.method ?? 'GET', url: String(input) });
      return jsonResponse(null, 204, calls.length);
    });

    await expect(removeSessionWorktree('ses_1')).resolves.toBeUndefined();
    await expect(removeSessionWorktree('ses_1', { force: false })).resolves.toBeUndefined();
    await expect(removeSessionWorktree('ses_1', { force: true })).resolves.toBeUndefined();

    expect(calls).toEqual([
      { method: 'DELETE', url: '/api/sessions/ses_1/worktree' },
      { method: 'DELETE', url: '/api/sessions/ses_1/worktree' },
      { method: 'DELETE', url: '/api/sessions/ses_1/worktree?force=true' },
    ]);
  });

  it('reads session git status and passes abort signals cleanly', async () => {
    const status: GitStatus = {
      session_id: 'ses_1',
      is_git_repo: true,
      root_path: '/tmp/eri/worktrees/ses_1/feat-calc',
      repo_root: '/tmp/eri/worktrees/ses_1/feat-calc',
      branch: 'feat/calc',
      head_sha: 'a1b2c3d4',
      detached: false,
      is_worktree: true,
      managed_worktree: true,
      ahead: 0,
      behind: 0,
      clean: false,
      entries: [
        { path: 'calc.go', code: ' M', staged: false, unstaged: true, untracked: false },
      ],
    };
    const ac = new AbortController();
    const fetchSpy = vi.fn().mockResolvedValueOnce(jsonResponse(status, 200, 1));
    vi.stubGlobal('fetch', fetchSpy);

    const res = await getSessionGitStatus('ses_1', ac.signal);
    expect(res).toEqual(status);
    expect(fetchSpy).toHaveBeenCalledWith(
      '/api/sessions/ses_1/git/status',
      expect.objectContaining({ method: 'GET', signal: ac.signal }),
    );
  });

  it('matches worktree error codes via local string guards without modifying transport.ts', async () => {
    const fetchSpy = vi
      .fn()
      .mockResolvedValueOnce(
        jsonResponse(
          { error: { code: 'worktree_dirty', message: 'worktree has uncommitted changes' } },
          409,
          1,
        ),
      )
      .mockResolvedValueOnce(
        jsonResponse(
          { error: { code: 'worktree_exists', message: 'branch already exists' } },
          409,
          2,
        ),
      )
      .mockResolvedValueOnce(
        jsonResponse(
          { error: { code: 'not_git_repo', message: 'not a git repository' } },
          422,
          3,
        ),
      )
      .mockResolvedValueOnce(
        jsonResponse(
          { error: { code: 'git_unavailable', message: 'git binary not found' } },
          503,
          4,
        ),
      );
    vi.stubGlobal('fetch', fetchSpy);

    const dirtyErr = await removeSessionWorktree('ses_1').catch((e) => e);
    expect(dirtyErr).toBeInstanceOf(ApiError);
    expect(getWorktreeErrorCode(dirtyErr)).toBe('worktree_dirty');
    expect(isWorktreeErrorCode(dirtyErr, 'worktree_dirty')).toBe(true);
    expect(formatWorktreeError(dirtyErr, '清理失败')).toContain('未提交或未跟踪改动');

    const existsErr = await createSessionWorktree('ses_1', { branch: 'main' }).catch((e) => e);
    expect(isWorktreeErrorCode(existsErr, 'worktree_exists')).toBe(true);
    expect(formatWorktreeError(existsErr, '创建失败')).toContain('已存在');

    const nonGitErr = await createSessionWorktree('ses_1').catch((e) => e);
    expect(isWorktreeErrorCode(nonGitErr, 'not_git_repo')).toBe(true);
    expect(formatWorktreeError(nonGitErr, '创建失败')).toContain('Git 仓库');

    const noGitErr = await createSessionWorktree('ses_1').catch((e) => e);
    expect(isWorktreeErrorCode(noGitErr, 'git_unavailable')).toBe(true);
    expect(formatWorktreeError(noGitErr, '创建失败')).toContain('Git 环境');

    expect(getWorktreeErrorCode(new Error('plain'))).toBeNull();
    expect(isWorktreeErrorCode(null, 'worktree_dirty')).toBe(false);
  });

  it('identifies managed worktree paths scoped to session id', () => {
    expect(
      isLikelyManagedWorktreePath('/tmp/eri-home/worktrees/ses_123/feat-fix-calc', 'ses_123'),
    ).toBe(true);
    expect(
      isLikelyManagedWorktreePath('C:\\eri\\worktrees\\ses_123\\feat-win', 'ses_123'),
    ).toBe(true);
    expect(
      isLikelyManagedWorktreePath('/tmp/eri-home/worktrees/ses_999/feat-other', 'ses_123'),
    ).toBe(false);
    expect(isLikelyManagedWorktreePath('/tmp/deleted-worktree', 'ses_123')).toBe(false);
    expect(isLikelyManagedWorktreePath('/tmp/eri-home/worktrees/ses_123/', 'ses_123')).toBe(false);
    expect(isLikelyManagedWorktreePath('/tmp/eri-home/worktrees/ses_123/.', 'ses_123')).toBe(false);
    expect(isLikelyManagedWorktreePath('/tmp/eri-home/worktrees/ses_123/..', 'ses_123')).toBe(false);
  });
});
