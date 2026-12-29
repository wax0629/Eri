import { afterEach, describe, expect, it, vi } from 'vitest';
import { ApiError } from './transport';
import { formatInspectorError, getTelemetryCallDetail, getTelemetryCallRaw, getTelemetryUsage, inspectorApi, listTelemetryCalls } from './inspector';

const jsonResponse = (body: unknown, status = 200) =>
  Response.json(body, { status, headers: { 'X-Eri-Event-Instance': 'ins', 'X-Eri-Snapshot-Seq': '1' } });

afterEach(() => vi.unstubAllGlobals());

describe('inspector read-only telemetry api', () => {
  it('builds query strings, omits empty params, and encodes call IDs across all 4 endpoints', async () => {
    const requests: Array<[string, string]> = [];
    vi.stubGlobal('fetch', async (path: string, init?: RequestInit) => {
      requests.push([init?.method ?? 'GET', path]);
      return jsonResponse({ ok: true });
    });

    await getTelemetryUsage({ scope: 'session', session_id: 'ses_1', project_id: '', window: '7d' });
    await listTelemetryCalls({ session_id: 'ses_1', run_id: '', step_no: 2, purpose: 'main', before_capture_seq: 42, limit: 20 });
    await getTelemetryCallDetail('wcl/01');
    await getTelemetryCallRaw('wcl/01', { chunk_hash: 'a'.repeat(64) });
    await inspectorApi.getCallRaw('wcl/01');

    expect(requests).toEqual([
      ['GET', '/api/telemetry/usage?scope=session&session_id=ses_1&window=7d'],
      ['GET', '/api/telemetry/calls?session_id=ses_1&step_no=2&purpose=main&before_capture_seq=42&limit=20'],
      ['GET', '/api/telemetry/calls/wcl%2F01'],
      ['GET', `/api/telemetry/calls/wcl%2F01/raw?chunk_hash=${'a'.repeat(64)}`],
      ['GET', '/api/telemetry/calls/wcl%2F01/raw'],
    ]);
  });

  it('formats API errors and rejects invalid call IDs', async () => {
    expect(() => getTelemetryCallDetail('..')).toThrow(TypeError);
    vi.stubGlobal('fetch', vi.fn().mockResolvedValueOnce(jsonResponse({ error: { code: 'not_found', message: 'missing' } }, 404)));
    await expect(inspectorApi.getUsage({ scope: 'global', window: 'all' })).rejects.toMatchObject({ status: 404, code: 'not_found' });
    expect(formatInspectorError(new ApiError(404, 'not_found', 'missing'), '加载失败')).toContain('未启用观测记录');
    expect(formatInspectorError(new ApiError(503, 'runtime_closed', 'closed'), '加载失败')).toContain('Eri 后端已关闭');
  });
});
