import { buildQueryString, encodePathSegment, formatApiError, request, type ApiErrorMessageMap } from './transport';

export type UsageScope = 'session' | 'project' | 'global';
export type UsageWindow = 'today' | '7d' | 'all';

export interface TelemetryUsageBuckets {
  uncached_input_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  output_tokens: number;
  reasoning_tokens: number;
  has_cache_breakdown: boolean;
}

export interface TelemetryUsageBreakdown {
  calls: number;
  usage: TelemetryUsageBuckets;
  known_cost_usd: number;
  exact_cost_calls: number;
  estimated_cost_calls: number;
  unknown_cost_calls: number;
}

export interface TelemetryUsagePurposeRow extends TelemetryUsageBreakdown { purpose: string }
export interface TelemetryUsageModelRow extends TelemetryUsageBreakdown { provider: string; model: string }

export interface TelemetryStorageStats {
  detail_capture_enabled: boolean;
  total_calls: number;
  unique_chunks: number;
  unique_chunk_bytes: number;
  total_manifest_blocks: number;
  total_reused_blocks: number;
  total_logical_bytes: number;
  total_reused_bytes: number;
}

export interface TelemetryUsageResponse extends Omit<TelemetryUsageBreakdown, 'calls'> {
  scope: UsageScope;
  session_id?: string;
  project_id?: string;
  window: UsageWindow;
  total_calls: number;
  by_purpose: TelemetryUsagePurposeRow[];
  by_model: TelemetryUsageModelRow[];
  storage: TelemetryStorageStats;
}

export interface TelemetryUsageQuery { scope?: UsageScope; session_id?: string; project_id?: string; window?: UsageWindow }
export interface RedactionNote { location: string; status: 'redacted' | 'missing' | string; reason: string }
export interface ParamChange { from?: string; to?: string }

export interface RequestDiff {
  previous_call_id?: string;
  is_retry?: boolean;
  changed_model?: boolean;
  changed_wire_api?: boolean;
  params?: Record<string, string>;
  param_changes?: Record<string, ParamChange>;
  added_block_hashes?: string[];
  removed_block_hashes?: string[];
}

export interface WireCallRecord {
  id: string;
  capture_seq: number;
  session_id?: string;
  run_id?: string;
  step_no: number;
  purpose: string;
  attempt: number;
  provider?: string;
  wire_api?: string;
  model?: string;
  method: string;
  url: string;
  headers: Record<string, string[]> | null;
  redaction_notes?: RedactionNote[];
  body_format: string;
  body_sha256: string;
  body_bytes: number;
  estimated_input_tokens: number;
  token_source: string;
  dedup_reused_blocks: number;
  dedup_total_blocks: number;
  dedup_reused_bytes: number;
  manifest_version: number;
  request_diff: RequestDiff;
  metadata?: Record<string, string>;
  created_at: string;
}

export interface TelemetryCallsQuery { session_id?: string; run_id?: string; step_no?: number; purpose?: string; before_capture_seq?: number; limit?: number }
export interface TelemetryCallsResponse { detail_capture_enabled: boolean; items: WireCallRecord[]; has_more: boolean; next_before_capture_seq?: number }

export interface ManifestBlock {
  ordinal: number;
  layer: number;
  kind: string;
  field_path: string;
  label?: string;
  version: number;
  content_hash: string;
  byte_size: number;
  estimated_tokens: number;
  reused: boolean;
  token_source: string;
}

export interface ContextManifest {
  call_id: string;
  version: number;
  body_format: string;
  body_sha256: string;
  body_bytes: number;
  estimated_input_tokens: number;
  token_source: string;
  blocks: ManifestBlock[];
  request_diff: RequestDiff;
  redaction_notes?: RedactionNote[];
}

export interface TelemetryCallDetailResponse { call: WireCallRecord; manifest: ContextManifest }
export interface TelemetryRawChunkResponse { mode: 'chunk'; call_id: string; chunk_hash: string; content_type: string; byte_size: number; estimated_tokens: number; body_text: string }
export interface TelemetryRawRequestResponse { mode: 'request'; call_id: string; method: string; url: string; headers: Record<string, string[]> | null; body_format: string; body_sha256: string; body_bytes: number; body_text: string; redaction_notes?: RedactionNote[] }
export type TelemetryRawResponse = TelemetryRawChunkResponse | TelemetryRawRequestResponse;

const INSPECTOR_ERROR_MESSAGES: ApiErrorMessageMap = {
  invalid_input: '查询参数无效，请检查筛选条件',
  not_found: '当前后端未启用观测记录或该记录不存在',
  runtime_closed: 'Eri 后端已关闭，请稍后重试',
};

export const formatInspectorError = (error: unknown, fallback: string) => formatApiError(error, fallback, INSPECTOR_ERROR_MESSAGES);
export const getTelemetryUsage = (params: TelemetryUsageQuery = {}, signal?: AbortSignal) =>
  request<TelemetryUsageResponse>('GET', '/api/telemetry/usage' + buildQueryString(params, { omitEmpty: true }), undefined, signal);
export const listTelemetryCalls = (params: TelemetryCallsQuery = {}, signal?: AbortSignal) =>
  request<TelemetryCallsResponse>('GET', '/api/telemetry/calls' + buildQueryString(params, { omitEmpty: true }), undefined, signal);
export const getTelemetryCallDetail = (callId: string, signal?: AbortSignal) =>
  request<TelemetryCallDetailResponse>('GET', `/api/telemetry/calls/${encodePathSegment(callId)}`, undefined, signal);
export const getTelemetryCallRaw = (callId: string, options?: { chunk_hash?: string }, signal?: AbortSignal) =>
  request<TelemetryRawResponse>('GET', `/api/telemetry/calls/${encodePathSegment(callId)}/raw` + buildQueryString({ chunk_hash: options?.chunk_hash }, { omitEmpty: true }), undefined, signal);

export const inspectorApi = { getUsage: getTelemetryUsage, listCalls: listTelemetryCalls, getCallDetail: getTelemetryCallDetail, getCallRaw: getTelemetryCallRaw };
export type InspectorApi = typeof inspectorApi;
