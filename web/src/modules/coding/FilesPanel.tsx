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
import {
  AlertTriangle,
  ChevronDown,
  ChevronUp,
  GitBranch,
  Search,
  ShieldAlert,
  X,
} from 'lucide-react';
import {
  MOCK_ACTION_DIFFS,
  MOCK_FILES_BY_PATH,
  MOCK_GIT_CHANGES,
} from '../../mock/data';
import { useWorkbench, type ActionDiff, type FileNode } from '../../types/eri';
import {
  createPierreDiffOptions,
  createPierreFileOptions,
  getPierreDiffHostStyle,
  getPierreTreeHostStyle,
} from './pierreTheme';

type FilesSubMode = 'tree-editor' | 'git-changes' | 'action-diffs';
type EditorSurfaceMode = 'pierre-read' | 'draft-edit';

interface SimulatedConflict {
  incomingDiskContent: string;
}

const REPO_FILE_LIST: FileNode[] = Object.values(MOCK_FILES_BY_PATH);
const REPO_PATHS: string[] = REPO_FILE_LIST.map((f) => f.path);
const PREPARED_REPO_TREE = prepareFileTreeInput(REPO_PATHS);

function mapMockGitStatus(status: FileNode['gitStatus']): GitStatus | null {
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

const BASE_GIT_STATUS_ENTRIES: GitStatusEntry[] = REPO_FILE_LIST.flatMap((node) => {
  const mapped = mapMockGitStatus(node.gitStatus);
  return mapped ? [{ path: node.path, status: mapped }] : [];
});

function buildExternalDiskMutation(filePath: string, currentDisk: string): string {
  if (filePath.endsWith('runner.go')) {
    return currentDisk.replace(
      'return StepOutcome{Continue: true, TruncatedRecovery: true}, nil',
      'r.telemetry.RecordTruncatedTurn(sess.ID)\n\t\treturn StepOutcome{Continue: true, TruncatedRecovery: true}, nil'
    );
  }
  return `// 外部进程刚刚写入的磁盘更新\n${currentDisk}`;
}

function buildSeededLocalDraft(filePath: string, currentDisk: string): string {
  if (filePath.endsWith('runner.go')) {
    return currentDisk.replace(
      '// 输出触及长度上限时剥离未闭合工具帧，避免执行半截 JSON 参数',
      '// 输出触及长度上限时剥离未闭合工具帧，避免执行半截 JSON 参数\n\t// 本地草稿备注：写回提示前保持日志序号单调递增'
    );
  }
  return `${currentDisk}\n// 本地尚未保存的修改草稿\n`;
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
  const {
    theme,
    activeSession,
    setSessionBindingMode,
    activeMessages,
    focusedDiffActionId,
    focusedFilePath,
    toastMessage,
    notify,
  } = useWorkbench();

  const [subMode, setSubMode] = useState<FilesSubMode>('tree-editor');
  const [treeCollapsed, setTreeCollapsed] = useState<boolean>(false);

  const [selectedFilePath, setSelectedFilePath] = useState<string>(
    focusedFilePath && MOCK_FILES_BY_PATH[focusedFilePath]
      ? focusedFilePath
      : 'pkg/core/loop/runner.go'
  );
  const [editorMode, setEditorMode] = useState<EditorSurfaceMode>('pierre-read');
  const [diskContents, setDiskContents] = useState<Record<string, string>>(() => {
    const initial: Record<string, string> = {};
    for (const node of REPO_FILE_LIST) {
      initial[node.path] = node.content ?? '';
    }
    return initial;
  });
  const [draftContents, setDraftContents] = useState<Record<string, string>>({});
  const [conflictsByPath, setConflictsByPath] = useState<
    Record<string, SimulatedConflict | undefined>
  >({});
  const [comparingConflictDiff, setComparingConflictDiff] = useState<boolean>(false);

  const [diffStyle, setDiffStyle] = useState<'unified' | 'split'>('unified');
  const [wrapLines, setWrapLines] = useState<boolean>(false);
  const [selectedGitFilePath, setSelectedGitFilePath] = useState<string>(
    MOCK_GIT_CHANGES[0]?.filePath ?? 'pkg/core/loop/runner.go'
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
    for (const mockDiff of MOCK_ACTION_DIFFS) {
      if (!byId.has(mockDiff.actionId)) {
        byId.set(mockDiff.actionId, mockDiff);
      }
    }
    return Array.from(byId.values());
  }, [activeMessages]);

  const [selectedActionId, setSelectedActionId] = useState<string>(
    focusedDiffActionId ?? actionDiffs[0]?.actionId ?? 'act_04'
  );

  /* 跨槽位联动：点击对话中的「在文件中查看」自动切换至对应历史修改快照 */
  const lastHandledNavRef = useRef<string | null>(null);
  useEffect(() => {
    if (!focusedDiffActionId) return;
    const navSignature = `${focusedDiffActionId}::${toastMessage ?? ''}`;
    if (lastHandledNavRef.current === navSignature) return;
    lastHandledNavRef.current = navSignature;

    setSubMode('action-diffs');
    setSelectedActionId(focusedDiffActionId);
    if (focusedFilePath && MOCK_FILES_BY_PATH[focusedFilePath]) {
      setSelectedFilePath(focusedFilePath);
    }
  }, [focusedDiffActionId, focusedFilePath, toastMessage]);

  /* 真实 @pierre/trees 实例 */
  const { model: treeModel } = useFileTree({
    preparedInput: PREPARED_REPO_TREE,
    gitStatus: BASE_GIT_STATUS_ENTRIES,
    icons: 'standard',
    density: 'compact',
    flattenEmptyDirectories: true,
    initialExpansion: 'open',
    initialSelectedPaths: [selectedFilePath],
    fileTreeSearchMode: 'hide-non-matches',
    search: false,
  });

  const treePrimarySelectedPath = useFileTreeSelector(treeModel, selectPrimaryPath);
  const treeFocusedPath = useFileTreeSelector(treeModel, selectFocusedPath);
  const treeSearchValue = useFileTreeSelector(treeModel, selectSearchValue);

  useEffect(() => {
    const candidate = treePrimarySelectedPath ?? treeFocusedPath;
    if (candidate && MOCK_FILES_BY_PATH[candidate]) {
      setSelectedFilePath((prev) => (prev === candidate ? prev : candidate));
    }
  }, [treePrimarySelectedPath, treeFocusedPath]);

  useEffect(() => {
    const merged = new Map<string, GitStatus>();
    for (const entry of BASE_GIT_STATUS_ENTRIES) {
      merged.set(entry.path, entry.status);
    }
    for (const [path, draft] of Object.entries(draftContents)) {
      if (draft !== undefined && draft !== diskContents[path]) {
        if (!merged.has(path)) {
          merged.set(path, 'modified');
        }
      }
    }
    treeModel.setGitStatus(
      Array.from(merged.entries()).map(([path, status]) => ({ path, status }))
    );
  }, [treeModel, draftContents, diskContents]);

  const selectFileProgrammatically = useCallback(
    (path: string) => {
      if (!MOCK_FILES_BY_PATH[path]) return;
      setSelectedFilePath(path);
      const handle = treeModel.getItem(path);
      if (handle && !handle.isDirectory()) {
        handle.select();
        treeModel.scrollToPath(path, { offset: 'nearest', focus: false });
      }
    },
    [treeModel]
  );

  const treeHostStyle = useMemo(() => getPierreTreeHostStyle(theme), [theme]);
  const diffHostStyle = useMemo(
    () => getPierreDiffHostStyle(theme, { compact: false, surface: 'code' }),
    [theme]
  );

  const activeFileNode = MOCK_FILES_BY_PATH[selectedFilePath] ?? REPO_FILE_LIST[0];
  const currentDiskText = diskContents[activeFileNode.path] ?? activeFileNode.content ?? '';
  const currentDraftText = draftContents[activeFileNode.path];
  const effectiveEditorText = currentDraftText ?? currentDiskText;
  const hasUnsavedDraft =
    currentDraftText !== undefined && currentDraftText !== currentDiskText;
  const activeConflict = conflictsByPath[activeFileNode.path];

  const handleDraftChange = useCallback(
    (nextText: string) => {
      setDraftContents((prev) => ({
        ...prev,
        [activeFileNode.path]: nextText,
      }));
    },
    [activeFileNode.path]
  );

  const handleSaveDraft = useCallback(() => {
    if (currentDraftText === undefined) return;
    setDiskContents((prev) => ({
      ...prev,
      [activeFileNode.path]: currentDraftText,
    }));
    setDraftContents((prev) => {
      const next = { ...prev };
      delete next[activeFileNode.path];
      return next;
    });
    setConflictsByPath((prev) => {
      const next = { ...prev };
      delete next[activeFileNode.path];
      return next;
    });
    setComparingConflictDiff(false);
    notify(`已保存 ${activeFileNode.name}`);
  }, [activeFileNode.name, activeFileNode.path, currentDraftText, notify]);

  const handleDiscardDraft = useCallback(() => {
    setDraftContents((prev) => {
      const next = { ...prev };
      delete next[activeFileNode.path];
      return next;
    });
    setComparingConflictDiff(false);
    notify(`已放弃 ${activeFileNode.name} 的未保存草稿`);
  }, [activeFileNode.name, activeFileNode.path, notify]);

  const handleToggleSimulateConflict = useCallback(() => {
    const path = activeFileNode.path;
    if (conflictsByPath[path]) {
      setConflictsByPath((prev) => {
        const next = { ...prev };
        delete next[path];
        return next;
      });
      setComparingConflictDiff(false);
      notify('已结束外部修改冲突模拟');
      return;
    }

    const baseDisk = diskContents[path] ?? '';
    if (draftContents[path] === undefined || draftContents[path] === baseDisk) {
      const seededDraft = buildSeededLocalDraft(path, baseDisk);
      setDraftContents((prev) => ({ ...prev, [path]: seededDraft }));
    }

    const incomingDisk = buildExternalDiskMutation(path, baseDisk);
    setConflictsByPath((prev) => ({
      ...prev,
      [path]: { incomingDiskContent: incomingDisk },
    }));
    setEditorMode('draft-edit');
    setComparingConflictDiff(false);
    notify(`检测到 ${activeFileNode.name} 发生外部修改，已保护本地草稿`);
  }, [activeFileNode.name, activeFileNode.path, conflictsByPath, diskContents, draftContents, notify]);

  const handleKeepLocalDraft = useCallback(() => {
    const path = activeFileNode.path;
    const conflict = conflictsByPath[path];
    if (!conflict) return;
    setDiskContents((prev) => ({
      ...prev,
      [path]: conflict.incomingDiskContent,
    }));
    setConflictsByPath((prev) => {
      const next = { ...prev };
      delete next[path];
      return next;
    });
    setComparingConflictDiff(false);
    notify(`已保留 ${activeFileNode.name} 的本地草稿`);
  }, [activeFileNode.name, activeFileNode.path, conflictsByPath, notify]);

  const handleAdoptExternalDisk = useCallback(() => {
    const path = activeFileNode.path;
    const conflict = conflictsByPath[path];
    if (!conflict) return;
    setDiskContents((prev) => ({
      ...prev,
      [path]: conflict.incomingDiskContent,
    }));
    setDraftContents((prev) => {
      const next = { ...prev };
      delete next[path];
      return next;
    });
    setConflictsByPath((prev) => {
      const next = { ...prev };
      delete next[path];
      return next;
    });
    setComparingConflictDiff(false);
    notify(`已重新加载 ${activeFileNode.name} 的磁盘最新版本`);
  }, [activeFileNode.name, activeFileNode.path, conflictsByPath, notify]);

  const activePierreFile = useMemo<FileContents>(
    () => ({
      name: activeFileNode.path,
      contents: effectiveEditorText,
    }),
    [activeFileNode.path, effectiveEditorText]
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

  const conflictDiffOptions = useMemo(
    () =>
      createPierreDiffOptions({
        theme,
        diffStyle: 'unified',
        overflow: 'scroll',
        disableFileHeader: true,
      }),
    [theme]
  );

  const conflictIncomingFile = useMemo<FileContents | null>(
    () =>
      activeConflict
        ? {
            name: activeFileNode.path,
            contents: activeConflict.incomingDiskContent,
          }
        : null,
    [activeConflict, activeFileNode.path]
  );

  const conflictLocalDraftFile = useMemo<FileContents | null>(
    () =>
      activeConflict
        ? {
            name: activeFileNode.path,
            contents: effectiveEditorText,
          }
        : null,
    [activeConflict, activeFileNode.path, effectiveEditorText]
  );

  const activeGitChange =
    MOCK_GIT_CHANGES.find((c) => c.filePath === selectedGitFilePath) ??
    MOCK_GIT_CHANGES[0];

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

  const editorLines = useMemo(
    () => effectiveEditorText.split('\n'),
    [effectiveEditorText]
  );

  /* ==========================================================================
   * 空状态 1：纯对话模式（未关联本地目录）
   * ========================================================================== */
  if (activeSession.bindingMode === 'unbound_chat') {
    return (
      <div className="flex h-full flex-col items-center justify-center px-6 py-10 text-center select-none">
        <div className="max-w-[300px] space-y-3.5">
          <img
            src={
              theme === 'dark'
                ? '/brand/svg/eri-icon-macos.svg'
                : '/brand/svg/eri-mark.svg'
            }
            alt="Eri"
            className="mx-auto h-11 w-11 object-contain opacity-90"
            draggable={false}
          />
          <div className="space-y-1.5">
            <h3
              className="text-[14px] font-medium"
              style={{ color: 'var(--text-primary)' }}
            >
              纯对话模式（未绑定本地目录）
            </h3>
            <p
              className="text-[12.5px] leading-relaxed"
              style={{ color: 'var(--text-secondary)' }}
            >
              Project 会话支持跨设备漫游，本机目录仅在需要浏览与修改代码时按需绑定。
            </p>
          </div>
          <div className="pt-1">
            <button
              type="button"
              onClick={() => setSessionBindingMode(activeSession.id, 'bound_repo')}
              className="eri-btn-primary inline-flex items-center justify-center rounded-lg px-4 py-1.5 text-[12.5px] font-medium"
            >
              绑定本地 Worktree
            </button>
          </div>
        </div>
      </div>
    );
  }

  /* ==========================================================================
   * 阻断状态 2：独立工作树缺失（拒绝静默回退主目录）
   * ========================================================================== */
  if (activeSession.bindingMode === 'worktree_missing') {
    const missingWorktree = activeSession.worktreePath ?? '/worktrees/fix-len';
    const rootDir = activeSession.localDir ?? '/Users/dev/src/eri';

    return (
      <div className="flex h-full flex-col justify-center px-6 py-10 select-none">
        <div className="mx-auto max-w-[330px] space-y-4">
          <div className="flex items-center gap-2">
            <ShieldAlert
              size={18}
              className="shrink-0"
              style={{ color: 'var(--status-warning-text)' }}
            />
            <h3
              className="text-[14px] font-medium leading-snug"
              style={{ color: 'var(--text-primary)' }}
            >
              专用 Worktree 未就绪，已拒绝静默回退至主仓库
            </h3>
          </div>

          <p
            className="text-[12.5px] leading-relaxed"
            style={{ color: 'var(--text-secondary)' }}
          >
            当前会话绑定的 Worktree <code className="font-mono text-[12px]">{missingWorktree}</code>{' '}
            不存在或已被清理。为防止跨分支误改主目录{' '}
            <code className="font-mono text-[12px]">{rootDir}</code>，代码读写已暂停。
          </p>

          <div className="flex items-center gap-2.5 pt-1">
            <button
              type="button"
              onClick={() => setSessionBindingMode(activeSession.id, 'bound_repo')}
              className="eri-btn-primary inline-flex items-center justify-center rounded-lg px-3.5 py-1.5 text-[12.5px] font-medium"
            >
              重新绑定 Worktree
            </button>

            <button
              type="button"
              onClick={() => setSessionBindingMode(activeSession.id, 'unbound_chat')}
              className="inline-flex items-center justify-center rounded-lg px-3 py-1.5 text-[12.5px] transition-colors hover:bg-[var(--bg-hover)]"
              style={{
                border: '1px solid var(--border-default)',
                color: 'var(--text-secondary)',
              }}
            >
              切换为纯对话
            </button>
          </div>
        </div>
      </div>
    );
  }

  /* ==========================================================================
   * 已关联代码工作区：文件 | 变更 | 历史修改
   * ========================================================================== */
  const totalGitAdded = MOCK_GIT_CHANGES.reduce((acc, c) => acc + c.addedLines, 0);
  const totalGitRemoved = MOCK_GIT_CHANGES.reduce((acc, c) => acc + c.removedLines, 0);
  const hasAnyConflict = Object.values(conflictsByPath).some(Boolean);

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
                className="relative inline-flex h-full items-center gap-1.5 text-[12.5px] transition-colors"
                style={{
                  color: active ? 'var(--text-primary)' : 'var(--text-muted)',
                  fontWeight: active ? 500 : 400,
                }}
              >
                <span>{tab.label}</span>
                {tab.id === 'tree-editor' && hasAnyConflict && (
                  <span
                    className="h-1.5 w-1.5 rounded-full"
                    style={{ backgroundColor: 'var(--status-warning)' }}
                  />
                )}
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

      {/* ====================================================================
       * 子视图 1：文件（Pierre Trees + 浏览/编辑 + 外部冲突草稿保护）
       * ==================================================================== */}
      {subMode === 'tree-editor' && (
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
                className="h-6.5 w-full rounded-md pl-6.5 pr-6 text-[12px] outline-none transition-colors"
                style={{
                  backgroundColor: 'var(--bg-input)',
                  border: '1px solid var(--border-subtle)',
                  color: 'var(--text-primary)',
                }}
              />
              {treeSearchValue && (
                <button
                  type="button"
                  onClick={() => treeModel.closeSearch()}
                  className="absolute right-1.5 top-1/2 -translate-y-1/2 inline-flex h-4 w-4 items-center justify-center rounded hover:bg-[var(--bg-hover)]"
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
              className="inline-flex items-center gap-0.5 rounded px-1.5 py-0.5 text-[11.5px] transition-colors hover:bg-[var(--bg-hover)] shrink-0"
              style={{ color: 'var(--text-muted)' }}
            >
              {treeCollapsed ? <ChevronDown size={12.5} /> : <ChevronUp size={12.5} />}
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
              {hasUnsavedDraft && (
                <span
                  className="text-[11px] shrink-0"
                  style={{ color: 'var(--accent-text)' }}
                >
                  · 草稿未保存
                </span>
              )}
            </div>

            <div className="flex items-center gap-2.5 shrink-0 text-[12px]">
              <div className="inline-flex items-center gap-2">
                <button
                  type="button"
                  onClick={() => setEditorMode('pierre-read')}
                  className="transition-colors"
                  style={{
                    color:
                      editorMode === 'pierre-read'
                        ? 'var(--text-primary)'
                        : 'var(--text-muted)',
                    fontWeight: editorMode === 'pierre-read' ? 500 : 400,
                  }}
                >
                  浏览
                </button>
                <span style={{ color: 'var(--border-default)' }}>/</span>
                <button
                  type="button"
                  onClick={() => setEditorMode('draft-edit')}
                  className="transition-colors"
                  style={{
                    color:
                      editorMode === 'draft-edit'
                        ? 'var(--text-primary)'
                        : 'var(--text-muted)',
                    fontWeight: editorMode === 'draft-edit' ? 500 : 400,
                  }}
                >
                  编辑
                </button>
              </div>

              <button
                type="button"
                role="switch"
                aria-checked={Boolean(activeConflict)}
                onClick={handleToggleSimulateConflict}
                className="rounded-md px-2 py-0.5 text-[11.5px] transition-colors"
                style={{
                  backgroundColor: activeConflict
                    ? 'var(--status-warning-bg)'
                    : 'var(--bg-subtle)',
                  color: activeConflict
                    ? 'var(--status-warning-text)'
                    : 'var(--text-secondary)',
                }}
              >
                模拟外部修改冲突
              </button>
            </div>
          </div>

          {/* 非破坏性冲突处理横幅（绝不静默覆盖草稿） */}
          {activeConflict && (
            <div
              className="px-3 py-2.5 shrink-0 space-y-2 eri-hairline-b"
              style={{ backgroundColor: 'var(--status-warning-bg)' }}
              role="alert"
            >
              <div className="flex items-start gap-2 text-[12.5px] leading-relaxed">
                <AlertTriangle
                  size={14}
                  className="mt-0.5 shrink-0"
                  style={{ color: 'var(--status-warning-text)' }}
                />
                <span style={{ color: 'var(--text-primary)' }}>
                  检测到磁盘文件已被外部修改，本地草稿已完整保留，未自动覆盖。
                </span>
              </div>

              <div className="flex flex-wrap items-center justify-between gap-2 pl-5.5 text-[12px]">
                <button
                  type="button"
                  onClick={() => setComparingConflictDiff((v) => !v)}
                  className="font-medium transition-colors hover:opacity-80"
                  style={{ color: 'var(--accent-text)' }}
                >
                  {comparingConflictDiff ? '返回草稿编辑' : '对比磁盘与草稿 Diff'}
                </button>

                <div className="flex items-center gap-2">
                  <button
                    type="button"
                    onClick={handleAdoptExternalDisk}
                    className="rounded-md px-2.5 py-1 transition-colors hover:bg-[var(--bg-hover)]"
                    style={{ color: 'var(--text-secondary)' }}
                  >
                    重新加载磁盘版本
                  </button>
                  <button
                    type="button"
                    onClick={handleKeepLocalDraft}
                    className="eri-btn-primary rounded-md px-2.5 py-1 font-medium"
                  >
                    保留本地草稿
                  </button>
                </div>
              </div>
            </div>
          )}

          {/* 代码阅读 / 草稿编辑 / 冲突差异视图 */}
          <div
            className="flex-1 min-h-0 overflow-auto flex flex-col"
            style={{ backgroundColor: 'var(--bg-code)' }}
          >
            {activeConflict && comparingConflictDiff && conflictIncomingFile && conflictLocalDraftFile ? (
              <div className="flex-1 min-h-0 overflow-auto">
                <div
                  className="flex items-center justify-between px-3 py-1.5 text-[11.5px] eri-hairline-b"
                  style={{
                    backgroundColor: 'var(--bg-panel)',
                    color: 'var(--text-secondary)',
                  }}
                >
                  <span>基准：外部磁盘新版本</span>
                  <span style={{ color: 'var(--accent-text)' }}>新增：当前保留的本地草稿</span>
                </div>
                <MultiFileDiff
                  oldFile={conflictIncomingFile}
                  newFile={conflictLocalDraftFile}
                  options={conflictDiffOptions}
                  style={diffHostStyle}
                />
              </div>
            ) : editorMode === 'pierre-read' ? (
              <div className="flex-1 min-h-0 overflow-auto">
                <PierreFile
                  file={activePierreFile}
                  options={pierreFileOptions}
                  style={diffHostStyle}
                />
              </div>
            ) : (
              <div className="flex flex-1 min-h-0 overflow-auto font-mono text-[12.5px] leading-[20px]">
                <div
                  className="select-none py-2.5 px-2.5 text-right tabular-nums shrink-0 eri-hairline-r"
                  style={{
                    backgroundColor: 'var(--bg-code)',
                    color: 'var(--text-faint)',
                    minWidth: '3rem',
                  }}
                  aria-hidden="true"
                >
                  {editorLines.map((_, i) => (
                    <div key={i}>{i + 1}</div>
                  ))}
                </div>

                <textarea
                  value={effectiveEditorText}
                  onChange={(e) => handleDraftChange(e.target.value)}
                  spellCheck={false}
                  aria-label={`编辑 ${activeFileNode.path}`}
                  className="flex-1 min-h-full resize-none bg-transparent py-2.5 px-3 font-mono text-[12.5px] leading-[20px] outline-none whitespace-pre"
                  style={{
                    color: 'var(--text-primary)',
                    tabSize: 2,
                  }}
                />
              </div>
            )}
          </div>

          {/* 仅在存在未保存草稿时浮现的轻量保存栏 */}
          {hasUnsavedDraft && (
            <div
              className="flex items-center justify-end gap-2 px-3 py-1.5 text-[12px] shrink-0 eri-hairline-t"
              style={{ backgroundColor: 'var(--bg-panel)' }}
            >
              <button
                type="button"
                onClick={handleDiscardDraft}
                className="rounded-md px-2.5 py-1 transition-colors hover:bg-[var(--bg-hover)]"
                style={{ color: 'var(--text-secondary)' }}
              >
                放弃修改
              </button>
              <button
                type="button"
                onClick={handleSaveDraft}
                className="eri-btn-primary rounded-md px-3 py-1 font-medium"
              >
                保存草稿
              </button>
            </div>
          )}
        </div>
      )}

      {/* ====================================================================
       * 子视图 2：变更（当前工作树 Git 差异 · @pierre/diffs）
       * ==================================================================== */}
      {subMode === 'git-changes' && (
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
              <span className="truncate">{activeSession.gitBranch ?? 'HEAD'}</span>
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
            {MOCK_GIT_CHANGES.map((change) => {
              const selected = change.filePath === activeGitChange?.filePath;
              return (
                <button
                  key={change.filePath}
                  type="button"
                  onClick={() => setSelectedGitFilePath(change.filePath)}
                  className="flex items-center justify-between gap-2 px-3 py-1.5 text-left transition-colors hover:bg-[var(--bg-hover)]"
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
      {subMode === 'action-diffs' && (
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
                  className="flex items-center justify-between gap-2 px-3 py-2 text-left transition-colors hover:bg-[var(--bg-hover)]"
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
