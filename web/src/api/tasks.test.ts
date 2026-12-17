import { afterEach, describe, expect, it, vi } from 'vitest';
import { ApiError } from './transport';
import {
  formatTaskApiError,
  getTask,
  getTaskApiErrorCode,
  isTaskNotFoundError,
  isTaskNotRunningError,
  listSessionTasks,
  readTaskOutput,
  stopTask,
  writeTaskInput,
  type SessionTasks,
  type TaskInputResponse,
  type TaskOutput,
  type TaskSnapshot,
} from './tasks';

function jsonResponse(body: unknown, status = 200, seq = 1): Response {
  return Response.json(body, {
    status,
    headers: {
      'X-Eri-Event-Instance': 'tasks_test',
      'X-Eri-Snapshot-Seq': String(seq),
    },
  });
}

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('tasks API client', () => {
  it('encodes paths, queries, and JSON payloads for all 5 endpoints', async () => {
    const calls: Array<{
      method: string;
      path: string;
      body: unknown;
      accept: string | null;
      contentType: string | null;
      signal?: AbortSignal | null;
    }> = [];

    const snapshot: TaskSnapshot = {
      task_id: 'tsk_01',
      kind: 'bash',
      session_id: 'ses/1',
      command: 'npm run dev',
      cwd: '/repo',
      status: 'running',
      daemon: true,
      pid: 42190,
      output_bytes: 128,
      duration_ms: 1500,
      started_at: '2026-12-17T10:00:00Z',
    };
    const listBody: SessionTasks = { session_id: 'ses/1', tasks: [snapshot] };
    const outputBody: TaskOutput = {
      task_id: 'tsk_01',
      status: 'running',
      output: 'ready on :5173\n',
      offset: 64,
      next_offset: 79,
      total_bytes: 79,
      eof: false,
      truncated: false,
    };
    const inputBody: TaskInputResponse = {
      task_id: 'tsk_01',
      status: 'running',
      bytes_written: 4,
    };
    const stoppedBody: TaskSnapshot = {
      ...snapshot,
      status: 'stopped',
      finished_at: '2026-12-17T10:01:00Z',
    };

    const responses = [
      jsonResponse(listBody, 200, 1),
      jsonResponse(listBody, 200, 2),
      jsonResponse(snapshot, 200, 3),
      jsonResponse(outputBody, 200, 4),
      jsonResponse(inputBody, 200, 5),
      jsonResponse(stoppedBody, 200, 6),
    ];

    vi.stubGlobal('fetch', async (path: string, init: RequestInit) => {
      const headers = new Headers(init.headers);
      calls.push({
        method: init.method ?? 'GET',
        path,
        body: init.body ? JSON.parse(String(init.body)) : undefined,
        accept: headers.get('Accept'),
        contentType: headers.get('Content-Type'),
        signal: init.signal,
      });
      return responses.shift()!;
    });

    const controller = new AbortController();

    expect(await listSessionTasks('ses/1', undefined, controller.signal)).toEqual(listBody);
    expect(await listSessionTasks('ses/1', { include_finished: true })).toEqual(listBody);
    expect(await getTask('tsk/01', controller.signal)).toEqual(snapshot);
    expect(await readTaskOutput('tsk/01', { offset: 0, limit_bytes: 4096 })).toEqual(outputBody);
    expect(await writeTaskInput('tsk/01', { data: 'yes', append_newline: true })).toEqual(
      inputBody
    );
    expect(await stopTask('tsk/01', controller.signal)).toEqual(stoppedBody);

    expect(calls).toEqual([
      {
        method: 'GET',
        path: '/api/sessions/ses%2F1/tasks',
        body: undefined,
        accept: 'application/json',
        contentType: null,
        signal: controller.signal,
      },
      {
        method: 'GET',
        path: '/api/sessions/ses%2F1/tasks?include_finished=true',
        body: undefined,
        accept: 'application/json',
        contentType: null,
        signal: undefined,
      },
      {
        method: 'GET',
        path: '/api/tasks/tsk%2F01',
        body: undefined,
        accept: 'application/json',
        contentType: null,
        signal: controller.signal,
      },
      {
        method: 'GET',
        path: '/api/tasks/tsk%2F01/output?offset=0&limit_bytes=4096',
        body: undefined,
        accept: 'application/json',
        contentType: null,
        signal: undefined,
      },
      {
        method: 'POST',
        path: '/api/tasks/tsk%2F01/input',
        body: { data: 'yes', append_newline: true },
        accept: 'application/json',
        contentType: 'application/json',
        signal: undefined,
      },
      {
        method: 'POST',
        path: '/api/tasks/tsk%2F01/stop',
        body: {},
        accept: 'application/json',
        contentType: 'application/json',
        signal: controller.signal,
      },
    ]);
  });

  it('rejects empty or dot path segments before issuing fetch', () => {
    const fetchSpy = vi.fn();
    vi.stubGlobal('fetch', fetchSpy);

    expect(() => listSessionTasks('')).toThrow(TypeError);
    expect(() => getTask('.')).toThrow(TypeError);
    expect(() => stopTask('..')).toThrow(TypeError);
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('recognizes 409 task_not_running and 404 not_found via local string error-code guards', async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        jsonResponse(
          { error: { code: 'task_not_running', message: 'task has exited' } },
          409,
          10
        )
      )
      .mockResolvedValueOnce(
        jsonResponse({ error: { code: 'not_found', message: 'task not found' } }, 404, 11)
      )
      .mockResolvedValueOnce(
        jsonResponse({ error: { code: 'runtime_closed', message: 'closed' } }, 503, 12)
      );
    vi.stubGlobal('fetch', fetchMock);

    const notRunningErr = await writeTaskInput('tsk_done', { data: 'hi' }).catch((e) => e);
    expect(notRunningErr).toBeInstanceOf(ApiError);
    expect(getTaskApiErrorCode(notRunningErr)).toBe('task_not_running');
    expect(isTaskNotRunningError(notRunningErr)).toBe(true);
    expect(isTaskNotFoundError(notRunningErr)).toBe(false);
    expect(formatTaskApiError(notRunningErr, '写入失败')).toContain('任务已结束');

    const notFoundErr = await readTaskOutput('tsk_missing').catch((e) => e);
    expect(isTaskNotFoundError(notFoundErr)).toBe(true);
    expect(isTaskNotRunningError(notFoundErr)).toBe(false);
    expect(formatTaskApiError(notFoundErr, '刷新失败')).toContain('未找到该后台任务');

    const closedErr = await stopTask('tsk_closed').catch((e) => e);
    expect(getTaskApiErrorCode(closedErr)).toBe('runtime_closed');
    expect(formatTaskApiError(closedErr, '停止失败')).toContain('后端 Runtime 正在关闭');
  });
});
