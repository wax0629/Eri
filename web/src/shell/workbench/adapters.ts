import { ApiError } from '../../api/client';
import { stepKey, type Draft, type EventState } from '../../api/sync';
import type * as DTO from '../../api/types';
import type {
  ActionDiff,
  ActionItem,
  ActionState,
  ExecActionMeta,
  ExecTaskOperation,
  ExecTaskStatus,
  Message,
  MessageForkTarget,
  ModelOption,
  Project,
  ReadActionMeta,
  Session,
  WebActionMeta,
  WebErrorKind,
  WebSearchHit,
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
  // Keep richer HTTP fields (args_json, result_content, result_metadata, timestamps) while never regressing state.
  if (rb > ra) {
    return {
      ...a,
      ...b,
      args_json: b.args_json ?? a.args_json,
      resolved_target: b.resolved_target || a.resolved_target,
      result_content: b.result_content || a.result_content,
      result_is_error: b.result_is_error ?? a.result_is_error,
      result_metadata:
        b.result_metadata && Object.keys(b.result_metadata).length > 0
          ? b.result_metadata
          : a.result_metadata,
      edit_diff_ref: b.edit_diff_ref || a.edit_diff_ref,
      started_at: b.started_at ?? a.started_at,
      finished_at: b.finished_at ?? a.finished_at,
    };
  }
  return {
    ...b,
    ...a,
    args_json: a.args_json ?? b.args_json,
    resolved_target: a.resolved_target || b.resolved_target,
    result_content: a.result_content || b.result_content,
    result_is_error: a.result_is_error ?? b.result_is_error,
    result_metadata:
      a.result_metadata && Object.keys(a.result_metadata).length > 0
        ? a.result_metadata
        : b.result_metadata,
    edit_diff_ref: a.edit_diff_ref || b.edit_diff_ref,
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
    const workspaceFields = deriveSessionWorkspaceFields(sessionWorkspaces?.get(dto.id));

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
  const taskAction = parseExecTaskOperation(args.action);
  if (taskAction) {
    const taskId = typeof args.task_id === 'string' ? args.task_id.trim() : '';
    return taskId ? `task:${taskId}:${taskAction}` : `task:${taskAction}`;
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

export function stripWorkspaceTargetPrefix(raw?: string): string {
  if (!raw) return '';
  if (raw.startsWith('workspace:')) {
    return raw.slice('workspace:'.length);
  }
  if (raw.startsWith('file:///')) {
    const rest = raw.slice('file://'.length);
    return /^\/[A-Za-z]:\//.test(rest) ? rest.slice(1) : rest;
  }
  if (raw.startsWith('file:')) {
    const rest = raw.slice('file:'.length);
    if (
      rest.startsWith('/') ||
      rest === '~' ||
      rest.startsWith('~/') ||
      /^[A-Za-z]:[\\/]/.test(rest)
    ) {
      return rest;
    }
  }
  return raw;
}

function countTextLines(text: string): number {
  if (!text) return 0;
  const normalized = text.endsWith('\n') ? text.slice(0, -1) : text;
  if (!normalized) return 0;
  return normalized.split('\n').length;
}

function inferLanguageFromPath(filePath: string): string {
  const dot = filePath.lastIndexOf('.');
  if (dot < 0 || dot === filePath.length - 1) return 'text';
  const ext = filePath.slice(dot + 1).toLowerCase();
  const map: Record<string, string> = {
    ts: 'typescript',
    tsx: 'tsx',
    js: 'javascript',
    jsx: 'jsx',
    go: 'go',
    py: 'python',
    rs: 'rust',
    md: 'markdown',
    json: 'json',
    yaml: 'yaml',
    yml: 'yaml',
    css: 'css',
    html: 'html',
    sh: 'bash',
    sql: 'sql',
  };
  return map[ext] ?? ext;
}

interface ParsedToolOutput {
  headers: Record<string, string>;
  body: string;
  hasSeparator: boolean;
}

function parseToolOutputBlock(raw?: string): ParsedToolOutput {
  if (!raw) return { headers: {}, body: '', hasSeparator: false };
  const normalized = raw.replace(/\r\n/g, '\n');
  let headerSection = normalized;
  let body = '';
  let hasSeparator = false;

  const sepIdx = normalized.indexOf('\n---\n');
  if (sepIdx >= 0) {
    headerSection = normalized.slice(0, sepIdx);
    body = normalized.slice(sepIdx + 5);
    hasSeparator = true;
  } else if (normalized.endsWith('\n---')) {
    headerSection = normalized.slice(0, -4);
    body = '';
    hasSeparator = true;
  }

  const lines = headerSection.split('\n');
  if (lines.length === 0 || !/^[a-z_]+:\s*/.test(lines[0])) {
    return { headers: {}, body: raw, hasSeparator: false };
  }

  const headers: Record<string, string> = {};
  for (const line of lines) {
    const match = /^([a-z_]+):\s*(.*)$/.exec(line);
    if (!match) return { headers: {}, body: raw, hasSeparator: false };
    headers[match[1]] = match[2].trim();
  }
  return { headers, body, hasSeparator };
}

function parseOptionalInt(value?: string): number | undefined {
  if (!value) return undefined;
  const n = Number.parseInt(value, 10);
  return Number.isFinite(n) ? n : undefined;
}

function parseOptionalBool(value?: string): boolean | undefined {
  if (value === 'true') return true;
  if (value === 'false') return false;
  return undefined;
}

function parseExecTaskStatus(value?: string): ExecTaskStatus | undefined {
  switch (value) {
    case 'running':
    case 'exited':
    case 'failed':
    case 'stopped':
    case 'timed_out':
      return value;
    default:
      return undefined;
  }
}

function parseExecTaskOperation(value: unknown): ExecTaskOperation | undefined {
  switch (value) {
    case 'list':
    case 'status':
    case 'output':
    case 'input':
    case 'stop':
      return value;
    default:
      return undefined;
  }
}

function stripBashTargetPrefix(raw?: string): { command: string; daemon: boolean } {
  if (!raw) return { command: '', daemon: false };
  if (raw.startsWith('bash:daemon:')) {
    return { command: raw.slice('bash:daemon:'.length), daemon: true };
  }
  if (raw.startsWith('bash:')) {
    return { command: raw.slice('bash:'.length), daemon: false };
  }
  return { command: raw, daemon: false };
}

function parseTaskTargetString(raw?: string): {
  taskAction?: ExecTaskOperation;
  taskId?: string;
} {
  if (!raw || !raw.startsWith('task:')) return {};
  const rest = raw.slice('task:'.length);
  if (rest === 'list') {
    return { taskAction: 'list' };
  }
  const lastColon = rest.lastIndexOf(':');
  if (lastColon <= 0) {
    const op = parseExecTaskOperation(rest);
    return op ? { taskAction: op } : {};
  }
  const taskId = rest.slice(0, lastColon).trim();
  const taskAction = parseExecTaskOperation(rest.slice(lastColon + 1).trim());
  return {
    taskId: taskId || undefined,
    taskAction,
  };
}

function parseExecOutputBlock(raw?: string): ParsedToolOutput {
  if (!raw) return { headers: {}, body: '', hasSeparator: false };
  const normalized = raw.replace(/\r\n/g, '\n');

  const sepIdx = normalized.indexOf('\n---\n');
  if (sepIdx >= 0 || normalized.endsWith('\n---')) {
    const headerSection = sepIdx >= 0 ? normalized.slice(0, sepIdx) : normalized.slice(0, -4);
    const body = sepIdx >= 0 ? normalized.slice(sepIdx + 5) : '';
    const lines = headerSection.split('\n');
    if (lines.length > 0 && /^(status|action|target|task_id):\s*/.test(lines[0])) {
      const headers: Record<string, string> = {};
      let valid = true;
      for (const line of lines) {
        const match = /^([a-z_]+):\s*(.*)$/.exec(line);
        if (!match) {
          valid = false;
          break;
        }
        headers[match[1]] = match[2].trim();
      }
      if (valid) {
        return { headers, body, hasSeparator: true };
      }
    }
  }

  const lines = normalized.split('\n');
  if (lines.length === 0 || !/^(status|action|target|task_id):\s*/.test(lines[0])) {
    return { headers: {}, body: raw, hasSeparator: false };
  }

  const headers: Record<string, string> = {};
  let bodyStart = lines.length;
  for (let i = 0; i < lines.length; i++) {
    const match = /^([a-z_]+):\s*(.*)$/.exec(lines[i]);
    if (!match) {
      bodyStart = i;
      break;
    }
    headers[match[1]] = match[2].trim();
  }
  const body = bodyStart < lines.length ? lines.slice(bodyStart).join('\n') : '';
  return { headers, body, hasSeparator: false };
}

function resolveExecBlobRef(
  meta: Record<string, string> | undefined,
  headers: Record<string, string>,
  blobPath?: string
): string | undefined {
  const blobActionId = meta?.blob_action_id || headers.blob_action_id;
  if (blobActionId) {
    return blobActionId.startsWith('blob://') ? blobActionId : `blob://${blobActionId}`;
  }
  if (headers.hint) {
    const match = /(blob:\/\/[^\s"']+)/.exec(headers.hint);
    if (match?.[1]) return match[1];
  }
  if (blobPath && blobPath.startsWith('blob://')) {
    return blobPath;
  }
  return undefined;
}

function buildExecMeta(
  toolName: 'bash' | 'task',
  argsJson: Record<string, unknown>,
  action: LiveAction | undefined,
  rawOutput: string,
  state: ActionState,
  isError: boolean
): ExecActionMeta {
  const meta = action?.result_metadata;
  const parsed = parseExecOutputBlock(rawOutput);
  const headers = parsed.headers;
  const hasHeaders = Object.keys(headers).length > 0;

  const targetHint = meta?.target || headers.target || action?.resolved_target;
  const strippedBash = stripBashTargetPrefix(targetHint);
  const parsedTaskTarget = parseTaskTargetString(targetHint);

  const argCommand =
    typeof argsJson.command === 'string' && argsJson.command.trim()
      ? argsJson.command.trim()
      : typeof argsJson.cmd === 'string' && argsJson.cmd.trim()
        ? argsJson.cmd.trim()
        : undefined;

  const command =
    toolName === 'bash'
      ? argCommand || strippedBash.command || undefined
      : headers.command || undefined;

  const taskAction =
    toolName === 'task'
      ? parseExecTaskOperation(meta?.action) ??
        parseExecTaskOperation(headers.action) ??
        parseExecTaskOperation(argsJson.action) ??
        parsedTaskTarget.taskAction
      : undefined;

  const argTaskId =
    typeof argsJson.task_id === 'string' && argsJson.task_id.trim()
      ? argsJson.task_id.trim()
      : undefined;
  const taskId =
    meta?.task_id || headers.task_id || argTaskId || parsedTaskTarget.taskId || undefined;

  const status = parseExecTaskStatus(meta?.status) ?? parseExecTaskStatus(headers.status);
  const exitCode = parseOptionalInt(meta?.exit_code ?? headers.exit_code);
  const daemon =
    parseOptionalBool(meta?.daemon) ??
    parseOptionalBool(headers.daemon) ??
    (argsJson.daemon === true ? true : undefined) ??
    (strippedBash.daemon ? true : undefined);
  const backgrounded =
    parseOptionalBool(meta?.backgrounded) ??
    parseOptionalBool(headers.backgrounded) ??
    (toolName === 'bash' && status === 'running' && state === 'ACCEPTED' ? true : undefined);

  const argCwd =
    typeof argsJson.cwd === 'string' && argsJson.cwd.trim() ? argsJson.cwd.trim() : undefined;
  const cwd = meta?.cwd || headers.cwd || argCwd || undefined;
  const durationMs = parseOptionalInt(meta?.duration_ms ?? headers.duration_ms);

  let nextOffset = parseOptionalInt(meta?.next_offset ?? headers.next_offset);
  let totalBytes = parseOptionalInt(
    meta?.total_bytes ?? meta?.output_bytes ?? headers.total_bytes ?? headers.output_bytes
  );
  let eof = parseOptionalBool(meta?.eof);
  let truncated = parseOptionalBool(meta?.truncated) ?? parseOptionalBool(headers.truncated);

  if (headers.bytes) {
    const bytesMatch = /^(\d+)-(\d+)\s*\/\s*(\d+)/.exec(headers.bytes);
    if (bytesMatch) {
      nextOffset ??= Number.parseInt(bytesMatch[2], 10);
      totalBytes ??= Number.parseInt(bytesMatch[3], 10);
    }
    if (/\beof\b/.test(headers.bytes)) {
      eof ??= true;
    }
    if (/\btruncated\b/.test(headers.bytes)) {
      truncated ??= true;
    }
  }

  const taskCount = parseOptionalInt(meta?.count ?? headers.count);
  const bytesWritten = parseOptionalInt(meta?.bytes_written ?? headers.bytes_written);
  const blobRef = resolveExecBlobRef(meta, headers, action?.blob_path);

  let output: string | undefined;
  if (parsed.hasSeparator) {
    output = parsed.body;
  } else if (hasHeaders) {
    output = parsed.body || undefined;
  } else if (rawOutput) {
    output = rawOutput;
  }

  const errorMessage =
    meta?.error ||
    headers.error ||
    (isError && !hasHeaders && rawOutput ? rawOutput : undefined) ||
    (state !== 'UNKNOWN' && action?.error_message ? action.error_message : undefined);

  return {
    tool: toolName,
    command,
    taskAction,
    taskId,
    status,
    daemon,
    backgrounded,
    exitCode,
    cwd,
    durationMs,
    nextOffset,
    totalBytes,
    eof,
    truncated,
    taskCount,
    bytesWritten,
    blobRef,
    errorMessage,
    output,
  };
}

function parseDiffSummaryCounts(summary?: string): { addedLines: number; removedLines: number } | null {
  if (!summary) return null;
  const match = /\+(\d+)\s*\/?\s*-(\d+)/.exec(summary);
  if (!match) return null;
  return {
    addedLines: Number.parseInt(match[1], 10),
    removedLines: Number.parseInt(match[2], 10),
  };
}

interface ParsedUnifiedPatch {
  hunkCount: number;
  addedLines: number;
  removedLines: number;
  oldContent: string;
  newContent: string;
}

function parseUnifiedPatch(patch: string): ParsedUnifiedPatch {
  const lines = patch.replace(/\r\n/g, '\n').split('\n');
  const oldLines: string[] = [];
  const newLines: string[] = [];
  let hunkCount = 0;
  let addedLines = 0;
  let removedLines = 0;
  let inHunk = false;
  let lastOp: ' ' | '-' | '+' | '' = '';
  let oldNoNewline = false;
  let newNoNewline = false;

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    if (line.startsWith('@@ ')) {
      inHunk = true;
      hunkCount += 1;
      lastOp = '';
      continue;
    }
    if (!inHunk) continue;
    if (line.startsWith('\\ No newline at end of file')) {
      if (lastOp === '-' || lastOp === ' ') oldNoNewline = true;
      if (lastOp === '+' || lastOp === ' ') newNoNewline = true;
      continue;
    }
    if (line === '' && i === lines.length - 1) continue;
    const prefix = line[0];
    const text = line.slice(1);
    if (prefix === ' ') {
      oldLines.push(text);
      newLines.push(text);
      lastOp = ' ';
    } else if (prefix === '-') {
      removedLines += 1;
      oldLines.push(text);
      lastOp = '-';
    } else if (prefix === '+') {
      addedLines += 1;
      newLines.push(text);
      lastOp = '+';
    }
  }

  return {
    hunkCount,
    addedLines,
    removedLines,
    oldContent:
      oldLines.length > 0 ? oldLines.join('\n') + (oldNoNewline ? '' : '\n') : '',
    newContent:
      newLines.length > 0 ? newLines.join('\n') + (newNoNewline ? '' : '\n') : '',
  };
}

function buildCreateUnifiedPatch(filePath: string, content: string): string {
  const total = countTextLines(content);
  if (total === 0) {
    return `--- /dev/null\n+++ b/${filePath}\n`;
  }
  const trimmed = content.endsWith('\n') ? content.slice(0, -1) : content;
  const body = trimmed
    .split('\n')
    .map((line) => `+${line}`)
    .join('\n');
  return `--- /dev/null\n+++ b/${filePath}\n@@ -0,0 +1,${total} @@\n${body}\n`;
}

function buildSimpleEditPatch(filePath: string, oldText: string, newText: string): string {
  const oldLines = oldText ? (oldText.endsWith('\n') ? oldText.slice(0, -1) : oldText).split('\n') : [];
  const newLines = newText ? (newText.endsWith('\n') ? newText.slice(0, -1) : newText).split('\n') : [];
  const body = [
    ...oldLines.map((l) => `-${l}`),
    ...newLines.map((l) => `+${l}`),
  ].join('\n');
  return `--- a/${filePath}\n+++ b/${filePath}\n@@ -1,${oldLines.length} +1,${newLines.length} @@\n${body}\n`;
}

function buildReadMeta(
  targetPath: string,
  meta: Record<string, string> | undefined,
  parsed: ParsedToolOutput
): ReadActionMeta {
  let startLine = parseOptionalInt(meta?.start_line);
  let endLine = parseOptionalInt(meta?.end_line);
  let totalLines = parseOptionalInt(meta?.total_lines);
  let truncated = meta?.truncated === 'true';
  let nextOffset = parseOptionalInt(meta?.next_offset);
  let wrappedLongLines = meta?.wrapped_long_lines === 'true';
  let isBinary = meta?.is_binary === 'true';
  let totalBytes = parseOptionalInt(meta?.total_bytes);

  const linesHeader = parsed.headers.lines;
  if (linesHeader) {
    const rangeMatch = /^(\d+)-(\d+)\s*\/\s*(\d+)/.exec(linesHeader);
    if (rangeMatch) {
      startLine ??= Number.parseInt(rangeMatch[1], 10);
      endLine ??= Number.parseInt(rangeMatch[2], 10);
      totalLines ??= Number.parseInt(rangeMatch[3], 10);
    } else if (/^0\s*\/\s*0\b/.test(linesHeader)) {
      startLine ??= 0;
      endLine ??= 0;
      totalLines ??= 0;
    }
    if (linesHeader.includes('truncated')) truncated = true;
    const nextMatch = /offset=(\d+)/.exec(linesHeader);
    if (nextMatch) nextOffset ??= Number.parseInt(nextMatch[1], 10);
    if (linesHeader.includes('long lines wrapped')) wrappedLongLines = true;
  }

  const binaryHeader = parsed.headers.binary;
  if (binaryHeader && binaryHeader.startsWith('true')) {
    isBinary = true;
    const bytesMatch = /bytes=(\d+)/.exec(binaryHeader);
    if (bytesMatch) totalBytes ??= Number.parseInt(bytesMatch[1], 10);
  }

  let contentPreview: string | undefined;
  if (parsed.hasSeparator && parsed.body) {
    const previewLines = parsed.body.replace(/\r\n/g, '\n').split('\n').slice(0, 6).join('\n');
    contentPreview =
      previewLines.length > 360 ? `${previewLines.slice(0, 360)}…` : previewLines;
  }

  return {
    path: stripWorkspaceTargetPrefix(meta?.path || parsed.headers.target || targetPath),
    startLine,
    endLine,
    totalLines,
    truncated,
    nextOffset,
    wrappedLongLines,
    isBinary,
    totalBytes,
    version: meta?.version || parsed.headers.version || undefined,
    contentPreview,
  };
}

function hasControlOrWhitespace(text: string): boolean {
  for (let i = 0; i < text.length; i++) {
    const code = text.charCodeAt(i);
    if (code <= 0x20 || code === 0x7f) return true;
  }
  return /\s/.test(text);
}

export function sanitizeSafeWebUrl(raw?: string): string | null {
  if (!raw) return null;
  const trimmed = raw.trim();
  if (!trimmed || hasControlOrWhitespace(trimmed)) return null;
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
      return null;
    }
    if (!parsed.hostname || parsed.username || parsed.password) {
      return null;
    }
    return parsed.toString();
  } catch {
    return null;
  }
}

export function extractWebDomain(raw?: string): string | undefined {
  if (!raw) return undefined;
  const trimmed = raw.trim();
  if (!trimmed) return undefined;
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
      return undefined;
    }
    return parsed.hostname ? parsed.hostname.toLowerCase() : undefined;
  } catch {
    return undefined;
  }
}

export function stripWebTargetPrefix(raw?: string): string {
  if (!raw) return '';
  const trimmed = raw.trim();
  if (trimmed.startsWith('web:search:')) {
    return trimmed.slice('web:search:'.length).trim();
  }
  if (/^web:https?:\/\//i.test(trimmed)) {
    return trimmed.slice('web:'.length).trim();
  }
  return trimmed;
}

export function isWebUrlOrCanonicalTarget(raw?: string): boolean {
  if (!raw) return false;
  return /^(?:web:)?https?:\/\//i.test(raw.trim());
}

function isWebReadToolCall(
  toolName: string,
  argsJson: Record<string, unknown>,
  action: LiveAction | undefined,
  parsed: ParsedToolOutput
): boolean {
  if (toolName !== 'read') return false;
  if (action?.result_metadata?.resource_kind === 'web_url') return true;
  if (isWebUrlOrCanonicalTarget(action?.resolved_target)) return true;
  if (isWebUrlOrCanonicalTarget(action?.result_metadata?.target)) return true;
  if (isWebUrlOrCanonicalTarget(action?.result_metadata?.url)) return true;
  if (isWebUrlOrCanonicalTarget(parsed.headers.target)) return true;
  if (typeof argsJson.path === 'string' && isWebUrlOrCanonicalTarget(argsJson.path)) return true;
  return false;
}

function stripEmbeddedTargetsForErrorClassification(raw: string): string {
  // Strip quoted search query prefix (`web search failed for "<query>":`) and embedded URLs so
  // user queries or URL slugs/params (e.g. `/attacks/SSRF`, `?status=200`) cannot hijack error kind.
  return raw
    .replace(/^web search failed for "(?:[^"\\]|\\.)*"\s*:\s*/i, '')
    .replace(/(?:web:)?https?:\/\/[^\s"'<>]+/gi, ' ');
}

export function classifyWebError(
  errorCode?: string,
  errorMessage?: string
): { errorKind: WebErrorKind; httpStatus?: number } {
  const msg = errorMessage?.trim() ?? '';
  const sanitizedMsg = stripEmbeddedTargetsForErrorClassification(msg);
  const statusMatch =
    /\bHTTP\s+(\d{3})\b/i.exec(sanitizedMsg) ??
    /\bstatus(?:\s+code)?[:=\s]+(\d{3})\b/i.exec(sanitizedMsg);
  const parsedStatus = statusMatch ? Number.parseInt(statusMatch[1], 10) : undefined;
  const httpStatus =
    parsedStatus !== undefined && parsedStatus >= 400 && parsedStatus < 600
      ? parsedStatus
      : undefined;

  // 1. Structured backend error_code always takes precedence over heuristic message matching.
  if (errorCode === 'binary_file') {
    return { errorKind: 'binary_unsupported', httpStatus };
  }
  if (errorCode === 'not_found') {
    return { errorKind: 'not_found', httpStatus: httpStatus ?? 404 };
  }
  if (errorCode === 'capability_unavailable') {
    return { errorKind: 'capability_unavailable' };
  }
  if (errorCode === 'invalid_arguments') {
    return { errorKind: 'invalid_request' };
  }

  // 2. Heuristic classification on target-stripped message for generic `read_failed`/`search_failed`.
  if (/unsupported content type|binary file|cannot be read as text/i.test(sanitizedMsg)) {
    return { errorKind: 'binary_unsupported', httpStatus };
  }

  if (
    /blocked web host|\bssrf\b|loopback|private network|private ip|link-local|metadata host/i.test(
      sanitizedMsg
    )
  ) {
    return { errorKind: 'ssrf_blocked', httpStatus };
  }

  if (
    /web request timed out|context deadline exceeded|deadline exceeded|i\/o timeout|timed out|\btimeout\b/i.test(
      sanitizedMsg
    )
  ) {
    return { errorKind: 'timeout', httpStatus };
  }

  if (httpStatus === 404) {
    return { errorKind: 'not_found', httpStatus };
  }

  if (httpStatus !== undefined) {
    return { errorKind: 'http_status', httpStatus };
  }

  if (/too many redirects|redirect loop/i.test(sanitizedMsg)) {
    return { errorKind: 'too_many_redirects' };
  }

  if (/response body too large|body too large/i.test(sanitizedMsg)) {
    return { errorKind: 'body_too_large' };
  }

  if (
    /web host unreachable|no such host|connection refused|connection reset|dial tcp|tls:|x509:|unreachable/i.test(
      sanitizedMsg
    )
  ) {
    return { errorKind: 'unreachable' };
  }

  if (
    /web search unavailable|not enabled in this runtime|capability unavailable|search provider is disabled|web client is not configured/i.test(
      sanitizedMsg
    )
  ) {
    return { errorKind: 'capability_unavailable' };
  }

  if (
    /invalid web url|invalid search arguments|invalid read arguments|invalid resource target/i.test(
      sanitizedMsg
    )
  ) {
    return { errorKind: 'invalid_request' };
  }

  return { errorKind: 'unknown' };
}

function parseStringArrayArg(value: unknown): string[] | undefined {
  if (!Array.isArray(value)) return undefined;
  const cleaned = value
    .filter((entry): entry is string => typeof entry === 'string')
    .map((entry) => entry.trim())
    .filter(Boolean);
  return cleaned.length > 0 ? cleaned : undefined;
}

interface ParsedSearchHitsResult {
  hits: WebSearchHit[];
  filteredHitCount: number;
  parsedBody: boolean;
}

function parseSearchResultHits(body: string): ParsedSearchHitsResult {
  const normalized = body.replace(/\r\n/g, '\n').trim();
  if (!normalized) {
    return { hits: [], filteredHitCount: 0, parsedBody: false };
  }
  if (/^No web results found\b/i.test(normalized)) {
    return { hits: [], filteredHitCount: 0, parsedBody: true };
  }

  const lines = normalized.split('\n');
  interface DraftHit {
    title: string;
    url?: string;
    source?: string;
    publishedAt?: string;
    snippet?: string;
  }

  const drafts: DraftHit[] = [];
  let current: DraftHit | null = null;

  for (const line of lines) {
    const titleMatch = /^\d+\.\s+(.*)$/.exec(line);
    if (titleMatch) {
      if (current) drafts.push(current);
      current = { title: titleMatch[1].trim() };
      continue;
    }
    if (!current) continue;
    const fieldMatch = /^\s+(url|source|published_at|snippet):\s*(.*)$/.exec(line);
    if (fieldMatch) {
      const key = fieldMatch[1];
      const val = fieldMatch[2].trim();
      if (key === 'url') current.url = val;
      else if (key === 'source') current.source = val;
      else if (key === 'published_at') current.publishedAt = val;
      else if (key === 'snippet') current.snippet = val;
    }
  }
  if (current) drafts.push(current);

  if (drafts.length === 0) {
    return { hits: [], filteredHitCount: 0, parsedBody: false };
  }

  const hits: WebSearchHit[] = [];
  let filteredHitCount = 0;

  for (const draft of drafts) {
    const safeUrl = sanitizeSafeWebUrl(draft.url);
    if (!safeUrl) {
      filteredHitCount += 1;
      continue;
    }
    const domain =
      (draft.source && !/^[a-z][a-z0-9+.-]*:/i.test(draft.source) ? draft.source : undefined) ||
      extractWebDomain(safeUrl) ||
      '';
    hits.push({
      title: draft.title || domain || safeUrl,
      url: safeUrl,
      domain,
      snippet: draft.snippet || undefined,
      publishedAt: draft.publishedAt || undefined,
    });
  }

  return { hits, filteredHitCount, parsedBody: true };
}

function buildWebSearchMeta(
  argsJson: Record<string, unknown>,
  action: LiveAction | undefined,
  parsed: ParsedToolOutput,
  rawOutput: string,
  state: ActionState,
  isError: boolean
): WebActionMeta {
  const meta = action?.result_metadata;
  const argQuery =
    typeof argsJson.query === 'string' && argsJson.query.trim()
      ? argsJson.query.trim()
      : undefined;
  const targetQuery = stripWebTargetPrefix(
    meta?.target || parsed.headers.target || action?.resolved_target
  );
  const query = meta?.query || parsed.headers.query || argQuery || targetQuery || undefined;
  const provider = meta?.provider || parsed.headers.provider || undefined;
  const sourceTrust = meta?.source_trust || parsed.headers.source_trust || undefined;
  const allowedDomains = parseStringArrayArg(argsJson.allowed_domains);
  const blockedDomains = parseStringArrayArg(argsJson.blocked_domains);
  const recency =
    typeof argsJson.recency === 'string' && argsJson.recency.trim()
      ? argsJson.recency.trim()
      : undefined;

  if (isError) {
    const errorCode = meta?.error_code || undefined;
    const errorMessage =
      rawOutput.trim() ||
      (state !== 'UNKNOWN' ? action?.error_message?.trim() : undefined) ||
      action?.result_summary?.trim() ||
      undefined;
    const { errorKind, httpStatus } = classifyWebError(errorCode, errorMessage);
    return {
      kind: 'search',
      query,
      provider,
      allowedDomains,
      blockedDomains,
      recency,
      sourceTrust,
      errorCode,
      errorKind,
      httpStatus,
      errorMessage,
    };
  }

  const parsedHits = parsed.hasSeparator
    ? parseSearchResultHits(parsed.body)
    : { hits: [], filteredHitCount: 0, parsedBody: false };
  const reportedCount = parseOptionalInt(meta?.result_count ?? parsed.headers.results);
  const resultCount = parsedHits.parsedBody ? parsedHits.hits.length : reportedCount;

  return {
    kind: 'search',
    query,
    provider,
    hits: parsedHits.parsedBody ? parsedHits.hits : undefined,
    resultCount,
    filteredHitCount: parsedHits.filteredHitCount > 0 ? parsedHits.filteredHitCount : undefined,
    allowedDomains,
    blockedDomains,
    recency,
    sourceTrust,
  };
}

function buildWebReadMeta(
  argsJson: Record<string, unknown>,
  action: LiveAction | undefined,
  parsed: ParsedToolOutput,
  rawOutput: string,
  state: ActionState,
  isError: boolean
): WebActionMeta {
  const meta = action?.result_metadata;
  const argPath =
    typeof argsJson.path === 'string' && argsJson.path.trim() ? argsJson.path.trim() : undefined;
  const rawUrl =
    meta?.url ||
    stripWebTargetPrefix(meta?.target || parsed.headers.target || action?.resolved_target) ||
    stripWebTargetPrefix(argPath) ||
    undefined;
  const url = rawUrl || undefined;
  const rawFinalUrl = (meta?.final_url || parsed.headers.final_url || '').trim();
  const normalizedUrl = sanitizeSafeWebUrl(url);
  const normalizedFinalUrl = sanitizeSafeWebUrl(rawFinalUrl);
  const isEquivalentNormalizedUrl =
    Boolean(normalizedUrl && normalizedFinalUrl && normalizedUrl === normalizedFinalUrl) ||
    (Boolean(rawFinalUrl) && rawFinalUrl === url);
  const finalUrl = rawFinalUrl && !isEquivalentNormalizedUrl ? rawFinalUrl : undefined;
  const domain = extractWebDomain(url);
  const finalDomain = extractWebDomain(finalUrl);
  const title = (meta?.title || parsed.headers.title || '').trim() || undefined;
  const contentType = (meta?.content_type || parsed.headers.content_type || '').trim() || undefined;

  if (isError) {
    const errorCode = meta?.error_code || undefined;
    const errorMessage =
      rawOutput.trim() ||
      (state !== 'UNKNOWN' ? action?.error_message?.trim() : undefined) ||
      action?.result_summary?.trim() ||
      undefined;
    const { errorKind, httpStatus } = classifyWebError(errorCode, errorMessage);
    return {
      kind: 'web_read',
      url,
      finalUrl,
      domain,
      finalDomain,
      title,
      contentType,
      errorCode,
      errorKind,
      httpStatus,
      errorMessage,
    };
  }

  let startLine = parseOptionalInt(meta?.start_line);
  let endLine = parseOptionalInt(meta?.end_line);
  let totalLines = parseOptionalInt(meta?.total_lines);
  let truncated = meta?.truncated === 'true';
  let nextOffset = parseOptionalInt(meta?.next_offset);

  const linesHeader = parsed.headers.lines;
  if (linesHeader) {
    const rangeMatch = /^(\d+)-(\d+)\s*\/\s*(\d+)/.exec(linesHeader);
    if (rangeMatch) {
      startLine ??= Number.parseInt(rangeMatch[1], 10);
      endLine ??= Number.parseInt(rangeMatch[2], 10);
      totalLines ??= Number.parseInt(rangeMatch[3], 10);
    } else if (/^0\s*\/\s*0\b/.test(linesHeader)) {
      startLine ??= 0;
      endLine ??= 0;
      totalLines ??= 0;
    }
    if (linesHeader.includes('truncated')) truncated = true;
    const nextMatch = /offset=(\d+)/.exec(linesHeader);
    if (nextMatch) nextOffset ??= Number.parseInt(nextMatch[1], 10);
  }

  const content = parsed.hasSeparator ? parsed.body : undefined;

  return {
    kind: 'web_read',
    url,
    finalUrl,
    domain,
    finalDomain,
    title,
    contentType,
    content,
    startLine,
    endLine,
    totalLines,
    truncated: truncated || undefined,
    nextOffset,
    sourceTrust: meta?.source_trust || parsed.headers.source_trust || 'untrusted_external_web',
  };
}

function buildFileActionDiff(
  toolName: string,
  itemId: string,
  filePath: string,
  argsJson: Record<string, unknown>,
  action: LiveAction | undefined,
  parsed: ParsedToolOutput,
  stepNo: number
): ActionDiff | undefined {
  if (!filePath) return undefined;
  const meta = action?.result_metadata;
  const diffRef = action?.edit_diff_ref || meta?.edit_diff_ref || parsed.headers.edit_diff_ref || '';
  const summaryCounts = parseDiffSummaryCounts(meta?.diff_summary || parsed.headers.diff_summary);
  const timestamp = formatShortTimestamp(action?.finished_at ?? action?.created_at);

  if (toolName === 'write') {
    if (typeof argsJson.content !== 'string') return undefined;
    const newContent = argsJson.content;
    const explicitCreated =
      meta?.created === 'true'
        ? true
        : meta?.created === 'false'
          ? false
          : parsed.headers.status === 'created'
            ? true
            : parsed.headers.status === 'updated'
              ? false
              : diffRef.startsWith('diff:create:')
                ? true
                : diffRef.startsWith('diff:edit:')
                  ? false
                  : true;
    const addedLines = summaryCounts?.addedLines ?? countTextLines(newContent);
    const removedLines = summaryCounts?.removedLines ?? 0;
    const totalLines = countTextLines(newContent);
    return {
      actionId: itemId,
      filePath,
      language: inferLanguageFromPath(filePath),
      operation: 'write',
      isNewFile: explicitCreated,
      addedLines,
      removedLines,
      oldContent: '',
      newContent,
      unifiedPatch: buildCreateUnifiedPatch(filePath, newContent),
      timestamp,
      stepNumber: action?.step_no ?? stepNo,
      summary: explicitCreated
        ? `创建 ${filePath}（${totalLines} 行）`
        : `覆写 ${filePath}（+${addedLines}/-${removedLines}）`,
    };
  }

  if (toolName === 'edit') {
    const patchBody =
      parsed.hasSeparator && (parsed.body.includes('@@ ') || parsed.body.startsWith('--- '))
        ? parsed.body
        : '';
    const parsedPatch = patchBody ? parseUnifiedPatch(patchBody) : null;
    const argOld = typeof argsJson.old_text === 'string' ? argsJson.old_text : undefined;
    const argNew = typeof argsJson.new_text === 'string' ? argsJson.new_text : undefined;

    let oldContent: string;
    let newContent: string;
    if (parsedPatch && parsedPatch.hunkCount === 1 && (parsedPatch.oldContent || parsedPatch.newContent)) {
      oldContent = parsedPatch.oldContent;
      newContent = parsedPatch.newContent;
    } else if (argOld !== undefined && argNew !== undefined) {
      oldContent = argOld;
      newContent = argNew;
    } else if (parsedPatch && parsedPatch.hunkCount > 0) {
      oldContent = parsedPatch.oldContent;
      newContent = parsedPatch.newContent;
    } else {
      return undefined;
    }

    const addedLines = summaryCounts?.addedLines ?? parsedPatch?.addedLines ?? countTextLines(newContent);
    const removedLines =
      summaryCounts?.removedLines ?? parsedPatch?.removedLines ?? countTextLines(oldContent);

    return {
      actionId: itemId,
      filePath,
      language: inferLanguageFromPath(filePath),
      operation: 'edit',
      isNewFile: false,
      addedLines,
      removedLines,
      oldContent,
      newContent,
      unifiedPatch: patchBody || buildSimpleEditPatch(filePath, oldContent, newContent),
      timestamp,
      stepNumber: action?.step_no ?? stepNo,
      summary: `修改 ${filePath}（+${addedLines}/-${removedLines}）`,
    };
  }

  return undefined;
}

function buildActionItem(
  toolUse: (DTO.ContentBlock & { arguments_delta?: string; ended?: boolean }) | undefined,
  action: LiveAction | undefined,
  toolResult: DTO.ContentBlock | undefined,
  fallbackId: string,
  stepNo = 0
): ActionItem {
  const argsJson =
    action?.args_json && Object.keys(action.args_json).length > 0
      ? action.args_json
      : parseArgsJson(toolUse?.tool_input, toolUse?.arguments_delta);
  const toolName = action?.tool_name || toolUse?.tool_name || 'tool';
  const rawTarget =
    action?.result_metadata?.path ||
    action?.resolved_target ||
    extractTargetFromArgs(argsJson);
  const targetPath = rawTarget ? stripWorkspaceTargetPrefix(rawTarget) : undefined;
  const state: ActionState =
    action?.state ??
    (toolResult ? 'ACCEPTED' : toolUse?.ended ? 'pending' : 'running');
  const isError = Boolean(
    action?.result_is_error ||
      toolResult?.is_error ||
      (state === 'ACCEPTED' && Boolean(action?.error_message))
  );
  const rawOutput = action?.result_content || toolResult?.tool_output || '';
  const parsedOutput = parseToolOutputBlock(rawOutput);
  const itemId = action?.id || fallbackId;

  const isSearchTool = toolName === 'search';
  const isWebRead = isWebReadToolCall(toolName, argsJson, action, parsedOutput);
  const isReadTool = (toolName === 'read' || toolName === 'read_file') && !isWebRead;
  const readMeta =
    isReadTool && !isError && (state === 'ACCEPTED' || Boolean(rawOutput))
      ? buildReadMeta(targetPath ?? '', action?.result_metadata, parsedOutput)
      : undefined;

  const webMeta = isSearchTool
    ? buildWebSearchMeta(argsJson, action, parsedOutput, rawOutput, state, isError)
    : isWebRead
      ? buildWebReadMeta(argsJson, action, parsedOutput, rawOutput, state, isError)
      : undefined;

  const execMeta =
    toolName === 'bash' || toolName === 'task'
      ? buildExecMeta(toolName, argsJson, action, rawOutput, state, isError)
      : undefined;

  const diff =
    (toolName === 'write' || toolName === 'edit') && state === 'ACCEPTED' && !isError
      ? buildFileActionDiff(
          toolName,
          itemId,
          targetPath ?? '',
          argsJson,
          action,
          parsedOutput,
          stepNo
        )
      : undefined;

  const outputPreview =
    action?.result_summary ||
    action?.result_content ||
    toolResult?.tool_output ||
    (state !== 'UNKNOWN' ? action?.error_message : undefined) ||
    undefined;

  const defaultSideEffect =
    toolName === 'write' ||
    toolName === 'edit' ||
    toolName === 'bash' ||
    (toolName === 'task' && (execMeta?.taskAction === 'input' || execMeta?.taskAction === 'stop'));

  return {
    id: itemId,
    toolName,
    category: (action?.side_effect ?? defaultSideEffect) ? 'side_effect' : 'read_only',
    state,
    isError: isError || undefined,
    title: formatActionTitle(toolName, targetPath),
    targetPath,
    argsSummary: summarizeArgs(argsJson, targetPath),
    argsJson,
    outputPreview,
    durationMs: computeDurationMs(action?.started_at, action?.finished_at) ?? execMeta?.durationMs,
    policyReason:
      state === 'BLOCKED'
        ? action?.error_message || action?.result_summary || '已被策略拦截'
        : undefined,
    recoveryHint:
      state === 'UNKNOWN'
        ? action?.error_message ||
          '进程在 side_effect 执行期间中断，内核不会自动重跑；请核对实际状态后再决定后续操作。'
        : undefined,
    readMeta,
    execMeta,
    webMeta,
    diff,
    blobRef: action?.blob_path || execMeta?.blobRef || undefined,
  };
}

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

interface TerminalTaskObservation {
  status: Exclude<ExecTaskStatus, 'running'>;
  exitCode?: number;
  durationMs?: number;
  totalBytes?: number;
  daemon?: boolean;
  errorMessage?: string;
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

export type DialogueMessageCache = Map<string, CommittedMessageCacheEntry>;

const EMPTY_LIVE_ACTIONS: LiveAction[] = [];
const EMPTY_SCOPED_TOOL_RESULTS: ScopedToolResultEntry[] = [];

function sameStringRecord(
  a?: Record<string, string>,
  b?: Record<string, string>
): boolean {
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
      const adapted: Message = {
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

export function formatApiError(error: unknown, fallback: string): string {
  if (error instanceof ApiError) {
    if (error.code === 'auth_not_configured') {
      return '当前模型服务尚未配置凭据，请在「工作台设置 → 模型服务」中配置 API Key';
    }
    if (error.code === 'runtime_closed') {
      return '后端 Runtime 正在关闭或未连接';
    }
    if (error.code === 'dedicated_workspace_missing') {
      return '会话专用目录在本机不存在或不可访问，已拒绝静默回退';
    }
    if (error.code === 'workspace_missing') {
      return '目标目录在本机不存在或不可访问，请核对路径后重试';
    }
    if (error.code === 'workspace_unbound') {
      return '当前尚未绑定本地工作目录';
    }
    if (error.code === 'file_too_large') {
      return '文件体积超过只读预览上限（10 MiB）';
    }
    if (error.code === 'forbidden' && error.details?.reason === 'path_escape') {
      return '目标路径超出当前工作区根目录范围';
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
