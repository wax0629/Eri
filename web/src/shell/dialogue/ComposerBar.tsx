import {
  Fragment,
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type KeyboardEvent,
} from 'react';
import * as DropdownMenu from '@radix-ui/react-dropdown-menu';
import {
  ArrowUp,
  Check,
  ChevronDown,
  CornerDownLeft,
  CornerDownRight,
  Play,
  X,
} from 'lucide-react';
import { useWorkbench } from '../../types/eri';

export function ComposerBar({ isDocked = false }: { isDocked?: boolean }) {
  const {
    models,
    activeSession,
    setSessionModel,
    inboxPausedBySession,
    toggleSessionPause,
    isRunActive,
    isRunPaused,
    queuedSteers,
    cancelQueuedSteer,
    flushQueuedSteerNow,
    abortActiveRun,
    resumeActiveRun,
    sendUserMessage,
    packs,
    enabledPacks,
  } = useWorkbench();

  const [draft, setDraft] = useState('');
  const textareaRef = useRef<HTMLTextAreaElement | null>(null);

  const hasDraft = draft.trim().length > 0;

  /* 输入框轻量自动增高（约 100px 整框舒适高度起步，上限 180px；宽度变化时同步重算） */
  const syncTextareaHeight = useCallback(() => {
    const el = textareaRef.current;
    if (!el) return;
    el.style.height = 'auto';
    const nextHeight = Math.min(180, Math.max(54, el.scrollHeight));
    el.style.height = `${nextHeight}px`;
    el.style.overflowY = el.scrollHeight > 180 ? 'auto' : 'hidden';
  }, []);

  useLayoutEffect(() => {
    syncTextareaHeight();
  }, [draft, syncTextareaHeight]);

  useEffect(() => {
    const el = textareaRef.current;
    if (!el) return;
    const ro = new ResizeObserver(syncTextareaHeight);
    ro.observe(el);
    return () => ro.disconnect();
  }, [syncTextareaHeight]);

  const currentModel =
    models.find((m) => m.id === activeSession.modelId) ?? models[0];
  const isInboxPaused = Boolean(inboxPausedBySession[activeSession.id]);

  const packComposerNodes = packs
    .filter((p) => enabledPacks[p.id] && typeof p.renderComposerActions === 'function')
    .map((p) => ({
      packId: p.id,
      node: p.renderComposerActions!(),
    }));

  const handleDispatch = () => {
    if (!draft.trim()) return;
    if (isRunActive) {
      sendUserMessage(draft, 'steer');
      setDraft('');
      return;
    }

    sendUserMessage(draft, 'send');
    setDraft('');
  };

  const handleAbort = () => {
    abortActiveRun();
  };

  const handleKeyDown = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
      e.preventDefault();
      handleDispatch();
    } else if (e.key === 'Enter' && !e.shiftKey && !e.nativeEvent.isComposing) {
      e.preventDefault();
      handleDispatch();
    }
  };

  const showRunningPauseIcon = isRunActive && !hasDraft;
  const showResumePlayIcon = !isRunActive && isRunPaused && !hasDraft;
  const showCronPauseBanner = isInboxPaused;

  return (
    <div
      className={`shrink-0 overflow-y-auto ${
        isDocked ? 'px-4 pb-3.5 pt-1.5' : 'px-6 pb-4 pt-1.5'
      }`}
      style={{
        backgroundColor: 'var(--bg-canvas)',
        scrollbarGutter: 'stable',
      }}
    >
      <div
        data-flip-stage="true"
        className={
          isDocked ? 'w-full space-y-1.5' : 'mx-auto w-full max-w-[720px] space-y-1.5'
        }
      >
        {/* 运行中追加发送时，在输入框正上方悬浮展示待注入的 Steer 消息（限高独立滚动，保底输入框始终可见） */}
        {queuedSteers.length > 0 && (
          <div className="max-h-[124px] overflow-y-auto space-y-1.5 pr-0.5">
            {queuedSteers.map((steer) => (
              <div
                key={steer.id}
                className="eri-toast-enter flex items-center justify-between gap-2.5 rounded-xl px-3 py-1.5"
                style={{
                  backgroundColor: 'var(--bg-elevated)',
                  border: '1px solid var(--border-default)',
                  boxShadow: 'var(--shadow-composer-focus)',
                }}
                role="status"
              >
                <div className="flex min-w-0 flex-1 items-center gap-2">
                  <CornerDownRight
                    size={12.5}
                    className="shrink-0"
                    style={{ color: 'var(--accent-primary)' }}
                  />
                  <span
                    className="shrink-0 font-mono text-[11px] font-medium"
                    style={{ color: 'var(--accent-text)' }}
                  >
                    Steer
                  </span>
                  <span
                    className="min-w-0 truncate text-[12.5px]"
                    style={{ color: 'var(--text-primary)' }}
                    title={steer.content}
                  >
                    {steer.content}
                  </span>
                </div>

                <div className="flex shrink-0 items-center gap-0.5">
                  <button
                    type="button"
                    onClick={() => flushQueuedSteerNow(steer.id)}
                    className="eri-pressable-icon inline-flex h-5 w-5 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
                    style={{ color: 'var(--text-secondary)' }}
                    title="立即发出此 Steer 消息"
                    aria-label="立即发出此 Steer 消息"
                  >
                    <CornerDownLeft size={12.5} />
                  </button>
                  <button
                    type="button"
                    onClick={() => cancelQueuedSteer(steer.id)}
                    className="eri-pressable-icon inline-flex h-5 w-5 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
                    style={{ color: 'var(--text-muted)' }}
                    title="撤回此 Steer 消息"
                    aria-label="撤回此 Steer 消息"
                  >
                    <X size={12} />
                  </button>
                </div>
              </div>
            ))}
          </div>
        )}

        {/* 后台定时会话暂停提示行（仅在后台 Cron 暂停时显示，不打扰实时执行暂停） */}
        {showCronPauseBanner && (
          <div
            className="flex items-center justify-between gap-2 rounded-xl px-3.5 py-1.5 text-[12px]"
            style={{
              backgroundColor: 'var(--bg-code)',
              border: '1px solid var(--border-default)',
              color: 'var(--text-secondary)',
            }}
            role="status"
          >
            <span>会话已暂停，定时 Cron 与外部触发暂存于 WAL Inbox</span>
            <button
              type="button"
              onClick={() => toggleSessionPause(activeSession.id)}
              className="eri-pressable inline-flex shrink-0 items-center gap-1 rounded-md px-1.5 py-0.5 font-medium hover:bg-[var(--bg-hover)]"
              style={{ color: 'var(--text-primary)' }}
            >
              <Play size={11} />
              <span>恢复会话</span>
            </button>
          </div>
        )}

        {/* 紧凑单层建筑感输入框：文本左起点 (14px) 与底栏模型文字左起点 (6px + 8px = 14px) 精准对齐 */}
        <div
          className="eri-composer-shell rounded-2xl"
          style={{
            backgroundColor: 'var(--bg-input)',
            border: isRunActive
              ? '1px solid var(--accent-border)'
              : '1px solid var(--border-default)',
          }}
        >
          <textarea
            ref={textareaRef}
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
            onKeyDown={handleKeyDown}
            rows={2}
            placeholder={
              isRunActive
                ? '处理中 · 直接输入可追加悬浮 Steer 插话...'
                : isRunPaused
                  ? '已暂停 · 点右下角 ▶ 继续，或输入新指令...'
                  : '输入消息，或输入 / 调用 Skill...'
            }
            className="block max-h-[180px] min-h-[54px] w-full resize-none bg-transparent px-3.5 pt-3 pb-1 text-[14.5px] leading-[1.6] focus:outline-none"
            style={{ color: 'var(--text-primary)' }}
          />

          {/* 底部控制栏：左下模型与挂件（无独立暂停按钮），右下单一纯图标按钮（发送 ⇄ 运行中/停止） */}
          <div className="flex items-center justify-between gap-2 pl-1.5 pr-2.5 pb-2.5 pt-1">
            <div
              className="flex flex-wrap items-center gap-0.5 min-w-0"
              data-slot="composer"
            >
              <DropdownMenu.Root>
                <DropdownMenu.Trigger asChild>
                  <button
                    type="button"
                    className="eri-pressable inline-flex h-7 items-center gap-1 rounded-lg px-2 text-[12.5px] hover:bg-[var(--bg-hover)]"
                    style={{ color: 'var(--text-secondary)' }}
                  >
                    <span>{currentModel.label}</span>
                    <ChevronDown
                      size={12}
                      className="eri-chevron eri-chevron-flip"
                      style={{ color: 'var(--text-muted)' }}
                    />
                  </button>
                </DropdownMenu.Trigger>

                <DropdownMenu.Portal>
                  <DropdownMenu.Content
                    align="start"
                    side="top"
                    sideOffset={6}
                    className="eri-popover-surface w-[268px] p-1.5 focus:outline-none"
                  >
                    <div
                      className="px-2.5 py-1.5 text-[11.5px] eri-hairline-b"
                      style={{ color: 'var(--text-muted)' }}
                    >
                      中途切换模型自动执行无损 TransformMessages 归一化
                    </div>

                    <div className="py-1 space-y-0.5">
                      {models.map((m) => {
                        const selected = m.id === currentModel.id;
                        return (
                          <DropdownMenu.Item
                            key={m.id}
                            onSelect={() => setSessionModel(activeSession.id, m.id)}
                            className="flex cursor-pointer items-center justify-between gap-2 rounded-md px-2.5 py-1.5 text-[13px] outline-none transition-colors hover:bg-[var(--bg-hover)] focus:bg-[var(--bg-hover)]"
                            style={{
                              backgroundColor: selected ? 'var(--bg-active)' : undefined,
                            }}
                          >
                            <div>
                              <div
                                className="font-medium"
                                style={{ color: 'var(--text-primary)' }}
                              >
                                {m.label}
                              </div>
                              <div
                                className="text-[11px] tabular-nums"
                                style={{ color: 'var(--text-muted)' }}
                              >
                                {m.wireProtocol} · {m.contextWindow}
                              </div>
                            </div>

                            {selected && (
                              <Check
                                size={13.5}
                                className="shrink-0"
                                style={{ color: 'var(--accent-text)' }}
                              />
                            )}
                          </DropdownMenu.Item>
                        );
                      })}
                    </div>
                  </DropdownMenu.Content>
                </DropdownMenu.Portal>
              </DropdownMenu.Root>

              {packComposerNodes.map((item) => (
                <Fragment key={item.packId}>{item.node}</Fragment>
              ))}
            </div>

            {/* 右下角唯一纯图标按钮（全程零文字）：发送 ↑ ⇄ 运行中/暂停 ■ ⇄ 已暂停/继续 ▶ */}
            <div className="flex items-center shrink-0">
              {showRunningPauseIcon ? (
                <button
                  type="button"
                  onClick={handleAbort}
                  className="eri-pressable-icon eri-capsule-neutral relative inline-flex h-7 w-7 items-center justify-center rounded-full"
                  title="正在处理 · 点击暂停"
                  aria-label="暂停当前处理"
                >
                  <svg
                    viewBox="0 0 28 28"
                    className="eri-run-ring pointer-events-none absolute inset-0 h-full w-full"
                    aria-hidden="true"
                  >
                    <circle
                      cx="14"
                      cy="14"
                      r="12.5"
                      fill="none"
                      stroke="var(--border-default)"
                      strokeWidth="1.5"
                    />
                    <path
                      d="M 14 1.5 A 12.5 12.5 0 0 1 26.5 14"
                      fill="none"
                      stroke="var(--text-primary)"
                      strokeWidth="1.5"
                      strokeLinecap="round"
                    />
                  </svg>
                  <span
                    className="h-[8px] w-[8px] rounded-[2px]"
                    style={{ backgroundColor: 'var(--text-primary)' }}
                  />
                </button>
              ) : showResumePlayIcon ? (
                <button
                  type="button"
                  onClick={resumeActiveRun}
                  className="eri-btn-primary inline-flex h-7 w-7 items-center justify-center rounded-full pl-[1.5px]"
                  title="已暂停 · 点击继续"
                  aria-label="继续执行"
                >
                  <Play size={12.5} fill="currentColor" />
                </button>
              ) : (
                <button
                  type="button"
                  onClick={handleDispatch}
                  disabled={!hasDraft}
                  className="eri-btn-primary inline-flex h-7 w-7 items-center justify-center rounded-full"
                  title={isRunActive ? '发送 Steer 插话' : '发送消息'}
                  aria-label={isRunActive ? '发送 Steer 插话' : '发送消息'}
                >
                  <ArrowUp size={14.5} strokeWidth={2.2} />
                </button>
              )}
            </div>
          </div>
        </div>
      </div>
    </div>
  );
}
