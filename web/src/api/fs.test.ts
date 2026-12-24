import { afterEach, describe, expect, it, vi } from 'vitest';
import { createHostDir, formatHostDirError, listHostDirs } from './fs';
import { ApiError } from './transport';

function jsonRes(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: {
      'Content-Type': 'application/json',
      'X-Eri-Event-Instance': 'eb_fs_test',
      'X-Eri-Snapshot-Seq': '1',
    },
  });
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe('fsApi (/api/fs/dirs)', () => {
  it('encodes GET /api/fs/dirs query parameters and omits empty fields', async () => {
    const fetchMock = vi.fn(async (_input: RequestInfo | URL, _init?: RequestInit) =>
      jsonRes({
        path: '/Users/alice/projects',
        parent_path: '/Users/alice',
        home_path: '/Users/alice',
        is_git_repo: false,
        shortcuts: [{ label: 'Home', path: '/Users/alice', kind: 'home' }],
        entries: [
          {
            name: 'eri',
            path: '/Users/alice/projects/eri',
            is_git_repo: true,
            is_symlink: false,
            hidden: false,
          },
        ],
        truncated: false,
      })
    );
    vi.stubGlobal('fetch', fetchMock);

    const res = await listHostDirs({
      path: '~/projects',
      show_hidden: true,
      prefix: 'er',
      limit: 50,
    });
    expect(res.path).toBe('/Users/alice/projects');
    expect(res.entries[0]?.is_git_repo).toBe(true);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(init.method).toBe('GET');
    expect(url).toBe('/api/fs/dirs?path=%7E%2Fprojects&show_hidden=true&prefix=er&limit=50');

    await listHostDirs({ path: '', prefix: '' });
    const [secondUrl] = fetchMock.mock.calls[1] as [string, RequestInit];
    expect(secondUrl).toBe('/api/fs/dirs');
  });

  it('sends POST /api/fs/dirs with strict JSON body and maps error codes cleanly', async () => {
    const fetchMock = vi.fn(async (_input: RequestInfo | URL, _init?: RequestInit) =>
      jsonRes(
        {
          name: 'new-repo',
          path: '/Users/alice/projects/new-repo',
          parent_path: '/Users/alice/projects',
          is_git_repo: false,
        },
        201
      )
    );
    vi.stubGlobal('fetch', fetchMock);

    const created = await createHostDir({
      parent_path: '/Users/alice/projects',
      name: 'new-repo',
    });
    expect(created.path).toBe('/Users/alice/projects/new-repo');
    expect(created.is_git_repo).toBe(false);

    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe('/api/fs/dirs');
    expect(init.method).toBe('POST');
    expect(JSON.parse(String(init.body))).toEqual({
      parent_path: '/Users/alice/projects',
      name: 'new-repo',
    });

    expect(formatHostDirError(new ApiError(409, 'conflict', 'exists'), '失败')).toContain('已存在');
    expect(formatHostDirError(new ApiError(403, 'forbidden', 'denied'), '失败')).toContain('无权');
    expect(formatHostDirError(new ApiError(400, 'invalid_input', 'bad'), '失败')).toContain('无效');
    expect(formatHostDirError(new ApiError(404, 'not_found', 'missing'), '失败')).toContain('不存在');
  });
});
