import {
  buildQueryString,
  encodePathSegment,
  getApiErrorCode,
  isApiErrorCode,
  request,
} from './transport';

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
  return getApiErrorCode(error);
}

export function isGitApiErrorCode(error: unknown, code: GitApiErrorCode): boolean {
  return isApiErrorCode(error, code);
}

export function getProjectGitStatus(
  projectId: string,
  params?: ProjectGitStatusQuery,
  signal?: AbortSignal,
): Promise<GitStatus> {
  return request<GitStatus>(
    'GET',
    `/api/projects/${encodePathSegment(projectId)}/git/status${buildQueryString(
      { session_id: params?.session_id },
      { omitEmpty: true },
    )}`,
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
    `/api/sessions/${encodePathSegment(sessionId)}/git/status`,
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
    `/api/projects/${encodePathSegment(projectId)}/git/diff${buildQueryString(
      {
        path: params.path,
        staged: params.staged,
        session_id: params.session_id,
      },
      { omitEmpty: true },
    )}`,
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
    `/api/sessions/${encodePathSegment(sessionId)}/git/diff${buildQueryString(
      {
        path: params.path,
        staged: params.staged,
      },
      { omitEmpty: true },
    )}`,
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
