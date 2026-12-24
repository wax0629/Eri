import {
  formatApiError,
  request,
  type ApiErrorMessageMap,
} from './transport';
import type { TelemetrySettings } from './types';

export type { TelemetrySettings };

const TELEMETRY_ERROR_MESSAGES: ApiErrorMessageMap = {
  invalid_input: '发包采集开关参数无效，请重试',
  not_found: '当前后端未启用详细发包采集模块',
  runtime_closed: 'Eri 后端已关闭，请稍后重试',
};

export function formatTelemetryError(error: unknown, fallback: string): string {
  return formatApiError(error, fallback, TELEMETRY_ERROR_MESSAGES);
}

export function getTelemetrySettings(signal?: AbortSignal): Promise<TelemetrySettings> {
  return request<TelemetrySettings>('GET', '/api/telemetry/settings', undefined, signal);
}

export function updateTelemetrySettings(
  input: TelemetrySettings,
  signal?: AbortSignal,
): Promise<TelemetrySettings> {
  return request<TelemetrySettings>(
    'PATCH',
    '/api/telemetry/settings',
    { detail_capture_enabled: Boolean(input.detail_capture_enabled) },
    signal,
  );
}

export const telemetryApi = {
  getSettings: getTelemetrySettings,
  updateSettings: updateTelemetrySettings,
};

export type TelemetryApi = typeof telemetryApi;
