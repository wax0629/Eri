import { ApiError, pageWithFallback, type SnapshotClient } from '../../api/client';
import type { EventSnapshot } from '../../api/sync';
import type * as DTO from '../../api/types';

const PAGE_LIMIT = 200;

export interface SessionHydration {
  messages: DTO.Message[];
  runs: DTO.Run[];
  actions: DTO.Action[];
}

export interface CoreSnapshot extends EventSnapshot {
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

export interface CoreSnapshotContext {
  getActiveSessionId: () => string;
  getExplicitDraft: () => boolean;
  getTrackedInboxIds: () => string[];
  selectionEpoch: number;
  projectMutationEpoch: number;
  workspaceMutationEpoch: number;
}

export function hasWorkspaceModuleCapability(
  capabilities: DTO.RuntimeCapabilities | null
): boolean {
  return Boolean(capabilities?.modules?.includes('pkg/modules/workspace'));
}

export async function fetchAllPages<T>(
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

export async function fetchActionsForRuns(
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

export async function loadCoreSnapshot(
  snapApi: SnapshotClient,
  ctx: CoreSnapshotContext
): Promise<CoreSnapshot> {
  const [capabilities, models, projects, sessions] = await Promise.all([
    snapApi.capabilities(),
    snapApi.getModels(),
    fetchAllPages((q) => snapApi.listProjects(q)),
    fetchAllPages((q) => snapApi.listSessions({ ...q, include_archived: false })),
  ]);

  // Read active selection after sessions resolve so mid-resync switches or deletions are reflected.
  const preferredId = ctx.getActiveSessionId();
  let loadedSessionId = ctx.getExplicitDraft()
    ? ''
    : preferredId && sessions.some((s) => s.id === preferredId && !s.archived_at)
      ? preferredId
      : (sessions[0]?.id ?? '');

  let messages: DTO.Message[] = [];
  let runs: DTO.Run[] = [];
  let actions: DTO.Action[] = [];

  if (loadedSessionId) {
    try {
      const [loadedMessages, loadedRuns] = await Promise.all([
        fetchAllPages((q) => snapApi.listMessages(loadedSessionId, q)),
        fetchAllPages((q) => snapApi.listRuns(loadedSessionId, q)),
      ]);
      messages = loadedMessages;
      runs = loadedRuns;
      actions = await fetchActionsForRuns(snapApi, runs, messages);
    } catch (err) {
      if (
        err instanceof ApiError &&
        err.status === 404 &&
        ctx.getActiveSessionId() !== loadedSessionId
      ) {
        loadedSessionId = '';
        messages = [];
        runs = [];
        actions = [];
      } else {
        throw err;
      }
    }
  }

  const projectWorkspaces: Record<string, DTO.WorkspaceStatus> = {};
  const sessionWorkspaces: Record<string, DTO.WorkspaceStatus> = {};
  if (hasWorkspaceModuleCapability(capabilities)) {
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

  // Collect tracked steer IDs right before querying inbox so late 202 receipts during resync are reconciled.
  const checkedInboxSet = new Set<string>();
  const inbox: DTO.InboxEvent[] = [];
  for (let round = 0; round < 3; round++) {
    const pendingIds = ctx.getTrackedInboxIds().filter((id) => !checkedInboxSet.has(id));
    if (pendingIds.length === 0) break;
    for (const id of pendingIds) checkedInboxSet.add(id);
    const results = await Promise.all(
      pendingIds.map(async (eventId) => {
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
    checkedInboxIds: [...checkedInboxSet],
    selectionEpochAtStart: ctx.selectionEpoch,
    projectEpochAtStart: ctx.projectMutationEpoch,
    workspaceEpochAtStart: ctx.workspaceMutationEpoch,
  };
}
