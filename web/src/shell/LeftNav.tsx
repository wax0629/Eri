import { useState } from 'react';
import { ChevronDown, ChevronRight, Plus, SlidersHorizontal } from 'lucide-react';
import { useWorkbench, type Session } from '../types/eri';

export function LeftNav() {
  const {
    theme,
    projects,
    sessions,
    activeSessionId,
    selectSession,
    isRunActive,
    openSettings,
    notify,
  } = useWorkbench();

  const [collapsedProjects, setCollapsedProjects] = useState<Record<string, boolean>>({});

  const toggleProject = (projectId: string) => {
    setCollapsedProjects((prev) => ({ ...prev, [projectId]: !prev[projectId] }));
  };

  const renderStatusDot = (session: Session, isActive: boolean) => {
    if ((isActive && isRunActive) || session.status === 'running') {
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
    if (session.status === 'paused') {
      return (
        <span
          className="inline-block h-1.5 w-1.5 rounded-full shrink-0"
          style={{ backgroundColor: 'var(--text-faint)' }}
          title="会话已暂停"
        />
      );
    }
    return null;
  };

  const brandMarkSrc =
    theme === 'dark' ? '/brand/svg/eri-icon-macos.svg' : '/brand/svg/eri-mark.svg';

  return (
    <aside
      className="flex h-full w-full flex-col select-none overflow-hidden"
      style={{ backgroundColor: 'var(--bg-app)' }}
      aria-label="项目与会话导航"
    >
      {/* 左上角纯肖像标识（真实 48px × 48px，纯透明底，充足顶部呼吸空间） */}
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

      {/* 新建会话触感按钮（与项目图标及底部设置共享 x=22px 图标左轴线） */}
      <div className="px-[12px] pb-[12px]">
        <button
          type="button"
          onClick={() => notify('已创建新会话（默认不绑定本机目录，可随时按需关联）')}
          className="flex w-full items-center gap-[8px] rounded-lg px-[10px] py-[7px] text-[13px] font-medium transition-colors hover:bg-[var(--bg-hover)]"
          style={{
            backgroundColor: theme === 'dark' ? 'var(--bg-subtle)' : 'var(--bg-elevated)',
            color: 'var(--text-primary)',
            border: '1px solid var(--border-subtle)',
            boxShadow: theme === 'dark' ? 'none' : '0 1px 2px rgba(15, 23, 42, 0.03)',
          }}
        >
          <Plus size={14} className="shrink-0" style={{ color: 'var(--text-secondary)' }} />
          <span>新建会话</span>
        </button>
      </div>

      {/* 单行纯净项目与会话树（项目文本 x=44px，会话文本严格对齐 x=44px，0.0px 偏差） */}
      <div className="flex-1 overflow-y-auto px-[12px] py-1 space-y-4">
        {projects.map((project) => {
          const isCollapsed = !!collapsedProjects[project.id];
          const projectSessions = sessions.filter((s) => s.projectId === project.id);

          return (
            <div key={project.id} className="space-y-0.5">
              <button
                type="button"
                onClick={() => toggleProject(project.id)}
                className="flex w-full items-center gap-[8px] rounded-md px-[10px] py-[5px] text-left transition-colors hover:bg-[var(--bg-hover)]"
              >
                {isCollapsed ? (
                  <ChevronRight
                    size={14}
                    className="shrink-0"
                    style={{ color: 'var(--text-muted)' }}
                  />
                ) : (
                  <ChevronDown
                    size={14}
                    className="shrink-0"
                    style={{ color: 'var(--text-muted)' }}
                  />
                )}
                <span
                  className="truncate text-[12.5px] font-medium"
                  style={{ color: 'var(--text-muted)' }}
                >
                  {project.name}
                </span>
              </button>

              {!isCollapsed && (
                <div className="space-y-0.5 pt-0.5">
                  {projectSessions.map((session) => {
                    const isActive = session.id === activeSessionId;
                    const dot = renderStatusDot(session, isActive);

                    return (
                      <button
                        key={session.id}
                        type="button"
                        onClick={() => selectSession(session.id)}
                        className="flex w-full items-center justify-between gap-2 rounded-lg pl-[32px] pr-[10px] py-[6px] text-left transition-colors hover:bg-[var(--bg-hover)]"
                        style={{
                          backgroundColor: isActive ? 'var(--bg-active)' : undefined,
                          color: isActive ? 'var(--text-primary)' : 'var(--text-secondary)',
                        }}
                      >
                        <span
                          className="truncate text-[13px] leading-snug"
                          style={{ fontWeight: isActive ? 500 : 400 }}
                        >
                          {session.title}
                        </span>
                        {dot}
                      </button>
                    );
                  })}
                </div>
              )}
            </div>
          );
        })}
      </div>

      {/* 底部工作台设置（共享同一 x=22px 图标轴线与 x=44px 文本轴线） */}
      <div className="px-[12px] py-[10px] eri-hairline-t flex items-center">
        <button
          type="button"
          onClick={() => openSettings('models')}
          className="flex w-full items-center gap-[8px] rounded-lg px-[10px] py-[6px] text-[12.5px] transition-colors hover:bg-[var(--bg-hover)]"
          style={{ color: 'var(--text-secondary)' }}
        >
          <SlidersHorizontal size={14} className="shrink-0" />
          <span>工作台设置</span>
        </button>
      </div>
    </aside>
  );
}
