import {
  useEffect,
  useRef,
  useState,
  type FormEvent,
} from 'react';
import * as Dialog from '@radix-ui/react-dialog';
import {
  AlertTriangle,
  Folder,
  FolderGit2,
  FolderOpen,
  GitBranch,
  Trash2,
  Unlink2,
  X,
} from 'lucide-react';
import type { WorkspaceStatus } from '../api/types';
import {
  formatWorktreeError,
  isLikelyManagedWorktreePath,
  isWorktreeErrorCode,
  worktreeApi,
  type GitStatus,
} from '../api/worktree';
import {
  useWorkbench,
  type Project,
  type Session,
  type WorkspaceBindingDialogTarget,
} from '../types/eri';

export function formatCompactPath(path: string | null | undefined): string {
  if (!path) return '未绑定目录';
  const normalized = path.replace(/\\/g, '/');
  const worktreeIdx = normalized.indexOf('.worktrees/');
  if (worktreeIdx !== -1) {
    return normalized.slice(worktreeIdx);
  }
  const parts = normalized.split('/').filter(Boolean);
  if (parts.length <= 2) return normalized;
  return `…/${parts.slice(-2).join('/')}`;
}

export interface WorkspaceCapsuleDescriptor {
  visible: boolean;
  label: string;
  tooltip: string;
  tone: 'neutral' | 'warning';
  kind: 'session' | 'project' | 'scratch' | 'missing' | 'unbound';
  defaultScope: 'project' | 'session';
}

export function describeWorkspaceCapsule(params: {
  status?: WorkspaceStatus;
  hasLiveSession: boolean;
  hasProject: boolean;
}): WorkspaceCapsuleDescriptor {
  const { status, hasLiveSession, hasProject } = params;
  if (!hasLiveSession && !hasProject) {
    return {
      visible: false,
      label: '',
      tooltip: '',
      tone: 'neutral',
      kind: 'unbound',
      defaultScope: 'session',
    };
  }

  if (status?.blocking_reason === 'dedicated_workspace_missing') {
    const path = status.root_path || status.binding?.root_path || '';
    return {
      visible: true,
      label: '专用目录缺失',
      tooltip: path
        ? `会话专用目录缺失：${path}（已拒绝回退，点击重绑或解绑）`
        : '会话专用目录缺失（点击重绑或解绑）',
      tone: 'warning',
      kind: 'missing',
      defaultScope: 'session',
    };
  }

  if (status?.blocking_reason === 'workspace_missing') {
    const path = status.root_path || status.binding?.root_path || '';
    return {
      visible: true,
      label: '项目目录缺失',
      tooltip: path
        ? `项目默认目录缺失：${path}（点击重新绑定）`
        : '项目默认目录缺失（点击重新绑定）',
      tone: 'warning',
      kind: 'missing',
      defaultScope: 'project',
    };
  }

  if (status?.source === 'session') {
    return {
      visible: true,
      label: formatCompactPath(status.root_path),
      tooltip: `会话专用目录 · ${status.root_path}`,
      tone: 'neutral',
      kind: 'session',
      defaultScope: 'session',
    };
  }

  if (status?.source === 'project') {
    return {
      visible: true,
      label: formatCompactPath(status.root_path),
      tooltip: `项目默认目录 · ${status.root_path}`,
      tone: 'neutral',
      kind: 'project',
      defaultScope: hasLiveSession ? 'session' : 'project',
    };
  }

  if (status?.source === 'scratch') {
    return {
      visible: true,
      label: '草稿目录',
      tooltip: status.root_path
        ? `会话自动草稿目录 · ${status.root_path}（点击绑定本地目录）`
        : '会话自动草稿目录（点击绑定本地目录）',
      tone: 'neutral',
      kind: 'scratch',
      defaultScope: hasProject ? 'project' : 'session',
    };
  }

  return {
    visible: true,
    label: hasProject ? '绑定目录' : '草稿目录',
    tooltip: hasProject ? '点击绑定项目默认目录' : '点击绑定会话本地目录',
    tone: 'neutral',
    kind: 'unbound',
    defaultScope: hasProject ? 'project' : 'session',
  };
}

export interface WorktreeCapsuleDescriptor {
  visible: boolean;
  mode: 'none' | 'active' | 'missing';
  label: string;
  tooltip: string;
  tone: 'neutral' | 'warning';
  clean: boolean;
  dirtyCount: number;
}

export function describeWorktreeCapsule(params: {
  hasWorkspaceModule: boolean;
  sessionId?: string;
  status?: WorkspaceStatus;
  gitStatus?: GitStatus;
  knownManaged?: boolean;
}): WorktreeCapsuleDescriptor {
  const { hasWorkspaceModule, sessionId, status, gitStatus, knownManaged } = params;
  if (!hasWorkspaceModule || !sessionId || !status) {
    return {
      visible: false,
      mode: 'none',
      label: '',
      tooltip: '',
      tone: 'neutral',
      clean: true,
      dirtyCount: 0,
    };
  }

  if (status.blocking_reason === 'dedicated_workspace_missing') {
    const missingPath = status.root_path || status.binding?.root_path || '';
    const isManaged = Boolean(
      knownManaged || isLikelyManagedWorktreePath(missingPath, sessionId)
    );
    if (!isManaged) {
      return {
        visible: false,
        mode: 'none',
        label: '',
        tooltip: '',
        tone: 'neutral',
        clean: true,
        dirtyCount: 0,
      };
    }
    return {
      visible: true,
      mode: 'missing',
      label: 'Worktree 缺失',
      tooltip: missingPath
        ? `托管 Worktree 目录缺失：${missingPath}（已拒绝回退主仓库，点击清理或重绑）`
        : '托管 Worktree 目录缺失（已拒绝回退主仓库，点击清理或重绑）',
      tone: 'warning',
      clean: true,
      dirtyCount: 0,
    };
  }

  if (status.source === 'session' && status.dir_ready && gitStatus?.managed_worktree) {
    const branchLabel =
      gitStatus.branch ||
      (gitStatus.detached && gitStatus.head_sha
        ? `HEAD@${gitStatus.head_sha.slice(0, 7)}`
        : 'Worktree');
    const dirtyCount = gitStatus.entries?.length ?? 0;
    const clean = Boolean(gitStatus.clean);
    const fullPath = status.root_path || gitStatus.root_path;
    const stateNote = clean
      ? '工作区干净'
      : dirtyCount > 0
        ? `${dirtyCount} 处未提交改动`
        : '存在未提交改动';
    return {
      visible: true,
      mode: 'active',
      label: branchLabel,
      tooltip: fullPath
        ? `托管 Worktree · ${branchLabel} · ${stateNote} · ${fullPath}（点击管理或移除）`
        : `托管 Worktree · ${branchLabel} · ${stateNote}（点击管理或移除）`,
      tone: 'neutral',
      clean,
      dirtyCount,
    };
  }

  return {
    visible: false,
    mode: 'none',
    label: '',
    tooltip: '',
    tone: 'neutral',
    clean: true,
    dirtyCount: 0,
  };
}

const EMPTY_GIT_STATUSES: Record<string, GitStatus> = {};

interface LocalGitStatusCache {
  sessionId: string;
  rootPath: string;
  status: GitStatus;
}

function matchGitStatusForRoot(
  gitStatus: GitStatus | undefined,
  expectedRootPath: string | undefined
): GitStatus | undefined {
  if (!gitStatus) return undefined;
  if (!expectedRootPath) return gitStatus;
  return gitStatus.root_path === expectedRootPath ? gitStatus : undefined;
}

export function WorkspaceHeaderCapsule() {
  const {
    runtimeCapabilities,
    activeSession,
    draftProjectId,
    projectWorkspaces,
    sessionWorkspaces,
    sessionGitStatuses,
    isManagedWorktreeSession,
    openWorkspaceBinding,
  } = useWorkbench();

  const gitStatuses = sessionGitStatuses ?? EMPTY_GIT_STATUSES;

  const hasWorkspaceModule = Boolean(
    runtimeCapabilities?.modules?.includes('pkg/modules/workspace')
  );
  if (!hasWorkspaceModule) return null;

  const hasLiveSession = Boolean(activeSession.id);
  const effectiveProjectId = hasLiveSession
    ? activeSession.projectId
    : draftProjectId || activeSession.projectId;
  const effectiveStatus = hasLiveSession
    ? (sessionWorkspaces?.[activeSession.id] ?? activeSession.workspaceStatus)
    : effectiveProjectId
      ? (projectWorkspaces?.[effectiveProjectId] ?? activeSession.workspaceStatus)
      : undefined;

  const worktreeDesc = describeWorktreeCapsule({
    hasWorkspaceModule,
    sessionId: hasLiveSession ? activeSession.id : undefined,
    status: effectiveStatus,
    gitStatus: hasLiveSession
      ? matchGitStatusForRoot(gitStatuses[activeSession.id], effectiveStatus?.root_path || undefined)
      : undefined,
    knownManaged: hasLiveSession
      ? Boolean(isManagedWorktreeSession?.(activeSession.id))
      : false,
  });
  if (worktreeDesc.visible) return null;

  const desc = describeWorkspaceCapsule({
    status: effectiveStatus,
    hasLiveSession,
    hasProject: Boolean(effectiveProjectId),
  });
  if (!desc.visible) return null;

  const Icon =
    desc.kind === 'missing'
      ? AlertTriangle
      : desc.kind === 'session'
        ? FolderGit2
        : desc.kind === 'project'
          ? FolderOpen
          : Folder;

  const handleOpen = () => {
    openWorkspaceBinding?.({
      scope: desc.defaultScope,
      projectId: effectiveProjectId || undefined,
      sessionId: hasLiveSession ? activeSession.id : undefined,
    });
  };

  return (
    <button
      type="button"
      onClick={handleOpen}
      data-testid="workspace-header-capsule"
      data-workspace-state={desc.kind}
      className={`eri-pressable inline-flex h-6 items-center gap-1.5 rounded-md px-2 text-[12px] shrink-0 ${
        desc.tone === 'warning' ? 'eri-capsule-warning' : 'eri-capsule-neutral'
      }`}
      title={desc.tooltip}
      aria-label={`工作目录：${desc.label}`}
    >
      <Icon size={12} className="shrink-0" />
      <span className="max-w-[190px] truncate leading-none">{desc.label}</span>
    </button>
  );
}

export function WorktreeHeaderCapsule({
  gitStatusOverride,
}: {
  gitStatusOverride?: GitStatus;
} = {}) {
  const {
    runtimeCapabilities,
    activeSession,
    sessionWorkspaces,
    sessionGitStatuses,
    workspaceRevision,
    openWorkspaceBinding,
    isManagedWorktreeSession,
    refreshSessionWorktreeStatus,
  } = useWorkbench();

  const [localGitCache, setLocalGitCache] = useState<LocalGitStatusCache | undefined>(undefined);

  const hasWorkspaceModule = Boolean(
    runtimeCapabilities?.modules?.includes('pkg/modules/workspace')
  );
  const sessionId = activeSession.id || '';
  const effectiveStatus = sessionId
    ? (sessionWorkspaces?.[sessionId] ?? activeSession.workspaceStatus)
    : undefined;
  const shouldInspectDedicated = Boolean(
    !gitStatusOverride &&
      hasWorkspaceModule &&
      sessionId &&
      effectiveStatus?.source === 'session' &&
      effectiveStatus.dir_ready
  );
  const inspectRootPath = effectiveStatus?.root_path ?? '';
  const contextGitStatus = sessionId
    ? matchGitStatusForRoot(sessionGitStatuses?.[sessionId], inspectRootPath || undefined)
    : undefined;
  const matchedLocalGitStatus =
    localGitCache &&
    localGitCache.sessionId === sessionId &&
    localGitCache.rootPath === inspectRootPath
      ? localGitCache.status
      : undefined;
  const skipLocalGitFetch = !refreshSessionWorktreeStatus && contextGitStatus !== undefined;

  useEffect(() => {
    if (!shouldInspectDedicated || !sessionId) {
      if (!refreshSessionWorktreeStatus) setLocalGitCache(undefined);
      return;
    }
    if (refreshSessionWorktreeStatus) {
      void refreshSessionWorktreeStatus(sessionId);
      return;
    }
    if (skipLocalGitFetch) {
      return;
    }
    const ac = new AbortController();
    worktreeApi
      .getSessionGitStatus(sessionId, ac.signal)
      .then((res) => {
        if (!ac.signal.aborted) {
          setLocalGitCache({ sessionId, rootPath: inspectRootPath, status: res });
        }
      })
      .catch(() => {
        if (!ac.signal.aborted) setLocalGitCache(undefined);
      });
    return () => {
      ac.abort();
    };
  }, [
    shouldInspectDedicated,
    sessionId,
    inspectRootPath,
    workspaceRevision,
    skipLocalGitFetch,
    refreshSessionWorktreeStatus,
  ]);

  const resolvedGitStatus =
    gitStatusOverride ??
    (refreshSessionWorktreeStatus ? contextGitStatus : (contextGitStatus ?? matchedLocalGitStatus));
  const knownManaged = Boolean(
    gitStatusOverride?.managed_worktree ||
      (sessionId && isManagedWorktreeSession?.(sessionId))
  );

  const desc = describeWorktreeCapsule({
    hasWorkspaceModule,
    sessionId,
    status: effectiveStatus,
    gitStatus: resolvedGitStatus,
    knownManaged,
  });

  if (!desc.visible) return null;

  const isMissing = desc.mode === 'missing';
  const Icon = isMissing ? AlertTriangle : GitBranch;

  const handleOpen = () => {
    openWorkspaceBinding?.({
      scope: 'session',
      projectId: activeSession.projectId || undefined,
      sessionId: sessionId || undefined,
    });
  };

  return (
    <button
      type="button"
      onClick={handleOpen}
      data-testid="worktree-header-capsule"
      data-worktree-state={isMissing ? 'missing' : desc.clean ? 'clean' : 'dirty'}
      className={`eri-pressable inline-flex h-6 items-center gap-1.5 rounded-md px-2 text-[12px] shrink-0 ${
        desc.tone === 'warning' ? 'eri-capsule-warning' : 'eri-capsule-neutral'
      }`}
      title={desc.tooltip}
      aria-label={
        isMissing
          ? `托管 Worktree：${desc.label}`
          : `托管 Worktree 分支：${desc.label}${desc.clean ? '' : '（有未提交改动）'}`
      }
    >
      <Icon size={12} className="shrink-0" />
      <span
        className={`max-w-[180px] truncate leading-none ${isMissing ? '' : 'font-mono'}`}
      >
        {desc.label}
      </span>
      {!isMissing && !desc.clean && (
        <span
          data-testid="worktree-dirty-dot"
          className="h-1.5 w-1.5 rounded-full shrink-0"
          style={{ backgroundColor: 'var(--status-warning-text)' }}
          aria-hidden="true"
        />
      )}
    </button>
  );
}

function describeEffectiveSummary(
  status?: WorkspaceStatus,
  gitStatus?: GitStatus,
  isManagedMissing = false
): {
  badge: string;
  path: string;
  isWarning: boolean;
} {
  if (!status) {
    return { badge: '未绑定', path: '尚未加载工作目录状态', isWarning: false };
  }
  if (status.blocking_reason === 'dedicated_workspace_missing') {
    return {
      badge: isManagedMissing ? 'Worktree 目录缺失' : '专用目录缺失',
      path: status.root_path || status.binding?.root_path || '目录不存在',
      isWarning: true,
    };
  }
  if (status.blocking_reason === 'workspace_missing') {
    return {
      badge: '项目目录缺失',
      path: status.root_path || status.binding?.root_path || '目录不存在',
      isWarning: true,
    };
  }
  if (status.source === 'session') {
    if (status.dir_ready && gitStatus?.managed_worktree) {
      const branchLabel =
        gitStatus.branch ||
        (gitStatus.detached && gitStatus.head_sha
          ? `HEAD@${gitStatus.head_sha.slice(0, 7)}`
          : '');
      return {
        badge: branchLabel ? `托管 Worktree · ${branchLabel}` : '托管 Worktree',
        path: status.root_path,
        isWarning: false,
      };
    }
    return { badge: '会话专用目录', path: status.root_path, isWarning: false };
  }
  if (status.source === 'project') {
    return { badge: '项目默认目录', path: status.root_path, isWarning: false };
  }
  if (status.source === 'scratch') {
    return {
      badge: '会话草稿目录（scratch）',
      path: status.root_path,
      isWarning: false,
    };
  }
  return { badge: '未绑定目录', path: '当前未配置本机目录', isWarning: false };
}

export interface WorkspaceBindingContentProps {
  scope: 'project' | 'session';
  canSwitchScope: boolean;
  onScopeChange: (scope: 'project' | 'session') => void;
  project?: Project;
  session?: Session;
  projectStatus?: WorkspaceStatus;
  sessionStatus?: WorkspaceStatus;
  sessionGitStatus?: GitStatus;
  isManagedWorktreeMissing?: boolean;
  worktreeBranchDraft?: string;
  onWorktreeBranchDraftChange?: (value: string) => void;
  worktreeBusy?: boolean;
  worktreeError?: string | null;
  worktreeDirtyConfirm?: boolean;
  onCreateWorktree?: () => void;
  onRemoveWorktree?: (force?: boolean) => void;
  onCancelWorktreeForce?: () => void;
  pathDraft: string;
  onPathDraftChange: (value: string) => void;
  busy: boolean;
  error: string | null;
  onSubmitBind: () => void;
  onUnbind: () => void;
}

export function WorkspaceBindingContent({
  scope,
  canSwitchScope,
  onScopeChange,
  project,
  session,
  projectStatus,
  sessionStatus,
  sessionGitStatus,
  isManagedWorktreeMissing = false,
  worktreeBranchDraft = '',
  onWorktreeBranchDraftChange,
  worktreeBusy = false,
  worktreeError = null,
  worktreeDirtyConfirm = false,
  onCreateWorktree,
  onRemoveWorktree,
  onCancelWorktreeForce,
  pathDraft,
  onPathDraftChange,
  busy,
  error,
  onSubmitBind,
  onUnbind,
}: WorkspaceBindingContentProps) {
  const isProjectScope = scope === 'project';
  const currentStatus = isProjectScope ? projectStatus : sessionStatus;
  const hasExplicitBinding = isProjectScope
    ? Boolean(projectStatus?.bound)
    : Boolean(sessionStatus?.dedicated && sessionStatus?.bound);
  const currentBoundPath = isProjectScope
    ? (projectStatus?.bound ? projectStatus.root_path : '')
    : (sessionStatus?.dedicated && sessionStatus?.bound ? sessionStatus.root_path : '');
  const isCurrentMissing = isProjectScope
    ? projectStatus?.blocking_reason === 'workspace_missing'
    : sessionStatus?.blocking_reason === 'dedicated_workspace_missing';

  const isManagedWorktreeActive = Boolean(
    !isProjectScope &&
      session &&
      sessionStatus?.source === 'session' &&
      sessionStatus.dir_ready &&
      sessionGitStatus?.managed_worktree
  );
  const showManagedMissingSection = Boolean(
    !isProjectScope &&
      session &&
      sessionStatus?.blocking_reason === 'dedicated_workspace_missing' &&
      isManagedWorktreeMissing
  );
  const canCreateManagedWorktree = Boolean(
    !isProjectScope &&
      session &&
      project &&
      !sessionStatus?.dedicated &&
      projectStatus?.bound &&
      projectStatus.dir_ready &&
      onCreateWorktree
  );
  const activeWorktreeBranch =
    sessionGitStatus?.branch ||
    (sessionGitStatus?.detached && sessionGitStatus.head_sha
      ? `HEAD@${sessionGitStatus.head_sha.slice(0, 7)}`
      : 'Worktree');
  const dirtyEntryCount = sessionGitStatus?.entries?.length ?? 0;

  const effectiveSummary = session
    ? describeEffectiveSummary(sessionStatus, sessionGitStatus, isManagedWorktreeMissing)
    : describeEffectiveSummary(projectStatus);

  const handleSubmit = (e: FormEvent) => {
    e.preventDefault();
    onSubmitBind();
  };

  const handleCreateWorktreeSubmit = (e: FormEvent) => {
    e.preventDefault();
    onCreateWorktree?.();
  };

  const anyBusy = busy || worktreeBusy;
  const removeBtnRef = useRef<HTMLButtonElement | null>(null);
  const cancelForceBtnRef = useRef<HTMLButtonElement | null>(null);
  const prevDirtyConfirmRef = useRef(worktreeDirtyConfirm);
  const restoreFocusToRemoveRef = useRef(false);

  useEffect(() => {
    const wasDirtyConfirm = prevDirtyConfirmRef.current;
    prevDirtyConfirmRef.current = worktreeDirtyConfirm;
    if (!wasDirtyConfirm && worktreeDirtyConfirm && isManagedWorktreeActive) {
      cancelForceBtnRef.current?.focus();
      return;
    }
    if (wasDirtyConfirm && !worktreeDirtyConfirm && restoreFocusToRemoveRef.current) {
      restoreFocusToRemoveRef.current = false;
      if (isManagedWorktreeActive) {
        removeBtnRef.current?.focus();
      }
    }
  }, [worktreeDirtyConfirm, isManagedWorktreeActive]);

  const handleCancelForceClick = () => {
    restoreFocusToRemoveRef.current = true;
    onCancelWorktreeForce?.();
  };

  return (
    <div className="flex flex-col">
      {/* 当前生效目录概览（单行 1px 细线分隔，零卡片套娃） */}
      <div
        className="px-5 py-3 eri-hairline-b space-y-1"
        style={{ backgroundColor: 'var(--bg-panel)' }}
        data-testid="workspace-effective-summary"
      >
        <div className="flex items-center justify-between gap-2 text-[12px]">
          <span style={{ color: 'var(--text-muted)' }}>
            {session ? `当前会话生效目录 · ${session.title}` : `项目默认目录 · ${project?.name ?? ''}`}
          </span>
          <span
            className="font-medium shrink-0"
            style={{
              color: effectiveSummary.isWarning
                ? 'var(--status-warning-text)'
                : 'var(--text-secondary)',
            }}
          >
            {effectiveSummary.badge}
          </span>
        </div>
        <div
          className="font-mono text-[12px] break-all"
          style={{ color: 'var(--text-primary)' }}
        >
          {effectiveSummary.path}
        </div>
      </div>

      {/* 作用域切换（仅当会话归属项目时显示，保持纯净下划线 Tab） */}
      {canSwitchScope && (
        <div
          className="flex h-9 items-center gap-5 px-5 eri-hairline-b"
          role="tablist"
          aria-label="目录绑定层级"
        >
          <button
            type="button"
            role="tab"
            aria-selected={scope === 'session'}
            onClick={() => onScopeChange('session')}
            className="eri-pressable eri-tab-item relative inline-flex h-full items-center text-[12.5px]"
          >
            <span>会话专用目录</span>
            {scope === 'session' && (
              <span
                className="absolute bottom-0 left-0 right-0 h-[1.5px] rounded-full"
                style={{ backgroundColor: 'var(--text-primary)' }}
              />
            )}
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={scope === 'project'}
            onClick={() => onScopeChange('project')}
            className="eri-pressable eri-tab-item relative inline-flex h-full items-center text-[12.5px]"
          >
            <span>项目默认目录</span>
            {scope === 'project' && (
              <span
                className="absolute bottom-0 left-0 right-0 h-[1.5px] rounded-full"
                style={{ backgroundColor: 'var(--text-primary)' }}
              />
            )}
          </button>
        </div>
      )}

      {/* 托管 Git Worktree 区域（仅在会话专用目录 Tab 且满足条件时展示，单层 1px 细线分隔） */}
      {isManagedWorktreeActive && (
        <div
          className="px-5 py-3.5 eri-hairline-b space-y-2.5"
          data-testid="worktree-active-section"
        >
          <div className="flex items-center justify-between gap-2">
            <div className="flex items-center gap-1.5 text-[13px] font-medium" style={{ color: 'var(--text-primary)' }}>
              <GitBranch size={14} style={{ color: 'var(--text-secondary)' }} />
              <span>托管 Git Worktree</span>
            </div>
            <span
              data-testid="worktree-active-branch"
              className="font-mono text-[12px] truncate max-w-[240px]"
              style={{ color: 'var(--text-secondary)' }}
              title={activeWorktreeBranch}
            >
              {activeWorktreeBranch}
            </span>
          </div>

          <p
            className="text-[12px] leading-relaxed"
            style={{
              color: sessionGitStatus?.clean ? 'var(--text-muted)' : 'var(--status-warning-text)',
            }}
          >
            {sessionGitStatus?.clean
              ? '当前工作树干净；移除后将自动清理并恢复至项目默认目录。'
              : dirtyEntryCount > 0
                ? `检测到 ${dirtyEntryCount} 项未提交或未跟踪改动；常规移除会被安全拦截。`
                : '检测到未提交或未跟踪改动；常规移除会被安全拦截。'}
          </p>

          {worktreeDirtyConfirm ? (
            <div
              data-testid="worktree-dirty-confirm"
              role="alert"
              className="rounded-lg px-3 py-2.5 space-y-2.5 text-[12.5px]"
              style={{
                backgroundColor: 'var(--status-warning-bg)',
                border: '1px solid var(--status-warning-border)',
                color: 'var(--status-warning-text)',
              }}
            >
              <div className="flex items-start gap-2">
                <AlertTriangle size={14} className="mt-0.5 shrink-0" />
                <span className="min-w-0 break-words">
                  该托管 Worktree 存在未提交或未跟踪改动，强制移除将永久丢弃这些变更且不可恢复。确认强制清理吗？
                </span>
              </div>
              <div className="flex items-center justify-end gap-2">
                <button
                  ref={cancelForceBtnRef}
                  type="button"
                  data-testid="worktree-force-cancel-btn"
                  disabled={anyBusy}
                  onClick={handleCancelForceClick}
                  className="eri-pressable inline-flex h-7 items-center rounded-md px-2.5 text-[12px] text-[var(--text-secondary)] hover:bg-[var(--bg-hover)] hover:text-[var(--text-primary)]"
                >
                  <span className="leading-none">取消</span>
                </button>
                <button
                  type="button"
                  data-testid="worktree-force-remove-btn"
                  disabled={anyBusy}
                  onClick={() => onRemoveWorktree?.(true)}
                  className="eri-pressable eri-btn-danger-soft inline-flex h-7 items-center gap-1.5 rounded-md px-2.5 text-[12px] font-medium"
                >
                  <Trash2 size={12} />
                  <span className="leading-none">
                    {worktreeBusy ? '强制移除中...' : '确认强制移除'}
                  </span>
                </button>
              </div>
            </div>
          ) : (
            <div className="flex items-center justify-between gap-2">
              <button
                ref={removeBtnRef}
                type="button"
                data-testid="worktree-remove-btn"
                disabled={anyBusy}
                onClick={() => onRemoveWorktree?.(false)}
                className="eri-pressable eri-text-action-danger inline-flex h-8 items-center gap-1.5 rounded-lg px-2.5 text-[12.5px]"
              >
                <Trash2 size={14} />
                <span className="leading-none">
                  {worktreeBusy ? '移除中...' : '移除 Worktree'}
                </span>
              </button>
            </div>
          )}

          {worktreeError && !worktreeDirtyConfirm && (
            <div
              data-testid="worktree-error"
              role="alert"
              className="rounded-lg px-3 py-2 text-[12.5px]"
              style={{
                backgroundColor: 'var(--status-danger-bg)',
                border: '1px solid var(--status-danger-border)',
                color: 'var(--status-danger-text)',
              }}
            >
              {worktreeError}
            </div>
          )}
        </div>
      )}

      {showManagedMissingSection && (
        <div
          className="px-5 py-3.5 eri-hairline-b space-y-2.5"
          data-testid="worktree-missing-section"
        >
          <div
            data-testid="worktree-missing-warning"
            className="flex items-start gap-2 rounded-lg px-3 py-2 text-[12.5px]"
            style={{
              backgroundColor: 'var(--status-warning-bg)',
              border: '1px solid var(--status-warning-border)',
              color: 'var(--status-warning-text)',
            }}
            role="status"
          >
            <AlertTriangle size={14} className="mt-0.5 shrink-0" />
            <span className="min-w-0 break-words">
              托管 Worktree 目录在本机缺失或已被外部删除，系统已拒绝静默回退到项目主仓库；请清理并解绑 Worktree，或在下方重新绑定有效目录。
            </span>
          </div>

          {onRemoveWorktree && (
            <div className="flex items-center gap-2">
              <button
                type="button"
                data-testid="worktree-prune-remove-btn"
                disabled={anyBusy}
                onClick={() => onRemoveWorktree(false)}
                className="eri-pressable eri-text-action-danger inline-flex h-8 items-center gap-1.5 rounded-lg px-2.5 text-[12.5px]"
              >
                <Trash2 size={14} />
                <span className="leading-none">
                  {worktreeBusy ? '清理中...' : '清理并解绑 Worktree'}
                </span>
              </button>
            </div>
          )}

          {worktreeError && (
            <div
              data-testid="worktree-error"
              role="alert"
              className="rounded-lg px-3 py-2 text-[12.5px]"
              style={{
                backgroundColor: 'var(--status-danger-bg)',
                border: '1px solid var(--status-danger-border)',
                color: 'var(--status-danger-text)',
              }}
            >
              {worktreeError}
            </div>
          )}
        </div>
      )}

      {canCreateManagedWorktree && (
        <form
          onSubmit={handleCreateWorktreeSubmit}
          className="px-5 py-3.5 eri-hairline-b space-y-2.5"
          data-testid="worktree-create-section"
        >
          <div className="space-y-1">
            <div className="flex items-center gap-1.5 text-[13px] font-medium" style={{ color: 'var(--text-primary)' }}>
              <GitBranch size={14} style={{ color: 'var(--text-secondary)' }} />
              <span>创建托管 Git Worktree</span>
            </div>
            <p className="text-[12px] leading-relaxed" style={{ color: 'var(--text-muted)' }}>
              基于项目 Git 仓库为当前会话创建隔离分支与工作树，与主仓库互不干扰；分支名留空将由系统自动命名。
            </p>
          </div>

          <div className="flex items-center gap-2">
            <label htmlFor="eri-worktree-branch" className="sr-only">
              Worktree 分支名（可选）
            </label>
            <input
              id="eri-worktree-branch"
              data-testid="worktree-branch-input"
              type="text"
              value={worktreeBranchDraft}
              onChange={(e) => onWorktreeBranchDraftChange?.(e.target.value)}
              placeholder="分支名（可选，留空自动生成）"
              disabled={anyBusy}
              autoComplete="off"
              spellCheck={false}
              className="eri-search-input h-8 flex-1 min-w-0 rounded-lg px-2.5 font-mono text-[12px] outline-none"
            />
            <button
              type="submit"
              data-testid="worktree-create-btn"
              disabled={anyBusy}
              className="eri-btn-primary inline-flex h-8 items-center gap-1.5 rounded-lg px-3 text-[12.5px] font-medium shrink-0"
            >
              <GitBranch size={14} />
              <span className="leading-none">
                {worktreeBusy ? '创建中...' : '创建 Worktree'}
              </span>
            </button>
          </div>

          {worktreeError && (
            <div
              data-testid="worktree-error"
              role="alert"
              className="rounded-lg px-3 py-2 text-[12.5px]"
              style={{
                backgroundColor: 'var(--status-danger-bg)',
                border: '1px solid var(--status-danger-border)',
                color: 'var(--status-danger-text)',
              }}
            >
              {worktreeError}
            </div>
          )}
        </form>
      )}

      {/* 绑定 / 切换 / 解绑表单 */}
      <form onSubmit={handleSubmit} className="px-5 py-4 space-y-4">
        <div className="space-y-1">
          <div className="text-[13px] font-medium" style={{ color: 'var(--text-primary)' }}>
            {isProjectScope
              ? `项目默认目录${project ? ` · ${project.name}` : ''}`
              : '手动绑定会话专用目录'}
          </div>
          <p className="text-[12px] leading-relaxed" style={{ color: 'var(--text-muted)' }}>
            {isProjectScope
              ? '该项目下未设置专用目录的会话将自动使用此路径；未绑定时自动走本机草稿目录（scratch）。'
              : '仅对当前会话生效，优先于项目默认目录；若专用目录在磁盘缺失，系统不会静默回退。'}
          </p>
        </div>

        {isCurrentMissing && !showManagedMissingSection && (
          <div
            className="flex items-start gap-2 rounded-lg px-3 py-2 text-[12.5px]"
            style={{
              backgroundColor: 'var(--status-warning-bg)',
              border: '1px solid var(--status-warning-border)',
              color: 'var(--status-warning-text)',
            }}
            role="status"
          >
            <AlertTriangle size={14} className="mt-0.5 shrink-0" />
            <span className="min-w-0 break-words">
              {isProjectScope
                ? '已绑定的项目目录在磁盘缺失或不可访问，请重新输入有效路径，或解绑后改用草稿目录。'
                : '会话专用目录在磁盘缺失或不可访问，系统已拒绝静默回退；请重绑到新路径，或解绑以恢复项目/草稿目录。'}
            </span>
          </div>
        )}

        <div className="space-y-1.5">
          <label
            htmlFor="eri-workspace-root-path"
            className="block text-[12.5px] font-medium"
            style={{ color: 'var(--text-secondary)' }}
          >
            本机绝对路径
          </label>
          <input
            id="eri-workspace-root-path"
            type="text"
            value={pathDraft}
            onChange={(e) => onPathDraftChange(e.target.value)}
            placeholder="/Users/you/projects/demo"
            disabled={anyBusy}
            autoComplete="off"
            spellCheck={false}
            className="eri-search-input h-9 w-full rounded-lg px-3 font-mono text-[12.5px] outline-none"
          />
          {hasExplicitBinding && currentBoundPath && (
            <div className="text-[11.5px] font-mono break-all" style={{ color: 'var(--text-muted)' }}>
              当前绑定：{currentBoundPath}
            </div>
          )}
          {!hasExplicitBinding && !isProjectScope && sessionStatus?.source === 'scratch' && (
            <div className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
              当前会话正使用本机自动草稿目录，可随时绑定任意本机目录立即生效。
            </div>
          )}
        </div>

        {error && (
          <div
            role="alert"
            className="rounded-lg px-3 py-2 text-[12.5px]"
            style={{
              backgroundColor: 'var(--status-danger-bg)',
              border: '1px solid var(--status-danger-border)',
              color: 'var(--status-danger-text)',
            }}
          >
            {error}
          </div>
        )}

        <div className="flex items-center justify-between gap-3 pt-1">
          <div>
            {hasExplicitBinding && (
              <button
                type="button"
                disabled={anyBusy}
                onClick={onUnbind}
                className="eri-pressable eri-text-action-danger inline-flex h-8 items-center gap-1.5 rounded-lg px-2.5 text-[12.5px]"
              >
                <Unlink2 size={14} />
                <span className="leading-none">
                  {isProjectScope ? '解绑项目目录' : '解绑专用目录'}
                </span>
              </button>
            )}
          </div>

          <button
            type="submit"
            disabled={anyBusy || !pathDraft.trim()}
            className="eri-btn-primary inline-flex h-8 items-center justify-center rounded-lg px-3.5 text-[12.5px] font-medium"
          >
            <span className="leading-none">
              {busy ? '保存中...' : hasExplicitBinding ? '切换目录' : '绑定目录'}
            </span>
          </button>
        </div>
      </form>

      <div
        className="px-5 py-2.5 eri-hairline-t text-[11.5px]"
        style={{ color: 'var(--text-muted)', backgroundColor: 'var(--bg-panel)' }}
      >
        目录绑定仅保存在本机，不随项目跨设备同步；绑定后立即生效。
        {currentStatus?.source === 'project' && !isProjectScope && !hasExplicitBinding
          ? ' 当前正沿用所属项目默认目录。'
          : ''}
      </div>
    </div>
  );
}

export function WorkspaceBindingDialog() {
  const {
    projects,
    sessions,
    activeSession,
    projectWorkspaces,
    sessionWorkspaces,
    workspaceDialogTarget,
    closeWorkspaceBinding,
    bindProjectWorkspace,
    unbindProjectWorkspace,
    bindSessionWorkspace,
    unbindSessionWorkspace,
    refreshSessionWorkspace,
    refreshActiveWorkspace,
    sessionGitStatuses,
    isManagedWorktreeSession,
    refreshSessionWorktreeStatus,
    createSessionWorktree,
    removeSessionWorktree,
    notify,
  } = useWorkbench();

  const open = Boolean(workspaceDialogTarget);
  const contentRef = useRef<HTMLDivElement | null>(null);

  const target: WorkspaceBindingDialogTarget | null = workspaceDialogTarget ?? null;
  const rawSession = target?.sessionId
    ? (sessions.find((s) => s.id === target.sessionId) ??
      (activeSession.id === target.sessionId ? activeSession : undefined))
    : undefined;
  const projectId = target?.projectId || rawSession?.projectId || '';
  const project = projectId ? projects.find((p) => p.id === projectId) : undefined;
  const session =
    rawSession && target?.projectId && rawSession.projectId !== target.projectId
      ? undefined
      : rawSession;
  const canSwitchScope = Boolean(session && project && session.projectId === project.id);

  const [scope, setScope] = useState<'project' | 'session'>('project');
  const [pathDraft, setPathDraft] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [worktreeBranchDraft, setWorktreeBranchDraft] = useState('');
  const [worktreeBusy, setWorktreeBusy] = useState(false);
  const [worktreeError, setWorktreeError] = useState<string | null>(null);
  const [worktreeDirtyConfirm, setWorktreeDirtyConfirm] = useState(false);
  const [localSessionGitCache, setLocalSessionGitCache] = useState<LocalGitStatusCache | undefined>(
    undefined
  );

  const projectStatus = project ? projectWorkspaces?.[project.id] ?? project.workspaceStatus : undefined;
  const sessionStatus = session ? sessionWorkspaces?.[session.id] ?? session.workspaceStatus : undefined;
  const sessionRootPath = sessionStatus?.root_path ?? '';
  const contextSessionGitStatus = session
    ? matchGitStatusForRoot(sessionGitStatuses?.[session.id], sessionRootPath || undefined)
    : undefined;
  const matchedLocalSessionGitStatus =
    session &&
    localSessionGitCache &&
    localSessionGitCache.sessionId === session.id &&
    localSessionGitCache.rootPath === sessionRootPath
      ? localSessionGitCache.status
      : undefined;
  const sessionGitStatus = session
    ? (refreshSessionWorktreeStatus
        ? contextSessionGitStatus
        : (contextSessionGitStatus ?? matchedLocalSessionGitStatus))
    : undefined;
  const isManagedWorktreeMissing = Boolean(
    session &&
      sessionStatus?.blocking_reason === 'dedicated_workspace_missing' &&
      (isManagedWorktreeSession?.(session.id) ||
        isLikelyManagedWorktreePath(
          sessionStatus.root_path || sessionStatus.binding?.root_path,
          session.id
        ))
  );

  const latestInitRef = useRef({
    target,
    project,
    session,
    projectStatus,
    sessionStatus,
    sessionGitStatuses,
    refreshSessionWorkspace,
    refreshSessionWorktreeStatus,
    refreshActiveWorkspace,
  });
  latestInitRef.current = {
    target,
    project,
    session,
    projectStatus,
    sessionStatus,
    sessionGitStatuses,
    refreshSessionWorkspace,
    refreshSessionWorktreeStatus,
    refreshActiveWorkspace,
  };

  const initKey = target
    ? `${target.openNonce ?? 'open'}:${target.scope}:${target.projectId ?? ''}:${target.sessionId ?? ''}`
    : null;
  const dialogSessionTokenRef = useRef(0);
  const scopeRef = useRef(scope);
  scopeRef.current = scope;

  useEffect(() => {
    dialogSessionTokenRef.current += 1;
    if (!initKey) return;
    const {
      target: latestTarget,
      project: latestProject,
      session: latestSession,
      projectStatus: latestProjectStatus,
      sessionStatus: latestSessionStatus,
      sessionGitStatuses: latestSessionGitStatuses,
      refreshSessionWorkspace: latestRefreshSessionWorkspace,
      refreshSessionWorktreeStatus: latestRefreshWorktree,
      refreshActiveWorkspace: latestRefreshActive,
    } = latestInitRef.current;
    if (!latestTarget) return;
    const initialScope: 'project' | 'session' =
      latestTarget.scope === 'project' && latestProject
        ? 'project'
        : latestSession
          ? 'session'
          : 'project';
    setScope(initialScope);
    setError(null);
    setBusy(false);
    setWorktreeBranchDraft('');
    setWorktreeError(null);
    setWorktreeDirtyConfirm(false);
    setWorktreeBusy(false);
    const seedPath =
      initialScope === 'project'
        ? (latestProjectStatus?.bound ? latestProjectStatus.root_path : '')
        : (latestSessionStatus?.dedicated && latestSessionStatus?.bound
            ? latestSessionStatus.root_path
            : '');
    setPathDraft(seedPath);

    let canceled = false;
    const refreshOnOpen = async () => {
      if (!latestSession) return;
      const refreshedStatus = latestRefreshSessionWorkspace
        ? await latestRefreshSessionWorkspace(latestSession.id)
        : await latestRefreshActive?.();
      if (canceled) return;
      const nextStatus = refreshedStatus ?? latestSessionStatus;
      if (nextStatus?.source === 'session' && nextStatus.dir_ready) {
        if (latestRefreshWorktree) {
          await latestRefreshWorktree(latestSession.id);
        } else if (
          matchGitStatusForRoot(
            latestSessionGitStatuses?.[latestSession.id],
            nextStatus.root_path || undefined
          ) === undefined
        ) {
          try {
            const git = await worktreeApi.getSessionGitStatus(latestSession.id);
            if (!canceled) {
              setLocalSessionGitCache({
                sessionId: latestSession.id,
                rootPath: nextStatus.root_path || '',
                status: git,
              });
            }
          } catch {
            if (!canceled) setLocalSessionGitCache(undefined);
          }
        }
      } else if (!latestRefreshWorktree) {
        setLocalSessionGitCache(undefined);
      }
    };
    void refreshOnOpen();
    return () => {
      canceled = true;
    };
  }, [initKey]);

  const handleScopeChange = (next: 'project' | 'session') => {
    setScope(next);
    setError(null);
    setWorktreeError(null);
    setWorktreeDirtyConfirm(false);
    const seedPath =
      next === 'project'
        ? (projectStatus?.bound ? projectStatus.root_path : '')
        : (sessionStatus?.dedicated && sessionStatus?.bound ? sessionStatus.root_path : '');
    setPathDraft(seedPath);
  };

  const handleCreateWorktree = async () => {
    if (!session || worktreeBusy || busy) return;
    const opToken = dialogSessionTokenRef.current;
    setWorktreeBusy(true);
    setWorktreeError(null);
    setWorktreeDirtyConfirm(false);
    const branch = worktreeBranchDraft.trim() || undefined;
    try {
      if (createSessionWorktree) {
        const res = await createSessionWorktree(session.id, branch ? { branch } : {});
        if (dialogSessionTokenRef.current !== opToken) return;
        if (!res.ok) {
          setWorktreeError(res.error ?? '创建托管 Worktree 失败');
          return;
        }
        setWorktreeBranchDraft('');
        closeWorkspaceBinding?.();
        return;
      }
      const info = await worktreeApi.createSessionWorktree(session.id, branch ? { branch } : {});
      if (dialogSessionTokenRef.current !== opToken) return;
      setLocalSessionGitCache({
        sessionId: session.id,
        rootPath: info.path,
        status: {
          session_id: session.id,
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
        },
      });
      await refreshActiveWorkspace?.();
      if (dialogSessionTokenRef.current !== opToken) return;
      notify(`已创建托管 Worktree（${info.branch}）`);
      setWorktreeBranchDraft('');
      closeWorkspaceBinding?.();
    } catch (err) {
      if (dialogSessionTokenRef.current !== opToken) return;
      const msg = formatWorktreeError(err, '创建托管 Worktree 失败');
      setWorktreeError(msg);
      notify(msg);
    } finally {
      if (dialogSessionTokenRef.current === opToken) {
        setWorktreeBusy(false);
      }
    }
  };

  const handleRemoveWorktree = async (force = false) => {
    if (!session || worktreeBusy || busy) return;
    const opToken = dialogSessionTokenRef.current;
    setWorktreeBusy(true);
    setWorktreeError(null);
    try {
      if (removeSessionWorktree) {
        const res = await removeSessionWorktree(session.id, { force });
        if (dialogSessionTokenRef.current !== opToken) return;
        if (!res.ok) {
          if (res.dirty) {
            setWorktreeDirtyConfirm(true);
            return;
          }
          setWorktreeDirtyConfirm(false);
          setWorktreeError(res.error ?? '移除托管 Worktree 失败');
          return;
        }
        setWorktreeDirtyConfirm(false);
        setWorktreeBranchDraft('');
        if (scopeRef.current === 'session') {
          setPathDraft('');
        }
        return;
      }
      await worktreeApi.removeSessionWorktree(session.id, { force });
      if (dialogSessionTokenRef.current !== opToken) return;
      setLocalSessionGitCache(undefined);
      setWorktreeDirtyConfirm(false);
      setWorktreeBranchDraft('');
      if (scopeRef.current === 'session') {
        setPathDraft('');
      }
      await refreshActiveWorkspace?.();
      if (dialogSessionTokenRef.current !== opToken) return;
      notify(
        force ? '已强制移除托管 Worktree 并恢复默认目录' : '已移除托管 Worktree 并恢复默认目录'
      );
    } catch (err) {
      if (dialogSessionTokenRef.current !== opToken) return;
      if (isWorktreeErrorCode(err, 'worktree_dirty')) {
        setWorktreeDirtyConfirm(true);
        return;
      }
      setWorktreeDirtyConfirm(false);
      const msg = formatWorktreeError(err, '移除托管 Worktree 失败');
      setWorktreeError(msg);
      notify(msg);
    } finally {
      if (dialogSessionTokenRef.current === opToken) {
        setWorktreeBusy(false);
      }
    }
  };

  const handleSubmitBind = async () => {
    const trimmed = pathDraft.trim();
    if (!trimmed || busy || worktreeBusy) return;
    const opToken = dialogSessionTokenRef.current;
    setBusy(true);
    setError(null);
    try {
      if (scope === 'project' && project && bindProjectWorkspace) {
        const res = await bindProjectWorkspace(project.id, trimmed);
        if (dialogSessionTokenRef.current !== opToken) return;
        if (res.error) {
          setError(res.error);
          return;
        }
        closeWorkspaceBinding?.();
        return;
      }
      if (scope === 'session' && session && bindSessionWorkspace) {
        const res = await bindSessionWorkspace(session.id, trimmed);
        if (dialogSessionTokenRef.current !== opToken) return;
        if (res.error) {
          setError(res.error);
          return;
        }
        closeWorkspaceBinding?.();
      }
    } finally {
      if (dialogSessionTokenRef.current === opToken) {
        setBusy(false);
      }
    }
  };

  const handleUnbind = async () => {
    if (busy || worktreeBusy) return;
    const opToken = dialogSessionTokenRef.current;
    const targetScope = scope;
    setBusy(true);
    setError(null);
    try {
      if (targetScope === 'project' && project && unbindProjectWorkspace) {
        const res = await unbindProjectWorkspace(project.id);
        if (dialogSessionTokenRef.current !== opToken) return;
        if (!res.ok && res.error) {
          setError(res.error);
          return;
        }
        if (scopeRef.current === 'project') {
          setPathDraft('');
        }
        return;
      }
      if (targetScope === 'session' && session && unbindSessionWorkspace) {
        const res = await unbindSessionWorkspace(session.id);
        if (dialogSessionTokenRef.current !== opToken) return;
        if (!res.ok && res.error) {
          setError(res.error);
          return;
        }
        setWorktreeDirtyConfirm(false);
        setWorktreeError(null);
        if (scopeRef.current === 'session') {
          setPathDraft('');
        }
      }
    } finally {
      if (dialogSessionTokenRef.current === opToken) {
        setBusy(false);
      }
    }
  };

  return (
    <Dialog.Root
      open={open}
      onOpenChange={(next) => {
        if (!next) closeWorkspaceBinding?.();
      }}
    >
      <Dialog.Portal>
        <Dialog.Overlay
          className="eri-dialog-overlay fixed inset-0 z-40"
          style={{ backgroundColor: 'var(--bg-overlay)' }}
        />
        <Dialog.Content
          ref={contentRef}
          tabIndex={-1}
          onOpenAutoFocus={(e) => {
            e.preventDefault();
            contentRef.current?.focus();
          }}
          className="eri-dialog-content fixed left-1/2 top-1/2 z-50 flex max-h-[88vh] w-[520px] max-w-[92vw] -translate-x-1/2 -translate-y-1/2 flex-col overflow-hidden rounded-xl focus:outline-none"
          style={{
            backgroundColor: 'var(--bg-elevated)',
            border: '1px solid var(--border-default)',
            boxShadow: 'var(--shadow-popover)',
          }}
        >
          <div className="flex shrink-0 items-center justify-between px-5 py-3 eri-hairline-b">
            <div className="flex items-center gap-2">
              <FolderOpen size={16} style={{ color: 'var(--text-secondary)' }} />
              <Dialog.Title
                className="text-[14px] font-medium tracking-[-0.012em]"
                style={{ color: 'var(--text-primary)' }}
              >
                工作目录管理
              </Dialog.Title>
              <Dialog.Description className="sr-only">
                查看、绑定、切换或解绑项目默认目录、会话专用目录与托管 Git Worktree
              </Dialog.Description>
            </div>
            <Dialog.Close asChild>
              <button
                type="button"
                className="eri-pressable-icon inline-flex h-7 w-7 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
                style={{ color: 'var(--text-muted)' }}
                aria-label="关闭工作目录管理"
              >
                <X size={16} />
              </button>
            </Dialog.Close>
          </div>

          <div className="min-h-0 flex-1 overflow-y-auto">
            <WorkspaceBindingContent
              scope={scope}
              canSwitchScope={canSwitchScope}
              onScopeChange={handleScopeChange}
              project={project}
              session={session}
              projectStatus={projectStatus}
              sessionStatus={sessionStatus}
              sessionGitStatus={sessionGitStatus}
              isManagedWorktreeMissing={isManagedWorktreeMissing}
              worktreeBranchDraft={worktreeBranchDraft}
              onWorktreeBranchDraftChange={setWorktreeBranchDraft}
              worktreeBusy={worktreeBusy}
              worktreeError={worktreeError}
              worktreeDirtyConfirm={worktreeDirtyConfirm}
              onCreateWorktree={() => void handleCreateWorktree()}
              onRemoveWorktree={(force) => void handleRemoveWorktree(Boolean(force))}
              onCancelWorktreeForce={() => setWorktreeDirtyConfirm(false)}
              pathDraft={pathDraft}
              onPathDraftChange={setPathDraft}
              busy={busy}
              error={error}
              onSubmitBind={() => void handleSubmitBind()}
              onUnbind={() => void handleUnbind()}
            />
          </div>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
