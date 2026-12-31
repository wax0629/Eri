import { memo, useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { AlertCircle, ArrowRightLeft, ChevronRight, GitFork } from 'lucide-react';
import {
  useWorkbench,
  type Message,
  type MessageAttachment,
  type PackDefinition,
  type PackId,
  type Session,
  type ThemeMode,
} from '../../types/eri';
import { MarkdownContent } from './MarkdownContent';
import {
  SyntheticNoteRow,
  ThinkingBlock,
  TurnActionsList,
  UnknownActionCard,
} from './ActionBlocks';
import { formatDuration } from './actionSummary';
import { ComposerBar } from './ComposerBar';
import {
  ImageLightboxDialog,
  MessageImageGrid,
  useFileDropZone,
  type LightboxImageItem,
} from './ImageAttachments';
import {
  ContextExhaustedCard,
  ForkSessionDialog,
  isContextExhaustedMessage,
  messageBlocksFork,
} from './ContextControls';
import {
  groupDialogueTurns,
  summarizeAssistantTurn,
  type DialogueTurn,
} from './turnGrouper';

function renderUserInline(text: string): ReactNode[] {
  const parts = text.split(/(`[^`\n]+`)/g);
  return parts.map((part, idx) => {
    if (part.length > 2 && part.startsWith('`') && part.endsWith('`')) {
      return (
        <code
          key={idx}
          className="rounded-[5px] px-1.5 py-[1px] font-mono text-[13.5px]"
          style={{
            backgroundColor: 'var(--bg-canvas)',
            color: 'var(--text-primary)',
          }}
        >
          {part.slice(1, -1)}
        </code>
      );
    }
    return <span key={idx}>{part}</span>;
  });
}

export interface MessageTurnViewProps {
  message: Message;
  turnSteps?: Message[];
  isTurnActiveRun?: boolean;
  canForkSession: boolean;
  forkBlockedFromStep?: number;
  actionSession?: Session;
  actionTheme?: ThemeMode;
  actionPacks?: PackDefinition[];
  actionEnabledPacks?: Record<PackId, boolean>;
  onPreviewMessageImages?: (attachments: MessageAttachment[], index: number) => void;
  forkSessionAtMessage?: (message: Message) => Promise<Session | null>;
  forkSessionFromStep: (stepNumber: number) => Session | Promise<Session | null>;
}

export const MessageTurnView = memo(function MessageTurnView({
  message,
  turnSteps,
  isTurnActiveRun = false,
  canForkSession,
  forkBlockedFromStep,
  actionSession,
  actionTheme,
  actionPacks,
  actionEnabledPacks,
  onPreviewMessageImages,
  forkSessionAtMessage,
  forkSessionFromStep,
}: MessageTurnViewProps) {
  // Default expanded so multi-step tool actions stay directly visible (W4).
  const [processExpanded, setProcessExpanded] = useState(true);

  const forkAt = (target: Message) => {
    if (forkSessionAtMessage) {
      void forkSessionAtMessage(target);
    } else {
      void forkSessionFromStep(target.stepNumber);
    }
  };

  if (message.role === 'user' && message.synthetic) {
    return (
      <article className="min-w-0">
        <SyntheticNoteRow source={message.syntheticSource} content={message.content} />
      </article>
    );
  }

  if (message.role === 'user') {
    const canFork = !message.isStreaming && canForkSession && forkBlockedFromStep === undefined;
    const isSteer =
      message.content.startsWith('[插话引导]') ||
      message.content.startsWith('[Steer') ||
      message.content.startsWith('**[Steer Injected Mid-Run]**');

    const displayContent = isSteer
      ? message.content
          .replace('[插话引导]', '')
          .replace(/^\[Steer[^\]]*\]/, '')
          .replace('**[Steer Injected Mid-Run]**', '')
          .trim()
      : message.content;
    const attachments = message.attachments ?? [];
    const hasAttachments = attachments.length > 0;
    const hasText = displayContent.length > 0 || isSteer;

    return (
      <article className="group flex flex-col items-end">
        <div
          className={`max-w-[84%] rounded-2xl text-[15px] leading-[1.72] ${hasText ? 'px-4 py-2.5' : 'p-2'}`}
          style={{
            backgroundColor: 'var(--bg-subtle)',
            color: 'var(--text-primary)',
          }}
        >
          {hasAttachments && (
            <div className={hasText ? 'mb-2' : undefined}>
              <MessageImageGrid
                attachments={attachments}
                onPreview={(idx) => onPreviewMessageImages?.(attachments, idx)}
              />
            </div>
          )}
          {hasText && (
            <div>
              {isSteer && (
                <span className="mr-1.5 text-[13px] font-medium" style={{ color: 'var(--accent-text)' }}>
                  Steer 插话 ·
                </span>
              )}
              {displayContent && (
                <span className="whitespace-pre-wrap break-words">{renderUserInline(displayContent)}</span>
              )}
            </div>
          )}
        </div>

        {canFork && (
          <div className="mt-1 flex items-center gap-2 pr-1 opacity-0 transition-opacity duration-150 group-hover:opacity-100 focus-within:opacity-100">
            <button
              type="button"
              onClick={() => forkAt(message)}
              className="eri-text-action inline-flex items-center gap-1 text-[12px]"
            >
              <GitFork size={12} />
              <span>从此处 Fork</span>
            </button>
          </div>
        )}
      </article>
    );
  }

  const steps = turnSteps && turnSteps.length > 0 ? turnSteps : [message];
  const summary = summarizeAssistantTurn(steps);
  const lastStep = summary.lastAssistant;
  const lastAssistantIdx = steps.lastIndexOf(lastStep);
  const isTurnStreaming = summary.isStreaming || isTurnActiveRun;
  const footerTarget = summary.lastCommittedAssistant ?? lastStep;
  const footerStepIdx = footerTarget ? steps.indexOf(footerTarget) : -1;
  const footerBlocked =
    forkBlockedFromStep !== undefined && (footerStepIdx < 0 || footerStepIdx >= forkBlockedFromStep);
  const canForkTurn =
    !isTurnStreaming &&
    canForkSession &&
    !footerBlocked &&
    Boolean(footerTarget) &&
    summary.unknownActions.length === 0 &&
    !messageBlocksFork(footerTarget);
  const showPerStepFork = canForkSession && summary.assistantSteps.length > 1;

  const durationText = formatDuration(summary.processDurationMs);
  const processHeaderLabel = isTurnStreaming
    ? summary.actionCount > 0
      ? `过程 · 已执行 ${summary.actionCount} 项操作${durationText ? ` · ${durationText}` : ''}`
      : `过程 · 进行中${durationText ? ` · ${durationText}` : ''}`
    : summary.actionCount > 0
      ? `过程 · ${summary.actionCount} 项操作${durationText ? ` · 用时 ${durationText}` : ''}`
      : `过程${durationText ? ` · 用时 ${durationText}` : ''}`;

  const renderStepActions = (step: Message) => {
    if (!step.actions || step.actions.length === 0 || !actionSession) return null;
    return (
      <TurnActionsList
        actions={step.actions}
        session={actionSession}
        theme={actionTheme}
        packs={actionPacks}
        enabledPacks={actionEnabledPacks}
      />
    );
  };

  const renderStepForkButton = (step: Message, stepIndex: number) => {
    if (!showPerStepFork || step.isStreaming || step === footerTarget) return null;
    if (forkBlockedFromStep !== undefined && stepIndex >= forkBlockedFromStep) return null;
    if (messageBlocksFork(step)) return null;
    const stepLabel = step.stepNumber > 0 ? `从第 ${step.stepNumber} 步 Fork` : '从此步 Fork';
    return (
      <div className="flex items-center pt-0.5 opacity-0 transition-opacity duration-150 group-hover/step:opacity-100 focus-within:opacity-100">
        <button
          type="button"
          onClick={() => forkAt(step)}
          title={stepLabel}
          className="eri-text-action inline-flex items-center gap-1 text-[11.5px] leading-4"
        >
          <GitFork size={12} />
          <span>{stepLabel}</span>
        </button>
      </div>
    );
  };

  const renderErrorBanner = (errText: string, key?: string) => (
    <div
      key={key}
      className="flex items-start gap-2 rounded-xl px-3.5 py-2.5 text-[13px]"
      style={{
        backgroundColor: 'var(--status-danger-bg)',
        border: '1px solid var(--status-danger-border)',
        color: 'var(--status-danger-text)',
      }}
      role="alert"
    >
      <AlertCircle size={14} className="mt-0.5 shrink-0" />
      <span className="min-w-0 break-words">{errText}</span>
    </div>
  );

  const hasRenderableBody =
    steps.some(
      (s) =>
        Boolean(s.thinking) ||
        Boolean(s.actions && s.actions.length > 0) ||
        Boolean(s.content) ||
        Boolean(s.errorMessage)
    );

  const processStepNodes: ReactNode[] = [];
  const mainFlowNodes: ReactNode[] = [];
  let hasMainFlowProse = false;

  for (let i = 0; i < steps.length; i += 1) {
    const step = steps[i];
    const stepKeyId = step.renderKey ?? step.id;

    if (step.role === 'user' && step.synthetic) {
      const noteNode = (
        <SyntheticNoteRow
          key={stepKeyId}
          source={step.syntheticSource}
          content={step.content}
        />
      );
      if (hasMainFlowProse || i >= lastAssistantIdx) {
        mainFlowNodes.push(noteNode);
      } else {
        processStepNodes.push(noteNode);
      }
      continue;
    }

    const isLastAssistant = i === lastAssistantIdx;
    const hasActions = Boolean(step.actions && step.actions.length > 0);
    const hasStepProcess = Boolean(step.thinking) || hasActions;
    // Keep non-tool prose (e.g. length_continue first half, completion_check main answer) in main flow.
    const isProcessTransitionText = !isLastAssistant && hasActions && Boolean(step.content);
    const isMainProseStep = Boolean(step.content) && (isLastAssistant || !hasActions);
    const isProcessError = !isLastAssistant && !isMainProseStep && Boolean(step.errorMessage);

    if (hasStepProcess || isProcessTransitionText || isProcessError) {
      processStepNodes.push(
        <div key={stepKeyId} className="group/step space-y-1.5">
          {step.thinking && (
            <ThinkingBlock
              durationSec={step.thinking.durationSec}
              content={step.thinking.content}
              isStreaming={step.isStreaming}
            />
          )}
          {renderStepActions(step)}
          {isProcessTransitionText && <MarkdownContent content={step.content} />}
          {isProcessError && step.errorMessage && renderErrorBanner(step.errorMessage)}
          {!isLastAssistant && !isMainProseStep && renderStepForkButton(step, i)}
        </div>
      );
    }

    if (isMainProseStep || (isLastAssistant && Boolean(step.errorMessage))) {
      hasMainFlowProse = true;
      if (!isLastAssistant) {
        mainFlowNodes.push(
          <div key={`prose:${stepKeyId}`} className="group/step space-y-1.5">
            {step.content && <MarkdownContent content={step.content} />}
            {step.errorMessage && renderErrorBanner(step.errorMessage)}
            {renderStepForkButton(step, i)}
          </div>
        );
      } else {
        if (step.content) {
          mainFlowNodes.push(<MarkdownContent key={`prose:${stepKeyId}`} content={step.content} />);
        }
        if (step.errorMessage) {
          mainFlowNodes.push(renderErrorBanner(step.errorMessage, `err:${stepKeyId}`));
        }
      }
    }
  }

  const showProcessToggle = summary.hasProcessOverview && processStepNodes.length > 0;

  return (
    <article
      className="group"
      data-streaming={isTurnStreaming ? 'true' : undefined}
      data-run-id={message.runId || undefined}
    >
      <div className="mb-2 flex items-baseline gap-3">
        <div className="flex min-w-0 items-center gap-2">
          <span
            className="text-[13.5px] font-semibold tracking-[-0.01em]"
            style={{ color: 'var(--text-primary)' }}
          >
            Eri
          </span>
          {summary.modelLabel && (
            <span
              className="truncate text-[12.5px]"
              style={{ color: 'var(--text-muted)' }}
            >
              {summary.modelLabel}
            </span>
          )}
          {isTurnStreaming && (
            <span
              className="inline-block h-1.5 w-1.5 shrink-0 rounded-full eri-pulse"
              style={{ backgroundColor: 'var(--accent-primary)' }}
              aria-label="正在流式输出"
            />
          )}
          {!isTurnStreaming && summary.terminalStopReason === 'aborted' && (
            <span className="text-[12px]" style={{ color: 'var(--text-muted)' }}>
              已中止
            </span>
          )}
          {!isTurnStreaming && summary.terminalStopReason === 'length' && (
            <span className="text-[12px]" style={{ color: 'var(--status-warning-text)' }}>
              已达长度上限
            </span>
          )}
        </div>
      </div>

      <div className="space-y-2.5">
        {processStepNodes.length > 0 && (
          <div
            data-turn-process={showProcessToggle ? 'true' : undefined}
            className="space-y-1.5"
          >
            {showProcessToggle && (
              <button
                type="button"
                data-testid="turn-process-toggle"
                onClick={() => setProcessExpanded((v) => !v)}
                aria-expanded={processExpanded}
                className="eri-disclosure-trigger-muted inline-flex items-center gap-1.5 rounded py-0.5 text-[12.5px] focus:outline-none focus-visible:ring-1 focus-visible:ring-[var(--border-focus)]"
              >
                <ChevronRight
                  size={12}
                  className="eri-chevron shrink-0"
                  style={{ transform: processExpanded ? 'rotate(90deg)' : 'rotate(0deg)' }}
                />
                <span className="tabular-nums">{processHeaderLabel}</span>
              </button>
            )}

            {(!showProcessToggle || processExpanded) && (
              <div className="space-y-1.5">{processStepNodes}</div>
            )}

            {showProcessToggle && !processExpanded && summary.unknownActions.length > 0 && (
              <div className="space-y-1.5">
                {summary.unknownActions.map((act) => (
                  <UnknownActionCard key={act.id} action={act} theme={actionTheme} />
                ))}
              </div>
            )}
          </div>
        )}

        {mainFlowNodes}

        {isTurnStreaming && !hasRenderableBody && (
          <p className="text-[13.5px]" style={{ color: 'var(--text-muted)' }}>
            正在生成回复...
          </p>
        )}
      </div>

      {!isTurnStreaming && footerTarget && (
        <div
          data-assistant-footer="true"
          className="mt-2 flex items-center gap-3 text-[12px] opacity-0 transition-opacity duration-150 group-hover:opacity-100 focus-within:opacity-100"
        >
          {canForkTurn && (
            <button
              type="button"
              onClick={() => forkAt(footerTarget)}
              className="eri-text-action inline-flex items-center gap-1"
            >
              <GitFork size={12} />
              <span>从此处 Fork</span>
            </button>
          )}
          <span className="tabular-nums" style={{ color: 'var(--text-muted)' }}>
            {footerTarget.timestamp}
            {durationText && summary.assistantSteps.length > 1 ? ` · ${durationText}` : ''}
            {summary.totalCostUsd !== null ? ` · $${summary.totalCostUsd.toFixed(4)}` : ''}
          </span>
        </div>
      )}
    </article>
  );
});

export function DialogueView() {
  const {
    theme,
    projects,
    sessions,
    activeSession,
    draftProjectId,
    activeMessages,
    selectSession,
    contextActionBusy,
    handoffSession,
    forkSessionAtMessage,
    forkSessionFromStep,
    packs,
    enabledPacks,
    initialLoading,
    sessionLoading,
    resyncing,
    isRunActive,
    activeStageMode,
    sessionWorkspaces,
    projectWorkspaces,
    openWorkspaceBinding,
  } = useWorkbench();

  const [forkDialogOpen, setForkDialogOpen] = useState(false);
  const [openModelMenuNonce, setOpenModelMenuNonce] = useState(0);
  const [lightbox, setLightbox] = useState<{ open: boolean; images: LightboxImageItem[]; index: number }>({
    open: false,
    images: [],
    index: 0,
  });
  const composerDropFilesRef = useRef<((files: File[]) => void) | null>(null);
  const stageDrop = useFileDropZone((files) => composerDropFilesRef.current?.(files));

  const handlePreviewMessageImages = useCallback((attachments: MessageAttachment[], index: number) => {
    if (attachments.length === 0) return;
    setLightbox({
      open: true,
      index,
      images: attachments.map((att, i) => ({
        src: att.src,
        alt: att.name || `消息图片 ${i + 1}`,
        mime: att.mime,
      })),
    });
  }, []);

  useEffect(() => {
    setForkDialogOpen(false);
  }, [activeSession.id]);

  const isDocked = activeStageMode !== 'dialogue';
  const scrollContainerRef = useRef<HTMLDivElement | null>(null);
  const scrollContentRef = useRef<HTMLDivElement | null>(null);
  const isNearBottomRef = useRef(true);
  const lastScrollTopRef = useRef(0);
  const streamScrollFrameRef = useRef<number | null>(null);

  const prevTurnsMapRef = useRef<Map<string, DialogueTurn>>(new Map());
  const dialogueTurns = useMemo(() => {
    const next = groupDialogueTurns(activeMessages, prevTurnsMapRef.current);
    const nextMap = new Map<string, DialogueTurn>();
    for (const turn of next) {
      nextMap.set(turn.key, turn);
    }
    prevTurnsMapRef.current = nextMap;
    return next;
  }, [activeMessages]);

  const stableEnabledPacksRef = useRef<Record<PackId, boolean> | undefined>(undefined);
  const stableEnabledPacks = useMemo<Record<PackId, boolean>>(() => {
    const next = (enabledPacks ?? {}) as Record<PackId, boolean>;
    const prev = stableEnabledPacksRef.current;
    if (prev) {
      const prevKeys = Object.keys(prev) as PackId[];
      const nextKeys = Object.keys(next) as PackId[];
      if (
        prevKeys.length === nextKeys.length &&
        nextKeys.every((key) => Boolean(prev[key]) === Boolean(next[key]))
      ) {
        return prev;
      }
    }
    const cloned = { ...next };
    stableEnabledPacksRef.current = cloned;
    return cloned;
  }, [enabledPacks]);
  const canForkSession = Boolean(activeSession.id);

  const hasStreamingDraft = activeMessages.some((m) => m.isStreaming);
  const hasStreamingDraftRef = useRef(hasStreamingDraft);
  useEffect(() => {
    hasStreamingDraftRef.current = hasStreamingDraft;
  }, [hasStreamingDraft]);
  const lastMsg = activeMessages.at(-1);

  const lastTurn = dialogueTurns.at(-1);
  const activeRunAttachedToLastTurn = Boolean(
    isRunActive &&
      !hasStreamingDraft &&
      lastTurn?.kind === 'assistant_turn' &&
      lastTurn.runId &&
      activeSession.activeRunId &&
      lastTurn.runId === activeSession.activeRunId
  );

  const cancelScheduledStreamScroll = useCallback(() => {
    if (streamScrollFrameRef.current !== null) {
      if (typeof globalThis.cancelAnimationFrame === 'function') {
        globalThis.cancelAnimationFrame(streamScrollFrameRef.current);
      }
      streamScrollFrameRef.current = null;
    }
  }, []);

  const scheduleStreamScrollToBottom = useCallback(() => {
    if (!isNearBottomRef.current) return;
    if (typeof globalThis.requestAnimationFrame !== 'function') {
      const el = scrollContainerRef.current;
      if (el) {
        el.scrollTop = el.scrollHeight;
        lastScrollTopRef.current = el.scrollTop;
      }
      return;
    }
    if (streamScrollFrameRef.current !== null) return;
    streamScrollFrameRef.current = globalThis.requestAnimationFrame(() => {
      streamScrollFrameRef.current = null;
      const el = scrollContainerRef.current;
      if (el && isNearBottomRef.current) {
        el.scrollTop = el.scrollHeight;
        lastScrollTopRef.current = el.scrollTop;
      }
    });
  }, []);

  useEffect(() => cancelScheduledStreamScroll, [cancelScheduledStreamScroll]);

  const handleScroll = () => {
    const el = scrollContainerRef.current;
    if (!el) return;
    const currentTop = el.scrollTop;
    const prevTop = lastScrollTopRef.current;
    const scrolledUp = currentTop < prevTop - 1;
    const scrolledDown = currentTop > prevTop + 1;
    lastScrollTopRef.current = currentTop;
    const distanceFromBottom = el.scrollHeight - currentTop - el.clientHeight;
    if (scrolledUp && distanceFromBottom > 2) {
      isNearBottomRef.current = false;
      cancelScheduledStreamScroll();
    } else if (
      !scrolledUp &&
      distanceFromBottom < 120 &&
      (isNearBottomRef.current || scrolledDown || distanceFromBottom <= 2)
    ) {
      isNearBottomRef.current = true;
    }
  };

  const firstForkBlockingIndex = useMemo(
    () => activeMessages.findIndex(messageBlocksFork),
    [activeMessages]
  );

  const contextExhaustedError = useMemo(() => {
    if (isRunActive) return null;
    if (activeSession.latestRunStatus !== undefined) {
      return activeSession.latestRunStatus === 'failed' &&
        isContextExhaustedMessage(activeSession.latestRunErrorMessage)
        ? activeSession.latestRunErrorMessage!
        : null;
    }
    if (isContextExhaustedMessage(activeSession.latestRunErrorMessage)) {
      return activeSession.latestRunErrorMessage!;
    }
    if (lastTurn?.kind === 'assistant_turn') {
      const lastErr = lastTurn.steps.at(-1)?.errorMessage;
      if (isContextExhaustedMessage(lastErr)) return lastErr!;
    }
    return null;
  }, [
    isRunActive,
    activeSession.latestRunStatus,
    activeSession.latestRunErrorMessage,
    lastTurn,
  ]);

  const prevSessionIdRef = useRef<string | null>(null);
  const prevMessageCountRef = useRef(activeMessages.length);
  const prevRunActiveRef = useRef(isRunActive);
  const prevHasStreamingDraftRef = useRef(hasStreamingDraft);
  const prevLastMsgRef = useRef<Message | undefined>(lastMsg);
  const prevContextExhaustedRef = useRef<string | null>(contextExhaustedError);
  const pendingBottomScrollSessionRef = useRef<string | null>(activeSession.id || null);

  useEffect(() => {
    const el = scrollContainerRef.current;
    const isInitialMount = prevSessionIdRef.current === null;
    const sessionChanged = !isInitialMount && prevSessionIdRef.current !== activeSession.id;
    const messageAppended =
      !isInitialMount && !sessionChanged && activeMessages.length > prevMessageCountRef.current;
    const runStarted = !prevRunActiveRef.current && isRunActive;
    const streamConverged =
      !isInitialMount &&
      !sessionChanged &&
      prevHasStreamingDraftRef.current &&
      !hasStreamingDraft &&
      activeMessages.length >= prevMessageCountRef.current;
    const lastMsgUpdated =
      !isInitialMount &&
      !sessionChanged &&
      lastMsg !== undefined &&
      lastMsg !== prevLastMsgRef.current;
    const exhaustedAppeared =
      !isInitialMount &&
      !sessionChanged &&
      !prevContextExhaustedRef.current &&
      Boolean(contextExhaustedError);

    prevSessionIdRef.current = activeSession.id;
    prevMessageCountRef.current = activeMessages.length;
    prevRunActiveRef.current = isRunActive;
    prevHasStreamingDraftRef.current = hasStreamingDraft;
    prevLastMsgRef.current = lastMsg;
    prevContextExhaustedRef.current = contextExhaustedError;

    if (sessionChanged) {
      pendingBottomScrollSessionRef.current = activeSession.id || null;
      cancelScheduledStreamScroll();
    }

    if (!el) return;

    const needsSessionBottomSnap =
      Boolean(activeSession.id) &&
      pendingBottomScrollSessionRef.current === activeSession.id;

    if (needsSessionBottomSnap) {
      if (initialLoading || sessionLoading) {
        return;
      }
      pendingBottomScrollSessionRef.current = null;
      cancelScheduledStreamScroll();
      el.scrollTop = el.scrollHeight;
      lastScrollTopRef.current = el.scrollTop;
      isNearBottomRef.current = true;
      return;
    }

    if (sessionChanged) {
      el.scrollTop = 0;
      lastScrollTopRef.current = 0;
      isNearBottomRef.current = true;
    } else if (hasStreamingDraft && (messageAppended || runStarted)) {
      isNearBottomRef.current = true;
      scheduleStreamScrollToBottom();
    } else if (messageAppended || runStarted) {
      cancelScheduledStreamScroll();
      isNearBottomRef.current = true;
      el.scrollTo({ top: el.scrollHeight, behavior: 'smooth' });
    } else if (
      (hasStreamingDraft || streamConverged || lastMsgUpdated || exhaustedAppeared) &&
      isNearBottomRef.current
    ) {
      scheduleStreamScrollToBottom();
    }
  }, [
    activeMessages.length,
    lastMsg,
    hasStreamingDraft,
    isRunActive,
    contextExhaustedError,
    activeSession.id,
    initialLoading,
    sessionLoading,
    cancelScheduledStreamScroll,
    scheduleStreamScrollToBottom,
  ]);

  useEffect(() => {
    const contentEl = scrollContentRef.current;
    const containerEl = scrollContainerRef.current;
    if (!contentEl || !containerEl || typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(() => {
      if (hasStreamingDraftRef.current && isNearBottomRef.current) {
        scheduleStreamScrollToBottom();
      }
    });
    observer.observe(contentEl);
    return () => {
      observer.disconnect();
      cancelScheduledStreamScroll();
    };
  }, [scheduleStreamScrollToBottom, cancelScheduledStreamScroll]);

  const emptyMarkSrc =
    theme === 'dark' ? '/brand/svg/eri-icon-macos.svg' : '/brand/svg/eri-mark.svg';

  const isEmptyState = activeMessages.length === 0 && !isRunActive;
  const targetProjectId = activeSession.id
    ? activeSession.projectId
    : draftProjectId || activeSession.projectId;
  const targetProject = targetProjectId
    ? projects.find((p) => p.id === targetProjectId)
    : undefined;

  const hasForkBoundary =
    activeSession.forkedUpToSeq !== undefined || activeSession.forkedFromStep !== undefined;
  const firstMsgIsHandoff = Boolean(
    activeMessages[0]?.role === 'user' &&
      activeMessages[0]?.synthetic &&
      activeMessages[0]?.syntheticSource === 'handoff'
  );
  const isHandoffOrigin =
    !hasForkBoundary &&
    (Boolean(activeSession.handoffParentSessionId) ||
      (Boolean(activeSession.parentSessionId) && firstMsgIsHandoff));
  const originParentId = isHandoffOrigin
    ? activeSession.handoffParentSessionId || activeSession.parentSessionId
    : activeSession.parentSessionId;
  const parentSession = originParentId
    ? sessions.find((s) => s.id === originParentId)
    : undefined;
  const hasForkOrigin = isHandoffOrigin || hasForkBoundary || Boolean(activeSession.parentSessionId);

  const renderForkOriginText = () => {
    if (isHandoffOrigin) {
      if (parentSession) {
        return (
          <>
            <span>交接自</span>
            <button
              type="button"
              onClick={() => selectSession(parentSession.id)}
              className="eri-text-action-accent font-medium"
            >
              「{parentSession.title}」
            </button>
          </>
        );
      }
      return <span>交接自历史会话</span>;
    }

    const boundary =
      activeSession.forkedUpToSeq !== undefined
        ? `消息 #${activeSession.forkedUpToSeq}`
        : activeSession.forkedFromStep !== undefined
          ? `Step #${activeSession.forkedFromStep}`
          : '历史节点';

    if (parentSession) {
      return (
        <>
          <span>Fork 自</span>
          <button
            type="button"
            onClick={() => selectSession(parentSession.id)}
            className="eri-text-action-accent font-medium"
          >
            「{parentSession.title}」
          </button>
          <span>· {boundary}</span>
        </>
      );
    }
    return <span>Fork 自历史会话 · {boundary}</span>;
  };

  const activeWorkspaceStatus = activeSession.id
    ? (sessionWorkspaces?.[activeSession.id] ?? activeSession.workspaceStatus)
    : targetProjectId
      ? (projectWorkspaces?.[targetProjectId] ?? activeSession.workspaceStatus)
      : undefined;

  const isDedicatedMissing =
    activeWorkspaceStatus?.blocking_reason === 'dedicated_workspace_missing' ||
    activeSession.bindingMode === 'worktree_missing';
  const isProjectDirMissing =
    !isDedicatedMissing &&
    (activeWorkspaceStatus?.blocking_reason === 'workspace_missing' ||
      activeSession.bindingMode === 'workspace_missing');
  const missingWorkspacePath =
    activeWorkspaceStatus?.root_path ||
    activeWorkspaceStatus?.binding?.root_path ||
    activeSession.worktreePath ||
    activeSession.localDir ||
    '';

  return (
    <div
      data-testid="dialogue-stage"
      {...stageDrop.handlers}
      className="flex h-full w-full flex-col overflow-hidden"
      style={{ backgroundColor: 'var(--bg-canvas)' }}
    >
      {(hasForkOrigin || isDedicatedMissing || isProjectDirMissing) && (
        <div
          className={`shrink-0 overflow-y-auto eri-hairline-b ${
            isDocked ? 'px-4 py-2' : 'px-6 py-2'
          }`}
          style={{
            backgroundColor: 'var(--bg-panel)',
            scrollbarGutter: 'stable',
          }}
        >
          <div
            className={`flex flex-wrap items-center justify-between gap-2 text-[12.5px] ${
              isDocked ? 'w-full' : 'mx-auto w-full max-w-[720px]'
            }`}
          >
            {hasForkOrigin && (
              <div
                className="flex items-center gap-1.5"
                style={{ color: 'var(--text-secondary)' }}
              >
                {isHandoffOrigin ? (
                  <ArrowRightLeft size={12} style={{ color: 'var(--accent-text)' }} />
                ) : (
                  <GitFork size={12} style={{ color: 'var(--accent-text)' }} />
                )}
                {renderForkOriginText()}
              </div>
            )}

            {(isDedicatedMissing || isProjectDirMissing) && (
              <div
                data-testid="workspace-missing-notice"
                className="flex min-w-0 flex-1 flex-wrap items-center justify-between gap-x-3 gap-y-1"
              >
                <div
                  className="flex min-w-0 items-center gap-1.5"
                  style={{ color: 'var(--status-warning-text)' }}
                >
                  <AlertCircle size={14} className="shrink-0" />
                  <span className="min-w-0 break-words">
                    {isDedicatedMissing ? (
                      <>
                        会话专用目录{' '}
                        {missingWorkspacePath && (
                          <code className="font-mono text-[12px]">{missingWorkspacePath}</code>
                        )}{' '}
                        在磁盘缺失，已拒绝静默回退至默认目录
                      </>
                    ) : (
                      <>
                        项目默认目录{' '}
                        {missingWorkspacePath && (
                          <code className="font-mono text-[12px]">{missingWorkspacePath}</code>
                        )}{' '}
                        在磁盘缺失或不可访问
                      </>
                    )}
                  </span>
                </div>
                {openWorkspaceBinding && (
                  <button
                    type="button"
                    onClick={() =>
                      openWorkspaceBinding({
                        scope: isDedicatedMissing ? 'session' : 'project',
                        projectId: targetProjectId || undefined,
                        sessionId: activeSession.id || undefined,
                      })
                    }
                    className="eri-text-action-accent shrink-0 text-[12px] font-medium"
                  >
                    {isDedicatedMissing ? '重绑或解绑目录' : '重新绑定目录'}
                  </button>
                )}
              </div>
            )}
          </div>
        </div>
      )}

      <div className="relative flex min-h-0 flex-1 flex-col overflow-hidden">
        <div
          aria-hidden="true"
          className="eri-scroll-edge-top pointer-events-none absolute inset-x-0 top-0 z-10 h-3.5"
        />
        <div
          ref={scrollContainerRef}
          onScroll={handleScroll}
          className={`flex min-h-0 flex-1 flex-col overflow-y-auto ${
            isDocked ? 'px-4 py-6' : 'px-6 py-8'
          }`}
          style={{ scrollbarGutter: 'stable' }}
        >
          <div
            ref={scrollContentRef}
            data-flip-stage="true"
            className={
              isEmptyState
                ? isDocked
                  ? 'flex w-full flex-1 flex-col items-center justify-center pb-16 text-center'
                  : 'mx-auto flex w-full max-w-[720px] flex-1 flex-col items-center justify-center pb-24 text-center'
                : isDocked
                  ? 'w-full space-y-6'
                  : 'mx-auto w-full max-w-[720px] space-y-8'
            }
          >
            {isEmptyState ? (
              initialLoading || sessionLoading ? (
                <div className="space-y-2">
                  <p className="text-[13.5px]" style={{ color: 'var(--text-muted)' }}>
                    正在同步会话历史...
                  </p>
                </div>
              ) : (
                <div
                  data-empty-state="welcome"
                  className="flex flex-col items-center space-y-5 text-center"
                >
                  <img
                    src={emptyMarkSrc}
                    alt="Eri"
                    width={136}
                    height={136}
                    className="h-[136px] w-[136px] select-none bg-transparent object-contain"
                    draggable={false}
                  />
                  <div className="space-y-2">
                    <p
                      className="text-[22px] font-medium leading-snug tracking-[-0.02em]"
                      style={{ color: 'var(--text-primary)' }}
                    >
                      今天想做点什么？
                    </p>
                    {targetProject && (
                      <p
                        className="max-w-[460px] truncate text-[13px]"
                        style={{ color: 'var(--text-muted)' }}
                        title={targetProject.name}
                      >
                        归属项目 · {targetProject.name}
                      </p>
                    )}
                  </div>
                </div>
              )
            ) : (
              <>
                {dialogueTurns.map((turn, idx) => {
                  if (turn.kind === 'assistant_turn') {
                    const hasActions = turn.steps.some((s) => Boolean(s.actions && s.actions.length > 0));
                    const isActiveAttached =
                      activeRunAttachedToLastTurn && idx === dialogueTurns.length - 1;
                    let forkBlockedFromStep: number | undefined;
                    if (firstForkBlockingIndex >= 0) {
                      const firstStepIdx = activeMessages.indexOf(turn.steps[0]);
                      if (firstStepIdx >= firstForkBlockingIndex) {
                        forkBlockedFromStep = 0;
                      } else if (firstStepIdx >= 0 && firstStepIdx + turn.steps.length > firstForkBlockingIndex) {
                        forkBlockedFromStep = firstForkBlockingIndex - firstStepIdx;
                      }
                    }
                    return (
                      <MessageTurnView
                        key={turn.key}
                        message={turn.primary}
                        turnSteps={turn.steps.length > 1 ? turn.steps : undefined}
                        isTurnActiveRun={isActiveAttached}
                        canForkSession={canForkSession}
                        forkBlockedFromStep={forkBlockedFromStep}
                        actionSession={hasActions ? activeSession : undefined}
                        actionTheme={hasActions ? theme : undefined}
                        actionPacks={hasActions ? packs : undefined}
                        actionEnabledPacks={hasActions ? stableEnabledPacks : undefined}
                        forkSessionAtMessage={forkSessionAtMessage}
                        forkSessionFromStep={forkSessionFromStep}
                      />
                    );
                  }
                  const msgIdx = firstForkBlockingIndex >= 0 ? activeMessages.indexOf(turn.message) : -1;
                  return (
                    <MessageTurnView
                      key={turn.key}
                      message={turn.message}
                      canForkSession={canForkSession}
                      forkBlockedFromStep={
                        firstForkBlockingIndex >= 0 && msgIdx >= firstForkBlockingIndex ? 0 : undefined
                      }
                      onPreviewMessageImages={handlePreviewMessageImages}
                      forkSessionAtMessage={forkSessionAtMessage}
                      forkSessionFromStep={forkSessionFromStep}
                    />
                  );
                })}

                {isRunActive && !hasStreamingDraft && !activeRunAttachedToLastTurn && (
                  <article className="space-y-1.5" data-running-indicator="true">
                    <div className="flex items-center gap-2">
                      <span
                        className="text-[13.5px] font-semibold tracking-[-0.01em]"
                        style={{ color: 'var(--text-primary)' }}
                      >
                        Eri
                      </span>
                      <span
                        className="inline-block h-1.5 w-1.5 rounded-full eri-pulse"
                        style={{ backgroundColor: 'var(--accent-primary)' }}
                      />
                    </div>
                    <p className="text-[13.5px]" style={{ color: 'var(--text-muted)' }}>
                      {resyncing
                        ? '正在重新同步当前运行步骤，等待本步落盘收敛...'
                        : '正在处理请求...'}
                    </p>
                  </article>
                )}
                {contextExhaustedError && (
                  <ContextExhaustedCard
                    errorMessage={contextExhaustedError}
                    theme={theme}
                    busyAction={contextActionBusy}
                    onHandoff={() => void handoffSession?.()}
                    onOpenFork={() => setForkDialogOpen(true)}
                    onSwitchModel={() => setOpenModelMenuNonce((n) => n + 1)}
                  />
                )}
              </>
            )}
          </div>
        </div>
        <div
          aria-hidden="true"
          className="eri-scroll-edge-bottom pointer-events-none absolute inset-x-0 bottom-0 z-10 h-4"
        />
      </div>

      <ComposerBar
        isDocked={isDocked}
        onOpenForkDialog={() => setForkDialogOpen(true)}
        openModelMenuNonce={openModelMenuNonce}
        stageDraggingFiles={stageDrop.dragging}
        onStageDragReset={stageDrop.reset}
        dropFilesHandlerRef={composerDropFilesRef}
      />

      <ImageLightboxDialog
        open={lightbox.open}
        images={lightbox.images}
        index={lightbox.index}
        onIndexChange={(index) => setLightbox((prev) => ({ ...prev, index }))}
        onOpenChange={(open) => setLightbox((prev) => ({ ...prev, open }))}
      />

      <ForkSessionDialog
        open={forkDialogOpen}
        onOpenChange={setForkDialogOpen}
        sessionTitle={activeSession.title}
        messages={activeMessages}
        busy={contextActionBusy === 'fork'}
        onFork={async (msg) => {
          if (forkSessionAtMessage) {
            return forkSessionAtMessage(msg);
          }
          return forkSessionFromStep(msg.stepNumber);
        }}
      />
    </div>
  );
}
