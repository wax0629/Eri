export interface RuntimeCapabilities {
  version: string;
  webui_embedded: boolean;
  modules: string[];
  packs: string[];
}

export interface RuntimeHealth {
  status: string;
  home_dir: string;
}

export interface Cursor {
  readonly instance_id: string;
  readonly seq: number;
}

export interface PageQuery {
  marker?: string;
  limit?: number;
}

export interface SessionQuery extends PageQuery {
  project_id?: string;
  include_archived?: boolean;
}

export interface Page<T> {
  items: T[];
  next_marker: string;
  has_more: boolean;
}

export type WireAPI =
  | 'openai-completions' | 'openai-responses' | 'anthropic-messages' | 'google-gemini';
export type ThinkingLevel = 'off' | 'low' | 'medium' | 'high' | 'xhigh' | 'max' | 'ultra';
export type ThinkingMap = Partial<Record<ThinkingLevel, string | null>>;

export interface CompatConfig {
  supports_store?: boolean;
  supports_developer_role?: boolean;
  supports_usage_in_streaming?: boolean;
  supports_reasoning_effort?: boolean;
  max_tokens_field?: string;
  reasoning_effort_field?: string;
  thinking_format?: string;
  headers?: Record<string, string>;
}

export interface ModelConfig {
  id: string;
  display_name?: string;
  wire_api?: WireAPI;
  context_window?: number;
  max_output?: number;
  supports_tools?: boolean;
  inputs?: string[];
  reasoning?: boolean;
  default_thinking?: ThinkingLevel;
  thinking_level_map?: ThinkingMap;
  thinking_map_source?: 'auto' | 'user';
  pricing?: {
    source: 'configured' | 'estimated';
    input_uncached_per_1m?: number;
    cache_read_per_1m?: number;
    cache_write_per_1m?: number;
    output_per_1m?: number;
    reasoning_per_1m?: number;
  };
  compat?: CompatConfig;
}

export interface ModelSpec extends Omit<ModelConfig, 'id'> {
  provider: string;
  model: string;
  wire_api: WireAPI;
  base_url?: string;
}

export interface CatalogEntry {
  ref: string;
  provider_id: string;
  spec: ModelSpec;
}

export interface GroupedModels {
  favorites: CatalogEntry[];
  providers: { provider_id: string; provider_name: string; models: CatalogEntry[] }[];
}

export interface Provider {
  provider_id: string;
  name?: string;
  wire_api: WireAPI;
  base_url?: string;
  compat?: CompatConfig;
  models: ModelConfig[];
}

export type ProviderInput = Omit<Provider, 'provider_id'> & { provider_id?: string };
export type ModelInput = Omit<ModelConfig, 'id'> & { id?: string };
export interface ProviderModel {
  provider_id: string;
  model: ModelConfig;
  spec: ModelSpec;
}

export interface Discovery {
  provider_id: string;
  merged: boolean;
  endpoint_url: string;
  used_fallback: boolean;
  models: { raw_id: string; config: ModelConfig }[];
}

export type AuthInput = { provider?: string } & (
  | { type: 'api_key'; key: string; header?: string; prefix?: string }
  | { type: 'bearer'; token: string }
);

export interface AuthCredentialView {
  provider: string;
  type: AuthInput['type'];
  header?: string;
  configured: boolean;
  masked_value?: string;
  env_vars?: string[];
}

interface Resource {
  id: string;
  created_at: string;
  updated_at: string;
  metadata: Record<string, unknown>;
}

export interface Project extends Resource {
  name: string;
  repo_ref: string;
}

export type ProjectPatch = Partial<Pick<Project, 'name' | 'repo_ref' | 'metadata'>>;
export type CreateProject = ProjectPatch & { name: string; id?: string };

export interface Session extends Resource {
  project_id: string;
  parent_session_id: string;
  forked_up_to_seq: number;
  title: string;
  active_model: string;
  thinking_level: ThinkingLevel | '';
  paused: boolean;
  archived_at: string | null;
  version: number;
}

export type CreateSession = Partial<
  Pick<Session, 'project_id' | 'title' | 'active_model' | 'thinking_level' | 'metadata'>
>;
export interface SessionPatch extends Omit<CreateSession, 'project_id'> {
  version: number;
  project_id?: string | null;
  archived?: boolean;
}

export type ForkSession = Pick<CreateSession, 'title' | 'active_model' | 'thinking_level'> & (
  | { run_id: string; step_no: number; up_to_seq?: never }
  | { up_to_seq: number; run_id?: never; step_no?: never }
);

export interface CompactionRecord {
  id: string;
  session_id: string;
  up_to_seq: number;
  parent_compaction_id?: string;
  summary_text: string;
  summary_tokens: number;
  budget_tokens: number;
  source_estimated_tokens: number;
  provider?: string;
  wire_api?: WireAPI;
  model?: string;
  metadata?: Record<string, unknown>;
  created_at: string;
}

export interface CompactSessionInput {
  instructions?: string;
}

export interface CompactSessionResponse {
  compacted: boolean;
  reason?: string;
  compaction?: CompactionRecord;
  before_tokens?: number;
  after_tokens?: number;
  usage?: Usage | null;
  cost?: Cost | null;
}

export interface HandoffSessionInput {
  title?: string;
  active_model?: string;
  thinking_level?: ThinkingLevel | '';
  instructions?: string;
}

export interface HandoffSessionResponse {
  session: Session;
  handoff_summary: string;
  usage?: Usage | null;
  cost?: Cost | null;
}

export interface TelemetrySettings {
  detail_capture_enabled: boolean;
}

export interface Media {
  mime?: string;
  url?: string;
  data?: string;
}

export interface UploadedAttachment {
  id: string;
  url: string;
  mime: string;
  size_bytes: number;
}

export type InputBlock =
  | { type: 'text'; text: string }
  | { type: 'media'; media: Media & ({ url: string } | { data: string }) };

export type UserInput = {
  idempotency_key?: string;
  thinking_level?: ThinkingLevel | '';
} & (
  | { text: string; blocks?: never }
  | { blocks: InputBlock[]; text?: never }
);

export interface ContentBlock {
  type: 'text' | 'thinking' | 'redacted_thinking' | 'tool_use' | 'tool_result' | 'media';
  text?: string;
  signature?: string;
  redacted_data?: string;
  tool_use_id?: string;
  tool_name?: string;
  tool_input?: unknown;
  thought_signature?: string;
  tool_output?: string;
  is_error?: boolean;
  media?: Media;
}

export interface Usage {
  uncached_input_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  output_tokens: number;
  reasoning_tokens: number;
  has_cache_breakdown: boolean;
}

export type Cost =
  | { status: 'unknown'; cost_usd: null }
  | { status: 'exact' | 'estimated'; cost_usd: number };

export interface UsageSummary {
  tokens: Omit<Usage, 'has_cache_breakdown'>;
  cost: Cost;
  known_cost_usd: number;
  unknown_cost_count: number;
  main_cache_read_tokens: number;
  main_cache_input_tokens: number;
  main_cache_hit_rate: number | null;
  call_count: number;
}

export type StopReason = 'stop' | 'toolUse' | 'length' | 'aborted' | 'error';

export interface Message extends Omit<Resource, 'updated_at'> {
  session_id: string;
  seq: number;
  run_id?: string;
  step_no: number;
  role: 'user' | 'assistant' | 'tool_result';
  content: ContentBlock[];
  provider?: string;
  wire_api?: WireAPI;
  model?: string;
  thinking_level?: ThinkingLevel;
  stop_reason?: StopReason;
  error_message?: string;
  usage: Usage | null;
  cost: Cost;
}

export interface Run extends Resource {
  session_id: string;
  parent_run_id: string;
  tool_profile: string;
  status: 'queued' | 'running' | 'completed' | 'aborted' | 'failed';
  current_step: number;
  epoch: number;
  stop_reason: StopReason | '';
  error_message: string;
  usage_total: UsageSummary;
  started_at: string | null;
  finished_at: string | null;
}

export interface Action extends Omit<Resource, 'metadata'> {
  run_id: string;
  session_id: string;
  message_id: string;
  step_no: number;
  action_index: number;
  tool_use_id: string;
  tool_name: string;
  resolved_target: string;
  args_json: Record<string, unknown>;
  side_effect: boolean;
  state: 'pending' | 'running' | 'ACCEPTED' | 'BLOCKED' | 'UNKNOWN';
  result_summary: string;
  error_message: string;
  result_content: string;
  result_is_error: boolean;
  result_media: Media | null;
  result_metadata: Record<string, string>;
  blob_path: string;
  edit_diff_ref: string;
  started_at: string | null;
  finished_at: string | null;
}

interface Submission {
  event_id: string;
  idempotency_key: string;
  session_id: string;
  run_id: string;
}

export interface InboxEvent extends Submission {
  type: string;
  status: 'pending' | 'claimed' | 'discarded';
  created_at: string;
  claimed_at: string | null;
  discarded_at: string | null;
}

export interface SendMessageResponse extends Submission {
  status: InboxEvent['status'];
  deduplicated: boolean;
}

export interface SteerResponse extends Submission {
  disposition: 'merged_active_run' | 'queued_next_run' | 'discarded';
  duplicate: boolean;
  event_status: InboxEvent['status'];
}

export interface CancelResponse {
  canceled: boolean;
  event: InboxEvent;
}

export interface ExpediteResponse {
  disposition: 'expedited' | 'already_claimed' | 'queued';
  aborted_run_id: string;
  event: InboxEvent;
}

export type WorkspaceBindingScope = 'project' | 'session';
export type WorkspaceSource = WorkspaceBindingScope | 'scratch' | '';
export type WorkspaceBlockingReason =
  | ''
  | 'workspace_unbound'
  | 'workspace_missing'
  | 'dedicated_workspace_missing';

export interface WorkspaceBinding {
  scope: WorkspaceBindingScope;
  scope_id: string;
  project_id?: string;
  session_id?: string;
  root_path: string;
  created_at: string;
  updated_at: string;
}

export interface WorkspaceStatus {
  project_id?: string;
  session_id?: string;
  bound: boolean;
  source: WorkspaceSource;
  root_path: string;
  dir_ready: boolean;
  dedicated: boolean;
  blocking_reason: WorkspaceBlockingReason;
  binding: WorkspaceBinding | null;
}

export interface BindWorkspaceInput {
  root_path: string;
}

export interface WorkspaceDirEntry {
  name: string;
  rel_path: string;
  resolved_target: string;
  is_dir: boolean;
  is_symlink: boolean;
  size_bytes: number;
  mod_time: string;
}

export interface WorkspaceFiles {
  project_id?: string;
  session_id?: string;
  root_path: string;
  rel_path: string;
  resolved_target: string;
  entries: WorkspaceDirEntry[];
  truncated: boolean;
}

export interface WorkspaceFileContent {
  project_id?: string;
  session_id?: string;
  rel_path: string;
  resolved_target: string;
  content: string;
  version: string;
  total_lines: number;
  start_line: number;
  end_line: number;
  next_offset: number;
  size_bytes: number;
  is_binary: boolean;
  truncated: boolean;
  wrapped_long_lines?: boolean;
}

export interface WorkspaceFilesQuery {
  path?: string;
  recursive?: boolean;
  max_depth?: number;
  max_entries?: number;
}

export interface ProjectWorkspaceFilesQuery extends WorkspaceFilesQuery {
  session_id?: string;
}

export interface WorkspaceFileContentQuery {
  path: string;
  offset?: number;
  limit?: number;
}

export interface ProjectWorkspaceFileContentQuery extends WorkspaceFileContentQuery {
  session_id?: string;
}

export type HostDirShortcutKind =
  | 'home'
  | 'desktop'
  | 'documents'
  | 'downloads'
  | 'recent_parent';

export interface HostDirShortcut {
  label: string;
  path: string;
  kind: HostDirShortcutKind;
}

export interface HostDirEntry {
  name: string;
  path: string;
  is_git_repo: boolean;
  is_symlink: boolean;
  hidden: boolean;
}

export interface HostDirsResponse {
  path: string;
  parent_path: string;
  home_path: string;
  is_git_repo: boolean;
  shortcuts: HostDirShortcut[];
  entries: HostDirEntry[];
  truncated: boolean;
}

export interface HostDirsQuery {
  path?: string;
  show_hidden?: boolean;
  prefix?: string;
  limit?: number;
}

export interface CreateHostDirInput {
  parent_path: string;
  name: string;
}

export interface CreateHostDirResponse {
  name: string;
  path: string;
  parent_path: string;
  is_git_repo: boolean;
}
