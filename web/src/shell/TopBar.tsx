import { Fragment } from 'react';
import {
  Moon,
  PanelLeft,
  PanelRightOpen,
  Settings,
  Sun,
} from 'lucide-react';
import { useWorkbench } from '../types/eri';
import { PackManagerPopover, SidebarViewControls } from './packs/PackManager';

interface TopBarProps {
  leftCollapsed: boolean;
  onToggleLeft: () => void;
  availableSidebarCount: number;
  visibleSidebarCount: number;
}

export function TopBar({
  leftCollapsed,
  onToggleLeft,
  availableSidebarCount,
  visibleSidebarCount,
}: TopBarProps) {
  const {
    theme,
    toggleTheme,
    activeSession,
    packs,
    enabledPacks,
    activeStageMode,
    setActiveStageMode,
    rightSidebarCollapsed,
    setRightSidebarCollapsed,
    openSettings,
  } = useWorkbench();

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

  return (
    <header
      className="flex items-center justify-between gap-4 px-4 select-none shrink-0 eri-hairline-b"
      style={{
        height: 'var(--topbar-height)',
        backgroundColor: 'var(--bg-canvas)',
      }}
    >
      {/* 左侧：侧栏折叠、收起时的品牌小标、当前会话标题与 session-header 扩展槽位 */}
      <div className="flex items-center gap-2.5 min-w-0 flex-1">
        <button
          type="button"
          onClick={onToggleLeft}
          className="inline-flex h-7 w-7 items-center justify-center rounded-md transition-colors hover:bg-[var(--bg-hover)] shrink-0"
          style={{ color: 'var(--text-secondary)' }}
          title={leftCollapsed ? '展开项目侧栏' : '收起项目侧栏'}
          aria-label="切换项目侧栏"
        >
          <PanelLeft size={15} />
        </button>

        {leftCollapsed && (
          <img
            src={collapsedMarkSrc}
            alt="Eri"
            width={24}
            height={24}
            className="w-[24px] h-[24px] object-contain bg-transparent shrink-0"
            draggable={false}
          />
        )}

        <h1
          className="text-[14px] font-medium truncate"
          style={{ color: 'var(--text-primary)' }}
          title={activeSession.title}
        >
          {activeSession.title}
        </h1>

        {sessionHeaderNodes.length > 0 && (
          <div className="flex items-center gap-2 shrink-0">
            {sessionHeaderNodes.map((item) => (
              <Fragment key={item.id}>{item.node}</Fragment>
            ))}
          </div>
        )}
      </div>

      {/* 右侧：主舞台切换（仅开启画布扩展包时出现）、扩展包开关与主题切换 */}
      <div className="flex items-center gap-2 shrink-0">
        {activeWorkspaces.length > 0 && (
          <div
            className="inline-flex items-center rounded-lg p-0.5"
            style={{ backgroundColor: 'var(--bg-subtle)' }}
            role="tablist"
            aria-label="主视图模式"
          >
            <button
              type="button"
              role="tab"
              aria-selected={activeStageMode === 'dialogue'}
              onClick={() => setActiveStageMode('dialogue')}
              className="rounded-md px-2.5 py-1 text-[12.5px] font-medium transition-colors"
              style={{
                backgroundColor:
                  activeStageMode === 'dialogue' ? 'var(--bg-elevated)' : 'transparent',
                color:
                  activeStageMode === 'dialogue' ? 'var(--text-primary)' : 'var(--text-secondary)',
              }}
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
                  className="rounded-md px-2.5 py-1 text-[12.5px] font-medium transition-colors"
                  style={{
                    backgroundColor: selected ? 'var(--bg-elevated)' : 'transparent',
                    color: selected ? 'var(--text-primary)' : 'var(--text-secondary)',
                  }}
                >
                  {ws.title}
                </button>
              );
            })}
          </div>
        )}

        {rightPanelHiddenButHasPackViews && (
          <div className="flex items-center">
            {rightSidebarCollapsed && visibleSidebarCount > 0 ? (
              <button
                type="button"
                onClick={() => setRightSidebarCollapsed(false)}
                className="inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 text-[12.5px] transition-colors hover:bg-[var(--bg-hover)]"
                style={{ color: 'var(--text-secondary)' }}
                title="展开右侧面板"
              >
                <PanelRightOpen size={14} />
                <span>侧栏</span>
              </button>
            ) : (
              <SidebarViewControls />
            )}
          </div>
        )}

        <PackManagerPopover />

        <button
          type="button"
          onClick={toggleTheme}
          className="inline-flex h-7 w-7 items-center justify-center rounded-md transition-colors hover:bg-[var(--bg-hover)]"
          style={{ color: 'var(--text-secondary)' }}
          title={theme === 'dark' ? '切换为冷瓷白浅色外观' : '切换为曜石黑深色外观'}
          aria-label={theme === 'dark' ? '切换为浅色外观' : '切换为深色外观'}
        >
          {theme === 'dark' ? <Sun size={15} /> : <Moon size={15} />}
        </button>

        <button
          type="button"
          onClick={() => openSettings('models')}
          className="inline-flex h-7 w-7 items-center justify-center rounded-md transition-colors hover:bg-[var(--bg-hover)]"
          style={{ color: 'var(--text-secondary)' }}
          title="工作台设置"
          aria-label="打开工作台设置"
        >
          <Settings size={15} />
        </button>
      </div>
    </header>
  );
}
