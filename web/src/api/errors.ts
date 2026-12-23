export type ApiErrorCode =
  | 'invalid_input'
  | 'forbidden'
  | 'not_found'
  | 'method_not_allowed'
  | 'conflict'
  | 'stale_epoch'
  | 'invalid_transition'
  | 'request_too_large'
  | 'unsupported_media_type'
  | 'auth_not_configured'
  | 'workspace_unbound'
  | 'workspace_missing'
  | 'dedicated_workspace_missing'
  | 'file_too_large'
  | 'not_git_repo'
  | 'git_unavailable'
  | 'worktree_dirty'
  | 'worktree_exists'
  | 'worktree_not_managed'
  | 'task_not_running'
  | 'context_exhausted'
  | 'secret_detected'
  | 'rate_limited'
  | 'upstream_error'
  | 'runtime_closed'
  | 'internal_error'
  | 'http_error';

export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: ApiErrorCode,
    message: string,
    readonly details?: Record<string, unknown>,
  ) {
    super(message);
    this.name = 'ApiError';
  }
}

export class StaleSnapshotError extends Error {
  constructor() {
    super('Server instance changed during snapshot');
    this.name = 'StaleSnapshotError';
  }
}

export type ApiErrorMessageResolver = string | ((error: ApiError, fallback: string) => string);
export type ApiErrorMessageMap = Partial<Record<string, ApiErrorMessageResolver>>;

export function isApiError(error: unknown): error is ApiError {
  return error instanceof ApiError;
}

export function getApiErrorCode(error: unknown): string | null {
  if (!(error instanceof ApiError)) return null;
  return typeof error.code === 'string' ? error.code : null;
}

export function isApiErrorCode<C extends string>(
  error: unknown,
  ...codes: readonly C[]
): boolean {
  const actual = getApiErrorCode(error);
  return actual !== null && codes.some((code) => actual === code);
}

export function isApiErrorStatus(
  error: unknown,
  status: number,
  code?: string,
): boolean {
  if (!(error instanceof ApiError) || error.status !== status) return false;
  return code === undefined || String(error.code) === code;
}

const DEFAULT_API_ERROR_MESSAGES: ApiErrorMessageMap = {
  auth_not_configured: '当前模型服务尚未配置凭据，请在「工作台设置 → 模型服务」中配置 API Key',
  runtime_closed: '后端 Runtime 正在关闭或未连接',
  dedicated_workspace_missing: '会话专用目录在本机不存在或不可访问，已拒绝静默回退',
  workspace_missing: '目标目录在本机不存在或不可访问，请核对路径后重试',
  workspace_unbound: '当前尚未绑定本地工作目录',
  file_too_large: '文件体积超过只读预览上限（10 MiB）',
  conflict: (error) => error.message || '数据版本已变更，请重试',
};

function lookupErrorMessage(
  map: ApiErrorMessageMap | undefined,
  code: string,
): ApiErrorMessageResolver | undefined {
  if (!map || !Object.hasOwn(map, code)) return undefined;
  return map[code];
}

export function formatApiError(
  error: unknown,
  fallback: string,
  overrides?: ApiErrorMessageMap,
): string {
  if (error instanceof ApiError) {
    const code = String(error.code);
    const override = lookupErrorMessage(overrides, code);
    if (override !== undefined) {
      return typeof override === 'function' ? override(error, fallback) : override;
    }
    if (code === 'forbidden' && error.details?.reason === 'path_escape') {
      return '目标路径超出当前工作区根目录范围';
    }
    const defaultMsg = lookupErrorMessage(DEFAULT_API_ERROR_MESSAGES, code);
    if (defaultMsg !== undefined) {
      return typeof defaultMsg === 'function' ? defaultMsg(error, fallback) : defaultMsg;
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
