import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { Panel, PanelGroup, PanelResizeHandle } from 'react-resizable-panels';
import { Maximize2 } from 'lucide-react';
import { gateWorkbench } from '../modules/packAvailability';
import { WorkbenchStateContext, useWorkbench, type SidebarTabContribution } from '../types/eri';
import { TopBar } from './TopBar';
import { LeftNav } from './LeftNav';
import { DialogueView } from './dialogue/DialogueView';
import { SidebarViewControls } from './packs/PackManager';
import { SettingsModal } from './SettingsModal';

const SIDEBAR_OPEN_MS = 185;
const SIDEBAR_CLOSE_MS = 175;
const SIDEBAR_EASING = 'cubic-bezier(0.22, 1, 0.36, 1)';

function prefersReducedMotion(): boolean {
  return (
    typeof window !== 'undefined' &&
    window.matchMedia('(prefers-reduced-motion: reduce)').matches
  );
}

function captureElementLefts(
  root: HTMLElement | null,
  selector: string
): Map<Element, number> {
  const map = new Map<Element, number>();
  if (!root) return map;
  for (const el of root.querySelectorAll(selector)) {
    map.set(el, el.getBoundingClientRect().left);
  }
  return map;
}

function playFlipHorizontal(
  root: HTMLElement | null,
  selector: string,
  prevLefts: Map<Element, number>,
  duration: number,
  onFinish?: () => void
) {
  if (!root || prevLefts.size === 0 || prefersReducedMotion()) {
    onFinish?.();
    return;
  }
  const animations: Animation[] = [];
  for (const el of root.querySelectorAll(selector)) {
    const prevLeft = prevLefts.get(el);
    if (prevLeft === undefined) continue;
    for (const anim of el.getAnimations()) {
      anim.cancel();
    }
    const nextLeft = el.getBoundingClientRect().left;
    const dx = prevLeft - nextLeft;
    if (Math.abs(dx) < 0.5) continue;
    animations.push(
      el.animate(
        [
          { transform: `translate3d(${dx}px, 0, 0)` },
          { transform: 'translate3d(0, 0, 0)' },
        ],
        { duration, easing: SIDEBAR_EASING }
      )
    );
  }
  if (animations.length === 0) {
    onFinish?.();
    return;
  }
  if (onFinish) {
    void Promise.all(animations.map((a) => a.finished.catch(() => undefined))).then(() => {
      onFinish();
    });
  }
}

interface RightClosingSnapshot {
  width: number;
  tabs: Array<{ id: string; title: string }>;
  activeTabId: string | null;
}

export function AppShell() {
  const state = useWorkbench();
  const gated = useMemo(() => gateWorkbench(state), [state]);
  return (
    <WorkbenchStateContext.Provider value={gated}>
      <WorkbenchLayout />
    </WorkbenchStateContext.Provider>
  );
}

function WorkbenchLayout() {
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
  const [leftPhase, setLeftPhase] = useState<'open' | 'opening' | 'closing' | 'closed'>('open');
  const [leftOverlayWidth, setLeftOverlayWidth] = useState<number | null>(null);
  const [rightClosing, setRightClosing] = useState<RightClosingSnapshot | null>(null);
  const [leftCollapsedProjects, setLeftCollapsedProjects] = useState<Record<string, boolean>>({});
  const [leftAnimatedProjects, setLeftAnimatedProjects] = useState<Record<string, boolean>>({});
  const leftNavScrollTopRef = useRef<number>(0);

  const handleToggleLeftProject = useCallback((projectId: string) => {
    setLeftAnimatedProjects((prev) => (prev[projectId] ? prev : { ...prev, [projectId]: true }));
    setLeftCollapsedProjects((prev) => ({ ...prev, [projectId]: !prev[projectId] }));
  }, []);

  const shellRootRef = useRef<HTMLDivElement | null>(null);
  const stageRegionRef = useRef<HTMLDivElement | null>(null);
  const leftSidebarElRef = useRef<HTMLDivElement | null>(null);
  const leftOverlayRef = useRef<HTMLDivElement | null>(null);
  const rightSidebarElRef = useRef<HTMLElement | null>(null);
  const copilotDrawerElRef = useRef<HTMLElement | null>(null);
  const rightGhostRef = useRef<HTMLElement | null>(null);

  const lastLeftWidthRef = useRef<number>(220);
  const lastLeftPercentRef = useRef<number>(16);
  const leftStartOffsetRef = useRef<number | null>(null);
  const pendingLeftCloseFlipRef = useRef<Map<Element, number> | null>(null);

  const lastStageLeftsRef = useRef<Map<Element, number>>(new Map());
  const lastRightWidthRef = useRef<number>(460);
  const lastRightTabsRef = useRef<Array<{ id: string; title: string }>>([]);
  const lastRightActiveIdRef = useRef<string | null>(null);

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
  const mergeSingleFilesHeader =
    visibleSidebarTabs.length === 1 && currentRightTab?.id === 'files';

  /* 持续零开销记录中栏锚点与右栏宽度，确保任何外部触发都能精确 FLIP */
  useEffect(() => {
    if (visibleSidebarTabs.length > 0) {
      lastRightTabsRef.current = visibleSidebarTabs.map((t) => ({
        id: t.id,
        title: t.title,
      }));
      lastRightActiveIdRef.current = currentRightTab?.id ?? visibleSidebarTabs[0].id;
    }
  }, [visibleSidebarTabs, currentRightTab]);

  const syncStageMetrics = useCallback(() => {
    if (leftSidebarElRef.current) {
      const lw = leftSidebarElRef.current.offsetWidth;
      if (lw > 0) lastLeftWidthRef.current = lw;
    }
    if (rightSidebarElRef.current) {
      const w = rightSidebarElRef.current.offsetWidth;
      if (w > 0) lastRightWidthRef.current = w;
    }
    lastStageLeftsRef.current = captureElementLefts(
      stageRegionRef.current,
      '[data-flip-stage]'
    );
  }, []);

  useEffect(() => {
    syncStageMetrics();
    const ro = new ResizeObserver(syncStageMetrics);
    if (stageRegionRef.current) ro.observe(stageRegionRef.current);
    if (leftSidebarElRef.current) ro.observe(leftSidebarElRef.current);
    if (rightSidebarElRef.current) ro.observe(rightSidebarElRef.current);
    return () => ro.disconnect();
  }, [showRightSidebar, leftCollapsed, activeWorkspace, syncStageMetrics]);

  /* 左侧栏开关：收起与展开全程均在全宽视口内做无裁切 GPU 滑移，避免 TopBar 文字被 Panel overflow 切掉 */
  const handleToggleLeft = useCallback(() => {
    const root = shellRootRef.current;
    if (!root) return;

    if (leftPhase === 'open' || leftPhase === 'opening') {
      const prevLefts = captureElementLefts(root, '[data-flip-left], [data-flip-stage]');
      const overlayRect = leftOverlayRef.current?.getBoundingClientRect();
      const w =
        leftPhase === 'open'
          ? (leftSidebarElRef.current?.offsetWidth ?? lastLeftWidthRef.current)
          : (leftOverlayWidth ?? lastLeftWidthRef.current);
      if (w > 0) lastLeftWidthRef.current = w;

      leftStartOffsetRef.current = overlayRect ? overlayRect.left : 0;
      pendingLeftCloseFlipRef.current = prevLefts;

      if (prefersReducedMotion()) {
        setLeftOverlayWidth(null);
        setLeftCollapsed(true);
        setLeftPhase('closed');
        return;
      }

      setLeftOverlayWidth(w);
      setLeftCollapsed(true);
      setLeftPhase('closing');
    } else {
      // 从 closed 或 closing（中途打断）展开
      const containerWidth = root.offsetWidth || window.innerWidth;
      const targetW = Math.round((containerWidth * lastLeftPercentRef.current) / 100);
      const overlayRect = leftOverlayRef.current?.getBoundingClientRect();
      leftStartOffsetRef.current = overlayRect ? overlayRect.left : -targetW;

      if (prefersReducedMotion()) {
        setLeftOverlayWidth(null);
        setLeftCollapsed(false);
        setLeftPhase('open');
        return;
      }

      // 保持 main-region 暂时全宽，用全视口 GPU 滑移把左栏与顶栏/中栏完整推到位，0px 裁切、到位后无缝交接给 Panel
      setLeftOverlayWidth(targetW);
      setLeftPhase('opening');
    }
  }, [leftPhase, leftOverlayWidth]);

  /* 左侧栏收起时的 FLIP 平移（此时 main-region 已扩至全宽，无裁切） */
  useLayoutEffect(() => {
    const prevLefts = pendingLeftCloseFlipRef.current;
    if (!prevLefts || leftPhase !== 'closing') return;
    pendingLeftCloseFlipRef.current = null;

    playFlipHorizontal(
      shellRootRef.current,
      '[data-flip-left], [data-flip-stage]',
      prevLefts,
      SIDEBAR_CLOSE_MS,
      syncStageMetrics
    );
  }, [leftPhase, syncStageMetrics]);

  /* 左侧栏全视口覆盖层动画（统一驱动 opening 与 closing，天然可中途打断） */
  useLayoutEffect(() => {
    if (
      (leftPhase !== 'opening' && leftPhase !== 'closing') ||
      leftOverlayWidth === null ||
      !leftOverlayRef.current
    ) {
      return;
    }

    const root = shellRootRef.current;
    const el = leftOverlayRef.current;
    const targetW = leftOverlayWidth;
    const startX =
      leftStartOffsetRef.current !== null
        ? leftStartOffsetRef.current
        : leftPhase === 'opening'
          ? -targetW
          : 0;
    leftStartOffsetRef.current = null;

    if (leftPhase === 'closing') {
      const anim = el.animate(
        [
          { transform: `translate3d(${startX}px, 0, 0)`, opacity: 1 },
          { transform: `translate3d(${-targetW}px, 0, 0)`, opacity: 0.9 },
        ],
        { duration: SIDEBAR_CLOSE_MS, easing: SIDEBAR_EASING, fill: 'forwards' }
      );
      let cancelled = false;
      anim.onfinish = () => {
        if (cancelled) return;
        setLeftOverlayWidth(null);
        setLeftPhase('closed');
      };
      return () => {
        cancelled = true;
        anim.cancel();
      };
    }

    // leftPhase === 'opening'：左栏从 startX -> 0；TopBar 左侧与中栏在全宽视口内向右无裁切同步滑到位
    const animations: Animation[] = [];
    animations.push(
      el.animate(
        [
          { transform: `translate3d(${startX}px, 0, 0)` },
          { transform: 'translate3d(0, 0, 0)' },
        ],
        { duration: SIDEBAR_OPEN_MS, easing: SIDEBAR_EASING, fill: 'forwards' }
      )
    );

    if (root) {
      // 计算 TopBar 左侧组（无裁切右移 targetW）
      const topLeftEl = root.querySelector('[data-flip-left]');
      if (topLeftEl) {
        const currentShift = topLeftEl.getBoundingClientRect().left - 16;
        for (const a of topLeftEl.getAnimations()) a.cancel();
        const fromX = Math.max(0, currentShift);
        animations.push(
          topLeftEl.animate(
            [
              { transform: `translate3d(${fromX}px, 0, 0)` },
              { transform: `translate3d(${targetW}px, 0, 0)` },
            ],
            { duration: SIDEBAR_OPEN_MS, easing: SIDEBAR_EASING, fill: 'forwards' }
          )
        );
      }

      // 计算对话列与输入框在展开左栏后的精确目标位移（区分普通居中主舞台与 Workspace 右侧 Copilot 抽屉）
      const containerW = root.offsetWidth || window.innerWidth;
      const isDocked = activeStageMode !== 'dialogue';
      let targetStageLeft: number;
      if (isDocked) {
        const copilotW = copilotDrawerElRef.current?.offsetWidth ?? containerW * 0.36;
        const copilotRatio = containerW > 0 ? copilotW / containerW : 0.36;
        const newWorkspaceW = (containerW - targetW) * (1 - copilotRatio);
        targetStageLeft = targetW + newWorkspaceW + 16;
      } else {
        const rightW =
          showRightSidebar && rightSidebarElRef.current
            ? rightSidebarElRef.current.offsetWidth
            : 0;
        const rightRatio = containerW > 0 ? rightW / containerW : 0;
        const newCenterW = (containerW - targetW) * (1 - rightRatio);
        const padX = 24;
        const innerAvail = Math.max(0, newCenterW - padX * 2);
        const contentW = Math.min(720, innerAvail);
        targetStageLeft = targetW + padX + (innerAvail - contentW) / 2;
      }

      for (const stageEl of root.querySelectorAll('[data-flip-stage]')) {
        const currentVisualLeft = stageEl.getBoundingClientRect().left;
        for (const a of stageEl.getAnimations()) a.cancel();
        const restLeft = stageEl.getBoundingClientRect().left;
        const fromX = currentVisualLeft - restLeft;
        const toX = targetStageLeft - restLeft;
        if (Math.abs(toX - fromX) > 0.5) {
          animations.push(
            stageEl.animate(
              [
                { transform: `translate3d(${fromX}px, 0, 0)` },
                { transform: `translate3d(${toX}px, 0, 0)` },
              ],
              { duration: SIDEBAR_OPEN_MS, easing: SIDEBAR_EASING, fill: 'forwards' }
            )
          );
        }
      }
    }

    let cancelled = false;
    void Promise.all(animations.map((a) => a.finished.catch(() => undefined))).then(() => {
      if (cancelled) return;
      setLeftOverlayWidth(null);
      setLeftCollapsed(false);
      setLeftPhase('open');
    });

    return () => {
      cancelled = true;
      // 依赖变化重建动画前保留当前实时视觉位置，防止左栏跳回屏幕外重滑
      leftStartOffsetRef.current = el.getBoundingClientRect().left;
      for (const a of animations) a.cancel();
    };
  }, [leftPhase, leftOverlayWidth, showRightSidebar, activeStageMode]);

  /* 展开动画交接给真实 Panel 后，在浏览器绘制前同步清掉 fill:forwards 动画，保证 0 帧闪烁 */
  useLayoutEffect(() => {
    if (leftPhase !== 'open' || leftCollapsed || !shellRootRef.current) return;
    for (const node of shellRootRef.current.querySelectorAll('[data-flip-left], [data-flip-stage]')) {
      for (const a of node.getAnimations()) a.cancel();
    }
    syncStageMetrics();
  }, [leftPhase, leftCollapsed, syncStageMetrics]);

  /* 右侧栏开关（含收起按钮 / 顶栏展开 / Pack 预设一键切换）：纯 GPU 滑入/滑出 + FLIP */
  const prevShowRightRef = useRef(showRightSidebar);
  useLayoutEffect(() => {
    const prev = prevShowRightRef.current;
    prevShowRightRef.current = showRightSidebar;
    if (visibleSidebarTabs.length === 0) {
      setRightClosing(null);
      return;
    }
    if (prev === showRightSidebar || activeWorkspace) return;

    const prevStageLefts = lastStageLeftsRef.current;

    if (showRightSidebar) {
      const ghostRect = rightGhostRef.current?.getBoundingClientRect();
      setRightClosing(null);

      playFlipHorizontal(
        stageRegionRef.current,
        '[data-flip-stage]',
        prevStageLefts,
        SIDEBAR_OPEN_MS,
        syncStageMetrics
      );

      if (!prefersReducedMotion() && rightSidebarElRef.current) {
        const el = rightSidebarElRef.current;
        const targetRect = el.getBoundingClientRect();
        const startX = ghostRect ? ghostRect.left - targetRect.left : targetRect.width || 420;
        for (const a of el.getAnimations()) a.cancel();
        el.animate(
          [
            { transform: `translate3d(${startX}px, 0, 0)`, opacity: 0.94 },
            { transform: 'translate3d(0, 0, 0)', opacity: 1 },
          ],
          { duration: SIDEBAR_OPEN_MS, easing: SIDEBAR_EASING }
        );
      }
    } else {
      playFlipHorizontal(
        stageRegionRef.current,
        '[data-flip-stage]',
        prevStageLefts,
        SIDEBAR_CLOSE_MS,
        syncStageMetrics
      );

      if (!prefersReducedMotion()) {
        setRightClosing({
          width: lastRightWidthRef.current,
          tabs: lastRightTabsRef.current,
          activeTabId: lastRightActiveIdRef.current,
        });
      }
    }
  }, [showRightSidebar, activeWorkspace, visibleSidebarTabs.length]);

  /* 右侧栏离场抽屉纯 GPU 滑出 */
  useLayoutEffect(() => {
    if (!rightClosing || !rightGhostRef.current) return;
    const el = rightGhostRef.current;
    const anim = el.animate(
      [
        { transform: 'translate3d(0, 0, 0)', opacity: 1 },
        { transform: `translate3d(${rightClosing.width}px, 0, 0)`, opacity: 0.35 },
      ],
      { duration: SIDEBAR_CLOSE_MS, easing: SIDEBAR_EASING, fill: 'forwards' }
    );
    anim.onfinish = () => {
      setRightClosing(null);
    };
    return () => {
      anim.cancel();
    };
  }, [rightClosing]);

  return (
    <div
      ref={shellRootRef}
      className="flex h-screen w-screen flex-col overflow-hidden"
      style={{
        backgroundColor: 'var(--bg-app)',
        color: 'var(--text-primary)',
      }}
    >
      <div className="relative flex flex-1 min-h-0 overflow-hidden">
        <PanelGroup direction="horizontal" className="h-full w-full">
          {/* 左栏：纯肖像标识 + 单行对齐项目/会话树 */}
          {!leftCollapsed && (
            <>
              <Panel
                id="left-nav"
                order={1}
                defaultSize={lastLeftPercentRef.current}
                minSize={13}
                maxSize={24}
                onResize={(size) => {
                  if (size >= 13) {
                    lastLeftPercentRef.current = size;
                  }
                }}
              >
                <div ref={leftSidebarElRef} className="h-full w-full overflow-hidden">
                  <LeftNav
                    collapsedProjects={leftCollapsedProjects}
                    animatedProjects={leftAnimatedProjects}
                    onToggleProject={handleToggleLeftProject}
                    scrollTopRef={leftNavScrollTopRef}
                  />
                </div>
              </Panel>
              <PanelResizeHandle className="eri-resize-handle" />
            </>
          )}

          {/* 右侧主体区域：顶栏 + 主舞台 + 按需出现的右侧面板 */}
          <Panel
            id="main-region"
            order={2}
            defaultSize={leftCollapsed ? 100 : 100 - lastLeftPercentRef.current}
            minSize={50}
          >
            <div className="flex h-full w-full flex-col overflow-hidden">
              <TopBar
                leftCollapsed={leftPhase === 'closed' || leftPhase === 'closing'}
                onToggleLeft={handleToggleLeft}
                availableSidebarCount={availablePackViews.size}
                visibleSidebarCount={visibleSidebarTabs.length}
                collapsedSidebarLabel={
                  visibleSidebarTabs.length === 1 ? visibleSidebarTabs[0].title : '侧栏'
                }
              />

              <div ref={stageRegionRef} className="relative flex-1 min-h-0 overflow-hidden">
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

                      {/* 0 个可见侧栏视图时右侧栏完全卸载 */}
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
                              ref={rightSidebarElRef}
                              className="flex h-full w-full flex-col overflow-hidden"
                              style={{ backgroundColor: 'var(--bg-panel)' }}
                              aria-label="侧栏视图"
                            >
                              {!mergeSingleFilesHeader && (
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
                                          className="eri-pressable eri-tab-item relative inline-flex h-full items-center px-0.5 text-[13px] shrink-0"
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
                                    <SidebarViewControls placement="sidebar" />
                                  </div>
                                </div>
                              )}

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
                          ref={copilotDrawerElRef}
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
                              className="eri-pressable inline-flex items-center gap-1 rounded-md px-2 py-1 text-[12px] hover:bg-[var(--bg-hover)]"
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

                {/* 右侧栏离场层（保留至重开 layoutEffect 读完实时坐标后再通过 setRightClosing(null) 移除） */}
                {rightClosing && visibleSidebarTabs.length > 0 && !activeWorkspace && (
                  <aside
                    ref={rightGhostRef}
                    aria-hidden="true"
                    inert
                    className="pointer-events-none absolute inset-y-0 right-0 z-30 flex flex-col overflow-hidden eri-hairline-l"
                    style={{
                      width: `${rightClosing.width}px`,
                      backgroundColor: 'var(--bg-panel)',
                    }}
                  >
                    {!(
                      rightClosing.tabs.length === 1 && rightClosing.tabs[0]?.id === 'files'
                    ) && (
                      <div
                        className="flex h-10 items-center justify-between gap-2 px-3.5 shrink-0 eri-hairline-b"
                        style={{ backgroundColor: 'var(--bg-panel)' }}
                      >
                        <div className="flex items-center gap-5 min-w-0 h-full">
                          {rightClosing.tabs.map((tab) => {
                            const isSelected = tab.id === rightClosing.activeTabId;
                            return (
                              <span
                                key={tab.id}
                                className="relative inline-flex h-full items-center px-0.5 text-[13px] shrink-0"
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
                              </span>
                            );
                          })}
                        </div>
                      </div>
                    )}
                  </aside>
                )}
              </div>
            </div>
          </Panel>
        </PanelGroup>

        {/* 左侧栏入场/离场覆盖层（inert 禁止键盘 Tab 误入；共享折叠与滚动状态，零重置） */}
        {leftOverlayWidth !== null && (leftPhase === 'opening' || leftPhase === 'closing') && (
          <div
            ref={leftOverlayRef}
            aria-hidden="true"
            inert
            className="pointer-events-none absolute inset-y-0 left-0 z-30 overflow-hidden eri-hairline-r"
            style={{
              width: `${leftOverlayWidth}px`,
              backgroundColor: 'var(--bg-app)',
            }}
          >
            <LeftNav
              collapsedProjects={leftCollapsedProjects}
              animatedProjects={leftAnimatedProjects}
              scrollTopRef={leftNavScrollTopRef}
              isOverlay
            />
          </div>
        )}
      </div>

      {toastMessage && (
        <div
          key={toastMessage}
          className="eri-toast-enter pointer-events-none fixed top-13 right-4 z-50 max-w-[320px] rounded-lg px-3.5 py-2 text-[13px]"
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
