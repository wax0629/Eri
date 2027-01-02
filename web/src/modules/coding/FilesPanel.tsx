import { Suspense, lazy, useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import * as Popover from '@radix-ui/react-popover';
import { prepareFileTreeInput } from '@pierre/trees';
import { FileTree, useFileTree, useFileTreeSelector } from '@pierre/trees/react';
import { File as PierreFile, MultiFileDiff } from '@pierre/diffs/react';
import type { FileContents } from '@pierre/diffs';
import {
  AlertTriangle,
  ArrowLeft,
  ArrowRight,
  ChevronDown,
  Folder,
  RefreshCw,
  Search,
  X,
} from 'lucide-react';
import {
  api,
  ApiError,
  type ApiClient,
  type WorkspaceFileContent,
  type WorkspaceFiles,
} from '../../api/client';
import { gitApi as defaultGitApi, type GitApi } from '../../api/git';
import { PanelEmpty, PanelSkeleton } from '../PanelState';
import { SidebarViewControls } from '../../shell/packs/PackManager';
import { useWorkbench, type ActionDiff } from '../../types/eri';
import { formatApiError } from '../../shell/workbench/adapters';
import {
  buildFileTreeIndex,
  formatByteSize,
  getTreeRootLabel,
  mergeFileContentPages,
  normalizeFileLookupPath,
  resolveFilesBrowseTarget,
  splitRelativePath,
} from './filesModel';
import {
  createPierreDiffOptions,
  createPierreFileOptions,
  getPierreDiffHostStyle,
  getPierreTreeHostStyle,
} from './pierreTheme';

type FilesSubMode = 'tree-editor' | 'git-changes' | 'action-diffs';

const LIST_MAX_ENTRIES = 2000;
const READ_PAGE_LINES = 500;
const MAX_QUICK_SWITCH_MATCHES = 80;

const LazyGitChangesView = lazy(() =>
  import('./GitChangesView').then((m) => ({ default: m.GitChangesView }))
);

export type FilesWorkspaceApi = Pick<
  ApiClient,
  | 'listProjectWorkspaceFiles'
  | 'readProjectWorkspaceFileContent'
  | 'listSessionWorkspaceFiles'
  | 'readSessionWorkspaceFileContent'
>;

function getBasename(path: string): string {
  const parts = path.split('/');
  return parts[parts.length - 1] || path;
}

function trimSingleTrailingNewline(text: string): string {
  return text.endsWith('\n') ? text.slice(0, -1) : text;
}

type FileTreeModel = ReturnType<typeof useFileTree>['model'];

// Stable module-level primitive selectors prevent React 19 useSyncExternalStore render loops.
const selectPrimaryPath = (m: FileTreeModel): string | null =>
  m.getSelectedPaths()[0] ?? null;
const selectSearchValue = (m: FileTreeModel): string => m.getSearchValue();

function clearTreeModelSelection(
  model: FileTreeModel,
  preparedInput: ReturnType<typeof prepareFileTreeInput>
): void {
  const selected = [...model.getSelectedPaths()];
  if (selected.length === 0) return;
  let clearedViaHandle = true;
  for (const path of selected) {
    const handle = model.getItem(path) as { deselect?: () => void } | null;
    if (handle && typeof handle.deselect === 'function') {
      handle.deselect();
    } else {
      clearedViaHandle = false;
    }
  }
  if (!clearedViaHandle) {
    model.resetPaths({ preparedInput });
  }
}

function FilesNotice({
  testId,
  icon,
  title,
  path,
  description,
  actionLabel,
  onAction,
}: {
  testId: string;
  icon: ReactNode;
  title: string;
  path?: string;
  description: string;
  actionLabel?: string;
  onAction?: () => void;
}) {
  return (
    <div
      data-testid={testId}
      className="flex flex-1 flex-col items-center justify-center gap-3 px-6 text-center"
    >
      {icon}
      <div className="space-y-1 max-w-[300px]">
        <div className="text-[13px] font-medium" style={{ color: 'var(--text-primary)' }}>
          {title}
        </div>
        {path && (
          <div className="font-mono text-[11.5px] break-all" style={{ color: 'var(--text-muted)' }}>
            {path}
          </div>
        )}
        <p className="text-[12px] leading-relaxed" style={{ color: 'var(--text-muted)' }}>
          {description}
        </p>
      </div>
      {actionLabel && onAction && (
        <button
          type="button"
          onClick={onAction}
          className="eri-btn-primary inline-flex h-8 items-center rounded-lg px-3 text-[12.5px] font-medium"
        >
          <span className="leading-none">{actionLabel}</span>
        </button>
      )}
    </div>
  );
}

export interface FilesPanelProps {
  workspaceApi?: FilesWorkspaceApi;
  gitApi?: GitApi;
}

export function FilesPanel({
  workspaceApi = api,
  gitApi = defaultGitApi,
}: FilesPanelProps = {}) {
  const { activeSession, draftProjectId } = useWorkbench();
  const scopeKey = activeSession.id
    ? `session:${activeSession.id}`
    : `draft:${draftProjectId || activeSession.projectId || 'none'}`;
  return <SessionFiles key={scopeKey} workspaceApi={workspaceApi} gitApi={gitApi} />;
}

function SessionFiles({
  workspaceApi,
  gitApi,
}: {
  workspaceApi: FilesWorkspaceApi;
  gitApi: GitApi;
}) {
  const {
    theme,
    packs,
    enabledPacks,
    sidebarPrefs,
    activeSession,
    draftProjectId,
    activeMessages,
    projectWorkspaces,
    sessionWorkspaces,
    workspaceRevision = 0,
    refreshActiveWorkspace,
    openWorkspaceBinding,
    focusedDiffActionId,
    filesInspectRequest,
    consumeFilesInspectRequest,
    setFocusedDiffActionId,
  } = useWorkbench();

  const hasOuterSidebarTabBar = useMemo(() => {
    if (packs.length > 0) {
      const available = new Set<string>();
      for (const pack of packs) {
        if (!enabledPacks[pack.id] || !pack.sidebarViews) continue;
        for (const view of pack.sidebarViews) {
          available.add(view.id);
        }
      }
      const visibleIds = new Set<string>();
      for (const pref of sidebarPrefs) {
        if (pref.visible && available.has(pref.viewId)) {
          visibleIds.add(pref.viewId);
        }
      }
      for (const id of available) {
        if (!sidebarPrefs.some((p) => p.viewId === id)) {
          visibleIds.add(id);
        }
      }
      return visibleIds.size > 1;
    }
    return sidebarPrefs.filter((p) => p.visible && enabledPacks[p.packId]).length > 1;
  }, [packs, enabledPacks, sidebarPrefs]);

  const browseTarget = useMemo(
    () =>
      resolveFilesBrowseTarget({
        activeSession,
        draftProjectId,
        projectWorkspaces,
        sessionWorkspaces,
      }),
    [activeSession, draftProjectId, projectWorkspaces, sessionWorkspaces]
  );

  const actionDiffs = useMemo<ActionDiff[]>(() => {
    const byId = new Map<string, ActionDiff>();
    for (const msg of activeMessages) {
      for (const act of msg.actions ?? []) {
        if (act.diff) {
          byId.set(act.diff.actionId, act.diff);
        }
      }
    }
    return Array.from(byId.values());
  }, [activeMessages]);

  const [subMode, setSubMode] = useState<FilesSubMode>('tree-editor');
  const [treeBrowserOpen, setTreeBrowserOpen] = useState<boolean>(() => {
    if (!filesInspectRequest?.filePath) return true;
    return actionDiffs.some((d) => d.actionId === filesInspectRequest.actionId);
  });
  const [quickSwitcherOpen, setQuickSwitcherOpen] = useState(false);
  const [quickSwitchQuery, setQuickSwitchQuery] = useState('');
  const quickSwitchInputRef = useRef<HTMLInputElement | null>(null);
  const [actionSwitcherOpen, setActionSwitcherOpen] = useState(false);
  const [manualRefreshNonce, setManualRefreshNonce] = useState(0);

  const [listingState, setListingState] = useState<{
    fetchKey: string;
    data: WorkspaceFiles;
  } | null>(null);
  const [treeLoading, setTreeLoading] = useState(false);
  const [treeError, setTreeError] = useState<string | null>(null);

  const [selectedFilePath, setSelectedFilePath] = useState<string | null>(() =>
    filesInspectRequest?.filePath
      ? normalizeFileLookupPath(filesInspectRequest.filePath) || null
      : null
  );
  const [fileContent, setFileContent] = useState<WorkspaceFileContent | null>(null);
  const [contentLoading, setContentLoading] = useState(false);
  const [loadingMore, setLoadingMore] = useState(false);
  const [contentError, setContentError] = useState<string | null>(null);

  const [diffStyle, setDiffStyle] = useState<'unified' | 'split'>('unified');
  const [wrapLines, setWrapLines] = useState<boolean>(false);
  const [gitCanToggleDiffStyle, setGitCanToggleDiffStyle] = useState(false);

  const [selectedActionId, setSelectedActionId] = useState(focusedDiffActionId);

  useEffect(() => {
    if (!filesInspectRequest) return;
    const { actionId, filePath, nonce } = filesInspectRequest;
    const normalizedPath = normalizeFileLookupPath(filePath);
    if (actionDiffs.some((d) => d.actionId === actionId)) {
      setSubMode('action-diffs');
      setSelectedActionId(actionId);
      if (normalizedPath) setSelectedFilePath(normalizedPath);
      consumeFilesInspectRequest?.(nonce);
      return;
    }
    if (normalizedPath) {
      setSelectedFilePath(normalizedPath);
      setTreeBrowserOpen(false);
      setSubMode('tree-editor');
      consumeFilesInspectRequest?.(nonce);
    }
  }, [filesInspectRequest, actionDiffs, consumeFilesInspectRequest]);

  const listReqSeqRef = useRef(0);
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
  const listScopeKey = `${targetKind}:${targetId}:${targetRootPath}:${targetSource}`;
  const listFetchKey = `${listScopeKey}:${workspaceRevision}:${manualRefreshNonce}`;
  const isListingForCurrentScope =
    listingState !== null && listingState.fetchKey.startsWith(`${listScopeKey}:`);
  const isListingCurrent = listingState?.fetchKey === listFetchKey;
  const listing = isListingForCurrentScope ? listingState.data : null;

  useEffect(() => {
    if (targetKind !== 'session' && targetKind !== 'project') {
      setListingState(null);
      setTreeLoading(false);
      setTreeError(null);
      return;
    }

    const reqSeq = ++listReqSeqRef.current;
    let active = true;
    setTreeLoading(true);
    setTreeError(null);

    const requestPromise =
      targetKind === 'session'
        ? workspaceApi.listSessionWorkspaceFiles(targetId, {
            recursive: true,
            max_entries: LIST_MAX_ENTRIES,
          })
        : workspaceApi.listProjectWorkspaceFiles(targetId, {
            recursive: true,
            max_entries: LIST_MAX_ENTRIES,
          });

    void requestPromise
      .then((res) => {
        if (!active || reqSeq !== listReqSeqRef.current) return;
        setListingState({ fetchKey: listFetchKey, data: res });
        setTreeLoading(false);
      })
      .catch(async (err) => {
        if (!active || reqSeq !== listReqSeqRef.current) return;
        if (
          err instanceof ApiError &&
          (err.code === 'workspace_missing' || err.code === 'dedicated_workspace_missing')
        ) {
          setListingState(null);
          const refreshed = refreshActiveWorkspace ? await refreshActiveWorkspace() : null;
          if (!active || reqSeq !== listReqSeqRef.current) return;
          const transitioned =
            refreshed?.blocking_reason === 'workspace_missing' ||
            refreshed?.blocking_reason === 'dedicated_workspace_missing' ||
            refreshed?.blocking_reason === 'workspace_unbound';
          if (!transitioned) {
            setTreeLoading(false);
            setTreeError(formatApiError(err, '读取目录树失败'));
          }
          return;
        }
        setTreeLoading(false);
        setTreeError(formatApiError(err, '读取目录树失败'));
      });

    return () => {
      active = false;
    };
  }, [targetKind, targetId, listFetchKey, workspaceApi, refreshActiveWorkspace]);

  const treeIndex = useMemo(
    () => buildFileTreeIndex(listing?.entries ?? []),
    [listing?.entries]
  );
  const preparedInput = useMemo(
    () => prepareFileTreeInput(treeIndex.paths),
    [treeIndex.paths]
  );

  const activeFilePath = useMemo(() => {
    if (!selectedFilePath) return null;
    if (treeIndex.filesByPath.has(selectedFilePath)) {
      return selectedFilePath;
    }
    if (!isListingCurrent) {
      return selectedFilePath;
    }
    return null;
  }, [selectedFilePath, treeIndex.filesByPath, isListingCurrent]);

  const showTreeBrowser = treeBrowserOpen || !activeFilePath;
  const activeFileEntry = activeFilePath ? treeIndex.filesByPath.get(activeFilePath) : undefined;

  const allWorkspaceFilePaths = useMemo(
    () => Array.from(treeIndex.filesByPath.keys()),
    [treeIndex.filesByPath]
  );

  const quickSwitchMatches = useMemo(() => {
    const q = quickSwitchQuery.trim().toLowerCase();
    const filtered = q
      ? allWorkspaceFilePaths.filter((p) => p.toLowerCase().includes(q))
      : allWorkspaceFilePaths;
    return {
      items: filtered.slice(0, MAX_QUICK_SWITCH_MATCHES),
      hasMore: filtered.length > MAX_QUICK_SWITCH_MATCHES,
    };
  }, [allWorkspaceFilePaths, quickSwitchQuery]);

  const { model: treeModel } = useFileTree({
    preparedInput,
    icons: 'standard',
    density: 'compact',
    flattenEmptyDirectories: true,
    initialExpansion: 'open',
    initialSelectedPaths: [],
    fileTreeSearchMode: 'hide-non-matches',
    search: false,
  });

  const [, setTreeInputRevision] = useState(0);
  const previousInputRef = useRef(preparedInput);
  useEffect(() => {
    if (previousInputRef.current === preparedInput) return;
    previousInputRef.current = preparedInput;
    treeModel.resetPaths({ preparedInput });
    clearTreeModelSelection(treeModel, preparedInput);
    setTreeInputRevision((n) => n + 1);
  }, [treeModel, preparedInput]);

  const treePrimarySelectedPath = useFileTreeSelector(treeModel, selectPrimaryPath);
  const treeSearchValue = useFileTreeSelector(treeModel, selectSearchValue);

  useEffect(() => {
    if (treePrimarySelectedPath && treeIndex.filesByPath.has(treePrimarySelectedPath)) {
      setSelectedFilePath(treePrimarySelectedPath);
      setTreeBrowserOpen(false);
    }
  }, [treePrimarySelectedPath, treeIndex.filesByPath]);

  const handleBackToTree = useCallback(() => {
    setQuickSwitcherOpen(false);
    clearTreeModelSelection(treeModel, preparedInput);
    setTreeBrowserOpen(true);
  }, [treeModel, preparedInput]);

  // Wait for the current scope/revision listing before reading file content to avoid 404 races on dir switch.
  const contentReqSeqRef = useRef(0);
  useEffect(() => {
    const reqSeq = ++contentReqSeqRef.current;
    if (
      (targetKind !== 'session' && targetKind !== 'project') ||
      showTreeBrowser ||
      !activeFilePath
    ) {
      if (!activeFilePath) {
        setFileContent(null);
        setContentError(null);
      }
      setContentLoading(false);
      setLoadingMore(false);
      return;
    }
    if (!isListingCurrent) {
      setLoadingMore(false);
      if (!isListingForCurrentScope) {
        setFileContent(null);
        setContentError(null);
      }
      return;
    }

    let active = true;
    setContentLoading(true);
    setLoadingMore(false);
    setContentError(null);

    const requestPromise =
      targetKind === 'session'
        ? workspaceApi.readSessionWorkspaceFileContent(targetId, {
            path: activeFilePath,
            offset: 1,
            limit: READ_PAGE_LINES,
          })
        : workspaceApi.readProjectWorkspaceFileContent(targetId, {
            path: activeFilePath,
            offset: 1,
            limit: READ_PAGE_LINES,
          });

    void requestPromise
      .then((res) => {
        if (!active || reqSeq !== contentReqSeqRef.current) return;
        setFileContent(res);
        setContentLoading(false);
      })
      .catch((err) => {
        if (!active || reqSeq !== contentReqSeqRef.current) return;
        setContentLoading(false);
        setFileContent(null);
        setContentError(formatApiError(err, '读取文件内容失败'));
      });

    return () => {
      active = false;
    };
  }, [
    targetKind,
    targetId,
    showTreeBrowser,
    activeFilePath,
    isListingCurrent,
    isListingForCurrentScope,
    listFetchKey,
    workspaceApi,
  ]);

  const handleLoadMoreLines = useCallback(async () => {
    if (
      (targetKind !== 'session' && targetKind !== 'project') ||
      !activeFilePath ||
      !fileContent?.truncated ||
      !fileContent.next_offset ||
      loadingMore
    ) {
      return;
    }
    const reqSeq = contentReqSeqRef.current;
    const expectedVersion = fileContent.version;
    const expectedRelPath = fileContent.rel_path;
    const readPage = (offset: number) =>
      targetKind === 'session'
        ? workspaceApi.readSessionWorkspaceFileContent(targetId, {
            path: activeFilePath,
            offset,
            limit: READ_PAGE_LINES,
          })
        : workspaceApi.readProjectWorkspaceFileContent(targetId, {
            path: activeFilePath,
            offset,
            limit: READ_PAGE_LINES,
          });

    setLoadingMore(true);
    try {
      const nextPage = await readPage(fileContent.next_offset);
      if (reqSeq !== contentReqSeqRef.current) return;
      if (nextPage.version !== expectedVersion || nextPage.rel_path !== expectedRelPath) {
        const freshFirstPage = await readPage(1);
        if (reqSeq !== contentReqSeqRef.current) return;
        setFileContent(freshFirstPage);
        setContentError(null);
        return;
      }
      setFileContent((prev) => (prev ? mergeFileContentPages(prev, nextPage) : nextPage));
    } catch (err) {
      if (reqSeq !== contentReqSeqRef.current) return;
      setContentError(formatApiError(err, '续读文件内容失败'));
    } finally {
      if (reqSeq === contentReqSeqRef.current) {
        setLoadingMore(false);
      }
    }
  }, [targetKind, targetId, activeFilePath, fileContent, loadingMore, workspaceApi]);

  const openFileInReader = useCallback(
    (rawPath: string) => {
      const path = normalizeFileLookupPath(rawPath);
      if (!path) return;
      setSelectedFilePath(path);
      setTreeBrowserOpen(false);
      setQuickSwitcherOpen(false);
    },
    []
  );

  const handleOpenGitFileInTree = useCallback(
    (rawPath: string) => {
      const path = normalizeFileLookupPath(rawPath);
      if (!path) return;
      setSelectedFilePath(path);
      setTreeBrowserOpen(false);
      if (!treeIndex.filesByPath.has(path)) {
        setManualRefreshNonce((n) => n + 1);
      }
      setSubMode('tree-editor');
      setFocusedDiffActionId?.(null);
    },
    [treeIndex.filesByPath, setFocusedDiffActionId]
  );

  const treeHostStyle = useMemo(() => getPierreTreeHostStyle(theme), [theme]);
  const diffHostStyle = useMemo(
    () => getPierreDiffHostStyle(theme, { compact: false, surface: 'code' }),
    [theme]
  );

  const pierreFileOptions = useMemo(
    () =>
      createPierreFileOptions({
        theme,
        overflow: wrapLines ? 'wrap' : 'scroll',
        disableFileHeader: true,
      }),
    [theme, wrapLines]
  );

  const pierreDiffOptions = useMemo(
    () =>
      createPierreDiffOptions({
        theme,
        diffStyle,
        overflow: wrapLines ? 'wrap' : 'scroll',
        disableFileHeader: true,
      }),
    [theme, diffStyle, wrapLines]
  );

  const activeActionDiff =
    actionDiffs.find((d) => d.actionId === selectedActionId) ?? actionDiffs[0];
  const actionDiffUsesSilentFile = Boolean(activeActionDiff) && activeActionDiff!.oldContent.length === 0;

  const pierrePreviewFile = useMemo<FileContents | null>(() => {
    if (!fileContent) return null;
    return {
      name: fileContent.rel_path,
      contents: trimSingleTrailingNewline(fileContent.content),
    };
  }, [fileContent]);

  const actionOldFile = useMemo<FileContents | null>(() => {
    if (!activeActionDiff || actionDiffUsesSilentFile) return null;
    return {
      name: activeActionDiff.filePath,
      contents: activeActionDiff.oldContent,
    };
  }, [activeActionDiff, actionDiffUsesSilentFile]);

  const actionNewFile = useMemo<FileContents | null>(() => {
    if (!activeActionDiff) return null;
    return {
      name: activeActionDiff.filePath,
      contents: actionDiffUsesSilentFile
        ? trimSingleTrailingNewline(activeActionDiff.newContent)
        : activeActionDiff.newContent,
    };
  }, [activeActionDiff, actionDiffUsesSilentFile]);

  const rootMeta =
    browseTarget.kind === 'session' || browseTarget.kind === 'project'
      ? getTreeRootLabel(browseTarget, listing)
      : null;

  const handleOpenBindDialog = (preferredScope?: 'project' | 'session') => {
    if (!openWorkspaceBinding) return;
    if (browseTarget.kind === 'missing') {
      openWorkspaceBinding({
        scope:
          browseTarget.reason === 'dedicated_workspace_missing' ? 'session' : 'project',
        projectId: browseTarget.projectId || undefined,
        sessionId: browseTarget.sessionId || undefined,
      });
      return;
    }
    if (browseTarget.kind === 'unbound') {
      openWorkspaceBinding({
        scope: browseTarget.projectId ? 'project' : 'session',
        projectId: browseTarget.projectId || undefined,
        sessionId: browseTarget.sessionId || undefined,
      });
      return;
    }
    const { projectId } = browseTarget;
    const sessionId = browseTarget.kind === 'session' ? browseTarget.sessionId : undefined;
    openWorkspaceBinding({
      scope: preferredScope ?? (projectId ? 'project' : 'session'),
      projectId: projectId || undefined,
      sessionId,
    });
  };

  const canRefreshTree =
    subMode === 'tree-editor' &&
    (browseTarget.kind === 'session' || browseTarget.kind === 'project');

  return (
    <div className="flex h-full w-full flex-col overflow-hidden" data-testid="files-panel">
      <div
        className="flex h-9.5 items-center justify-between gap-2 px-3 shrink-0 eri-hairline-b"
        style={{ backgroundColor: 'var(--bg-panel)' }}
      >
        <div className="flex items-center gap-4 h-full min-w-0" role="tablist" aria-label="Files 子视图">
          {(
            [
              { id: 'tree-editor', label: '文件树' },
              { id: 'git-changes', label: 'Git 变更' },
              { id: 'action-diffs', label: '本轮改动' },
            ] as const
          ).map((tab) => {
            const active = subMode === tab.id;
            return (
              <button
                key={tab.id}
                type="button"
                role="tab"
                aria-selected={active}
                onClick={() => {
                  setSubMode(tab.id);
                  if (tab.id !== 'action-diffs') {
                    setFocusedDiffActionId?.(null);
                  }
                }}
                className="eri-pressable eri-tab-item relative inline-flex h-full items-center gap-1.5 text-[12.5px] shrink-0"
              >
                <span>{tab.label}</span>
                {active && (
                  <span
                    className="absolute bottom-0 left-0 right-0 h-[1.5px] rounded-full"
                    style={{ backgroundColor: 'var(--text-primary)' }}
                  />
                )}
              </button>
            );
          })}
        </div>

        <div className="flex items-center gap-1.5 shrink-0 font-mono text-[11.5px]">
          {canRefreshTree && (
            <button
              type="button"
              onClick={() => setManualRefreshNonce((n) => n + 1)}
              className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded-md text-[var(--text-muted)] hover:bg-[var(--bg-hover)] hover:text-[var(--text-primary)]"
              title="刷新目录树"
              aria-label="刷新目录树"
            >
              <RefreshCw size={12} className={treeLoading ? 'animate-spin' : undefined} />
            </button>
          )}
          {((subMode === 'action-diffs' && activeActionDiff && !actionDiffUsesSilentFile) ||
            (subMode === 'git-changes' && gitCanToggleDiffStyle)) && (
            <button
              type="button"
              onClick={() =>
                setDiffStyle((prev) => (prev === 'unified' ? 'split' : 'unified'))
              }
              className="eri-text-action px-1"
            >
              {diffStyle === 'unified' ? 'Split' : 'Unified'}
            </button>
          )}
          <button
            type="button"
            aria-pressed={wrapLines}
            onClick={() => setWrapLines((v) => !v)}
            className={`px-1 ${wrapLines ? 'eri-text-action-accent font-medium' : 'eri-text-action'}`}
          >
            Wrap
          </button>
          {!hasOuterSidebarTabBar && (
            <div className="ml-0.5 flex items-center font-sans">
              <SidebarViewControls placement="sidebar" />
            </div>
          )}
        </div>
      </div>

      {subMode === 'tree-editor' && browseTarget.kind === 'missing' && (
        <FilesNotice
          testId="files-missing-workspace"
          icon={<AlertTriangle size={16} style={{ color: 'var(--status-warning-text)' }} />}
          title={
            browseTarget.reason === 'dedicated_workspace_missing'
              ? '会话专用目录在磁盘缺失'
              : '项目默认目录在磁盘缺失'
          }
          path={browseTarget.rootPath || undefined}
          description={
            browseTarget.reason === 'dedicated_workspace_missing'
              ? '已拒绝静默回退至默认目录，请重新绑定或解绑会话专用目录。'
              : '请重新绑定有效的本机目录，或解绑后改用会话草稿目录。'
          }
          actionLabel={
            openWorkspaceBinding
              ? browseTarget.reason === 'dedicated_workspace_missing'
                ? '重绑或解绑目录'
                : '重新绑定目录'
              : undefined
          }
          onAction={openWorkspaceBinding ? () => handleOpenBindDialog() : undefined}
        />
      )}

      {subMode === 'tree-editor' && browseTarget.kind === 'unbound' && (
        <FilesNotice
          testId="files-unbound-workspace"
          icon={<Folder size={16} style={{ color: 'var(--text-muted)' }} />}
          title={browseTarget.projectId ? '当前项目尚未绑定默认目录' : '当前会话尚未创建'}
          description={
            browseTarget.projectId
              ? '发起对话后将自动启用本机草稿目录（scratch），也可以直接绑定项目目录。'
              : '发送首条消息后将自动启用会话草稿目录（scratch），随时可在顶栏切换本地目录。'
          }
          actionLabel={browseTarget.projectId && openWorkspaceBinding ? '绑定项目目录' : undefined}
          onAction={
            browseTarget.projectId && openWorkspaceBinding
              ? () => handleOpenBindDialog('project')
              : undefined
          }
        />
      )}

      {subMode === 'tree-editor' &&
        (browseTarget.kind === 'session' || browseTarget.kind === 'project') &&
        rootMeta && (
          <div className="flex flex-1 min-h-0 flex-col overflow-hidden">
            {rootMeta.isScratch && (
              <div
                data-testid="files-workspace-bar"
                data-workspace-source={browseTarget.source}
                className="flex h-8 items-center justify-between gap-2 px-3 shrink-0 eri-hairline-b"
                style={{ backgroundColor: 'var(--bg-panel)' }}
              >
                <div
                  className="flex items-center gap-1.5 min-w-0 text-[12px]"
                  title={rootMeta.fullPath || rootMeta.scopeLabel}
                >
                  <Folder size={12} className="shrink-0" style={{ color: 'var(--text-muted)' }} />
                  <span className="truncate" style={{ color: 'var(--text-secondary)' }}>
                    {rootMeta.scopeLabel}
                  </span>
                </div>

                {openWorkspaceBinding && (
                  <button
                    type="button"
                    onClick={() =>
                      handleOpenBindDialog(browseTarget.projectId ? 'project' : 'session')
                    }
                    className="eri-text-action-accent text-[12px] font-medium whitespace-nowrap shrink-0"
                  >
                    {browseTarget.projectId ? '绑定项目目录' : '绑定本地目录'}
                  </button>
                )}
              </div>
            )}

            {treeError ? (
              <PanelEmpty>{treeError}</PanelEmpty>
            ) : treeLoading && !listing ? (
              <PanelEmpty>正在加载目录树...</PanelEmpty>
            ) : treeIndex.paths.length === 0 ? (
              <PanelEmpty>
                {rootMeta.isScratch
                  ? '草稿目录当前为空；在对话中新建文件后将显示在此处'
                  : '当前工作区目录为空'}
              </PanelEmpty>
            ) : showTreeBrowser ? (
              <>
                <div
                  className="flex h-9 items-center justify-between gap-2 px-3 shrink-0 eri-hairline-b"
                  style={{ backgroundColor: 'var(--bg-panel)' }}
                >
                  <div className="relative flex-1 min-w-0">
                    <Search
                      size={12}
                      className="pointer-events-none absolute left-2 top-1/2 -translate-y-1/2"
                      style={{ color: 'var(--text-muted)' }}
                    />
                    <input
                      type="text"
                      value={treeSearchValue}
                      onChange={(e) => {
                        treeModel.setSearch(e.target.value);
                      }}
                      placeholder="搜索文件..."
                      className="eri-search-input h-6.5 w-full rounded-md pl-6.5 pr-7 text-[12px] outline-none"
                    />
                    {treeSearchValue && (
                      <button
                        type="button"
                        onClick={() => treeModel.closeSearch()}
                        className="eri-pressable-icon absolute right-0.5 top-1/2 -translate-y-1/2 inline-flex h-6 w-6 items-center justify-center rounded-md text-[var(--text-muted)] hover:bg-[var(--bg-hover)] hover:text-[var(--text-primary)]"
                        aria-label="清空搜索"
                      >
                        <X size={12} />
                      </button>
                    )}
                  </div>

                  {listing?.truncated && (
                    <span
                      data-testid="files-truncated-hint"
                      className="shrink-0 font-mono text-[11px] tabular-nums"
                      style={{ color: 'var(--text-muted)' }}
                      title={`目录条目较多，已展示前 ${listing.entries.length} 项`}
                    >
                      前 {listing.entries.length} 项
                    </span>
                  )}

                  {selectedFilePath && treeIndex.filesByPath.has(selectedFilePath) && (
                    <button
                      type="button"
                      data-testid="files-return-to-reader"
                      onClick={() => setTreeBrowserOpen(false)}
                      title={`返回 ${selectedFilePath}`}
                      className="eri-pressable eri-capsule-neutral inline-flex h-6 max-w-[168px] shrink-0 items-center gap-1 rounded-md px-2 text-[11.5px]"
                    >
                      <span className="truncate leading-none">
                        返回 {getBasename(selectedFilePath)}
                      </span>
                      <ArrowRight size={12} className="shrink-0" />
                    </button>
                  )}
                </div>

                <div
                  data-testid="files-tree-viewport"
                  className="flex-1 min-h-0 overflow-hidden py-1"
                  style={{ backgroundColor: 'var(--bg-panel)' }}
                >
                  <FileTree model={treeModel} className="h-full w-full" style={treeHostStyle} />
                </div>
              </>
            ) : (
              <>
                <div
                  data-testid="files-reader-header"
                  className="flex h-8.5 items-center justify-between gap-2 px-3 shrink-0 eri-hairline-b"
                  style={{ backgroundColor: 'var(--bg-panel)' }}
                >
                  <div className="flex min-w-0 flex-1 items-center gap-1.5">
                    <button
                      type="button"
                      data-testid="files-back-to-tree"
                      onClick={handleBackToTree}
                      className="eri-pressable eri-text-action inline-flex h-6 shrink-0 items-center gap-1 rounded-md px-1.5 text-[12px] hover:bg-[var(--bg-hover)]"
                      title="返回目录树"
                    >
                      <ArrowLeft size={12} className="shrink-0" />
                      <span className="leading-none">目录</span>
                    </button>

                    <span
                      className="h-3.5 w-[1px] shrink-0"
                      style={{ backgroundColor: 'var(--border-subtle)' }}
                      aria-hidden="true"
                    />

                    <Popover.Root
                      open={quickSwitcherOpen}
                      onOpenChange={(next) => {
                        setQuickSwitcherOpen(next);
                        if (next) setQuickSwitchQuery('');
                      }}
                    >
                      <Popover.Trigger asChild>
                        <button
                          type="button"
                          data-testid="files-quick-switcher-trigger"
                          title={activeFilePath}
                          className="eri-pressable inline-flex h-6 min-w-0 items-center gap-1 rounded-md px-1.5 text-left text-[var(--text-primary)] hover:bg-[var(--bg-hover)]"
                        >
                          <span className="min-w-0 truncate font-mono text-[12px]">
                            {activeFilePath}
                          </span>
                          <ChevronDown
                            size={12}
                            className="eri-chevron eri-chevron-flip shrink-0 text-[var(--text-muted)]"
                          />
                        </button>
                      </Popover.Trigger>

                      <Popover.Portal>
                        <Popover.Content
                          data-testid="files-quick-switcher-popover"
                          align="start"
                          sideOffset={6}
                          collisionPadding={12}
                          onOpenAutoFocus={(e) => {
                            e.preventDefault();
                            quickSwitchInputRef.current?.focus();
                          }}
                          className="eri-popover-surface flex w-[320px] max-w-[90vw] flex-col overflow-hidden focus:outline-none"
                        >
                          <div className="px-2.5 py-2 eri-hairline-b">
                            <div className="relative">
                              <Search
                                size={12}
                                className="pointer-events-none absolute left-2 top-1/2 -translate-y-1/2"
                                style={{ color: 'var(--text-muted)' }}
                              />
                              <input
                                ref={quickSwitchInputRef}
                                data-testid="files-quick-switcher-input"
                                type="text"
                                value={quickSwitchQuery}
                                onChange={(e) => setQuickSwitchQuery(e.target.value)}
                                onKeyDown={(e) => {
                                  if (
                                    e.key === 'Enter' &&
                                    !e.nativeEvent.isComposing &&
                                    quickSwitchMatches.items.length > 0
                                  ) {
                                    e.preventDefault();
                                    openFileInReader(quickSwitchMatches.items[0]);
                                  }
                                }}
                                placeholder="跳转至工作区文件..."
                                className="eri-search-input h-7 w-full rounded-md pl-7 pr-7 text-[12px] outline-none"
                              />
                              {quickSwitchQuery && (
                                <button
                                  type="button"
                                  onClick={() => setQuickSwitchQuery('')}
                                  className="eri-pressable-icon absolute right-0.5 top-1/2 -translate-y-1/2 inline-flex h-6 w-6 items-center justify-center rounded-md text-[var(--text-muted)] hover:bg-[var(--bg-hover)] hover:text-[var(--text-primary)]"
                                  aria-label="清空过滤词"
                                >
                                  <X size={12} />
                                </button>
                              )}
                            </div>
                          </div>

                          <div className="max-h-[280px] overflow-y-auto p-1">
                            {quickSwitchMatches.items.length === 0 ? (
                              <div
                                className="px-3 py-4 text-center text-[12px]"
                                style={{ color: 'var(--text-muted)' }}
                              >
                                未找到匹配文件
                              </div>
                            ) : (
                              quickSwitchMatches.items.map((filePath) => {
                                const selected = filePath === activeFilePath;
                                const { dir, base } = splitRelativePath(filePath);
                                return (
                                  <button
                                    key={filePath}
                                    type="button"
                                    data-testid="files-quick-switcher-item"
                                    data-path={filePath}
                                    data-selected={selected ? 'true' : undefined}
                                    onClick={() => openFileInReader(filePath)}
                                    title={filePath}
                                    className="eri-pressable eri-selectable-row flex w-full items-baseline justify-between gap-2 rounded-md px-2.5 py-1.5 text-left"
                                  >
                                    <span
                                      className="max-w-[65%] shrink-0 truncate font-mono text-[12px]"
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
                                        className="min-w-0 truncate font-mono text-[11px]"
                                        style={{ color: 'var(--text-muted)' }}
                                      >
                                        {dir}
                                      </span>
                                    )}
                                  </button>
                                );
                              })
                            )}
                          </div>

                          {quickSwitchMatches.hasMore && (
                            <div
                              className="px-2.5 py-1.5 eri-hairline-t text-[11px]"
                              style={{ color: 'var(--text-muted)' }}
                            >
                              仅显示前 {MAX_QUICK_SWITCH_MATCHES} 项匹配，可继续输入缩小范围
                            </div>
                          )}
                        </Popover.Content>
                      </Popover.Portal>
                    </Popover.Root>
                  </div>

                  <div
                    className="flex items-center gap-1.5 font-mono text-[11.5px] tabular-nums shrink-0"
                    style={{ color: 'var(--text-muted)' }}
                  >
                    {fileContent && !fileContent.is_binary && fileContent.total_lines > 0 && (
                      <span>
                        L{fileContent.start_line}–{fileContent.end_line} /{' '}
                        {fileContent.total_lines}
                      </span>
                    )}
                    {fileContent &&
                      !fileContent.is_binary &&
                      fileContent.total_lines > 0 &&
                      (fileContent?.size_bytes ?? activeFileEntry?.size_bytes) !== undefined && (
                        <span style={{ color: 'var(--text-faint)' }} aria-hidden="true">
                          ·
                        </span>
                      )}
                    {(fileContent?.size_bytes ?? activeFileEntry?.size_bytes) !== undefined && (
                      <span>
                        {formatByteSize(
                          fileContent?.size_bytes ?? activeFileEntry?.size_bytes ?? 0
                        )}
                      </span>
                    )}
                  </div>
                </div>

                {fileContent?.wrapped_long_lines && (
                  <div
                    className="px-3 py-1 text-[11.5px] shrink-0 eri-hairline-b"
                    style={{ backgroundColor: 'var(--bg-panel)', color: 'var(--text-muted)' }}
                  >
                    文件包含超长单行，服务端已按字节边界软折行分段
                  </div>
                )}

                {contentLoading && !fileContent ? (
                  <PanelEmpty>正在读取文件内容...</PanelEmpty>
                ) : contentError ? (
                  <PanelEmpty>{contentError}</PanelEmpty>
                ) : !fileContent ? (
                  <PanelEmpty>暂无文件内容</PanelEmpty>
                ) : fileContent.is_binary ? (
                  <PanelEmpty>
                    {`二进制文件（${formatByteSize(fileContent.size_bytes)}），暂不支持文本只读预览`}
                  </PanelEmpty>
                ) : fileContent.size_bytes === 0 && fileContent.total_lines === 0 ? (
                  <PanelEmpty>空文件（0 字节）</PanelEmpty>
                ) : (
                  <div className="flex flex-1 min-h-0 flex-col overflow-hidden">
                    <div
                      className="flex-1 min-h-0 overflow-auto"
                      style={{ backgroundColor: 'var(--bg-code)' }}
                    >
                      {pierrePreviewFile && (
                        <PierreFile
                          file={pierrePreviewFile}
                          options={pierreFileOptions}
                          style={diffHostStyle}
                        />
                      )}
                    </div>
                    {fileContent.truncated && fileContent.next_offset > 0 && (
                      <div
                        className="flex items-center justify-between gap-2 px-3 py-1.5 shrink-0 eri-hairline-t text-[12px]"
                        style={{ backgroundColor: 'var(--bg-panel)' }}
                      >
                        <span style={{ color: 'var(--text-muted)' }}>
                          已显示至第 {fileContent.end_line} 行（共 {fileContent.total_lines} 行）
                        </span>
                        <button
                          type="button"
                          disabled={loadingMore}
                          onClick={() => void handleLoadMoreLines()}
                          className="eri-text-action-accent font-medium"
                        >
                          {loadingMore ? '加载中...' : '加载更多'}
                        </button>
                      </div>
                    )}
                  </div>
                )}
              </>
            )}
          </div>
        )}

      {subMode === 'git-changes' && (
        <Suspense fallback={<PanelSkeleton />}>
          <LazyGitChangesView
            browseTarget={browseTarget}
            theme={theme}
            diffStyle={diffStyle}
            wrapLines={wrapLines}
            workspaceRevision={workspaceRevision}
            gitApi={gitApi}
            refreshActiveWorkspace={refreshActiveWorkspace}
            onOpenBindDialog={openWorkspaceBinding ? handleOpenBindDialog : undefined}
            onOpenFileInTree={handleOpenGitFileInTree}
            onCanToggleDiffStyleChange={setGitCanToggleDiffStyle}
          />
        </Suspense>
      )}

      {subMode === 'action-diffs' && !activeActionDiff && (
        <PanelEmpty>当前会话暂无文件修改记录</PanelEmpty>
      )}
      {subMode === 'action-diffs' && activeActionDiff && (
        <div className="flex flex-1 min-h-0 flex-col overflow-hidden">
          <div
            data-testid="action-diff-subheader"
            className="flex h-8.5 items-center justify-between gap-2 px-3 shrink-0 eri-hairline-b"
            style={{ backgroundColor: 'var(--bg-panel)' }}
          >
            <div className="flex min-w-0 flex-1 items-center gap-1.5">
              {actionDiffs.length > 1 && (
                <>
                  <Popover.Root open={actionSwitcherOpen} onOpenChange={setActionSwitcherOpen}>
                    <Popover.Trigger asChild>
                      <button
                        type="button"
                        data-testid="action-diffs-switcher-trigger"
                        className="eri-pressable eri-text-action inline-flex h-6 shrink-0 items-center gap-1 rounded-md px-1.5 text-[12px] hover:bg-[var(--bg-hover)]"
                      >
                        <span className="tabular-nums leading-none">
                          {actionDiffs.length} 处改动
                        </span>
                        <ChevronDown
                          size={12}
                          className="eri-chevron eri-chevron-flip shrink-0"
                        />
                      </button>
                    </Popover.Trigger>

                    <Popover.Portal>
                      <Popover.Content
                        data-testid="action-diffs-switcher-popover"
                        align="start"
                        sideOffset={6}
                        collisionPadding={12}
                        className="eri-popover-surface w-[320px] max-w-[90vw] p-1 focus:outline-none"
                      >
                        <div className="max-h-[280px] overflow-y-auto">
                          {actionDiffs.map((diffItem) => {
                            const selected = diffItem.actionId === activeActionDiff.actionId;
                            return (
                              <button
                                key={diffItem.actionId}
                                type="button"
                                data-testid="action-diff-option"
                                data-action-id={diffItem.actionId}
                                data-selected={selected ? 'true' : undefined}
                                onClick={() => {
                                  setSelectedActionId(diffItem.actionId);
                                  setFocusedDiffActionId?.(diffItem.actionId);
                                  setActionSwitcherOpen(false);
                                }}
                                className="eri-pressable eri-selectable-row flex w-full items-center justify-between gap-2 rounded-md px-2.5 py-1.5 text-left"
                              >
                                <div className="flex min-w-0 items-center gap-2">
                                  <span
                                    className="shrink-0 font-mono text-[11px]"
                                    style={{ color: 'var(--text-muted)' }}
                                  >
                                    {diffItem.operation}
                                  </span>
                                  <span
                                    className="truncate font-mono text-[12px]"
                                    style={{
                                      color: selected
                                        ? 'var(--text-primary)'
                                        : 'var(--text-secondary)',
                                      fontWeight: selected ? 500 : 400,
                                    }}
                                    title={diffItem.filePath}
                                  >
                                    {getBasename(diffItem.filePath)}
                                  </span>
                                </div>

                                <div className="flex shrink-0 items-center gap-2 font-mono text-[11px] tabular-nums">
                                  {diffItem.stepNumber > 0 && (
                                    <span style={{ color: 'var(--text-muted)' }}>
                                      #{diffItem.stepNumber}
                                    </span>
                                  )}
                                  <span>
                                    <span style={{ color: 'var(--diff-add-text)' }}>
                                      +{diffItem.addedLines}
                                    </span>
                                    {diffItem.removedLines > 0 && (
                                      <span
                                        className="ml-1"
                                        style={{ color: 'var(--diff-del-text)' }}
                                      >
                                        -{diffItem.removedLines}
                                      </span>
                                    )}
                                  </span>
                                </div>
                              </button>
                            );
                          })}
                        </div>
                      </Popover.Content>
                    </Popover.Portal>
                  </Popover.Root>

                  <span
                    className="h-3.5 w-[1px] shrink-0"
                    style={{ backgroundColor: 'var(--border-subtle)' }}
                    aria-hidden="true"
                  />
                </>
              )}

              <span
                className="shrink-0 font-mono text-[11px]"
                style={{ color: 'var(--text-muted)' }}
              >
                {activeActionDiff.operation}
              </span>
              <span
                className="min-w-0 truncate font-mono text-[12px]"
                style={{ color: 'var(--text-primary)' }}
                title={activeActionDiff.summary || activeActionDiff.filePath}
              >
                {activeActionDiff.filePath}
              </span>
            </div>

            <div className="flex shrink-0 items-center gap-2.5 font-mono text-[11.5px] tabular-nums">
              <span>
                <span style={{ color: 'var(--diff-add-text)' }}>
                  +{activeActionDiff.addedLines}
                </span>
                {activeActionDiff.removedLines > 0 && (
                  <span className="ml-1" style={{ color: 'var(--diff-del-text)' }}>
                    -{activeActionDiff.removedLines}
                  </span>
                )}
              </span>

              <button
                type="button"
                disabled={
                  !treeIndex.filesByPath.has(normalizeFileLookupPath(activeActionDiff.filePath))
                }
                onClick={() => {
                  openFileInReader(activeActionDiff.filePath);
                  setSubMode('tree-editor');
                  setFocusedDiffActionId?.(null);
                }}
                className="eri-text-action-accent shrink-0 font-sans text-[12px] font-medium"
              >
                打开当前文件
              </button>
            </div>
          </div>

          <div
            className="flex-1 min-h-0 overflow-auto"
            style={{ backgroundColor: 'var(--bg-code)' }}
          >
            {actionNewFile && (
              actionDiffUsesSilentFile ? (
                <PierreFile
                  file={actionNewFile}
                  options={pierreFileOptions}
                  style={diffHostStyle}
                />
              ) : (
                <MultiFileDiff
                  oldFile={actionOldFile}
                  newFile={actionNewFile}
                  options={pierreDiffOptions}
                  style={diffHostStyle}
                />
              )
            )}
          </div>
        </div>
      )}
    </div>
  );
}
