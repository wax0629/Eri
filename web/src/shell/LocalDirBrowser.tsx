import { useCallback, useEffect, useMemo, useRef, useState, type KeyboardEvent } from 'react';
import * as Dialog from '@radix-ui/react-dialog';
import {
  ArrowUp,
  Check,
  ChevronRight,
  Eye,
  EyeOff,
  Folder,
  FolderGit2,
  FolderPlus,
  Home,
  X,
} from 'lucide-react';
import {
  formatHostDirError,
  fsApi,
  isHostDirErrorCode,
  type FsApi,
  type HostDirEntry,
  type HostDirShortcut,
  type HostDirsResponse,
} from '../api/fs';

export interface LocalDirSelection {
  path: string;
  isGitRepo: boolean;
}

export type ResolveHostDirResult =
  | { ok: true; selection: LocalDirSelection }
  | { ok: false; error: string };

export async function resolveHostDirPath(
  rawPath: string,
  currentSelection?: LocalDirSelection | null,
  fsClient: FsApi = fsApi
): Promise<ResolveHostDirResult> {
  const trimmed = rawPath.trim();
  if (!trimmed) return { ok: false, error: '请输入或选择本机目录路径' };
  const needsHomeExpand = trimmed === '~' || trimmed.startsWith('~/');
  if (!needsHomeExpand && currentSelection && currentSelection.path === trimmed) {
    return { ok: true, selection: currentSelection };
  }
  try {
    const res = await fsClient.listHostDirs({ path: trimmed, limit: 1 });
    return {
      ok: true,
      selection: { path: res.path, isGitRepo: Boolean(res.is_git_repo) },
    };
  } catch (err) {
    return { ok: false, error: formatHostDirError(err, '读取本机目录失败') };
  }
}

export interface LocalDirBrowserProps {
  initialPath?: string;
  selectedPath?: string;
  controlledPathInput?: string;
  onPathInputChange?: (value: string) => void;
  onSelect: (selection: LocalDirSelection) => void;
  onConfirm?: (selection: LocalDirSelection) => void;
  initialAutoSelect?: boolean;
  onInitialFallback?: (fallbackDir: LocalDirSelection) => void;
  inputId?: string;
  compact?: boolean;
  disabled?: boolean;
  fsClient?: FsApi;
  autoFocusInput?: boolean;
}

const SUGGEST_DEBOUNCE_MS = 160;
const SHORTCUT_LABELS: Record<string, string> = {
  home: '主目录',
  desktop: '桌面',
  documents: '文档',
  downloads: '下载',
};

export function splitPathForCompletion(raw: string): { parentPath: string; prefix: string } | null {
  const trimmed = raw.trimStart();
  if (!trimmed) return null;
  if (trimmed === '~' || trimmed === '~/') return { parentPath: '~', prefix: '' };
  if (trimmed === '/') return { parentPath: '/', prefix: '' };
  if (!trimmed.startsWith('/') && !trimmed.startsWith('~/')) return null;
  if (trimmed.endsWith('/')) {
    const stripped = trimmed.replace(/\/+$/, '');
    return { parentPath: stripped || (trimmed.startsWith('~') ? '~' : '/'), prefix: '' };
  }
  const lastSlash = trimmed.lastIndexOf('/');
  if (lastSlash < 0) return null;
  return {
    parentPath: lastSlash === 0 ? '/' : trimmed.slice(0, lastSlash),
    prefix: trimmed.slice(lastSlash + 1),
  };
}

function getParentPathCandidate(dirPath: string): string | null {
  const normalized = dirPath.trim().replace(/\\/g, '/').replace(/\/+$/, '');
  if (!normalized || normalized === '/') return null;
  const idx = normalized.lastIndexOf('/');
  return idx <= 0 ? '/' : normalized.slice(0, idx);
}

function buildBreadcrumbs(dirPath: string): Array<{ label: string; path: string }> {
  if (!dirPath) return [];
  const normalized = dirPath.replace(/\\/g, '/');
  const isPosixRoot = normalized.startsWith('/');
  const parts = normalized.split('/').filter(Boolean);
  const segments: Array<{ label: string; path: string }> = isPosixRoot ? [{ label: '/', path: '/' }] : [];
  let acc = '';
  for (const part of parts) {
    acc = isPosixRoot ? `${acc}/${part}` : acc ? `${acc}/${part}` : part;
    segments.push({ label: part, path: acc });
  }
  return segments;
}

function GitTag() {
  return (
    <span
      className="shrink-0 rounded-xs px-1.5 py-0.5 text-[10.5px] font-medium"
      style={{ backgroundColor: 'var(--status-info-bg)', color: 'var(--status-info-text)' }}
    >
      Git
    </span>
  );
}

function DirIcon({ isGitRepo }: { isGitRepo: boolean }) {
  return isGitRepo ? (
    <FolderGit2 size={14} className="shrink-0" style={{ color: 'var(--accent-text)' }} />
  ) : (
    <Folder size={14} className="shrink-0" style={{ color: 'var(--text-muted)' }} />
  );
}

export function LocalDirBrowser({
  initialPath,
  selectedPath,
  controlledPathInput,
  onPathInputChange,
  onSelect,
  onConfirm,
  initialAutoSelect,
  onInitialFallback,
  inputId,
  compact = false,
  disabled = false,
  fsClient = fsApi,
  autoFocusInput = false,
}: LocalDirBrowserProps) {
  const [dirData, setDirData] = useState<HostDirsResponse | null>(null);
  const [shortcuts, setShortcuts] = useState<HostDirShortcut[]>([]);
  const [localInput, setLocalInput] = useState(initialPath ?? '');
  const [showHidden, setShowHidden] = useState(false);
  const [loading, setLoading] = useState(true);
  const [browseError, setBrowseError] = useState<string | null>(null);
  const [fallbackNotice, setFallbackNotice] = useState<string | null>(null);

  const [suggestions, setSuggestions] = useState<HostDirEntry[]>([]);
  const [suggestOpen, setSuggestOpen] = useState(false);
  const [activeSuggestIdx, setActiveSuggestIdx] = useState(-1);

  const [creatingDir, setCreatingDir] = useState(false);
  const [newDirName, setNewDirName] = useState('');
  const [createDirBusy, setCreateDirBusy] = useState(false);
  const [createDirError, setCreateDirError] = useState<string | null>(null);

  const pathInputRef = useRef<HTMLInputElement | null>(null);
  const newDirInputRef = useRef<HTMLInputElement | null>(null);
  const listRef = useRef<HTMLDivElement | null>(null);

  const browseSeqRef = useRef(0);
  const browseAbortRef = useRef<AbortController | null>(null);
  const suggestSeqRef = useRef(0);
  const suggestAbortRef = useRef<AbortController | null>(null);
  const suggestTimerRef = useRef<number | null>(null);
  const mountedRef = useRef(true);
  const onSelectRef = useRef(onSelect);
  onSelectRef.current = onSelect;
  const onPathInputChangeRef = useRef(onPathInputChange);
  onPathInputChangeRef.current = onPathInputChange;
  const onInitialFallbackRef = useRef(onInitialFallback);
  onInitialFallbackRef.current = onInitialFallback;

  const isInputControlled = controlledPathInput !== undefined;
  const pathInputValue = isInputControlled ? controlledPathInput : localInput;
  const interactionDisabled = disabled || createDirBusy;

  const setPathInput = useCallback(
    (next: string, notifyParent: boolean) => {
      if (!isInputControlled) setLocalInput(next);
      if (notifyParent) onPathInputChangeRef.current?.(next);
    },
    [isInputControlled]
  );

  const cancelPendingSuggestions = useCallback(() => {
    if (suggestTimerRef.current !== null) {
      window.clearTimeout(suggestTimerRef.current);
      suggestTimerRef.current = null;
    }
    suggestAbortRef.current?.abort();
    suggestAbortRef.current = null;
    suggestSeqRef.current += 1;
    setSuggestions([]);
    setSuggestOpen(false);
    setActiveSuggestIdx(-1);
  }, []);

  const loadDirectory = useCallback(
    async (
      targetPath: string | undefined,
      opts?: {
        showHiddenOverride?: boolean;
        selectPathAfter?: string;
        syncInput?: boolean;
        allowInitialFallback?: boolean;
        notifySelection?: boolean;
      }
    ) => {
      const seq = ++browseSeqRef.current;
      browseAbortRef.current?.abort();
      const ac = new AbortController();
      browseAbortRef.current = ac;

      cancelPendingSuggestions();
      setLoading(true);
      setBrowseError(null);
      if (!opts?.allowInitialFallback) setFallbackNotice(null);

      const hiddenFlag = opts?.showHiddenOverride ?? showHidden;
      try {
        const res = await fsClient.listHostDirs(
          { path: targetPath || undefined, show_hidden: hiddenFlag, limit: 200 },
          ac.signal
        );
        if (!mountedRef.current || ac.signal.aborted || browseSeqRef.current !== seq) return;
        setDirData(res);
        if (res.shortcuts.length > 0) setShortcuts(res.shortcuts);
        setLoading(false);

        const targetSelectionPath = opts?.selectPathAfter ?? res.path;
        const matched = opts?.selectPathAfter
          ? res.entries.find((e) => e.path === opts.selectPathAfter)
          : undefined;
        const selection: LocalDirSelection = matched
          ? { path: matched.path, isGitRepo: matched.is_git_repo }
          : { path: targetSelectionPath, isGitRepo: res.is_git_repo };

        if (opts?.syncInput !== false) {
          setPathInput(selection.path, Boolean(opts?.notifySelection));
        }
        if (opts?.notifySelection !== false) {
          onSelectRef.current(selection);
        }
      } catch (err) {
        if (!mountedRef.current || ac.signal.aborted || browseSeqRef.current !== seq) return;

        if (opts?.allowInitialFallback && targetPath && isHostDirErrorCode(err, 'not_found')) {
          const parentCandidate = getParentPathCandidate(targetPath);
          for (const candidate of parentCandidate ? [parentCandidate, undefined] : [undefined]) {
            try {
              const res = await fsClient.listHostDirs(
                { path: candidate, show_hidden: hiddenFlag, limit: 200 },
                ac.signal
              );
              if (!mountedRef.current || ac.signal.aborted || browseSeqRef.current !== seq) return;
              setDirData(res);
              if (res.shortcuts.length > 0) setShortcuts(res.shortcuts);
              setLoading(false);
              if (!isInputControlled) setLocalInput('');
              setFallbackNotice('原目录已不存在，已定位至可用目录，请重新选择');
              onInitialFallbackRef.current?.({
                path: res.path,
                isGitRepo: Boolean(res.is_git_repo),
              });
              return;
            } catch {
              if (!mountedRef.current || ac.signal.aborted || browseSeqRef.current !== seq) return;
            }
          }
        }

        setLoading(false);
        setBrowseError(formatHostDirError(err, '读取本机目录失败'));
      }
    },
    [fsClient, showHidden, cancelPendingSuggestions, setPathInput]
  );

  useEffect(() => {
    mountedRef.current = true;
    const autoSelect = initialAutoSelect ?? !isInputControlled;
    void loadDirectory(initialPath?.trim() || undefined, {
      syncInput: autoSelect,
      allowInitialFallback: Boolean(initialPath?.trim()),
      notifySelection: autoSelect,
    });
    return () => {
      mountedRef.current = false;
      browseAbortRef.current?.abort();
      suggestAbortRef.current?.abort();
      if (suggestTimerRef.current !== null) window.clearTimeout(suggestTimerRef.current);
    };
    // Initial mount only; subsequent navigation is user-driven.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  useEffect(() => {
    if (autoFocusInput) pathInputRef.current?.focus();
  }, [autoFocusInput]);

  useEffect(() => {
    if (creatingDir) newDirInputRef.current?.focus();
  }, [creatingDir]);

  const scheduleSuggestions = useCallback(
    (rawValue: string) => {
      if (suggestTimerRef.current !== null) {
        window.clearTimeout(suggestTimerRef.current);
        suggestTimerRef.current = null;
      }
      suggestAbortRef.current?.abort();
      suggestAbortRef.current = null;
      const seq = ++suggestSeqRef.current;

      setSuggestOpen(false);
      setActiveSuggestIdx(-1);

      const parsed = splitPathForCompletion(rawValue);
      if (!parsed) {
        setSuggestions([]);
        return;
      }

      suggestTimerRef.current = window.setTimeout(() => {
        suggestTimerRef.current = null;
        const ac = new AbortController();
        suggestAbortRef.current = ac;
        void fsClient
          .listHostDirs(
            {
              path: parsed.parentPath,
              prefix: parsed.prefix || undefined,
              show_hidden: showHidden || parsed.prefix.startsWith('.'),
              limit: 20,
            },
            ac.signal
          )
          .then((res) => {
            if (!mountedRef.current || ac.signal.aborted || suggestSeqRef.current !== seq) return;
            setSuggestions(res.entries);
            setSuggestOpen(res.entries.length > 0);
            setActiveSuggestIdx(res.entries.length > 0 ? 0 : -1);
          })
          .catch(() => {
            if (!mountedRef.current || ac.signal.aborted || suggestSeqRef.current !== seq) return;
            setSuggestions([]);
            setSuggestOpen(false);
            setActiveSuggestIdx(-1);
          });
      }, SUGGEST_DEBOUNCE_MS);
    },
    [fsClient, showHidden]
  );

  const handleNavigate = (targetPath: string) => {
    if (interactionDisabled) return;
    setCreatingDir(false);
    setCreateDirError(null);
    void loadDirectory(targetPath, { syncInput: true, notifySelection: true });
  };

  const handleToggleHidden = () => {
    if (interactionDisabled) return;
    const nextHidden = !showHidden;
    setShowHidden(nextHidden);
    void loadDirectory(dirData?.path || undefined, {
      showHiddenOverride: nextHidden,
      syncInput: false,
      notifySelection: false,
    });
  };

  const handleSelectEntry = (entry: HostDirEntry) => {
    if (interactionDisabled) return;
    cancelPendingSuggestions();
    setPathInput(entry.path, true);
    onSelect({ path: entry.path, isGitRepo: entry.is_git_repo });
  };

  const handleSelectCurrentDir = () => {
    if (interactionDisabled || !dirData) return;
    cancelPendingSuggestions();
    setPathInput(dirData.path, true);
    onSelect({ path: dirData.path, isGitRepo: Boolean(dirData.is_git_repo) });
  };

  const handlePathKeyDown = (e: KeyboardEvent<HTMLInputElement>) => {
    if (suggestOpen && suggestions.length > 0) {
      if (e.key === 'ArrowDown') {
        e.preventDefault();
        setActiveSuggestIdx((prev) => (prev + 1) % suggestions.length);
        return;
      }
      if (e.key === 'ArrowUp') {
        e.preventDefault();
        setActiveSuggestIdx((prev) => (prev <= 0 ? suggestions.length - 1 : prev - 1));
        return;
      }
      if (e.key === 'Escape') {
        e.preventDefault();
        e.stopPropagation();
        cancelPendingSuggestions();
        return;
      }
      if (e.key === 'Enter' && !e.nativeEvent.isComposing && activeSuggestIdx >= 0) {
        e.preventDefault();
        const picked = suggestions[activeSuggestIdx];
        if (picked) handleNavigate(picked.path);
        return;
      }
    }
    if (e.key === 'Enter' && !e.nativeEvent.isComposing) {
      const trimmed = pathInputValue.trim();
      if (!trimmed) return;
      if (dirData && trimmed === dirData.path && onConfirm) {
        e.preventDefault();
        onConfirm({ path: dirData.path, isGitRepo: dirData.is_git_repo });
        return;
      }
      if (!isInputControlled || trimmed !== dirData?.path) {
        e.preventDefault();
        handleNavigate(trimmed);
      }
    }
  };

  const handleCreateDir = async () => {
    const parentPath = dirData?.path;
    const trimmedName = newDirName.trim();
    if (!parentPath || !trimmedName || createDirBusy || disabled) return;

    setCreateDirBusy(true);
    setCreateDirError(null);
    try {
      const created = await fsClient.createHostDir({ parent_path: parentPath, name: trimmedName });
      if (!mountedRef.current) return;
      const nextHidden = showHidden || created.name.startsWith('.');
      if (nextHidden !== showHidden) setShowHidden(nextHidden);
      setCreatingDir(false);
      setNewDirName('');
      await loadDirectory(created.parent_path, {
        showHiddenOverride: nextHidden,
        selectPathAfter: created.path,
        syncInput: true,
        notifySelection: true,
      });
      if (mountedRef.current && listRef.current) {
        const rows = listRef.current.querySelectorAll<HTMLElement>('[data-dir-path]');
        Array.from(rows)
          .find((el) => el.dataset.dirPath === created.path)
          ?.scrollIntoView?.({ block: 'nearest' });
      }
    } catch (err) {
      if (mountedRef.current) setCreateDirError(formatHostDirError(err, '创建文件夹失败'));
    } finally {
      if (mountedRef.current) setCreateDirBusy(false);
    }
  };

  const breadcrumbs = useMemo(() => buildBreadcrumbs(dirData?.path ?? ''), [dirData?.path]);
  const visibleBreadcrumbs = useMemo(
    () =>
      breadcrumbs.length <= 4
        ? { collapsed: false, items: breadcrumbs }
        : { collapsed: true, items: [breadcrumbs[0], ...breadcrumbs.slice(-3)] },
    [breadcrumbs]
  );
  const effectiveSelectedPath = selectedPath ?? pathInputValue;

  return (
    <div className="space-y-2" data-testid="local-dir-browser">
      <div className="relative">
        <div className="flex items-center gap-1.5">
          <button
            type="button"
            disabled={interactionDisabled || loading || !dirData?.parent_path}
            onClick={() => dirData?.parent_path && handleNavigate(dirData.parent_path)}
            className="eri-pressable-icon inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
            style={{ border: '1px solid var(--border-subtle)', color: 'var(--text-secondary)' }}
            title="返回上级目录"
            aria-label="返回上级目录"
            data-testid="dir-browser-up-btn"
          >
            <ArrowUp size={14} />
          </button>

          <input
            ref={pathInputRef}
            id={inputId}
            type="text"
            value={pathInputValue}
            onChange={(e) => {
              setPathInput(e.target.value, true);
              scheduleSuggestions(e.target.value);
            }}
            onKeyDown={handlePathKeyDown}
            onBlur={() => {
              window.setTimeout(() => {
                if (mountedRef.current) setSuggestOpen(false);
              }, 120);
            }}
            disabled={interactionDisabled}
            autoComplete="off"
            spellCheck={false}
            placeholder="/Users/you/projects 或 ~/..."
            aria-label="本机目录路径"
            aria-expanded={suggestOpen}
            aria-autocomplete="list"
            className="eri-search-input h-8 flex-1 min-w-0 rounded-md px-2.5 font-mono text-[12px] outline-none"
          />
        </div>

        {suggestOpen && suggestions.length > 0 && (
          <div
            role="listbox"
            data-testid="dir-browser-suggestions"
            className="eri-popover-surface absolute left-9 right-0 top-9 max-h-[180px] overflow-y-auto p-1"
          >
            {suggestions.map((item, idx) => (
              <button
                key={item.path}
                type="button"
                role="option"
                aria-selected={idx === activeSuggestIdx}
                data-selected={idx === activeSuggestIdx ? 'soft' : undefined}
                onMouseDown={(e) => {
                  e.preventDefault();
                  handleNavigate(item.path);
                }}
                className="eri-selectable-row flex w-full items-center justify-between gap-2 rounded-md px-2 py-1.5 text-left text-[12px]"
              >
                <div className="flex min-w-0 items-center gap-1.5">
                  <DirIcon isGitRepo={item.is_git_repo} />
                  <span className="truncate font-mono" style={{ color: 'var(--text-primary)' }} title={item.path}>
                    {item.name}
                  </span>
                </div>
                {item.is_git_repo && <GitTag />}
              </button>
            ))}
          </div>
        )}
      </div>

      {shortcuts.length > 0 && (
        <div className="flex flex-wrap items-center gap-1" data-testid="dir-browser-shortcuts">
          {shortcuts.map((sc) => {
            const isActive = dirData?.path === sc.path;
            return (
              <button
                key={sc.path}
                type="button"
                disabled={interactionDisabled}
                data-selected={isActive ? 'true' : undefined}
                onClick={() => handleNavigate(sc.path)}
                className="eri-pressable eri-selectable-row inline-flex h-6 items-center gap-1 rounded-md px-2 text-[11.5px]"
                style={{
                  border: '1px solid var(--border-subtle)',
                  color: isActive ? 'var(--text-primary)' : 'var(--text-secondary)',
                }}
                title={sc.path}
              >
                {sc.kind === 'home' && <Home size={12} className="shrink-0" />}
                <span className="max-w-[112px] truncate leading-none">
                  {SHORTCUT_LABELS[sc.kind] ?? sc.label}
                </span>
              </button>
            );
          })}
        </div>
      )}

      <div
        className="overflow-hidden rounded-lg"
        style={{ border: '1px solid var(--border-subtle)', backgroundColor: 'var(--bg-canvas)' }}
      >
        <div
          className="flex items-center justify-between gap-2 px-2.5 py-1.5 eri-hairline-b"
          style={{ backgroundColor: 'var(--bg-panel)' }}
        >
          <div className="flex min-w-0 flex-1 items-center gap-0.5 overflow-x-auto no-scrollbar text-[11.5px]">
            {visibleBreadcrumbs.items.map((seg, idx) => {
              const showEllipsis = visibleBreadcrumbs.collapsed && idx === 1;
              const isLast = idx === visibleBreadcrumbs.items.length - 1;
              return (
                <div key={seg.path} className="flex items-center gap-0.5 shrink-0">
                  {idx > 0 && <ChevronRight size={12} className="shrink-0" style={{ color: 'var(--text-muted)' }} />}
                  {showEllipsis && (
                    <>
                      <span style={{ color: 'var(--text-muted)' }}>…</span>
                      <ChevronRight size={12} className="shrink-0" style={{ color: 'var(--text-muted)' }} />
                    </>
                  )}
                  <button
                    type="button"
                    disabled={interactionDisabled || (!isLast && !seg.path)}
                    onClick={() => (isLast ? handleSelectCurrentDir() : handleNavigate(seg.path))}
                    className="eri-pressable rounded px-1 py-0.5 font-mono text-[11.5px] hover:bg-[var(--bg-hover)] disabled:opacity-100"
                    style={{ color: isLast ? 'var(--text-primary)' : 'var(--text-muted)', fontWeight: isLast ? 500 : 400 }}
                    title={isLast ? `选择当前目录：${seg.path}` : seg.path}
                    data-testid={isLast ? 'dir-browser-current-crumb' : undefined}
                  >
                    {seg.label}
                  </button>
                </div>
              );
            })}
            {dirData?.is_git_repo && (
              <span className="ml-1">
                <GitTag />
              </span>
            )}
          </div>

          <div className="flex shrink-0 items-center gap-1">
            <button
              type="button"
              disabled={interactionDisabled}
              aria-pressed={showHidden}
              onClick={handleToggleHidden}
              data-testid="dir-browser-toggle-hidden"
              className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
              style={{ color: showHidden ? 'var(--text-primary)' : 'var(--text-muted)' }}
              title={showHidden ? '隐藏点开头目录' : '显示隐藏目录'}
              aria-label={showHidden ? '隐藏点开头目录' : '显示隐藏目录'}
            >
              {showHidden ? <Eye size={14} /> : <EyeOff size={14} />}
            </button>

            <button
              type="button"
              disabled={interactionDisabled || !dirData?.path}
              onClick={() => {
                setCreatingDir((prev) => !prev);
                setCreateDirError(null);
              }}
              data-testid="dir-browser-new-folder-btn"
              className="eri-pressable inline-flex h-6 items-center gap-1 rounded-md px-1.5 text-[11.5px] hover:bg-[var(--bg-hover)]"
              style={{ color: 'var(--text-secondary)' }}
              title="在当前目录下新建空文件夹"
            >
              <FolderPlus size={12} className="shrink-0" />
              <span className="leading-none">新建文件夹</span>
            </button>
          </div>
        </div>

        {creatingDir && (
          <div
            className="space-y-1.5 px-2.5 py-2 eri-hairline-b"
            style={{ backgroundColor: 'var(--bg-code)' }}
            data-testid="dir-browser-new-folder-bar"
          >
            <div className="flex items-center gap-1.5">
              <input
                ref={newDirInputRef}
                type="text"
                value={newDirName}
                onChange={(e) => {
                  setNewDirName(e.target.value);
                  if (createDirError) setCreateDirError(null);
                }}
                onKeyDown={(e: KeyboardEvent<HTMLInputElement>) => {
                  if (e.key === 'Enter' && !e.nativeEvent.isComposing) {
                    e.preventDefault();
                    e.stopPropagation();
                    void handleCreateDir();
                  } else if (e.key === 'Escape') {
                    e.preventDefault();
                    e.stopPropagation();
                    setCreatingDir(false);
                    setNewDirName('');
                    setCreateDirError(null);
                  }
                }}
                disabled={createDirBusy}
                placeholder="输入新文件夹名称..."
                aria-label="新文件夹名称"
                data-testid="dir-browser-new-folder-input"
                className="eri-search-input h-7 flex-1 min-w-0 rounded-md px-2 text-[12px] outline-none"
              />
              <button
                type="button"
                disabled={createDirBusy || !newDirName.trim()}
                onClick={() => void handleCreateDir()}
                data-testid="dir-browser-new-folder-submit"
                className="eri-btn-primary inline-flex h-7 shrink-0 items-center justify-center rounded-md px-2.5 text-[12px] font-medium"
              >
                <span className="leading-none">{createDirBusy ? '创建中...' : '创建'}</span>
              </button>
              <button
                type="button"
                disabled={createDirBusy}
                onClick={() => {
                  setCreatingDir(false);
                  setNewDirName('');
                  setCreateDirError(null);
                }}
                className="eri-pressable-icon inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
                style={{ color: 'var(--text-muted)' }}
                aria-label="取消新建文件夹"
              >
                <X size={14} />
              </button>
            </div>
            {createDirError && (
              <div
                role="alert"
                data-testid="dir-browser-new-folder-error"
                className="rounded-md px-2 py-1 text-[11.5px]"
                style={{
                  backgroundColor: 'var(--status-danger-bg)',
                  border: '1px solid var(--status-danger-border)',
                  color: 'var(--status-danger-text)',
                }}
              >
                {createDirError}
              </div>
            )}
          </div>
        )}

        {fallbackNotice && (
          <div
            role="status"
            className="px-2.5 py-1.5 text-[11.5px] eri-hairline-b"
            style={{ backgroundColor: 'var(--status-warning-bg)', color: 'var(--status-warning-text)' }}
          >
            {fallbackNotice}
          </div>
        )}

        <div
          ref={listRef}
          className={`${compact ? 'h-[176px]' : 'h-[224px]'} overflow-y-auto p-1`}
          data-testid="dir-browser-list"
        >
          {loading ? (
            <div className="flex h-full items-center justify-center px-2.5 text-center text-[12px]" style={{ color: 'var(--text-muted)' }}>
              正在读取本机目录...
            </div>
          ) : browseError ? (
            <div
              role="alert"
              data-testid="dir-browser-error"
              className="m-1 rounded-md px-2.5 py-2 text-[12px]"
              style={{
                backgroundColor: 'var(--status-danger-bg)',
                border: '1px solid var(--status-danger-border)',
                color: 'var(--status-danger-text)',
              }}
            >
              {browseError}
            </div>
          ) : !dirData || dirData.entries.length === 0 ? (
            <div className="flex h-full flex-col items-center justify-center gap-2 px-2.5 text-center text-[12px]" style={{ color: 'var(--text-muted)' }}>
              <span>
                {dirData && effectiveSelectedPath === dirData.path
                  ? '当前目录下没有子文件夹，已选中当前目录'
                  : '当前目录下没有子文件夹，可直接选择当前目录或新建文件夹'}
              </span>
              {dirData && effectiveSelectedPath !== dirData.path && (
                <button
                  type="button"
                  disabled={interactionDisabled}
                  onClick={handleSelectCurrentDir}
                  data-testid="dir-browser-select-current-btn"
                  className="eri-pressable inline-flex h-7 items-center gap-1 rounded-md px-2.5 text-[11.5px] font-medium hover:bg-[var(--bg-hover)]"
                  style={{
                    border: '1px solid var(--border-subtle)',
                    color: 'var(--text-primary)',
                  }}
                >
                  <Check size={12} className="shrink-0" style={{ color: 'var(--accent-text)' }} />
                  <span className="leading-none">选择当前目录</span>
                </button>
              )}
            </div>
          ) : (
            <div className="space-y-0.5">
              {dirData.entries.map((entry) => {
                const isSelected = effectiveSelectedPath === entry.path;
                return (
                  <div
                    key={entry.path}
                    data-dir-path={entry.path}
                    data-selected={isSelected ? 'true' : undefined}
                    className={`eri-selectable-row flex items-center gap-1 rounded-md pr-1.5 ${
                      interactionDisabled ? 'pointer-events-none opacity-50' : ''
                    }`}
                  >
                    <button
                      type="button"
                      disabled={interactionDisabled}
                      onClick={() => handleSelectEntry(entry)}
                      onDoubleClick={() => handleNavigate(entry.path)}
                      className="flex min-w-0 flex-1 items-center gap-2 rounded-xs bg-transparent py-1.5 pl-2.5 pr-1 text-left text-[12.5px]"
                      title={entry.path}
                    >
                      <DirIcon isGitRepo={entry.is_git_repo} />
                      <span
                        className="min-w-0 flex-1 truncate"
                        style={{ color: 'var(--text-primary)', fontWeight: isSelected ? 500 : 400 }}
                      >
                        {entry.name}
                      </span>
                      {entry.is_git_repo && <GitTag />}
                      {isSelected && <Check size={12} className="shrink-0" style={{ color: 'var(--accent-text)' }} />}
                    </button>

                    <button
                      type="button"
                      disabled={interactionDisabled}
                      onClick={() => handleNavigate(entry.path)}
                      className="eri-pressable-icon inline-flex h-6 w-6 shrink-0 items-center justify-center rounded-sm text-[var(--text-muted)] hover:bg-[var(--bg-subtle)] hover:text-[var(--text-primary)]"
                      aria-label={`进入 ${entry.name}`}
                      title={`进入 ${entry.name}`}
                    >
                      <ChevronRight size={14} />
                    </button>
                  </div>
                );
              })}
            </div>
          )}
        </div>

        {dirData?.truncated && (
          <div
            className="px-2.5 py-1 text-[11px] eri-hairline-t"
            style={{ color: 'var(--text-muted)', backgroundColor: 'var(--bg-panel)' }}
          >
            仅显示前 {dirData.entries.length} 项，可在上方输入框键入路径前缀过滤
          </div>
        )}
      </div>
    </div>
  );
}

export interface LocalDirPickerDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  initialSelection?: LocalDirSelection | null;
  onConfirm: (selection: LocalDirSelection) => void;
  fsClient?: FsApi;
}

export function LocalDirPickerDialog({
  open,
  onOpenChange,
  initialSelection = null,
  onConfirm,
  fsClient = fsApi,
}: LocalDirPickerDialogProps) {
  const [pendingDir, setPendingDir] = useState<LocalDirSelection | null>(initialSelection);
  const [pathInput, setPathInput] = useState(initialSelection?.path ?? '');
  const [resolving, setResolving] = useState(false);
  const [resolveError, setResolveError] = useState<string | null>(null);
  const contentRef = useRef<HTMLDivElement | null>(null);
  const confirmTokenRef = useRef(0);

  useEffect(() => {
    if (!open) return;
    confirmTokenRef.current += 1;
    setPendingDir(initialSelection);
    setPathInput(initialSelection?.path ?? '');
    setResolving(false);
    setResolveError(null);
  }, [open, initialSelection]);

  const commitSelection = (sel: LocalDirSelection | null) => {
    if (!sel?.path) return;
    onConfirm(sel);
    onOpenChange(false);
  };

  const handleConfirmClick = async () => {
    const trimmed = pathInput.trim();
    if (!trimmed || resolving) return;
    const token = ++confirmTokenRef.current;
    setResolving(true);
    setResolveError(null);
    try {
      const resolved = await resolveHostDirPath(trimmed, pendingDir, fsClient);
      if (confirmTokenRef.current !== token) return;
      if (!resolved.ok) {
        setResolveError(resolved.error);
        return;
      }
      setPendingDir(resolved.selection);
      setPathInput(resolved.selection.path);
      commitSelection(resolved.selection);
    } finally {
      if (confirmTokenRef.current === token) setResolving(false);
    }
  };

  const trimmedInput = pathInput.trim();
  const displayPath = trimmedInput || pendingDir?.path || '';
  const showGitTag = Boolean(pendingDir && pendingDir.path === trimmedInput && pendingDir.isGitRepo);

  return (
    <Dialog.Root
      open={open}
      onOpenChange={(nextOpen) => {
        if (resolving && !nextOpen) return;
        onOpenChange(nextOpen);
      }}
    >
      <Dialog.Portal>
        <Dialog.Overlay className="eri-dialog-overlay fixed inset-0 z-40" style={{ backgroundColor: 'var(--bg-overlay)' }} />
        <Dialog.Content
          ref={contentRef}
          tabIndex={-1}
          onOpenAutoFocus={(e) => {
            e.preventDefault();
            contentRef.current?.focus();
          }}
          data-testid="draft-dir-picker-dialog"
          className="eri-dialog-content fixed left-1/2 top-1/2 z-50 flex max-h-[84vh] w-[540px] max-w-[94vw] -translate-x-1/2 -translate-y-1/2 flex-col overflow-hidden rounded-xl focus:outline-none"
          style={{
            backgroundColor: 'var(--bg-elevated)',
            border: '1px solid var(--border-default)',
            boxShadow: 'var(--shadow-popover)',
          }}
        >
          <div className="flex shrink-0 items-center justify-between px-5 py-3.5 eri-hairline-b">
            <div>
              <Dialog.Title className="text-[14px] font-medium tracking-[-0.012em]" style={{ color: 'var(--text-primary)' }}>
                选择工作目录
              </Dialog.Title>
              <Dialog.Description className="sr-only">
                选择本机文件夹作为本次对话的工作目录，发送首条消息时自动创建或关联项目
              </Dialog.Description>
            </div>
            <Dialog.Close asChild>
              <button
                type="button"
                disabled={resolving}
                className="eri-pressable-icon inline-flex h-7 w-7 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
                style={{ color: 'var(--text-muted)' }}
                aria-label="关闭目录选择器"
              >
                <X size={16} />
              </button>
            </Dialog.Close>
          </div>
          <div className="flex-1 overflow-y-auto px-5 py-4 space-y-2.5">
            <LocalDirBrowser
              initialPath={initialSelection?.path}
              selectedPath={pendingDir?.path}
              controlledPathInput={pathInput}
              onPathInputChange={(val) => {
                setPathInput(val);
                if (resolveError) setResolveError(null);
              }}
              initialAutoSelect={!initialSelection?.path}
              onInitialFallback={() => {
                setPendingDir(null);
                setPathInput('');
              }}
              onSelect={(sel) => {
                setPendingDir(sel);
                setPathInput(sel.path);
                setResolveError(null);
              }}
              onConfirm={commitSelection}
              disabled={resolving}
              fsClient={fsClient}
            />
            {displayPath && (
              <div
                className="flex items-center justify-between gap-2 rounded-lg px-3 py-2 text-[12px]"
                style={{ backgroundColor: 'var(--bg-panel)', border: '1px solid var(--border-subtle)' }}
              >
                <span className="truncate font-mono" style={{ color: 'var(--text-primary)' }}>
                  {displayPath}
                </span>
                {showGitTag && <GitTag />}
              </div>
            )}
            {resolveError && (
              <div
                role="alert"
                data-testid="draft-dir-picker-error"
                className="rounded-lg px-3 py-2 text-[12px]"
                style={{
                  backgroundColor: 'var(--status-danger-bg)',
                  border: '1px solid var(--status-danger-border)',
                  color: 'var(--status-danger-text)',
                }}
              >
                {resolveError}
              </div>
            )}
          </div>
          <div className="flex shrink-0 items-center justify-end gap-2 px-5 py-3 eri-hairline-t">
            <button
              type="button"
              disabled={resolving}
              onClick={() => onOpenChange(false)}
              className="eri-pressable inline-flex h-8 items-center justify-center rounded-lg px-3 text-[12.5px] hover:bg-[var(--bg-hover)]"
              style={{ color: 'var(--text-secondary)' }}
            >
              <span className="leading-none">取消</span>
            </button>
            <button
              type="button"
              disabled={resolving || !trimmedInput}
              onClick={() => void handleConfirmClick()}
              data-testid="draft-dir-picker-confirm"
              className="eri-btn-primary inline-flex h-8 items-center justify-center rounded-lg px-3.5 text-[12.5px] font-medium"
            >
              <span className="leading-none">{resolving ? '校验中...' : '使用此目录'}</span>
            </button>
          </div>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
