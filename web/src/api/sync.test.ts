import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { latestSnapshot, type SnapshotClient } from './client';
import { startEvents, stepKey, type EventState, type EriEvent } from './sync';

class FakeSource extends EventTarget {
  static CLOSED = 2;
  static all: FakeSource[] = [];
  readyState = 1;
  onerror?: () => void;
  close = vi.fn(() => { this.readyState = FakeSource.CLOSED; });

  constructor(readonly url: string) {
    super();
    FakeSource.all.push(this);
  }

  emit(type: EriEvent['type'], seq: number, fields: object = {}) {
    const instance_id = new URL(this.url, 'http://localhost').searchParams.get('instance_id');
    const event = { instance_id, type, seq, timestamp, ...step, ...fields };
    this.dispatchEvent(new MessageEvent(type, { data: JSON.stringify(event) }));
  }

  text(seq: number, delta: string) {
    this.emit('run.stream', seq, { stream: { type: 'text_delta', delta } });
  }
}

const timestamp = '2026-12-10T14:00:00Z';
const step = { session_id: 's', run_id: 'r', step_no: 1 };
const key = stepKey(step);
const cost = { status: 'unknown', cost_usd: null };
const message = {
  ...step, message_id: 'm', seq: 8, role: 'assistant',
  content: [{ type: 'text', text: 'persisted' }], cost,
};
const usage = {
  uncached_input_tokens: 1, cache_read_tokens: 2, cache_write_tokens: 3,
  output_tokens: 4, reasoning_tokens: 5, has_cache_breakdown: false,
};

function page(instance: string, seq: number, items: unknown[] = []) {
  return Response.json({ items, has_more: false, next_marker: '' }, {
    headers: { 'X-Eri-Event-Instance': instance, 'X-Eri-Snapshot-Seq': String(seq) },
  });
}

let stop: () => void;
let state: EventState;
const onError = vi.fn();
const onSnapshot = vi.fn((value: EventState) => { state = value; });
const onChange = vi.fn((value: EventState) => { state = value; });
const options = {
  load: async (api: SnapshotClient) => ({ messages: (await api.listMessages('s')).items }),
  onSnapshot, onChange, onError,
};

beforeEach(() => {
  FakeSource.all = [];
  vi.stubGlobal('EventSource', FakeSource);
  vi.clearAllMocks();
});

afterEach(() => {
  stop?.();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

async function connected(index = 0) {
  await vi.waitFor(() => expect(onSnapshot).toHaveBeenCalledTimes(index + 1), { interval: 5 });
  return FakeSource.all[index];
}

it('starts at the earliest pre-handler sample and lets native reconnect replay without duplicate tokens', async () => {
  const fetch = vi.fn().mockResolvedValueOnce(page('a/b', 2)).mockResolvedValueOnce(page('a/b', 9));
  vi.stubGlobal('fetch', fetch);
  stop = startEvents({ ...options, load: async api => ({
    sessions: (await api.listSessions()).items,
    messages: (await api.listMessages('s')).items,
  }) });
  const es = await connected();
  expect(es.url).toBe('/api/events?after_seq=2&instance_id=a%2Fb');
  expect(latestSnapshot()?.seq).toBe(9);
  es.emit('run.step.started', 3, { data: step });
  es.text(4, 'ha');
  const previous = state;
  es.readyState = 0;
  es.onerror?.();
  expect(es.close).not.toHaveBeenCalled();
  es.text(4, 'ha');
  es.text(2, 'late');
  es.text(5, 'ha');
  expect(state.drafts.get(key)?.content[0].text).toBe('haha');
  expect(previous.drafts.get(key)?.content[0].text).toBe('ha');
  expect(FakeSource.all).toHaveLength(1);
  expect(onChange).toHaveBeenCalledTimes(3);
  expect(fetch).toHaveBeenCalledTimes(2);
  expect(onError).not.toHaveBeenCalled();
});

it('folds parallel tool deltas, thinking and cumulative usage, replacing only the assistant draft once', async () => {
  vi.stubGlobal('fetch', vi.fn().mockResolvedValueOnce(page('stream', 0)));
  stop = startEvents(options);
  const es = await connected();
  es.emit('run.step.started', 1, { data: step });
  const streams = [
    { type: 'thinking_delta', delta: 'th' }, { type: 'thinking_delta', delta: 'ink' },
    { type: 'thinking_signature', signature: 'sig' },
    { type: 'redacted_thinking', redacted_data: 'hidden' },
    { type: 'tool_use_start', tool_use_id: 't', tool_name: 'read' },
    { type: 'tool_use_delta', delta: '{"x":' },
    { type: 'tool_use_start', tool_use_id: 'u', tool_name: 'list' },
    { type: 'tool_use_delta', tool_use_id: 't', delta: '1}' },
    { type: 'tool_use_end', tool_use_id: 't', tool_input: { x: 1 } },
    { type: 'tool_use_end', tool_input: {} },
    { type: 'text_delta', delta: 'answer' },
    { type: 'usage', usage: { ...usage, output_tokens: 1 } },
    { type: 'done', usage, stop_reason: 'toolUse' },
  ];
  streams.forEach((stream, i) => es.emit('run.stream', i + 2, { stream }));
  expect(state.drafts.get(key)).toMatchObject({
    usage, stop_reason: 'toolUse',
    content: [
      { type: 'thinking', text: 'think', signature: 'sig' },
      { type: 'redacted_thinking', redacted_data: 'hidden' },
      { tool_use_id: 't', arguments_delta: '{"x":1}', ended: true, tool_input: { x: 1 } },
      { tool_use_id: 'u', ended: true, tool_input: {} },
      { type: 'text', text: 'answer' },
    ],
  });
  es.emit('message.appended', 15, { data: { ...message, message_id: 'user', role: 'user', seq: 7 } });
  expect(state.drafts.size).toBe(1);
  es.emit('message.appended', 16, { data: message });
  expect(state.drafts.size).toBe(0);
  expect(state.messages.get('m')).toMatchObject({ cost, content: message.content, usage: null });
  es.emit('message.appended', 17, { data: message });
  es.emit('message.appended', 18, { data: { ...message, message_id: 'another' } });
  es.text(19, 'late');
  es.emit('message.appended', 20, { data: { ...message, message_id: 'tool', role: 'tool_result', seq: 9 } });
  expect([...state.messages.keys()]).toEqual(['user', 'm', 'tool']);
  expect(state.drafts.size).toBe(0);
  expect(state.cursor.seq).toBe(20);
  expect(onError).not.toHaveBeenCalled();
});

it('does not regress versioned sessions, terminal actions, claims or runs during snapshot overlap', async () => {
  vi.stubGlobal('fetch', vi.fn().mockResolvedValueOnce(page('entities', 0)));
  stop = startEvents(options);
  const es = await connected();
  const session = { session_id: 's', version: 2, action: 'paused', paused: true };
  es.emit('session.updated', 1, { data: session });
  es.emit('session.updated', 2, { data: { ...session, version: 1, paused: false } });
  const inbox = { session_id: 's', event_id: 'e', status: 'pending' };
  es.emit('inbox.updated', 3, { data: inbox });
  es.emit('inbox.updated', 4, { data: { ...inbox, status: 'claimed' } });
  es.emit('inbox.updated', 5, { data: inbox });
  const run = { run_id: 'r', session_id: 's', status: 'running', current_step: 0, epoch: 1 };
  es.emit('run.started', 6, { data: run });
  es.emit('run.step.started', 7, { data: step });
  const other = { ...step, run_id: 'other', session_id: 'other' };
  es.emit('run.step.started', 8, { ...other, data: other });
  es.text(9, 'partial');
  es.emit('run.stream', 10, { run_id: 'other', session_id: 'other', stream: { type: 'error', error: 'oops' } });
  es.emit('action.updated', 11, { data: { action_id: 'a', state: 'UNKNOWN' } });
  es.emit('action.updated', 12, { data: { action_id: 'a', state: 'running' } });
  es.emit('run.finished', 13, { data: { ...run, status: 'aborted' } });
  es.emit('run.started', 14, { data: run });
  es.text(15, 'late');
  expect(state.sessions.get('s')?.paused).toBe(true);
  expect(state.inbox.get('e')?.status).toBe('claimed');
  expect(state.actions.get('a')?.state).toBe('UNKNOWN');
  expect(state.runs.get('r')?.status).toBe('aborted');
  expect([...state.drafts.values()]).toMatchObject([{ run_id: 'other', error: 'oops' }]);
  es.emit('action.updated', 16, { data: { action_id: 'a', state: 'ACCEPTED' } });
  expect(state.actions.get('a')?.state).toBe('ACCEPTED');
  es.emit('session.updated', 17, { data: { action: 'deleted', session_id: 's' } });
  expect(state.actions.size + state.sessions.size + state.inbox.size).toBe(0);
  expect(state.inboxCoverage).toBe('unknown');
  expect(state.drafts.size).toBe(1);
});

it.each(['cursor_evicted', 'slow_consumer', 'server_restarted'])(
  'closes before HTTP reload for %s, drops partial text and replaces from durable history',
  async reason => {
    const instance = 'before-' + reason;
    const current = reason === 'server_restarted' ? 'after' : instance;
    const fetch = vi.fn().mockResolvedValueOnce(page(instance, 42))
      .mockImplementationOnce(() => {
        expect(es.close).toHaveBeenCalledTimes(1);
        return page(current, 70, [{ ...message, id: 'm', metadata: {}, usage: null, created_at: timestamp }]);
      });
    vi.stubGlobal('fetch', fetch);
    stop = startEvents(options);
    const es = await connected();
    es.emit('run.step.started', 43, { data: step });
    es.text(44, 'partial');
    expect(state.drafts.size).toBe(1);
    es.emit('resync_required', 0, { instance_id: current, resync: { reason, latest_seq: 65 } });
    expect(es.close).toHaveBeenCalledTimes(1);
    expect(state.drafts.size).toBe(0);
    es.text(45, 'stale');
    const next = await connected(1);
    expect(next.url).toBe('/api/events?after_seq=70&instance_id=' + current);
    expect(state.messages.get('m')?.metadata).toEqual({});
    next.text(71, 'overlap');
    next.emit('message.appended', 72, { data: message });
    expect(state.messages.size).toBe(1);
    expect(state.drafts.size).toBe(0);
    expect(onError).not.toHaveBeenCalled();
  },
);

it('waits for a durable message instead of showing only a suffix after resync (#89)', async () => {
  const run = { id: 'r', session_id: 's', current_step: 0, status: 'running' };
  vi.stubGlobal('fetch', vi.fn()
    .mockResolvedValueOnce(page('gap', 0, [run]))
    .mockResolvedValueOnce(page('gap', 6, [run])));
  stop = startEvents({ ...options, load: async api => ({ runs: (await api.listRuns('s')).items }) });
  const es = await connected();
  es.emit('run.step.started', 1, { data: step });
  es.text(2, 'start');
  es.emit('resync_required', 0, { resync: { reason: 'slow_consumer' } });
  const next = await connected(1);
  next.text(7, 'tail');
  expect(state.drafts.size).toBe(0);
  expect(state.runs.get('r')?.status).toBe('running');
  next.emit('message.appended', 8, { data: message });
  expect(state.messages.get('m')?.content).toEqual(message.content);
  next.emit('run.step.started', 9, { step_no: 2, data: { ...step, step_no: 2 } });
  next.emit('run.stream', 10, { step_no: 2, stream: { type: 'text_delta', delta: 'next' } });
  expect(state.drafts.get(stepKey({ ...step, step_no: 2 }))?.content[0].text).toBe('next');
});

it('replaces the page owner and cancels late snapshots, stale cleanups and pending retries', async () => {
  vi.useFakeTimers();
  let release!: (res: Response) => void;
  const fetch = vi.fn().mockReturnValueOnce(new Promise<Response>(r => { release = r; }))
    .mockResolvedValueOnce(page('owner', 1)).mockRejectedValueOnce(new Error('offline'))
    .mockResolvedValueOnce(page('owner', 4));
  vi.stubGlobal('fetch', fetch);
  const old = startEvents(options);
  stop = startEvents(options);
  old();
  release(page('stale', 500));
  const es = await connected();
  expect(fetch.mock.calls[0][1].signal.aborted).toBe(true);
  expect(FakeSource.all).toHaveLength(1);
  es.emit('resync_required', 0, { resync: { reason: 'slow_consumer' } });
  await vi.advanceTimersByTimeAsync(1000);
  expect(onError).toHaveBeenCalledTimes(1);
  const recovered = await connected(1);
  expect(recovered.url).toContain('after_seq=4');
  recovered.readyState = FakeSource.CLOSED;
  recovered.onerror?.();
  stop();
  await vi.advanceTimersByTimeAsync(30000);
  expect(fetch).toHaveBeenCalledTimes(4);
  expect(recovered.close).toHaveBeenCalledTimes(1);
});

it.each(['initial', 'resync', 'closed'])('never opens an unseen step from a suffix on %s load', async mode => {
  vi.useFakeTimers();
  const instance = 'mid-step-' + mode;
  vi.stubGlobal('fetch', vi.fn().mockResolvedValueOnce(page(instance, 8))
    .mockResolvedValueOnce(page(instance, 20)));
  stop = startEvents(options);
  let es = await connected();
  if (mode === 'resync') {
    es.emit('resync_required', 0, { resync: { reason: 'cursor_evicted' } });
    es = await connected(1);
  } else if (mode === 'closed') {
    es.readyState = FakeSource.CLOSED;
    es.onerror?.();
    await vi.advanceTimersByTimeAsync(1000);
    es = await connected(1);
  }
  es.emit('run.stream', 21, { step_no: 2, stream: { type: 'text_delta', delta: 'tail' } });
  expect(state.cursor.seq).toBe(21);
  expect(state.drafts.size).toBe(0);
  es.emit('message.appended', 22, { step_no: 2, data: { ...message, step_no: 2 } });
  expect(state.messages.get('m')?.content).toEqual(message.content);
});

it('distinguishes an unknown inbox from the subset of events known by ID', async () => {
  vi.stubGlobal('fetch', vi.fn().mockResolvedValueOnce(page('inbox-subset', 1)));
  stop = startEvents(options);
  const es = await connected();
  expect(state.inboxCoverage).toBe('unknown');
  es.emit('inbox.updated', 2, { data: { session_id: 's', event_id: 'e', status: 'pending' } });
  expect(state.inboxCoverage).toBe('known_ids');
  expect(state.inbox.get('e')?.status).toBe('pending');
});
