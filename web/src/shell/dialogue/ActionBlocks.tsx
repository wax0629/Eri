import { memo, useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { AlertTriangle, ChevronRight, ExternalLink } from 'lucide-react';
import {
  useWorkbench,
  type ActionItem,
  type PackDefinition,
  type PackId,
  type Session,
  type ThemeMode,
} from '../../types/eri';
import { ThinkingMarkdown } from './MarkdownContent';
import {
  formatReadRangeInline,
  formatReadSegmentSummary,
  formatSyntheticNoteLabel,
  isWebAction,
  summarizeActionRow,
  type DisclosureTone,
} from './actionSummary';
import {
  ExecDisclosureDetail,
  ExecInlineControls,
  GenericDisclosureDetail,
  getWebQuickOpenHref,
  useLiveExecTask,
  WebDisclosureDetail,
} from './DisclosureDetails';

export { isWebAction } from './actionSummary';

function statusDotColor(tone: DisclosureTone): string {
  switch (tone) {
    case 'running':
      return 'var(--accent-primary)';
    case 'success':
      return 'var(--status-success-text)';
    case 'danger':
      return 'var(--status-danger-text)';
    default:
      return 'var(--text-muted)';
  }
}

export interface DisclosureRowProps {
  expanded: boolean;
  onToggle: () => void;
  tone?: DisclosureTone;
  showDot?: boolean;
  label: string;
  detail?: string;
  monoDetail?: string;
  suffix?: string;
  dangerSuffix?: string;
  diff?: { added: number; removed: number };
  title?: string;
  trailing?: ReactNode;
  muted?: boolean;
  compact?: boolean;
  children?: ReactNode;
}

export function DisclosureRow({
  expanded,
  onToggle,
  tone = 'neutral',
  showDot = true,
  label,
  detail,
  monoDetail,
  suffix,
  dangerSuffix,
  diff,
  title,
  trailing,
  muted = false,
  compact = false,
  children,
}: DisclosureRowProps) {
  const isDanger = tone === 'danger';
  const isRunning = tone === 'running';
  const triggerClass = muted
    ? 'eri-disclosure-trigger-muted'
    : 'eri-disclosure-trigger';

  return (
    <div className="min-w-0">
      <div className="flex min-w-0 items-center justify-between gap-2 py-0.5">
        <button
          type="button"
          onClick={onToggle}
          aria-expanded={expanded}
          title={title}
          className={`${triggerClass} group flex min-w-0 flex-1 items-center gap-1.5 rounded py-0.5 text-left ${
            compact ? 'text-[12.5px]' : 'text-[13.5px]'
          } focus:outline-none focus-visible:ring-1 focus-visible:ring-[var(--border-focus)]`}
        >
          <ChevronRight
            size={compact ? 12 : 14}
            className="eri-chevron shrink-0 opacity-70 group-hover:opacity-100"
            style={{ transform: expanded ? 'rotate(90deg)' : 'rotate(0deg)' }}
          />

          {showDot && (
            <span
              aria-hidden="true"
              className={`h-1.5 w-1.5 shrink-0 rounded-full ${isRunning ? 'eri-pulse' : ''}`}
              style={{ backgroundColor: statusDotColor(tone) }}
            />
          )}

          <span className="flex min-w-0 items-baseline gap-1.5">
            <span
              className={monoDetail || detail ? 'shrink-0 whitespace-nowrap' : 'min-w-0 truncate'}
              style={isDanger ? { color: 'var(--status-danger-text)' } : undefined}
            >
              {label}
            </span>

            {detail && (
              <span
                className="min-w-0 truncate text-[13px]"
                style={{ color: 'var(--text-primary)' }}
              >
                {detail}
              </span>
            )}

            {monoDetail && (
              <span
                className="min-w-0 truncate font-mono text-[12.5px]"
                style={{ color: 'var(--text-muted)' }}
              >
                {monoDetail}
              </span>
            )}

            {dangerSuffix && (
              <span
                className="shrink-0 whitespace-nowrap text-[12px] tabular-nums"
                style={{ color: 'var(--status-danger-text)' }}
              >
                · {dangerSuffix}
              </span>
            )}

            {diff && (
              <span className="shrink-0 font-mono text-[12px] tabular-nums">
                <span style={{ color: 'var(--diff-add-text)' }}>+{diff.added}</span>
                {diff.removed > 0 && (
                  <span className="ml-1" style={{ color: 'var(--diff-del-text)' }}>
                    -{diff.removed}
                  </span>
                )}
              </span>
            )}

            {suffix && (
              <span
                className="shrink-0 whitespace-nowrap text-[12px] tabular-nums"
                style={{ color: 'var(--text-muted)' }}
              >
                · {suffix}
              </span>
            )}
          </span>
        </button>

        {trailing}
      </div>

      {expanded && children && (
        <div
          className="eri-disclosure-enter mt-1.5 ml-[6px] pl-3.5 py-0.5"
          style={{
            borderLeft: `1px solid ${
              isDanger ? 'var(--status-danger-border)' : 'var(--border-default)'
            }`,
          }}
        >
          {children}
        </div>
      )}
    </div>
  );
}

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
  const userToggledRef = useRef(false);
  const prevStreamingRef = useRef(isStreaming);

  useEffect(() => {
    if (prevStreamingRef.current && !isStreaming && !userToggledRef.current) {
      setExpanded(false);
    }
    prevStreamingRef.current = isStreaming;
  }, [isStreaming]);

  const handleToggle = useCallback(() => {
    userToggledRef.current = true;
    setExpanded((v) => !v);
  }, []);

  const label = isStreaming
    ? durationSec !== undefined
      ? `思考中 · ${durationSec.toFixed(1)} 秒`
      : '正在思考...'
    : durationSec !== undefined
      ? `已思考 ${durationSec.toFixed(1)} 秒`
      : '思考过程';

  return (
    <DisclosureRow
      expanded={expanded}
      onToggle={handleToggle}
      tone={isStreaming ? 'running' : 'muted'}
      showDot={isStreaming}
      label={label}
      muted
      compact
    >
      <div style={{ color: 'var(--text-secondary)' }}>
        <ThinkingMarkdown content={content} />
      </div>
    </DisclosureRow>
  );
});

export const SyntheticNoteRow = memo(function SyntheticNoteRow({
  source,
  content,
}: {
  source?: string;
  content: string;
}) {
  const [expanded, setExpanded] = useState(false);

  // Wrapped in its own isolated div without any Fork button (W5).
  return (
    <div
      data-synthetic-note="true"
      data-synthetic-source={source || 'internal'}
      className="min-w-0"
    >
      <DisclosureRow
        expanded={expanded}
        onToggle={() => setExpanded((v) => !v)}
        showDot={false}
        label={formatSyntheticNoteLabel(source)}
        muted
        compact
      >
        <div
          className="whitespace-pre-wrap break-words text-[12.5px] leading-[1.65]"
          style={{ color: 'var(--text-secondary)' }}
        >
          {content}
        </div>
      </DisclosureRow>
    </div>
  );
});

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
    const isStandalone =
      act.toolName === 'bash' || act.toolName === 'task' || isWebAction(act);
    if (
      !isStandalone &&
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

export const ReadOnlyActionGroup = memo(function ReadOnlyActionGroup({
  items,
}: {
  items: ActionItem[];
}) {
  const [expanded, setExpanded] = useState(false);
  const { headline, totalDurationMs } = summarizeReadOnlyGroup(items);

  return (
    <DisclosureRow
      expanded={expanded}
      onToggle={() => setExpanded((v) => !v)}
      tone="success"
      label={headline}
      suffix={totalDurationMs > 0 ? `${totalDurationMs}ms` : undefined}
    >
      <div className="space-y-1.5">
        {items.map((act) => {
          const rangeText = formatReadRangeInline(act.readMeta);
          const segmentText = act.readMeta ? formatReadSegmentSummary(act.readMeta) : '';
          return (
            <div key={act.id} className="text-[13px] leading-[1.55]">
              <div className="flex items-baseline justify-between gap-3">
                <div className="flex min-w-0 items-baseline gap-2">
                  <span
                    className="truncate font-mono text-[12.5px]"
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
    </DisclosureRow>
  );
});

export const UnknownActionCard = memo(function UnknownActionCard({
  action,
  theme = 'light',
}: {
  action: ActionItem;
  theme?: ThemeMode;
}) {
  const [showArgs, setShowArgs] = useState(false);
  const argsJson = action.argsJson ?? {};
  const command =
    typeof argsJson.command === 'string'
      ? argsJson.command
      : typeof argsJson.cmd === 'string'
        ? argsJson.cmd
        : action.targetPath || action.argsSummary || action.title;

  return (
    <div
      className="my-3 flex w-full min-w-0 items-start gap-2.5 rounded-xl px-4 py-3.5"
      style={{
        backgroundColor:
          theme === 'dark' ? 'rgba(201, 151, 87, 0.06)' : 'rgba(154, 107, 47, 0.04)',
        border: '1px solid var(--status-warning-border)',
      }}
      data-action-id={action.id}
      data-action-state="UNKNOWN"
    >
      <AlertTriangle
        size={16}
        className="mt-0.5 shrink-0"
        style={{ color: 'var(--status-warning-text)' }}
      />

      <div className="min-w-0 flex-1 space-y-2.5">
        <div className="space-y-1">
          <div className="text-[13.5px] font-semibold" style={{ color: 'var(--text-primary)' }}>
            执行中断（UNKNOWN）· {action.title}
          </div>
          <p className="text-[13px] leading-[1.65]" style={{ color: 'var(--text-secondary)' }}>
            执行期间进程意外中断，系统未自动重跑，可直接继续对话让模型检查现状。
          </p>
          {action.recoveryHint && (
            <div className="break-words text-[12px]" style={{ color: 'var(--text-muted)' }}>
              {action.recoveryHint}
            </div>
          )}
        </div>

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
          <span className="text-[12px]" style={{ color: 'var(--status-warning-text)' }}>
            只读中断记录 · 会话未锁死，可直接继续对话
          </span>

          <button
            type="button"
            onClick={() => setShowArgs((v) => !v)}
            aria-expanded={showArgs}
            className="eri-disclosure-trigger-muted inline-flex items-center gap-1 text-[12px]"
          >
            <ChevronRight
              size={12}
              className="eri-chevron"
              style={{ transform: showArgs ? 'rotate(90deg)' : 'rotate(0deg)' }}
            />
            <span>查看 JSON 参数</span>
          </button>
        </div>

        {showArgs && (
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
});

const ExecToolDisclosure = memo(function ExecToolDisclosure({
  action,
}: {
  action: ActionItem;
}) {
  const [expanded, setExpanded] = useState(false);
  const forceExpand = useCallback(() => setExpanded(true), []);
  const exec = useLiveExecTask(action, forceExpand);
  const summary = useMemo(() => summarizeActionRow(action, exec.override), [action, exec.override]);

  return (
    <div
      data-action-id={action.id}
      data-action-state={action.state}
      data-tool={action.toolName}
      data-task-id={exec.taskId || undefined}
      className="min-w-0"
    >
      <DisclosureRow
        expanded={expanded}
        onToggle={() => setExpanded((v) => !v)}
        tone={summary.tone}
        label={summary.label}
        detail={summary.detail}
        monoDetail={summary.monoDetail}
        suffix={summary.suffix}
        dangerSuffix={summary.dangerSuffix}
        title={summary.title}
        trailing={<ExecInlineControls exec={exec} />}
      >
        <ExecDisclosureDetail action={action} exec={exec} />
      </DisclosureRow>
    </div>
  );
});

const UnifiedToolDisclosure = memo(function UnifiedToolDisclosure({
  action,
  theme = 'light',
}: {
  action: ActionItem;
  theme?: ThemeMode;
}) {
  const [expanded, setExpanded] = useState(false);

  if (action.state === 'UNKNOWN') {
    return <UnknownActionCard action={action} theme={theme} />;
  }

  if ((action.toolName === 'bash' || action.toolName === 'task') && action.state !== 'BLOCKED') {
    return <ExecToolDisclosure action={action} />;
  }

  const web = isWebAction(action) && action.state !== 'BLOCKED';
  const summary = summarizeActionRow(action);
  const quickOpenHref = web ? getWebQuickOpenHref(action) : null;

  return (
    <div
      data-action-id={action.id}
      data-action-state={action.state}
      data-tool={action.toolName}
      className="min-w-0"
    >
      <DisclosureRow
        expanded={expanded}
        onToggle={() => setExpanded((v) => !v)}
        tone={summary.tone}
        label={summary.label}
        detail={summary.detail}
        monoDetail={summary.monoDetail}
        suffix={summary.suffix}
        dangerSuffix={summary.dangerSuffix}
        diff={summary.diff}
        title={summary.title}
        trailing={
          quickOpenHref ? (
            <a
              href={quickOpenHref}
              target="_blank"
              rel="noopener noreferrer"
              aria-label="在新标签页打开原始网页"
              title={quickOpenHref}
              className="eri-pressable-icon inline-flex h-6 w-6 shrink-0 items-center justify-center rounded-md text-[var(--text-muted)] hover:bg-[var(--bg-hover)] hover:text-[var(--text-primary)]"
            >
              <ExternalLink size={12} />
            </a>
          ) : undefined
        }
      >
        {web ? <WebDisclosureDetail action={action} /> : <GenericDisclosureDetail action={action} />}
      </DisclosureRow>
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
  return <UnifiedToolDisclosure action={action} theme={theme} />;
}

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
          data-action-id={action.id}
          data-action-state={action.state}
          data-tool={action.toolName}
        >
          {customNode}
        </div>
      );
    }
  }

  return <UnifiedToolDisclosure action={action} theme={theme} />;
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
  theme,
  packs,
  enabledPacks,
}: {
  actions: ActionItem[];
  session: Session;
  theme?: ThemeMode;
  packs?: PackDefinition[];
  enabledPacks?: Record<PackId, boolean>;
}) {
  const grouped = useMemo(() => groupConsecutiveActions(actions), [actions]);

  return (
    <div className="my-1 space-y-1">
      {grouped.map((entry) => {
        if (entry.kind === 'read_only_group') {
          return (
            <ReadOnlyActionGroup
              key={entry.items.map((i) => i.id).join('-')}
              items={entry.items}
            />
          );
        }
        if (packs && enabledPacks) {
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
