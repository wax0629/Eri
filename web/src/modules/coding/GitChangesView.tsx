import { useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { File as PierreFile, MultiFileDiff } from '@pierre/diffs/react';
import type { FileContents } from '@pierre/diffs';
import {
  AlertTriangle,
  ArrowRight,
  ChevronRight,
  Folder,
  GitBranch,
  List,
  RefreshCw,
} from 'lucide-react';
import {
  getGitApiErrorCode,
  type GitApi,
  type GitDiff,
  type GitStatus,
} from '../../api/git';
import type { WorkspaceStatus } from '../../api/types';
import { formatCompactPath } from '../../shell/WorkspaceControls';
import type { ThemeMode } from '../../types/eri';
import { PanelEmpty } from '../PanelState';
import {
  buildGitChangeGroups,
  formatGitBranchLabel,
  formatGitErrorMessage,
  formatGitShortSha,
  resolveGitDiffRenderMode,
  splitRelativePath,
  type FilesBrowseTarget,
  type GitChangeGroupKey,
} from './filesModel';
import {
  createPierreDiffOptions,
  createPierreFileOptions,
  getPierreDiffHostStyle,
} from './pierreTheme';

export interface GitChangesViewProps {
  browseTarget: FilesBrowseTarget;
  theme: ThemeMode;
  diffStyle: 'unified' | 'split';
  wrapLines: boolean;
  workspaceRevision: number;
  gitApi: GitApi;
  refreshActiveWorkspace?: () => Promise<WorkspaceStatus | null>;
  onOpenBindDialog?: (preferredScope?: 'project' | 'session') => void;
  onOpenFileInTree?: (path: string) => void;
  onCanToggleDiffStyleChange?: (canToggle: boolean) => void;
}

type GitStatusFailureKind =
  | 'not_git_repo'
  | 'git_unavailable'
  | 'dedicated_workspace_missing'
  | 'workspace_missing'
  | 'error';

interface GitStatusFailure {
  kind: GitStatusFailureKind;
  message: string;
  fetchKey: string;
}

function trimSingleTrailingNewline(text: string): string {
  return text.endsWith('\n') ? text.slice(0, -1) : text;
}

function getGitBadgeColor(badge: string): string {
  switch (badge) {
    case 'A':
    case '?':
      return 'var(--status-success-text)';
    case 'M':
    case 'T':
      return 'var(--status-warning-text)';
    case 'D':
    case 'U':
      return 'var(--status-danger-text)';
    case 'R':
    case 'C':
      return 'var(--status-info-text)';
    default:
      return 'var(--text-muted)';
  }
}

function GitNotice({
  testId,
  dataAttrs,
  icon,
  title,
  path,
  pathTitle,
  description,
  actions,
}: {
  testId: string;
  dataAttrs?: Record<string, string>;
  icon?: ReactNode;
  title?: string;
  path?: string;
  pathTitle?: string;
  description: string;
  actions?: ReactNode;
}) {
  return (
    <div
      data-testid={testId}
      {...dataAttrs}
      className="flex flex-1 flex-col items-center justify-center gap-3 px-6 text-center"
    >
      {icon}
      <div className="space-y-1 max-w-[300px]">
        {title && (
          <div className="text-[13px] font-medium" style={{ color: 'var(--text-primary)' }}>
            {title}
          </div>
        )}
        {path && (
          <div
            className="font-mono text-[11.5px] break-all"
            style={{ color: 'var(--text-muted)' }}
            title={pathTitle}
          >
            {path}
          </div>
        )}
        <p className="text-[12px] leading-relaxed" style={{ color: 'var(--text-muted)' }}>
          {description}
        </p>
      </div>
      {actions}
    </div>
  );
}

export function GitChangesView({
  browseTarget,
  theme,
  diffStyle,
  wrapLines,
  workspaceRevision,
  gitApi,
  refreshActiveWorkspace,
  onOpenBindDialog,
  onOpenFileInTree,
  onCanToggleDiffStyleChange,
}: GitChangesViewProps) {
  const [manualRefreshNonce, setManualRefreshNonce] = useState(0);
  const [statusState, setStatusState] = useState<{
    scopeKey: string;
    fetchKey: string;
    data: GitStatus;
  } | null>(null);
  const [statusLoading, setStatusLoading] = useState(false);
  const [statusFailure, setStatusFailure] = useState<GitStatusFailure | null>(null);

  const [collapsedGroups, setCollapsedGroups] = useState<Record<GitChangeGroupKey, boolean>>({
    staged: false,
    unstaged: false,
    untracked: false,
  });
  const [listOpen, setListOpen] = useState(false);
  const [selectedKey, setSelectedKey] = useState<string | null>(null);

  const [diffState, setDiffState] = useState<{
    scopeKey: string;
    fetchKey: string;
    itemKey: string;
    data: GitDiff;
  } | null>(null);
  const [diffLoading, setDiffLoading] = useState(false);
  const [diffError, setDiffError] = useState<string | null>(null);

  const targetKind = browseTarget.kind;
  const targetId =
    browseTarget.kind === 'session'
      ? browseTarget.sessionId
      : browseTarget.kind === 'project'
        ? browseTarget.projectId
        : '';
  const targetRootPath =
    browseTarget.kind === 'session' || browseTarget.kind === 'project'
      ? browseTarget.rootPath
      : '';
  const targetSource =
    browseTarget.kind === 'session' || browseTarget.kind === 'project'
      ? browseTarget.source
      : '';

  const statusScopeKey = `${targetKind}:${targetId}:${targetRootPath}:${targetSource}`;
  const statusFetchKey = `${statusScopeKey}:${workspaceRevision}:${manualRefreshNonce}`;

  useEffect(() => {
    setListOpen(false);
  }, [statusScopeKey]);
  const isStatusForCurrentScope =
    statusState !== null && statusState.scopeKey === statusScopeKey;
  const isStatusCurrent = statusState?.fetchKey === statusFetchKey;
  const isStatusFailureCurrent = statusFailure?.fetchKey === statusFetchKey;
  const status = isStatusForCurrentScope ? statusState.data : null;

  const statusReqSeqRef = useRef(0);
  useEffect(() => {
    const reqSeq = ++statusReqSeqRef.current;
    if (targetKind !== 'session' && targetKind !== 'project') {
      setStatusState(null);
      setStatusLoading(false);
      setStatusFailure(null);
      setDiffState(null);
      setDiffLoading(false);
      setDiffError(null);
      return;
    }

    const controller = new AbortController();
    let active = true;
    setStatusLoading(true);
    setStatusFailure(null);

    const req =
      targetKind === 'session'
        ? gitApi.getSessionGitStatus(targetId, controller.signal)
        : gitApi.getProjectGitStatus(targetId, undefined, controller.signal);

    void req
      .then((res) => {
        if (!active || reqSeq !== statusReqSeqRef.current) return;
        setStatusState({ scopeKey: statusScopeKey, fetchKey: statusFetchKey, data: res });
        setStatusLoading(false);
      })
      .catch(async (err) => {
        if (!active || reqSeq !== statusReqSeqRef.current || controller.signal.aborted) return;
        const code = getGitApiErrorCode(err);
        if (code === 'dedicated_workspace_missing' || code === 'workspace_missing') {
          setStatusState(null);
          setDiffState(null);
          const refreshed = refreshActiveWorkspace ? await refreshActiveWorkspace() : null;
          if (!active || reqSeq !== statusReqSeqRef.current) return;
          const transitioned =
            refreshed?.blocking_reason === 'workspace_missing' ||
            refreshed?.blocking_reason === 'dedicated_workspace_missing' ||
            refreshed?.blocking_reason === 'workspace_unbound';
          if (!transitioned) {
            setStatusLoading(false);
            setStatusFailure({
              kind: code,
              message: formatGitErrorMessage(err, '读取 Git 状态失败'),
              fetchKey: statusFetchKey,
            });
          }
          return;
        }
        if (code === 'not_git_repo' || code === 'git_unavailable') {
          setStatusState(null);
          setDiffState(null);
          setStatusLoading(false);
          setStatusFailure({
            kind: code,
            message: formatGitErrorMessage(err, '读取 Git 状态失败'),
            fetchKey: statusFetchKey,
          });
          return;
        }
        setStatusLoading(false);
        setStatusFailure({
          kind: 'error',
          message: formatGitErrorMessage(err, '读取 Git 状态失败'),
          fetchKey: statusFetchKey,
        });
      });

    return () => {
      active = false;
      controller.abort();
    };
  }, [targetKind, targetId, statusScopeKey, statusFetchKey, gitApi, refreshActiveWorkspace]);

  const groups = useMemo(
    () => (status?.is_git_repo ? buildGitChangeGroups(status.entries ?? []) : []),
    [status],
  );
  const allItems = useMemo(() => groups.flatMap((group) => group.items), [groups]);

  const activeItem = useMemo(() => {
    if (selectedKey) {
      const matched = allItems.find((item) => item.key === selectedKey);
      if (matched) return matched;
    }
    return allItems[0] ?? null;
  }, [selectedKey, allItems]);

  const activeItemKey = activeItem?.key ?? '';
  const activeItemPath = activeItem?.path ?? '';
  const activeItemStaged = activeItem?.staged ?? false;
  const diffFetchKey = activeItemKey ? `${statusFetchKey}:${activeItemKey}` : '';

  const isDiffForActiveItem =
    diffState !== null &&
    activeItemKey !== '' &&
    diffState.scopeKey === statusScopeKey &&
    diffState.itemKey === activeItemKey;
  const activeDiff = isDiffForActiveItem ? diffState.data : null;

  const diffReqSeqRef = useRef(0);
  const diffStateRef = useRef(diffState);
  diffStateRef.current = diffState;
  useEffect(() => {
    const reqSeq = ++diffReqSeqRef.current;
    if (
      (targetKind !== 'session' && targetKind !== 'project') ||
      !activeItemKey ||
      !status?.is_git_repo
    ) {
      setDiffState(null);
      setDiffLoading(false);
      setDiffError(null);
      return;
    }
    if (!isStatusCurrent) {
      setDiffLoading(false);
      if (!isStatusForCurrentScope) {
        setDiffState(null);
        setDiffError(null);
        return;
      }
      // Wait while status refresh is in flight; on transient status error keep cached diff
      // for the active item while allowing clicks on other items to fetch fresh diffs.
      const hasCachedDiffForActiveItem =
        diffStateRef.current !== null &&
        diffStateRef.current.scopeKey === statusScopeKey &&
        diffStateRef.current.itemKey === activeItemKey;
      if (!isStatusFailureCurrent || hasCachedDiffForActiveItem) {
        return;
      }
    }

    const controller = new AbortController();
    let active = true;
    setDiffLoading(true);
    setDiffError(null);

    const req =
      targetKind === 'session'
        ? gitApi.getSessionGitDiff(
            targetId,
            { path: activeItemPath, staged: activeItemStaged },
            controller.signal,
          )
        : gitApi.getProjectGitDiff(
            targetId,
            { path: activeItemPath, staged: activeItemStaged },
            controller.signal,
          );

    void req
      .then((res) => {
        if (!active || reqSeq !== diffReqSeqRef.current) return;
        setDiffState({
          scopeKey: statusScopeKey,
          fetchKey: diffFetchKey,
          itemKey: activeItemKey,
          data: res,
        });
        setDiffLoading(false);
      })
      .catch(async (err) => {
        if (!active || reqSeq !== diffReqSeqRef.current || controller.signal.aborted) return;
        const code = getGitApiErrorCode(err);
        if (code === 'dedicated_workspace_missing' || code === 'workspace_missing') {
          setStatusState(null);
          setDiffState(null);
          const refreshed = refreshActiveWorkspace ? await refreshActiveWorkspace() : null;
          if (!active || reqSeq !== diffReqSeqRef.current) return;
          const transitioned =
            refreshed?.blocking_reason === 'workspace_missing' ||
            refreshed?.blocking_reason === 'dedicated_workspace_missing' ||
            refreshed?.blocking_reason === 'workspace_unbound';
          if (!transitioned) {
            setDiffLoading(false);
            setStatusFailure({
              kind: code,
              message: formatGitErrorMessage(err, '读取文件 Diff 失败'),
              fetchKey: statusFetchKey,
            });
          }
          return;
        }
        if (code === 'not_git_repo' || code === 'git_unavailable') {
          setStatusState(null);
          setDiffState(null);
          setDiffLoading(false);
          setStatusFailure({
            kind: code,
            message: formatGitErrorMessage(err, '读取文件 Diff 失败'),
            fetchKey: statusFetchKey,
          });
          return;
        }
        setDiffLoading(false);
        setDiffState(null);
        setDiffError(formatGitErrorMessage(err, '读取文件 Diff 失败'));
      });

    return () => {
      active = false;
      controller.abort();
    };
  }, [
    targetKind,
    targetId,
    activeItemKey,
    activeItemPath,
    activeItemStaged,
    status?.is_git_repo,
    statusScopeKey,
    statusFetchKey,
    isStatusCurrent,
    isStatusFailureCurrent,
    isStatusForCurrentScope,
    diffFetchKey,
    gitApi,
    refreshActiveWorkspace,
  ]);

  const renderMode = useMemo(() => {
    if (!activeDiff || !activeItem) return null;
    return resolveGitDiffRenderMode(activeDiff, activeItem);
  }, [activeDiff, activeItem]);

  const canToggleDiffStyle = renderMode === 'diff';

  useEffect(() => {
    onCanToggleDiffStyleChange?.(canToggleDiffStyle);
  }, [canToggleDiffStyle, onCanToggleDiffStyleChange]);

  useEffect(() => {
    return () => {
      onCanToggleDiffStyleChange?.(false);
    };
  }, [onCanToggleDiffStyleChange]);

  const diffHostStyle = useMemo(
    () => getPierreDiffHostStyle(theme, { compact: false, surface: 'code' }),
    [theme],
  );

  const pierreFileOptions = useMemo(
    () =>
      createPierreFileOptions({
        theme,
        overflow: wrapLines ? 'wrap' : 'scroll',
        disableFileHeader: true,
      }),
    [theme, wrapLines],
  );

  const pierreDiffOptions = useMemo(
    () =>
      createPierreDiffOptions({
        theme,
        diffStyle,
        overflow: wrapLines ? 'wrap' : 'scroll',
        disableFileHeader: true,
      }),
    [theme, diffStyle, wrapLines],
  );

  const oldFile = useMemo<FileContents | null>(() => {
    if (!activeDiff || renderMode !== 'diff') return null;
    return {
      name: activeDiff.old_path || activeDiff.path,
      contents: activeDiff.old_content,
    };
  }, [activeDiff, renderMode]);

  const newFile = useMemo<FileContents | null>(() => {
    if (!activeDiff || (renderMode !== 'diff' && renderMode !== 'silent-file')) return null;
    return {
      name: activeDiff.path,
      contents:
        renderMode === 'silent-file'
          ? trimSingleTrailingNewline(activeDiff.new_content)
          : activeDiff.new_content,
    };
  }, [activeDiff, renderMode]);

  const triggerManualRefresh = () => {
    setManualRefreshNonce((n) => n + 1);
  };

  if (
    browseTarget.kind === 'missing' ||
    statusFailure?.kind === 'dedicated_workspace_missing' ||
    statusFailure?.kind === 'workspace_missing'
  ) {
    const isDedicatedMissing =
      browseTarget.kind === 'missing'
        ? browseTarget.reason === 'dedicated_workspace_missing'
        : statusFailure?.kind === 'dedicated_workspace_missing';
    const missingRootPath = browseTarget.kind === 'missing' ? browseTarget.rootPath : targetRootPath;

    return (
      <GitNotice
        testId="git-missing-workspace"
        dataAttrs={{
          'data-missing-reason': isDedicatedMissing
            ? 'dedicated_workspace_missing'
            : 'workspace_missing',
        }}
        icon={<AlertTriangle size={16} style={{ color: 'var(--status-warning-text)' }} />}
        title={isDedicatedMissing ? '会话专用目录在磁盘缺失' : '项目默认目录在磁盘缺失'}
        path={missingRootPath || undefined}
        description={
          isDedicatedMissing
            ? '已拒绝静默回退至项目主仓或默认目录，请重新绑定或解绑会话专用目录。'
            : '请重新绑定有效的本机目录，或解绑后改用会话草稿目录。'
        }
        actions={
          onOpenBindDialog && (
            <button
              type="button"
              onClick={() => onOpenBindDialog(isDedicatedMissing ? 'session' : 'project')}
              className="eri-btn-primary inline-flex h-8 items-center rounded-lg px-3 text-[12.5px] font-medium"
            >
              <span className="leading-none">
                {isDedicatedMissing ? '重绑或解绑目录' : '重新绑定目录'}
              </span>
            </button>
          )
        }
      />
    );
  }

  if (browseTarget.kind === 'unbound') {
    return (
      <GitNotice
        testId="git-unbound-workspace"
        icon={<Folder size={16} style={{ color: 'var(--text-muted)' }} />}
        title={browseTarget.projectId ? '当前项目尚未绑定默认目录' : '当前会话尚未创建'}
        description={
          browseTarget.projectId
            ? '绑定包含 Git 仓库的本机目录后，可在此查看分支状态与文件 Diff。'
            : '发送首条消息并绑定本地 Git 仓库后，可在此查看只读变更与 Diff。'
        }
        actions={
          browseTarget.projectId &&
          onOpenBindDialog && (
            <button
              type="button"
              onClick={() => onOpenBindDialog('project')}
              className="eri-btn-primary inline-flex h-8 items-center rounded-lg px-3 text-[12.5px] font-medium"
            >
              <span className="leading-none">绑定项目目录</span>
            </button>
          )
        }
      />
    );
  }

  if (statusFailure?.kind === 'git_unavailable') {
    return (
      <GitNotice
        testId="git-unavailable"
        icon={<AlertTriangle size={16} style={{ color: 'var(--status-warning-text)' }} />}
        title="本机未检测到可用 git"
        description="请确认系统 PATH 中已安装 git，然后点击重试。"
        actions={
          <button
            type="button"
            onClick={triggerManualRefresh}
            className="eri-text-action-accent inline-flex items-center gap-1.5 text-[12px] font-medium"
          >
            <RefreshCw size={12} />
            <span className="leading-none">重新检测</span>
          </button>
        }
      />
    );
  }

  if (statusLoading && !status && !statusFailure) {
    return <PanelEmpty>正在读取 Git 状态...</PanelEmpty>;
  }

  if (statusFailure?.kind === 'not_git_repo' || (status && !status.is_git_repo)) {
    const isScratch = targetSource === 'scratch';
    const displayPath = status?.root_path || targetRootPath;

    return (
      <GitNotice
        testId="git-not-repo"
        dataAttrs={{ 'data-git-reason': isScratch ? 'scratch' : 'not_git_repo' }}
        icon={
          isScratch ? (
            <Folder size={16} style={{ color: 'var(--text-muted)' }} />
          ) : (
            <GitBranch size={16} style={{ color: 'var(--text-muted)' }} />
          )
        }
        title={isScratch ? '当前处于会话草稿目录（scratch）' : '当前目录不是 Git 仓库'}
        path={!isScratch && displayPath ? formatCompactPath(displayPath) : undefined}
        pathTitle={displayPath || undefined}
        description={
          isScratch
            ? '草稿目录默认未关联 Git 仓库；绑定项目目录或本地仓库后可查看只读变更与 Diff。'
            : '仅对包含 .git 仓库的工作目录展示分支状态与只读 Diff 预览。'
        }
        actions={
          <div className="flex items-center gap-3">
            {isScratch && onOpenBindDialog && (
              <button
                type="button"
                onClick={() =>
                  onOpenBindDialog(browseTarget.projectId ? 'project' : 'session')
                }
                className="eri-btn-primary inline-flex h-8 items-center rounded-lg px-3 text-[12.5px] font-medium"
              >
                <span className="leading-none">
                  {browseTarget.projectId ? '绑定项目目录' : '绑定本地目录'}
                </span>
              </button>
            )}
            <button
              type="button"
              onClick={triggerManualRefresh}
              className="eri-text-action inline-flex items-center gap-1 text-[12px]"
            >
              <RefreshCw size={12} />
              <span className="leading-none">刷新</span>
            </button>
          </div>
        }
      />
    );
  }

  if (statusFailure && !status) {
    return (
      <GitNotice
        testId="git-status-error"
        description={statusFailure.message}
        actions={
          <button
            type="button"
            onClick={triggerManualRefresh}
            className="eri-text-action-accent inline-flex items-center gap-1 text-[12px] font-medium"
          >
            <RefreshCw size={12} />
            <span className="leading-none">重试</span>
          </button>
        }
      />
    );
  }

  if (!status) {
    return <PanelEmpty>暂无 Git 状态</PanelEmpty>;
  }

  const branchLabel = formatGitBranchLabel(status);
  const shortSha = formatGitShortSha(status.head_sha);
  const hasAheadBehind = status.ahead > 0 || status.behind > 0;
  const totalChanges = allItems.length;

  const branchTitle = status.managed_worktree
    ? `${branchLabel}（托管 Worktree）`
    : status.is_worktree
      ? `${branchLabel}（Worktree）`
      : branchLabel;

  const renderStatusHeader = (showReturnToDiff: boolean) => (
    <div
      data-testid="git-status-header"
      className="flex h-8.5 items-center justify-between gap-2 px-3 shrink-0 eri-hairline-b"
      style={{ backgroundColor: 'var(--bg-panel)' }}
    >
      <div className="flex items-center gap-2 min-w-0">
        <GitBranch size={12} className="shrink-0" style={{ color: 'var(--text-secondary)' }} />
        <span
          data-testid="git-branch-name"
          className="font-mono text-[12px] font-medium truncate"
          style={{ color: 'var(--text-primary)' }}
          title={branchTitle}
        >
          {branchLabel}
        </span>
        {shortSha && (
          <span
            data-testid="git-head-sha"
            className="font-mono text-[11.5px] tabular-nums shrink-0"
            style={{ color: 'var(--text-muted)' }}
            title={status.head_sha}
          >
            {shortSha}
          </span>
        )}
        {hasAheadBehind && (
          <span
            data-testid="git-ahead-behind"
            className="inline-flex items-center gap-1 font-mono text-[11.5px] tabular-nums shrink-0"
            style={{ color: 'var(--text-secondary)' }}
            title={`领先上游 ${status.ahead} 个提交，落后上游 ${status.behind} 个提交`}
          >
            {status.ahead > 0 && <span>↑{status.ahead}</span>}
            {status.behind > 0 && <span>↓{status.behind}</span>}
          </span>
        )}
      </div>

      <div className="flex items-center gap-1.5 shrink-0">
        {totalChanges > 0 && (
          <span
            className="font-mono text-[11px] tabular-nums"
            style={{ color: 'var(--text-muted)' }}
          >
            {totalChanges} 项
          </span>
        )}
        {showReturnToDiff && activeItem && (
          <button
            type="button"
            data-testid="git-back-to-diff"
            onClick={() => setListOpen(false)}
            className="eri-pressable eri-capsule-neutral inline-flex h-6 items-center gap-1 rounded-md px-2 text-[11.5px]"
            title={`返回 ${activeItem.path}`}
          >
            <span className="leading-none">返回 Diff</span>
            <ArrowRight size={12} className="shrink-0" />
          </button>
        )}
        <button
          type="button"
          onClick={triggerManualRefresh}
          className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded-md text-[var(--text-muted)] hover:bg-[var(--bg-hover)] hover:text-[var(--text-primary)]"
          title="刷新 Git 状态"
          aria-label="刷新 Git 状态"
        >
          <RefreshCw size={12} className={statusLoading ? 'animate-spin' : undefined} />
        </button>
      </div>
    </div>
  );

  return (
    <div data-testid="git-changes-view" className="flex flex-1 min-h-0 flex-col overflow-hidden">
      {groups.length === 0 ? (
        <>
          {renderStatusHeader(false)}
          {statusFailure && (
            <div
              className="px-3 py-1 text-[11.5px] shrink-0 eri-hairline-b"
              style={{ backgroundColor: 'var(--bg-panel)', color: 'var(--status-warning-text)' }}
            >
              {statusFailure.message}
            </div>
          )}
          <div data-testid="git-clean-state" className="flex flex-1 min-h-0">
            <PanelEmpty>工作区干净，暂无未提交变更</PanelEmpty>
          </div>
        </>
      ) : listOpen || !activeItem ? (
        <>
          {renderStatusHeader(true)}
          {statusFailure && (
            <div
              className="px-3 py-1 text-[11.5px] shrink-0 eri-hairline-b"
              style={{ backgroundColor: 'var(--bg-panel)', color: 'var(--status-warning-text)' }}
            >
              {statusFailure.message}
            </div>
          )}
          <div
            data-testid="git-change-list"
            className="flex flex-1 min-h-0 flex-col overflow-y-auto"
            style={{ backgroundColor: 'var(--bg-panel)' }}
          >
            {groups.map((group) => {
              const collapsed = collapsedGroups[group.key];
              return (
                <div key={group.key} data-testid={`git-group-${group.key}`}>
                  <button
                    type="button"
                    aria-expanded={!collapsed}
                    onClick={() =>
                      setCollapsedGroups((prev) => ({
                        ...prev,
                        [group.key]: !prev[group.key],
                      }))
                    }
                    className="eri-pressable flex w-full items-center justify-between gap-2 px-3 py-1.5 text-left hover:bg-[var(--bg-hover)]"
                  >
                    <span
                      className="inline-flex items-center gap-1.5 text-[11.5px] font-medium"
                      style={{ color: 'var(--text-muted)' }}
                    >
                      <ChevronRight
                        size={12}
                        className="eri-chevron shrink-0"
                        style={{ transform: collapsed ? 'rotate(0deg)' : 'rotate(90deg)' }}
                      />
                      <span className="leading-none">{group.label}</span>
                    </span>
                    <span
                      className="font-mono text-[11px] tabular-nums"
                      style={{ color: 'var(--text-muted)' }}
                    >
                      {group.items.length}
                    </span>
                  </button>

                  {!collapsed &&
                    group.items.map((item) => {
                      const selected = item.key === activeItem?.key;
                      const { dir, base } = splitRelativePath(item.path);
                      const tooltip = item.oldPath
                        ? `${item.oldPath} → ${item.path} (${item.badgeLabel})`
                        : `${item.path} (${item.badgeLabel})`;

                      return (
                        <button
                          key={item.key}
                          type="button"
                          data-testid="git-change-item"
                          data-group={item.group}
                          data-path={item.path}
                          data-staged={String(item.staged)}
                          data-selected={selected ? 'true' : undefined}
                          onClick={() => {
                            setSelectedKey(item.key);
                            setListOpen(false);
                          }}
                          className="eri-pressable eri-selectable-row flex w-full items-center justify-between gap-2 pl-6 pr-3 py-1.5 text-left"
                          title={tooltip}
                        >
                          <div className="flex min-w-0 flex-1 items-baseline gap-1.5">
                            <span
                              className="font-mono text-[12px] truncate shrink-0 max-w-[68%]"
                              style={{
                                color: selected
                                  ? 'var(--text-primary)'
                                  : 'var(--text-secondary)',
                                fontWeight: selected ? 500 : 400,
                              }}
                            >
                              {base}
                            </span>
                            {dir && (
                              <span
                                className="font-mono text-[11px] truncate min-w-0"
                                style={{ color: 'var(--text-muted)' }}
                              >
                                {dir}
                              </span>
                            )}
                          </div>
                          <span
                            data-testid="git-change-badge"
                            className="shrink-0 font-mono text-[11px] font-medium tabular-nums"
                            style={{ color: getGitBadgeColor(item.badge) }}
                            aria-label={item.badgeLabel}
                          >
                            {item.badge}
                          </span>
                        </button>
                      );
                    })}
                </div>
              );
            })}
          </div>
        </>
      ) : (
        <div className="flex flex-1 min-h-0 flex-col overflow-hidden">
          <div
            data-testid="git-diff-subheader"
            className="flex h-8.5 items-center justify-between gap-2 px-3 shrink-0 eri-hairline-b"
            style={{ backgroundColor: 'var(--bg-panel)' }}
          >
            <div className="flex items-center gap-1.5 min-w-0">
              <button
                type="button"
                data-testid="git-toggle-list"
                onClick={() => setListOpen(true)}
                className="eri-pressable eri-text-action inline-flex h-6 shrink-0 items-center gap-1 rounded-md px-1.5 text-[12px] hover:bg-[var(--bg-hover)]"
                title={`${branchTitle}${shortSha ? ` · ${shortSha}` : ''} · 查看全部 ${totalChanges} 项变更`}
              >
                <List size={12} className="shrink-0" />
                <span className="tabular-nums leading-none">{totalChanges} 项变更</span>
              </button>

              <span
                className="h-3.5 w-[1px] shrink-0"
                style={{ backgroundColor: 'var(--border-subtle)' }}
                aria-hidden="true"
              />

              <div
                className="flex items-center gap-1.5 min-w-0"
                title={
                  activeDiff?.old_path
                    ? `${activeDiff.old_path} → ${activeItem.path}`
                    : activeItem.path
                }
              >
                <span className="shrink-0 text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
                  {activeItem.group === 'staged'
                    ? '已暂存'
                    : activeItem.group === 'untracked'
                      ? '未跟踪'
                      : '未暂存'}
                </span>
                <span className="shrink-0" style={{ color: 'var(--text-faint)' }} aria-hidden="true">
                  ·
                </span>
                <span
                  className="font-mono text-[12px] truncate min-w-0"
                  style={{ color: 'var(--text-primary)' }}
                >
                  {activeItem.path}
                </span>
              </div>
            </div>

            <div className="flex items-center gap-2 shrink-0 font-mono text-[11.5px] tabular-nums">
              {activeDiff &&
                !activeDiff.is_binary &&
                (activeDiff.added_lines > 0 || activeDiff.removed_lines > 0) && (
                  <span>
                    {activeDiff.added_lines > 0 && (
                      <span style={{ color: 'var(--diff-add-text)' }}>
                        +{activeDiff.added_lines}
                      </span>
                    )}
                    {activeDiff.removed_lines > 0 && (
                      <span
                        className={activeDiff.added_lines > 0 ? 'ml-1' : undefined}
                        style={{ color: 'var(--diff-del-text)' }}
                      >
                        -{activeDiff.removed_lines}
                      </span>
                    )}
                  </span>
                )}
              {onOpenFileInTree && activeDiff && !activeDiff.is_deleted && (
                <button
                  type="button"
                  onClick={() => onOpenFileInTree(activeItem.path)}
                  className="eri-text-action-accent font-sans text-[12px] font-medium whitespace-nowrap"
                >
                  打开文件
                </button>
              )}
              <button
                type="button"
                onClick={triggerManualRefresh}
                className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded-md text-[var(--text-muted)] hover:bg-[var(--bg-hover)] hover:text-[var(--text-primary)]"
                title="刷新 Git 状态"
                aria-label="刷新 Git 状态"
              >
                <RefreshCw size={12} className={statusLoading ? 'animate-spin' : undefined} />
              </button>
            </div>
          </div>

          {statusFailure && (
            <div
              className="px-3 py-1 text-[11.5px] shrink-0 eri-hairline-b"
              style={{ backgroundColor: 'var(--bg-panel)', color: 'var(--status-warning-text)' }}
            >
              {statusFailure.message}
            </div>
          )}

          {activeDiff?.truncated && (
            <div
              data-testid="git-diff-truncated"
              className="flex items-center gap-1.5 px-3 py-1.5 text-[11.5px] shrink-0 eri-hairline-b"
              style={{
                backgroundColor: 'var(--bg-panel)',
                color: 'var(--text-secondary)',
              }}
            >
              <AlertTriangle
                size={12}
                className="shrink-0"
                style={{ color: 'var(--status-warning-text)' }}
              />
              <span>
                文件内容或 Diff 超过单文件 1 MiB 预览预算，已按 UTF-8 边界截断展示
              </span>
            </div>
          )}

          {diffLoading && !activeDiff ? (
            <PanelEmpty>正在加载 Diff...</PanelEmpty>
          ) : diffError ? (
            <PanelEmpty>{diffError}</PanelEmpty>
          ) : !activeDiff || !renderMode ? (
            <PanelEmpty>选择变更文件查看 Diff</PanelEmpty>
          ) : renderMode === 'binary' ? (
            <div data-testid="git-diff-binary" className="flex flex-1 min-h-0">
              <PanelEmpty>二进制文件，暂不支持文本 Diff 预览</PanelEmpty>
            </div>
          ) : renderMode === 'empty-file' ? (
            <div data-testid="git-diff-empty-file" className="flex flex-1 min-h-0">
              <PanelEmpty>空文件（0 字节）</PanelEmpty>
            </div>
          ) : renderMode === 'deleted-empty' ? (
            <div data-testid="git-diff-deleted-empty" className="flex flex-1 min-h-0">
              <PanelEmpty>已删除空文件（0 字节）</PanelEmpty>
            </div>
          ) : renderMode === 'no-text-diff' ? (
            <div data-testid="git-diff-no-text" className="flex flex-1 min-h-0">
              <PanelEmpty>该文件暂无文本内容差异（可能仅发生权限或元数据变更）</PanelEmpty>
            </div>
          ) : (
            <div
              data-testid="git-diff-viewer"
              data-render-mode={renderMode === 'silent-file' ? 'file' : 'diff'}
              data-diff-style={renderMode === 'diff' ? diffStyle : undefined}
              className="flex-1 min-h-0 overflow-auto"
              style={{ backgroundColor: 'var(--bg-code)' }}
            >
              {renderMode === 'silent-file' && newFile ? (
                <PierreFile
                  file={newFile}
                  options={pierreFileOptions}
                  style={diffHostStyle}
                />
              ) : (
                oldFile &&
                newFile && (
                  <MultiFileDiff
                    oldFile={oldFile}
                    newFile={newFile}
                    options={pierreDiffOptions}
                    style={diffHostStyle}
                  />
                )
              )}
            </div>
          )}
        </div>
      )}
    </div>
  );
}
