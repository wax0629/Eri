import { afterEach, expect, it, vi } from 'vitest';
import { ApiError } from './client';
import { formatTelemetryError, getTelemetrySettings, telemetryApi, updateTelemetrySettings } from './telemetry';

const jsonResponse = (body: unknown, status = 200) =>
  Response.json(body, { status, headers: { 'X-Eri-Event-Instance': 'tel', 'X-Eri-Snapshot-Seq': '1' } });

afterEach(() => vi.unstubAllGlobals());

it('fetches and patches telemetry settings with strict payload', async () => {
  const calls: Array<[string, string, unknown]> = [];
  vi.stubGlobal('fetch', async (path: string, init: RequestInit) => {
    const method = init.method ?? 'GET';
    const body = init.body ? JSON.parse(String(init.body)) : undefined;
    calls.push([method, path, body]);
    return jsonResponse({ detail_capture_enabled: method === 'GET' ? true : body.detail_capture_enabled });
  });

  expect(await getTelemetrySettings()).toEqual({ detail_capture_enabled: true });
  expect(
    await updateTelemetrySettings({ detail_capture_enabled: false, extra: 'ignored' } as unknown as { detail_capture_enabled: boolean })
  ).toEqual({ detail_capture_enabled: false });
  expect(calls).toEqual([
    ['GET', '/api/telemetry/settings', undefined],
    ['PATCH', '/api/telemetry/settings', { detail_capture_enabled: false }],
  ]);
});

it('surfaces 404 and formats telemetry errors cleanly', async () => {
  vi.stubGlobal('fetch', vi.fn().mockResolvedValueOnce(jsonResponse({ error: { code: 'not_found', message: 'not mounted' } }, 404)));
  await expect(telemetryApi.getSettings()).rejects.toMatchObject({ status: 404, code: 'not_found' });
  expect(formatTelemetryError(new ApiError(404, 'not_found', 'missing'), '失败')).toContain('未启用详细发包采集模块');
  expect(formatTelemetryError(new ApiError(503, 'runtime_closed', 'closed'), '失败')).toContain('Eri 后端已关闭');
});
