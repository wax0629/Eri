import { useCallback, useEffect, useRef, useState } from 'react';
import { RefreshCw } from 'lucide-react';
import type { RuntimeCapabilities } from '../../api/types';
import {
  createInitialRuntimeProbeState,
  probeRuntime,
  type RuntimeProbeClient,
  type RuntimeProbeState,
} from './controller';

export interface StorageSettingsTabProps {
  open: boolean;
  initialCapabilities: RuntimeCapabilities | null;
  initialConnected: boolean;
  probeClient?: RuntimeProbeClient;
}

export interface StorageSettingsViewProps {
  state: RuntimeProbeState;
  fallbackCapabilities: RuntimeCapabilities | null;
  fallbackConnected: boolean;
  onRefresh: () => void;
}

export function StorageSettingsView({
  state,
  fallbackCapabilities,
  fallbackConnected,
  onRefresh,
}: StorageSettingsViewProps) {
  const effectiveCapabilities = state.checkedAt !== null ? state.capabilities : fallbackCapabilities;
  const isConnected = state.checkedAt !== null ? state.connected : fallbackConnected;
  const modules = effectiveCapabilities?.modules ?? [];
  const packs = effectiveCapabilities?.packs ?? [];

  return (
    <div className="space-y-4">
      <div className="flex items-start justify-between gap-3">
        <div>
          <h3 className="text-[14px] font-medium" style={{ color: 'var(--text-primary)' }}>
            SQLite WAL 运行时探针与本地边界
          </h3>
          <p className="mt-1 text-[12.5px]" style={{ color: 'var(--text-muted)' }}>
            实时探测本地 <code className="font-mono">GET /healthz</code> 与{' '}
            <code className="font-mono">GET /api/capabilities</code>，如实呈现生效目录与模块装配状态。
          </p>
        </div>
        <button
          type="button"
          onClick={onRefresh}
          disabled={state.loading}
          className="eri-pressable inline-flex h-7 shrink-0 items-center gap-1.5 rounded-md px-2.5 text-[12px] hover:bg-[var(--bg-hover)]"
          style={{
            color: 'var(--text-secondary)',
            border: '1px solid var(--border-default)',
          }}
        >
          <RefreshCw size={12} className={state.loading ? 'eri-run-ring' : undefined} />
          <span>{state.loading ? '探测中…' : '重新探测'}</span>
        </button>
      </div>

      {(state.healthError || state.capabilitiesError) && (
        <div
          role="alert"
          className="space-y-1 rounded-md px-3 py-2 text-[12px]"
          style={{
            backgroundColor: 'var(--status-danger-bg)',
            border: '1px solid var(--status-danger-border)',
            color: 'var(--status-danger-text)',
          }}
        >
          {state.healthError && <div>{state.healthError}</div>}
          {state.capabilitiesError && <div>{state.capabilitiesError}</div>}
        </div>
      )}

      <div
        className="divide-y text-[13px]"
        style={{ borderTop: '1px solid var(--border-subtle)' }}
      >
        <div className="flex items-center justify-between gap-4 py-3">
          <span style={{ color: 'var(--text-secondary)' }}>Go Runtime 连接状态</span>
          <span
            className="font-mono text-[12px]"
            style={{
              color: isConnected ? 'var(--status-success-text)' : 'var(--text-muted)',
            }}
          >
            {isConnected
              ? `已连接${state.health?.status ? ` (${state.health.status})` : ''}`
              : state.loading
                ? '正在探测本地 API…'
                : '离线（未检测到本地 API）'}
          </span>
        </div>

        <div className="flex items-center justify-between gap-4 py-3">
          <span style={{ color: 'var(--text-secondary)' }}>服务端版本</span>
          <code className="font-mono text-[12px]" style={{ color: 'var(--text-primary)' }}>
            {effectiveCapabilities?.version ? `v${effectiveCapabilities.version}` : '未获取'}
          </code>
        </div>

        <div className="flex items-center justify-between gap-4 py-3">
          <span className="shrink-0" style={{ color: 'var(--text-secondary)' }}>
            生效数据目录 (home_dir)
          </span>
          <code
            className="min-w-0 break-all text-right font-mono text-[12px]"
            style={{ color: state.health?.home_dir ? 'var(--text-primary)' : 'var(--text-muted)' }}
          >
            {state.health?.home_dir || '未获取（需连接本地 Runtime）'}
          </code>
        </div>

        <div className="flex items-start justify-between gap-4 py-3">
          <span className="shrink-0" style={{ color: 'var(--text-secondary)' }}>
            已装载模块 (modules)
          </span>
          <div className="min-w-0 text-right">
            {modules.length > 0 ? (
              <code className="break-all font-mono text-[12px]" style={{ color: 'var(--text-primary)' }}>
                {modules.join(', ')}
              </code>
            ) : (
              <span className="font-mono text-[12px]" style={{ color: 'var(--text-muted)' }}>
                未获取
              </span>
            )}
          </div>
        </div>

        <div className="flex items-center justify-between gap-4 py-3">
          <span style={{ color: 'var(--text-secondary)' }}>WebUI 内嵌状态 (webui_embedded)</span>
          <span
            className="font-mono text-[12px]"
            style={{
              color: effectiveCapabilities
                ? effectiveCapabilities.webui_embedded
                  ? 'var(--status-success-text)'
                  : 'var(--text-primary)'
                : 'var(--text-muted)',
            }}
          >
            {effectiveCapabilities
              ? effectiveCapabilities.webui_embedded
                ? 'true · 单二进制内嵌 (-tags embedweb)'
                : 'false · 外部开发服务 (!embedweb)'
              : '未获取'}
          </span>
        </div>

        {packs.length > 0 && (
          <div className="flex items-start justify-between gap-4 py-3">
            <span className="shrink-0" style={{ color: 'var(--text-secondary)' }}>
              已注册后端 Packs
            </span>
            <code className="break-all text-right font-mono text-[12px]" style={{ color: 'var(--text-primary)' }}>
              {packs.join(', ')}
            </code>
          </div>
        )}

        <div className="flex items-center justify-between gap-4 py-3">
          <span style={{ color: 'var(--text-secondary)' }}>凭据落盘策略</span>
          <span className="font-mono text-[12px]" style={{ color: 'var(--text-muted)' }}>
            auth.json (0600 · 仅脱敏回显)
          </span>
        </div>
      </div>

      {state.checkedAt && (
        <div className="text-right font-mono text-[11.5px]" style={{ color: 'var(--text-faint)' }}>
          最近探测时间 {state.checkedAt}
        </div>
      )}
    </div>
  );
}

export function StorageSettingsTab({
  open,
  initialCapabilities,
  initialConnected,
  probeClient,
}: StorageSettingsTabProps) {
  const [state, setState] = useState<RuntimeProbeState>(createInitialRuntimeProbeState);
  const abortRef = useRef<AbortController | null>(null);

  const runProbe = useCallback(async () => {
    abortRef.current?.abort();
    const ac = new AbortController();
    abortRef.current = ac;

    setState((prev) => ({
      ...prev,
      loading: true,
      healthError: null,
      capabilitiesError: null,
    }));

    try {
      const next = await probeRuntime(probeClient, ac.signal);
      if (abortRef.current === ac) {
        setState(next);
      }
    } catch (err) {
      if (err instanceof Error && err.name === 'AbortError') {
        return;
      }
      if (abortRef.current === ac) {
        setState((prev) => ({ ...prev, loading: false }));
      }
    }
  }, [probeClient]);

  useEffect(() => {
    if (open) {
      void runProbe();
    }
    return () => {
      abortRef.current?.abort();
    };
  }, [open, runProbe]);

  return (
    <StorageSettingsView
      state={state}
      fallbackCapabilities={initialCapabilities}
      fallbackConnected={initialConnected}
      onRefresh={() => void runProbe()}
    />
  );
}
