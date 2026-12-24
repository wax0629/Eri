import { useEffect, useRef, useState, type FormEvent } from 'react';
import * as Dialog from '@radix-ui/react-dialog';
import { FolderGit2, FolderOpen, MessageSquare, X } from 'lucide-react';
import { fsApi, type FsApi } from '../api/fs';
import { useWorkbench, type Project } from '../types/eri';
import {
  LocalDirBrowser,
  resolveHostDirPath,
  type LocalDirSelection,
} from './LocalDirBrowser';

export interface NewProjectDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  fsClient?: FsApi;
}

function basenameOf(dirPath: string): string {
  const parts = dirPath.trim().replace(/\\/g, '/').split('/').filter(Boolean);
  return parts[parts.length - 1] ?? '';
}

export function NewProjectDialog({ open, onOpenChange, fsClient = fsApi }: NewProjectDialogProps) {
  const {
    runtimeCapabilities,
    createProjectWithWorkspace,
    createProject,
    bindProjectWorkspace,
    renameProject,
    startDraftSession,
  } = useWorkbench();
  const hasWorkspaceModule = Boolean(
    runtimeCapabilities?.modules?.includes('pkg/modules/workspace')
  );

  const [mode, setMode] = useState<'bind_dir' | 'chat_only'>(
    hasWorkspaceModule ? 'bind_dir' : 'chat_only'
  );
  const [name, setName] = useState('');
  const [nameManuallyEdited, setNameManuallyEdited] = useState(false);
  const [selectedDir, setSelectedDir] = useState<LocalDirSelection | null>(null);
  const [pathInput, setPathInput] = useState('');
  const [pendingUnboundProject, setPendingUnboundProject] = useState<Project | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const nameInputRef = useRef<HTMLInputElement | null>(null);
  const submitTokenRef = useRef(0);

  useEffect(() => {
    if (!open) return;
    submitTokenRef.current += 1;
    setMode(hasWorkspaceModule ? 'bind_dir' : 'chat_only');
    setName('');
    setNameManuallyEdited(false);
    setSelectedDir(null);
    setPathInput('');
    setPendingUnboundProject(null);
    setBusy(false);
    setError(null);
  }, [open, hasWorkspaceModule]);

  const handleDirSelect = (selection: LocalDirSelection) => {
    setSelectedDir(selection);
    setPathInput(selection.path);
    setError(null);
    if (!nameManuallyEdited || !name.trim()) {
      const derived = basenameOf(selection.path);
      if (derived) {
        setName(derived);
        setNameManuallyEdited(false);
      }
    }
  };

  const handlePathInputChange = (nextPath: string) => {
    setPathInput(nextPath);
    if (error) setError(null);
  };

  const handleSubmit = async (e?: FormEvent) => {
    e?.preventDefault();
    const initialName = name.trim();
    if (!initialName || busy) return;
    const rawPath = pathInput.trim();
    if (mode === 'bind_dir' && hasWorkspaceModule && !rawPath) {
      setError('请先选择一个本机目录，或切换为纯对话项目');
      return;
    }

    const token = ++submitTokenRef.current;
    setBusy(true);
    setError(null);
    try {
      let resolvedPath: string | undefined;
      let effectiveName = initialName;

      if (mode === 'bind_dir' && hasWorkspaceModule) {
        const resolved = await resolveHostDirPath(rawPath, selectedDir, fsClient);
        if (submitTokenRef.current !== token) return;
        if (!resolved.ok) {
          setError(resolved.error);
          return;
        }
        const dirChanged = resolved.selection.path !== selectedDir?.path;
        setSelectedDir(resolved.selection);
        setPathInput(resolved.selection.path);
        resolvedPath = resolved.selection.path;
        if (dirChanged && !nameManuallyEdited) {
          const derived = basenameOf(resolved.selection.path);
          if (derived) {
            effectiveName = derived;
            setName(derived);
          }
        }
      }

      if (pendingUnboundProject) {
        if (effectiveName !== pendingUnboundProject.name && renameProject) {
          const renamed = await renameProject(pendingUnboundProject.id, effectiveName);
          if (submitTokenRef.current !== token) return;
          if (renamed) setPendingUnboundProject(renamed);
        }
        if (mode === 'bind_dir' && hasWorkspaceModule && resolvedPath) {
          if (!bindProjectWorkspace) {
            setError('当前环境不支持绑定项目目录');
            return;
          }
          const bindRes = await bindProjectWorkspace(pendingUnboundProject.id, resolvedPath);
          if (submitTokenRef.current !== token) return;
          if (bindRes.error || !bindRes.status) {
            setError(bindRes.error ?? '绑定项目目录失败');
            return;
          }
        }
        startDraftSession?.(pendingUnboundProject.id);
        setPendingUnboundProject(null);
        onOpenChange(false);
        return;
      }

      if (createProjectWithWorkspace) {
        const res = await createProjectWithWorkspace({
          name: effectiveName,
          rootPath: resolvedPath,
          enterDraft: true,
        });
        if (submitTokenRef.current !== token) return;
        if (res.error || !res.project) {
          if (res.rolledBack === false && res.project) {
            setPendingUnboundProject(res.project);
          }
          setError(res.error ?? '创建项目失败');
          return;
        }
        onOpenChange(false);
      } else if (createProject) {
        const created = await createProject(effectiveName);
        if (submitTokenRef.current !== token) return;
        if (!created) {
          setError('创建项目失败');
          return;
        }
        startDraftSession?.(created.id);
        onOpenChange(false);
      }
    } finally {
      if (submitTokenRef.current === token) setBusy(false);
    }
  };

  return (
    <Dialog.Root
      open={open}
      onOpenChange={(nextOpen) => {
        if (busy && !nextOpen) return;
        onOpenChange(nextOpen);
      }}
    >
      <Dialog.Portal>
        <Dialog.Overlay className="eri-dialog-overlay fixed inset-0 z-40" style={{ backgroundColor: 'var(--bg-overlay)' }} />
        <Dialog.Content
          onOpenAutoFocus={(e) => {
            e.preventDefault();
            nameInputRef.current?.focus();
          }}
          data-testid="new-project-dialog"
          className="eri-dialog-content fixed left-1/2 top-1/2 z-50 flex max-h-[86vh] w-[560px] max-w-[94vw] -translate-x-1/2 -translate-y-1/2 flex-col overflow-hidden rounded-xl focus:outline-none"
          style={{
            backgroundColor: 'var(--bg-elevated)',
            border: '1px solid var(--border-default)',
            boxShadow: 'var(--shadow-popover)',
          }}
        >
          <div className="flex shrink-0 items-center justify-between px-5 py-3.5 eri-hairline-b">
            <div>
              <Dialog.Title className="text-[14px] font-medium tracking-[-0.012em]" style={{ color: 'var(--text-primary)' }}>
                新建项目
              </Dialog.Title>
              <Dialog.Description className="sr-only">选择本机工作目录或创建纯对话项目</Dialog.Description>
            </div>
            <Dialog.Close asChild>
              <button
                type="button"
                disabled={busy}
                className="eri-pressable-icon inline-flex h-7 w-7 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
                style={{ color: 'var(--text-muted)' }}
                aria-label="关闭新建项目弹窗"
              >
                <X size={16} />
              </button>
            </Dialog.Close>
          </div>

          <form onSubmit={(e) => void handleSubmit(e)} className="flex min-h-0 flex-1 flex-col overflow-hidden">
            <div className="flex-1 space-y-4 overflow-y-auto px-5 py-4">
              {hasWorkspaceModule && (
                <div
                  className="inline-flex items-center rounded-lg p-0.5"
                  style={{ backgroundColor: 'var(--bg-subtle)' }}
                  role="tablist"
                  aria-label="项目类型"
                >
                  <button
                    type="button"
                    role="tab"
                    disabled={busy}
                    aria-selected={mode === 'bind_dir'}
                    onClick={() => {
                      setMode('bind_dir');
                      setError(null);
                    }}
                    data-testid="new-project-mode-bind"
                    className="eri-pressable eri-segment-btn inline-flex items-center gap-1.5 rounded-md px-3 py-1 text-[12.5px] font-medium"
                  >
                    <FolderOpen size={12} />
                    <span>绑定本地目录</span>
                  </button>
                  <button
                    type="button"
                    role="tab"
                    disabled={busy}
                    aria-selected={mode === 'chat_only'}
                    onClick={() => {
                      setMode('chat_only');
                      setError(null);
                    }}
                    data-testid="new-project-mode-chat-only"
                    className="eri-pressable eri-segment-btn inline-flex items-center gap-1.5 rounded-md px-3 py-1 text-[12.5px] font-medium"
                  >
                    <MessageSquare size={12} />
                    <span>不绑定目录（纯对话）</span>
                  </button>
                </div>
              )}

              <div className="space-y-1.5">
                <label htmlFor="eri-new-project-name" className="block text-[12.5px] font-medium" style={{ color: 'var(--text-primary)' }}>
                  项目名称
                </label>
                <input
                  ref={nameInputRef}
                  id="eri-new-project-name"
                  type="text"
                  value={name}
                  onChange={(e) => {
                    const next = e.target.value;
                    setName(next);
                    setNameManuallyEdited(next.trim().length > 0);
                    if (error) setError(null);
                  }}
                  disabled={busy}
                  placeholder={mode === 'bind_dir' ? '选择下方文件夹后将自动填充，可随时修改' : '输入项目名称，如「架构研究」'}
                  className="eri-search-input h-9 w-full rounded-lg px-3 text-[13px] outline-none"
                />
              </div>

              {mode === 'bind_dir' && hasWorkspaceModule ? (
                <div className="space-y-2">
                  <div className="flex items-center justify-between gap-3 min-w-0">
                    <span className="shrink-0 text-[12.5px] font-medium" style={{ color: 'var(--text-primary)' }}>
                      选择本机文件夹
                    </span>
                    {(pathInput.trim() || selectedDir) && (
                      <span
                        className="flex min-w-0 items-center gap-1 truncate font-mono text-[11.5px]"
                        style={{ color: 'var(--text-muted)' }}
                        title={pathInput.trim() || selectedDir?.path}
                        data-testid="new-project-selected-path"
                      >
                        {selectedDir && selectedDir.path === pathInput.trim() && selectedDir.isGitRepo && (
                          <FolderGit2 size={12} className="shrink-0" style={{ color: 'var(--accent-text)' }} />
                        )}
                        <span className="truncate">{pathInput.trim() || selectedDir?.path}</span>
                      </span>
                    )}
                  </div>
                  <LocalDirBrowser
                    selectedPath={selectedDir?.path}
                    controlledPathInput={pathInput}
                    onPathInputChange={handlePathInputChange}
                    initialAutoSelect
                    onSelect={handleDirSelect}
                    disabled={busy}
                    fsClient={fsClient}
                  />
                </div>
              ) : (
                <p
                  className="rounded-lg px-3 py-2.5 text-[12.5px] leading-relaxed"
                  style={{
                    backgroundColor: 'var(--bg-panel)',
                    border: '1px solid var(--border-subtle)',
                    color: 'var(--text-muted)',
                  }}
                >
                  纯对话项目不绑定本地代码目录，会话文件操作将自动使用隔离的临时草稿目录；后续也可随时在顶栏绑定本机文件夹。
                </p>
              )}

              {pendingUnboundProject && (
                <div
                  role="status"
                  data-testid="new-project-pending-retry-notice"
                  className="rounded-lg px-3 py-2 text-[12px]"
                  style={{
                    backgroundColor: 'var(--status-warning-bg)',
                    border: '1px solid var(--status-warning-border)',
                    color: 'var(--status-warning-text)',
                  }}
                >
                  项目「{pendingUnboundProject.name}」已创建（尚未绑定目录）。请换选有效目录后点击「重试绑定目录」，或切至纯对话直接进入，不会重复创建项目。
                </div>
              )}

              {error && (
                <div
                  role="alert"
                  data-testid="new-project-error"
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
            </div>

            <div className="flex shrink-0 items-center justify-end gap-2 px-5 py-3 eri-hairline-t">
              <button
                type="button"
                disabled={busy}
                onClick={() => onOpenChange(false)}
                className="eri-pressable inline-flex h-8 items-center justify-center rounded-lg px-3 text-[12.5px] hover:bg-[var(--bg-hover)]"
                style={{ color: 'var(--text-secondary)' }}
              >
                <span className="leading-none">取消</span>
              </button>
              <button
                type="submit"
                disabled={busy || !name.trim() || (mode === 'bind_dir' && hasWorkspaceModule && !pathInput.trim())}
                data-testid="new-project-submit-btn"
                className="eri-btn-primary inline-flex h-8 items-center justify-center rounded-lg px-3.5 text-[12.5px] font-medium"
              >
                <span className="leading-none">
                  {busy
                    ? pendingUnboundProject
                      ? '绑定中...'
                      : '创建中...'
                    : pendingUnboundProject
                      ? mode === 'bind_dir' && hasWorkspaceModule
                        ? '重试绑定目录'
                        : '进入已建项目'
                      : '创建项目'}
                </span>
              </button>
            </div>
          </form>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
