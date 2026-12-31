import { createContext, useContext, type ReactNode } from 'react';
import type {
  CompactSessionResponse,
  GroupedModels,
  HandoffSessionInput,
  RuntimeCapabilities,
  ThinkingLevel,
  ThinkingMap,
  WorkspaceStatus,
} from '../api/client';
import type { CreateWorktreeRequest, GitStatus, WorktreeInfo } from '../api/worktree';

/* ============================================================================
 * Eri 4-Layer Architecture Contracts
 *   Layer 1: Core Shell (Project/Session tree, Dialogue & Run Control, Model Settings, Empty UI Slots)
 *   Layer 2: UI Module (6 Slots: sidebar, workspace, session-header, composer, message-renderer, settings, theme)
 *   Layer 3: Pack (Self-contained user toggle unit, ZERO cross-pack dependencies)
 *   Layer 4: View / Layout Preference (Hide/show/reorder/collapse views without disabling Packs)
 * ============================================================================ */

export type ThemeMode = 'dark' | 'light';

export type EriSlotName =
  | 'sidebar'
  | 'workspace'
  | 'session-header'
  | 'composer'
  | 'message-renderer'
  | 'settings'
  | 'theme';

export type PackId = 'coding' | 'inspector' | 'automation';

export type WorkspaceBindingMode =
  | 'bound_repo'
  | 'scratch'
  | 'workspace_missing'
  | 'worktree_missing'
  | 'unbound_chat';

export interface WorkspaceBindingDialogTarget {
  scope: 'project' | 'session';
  projectId?: string;
  sessionId?: string;
  openNonce?: number;
}

export interface FilesInspectRequest {
  actionId: string;
  filePath?: string;
  nonce: number;
}

export interface WorkspaceMutationResult {
  status: WorkspaceStatus | null;
  error?: string;
}

export interface WorkspaceUnbindResult {
  ok: boolean;
  error?: string;
}

export interface WorktreeCreateResult {
  ok: boolean;
  info?: WorktreeInfo;
  status?: WorkspaceStatus | null;
  error?: string;
  code?: string;
}

export interface WorktreeRemoveResult {
  ok: boolean;
  dirty?: boolean;
  error?: string;
  code?: string;
}

export type DraftRunMode = 'local' | 'worktree';

export interface DraftWorkspaceTarget {
  kind: 'standalone' | 'project' | 'local_dir';
  projectId?: string;
  localDirPath?: string;
  isGitRepo?: boolean;
  runMode: DraftRunMode;
  worktreeBranch?: string;
}

export interface CreateProjectWithWorkspaceInput {
  name: string;
  repoRef?: string;
  rootPath?: string;
  enterDraft?: boolean;
}

export interface CreateProjectWithWorkspaceResult {
  project: Project | null;
  workspaceStatus?: WorkspaceStatus | null;
  error?: string;
  rolledBack?: boolean;
}

export type ActionState = 'pending' | 'running' | 'ACCEPTED' | 'BLOCKED' | 'UNKNOWN';

export interface ModelOption {
  id: string;
  label: string;
  provider: string;
  wireProtocol: string;
  contextWindow: string;
  inputs?: string[];
  isFavorite?: boolean;
  reasoning?: boolean;
  defaultThinking?: ThinkingLevel;
  thinkingLevelMap?: ThinkingMap;
}

/**
 * Cross-device Project entity (eri-sync compatible).
 * Decoupled from local filesystem directory bindings, which remain machine-local.
 */
export interface Project {
  id: string;
  name: string;
  description?: string;
  repoRef?: string;
  syncStatus: 'synced' | 'local_only' | 'syncing';
  originDevice: string;
  /** Machine-local directory binding hint (never synced across devices) */
  defaultLocalDir: string | null;
  /** Machine-local workspace inspection status (populated when workspace module is enabled) */
  workspaceStatus?: WorkspaceStatus;
}

export interface Session {
  id: string;
  projectId: string;
  title: string;
  rawTitle?: string;
  subtitle?: string;
  updatedAt: string;
  modelId: string;
  thinkingLevel?: ThinkingLevel | '';
  status: 'idle' | 'running' | 'paused' | 'attention_unknown';
  bindingMode: WorkspaceBindingMode;
  /** Local machine effective directory path (project, dedicated session, or scratch) */
  localDir: string | null;
  /** Dedicated session directory / git worktree path when session-level override is configured */
  worktreePath?: string | null;
  gitBranch?: string;
  /** Live session workspace status returned by GET /api/sessions/{id}/workspace */
  workspaceStatus?: WorkspaceStatus;
  activeRunId: string;
  version?: number;
  paused?: boolean;
  archivedAt?: string | null;
  files?: FileNode[];
  gitChanges?: ActionDiff[];
  traceRuns?: RunTraceData[];
  contextManifests?: ContextManifestData[];
  parentSessionId?: string;
  handoffParentSessionId?: string;
  forkedFromStep?: number;
  forkedUpToSeq?: number;
  latestRunStatus?: 'queued' | 'running' | 'completed' | 'aborted' | 'failed';
  latestRunErrorMessage?: string;
}

export interface ActionDiff {
  actionId: string;
  filePath: string;
  language: string;
  operation: 'edit' | 'write';
  /** True when write created a brand-new file; false when overwriting or editing an existing file */
  isNewFile?: boolean;
  addedLines: number;
  removedLines: number;
  oldContent: string;
  newContent: string;
  unifiedPatch: string;
  timestamp: string;
  stepNumber: number;
  summary: string;
}

export interface ReadActionMeta {
  path: string;
  startLine?: number;
  endLine?: number;
  totalLines?: number;
  truncated?: boolean;
  nextOffset?: number;
  wrappedLongLines?: boolean;
  isBinary?: boolean;
  totalBytes?: number;
  version?: string;
  contentPreview?: string;
}

export type ExecTaskStatus = 'running' | 'exited' | 'failed' | 'stopped' | 'timed_out';
export type ExecTaskOperation = 'list' | 'status' | 'output' | 'input' | 'stop';

export interface ExecActionMeta {
  tool: 'bash' | 'task';
  /** Full command string for bash or command reported by task status/stop */
  command?: string;
  /** Optional model-provided human-readable intent phrase for bash */
  description?: string;
  /** Task action kind for task tool (list/status/output/input/stop) */
  taskAction?: ExecTaskOperation;
  /** Associated background task identifier (tsk_...) */
  taskId?: string;
  /** Process lifecycle status reported by tool output or metadata */
  status?: ExecTaskStatus;
  /** True when daemon=true was requested or reported */
  daemon?: boolean;
  /** True when bash auto-backgrounded or returned an active background task */
  backgrounded?: boolean;
  /** Process exit code when finished */
  exitCode?: number;
  /** Effective working directory reported by tool or requested in args */
  cwd?: string;
  /** Execution duration reported by tool metadata/output (ms) */
  durationMs?: number;
  /** Incremental byte cursor fields */
  nextOffset?: number;
  totalBytes?: number;
  eof?: boolean;
  truncated?: boolean;
  /** Task list metadata for task action=list */
  taskCount?: number;
  /** Bytes written for task action=input */
  bytesWritten?: number;
  /** Blob reference (e.g. blob://act_...) when large output was persisted */
  blobRef?: string;
  /** Structured error message from tool metadata/output */
  errorMessage?: string;
  /** Clean output body (headers stripped) for bounded display */
  output?: string;
}

export type WebActionKind = 'search' | 'web_read';

export type WebErrorKind =
  | 'timeout'
  | 'not_found'
  | 'http_status'
  | 'anti_bot'
  | 'rate_limited'
  | 'upstream_error'
  | 'ssrf_blocked'
  | 'binary_unsupported'
  | 'unreachable'
  | 'too_many_redirects'
  | 'body_too_large'
  | 'capability_unavailable'
  | 'invalid_request'
  | 'unknown';

export interface WebSearchHit {
  title: string;
  url: string;
  domain: string;
  snippet?: string;
  publishedAt?: string;
}

export interface WebActionMeta {
  kind: WebActionKind;
  /** Normalized search query for kind === 'search' */
  query?: string;
  /** Search provider attribution (e.g. tavily, brave, searxng, duckduckgo) */
  provider?: string;
  /** Traceable search hits after strict http(s) URL protocol validation */
  hits?: WebSearchHit[];
  /** Total valid hit count */
  resultCount?: number;
  /** Count of raw hits dropped due to non-http(s) or malformed URL schemes */
  filteredHitCount?: number;
  /** Optional search filter hints from tool arguments */
  allowedDomains?: string[];
  blockedDomains?: string[];
  recency?: string;
  /** Requested webpage URL for kind === 'web_read' */
  url?: string;
  /** Final URL after cross-URL HTTP redirect (only set when different from url) */
  finalUrl?: string;
  /** Normalized hostname for url */
  domain?: string;
  /** Normalized hostname for finalUrl */
  finalDomain?: string;
  /** Extracted page title */
  title?: string;
  /** HTTP Content-Type reported by backend */
  contentType?: string;
  /** Extracted webpage text body (headers stripped) */
  content?: string;
  /** 1-based line pagination bounds */
  startLine?: number;
  endLine?: number;
  totalLines?: number;
  truncated?: boolean;
  nextOffset?: number;
  /** Untrusted external web provenance marker */
  sourceTrust?: string;
  /** Structured error attribution when tool execution failed */
  errorCode?: string;
  errorKind?: WebErrorKind;
  httpStatus?: number;
  errorMessage?: string;
}

export interface ActionItem {
  id: string;
  toolName: string;
  category: 'read_only' | 'side_effect';
  state: ActionState;
  isError?: boolean;
  title: string;
  targetPath?: string;
  argsSummary: string;
  argsJson: Record<string, unknown>;
  outputPreview?: string;
  durationMs?: number;
  /** Populated when state === 'BLOCKED' by PolicyHook */
  policyReason?: string;
  /** Populated when state === 'UNKNOWN' after process crash during side-effect execution */
  recoveryHint?: string;
  /** Structured read summary populated for read / read_file actions */
  readMeta?: ReadActionMeta;
  /** Structured execution summary populated for bash / task actions */
  execMeta?: ExecActionMeta;
  /** Structured web search / webpage read provenance summary */
  webMeta?: WebActionMeta;
  /** Populated for edit / write file mutations */
  diff?: ActionDiff;
  /** Optional Layer-3 observation-masked blob reference */
  blobRef?: string;
}

export type MessageForkTarget =
  | { run_id: string; step_no: number }
  | { up_to_seq: number };

export interface MessageAttachment {
  id: string;
  url: string;
  src: string;
  mime?: string;
  name?: string;
}

export interface ImageAttachmentInput {
  id: string;
  url: string;
  mime: string;
}

export interface Message {
  id: string;
  renderKey?: string;
  sessionId: string;
  role: 'user' | 'assistant';
  stepNumber: number;
  seq?: number;
  runId?: string;
  timestamp: string;
  createdAtMs?: number;
  synthetic?: boolean;
  syntheticSource?: string;
  modelLabel?: string;
  provider?: string;
  isStreaming?: boolean;
  stopReason?: string;
  errorMessage?: string;
  forkTarget?: MessageForkTarget;
  thinking?: {
    durationSec?: number;
    content: string;
  };
  content: string;
  attachments?: MessageAttachment[];
  actions?: ActionItem[];
  metrics?: {
    latencyMs?: number;
    ttftMs?: number;
    tokensIn?: number;
    tokensOut?: number;
    costUsd?: number | null;
    costStatus?: 'exact' | 'estimated' | 'unknown';
  };
  coalescedCount?: number;
}

/**
 * Eri 5-Bucket Mutually Exclusive Token Accounting
 */
export interface TokenBuckets {
  uncachedInput: number;
  cacheRead: number;
  cacheWrite: number;
  output: number;
  reasoning: number;
}

export interface SpanItem {
  id: string;
  runId: string;
  stepNumber: number;
  name: string;
  kind: 'llm' | 'tool';
  purpose?: 'main' | 'compaction';
  concurrency?: 'concurrent_read_only' | 'serial_side_effect';
  state: 'ok' | 'warning' | 'blocked' | 'unknown';
  startOffsetMs: number;
  durationMs: number;
  ttftMs?: number;
  modelLabel?: string;
  tokens?: TokenBuckets | null;
  /** null means provider did not report breakdown / exact cost */
  costUsd: number | null;
  detail?: string;
}

export interface RunTraceData {
  runId: string;
  sessionId: string;
  label: string;
  modelLabel: string;
  providerLabel: string;
  billingMode: 'exact_5_bucket' | 'unreported_breakdown';
  totalDurationMs: number;
  ttftMs: number;
  stepCount: number;
  /** null when billing breakdown is unreported; partialFallbackUsd holds fallback estimate if any */
  totalCostUsd: number | null;
  costBreakdownNote: string;
  /** null means "未上报" — NEVER render 0% when unreported! */
  cacheHitRatePct: number | null;
  tokens: TokenBuckets | null;
  spans: SpanItem[];
}

export interface ContextLayer1Segment {
  name: string;
  kind: 'system' | 'tools' | 'skills_l0' | 'agents_md' | 'memory_md';
  tokens: number;
  hash: string;
  preview: string;
}

export interface ContextHistoryItem {
  id: string;
  role: 'user' | 'assistant' | 'tool_masked' | 'tool_active';
  label: string;
  tokens: number;
  preview: string;
  blobPointer?: {
    blobId: string;
    retrievalTool: 'read_blob';
    originalBytes: number;
    summary: string;
  };
}

export interface ContextDynamicTailEntry {
  key: string;
  label: string;
  value: string;
  source: 'clock' | 'git' | 'steer' | 'watchdog';
}

export interface ContextManifestData {
  callId: string;
  sessionId: string;
  stepLabel: string;
  modelLabel: string;
  totalPromptTokens: number;
  contextWindowLimit: number;
  localPrefixStability: {
    isStable: boolean;
    sha256: string;
    matchedBytes: number;
    statusLabel: string;
  };
  providerReportedCache: {
    status: 'hit' | 'unreported' | 'miss';
    hitRatePct: number | null;
    cachedTokens: number | null;
    note: string;
  };
  layer1StaticPrefix: {
    tokenCount: number;
    sha256: string;
    isByteStable: boolean;
    segments: ContextLayer1Segment[];
  };
  layer2CompactionSummary: {
    tokenCount: number;
    anchoredUpToStep: number;
    triggeredBy: string;
    markdownSummary: string;
  };
  layer3ActiveHistory: {
    tokenCount: number;
    turnCount: number;
    maskedBlobCount: number;
    items: ContextHistoryItem[];
  };
  layer4DynamicTail: {
    tokenCount: number;
    entries: ContextDynamicTailEntry[];
  };
}

export interface InboxEvent {
  id: string;
  sessionId: string;
  sessionTitle: string;
  source: 'user_followup' | 'steer' | 'timer_cron' | 'timer_dream' | 'im_channel';
  status: 'claimed' | 'coalesced' | 'queued' | 'blocked_paused';
  createdAt: string;
  summary: string;
  coalescedIds?: string[];
  blockedReason?: string;
  scheduleSpec?: string;
}

export interface FileNode {
  id: string;
  name: string;
  path: string;
  kind: 'file' | 'folder';
  language?: string;
  gitStatus?: 'M' | 'A' | 'D' | 'U';
  content?: string;
  originalGitContent?: string;
  children?: FileNode[];
}

export interface SidebarTabContribution {
  id: string;
  title: string;
  badge?: string | number;
  render: () => ReactNode;
}

export interface WorkspaceContribution {
  id: string;
  title: string;
  badge?: string;
  render: () => ReactNode;
}

export interface SettingsTabContribution {
  id: string;
  title: string;
  render: () => ReactNode;
}

/**
 * Self-contained Pack Definition (ZERO cross-pack dependencies).
 * Toggling a Pack off removes all of its contributed UI slots cleanly.
 */
export interface PackDefinition {
  id: PackId;
  name: string;
  tagline: string;
  description: string;
  category: 'builtin' | 'scenario_preview';
  backendModules: string[];
  contributedSlots: EriSlotName[];
  sidebarViews?: SidebarTabContribution[];
  workspaceView?: WorkspaceContribution;
  renderSessionHeader?: () => ReactNode;
  renderComposerActions?: () => ReactNode;
  messageRenderers?: Record<
    string,
    (props: { action: ActionItem; session: Session }) => ReactNode
  >;
  settingsTab?: SettingsTabContribution;
}

/**
 * Pure visual View / Layout preference.
 * Hiding or reordering a sidebar view NEVER disables the underlying Pack.
 */
export interface SidebarViewPref {
  viewId: string;
  packId: PackId;
  title: string;
  visible: boolean;
  order: number;
}

export interface QueuedSteer {
  id: string;
  sessionId: string;
  content: string;
  attachments?: ImageAttachmentInput[];
  createdAt: string;
  runId?: string;
  status?: 'pending' | 'expediting' | 'canceling';
}

export interface WorkbenchStateContextValue {
  /* Theme */
  theme: ThemeMode;
  setTheme: (theme: ThemeMode) => void;
  toggleTheme: () => void;

  /* Projects, Sessions & Models */
  models: ModelOption[];
  groupedModels?: GroupedModels;
  projects: Project[];
  sessions: Session[];
  activeSessionId: string;
  activeSession: Session;
  draftProjectId?: string;
  draftWorkspaceTarget?: DraftWorkspaceTarget;
  selectSession: (sessionId: string) => void;
  startDraftSession?: (projectId?: string) => void;
  setDraftWorkspaceTarget?: (target: DraftWorkspaceTarget) => void;
  createProject?: (name: string, repoRef?: string) => Promise<Project | null>;
  createProjectWithWorkspace?: (
    input: CreateProjectWithWorkspaceInput
  ) => Promise<CreateProjectWithWorkspaceResult>;
  renameProject?: (projectId: string, name: string) => Promise<Project | null>;
  deleteProject?: (projectId: string) => Promise<boolean>;
  createSession?: (options?: {
    projectId?: string;
    title?: string;
    modelId?: string;
    thinkingLevel?: ThinkingLevel | '';
  }) => Promise<Session | null>;
  renameSession?: (sessionId: string, title: string) => Promise<Session | null>;
  archiveSession?: (sessionId: string) => Promise<boolean>;
  deleteSession?: (sessionId: string) => Promise<boolean>;
  refreshModels?: () => Promise<void>;
  projectWorkspaces?: Record<string, WorkspaceStatus>;
  sessionWorkspaces?: Record<string, WorkspaceStatus>;
  sessionGitStatuses?: Record<string, GitStatus>;
  workspaceRevision?: number;
  bindProjectWorkspace?: (projectId: string, rootPath: string) => Promise<WorkspaceMutationResult>;
  unbindProjectWorkspace?: (projectId: string) => Promise<WorkspaceUnbindResult>;
  bindSessionWorkspace?: (sessionId: string, rootPath: string) => Promise<WorkspaceMutationResult>;
  unbindSessionWorkspace?: (sessionId: string) => Promise<WorkspaceUnbindResult>;
  refreshSessionWorkspace?: (sessionId: string) => Promise<WorkspaceStatus | null>;
  refreshActiveWorkspace?: () => Promise<WorkspaceStatus | null>;
  isManagedWorktreeSession?: (sessionId: string) => boolean;
  refreshSessionWorktreeStatus?: (sessionId: string) => Promise<GitStatus | null>;
  createSessionWorktree?: (
    sessionId: string,
    input?: CreateWorktreeRequest
  ) => Promise<WorktreeCreateResult>;
  removeSessionWorktree?: (
    sessionId: string,
    options?: { force?: boolean }
  ) => Promise<WorktreeRemoveResult>;
  workspaceDialogTarget?: WorkspaceBindingDialogTarget | null;
  openWorkspaceBinding?: (target?: WorkspaceBindingDialogTarget) => void;
  closeWorkspaceBinding?: () => void;
  setSessionModel: (sessionId: string, modelId: string) => void | Promise<void>;
  setSessionThinkingLevel?: (
    sessionId: string,
    level: ThinkingLevel | ''
  ) => void | Promise<void>;
  setSessionModelAndThinking?: (
    sessionId: string,
    modelId: string,
    level: ThinkingLevel
  ) => void | Promise<void>;
  inboxEvents?: InboxEvent[];
  inboxPausedBySession: Record<string, boolean>;
  toggleSessionPause: (sessionId: string) => void | Promise<void>;

  /* Dialogue & Live Run Control */
  messagesBySession: Record<string, Message[]>;
  activeMessages: Message[];
  initialLoading?: boolean;
  sessionLoading?: boolean;
  resyncing?: boolean;
  isRunActive: boolean;
  isRunPaused: boolean;
  runStateBySession: Record<string, 'idle' | 'running' | 'paused'>;
  queuedSteers: QueuedSteer[];
  cancelQueuedSteer: (steerId: string) => void | Promise<string | null>;
  flushQueuedSteerNow: (steerId: string) => void | Promise<void>;
  abortActiveRun: () => void | Promise<void>;
  resumeActiveRun: () => void;
  sendUserMessage: (
    content: string,
    mode?: 'send' | 'steer',
    options?: {
      thinkingLevel?: ThinkingLevel | '';
      attachments?: ImageAttachmentInput[];
      onResolvedSession?: (sessionId: string) => void;
      onError?: (error: unknown) => void;
    }
  ) => void | Promise<boolean>;
  contextActionBusy?: 'compact' | 'handoff' | 'fork' | null;
  compactSession?: (instructions?: string) => Promise<CompactSessionResponse | null>;
  handoffSession?: (options?: HandoffSessionInput) => Promise<Session | null>;
  forkSessionFromStep: (stepNumber: number) => Session | Promise<Session | null>;
  forkSessionAtMessage?: (message: Message) => Promise<Session | null>;

  /* Packs (Capability Toggles — Self-Contained) */
  packs: PackDefinition[];
  enabledPacks: Record<PackId, boolean>;
  togglePack: (packId: PackId, enabled?: boolean) => void;
  applyPackPreset: (
    preset: 'minimal_core' | 'developer_workbench'
  ) => void;

  /* Views & Layout (Visual Preferences — Independent of Pack lifecycle) */
  sidebarPrefs: SidebarViewPref[];
  setSidebarViewVisible: (viewId: string, visible: boolean) => void;
  moveSidebarView: (viewId: string, direction: 'left' | 'right') => void;
  rightSidebarCollapsed: boolean;
  setRightSidebarCollapsed: (collapsed: boolean) => void;
  activeSidebarTabId: string | null;
  setActiveSidebarTabId: (viewId: string | null) => void;

  /* Cross-Slot Navigation (e.g. Chat inline diff -> Files panel Action History Diff) */
  focusedDiffActionId: string | null;
  focusedFilePath: string | null;
  filesInspectRequest?: FilesInspectRequest | null;
  consumeFilesInspectRequest?: (nonce: number) => void;
  setFocusedDiffActionId?: (actionId: string | null) => void;
  inspectActionInFiles: (actionId: string, filePath?: string) => void;

  /* Main Stage Mode ('dialogue' vs Pack 'workspace' slot takeover) */
  activeStageMode: 'dialogue' | string;
  setActiveStageMode: (mode: 'dialogue' | string) => void;

  /* Runtime Backend Capabilities (GET /api/capabilities) */
  runtimeCapabilities: RuntimeCapabilities | null;
  runtimeConnected: boolean;

  /* Settings Modal & Feedback Toast */
  settingsOpen: boolean;
  settingsInitialTab: string;
  openSettings: (tabId?: string) => void;
  closeSettings: () => void;
  toastMessage: string | null;
  notify: (message: string) => void;
}

export const WorkbenchStateContext = createContext<WorkbenchStateContextValue | null>(null);

export function useWorkbench(): WorkbenchStateContextValue {
  const ctx = useContext(WorkbenchStateContext);
  if (!ctx) {
    throw new Error('useWorkbench() must be used inside WorkbenchStateContext.Provider');
  }
  return ctx;
}
