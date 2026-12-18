import { getGitApiErrorCode, type GitDiff, type GitStatus, type GitStatusEntry } from '../../api/git';
import type {
  WorkspaceDirEntry,
  WorkspaceFileContent,
  WorkspaceFiles,
  WorkspaceSource,
  WorkspaceStatus,
} from '../../api/types';
import { formatApiError } from '../../shell/workbench/adapters';
import type { Session } from '../../types/eri';

export type FilesBrowseTarget =
  | {
      kind: 'session';
      sessionId: string;
      projectId: string;
      source: WorkspaceSource;
      rootPath: string;
      status?: WorkspaceStatus;
    }
  | {
      kind: 'project';
      projectId: string;
      source: 'project';
      rootPath: string;
      status: WorkspaceStatus;
    }
  | {
      kind: 'missing';
      reason: 'dedicated_workspace_missing' | 'workspace_missing';
      rootPath: string;
      projectId: string;
      sessionId: string;
    }
  | {
      kind: 'unbound';
      projectId: string;
      sessionId: string;
      isDraft: boolean;
    };

export function resolveFilesBrowseTarget(params: {
  activeSession: Session;
  draftProjectId?: string;
  projectWorkspaces?: Record<string, WorkspaceStatus>;
  sessionWorkspaces?: Record<string, WorkspaceStatus>;
}): FilesBrowseTarget {
  const { activeSession, draftProjectId, projectWorkspaces, sessionWorkspaces } = params;

  if (activeSession.id) {
    const status = sessionWorkspaces?.[activeSession.id] ?? activeSession.workspaceStatus;
    if (
      status?.blocking_reason === 'dedicated_workspace_missing' ||
      (!status && activeSession.bindingMode === 'worktree_missing')
    ) {
      return {
        kind: 'missing',
        reason: 'dedicated_workspace_missing',
        rootPath: status?.root_path || status?.binding?.root_path || activeSession.worktreePath || '',
        projectId: activeSession.projectId,
        sessionId: activeSession.id,
      };
    }
    if (
      status?.blocking_reason === 'workspace_missing' ||
      (!status && activeSession.bindingMode === 'workspace_missing')
    ) {
      return {
        kind: 'missing',
        reason: 'workspace_missing',
        rootPath: status?.root_path || status?.binding?.root_path || activeSession.localDir || '',
        projectId: activeSession.projectId,
        sessionId: activeSession.id,
      };
    }
    if (status?.blocking_reason === 'workspace_unbound') {
      return {
        kind: 'unbound',
        projectId: activeSession.projectId,
        sessionId: activeSession.id,
        isDraft: false,
      };
    }
    // Live sessions browse via /api/sessions/{session_id}/files* (session > project > scratch).
    // Even if status has not arrived yet or scratch dir_ready is false before first access,
    // the session files endpoint resolves and lazily initializes scratch cleanly.
    const inferredSource: WorkspaceSource =
      status?.source ||
      (activeSession.bindingMode === 'scratch'
        ? 'scratch'
        : activeSession.worktreePath
          ? 'session'
          : activeSession.localDir
            ? 'project'
            : 'scratch');
    return {
      kind: 'session',
      sessionId: activeSession.id,
      projectId: activeSession.projectId,
      source: inferredSource,
      rootPath: status?.root_path || activeSession.worktreePath || activeSession.localDir || '',
      status,
    };
  }

  const targetProjectId = draftProjectId || activeSession.projectId;
  if (targetProjectId) {
    const projectStatus = projectWorkspaces?.[targetProjectId] ?? activeSession.workspaceStatus;
    if (projectStatus?.blocking_reason === 'workspace_missing') {
      return {
        kind: 'missing',
        reason: 'workspace_missing',
        rootPath: projectStatus.root_path || projectStatus.binding?.root_path || '',
        projectId: targetProjectId,
        sessionId: '',
      };
    }
    if (projectStatus?.bound && projectStatus.dir_ready && projectStatus.blocking_reason === '') {
      return {
        kind: 'project',
        projectId: targetProjectId,
        source: 'project',
        rootPath: projectStatus.root_path,
        status: projectStatus,
      };
    }
    return {
      kind: 'unbound',
      projectId: targetProjectId,
      sessionId: '',
      isDraft: true,
    };
  }

  return {
    kind: 'unbound',
    projectId: '',
    sessionId: '',
    isDraft: true,
  };
}

export interface FileTreeIndex {
  paths: string[];
  filesByPath: Map<string, WorkspaceDirEntry>;
}

export function buildFileTreeIndex(entries: WorkspaceDirEntry[]): FileTreeIndex {
  const filesByPath = new Map<string, WorkspaceDirEntry>();
  const dirs: string[] = [];
  const allRelPaths = new Set<string>();

  for (const entry of entries) {
    if (!entry.rel_path || entry.rel_path === '.') continue;
    allRelPaths.add(entry.rel_path);
    if (entry.is_dir) {
      dirs.push(entry.rel_path);
    } else {
      filesByPath.set(entry.rel_path, entry);
    }
  }

  const paths: string[] = [...filesByPath.keys()];
  for (const dir of dirs) {
    const prefix = `${dir}/`;
    let hasChild = false;
    for (const candidate of allRelPaths) {
      if (candidate.startsWith(prefix)) {
        hasChild = true;
        break;
      }
    }
    if (!hasChild) {
      paths.push(prefix);
    }
  }

  return { paths, filesByPath };
}

export function normalizeFileLookupPath(raw?: string | null): string {
  if (!raw) return '';
  let path = raw.trim().replace(/\\/g, '/');
  if (path.startsWith('workspace:')) {
    path = path.slice('workspace:'.length);
  } else if (path.startsWith('file:///')) {
    const rest = path.slice('file://'.length);
    path = /^\/[A-Za-z]:\//.test(rest) ? rest.slice(1) : rest;
  } else if (path.startsWith('file:')) {
    const rest = path.slice('file:'.length);
    if (
      rest.startsWith('/') ||
      rest === '~' ||
      rest.startsWith('~/') ||
      /^[A-Za-z]:\//.test(rest)
    ) {
      path = rest;
    }
  }
  while (path.startsWith('./')) {
    path = path.slice(2);
  }
  return path;
}

export function formatByteSize(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return '0 B';
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KiB`;
  return `${(bytes / (1024 * 1024)).toFixed(2)} MiB`;
}

export function mergeFileContentPages(
  prev: WorkspaceFileContent,
  next: WorkspaceFileContent
): WorkspaceFileContent {
  if (prev.version !== next.version || prev.rel_path !== next.rel_path) {
    return next;
  }
  const joiner =
    prev.content.length > 0 && !prev.content.endsWith('\n') && next.content.length > 0 ? '\n' : '';
  return {
    ...next,
    start_line: prev.start_line || next.start_line,
    content: prev.content + joiner + next.content,
    wrapped_long_lines: Boolean(prev.wrapped_long_lines || next.wrapped_long_lines),
  };
}

export function getTreeRootLabel(
  target: Extract<FilesBrowseTarget, { kind: 'session' | 'project' }>,
  listing?: WorkspaceFiles | null
): { scopeLabel: string; fullPath: string; isScratch: boolean } {
  const fullPath = listing?.root_path || target.rootPath;
  if (target.source === 'scratch') {
    return {
      scopeLabel: '会话草稿目录 (scratch)',
      fullPath,
      isScratch: true,
    };
  }
  if (target.source === 'session') {
    return {
      scopeLabel: '会话专用目录',
      fullPath,
      isScratch: false,
    };
  }
  return {
    scopeLabel: '项目默认目录',
    fullPath,
    isScratch: false,
  };
}

export type GitChangeGroupKey = 'staged' | 'unstaged' | 'untracked';

export interface GitChangeItem {
  key: string;
  group: GitChangeGroupKey;
  path: string;
  oldPath?: string;
  staged: boolean;
  badge: string;
  badgeLabel: string;
  code: string;
}

export interface GitChangeGroup {
  key: GitChangeGroupKey;
  label: string;
  items: GitChangeItem[];
}

const GIT_BADGE_LABELS: Record<string, string> = {
  M: '已修改',
  A: '新增',
  D: '已删除',
  R: '已重命名',
  C: '已复制',
  T: '类型变更',
  U: '存在冲突',
  '?': '未跟踪新文件',
};

const UNMERGED_GIT_CODES = new Set(['DD', 'AU', 'UD', 'UA', 'DU', 'AA', 'UU']);

function isUnmergedGitCode(code: string): boolean {
  return UNMERGED_GIT_CODES.has(code);
}

function extractGitBadge(code: string, index: 0 | 1, fallback: string): string {
  const ch = code.charAt(index).trim();
  if (!ch || ch === '.') return fallback;
  return ch;
}

function describeGitBadge(badge: string): string {
  return GIT_BADGE_LABELS[badge] ?? '已变更';
}

export function buildGitChangeGroups(entries: GitStatusEntry[]): GitChangeGroup[] {
  const staged: GitChangeItem[] = [];
  const unstaged: GitChangeItem[] = [];
  const untracked: GitChangeItem[] = [];

  for (const entry of entries) {
    if (!entry.path) continue;
    if (entry.untracked) {
      untracked.push({
        key: `untracked:${entry.path}`,
        group: 'untracked',
        path: entry.path,
        staged: false,
        badge: '?',
        badgeLabel: describeGitBadge('?'),
        code: entry.code || '??',
      });
      continue;
    }

    let placed = false;
    if (entry.staged) {
      const badge = extractGitBadge(entry.code || '', 0, 'M');
      staged.push({
        key: `staged:${entry.path}`,
        group: 'staged',
        path: entry.path,
        oldPath: entry.old_path,
        staged: true,
        badge,
        badgeLabel: describeGitBadge(badge),
        code: entry.code || `${badge} `,
      });
      placed = true;
    }
    if (entry.unstaged) {
      const badge = isUnmergedGitCode(entry.code || '')
        ? 'U'
        : extractGitBadge(entry.code || '', 1, 'M');
      unstaged.push({
        key: `unstaged:${entry.path}`,
        group: 'unstaged',
        path: entry.path,
        oldPath: !entry.staged ? entry.old_path : undefined,
        staged: false,
        badge,
        badgeLabel: describeGitBadge(badge),
        code: entry.code || ` ${badge}`,
      });
      placed = true;
    }
    if (!placed) {
      const badge = extractGitBadge(entry.code || '', 1, extractGitBadge(entry.code || '', 0, 'M'));
      unstaged.push({
        key: `unstaged:${entry.path}`,
        group: 'unstaged',
        path: entry.path,
        oldPath: entry.old_path,
        staged: false,
        badge,
        badgeLabel: describeGitBadge(badge),
        code: entry.code || ' M',
      });
    }
  }

  const groups: GitChangeGroup[] = [
    { key: 'staged', label: 'Staged', items: staged },
    { key: 'unstaged', label: 'Unstaged', items: unstaged },
    { key: 'untracked', label: 'Untracked', items: untracked },
  ];
  return groups.filter((group) => group.items.length > 0);
}

export function formatGitBranchLabel(
  status: Pick<GitStatus, 'branch' | 'head_sha' | 'detached'>,
): string {
  if (status.detached) {
    return '游离 HEAD';
  }
  if (status.branch) {
    return status.branch;
  }
  if (!status.head_sha) {
    return '无初始提交';
  }
  return 'HEAD';
}

export function formatGitShortSha(headSha?: string): string {
  if (!headSha) return '';
  return headSha.trim().slice(0, 7);
}

export function splitRelativePath(path: string): { dir: string; base: string } {
  const idx = path.lastIndexOf('/');
  if (idx === -1) {
    return { dir: '', base: path };
  }
  return {
    dir: path.slice(0, idx),
    base: path.slice(idx + 1),
  };
}

export type GitDiffRenderMode =
  | 'binary'
  | 'empty-file'
  | 'deleted-empty'
  | 'silent-file'
  | 'no-text-diff'
  | 'diff';

export function resolveGitDiffRenderMode(
  diff: GitDiff,
  item: Pick<GitChangeItem, 'group'>,
): GitDiffRenderMode {
  if (diff.is_binary) {
    return 'binary';
  }
  if (item.group === 'untracked' || (diff.is_new_file && diff.old_content.length === 0)) {
    return diff.new_content.length === 0 ? 'empty-file' : 'silent-file';
  }
  if (diff.is_deleted && diff.old_content.length === 0 && diff.new_content.length === 0) {
    return 'deleted-empty';
  }
  if (
    !diff.is_deleted &&
    !diff.is_new_file &&
    diff.patch.length === 0 &&
    diff.old_content === diff.new_content
  ) {
    return 'no-text-diff';
  }
  return 'diff';
}

export function formatGitErrorMessage(error: unknown, fallback: string): string {
  const code = getGitApiErrorCode(error);
  if (code === 'not_git_repo') {
    return '当前目录不是 Git 仓库';
  }
  if (code === 'git_unavailable') {
    return '本机未检测到可用 git 命令，无法读取 Git 变更';
  }
  if (code === 'dedicated_workspace_missing') {
    return '会话专用目录在磁盘缺失，已拒绝静默回退至默认目录';
  }
  if (code === 'workspace_missing') {
    return '工作区目录在磁盘缺失，请重新绑定有效目录';
  }
  if (code === 'workspace_unbound') {
    return '当前尚未绑定本地工作目录';
  }
  return formatApiError(error, fallback);
}
