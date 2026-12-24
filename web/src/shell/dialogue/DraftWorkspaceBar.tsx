import { useEffect, useMemo, useState } from 'react';
import * as Popover from '@radix-ui/react-popover';
import {
  AlertTriangle,
  Check,
  ChevronDown,
  Folder,
  FolderGit2,
  FolderOpen,
  GitBranch,
  Laptop,
  MessageSquare,
} from 'lucide-react';
import { fsApi, type FsApi } from '../../api/fs';
import { useWorkbench, type DraftRunMode, type DraftWorkspaceTarget } from '../../types/eri';
import { LocalDirPickerDialog, type LocalDirSelection } from '../LocalDirBrowser';
import { formatCompactPath } from '../WorkspaceControls';

export interface DraftWorkspaceBarProps {
  fsClient?: FsApi;
}

function getBasename(dirPath: string | null | undefined): string {
  if (!dirPath) return '';
  const parts = dirPath.trim().replace(/\\/g, '/').split('/').filter(Boolean);
  return parts[parts.length - 1] ?? dirPath;
}

export function DraftWorkspaceBar({ fsClient = fsApi }: DraftWorkspaceBarProps = {}) {
  const {
    runtimeCapabilities,
    projects,
    projectWorkspaces,
    draftProjectId,
    draftWorkspaceTarget,
    setDraftWorkspaceTarget,
    startDraftSession,
    openWorkspaceBinding,
  } = useWorkbench();

  const hasWorkspaceModule = Boolean(
    runtimeCapabilities?.modules?.includes('pkg/modules/workspace')
  );

  const [menuOpen, setMenuOpen] = useState(false);
  const [dirDialogOpen, setDirDialogOpen] = useState(false);
  const [probedGit, setProbedGit] = useState<{ path: string; isGitRepo: boolean } | null>(null);

  const target: DraftWorkspaceTarget = useMemo(() => {
    if (draftWorkspaceTarget) return draftWorkspaceTarget;
    return draftProjectId
      ? { kind: 'project', projectId: draftProjectId, runMode: 'local' }
      : { kind: 'standalone', runMode: 'local' };
  }, [draftWorkspaceTarget, draftProjectId]);

  const selectedProject =
    target.kind === 'project' && target.projectId
      ? projects.find((p) => p.id === target.projectId)
      : undefined;
  const selectedProjectWs = selectedProject
    ? (projectWorkspaces?.[selectedProject.id] ?? selectedProject.workspaceStatus)
    : undefined;
  const isProjectMissing = selectedProjectWs?.blocking_reason === 'workspace_missing';
  const projectReadyPath =
    selectedProjectWs?.bound && selectedProjectWs.dir_ready ? selectedProjectWs.root_path : '';

  useEffect(() => {
    if (!hasWorkspaceModule || target.kind !== 'project' || !projectReadyPath) return;
    if (probedGit?.path === projectReadyPath) return;

    const ac = new AbortController();
    void fsClient
      .listHostDirs({ path: projectReadyPath, limit: 1 }, ac.signal)
      .then((res) => {
        if (!ac.signal.aborted) {
          setProbedGit({ path: projectReadyPath, isGitRepo: Boolean(res.is_git_repo) });
        }
      })
      .catch(() => {
        if (!ac.signal.aborted) setProbedGit({ path: projectReadyPath, isGitRepo: false });
      });

    return () => ac.abort();
  }, [hasWorkspaceModule, target.kind, projectReadyPath, probedGit?.path, fsClient]);

  const effectiveIsGitRepo = useMemo(() => {
    if (!hasWorkspaceModule || isProjectMissing) return false;
    if (target.kind === 'local_dir') return Boolean(target.isGitRepo);
    if (target.kind === 'project' && projectReadyPath) {
      return probedGit?.path === projectReadyPath ? probedGit.isGitRepo : Boolean(target.isGitRepo);
    }
    return false;
  }, [hasWorkspaceModule, isProjectMissing, target, projectReadyPath, probedGit]);

  const updateTarget = (next: DraftWorkspaceTarget) => {
    if (setDraftWorkspaceTarget) {
      setDraftWorkspaceTarget(next);
      return;
    }
    startDraftSession?.(next.kind === 'project' ? (next.projectId ?? '') : '');
  };

  useEffect(() => {
    if (target.runMode !== 'worktree') return;
    const projectIneligible =
      target.kind === 'project' &&
      (!selectedProject ||
        isProjectMissing ||
        !projectReadyPath ||
        (probedGit?.path === projectReadyPath && !probedGit.isGitRepo));
    const shouldDowngrade =
      !hasWorkspaceModule ||
      target.kind === 'standalone' ||
      (target.kind === 'local_dir' && !target.isGitRepo) ||
      projectIneligible;
    if (!shouldDowngrade) return;
    if (setDraftWorkspaceTarget) {
      setDraftWorkspaceTarget({
        ...target,
        isGitRepo: false,
        runMode: 'local',
        worktreeBranch: undefined,
      });
    }
  }, [
    hasWorkspaceModule,
    isProjectMissing,
    probedGit?.isGitRepo,
    probedGit?.path,
    projectReadyPath,
    selectedProject,
    setDraftWorkspaceTarget,
    target,
  ]);

  const handleSelectProject = (projectId: string) => {
    const ws = projectWorkspaces?.[projectId] ?? projects.find((p) => p.id === projectId)?.workspaceStatus;
    updateTarget({
      kind: 'project',
      projectId,
      isGitRepo: Boolean(ws?.bound && ws.dir_ready && probedGit?.path === ws.root_path && probedGit.isGitRepo),
      runMode: 'local',
    });
    setMenuOpen(false);
  };

  const handleRunModeChange = (runMode: DraftRunMode) => {
    if (!effectiveIsGitRepo) return;
    updateTarget({
      ...target,
      isGitRepo: true,
      runMode,
      worktreeBranch: runMode === 'worktree' ? target.worktreeBranch : undefined,
    });
  };

  const initialDirSelection: LocalDirSelection | null =
    target.kind === 'local_dir' && target.localDirPath
      ? { path: target.localDirPath, isGitRepo: Boolean(target.isGitRepo) }
      : projectReadyPath
        ? { path: projectReadyPath, isGitRepo: effectiveIsGitRepo }
        : null;

  const TriggerIcon = isProjectMissing
    ? AlertTriangle
    : effectiveIsGitRepo
      ? FolderGit2
      : target.kind === 'local_dir' || (selectedProject && selectedProjectWs?.bound)
        ? FolderOpen
        : target.kind === 'project'
          ? Folder
          : MessageSquare;
  const triggerIconColor = isProjectMissing
    ? 'var(--status-warning-text)'
    : effectiveIsGitRepo
      ? 'var(--accent-text)'
      : target.kind === 'standalone'
        ? 'var(--text-muted)'
        : 'var(--text-secondary)';
  const triggerLabel =
    target.kind === 'project' && selectedProject
      ? selectedProject.name
      : target.kind === 'local_dir' && target.localDirPath
        ? getBasename(target.localDirPath)
        : '独立会话';
  const triggerSubtlePath =
    target.kind === 'project' && projectReadyPath
      ? formatCompactPath(projectReadyPath)
      : target.kind === 'local_dir' && target.localDirPath
        ? formatCompactPath(target.localDirPath)
        : '';

  return (
    <div className="flex flex-wrap items-center justify-between gap-2 px-0.5" data-testid="draft-workspace-bar">
      <div className="flex flex-wrap items-center gap-1.5 min-w-0">
        <Popover.Root open={menuOpen} onOpenChange={setMenuOpen}>
          <Popover.Trigger asChild>
            <button
              type="button"
              data-testid="draft-target-trigger"
              className={`eri-pressable inline-flex h-7 max-w-[320px] items-center gap-1.5 rounded-lg px-2 text-[12px] ${
                isProjectMissing ? 'eri-capsule-warning' : 'eri-capsule-neutral'
              }`}
              title={
                target.kind === 'local_dir' && target.localDirPath
                  ? `本机目录 · ${target.localDirPath}`
                  : selectedProject
                    ? `归属项目 · ${selectedProject.name}${projectReadyPath ? ` (${projectReadyPath})` : ''}`
                    : '独立会话（纯对话，使用临时草稿目录）'
              }
            >
              <TriggerIcon size={12} className="shrink-0" style={{ color: triggerIconColor }} />
              <span
                className="truncate leading-none font-medium"
                style={
                  isProjectMissing
                    ? undefined
                    : { color: target.kind === 'standalone' ? 'var(--text-secondary)' : 'var(--text-primary)' }
                }
              >
                {triggerLabel}
              </span>
              {triggerSubtlePath && !isProjectMissing && (
                <span className="hidden sm:inline max-w-[136px] truncate font-mono text-[11px] leading-none" style={{ color: 'var(--text-muted)' }}>
                  {triggerSubtlePath}
                </span>
              )}
              <ChevronDown
                size={12}
                className="eri-chevron eri-chevron-flip shrink-0"
                style={{ color: isProjectMissing ? 'currentColor' : 'var(--text-muted)' }}
              />
            </button>
          </Popover.Trigger>

          <Popover.Portal>
            <Popover.Content
              side="top"
              align="start"
              sideOffset={6}
              collisionPadding={12}
              data-testid="draft-target-popover"
              className="eri-popover-surface w-[288px] max-w-[90vw] p-1.5 focus:outline-none"
            >
              <button
                type="button"
                data-selected={target.kind === 'standalone' ? 'true' : undefined}
                onClick={() => {
                  updateTarget({ kind: 'standalone', runMode: 'local' });
                  setMenuOpen(false);
                }}
                data-testid="draft-option-standalone"
                className="eri-selectable-row flex w-full items-center justify-between gap-2 rounded-md px-2.5 py-1.5 text-left text-[12.5px]"
              >
                <div className="flex min-w-0 items-center gap-2">
                  <MessageSquare size={14} className="shrink-0" style={{ color: 'var(--text-muted)' }} />
                  <div className="min-w-0">
                    <div className="truncate font-medium" style={{ color: 'var(--text-primary)' }}>
                      独立会话（纯对话）
                    </div>
                    <div className="truncate text-[11px]" style={{ color: 'var(--text-muted)' }}>
                      不绑定项目，使用临时草稿目录
                    </div>
                  </div>
                </div>
                {target.kind === 'standalone' && <Check size={14} className="shrink-0" style={{ color: 'var(--accent-text)' }} />}
              </button>

              {projects.length > 0 && (
                <div className="mt-1.5 pt-1.5 eri-hairline-t space-y-0.5">
                  <div className="px-2.5 py-0.5 text-[11px] font-medium" style={{ color: 'var(--text-muted)' }}>
                    已有项目
                  </div>
                  <div className="max-h-[188px] overflow-y-auto space-y-0.5">
                    {projects.map((project) => {
                      const ws = projectWorkspaces?.[project.id] ?? project.workspaceStatus;
                      const isMissing = ws?.blocking_reason === 'workspace_missing';
                      const isSelected = target.kind === 'project' && target.projectId === project.id;
                      const RowIcon = isMissing ? AlertTriangle : ws?.bound ? FolderOpen : Folder;
                      return (
                        <button
                          key={project.id}
                          type="button"
                          data-selected={isSelected ? 'true' : undefined}
                          onClick={() => handleSelectProject(project.id)}
                          data-testid={`draft-option-project-${project.id}`}
                          className="eri-selectable-row flex w-full items-center justify-between gap-2 rounded-md px-2.5 py-1.5 text-left text-[12.5px]"
                        >
                          <div className="flex min-w-0 items-center gap-2">
                            <RowIcon
                              size={14}
                              className="shrink-0"
                              style={{ color: isMissing ? 'var(--status-warning-text)' : ws?.bound ? 'var(--text-secondary)' : 'var(--text-muted)' }}
                            />
                            <div className="min-w-0">
                              <div className="truncate font-medium" style={{ color: 'var(--text-primary)' }}>
                                {project.name}
                              </div>
                              <div
                                className="truncate font-mono text-[11px]"
                                style={{ color: isMissing ? 'var(--status-warning-text)' : 'var(--text-muted)' }}
                              >
                                {isMissing ? '目录已缺失' : ws?.bound && ws.root_path ? formatCompactPath(ws.root_path) : '纯对话项目'}
                              </div>
                            </div>
                          </div>
                          {isSelected && <Check size={14} className="shrink-0" style={{ color: 'var(--accent-text)' }} />}
                        </button>
                      );
                    })}
                  </div>
                </div>
              )}

              {hasWorkspaceModule && (
                <div className="mt-1.5 pt-1.5 eri-hairline-t">
                  <button
                    type="button"
                    onClick={() => {
                      setMenuOpen(false);
                      setDirDialogOpen(true);
                    }}
                    data-testid="draft-option-browse-dir"
                    className="eri-selectable-row flex w-full items-center gap-2 rounded-md px-2.5 py-1.5 text-left text-[12.5px] font-medium"
                    style={{ color: 'var(--accent-text)' }}
                  >
                    <FolderOpen size={14} className="shrink-0" />
                    <span>选择本机目录…</span>
                  </button>
                </div>
              )}
            </Popover.Content>
          </Popover.Portal>
        </Popover.Root>

        {isProjectMissing && selectedProject && openWorkspaceBinding && (
          <button
            type="button"
            onClick={() => openWorkspaceBinding({ scope: 'project', projectId: selectedProject.id })}
            data-testid="draft-missing-recover-btn"
            className="eri-pressable eri-capsule-warning inline-flex h-7 items-center gap-1 rounded-lg px-2 text-[11.5px] font-medium"
          >
            <AlertTriangle size={12} className="shrink-0" />
            <span className="leading-none">目录已缺失 · 重新选择</span>
          </button>
        )}

        {effectiveIsGitRepo && (
          <div className="flex items-center gap-1.5">
            <div
              className="inline-flex h-7 items-center rounded-lg p-0.5"
              style={{ backgroundColor: 'var(--bg-subtle)' }}
              role="radiogroup"
              aria-label="运行模式"
              data-testid="draft-run-mode-toggle"
            >
              <button
                type="button"
                role="radio"
                aria-checked={target.runMode === 'local'}
                data-active={target.runMode === 'local' ? 'true' : undefined}
                onClick={() => handleRunModeChange('local')}
                data-testid="draft-mode-local"
                className="eri-pressable eri-segment-btn inline-flex h-6 items-center gap-1 rounded-md px-2 text-[11.5px] font-medium"
              >
                <Laptop size={12} className="shrink-0" />
                <span className="leading-none">Local</span>
              </button>
              <button
                type="button"
                role="radio"
                aria-checked={target.runMode === 'worktree'}
                data-active={target.runMode === 'worktree' ? 'true' : undefined}
                onClick={() => handleRunModeChange('worktree')}
                data-testid="draft-mode-worktree"
                className="eri-pressable eri-segment-btn inline-flex h-6 items-center gap-1 rounded-md px-2 text-[11.5px] font-medium"
              >
                <GitBranch size={12} className="shrink-0" />
                <span className="leading-none">Worktree</span>
              </button>
            </div>

            {target.runMode === 'worktree' && (
              <input
                type="text"
                value={target.worktreeBranch ?? ''}
                onChange={(e) =>
                  updateTarget({ ...target, isGitRepo: true, runMode: 'worktree', worktreeBranch: e.target.value })
                }
                placeholder="分支名（留空自动）"
                aria-label="Worktree 分支名（可选）"
                data-testid="draft-worktree-branch-input"
                autoComplete="off"
                spellCheck={false}
                className="eri-search-input h-7 w-[148px] rounded-md px-2 font-mono text-[11.5px] outline-none"
              />
            )}
          </div>
        )}
      </div>

      {hasWorkspaceModule && (
        <LocalDirPickerDialog
          open={dirDialogOpen}
          onOpenChange={setDirDialogOpen}
          initialSelection={initialDirSelection}
          onConfirm={(sel) =>
            updateTarget({ kind: 'local_dir', localDirPath: sel.path, isGitRepo: sel.isGitRepo, runMode: 'local' })
          }
          fsClient={fsClient}
        />
      )}
    </div>
  );
}
