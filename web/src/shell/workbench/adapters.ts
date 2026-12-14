import { ApiError } from '../../api/client';
import { stepKey, type Draft, type EventState } from '../../api/sync';
import type * as DTO from '../../api/types';
import type {
  ActionItem,
  ActionState,
  Message,
  MessageForkTarget,
  ModelOption,
  Project,
  Session,
} from '../../types/eri';

export type LiveSession = EventState['sessions'] extends ReadonlyMap<string, infer V> ? V : never;
export type LiveRun = EventState['runs'] extends ReadonlyMap<string, infer V> ? V : never;
export type LiveAction = EventState['actions'] extends ReadonlyMap<string, infer V> ? V : never;
export type LiveMessage = EventState['messages'] extends ReadonlyMap<string, infer V> ? V : never;

export interface StepMeta {
  runId: string;
  model?: string;
  provider?: string;
  wireApi?: DTO.WireAPI;
  startedAtMs: number;
}

const ACTION_STATE_RANK: Record<ActionState, number> = {
  pending: 0,
  running: 1,
  UNKNOWN: 2,
  ACCEPTED: 3,
  BLOCKED: 3,
};

export function formatWireAPI(wire?: DTO.WireAPI | string): string {
  switch (wire) {
    case 'anthropic-messages':
      return 'Anthropic Messages';
    case 'openai-responses':
      return 'OpenAI Responses';
    case 'openai-completions':
      return 'OpenAI Completions';
    case 'google-gemini':
      return 'Google Gemini';
    default:
      return wire || 'Custom Wire';
  }
}

export function formatContextWindow(tokens?: number): string {
  if (!tokens || !Number.isFinite(tokens) || tokens <= 0) return '—';
  if (tokens >= 1_000_000) {
    const m = tokens / 1_000_000;
    return Number.isInteger(m) ? `${m}M` : `${m.toFixed(1)}M`;
  }
  if (tokens >= 1_000) {
    const k = tokens / 1_000;
    return Number.isInteger(k) ? `${k}K` : `${k.toFixed(0)}K`;
  }
  return String(tokens);
}

export function adaptCatalogEntry(entry: DTO.CatalogEntry, isFavorite = false): ModelOption {
  const displayName = entry.spec.display_name?.trim();
  const label = displayName || entry.spec.model || entry.ref;
  return {
    id: entry.ref,
    label,
    provider: entry.spec.provider || entry.provider_id,
    wireProtocol: formatWireAPI(entry.spec.wire_api),
    contextWindow: formatContextWindow(entry.spec.context_window),
    isFavorite,
    reasoning: entry.spec.reasoning,
    defaultThinking: entry.spec.default_thinking,
    thinkingLevelMap: entry.spec.thinking_level_map,
  };
}

export function adaptGroupedModels(grouped: DTO.GroupedModels): ModelOption[] {
  const seen = new Set<string>();
  const result: ModelOption[] = [];

  for (const entry of grouped.favorites ?? []) {
    if (seen.has(entry.ref)) continue;
    seen.add(entry.ref);
    result.push(adaptCatalogEntry(entry, true));
  }

  for (const group of grouped.providers ?? []) {
    for (const entry of group.models ?? []) {
      if (seen.has(entry.ref)) continue;
      seen.add(entry.ref);
      result.push(adaptCatalogEntry(entry, false));
    }
  }

  return result;
}

export function resolveModelLabel(modelRef: string | undefined, models: ModelOption[]): string {
  if (!modelRef) return '';
  const exact = models.find((m) => m.id === modelRef);
  if (exact) return exact.label;
  const slashIdx = modelRef.indexOf('/');
  const bare = slashIdx >= 0 ? modelRef.slice(slashIdx + 1) : modelRef;
  const byBare = models.find((m) => m.id.endsWith(`/${bare}`) || m.label === modelRef);
  return byBare ? byBare.label : bare || modelRef;
}

export function adaptProject(dto: DTO.Project): Project {
  return {
    id: dto.id,
    name: dto.name,
    description: dto.repo_ref || undefined,
    repoRef: dto.repo_ref,
    syncStatus: 'local_only',
    originDevice: '本机',
    defaultLocalDir: null,
  };
}

export function formatShortTimestamp(iso?: string | null): string {
  if (!iso) return '';
  const ms = Date.parse(iso);
  if (!Number.isFinite(ms)) return iso;
  const d = new Date(ms);
  const hh = String(d.getHours()).padStart(2, '0');
  const mm = String(d.getMinutes()).padStart(2, '0');
  return `${hh}:${mm}`;
}

export function mergeLiveSession(
  a: LiveSession | undefined,
  b: LiveSession | undefined
): LiveSession | undefined {
  if (!a) return b;
  if (!b) return a;
  const va = a.version ?? 0;
  const vb = b.version ?? 0;
  if (vb > va) return { ...a, ...b };
  if (va > vb) return { ...b, ...a };
  const ta = a.updated_at ?? '';
  const tb = b.updated_at ?? '';
  return tb >= ta ? { ...a, ...b } : { ...b, ...a };
}

function isTerminalRun(run?: LiveRun): boolean {
  return Boolean(run && run.status !== 'running' && run.status !== 'queued');
}

export function mergeLiveRun(a: LiveRun | undefined, b: LiveRun | undefined): LiveRun | undefined {
  if (!a) return b;
  if (!b) return a;
  const aTerm = isTerminalRun(a);
  const bTerm = isTerminalRun(b);
  if (aTerm && !bTerm) return { ...b, ...a };
  if (bTerm && !aTerm) return { ...a, ...b };
  const ea = a.epoch ?? 0;
  const eb = b.epoch ?? 0;
  if (eb > ea) return { ...a, ...b, current_step: Math.max(a.current_step, b.current_step) };
  if (ea > eb) return { ...b, ...a, current_step: Math.max(a.current_step, b.current_step) };
  return b.current_step >= a.current_step
    ? { ...a, ...b, current_step: Math.max(a.current_step, b.current_step) }
    : { ...b, ...a, current_step: Math.max(a.current_step, b.current_step) };
}

export function mergeLiveAction(
  a: LiveAction | undefined,
  b: LiveAction | undefined
): LiveAction | undefined {
  if (!a) return b;
  if (!b) return a;
  const ra = ACTION_STATE_RANK[a.state];
  const rb = ACTION_STATE_RANK[b.state];
  // Keep richer HTTP fields (args_json, result_content, started_at, finished_at) while never regressing state.
  if (rb > ra) {
    return {
      ...a,
      ...b,
      args_json: b.args_json ?? a.args_json,
      result_content: b.result_content || a.result_content,
      started_at: b.started_at ?? a.started_at,
      finished_at: b.finished_at ?? a.finished_at,
    };
  }
  return {
    ...b,
    ...a,
    args_json: a.args_json ?? b.args_json,
    result_content: a.result_content || b.result_content,
    started_at: a.started_at ?? b.started_at,
    finished_at: a.finished_at ?? b.finished_at,
  };
}

export interface DerivedSessionsRuntime {
  sessions: Session[];
  runStateBySession: Record<string, 'idle' | 'running' | 'paused'>;
  inboxPausedBySession: Record<string, boolean>;
  activeRunIdBySession: Record<string, string>;
}

export function adaptSessionsAndRuntime(
  mergedSessions: ReadonlyMap<string, LiveSession>,
  mergedRuns: ReadonlyMap<string, LiveRun>,
  mergedActions: ReadonlyMap<string, LiveAction>,
  deletedSessionIds: ReadonlySet<string>
): DerivedSessionsRuntime {
  const activeRunIdBySession: Record<string, string> = {};
  const latestRunBySession = new Map<string, LiveRun>();
  const runStateBySession: Record<string, 'idle' | 'running' | 'paused'> = {};
  const inboxPausedBySession: Record<string, boolean> = {};
  const unknownSessions = new Set<string>();

  for (const act of mergedActions.values()) {
    if (act.state === 'UNKNOWN') {
      unknownSessions.add(act.session_id);
    }
  }

  for (const run of mergedRuns.values()) {
    const sid = run.session_id;
    const prevLatest = latestRunBySession.get(sid);
    if (!prevLatest || (run.created_at ?? '') >= (prevLatest.created_at ?? '')) {
      latestRunBySession.set(sid, run);
    }
    if (run.status === 'running' || run.status === 'queued') {
      runStateBySession[sid] = 'running';
      activeRunIdBySession[sid] = run.id;
    }
  }

  const rawList: LiveSession[] = [];
  for (const sess of mergedSessions.values()) {
    if (deletedSessionIds.has(sess.id)) continue;
    if (sess.archived_at) continue;
    rawList.push(sess);
  }

  rawList.sort((a, b) => {
    const ta = a.updated_at ?? a.created_at ?? '';
    const tb = b.updated_at ?? b.created_at ?? '';
    if (ta !== tb) return tb.localeCompare(ta);
    return b.id.localeCompare(a.id);
  });

  const sessions: Session[] = rawList.map((dto) => {
    const isRunning = runStateBySession[dto.id] === 'running';
    const isPaused = Boolean(dto.paused);
    const hasUnknown = unknownSessions.has(dto.id);
    inboxPausedBySession[dto.id] = isPaused;
    if (!isRunning) {
      runStateBySession[dto.id] = 'idle';
    }

    const status: Session['status'] = isRunning
      ? 'running'
      : hasUnknown
        ? 'attention_unknown'
        : isPaused
          ? 'paused'
          : 'idle';

    const rawTitle = dto.title ?? '';
    const displayTitle = rawTitle.trim() || '未命名会话';

    return {
      id: dto.id,
      projectId: dto.project_id ?? '',
      title: displayTitle,
      rawTitle,
      updatedAt: formatShortTimestamp(dto.updated_at ?? dto.created_at),
      modelId: dto.active_model ?? '',
      thinkingLevel: dto.thinking_level ?? '',
      status,
      bindingMode: 'unbound_chat',
      localDir: null,
      workspaceTrusted: false,
      activeRunId: activeRunIdBySession[dto.id] ?? latestRunBySession.get(dto.id)?.id ?? '',
      version: dto.version ?? 1,
      paused: isPaused,
      archivedAt: dto.archived_at ?? null,
      parentSessionId: dto.parent_session_id || undefined,
      forkedUpToSeq:
        typeof dto.forked_up_to_seq === 'number' && dto.forked_up_to_seq > 0
          ? dto.forked_up_to_seq
          : undefined,
    };
  });

  return {
    sessions,
    runStateBySession,
    inboxPausedBySession,
    activeRunIdBySession,
  };
}

function isPlainRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function parseArgsJson(
  toolInput: unknown,
  argumentsDelta?: string
): Record<string, unknown> {
  if (isPlainRecord(toolInput)) return toolInput;
  if (argumentsDelta) {
    try {
      const parsed = JSON.parse(argumentsDelta);
      if (isPlainRecord(parsed)) return parsed;
    } catch {
      return { raw: argumentsDelta };
    }
  }
  return {};
}

function extractTargetFromArgs(args: Record<string, unknown>): string | undefined {
  for (const key of ['path', 'file_path', 'target', 'command', 'cmd', 'query', 'pattern', 'url']) {
    const val = args[key];
    if (typeof val === 'string' && val.trim()) return val.trim();
  }
  return undefined;
}

function summarizeArgs(args: Record<string, unknown>, fallbackTarget?: string): string {
  if (fallbackTarget) return fallbackTarget;
  const entries = Object.entries(args);
  if (entries.length === 0) return '';
  const summary = entries
    .slice(0, 2)
    .map(([k, v]) => `${k}=${typeof v === 'string' ? v : JSON.stringify(v)}`)
    .join(', ');
  return summary.length > 140 ? `${summary.slice(0, 140)}…` : summary;
}

function formatActionTitle(toolName: string, target?: string): string {
  if (!target) return toolName;
  const compact = target.length > 64 ? `${target.slice(0, 64)}…` : target;
  return `${toolName} · ${compact}`;
}

function computeDurationMs(startedAt?: string | null, finishedAt?: string | null): number | undefined {
  if (!startedAt || !finishedAt) return undefined;
  const start = Date.parse(startedAt);
  const end = Date.parse(finishedAt);
  if (!Number.isFinite(start) || !Number.isFinite(end)) return undefined;
  return Math.max(0, end - start);
}

function extractUserText(content: DTO.ContentBlock[]): string {
  const parts: string[] = [];
  for (const block of content) {
    if (block.type === 'text' && block.text) {
      parts.push(block.text);
    } else if (block.type === 'media') {
      parts.push(block.media?.url ? `[媒体附件: ${block.media.url}]` : '[媒体附件]');
    }
  }
  return parts.join('\n\n');
}

function extractThinkingAndText(content: DTO.ContentBlock[]): {
  thinking: string;
  hasRedactedThinking: boolean;
  text: string;
} {
  const thinkingParts: string[] = [];
  const textParts: string[] = [];
  let hasRedactedThinking = false;

  for (const block of content) {
    if (block.type === 'thinking' && block.text) {
      thinkingParts.push(block.text);
    } else if (block.type === 'redacted_thinking') {
      hasRedactedThinking = true;
    } else if (block.type === 'text' && block.text) {
      textParts.push(block.text);
    }
  }

  return {
    thinking: thinkingParts.join('\n\n'),
    hasRedactedThinking,
    text: textParts.join(''),
  };
}

function buildActionItem(
  toolUse: (DTO.ContentBlock & { arguments_delta?: string; ended?: boolean }) | undefined,
  action: LiveAction | undefined,
  toolResult: DTO.ContentBlock | undefined,
  fallbackId: string
): ActionItem {
  const argsJson =
    action?.args_json && Object.keys(action.args_json).length > 0
      ? action.args_json
      : parseArgsJson(toolUse?.tool_input, toolUse?.arguments_delta);
  const toolName = action?.tool_name || toolUse?.tool_name || 'tool';
  const targetPath = action?.resolved_target || extractTargetFromArgs(argsJson);
  const state: ActionState =
    action?.state ??
    (toolResult ? 'ACCEPTED' : toolUse?.ended ? 'pending' : 'running');

  const outputPreview =
    action?.result_summary ||
    action?.result_content ||
    toolResult?.tool_output ||
    (state !== 'UNKNOWN' ? action?.error_message : undefined) ||
    undefined;

  return {
    id: action?.id || toolUse?.tool_use_id || fallbackId,
    toolName,
    category: action?.side_effect ? 'side_effect' : 'read_only',
    state,
    title: formatActionTitle(toolName, targetPath),
    targetPath,
    argsSummary: summarizeArgs(argsJson, targetPath),
    argsJson,
    outputPreview,
    durationMs: computeDurationMs(action?.started_at, action?.finished_at),
    policyReason:
      state === 'BLOCKED'
        ? action?.error_message || action?.result_summary || '已被策略拦截'
        : undefined,
    recoveryHint:
      state === 'UNKNOWN'
        ? action?.error_message ||
          '进程在 side_effect 执行期间中断，内核不会自动重跑；请核对实际状态后再决定后续操作。'
        : undefined,
    blobRef: action?.blob_path || undefined,
  };
}

export function buildDialogueMessages(
  sessionId: string,
  rawMessages: LiveMessage[],
  rawActions: LiveAction[],
  drafts: Draft[],
  stepMeta: Record<string, StepMeta>,
  models: ModelOption[]
): Message[] {
  const sessionMessages = rawMessages
    .filter((m) => m.session_id === sessionId)
    .sort((a, b) => (a.seq !== b.seq ? a.seq - b.seq : a.id.localeCompare(b.id)));

  const sessionActions = rawActions.filter((a) => a.session_id === sessionId);

  const actionsByMessageId = new Map<string, LiveAction[]>();
  const actionsByStepKey = new Map<string, LiveAction[]>();

  for (const act of sessionActions) {
    if (act.message_id) {
      const list = actionsByMessageId.get(act.message_id) ?? [];
      list.push(act);
      actionsByMessageId.set(act.message_id, list);
    }
    if (act.run_id && act.step_no > 0) {
      const key = stepKey({ session_id: sessionId, run_id: act.run_id, step_no: act.step_no });
      const list = actionsByStepKey.get(key) ?? [];
      list.push(act);
      actionsByStepKey.set(key, list);
    }
  }

  const toolResultsByStepKey = new Map<string, Map<string, { block: DTO.ContentBlock; seq: number }>>();
  for (const msg of sessionMessages) {
    if (msg.role !== 'tool_result' || !msg.run_id || msg.step_no <= 0) continue;
    const key = stepKey({ session_id: sessionId, run_id: msg.run_id, step_no: msg.step_no });
    let byUseId = toolResultsByStepKey.get(key);
    if (!byUseId) {
      byUseId = new Map();
      toolResultsByStepKey.set(key, byUseId);
    }
    for (const block of msg.content ?? []) {
      if (block.type === 'tool_result' && block.tool_use_id && !byUseId.has(block.tool_use_id)) {
        byUseId.set(block.tool_use_id, { block, seq: msg.seq });
      }
    }
  }

  const sortActions = (list: LiveAction[]) =>
    list.sort((a, b) => (a.action_index ?? 0) - (b.action_index ?? 0));

  const output: Message[] = [];
  const committedSteps = new Set<string>();

  for (let idx = 0; idx < sessionMessages.length; idx++) {
    const msg = sessionMessages[idx];
    if (msg.role === 'tool_result') continue;

    if (msg.role === 'user') {
      output.push({
        id: msg.id,
        renderKey: msg.id,
        sessionId,
        role: 'user',
        stepNumber: msg.step_no,
        seq: msg.seq,
        runId: msg.run_id,
        timestamp: formatShortTimestamp(msg.created_at),
        content: extractUserText(msg.content ?? []),
        forkTarget: { up_to_seq: msg.seq },
      });
      continue;
    }

    const msgStepKey =
      msg.run_id && msg.step_no > 0
        ? stepKey({ session_id: sessionId, run_id: msg.run_id, step_no: msg.step_no })
        : '';
    if (msgStepKey) {
      committedSteps.add(msgStepKey);
    }

    // Scope tool_result pairing strictly to this assistant message's step (by (run_id, step_no)
    // when available, or strictly the contiguous tool_result messages immediately following this
    // assistant turn for forked/inherited history without run_id).
    const scopedToolResults = new Map<string, { block: DTO.ContentBlock; seq: number }>();
    if (msgStepKey) {
      const byStep = toolResultsByStepKey.get(msgStepKey);
      if (byStep) {
        for (const [useId, entry] of byStep.entries()) {
          scopedToolResults.set(useId, entry);
        }
      }
    }
    for (let j = idx + 1; j < sessionMessages.length; j++) {
      const nextMsg = sessionMessages[j];
      if (nextMsg.role !== 'tool_result') break;
      if (
        msgStepKey &&
        nextMsg.run_id &&
        (nextMsg.run_id !== msg.run_id || nextMsg.step_no !== msg.step_no)
      ) {
        continue;
      }
      for (const block of nextMsg.content ?? []) {
        if (
          block.type === 'tool_result' &&
          block.tool_use_id &&
          !scopedToolResults.has(block.tool_use_id)
        ) {
          scopedToolResults.set(block.tool_use_id, { block, seq: nextMsg.seq });
        }
      }
    }

    // Scope Action pairing strictly to this message (message_id first, then same (run_id, step_no)).
    const scopedActionsMap = new Map<string, LiveAction>();
    for (const act of actionsByMessageId.get(msg.id) ?? []) {
      scopedActionsMap.set(act.id, act);
    }
    if (msgStepKey) {
      for (const act of actionsByStepKey.get(msgStepKey) ?? []) {
        if (!scopedActionsMap.has(act.id)) {
          scopedActionsMap.set(act.id, act);
        }
      }
    }
    const msgScopedActions = sortActions([...scopedActionsMap.values()]);
    const scopedActionByToolUseId = new Map<string, LiveAction>();
    for (const act of msgScopedActions) {
      if (!act.tool_use_id) continue;
      const existing = scopedActionByToolUseId.get(act.tool_use_id);
      if (!existing || (act.message_id === msg.id && existing.message_id !== msg.id)) {
        scopedActionByToolUseId.set(act.tool_use_id, act);
      }
    }

    const { thinking, hasRedactedThinking, text } = extractThinkingAndText(msg.content ?? []);
    const toolUseBlocks = (msg.content ?? []).filter((b) => b.type === 'tool_use');
    const usedActionIds = new Set<string>();
    const actionItems: ActionItem[] = [];
    let pairedMaxSeq = msg.seq;

    for (let i = 0; i < toolUseBlocks.length; i++) {
      const tu = toolUseBlocks[i];
      const matchedAction = tu.tool_use_id
        ? scopedActionByToolUseId.get(tu.tool_use_id)
        : undefined;
      const matchedResult = tu.tool_use_id ? scopedToolResults.get(tu.tool_use_id) : undefined;
      if (matchedAction) usedActionIds.add(matchedAction.id);
      if (matchedResult && matchedResult.seq > pairedMaxSeq) {
        pairedMaxSeq = matchedResult.seq;
      }
      actionItems.push(
        buildActionItem(tu, matchedAction, matchedResult?.block, `${msg.id}:tool:${i}`)
      );
    }

    for (const act of msgScopedActions) {
      if (usedActionIds.has(act.id)) continue;
      usedActionIds.add(act.id);
      const matchedResult = act.tool_use_id ? scopedToolResults.get(act.tool_use_id) : undefined;
      if (matchedResult && matchedResult.seq > pairedMaxSeq) {
        pairedMaxSeq = matchedResult.seq;
      }
      actionItems.push(buildActionItem(undefined, act, matchedResult?.block, act.id));
    }

    const costStatus = msg.cost?.status ?? 'unknown';
    const costUsd =
      costStatus !== 'unknown' &&
      typeof msg.cost?.cost_usd === 'number' &&
      Number.isFinite(msg.cost.cost_usd)
        ? msg.cost.cost_usd
        : null;

    const tokensIn = msg.usage
      ? msg.usage.uncached_input_tokens +
        msg.usage.cache_read_tokens +
        msg.usage.cache_write_tokens
      : undefined;
    const tokensOut = msg.usage
      ? msg.usage.output_tokens + msg.usage.reasoning_tokens
      : undefined;

    const modelRef = msg.provider && msg.model ? `${msg.provider}/${msg.model}` : msg.model;
    const forkTarget: MessageForkTarget =
      msg.run_id && msg.step_no > 0
        ? { run_id: msg.run_id, step_no: msg.step_no }
        : { up_to_seq: pairedMaxSeq };

    const renderKey =
      msg.run_id && msg.step_no > 0 ? `assistant:${msg.run_id}:${msg.step_no}` : msg.id;

    output.push({
      id: msg.id,
      renderKey,
      sessionId,
      role: 'assistant',
      stepNumber: msg.step_no,
      seq: msg.seq,
      runId: msg.run_id,
      timestamp: formatShortTimestamp(msg.created_at),
      modelLabel: resolveModelLabel(modelRef, models) || undefined,
      provider: msg.provider,
      stopReason: msg.stop_reason,
      errorMessage: msg.error_message,
      forkTarget,
      thinking:
        thinking || hasRedactedThinking
          ? { content: thinking || '（模型返回了已加密隐藏的思考摘要）' }
          : undefined,
      content: text,
      actions: actionItems.length > 0 ? actionItems : undefined,
      metrics:
        msg.usage || costUsd !== null
          ? {
              tokensIn,
              tokensOut,
              costUsd,
              costStatus,
            }
          : {
              costUsd: null,
              costStatus: 'unknown',
            },
    });
  }

  const sessionDrafts = drafts
    .filter((d) => d.session_id === sessionId && !committedSteps.has(stepKey(d)))
    .sort((a, b) => a.step_no - b.step_no);

  for (const draft of sessionDrafts) {
    const key = stepKey(draft);
    const meta = stepMeta[key];
    const { thinking, hasRedactedThinking, text } = extractThinkingAndText(draft.content);
    const toolUseBlocks = draft.content.filter((b) => b.type === 'tool_use');
    const stepActions = sortActions([...(actionsByStepKey.get(key) ?? [])]);
    const stepActionByToolUseId = new Map<string, LiveAction>();
    for (const act of stepActions) {
      if (act.tool_use_id && !stepActionByToolUseId.has(act.tool_use_id)) {
        stepActionByToolUseId.set(act.tool_use_id, act);
      }
    }
    const usedActionIds = new Set<string>();
    const actionItems: ActionItem[] = [];

    for (let i = 0; i < toolUseBlocks.length; i++) {
      const tu = toolUseBlocks[i];
      const matchedAction = tu.tool_use_id
        ? stepActionByToolUseId.get(tu.tool_use_id)
        : undefined;
      if (matchedAction) usedActionIds.add(matchedAction.id);
      actionItems.push(buildActionItem(tu, matchedAction, undefined, `draft:${key}:tool:${i}`));
    }
    for (const act of stepActions) {
      if (usedActionIds.has(act.id)) continue;
      usedActionIds.add(act.id);
      actionItems.push(buildActionItem(undefined, act, undefined, act.id));
    }

    const modelRef = meta?.provider && meta?.model ? `${meta.provider}/${meta.model}` : meta?.model;
    const renderKey = `assistant:${draft.run_id}:${draft.step_no}`;

    output.push({
      id: `draft:${draft.run_id}:${draft.step_no}`,
      renderKey,
      sessionId,
      role: 'assistant',
      stepNumber: draft.step_no,
      runId: draft.run_id,
      timestamp: '生成中',
      modelLabel: resolveModelLabel(modelRef, models) || undefined,
      provider: meta?.provider,
      isStreaming: true,
      stopReason: draft.stop_reason,
      errorMessage: draft.error,
      thinking:
        thinking || hasRedactedThinking
          ? { content: thinking || '（模型正在进行内部思考）' }
          : undefined,
      content: text,
      actions: actionItems.length > 0 ? actionItems : undefined,
    });
  }

  return output;
}

export function formatApiError(error: unknown, fallback: string): string {
  if (error instanceof ApiError) {
    if (error.code === 'auth_not_configured') {
      return '当前模型服务尚未配置凭据，请在「工作台设置 → 模型服务」中配置 API Key';
    }
    if (error.code === 'runtime_closed') {
      return '后端 Runtime 正在关闭或未连接';
    }
    if (error.code === 'conflict') {
      return error.message || '数据版本已变更，请重试';
    }
    if (error.message) {
      return `${fallback}：${error.message}`;
    }
  }
  if (error instanceof Error && error.message) {
    return `${fallback}：${error.message}`;
  }
  return fallback;
}
