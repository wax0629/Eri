import { useEffect, useMemo, useRef, useState } from 'react';
import { ChevronRight } from 'lucide-react';
import {
  formatInspectorError, inspectorApi, type InspectorApi, type ManifestBlock,
  type TelemetryCallDetailResponse, type TelemetryRawChunkResponse, type TelemetryRawRequestResponse, type WireCallRecord,
} from '../../api/inspector';
import { isApiErrorStatus } from '../../api/transport';
import { formatBytes, formatLayerTitle, formatPrettyJson, formatPurpose, formatTokens } from './format';

interface ContextSectionProps {
  sessionId: string;
  refreshTick: number;
  inspectorClient?: InspectorApi;
  onSummaryChange?: (summary: string) => void;
}

interface ChunkState { open: boolean; loading: boolean; data?: TelemetryRawChunkResponse; error?: string }

const LAYER_ORDER = [1, 2, 3, 4, 5, 0];
const RAW_PRE_CLS = 'overflow-auto whitespace-pre-wrap break-all rounded-md border border-[var(--border-subtle)] bg-[var(--bg-code)] p-2 font-mono text-[11px] leading-relaxed';

export function ContextSection({ sessionId, refreshTick, inspectorClient = inspectorApi, onSummaryChange }: ContextSectionProps) {
  const sessionRef = useRef(sessionId);
  sessionRef.current = sessionId;

  const [calls, setCalls] = useState<WireCallRecord[]>([]);
  const [captureEnabled, setCaptureEnabled] = useState(true);
  const [nextSeq, setNextSeq] = useState<number | undefined>(undefined);
  const [listState, setListState] = useState({ loading: false, loadingMore: false, error: null as string | null, unavailable: false });

  const [selectedCallId, setSelectedCallId] = useState<string | null>(null);
  const [detail, setDetail] = useState<TelemetryCallDetailResponse | null>(null);
  const [detailState, setDetailState] = useState({ loading: false, error: null as string | null });
  const [chunks, setChunks] = useState<Record<string, ChunkState>>({});
  const [fullRaw, setFullRaw] = useState({ open: false, loading: false, error: null as string | null, cache: {} as Record<string, TelemetryRawRequestResponse> });

  useEffect(() => {
    setSelectedCallId(null); setDetail(null); setChunks({});
    setFullRaw({ open: false, loading: false, error: null, cache: {} });
    if (!sessionId) {
      setCalls([]); setNextSeq(undefined);
      setListState({ loading: false, loadingMore: false, error: null, unavailable: false });
      onSummaryChange?.('');
      return;
    }

    const ac = new AbortController();
    setListState({ loading: true, loadingMore: false, error: null, unavailable: false });
    inspectorClient
      .listCalls({ session_id: sessionId, limit: 25 }, ac.signal)
      .then((res) => {
        if (ac.signal.aborted) return;
        setCaptureEnabled(res.detail_capture_enabled);
        setCalls(res.items);
        setNextSeq(res.has_more ? res.next_before_capture_seq : undefined);
        setSelectedCallId(res.items[0]?.id ?? null);
        onSummaryChange?.(res.items.length > 0 ? `${res.items.length} 次发包` : res.detail_capture_enabled ? '暂无发包' : '采集已关闭');
      })
      .catch((err) => {
        if (ac.signal.aborted) return;
        if (isApiErrorStatus(err, 404)) { setCalls([]); onSummaryChange?.(''); setListState((s) => ({ ...s, unavailable: true })); return; }
        setListState((s) => ({ ...s, error: formatInspectorError(err, '加载发包记录失败') }));
      })
      .finally(() => { if (!ac.signal.aborted) setListState((s) => ({ ...s, loading: false })); });
    return () => ac.abort();
  }, [sessionId, refreshTick, inspectorClient, onSummaryChange]);

  useEffect(() => {
    if (!selectedCallId) { setDetail(null); setDetailState({ loading: false, error: null }); return; }
    const ac = new AbortController();
    setDetailState({ loading: true, error: null });
    setFullRaw((p) => ({ ...p, open: false, error: null }));
    inspectorClient
      .getCallDetail(selectedCallId, ac.signal)
      .then((res) => { if (!ac.signal.aborted) setDetail(res); })
      .catch((err) => { if (!ac.signal.aborted) setDetailState((s) => ({ ...s, error: formatInspectorError(err, '加载分块清单失败') })); })
      .finally(() => { if (!ac.signal.aborted) setDetailState((s) => ({ ...s, loading: false })); });
    return () => ac.abort();
  }, [selectedCallId, inspectorClient]);

  const handleLoadMore = async () => {
    if (!sessionId || !nextSeq || listState.loadingMore) return;
    const target = sessionId;
    setListState((s) => ({ ...s, loadingMore: true }));
    try {
      const res = await inspectorClient.listCalls({ session_id: target, before_capture_seq: nextSeq, limit: 25 });
      if (sessionRef.current !== target) return;
      setCalls((prev) => [...prev, ...res.items]);
      setNextSeq(res.has_more ? res.next_before_capture_seq : undefined);
    } catch (err) {
      if (sessionRef.current === target) setListState((s) => ({ ...s, error: formatInspectorError(err, '加载更多记录失败') }));
    } finally {
      if (sessionRef.current === target) setListState((s) => ({ ...s, loadingMore: false }));
    }
  };

  const toggleBlockRaw = async (callId: string, block: ManifestBlock) => {
    const key = `${callId}:${block.ordinal}:${block.content_hash}`;
    const cur = chunks[key];
    const nextOpen = !cur?.open;
    setChunks((p) => ({ ...p, [key]: { ...cur, open: nextOpen, loading: Boolean(nextOpen && !cur?.data && !cur?.loading), error: undefined } }));
    if (!nextOpen || cur?.data || cur?.loading) return;
    const target = sessionId;
    try {
      const res = await inspectorClient.getCallRaw(callId, { chunk_hash: block.content_hash });
      if (sessionRef.current === target && res.mode === 'chunk') setChunks((p) => ({ ...p, [key]: { ...p[key], open: true, loading: false, data: res } }));
    } catch (err) {
      if (sessionRef.current === target) setChunks((p) => ({ ...p, [key]: { ...p[key], open: true, loading: false, error: formatInspectorError(err, '读取块原文失败') } }));
    }
  };

  const toggleFullRaw = async (callId: string) => {
    const nextOpen = !fullRaw.open;
    const cached = fullRaw.cache[callId];
    setFullRaw((p) => ({ ...p, open: nextOpen, error: null, loading: Boolean(nextOpen && !cached && !p.loading) }));
    if (!nextOpen || cached || fullRaw.loading) return;
    const target = sessionId;
    try {
      const res = await inspectorClient.getCallRaw(callId);
      if (sessionRef.current === target && res.mode === 'request') setFullRaw((p) => ({ ...p, loading: false, cache: { ...p.cache, [callId]: res } }));
    } catch (err) {
      if (sessionRef.current === target) setFullRaw((p) => ({ ...p, loading: false, error: formatInspectorError(err, '还原完整脱敏请求失败') }));
    }
  };

  const groupedLayers = useMemo(() => {
    if (!detail) return [];
    const byLayer = new Map<number, ManifestBlock[]>();
    for (const b of detail.manifest.blocks) byLayer.set(b.layer, [...(byLayer.get(b.layer) ?? []), b]);
    return LAYER_ORDER.filter((l) => (byLayer.get(l)?.length ?? 0) > 0).map((layer) => {
      const blocks = byLayer.get(layer)!;
      return { layer, title: formatLayerTitle(layer), blocks, bytes: blocks.reduce((a, b) => a + b.byte_size, 0), tokens: blocks.reduce((a, b) => a + b.estimated_tokens, 0) };
    });
  }, [detail]);

  if (!sessionId) return <div className="px-3.5 pb-3.5 pt-1 text-[12px] text-[var(--text-muted)]">选择或发起会话后，可在此检视每次实际发包的四层上下文结构。</div>;

  const diff = detail?.manifest.request_diff;
  const paramChanges = Object.entries(diff?.param_changes ?? {});
  const paramEntries = Object.entries(diff?.params ?? {});
  const redactionNotes = detail?.manifest.redaction_notes ?? detail?.call.redaction_notes ?? [];
  const activeFullRaw = selectedCallId ? fullRaw.cache[selectedCallId] : undefined;
  const hasDiff = Boolean(diff && (diff.previous_call_id || diff.is_retry || diff.changed_model || diff.changed_wire_api || paramChanges.length || paramEntries.length || diff.added_block_hashes?.length || diff.removed_block_hashes?.length));

  return (
    <div className="space-y-3 px-3.5 pb-3.5 pt-1 text-[12px]" data-testid="inspector-context-section">
      {!captureEnabled && (
        <div className="rounded-md border border-[var(--border-subtle)] bg-[var(--bg-subtle)] px-2.5 py-2 text-[11.5px] leading-relaxed text-[var(--text-secondary)]" data-testid="context-capture-disabled-notice">
          详细发包采集当前已关闭，新请求不落盘快照；历史已采集记录仍可只读检视。可在「设置 → 常规与连接」开启。
        </div>
      )}
      {listState.unavailable && <p className="py-1 text-[var(--text-muted)]">当前后端尚未启用发包清单接口。</p>}
      {listState.error && <p className="py-1 text-[var(--status-danger-text)]" role="alert">{listState.error}</p>}
      {listState.loading && calls.length === 0 && <p className="py-1 text-[var(--text-muted)]">正在加载发包记录…</p>}
      {!listState.loading && !listState.unavailable && calls.length === 0 && !listState.error && <p className="py-1 text-[var(--text-muted)]">当前会话尚无实际发包快照。</p>}

      {calls.length > 0 && (
        <div className="space-y-1">
          <div className="max-h-40 space-y-0.5 overflow-y-auto">
            {calls.map((call) => {
              const reusePct = call.dedup_total_blocks > 0 ? Math.round((call.dedup_reused_blocks / call.dedup_total_blocks) * 100) : 0;
              return (
                <button key={call.id} type="button" data-selected={call.id === selectedCallId ? 'true' : undefined} data-testid={`context-call-${call.id}`} onClick={() => setSelectedCallId(call.id)} className="eri-pressable eri-selectable-row flex w-full items-center justify-between gap-2 rounded-md px-2 py-1.5 text-left">
                  <div className="flex min-w-0 items-center gap-1.5">
                    <span className="font-mono text-[11.5px] font-medium text-[var(--text-primary)]">Step {call.step_no}</span>
                    <span className="text-[11px] text-[var(--text-secondary)]">{formatPurpose(call.purpose)}</span>
                    {(call.attempt > 1 || call.request_diff?.is_retry) && <span className="rounded bg-[var(--status-warning-bg)] px-1 py-0.5 text-[10.5px] text-[var(--status-warning-text)]">重试 #{call.attempt}</span>}
                    {call.model && <span className="truncate font-mono text-[11px] text-[var(--text-muted)]">{call.model}</span>}
                  </div>
                  <span className="shrink-0 font-mono text-[11px] tabular-nums text-[var(--text-muted)]">复用 {reusePct}% · {formatBytes(call.body_bytes)}</span>
                </button>
              );
            })}
          </div>
          {nextSeq !== undefined && (
            <button type="button" disabled={listState.loadingMore} onClick={() => void handleLoadMore()} className="eri-text-action text-[11.5px]">
              {listState.loadingMore ? '加载中…' : '加载更早记录'}
            </button>
          )}
        </div>
      )}

      {detailState.loading && <p className="py-1 text-[var(--text-muted)]">正在读取四层分块清单…</p>}
      {detailState.error && <p className="py-1 text-[var(--status-danger-text)]" role="alert">{detailState.error}</p>}

      {detail && !detailState.loading && (
        <div className="space-y-2.5 pt-2 eri-hairline-t">
          <div className="flex flex-wrap items-center justify-between gap-1 text-[11px] text-[var(--text-muted)]">
            <span className="truncate font-mono" title={`${detail.call.method} ${detail.call.url}`}>{detail.call.method} {detail.call.url}</span>
            <span className="shrink-0 font-mono tabular-nums">{formatBytes(detail.manifest.body_bytes)} · ~{formatTokens(detail.manifest.estimated_input_tokens)} tok (估算)</span>
          </div>

          {redactionNotes.length > 0 && (
            <div className="space-y-0.5 rounded-md border border-[var(--status-info-border)] bg-[var(--status-info-bg)] px-2.5 py-1.5 text-[11px] text-[var(--status-info-text)]" data-testid="context-redaction-notes">
              <div className="font-medium">脱敏与缺失提示（{redactionNotes.length}）</div>
              {redactionNotes.map((n, idx) => <div key={`${n.location}-${idx}`} className="font-mono">{n.location} [{n.status === 'missing' ? '缺失' : '已脱敏'}]：{n.reason}</div>)}
            </div>
          )}

          {hasDiff && diff && (
            <div className="space-y-1 py-1.5 text-[11.5px] eri-hairline-t eri-hairline-b" data-testid="context-request-diff">
              <div className="flex flex-wrap items-center gap-2">
                <span className="font-medium text-[var(--text-secondary)]">较上次变化</span>
                {diff.changed_model && <span className="text-[var(--status-warning-text)]">模型变更</span>}
                {diff.changed_wire_api && <span className="text-[var(--status-warning-text)]">协议变更</span>}
                {(diff.added_block_hashes?.length ?? 0) > 0 && <span className="font-mono tabular-nums text-[var(--status-success-text)]">+{diff.added_block_hashes!.length} 新增块</span>}
                {(diff.removed_block_hashes?.length ?? 0) > 0 && <span className="font-mono tabular-nums text-[var(--status-danger-text)]">-{diff.removed_block_hashes!.length} 移除块</span>}
              </div>
              {paramChanges.map(([k, c]) => <div key={k} className="font-mono text-[11px] text-[var(--text-muted)]">{k}: {c.from ?? '∅'} → {c.to ?? '∅'}</div>)}
              {paramEntries.length > 0 && <div className="font-mono text-[11px] text-[var(--text-muted)]">参数：{paramEntries.map(([k, v]) => `${k}=${v}`).join(' · ')}</div>}
            </div>
          )}

          <div className="space-y-2" data-testid="context-manifest-layers">
            {groupedLayers.map((group) => (
              <div key={group.layer} className="space-y-1">
                <div className="flex items-center justify-between gap-2 text-[11.5px]">
                  <span className="font-medium text-[var(--text-secondary)]">{group.title}</span>
                  <span className="font-mono text-[11px] tabular-nums text-[var(--text-muted)]">{group.blocks.length} 块 · {formatBytes(group.bytes)} · ~{formatTokens(group.tokens)} tok</span>
                </div>
                <div className="space-y-0.5">
                  {group.blocks.map((block) => {
                    const key = `${detail.call.id}:${block.ordinal}:${block.content_hash}`;
                    const st = chunks[key];
                    const open = Boolean(st?.open);
                    return (
                      <div key={key}>
                        <button type="button" aria-expanded={open} data-testid={`context-block-${block.ordinal}`} onClick={() => void toggleBlockRaw(detail.call.id, block)} className="eri-pressable flex w-full items-center justify-between gap-2 rounded px-2 py-1 text-left hover:bg-[var(--bg-hover)]">
                          <span className="flex min-w-0 items-center gap-1.5">
                            <ChevronRight size={12} className={`eri-chevron shrink-0 text-[var(--text-muted)] ${open ? 'rotate-90' : ''}`} />
                            <span className="truncate font-mono text-[11.5px] text-[var(--text-primary)]">{block.label || block.field_path}</span>
                            {block.reused && <span className="shrink-0 rounded bg-[var(--status-success-bg)] px-1 py-0.5 text-[10px] text-[var(--status-success-text)]">复用</span>}
                          </span>
                          <span className="shrink-0 font-mono text-[11px] tabular-nums text-[var(--text-muted)]">{formatBytes(block.byte_size)} · ~{formatTokens(block.estimated_tokens)}</span>
                        </button>
                        {open && (
                          <div className="mt-1 pl-4">
                            {st?.loading && <p className="text-[11px] text-[var(--text-muted)]">正在按需读取块正文…</p>}
                            {st?.error && <p className="text-[11px] text-[var(--status-danger-text)]">{st.error}</p>}
                            {st?.data && <pre className={`max-h-56 text-[var(--text-primary)] ${RAW_PRE_CLS}`} data-testid={`context-block-raw-${block.ordinal}`}>{formatPrettyJson(st.data.body_text)}</pre>}
                          </div>
                        )}
                      </div>
                    );
                  })}
                </div>
              </div>
            ))}
          </div>

          <div className="pt-2 eri-hairline-t">
            <button type="button" aria-expanded={fullRaw.open} data-testid="context-toggle-full-raw" onClick={() => void toggleFullRaw(detail.call.id)} className="eri-pressable inline-flex items-center gap-1.5 rounded-md px-2 py-1 text-[11.5px] font-medium text-[var(--accent-text)] hover:bg-[var(--bg-hover)]">
              <ChevronRight size={12} className={`eri-chevron ${fullRaw.open ? 'rotate-90' : ''}`} />
              <span>{fullRaw.open ? '收起完整脱敏请求 JSON' : '查看完整脱敏请求 JSON'}</span>
            </button>
            {fullRaw.open && (
              <div className="mt-2 space-y-1.5">
                {fullRaw.loading && <p className="text-[11.5px] text-[var(--text-muted)]">正在还原完整脱敏请求…</p>}
                {fullRaw.error && <p className="text-[11.5px] text-[var(--status-danger-text)]">{fullRaw.error}</p>}
                {activeFullRaw && (
                  <div className="space-y-1.5" data-testid="context-full-raw-viewer">
                    {activeFullRaw.headers && Object.keys(activeFullRaw.headers).length > 0 && (
                      <pre className={`max-h-32 text-[var(--text-secondary)] ${RAW_PRE_CLS}`}>
                        {Object.entries(activeFullRaw.headers).map(([k, vals]) => `${k}: ${vals.join(', ')}`).join('\n')}
                      </pre>
                    )}
                    <pre className={`max-h-72 text-[var(--text-primary)] ${RAW_PRE_CLS}`}>{formatPrettyJson(activeFullRaw.body_text)}</pre>
                  </div>
                )}
              </div>
            )}
          </div>
        </div>
      )}
    </div>
  );
}
