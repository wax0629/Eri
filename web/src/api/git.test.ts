import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  getGitApiErrorCode,
  getProjectGitDiff,
  getProjectGitStatus,
  getSessionGitDiff,
  getSessionGitStatus,
  isGitApiErrorCode,
} from './git';
import { ApiError } from './transport';

function jsonResponse(body: unknown, status = 200, seq = 1) {
  return Response.json(body, {
    status,
    headers: {
      'X-Eri-Event-Instance': 'git_test_inst',
      'X-Eri-Snapshot-Seq': String(seq),
    },
  });
}

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('api/git', () => {
  it('calls project and session git status/diff endpoints with encoded paths and query params', async () => {
    const calls: Array<{ url: string; method: string | undefined; signal: AbortSignal | null | undefined }> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        calls.push({ url, method: init?.method, signal: init?.signal });
        if (url.includes('/git/status')) {
          return jsonResponse({
            is_git_repo: true,
            root_path: '/tmp/repo',
            branch: 'main',
            head_sha: 'abcdef1234567890',
            detached: false,
            is_worktree: false,
            managed_worktree: false,
            ahead: 1,
            behind: 0,
            clean: false,
            entries: [],
          });
        }
        return jsonResponse({
          path: 'src/a b.ts',
          staged: url.includes('staged=true'),
          patch: '@@ -1 +1 @@\n-old\n+new\n',
          old_content: 'old\n',
          new_content: 'new\n',
          is_binary: false,
          is_new_file: false,
          is_deleted: false,
          added_lines: 1,
          removed_lines: 1,
          truncated: false,
        });
      }),
    );

    const controller = new AbortController();
    const projStatus = await getProjectGitStatus('prj/1', { session_id: 'ses_1' }, controller.signal);
    expect(projStatus.branch).toBe('main');

    await getProjectGitStatus('prj_2');
    await getSessionGitStatus('ses/2', controller.signal);

    const stagedDiff = await getProjectGitDiff(
      'prj_1',
      { path: 'src/a b.ts', staged: true, session_id: 'ses_1' },
      controller.signal,
    );
    expect(stagedDiff.staged).toBe(true);

    const unstagedDiff = await getSessionGitDiff(
      'ses_2',
      { path: 'src/a b.ts', staged: false },
      controller.signal,
    );
    expect(unstagedDiff.staged).toBe(false);

    expect(calls).toEqual([
      {
        url: '/api/projects/prj%2F1/git/status?session_id=ses_1',
        method: 'GET',
        signal: controller.signal,
      },
      {
        url: '/api/projects/prj_2/git/status',
        method: 'GET',
        signal: undefined,
      },
      {
        url: '/api/sessions/ses%2F2/git/status',
        method: 'GET',
        signal: controller.signal,
      },
      {
        url: '/api/projects/prj_1/git/diff?path=src%2Fa+b.ts&staged=true&session_id=ses_1',
        method: 'GET',
        signal: controller.signal,
      },
      {
        url: '/api/sessions/ses_2/git/diff?path=src%2Fa+b.ts&staged=false',
        method: 'GET',
        signal: controller.signal,
      },
    ]);
  });

  it('rejects invalid path segments before calling fetch', () => {
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);

    expect(() => getProjectGitStatus('')).toThrow(TypeError);
    expect(() => getSessionGitStatus('.')).toThrow(TypeError);
    expect(() => getSessionGitDiff('..', { path: 'a.ts' })).toThrow(TypeError);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('recognizes 2B git error codes via local string guards without mutating transport types', async () => {
    vi.stubGlobal(
      'fetch',
      vi
        .fn()
        .mockResolvedValueOnce(
          jsonResponse({ error: { code: 'not_git_repo', message: 'not a git repository' } }, 422, 2),
        )
        .mockResolvedValueOnce(
          jsonResponse({ error: { code: 'git_unavailable', message: 'git binary missing' } }, 503, 3),
        )
        .mockResolvedValueOnce(
          jsonResponse(
            { error: { code: 'dedicated_workspace_missing', message: 'worktree missing' } },
            422,
            4,
          ),
        ),
    );

    const notRepoErr = await getSessionGitDiff('ses_1', { path: 'a.ts' }).catch((e) => e);
    expect(notRepoErr).toBeInstanceOf(ApiError);
    expect(getGitApiErrorCode(notRepoErr)).toBe('not_git_repo');
    expect(isGitApiErrorCode(notRepoErr, 'not_git_repo')).toBe(true);
    expect(isGitApiErrorCode(notRepoErr, 'git_unavailable')).toBe(false);

    const unavailErr = await getSessionGitStatus('ses_1').catch((e) => e);
    expect(unavailErr).toBeInstanceOf(ApiError);
    expect(isGitApiErrorCode(unavailErr, 'git_unavailable')).toBe(true);

    const missingErr = await getSessionGitStatus('ses_1').catch((e) => e);
    expect(isGitApiErrorCode(missingErr, 'dedicated_workspace_missing')).toBe(true);

    expect(getGitApiErrorCode(new Error('plain'))).toBeNull();
    expect(isGitApiErrorCode(null, 'not_git_repo')).toBe(false);
  });
});
