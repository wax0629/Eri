import { memo, useCallback, useEffect, useMemo, useRef, type ReactNode } from 'react';
import { AlertCircle, GitFork } from 'lucide-react';
import {
  useWorkbench,
  type Message,
  type PackDefinition,
  type PackId,
  type Session,
  type ThemeMode,
} from '../../types/eri';
import { MarkdownContent } from './MarkdownContent';
import { ThinkingBlock, TurnActionsList } from './ActionBlocks';
import { ComposerBar } from './ComposerBar';

/**
 * 用户气泡内联代码解析：将 `...` 片段渲染为克制的等宽小标签，其余保持原样换行。
 * 不走完整 Markdown，避免用户随手输入的 * _ # 被误解析。
 */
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
  canForkSession: boolean;
  actionSession?: Session;
  actionTheme?: ThemeMode;
  actionPacks?: PackDefinition[];
  actionEnabledPacks?: Record<PackId, boolean>;
  forkSessionAtMessage?: (message: Message) => Promise<Session | null>;
  forkSessionFromStep: (stepNumber: number) => Session | Promise<Session | null>;
}

export const MessageTurnView = memo(function MessageTurnView({
  message,
  canForkSession,
  actionSession,
  actionTheme,
  actionPacks,
  actionEnabledPacks,
  forkSessionAtMessage,
  forkSessionFromStep,
}: MessageTurnViewProps) {
  const isUser = message.role === 'user';

  const handleFork = () => {
    if (forkSessionAtMessage) {
      void forkSessionAtMessage(message);
    } else {
      void forkSessionFromStep(message.stepNumber);
    }
  };

  const canFork = !message.isStreaming && canForkSession;

  const isSteer =
    isUser &&
    (message.content.startsWith('[插话引导]') ||
      message.content.startsWith('[Steer') ||
      message.content.startsWith('**[Steer Injected Mid-Run]**'));

  const displayContent = isSteer
    ? message.content
        .replace('[插话引导]', '')
        .replace(/^\[Steer[^\]]*\]/, '')
        .replace('**[Steer Injected Mid-Run]**', '')
        .trim()
    : message.content;

  /* 用户提问：克制冷灰雾底块，右对齐，悬停显示轻量「从此处 Fork」 */
  if (isUser) {
    return (
      <article className="group flex flex-col items-end">
        <div
          className="max-w-[84%] rounded-2xl px-4 py-2.5 text-[15px] leading-[1.72]"
          style={{
            backgroundColor: 'var(--bg-subtle)',
            color: 'var(--text-primary)',
          }}
        >
          {isSteer && (
            <span
              className="mr-1.5 text-[13px] font-medium"
              style={{ color: 'var(--accent-text)' }}
            >
              Steer 插话 ·
            </span>
          )}
          <span className="whitespace-pre-wrap break-words">
            {renderUserInline(displayContent)}
          </span>
        </div>

        {canFork && (
          <div className="mt-1 flex items-center gap-2 pr-1 opacity-0 transition-opacity duration-150 group-hover:opacity-100 focus-within:opacity-100">
            <button
              type="button"
              onClick={handleFork}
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

  /* 严格遵守 #5 §3.2 #6：unknown 或 cost_usd == null 时绝不渲染 $0.0000 */
  const hasKnownCost =
    message.metrics?.costStatus !== 'unknown' &&
    typeof message.metrics?.costUsd === 'number' &&
    Number.isFinite(message.metrics.costUsd);

  const hasRenderableBody =
    Boolean(message.thinking) ||
    Boolean(message.actions && message.actions.length > 0) ||
    Boolean(message.content) ||
    Boolean(message.errorMessage);

  /* 助手回复：去除左侧小头像与 pl-8 缩进，正文与底部输入框左右边缘 0px 严丝合缝对齐 */
  return (
    <article className="group" data-streaming={message.isStreaming ? 'true' : undefined}>
      <div className="mb-2 flex items-baseline gap-3">
        <div className="flex items-center gap-2 min-w-0">
          <span
            className="text-[13.5px] font-semibold tracking-[-0.01em]"
            style={{ color: 'var(--text-primary)' }}
          >
            Eri
          </span>
          {message.modelLabel && (
            <span
              className="truncate text-[12.5px]"
              style={{ color: 'var(--text-muted)' }}
            >
              {message.modelLabel}
            </span>
          )}
          {message.isStreaming && (
            <span
              className="inline-block h-1.5 w-1.5 rounded-full eri-pulse shrink-0"
              style={{ backgroundColor: 'var(--accent-primary)' }}
              aria-label="正在流式输出"
            />
          )}
          {!message.isStreaming && message.stopReason === 'aborted' && (
            <span className="text-[12px]" style={{ color: 'var(--text-muted)' }}>
              已中止
            </span>
          )}
          {!message.isStreaming && message.stopReason === 'length' && (
            <span className="text-[12px]" style={{ color: 'var(--status-warning-text)' }}>
              已达长度上限
            </span>
          )}
        </div>
      </div>

      <div className="space-y-2.5">
        {message.thinking && (
          <ThinkingBlock
            durationSec={message.thinking.durationSec}
            content={message.thinking.content}
            isStreaming={message.isStreaming}
          />
        )}

        {message.actions && message.actions.length > 0 && actionSession && (
          <TurnActionsList
            actions={message.actions}
            session={actionSession}
            theme={actionTheme}
            packs={actionPacks}
            enabledPacks={actionEnabledPacks}
          />
        )}

        {message.content && <MarkdownContent content={message.content} />}

        {message.isStreaming && !hasRenderableBody && (
          <p className="text-[13.5px]" style={{ color: 'var(--text-muted)' }}>
            正在生成回复...
          </p>
        )}

        {message.errorMessage && (
          <div
            className="flex items-start gap-2 rounded-xl px-3.5 py-2.5 text-[13px]"
            style={{
              backgroundColor: 'var(--status-danger-bg)',
              border: '1px solid var(--status-danger-border)',
              color: 'var(--status-danger-text)',
            }}
            role="alert"
          >
            <AlertCircle size={14} className="mt-0.5 shrink-0" />
            <span className="min-w-0 break-words">{message.errorMessage}</span>
          </div>
        )}
      </div>

      {!message.isStreaming && (
        <div
          data-assistant-footer="true"
          className="mt-2 flex items-center gap-3 text-[12px] opacity-0 transition-opacity duration-150 group-hover:opacity-100 focus-within:opacity-100"
        >
          {canFork && (
            <button
              type="button"
              onClick={handleFork}
              className="eri-text-action inline-flex items-center gap-1"
            >
              <GitFork size={12} />
              <span>从此处 Fork</span>
            </button>
          )}
          <span className="tabular-nums" style={{ color: 'var(--text-muted)' }}>
            {message.timestamp}
            {hasKnownCost && message.metrics?.costUsd != null
              ? ` · $${message.metrics.costUsd.toFixed(4)}`
              : ''}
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

  const isDocked = activeStageMode !== 'dialogue';
  const scrollContainerRef = useRef<HTMLDivElement | null>(null);
  const scrollContentRef = useRef<HTMLDivElement | null>(null);
  const isNearBottomRef = useRef(true);
  const lastScrollTopRef = useRef(0);
  const streamScrollFrameRef = useRef<number | null>(null);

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

  /*
   * 滚动跟随策略：
   * - 切入已有会话（含首次挂载打开已有会话或异步历史加载完成）时，自动直达底部查看最新消息；
   * - 同一会话追加新消息或运行启动时，平滑滚动到底部；
   * - 流式增量、流式收敛落盘、末尾消息更新及内容增高期间，合并至单次 requestAnimationFrame 跟随，避免逐 token 强制同步回流。
   */
  const prevSessionIdRef = useRef<string | null>(null);
  const prevMessageCountRef = useRef(activeMessages.length);
  const prevRunActiveRef = useRef(isRunActive);
  const prevHasStreamingDraftRef = useRef(hasStreamingDraft);
  const prevLastMsgRef = useRef<Message | undefined>(lastMsg);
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

    prevSessionIdRef.current = activeSession.id;
    prevMessageCountRef.current = activeMessages.length;
    prevRunActiveRef.current = isRunActive;
    prevHasStreamingDraftRef.current = hasStreamingDraft;
    prevLastMsgRef.current = lastMsg;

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
    } else if ((hasStreamingDraft || streamConverged || lastMsgUpdated) && isNearBottomRef.current) {
      scheduleStreamScrollToBottom();
    }
  }, [
    activeMessages.length,
    lastMsg,
    hasStreamingDraft,
    isRunActive,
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
    : (draftProjectId || activeSession.projectId);
  const targetProject = targetProjectId
    ? projects.find((p) => p.id === targetProjectId)
    : undefined;

  const parentSession = activeSession.parentSessionId
    ? sessions.find((s) => s.id === activeSession.parentSessionId)
    : undefined;
  const hasForkOrigin =
    activeSession.forkedUpToSeq !== undefined ||
    activeSession.forkedFromStep !== undefined ||
    Boolean(activeSession.parentSessionId);

  const renderForkOriginText = () => {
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
      className="flex h-full w-full flex-col overflow-hidden"
      style={{ backgroundColor: 'var(--bg-canvas)' }}
    >
      {/* 分叉来源或已绑定目录磁盘缺失提示（1px 细线分隔，零粗左边框，同步 scrollbarGutter: 'stable' 保持中轴锁定） */}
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
                <GitFork size={12} style={{ color: 'var(--accent-text)' }} />
                {renderForkOriginText()}
              </div>
            )}

            {(isDedicatedMissing || isProjectDirMissing) && (
              <div
                data-testid="workspace-missing-notice"
                className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 flex-1 min-w-0"
              >
                <div
                  className="flex items-center gap-1.5 min-w-0"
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

      {/* 主对话阅读流（scrollbarGutter: 'stable' 与底部 ComposerBar 像素级对齐，上下边缘极淡实色渐隐） */}
      <div className="relative flex-1 min-h-0 flex flex-col overflow-hidden">
        <div
          aria-hidden="true"
          className="eri-scroll-edge-top pointer-events-none absolute inset-x-0 top-0 z-10 h-3.5"
        />
        <div
          ref={scrollContainerRef}
          onScroll={handleScroll}
          className={`flex-1 min-h-0 overflow-y-auto flex flex-col ${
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
                  ? 'w-full flex-1 flex flex-col items-center justify-center pb-16 text-center'
                  : 'mx-auto w-full max-w-[720px] flex-1 flex flex-col items-center justify-center pb-24 text-center'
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
                  className="flex flex-col items-center text-center space-y-5"
                >
                    <img
                      src={emptyMarkSrc}
                      alt="Eri"
                      width={136}
                      height={136}
                      className="h-[136px] w-[136px] object-contain bg-transparent select-none"
                      draggable={false}
                    />
                  <div className="space-y-2">
                    <p
                      className="text-[22px] font-medium tracking-[-0.02em] leading-snug"
                      style={{ color: 'var(--text-primary)' }}
                    >
                      今天想做点什么？
                    </p>
                    {targetProject && (
                      <p
                        className="text-[13px] max-w-[460px] truncate"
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
                {activeMessages.map((msg) => {
                  const hasActions = Boolean(msg.actions && msg.actions.length > 0);
                  return (
                    <MessageTurnView
                      key={msg.renderKey ?? msg.id}
                      message={msg}
                      canForkSession={canForkSession}
                      actionSession={hasActions ? activeSession : undefined}
                      actionTheme={hasActions ? theme : undefined}
                      actionPacks={hasActions ? packs : undefined}
                      actionEnabledPacks={hasActions ? stableEnabledPacks : undefined}
                      forkSessionAtMessage={forkSessionAtMessage}
                      forkSessionFromStep={forkSessionFromStep}
                    />
                  );
                })}

                {isRunActive && !hasStreamingDraft && (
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
              </>
            )}
          </div>
        </div>
        <div
          aria-hidden="true"
          className="eri-scroll-edge-bottom pointer-events-none absolute inset-x-0 bottom-0 z-10 h-4"
        />
      </div>

      {/* 底部输入区 */}
      <ComposerBar isDocked={isDocked} />
    </div>
  );
}
