import { memo, useMemo, useState, type ReactNode } from 'react';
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
  type PackDefinition,
  type PackId,
  type ReadActionMeta,
  type Session,
  type ThemeMode,
} from '../../types/eri';
import { ThinkingMarkdown } from './MarkdownContent';
import { ExecActionCard } from './ExecActionCard';
import { WebActionCard } from './WebActionCard';
import { isWebUrlOrCanonicalTarget } from '../workbench/adapters';

/* ============================================================================
 * 1. 可折叠思考过程（安静无边框单行披露：已思考 2.4 秒）
 * ============================================================================ */

interface ThinkingBlockProps {
  durationSec?: number;
  content: string;
  isStreaming?: boolean;
}

export const ThinkingBlock = memo(function ThinkingBlock({
  durationSec,
  content,
  isStreaming = false,
}: ThinkingBlockProps) {
  const [expanded, setExpanded] = useState<boolean>(isStreaming);

  const label = isStreaming
    ? durationSec !== undefined
      ? `思考中 · ${durationSec.toFixed(1)} 秒`
      : '正在思考...'
    : durationSec !== undefined
      ? `已思考 ${durationSec.toFixed(1)} 秒`
      : '思考过程';

  return (
    <div>
      <button
        type="button"
        onClick={() => setExpanded((v) => !v)}
        aria-expanded={expanded}
        className="eri-disclosure-trigger-muted inline-flex items-center gap-1.5 rounded py-0.5 text-[13px] focus:outline-none focus-visible:ring-1 focus-visible:ring-[var(--border-focus)]"
      >
        <ChevronRight
          size={14}
          className="eri-chevron"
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
        <span className="tabular-nums">{label}</span>
      </button>

      {expanded && (
        <div
          className="eri-disclosure-enter mt-1.5 ml-1.5 pl-3.5 py-0.5"
          style={{
            borderLeft: '1px solid var(--border-default)',
            color: 'var(--text-secondary)',
          }}
        >
          <ThinkingMarkdown content={content} />
        </div>
      )}
    </div>
  );
});

/* ============================================================================
 * 2. 连续只读工具自动折叠组（如：已读取 2 个文件，搜索 1 处符号）
 * ============================================================================ */

export type GroupedActionEntry =
  | { kind: 'read_only_group'; items: ActionItem[] }
  | { kind: 'single'; item: ActionItem };

export function isWebAction(action: ActionItem): boolean {
  if (action.webMeta) return true;
  if (action.toolName === 'search') return true;
  if (action.toolName === 'read') {
    const argPath =
      typeof action.argsJson?.path === 'string' ? action.argsJson.path.trim() : '';
    const rawTarget = argPath || action.targetPath || '';
    return isWebUrlOrCanonicalTarget(rawTarget);
  }
  return false;
}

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
    const isDedicatedCard =
      act.toolName === 'bash' || act.toolName === 'task' || isWebAction(act);
    if (
      !isDedicatedCard &&
      act.category === 'read_only' &&
      act.state === 'ACCEPTED' &&
      !act.isError
    ) {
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
      item.toolName === 'read' ||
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

function formatReadRangeInline(meta?: ReadActionMeta): string {
  if (!meta) return '';
  if (meta.isBinary) return '二进制';
  if (meta.totalLines === 0 && !meta.truncated) return '空文件';
  if (meta.startLine && meta.endLine) {
    if (meta.totalLines && meta.totalLines > meta.endLine) {
      return `L${meta.startLine}–${meta.endLine} / ${meta.totalLines}`;
    }
    return `L${meta.startLine}–${meta.endLine}`;
  }
  return '';
}

function formatReadSegmentSummary(meta: ReadActionMeta): string {
  const parts: string[] = [];
  if (meta.isBinary) {
    parts.push('二进制文件');
  } else if (meta.totalLines === 0 && !meta.truncated) {
    parts.push('空文件（0 行）');
  } else if (meta.startLine && meta.endLine) {
    parts.push(
      meta.totalLines
        ? `第 ${meta.startLine}–${meta.endLine} 行 · 共 ${meta.totalLines} 行`
        : `第 ${meta.startLine}–${meta.endLine} 行`
    );
  }
  if (meta.wrappedLongLines) {
    parts.push('超长行已按字节分段');
  }
  if (meta.truncated) {
    parts.push(meta.nextOffset ? `已截断（下一页从第 ${meta.nextOffset} 行起）` : '已截断');
  }
  if (meta.totalBytes !== undefined && meta.totalBytes > 0) {
    parts.push(
      meta.totalBytes >= 1024
        ? `${(meta.totalBytes / 1024).toFixed(1)} KiB`
        : `${meta.totalBytes} B`
    );
  }
  return parts.join(' · ');
}

export const ReadOnlyActionGroup = memo(function ReadOnlyActionGroup({ items }: { items: ActionItem[] }) {
  const [expanded, setExpanded] = useState(false);
  const { headline, totalDurationMs } = summarizeReadOnlyGroup(items);

  return (
    <div>
      <button
        type="button"
        onClick={() => setExpanded((v) => !v)}
        aria-expanded={expanded}
        className="eri-disclosure-trigger group inline-flex items-center gap-1.5 py-0.5 text-left text-[13.5px]"
      >
        <ChevronRight
          size={14}
          className="eri-chevron shrink-0 opacity-70 group-hover:opacity-100"
          style={{
            transform: expanded ? 'rotate(90deg)' : 'rotate(0deg)',
          }}
        />
        <span>{headline}</span>
        {totalDurationMs > 0 && (
          <span
            className="font-mono text-[12px] tabular-nums opacity-0 transition-opacity group-hover:opacity-100"
            style={{ color: 'var(--text-muted)' }}
          >
            {totalDurationMs}ms
          </span>
        )}
      </button>

      {expanded && (
        <div
          className="eri-disclosure-enter mt-1.5 ml-1.5 pl-3.5 space-y-1.5 py-0.5"
          style={{ borderLeft: '1px solid var(--border-subtle)' }}
        >
          {items.map((act) => {
            const rangeText = formatReadRangeInline(act.readMeta);
            const segmentText = act.readMeta ? formatReadSegmentSummary(act.readMeta) : '';
            return (
              <div key={act.id} className="text-[13px] leading-[1.55]">
                <div className="flex items-baseline justify-between gap-3">
                  <div className="flex items-baseline gap-2 min-w-0">
                    <span
                      className="font-mono text-[12.5px] truncate"
                      style={{ color: 'var(--text-secondary)' }}
                      title={act.readMeta?.path || act.targetPath || act.title}
                    >
                      {act.readMeta?.path || act.targetPath || act.title}
                    </span>
                    {rangeText && (
                      <span
                        className="shrink-0 font-mono text-[11.5px] tabular-nums"
                        style={{ color: 'var(--text-muted)' }}
                      >
                        {rangeText}
                      </span>
                    )}
                  </div>
                  {act.durationMs !== undefined && (
                    <span
                      className="shrink-0 font-mono text-[11.5px] tabular-nums"
                      style={{ color: 'var(--text-muted)' }}
                    >
                      {act.durationMs}ms
                    </span>
                  )}
                </div>
                {segmentText ? (
                  <div className="text-[12px]" style={{ color: 'var(--text-muted)' }}>
                    {segmentText}
                  </div>
                ) : (
                  act.outputPreview && (
                    <div
                      className="truncate font-mono text-[12px]"
                      style={{ color: 'var(--text-muted)' }}
                      title={act.outputPreview}
                    >
                      {act.outputPreview}
                    </div>
                  )
                )}
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
});

/* ============================================================================
 * 3. 工具动作展示（5 态语义化精简呈现 + message-renderer 插槽无耦合回退）
 *    - 普通完成 / 运行中 / 等待中 / 策略拦截：安静无边框单行披露，点击可展开细节
 *    - UNKNOWN（进程中断待核对）：唯一的独立提示块，统一 1px 警示细线 + 极淡底色（无嵌套子卡片）
 * ============================================================================ */

function formatQuietActionLabel(action: ActionItem): string {
  const path = action.readMeta?.path || action.targetPath || '';
  const baseName = path ? path.split('/').pop() || path : '';

  if (action.state === 'BLOCKED') {
    const target = path || action.title;
    const isWrite = action.toolName === 'write' || action.toolName === 'edit';
    return isWrite
      ? `PolicyHook 已拦截越界写入 · ${target}`
      : `PolicyHook 已拦截 · ${target}`;
  }
  if (action.state === 'running') {
    if (action.toolName === 'read' || action.toolName === 'read_file') {
      return baseName ? `正在读取 ${baseName}` : '正在读取文件';
    }
    if (action.toolName === 'write') {
      return baseName ? `正在写入 ${baseName}` : '正在写入文件';
    }
    if (action.toolName === 'edit') {
      return baseName ? `正在修改 ${baseName}` : '正在修改文件';
    }
    return `正在执行：${action.title}`;
  }
  if (action.state === 'pending') {
    return `等待执行：${action.title}`;
  }

  if (action.isError) {
    if (action.toolName === 'read' || action.toolName === 'read_file') {
      return baseName ? `读取失败 · ${baseName}` : '读取失败';
    }
    if (action.toolName === 'write') {
      return baseName ? `写入失败 · ${baseName}` : '写入失败';
    }
    if (action.toolName === 'edit') {
      return baseName ? `修改失败 · ${baseName}` : '修改失败';
    }
    return `执行失败 · ${action.title}`;
  }

  if (action.toolName === 'write' && baseName) {
    return `已写入 ${baseName}`;
  }
  if (action.toolName === 'edit' && baseName) {
    return `已修改 ${baseName}`;
  }
  if ((action.toolName === 'read' || action.toolName === 'read_file') && baseName) {
    return `已读取 ${baseName}`;
  }
  return action.title;
}

const GenericActionCardInner = memo(function GenericActionCardInner({
  action,
  theme = 'light',
}: {
  action: ActionItem;
  theme?: ThemeMode;
}) {
  const [expanded, setExpanded] = useState<boolean>(false);
  const [showUnknownArgs, setShowUnknownArgs] = useState<boolean>(false);
  const argsJson = action.argsJson ?? {};

  /*
   * UNKNOWN：唯一需要独立区块的状态（#7 U4 + #116 只读待核对）。
   * 统一 1px 警示细线 + 极淡矿物铜色底（禁止 >1px 彩色左边条），
   * 命令行保持单行横向滚动、不折断路径；Slice 2 核对写路由落地前只读呈现，不伪造本地状态改写。
   */
  if (action.state === 'UNKNOWN') {
    const command =
      typeof argsJson.command === 'string'
        ? argsJson.command
        : typeof argsJson.cmd === 'string'
          ? argsJson.cmd
          : action.targetPath || action.argsSummary || action.title;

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
                '进程在 side_effect 操作执行期间中断，SQLite WAL 尚未收到完成回执；系统不会自动重跑，请先核对实际状态。'}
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
            <span
              className="text-[12px]"
              style={{ color: 'var(--status-warning-text)' }}
            >
              只读待核对 · 请先确认本机文件与命令执行结果（核对接口将在 Slice 2 上线，不伪造本地状态）
            </span>

            <button
              type="button"
              onClick={() => setShowUnknownArgs((v) => !v)}
              aria-expanded={showUnknownArgs}
              className="eri-disclosure-trigger-muted inline-flex items-center gap-1 text-[12px]"
            >
              <ChevronRight
                size={12}
                className="eri-chevron"
                style={{
                  transform: showUnknownArgs ? 'rotate(90deg)' : 'rotate(0deg)',
                }}
              />
              <span>查看 JSON 参数</span>
            </button>
          </div>

          {showUnknownArgs && (
            <pre
              className="eri-disclosure-enter m-0 overflow-x-auto pt-2.5 font-mono text-[12px] leading-[1.55]"
              style={{
                borderTop: '1px solid var(--status-warning-border)',
                color: 'var(--text-secondary)',
              }}
            >
              {JSON.stringify(argsJson, null, 2)}
            </pre>
          )}
        </div>
      </div>
    );
  }

  /* 其余 4 态（ACCEPTED / BLOCKED / running / pending）：安静无边框单行披露 */
  const isBlocked = action.state === 'BLOCKED';
  const isError = Boolean(action.isError);
  const isRunning = action.state === 'running';
  const isPending = action.state === 'pending';
  const readRangeInline = !isError ? formatReadRangeInline(action.readMeta) : '';
  const readSummaryText =
    action.readMeta && !isError ? formatReadSegmentSummary(action.readMeta) : '';

  let stateIcon: ReactNode;
  if (isBlocked) {
    stateIcon = (
      <ShieldAlert
        size={14}
        className="shrink-0"
        style={{ color: 'var(--status-danger-text)' }}
      />
    );
  } else if (isError) {
    stateIcon = (
      <AlertTriangle
        size={14}
        className="shrink-0"
        style={{ color: 'var(--status-warning-text)' }}
      />
    );
  } else if (isRunning) {
    stateIcon = (
      <Loader2
        size={14}
        className="shrink-0 animate-spin"
        style={{ color: 'var(--accent-primary)' }}
      />
    );
  } else if (isPending) {
    stateIcon = (
      <Clock size={14} className="shrink-0" style={{ color: 'var(--text-muted)' }} />
    );
  } else {
    stateIcon = (
      <Check
        size={14}
        className="shrink-0"
        style={{ color: 'var(--status-success-text)' }}
      />
    );
  }

  return (
    <div
      data-action-id={action.id}
      data-action-state={action.state}
      data-tool={action.toolName}
    >
      <button
        type="button"
        onClick={() => setExpanded((v) => !v)}
        aria-expanded={expanded}
        className={`group inline-flex max-w-full items-center gap-1.5 py-0.5 text-left text-[13.5px] ${
          isBlocked || isError
            ? 'transition-opacity hover:opacity-80'
            : isPending
              ? 'eri-disclosure-trigger-muted'
              : 'eri-disclosure-trigger'
        }`}
        style={
          isBlocked
            ? { color: 'var(--status-danger-text)' }
            : isError
              ? { color: 'var(--status-warning-text)' }
              : undefined
        }
        title={action.readMeta?.path || action.targetPath || action.title}
      >
        <ChevronRight
          size={14}
          className="eri-chevron shrink-0 opacity-70 group-hover:opacity-100"
          style={{
            transform: expanded ? 'rotate(90deg)' : 'rotate(0deg)',
          }}
        />
        {stateIcon}
        <span className="truncate">
          {formatQuietActionLabel(action)}
        </span>

        {readRangeInline && (
          <span
            className="shrink-0 font-mono text-[11.5px] tabular-nums"
            style={{ color: 'var(--text-muted)' }}
          >
            {readRangeInline}
          </span>
        )}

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
          className="eri-disclosure-enter mt-1.5 ml-1.5 pl-3.5 py-1 space-y-2 text-[12.5px]"
          style={{
            borderLeft: `1px solid ${
              isBlocked
                ? 'var(--status-danger-border)'
                : isError
                  ? 'var(--status-warning-border)'
                  : 'var(--border-default)'
            }`,
          }}
        >
          {isBlocked && action.policyReason && (
            <p style={{ color: 'var(--status-danger-text)' }}>{action.policyReason}</p>
          )}

          {action.readMeta && !isError ? (
            <div className="space-y-1.5">
              <div
                className="font-mono text-[12px] break-all"
                style={{ color: 'var(--text-primary)' }}
              >
                {action.readMeta.path}
              </div>
              {readSummaryText && (
                <div className="text-[12px]" style={{ color: 'var(--text-muted)' }}>
                  {readSummaryText}
                </div>
              )}
              {action.readMeta.contentPreview && (
                <pre
                  className="m-0 max-h-44 overflow-auto rounded-lg p-2.5 font-mono text-[12px] leading-[1.55]"
                  style={{
                    backgroundColor: 'var(--bg-code)',
                    color: 'var(--text-secondary)',
                  }}
                >
                  {action.readMeta.contentPreview}
                </pre>
              )}
            </div>
          ) : (
            <>
              {action.outputPreview && (
                <div
                  className="whitespace-pre-wrap break-words"
                  style={{
                    color: isError ? 'var(--status-warning-text)' : 'var(--text-secondary)',
                  }}
                >
                  {action.outputPreview}
                </div>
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
                  {JSON.stringify(argsJson, null, 2)}
                </pre>
              )}
            </>
          )}
        </div>
      )}
    </div>
  );
});

export function GenericActionCard({
  action,
}: {
  action: ActionItem;
  session: Session;
}) {
  const { theme } = useWorkbench();
  if (
    (action.toolName === 'bash' || action.toolName === 'task') &&
    action.state !== 'UNKNOWN' &&
    action.state !== 'BLOCKED'
  ) {
    return <ExecActionCard action={action} theme={theme} />;
  }

  if (
    isWebAction(action) &&
    action.state !== 'UNKNOWN' &&
    action.state !== 'BLOCKED'
  ) {
    return <WebActionCard action={action} theme={theme} />;
  }

  return <GenericActionCardInner action={action} theme={theme} />;
}

/* ============================================================================
 * 4. message-renderer 插槽分发器（扩展包开启时委托渲染，关闭时平滑退回内核披露行）
 * ============================================================================ */

const ActionSlotDispatcherInner = memo(function ActionSlotDispatcherInner({
  action,
  session,
  packs,
  enabledPacks,
  theme,
}: {
  action: ActionItem;
  session: Session;
  packs: PackDefinition[];
  enabledPacks: Record<PackId, boolean>;
  theme?: ThemeMode;
}) {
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
    !action.isError &&
    action.state !== 'BLOCKED' &&
    action.state !== 'UNKNOWN' &&
    action.state !== 'pending' &&
    action.state !== 'running' &&
    !((action.toolName === 'edit' || action.toolName === 'write') && !action.diff);

  if (canDelegate && activeRenderer) {
    const customNode = activeRenderer({ action, session });
    if (customNode !== null && customNode !== undefined && customNode !== false) {
      return (
        <div
          className="my-1.5 w-full min-w-0"
          data-slot="message-renderer"
          data-tool={action.toolName}
        >
          {customNode}
        </div>
      );
    }
  }

  if (
    (action.toolName === 'bash' || action.toolName === 'task') &&
    action.state !== 'UNKNOWN' &&
    action.state !== 'BLOCKED'
  ) {
    return <ExecActionCard action={action} theme={theme} />;
  }

  if (
    isWebAction(action) &&
    action.state !== 'UNKNOWN' &&
    action.state !== 'BLOCKED'
  ) {
    return <WebActionCard action={action} theme={theme} />;
  }

  return <GenericActionCardInner action={action} theme={theme} />;
});

export function ActionSlotDispatcher({
  action,
  session,
}: {
  action: ActionItem;
  session: Session;
}) {
  const { packs, enabledPacks, theme } = useWorkbench();
  return (
    <ActionSlotDispatcherInner
      action={action}
      session={session}
      packs={packs}
      enabledPacks={enabledPacks}
      theme={theme}
    />
  );
}

export const TurnActionsList = memo(function TurnActionsList({
  actions,
  session,
  packs,
  enabledPacks,
  theme,
}: {
  actions: ActionItem[];
  session: Session;
  packs?: PackDefinition[];
  enabledPacks?: Record<PackId, boolean>;
  theme?: ThemeMode;
}) {
  const grouped = useMemo(() => groupConsecutiveActions(actions), [actions]);
  const useDirectContext = packs !== undefined && enabledPacks !== undefined;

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
        if (useDirectContext) {
          return (
            <ActionSlotDispatcherInner
              key={entry.item.id}
              action={entry.item}
              session={session}
              packs={packs}
              enabledPacks={enabledPacks}
              theme={theme}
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
});
