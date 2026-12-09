import { useMemo } from 'react';
import * as Popover from '@radix-ui/react-popover';
import * as Switch from '@radix-ui/react-switch';
import {
  ArrowLeft,
  ArrowRight,
  Blocks,
  Eye,
  EyeOff,
  PanelRightClose,
  SlidersHorizontal,
} from 'lucide-react';
import { useWorkbench, type PackId } from '../../types/eri';

const CANONICAL_PACK_TITLES: Record<PackId, string> = {
  coding: 'Coding Pack',
  inspector: 'Inspector Pack',
  automation: 'Automation Pack',
};

const CANONICAL_VIEW_TITLES: Record<string, string> = {
  files: 'Files',
  trace: 'Trace',
  context: 'Context',
  inbox: 'Inbox',
};

export function PackManagerPopover() {
  const {
    theme,
    packs,
    enabledPacks,
    togglePack,
    applyPackPreset,
    openSettings,
  } = useWorkbench();

  const currentPreset = useMemo(() => {
    const c = enabledPacks.coding;
    const i = enabledPacks.inspector;
    const a = enabledPacks.automation;
    if (!c && !i && !a) return 'minimal_core';
    if (c && i && a) return 'developer_workbench';
    return null;
  }, [enabledPacks]);

  return (
    <Popover.Root>
      <Popover.Trigger asChild>
        <button
          type="button"
          className="inline-flex h-7 items-center gap-1.5 rounded-md px-2.5 text-[13px] transition-colors hover:bg-[var(--bg-hover)]"
          style={{ color: 'var(--text-secondary)' }}
          aria-label="扩展 Packs 管理"
        >
          <Blocks size={14} />
          <span>扩展 Packs</span>
        </button>
      </Popover.Trigger>

      <Popover.Portal>
        <Popover.Content
          align="end"
          sideOffset={8}
          collisionPadding={14}
          className="eri-popover-surface w-[364px] max-w-[92vw] max-h-[82vh] overflow-y-auto focus:outline-none"
        >
          {/* 标题与场景预设 */}
          <div className="px-4 pt-3.5 pb-3 eri-hairline-b space-y-3">
            <div>
              <div
                className="text-[13.5px] font-medium"
                style={{ color: 'var(--text-primary)' }}
              >
                扩展 Packs
              </div>
              <p
                className="mt-0.5 text-[12px]"
                style={{ color: 'var(--text-muted)' }}
              >
                各 Pack 独立自包含（零跨包依赖），关闭后对应 Slot 一并收起。
              </p>
            </div>

            <div
              className="grid grid-cols-2 gap-1 rounded-lg p-1"
              style={{ backgroundColor: 'var(--bg-subtle)' }}
            >
              <button
                type="button"
                onClick={() => applyPackPreset('minimal_core')}
                className="rounded-md px-2.5 py-1.5 text-[12.5px] font-medium transition-all"
                style={{
                  backgroundColor:
                    currentPreset === 'minimal_core' ? 'var(--bg-elevated)' : 'transparent',
                  color:
                    currentPreset === 'minimal_core'
                      ? 'var(--text-primary)'
                      : 'var(--text-secondary)',
                  boxShadow:
                    currentPreset === 'minimal_core'
                      ? '0 1px 2px rgba(15, 23, 42, 0.06)'
                      : undefined,
                }}
              >
                极简 Core 纯对话
              </button>

              <button
                type="button"
                onClick={() => applyPackPreset('developer_workbench')}
                className="rounded-md px-2.5 py-1.5 text-[12.5px] font-medium transition-all"
                style={{
                  backgroundColor:
                    currentPreset === 'developer_workbench'
                      ? 'var(--bg-elevated)'
                      : 'transparent',
                  color:
                    currentPreset === 'developer_workbench'
                      ? 'var(--text-primary)'
                      : 'var(--text-secondary)',
                  boxShadow:
                    currentPreset === 'developer_workbench'
                      ? '0 1px 2px rgba(15, 23, 42, 0.06)'
                      : undefined,
                }}
              >
                研发工作台
              </button>
            </div>
          </div>

          {/* 扁平分隔的独立 Pack 列表（零嵌套卡片） */}
          <div className="divide-y" style={{ borderColor: 'var(--border-subtle)' }}>
            {packs.map((pack) => {
              const isEnabled = Boolean(enabledPacks[pack.id]);
              const displayTitle = CANONICAL_PACK_TITLES[pack.id] ?? pack.name;

              return (
                <div
                  key={pack.id}
                  className="flex items-start justify-between gap-3.5 px-4 py-3"
                >
                  <div className="min-w-0 space-y-0.5">
                    <div className="flex items-center gap-2">
                      <span
                        className="text-[13.5px] font-medium"
                        style={{
                          color: isEnabled ? 'var(--text-primary)' : 'var(--text-secondary)',
                        }}
                      >
                        {displayTitle}
                      </span>
                      {isEnabled && pack.id === 'automation' && (
                        <button
                          type="button"
                          onClick={() => openSettings('automation-timers')}
                          className="text-[11.5px] transition-colors hover:underline"
                          style={{ color: 'var(--accent-text)' }}
                        >
                          设置
                        </button>
                      )}
                    </div>
                    <p
                      className="text-[12px] leading-relaxed"
                      style={{ color: 'var(--text-muted)' }}
                    >
                      {pack.tagline}
                    </p>
                  </div>

                  <Switch.Root
                    checked={isEnabled}
                    onCheckedChange={(checked) => togglePack(pack.id, checked)}
                    aria-label={`切换 ${displayTitle}`}
                    className="relative mt-0.5 h-5 w-9 shrink-0 rounded-full transition-colors"
                    style={{
                      backgroundColor: isEnabled
                        ? 'var(--btn-primary-bg)'
                        : 'var(--bg-subtle)',
                      border: `1px solid ${
                        isEnabled ? 'var(--btn-primary-bg)' : 'var(--border-default)'
                      }`,
                    }}
                  >
                    <Switch.Thumb
                      className="block h-3.5 w-3.5 rounded-full transition-transform"
                      style={{
                        backgroundColor: isEnabled
                          ? 'var(--btn-primary-text)'
                          : theme === 'dark'
                          ? 'var(--text-secondary)'
                          : '#FFFFFF',
                        boxShadow: '0 1px 2px rgba(15, 23, 42, 0.2)',
                        transform: isEnabled ? 'translateX(17px)' : 'translateX(2px)',
                      }}
                    />
                  </Switch.Root>
                </div>
              );
            })}
          </div>
        </Popover.Content>
      </Popover.Portal>
    </Popover.Root>
  );
}

export function SidebarViewControls() {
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
    activePackPrefs.length > 0 && (visibleActiveCount === 0 || rightSidebarCollapsed);

  const handleShowAll = () => {
    for (const pref of orderedPrefs) {
      if (!pref.visible) {
        setSidebarViewVisible(pref.viewId, true);
      }
    }
    setRightSidebarCollapsed(false);
  };

  return (
    <div className="inline-flex items-center gap-0.5">
      <Popover.Root>
        <Popover.Trigger asChild>
          {renderedInTopBar ? (
            <button
              type="button"
              className="inline-flex h-7 items-center gap-1.5 rounded-md px-2.5 text-[12.5px] transition-colors hover:bg-[var(--bg-hover)]"
              style={{ color: 'var(--text-secondary)' }}
              title="Views 显示与排序"
            >
              <EyeOff size={13.5} />
              <span>Views</span>
            </button>
          ) : (
            <button
              type="button"
              className="inline-flex h-7 w-7 items-center justify-center rounded-md transition-colors hover:bg-[var(--bg-hover)]"
              style={{ color: 'var(--text-muted)' }}
              title="Views 显示与排序"
              aria-label="Views 显示与排序"
            >
              <SlidersHorizontal size={13.5} />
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
                  className="text-[12px] transition-colors hover:underline"
                  style={{ color: 'var(--accent-text)' }}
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
                        <span
                          className="text-[11px]"
                          style={{ color: 'var(--text-muted)' }}
                        >
                          Pack 已关
                        </span>
                      )}
                    </div>

                    <div className="flex items-center gap-0.5 shrink-0">
                      <button
                        type="button"
                        disabled={isFirst}
                        onClick={() => moveSidebarView(pref.viewId, 'left')}
                        className="inline-flex h-6 w-6 items-center justify-center rounded transition-colors hover:bg-[var(--bg-hover)]"
                        style={{ color: 'var(--text-secondary)' }}
                        title={`将 ${viewTitle} 左移`}
                        aria-label={`将 ${viewTitle} 左移`}
                      >
                        <ArrowLeft size={12.5} />
                      </button>

                      <button
                        type="button"
                        disabled={isLast}
                        onClick={() => moveSidebarView(pref.viewId, 'right')}
                        className="inline-flex h-6 w-6 items-center justify-center rounded transition-colors hover:bg-[var(--bg-hover)]"
                        style={{ color: 'var(--text-secondary)' }}
                        title={`将 ${viewTitle} 右移`}
                        aria-label={`将 ${viewTitle} 右移`}
                      >
                        <ArrowRight size={12.5} />
                      </button>

                      <button
                        type="button"
                        onClick={() => setSidebarViewVisible(pref.viewId, !pref.visible)}
                        className="inline-flex h-6 w-6 items-center justify-center rounded transition-colors hover:bg-[var(--bg-hover)]"
                        style={{
                          color: pref.visible ? 'var(--text-primary)' : 'var(--text-muted)',
                        }}
                        title={pref.visible ? `隐藏 ${viewTitle}` : `显示 ${viewTitle}`}
                        aria-label={pref.visible ? `隐藏 ${viewTitle}` : `显示 ${viewTitle}`}
                      >
                        {pref.visible ? <Eye size={13} /> : <EyeOff size={13} />}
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
          className="inline-flex h-7 w-7 items-center justify-center rounded-md transition-colors hover:bg-[var(--bg-hover)]"
          style={{ color: 'var(--text-muted)' }}
          title="收起右侧面板"
          aria-label="收起右侧面板"
        >
          <PanelRightClose size={13.5} />
        </button>
      )}
    </div>
  );
}
