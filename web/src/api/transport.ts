import type { Cursor, Page, PageQuery } from './types';
import { ApiError, StaleSnapshotError } from './errors';

export {
  ApiError,
  formatApiError,
  getApiErrorCode,
  isApiError,
  isApiErrorCode,
  isApiErrorStatus,
  StaleSnapshotError,
  type ApiErrorCode,
  type ApiErrorMessageMap,
  type ApiErrorMessageResolver,
} from './errors';

// Request order disambiguates a late first sighting of an old instance.
// Remember retired IDs too, including responses from overlapping requests.
let issued = 0;
let latestOrder = 0;
let latest: Cursor | undefined;
const retired = new Set<string>();

export function latestSnapshot(): Cursor | undefined {
  return latest;
}

export function encodePathSegment(id: string): string {
  if (!id || id === '.' || id === '..') {
    throw new TypeError('Invalid path segment');
  }
  return encodeURIComponent(id);
}

export function buildQueryString(
  params: object = {},
  options?: { omitEmpty?: boolean },
): string {
  const search = new URLSearchParams();
  const omitEmpty = Boolean(options?.omitEmpty);
  for (const [key, value] of Object.entries(params)) {
    if (value === undefined || value === null) continue;
    if (omitEmpty && value === '') continue;
    search.set(key, String(value));
  }
  return search.size ? '?' + search.toString() : '';
}

function sample(headers: Headers, order: number): Cursor | undefined {
  const instance_id = headers.get('X-Eri-Event-Instance');
  const raw = headers.get('X-Eri-Snapshot-Seq');
  if (!instance_id || /[\s:]/.test(instance_id) || !raw || !/^\d+$/.test(raw)) return;
  const seq = Number(raw);
  if (!Number.isSafeInteger(seq)) return;
  const cursor = { instance_id, seq };
  if (latest?.instance_id !== instance_id) {
    // Keep the response identity for the caller without reviving an old watermark.
    if (order < latestOrder || retired.has(instance_id)) return cursor;
    if (latest) retired.add(latest.instance_id);
    latest = cursor;
  } else if (seq > latest.seq) {
    latest = cursor;
  }
  latestOrder = Math.max(latestOrder, order);
  return cursor;
}

export type Method = 'GET' | 'PUT' | 'POST' | 'PATCH' | 'DELETE';

export async function request<T>(
  method: Method,
  path: string,
  body?: unknown,
  signal?: AbortSignal,
  observe?: (cursor: Cursor) => void,
): Promise<T> {
  if (observe && method !== 'GET') throw new TypeError('Snapshot loads are read-only');
  const order = ++issued;
  const headers = new Headers({ Accept: 'application/json' });
  if (method !== 'GET') headers.set('Content-Type', 'application/json');
  const response = await fetch(path, {
    method,
    headers,
    signal,
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  signal?.throwIfAborted();
  const isApi = path.startsWith('/api/');
  const cursor = isApi ? sample(response.headers, order) : undefined;
  if (!response.ok) {
    const envelope = await response.json().catch(() => null);
    const error = envelope?.error;
    throw new ApiError(
      response.status,
      error?.code ?? 'http_error',
      error?.message ?? `HTTP ${response.status}`,
      error?.details,
    );
  }
  const result = response.status === 204 ? undefined : await response.json();
  signal?.throwIfAborted();
  // A completed mutation remains acknowledged even if another request observed a
  // restart while headers or JSON were in flight. Only reads can be stale snapshots.
  if (method === 'GET' && cursor && latest?.instance_id !== cursor.instance_id) {
    throw new StaleSnapshotError();
  }
  if (observe && isApi) {
    if (!cursor) throw new Error('Missing or invalid snapshot cursor');
    observe(cursor);
  }
  return result as T;
}

/** A restarted page replaces the previous items instead of extending them. */
export async function pageWithFallback<T, Q extends PageQuery>(
  load: (query: Q) => Promise<Page<T>>,
  query: Q,
): Promise<Page<T> & { restarted: boolean }> {
  try {
    return { ...(await load(query)), restarted: false };
  } catch (error) {
    if (
      !query.marker ||
      !(error instanceof ApiError) ||
      error.status !== 400 ||
      error.code !== 'invalid_input' ||
      error.details?.field !== 'marker'
    ) {
      throw error;
    }
    return { ...(await load({ ...query, marker: undefined })), restarted: true };
  }
}
