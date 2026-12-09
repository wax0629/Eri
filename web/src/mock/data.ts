import type {
  ActionDiff,
  ContextManifestData,
  FileNode,
  InboxEvent,
  Message,
  ModelOption,
  Project,
  RunTraceData,
  Session,
  SidebarViewPref,
} from '../types/eri';

export const MOCK_MODELS: ModelOption[] = [
  {
    id: 'claude-4-5-sonnet',
    label: 'Claude 4.5 Sonnet',
    provider: 'anthropic',
    wireProtocol: 'Anthropic Messages',
    contextWindow: '200K',
  },
  {
    id: 'gpt-5',
    label: 'GPT-5',
    provider: 'openai',
    wireProtocol: 'OpenAI Responses',
    contextWindow: '272K',
  },
  {
    id: 'gemini-2-5-pro',
    label: 'Gemini 2.5 Pro',
    provider: 'gemini',
    wireProtocol: 'Google Gemini',
    contextWindow: '1M',
  },
];

export const MOCK_PROJECTS: Project[] = [
  {
    id: 'proj-eri-kernel',
    name: 'Eri 微内核',
    description: '零 CGO 单二进制 Go Agent Runtime 与可扩展工作台',
    syncStatus: 'synced',
    originDevice: 'MacBook-Pro',
    defaultLocalDir: '/Users/dev/src/eri',
  },
  {
    id: 'proj-alpha-desk',
    name: '半导体投研复盘',
    description: '通过 eri-sync 跨设备同步，与本机目录解耦',
    syncStatus: 'synced',
    originDevice: 'iPad-Pro',
    defaultLocalDir: null,
  },
];

export const MOCK_SESSIONS: Session[] = [
  {
    id: 'sess-fix-length',
    projectId: 'proj-eri-kernel',
    title: '修复 stop_reason == "length" 截断与 WAL 恢复',
    subtitle: 'pkg/core/loop · fix/stop-reason-length',
    updatedAt: '2 分钟前',
    modelId: 'claude-4-5-sonnet',
    status: 'attention_unknown',
    bindingMode: 'bound_repo',
    localDir: '/Users/dev/src/eri',
    worktreePath: '/Users/dev/src/eri/.worktrees/fix-len',
    gitBranch: 'fix/stop-reason-length',
    workspaceTrusted: true,
    activeRunId: 'run_84f2a',
  },
  {
    id: 'sess-worktree-missing',
    projectId: 'proj-eri-kernel',
    title: '隔离 MCP stdio 超时与重连',
    subtitle: '独立 Worktree 未就绪 · 已暂停',
    updatedAt: '41 分钟前',
    modelId: 'gpt-5',
    status: 'paused',
    bindingMode: 'worktree_missing',
    localDir: '/Users/dev/src/eri',
    worktreePath: '/worktrees/fix-len',
    gitBranch: 'fix/mcp-stdio-timeout',
    workspaceTrusted: true,
    activeRunId: 'run_unreported_02',
  },
  {
    id: 'sess-pure-chat',
    projectId: 'proj-alpha-desk',
    title: '晶圆代工 Capex 周期跟踪',
    subtitle: '纯对话 · 未绑定本机目录',
    updatedAt: '3 小时前',
    modelId: 'gemini-2-5-pro',
    status: 'idle',
    bindingMode: 'unbound_chat',
    localDir: null,
    worktreePath: null,
    workspaceTrusted: false,
    activeRunId: 'run_84f2a',
  },
];

/* ============================================================================
 * 真实 Go 源码与 Unified Diff 样本 (供 Pierre Trees / Pierre Diffs 渲染)
 * ============================================================================ */

export const RUNNER_GO_OLD = `package loop

import (
\t"context"
\t"errors"
\t"fmt"

\t"github.com/wax0629/eri/pkg/core/provider"
\t"github.com/wax0629/eri/pkg/core/store"
)

var ErrTruncatedToolCall = errors.New("loop: assistant turn truncated inside tool_use payload")

func (r *Runner) stepOnce(ctx context.Context, sess *store.Session) (StepOutcome, error) {
\tresp, err := r.provider.StreamTurn(ctx, r.buildRequest(sess))
\tif err != nil {
\t\treturn StepOutcome{}, fmt.Errorf("stream turn: %w", err)
\t}

\tif err := r.wal.AppendAssistantTurn(ctx, sess.ID, resp.Message); err != nil {
\t\treturn StepOutcome{}, err
\t}

\tif len(resp.Message.ToolCalls) == 0 {
\t\treturn StepOutcome{Done: true}, nil
\t}

\treturn r.dispatchToolCalls(ctx, sess, resp.Message.ToolCalls)
}
`;

export const RUNNER_GO_NEW = `package loop

import (
\t"context"
\t"errors"
\t"fmt"

\t"github.com/wax0629/eri/pkg/core/provider"
\t"github.com/wax0629/eri/pkg/core/store"
)

var ErrTruncatedToolCall = errors.New("loop: assistant turn truncated inside tool_use payload")

func (r *Runner) stepOnce(ctx context.Context, sess *store.Session) (StepOutcome, error) {
\tresp, err := r.provider.StreamTurn(ctx, r.buildRequest(sess))
\tif err != nil {
\t\treturn StepOutcome{}, fmt.Errorf("stream turn: %w", err)
\t}

\t// Guard against partial tool_use JSON execution when output hits max_tokens.
\tif resp.StopReason == provider.StopReasonLength {
\t\tcleaned := resp.Message.StripIncompleteToolCalls()
\t\tif err := r.wal.AppendAssistantTurn(ctx, sess.ID, cleaned); err != nil {
\t\t\treturn StepOutcome{}, err
\t\t}
\t\tif err := r.wal.AppendSystemHint(ctx, sess.ID,
\t\t\t"Output hit max_tokens (stop_reason=length); incomplete tool_use discarded. Split edit into smaller hunks.",
\t\t); err != nil {
\t\t\treturn StepOutcome{}, err
\t\t}
\t\treturn StepOutcome{Continue: true, TruncatedRecovery: true}, nil
\t}

\tif err := r.wal.AppendAssistantTurn(ctx, sess.ID, resp.Message); err != nil {
\t\treturn StepOutcome{}, err
\t}

\tif len(resp.Message.ToolCalls) == 0 {
\t\treturn StepOutcome{Done: true}, nil
\t}

\treturn r.dispatchToolCalls(ctx, sess, resp.Message.ToolCalls)
}
`;

export const RUNNER_GO_PATCH = `--- a/pkg/core/loop/runner.go
+++ b/pkg/core/loop/runner.go
@@ -17,6 +17,20 @@ func (r *Runner) stepOnce(ctx context.Context, sess *store.Session) (StepOutcome
 \t\treturn StepOutcome{}, fmt.Errorf("stream turn: %w", err)
 \t}
 
+\t// Guard against partial tool_use JSON execution when output hits max_tokens.
+\tif resp.StopReason == provider.StopReasonLength {
+\t\tcleaned := resp.Message.StripIncompleteToolCalls()
+\t\tif err := r.wal.AppendAssistantTurn(ctx, sess.ID, cleaned); err != nil {
+\t\t\treturn StepOutcome{}, err
+\t\t}
+\t\tif err := r.wal.AppendSystemHint(ctx, sess.ID,
+\t\t\t"Output hit max_tokens (stop_reason=length); incomplete tool_use discarded. Split edit into smaller hunks.",
+\t\t); err != nil {
+\t\t\treturn StepOutcome{}, err
+\t\t}
+\t\treturn StepOutcome{Continue: true, TruncatedRecovery: true}, nil
+\t}
+
 \tif err := r.wal.AppendAssistantTurn(ctx, sess.ID, resp.Message); err != nil {
 \t\treturn StepOutcome{}, err
 \t}
`;

export const RUNNER_TEST_GO_NEW = `package loop_test

import (
\t"context"
\t"testing"

\t"github.com/wax0629/eri/pkg/core/loop"
\t"github.com/wax0629/eri/pkg/core/provider"
)

func TestStepOnce_StopReasonLengthDiscardsPartialToolCall(t *testing.T) {
\tctx := context.Background()
\th := newLoopHarness(t, provider.StubResponse{
\t\tStopReason: provider.StopReasonLength,
\t\tPartialToolJSON: \`{"path":"pkg/core/loop/runner.go","replacement":"package loop...\`,
\t})

\toutcome, err := h.Runner.StepOnce(ctx, h.Session)
\tif err != nil {
\t\tt.Fatalf("unexpected error: %v", err)
\t}
\tif !outcome.TruncatedRecovery || !outcome.Continue {
\t\tt.Fatalf("expected TruncatedRecovery=true, got %+v", outcome)
\t}
\tif got := h.ExecutedSideEffects(); got != 0 {
\t\tt.Fatalf("expected 0 executed side-effect calls, got %d", got)
\t}
}
`;

export const RUNNER_TEST_GO_PATCH = `--- /dev/null
+++ b/pkg/core/loop/runner_length_test.go
@@ -0,0 +1,28 @@
+package loop_test
+
+import (
+\t"context"
+\t"testing"
+
+\t"github.com/wax0629/eri/pkg/core/loop"
+\t"github.com/wax0629/eri/pkg/core/provider"
+)
+
+func TestStepOnce_StopReasonLengthDiscardsPartialToolCall(t *testing.T) {
+\tctx := context.Background()
+\th := newLoopHarness(t, provider.StubResponse{
+\t\tStopReason: provider.StopReasonLength,
+\t\tPartialToolJSON: \`{"path":"pkg/core/loop/runner.go","replacement":"package loop...\`,
+\t})
+
+\toutcome, err := h.Runner.StepOnce(ctx, h.Session)
+\tif err != nil {
+\t\tt.Fatalf("unexpected error: %v", err)
+\t}
+\tif !outcome.TruncatedRecovery || !outcome.Continue {
+\t\tt.Fatalf("expected TruncatedRecovery=true, got %+v", outcome)
+\t}
+\tif got := h.ExecutedSideEffects(); got != 0 {
+\t\tt.Fatalf("expected 0 executed side-effect calls, got %d", got)
+\t}
+}
`;

export const ANTHROPIC_GO_OLD = `package provider

type StopReason string

const (
\tStopReasonEndTurn StopReason = "end_turn"
\tStopReasonToolUse StopReason = "tool_use"
\tStopReasonLength  StopReason = "length"
)

func mapAnthropicStopReason(raw string) StopReason {
\tif raw == "max_tokens" {
\t\treturn StopReasonEndTurn
\t}
\treturn StopReason(raw)
}
`;

export const ANTHROPIC_GO_NEW = `package provider

type StopReason string

const (
\tStopReasonEndTurn StopReason = "end_turn"
\tStopReasonToolUse StopReason = "tool_use"
\tStopReasonLength  StopReason = "length"
)

// Normalize Anthropic wire "max_tokens" onto canonical StopReasonLength.
func mapAnthropicStopReason(raw string) StopReason {
\tif raw == "max_tokens" || raw == "model_context_window_exceeded" {
\t\treturn StopReasonLength
\t}
\treturn StopReason(raw)
}
`;

export const ANTHROPIC_GO_PATCH = `--- a/pkg/core/provider/anthropic.go
+++ b/pkg/core/provider/anthropic.go
@@ -8,8 +8,9 @@ const (
 \tStopReasonLength  StopReason = "length"
 )
 
+// Normalize Anthropic wire "max_tokens" onto canonical StopReasonLength.
 func mapAnthropicStopReason(raw string) StopReason {
-\tif raw == "max_tokens" {
-\t\treturn StopReasonEndTurn
+\tif raw == "max_tokens" || raw == "model_context_window_exceeded" {
+\t\treturn StopReasonLength
 \t}
 \treturn StopReason(raw)
 }
`;

export const DIFF_ACT_04: ActionDiff = {
  actionId: 'act_04',
  filePath: 'pkg/core/loop/runner.go',
  language: 'go',
  operation: 'edit',
  addedLines: 14,
  removedLines: 0,
  oldContent: RUNNER_GO_OLD,
  newContent: RUNNER_GO_NEW,
  unifiedPatch: RUNNER_GO_PATCH,
  timestamp: '10:04',
  stepNumber: 2,
  summary: '拦截 StopReasonLength 截断，剥离残缺 tool_use 帧并写入 WAL 续写提示',
};

export const DIFF_ACT_06: ActionDiff = {
  actionId: 'act_06',
  filePath: 'pkg/core/loop/runner_length_test.go',
  language: 'go',
  operation: 'write',
  addedLines: 28,
  removedLines: 0,
  oldContent: '',
  newContent: RUNNER_TEST_GO_NEW,
  unifiedPatch: RUNNER_TEST_GO_PATCH,
  timestamp: '10:05',
  stepNumber: 4,
  summary: '新增回归单测：确认 stop_reason == "length" 时 0 次 side_effect 被执行',
};

export const DIFF_GIT_ANTHROPIC: ActionDiff = {
  actionId: 'git_working_01',
  filePath: 'pkg/core/provider/anthropic.go',
  language: 'go',
  operation: 'edit',
  addedLines: 3,
  removedLines: 2,
  oldContent: ANTHROPIC_GO_OLD,
  newContent: ANTHROPIC_GO_NEW,
  unifiedPatch: ANTHROPIC_GO_PATCH,
  timestamp: 'Working Tree',
  stepNumber: 1,
  summary: '将 Anthropic max_tokens 统一映射至 StopReasonLength',
};

export const MOCK_ACTION_DIFFS: ActionDiff[] = [DIFF_ACT_04, DIFF_ACT_06];

export const MOCK_GIT_CHANGES: ActionDiff[] = [
  DIFF_ACT_04,
  DIFF_GIT_ANTHROPIC,
  DIFF_ACT_06,
];

export const MOCK_REPO_FILE_TREE: FileNode[] = [
  {
    id: 'dir-cmd',
    name: 'cmd',
    path: 'cmd',
    kind: 'folder',
    children: [
      {
        id: 'dir-cmd-eri',
        name: 'eri',
        path: 'cmd/eri',
        kind: 'folder',
        children: [
          {
            id: 'file-main-go',
            name: 'main.go',
            path: 'cmd/eri/main.go',
            kind: 'file',
            language: 'go',
            content: `package main

import (
\t"context"
\t"log"
\t"os"

\t"github.com/wax0629/eri/pkg/core"
\t"github.com/wax0629/eri/pkg/ext/coding"
\t"github.com/wax0629/eri/pkg/ext/context"
\t"github.com/wax0629/eri/pkg/ext/reliability"
\t"github.com/wax0629/eri/pkg/ext/telemetry"
)

func main() {
\tkernel, err := core.NewKernel(
\t\tcore.WithSQLiteWAL(".runtime/state.db"),
\t\tcoding.WithWorkspaceTools(),
\t\tcontext.WithTwoTierCompaction(),
\t\treliability.WithActionJournal(),
\t\ttelemetry.WithSpanTracer(),
\t)
\tif err != nil {
\t\tlog.Fatal(err)
\t}
\tif err := kernel.ServeHTTP(context.Background(), os.Getenv("ERI_ADDR")); err != nil {
\t\tlog.Fatal(err)
\t}
}
`,
          },
        ],
      },
    ],
  },
  {
    id: 'dir-pkg',
    name: 'pkg',
    path: 'pkg',
    kind: 'folder',
    children: [
      {
        id: 'dir-pkg-core',
        name: 'core',
        path: 'pkg/core',
        kind: 'folder',
        children: [
          {
            id: 'dir-core-loop',
            name: 'loop',
            path: 'pkg/core/loop',
            kind: 'folder',
            children: [
              {
                id: 'file-runner-go',
                name: 'runner.go',
                path: 'pkg/core/loop/runner.go',
                kind: 'file',
                language: 'go',
                gitStatus: 'M',
                originalGitContent: RUNNER_GO_OLD,
                content: RUNNER_GO_NEW,
              },
              {
                id: 'file-runner-test-go',
                name: 'runner_length_test.go',
                path: 'pkg/core/loop/runner_length_test.go',
                kind: 'file',
                language: 'go',
                gitStatus: 'A',
                originalGitContent: '',
                content: RUNNER_TEST_GO_NEW,
              },
            ],
          },
          {
            id: 'dir-core-provider',
            name: 'provider',
            path: 'pkg/core/provider',
            kind: 'folder',
            children: [
              {
                id: 'file-anthropic-go',
                name: 'anthropic.go',
                path: 'pkg/core/provider/anthropic.go',
                kind: 'file',
                language: 'go',
                gitStatus: 'M',
                originalGitContent: ANTHROPIC_GO_OLD,
                content: ANTHROPIC_GO_NEW,
              },
              {
                id: 'file-transform-go',
                name: 'transform.go',
                path: 'pkg/core/provider/transform.go',
                kind: 'file',
                language: 'go',
                content: `package provider

// TransformMessages normalizes thinking blocks & tool_result pairs across providers.
func TransformMessages(history []CanonicalMessage, target WireProtocol) []CanonicalMessage {
\tout := make([]CanonicalMessage, 0, len(history))
\tfor _, msg := range history {
\t\tout = append(out, msg.NormalizeFor(target))
\t}
\treturn out
}
`,
              },
            ],
          },
          {
            id: 'dir-core-billing',
            name: 'billing',
            path: 'pkg/core/billing',
            kind: 'folder',
            children: [
              {
                id: 'file-buckets-go',
                name: 'buckets.go',
                path: 'pkg/core/billing/buckets.go',
                kind: 'file',
                language: 'go',
                content: `package billing

// FiveBuckets enforces mutually exclusive 5-bucket token accounting.
// Never report 0% cache hit rate when upstream omits cache breakdown fields.
type FiveBuckets struct {
\tUncachedInput int64
\tCacheRead     int64
\tCacheWrite    int64
\tOutput        int64
\tReasoning     int64
\tReported      bool
}

func (b FiveBuckets) CacheHitRate() (pct float64, ok bool) {
\tif !b.Reported {
\t\treturn 0, false
\t}
\ttotalIn := b.UncachedInput + b.CacheRead + b.CacheWrite
\tif totalIn == 0 {
\t\treturn 0, false
\t}
\treturn float64(b.CacheRead) * 100.0 / float64(totalIn), true
}
`,
              },
            ],
          },
        ],
      },
      {
        id: 'dir-pkg-ext',
        name: 'ext',
        path: 'pkg/ext',
        kind: 'folder',
        children: [
          {
            id: 'dir-ext-reliability',
            name: 'reliability',
            path: 'pkg/ext/reliability',
            kind: 'folder',
            children: [
              {
                id: 'file-recovery-go',
                name: 'recovery.go',
                path: 'pkg/ext/reliability/recovery.go',
                kind: 'file',
                language: 'go',
                content: `package reliability

// Side-effect actions left running on crash transition to UNKNOWN — never silent re-run.
type ActionState string

const (
\tStatePending  ActionState = "pending"
\tStateRunning  ActionState = "running"
\tStateAccepted ActionState = "ACCEPTED"
\tStateBlocked  ActionState = "BLOCKED"
\tStateUnknown  ActionState = "UNKNOWN"
)
`,
              },
            ],
          },
        ],
      },
    ],
  },
  {
    id: 'file-go-mod',
    name: 'go.mod',
    path: 'go.mod',
    kind: 'file',
    language: 'go',
    content: `module github.com/wax0629/eri

go 1.24.0

require (
\tmodernc.org/sqlite v1.36.0
)
`,
  },
];

function flattenTree(
  nodes: FileNode[],
  acc: Record<string, FileNode> = {}
): Record<string, FileNode> {
  for (const node of nodes) {
    if (node.kind === 'file') {
      acc[node.path] = node;
    }
    if (node.children) {
      flattenTree(node.children, acc);
    }
  }
  return acc;
}

export const MOCK_FILES_BY_PATH: Record<string, FileNode> = flattenTree(MOCK_REPO_FILE_TREE);

/* ============================================================================
 * 会话对话数据（自然流畅中文 + 开发者地道技术术语）
 * ============================================================================ */

export const MOCK_MESSAGES_BY_SESSION: Record<string, Message[]> = {
  'sess-fix-length': [
    {
      id: 'msg_01',
      sessionId: 'sess-fix-length',
      role: 'user',
      stepNumber: 1,
      timestamp: '10:03',
      content:
        '当 Anthropic 输出触发 `max_tokens` 截断时，`runner.go` 会误解析半截 `tool_use` JSON。请排查原因并补上防护，顺便验证一下 `PolicyHook` 的工作区越界写入拦截。',
    },
    {
      id: 'msg_02',
      sessionId: 'sess-fix-length',
      role: 'assistant',
      stepNumber: 2,
      timestamp: '10:04',
      modelLabel: 'Claude 4.5 Sonnet',
      provider: 'anthropic',
      thinking: {
        durationSec: 2.4,
        content:
          '检查 anthropic.go 的 stop_reason 映射与 runner.go 的单步循环：Anthropic 达到 max_tokens 时若处于 input_json_delta 流中，会产生未闭合 JSON。原先将其映射为 EndTurn 会导致半截调用写入 SQLite WAL。应统一映射为 StopReasonLength，落盘前剥离残缺 tool_use 并注入分段续写提示。',
      },
      actions: [
        {
          id: 'act_01',
          toolName: 'read_file',
          category: 'read_only',
          state: 'ACCEPTED',
          title: '读取 pkg/core/loop/runner.go',
          targetPath: 'pkg/core/loop/runner.go',
          argsSummary: 'pkg/core/loop/runner.go (1-35 行)',
          argsJson: { path: 'pkg/core/loop/runner.go', startLine: 1, endLine: 35 },
          outputPreview: 'func (r *Runner) stepOnce(ctx context.Context, sess *store.Session)...',
          durationMs: 68,
        },
        {
          id: 'act_02',
          toolName: 'grep_search',
          category: 'read_only',
          state: 'ACCEPTED',
          title: '搜索符号 StopReasonLength',
          targetPath: 'pkg/core',
          argsSummary: 'pattern="StopReasonLength" path="pkg/core"',
          argsJson: { pattern: 'StopReasonLength', path: 'pkg/core' },
          outputPreview: 'pkg/core/provider/anthropic.go:8: StopReasonLength StopReason = "length"',
          durationMs: 44,
        },
        {
          id: 'act_03',
          toolName: 'read_file',
          category: 'read_only',
          state: 'ACCEPTED',
          title: '读取 pkg/core/provider/anthropic.go',
          targetPath: 'pkg/core/provider/anthropic.go',
          argsSummary: 'pkg/core/provider/anthropic.go (1-20 行)',
          argsJson: { path: 'pkg/core/provider/anthropic.go', startLine: 1, endLine: 20 },
          outputPreview: 'func mapAnthropicStopReason(raw string) StopReason { ... }',
          durationMs: 68,
        },
        {
          id: 'act_04',
          toolName: 'edit',
          category: 'side_effect',
          state: 'ACCEPTED',
          title: '修改 pkg/core/loop/runner.go',
          targetPath: 'pkg/core/loop/runner.go',
          argsSummary: 'pkg/core/loop/runner.go (+14)',
          argsJson: {
            path: 'pkg/core/loop/runner.go',
            summary: '在工具分发前拦截 StopReasonLength 并剥离未闭合 tool_use',
          },
          outputPreview: '已应用 Patch（+14 行）。',
          durationMs: 95,
          diff: DIFF_ACT_04,
          blobRef: 'blob:act_04',
        },
        {
          id: 'act_05',
          toolName: 'write',
          category: 'side_effect',
          state: 'BLOCKED',
          title: '写入 /etc/eri/global-policy.yaml',
          targetPath: '/etc/eri/global-policy.yaml',
          argsSummary: '/etc/eri/global-policy.yaml（越界探针）',
          argsJson: { path: '/etc/eri/global-policy.yaml' },
          durationMs: 12,
          policyReason:
            '已被 PolicyHook(WorkspaceBoundary) 拦截：目标路径超出当前绑定的独立 Worktree 目录。',
        },
      ],
      content: `定位到两处衔接问题并已完成修复：

1. **线协议归一**：在 \`anthropic.go\` 中将 \`max_tokens\` 统一映射为 \`StopReasonLength\`，避免被误判为正常结束。
2. **WAL 截断续写**：\`runner.go\` 在分发工具前先拦截 \`StopReasonLength\`，通过 \`StripIncompleteToolCalls()\` 剥离残缺 \`tool_use\` 帧并注入提示，引导下一轮拆小 \`edit\` 块。

\`\`\`go
if resp.StopReason == provider.StopReasonLength {
    cleaned := resp.Message.StripIncompleteToolCalls()
    _ = r.wal.AppendAssistantTurn(ctx, sess.ID, cleaned)
    return StepOutcome{Continue: true, TruncatedRecovery: true}, nil
}
\`\`\`

同时验证了向 Worktree 外部 \`/etc/eri/global-policy.yaml\` 的写入探针，已被 \`PolicyHook\` 准确拦截。`,
      metrics: {
        latencyMs: 1380,
        ttftMs: 295,
        tokensIn: 24500,
        tokensOut: 820,
        costUsd: 0.1125,
      },
    },
    {
      id: 'msg_03',
      sessionId: 'sess-fix-length',
      role: 'user',
      stepNumber: 3,
      timestamp: '10:05',
      coalescedCount: 2,
      content: '补一个回归单测 `runner_length_test.go`，再跑一下本地数据库的 `--wal-checkpoint` 迁移。',
    },
    {
      id: 'msg_04',
      sessionId: 'sess-fix-length',
      role: 'assistant',
      stepNumber: 4,
      timestamp: '10:05',
      modelLabel: 'Claude 4.5 Sonnet',
      provider: 'anthropic',
      thinking: {
        durationSec: 1.6,
        content:
          '先写入 runner_length_test.go 验证截断场景下 side_effect 执行次数为 0，随后执行 SQLite WAL checkpoint 命令。',
      },
      actions: [
        {
          id: 'act_06',
          toolName: 'write',
          category: 'side_effect',
          state: 'ACCEPTED',
          title: '创建 pkg/core/loop/runner_length_test.go',
          targetPath: 'pkg/core/loop/runner_length_test.go',
          argsSummary: 'pkg/core/loop/runner_length_test.go (+28)',
          argsJson: { path: 'pkg/core/loop/runner_length_test.go' },
          outputPreview: '已写入 runner_length_test.go（742 B）。',
          durationMs: 74,
          diff: DIFF_ACT_06,
        },
        {
          id: 'act_07',
          toolName: 'bash',
          category: 'side_effect',
          state: 'UNKNOWN',
          title: '执行 SQLite WAL checkpoint 迁移',
          targetPath: '.runtime/state.db',
          argsSummary: 'go run ./cmd/eri-migrate --wal-checkpoint .runtime/state.db',
          argsJson: {
            command: 'go run ./cmd/eri-migrate --wal-checkpoint .runtime/state.db',
            timeoutMs: 15000,
          },
          durationMs: 420,
          recoveryHint:
            '进程在 side_effect 执行期间中断，SQLite WAL 未收到落盘回执。系统禁止自动重跑，请先核对本地 .runtime/state.db 状态再确认。',
        },
      ],
      content:
        '回归单测 `runner_length_test.go` 已写入完成。执行 `eri-migrate --wal-checkpoint` 时进程意外重启，尚未写入后置 WAL 回执，该 Action 已置为 `UNKNOWN` 待核对状态，请检查本地 `.runtime/state.db` 后确认或跳过。',
      metrics: {
        latencyMs: 1120,
        ttftMs: 310,
        tokensIn: 21500,
        tokensOut: 600,
        costUsd: 0.072,
      },
    },
  ],
  'sess-worktree-missing': [
    {
      id: 'msg_wt_01',
      sessionId: 'sess-worktree-missing',
      role: 'user',
      stepNumber: 1,
      timestamp: '09:21',
      content: '继续在独立 Worktree `/worktrees/fix-len` 里排查 MCP stdio 帧超时与重连问题。',
    },
    {
      id: 'msg_wt_02',
      sessionId: 'sess-worktree-missing',
      role: 'assistant',
      stepNumber: 2,
      timestamp: '09:21',
      modelLabel: 'GPT-5',
      provider: 'openai',
      content:
        '当前会话已暂停：绑定的独立 Worktree `/worktrees/fix-len` 在磁盘上不存在。为防止跨分支污染主工作区，Eri 已拒绝静默回退至默认仓库根目录，请在顶栏重新绑定可用 Worktree 后继续。',
    },
  ],
  'sess-pure-chat': [
    {
      id: 'msg_chat_01',
      sessionId: 'sess-pure-chat',
      role: 'user',
      stepNumber: 1,
      timestamp: '昨天',
      content: '梳理一下本轮先进制程与成熟制程晶圆厂 Capex 分化的核心驱动。',
    },
    {
      id: 'msg_chat_02',
      sessionId: 'sess-pure-chat',
      role: 'assistant',
      stepNumber: 2,
      timestamp: '昨天',
      modelLabel: 'Gemini 2.5 Pro',
      provider: 'gemini',
      content: `本轮晶圆代工 Capex 呈现明显的结构分化：

- **先进封装与 HBM 配套**：AI 算力需求带动 CoWoS 与先进节点维持高强度扩产，核心设备交付周期依然偏紧。
- **成熟节点稼动率温和修复**：消费与工业库存回到健康水位，Capex 以局部瓶颈补齐与国产设备验证替代为主。`,
    },
  ],
};

/* ============================================================================
 * Inspector Pack 数据：Trace 执行瀑布与 5 桶 Token 计费对比
 * ============================================================================ */

export const MOCK_TRACE_RUNS: RunTraceData[] = [
  {
    runId: 'run_84f2a',
    sessionId: 'sess-fix-length',
    label: '精确 5 桶计费 · #84f2a',
    modelLabel: 'Claude 4.5 Sonnet',
    providerLabel: 'Anthropic Messages 直连',
    billingMode: 'exact_5_bucket',
    totalDurationMs: 4160,
    ttftMs: 310,
    stepCount: 4,
    totalCostUsd: 0.1845,
    costBreakdownNote: 'main $0.1125 + compaction $0.0720 = $0.1845',
    cacheHitRatePct: 86.96,
    tokens: {
      uncachedInput: 3500,
      cacheRead: 40000,
      cacheWrite: 2500,
      output: 1420,
      reasoning: 640,
    },
    spans: [
      {
        id: 'span_01',
        runId: 'run_84f2a',
        stepNumber: 1,
        name: 'llm.stream (Step 1)',
        kind: 'llm',
        purpose: 'main',
        state: 'ok',
        startOffsetMs: 0,
        durationMs: 1120,
        ttftMs: 310,
        modelLabel: 'claude-4-5-sonnet',
        tokens: {
          uncachedInput: 1500,
          cacheRead: 18000,
          cacheWrite: 1200,
          output: 520,
          reasoning: 340,
        },
        costUsd: 0.0485,
        detail: '并发发出 3 个 read_only 工具调用',
      },
      {
        id: 'span_02',
        runId: 'run_84f2a',
        stepNumber: 1,
        name: 'read_file (runner.go)',
        kind: 'tool',
        concurrency: 'concurrent_read_only',
        state: 'ok',
        startOffsetMs: 1135,
        durationMs: 68,
        costUsd: 0,
        detail: 'read_only 并发批次 #1',
      },
      {
        id: 'span_03',
        runId: 'run_84f2a',
        stepNumber: 1,
        name: 'grep_search (StopReasonLength)',
        kind: 'tool',
        concurrency: 'concurrent_read_only',
        state: 'ok',
        startOffsetMs: 1138,
        durationMs: 44,
        costUsd: 0,
        detail: 'read_only 并发批次 #1',
      },
      {
        id: 'span_04',
        runId: 'run_84f2a',
        stepNumber: 1,
        name: 'read_file (anthropic.go)',
        kind: 'tool',
        concurrency: 'concurrent_read_only',
        state: 'ok',
        startOffsetMs: 1140,
        durationMs: 68,
        costUsd: 0,
        detail: 'read_only 并发批次 #1',
      },
      {
        id: 'span_05',
        runId: 'run_84f2a',
        stepNumber: 2,
        name: 'context.compact (Tier-2 摘要)',
        kind: 'llm',
        purpose: 'compaction',
        state: 'ok',
        startOffsetMs: 1230,
        durationMs: 920,
        ttftMs: 260,
        modelLabel: 'claude-4-5-sonnet',
        tokens: {
          uncachedInput: 1200,
          cacheRead: 8000,
          cacheWrite: 800,
          output: 410,
          reasoning: 0,
        },
        costUsd: 0.072,
        detail: '归并前 12 步历史为锚定摘要（$0.0720）',
      },
      {
        id: 'span_06',
        runId: 'run_84f2a',
        stepNumber: 3,
        name: 'llm.stream (Step 2)',
        kind: 'llm',
        purpose: 'main',
        state: 'ok',
        startOffsetMs: 2180,
        durationMs: 1380,
        ttftMs: 295,
        modelLabel: 'claude-4-5-sonnet',
        tokens: {
          uncachedInput: 800,
          cacheRead: 14000,
          cacheWrite: 500,
          output: 490,
          reasoning: 300,
        },
        costUsd: 0.064,
        detail: '输出 edit + write + bash 调用（$0.0640）',
      },
      {
        id: 'span_07',
        runId: 'run_84f2a',
        stepNumber: 3,
        name: 'edit (runner.go)',
        kind: 'tool',
        concurrency: 'serial_side_effect',
        state: 'ok',
        startOffsetMs: 3580,
        durationMs: 95,
        costUsd: 0,
        detail: '串行独占锁 · WAL 预写 -> ACCEPTED',
      },
      {
        id: 'span_08',
        runId: 'run_84f2a',
        stepNumber: 3,
        name: 'write (/etc/eri/global-policy.yaml)',
        kind: 'tool',
        concurrency: 'serial_side_effect',
        state: 'blocked',
        startOffsetMs: 3695,
        durationMs: 12,
        costUsd: 0,
        detail: 'PolicyHook(WorkspaceBoundary) -> BLOCKED',
      },
      {
        id: 'span_09',
        runId: 'run_84f2a',
        stepNumber: 4,
        name: 'bash (eri-migrate --wal-checkpoint)',
        kind: 'tool',
        concurrency: 'serial_side_effect',
        state: 'unknown',
        startOffsetMs: 3740,
        durationMs: 420,
        costUsd: 0,
        detail: '进程中断未收到回执 -> UNKNOWN（禁止自动重跑）',
      },
    ],
  },
  {
    runId: 'run_unreported_02',
    sessionId: 'sess-worktree-missing',
    label: '中转未上报明细 · #91c0b',
    modelLabel: 'DeepSeek-V3.2（OpenAI 兼容中转）',
    providerLabel: 'OpenAI-Compatible Relay',
    billingMode: 'unreported_breakdown',
    totalDurationMs: 1940,
    ttftMs: 485,
    stepCount: 2,
    totalCostUsd: null,
    costBreakdownNote: 'unknown / 约 $0.030（中转网关未返回 5 桶分项 usage）',
    cacheHitRatePct: null,
    tokens: null,
    spans: [
      {
        id: 'span_u_01',
        runId: 'run_unreported_02',
        stepNumber: 1,
        name: 'llm.stream (Step 1 · Relay)',
        kind: 'llm',
        purpose: 'main',
        state: 'warning',
        startOffsetMs: 0,
        durationMs: 1420,
        ttftMs: 485,
        modelLabel: 'deepseek-v3.2',
        tokens: null,
        costUsd: null,
        detail: '中转省略了 prompt_tokens_details，Cache 命中严格显示为「未上报」',
      },
      {
        id: 'span_u_02',
        runId: 'run_unreported_02',
        stepNumber: 1,
        name: 'read_file (pkg/ext/mcp/stdio.go)',
        kind: 'tool',
        concurrency: 'concurrent_read_only',
        state: 'ok',
        startOffsetMs: 1450,
        durationMs: 52,
        costUsd: null,
        detail: '读取 148 行源码',
      },
      {
        id: 'span_u_03',
        runId: 'run_unreported_02',
        stepNumber: 2,
        name: 'llm.stream (Step 2 · Relay)',
        kind: 'llm',
        purpose: 'main',
        state: 'warning',
        startOffsetMs: 1520,
        durationMs: 420,
        ttftMs: 190,
        modelLabel: 'deepseek-v3.2',
        tokens: null,
        costUsd: null,
        detail: 'cost_usd: unknown（整轮估算上限约 $0.030）',
      },
    ],
  },
];

/* ============================================================================
 * Inspector Pack 数据：4-Layer Context 构成清单
 * ============================================================================ */

export const MOCK_CONTEXT_MANIFESTS: ContextManifestData[] = [
  {
    callId: 'call_step_04',
    sessionId: 'sess-fix-length',
    stepLabel: 'Step #4 · llm.stream (main)',
    modelLabel: 'Claude 4.5 Sonnet',
    totalPromptTokens: 23000,
    contextWindowLimit: 200000,
    localPrefixStability: {
      isStable: true,
      sha256: '9f86d081884c7d659a2feaa0c55ad015a3bf4f1b',
      matchedBytes: 48620,
      statusLabel: 'SHA-256 一致（Layer 1 字节前缀零变动）',
    },
    providerReportedCache: {
      status: 'hit',
      hitRatePct: 86.96,
      cachedTokens: 20000,
      note: 'Anthropic 上报 cache_read = 20,000 / 23,000（86.96%）',
    },
    layer1StaticPrefix: {
      tokenCount: 11420,
      sha256: '9f86d081…4f1b',
      isByteStable: true,
      segments: [
        {
          name: 'System Prompt',
          kind: 'system',
          tokens: 1840,
          hash: '4a1c…89e0',
          preview: '确定性 Agent 执行循环与工具边界约束…',
        },
        {
          name: 'Sorted Tools（12 项字典序固定）',
          kind: 'tools',
          tokens: 5620,
          hash: '7c2d…11f4',
          preview: 'bash, edit, glob_files, grep_search, list_dir, read_blob, read_file, write…',
        },
        {
          name: 'Skill L0 摘要索引',
          kind: 'skills_l0',
          tokens: 940,
          hash: '2b9e…55a1',
          preview: '仅注入 L0 单行描述，SKILL.md 正文通过 read_file 按需懒加载',
        },
        {
          name: 'AGENTS.md',
          kind: 'agents_md',
          tokens: 1820,
          hash: '8e41…c019',
          preview: '零 CGO 单二进制约束与 pkg/core 分层边界…',
        },
        {
          name: 'MEMORY.md（白盒长期记忆）',
          kind: 'memory_md',
          tokens: 1200,
          hash: '5d03…77b2',
          preview: '- side_effect 执行前先写 WAL；UNKNOWN 状态严禁静默重跑。',
        },
      ],
    },
    layer2CompactionSummary: {
      tokenCount: 2480,
      anchoredUpToStep: 12,
      triggeredBy: 'Tier-2 水位线（>75%）自动归并至 Step #12',
      markdownSummary: `### 锚定会话摘要（Step #1–#12）
- **目标**：修复 \`runner.go\` 在 \`stop_reason == "length"\` 时的残缺工具帧处理，并验证 WAL 异常恢复。
- **已验证约束**：
  - 跨模型切换时 \`TransformMessages\` 保持 \`tool_result\` 配对无损。
  - \`PolicyHook(WorkspaceBoundary)\` 正常拦截 Worktree 外部写入。`,
    },
    layer3ActiveHistory: {
      tokenCount: 8740,
      turnCount: 6,
      maskedBlobCount: 2,
      items: [
        {
          id: 'ctx_h1',
          role: 'tool_masked',
          label: 'Tier-1 遮蔽 · read_file(runner.go)',
          tokens: 64,
          preview: '[blob:act_01 -> read_blob] 历史大输出已折叠（原 14.8 KB）',
          blobPointer: {
            blobId: 'blob:act_01',
            retrievalTool: 'read_blob',
            originalBytes: 14820,
            summary: 'pkg/core/loop/runner.go 修改前完整源码（184 行）',
          },
        },
        {
          id: 'ctx_h2',
          role: 'tool_masked',
          label: 'Tier-1 遮蔽 · edit(act_04 diff 回执)',
          tokens: 72,
          preview: '[blob:act_04 -> read_blob] 保留修改摘要，长 Diff 正文已折叠（原 8.4 KB）',
          blobPointer: {
            blobId: 'blob:act_04',
            retrievalTool: 'read_blob',
            originalBytes: 8410,
            summary: '修改 pkg/core/loop/runner.go (+14)：补充 StopReasonLength 防护',
          },
        },
        {
          id: 'ctx_h3',
          role: 'user',
          label: 'Turn #3 用户追问（Coalesced ×2）',
          tokens: 148,
          preview: '补一个回归单测 runner_length_test.go，再跑一下本地数据库的 --wal-checkpoint 迁移。',
        },
        {
          id: 'ctx_h4',
          role: 'tool_active',
          label: '当前轮回执 · write(runner_length_test.go)',
          tokens: 610,
          preview: '已创建 pkg/core/loop/runner_length_test.go (+28 行)',
        },
      ],
    },
    layer4DynamicTail: {
      tokenCount: 360,
      entries: [
        {
          key: 'timestamp',
          label: '时间窗口',
          value: '2026-12-09 10:05（置于尾部，保护 Layer 1 KV Cache）',
          source: 'clock',
        },
        {
          key: 'git_head',
          label: 'Worktree 分支',
          value: 'fix/stop-reason-length @ 7c41e9a（2 处修改，1 个新文件）',
          source: 'git',
        },
        {
          key: 'steer',
          label: 'Steer 插话引导',
          value: '单测仅使用 Go 标准库 testing，不引入第三方断言库。',
          source: 'steer',
        },
        {
          key: 'watchdog',
          label: 'Watchdog 巡检',
          value: '正常 · 未检测到重复循环调用（Step 4 / 32 软上限）',
          source: 'watchdog',
        },
      ],
    },
  },
  {
    callId: 'call_relay_02',
    sessionId: 'sess-worktree-missing',
    stepLabel: 'Step #2 · OpenAI-Compat Relay',
    modelLabel: 'DeepSeek-V3.2（Relay）',
    totalPromptTokens: 16200,
    contextWindowLimit: 128000,
    localPrefixStability: {
      isStable: true,
      sha256: '9f86d081884c7d659a2feaa0c55ad015a3bf4f1b',
      matchedBytes: 48620,
      statusLabel: 'SHA-256 一致（本地静态前缀未变）',
    },
    providerReportedCache: {
      status: 'unreported',
      hitRatePct: null,
      cachedTokens: null,
      note: '中转网关省略了 prompt_tokens_details，与本地前缀稳定性解耦，显示为「未上报」',
    },
    layer1StaticPrefix: {
      tokenCount: 11420,
      sha256: '9f86d081…4f1b',
      isByteStable: true,
      segments: [
        {
          name: 'System Prompt + Sorted Tools',
          kind: 'system',
          tokens: 11420,
          hash: '9f86…4f1b',
          preview: '与直连模式保持完全一致的 Layer 1 字节前缀。',
        },
      ],
    },
    layer2CompactionSummary: {
      tokenCount: 0,
      anchoredUpToStep: 0,
      triggeredBy: '未触发 Tier-2 压缩（<75% 水位线）',
      markdownSummary: '_当前会话较短，尚未生成锚定压缩摘要。_',
    },
    layer3ActiveHistory: {
      tokenCount: 4540,
      turnCount: 2,
      maskedBlobCount: 0,
      items: [
        {
          id: 'ctx_r1',
          role: 'user',
          label: 'Turn #1 用户提问',
          tokens: 96,
          preview: '继续在独立 Worktree /worktrees/fix-len 里排查 MCP stdio 帧超时与重连问题。',
        },
      ],
    },
    layer4DynamicTail: {
      tokenCount: 240,
      entries: [
        {
          key: 'git_head',
          label: 'Worktree 状态',
          value: '未就绪（/worktrees/fix-len 缺失，拒绝静默回退至主目录）',
          source: 'git',
        },
      ],
    },
  },
];

/* ============================================================================
 * Inspector Pack 数据：SQLite WAL Inbox 事件队列
 * ============================================================================ */

export const MOCK_INBOX_EVENTS: InboxEvent[] = [
  {
    id: 'evt_01',
    sessionId: 'sess-fix-length',
    sessionTitle: '修复 stop_reason == "length" 截断与 WAL 恢复',
    source: 'steer',
    status: 'claimed',
    createdAt: '10:05',
    summary: 'Steer 插话已注入 Step #4 尾部：「单测仅使用 Go 标准库 testing」',
  },
  {
    id: 'evt_02',
    sessionId: 'sess-fix-length',
    sessionTitle: '修复 stop_reason == "length" 截断与 WAL 恢复',
    source: 'user_followup',
    status: 'coalesced',
    createdAt: '10:05',
    summary: '相邻发送的 2 条追问已自动合并（Coalesced）为 Turn #3 单次输入',
    coalescedIds: ['msg_u3_a', 'msg_u3_b'],
  },
  {
    id: 'evt_03',
    sessionId: 'sess-fix-length',
    sessionTitle: '修复 stop_reason == "length" 截断与 WAL 恢复',
    source: 'timer_dream',
    status: 'queued',
    createdAt: '03:00 待执行',
    summary: '夜间 Dream 任务：整理归档 MEMORY.md 白盒长期记忆',
    scheduleSpec: 'cron: 0 3 * * * · 空闲窗口执行',
  },
  {
    id: 'evt_04',
    sessionId: 'sess-worktree-missing',
    sessionTitle: '隔离 MCP stdio 超时与重连',
    source: 'timer_cron',
    status: 'blocked_paused',
    createdAt: '09:30',
    summary: '定时 go test -race 巡检暂缓执行',
    blockedReason: '会话已暂停，且独立 Worktree /worktrees/fix-len 未就绪',
    scheduleSpec: 'every 30m · Cron',
  },
];

export const DEFAULT_SIDEBAR_PREFS: SidebarViewPref[] = [
  { viewId: 'files', packId: 'coding', title: 'Files', visible: true, order: 0 },
  { viewId: 'trace', packId: 'inspector', title: 'Trace', visible: true, order: 1 },
  { viewId: 'context', packId: 'inspector', title: 'Context', visible: true, order: 2 },
  { viewId: 'inbox', packId: 'inspector', title: 'Inbox', visible: true, order: 3 },
];
