import { memo, useEffect, useRef, useState, type ReactNode } from 'react';
import {
  AlertTriangle,
  Check,
  ChevronRight,
  Clock,
  Loader2,
  Radio,
  RefreshCw,
  Square,
} from 'lucide-react';
import {
  formatTaskApiError,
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
  lastRefreshedEmpty?: boolean;
}

const MAX_DISPLAY_OUTPUT_CHARS = 262_144;
const LONG_COMMAND_CHAR_THRESHOLD = 56;

function formatDuration(ms?: number): string {
  if (ms === undefined || !Number.isFinite(ms) || ms < 0) return '';
  if (ms < 1000) return `${Math.round(ms)}ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(1)}s`;
  const mins = Math.floor(ms / 60_000);
  const secs = Math.round((ms % 60_000) / 1000);
  return `${mins}m ${secs}s`;
}

function formatBytes(bytes?: number): string {
  if (bytes === undefined || !Number.isFinite(bytes) || bytes < 0) return '';
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KiB`;
  return `${(bytes / (1024 * 1024)).toFixed(2)} MiB`;
}

function countOutputLines(text: string): number {
  if (!text) return 0;
  const trimmed = text.endsWith('\n') ? text.slice(0, -1) : text;
  if (!trimmed) return 0;
  return trimmed.split('\n').length;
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
  return `…/${parts.slice(-2).join('/')}`;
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
): { verb: string; detail: string } {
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
      };
    case 'status':
      return {
        verb: '查询任务状态',
        detail: command
          ? `${taskId ?? ''} · ${collapseCommandLine(command)}`.replace(/^ · /, '')
          : (taskId ?? ''),
      };
    case 'output':
      return {
        verb: '读取任务输出',
        detail: taskId ?? '',
      };
    case 'input':
      return {
        verb: '写入任务输入',
        detail: [taskId, bytesWritten !== undefined ? `${bytesWritten} B` : '']
          .filter(Boolean)
          .join(' · '),
      };
    case 'stop':
      return {
        verb: '停止后台任务',
        detail: command
          ? `${taskId ?? ''} · ${collapseCommandLine(command)}`.replace(/^ · /, '')
          : (taskId ?? ''),
      };
    default:
      return {
        verb: '后台任务',
        detail: taskId ?? '',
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
}): {
  kind: ExecDisplayStatus;
  label: string;
  color: string;
  pillBg: string;
  icon: ReactNode;
} {
  const { actionState, isError, tool, status, daemon, backgrounded, exitCode } = params;

  if (actionState === 'pending') {
    return {
      kind: 'running',
      label: '等待执行',
      color: 'var(--status-neutral-text)',
      pillBg: 'var(--status-neutral-bg)',
      icon: <Clock size={14} className="shrink-0" style={{ color: 'var(--text-secondary)' }} />,
    };
  }

  if (actionState === 'running') {
    return {
      kind: 'running',
      label: '运行中',
      color: 'var(--status-info-text)',
      pillBg: 'var(--status-info-bg)',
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
        label: '后台服务就绪',
        color: 'var(--status-info-text)',
        pillBg: 'var(--status-info-bg)',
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
      label: backgrounded ? '后台运行中' : '运行中',
      color: 'var(--status-info-text)',
      pillBg: 'var(--status-info-bg)',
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
      label: '已停止',
      color: 'var(--status-neutral-text)',
      pillBg: 'var(--status-neutral-bg)',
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
    return {
      kind: 'failed',
      label: exitCode !== undefined ? `执行超时 · 退出码 ${exitCode}` : '执行超时',
      color: 'var(--status-danger-text)',
      pillBg: 'var(--status-danger-bg)',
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
    return {
      kind: 'failed',
      label: exitCode !== undefined ? `退出码 ${exitCode}` : '执行失败',
      color: 'var(--status-danger-text)',
      pillBg: 'var(--status-danger-bg)',
      icon: (
        <AlertTriangle
          size={14}
          className="shrink-0"
          style={{ color: 'var(--status-danger-text)' }}
        />
      ),
    };
  }

  return {
    kind: 'exited',
    label:
      exitCode === 0
        ? '已结束 · 退出码 0'
        : tool === 'bash'
          ? '已结束 · 退出码 0'
          : '已结束',
    color: 'var(--status-success-text)',
    pillBg: 'var(--status-success-bg)',
    icon: (
      <Check
        size={14}
        className="shrink-0"
        style={{ color: 'var(--status-success-text)' }}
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

  const isMountedRef = useRef(true);
  const refreshAbortRef = useRef<AbortController | null>(null);
  const activeKeyRef = useRef(overlayKey);
  activeKeyRef.current = overlayKey;

  // On unmount: NEVER send a stop request to the backend (closing/switching keeps tasks alive).
  // Only abort any in-flight read-only output refresh request.
  useEffect(() => {
    isMountedRef.current = true;
    return () => {
      isMountedRef.current = false;
      refreshAbortRef.current?.abort();
      refreshAbortRef.current = null;
    };
  }, []);

  const overlay = liveState && liveState.key === overlayKey ? liveState : null;

  const effectiveStatus = overlay?.status ?? meta.status;
  const effectiveDaemon = overlay?.daemon ?? Boolean(meta.daemon);
  const effectiveExitCode = overlay?.exitCode ?? meta.exitCode;
  const effectiveDurationMs = overlay?.durationMs ?? action.durationMs ?? meta.durationMs;
  const effectiveOutput = overlay ? overlay.output : (meta.output ?? '');
  const effectiveTotalBytes = overlay?.totalBytes ?? meta.totalBytes;
  const effectiveTruncated = overlay ? overlay.truncated : Boolean(meta.truncated);
  const effectiveEof = overlay ? overlay.eof : Boolean(meta.eof);
  const effectiveBlobRef = meta.blobRef;

  const display = classifyDisplayStatus({
    actionState: action.state,
    isError: Boolean(action.isError),
    tool: meta.tool,
    status: effectiveStatus,
    daemon: effectiveDaemon,
    backgrounded: Boolean(meta.backgrounded),
    exitCode: effectiveExitCode,
  });

  const isActiveTask =
    Boolean(taskId) &&
    action.state === 'ACCEPTED' &&
    (display.kind === 'running' || display.kind === 'daemon_ready');

  const canStop = isActiveTask;
  const canRefresh =
    Boolean(taskId) &&
    action.state === 'ACCEPTED' &&
    (isActiveTask || (!effectiveEof && effectiveTruncated));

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

      setLiveState({
        key: requestKey,
        status: chunk.status,
        output: nextOutput,
        nextOffset: chunk.next_offset,
        totalBytes: chunk.total_bytes,
        eof: chunk.eof,
        truncated: chunk.truncated || trimmedByUi,
        daemon: overlay?.daemon ?? meta.daemon,
        exitCode: overlay?.exitCode ?? meta.exitCode,
        durationMs: overlay?.durationMs ?? meta.durationMs,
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
        lastRefreshedEmpty: false,
      });
    } catch (error) {
      if (!isMountedRef.current || activeKeyRef.current !== requestKey) return;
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
  const durationLabel = formatDuration(effectiveDurationMs);
  const outputLines = countOutputLines(effectiveOutput);
  const totalBytesLabel =
    effectiveTotalBytes !== undefined && effectiveTotalBytes > 0
      ? formatBytes(effectiveTotalBytes)
      : '';

  // Avoid duplicating short single-line commands inside the expanded area;
  // only show the horizontally-scrollable full command strip when long, multiline, or on a task card.
  const showFullCommandStrip =
    Boolean(meta.command) &&
    (!isBash ||
      meta.command!.includes('\n') ||
      compactCommand.length > LONG_COMMAND_CHAR_THRESHOLD);

  // Hide internal tsk_* IDs on completed one-shot foreground bash commands;
  // surface task_id only for background/daemon/stopped tasks or explicit task-tool cards.
  const showTaskIdInContext =
    Boolean(taskId) &&
    (!isBash ||
      Boolean(meta.backgrounded) ||
      effectiveDaemon ||
      isActiveTask ||
      display.kind === 'stopped');

  const compactResultSummary =
    !canRefresh && !canStop
      ? [
          isBash && outputLines > 0 ? `${outputLines} 行` : '',
          durationLabel,
        ]
          .filter(Boolean)
          .join(' · ')
      : '';

  const outputSectionTitle =
    display.kind === 'failed'
      ? effectiveExitCode !== undefined
        ? `错误输出 · 退出码 ${effectiveExitCode}`
        : '错误输出'
      : outputLines > 0
        ? `输出 · ${outputLines} 行${totalBytesLabel ? ` · ${totalBytesLabel}` : ''}`
        : '输出';

  const contextItems: Array<{ key: string; label: string; title?: string; isPath?: boolean }> = [];
  if (meta.cwd) {
    contextItems.push({
      key: 'cwd',
      label: formatCwdCompact(meta.cwd),
      title: meta.cwd,
      isPath: true,
    });
  }
  if (showTaskIdInContext && taskId) {
    contextItems.push({
      key: 'task',
      label: taskId,
      title: `后台任务 ID: ${taskId}`,
    });
  }
  if (effectiveDaemon) {
    contextItems.push({
      key: 'daemon',
      label: 'daemon 常驻服务',
    });
  }
  if (meta.bytesWritten !== undefined) {
    contextItems.push({
      key: 'written',
      label: `写入 ${meta.bytesWritten} B`,
    });
  }

  const headerBg = theme === 'dark' ? 'var(--bg-subtle)' : 'var(--bg-canvas)';
  const outputSurfaceBg = 'var(--bg-panel)';
  const borderColor =
    display.kind === 'failed' ? 'var(--status-danger-border)' : 'var(--border-default)';

  const hasEmptyOutput = effectiveOutput.length === 0;
  const emptyOutputText =
    meta.errorMessage && !effectiveOutput
      ? meta.errorMessage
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

  return (
    <div
      data-testid="exec-action-card"
      data-action-id={action.id}
      data-action-state={action.state}
      data-tool={action.toolName}
      data-exec-status={display.kind}
      data-task-id={taskId || undefined}
      className="my-2 w-full min-w-0 overflow-hidden rounded-lg"
      style={{
        backgroundColor: headerBg,
        border: `1px solid ${borderColor}`,
      }}
    >
      {/* 极简终端头：高对比表面（白底 / 暗石墨）+ 清晰语义状态胶囊 + 同层在线控制 */}
      <div
        className="flex min-w-0 items-center justify-between gap-2.5 px-3 py-2"
        style={{ backgroundColor: headerBg }}
      >
        <button
          type="button"
          onClick={() => setExpanded((v) => !v)}
          aria-expanded={expanded}
          className="eri-disclosure-trigger group flex min-w-0 flex-1 items-center gap-1.5 py-0.5 text-left text-[13px] focus:outline-none focus-visible:ring-1 focus-visible:ring-[var(--border-focus)]"
          title={meta.command || taskHeadline?.detail || action.targetPath || action.title}
        >
          <ChevronRight
            size={14}
            className="eri-chevron shrink-0"
            style={{
              color: 'var(--text-secondary)',
              transform: expanded ? 'rotate(90deg)' : 'rotate(0deg)',
            }}
          />
          {display.icon}

          {isBash ? (
            <span className="flex min-w-0 flex-1 items-baseline gap-1.5">
              <span
                className="shrink-0 font-mono text-[12.5px] font-semibold"
                style={{ color: 'var(--text-secondary)' }}
              >
                $
              </span>
              <span
                className="min-w-0 truncate font-mono text-[13px] font-medium"
                style={{ color: 'var(--text-primary)' }}
              >
                {compactCommand || action.targetPath || action.title}
              </span>
            </span>
          ) : (
            <span className="flex min-w-0 flex-1 items-baseline gap-1.5">
              <span
                className="shrink-0 whitespace-nowrap font-medium"
                style={{ color: 'var(--text-primary)' }}
              >
                {taskHeadline?.verb}
              </span>
              {taskHeadline?.detail && (
                <span
                  className="min-w-0 truncate font-mono text-[12.5px]"
                  style={{ color: 'var(--text-secondary)' }}
                >
                  {taskHeadline.detail}
                </span>
              )}
            </span>
          )}
        </button>

        <div className="flex shrink-0 items-center gap-2">
          {compactResultSummary && (
            <span
              className="whitespace-nowrap font-mono text-[11.5px] tabular-nums"
              style={{ color: 'var(--text-secondary)' }}
            >
              {compactResultSummary}
            </span>
          )}

          <span
            data-testid="exec-status-label"
            className="inline-flex items-center gap-1 whitespace-nowrap rounded-md px-1.5 py-0.5 text-[11.5px] font-medium tabular-nums"
            style={{
              backgroundColor: display.pillBg,
              color: display.color,
            }}
          >
            <span>{display.label}</span>
            {effectiveDaemon && display.kind === 'daemon_ready' && (
              <span className="font-mono opacity-85">· daemon</span>
            )}
          </span>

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
      </div>

      {/* 按需展开区：高对比分层（可选完整命令条 + 独立底色输出区），去冗余不重复 */}
      {expanded && (
        <div
          data-testid="exec-action-details"
          className="eri-disclosure-enter"
          style={{ borderTop: '1px solid var(--border-default)' }}
        >
          {showFullCommandStrip && meta.command && (
            <div
              className="flex min-w-0 items-baseline gap-2 px-3 py-2"
              style={{
                backgroundColor: headerBg,
                borderBottom: '1px solid var(--border-subtle)',
              }}
            >
              <span
                className="shrink-0 text-[11.5px] font-medium"
                style={{ color: 'var(--text-muted)' }}
              >
                命令
              </span>
              <div
                data-testid="exec-command-line"
                className="min-w-0 flex-1 overflow-x-auto whitespace-nowrap font-mono text-[12.5px] leading-[1.6]"
                style={{ color: 'var(--text-primary)' }}
              >
                $ {meta.command}
              </div>
            </div>
          )}

          <div
            className="space-y-2 px-3 py-2.5"
            style={{ backgroundColor: outputSurfaceBg }}
          >
            {/* 紧凑结果标题与最小必要上下文（不重复耗时/退出码，隐藏短命内部 ID） */}
            <div className="flex min-w-0 items-center justify-between gap-3 text-[11.5px]">
              <span
                className="shrink-0 font-medium tabular-nums"
                style={{
                  color:
                    display.kind === 'failed'
                      ? 'var(--status-danger-text)'
                      : 'var(--text-secondary)',
                }}
              >
                {outputSectionTitle}
              </span>

              {contextItems.length > 0 && (
                <div
                  className="flex min-w-0 items-center gap-1.5 overflow-x-auto whitespace-nowrap font-mono tabular-nums"
                  style={{ color: 'var(--text-muted)' }}
                >
                  {contextItems.map((item, idx) => (
                    <span
                      key={item.key}
                      data-testid={item.isPath ? 'exec-cwd-line' : undefined}
                      className="inline-flex shrink-0 items-center gap-1.5"
                      title={item.title}
                    >
                      {idx > 0 && (
                        <span aria-hidden="true" style={{ color: 'var(--text-faint)' }}>
                          ·
                        </span>
                      )}
                      <span>{item.label}</span>
                    </span>
                  ))}
                </div>
              )}
            </div>

            {controlError && (
              <div
                role="alert"
                data-testid="exec-control-error"
                className="rounded-md px-2.5 py-1.5 text-[12px] leading-[1.55]"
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
                className="py-0.5 text-[12.5px] leading-[1.6]"
                style={{
                  color:
                    display.kind === 'failed' && meta.errorMessage
                      ? 'var(--status-danger-text)'
                      : 'var(--text-secondary)',
                }}
              >
                {emptyOutputText}
              </div>
            ) : (
              <pre
                data-testid="exec-output-pre"
                className="m-0 max-h-64 overflow-x-auto overflow-y-auto whitespace-pre font-mono text-[12.5px] leading-[1.6]"
                style={{ color: 'var(--text-primary)' }}
              >
                {effectiveOutput}
              </pre>
            )}

            {(effectiveBlobRef || effectiveTruncated) && (
              <div
                data-testid="exec-truncation-hint"
                className="flex flex-wrap items-baseline gap-x-1.5 gap-y-1 pt-2 text-[12px] leading-[1.55]"
                style={{
                  borderTop: '1px solid var(--border-subtle)',
                  color: 'var(--text-secondary)',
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

            {overlay?.lastRefreshedEmpty && !hasEmptyOutput && (
              <div className="text-[12px]" style={{ color: 'var(--text-secondary)' }}>
                已核对最新游标，暂无新增输出。
              </div>
            )}
          </div>
        </div>
      )}
    </div>
  );
});
