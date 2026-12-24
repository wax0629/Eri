import { afterEach, expect, it, vi } from 'vitest';
import {
  api, ApiError, captureSnapshot, fetchCapabilities, fetchHealthz, latestSnapshot,
  pageWithFallback, StaleSnapshotError,
} from './client';

function response(instance: string, seq: number, body: unknown = {}, status = 200) {
  const headers = { 'X-Eri-Event-Instance': instance, 'X-Eri-Snapshot-Seq': String(seq) };
  return status === 204 ? new Response(null, { status, headers }) : Response.json(body, { status, headers });
}

afterEach(() => vi.unstubAllGlobals());

it('samples errors, preserves error details and never includes the submitted credential', async () => {
  const error = { code: 'auth_not_configured', message: 'Not configured', details: { field: 'key' } };
  const fetch = vi.fn().mockResolvedValueOnce(response('errors', 12, { error }, 422))
    .mockResolvedValueOnce(new Response('private proxy details', { status: 502 }));
  vi.stubGlobal('fetch', fetch);
  const failure = await api.putAuth('a', { type: 'api_key', key: 'fake-secret' }).catch(e => e);
  expect(failure).toBeInstanceOf(ApiError);
  expect(failure).toMatchObject({ ...error, status: 422 });
  expect(JSON.stringify(failure)).not.toContain('fake-secret');
  expect(latestSnapshot()).toEqual({ instance_id: 'errors', seq: 12 });
  await expect(api.listAuth()).rejects.toMatchObject({ code: 'http_error', message: 'HTTP 502' });
});

it('keeps probe signatures, honors abort signals and excludes healthz from the watermark', async () => {
  const controller = new AbortController();
  const fetch = vi.fn().mockResolvedValueOnce(response('probe', 0, { modules: ['core'] }))
    .mockResolvedValueOnce(response('other', 200, { status: 'ok' }));
  vi.stubGlobal('fetch', fetch);
  expect(await fetchCapabilities(controller.signal)).toEqual({ modules: ['core'] });
  expect(await fetchHealthz(controller.signal)).toEqual({ status: 'ok' });
  expect(fetch.mock.calls.map(([path, init]) => [path, init.method, init.signal])).toEqual([
    ['/api/capabilities', 'GET', controller.signal], ['/healthz', 'GET', controller.signal],
  ]);
  expect(latestSnapshot()).toEqual({ instance_id: 'probe', seq: 0 });
});

it('encodes model IDs, uses provider collection lookup and sends snake_case JSON controls', async () => {
  const calls: unknown[] = [];
  vi.stubGlobal('fetch', async (path: string, init: RequestInit) => {
    const headers = new Headers(init.headers);
    expect(headers.get('Accept')).toBe('application/json');
    if (init.method !== 'GET') expect(headers.get('Content-Type')).toBe('application/json');
    calls.push([init.method, path, init.body && JSON.parse(String(init.body))]);
    if (path === '/api/providers') return response('routes', 1, { providers: [{ provider_id: 'a' }] });
    return response('routes', 2, {}, init.method === 'DELETE' ? 204 : 200);
  });
  expect(await api.getProvider('a')).toEqual({ provider_id: 'a' });
  await api.putModel('a', 'b/c', { display_name: 'demo' });
  await api.setThinkingMap('a', 'b/c', { xhigh: null });
  await api.discoverModels('a', true);
  await api.patchSession('s', { version: 3, project_id: null });
  await api.forkSession('s', { up_to_seq: 0 });
  await api.sendMessage('s', { text: 'hi', idempotency_key: 'key' });
  await api.steer('s', { blocks: [{ type: 'text', text: 'more' }] });
  await api.pauseSession('s');
  await api.resumeSession('s');
  await api.abortSession('s');
  await api.abortRun('r');
  await expect(api.deleteProject('p')).resolves.toBeUndefined();
  expect(calls).toEqual([
    ['GET', '/api/providers', undefined],
    ['PUT', '/api/providers/a/models/b%2Fc', { display_name: 'demo' }],
    ['PUT', '/api/providers/a/models/b%2Fc/thinking-map', { thinking_level_map: { xhigh: null } }],
    ['POST', '/api/providers/a/discover', { merge: true }],
    ['PATCH', '/api/sessions/s', { version: 3, project_id: null }],
    ['POST', '/api/sessions/s/fork', { up_to_seq: 0 }],
    ['POST', '/api/sessions/s/messages', { text: 'hi', idempotency_key: 'key' }],
    ['POST', '/api/sessions/s/steer', { blocks: [{ type: 'text', text: 'more' }] }],
    ['POST', '/api/sessions/s/pause', {}],
    ['POST', '/api/sessions/s/resume', {}],
    ['POST', '/api/sessions/s/abort', {}],
    ['POST', '/api/runs/r/abort', {}],
    ['DELETE', '/api/projects/p', undefined],
  ]);
});

it('preserves #113 cancel retries, expedite dispositions and transition conflicts', async () => {
  const event = { event_id: 'e', status: 'discarded' };
  const fetch = vi.fn()
    .mockResolvedValueOnce(response('inbox', 1, { canceled: false, event }))
    .mockResolvedValueOnce(response('inbox', 2, {
      disposition: 'already_claimed', event: { status: 'claimed' }, aborted_run_id: '',
    }))
    .mockResolvedValueOnce(response('inbox', 3, { error: { code: 'invalid_transition' } }, 409));
  vi.stubGlobal('fetch', fetch);
  expect(await api.cancelInboxEvent('e')).toEqual({ canceled: false, event });
  expect(await api.expediteInboxEvent('f')).toMatchObject({ disposition: 'already_claimed', aborted_run_id: '' });
  await expect(api.cancelInboxEvent('f')).rejects.toMatchObject({ status: 409, code: 'invalid_transition' });
  expect(fetch.mock.calls.map(([p, init]) => [p, init.method, init.body])).toEqual([
    ['/api/inbox/e/cancel', 'POST', '{}'], ['/api/inbox/f/expedite', 'POST', '{}'],
    ['/api/inbox/f/cancel', 'POST', '{}'],
  ]);
});

it('restarts only expired marker pages once, retaining filters and reporting replacement', async () => {
  const bad = (field: string) => response('pages', 1, {
    error: { code: 'invalid_input', details: { field } },
  }, 400);
  const fetch = vi.fn().mockResolvedValueOnce(bad('marker'))
    .mockResolvedValueOnce(response('pages', 2, { items: [], next_marker: '', has_more: false }))
    .mockResolvedValueOnce(bad('limit')).mockResolvedValueOnce(bad('marker')).mockResolvedValueOnce(bad('marker'));
  vi.stubGlobal('fetch', fetch);
  const query = { marker: 'a+b', limit: 5, include_archived: false, project_id: 'x' };
  expect(await pageWithFallback(api.listSessions, query)).toMatchObject({ restarted: true, items: [] });
  expect(fetch.mock.calls.map(([url]) => url)).toEqual([
    '/api/sessions?marker=a%2Bb&limit=5&include_archived=false&project_id=x',
    '/api/sessions?limit=5&include_archived=false&project_id=x',
  ]);
  await expect(pageWithFallback(api.listSessions, query)).rejects.toMatchObject({ details: { field: 'limit' } });
  await expect(pageWithFallback(api.listSessions, query)).rejects.toBeInstanceOf(ApiError);
  expect(fetch).toHaveBeenCalledTimes(5);
});

it('isolates overlapping loads and keeps the highest HTTP sample distinct from both resume cursors', async () => {
  let release!: (res: Response) => void;
  const fetch = vi.fn().mockReturnValueOnce(new Promise<Response>(r => { release = r; }))
    .mockResolvedValueOnce(response('batch', 21))
    .mockResolvedValueOnce(response('batch', 39))
    .mockResolvedValueOnce(response('batch', 44));
  vi.stubGlobal('fetch', fetch);
  const first = captureSnapshot(c => Promise.all([c.listSessions(), c.listMessages('s')]));
  const second = await captureSnapshot(c => c.listProjects());
  await api.getModels();
  release(response('batch', 5));
  expect((await first).cursor.seq).toBe(5);
  expect(second.cursor.seq).toBe(39);
  expect(latestSnapshot()?.seq).toBe(44);
});

it('rejects late old-instance responses and mixed snapshots even when the new seq is lower', async () => {
  let release!: (res: Response) => void;
  const fetch = vi.fn().mockResolvedValueOnce(response('old', 99))
    .mockReturnValueOnce(new Promise<Response>(r => { release = r; }))
    .mockResolvedValueOnce(response('new', 1))
    .mockResolvedValueOnce(response('old', 100));
  vi.stubGlobal('fetch', fetch);
  const load = captureSnapshot(async c => {
    await c.listProjects();
    return c.listSessions();
  });
  const late = api.getModels();
  await expect(load).rejects.toBeInstanceOf(StaleSnapshotError);
  release(response('old', 101));
  await expect(late).rejects.toBeInstanceOf(StaleSnapshotError);
  await expect(api.listAuth()).rejects.toBeInstanceOf(StaleSnapshotError);
  expect(latestSnapshot()).toEqual({ instance_id: 'new', seq: 1 });
});

it.each(['headers', 'body'])('preserves a successful write across restart during response %s delivery', async phase => {
  const old = 'posted-' + phase;
  const current = 'restarted-' + phase;
  const receipt = { event_id: 'e', idempotency_key: 'server-generated', status: 'pending' };
  let release!: () => void;
  const delayed = new Promise<void>(resolve => { release = resolve; });
  const accepted = response(old, 39, receipt, 202);
  if (phase === 'body') vi.spyOn(accepted, 'json').mockImplementation(() => delayed.then(() => receipt));
  const fetch = vi.fn().mockResolvedValueOnce(response(old, 38))
    .mockReturnValueOnce(phase === 'headers' ? delayed.then(() => accepted) : Promise.resolve(accepted))
    .mockResolvedValueOnce(response(current, 1));
  vi.stubGlobal('fetch', fetch);
  await api.getModels();
  const posted = api.sendMessage('s', { text: 'once' });
  await api.listSessions();
  release();
  await expect(posted).resolves.toEqual(receipt);
  expect(latestSnapshot()).toEqual({ instance_id: current, seq: 1 });
  expect(fetch).toHaveBeenCalledTimes(3);
});

it('ignores an unseen older instance after a newer request reconfirms the current instance', async () => {
  let release!: (r: Response) => void;
  vi.stubGlobal('fetch', vi.fn().mockResolvedValueOnce(response('current', 3))
    .mockReturnValueOnce(new Promise<Response>(r => { release = r; }))
    .mockResolvedValueOnce(response('current', 4)));
  await api.listProjects();
  const late = api.listSessions();
  await api.getModels();
  release(response('unseen', 99));
  await expect(late).rejects.toBeInstanceOf(StaleSnapshotError);
  expect(latestSnapshot()).toEqual({ instance_id: 'current', seq: 4 });
});

it('prevents snapshot retries from repeating a mutation', async () => {
  const fetch = vi.fn();
  vi.stubGlobal('fetch', fetch);
  await expect(captureSnapshot(async client => {
    // @ts-expect-error Snapshot clients also reject writes at the type boundary.
    return client.sendMessage('s', { text: 'unsafe retry' });
  })).rejects.toThrow('Snapshot loads are read-only');
  expect(fetch).not.toHaveBeenCalled();
});

it('handles workspace bindings, scratch/project file browsing, and sends only root_path on PUT', async () => {
  const calls: Array<[string, string, unknown]> = [];
  vi.stubGlobal('fetch', async (path: string, init: RequestInit) => {
    const method = init.method ?? 'GET';
    const parsedBody = init.body ? JSON.parse(String(init.body)) : undefined;
    calls.push([method, path, parsedBody]);
    if (method === 'DELETE') return response('ws', 10, undefined, 204);
    if (path.includes('/files/content')) {
      return response('ws', 11, {
        session_id: 'ses_1',
        rel_path: 'src/long.txt',
        resolved_target: 'workspace:src/long.txt',
        content: 'line1\n',
        version: 'sha256:abc',
        total_lines: 2,
        start_line: 1,
        end_line: 1,
        next_offset: 2,
        size_bytes: 1024,
        is_binary: false,
        truncated: true,
        wrapped_long_lines: true,
      });
    }
    if (path.includes('/files')) {
      return response('ws', 12, {
        session_id: 'ses_1',
        root_path: '/tmp/eri/scratch/ses_1',
        rel_path: '.',
        resolved_target: 'workspace:.',
        entries: [],
        truncated: false,
      });
    }
    return response('ws', 13, {
      session_id: 'ses_1',
      bound: false,
      source: 'scratch',
      root_path: '/tmp/eri/scratch/ses_1',
      dir_ready: false,
      dedicated: false,
      blocking_reason: '',
      binding: null,
    });
  });

  await api.getProjectWorkspace('prj_1');
  // Even if extra fields slip through a cast at runtime, PUT must strictly send only root_path.
  await api.bindProjectWorkspace('prj_1', {
    root_path: '/abs/repo',
    extra_field: true,
  } as unknown as { root_path: string });
  await expect(api.unbindProjectWorkspace('prj_1')).resolves.toBeUndefined();

  const sessWs = await api.getSessionWorkspace('ses_1');
  expect(sessWs.source).toBe('scratch');
  await api.bindSessionWorkspace('ses_1', {
    root_path: '/abs/worktree',
    ignored: 1,
  } as unknown as { root_path: string });
  await expect(api.unbindSessionWorkspace('ses_1')).resolves.toBeUndefined();

  await api.listProjectWorkspaceFiles('prj_1', {
    session_id: 'ses_1',
    path: 'src',
    recursive: true,
    max_depth: 3,
    max_entries: 500,
  });
  await api.readProjectWorkspaceFileContent('prj_1', {
    session_id: 'ses_1',
    path: 'src/main.go',
    offset: 10,
    limit: 100,
  });
  await api.listSessionWorkspaceFiles('ses_1', {
    recursive: true,
    max_entries: 2000,
  });
  const content = await api.readSessionWorkspaceFileContent('ses_1', {
    path: 'src/long.txt',
    offset: 1,
    limit: 50,
  });
  expect(content.wrapped_long_lines).toBe(true);

  expect(calls).toEqual([
    ['GET', '/api/projects/prj_1/workspace', undefined],
    ['PUT', '/api/projects/prj_1/workspace', { root_path: '/abs/repo' }],
    ['DELETE', '/api/projects/prj_1/workspace', undefined],
    ['GET', '/api/sessions/ses_1/workspace', undefined],
    ['PUT', '/api/sessions/ses_1/workspace', { root_path: '/abs/worktree' }],
    ['DELETE', '/api/sessions/ses_1/workspace', undefined],
    [
      'GET',
      '/api/projects/prj_1/files?session_id=ses_1&path=src&recursive=true&max_depth=3&max_entries=500',
      undefined,
    ],
    [
      'GET',
      '/api/projects/prj_1/files/content?session_id=ses_1&path=src%2Fmain.go&offset=10&limit=100',
      undefined,
    ],
    ['GET', '/api/sessions/ses_1/files?recursive=true&max_entries=2000', undefined],
    [
      'GET',
      '/api/sessions/ses_1/files/content?path=src%2Flong.txt&offset=1&limit=50',
      undefined,
    ],
  ]);
});

it('preserves workspace missing and file_too_large API error codes', async () => {
  const fetch = vi.fn()
    .mockResolvedValueOnce(
      response(
        'ws_err',
        1,
        { error: { code: 'dedicated_workspace_missing', message: 'dedicated missing' } },
        422
      )
    )
    .mockResolvedValueOnce(
      response(
        'ws_err',
        2,
        { error: { code: 'file_too_large', message: 'too large' } },
        422
      )
    );
  vi.stubGlobal('fetch', fetch);

  await expect(api.listSessionWorkspaceFiles('ses_missing')).rejects.toMatchObject({
    status: 422,
    code: 'dedicated_workspace_missing',
  });
  await expect(
    api.readSessionWorkspaceFileContent('ses_1', { path: 'big.bin' })
  ).rejects.toMatchObject({
    status: 422,
    code: 'file_too_large',
  });
});

it('calls compactSession and handoffSession with strict snake_case routes and error codes', async () => {
  const calls: Array<[string, string, unknown]> = [];
  vi.stubGlobal('fetch', async (path: string, init: RequestInit) => {
    const body = init.body ? JSON.parse(String(init.body)) : undefined;
    calls.push([init.method ?? 'GET', path, body]);
    if (path.endsWith('/compact')) return response('ctx', 1, { compacted: false, reason: 'nothing_to_compact' });
    if (body?.active_model === 'bad') {
      return response('ctx', 2, { error: { code: 'context_exhausted', message: 'limit hit' } }, 422);
    }
    return response('ctx', 3, { session: { id: 'ses_next', parent_session_id: 'ses_1' }, handoff_summary: 'summary' }, 201);
  });

  expect(await api.compactSession('ses_1', { instructions: 'keep contracts' })).toEqual({
    compacted: false, reason: 'nothing_to_compact',
  });
  await expect(api.handoffSession('ses_1', { active_model: 'bad' })).rejects.toMatchObject({ status: 422, code: 'context_exhausted' });
  expect((await api.handoffSession('ses_1', { title: 'Next' })).session.id).toBe('ses_next');
  expect(calls).toEqual([
    ['POST', '/api/sessions/ses_1/compact', { instructions: 'keep contracts' }],
    ['POST', '/api/sessions/ses_1/handoff', { active_model: 'bad' }],
    ['POST', '/api/sessions/ses_1/handoff', { title: 'Next' }],
  ]);
});
