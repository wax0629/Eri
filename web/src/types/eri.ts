import { createContext, useContext, type ReactNode } from 'react';
import type { RuntimeCapabilities } from '../api/client';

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

export type WorkspaceBindingMode = 'bound_repo' | 'worktree_missing' | 'unbound_chat';

export type ActionState = 'pending' | 'running' | 'ACCEPTED' | 'BLOCKED' | 'UNKNOWN';

export interface ModelOption {
  id: string;
  label: string;
  provider: 'anthropic' | 'openai' | 'gemini';
  wireProtocol: 'Anthropic Messages' | 'OpenAI Responses' | 'Google Gemini';
  contextWindow: string;
}

/**
 * Cross-device Project entity (eri-sync compatible).
 * Decoupled from local filesystem directory bindings, which remain machine-local.
 */
export interface Project {
  id: string;
  name: string;
  description?: string;
  syncStatus: 'synced' | 'local_only' | 'syncing';
  originDevice: string;
  /** Machine-local directory binding hint (never synced across devices) */
  defaultLocalDir: string | null;
}

export interface Session {
  id: string;
  projectId: string;
  title: string;
  subtitle?: string;
  updatedAt: string;
  modelId: string;
  status: 'idle' | 'running' | 'paused' | 'attention_unknown';
  bindingMode: WorkspaceBindingMode;
  /** Local machine bound directory when bindingMode === 'bound_repo' */
  localDir: string | null;
  /** Dedicated git worktree path when isolated worktree binding is configured */
  worktreePath?: string | null;
  gitBranch?: string;
  workspaceTrusted: boolean;
  activeRunId: string;
  files?: FileNode[];
  gitChanges?: ActionDiff[];
  traceRuns?: RunTraceData[];
  contextManifests?: ContextManifestData[];
  parentSessionId?: string;
  forkedFromStep?: number;
}

export interface ActionDiff {
  actionId: string;
  filePath: string;
  language: string;
  operation: 'edit' | 'write';
  addedLines: number;
  removedLines: number;
  oldContent: string;
  newContent: string;
  unifiedPatch: string;
  timestamp: string;
  stepNumber: number;
  summary: string;
}

export interface ActionItem {
  id: string;
  toolName: string;
  category: 'read_only' | 'side_effect';
  state: ActionState;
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
  /** Populated for edit / write file mutations */
  diff?: ActionDiff;
  /** Optional Layer-3 observation-masked blob reference */
  blobRef?: string;
}

export interface Message {
  id: string;
  sessionId: string;
  role: 'user' | 'assistant';
  stepNumber: number;
  timestamp: string;
  modelLabel?: string;
  provider?: 'anthropic' | 'openai' | 'gemini';
  thinking?: {
    durationSec: number;
    content: string;
  };
  content: string;
  actions?: ActionItem[];
  metrics?: {
    latencyMs: number;
    ttftMs?: number;
    tokensIn: number;
    tokensOut: number;
    costUsd?: number | null;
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
  createdAt: string;
}

export interface WorkbenchStateContextValue {
  /* Theme */
  theme: ThemeMode;
  setTheme: (theme: ThemeMode) => void;
  toggleTheme: () => void;

  /* Projects, Sessions & Models */
  models: ModelOption[];
  projects: Project[];
  sessions: Session[];
  activeSessionId: string;
  activeSession: Session;
  selectSession: (sessionId: string) => void;
  setSessionBindingMode: (sessionId: string, mode: WorkspaceBindingMode) => void;
  setSessionModel: (sessionId: string, modelId: string) => void;
  inboxEvents?: InboxEvent[];
  inboxPausedBySession: Record<string, boolean>;
  toggleSessionPause: (sessionId: string) => void;

  /* Dialogue & Live Run Control */
  messagesBySession: Record<string, Message[]>;
  activeMessages: Message[];
  isRunActive: boolean;
  isRunPaused: boolean;
  runStateBySession: Record<string, 'idle' | 'running' | 'paused'>;
  queuedSteers: QueuedSteer[];
  cancelQueuedSteer: (steerId: string) => void;
  flushQueuedSteerNow: (steerId: string) => void;
  abortActiveRun: () => void;
  resumeActiveRun: () => void;
  sendUserMessage: (content: string, mode?: 'send' | 'steer') => void;
  resolveUnknownAction: (
    sessionId: string,
    actionId: string,
    resolution: 'verified_accepted' | 'discard_blocked'
  ) => void;
  forkSessionFromStep: (stepNumber: number) => Session;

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
