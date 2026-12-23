import {
  buildQueryString,
  encodePathSegment,
  formatApiError,
  getApiErrorCode,
  isApiErrorCode,
  request,
  type ApiErrorMessageMap,
} from './transport';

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

const TASK_ERROR_MESSAGES: ApiErrorMessageMap = {
  task_not_running: '任务已结束，当前无法继续写入或操作',
  not_found: '未找到该后台任务（可能已结束并被回收，或当前后端未启用进程管理）',
  invalid_input: (error, fallback) =>
    error.message ? `${fallback}：${error.message}` : `${fallback}：参数无效`,
};

export function getTaskApiErrorCode(error: unknown): string | undefined {
  return getApiErrorCode(error) ?? undefined;
}

export function isTaskNotRunningError(error: unknown): boolean {
  return isApiErrorCode(error, 'task_not_running');
}

export function isTaskNotFoundError(error: unknown): boolean {
  return isApiErrorCode(error, 'not_found');
}

export function formatTaskApiError(error: unknown, fallback: string): string {
  return formatApiError(error, fallback, TASK_ERROR_MESSAGES);
}

export function listSessionTasks(
  sessionId: string,
  params?: ListSessionTasksQuery,
  signal?: AbortSignal,
): Promise<SessionTasks> {
  return request<SessionTasks>(
    'GET',
    `/api/sessions/${encodePathSegment(sessionId)}/tasks${buildQueryString({
      include_finished: params?.include_finished,
    })}`,
    undefined,
    signal,
  );
}

export function getTask(taskId: string, signal?: AbortSignal): Promise<TaskSnapshot> {
  return request<TaskSnapshot>(
    'GET',
    `/api/tasks/${encodePathSegment(taskId)}`,
    undefined,
    signal,
  );
}

export function readTaskOutput(
  taskId: string,
  params?: ReadTaskOutputQuery,
  signal?: AbortSignal,
): Promise<TaskOutput> {
  return request<TaskOutput>(
    'GET',
    `/api/tasks/${encodePathSegment(taskId)}/output${buildQueryString({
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
  return request<TaskInputResponse>(
    'POST',
    `/api/tasks/${encodePathSegment(taskId)}/input`,
    body,
    signal,
  );
}

export function stopTask(taskId: string, signal?: AbortSignal): Promise<TaskSnapshot> {
  return request<TaskSnapshot>(
    'POST',
    `/api/tasks/${encodePathSegment(taskId)}/stop`,
    {},
    signal,
  );
}
