import {
  buildQueryString,
  formatApiError,
  getApiErrorCode,
  isApiErrorCode,
  isApiErrorStatus,
  request,
  type ApiErrorMessageMap,
} from './transport';

export type MemoryScope = 'global' | 'project';
export type SkillSource = 'workspace' | 'personal' | 'pack' | 'builtin' | (string & {});
export interface MemoryScopeQuery { scope: MemoryScope; project_id?: string; }
export interface MemoryMeta { path: string; version: string; size_bytes: number; lines: number; updated_at: string; }
export interface MemoryListItem extends MemoryMeta { is_index: boolean; }
export interface ListMemoryResponse extends MemoryScopeQuery { items: MemoryListItem[]; }
export interface GetMemoryFileQuery extends MemoryScopeQuery { path: string; }
export interface MemoryFileResponse extends MemoryScopeQuery, MemoryMeta { content: string; }
export interface PutMemoryFileInput extends MemoryScopeQuery {
  path: string;
  content: string;
  expected_version?: string;
  create_only?: boolean;
  save_conflict_draft?: boolean;
}
export interface PutMemoryFileResponse extends MemoryScopeQuery {
  path: string;
  created: boolean;
  version: string;
  bytes_written: number;
}
export interface DeleteMemoryFileQuery extends MemoryScopeQuery { path: string; expected_version: string; }
export interface SkillItem { name: string; description: string; source: SkillSource; path: string; archived: boolean; }
export interface AgentsMDStatus { path: string; loaded: boolean; truncated: boolean; lines: number; total_lines: number; }
export interface ListSkillsQuery { session_id?: string; project_id?: string; }
export interface ListSkillsResponse { items: SkillItem[]; agents_md: AgentsMDStatus; }
export interface MemoryConflictDetails { current_version: string; current_content: string; conflict_draft_path?: string; }
export interface SecretDetectedDetails { rule: string; }

const KNOWLEDGE_ERROR_MESSAGES: ApiErrorMessageMap = {
  invalid_input: '参数或相对 .md 路径格式无效，请检查后重试',
  not_found: '目标记忆文件、项目或会话不存在',
  conflict: '文件版本冲突，请核对远端最新内容后再决定处理方式',
  secret_detected: '检测到明文密钥，已拦截保存；请移除敏感凭据后重试',
  request_too_large: '记忆内容超出大小上限，请精简后再保存',
  runtime_closed: 'Eri 后端已关闭，请稍后重试',
};

export const getKnowledgeErrorCode = getApiErrorCode;
export const isKnowledgeErrorCode = isApiErrorCode;
export const formatKnowledgeError = (error: unknown, fallback: string) =>
  formatApiError(error, fallback, KNOWLEDGE_ERROR_MESSAGES);

export function getMemoryConflictDetails(error: unknown): MemoryConflictDetails | null {
  if (!isApiErrorStatus(error, 409, 'conflict')) return null;
  const details = (error as { details?: Record<string, unknown> }).details;
  if (!details || typeof details.current_version !== 'string' || typeof details.current_content !== 'string') return null;
  const draftPath = typeof details.conflict_draft_path === 'string' && details.conflict_draft_path ? details.conflict_draft_path : undefined;
  return { current_version: details.current_version, current_content: details.current_content, conflict_draft_path: draftPath };
}

export function getSecretDetectedDetails(error: unknown): SecretDetectedDetails | null {
  if (!isApiErrorStatus(error, 422, 'secret_detected')) return null;
  const details = (error as { details?: Record<string, unknown> }).details;
  return { rule: typeof details?.rule === 'string' ? details.rule : '' };
}

const scopeParams = (scope: MemoryScope, projectId?: string) => ({
  scope,
  project_id: scope === 'project' ? projectId?.trim() || undefined : undefined,
});

export function listMemory(query: MemoryScopeQuery, signal?: AbortSignal): Promise<ListMemoryResponse> {
  return request<ListMemoryResponse>('GET', `/api/memory${buildQueryString(scopeParams(query.scope, query.project_id), { omitEmpty: true })}`, undefined, signal);
}

export function getMemoryFile(query: GetMemoryFileQuery, signal?: AbortSignal): Promise<MemoryFileResponse> {
  const qs = buildQueryString({ ...scopeParams(query.scope, query.project_id), path: query.path }, { omitEmpty: true });
  return request<MemoryFileResponse>('GET', `/api/memory/file${qs}`, undefined, signal);
}

export function putMemoryFile(input: PutMemoryFileInput, signal?: AbortSignal): Promise<PutMemoryFileResponse> {
  const expectedVersion = input.expected_version?.trim() || '';
  if (input.create_only && expectedVersion) throw new TypeError('create_only and expected_version cannot both be set');
  const payload: Record<string, unknown> = { scope: input.scope, path: input.path, content: input.content };
  if (input.scope === 'project' && input.project_id?.trim()) payload.project_id = input.project_id.trim();
  if (expectedVersion) payload.expected_version = expectedVersion;
  if (input.create_only) payload.create_only = true;
  if (input.save_conflict_draft) payload.save_conflict_draft = true;
  return request<PutMemoryFileResponse>('PUT', '/api/memory/file', payload, signal);
}

export function deleteMemoryFile(query: DeleteMemoryFileQuery, signal?: AbortSignal): Promise<void> {
  const expectedVersion = query.expected_version.trim();
  if (!expectedVersion) throw new TypeError('expected_version is required to delete a memory file');
  const qs = buildQueryString({ ...scopeParams(query.scope, query.project_id), path: query.path, expected_version: expectedVersion }, { omitEmpty: true });
  return request<void>('DELETE', `/api/memory/file${qs}`, undefined, signal);
}

export function listSkills(query?: ListSkillsQuery, signal?: AbortSignal): Promise<ListSkillsResponse> {
  const sessionId = query?.session_id?.trim() || '';
  const projectId = query?.project_id?.trim() || '';
  // Backend rejects both session_id and project_id with 400 invalid_input.
  if (sessionId && projectId) throw new TypeError('listSkills accepts either session_id or project_id, not both');
  const qs = buildQueryString({ session_id: sessionId || undefined, project_id: projectId || undefined }, { omitEmpty: true });
  return request<ListSkillsResponse>('GET', `/api/skills${qs}`, undefined, signal);
}

export const knowledgeApi = { listMemory, getMemoryFile, putMemoryFile, deleteMemoryFile, listSkills };
export type KnowledgeApi = typeof knowledgeApi;
