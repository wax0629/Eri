import { Fragment, useState, type KeyboardEvent } from 'react';
import * as DropdownMenu from '@radix-ui/react-dropdown-menu';
import {
  ArrowUp,
  Check,
  ChevronDown,
  Pause,
  Play,
  Square,
} from 'lucide-react';
import { useWorkbench } from '../../types/eri';

export function ComposerBar({ isDocked = false }: { isDocked?: boolean }) {
  const {
    models,
    activeSession,
    setSessionModel,
    toggleSessionPause,
    isRunActive,
    abortActiveRun,
    sendUserMessage,
    packs,
    enabledPacks,
  } = useWorkbench();

  const [draft, setDraft] = useState('');

  const currentModel =
    models.find((m) => m.id === activeSession.modelId) ?? models[0];
  const isPaused = activeSession.status === 'paused';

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

  return (
    <div
      className={`shrink-0 overflow-y-auto ${
        isDocked ? 'px-4 pb-4 pt-2' : 'px-6 pb-5 pt-2'
      }`}
      style={{
        backgroundColor: 'var(--bg-canvas)',
        scrollbarGutter: 'stable',
      }}
    >
      <div
        className={
          isDocked ? 'w-full space-y-2' : 'mx-auto w-full max-w-[720px] space-y-2'
        }
      >
        {/* 会话暂停提示行 */}
        {isPaused && (
          <div
            className="flex items-center justify-between gap-2 rounded-xl px-4 py-2 text-[12.5px]"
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
              className="inline-flex shrink-0 items-center gap-1 font-medium hover:underline"
              style={{ color: 'var(--text-primary)' }}
            >
              <Play size={11.5} />
              <span>恢复会话</span>
            </button>
          </div>
        )}

        {/* 单层建筑感冷冽输入框：文本框左文字边 (px-4 = 16px) 与底栏按钮文字左边缘 (px-2 + px-2 = 16px) 精准对齐 */}
        <div
          className="rounded-2xl transition-colors"
          style={{
            backgroundColor: 'var(--bg-input)',
            border: isRunActive
              ? '1px solid var(--accent-border)'
              : '1px solid var(--border-default)',
            boxShadow: '0 1px 3px rgba(15, 23, 42, 0.035)',
          }}
        >
          <textarea
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
            onKeyDown={handleKeyDown}
            rows={2}
            placeholder={
              isRunActive
                ? 'Run 运行中 · 输入 Steer 插话引导，将在下一步安全注入 Layer-4 动态尾部...'
                : '输入消息，或输入 / 调用 Skill...'
            }
            className="block w-full resize-none bg-transparent px-4 pt-3.5 pb-1.5 text-[14.5px] leading-[1.65] focus:outline-none"
            style={{ color: 'var(--text-primary)' }}
          />

          {/* 底部控制栏：左侧 pl-2(8px) + 首个按钮 px-2(8px) = 16px；右下 pr-3 pb-2.5 + rounded-xl 同心对称 */}
          <div className="flex flex-wrap items-center justify-between gap-2 pl-2 pr-3 pb-2.5 pt-1">
            <div
              className="flex flex-wrap items-center gap-0.5 min-w-0"
              data-slot="composer"
            >
              <DropdownMenu.Root>
                <DropdownMenu.Trigger asChild>
                  <button
                    type="button"
                    className="inline-flex items-center gap-1 rounded-lg px-2 py-1 text-[12.5px] transition-colors hover:bg-[var(--bg-hover)]"
                    style={{ color: 'var(--text-secondary)' }}
                  >
                    <span>{currentModel.label}</span>
                    <ChevronDown size={12} style={{ color: 'var(--text-muted)' }} />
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

              <button
                type="button"
                onClick={() => toggleSessionPause(activeSession.id)}
                className="inline-flex items-center gap-1 rounded-lg px-2 py-1 text-[12.5px] transition-colors hover:bg-[var(--bg-hover)]"
                style={{
                  color: isPaused
                    ? 'var(--status-warning-text)'
                    : 'var(--text-muted)',
                }}
                title={isPaused ? '恢复消费队列触发' : '暂停会话后台触发'}
              >
                {isPaused ? <Play size={11.5} /> : <Pause size={11.5} />}
                <span>{isPaused ? '恢复' : '暂停'}</span>
              </button>

              {packComposerNodes.map((item) => (
                <Fragment key={item.packId}>{item.node}</Fragment>
              ))}
            </div>

            {/* 右侧：同心圆角主操作按钮（运行态切换为 Abort + Steer 插话） */}
            <div className="flex items-center gap-2 shrink-0">
              {isRunActive ? (
                <div className="flex items-center gap-1.5">
                  <button
                    type="button"
                    onClick={handleAbort}
                    className="inline-flex items-center gap-1 rounded-xl px-2.5 py-1.5 text-[12.5px] font-medium transition-colors"
                    style={{
                      backgroundColor: 'var(--status-danger-bg)',
                      color: 'var(--status-danger-text)',
                    }}
                  >
                    <Square size={10.5} fill="currentColor" />
                    <span>停止</span>
                  </button>

                  <button
                    type="button"
                    onClick={handleDispatch}
                    disabled={!draft.trim()}
                    className="eri-btn-primary inline-flex items-center gap-1 rounded-xl px-3.5 py-1.5 text-[12.5px] font-medium"
                  >
                    <span>Steer 插话</span>
                  </button>
                </div>
              ) : (
                <button
                  type="button"
                  onClick={handleDispatch}
                  disabled={!draft.trim()}
                  className="eri-btn-primary inline-flex items-center gap-1 rounded-xl px-3.5 py-1.5 text-[13px] font-medium"
                >
                  <span>发送</span>
                  <ArrowUp size={13.5} />
                </button>
              )}
            </div>
          </div>
        </div>
      </div>
    </div>
  );
}
