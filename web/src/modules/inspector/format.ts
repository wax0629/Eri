import type { TelemetryUsageBuckets } from '../../api/inspector';

export function sumUsageTokens(u?: TelemetryUsageBuckets | null): number {
  if (!u) return 0;
  return u.uncached_input_tokens + u.cache_read_tokens + u.cache_write_tokens + u.output_tokens + u.reasoning_tokens;
}

export function formatTokens(n: number): string {
  if (!Number.isFinite(n)) return '0';
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(2)}M`;
  if (n >= 10_000) return `${(n / 1_000).toFixed(1)}K`;
  return Math.round(n).toLocaleString('en-US');
}

export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B';
  if (bytes < 1024) return `${Math.round(bytes)} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(2)} MB`;
}

export function formatUsd(usd: number): string {
  if (!Number.isFinite(usd)) return '—';
  if (usd === 0) return '$0.00';
  return usd < 0.01 ? `$${usd.toFixed(4)}` : `$${usd.toFixed(3)}`;
}

export function formatCacheHitRate(u?: TelemetryUsageBuckets | null): string {
  if (!u || !u.has_cache_breakdown) return '未上报';
  const totalInput = u.uncached_input_tokens + u.cache_read_tokens + u.cache_write_tokens;
  return totalInput > 0 ? `${((u.cache_read_tokens / totalInput) * 100).toFixed(1)}%` : '—';
}

export function formatDurationMs(ms?: number | null): string {
  if (typeof ms !== 'number' || !Number.isFinite(ms) || ms < 0) return '—';
  if (ms < 1000) return `${Math.round(ms)} ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(2)} s`;
  return `${Math.floor(ms / 60_000)}m ${Math.round((ms % 60_000) / 1000)}s`;
}

export function diffIsoMs(start?: string | null, end?: string | null): number | null {
  if (!start || !end) return null;
  const s = Date.parse(start);
  const e = Date.parse(end);
  return Number.isFinite(s) && Number.isFinite(e) && e >= s ? e - s : null;
}

const PURPOSE_LABELS: Record<string, string> = { main: '主对话', compaction: '压缩摘要', handoff: '会话交接' };
export const formatPurpose = (purpose?: string) => (purpose ? (PURPOSE_LABELS[purpose] ?? purpose) : '其他');

const LAYER_LABELS: Record<number, string> = {
  1: 'Layer 1 · 静态系统与工具',
  2: 'Layer 2 · 压缩摘要',
  3: 'Layer 3 · 历史消息',
  4: 'Layer 4 · 动态尾',
  5: '协议参数',
};
export const formatLayerTitle = (layer: number) => LAYER_LABELS[layer] ?? '其他原始块';

export function formatPrettyJson(text: string): string {
  const trimmed = text.trim();
  if (!trimmed || (trimmed[0] !== '{' && trimmed[0] !== '[')) return text;
  try {
    return JSON.stringify(JSON.parse(trimmed), null, 2);
  } catch {
    return text;
  }
}

export function readTtftMs(source: { metrics?: { ttftMs?: number }; metadata?: Record<string, unknown> }): number | null {
  const direct = source.metrics?.ttftMs;
  if (typeof direct === 'number' && Number.isFinite(direct) && direct >= 0) return direct;
  const raw = source.metadata?.ttft_ms;
  return typeof raw === 'number' && Number.isFinite(raw) && raw >= 0 ? raw : null;
}
