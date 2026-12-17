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

import { ReadOnlyActionGroup } from './ActionBlocks';
import { DialogueView, MessageTurnView, type MessageTurnViewProps } from './DialogueView';
import type { ActionItem } from '../../types/eri';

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

  it('completes final bottom scroll when streaming draft converges via message.appended + run.finished (P1-1)', async () => {
    const instanceId = `eb_conv_${++instanceSeq}`;
    const sessionId = 'ses_conv';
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
    let scrollHeightValue = 1200;
    let scrollTopValue = 900;
    const scrollTopSetter = vi.fn((val: number) => {
      scrollTopValue = Math.min(val, Math.max(0, scrollHeightValue - 300));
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
        run_id: 'run_conv_1',
        data: {
          run_id: 'run_conv_1',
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
        run_id: 'run_conv_1',
        step_no: 1,
        data: { session_id: sessionId, run_id: 'run_conv_1', step_no: 1 },
      });
    });
    raf.flushNextFrame();

    // Frame k: emit text_delta and flush controller rAF -> DialogueView queues frame k+1 scroll rAF (NOT yet run)
    scrollHeightValue = 1600;
    await act(async () => {
      es.emit('run.stream', {
        type: 'run.stream',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:31:01Z',
        session_id: sessionId,
        run_id: 'run_conv_1',
        step_no: 1,
        stream: { type: 'text_delta', delta: '流式前半段正文' },
      });
      raf.flushNextFrame();
    });
    expect(raf.pending.size).toBe(1);

    // Before frame k+1 scroll rAF executes, tail delta + message.appended + run.finished arrive in the same frame
    // and footer + tail content expand scrollHeight to 1950.
    scrollHeightValue = 1950;
    await act(async () => {
      es.emit('run.stream', {
        type: 'run.stream',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:31:02Z',
        session_id: sessionId,
        run_id: 'run_conv_1',
        step_no: 1,
        stream: { type: 'text_delta', delta: '，以及收敛前的最后一行。' },
      });
      es.emit('message.appended', {
        type: 'message.appended',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:31:02Z',
        session_id: sessionId,
        run_id: 'run_conv_1',
        step_no: 1,
        data: {
          id: 'msg_conv_1',
          session_id: sessionId,
          seq: seq,
          run_id: 'run_conv_1',
          step_no: 1,
          role: 'assistant',
          provider: 'deepseek',
          model: 'deepseek-flash',
          stop_reason: 'stop',
          content: [{ type: 'text', text: '流式前半段正文，以及收敛前的最后一行。' }],
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
          metadata: {},
          created_at: '2026-12-17T10:31:02Z',
        },
      });
      es.emit('run.finished', {
        type: 'run.finished',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:31:02Z',
        session_id: sessionId,
        run_id: 'run_conv_1',
        data: {
          run_id: 'run_conv_1',
          session_id: sessionId,
          status: 'completed',
          current_step: 1,
          epoch: 1,
          usage_total: EMPTY_USAGE_TOTAL,
        },
      });
    });

    // Pending scroll rAF must survive message.appended + run.finished and snap to latest 1950 (clamped max 1650).
    expect(raf.pending.size).toBe(1);
    await act(async () => {
      raf.flushNextFrame();
    });
    expect(scrollTopSetter).toHaveBeenLastCalledWith(1950);
    expect(scrollTopValue).toBe(1650);

    // Second run: user scrolls up before convergence -> convergence must NOT pull scrollTop back down.
    await act(async () => {
      es.emit('run.started', {
        type: 'run.started',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:32:00Z',
        session_id: sessionId,
        run_id: 'run_conv_2',
        data: {
          run_id: 'run_conv_2',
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
        timestamp: '2026-12-17T10:32:00Z',
        session_id: sessionId,
        run_id: 'run_conv_2',
        step_no: 1,
        data: { session_id: sessionId, run_id: 'run_conv_2', step_no: 1 },
      });
    });
    raf.flushNextFrame();

    // User scrolls up to read earlier history while streaming
    scrollHeightValue = 2200;
    scrollTopValue = 1100;
    scrollContainer.dispatchEvent(new Event('scroll'));
    scrollTopSetter.mockClear();

    scrollHeightValue = 2400;
    await act(async () => {
      es.emit('message.appended', {
        type: 'message.appended',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:32:02Z',
        session_id: sessionId,
        run_id: 'run_conv_2',
        step_no: 1,
        data: {
          id: 'msg_conv_2',
          session_id: sessionId,
          seq: seq,
          run_id: 'run_conv_2',
          step_no: 1,
          role: 'assistant',
          provider: 'deepseek',
          model: 'deepseek-flash',
          stop_reason: 'stop',
          content: [{ type: 'text', text: '用户已上滚时的收敛回复' }],
          usage: null,
          cost: { status: 'unknown', cost_usd: null },
          metadata: {},
          created_at: '2026-12-17T10:32:02Z',
        },
      });
      es.emit('run.finished', {
        type: 'run.finished',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:32:02Z',
        session_id: sessionId,
        run_id: 'run_conv_2',
        data: {
          run_id: 'run_conv_2',
          session_id: sessionId,
          status: 'completed',
          current_step: 1,
          epoch: 1,
          usage_total: EMPTY_USAGE_TOTAL,
        },
      });
      raf.flushNextFrame();
    });
    expect(scrollTopSetter).not.toHaveBeenCalled();
    expect(scrollTopValue).toBe(1100);
  });

  it('unlocks auto-follow on small upward scroll inside bottom 120px zone and re-locks when scrolling back down (P1-2)', async () => {
    const instanceId = `eb_up120_${++instanceSeq}`;
    const sessionId = 'ses_up120';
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
    let scrollHeightValue = 1850;
    let scrollTopValue = 1550; // exact bottom: 1850 - 300 = 1550
    const scrollTopSetter = vi.fn((val: number) => {
      scrollTopValue = Math.min(val, Math.max(0, scrollHeightValue - 300));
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
        run_id: 'run_up120',
        data: {
          run_id: 'run_up120',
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
        run_id: 'run_up120',
        step_no: 1,
        data: { session_id: sessionId, run_id: 'run_up120', step_no: 1 },
      });
    });
    // Snap to exact bottom so lastScrollTopRef === 1550
    raf.flushNextFrame();
    expect(scrollTopValue).toBe(1550);

    // Queue a pending streaming scroll rAF before the user nudges trackpad up by 50px
    await act(async () => {
      es.emit('run.stream', {
        type: 'run.stream',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:31:01Z',
        session_id: sessionId,
        run_id: 'run_up120',
        step_no: 1,
        stream: { type: 'text_delta', delta: '流式增量 1' },
      });
      raf.flushNextFrame();
    });
    expect(raf.pending.size).toBe(1);
    scrollTopSetter.mockClear();
    raf.cancelAnimationFrame.mockClear();

    // Small upward trackpad scroll: -50px (distanceFromBottom = 50px < 120px)
    scrollTopValue = 1500;
    scrollContainer.dispatchEvent(new Event('scroll'));
    expect(raf.cancelAnimationFrame).toHaveBeenCalled();
    expect(raf.pending.size).toBe(0);

    // Subsequent streaming delta + ResizeObserver must NOT pull user back down
    scrollHeightValue = 2000;
    await act(async () => {
      es.emit('run.stream', {
        type: 'run.stream',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:31:02Z',
        session_id: sessionId,
        run_id: 'run_up120',
        step_no: 1,
        stream: { type: 'text_delta', delta: ' 流式增量 2' },
      });
      raf.flushNextFrame();
    });
    for (const cb of resizeCallbacks) {
      cb([], {} as ResizeObserver);
    }
    expect(raf.pending.size).toBe(0);
    await act(async () => {
      raf.flushNextFrame();
    });
    expect(scrollTopSetter).not.toHaveBeenCalled();
    expect(scrollTopValue).toBe(1500);

    // User scrolls back down into bottom 120px zone (distanceFromBottom = 2000 - 1620 - 300 = 80px)
    scrollTopValue = 1620;
    scrollContainer.dispatchEvent(new Event('scroll'));

    // Next streaming frame resumes auto-follow cleanly
    scrollHeightValue = 2150;
    await act(async () => {
      es.emit('run.stream', {
        type: 'run.stream',
        seq: seq++,
        instance_id: instanceId,
        timestamp: '2026-12-17T10:31:03Z',
        session_id: sessionId,
        run_id: 'run_up120',
        step_no: 1,
        stream: { type: 'text_delta', delta: ' 流式增量 3' },
      });
      raf.flushNextFrame();
    });
    expect(raf.pending.size).toBe(1);
    await act(async () => {
      raf.flushNextFrame();
    });
    expect(scrollTopSetter).toHaveBeenLastCalledWith(2150);
    expect(scrollTopValue).toBe(1850);
  });

  it('keeps historical action turns and ReadOnlyActionGroup at zero re-renders across multi-step tool loops (P1-3)', async () => {
    const instanceId = `eb_tools_${++instanceSeq}`;
    const sessionId = 'ses_tools';
    const history = createLongHistory(sessionId, 22);

    // Augment turn 5 with a second consecutive read-only tool so ReadOnlyActionGroup is rendered in history
    const turn5Msg = history.messages.find((m) => m.id === 'msg_a_5')!;
    turn5Msg.content = [
      turn5Msg.content[0],
      turn5Msg.content[1],
      {
        type: 'tool_use',
        tool_use_id: 'tu_hist_5_b',
        tool_name: 'grep_search',
        tool_input: { pattern: 'handleTurn5' },
      },
      turn5Msg.content[2],
    ];
    history.actions.push({
      id: 'act_hist_5_b',
      session_id: sessionId,
      run_id: 'run_hist_5',
      message_id: 'msg_a_5',
      step_no: 1,
      action_index: 1,
      tool_use_id: 'tu_hist_5_b',
      tool_name: 'grep_search',
      resolved_target: 'handleTurn5',
      args_json: { pattern: 'handleTurn5' },
      side_effect: false,
      state: 'ACCEPTED',
      result_summary: 'found 1 match',
      error_message: '',
      result_content: 'pkg/turn_5.go:1:func handleTurn5() int { return 5 }',
      result_is_error: false,
      result_media: null,
      result_metadata: {},
      blob_path: '',
      edit_diff_ref: '',
      started_at: '2026-12-17T10:00:02Z',
      finished_at: '2026-12-17T10:00:03Z',
      created_at: '2026-12-17T10:00:02Z',
      updated_at: '2026-12-17T10:00:03Z',
    });

    const raf = createManualRafController();
    vi.stubGlobal('fetch', createFetchStub(instanceId, sessionId, history));
    vi.stubGlobal('EventSource', FakeEventSource);
    vi.stubGlobal('requestAnimationFrame', raf.requestAnimationFrame);
    vi.stubGlobal('cancelAnimationFrame', raf.cancelAnimationFrame);

    const turnRenderCounts = new Map<string, number>();
    const memoTurn = MessageTurnView as unknown as {
      type: (props: MessageTurnViewProps) => React.ReactElement;
    };
    const originalTurnFn = memoTurn.type;
    memoTurn.type = function TrackedMessageTurnView(props: MessageTurnViewProps) {
      const key = props.message.renderKey ?? props.message.id;
      turnRenderCounts.set(key, (turnRenderCounts.get(key) ?? 0) + 1);
      return originalTurnFn(props);
    };

    const readOnlyGroupRenderCounts = new Map<string, number>();
    const memoGroup = ReadOnlyActionGroup as unknown as {
      type: (props: { items: ActionItem[] }) => React.ReactElement;
    };
    const originalGroupFn = memoGroup.type;
    memoGroup.type = function TrackedReadOnlyActionGroup(props: { items: ActionItem[] }) {
      const key = props.items.map((item) => item.id).join('-');
      readOnlyGroupRenderCounts.set(key, (readOnlyGroupRenderCounts.get(key) ?? 0) + 1);
      return originalGroupFn(props);
    };

    try {
      await act(async () => {
        root.render(
          <WorkbenchProvider>
            <DialogueView />
          </WorkbenchProvider>
        );
        await flushMicrotasks();
      });

      const es = FakeEventSource.instances.at(-1)!;
      const historyRenderKeys = [...turnRenderCounts.keys()];
      expect(historyRenderKeys).toHaveLength(44);
      const histGroupKey = 'act_hist_5-act_hist_5_b';
      expect(readOnlyGroupRenderCounts.get(histGroupKey)).toBe(1);

      let seq = 101;
      await act(async () => {
        es.emit('run.started', {
          type: 'run.started',
          seq: seq++,
          instance_id: instanceId,
          timestamp: '2026-12-17T10:31:00Z',
          session_id: sessionId,
          run_id: 'run_multi',
          data: {
            run_id: 'run_multi',
            session_id: sessionId,
            status: 'running',
            current_step: 1,
            epoch: 1,
            usage_total: EMPTY_USAGE_TOTAL,
          },
        });
      });

      // Capture baseline immediately after run.started (before step 1, actions, tool_result, step 2).
      const countsAfterRunStarted = new Map(turnRenderCounts);

      // Step 1: stream + action running -> ACCEPTED + assistant & tool_result appended
      await act(async () => {
        es.emit('run.step.started', {
          type: 'run.step.started',
          seq: seq++,
          instance_id: instanceId,
          timestamp: '2026-12-17T10:31:01Z',
          session_id: sessionId,
          run_id: 'run_multi',
          step_no: 1,
          data: {
            session_id: sessionId,
            run_id: 'run_multi',
            step_no: 1,
            provider: 'deepseek',
            model: 'deepseek-flash',
          },
        });
        es.emit('run.stream', {
          type: 'run.stream',
          seq: seq++,
          instance_id: instanceId,
          timestamp: '2026-12-17T10:31:01Z',
          session_id: sessionId,
          run_id: 'run_multi',
          step_no: 1,
          stream: { type: 'text_delta', delta: '先读取目标文件。' },
        });
        raf.flushNextFrame();
      });

      await act(async () => {
        es.emit('action.updated', {
          type: 'action.updated',
          seq: seq++,
          instance_id: instanceId,
          timestamp: '2026-12-17T10:31:02Z',
          session_id: sessionId,
          run_id: 'run_multi',
          step_no: 1,
          data: {
            action_id: 'act_live_1',
            session_id: sessionId,
            run_id: 'run_multi',
            step_no: 1,
            action_index: 0,
            tool_use_id: 'tu_live_1',
            tool_name: 'read',
            resolved_target: 'workspace:pkg/live.go',
            side_effect: false,
            state: 'running',
            result_summary: '',
            error_message: '',
          },
        });
        es.emit('action.updated', {
          type: 'action.updated',
          seq: seq++,
          instance_id: instanceId,
          timestamp: '2026-12-17T10:31:03Z',
          session_id: sessionId,
          run_id: 'run_multi',
          step_no: 1,
          data: {
            action_id: 'act_live_1',
            session_id: sessionId,
            run_id: 'run_multi',
            step_no: 1,
            action_index: 0,
            tool_use_id: 'tu_live_1',
            tool_name: 'read',
            resolved_target: 'workspace:pkg/live.go',
            side_effect: false,
            state: 'ACCEPTED',
            result_summary: 'read pkg/live.go',
            error_message: '',
          },
        });
        es.emit('message.appended', {
          type: 'message.appended',
          seq: seq++,
          instance_id: instanceId,
          timestamp: '2026-12-17T10:31:03Z',
          session_id: sessionId,
          run_id: 'run_multi',
          step_no: 1,
          data: {
            id: 'msg_live_step1',
            session_id: sessionId,
            seq: seq,
            run_id: 'run_multi',
            step_no: 1,
            role: 'assistant',
            provider: 'deepseek',
            model: 'deepseek-flash',
            stop_reason: 'tool_use',
            content: [
              { type: 'text', text: '先读取目标文件。' },
              {
                type: 'tool_use',
                tool_use_id: 'tu_live_1',
                tool_name: 'read',
                tool_input: { path: 'pkg/live.go' },
              },
            ],
            usage: null,
            cost: { status: 'unknown', cost_usd: null },
            metadata: {},
            created_at: '2026-12-17T10:31:03Z',
          },
        });
        es.emit('message.appended', {
          type: 'message.appended',
          seq: seq++,
          instance_id: instanceId,
          timestamp: '2026-12-17T10:31:03Z',
          session_id: sessionId,
          run_id: 'run_multi',
          step_no: 1,
          data: {
            id: 'msg_live_tr1',
            session_id: sessionId,
            seq: seq,
            run_id: 'run_multi',
            step_no: 1,
            role: 'tool_result',
            content: [{ type: 'tool_result', tool_use_id: 'tu_live_1', tool_output: 'package live' }],
            usage: null,
            cost: { status: 'unknown', cost_usd: null },
            metadata: {},
            created_at: '2026-12-17T10:31:03Z',
          },
        });
      });

      // Step 2: stream final answer + append final message
      await act(async () => {
        es.emit('run.step.started', {
          type: 'run.step.started',
          seq: seq++,
          instance_id: instanceId,
          timestamp: '2026-12-17T10:31:04Z',
          session_id: sessionId,
          run_id: 'run_multi',
          step_no: 2,
          data: {
            session_id: sessionId,
            run_id: 'run_multi',
            step_no: 2,
            provider: 'deepseek',
            model: 'deepseek-flash',
          },
        });
        es.emit('run.stream', {
          type: 'run.stream',
          seq: seq++,
          instance_id: instanceId,
          timestamp: '2026-12-17T10:31:04Z',
          session_id: sessionId,
          run_id: 'run_multi',
          step_no: 2,
          stream: { type: 'text_delta', delta: '读取完成，一切正常。' },
        });
        raf.flushNextFrame();
        es.emit('message.appended', {
          type: 'message.appended',
          seq: seq++,
          instance_id: instanceId,
          timestamp: '2026-12-17T10:31:05Z',
          session_id: sessionId,
          run_id: 'run_multi',
          step_no: 2,
          data: {
            id: 'msg_live_step2',
            session_id: sessionId,
            seq: seq,
            run_id: 'run_multi',
            step_no: 2,
            role: 'assistant',
            provider: 'deepseek',
            model: 'deepseek-flash',
            stop_reason: 'stop',
            content: [{ type: 'text', text: '读取完成，一切正常。' }],
            usage: null,
            cost: { status: 'unknown', cost_usd: null },
            metadata: {},
            created_at: '2026-12-17T10:31:05Z',
          },
        });
      });

      // Across all intermediate step/action/message events, ALL 44 historical turns (including action turns 5/10/15/20)
      // must have ZERO re-renders!
      for (const key of historyRenderKeys) {
        expect(turnRenderCounts.get(key)).toBe(countsAfterRunStarted.get(key));
      }

      // Finish run
      await act(async () => {
        es.emit('run.finished', {
          type: 'run.finished',
          seq: seq++,
          instance_id: instanceId,
          timestamp: '2026-12-17T10:31:06Z',
          session_id: sessionId,
          run_id: 'run_multi',
          data: {
            run_id: 'run_multi',
            session_id: sessionId,
            status: 'completed',
            current_step: 2,
            epoch: 1,
            usage_total: EMPTY_USAGE_TOTAL,
          },
        });
      });

      // Historical ReadOnlyActionGroup must have ZERO re-renders across the ENTIRE run lifecycle (including run.started/run.finished).
      expect(readOnlyGroupRenderCounts.get(histGroupKey)).toBe(1);
      // Text-only historical turns stayed at strictly 1 render from initial mount through run.finished.
      expect(turnRenderCounts.get('msg_u_1')).toBe(1);
      expect(turnRenderCounts.get('assistant:run_hist_1:1')).toBe(1);
    } finally {
      memoTurn.type = originalTurnFn;
      memoGroup.type = originalGroupFn;
    }
  });
});
