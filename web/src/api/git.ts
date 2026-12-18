import { ApiError, request } from './transport';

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

export interface GitDiff {
  project_id?: string;
  session_id?: string;
  path: string;
  old_path?: string;
  staged: boolean;
  patch: string;
  old_content: string;
  new_content: string;
  is_binary: boolean;
  is_new_file: boolean;
  is_deleted: boolean;
  added_lines: number;
  removed_lines: number;
  truncated: boolean;
}

export interface ProjectGitStatusQuery {
  session_id?: string;
}

export interface GitDiffQuery {
  path: string;
  staged?: boolean;
}

export interface ProjectGitDiffQuery extends GitDiffQuery {
  session_id?: string;
}

export type GitApiErrorCode =
  | 'not_git_repo'
  | 'git_unavailable'
  | 'dedicated_workspace_missing'
  | 'workspace_missing'
  | 'workspace_unbound'
  | 'not_found'
  | 'forbidden'
  | 'invalid_input'
  | 'runtime_closed';

export function getGitApiErrorCode(error: unknown): string | null {
  if (error instanceof ApiError) {
    return String(error.code);
  }
  return null;
}

export function isGitApiErrorCode(error: unknown, code: GitApiErrorCode): boolean {
  return getGitApiErrorCode(error) === code;
}

function segment(id: string): string {
  if (!id || id === '.' || id === '..') {
    throw new TypeError('Invalid path segment');
  }
  return encodeURIComponent(id);
}

function query(params: Record<string, string | boolean | undefined> = {}): string {
  const search = new URLSearchParams();
  for (const [key, value] of Object.entries(params)) {
    if (value !== undefined && value !== '') {
      search.set(key, String(value));
    }
  }
  return search.size ? `?${search.toString()}` : '';
}

export function getProjectGitStatus(
  projectId: string,
  params?: ProjectGitStatusQuery,
  signal?: AbortSignal,
): Promise<GitStatus> {
  return request<GitStatus>(
    'GET',
    `/api/projects/${segment(projectId)}/git/status${query({ session_id: params?.session_id })}`,
    undefined,
    signal,
  );
}

export function getSessionGitStatus(
  sessionId: string,
  signal?: AbortSignal,
): Promise<GitStatus> {
  return request<GitStatus>(
    'GET',
    `/api/sessions/${segment(sessionId)}/git/status`,
    undefined,
    signal,
  );
}

export function getProjectGitDiff(
  projectId: string,
  params: ProjectGitDiffQuery,
  signal?: AbortSignal,
): Promise<GitDiff> {
  return request<GitDiff>(
    'GET',
    `/api/projects/${segment(projectId)}/git/diff${query({
      path: params.path,
      staged: params.staged,
      session_id: params.session_id,
    })}`,
    undefined,
    signal,
  );
}

export function getSessionGitDiff(
  sessionId: string,
  params: GitDiffQuery,
  signal?: AbortSignal,
): Promise<GitDiff> {
  return request<GitDiff>(
    'GET',
    `/api/sessions/${segment(sessionId)}/git/diff${query({
      path: params.path,
      staged: params.staged,
    })}`,
    undefined,
    signal,
  );
}

export const gitApi = {
  getProjectGitStatus,
  getSessionGitStatus,
  getProjectGitDiff,
  getSessionGitDiff,
};

export type GitApi = typeof gitApi;
