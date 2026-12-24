import type { TaskStatus } from '../../api/tasks';
import type {
  ActionItem,
  ExecActionMeta,
  ExecTaskOperation,
  ReadActionMeta,
  WebActionMeta,
  WebErrorKind,
} from '../../types/eri';
import {
  classifyWebError,
  extractWebDomain,
  isWebUrlOrCanonicalTarget,
  sanitizeSafeWebUrl,
  stripWebTargetPrefix,
} from '../workbench/adapters';

export type DisclosureTone = 'neutral' | 'running' | 'success' | 'danger' | 'muted';

export interface ExecSummaryOverride {
  status?: TaskStatus;
  daemon?: boolean;
  exitCode?: number;
  durationMs?: number;
}

export interface ActionRowSummary {
  tone: DisclosureTone;
  label: string;
  detail?: string;
  monoDetail?: string;
  suffix?: string;
  dangerSuffix?: string;
  diff?: { added: number; removed: number };
  title: string;
}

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

export function formatDuration(ms?: number): string {
  if (ms === undefined || !Number.isFinite(ms) || ms <= 0) return '';
  if (ms < 1000) return `${Math.round(ms)}ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(1)}s`;
  const mins = Math.floor(ms / 60_000);
  const secs = Math.round((ms % 60_000) / 1000);
  return `${mins}m ${secs}s`;
}

export function collapseCommandLine(raw: string): string {
  return raw.replace(/\s+/g, ' ').trim();
}

export function formatCwdCompact(cwd: string): string {
  const normalized = cwd.replace(/\/+$/, '');
  if (/(?:^|\/)scratch\/ses_[A-Za-z0-9_-]+$/.test(normalized)) {
    return '草稿目录';
  }
  const parts = normalized.split('/').filter(Boolean);
  if (parts.length <= 2) return normalized;
  return `~/${parts.slice(-2).join('/')}`;
}

export function formatSyntheticNoteLabel(source?: string): string {
  switch (source) {
    case 'length_continue':
      return '系统续写 · 已达输出长度上限，自动请求继续生成';
    case 'completion_check':
      return '系统校验 · 检测到任务可能尚未收尾，已要求补充核实';
    case 'loop_hook':
      return '系统校验 · 运行收尾钩子已补充提示';
    case 'handoff':
      return '系统交接 · 已继承上一会话的上下文摘要';
    default:
      return '系统注记 · 内部自动注入提示';
  }
}

export function formatWebErrorReason(
  errorKind: WebErrorKind | undefined,
  httpStatus: number | undefined,
  kind: 'search' | 'web_read'
): string {
  switch (errorKind) {
    case 'anti_bot':
      return httpStatus !== undefined ? `触发反爬拦截（HTTP ${httpStatus}）` : '触发反爬验证拦截';
    case 'rate_limited':
      return httpStatus !== undefined ? `请求频率受限（HTTP ${httpStatus}）` : '请求频率受限';
    case 'upstream_error':
      return httpStatus !== undefined ? `上游服务异常（HTTP ${httpStatus}）` : '上游搜索服务异常';
    case 'timeout':
      return '请求超时';
    case 'not_found':
      return '页面不存在（HTTP 404）';
    case 'http_status':
      if (httpStatus === 403) return '访问受限（HTTP 403）';
      if (httpStatus === 429) return '请求频率受限（HTTP 429）';
      if (httpStatus !== undefined && httpStatus >= 500) {
        return `目标站点异常（HTTP ${httpStatus}）`;
      }
      return httpStatus !== undefined ? `HTTP ${httpStatus} 错误` : 'HTTP 响应异常';
    case 'ssrf_blocked':
      return 'SSRF 安全策略拦截';
    case 'binary_unsupported':
      return '二进制内容拒读';
    case 'unreachable':
      return '目标不可访问';
    case 'too_many_redirects':
      return '重定向次数过多';
    case 'body_too_large':
      return '页面体积超限';
    case 'capability_unavailable':
      return 'Web 能力未启用';
    case 'invalid_request':
      return '参数或地址无效';
    default:
      return kind === 'search' ? '搜索失败' : '网页读取失败';
  }
}

export function formatReadRangeInline(meta?: ReadActionMeta): string {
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

export function formatReadSegmentSummary(meta: ReadActionMeta): string {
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

export function formatWebLineRangeCompact(meta: WebActionMeta): string {
  if (meta.totalLines === 0 && !meta.truncated) return '空页面';
  if (meta.startLine && meta.endLine) {
    if (meta.totalLines && meta.totalLines > meta.endLine) {
      return `L${meta.startLine}–${meta.endLine} / ${meta.totalLines}`;
    }
    return `L${meta.startLine}–${meta.endLine}`;
  }
  if (meta.truncated) return '已截断';
  return '';
}

export function formatWebPaginationSummary(meta: WebActionMeta): string {
  const parts: string[] = [];
  if (meta.contentType) parts.push(meta.contentType);
  if (meta.totalLines === 0 && !meta.truncated) {
    parts.push('正文为空（0 行）');
  } else if (meta.startLine && meta.endLine) {
    parts.push(
      meta.totalLines
        ? `第 ${meta.startLine}–${meta.endLine} 行 · 共 ${meta.totalLines} 行`
        : `第 ${meta.startLine}–${meta.endLine} 行`
    );
  }
  if (meta.truncated) {
    parts.push(meta.nextOffset ? `已分页截断 · 下一页从第 ${meta.nextOffset} 行起` : '已分页截断');
  }
  return parts.join(' · ');
}

export function deriveFallbackExecMeta(action: ActionItem): ExecActionMeta {
  const tool: 'bash' | 'task' = action.toolName === 'task' ? 'task' : 'bash';
  const args = action.argsJson ?? {};
  const argCommand =
    typeof args.command === 'string' && args.command.trim()
      ? args.command.trim()
      : typeof args.cmd === 'string' && args.cmd.trim()
        ? args.cmd.trim()
        : undefined;
  const description =
    tool === 'bash' && typeof args.description === 'string' && args.description.trim()
      ? args.description.trim()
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
    typeof args.task_id === 'string' && args.task_id.trim() ? args.task_id.trim() : undefined;
  const cwd = typeof args.cwd === 'string' && args.cwd.trim() ? args.cwd.trim() : undefined;

  const targetCmd = action.targetPath?.replace(/^bash:(?:daemon:)?/, '').trim() || undefined;

  return {
    tool,
    command:
      tool === 'bash' ? argCommand || targetCmd || action.argsSummary || undefined : undefined,
    description,
    taskAction,
    taskId,
    daemon: args.daemon === true ? true : undefined,
    cwd,
    durationMs: action.durationMs,
    blobRef: action.blobRef?.startsWith('blob://') ? action.blobRef : undefined,
    output: action.outputPreview,
  };
}

export function deriveFallbackWebMeta(action: ActionItem): WebActionMeta {
  const args = action.argsJson ?? {};
  const isError = Boolean(action.isError);
  if (action.toolName === 'search') {
    const query =
      (typeof args.query === 'string' && args.query.trim()) ||
      stripWebTargetPrefix(action.targetPath) ||
      undefined;
    const errorMessage = isError ? action.outputPreview : undefined;
    const classified = isError ? classifyWebError(undefined, errorMessage) : undefined;
    return {
      kind: 'search',
      query,
      errorKind: classified?.errorKind,
      httpStatus: classified?.httpStatus,
      errorMessage,
    };
  }
  const rawPath =
    (typeof args.path === 'string' && args.path.trim()) || action.targetPath || undefined;
  const url = stripWebTargetPrefix(rawPath) || undefined;
  const errorMessage = isError ? action.outputPreview : undefined;
  const classified = isError ? classifyWebError(undefined, errorMessage) : undefined;
  return {
    kind: 'web_read',
    url,
    domain: extractWebDomain(url),
    content: !isError ? action.outputPreview : undefined,
    errorKind: classified?.errorKind,
    httpStatus: classified?.httpStatus,
    errorMessage,
  };
}

function formatUrlCompact(rawUrl: string): string {
  try {
    const parsed = new URL(rawUrl);
    const pathAndQuery = `${parsed.pathname === '/' ? '' : parsed.pathname}${parsed.search}`;
    return pathAndQuery ? `${parsed.hostname}${pathAndQuery}` : parsed.hostname;
  } catch {
    return rawUrl;
  }
}

function formatTaskSummary(
  meta: ExecActionMeta,
  tone: DisclosureTone,
  dangerSuffix: string | undefined,
  statusSuffix: string | undefined,
  durationLabel: string
): ActionRowSummary {
  const taskId = meta.taskId;
  const compactCmd = meta.command ? collapseCommandLine(meta.command) : '';
  let label = '后台任务';
  let monoDetail = taskId;
  const extraParts: string[] = [];

  switch (meta.taskAction) {
    case 'list':
      label = '查看后台任务';
      monoDetail = undefined;
      if (meta.taskCount !== undefined) {
        extraParts.push(meta.taskCount === 0 ? '当前无运行中任务' : `共 ${meta.taskCount} 个任务`);
      }
      break;
    case 'status':
      label = '查询任务状态';
      monoDetail = [taskId, compactCmd].filter(Boolean).join(' · ') || undefined;
      break;
    case 'output':
      label = '读取任务输出';
      break;
    case 'input':
      label = '写入任务输入';
      if (meta.bytesWritten !== undefined) extraParts.push(`${meta.bytesWritten} B`);
      break;
    case 'stop':
      label = '停止后台任务';
      monoDetail = [taskId, compactCmd].filter(Boolean).join(' · ') || undefined;
      break;
  }

  if (statusSuffix) extraParts.push(statusSuffix);
  if (durationLabel) extraParts.push(durationLabel);

  return {
    tone,
    label,
    monoDetail,
    suffix: extraParts.length > 0 ? extraParts.join(' · ') : undefined,
    dangerSuffix,
    title: [label, monoDetail].filter(Boolean).join(' '),
  };
}

export function summarizeActionRow(
  action: ActionItem,
  execOverride?: ExecSummaryOverride
): ActionRowSummary {
  const path = action.readMeta?.path || action.targetPath || '';
  const baseName = path ? path.split('/').pop() || path : '';

  if (action.state === 'BLOCKED') {
    const target = path || action.title;
    const isWrite = action.toolName === 'write' || action.toolName === 'edit';
    return {
      tone: 'danger',
      label: isWrite ? `PolicyHook 已拦截越界写入 · ${target}` : `PolicyHook 已拦截 · ${target}`,
      title: target,
    };
  }

  if (action.toolName === 'bash' || action.toolName === 'task') {
    const meta = action.execMeta ?? deriveFallbackExecMeta(action);
    const status = execOverride?.status ?? meta.status;
    const daemon = execOverride?.daemon ?? Boolean(meta.daemon);
    const exitCode = execOverride?.exitCode ?? meta.exitCode;
    const durationMs = execOverride?.durationMs ?? action.durationMs ?? meta.durationMs;
    const durationLabel = formatDuration(durationMs);

    const isPending = action.state === 'pending';
    const isRunning = action.state === 'running' || status === 'running';
    const isTimedOut = status === 'timed_out';
    const isStopped = status === 'stopped';
    const isFailed =
      isTimedOut ||
      status === 'failed' ||
      (exitCode !== undefined && exitCode !== 0) ||
      Boolean(action.isError);

    const tone: DisclosureTone = isFailed
      ? 'danger'
      : isRunning
        ? 'running'
        : isPending || isStopped
          ? 'muted'
          : 'success';

    const dangerSuffix = isTimedOut
      ? exitCode !== undefined
        ? `执行超时 · 退出码 ${exitCode}`
        : '执行超时'
      : isFailed
        ? exitCode !== undefined
          ? `退出码 ${exitCode}`
          : '执行失败'
        : undefined;

    const statusSuffix =
      status === 'running'
        ? daemon
          ? '后台服务'
          : meta.backgrounded
            ? '后台运行中'
            : undefined
        : isStopped
          ? '已停止'
          : undefined;

    if (meta.tool === 'task') {
      return formatTaskSummary(meta, tone, dangerSuffix, statusSuffix, durationLabel);
    }

    const compactCmd = meta.command ? collapseCommandLine(meta.command) : '';
    const suffixParts = [statusSuffix, durationLabel].filter(Boolean) as string[];
    const desc =
      meta.description ||
      (typeof action.argsJson?.description === 'string' && action.argsJson.description.trim()
        ? action.argsJson.description.trim()
        : undefined);

    if (desc) {
      return {
        tone,
        label: desc,
        suffix: suffixParts.length > 0 ? suffixParts.join(' · ') : undefined,
        dangerSuffix,
        title: compactCmd ? `${desc} — ${compactCmd}` : desc,
      };
    }

    const fallbackCmd = compactCmd || action.targetPath || action.title;
    return {
      tone,
      label: isPending ? '等待命令' : '运行',
      monoDetail: fallbackCmd,
      suffix: suffixParts.length > 0 ? suffixParts.join(' · ') : undefined,
      dangerSuffix,
      title: fallbackCmd,
    };
  }

  if (isWebAction(action)) {
    const meta = action.webMeta ?? deriveFallbackWebMeta(action);
    const isPending = action.state === 'pending';
    const isRunning = action.state === 'running';
    const isError = Boolean(action.isError);
    const durationLabel = formatDuration(action.durationMs);
    const tone: DisclosureTone = isError
      ? 'danger'
      : isRunning
        ? 'running'
        : isPending
          ? 'muted'
          : 'success';

    const errorInfo = isError
      ? meta.errorKind !== undefined
        ? { errorKind: meta.errorKind, httpStatus: meta.httpStatus }
        : classifyWebError(meta.errorCode, meta.errorMessage || action.outputPreview)
      : undefined;
    const dangerSuffix = errorInfo
      ? formatWebErrorReason(errorInfo.errorKind, errorInfo.httpStatus, meta.kind)
      : undefined;

    if (meta.kind === 'search') {
      const count = meta.hits !== undefined ? meta.hits.length : meta.resultCount;
      const suffixParts = [
        !isError && !isPending && !isRunning && count !== undefined ? `${count} 条来源` : '',
        durationLabel,
      ].filter(Boolean);
      return {
        tone,
        label: isPending ? '等待搜索' : isRunning ? '搜索' : isError ? '搜索失败' : '已搜索',
        detail: meta.query || action.title,
        suffix: suffixParts.length > 0 ? suffixParts.join(' · ') : undefined,
        dangerSuffix,
        title: meta.query || action.title,
      };
    }

    const safeUrl = sanitizeSafeWebUrl(meta.url);
    const safeFinalUrl = sanitizeSafeWebUrl(meta.finalUrl);
    const effectiveDomain = meta.domain || (safeUrl ? extractWebDomain(safeUrl) : undefined);
    const effectiveFinalDomain =
      meta.finalDomain || (safeFinalUrl ? extractWebDomain(safeFinalUrl) : undefined);
    const hasRedirect = Boolean(
      meta.finalUrl &&
        (safeUrl && safeFinalUrl
          ? safeFinalUrl !== safeUrl
          : meta.finalUrl.trim() !== (meta.url?.trim() ?? ''))
    );
    const primary =
      meta.title || effectiveDomain || (meta.url ? formatUrlCompact(meta.url) : action.title);
    const suffixParts = [
      meta.title && effectiveDomain ? effectiveDomain : '',
      !isError && hasRedirect
        ? effectiveFinalDomain && effectiveFinalDomain !== effectiveDomain
          ? `→ ${effectiveFinalDomain}`
          : '已重定向'
        : '',
      !isError ? formatWebLineRangeCompact(meta) : '',
      durationLabel,
    ].filter(Boolean);

    return {
      tone,
      label: isPending
        ? '等待读取网页'
        : isRunning
          ? '读取网页'
          : isError
            ? '网页读取失败'
            : '已读取网页',
      detail: primary,
      suffix: suffixParts.length > 0 ? suffixParts.join(' · ') : undefined,
      dangerSuffix,
      title: meta.finalUrl || meta.url || action.title,
    };
  }

  const isError = Boolean(action.isError);
  const isRunning = action.state === 'running';
  const isPending = action.state === 'pending';
  const tone: DisclosureTone = isError
    ? 'danger'
    : isRunning
      ? 'running'
      : isPending
        ? 'muted'
        : 'success';
  const durationLabel = formatDuration(action.durationMs);

  if (action.toolName === 'read' || action.toolName === 'read_file') {
    const rangeInline = !isError ? formatReadRangeInline(action.readMeta) : '';
    const label = isError
      ? baseName
        ? `读取失败 · ${baseName}`
        : '读取失败'
      : isRunning
        ? baseName
          ? `读取 ${baseName}`
          : '读取文件'
        : isPending
          ? baseName
            ? `等待读取 ${baseName}`
            : '等待读取'
          : baseName
            ? `已读取 ${baseName}`
            : '已读取文件';
    return {
      tone,
      label,
      suffix: [rangeInline, durationLabel].filter(Boolean).join(' · ') || undefined,
      title: path || action.title,
    };
  }

  if (action.toolName === 'edit' || action.toolName === 'write') {
    const isWrite = action.toolName === 'write';
    const label = isError
      ? `${isWrite ? '写入' : '修改'}失败${baseName ? ` · ${baseName}` : ''}`
      : isRunning
        ? `${isWrite ? '写入' : '修改'}${baseName ? ` ${baseName}` : '文件'}`
        : isPending
          ? `等待${isWrite ? '写入' : '修改'}${baseName ? ` ${baseName}` : ''}`
          : `已${isWrite ? '写入' : '修改'}${baseName ? ` ${baseName}` : '文件'}`;
    return {
      tone,
      label,
      diff: action.diff
        ? { added: action.diff.addedLines, removed: action.diff.removedLines }
        : undefined,
      suffix: durationLabel || undefined,
      title: path || action.title,
    };
  }

  if (action.toolName === 'grep_search' || action.toolName === 'glob_files') {
    const pattern =
      (typeof action.argsJson?.pattern === 'string' && action.argsJson.pattern.trim()) ||
      action.targetPath ||
      '';
    const verb = action.toolName === 'grep_search' ? '搜索符号' : '查找文件';
    return {
      tone,
      label: isError ? `${verb}失败` : verb,
      monoDetail: pattern || undefined,
      suffix: durationLabel || undefined,
      title: pattern || action.title,
    };
  }

  if (action.toolName === 'list_dir' || action.toolName === 'read_blob') {
    const verb = action.toolName === 'list_dir' ? '浏览目录' : '回读日志';
    return {
      tone,
      label: isError ? `${verb}失败` : verb,
      monoDetail: path || undefined,
      suffix: durationLabel || undefined,
      title: path || action.title,
    };
  }

  return {
    tone,
    label: isError ? `执行失败 · ${action.title}` : action.title,
    suffix: durationLabel || undefined,
    title: path || action.title,
  };
}
