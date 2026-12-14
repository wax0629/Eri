import {
  Fragment,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent,
} from 'react';
import * as DropdownMenu from '@radix-ui/react-dropdown-menu';
import {
  ArrowUp,
  Brain,
  Check,
  ChevronDown,
  CornerDownLeft,
  CornerDownRight,
  Play,
  SlidersHorizontal,
  Star,
  X,
} from 'lucide-react';
import { useWorkbench, type QueuedSteer } from '../../types/eri';
import { formatContextWindow, formatWireAPI } from '../workbench/adapters';
import {
  clampThinkingLevel,
  findModelThinkingCapability,
  getAvailableThinkingLevels,
  getThinkingLevelLabel,
  hasSelectableThinkingLevels,
} from '../workbench/thinking';

export function ComposerBar({ isDocked = false }: { isDocked?: boolean }) {
  const {
    models,
    groupedModels,
    activeSession,
    setSessionModel,
    setSessionThinkingLevel,
    inboxPausedBySession,
    toggleSessionPause,
    isRunActive,
    queuedSteers,
    cancelQueuedSteer,
    flushQueuedSteerNow,
    abortActiveRun,
    sendUserMessage,
    openSettings,
    packs,
    enabledPacks,
  } = useWorkbench();

  const [draftsBySession, setDraftsBySession] = useState<Record<string, string>>({});
  const [submitting, setSubmitting] = useState(false);
  const textareaRef = useRef<HTMLTextAreaElement | null>(null);

  const draftKey = activeSession.id || '__draft__';
  const activeDraftKeyRef = useRef(draftKey);
  activeDraftKeyRef.current = draftKey;

  const draft = draftsBySession[draftKey] ?? '';
  const hasDraft = draft.trim().length > 0;

  const updateDraftFor = useCallback((key: string, updater: (prev: string) => string) => {
    setDraftsBySession((prevMap) => {
      const nextValue = updater(prevMap[key] ?? '');
      if (!nextValue) {
        if (!(key in prevMap)) return prevMap;
        const copy = { ...prevMap };
        delete copy[key];
        return copy;
      }
      if (prevMap[key] === nextValue) return prevMap;
      return { ...prevMap, [key]: nextValue };
    });
  }, []);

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
    if (!el || typeof ResizeObserver === 'undefined') return;
    const ro = new ResizeObserver(syncTextareaHeight);
    ro.observe(el);
    return () => ro.disconnect();
  }, [syncTextareaHeight]);

  const currentModelId = activeSession.modelId || models[0]?.id || '';
  const currentModelLabel = useMemo(() => {
    const match = models.find((m) => m.id === currentModelId);
    if (match) return match.label;
    if (currentModelId) return currentModelId;
    return '未配置模型';
  }, [models, currentModelId]);

  const currentModelCapability = useMemo(
    () => findModelThinkingCapability(currentModelId, groupedModels, models),
    [currentModelId, groupedModels, models]
  );
  const availableThinkingLevels = useMemo(
    () => getAvailableThinkingLevels(currentModelCapability),
    [currentModelCapability]
  );
  const showThinkingSwitcher = hasSelectableThinkingLevels(currentModelCapability);
  const explicitThinkingLevel = activeSession.thinkingLevel || '';
  const defaultEffectiveThinking = useMemo(
    () => clampThinkingLevel(currentModelCapability, ''),
    [currentModelCapability]
  );
  const effectiveThinkingLevel = useMemo(
    () => clampThinkingLevel(currentModelCapability, explicitThinkingLevel),
    [currentModelCapability, explicitThinkingLevel]
  );
  const isDefaultThinkingSelected = explicitThinkingLevel === '';
  const thinkingTriggerLabel = getThinkingLevelLabel(effectiveThinkingLevel);
  const thinkingAriaLabel = isDefaultThinkingSelected
    ? `思考强度：默认（${thinkingTriggerLabel}）`
    : `思考强度：${thinkingTriggerLabel}`;

  const isInboxPaused = Boolean(activeSession.id && inboxPausedBySession[activeSession.id]);

  const packComposerNodes = packs
    .filter((p) => enabledPacks[p.id] && typeof p.renderComposerActions === 'function')
    .map((p) => ({
      packId: p.id,
      node: p.renderComposerActions!(),
    }));

  const handleDispatch = async () => {
    const text = draft;
    if (!text.trim() || submitting) return;
    const originSessionId = activeSession.id;
    const originKey = draftKey;
    const mode = isRunActive ? 'steer' : 'send';
    setSubmitting(true);
    updateDraftFor(originKey, () => '');
    try {
      const ok = await sendUserMessage(text, mode);
      if (ok === false) {
        // Bind restoration to the originating session so switching sessions mid-flight
        // never pollutes another session's draft.
        const targetKey = originSessionId ? originKey : activeDraftKeyRef.current;
        updateDraftFor(targetKey, (prev) => (prev ? `${text}\n${prev}` : text));
      }
    } finally {
      setSubmitting(false);
    }
  };

  const handleCancelSteer = async (steer: QueuedSteer) => {
    const targetKey = steer.sessionId || draftKey;
    const restored = await cancelQueuedSteer(steer.id);
    if (typeof restored === 'string' && restored.trim()) {
      updateDraftFor(targetKey, (prev) => (prev.trim() ? `${restored}\n${prev}` : restored));
      if (activeDraftKeyRef.current === targetKey && typeof requestAnimationFrame === 'function') {
        requestAnimationFrame(() => textareaRef.current?.focus());
      }
    }
  };

  const handleExpediteSteer = async (steer: QueuedSteer) => {
    await flushQueuedSteerNow(steer.id);
  };

  const handleAbort = () => {
    void abortActiveRun();
  };

  const handleKeyDown = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
      e.preventDefault();
      void handleDispatch();
    } else if (e.key === 'Enter' && !e.shiftKey && !e.nativeEvent.isComposing) {
      e.preventDefault();
      void handleDispatch();
    }
  };

  const showAbortButton = isRunActive && !hasDraft;
  const showCronPauseBanner = isInboxPaused;

  const favorites = groupedModels?.favorites ?? [];
  const providerGroups = (groupedModels?.providers ?? []).filter(
    (g) => (g.models?.length ?? 0) > 0
  );
  const hasGroupedCatalog = favorites.length > 0 || providerGroups.length > 0;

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
        {/* 运行中追加发送时，在输入框正上方悬浮展示真实待并入 Steer（绑定真实 event_id） */}
        {queuedSteers.length > 0 && (
          <div className="max-h-[124px] overflow-y-auto space-y-1.5 pr-0.5">
            {queuedSteers.map((steer) => {
              const isBusy =
                steer.status === 'expediting' || steer.status === 'canceling';
              return (
                <div
                  key={steer.id}
                  data-steer-event-id={steer.id}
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
                      size={14}
                      className="shrink-0"
                      style={{ color: 'var(--accent-primary)' }}
                    />
                    <span
                      className="shrink-0 font-mono text-[11px] font-medium"
                      style={{ color: 'var(--accent-text)' }}
                    >
                      {steer.status === 'expediting' ? '切入中' : 'Steer'}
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
                      disabled={isBusy}
                      onClick={() => void handleExpediteSteer(steer)}
                      className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
                      style={{ color: 'var(--text-secondary)' }}
                      title="立即打断当前步骤并切入执行此 Steer"
                      aria-label="立即打断并切入执行此 Steer"
                    >
                      <CornerDownLeft size={14} />
                    </button>
                    <button
                      type="button"
                      disabled={isBusy}
                      onClick={() => void handleCancelSteer(steer)}
                      className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
                      style={{ color: 'var(--text-muted)' }}
                      title="撤回此 Steer 并回填至输入框"
                      aria-label="撤回此 Steer 并回填至输入框"
                    >
                      <X size={14} />
                    </button>
                  </div>
                </div>
              );
            })}
          </div>
        )}

        {/* 后台队列暂停提示行（对接真实 POST /api/sessions/{id}/pause & resume） */}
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
            <span>会话队列已暂停，新消息与定时任务将暂缓执行</span>
            <button
              type="button"
              onClick={() => void toggleSessionPause(activeSession.id)}
              className="eri-pressable inline-flex shrink-0 items-center gap-1 rounded-md px-1.5 py-0.5 font-medium hover:bg-[var(--bg-hover)]"
              style={{ color: 'var(--text-primary)' }}
            >
              <Play size={11} />
              <span>恢复队列</span>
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
            onChange={(e) => updateDraftFor(draftKey, () => e.target.value)}
            onKeyDown={handleKeyDown}
            rows={2}
            placeholder={
              isRunActive
                ? '运行中 · 直接输入可追加悬浮 Steer 插话（步骤边界自动并入）...'
                : '输入消息，按 Enter 发送...'
            }
            className="block max-h-[180px] min-h-[54px] w-full resize-none bg-transparent px-3.5 pt-3 pb-1 text-[14.5px] leading-[1.6] focus:outline-none"
            style={{ color: 'var(--text-primary)' }}
          />

          {/* 底部控制栏：左下真实模型选择器与挂件，右下单一纯图标按钮（发送 ↑ ⇄ 运行中停止 ■） */}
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
                    style={{
                      color:
                        models.length === 0 ? 'var(--text-muted)' : 'var(--text-secondary)',
                    }}
                  >
                    <span className="max-w-[220px] truncate">{currentModelLabel}</span>
                    <ChevronDown
                      size={12}
                      className="eri-chevron eri-chevron-flip shrink-0"
                      style={{ color: 'var(--text-muted)' }}
                    />
                  </button>
                </DropdownMenu.Trigger>

                <DropdownMenu.Portal>
                  <DropdownMenu.Content
                    align="start"
                    side="top"
                    sideOffset={6}
                    className="eri-popover-surface max-h-[340px] w-[288px] overflow-y-auto p-1.5 focus:outline-none"
                  >
                    {models.length === 0 ? (
                      <div className="p-2.5 space-y-2">
                        <div
                          className="text-[12.5px]"
                          style={{ color: 'var(--text-muted)' }}
                        >
                          尚未配置可用模型服务
                        </div>
                        <DropdownMenu.Item
                          onSelect={() => openSettings('models')}
                          className="eri-pressable flex cursor-pointer items-center gap-2 rounded-md px-2.5 py-1.5 text-[12.5px] font-medium outline-none hover:bg-[var(--bg-hover)] focus:bg-[var(--bg-hover)]"
                          style={{ color: 'var(--accent-text)' }}
                        >
                          <SlidersHorizontal size={14} className="shrink-0" />
                          <span className="leading-none">前往「模型服务」配置</span>
                        </DropdownMenu.Item>
                      </div>
                    ) : (
                      <>
                        <div className="pb-1 eri-hairline-b">
                          <DropdownMenu.Item
                            onSelect={() => openSettings('models')}
                            className="eri-pressable flex cursor-pointer items-center gap-2 rounded-md px-2.5 py-1.5 text-[12.5px] font-medium outline-none hover:bg-[var(--bg-hover)] focus:bg-[var(--bg-hover)]"
                            style={{ color: 'var(--text-secondary)' }}
                          >
                            <SlidersHorizontal
                              size={14}
                              className="shrink-0"
                              style={{ color: 'var(--text-muted)' }}
                            />
                            <span className="leading-none">模型配置</span>
                          </DropdownMenu.Item>
                        </div>

                        {hasGroupedCatalog ? (
                          <div className="py-1 space-y-2">
                            {favorites.length > 0 && (
                              <div className="space-y-0.5">
                                <div
                                  className="flex items-center gap-1 px-2.5 py-1 text-[11px] font-medium"
                                  style={{ color: 'var(--text-muted)' }}
                                >
                                  <Star size={12} />
                                  <span>收藏模型</span>
                                </div>
                                {favorites.map((entry) => {
                                  const selected = entry.ref === currentModelId;
                                  const label =
                                    entry.spec.display_name?.trim() ||
                                    entry.spec.model ||
                                    entry.ref;
                                  const ctx = formatContextWindow(entry.spec.context_window);
                                  return (
                                    <DropdownMenu.Item
                                      key={`fav:${entry.ref}`}
                                      onSelect={() =>
                                        void setSessionModel(activeSession.id, entry.ref)
                                      }
                                      data-selected={selected ? 'true' : undefined}
                                      className="eri-selectable-row flex cursor-pointer items-center justify-between gap-2 rounded-md px-2.5 py-1.5 text-[13px] outline-none"
                                    >
                                      <div className="min-w-0">
                                        <div
                                          className="truncate font-medium"
                                          style={{ color: 'var(--text-primary)' }}
                                        >
                                          {label}
                                        </div>
                                        <div
                                          className="truncate text-[11px] tabular-nums"
                                          style={{ color: 'var(--text-muted)' }}
                                        >
                                          {formatWireAPI(entry.spec.wire_api)}
                                          {ctx !== '—' ? ` · ${ctx}` : ''}
                                        </div>
                                      </div>

                                      {selected && (
                                        <Check
                                          size={14}
                                          className="shrink-0"
                                          style={{ color: 'var(--accent-text)' }}
                                        />
                                      )}
                                    </DropdownMenu.Item>
                                  );
                                })}
                              </div>
                            )}

                            {providerGroups.map((group) => (
                              <div key={group.provider_id} className="space-y-0.5">
                                <div
                                  className="px-2.5 py-1 text-[11px] font-medium"
                                  style={{ color: 'var(--text-muted)' }}
                                >
                                  {group.provider_name || group.provider_id}
                                </div>
                                {group.models.map((entry) => {
                                  const selected = entry.ref === currentModelId;
                                  const label =
                                    entry.spec.display_name?.trim() ||
                                    entry.spec.model ||
                                    entry.ref;
                                  const ctx = formatContextWindow(entry.spec.context_window);
                                  return (
                                    <DropdownMenu.Item
                                      key={entry.ref}
                                      onSelect={() =>
                                        void setSessionModel(activeSession.id, entry.ref)
                                      }
                                      data-selected={selected ? 'true' : undefined}
                                      className="eri-selectable-row flex cursor-pointer items-center justify-between gap-2 rounded-md px-2.5 py-1.5 text-[13px] outline-none"
                                    >
                                      <div className="min-w-0">
                                        <div
                                          className="truncate font-medium"
                                          style={{ color: 'var(--text-primary)' }}
                                        >
                                          {label}
                                        </div>
                                        <div
                                          className="truncate text-[11px] tabular-nums"
                                          style={{ color: 'var(--text-muted)' }}
                                        >
                                          {formatWireAPI(entry.spec.wire_api)}
                                          {ctx !== '—' ? ` · ${ctx}` : ''}
                                        </div>
                                      </div>

                                      {selected && (
                                        <Check
                                          size={14}
                                          className="shrink-0"
                                          style={{ color: 'var(--accent-text)' }}
                                        />
                                      )}
                                    </DropdownMenu.Item>
                                  );
                                })}
                              </div>
                            ))}
                          </div>
                        ) : (
                          <div className="py-1 space-y-0.5">
                            {models.map((m) => {
                              const selected = m.id === currentModelId;
                              return (
                                <DropdownMenu.Item
                                  key={m.id}
                                  onSelect={() =>
                                    void setSessionModel(activeSession.id, m.id)
                                  }
                                  data-selected={selected ? 'true' : undefined}
                                  className="eri-selectable-row flex cursor-pointer items-center justify-between gap-2 rounded-md px-2.5 py-1.5 text-[13px] outline-none"
                                >
                                  <div className="min-w-0">
                                    <div
                                      className="truncate font-medium"
                                      style={{ color: 'var(--text-primary)' }}
                                    >
                                      {m.label}
                                    </div>
                                    <div
                                      className="truncate text-[11px] tabular-nums"
                                      style={{ color: 'var(--text-muted)' }}
                                    >
                                      {m.wireProtocol}
                                      {m.contextWindow !== '—' ? ` · ${m.contextWindow}` : ''}
                                    </div>
                                  </div>

                                  {selected && (
                                    <Check
                                      size={14}
                                      className="shrink-0"
                                      style={{ color: 'var(--accent-text)' }}
                                    />
                                  )}
                                </DropdownMenu.Item>
                              );
                            })}
                          </div>
                        )}
                      </>
                    )}
                  </DropdownMenu.Content>
                </DropdownMenu.Portal>
              </DropdownMenu.Root>

              {showThinkingSwitcher && (
                <DropdownMenu.Root>
                  <DropdownMenu.Trigger asChild>
                    <button
                      type="button"
                      data-testid="thinking-level-trigger"
                      aria-label={thinkingAriaLabel}
                      title={thinkingAriaLabel}
                      className="eri-pressable inline-flex h-7 items-center gap-1 rounded-lg px-2 text-[12.5px] hover:bg-[var(--bg-hover)]"
                      style={{
                        color: isDefaultThinkingSelected
                          ? 'var(--text-secondary)'
                          : 'var(--text-primary)',
                      }}
                    >
                      <Brain
                        size={12}
                        className="shrink-0"
                        style={{ color: 'var(--text-muted)' }}
                      />
                      <span className="truncate">{thinkingTriggerLabel}</span>
                      <ChevronDown
                        size={12}
                        className="eri-chevron eri-chevron-flip shrink-0"
                        style={{ color: 'var(--text-muted)' }}
                      />
                    </button>
                  </DropdownMenu.Trigger>

                  <DropdownMenu.Portal>
                    <DropdownMenu.Content
                      align="start"
                      side="top"
                      sideOffset={6}
                      className="eri-popover-surface w-[208px] p-1.5 focus:outline-none"
                    >
                      <div
                        className="px-2.5 py-1 text-[11px] font-medium"
                        style={{ color: 'var(--text-muted)' }}
                      >
                        思考强度
                      </div>
                      <div className="space-y-0.5">
                        <DropdownMenu.Item
                          onSelect={() =>
                            void setSessionThinkingLevel?.(activeSession.id, '')
                          }
                          data-selected={isDefaultThinkingSelected ? 'true' : undefined}
                          className="eri-selectable-row flex cursor-pointer items-center justify-between gap-2 rounded-md px-2.5 py-1.5 text-[13px] outline-none"
                        >
                          <div className="min-w-0">
                            <div
                              className="truncate font-medium"
                              style={{ color: 'var(--text-primary)' }}
                            >
                              默认
                            </div>
                            <div
                              className="truncate text-[11px]"
                              style={{ color: 'var(--text-muted)' }}
                            >
                              跟随模型 · {getThinkingLevelLabel(defaultEffectiveThinking)}
                            </div>
                          </div>
                          {isDefaultThinkingSelected && (
                            <Check
                              size={14}
                              className="shrink-0"
                              style={{ color: 'var(--accent-text)' }}
                            />
                          )}
                        </DropdownMenu.Item>

                        <div className="my-1 eri-hairline-b" />

                        {availableThinkingLevels.map((level) => {
                          const selected =
                            !isDefaultThinkingSelected &&
                            (explicitThinkingLevel === level ||
                              (!availableThinkingLevels.includes(explicitThinkingLevel) &&
                                effectiveThinkingLevel === level));
                          return (
                            <DropdownMenu.Item
                              key={level}
                              onSelect={() =>
                                void setSessionThinkingLevel?.(activeSession.id, level)
                              }
                              data-selected={selected ? 'true' : undefined}
                              className="eri-selectable-row flex cursor-pointer items-center justify-between gap-2 rounded-md px-2.5 py-1.5 text-[13px] outline-none"
                            >
                              <span
                                className="truncate font-medium"
                                style={{ color: 'var(--text-primary)' }}
                              >
                                {getThinkingLevelLabel(level)}
                              </span>
                              <div className="flex shrink-0 items-center gap-1.5">
                                <span
                                  className="font-mono text-[11px]"
                                  style={{ color: 'var(--text-muted)' }}
                                >
                                  {level}
                                </span>
                                {selected && (
                                  <Check
                                    size={14}
                                    className="shrink-0"
                                    style={{ color: 'var(--accent-text)' }}
                                  />
                                )}
                              </div>
                            </DropdownMenu.Item>
                          );
                        })}
                      </div>
                    </DropdownMenu.Content>
                  </DropdownMenu.Portal>
                </DropdownMenu.Root>
              )}

              {packComposerNodes.map((item) => (
                <Fragment key={item.packId}>{item.node}</Fragment>
              ))}
            </div>

            {/* 右下角唯一纯图标按钮：发送 ↑ ⇄ 运行中停止 ■（无假暂停/继续） */}
            <div className="flex items-center shrink-0">
              {showAbortButton ? (
                <button
                  type="button"
                  onClick={handleAbort}
                  className="eri-pressable-icon eri-capsule-neutral relative inline-flex h-7 w-7 items-center justify-center rounded-full"
                  title="停止当前运行"
                  aria-label="停止当前运行"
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
              ) : (
                <button
                  type="button"
                  onClick={() => void handleDispatch()}
                  disabled={!hasDraft || submitting}
                  className="eri-btn-primary inline-flex h-7 w-7 items-center justify-center rounded-full"
                  title={isRunActive ? '发送 Steer 插话' : '发送消息'}
                  aria-label={isRunActive ? '发送 Steer 插话' : '发送消息'}
                >
                  <ArrowUp size={16} strokeWidth={2.2} />
                </button>
              )}
            </div>
          </div>
        </div>
      </div>
    </div>
  );
}
