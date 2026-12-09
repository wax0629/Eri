import { useEffect, useMemo, useState } from 'react';
import { useWorkbench, type RunTraceData, type SpanItem, type TokenBuckets } from '../../types/eri';
import { MOCK_TRACE_RUNS } from '../../mock/data';

interface BucketRowDef {
  key: keyof TokenBuckets;
  label: string;
  colorVar: string;
}

const BUCKET_DEFS: BucketRowDef[] = [
  { key: 'uncachedInput', label: 'Uncached 输入', colorVar: 'var(--token-uncached)' },
  { key: 'cacheRead', label: 'Cache 读取', colorVar: 'var(--token-cache-read)' },
  { key: 'cacheWrite', label: 'Cache 写入', colorVar: 'var(--token-cache-write)' },
  { key: 'output', label: 'Output 输出', colorVar: 'var(--token-output)' },
  { key: 'reasoning', label: 'Reasoning 推理', colorVar: 'var(--token-reasoning)' },
];

function formatNumber(n: number): string {
  return n.toLocaleString('en-US');
}

function formatDuration(ms: number): string {
  if (ms >= 1000) {
    return `${(ms / 1000).toFixed(2)}s`;
  }
  return `${ms}ms`;
}

function getSpanStyle(span: SpanItem): {
  barColor: string;
  subTag: string | null;
  subColor: string;
} {
  if (span.kind === 'llm') {
    if (span.purpose === 'compaction') {
      return {
        barColor: 'var(--token-cache-write)',
        subTag: 'compaction',
        subColor: 'var(--status-warning-text)',
      };
    }
    return {
      barColor: 'var(--accent-primary)',
      subTag: null,
      subColor: 'var(--text-muted)',
    };
  }

  if (span.state === 'blocked') {
    return {
      barColor: 'var(--status-danger)',
      subTag: 'BLOCKED',
      subColor: 'var(--status-danger-text)',
    };
  }

  if (span.state === 'unknown') {
    return {
      barColor: 'var(--status-warning)',
      subTag: 'UNKNOWN',
      subColor: 'var(--status-warning-text)',
    };
  }

  if (span.concurrency === 'concurrent_read_only') {
    return {
      barColor: 'var(--token-output)',
      subTag: '并发',
      subColor: 'var(--text-muted)',
    };
  }

  return {
    barColor: 'var(--status-success)',
    subTag: null,
    subColor: 'var(--text-muted)',
  };
}

export function TracePanel() {
  const { activeSession } = useWorkbench();

  const [selectedRunId, setSelectedRunId] = useState<string>(() => {
    const match = MOCK_TRACE_RUNS.find((r) => r.runId === activeSession.activeRunId);
    return match ? match.runId : MOCK_TRACE_RUNS[0].runId;
  });

  useEffect(() => {
    const match = MOCK_TRACE_RUNS.find((r) => r.runId === activeSession.activeRunId);
    if (match) {
      setSelectedRunId(match.runId);
    }
  }, [activeSession.id, activeSession.activeRunId]);

  const activeRun: RunTraceData = useMemo(
    () => MOCK_TRACE_RUNS.find((r) => r.runId === selectedRunId) ?? MOCK_TRACE_RUNS[0],
    [selectedRunId]
  );

  const [selectedSpanId, setSelectedSpanId] = useState<string>(activeRun.spans[0]?.id ?? '');

  useEffect(() => {
    if (!activeRun.spans.some((s) => s.id === selectedSpanId)) {
      setSelectedSpanId(activeRun.spans[0]?.id ?? '');
    }
  }, [activeRun, selectedSpanId]);

  const selectedSpan = useMemo(
    () => activeRun.spans.find((s) => s.id === selectedSpanId) ?? activeRun.spans[0],
    [activeRun, selectedSpanId]
  );

  const totalTokens = useMemo(() => {
    if (!activeRun.tokens) return null;
    const t = activeRun.tokens;
    return t.uncachedInput + t.cacheRead + t.cacheWrite + t.output + t.reasoning;
  }, [activeRun.tokens]);

  return (
    <div
      className="flex h-full w-full flex-col overflow-y-auto"
      style={{ scrollbarGutter: 'stable' }}
    >
      {/* 1. 计费模式切换与四项核心指标（总费用 / TTFT / Steps / Cache 命中） */}
      <section className="px-4 pt-3.5 pb-4 shrink-0 eri-hairline-b space-y-3.5">
        <div
          className="grid grid-cols-2 gap-1 rounded-lg p-1"
          style={{ backgroundColor: 'var(--bg-subtle)' }}
          role="tablist"
          aria-label="切换运行计费样本"
        >
          {MOCK_TRACE_RUNS.map((run) => {
            const isSelected = run.runId === activeRun.runId;
            const isExact = run.billingMode === 'exact_5_bucket';
            return (
              <button
                key={run.runId}
                type="button"
                role="tab"
                aria-selected={isSelected}
                onClick={() => setSelectedRunId(run.runId)}
                className="rounded-md px-2.5 py-1.5 text-[12.5px] font-medium transition-all truncate"
                style={{
                  backgroundColor: isSelected ? 'var(--bg-elevated)' : 'transparent',
                  color: isSelected ? 'var(--text-primary)' : 'var(--text-secondary)',
                  boxShadow: isSelected ? '0 1px 2px rgba(15, 23, 42, 0.06)' : undefined,
                }}
              >
                {isExact ? '精确 5-Bucket 计费' : '中转未上报明细'}
              </button>
            );
          })}
        </div>

        <div className="text-[12px] truncate" style={{ color: 'var(--text-muted)' }}>
          {activeRun.modelLabel} · {activeRun.providerLabel}
        </div>

        <div className="grid grid-cols-4 gap-2 pt-0.5">
          <div className="min-w-0">
            <div className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
              总费用
            </div>
            <div
              className="mt-0.5 text-[15px] font-semibold font-mono tabular-nums truncate"
              style={{
                color:
                  activeRun.totalCostUsd !== null
                    ? 'var(--text-primary)'
                    : 'var(--text-secondary)',
              }}
            >
              {activeRun.totalCostUsd !== null
                ? `$${activeRun.totalCostUsd.toFixed(4)}`
                : 'unknown'}
            </div>
          </div>

          <div className="min-w-0">
            <div className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
              TTFT
            </div>
            <div
              className="mt-0.5 text-[15px] font-semibold font-mono tabular-nums truncate"
              style={{ color: 'var(--text-primary)' }}
            >
              {activeRun.ttftMs}ms
            </div>
          </div>

          <div className="min-w-0">
            <div className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
              Steps
            </div>
            <div
              className="mt-0.5 text-[15px] font-semibold font-mono tabular-nums truncate"
              style={{ color: 'var(--text-primary)' }}
            >
              {activeRun.stepCount}
            </div>
          </div>

          <div className="min-w-0">
            <div className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
              Cache 命中
            </div>
            {activeRun.cacheHitRatePct !== null ? (
              <div
                className="mt-0.5 text-[15px] font-semibold font-mono tabular-nums truncate"
                style={{ color: 'var(--status-success-text)' }}
              >
                {activeRun.cacheHitRatePct.toFixed(2)}%
              </div>
            ) : (
              <div
                className="mt-0.5 text-[14px] font-medium truncate"
                style={{ color: 'var(--status-warning-text)' }}
              >
                未上报
              </div>
            )}
          </div>
        </div>
      </section>

      {/* 2. Trace 耗时瀑布 */}
      <section className="px-4 py-3.5 shrink-0 eri-hairline-b space-y-2.5">
        <div className="flex items-center justify-between">
          <h2 className="text-[13px] font-medium" style={{ color: 'var(--text-primary)' }}>
            执行耗时瀑布
          </h2>
          <span
            className="text-[12px] font-mono tabular-nums"
            style={{ color: 'var(--text-muted)' }}
          >
            共 {(activeRun.totalDurationMs / 1000).toFixed(2)}s
          </span>
        </div>

        <div className="space-y-0.5">
          {activeRun.spans.map((span) => {
            const isSelected = selectedSpan?.id === span.id;
            const visual = getSpanStyle(span);
            const total = Math.max(activeRun.totalDurationMs, 1);
            const leftPct = Math.min(95, Math.max(0, (span.startOffsetMs / total) * 100));
            const widthPct = Math.min(
              100 - leftPct,
              Math.max(2.5, (span.durationMs / total) * 100)
            );

            return (
              <button
                key={span.id}
                type="button"
                onClick={() => setSelectedSpanId(span.id)}
                className="-mx-2 flex w-[calc(100%+16px)] items-center gap-2.5 rounded-md px-2 py-1.5 text-left transition-colors hover:bg-[var(--bg-hover)]"
                style={{
                  backgroundColor: isSelected ? 'var(--bg-active)' : undefined,
                }}
              >
                <div className="w-[54%] min-w-0 flex items-center gap-1.5">
                  <span
                    className="text-[12.5px] truncate"
                    style={{
                      color: isSelected ? 'var(--text-primary)' : 'var(--text-secondary)',
                      fontWeight: isSelected ? 500 : 400,
                    }}
                    title={span.name}
                  >
                    {span.name}
                  </span>
                  {visual.subTag && (
                    <span
                      className="text-[10.5px] font-mono shrink-0"
                      style={{ color: visual.subColor }}
                    >
                      {visual.subTag}
                    </span>
                  )}
                </div>

                <div className="w-[46%] flex items-center gap-2 min-w-0">
                  <div
                    className="relative h-1.5 flex-1 rounded-full overflow-hidden"
                    style={{ backgroundColor: 'var(--bg-subtle)' }}
                  >
                    <div
                      className="absolute inset-y-0 rounded-full"
                      style={{
                        left: `${leftPct}%`,
                        width: `${widthPct}%`,
                        minWidth: '4px',
                        backgroundColor: visual.barColor,
                      }}
                    />
                  </div>

                  <span
                    className="w-[44px] text-right text-[11.5px] font-mono tabular-nums shrink-0"
                    style={{ color: 'var(--text-muted)' }}
                  >
                    {formatDuration(span.durationMs)}
                  </span>
                </div>
              </button>
            );
          })}
        </div>

        {selectedSpan && (
          <div
            className="pt-2 eri-hairline-t flex items-baseline justify-between gap-3 text-[12px]"
            style={{ color: 'var(--text-secondary)' }}
          >
            <span className="leading-relaxed">
              {selectedSpan.detail ?? selectedSpan.name}
            </span>
            {selectedSpan.costUsd !== null && selectedSpan.costUsd > 0 && (
              <span
                className="font-mono tabular-nums shrink-0"
                style={{ color: 'var(--text-muted)' }}
              >
                ${selectedSpan.costUsd.toFixed(4)}
              </span>
            )}
          </div>
        )}
      </section>

      {/* 3. 5-Bucket Token 互斥构成 */}
      <section className="px-4 py-3.5 space-y-3">
        <div className="flex items-center justify-between">
          <h2 className="text-[13px] font-medium" style={{ color: 'var(--text-primary)' }}>
            5-Bucket Token 构成
          </h2>
          <span
            className="text-[12px] font-mono tabular-nums"
            style={{ color: 'var(--text-muted)' }}
          >
            {totalTokens !== null ? `${formatNumber(totalTokens)} Tokens` : '未上报 usage 明细'}
          </span>
        </div>

        {activeRun.tokens && totalTokens ? (
          <div
            className="flex h-1.5 w-full overflow-hidden rounded-full gap-[1px]"
            style={{ backgroundColor: 'var(--bg-subtle)' }}
            aria-label="5-Bucket Token 占比"
          >
            {BUCKET_DEFS.map((b) => {
              const val = activeRun.tokens![b.key];
              if (val <= 0) return null;
              const pct = (val / totalTokens) * 100;
              return (
                <div
                  key={b.key}
                  style={{
                    width: `${Math.max(1.5, pct)}%`,
                    backgroundColor: b.colorVar,
                  }}
                  title={`${b.label}：${formatNumber(val)}`}
                />
              );
            })}
          </div>
        ) : (
          <div
            className="h-1.5 w-full rounded-full"
            style={{ backgroundColor: 'var(--bg-subtle)' }}
          />
        )}

        <div className="space-y-1.5 pt-0.5">
          {BUCKET_DEFS.map((b) => {
            const val = activeRun.tokens ? activeRun.tokens[b.key] : null;
            const pct =
              val !== null && totalTokens && totalTokens > 0
                ? (val / totalTokens) * 100
                : null;

            return (
              <div
                key={b.key}
                className="flex items-center justify-between text-[12.5px]"
              >
                <div className="flex items-center gap-2 min-w-0">
                  <span
                    className="h-2 w-2 rounded-full shrink-0"
                    style={{
                      backgroundColor: val !== null ? b.colorVar : 'var(--border-strong)',
                    }}
                  />
                  <span style={{ color: 'var(--text-secondary)' }}>{b.label}</span>
                </div>

                {val !== null && pct !== null ? (
                  <div className="flex items-center gap-3 font-mono tabular-nums shrink-0">
                    <span style={{ color: 'var(--text-primary)' }}>{formatNumber(val)}</span>
                    <span
                      className="w-[42px] text-right text-[11.5px]"
                      style={{ color: 'var(--text-muted)' }}
                    >
                      {pct.toFixed(1)}%
                    </span>
                  </div>
                ) : (
                  <span className="text-[12px]" style={{ color: 'var(--text-muted)' }}>
                    未上报
                  </span>
                )}
              </div>
            );
          })}
        </div>

        <p
          className="pt-2 eri-hairline-t text-[12px] leading-relaxed"
          style={{ color: 'var(--text-muted)' }}
        >
          {activeRun.billingMode === 'exact_5_bucket'
            ? `${activeRun.costBreakdownNote} · 5-Bucket 严格互斥，Cache 命中率 86.96%。`
            : `${activeRun.costBreakdownNote}。中转网关省略缓存明细时严格记为「未上报」，绝不伪造为 0%。`}
        </p>
      </section>
    </div>
  );
}
