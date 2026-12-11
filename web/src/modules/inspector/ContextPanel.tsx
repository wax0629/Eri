import { useEffect, useMemo, useState } from 'react';
import ReactMarkdown from 'react-markdown';
import remarkGfm from 'remark-gfm';
import { ArrowUpRight, ChevronRight } from 'lucide-react';
import {
  useWorkbench,
  type ContextDynamicTailEntry,
  type ContextManifestData,
} from '../../types/eri';
import { MOCK_CONTEXT_MANIFESTS } from '../../mock/data';

function formatNum(n: number): string {
  return n.toLocaleString('en-US');
}

function formatBytes(bytes: number): string {
  if (bytes >= 1024) {
    return `${(bytes / 1024).toFixed(1)} KB`;
  }
  return `${bytes} B`;
}

export function ContextPanel() {
  const { activeSession, activeMessages, queuedSteers, inspectActionInFiles } = useWorkbench();

  const [selectedCallId, setSelectedCallId] = useState<string>(() => {
    const match = MOCK_CONTEXT_MANIFESTS.find((m) => m.sessionId === activeSession.id);
    return match ? match.callId : MOCK_CONTEXT_MANIFESTS[0].callId;
  });

  useEffect(() => {
    const match = MOCK_CONTEXT_MANIFESTS.find((m) => m.sessionId === activeSession.id);
    if (match) {
      setSelectedCallId(match.callId);
    }
  }, [activeSession.id]);

  const manifest: ContextManifestData = useMemo(
    () =>
      MOCK_CONTEXT_MANIFESTS.find((m) => m.callId === selectedCallId) ??
      MOCK_CONTEXT_MANIFESTS[0],
    [selectedCallId]
  );

  const [openLayers, setOpenLayers] = useState<Record<number, boolean>>({
    1: true,
    2: true,
    3: true,
    4: true,
  });
  const [animatedLayers, setAnimatedLayers] = useState<Record<number, boolean>>({});

  const [expandedSegmentName, setExpandedSegmentName] = useState<string | null>(null);
  const [expandedBlobId, setExpandedBlobId] = useState<string | null>(null);

  const toggleLayer = (layer: number) => {
    setAnimatedLayers((prev) => (prev[layer] ? prev : { ...prev, [layer]: true }));
    setOpenLayers((prev) => ({ ...prev, [layer]: !prev[layer] }));
  };

  // 动态捕获主对话中已注入及排队待注入的 Steer 插话
  const liveSteerEntries: ContextDynamicTailEntry[] = useMemo(() => {
    const queued: ContextDynamicTailEntry[] = queuedSteers.map((st) => ({
      key: `queued_${st.id}`,
      label: '待注入 Steer 插话',
      value: st.content,
      source: 'steer' as const,
    }));

    const injected: ContextDynamicTailEntry[] = activeMessages
      .filter(
        (m) =>
          m.content.startsWith('[插话引导]') ||
          m.content.startsWith('[Steer') ||
          m.content.startsWith('**[Steer')
      )
      .map((m) => ({
        key: `live_${m.id}`,
        label: '实时 Steer 插话',
        value: m.content
          .replace(/^\[插话引导\]\s*/, '')
          .replace(/^\*\*\[Steer[^\]]*\]\*\*\s*/, '')
          .replace(/^\[Steer[^\]]*\]\s*/, '')
          .trim(),
        source: 'steer' as const,
      }));

    return [...injected, ...queued];
  }, [activeMessages, queuedSteers]);

  const tailEntries = useMemo(
    () => [...manifest.layer4DynamicTail.entries, ...liveSteerEntries],
    [manifest.layer4DynamicTail.entries, liveSteerEntries]
  );

  const windowPct = Math.min(
    100,
    (manifest.totalPromptTokens / Math.max(1, manifest.contextWindowLimit)) * 100
  );

  const layerShares = useMemo(() => {
    const total = Math.max(1, manifest.totalPromptTokens);
    return {
      l1: (manifest.layer1StaticPrefix.tokenCount / total) * 100,
      l2: (manifest.layer2CompactionSummary.tokenCount / total) * 100,
      l3: (manifest.layer3ActiveHistory.tokenCount / total) * 100,
      l4: (manifest.layer4DynamicTail.tokenCount / total) * 100,
    };
  }, [manifest]);

  return (
    <div
      className="flex h-full w-full flex-col overflow-y-auto"
      style={{ scrollbarGutter: 'stable' }}
    >
      {/* 1. 调用切换、Token 用量与 Local Prefix vs Provider Cache 双列对照 */}
      <section className="px-4 pt-3.5 pb-4 shrink-0 eri-hairline-b space-y-3.5">
        <div
          className="grid grid-cols-2 gap-1 rounded-lg p-1"
          style={{ backgroundColor: 'var(--bg-subtle)' }}
          role="tablist"
          aria-label="选择 LLM 调用快照"
        >
          {MOCK_CONTEXT_MANIFESTS.map((item) => {
            const selected = item.callId === manifest.callId;
            return (
              <button
                key={item.callId}
                type="button"
                role="tab"
                aria-selected={selected}
                onClick={() => setSelectedCallId(item.callId)}
                className="eri-pressable eri-segment-btn rounded-md px-2.5 py-1.5 text-[12.5px] font-medium truncate"
              >
                {item.modelLabel}
              </button>
            );
          })}
        </div>

        <div className="space-y-1.5">
          <div className="flex items-center justify-between text-[12px]">
            <span style={{ color: 'var(--text-secondary)' }}>{manifest.stepLabel}</span>
            <span className="font-mono tabular-nums" style={{ color: 'var(--text-muted)' }}>
              {formatNum(manifest.totalPromptTokens)} / {formatNum(manifest.contextWindowLimit)}{' '}
              Tokens（{windowPct.toFixed(1)}%）
            </span>
          </div>

          <div
            className="flex h-1.5 w-full overflow-hidden rounded-full gap-[1px]"
            style={{ backgroundColor: 'var(--bg-subtle)' }}
            aria-label="4-Layer Context Token 构成"
          >
            <div
              style={{
                width: `${Math.max(2, layerShares.l1)}%`,
                backgroundColor: 'var(--token-cache-read)',
              }}
              title={`Layer 1 · 静态前缀：${formatNum(manifest.layer1StaticPrefix.tokenCount)} Tokens`}
            />
            {manifest.layer2CompactionSummary.tokenCount > 0 && (
              <div
                style={{
                  width: `${Math.max(2, layerShares.l2)}%`,
                  backgroundColor: 'var(--token-cache-write)',
                }}
                title={`Layer 2 · 压缩摘要：${formatNum(manifest.layer2CompactionSummary.tokenCount)} Tokens`}
              />
            )}
            <div
              style={{
                width: `${Math.max(2, layerShares.l3)}%`,
                backgroundColor: 'var(--token-uncached)',
              }}
              title={`Layer 3 · 活跃消息与 Tier-1 遮蔽：${formatNum(manifest.layer3ActiveHistory.tokenCount)} Tokens`}
            />
            <div
              style={{
                width: `${Math.max(2, layerShares.l4)}%`,
                backgroundColor: 'var(--token-output)',
              }}
              title={`Layer 4 · 动态尾部：${formatNum(manifest.layer4DynamicTail.tokenCount)} Tokens`}
            />
          </div>
        </div>

        {/* 独立对照：Local Prefix 稳定性 vs Provider 上报 Cache 命中 */}
        <div className="grid grid-cols-2 gap-4 pt-1">
          <div className="min-w-0">
            <div className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
              Local Prefix 稳定性
            </div>
            <div
              className="mt-0.5 text-[13.5px] font-medium truncate"
              style={{ color: 'var(--status-success-text)' }}
            >
              SHA-256 一致
            </div>
            <div
              className="mt-0.5 text-[11.5px] font-mono tabular-nums truncate"
              style={{ color: 'var(--text-muted)' }}
            >
              {manifest.layer1StaticPrefix.sha256} ·{' '}
              {formatBytes(manifest.localPrefixStability.matchedBytes)}
            </div>
          </div>

          <div className="min-w-0">
            <div className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
              Provider 上报 Cache
            </div>
            {manifest.providerReportedCache.status === 'hit' &&
            manifest.providerReportedCache.hitRatePct !== null ? (
              <>
                <div
                  className="mt-0.5 text-[14px] font-semibold font-mono tabular-nums truncate"
                  style={{ color: 'var(--status-success-text)' }}
                >
                  {manifest.providerReportedCache.hitRatePct.toFixed(2)}%
                </div>
                <div
                  className="mt-0.5 text-[11.5px] font-mono tabular-nums truncate"
                  style={{ color: 'var(--text-muted)' }}
                >
                  命中 {formatNum(manifest.providerReportedCache.cachedTokens ?? 0)} Tokens
                </div>
              </>
            ) : (
              <>
                <div
                  className="mt-0.5 text-[13.5px] font-medium truncate"
                  style={{ color: 'var(--status-warning-text)' }}
                >
                  未上报
                </div>
                <div
                  className="mt-0.5 text-[11.5px] truncate"
                  style={{ color: 'var(--text-muted)' }}
                >
                  网关未返回 Cache 统计
                </div>
              </>
            )}
          </div>
        </div>
      </section>

      {/* 2. 4-Layer Context 扁平折叠栈（零嵌套卡片） */}
      <div className="divide-y" style={{ borderColor: 'var(--border-subtle)' }}>
        {/* Layer 1 · 静态前缀 */}
        <section>
          <button
            type="button"
            onClick={() => toggleLayer(1)}
            aria-expanded={openLayers[1]}
            className="eri-pressable flex w-full items-center justify-between gap-2 px-4 py-3 text-left hover:bg-[var(--bg-hover)]"
          >
            <div className="flex items-center gap-2 min-w-0">
              <ChevronRight
                size={14}
                className="eri-chevron shrink-0"
                style={{
                  color: 'var(--text-muted)',
                  transform: openLayers[1] ? 'rotate(90deg)' : 'rotate(0deg)',
                }}
              />
              <span
                className="h-2 w-2 rounded-full shrink-0"
                style={{ backgroundColor: 'var(--token-cache-read)' }}
              />
              <span
                className="text-[13px] font-medium truncate"
                style={{ color: 'var(--text-primary)' }}
              >
                Layer 1 · 静态前缀
              </span>
            </div>

            <div className="flex items-center gap-2 shrink-0">
              <span
                className="text-[11px] font-mono"
                style={{ color: 'var(--status-success-text)' }}
              >
                SHA-256 一致
              </span>
              <span
                className="text-[12px] font-mono tabular-nums"
                style={{ color: 'var(--text-muted)' }}
              >
                {formatNum(manifest.layer1StaticPrefix.tokenCount)}
              </span>
            </div>
          </button>

          {openLayers[1] && (
            <div
              className={`${
                animatedLayers[1] ? 'eri-disclosure-enter ' : ''
              }px-4 pb-3.5 space-y-1`}
            >
              {manifest.layer1StaticPrefix.segments.map((seg) => {
                const isExpanded = expandedSegmentName === seg.name;
                return (
                  <div key={seg.name}>
                    <button
                      type="button"
                      onClick={() => setExpandedSegmentName(isExpanded ? null : seg.name)}
                      className="eri-pressable -mx-2 flex w-[calc(100%+16px)] items-center justify-between gap-3 rounded-md px-2 py-1.5 text-left hover:bg-[var(--bg-hover)]"
                    >
                      <span
                        className="text-[12.5px] truncate"
                        style={{ color: 'var(--text-secondary)' }}
                      >
                        {seg.name}
                      </span>
                      <span
                        className="text-[12px] font-mono tabular-nums shrink-0"
                        style={{ color: 'var(--text-muted)' }}
                      >
                        {formatNum(seg.tokens)}
                      </span>
                    </button>
                    {isExpanded && (
                      <div
                        className="eri-disclosure-enter px-2 pb-1.5 text-[12px] leading-relaxed"
                        style={{ color: 'var(--text-muted)' }}
                      >
                        <div>{seg.preview}</div>
                        <div className="mt-0.5 font-mono text-[11px]">SHA-256: {seg.hash}</div>
                      </div>
                    )}
                  </div>
                );
              })}
            </div>
          )}
        </section>

        {/* Layer 2 · 压缩摘要 */}
        <section>
          <button
            type="button"
            onClick={() => toggleLayer(2)}
            aria-expanded={openLayers[2]}
            className="eri-pressable flex w-full items-center justify-between gap-2 px-4 py-3 text-left hover:bg-[var(--bg-hover)]"
          >
            <div className="flex items-center gap-2 min-w-0">
              <ChevronRight
                size={14}
                className="eri-chevron shrink-0"
                style={{
                  color: 'var(--text-muted)',
                  transform: openLayers[2] ? 'rotate(90deg)' : 'rotate(0deg)',
                }}
              />
              <span
                className="h-2 w-2 rounded-full shrink-0"
                style={{ backgroundColor: 'var(--token-cache-write)' }}
              />
              <span
                className="text-[13px] font-medium truncate"
                style={{ color: 'var(--text-primary)' }}
              >
                Layer 2 · 压缩摘要
              </span>
            </div>

            <span
              className="text-[12px] font-mono tabular-nums shrink-0"
              style={{ color: 'var(--text-muted)' }}
            >
              {formatNum(manifest.layer2CompactionSummary.tokenCount)}
            </span>
          </button>

          {openLayers[2] && (
            <div
              className={`${
                animatedLayers[2] ? 'eri-disclosure-enter ' : ''
              }px-4 pb-3.5 space-y-2`}
            >
              <div className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
                {manifest.layer2CompactionSummary.triggeredBy}
              </div>
              <div
                className="text-[12.5px] leading-relaxed space-y-1.5 [&_h3]:text-[12.5px] [&_h3]:font-medium [&_h3]:mb-1 [&_ul]:list-disc [&_ul]:pl-4 [&_ul]:space-y-1 [&_code]:font-mono [&_code]:text-[11.5px]"
                style={{ color: 'var(--text-secondary)' }}
              >
                <ReactMarkdown remarkPlugins={[remarkGfm]}>
                  {manifest.layer2CompactionSummary.markdownSummary}
                </ReactMarkdown>
              </div>
            </div>
          )}
        </section>

        {/* Layer 3 · 活跃消息与 Tier-1 遮蔽 */}
        <section>
          <button
            type="button"
            onClick={() => toggleLayer(3)}
            aria-expanded={openLayers[3]}
            className="eri-pressable flex w-full items-center justify-between gap-2 px-4 py-3 text-left hover:bg-[var(--bg-hover)]"
          >
            <div className="flex items-center gap-2 min-w-0">
              <ChevronRight
                size={14}
                className="eri-chevron shrink-0"
                style={{
                  color: 'var(--text-muted)',
                  transform: openLayers[3] ? 'rotate(90deg)' : 'rotate(0deg)',
                }}
              />
              <span
                className="h-2 w-2 rounded-full shrink-0"
                style={{ backgroundColor: 'var(--token-uncached)' }}
              />
              <span
                className="text-[13px] font-medium truncate"
                style={{ color: 'var(--text-primary)' }}
              >
                Layer 3 · 活跃消息与 Tier-1 遮蔽
              </span>
            </div>

            <span
              className="text-[12px] font-mono tabular-nums shrink-0"
              style={{ color: 'var(--text-muted)' }}
            >
              {formatNum(manifest.layer3ActiveHistory.tokenCount)}
            </span>
          </button>

          {openLayers[3] && (
            <div
              className={`${
                animatedLayers[3] ? 'eri-disclosure-enter ' : ''
              }px-4 pb-3.5 space-y-3`}
            >
              {manifest.layer3ActiveHistory.items.map((item) => {
                const ptr = item.blobPointer;
                const isExpanded = ptr && expandedBlobId === ptr.blobId;

                return (
                  <div key={item.id} className="space-y-1">
                    <div className="flex items-baseline justify-between gap-3">
                      <span
                        className="text-[12.5px] font-medium truncate"
                        style={{ color: 'var(--text-primary)' }}
                      >
                        {item.label}
                      </span>
                      <span
                        className="text-[11.5px] font-mono tabular-nums shrink-0"
                        style={{ color: 'var(--text-muted)' }}
                      >
                        {item.tokens}
                      </span>
                    </div>

                    {ptr ? (
                      <div className="space-y-1">
                        <div className="flex items-center justify-between gap-2 flex-wrap text-[12px]">
                          <button
                            type="button"
                            onClick={() =>
                              setExpandedBlobId(isExpanded ? null : ptr.blobId)
                            }
                            className="eri-text-action-accent font-mono text-[11.5px] text-left"
                          >
                            [{ptr.blobId} -&gt; {ptr.retrievalTool}]（原{' '}
                            {formatBytes(ptr.originalBytes)}）
                          </button>

                          {ptr.blobId === 'blob:act_04' && (
                            <button
                              type="button"
                              onClick={() =>
                                inspectActionInFiles('act_04', 'pkg/core/loop/runner.go')
                              }
                              className="eri-text-action inline-flex items-center gap-0.5 text-[11.5px] shrink-0"
                            >
                              <span>打开 Files Diff</span>
                              <ArrowUpRight size={11.5} />
                            </button>
                          )}
                        </div>

                        {isExpanded && (
                          <div
                            className="eri-disclosure-enter text-[12px] leading-relaxed"
                            style={{ color: 'var(--text-muted)' }}
                          >
                            保留摘要：{ptr.summary}
                          </div>
                        )}
                      </div>
                    ) : (
                      <div
                        className="text-[12px] leading-relaxed"
                        style={{ color: 'var(--text-muted)' }}
                      >
                        {item.preview}
                      </div>
                    )}
                  </div>
                );
              })}
            </div>
          )}
        </section>

        {/* Layer 4 · 动态尾部 */}
        <section>
          <button
            type="button"
            onClick={() => toggleLayer(4)}
            aria-expanded={openLayers[4]}
            className="eri-pressable flex w-full items-center justify-between gap-2 px-4 py-3 text-left hover:bg-[var(--bg-hover)]"
          >
            <div className="flex items-center gap-2 min-w-0">
              <ChevronRight
                size={14}
                className="eri-chevron shrink-0"
                style={{
                  color: 'var(--text-muted)',
                  transform: openLayers[4] ? 'rotate(90deg)' : 'rotate(0deg)',
                }}
              />
              <span
                className="h-2 w-2 rounded-full shrink-0"
                style={{ backgroundColor: 'var(--token-output)' }}
              />
              <span
                className="text-[13px] font-medium truncate"
                style={{ color: 'var(--text-primary)' }}
              >
                Layer 4 · 动态尾部
              </span>
            </div>

            <span
              className="text-[12px] font-mono tabular-nums shrink-0"
              style={{ color: 'var(--text-muted)' }}
            >
              {formatNum(manifest.layer4DynamicTail.tokenCount)}
            </span>
          </button>

          {openLayers[4] && (
            <div
              className={`${
                animatedLayers[4] ? 'eri-disclosure-enter ' : ''
              }px-4 pb-4 space-y-2.5`}
            >
              {tailEntries.map((entry) => (
                <div key={entry.key} className="space-y-0.5">
                  <div
                    className="text-[12px] font-medium"
                    style={{ color: 'var(--text-secondary)' }}
                  >
                    {entry.label}
                  </div>
                  <div
                    className="text-[12px] leading-relaxed break-words"
                    style={{ color: 'var(--text-muted)' }}
                  >
                    {entry.value}
                  </div>
                </div>
              ))}
            </div>
          )}
        </section>
      </div>
    </div>
  );
}
