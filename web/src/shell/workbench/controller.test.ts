import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { EriEvent } from '../../api/sync';
import type * as DTO from '../../api/types';
import { buildDialogueMessages, type DialogueMessageCache } from './adapters';
import { WorkbenchController } from './controller';

class FakeEventSource extends EventTarget {
  static CLOSED = 2;
  static instances: FakeEventSource[] = [];
  readyState = 1;
  onopen?: () => void;
  onerror?: () => void;
  close = vi.fn(() => {
    this.readyState = FakeEventSource.CLOSED;
  });

  constructor(readonly url: string) {
    super();
    FakeEventSource.instances.push(this);
  }

  emit(type: EriEvent['type'], seq: number, fields: Record<string, unknown> = {}) {
    const parsed = new URL(this.url, 'http://localhost');
    const instance_id =
      (fields.instance_id as string | undefined) ?? parsed.searchParams.get('instance_id') ?? 'eb_1';
    const event = {
      instance_id,
      type,
      seq,
      timestamp: '2026-12-13T10:00:00Z',
      ...fields,
    };
    this.dispatchEvent(new MessageEvent(type, { data: JSON.stringify(event) }));
  }
}

let instanceCounter = 0;
let defaultInstance = 'eb_inst_1';

function jsonRes(body: unknown, opts: { status?: number; instance?: string; seq?: number } = {}) {
  const { status = 200, instance = defaultInstance, seq = 1 } = opts;
  if (status === 204) {
    return new Response(null, {
      status: 204,
      headers: {
        'X-Eri-Event-Instance': instance,
        'X-Eri-Snapshot-Seq': String(seq),
      },
    });
  }
  return Response.json(body, {
    status,
    headers: {
      'X-Eri-Event-Instance': instance,
      'X-Eri-Snapshot-Seq': String(seq),
    },
  });
}

function pageBody<T>(items: T[]): DTO.Page<T> {
  return { items, next_marker: '', has_more: false };
}

const CAPS: DTO.RuntimeCapabilities = {
  version: '0.1.0',
  webui_embedded: false,
  modules: ['core'],
  packs: [],
};

const MODELS: DTO.GroupedModels = {
  favorites: [
    {
      ref: 'anthropic/claude-sonnet-4-5',
      provider_id: 'anthropic',
      spec: {
        provider: 'anthropic',
        model: 'claude-sonnet-4-5',
        display_name: 'Claude Sonnet 4.5',
        wire_api: 'anthropic-messages',
        context_window: 200000,
      },
    },
  ],
  providers: [
    {
      provider_id: 'openai',
      provider_name: 'OpenAI',
      models: [
        {
          ref: 'openai/gpt-5',
          provider_id: 'openai',
          spec: {
            provider: 'openai',
            model: 'gpt-5',
            display_name: 'GPT-5',
            wire_api: 'openai-responses',
            context_window: 400000,
          },
        },
      ],
    },
  ],
};

function makeSession(overrides: Partial<DTO.Session> = {}): DTO.Session {
  return {
    id: 'ses_1',
    project_id: 'prj_1',
    parent_session_id: '',
    forked_up_to_seq: 0,
    title: '默认会话',
    active_model: 'anthropic/claude-sonnet-4-5',
    thinking_level: '',
    paused: false,
    archived_at: null,
    version: 1,
    metadata: {},
    created_at: '2026-12-13T09:00:00Z',
    updated_at: '2026-12-13T09:00:00Z',
    ...overrides,
  };
}

function makeProject(overrides: Partial<DTO.Project> = {}): DTO.Project {
  return {
    id: 'prj_1',
    name: 'Eri Core',
    repo_ref: 'wax0629/Eri',
    metadata: {},
    created_at: '2026-12-13T08:00:00Z',
    updated_at: '2026-12-13T08:00:00Z',
    ...overrides,
  };
}

function parseBody(init?: RequestInit): Record<string, unknown> {
  if (!init?.body || typeof init.body !== 'string') return {};
  return JSON.parse(init.body) as Record<string, unknown>;
}

describe('WorkbenchController live integration', () => {
  let stop: (() => void) | undefined;

  beforeEach(() => {
    defaultInstance = `eb_inst_${++instanceCounter}`;
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);
  });

  afterEach(() => {
    stop?.();
    stop = undefined;
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  async function waitForSSE(index = 0): Promise<FakeEventSource> {
    await vi.waitFor(() => expect(FakeEventSource.instances.length).toBeGreaterThan(index), {
      interval: 5,
    });
    return FakeEventSource.instances[index];
  }

  it('runs create session -> sendMessage -> streaming thinking/text/tools -> idempotent message.appended convergence', async () => {
    const seq = 10;
    const createdSession = makeSession({ id: 'ses_new', project_id: '', title: '首次对话' });
    const sentBodies: Record<string, unknown>[] = [];

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? 'GET';
      if (url === '/api/capabilities') return jsonRes(CAPS, { seq });
      if (url === '/api/models') return jsonRes(MODELS, { seq });
      if (url.startsWith('/api/projects')) return jsonRes(pageBody([]), { seq });
      if (method === 'GET' && url.startsWith('/api/sessions')) return jsonRes(pageBody([]), { seq });
      if (method === 'POST' && url === '/api/sessions') {
        return jsonRes(createdSession, { status: 201, seq: 11 });
      }
      if (method === 'POST' && url === '/api/sessions/ses_new/messages') {
        sentBodies.push(parseBody(init));
        return jsonRes(
          {
            event_id: 'evt_msg_1',
            idempotency_key: String(sentBodies[0].idempotency_key ?? ''),
            session_id: 'ses_new',
            run_id: '',
            status: 'pending',
            deduplicated: false,
          } satisfies DTO.SendMessageResponse,
          { status: 202, seq: 12 }
        );
      }
      throw new Error(`Unexpected request: ${method} ${url}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    const controller = new WorkbenchController();
    stop = controller.start();
    const es = await waitForSSE(0);

    // Initially no sessions -> safe non-empty draft activeSession with id: ''
    expect(controller.getSnapshot().activeSessionId).toBe('');
    expect(controller.getSnapshot().activeSession.id).toBe('');
    expect(controller.getSnapshot().models).toHaveLength(2);
    expect(es.url).toBe(`/api/events?after_seq=${seq}&instance_id=${defaultInstance}`);

    // Sending first message auto-creates a session and sends with client idempotency_key
    const ok = await controller.sendUserMessage('你好，检查一下架构');
    expect(ok).toBe(true);
    expect(controller.getSnapshot().activeSessionId).toBe('ses_new');
    expect(typeof sentBodies[0].idempotency_key).toBe('string');
    expect((sentBodies[0].idempotency_key as string).length).toBeGreaterThan(5);
    expect(sentBodies[0].text).toBe('你好，检查一下架构');

    // Server starts run & appends user message
    es.emit('run.started', 13, {
      session_id: 'ses_new',
      run_id: 'run_1',
      data: {
        run_id: 'run_1',
        session_id: 'ses_new',
        status: 'running',
        current_step: 0,
        epoch: 1,
        usage_total: {
          tokens: { uncached_input_tokens: 0, cache_read_tokens: 0, cache_write_tokens: 0, output_tokens: 0, reasoning_tokens: 0 },
          cost: { status: 'unknown', cost_usd: null },
          known_cost_usd: 0,
          unknown_cost_count: 0,
          main_cache_read_tokens: 0,
          main_cache_input_tokens: 0,
          main_cache_hit_rate: null,
          call_count: 0,
        },
      },
    });
    expect(controller.getSnapshot().isRunActive).toBe(true);

    es.emit('message.appended', 14, {
      session_id: 'ses_new',
      run_id: 'run_1',
      step_no: 0,
      data: {
        message_id: 'msg_u1',
        session_id: 'ses_new',
        seq: 1,
        run_id: 'run_1',
        step_no: 0,
        role: 'user',
        content: [{ type: 'text', text: '你好，检查一下架构' }],
        cost: { status: 'unknown', cost_usd: null },
      },
    });

    // Step starts and streams thinking_delta + text_delta + tool_use
    es.emit('run.step.started', 15, {
      session_id: 'ses_new',
      run_id: 'run_1',
      step_no: 1,
      data: {
        session_id: 'ses_new',
        run_id: 'run_1',
        step_no: 1,
        provider: 'anthropic',
        model: 'claude-sonnet-4-5',
        wire_api: 'anthropic-messages',
      },
    });
    es.emit('run.stream', 16, {
      session_id: 'ses_new',
      run_id: 'run_1',
      step_no: 1,
      stream: { type: 'thinking_delta', delta: '先分析' },
    });
    es.emit('run.stream', 17, {
      session_id: 'ses_new',
      run_id: 'run_1',
      step_no: 1,
      stream: { type: 'thinking_delta', delta: '依赖方向' },
    });
    es.emit('run.stream', 18, {
      session_id: 'ses_new',
      run_id: 'run_1',
      step_no: 1,
      stream: { type: 'text_delta', delta: '架构检查' },
    });
    es.emit('run.stream', 19, {
      session_id: 'ses_new',
      run_id: 'run_1',
      step_no: 1,
      stream: { type: 'text_delta', delta: '完成。' },
    });

    const streamingSnap = controller.getSnapshot();
    expect(streamingSnap.activeMessages).toHaveLength(2);
    const draftMsg = streamingSnap.activeMessages[1];
    expect(draftMsg.isStreaming).toBe(true);
    expect(draftMsg.renderKey).toBe('assistant:run_1:1');
    expect(draftMsg.modelLabel).toBe('Claude Sonnet 4.5');
    expect(draftMsg.thinking?.content).toBe('先分析依赖方向');
    expect(draftMsg.content).toBe('架构检查完成。');

    // Authoritative message.appended converges in-place with identical renderKey and null cost
    es.emit('message.appended', 20, {
      session_id: 'ses_new',
      run_id: 'run_1',
      step_no: 1,
      data: {
        message_id: 'msg_a1',
        session_id: 'ses_new',
        seq: 2,
        run_id: 'run_1',
        step_no: 1,
        role: 'assistant',
        provider: 'anthropic',
        model: 'claude-sonnet-4-5',
        stop_reason: 'stop',
        content: [
          { type: 'thinking', text: '先分析依赖方向' },
          { type: 'text', text: '架构检查完成。' },
        ],
        cost: { status: 'unknown', cost_usd: null },
      },
    });
    // Duplicate message.appended must remain idempotent
    es.emit('message.appended', 21, {
      session_id: 'ses_new',
      run_id: 'run_1',
      step_no: 1,
      data: {
        message_id: 'msg_a1',
        session_id: 'ses_new',
        seq: 2,
        run_id: 'run_1',
        step_no: 1,
        role: 'assistant',
        content: [{ type: 'text', text: '架构检查完成。' }],
        cost: { status: 'unknown', cost_usd: null },
      },
    });

    const converged = controller.getSnapshot().activeMessages;
    expect(converged).toHaveLength(2);
    expect(converged[1].id).toBe('msg_a1');
    expect(converged[1].renderKey).toBe('assistant:run_1:1');
    expect(converged[1].isStreaming).toBeFalsy();
    // #5 §3.2 #6: cost_usd stays null when unknown (NEVER 0)
    expect(converged[1].metrics?.costStatus).toBe('unknown');
    expect(converged[1].metrics?.costUsd).toBeNull();
  });

  it('handles Steer three-action loop: natural merge, cancel+refill (and 409), and expedite', async () => {
    const sess = makeSession();
    const runRunning: DTO.Run = {
      id: 'run_live',
      session_id: sess.id,
      parent_run_id: '',
      tool_profile: 'full',
      status: 'running',
      current_step: 1,
      epoch: 1,
      stop_reason: '',
      error_message: '',
      usage_total: {
        tokens: { uncached_input_tokens: 0, cache_read_tokens: 0, cache_write_tokens: 0, output_tokens: 0, reasoning_tokens: 0 },
        cost: { status: 'unknown', cost_usd: null },
        known_cost_usd: 0,
        unknown_cost_count: 0,
        main_cache_read_tokens: 0,
        main_cache_input_tokens: 0,
        main_cache_hit_rate: null,
        call_count: 0,
      },
      metadata: {},
      started_at: '2026-12-13T09:00:01Z',
      created_at: '2026-12-13T09:00:00Z',
      updated_at: '2026-12-13T09:00:01Z',
      finished_at: null,
    };

    let steerCount = 0;
    const notifications: string[] = [];

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? 'GET';
      if (url === '/api/capabilities') return jsonRes(CAPS, { seq: 5 });
      if (url === '/api/models') return jsonRes(MODELS, { seq: 5 });
      if (url.startsWith('/api/projects')) return jsonRes(pageBody([makeProject()]), { seq: 5 });
      if (url.startsWith('/api/sessions/ses_1/messages')) return jsonRes(pageBody([]), { seq: 5 });
      if (url.startsWith('/api/sessions/ses_1/runs')) return jsonRes(pageBody([runRunning]), { seq: 5 });
      if (url === '/api/runs/run_live/actions') return jsonRes({ run_id: 'run_live', actions: [] }, { seq: 5 });
      if (method === 'GET' && url.startsWith('/api/sessions')) return jsonRes(pageBody([sess]), { seq: 5 });

      if (method === 'POST' && url === '/api/sessions/ses_1/steer') {
        steerCount += 1;
        return jsonRes(
          {
            event_id: `evt_steer_${steerCount}`,
            idempotency_key: `k_${steerCount}`,
            session_id: 'ses_1',
            run_id: 'run_live',
            disposition: 'merged_active_run',
            duplicate: false,
            event_status: 'pending',
          } satisfies DTO.SteerResponse,
          { status: 202, seq: 5 + steerCount }
        );
      }

      if (method === 'POST' && url === '/api/inbox/evt_steer_2/cancel') {
        return jsonRes(
          {
            canceled: true,
            event: {
              event_id: 'evt_steer_2',
              idempotency_key: 'k_2',
              session_id: 'ses_1',
              run_id: 'run_live',
              type: 'steer',
              status: 'discarded',
              created_at: '2026-12-13T09:00:05Z',
              claimed_at: null,
              discarded_at: '2026-12-13T09:00:06Z',
            },
          } satisfies DTO.CancelResponse,
          { seq: 20 }
        );
      }

      if (method === 'POST' && url === '/api/inbox/evt_steer_3/cancel') {
        return jsonRes(
          { error: { code: 'invalid_transition', message: 'already claimed' } },
          { status: 409, seq: 21 }
        );
      }

      if (method === 'POST' && url === '/api/inbox/evt_steer_4/expedite') {
        return jsonRes(
          {
            disposition: 'expedited',
            aborted_run_id: 'run_live',
            event: {
              event_id: 'evt_steer_4',
              idempotency_key: 'k_4',
              session_id: 'ses_1',
              run_id: '',
              type: 'steer',
              status: 'pending',
              created_at: '2026-12-13T09:00:07Z',
              claimed_at: null,
              discarded_at: null,
            },
          } satisfies DTO.ExpediteResponse,
          { seq: 22 }
        );
      }
      throw new Error(`Unexpected request: ${method} ${url}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    const controller = new WorkbenchController({ onNotify: (m) => notifications.push(m) });
    stop = controller.start();
    const es = await waitForSSE(0);
    expect(controller.getSnapshot().isRunActive).toBe(true);

    // 1. Gentle merge: send steer -> appears in floating bar -> claimed via SSE -> auto disappears
    await controller.sendUserMessage('请顺便检查单测', 'steer');
    expect(controller.getSnapshot().queuedSteers.map((s) => s.id)).toEqual(['evt_steer_1']);
    es.emit('inbox.updated', 10, {
      session_id: 'ses_1',
      run_id: 'run_live',
      data: { event_id: 'evt_steer_1', session_id: 'ses_1', run_id: 'run_live', status: 'claimed' },
    });
    expect(controller.getSnapshot().queuedSteers).toHaveLength(0);

    // 2. Cancel ×: returns original text for draft refill & removes chip
    await controller.sendUserMessage('改一下变量名', 'steer');
    expect(controller.getSnapshot().queuedSteers.map((s) => s.id)).toEqual(['evt_steer_2']);
    const refilled = await controller.cancelQueuedSteer('evt_steer_2');
    expect(refilled).toBe('改一下变量名');
    expect(controller.getSnapshot().queuedSteers).toHaveLength(0);

    // 2b. Cancel × hits 409 invalid_transition (already claimed): removes chip, returns null, notifies
    await controller.sendUserMessage('太晚撤回了', 'steer');
    const lateRefill = await controller.cancelQueuedSteer('evt_steer_3');
    expect(lateRefill).toBeNull();
    expect(controller.getSnapshot().queuedSteers).toHaveLength(0);
    expect(notifications.at(-1)).toContain('已被下一步采纳');

    // 3. Expedite ↵: aborts old run, unbinds steer, releases lock so cancel stays available until claimed
    await controller.sendUserMessage('立刻切入新方案', 'steer');
    await controller.expediteQueuedSteer('evt_steer_4');
    expect(controller.getSnapshot().queuedSteers[0]?.status).toBe('pending');
    // Backend unbinds steer (pending, run_id: '') then finishes old run (aborted)
    es.emit('inbox.updated', 23, {
      session_id: 'ses_1',
      data: { event_id: 'evt_steer_4', session_id: 'ses_1', run_id: '', status: 'pending' },
    });
    es.emit('run.finished', 24, {
      session_id: 'ses_1',
      run_id: 'run_live',
      data: {
        run_id: 'run_live',
        session_id: 'ses_1',
        status: 'aborted',
        current_step: 1,
        epoch: 1,
        usage_total: runRunning.usage_total,
      },
    });
    // Still pending for the new run to claim
    expect(controller.getSnapshot().queuedSteers.map((s) => s.id)).toEqual(['evt_steer_4']);
    // New run claims it -> chip disappears cleanly
    es.emit('inbox.updated', 25, {
      session_id: 'ses_1',
      run_id: 'run_next',
      data: { event_id: 'evt_steer_4', session_id: 'ses_1', run_id: 'run_next', status: 'claimed' },
    });
    expect(controller.getSnapshot().queuedSteers).toHaveLength(0);
  });

  it('calls abortRun when activeRunId is known, falls back to abortSession otherwise, and converges on run.finished', async () => {
    const sess = makeSession();
    const calls: string[] = [];

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? 'GET';
      if (method === 'POST') calls.push(url);
      if (url === '/api/capabilities') return jsonRes(CAPS, { seq: 1 });
      if (url === '/api/models') return jsonRes(MODELS, { seq: 1 });
      if (url.startsWith('/api/projects')) return jsonRes(pageBody([]), { seq: 1 });
      if (url.startsWith('/api/sessions/ses_1/messages')) return jsonRes(pageBody([]), { seq: 1 });
      if (url.startsWith('/api/sessions/ses_1/runs')) return jsonRes(pageBody([]), { seq: 1 });
      if (method === 'GET' && url.startsWith('/api/sessions')) return jsonRes(pageBody([sess]), { seq: 1 });
      if (url === '/api/sessions/ses_1/abort') {
        return jsonRes({ session_id: 'ses_1', aborted: true }, { seq: 2 });
      }
      if (url === '/api/runs/run_99/abort') {
        return jsonRes({ session_id: 'ses_1', run_id: 'run_99', aborted: true }, { seq: 4 });
      }
      throw new Error(`Unexpected: ${method} ${url}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    const controller = new WorkbenchController();
    stop = controller.start();
    const es = await waitForSSE(0);

    // No known activeRunId yet -> falls back to POST /api/sessions/{id}/abort
    await controller.abortActiveRun();
    expect(calls).toEqual(['/api/sessions/ses_1/abort']);

    // Run starts -> known activeRunId -> calls POST /api/runs/{run_id}/abort
    es.emit('run.started', 3, {
      session_id: 'ses_1',
      run_id: 'run_99',
      data: {
        run_id: 'run_99',
        session_id: 'ses_1',
        status: 'running',
        current_step: 1,
        epoch: 1,
        usage_total: {
          tokens: { uncached_input_tokens: 0, cache_read_tokens: 0, cache_write_tokens: 0, output_tokens: 0, reasoning_tokens: 0 },
          cost: { status: 'unknown', cost_usd: null },
          known_cost_usd: 0,
          unknown_cost_count: 0,
          main_cache_read_tokens: 0,
          main_cache_input_tokens: 0,
          main_cache_hit_rate: null,
          call_count: 0,
        },
      },
    });
    expect(controller.getSnapshot().isRunActive).toBe(true);
    await controller.abortActiveRun();
    expect(calls).toEqual(['/api/sessions/ses_1/abort', '/api/runs/run_99/abort']);

    // Converges back to idle on run.finished(aborted)
    es.emit('run.finished', 5, {
      session_id: 'ses_1',
      run_id: 'run_99',
      data: {
        run_id: 'run_99',
        session_id: 'ses_1',
        status: 'aborted',
        current_step: 1,
        epoch: 1,
        stop_reason: 'aborted',
        usage_total: {
          tokens: { uncached_input_tokens: 0, cache_read_tokens: 0, cache_write_tokens: 0, output_tokens: 0, reasoning_tokens: 0 },
          cost: { status: 'unknown', cost_usd: null },
          known_cost_usd: 0,
          unknown_cost_count: 0,
          main_cache_read_tokens: 0,
          main_cache_input_tokens: 0,
          main_cache_hit_rate: null,
          call_count: 0,
        },
      },
    });
    expect(controller.getSnapshot().isRunActive).toBe(false);
    expect(controller.getSnapshot().isRunPaused).toBe(false);
  });

  it('switches model with optimistic lock 409 retry and toggles session queue Pause/Resume', async () => {
    let serverSession = makeSession({ version: 1, active_model: 'anthropic/claude-sonnet-4-5', paused: false });
    const patchVersions: number[] = [];

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? 'GET';
      if (url === '/api/capabilities') return jsonRes(CAPS, { seq: 1 });
      if (url === '/api/models') return jsonRes(MODELS, { seq: 1 });
      if (url.startsWith('/api/projects')) return jsonRes(pageBody([]), { seq: 1 });
      if (url.startsWith('/api/sessions/ses_1/messages')) return jsonRes(pageBody([]), { seq: 1 });
      if (url.startsWith('/api/sessions/ses_1/runs')) return jsonRes(pageBody([]), { seq: 1 });
      if (method === 'GET' && url === '/api/sessions/ses_1') {
        return jsonRes(serverSession, { seq: 2 });
      }
      if (method === 'GET' && url.startsWith('/api/sessions')) {
        return jsonRes(pageBody([serverSession]), { seq: 1 });
      }
      if (method === 'PATCH' && url === '/api/sessions/ses_1') {
        const body = parseBody(init);
        patchVersions.push(body.version as number);
        if (body.version === 1) {
          // Simulate concurrent writer bumping server version to 2
          serverSession = { ...serverSession, version: 2 };
          return jsonRes(
            { error: { code: 'conflict', message: 'version mismatch' } },
            { status: 409, seq: 2 }
          );
        }
        serverSession = {
          ...serverSession,
          version: (body.version as number) + 1,
          active_model: (body.active_model as string) ?? serverSession.active_model,
        };
        return jsonRes(serverSession, { seq: 3 });
      }
      if (method === 'POST' && url === '/api/sessions/ses_1/pause') {
        serverSession = { ...serverSession, paused: true, version: serverSession.version + 1 };
        return jsonRes(serverSession, { seq: 4 });
      }
      if (method === 'POST' && url === '/api/sessions/ses_1/resume') {
        serverSession = { ...serverSession, paused: false, version: serverSession.version + 1 };
        return jsonRes(serverSession, { seq: 5 });
      }
      throw new Error(`Unexpected: ${method} ${url}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    const controller = new WorkbenchController();
    stop = controller.start();
    await waitForSSE(0);

    // Model switch hits 409 on version=1, refreshes version=2, retries and succeeds with version=3
    await controller.setSessionModel('ses_1', 'openai/gpt-5');
    expect(patchVersions).toEqual([1, 2]);
    expect(controller.getSnapshot().activeSession.modelId).toBe('openai/gpt-5');
    expect(controller.getSnapshot().activeSession.version).toBe(3);

    // Pause -> Resume queue
    await controller.toggleSessionPause('ses_1');
    expect(controller.getSnapshot().inboxPausedBySession['ses_1']).toBe(true);
    expect(controller.getSnapshot().activeSession.status).toBe('paused');

    await controller.toggleSessionPause('ses_1');
    expect(controller.getSnapshot().inboxPausedBySession['ses_1']).toBe(false);
    expect(controller.getSnapshot().activeSession.status).toBe('idle');
  });

  it('forks accurately by (run_id, step_no) for assistant and up_to_seq for user, and supports Project/Session CRUD', async () => {
    const project = makeProject();
    const sess = makeSession();
    const messages: DTO.Message[] = [
      {
        id: 'm1',
        session_id: 'ses_1',
        seq: 1,
        run_id: 'run_1',
        step_no: 0,
        role: 'user',
        content: [{ type: 'text', text: '读取代码' }],
        usage: null,
        cost: { status: 'unknown', cost_usd: null },
        metadata: {},
        created_at: '2026-12-13T09:00:01Z',
      },
      {
        id: 'm2',
        session_id: 'ses_1',
        seq: 2,
        run_id: 'run_1',
        step_no: 1,
        role: 'assistant',
        content: [
          { type: 'tool_use', tool_use_id: 'call_1', tool_name: 'read_file', tool_input: { path: 'main.go' } },
          { type: 'text', text: '已读取' },
        ],
        usage: null,
        cost: { status: 'exact', cost_usd: 0.0025 },
        metadata: {},
        created_at: '2026-12-13T09:00:02Z',
      },
      {
        id: 'm3',
        session_id: 'ses_1',
        seq: 3,
        run_id: 'run_1',
        step_no: 1,
        role: 'tool_result',
        content: [{ type: 'tool_result', tool_use_id: 'call_1', tool_output: 'package main' }],
        usage: null,
        cost: { status: 'unknown', cost_usd: null },
        metadata: {},
        created_at: '2026-12-13T09:00:03Z',
      },
    ];
    const forkPayloads: Record<string, unknown>[] = [];
    const forkedSession = makeSession({
      id: 'ses_fork_1',
      parent_session_id: 'ses_1',
      forked_up_to_seq: 3,
      title: '默认会话 (Fork)',
      updated_at: '2026-12-13T09:10:00Z',
    });

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? 'GET';
      if (url === '/api/capabilities') return jsonRes(CAPS, { seq: 1 });
      if (url === '/api/models') return jsonRes(MODELS, { seq: 1 });
      if (method === 'GET' && url.startsWith('/api/projects')) return jsonRes(pageBody([project]), { seq: 1 });
      if (method === 'POST' && url === '/api/projects') {
        const body = parseBody(init);
        return jsonRes(makeProject({ id: 'prj_2', name: body.name as string }), { status: 201, seq: 2 });
      }
      if (method === 'PATCH' && url === '/api/projects/prj_2') {
        const body = parseBody(init);
        return jsonRes(makeProject({ id: 'prj_2', name: body.name as string }), { seq: 3 });
      }
      if (method === 'DELETE' && url === '/api/projects/prj_1') {
        return jsonRes(undefined, { status: 204, seq: 4 });
      }
      if (url.startsWith('/api/sessions/ses_1/messages')) return jsonRes(pageBody(messages), { seq: 1 });
      if (url.startsWith('/api/sessions/ses_1/runs')) return jsonRes(pageBody([]), { seq: 1 });
      if (url === '/api/runs/run_1/actions') return jsonRes({ run_id: 'run_1', actions: [] }, { seq: 1 });
      if (url.startsWith('/api/sessions/ses_fork_1/messages')) {
        return jsonRes(
          pageBody(
            messages.map((m) => ({
              ...m,
              id: `fork_${m.id}`,
              session_id: 'ses_fork_1',
              run_id: undefined,
            }))
          ),
          { seq: 5 }
        );
      }
      if (url.startsWith('/api/sessions/ses_fork_1/runs')) return jsonRes(pageBody([]), { seq: 5 });
      if (method === 'GET' && url.startsWith('/api/sessions')) return jsonRes(pageBody([sess]), { seq: 1 });

      if (method === 'POST' && url === '/api/sessions/ses_1/fork') {
        forkPayloads.push(parseBody(init));
        return jsonRes(forkedSession, { status: 201, seq: 5 });
      }
      if (method === 'POST' && url === '/api/sessions/ses_fork_1/fork') {
        return jsonRes(
          { error: { code: 'conflict', message: 'incomplete step' } },
          { status: 409, seq: 6 }
        );
      }

      if (method === 'PATCH' && url === '/api/sessions/ses_fork_1') {
        const body = parseBody(init);
        return jsonRes(
          {
            ...forkedSession,
            version: forkedSession.version + 1,
            title: (body.title as string) ?? forkedSession.title,
            archived_at: body.archived ? '2026-12-13T10:00:00Z' : null,
          },
          { seq: 6 }
        );
      }
      if (method === 'DELETE' && url === '/api/sessions/ses_1') {
        return jsonRes(undefined, { status: 204, seq: 7 });
      }
      throw new Error(`Unexpected: ${method} ${url}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    const controller = new WorkbenchController();
    stop = controller.start();
    await waitForSSE(0);

    // tool_result is folded into assistant action, so only 2 dialogue turns render
    const turns = controller.getSnapshot().activeMessages;
    expect(turns).toHaveLength(2);
    expect(turns[0].forkTarget).toEqual({ up_to_seq: 1 });
    expect(turns[1].forkTarget).toEqual({ run_id: 'run_1', step_no: 1 });
    expect(turns[1].actions?.[0].outputPreview).toBe('package main');

    // Fork at assistant message uses { run_id, step_no } and jumps to forked session
    const forked = await controller.forkSessionAtMessage(turns[1]);
    expect(forkPayloads[0]).toEqual({ run_id: 'run_1', step_no: 1 });
    expect(forked?.id).toBe('ses_fork_1');
    expect(controller.getSnapshot().activeSessionId).toBe('ses_fork_1');
    expect(controller.getSnapshot().activeSession.parentSessionId).toBe('ses_1');
    expect(controller.getSnapshot().activeSession.forkedUpToSeq).toBe(3);

    // In forked session (where run_id is stripped by backend), assistant turn forkTarget resolves to paired tool_result seq=3!
    const forkedTurns = controller.getSnapshot().activeMessages;
    expect(forkedTurns[1].forkTarget).toEqual({ up_to_seq: 3 });

    // Incomplete step 409 conflict does not switch active session
    const rejectedFork = await controller.forkSessionAtMessage(forkedTurns[1]);
    expect(rejectedFork).toBeNull();
    expect(controller.getSnapshot().activeSessionId).toBe('ses_fork_1');

    // Project CRUD + delete project preserves session as unassigned
    await controller.createProject('New Proj');
    await controller.renameProject('prj_2', 'Renamed Proj');
    expect(controller.getSnapshot().projects.map((p) => p.name)).toContain('Renamed Proj');
    await controller.deleteProject('prj_1');
    expect(controller.getSnapshot().sessions.find((s) => s.id === 'ses_1')?.projectId).toBe('');

    // Archive active forked session -> falls back to ses_1, then delete ses_1 -> empty draft session
    await controller.archiveSession('ses_fork_1');
    expect(controller.getSnapshot().activeSessionId).toBe('ses_1');
    await controller.deleteSession('ses_1');
    expect(controller.getSnapshot().activeSessionId).toBe('');
    expect(controller.getSnapshot().activeSession.id).toBe('');
  });

  it('recovers cleanly on resync_required by reloading snapshot, reconciling tracked steers, and converging on message.appended', async () => {
    const sess = makeSession();
    const runningRun: DTO.Run = {
      id: 'run_resync',
      session_id: 'ses_1',
      parent_run_id: '',
      tool_profile: 'full',
      status: 'running',
      current_step: 1,
      epoch: 1,
      stop_reason: '',
      error_message: '',
      usage_total: {
        tokens: { uncached_input_tokens: 0, cache_read_tokens: 0, cache_write_tokens: 0, output_tokens: 0, reasoning_tokens: 0 },
        cost: { status: 'unknown', cost_usd: null },
        known_cost_usd: 0,
        unknown_cost_count: 0,
        main_cache_read_tokens: 0,
        main_cache_input_tokens: 0,
        main_cache_hit_rate: null,
        call_count: 0,
      },
      metadata: {},
      started_at: '2026-12-13T09:00:01Z',
      created_at: '2026-12-13T09:00:00Z',
      updated_at: '2026-12-13T09:00:01Z',
      finished_at: null,
    };

    const inst1 = defaultInstance;
    const inst2 = `${defaultInstance}_restarted`;
    let currentInstance = inst1;
    let currentSeq = 10;

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? 'GET';
      const opts = { instance: currentInstance, seq: currentSeq };
      if (url === '/api/capabilities') return jsonRes(CAPS, opts);
      if (url === '/api/models') return jsonRes(MODELS, opts);
      if (url.startsWith('/api/projects')) return jsonRes(pageBody([]), opts);
      if (url.startsWith('/api/sessions/ses_1/messages')) return jsonRes(pageBody([]), opts);
      if (url.startsWith('/api/sessions/ses_1/runs')) return jsonRes(pageBody([runningRun]), opts);
      if (url === '/api/runs/run_resync/actions') return jsonRes({ run_id: 'run_resync', actions: [] }, opts);
      if (method === 'GET' && url.startsWith('/api/sessions')) return jsonRes(pageBody([sess]), opts);

      if (method === 'POST' && url === '/api/sessions/ses_1/steer') {
        const body = parseBody(init);
        const id = body.text === 'will-be-claimed' ? 'evt_claimed' : 'evt_still_pending';
        return jsonRes(
          {
            event_id: id,
            idempotency_key: String(body.idempotency_key),
            session_id: 'ses_1',
            run_id: 'run_resync',
            disposition: 'merged_active_run',
            duplicate: false,
            event_status: 'pending',
          } satisfies DTO.SteerResponse,
          { status: 202, ...opts }
        );
      }
      if (url === '/api/inbox/evt_claimed') {
        return jsonRes(
          {
            event_id: 'evt_claimed',
            idempotency_key: 'k1',
            session_id: 'ses_1',
            run_id: 'run_resync',
            type: 'steer',
            status: 'claimed',
            created_at: '2026-12-13T09:00:02Z',
            claimed_at: '2026-12-13T09:00:03Z',
            discarded_at: null,
          } satisfies DTO.InboxEvent,
          opts
        );
      }
      if (url === '/api/inbox/evt_still_pending') {
        return jsonRes(
          {
            event_id: 'evt_still_pending',
            idempotency_key: 'k2',
            session_id: 'ses_1',
            run_id: 'run_resync',
            type: 'steer',
            status: 'pending',
            created_at: '2026-12-13T09:00:02Z',
            claimed_at: null,
            discarded_at: null,
          } satisfies DTO.InboxEvent,
          opts
        );
      }
      throw new Error(`Unexpected: ${method} ${url}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    const controller = new WorkbenchController();
    stop = controller.start();
    const es1 = await waitForSSE(0);

    // Stream partial draft and queue two steers
    await controller.sendUserMessage('will-be-claimed', 'steer');
    await controller.sendUserMessage('stays-pending', 'steer');
    expect(controller.getSnapshot().queuedSteers.map((s) => s.id)).toEqual([
      'evt_claimed',
      'evt_still_pending',
    ]);

    es1.emit('run.step.started', 11, {
      session_id: 'ses_1',
      run_id: 'run_resync',
      step_no: 1,
      data: { session_id: 'ses_1', run_id: 'run_resync', step_no: 1 },
    });
    es1.emit('run.stream', 12, {
      session_id: 'ses_1',
      run_id: 'run_resync',
      step_no: 1,
      stream: { type: 'text_delta', delta: '半句文本' },
    });
    expect(controller.getSnapshot().activeMessages[0].isStreaming).toBe(true);

    // Server restarts with new instance -> emits resync_required
    currentInstance = inst2;
    currentSeq = 3;
    es1.emit('resync_required', 0, {
      instance_id: inst2,
      resync: {
        reason: 'server_restarted',
        requested_after_seq: 12,
        latest_seq: 3,
        oldest_buffered_seq: 1,
        expected_instance_id: inst1,
        current_instance_id: inst2,
      },
    });

    expect(es1.close).toHaveBeenCalledTimes(1);
    const es2 = await waitForSSE(1);
    expect(es2.url).toBe(`/api/events?after_seq=3&instance_id=${inst2}`);

    // Partial draft dropped (#89 4B), claimed steer pruned via getInboxEvent, pending steer preserved!
    expect(controller.getSnapshot().activeMessages).toHaveLength(0);
    expect(controller.getSnapshot().isRunActive).toBe(true);
    expect(controller.getSnapshot().queuedSteers.map((s) => s.id)).toEqual(['evt_still_pending']);

    // Step finishes and commits durable message
    es2.emit('message.appended', 4, {
      session_id: 'ses_1',
      run_id: 'run_resync',
      step_no: 1,
      data: {
        message_id: 'msg_final',
        session_id: 'ses_1',
        seq: 1,
        run_id: 'run_resync',
        step_no: 1,
        role: 'assistant',
        content: [{ type: 'text', text: '完整权威落盘回答' }],
        cost: { status: 'unknown', cost_usd: null },
      },
    });
    expect(controller.getSnapshot().activeMessages).toHaveLength(1);
    expect(controller.getSnapshot().activeMessages[0].content).toBe('完整权威落盘回答');
  });

  it('binds fallback active_model on blank session before sending and reuses idempotency_key on ambiguous transport retry', async () => {
    let sess = makeSession({ id: 'ses_blank', active_model: '', version: 1 });
    const patchedModels: string[] = [];
    const sentKeys: string[] = [];
    let failFirstSend = true;

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? 'GET';
      const body = init?.body ? (JSON.parse(String(init.body)) as Record<string, unknown>) : null;
      if (url === '/api/capabilities') return jsonRes(CAPS, { seq: 1 });
      if (url === '/api/models') return jsonRes(MODELS, { seq: 1 });
      if (url.startsWith('/api/projects')) return jsonRes(pageBody([]), { seq: 1 });
      if (url.startsWith('/api/sessions/ses_blank/messages') && method === 'GET') {
        return jsonRes(pageBody([]), { seq: 1 });
      }
      if (url.startsWith('/api/sessions/ses_blank/runs')) return jsonRes(pageBody([]), { seq: 1 });
      if (method === 'GET' && url.startsWith('/api/sessions')) {
        return jsonRes(pageBody([sess]), { seq: 1 });
      }
      if (method === 'PATCH' && url === '/api/sessions/ses_blank') {
        patchedModels.push(String(body?.active_model ?? ''));
        sess = { ...sess, active_model: String(body?.active_model ?? ''), version: sess.version + 1 };
        return jsonRes(sess, { seq: 2 });
      }
      if (method === 'POST' && url === '/api/sessions/ses_blank/messages') {
        sentKeys.push(String(body?.idempotency_key ?? ''));
        if (failFirstSend) {
          failFirstSend = false;
          throw new TypeError('Failed to fetch');
        }
        return jsonRes({ event_id: 'evt_ok', session_id: 'ses_blank', event_status: 'pending' }, { status: 202, seq: 3 });
      }
      throw new Error(`Unexpected: ${method} ${url}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    const controller = new WorkbenchController();
    stop = controller.start();
    await waitForSSE(0);

    // 1. Blank session binds fallback model before send; ambiguous network failure keeps idempotency key
    const firstOk = await controller.sendUserMessage('重试这条消息', 'send');
    expect(firstOk).toBe(false);
    expect(patchedModels).toEqual(['anthropic/claude-sonnet-4-5']);

    // 2. Retrying same text reuses exact same idempotency_key
    const retryOk = await controller.sendUserMessage('重试这条消息', 'send');
    expect(retryOk).toBe(true);
    expect(sentKeys).toHaveLength(2);
    expect(sentKeys[1]).toBe(sentKeys[0]);

    // 3. Subsequent new message uses a fresh idempotency_key
    const nextOk = await controller.sendUserMessage('另一条新消息', 'send');
    expect(nextOk).toBe(true);
    expect(sentKeys).toHaveLength(3);
    expect(sentKeys[2]).not.toBe(sentKeys[0]);
  });

  it('guards against stale hydration writes, preserves mid-resync selection & project deletion, and retries failed hydration', async () => {
    const inst1 = defaultInstance;
    const inst2 = `${defaultInstance}_restarted`;
    const sessA = makeSession({ id: 'ses_a', title: '会话 A' });
    const sessB = makeSession({ id: 'ses_b', title: '会话 B', project_id: 'prj_drop' });
    const flushMicrotasks = () => new Promise<void>((resolve) => setTimeout(resolve, 0));
    const prjDrop: DTO.Project = {
      id: 'prj_drop',
      name: '待删项目',
      repo_ref: '',
      metadata: {},
      created_at: '2026-04-01T10:00:00Z',
      updated_at: '2026-04-01T10:00:00Z',
    };

    let releaseStaleHydrate!: () => void;
    const staleHydrateGate = new Promise<void>((resolve) => {
      releaseStaleHydrate = resolve;
    });

    let releaseResyncSnapshot!: () => void;
    const resyncGate = new Promise<void>((resolve) => {
      releaseResyncSnapshot = resolve;
    });

    let snapshotCount = 0;
    let sesBMsgCalls = 0;
    let failNextSesB = false;

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? 'GET';
      const curInst = snapshotCount <= 1 ? inst1 : inst2;
      if (url === '/api/capabilities') {
        snapshotCount += 1;
        return jsonRes(CAPS, { seq: snapshotCount === 1 ? 1 : 20, instance: snapshotCount === 1 ? inst1 : inst2 });
      }
      if (url === '/api/models') return jsonRes(MODELS, { seq: 1, instance: curInst });
      if (method === 'GET' && url.startsWith('/api/projects')) {
        return jsonRes(pageBody([prjDrop]), { seq: 1, instance: curInst });
      }
      if (method === 'DELETE' && url === '/api/projects/prj_drop') {
        return new Response(null, { status: 204 });
      }
      if (url.startsWith('/api/sessions/ses_a/messages')) {
        if (snapshotCount >= 2) {
          await resyncGate;
        }
        return jsonRes(pageBody([]), { seq: 1, instance: curInst });
      }
      if (url.startsWith('/api/sessions/ses_a/runs')) {
        return jsonRes(pageBody([]), { seq: 1, instance: curInst });
      }
      if (url.startsWith('/api/sessions/ses_b/messages')) {
        sesBMsgCalls += 1;
        if (sesBMsgCalls === 1) {
          // Stale hydrate from epoch 1 waits until after resync completes
          await staleHydrateGate;
          return jsonRes(
            pageBody([
              {
                id: 'msg_old_only',
                session_id: 'ses_b',
                seq: 1,
                step_no: 0,
                role: 'user',
                content: [{ type: 'text', text: '旧缓存消息' }],
                created_at: '2026-04-01T10:01:00Z',
              },
            ]),
            { seq: 2, instance: inst1 }
          );
        }
        if (failNextSesB) {
          failNextSesB = false;
          return jsonRes({ error: { code: 'internal_error', message: 'transient' } }, { status: 500, instance: inst2 });
        }
        return jsonRes(
          pageBody([
            {
              id: 'msg_old_only',
              session_id: 'ses_b',
              seq: 1,
              step_no: 0,
              role: 'user',
              content: [{ type: 'text', text: '旧缓存消息' }],
              created_at: '2026-04-01T10:01:00Z',
            },
            {
              id: 'msg_fresh_after_resync',
              session_id: 'ses_b',
              seq: 2,
              step_no: 1,
              role: 'assistant',
              content: [{ type: 'text', text: '重同步后的最新回复' }],
              created_at: '2026-04-01T10:02:00Z',
            },
          ]),
          { seq: 20, instance: inst2 }
        );
      }
      if (url.startsWith('/api/sessions/ses_b/runs')) {
        return jsonRes(pageBody([]), { seq: 1, instance: curInst });
      }
      if (method === 'GET' && url.startsWith('/api/sessions')) {
        return jsonRes(pageBody([sessA, sessB]), { seq: 1, instance: curInst });
      }
      throw new Error(`Unexpected: ${method} ${url}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    const controller = new WorkbenchController();
    stop = controller.start();
    const es1 = await waitForSSE(0);
    expect(controller.getSnapshot().activeSessionId).toBe('ses_a');

    // Start hydrating ses_b in epoch 1 (will stay in flight across resync), then switch back to ses_a
    controller.selectSession('ses_b');
    controller.selectSession('ses_a');

    // Trigger resync_required while snapshot loads ses_a; meanwhile user switches to ses_b and deletes prj_drop
    es1.emit('resync_required', 0, {
      instance_id: inst2,
      resync: {
        reason: 'server_restarted',
        requested_after_seq: 1,
        latest_seq: 20,
        oldest_buffered_seq: 1,
        expected_instance_id: inst1,
        current_instance_id: inst2,
      },
    });
    await flushMicrotasks();

    // User switches to ses_b and deletes prj_drop while resync snapshot is still in flight
    controller.selectSession('ses_b');
    await controller.deleteProject('prj_drop');
    expect(controller.getSnapshot().projects).toHaveLength(0);

    // Make the post-resync (epoch 2) hydration of ses_b fail transiently on first try
    failNextSesB = true;

    // Release resync snapshot -> must keep ses_b selected and must NOT resurrect prj_drop!
    releaseResyncSnapshot();
    await waitForSSE(1);
    await flushMicrotasks();

    expect(controller.getSnapshot().activeSessionId).toBe('ses_b');
    expect(controller.getSnapshot().projects).toHaveLength(0);

    // Now release the stale epoch-1 hydrate of ses_b -> must be discarded!
    releaseStaleHydrate();
    await flushMicrotasks();
    expect(controller.getSnapshot().activeMessages).toHaveLength(0);

    // Because epoch-2 hydrate of ses_b failed transiently, clicking ses_b again retries and loads fresh history
    controller.selectSession('ses_b');
    await flushMicrotasks();
    expect(controller.getSnapshot().activeMessages.map((m) => m.id)).toEqual([
      'msg_old_only',
      'msg_fresh_after_resync',
    ]);
  });

  it('fetches more than 50 pages without silent truncation', async () => {
    const sess = makeSession();
    const TOTAL_PAGES = 52;

    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/capabilities') return jsonRes(CAPS, { seq: 1 });
      if (url === '/api/models') return jsonRes(MODELS, { seq: 1 });
      if (url.startsWith('/api/projects')) return jsonRes(pageBody([]), { seq: 1 });
      if (url.startsWith('/api/sessions/ses_1/runs')) return jsonRes(pageBody([]), { seq: 1 });
      if (url.startsWith('/api/sessions/ses_1/messages')) {
        const parsed = new URL(url, 'http://localhost');
        const marker = parsed.searchParams.get('marker');
        const pageNum = marker ? Number(marker.replace('p', '')) : 1;
        const hasMore = pageNum < TOTAL_PAGES;
        return jsonRes(
          {
            items: [
              {
                id: `msg_${pageNum}`,
                session_id: 'ses_1',
                seq: pageNum,
                step_no: 0,
                role: 'user',
                content: [{ type: 'text', text: `第 ${pageNum} 条` }],
                created_at: '2026-04-01T10:00:00Z',
              },
            ],
            has_more: hasMore,
            next_marker: hasMore ? `p${pageNum + 1}` : undefined,
          },
          { seq: 1 }
        );
      }
      if (url.startsWith('/api/sessions')) return jsonRes(pageBody([sess]), { seq: 1 });
      throw new Error(`Unexpected: ${url}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    const controller = new WorkbenchController();
    stop = controller.start();
    await waitForSSE(0);

    const msgs = controller.getSnapshot().activeMessages;
    expect(msgs).toHaveLength(TOTAL_PAGES);
    expect(msgs.at(-1)?.id).toBe(`msg_${TOTAL_PAGES}`);
  });

  it('keeps new sessions in draft mode without POST /api/sessions until first message, preserves draftProjectId across resync, and uses natural Chinese toasts', async () => {
    const project = makeProject({ id: 'prj_1', name: 'Eri Core' });
    const existing = makeSession({ id: 'ses_existing', project_id: 'prj_1', title: '旧会话' });
    const createdBodies: Record<string, unknown>[] = [];
    const sentUrls: string[] = [];
    const notifications: string[] = [];
    let currentInstance = defaultInstance;

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? 'GET';
      const opts = { instance: currentInstance, seq: 10 };
      if (url === '/api/capabilities') return jsonRes(CAPS, opts);
      if (url === '/api/models') return jsonRes(MODELS, opts);
      if (method === 'GET' && url.startsWith('/api/projects')) return jsonRes(pageBody([project]), opts);
      if (method === 'DELETE' && url === '/api/projects/prj_1') return jsonRes(undefined, { status: 204, ...opts });
      if (url.startsWith('/api/sessions/ses_existing/messages')) return jsonRes(pageBody([]), opts);
      if (url.startsWith('/api/sessions/ses_existing/runs')) return jsonRes(pageBody([]), opts);
      if (method === 'GET' && url.startsWith('/api/sessions')) return jsonRes(pageBody([existing]), opts);
      if (method === 'POST' && url === '/api/sessions') {
        const body = parseBody(init);
        createdBodies.push(body);
        return jsonRes(
          makeSession({
            id: 'ses_created_1',
            project_id: String(body.project_id ?? ''),
            title: String(body.title ?? ''),
            active_model: String(body.active_model ?? ''),
          }),
          { status: 201, ...opts }
        );
      }
      if (method === 'POST' && url === '/api/sessions/ses_created_1/messages') {
        sentUrls.push(url);
        return jsonRes(
          {
            event_id: 'evt_first',
            idempotency_key: 'k_first',
            session_id: 'ses_created_1',
            run_id: '',
            status: 'pending',
            deduplicated: false,
          } satisfies DTO.SendMessageResponse,
          { status: 202, ...opts }
        );
      }
      if (method === 'PATCH' && url === '/api/sessions/ses_created_1') {
        const body = parseBody(init);
        return jsonRes(
          makeSession({
            id: 'ses_created_1',
            project_id: 'prj_1',
            active_model: String(body.active_model ?? 'openai/gpt-5'),
            version: 2,
          }),
          opts
        );
      }
      if (method === 'POST' && url === '/api/sessions/ses_created_1/pause') {
        return jsonRes(
          makeSession({ id: 'ses_created_1', project_id: 'prj_1', paused: true, version: 3 }),
          opts
        );
      }
      throw new Error(`Unexpected: ${method} ${url}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    const controller = new WorkbenchController({ onNotify: (m) => notifications.push(m) });
    stop = controller.start();
    const es1 = await waitForSSE(0);
    expect(controller.getSnapshot().activeSessionId).toBe('ses_existing');

    // Repeatedly entering blank draft mode (unassigned & project-bound) must NOT call POST /api/sessions
    controller.startDraftSession('');
    controller.startDraftSession('prj_1');
    controller.startDraftSession('prj_1');
    expect(createdBodies).toHaveLength(0);
    expect(controller.getSnapshot().activeSessionId).toBe('');
    expect(controller.getSnapshot().draftProjectId).toBe('prj_1');
    expect(controller.getSnapshot().activeSession.projectId).toBe('prj_1');

    // Explicit draft mode survives SSE resync without snapping back to existing session
    currentInstance = `${defaultInstance}_restarted`;
    es1.emit('resync_required', 0, {
      instance_id: currentInstance,
      resync: {
        reason: 'server_restarted',
        requested_after_seq: 10,
        latest_seq: 10,
        oldest_buffered_seq: 1,
        expected_instance_id: defaultInstance,
        current_instance_id: currentInstance,
      },
    });
    await waitForSSE(1);
    expect(controller.getSnapshot().activeSessionId).toBe('');
    expect(controller.getSnapshot().draftProjectId).toBe('prj_1');

    // Selecting draft model & sending first message creates session atomically with draftProjectId + first-line title
    await controller.setSessionModel('', 'openai/gpt-5');
    const ok = await controller.sendUserMessage('优化 Core Shell 顶栏与空态\n附第二行补充说明');
    expect(ok).toBe(true);
    expect(createdBodies).toEqual([
      {
        project_id: 'prj_1',
        title: '优化 Core Shell 顶栏与空态',
        active_model: 'openai/gpt-5',
      },
    ]);
    expect(sentUrls).toEqual(['/api/sessions/ses_created_1/messages']);
    expect(controller.getSnapshot().activeSessionId).toBe('ses_created_1');
    expect(controller.getSnapshot().draftProjectId).toBe('');

    // Model switch & pause queue toasts avoid internal terms (TransformMessages / WAL Inbox)
    await controller.setSessionModel('ses_created_1', 'anthropic/claude-sonnet-4-5');
    await controller.toggleSessionPause('ses_created_1');
    await controller.sendUserMessage('队列暂停期间发送的消息');
    const joinedToasts = notifications.join('\n');
    expect(joinedToasts).toContain('已切换至 Claude Sonnet 4.5');
    expect(joinedToasts).not.toContain('TransformMessages');
    expect(joinedToasts).not.toContain('WAL Inbox');

    // Deleting a project clears draftProjectId pointing to it
    controller.startDraftSession('prj_1');
    expect(controller.getSnapshot().draftProjectId).toBe('prj_1');
    await controller.deleteProject('prj_1');
    expect(controller.getSnapshot().draftProjectId).toBe('');
  });

  it('persists session thinking_level, aligns on model switches, syncs SSE clears, and forwards per-turn overrides', async () => {
    const thinkingModels: DTO.GroupedModels = {
      favorites: [],
      providers: [
        {
          provider_id: 'openai',
          provider_name: 'OpenAI',
          models: [
            {
              ref: 'openai/gpt-5',
              provider_id: 'openai',
              spec: {
                provider: 'openai',
                model: 'gpt-5',
                display_name: 'GPT-5',
                wire_api: 'openai-responses',
                context_window: 400000,
                reasoning: true,
                default_thinking: 'medium',
                thinking_level_map: {
                  off: 'none',
                  low: 'low',
                  medium: 'medium',
                  high: 'high',
                  xhigh: 'xhigh',
                },
              },
            },
            {
              ref: 'openai/o4-mini',
              provider_id: 'openai',
              spec: {
                provider: 'openai',
                model: 'o4-mini',
                display_name: 'o4-mini',
                wire_api: 'openai-responses',
                context_window: 200000,
                reasoning: true,
                default_thinking: 'low',
                thinking_level_map: {
                  low: 'low',
                  medium: 'medium',
                },
              },
            },
            {
              ref: 'openai/gpt-4o-mini',
              provider_id: 'openai',
              spec: {
                provider: 'openai',
                model: 'gpt-4o-mini',
                display_name: 'GPT-4o mini',
                wire_api: 'openai-responses',
                context_window: 128000,
                reasoning: false,
                default_thinking: 'off',
              },
            },
          ],
        },
      ],
    };

    let currentSess = makeSession({
      id: 'ses_think',
      active_model: 'openai/gpt-5',
      thinking_level: '',
      version: 1,
    });
    const createdBodies: Record<string, unknown>[] = [];
    const patchBodies: Record<string, unknown>[] = [];
    const sentBodies: Record<string, unknown>[] = [];

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? 'GET';
      if (url === '/api/capabilities') return jsonRes(CAPS, { seq: 1 });
      if (url === '/api/models') return jsonRes(thinkingModels, { seq: 1 });
      if (method === 'GET' && url.startsWith('/api/projects')) return jsonRes(pageBody([]), { seq: 1 });
      if (method === 'GET' && url.startsWith('/api/sessions/ses_think/messages')) {
        return jsonRes(pageBody([]), { seq: 1 });
      }
      if (method === 'GET' && url.startsWith('/api/sessions/ses_think/runs')) {
        return jsonRes(pageBody([]), { seq: 1 });
      }
      if (method === 'GET' && url.startsWith('/api/sessions')) {
        return jsonRes(pageBody([currentSess]), { seq: 1 });
      }
      if (method === 'POST' && url === '/api/sessions') {
        const body = parseBody(init);
        createdBodies.push(body);
        const created = makeSession({
          id: 'ses_draft_created',
          active_model: (body.active_model as string) ?? 'openai/gpt-5',
          thinking_level: (body.thinking_level as DTO.ThinkingLevel | '') ?? '',
          version: 1,
        });
        return jsonRes(created, { status: 201, seq: 10 });
      }
      if (method === 'PATCH' && url === '/api/sessions/ses_think') {
        const body = parseBody(init);
        patchBodies.push(body);
        const baseVersion = Math.max(currentSess.version, Number(body.version) || 0);
        currentSess = {
          ...currentSess,
          active_model:
            body.active_model !== undefined ? (body.active_model as string) : currentSess.active_model,
          thinking_level:
            body.thinking_level !== undefined
              ? (body.thinking_level as DTO.ThinkingLevel | '')
              : currentSess.thinking_level,
          version: baseVersion + 1,
        };
        return jsonRes(currentSess, { seq: 2 + patchBodies.length });
      }
      if (method === 'POST' && url.endsWith('/messages')) {
        const body = parseBody(init);
        sentBodies.push(body);
        return jsonRes(
          {
            event_id: `evt_${sentBodies.length}`,
            idempotency_key: body.idempotency_key,
            session_id: currentSess.id,
            status: 'pending',
            run_id: '',
            deduplicated: false,
          },
          { status: 202, seq: 20 }
        );
      }
      throw new Error(`Unexpected: ${method} ${url}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    const controller = new WorkbenchController();
    stop = controller.start();
    const es = await waitForSSE(0);

    // 1. Live session thinking_level update via PATCH.
    await controller.setSessionThinkingLevel('ses_think', 'xhigh');
    expect(patchBodies[0]).toEqual({ version: 1, thinking_level: 'xhigh' });
    expect(controller.getSnapshot().activeSession.thinkingLevel).toBe('xhigh');

    // 2. Switching to lower-ceiling reasoning model clamps xhigh -> medium atomically in one PATCH.
    await controller.setSessionModel('ses_think', 'openai/o4-mini');
    expect(patchBodies[1]).toEqual({
      version: 2,
      active_model: 'openai/o4-mini',
      thinking_level: 'medium',
    });
    expect(controller.getSnapshot().activeSession.thinkingLevel).toBe('medium');

    // 3. Switching to non-reasoning model clears thinking_level to '' atomically.
    await controller.setSessionModel('ses_think', 'openai/gpt-4o-mini');
    expect(patchBodies[2]).toEqual({
      version: 3,
      active_model: 'openai/gpt-4o-mini',
      thinking_level: '',
    });
    expect(controller.getSnapshot().activeSession.thinkingLevel).toBe('');

    // 4. SSE session.updated syncs thinking_level set & explicit clear.
    es.emit('session.updated', 8, {
      session_id: 'ses_think',
      data: {
        action: 'updated',
        session_id: 'ses_think',
        project_id: 'prj_1',
        parent_session_id: '',
        forked_up_to_seq: 0,
        title: '默认会话',
        active_model: 'openai/gpt-5',
        thinking_level: 'high',
        paused: false,
        archived_at: null,
        version: 5,
        updated_at: '2026-12-13T09:05:00Z',
      },
    });
    expect(controller.getSnapshot().activeSession.thinkingLevel).toBe('high');

    es.emit('session.updated', 9, {
      session_id: 'ses_think',
      data: {
        action: 'updated',
        session_id: 'ses_think',
        project_id: 'prj_1',
        parent_session_id: '',
        forked_up_to_seq: 0,
        title: '默认会话',
        active_model: 'openai/gpt-5',
        thinking_level: '',
        paused: false,
        archived_at: null,
        version: 6,
        updated_at: '2026-12-13T09:06:00Z',
      },
    });
    expect(controller.getSnapshot().activeSession.thinkingLevel).toBe('');

    // 5. Atomic setSessionModelAndThinking switches model & thinking_level in a single PATCH.
    await controller.setSessionModelAndThinking('ses_think', 'openai/o4-mini', 'low');
    expect(patchBodies[3]).toEqual({
      version: 6,
      active_model: 'openai/o4-mini',
      thinking_level: 'low',
    });
    expect(controller.getSnapshot().activeSession.modelId).toBe('openai/o4-mini');
    expect(controller.getSnapshot().activeSession.thinkingLevel).toBe('low');

    // 6. Per-turn thinking_level override forwards cleanly to POST /messages.
    await controller.sendUserMessage('单轮高强度推理', 'send', { thinkingLevel: 'high' });
    expect(sentBodies[0]).toMatchObject({
      text: '单轮高强度推理',
      thinking_level: 'high',
    });

    // 7. Draft session preserves & aligns draftThinkingLevel and sends it on first POST /api/sessions.
    controller.startDraftSession('');
    await controller.setSessionModelAndThinking('', 'openai/gpt-5', 'xhigh');
    expect(controller.getSnapshot().activeSession.modelId).toBe('openai/gpt-5');
    expect(controller.getSnapshot().activeSession.thinkingLevel).toBe('xhigh');
    await controller.setSessionModel('', 'openai/o4-mini');
    expect(controller.getSnapshot().activeSession.thinkingLevel).toBe('medium');

    await controller.sendUserMessage('草稿首条消息');
    expect(createdBodies[0]).toEqual({
      title: '草稿首条消息',
      active_model: 'openai/o4-mini',
      thinking_level: 'medium',
    });
  });

  it('recomputes aligned thinking_level against latest session on 409 conflict retry', async () => {
    const groupedModels: DTO.GroupedModels = {
      favorites: [],
      providers: [
        {
          provider_id: 'openai',
          provider_name: 'OpenAI',
          models: [
            {
              ref: 'openai/gpt-5',
              provider_id: 'openai',
              spec: {
                provider: 'openai',
                wire_api: 'openai-responses',
                model: 'gpt-5',
                display_name: 'GPT-5',
                context_window: 400000,
                reasoning: true,
                default_thinking: 'medium',
                thinking_level_map: {
                  off: 'none',
                  low: 'low',
                  medium: 'medium',
                  high: 'high',
                },
              },
            },
            {
              ref: 'openai/o4-mini',
              provider_id: 'openai',
              spec: {
                provider: 'openai',
                wire_api: 'openai-responses',
                model: 'o4-mini',
                display_name: 'o4-mini',
                context_window: 200000,
                reasoning: true,
                default_thinking: 'medium',
                thinking_level_map: {
                  low: 'low',
                  medium: 'medium',
                },
              },
            },
          ],
        },
      ],
    };
    let serverSession = makeSession({
      id: 'ses_race',
      active_model: 'openai/gpt-5',
      thinking_level: 'high',
      version: 1,
    });
    const patchBodies: Record<string, unknown>[] = [];

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? 'GET';
      if (url === '/api/capabilities') return jsonRes(CAPS, { seq: 1 });
      if (url === '/api/models') return jsonRes(groupedModels, { seq: 1 });
      if (method === 'GET' && url.startsWith('/api/projects')) return jsonRes(pageBody([]), { seq: 1 });
      if (method === 'GET' && url === '/api/sessions/ses_race') {
        return jsonRes(serverSession, { seq: 2 });
      }
      if (method === 'GET' && url.startsWith('/api/sessions/ses_race/messages')) {
        return jsonRes(pageBody([]), { seq: 1 });
      }
      if (method === 'GET' && url.startsWith('/api/sessions/ses_race/runs')) {
        return jsonRes(pageBody([]), { seq: 1 });
      }
      if (method === 'GET' && url.startsWith('/api/sessions')) {
        return jsonRes(pageBody([serverSession]), { seq: 1 });
      }
      if (method === 'PATCH' && url === '/api/sessions/ses_race') {
        const body = parseBody(init);
        patchBodies.push(body);
        if (body.version === 1) {
          // Concurrent client saved thinking_level="low" at version 2.
          serverSession = { ...serverSession, version: 2, thinking_level: 'low' };
          return jsonRes(
            { error: { code: 'conflict', message: 'version mismatch' } },
            { status: 409, seq: 2 }
          );
        }
        serverSession = {
          ...serverSession,
          version: (body.version as number) + 1,
          active_model: (body.active_model as string) ?? serverSession.active_model,
          thinking_level:
            'thinking_level' in body
              ? (body.thinking_level as DTO.ThinkingLevel | '')
              : serverSession.thinking_level,
        };
        return jsonRes(serverSession, { seq: 3 });
      }
      throw new Error(`Unexpected: ${method} ${url}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    const controller = new WorkbenchController();
    stop = controller.start();
    await waitForSSE(0);

    await controller.setSessionModel('ses_race', 'openai/o4-mini');

    // Attempt 1 clamped stale local "high" -> "medium", then hit 409.
    expect(patchBodies[0]).toEqual({
      version: 1,
      active_model: 'openai/o4-mini',
      thinking_level: 'medium',
    });
    // Attempt 2 recomputed against latest server "low" (supported by o4-mini) and preserved it.
    expect(patchBodies[1]).toEqual({
      version: 2,
      active_model: 'openai/o4-mini',
    });
    expect(controller.getSnapshot().activeSession.modelId).toBe('openai/o4-mini');
    expect(controller.getSnapshot().activeSession.thinkingLevel).toBe('low');
  });

  it('coalesces same-frame run.stream deltas via requestAnimationFrame, keeps history refs stable, and flushes immediately on boundaries, session switch, and teardown', async () => {
    const sess1 = makeSession({ id: 'ses_long', title: '长会话流式压测' });
    const sess2 = makeSession({ id: 'ses_other', title: '另一会话', updated_at: '2026-12-13T08:00:00Z' });
    const historyMessages: DTO.Message[] = [];
    for (let i = 1; i <= 42; i++) {
      const isUser = i % 2 === 1;
      historyMessages.push({
        id: `msg_hist_${i}`,
        session_id: 'ses_long',
        seq: i,
        run_id: `run_hist_${Math.ceil(i / 2)}`,
        step_no: isUser ? 0 : 1,
        role: isUser ? 'user' : 'assistant',
        provider: isUser ? undefined : 'anthropic',
        model: isUser ? undefined : 'claude-sonnet-4-5',
        content: isUser
          ? [{ type: 'text', text: `历史提问 #${i}` }]
          : [{ type: 'text', text: `## 历史回答 #${i}\n\n- 要点 ${i}` }],
        usage: null,
        cost: { status: 'unknown', cost_usd: null },
        metadata: {},
        created_at: `2026-12-13T09:${String(Math.floor(i / 2)).padStart(2, '0')}:00Z`,
      });
    }

    let nextRafId = 0;
    const pendingRafs = new Map<number, FrameRequestCallback>();
    const rafSpy = vi.fn((cb: FrameRequestCallback) => {
      const id = ++nextRafId;
      pendingRafs.set(id, cb);
      return id;
    });
    const cancelRafSpy = vi.fn((id: number) => {
      pendingRafs.delete(id);
    });
    vi.stubGlobal('requestAnimationFrame', rafSpy);
    vi.stubGlobal('cancelAnimationFrame', cancelRafSpy);

    const flushFrame = () => {
      const batch = [...pendingRafs.entries()];
      pendingRafs.clear();
      for (const [, cb] of batch) {
        cb(performance.now());
      }
    };

    const emptyUsageTotal: DTO.UsageSummary = {
      tokens: {
        uncached_input_tokens: 0,
        cache_read_tokens: 0,
        cache_write_tokens: 0,
        output_tokens: 0,
        reasoning_tokens: 0,
      },
      cost: { status: 'unknown', cost_usd: null },
      known_cost_usd: 0,
      unknown_cost_count: 0,
      main_cache_read_tokens: 0,
      main_cache_input_tokens: 0,
      main_cache_hit_rate: null,
      call_count: 0,
    };

    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/capabilities') return jsonRes(CAPS, { seq: 50 });
      if (url === '/api/models') return jsonRes(MODELS, { seq: 50 });
      if (url.startsWith('/api/projects')) return jsonRes(pageBody([]), { seq: 50 });
      if (url.startsWith('/api/sessions/ses_long/messages')) {
        return jsonRes(pageBody(historyMessages), { seq: 50 });
      }
      if (url.startsWith('/api/sessions/ses_long/runs')) return jsonRes(pageBody([]), { seq: 50 });
      if (url.startsWith('/api/runs/run_hist_') && url.endsWith('/actions')) {
        return jsonRes({ run_id: 'run_hist', actions: [] }, { seq: 50 });
      }
      if (url.startsWith('/api/sessions/ses_other/messages')) {
        return jsonRes(pageBody([]), { seq: 50 });
      }
      if (url.startsWith('/api/sessions/ses_other/runs')) return jsonRes(pageBody([]), { seq: 50 });
      if (url.startsWith('/api/sessions')) return jsonRes(pageBody([sess1, sess2]), { seq: 50 });
      throw new Error(`Unexpected: ${url}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    const controller = new WorkbenchController();
    stop = controller.start();
    const es = await waitForSSE(0);

    const initialSnap = controller.getSnapshot();
    expect(initialSnap.activeMessages).toHaveLength(42);
    const baselineHistoryRefs = initialSnap.activeMessages.slice();

    const listener = vi.fn();
    const unsubscribe = controller.subscribe(listener);

    // 1. Lifecycle boundary events flush immediately without scheduling rAF.
    es.emit('run.started', 51, {
      session_id: 'ses_long',
      run_id: 'run_stream_1',
      data: {
        run_id: 'run_stream_1',
        session_id: 'ses_long',
        status: 'running',
        current_step: 1,
        epoch: 1,
        usage_total: emptyUsageTotal,
      },
    });
    es.emit('run.step.started', 52, {
      session_id: 'ses_long',
      run_id: 'run_stream_1',
      step_no: 1,
      data: {
        session_id: 'ses_long',
        run_id: 'run_stream_1',
        step_no: 1,
        provider: 'anthropic',
        model: 'claude-sonnet-4-5',
        wire_api: 'anthropic-messages',
      },
    });
    expect(listener).toHaveBeenCalledTimes(2);
    expect(pendingRafs.size).toBe(0);
    const activeSessionBeforeStream = controller.getSnapshot().activeSession;

    // 2. 24 consecutive run.stream deltas in one frame coalesce into a single rAF emit.
    listener.mockClear();
    rafSpy.mockClear();
    let seq = 53;
    for (let i = 0; i < 12; i++) {
      es.emit('run.stream', seq++, {
        session_id: 'ses_long',
        run_id: 'run_stream_1',
        step_no: 1,
        stream: { type: 'thinking_delta', delta: `思${i}` },
      });
    }
    for (let i = 0; i < 12; i++) {
      es.emit('run.stream', seq++, {
        session_id: 'ses_long',
        run_id: 'run_stream_1',
        step_no: 1,
        stream: { type: 'text_delta', delta: `字${i}` },
      });
    }
    // Background session run.stream does not schedule extra emissions either.
    es.emit('run.stream', seq++, {
      session_id: 'ses_other',
      run_id: 'run_bg',
      step_no: 1,
      stream: { type: 'text_delta', delta: 'ignored' },
    });

    expect(listener).toHaveBeenCalledTimes(0);
    expect(rafSpy).toHaveBeenCalledTimes(1);
    expect(pendingRafs.size).toBe(1);

    flushFrame();
    expect(listener).toHaveBeenCalledTimes(1);
    expect(pendingRafs.size).toBe(0);

    const streamedSnap = controller.getSnapshot();
    expect(streamedSnap.activeSession).toBe(activeSessionBeforeStream);
    expect(streamedSnap.activeMessages).toHaveLength(43);
    for (let i = 0; i < 42; i++) {
      expect(streamedSnap.activeMessages[i]).toBe(baselineHistoryRefs[i]);
    }
    expect(streamedSnap.activeMessages[42].thinking?.content).toBe(
      Array.from({ length: 12 }, (_, i) => `思${i}`).join('')
    );
    expect(streamedSnap.activeMessages[42].content).toBe(
      Array.from({ length: 12 }, (_, i) => `字${i}`).join('')
    );

    // 3. Pending rAF is cancelled and immediately flushed on message.appended boundary.
    listener.mockClear();
    cancelRafSpy.mockClear();
    es.emit('run.stream', seq++, {
      session_id: 'ses_long',
      run_id: 'run_stream_1',
      step_no: 1,
      stream: { type: 'text_delta', delta: '尾段' },
    });
    expect(pendingRafs.size).toBe(1);
    expect(listener).toHaveBeenCalledTimes(0);

    es.emit('message.appended', seq++, {
      session_id: 'ses_long',
      run_id: 'run_stream_1',
      step_no: 1,
      data: {
        message_id: 'msg_committed_1',
        session_id: 'ses_long',
        seq: 43,
        run_id: 'run_stream_1',
        step_no: 1,
        role: 'assistant',
        provider: 'anthropic',
        model: 'claude-sonnet-4-5',
        stop_reason: 'stop',
        content: [{ type: 'text', text: '完整落盘回答' }],
        cost: { status: 'unknown', cost_usd: null },
      },
    });
    expect(cancelRafSpy).toHaveBeenCalledTimes(1);
    expect(pendingRafs.size).toBe(0);
    expect(listener).toHaveBeenCalledTimes(1);
    expect(controller.getSnapshot().activeMessages[42].id).toBe('msg_committed_1');
    expect(controller.getSnapshot().activeMessages[42].isStreaming).toBeFalsy();
    for (let i = 0; i < 42; i++) {
      expect(controller.getSnapshot().activeMessages[i]).toBe(baselineHistoryRefs[i]);
    }

    // 4. Pending rAF is cancelled and immediately flushed on action.updated and run.finished.
    es.emit('run.step.started', seq++, {
      session_id: 'ses_long',
      run_id: 'run_stream_1',
      step_no: 2,
      data: {
        session_id: 'ses_long',
        run_id: 'run_stream_1',
        step_no: 2,
        provider: 'anthropic',
        model: 'claude-sonnet-4-5',
        wire_api: 'anthropic-messages',
      },
    });
    const sessionBeforeStep2 = controller.getSnapshot().activeSession;
    es.emit('run.stream', seq++, {
      session_id: 'ses_long',
      run_id: 'run_stream_1',
      step_no: 2,
      stream: { type: 'text_delta', delta: '第二轮前导' },
    });
    expect(pendingRafs.size).toBe(1);

    es.emit('action.updated', seq++, {
      session_id: 'ses_long',
      run_id: 'run_stream_1',
      step_no: 2,
      data: {
        action_id: 'act_step_2',
        action_index: 0,
        tool_use_id: 'tu_2',
        tool_name: 'read',
        side_effect: false,
        state: 'running',
      },
    });
    expect(pendingRafs.size).toBe(0);
    expect(controller.getSnapshot().activeMessages[43].content).toBe('第二轮前导');
    // Unchanged activeSession fields during intermediate tool/step lifecycle keep identical reference (P1-3).
    expect(controller.getSnapshot().activeSession).toBe(sessionBeforeStep2);

    es.emit('run.stream', seq++, {
      session_id: 'ses_long',
      run_id: 'run_stream_1',
      step_no: 2,
      stream: { type: 'text_delta', delta: '待结束' },
    });
    expect(pendingRafs.size).toBe(1);

    es.emit('run.finished', seq++, {
      session_id: 'ses_long',
      run_id: 'run_stream_1',
      data: {
        run_id: 'run_stream_1',
        session_id: 'ses_long',
        status: 'completed',
        current_step: 2,
        epoch: 1,
        usage_total: emptyUsageTotal,
      },
    });
    expect(pendingRafs.size).toBe(0);
    expect(controller.getSnapshot().isRunActive).toBe(false);
    expect(controller.getSnapshot().activeSession).not.toBe(sessionBeforeStep2);
    expect(controller.getSnapshot().activeSession.status).toBe('idle');

    // 5. Pending rAF is cancelled on session switch and flushed cleanly on teardown (zero rAF leak).
    es.emit('run.started', seq++, {
      session_id: 'ses_long',
      run_id: 'run_stream_2',
      data: {
        run_id: 'run_stream_2',
        session_id: 'ses_long',
        status: 'running',
        current_step: 1,
        epoch: 1,
        usage_total: emptyUsageTotal,
      },
    });
    es.emit('run.step.started', seq++, {
      session_id: 'ses_long',
      run_id: 'run_stream_2',
      step_no: 1,
      data: {
        session_id: 'ses_long',
        run_id: 'run_stream_2',
        step_no: 1,
      },
    });
    es.emit('run.stream', seq++, {
      session_id: 'ses_long',
      run_id: 'run_stream_2',
      step_no: 1,
      stream: { type: 'text_delta', delta: '切会话前未刷帧' },
    });
    expect(pendingRafs.size).toBe(1);
    controller.selectSession('ses_other');
    expect(pendingRafs.size).toBe(0);
    expect(controller.getSnapshot().activeSessionId).toBe('ses_other');

    // Switch back and queue another stream frame, then stop() -> flushes and leaves zero pending rAFs.
    controller.selectSession('ses_long');
    es.emit('run.stream', seq++, {
      session_id: 'ses_long',
      run_id: 'run_stream_2',
      step_no: 1,
      stream: { type: 'text_delta', delta: '+销毁前尾帧' },
    });
    expect(pendingRafs.size).toBe(1);
    stop();
    stop = undefined;
    expect(pendingRafs.size).toBe(0);
    expect(controller.getSnapshot().activeMessages.at(-1)?.content).toBe('切会话前未刷帧+销毁前尾帧');
    unsubscribe();
  });

  it('caches committed dialogue messages across draft changes and invalidates only when a message action, tool_result, or model label changes', () => {
    const cache: DialogueMessageCache = new Map();
    const rawUser: DTO.Message = {
      id: 'm_u1',
      session_id: 'ses_cache',
      seq: 1,
      run_id: 'run_1',
      step_no: 0,
      role: 'user',
      content: [{ type: 'text', text: '查看文件' }],
      usage: null,
      cost: { status: 'unknown', cost_usd: null },
      metadata: {},
      created_at: '2026-12-13T10:00:00Z',
    };
    const rawAssistant: DTO.Message = {
      id: 'm_a1',
      session_id: 'ses_cache',
      seq: 2,
      run_id: 'run_1',
      step_no: 1,
      role: 'assistant',
      provider: 'anthropic',
      model: 'claude-sonnet-4-5',
      content: [
        { type: 'text', text: '正在读取' },
        { type: 'tool_use', tool_use_id: 'tu_1', tool_name: 'read', tool_input: { path: 'a.go' } },
      ],
      usage: null,
      cost: { status: 'unknown', cost_usd: null },
      metadata: {},
      created_at: '2026-12-13T10:00:01Z',
    };
    const rawActionRunning = {
      id: 'act_1',
      session_id: 'ses_cache',
      run_id: 'run_1',
      message_id: 'm_a1',
      step_no: 1,
      action_index: 0,
      tool_use_id: 'tu_1',
      tool_name: 'read',
      side_effect: false,
      state: 'running' as const,
    };
    const models = [
      {
        id: 'anthropic/claude-sonnet-4-5',
        label: 'Claude Sonnet 4.5',
        provider: 'anthropic',
        wireProtocol: 'Anthropic Messages',
        contextWindow: '200K',
      },
    ];

    const pass1 = buildDialogueMessages(
      'ses_cache',
      [rawUser, rawAssistant],
      [rawActionRunning],
      [{ session_id: 'ses_cache', run_id: 'run_1', step_no: 2, content: [{ type: 'text', text: 'a' }] }],
      {},
      models,
      cache
    );
    const pass2 = buildDialogueMessages(
      'ses_cache',
      [rawUser, rawAssistant],
      [rawActionRunning],
      [{ session_id: 'ses_cache', run_id: 'run_1', step_no: 2, content: [{ type: 'text', text: 'ab' }] }],
      {},
      models,
      cache
    );
    // Draft change keeps committed user & assistant references identical.
    expect(pass2[0]).toBe(pass1[0]);
    expect(pass2[1]).toBe(pass1[1]);
    expect(pass2[2]).not.toBe(pass1[2]);

    // Updating the action invalidates only the assistant message, leaving user cached.
    const rawActionAccepted = {
      ...rawActionRunning,
      state: 'ACCEPTED' as const,
      result_summary: 'ok',
    };
    const pass3 = buildDialogueMessages(
      'ses_cache',
      [rawUser, rawAssistant],
      [rawActionAccepted],
      [],
      {},
      models,
      cache
    );
    expect(pass3[0]).toBe(pass1[0]);
    expect(pass3[1]).not.toBe(pass1[1]);
    expect(pass3[1].actions?.[0].state).toBe('ACCEPTED');

    // Appending a paired tool_result invalidates only the assistant message.
    const rawToolResult: DTO.Message = {
      id: 'm_tr1',
      session_id: 'ses_cache',
      seq: 3,
      run_id: 'run_1',
      step_no: 1,
      role: 'tool_result',
      content: [{ type: 'tool_result', tool_use_id: 'tu_1', tool_output: 'package main' }],
      usage: null,
      cost: { status: 'unknown', cost_usd: null },
      metadata: {},
      created_at: '2026-12-13T10:00:02Z',
    };
    const pass4 = buildDialogueMessages(
      'ses_cache',
      [rawUser, rawAssistant, rawToolResult],
      [rawActionAccepted],
      [],
      {},
      models,
      cache
    );
    expect(pass4[0]).toBe(pass1[0]);
    expect(pass4[1]).not.toBe(pass3[1]);

    // Updating model display label invalidates only the assistant message.
    const renamedModels = [{ ...models[0], label: 'Claude Sonnet 4.5 (Updated)' }];
    const pass5 = buildDialogueMessages(
      'ses_cache',
      [rawUser, rawAssistant, rawToolResult],
      [rawActionAccepted],
      [],
      {},
      renamedModels,
      cache
    );
    expect(pass5[0]).toBe(pass1[0]);
    expect(pass5[1]).not.toBe(pass4[1]);
    expect(pass5[1].modelLabel).toBe('Claude Sonnet 4.5 (Updated)');
  });

  it('reads latest active session after resync session list resolves so mid-resync switches route followups to /steer and deletions avoid 404', async () => {
    const emptyUsage: DTO.UsageSummary = {
      tokens: {
        uncached_input_tokens: 0,
        cache_read_tokens: 0,
        cache_write_tokens: 0,
        output_tokens: 0,
        reasoning_tokens: 0,
      },
      cost: { status: 'unknown', cost_usd: null },
      known_cost_usd: 0,
      unknown_cost_count: 0,
      main_cache_read_tokens: 0,
      main_cache_input_tokens: 0,
      main_cache_hit_rate: null,
      call_count: 0,
    };
    const sessA = makeSession({ id: 'ses_a', title: '会话 A', updated_at: '2026-04-01T10:01:00Z' });
    const sessB = makeSession({ id: 'ses_b', title: '会话 B', updated_at: '2026-04-01T10:00:00Z' });
    const runningRunB: DTO.Run = {
      id: 'run_b_live',
      session_id: 'ses_b',
      parent_run_id: '',
      tool_profile: 'default',
      status: 'running',
      current_step: 1,
      epoch: 1,
      stop_reason: '',
      error_message: '',
      usage_total: emptyUsage,
      started_at: '2026-04-01T10:01:30Z',
      finished_at: null,
      created_at: '2026-04-01T10:01:30Z',
      updated_at: '2026-04-01T10:01:30Z',
      metadata: {},
    };
    const msgB: DTO.Message = {
      id: 'msg_b_1',
      session_id: 'ses_b',
      seq: 1,
      step_no: 0,
      role: 'user',
      content: [{ type: 'text', text: '正在执行的长任务' }],
      usage: null,
      cost: { status: 'unknown', cost_usd: null },
      created_at: '2026-04-01T10:01:29Z',
      metadata: {},
    };

    let releaseResyncSessions!: () => void;
    const resyncSessionsGate = new Promise<void>((resolve) => {
      releaseResyncSessions = resolve;
    });
    let releaseDeleteResyncSessions!: () => void;
    const deleteResyncSessionsGate = new Promise<void>((resolve) => {
      releaseDeleteResyncSessions = resolve;
    });

    let sessionsCall = 0;
    let deletedA = false;
    const postedUrls: string[] = [];
    const requestedSessionHistoryUrls: string[] = [];

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? 'GET';

      if (url === '/api/capabilities') return jsonRes(CAPS, { seq: 5 });
      if (url === '/api/models') return jsonRes(MODELS, { seq: 5 });
      if (method === 'GET' && url.startsWith('/api/projects')) return jsonRes(pageBody([]), { seq: 5 });
      if (method === 'GET' && url.startsWith('/api/sessions?')) {
        sessionsCall += 1;
        if (sessionsCall === 2) {
          await resyncSessionsGate;
        } else if (sessionsCall === 3) {
          await deleteResyncSessionsGate;
        }
        return jsonRes(pageBody(deletedA ? [sessB] : [sessA, sessB]), { seq: 5 + sessionsCall });
      }
      if (url.startsWith('/api/sessions/ses_a/messages') || url.startsWith('/api/sessions/ses_a/runs')) {
        requestedSessionHistoryUrls.push(url);
        if (deletedA) {
          return jsonRes({ error: { code: 'not_found', message: 'deleted' } }, { status: 404, seq: 9 });
        }
        return jsonRes(pageBody([]), { seq: 5 });
      }
      if (url.startsWith('/api/sessions/ses_b/messages')) {
        requestedSessionHistoryUrls.push(url);
        return jsonRes(pageBody([msgB]), { seq: 7 });
      }
      if (url.startsWith('/api/sessions/ses_b/runs')) {
        requestedSessionHistoryUrls.push(url);
        return jsonRes(pageBody([runningRunB]), { seq: 7 });
      }
      if (url === '/api/runs/run_b_live/actions') {
        return jsonRes({ run_id: 'run_b_live', actions: [] }, { seq: 7 });
      }
      if (method === 'DELETE' && url === '/api/sessions/ses_a') {
        deletedA = true;
        return new Response(null, { status: 204 });
      }
      if (method === 'GET' && url === '/api/inbox/evt_steer_b') {
        return jsonRes(
          {
            event_id: 'evt_steer_b',
            idempotency_key: 'k',
            session_id: 'ses_b',
            run_id: 'run_b_live',
            type: 'steer',
            status: 'claimed',
            created_at: '2026-04-01T10:01:31Z',
            claimed_at: '2026-04-01T10:01:32Z',
            discarded_at: null,
          },
          { seq: 9 }
        );
      }
      if (method === 'POST' && (url.endsWith('/steer') || url.endsWith('/messages'))) {
        postedUrls.push(url);
        return jsonRes(
          {
            event_id: 'evt_steer_b',
            idempotency_key: 'k',
            session_id: 'ses_b',
            run_id: 'run_b_live',
            disposition: 'merged_active_run',
            duplicate: false,
            event_status: 'pending',
          },
          { status: 202, seq: 8 }
        );
      }
      throw new Error(`Unexpected: ${method} ${url}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    const controller = new WorkbenchController();
    stop = controller.start();
    const es1 = await waitForSSE(0);
    expect(controller.getSnapshot().activeSessionId).toBe('ses_a');

    // Trigger resync while on A; keep GET /api/sessions pending
    es1.emit('resync_required', 0, {
      resync: {
        reason: 'cursor_evicted',
        requested_after_seq: 5,
        latest_seq: 7,
        oldest_buffered_seq: 7,
        current_instance_id: defaultInstance,
      },
    });
    await new Promise((r) => setTimeout(r, 0));

    // User switches to running session B while resync session list is in flight
    controller.selectSession('ses_b');
    await vi.waitFor(() => {
      expect(controller.getSnapshot().activeSessionId).toBe('ses_b');
      expect(controller.getSnapshot().isRunActive).toBe(true);
      expect(controller.getSnapshot().activeMessages.map((m) => m.id)).toEqual(['msg_b_1']);
    });

    requestedSessionHistoryUrls.length = 0;
    releaseResyncSessions();
    const es2 = await waitForSSE(1);

    // Resync must load B directly (not stale A), keep B running, and route followup to /steer
    expect(requestedSessionHistoryUrls.some((u) => u.includes('/ses_a/'))).toBe(false);
    expect(controller.getSnapshot().activeSessionId).toBe('ses_b');
    expect(controller.getSnapshot().isRunActive).toBe(true);
    expect(controller.getSnapshot().activeMessages.map((m) => m.id)).toEqual(['msg_b_1']);

    await controller.sendUserMessage('补充要求');
    expect(postedUrls).toEqual(['/api/sessions/ses_b/steer']);

    // Switch back to A, trigger resync, then delete A before GET /api/sessions resolves
    controller.selectSession('ses_a');
    await new Promise((r) => setTimeout(r, 0));
    es2.emit('resync_required', 0, {
      resync: {
        reason: 'cursor_evicted',
        requested_after_seq: 8,
        latest_seq: 9,
        oldest_buffered_seq: 9,
        current_instance_id: defaultInstance,
      },
    });
    await new Promise((r) => setTimeout(r, 0));

    requestedSessionHistoryUrls.length = 0;
    await controller.deleteSession('ses_a');
    releaseDeleteResyncSessions();
    await waitForSSE(2);

    // Must not request deleted session A's history or fail resync with 404
    expect(requestedSessionHistoryUrls.some((u) => u.includes('/ses_a/'))).toBe(false);
    expect(controller.getSnapshot().runtimeConnected).toBe(true);
    expect(controller.getSnapshot().activeSessionId).toBe('ses_b');
  });

  it('reconciles late POST /steer 202 responses that arrive during resync so already-claimed steers never linger', async () => {
    const emptyUsage: DTO.UsageSummary = {
      tokens: {
        uncached_input_tokens: 0,
        cache_read_tokens: 0,
        cache_write_tokens: 0,
        output_tokens: 0,
        reasoning_tokens: 0,
      },
      cost: { status: 'unknown', cost_usd: null },
      known_cost_usd: 0,
      unknown_cost_count: 0,
      main_cache_read_tokens: 0,
      main_cache_input_tokens: 0,
      main_cache_hit_rate: null,
      call_count: 0,
    };
    const sess = makeSession({ id: 'ses_steer_late', title: '迟到插话会话' });
    const runningRun: DTO.Run = {
      id: 'run_live',
      session_id: sess.id,
      parent_run_id: '',
      tool_profile: 'default',
      status: 'running',
      current_step: 1,
      epoch: 1,
      stop_reason: '',
      error_message: '',
      usage_total: emptyUsage,
      started_at: '2026-04-01T10:00:00Z',
      finished_at: null,
      created_at: '2026-04-01T10:00:00Z',
      updated_at: '2026-04-01T10:00:00Z',
      metadata: {},
    };

    let releaseLateSteer!: () => void;
    const lateSteerGate = new Promise<void>((resolve) => {
      releaseLateSteer = resolve;
    });
    let releaseResyncSessions!: () => void;
    const resyncSessionsGate = new Promise<void>((resolve) => {
      releaseResyncSessions = resolve;
    });

    let sessionsCalls = 0;
    let inboxQueries = 0;
    let runCompleted = false;

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? 'GET';

      if (url === '/api/capabilities') return jsonRes(CAPS, { seq: runCompleted ? 20 : 1 });
      if (url === '/api/models') return jsonRes(MODELS, { seq: runCompleted ? 20 : 1 });
      if (method === 'GET' && url.startsWith('/api/projects')) return jsonRes(pageBody([]), { seq: 1 });
      if (method === 'GET' && url.startsWith('/api/sessions?')) {
        sessionsCalls += 1;
        if (sessionsCalls === 2) {
          await resyncSessionsGate;
        }
        return jsonRes(pageBody([sess]), { seq: runCompleted ? 20 : 1 });
      }
      if (url.startsWith(`/api/sessions/${sess.id}/messages`)) {
        return jsonRes(pageBody([]), { seq: runCompleted ? 20 : 1 });
      }
      if (url.startsWith(`/api/sessions/${sess.id}/runs`)) {
        return jsonRes(
          pageBody([{ ...runningRun, status: runCompleted ? 'completed' : 'running' }]),
          { seq: runCompleted ? 20 : 1 }
        );
      }
      if (url === '/api/runs/run_live/actions') {
        return jsonRes({ run_id: 'run_live', actions: [] }, { seq: runCompleted ? 20 : 1 });
      }
      if (method === 'POST' && url === `/api/sessions/${sess.id}/steer`) {
        await lateSteerGate;
        return jsonRes(
          {
            event_id: 'evt_late_claimed',
            idempotency_key: 'k_late',
            session_id: sess.id,
            run_id: 'run_live',
            disposition: 'merged_active_run',
            duplicate: false,
            event_status: 'pending',
          },
          { status: 202, seq: 10 }
        );
      }
      if (method === 'GET' && url === '/api/inbox/evt_late_claimed') {
        inboxQueries += 1;
        return jsonRes(
          {
            event_id: 'evt_late_claimed',
            idempotency_key: 'k_late',
            session_id: sess.id,
            run_id: 'run_live',
            type: 'steer',
            status: 'claimed',
            created_at: '2026-04-01T10:00:05Z',
            claimed_at: '2026-04-01T10:00:06Z',
            discarded_at: null,
          },
          { seq: 20 }
        );
      }
      throw new Error(`Unexpected: ${method} ${url}`);
    });
    vi.stubGlobal('fetch', fetchMock);

    const controller = new WorkbenchController();
    stop = controller.start();
    const es1 = await waitForSSE(0);
    expect(controller.getSnapshot().isRunActive).toBe(true);

    // Start POST /steer (response delayed)
    const steerPromise = controller.sendUserMessage('迟到的插话');
    await new Promise((r) => setTimeout(r, 0));

    // Backend claims steer and completes run, then resync_required triggers before POST /steer resolves
    runCompleted = true;
    es1.emit('resync_required', 0, {
      resync: {
        reason: 'cursor_evicted',
        requested_after_seq: 1,
        latest_seq: 20,
        oldest_buffered_seq: 20,
        current_instance_id: defaultInstance,
      },
    });
    await new Promise((r) => setTimeout(r, 0));

    // Late 202 pending response arrives mid-resync -> adds evt_late_claimed to trackedSteers
    releaseLateSteer();
    await steerPromise;
    expect(controller.getSnapshot().queuedSteers.map((s) => s.id)).toEqual(['evt_late_claimed']);

    // Resync finishes -> must query /api/inbox/evt_late_claimed and clear already-claimed steer
    releaseResyncSessions();
    await waitForSSE(1);
    await new Promise((r) => setTimeout(r, 0));

    expect(inboxQueries).toBe(1);
    expect(controller.getSnapshot().queuedSteers).toEqual([]);
  });
});
