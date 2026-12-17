import { memo, useCallback, useEffect, useRef, useState, type ReactNode } from 'react';
import {
  AlertTriangle,
  Check,
  ChevronDown,
  Clock,
  Copy,
  Loader2,
  Radio,
  RefreshCw,
  Square,
  Terminal,
} from 'lucide-react';
import {
  formatTaskApiError,
  getTask,
  readTaskOutput,
  stopTask,
  type TaskStatus,
} from '../../api/tasks';
import type {
  ActionItem,
  ExecActionMeta,
  ExecTaskOperation,
  ThemeMode,
} from '../../types/eri';

export type ExecDisplayStatus =
  | 'running'
  | 'exited'
  | 'failed'
  | 'stopped'
  | 'daemon_ready';

interface LiveTaskOverlay {
  key: string;
  status: TaskStatus;
  output: string;
  nextOffset: number;
  totalBytes?: number;
  eof: boolean;
  truncated: boolean;
  daemon?: boolean;
  exitCode?: number;
  durationMs?: number;
  errorMessage?: string;
  lastRefreshedEmpty?: boolean;
}

const MAX_DISPLAY_OUTPUT_CHARS = 262_144;

function formatDuration(ms?: number): string {
  if (ms === undefined || !Number.isFinite(ms) || ms < 0) return '';
  if (ms < 1000) return `${Math.round(ms)}ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(1)}s`;
  const mins = Math.floor(ms / 60_000);
  const secs = Math.round((ms % 60_000) / 1000);
  return `${mins}m ${secs}s`;
}

function collapseCommandLine(raw: string): string {
  return raw.replace(/\s+/g, ' ').trim();
}

function formatCwdCompact(cwd: string): string {
  const normalized = cwd.replace(/\/+$/, '');
  if (/(?:^|\/)scratch\/ses_[A-Za-z0-9_-]+$/.test(normalized)) {
    return '草稿目录';
  }
  const parts = normalized.split('/').filter(Boolean);
  if (parts.length <= 2) return normalized;
  return `~/${parts.slice(-2).join('/')}`;
}

function deriveFallbackMeta(action: ActionItem): ExecActionMeta {
  const tool: 'bash' | 'task' = action.toolName === 'task' ? 'task' : 'bash';
  const args = action.argsJson ?? {};
  const argCommand =
    typeof args.command === 'string' && args.command.trim()
      ? args.command.trim()
      : typeof args.cmd === 'string' && args.cmd.trim()
        ? args.cmd.trim()
        : undefined;
  const rawAction = args.action;
  const taskAction: ExecTaskOperation | undefined =
    rawAction === 'list' ||
    rawAction === 'status' ||
    rawAction === 'output' ||
    rawAction === 'input' ||
    rawAction === 'stop'
      ? rawAction
      : undefined;
  const taskId =
    typeof args.task_id === 'string' && args.task_id.trim()
      ? args.task_id.trim()
      : undefined;
  const cwd =
    typeof args.cwd === 'string' && args.cwd.trim() ? args.cwd.trim() : undefined;

  return {
    tool,
    command:
      tool === 'bash'
        ? argCommand || action.targetPath || action.argsSummary || undefined
        : undefined,
    taskAction,
    taskId,
    daemon: args.daemon === true ? true : undefined,
    cwd,
    durationMs: action.durationMs,
    blobRef: action.blobRef?.startsWith('blob://') ? action.blobRef : undefined,
    output: action.outputPreview,
  };
}

function formatTaskActionHeadline(
  taskAction: ExecTaskOperation | undefined,
  taskId: string | undefined,
  taskCount: number | undefined,
  bytesWritten: number | undefined,
  command: string | undefined
): { verb: string; detail: string; boxHeader: string } {
  switch (taskAction) {
    case 'list':
      return {
        verb: '查看后台任务',
        detail:
          taskCount !== undefined
            ? taskCount === 0
              ? '当前无运行中任务'
              : `共 ${taskCount} 个任务`
            : '会话任务列表',
        boxHeader: 'task list',
      };
    case 'status':
      return {
        verb: '查询任务状态',
        detail: command
          ? `${taskId ?? ''} · ${collapseCommandLine(command)}`.replace(/^ · /, '')
          : (taskId ?? ''),
        boxHeader: `task status${taskId ? ` ${taskId}` : ''}`,
      };
    case 'output':
      return {
        verb: '读取任务输出',
        detail: taskId ?? '',
        boxHeader: `task output${taskId ? ` ${taskId}` : ''}`,
      };
    case 'input':
      return {
        verb: '写入任务输入',
        detail: [taskId, bytesWritten !== undefined ? `${bytesWritten} B` : '']
          .filter(Boolean)
          .join(' · '),
        boxHeader: `task input${taskId ? ` ${taskId}` : ''}`,
      };
    case 'stop':
      return {
        verb: '停止后台任务',
        detail: command
          ? `${taskId ?? ''} · ${collapseCommandLine(command)}`.replace(/^ · /, '')
          : (taskId ?? ''),
        boxHeader: `task stop${taskId ? ` ${taskId}` : ''}`,
      };
    default:
      return {
        verb: '后台任务',
        detail: taskId ?? '',
        boxHeader: `task${taskId ? ` ${taskId}` : ''}`,
      };
  }
}

function classifyDisplayStatus(params: {
  actionState: ActionItem['state'];
  isError: boolean;
  tool: 'bash' | 'task';
  status?: TaskStatus;
  daemon: boolean;
  backgrounded: boolean;
  exitCode?: number;
  durationLabel: string;
}): {
  kind: ExecDisplayStatus;
  /** Quiet status phrasing for the borderless disclosure trigger */
  triggerLabel: string;
  /** Crisp status sign-off shown in the terminal footer */
  footerLabel: string;
  color: string;
  icon: ReactNode;
} {
  const {
    actionState,
    isError,
    tool,
    status,
    daemon,
    backgrounded,
    exitCode,
    durationLabel,
  } = params;

  if (actionState === 'pending') {
    return {
      kind: 'running',
      triggerLabel: '等待执行',
      footerLabel: '等待执行',
      color: 'var(--text-muted)',
      icon: <Clock size={14} className="shrink-0" style={{ color: 'var(--text-muted)' }} />,
    };
  }

  if (actionState === 'running') {
    return {
      kind: 'running',
      triggerLabel: '正在运行',
      footerLabel: '运行中',
      color: 'var(--status-info-text)',
      icon: (
        <Loader2
          size={14}
          className="shrink-0 animate-spin"
          style={{ color: 'var(--status-info-text)' }}
        />
      ),
    };
  }

  if (status === 'running') {
    if (daemon) {
      return {
        kind: 'daemon_ready',
        triggerLabel: '后台服务就绪 · daemon',
        footerLabel: '后台服务就绪 · daemon',
        color: 'var(--status-info-text)',
        icon: (
          <Radio
            size={14}
            className="shrink-0 eri-pulse"
            style={{ color: 'var(--status-info-text)' }}
          />
        ),
      };
    }
    return {
      kind: 'running',
      triggerLabel: backgrounded ? '后台运行中' : '运行中',
      footerLabel: backgrounded ? '后台运行中' : '运行中',
      color: 'var(--status-info-text)',
      icon: (
        <Loader2
          size={14}
          className="shrink-0 animate-spin"
          style={{ color: 'var(--status-info-text)' }}
        />
      ),
    };
  }

  if (status === 'stopped') {
    return {
      kind: 'stopped',
      triggerLabel: durationLabel ? `已停止 · ${durationLabel}` : '已停止',
      footerLabel: '已停止',
      color: 'var(--status-neutral-text)',
      icon: (
        <Square
          size={12}
          className="shrink-0"
          style={{ color: 'var(--status-neutral-text)' }}
        />
      ),
    };
  }

  if (status === 'timed_out') {
    const label = exitCode !== undefined ? `执行超时 · 退出码 ${exitCode}` : '执行超时';
    return {
      kind: 'failed',
      triggerLabel: label,
      footerLabel: label,
      color: 'var(--status-danger-text)',
      icon: (
        <AlertTriangle
          size={14}
          className="shrink-0"
          style={{ color: 'var(--status-danger-text)' }}
        />
      ),
    };
  }

  if (
    status === 'failed' ||
    (exitCode !== undefined && exitCode !== 0) ||
    isError
  ) {
    const label = exitCode !== undefined ? `退出码 ${exitCode}` : '执行失败';
    return {
      kind: 'failed',
      triggerLabel: durationLabel ? `${label} · ${durationLabel}` : label,
      footerLabel: label,
      color: 'var(--status-danger-text)',
      icon: (
        <AlertTriangle
          size={14}
          className="shrink-0"
          style={{ color: 'var(--status-danger-text)' }}
        />
      ),
    };
  }

  const bashTrigger = durationLabel ? `已在 ${durationLabel} 内运行` : '已运行命令';
  const knownZeroExit = exitCode === 0 || (tool === 'bash' && status === 'exited');
  return {
    kind: 'exited',
    triggerLabel: tool === 'bash' ? bashTrigger : '已结束',
    footerLabel: knownZeroExit ? '已结束 · 退出码 0' : '已结束',
    color: 'var(--status-success-text)',
    icon: (
      <Terminal
        size={14}
        className="shrink-0"
        style={{ color: 'var(--text-muted)' }}
      />
    ),
  };
}

export interface ExecActionCardProps {
  action: ActionItem;
  theme?: ThemeMode;
}

export const ExecActionCard = memo(function ExecActionCard({
  action,
  theme = 'light',
}: ExecActionCardProps) {
  const meta = action.execMeta ?? deriveFallbackMeta(action);
  const taskId = meta.taskId;
  const overlayKey = `${action.id}:${taskId ?? ''}`;

  const [expanded, setExpanded] = useState(false);
  const [liveState, setLiveState] = useState<LiveTaskOverlay | null>(null);
  const [refreshing, setRefreshing] = useState(false);
  const [stopping, setStopping] = useState(false);
  const [controlError, setControlError] = useState<string | null>(null);
  const [copied, setCopied] = useState(false);
  const [hasMoreBelow, setHasMoreBelow] = useState(false);

  const isMountedRef = useRef(true);
  const refreshAbortRef = useRef<AbortController | null>(null);
  const copyTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const preRef = useRef<HTMLPreElement | null>(null);
  const activeKeyRef = useRef(overlayKey);
  activeKeyRef.current = overlayKey;

  // On unmount: NEVER send a stop request to the backend (closing/switching keeps tasks alive).
  // Only abort any in-flight read-only output refresh request and clear local UI timers.
  useEffect(() => {
    isMountedRef.current = true;
    return () => {
      isMountedRef.current = false;
      refreshAbortRef.current?.abort();
      refreshAbortRef.current = null;
      if (copyTimerRef.current) {
        clearTimeout(copyTimerRef.current);
        copyTimerRef.current = null;
      }
    };
  }, []);

  const overlay = liveState && liveState.key === overlayKey ? liveState : null;

  const effectiveStatus = overlay?.status ?? meta.status;
  const effectiveDaemon = overlay?.daemon ?? Boolean(meta.daemon);
  const effectiveExitCode = overlay?.exitCode ?? meta.exitCode;
  const effectiveDurationMs = overlay?.durationMs ?? action.durationMs ?? meta.durationMs;
  const effectiveOutput = overlay ? overlay.output : (meta.output ?? '');
  const effectiveNextOffset = overlay ? overlay.nextOffset : (meta.nextOffset ?? 0);
  const effectiveTotalBytes = overlay?.totalBytes ?? meta.totalBytes;
  const effectiveTruncated = overlay ? overlay.truncated : Boolean(meta.truncated);
  const effectiveEof = overlay ? overlay.eof : Boolean(meta.eof);
  const effectiveErrorMessage = overlay?.errorMessage ?? meta.errorMessage;
  const effectiveBlobRef = meta.blobRef;
  const durationLabel = formatDuration(effectiveDurationMs);
  const hasUnreadOutput =
    effectiveTotalBytes !== undefined && effectiveNextOffset < effectiveTotalBytes;

  const display = classifyDisplayStatus({
    actionState: action.state,
    isError: Boolean(action.isError),
    tool: meta.tool,
    status: effectiveStatus,
    daemon: effectiveDaemon,
    backgrounded: Boolean(meta.backgrounded),
    exitCode: effectiveExitCode,
    durationLabel,
  });

  const isActiveTask =
    Boolean(taskId) &&
    action.state === 'ACCEPTED' &&
    (display.kind === 'running' || display.kind === 'daemon_ready');

  const canStop = isActiveTask;
  const canRefresh =
    Boolean(taskId) &&
    action.state === 'ACCEPTED' &&
    (isActiveTask || (!effectiveEof && (effectiveTruncated || hasUnreadOutput)));

  const syncScrollFade = useCallback(() => {
    const el = preRef.current;
    if (!el) {
      setHasMoreBelow(false);
      return;
    }
    const overflow = el.scrollHeight - el.clientHeight > 4;
    const atBottom = el.scrollTop + el.clientHeight >= el.scrollHeight - 4;
    setHasMoreBelow(overflow && !atBottom);
  }, []);

  useEffect(() => {
    if (!expanded) {
      setHasMoreBelow(false);
      return;
    }
    syncScrollFade();
  }, [expanded, effectiveOutput, syncScrollFade]);

  const handleCopyCommand = async () => {
    const textToCopy = meta.command || taskHeadline?.boxHeader || '';
    if (!textToCopy || typeof navigator === 'undefined' || !navigator.clipboard) return;
    try {
      await navigator.clipboard.writeText(textToCopy);
      if (!isMountedRef.current) return;
      setCopied(true);
      if (copyTimerRef.current) clearTimeout(copyTimerRef.current);
      copyTimerRef.current = setTimeout(() => {
        if (isMountedRef.current) setCopied(false);
      }, 1500);
    } catch {
      // Clipboard may be unavailable in restricted contexts; ignore silently.
    }
  };

  const handleRefreshOutput = async () => {
    if (!taskId || refreshing || stopping) return;

    const requestKey = overlayKey;
    const baseOutput = overlay ? overlay.output : (meta.output ?? '');
    const requestOffset = overlay ? overlay.nextOffset : (meta.nextOffset ?? 0);

    refreshAbortRef.current?.abort();
    const abortController = new AbortController();
    refreshAbortRef.current = abortController;

    setExpanded(true);
    setRefreshing(true);
    setControlError(null);

    try {
      const chunk = await readTaskOutput(
        taskId,
        { offset: requestOffset },
        abortController.signal
      );
      if (!isMountedRef.current || activeKeyRef.current !== requestKey) return;

      let nextOutput = baseOutput;
      if (chunk.offset > requestOffset) {
        const skipped = chunk.offset - requestOffset;
        const notice = `… 早期输出有 ${skipped} 字节已从环形缓冲淘汰 …\n`;
        const prefix = baseOutput
          ? baseOutput.endsWith('\n')
            ? baseOutput
            : `${baseOutput}\n`
          : '';
        nextOutput = `${prefix}${notice}${chunk.output}`;
      } else if (chunk.output.length > 0) {
        nextOutput = `${baseOutput}${chunk.output}`;
      }

      let trimmedByUi = false;
      if (nextOutput.length > MAX_DISPLAY_OUTPUT_CHARS) {
        nextOutput = nextOutput.slice(-MAX_DISPLAY_OUTPUT_CHARS);
        trimmedByUi = true;
      }

      const snap =
        chunk.status !== 'running'
          ? await getTask(taskId, abortController.signal).catch(() => null)
          : null;
      if (!isMountedRef.current || activeKeyRef.current !== requestKey) return;

      const resolvedTotalBytes =
        snap?.output_bytes !== undefined
          ? Math.max(chunk.total_bytes, snap.output_bytes)
          : chunk.total_bytes;

      setLiveState({
        key: requestKey,
        status: snap?.status ?? chunk.status,
        output: nextOutput,
        nextOffset: chunk.next_offset,
        totalBytes: resolvedTotalBytes,
        eof: chunk.eof,
        truncated: chunk.truncated || trimmedByUi,
        daemon: snap?.daemon ?? overlay?.daemon ?? meta.daemon,
        exitCode:
          snap?.exit_code !== undefined
            ? snap.exit_code
            : (overlay?.exitCode ?? meta.exitCode),
        durationMs:
          snap?.duration_ms !== undefined
            ? snap.duration_ms
            : (overlay?.durationMs ?? meta.durationMs),
        errorMessage: snap?.error || overlay?.errorMessage || meta.errorMessage,
        lastRefreshedEmpty: chunk.output.length === 0 && chunk.status === 'running',
      });
    } catch (error) {
      if (abortController.signal.aborted) return;
      if (!isMountedRef.current || activeKeyRef.current !== requestKey) return;
      setControlError(formatTaskApiError(error, '刷新输出失败'));
    } finally {
      if (refreshAbortRef.current === abortController) {
        refreshAbortRef.current = null;
      }
      if (isMountedRef.current && activeKeyRef.current === requestKey) {
        setRefreshing(false);
      }
    }
  };

  const handleStopTask = async () => {
    if (!taskId || stopping) return;

    const requestKey = overlayKey;
    const baseOutput = overlay ? overlay.output : (meta.output ?? '');
    const currentNextOffset = overlay ? overlay.nextOffset : (meta.nextOffset ?? 0);

    refreshAbortRef.current?.abort();
    refreshAbortRef.current = null;
    setRefreshing(false);
    setStopping(true);
    setControlError(null);

    try {
      const snap = await stopTask(taskId);
      if (!isMountedRef.current || activeKeyRef.current !== requestKey) return;

      setLiveState({
        key: requestKey,
        status: snap.status,
        output: baseOutput,
        nextOffset: currentNextOffset,
        totalBytes: snap.output_bytes,
        eof: snap.status !== 'running' && currentNextOffset >= snap.output_bytes,
        truncated: overlay ? overlay.truncated : Boolean(meta.truncated),
        daemon: snap.daemon,
        exitCode: snap.exit_code,
        durationMs: snap.duration_ms,
        errorMessage: snap.error || overlay?.errorMessage || meta.errorMessage,
        lastRefreshedEmpty: false,
      });
    } catch (error) {
      if (!isMountedRef.current || activeKeyRef.current !== requestKey) return;
      setExpanded(true);
      setControlError(formatTaskApiError(error, '停止任务失败'));
    } finally {
      if (isMountedRef.current && activeKeyRef.current === requestKey) {
        setStopping(false);
      }
    }
  };

  const isBash = meta.tool === 'bash';
  const compactCommand = meta.command ? collapseCommandLine(meta.command) : '';
  const taskHeadline = !isBash
    ? formatTaskActionHeadline(
        meta.taskAction,
        taskId,
        meta.taskCount,
        meta.bytesWritten,
        meta.command
      )
    : null;

  const showTaskIdInFooter =
    Boolean(taskId) &&
    (!isBash ||
      Boolean(meta.backgrounded) ||
      effectiveDaemon ||
      isActiveTask ||
      display.kind === 'stopped');

  const compactCwd = meta.cwd ? formatCwdCompact(meta.cwd) : '';
  const boxHeaderBg = theme === 'dark' ? 'var(--bg-subtle)' : 'var(--bg-panel)';
  const boxBodyBg = theme === 'dark' ? 'var(--bg-panel)' : 'var(--bg-canvas)';
  const boxBorderColor =
    display.kind === 'failed' ? 'var(--status-danger-border)' : 'var(--border-default)';

  const hasEmptyOutput = effectiveOutput.length === 0;
  const showUnreadGuidance = hasEmptyOutput && !isActiveTask && canRefresh;
  const showInlineErrorMessage =
    Boolean(effectiveErrorMessage) &&
    (showUnreadGuidance || (!hasEmptyOutput && effectiveErrorMessage !== effectiveOutput));
  const emptyOutputText = showUnreadGuidance
    ? effectiveTotalBytes !== undefined && effectiveTotalBytes > 0
      ? `任务已有 ${effectiveTotalBytes} B 输出，点击「刷新输出」可拉取日志`
      : '任务仍有未读输出，点击「刷新输出」可拉取日志'
    : effectiveErrorMessage && hasEmptyOutput
      ? effectiveErrorMessage
      : meta.tool === 'task' && meta.taskAction === 'input'
        ? meta.bytesWritten !== undefined
          ? `已向任务标准输入写入 ${meta.bytesWritten} 字节`
          : '已写入任务标准输入'
        : isActiveTask
          ? overlay?.lastRefreshedEmpty
            ? '暂无新增输出，后台任务仍在运行'
            : '后台任务运行中，点击「刷新输出」可拉取增量日志'
          : action.state === 'running' || action.state === 'pending'
            ? '命令执行中，等待输出结果'
            : effectiveStatus === 'timed_out'
              ? '命令超过总执行时限被终止，未产生标准输出'
              : '无标准输出';

  const triggerTextColor =
    display.kind === 'failed'
      ? 'var(--status-danger-text)'
      : display.kind === 'running' || display.kind === 'daemon_ready'
        ? 'var(--status-info-text)'
        : undefined;

  return (
    <div
      data-testid="exec-action-card"
      data-action-id={action.id}
      data-action-state={action.state}
      data-tool={action.toolName}
      data-exec-status={display.kind}
      data-task-id={taskId || undefined}
      className="my-1.5 w-full min-w-0"
    >
      {/* 1. 无边框单行披露头（对齐 Codex / AGY / Eri 思考过程：折叠安静退后，展开不重复命令） */}
      <div className="flex min-w-0 items-center justify-between gap-2 py-0.5">
        <button
          type="button"
          onClick={() => setExpanded((v) => !v)}
          aria-expanded={expanded}
          className="eri-disclosure-trigger group flex min-w-0 flex-1 items-center gap-1.5 py-0.5 text-left text-[13.5px] focus:outline-none focus-visible:ring-1 focus-visible:ring-[var(--border-focus)]"
          title={meta.command || taskHeadline?.detail || action.targetPath || action.title}
        >
          {display.icon}

          {isBash ? (
            <span className="flex min-w-0 items-baseline gap-1.5">
              <span
                data-testid="exec-status-label"
                className="shrink-0 whitespace-nowrap tabular-nums"
                style={triggerTextColor ? { color: triggerTextColor } : undefined}
              >
                {display.triggerLabel}
              </span>
              {!expanded && (compactCommand || action.targetPath || action.title) && (
                <span
                  className="min-w-0 truncate font-mono text-[12.5px]"
                  style={{ color: 'var(--text-muted)' }}
                >
                  {compactCommand || action.targetPath || action.title}
                </span>
              )}
            </span>
          ) : (
            <span className="flex min-w-0 items-baseline gap-1.5">
              <span
                className="shrink-0 whitespace-nowrap"
                style={triggerTextColor ? { color: triggerTextColor } : undefined}
              >
                {taskHeadline?.verb}
              </span>
              {display.kind !== 'exited' && (
                <span
                  data-testid="exec-status-label"
                  className="shrink-0 whitespace-nowrap text-[12.5px] tabular-nums"
                  style={{ color: display.color }}
                >
                  {display.triggerLabel}
                </span>
              )}
              {display.kind === 'exited' && (
                <span data-testid="exec-status-label" className="sr-only">
                  {display.footerLabel}
                </span>
              )}
              {!expanded && taskHeadline?.detail && (
                <span
                  className="min-w-0 truncate font-mono text-[12.5px]"
                  style={{ color: 'var(--text-muted)' }}
                >
                  {taskHeadline.detail}
                </span>
              )}
            </span>
          )}

          <ChevronDown
            size={14}
            className="eri-chevron shrink-0 opacity-65 group-hover:opacity-100"
            style={{
              transform: expanded ? 'rotate(180deg)' : 'rotate(0deg)',
            }}
          />
        </button>

        {(canRefresh || canStop) && (
          <div className="flex shrink-0 items-center gap-1.5">
            {canRefresh && (
              <button
                type="button"
                onClick={() => void handleRefreshOutput()}
                disabled={refreshing || stopping}
                aria-busy={refreshing}
                className="eri-pressable inline-flex min-h-6 items-center gap-1 rounded-md border border-[var(--border-default)] px-2 py-1 text-[12px] font-medium text-[var(--text-primary)] hover:bg-[var(--bg-hover)]"
              >
                <RefreshCw
                  size={12}
                  className={refreshing ? 'shrink-0 animate-spin' : 'shrink-0'}
                />
                <span className="leading-none whitespace-nowrap">
                  {refreshing ? '刷新中' : '刷新输出'}
                </span>
              </button>
            )}

            {canStop && (
              <button
                type="button"
                onClick={() => void handleStopTask()}
                disabled={stopping}
                aria-busy={stopping}
                className="eri-pressable eri-text-action-danger inline-flex min-h-6 items-center gap-1 rounded-md border border-[var(--status-danger-border)] px-2 py-1 text-[12px] font-medium"
              >
                <Square size={12} className="shrink-0" />
                <span className="leading-none whitespace-nowrap">
                  {stopping ? '停止中' : '停止任务'}
                </span>
              </button>
            )}
          </div>
        )}
      </div>

      {/* 2. 按需展开的单一终端框（AGY 顶栏 cwd $ cmd + 纯净高对比输出区 + Codex 右下角轻量落款） */}
      {expanded && (
        <div
          data-testid="exec-action-details"
          className="eri-disclosure-enter mt-1.5 w-full min-w-0 overflow-hidden rounded-xl"
          style={{
            backgroundColor: boxBodyBg,
            border: `1px solid ${boxBorderColor}`,
          }}
        >
          {/* 顶栏：唯一一行呈现 目录 + $ + 完整单行可滚命令 + 复制按钮 */}
          <div
            className="flex min-w-0 items-center justify-between gap-2 px-3.5 py-2.5"
            style={{
              backgroundColor: boxHeaderBg,
              borderBottom: '1px solid var(--border-subtle)',
            }}
          >
            <div
              data-testid="exec-command-line"
              className="min-w-0 flex-1 overflow-x-auto whitespace-nowrap font-mono text-[12.5px] leading-[1.6]"
            >
              {isBash ? (
                <>
                  {compactCwd && (
                    <span
                      data-testid="exec-cwd-line"
                      className="mr-1.5"
                      style={{ color: 'var(--text-muted)' }}
                      title={meta.cwd}
                    >
                      {compactCwd}
                    </span>
                  )}
                  <span className="mr-1.5" style={{ color: 'var(--text-muted)' }}>
                    $
                  </span>
                  <span style={{ color: 'var(--text-primary)' }}>
                    {meta.command || action.targetPath || action.title}
                  </span>
                </>
              ) : (
                <>
                  <span style={{ color: 'var(--text-primary)' }}>
                    {taskHeadline?.boxHeader}
                  </span>
                  {meta.command && (
                    <span className="ml-2" style={{ color: 'var(--text-secondary)' }}>
                      $ {meta.command}
                    </span>
                  )}
                </>
              )}
            </div>

            {(meta.command || taskHeadline?.boxHeader) && (
              <button
                type="button"
                onClick={() => void handleCopyCommand()}
                aria-label={copied ? '已复制命令' : '复制命令'}
                title={copied ? '已复制' : '复制命令'}
                className="eri-pressable-icon inline-flex h-6 w-6 shrink-0 items-center justify-center rounded-md text-[var(--text-muted)] hover:bg-[var(--bg-hover)] hover:text-[var(--text-primary)]"
              >
                {copied ? <Check size={14} /> : <Copy size={14} />}
              </button>
            )}
          </div>

          {/* 输出正文区：纯净高对比底 + 充足留白 + 可滚底部柔化渐隐 */}
          <div className="px-3.5 pt-3 pb-2.5">
            {controlError && (
              <div
                role="alert"
                data-testid="exec-control-error"
                className="mb-2.5 rounded-md px-2.5 py-1.5 text-[12px] leading-[1.55]"
                style={{
                  backgroundColor: 'var(--status-danger-bg)',
                  color: 'var(--status-danger-text)',
                }}
              >
                {controlError}
              </div>
            )}

            {hasEmptyOutput ? (
              <div
                data-testid="exec-empty-output"
                className="py-0.5 text-[12.5px] leading-[1.65]"
                style={{
                  color:
                    !showUnreadGuidance && display.kind === 'failed' && effectiveErrorMessage
                      ? 'var(--status-danger-text)'
                      : 'var(--text-muted)',
                }}
              >
                {emptyOutputText}
              </div>
            ) : (
              <div className="relative">
                <pre
                  ref={preRef}
                  onScroll={syncScrollFade}
                  data-testid="exec-output-pre"
                  className="m-0 max-h-64 overflow-x-auto overflow-y-auto whitespace-pre font-mono text-[12.5px] leading-[1.65]"
                  style={{ color: 'var(--text-primary)' }}
                >
                  {effectiveOutput}
                </pre>
                {hasMoreBelow && (
                  <div
                    aria-hidden="true"
                    className="pointer-events-none absolute inset-x-0 bottom-0 h-7"
                    style={{
                      background: `linear-gradient(to bottom, transparent, ${boxBodyBg})`,
                    }}
                  />
                )}
              </div>
            )}

            {showInlineErrorMessage && (
              <div
                data-testid="exec-error-message"
                className="mt-2 pt-2 text-[12px] leading-[1.55]"
                style={{
                  borderTop: '1px solid var(--border-subtle)',
                  color: 'var(--status-danger-text)',
                }}
              >
                {effectiveErrorMessage}
              </div>
            )}

            {(effectiveBlobRef || effectiveTruncated) && (
              <div
                data-testid="exec-truncation-hint"
                className="mt-2.5 flex flex-wrap items-baseline gap-x-1.5 gap-y-1 pt-2 text-[12px] leading-[1.55]"
                style={{
                  borderTop: '1px solid var(--border-subtle)',
                  color: 'var(--text-muted)',
                }}
              >
                {effectiveBlobRef ? (
                  <>
                    <span>输出已截断，完整日志可通过</span>
                    <code
                      className="overflow-x-auto whitespace-nowrap font-mono text-[12px] font-medium"
                      style={{ color: 'var(--text-primary)' }}
                    >
                      {effectiveBlobRef}
                    </code>
                    <span>按需回读。</span>
                  </>
                ) : (
                  <span>
                    {canRefresh
                      ? '输出已截断，可点击「刷新输出」继续拉取后续增量内容。'
                      : '早期或超长输出已截断，当前仅展示有界片段。'}
                  </span>
                )}
              </div>
            )}

            {/* 底部极轻状态落款（Codex 风格：左留必要上下文，右落克制状态） */}
            <div className="mt-2.5 flex flex-wrap items-center justify-between gap-2 text-[12px]">
              <div
                className="flex min-w-0 items-center gap-2 font-mono"
                style={{ color: 'var(--text-muted)' }}
              >
                {showTaskIdInFooter && taskId && (
                  <span className="truncate" title={`后台任务 ID: ${taskId}`}>
                    {taskId}
                  </span>
                )}
                {overlay?.lastRefreshedEmpty && !hasEmptyOutput && (
                  <span className="font-sans">暂无新增输出</span>
                )}
              </div>

              <div
                className="ml-auto inline-flex shrink-0 items-center gap-1.5 tabular-nums"
                style={{ color: display.color }}
              >
                {display.kind === 'exited' && <Check size={12} className="shrink-0" />}
                <span>{display.footerLabel}</span>
                {durationLabel && (
                  <span
                    className="font-mono text-[11.5px]"
                    style={{ color: 'var(--text-muted)' }}
                  >
                    · {durationLabel}
                  </span>
                )}
              </div>
            </div>
          </div>
        </div>
      )}
    </div>
  );
});
