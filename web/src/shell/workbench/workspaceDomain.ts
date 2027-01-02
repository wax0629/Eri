import { ApiError, formatApiError, type ApiClient } from '../../api/client';
import type * as DTO from '../../api/types';
import {
  formatWorktreeError,
  getWorktreeErrorCode,
  isWorktreeErrorCode,
  type CreateWorktreeRequest,
  type GitStatus,
  type WorktreeApi,
} from '../../api/worktree';
import type {
  WorkspaceMutationResult,
  WorkspaceUnbindResult,
  WorktreeCreateResult,
  WorktreeRemoveResult,
} from '../../types/eri';
import type { LiveSession } from './liveAdapters';

export interface WorkspaceHost {
  client: ApiClient;
  worktreeClient: WorktreeApi;
  hasWorkspaceModule: () => boolean;
  isSessionDeleted: (sessionId: string) => boolean;
  getMergedSessions: () => Map<string, LiveSession>;
  getActiveSessionId: () => string;
  getDraftProjectId: () => string;
  emit: () => void;
  notify: (message: string) => void;
}

function normalizeDirPath(p: string): string {
  const normalized = p.trim().replace(/\\/g, '/');
  if (normalized.length > 1) return normalized.replace(/\/+$/, '');
  return normalized;
}

export class WorkspaceDomain {
  private projectWorkspaces = new Map<string, DTO.WorkspaceStatus>();
  private sessionWorkspaces = new Map<string, DTO.WorkspaceStatus>();
  private sessionGitStatuses = new Map<string, GitStatus>();
  private managedWorktreeSessions = new Set<string>();
  private managedWorktreeRepoRoots = new Map<string, { worktreePath: string; repoRoot: string }>();
  private projectWorkspaceReqSeq = new Map<string, number>();
  private sessionWorkspaceReqSeq = new Map<string, number>();
  private gitStatusRequestSeq = new Map<string, number>();
  private seenMutatedActionIds = new Set<string>();
  private workspaceRevision = 0;
  private workspaceMutationEpoch = 0;

  constructor(private readonly host: WorkspaceHost) {}

  getMutationEpoch(): number {
    return this.workspaceMutationEpoch;
  }

  getProjectWorkspace(projectId: string): DTO.WorkspaceStatus | undefined {
    return this.projectWorkspaces.get(projectId);
  }

  getSessionWorkspacesMap(): ReadonlyMap<string, DTO.WorkspaceStatus> {
    return this.sessionWorkspaces;
  }

  hasSessionWorkspace(sessionId: string): boolean {
    return this.sessionWorkspaces.has(sessionId);
  }

  setProjectWorkspace(projectId: string, status: DTO.WorkspaceStatus): void {
    this.projectWorkspaces.set(projectId, status);
  }

  recordProjectWorkspaceBound(projectId: string, status: DTO.WorkspaceStatus): void {
    this.workspaceMutationEpoch += 1;
    this.bumpProjectWorkspaceReqSeq(projectId);
    this.projectWorkspaces.set(projectId, status);
    this.workspaceRevision += 1;
  }

  findProjectIdByRootPath(rootPath: string): string | null {
    const target = normalizeDirPath(rootPath);
    if (!target) return null;
    for (const [projectId, status] of this.projectWorkspaces.entries()) {
      if (status.bound && status.root_path && normalizeDirPath(status.root_path) === target) {
        return projectId;
      }
    }
    return null;
  }

  deleteProjectWorkspace(projectId: string): void {
    this.projectWorkspaces.delete(projectId);
  }

  setSessionWorkspace(sessionId: string, status: DTO.WorkspaceStatus): void {
    this.sessionWorkspaces.set(sessionId, status);
  }

  getSnapshotRecords(): {
    projectWorkspaces: Record<string, DTO.WorkspaceStatus>;
    sessionWorkspaces: Record<string, DTO.WorkspaceStatus>;
    sessionGitStatuses: Record<string, GitStatus>;
    workspaceRevision: number;
  } {
    return {
      projectWorkspaces: Object.fromEntries(this.projectWorkspaces.entries()),
      sessionWorkspaces: Object.fromEntries(this.sessionWorkspaces.entries()),
      sessionGitStatuses: Object.fromEntries(this.sessionGitStatuses.entries()),
      workspaceRevision: this.workspaceRevision,
    };
  }

  reconcileSnapshot(
    hasModule: boolean,
    validProjectIds: ReadonlySet<string>,
    validSessionIds: ReadonlySet<string>,
    snapProjectWorkspaces: Record<string, DTO.WorkspaceStatus>,
    snapSessionWorkspaces: Record<string, DTO.WorkspaceStatus>,
    workspaceEpochAtStart: number
  ): void {
    if (hasModule) {
      if (this.workspaceMutationEpoch === workspaceEpochAtStart) {
        this.projectWorkspaces = new Map(
          Object.entries(snapProjectWorkspaces).filter(([pid]) => validProjectIds.has(pid))
        );
        this.sessionWorkspaces = new Map(Object.entries(snapSessionWorkspaces));
      } else {
        for (const [pid, st] of Object.entries(snapProjectWorkspaces)) {
          if (validProjectIds.has(pid) && !this.projectWorkspaces.has(pid)) {
            this.projectWorkspaces.set(pid, st);
          }
        }
        for (const [sid, st] of Object.entries(snapSessionWorkspaces)) {
          if (!this.sessionWorkspaces.has(sid)) {
            this.sessionWorkspaces.set(sid, st);
          }
        }
      }
    } else {
      this.projectWorkspaces.clear();
      this.sessionWorkspaces.clear();
      this.sessionGitStatuses.clear();
      this.managedWorktreeSessions.clear();
      this.managedWorktreeRepoRoots.clear();
      this.projectWorkspaceReqSeq.clear();
      this.sessionWorkspaceReqSeq.clear();
      this.gitStatusRequestSeq.clear();
    }
    this.seenMutatedActionIds.clear();

    if (!hasModule) return;

    for (const sid of [...this.sessionGitStatuses.keys()]) {
      const ws = this.sessionWorkspaces.get(sid);
      if (
        !validSessionIds.has(sid) ||
        (ws &&
          ((ws.source !== 'session' && ws.source !== 'project') ||
            !ws.dir_ready ||
            Boolean(ws.blocking_reason)))
      ) {
        this.sessionGitStatuses.delete(sid);
        this.bumpGitStatusRequestSeq(sid);
      }
    }
    for (const sid of [...this.managedWorktreeSessions]) {
      const ws = this.sessionWorkspaces.get(sid);
      if (
        !validSessionIds.has(sid) ||
        (ws && ws.source !== 'session' && ws.blocking_reason !== 'dedicated_workspace_missing')
      ) {
        this.managedWorktreeSessions.delete(sid);
        this.managedWorktreeRepoRoots.delete(sid);
      }
    }
    for (const sid of [...this.gitStatusRequestSeq.keys()]) {
      if (!validSessionIds.has(sid)) {
        this.gitStatusRequestSeq.delete(sid);
      }
    }
  }

  handleActionUpdated(
    sessionId: string,
    actionId: string,
    toolName: string,
    state: string,
    errorMessage?: string
  ): void {
    const isFileEditTool = toolName === 'write' || toolName === 'edit';
    const isWorkspaceMutatingTool = isFileEditTool || toolName === 'bash';
    if (
      state === 'ACCEPTED' &&
      !errorMessage &&
      isWorkspaceMutatingTool &&
      !this.seenMutatedActionIds.has(actionId)
    ) {
      this.seenMutatedActionIds.add(actionId);
      this.workspaceRevision += 1;
      const existingWs = this.sessionWorkspaces.get(sessionId);
      if (isFileEditTool && existingWs && existingWs.source === 'scratch' && !existingWs.dir_ready) {
        this.sessionWorkspaces.set(sessionId, { ...existingWs, dir_ready: true });
      }
    }
  }

  handleSessionDeleted(sessionId: string): void {
    this.sessionWorkspaces.delete(sessionId);
    this.sessionGitStatuses.delete(sessionId);
    this.managedWorktreeSessions.delete(sessionId);
    this.managedWorktreeRepoRoots.delete(sessionId);
    this.sessionWorkspaceReqSeq.delete(sessionId);
    this.gitStatusRequestSeq.delete(sessionId);
  }

  private bumpProjectWorkspaceReqSeq(projectId: string): number {
    const next = (this.projectWorkspaceReqSeq.get(projectId) ?? 0) + 1;
    this.projectWorkspaceReqSeq.set(projectId, next);
    return next;
  }

  private bumpSessionWorkspaceReqSeq(sessionId: string): number {
    const next = (this.sessionWorkspaceReqSeq.get(sessionId) ?? 0) + 1;
    this.sessionWorkspaceReqSeq.set(sessionId, next);
    return next;
  }

  private bumpGitStatusRequestSeq(sessionId: string): number {
    const next = (this.gitStatusRequestSeq.get(sessionId) ?? 0) + 1;
    this.gitStatusRequestSeq.set(sessionId, next);
    return next;
  }

  refreshProjectWorkspace = async (projectId: string): Promise<DTO.WorkspaceStatus | null> => {
    if (!projectId || !this.host.hasWorkspaceModule()) return null;
    const reqSeq = this.bumpProjectWorkspaceReqSeq(projectId);
    const epochAtStart = this.workspaceMutationEpoch;
    try {
      const status = await this.host.client.getProjectWorkspace(projectId);
      if (
        this.projectWorkspaceReqSeq.get(projectId) !== reqSeq ||
        this.workspaceMutationEpoch !== epochAtStart
      ) {
        return null;
      }
      this.projectWorkspaces.set(projectId, status);
      this.host.emit();
      return status;
    } catch (error) {
      if (
        this.projectWorkspaceReqSeq.get(projectId) !== reqSeq ||
        this.workspaceMutationEpoch !== epochAtStart
      ) {
        return null;
      }
      if (error instanceof ApiError && error.status === 404) {
        this.projectWorkspaces.delete(projectId);
        this.host.emit();
        return null;
      }
      return null;
    }
  };

  refreshSessionWorkspace = async (sessionId: string): Promise<DTO.WorkspaceStatus | null> => {
    if (!sessionId || !this.host.hasWorkspaceModule()) return null;
    const reqSeq = this.bumpSessionWorkspaceReqSeq(sessionId);
    const epochAtStart = this.workspaceMutationEpoch;
    try {
      const status = await this.host.client.getSessionWorkspace(sessionId);
      if (
        this.host.isSessionDeleted(sessionId) ||
        this.sessionWorkspaceReqSeq.get(sessionId) !== reqSeq ||
        this.workspaceMutationEpoch !== epochAtStart
      ) {
        return null;
      }
      const prev = this.sessionWorkspaces.get(sessionId);
      const changed =
        !prev ||
        prev.root_path !== status.root_path ||
        prev.source !== status.source ||
        prev.dedicated !== status.dedicated ||
        prev.dir_ready !== status.dir_ready ||
        prev.blocking_reason !== status.blocking_reason;
      this.sessionWorkspaces.set(sessionId, status);
      const rootChanged = Boolean(prev && prev.root_path !== status.root_path);
      if (
        rootChanged ||
        (status.source !== 'session' && status.source !== 'project') ||
        !status.dir_ready ||
        Boolean(status.blocking_reason)
      ) {
        this.sessionGitStatuses.delete(sessionId);
        this.bumpGitStatusRequestSeq(sessionId);
        if (
          rootChanged ||
          (status.source !== 'session' && status.blocking_reason !== 'dedicated_workspace_missing')
        ) {
          this.managedWorktreeSessions.delete(sessionId);
          this.managedWorktreeRepoRoots.delete(sessionId);
        }
      }
      if (changed && prev) {
        this.workspaceRevision += 1;
      }
      this.host.emit();
      return status;
    } catch (error) {
      if (
        this.host.isSessionDeleted(sessionId) ||
        this.sessionWorkspaceReqSeq.get(sessionId) !== reqSeq ||
        this.workspaceMutationEpoch !== epochAtStart
      ) {
        return null;
      }
      if (error instanceof ApiError && error.status === 404) {
        this.sessionWorkspaces.delete(sessionId);
        this.sessionGitStatuses.delete(sessionId);
        this.managedWorktreeSessions.delete(sessionId);
        this.managedWorktreeRepoRoots.delete(sessionId);
        this.bumpGitStatusRequestSeq(sessionId);
        this.host.emit();
        return null;
      }
      return null;
    }
  };

  refreshActiveWorkspace = async (): Promise<DTO.WorkspaceStatus | null> => {
    if (!this.host.hasWorkspaceModule()) return null;
    const sid = this.host.getActiveSessionId();
    const active = sid ? this.host.getMergedSessions().get(sid) : undefined;
    const pid = active?.project_id || this.host.getDraftProjectId();
    const [projectStatus, sessionStatus] = await Promise.all([
      pid ? this.refreshProjectWorkspace(pid) : Promise.resolve(null),
      sid ? this.refreshSessionWorkspace(sid) : Promise.resolve(null),
    ]);
    return sid ? sessionStatus : projectStatus;
  };

  async refreshSessionsInProject(projectId: string): Promise<void> {
    if (!this.host.hasWorkspaceModule()) return;
    const targets = new Set<string>();
    const activeSid = this.host.getActiveSessionId();
    for (const [sid, sess] of this.host.getMergedSessions().entries()) {
      if (sess.project_id === projectId && (sid === activeSid || this.sessionWorkspaces.has(sid))) {
        targets.add(sid);
      }
    }
    if (targets.size === 0) return;
    await Promise.all([...targets].map((sid) => this.refreshSessionWorkspace(sid)));
  }

  bindProjectWorkspace = async (
    projectId: string,
    rootPath: string
  ): Promise<WorkspaceMutationResult> => {
    const trimmed = rootPath.trim();
    if (!projectId) return { status: null, error: '请选择有效项目' };
    if (!trimmed) return { status: null, error: '请输入本机已存在的绝对目录路径' };
    try {
      const status = await this.host.client.bindProjectWorkspace(projectId, { root_path: trimmed });
      this.workspaceMutationEpoch += 1;
      this.bumpProjectWorkspaceReqSeq(projectId);
      this.projectWorkspaces.set(projectId, status);
      this.workspaceRevision += 1;
      this.host.emit();
      await this.refreshSessionsInProject(projectId);
      this.host.notify('已绑定项目默认目录');
      return { status };
    } catch (error) {
      const message = formatApiError(error, '绑定项目目录失败');
      this.host.notify(message);
      return { status: null, error: message };
    }
  };

  unbindProjectWorkspace = async (projectId: string): Promise<WorkspaceUnbindResult> => {
    if (!projectId) return { ok: false, error: '请选择有效项目' };
    try {
      await this.host.client.unbindProjectWorkspace(projectId);
      this.workspaceMutationEpoch += 1;
      this.bumpProjectWorkspaceReqSeq(projectId);
      const latest = await this.refreshProjectWorkspace(projectId);
      if (!latest) {
        this.projectWorkspaces.set(projectId, {
          project_id: projectId,
          bound: false,
          source: '',
          root_path: '',
          dir_ready: false,
          dedicated: false,
          blocking_reason: 'workspace_unbound',
          binding: null,
        });
      }
      this.workspaceRevision += 1;
      this.host.emit();
      await this.refreshSessionsInProject(projectId);
      this.host.notify('已解绑项目默认目录');
      return { ok: true };
    } catch (error) {
      const message = formatApiError(error, '解绑项目目录失败');
      this.host.notify(message);
      return { ok: false, error: message };
    }
  };

  bindSessionWorkspace = async (
    sessionId: string,
    rootPath: string
  ): Promise<WorkspaceMutationResult> => {
    const trimmed = rootPath.trim();
    if (!sessionId) return { status: null, error: '请先创建或选择会话' };
    if (!trimmed) return { status: null, error: '请输入本机已存在的绝对目录路径' };
    try {
      const status = await this.host.client.bindSessionWorkspace(sessionId, { root_path: trimmed });
      this.workspaceMutationEpoch += 1;
      this.bumpSessionWorkspaceReqSeq(sessionId);
      this.sessionWorkspaces.set(sessionId, status);
      this.sessionGitStatuses.delete(sessionId);
      this.managedWorktreeSessions.delete(sessionId);
      this.managedWorktreeRepoRoots.delete(sessionId);
      this.bumpGitStatusRequestSeq(sessionId);
      this.workspaceRevision += 1;
      this.host.emit();
      this.host.notify('已绑定会话专用目录');
      return { status };
    } catch (error) {
      const message = formatApiError(error, '绑定会话专用目录失败');
      this.host.notify(message);
      return { status: null, error: message };
    }
  };

  unbindSessionWorkspace = async (sessionId: string): Promise<WorkspaceUnbindResult> => {
    if (!sessionId) return { ok: false, error: '请先创建或选择会话' };
    try {
      await this.host.client.unbindSessionWorkspace(sessionId);
      this.workspaceMutationEpoch += 1;
      this.bumpSessionWorkspaceReqSeq(sessionId);
      this.sessionGitStatuses.delete(sessionId);
      this.managedWorktreeSessions.delete(sessionId);
      this.managedWorktreeRepoRoots.delete(sessionId);
      this.bumpGitStatusRequestSeq(sessionId);
      await this.refreshSessionWorkspace(sessionId);
      this.workspaceRevision += 1;
      this.host.emit();
      this.host.notify('已解绑会话专用目录');
      return { ok: true };
    } catch (error) {
      const message = formatApiError(error, '解绑会话专用目录失败');
      this.host.notify(message);
      return { ok: false, error: message };
    }
  };

  isManagedWorktreeSession = (sessionId: string): boolean => {
    if (!sessionId) return false;
    return (
      Boolean(this.sessionGitStatuses.get(sessionId)?.managed_worktree) ||
      this.managedWorktreeSessions.has(sessionId)
    );
  };

  refreshSessionWorktreeStatus = async (sessionId: string): Promise<GitStatus | null> => {
    if (!sessionId || !this.host.hasWorkspaceModule()) return null;
    const reqSeq = this.bumpGitStatusRequestSeq(sessionId);
    try {
      const status = await this.host.worktreeClient.getSessionGitStatus(sessionId);
      if (
        this.host.isSessionDeleted(sessionId) ||
        this.gitStatusRequestSeq.get(sessionId) !== reqSeq
      ) {
        return null;
      }
      const recordedOrigin = this.managedWorktreeRepoRoots.get(sessionId);
      const resolvedStatus =
        status.managed_worktree &&
        recordedOrigin &&
        recordedOrigin.worktreePath === status.root_path &&
        (!status.repo_root || status.repo_root === status.root_path)
          ? { ...status, repo_root: recordedOrigin.repoRoot }
          : status;
      this.sessionGitStatuses.set(sessionId, resolvedStatus);
      if (resolvedStatus.managed_worktree) {
        this.managedWorktreeSessions.add(sessionId);
      } else if (
        this.sessionWorkspaces.get(sessionId)?.blocking_reason !== 'dedicated_workspace_missing'
      ) {
        this.managedWorktreeSessions.delete(sessionId);
        this.managedWorktreeRepoRoots.delete(sessionId);
      }
      this.host.emit();
      return resolvedStatus;
    } catch (error) {
      if (
        this.host.isSessionDeleted(sessionId) ||
        this.gitStatusRequestSeq.get(sessionId) !== reqSeq
      ) {
        return null;
      }
      if (isWorktreeErrorCode(error, 'dedicated_workspace_missing')) {
        this.sessionGitStatuses.delete(sessionId);
        await this.refreshSessionWorkspace(sessionId);
        return null;
      }
      if (
        isWorktreeErrorCode(error, 'workspace_missing') ||
        isWorktreeErrorCode(error, 'workspace_unbound') ||
        isWorktreeErrorCode(error, 'git_unavailable') ||
        (error instanceof ApiError && error.status === 404)
      ) {
        if (this.sessionGitStatuses.delete(sessionId)) {
          this.host.emit();
        }
        return null;
      }
      return null;
    }
  };

  createSessionWorktree = async (
    sessionId: string,
    input: CreateWorktreeRequest = {}
  ): Promise<WorktreeCreateResult> => {
    if (!sessionId) return { ok: false, error: '请先创建或选择会话' };
    try {
      const info = await this.host.worktreeClient.createSessionWorktree(sessionId, input);
      if (this.host.isSessionDeleted(sessionId)) {
        return { ok: false, error: '会话已删除' };
      }
      this.workspaceMutationEpoch += 1;
      this.workspaceRevision += 1;
      this.bumpSessionWorkspaceReqSeq(sessionId);
      this.bumpGitStatusRequestSeq(sessionId);
      this.managedWorktreeSessions.add(sessionId);
      if (info.repo_root && info.repo_root !== info.path) {
        this.managedWorktreeRepoRoots.set(sessionId, {
          worktreePath: info.path,
          repoRoot: info.repo_root,
        });
      } else {
        this.managedWorktreeRepoRoots.delete(sessionId);
      }
      this.sessionWorkspaces.set(sessionId, {
        session_id: sessionId,
        bound: true,
        source: 'session',
        root_path: info.path,
        dir_ready: true,
        dedicated: true,
        blocking_reason: '',
        binding: info.binding,
      });
      this.sessionGitStatuses.set(sessionId, {
        session_id: sessionId,
        is_git_repo: true,
        root_path: info.path,
        repo_root: info.repo_root || info.path,
        branch: info.branch,
        head_sha: info.head_sha,
        detached: false,
        is_worktree: true,
        managed_worktree: true,
        ahead: 0,
        behind: 0,
        clean: true,
        entries: [],
      });
      this.host.emit();
      const refreshed = await this.refreshSessionWorkspace(sessionId);
      await this.refreshSessionWorktreeStatus(sessionId);
      this.host.notify(`已创建托管 Worktree（${info.branch}）`);
      return {
        ok: true,
        info,
        status: refreshed ?? this.sessionWorkspaces.get(sessionId) ?? null,
      };
    } catch (error) {
      const code = getWorktreeErrorCode(error) ?? undefined;
      const message = formatWorktreeError(error, '创建托管 Worktree 失败');
      this.host.notify(message);
      return { ok: false, error: message, code };
    }
  };

  removeSessionWorktree = async (
    sessionId: string,
    options: { force?: boolean } = {}
  ): Promise<WorktreeRemoveResult> => {
    if (!sessionId) return { ok: false, error: '请先创建或选择会话' };
    try {
      await this.host.worktreeClient.removeSessionWorktree(sessionId, options);
      this.workspaceMutationEpoch += 1;
      this.workspaceRevision += 1;
      this.bumpSessionWorkspaceReqSeq(sessionId);
      this.bumpGitStatusRequestSeq(sessionId);
      this.sessionGitStatuses.delete(sessionId);
      this.managedWorktreeSessions.delete(sessionId);
      this.managedWorktreeRepoRoots.delete(sessionId);
      await this.refreshSessionWorkspace(sessionId);
      this.host.emit();
      this.host.notify(
        options.force
          ? '已强制移除托管 Worktree 并恢复默认目录'
          : '已移除托管 Worktree 并恢复默认目录'
      );
      return { ok: true };
    } catch (error) {
      const code = getWorktreeErrorCode(error) ?? undefined;
      const dirty = isWorktreeErrorCode(error, 'worktree_dirty');
      const message = formatWorktreeError(error, '移除托管 Worktree 失败');
      if (dirty) {
        void this.refreshSessionWorktreeStatus(sessionId);
        return { ok: false, dirty: true, code: 'worktree_dirty', error: message };
      }
      this.host.notify(message);
      return { ok: false, dirty: false, code, error: message };
    }
  };
}
