import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  deleteMemoryFile,
  formatKnowledgeError,
  getMemoryConflictDetails,
  getMemoryFile,
  getSecretDetectedDetails,
  listMemory,
  listSkills,
  putMemoryFile,
} from './knowledge';
import { ApiError } from './transport';

const HEADERS = {
  'Content-Type': 'application/json',
  'X-Eri-Event-Instance': 'eb_knowledge_test',
  'X-Eri-Snapshot-Seq': '1',
};
const jsonRes = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: HEADERS });

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe('knowledgeApi', () => {
  it('encodes GET /api/memory and omits project_id on global scope', async () => {
    const fetchMock = vi.fn(async (_input: RequestInfo | URL, _init?: RequestInit) =>
      jsonRes({
        scope: 'global',
        items: [{ path: 'MEMORY.md', version: 'sha256:abc', size_bytes: 24, lines: 2, updated_at: '2026-12-24T00:00:00Z', is_index: true }],
      }),
    );
    vi.stubGlobal('fetch', fetchMock);

    const res = await listMemory({ scope: 'global', project_id: 'prj_ignored' });
    expect(res.items[0]?.is_index).toBe(true);
    expect(fetchMock.mock.calls[0]?.[0]).toBe('/api/memory?scope=global');

    await listMemory({ scope: 'project', project_id: 'prj_1' });
    expect(fetchMock.mock.calls[1]?.[0]).toBe('/api/memory?scope=project&project_id=prj_1');
  });

  it('fetches GET /api/memory/file and sends strict JSON on PUT /api/memory/file', async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        jsonRes({ scope: 'project', project_id: 'prj_1', path: 'topics/style.md', content: '# Style\n', version: 'sha256:v1', size_bytes: 8, lines: 1, updated_at: '2026-12-24T00:00:00Z' }),
      )
      .mockResolvedValueOnce(jsonRes({ scope: 'project', project_id: 'prj_1', path: 'topics/style.md', created: true, version: 'sha256:v1', bytes_written: 8 }))
      .mockResolvedValueOnce(jsonRes({ scope: 'global', path: 'MEMORY.md', created: false, version: 'sha256:v2', bytes_written: 10 }));
    vi.stubGlobal('fetch', fetchMock);

    const file = await getMemoryFile({ scope: 'project', project_id: 'prj_1', path: 'topics/style.md' });
    expect(file.version).toBe('sha256:v1');
    expect(fetchMock.mock.calls[0]?.[0]).toBe('/api/memory/file?scope=project&project_id=prj_1&path=topics%2Fstyle.md');

    await putMemoryFile({ scope: 'project', project_id: 'prj_1', path: 'topics/style.md', content: '# Style\n', create_only: true });
    const createInit = fetchMock.mock.calls[1]?.[1] as RequestInit | undefined;
    expect(JSON.parse(String(createInit?.body))).toEqual({
      scope: 'project',
      project_id: 'prj_1',
      path: 'topics/style.md',
      content: '# Style\n',
      create_only: true,
    });

    await putMemoryFile({ scope: 'global', project_id: 'prj_ignored', path: 'MEMORY.md', content: 'updated\n', expected_version: 'sha256:v1', save_conflict_draft: true });
    const updateInit = fetchMock.mock.calls[2]?.[1] as RequestInit | undefined;
    expect(JSON.parse(String(updateInit?.body))).toEqual({
      scope: 'global',
      path: 'MEMORY.md',
      content: 'updated\n',
      expected_version: 'sha256:v1',
      save_conflict_draft: true,
    });

    expect(() => putMemoryFile({ scope: 'global', path: 'MEMORY.md', content: 'bad', create_only: true, expected_version: 'sha256:v1' })).toThrow(TypeError);
  });

  it('sends DELETE /api/memory/file with required expected_version and handles 204', async () => {
    const fetchMock = vi.fn(async (_input: RequestInfo | URL, _init?: RequestInit) => new Response(null, { status: 204, headers: HEADERS }));
    vi.stubGlobal('fetch', fetchMock);

    await expect(deleteMemoryFile({ scope: 'global', path: 'topics/old.md', expected_version: 'sha256:deadbeef' })).resolves.toBeUndefined();
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(init.method).toBe('DELETE');
    expect(url).toBe('/api/memory/file?scope=global&path=topics%2Fold.md&expected_version=sha256%3Adeadbeef');
    expect(() => deleteMemoryFile({ scope: 'global', path: 'topics/old.md', expected_version: '   ' })).toThrow(TypeError);
  });

  it('enforces session_id/project_id mutual exclusion on GET /api/skills', async () => {
    const fetchMock = vi.fn(async (_input: RequestInfo | URL, _init?: RequestInit) =>
      jsonRes({
        items: [{ name: 'go-testing', description: 'Go tests', source: 'workspace', path: '/repo/.agents/skills/go-testing/SKILL.md', archived: false }],
        agents_md: { path: '/repo/AGENTS.md', loaded: true, truncated: false, lines: 42, total_lines: 42 },
      }),
    );
    vi.stubGlobal('fetch', fetchMock);

    await listSkills();
    expect(fetchMock.mock.calls[0]?.[0]).toBe('/api/skills');
    await listSkills({ session_id: 'ses_1' });
    expect(fetchMock.mock.calls[1]?.[0]).toBe('/api/skills?session_id=ses_1');
    await listSkills({ project_id: 'prj_1' });
    expect(fetchMock.mock.calls[2]?.[0]).toBe('/api/skills?project_id=prj_1');
    expect(() => listSkills({ session_id: 'ses_1', project_id: 'prj_1' })).toThrow(TypeError);
  });

  it('extracts 409 conflict details, 422 secret_detected rules, and formats errors', () => {
    const conflictErr = new ApiError(409, 'conflict', 'memory file version conflict', {
      current_version: 'sha256:remote',
      current_content: 'remote line',
      conflict_draft_path: 'MEMORY.conflict-abcd1234.md',
    });
    expect(getMemoryConflictDetails(conflictErr)).toEqual({
      current_version: 'sha256:remote',
      current_content: 'remote line',
      conflict_draft_path: 'MEMORY.conflict-abcd1234.md',
    });
    expect(getMemoryConflictDetails(new ApiError(409, 'conflict', 'exists'))).toBeNull();

    const secretErr = new ApiError(422, 'secret_detected', 'plaintext secret detected', { rule: 'openai_api_key' });
    expect(getSecretDetectedDetails(secretErr)).toEqual({ rule: 'openai_api_key' });
    expect(formatKnowledgeError(secretErr, '保存失败')).toContain('明文密钥');
    expect(formatKnowledgeError(new ApiError(400, 'invalid_input', 'bad'), '失败')).toContain('相对 .md');
  });
});
