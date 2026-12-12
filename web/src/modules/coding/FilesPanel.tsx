import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  prepareFileTreeInput,
  type GitStatus,
  type GitStatusEntry,
} from '@pierre/trees';
import {
  FileTree,
  useFileTree,
  useFileTreeSelector,
} from '@pierre/trees/react';
import { File as PierreFile, MultiFileDiff } from '@pierre/diffs/react';
import type { FileContents } from '@pierre/diffs';
import { ChevronUp, GitBranch, Search, X } from 'lucide-react';
import { PanelEmpty } from '../PanelState';
import { useWorkbench, type ActionDiff, type FileNode } from '../../types/eri';
import {
  createPierreDiffOptions,
  createPierreFileOptions,
  getPierreDiffHostStyle,
  getPierreTreeHostStyle,
} from './pierreTheme';

type FilesSubMode = 'tree-editor' | 'git-changes' | 'action-diffs';

function mapGitStatus(status: FileNode['gitStatus']): GitStatus | null {
  switch (status) {
    case 'M':
      return 'modified';
    case 'A':
      return 'added';
    case 'D':
      return 'deleted';
    case 'U':
      return 'untracked';
    default:
      return null;
  }
}

function getBasename(path: string): string {
  const parts = path.split('/');
  return parts[parts.length - 1] || path;
}

type FileTreeModel = ReturnType<typeof useFileTree>['model'];

const selectPrimaryPath = (m: FileTreeModel): string | null =>
  m.getSelectedPaths()[0] ?? null;
const selectFocusedPath = (m: FileTreeModel): string | null =>
  m.getFocusedPath();
const selectSearchValue = (m: FileTreeModel): string => m.getSearchValue();

export function FilesPanel() {
  const { activeSession } = useWorkbench();
  return <SessionFiles key={activeSession.id} />;
}

function SessionFiles() {
  const {
    theme,
    activeSession,
    activeMessages,
    focusedDiffActionId,
    focusedFilePath,
    toastMessage,
  } = useWorkbench();
  const bound = activeSession.bindingMode === 'bound_repo';
  const files = useMemo(() => {
    const byPath = new Map<string, FileNode>();
    function collect(nodes: FileNode[]) {
      for (const node of nodes) {
        if (node.kind === 'file') byPath.set(node.path, node);
        else if (node.children) collect(node.children);
      }
    }
    if (bound && activeSession.files) collect(activeSession.files);
    return byPath;
  }, [activeSession.files, bound]);
  const gitChanges = bound ? activeSession.gitChanges ?? [] : [];
  const [subMode, setSubMode] = useState<FilesSubMode>('tree-editor');
  const [treeCollapsed, setTreeCollapsed] = useState<boolean>(false);

  const [selectedFilePath, setSelectedFilePath] = useState(focusedFilePath);
  const [selectedGitFilePath, setSelectedGitFilePath] = useState<string>();
  const [diffStyle, setDiffStyle] = useState<'unified' | 'split'>('unified');
  const [wrapLines, setWrapLines] = useState<boolean>(false);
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
  /* 跨槽位联动：点击对话中的「在文件中查看」自动切换至对应历史修改快照 */
  const lastHandledNavRef = useRef<string | null>(null);
  useEffect(() => {
    if (!focusedDiffActionId || !actionDiffs.some((d) => d.actionId === focusedDiffActionId)) return;
    const navSignature = focusedDiffActionId + '::' + (toastMessage ?? '');
    if (lastHandledNavRef.current === navSignature) return;
    lastHandledNavRef.current = navSignature;

    setSubMode('action-diffs');
    setSelectedActionId(focusedDiffActionId);
    setSelectedFilePath(focusedFilePath);
  }, [focusedDiffActionId, focusedFilePath, toastMessage, actionDiffs]);

  const preparedInput = useMemo(() => prepareFileTreeInput([...files.keys()]), [files]);
  const gitStatus = useMemo<GitStatusEntry[]>(
    () => Array.from(files.values()).flatMap((node) => {
      const status = mapGitStatus(node.gitStatus);
      return status ? [{ path: node.path, status }] : [];
    }),
    [files]
  );
  const activeFileNode = files.get(selectedFilePath ?? '') ?? files.values().next().value;

  /* 真实 @pierre/trees 实例 */
  const { model: treeModel } = useFileTree({
    preparedInput,
    gitStatus,
    icons: 'standard',
    density: 'compact',
    flattenEmptyDirectories: true,
    initialExpansion: 'open',
    initialSelectedPaths: activeFileNode ? [activeFileNode.path] : [],
    fileTreeSearchMode: 'hide-non-matches',
    search: false,
  });

  // useFileTree only reads its initial options. Refresh a later snapshot in this session.
  const previousInput = useRef(preparedInput);
  useEffect(() => {
    if (previousInput.current === preparedInput) return;
    previousInput.current = preparedInput;
    treeModel.resetPaths({ preparedInput });
    treeModel.setGitStatus(gitStatus);
  }, [treeModel, preparedInput, gitStatus]);

  const treePrimarySelectedPath = useFileTreeSelector(treeModel, selectPrimaryPath);
  const treeFocusedPath = useFileTreeSelector(treeModel, selectFocusedPath);
  const treeSearchValue = useFileTreeSelector(treeModel, selectSearchValue);

  useEffect(() => {
    const candidate = treePrimarySelectedPath ?? treeFocusedPath;
    if (candidate && files.has(candidate)) setSelectedFilePath(candidate);
  }, [treePrimarySelectedPath, treeFocusedPath, files]);

  const selectFileProgrammatically = useCallback(
    (path: string) => {
      if (!files.has(path)) return;
      setSelectedFilePath(path);
      const handle = treeModel.getItem(path);
      if (handle && !handle.isDirectory()) {
        handle.select();
        treeModel.scrollToPath(path, { offset: 'nearest', focus: false });
      }
    },
    [treeModel, files]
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

  const activeGitChange =
    gitChanges.find((c) => c.filePath === selectedGitFilePath) ??
    gitChanges[0];

  const gitOldFile = useMemo<FileContents | null>(() => {
    if (!activeGitChange) return null;
    if (activeGitChange.operation === 'write' && activeGitChange.oldContent === '') {
      return null;
    }
    return {
      name: activeGitChange.filePath,
      contents: activeGitChange.oldContent,
    };
  }, [activeGitChange]);

  const gitNewFile = useMemo<FileContents | null>(() => {
    if (!activeGitChange) return null;
    return {
      name: activeGitChange.filePath,
      contents: activeGitChange.newContent,
    };
  }, [activeGitChange]);

  const activeActionDiff =
    actionDiffs.find((d) => d.actionId === selectedActionId) ?? actionDiffs[0];

  const actionOldFile = useMemo<FileContents | null>(() => {
    if (!activeActionDiff) return null;
    if (activeActionDiff.operation === 'write' && activeActionDiff.oldContent === '') {
      return null;
    }
    return {
      name: activeActionDiff.filePath,
      contents: activeActionDiff.oldContent,
    };
  }, [activeActionDiff]);

  const actionNewFile = useMemo<FileContents | null>(() => {
    if (!activeActionDiff) return null;
    return {
      name: activeActionDiff.filePath,
      contents: activeActionDiff.newContent,
    };
  }, [activeActionDiff]);

  const totalGitAdded = gitChanges.reduce((acc, c) => acc + c.addedLines, 0);
  const totalGitRemoved = gitChanges.reduce((acc, c) => acc + c.removedLines, 0);

  return (
    <div className="flex h-full w-full flex-col overflow-hidden">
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
                onClick={() => setSubMode(tab.id)}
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

        {subMode !== 'tree-editor' && (
          <div className="flex items-center gap-2.5 font-mono text-[11.5px]">
            <button
              type="button"
              onClick={() =>
                setDiffStyle((prev) => (prev === 'unified' ? 'split' : 'unified'))
              }
              className="transition-colors hover:opacity-80"
              style={{ color: 'var(--text-secondary)' }}
            >
              {diffStyle === 'unified' ? 'Split' : 'Unified'}
            </button>
            <button
              type="button"
              onClick={() => setWrapLines((v) => !v)}
              className="transition-colors hover:opacity-80"
              style={{
                color: wrapLines ? 'var(--accent-text)' : 'var(--text-muted)',
              }}
            >
              Wrap
            </button>
          </div>
        )}
      </div>
      {/* 文件树与只读预览 */}
      {subMode === 'tree-editor' && !activeFileNode && (
        <PanelEmpty>
          {activeSession.bindingMode === 'worktree_missing'
            ? '专用 Worktree 未就绪'
            : bound ? '当前会话暂无文件数据' : '当前会话未绑定本地目录'}
        </PanelEmpty>
      )}
      {subMode === 'tree-editor' && activeFileNode && (
        <div className="flex flex-1 min-h-0 flex-col overflow-hidden">
          {/* 文件搜索与目录折叠条 */}
          <div
            className="flex items-center justify-between gap-2 px-3 py-1.5 shrink-0 eri-hairline-b"
            style={{ backgroundColor: 'var(--bg-panel)' }}
          >
            <div className="relative flex-1 min-w-0">
              <Search
                size={12.5}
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
                className="eri-search-input h-6.5 w-full rounded-md pl-6.5 pr-6 text-[12px] outline-none"
              />
              {treeSearchValue && (
                <button
                  type="button"
                  onClick={() => treeModel.closeSearch()}
                  className="eri-pressable-icon absolute right-1.5 top-1/2 -translate-y-1/2 inline-flex h-4 w-4 items-center justify-center rounded hover:bg-[var(--bg-hover)]"
                  style={{ color: 'var(--text-muted)' }}
                  aria-label="清空搜索"
                >
                  <X size={11} />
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
                size={12.5}
                className="eri-chevron"
                style={{
                  transform: treeCollapsed ? 'rotate(180deg)' : 'rotate(0deg)',
                }}
              />
              <span>{treeCollapsed ? '展开目录' : '收起目录'}</span>
            </button>
          </div>

          {/* 真实 @pierre/trees 渲染区 */}
          {!treeCollapsed && (
            <div
              className="h-[172px] shrink-0 overflow-hidden eri-hairline-b py-1"
              style={{ backgroundColor: 'var(--bg-panel)' }}
            >
              <FileTree
                model={treeModel}
                className="h-full w-full"
                style={treeHostStyle}
              />
            </div>
          )}

          {/* 当前文件状态与操作条 */}
          <div
            className="flex flex-wrap items-center justify-between gap-2 px-3 py-1.5 shrink-0 eri-hairline-b"
            style={{ backgroundColor: 'var(--bg-panel)' }}
          >
            <div className="flex items-center gap-2 min-w-0">
              <span
                className="font-mono text-[12px] truncate"
                style={{ color: 'var(--text-primary)' }}
                title={activeFileNode.path}
              >
                {activeFileNode.path}
              </span>
            </div>
          </div>
          {activeFileNode.content === undefined ? (
            <PanelEmpty>暂无文件内容</PanelEmpty>
          ) : (
            <div className="flex-1 min-h-0 overflow-auto">
              <PierreFile
                file={{ name: activeFileNode.path, contents: activeFileNode.content }}
                options={pierreFileOptions}
                style={diffHostStyle}
              />
            </div>
          )}
        </div>
      )}

      {subMode === 'git-changes' && !activeGitChange && (
        <PanelEmpty>当前会话暂无 Git 变更数据</PanelEmpty>
      )}
      {subMode === 'git-changes' && activeGitChange && (
        <div className="flex flex-1 min-h-0 flex-col overflow-hidden">
          <div
            className="flex items-center justify-between gap-2 px-3 py-1.5 text-[12px] shrink-0 eri-hairline-b"
            style={{
              backgroundColor: 'var(--bg-panel)',
              color: 'var(--text-secondary)',
            }}
          >
            <span className="inline-flex items-center gap-1.5 font-mono truncate">
              <GitBranch size={12} />
              <span className="truncate">{activeSession.gitBranch ?? 'Git'}</span>
            </span>
            <span className="font-mono tabular-nums shrink-0">
              <span style={{ color: 'var(--diff-add-text)' }}>+{totalGitAdded}</span>{' '}
              <span style={{ color: 'var(--diff-del-text)' }}>-{totalGitRemoved}</span>
            </span>
          </div>

          <div
            className="flex flex-col shrink-0 eri-hairline-b"
            style={{ backgroundColor: 'var(--bg-panel)' }}
          >
            {gitChanges.map((change) => {
              const selected = change.filePath === activeGitChange?.filePath;
              return (
                <button
                  key={change.filePath}
                  type="button"
                  onClick={() => setSelectedGitFilePath(change.filePath)}
                  className="eri-pressable flex items-center justify-between gap-2 px-3 py-1.5 text-left hover:bg-[var(--bg-hover)]"
                  style={{
                    backgroundColor: selected ? 'var(--bg-active)' : undefined,
                  }}
                >
                  <span
                    className="font-mono text-[12px] truncate"
                    style={{
                      color: selected ? 'var(--text-primary)' : 'var(--text-secondary)',
                      fontWeight: selected ? 500 : 400,
                    }}
                    title={change.filePath}
                  >
                    {change.filePath}
                  </span>

                  <span className="font-mono text-[11.5px] tabular-nums shrink-0">
                    <span style={{ color: 'var(--diff-add-text)' }}>
                      +{change.addedLines}
                    </span>
                    {change.removedLines > 0 && (
                      <span className="ml-1" style={{ color: 'var(--diff-del-text)' }}>
                        -{change.removedLines}
                      </span>
                    )}
                  </span>
                </button>
              );
            })}
          </div>

          <div
            className="flex-1 min-h-0 overflow-auto"
            style={{ backgroundColor: 'var(--bg-code)' }}
          >
            {activeGitChange && gitNewFile && (
              <MultiFileDiff
                oldFile={gitOldFile}
                newFile={gitNewFile}
                options={pierreDiffOptions}
                style={diffHostStyle}
              />
            )}
          </div>
        </div>
      )}

      {/* ====================================================================
       * 子视图 3：历史修改（不可变历史步骤修改对照 · @pierre/diffs）
       * ==================================================================== */}
      {subMode === 'action-diffs' && !activeActionDiff && (
        <PanelEmpty>当前会话暂无操作差异</PanelEmpty>
      )}
      {subMode === 'action-diffs' && activeActionDiff && (
        <div className="flex flex-1 min-h-0 flex-col overflow-hidden">
          <div
            className="flex flex-col shrink-0 eri-hairline-b"
            style={{ backgroundColor: 'var(--bg-panel)' }}
          >
            {actionDiffs.map((diffItem) => {
              const selected = diffItem.actionId === activeActionDiff?.actionId;
              return (
                <button
                  key={diffItem.actionId}
                  type="button"
                  onClick={() => setSelectedActionId(diffItem.actionId)}
                  className="eri-pressable flex items-center justify-between gap-2 px-3 py-2 text-left hover:bg-[var(--bg-hover)]"
                  style={{
                    backgroundColor: selected ? 'var(--bg-active)' : undefined,
                  }}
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
                    <span style={{ color: 'var(--text-muted)' }}>
                      Step #{diffItem.stepNumber}
                    </span>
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
                disabled={!files.has(activeActionDiff.filePath)}
                onClick={() => {
                  selectFileProgrammatically(activeActionDiff.filePath);
                  setSubMode('tree-editor');
                }}
                className="shrink-0 font-medium transition-colors hover:opacity-80"
                style={{ color: 'var(--accent-text)' }}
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
              <MultiFileDiff
                oldFile={actionOldFile}
                newFile={actionNewFile}
                options={pierreDiffOptions}
                style={diffHostStyle}
              />
            )}
          </div>
        </div>
      )}
    </div>
  );
}
