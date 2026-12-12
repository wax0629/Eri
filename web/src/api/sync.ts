import { captureSnapshot, latestSnapshot, type ApiClient } from './client';
import type { EriEvent } from './events';
import { reduceEvent, snapshotState, type EventSnapshot, type EventState } from './state';

export type { EriEvent, StreamEvent, ResyncPayload, Draft } from './events';
export { stepKey } from './events';
export type { EventSnapshot, EventState } from './state';

const eventTypes = [
  'session.updated', 'inbox.updated', 'run.started', 'run.step.started',
  'run.stream', 'message.appended', 'action.updated', 'run.finished', 'resync_required',
] as const satisfies readonly EriEvent['type'][];

export interface EventOptions<T extends EventSnapshot> {
  /** Read all resources through this scoped client. Return data without updating UI. */
  load: (api: ApiClient) => Promise<T>;
  /** Called once per complete snapshot, including after resync. */
  onSnapshot: (state: EventState, snapshot: T) => void;
  onChange: (state: EventState, event: EriEvent) => void;
  onError: (error: unknown) => void;
}

let stopCurrent: (() => void) | undefined;

/**
 * The Core Shell owns the page subscription. Return the cleanup from useEffect.
 * Replacing it cancels an in-flight snapshot and invalidates old callbacks.
 */
export function startEvents<T extends EventSnapshot>(options: EventOptions<T>): () => void {
  stopCurrent?.();
  let stopped = false;
  let source: EventSource | undefined;
  let controller: AbortController | undefined;
  let retry: ReturnType<typeof setTimeout> | undefined;
  let backoff = 1000;
  let interruptedSteps: ReadonlySet<string> | undefined;

  function disconnect() {
    const old = source;
    source = undefined;
    old?.close();
    controller?.abort();
    clearTimeout(retry);
  }

  function stop() {
    if (stopped) return;
    stopped = true;
    disconnect();
    if (stopCurrent === stop) stopCurrent = undefined;
  }

  function failed(error: unknown) {
    disconnect();
    if (stopped) return;
    retry = setTimeout(reload, backoff);
    backoff = Math.min(30000, backoff * 2);
    options.onError(error);
  }

  async function reload() {
    if (stopped) return;
    controller = new AbortController();
    const { signal } = controller;
    try {
      const { value, cursor } = await captureSnapshot(options.load, signal);
      if (signal.aborted) return;
      let state = snapshotState(cursor, value, interruptedSteps);
      const es = new EventSource(
        `/api/events?after_seq=${cursor.seq}&instance_id=${encodeURIComponent(cursor.instance_id)}`,
      );
      source = es;
      es.onopen = () => {
        if (source === es) backoff = 1000;
      };
      es.onerror = () => {
        // CONNECTING retains the browser's Last-Event-ID for a short disconnect.
        if (source === es && es.readyState === EventSource.CLOSED) {
          failed(new Error('Event stream closed'));
        }
      };
      for (const type of eventTypes) {
        es.addEventListener(type, message => {
          if (source !== es) return;
          let event: EriEvent;
          let next: EventState;
          try {
            event = JSON.parse((message as MessageEvent<string>).data);
            if (event.type !== type || !Number.isSafeInteger(event.seq)) {
              throw new Error('Invalid event envelope');
            }
            if (event.type !== 'resync_required' &&
                (event.instance_id !== cursor.instance_id ||
                 latestSnapshot()?.instance_id !== cursor.instance_id)) {
              throw new Error('Event instance changed');
            }
            next = reduceEvent(state, event);
          } catch (error) {
            failed(error);
            return;
          }
          if (next === state) return;
          state = next;
          if (event.type === 'resync_required') {
            interruptedSteps = state.interruptedSteps;
            disconnect();
            options.onChange(state, event);
            void reload();
          } else {
            options.onChange(state, event);
          }
        });
      }
      options.onSnapshot(state, value);
    } catch (error) {
      if (!signal.aborted) failed(error);
    }
  }

  stopCurrent = stop;
  void reload();
  return stop;
}
