// @vitest-environment happy-dom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError } from '../../api/client';
import type { TelemetryApi } from '../../api/telemetry';
import type { RuntimeCapabilities, RuntimeHealth } from '../../api/types';
import type { RuntimeProbeClient } from './controller';
import { StorageSettingsTab } from './StorageSettingsTab';

const HEALTH: RuntimeHealth = { status: 'ok', home_dir: '/tmp/eri-home' };
const CAPS_ON: RuntimeCapabilities = {
  version: '0.4.0', webui_embedded: false, modules: ['core', 'pkg/modules/telemetry'], packs: [],
};
const CAPS_OFF: RuntimeCapabilities = {
  version: '0.4.0', webui_embedded: false, modules: ['core'], packs: [],
};

const makeProbe = (caps: RuntimeCapabilities): RuntimeProbeClient => ({
  fetchHealthz: vi.fn(async () => HEALTH),
  fetchCapabilities: vi.fn(async () => caps),
});

const flush = () => act(async () => { await Promise.resolve(); await Promise.resolve(); });

describe('StorageSettingsTab telemetry capture toggle', () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(() => {
    (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
    container = document.createElement('div');
    document.body.appendChild(container);
    root = createRoot(container);
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
  });

  it('loads persisted state, blocks double-clicks while saving, and updates via PATCH', async () => {
    let resolvePatch!: (v: { detail_capture_enabled: boolean }) => void;
    const telemetryClient: TelemetryApi = {
      getSettings: vi.fn(async () => ({ detail_capture_enabled: true })),
      updateSettings: vi.fn(() => new Promise<{ detail_capture_enabled: boolean }>((r) => { resolvePatch = r; })),
    };

    await act(async () => {
      root.render(
        <StorageSettingsTab open initialCapabilities={CAPS_ON} initialConnected probeClient={makeProbe(CAPS_ON)} telemetryClient={telemetryClient} />
      );
    });
    await flush();

    const toggle = container.querySelector('button[role="switch"][aria-label="详细发包采集"]') as HTMLButtonElement;
    expect(toggle.getAttribute('aria-checked')).toBe('true');
    expect(telemetryClient.getSettings).toHaveBeenCalledTimes(1);

    await act(async () => { toggle.click(); toggle.click(); });
    expect(telemetryClient.updateSettings).toHaveBeenCalledTimes(1);
    expect(telemetryClient.updateSettings).toHaveBeenCalledWith({ detail_capture_enabled: false }, expect.any(AbortSignal));
    expect(toggle.disabled).toBe(true);

    await act(async () => { resolvePatch({ detail_capture_enabled: false }); await Promise.resolve(); });
    expect(toggle.disabled).toBe(false);
    expect(toggle.getAttribute('aria-checked')).toBe('false');
    expect(container.querySelector('[role="alert"]')).toBeNull();
  });

  it('preserves previous value and displays error alert on PATCH failure', async () => {
    const telemetryClient: TelemetryApi = {
      getSettings: vi.fn(async () => ({ detail_capture_enabled: true })),
      updateSettings: vi.fn(async () => { throw new ApiError(503, 'runtime_closed', 'closed'); }),
    };

    await act(async () => {
      root.render(
        <StorageSettingsTab open initialCapabilities={CAPS_ON} initialConnected probeClient={makeProbe(CAPS_ON)} telemetryClient={telemetryClient} />
      );
    });
    await flush();

    const toggle = container.querySelector('button[role="switch"][aria-label="详细发包采集"]') as HTMLButtonElement;
    await act(async () => toggle.click());
    await flush();

    expect(toggle.getAttribute('aria-checked')).toBe('true');
    expect(container.querySelector('[data-testid="telemetry-capture-setting"] [role="alert"]')?.textContent).toContain('Eri 后端已关闭');
  });

  it('degrades quietly without requesting API or alerting when telemetry module is absent or 404', async () => {
    const absentClient: TelemetryApi = {
      getSettings: vi.fn(async () => ({ detail_capture_enabled: true })),
      updateSettings: vi.fn(async () => ({ detail_capture_enabled: false })),
    };
    await act(async () => {
      root.render(
        <StorageSettingsTab open initialCapabilities={CAPS_OFF} initialConnected probeClient={makeProbe(CAPS_OFF)} telemetryClient={absentClient} />
      );
    });
    await flush();
    expect(absentClient.getSettings).not.toHaveBeenCalled();
    expect(container.textContent).toContain('当前未启用');
    expect(container.querySelector('[role="alert"]')).toBeNull();

    const missingClient: TelemetryApi = {
      getSettings: vi.fn(async () => { throw new ApiError(404, 'not_found', 'not mounted'); }),
      updateSettings: vi.fn(async () => ({ detail_capture_enabled: false })),
    };
    await act(async () => {
      root.render(
        <StorageSettingsTab open initialCapabilities={CAPS_ON} initialConnected probeClient={makeProbe(CAPS_ON)} telemetryClient={missingClient} />
      );
    });
    await flush();
    expect(container.textContent).toContain('当前未启用');
    expect(container.querySelector('[role="alert"]')).toBeNull();
  });

  it('recovers telemetry toggle when clicking Retry after an initial probe + fetch outage', async () => {
    const probeClient: RuntimeProbeClient = {
      fetchHealthz: vi.fn().mockRejectedValueOnce(new TypeError('offline')).mockResolvedValueOnce(HEALTH),
      fetchCapabilities: vi.fn().mockRejectedValueOnce(new TypeError('offline')).mockResolvedValueOnce(CAPS_ON),
    };
    const telemetryClient: TelemetryApi = {
      getSettings: vi
        .fn()
        .mockRejectedValueOnce(new TypeError('offline'))
        .mockResolvedValueOnce({ detail_capture_enabled: false }),
      updateSettings: vi.fn(async () => ({ detail_capture_enabled: true })),
    };

    await act(async () => {
      root.render(
        <StorageSettingsTab open initialCapabilities={CAPS_ON} initialConnected probeClient={probeClient} telemetryClient={telemetryClient} />
      );
    });
    await flush();

    const retryBtn = [...container.querySelectorAll('[data-testid="telemetry-capture-setting"] button')].find(
      (btn) => btn.textContent?.includes('重试')
    ) as HTMLButtonElement | undefined;
    expect(retryBtn).toBeDefined();

    await act(async () => retryBtn!.click());
    await flush();

    const toggle = container.querySelector('button[role="switch"][aria-label="详细发包采集"]') as HTMLButtonElement | null;
    expect(toggle?.getAttribute('aria-checked')).toBe('false');
    expect(container.querySelector('[data-testid="telemetry-capture-setting"] [role="alert"]')).toBeNull();
  });
});
