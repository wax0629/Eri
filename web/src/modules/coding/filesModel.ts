import type {
  WorkspaceDirEntry,
  WorkspaceFileContent,
  WorkspaceFiles,
  WorkspaceSource,
  WorkspaceStatus,
} from '../../api/types';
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
