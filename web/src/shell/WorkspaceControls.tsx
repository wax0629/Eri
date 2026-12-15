import { useEffect, useRef, useState, type FormEvent } from 'react';
import * as Dialog from '@radix-ui/react-dialog';
import {
  AlertTriangle,
  Folder,
  FolderGit2,
  FolderOpen,
  Unlink2,
  X,
} from 'lucide-react';
import type { WorkspaceStatus } from '../api/types';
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

export function WorkspaceHeaderCapsule() {
  const {
    runtimeCapabilities,
    activeSession,
    draftProjectId,
    projectWorkspaces,
    sessionWorkspaces,
    openWorkspaceBinding,
  } = useWorkbench();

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

function describeEffectiveSummary(status?: WorkspaceStatus): {
  badge: string;
  path: string;
  isWarning: boolean;
} {
  if (!status) {
    return { badge: '未绑定', path: '尚未加载工作目录状态', isWarning: false };
  }
  if (status.blocking_reason === 'dedicated_workspace_missing') {
    return {
      badge: '专用目录缺失',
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

  const effectiveSummary = session
    ? describeEffectiveSummary(sessionStatus)
    : describeEffectiveSummary(projectStatus);

  const handleSubmit = (e: FormEvent) => {
    e.preventDefault();
    onSubmitBind();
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

      {/* 绑定 / 切换 / 解绑表单 */}
      <form onSubmit={handleSubmit} className="px-5 py-4 space-y-4">
        <div className="space-y-1">
          <div className="text-[13px] font-medium" style={{ color: 'var(--text-primary)' }}>
            {isProjectScope
              ? `项目默认目录${project ? ` · ${project.name}` : ''}`
              : '会话专用目录（Worktree / 覆盖目录）'}
          </div>
          <p className="text-[12px] leading-relaxed" style={{ color: 'var(--text-muted)' }}>
            {isProjectScope
              ? '该项目下未设置专用目录的会话将自动使用此路径；未绑定时自动走本机草稿目录（scratch）。'
              : '仅对当前会话生效，优先于项目默认目录；若专用目录在磁盘缺失，系统不会静默回退。'}
          </p>
        </div>

        {isCurrentMissing && (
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
            disabled={busy}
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
                disabled={busy}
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
            disabled={busy || !pathDraft.trim()}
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

  const projectStatus = project ? projectWorkspaces?.[project.id] ?? project.workspaceStatus : undefined;
  const sessionStatus = session ? sessionWorkspaces?.[session.id] ?? session.workspaceStatus : undefined;

  const latestInitRef = useRef({
    target,
    project,
    session,
    projectStatus,
    sessionStatus,
  });
  latestInitRef.current = {
    target,
    project,
    session,
    projectStatus,
    sessionStatus,
  };

  const initKey = target
    ? `${target.openNonce ?? 'open'}:${target.scope}:${target.projectId ?? ''}:${target.sessionId ?? ''}`
    : null;

  useEffect(() => {
    if (!initKey) return;
    const {
      target: latestTarget,
      project: latestProject,
      session: latestSession,
      projectStatus: latestProjectStatus,
      sessionStatus: latestSessionStatus,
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
    const seedPath =
      initialScope === 'project'
        ? (latestProjectStatus?.bound ? latestProjectStatus.root_path : '')
        : (latestSessionStatus?.dedicated && latestSessionStatus?.bound
            ? latestSessionStatus.root_path
            : '');
    setPathDraft(seedPath);
  }, [initKey]);

  const handleScopeChange = (next: 'project' | 'session') => {
    setScope(next);
    setError(null);
    const seedPath =
      next === 'project'
        ? (projectStatus?.bound ? projectStatus.root_path : '')
        : (sessionStatus?.dedicated && sessionStatus?.bound ? sessionStatus.root_path : '');
    setPathDraft(seedPath);
  };

  const handleSubmitBind = async () => {
    const trimmed = pathDraft.trim();
    if (!trimmed || busy) return;
    setBusy(true);
    setError(null);
    try {
      if (scope === 'project' && project && bindProjectWorkspace) {
        const res = await bindProjectWorkspace(project.id, trimmed);
        if (res.error) {
          setError(res.error);
          return;
        }
        closeWorkspaceBinding?.();
        return;
      }
      if (scope === 'session' && session && bindSessionWorkspace) {
        const res = await bindSessionWorkspace(session.id, trimmed);
        if (res.error) {
          setError(res.error);
          return;
        }
        closeWorkspaceBinding?.();
      }
    } finally {
      setBusy(false);
    }
  };

  const handleUnbind = async () => {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      if (scope === 'project' && project && unbindProjectWorkspace) {
        const res = await unbindProjectWorkspace(project.id);
        if (!res.ok && res.error) {
          setError(res.error);
          return;
        }
        setPathDraft('');
        return;
      }
      if (scope === 'session' && session && unbindSessionWorkspace) {
        const res = await unbindSessionWorkspace(session.id);
        if (!res.ok && res.error) {
          setError(res.error);
          return;
        }
        setPathDraft('');
      }
    } finally {
      setBusy(false);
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
          className="eri-dialog-content fixed left-1/2 top-1/2 z-50 w-[520px] max-w-[92vw] -translate-x-1/2 -translate-y-1/2 overflow-hidden rounded-xl focus:outline-none"
          style={{
            backgroundColor: 'var(--bg-elevated)',
            border: '1px solid var(--border-default)',
            boxShadow: 'var(--shadow-popover)',
          }}
        >
          <div className="flex items-center justify-between px-5 py-3 eri-hairline-b">
            <div className="flex items-center gap-2">
              <FolderOpen size={16} style={{ color: 'var(--text-secondary)' }} />
              <Dialog.Title
                className="text-[14px] font-medium tracking-[-0.012em]"
                style={{ color: 'var(--text-primary)' }}
              >
                工作目录管理
              </Dialog.Title>
              <Dialog.Description className="sr-only">
                查看、绑定、切换或解绑项目默认目录与会话专用目录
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

          <WorkspaceBindingContent
            scope={scope}
            canSwitchScope={canSwitchScope}
            onScopeChange={handleScopeChange}
            project={project}
            session={session}
            projectStatus={projectStatus}
            sessionStatus={sessionStatus}
            pathDraft={pathDraft}
            onPathDraftChange={setPathDraft}
            busy={busy}
            error={error}
            onSubmitBind={() => void handleSubmitBind()}
            onUnbind={() => void handleUnbind()}
          />
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
