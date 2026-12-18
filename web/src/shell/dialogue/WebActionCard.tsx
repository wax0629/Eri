import { memo, useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import {
  AlertTriangle,
  ArrowRight,
  Check,
  ChevronDown,
  Clock,
  ExternalLink,
  FileText,
  Globe,
  Loader2,
  Search,
  ShieldAlert,
} from 'lucide-react';
import type {
  ActionItem,
  ThemeMode,
  WebActionMeta,
  WebErrorKind,
  WebSearchHit,
} from '../../types/eri';
import {
  classifyWebError,
  extractWebDomain,
  sanitizeSafeWebUrl,
  stripWebTargetPrefix,
} from '../workbench/adapters';

export type WebDisplayStatus = 'pending' | 'running' | 'success' | 'error';

const LONG_BODY_LINE_THRESHOLD = 8;
const LONG_BODY_CHAR_THRESHOLD = 480;

function formatDuration(ms?: number): string {
  if (ms === undefined || !Number.isFinite(ms) || ms < 0) return '';
  if (ms < 1000) return `${Math.round(ms)}ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(1)}s`;
  const mins = Math.floor(ms / 60_000);
  const secs = Math.round((ms % 60_000) / 1000);
  return `${mins}m ${secs}s`;
}

function formatErrorReasonLabel(
  errorKind: WebErrorKind | undefined,
  httpStatus: number | undefined,
  kind: 'search' | 'web_read'
): string {
  switch (errorKind) {
    case 'timeout':
      return '请求超时';
    case 'not_found':
      return '页面不存在（404）';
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

function formatUrlCompact(rawUrl: string): string {
  try {
    const parsed = new URL(rawUrl);
    const pathAndQuery = `${parsed.pathname === '/' ? '' : parsed.pathname}${parsed.search}`;
    return pathAndQuery ? `${parsed.hostname}${pathAndQuery}` : parsed.hostname;
  } catch {
    return rawUrl;
  }
}

function formatLineRangeCompact(meta: WebActionMeta): string {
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

function formatWebPaginationSummary(meta: WebActionMeta): string {
  const parts: string[] = [];
  if (meta.contentType) {
    parts.push(meta.contentType);
  }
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
    parts.push(
      meta.nextOffset ? `已分页截断 · 下一页从第 ${meta.nextOffset} 行起` : '已分页截断'
    );
  }
  return parts.join(' · ');
}

function deriveFallbackWebMeta(action: ActionItem): WebActionMeta {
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
    (typeof args.path === 'string' && args.path.trim()) ||
    action.targetPath ||
    undefined;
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

function countContentLines(content?: string): number {
  if (!content) return 0;
  const trimmed = content.endsWith('\n') ? content.slice(0, -1) : content;
  if (!trimmed) return 0;
  return trimmed.split('\n').length;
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
  return {
    hits: safe,
    filteredCount: (upstreamFilteredCount ?? 0) + localFiltered,
  };
}

export interface WebActionCardProps {
  action: ActionItem;
  theme?: ThemeMode;
}

export const WebActionCard = memo(function WebActionCard({
  action,
  theme = 'light',
}: WebActionCardProps) {
  const meta = action.webMeta ?? deriveFallbackWebMeta(action);
  const isSearch = meta.kind === 'search';
  const isPending = action.state === 'pending';
  const isRunning = action.state === 'running';
  const isError = Boolean(action.isError);

  const displayStatus: WebDisplayStatus = isPending
    ? 'pending'
    : isRunning
      ? 'running'
      : isError
        ? 'error'
        : 'success';

  const [expanded, setExpanded] = useState(false);
  const [bodyExpanded, setBodyExpanded] = useState(false);
  const [hasMoreBelow, setHasMoreBelow] = useState(false);
  const contentRef = useRef<HTMLDivElement | null>(null);

  const durationLabel = formatDuration(action.durationMs);
  const boxHeaderBg = theme === 'dark' ? 'var(--bg-subtle)' : 'var(--bg-panel)';
  const boxBodyBg = theme === 'dark' ? 'var(--bg-panel)' : 'var(--bg-canvas)';
  const boxBorderColor = isError ? 'var(--status-danger-border)' : 'var(--border-default)';

  // Defense-in-depth: re-sanitize hits & URLs inside the component so unsafe schemes
  // (javascript:, data:, vbscript:, file:, etc.) can never become clickable <a href>.
  const { hits: safeHits, filteredCount } = useMemo(
    () => filterSafeHits(meta.hits, meta.filteredHitCount),
    [meta.hits, meta.filteredHitCount]
  );

  const safeUrl = useMemo(() => sanitizeSafeWebUrl(meta.url), [meta.url]);
  const safeFinalUrl = useMemo(() => sanitizeSafeWebUrl(meta.finalUrl), [meta.finalUrl]);
  const hasRedirect = Boolean(
    meta.finalUrl &&
      (safeUrl && safeFinalUrl
        ? safeFinalUrl !== safeUrl
        : meta.finalUrl.trim() !== (meta.url?.trim() ?? ''))
  );
  const displayOriginalUrl = meta.url?.trim() || safeUrl || undefined;
  const effectiveDomain = meta.domain || (safeUrl ? extractWebDomain(safeUrl) : undefined);
  const effectiveFinalDomain =
    meta.finalDomain || (safeFinalUrl ? extractWebDomain(safeFinalUrl) : undefined);

  const resolvedError = useMemo(() => {
    if (!isError) return null;
    const rawMsg = meta.errorMessage || action.outputPreview || '';
    const classified =
      meta.errorKind !== undefined
        ? { errorKind: meta.errorKind, httpStatus: meta.httpStatus }
        : classifyWebError(meta.errorCode, rawMsg);
    return {
      kind: classified.errorKind,
      httpStatus: classified.httpStatus,
      label: formatErrorReasonLabel(classified.errorKind, classified.httpStatus, meta.kind),
      message: rawMsg,
    };
  }, [isError, meta.errorMessage, meta.errorKind, meta.httpStatus, meta.errorCode, meta.kind, action.outputPreview]);

  const canLinkOriginalUrl =
    Boolean(safeUrl) && resolvedError?.kind !== 'ssrf_blocked';
  const canLinkFinalUrl =
    Boolean(safeFinalUrl) && resolvedError?.kind !== 'ssrf_blocked';

  const hasHydratedContent = meta.content !== undefined;
  const content = meta.content ?? '';
  const isConfirmedReadEmpty =
    (hasHydratedContent && content === '') || (meta.totalLines === 0 && !meta.truncated);
  const contentLineCount = useMemo(() => countContentLines(content), [content]);
  const isLongBody =
    Boolean(meta.truncated) ||
    contentLineCount > LONG_BODY_LINE_THRESHOLD ||
    content.length > LONG_BODY_CHAR_THRESHOLD;
  const shouldRenderBody = !isLongBody || bodyExpanded;

  const syncScrollFade = useCallback(() => {
    const el = contentRef.current;
    if (!el) {
      setHasMoreBelow(false);
      return;
    }
    const overflow = el.scrollHeight - el.clientHeight > 4;
    const atBottom = el.scrollTop + el.clientHeight >= el.scrollHeight - 4;
    setHasMoreBelow(overflow && !atBottom);
  }, []);

  useEffect(() => {
    if (!expanded || !shouldRenderBody) {
      setHasMoreBelow(false);
      return;
    }
    syncScrollFade();
  }, [expanded, shouldRenderBody, content, syncScrollFade]);

  const searchResultCount: number | undefined =
    meta.hits !== undefined ? safeHits.length : meta.resultCount;
  const isConfirmedSearchEmpty =
    meta.hits !== undefined ? safeHits.length === 0 : meta.resultCount === 0;
  const fallbackPreview = action.outputPreview?.trim() || undefined;

  let statusIcon: ReactNode;
  if (isPending) {
    statusIcon = <Clock size={14} className="shrink-0" style={{ color: 'var(--text-muted)' }} />;
  } else if (isRunning) {
    statusIcon = (
      <Loader2
        size={14}
        className="shrink-0 animate-spin"
        style={{ color: 'var(--status-info-text)' }}
      />
    );
  } else if (isError) {
    statusIcon =
      resolvedError?.kind === 'ssrf_blocked' ? (
        <ShieldAlert
          size={14}
          className="shrink-0"
          style={{ color: 'var(--status-danger-text)' }}
        />
      ) : (
        <AlertTriangle
          size={14}
          className="shrink-0"
          style={{ color: 'var(--status-danger-text)' }}
        />
      );
  } else if (isSearch) {
    statusIcon = <Search size={14} className="shrink-0" style={{ color: 'var(--text-muted)' }} />;
  } else {
    statusIcon = <Globe size={14} className="shrink-0" style={{ color: 'var(--text-muted)' }} />;
  }

  const triggerAccentColor = isError
    ? 'var(--status-danger-text)'
    : isRunning
      ? 'var(--status-info-text)'
      : undefined;

  const searchVerb = isPending
    ? '等待网络搜索'
    : isRunning
      ? '正在搜索网页'
      : isError
        ? `搜索失败 · ${resolvedError?.label ?? '请求异常'}`
        : '已搜索网页';

  const readVerb = isPending
    ? '等待读取网页'
    : isRunning
      ? '正在读取网页'
      : isError
        ? `网页读取失败 · ${resolvedError?.label ?? '读取异常'}`
        : '已读取网页';

  const readTriggerPrimary =
    meta.title || effectiveDomain || (meta.url ? formatUrlCompact(meta.url) : action.title);
  const readTriggerSecondaryDomain =
    meta.title && effectiveDomain ? effectiveDomain : undefined;
  const readLineRangeCompact = !isError ? formatLineRangeCompact(meta) : '';
  const readPaginationSummary = !isError ? formatWebPaginationSummary(meta) : '';

  const quickOpenHref = !isSearch
    ? canLinkFinalUrl && safeFinalUrl
      ? safeFinalUrl
      : canLinkOriginalUrl && safeUrl
        ? safeUrl
        : null
    : null;

  const searchFilterSummary = [
    meta.allowedDomains?.length ? `限定域名: ${meta.allowedDomains.join(', ')}` : '',
    meta.blockedDomains?.length ? `排除域名: ${meta.blockedDomains.join(', ')}` : '',
    meta.recency ? `时效: ${meta.recency}` : '',
  ]
    .filter(Boolean)
    .join(' · ');

  return (
    <div
      data-testid="web-action-card"
      data-action-id={action.id}
      data-action-state={action.state}
      data-tool={action.toolName}
      data-web-kind={meta.kind}
      data-web-status={displayStatus}
      data-web-error-kind={resolvedError?.kind}
      className="my-1.5 w-full min-w-0"
    >
      {/* 1. 无边框单行披露头（与 ExecActionCard / 对话流共用 720px 列宽轨道） */}
      <div className="flex min-w-0 items-center justify-between gap-2 py-0.5">
        <button
          type="button"
          onClick={() => setExpanded((v) => !v)}
          aria-expanded={expanded}
          className="eri-disclosure-trigger group flex min-w-0 flex-1 items-center gap-1.5 py-0.5 text-left text-[13.5px] focus:outline-none focus-visible:ring-1 focus-visible:ring-[var(--border-focus)]"
          title={
            isSearch
              ? meta.query || action.title
              : meta.finalUrl || meta.url || action.title
          }
        >
          {statusIcon}

          {isSearch ? (
            <span className="flex min-w-0 items-baseline gap-1.5">
              <span
                data-testid="web-status-label"
                className="shrink-0 whitespace-nowrap"
                style={triggerAccentColor ? { color: triggerAccentColor } : undefined}
              >
                {searchVerb}
              </span>
              {meta.query && (
                <span
                  className="min-w-0 truncate text-[13px]"
                  style={{ color: 'var(--text-primary)' }}
                >
                  {meta.query}
                </span>
              )}
              {!isPending && !isRunning && !isError && searchResultCount !== undefined && (
                <span
                  data-testid="web-search-count"
                  className="shrink-0 whitespace-nowrap text-[12px] tabular-nums"
                  style={{ color: 'var(--text-muted)' }}
                >
                  · {searchResultCount} 条来源
                </span>
              )}
            </span>
          ) : (
            <span className="flex min-w-0 items-baseline gap-1.5">
              <span
                data-testid="web-status-label"
                className="shrink-0 whitespace-nowrap"
                style={triggerAccentColor ? { color: triggerAccentColor } : undefined}
              >
                {readVerb}
              </span>
              {readTriggerPrimary && (
                <span
                  className="min-w-0 truncate text-[13px]"
                  style={{ color: 'var(--text-primary)' }}
                >
                  {readTriggerPrimary}
                </span>
              )}
              {readTriggerSecondaryDomain && (
                <span
                  className="shrink-0 whitespace-nowrap font-mono text-[12px]"
                  style={{ color: 'var(--text-muted)' }}
                >
                  {readTriggerSecondaryDomain}
                </span>
              )}
              {!isError && hasRedirect && (
                <span
                  data-testid="web-redirect-badge"
                  className="shrink-0 whitespace-nowrap text-[12px]"
                  style={{ color: 'var(--accent-text)' }}
                >
                  {effectiveFinalDomain && effectiveFinalDomain !== effectiveDomain
                    ? `→ ${effectiveFinalDomain}`
                    : '已重定向'}
                </span>
              )}
              {readLineRangeCompact && (
                <span
                  className="shrink-0 whitespace-nowrap font-mono text-[11.5px] tabular-nums"
                  style={{ color: 'var(--text-muted)' }}
                >
                  {readLineRangeCompact}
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

        {quickOpenHref && !isPending && (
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
        )}
      </div>

      {/* 2. 按需展开的单一溯源卡片（零嵌套边框，1px 极细分隔，对齐 720px 轨道） */}
      {expanded && (
        <div
          data-testid={isSearch ? 'web-search-details' : 'web-read-details'}
          className="eri-disclosure-enter mt-1.5 w-full min-w-0 overflow-hidden rounded-xl"
          style={{
            backgroundColor: boxBodyBg,
            border: `1px solid ${boxBorderColor}`,
          }}
        >
          {isSearch ? (
            <>
              {/* Search 顶栏：完整查询词 + 来源条数 / 引擎 / 耗时 */}
              <div
                className="px-3.5 py-2.5"
                style={{
                  backgroundColor: boxHeaderBg,
                  borderBottom: '1px solid var(--border-subtle)',
                }}
              >
                <div className="flex min-w-0 items-baseline justify-between gap-3">
                  <div className="flex min-w-0 items-center gap-1.5">
                    <Search
                      size={12}
                      className="shrink-0"
                      style={{ color: 'var(--text-muted)' }}
                    />
                    <span
                      data-testid="web-search-query"
                      className="min-w-0 truncate text-[13px] font-medium"
                      style={{ color: 'var(--text-primary)' }}
                      title={meta.query || action.title}
                    >
                      {meta.query || action.title}
                    </span>
                  </div>
                  <span
                    className="shrink-0 whitespace-nowrap text-[12px] tabular-nums"
                    style={{ color: 'var(--text-muted)' }}
                  >
                    {[
                      !isError && !isPending && !isRunning && searchResultCount !== undefined
                        ? `${searchResultCount} 条来源`
                        : '',
                      meta.provider || '',
                      durationLabel,
                    ]
                      .filter(Boolean)
                      .join(' · ')}
                  </span>
                </div>

                {searchFilterSummary && (
                  <div
                    className="mt-1 truncate text-[12px]"
                    style={{ color: 'var(--text-muted)' }}
                    title={searchFilterSummary}
                  >
                    {searchFilterSummary}
                  </div>
                )}
              </div>

              {/* Search 主体：失败归因 或 可溯源列表 */}
              {isError ? (
                <div data-testid="web-search-error" className="px-3.5 py-3 space-y-1.5">
                  <div
                    data-testid="web-error-reason"
                    className="flex items-center gap-1.5 text-[12.5px] font-medium"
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
                      className="whitespace-pre-wrap break-words text-[12.5px] leading-[1.6]"
                      style={{ color: 'var(--text-secondary)' }}
                    >
                      {resolvedError.message}
                    </div>
                  )}
                </div>
              ) : isPending || isRunning ? (
                <div
                  className="px-3.5 py-3 text-[12.5px]"
                  style={{ color: 'var(--text-muted)' }}
                >
                  正在检索公开网页来源…
                </div>
              ) : safeHits.length === 0 ? (
                isConfirmedSearchEmpty ? (
                  <div
                    data-testid="web-search-empty"
                    className="px-3.5 py-3 text-[12.5px] leading-[1.6]"
                    style={{ color: 'var(--text-muted)' }}
                  >
                    {meta.query
                      ? `未找到与「${meta.query}」匹配的公开网页来源。`
                      : '未找到匹配的公开网页来源。'}
                  </div>
                ) : (
                  <div
                    data-testid="web-search-syncing"
                    className="px-3.5 py-3 whitespace-pre-wrap break-words text-[12.5px] leading-[1.6]"
                    style={{
                      color: fallbackPreview ? 'var(--text-secondary)' : 'var(--text-muted)',
                    }}
                  >
                    {fallbackPreview || '正在同步搜索结果详情…'}
                  </div>
                )
              ) : (
                <ol className="m-0 list-none p-0">
                  {safeHits.map((hit, idx) => (
                    <li
                      key={`${hit.url}-${idx}`}
                      data-testid="web-search-hit"
                      className="px-3.5 py-2.5"
                      style={
                        idx > 0 ? { borderTop: '1px solid var(--border-subtle)' } : undefined
                      }
                    >
                      <div className="flex min-w-0 items-start gap-2">
                        <span
                          className="mt-0.5 w-4 shrink-0 font-mono text-[11.5px] tabular-nums"
                          style={{ color: 'var(--text-muted)' }}
                        >
                          {idx + 1}.
                        </span>
                        <div className="min-w-0 flex-1 space-y-1">
                          <a
                            href={hit.url}
                            target="_blank"
                            rel="noopener noreferrer"
                            className="group/link inline-flex max-w-full items-center gap-1 text-[13px] font-medium leading-[1.45] text-[var(--text-primary)] transition-colors hover:text-[var(--accent-text)]"
                            title={hit.url}
                          >
                            <span className="truncate">{hit.title}</span>
                            <ExternalLink
                              size={12}
                              className="shrink-0 opacity-60 transition-opacity group-hover/link:opacity-100"
                            />
                          </a>

                          <div
                            className="flex flex-wrap items-center gap-x-2 gap-y-0.5 text-[12px]"
                            style={{ color: 'var(--text-muted)' }}
                          >
                            <span className="font-mono" data-testid="web-hit-domain">
                              {hit.domain}
                            </span>
                            {hit.publishedAt && (
                              <span className="tabular-nums">· {hit.publishedAt}</span>
                            )}
                          </div>

                          {hit.snippet && (
                            <p
                              data-testid="web-hit-snippet"
                              className="m-0 line-clamp-2 text-[12.5px] leading-[1.6]"
                              style={{ color: 'var(--text-secondary)' }}
                            >
                              {hit.snippet}
                            </p>
                          )}
                        </div>
                      </div>
                    </li>
                  ))}
                </ol>
              )}

              {/* Search 底部落款 */}
              <div
                className="flex flex-wrap items-center justify-between gap-2 px-3.5 py-2 text-[12px]"
                style={{
                  borderTop: '1px solid var(--border-subtle)',
                  color: 'var(--text-muted)',
                }}
              >
                <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-0.5">
                  <span>外部网页来源 · 非受信任输入</span>
                  {filteredCount > 0 && (
                    <span
                      data-testid="web-filtered-notice"
                      style={{ color: 'var(--status-warning-text)' }}
                    >
                      · 已过滤 {filteredCount} 条非 http(s) 链接
                    </span>
                  )}
                </div>
                <span
                  className="ml-auto inline-flex shrink-0 items-center gap-1 tabular-nums"
                  style={{
                    color: isError
                      ? 'var(--status-danger-text)'
                      : isRunning || isPending
                        ? 'var(--status-info-text)'
                        : 'var(--status-success-text)',
                  }}
                >
                  {!isError && !isRunning && !isPending && <Check size={12} className="shrink-0" />}
                  <span>
                    {isError ? '搜索失败' : isRunning ? '搜索中' : isPending ? '等待中' : '已完成'}
                  </span>
                </span>
              </div>
            </>
          ) : (
            <>
              {/* Web Read 顶栏：标题、域名、原链与跨 URL 重定向 final_url */}
              <div
                className="space-y-1.5 px-3.5 py-2.5"
                style={{
                  backgroundColor: boxHeaderBg,
                  borderBottom: '1px solid var(--border-subtle)',
                }}
              >
                <div className="flex min-w-0 items-baseline justify-between gap-3">
                  <div className="min-w-0 flex-1">
                    {meta.title ? (
                      <div
                        data-testid="web-read-title"
                        className="truncate text-[13.5px] font-medium leading-[1.45]"
                        style={{ color: 'var(--text-primary)' }}
                        title={meta.title}
                      >
                        {meta.title}
                      </div>
                    ) : (
                      <div
                        data-testid="web-read-title"
                        className="truncate font-mono text-[12.5px] font-medium"
                        style={{ color: 'var(--text-primary)' }}
                        title={meta.url || action.title}
                      >
                        {effectiveDomain || meta.url || action.title}
                      </div>
                    )}
                  </div>
                  {durationLabel && (
                    <span
                      className="shrink-0 font-mono text-[11.5px] tabular-nums"
                      style={{ color: 'var(--text-muted)' }}
                    >
                      {durationLabel}
                    </span>
                  )}
                </div>

                {/* 原链行 */}
                {meta.url && (
                  <div
                    data-testid="web-read-url"
                    className="flex min-w-0 items-center gap-1.5 text-[12px]"
                  >
                    {effectiveDomain && (
                      <span
                        data-testid="web-read-domain"
                        className="shrink-0 font-mono font-medium"
                        style={{ color: 'var(--text-secondary)' }}
                      >
                        {effectiveDomain}
                      </span>
                    )}
                    {canLinkOriginalUrl && safeUrl ? (
                      <a
                        href={safeUrl}
                        target="_blank"
                        rel="noopener noreferrer"
                        className="eri-text-action-accent inline-flex min-w-0 items-center gap-1 font-mono text-[12px]"
                        title={safeUrl}
                      >
                        <span className="truncate">{displayOriginalUrl}</span>
                        <ExternalLink size={12} className="shrink-0" />
                      </a>
                    ) : (
                      <span
                        className="min-w-0 truncate font-mono text-[12px]"
                        style={{ color: 'var(--text-muted)' }}
                        title={meta.url}
                      >
                        {meta.url}
                      </span>
                    )}
                  </div>
                )}

                {/* 跨 URL 重定向标注行 */}
                {hasRedirect && meta.finalUrl && (
                  <div
                    data-testid="web-read-redirect"
                    className="flex min-w-0 items-center gap-1.5 text-[12px]"
                    style={{ color: 'var(--text-secondary)' }}
                  >
                    <ArrowRight
                      size={12}
                      className="shrink-0"
                      style={{ color: 'var(--accent-text)' }}
                    />
                    <span className="shrink-0 whitespace-nowrap" style={{ color: 'var(--text-muted)' }}>
                      重定向至
                    </span>
                    {canLinkFinalUrl && safeFinalUrl ? (
                      <a
                        href={safeFinalUrl}
                        target="_blank"
                        rel="noopener noreferrer"
                        className="eri-text-action-accent inline-flex min-w-0 items-center gap-1 font-mono text-[12px]"
                        title={safeFinalUrl}
                      >
                        <span className="truncate">{safeFinalUrl}</span>
                        <ExternalLink size={12} className="shrink-0" />
                      </a>
                    ) : (
                      <span
                        className="min-w-0 truncate font-mono text-[12px]"
                        style={{ color: 'var(--text-muted)' }}
                        title={meta.finalUrl}
                      >
                        {meta.finalUrl}
                      </span>
                    )}
                  </div>
                )}

                {readPaginationSummary && (
                  <div
                    data-testid="web-read-pagination"
                    className="text-[12px] tabular-nums"
                    style={{ color: 'var(--text-muted)' }}
                  >
                    {readPaginationSummary}
                  </div>
                )}
              </div>

              {/* Web Read 主体：失败归因 或 可折叠正文 */}
              <div className="px-3.5 py-2.5">
                {isError ? (
                  <div data-testid="web-read-error" className="space-y-1.5 py-0.5">
                    <div
                      data-testid="web-error-reason"
                      className="flex items-center gap-1.5 text-[12.5px] font-medium"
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
                        className="whitespace-pre-wrap break-words text-[12.5px] leading-[1.6]"
                        style={{ color: 'var(--text-secondary)' }}
                      >
                        {resolvedError.message}
                      </div>
                    )}
                  </div>
                ) : isPending || isRunning ? (
                  <div
                    className="py-0.5 text-[12.5px]"
                    style={{ color: 'var(--text-muted)' }}
                  >
                    正在抓取并提取网页正文…
                  </div>
                ) : !hasHydratedContent && !isConfirmedReadEmpty ? (
                  <div
                    data-testid="web-read-syncing"
                    className="py-0.5 whitespace-pre-wrap break-words text-[12.5px] leading-[1.6]"
                    style={{
                      color: fallbackPreview ? 'var(--text-secondary)' : 'var(--text-muted)',
                    }}
                  >
                    {fallbackPreview || '正在同步网页正文…'}
                  </div>
                ) : !content ? (
                  <div
                    data-testid="web-read-empty"
                    className="py-0.5 text-[12.5px]"
                    style={{ color: 'var(--text-muted)' }}
                  >
                    网页正文为空或未提取到可读文本。
                  </div>
                ) : (
                  <div>
                    {isLongBody && (
                      <div className="flex flex-wrap items-center justify-between gap-2 pb-2">
                        <span
                          className="inline-flex items-center gap-1.5 text-[12px] tabular-nums"
                          style={{ color: 'var(--text-muted)' }}
                        >
                          <FileText size={12} className="shrink-0" />
                          <span>
                            {bodyExpanded
                              ? `已展开正文（当前片段 ${contentLineCount} 行）`
                              : `长网页正文已折叠（当前片段 ${contentLineCount} 行${meta.totalLines && meta.totalLines > contentLineCount ? ` / 共 ${meta.totalLines} 行` : ''}）`}
                          </span>
                        </span>
                        <button
                          type="button"
                          data-testid="web-read-body-toggle"
                          aria-expanded={bodyExpanded}
                          onClick={() => setBodyExpanded((v) => !v)}
                          className="eri-pressable inline-flex min-h-6 items-center gap-1 rounded-md border border-[var(--border-default)] px-2 py-1 text-[12px] font-medium text-[var(--text-primary)] hover:bg-[var(--bg-hover)]"
                        >
                          <span className="leading-none whitespace-nowrap">
                            {bodyExpanded ? '收起正文' : '展开正文'}
                          </span>
                        </button>
                      </div>
                    )}

                    {shouldRenderBody && (
                      <div className="relative">
                        <div
                          ref={contentRef}
                          onScroll={syncScrollFade}
                          data-testid="web-read-content"
                          className="max-h-72 overflow-y-auto overflow-x-auto whitespace-pre-wrap break-words text-[13px] leading-[1.68]"
                          style={{ color: 'var(--text-primary)' }}
                        >
                          {content}
                        </div>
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

                    {meta.truncated && (
                      <div
                        data-testid="web-read-truncation-hint"
                        className="mt-2.5 pt-2 text-[12px] leading-[1.55] tabular-nums"
                        style={{
                          borderTop: '1px solid var(--border-subtle)',
                          color: 'var(--text-muted)',
                        }}
                      >
                        {meta.nextOffset
                          ? `内容已分页截断，后续正文可传入 offset=${meta.nextOffset} 继续读取。`
                          : '网页正文较长已截断，当前仅展示有界片段。'}
                      </div>
                    )}
                  </div>
                )}

                {/* Web Read 底部极轻落款 */}
                <div
                  className="mt-2.5 flex flex-wrap items-center justify-between gap-2 pt-2 text-[12px]"
                  style={{
                    borderTop: '1px solid var(--border-subtle)',
                    color: 'var(--text-muted)',
                  }}
                >
                  <span>外部网页内容 · 非受信任输入</span>
                  <span
                    className="ml-auto inline-flex shrink-0 items-center gap-1 tabular-nums"
                    style={{
                      color: isError
                        ? 'var(--status-danger-text)'
                        : isRunning || isPending
                          ? 'var(--status-info-text)'
                          : 'var(--status-success-text)',
                    }}
                  >
                    {!isError && !isRunning && !isPending && (
                      <Check size={12} className="shrink-0" />
                    )}
                    <span>
                      {isError
                        ? resolvedError?.label ?? '读取失败'
                        : isRunning
                          ? '读取中'
                          : isPending
                            ? '等待中'
                            : '已读取'}
                    </span>
                  </span>
                </div>
              </div>
            </>
          )}
        </div>
      )}
    </div>
  );
});
