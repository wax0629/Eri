import { ApiError, request } from './transport';
import type { WorkspaceBinding } from './types';

export interface GitStatusEntry {
  path: string;
  old_path?: string;
  code: string;
  staged: boolean;
  unstaged: boolean;
  untracked: boolean;
}

export interface GitStatus {
  project_id?: string;
  session_id?: string;
  is_git_repo: boolean;
  root_path: string;
  repo_root?: string;
  branch?: string;
  head_sha?: string;
  detached: boolean;
  is_worktree: boolean;
  managed_worktree: boolean;
  ahead: number;
  behind: number;
  clean: boolean;
  entries: GitStatusEntry[];
}

export interface CreateWorktreeRequest {
  branch?: string;
  base_ref?: string;
}

export interface WorktreeInfo {
  session_id: string;
  project_id: string;
  repo_root: string;
  path: string;
  branch: string;
  base_ref?: string;
  head_sha?: string;
  binding: WorkspaceBinding;
}

export type WorktreeErrorCode =
  | 'worktree_dirty'
  | 'worktree_exists'
  | 'worktree_not_managed'
  | 'not_git_repo'
  | 'git_unavailable'
  | 'dedicated_workspace_missing'
  | 'workspace_missing'
  | 'workspace_unbound'
  | 'conflict'
  | 'invalid_input'
  | 'not_found'
  | 'runtime_closed';

export function getWorktreeErrorCode(error: unknown): string | null {
  if (!(error instanceof ApiError)) return null;
  return typeof error.code === 'string' ? error.code : null;
}

export function isWorktreeErrorCode(error: unknown, code: WorktreeErrorCode): boolean {
  return getWorktreeErrorCode(error) === code;
}

export function formatWorktreeError(error: unknown, fallback: string): string {
  const code = getWorktreeErrorCode(error);
  switch (code) {
    case 'worktree_exists':
      return '目标分支或托管 Worktree 已存在，请更换分支名后重试';
    case 'worktree_dirty':
      return '托管 Worktree 存在未提交或未跟踪改动，确认放弃改动后可强制移除';
    case 'conflict':
      return '当前会话已绑定专用目录，请先解绑后再创建托管 Worktree';
    case 'not_git_repo':
      return '当前项目目录不是有效的 Git 仓库，或尚无可用提交，无法创建 Worktree';
    case 'worktree_not_managed':
      return '当前目录不是 Eri 托管的会话 Worktree，无法执行 Worktree 清理';
    case 'workspace_unbound':
      return '请先为所属项目绑定本机 Git 仓库目录，再创建托管 Worktree';
    case 'workspace_missing':
      return '项目默认目录在本机缺失或不可访问，请先修复项目目录绑定';
    case 'dedicated_workspace_missing':
      return '托管 Worktree 目录在本机已缺失（系统已拒绝静默回退主仓库）';
    case 'git_unavailable':
      return '本机未检测到可用 Git 环境，请安装 git 后重试';
    case 'runtime_closed':
      return 'Eri 后端已关闭，请稍后重试';
    case 'invalid_input':
      return error instanceof ApiError && error.message
        ? `分支名或基准引用无效：${error.message}`
        : '分支名或基准引用格式无效，请检查后重试';
    case 'not_found':
      return '会话不存在或当前服务端未启用 Git Worktree 能力';
    default:
      if (error instanceof ApiError && error.message) {
        return `${fallback}：${error.message}`;
      }
      if (error instanceof Error && error.message) {
        return `${fallback}：${error.message}`;
      }
      return fallback;
  }
}

export function isLikelyManagedWorktreePath(
  rootPath: string | null | undefined,
  sessionId: string | null | undefined,
): boolean {
  if (!rootPath || !sessionId) return false;
  const normalized = rootPath.replace(/\\/g, '/');
  const marker = `/worktrees/${sessionId}/`;
  const idx = normalized.indexOf(marker);
  if (idx === -1) return false;
  const rest = normalized.slice(idx + marker.length).replace(/\/+$/, '');
  if (!rest) return false;
  const segments = rest.split('/').filter(Boolean);
  return segments.length > 0 && segments.every((seg) => seg !== '.' && seg !== '..');
}

export function getSessionGitStatus(
  sessionId: string,
  signal?: AbortSignal,
): Promise<GitStatus> {
  return request<GitStatus>(
    'GET',
    `/api/sessions/${encodeURIComponent(sessionId)}/git/status`,
    undefined,
    signal,
  );
}

export function createSessionWorktree(
  sessionId: string,
  input: CreateWorktreeRequest = {},
  signal?: AbortSignal,
): Promise<WorktreeInfo> {
  const body: CreateWorktreeRequest = {};
  const branch = input.branch?.trim();
  const baseRef = input.base_ref?.trim();
  if (branch) body.branch = branch;
  if (baseRef) body.base_ref = baseRef;
  return request<WorktreeInfo>(
    'POST',
    `/api/sessions/${encodeURIComponent(sessionId)}/worktree`,
    body,
    signal,
  );
}

export function removeSessionWorktree(
  sessionId: string,
  options: { force?: boolean } = {},
  signal?: AbortSignal,
): Promise<void> {
  const query = options.force ? '?force=true' : '';
  return request<void>(
    'DELETE',
    `/api/sessions/${encodeURIComponent(sessionId)}/worktree${query}`,
    undefined,
    signal,
  );
}

export const worktreeApi = {
  getSessionGitStatus,
  createSessionWorktree,
  removeSessionWorktree,
};

export type WorktreeApi = typeof worktreeApi;
