import {
  api,
  ApiError,
  pageWithFallback,
  type ApiClient,
  type SnapshotClient,
} from '../../api/client';
import {
  formatWorktreeError,
  getWorktreeErrorCode,
  isWorktreeErrorCode,
  worktreeApi,
  type CreateWorktreeRequest,
  type GitStatus,
  type WorktreeApi,
  type WorktreeInfo,
} from '../../api/worktree';
import {
  startEvents,
  stepKey,
  type EriEvent,
  type EventSnapshot,
  type EventState,
} from '../../api/sync';
import type * as DTO from '../../api/types';
import type {
  Message,
  ModelOption,
  Project,
  QueuedSteer,
  Session,
  WorkspaceMutationResult,
  WorkspaceUnbindResult,
} from '../../types/eri';
import {
  adaptGroupedModels,
  adaptProject,
  adaptSessionsAndRuntime,
  buildDialogueMessages,
  deriveSessionWorkspaceFields,
  formatApiError,
  mergeLiveAction,
  mergeLiveRun,
  mergeLiveSession,
  resolveModelLabel,
  type DialogueMessageCache,
  type LiveAction,
  type LiveMessage,
  type LiveRun,
  type LiveSession,
  type StepMeta,
} from './adapters';
import { EMPTY_DRAFT_SESSION, EMPTY_GROUPED_MODELS } from './defaults';
import {
  alignThinkingLevelForModel,
  findModelThinkingCapability,
  getThinkingLevelLabel,
} from './thinking';

const PAGE_LIMIT = 200;

async function fetchAllPages<T>(
  load: (query: DTO.PageQuery) => Promise<DTO.Page<T>>
): Promise<T[]> {
  const items: T[] = [];
  const seenMarkers = new Set<string>();
  let marker: string | undefined;
  while (true) {
    const page = await pageWithFallback(load, { marker, limit: PAGE_LIMIT });
    if (page.restarted) {
      items.length = 0;
      seenMarkers.clear();
    }
    items.push(...page.items);
    if (!page.has_more || !page.next_marker) break;
    if (seenMarkers.has(page.next_marker)) {
      throw new Error('分页游标重复，已中止历史加载');
    }
    seenMarkers.add(page.next_marker);
    marker = page.next_marker;
  }
  return items;
}

function isAmbiguousSubmitError(error: unknown): boolean {
  if (!(error instanceof ApiError)) return true;
  return (
    error.status === 0 ||
    error.status === 502 ||
    error.status === 503 ||
    error.status === 504
  );
}

let keyCounter = 0;
function createIdempotencyKey(prefix: string): string {
  const randomUuid =
    typeof globalThis.crypto !== 'undefined' &&
    typeof globalThis.crypto.randomUUID === 'function'
      ? globalThis.crypto.randomUUID()
      : `${Date.now().toString(36)}-${(++keyCounter).toString(36)}-${Math.random()
          .toString(36)
          .slice(2, 10)}`;
  return `${prefix}-${randomUuid}`;
}

function isSameSessionSnapshot(a: Session, b: Session): boolean {
  if (a === b) return true;
  const keys = new Set<keyof Session>([
    ...(Object.keys(a) as Array<keyof Session>),
    ...(Object.keys(b) as Array<keyof Session>),
  ]);
  for (const key of keys) {
    if (!Object.is(a[key], b[key])) return false;
  }
  return true;
}

function deriveInitialTitle(text: string): string {
  const firstLine = text.split(/\r?\n/, 1)[0]?.trim() ?? '';
  if (!firstLine) return '';
  return firstLine.length > 36 ? `${firstLine.slice(0, 36)}…` : firstLine;
}

interface CoreSnapshot extends EventSnapshot {
  capabilities: DTO.RuntimeCapabilities;
  models: DTO.GroupedModels;
  projects: DTO.Project[];
  projectWorkspaces: Record<string, DTO.WorkspaceStatus>;
  sessionWorkspaces: Record<string, DTO.WorkspaceStatus>;
  loadedSessionId: string;
  checkedInboxIds: string[];
  selectionEpochAtStart: number;
  projectEpochAtStart: number;
  workspaceEpochAtStart: number;
}

type PendingProjectMutation =
  | { type: 'upsert'; project: DTO.Project; epoch: number }
  | { type: 'delete'; epoch: number };

interface PendingRetrySubmission {
  text: string;
  mode: 'send' | 'steer';
  idempotencyKey: string;
  thinkingLevel?: DTO.ThinkingLevel | '';
}

interface SessionHydration {
  messages: DTO.Message[];
  runs: DTO.Run[];
  actions: DTO.Action[];
}

export interface WorktreeCreateResult {
  ok: boolean;
  info?: WorktreeInfo;
  status?: DTO.WorkspaceStatus | null;
  error?: string;
  code?: string;
}

export interface WorktreeRemoveResult {
  ok: boolean;
  dirty?: boolean;
  error?: string;
  code?: string;
}

const controllerByRefreshRef = new WeakMap<
  () => Promise<DTO.WorkspaceStatus | null>,
  WorkbenchController
>();

export function getWorktreeController(
  refreshActiveWorkspace?: () => Promise<DTO.WorkspaceStatus | null>
): WorkbenchController | null {
  return refreshActiveWorkspace
    ? (controllerByRefreshRef.get(refreshActiveWorkspace) ?? null)
    : null;
}

export interface WorkbenchLiveSnapshot {
  runtimeCapabilities: DTO.RuntimeCapabilities | null;
  runtimeConnected: boolean;
  initialLoading: boolean;
  sessionLoading: boolean;
  resyncing: boolean;
  groupedModels: DTO.GroupedModels;
  models: ModelOption[];
  projects: Project[];
  sessions: Session[];
  activeSessionId: string;
  activeSession: Session;
  draftProjectId: string;
  projectWorkspaces: Record<string, DTO.WorkspaceStatus>;
  sessionWorkspaces: Record<string, DTO.WorkspaceStatus>;
  sessionGitStatuses: Record<string, GitStatus>;
  workspaceRevision: number;
  messagesBySession: Record<string, Message[]>;
  activeMessages: Message[];
  runStateBySession: Record<string, 'idle' | 'running' | 'paused'>;
  inboxPausedBySession: Record<string, boolean>;
  isRunActive: boolean;
  isRunPaused: boolean;
  queuedSteers: QueuedSteer[];
}

export interface WorkbenchControllerOptions {
  client?: ApiClient;
  worktreeClient?: WorktreeApi;
  subscribeEvents?: typeof startEvents;
  onNotify?: (message: string) => void;
}

export class WorkbenchController {
  private readonly client: ApiClient;
  private readonly worktreeClient: WorktreeApi;
  private readonly subscribeEvents: typeof startEvents;
  private readonly onNotify?: (message: string) => void;

  private readonly listeners = new Set<() => void>();
  private stopStream: (() => void) | null = null;

  private capabilities: DTO.RuntimeCapabilities | null = null;
  private runtimeConnected = false;
  private initialLoading = true;
  private sessionLoading = false;
  private resyncing = false;

  private groupedModels: DTO.GroupedModels = EMPTY_GROUPED_MODELS;
  private rawProjects: DTO.Project[] = [];
  private eventState: EventState | null = null;

  private hydratedBySession = new Map<string, SessionHydration>();
  private hydratedSessionIds = new Set<string>();
  private hydratingSessionIds = new Set<string>();
  private sessionMutations = new Map<string, DTO.Session>();
  private deletedSessionIds = new Set<string>();
  private pendingProjectMutations = new Map<string, PendingProjectMutation>();
  private pendingRetrySubmission = new Map<string, PendingRetrySubmission>();
  private projectWorkspaces = new Map<string, DTO.WorkspaceStatus>();
  private sessionWorkspaces = new Map<string, DTO.WorkspaceStatus>();
  private sessionGitStatuses = new Map<string, GitStatus>();
  private managedWorktreeSessions = new Set<string>();
  private gitStatusRequestSeq = new Map<string, number>();
  private seenMutatedActionIds = new Set<string>();
  private workspaceRevision = 0;
  private workspaceMutationEpoch = 0;
  private stepMeta: Record<string, StepMeta> = {};
  private trackedSteers = new Map<string, QueuedSteer[]>();

  private activeSessionId = '';
  private draftProjectId = '';
  private explicitDraft = false;
  private draftModelId = '';
  private draftThinkingLevel: DTO.ThinkingLevel | '' = '';
  private hydrateToken = 0;
  private snapshotEpoch = 0;
  private selectionEpoch = 0;
  private projectMutationEpoch = 0;
  private activeRunIdBySession: Record<string, string> = {};

  private dialogueMessageCache = new Map<string, DialogueMessageCache>();
  private cachedActiveRawMessages: LiveMessage[] = [];
  private cachedAllActions: LiveAction[] = [];
  private streamEmitFrameId: number | null = null;
  private streamEmitPending = false;
  private streamEmitToken = 0;

  private cachedSnapshot: WorkbenchLiveSnapshot;

  constructor(options: WorkbenchControllerOptions = {}) {
    this.client = options.client ?? api;
    this.worktreeClient = options.worktreeClient ?? worktreeApi;
    this.subscribeEvents = options.subscribeEvents ?? startEvents;
    this.onNotify = options.onNotify;
    this.cachedSnapshot = this.computeSnapshot();
    controllerByRefreshRef.set(this.refreshActiveWorkspace, this);
  }

  subscribe = (listener: () => void): (() => void) => {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  };

  getSnapshot = (): WorkbenchLiveSnapshot => this.cachedSnapshot;

  private notify(message: string) {
    this.onNotify?.(message);
  }

  private getSessionMessageCache(sessionId: string): DialogueMessageCache {
    let cache = this.dialogueMessageCache.get(sessionId);
    if (!cache) {
      cache = new Map();
      this.dialogueMessageCache.set(sessionId, cache);
    }
    return cache;
  }

  private cancelScheduledStreamEmit() {
    this.streamEmitToken += 1;
    if (this.streamEmitFrameId !== null) {
      if (typeof globalThis.cancelAnimationFrame === 'function') {
        globalThis.cancelAnimationFrame(this.streamEmitFrameId);
      }
      this.streamEmitFrameId = null;
    }
    this.streamEmitPending = false;
  }

  private flushPendingStreamEmit() {
    if (!this.streamEmitPending && this.streamEmitFrameId === null) {
      return;
    }
    this.emitStreamDrafts();
  }

  private scheduleStreamEmit() {
    if (typeof globalThis.requestAnimationFrame !== 'function') {
      this.emitStreamDrafts();
      return;
    }
    this.streamEmitPending = true;
    if (this.streamEmitFrameId !== null) {
      return;
    }
    const token = ++this.streamEmitToken;
    const frameId = globalThis.requestAnimationFrame(() => {
      if (token !== this.streamEmitToken) {
        return;
      }
      this.streamEmitFrameId = null;
      if (!this.streamEmitPending) {
        return;
      }
      this.streamEmitPending = false;
      this.emitStreamDrafts();
    });
    if (token === this.streamEmitToken && this.streamEmitPending) {
      this.streamEmitFrameId = frameId;
    }
  }

  private emitStreamDrafts() {
    this.cancelScheduledStreamEmit();
    const prev = this.cachedSnapshot;
    const resolvedActiveId = prev.activeSessionId;
    if (!resolvedActiveId) {
      return;
    }

    const allDrafts = this.eventState ? [...this.eventState.drafts.values()] : [];
    const nextActiveMessages = buildDialogueMessages(
      resolvedActiveId,
      this.cachedActiveRawMessages,
      this.cachedAllActions,
      allDrafts,
      this.stepMeta,
      prev.models,
      this.getSessionMessageCache(resolvedActiveId)
    );

    this.cachedSnapshot = {
      ...prev,
      messagesBySession: { [resolvedActiveId]: nextActiveMessages },
      activeMessages: nextActiveMessages,
    };
    for (const listener of this.listeners) {
      listener();
    }
  }

  private emit() {
    this.cancelScheduledStreamEmit();
    this.cachedSnapshot = this.computeSnapshot();
    for (const listener of this.listeners) {
      listener();
    }
  }

  start(): () => void {
    this.stopStream?.();
    this.flushPendingStreamEmit();
    this.stopStream = this.subscribeEvents<CoreSnapshot>({
      load: (snapApi) => this.loadSnapshot(snapApi),
      onSnapshot: (state, snap) => this.handleSnapshot(state, snap),
      onChange: (state, event) => this.handleEvent(state, event),
      onError: () => {
        this.runtimeConnected = false;
        this.initialLoading = false;
        this.emit();
      },
    });
    return () => {
      this.stopStream?.();
      this.stopStream = null;
      this.flushPendingStreamEmit();
    };
  }

  private hasWorkspaceModule(caps: DTO.RuntimeCapabilities | null = this.capabilities): boolean {
    return Boolean(caps?.modules?.includes('pkg/modules/workspace'));
  }

  private async loadSnapshot(snapApi: SnapshotClient): Promise<CoreSnapshot> {
    const selectionEpochAtStart = this.selectionEpoch;
    const projectEpochAtStart = this.projectMutationEpoch;
    const workspaceEpochAtStart = this.workspaceMutationEpoch;
    const [capabilities, models, projects, sessions] = await Promise.all([
      snapApi.capabilities(),
      snapApi.getModels(),
      fetchAllPages((q) => snapApi.listProjects(q)),
      fetchAllPages((q) => snapApi.listSessions({ ...q, include_archived: false })),
    ]);

    const preferredId = this.activeSessionId;
    const loadedSessionId = this.explicitDraft
      ? ''
      : preferredId && sessions.some((s) => s.id === preferredId && !s.archived_at)
        ? preferredId
        : (sessions[0]?.id ?? '');

    let messages: DTO.Message[] = [];
    let runs: DTO.Run[] = [];
    let actions: DTO.Action[] = [];

    if (loadedSessionId) {
      const [loadedMessages, loadedRuns] = await Promise.all([
        fetchAllPages((q) => snapApi.listMessages(loadedSessionId, q)),
        fetchAllPages((q) => snapApi.listRuns(loadedSessionId, q)),
      ]);
      messages = loadedMessages;
      runs = loadedRuns;
      actions = await this.fetchActionsForRuns(snapApi, runs, messages);
    }

    const projectWorkspaces: Record<string, DTO.WorkspaceStatus> = {};
    const sessionWorkspaces: Record<string, DTO.WorkspaceStatus> = {};
    if (this.hasWorkspaceModule(capabilities)) {
      const [projWsEntries, sessWs] = await Promise.all([
        Promise.all(
          projects.map(async (p) => {
            try {
              const status = await snapApi.getProjectWorkspace(p.id);
              return [p.id, status] as const;
            } catch (err) {
              if (err instanceof ApiError && err.status === 404) return null;
              throw err;
            }
          })
        ),
        loadedSessionId
          ? snapApi.getSessionWorkspace(loadedSessionId).catch((err) => {
              if (err instanceof ApiError && err.status === 404) return null;
              throw err;
            })
          : Promise.resolve(null),
      ]);
      for (const entry of projWsEntries) {
        if (entry) projectWorkspaces[entry[0]] = entry[1];
      }
      if (loadedSessionId && sessWs) {
        sessionWorkspaces[loadedSessionId] = sessWs;
      }
    }

    const trackedIds: string[] = [];
    for (const list of this.trackedSteers.values()) {
      for (const steer of list) {
        trackedIds.push(steer.id);
      }
    }

    const inbox: DTO.InboxEvent[] = [];
    if (trackedIds.length > 0) {
      const results = await Promise.all(
        trackedIds.map(async (eventId) => {
          try {
            return await snapApi.getInboxEvent(eventId);
          } catch (err) {
            if (err instanceof ApiError && err.status === 404) return null;
            throw err;
          }
        })
      );
      for (const ev of results) {
        if (ev) inbox.push(ev);
      }
    }

    return {
      capabilities,
      models,
      projects,
      projectWorkspaces,
      sessionWorkspaces,
      sessions,
      messages,
      runs,
      actions,
      inbox,
      loadedSessionId,
      checkedInboxIds: trackedIds,
      selectionEpochAtStart,
      projectEpochAtStart,
      workspaceEpochAtStart,
    };
  }

  private async fetchActionsForRuns(
    clientLike: Pick<SnapshotClient, 'listActions'>,
    runs: DTO.Run[],
    messages: DTO.Message[]
  ): Promise<DTO.Action[]> {
    const runIds = new Set<string>();
    for (const r of runs) {
      if (r.id) runIds.add(r.id);
    }
    for (const m of messages) {
      if (m.run_id) runIds.add(m.run_id);
    }
    if (runIds.size === 0) return [];

    const chunks = await Promise.all(
      [...runIds].map(async (runId) => {
        try {
          const res = await clientLike.listActions(runId);
          return res.actions ?? [];
        } catch (err) {
          if (err instanceof ApiError && err.status === 404) return [];
          throw err;
        }
      })
    );
    return chunks.flat();
  }

  private handleSnapshot(state: EventState, snap: CoreSnapshot) {
    this.snapshotEpoch += 1;
    this.capabilities = snap.capabilities;
    this.runtimeConnected = true;
    this.initialLoading = false;
    this.sessionLoading = false;
    this.resyncing = false;
    this.groupedModels = snap.models;

    // Reconcile projects with any mutations confirmed after this snapshot began loading.
    const nextProjectMap = new Map<string, DTO.Project>();
    for (const p of snap.projects) {
      nextProjectMap.set(p.id, p);
    }
    const deletedProjectIdsAfterStart = new Set<string>();
    for (const [pid, mut] of this.pendingProjectMutations.entries()) {
      if (mut.epoch <= snap.projectEpochAtStart) {
        this.pendingProjectMutations.delete(pid);
        continue;
      }
      if (mut.type === 'delete') {
        nextProjectMap.delete(pid);
        deletedProjectIdsAfterStart.add(pid);
      } else {
        nextProjectMap.set(pid, mut.project);
      }
    }
    this.rawProjects = [...nextProjectMap.values()];
    this.eventState = state;

    if (this.hasWorkspaceModule(snap.capabilities)) {
      if (this.workspaceMutationEpoch === snap.workspaceEpochAtStart) {
        this.projectWorkspaces = new Map(
          Object.entries(snap.projectWorkspaces).filter(([pid]) => nextProjectMap.has(pid))
        );
        this.sessionWorkspaces = new Map(Object.entries(snap.sessionWorkspaces));
      } else {
        for (const [pid, st] of Object.entries(snap.projectWorkspaces)) {
          if (nextProjectMap.has(pid) && !this.projectWorkspaces.has(pid)) {
            this.projectWorkspaces.set(pid, st);
          }
        }
        for (const [sid, st] of Object.entries(snap.sessionWorkspaces)) {
          if (!this.sessionWorkspaces.has(sid)) {
            this.sessionWorkspaces.set(sid, st);
          }
        }
      }
    } else {
      this.projectWorkspaces.clear();
      this.sessionWorkspaces.clear();
      this.sessionGitStatuses.clear();
      this.managedWorktreeSessions.clear();
      this.gitStatusRequestSeq.clear();
    }
    this.seenMutatedActionIds.clear();

    this.hydratedBySession.clear();
    this.hydratedSessionIds.clear();
    this.hydratingSessionIds.clear();
    this.dialogueMessageCache.clear();
    if (snap.loadedSessionId) {
      this.hydratedSessionIds.add(snap.loadedSessionId);
    }
    this.sessionMutations.clear();
    if (deletedProjectIdsAfterStart.size > 0) {
      for (const [id, sess] of state.sessions.entries()) {
        if (sess.project_id && deletedProjectIdsAfterStart.has(sess.project_id)) {
          this.sessionMutations.set(id, {
            id: sess.id,
            project_id: '',
            parent_session_id: sess.parent_session_id ?? '',
            forked_up_to_seq: sess.forked_up_to_seq ?? 0,
            title: sess.title ?? '',
            active_model: sess.active_model ?? '',
            thinking_level: sess.thinking_level ?? '',
            paused: Boolean(sess.paused),
            archived_at: sess.archived_at ?? null,
            version: sess.version ?? 1,
            metadata: sess.metadata ?? {},
            created_at: sess.created_at ?? '',
            updated_at: sess.updated_at ?? '',
          });
        }
      }
    }
    this.deletedSessionIds.clear();
    this.stepMeta = {};

    const validSessionIds = new Set(state.sessions.keys());
    if (this.hasWorkspaceModule(snap.capabilities)) {
      for (const sid of [...this.sessionGitStatuses.keys()]) {
        const ws = this.sessionWorkspaces.get(sid);
        if (
          !validSessionIds.has(sid) ||
          (ws &&
            (ws.source !== 'session' ||
              !ws.dir_ready ||
              ws.blocking_reason === 'dedicated_workspace_missing'))
        ) {
          this.sessionGitStatuses.delete(sid);
          this.bumpGitStatusRequestSeq(sid);
        }
      }
      for (const sid of [...this.managedWorktreeSessions]) {
        const ws = this.sessionWorkspaces.get(sid);
        if (
          !validSessionIds.has(sid) ||
          (ws && ws.source !== 'session' && ws.blocking_reason !== 'dedicated_workspace_missing')
        ) {
          this.managedWorktreeSessions.delete(sid);
        }
      }
      for (const sid of [...this.gitStatusRequestSeq.keys()]) {
        if (!validSessionIds.has(sid)) {
          this.gitStatusRequestSeq.delete(sid);
        }
      }
    }
    const checkedSet = new Set(snap.checkedInboxIds);
    for (const [sid, steers] of this.trackedSteers.entries()) {
      if (!validSessionIds.has(sid)) {
        this.trackedSteers.delete(sid);
        continue;
      }
      const next = steers
        .filter((st) => {
          const live = state.inbox.get(st.id);
          if (live) return live.status === 'pending';
          // If it was queried during snapshot and returned 404, drop it.
          return !checkedSet.has(st.id);
        })
        .map((st): QueuedSteer => {
          const live = state.inbox.get(st.id);
          return live
            ? {
                ...st,
                runId: live.run_id || undefined,
                status: st.status === 'canceling' ? 'canceling' : 'pending',
              }
            : st;
        });
      if (next.length > 0) this.trackedSteers.set(sid, next);
      else this.trackedSteers.delete(sid);
    }

    if (this.draftProjectId && !nextProjectMap.has(this.draftProjectId)) {
      this.draftProjectId = '';
    }

    const selectionChangedDuringSnapshot = this.selectionEpoch !== snap.selectionEpochAtStart;
    const currentSelection = this.activeSessionId;
    const currentLiveSession = currentSelection ? state.sessions.get(currentSelection) : undefined;
    let sessionToHydrate = '';

    if (this.explicitDraft) {
      this.activeSessionId = '';
    } else if (
      selectionChangedDuringSnapshot &&
      currentSelection &&
      currentLiveSession &&
      !currentLiveSession.archived_at
    ) {
      this.activeSessionId = currentSelection;
      if (!this.hydratedSessionIds.has(currentSelection)) {
        sessionToHydrate = currentSelection;
        this.sessionLoading = true;
      }
    } else if (snap.loadedSessionId && validSessionIds.has(snap.loadedSessionId)) {
      this.activeSessionId = snap.loadedSessionId;
    } else {
      const nextSessions = this.collectMergedSessions();
      const firstActive = [...nextSessions.values()].find((s) => !s.archived_at);
      this.activeSessionId = firstActive?.id ?? '';
      if (this.activeSessionId && !this.hydratedSessionIds.has(this.activeSessionId)) {
        sessionToHydrate = this.activeSessionId;
        this.sessionLoading = true;
      }
    }

    if (!this.draftModelId) {
      const adaptedModels = adaptGroupedModels(this.groupedModels);
      this.draftModelId = adaptedModels[0]?.id ?? '';
    }
    this.draftThinkingLevel = alignThinkingLevelForModel(
      this.draftThinkingLevel,
      findModelThinkingCapability(this.draftModelId, this.groupedModels)
    );

    this.emit();
    if (sessionToHydrate) {
      void this.hydrateSession(sessionToHydrate);
    }
  }

  private handleEvent(state: EventState, event: EriEvent) {
    const wasConnected = this.runtimeConnected;
    const prevDrafts = this.eventState?.drafts;
    this.eventState = state;
    this.runtimeConnected = true;

    if (event.type === 'run.stream') {
      if (!wasConnected) {
        this.emit();
        return;
      }
      if (event.session_id !== this.cachedSnapshot.activeSessionId || state.drafts === prevDrafts) {
        return;
      }
      if (event.stream.type === 'error') {
        this.emitStreamDrafts();
        return;
      }
      this.scheduleStreamEmit();
      return;
    }

    switch (event.type) {
      case 'resync_required': {
        this.resyncing = true;
        this.stepMeta = {};
        break;
      }
      case 'run.step.started': {
        const key = stepKey(event);
        this.stepMeta[key] = {
          runId: event.run_id,
          model: event.data.model,
          provider: event.data.provider,
          wireApi: event.data.wire_api,
          startedAtMs: Date.now(),
        };
        break;
      }
      case 'run.finished': {
        for (const [key, meta] of Object.entries(this.stepMeta)) {
          if (meta.runId === event.run_id) {
            delete this.stepMeta[key];
          }
        }
        if (event.data.status === 'aborted' || event.data.status === 'failed') {
          const current = this.trackedSteers.get(event.session_id);
          if (current) {
            const next = current.filter(
              (st) => st.runId !== event.run_id || st.status === 'expediting'
            );
            if (next.length > 0) this.trackedSteers.set(event.session_id, next);
            else this.trackedSteers.delete(event.session_id);
          }
        }
        break;
      }
      case 'inbox.updated': {
        const { event_id, session_id, status, run_id } = event.data;
        const current = this.trackedSteers.get(session_id);
        if (current) {
          if (status !== 'pending') {
            const next = current.filter((st) => st.id !== event_id);
            if (next.length > 0) this.trackedSteers.set(session_id, next);
            else this.trackedSteers.delete(session_id);
          } else {
            const next = current.map((st) =>
              st.id === event_id
                ? {
                    ...st,
                    runId: (run_id ?? event.run_id) || undefined,
                  }
                : st
            );
            this.trackedSteers.set(session_id, next);
          }
        }
        break;
      }
      case 'action.updated': {
        const isFileEditTool =
          event.data.tool_name === 'write' || event.data.tool_name === 'edit';
        const isWorkspaceMutatingTool = isFileEditTool || event.data.tool_name === 'bash';
        if (
          event.data.state === 'ACCEPTED' &&
          !event.data.error_message &&
          isWorkspaceMutatingTool &&
          !this.seenMutatedActionIds.has(event.data.action_id)
        ) {
          this.seenMutatedActionIds.add(event.data.action_id);
          this.workspaceRevision += 1;
          const existingWs = this.sessionWorkspaces.get(event.session_id);
          if (isFileEditTool && existingWs && existingWs.source === 'scratch' && !existingWs.dir_ready) {
            this.sessionWorkspaces.set(event.session_id, { ...existingWs, dir_ready: true });
          }
        }
        break;
      }
      case 'session.updated': {
        const sid = event.data.session_id;
        if (event.data.action === 'deleted') {
          this.deletedSessionIds.add(sid);
          this.sessionMutations.delete(sid);
          this.sessionWorkspaces.delete(sid);
          this.sessionGitStatuses.delete(sid);
          this.managedWorktreeSessions.delete(sid);
          this.gitStatusRequestSeq.delete(sid);
          this.hydratedBySession.delete(sid);
          this.hydratedSessionIds.delete(sid);
          this.hydratingSessionIds.delete(sid);
          this.dialogueMessageCache.delete(sid);
          this.trackedSteers.delete(sid);
          this.pendingRetrySubmission.delete(sid);
          if (this.activeSessionId === sid) {
            this.selectFallbackSession();
          }
        } else {
          this.deletedSessionIds.delete(sid);
          if ('archived_at' in event.data && event.data.archived_at) {
            this.trackedSteers.delete(sid);
            this.pendingRetrySubmission.delete(sid);
            if (this.activeSessionId === sid) {
              this.selectFallbackSession();
            }
          }
        }
        break;
      }
    }

    this.emit();
  }

  private selectFallbackSession() {
    const merged = this.collectMergedSessions();
    const candidates = [...merged.values()]
      .filter((s) => !this.deletedSessionIds.has(s.id) && !s.archived_at)
      .sort((a, b) => (b.updated_at ?? '').localeCompare(a.updated_at ?? ''));
    const nextId = candidates[0]?.id ?? '';
    this.activeSessionId = nextId;
    if (nextId && !this.hydratedSessionIds.has(nextId)) {
      void this.hydrateSession(nextId);
    }
  }

  private collectMergedSessions(): Map<string, LiveSession> {
    const map = new Map<string, LiveSession>();
    if (this.eventState) {
      for (const [id, sess] of this.eventState.sessions.entries()) {
        map.set(id, sess);
      }
    }
    for (const [id, mut] of this.sessionMutations.entries()) {
      const merged = mergeLiveSession(map.get(id), mut);
      if (merged) map.set(id, merged);
    }
    return map;
  }

  private collectMergedRuns(): Map<string, LiveRun> {
    const map = new Map<string, LiveRun>();
    for (const hyd of this.hydratedBySession.values()) {
      for (const r of hyd.runs) {
        const merged = mergeLiveRun(map.get(r.id), r);
        if (merged) map.set(r.id, merged);
      }
    }
    if (this.eventState) {
      for (const [id, r] of this.eventState.runs.entries()) {
        const merged = mergeLiveRun(map.get(id), r);
        if (merged) map.set(id, merged);
      }
    }
    return map;
  }

  private collectMergedActions(): Map<string, LiveAction> {
    const map = new Map<string, LiveAction>();
    for (const hyd of this.hydratedBySession.values()) {
      for (const a of hyd.actions) {
        const merged = mergeLiveAction(map.get(a.id), a);
        if (merged) map.set(a.id, merged);
      }
    }
    if (this.eventState) {
      for (const [id, a] of this.eventState.actions.entries()) {
        const merged = mergeLiveAction(map.get(id), a);
        if (merged) map.set(id, merged);
      }
    }
    return map;
  }

  private collectMergedMessagesForSession(sessionId: string): LiveMessage[] {
    const byId = new Map<string, LiveMessage>();
    const hyd = this.hydratedBySession.get(sessionId);
    if (hyd) {
      for (const m of hyd.messages) {
        byId.set(m.id, m);
      }
    }
    if (this.eventState) {
      for (const m of this.eventState.messages.values()) {
        if (m.session_id === sessionId) {
          byId.set(m.id, m);
        }
      }
    }
    return [...byId.values()];
  }

  private computeSnapshot(): WorkbenchLiveSnapshot {
    const models = adaptGroupedModels(this.groupedModels);
    const projects = this.rawProjects.map((p) =>
      adaptProject(p, this.projectWorkspaces.get(p.id))
    );

    const mergedSessions = this.collectMergedSessions();
    const mergedRuns = this.collectMergedRuns();
    const mergedActions = this.collectMergedActions();

    const { sessions, runStateBySession, inboxPausedBySession, activeRunIdBySession } =
      adaptSessionsAndRuntime(
        mergedSessions,
        mergedRuns,
        mergedActions,
        this.deletedSessionIds,
        this.sessionWorkspaces
      );
    this.activeRunIdBySession = activeRunIdBySession;

    const foundActive = this.activeSessionId
      ? sessions.find((s) => s.id === this.activeSessionId)
      : undefined;

    const resolvedDraftProjectId =
      this.draftProjectId && projects.some((p) => p.id === this.draftProjectId)
        ? this.draftProjectId
        : '';

    const draftWorkspaceFields = resolvedDraftProjectId
      ? deriveSessionWorkspaceFields(this.projectWorkspaces.get(resolvedDraftProjectId))
      : undefined;

    const prevActiveSession = (this.cachedSnapshot as WorkbenchLiveSnapshot | undefined)
      ?.activeSession;
    const rawActiveSession: Session = foundActive
      ? foundActive
      : {
          ...EMPTY_DRAFT_SESSION,
          ...(draftWorkspaceFields ?? {}),
          projectId: resolvedDraftProjectId,
          modelId: this.draftModelId || models[0]?.id || '',
          thinkingLevel: this.draftThinkingLevel,
        };
    const activeSession: Session =
      prevActiveSession && isSameSessionSnapshot(prevActiveSession, rawActiveSession)
        ? prevActiveSession
        : rawActiveSession;
    if (foundActive && activeSession !== foundActive) {
      const activeIdx = sessions.indexOf(foundActive);
      if (activeIdx >= 0) {
        sessions[activeIdx] = activeSession;
      }
    }
    const resolvedActiveId = foundActive ? foundActive.id : '';

    const allActions = [...mergedActions.values()];
    const allDrafts = this.eventState ? [...this.eventState.drafts.values()] : [];
    this.cachedAllActions = allActions;

    const messagesBySession: Record<string, Message[]> = {};
    if (resolvedActiveId) {
      const activeRawMessages = this.collectMergedMessagesForSession(resolvedActiveId);
      this.cachedActiveRawMessages = activeRawMessages;
      messagesBySession[resolvedActiveId] = buildDialogueMessages(
        resolvedActiveId,
        activeRawMessages,
        allActions,
        allDrafts,
        this.stepMeta,
        models,
        this.getSessionMessageCache(resolvedActiveId)
      );
    } else {
      this.cachedActiveRawMessages = [];
    }

    const activeMessages = resolvedActiveId ? (messagesBySession[resolvedActiveId] ?? []) : [];
    const isRunActive = Boolean(
      resolvedActiveId && runStateBySession[resolvedActiveId] === 'running'
    );
    const queuedSteers = resolvedActiveId
      ? [...(this.trackedSteers.get(resolvedActiveId) ?? [])]
      : [];

    const projectWorkspaces: Record<string, DTO.WorkspaceStatus> = Object.fromEntries(
      this.projectWorkspaces.entries()
    );
    const sessionWorkspaces: Record<string, DTO.WorkspaceStatus> = Object.fromEntries(
      this.sessionWorkspaces.entries()
    );
    const sessionGitStatuses: Record<string, GitStatus> = Object.fromEntries(
      this.sessionGitStatuses.entries()
    );

    return {
      runtimeCapabilities: this.capabilities,
      runtimeConnected: this.runtimeConnected,
      initialLoading: this.initialLoading,
      sessionLoading: this.sessionLoading,
      resyncing: this.resyncing,
      groupedModels: this.groupedModels,
      models,
      projects,
      sessions,
      activeSessionId: resolvedActiveId,
      activeSession,
      draftProjectId: resolvedActiveId ? '' : resolvedDraftProjectId,
      projectWorkspaces,
      sessionWorkspaces,
      sessionGitStatuses,
      workspaceRevision: this.workspaceRevision,
      messagesBySession,
      activeMessages,
      runStateBySession,
      inboxPausedBySession,
      isRunActive,
      isRunPaused: false,
      queuedSteers,
    };
  }

  refreshModels = async (): Promise<void> => {
    try {
      const grouped = await this.client.getModels();
      this.groupedModels = grouped;
      const adapted = adaptGroupedModels(grouped);
      if (!this.draftModelId || !adapted.some((m) => m.id === this.draftModelId)) {
        this.draftModelId = adapted[0]?.id ?? '';
      }
      this.draftThinkingLevel = alignThinkingLevelForModel(
        this.draftThinkingLevel,
        findModelThinkingCapability(this.draftModelId, grouped, adapted)
      );
      this.emit();
    } catch {
      // Keep previous model catalog on transient refresh error.
    }
  };

  startDraftSession = (projectId = ''): void => {
    const normalizedProjectId =
      projectId && this.rawProjects.some((p) => p.id === projectId) ? projectId : '';
    if (!this.draftModelId && this.cachedSnapshot.activeSession.modelId) {
      this.draftModelId = this.cachedSnapshot.activeSession.modelId;
    }
    this.draftThinkingLevel = alignThinkingLevelForModel(
      this.draftThinkingLevel,
      findModelThinkingCapability(
        this.draftModelId || this.cachedSnapshot.models[0]?.id,
        this.groupedModels,
        this.cachedSnapshot.models
      )
    );
    this.selectionEpoch += 1;
    this.explicitDraft = true;
    this.activeSessionId = '';
    this.draftProjectId = normalizedProjectId;
    this.sessionLoading = false;
    this.emit();
  };

  selectSession = (sessionId: string): void => {
    if (!sessionId) {
      this.startDraftSession('');
      return;
    }
    this.explicitDraft = false;
    if (sessionId === this.activeSessionId) {
      this.flushPendingStreamEmit();
      if (
        this.hydratedSessionIds.has(sessionId) ||
        this.hydratingSessionIds.has(sessionId)
      ) {
        return;
      }
      this.sessionLoading = true;
      this.emit();
      void this.hydrateSession(sessionId);
      return;
    }
    this.selectionEpoch += 1;
    this.activeSessionId = sessionId;
    if (!this.hydratedSessionIds.has(sessionId)) {
      this.sessionLoading = true;
      this.emit();
      void this.hydrateSession(sessionId);
      return;
    }
    this.sessionLoading = false;
    this.emit();
    if (this.hasWorkspaceModule() && !this.sessionWorkspaces.has(sessionId)) {
      void this.refreshSessionWorkspace(sessionId);
    }
  };

  private async hydrateSession(sessionId: string): Promise<void> {
    const token = ++this.hydrateToken;
    const startSnapshotEpoch = this.snapshotEpoch;
    this.hydratingSessionIds.add(sessionId);
    try {
      const [messages, runs, sessionWs] = await Promise.all([
        fetchAllPages((q) => this.client.listMessages(sessionId, q)),
        fetchAllPages((q) => this.client.listRuns(sessionId, q)),
        this.hasWorkspaceModule()
          ? this.client.getSessionWorkspace(sessionId).catch((err) => {
              if (err instanceof ApiError && err.status === 404) return null;
              throw err;
            })
          : Promise.resolve(null),
      ]);
      const actions = await this.fetchActionsForRuns(this.client, runs, messages);
      if (startSnapshotEpoch !== this.snapshotEpoch || this.deletedSessionIds.has(sessionId)) {
        return;
      }
      this.hydratedBySession.set(sessionId, { messages, runs, actions });
      this.hydratedSessionIds.add(sessionId);
      if (sessionWs) {
        this.sessionWorkspaces.set(sessionId, sessionWs);
      }
      if (token === this.hydrateToken || this.activeSessionId === sessionId) {
        this.sessionLoading = false;
      }
      this.emit();
    } catch (error) {
      if (startSnapshotEpoch !== this.snapshotEpoch) {
        return;
      }
      if (token === this.hydrateToken || this.activeSessionId === sessionId) {
        this.sessionLoading = false;
        this.emit();
      }
      if (this.activeSessionId === sessionId) {
        this.notify(formatApiError(error, '加载会话历史失败'));
      }
    } finally {
      if (startSnapshotEpoch === this.snapshotEpoch) {
        this.hydratingSessionIds.delete(sessionId);
      }
    }
  }

  createProject = async (name: string, repoRef = ''): Promise<Project | null> => {
    const trimmed = name.trim();
    if (!trimmed) return null;
    try {
      const created = await this.client.createProject({
        name: trimmed,
        repo_ref: repoRef.trim() || undefined,
      });
      const epoch = ++this.projectMutationEpoch;
      this.pendingProjectMutations.set(created.id, { type: 'upsert', project: created, epoch });
      this.rawProjects = [...this.rawProjects.filter((p) => p.id !== created.id), created];
      if (this.hasWorkspaceModule()) {
        this.projectWorkspaces.set(created.id, {
          project_id: created.id,
          bound: false,
          source: '',
          root_path: '',
          dir_ready: false,
          dedicated: false,
          blocking_reason: 'workspace_unbound',
          binding: null,
        });
      }
      this.emit();
      this.notify(`已创建项目「${created.name}」`);
      return adaptProject(created, this.projectWorkspaces.get(created.id));
    } catch (error) {
      this.notify(formatApiError(error, '创建项目失败'));
      return null;
    }
  };

  renameProject = async (projectId: string, name: string): Promise<Project | null> => {
    const trimmed = name.trim();
    if (!trimmed) return null;
    try {
      const updated = await this.client.patchProject(projectId, { name: trimmed });
      const epoch = ++this.projectMutationEpoch;
      this.pendingProjectMutations.set(projectId, { type: 'upsert', project: updated, epoch });
      this.rawProjects = this.rawProjects.map((p) => (p.id === projectId ? updated : p));
      this.emit();
      this.notify(`已重命名项目为「${updated.name}」`);
      return adaptProject(updated, this.projectWorkspaces.get(projectId));
    } catch (error) {
      this.notify(formatApiError(error, '重命名项目失败'));
      return null;
    }
  };

  deleteProject = async (projectId: string): Promise<boolean> => {
    try {
      await this.client.deleteProject(projectId);
      const epoch = ++this.projectMutationEpoch;
      this.pendingProjectMutations.set(projectId, { type: 'delete', epoch });
      this.rawProjects = this.rawProjects.filter((p) => p.id !== projectId);
      this.projectWorkspaces.delete(projectId);
      if (this.draftProjectId === projectId) {
        this.draftProjectId = '';
      }
      // Backend unbinds sessions from deleted project (ON DELETE SET NULL).
      const affectedSessionIds: string[] = [];
      for (const [id, sess] of this.collectMergedSessions().entries()) {
        if (sess.project_id === projectId) {
          affectedSessionIds.push(id);
          this.sessionMutations.set(id, {
            id: sess.id,
            project_id: '',
            parent_session_id: sess.parent_session_id ?? '',
            forked_up_to_seq: sess.forked_up_to_seq ?? 0,
            title: sess.title ?? '',
            active_model: sess.active_model ?? '',
            thinking_level: sess.thinking_level ?? '',
            paused: Boolean(sess.paused),
            archived_at: sess.archived_at ?? null,
            version: sess.version ?? 1,
            metadata: sess.metadata ?? {},
            created_at: sess.created_at ?? '',
            updated_at: sess.updated_at ?? '',
          });
        }
      }
      this.emit();
      if (this.hasWorkspaceModule()) {
        for (const sid of affectedSessionIds) {
          if (sid === this.activeSessionId || this.sessionWorkspaces.has(sid)) {
            void this.refreshSessionWorkspace(sid);
          }
        }
      }
      this.notify('已删除项目（关联会话已保留至独立会话）');
      return true;
    } catch (error) {
      this.notify(formatApiError(error, '删除项目失败'));
      return false;
    }
  };

  createSession = async (options?: {
    projectId?: string;
    title?: string;
    modelId?: string;
    thinkingLevel?: DTO.ThinkingLevel | '';
  }): Promise<Session | null> => {
    const modelId =
      options?.modelId ??
      (this.cachedSnapshot.activeSession.modelId || this.draftModelId || undefined);
    try {
      const body: DTO.CreateSession = {};
      if (options?.projectId) body.project_id = options.projectId;
      if (options?.title?.trim()) body.title = options.title.trim();
      if (modelId) body.active_model = modelId;
      if (options?.thinkingLevel !== undefined) {
        body.thinking_level = options.thinkingLevel;
      }

      const created = await this.client.createSession(body);
      this.deletedSessionIds.delete(created.id);
      this.sessionMutations.set(created.id, created);
      this.hydratedBySession.set(created.id, { messages: [], runs: [], actions: [] });
      this.hydratedSessionIds.add(created.id);
      this.selectionEpoch += 1;
      this.explicitDraft = false;
      this.draftProjectId = '';
      this.draftThinkingLevel = '';
      this.activeSessionId = created.id;
      this.sessionLoading = false;
      this.emit();
      if (this.hasWorkspaceModule()) {
        void this.refreshSessionWorkspace(created.id);
      }
      return this.cachedSnapshot.sessions.find((s) => s.id === created.id) ?? null;
    } catch (error) {
      this.notify(formatApiError(error, '创建会话失败'));
      return null;
    }
  };

  private async patchSessionWithRetry(
    sessionId: string,
    patchOrBuilder:
      | Omit<DTO.SessionPatch, 'version'>
      | ((current: Partial<DTO.Session> | undefined) => Omit<DTO.SessionPatch, 'version'>)
  ): Promise<DTO.Session> {
    let current: Partial<DTO.Session> | undefined = this.collectMergedSessions().get(sessionId);
    let version = current?.version;
    if (!version || version < 1) {
      const fetched = await this.client.getSession(sessionId);
      this.sessionMutations.set(sessionId, fetched);
      current = fetched;
      version = fetched.version;
    }

    const resolvePatch = (sess: Partial<DTO.Session> | undefined): Omit<DTO.SessionPatch, 'version'> =>
      typeof patchOrBuilder === 'function' ? patchOrBuilder(sess) : patchOrBuilder;

    try {
      const updated = await this.client.patchSession(sessionId, {
        ...resolvePatch(current),
        version,
      });
      this.sessionMutations.set(sessionId, updated);
      this.emit();
      return updated;
    } catch (error) {
      if (error instanceof ApiError && error.status === 409 && error.code === 'conflict') {
        const latest = await this.client.getSession(sessionId);
        this.sessionMutations.set(sessionId, latest);
        this.emit();
        const retried = await this.client.patchSession(sessionId, {
          ...resolvePatch(latest),
          version: latest.version,
        });
        this.sessionMutations.set(sessionId, retried);
        this.emit();
        return retried;
      }
      throw error;
    }
  }

  renameSession = async (sessionId: string, title: string): Promise<Session | null> => {
    const trimmed = title.trim();
    if (!sessionId) return null;
    try {
      const updated = await this.patchSessionWithRetry(sessionId, { title: trimmed });
      this.notify(`已重命名会话为「${updated.title || '未命名会话'}」`);
      return this.cachedSnapshot.sessions.find((s) => s.id === sessionId) ?? null;
    } catch (error) {
      this.notify(formatApiError(error, '重命名会话失败'));
      return null;
    }
  };

  archiveSession = async (sessionId: string): Promise<boolean> => {
    if (!sessionId) return false;
    try {
      await this.patchSessionWithRetry(sessionId, { archived: true });
      this.trackedSteers.delete(sessionId);
      this.pendingRetrySubmission.delete(sessionId);
      if (this.activeSessionId === sessionId) {
        this.selectionEpoch += 1;
        this.selectFallbackSession();
      }
      this.emit();
      this.notify('已归档会话');
      return true;
    } catch (error) {
      this.notify(formatApiError(error, '归档会话失败'));
      return false;
    }
  };

  deleteSession = async (sessionId: string): Promise<boolean> => {
    if (!sessionId) return false;
    try {
      await this.client.deleteSession(sessionId);
      this.deletedSessionIds.add(sessionId);
      this.sessionMutations.delete(sessionId);
      this.sessionWorkspaces.delete(sessionId);
      this.sessionGitStatuses.delete(sessionId);
      this.managedWorktreeSessions.delete(sessionId);
      this.gitStatusRequestSeq.delete(sessionId);
      this.hydratedBySession.delete(sessionId);
      this.hydratedSessionIds.delete(sessionId);
      this.hydratingSessionIds.delete(sessionId);
      this.dialogueMessageCache.delete(sessionId);
      this.trackedSteers.delete(sessionId);
      this.pendingRetrySubmission.delete(sessionId);
      if (this.activeSessionId === sessionId) {
        this.selectionEpoch += 1;
        this.selectFallbackSession();
      }
      this.emit();
      this.notify('已永久删除会话');
      return true;
    } catch (error) {
      this.notify(formatApiError(error, '删除会话失败'));
      return false;
    }
  };

  setSessionModel = async (sessionId: string, modelId: string): Promise<void> => {
    const label = resolveModelLabel(modelId, this.cachedSnapshot.models) || modelId;
    const targetCap = findModelThinkingCapability(
      modelId,
      this.groupedModels,
      this.cachedSnapshot.models
    );
    if (!sessionId) {
      this.draftModelId = modelId;
      this.draftThinkingLevel = alignThinkingLevelForModel(this.draftThinkingLevel, targetCap);
      this.emit();
      this.notify(`已选择默认模型 ${label}`);
      return;
    }
    try {
      await this.patchSessionWithRetry(sessionId, (latest) => {
        const currentThinking = latest?.thinking_level ?? '';
        const alignedThinking = alignThinkingLevelForModel(currentThinking, targetCap);
        const patch: Omit<DTO.SessionPatch, 'version'> = { active_model: modelId };
        if (alignedThinking !== currentThinking) {
          patch.thinking_level = alignedThinking;
        }
        return patch;
      });
      this.notify(`已切换至 ${label}`);
    } catch (error) {
      this.notify(formatApiError(error, '切换模型失败'));
    }
  };

  setSessionThinkingLevel = async (
    sessionId: string,
    level: DTO.ThinkingLevel | ''
  ): Promise<void> => {
    const levelDesc = level ? getThinkingLevelLabel(level) : 'Default';
    if (!sessionId) {
      this.draftThinkingLevel = level;
      this.emit();
      this.notify(`Thinking effort: ${levelDesc}`);
      return;
    }
    try {
      await this.patchSessionWithRetry(sessionId, { thinking_level: level });
      this.notify(`Thinking effort: ${levelDesc}`);
    } catch (error) {
      this.notify(formatApiError(error, '切换思考强度失败'));
    }
  };

  setSessionModelAndThinking = async (
    sessionId: string,
    modelId: string,
    level: DTO.ThinkingLevel
  ): Promise<void> => {
    const label = resolveModelLabel(modelId, this.cachedSnapshot.models) || modelId;
    const levelDesc = getThinkingLevelLabel(level);
    if (!sessionId) {
      this.draftModelId = modelId;
      this.draftThinkingLevel = level;
      this.emit();
      this.notify(`已切换至 ${label} ${levelDesc}`);
      return;
    }
    const sameModelInitially = this.collectMergedSessions().get(sessionId)?.active_model === modelId;
    try {
      await this.patchSessionWithRetry(sessionId, (latest) =>
        latest?.active_model === modelId
          ? { thinking_level: level }
          : { active_model: modelId, thinking_level: level }
      );
      this.notify(sameModelInitially ? `${label} · ${levelDesc}` : `已切换至 ${label} ${levelDesc}`);
    } catch (error) {
      this.notify(formatApiError(error, '切换模型与思考强度失败'));
    }
  };

  toggleSessionPause = async (sessionId: string): Promise<void> => {
    if (!sessionId) return;
    const current = this.collectMergedSessions().get(sessionId);
    const currentlyPaused = Boolean(current?.paused);
    try {
      const updated = currentlyPaused
        ? await this.client.resumeSession(sessionId)
        : await this.client.pauseSession(sessionId);
      this.sessionMutations.set(sessionId, updated);
      this.emit();
      this.notify(
        updated.paused
          ? '会话队列已暂停，不影响当前执行'
          : '会话队列已恢复，待处理事件将自动执行'
      );
    } catch (error) {
      this.notify(formatApiError(error, currentlyPaused ? '恢复会话失败' : '暂停会话失败'));
    }
  };

  sendUserMessage = async (
    content: string,
    mode: 'send' | 'steer' = 'send',
    options?: { thinkingLevel?: DTO.ThinkingLevel | '' }
  ): Promise<boolean> => {
    const trimmed = content.trim();
    if (!trimmed) return false;

    let sid = this.cachedSnapshot.activeSessionId;
    if (!sid) {
      const created = await this.createSession({
        projectId: this.cachedSnapshot.draftProjectId || undefined,
        title: deriveInitialTitle(trimmed),
        modelId: this.draftModelId || this.cachedSnapshot.models[0]?.id || undefined,
        thinkingLevel: this.draftThinkingLevel || undefined,
      });
      if (!created) return false;
      sid = created.id;
    } else {
      // If a blank session was created before any model existed and models were added later,
      // persist the fallback selected model onto the session before sending.
      const existing = this.collectMergedSessions().get(sid);
      const fallbackModel = this.draftModelId || this.cachedSnapshot.models[0]?.id || '';
      if (existing && !existing.active_model && fallbackModel) {
        try {
          await this.patchSessionWithRetry(sid, { active_model: fallbackModel });
        } catch (error) {
          this.notify(formatApiError(error, '绑定会话模型失败'));
          return false;
        }
      }
    }

    const isRunning = this.cachedSnapshot.runStateBySession[sid] === 'running';
    const savedRetry = this.pendingRetrySubmission.get(sid);
    let effectiveMode: 'send' | 'steer';
    let idempotencyKey: string;
    let effectiveThinkingLevel = options?.thinkingLevel;
    if (
      savedRetry &&
      savedRetry.text === trimmed &&
      savedRetry.thinkingLevel === options?.thinkingLevel
    ) {
      effectiveMode = savedRetry.mode;
      idempotencyKey = savedRetry.idempotencyKey;
      effectiveThinkingLevel = savedRetry.thinkingLevel;
    } else {
      this.pendingRetrySubmission.delete(sid);
      effectiveMode = mode === 'steer' || isRunning ? 'steer' : 'send';
      idempotencyKey = createIdempotencyKey(effectiveMode === 'steer' ? 'web-steer' : 'web-msg');
    }

    const inputPayload: DTO.UserInput = {
      text: trimmed,
      idempotency_key: idempotencyKey,
      ...(effectiveThinkingLevel !== undefined ? { thinking_level: effectiveThinkingLevel } : {}),
    };

    if (effectiveMode === 'steer') {
      try {
        const res = await this.client.steer(sid, inputPayload);
        this.pendingRetrySubmission.delete(sid);
        const liveInbox = this.eventState?.inbox.get(res.event_id);
        const alreadyFinalized =
          res.event_status !== 'pending' ||
          (liveInbox !== undefined && liveInbox.status !== 'pending');
        if (!alreadyFinalized) {
          const prev = this.trackedSteers.get(sid) ?? [];
          if (!prev.some((st) => st.id === res.event_id)) {
            this.trackedSteers.set(sid, [
              ...prev,
              {
                id: res.event_id,
                sessionId: sid,
                content: trimmed,
                createdAt: '待并入',
                runId: res.run_id || undefined,
                status: 'pending',
              },
            ]);
            this.emit();
          }
        }
        return true;
      } catch (error) {
        if (isAmbiguousSubmitError(error)) {
          this.pendingRetrySubmission.set(sid, {
            text: trimmed,
            mode: effectiveMode,
            idempotencyKey,
            thinkingLevel: effectiveThinkingLevel,
          });
        } else {
          this.pendingRetrySubmission.delete(sid);
        }
        this.notify(formatApiError(error, '发送 Steer 插话失败'));
        return false;
      }
    }

    try {
      await this.client.sendMessage(sid, inputPayload);
      this.pendingRetrySubmission.delete(sid);
      if (this.cachedSnapshot.inboxPausedBySession[sid]) {
        this.notify('消息已加入待执行队列，恢复会话队列后将自动处理');
      }
      return true;
    } catch (error) {
      if (isAmbiguousSubmitError(error)) {
        this.pendingRetrySubmission.set(sid, {
          text: trimmed,
          mode: effectiveMode,
          idempotencyKey,
          thinkingLevel: effectiveThinkingLevel,
        });
      } else {
        this.pendingRetrySubmission.delete(sid);
      }
      this.notify(formatApiError(error, '发送消息失败'));
      return false;
    }
  };

  private findTrackedSteer(eventId: string): { sid: string; steer: QueuedSteer } | null {
    for (const [sid, list] of this.trackedSteers.entries()) {
      const found = list.find((s) => s.id === eventId);
      if (found) return { sid, steer: found };
    }
    return null;
  }

  private updateTrackedSteerStatus(
    sid: string,
    eventId: string,
    status: QueuedSteer['status']
  ) {
    const list = this.trackedSteers.get(sid);
    if (!list) return;
    this.trackedSteers.set(
      sid,
      list.map((st) => (st.id === eventId ? { ...st, status } : st))
    );
    this.emit();
  }

  private removeTrackedSteer(sid: string, eventId: string) {
    const list = this.trackedSteers.get(sid);
    if (!list) return;
    const next = list.filter((st) => st.id !== eventId);
    if (next.length > 0) this.trackedSteers.set(sid, next);
    else this.trackedSteers.delete(sid);
    this.emit();
  }

  cancelQueuedSteer = async (eventId: string): Promise<string | null> => {
    const match = this.findTrackedSteer(eventId);
    if (!match) return null;
    const { sid, steer } = match;
    if (steer.status === 'canceling') return null;

    this.updateTrackedSteerStatus(sid, eventId, 'canceling');
    try {
      const res = await this.client.cancelInboxEvent(eventId);
      this.removeTrackedSteer(sid, eventId);
      if (res.canceled) {
        this.notify('已撤回插话并回填至输入框');
        return steer.content;
      }
      this.notify('该插话已失效');
      return null;
    } catch (error) {
      if (error instanceof ApiError && error.status === 409 && error.code === 'invalid_transition') {
        this.removeTrackedSteer(sid, eventId);
        this.notify('该插话已被下一步采纳，无法撤回');
        return null;
      }
      this.updateTrackedSteerStatus(sid, eventId, 'pending');
      this.notify(formatApiError(error, '撤回 Steer 失败'));
      return null;
    }
  };

  expediteQueuedSteer = async (eventId: string): Promise<void> => {
    const match = this.findTrackedSteer(eventId);
    if (!match) return;
    const { sid, steer } = match;
    if (steer.status === 'expediting' || steer.status === 'canceling') return;

    this.updateTrackedSteerStatus(sid, eventId, 'expediting');
    try {
      const res = await this.client.expediteInboxEvent(eventId);
      if (res.disposition === 'already_claimed') {
        this.removeTrackedSteer(sid, eventId);
        this.notify('该插话已被当前步骤采纳');
      } else {
        // Release the in-flight lock so users can still cancel while the event remains pending.
        // Do not re-insert if SSE already removed it on claimed/canceled.
        const current = this.trackedSteers.get(sid);
        if (current?.some((st) => st.id === eventId)) {
          this.trackedSteers.set(
            sid,
            current.map((st) =>
              st.id === eventId
                ? {
                    ...st,
                    runId: undefined,
                    status: 'pending',
                  }
                : st
            )
          );
          this.emit();
        }
        if (res.disposition === 'expedited') {
          this.notify('已中断当前步骤，正立即切入执行此插话');
        } else {
          this.notify('已优先排队，等待调度执行');
        }
      }
    } catch (error) {
      if (error instanceof ApiError && error.status === 409 && error.code === 'invalid_transition') {
        this.removeTrackedSteer(sid, eventId);
        this.notify('该插话已失效或原运行正在结束');
        return;
      }
      this.updateTrackedSteerStatus(sid, eventId, 'pending');
      if (error instanceof ApiError && error.status === 409 && error.code === 'conflict') {
        this.notify('会话已暂停或归档，请先恢复后再立即切入');
        return;
      }
      this.notify(formatApiError(error, '立即切入 Steer 失败'));
    }
  };

  abortActiveRun = async (): Promise<void> => {
    const sid = this.cachedSnapshot.activeSessionId;
    if (!sid) return;
    const runId = this.activeRunIdBySession[sid];
    try {
      const res = runId
        ? await this.client.abortRun(runId)
        : await this.client.abortSession(sid);
      if (res.aborted) {
        this.notify('已发送停止请求，正在收敛当前运行');
      } else {
        this.notify('当前没有正在执行的步骤');
      }
    } catch (error) {
      this.notify(formatApiError(error, '停止当前运行失败'));
    }
  };

  forkSessionAtMessage = async (message: Message): Promise<Session | null> => {
    const sid = this.cachedSnapshot.activeSessionId;
    if (!sid) return null;
    if (message.sessionId && message.sessionId !== sid) return null;

    let body: DTO.ForkSession | null = null;
    if (message.forkTarget) {
      body = message.forkTarget;
    } else if (message.role === 'assistant' && message.runId && message.stepNumber > 0) {
      body = { run_id: message.runId, step_no: message.stepNumber };
    } else if (typeof message.seq === 'number' && message.seq >= 0) {
      body = { up_to_seq: message.seq };
    }
    if (!body) return null;

    try {
      const forked = await this.client.forkSession(sid, body);
      this.deletedSessionIds.delete(forked.id);
      this.sessionMutations.set(forked.id, forked);
      this.selectionEpoch += 1;
      this.explicitDraft = false;
      this.draftProjectId = '';
      this.activeSessionId = forked.id;
      this.sessionLoading = true;
      this.emit();
      await this.hydrateSession(forked.id);
      this.notify('已从此处 Fork 出新会话');
      return this.cachedSnapshot.sessions.find((s) => s.id === forked.id) ?? null;
    } catch (error) {
      if (error instanceof ApiError && error.status === 409 && error.code === 'conflict') {
        this.notify('当前步骤尚未完成工具调用，暂不可从此位置 Fork');
        return null;
      }
      this.notify(formatApiError(error, 'Fork 会话失败'));
      return null;
    }
  };

  forkSessionFromStep = async (stepNumber: number): Promise<Session | null> => {
    const match = [...this.cachedSnapshot.activeMessages]
      .reverse()
      .find((m) => m.stepNumber === stepNumber);
    if (!match) return null;
    return this.forkSessionAtMessage(match);
  };

  refreshProjectWorkspace = async (projectId: string): Promise<DTO.WorkspaceStatus | null> => {
    if (!projectId || !this.hasWorkspaceModule()) return null;
    try {
      const status = await this.client.getProjectWorkspace(projectId);
      this.projectWorkspaces.set(projectId, status);
      this.emit();
      return status;
    } catch (error) {
      if (error instanceof ApiError && error.status === 404) {
        this.projectWorkspaces.delete(projectId);
        this.emit();
        return null;
      }
      return null;
    }
  };

  refreshSessionWorkspace = async (sessionId: string): Promise<DTO.WorkspaceStatus | null> => {
    if (!sessionId || !this.hasWorkspaceModule()) return null;
    try {
      const status = await this.client.getSessionWorkspace(sessionId);
      if (this.deletedSessionIds.has(sessionId)) return null;
      const prev = this.sessionWorkspaces.get(sessionId);
      const changed =
        !prev ||
        prev.root_path !== status.root_path ||
        prev.source !== status.source ||
        prev.dedicated !== status.dedicated ||
        prev.dir_ready !== status.dir_ready ||
        prev.blocking_reason !== status.blocking_reason;
      this.sessionWorkspaces.set(sessionId, status);
      const rootChanged = Boolean(prev && prev.root_path !== status.root_path);
      if (
        rootChanged ||
        status.source !== 'session' ||
        !status.dir_ready ||
        status.blocking_reason === 'dedicated_workspace_missing'
      ) {
        this.sessionGitStatuses.delete(sessionId);
        this.bumpGitStatusRequestSeq(sessionId);
        if (
          rootChanged ||
          (status.source !== 'session' && status.blocking_reason !== 'dedicated_workspace_missing')
        ) {
          this.managedWorktreeSessions.delete(sessionId);
        }
      }
      if (changed && prev) {
        this.workspaceRevision += 1;
      }
      this.emit();
      return status;
    } catch (error) {
      if (error instanceof ApiError && error.status === 404) {
        this.sessionWorkspaces.delete(sessionId);
        this.sessionGitStatuses.delete(sessionId);
        this.managedWorktreeSessions.delete(sessionId);
        this.bumpGitStatusRequestSeq(sessionId);
        this.emit();
        return null;
      }
      return null;
    }
  };

  refreshActiveWorkspace = async (): Promise<DTO.WorkspaceStatus | null> => {
    if (!this.hasWorkspaceModule()) return null;
    const sid = this.activeSessionId;
    const active = sid ? this.collectMergedSessions().get(sid) : undefined;
    const pid = active?.project_id || this.draftProjectId;
    const [projectStatus, sessionStatus] = await Promise.all([
      pid ? this.refreshProjectWorkspace(pid) : Promise.resolve(null),
      sid ? this.refreshSessionWorkspace(sid) : Promise.resolve(null),
    ]);
    return sid ? sessionStatus : projectStatus;
  };

  private async refreshSessionsInProject(projectId: string): Promise<void> {
    if (!this.hasWorkspaceModule()) return;
    const targets = new Set<string>();
    const merged = this.collectMergedSessions();
    for (const [sid, sess] of merged.entries()) {
      if (sess.project_id === projectId && (sid === this.activeSessionId || this.sessionWorkspaces.has(sid))) {
        targets.add(sid);
      }
    }
    if (targets.size === 0) return;
    await Promise.all([...targets].map((sid) => this.refreshSessionWorkspace(sid)));
  }

  bindProjectWorkspace = async (
    projectId: string,
    rootPath: string
  ): Promise<WorkspaceMutationResult> => {
    const trimmed = rootPath.trim();
    if (!projectId) return { status: null, error: '请选择有效项目' };
    if (!trimmed) return { status: null, error: '请输入本机已存在的绝对目录路径' };
    try {
      const status = await this.client.bindProjectWorkspace(projectId, { root_path: trimmed });
      this.workspaceMutationEpoch += 1;
      this.projectWorkspaces.set(projectId, status);
      this.workspaceRevision += 1;
      this.emit();
      await this.refreshSessionsInProject(projectId);
      this.notify('已绑定项目默认目录');
      return { status };
    } catch (error) {
      const message = formatApiError(error, '绑定项目目录失败');
      this.notify(message);
      return { status: null, error: message };
    }
  };

  unbindProjectWorkspace = async (projectId: string): Promise<WorkspaceUnbindResult> => {
    if (!projectId) return { ok: false, error: '请选择有效项目' };
    try {
      await this.client.unbindProjectWorkspace(projectId);
      this.workspaceMutationEpoch += 1;
      const latest = await this.refreshProjectWorkspace(projectId);
      if (!latest) {
        this.projectWorkspaces.set(projectId, {
          project_id: projectId,
          bound: false,
          source: '',
          root_path: '',
          dir_ready: false,
          dedicated: false,
          blocking_reason: 'workspace_unbound',
          binding: null,
        });
      }
      this.workspaceRevision += 1;
      this.emit();
      await this.refreshSessionsInProject(projectId);
      this.notify('已解绑项目默认目录');
      return { ok: true };
    } catch (error) {
      const message = formatApiError(error, '解绑项目目录失败');
      this.notify(message);
      return { ok: false, error: message };
    }
  };

  bindSessionWorkspace = async (
    sessionId: string,
    rootPath: string
  ): Promise<WorkspaceMutationResult> => {
    const trimmed = rootPath.trim();
    if (!sessionId) return { status: null, error: '请先创建或选择会话' };
    if (!trimmed) return { status: null, error: '请输入本机已存在的绝对目录路径' };
    try {
      const status = await this.client.bindSessionWorkspace(sessionId, { root_path: trimmed });
      this.workspaceMutationEpoch += 1;
      this.sessionWorkspaces.set(sessionId, status);
      this.sessionGitStatuses.delete(sessionId);
      this.managedWorktreeSessions.delete(sessionId);
      this.bumpGitStatusRequestSeq(sessionId);
      this.workspaceRevision += 1;
      this.emit();
      this.notify('已绑定会话专用目录');
      return { status };
    } catch (error) {
      const message = formatApiError(error, '绑定会话专用目录失败');
      this.notify(message);
      return { status: null, error: message };
    }
  };

  unbindSessionWorkspace = async (sessionId: string): Promise<WorkspaceUnbindResult> => {
    if (!sessionId) return { ok: false, error: '请先创建或选择会话' };
    try {
      await this.client.unbindSessionWorkspace(sessionId);
      this.workspaceMutationEpoch += 1;
      this.sessionGitStatuses.delete(sessionId);
      this.managedWorktreeSessions.delete(sessionId);
      this.bumpGitStatusRequestSeq(sessionId);
      await this.refreshSessionWorkspace(sessionId);
      this.workspaceRevision += 1;
      this.emit();
      this.notify('已解绑会话专用目录');
      return { ok: true };
    } catch (error) {
      const message = formatApiError(error, '解绑会话专用目录失败');
      this.notify(message);
      return { ok: false, error: message };
    }
  };

  private bumpGitStatusRequestSeq(sessionId: string): number {
    const next = (this.gitStatusRequestSeq.get(sessionId) ?? 0) + 1;
    this.gitStatusRequestSeq.set(sessionId, next);
    return next;
  }

  isManagedWorktreeSession = (sessionId: string): boolean => {
    if (!sessionId) return false;
    return (
      Boolean(this.sessionGitStatuses.get(sessionId)?.managed_worktree) ||
      this.managedWorktreeSessions.has(sessionId)
    );
  };

  refreshSessionWorktreeStatus = async (sessionId: string): Promise<GitStatus | null> => {
    if (!sessionId || !this.hasWorkspaceModule()) return null;
    const reqSeq = this.bumpGitStatusRequestSeq(sessionId);
    try {
      const status = await this.worktreeClient.getSessionGitStatus(sessionId);
      if (this.deletedSessionIds.has(sessionId) || this.gitStatusRequestSeq.get(sessionId) !== reqSeq) {
        return null;
      }
      this.sessionGitStatuses.set(sessionId, status);
      if (status.managed_worktree) {
        this.managedWorktreeSessions.add(sessionId);
      } else if (this.sessionWorkspaces.get(sessionId)?.blocking_reason !== 'dedicated_workspace_missing') {
        this.managedWorktreeSessions.delete(sessionId);
      }
      this.emit();
      return status;
    } catch (error) {
      if (this.deletedSessionIds.has(sessionId) || this.gitStatusRequestSeq.get(sessionId) !== reqSeq) {
        return null;
      }
      if (isWorktreeErrorCode(error, 'dedicated_workspace_missing')) {
        this.sessionGitStatuses.delete(sessionId);
        await this.refreshSessionWorkspace(sessionId);
        return null;
      }
      if (
        isWorktreeErrorCode(error, 'workspace_missing') ||
        isWorktreeErrorCode(error, 'workspace_unbound') ||
        isWorktreeErrorCode(error, 'git_unavailable') ||
        (error instanceof ApiError && error.status === 404)
      ) {
        if (this.sessionGitStatuses.delete(sessionId)) {
          this.emit();
        }
        return null;
      }
      return null;
    }
  };

  createSessionWorktree = async (
    sessionId: string,
    input: CreateWorktreeRequest = {}
  ): Promise<WorktreeCreateResult> => {
    if (!sessionId) return { ok: false, error: '请先创建或选择会话' };
    try {
      const info = await this.worktreeClient.createSessionWorktree(sessionId, input);
      if (this.deletedSessionIds.has(sessionId)) {
        return { ok: false, error: '会话已删除' };
      }
      this.workspaceMutationEpoch += 1;
      this.workspaceRevision += 1;
      this.bumpGitStatusRequestSeq(sessionId);
      this.managedWorktreeSessions.add(sessionId);
      this.sessionWorkspaces.set(sessionId, {
        session_id: sessionId,
        bound: true,
        source: 'session',
        root_path: info.path,
        dir_ready: true,
        dedicated: true,
        blocking_reason: '',
        binding: info.binding,
      });
      this.sessionGitStatuses.set(sessionId, {
        session_id: sessionId,
        is_git_repo: true,
        root_path: info.path,
        repo_root: info.repo_root || info.path,
        branch: info.branch,
        head_sha: info.head_sha,
        detached: false,
        is_worktree: true,
        managed_worktree: true,
        ahead: 0,
        behind: 0,
        clean: true,
        entries: [],
      });
      this.emit();
      const refreshed = await this.refreshSessionWorkspace(sessionId);
      await this.refreshSessionWorktreeStatus(sessionId);
      this.notify(`已创建托管 Worktree（${info.branch}）`);
      return {
        ok: true,
        info,
        status: refreshed ?? this.sessionWorkspaces.get(sessionId) ?? null,
      };
    } catch (error) {
      const code = getWorktreeErrorCode(error) ?? undefined;
      const message = formatWorktreeError(error, '创建托管 Worktree 失败');
      this.notify(message);
      return { ok: false, error: message, code };
    }
  };

  removeSessionWorktree = async (
    sessionId: string,
    options: { force?: boolean } = {}
  ): Promise<WorktreeRemoveResult> => {
    if (!sessionId) return { ok: false, error: '请先创建或选择会话' };
    try {
      await this.worktreeClient.removeSessionWorktree(sessionId, options);
      this.workspaceMutationEpoch += 1;
      this.workspaceRevision += 1;
      this.bumpGitStatusRequestSeq(sessionId);
      this.sessionGitStatuses.delete(sessionId);
      this.managedWorktreeSessions.delete(sessionId);
      await this.refreshSessionWorkspace(sessionId);
      this.emit();
      this.notify(
        options.force
          ? '已强制移除托管 Worktree 并恢复默认目录'
          : '已移除托管 Worktree 并恢复默认目录'
      );
      return { ok: true };
    } catch (error) {
      const code = getWorktreeErrorCode(error) ?? undefined;
      const dirty = isWorktreeErrorCode(error, 'worktree_dirty');
      const message = formatWorktreeError(error, '移除托管 Worktree 失败');
      if (dirty) {
        void this.refreshSessionWorktreeStatus(sessionId);
        return { ok: false, dirty: true, code: 'worktree_dirty', error: message };
      }
      this.notify(message);
      return { ok: false, dirty: false, code, error: message };
    }
  };
}
