import { Fragment, useEffect, useRef, useState, type FormEvent, type ReactNode } from 'react';
import * as Popover from '@radix-ui/react-popover';
import {
  AlertTriangle,
  ChevronDown,
  Folder,
  FolderGit2,
  FolderOpen,
  GitBranch,
  Trash2,
  Unlink2,
} from 'lucide-react';
import { fsApi, type FsApi } from '../api/fs';
import { getProjectGitStatus } from '../api/git';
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
import { LocalDirBrowser, resolveHostDirPath } from './LocalDirBrowser';

export function formatCompactPath(path: string | null | undefined): string {
  if (!path) return '无目录';
  const normalized = path.replace(/\\/g, '/');
  const worktreeIdx = normalized.indexOf('.worktrees/');
  if (worktreeIdx !== -1) return normalized.slice(worktreeIdx);
  const parts = normalized.split('/').filter(Boolean);
  return parts.length <= 2 ? normalized : `…/${parts.slice(-2).join('/')}`;
}

function getPathBasename(path: string | null | undefined): string {
  if (!path) return '';
  const parts = path.replace(/\\/g, '/').split('/').filter(Boolean);
  return parts[parts.length - 1] ?? path;
}

function formatWorktreeBranch(gitStatus?: GitStatus): string {
  if (!gitStatus) return 'Worktree';
  if (gitStatus.branch) return gitStatus.branch;
  if (gitStatus.detached && gitStatus.head_sha) return `HEAD@${gitStatus.head_sha.slice(0, 7)}`;
  return 'Worktree';
}

export interface WorkspaceCapsuleDescriptor {
  visible: boolean;
  label: string;
  branchBadge?: string;
  tooltip: string;
  tone: 'neutral' | 'warning';
  kind: 'worktree' | 'session' | 'project' | 'scratch' | 'missing' | 'unbound';
  worktreeState: 'none' | 'clean' | 'dirty' | 'missing';
  clean: boolean;
  dirtyCount: number;
  defaultScope: 'project' | 'session';
}

export function describeWorkspaceCapsule(params: {
  status?: WorkspaceStatus;
  gitStatus?: GitStatus;
  sessionId?: string;
  knownManaged?: boolean;
  hasLiveSession?: boolean;
  hasProject: boolean;
}): WorkspaceCapsuleDescriptor {
  const { status, gitStatus, sessionId, knownManaged, hasProject } = params;
  const base = {
    visible: true,
    tone: 'neutral' as const,
    worktreeState: 'none' as const,
    clean: true,
    dirtyCount: 0,
  };

  if (status?.blocking_reason === 'dedicated_workspace_missing') {
    const missingPath = status.root_path || status.binding?.root_path || '';
    const isManaged = Boolean(
      sessionId && (knownManaged || isLikelyManagedWorktreePath(missingPath, sessionId))
    );
    return {
      ...base,
      label: isManaged ? 'Worktree 缺失' : '专用目录缺失',
      tooltip: isManaged
        ? `托管 Worktree 目录缺失${missingPath ? `：${missingPath}` : ''}（已拒绝回退主仓库，点击清理或重绑）`
        : `会话专用目录缺失${missingPath ? `：${missingPath}` : ''}（已拒绝回退，点击重绑或解绑）`,
      tone: 'warning',
      kind: 'missing',
      worktreeState: isManaged ? 'missing' : 'none',
      defaultScope: 'session',
    };
  }

  if (status?.blocking_reason === 'workspace_missing') {
    const missingPath = status.root_path || status.binding?.root_path || '';
    return {
      ...base,
      label: '项目目录缺失',
      tooltip: `项目默认目录缺失${missingPath ? `：${missingPath}` : ''}（点击重新绑定）`,
      tone: 'warning',
      kind: 'missing',
      defaultScope: 'project',
    };
  }

  if (status?.source === 'session' && status.dir_ready && gitStatus?.managed_worktree) {
    const branchBadge = formatWorktreeBranch(gitStatus);
    const dirtyCount = gitStatus.entries?.length ?? 0;
    const clean = Boolean(gitStatus.clean);
    const fullPath = status.root_path || gitStatus.root_path;
    const repoCandidate =
      gitStatus.repo_root && gitStatus.repo_root !== fullPath ? gitStatus.repo_root : '';
    const repoName = getPathBasename(repoCandidate);
    const slugOfBranch = branchBadge.replace(/[^a-zA-Z0-9_-]+/g, '-');
    const showDistinctRepo = Boolean(repoName && repoName !== branchBadge && repoName !== slugOfBranch);
    const stateNote = clean ? '工作区干净' : dirtyCount > 0 ? `${dirtyCount} 处未提交改动` : '存在未提交改动';
    return {
      ...base,
      label: showDistinctRepo ? repoName : branchBadge,
      branchBadge: showDistinctRepo ? branchBadge : undefined,
      tooltip: `托管 Worktree · ${branchBadge} · ${stateNote}${fullPath ? ` · ${fullPath}` : ''}`,
      kind: 'worktree',
      worktreeState: clean ? 'clean' : 'dirty',
      clean,
      dirtyCount,
      defaultScope: 'session',
    };
  }

  if (status?.source === 'session') {
    const branchBadge = status.dir_ready
      ? resolveNonWorktreeBranchBadge(gitStatus, status.root_path)
      : undefined;
    return {
      ...base,
      label: getPathBasename(status.root_path) || formatCompactPath(status.root_path),
      branchBadge,
      tooltip: branchBadge
        ? `会话专用目录 · ${branchBadge} · ${status.root_path}`
        : `会话专用目录 · ${status.root_path}`,
      kind: 'session',
      defaultScope: 'session',
    };
  }

  if (status?.source === 'project') {
    const branchBadge = status.dir_ready
      ? resolveNonWorktreeBranchBadge(gitStatus, status.root_path)
      : undefined;
    return {
      ...base,
      label: getPathBasename(status.root_path) || formatCompactPath(status.root_path),
      branchBadge,
      tooltip: branchBadge
        ? `项目默认目录 · ${branchBadge} · ${status.root_path}`
        : `项目默认目录 · ${status.root_path}`,
      kind: 'project',
      defaultScope: 'project',
    };
  }

  if (status?.source === 'scratch') {
    return {
      ...base,
      label: '无目录',
      tooltip: status.root_path
        ? `未绑定本地目录（当前使用临时草稿目录：${status.root_path}）`
        : '未绑定本地目录（点击绑定工作目录）',
      kind: 'scratch',
      defaultScope: hasProject ? 'project' : 'session',
    };
  }

  return {
    ...base,
    label: '无目录',
    tooltip: hasProject ? '未绑定目录，点击绑定项目目录' : '未绑定本地目录',
    kind: 'unbound',
    defaultScope: hasProject ? 'project' : 'session',
  };
}

interface LocalGitStatusCache {
  scopeKey: string;
  rootPath: string;
  status: GitStatus;
}

function matchGitStatusForRoot(
  gitStatus: GitStatus | undefined,
  expectedRootPath: string | undefined
): GitStatus | undefined {
  if (!gitStatus) return undefined;
  return !expectedRootPath || gitStatus.root_path === expectedRootPath ? gitStatus : undefined;
}

function resolveNonWorktreeBranchBadge(
  gitStatus: GitStatus | undefined,
  rootPath: string | undefined
): string | undefined {
  const matched = matchGitStatusForRoot(gitStatus, rootPath || undefined);
  if (!matched || matched.managed_worktree || !matched.is_git_repo) return undefined;
  if (!matched.branch && !(matched.detached && matched.head_sha)) return undefined;
  return formatWorktreeBranch(matched);
}

function renderSlashBreakPath(text: string): ReactNode {
  if (!text || !text.includes('/')) return text;
  const segments = text.split('/');
  return segments.map((seg, idx) =>
    idx < segments.length - 1 ? (
      <Fragment key={idx}>
        {seg}/{idx === 0 && seg === '' ? null : <wbr />}
      </Fragment>
    ) : (
      <Fragment key={idx}>{seg}</Fragment>
    )
  );
}

function describeEffectiveSummary(
  status?: WorkspaceStatus,
  gitStatus?: GitStatus,
  isManagedMissing = false
): { badge: string; path: string; isWarning: boolean } {
  if (!status) return { badge: '未绑定', path: '尚未绑定本机目录', isWarning: false };
  if (status.blocking_reason === 'dedicated_workspace_missing') {
    return {
      badge: isManagedMissing ? 'Worktree 缺失' : '专用目录缺失',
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
    const badge =
      status.dir_ready && gitStatus?.managed_worktree
        ? `Worktree · ${formatWorktreeBranch(gitStatus)}`
        : '会话专用目录';
    return { badge, path: status.root_path, isWarning: false };
  }
  if (status.source === 'project') {
    return { badge: '项目默认目录', path: status.root_path, isWarning: false };
  }
  if (status.source === 'scratch') {
    return {
      badge: '未绑定 · 草稿目录',
      path: status.root_path || '对话内文件操作将自动使用本机草稿目录',
      isWarning: false,
    };
  }
  return { badge: '未绑定', path: '当前未配置本机目录', isWarning: false };
}

function InlineBanner({
  tone,
  role = 'alert',
  testId,
  children,
}: {
  tone: 'warning' | 'danger';
  role?: 'alert' | 'status';
  testId?: string;
  children: ReactNode;
}) {
  const prefix = tone === 'warning' ? 'warning' : 'danger';
  return (
    <div
      data-testid={testId}
      role={role}
      className="rounded-md px-2.5 py-1.5 text-[12px]"
      style={{
        backgroundColor: `var(--status-${prefix}-bg)`,
        border: `1px solid var(--status-${prefix}-border)`,
        color: `var(--status-${prefix}-text)`,
      }}
    >
      {children}
    </div>
  );
}

export interface WorkspacePopoverBodyProps {
  editScope: 'project' | 'session';
  editingPath: boolean;
  bindingDrifted?: boolean;
  onSyncLatestBinding?: () => void;
  onToggleEditingPath: (editing: boolean) => void;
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
  onClearMissingDraft?: () => void;
  busy: boolean;
  error: string | null;
  onSubmitBind: () => void;
  onUnbind: () => void;
  fsClient?: FsApi;
}

export function WorkspacePopoverBody({
  editScope,
  editingPath,
  bindingDrifted = false,
  onSyncLatestBinding,
  onToggleEditingPath,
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
  onClearMissingDraft,
  busy,
  error,
  onSubmitBind,
  onUnbind,
  fsClient,
}: WorkspacePopoverBodyProps) {
  const isProjectScope = editScope === 'project';
  const hasExplicitBinding = isProjectScope
    ? Boolean(projectStatus?.bound)
    : Boolean(sessionStatus?.dedicated && sessionStatus?.bound);
  const isCurrentMissing = isProjectScope
    ? projectStatus?.blocking_reason === 'workspace_missing'
    : sessionStatus?.blocking_reason === 'dedicated_workspace_missing';

  const isManagedWorktreeActive = Boolean(
    session && sessionStatus?.source === 'session' && sessionStatus.dir_ready && sessionGitStatus?.managed_worktree
  );
  const showManagedMissingSection = Boolean(
    session && sessionStatus?.blocking_reason === 'dedicated_workspace_missing' && isManagedWorktreeMissing
  );
  const isLegacyManualDedicatedReady = Boolean(
    session &&
      sessionStatus?.dedicated &&
      sessionStatus.dir_ready &&
      !isManagedWorktreeActive &&
      !showManagedMissingSection
  );
  const canCreateManagedWorktree = Boolean(
    session && project && !sessionStatus?.dedicated && projectStatus?.bound && projectStatus.dir_ready && onCreateWorktree
  );
  const showWorktreeSection =
    isManagedWorktreeActive || showManagedMissingSection || canCreateManagedWorktree;

  const canEditPath = isProjectScope
    ? Boolean(project) && !isManagedWorktreeActive && !showManagedMissingSection && !isLegacyManualDedicatedReady
    : Boolean(session) && isCurrentMissing && !showManagedMissingSection;
  const showPathForm =
    bindingDrifted || (canEditPath && (!hasExplicitBinding || isCurrentMissing || editingPath));
  const showChangeToggle = !bindingDrifted && canEditPath && hasExplicitBinding && !isCurrentMissing;
  const showRecoveryUnbind = !bindingDrifted && hasExplicitBinding && isCurrentMissing;
  const showStandaloneNote = Boolean(
    session && !project && !isManagedWorktreeActive && !showManagedMissingSection && !isCurrentMissing && !isLegacyManualDedicatedReady
  );

  const activeWorktreeBranch = formatWorktreeBranch(sessionGitStatus);
  const dirtyEntryCount = sessionGitStatus?.entries?.length ?? 0;
  const effectiveSummary = session
    ? describeEffectiveSummary(sessionStatus, sessionGitStatus, isManagedWorktreeMissing)
    : describeEffectiveSummary(projectStatus);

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
      if (isManagedWorktreeActive) removeBtnRef.current?.focus();
    }
  }, [worktreeDirtyConfirm, isManagedWorktreeActive]);

  if (!project && !session) {
    return (
      <div className="px-3.5 py-3 text-[12px] leading-relaxed" style={{ color: 'var(--text-muted)' }}>
        发送首条消息或选择项目后，即可在此绑定本机工作目录或创建 Git Worktree。
      </div>
    );
  }

  return (
    <div className="flex flex-col">
      <div
        className={`px-3.5 py-2.5 ${showPathForm || showWorktreeSection ? 'eri-hairline-b' : ''} space-y-1.5`}
        style={{ backgroundColor: 'var(--bg-panel)' }}
        data-testid="workspace-effective-summary"
      >
        <div
          className="truncate text-[11.5px]"
          style={{ color: 'var(--text-muted)' }}
          title={session ? session.title : `项目 · ${project?.name ?? ''}`}
        >
          {session ? session.title : `项目 · ${project?.name ?? ''}`}
        </div>
        <div className="flex items-center justify-between gap-2 min-w-0">
          <span
            className="min-w-0 truncate text-[12px] font-medium"
            style={{ color: effectiveSummary.isWarning ? 'var(--status-warning-text)' : 'var(--text-secondary)' }}
            title={effectiveSummary.badge}
          >
            {effectiveSummary.badge}
          </span>
          {showChangeToggle && (
            <button
              type="button"
              data-testid="workspace-edit-path-toggle"
              disabled={anyBusy}
              onClick={() => onToggleEditingPath(!editingPath)}
              className="eri-pressable inline-flex h-6 shrink-0 items-center rounded px-1.5 text-[11.5px] whitespace-nowrap text-[var(--text-muted)] hover:bg-[var(--bg-hover)] hover:text-[var(--text-primary)]"
            >
              {editingPath ? '收起' : '更改'}
            </button>
          )}
        </div>
        <div
          className="font-mono text-[11.5px] leading-[1.55] break-words"
          style={{ color: effectiveSummary.isWarning ? 'var(--status-warning-text)' : 'var(--text-primary)' }}
        >
          {renderSlashBreakPath(effectiveSummary.path)}
        </div>
      </div>

      {showPathForm && (
        <form
          onSubmit={(e: FormEvent) => {
            e.preventDefault();
            onSubmitBind();
          }}
          className={`px-3.5 py-3 space-y-2.5 ${showWorktreeSection ? 'eri-hairline-b' : ''}`}
        >
          <label
            htmlFor="eri-workspace-root-path"
            className="block truncate text-[12px] font-medium"
            style={{ color: 'var(--text-primary)' }}
          >
            {isProjectScope
              ? isCurrentMissing
                ? '重新绑定项目目录'
                : editingPath
                  ? '更改项目目录'
                  : '绑定项目目录'
              : isCurrentMissing
                ? '重新绑定专用目录'
                : editingPath
                  ? '更改工作目录'
                  : '绑定工作目录'}
          </label>

          {bindingDrifted && (
            <InlineBanner tone="warning" role="status" testId="workspace-binding-drift-warning">
              <div className="flex items-center justify-between gap-2">
                <span className="min-w-0 break-words">
                  目录绑定状态已在后台更新，请确认最新状态后再保存。
                </span>
                {onSyncLatestBinding && (
                  <button
                    type="button"
                    data-testid="workspace-sync-latest-btn"
                    disabled={anyBusy}
                    onClick={onSyncLatestBinding}
                    className="eri-pressable inline-flex h-6 shrink-0 items-center rounded px-2 text-[11.5px] font-medium hover:bg-[var(--bg-hover)]"
                    style={{ border: '1px solid var(--status-warning-border)' }}
                  >
                    同步状态
                  </button>
                )}
              </div>
            </InlineBanner>
          )}

          {isCurrentMissing && !bindingDrifted && (
            <InlineBanner tone="warning" role="status">
              <div className="flex items-start gap-1.5">
                <AlertTriangle size={12} className="mt-0.5 shrink-0" />
                <span className="min-w-0 break-words">
                  {isProjectScope
                    ? '项目目录已缺失，请在下方重新选择有效本机目录或解绑恢复。'
                    : '会话专用目录缺失（已拒绝静默回退），请重新选择目录或解绑恢复。'}
                </span>
              </div>
            </InlineBanner>
          )}

          <LocalDirBrowser
            inputId="eri-workspace-root-path"
            initialPath={pathDraft || undefined}
            selectedPath={pathDraft}
            controlledPathInput={pathDraft}
            onPathInputChange={onPathDraftChange}
            onInitialFallback={onClearMissingDraft}
            onSelect={(sel) => onPathDraftChange(sel.path)}
            compact
            disabled={anyBusy || bindingDrifted}
            fsClient={fsClient}
          />

          {error && <InlineBanner tone="danger">{error}</InlineBanner>}

          <div className="flex items-center justify-between gap-2 pt-0.5">
            {showRecoveryUnbind ? (
              <button
                type="button"
                disabled={anyBusy}
                onClick={onUnbind}
                className="eri-pressable eri-text-action-danger inline-flex h-7 shrink-0 items-center gap-1 rounded px-2 text-[11.5px] whitespace-nowrap"
              >
                <Unlink2 size={12} />
                <span className="leading-none">
                  {isProjectScope ? '解绑项目目录' : '解绑专用目录'}
                </span>
              </button>
            ) : (
              <span className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
                点选目录后点击确认生效
              </span>
            )}

            <button
              type="submit"
              disabled={anyBusy || bindingDrifted || !pathDraft.trim()}
              className="eri-btn-primary inline-flex h-8 shrink-0 items-center justify-center rounded-md px-3 text-[12px] font-medium"
            >
              <span className="leading-none">
                {busy
                  ? '保存中...'
                  : isCurrentMissing
                    ? '重新绑定'
                    : hasExplicitBinding
                      ? '保存目录'
                      : '绑定目录'}
              </span>
            </button>
          </div>
        </form>
      )}

      {showStandaloneNote && (
        <div
          className="px-3.5 py-2.5 text-[12px] leading-relaxed eri-hairline-t"
          style={{ color: 'var(--text-muted)' }}
          data-testid="workspace-standalone-note"
        >
          当前为独立纯对话会话（临时草稿目录）。如需绑定本机目录或启用 Git Worktree，请从左栏「项目 +」新建项目或在空聊天页选择本地目录。
        </div>
      )}

      {isLegacyManualDedicatedReady && (
        <div
          className="px-3.5 py-2.5 text-[12px] leading-relaxed eri-hairline-t"
          style={{ color: 'var(--text-muted)' }}
          data-testid="workspace-legacy-dedicated-note"
        >
          该会话使用外部绑定的专用目录。常规工作流请通过项目主目录与托管 Git Worktree 管理工作区。
        </div>
      )}

      {isManagedWorktreeActive && (
        <div className="px-3.5 py-3 space-y-2" data-testid="worktree-active-section">
          <div className="flex items-center justify-between gap-2">
            <div className="flex items-center gap-1.5 text-[12px] font-medium" style={{ color: 'var(--text-primary)' }}>
              <GitBranch size={12} style={{ color: 'var(--text-secondary)' }} />
              <span>Git Worktree</span>
            </div>
            <span
              data-testid="worktree-active-branch"
              className="font-mono text-[11.5px] truncate max-w-[200px]"
              style={{ color: 'var(--text-secondary)' }}
              title={activeWorktreeBranch}
            >
              {activeWorktreeBranch}
            </span>
          </div>

          <div className="flex items-center justify-between gap-2">
            <span
              className="text-[11.5px]"
              style={{ color: sessionGitStatus?.clean ? 'var(--text-muted)' : 'var(--status-warning-text)' }}
            >
              {sessionGitStatus?.clean
                ? '工作区干净'
                : dirtyEntryCount > 0
                  ? `${dirtyEntryCount} 项未提交或未跟踪改动`
                  : '存在未提交或未跟踪改动'}
            </span>

            {!worktreeDirtyConfirm && (
              <button
                ref={removeBtnRef}
                type="button"
                data-testid="worktree-remove-btn"
                disabled={anyBusy}
                onClick={() => onRemoveWorktree?.(false)}
                className="eri-pressable eri-text-action-danger inline-flex h-6 items-center gap-1 rounded px-1.5 text-[11.5px] shrink-0"
              >
                <Trash2 size={12} />
                <span className="leading-none">{worktreeBusy ? '移除中...' : '移除 Worktree'}</span>
              </button>
            )}
          </div>

          {worktreeDirtyConfirm && (
            <InlineBanner tone="warning" testId="worktree-dirty-confirm">
              <div className="space-y-2">
                <div className="flex items-start gap-1.5">
                  <AlertTriangle size={12} className="mt-0.5 shrink-0" />
                  <span className="min-w-0 break-words">
                    存在未提交或未跟踪改动，强制移除将永久丢弃这些变更。确认继续吗？
                  </span>
                </div>
                <div className="flex items-center justify-end gap-1.5">
                  <button
                    ref={cancelForceBtnRef}
                    type="button"
                    data-testid="worktree-force-cancel-btn"
                    disabled={anyBusy}
                    onClick={() => {
                      restoreFocusToRemoveRef.current = true;
                      onCancelWorktreeForce?.();
                    }}
                    className="eri-pressable inline-flex h-6 items-center rounded px-2 text-[11.5px] text-[var(--text-secondary)] hover:bg-[var(--bg-hover)] hover:text-[var(--text-primary)]"
                  >
                    <span className="leading-none">取消</span>
                  </button>
                  <button
                    type="button"
                    data-testid="worktree-force-remove-btn"
                    disabled={anyBusy}
                    onClick={() => onRemoveWorktree?.(true)}
                    className="eri-pressable eri-btn-danger-soft inline-flex h-6 items-center gap-1 rounded px-2 text-[11.5px] font-medium"
                  >
                    <Trash2 size={12} />
                    <span className="leading-none">{worktreeBusy ? '移除中...' : '确认强制移除'}</span>
                  </button>
                </div>
              </div>
            </InlineBanner>
          )}

          {worktreeError && !worktreeDirtyConfirm && (
            <InlineBanner tone="danger" testId="worktree-error">
              {worktreeError}
            </InlineBanner>
          )}
        </div>
      )}

      {showManagedMissingSection && (
        <div className="px-3.5 py-3 space-y-2" data-testid="worktree-missing-section">
          <InlineBanner tone="warning" role="status" testId="worktree-missing-warning">
            <div className="flex items-start gap-1.5">
              <AlertTriangle size={12} className="mt-0.5 shrink-0" />
              <span className="min-w-0 break-words">
                托管 Worktree 目录已缺失，系统已拒绝静默回退到项目主仓库。
              </span>
            </div>
          </InlineBanner>

          {onRemoveWorktree && (
            <button
              type="button"
              data-testid="worktree-prune-remove-btn"
              disabled={anyBusy}
              onClick={() => onRemoveWorktree(false)}
              className="eri-pressable eri-text-action-danger inline-flex h-7 items-center gap-1.5 rounded-md px-2 text-[12px]"
            >
              <Trash2 size={12} />
              <span className="leading-none">{worktreeBusy ? '清理中...' : '清理并解绑 Worktree'}</span>
            </button>
          )}

          {worktreeError && (
            <InlineBanner tone="danger" testId="worktree-error">
              {worktreeError}
            </InlineBanner>
          )}
        </div>
      )}

      {canCreateManagedWorktree && (
        <form
          onSubmit={(e: FormEvent) => {
            e.preventDefault();
            onCreateWorktree?.();
          }}
          className="px-3.5 py-3 space-y-2"
          data-testid="worktree-create-section"
        >
          <div className="flex items-center gap-1.5 text-[12px] font-medium" style={{ color: 'var(--text-primary)' }}>
            <GitBranch size={12} style={{ color: 'var(--text-secondary)' }} />
            <span>Git Worktree 隔离</span>
          </div>

          <div className="flex items-center gap-1.5">
            <label htmlFor="eri-worktree-branch" className="sr-only">
              Worktree 分支名（可选）
            </label>
            <input
              id="eri-worktree-branch"
              data-testid="worktree-branch-input"
              type="text"
              value={worktreeBranchDraft}
              onChange={(e) => onWorktreeBranchDraftChange?.(e.target.value)}
              placeholder="分支名（留空自动生成）"
              disabled={anyBusy}
              autoComplete="off"
              spellCheck={false}
              className="eri-search-input h-8 flex-1 min-w-0 rounded-md px-2.5 font-mono text-[12px] outline-none"
            />
            <button
              type="submit"
              data-testid="worktree-create-btn"
              disabled={anyBusy}
              className="eri-pressable inline-flex h-8 shrink-0 items-center gap-1 rounded-md px-2.5 text-[12px] font-medium hover:bg-[var(--bg-hover)]"
              style={{ border: '1px solid var(--border-default)', color: 'var(--text-primary)' }}
            >
              <GitBranch size={12} />
              <span className="leading-none">{worktreeBusy ? '创建中...' : '新建 Worktree'}</span>
            </button>
          </div>

          {worktreeError && (
            <InlineBanner tone="danger" testId="worktree-error">
              {worktreeError}
            </InlineBanner>
          )}
        </form>
      )}
    </div>
  );
}

export function WorkspaceHeaderCapsule({
  gitStatusOverride,
  fsClient,
}: {
  gitStatusOverride?: GitStatus;
  fsClient?: FsApi;
} = {}) {
  const {
    runtimeCapabilities,
    projects,
    sessions,
    activeSession,
    draftProjectId,
    draftWorkspaceTarget,
    projectWorkspaces,
    sessionWorkspaces,
    sessionGitStatuses,
    workspaceRevision,
    workspaceDialogTarget,
    openWorkspaceBinding,
    closeWorkspaceBinding,
    bindProjectWorkspace,
    unbindProjectWorkspace,
    bindSessionWorkspace,
    unbindSessionWorkspace,
    refreshSessionWorkspace,
    refreshActiveWorkspace,
    isManagedWorktreeSession,
    refreshSessionWorktreeStatus,
    createSessionWorktree,
    removeSessionWorktree,
    notify,
  } = useWorkbench();

  const hasWorkspaceModule = Boolean(
    runtimeCapabilities?.modules?.includes('pkg/modules/workspace')
  );

  const [localTarget, setLocalTarget] = useState<WorkspaceBindingDialogTarget | null>(null);
  const localNonceRef = useRef(0);
  const isControlled = workspaceDialogTarget !== undefined;
  const activeTarget: WorkspaceBindingDialogTarget | null = isControlled
    ? workspaceDialogTarget
    : localTarget;

  const [localGitCache, setLocalGitCache] = useState<LocalGitStatusCache | undefined>(undefined);
  const contentRef = useRef<HTMLDivElement | null>(null);

  const resolveSessionGit = (sid: string, rootPath: string): GitStatus | undefined => {
    if (!sid) return undefined;
    const ctx = matchGitStatusForRoot(sessionGitStatuses?.[sid], rootPath || undefined);
    if (refreshSessionWorktreeStatus) return ctx;
    const cached =
      localGitCache && localGitCache.scopeKey === `session:${sid}` && localGitCache.rootPath === rootPath
        ? localGitCache.status
        : undefined;
    return ctx ?? cached;
  };

  const resolveProjectGit = (pid: string, rootPath: string): GitStatus | undefined => {
    if (!pid) return undefined;
    return localGitCache && localGitCache.scopeKey === `project:${pid}` && localGitCache.rootPath === rootPath
      ? localGitCache.status
      : undefined;
  };

  const hasLiveSession = Boolean(activeSession.id);
  const activeSessionId = activeSession.id || '';
  const effectiveProjectId = hasLiveSession
    ? activeSession.projectId
    : draftProjectId || activeSession.projectId;
  const draftLocalDirStatus: WorkspaceStatus | undefined =
    !hasLiveSession &&
    draftWorkspaceTarget?.kind === 'local_dir' &&
    draftWorkspaceTarget.localDirPath
      ? {
          bound: true,
          source: 'project',
          root_path: draftWorkspaceTarget.localDirPath,
          dir_ready: true,
          dedicated: false,
          blocking_reason: '',
          binding: null,
        }
      : undefined;
  const effectiveStatus = hasLiveSession
    ? (sessionWorkspaces?.[activeSessionId] ?? activeSession.workspaceStatus)
    : effectiveProjectId
      ? (projectWorkspaces?.[effectiveProjectId] ?? activeSession.workspaceStatus)
      : draftLocalDirStatus;

  const inspectRootPath = effectiveStatus?.root_path ?? '';
  const shouldInspectSessionGit = Boolean(
    !gitStatusOverride &&
      hasWorkspaceModule &&
      activeSessionId &&
      effectiveStatus?.dir_ready &&
      !effectiveStatus.blocking_reason &&
      (effectiveStatus.source === 'session' ||
        (effectiveStatus.source === 'project' && Boolean(refreshSessionWorktreeStatus)))
  );
  const shouldInspectProjectGit = Boolean(
    !gitStatusOverride &&
      hasWorkspaceModule &&
      !activeSessionId &&
      effectiveProjectId &&
      Boolean(refreshSessionWorktreeStatus) &&
      effectiveStatus?.source === 'project' &&
      effectiveStatus.project_id === effectiveProjectId &&
      effectiveStatus.dir_ready &&
      !effectiveStatus.blocking_reason
  );
  const skipLocalGitFetch =
    !refreshSessionWorktreeStatus &&
    matchGitStatusForRoot(sessionGitStatuses?.[activeSessionId], inspectRootPath || undefined) !== undefined;

  useEffect(() => {
    if (shouldInspectSessionGit && activeSessionId) {
      if (refreshSessionWorktreeStatus) {
        void refreshSessionWorktreeStatus(activeSessionId);
        return;
      }
      if (skipLocalGitFetch) return;
      const ac = new AbortController();
      worktreeApi
        .getSessionGitStatus(activeSessionId, ac.signal)
        .then((res) => {
          if (!ac.signal.aborted) {
            setLocalGitCache({ scopeKey: `session:${activeSessionId}`, rootPath: inspectRootPath, status: res });
          }
        })
        .catch(() => {
          if (!ac.signal.aborted) setLocalGitCache(undefined);
        });
      return () => ac.abort();
    }
    if (shouldInspectProjectGit && effectiveProjectId) {
      const ac = new AbortController();
      getProjectGitStatus(effectiveProjectId, undefined, ac.signal)
        .then((res) => {
          if (!ac.signal.aborted) {
            setLocalGitCache({ scopeKey: `project:${effectiveProjectId}`, rootPath: inspectRootPath, status: res });
          }
        })
        .catch(() => {
          if (!ac.signal.aborted) setLocalGitCache(undefined);
        });
      return () => ac.abort();
    }
    setLocalGitCache(undefined);
  }, [
    shouldInspectSessionGit,
    shouldInspectProjectGit,
    activeSessionId,
    effectiveProjectId,
    inspectRootPath,
    workspaceRevision,
    skipLocalGitFetch,
    refreshSessionWorktreeStatus,
  ]);

  const activeGitStatus =
    gitStatusOverride ??
    (activeSessionId
      ? resolveSessionGit(activeSessionId, inspectRootPath)
      : resolveProjectGit(effectiveProjectId, inspectRootPath));
  const desc = describeWorkspaceCapsule({
    status: effectiveStatus,
    gitStatus: activeGitStatus,
    sessionId: activeSessionId || undefined,
    knownManaged: Boolean(
      gitStatusOverride?.managed_worktree ||
        (activeSessionId && isManagedWorktreeSession?.(activeSessionId))
    ),
    hasLiveSession,
    hasProject: Boolean(effectiveProjectId),
  });

  const rawSession = activeTarget?.sessionId
    ? (sessions.find((s) => s.id === activeTarget.sessionId) ??
      (activeSession.id === activeTarget.sessionId ? activeSession : undefined))
    : undefined;
  const targetProjectId = activeTarget?.projectId || rawSession?.projectId || '';
  const targetProject = targetProjectId ? projects.find((p) => p.id === targetProjectId) : undefined;
  const targetSession =
    rawSession && activeTarget?.projectId && rawSession.projectId !== activeTarget.projectId
      ? undefined
      : rawSession;

  const [editingPath, setEditingPath] = useState(false);
  const [lockedFormTarget, setLockedFormTarget] = useState<{
    scope: 'project' | 'session';
    targetId: string;
  } | null>(null);
  const [managedMissingRejected, setManagedMissingRejected] = useState(false);
  const [pathDraft, setPathDraft] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [worktreeBranchDraft, setWorktreeBranchDraft] = useState('');
  const [worktreeBusy, setWorktreeBusy] = useState(false);
  const [worktreeError, setWorktreeError] = useState<string | null>(null);
  const [worktreeDirtyConfirm, setWorktreeDirtyConfirm] = useState(false);
  const restoreFocusToContentRef = useRef(false);

  const targetProjectStatus = targetProject
    ? (projectWorkspaces?.[targetProject.id] ?? targetProject.workspaceStatus)
    : undefined;
  const targetSessionStatus = targetSession
    ? (sessionWorkspaces?.[targetSession.id] ?? targetSession.workspaceStatus)
    : undefined;
  const targetSessionGitStatus = targetSession
    ? resolveSessionGit(targetSession.id, targetSessionStatus?.root_path ?? '')
    : undefined;
  const isTargetManagedMissing = Boolean(
    !managedMissingRejected &&
      targetSession &&
      targetSessionStatus?.blocking_reason === 'dedicated_workspace_missing' &&
      (isManagedWorktreeSession?.(targetSession.id) ||
        isLikelyManagedWorktreePath(
          targetSessionStatus.root_path || targetSessionStatus.binding?.root_path,
          targetSession.id
        ))
  );
  const isTargetManagedWorktreeActive = Boolean(
    targetSession &&
      targetSessionStatus?.source === 'session' &&
      targetSessionStatus.dir_ready &&
      targetSessionGitStatus?.managed_worktree
  );
  const isTargetManualDedicatedMissing = Boolean(
    targetSession &&
      targetSessionStatus?.blocking_reason === 'dedicated_workspace_missing' &&
      !isTargetManagedMissing
  );
  const isTargetLegacyManualDedicatedReady = Boolean(
    targetSession &&
      targetSessionStatus?.dedicated &&
      targetSessionStatus.dir_ready &&
      !isTargetManagedWorktreeActive &&
      !isTargetManagedMissing
  );
  const derivedEditScope: 'project' | 'session' = isTargetManualDedicatedMissing
    ? 'session'
    : targetProject
      ? 'project'
      : 'session';
  const derivedTargetId =
    derivedEditScope === 'project' ? (targetProject?.id ?? '') : (targetSession?.id ?? '');
  const editScope = lockedFormTarget?.scope ?? derivedEditScope;
  const bindingDrifted = Boolean(
    lockedFormTarget &&
      (lockedFormTarget.scope !== derivedEditScope ||
        lockedFormTarget.targetId !== derivedTargetId ||
        isTargetManagedWorktreeActive ||
        isTargetManagedMissing ||
        isTargetLegacyManualDedicatedReady)
  );
  const popoverShowsBrowser = Boolean(
    bindingDrifted ||
      (editScope === 'project' &&
        targetProject &&
        !isTargetManagedWorktreeActive &&
        !isTargetManagedMissing &&
        !isTargetLegacyManualDedicatedReady &&
        (!targetProjectStatus?.bound ||
          targetProjectStatus.blocking_reason === 'workspace_missing' ||
          editingPath)) ||
      (editScope === 'session' && isTargetManualDedicatedMissing)
  );

  useEffect(() => {
    if (
      restoreFocusToContentRef.current &&
      activeTarget &&
      !isTargetManagedWorktreeActive &&
      !isTargetManagedMissing
    ) {
      restoreFocusToContentRef.current = false;
      contentRef.current?.focus();
    }
  }, [activeTarget, isTargetManagedWorktreeActive, isTargetManagedMissing]);

  const latestInitRef = useRef({
    target: activeTarget,
    editScope: derivedEditScope,
    session: targetSession,
    projectStatus: targetProjectStatus,
    sessionStatus: targetSessionStatus,
    sessionGitStatuses,
    refreshSessionWorkspace,
    refreshSessionWorktreeStatus,
    refreshActiveWorkspace,
  });
  latestInitRef.current = {
    target: activeTarget,
    editScope: derivedEditScope,
    session: targetSession,
    projectStatus: targetProjectStatus,
    sessionStatus: targetSessionStatus,
    sessionGitStatuses,
    refreshSessionWorkspace,
    refreshSessionWorktreeStatus,
    refreshActiveWorkspace,
  };

  const initKey = activeTarget
    ? `${activeTarget.openNonce ?? 'open'}:${activeTarget.scope}:${activeTarget.projectId ?? ''}:${activeTarget.sessionId ?? ''}`
    : null;
  const popoverSessionTokenRef = useRef(0);

  // Only re-seed draft/edit state when popover opens or retargets so SSE frames never clobber user input.
  useEffect(() => {
    popoverSessionTokenRef.current += 1;
    if (!initKey) return;
    const latest = latestInitRef.current;
    if (!latest.target) return;

    setEditingPath(false);
    setLockedFormTarget(null);
    setManagedMissingRejected(false);
    setError(null);
    setBusy(false);
    setWorktreeBranchDraft('');
    setWorktreeError(null);
    setWorktreeDirtyConfirm(false);
    setWorktreeBusy(false);
    setPathDraft(
      latest.editScope === 'project'
        ? (latest.projectStatus?.bound ? latest.projectStatus.root_path : '')
        : (latest.sessionStatus?.dedicated && latest.sessionStatus?.bound ? latest.sessionStatus.root_path : '')
    );

    let canceled = false;
    const ac = new AbortController();
    const refreshOnOpen = async () => {
      const refreshed = latest.refreshActiveWorkspace
        ? await latest.refreshActiveWorkspace()
        : latest.session && latest.refreshSessionWorkspace
          ? await latest.refreshSessionWorkspace(latest.session.id)
          : null;
      if (canceled || !latest.session) return;
      const nextStatus = refreshed ?? latest.sessionStatus;
      if (
        nextStatus?.dir_ready &&
        !nextStatus.blocking_reason &&
        (nextStatus.source === 'session' ||
          (nextStatus.source === 'project' && Boolean(latest.refreshSessionWorktreeStatus)))
      ) {
        if (latest.refreshSessionWorktreeStatus) {
          await latest.refreshSessionWorktreeStatus(latest.session.id);
        } else if (
          matchGitStatusForRoot(latest.sessionGitStatuses?.[latest.session.id], nextStatus.root_path || undefined) === undefined
        ) {
          try {
            const git = await worktreeApi.getSessionGitStatus(latest.session.id, ac.signal);
            if (!canceled && !ac.signal.aborted) {
              setLocalGitCache({ scopeKey: `session:${latest.session.id}`, rootPath: nextStatus.root_path || '', status: git });
            }
          } catch {
            if (!canceled && !ac.signal.aborted) setLocalGitCache(undefined);
          }
        }
      } else if (!latest.refreshSessionWorktreeStatus) {
        setLocalGitCache(undefined);
      }
    };
    void refreshOnOpen();
    return () => {
      canceled = true;
      ac.abort();
    };
  }, [initKey]);

  if (!hasWorkspaceModule) return null;

  const closePopover = () => {
    setLocalTarget(null);
    closeWorkspaceBinding?.();
  };

  const handleOpenChange = (nextOpen: boolean) => {
    if (!nextOpen) {
      closePopover();
      return;
    }
    const nextTarget: WorkspaceBindingDialogTarget = {
      scope: desc.defaultScope,
      projectId: effectiveProjectId || undefined,
      sessionId: hasLiveSession ? activeSessionId : undefined,
    };
    if (isControlled && openWorkspaceBinding) {
      openWorkspaceBinding(nextTarget);
    } else {
      setLocalTarget({ ...nextTarget, openNonce: ++localNonceRef.current });
      openWorkspaceBinding?.(nextTarget);
    }
  };

  const handleToggleEditingPath = (nextEditing: boolean) => {
    setEditingPath(nextEditing);
    setError(null);
    if (nextEditing) {
      setLockedFormTarget({ scope: derivedEditScope, targetId: derivedTargetId });
      setPathDraft(
        derivedEditScope === 'project'
          ? (targetProjectStatus?.bound ? targetProjectStatus.root_path : '')
          : (targetSessionStatus?.dedicated && targetSessionStatus?.bound ? targetSessionStatus.root_path : '')
      );
    } else {
      setLockedFormTarget(null);
    }
  };

  const handlePathDraftChange = (value: string) => {
    if (!lockedFormTarget) {
      setLockedFormTarget({ scope: derivedEditScope, targetId: derivedTargetId });
    }
    setPathDraft(value);
  };

  const handleSyncLatestBinding = () => {
    setLockedFormTarget(null);
    setEditingPath(false);
    setError(null);
    setPathDraft(
      derivedEditScope === 'project'
        ? (targetProjectStatus?.bound ? targetProjectStatus.root_path : '')
        : (targetSessionStatus?.dedicated && targetSessionStatus?.bound ? targetSessionStatus.root_path : '')
    );
  };

  const handleCreateWorktree = async () => {
    if (!targetSession || worktreeBusy || busy) return;
    const opToken = popoverSessionTokenRef.current;
    setWorktreeBusy(true);
    setWorktreeError(null);
    setWorktreeDirtyConfirm(false);
    const branch = worktreeBranchDraft.trim() || undefined;
    try {
      if (createSessionWorktree) {
        const res = await createSessionWorktree(targetSession.id, branch ? { branch } : {});
        if (popoverSessionTokenRef.current !== opToken) return;
        if (!res.ok) {
          setWorktreeError(res.error ?? '创建托管 Worktree 失败');
          return;
        }
      } else {
        const info = await worktreeApi.createSessionWorktree(targetSession.id, branch ? { branch } : {});
        if (popoverSessionTokenRef.current !== opToken) return;
        await refreshActiveWorkspace?.();
        if (popoverSessionTokenRef.current !== opToken) return;
        notify(`已创建托管 Worktree（${info.branch}）`);
      }
      setWorktreeBranchDraft('');
      closePopover();
    } catch (err) {
      if (popoverSessionTokenRef.current !== opToken) return;
      const msg = formatWorktreeError(err, '创建托管 Worktree 失败');
      setWorktreeError(msg);
      notify(msg);
    } finally {
      if (popoverSessionTokenRef.current === opToken) setWorktreeBusy(false);
    }
  };

  const handleRemoveWorktree = async (force = false) => {
    if (!targetSession || worktreeBusy || busy) return;
    const opToken = popoverSessionTokenRef.current;
    setWorktreeBusy(true);
    setWorktreeError(null);
    try {
      if (removeSessionWorktree) {
        const res = await removeSessionWorktree(targetSession.id, { force });
        if (popoverSessionTokenRef.current !== opToken) return;
        if (!res.ok) {
          if (res.dirty) {
            setWorktreeDirtyConfirm(true);
            return;
          }
          setWorktreeDirtyConfirm(false);
          if (res.code === 'worktree_not_managed') {
            setManagedMissingRejected(true);
            setLockedFormTarget(null);
            setWorktreeError(null);
            setError(res.error ?? '当前目录并非系统托管 Worktree，请重新绑定或解绑恢复。');
            return;
          }
          setWorktreeError(res.error ?? '移除托管 Worktree 失败');
          return;
        }
      } else {
        await worktreeApi.removeSessionWorktree(targetSession.id, { force });
        if (popoverSessionTokenRef.current !== opToken) return;
        setLocalGitCache(undefined);
        await refreshActiveWorkspace?.();
        if (popoverSessionTokenRef.current !== opToken) return;
        notify(force ? '已强制移除托管 Worktree 并恢复默认目录' : '已移除托管 Worktree 并恢复默认目录');
      }
      restoreFocusToContentRef.current = true;
      setWorktreeDirtyConfirm(false);
      setWorktreeBranchDraft('');
      setEditingPath(false);
      setLockedFormTarget(null);
    } catch (err) {
      if (popoverSessionTokenRef.current !== opToken) return;
      if (isWorktreeErrorCode(err, 'worktree_dirty')) {
        setWorktreeDirtyConfirm(true);
        return;
      }
      setWorktreeDirtyConfirm(false);
      const msg = formatWorktreeError(err, '移除托管 Worktree 失败');
      if (isWorktreeErrorCode(err, 'worktree_not_managed')) {
        setManagedMissingRejected(true);
        setLockedFormTarget(null);
        setWorktreeError(null);
        setError(msg);
        return;
      }
      setWorktreeError(msg);
      notify(msg);
    } finally {
      if (popoverSessionTokenRef.current === opToken) setWorktreeBusy(false);
    }
  };

  const handleSubmitBind = async () => {
    const trimmed = pathDraft.trim();
    if (!trimmed || busy || worktreeBusy || bindingDrifted) return;
    const opToken = popoverSessionTokenRef.current;
    const targetScope = lockedFormTarget?.scope ?? derivedEditScope;
    const targetId = lockedFormTarget?.targetId ?? derivedTargetId;
    if (!targetId) return;
    setBusy(true);
    setError(null);
    try {
      let resolvedPath = trimmed;
      if (trimmed === '~' || trimmed.startsWith('~/')) {
        const resolved = await resolveHostDirPath(trimmed, null, fsClient ?? fsApi);
        if (popoverSessionTokenRef.current !== opToken) return;
        if (!resolved.ok) {
          setError(resolved.error);
          return;
        }
        resolvedPath = resolved.selection.path;
        setPathDraft(resolvedPath);
      }
      const res =
        targetScope === 'project' && bindProjectWorkspace
          ? await bindProjectWorkspace(targetId, resolvedPath)
          : targetScope === 'session' && bindSessionWorkspace
            ? await bindSessionWorkspace(targetId, resolvedPath)
            : null;
      if (!res || popoverSessionTokenRef.current !== opToken) return;
      if (res.error) {
        setError(res.error);
        return;
      }
      closePopover();
    } finally {
      if (popoverSessionTokenRef.current === opToken) setBusy(false);
    }
  };

  const handleUnbind = async () => {
    if (busy || worktreeBusy || bindingDrifted) return;
    const opToken = popoverSessionTokenRef.current;
    const targetScope = lockedFormTarget?.scope ?? derivedEditScope;
    const targetId = lockedFormTarget?.targetId ?? derivedTargetId;
    if (!targetId) return;
    setBusy(true);
    setError(null);
    try {
      const res =
        targetScope === 'project' && unbindProjectWorkspace
          ? await unbindProjectWorkspace(targetId)
          : targetScope === 'session' && unbindSessionWorkspace
            ? await unbindSessionWorkspace(targetId)
            : null;
      if (!res || popoverSessionTokenRef.current !== opToken) return;
      if (!res.ok && res.error) {
        setError(res.error);
        return;
      }
      if (targetScope === 'session') {
        setWorktreeDirtyConfirm(false);
        setWorktreeError(null);
      }
      setEditingPath(false);
      setLockedFormTarget(null);
      setPathDraft('');
    } finally {
      if (popoverSessionTokenRef.current === opToken) setBusy(false);
    }
  };

  const Icon =
    desc.kind === 'missing'
      ? AlertTriangle
      : desc.kind === 'worktree'
        ? GitBranch
        : desc.kind === 'session'
          ? FolderGit2
          : desc.kind === 'project'
            ? FolderOpen
            : Folder;
  const isUnboundVisual = desc.kind === 'scratch' || desc.kind === 'unbound';

  return (
    <Popover.Root open={Boolean(activeTarget)} onOpenChange={handleOpenChange}>
      <Popover.Trigger asChild>
        <button
          type="button"
          data-testid="workspace-header-capsule"
          data-workspace-state={desc.kind}
          data-worktree-state={desc.worktreeState}
          className={`eri-pressable inline-flex h-6 items-center gap-1.5 rounded-md px-2 text-[12px] shrink-0 ${
            desc.tone === 'warning' ? 'eri-capsule-warning' : 'eri-capsule-neutral'
          }`}
          title={desc.tooltip}
          aria-label={
            desc.branchBadge
              ? `工作目录：${desc.label}，分支 ${desc.branchBadge}${desc.clean ? '' : '（有未提交改动）'}`
              : `工作目录：${desc.label}`
          }
        >
          <Icon size={12} className="shrink-0" />
          <span
            className={`${desc.branchBadge ? 'max-w-[110px]' : 'max-w-[190px]'} truncate leading-none ${
              desc.kind === 'project' ||
              desc.kind === 'session' ||
              (desc.kind === 'worktree' && !desc.branchBadge)
                ? 'font-mono text-[11.5px]'
                : ''
            }`}
            style={
              isUnboundVisual
                ? { color: 'var(--text-muted)' }
                : desc.tone === 'neutral'
                  ? { color: 'var(--text-primary)' }
                  : undefined
            }
          >
            {desc.label}
          </span>

          {desc.branchBadge && (
            <>
              <span style={{ color: 'var(--text-faint)' }} aria-hidden="true">
                ·
              </span>
              <span
                data-testid="workspace-branch-badge"
                className="font-mono text-[11.5px] max-w-[130px] truncate leading-none"
                style={{ color: 'var(--text-secondary)' }}
              >
                {desc.branchBadge}
              </span>
            </>
          )}

          {desc.worktreeState === 'dirty' && (
            <span
              data-testid="worktree-dirty-dot"
              className="h-1.5 w-1.5 rounded-full shrink-0"
              style={{ backgroundColor: 'var(--status-warning-text)' }}
              aria-hidden="true"
            />
          )}

          <ChevronDown
            size={12}
            className="eri-chevron eri-chevron-flip shrink-0"
            style={{ color: desc.tone === 'warning' ? 'currentColor' : 'var(--text-muted)' }}
          />
        </button>
      </Popover.Trigger>

      <Popover.Portal>
        <Popover.Content
          ref={contentRef}
          tabIndex={-1}
          align="start"
          sideOffset={6}
          collisionPadding={12}
          onOpenAutoFocus={(e) => {
            e.preventDefault();
            contentRef.current?.focus();
          }}
          className={`eri-popover-surface ${
            popoverShowsBrowser ? 'w-[456px]' : 'w-[368px]'
          } max-w-[92vw] max-h-[82vh] overflow-y-auto focus:outline-none`}
          aria-label="工作目录与 Worktree"
        >
          <WorkspacePopoverBody
            editScope={editScope}
            editingPath={editingPath}
            bindingDrifted={bindingDrifted}
            onSyncLatestBinding={handleSyncLatestBinding}
            onToggleEditingPath={handleToggleEditingPath}
            project={targetProject}
            session={targetSession}
            projectStatus={targetProjectStatus}
            sessionStatus={targetSessionStatus}
            sessionGitStatus={targetSessionGitStatus}
            isManagedWorktreeMissing={isTargetManagedMissing}
            worktreeBranchDraft={worktreeBranchDraft}
            onWorktreeBranchDraftChange={setWorktreeBranchDraft}
            worktreeBusy={worktreeBusy}
            worktreeError={worktreeError}
            worktreeDirtyConfirm={worktreeDirtyConfirm}
            onCreateWorktree={() => void handleCreateWorktree()}
            onRemoveWorktree={(force) => void handleRemoveWorktree(Boolean(force))}
            onCancelWorktreeForce={() => setWorktreeDirtyConfirm(false)}
            pathDraft={pathDraft}
            onPathDraftChange={handlePathDraftChange}
            onClearMissingDraft={() => setPathDraft('')}
            busy={busy}
            error={error}
            onSubmitBind={() => void handleSubmitBind()}
            onUnbind={() => void handleUnbind()}
            fsClient={fsClient}
          />
        </Popover.Content>
      </Popover.Portal>
    </Popover.Root>
  );
}
