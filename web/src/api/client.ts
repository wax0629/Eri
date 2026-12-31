import type * as DTO from './types';
import { uploadAttachment } from './attachments';
import {
  ApiError,
  buildQueryString,
  encodePathSegment,
  latestSnapshot,
  request,
  StaleSnapshotError,
  type Method,
} from './transport';

export type * from './types';
export {
  ApiError,
  formatApiError,
  getApiErrorCode,
  isApiError,
  isApiErrorCode,
  isApiErrorStatus,
  latestSnapshot,
  pageWithFallback,
  StaleSnapshotError,
  type ApiErrorCode,
  type ApiErrorMessageMap,
  type ApiErrorMessageResolver,
} from './transport';

export async function fetchCapabilities(signal?: AbortSignal): Promise<DTO.RuntimeCapabilities> {
  return request('GET', '/api/capabilities', undefined, signal);
}

export async function fetchHealthz(signal?: AbortSignal): Promise<DTO.RuntimeHealth> {
  return request('GET', '/healthz', undefined, signal);
}

const provider = (id: string) => `/api/providers/${encodePathSegment(id)}`;
const model = (id: string, name: string) => `${provider(id)}/models/${encodePathSegment(name)}`;
const project = (id: string) => `/api/projects/${encodePathSegment(id)}`;
const session = (id: string) => `/api/sessions/${encodePathSegment(id)}`;
const inbox = (id: string) => `/api/inbox/${encodePathSegment(id)}`;
const query = (params: object = {}) => buildQueryString(params);

function client(signal?: AbortSignal, observe?: (cursor: DTO.Cursor) => void) {
  const send = <T>(method: Method, path: string, body?: unknown) =>
    request<T>(method, path, body, signal, observe);
  const get = <T>(path: string) => send<T>('GET', path);
  const listProviders = () => get<{ providers: DTO.Provider[] }>('/api/providers');

  return {
    capabilities: () => get<DTO.RuntimeCapabilities>('/api/capabilities'),
    getModels: () => get<DTO.GroupedModels>('/api/models'),
    setFavorites: (favorites: string[]) =>
      send<{ favorites: string[] }>('PUT', '/api/models/favorites', { favorites }),
    listProviders,
    // The server only exposes a collection GET for providers.
    async getProvider(id: string) {
      const item = (await listProviders()).providers.find(p => p.provider_id === id);
      if (!item) throw new ApiError(404, 'not_found', 'Provider not found');
      return item;
    },
    putProvider: (id: string, body: DTO.ProviderInput) =>
      send<DTO.Provider>('PUT', provider(id), body),
    deleteProvider: (id: string) =>
      send<{ deleted: boolean; provider_id: string }>('DELETE', provider(id)),
    putModel: (id: string, name: string, body: DTO.ModelInput) =>
      send<DTO.ProviderModel>('PUT', model(id, name), body),
    deleteModel: (id: string, name: string) =>
      send<{ deleted: boolean; provider_id: string; model_id: string }>('DELETE', model(id, name)),
    setThinkingMap: (id: string, name: string, thinking_level_map: DTO.ThinkingMap) =>
      send<DTO.ProviderModel>('PUT', model(id, name) + '/thinking-map', { thinking_level_map }),
    discoverModels: (id: string, merge = false) =>
      send<DTO.Discovery>('POST', provider(id) + '/discover', { merge }),
    listAuth: () => get<{ credentials: DTO.AuthCredentialView[] }>('/api/auth'),
    getAuth: (id: string) => get<DTO.AuthCredentialView>('/api/auth/' + encodePathSegment(id)),
    putAuth: (id: string, body: DTO.AuthInput) =>
      send<DTO.AuthCredentialView>('PUT', '/api/auth/' + encodePathSegment(id), body),
    deleteAuth: (id: string) =>
      send<{ deleted: boolean; provider: string }>('DELETE', '/api/auth/' + encodePathSegment(id)),

    listProjects: (params?: DTO.PageQuery) => get<DTO.Page<DTO.Project>>('/api/projects' + query(params)),
    getProject: (id: string) => get<DTO.Project>(project(id)),
    createProject: (body: DTO.CreateProject) => send<DTO.Project>('POST', '/api/projects', body),
    patchProject: (id: string, body: DTO.ProjectPatch) =>
      send<DTO.Project>('PATCH', project(id), body),
    deleteProject: (id: string) => send<void>('DELETE', project(id)),
    getProjectWorkspace: (id: string) => get<DTO.WorkspaceStatus>(project(id) + '/workspace'),
    bindProjectWorkspace: (id: string, body: DTO.BindWorkspaceInput) =>
      send<DTO.WorkspaceStatus>('PUT', project(id) + '/workspace', { root_path: body.root_path }),
    unbindProjectWorkspace: (id: string) => send<void>('DELETE', project(id) + '/workspace'),
    listProjectWorkspaceFiles: (id: string, params?: DTO.ProjectWorkspaceFilesQuery) =>
      get<DTO.WorkspaceFiles>(
        project(id) +
          '/files' +
          query({
            session_id: params?.session_id,
            path: params?.path,
            recursive: params?.recursive,
            max_depth: params?.max_depth,
            max_entries: params?.max_entries,
          }),
      ),
    readProjectWorkspaceFileContent: (id: string, params: DTO.ProjectWorkspaceFileContentQuery) =>
      get<DTO.WorkspaceFileContent>(
        project(id) +
          '/files/content' +
          query({
            session_id: params.session_id,
            path: params.path,
            offset: params.offset,
            limit: params.limit,
          }),
      ),

    listSessions: (params?: DTO.SessionQuery) => get<DTO.Page<DTO.Session>>('/api/sessions' + query(params)),
    getSession: (id: string) => get<DTO.Session>(session(id)),
    createSession: (body: DTO.CreateSession = {}) => send<DTO.Session>('POST', '/api/sessions', body),
    patchSession: (id: string, body: DTO.SessionPatch) => send<DTO.Session>('PATCH', session(id), body),
    deleteSession: (id: string) => send<void>('DELETE', session(id)),
    getSessionWorkspace: (id: string) => get<DTO.WorkspaceStatus>(session(id) + '/workspace'),
    bindSessionWorkspace: (id: string, body: DTO.BindWorkspaceInput) =>
      send<DTO.WorkspaceStatus>('PUT', session(id) + '/workspace', { root_path: body.root_path }),
    unbindSessionWorkspace: (id: string) => send<void>('DELETE', session(id) + '/workspace'),
    listSessionWorkspaceFiles: (id: string, params?: DTO.WorkspaceFilesQuery) =>
      get<DTO.WorkspaceFiles>(
        session(id) +
          '/files' +
          query({
            path: params?.path,
            recursive: params?.recursive,
            max_depth: params?.max_depth,
            max_entries: params?.max_entries,
          }),
      ),
    readSessionWorkspaceFileContent: (id: string, params: DTO.WorkspaceFileContentQuery) =>
      get<DTO.WorkspaceFileContent>(
        session(id) +
          '/files/content' +
          query({
            path: params.path,
            offset: params.offset,
            limit: params.limit,
          }),
      ),
    forkSession: (id: string, body: DTO.ForkSession) => send<DTO.Session>('POST', session(id) + '/fork', body),
    compactSession: (id: string, body: DTO.CompactSessionInput = {}) =>
      send<DTO.CompactSessionResponse>('POST', session(id) + '/compact', body),
    handoffSession: (id: string, body: DTO.HandoffSessionInput = {}) =>
      send<DTO.HandoffSessionResponse>('POST', session(id) + '/handoff', body),
    listMessages: (id: string, params?: DTO.PageQuery) =>
      get<DTO.Page<DTO.Message>>(session(id) + '/messages' + query(params)),
    uploadAttachment: (body: Blob | ArrayBuffer, options?: { mime?: string }) =>
      uploadAttachment(body, { ...options, signal }),
    sendMessage: (id: string, body: DTO.UserInput) =>
      send<DTO.SendMessageResponse>('POST', session(id) + '/messages', body),
    steer: (id: string, body: DTO.UserInput) =>
      send<DTO.SteerResponse>('POST', session(id) + '/steer', body),
    pauseSession: (id: string) => send<DTO.Session>('POST', session(id) + '/pause', {}),
    resumeSession: (id: string) => send<DTO.Session>('POST', session(id) + '/resume', {}),
    abortSession: (id: string) =>
      send<{ session_id: string; aborted: boolean }>('POST', session(id) + '/abort', {}),
    listRuns: (id: string, params?: DTO.PageQuery) =>
      get<DTO.Page<DTO.Run>>(session(id) + '/runs' + query(params)),
    getRun: (id: string) => get<DTO.Run>('/api/runs/' + encodePathSegment(id)),
    abortRun: (id: string) =>
      send<{ session_id: string; run_id: string; aborted: boolean }>('POST', '/api/runs/' + encodePathSegment(id) + '/abort', {}),
    listActions: (id: string) =>
      get<{ run_id: string; actions: DTO.Action[] }>('/api/runs/' + encodePathSegment(id) + '/actions'),
    getInboxEvent: (id: string) => get<DTO.InboxEvent>(inbox(id)),
    cancelInboxEvent: (id: string) => send<DTO.CancelResponse>('POST', inbox(id) + '/cancel', {}),
    expediteInboxEvent: (id: string) => send<DTO.ExpediteResponse>('POST', inbox(id) + '/expedite', {}),
  };
}

export const api = client();
export type ApiClient = typeof api;
export type SnapshotClient = Pick<ApiClient,
  Extract<keyof ApiClient, 'capabilities' | `get${string}` | `list${string}` | `read${string}`>>;

/** Only this load's responses participate. The earliest pre-handler sample covers all resources. */
export async function captureSnapshot<T>(load: (api: SnapshotClient) => Promise<T>, signal?: AbortSignal) {
  let start: DTO.Cursor | undefined;
  const value = await load(client(signal, cursor => {
    if (start && start.instance_id !== cursor.instance_id) throw new StaleSnapshotError();
    if (!start || cursor.seq < start.seq) start = cursor;
  }));
  if (!start) throw new Error('Snapshot requires an API response');
  if (start.instance_id !== latestSnapshot()?.instance_id) throw new StaleSnapshotError();
  return { value, cursor: start };
}
