import { useEffect, useMemo, useState } from 'react';
import { api } from '../../api/client';
import type * as DTO from '../../api/types';
import { formatInspectorError, inspectorApi, type InspectorApi, type WireCallRecord } from '../../api/inspector';
import { useWorkbench, type Message } from '../../types/eri';
import { diffIsoMs, formatDurationMs, formatUsd, readTtftMs } from './format';

export interface TraceApi {
  listRuns: (sessionId: string) => Promise<DTO.Page<DTO.Run>>;
  listActions: (runId: string) => Promise<{ run_id: string; actions: DTO.Action[] }>;
  listMessages: (sessionId: string) => Promise<DTO.Page<DTO.Message>>;
}

const defaultTraceApi: TraceApi = {
  listRuns: (sessionId) => api.listRuns(sessionId, { limit: 15 }),
  listActions: (runId) => api.listActions(runId),
  listMessages: (sessionId) => api.listMessages(sessionId, { limit: 200 }),
};

interface TraceSectionProps {
  sessionId: string;
  refreshTick: number;
  traceClient?: TraceApi;
  inspectorClient?: InspectorApi;
  onSummaryChange?: (summary: string) => void;
}

const RUN_STATUS: Record<DTO.Run['status'], { text: string; cls: string }> = {
  completed: { text: '已完成', cls: 'bg-[var(--status-success-bg)] text-[var(--status-success-text)]' },
  running: { text: '运行中', cls: 'bg-[var(--status-info-bg)] text-[var(--status-info-text)]' },
  aborted: { text: '已中止', cls: 'bg-[var(--status-warning-bg)] text-[var(--status-warning-text)]' },
  failed: { text: '失败', cls: 'bg-[var(--status-danger-bg)] text-[var(--status-danger-text)]' },
  queued: { text: '排队中', cls: 'bg-[var(--status-neutral-bg)] text-[var(--status-neutral-text)]' },
};

const ACTION_STATE: Record<DTO.Action['state'], string> = {
  ACCEPTED: 'text-[var(--status-success-text)]',
  BLOCKED: 'text-[var(--status-warning-text)]',
  UNKNOWN: 'text-[var(--status-warning-text)]',
  running: 'text-[var(--status-info-text)]',
  pending: 'text-[var(--text-muted)]',
};

const stepMapKey = (runId: string, stepNo: number) => `${runId}:${stepNo}`;

export function TraceSection({ sessionId, refreshTick, traceClient = defaultTraceApi, inspectorClient = inspectorApi, onSummaryChange }: TraceSectionProps) {
  const { activeMessages } = useWorkbench();
  const [runs, setRuns] = useState<DTO.Run[]>([]);
  const [actionsByRun, setActionsByRun] = useState<Record<string, DTO.Action[]>>({});
  const [rawMessages, setRawMessages] = useState<DTO.Message[]>([]);
  const [wireCalls, setWireCalls] = useState<WireCallRecord[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (!sessionId) {
      setRuns([]); setActionsByRun({}); setRawMessages([]); setWireCalls([]); setError(null);
      onSummaryChange?.('');
      return;
    }
    let cancelled = false;
    setLoading(true); setError(null);

    Promise.all([
      traceClient.listRuns(sessionId),
      traceClient.listMessages(sessionId).catch(() => ({ items: [], next_marker: '', has_more: false })),
      inspectorClient.listCalls({ session_id: sessionId, limit: 100 }).catch(() => ({ detail_capture_enabled: false, items: [], has_more: false })),
    ])
      .then(async ([runsPage, msgsPage, callsPage]) => {
        if (cancelled) return;
        const recentRuns = runsPage.items.slice(0, 10);
        const actionPairs = await Promise.all(
          recentRuns.map((run) => traceClient.listActions(run.id).then((r) => [run.id, r.actions] as const).catch(() => [run.id, [] as DTO.Action[]] as const)),
        );
        if (cancelled) return;
        setRuns(recentRuns);
        setActionsByRun(Object.fromEntries(actionPairs));
        setRawMessages(msgsPage.items);
        setWireCalls(callsPage.items);
        onSummaryChange?.(recentRuns.length > 0 ? `${recentRuns.length} 次运行` : '暂无运行');
      })
      .catch((err) => { if (!cancelled) setError(formatInspectorError(err, '加载执行时间线失败')); })
      .finally(() => { if (!cancelled) setLoading(false); });

    return () => { cancelled = true; };
  }, [sessionId, refreshTick, traceClient, inspectorClient, onSummaryChange]);

  const timeline = useMemo(() => {
    const rawMsgMap = new Map<string, DTO.Message>();
    for (const m of rawMessages) if (m.role === 'assistant' && m.run_id && m.step_no > 0) rawMsgMap.set(stepMapKey(m.run_id, m.step_no), m);

    const uiMsgMap = new Map<string, Message & { metadata?: Record<string, unknown> }>();
    for (const m of activeMessages) if (m.role === 'assistant' && m.runId && m.stepNumber > 0) uiMsgMap.set(stepMapKey(m.runId, m.stepNumber), m as Message & { metadata?: Record<string, unknown> });

    const callsByStep = new Map<string, WireCallRecord[]>();
    const compactionByRun = new Map<string, number>();
    for (const c of wireCalls) {
      if (!c.run_id) continue;
      if (c.purpose === 'compaction') compactionByRun.set(c.run_id, (compactionByRun.get(c.run_id) ?? 0) + 1);
      if (c.step_no > 0) {
        const key = stepMapKey(c.run_id, c.step_no);
        const list = callsByStep.get(key) ?? [];
        list.push(c);
        callsByStep.set(key, list);
      }
    }

    return runs.map((run) => {
      const actions = actionsByRun[run.id] ?? [];
      const stepNums = new Set<number>();
      for (const a of actions) if (a.step_no > 0) stepNums.add(a.step_no);
      for (const m of rawMessages) if (m.run_id === run.id && m.role === 'assistant' && m.step_no > 0) stepNums.add(m.step_no);
      for (const m of activeMessages) if (m.runId === run.id && m.role === 'assistant' && m.stepNumber > 0) stepNums.add(m.stepNumber);
      for (const c of wireCalls) if (c.run_id === run.id && c.step_no > 0) stepNums.add(c.step_no);

      let prevTime = run.started_at;
      const steps = [...stepNums].sort((a, b) => a - b).map((stepNo) => {
        const key = stepMapKey(run.id, stepNo);
        const rawMsg = rawMsgMap.get(key);
        const uiMsg = uiMsgMap.get(key);
        const stepActions = actions.filter((a) => a.step_no === stepNo).sort((a, b) => a.action_index - b.action_index);
        const stepCalls = callsByStep.get(key) ?? [];
        const ttftMs = (rawMsg ? readTtftMs({ metadata: rawMsg.metadata }) : null) ?? (uiMsg ? readTtftMs(uiMsg) : null);
        const lastEnd = stepActions.reduce<string | null>((acc, a) => (!a.finished_at ? acc : !acc || Date.parse(a.finished_at) > Date.parse(acc) ? a.finished_at : acc), null);
        const stepEnd = lastEnd ?? rawMsg?.created_at ?? null;
        const durationMs = diffIsoMs(prevTime, stepEnd) ?? uiMsg?.metrics?.latencyMs ?? (stepActions.length ? stepActions.reduce((acc, a) => acc + (diffIsoMs(a.started_at, a.finished_at) ?? 0), 0) : null);
        if (stepEnd) prevTime = stepEnd;

        const maxAttempt = stepCalls.reduce((m, c) => Math.max(m, c.attempt), 1);
        const retries = Math.max(0, maxAttempt - 1, stepCalls.filter((c) => c.request_diff?.is_retry).length);
        const model = (rawMsg?.provider && rawMsg?.model ? `${rawMsg.provider}/${rawMsg.model}` : rawMsg?.model) || uiMsg?.modelLabel || stepCalls[0]?.model || '—';
        return { stepNo, model, thinkingLevel: rawMsg?.thinking_level, ttftMs, durationMs, retries, hasCompaction: stepCalls.some((c) => c.purpose === 'compaction'), actions: stepActions };
      });
      return { run, durationMs: diffIsoMs(run.started_at, run.finished_at), compactionCount: compactionByRun.get(run.id) ?? 0, steps };
    });
  }, [runs, actionsByRun, rawMessages, activeMessages, wireCalls]);

  if (!sessionId) {
    return <div className="px-3.5 pb-3.5 pt-1 text-[12px] text-[var(--text-muted)]">选择会话后可查看每次运行的步骤首字延迟与工具耗时时间线。</div>;
  }

  return (
    <div className="space-y-3 px-3.5 pb-3.5 pt-1 text-[12px]" data-testid="inspector-trace-section">
      {error && <p className="py-1 text-[var(--status-danger-text)]" role="alert">{error}</p>}
      {loading && runs.length === 0 && <p className="py-1 text-[var(--text-muted)]">正在加载执行时间线…</p>}
      {!loading && runs.length === 0 && !error && <p className="py-1 text-[var(--text-muted)]">当前会话暂无运行记录。</p>}

      {timeline.map(({ run, durationMs, compactionCount, steps }) => {
        const st = RUN_STATUS[run.status];
        const ut = run.usage_total;
        const runCost = ut.cost.status === 'unknown' && ut.known_cost_usd === 0 ? (ut.unknown_cost_count > 0 ? '费用未知' : '—') : `${formatUsd(ut.known_cost_usd)}${ut.unknown_cost_count > 0 ? ` +${ut.unknown_cost_count}未知` : ''}`;
        return (
          <div key={run.id} className="space-y-2 pt-2 first:border-t-0 first:pt-0 eri-hairline-t" data-testid={`trace-run-${run.id}`}>
            <div className="flex items-center justify-between gap-2">
              <div className="flex min-w-0 items-center gap-1.5">
                <span className={`shrink-0 rounded px-1.5 py-0.5 text-[10.5px] font-medium ${st.cls}`}>{st.text}</span>
                <span className="truncate font-mono text-[11.5px] text-[var(--text-primary)]">{run.id.slice(0, 12)}</span>
                {compactionCount > 0 && <span className="shrink-0 rounded bg-[var(--status-info-bg)] px-1 py-0.5 text-[10.5px] text-[var(--status-info-text)]">压缩 ×{compactionCount}</span>}
              </div>
              <span className="shrink-0 font-mono text-[11px] tabular-nums text-[var(--text-muted)]">{run.status === 'running' ? '运行中' : formatDurationMs(durationMs)} · {runCost}</span>
            </div>

            {steps.length === 0 ? (
              <div className="pl-2 text-[11.5px] text-[var(--text-muted)]">暂无步骤详情</div>
            ) : (
              <div className="space-y-1.5 pl-2">
                {steps.map((step) => (
                  <div key={`${run.id}-${step.stepNo}`} className="space-y-1" data-testid={`trace-step-${run.id}-${step.stepNo}`}>
                    <div className="flex flex-wrap items-center justify-between gap-1.5">
                      <div className="flex min-w-0 items-center gap-1.5">
                        <span className="font-mono text-[11.5px] font-medium text-[var(--text-primary)]">Step {step.stepNo}</span>
                        <span className="truncate font-mono text-[11px] text-[var(--text-secondary)]">{step.model}</span>
                        {step.thinkingLevel && step.thinkingLevel !== 'off' && <span className="text-[10.5px] text-[var(--text-muted)]">({step.thinkingLevel})</span>}
                        {step.retries > 0 && <span className="rounded bg-[var(--status-warning-bg)] px-1 py-0.5 text-[10px] text-[var(--status-warning-text)]">重试 ×{step.retries}</span>}
                        {step.hasCompaction && <span className="rounded bg-[var(--status-info-bg)] px-1 py-0.5 text-[10px] text-[var(--status-info-text)]">压缩</span>}
                      </div>
                      <div className="shrink-0 font-mono text-[11px] tabular-nums text-[var(--text-muted)]">
                        <span data-testid={`trace-ttft-${run.id}-${step.stepNo}`}>TTFT {step.ttftMs !== null ? formatDurationMs(step.ttftMs) : '—'}</span>
                        <span> · 总计 {formatDurationMs(step.durationMs)}</span>
                      </div>
                    </div>

                    {step.actions.length > 0 && (
                      <div className="space-y-0.5 pl-3">
                        {step.actions.map((act) => (
                          <div key={act.id} className="flex items-center justify-between gap-2 py-0.5 text-[11.5px]" data-testid={`trace-action-${act.id}`}>
                            <div className="flex min-w-0 items-center gap-1.5">
                              <span className="font-mono font-medium text-[var(--text-primary)]">{act.tool_name}</span>
                              <span className={`shrink-0 rounded px-1 py-0.5 text-[10px] ${act.side_effect ? 'bg-[var(--status-warning-bg)] text-[var(--status-warning-text)]' : 'bg-[var(--bg-subtle)] text-[var(--text-secondary)]'}`}>
                                {act.side_effect ? '串行副作用' : '并行只读'}
                              </span>
                              {act.resolved_target && <span className="truncate font-mono text-[11px] text-[var(--text-muted)]">{act.resolved_target}</span>}
                            </div>
                            <div className="shrink-0 font-mono text-[11px] tabular-nums">
                              <span className={ACTION_STATE[act.state]}>{act.state}</span>
                              <span className="ml-1.5 text-[var(--text-muted)]">{formatDurationMs(diffIsoMs(act.started_at, act.finished_at))}</span>
                            </div>
                          </div>
                        ))}
                      </div>
                    )}
                  </div>
                ))}
              </div>
            )}
          </div>
        );
      })}
    </div>
  );
}
