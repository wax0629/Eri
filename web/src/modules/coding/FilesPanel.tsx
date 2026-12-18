import { Suspense, lazy, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { prepareFileTreeInput } from '@pierre/trees';
import { FileTree, useFileTree, useFileTreeSelector } from '@pierre/trees/react';
import { File as PierreFile, MultiFileDiff } from '@pierre/diffs/react';
import type { FileContents } from '@pierre/diffs';
import {
  AlertTriangle,
  ChevronUp,
  Folder,
  FolderGit2,
  FolderOpen,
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
import { useWorkbench, type ActionDiff } from '../../types/eri';
import { formatCompactPath } from '../../shell/WorkspaceControls';
import { formatApiError } from '../../shell/workbench/adapters';
import {
  buildFileTreeIndex,
  formatByteSize,
  getTreeRootLabel,
  mergeFileContentPages,
  normalizeFileLookupPath,
  resolveFilesBrowseTarget,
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

/* 模块级稳定原始值 selector：严禁内联闭包或返回新数组，避免 React 19 useSyncExternalStore 死循环 */
const selectPrimaryPath = (m: FileTreeModel): string | null =>
  m.getSelectedPaths()[0] ?? null;
const selectFocusedPath = (m: FileTreeModel): string | null =>
  m.getFocusedPath();
const selectSearchValue = (m: FileTreeModel): string => m.getSearchValue();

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

  const [subMode, setSubMode] = useState<FilesSubMode>('tree-editor');
  const [treeCollapsed, setTreeCollapsed] = useState<boolean>(false);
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

  const [selectedActionId, setSelectedActionId] = useState(focusedDiffActionId);

  /* 跨槽位联动：消费一次性「在 Files 中查看」跳转指令，与全局 Toast 生命周期和侧栏重挂载彻底隔离 */
  useEffect(() => {
    if (!filesInspectRequest) return;
    const { actionId, filePath, nonce } = filesInspectRequest;
    if (!actionDiffs.some((d) => d.actionId === actionId)) return;

    setSubMode('action-diffs');
    setSelectedActionId(actionId);
    const normalizedPath = normalizeFileLookupPath(filePath);
    if (normalizedPath) setSelectedFilePath(normalizedPath);
    consumeFilesInspectRequest?.(nonce);
  }, [filesInspectRequest, actionDiffs, consumeFilesInspectRequest]);

  /* 1. 加载真实工作区目录树（覆盖项目目录、会话专用目录与 scratch 草稿目录） */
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
  }, [
    targetKind,
    targetId,
    listFetchKey,
    workspaceApi,
    refreshActiveWorkspace,
  ]);

  const treeIndex = useMemo(
    () => buildFileTreeIndex(listing?.entries ?? []),
    [listing?.entries]
  );

  const preparedInput = useMemo(
    () => prepareFileTreeInput(treeIndex.paths),
    [treeIndex.paths]
  );

  const activeFilePath = useMemo(() => {
    if (selectedFilePath && treeIndex.filesByPath.has(selectedFilePath)) {
      return selectedFilePath;
    }
    const firstFile = treeIndex.filesByPath.keys().next().value;
    return firstFile ?? null;
  }, [selectedFilePath, treeIndex.filesByPath]);

  const activeFileEntry = activeFilePath ? treeIndex.filesByPath.get(activeFilePath) : undefined;

  /* 真实 @pierre/trees 实例（常驻子视图切换之间，避免反复挂载销毁） */
  const { model: treeModel } = useFileTree({
    preparedInput,
    icons: 'standard',
    density: 'compact',
    flattenEmptyDirectories: true,
    initialExpansion: 'open',
    initialSelectedPaths: activeFilePath ? [activeFilePath] : [],
    fileTreeSearchMode: 'hide-non-matches',
    search: false,
  });

  const activeFilePathRef = useRef<string | null>(activeFilePath);
  activeFilePathRef.current = activeFilePath;

  const previousInputRef = useRef(preparedInput);
  useEffect(() => {
    if (previousInputRef.current === preparedInput) return;
    previousInputRef.current = preparedInput;
    treeModel.resetPaths({ preparedInput });
    const targetPath = activeFilePathRef.current;
    if (targetPath && treeModel.getSelectedPaths()[0] !== targetPath) {
      const handle = treeModel.getItem(targetPath);
      if (handle && !handle.isDirectory()) {
        handle.select();
      }
    }
  }, [treeModel, preparedInput]);

  const treePrimarySelectedPath = useFileTreeSelector(treeModel, selectPrimaryPath);
  const treeFocusedPath = useFileTreeSelector(treeModel, selectFocusedPath);
  const treeSearchValue = useFileTreeSelector(treeModel, selectSearchValue);

  useEffect(() => {
    const candidate = treePrimarySelectedPath ?? treeFocusedPath;
    if (candidate && treeIndex.filesByPath.has(candidate)) {
      setSelectedFilePath(candidate);
    }
  }, [treePrimarySelectedPath, treeFocusedPath, treeIndex.filesByPath]);

  /* 2. 按需加载当前选中文件的只读内容（严格等待当前目录与刷新批次的 listing 就绪后再读，杜绝切目录竞态 404） */
  const contentReqSeqRef = useRef(0);
  useEffect(() => {
    const reqSeq = ++contentReqSeqRef.current;
    if ((targetKind !== 'session' && targetKind !== 'project') || !activeFilePath) {
      setFileContent(null);
      setContentLoading(false);
      setLoadingMore(false);
      setContentError(null);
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

  const selectFileProgrammatically = useCallback(
    (rawPath: string) => {
      const path = normalizeFileLookupPath(rawPath);
      if (!treeIndex.filesByPath.has(path)) return;
      setSelectedFilePath(path);
      const handle = treeModel.getItem(path);
      if (handle && !handle.isDirectory()) {
        handle.select();
        treeModel.scrollToPath(path, { offset: 'nearest', focus: false });
      }
    },
    [treeModel, treeIndex.filesByPath]
  );

  const handleOpenGitFileInTree = useCallback(
    (rawPath: string) => {
      const path = normalizeFileLookupPath(rawPath);
      if (!path) return;
      setSelectedFilePath(path);
      if (treeIndex.filesByPath.has(path)) {
        const handle = treeModel.getItem(path);
        if (handle && !handle.isDirectory()) {
          handle.select();
          treeModel.scrollToPath(path, { offset: 'nearest', focus: false });
        }
      } else {
        setManualRefreshNonce((n) => n + 1);
      }
      setSubMode('tree-editor');
      setFocusedDiffActionId?.(null);
    },
    [treeModel, treeIndex.filesByPath, setFocusedDiffActionId]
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
        disableFileHeader: false,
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

  return (
    <div
      className="flex h-full w-full flex-col overflow-hidden"
      data-testid="files-panel"
    >
      {/* 二级无框切换栏（文件树 | Git 变更 | Action Diff） */}
      <div
        className="flex h-9 items-center justify-between px-3 shrink-0 eri-hairline-b"
        style={{ backgroundColor: 'var(--bg-panel)' }}
      >
        <div className="flex items-center gap-4 h-full" role="tablist" aria-label="Files 子视图">
          {(
            [
              { id: 'tree-editor', label: '文件树' },
              { id: 'git-changes', label: 'Git 变更' },
              { id: 'action-diffs', label: 'Action Diff' },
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
                className="eri-pressable eri-tab-item relative inline-flex h-full items-center gap-1.5 text-[12.5px]"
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

        <div className="flex items-center gap-2.5 font-mono text-[11.5px]">
          {((subMode === 'action-diffs' && activeActionDiff && !actionDiffUsesSilentFile) ||
            (subMode === 'git-changes' && gitCanToggleDiffStyle)) && (
            <button
              type="button"
              onClick={() =>
                setDiffStyle((prev) => (prev === 'unified' ? 'split' : 'unified'))
              }
              className="eri-text-action"
            >
              {diffStyle === 'unified' ? 'Split' : 'Unified'}
            </button>
          )}
          <button
            type="button"
            onClick={() => setWrapLines((v) => !v)}
            className="eri-text-action"
            style={wrapLines ? { color: 'var(--accent-text)' } : undefined}
          >
            Wrap
          </button>
        </div>
      </div>

      {/* ====================================================================
       * 子视图 1：真实工作区文件树与只读预览
       * ==================================================================== */}
      {subMode === 'tree-editor' && browseTarget.kind === 'missing' && (
        <div
          data-testid="files-missing-workspace"
          className="flex flex-1 flex-col items-center justify-center gap-3 px-6 text-center"
        >
          <AlertTriangle size={16} style={{ color: 'var(--status-warning-text)' }} />
          <div className="space-y-1 max-w-[300px]">
            <div className="text-[13px] font-medium" style={{ color: 'var(--text-primary)' }}>
              {browseTarget.reason === 'dedicated_workspace_missing'
                ? '会话专用目录在磁盘缺失'
                : '项目默认目录在磁盘缺失'}
            </div>
            {browseTarget.rootPath && (
              <div
                className="font-mono text-[11.5px] break-all"
                style={{ color: 'var(--text-muted)' }}
              >
                {browseTarget.rootPath}
              </div>
            )}
            <p className="text-[12px] leading-relaxed" style={{ color: 'var(--text-muted)' }}>
              {browseTarget.reason === 'dedicated_workspace_missing'
                ? '已拒绝静默回退至默认目录，请重新绑定或解绑会话专用目录。'
                : '请重新绑定有效的本机目录，或解绑后改用会话草稿目录。'}
            </p>
          </div>
          {openWorkspaceBinding && (
            <button
              type="button"
              onClick={() => handleOpenBindDialog()}
              className="eri-btn-primary inline-flex h-8 items-center rounded-lg px-3 text-[12.5px] font-medium"
            >
              <span className="leading-none">
                {browseTarget.reason === 'dedicated_workspace_missing'
                  ? '重绑或解绑目录'
                  : '重新绑定目录'}
              </span>
            </button>
          )}
        </div>
      )}

      {subMode === 'tree-editor' && browseTarget.kind === 'unbound' && (
        <div
          data-testid="files-unbound-workspace"
          className="flex flex-1 flex-col items-center justify-center gap-3 px-6 text-center"
        >
          <Folder size={16} style={{ color: 'var(--text-muted)' }} />
          <div className="space-y-1 max-w-[300px]">
            <div className="text-[13px] font-medium" style={{ color: 'var(--text-primary)' }}>
              {browseTarget.projectId ? '当前项目尚未绑定默认目录' : '当前会话尚未创建'}
            </div>
            <p className="text-[12px] leading-relaxed" style={{ color: 'var(--text-muted)' }}>
              {browseTarget.projectId
                ? '发起对话后将自动启用本机草稿目录（scratch），也可以直接绑定项目目录。'
                : '发送首条消息后将自动启用会话草稿目录（scratch），随时可在顶栏切换本地目录。'}
            </p>
          </div>
          {browseTarget.projectId && openWorkspaceBinding && (
            <button
              type="button"
              onClick={() => handleOpenBindDialog('project')}
              className="eri-btn-primary inline-flex h-8 items-center rounded-lg px-3 text-[12.5px] font-medium"
            >
              <span className="leading-none">绑定项目目录</span>
            </button>
          )}
        </div>
      )}

      {subMode === 'tree-editor' &&
        (browseTarget.kind === 'session' || browseTarget.kind === 'project') &&
        rootMeta && (
          <div className="flex flex-1 min-h-0 flex-col overflow-hidden">
            {/* 当前目录来源条（清晰标注 scratch 草稿目录并提供快捷绑定项目目录入口） */}
            <div
              data-testid="files-workspace-bar"
              data-workspace-source={browseTarget.source}
              className="flex items-center justify-between gap-2 px-3 py-1.5 shrink-0 eri-hairline-b"
              style={{ backgroundColor: 'var(--bg-panel)' }}
            >
              <div
                className="flex items-center gap-1.5 min-w-0 text-[12px]"
                title={rootMeta.fullPath || rootMeta.scopeLabel}
              >
                {rootMeta.isScratch ? (
                  <Folder size={12} className="shrink-0" style={{ color: 'var(--text-muted)' }} />
                ) : browseTarget.source === 'session' ? (
                  <FolderGit2
                    size={12}
                    className="shrink-0"
                    style={{ color: 'var(--text-secondary)' }}
                  />
                ) : (
                  <FolderOpen
                    size={12}
                    className="shrink-0"
                    style={{ color: 'var(--text-secondary)' }}
                  />
                )}
                <span
                  className="truncate"
                  style={{
                    color: rootMeta.isScratch ? 'var(--text-secondary)' : 'var(--text-primary)',
                  }}
                >
                  {rootMeta.isScratch
                    ? rootMeta.scopeLabel
                    : `${rootMeta.scopeLabel} · ${formatCompactPath(rootMeta.fullPath)}`}
                </span>
              </div>

              <div className="flex items-center gap-1.5 shrink-0">
                <button
                  type="button"
                  onClick={() => setManualRefreshNonce((n) => n + 1)}
                  className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
                  style={{ color: 'var(--text-muted)' }}
                  title="刷新目录树"
                  aria-label="刷新目录树"
                >
                  <RefreshCw size={12} className={treeLoading ? 'animate-spin' : undefined} />
                </button>
                {openWorkspaceBinding && (
                  <button
                    type="button"
                    onClick={() =>
                      handleOpenBindDialog(
                        rootMeta.isScratch
                          ? browseTarget.projectId
                            ? 'project'
                            : 'session'
                          : browseTarget.source === 'session'
                            ? 'session'
                            : 'project'
                      )
                    }
                    className="eri-text-action-accent text-[12px] font-medium whitespace-nowrap"
                  >
                    {rootMeta.isScratch
                      ? browseTarget.projectId
                        ? '绑定项目目录'
                        : '绑定本地目录'
                      : '管理目录'}
                  </button>
                )}
              </div>
            </div>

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
            ) : (
              <>
                {/* 文件搜索与目录折叠条 */}
                <div
                  className="flex items-center justify-between gap-2 px-3 py-1.5 shrink-0 eri-hairline-b"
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
                        if (treeCollapsed) setTreeCollapsed(false);
                        treeModel.setSearch(e.target.value);
                      }}
                      placeholder="搜索文件..."
                      className="eri-search-input h-6.5 w-full rounded-md pl-6.5 pr-7 text-[12px] outline-none"
                    />
                    {treeSearchValue && (
                      <button
                        type="button"
                        onClick={() => treeModel.closeSearch()}
                        className="eri-pressable-icon absolute right-0.5 top-1/2 -translate-y-1/2 inline-flex h-6 w-6 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
                        style={{ color: 'var(--text-muted)' }}
                        aria-label="清空搜索"
                      >
                        <X size={12} />
                      </button>
                    )}
                  </div>

                  <button
                    type="button"
                    onClick={() => setTreeCollapsed((v) => !v)}
                    aria-expanded={!treeCollapsed}
                    className="eri-pressable inline-flex items-center gap-0.5 rounded px-1.5 py-0.5 text-[11.5px] hover:bg-[var(--bg-hover)] shrink-0"
                    style={{ color: 'var(--text-muted)' }}
                  >
                    <ChevronUp
                      size={12}
                      className="eri-chevron"
                      style={{
                        transform: treeCollapsed ? 'rotate(180deg)' : 'rotate(0deg)',
                      }}
                    />
                    <span>{treeCollapsed ? '展开目录' : '收起目录'}</span>
                  </button>
                </div>

                {listing?.truncated && (
                  <div
                    className="px-3 py-1 text-[11.5px] shrink-0 eri-hairline-b"
                    style={{ backgroundColor: 'var(--bg-panel)', color: 'var(--text-muted)' }}
                  >
                    目录条目较多，已展示前 {listing.entries.length} 项
                  </div>
                )}

                {/* 真实 @pierre/trees 渲染区 */}
                {!treeCollapsed && (
                  <div
                    className="h-[188px] shrink-0 overflow-hidden eri-hairline-b py-1"
                    style={{ backgroundColor: 'var(--bg-panel)' }}
                  >
                    <FileTree
                      model={treeModel}
                      className="h-full w-full"
                      style={treeHostStyle}
                    />
                  </div>
                )}

                {/* 当前文件状态与只读预览 */}
                {!activeFilePath ? (
                  <PanelEmpty>当前目录仅包含空子目录</PanelEmpty>
                ) : (
                  <>
                    <div
                      className="flex flex-wrap items-center justify-between gap-2 px-3 py-1.5 shrink-0 eri-hairline-b"
                      style={{ backgroundColor: 'var(--bg-panel)' }}
                    >
                      <span
                        className="font-mono text-[12px] truncate min-w-0"
                        style={{ color: 'var(--text-primary)' }}
                        title={activeFilePath}
                      >
                        {activeFilePath}
                      </span>
                      <div
                        className="flex items-center gap-2 font-mono text-[11.5px] tabular-nums shrink-0"
                        style={{ color: 'var(--text-muted)' }}
                      >
                        {fileContent && !fileContent.is_binary && fileContent.total_lines > 0 && (
                          <span>
                            L{fileContent.start_line}–{fileContent.end_line} /{' '}
                            {fileContent.total_lines}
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
                        <div className="flex-1 min-h-0 overflow-auto">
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
              </>
            )}
          </div>
        )}

      {/* ====================================================================
       * 子视图 2：Git 变更（只读分组状态列表 + 懒加载 Diff / 新文件预览）
       * ==================================================================== */}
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

      {/* ====================================================================
       * 子视图 3：Action Diff（对话内真实 write / edit 历史变更对照）
       * ==================================================================== */}
      {subMode === 'action-diffs' && !activeActionDiff && (
        <PanelEmpty>当前会话暂无文件修改记录</PanelEmpty>
      )}
      {subMode === 'action-diffs' && activeActionDiff && (
        <div className="flex flex-1 min-h-0 flex-col overflow-hidden">
          <div
            className="flex max-h-[188px] flex-col shrink-0 overflow-y-auto eri-hairline-b"
            style={{ backgroundColor: 'var(--bg-panel)' }}
          >
            {actionDiffs.map((diffItem) => {
              const selected = diffItem.actionId === activeActionDiff?.actionId;
              return (
                <button
                  key={diffItem.actionId}
                  type="button"
                  onClick={() => {
                    setSelectedActionId(diffItem.actionId);
                    setFocusedDiffActionId?.(diffItem.actionId);
                  }}
                  data-selected={selected ? 'true' : undefined}
                  className="eri-pressable eri-selectable-row flex items-center justify-between gap-2 px-3 py-2 text-left"
                >
                  <div className="flex items-center gap-2 min-w-0">
                    <span
                      className="font-mono text-[11px] shrink-0"
                      style={{ color: 'var(--text-muted)' }}
                    >
                      {diffItem.operation}
                    </span>
                    <span
                      className="font-mono text-[12px] truncate"
                      style={{
                        color: selected ? 'var(--text-primary)' : 'var(--text-secondary)',
                        fontWeight: selected ? 500 : 400,
                      }}
                      title={diffItem.filePath}
                    >
                      {getBasename(diffItem.filePath)}
                    </span>
                  </div>

                  <div className="flex items-center gap-2.5 shrink-0 font-mono text-[11.5px] tabular-nums">
                    {diffItem.stepNumber > 0 && (
                      <span style={{ color: 'var(--text-muted)' }}>
                        Step #{diffItem.stepNumber}
                      </span>
                    )}
                    <span className="font-mono">
                      <span style={{ color: 'var(--diff-add-text)' }}>
                        +{diffItem.addedLines}
                      </span>
                      {diffItem.removedLines > 0 && (
                        <span className="ml-1" style={{ color: 'var(--diff-del-text)' }}>
                          -{diffItem.removedLines}
                        </span>
                      )}
                    </span>
                  </div>
                </button>
              );
            })}
          </div>

          {activeActionDiff && (
            <div
              className="flex items-center justify-between gap-3 px-3 py-1.5 text-[12px] shrink-0 eri-hairline-b"
              style={{
                backgroundColor: 'var(--bg-panel)',
                color: 'var(--text-secondary)',
              }}
            >
              <span className="truncate" title={activeActionDiff.summary}>
                {activeActionDiff.summary}
              </span>
              <button
                type="button"
                disabled={
                  !treeIndex.filesByPath.has(normalizeFileLookupPath(activeActionDiff.filePath))
                }
                onClick={() => {
                  selectFileProgrammatically(activeActionDiff.filePath);
                  setSubMode('tree-editor');
                  setFocusedDiffActionId?.(null);
                }}
                className="eri-text-action-accent shrink-0 font-medium"
              >
                打开当前文件
              </button>
            </div>
          )}

          <div
            className="flex-1 min-h-0 overflow-auto"
            style={{ backgroundColor: 'var(--bg-code)' }}
          >
            {activeActionDiff && actionNewFile && (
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
