import { useEffect, useRef, type ReactNode } from 'react';
import { AlertCircle, GitFork } from 'lucide-react';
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
  const { activeSession, forkSessionFromStep } = useWorkbench();
  const isUser = message.role === 'user';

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

        <div className="mt-1 flex items-center gap-2 pr-1 opacity-0 transition-opacity duration-150 group-hover:opacity-100 focus-within:opacity-100">
          <button
            type="button"
            onClick={() => forkSessionFromStep(message.stepNumber)}
            className="eri-text-action inline-flex items-center gap-1 text-[12px]"
          >
            <GitFork size={11} />
            <span>从此处 Fork</span>
          </button>
        </div>
      </article>
    );
  }

  /* 助手回复：去除左侧小头像与 pl-8 缩进，正文与底部输入框左右边缘 0px 严丝合缝对齐 */
  return (
    <article className="group">
      <div className="mb-2 flex items-baseline justify-between gap-3">
        <div className="flex items-baseline gap-2 min-w-0">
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
        </div>

        <div className="flex items-center gap-3 shrink-0 text-[12px] opacity-0 transition-opacity duration-150 group-hover:opacity-100 focus-within:opacity-100">
          <span className="tabular-nums" style={{ color: 'var(--text-muted)' }}>
            {message.timestamp}
            {message.metrics?.costUsd != null
              ? ` · $${message.metrics.costUsd.toFixed(4)}`
              : ''}
          </span>
          <button
            type="button"
            onClick={() => forkSessionFromStep(message.stepNumber)}
            className="eri-text-action inline-flex items-center gap-1"
          >
            <GitFork size={11.5} />
            <span>从此处 Fork</span>
          </button>
        </div>
      </div>

      <div className="space-y-2.5">
        {message.thinking && (
          <ThinkingBlock
            durationSec={message.thinking.durationSec}
            content={message.thinking.content}
          />
        )}

        {message.actions && message.actions.length > 0 && (
          <TurnActionsList actions={message.actions} session={activeSession} />
        )}

        {message.content && <MarkdownContent content={message.content} />}
      </div>
    </article>
  );
}

export function DialogueView() {
  const {
    theme,
    activeSession,
    activeMessages,
    isRunActive,
    activeStageMode,
  } = useWorkbench();

  const isDocked = activeStageMode !== 'dialogue';
  const scrollContainerRef = useRef<HTMLDivElement | null>(null);

  /*
   * 仅在「同一会话追加新消息」或「运行启动」时滚动到底部；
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
    } else if (messageAppended || runStarted) {
      el.scrollTo({ top: el.scrollHeight, behavior: 'smooth' });
    }
  }, [activeMessages.length, isRunActive, activeSession.id]);

  const emptyMarkSrc =
    theme === 'dark' ? '/brand/svg/eri-icon-macos.svg' : '/brand/svg/eri-mark.svg';

  return (
    <div
      className="flex h-full w-full flex-col overflow-hidden"
      style={{ backgroundColor: 'var(--bg-canvas)' }}
    >
      {/* 分叉来源或独立 Worktree 缺失提示（同步 scrollbarGutter: 'stable' 保持水平中轴锁定） */}
      {(activeSession.forkedFromStep !== undefined ||
        activeSession.bindingMode === 'worktree_missing') && (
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
            {activeSession.forkedFromStep !== undefined && (
              <div
                className="flex items-center gap-1.5"
                style={{ color: 'var(--text-secondary)' }}
              >
                <GitFork size={13} style={{ color: 'var(--accent-text)' }} />
                <span>
                  Fork 自 Step #{activeSession.forkedFromStep}（共享只读 WAL 前缀）
                </span>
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
          className={`flex-1 min-h-0 overflow-y-auto ${
            isDocked ? 'px-4 py-6' : 'px-6 py-8'
          }`}
          style={{ scrollbarGutter: 'stable' }}
        >
          <div
            data-flip-stage="true"
            className={
              isDocked
                ? 'w-full space-y-6'
                : 'mx-auto w-full max-w-[720px] space-y-8'
            }
          >
            {activeMessages.length === 0 ? (
              <div className="flex flex-col items-center justify-center py-16 text-center space-y-3">
                <img
                  src={emptyMarkSrc}
                  alt="Eri"
                  className="h-12 w-12 object-contain bg-transparent opacity-90 select-none"
                />
                <p className="text-[14px]" style={{ color: 'var(--text-secondary)' }}>
                  开始新的对话或分析任务
                </p>
              </div>
            ) : (
              activeMessages.map((msg) => (
                <MessageTurnView key={msg.id} message={msg} />
              ))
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
