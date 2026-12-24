import {
  api,
  ApiError,
  formatApiError,
  isApiErrorStatus,
  type ApiClient,
} from '../../api/client';
import {
  startEvents,
  stepKey,
  type EriEvent,
  type EventState,
} from '../../api/sync';
import type * as DTO from '../../api/types';
import {
  worktreeApi,
  type CreateWorktreeRequest,
  type GitStatus,
  type WorktreeApi,
} from '../../api/worktree';
import type {
  CreateProjectWithWorkspaceInput,
  CreateProjectWithWorkspaceResult,
  DraftWorkspaceTarget,
  Message,
  ModelOption,
  Project,
  QueuedSteer,
  Session,
  WorkspaceMutationResult,
  WorkspaceUnbindResult,
  WorktreeCreateResult,
  WorktreeRemoveResult,
} from '../../types/eri';
import {
  buildDialogueMessages,
  type DialogueMessageCache,
} from './dialogueAdapter';
import { EMPTY_DRAFT_SESSION, EMPTY_GROUPED_MODELS } from './defaults';
import {
  adaptGroupedModels,
  adaptProject,
  adaptSessionsAndRuntime,
  deriveSessionWorkspaceFields,
  mergeLiveAction,
  mergeLiveRun,
  mergeLiveSession,
  resolveModelLabel,
  type LiveAction,
  type LiveMessage,
  type LiveRun,
  type LiveSession,
  type StepMeta,
} from './liveAdapters';
import { MessagingDomain } from './messagingDomain';
import {
  fetchActionsForRuns,
  fetchAllPages,
  hasWorkspaceModuleCapability,
  loadCoreSnapshot,
  type CoreSnapshot,
  type SessionHydration,
} from './snapshotLoader';
import { StreamFrameScheduler } from './streamScheduler';
import {
  alignThinkingLevelForModel,
  findModelThinkingCapability,
  getThinkingLevelLabel,
} from './thinking';
import { WorkspaceDomain } from './workspaceDomain';

export type { WorktreeCreateResult, WorktreeRemoveResult };

type PendingProjectMutation =
  | { type: 'upsert'; project: DTO.Project; epoch: number }
  | { type: 'delete'; epoch: number };

function detachSessionFromProject(sess: LiveSession): DTO.Session {
  return {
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
  };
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

const DEFAULT_DRAFT_TARGET: DraftWorkspaceTarget = {
  kind: 'standalone',
  runMode: 'local',
};

function unboundProjectWorkspace(projectId: string): DTO.WorkspaceStatus {
  return {
    project_id: projectId,
    bound: false,
    source: '',
    root_path: '',
    dir_ready: false,
    dedicated: false,
    blocking_reason: 'workspace_unbound',
    binding: null,
  };
}

function getDirBasename(dirPath: string): string {
  const parts = dirPath.trim().replace(/\\/g, '/').split('/').filter(Boolean);
  return parts[parts.length - 1] ?? '新项目';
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
  draftWorkspaceTarget: DraftWorkspaceTarget;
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
  private readonly subscribeEvents: typeof startEvents;
  private readonly onNotify?: (message: string) => void;
  private readonly workspace: WorkspaceDomain;
  private readonly messaging: MessagingDomain;
  private readonly streamScheduler: StreamFrameScheduler;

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
  private stagedDraftSessionIds = new Set<string>();
  private pendingProjectMutations = new Map<string, PendingProjectMutation>();
  private stepMeta: Record<string, StepMeta> = {};

  private activeSessionId = '';
  private draftProjectId = '';
  private draftWorkspaceTarget: DraftWorkspaceTarget = { ...DEFAULT_DRAFT_TARGET };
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

  private cachedSnapshot: WorkbenchLiveSnapshot;

  constructor(options: WorkbenchControllerOptions = {}) {
    this.client = options.client ?? api;
    this.subscribeEvents = options.subscribeEvents ?? startEvents;
    this.onNotify = options.onNotify;

    this.streamScheduler = new StreamFrameScheduler(() => this.emitStreamDrafts());

    this.workspace = new WorkspaceDomain({
      client: this.client,
      worktreeClient: options.worktreeClient ?? worktreeApi,
      hasWorkspaceModule: () => this.hasWorkspaceModule(),
      isSessionDeleted: (sid) => this.deletedSessionIds.has(sid),
      getMergedSessions: () => this.collectMergedSessions(),
      getActiveSessionId: () => this.activeSessionId,
      getDraftProjectId: () => this.draftProjectId,
      emit: () => this.emit(),
      notify: (msg) => this.notify(msg),
    });

    this.messaging = new MessagingDomain({
      client: this.client,
      getEventState: () => this.eventState,
      getActiveSessionId: () => this.cachedSnapshot.activeSessionId,
      getDraftProjectId: () => this.cachedSnapshot.draftProjectId,
      getDraftModelId: () => this.draftModelId,
      getDraftThinkingLevel: () => this.draftThinkingLevel,
      getModels: () => this.cachedSnapshot.models,
      getRunStateBySession: () => this.cachedSnapshot.runStateBySession,
      getInboxPausedBySession: () => this.cachedSnapshot.inboxPausedBySession,
      getActiveRunId: (sid) => this.activeRunIdBySession[sid],
      getMergedSessions: () => this.collectMergedSessions(),
      createSession: (opts) => this.createSession(opts),
      prepareDraftSession: (opts) => this.prepareDraftSession(opts),
      patchSessionWithRetry: (sid, patch) => this.patchSessionWithRetry(sid, patch),
      emit: () => this.emit(),
      notify: (msg) => this.notify(msg),
    });

    this.cachedSnapshot = this.computeSnapshot();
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

  private emitStreamDrafts() {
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
    this.streamScheduler.cancel();
    this.cachedSnapshot = this.computeSnapshot();
    for (const listener of this.listeners) {
      listener();
    }
  }

  start(): () => void {
    this.stopStream?.();
    this.streamScheduler.flushIfPending();
    this.stopStream = this.subscribeEvents<CoreSnapshot>({
      load: (snapApi) =>
        loadCoreSnapshot(snapApi, {
          getActiveSessionId: () => this.activeSessionId,
          getExplicitDraft: () => this.explicitDraft,
          getTrackedInboxIds: () => this.messaging.getTrackedInboxIds(),
          selectionEpoch: this.selectionEpoch,
          projectMutationEpoch: this.projectMutationEpoch,
          workspaceMutationEpoch: this.workspace.getMutationEpoch(),
        }),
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
      this.streamScheduler.flushIfPending();
    };
  }

  private hasWorkspaceModule(caps: DTO.RuntimeCapabilities | null = this.capabilities): boolean {
    return hasWorkspaceModuleCapability(caps);
  }

  private handleSnapshot(state: EventState, snap: CoreSnapshot) {
    this.snapshotEpoch += 1;
    this.capabilities = snap.capabilities;
    this.runtimeConnected = true;
    this.initialLoading = false;
    this.sessionLoading = false;
    this.resyncing = false;
    this.groupedModels = snap.models;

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
    const prevInstanceId = this.eventState?.cursor.instance_id;
    const prevHydratedBySession = new Map(this.hydratedBySession);
    const prevHydratedSessionIds = new Set(this.hydratedSessionIds);

    this.rawProjects = [...nextProjectMap.values()];
    this.eventState = state;

    const validProjectIds = new Set(nextProjectMap.keys());
    const validSessionIds = new Set(state.sessions.keys());
    this.workspace.reconcileSnapshot(
      this.hasWorkspaceModule(snap.capabilities),
      validProjectIds,
      validSessionIds,
      snap.projectWorkspaces,
      snap.sessionWorkspaces,
      snap.workspaceEpochAtStart
    );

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
          this.sessionMutations.set(id, detachSessionFromProject(sess));
        }
      }
    }
    this.deletedSessionIds.clear();
    this.stepMeta = {};

    const uncheckedSteerIds = this.messaging.reconcileSnapshot(
      state,
      validSessionIds,
      snap.checkedInboxIds
    );

    if (this.draftProjectId && !nextProjectMap.has(this.draftProjectId)) {
      this.draftProjectId = '';
    }
    if (
      this.draftWorkspaceTarget.kind === 'project' &&
      this.draftWorkspaceTarget.projectId &&
      !nextProjectMap.has(this.draftWorkspaceTarget.projectId)
    ) {
      this.draftWorkspaceTarget = { ...DEFAULT_DRAFT_TARGET };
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
        // Keep same-instance hydrated state while re-hydrating so active running sessions don't flicker to idle.
        if (
          prevInstanceId &&
          prevInstanceId === state.cursor.instance_id &&
          prevHydratedSessionIds.has(currentSelection)
        ) {
          const retained = prevHydratedBySession.get(currentSelection);
          if (retained) {
            this.hydratedBySession.set(currentSelection, retained);
          }
        }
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
    if (uncheckedSteerIds.length > 0) {
      void this.messaging.verifyUncheckedSteers(uncheckedSteerIds);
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
        this.streamScheduler.flushNow();
        return;
      }
      this.streamScheduler.schedule();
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
        this.messaging.handleRunFinished(event.session_id, event.run_id, event.data.status);
        break;
      }
      case 'inbox.updated': {
        const { event_id, session_id, status, run_id } = event.data;
        this.messaging.handleInboxUpdated(event_id, session_id, status, run_id ?? event.run_id);
        break;
      }
      case 'action.updated': {
        this.workspace.handleActionUpdated(
          event.session_id,
          event.data.action_id,
          event.data.tool_name,
          event.data.state,
          event.data.error_message
        );
        break;
      }
      case 'session.updated': {
        const sid = event.data.session_id;
        if (event.data.action === 'deleted') {
          this.cleanupDeletedSession(sid);
        } else {
          this.deletedSessionIds.delete(sid);
          if ('archived_at' in event.data && event.data.archived_at) {
            this.messaging.clearSession(sid);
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

  private cleanupDeletedSession(sessionId: string): void {
    this.deletedSessionIds.add(sessionId);
    this.sessionMutations.delete(sessionId);
    this.workspace.handleSessionDeleted(sessionId);
    this.hydratedBySession.delete(sessionId);
    this.hydratedSessionIds.delete(sessionId);
    this.hydratingSessionIds.delete(sessionId);
    this.dialogueMessageCache.delete(sessionId);
    this.messaging.clearSession(sessionId);
    if (this.activeSessionId === sessionId) {
      this.selectFallbackSession();
    }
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
      adaptProject(p, this.workspace.getProjectWorkspace(p.id))
    );

    const mergedSessions = this.collectMergedSessions();
    const mergedRuns = this.collectMergedRuns();
    const mergedActions = this.collectMergedActions();

    const hiddenSessionIds =
      this.stagedDraftSessionIds.size > 0
        ? new Set([...this.deletedSessionIds, ...this.stagedDraftSessionIds])
        : this.deletedSessionIds;

    const { sessions, runStateBySession, inboxPausedBySession, activeRunIdBySession } =
      adaptSessionsAndRuntime(
        mergedSessions,
        mergedRuns,
        mergedActions,
        hiddenSessionIds,
        this.workspace.getSessionWorkspacesMap()
      );
    this.activeRunIdBySession = activeRunIdBySession;

    const foundActive = this.activeSessionId
      ? sessions.find((s) => s.id === this.activeSessionId)
      : undefined;

    const resolvedDraftTarget: DraftWorkspaceTarget =
      this.draftWorkspaceTarget.kind === 'project' &&
      this.draftWorkspaceTarget.projectId &&
      projects.some((p) => p.id === this.draftWorkspaceTarget.projectId)
        ? this.draftWorkspaceTarget
        : this.draftWorkspaceTarget.kind === 'local_dir' && this.draftWorkspaceTarget.localDirPath
          ? this.draftWorkspaceTarget
          : DEFAULT_DRAFT_TARGET;

    const resolvedDraftProjectId =
      resolvedDraftTarget.kind === 'project' && resolvedDraftTarget.projectId
        ? resolvedDraftTarget.projectId
        : this.draftProjectId && projects.some((p) => p.id === this.draftProjectId)
          ? this.draftProjectId
          : '';

    const draftWorkspaceFields = resolvedDraftProjectId
      ? deriveSessionWorkspaceFields(this.workspace.getProjectWorkspace(resolvedDraftProjectId))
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
    const queuedSteers = this.messaging.getQueuedSteers(resolvedActiveId);
    const workspaceRecords = this.workspace.getSnapshotRecords();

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
      draftWorkspaceTarget: resolvedActiveId ? DEFAULT_DRAFT_TARGET : resolvedDraftTarget,
      ...workspaceRecords,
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
    this.draftWorkspaceTarget = normalizedProjectId
      ? { kind: 'project', projectId: normalizedProjectId, runMode: 'local' }
      : { ...DEFAULT_DRAFT_TARGET };
    this.sessionLoading = false;
    this.emit();
  };

  setDraftWorkspaceTarget = (target: DraftWorkspaceTarget): void => {
    if (target.kind === 'project' && target.projectId) {
      if (!this.rawProjects.some((p) => p.id === target.projectId)) {
        this.draftProjectId = '';
        this.draftWorkspaceTarget = { ...DEFAULT_DRAFT_TARGET };
      } else {
        this.draftProjectId = target.projectId;
        this.draftWorkspaceTarget = {
          kind: 'project',
          projectId: target.projectId,
          isGitRepo: target.isGitRepo,
          runMode: target.isGitRepo ? target.runMode : 'local',
          worktreeBranch: target.worktreeBranch,
        };
      }
    } else if (target.kind === 'local_dir' && target.localDirPath?.trim()) {
      const cleanedPath = target.localDirPath.trim();
      const existingProjectId = this.workspace.findProjectIdByRootPath(cleanedPath);
      if (existingProjectId && this.rawProjects.some((p) => p.id === existingProjectId)) {
        this.draftProjectId = existingProjectId;
        this.draftWorkspaceTarget = {
          kind: 'project',
          projectId: existingProjectId,
          isGitRepo: target.isGitRepo,
          runMode: target.isGitRepo ? target.runMode : 'local',
          worktreeBranch: target.worktreeBranch,
        };
      } else {
        this.draftProjectId = '';
        this.draftWorkspaceTarget = {
          kind: 'local_dir',
          localDirPath: cleanedPath,
          isGitRepo: target.isGitRepo,
          runMode: target.isGitRepo ? target.runMode : 'local',
          worktreeBranch: target.worktreeBranch,
        };
      }
    } else {
      this.draftProjectId = '';
      this.draftWorkspaceTarget = { ...DEFAULT_DRAFT_TARGET };
    }
    this.emit();
  };

  selectSession = (sessionId: string): void => {
    if (!sessionId) {
      this.startDraftSession('');
      return;
    }
    this.explicitDraft = false;
    if (sessionId === this.activeSessionId) {
      this.streamScheduler.flushIfPending();
      if (this.hydratedSessionIds.has(sessionId) || this.hydratingSessionIds.has(sessionId)) {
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
    if (this.hasWorkspaceModule() && !this.workspace.hasSessionWorkspace(sessionId)) {
      void this.workspace.refreshSessionWorkspace(sessionId);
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
      const actions = await fetchActionsForRuns(this.client, runs, messages);
      if (startSnapshotEpoch !== this.snapshotEpoch || this.deletedSessionIds.has(sessionId)) {
        return;
      }
      this.hydratedBySession.set(sessionId, { messages, runs, actions });
      this.hydratedSessionIds.add(sessionId);
      if (sessionWs) {
        this.workspace.setSessionWorkspace(sessionId, sessionWs);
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

  private recordProjectUpsert(created: DTO.Project, wsStatus?: DTO.WorkspaceStatus): void {
    const epoch = ++this.projectMutationEpoch;
    this.pendingProjectMutations.set(created.id, { type: 'upsert', project: created, epoch });
    this.rawProjects = [...this.rawProjects.filter((p) => p.id !== created.id), created];
    if (wsStatus) {
      this.workspace.recordProjectWorkspaceBound(created.id, wsStatus);
    } else if (this.hasWorkspaceModule()) {
      this.workspace.recordProjectWorkspaceBound(created.id, unboundProjectWorkspace(created.id));
    }
  }

  createProjectWithWorkspace = async (
    input: CreateProjectWithWorkspaceInput
  ): Promise<CreateProjectWithWorkspaceResult> => {
    const trimmedName = input.name.trim();
    if (!trimmedName) return { project: null, error: '请输入项目名称' };
    const trimmedPath = input.rootPath?.trim() || '';
    const enterDraft = input.enterDraft !== false;

    let created: DTO.Project;
    try {
      created = await this.client.createProject({
        name: trimmedName,
        repo_ref: input.repoRef?.trim() || undefined,
      });
    } catch (error) {
      const msg = formatApiError(error, '创建项目失败');
      this.notify(msg);
      return { project: null, error: msg };
    }

    if (trimmedPath) {
      try {
        const wsStatus = await this.client.bindProjectWorkspace(created.id, { root_path: trimmedPath });
        this.recordProjectUpsert(created, wsStatus);
        if (enterDraft) this.startDraftSession(created.id);
        else this.emit();
        this.notify(`已创建项目「${created.name}」并绑定目录`);
        return { project: adaptProject(created, wsStatus), workspaceStatus: wsStatus };
      } catch (bindErr) {
        const bindMessage = formatApiError(bindErr, '绑定项目目录失败');
        try {
          await this.client.deleteProject(created.id);
          const epoch = ++this.projectMutationEpoch;
          this.pendingProjectMutations.set(created.id, { type: 'delete', epoch });
          this.rawProjects = this.rawProjects.filter((p) => p.id !== created.id);
          this.workspace.deleteProjectWorkspace(created.id);
          this.emit();
          this.notify(bindMessage);
          return { project: null, error: bindMessage, rolledBack: true };
        } catch {
          this.recordProjectUpsert(created);
          this.emit();
          const msg = `项目「${created.name}」已创建，但绑定目录失败且自动回滚未完成：${bindMessage}`;
          this.notify(msg);
          return {
            project: adaptProject(created, this.workspace.getProjectWorkspace(created.id)),
            error: msg,
            rolledBack: false,
          };
        }
      }
    }

    this.recordProjectUpsert(created);
    if (enterDraft) this.startDraftSession(created.id);
    else this.emit();
    this.notify(`已创建项目「${created.name}」`);
    return { project: adaptProject(created, this.workspace.getProjectWorkspace(created.id)) };
  };

  createProject = async (name: string, repoRef = ''): Promise<Project | null> => {
    const res = await this.createProjectWithWorkspace({
      name,
      repoRef,
      enterDraft: false,
    });
    return res.project;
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
      return adaptProject(updated, this.workspace.getProjectWorkspace(projectId));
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
      this.workspace.deleteProjectWorkspace(projectId);
      if (this.draftProjectId === projectId) {
        this.draftProjectId = '';
      }
      if (
        this.draftWorkspaceTarget.kind === 'project' &&
        this.draftWorkspaceTarget.projectId === projectId
      ) {
        this.draftWorkspaceTarget = { ...DEFAULT_DRAFT_TARGET };
      }
      const affectedSessionIds: string[] = [];
      for (const [id, sess] of this.collectMergedSessions().entries()) {
        if (sess.project_id === projectId) {
          affectedSessionIds.push(id);
          this.sessionMutations.set(id, detachSessionFromProject(sess));
        }
      }
      this.emit();
      if (this.hasWorkspaceModule()) {
        for (const sid of affectedSessionIds) {
          if (sid === this.activeSessionId || this.workspace.hasSessionWorkspace(sid)) {
            void this.workspace.refreshSessionWorkspace(sid);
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
      this.draftWorkspaceTarget = { ...DEFAULT_DRAFT_TARGET };
      this.draftThinkingLevel = '';
      this.activeSessionId = created.id;
      this.sessionLoading = false;
      this.emit();
      if (this.hasWorkspaceModule()) {
        void this.workspace.refreshSessionWorkspace(created.id);
      }
      return this.cachedSnapshot.sessions.find((s) => s.id === created.id) ?? null;
    } catch (error) {
      this.notify(formatApiError(error, '创建会话失败'));
      return null;
    }
  };

  private prepareDraftSession = async (options: {
    title?: string;
    modelId?: string;
    thinkingLevel?: DTO.ThinkingLevel | '';
  }): Promise<Session | null> => {
    const target = { ...this.draftWorkspaceTarget };
    const selectionEpochAtStart = this.selectionEpoch;
    let projectId = '';

    if (target.kind === 'project' && target.projectId) {
      if (!this.rawProjects.some((p) => p.id === target.projectId)) {
        this.draftProjectId = '';
        this.draftWorkspaceTarget = { ...DEFAULT_DRAFT_TARGET };
        this.emit();
        this.notify('所选项目已不存在，请重新选择');
        return null;
      }
      projectId = target.projectId;
    } else if (target.kind === 'local_dir' && target.localDirPath) {
      const existingId = this.workspace.findProjectIdByRootPath(target.localDirPath);
      if (existingId && this.rawProjects.some((p) => p.id === existingId)) {
        projectId = existingId;
      } else {
        const res = await this.createProjectWithWorkspace({
          name: getDirBasename(target.localDirPath),
          rootPath: target.localDirPath,
          enterDraft: false,
        });
        if (!res.project || res.error) {
          return null;
        }
        projectId = res.project.id;
      }
      if (this.selectionEpoch === selectionEpochAtStart) {
        this.draftProjectId = projectId;
        this.draftWorkspaceTarget = {
          kind: 'project',
          projectId,
          isGitRepo: target.isGitRepo,
          runMode: target.runMode,
          worktreeBranch: target.worktreeBranch,
        };
        this.emit();
      }
    } else if (this.draftProjectId && this.rawProjects.some((p) => p.id === this.draftProjectId)) {
      projectId = this.draftProjectId;
    }

    const projectWs = projectId ? this.workspace.getProjectWorkspace(projectId) : undefined;
    const projectWorkspaceIneligible = Boolean(
      projectWs &&
        (!projectWs.bound ||
          !projectWs.dir_ready ||
          projectWs.blocking_reason === 'workspace_missing')
    );
    let wantWorktree =
      target.runMode === 'worktree' &&
      Boolean(projectId) &&
      this.hasWorkspaceModule() &&
      !projectWorkspaceIneligible;
    if (target.runMode === 'worktree' && !wantWorktree && this.selectionEpoch === selectionEpochAtStart) {
      this.draftWorkspaceTarget = {
        ...this.draftWorkspaceTarget,
        isGitRepo: false,
        runMode: 'local',
        worktreeBranch: undefined,
      };
      this.emit();
    }

    const modelId =
      options.modelId ??
      (this.cachedSnapshot.activeSession.modelId || this.draftModelId || undefined);
    const body: DTO.CreateSession = {};
    if (projectId) body.project_id = projectId;
    if (options.title?.trim()) body.title = options.title.trim();
    if (modelId) body.active_model = modelId;
    if (options.thinkingLevel !== undefined) body.thinking_level = options.thinkingLevel;

    let created: DTO.Session;
    try {
      created = await this.client.createSession(body);
    } catch (error) {
      this.notify(formatApiError(error, '创建会话失败'));
      return null;
    }

    if (wantWorktree) {
      // Keep session hidden from sidebar until managed Worktree provisioning settles.
      this.stagedDraftSessionIds.add(created.id);
      const branch = target.worktreeBranch?.trim();
      const wtRes = await this.workspace.createSessionWorktree(
        created.id,
        branch ? { branch } : {}
      );
      if (!wtRes.ok) {
        try {
          await this.client.deleteSession(created.id);
          this.stagedDraftSessionIds.delete(created.id);
          this.cleanupDeletedSession(created.id);
          this.emit();
        } catch {
          this.stagedDraftSessionIds.delete(created.id);
          this.sessionMutations.set(created.id, created);
          this.hydratedBySession.set(created.id, { messages: [], runs: [], actions: [] });
          this.hydratedSessionIds.add(created.id);
          this.emit();
          this.notify('创建 Worktree 失败，且自动回滚临时会话未成功，请在左栏手动清理');
        }
        return null;
      }
      this.stagedDraftSessionIds.delete(created.id);
    }

    this.deletedSessionIds.delete(created.id);
    this.sessionMutations.set(created.id, created);
    this.hydratedBySession.set(created.id, { messages: [], runs: [], actions: [] });
    this.hydratedSessionIds.add(created.id);
    if (this.selectionEpoch === selectionEpochAtStart) {
      this.selectionEpoch += 1;
      this.explicitDraft = false;
      this.draftProjectId = '';
      this.draftWorkspaceTarget = { ...DEFAULT_DRAFT_TARGET };
      this.draftThinkingLevel = '';
      this.activeSessionId = created.id;
      this.sessionLoading = false;
    }
    this.emit();
    if (!wantWorktree && this.hasWorkspaceModule()) {
      void this.workspace.refreshSessionWorkspace(created.id);
    }
    return this.cachedSnapshot.sessions.find((s) => s.id === created.id) ?? null;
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

    const resolvePatch = (
      sess: Partial<DTO.Session> | undefined
    ): Omit<DTO.SessionPatch, 'version'> =>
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
      if (isApiErrorStatus(error, 409, 'conflict')) {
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
      this.messaging.clearSession(sessionId);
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
      if (this.activeSessionId === sessionId) {
        this.selectionEpoch += 1;
      }
      this.cleanupDeletedSession(sessionId);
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
    const sameModelInitially =
      this.collectMergedSessions().get(sessionId)?.active_model === modelId;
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

  sendUserMessage = (
    content: string,
    mode: 'send' | 'steer' = 'send',
    options?: {
      thinkingLevel?: DTO.ThinkingLevel | '';
      onResolvedSession?: (sessionId: string) => void;
    }
  ): Promise<boolean> => this.messaging.sendUserMessage(content, mode, options);

  cancelQueuedSteer = (eventId: string): Promise<string | null> =>
    this.messaging.cancelQueuedSteer(eventId);

  expediteQueuedSteer = (eventId: string): Promise<void> =>
    this.messaging.expediteQueuedSteer(eventId);

  abortActiveRun = (): Promise<void> => this.messaging.abortActiveRun();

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
      this.draftWorkspaceTarget = { ...DEFAULT_DRAFT_TARGET };
      this.activeSessionId = forked.id;
      this.sessionLoading = true;
      this.emit();
      await this.hydrateSession(forked.id);
      this.notify('已从此处 Fork 出新会话');
      return this.cachedSnapshot.sessions.find((s) => s.id === forked.id) ?? null;
    } catch (error) {
      if (isApiErrorStatus(error, 409, 'conflict')) {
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

  refreshProjectWorkspace = (projectId: string): Promise<DTO.WorkspaceStatus | null> =>
    this.workspace.refreshProjectWorkspace(projectId);

  refreshSessionWorkspace = (sessionId: string): Promise<DTO.WorkspaceStatus | null> =>
    this.workspace.refreshSessionWorkspace(sessionId);

  refreshActiveWorkspace = (): Promise<DTO.WorkspaceStatus | null> =>
    this.workspace.refreshActiveWorkspace();

  bindProjectWorkspace = async (
    projectId: string,
    rootPath: string
  ): Promise<WorkspaceMutationResult> => {
    const res = await this.workspace.bindProjectWorkspace(projectId, rootPath);
    if (
      res.status &&
      this.draftWorkspaceTarget.kind === 'project' &&
      this.draftWorkspaceTarget.projectId === projectId
    ) {
      this.draftWorkspaceTarget = {
        ...this.draftWorkspaceTarget,
        isGitRepo: false,
        runMode: 'local',
        worktreeBranch: undefined,
      };
      this.emit();
    }
    return res;
  };

  unbindProjectWorkspace = async (projectId: string): Promise<WorkspaceUnbindResult> => {
    const res = await this.workspace.unbindProjectWorkspace(projectId);
    if (
      res.ok &&
      this.draftWorkspaceTarget.kind === 'project' &&
      this.draftWorkspaceTarget.projectId === projectId
    ) {
      this.draftWorkspaceTarget = {
        ...this.draftWorkspaceTarget,
        isGitRepo: false,
        runMode: 'local',
        worktreeBranch: undefined,
      };
      this.emit();
    }
    return res;
  };

  bindSessionWorkspace = (
    sessionId: string,
    rootPath: string
  ): Promise<WorkspaceMutationResult> =>
    this.workspace.bindSessionWorkspace(sessionId, rootPath);

  unbindSessionWorkspace = (sessionId: string): Promise<WorkspaceUnbindResult> =>
    this.workspace.unbindSessionWorkspace(sessionId);

  isManagedWorktreeSession = (sessionId: string): boolean =>
    this.workspace.isManagedWorktreeSession(sessionId);

  refreshSessionWorktreeStatus = (sessionId: string): Promise<GitStatus | null> =>
    this.workspace.refreshSessionWorktreeStatus(sessionId);

  createSessionWorktree = (
    sessionId: string,
    input: CreateWorktreeRequest = {}
  ): Promise<WorktreeCreateResult> => this.workspace.createSessionWorktree(sessionId, input);

  removeSessionWorktree = (
    sessionId: string,
    options: { force?: boolean } = {}
  ): Promise<WorktreeRemoveResult> => this.workspace.removeSessionWorktree(sessionId, options);
}
