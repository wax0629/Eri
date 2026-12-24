import type { EventState } from '../../api/sync';
import type * as DTO from '../../api/types';
import type { ActionState, ModelOption, Project, Session } from '../../types/eri';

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

export function adaptProject(dto: DTO.Project, workspaceStatus?: DTO.WorkspaceStatus): Project {
  return {
    id: dto.id,
    name: dto.name,
    description: dto.repo_ref || undefined,
    repoRef: dto.repo_ref,
    syncStatus: 'local_only',
    originDevice: '本机',
    defaultLocalDir: workspaceStatus?.bound ? workspaceStatus.root_path : null,
    workspaceStatus,
  };
}

export function deriveSessionWorkspaceFields(
  status?: DTO.WorkspaceStatus
): Pick<Session, 'bindingMode' | 'localDir' | 'worktreePath' | 'workspaceStatus'> {
  if (!status) {
    return {
      bindingMode: 'unbound_chat',
      localDir: null,
      worktreePath: null,
    };
  }
  if (status.blocking_reason === 'dedicated_workspace_missing') {
    return {
      bindingMode: 'worktree_missing',
      localDir: null,
      worktreePath: status.root_path || status.binding?.root_path || null,
      workspaceStatus: status,
    };
  }
  if (status.blocking_reason === 'workspace_missing') {
    return {
      bindingMode: 'workspace_missing',
      localDir: status.root_path || status.binding?.root_path || null,
      worktreePath: null,
      workspaceStatus: status,
    };
  }
  if (status.source === 'session') {
    return {
      bindingMode: 'bound_repo',
      localDir: status.root_path || null,
      worktreePath: status.root_path || null,
      workspaceStatus: status,
    };
  }
  if (status.source === 'project') {
    return {
      bindingMode: 'bound_repo',
      localDir: status.root_path || null,
      worktreePath: null,
      workspaceStatus: status,
    };
  }
  if (status.source === 'scratch') {
    return {
      bindingMode: 'scratch',
      localDir: status.root_path || null,
      worktreePath: null,
      workspaceStatus: status,
    };
  }
  return {
    bindingMode: 'unbound_chat',
    localDir: null,
    worktreePath: null,
    workspaceStatus: status,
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
  if (a === b) return a;
  const ra = ACTION_STATE_RANK[a.state];
  const rb = ACTION_STATE_RANK[b.state];
  // Preserve richer HTTP fields while never regressing monotonic action state.
  const primary = rb > ra ? b : a;
  const fallback = rb > ra ? a : b;
  return {
    ...fallback,
    ...primary,
    args_json: primary.args_json ?? fallback.args_json,
    resolved_target: primary.resolved_target || fallback.resolved_target,
    result_content: primary.result_content || fallback.result_content,
    result_is_error: primary.result_is_error ?? fallback.result_is_error,
    result_metadata:
      primary.result_metadata && Object.keys(primary.result_metadata).length > 0
        ? primary.result_metadata
        : fallback.result_metadata,
    edit_diff_ref: primary.edit_diff_ref || fallback.edit_diff_ref,
    started_at: primary.started_at ?? fallback.started_at,
    finished_at: primary.finished_at ?? fallback.finished_at,
  };
}

export interface DerivedSessionsRuntime {
  sessions: Session[];
  runStateBySession: Record<string, 'idle' | 'running' | 'paused'>;
  inboxPausedBySession: Record<string, boolean>;
  activeRunIdBySession: Record<string, string>;
}

function normalizeIsoTimestamp(iso?: string | null): string {
  if (!iso) return '';
  const trimmed = iso.trim();
  const m = /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d+))?(Z|[+-]\d{2}:\d{2})$/.exec(trimmed);
  if (!m) return trimmed;
  if (m[3] === 'Z') return `${m[1]}.${(m[2] ?? '').padEnd(9, '0').slice(0, 9)}Z`;
  const ms = Date.parse(trimmed);
  return Number.isFinite(ms) ? new Date(ms).toISOString().replace('Z', '000000Z') : trimmed;
}

export function adaptSessionsAndRuntime(
  mergedSessions: ReadonlyMap<string, LiveSession>,
  mergedRuns: ReadonlyMap<string, LiveRun>,
  mergedActions: ReadonlyMap<string, LiveAction>,
  deletedSessionIds: ReadonlySet<string>,
  sessionWorkspaces?: ReadonlyMap<string, DTO.WorkspaceStatus>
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
    const runTime = normalizeIsoTimestamp(run.created_at);
    const prevTime = normalizeIsoTimestamp(prevLatest?.created_at);
    if (
      !prevLatest ||
      runTime > prevTime ||
      (runTime === prevTime && run.id >= prevLatest.id)
    ) {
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
    const workspaceFields = deriveSessionWorkspaceFields(sessionWorkspaces?.get(dto.id));
    const latestRun = latestRunBySession.get(dto.id);
    const forkedUpToSeq =
      typeof dto.forked_up_to_seq === 'number' && dto.forked_up_to_seq > 0
        ? dto.forked_up_to_seq
        : undefined;
    const rawHandoffParent =
      typeof dto.metadata?.handoff_parent_session_id === 'string' &&
      dto.metadata.handoff_parent_session_id.trim()
        ? dto.metadata.handoff_parent_session_id.trim()
        : undefined;
    // Forked children inherit handoff_parent_session_id for blob reads; only treat as handoff when not forked.
    const handoffParentSessionId =
      !forkedUpToSeq &&
      rawHandoffParent &&
      (!dto.parent_session_id || dto.parent_session_id === rawHandoffParent)
        ? rawHandoffParent
        : undefined;

    return {
      id: dto.id,
      projectId: dto.project_id ?? '',
      title: displayTitle,
      rawTitle,
      updatedAt: formatShortTimestamp(dto.updated_at ?? dto.created_at),
      modelId: dto.active_model ?? '',
      thinkingLevel: dto.thinking_level ?? '',
      status,
      ...workspaceFields,
      activeRunId: activeRunIdBySession[dto.id] ?? latestRun?.id ?? '',
      version: dto.version ?? 1,
      paused: isPaused,
      archivedAt: dto.archived_at ?? null,
      parentSessionId: dto.parent_session_id || undefined,
      handoffParentSessionId,
      forkedUpToSeq,
      latestRunStatus: latestRun?.status,
      latestRunErrorMessage: latestRun?.error_message || undefined,
    };
  });

  return {
    sessions,
    runStateBySession,
    inboxPausedBySession,
    activeRunIdBySession,
  };
}
