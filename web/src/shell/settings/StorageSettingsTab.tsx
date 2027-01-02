import { Fragment, useCallback, useEffect, useRef, useState, type ReactNode } from 'react';
import * as Switch from '@radix-ui/react-switch';
import { ChevronRight, RefreshCw } from 'lucide-react';
import { isApiErrorStatus } from '../../api/client';
import {
  formatTelemetryError,
  telemetryApi,
  type TelemetryApi,
} from '../../api/telemetry';
import type { RuntimeCapabilities } from '../../api/types';
import {
  createInitialRuntimeProbeState,
  probeRuntime,
  type RuntimeProbeClient,
  type RuntimeProbeState,
} from './controller';

export interface TelemetryCaptureState {
  status: 'idle' | 'loading' | 'ready' | 'unavailable' | 'error';
  enabled: boolean;
  saving: boolean;
  error: string | null;
}

export interface StorageSettingsTabProps {
  open: boolean;
  initialCapabilities: RuntimeCapabilities | null;
  initialConnected: boolean;
  probeClient?: RuntimeProbeClient;
  telemetryClient?: TelemetryApi;
}

export interface StorageSettingsViewProps {
  state: RuntimeProbeState;
  fallbackCapabilities: RuntimeCapabilities | null;
  fallbackConnected: boolean;
  onRefresh: () => void;
  defaultDetailsOpen?: boolean;
  telemetry?: TelemetryCaptureState;
  onToggleTelemetry?: (enabled: boolean) => void;
  onRetryTelemetry?: () => void;
}

function renderSlashBreakPath(text: string): ReactNode {
  if (!text || !text.includes('/')) return text;
  const segments = text.split('/');
  return segments.map((seg, idx) =>
    idx < segments.length - 1 ? (
      <Fragment key={idx}>
        {seg}/{idx === 0 && seg === '' ? null : <wbr />}
      </Fragment>
    ) : (
      <Fragment key={idx}>{seg}</Fragment>
    )
  );
}

export function StorageSettingsView({
  state,
  fallbackCapabilities,
  fallbackConnected,
  onRefresh,
  defaultDetailsOpen = false,
  telemetry,
  onToggleTelemetry,
  onRetryTelemetry,
}: StorageSettingsViewProps) {
  const [detailsOpen, setDetailsOpen] = useState(defaultDetailsOpen);
  const [errorDetailOpen, setErrorDetailOpen] = useState(false);

  const effectiveCapabilities = state.checkedAt !== null ? state.capabilities : fallbackCapabilities;
  const isConnected = state.checkedAt !== null ? state.connected : fallbackConnected;
  const modules = effectiveCapabilities?.modules ?? [];
  const packs = effectiveCapabilities?.packs ?? [];
  const errors = [state.healthError, state.capabilitiesError].filter(
    (item): item is NonNullable<typeof item> => Boolean(item),
  );
  const errorDetails = errors
    .map((item) => item.detail)
    .filter((item): item is string => Boolean(item));

  return (
    <div className="space-y-4">
      <div className="flex items-start justify-between gap-3">
        <div>
          <h3 className="text-[14px] font-medium" style={{ color: 'var(--text-primary)' }}>
            常规与连接
          </h3>
          <p className="mt-1 text-[12.5px]" style={{ color: 'var(--text-muted)' }}>
            查看本地工作台连接状态、当前版本与数据目录。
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
          <span>{state.loading ? '检查中…' : '重新检查'}</span>
        </button>
      </div>

      {errors.length > 0 && (
        <div
          role="alert"
          className="space-y-1.5 rounded-md px-3 py-2 text-[12px]"
          style={{
            backgroundColor: 'var(--status-danger-bg)',
            border: '1px solid var(--status-danger-border)',
            color: 'var(--status-danger-text)',
          }}
        >
          <div>{errors[0].summary}</div>
          {errorDetails.length > 0 && (
            <div>
              <button
                type="button"
                onClick={() => setErrorDetailOpen((prev) => !prev)}
                aria-expanded={errorDetailOpen}
                className="text-[11.5px] opacity-85 hover:opacity-100"
              >
                {errorDetailOpen ? '收起详情' : '查看详情'}
              </button>
              {errorDetailOpen && (
                <pre
                  className="eri-disclosure-enter mt-1.5 whitespace-pre-wrap break-all rounded px-2 py-1.5 font-mono text-[11px]"
                  style={{
                    backgroundColor: 'var(--bg-canvas)',
                    color: 'var(--text-secondary)',
                    border: '1px solid var(--border-subtle)',
                  }}
                >
                  {errorDetails.join('\n')}
                </pre>
              )}
            </div>
          )}
        </div>
      )}

      <div
        className="divide-y text-[13px]"
        style={{
          borderTop: '1px solid var(--border-subtle)',
          borderBottom: '1px solid var(--border-subtle)',
        }}
      >
        <div className="flex items-center justify-between gap-4 py-3">
          <span style={{ color: 'var(--text-secondary)' }}>连接状态</span>
          <span className="inline-flex items-center gap-1.5 text-[12.5px]">
            <span
              className="h-1.5 w-1.5 rounded-full"
              style={{
                backgroundColor: isConnected ? 'var(--status-success)' : 'var(--text-faint)',
              }}
              aria-hidden="true"
            />
            <span
              style={{
                color: isConnected ? 'var(--status-success-text)' : 'var(--text-muted)',
              }}
            >
              {isConnected ? '已连接' : state.loading ? '正在检查…' : '未连接'}
            </span>
          </span>
        </div>

        <div className="flex items-center justify-between gap-4 py-3">
          <span style={{ color: 'var(--text-secondary)' }}>版本</span>
          <code className="font-mono text-[12px]" style={{ color: 'var(--text-primary)' }}>
            {effectiveCapabilities?.version ? `v${effectiveCapabilities.version}` : '未获取'}
          </code>
        </div>

        <div className="flex items-start justify-between gap-4 py-3">
          <span className="shrink-0" style={{ color: 'var(--text-secondary)' }}>
            数据目录
          </span>
          <code
            className="min-w-0 break-words text-right font-mono text-[12px]"
            style={{ color: state.health?.home_dir ? 'var(--text-primary)' : 'var(--text-muted)' }}
          >
            {state.health?.home_dir ? renderSlashBreakPath(state.health.home_dir) : '未获取'}
          </code>
        </div>

        {state.checkedAt && (
          <div className="flex items-center justify-between gap-4 py-3">
            <span style={{ color: 'var(--text-secondary)' }}>最近检查</span>
            <span
              className="tabular-nums font-mono text-[12px]"
              style={{ color: 'var(--text-muted)' }}
            >
              {state.checkedAt}
            </span>
          </div>
        )}

        {telemetry && telemetry.status !== 'idle' && (
          <div className="space-y-2 py-3" data-testid="telemetry-capture-setting">
            <div className="flex items-center justify-between gap-4">
              <div className="min-w-0">
                <div style={{ color: 'var(--text-secondary)' }}>详细发包采集</div>
                <p className="mt-0.5 text-[12px]" style={{ color: 'var(--text-muted)' }}>
                  记录模型调用的完整请求与响应快照；关闭后立即停止新采集，已存数据保留且不影响对话。
                </p>
              </div>
              {telemetry.status === 'unavailable' ? (
                <span className="shrink-0 text-[12px]" style={{ color: 'var(--text-muted)' }}>当前未启用</span>
              ) : telemetry.status === 'error' ? (
                <button
                  type="button"
                  onClick={onRetryTelemetry}
                  className="eri-pressable inline-flex h-7 shrink-0 items-center rounded-md px-2.5 text-[12px] hover:bg-[var(--bg-hover)]"
                  style={{ color: 'var(--text-secondary)', border: '1px solid var(--border-default)' }}
                >
                  重试
                </button>
              ) : (
                <Switch.Root
                  checked={telemetry.enabled}
                  disabled={telemetry.status === 'loading' || telemetry.saving}
                  onCheckedChange={(checked) => onToggleTelemetry?.(checked)}
                  aria-label="详细发包采集"
                  className="eri-switch-root relative inline-flex h-5 w-9 shrink-0 items-center rounded-full"
                  style={{
                    backgroundColor: telemetry.enabled ? 'var(--btn-primary-bg)' : 'var(--bg-subtle)',
                    border: telemetry.enabled ? '1px solid transparent' : '1px solid var(--border-default)',
                  }}
                >
                  <Switch.Thumb
                    className="eri-switch-thumb block h-3.5 w-3.5 rounded-full"
                    style={{
                      backgroundColor: telemetry.enabled ? 'var(--btn-primary-text)' : 'var(--text-muted)',
                      transform: telemetry.enabled ? 'translateX(17px)' : 'translateX(2px)',
                    }}
                  />
                </Switch.Root>
              )}
            </div>
            {telemetry.error && (
              <div
                role="alert"
                className="rounded-md px-2.5 py-1.5 text-[12px]"
                style={{
                  backgroundColor: 'var(--status-danger-bg)',
                  border: '1px solid var(--status-danger-border)',
                  color: 'var(--status-danger-text)',
                }}
              >
                {telemetry.error}
              </div>
            )}
          </div>
        )}
      </div>

      <div className="pt-1">
        <button
          type="button"
          onClick={() => setDetailsOpen((prev) => !prev)}
          aria-expanded={detailsOpen}
          className="eri-disclosure-trigger-muted inline-flex items-center gap-1 text-[12px]"
        >
          <ChevronRight
            size={13}
            className={detailsOpen ? 'eri-chevron rotate-90' : 'eri-chevron'}
          />
          <span>技术详情</span>
        </button>

        {detailsOpen && (
          <div
            className="eri-disclosure-enter mt-2.5 divide-y rounded-md px-3.5 text-[12px]"
            style={{
              backgroundColor: 'var(--bg-code)',
              border: '1px solid var(--border-subtle)',
            }}
          >
            <div className="flex items-start justify-between gap-4 py-2.5">
              <span className="shrink-0" style={{ color: 'var(--text-muted)' }}>
                已加载模块
              </span>
              {modules.length > 0 ? (
                <code
                  className="flex min-w-0 flex-wrap justify-end gap-x-1.5 gap-y-0.5 text-right font-mono text-[11.5px]"
                  style={{ color: 'var(--text-secondary)' }}
                >
                  {modules.map((mod, idx) => (
                    <span key={mod} className="max-w-full break-words">
                      {mod}
                      {idx < modules.length - 1 ? ',' : ''}
                    </span>
                  ))}
                </code>
              ) : (
                <code className="font-mono text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
                  未获取
                </code>
              )}
            </div>

            <div className="flex items-start justify-between gap-4 py-2.5">
              <span className="shrink-0" style={{ color: 'var(--text-muted)' }}>
                已启用扩展能力
              </span>
              {packs.length > 0 ? (
                <code
                  className="flex min-w-0 flex-wrap justify-end gap-x-1.5 gap-y-0.5 text-right font-mono text-[11.5px]"
                  style={{ color: 'var(--text-secondary)' }}
                >
                  {packs.map((pack, idx) => (
                    <span key={pack} className="max-w-full break-words">
                      {pack}
                      {idx < packs.length - 1 ? ',' : ''}
                    </span>
                  ))}
                </code>
              ) : (
                <code className="font-mono text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
                  无
                </code>
              )}
            </div>

            <div className="flex items-center justify-between gap-4 py-2.5">
              <span style={{ color: 'var(--text-muted)' }}>界面运行模式</span>
              <span className="font-mono text-[11.5px]" style={{ color: 'var(--text-secondary)' }}>
                {effectiveCapabilities
                  ? effectiveCapabilities.webui_embedded
                    ? '内嵌单二进制'
                    : '外部开发服务'
                  : '未获取'}
              </span>
            </div>

            <div className="flex items-center justify-between gap-4 py-2.5">
              <span style={{ color: 'var(--text-muted)' }}>凭据保护</span>
              <span className="text-[11.5px]" style={{ color: 'var(--text-secondary)' }}>
                仅本机 0600 权限存储，界面仅显示脱敏摘要
              </span>
            </div>
          </div>
        )}
      </div>
    </div>
  );
}

const INITIAL_TELEMETRY_STATE: TelemetryCaptureState = {
  status: 'idle',
  enabled: true,
  saving: false,
  error: null,
};

export function StorageSettingsTab({
  open,
  initialCapabilities,
  initialConnected,
  probeClient,
  telemetryClient = telemetryApi,
}: StorageSettingsTabProps) {
  const [state, setState] = useState<RuntimeProbeState>(createInitialRuntimeProbeState);
  const [telemetry, setTelemetry] = useState<TelemetryCaptureState>(INITIAL_TELEMETRY_STATE);
  const abortRef = useRef<AbortController | null>(null);
  const telemetryAbortRef = useRef<AbortController | null>(null);
  const patchAbortRef = useRef<AbortController | null>(null);
  const savingTelemetryRef = useRef(false);

  const loadTelemetry = useCallback(
    async (caps: RuntimeCapabilities | null) => {
      telemetryAbortRef.current?.abort();
      if (!caps) return;
      if (!caps.modules.includes('pkg/modules/telemetry')) {
        setTelemetry({ status: 'unavailable', enabled: false, saving: false, error: null });
        return;
      }
      const ac = new AbortController();
      telemetryAbortRef.current = ac;
      setTelemetry((prev) => ({ ...prev, status: prev.status === 'ready' ? 'ready' : 'loading', error: null }));
      try {
        const res = await telemetryClient.getSettings(ac.signal);
        if (telemetryAbortRef.current === ac) {
          setTelemetry({ status: 'ready', enabled: res.detail_capture_enabled, saving: false, error: null });
        }
      } catch (err) {
        if ((err instanceof Error && err.name === 'AbortError') || telemetryAbortRef.current !== ac) return;
        setTelemetry((prev) =>
          isApiErrorStatus(err, 404)
            ? { status: 'unavailable', enabled: false, saving: false, error: null }
            : { ...prev, status: 'error', saving: false, error: formatTelemetryError(err, '读取详细发包采集开关失败') }
        );
      }
    },
    [telemetryClient],
  );

  const runProbe = useCallback(async () => {
    abortRef.current?.abort();
    const ac = new AbortController();
    abortRef.current = ac;
    setState((prev) => ({ ...prev, loading: true, healthError: null, capabilitiesError: null }));
    try {
      const next = await probeRuntime(probeClient, ac.signal);
      if (abortRef.current === ac) {
        setState(next);
        void loadTelemetry(next.capabilities ?? initialCapabilities);
      }
    } catch (err) {
      if (err instanceof Error && err.name === 'AbortError') return;
      if (abortRef.current === ac) setState((prev) => ({ ...prev, loading: false }));
    }
  }, [probeClient, loadTelemetry, initialCapabilities]);

  const handleToggleTelemetry = useCallback(
    async (nextEnabled: boolean) => {
      if (savingTelemetryRef.current) return;
      savingTelemetryRef.current = true;
      patchAbortRef.current?.abort();
      const ac = new AbortController();
      patchAbortRef.current = ac;
      setTelemetry((prev) => ({ ...prev, saving: true, error: null }));
      try {
        const res = await telemetryClient.updateSettings({ detail_capture_enabled: nextEnabled }, ac.signal);
        if (patchAbortRef.current === ac) {
          setTelemetry({ status: 'ready', enabled: res.detail_capture_enabled, saving: false, error: null });
        }
      } catch (err) {
        if ((err instanceof Error && err.name === 'AbortError') || patchAbortRef.current !== ac) return;
        setTelemetry((prev) =>
          isApiErrorStatus(err, 404)
            ? { status: 'unavailable', enabled: false, saving: false, error: null }
            : { ...prev, saving: false, error: formatTelemetryError(err, '更新详细发包采集开关失败') }
        );
      } finally {
        if (patchAbortRef.current === ac) savingTelemetryRef.current = false;
      }
    },
    [telemetryClient],
  );

  useEffect(() => {
    if (open) {
      void runProbe();
    }
    return () => {
      abortRef.current?.abort();
      telemetryAbortRef.current?.abort();
      patchAbortRef.current?.abort();
      savingTelemetryRef.current = false;
    };
  }, [open, runProbe]);

  return (
    <StorageSettingsView
      state={state}
      fallbackCapabilities={initialCapabilities}
      fallbackConnected={initialConnected}
      onRefresh={() => void runProbe()}
      telemetry={telemetry}
      onToggleTelemetry={(next) => void handleToggleTelemetry(next)}
      onRetryTelemetry={() => {
        if (state.capabilities) {
          void loadTelemetry(state.capabilities);
        } else {
          void runProbe();
        }
      }}
    />
  );
}
