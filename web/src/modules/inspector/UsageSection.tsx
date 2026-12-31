import { useEffect, useState } from 'react';
import { formatInspectorError, inspectorApi, type InspectorApi, type TelemetryUsageResponse, type UsageScope, type UsageWindow } from '../../api/inspector';
import { isApiErrorStatus } from '../../api/transport';
import { formatBytes, formatCacheHitRate, formatPurpose, formatTokens, formatUsd, sumUsageTokens } from './format';

interface UsageSectionProps { sessionId: string; projectId: string; refreshTick: number; inspectorClient?: InspectorApi; onSummaryChange?: (summary: string) => void }

const SCOPES: Array<{ value: UsageScope; label: string }> = [
  { value: 'session', label: '当前会话' }, { value: 'project', label: '当前项目' }, { value: 'global', label: '全局' },
];
const WINDOWS: Array<{ value: UsageWindow; label: string }> = [
  { value: 'today', label: '今天' }, { value: '7d', label: '近 7 天' }, { value: 'all', label: '全部' },
];
const BUCKETS = [
  { key: 'uncached_input_tokens', label: '非缓存输入', color: 'var(--token-uncached)' },
  { key: 'cache_read_tokens', label: '缓存读取', color: 'var(--token-cache-read)' },
  { key: 'cache_write_tokens', label: '缓存写入', color: 'var(--token-cache-write)' },
  { key: 'output_tokens', label: '输出', color: 'var(--token-output)' },
  { key: 'reasoning_tokens', label: '思考推理', color: 'var(--token-reasoning)' },
] as const;

const formatRowCost = (knownUsd: number, exact: number, estimated: number, unknown: number) =>
  exact + estimated === 0 && unknown > 0 ? '未知' : `${formatUsd(knownUsd)}${unknown > 0 ? ` +${unknown}未知` : ''}`;

export function UsageSection({ sessionId, projectId, refreshTick, inspectorClient = inspectorApi, onSummaryChange }: UsageSectionProps) {
  const [scope, setScope] = useState<UsageScope>('session');
  const [windowRange, setWindowRange] = useState<UsageWindow>('all');
  const [data, setData] = useState<TelemetryUsageResponse | null>(null);
  const [status, setStatus] = useState({ loading: false, error: null as string | null, unavailable: false });

  const missingTarget = (scope === 'session' && !sessionId) || (scope === 'project' && !projectId);

  useEffect(() => {
    if (missingTarget) { setData(null); setStatus({ loading: false, error: null, unavailable: false }); onSummaryChange?.(''); return; }
    const ac = new AbortController();
    setStatus({ loading: true, error: null, unavailable: false });
    inspectorClient
      .getUsage({ scope, session_id: scope === 'session' ? sessionId : undefined, project_id: scope === 'project' ? projectId : undefined, window: windowRange }, ac.signal)
      .then((res) => {
        if (ac.signal.aborted) return;
        setData(res);
        const totalTok = sumUsageTokens(res.usage);
        const knownCalls = res.exact_cost_calls + res.estimated_cost_calls;
        const costTag = res.total_calls === 0 ? '' : knownCalls === 0 && res.unknown_cost_calls > 0 ? ' · 费用未知' : ` · ${formatUsd(res.known_cost_usd)}`;
        onSummaryChange?.(res.total_calls > 0 ? `${formatTokens(totalTok)} tok${costTag}` : '暂无');
      })
      .catch((err) => {
        if (ac.signal.aborted) return;
        if (isApiErrorStatus(err, 404)) { setData(null); onSummaryChange?.(''); setStatus((s) => ({ ...s, unavailable: true })); return; }
        setStatus((s) => ({ ...s, error: formatInspectorError(err, '加载用量统计失败') }));
      })
      .finally(() => { if (!ac.signal.aborted) setStatus((s) => ({ ...s, loading: false })); });
    return () => ac.abort();
  }, [scope, windowRange, sessionId, projectId, refreshTick, missingTarget, inspectorClient, onSummaryChange]);

  const totalTokens = sumUsageTokens(data?.usage);
  const allCostUnknown = Boolean(data && data.total_calls > 0 && data.exact_cost_calls + data.estimated_cost_calls === 0 && data.unknown_cost_calls > 0);
  const dedupPct = data && data.storage.total_manifest_blocks > 0 ? `${((data.storage.total_reused_blocks / data.storage.total_manifest_blocks) * 100).toFixed(0)}%` : '—';

  return (
    <div className="space-y-3 px-3.5 pb-3.5 pt-1 text-[12px]" data-testid="inspector-usage-section">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="inline-flex items-center rounded-md bg-[var(--bg-subtle)] p-0.5" role="tablist" aria-label="用量统计范围">
          {SCOPES.map((opt) => (
            <button key={opt.value} type="button" role="tab" aria-selected={scope === opt.value} data-testid={`usage-scope-${opt.value}`} onClick={() => setScope(opt.value)} className="eri-pressable eri-segment-btn rounded px-2 py-1 text-[11.5px] font-medium">{opt.label}</button>
          ))}
        </div>
        <div className="inline-flex items-center rounded-md bg-[var(--bg-subtle)] p-0.5" role="tablist" aria-label="用量时间窗口">
          {WINDOWS.map((opt) => (
            <button key={opt.value} type="button" role="tab" aria-selected={windowRange === opt.value} data-testid={`usage-window-${opt.value}`} onClick={() => setWindowRange(opt.value)} className="eri-pressable eri-segment-btn rounded px-2 py-1 text-[11.5px] font-medium">{opt.label}</button>
          ))}
        </div>
      </div>

      {missingTarget && <p className="py-1 text-[var(--text-muted)]">{scope === 'session' ? '当前未选中会话，可发起对话或切换至「全局」查看用量。' : '当前会话未归属项目，可切换至「当前会话」或「全局」。'}</p>}
      {!missingTarget && status.unavailable && <p className="py-1 text-[var(--text-muted)]">当前后端尚未启用用量汇总接口。</p>}
      {!missingTarget && status.error && <p className="py-1 text-[var(--status-danger-text)]" role="alert">{status.error}</p>}
      {!missingTarget && status.loading && !data && <p className="py-1 text-[var(--text-muted)]">正在加载用量汇总…</p>}

      {!missingTarget && data && (
        <>
          <div className="grid grid-cols-3 gap-2 py-2 eri-hairline-t eri-hairline-b">
            <div>
              <div className="text-[11px] text-[var(--text-muted)]">{allCostUnknown ? '费用状态' : '已知费用'}</div>
              <div className="mt-0.5 text-[14px] font-medium tabular-nums text-[var(--text-primary)]" data-testid="usage-cost-value">
                {data.total_calls === 0 ? '—' : allCostUnknown ? '费用未知' : formatUsd(data.known_cost_usd)}
              </div>
            </div>
            <div>
              <div className="text-[11px] text-[var(--text-muted)]">缓存命中率</div>
              <div className="mt-0.5 text-[14px] font-medium tabular-nums text-[var(--text-primary)]" data-testid="usage-cache-hit-rate">{formatCacheHitRate(data.usage)}</div>
            </div>
            <div>
              <div className="text-[11px] text-[var(--text-muted)]">总 Token · 调用</div>
              <div className="mt-0.5 text-[14px] font-medium tabular-nums text-[var(--text-primary)]">
                {formatTokens(totalTokens)} <span className="text-[11.5px] font-normal text-[var(--text-muted)]">/ {data.total_calls}次</span>
              </div>
            </div>
          </div>

          {data.unknown_cost_calls > 0 && (
            <div className="rounded-md border border-[var(--status-warning-border)] bg-[var(--status-warning-bg)] px-2.5 py-1.5 text-[11.5px] text-[var(--status-warning-text)]" data-testid="usage-unknown-cost-notice">
              含 {data.unknown_cost_calls} 次未知费用调用，未计入已知费用小计
            </div>
          )}

          <div className="space-y-1.5">
            {totalTokens > 0 && (
              <div className="flex h-1.5 w-full overflow-hidden rounded-full bg-[var(--bg-subtle)]" aria-hidden="true">
                {BUCKETS.map((b) => data.usage[b.key] > 0 ? <div key={b.key} style={{ width: `${Math.max(1, (data.usage[b.key] / totalTokens) * 100)}%`, backgroundColor: b.color }} /> : null)}
              </div>
            )}
            <div className="space-y-1">
              {BUCKETS.map((b) => (
                <div key={b.key} className="flex items-center justify-between gap-2">
                  <span className="inline-flex items-center gap-1.5 text-[var(--text-secondary)]">
                    <span className="h-2 w-2 shrink-0 rounded-full" style={{ backgroundColor: b.color }} aria-hidden="true" />
                    <span>{b.label}</span>
                  </span>
                  <span className="font-mono tabular-nums text-[var(--text-primary)]">{formatTokens(data.usage[b.key])}</span>
                </div>
              ))}
            </div>
          </div>

          {data.by_purpose.length > 0 && (
            <div className="space-y-1 pt-2 eri-hairline-t">
              <div className="text-[11.5px] font-medium text-[var(--text-muted)]">按用途拆分</div>
              {data.by_purpose.map((row) => (
                <div key={row.purpose} className="flex items-center justify-between gap-2 py-0.5">
                  <span className="truncate text-[var(--text-secondary)]">{formatPurpose(row.purpose)} · {row.calls}次</span>
                  <span className="shrink-0 font-mono tabular-nums text-[var(--text-primary)]">
                    {formatTokens(sumUsageTokens(row.usage))} · {formatRowCost(row.known_cost_usd, row.exact_cost_calls, row.estimated_cost_calls, row.unknown_cost_calls)}
                  </span>
                </div>
              ))}
            </div>
          )}

          {data.by_model.length > 0 && (
            <div className="space-y-1 pt-2 eri-hairline-t">
              <div className="text-[11.5px] font-medium text-[var(--text-muted)]">按模型明细</div>
              {data.by_model.map((row) => (
                <div key={`${row.provider}/${row.model}`} className="flex items-center justify-between gap-2 py-0.5">
                  <div className="min-w-0 truncate">
                    <span className="font-mono text-[11.5px] text-[var(--text-primary)]">{row.provider ? `${row.provider}/${row.model}` : row.model}</span>
                    <span className="ml-1.5 text-[11px] text-[var(--text-muted)]">{row.calls}次 · 命中 {formatCacheHitRate(row.usage)}</span>
                  </div>
                  <span className="shrink-0 font-mono tabular-nums text-[var(--text-secondary)]">{formatRowCost(row.known_cost_usd, row.exact_cost_calls, row.estimated_cost_calls, row.unknown_cost_calls)}</span>
                </div>
              ))}
            </div>
          )}

          <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 pt-2 text-[11px] text-[var(--text-muted)] tabular-nums eri-hairline-t" data-testid="usage-storage-stats">
            <span>发包采集：{data.storage.detail_capture_enabled ? '已开启' : '已关闭'}</span>
            <span>唯一块 {data.storage.unique_chunks}（{formatBytes(data.storage.unique_chunk_bytes)}）· 复用率 {dedupPct} · 节省 {formatBytes(data.storage.total_reused_bytes)}</span>
          </div>
        </>
      )}
    </div>
  );
}
