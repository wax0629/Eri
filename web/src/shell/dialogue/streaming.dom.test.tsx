// @vitest-environment happy-dom
import React, { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type * as DTO from '../../api/types';
import { WorkbenchProvider } from '../../App';
import { EMPTY_GROUPED_MODELS } from '../workbench/defaults';

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

const markdownRenderCounts = new Map<string, number>();

vi.mock('react-markdown', async (importOriginal) => {
  const actual = await importOriginal<typeof import('react-markdown')>();
  const ActualReactMarkdown = actual.default;
  function TrackedReactMarkdown(props: React.ComponentProps<typeof ActualReactMarkdown>) {
    const key = typeof props.children === 'string' ? props.children : '';
    markdownRenderCounts.set(key, (markdownRenderCounts.get(key) ?? 0) + 1);
    return <ActualReactMarkdown {...props} />;
  }
  return {
    ...actual,
    default: TrackedReactMarkdown,
  };
});

import { DialogueView, MessageTurnView, type MessageTurnViewProps } from './DialogueView';

let instanceSeq = 0;

class FakeEventSource extends EventTarget {
  static CLOSED = 2;
  static instances: FakeEventSource[] = [];
  readyState = 1;
  readonly url: string;
  onopen: ((ev: Event) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;

  constructor(url: string) {
    super();
    this.url = url;
    FakeEventSource.instances.push(this);
  }

  emit(type: string, payload: unknown): void {
    this.dispatchEvent(new MessageEvent(type, { data: JSON.stringify(payload) }));
  }

  close(): void {
    this.readyState = FakeEventSource.CLOSED;
  }
}

function jsonResponse(
  body: unknown,
  opts: { status?: number; instanceId?: string; seq?: number } = {}
): Response {
  const { status = 200, instanceId = 'eb_stream', seq = 1 } = opts;
  const headers = {
    'Content-Type': 'application/json',
    'X-Eri-Event-Instance': instanceId,
    'X-Eri-Snapshot-Seq': String(seq),
  };
  return new Response(JSON.stringify(body), { status, headers });
}

function pageBody<T>(items: T[]): DTO.Page<T> {
  return { items, next_marker: '', has_more: false };
}

async function flushMicrotasks(rounds = 14): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await Promise.resolve();
  }
}

function createLongHistory(sessionId: string, pairCount = 22): {
  messages: DTO.Message[];
  actions: DTO.Action[];
  assistantContents: string[];
} {
  const messages: DTO.Message[] = [];
  const actions: DTO.Action[] = [];
  const assistantContents: string[] = [];
  let seq = 1;

  for (let turn = 1; turn <= pairCount; turn++) {
    const runId = `run_hist_${turn}`;
    messages.push({
      id: `msg_u_${turn}`,
      session_id: sessionId,
      seq: seq++,
      run_id: runId,
      step_no: 0,
      role: 'user',
      content: [{ type: 'text', text: `第 ${turn} 轮历史问题：检查 \`module_${turn}.go\`` }],
      usage: null,
      cost: { status: 'unknown', cost_usd: null },
      metadata: {},
      created_at: `2026-12-17T10:${String(turn % 60).padStart(2, '0')}:00Z`,
    });

    const body = [
      `### 第 ${turn} 轮历史结论`,
      '',
      `历史说明段落 ${turn}，包含 **加粗** 与 \`code_${turn}\`。`,
      '',
      '```go',
      `func handleTurn${turn}() int { return ${turn} }`,
      '```',
    ].join('\n');
    assistantContents.push(body);

    const hasTool = turn % 5 === 0;
    const content: DTO.ContentBlock[] = [
      { type: 'thinking', text: `第 ${turn} 轮历史思考摘要` },
      ...(hasTool
        ? [
            {
              type: 'tool_use' as const,
              tool_use_id: `tu_hist_${turn}`,
              tool_name: 'read',
              tool_input: { path: `pkg/turn_${turn}.go` },
            },
          ]
        : []),
      { type: 'text', text: body },
    ];

    messages.push({
      id: `msg_a_${turn}`,
      session_id: sessionId,
      seq: seq++,
      run_id: runId,
      step_no: 1,
      role: 'assistant',
      provider: 'deepseek',
      model: 'deepseek-flash',
      stop_reason: 'stop',
      content,
      usage: null,
      cost: { status: 'unknown', cost_usd: null },
      metadata: {},
      created_at: `2026-12-17T10:${String(turn % 60).padStart(2, '0')}:05Z`,
    });

    if (hasTool) {
      actions.push({
        id: `act_hist_${turn}`,
        session_id: sessionId,
        run_id: runId,
        message_id: `msg_a_${turn}`,
        step_no: 1,
        action_index: 0,
        tool_use_id: `tu_hist_${turn}`,
        tool_name: 'read',
        resolved_target: `workspace:pkg/turn_${turn}.go`,
        args_json: { path: `pkg/turn_${turn}.go` },
        side_effect: false,
        state: 'ACCEPTED',
        result_summary: `read pkg/turn_${turn}.go`,
        error_message: '',
        result_content: `lines: 1-20 / 20\n---\npackage turn${turn}\n`,
        result_is_error: false,
        result_media: null,
        result_metadata: { path: `pkg/turn_${turn}.go`, start_line: '1', end_line: '20', total_lines: '20' },
        blob_path: '',
        edit_diff_ref: '',
        started_at: '2026-12-17T10:00:01Z',
        finished_at: '2026-12-17T10:00:02Z',
        created_at: '2026-12-17T10:00:01Z',
        updated_at: '2026-12-17T10:00:02Z',
      });
    }
  }

  return { messages, actions, assistantContents };
}

function createManualRafController() {
  let nextId = 0;
  const pending = new Map<number, FrameRequestCallback>();
  const requestAnimationFrame = vi.fn((cb: FrameRequestCallback) => {
    const id = ++nextId;
    pending.set(id, cb);
    return id;
  });
  const cancelAnimationFrame = vi.fn((id: number) => {
    pending.delete(id);
  });
  const flushNextFrame = () => {
    const snapshot = [...pending.entries()];
    pending.clear();
    for (const [, cb] of snapshot) {
      cb(performance.now());
    }
  };
  return { pending, requestAnimationFrame, cancelAnimationFrame, flushNextFrame };
}

function createFetchStub(
  instanceId: string,
  sessionId: string,
  history: ReturnType<typeof createLongHistory>
) {
  const session: DTO.Session = {
    id: sessionId,
    project_id: '',
    parent_session_id: '',
    forked_up_to_seq: 0,
    title: '长会话流式性能回归',
    active_model: 'deepseek/deepseek-flash',
    thinking_level: '',
    paused: false,
    archived_at: null,
    version: 1,
    metadata: {},
    created_at: '2026-12-17T10:00:00Z',
    updated_at: '2026-12-17T10:30:00Z',
  };
  const actionsByRun = new Map<string, DTO.Action[]>();
  for (const act of history.actions) {
    const list = actionsByRun.get(act.run_id) ?? [];
    list.push(act);
    actionsByRun.set(act.run_id, list);
  }

  return vi.fn(async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'http://127.0.0.1:8080');
    if (url.pathname === '/api/capabilities') {
      return jsonResponse(
        { version: '0.1.0', webui_embedded: false, modules: ['core'], packs: [] },
        { instanceId, seq: 100 }
      );
    }
    if (url.pathname === '/api/models') {
      return jsonResponse(EMPTY_GROUPED_MODELS, { instanceId, seq: 100 });
    }
    if (url.pathname === '/api/projects') {
      return jsonResponse(pageBody([]), { instanceId, seq: 100 });
    }
    if (url.pathname === '/api/sessions') {
      return jsonResponse(pageBody([session]), { instanceId, seq: 100 });
    }
    if (url.pathname === `/api/sessions/${sessionId}/messages`) {
      return jsonResponse(pageBody(history.messages), { instanceId, seq: 100 });
    }
    if (url.pathname === `/api/sessions/${sessionId}/runs`) {
      return jsonResponse(pageBody([]), { instanceId, seq: 100 });
    }
    if (url.pathname.startsWith('/api/runs/') && url.pathname.endsWith('/actions')) {
      const runId = url.pathname.split('/')[3];
      return jsonResponse(
        { run_id: runId, actions: actionsByRun.get(runId) ?? [] },
        { instanceId, seq: 100 }
      );
    }
    return jsonResponse(
      { error: { code: 'not_found', message: url.pathname } },
      { status: 404, instanceId, seq: 100 }
    );
  });
}

const EMPTY_USAGE_TOTAL: DTO.UsageSummary = {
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

let container: HTMLDivElement;
let root: Root;
let resizeCallbacks: ResizeObserverCallback[] = [];

beforeEach(() => {
  markdownRenderCounts.clear();
  FakeEventSource.instances = [];
  resizeCallbacks = [];
  container = document.createElement('div');
  document.body.appendChild(container);
  root = createRoot(container);
  vi.stubGlobal(
    'ResizeObserver',
    class {
      private cb: ResizeObserverCallback;
      constructor(cb: ResizeObserverCallback) {
        this.cb = cb;
        resizeCallbacks.push(cb);
      }
      observe() {}
      unobserve() {}
      disconnect() {
        resizeCallbacks = resizeCallbacks.filter((item) => item !== this.cb);
      }
    }
  );
});

afterEach(async () => {
  await act(async () => {
    root.unmount();
  });
  container.remove();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe('Long-session streaming render isolation and rAF scroll coalescing (#164)', () => {
  it('renders 44 committed history messages once with zero MarkdownContent re-parses during high-frequency streaming and keeps .eri-run-ring mounted', async () => {
    const instanceId = `eb_stream_dom_${++instanceSeq}`;
    const sessionId = 'ses_long_44';
    const history = createLongHistory(sessionId, 22);
    const raf = createManualRafController();

    vi.stubGlobal('fetch', createFetchStub(instanceId, sessionId, history));
    vi.stubGlobal('EventSource', FakeEventSource);
    vi.stubGlobal('requestAnimationFrame', raf.requestAnimationFrame);
    vi.stubGlobal('cancelAnimationFrame', raf.cancelAnimationFrame);

    await act(async () => {
      root.render(
        <WorkbenchProvider>
          <DialogueView />
        </WorkbenchProvider>
      );
      await flushMicrotasks();
    });

    const initialArticles = Array.from(container.querySelectorAll('article'));
    expect(initialArticles).toHaveLength(44);
    for (const content of history.assistantContents) {
      expect(markdownRenderCounts.get(content)).toBe(1);
    }

    const es = FakeEventSource.instances.at(-1)!;
    expect(es).toBeDefined();

    // Start run & step
    let seq = 101;
    await act(async () => {
      es.emit('run.started', {
        type: 'run.started',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:31:00Z',
        session_id: sessionId,
        run_id: 'run_live',
        data: {
          run_id: 'run_live',
          session_id: sessionId,
          status: 'running',
          current_step: 1,
          epoch: 1,
          usage_total: EMPTY_USAGE_TOTAL,
        },
      });
      es.emit('run.step.started', {
        type: 'run.step.started',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:31:00Z',
        session_id: sessionId,
        run_id: 'run_live',
        step_no: 1,
        data: {
          session_id: sessionId,
          run_id: 'run_live',
          step_no: 1,
          provider: 'deepseek',
          model: 'deepseek-flash',
          wire_api: 'openai-completions',
        },
      });
    });

    const ringElBefore = container.querySelector('.eri-run-ring');
    expect(ringElBefore).toBeTruthy();

    // Frame 1 & 2: burst 30 thinking_delta tokens (15 per frame)
    for (let frame = 0; frame < 2; frame++) {
      await act(async () => {
        for (let t = 0; t < 15; t++) {
          es.emit('run.stream', {
            type: 'run.stream',
            seq: seq++,
            instance_id: instanceId,
            timestamp: '2026-12-17T10:31:01Z',
            session_id: sessionId,
            run_id: 'run_live',
            step_no: 1,
            stream: { type: 'thinking_delta', delta: `思考片段${frame}_${t} ` },
          });
        }
        raf.flushNextFrame();
      });
    }

    const fullThinking = Array.from({ length: 2 }, (_, frame) =>
      Array.from({ length: 15 }, (_, t) => `思考片段${frame}_${t} `).join('')
    ).join('');
    expect(markdownRenderCounts.get(fullThinking)).toBe(1);

    // Frames 3..6: burst 60 text_delta tokens (15 per frame)
    for (let frame = 0; frame < 4; frame++) {
      await act(async () => {
        for (let t = 0; t < 15; t++) {
          es.emit('run.stream', {
            type: 'run.stream',
            seq: seq++,
            instance_id: instanceId,
            timestamp: '2026-12-17T10:31:02Z',
            session_id: sessionId,
            run_id: 'run_live',
            step_no: 1,
            stream: { type: 'text_delta', delta: `流式正文${frame}_${t} ` },
          });
        }
        raf.flushNextFrame();
      });
    }

    // Every historical assistant MarkdownContent must still have exactly 1 render (ZERO re-parses)!
    for (const content of history.assistantContents) {
      expect(markdownRenderCounts.get(content)).toBe(1);
    }
    // Completed thinking block inside the active draft must NOT re-parse during the 4 text-only frames!
    expect(markdownRenderCounts.get(fullThinking)).toBe(1);

    // Every historical <article> DOM node and the .eri-run-ring SVG stayed continuously mounted.
    const streamingArticles = Array.from(container.querySelectorAll('article'));
    expect(streamingArticles).toHaveLength(45);
    for (let i = 0; i < 44; i++) {
      expect(streamingArticles[i]).toBe(initialArticles[i]);
    }
    expect(streamingArticles[44].getAttribute('data-streaming')).toBe('true');
    expect(container.querySelector('.eri-run-ring')).toBe(ringElBefore);

    // Authoritative convergence on message.appended + run.finished
    await act(async () => {
      es.emit('message.appended', {
        type: 'message.appended',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:31:03Z',
        session_id: sessionId,
        run_id: 'run_live',
        step_no: 1,
        data: {
          message_id: 'msg_final_45',
          session_id: sessionId,
          seq: 45,
          run_id: 'run_live',
          step_no: 1,
          role: 'assistant',
          provider: 'deepseek',
          model: 'deepseek-flash',
          stop_reason: 'stop',
          content: [
            { type: 'thinking', text: fullThinking },
            { type: 'text', text: '最终落盘正文。' },
          ],
          cost: { status: 'unknown', cost_usd: null },
        },
      });
      es.emit('run.finished', {
        type: 'run.finished',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:31:03Z',
        session_id: sessionId,
        run_id: 'run_live',
        data: {
          run_id: 'run_live',
          session_id: sessionId,
          status: 'completed',
          current_step: 1,
          epoch: 1,
          usage_total: EMPTY_USAGE_TOTAL,
        },
      });
    });

    // Historical messages still have zero re-parses even after convergence!
    for (const content of history.assistantContents) {
      expect(markdownRenderCounts.get(content)).toBe(1);
    }
    expect(container.querySelector('.eri-run-ring')).toBeNull();
    expect(container.querySelector('article[data-streaming="true"]')).toBeNull();
    expect(container.textContent).toContain('最终落盘正文。');
  });

  it('guarantees zero MessageTurnView re-renders for all 44 committed history turns inside real WorkbenchProvider + DialogueView while streaming', async () => {
    const instanceId = `eb_prof_${++instanceSeq}`;
    const sessionId = 'ses_prof_44';
    const history = createLongHistory(sessionId, 22);
    const raf = createManualRafController();

    vi.stubGlobal('fetch', createFetchStub(instanceId, sessionId, history));
    vi.stubGlobal('EventSource', FakeEventSource);
    vi.stubGlobal('requestAnimationFrame', raf.requestAnimationFrame);
    vi.stubGlobal('cancelAnimationFrame', raf.cancelAnimationFrame);

    const turnRenderCounts = new Map<string, number>();
    const memoWrapper = MessageTurnView as unknown as {
      type: (props: MessageTurnViewProps) => React.ReactNode;
    };
    const originalRender = memoWrapper.type;
    vi.spyOn(memoWrapper, 'type').mockImplementation((props: MessageTurnViewProps) => {
      const id = props.message.renderKey ?? props.message.id;
      turnRenderCounts.set(id, (turnRenderCounts.get(id) ?? 0) + 1);
      return originalRender(props);
    });

    await act(async () => {
      root.render(
        <WorkbenchProvider>
          <DialogueView />
        </WorkbenchProvider>
      );
      await flushMicrotasks();
    });

    const es = FakeEventSource.instances.at(-1)!;
    const historyRenderKeys = Array.from({ length: 22 }, (_, i) => [
      `msg_u_${i + 1}`,
      `assistant:run_hist_${i + 1}:1`,
    ]).flat();
    expect(historyRenderKeys).toHaveLength(44);
    for (const key of historyRenderKeys) {
      expect(turnRenderCounts.get(key)).toBe(1);
    }

    let seq = 101;
    await act(async () => {
      es.emit('run.started', {
        type: 'run.started',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:31:00Z',
        session_id: sessionId,
        run_id: 'run_prof',
        data: {
          run_id: 'run_prof',
          session_id: sessionId,
          status: 'running',
          current_step: 1,
          epoch: 1,
          usage_total: EMPTY_USAGE_TOTAL,
        },
      });
      es.emit('run.step.started', {
        type: 'run.step.started',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:31:00Z',
        session_id: sessionId,
        run_id: 'run_prof',
        step_no: 1,
        data: {
          session_id: sessionId,
          run_id: 'run_prof',
          step_no: 1,
          provider: 'deepseek',
          model: 'deepseek-flash',
        },
      });
    });

    // Snapshot render counts right after run.started + run.step.started (before streaming deltas begin)
    const countsBeforeStreaming = new Map(turnRenderCounts);
    expect(turnRenderCounts.get('assistant:run_prof:1')).toBe(1);

    // Stream 120 deltas across 12 animation frames (10 deltas/frame)
    for (let frame = 0; frame < 12; frame++) {
      await act(async () => {
        for (let i = 0; i < 10; i++) {
          es.emit('run.stream', {
            type: 'run.stream',
            seq: seq++,
            instance_id: instanceId,
            timestamp: '2026-12-17T10:31:01Z',
            session_id: sessionId,
            run_id: 'run_prof',
            step_no: 1,
            stream: { type: 'text_delta', delta: `tok-${frame}-${i} ` },
          });
        }
        // Flush controller rAF (commits React render) + DialogueView scroll rAF
        raf.flushNextFrame();
        raf.flushNextFrame();
      });
    }

    // All 44 committed historical MessageTurnView instances (including action-bearing turns)
    // must have ZERO re-renders across all 120 streaming deltas / 12 frames!
    for (const key of historyRenderKeys) {
      expect(turnRenderCounts.get(key)).toBe(countsBeforeStreaming.get(key));
    }
    // Text-only historical turns stayed at strictly 1 render from initial mount through the entire run!
    expect(turnRenderCounts.get('msg_u_1')).toBe(1);
    expect(turnRenderCounts.get('assistant:run_hist_1:1')).toBe(1);
    // Only the active streaming draft incremented once per flushed frame (1 initial + 12 frames = 13).
    expect(turnRenderCounts.get('assistant:run_prof:1')).toBe(13);
  });

  it('coalesces streaming scroll-follow to a single requestAnimationFrame and cancels pending scroll on unmount', async () => {
    const instanceId = `eb_scroll_${++instanceSeq}`;
    const sessionId = 'ses_scroll';
    const history = createLongHistory(sessionId, 4);
    const raf = createManualRafController();

    vi.stubGlobal('fetch', createFetchStub(instanceId, sessionId, history));
    vi.stubGlobal('EventSource', FakeEventSource);
    vi.stubGlobal('requestAnimationFrame', raf.requestAnimationFrame);
    vi.stubGlobal('cancelAnimationFrame', raf.cancelAnimationFrame);

    await act(async () => {
      root.render(
        <WorkbenchProvider>
          <DialogueView />
        </WorkbenchProvider>
      );
      await flushMicrotasks();
    });

    const scrollContainer = container.querySelector('.overflow-y-auto.flex-1') as HTMLDivElement;
    expect(scrollContainer).toBeTruthy();

    let scrollHeightValue = 1200;
    let scrollTopValue = 900;
    const scrollTopSetter = vi.fn((val: number) => {
      scrollTopValue = val;
    });
    Object.defineProperty(scrollContainer, 'clientHeight', { configurable: true, get: () => 300 });
    Object.defineProperty(scrollContainer, 'scrollHeight', {
      configurable: true,
      get: () => scrollHeightValue,
    });
    Object.defineProperty(scrollContainer, 'scrollTop', {
      configurable: true,
      get: () => scrollTopValue,
      set: scrollTopSetter,
    });
    scrollContainer.scrollTo = vi.fn();

    const es = FakeEventSource.instances.at(-1)!;
    let seq = 101;
    await act(async () => {
      es.emit('run.started', {
        type: 'run.started',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:31:00Z',
        session_id: sessionId,
        run_id: 'run_scroll',
        data: {
          run_id: 'run_scroll',
          session_id: sessionId,
          status: 'running',
          current_step: 1,
          epoch: 1,
          usage_total: EMPTY_USAGE_TOTAL,
        },
      });
      es.emit('run.step.started', {
        type: 'run.step.started',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:31:00Z',
        session_id: sessionId,
        run_id: 'run_scroll',
        step_no: 1,
        data: { session_id: sessionId, run_id: 'run_scroll', step_no: 1 },
      });
    });
    // Drain the initial step-start scroll rAF (scheduled in DialogueView useEffect) before measuring streaming coalescing.
    raf.flushNextFrame();

    scrollTopSetter.mockClear();
    raf.requestAnimationFrame.mockClear();
    raf.cancelAnimationFrame.mockClear();

    // Flush controller stream frame -> DialogueView schedules ONE scroll rAF (does NOT synchronously set scrollTop)
    scrollHeightValue = 1600;
    await act(async () => {
      es.emit('run.stream', {
        type: 'run.stream',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:31:01Z',
        session_id: sessionId,
        run_id: 'run_scroll',
        step_no: 1,
        stream: { type: 'text_delta', delta: '第一段增高内容' },
      });
      // First flush executes controller's rAF, which renders DialogueView and schedules scroll rAF
      raf.flushNextFrame();
    });

    // ResizeObserver firing before scroll rAF runs must coalesce into the same pending rAF
    const pendingBeforeResize = raf.pending.size;
    expect(pendingBeforeResize).toBe(1);
    expect(scrollTopSetter).not.toHaveBeenCalled();

    scrollHeightValue = 1850;
    for (const cb of resizeCallbacks) {
      cb([], {} as ResizeObserver);
    }
    expect(raf.pending.size).toBe(1);
    expect(scrollTopSetter).not.toHaveBeenCalled();

    // Executing the coalesced scroll rAF updates scrollTop once to the latest scrollHeight
    await act(async () => {
      raf.flushNextFrame();
    });
    expect(scrollTopSetter).toHaveBeenCalledTimes(1);
    expect(scrollTopValue).toBe(1850);

    // Downward scroll event while content jumps >120px must NOT unlock auto-follow,
    // whereas upward user scroll must unlock auto-follow and cancel any pending scroll rAF.
    scrollHeightValue = 2200;
    scrollTopValue = 1860;
    scrollContainer.dispatchEvent(new Event('scroll'));
    for (const cb of resizeCallbacks) {
      cb([], {} as ResizeObserver);
    }
    expect(raf.pending.size).toBe(1);

    scrollTopValue = 1200;
    scrollContainer.dispatchEvent(new Event('scroll'));
    expect(raf.pending.size).toBe(0);
    expect(raf.cancelAnimationFrame).toHaveBeenCalled();

    // Subsequent resize while user is reading history scrolled up must NOT re-schedule scroll
    scrollHeightValue = 2350;
    for (const cb of resizeCallbacks) {
      cb([], {} as ResizeObserver);
    }
    expect(raf.pending.size).toBe(0);

    // Scrolling back near bottom re-enables auto-follow; unmount cancels any pending scroll rAF
    scrollTopValue = 2000;
    scrollContainer.dispatchEvent(new Event('scroll'));
    scrollHeightValue = 2450;
    for (const cb of resizeCallbacks) {
      cb([], {} as ResizeObserver);
    }
    expect(raf.pending.size).toBe(1);

    await act(async () => {
      root.unmount();
    });
    expect(raf.pending.size).toBe(0);
    expect(raf.cancelAnimationFrame).toHaveBeenCalled();
  });
});
