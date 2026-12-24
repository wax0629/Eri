import type { ActionItem, Message } from '../../types/eri';

export type DialogueTurn =
  | { kind: 'user'; key: string; message: Message }
  | { kind: 'synthetic'; key: string; message: Message }
  | { kind: 'assistant_turn'; key: string; runId?: string; primary: Message; steps: Message[] };

export interface AssistantTurnSummary {
  assistantSteps: Message[];
  lastAssistant: Message;
  lastCommittedAssistant?: Message;
  isStreaming: boolean;
  modelLabel?: string;
  terminalStopReason?: string;
  hasToolsOrThinking: boolean;
  hasProcessOverview: boolean;
  actionCount: number;
  thinkingCount: number;
  processDurationMs: number;
  totalCostUsd: number | null;
  unknownActions: ActionItem[];
}

function sameMessageList(a: Message[], b: Message[]): boolean {
  if (a === b) return true;
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i += 1) {
    if (a[i] !== b[i]) return false;
  }
  return true;
}

function isToolUseStopReason(stopReason?: string): boolean {
  return stopReason === 'toolUse' || stopReason === 'tool_use';
}

// Forked child sessions clear messages.run_id in SQLite while preserving step_no, stop_reason,
// and synthetic metadata; reconstruct contiguous single-turn steps deterministically without
// merging unrelated turns.
function canJoinForkedRun(openSteps: Message[], next: Message): boolean {
  const prev = openSteps[openSteps.length - 1];
  if (!prev) return false;

  let lastAssistant: Message | undefined;
  for (let i = openSteps.length - 1; i >= 0; i -= 1) {
    if (openSteps[i].role === 'assistant') {
      lastAssistant = openSteps[i];
      break;
    }
  }
  if (!lastAssistant || lastAssistant.stepNumber <= 0) return false;

  if (next.role === 'user' && next.synthetic) {
    if (next.syntheticSource === 'handoff') return false;
    return next.stepNumber >= lastAssistant.stepNumber;
  }

  if (next.role === 'assistant') {
    if (next.stepNumber <= 0) return false;
    if (prev.role === 'user' && prev.synthetic && prev.syntheticSource !== 'handoff') {
      return next.stepNumber >= lastAssistant.stepNumber;
    }
    return (
      isToolUseStopReason(lastAssistant.stopReason) &&
      next.stepNumber > lastAssistant.stepNumber
    );
  }

  return false;
}

export function groupDialogueTurns(
  messages: Message[],
  prevByKey?: ReadonlyMap<string, DialogueTurn>
): DialogueTurn[] {
  const rawTurns: DialogueTurn[] = [];
  let openAssistant: Extract<DialogueTurn, { kind: 'assistant_turn' }> | null = null;

  for (const msg of messages) {
    if (msg.role === 'user' && !msg.synthetic) {
      openAssistant = null;
      rawTurns.push({
        kind: 'user',
        key: msg.renderKey ?? msg.id,
        message: msg,
      });
      continue;
    }

    if (msg.role === 'user' && msg.synthetic) {
      const sameRun = Boolean(
        openAssistant &&
          ((openAssistant.runId && msg.runId === openAssistant.runId) ||
            (!openAssistant.runId && !msg.runId && canJoinForkedRun(openAssistant.steps, msg)))
      );
      if (sameRun && openAssistant) {
        openAssistant.steps.push(msg);
      } else {
        openAssistant = null;
        rawTurns.push({
          kind: 'synthetic',
          key: msg.renderKey ?? msg.id,
          message: msg,
        });
      }
      continue;
    }

    const sameAssistantRun = Boolean(
      openAssistant &&
        ((openAssistant.runId && msg.runId === openAssistant.runId) ||
          (!openAssistant.runId && !msg.runId && canJoinForkedRun(openAssistant.steps, msg)))
    );
    if (sameAssistantRun && openAssistant) {
      openAssistant.steps.push(msg);
      continue;
    }

    openAssistant = {
      kind: 'assistant_turn',
      key: msg.renderKey ?? msg.id,
      runId: msg.runId || undefined,
      primary: msg,
      steps: [msg],
    };
    rawTurns.push(openAssistant);
  }

  if (!prevByKey || prevByKey.size === 0) {
    return rawTurns;
  }

  return rawTurns.map((turn) => {
    const prev = prevByKey.get(turn.key);
    if (!prev || prev.kind !== turn.kind) return turn;
    if (turn.kind === 'assistant_turn' && prev.kind === 'assistant_turn') {
      if (prev.primary === turn.primary && sameMessageList(prev.steps, turn.steps)) {
        return prev;
      }
      return turn;
    }
    if (turn.kind !== 'assistant_turn' && prev.kind !== 'assistant_turn') {
      return prev.message === turn.message ? prev : turn;
    }
    return turn;
  });
}

export function summarizeAssistantTurn(steps: Message[]): AssistantTurnSummary {
  const assistantSteps = steps.filter((step) => step.role === 'assistant');
  const lastAssistant = assistantSteps[assistantSteps.length - 1] ?? steps[steps.length - 1];

  let lastCommittedAssistant: Message | undefined;
  let isStreaming = false;
  let modelLabel: string | undefined;
  let actionCount = 0;
  let thinkingCount = 0;
  let actionDurationMs = 0;
  let earliestMs: number | undefined;
  let latestMs: number | undefined;
  const unknownActions: ActionItem[] = [];

  let allCostKnown = assistantSteps.length > 0;
  let knownCostSum = 0;

  for (const step of assistantSteps) {
    if (step.isStreaming) {
      isStreaming = true;
    } else {
      lastCommittedAssistant = step;
    }
    if (!modelLabel && step.modelLabel) {
      modelLabel = step.modelLabel;
    }
    if (step.thinking) {
      thinkingCount += 1;
      if (step.thinking.durationSec !== undefined && Number.isFinite(step.thinking.durationSec)) {
        actionDurationMs += Math.max(0, Math.round(step.thinking.durationSec * 1000));
      }
    }
    if (step.actions?.length) {
      actionCount += step.actions.length;
      for (const act of step.actions) {
        if (act.durationMs !== undefined && Number.isFinite(act.durationMs)) {
          actionDurationMs += Math.max(0, act.durationMs);
        }
        if (act.state === 'UNKNOWN') {
          unknownActions.push(act);
        }
      }
    }
    if (step.createdAtMs !== undefined && Number.isFinite(step.createdAtMs)) {
      if (earliestMs === undefined || step.createdAtMs < earliestMs) earliestMs = step.createdAtMs;
      if (latestMs === undefined || step.createdAtMs > latestMs) latestMs = step.createdAtMs;
    }

    const costKnown =
      step.metrics?.costStatus !== 'unknown' &&
      typeof step.metrics?.costUsd === 'number' &&
      Number.isFinite(step.metrics.costUsd);
    if (costKnown) {
      knownCostSum += step.metrics!.costUsd!;
    } else {
      allCostKnown = false;
    }
  }

  const wallSpanMs =
    earliestMs !== undefined && latestMs !== undefined && latestMs > earliestMs
      ? latestMs - earliestMs
      : 0;
  const processDurationMs = Math.max(actionDurationMs, wallSpanMs);
  const hasToolsOrThinking = actionCount > 0 || thinkingCount > 0;
  const hasProcessOverview =
    hasToolsOrThinking && (assistantSteps.length > 1 || (thinkingCount > 0 && actionCount > 0));

  const terminalStopReason = !isStreaming ? lastAssistant?.stopReason : undefined;

  return {
    assistantSteps,
    lastAssistant,
    lastCommittedAssistant,
    isStreaming,
    modelLabel,
    terminalStopReason,
    hasToolsOrThinking,
    hasProcessOverview,
    actionCount,
    thinkingCount,
    processDurationMs,
    totalCostUsd: allCostKnown ? knownCostSum : null,
    unknownActions,
  };
}
