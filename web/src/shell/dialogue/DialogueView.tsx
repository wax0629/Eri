import { useEffect, useRef, type ReactNode } from 'react';
import { AlertCircle, GitFork, SlidersHorizontal } from 'lucide-react';
import { useWorkbench, type Message } from '../../types/eri';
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

function MessageTurnView({ message }: { message: Message }) {
  const { activeSession, forkSessionAtMessage, forkSessionFromStep } = useWorkbench();
  const isUser = message.role === 'user';

  const handleFork = () => {
    if (forkSessionAtMessage) {
      void forkSessionAtMessage(message);
    } else {
      void forkSessionFromStep(message.stepNumber);
    }
  };

  const canFork = !message.isStreaming && Boolean(activeSession.id);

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
              <GitFork size={11} />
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
      <div className="mb-2 flex items-baseline justify-between gap-3">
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

        {!message.isStreaming && (
          <div className="flex items-center gap-3 shrink-0 text-[12px] opacity-0 transition-opacity duration-150 group-hover:opacity-100 focus-within:opacity-100">
            <span className="tabular-nums" style={{ color: 'var(--text-muted)' }}>
              {message.timestamp}
              {hasKnownCost && message.metrics?.costUsd != null
                ? ` · $${message.metrics.costUsd.toFixed(4)}`
                : ''}
            </span>
            {canFork && (
              <button
                type="button"
                onClick={handleFork}
                className="eri-text-action inline-flex items-center gap-1"
              >
                <GitFork size={11.5} />
                <span>从此处 Fork</span>
              </button>
            )}
          </div>
        )}
      </div>

      <div className="space-y-2.5">
        {message.thinking && (
          <ThinkingBlock
            durationSec={message.thinking.durationSec}
            content={message.thinking.content}
            isStreaming={message.isStreaming}
          />
        )}

        {message.actions && message.actions.length > 0 && (
          <TurnActionsList actions={message.actions} session={activeSession} />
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
    </article>
  );
}

export function DialogueView() {
  const {
    theme,
    models,
    projects,
    sessions,
    activeSession,
    draftProjectId,
    activeMessages,
    selectSession,
    openSettings,
    initialLoading,
    sessionLoading,
    resyncing,
    isRunActive,
    activeStageMode,
  } = useWorkbench();

  const isDocked = activeStageMode !== 'dialogue';
  const scrollContainerRef = useRef<HTMLDivElement | null>(null);
  const scrollContentRef = useRef<HTMLDivElement | null>(null);
  const isNearBottomRef = useRef(true);

  const hasStreamingDraft = activeMessages.some((m) => m.isStreaming);
  const lastMsg = activeMessages.at(-1);
  const streamSignature = lastMsg
    ? `${lastMsg.content.length}:${lastMsg.thinking?.content.length ?? 0}:${lastMsg.actions?.length ?? 0}:${(lastMsg.actions ?? []).reduce((sum, a) => sum + (a.outputPreview?.length ?? 0) + a.argsSummary.length, 0)}`
    : '';

  const handleScroll = () => {
    const el = scrollContainerRef.current;
    if (!el) return;
    isNearBottomRef.current = el.scrollHeight - el.scrollTop - el.clientHeight < 120;
  };

  /*
   * 仅在「同一会话追加新消息 / 流式增量（含思考与工具展开）」或「运行启动」时滚动到底部；
   * 首次挂载与切换视图停靠时不强制滚动，切换会话时回到顶部。
   */
  const prevSessionIdRef = useRef(activeSession.id);
  const prevMessageCountRef = useRef(activeMessages.length);
  const prevRunActiveRef = useRef(isRunActive);

  useEffect(() => {
    const el = scrollContainerRef.current;
    const sessionChanged = prevSessionIdRef.current !== activeSession.id;
    const messageAppended =
      !sessionChanged && activeMessages.length > prevMessageCountRef.current;
    const runStarted = !prevRunActiveRef.current && isRunActive;

    prevSessionIdRef.current = activeSession.id;
    prevMessageCountRef.current = activeMessages.length;
    prevRunActiveRef.current = isRunActive;

    if (!el) return;
    if (sessionChanged) {
      el.scrollTop = 0;
      isNearBottomRef.current = el.scrollHeight - el.clientHeight < 120;
    } else if (messageAppended || runStarted) {
      isNearBottomRef.current = true;
      el.scrollTo({ top: el.scrollHeight, behavior: 'smooth' });
    } else if (hasStreamingDraft && isNearBottomRef.current) {
      el.scrollTop = el.scrollHeight;
    }
  }, [activeMessages.length, streamSignature, hasStreamingDraft, isRunActive, activeSession.id]);

  useEffect(() => {
    const contentEl = scrollContentRef.current;
    const containerEl = scrollContainerRef.current;
    if (!contentEl || !containerEl || typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(() => {
      if (hasStreamingDraft && isNearBottomRef.current) {
        containerEl.scrollTop = containerEl.scrollHeight;
      }
    });
    observer.observe(contentEl);
    return () => observer.disconnect();
  }, [hasStreamingDraft]);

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

  return (
    <div
      className="flex h-full w-full flex-col overflow-hidden"
      style={{ backgroundColor: 'var(--bg-canvas)' }}
    >
      {/* 分叉来源或独立 Worktree 缺失提示（同步 scrollbarGutter: 'stable' 保持水平中轴锁定） */}
      {(hasForkOrigin || activeSession.bindingMode === 'worktree_missing') && (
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
                <GitFork size={13} style={{ color: 'var(--accent-text)' }} />
                {renderForkOriginText()}
              </div>
            )}

            {activeSession.bindingMode === 'worktree_missing' && (
              <div
                className="flex items-center gap-1.5"
                style={{ color: 'var(--status-danger-text)' }}
              >
                <AlertCircle size={13} className="shrink-0" />
                <span>
                  独立 Worktree{' '}
                  <code className="font-mono text-[12px]">
                    {activeSession.worktreePath}
                  </code>{' '}
                  未就绪，已拒绝静默回退至默认目录
                </span>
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
                  ? 'w-full flex-1 flex flex-col items-center justify-center pb-8 text-center'
                  : 'mx-auto w-full max-w-[720px] flex-1 flex flex-col items-center justify-center pb-10 text-center'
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
              ) : models.length === 0 ? (
                <div
                  data-empty-state="no-models"
                  className="flex flex-col items-center text-center space-y-4"
                >
                  <img
                    src={emptyMarkSrc}
                    alt="Eri"
                    width={48}
                    height={48}
                    className="h-12 w-12 object-contain bg-transparent opacity-90 select-none"
                    draggable={false}
                  />
                  <div className="space-y-1.5">
                    <p
                      className="text-[15px] font-medium tracking-[-0.01em]"
                      style={{ color: 'var(--text-primary)' }}
                    >
                      尚未配置可用模型
                    </p>
                    <p
                      className="text-[13px] leading-relaxed max-w-[460px] text-balance"
                      style={{ color: 'var(--text-muted)' }}
                    >
                      添加模型服务与 API 凭据后即可开始对话
                    </p>
                  </div>
                  <button
                    type="button"
                    onClick={() => openSettings('models')}
                    className="eri-btn-primary inline-flex items-center gap-1.5 rounded-lg px-4 py-2 text-[13px] font-medium"
                  >
                    <SlidersHorizontal size={13.5} />
                    <span>配置模型</span>
                  </button>
                </div>
              ) : (
                <div
                  data-empty-state="ready-draft"
                  className="flex flex-col items-center text-center space-y-3"
                >
                  <img
                    src={emptyMarkSrc}
                    alt="Eri"
                    width={48}
                    height={48}
                    className="h-12 w-12 object-contain bg-transparent opacity-90 select-none"
                    draggable={false}
                  />
                  <div className="space-y-1">
                    <p
                      className="text-[15px] font-medium tracking-[-0.01em]"
                      style={{ color: 'var(--text-primary)' }}
                    >
                      开始新的对话
                    </p>
                    {targetProject && (
                      <p
                        className="text-[12.5px] max-w-[460px] truncate"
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
                {activeMessages.map((msg) => (
                  <MessageTurnView key={msg.renderKey ?? msg.id} message={msg} />
                ))}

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
