import type { ActionState, WebActionMeta, WebErrorKind, WebSearchHit } from '../../types/eri';
import type { LiveAction } from './liveAdapters';

export interface ParsedToolOutput {
  headers: Record<string, string>;
  body: string;
  hasSeparator: boolean;
}

function parseOptionalInt(value?: string): number | undefined {
  if (!value) return undefined;
  const n = Number.parseInt(value, 10);
  return Number.isFinite(n) ? n : undefined;
}

function hasControlOrWhitespace(text: string): boolean {
  for (let i = 0; i < text.length; i++) {
    const code = text.charCodeAt(i);
    if (code <= 0x20 || code === 0x7f) return true;
  }
  return /\s/.test(text);
}

function parseIPv4Octets(host: string): [number, number, number, number] | null {
  const parts = host.split('.');
  if (parts.length !== 4) return null;
  const nums: number[] = [];
  for (const part of parts) {
    if (!/^\d{1,3}$/.test(part)) return null;
    const n = Number(part);
    if (n < 0 || n > 255) return null;
    nums.push(n);
  }
  return [nums[0], nums[1], nums[2], nums[3]];
}

function isPrivateOrLocalIPv4([a, b]: [number, number, number, number]): boolean {
  if (a === 0 || a === 10 || a === 127) return true;
  if (a === 169 && b === 254) return true;
  if (a === 172 && b >= 16 && b <= 31) return true;
  if (a === 192 && b === 168) return true;
  if (a === 100 && b >= 64 && b <= 127) return true;
  return false;
}

function isPrivateOrLocalHostname(rawHost: string): boolean {
  const host = rawHost.toLowerCase().replace(/\.$/, '');
  if (!host) return true;
  if (host === 'localhost' || host.endsWith('.localhost') || host.endsWith('.local')) {
    return true;
  }
  if (host.startsWith('[') && host.endsWith(']')) {
    const ipv6 = host.slice(1, -1);
    if (ipv6 === '::' || ipv6 === '::1') return true;
    const firstHextet = ipv6.split(':')[0];
    if (/^fe[89ab][0-9a-f]?$/i.test(firstHextet)) return true;
    if (/^f[cd][0-9a-f]{2}$/i.test(firstHextet)) return true;
    const mappedV4 = /^::ffff:(\d+\.\d+\.\d+\.\d+)$/i.exec(ipv6);
    if (mappedV4) {
      const octets = parseIPv4Octets(mappedV4[1]);
      return octets ? isPrivateOrLocalIPv4(octets) : true;
    }
    const mappedHex = /^::ffff:([0-9a-f]{1,4}):([0-9a-f]{1,4})$/i.exec(ipv6);
    if (mappedHex) {
      const hi = Number.parseInt(mappedHex[1], 16);
      const lo = Number.parseInt(mappedHex[2], 16);
      return isPrivateOrLocalIPv4([(hi >> 8) & 0xff, hi & 0xff, (lo >> 8) & 0xff, lo & 0xff]);
    }
    return false;
  }
  const ipv4 = parseIPv4Octets(host);
  if (ipv4) {
    return isPrivateOrLocalIPv4(ipv4);
  }
  return false;
}

export function sanitizeSafeWebUrl(raw?: string): string | null {
  if (!raw) return null;
  const trimmed = raw.trim();
  if (!trimmed || hasControlOrWhitespace(trimmed)) return null;
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
      return null;
    }
    if (!parsed.hostname || parsed.username || parsed.password) {
      return null;
    }
    return parsed.toString();
  } catch {
    return null;
  }
}

export function sanitizeClickableWebUrl(raw?: string): string | null {
  const safe = sanitizeSafeWebUrl(raw);
  if (!safe) return null;
  try {
    const parsed = new URL(safe);
    if (isPrivateOrLocalHostname(parsed.hostname)) {
      return null;
    }
    return safe;
  } catch {
    return null;
  }
}

export function extractWebDomain(raw?: string): string | undefined {
  if (!raw) return undefined;
  const trimmed = raw.trim();
  if (!trimmed) return undefined;
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
      return undefined;
    }
    return parsed.hostname ? parsed.hostname.toLowerCase() : undefined;
  } catch {
    return undefined;
  }
}

export function stripWebTargetPrefix(raw?: string): string {
  if (!raw) return '';
  const trimmed = raw.trim();
  if (trimmed.startsWith('web:search:')) {
    return trimmed.slice('web:search:'.length).trim();
  }
  if (/^web:https?:\/\//i.test(trimmed)) {
    return trimmed.slice('web:'.length).trim();
  }
  return trimmed;
}

export function isWebUrlOrCanonicalTarget(raw?: string): boolean {
  if (!raw) return false;
  return /^(?:web:)?https?:\/\//i.test(raw.trim());
}

export function isWebReadToolCall(
  toolName: string,
  argsJson: Record<string, unknown>,
  action: LiveAction | undefined,
  parsed: ParsedToolOutput
): boolean {
  if (toolName !== 'read') return false;
  if (action?.result_metadata?.resource_kind === 'web_url') return true;
  if (isWebUrlOrCanonicalTarget(action?.resolved_target)) return true;
  if (isWebUrlOrCanonicalTarget(action?.result_metadata?.target)) return true;
  if (isWebUrlOrCanonicalTarget(action?.result_metadata?.url)) return true;
  if (isWebUrlOrCanonicalTarget(parsed.headers.target)) return true;
  if (typeof argsJson.path === 'string' && isWebUrlOrCanonicalTarget(argsJson.path)) return true;
  return false;
}

function stripEmbeddedTargetsForErrorClassification(raw: string): string {
  // Strip quoted query prefix, trailing canonical targets, and embedded URLs so user inputs cannot hijack error kind.
  return raw
    .replace(/^web search failed for "(?:[^"\\]|\\.)*"\s*:\s*/i, '')
    .replace(/;\s*cannot (?:search|read) web:[\s\S]*$/i, '')
    .replace(/(?:web:)?https?:\/\/[^\s"'<>]+/gi, ' ');
}

export function classifyWebError(
  errorCode?: string,
  errorMessage?: string
): { errorKind: WebErrorKind; httpStatus?: number } {
  const msg = errorMessage?.trim() ?? '';
  const sanitizedMsg = stripEmbeddedTargetsForErrorClassification(msg);
  const statusMatch =
    /\bHTTP\s+(\d{3})\b/i.exec(sanitizedMsg) ??
    /\bstatus(?:\s+code)?[:=\s]+(\d{3})\b/i.exec(sanitizedMsg);
  const parsedStatus = statusMatch ? Number.parseInt(statusMatch[1], 10) : undefined;
  const httpStatus =
    parsedStatus !== undefined &&
    (parsedStatus === 202 || (parsedStatus >= 400 && parsedStatus < 600))
      ? parsedStatus
      : undefined;

  if (errorCode === 'binary_file') {
    return { errorKind: 'binary_unsupported', httpStatus };
  }
  if (errorCode === 'not_found') {
    return { errorKind: 'not_found', httpStatus: httpStatus ?? 404 };
  }
  if (errorCode === 'invalid_arguments') {
    return { errorKind: 'invalid_request' };
  }
  if (
    /not enabled in this runtime|web client is not configured|search provider is disabled|invalid web configuration/i.test(
      sanitizedMsg
    )
  ) {
    return { errorKind: 'capability_unavailable' };
  }

  if (/unsupported content type|binary file|cannot be read as text/i.test(sanitizedMsg)) {
    return { errorKind: 'binary_unsupported', httpStatus };
  }
  if (
    /blocked web host|\bssrf\b|loopback|private network|private ip|link-local|metadata host/i.test(
      sanitizedMsg
    )
  ) {
    return { errorKind: 'ssrf_blocked', httpStatus };
  }
  if (
    /web request timed out|context deadline exceeded|deadline exceeded|i\/o timeout|timed out|\btimeout\b/i.test(
      sanitizedMsg
    )
  ) {
    return { errorKind: 'timeout', httpStatus };
  }
  if (/all \d+ search providers failed/i.test(sanitizedMsg)) {
    return { errorKind: 'upstream_error', httpStatus };
  }
  if (
    httpStatus === 202 ||
    /anti-bot challenge|bot challenge|search endpoint returned http 202/i.test(sanitizedMsg)
  ) {
    return {
      errorKind: 'anti_bot',
      httpStatus: httpStatus ?? (/\b202\b/.test(sanitizedMsg) ? 202 : undefined),
    };
  }
  if (
    httpStatus === 429 ||
    /rate limit(?:ed| exceeded)?|too many requests/i.test(sanitizedMsg)
  ) {
    return {
      errorKind: 'rate_limited',
      httpStatus: httpStatus ?? (/\b429\b/.test(sanitizedMsg) ? 429 : undefined),
    };
  }
  if (httpStatus === 404) {
    return { errorKind: 'not_found', httpStatus };
  }
  if (httpStatus !== undefined) {
    return { errorKind: 'http_status', httpStatus };
  }
  if (/too many redirects|redirect loop/i.test(sanitizedMsg)) {
    return { errorKind: 'too_many_redirects' };
  }
  if (/response body too large|body too large/i.test(sanitizedMsg)) {
    return { errorKind: 'body_too_large' };
  }
  if (
    /web host unreachable|no such host|connection refused|connection reset|dial tcp|tls:|x509:|unreachable/i.test(
      sanitizedMsg
    )
  ) {
    return { errorKind: 'unreachable' };
  }
  if (
    /exa api error|exa mcp (?:error|tool error|returned empty)|invalid upstream search response/i.test(
      sanitizedMsg
    )
  ) {
    return { errorKind: 'upstream_error' };
  }
  if (
    errorCode === 'capability_unavailable' ||
    /capability unavailable|api key is not configured|search endpoint is not configured/i.test(
      sanitizedMsg
    )
  ) {
    return { errorKind: 'capability_unavailable' };
  }
  if (/web search unavailable/i.test(sanitizedMsg)) {
    return { errorKind: 'upstream_error' };
  }
  if (
    /invalid web url|invalid search arguments|invalid read arguments|invalid resource target/i.test(
      sanitizedMsg
    )
  ) {
    return { errorKind: 'invalid_request' };
  }

  return { errorKind: 'unknown' };
}

function parseStringArrayArg(value: unknown): string[] | undefined {
  if (!Array.isArray(value)) return undefined;
  const cleaned = value
    .filter((entry): entry is string => typeof entry === 'string')
    .map((entry) => entry.trim())
    .filter(Boolean);
  return cleaned.length > 0 ? cleaned : undefined;
}

interface ParsedSearchHitsResult {
  hits: WebSearchHit[];
  filteredHitCount: number;
  parsedBody: boolean;
}

function parseSearchResultHits(body: string): ParsedSearchHitsResult {
  const normalized = body.replace(/\r\n/g, '\n').trim();
  if (!normalized) {
    return { hits: [], filteredHitCount: 0, parsedBody: false };
  }
  if (/^No web results found\b/i.test(normalized)) {
    return { hits: [], filteredHitCount: 0, parsedBody: true };
  }

  const lines = normalized.split('\n');
  interface DraftHit {
    title: string;
    url?: string;
    source?: string;
    publishedAt?: string;
    snippet?: string;
  }

  const drafts: DraftHit[] = [];
  let current: DraftHit | null = null;

  for (const line of lines) {
    const titleMatch = /^\d+\.\s+(.*)$/.exec(line);
    if (titleMatch) {
      if (current) drafts.push(current);
      current = { title: titleMatch[1].trim() };
      continue;
    }
    if (!current) continue;
    const fieldMatch = /^\s+(url|source|published_at|snippet):\s*(.*)$/.exec(line);
    if (fieldMatch) {
      const key = fieldMatch[1];
      const val = fieldMatch[2].trim();
      if (key === 'url') current.url = val;
      else if (key === 'source') current.source = val;
      else if (key === 'published_at') current.publishedAt = val;
      else if (key === 'snippet') current.snippet = val;
    }
  }
  if (current) drafts.push(current);

  if (drafts.length === 0) {
    return { hits: [], filteredHitCount: 0, parsedBody: false };
  }

  const hits: WebSearchHit[] = [];
  let filteredHitCount = 0;

  for (const draft of drafts) {
    const safeUrl = sanitizeSafeWebUrl(draft.url);
    if (!safeUrl) {
      filteredHitCount += 1;
      continue;
    }
    const domain =
      (draft.source && !/^[a-z][a-z0-9+.-]*:/i.test(draft.source) ? draft.source : undefined) ||
      extractWebDomain(safeUrl) ||
      '';
    hits.push({
      title: draft.title || domain || safeUrl,
      url: safeUrl,
      domain,
      snippet: draft.snippet || undefined,
      publishedAt: draft.publishedAt || undefined,
    });
  }

  return { hits, filteredHitCount, parsedBody: true };
}

export function buildWebSearchMeta(
  argsJson: Record<string, unknown>,
  action: LiveAction | undefined,
  parsed: ParsedToolOutput,
  rawOutput: string,
  state: ActionState,
  isError: boolean
): WebActionMeta {
  const meta = action?.result_metadata;
  const argQuery =
    typeof argsJson.query === 'string' && argsJson.query.trim()
      ? argsJson.query.trim()
      : undefined;
  const targetQuery = stripWebTargetPrefix(
    meta?.target || parsed.headers.target || action?.resolved_target
  );
  const query = meta?.query || parsed.headers.query || argQuery || targetQuery || undefined;
  const provider = meta?.provider || parsed.headers.provider || undefined;
  const sourceTrust = meta?.source_trust || parsed.headers.source_trust || undefined;
  const allowedDomains = parseStringArrayArg(argsJson.allowed_domains);
  const blockedDomains = parseStringArrayArg(argsJson.blocked_domains);
  const recency =
    typeof argsJson.recency === 'string' && argsJson.recency.trim()
      ? argsJson.recency.trim()
      : undefined;

  if (isError) {
    const errorCode = meta?.error_code || undefined;
    const errorMessage =
      rawOutput.trim() ||
      (state !== 'UNKNOWN' ? action?.error_message?.trim() : undefined) ||
      action?.result_summary?.trim() ||
      undefined;
    const { errorKind, httpStatus } = classifyWebError(errorCode, errorMessage);
    return {
      kind: 'search',
      query,
      provider,
      allowedDomains,
      blockedDomains,
      recency,
      sourceTrust,
      errorCode,
      errorKind,
      httpStatus,
      errorMessage,
    };
  }

  const parsedHits = parsed.hasSeparator
    ? parseSearchResultHits(parsed.body)
    : { hits: [], filteredHitCount: 0, parsedBody: false };
  const reportedCount = parseOptionalInt(meta?.result_count ?? parsed.headers.results);
  const resultCount = parsedHits.parsedBody ? parsedHits.hits.length : reportedCount;

  return {
    kind: 'search',
    query,
    provider,
    hits: parsedHits.parsedBody ? parsedHits.hits : undefined,
    resultCount,
    filteredHitCount: parsedHits.filteredHitCount > 0 ? parsedHits.filteredHitCount : undefined,
    allowedDomains,
    blockedDomains,
    recency,
    sourceTrust,
  };
}

export function buildWebReadMeta(
  argsJson: Record<string, unknown>,
  action: LiveAction | undefined,
  parsed: ParsedToolOutput,
  rawOutput: string,
  state: ActionState,
  isError: boolean
): WebActionMeta {
  const meta = action?.result_metadata;
  const argPath =
    typeof argsJson.path === 'string' && argsJson.path.trim() ? argsJson.path.trim() : undefined;
  const rawUrl =
    meta?.url ||
    stripWebTargetPrefix(meta?.target || parsed.headers.target || action?.resolved_target) ||
    stripWebTargetPrefix(argPath) ||
    undefined;
  const url = rawUrl || undefined;
  const rawFinalUrl = (meta?.final_url || parsed.headers.final_url || '').trim();
  const normalizedUrl = sanitizeSafeWebUrl(url);
  const normalizedFinalUrl = sanitizeSafeWebUrl(rawFinalUrl);
  const isEquivalentNormalizedUrl =
    Boolean(normalizedUrl && normalizedFinalUrl && normalizedUrl === normalizedFinalUrl) ||
    (Boolean(rawFinalUrl) && rawFinalUrl === url);
  const finalUrl = rawFinalUrl && !isEquivalentNormalizedUrl ? rawFinalUrl : undefined;
  const domain = extractWebDomain(url);
  const finalDomain = extractWebDomain(finalUrl);
  const title = (meta?.title || parsed.headers.title || '').trim() || undefined;
  const contentType = (meta?.content_type || parsed.headers.content_type || '').trim() || undefined;

  if (isError) {
    const errorCode = meta?.error_code || undefined;
    const errorMessage =
      rawOutput.trim() ||
      (state !== 'UNKNOWN' ? action?.error_message?.trim() : undefined) ||
      action?.result_summary?.trim() ||
      undefined;
    const { errorKind, httpStatus } = classifyWebError(errorCode, errorMessage);
    return {
      kind: 'web_read',
      url,
      finalUrl,
      domain,
      finalDomain,
      title,
      contentType,
      errorCode,
      errorKind,
      httpStatus,
      errorMessage,
    };
  }

  let startLine = parseOptionalInt(meta?.start_line);
  let endLine = parseOptionalInt(meta?.end_line);
  let totalLines = parseOptionalInt(meta?.total_lines);
  let truncated = meta?.truncated === 'true';
  let nextOffset = parseOptionalInt(meta?.next_offset);

  const linesHeader = parsed.headers.lines;
  if (linesHeader) {
    const rangeMatch = /^(\d+)-(\d+)\s*\/\s*(\d+)/.exec(linesHeader);
    if (rangeMatch) {
      startLine ??= Number.parseInt(rangeMatch[1], 10);
      endLine ??= Number.parseInt(rangeMatch[2], 10);
      totalLines ??= Number.parseInt(rangeMatch[3], 10);
    } else if (/^0\s*\/\s*0\b/.test(linesHeader)) {
      startLine ??= 0;
      endLine ??= 0;
      totalLines ??= 0;
    }
    if (linesHeader.includes('truncated')) truncated = true;
    const nextMatch = /offset=(\d+)/.exec(linesHeader);
    if (nextMatch) nextOffset ??= Number.parseInt(nextMatch[1], 10);
  }

  const content = parsed.hasSeparator ? parsed.body : undefined;

  return {
    kind: 'web_read',
    url,
    finalUrl,
    domain,
    finalDomain,
    title,
    contentType,
    content,
    startLine,
    endLine,
    totalLines,
    truncated: truncated || undefined,
    nextOffset,
    sourceTrust: meta?.source_trust || parsed.headers.source_trust || 'untrusted_external_web',
  };
}
