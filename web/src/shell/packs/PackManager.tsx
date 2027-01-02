import { useMemo } from 'react';
import * as Popover from '@radix-ui/react-popover';
import {
  ArrowLeft,
  ArrowRight,
  Eye,
  EyeOff,
  PanelRightClose,
  PanelRightOpen,
  SlidersHorizontal,
} from 'lucide-react';
import { useWorkbench } from '../../types/eri';

const CANONICAL_VIEW_TITLES: Record<string, string> = {
  files: 'Files',
};

export function SidebarViewControls({
  placement,
}: {
  placement?: 'topbar' | 'sidebar';
} = {}) {
  const {
    enabledPacks,
    sidebarPrefs,
    setSidebarViewVisible,
    moveSidebarView,
    rightSidebarCollapsed,
    setRightSidebarCollapsed,
  } = useWorkbench();

  const orderedPrefs = useMemo(
    () => [...sidebarPrefs].sort((a, b) => a.order - b.order),
    [sidebarPrefs]
  );

  const activePackPrefs = useMemo(
    () => orderedPrefs.filter((p) => enabledPacks[p.packId]),
    [orderedPrefs, enabledPacks]
  );

  const visibleActiveCount = useMemo(
    () => activePackPrefs.filter((p) => p.visible).length,
    [activePackPrefs]
  );

  const renderedInTopBar =
    placement !== undefined
      ? placement === 'topbar'
      : activePackPrefs.length > 0 && (visibleActiveCount === 0 || rightSidebarCollapsed);

  const handleShowAll = () => {
    for (const pref of activePackPrefs) {
      if (!pref.visible) {
        setSidebarViewVisible(pref.viewId, true);
      }
    }
    setRightSidebarCollapsed(false);
  };

  if (activePackPrefs.length <= 1) {
    if (renderedInTopBar) {
      const onlyPref = activePackPrefs[0];
      const title = onlyPref ? (CANONICAL_VIEW_TITLES[onlyPref.viewId] ?? onlyPref.title) : '侧栏';
      return (
        <button
          type="button"
          onClick={handleShowAll}
          className="eri-pressable inline-flex h-7 items-center gap-1.5 rounded-md px-2.5 text-[12.5px] hover:bg-[var(--bg-hover)]"
          style={{ color: 'var(--text-secondary)' }}
          title={`展开 ${title}`}
        >
          <PanelRightOpen size={14} />
          <span className="leading-none">{title}</span>
        </button>
      );
    }

    return (
      <button
        type="button"
        onClick={() => setRightSidebarCollapsed(true)}
        className="eri-pressable-icon inline-flex h-7 w-7 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
        style={{ color: 'var(--text-muted)' }}
        title="收起右侧面板"
        aria-label="收起右侧面板"
      >
        <PanelRightClose size={14} />
      </button>
    );
  }

  return (
    <div className="inline-flex items-center gap-0.5">
      <Popover.Root>
        <Popover.Trigger asChild>
          {renderedInTopBar ? (
            <button
              type="button"
              className="eri-pressable inline-flex h-7 items-center gap-1.5 rounded-md px-2.5 text-[12.5px] hover:bg-[var(--bg-hover)]"
              style={{ color: 'var(--text-secondary)' }}
              title="Views 显示与排序"
            >
              <EyeOff size={14} />
              <span className="leading-none">Views</span>
            </button>
          ) : (
            <button
              type="button"
              className="eri-pressable-icon inline-flex h-7 w-7 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
              style={{ color: 'var(--text-muted)' }}
              title="Views 显示与排序"
              aria-label="Views 显示与排序"
            >
              <SlidersHorizontal size={14} />
            </button>
          )}
        </Popover.Trigger>

        <Popover.Portal>
          <Popover.Content
            align="end"
            sideOffset={8}
            collisionPadding={14}
            className="eri-popover-surface w-[280px] max-w-[90vw] focus:outline-none"
          >
            <div className="flex items-center justify-between px-3.5 py-2.5 eri-hairline-b">
              <span
                className="text-[13px] font-medium"
                style={{ color: 'var(--text-primary)' }}
              >
                Views 显示与排序
              </span>

              {visibleActiveCount < activePackPrefs.length && (
                <button
                  type="button"
                  onClick={handleShowAll}
                  className="eri-text-action-accent text-[12px]"
                >
                  全部显示
                </button>
              )}
            </div>

            <div className="divide-y" style={{ borderColor: 'var(--border-subtle)' }}>
              {orderedPrefs.map((pref, idx) => {
                const packActive = Boolean(enabledPacks[pref.packId]);
                const isFirst = idx === 0;
                const isLast = idx === orderedPrefs.length - 1;
                const viewTitle = CANONICAL_VIEW_TITLES[pref.viewId] ?? pref.title;

                return (
                  <div
                    key={pref.viewId}
                    className="flex items-center justify-between gap-2 px-3.5 py-2"
                    style={{ opacity: packActive ? 1 : 0.5 }}
                  >
                    <div className="flex items-center gap-2 min-w-0">
                      <span
                        className="text-[13px] truncate"
                        style={{
                          color:
                            pref.visible && packActive
                              ? 'var(--text-primary)'
                              : 'var(--text-muted)',
                        }}
                      >
                        {viewTitle}
                      </span>
                      {!packActive && (
                        <span className="text-[11px]" style={{ color: 'var(--text-muted)' }}>
                          Pack 已关
                        </span>
                      )}
                    </div>

                    <div className="flex items-center gap-0.5 shrink-0">
                      <button
                        type="button"
                        disabled={isFirst}
                        onClick={() => moveSidebarView(pref.viewId, 'left')}
                        className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded hover:bg-[var(--bg-hover)]"
                        style={{ color: 'var(--text-secondary)' }}
                        title={`将 ${viewTitle} 左移`}
                        aria-label={`将 ${viewTitle} 左移`}
                      >
                        <ArrowLeft size={12} />
                      </button>

                      <button
                        type="button"
                        disabled={isLast}
                        onClick={() => moveSidebarView(pref.viewId, 'right')}
                        className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded hover:bg-[var(--bg-hover)]"
                        style={{ color: 'var(--text-secondary)' }}
                        title={`将 ${viewTitle} 右移`}
                        aria-label={`将 ${viewTitle} 右移`}
                      >
                        <ArrowRight size={12} />
                      </button>

                      <button
                        type="button"
                        onClick={() => setSidebarViewVisible(pref.viewId, !pref.visible)}
                        className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded hover:bg-[var(--bg-hover)]"
                        style={{
                          color: pref.visible ? 'var(--text-primary)' : 'var(--text-muted)',
                        }}
                        title={pref.visible ? `隐藏 ${viewTitle}` : `显示 ${viewTitle}`}
                        aria-label={pref.visible ? `隐藏 ${viewTitle}` : `显示 ${viewTitle}`}
                      >
                        {pref.visible ? <Eye size={14} /> : <EyeOff size={14} />}
                      </button>
                    </div>
                  </div>
                );
              })}
            </div>

            <div
              className="px-3.5 py-2.5 eri-hairline-t text-[11.5px] leading-relaxed"
              style={{ color: 'var(--text-muted)' }}
            >
              隐藏 View 不会关闭所属 Pack，后台能力保持运行。
            </div>
          </Popover.Content>
        </Popover.Portal>
      </Popover.Root>

      {!renderedInTopBar && (
        <button
          type="button"
          onClick={() => setRightSidebarCollapsed(true)}
          className="eri-pressable-icon inline-flex h-7 w-7 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
          style={{ color: 'var(--text-muted)' }}
          title="收起右侧面板"
          aria-label="收起右侧面板"
        >
          <PanelRightClose size={14} />
        </button>
      )}
    </div>
  );
}
