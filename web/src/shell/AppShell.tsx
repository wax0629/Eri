import { useEffect, useMemo, useState } from 'react';
import { Panel, PanelGroup, PanelResizeHandle } from 'react-resizable-panels';
import { Maximize2 } from 'lucide-react';
import { useWorkbench, type SidebarTabContribution } from '../types/eri';
import { TopBar } from './TopBar';
import { LeftNav } from './LeftNav';
import { DialogueView } from './dialogue/DialogueView';
import { SidebarViewControls } from './packs/PackManager';
import { SettingsModal } from './SettingsModal';

export function AppShell() {
  const {
    packs,
    enabledPacks,
    sidebarPrefs,
    rightSidebarCollapsed,
    activeSidebarTabId,
    setActiveSidebarTabId,
    activeStageMode,
    setActiveStageMode,
    toastMessage,
  } = useWorkbench();

  const [leftCollapsed, setLeftCollapsed] = useState(false);

  const availablePackViews = useMemo(() => {
    const map = new Map<string, SidebarTabContribution & { packId: string }>();
    for (const pack of packs) {
      if (!enabledPacks[pack.id] || !pack.sidebarViews) continue;
      for (const view of pack.sidebarViews) {
        map.set(view.id, { ...view, packId: pack.id });
      }
    }
    return map;
  }, [packs, enabledPacks]);

  const visibleSidebarTabs = useMemo(() => {
    const orderedPrefs = [...sidebarPrefs].sort((a, b) => a.order - b.order);
    const result: Array<SidebarTabContribution & { packId: string }> = [];

    for (const pref of orderedPrefs) {
      if (!pref.visible) continue;
      const view = availablePackViews.get(pref.viewId);
      if (view) {
        result.push(view);
      }
    }

    for (const [id, view] of availablePackViews.entries()) {
      if (!sidebarPrefs.some((p) => p.viewId === id)) {
        result.push(view);
      }
    }
    return result;
  }, [availablePackViews, sidebarPrefs]);

  useEffect(() => {
    if (visibleSidebarTabs.length === 0) {
      if (activeSidebarTabId !== null) {
        setActiveSidebarTabId(null);
      }
      return;
    }
    const exists = visibleSidebarTabs.some((t) => t.id === activeSidebarTabId);
    if (!exists) {
      setActiveSidebarTabId(visibleSidebarTabs[0].id);
    }
  }, [visibleSidebarTabs, activeSidebarTabId, setActiveSidebarTabId]);

  const activeWorkspace = useMemo(() => {
    if (activeStageMode === 'dialogue') return null;
    for (const pack of packs) {
      if (enabledPacks[pack.id] && pack.workspaceView?.id === activeStageMode) {
        return pack.workspaceView;
      }
    }
    return null;
  }, [packs, enabledPacks, activeStageMode]);

  useEffect(() => {
    if (activeStageMode !== 'dialogue' && !activeWorkspace) {
      setActiveStageMode('dialogue');
    }
  }, [activeStageMode, activeWorkspace, setActiveStageMode]);

  const showRightSidebar =
    !activeWorkspace && visibleSidebarTabs.length > 0 && !rightSidebarCollapsed;

  const currentRightTab =
    visibleSidebarTabs.find((t) => t.id === activeSidebarTabId) ?? visibleSidebarTabs[0] ?? null;

  return (
    <div
      className="flex h-screen w-screen flex-col overflow-hidden"
      style={{
        backgroundColor: 'var(--bg-app)',
        color: 'var(--text-primary)',
      }}
    >
      <div className="flex flex-1 min-h-0 overflow-hidden">
        <PanelGroup direction="horizontal" className="h-full w-full">
          {/* 左栏：纯肖像标识 + 单行对齐项目/会话树 */}
          {!leftCollapsed && (
            <>
              <Panel id="left-nav" order={1} defaultSize={16} minSize={13} maxSize={24}>
                <LeftNav />
              </Panel>
              <PanelResizeHandle className="eri-resize-handle" />
            </>
          )}

          {/* 右侧主体区域：顶栏 + 主舞台 + 按需出现的右侧面板 */}
          <Panel id="main-region" order={2} defaultSize={leftCollapsed ? 100 : 84} minSize={50}>
            <div className="flex h-full w-full flex-col overflow-hidden">
              <TopBar
                leftCollapsed={leftCollapsed}
                onToggleLeft={() => setLeftCollapsed((v) => !v)}
                availableSidebarCount={availablePackViews.size}
                visibleSidebarCount={visibleSidebarTabs.length}
              />

              <div className="flex-1 min-h-0 overflow-hidden">
                <PanelGroup direction="horizontal" className="h-full w-full">
                  {!activeWorkspace ? (
                    <>
                      <Panel
                        id="center-dialogue"
                        order={1}
                        defaultSize={showRightSidebar ? 58 : 100}
                        minSize={38}
                      >
                        <main
                          className="h-full w-full overflow-hidden flex flex-col"
                          style={{ backgroundColor: 'var(--bg-canvas)' }}
                        >
                          <DialogueView />
                        </main>
                      </Panel>

                      {/* 0 个可见侧栏视图时右侧栏完全消失 */}
                      {showRightSidebar && currentRightTab && (
                        <>
                          <PanelResizeHandle className="eri-resize-handle" />
                          <Panel
                            id="right-sidebar"
                            order={2}
                            defaultSize={42}
                            minSize={28}
                            maxSize={56}
                          >
                            <aside
                              className="flex h-full w-full flex-col overflow-hidden"
                              style={{ backgroundColor: 'var(--bg-panel)' }}
                              aria-label="侧栏视图"
                            >
                              <div
                                className="flex h-10 items-center justify-between gap-2 px-3.5 shrink-0 eri-hairline-b"
                                style={{ backgroundColor: 'var(--bg-panel)' }}
                              >
                                <div
                                  className="flex items-center gap-5 overflow-x-auto no-scrollbar min-w-0 h-full"
                                  role="tablist"
                                >
                                  {visibleSidebarTabs.map((tab) => {
                                    const isSelected = tab.id === currentRightTab.id;
                                    return (
                                      <button
                                        key={tab.id}
                                        type="button"
                                        role="tab"
                                        aria-selected={isSelected}
                                        onClick={() => setActiveSidebarTabId(tab.id)}
                                        className="relative inline-flex h-full items-center px-0.5 text-[13px] transition-colors shrink-0"
                                        style={{
                                          color: isSelected
                                            ? 'var(--text-primary)'
                                            : 'var(--text-muted)',
                                          fontWeight: isSelected ? 500 : 400,
                                        }}
                                      >
                                        <span>{tab.title}</span>
                                        {isSelected && (
                                          <span
                                            className="absolute bottom-0 left-0 right-0 h-[1.5px] rounded-full"
                                            style={{ backgroundColor: 'var(--text-primary)' }}
                                          />
                                        )}
                                      </button>
                                    );
                                  })}
                                </div>

                                <div className="shrink-0">
                                  <SidebarViewControls />
                                </div>
                              </div>

                              <div
                                className="flex-1 min-h-0 overflow-hidden flex flex-col"
                                style={{ backgroundColor: 'var(--bg-panel)' }}
                              >
                                {currentRightTab.render()}
                              </div>
                            </aside>
                          </Panel>
                        </>
                      )}
                    </>
                  ) : (
                    /* 画布扩展包接管主舞台，核心对话自动停靠右侧抽屉（无微型小头像） */
                    <>
                      <Panel id="center-workspace" order={1} defaultSize={64} minSize={44}>
                        <main
                          className="h-full w-full overflow-hidden flex flex-col"
                          style={{ backgroundColor: 'var(--bg-canvas)' }}
                        >
                          {activeWorkspace.render()}
                        </main>
                      </Panel>

                      <PanelResizeHandle className="eri-resize-handle" />

                      <Panel
                        id="right-copilot-drawer"
                        order={2}
                        defaultSize={36}
                        minSize={26}
                        maxSize={48}
                      >
                        <aside
                          className="flex h-full w-full flex-col overflow-hidden"
                          style={{ backgroundColor: 'var(--bg-canvas)' }}
                          aria-label="侧栏 Copilot 对话"
                        >
                          <div
                            className="flex h-10 items-center justify-between px-4 shrink-0 eri-hairline-b"
                            style={{ backgroundColor: 'var(--bg-panel)' }}
                          >
                            <span
                              className="text-[13px] font-medium truncate"
                              style={{ color: 'var(--text-primary)' }}
                            >
                              Copilot 对话
                            </span>

                            <button
                              type="button"
                              onClick={() => setActiveStageMode('dialogue')}
                              className="inline-flex items-center gap-1 rounded-md px-2 py-1 text-[12px] transition-colors hover:bg-[var(--bg-hover)]"
                              style={{ color: 'var(--text-secondary)' }}
                              title="返回对话主视图"
                            >
                              <Maximize2 size={12} />
                              <span>返回主视图</span>
                            </button>
                          </div>

                          <div className="flex-1 min-h-0 overflow-hidden flex flex-col">
                            <DialogueView />
                          </div>
                        </aside>
                      </Panel>
                    </>
                  )}
                </PanelGroup>
              </div>
            </div>
          </Panel>
        </PanelGroup>
      </div>

      {toastMessage && (
        <div
          className="fixed bottom-5 right-5 z-50 rounded-lg px-3.5 py-2 text-[13px]"
          style={{
            backgroundColor: 'var(--bg-elevated)',
            border: '1px solid var(--border-default)',
            boxShadow: 'var(--shadow-popover)',
            color: 'var(--text-primary)',
          }}
          role="status"
        >
          {toastMessage}
        </div>
      )}

      <SettingsModal />
    </div>
  );
}
