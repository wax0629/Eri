import {
  Fragment,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type ChangeEvent,
  type ClipboardEvent,
  type KeyboardEvent,
  type MutableRefObject,
} from 'react';
import * as DropdownMenu from '@radix-ui/react-dropdown-menu';
import {
  ArrowUp,
  Check,
  ChevronDown,
  ChevronRight,
  CornerDownLeft,
  CornerDownRight,
  ImagePlus,
  Loader2,
  Play,
  SlidersHorizontal,
  Star,
  X,
} from 'lucide-react';
import {
  IMAGE_FILE_ACCEPT,
  IMAGE_INPUT_UNSUPPORTED_CODE,
  IMAGE_INPUT_UNSUPPORTED_MESSAGE,
  modelSupportsImageInput,
} from '../../api/attachments';
import { isApiErrorCode } from '../../api/client';
import { useWorkbench, type ImageAttachmentInput, type QueuedSteer } from '../../types/eri';
import { formatContextWindow, formatWireAPI } from '../workbench/adapters';
import {
  clampThinkingLevel,
  findModelThinkingCapability,
  getAvailableThinkingLevels,
  getThinkingLevelLabel,
  hasSelectableThinkingLevels,
  type ThinkingCapability,
} from '../workbench/thinking';
import {
  filterSlashCommands,
  matchSlashQuery,
  parseDirectSlashSubmission,
  SlashCommandMenu,
  type SlashCommandName,
} from './ContextControls';
import { DraftWorkspaceBar } from './DraftWorkspaceBar';
import {
  ComposerImageStrip,
  extractPastedImageFiles,
  ImageLightboxDialog,
  ImageNoticeBanner,
  revokeAttachmentUrls,
  useDraftImageAttachments,
  useFileDropZone,
  type LightboxImageItem,
} from './ImageAttachments';

export interface ComposerBarProps {
  isDocked?: boolean;
  onOpenForkDialog?: () => void;
  openModelMenuNonce?: number;
  stageDraggingFiles?: boolean;
  onStageDragReset?: () => void;
  dropFilesHandlerRef?: MutableRefObject<((files: File[]) => void) | null>;
}

export function ComposerBar({
  isDocked = false,
  onOpenForkDialog,
  openModelMenuNonce = 0,
  stageDraggingFiles = false,
  onStageDragReset,
  dropFilesHandlerRef,
}: ComposerBarProps) {
  const {
    models,
    groupedModels,
    activeSession,
    activeMessages,
    setSessionModel,
    setSessionThinkingLevel,
    setSessionModelAndThinking,
    inboxPausedBySession,
    toggleSessionPause,
    isRunActive,
    queuedSteers,
    cancelQueuedSteer,
    flushQueuedSteerNow,
    abortActiveRun,
    sendUserMessage,
    contextActionBusy,
    compactSession,
    handoffSession,
    openSettings,
    notify,
    packs,
    enabledPacks,
  } = useWorkbench();

  const [draftsBySession, setDraftsBySession] = useState<Record<string, string>>({});
  const [submittingByKey, setSubmittingByKey] = useState<Record<string, number>>({});
  const [modelMenuOpen, setModelMenuOpen] = useState(false);
  const [slashActiveIndex, setSlashActiveIndex] = useState(0);
  const [slashDismissedDraft, setSlashDismissedDraft] = useState<string | null>(null);
  const [lightbox, setLightbox] = useState<{ open: boolean; images: LightboxImageItem[]; index: number }>({
    open: false,
    images: [],
    index: 0,
  });
  const textareaRef = useRef<HTMLTextAreaElement | null>(null);
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const lastModelMenuNonceRef = useRef(openModelMenuNonce);

  useEffect(() => {
    if (openModelMenuNonce > 0 && openModelMenuNonce !== lastModelMenuNonceRef.current) {
      lastModelMenuNonceRef.current = openModelMenuNonce;
      if (models.length > 1) {
        setModelMenuOpen(true);
      } else {
        openSettings('models');
      }
    }
  }, [openModelMenuNonce, models.length, openSettings]);

  const draftKey = activeSession.id || '__draft__';
  const activeDraftKeyRef = useRef(draftKey);
  activeDraftKeyRef.current = draftKey;
  const submitting = (submittingByKey[draftKey] ?? 0) > 0;
  const currentModelId = activeSession.modelId || models[0]?.id || '';

  const imgDraft = useDraftImageAttachments(draftKey, currentModelId);
  const { addFiles: addImageFiles } = imgDraft;
  const composerDrop = useFileDropZone(addImageFiles, {
    stopPropagation: true,
    onReset: onStageDragReset,
  });

  useEffect(() => {
    if (!dropFilesHandlerRef) return;
    dropFilesHandlerRef.current = addImageFiles;
    return () => {
      if (dropFilesHandlerRef.current === addImageFiles) dropFilesHandlerRef.current = null;
    };
  }, [dropFilesHandlerRef, addImageFiles]);

  const draft = draftsBySession[draftKey] ?? '';
  const hasDraft = draft.trim().length > 0;
  const hasAttachments = imgDraft.attachments.length > 0;
  const hasUploadingAttachments = imgDraft.attachments.some((a) => a.status === 'uploading');
  const hasErroredAttachments = imgDraft.attachments.some((a) => a.status === 'error');
  const hasSendableContent = hasDraft || hasAttachments;
  const isDraggingFiles = stageDraggingFiles || composerDrop.dragging;
  const modelAllowsImages = useMemo(
    () => modelSupportsImageInput(currentModelId, groupedModels, models),
    [currentModelId, groupedModels, models]
  );
  const isModelImageUnsupported = hasAttachments && (!modelAllowsImages || imgDraft.serverUnsupported);

  const slashQuery = useMemo(() => (hasAttachments ? null : matchSlashQuery(draft)), [
    draft,
    hasAttachments,
  ]);
  const slashItems = useMemo(
    () => (slashQuery !== null ? filterSlashCommands(slashQuery) : []),
    [slashQuery]
  );
  const slashMenuOpen = Boolean(
    slashQuery !== null && slashItems.length > 0 && slashDismissedDraft !== draft
  );

  useEffect(() => {
    setSlashActiveIndex(0);
    if (slashDismissedDraft !== null && slashDismissedDraft !== draft) {
      setSlashDismissedDraft(null);
    }
  }, [draft, slashDismissedDraft]);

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
  const showCurrentThinking = hasSelectableThinkingLevels(currentModelCapability);
  const explicitThinkingLevel = activeSession.thinkingLevel || '';
  const effectiveThinkingLevel = useMemo(
    () => clampThinkingLevel(currentModelCapability, explicitThinkingLevel),
    [currentModelCapability, explicitThinkingLevel]
  );
  const currentThinkingLabel = showCurrentThinking
    ? getThinkingLevelLabel(effectiveThinkingLevel)
    : '';

  const isInboxPaused = Boolean(activeSession.id && inboxPausedBySession[activeSession.id]);

  const packComposerNodes = packs
    .filter((p) => enabledPacks[p.id] && typeof p.renderComposerActions === 'function')
    .map((p) => ({
      packId: p.id,
      node: p.renderComposerActions!(),
    }));

  const executeSlashCommand = useCallback(
    async (command: SlashCommandName, instructions?: string, rawDraft?: string) => {
      if (!activeSession.id) {
        notify(`请先创建或选择一个会话后再执行 /${command}`);
        return;
      }
      if (isRunActive) {
        notify(`当前会话正在执行中，请等待完成或停止后再${command === 'compact' ? '压缩上下文' : command === 'handoff' ? '交接' : '分叉'}`);
        return;
      }
      if (contextActionBusy) {
        notify('当前已有上下文操作正在进行，请稍候完成后再试');
        return;
      }

      const originKey = draftKey;
      const restoreText = rawDraft ?? (instructions ? `/${command} ${instructions}` : `/${command}`);
      updateDraftFor(originKey, () => '');
      setSlashDismissedDraft(null);

      if (command === 'fork') {
        onOpenForkDialog?.();
        return;
      }

      const result =
        command === 'compact'
          ? await compactSession?.(instructions || undefined)
          : await handoffSession?.(instructions ? { instructions } : undefined);
      if (!result) {
        updateDraftFor(originKey, (prev) => (prev ? `${restoreText}\n${prev}` : restoreText));
      }
    },
    [draftKey, updateDraftFor, compactSession, handoffSession, activeSession.id, isRunActive, contextActionBusy, onOpenForkDialog, notify]
  );

  const handleDispatch = async () => {
    const text = draft;
    const pendingAttachments = imgDraft.attachments;
    if ((!text.trim() && pendingAttachments.length === 0) || submitting) return;
    const directSlash = pendingAttachments.length === 0 ? parseDirectSlashSubmission(text) : null;
    if (directSlash) {
      await executeSlashCommand(directSlash.command, directSlash.instructions, text);
      return;
    }

    const originKey = draftKey;
    if (pendingAttachments.length > 0) {
      if (hasUploadingAttachments) {
        imgDraft.setNoticeFor(originKey, '图片正在上传，请等待上传完成后发送');
        return;
      }
      if (hasErroredAttachments) {
        imgDraft.setNoticeFor(originKey, '存在上传失败的图片，请重试或移除后再发送');
        return;
      }
      if (!modelAllowsImages) {
        notify(IMAGE_INPUT_UNSUPPORTED_MESSAGE);
        return;
      }
    }

    const readyAttachments: ImageAttachmentInput[] = pendingAttachments.flatMap((a) =>
      a.uploaded ? [{ id: a.uploaded.id, url: a.uploaded.url, mime: a.uploaded.mime }] : []
    );
    if (pendingAttachments.length > 0 && readyAttachments.length !== pendingAttachments.length) {
      imgDraft.setNoticeFor(originKey, '图片尚未准备就绪，请稍候重试');
      return;
    }

    const originSessionId = activeSession.id;
    const mode = isRunActive ? 'steer' : 'send';
    let resolvedSessionId = originSessionId;
    let imageUnsupportedRejected = false;
    setSubmittingByKey((prev) => ({ ...prev, [originKey]: (prev[originKey] ?? 0) + 1 }));
    updateDraftFor(originKey, () => '');
    if (pendingAttachments.length > 0) {
      imgDraft.updateFor(originKey, () => []);
      imgDraft.setNoticeFor(originKey, '');
    }
    try {
      const ok = await sendUserMessage(text, mode, {
        attachments: readyAttachments.length > 0 ? readyAttachments : undefined,
        onResolvedSession: (sid) => {
          resolvedSessionId = sid;
        },
        onError: (err) => {
          if (isApiErrorCode(err, IMAGE_INPUT_UNSUPPORTED_CODE)) imageUnsupportedRejected = true;
        },
      });
      if (ok === false) {
        // Restore failed draft and attachments without revoking Object URLs.
        const targetKey = resolvedSessionId || originKey;
        if (text) updateDraftFor(targetKey, (prev) => (prev ? `${text}\n${prev}` : text));
        if (pendingAttachments.length > 0) {
          imgDraft.updateFor(targetKey, (prev) => [...pendingAttachments, ...prev]);
        }
        if (imageUnsupportedRejected) imgDraft.setServerUnsupportedFor(targetKey, true);
      } else if (pendingAttachments.length > 0) {
        revokeAttachmentUrls(pendingAttachments);
        imgDraft.setServerUnsupportedFor(originKey, false);
      }
    } finally {
      setSubmittingByKey((prev) => {
        const nextCount = (prev[originKey] ?? 1) - 1;
        if (nextCount > 0) return { ...prev, [originKey]: nextCount };
        const copy = { ...prev };
        delete copy[originKey];
        return copy;
      });
    }
  };

  const handlePaste = (e: ClipboardEvent<HTMLTextAreaElement>) => {
    const pastedImages = extractPastedImageFiles(e.clipboardData);
    if (pastedImages.length === 0) return;
    if (!e.clipboardData.getData('text/plain')) e.preventDefault();
    addImageFiles(pastedImages);
  };

  const handleFileInputChange = (e: ChangeEvent<HTMLInputElement>) => {
    const picked = Array.from(e.target.files ?? []);
    e.target.value = '';
    if (picked.length > 0) addImageFiles(picked);
  };

  const handlePreviewDraftImage = (localId: string) => {
    const previewable = imgDraft.attachments.filter((a) => Boolean(a.previewUrl));
    const idx = previewable.findIndex((a) => a.localId === localId);
    if (idx < 0) return;
    setLightbox({
      open: true,
      index: idx,
      images: previewable.map((a, i) => ({
        src: a.previewUrl,
        alt: a.name || `待发送图片 ${i + 1}`,
        mime: a.mime,
      })),
    });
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
    if (slashMenuOpen && !e.nativeEvent.isComposing) {
      if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
        e.preventDefault();
        const delta = e.key === 'ArrowDown' ? 1 : -1;
        setSlashActiveIndex((idx) => (idx + delta + slashItems.length) % slashItems.length);
        return;
      }
      if (e.key === 'Escape') {
        e.preventDefault();
        setSlashDismissedDraft(draft);
        return;
      }
      if (e.key === 'Tab') {
        e.preventDefault();
        const picked = slashItems[slashActiveIndex] ?? slashItems[0];
        if (picked) {
          setSlashDismissedDraft(null);
          updateDraftFor(draftKey, () => `/${picked.name} `);
        }
        return;
      }
      if (e.key === 'Enter' && !e.shiftKey) {
        e.preventDefault();
        const picked = slashItems[slashActiveIndex] ?? slashItems[0];
        if (picked) void executeSlashCommand(picked.name, undefined, draft);
        return;
      }
    }
    if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
      e.preventDefault();
      void handleDispatch();
    } else if (e.key === 'Enter' && !e.shiftKey && !e.nativeEvent.isComposing) {
      e.preventDefault();
      void handleDispatch();
    }
  };

  const showAbortButton = isRunActive && !hasSendableContent;
  const showCronPauseBanner = isInboxPaused;
  const showDraftContextBar = !activeSession.id && activeMessages.length === 0 && !isRunActive;

  const favorites = groupedModels?.favorites ?? [];
  const providerGroups = (groupedModels?.providers ?? []).filter(
    (g) => (g.models?.length ?? 0) > 0
  );
  const hasGroupedCatalog = favorites.length > 0 || providerGroups.length > 0;

  const renderModelMenuRow = (item: {
    key: string;
    id: string;
    label: string;
    wireProtocol: string;
    contextWindow: string;
    capability: ThinkingCapability | null;
  }) => {
    const selected = item.id === currentModelId;
    const availableLevels = getAvailableThinkingLevels(item.capability);
    const hasThinkingSubmenu = hasSelectableThinkingLevels(item.capability);
    const rowThinkingLevel = selected
      ? clampThinkingLevel(item.capability, explicitThinkingLevel)
      : clampThinkingLevel(item.capability, '');
    const rowThinkingLabel = hasThinkingSubmenu ? getThinkingLevelLabel(rowThinkingLevel) : '';

    if (hasThinkingSubmenu) {
      return (
        <DropdownMenu.Sub key={item.key}>
          <DropdownMenu.SubTrigger
            data-selected={selected ? 'true' : undefined}
            data-model-ref={item.id}
            onClick={(e) => {
              if (!selected) {
                e.preventDefault();
                void setSessionModel(activeSession.id, item.id);
                setModelMenuOpen(false);
              }
            }}
            className="eri-selectable-row flex cursor-pointer items-center justify-between gap-2 rounded-md px-2.5 py-1.5 text-[13px] outline-none"
          >
            <div className="min-w-0 flex-1">
              <div className="flex items-center gap-1.5 min-w-0">
                <span
                  className="truncate font-medium"
                  style={{ color: 'var(--text-primary)' }}
                >
                  {item.label}
                </span>
                <span
                  className="shrink-0 text-[12.5px]"
                  style={{ color: 'var(--text-muted)' }}
                >
                  {rowThinkingLabel}
                </span>
              </div>
              <div
                className="truncate text-[11px] tabular-nums"
                style={{ color: 'var(--text-muted)' }}
              >
                {item.wireProtocol}
                {item.contextWindow !== '—' ? ` · ${item.contextWindow}` : ''}
              </div>
            </div>

            {selected ? (
              <Check
                size={14}
                className="shrink-0"
                style={{ color: 'var(--accent-text)' }}
              />
            ) : (
              <ChevronRight
                size={14}
                className="shrink-0"
                style={{ color: 'var(--text-muted)' }}
              />
            )}
          </DropdownMenu.SubTrigger>

          <DropdownMenu.Portal>
            <DropdownMenu.SubContent
              sideOffset={8}
              alignOffset={-6}
              data-testid="thinking-effort-submenu"
              className="eri-popover-surface min-w-[168px] p-1.5 focus:outline-none"
            >
              <div
                className="px-2.5 py-1 text-[11px] font-medium"
                style={{ color: 'var(--text-muted)' }}
              >
                Thinking effort
              </div>
              <DropdownMenu.RadioGroup
                value={rowThinkingLevel}
                className="space-y-0.5"
              >
                {availableLevels.map((level) => {
                  const tierSelected = level === rowThinkingLevel;
                  return (
                    <DropdownMenu.RadioItem
                      key={`${item.key}:${level}`}
                      value={level}
                      onSelect={() => {
                        if (setSessionModelAndThinking) {
                          void setSessionModelAndThinking(activeSession.id, item.id, level);
                        } else if (selected) {
                          void setSessionThinkingLevel?.(activeSession.id, level);
                        } else {
                          void setSessionModel(activeSession.id, item.id);
                        }
                        setModelMenuOpen(false);
                      }}
                      data-selected={tierSelected ? 'true' : undefined}
                      data-thinking-level={level}
                      className="eri-selectable-row flex cursor-pointer items-center justify-between gap-3 rounded-md px-2.5 py-1.5 text-[13px] outline-none"
                    >
                      <span
                        className="font-medium"
                        style={{ color: 'var(--text-primary)' }}
                      >
                        {getThinkingLevelLabel(level)}
                      </span>
                      <DropdownMenu.ItemIndicator asChild>
                        <Check
                          size={14}
                          className="shrink-0"
                          style={{ color: 'var(--accent-text)' }}
                        />
                      </DropdownMenu.ItemIndicator>
                    </DropdownMenu.RadioItem>
                  );
                })}
              </DropdownMenu.RadioGroup>
            </DropdownMenu.SubContent>
          </DropdownMenu.Portal>
        </DropdownMenu.Sub>
      );
    }

    return (
      <DropdownMenu.Item
        key={item.key}
        onSelect={() => void setSessionModel(activeSession.id, item.id)}
        data-selected={selected ? 'true' : undefined}
        data-model-ref={item.id}
        className="eri-selectable-row flex cursor-pointer items-center justify-between gap-2 rounded-md px-2.5 py-1.5 text-[13px] outline-none"
      >
        <div className="min-w-0">
          <div
            className="truncate font-medium"
            style={{ color: 'var(--text-primary)' }}
          >
            {item.label}
          </div>
          <div
            className="truncate text-[11px] tabular-nums"
            style={{ color: 'var(--text-muted)' }}
          >
            {item.wireProtocol}
            {item.contextWindow !== '—' ? ` · ${item.contextWindow}` : ''}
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
  };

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
                      title={
                        steer.content ||
                        (steer.attachments?.length ? `${steer.attachments.length} 张图片` : '')
                      }
                    >
                      {steer.attachments?.length
                        ? steer.content
                          ? `[${steer.attachments.length} 张图片] ${steer.content}`
                          : `${steer.attachments.length} 张图片`
                        : steer.content}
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

        {(contextActionBusy === 'compact' || contextActionBusy === 'handoff') && (
          <div
            role="status"
            data-testid="context-action-status"
            className="flex items-center gap-2 rounded-xl px-3.5 py-1.5 text-[12px]"
            style={{ backgroundColor: 'var(--bg-code)', border: '1px solid var(--border-default)', color: 'var(--text-secondary)' }}
          >
            <Loader2 size={12} className="eri-run-ring shrink-0" />
            <span>{contextActionBusy === 'compact' ? '正在压缩当前会话上下文…' : '正在生成交接摘要并创建新会话…'}</span>
          </div>
        )}

        {slashMenuOpen && (
          <SlashCommandMenu
            items={slashItems}
            activeIndex={slashActiveIndex}
            hasSession={Boolean(activeSession.id)}
            isRunActive={isRunActive}
            busyAction={contextActionBusy}
            onHighlight={setSlashActiveIndex}
            onSelect={(cmd) => void executeSlashCommand(cmd, undefined, draft)}
          />
        )}

        {/* 初始空聊天页输入框上方轻量上下文选择条 */}
        {showDraftContextBar && <DraftWorkspaceBar />}

        {isModelImageUnsupported && (
          <ImageNoticeBanner
            testId="image-unsupported-notice"
            tone="warning"
            message={IMAGE_INPUT_UNSUPPORTED_MESSAGE}
            actionLabel="切换模型"
            onAction={() => (models.length > 1 ? setModelMenuOpen(true) : openSettings('models'))}
            secondaryActionLabel="移除图片"
            onSecondaryAction={imgDraft.clearCurrent}
          />
        )}

        {imgDraft.notice && (
          <ImageNoticeBanner
            testId="image-validation-notice"
            tone="danger"
            message={imgDraft.notice}
            onDismiss={() => imgDraft.setNoticeFor(draftKey, '')}
          />
        )}

        {isDraggingFiles && (
          <ImageNoticeBanner
            testId="image-drop-hint"
            tone="neutral"
            message="松开以添加图片（支持 PNG / JPEG / WebP / GIF，单张 ≤ 10 MiB，最多 5 张）"
          />
        )}

        {/* 紧凑单层建筑感输入框：文本左起点 (14px) 与底栏模型文字左起点 (6px + 8px = 14px) 精准对齐 */}
        <div
          data-testid="composer-dropzone"
          data-dragging={isDraggingFiles ? 'true' : undefined}
          {...composerDrop.handlers}
          className="eri-composer-shell rounded-2xl"
          style={{
            backgroundColor: 'var(--bg-input)',
            border: isDraggingFiles
              ? '1px solid var(--accent-primary)'
              : isRunActive
                ? '1px solid var(--accent-border)'
                : '1px solid var(--border-default)',
          }}
        >
          <ComposerImageStrip
            attachments={imgDraft.attachments}
            onRemove={imgDraft.remove}
            onRetry={imgDraft.retry}
            onPreview={handlePreviewDraftImage}
          />

          <textarea
            ref={textareaRef}
            value={draft}
            onChange={(e) => updateDraftFor(draftKey, () => e.target.value)}
            onKeyDown={handleKeyDown}
            onPaste={handlePaste}
            rows={2}
            placeholder={
              isRunActive
                ? '运行中 · 直接输入可追加悬浮 Steer 插话（步骤边界自动并入）...'
                : '输入消息，按 Enter 发送...'
            }
            className="block max-h-[180px] min-h-[54px] w-full resize-none bg-transparent px-3.5 pt-3 pb-1 text-[14.5px] leading-[1.6] focus:outline-none"
            style={{ color: 'var(--text-primary)' }}
          />

          <input
            ref={fileInputRef}
            type="file"
            multiple
            accept={IMAGE_FILE_ACCEPT}
            onChange={handleFileInputChange}
            className="hidden"
            data-testid="composer-image-input"
          />

          {/* 底部控制栏：左下真实模型选择器与挂件，右下单一纯图标按钮（发送 ↑ ⇄ 运行中停止 ■） */}
          <div className="flex items-center justify-between gap-2 pl-1.5 pr-2.5 pb-2.5 pt-1">
            <div
              className="flex flex-wrap items-center gap-0.5 min-w-0"
              data-slot="composer"
            >
              <DropdownMenu.Root open={modelMenuOpen} onOpenChange={setModelMenuOpen}>
                <DropdownMenu.Trigger asChild>
                  <button
                    type="button"
                    data-testid="model-selector-trigger"
                    className="eri-pressable inline-flex h-7 items-center gap-1.5 rounded-lg px-2 text-[12.5px] hover:bg-[var(--bg-hover)]"
                    style={{
                      color:
                        models.length === 0 ? 'var(--text-muted)' : 'var(--text-secondary)',
                    }}
                  >
                    <span className="max-w-[220px] truncate">{currentModelLabel}</span>
                    {showCurrentThinking && (
                      <span
                        data-testid="model-selector-thinking"
                        className="shrink-0"
                        style={{ color: 'var(--text-muted)' }}
                      >
                        {currentThinkingLabel}
                      </span>
                    )}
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
                    className="eri-popover-surface max-h-[340px] w-[304px] overflow-y-auto p-1.5 focus:outline-none"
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
                                {favorites.map((entry) =>
                                  renderModelMenuRow({
                                    key: `fav:${entry.ref}`,
                                    id: entry.ref,
                                    label:
                                      entry.spec.display_name?.trim() ||
                                      entry.spec.model ||
                                      entry.ref,
                                    wireProtocol: formatWireAPI(entry.spec.wire_api),
                                    contextWindow: formatContextWindow(entry.spec.context_window),
                                    capability: entry.spec,
                                  })
                                )}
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
                                {group.models.map((entry) =>
                                  renderModelMenuRow({
                                    key: entry.ref,
                                    id: entry.ref,
                                    label:
                                      entry.spec.display_name?.trim() ||
                                      entry.spec.model ||
                                      entry.ref,
                                    wireProtocol: formatWireAPI(entry.spec.wire_api),
                                    contextWindow: formatContextWindow(entry.spec.context_window),
                                    capability: entry.spec,
                                  })
                                )}
                              </div>
                            ))}
                          </div>
                        ) : (
                          <div className="py-1 space-y-0.5">
                            {models.map((m) =>
                              renderModelMenuRow({
                                key: m.id,
                                id: m.id,
                                label: m.label,
                                wireProtocol: m.wireProtocol,
                                contextWindow: m.contextWindow,
                                capability: {
                                  reasoning: m.reasoning,
                                  default_thinking: m.defaultThinking,
                                  thinking_level_map: m.thinkingLevelMap,
                                },
                              })
                            )}
                          </div>
                        )}
                      </>
                    )}
                  </DropdownMenu.Content>
                </DropdownMenu.Portal>
              </DropdownMenu.Root>

              <button
                type="button"
                data-testid="composer-image-picker-btn"
                disabled={submitting}
                onClick={() => fileInputRef.current?.click()}
                className="eri-pressable-icon inline-flex h-7 w-7 items-center justify-center rounded-lg hover:bg-[var(--bg-hover)]"
                style={{ color: 'var(--text-secondary)' }}
                title="添加图片（PNG / JPEG / WebP / GIF，单张 ≤ 10 MiB，最多 5 张）"
                aria-label="添加图片"
              >
                <ImagePlus size={16} />
              </button>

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
                  disabled={
                    !hasSendableContent ||
                    submitting ||
                    hasUploadingAttachments ||
                    hasErroredAttachments
                  }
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

      <ImageLightboxDialog
        open={lightbox.open}
        images={lightbox.images}
        index={lightbox.index}
        onIndexChange={(index) => setLightbox((prev) => ({ ...prev, index }))}
        onOpenChange={(open) => setLightbox((prev) => ({ ...prev, open }))}
      />
    </div>
  );
}
