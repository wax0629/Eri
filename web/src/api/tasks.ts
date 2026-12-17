import { ApiError, request } from './transport';

export type TaskStatus = 'running' | 'exited' | 'failed' | 'stopped' | 'timed_out';

export interface TaskSnapshot {
  task_id: string;
  kind: string;
  session_id: string;
  run_id?: string;
  action_id?: string;
  command: string;
  cwd: string;
  status: TaskStatus;
  daemon: boolean;
  pid?: number;
  exit_code?: number;
  output_bytes: number;
  duration_ms: number;
  started_at: string;
  finished_at?: string;
  error?: string;
}

export interface SessionTasks {
  session_id: string;
  tasks: TaskSnapshot[];
}

export interface TaskOutput {
  task_id: string;
  status: TaskStatus;
  output: string;
  offset: number;
  next_offset: number;
  total_bytes: number;
  eof: boolean;
  truncated: boolean;
}

export interface TaskInputRequest {
  data: string;
  append_newline?: boolean;
}

export interface TaskInputResponse {
  task_id: string;
  status: TaskStatus;
  bytes_written: number;
}

export interface ListSessionTasksQuery {
  include_finished?: boolean;
}

export interface ReadTaskOutputQuery {
  offset?: number;
  limit_bytes?: number;
}

function segment(id: string): string {
  if (!id || id === '.' || id === '..') {
    throw new TypeError('Invalid path segment');
  }
  return encodeURIComponent(id);
}

function query(params: Record<string, string | number | boolean | undefined> = {}): string {
  const search = new URLSearchParams();
  for (const [key, value] of Object.entries(params)) {
    if (value !== undefined) {
      search.set(key, String(value));
    }
  }
  return search.size ? `?${search.toString()}` : '';
}

export function getTaskApiErrorCode(error: unknown): string | undefined {
  return error instanceof ApiError ? String(error.code) : undefined;
}

export function isTaskNotRunningError(error: unknown): boolean {
  return error instanceof ApiError && String(error.code) === 'task_not_running';
}

export function isTaskNotFoundError(error: unknown): boolean {
  return error instanceof ApiError && String(error.code) === 'not_found';
}

export function formatTaskApiError(error: unknown, fallback: string): string {
  if (error instanceof ApiError) {
    const code = String(error.code);
    if (code === 'task_not_running') {
      return '任务已结束，当前无法继续写入或操作';
    }
    if (code === 'not_found') {
      return '未找到该后台任务（可能已结束并被回收，或当前后端未启用进程管理）';
    }
    if (code === 'runtime_closed') {
      return '后端 Runtime 正在关闭或未连接';
    }
    if (code === 'invalid_input') {
      return error.message ? `${fallback}：${error.message}` : `${fallback}：参数无效`;
    }
    if (error.message) {
      return `${fallback}：${error.message}`;
    }
  }
  if (error instanceof Error && error.message) {
    return `${fallback}：${error.message}`;
  }
  return fallback;
}

export function listSessionTasks(
  sessionId: string,
  params?: ListSessionTasksQuery,
  signal?: AbortSignal,
): Promise<SessionTasks> {
  return request<SessionTasks>(
    'GET',
    `/api/sessions/${segment(sessionId)}/tasks${query({
      include_finished: params?.include_finished,
    })}`,
    undefined,
    signal,
  );
}

export function getTask(taskId: string, signal?: AbortSignal): Promise<TaskSnapshot> {
  return request<TaskSnapshot>('GET', `/api/tasks/${segment(taskId)}`, undefined, signal);
}

export function readTaskOutput(
  taskId: string,
  params?: ReadTaskOutputQuery,
  signal?: AbortSignal,
): Promise<TaskOutput> {
  return request<TaskOutput>(
    'GET',
    `/api/tasks/${segment(taskId)}/output${query({
      offset: params?.offset,
      limit_bytes: params?.limit_bytes,
    })}`,
    undefined,
    signal,
  );
}

export function writeTaskInput(
  taskId: string,
  body: TaskInputRequest,
  signal?: AbortSignal,
): Promise<TaskInputResponse> {
  return request<TaskInputResponse>('POST', `/api/tasks/${segment(taskId)}/input`, body, signal);
}

export function stopTask(taskId: string, signal?: AbortSignal): Promise<TaskSnapshot> {
  return request<TaskSnapshot>('POST', `/api/tasks/${segment(taskId)}/stop`, {}, signal);
}
