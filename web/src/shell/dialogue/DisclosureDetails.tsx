import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  AlertTriangle,
  ArrowRight,
  Check,
  Copy,
  ExternalLink,
  RefreshCw,
  Send,
  ShieldAlert,
  Square,
} from 'lucide-react';
import {
  formatTaskApiError,
  getTask,
  readTaskOutput,
  stopTask,
  writeTaskInput,
  type TaskStatus,
} from '../../api/tasks';
import type { ActionItem, WebSearchHit } from '../../types/eri';
import {
  classifyWebError,
  extractWebDomain,
  sanitizeClickableWebUrl,
  sanitizeExecErrorMessage,
  sanitizeSafeWebUrl,
} from '../workbench/adapters';
import {
  deriveFallbackExecMeta,
  deriveFallbackWebMeta,
  formatCwdCompact,
  formatReadSegmentSummary,
  formatWebErrorReason,
  formatWebPaginationSummary,
  type ExecSummaryOverride,
} from './actionSummary';

const MAX_DISPLAY_OUTPUT_CHARS = 262_144;
const LONG_BODY_LINE_THRESHOLD = 8;
const LONG_BODY_CHAR_THRESHOLD = 480;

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

export interface LiveExecController {
  meta: ReturnType<typeof deriveFallbackExecMeta>;
  taskId?: string;
  override: ExecSummaryOverride;
  effectiveOutput: string;
  effectiveTruncated: boolean;
  effectiveTotalBytes?: number;
  effectiveErrorMessage?: string;
  effectiveStatus?: TaskStatus;
  isActiveTask: boolean;
  canRefresh: boolean;
  canStop: boolean;
  refreshing: boolean;
  stopping: boolean;
  sendingInput: boolean;
  controlError: string | null;
  lastRefreshedEmpty: boolean;
  handleRefreshOutput: () => Promise<void>;
  handleStopTask: () => Promise<void>;
  handleSendInput: (text: string) => Promise<boolean>;
}

export function useLiveExecTask(
  action: ActionItem,
  onForceExpand: () => void
): LiveExecController {
  const meta = action.execMeta ?? deriveFallbackExecMeta(action);
  const taskId = meta.taskId;
  const overlayKey = `${action.id}:${taskId ?? ''}`;

  const [liveState, setLiveState] = useState<LiveTaskOverlay | null>(null);
  const [refreshing, setRefreshing] = useState(false);
  const [stopping, setStopping] = useState(false);
  const [sendingInput, setSendingInput] = useState(false);
  const [controlError, setControlError] = useState<string | null>(null);

  const isMountedRef = useRef(true);
  const refreshAbortRef = useRef<AbortController | null>(null);
  const activeKeyRef = useRef(overlayKey);
  activeKeyRef.current = overlayKey;

  // Unmounting or switching views must never stop a running backend task (#7 U6).
  useEffect(() => {
    isMountedRef.current = true;
    return () => {
      isMountedRef.current = false;
      refreshAbortRef.current?.abort();
      refreshAbortRef.current = null;
    };
  }, []);

  const overlay = liveState && liveState.key === overlayKey ? liveState : null;
  const metaConvergedToTerminal = Boolean(
    overlay?.status === 'running' && meta.status && meta.status !== 'running'
  );
  const effectiveStatus = metaConvergedToTerminal ? meta.status : (overlay?.status ?? meta.status);
  const effectiveDaemon = metaConvergedToTerminal
    ? (meta.daemon ?? overlay?.daemon ?? false)
    : (overlay?.daemon ?? Boolean(meta.daemon));
  const effectiveExitCode = metaConvergedToTerminal
    ? (meta.exitCode ?? overlay?.exitCode)
    : (overlay?.exitCode ?? meta.exitCode);
  const effectiveDurationMs = metaConvergedToTerminal
    ? (meta.durationMs ?? action.durationMs ?? overlay?.durationMs)
    : (overlay?.durationMs ?? action.durationMs ?? meta.durationMs);
  const effectiveOutput = overlay ? overlay.output : (meta.output ?? '');
  const effectiveNextOffset = overlay ? overlay.nextOffset : (meta.nextOffset ?? 0);
  const effectiveTotalBytes =
    overlay?.totalBytes !== undefined && meta.totalBytes !== undefined
      ? Math.max(overlay.totalBytes, meta.totalBytes)
      : (overlay?.totalBytes ?? meta.totalBytes);
  const effectiveTruncated = overlay ? overlay.truncated : Boolean(meta.truncated);
  const effectiveEof = metaConvergedToTerminal
    ? (effectiveTotalBytes !== undefined ? effectiveNextOffset >= effectiveTotalBytes : Boolean(meta.eof))
    : (overlay ? overlay.eof : Boolean(meta.eof));
  const rawErrorMessage = metaConvergedToTerminal
    ? (meta.errorMessage ?? overlay?.errorMessage)
    : (overlay?.errorMessage ?? meta.errorMessage);
  const effectiveErrorMessage = sanitizeExecErrorMessage(rawErrorMessage, effectiveOutput);
  const hasUnreadOutput =
    effectiveTotalBytes !== undefined && effectiveNextOffset < effectiveTotalBytes;

  const isActiveTask =
    Boolean(taskId) && action.state === 'ACCEPTED' && effectiveStatus === 'running';
  const canStop = isActiveTask;
  const canRefresh =
    Boolean(taskId) &&
    action.state === 'ACCEPTED' &&
    (isActiveTask || (!effectiveEof && (effectiveTruncated || hasUnreadOutput)));

  const handleRefreshOutput = useCallback(async () => {
    if (!taskId || refreshing || stopping) return;
    const requestKey = overlayKey;
    const baseOutput = overlay ? overlay.output : (meta.output ?? '');
    const requestOffset = overlay ? overlay.nextOffset : (meta.nextOffset ?? 0);

    refreshAbortRef.current?.abort();
    const abortController = new AbortController();
    refreshAbortRef.current = abortController;

    onForceExpand();
    setRefreshing(true);
    setControlError(null);

    try {
      const chunk = await readTaskOutput(taskId, { offset: requestOffset }, abortController.signal);
      if (!isMountedRef.current || activeKeyRef.current !== requestKey) return;

      let nextOutput = baseOutput;
      if (chunk.offset > requestOffset) {
        const skipped = chunk.offset - requestOffset;
        const prefix = baseOutput ? (baseOutput.endsWith('\n') ? baseOutput : `${baseOutput}\n`) : '';
        nextOutput = `${prefix}… 早期输出有 ${skipped} 字节已从环形缓冲淘汰 …\n${chunk.output}`;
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
        exitCode: snap?.exit_code ?? overlay?.exitCode ?? meta.exitCode,
        durationMs: snap?.duration_ms ?? overlay?.durationMs ?? meta.durationMs,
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
  }, [taskId, refreshing, stopping, overlayKey, overlay, meta, onForceExpand]);

  const handleStopTask = useCallback(async () => {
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
      onForceExpand();
      setControlError(formatTaskApiError(error, '停止任务失败'));
    } finally {
      if (isMountedRef.current && activeKeyRef.current === requestKey) {
        setStopping(false);
      }
    }
  }, [taskId, stopping, overlayKey, overlay, meta, onForceExpand]);

  const handleSendInput = useCallback(
    async (text: string): Promise<boolean> => {
      if (!taskId || !text || sendingInput || stopping) return false;
      const requestKey = overlayKey;
      setSendingInput(true);
      setControlError(null);
      try {
        await writeTaskInput(taskId, { data: text, append_newline: true });
        if (!isMountedRef.current || activeKeyRef.current !== requestKey) return false;
        return true;
      } catch (error) {
        if (!isMountedRef.current || activeKeyRef.current !== requestKey) return false;
        setControlError(formatTaskApiError(error, '写入输入失败'));
        return false;
      } finally {
        if (isMountedRef.current && activeKeyRef.current === requestKey) {
          setSendingInput(false);
        }
      }
    },
    [taskId, sendingInput, stopping, overlayKey]
  );

  const override = useMemo<ExecSummaryOverride>(
    () => ({
      status: effectiveStatus,
      daemon: effectiveDaemon,
      exitCode: effectiveExitCode,
      durationMs: effectiveDurationMs,
    }),
    [effectiveStatus, effectiveDaemon, effectiveExitCode, effectiveDurationMs]
  );

  return {
    meta,
    taskId,
    override,
    effectiveOutput,
    effectiveTruncated,
    effectiveTotalBytes,
    effectiveErrorMessage,
    effectiveStatus,
    isActiveTask,
    canRefresh,
    canStop,
    refreshing,
    stopping,
    sendingInput,
    controlError,
    lastRefreshedEmpty: Boolean(overlay?.lastRefreshedEmpty),
    handleRefreshOutput,
    handleStopTask,
    handleSendInput,
  };
}

export function ExecDisclosureDetail({
  action,
  exec,
}: {
  action: ActionItem;
  exec: LiveExecController;
}) {
  const [copied, setCopied] = useState(false);
  const [stdinDraft, setStdinDraft] = useState('');
  const copyTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    return () => {
      if (copyTimerRef.current) clearTimeout(copyTimerRef.current);
    };
  }, []);

  const isBash = exec.meta.tool === 'bash';
  const compactCwd = exec.meta.cwd ? formatCwdCompact(exec.meta.cwd) : '';
  const commandText = isBash
    ? exec.meta.command || action.targetPath || action.title
    : `task ${exec.meta.taskAction ?? ''}${exec.taskId ? ` ${exec.taskId}` : ''}`.trim();

  const handleCopy = async () => {
    if (!commandText || typeof navigator === 'undefined' || !navigator.clipboard) return;
    try {
      await navigator.clipboard.writeText(commandText);
      setCopied(true);
      if (copyTimerRef.current) clearTimeout(copyTimerRef.current);
      copyTimerRef.current = setTimeout(() => setCopied(false), 1500);
    } catch {
      // Ignore clipboard unavailability in restricted environments.
    }
  };

  const hasEmptyOutput = exec.effectiveOutput.length === 0;
  const showUnreadGuidance = hasEmptyOutput && !exec.isActiveTask && exec.canRefresh;
  const showInlineError =
    Boolean(exec.effectiveErrorMessage) &&
    (showUnreadGuidance ||
      (!hasEmptyOutput && exec.effectiveErrorMessage!.trim() !== exec.effectiveOutput.trim()));
  const emptyText = showUnreadGuidance
    ? exec.effectiveTotalBytes
      ? `任务已有 ${exec.effectiveTotalBytes} B 输出，点击「刷新输出」拉取日志`
      : '任务仍有未读输出，点击「刷新输出」拉取日志'
    : exec.effectiveErrorMessage && hasEmptyOutput
      ? exec.effectiveErrorMessage
      : exec.meta.tool === 'task' && exec.meta.taskAction === 'input'
        ? exec.meta.bytesWritten !== undefined
          ? `已向任务标准输入写入 ${exec.meta.bytesWritten} 字节`
          : '已写入任务标准输入'
        : exec.isActiveTask
          ? exec.lastRefreshedEmpty
            ? '暂无新增输出，后台任务仍在运行'
            : '后台任务运行中，点击「刷新输出」拉取增量日志'
          : action.state === 'running' || action.state === 'pending'
            ? '命令执行中，等待输出…'
            : exec.effectiveStatus === 'timed_out'
              ? '命令超时被终止，无标准输出'
              : '无标准输出';

  const showTaskIdFooter =
    Boolean(exec.taskId) &&
    (!isBash ||
      Boolean(exec.meta.backgrounded) ||
      Boolean(exec.meta.daemon) ||
      exec.isActiveTask ||
      exec.effectiveStatus === 'stopped');

  return (
    <div data-testid="exec-action-details" className="space-y-2 text-[12.5px]">
      <div className="flex min-w-0 items-center justify-between gap-2">
        <div
          data-testid="exec-command-line"
          className="min-w-0 flex-1 overflow-x-auto whitespace-nowrap font-mono text-[12px] leading-[1.6]"
        >
          {isBash && compactCwd && (
            <span className="mr-1.5" style={{ color: 'var(--text-muted)' }} title={exec.meta.cwd}>
              {compactCwd}
            </span>
          )}
          {isBash && (
            <span className="mr-1.5" style={{ color: 'var(--text-muted)' }}>
              $
            </span>
          )}
          <span style={{ color: 'var(--text-primary)' }}>{commandText}</span>
          {!isBash && exec.meta.command && (
            <span className="ml-2" style={{ color: 'var(--text-secondary)' }}>
              $ {exec.meta.command}
            </span>
          )}
        </div>

        <button
          type="button"
          onClick={() => void handleCopy()}
          aria-label={copied ? '已复制命令' : '复制命令'}
          title={copied ? '已复制' : '复制命令'}
          className="eri-pressable-icon inline-flex h-6 w-6 shrink-0 items-center justify-center rounded-md text-[var(--text-muted)] hover:bg-[var(--bg-hover)] hover:text-[var(--text-primary)]"
        >
          {copied ? <Check size={12} /> : <Copy size={12} />}
        </button>
      </div>

      {exec.controlError && (
        <div
          role="alert"
          data-testid="exec-control-error"
          className="rounded-md px-2.5 py-1.5 text-[12px]"
          style={{
            backgroundColor: 'var(--status-danger-bg)',
            color: 'var(--status-danger-text)',
          }}
        >
          {exec.controlError}
        </div>
      )}

      {hasEmptyOutput ? (
        <div
          data-testid="exec-empty-output"
          className="text-[12px]"
          style={{
            color:
              !showUnreadGuidance && exec.effectiveErrorMessage
                ? 'var(--status-danger-text)'
                : 'var(--text-muted)',
          }}
        >
          {emptyText}
        </div>
      ) : (
        <pre
          data-testid="exec-output-pre"
          className="m-0 max-h-60 overflow-auto rounded-lg px-3 py-2 font-mono text-[12px] leading-[1.6] whitespace-pre"
          style={{
            backgroundColor: 'var(--bg-code)',
            color: 'var(--text-primary)',
          }}
        >
          {exec.effectiveOutput}
        </pre>
      )}

      {showInlineError && (
        <div
          data-testid="exec-error-message"
          className="text-[12px]"
          style={{ color: 'var(--status-danger-text)' }}
        >
          {exec.effectiveErrorMessage}
        </div>
      )}

      {(exec.meta.blobRef || exec.effectiveTruncated) && (
        <div
          data-testid="exec-truncation-hint"
          className="flex flex-wrap items-baseline gap-x-1.5 text-[12px]"
          style={{ color: 'var(--text-muted)' }}
        >
          {exec.meta.blobRef ? (
            <>
              <span>输出已截断，完整日志可通过</span>
              <code className="font-mono text-[12px]" style={{ color: 'var(--text-primary)' }}>
                {exec.meta.blobRef}
              </code>
              <span>回读</span>
            </>
          ) : (
            <span>
              {exec.canRefresh
                ? '输出已截断，点击「刷新输出」可继续拉取增量日志'
                : '超长输出已截断，当前展示有界片段'}
            </span>
          )}
        </div>
      )}

      {exec.isActiveTask && (
        <form
          onSubmit={(e) => {
            e.preventDefault();
            const payload = stdinDraft.trim();
            if (!payload) return;
            void exec.handleSendInput(payload).then((ok) => {
              if (ok) setStdinDraft('');
            });
          }}
          className="flex items-center gap-1.5 pt-0.5"
        >
          <input
            type="text"
            value={stdinDraft}
            onChange={(e) => setStdinDraft(e.target.value)}
            placeholder="向运行中任务写入标准输入…"
            aria-label="向任务写入标准输入"
            disabled={exec.sendingInput || exec.stopping}
            className="eri-search-input h-7 min-w-0 flex-1 rounded-md px-2.5 font-mono text-[12px]"
          />
          <button
            type="submit"
            disabled={!stdinDraft.trim() || exec.sendingInput || exec.stopping}
            className="eri-pressable inline-flex h-7 items-center gap-1 rounded-md border border-[var(--border-default)] px-2 text-[12px] text-[var(--text-primary)] hover:bg-[var(--bg-hover)]"
          >
            <Send size={12} className="shrink-0" />
            <span className="leading-none">发送</span>
          </button>
        </form>
      )}

      {(showTaskIdFooter || exec.lastRefreshedEmpty) && (
        <div className="flex flex-wrap items-center gap-2 text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
          {showTaskIdFooter && exec.taskId && <span className="font-mono">{exec.taskId}</span>}
          {exec.lastRefreshedEmpty && !hasEmptyOutput && <span>暂无新增输出</span>}
        </div>
      )}
    </div>
  );
}

export function ExecInlineControls({ exec }: { exec: LiveExecController }) {
  if (!exec.canRefresh && !exec.canStop) return null;
  return (
    <div className="flex shrink-0 items-center gap-1.5">
      {exec.canRefresh && (
        <button
          type="button"
          onClick={() => void exec.handleRefreshOutput()}
          disabled={exec.refreshing || exec.stopping}
          aria-busy={exec.refreshing}
          className="eri-pressable inline-flex min-h-6 items-center gap-1 rounded-md border border-[var(--border-default)] px-2 py-0.5 text-[12px] text-[var(--text-secondary)] hover:bg-[var(--bg-hover)] hover:text-[var(--text-primary)]"
        >
          <RefreshCw size={12} className={exec.refreshing ? 'shrink-0 animate-spin' : 'shrink-0'} />
          <span className="leading-none whitespace-nowrap">
            {exec.refreshing ? '刷新中' : '刷新输出'}
          </span>
        </button>
      )}
      {exec.canStop && (
        <button
          type="button"
          onClick={() => void exec.handleStopTask()}
          disabled={exec.stopping}
          aria-busy={exec.stopping}
          className="eri-pressable eri-text-action-danger inline-flex min-h-6 items-center gap-1 rounded-md border border-[var(--status-danger-border)] px-2 py-0.5 text-[12px]"
        >
          <Square size={12} className="shrink-0" />
          <span className="leading-none whitespace-nowrap">
            {exec.stopping ? '停止中' : '停止任务'}
          </span>
        </button>
      )}
    </div>
  );
}

function filterSafeHits(
  rawHits: WebSearchHit[] | undefined,
  upstreamFilteredCount: number | undefined
): { hits: WebSearchHit[]; filteredCount: number } {
  if (!rawHits || rawHits.length === 0) {
    return { hits: [], filteredCount: upstreamFilteredCount ?? 0 };
  }
  const safe: WebSearchHit[] = [];
  let localFiltered = 0;
  for (const hit of rawHits) {
    const safeUrl = sanitizeSafeWebUrl(hit.url);
    if (!safeUrl) {
      localFiltered += 1;
      continue;
    }
    const domain =
      (hit.domain && !/^[a-z][a-z0-9+.-]*:/i.test(hit.domain) ? hit.domain : undefined) ||
      extractWebDomain(safeUrl) ||
      '';
    safe.push({
      ...hit,
      url: safeUrl,
      domain,
      title: hit.title?.trim() || domain || safeUrl,
    });
  }
  return { hits: safe, filteredCount: (upstreamFilteredCount ?? 0) + localFiltered };
}

function countContentLines(content?: string): number {
  if (!content) return 0;
  const trimmed = content.endsWith('\n') ? content.slice(0, -1) : content;
  return trimmed ? trimmed.split('\n').length : 0;
}

export function getWebQuickOpenHref(action: ActionItem): string | null {
  const meta = action.webMeta ?? deriveFallbackWebMeta(action);
  if (
    meta.kind !== 'web_read' ||
    action.state === 'pending' ||
    action.state === 'running' ||
    action.state === 'UNKNOWN'
  ) {
    return null;
  }
  if (action.isError) {
    const classified =
      meta.errorKind !== undefined
        ? { errorKind: meta.errorKind }
        : classifyWebError(meta.errorCode, meta.errorMessage || action.outputPreview);
    if (
      classified.errorKind === 'ssrf_blocked' ||
      classified.errorKind === 'capability_unavailable'
    ) {
      return null;
    }
  }
  return sanitizeClickableWebUrl(meta.finalUrl) ?? sanitizeClickableWebUrl(meta.url);
}

export function WebDisclosureDetail({ action }: { action: ActionItem }) {
  const meta = action.webMeta ?? deriveFallbackWebMeta(action);
  const [bodyExpanded, setBodyExpanded] = useState(false);

  const isError = Boolean(action.isError);
  const isPending = action.state === 'pending';
  const isRunning = action.state === 'running';

  const { hits: safeHits, filteredCount } = useMemo(
    () => filterSafeHits(meta.hits, meta.filteredHitCount),
    [meta.hits, meta.filteredHitCount]
  );

  const resolvedError = useMemo(() => {
    if (!isError) return null;
    const rawMsg = meta.errorMessage || action.outputPreview || '';
    const classified =
      meta.errorKind !== undefined
        ? { errorKind: meta.errorKind, httpStatus: meta.httpStatus }
        : classifyWebError(meta.errorCode, rawMsg);
    return {
      kind: classified.errorKind,
      label: formatWebErrorReason(classified.errorKind, classified.httpStatus, meta.kind),
      message: rawMsg,
    };
  }, [isError, meta.errorMessage, meta.errorKind, meta.httpStatus, meta.errorCode, meta.kind, action.outputPreview]);

  if (meta.kind === 'search') {
    const metaParts = [
      meta.provider,
      meta.allowedDomains?.length ? `限定: ${meta.allowedDomains.join(', ')}` : '',
      meta.blockedDomains?.length ? `排除: ${meta.blockedDomains.join(', ')}` : '',
      meta.recency ? `时效: ${meta.recency}` : '',
    ].filter(Boolean);

    const isConfirmedEmpty =
      meta.hits !== undefined ? safeHits.length === 0 : meta.resultCount === 0;

    return (
      <div data-testid="web-search-details" className="space-y-2 text-[12.5px]">
        {metaParts.length > 0 && (
          <div className="text-[12px]" style={{ color: 'var(--text-muted)' }}>
            {metaParts.join(' · ')}
          </div>
        )}

        {isError ? (
          <div data-testid="web-search-error" className="space-y-1">
            <div
              data-testid="web-error-reason"
              className="flex items-center gap-1.5 font-medium"
              style={{ color: 'var(--status-danger-text)' }}
            >
              {resolvedError?.kind === 'ssrf_blocked' ? (
                <ShieldAlert size={14} className="shrink-0" />
              ) : (
                <AlertTriangle size={14} className="shrink-0" />
              )}
              <span>{resolvedError?.label ?? '搜索失败'}</span>
            </div>
            {resolvedError?.message && (
              <div
                data-testid="web-error-message"
                className="whitespace-pre-wrap break-words leading-[1.6]"
                style={{ color: 'var(--text-secondary)' }}
              >
                {resolvedError.message}
              </div>
            )}
          </div>
        ) : isPending || isRunning ? (
          <div style={{ color: 'var(--text-muted)' }}>正在检索公开网页来源…</div>
        ) : safeHits.length === 0 ? (
          <div
            data-testid={isConfirmedEmpty ? 'web-search-empty' : 'web-search-syncing'}
            className="whitespace-pre-wrap break-words"
            style={{ color: 'var(--text-muted)' }}
          >
            {isConfirmedEmpty
              ? meta.query
                ? `未找到与「${meta.query}」匹配的公开网页来源。`
                : '未找到匹配的公开网页来源。'
              : action.outputPreview?.trim() || '正在同步搜索结果详情…'}
          </div>
        ) : (
          <ol className="m-0 list-none space-y-2 p-0">
            {safeHits.map((hit, idx) => {
              const clickableHitUrl = sanitizeClickableWebUrl(hit.url);
              return (
                <li key={`${hit.url}-${idx}`} data-testid="web-search-hit" className="flex min-w-0 items-start gap-2">
                  <span
                    className="mt-0.5 w-4 shrink-0 font-mono text-[11.5px] tabular-nums"
                    style={{ color: 'var(--text-muted)' }}
                  >
                    {idx + 1}.
                  </span>
                  <div className="min-w-0 flex-1 space-y-0.5">
                    {clickableHitUrl ? (
                      <a
                        href={clickableHitUrl}
                        target="_blank"
                        rel="noopener noreferrer"
                        className="inline-flex max-w-full items-center gap-1 text-[13px] font-medium text-[var(--text-primary)] transition-colors hover:text-[var(--accent-text)]"
                        title={clickableHitUrl}
                      >
                        <span className="truncate">{hit.title}</span>
                        <ExternalLink size={12} className="shrink-0 opacity-65" />
                      </a>
                    ) : (
                      <span
                        className="inline-flex max-w-full items-center gap-1.5 text-[13px] font-medium"
                        style={{ color: 'var(--text-primary)' }}
                        title={hit.url}
                      >
                        <span className="truncate">{hit.title}</span>
                        <span
                          className="shrink-0 text-[11px] font-normal"
                          style={{ color: 'var(--text-muted)' }}
                        >
                          本地/内网地址
                        </span>
                      </span>
                    )}
                    <div className="flex flex-wrap items-center gap-x-2 text-[12px]" style={{ color: 'var(--text-muted)' }}>
                      <span className="font-mono" data-testid="web-hit-domain">
                        {clickableHitUrl ? hit.domain : hit.url}
                      </span>
                      {hit.publishedAt && <span className="tabular-nums">· {hit.publishedAt}</span>}
                    </div>
                    {hit.snippet && (
                      <p
                        data-testid="web-hit-snippet"
                        className="m-0 line-clamp-2 leading-[1.55]"
                        style={{ color: 'var(--text-secondary)' }}
                      >
                        {hit.snippet}
                      </p>
                    )}
                  </div>
                </li>
              );
            })}
          </ol>
        )}

        <div className="flex flex-wrap items-center gap-x-2 text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
          <span>外部网页来源 · 非受信任输入</span>
          {filteredCount > 0 && (
            <span data-testid="web-filtered-notice" style={{ color: 'var(--status-warning-text)' }}>
              · 已过滤 {filteredCount} 条非 http(s) 链接
            </span>
          )}
        </div>
      </div>
    );
  }

  const safeUrl = sanitizeSafeWebUrl(meta.url);
  const safeFinalUrl = sanitizeSafeWebUrl(meta.finalUrl);
  const clickableUrl = sanitizeClickableWebUrl(meta.url);
  const clickableFinalUrl = sanitizeClickableWebUrl(meta.finalUrl);
  const canLink =
    !isPending &&
    !isRunning &&
    action.state !== 'UNKNOWN' &&
    resolvedError?.kind !== 'ssrf_blocked' &&
    resolvedError?.kind !== 'capability_unavailable';
  const hasRedirect = Boolean(
    meta.finalUrl &&
      (safeUrl && safeFinalUrl
        ? safeFinalUrl !== safeUrl
        : meta.finalUrl.trim() !== (meta.url?.trim() ?? ''))
  );
  const paginationSummary = !isError ? formatWebPaginationSummary(meta) : '';
  const content = meta.content ?? '';
  const lineCount = countContentLines(content);
  const isLongBody =
    Boolean(meta.truncated) ||
    lineCount > LONG_BODY_LINE_THRESHOLD ||
    content.length > LONG_BODY_CHAR_THRESHOLD;

  return (
    <div data-testid="web-read-details" className="space-y-2 text-[12.5px]">
      <div className="space-y-1">
        {meta.title && (
          <div data-testid="web-read-title" className="font-medium" style={{ color: 'var(--text-primary)' }}>
            {meta.title}
          </div>
        )}
        {meta.url && (
          <div data-testid="web-read-url" className="flex min-w-0 items-center gap-1.5 text-[12px]">
            {canLink && clickableUrl ? (
              <a
                href={clickableUrl}
                target="_blank"
                rel="noopener noreferrer"
                className="eri-text-action-accent inline-flex min-w-0 items-center gap-1 font-mono"
                title={clickableUrl}
              >
                <span className="truncate">{meta.url}</span>
                <ExternalLink size={12} className="shrink-0" />
              </a>
            ) : (
              <span className="min-w-0 truncate font-mono" style={{ color: 'var(--text-muted)' }}>
                {meta.url}
              </span>
            )}
          </div>
        )}
        {hasRedirect && meta.finalUrl && (
          <div data-testid="web-read-redirect" className="flex min-w-0 items-center gap-1.5 text-[12px]">
            <ArrowRight size={12} className="shrink-0" style={{ color: 'var(--accent-text)' }} />
            <span className="shrink-0" style={{ color: 'var(--text-muted)' }}>
              重定向至
            </span>
            {canLink && clickableFinalUrl ? (
              <a
                href={clickableFinalUrl}
                target="_blank"
                rel="noopener noreferrer"
                className="eri-text-action-accent inline-flex min-w-0 items-center gap-1 font-mono"
                title={clickableFinalUrl}
              >
                <span className="truncate">{clickableFinalUrl}</span>
                <ExternalLink size={12} className="shrink-0" />
              </a>
            ) : (
              <span className="min-w-0 truncate font-mono" style={{ color: 'var(--text-muted)' }}>
                {meta.finalUrl}
              </span>
            )}
          </div>
        )}
        {paginationSummary && (
          <div data-testid="web-read-pagination" className="text-[12px]" style={{ color: 'var(--text-muted)' }}>
            {paginationSummary}
          </div>
        )}
      </div>

      {isError ? (
        <div data-testid="web-read-error" className="space-y-1">
          <div
            data-testid="web-error-reason"
            className="flex items-center gap-1.5 font-medium"
            style={{ color: 'var(--status-danger-text)' }}
          >
            {resolvedError?.kind === 'ssrf_blocked' ? (
              <ShieldAlert size={14} className="shrink-0" />
            ) : (
              <AlertTriangle size={14} className="shrink-0" />
            )}
            <span>{resolvedError?.label ?? '网页读取失败'}</span>
          </div>
          {resolvedError?.message && (
            <div
              data-testid="web-error-message"
              className="whitespace-pre-wrap break-words leading-[1.6]"
              style={{ color: 'var(--text-secondary)' }}
            >
              {resolvedError.message}
            </div>
          )}
        </div>
      ) : isPending || isRunning ? (
        <div style={{ color: 'var(--text-muted)' }}>正在提取网页正文…</div>
      ) : !content ? (
        <div data-testid="web-read-empty" style={{ color: 'var(--text-muted)' }}>
          {meta.content === undefined && action.outputPreview?.trim()
            ? action.outputPreview.trim()
            : '网页正文为空或未提取到可读文本。'}
        </div>
      ) : (
        <div className="space-y-1.5">
          {isLongBody && (
            <div className="flex items-center justify-between gap-2 text-[12px]">
              <span style={{ color: 'var(--text-muted)' }}>
                {bodyExpanded ? `正文片段（${lineCount} 行）` : `长正文已折叠（${lineCount} 行）`}
              </span>
              <button
                type="button"
                data-testid="web-read-body-toggle"
                aria-expanded={bodyExpanded}
                onClick={() => setBodyExpanded((v) => !v)}
                className="eri-text-action text-[12px] font-medium"
              >
                {bodyExpanded ? '收起正文' : '展开正文'}
              </button>
            </div>
          )}
          {(!isLongBody || bodyExpanded) && (
            <div
              data-testid="web-read-content"
              className="max-h-64 overflow-auto rounded-lg px-3 py-2 whitespace-pre-wrap break-words text-[12.5px] leading-[1.65]"
              style={{
                backgroundColor: 'var(--bg-code)',
                color: 'var(--text-primary)',
              }}
            >
              {content}
            </div>
          )}
          {meta.truncated && (
            <div data-testid="web-read-truncation-hint" className="text-[12px]" style={{ color: 'var(--text-muted)' }}>
              {meta.nextOffset
                ? `内容已分页截断，后续可传入 offset=${meta.nextOffset} 继续读取`
                : '网页正文较长已截断，当前仅展示有界片段'}
            </div>
          )}
        </div>
      )}

      <div className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
        外部网页内容 · 非受信任输入
      </div>
    </div>
  );
}

export function GenericDisclosureDetail({ action }: { action: ActionItem }) {
  const isBlocked = action.state === 'BLOCKED';
  const isError = Boolean(action.isError);
  const readSummary = action.readMeta && !isError ? formatReadSegmentSummary(action.readMeta) : '';

  return (
    <div className="space-y-2 text-[12.5px]">
      {isBlocked && action.policyReason && (
        <p className="m-0" style={{ color: 'var(--status-danger-text)' }}>
          {action.policyReason}
        </p>
      )}

      {action.readMeta && !isError ? (
        <div className="space-y-1.5">
          <div className="font-mono text-[12px] break-all" style={{ color: 'var(--text-primary)' }}>
            {action.readMeta.path}
          </div>
          {readSummary && (
            <div className="text-[12px]" style={{ color: 'var(--text-muted)' }}>
              {readSummary}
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
                color: isError ? 'var(--status-danger-text)' : 'var(--text-secondary)',
              }}
            >
              {action.outputPreview}
            </div>
          )}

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

          {!action.diff && !action.outputPreview && (
            <pre
              className="m-0 overflow-x-auto rounded-lg p-2.5 font-mono text-[12px] leading-[1.55]"
              style={{
                backgroundColor: 'var(--bg-code)',
                color: 'var(--text-secondary)',
              }}
            >
              {JSON.stringify(action.argsJson ?? {}, null, 2)}
            </pre>
          )}
        </>
      )}
    </div>
  );
}
