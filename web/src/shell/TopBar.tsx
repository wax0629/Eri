import { Fragment, useEffect, useState, type KeyboardEvent } from 'react';
import {
  Activity,
  Moon,
  PanelLeft,
  PanelRightOpen,
  Pencil,
  Settings,
  Sun,
} from 'lucide-react';
import { useWorkbench } from '../types/eri';
import { SidebarViewControls } from './packs/PackManager';
import { WorkspaceHeaderCapsule } from './WorkspaceControls';

interface TopBarProps {
  leftCollapsed: boolean;
  onToggleLeft: () => void;
  availableSidebarCount: number;
  visibleSidebarCount: number;
  collapsedSidebarLabel?: string;
  collapsedSidebarTabs?: Array<{ id: string; title: string }>;
}

export function TopBar({
  leftCollapsed,
  onToggleLeft,
  availableSidebarCount,
  visibleSidebarCount,
  collapsedSidebarLabel = '侧栏',
  collapsedSidebarTabs,
}: TopBarProps) {
  const {
    theme,
    toggleTheme,
    activeSession,
    renameSession,
    packs,
    enabledPacks,
    activeStageMode,
    setActiveStageMode,
    rightSidebarCollapsed,
    setRightSidebarCollapsed,
    setActiveSidebarTabId,
    openSettings,
  } = useWorkbench();

  const [editingTitle, setEditingTitle] = useState(false);
  const [titleDraft, setTitleDraft] = useState('');

  useEffect(() => {
    setEditingTitle(false);
  }, [activeSession.id]);

  const enabledPackList = packs.filter((p) => enabledPacks[p.id]);
  const sessionHeaderNodes = enabledPackList
    .filter((p) => typeof p.renderSessionHeader === 'function')
    .map((p) => ({ id: p.id, node: p.renderSessionHeader!() }));

  const activeWorkspaces = enabledPackList
    .filter((p) => p.workspaceView)
    .map((p) => ({ packId: p.id, ...p.workspaceView! }));

  const rightPanelHiddenButHasPackViews =
    availableSidebarCount > 0 &&
    activeStageMode === 'dialogue' &&
    (rightSidebarCollapsed || visibleSidebarCount === 0);

  const collapsedMarkSrc =
    theme === 'dark' ? '/brand/svg/eri-icon-macos.svg' : '/brand/svg/eri-mark.svg';

  const hasLiveSession = Boolean(activeSession.id);

  const startRename = () => {
    if (!hasLiveSession || !renameSession) return;
    setTitleDraft(activeSession.rawTitle ?? activeSession.title);
    setEditingTitle(true);
  };

  const commitRename = async () => {
    setEditingTitle(false);
    if (!hasLiveSession || !renameSession) return;
    const trimmed = titleDraft.trim();
    const current = activeSession.rawTitle ?? activeSession.title;
    if (trimmed === current) return;
    await renameSession(activeSession.id, trimmed);
  };

  return (
    <header
      className="flex items-center justify-between gap-4 px-4 select-none shrink-0 eri-hairline-b"
      style={{
        height: 'var(--topbar-height)',
        backgroundColor: 'var(--bg-canvas)',
      }}
    >
      {/* 左侧：侧栏折叠、收起时的品牌小标、当前会话标题（支持内联重命名）与 session-header 扩展槽位 */}
      <div data-flip-left="true" className="flex items-center gap-2.5 min-w-0 flex-1">
        <button
          type="button"
          onClick={onToggleLeft}
          className="eri-pressable-icon inline-flex h-7 w-7 items-center justify-center rounded-md hover:bg-[var(--bg-hover)] shrink-0"
          style={{ color: 'var(--text-secondary)' }}
          title={leftCollapsed ? '展开项目侧栏' : '收起项目侧栏'}
          aria-label="切换项目侧栏"
        >
          <PanelLeft size={16} />
        </button>

        {leftCollapsed && (
          <img
            src={collapsedMarkSrc}
            alt="Eri"
            width={24}
            height={24}
            className="eri-mark-enter w-[24px] h-[24px] object-contain bg-transparent shrink-0"
            draggable={false}
          />
        )}

        {editingTitle ? (
          <input
            type="text"
            autoFocus
            value={titleDraft}
            onChange={(e) => setTitleDraft(e.target.value)}
            onBlur={() => void commitRename()}
            onKeyDown={(e: KeyboardEvent<HTMLInputElement>) => {
              if (e.key === 'Enter' && !e.nativeEvent.isComposing) {
                e.preventDefault();
                void commitRename();
              } else if (e.key === 'Escape') {
                e.preventDefault();
                setEditingTitle(false);
              }
            }}
            aria-label="重命名当前会话"
            className="eri-search-input h-7 max-w-[320px] flex-1 rounded-md px-2 text-[14px] font-medium tracking-[-0.014em] focus:outline-none"
          />
        ) : (
          <div className="group flex items-center gap-1 min-w-0">
            <h1
              onDoubleClick={startRename}
              className="text-[14px] font-medium tracking-[-0.014em] truncate"
              style={{ color: 'var(--text-primary)' }}
              title={activeSession.title}
            >
              {activeSession.title}
            </h1>
            {hasLiveSession && renameSession && (
              <button
                type="button"
                onClick={startRename}
                className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded-md opacity-0 transition-opacity hover:bg-[var(--bg-hover)] group-hover:opacity-100 focus:opacity-100 shrink-0"
                style={{ color: 'var(--text-muted)' }}
                title="重命名当前会话"
                aria-label="重命名当前会话"
              >
                <Pencil size={12} />
              </button>
            )}
          </div>
        )}

        <WorkspaceHeaderCapsule />

        {sessionHeaderNodes.length > 0 && (
          <div className="flex items-center gap-2 shrink-0">
            {sessionHeaderNodes.map((item) => (
              <Fragment key={item.id}>{item.node}</Fragment>
            ))}
          </div>
        )}
      </div>

      {/* 右侧：按需主舞台/侧栏入口 + 极简主题切换（左栏收起时补设置图标，不重复放置左栏会话菜单） */}
      <div className="flex items-center gap-1.5 shrink-0">
        {activeWorkspaces.length > 0 && (
          <div
            className="inline-flex items-center rounded-lg p-0.5 mr-0.5"
            style={{ backgroundColor: 'var(--bg-subtle)' }}
            role="tablist"
            aria-label="主视图模式"
          >
            <button
              type="button"
              role="tab"
              aria-selected={activeStageMode === 'dialogue'}
              onClick={() => setActiveStageMode('dialogue')}
              className="eri-pressable eri-segment-btn rounded-md px-2.5 py-1 text-[12.5px] font-medium"
            >
              对话
            </button>
            {activeWorkspaces.map((ws) => {
              const selected = activeStageMode === ws.id;
              return (
                <button
                  key={ws.id}
                  type="button"
                  role="tab"
                  aria-selected={selected}
                  onClick={() => setActiveStageMode(ws.id)}
                  className="eri-pressable eri-segment-btn rounded-md px-2.5 py-1 text-[12.5px] font-medium"
                >
                  {ws.title}
                </button>
              );
            })}
          </div>
        )}

        {rightPanelHiddenButHasPackViews && (
          <div className="flex items-center gap-1 mr-0.5">
            {rightSidebarCollapsed && visibleSidebarCount > 0 ? (
              collapsedSidebarTabs && collapsedSidebarTabs.length > 0 ? (
                collapsedSidebarTabs.map((tab) => (
                  <button
                    key={tab.id}
                    type="button"
                    data-testid={`topbar-sidebar-open-${tab.id}`}
                    onClick={() => {
                      setActiveSidebarTabId(tab.id);
                      setRightSidebarCollapsed(false);
                    }}
                    className="eri-pressable inline-flex h-7 items-center gap-1.5 rounded-md px-2 text-[12.5px] hover:bg-[var(--bg-hover)]"
                    style={{ color: 'var(--text-secondary)' }}
                    title={`展开 ${tab.title}`}
                    aria-label={`展开 ${tab.title}`}
                  >
                    {tab.id === 'inspector' ? (
                      <Activity size={14} />
                    ) : (
                      <PanelRightOpen size={14} />
                    )}
                    <span className="leading-none">{tab.title}</span>
                  </button>
                ))
              ) : (
                <button
                  type="button"
                  onClick={() => setRightSidebarCollapsed(false)}
                  className="eri-pressable inline-flex h-7 items-center gap-1.5 rounded-md px-2.5 text-[12.5px] hover:bg-[var(--bg-hover)]"
                  style={{ color: 'var(--text-secondary)' }}
                  title="展开右侧面板"
                >
                  <PanelRightOpen size={14} />
                  <span className="leading-none">{collapsedSidebarLabel}</span>
                </button>
              )
            ) : (
              <SidebarViewControls />
            )}
          </div>
        )}

        <button
          type="button"
          onClick={toggleTheme}
          className="eri-pressable-icon inline-flex h-7 w-7 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
          style={{ color: 'var(--text-secondary)' }}
          title={theme === 'dark' ? '切换为冷瓷白浅色外观' : '切换为曜石黑深色外观'}
          aria-label={theme === 'dark' ? '切换为浅色外观' : '切换为深色外观'}
        >
          {theme === 'dark' ? <Sun size={16} /> : <Moon size={16} />}
        </button>

        {leftCollapsed && (
          <button
            type="button"
            onClick={() => openSettings('models')}
            className="eri-pressable-icon inline-flex h-7 w-7 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
            style={{ color: 'var(--text-secondary)' }}
            title="工作台设置"
            aria-label="打开工作台设置"
          >
            <Settings size={16} />
          </button>
        )}
      </div>
    </header>
  );
}
