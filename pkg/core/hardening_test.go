package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/core/tool"
)

const (
	envCrashProbeRole    = "ERI_TEST_HARDENING_PROBE"
	envCrashProbeHome    = "ERI_TEST_HARDENING_HOME"
	envCrashProbeMarker  = "ERI_TEST_HARDENING_MARKER"
	envCrashProbeReceipt = "ERI_TEST_HARDENING_RECEIPT"
)

type probeTool struct {
	name       string
	sideEffect tool.SideEffect
	execFn     func(context.Context, tool.Call) (tool.Result, error)
}

func (p probeTool) Name() string                { return p.name }
func (p probeTool) Description() string         { return p.name }
func (p probeTool) Schema() json.RawMessage     { return json.RawMessage(`{"type":"object"}`) }
func (p probeTool) SideEffect() tool.SideEffect { return p.sideEffect }
func (p probeTool) Execute(ctx context.Context, call tool.Call) (tool.Result, error) {
	return p.execFn(ctx, call)
}

// TestHardeningProbeSubprocessHelper is executed only as a controlled child process by Probes 1 and 3.
func TestHardeningProbeSubprocessHelper(t *testing.T) {
	role := os.Getenv(envCrashProbeRole)
	if role == "" {
		return
	}
	homeDir := os.Getenv(envCrashProbeHome)
	markerPath := os.Getenv(envCrashProbeMarker)

	switch role {
	case "crash_mid_step":
		receipt := os.Getenv(envCrashProbeReceipt)
		payloadA := strings.Repeat("A", 2048) + "|RECEIPT:" + receipt
		ctx := context.Background()

		st, err := store.Open(filepath.Join(homeDir, "state.db"))
		if err != nil {
			t.Fatalf("child store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		sess, err := st.CreateSession(ctx, store.Session{Title: "crash"})
		if err != nil {
			t.Fatalf("child CreateSession: %v", err)
		}
		run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
		if err != nil {
			t.Fatalf("child CreateRun: %v", err)
		}
		reg := tool.NewRegistry()
		if err := reg.Register(
			probeTool{
				name:       "write_a",
				sideEffect: tool.SideEffectMutating,
				execFn: func(context.Context, tool.Call) (tool.Result, error) {
					return tool.Result{Output: payloadA, Metadata: map[string]string{"source": "child"}}, nil
				},
			},
			probeTool{
				name:       "write_b",
				sideEffect: tool.SideEffectMutating,
				execFn: func(context.Context, tool.Call) (tool.Result, error) {
					if err := os.WriteFile(markerPath, []byte("b_running"), 0o600); err != nil {
						return tool.Result{}, err
					}
					time.Sleep(30 * time.Second)
					return tool.Result{Output: "unreachable"}, nil
				},
			},
		); err != nil {
			t.Fatalf("child reg.Register: %v", err)
		}

		exec, err := core.NewActionExecutor(core.ActionExecutorConfig{Store: st, Tools: reg})
		if err != nil {
			t.Fatalf("child NewActionExecutor: %v", err)
		}
		toolUses := []model.ContentBlock{
			testkit.ToolUseBlock("call_a", "write_a", `{}`),
			testkit.ToolUseBlock("call_b", "write_b", `{}`),
		}
		prepared, err := exec.PrepareStepActions(ctx, run, 1, toolUses)
		if err != nil {
			t.Fatalf("child PrepareStepActions: %v", err)
		}
		_, committed, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
			Message: store.StoredMessage{
				Role: model.RoleAssistant, StopReason: model.StopReasonToolUse, Content: toolUses,
			},
			Actions: prepared,
		})
		if err != nil {
			t.Fatalf("child CommitAssistantStepActions: %v", err)
		}
		_, _ = exec.ExecuteStepActions(ctx, run, committed)

	case "hold_scheduler_lock":
		lock, err := core.AcquireSchedulerLock(homeDir)
		if err != nil {
			t.Fatalf("child AcquireSchedulerLock: %v", err)
		}
		defer func() { _ = lock.Release() }()
		if err := os.WriteFile(markerPath, []byte("locked"), 0o600); err != nil {
			t.Fatalf("child write marker: %v", err)
		}
		time.Sleep(30 * time.Second)
	}
}

func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for marker file %s", path)
}

func TestProbe1MidStepKillRecoversFullReceiptAndBlocksIncompleteFork(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	markerPath := filepath.Join(homeDir, "b.marker")
	const receipt = "REC-TAIL-987654321"

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestHardeningProbeSubprocessHelper$")
	cmd.Env = append(os.Environ(),
		envCrashProbeRole+"=crash_mid_step",
		envCrashProbeHome+"="+homeDir,
		envCrashProbeMarker+"="+markerPath,
		envCrashProbeReceipt+"="+receipt,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start crash probe subprocess: %v", err)
	}
	waitForFile(t, markerPath, 10*time.Second)

	// Hard-kill the subprocess while Action B is running and after Action A committed ACCEPTED.
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill subprocess: %v", err)
	}
	_ = cmd.Wait()

	// Reopen real SQLite and verify A's full 2KB+ output (including tail receipt) is recoverable
	// and B remains in running state, while ForkSession rejects the incomplete step.
	rt, err := core.New(core.WithHome(homeDir))
	if err != nil {
		t.Fatalf("reopen Runtime: %v", err)
	}
	defer func() { _ = rt.Close() }()

	ctx := context.Background()
	sessions, err := rt.Store().ListSessions(ctx, store.ListSessionsFilter{})
	if err != nil || len(sessions) != 1 {
		t.Fatalf("ListSessions = (%d, %v), want 1", len(sessions), err)
	}
	runs, err := rt.Store().ListRuns(ctx, sessions[0].ID)
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListRuns = (%d, %v), want 1", len(runs), err)
	}
	acts, err := rt.Store().ListActionsByRun(ctx, runs[0].ID)
	if err != nil || len(acts) != 2 {
		t.Fatalf("ListActionsByRun = (%d, %v), want 2", len(acts), err)
	}
	if acts[0].State != store.ActionStateAccepted || acts[1].State != store.ActionStateRunning {
		t.Fatalf("states = (%s, %s), want (ACCEPTED, running)", acts[0].State, acts[1].State)
	}

	blobsDir := filepath.Join(homeDir, "blobs")
	rebuiltA, err := core.RebuildToolResultBlock(acts[0], blobsDir)
	if err != nil {
		t.Fatalf("RebuildToolResultBlock(A): %v", err)
	}
	if !strings.HasSuffix(rebuiltA.ToolOutput, "|RECEIPT:"+receipt) || len(rebuiltA.ToolOutput) < 2048 {
		t.Fatalf("rebuilt A output lost tail receipt (len=%d)", len(rebuiltA.ToolOutput))
	}
	if _, err := core.RebuildToolResultBlock(acts[1], blobsDir); !errors.Is(err, core.ErrInvalidActionInput) {
		t.Fatalf("RebuildToolResultBlock(running B) = %v, want ErrInvalidActionInput", err)
	}

	if _, err := rt.ForkSession(ctx, core.ForkRequest{SourceSessionID: sessions[0].ID, RunID: runs[0].ID, StepNo: 1}); !errors.Is(err, store.ErrIncompleteStep) {
		t.Fatalf("ForkSession on crashed incomplete step = %v, want ErrIncompleteStep", err)
	}
}

func TestActionExecutorExternalizesOversizedOutputToBlobAndRebuilds(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	st, err := store.Open(filepath.Join(homeDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	sess, err := st.CreateSession(ctx, store.Session{Title: "blob-test"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}

	const tail = "BLOB-TAIL-TOKEN-42"
	largeOutput := strings.Repeat("Z", core.DefaultInlineActionResultBytes+2048) + tail
	reg := tool.NewRegistry()
	if err := reg.Register(probeTool{
		name:       "big_read",
		sideEffect: tool.SideEffectReadOnly,
		execFn: func(context.Context, tool.Call) (tool.Result, error) {
			return tool.Result{Output: largeOutput}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}

	exec, err := core.NewActionExecutor(core.ActionExecutorConfig{Store: st, Tools: reg})
	if err != nil {
		t.Fatal(err)
	}
	toolUses := []model.ContentBlock{testkit.ToolUseBlock("call_big", "big_read", `{}`)}
	prepared, err := exec.PrepareStepActions(ctx, run, 1, toolUses)
	if err != nil {
		t.Fatal(err)
	}
	_, committed, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
		Message: store.StoredMessage{Role: model.RoleAssistant, StopReason: model.StopReasonToolUse, Content: toolUses},
		Actions: prepared,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.ExecuteStepActions(ctx, run, committed); err != nil {
		t.Fatal(err)
	}

	persisted, err := st.GetAction(ctx, committed[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.BlobPath == "" || persisted.ResultContent != "" {
		t.Fatalf("oversized action should externalize to blob_path and keep result_content empty: blob=%q inlineLen=%d", persisted.BlobPath, len(persisted.ResultContent))
	}
	blobsDir := filepath.Join(homeDir, "blobs")
	rebuilt, err := core.RebuildToolResultBlock(persisted, blobsDir)
	if err != nil {
		t.Fatalf("RebuildToolResultBlock(blob): %v", err)
	}
	if rebuilt.ToolOutput != largeOutput {
		t.Fatalf("rebuilt blob length=%d suffix=%q, want len=%d", len(rebuilt.ToolOutput), rebuilt.ToolOutput[max(0, len(rebuilt.ToolOutput)-24):], len(largeOutput))
	}

	// Path traversal guard on corrupted blob_path.
	bad := persisted
	bad.BlobPath = "../state.db"
	if _, err := core.RebuildToolResultBlock(bad, blobsDir); !errors.Is(err, core.ErrInvalidActionInput) {
		t.Fatalf("RebuildToolResultBlock(traversal) = %v, want ErrInvalidActionInput", err)
	}
}

func TestProbe3CrossProcessSchedulerLockAndEndpointLifecycle(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	markerPath := filepath.Join(homeDir, "lock.marker")

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestHardeningProbeSubprocessHelper$")
	cmd.Env = append(os.Environ(),
		envCrashProbeRole+"=hold_scheduler_lock",
		envCrashProbeHome+"="+homeDir,
		envCrashProbeMarker+"="+markerPath,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start lock holder subprocess: %v", err)
	}
	waitForFile(t, markerPath, 10*time.Second)

	// While child holds runtime.lock, AcquireSchedulerLock must fail fast with ErrSchedulerLocked.
	if _, err := core.AcquireSchedulerLock(homeDir); !errors.Is(err, core.ErrSchedulerLocked) {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("AcquireSchedulerLock while child holds lock = %v, want ErrSchedulerLocked", err)
	}

	// Kill child abruptly; OS must reclaim the file lock so parent can acquire immediately.
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill lock holder: %v", err)
	}
	_ = cmd.Wait()

	lock, err := core.AcquireSchedulerLock(homeDir)
	if err != nil {
		t.Fatalf("AcquireSchedulerLock after child kill: %v", err)
	}
	if lock.Path() != filepath.Join(homeDir, core.SchedulerLockFileName) {
		t.Fatalf("lock.Path() = %q", lock.Path())
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	// Idempotent second Release.
	if err := lock.Release(); err != nil {
		t.Fatalf("second Release: %v", err)
	}

	// Verify ServerEndpoint write/read/mode/remove lifecycle.
	ep := core.ServerEndpoint{PID: os.Getpid(), Addr: "127.0.0.1:18080", InstanceID: "eb_test1234"}
	if err := core.WriteServerEndpoint(homeDir, ep); err != nil {
		t.Fatalf("WriteServerEndpoint: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(homeDir, core.ServerEndpointFileName))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("server.json mode = %v (err=%v), want 0600", info.Mode().Perm(), err)
		}
	}
	got, err := core.ReadServerEndpoint(homeDir)
	if err != nil || got.PID != ep.PID || got.Addr != ep.Addr || got.InstanceID != ep.InstanceID {
		t.Fatalf("ReadServerEndpoint = (%+v, %v), want %+v", got, err, ep)
	}
	// Mismatched expectedPID must not delete another live server's endpoint.
	if err := core.RemoveServerEndpoint(homeDir, ep.PID+999); err != nil {
		t.Fatal(err)
	}
	if _, err := core.ReadServerEndpoint(homeDir); err != nil {
		t.Fatalf("endpoint removed despite mismatched PID: %v", err)
	}
	if err := core.RemoveServerEndpoint(homeDir, ep.PID); err != nil {
		t.Fatal(err)
	}
	if _, err := core.ReadServerEndpoint(homeDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadServerEndpoint after remove = %v, want os.ErrNotExist", err)
	}
}

func TestProbe4EventBusInstanceIDRestartDetectsOvertakenSeq(t *testing.T) {
	t.Parallel()

	// Old EventBus publishes seq 1, 2; client records cursor (oldInst, 2).
	oldBus := core.NewEventBus()
	for range 2 {
		if _, err := oldBus.Publish(core.Event{Type: core.EventSessionUpdated, SessionID: "s1"}); err != nil {
			t.Fatal(err)
		}
	}
	oldCursor := oldBus.SnapshotCursor()
	if oldCursor.InstanceID == "" || oldCursor.Seq != 2 {
		t.Fatalf("oldCursor = %+v, want non-empty instance and seq=2", oldCursor)
	}
	parsed, err := core.ParseEventCursor(oldCursor.String())
	if err != nil || parsed != oldCursor {
		t.Fatalf("ParseEventCursor(%q) = (%+v, %v), want %+v", oldCursor.String(), parsed, err, oldCursor)
	}
	if err := oldBus.Close(); err != nil {
		t.Fatal(err)
	}

	// New EventBus after server restart publishes 1, 2, 3 (latestSeq=3 > oldCursor.Seq=2).
	newBus := core.NewEventBus()
	defer func() { _ = newBus.Close() }()
	if newBus.InstanceID() == oldCursor.InstanceID {
		t.Fatal("new EventBus generated identical InstanceID across restart")
	}
	for range 3 {
		if _, err := newBus.Publish(core.Event{Type: core.EventSessionUpdated, SessionID: "s1"}); err != nil {
			t.Fatal(err)
		}
	}

	// Reconnecting with old (instance_id, 2) MUST emit resync_required(server_restarted), NOT seq 3.
	after := oldCursor.Seq
	sub, err := newBus.Subscribe(context.Background(), core.SubscribeOptions{
		AfterSeq:   &after,
		InstanceID: oldCursor.InstanceID,
	})
	if err != nil {
		t.Fatalf("Subscribe(old instance): %v", err)
	}
	ev, ok := <-sub.Events()
	if !ok || ev.Type != core.EventResyncRequired || ev.Resync == nil {
		t.Fatalf("first event = (%+v, ok=%v), want resync_required", ev, ok)
	}
	if ev.Resync.Reason != core.ResyncReasonFutureCursor ||
		ev.Resync.ExpectedInstanceID != oldCursor.InstanceID ||
		ev.Resync.CurrentInstanceID != newBus.InstanceID() {
		t.Fatalf("resync payload = %+v, want server_restarted with old->new instance IDs", ev.Resync)
	}
	if _, stillOpen := <-sub.Events(); stillOpen {
		t.Fatal("resync subscription should close immediately after resync_required frame")
	}

	// RequireInstanceMatch with missing InstanceID also forces resync_required(server_restarted).
	subMissing, err := newBus.Subscribe(context.Background(), core.SubscribeOptions{
		AfterSeq:             &after,
		RequireInstanceMatch: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	evMissing, ok := <-subMissing.Events()
	if !ok || evMissing.Type != core.EventResyncRequired || evMissing.Resync == nil || evMissing.Resync.Reason != core.ResyncReasonFutureCursor {
		t.Fatalf("missing instance event = (%+v, ok=%v), want server_restarted", evMissing, ok)
	}

	// Invalid cursor strings fail cleanly.
	for _, bad := range []string{"", "42", ":42", "eb_1:", "eb_1:abc", "eb_1:2:3", "eb 1:2"} {
		if _, err := core.ParseEventCursor(bad); !errors.Is(err, core.ErrInvalidEventPayload) {
			t.Fatalf("ParseEventCursor(%q) = %v, want ErrInvalidEventPayload", bad, err)
		}
	}
}
