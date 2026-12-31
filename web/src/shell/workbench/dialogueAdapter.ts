import { parseAttachmentId, resolveAttachmentUrl } from '../../api/attachments';
import { stepKey, type Draft } from '../../api/sync';
import type * as DTO from '../../api/types';
import type {
  ActionItem,
  ExecTaskStatus,
  Message,
  MessageAttachment,
  MessageForkTarget,
  ModelOption,
} from '../../types/eri';
import { buildActionItem } from './actionAdapters';
import {
  formatShortTimestamp,
  resolveModelLabel,
  type LiveAction,
  type LiveMessage,
  type StepMeta,
} from './liveAdapters';

interface ScopedToolResultEntry {
  useId: string;
  seq: number;
  block: DTO.ContentBlock;
}

export interface CommittedMessageCacheEntry {
  kind: 'user' | 'assistant';
  rawMessage: LiveMessage;
  modelLabel?: string;
  scopedActions?: LiveAction[];
  scopedToolResults?: ScopedToolResultEntry[];
  adapted: Message;
  convergedKey?: string;
  convergedAdapted?: Message;
}

export type DialogueMessageCache = Map<string, CommittedMessageCacheEntry>;

interface TerminalTaskObservation {
  status: Exclude<ExecTaskStatus, 'running'>;
  exitCode?: number;
  durationMs?: number;
  totalBytes?: number;
  daemon?: boolean;
  errorMessage?: string;
}

const EMPTY_LIVE_ACTIONS: LiveAction[] = [];
const EMPTY_SCOPED_TOOL_RESULTS: ScopedToolResultEntry[] = [];

function parseTimestampMs(iso?: string | null): number | undefined {
  if (!iso) return undefined;
  const ms = Date.parse(iso);
  return Number.isFinite(ms) ? ms : undefined;
}

function extractUserContent(content: DTO.ContentBlock[]): {
  text: string;
  attachments: MessageAttachment[];
} {
  const parts: string[] = [];
  const attachments: MessageAttachment[] = [];
  for (const block of content) {
    if (block.type === 'text' && block.text) {
      parts.push(block.text);
    } else if (block.type === 'media') {
      const id = parseAttachmentId(block.media?.url);
      const src = resolveAttachmentUrl(block.media?.url);
      if (id && src && block.media?.url) {
        attachments.push({
          id,
          url: block.media.url,
          src,
          mime: block.media.mime,
        });
      } else {
        parts.push(block.media?.url ? `[媒体附件: ${block.media.url}]` : '[媒体附件]');
      }
    }
  }
  return { text: parts.join('\n\n'), attachments };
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

function serializeTerminalTaskObservation(taskId: string, obs: TerminalTaskObservation): string {
  return `${taskId}:${obs.status}:${obs.exitCode ?? ''}:${obs.durationMs ?? ''}:${obs.totalBytes ?? ''}:${obs.daemon ?? ''}:${obs.errorMessage ?? ''}`;
}

function convergeSessionBackgroundTasks(
  output: Message[],
  cachePrefix: string,
  cache?: DialogueMessageCache
): Message[] {
  const terminalByTaskId = new Map<string, TerminalTaskObservation>();

  for (const msg of output) {
    if (!msg.actions?.length) continue;
    for (const act of msg.actions) {
      const em = act.execMeta;
      if (!em?.taskId || !em.status || em.status === 'running') continue;
      const prev = terminalByTaskId.get(em.taskId);
      const mergedTotalBytes =
        em.totalBytes !== undefined
          ? prev?.totalBytes !== undefined
            ? Math.max(prev.totalBytes, em.totalBytes)
            : em.totalBytes
          : prev?.totalBytes;
      terminalByTaskId.set(em.taskId, {
        status: em.status,
        exitCode: em.exitCode ?? prev?.exitCode,
        durationMs: em.durationMs ?? prev?.durationMs,
        totalBytes: mergedTotalBytes,
        daemon: em.daemon ?? prev?.daemon,
        errorMessage: em.errorMessage ?? prev?.errorMessage,
      });
    }
  }

  if (terminalByTaskId.size === 0) {
    return output;
  }

  for (let i = 0; i < output.length; i++) {
    const msg = output[i];
    if (!msg.actions?.length) continue;

    let hasConvergentAction = false;
    const sigParts: string[] = [];
    for (const act of msg.actions) {
      const em = act.execMeta;
      if (!em?.taskId || em.status !== 'running') continue;
      const obs = terminalByTaskId.get(em.taskId);
      if (!obs) continue;
      hasConvergentAction = true;
      sigParts.push(serializeTerminalTaskObservation(em.taskId, obs));
    }
    if (!hasConvergentAction) continue;

    const sig = sigParts.join('|');
    const cacheEntry = cache?.get(`${cachePrefix}${msg.id}`);
    if (
      cacheEntry &&
      cacheEntry.adapted === msg &&
      cacheEntry.convergedKey === sig &&
      cacheEntry.convergedAdapted
    ) {
      output[i] = cacheEntry.convergedAdapted;
      continue;
    }

    const nextActions = msg.actions.map((act) => {
      const em = act.execMeta;
      if (!em?.taskId || em.status !== 'running') return act;
      const obs = terminalByTaskId.get(em.taskId);
      if (!obs) return act;
      const mergedTotalBytes =
        obs.totalBytes !== undefined
          ? em.totalBytes !== undefined
            ? Math.max(em.totalBytes, obs.totalBytes)
            : obs.totalBytes
          : em.totalBytes;
      return {
        ...act,
        durationMs: obs.durationMs ?? act.durationMs,
        execMeta: {
          ...em,
          status: obs.status,
          exitCode: em.exitCode ?? obs.exitCode,
          durationMs: obs.durationMs ?? em.durationMs,
          totalBytes: mergedTotalBytes,
          daemon: obs.daemon ?? em.daemon,
          errorMessage: em.errorMessage ?? obs.errorMessage,
        },
      };
    });

    const convergedMsg: Message = {
      ...msg,
      actions: nextActions,
    };
    if (cacheEntry && cacheEntry.adapted === msg) {
      cacheEntry.convergedKey = sig;
      cacheEntry.convergedAdapted = convergedMsg;
    }
    output[i] = convergedMsg;
  }

  return output;
}

function sameStringRecord(a?: Record<string, string>, b?: Record<string, string>): boolean {
  if (a === b) return true;
  if (!a || !b) return false;
  const keysA = Object.keys(a);
  const keysB = Object.keys(b);
  if (keysA.length !== keysB.length) return false;
  for (const key of keysA) {
    if (a[key] !== b[key]) return false;
  }
  return true;
}

function sameLiveAction(a: LiveAction, b: LiveAction): boolean {
  if (a === b) return true;
  return (
    a.id === b.id &&
    a.session_id === b.session_id &&
    a.run_id === b.run_id &&
    a.message_id === b.message_id &&
    a.step_no === b.step_no &&
    a.action_index === b.action_index &&
    a.tool_use_id === b.tool_use_id &&
    a.tool_name === b.tool_name &&
    a.resolved_target === b.resolved_target &&
    a.args_json === b.args_json &&
    a.side_effect === b.side_effect &&
    a.state === b.state &&
    a.result_summary === b.result_summary &&
    a.error_message === b.error_message &&
    a.result_content === b.result_content &&
    a.result_is_error === b.result_is_error &&
    a.blob_path === b.blob_path &&
    a.edit_diff_ref === b.edit_diff_ref &&
    a.started_at === b.started_at &&
    a.finished_at === b.finished_at &&
    a.created_at === b.created_at &&
    sameStringRecord(a.result_metadata, b.result_metadata)
  );
}

function sameLiveActionList(a: LiveAction[] | undefined, b: LiveAction[]): boolean {
  if (a === b) return true;
  if (!a || a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (!sameLiveAction(a[i], b[i])) return false;
  }
  return true;
}

function sameScopedToolResultList(
  a: ScopedToolResultEntry[] | undefined,
  b: ScopedToolResultEntry[]
): boolean {
  if (a === b) return true;
  if (!a || a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (a[i].useId !== b[i].useId || a[i].seq !== b[i].seq || a[i].block !== b[i].block) {
      return false;
    }
  }
  return true;
}

export function buildDialogueMessages(
  sessionId: string,
  rawMessages: LiveMessage[],
  rawActions: LiveAction[],
  drafts: Draft[],
  stepMeta: Record<string, StepMeta>,
  models: ModelOption[],
  cache?: DialogueMessageCache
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
  const seenCacheKeys = cache ? new Set<string>() : undefined;
  const cachePrefix = `${sessionId}\0`;

  for (let idx = 0; idx < sessionMessages.length; idx++) {
    const msg = sessionMessages[idx];
    if (msg.role === 'tool_result') continue;

    const cacheKey = cache ? `${cachePrefix}${msg.id}` : '';
    if (seenCacheKeys) {
      seenCacheKeys.add(cacheKey);
    }

    if (msg.role === 'user') {
      const cached = cache?.get(cacheKey);
      if (cached && cached.kind === 'user' && cached.rawMessage === msg) {
        output.push(cached.adapted);
        continue;
      }
      const isSynthetic = msg.metadata?.synthetic === true;
      const syntheticSource =
        isSynthetic && typeof msg.metadata?.source === 'string' && msg.metadata.source.trim()
          ? msg.metadata.source.trim()
          : undefined;
      const userContent = extractUserContent(msg.content ?? []);
      const adapted: Message = {
        id: msg.id,
        renderKey: msg.id,
        sessionId,
        role: 'user',
        stepNumber: msg.step_no,
        seq: msg.seq,
        runId: msg.run_id,
        timestamp: formatShortTimestamp(msg.created_at),
        createdAtMs: parseTimestampMs(msg.created_at),
        synthetic: isSynthetic || undefined,
        syntheticSource,
        content: userContent.text,
        attachments: userContent.attachments.length > 0 ? userContent.attachments : undefined,
        forkTarget: isSynthetic ? undefined : { up_to_seq: msg.seq },
      };
      cache?.set(cacheKey, { kind: 'user', rawMessage: msg, adapted });
      output.push(adapted);
      continue;
    }

    const msgStepKey =
      msg.run_id && msg.step_no > 0
        ? stepKey({ session_id: sessionId, run_id: msg.run_id, step_no: msg.step_no })
        : '';
    if (msgStepKey) {
      committedSteps.add(msgStepKey);
    }

    // Scope tool_result pairing strictly to this step (or contiguous tool_results for forked turns).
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

    const byMsgActions = actionsByMessageId.get(msg.id);
    const byStepActions = msgStepKey ? actionsByStepKey.get(msgStepKey) : undefined;
    let msgScopedActions: LiveAction[];
    if (!byMsgActions?.length && !byStepActions?.length) {
      msgScopedActions = EMPTY_LIVE_ACTIONS;
    } else {
      const scopedActionsMap = new Map<string, LiveAction>();
      for (const act of byMsgActions ?? []) {
        scopedActionsMap.set(act.id, act);
      }
      for (const act of byStepActions ?? []) {
        if (!scopedActionsMap.has(act.id)) {
          scopedActionsMap.set(act.id, act);
        }
      }
      msgScopedActions = sortActions([...scopedActionsMap.values()]);
    }

    const scopedToolResultList: ScopedToolResultEntry[] =
      scopedToolResults.size === 0
        ? EMPTY_SCOPED_TOOL_RESULTS
        : [...scopedToolResults.entries()].map(([useId, entry]) => ({
            useId,
            seq: entry.seq,
            block: entry.block,
          }));

    const modelRef = msg.provider && msg.model ? `${msg.provider}/${msg.model}` : msg.model;
    const modelLabel = resolveModelLabel(modelRef, models) || undefined;

    const cached = cache?.get(cacheKey);
    if (
      cached &&
      cached.kind === 'assistant' &&
      cached.rawMessage === msg &&
      cached.modelLabel === modelLabel &&
      sameLiveActionList(cached.scopedActions, msgScopedActions) &&
      sameScopedToolResultList(cached.scopedToolResults, scopedToolResultList)
    ) {
      output.push(cached.adapted);
      continue;
    }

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
        buildActionItem(tu, matchedAction, matchedResult?.block, `${msg.id}:tool:${i}`, msg.step_no)
      );
    }

    for (const act of msgScopedActions) {
      if (usedActionIds.has(act.id)) continue;
      usedActionIds.add(act.id);
      const matchedResult = act.tool_use_id ? scopedToolResults.get(act.tool_use_id) : undefined;
      if (matchedResult && matchedResult.seq > pairedMaxSeq) {
        pairedMaxSeq = matchedResult.seq;
      }
      actionItems.push(buildActionItem(undefined, act, matchedResult?.block, act.id, msg.step_no));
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

    const forkTarget: MessageForkTarget =
      msg.run_id && msg.step_no > 0
        ? { run_id: msg.run_id, step_no: msg.step_no }
        : { up_to_seq: pairedMaxSeq };

    const renderKey =
      msg.run_id && msg.step_no > 0 ? `assistant:${msg.run_id}:${msg.step_no}` : msg.id;

    const adapted: Message = {
      id: msg.id,
      renderKey,
      sessionId,
      role: 'assistant',
      stepNumber: msg.step_no,
      seq: msg.seq,
      runId: msg.run_id,
      timestamp: formatShortTimestamp(msg.created_at),
      createdAtMs: parseTimestampMs(msg.created_at),
      modelLabel,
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
    };
    cache?.set(cacheKey, {
      kind: 'assistant',
      rawMessage: msg,
      modelLabel,
      scopedActions: msgScopedActions,
      scopedToolResults: scopedToolResultList,
      adapted,
    });
    output.push(adapted);
  }

  if (cache && seenCacheKeys && cache.size > seenCacheKeys.size) {
    for (const key of cache.keys()) {
      if (key.startsWith(cachePrefix) && !seenCacheKeys.has(key)) {
        cache.delete(key);
      }
    }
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
      actionItems.push(
        buildActionItem(tu, matchedAction, undefined, `draft:${key}:tool:${i}`, draft.step_no)
      );
    }
    for (const act of stepActions) {
      if (usedActionIds.has(act.id)) continue;
      usedActionIds.add(act.id);
      actionItems.push(buildActionItem(undefined, act, undefined, act.id, draft.step_no));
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
      createdAtMs: meta?.startedAtMs,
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

  return convergeSessionBackgroundTasks(output, cachePrefix, cache);
}
