// @vitest-environment happy-dom
import { readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { act, useState } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { InspectorApi, TelemetryCallDetailResponse, TelemetryUsageBuckets, TelemetryUsageResponse } from '../../api/inspector';
import type { TaskOutput, TaskSnapshot } from '../../api/tasks';
import type * as DTO from '../../api/types';
import { AppShell } from '../../shell/AppShell';
import { DEFAULT_SIDEBAR_PREFS, EMPTY_DRAFT_SESSION, EMPTY_GROUPED_MODELS } from '../../shell/workbench/defaults';
import { WorkbenchStateContext, type WorkbenchStateContextValue } from '../../types/eri';
import { codingPack } from '../coding';
import { inspectorPack } from './index';
import { InspectorPanel } from './InspectorPanel';
import type { TasksApi } from './TasksSection';
import type { TraceApi } from './TraceSection';

vi.mock('../../shell/LeftNav', () => ({ LeftNav: () => null }));
vi.mock('../../shell/SettingsModal', async (importOriginal) => ({ ...(await importOriginal<Record<string, unknown>>()), SettingsModal: () => null }));
vi.mock('../../shell/dialogue/DialogueView', () => ({ DialogueView: () => <div data-testid="dialogue-stage">dialogue</div> }));

const flush = () => act(async () => { for (let i = 0; i < 4; i += 1) await Promise.resolve(); });

const makeContext = (overrides: Partial<WorkbenchStateContextValue> = {}): WorkbenchStateContextValue => {
  const session = { ...EMPTY_DRAFT_SESSION, id: 'ses_ins', projectId: 'prj_ins', title: '观测测试会话' };
  return {
    theme: 'light', setTheme: vi.fn(), toggleTheme: vi.fn(), models: [], groupedModels: EMPTY_GROUPED_MODELS, projects: [],
    sessions: [session], activeSessionId: session.id, activeSession: session, draftProjectId: '',
    selectSession: vi.fn(), setSessionModel: vi.fn(), inboxPausedBySession: {}, toggleSessionPause: vi.fn(),
    messagesBySession: {}, activeMessages: [], isRunActive: false, isRunPaused: false, runStateBySession: {},
    queuedSteers: [], cancelQueuedSteer: vi.fn(), flushQueuedSteerNow: vi.fn(), abortActiveRun: vi.fn(),
    resumeActiveRun: vi.fn(), sendUserMessage: vi.fn(), forkSessionFromStep: vi.fn(),
    packs: [codingPack, inspectorPack], enabledPacks: { coding: true, inspector: true, automation: false },
    togglePack: vi.fn(), applyPackPreset: vi.fn(), sidebarPrefs: DEFAULT_SIDEBAR_PREFS,
    setSidebarViewVisible: vi.fn(), moveSidebarView: vi.fn(), rightSidebarCollapsed: true, setRightSidebarCollapsed: vi.fn(),
    activeSidebarTabId: 'files', setActiveSidebarTabId: vi.fn(), focusedDiffActionId: null, focusedFilePath: null,
    inspectActionInFiles: vi.fn(), activeStageMode: 'dialogue', setActiveStageMode: vi.fn(),
    settingsOpen: false, settingsInitialTab: 'models', openSettings: vi.fn(), closeSettings: vi.fn(),
    runtimeCapabilities: { version: '0.4.0', webui_embedded: false, modules: ['core', 'pkg/modules/workspace', 'pkg/modules/telemetry'], packs: [] },
    runtimeConnected: true, toastMessage: null, notify: vi.fn(), ...overrides,
  };
};

const BUCKET_UNREPORTED: TelemetryUsageBuckets = { uncached_input_tokens: 1200, cache_read_tokens: 0, cache_write_tokens: 300, output_tokens: 450, reasoning_tokens: 150, has_cache_breakdown: false };
const makeUsage = (overrides: Partial<TelemetryUsageResponse> = {}): TelemetryUsageResponse => ({
  scope: 'session', session_id: 'ses_ins', window: 'all', total_calls: 2, usage: BUCKET_UNREPORTED,
  known_cost_usd: 0, exact_cost_calls: 0, estimated_cost_calls: 0, unknown_cost_calls: 2,
  by_purpose: [
    { purpose: 'main', calls: 1, usage: BUCKET_UNREPORTED, known_cost_usd: 0, exact_cost_calls: 0, estimated_cost_calls: 0, unknown_cost_calls: 1 },
    { purpose: 'compaction', calls: 1, usage: BUCKET_UNREPORTED, known_cost_usd: 0, exact_cost_calls: 0, estimated_cost_calls: 0, unknown_cost_calls: 1 },
  ],
  by_model: [{ provider: 'openai', model: 'gpt-5', calls: 2, usage: BUCKET_UNREPORTED, known_cost_usd: 0, exact_cost_calls: 0, estimated_cost_calls: 0, unknown_cost_calls: 2 }],
  storage: { detail_capture_enabled: true, total_calls: 2, unique_chunks: 6, unique_chunk_bytes: 4096, total_manifest_blocks: 8, total_reused_blocks: 4, total_logical_bytes: 8192, total_reused_bytes: 4096 },
  ...overrides,
});
const makeAction = (overrides: Partial<DTO.Action>): DTO.Action => ({
  id: 'act_1', run_id: 'run_trace_1', session_id: 'ses_ins', message_id: 'm_1', step_no: 1, action_index: 0,
  tool_use_id: 'tu_1', tool_name: 'read', resolved_target: 'README.md', args_json: {}, side_effect: false, state: 'ACCEPTED',
  result_summary: '', error_message: '', result_content: '', result_is_error: false, result_media: null, result_metadata: {},
  blob_path: '', edit_diff_ref: '', started_at: '2026-12-29T10:00:01.000Z', finished_at: '2026-12-29T10:00:01.120Z',
  created_at: '2026-12-29T10:00:01.000Z', updated_at: '2026-12-29T10:00:01.120Z', ...overrides,
});

describe('Slice 3C Inspector panel & TopBar on-demand entry', () => {
  let container: HTMLDivElement;
  let root: Root;
  const click = (sel: string) => act(async () => (container.querySelector(sel) as HTMLButtonElement).click());
  const text = (sel: string) => container.querySelector(sel)?.textContent;

  beforeEach(() => {
    (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
    container = document.createElement('div');
    document.body.appendChild(container);
    root = createRoot(container);
  });
  afterEach(() => { act(() => root.unmount()); container.remove(); });

  it('keeps zero right-sidebar DOM initially, opens Inspector directly from TopBar, and keeps @pierre/shiki out of inspector bundle', async () => {
    const idxSrc = readFileSync(resolve(dirname(fileURLToPath(import.meta.url)), 'index.tsx'), 'utf8');
    expect(idxSrc).toContain("import('./InspectorPanel')");
    expect(idxSrc).not.toMatch(/@pierre\/|shiki/);

    function ShellHarness() {
      const [collapsed, setCollapsed] = useState(true);
      const [tabId, setTabId] = useState<string | null>('files');
      return (
        <WorkbenchStateContext.Provider value={makeContext({
          rightSidebarCollapsed: collapsed, setRightSidebarCollapsed: setCollapsed, activeSidebarTabId: tabId, setActiveSidebarTabId: setTabId,
          packs: [
            { ...codingPack, sidebarViews: [{ id: 'files', title: 'Files', render: () => <div>FILES_VIEW</div> }] },
            { ...inspectorPack, sidebarViews: [{ id: 'inspector', title: 'Inspector', render: () => <div data-testid="mounted-inspector">INSPECTOR_VIEW</div> }] },
          ],
        })}><AppShell /></WorkbenchStateContext.Provider>
      );
    }

    await act(async () => root.render(<ShellHarness />));
    expect(container.querySelector('[aria-label="侧栏视图"]')).toBeNull();
    expect(container.querySelector('[data-testid="topbar-sidebar-open-files"]')).not.toBeNull();
    await click('[data-testid="topbar-sidebar-open-inspector"]');
    expect(container.querySelector('[aria-label="侧栏视图"]')).not.toBeNull();
    expect(text('[data-testid="mounted-inspector"]')).toBe('INSPECTOR_VIEW');
    expect(container.textContent).not.toContain('FILES_VIEW');
  });

  it('renders Usage 5-bucket tokens, unreported cache hit rate, isolated unknown cost, and switches scope/window', async () => {
    const getUsage = vi.fn(async (q) => makeUsage({
      scope: q.scope ?? 'session', window: q.window ?? 'all',
      usage: q.scope === 'global' ? { uncached_input_tokens: 200, cache_read_tokens: 800, cache_write_tokens: 0, output_tokens: 100, reasoning_tokens: 0, has_cache_breakdown: true } : BUCKET_UNREPORTED,
      known_cost_usd: q.scope === 'global' ? 0.025 : 0, exact_cost_calls: q.scope === 'global' ? 1 : 0, unknown_cost_calls: q.scope === 'global' ? 0 : 2,
    }));
    const client: InspectorApi = { getUsage, listCalls: vi.fn(async () => ({ detail_capture_enabled: true, items: [], has_more: false })), getCallDetail: vi.fn(), getCallRaw: vi.fn() };
    await act(async () => root.render(<WorkbenchStateContext.Provider value={makeContext()}><InspectorPanel inspectorClient={client} defaultExpanded={{ usage: true, context: false, trace: false, tasks: false }} /></WorkbenchStateContext.Provider>));
    await flush();

    expect(text('[data-testid="usage-cache-hit-rate"]')).toBe('未上报');
    expect(text('[data-testid="usage-cost-value"]')).toBe('费用未知');
    expect(text('[data-testid="usage-unknown-cost-notice"]')).toContain('2 次未知费用调用');

    await click('[data-testid="usage-scope-global"]');
    await flush();
    await click('[data-testid="usage-window-7d"]');
    await flush();
    expect(getUsage).toHaveBeenLastCalledWith({ scope: 'global', session_id: undefined, project_id: undefined, window: '7d' }, expect.any(AbortSignal));
    expect(text('[data-testid="usage-cache-hit-rate"]')).toBe('80.0%');
    expect(text('[data-testid="usage-cost-value"]')).toBe('$0.025');
  });

  it('renders Context 4-layer manifest, redaction & diff, calm capture-off notice, and lazily fetches /raw only on click', async () => {
    const hash1 = 'a'.repeat(64);
    const call = {
      id: 'wcl_1', capture_seq: 10, session_id: 'ses_ins', run_id: 'run_1', step_no: 2, purpose: 'main', attempt: 2,
      provider: 'anthropic', wire_api: 'anthropic-messages', model: 'claude-sonnet-4-5', method: 'POST',
      url: 'https://api.anthropic.com/v1/messages', headers: { Authorization: ['[REDACTED]'] },
      redaction_notes: [{ location: 'header.Authorization', status: 'redacted', reason: 'api_key' }],
      body_format: 'json', body_sha256: 'b'.repeat(64), body_bytes: 2048, estimated_input_tokens: 512, token_source: 'local_estimate',
      dedup_reused_blocks: 3, dedup_total_blocks: 4, dedup_reused_bytes: 1500, manifest_version: 1,
      request_diff: { previous_call_id: 'wcl_0', is_retry: true, param_changes: { max_tokens: { from: '4096', to: '8192' } }, added_block_hashes: [hash1] },
      created_at: '2026-12-29T10:00:00Z',
    };
    const detail: TelemetryCallDetailResponse = {
      call,
      manifest: {
        call_id: 'wcl_1', version: 1, body_format: 'json', body_sha256: call.body_sha256, body_bytes: 2048,
        estimated_input_tokens: 512, token_source: 'local_estimate', request_diff: call.request_diff, redaction_notes: call.redaction_notes,
        blocks: [
          { ordinal: 0, layer: 1, kind: 'system', field_path: 'system[0]', label: 'System Prompt', version: 1, content_hash: hash1, byte_size: 800, estimated_tokens: 200, reused: true, token_source: 'local_estimate' },
          { ordinal: 1, layer: 4, kind: 'dynamic_tail', field_path: 'messages[3]', label: 'Dynamic Tail', version: 1, content_hash: 'c'.repeat(64), byte_size: 200, estimated_tokens: 50, reused: false, token_source: 'local_estimate' },
        ],
      },
    };
    const getCallRaw = vi.fn(async (_id: string, opts?: { chunk_hash?: string }) =>
      opts?.chunk_hash
        ? { mode: 'chunk' as const, call_id: 'wcl_1', chunk_hash: opts.chunk_hash, content_type: 'application/json', byte_size: 800, estimated_tokens: 200, body_text: '{"role":"system","text":"You are Eri"}' }
        : { mode: 'request' as const, call_id: 'wcl_1', method: 'POST', url: call.url, headers: call.headers, body_format: 'json', body_sha256: call.body_sha256, body_bytes: 2048, body_text: '{"model":"claude-sonnet-4-5"}' },
    );
    const client: InspectorApi = { getUsage: vi.fn(async () => makeUsage()), listCalls: vi.fn(async () => ({ detail_capture_enabled: false, items: [call], has_more: false })), getCallDetail: vi.fn(async () => detail), getCallRaw };
    await act(async () => root.render(<WorkbenchStateContext.Provider value={makeContext()}><InspectorPanel inspectorClient={client} defaultExpanded={{ usage: false, context: true, trace: false, tasks: false }} /></WorkbenchStateContext.Provider>));
    await flush();

    expect(container.querySelector('[data-testid="context-capture-disabled-notice"]')).not.toBeNull();
    expect(container.querySelector('[role="alert"]')).toBeNull();
    expect(text('[data-testid="context-redaction-notes"]')).toContain('header.Authorization');
    expect(text('[data-testid="context-request-diff"]')).toContain('max_tokens: 4096 → 8192');
    expect(getCallRaw).not.toHaveBeenCalled();

    await click('[data-testid="context-block-0"]');
    await flush();
    expect(getCallRaw).toHaveBeenCalledWith('wcl_1', { chunk_hash: hash1 });
    expect(text('[data-testid="context-block-raw-0"]')).toContain('You are Eri');

    await click('[data-testid="context-toggle-full-raw"]');
    await flush();
    expect(getCallRaw).toHaveBeenLastCalledWith('wcl_1');
    expect(text('[data-testid="context-full-raw-viewer"]')).toContain('[REDACTED]');
  });

  it('renders Trace Run -> Step timeline with ttft_ms (or — when absent) and tool action concurrency/status', async () => {
    const run: DTO.Run = {
      id: 'run_trace_1', session_id: 'ses_ins', parent_run_id: '', tool_profile: 'default', status: 'completed', current_step: 2, epoch: 1, stop_reason: 'stop', error_message: '',
      usage_total: { tokens: { uncached_input_tokens: 100, cache_read_tokens: 0, cache_write_tokens: 0, output_tokens: 50, reasoning_tokens: 0 }, cost: { status: 'exact', cost_usd: 0.0042 }, known_cost_usd: 0.0042, unknown_cost_count: 0, main_cache_read_tokens: 0, main_cache_input_tokens: 100, main_cache_hit_rate: null, call_count: 2 },
      started_at: '2026-12-29T10:00:00.000Z', finished_at: '2026-12-29T10:00:02.500Z', created_at: '2026-12-29T10:00:00.000Z', updated_at: '2026-12-29T10:00:02.500Z', metadata: {},
    };
    const traceClient: TraceApi = {
      listRuns: vi.fn(async () => ({ items: [run], next_marker: '', has_more: false })),
      listMessages: vi.fn(async (): Promise<DTO.Page<DTO.Message>> => ({
        items: [
          { id: 'm_1', session_id: 'ses_ins', seq: 2, run_id: 'run_trace_1', step_no: 1, role: 'assistant', content: [], provider: 'openai', model: 'gpt-5', thinking_level: 'high', stop_reason: 'toolUse', usage: null, cost: { status: 'exact', cost_usd: 0.002 }, created_at: '2026-12-29T10:00:01.000Z', metadata: { ttft_ms: 185 } },
          { id: 'm_2', session_id: 'ses_ins', seq: 4, run_id: 'run_trace_1', step_no: 2, role: 'assistant', content: [], provider: 'openai', model: 'gpt-5', stop_reason: 'stop', usage: null, cost: { status: 'exact', cost_usd: 0.0022 }, created_at: '2026-12-29T10:00:02.500Z', metadata: {} },
        ],
        next_marker: '', has_more: false,
      })),
      listActions: vi.fn(async (): Promise<{ run_id: string; actions: DTO.Action[] }> => ({
        run_id: 'run_trace_1',
        actions: [
          makeAction({ id: 'act_read', tool_name: 'read', side_effect: false, state: 'ACCEPTED' }),
          makeAction({ id: 'act_bash', action_index: 1, tool_name: 'bash', resolved_target: 'go test ./...', side_effect: true, state: 'UNKNOWN', started_at: '2026-12-29T10:00:01.120Z', finished_at: '2026-12-29T10:00:01.620Z' }),
        ],
      })),
    };
    const inspectorClient: InspectorApi = { getUsage: vi.fn(async () => makeUsage()), listCalls: vi.fn(async () => ({ detail_capture_enabled: true, items: [], has_more: false })), getCallDetail: vi.fn(), getCallRaw: vi.fn() };
    await act(async () => root.render(<WorkbenchStateContext.Provider value={makeContext()}><InspectorPanel inspectorClient={inspectorClient} traceClient={traceClient} defaultExpanded={{ usage: false, context: false, trace: true, tasks: false }} /></WorkbenchStateContext.Provider>));
    await flush();

    expect(text('[data-testid="trace-ttft-run_trace_1-1"]')).toBe('TTFT 185 ms');
    expect(text('[data-testid="trace-ttft-run_trace_1-2"]')).toBe('TTFT —');
    expect(text('[data-testid="trace-action-act_read"]')).toContain('并行只读');
    expect(text('[data-testid="trace-action-act_bash"]')).toContain('串行副作用');
    expect(text('[data-testid="trace-action-act_bash"]')).toContain('UNKNOWN');
  });

  it('renders Tasks background process incremental output, stops running task, and controls Inbox steers', async () => {
    const runningTask: TaskSnapshot = { task_id: 'tsk_1', kind: 'bash', session_id: 'ses_ins', command: 'npm run dev', cwd: '/repo', status: 'running', daemon: true, output_bytes: 12, duration_ms: 2100, started_at: '2026-12-29T10:00:00Z' };
    const readTaskOutput = vi
      .fn()
      .mockResolvedValueOnce({ task_id: 'tsk_1', status: 'running', output: 'line 1\n', offset: 0, next_offset: 7, total_bytes: 7, eof: false, truncated: false } satisfies TaskOutput)
      .mockResolvedValueOnce({ task_id: 'tsk_1', status: 'running', output: 'line 2\n', offset: 7, next_offset: 14, total_bytes: 14, eof: false, truncated: false } satisfies TaskOutput);
    const stopTask = vi.fn(async () => ({ ...runningTask, status: 'stopped' as const }));
    const tasksClient: TasksApi = { listSessionTasks: vi.fn(async () => ({ session_id: 'ses_ins', tasks: [runningTask] })), readTaskOutput, stopTask };
    const flushQueuedSteerNow = vi.fn();
    const cancelQueuedSteer = vi.fn();
    await act(async () => root.render(
      <WorkbenchStateContext.Provider value={makeContext({ queuedSteers: [{ id: 'evt_1', sessionId: 'ses_ins', content: '先跑单测', createdAt: '待并入', status: 'pending' }], flushQueuedSteerNow, cancelQueuedSteer })}>
        <InspectorPanel tasksClient={tasksClient} defaultExpanded={{ usage: false, context: false, trace: false, tasks: true }} />
      </WorkbenchStateContext.Provider>,
    ));
    await flush();

    await click('[data-testid="task-output-toggle-tsk_1"]');
    await flush();
    expect(readTaskOutput).toHaveBeenCalledWith('tsk_1', { offset: 0, limit_bytes: 16384 });
    expect(text('[data-testid="task-output-body-tsk_1"]')).toBe('line 1\n');

    await click('[data-testid="task-output-more-tsk_1"]');
    await flush();
    expect(readTaskOutput).toHaveBeenLastCalledWith('tsk_1', { offset: 7, limit_bytes: 16384 });
    expect(text('[data-testid="task-output-body-tsk_1"]')).toBe('line 1\nline 2\n');

    await click('[data-testid="task-stop-tsk_1"]');
    await flush();
    expect(stopTask).toHaveBeenCalledWith('tsk_1');
    expect(text('[data-testid="inspector-task-tsk_1"]')).toContain('已停止');

    await click('[data-testid="inbox-expedite-evt_1"]');
    await click('[data-testid="inbox-cancel-evt_1"]');
    expect(flushQueuedSteerNow).toHaveBeenCalledWith('evt_1');
    expect(cancelQueuedSteer).toHaveBeenCalledWith('evt_1');
  });
});
