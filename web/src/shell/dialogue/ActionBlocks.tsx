import { useState, type ReactNode } from 'react';
import {
  AlertTriangle,
  Check,
  ChevronRight,
  Clock,
  Loader2,
  ShieldAlert,
} from 'lucide-react';
import {
  useWorkbench,
  type ActionItem,
  type Session,
} from '../../types/eri';

/* ============================================================================
 * 1. 可折叠思考过程（安静无边框单行披露：已思考 2.4 秒）
 * ============================================================================ */

interface ThinkingBlockProps {
  durationSec: number;
  content: string;
  isStreaming?: boolean;
}

export function ThinkingBlock({
  durationSec,
  content,
  isStreaming = false,
}: ThinkingBlockProps) {
  const [expanded, setExpanded] = useState<boolean>(isStreaming);

  return (
    <div>
      <button
        type="button"
        onClick={() => setExpanded((v) => !v)}
        aria-expanded={expanded}
        className="inline-flex items-center gap-1.5 py-0.5 text-[13px] transition-colors hover:opacity-85"
        style={{ color: 'var(--text-muted)' }}
      >
        <ChevronRight
          size={13}
          className="transition-transform duration-150"
          style={{
            transform: expanded ? 'rotate(90deg)' : 'rotate(0deg)',
          }}
        />
        {isStreaming && (
          <span
            className="h-1.5 w-1.5 rounded-full eri-pulse"
            style={{ backgroundColor: 'var(--accent-primary)' }}
          />
        )}
        <span className="tabular-nums">
          {isStreaming
            ? `思考中 · ${durationSec.toFixed(1)} 秒`
            : `已思考 ${durationSec.toFixed(1)} 秒`}
        </span>
      </button>

      {expanded && (
        <div
          className="mt-1.5 ml-1.5 pl-3.5 py-0.5 text-[13.5px] leading-[1.7]"
          style={{
            borderLeft: '1px solid var(--border-default)',
            color: 'var(--text-secondary)',
          }}
        >
          {content}
        </div>
      )}
    </div>
  );
}

/* ============================================================================
 * 2. 连续只读工具自动折叠组（如：已读取 2 个文件，搜索 1 处符号）
 * ============================================================================ */

export type GroupedActionEntry =
  | { kind: 'read_only_group'; items: ActionItem[] }
  | { kind: 'single'; item: ActionItem };

export function groupConsecutiveActions(actions: ActionItem[]): GroupedActionEntry[] {
  const result: GroupedActionEntry[] = [];
  let roBuffer: ActionItem[] = [];

  const flushBuffer = () => {
    if (roBuffer.length >= 2) {
      result.push({ kind: 'read_only_group', items: [...roBuffer] });
    } else if (roBuffer.length === 1) {
      result.push({ kind: 'single', item: roBuffer[0] });
    }
    roBuffer = [];
  };

  for (const act of actions) {
    if (act.category === 'read_only' && act.state === 'ACCEPTED') {
      roBuffer.push(act);
    } else {
      flushBuffer();
      result.push({ kind: 'single', item: act });
    }
  }
  flushBuffer();

  return result;
}

function summarizeReadOnlyGroup(items: ActionItem[]): {
  headline: string;
  totalDurationMs: number;
} {
  let fileReads = 0;
  let searches = 0;
  let otherReads = 0;
  let totalDurationMs = 0;

  for (const item of items) {
    totalDurationMs += item.durationMs ?? 0;
    if (
      item.toolName === 'read_file' ||
      item.toolName === 'list_dir' ||
      item.toolName === 'glob_files' ||
      item.toolName === 'read_blob'
    ) {
      fileReads += 1;
    } else if (item.toolName === 'grep_search' || item.toolName.includes('search')) {
      searches += 1;
    } else {
      otherReads += 1;
    }
  }

  const parts: string[] = [];
  if (fileReads > 0) parts.push(`已读取 ${fileReads} 个文件`);
  if (searches > 0) parts.push(`${fileReads > 0 ? '搜索' : '已搜索'} ${searches} 处符号`);
  if (otherReads > 0) parts.push(`检索 ${otherReads} 项内容`);

  return {
    headline: parts.length > 0 ? parts.join('，') : `已执行 ${items.length} 次只读检索`,
    totalDurationMs,
  };
}

export function ReadOnlyActionGroup({ items }: { items: ActionItem[] }) {
  const [expanded, setExpanded] = useState(false);
  const { headline, totalDurationMs } = summarizeReadOnlyGroup(items);

  return (
    <div>
      <button
        type="button"
        onClick={() => setExpanded((v) => !v)}
        aria-expanded={expanded}
        className="group inline-flex items-center gap-1.5 py-0.5 text-left text-[13.5px] transition-colors"
        style={{ color: 'var(--text-secondary)' }}
      >
        <ChevronRight
          size={13}
          className="shrink-0 transition-transform duration-150"
          style={{
            transform: expanded ? 'rotate(90deg)' : 'rotate(0deg)',
            color: 'var(--text-muted)',
          }}
        />
        <span className="group-hover:underline underline-offset-4">{headline}</span>
        <span
          className="font-mono text-[12px] tabular-nums opacity-0 transition-opacity group-hover:opacity-100"
          style={{ color: 'var(--text-muted)' }}
        >
          {totalDurationMs}ms
        </span>
      </button>

      {expanded && (
        <div
          className="mt-1.5 ml-1.5 pl-3.5 space-y-1.5 py-0.5"
          style={{ borderLeft: '1px solid var(--border-subtle)' }}
        >
          {items.map((act) => (
            <div key={act.id} className="text-[13px] leading-[1.55]">
              <div className="flex items-baseline justify-between gap-3">
                <span style={{ color: 'var(--text-secondary)' }}>{act.title}</span>
                {act.durationMs !== undefined && (
                  <span
                    className="shrink-0 font-mono text-[11.5px] tabular-nums"
                    style={{ color: 'var(--text-muted)' }}
                  >
                    {act.durationMs}ms
                  </span>
                )}
              </div>
              {act.outputPreview && (
                <div
                  className="truncate font-mono text-[12px]"
                  style={{ color: 'var(--text-muted)' }}
                  title={act.outputPreview}
                >
                  {act.outputPreview}
                </div>
              )}
            </div>
          ))}
        </div>
      )}
    </div>
  );
}

/* ============================================================================
 * 3. 工具动作展示（5 态语义化精简呈现 + message-renderer 插槽无耦合回退）
 *    - 普通完成 / 运行中 / 等待中 / 策略拦截：安静无边框单行披露，点击可展开细节
 *    - UNKNOWN（进程中断待核对）：唯一的独立提示块，统一 1px 警示细线 + 极淡底色（无嵌套子卡片）
 * ============================================================================ */

function formatQuietActionLabel(action: ActionItem): string {
  const baseName = action.targetPath
    ? action.targetPath.split('/').pop() || action.targetPath
    : '';

  if (action.state === 'BLOCKED') {
    const target = action.targetPath ?? action.title;
    const isWrite = action.toolName === 'write' || action.toolName === 'edit';
    return isWrite
      ? `PolicyHook 已拦截越界写入 · ${target}`
      : `PolicyHook 已拦截 · ${target}`;
  }
  if (action.state === 'running') {
    return `正在执行：${action.title}`;
  }
  if (action.state === 'pending') {
    return `等待执行：${action.title}`;
  }

  if (action.toolName === 'write' && baseName) {
    return `已写入 ${baseName}`;
  }
  if (action.toolName === 'edit' && baseName) {
    return `已修改 ${baseName}`;
  }
  if (action.toolName === 'read_file' && baseName) {
    return `已读取 ${baseName}`;
  }
  return action.title;
}

export function GenericActionCard({
  action,
  session,
}: {
  action: ActionItem;
  session: Session;
}) {
  const { theme, resolveUnknownAction } = useWorkbench();
  const [expanded, setExpanded] = useState<boolean>(false);
  const [showUnknownArgs, setShowUnknownArgs] = useState<boolean>(false);

  /*
   * UNKNOWN：唯一需要独立区块的状态。
   * 统一 1px 警示细线 + 极淡矿物铜色底（craft-floor：禁止 >1px 彩色左边条），
   * 图标独占左栏，其余内容全部对齐同一条文字左边线。
   */
  if (action.state === 'UNKNOWN') {
    const command =
      typeof action.argsJson.command === 'string'
        ? action.argsJson.command
        : action.argsSummary;

    return (
      <div
        className="my-3 flex items-start gap-2.5 rounded-xl px-4 py-3.5"
        style={{
          backgroundColor:
            theme === 'dark'
              ? 'rgba(201, 151, 87, 0.06)'
              : 'rgba(154, 107, 47, 0.04)',
          border: '1px solid var(--status-warning-border)',
        }}
        data-action-id={action.id}
        data-action-state="UNKNOWN"
      >
        <AlertTriangle
          size={15}
          className="mt-[3px] shrink-0"
          style={{ color: 'var(--status-warning-text)' }}
        />

        <div className="min-w-0 flex-1 space-y-2.5">
          <div className="space-y-1">
            <div
              className="text-[13.5px] font-semibold"
              style={{ color: 'var(--text-primary)' }}
            >
              执行中断（UNKNOWN）· {action.title}
            </div>
            <p
              className="text-[13px] leading-[1.65]"
              style={{ color: 'var(--text-secondary)' }}
            >
              {action.recoveryHint ??
                '进程在 side_effect 操作执行期间中断，SQLite WAL 尚未收到完成回执；系统不会自动重跑，请核对磁盘状态后确认。'}
            </p>
          </div>

          {/* 命令行保持单行，窄栏时横向滚动，绝不在路径中间断行 */}
          <div className="space-y-0.5">
            <div className="text-[12px]" style={{ color: 'var(--text-muted)' }}>
              side_effect · SQLite WAL 已预记日志
            </div>
            <div
              className="overflow-x-auto whitespace-nowrap font-mono text-[12.5px] leading-[1.7]"
              style={{ color: 'var(--text-primary)' }}
            >
              {command}
            </div>
          </div>

          <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-2 pt-0.5">
            <div className="flex flex-wrap items-center gap-2">
              <button
                type="button"
                onClick={() =>
                  resolveUnknownAction(session.id, action.id, 'verified_accepted')
                }
                className="eri-btn-primary inline-flex items-center gap-1.5 rounded-lg px-3 py-1.5 text-[12.5px] font-medium"
              >
                <Check size={12.5} />
                <span>已核对正常，标记完成</span>
              </button>

              <button
                type="button"
                onClick={() =>
                  resolveUnknownAction(session.id, action.id, 'discard_blocked')
                }
                className="inline-flex items-center gap-1.5 rounded-lg px-3 py-1.5 text-[12.5px] font-medium transition-colors hover:bg-[var(--bg-hover)]"
                style={{
                  border: '1px solid var(--border-default)',
                  color: 'var(--text-secondary)',
                }}
              >
                <span>放弃并跳过</span>
              </button>
            </div>

            <button
              type="button"
              onClick={() => setShowUnknownArgs((v) => !v)}
              aria-expanded={showUnknownArgs}
              className="inline-flex items-center gap-1 text-[12px] transition-colors hover:underline"
              style={{ color: 'var(--text-muted)' }}
            >
              <ChevronRight
                size={12}
                className="transition-transform duration-150"
                style={{
                  transform: showUnknownArgs ? 'rotate(90deg)' : 'rotate(0deg)',
                }}
              />
              <span>查看 JSON 参数</span>
            </button>
          </div>

          {showUnknownArgs && (
            <pre
              className="m-0 overflow-x-auto pt-2.5 font-mono text-[12px] leading-[1.55]"
              style={{
                borderTop: '1px solid var(--status-warning-border)',
                color: 'var(--text-secondary)',
              }}
            >
              {JSON.stringify(action.argsJson, null, 2)}
            </pre>
          )}
        </div>
      </div>
    );
  }

  /* 其余 4 态（ACCEPTED / BLOCKED / running / pending）：安静无边框单行披露 */
  const isBlocked = action.state === 'BLOCKED';
  const isRunning = action.state === 'running';
  const isPending = action.state === 'pending';

  let stateIcon: ReactNode;
  if (isBlocked) {
    stateIcon = (
      <ShieldAlert
        size={13.5}
        className="shrink-0"
        style={{ color: 'var(--status-danger-text)' }}
      />
    );
  } else if (isRunning) {
    stateIcon = (
      <Loader2
        size={13}
        className="shrink-0 animate-spin"
        style={{ color: 'var(--accent-primary)' }}
      />
    );
  } else if (isPending) {
    stateIcon = (
      <Clock size={13} className="shrink-0" style={{ color: 'var(--text-muted)' }} />
    );
  } else {
    stateIcon = (
      <Check
        size={13}
        className="shrink-0"
        style={{ color: 'var(--status-success-text)' }}
      />
    );
  }

  return (
    <div data-action-id={action.id} data-action-state={action.state}>
      <button
        type="button"
        onClick={() => setExpanded((v) => !v)}
        aria-expanded={expanded}
        className="group inline-flex max-w-full items-center gap-1.5 py-0.5 text-left text-[13.5px] transition-colors"
        style={{
          color: isBlocked
            ? 'var(--status-danger-text)'
            : isPending
            ? 'var(--text-muted)'
            : 'var(--text-secondary)',
        }}
      >
        <ChevronRight
          size={13}
          className="shrink-0 transition-transform duration-150"
          style={{
            transform: expanded ? 'rotate(90deg)' : 'rotate(0deg)',
            color: 'var(--text-muted)',
          }}
        />
        {stateIcon}
        <span className="truncate group-hover:underline underline-offset-4">
          {formatQuietActionLabel(action)}
        </span>

        {action.diff && (
          <span className="shrink-0 font-mono text-[12px] tabular-nums">
            <span style={{ color: 'var(--diff-add-text)' }}>
              +{action.diff.addedLines}
            </span>
            {action.diff.removedLines > 0 && (
              <span className="ml-1" style={{ color: 'var(--diff-del-text)' }}>
                -{action.diff.removedLines}
              </span>
            )}
          </span>
        )}

        {isRunning && action.durationMs !== undefined && (
          <span
            className="shrink-0 font-mono text-[12px] tabular-nums eri-pulse"
            style={{ color: 'var(--accent-text)' }}
          >
            {(action.durationMs / 1000).toFixed(1)}s
          </span>
        )}
      </button>

      {expanded && (
        <div
          className="mt-1.5 ml-1.5 pl-3.5 py-1 space-y-2 text-[12.5px]"
          style={{
            borderLeft: `1px solid ${
              isBlocked ? 'var(--status-danger-border)' : 'var(--border-default)'
            }`,
          }}
        >
          {isBlocked && action.policyReason && (
            <p style={{ color: 'var(--status-danger-text)' }}>{action.policyReason}</p>
          )}

          {action.outputPreview && (
            <div style={{ color: 'var(--text-secondary)' }}>{action.outputPreview}</div>
          )}

          {/* 当代码工作区扩展包关闭时，内核自带零耦合纯文本差异回退 */}
          {action.diff && (
            <pre
              className="m-0 max-h-52 overflow-auto rounded-lg p-2.5 font-mono text-[12px] leading-[1.55]"
              style={{
                backgroundColor: 'var(--bg-code)',
                color: 'var(--text-secondary)',
              }}
            >
              {action.diff.unifiedPatch.replace(/\n$/, '')}
            </pre>
          )}

          {!action.diff && (
            <pre
              className="m-0 overflow-x-auto rounded-lg p-2.5 font-mono text-[12px] leading-[1.55]"
              style={{
                backgroundColor: 'var(--bg-code)',
                color: 'var(--text-secondary)',
              }}
            >
              {JSON.stringify(action.argsJson, null, 2)}
            </pre>
          )}
        </div>
      )}
    </div>
  );
}

/* ============================================================================
 * 4. message-renderer 插槽分发器（扩展包开启时委托渲染，关闭时平滑退回内核披露行）
 * ============================================================================ */

export function ActionSlotDispatcher({
  action,
  session,
}: {
  action: ActionItem;
  session: Session;
}) {
  const { packs, enabledPacks } = useWorkbench();

  let activeRenderer:
    | ((props: { action: ActionItem; session: Session }) => ReactNode)
    | undefined;

  for (const pack of packs) {
    if (!enabledPacks[pack.id]) continue;
    const fn = pack.messageRenderers?.[action.toolName];
    if (fn) {
      activeRenderer = fn;
      break;
    }
  }

  const canDelegate =
    Boolean(activeRenderer) &&
    action.state !== 'BLOCKED' &&
    action.state !== 'UNKNOWN' &&
    !((action.toolName === 'edit' || action.toolName === 'write') && !action.diff);

  if (canDelegate && activeRenderer) {
    const customNode = activeRenderer({ action, session });
    if (customNode !== null && customNode !== undefined && customNode !== false) {
      return (
        <div className="my-1.5" data-slot="message-renderer" data-tool={action.toolName}>
          {customNode}
        </div>
      );
    }
  }

  return <GenericActionCard action={action} session={session} />;
}

export function TurnActionsList({
  actions,
  session,
}: {
  actions: ActionItem[];
  session: Session;
}) {
  const grouped = groupConsecutiveActions(actions);

  return (
    <div className="my-2 space-y-1">
      {grouped.map((entry) => {
        if (entry.kind === 'read_only_group') {
          return (
            <ReadOnlyActionGroup
              key={entry.items.map((i) => i.id).join('-')}
              items={entry.items}
            />
          );
        }
        return (
          <ActionSlotDispatcher
            key={entry.item.id}
            action={entry.item}
            session={session}
          />
        );
      })}
    </div>
  );
}
