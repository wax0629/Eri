import {
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent,
  type MutableRefObject,
} from 'react';
import * as DropdownMenu from '@radix-ui/react-dropdown-menu';
import {
  AlertTriangle,
  Archive,
  ChevronRight,
  FolderOpen,
  FolderPlus,
  MoreHorizontal,
  Pencil,
  Plus,
  SlidersHorizontal,
  Trash2,
} from 'lucide-react';
import { useWorkbench, type Session } from '../types/eri';

export interface LeftNavProps {
  collapsedProjects?: Record<string, boolean>;
  animatedProjects?: Record<string, boolean>;
  onToggleProject?: (projectId: string) => void;
  scrollTopRef?: MutableRefObject<number>;
  isOverlay?: boolean;
}

const UNASSIGNED_GROUP_KEY = '__unassigned__';

interface InlineRenameInputProps {
  value: string;
  onChange: (value: string) => void;
  onCommit: () => void;
  onCancel: () => void;
  ariaLabel: string;
  placeholder?: string;
  wrapperClassName: string;
  inputClassName: string;
}

function InlineRenameInput({
  value,
  onChange,
  onCommit,
  onCancel,
  ariaLabel,
  placeholder,
  wrapperClassName,
  inputClassName,
}: InlineRenameInputProps) {
  return (
    <div className={wrapperClassName}>
      <input
        type="text"
        autoFocus
        value={value}
        onChange={(e) => onChange(e.target.value)}
        onBlur={onCommit}
        onKeyDown={(e: KeyboardEvent<HTMLInputElement>) => {
          if (e.key === 'Enter' && !e.nativeEvent.isComposing) {
            e.preventDefault();
            onCommit();
          } else if (e.key === 'Escape') {
            e.preventDefault();
            onCancel();
          }
        }}
        placeholder={placeholder}
        aria-label={ariaLabel}
        className={`eri-search-input w-full focus:outline-none ${inputClassName}`}
      />
    </div>
  );
}

export function LeftNav({
  collapsedProjects: controlledCollapsed,
  animatedProjects: controlledAnimated,
  onToggleProject,
  scrollTopRef,
  isOverlay = false,
}: LeftNavProps = {}) {
  const {
    theme,
    projects,
    sessions,
    activeSessionId,
    selectSession,
    startDraftSession,
    createProject,
    renameProject,
    deleteProject,
    createSession,
    renameSession,
    archiveSession,
    deleteSession,
    runStateBySession,
    inboxPausedBySession,
    runtimeCapabilities,
    projectWorkspaces,
    openWorkspaceBinding,
    openSettings,
  } = useWorkbench();

  const hasWorkspaceModule = Boolean(
    runtimeCapabilities?.modules?.includes('pkg/modules/workspace')
  );

  const [localCollapsed, setLocalCollapsed] = useState<Record<string, boolean>>({});
  const [localAnimated, setLocalAnimated] = useState<Record<string, boolean>>({});
  const [creatingProject, setCreatingProject] = useState(false);
  const [newProjectName, setNewProjectName] = useState('');
  const [renamingProjectId, setRenamingProjectId] = useState<string | null>(null);
  const [renameProjectDraft, setRenameProjectDraft] = useState('');
  const [renamingSessionId, setRenamingSessionId] = useState<string | null>(null);
  const [renameSessionDraft, setRenameSessionDraft] = useState('');
  const [busyAction, setBusyAction] = useState(false);

  const scrollContainerRef = useRef<HTMLDivElement | null>(null);
  const collapsedProjects = controlledCollapsed ?? localCollapsed;
  const animatedProjects = isOverlay ? {} : (controlledAnimated ?? localAnimated);

  useLayoutEffect(() => {
    if (scrollTopRef && scrollContainerRef.current) {
      scrollContainerRef.current.scrollTop = scrollTopRef.current;
    }
  }, [scrollTopRef]);

  const toggleProject = (projectId: string) => {
    if (onToggleProject) {
      onToggleProject(projectId);
      return;
    }
    setLocalAnimated((prev) => (prev[projectId] ? prev : { ...prev, [projectId]: true }));
    setLocalCollapsed((prev) => ({ ...prev, [projectId]: !prev[projectId] }));
  };

  const projectIdSet = useMemo(() => new Set(projects.map((p) => p.id)), [projects]);
  const unassignedSessions = useMemo(
    () => sessions.filter((s) => !s.projectId || !projectIdSet.has(s.projectId)),
    [sessions, projectIdSet]
  );

  const handleStartDraftSession = (projectId = '') => {
    if (startDraftSession) {
      startDraftSession(projectId);
      return;
    }
    if (!createSession || busyAction) return;
    setBusyAction(true);
    void createSession({ projectId: projectId || undefined }).finally(() => {
      setBusyAction(false);
    });
  };

  const handleCreateProjectSubmit = async () => {
    const trimmed = newProjectName.trim();
    if (!trimmed || !createProject || busyAction) {
      setCreatingProject(false);
      setNewProjectName('');
      return;
    }
    setBusyAction(true);
    try {
      await createProject(trimmed);
      setCreatingProject(false);
      setNewProjectName('');
    } finally {
      setBusyAction(false);
    }
  };

  const handleRenameProjectSubmit = async (projectId: string) => {
    const trimmed = renameProjectDraft.trim();
    setRenamingProjectId(null);
    if (!trimmed || !renameProject) return;
    const current = projects.find((p) => p.id === projectId);
    if (current && current.name === trimmed) return;
    await renameProject(projectId, trimmed);
  };

  const handleRenameSessionSubmit = async (session: Session) => {
    const trimmed = renameSessionDraft.trim();
    setRenamingSessionId(null);
    if (!renameSession) return;
    const currentTitle = session.rawTitle ?? session.title;
    if (trimmed === currentTitle) return;
    await renameSession(session.id, trimmed);
  };

  const renderStatusDot = (session: Session) => {
    const runState = runStateBySession[session.id] ?? 'idle';
    if (runState === 'running') {
      return (
        <span
          className="inline-block h-1.5 w-1.5 rounded-full eri-pulse shrink-0"
          style={{ backgroundColor: 'var(--accent-primary)' }}
          title="正在运行"
        />
      );
    }
    if (session.status === 'attention_unknown') {
      return (
        <span
          className="inline-block h-1.5 w-1.5 rounded-full shrink-0"
          style={{ backgroundColor: 'var(--status-warning)' }}
          title="存在中断待核对步骤"
        />
      );
    }
    if (inboxPausedBySession[session.id]) {
      return (
        <span
          className="inline-block h-1.5 w-1.5 rounded-full shrink-0"
          style={{ backgroundColor: 'var(--text-muted)' }}
          title="会话后台队列已暂停"
        />
      );
    }
    return null;
  };

  const renderSessionRow = (session: Session) => {
    const isActive = session.id === activeSessionId;
    const isRenaming = !isOverlay && renamingSessionId === session.id;
    const dot = renderStatusDot(session);

    if (isRenaming) {
      return (
        <InlineRenameInput
          key={session.id}
          value={renameSessionDraft}
          onChange={setRenameSessionDraft}
          onCommit={() => void handleRenameSessionSubmit(session)}
          onCancel={() => setRenamingSessionId(null)}
          ariaLabel="重命名会话"
          wrapperClassName="pl-[32px] pr-[10px] py-[3px]"
          inputClassName="rounded-md px-2 py-0.5 text-[13px] leading-snug"
        />
      );
    }

    return (
      <div
        key={session.id}
        data-selected={isActive ? 'true' : undefined}
        className="group eri-selectable-row relative flex items-center rounded-lg"
      >
        <button
          type="button"
          onClick={() => selectSession(session.id)}
          className="eri-pressable flex min-w-0 flex-1 items-center justify-between gap-2 rounded-lg pl-[32px] pr-[10px] py-[6px] text-left group-hover:pr-[32px] group-focus-within:pr-[32px]"
          style={{
            color: isActive ? 'var(--text-primary)' : 'var(--text-secondary)',
          }}
        >
          <span
            className="truncate text-[13px] leading-snug"
            style={{ fontWeight: isActive ? 500 : 400 }}
            title={session.title}
          >
            {session.title}
          </span>
          {dot && (
            <span className="flex items-center shrink-0 group-hover:opacity-0 group-focus-within:opacity-0">
              {dot}
            </span>
          )}
        </button>

        {!isOverlay && (
          <div className="absolute right-[4px] top-1/2 -translate-y-1/2 opacity-0 transition-opacity group-hover:opacity-100 group-focus-within:opacity-100">
            <DropdownMenu.Root>
              <DropdownMenu.Trigger asChild>
                <button
                  type="button"
                  onClick={(e) => e.stopPropagation()}
                  className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded-md hover:bg-[var(--bg-subtle)]"
                  style={{ color: 'var(--text-muted)' }}
                  aria-label={`会话操作：${session.title}`}
                  title="更多操作"
                >
                  <MoreHorizontal size={14} />
                </button>
              </DropdownMenu.Trigger>

              <DropdownMenu.Portal>
                <DropdownMenu.Content
                  align="end"
                  sideOffset={4}
                  className="eri-popover-surface w-[132px] p-1 focus:outline-none"
                >
                  <DropdownMenu.Item
                    onSelect={() => {
                      setRenamingSessionId(session.id);
                      setRenameSessionDraft(session.rawTitle ?? session.title);
                    }}
                    className="flex cursor-pointer items-center gap-2 rounded-md px-2.5 py-1.5 text-[12.5px] outline-none hover:bg-[var(--bg-hover)] focus:bg-[var(--bg-hover)]"
                  >
                    <Pencil size={14} style={{ color: 'var(--text-muted)' }} />
                    <span>重命名</span>
                  </DropdownMenu.Item>

                  {archiveSession && (
                    <DropdownMenu.Item
                      onSelect={() => void archiveSession(session.id)}
                      className="flex cursor-pointer items-center gap-2 rounded-md px-2.5 py-1.5 text-[12.5px] outline-none hover:bg-[var(--bg-hover)] focus:bg-[var(--bg-hover)]"
                    >
                      <Archive size={14} style={{ color: 'var(--text-muted)' }} />
                      <span>归档</span>
                    </DropdownMenu.Item>
                  )}

                  {deleteSession && (
                    <DropdownMenu.Item
                      onSelect={() => void deleteSession(session.id)}
                      className="flex cursor-pointer items-center gap-2 rounded-md px-2.5 py-1.5 text-[12.5px] outline-none hover:bg-[var(--bg-hover)] focus:bg-[var(--bg-hover)]"
                      style={{ color: 'var(--status-danger-text)' }}
                    >
                      <Trash2 size={14} />
                      <span>删除</span>
                    </DropdownMenu.Item>
                  )}
                </DropdownMenu.Content>
              </DropdownMenu.Portal>
            </DropdownMenu.Root>
          </div>
        )}
      </div>
    );
  };

  const brandMarkSrc =
    theme === 'dark' ? '/brand/svg/eri-icon-macos.svg' : '/brand/svg/eri-mark.svg';
  const unassignedCollapsed = Boolean(collapsedProjects[UNASSIGNED_GROUP_KEY]);

  return (
    <aside
      className="flex h-full w-full flex-col select-none overflow-hidden"
      style={{ backgroundColor: 'var(--bg-app)' }}
      aria-label="项目与会话导航"
    >
      <div className="flex items-center px-[16px] pt-[16px] pb-[12px]">
        <img
          src={brandMarkSrc}
          alt="Eri"
          width={48}
          height={48}
          className="w-[48px] h-[48px] object-contain bg-transparent shrink-0"
          draggable={false}
        />
      </div>

      {/* 1px border + px-[9px] aligns the icon at x=22px and label at x=44px */}
      <div className="flex items-center gap-1.5 px-[12px] pb-[12px]">
        <button
          type="button"
          onClick={() => handleStartDraftSession('')}
          className="eri-pressable eri-btn-new-chat flex h-8 flex-1 min-w-0 items-center gap-[8px] rounded-lg px-[9px] text-[13px] font-medium"
        >
          <Plus size={14} className="shrink-0" style={{ color: 'var(--text-secondary)' }} />
          <span className="truncate leading-none">新建会话</span>
        </button>

        {!isOverlay && createProject && (
          <button
            type="button"
            onClick={() => setCreatingProject(true)}
            className="eri-pressable-icon inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-lg hover:bg-[var(--bg-hover)]"
            style={{ color: 'var(--text-muted)' }}
            title="新建项目"
            aria-label="新建项目"
          >
            <FolderPlus size={14} />
          </button>
        )}
      </div>

      <div
        ref={scrollContainerRef}
        onScroll={(e) => {
          if (!isOverlay && scrollTopRef) {
            scrollTopRef.current = e.currentTarget.scrollTop;
          }
        }}
        className="flex-1 overflow-y-auto px-[12px] py-1 space-y-3.5"
      >
        {!isOverlay && creatingProject && (
          <InlineRenameInput
            value={newProjectName}
            onChange={setNewProjectName}
            onCommit={() => void handleCreateProjectSubmit()}
            onCancel={() => {
              setCreatingProject(false);
              setNewProjectName('');
            }}
            ariaLabel="新项目名称"
            placeholder="输入项目名称，回车创建..."
            wrapperClassName="px-[2px] pb-1"
            inputClassName="rounded-lg px-2.5 py-1.5 text-[12.5px]"
          />
        )}

        {projects.map((project) => {
          const isCollapsed = !!collapsedProjects[project.id];
          const projectSessions = sessions.filter((s) => s.projectId === project.id);
          const isRenaming = !isOverlay && renamingProjectId === project.id;
          const projectWs = projectWorkspaces?.[project.id] ?? project.workspaceStatus;
          const isProjectDirMissing = projectWs?.blocking_reason === 'workspace_missing';

          return (
            <div key={project.id} className="space-y-0.5">
              {isRenaming ? (
                <InlineRenameInput
                  value={renameProjectDraft}
                  onChange={setRenameProjectDraft}
                  onCommit={() => void handleRenameProjectSubmit(project.id)}
                  onCancel={() => setRenamingProjectId(null)}
                  ariaLabel="重命名项目"
                  wrapperClassName="pl-[32px] pr-[10px] py-[3px]"
                  inputClassName="rounded-md px-2 py-0.5 text-[12.5px]"
                />
              ) : (
                <div className="group relative flex items-center rounded-md hover:bg-[var(--bg-hover)]">
                  <button
                    type="button"
                    onClick={() => toggleProject(project.id)}
                    aria-expanded={!isCollapsed}
                    className="eri-pressable flex min-w-0 flex-1 items-center gap-[8px] rounded-md px-[10px] py-[5px] text-left group-hover:pr-[56px] group-focus-within:pr-[56px]"
                  >
                    <ChevronRight
                      size={14}
                      className="eri-chevron shrink-0"
                      style={{
                        color: 'var(--text-muted)',
                        transform: isCollapsed ? 'rotate(0deg)' : 'rotate(90deg)',
                      }}
                    />
                    <span
                      className="truncate text-[12.5px] font-medium tracking-[0.005em] flex-1"
                      style={{ color: 'var(--text-muted)' }}
                      title={
                        projectWs?.bound && projectWs.root_path
                          ? `${project.name} · ${projectWs.root_path}`
                          : project.name
                      }
                    >
                      {project.name}
                    </span>
                    {isProjectDirMissing && (
                      <AlertTriangle
                        size={12}
                        className="shrink-0 group-hover:opacity-0 group-focus-within:opacity-0"
                        style={{ color: 'var(--status-warning-text)' }}
                        aria-label="项目目录在磁盘缺失"
                      />
                    )}
                  </button>

                  {!isOverlay && (
                    <div className="absolute right-[4px] top-1/2 flex -translate-y-1/2 items-center gap-0.5 opacity-0 transition-opacity group-hover:opacity-100 group-focus-within:opacity-100">
                      <button
                        type="button"
                        onClick={() => handleStartDraftSession(project.id)}
                        className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded-md hover:bg-[var(--bg-subtle)]"
                        style={{ color: 'var(--text-muted)' }}
                        title={`在「${project.name}」中新建会话`}
                        aria-label={`在 ${project.name} 中新建会话`}
                      >
                        <Plus size={14} />
                      </button>

                      <DropdownMenu.Root>
                        <DropdownMenu.Trigger asChild>
                          <button
                            type="button"
                            className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded-md hover:bg-[var(--bg-subtle)]"
                            style={{ color: 'var(--text-muted)' }}
                            aria-label={`项目操作：${project.name}`}
                            title="项目操作"
                          >
                            <MoreHorizontal size={14} />
                          </button>
                        </DropdownMenu.Trigger>

                        <DropdownMenu.Portal>
                          <DropdownMenu.Content
                            align="end"
                            sideOffset={4}
                            className="eri-popover-surface w-[132px] p-1 focus:outline-none"
                          >
                            <DropdownMenu.Item
                              onSelect={() => handleStartDraftSession(project.id)}
                              className="flex cursor-pointer items-center gap-2 rounded-md px-2.5 py-1.5 text-[12.5px] outline-none hover:bg-[var(--bg-hover)] focus:bg-[var(--bg-hover)]"
                            >
                              <Plus size={14} style={{ color: 'var(--text-muted)' }} />
                              <span>新建会话</span>
                            </DropdownMenu.Item>

                            {hasWorkspaceModule && openWorkspaceBinding && (
                              <DropdownMenu.Item
                                onSelect={() =>
                                  openWorkspaceBinding({
                                    scope: 'project',
                                    projectId: project.id,
                                  })
                                }
                                className="flex cursor-pointer items-center gap-2 rounded-md px-2.5 py-1.5 text-[12.5px] outline-none hover:bg-[var(--bg-hover)] focus:bg-[var(--bg-hover)]"
                              >
                                <FolderOpen size={14} style={{ color: 'var(--text-muted)' }} />
                                <span>工作目录</span>
                              </DropdownMenu.Item>
                            )}

                            {renameProject && (
                              <DropdownMenu.Item
                                onSelect={() => {
                                  setRenamingProjectId(project.id);
                                  setRenameProjectDraft(project.name);
                                }}
                                className="flex cursor-pointer items-center gap-2 rounded-md px-2.5 py-1.5 text-[12.5px] outline-none hover:bg-[var(--bg-hover)] focus:bg-[var(--bg-hover)]"
                              >
                                <Pencil size={14} style={{ color: 'var(--text-muted)' }} />
                                <span>重命名</span>
                              </DropdownMenu.Item>
                            )}

                            {deleteProject && (
                              <DropdownMenu.Item
                                onSelect={() => void deleteProject(project.id)}
                                className="flex cursor-pointer items-center gap-2 rounded-md px-2.5 py-1.5 text-[12.5px] outline-none hover:bg-[var(--bg-hover)] focus:bg-[var(--bg-hover)]"
                                style={{ color: 'var(--status-danger-text)' }}
                              >
                                <Trash2 size={14} />
                                <span>删除</span>
                              </DropdownMenu.Item>
                            )}
                          </DropdownMenu.Content>
                        </DropdownMenu.Portal>
                      </DropdownMenu.Root>
                    </div>
                  )}
                </div>
              )}

              {!isCollapsed && (
                <div
                  className={`${
                    animatedProjects[project.id] ? 'eri-disclosure-enter ' : ''
                  }space-y-0.5 pt-0.5`}
                >
                  {projectSessions.length === 0 ? (
                    <div
                      className="pl-[32px] pr-[10px] py-[4px] text-[12px]"
                      style={{ color: 'var(--text-muted)' }}
                    >
                      暂无会话
                    </div>
                  ) : (
                    projectSessions.map(renderSessionRow)
                  )}
                </div>
              )}
            </div>
          );
        })}

        {unassignedSessions.length > 0 && (
          <div className="space-y-0.5">
            <div className="group relative flex items-center rounded-md hover:bg-[var(--bg-hover)]">
              <button
                type="button"
                onClick={() => toggleProject(UNASSIGNED_GROUP_KEY)}
                aria-expanded={!unassignedCollapsed}
                className="eri-pressable flex min-w-0 flex-1 items-center gap-[8px] rounded-md px-[10px] py-[5px] text-left group-hover:pr-[32px] group-focus-within:pr-[32px]"
              >
                <ChevronRight
                  size={14}
                  className="eri-chevron shrink-0"
                  style={{
                    color: 'var(--text-muted)',
                    transform: unassignedCollapsed ? 'rotate(0deg)' : 'rotate(90deg)',
                  }}
                />
                <span
                  className="truncate text-[12.5px] font-medium tracking-[0.005em]"
                  style={{ color: 'var(--text-muted)' }}
                >
                  独立会话
                </span>
              </button>

              {!isOverlay && (
                <div className="absolute right-[4px] top-1/2 flex -translate-y-1/2 items-center opacity-0 transition-opacity group-hover:opacity-100 group-focus-within:opacity-100">
                  <button
                    type="button"
                    onClick={() => handleStartDraftSession('')}
                    className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded-md hover:bg-[var(--bg-subtle)]"
                    style={{ color: 'var(--text-muted)' }}
                    title="新建独立会话"
                    aria-label="新建独立会话"
                  >
                    <Plus size={14} />
                  </button>
                </div>
              )}
            </div>

            {!unassignedCollapsed && (
              <div
                className={`${
                  animatedProjects[UNASSIGNED_GROUP_KEY] ? 'eri-disclosure-enter ' : ''
                }space-y-0.5 pt-0.5`}
              >
                {unassignedSessions.map(renderSessionRow)}
              </div>
            )}
          </div>
        )}

        {projects.length === 0 && unassignedSessions.length === 0 && !creatingProject && (
          <div className="px-[10px] py-1 text-[12.5px]" style={{ color: 'var(--text-muted)' }}>
            暂无会话
          </div>
        )}
      </div>

      <div className="px-[12px] py-[10px] eri-hairline-t flex items-center">
        <button
          type="button"
          onClick={() => openSettings('models')}
          className="eri-pressable flex h-8 w-full items-center gap-[8px] rounded-lg px-[10px] text-[12.5px] hover:bg-[var(--bg-hover)]"
          style={{ color: 'var(--text-secondary)' }}
        >
          <SlidersHorizontal size={14} className="shrink-0" />
          <span className="leading-none">工作台设置</span>
        </button>
      </div>
    </aside>
  );
}
