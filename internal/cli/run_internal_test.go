package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

type internalSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *internalSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *internalSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type cliCounterTool struct {
	name       string
	sideEffect core.SideEffect
	calls      atomic.Int32
}

func (t *cliCounterTool) Name() string                { return t.name }
func (t *cliCounterTool) Description() string         { return "cli counter tool" }
func (t *cliCounterTool) Schema() json.RawMessage     { return json.RawMessage(`{"type":"object"}`) }
func (t *cliCounterTool) SideEffect() core.SideEffect { return t.sideEffect }
func (t *cliCounterTool) Execute(context.Context, core.Call) (core.Result, error) {
	t.calls.Add(1)
	return core.Result{Output: "tool-ran"}, nil
}

type cliScriptedProvider struct {
	streamFn func(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error)
}

func (p *cliScriptedProvider) Name() string { return "mock" }

func (p *cliScriptedProvider) Stream(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	return p.streamFn(ctx, req)
}

func seedInternalIsolationHome(t *testing.T) (home string, sessA, sessB store.Session, orphanB store.Run) {
	t.Helper()
	home = filepath.Join(t.TempDir(), "iso-home")
	reg, err := model.OpenModelRegistry(filepath.Join(home, "models.json"))
	if err != nil {
		t.Fatalf("OpenModelRegistry: %v", err)
	}
	if err := reg.UpsertProvider("mock", testkit.ProviderCfg(
		"Mock",
		model.WireAPIOpenAICompletions,
		"http://127.0.0.1:0/v1",
		testkit.ModelCfg("m1"),
	)); err != nil {
		t.Fatalf("UpsertProvider: %v", err)
	}
	st, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	sessA, err = st.CreateSession(ctx, store.Session{Title: "SessionA", ActiveModel: "mock/m1"})
	if err != nil {
		t.Fatal(err)
	}
	sessB, err = st.CreateSession(ctx, store.Session{Title: "SessionB", ActiveModel: "mock/m1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "session-b-tool-task",
		SessionID:      sessB.ID,
		Type:           core.InboxEventTypeUserMessage,
		Payload:        json.RawMessage(`{"text":"invoke counted_tool for B"}`),
	}); err != nil {
		t.Fatal(err)
	}
	orphanB, err = st.CreateRun(ctx, store.Run{SessionID: sessB.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	return home, sessA, sessB, orphanB
}

func assertSessionBCompletelyUntouched(t *testing.T, home string, sessB store.Session, orphanB store.Run, toolB *cliCounterTool, llmCallsB *atomic.Int32) {
	t.Helper()
	if got := toolB.calls.Load(); got != 0 {
		t.Fatalf("Session B tool execution count = %d, want 0", got)
	}
	if got := llmCallsB.Load(); got != 0 {
		t.Fatalf("Session B LLM invocation count = %d, want 0", got)
	}

	st, err := store.OpenReadOnly(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	evB, err := st.GetEvent(ctx, "session-b-tool-task")
	if err != nil {
		t.Fatalf("GetEvent(B): %v", err)
	}
	if evB.Status != store.InboxEventStatusPending || evB.RunID != "" || evB.ClaimedAt != nil {
		t.Fatalf("Session B inbox event mutated: %+v", evB)
	}
	msgsB, err := st.ListMessages(ctx, sessB.ID)
	if err != nil || len(msgsB) != 0 {
		t.Fatalf("Session B messages = (%+v, %v), want 0", msgsB, err)
	}
	runsB, err := st.ListRuns(ctx, sessB.ID)
	if err != nil || len(runsB) != 1 || runsB[0].ID != orphanB.ID || runsB[0].Status != store.RunStatusQueued {
		t.Fatalf("Session B runs mutated: (%+v, %v), want only untouched queued run %s", runsB, err, orphanB.ID)
	}
}

func TestRunModeBSingleSessionIsolationNormalAndCancel(t *testing.T) {
	t.Parallel()

	t.Run("normal completion leaves Session B tool count 0 and inbox untouched", func(t *testing.T) {
		t.Parallel()
		home, sessA, sessB, orphanB := seedInternalIsolationHome(t)
		toolB := &cliCounterTool{name: "counted_tool", sideEffect: core.SideEffectMutating}
		toolA := &cliCounterTool{name: "tool_a", sideEffect: core.SideEffectReadOnly}
		var llmCallsB atomic.Int32
		var stepA atomic.Int32

		prov := &cliScriptedProvider{
			streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				ch := make(chan model.StreamEvent, 4)
				for _, m := range req.Messages {
					for _, b := range m.Content {
						if strings.Contains(b.Text, "invoke counted_tool for B") {
							llmCallsB.Add(1)
							ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_b", ToolName: "counted_tool"}
							ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_b", ToolName: "counted_tool", ToolInput: json.RawMessage(`{}`)}
							ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse}
							close(ch)
							return ch, nil
						}
					}
				}
				if stepA.Add(1) == 1 {
					ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "Step1"}
					ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_a", ToolName: "tool_a"}
					ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_a", ToolName: "tool_a", ToolInput: json.RawMessage(`{}`)}
					ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse}
					close(ch)
					return ch, nil
				}
				ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "Step2"}
				ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
				close(ch)
				return ch, nil
			},
		}

		var stdout, stderr bytes.Buffer
		code := runRunWithCoreOptions(
			context.Background(),
			[]string{"run", "--home", home, "--session", sessA.ID, "run A multi-step"},
			nil,
			&stdout,
			&stderr,
			core.WithProvider("mock", prov),
			core.WithTools(toolA, toolB),
			core.WithPollInterval(15*time.Millisecond),
		)
		if code != 0 {
			t.Fatalf("Mode B Session A normal failed: code=%d stderr=%q", code, stderr.String())
		}
		if stdout.String() != "Step1\nStep2\n" {
			t.Fatalf("stdout = %q, want %q", stdout.String(), "Step1\nStep2\n")
		}
		if toolA.calls.Load() != 1 {
			t.Fatalf("Session A tool calls = %d, want 1", toolA.calls.Load())
		}
		assertSessionBCompletelyUntouched(t, home, sessB, orphanB, toolB, &llmCallsB)
	})

	t.Run("mid-run cancellation aborts Session A only and leaves Session B tool count 0", func(t *testing.T) {
		t.Parallel()
		home, sessA, sessB, orphanB := seedInternalIsolationHome(t)
		toolB := &cliCounterTool{name: "counted_tool", sideEffect: core.SideEffectMutating}
		var llmCallsB atomic.Int32
		startedA := make(chan struct{})

		prov := &cliScriptedProvider{
			streamFn: func(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				ch := make(chan model.StreamEvent, 4)
				for _, m := range req.Messages {
					for _, b := range m.Content {
						if strings.Contains(b.Text, "invoke counted_tool for B") {
							llmCallsB.Add(1)
							ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_b", ToolName: "counted_tool"}
							ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_b", ToolName: "counted_tool", ToolInput: json.RawMessage(`{}`)}
							ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse}
							close(ch)
							return ch, nil
						}
					}
				}
				go func() {
					defer close(ch)
					ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "partial-A"}
					close(startedA)
					<-ctx.Done()
					ch <- model.StreamEvent{Type: model.StreamEventError, Error: ctx.Err().Error(), Err: ctx.Err()}
				}()
				return ch, nil
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		var stdout internalSyncBuffer
		var stderr bytes.Buffer
		done := make(chan int, 1)
		go func() {
			done <- runRunWithCoreOptions(
				ctx,
				[]string{"run", "--home", home, "--session", sessA.ID, "cancel A mid-run"},
				nil,
				&stdout,
				&stderr,
				core.WithProvider("mock", prov),
				core.WithTools(toolB),
				core.WithPollInterval(15*time.Millisecond),
			)
		}()

		select {
		case <-startedA:
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("timed out waiting for Session A stream start")
		}
		// Ensure partial delta arrived before triggering Ctrl+C.
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
			if strings.Contains(stdout.String(), "partial-A") {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()

		if code := <-done; code != 1 {
			t.Fatalf("Mode B Session A cancel code = %d, want 1 (stderr=%q)", code, stderr.String())
		}

		st, err := store.OpenReadOnly(filepath.Join(home, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		runsA, err := st.ListRuns(context.Background(), sessA.ID)
		_ = st.Close()
		if err != nil || len(runsA) != 1 || runsA[0].Status != store.RunStatusAborted {
			t.Fatalf("Session A runs = (%+v, %v), want 1 aborted", runsA, err)
		}
		lock, err := core.AcquireSchedulerLock(home)
		if err != nil {
			t.Fatalf("expected scheduler lock released after cancel: %v", err)
		}
		_ = lock.Release()

		assertSessionBCompletelyUntouched(t, home, sessB, orphanB, toolB, &llmCallsB)
	})
}

func TestRunModeBCancelBeforeRunIDAssigned(t *testing.T) {
	t.Parallel()

	home, sessA, sessB, orphanB := seedInternalIsolationHome(t)
	toolB := &cliCounterTool{name: "counted_tool", sideEffect: core.SideEffectMutating}
	var llmCallsB atomic.Int32
	ready := make(chan struct{})
	defer close(ready)

	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- runRunWithCoreOptions(
			ctx,
			[]string{"run", "--home", home, "--session", sessA.ID, "queued in mode B"},
			nil,
			&stdout,
			&stderr,
			core.WithSchedulerReady(ready),
			core.WithTools(toolB),
			core.WithPollInterval(15*time.Millisecond),
		)
	}()

	// Wait until Session A's inbox event is persisted (pending, no run_id yet).
	st, err := store.OpenReadOnly(filepath.Join(home, "state.db"))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		pendingA, pErr := st.ListPendingEvents(context.Background(), sessA.ID)
		if pErr == nil && len(pendingA) == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	_ = st.Close()

	cancel()
	if code := <-done; code != 1 {
		t.Fatalf("Mode B pre-claim cancel code = %d, want 1 (stderr=%q)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "task may still be queued") {
		t.Fatalf("stderr = %q, want 'task may still be queued'", stderr.String())
	}
	lock, err := core.AcquireSchedulerLock(home)
	if err != nil {
		t.Fatalf("expected lock released: %v", err)
	}
	_ = lock.Release()

	assertSessionBCompletelyUntouched(t, home, sessB, orphanB, toolB, &llmCallsB)
}

func TestRunOutputTrackerResyncDefersInFlightStepAndPreservesInstanceID(t *testing.T) {
	t.Parallel()

	t.Run("text_mode_defers_resynced_step_until_message_reconcile", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		tr := newRunOutputTracker("sess_1", "ev_1", "run_1", "inst_1", false, &stdout)

		// Step 1 streams "A" before a resync gap skips "B".
		if _, _, _, err := tr.handleEvent(core.Event{
			InstanceID: "inst_1", Seq: 1, Type: core.EventStreamEvent, SessionID: "sess_1", RunID: "run_1", StepNo: 1,
			Stream: &model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "A"},
		}); err != nil {
			t.Fatal(err)
		}
		// Resync marks step 1 as deferred so trailing "C" does not corrupt prefix reconciliation.
		tr.deferStreamUpTo(1)
		if _, _, _, err := tr.handleEvent(core.Event{
			InstanceID: "inst_1", Seq: 3, Type: core.EventStreamEvent, SessionID: "sess_1", RunID: "run_1", StepNo: 1,
			Stream: &model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "C"},
		}); err != nil {
			t.Fatal(err)
		}
		if stdout.String() != "A" {
			t.Fatalf("stdout during deferred step 1 = %q, want %q", stdout.String(), "A")
		}
		// Full persisted message "ABC" reconciles cleanly to append "BC".
		msgRaw, _ := json.Marshal(core.MessageEventData{
			MessageID: "msg_1", SessionID: "sess_1", Seq: 2, RunID: "run_1", StepNo: 1,
			Role:    model.RoleAssistant,
			Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "ABC"}},
		})
		if _, _, _, err := tr.handleEvent(core.Event{
			InstanceID: "inst_1", Seq: 4, Type: core.EventMessageAppended, SessionID: "sess_1", RunID: "run_1", StepNo: 1,
			Data: msgRaw,
		}); err != nil {
			t.Fatal(err)
		}
		if stdout.String() != "ABC" {
			t.Fatalf("stdout after step 1 reconcile = %q, want %q", stdout.String(), "ABC")
		}
		// Subsequent step 2 streams live normally.
		if _, _, _, err := tr.handleEvent(core.Event{
			InstanceID: "inst_1", Seq: 5, Type: core.EventStreamEvent, SessionID: "sess_1", RunID: "run_1", StepNo: 2,
			Stream: &model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "D"},
		}); err != nil {
			t.Fatal(err)
		}
		if code := tr.finish(store.RunStatusCompleted, "", &stderr); code != 0 {
			t.Fatalf("finish code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if stdout.String() != "ABC\nD\n" {
			t.Fatalf("final stdout = %q, want %q", stdout.String(), "ABC\nD\n")
		}
	})

	t.Run("json_mode_recovered_events_carry_updated_instance_id", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		tr := newRunOutputTracker("sess_1", "ev_1", "run_1", "inst_old", true, &stdout)
		tr.setInstanceID("inst_new")
		reconciled := storedMessagesToReconciled([]store.StoredMessage{{
			ID: "m1", SessionID: "sess_1", Seq: 2, RunID: "run_1", StepNo: 1,
			Role:          model.RoleAssistant,
			ThinkingLevel: model.ThinkingLevelHigh,
			Content:       []model.ContentBlock{{Type: model.BlockTypeText, Text: "recovered"}},
		}})
		if len(reconciled) != 1 || reconciled[0].ThinkingLevel != model.ThinkingLevelHigh {
			t.Fatalf("storedMessagesToReconciled = %+v, want ThinkingLevel=high", reconciled)
		}
		if err := tr.reconcileMessages(reconciled); err != nil {
			t.Fatal(err)
		}
		if err := tr.emitRecoveredRunFinished(reconciledRun{
			ID: "run_1", SessionID: "sess_1", Status: store.RunStatusCompleted, CurrentStep: 1,
		}); err != nil {
			t.Fatal(err)
		}
		if code := tr.finish(store.RunStatusCompleted, "", &stderr); code != 0 {
			t.Fatalf("finish code = %d, want 0", code)
		}
		lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
		if len(lines) != 2 {
			t.Fatalf("got %d NDJSON lines, want 2: %s", len(lines), stdout.String())
		}
		for i, line := range lines {
			var ev core.Event
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				t.Fatalf("unmarshal NDJSON: %v", err)
			}
			if ev.InstanceID != "inst_new" {
				t.Fatalf("recovered event instance_id = %q, want %q", ev.InstanceID, "inst_new")
			}
			if i == 0 {
				var msgData core.MessageEventData
				if err := json.Unmarshal(ev.Data, &msgData); err != nil {
					t.Fatalf("unmarshal recovered message event: %v", err)
				}
				if msgData.ThinkingLevel != model.ThinkingLevelHigh {
					t.Fatalf("recovered message thinking_level = %q, want high", msgData.ThinkingLevel)
				}
				if string(msgData.Metadata) != "{}" {
					t.Fatalf("recovered message metadata = %s, want {}", string(msgData.Metadata))
				}
			}
		}
	})

	t.Run("json_mode_recovered_events_preserve_synthetic_metadata", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		tr := newRunOutputTracker("sess_1", "ev_1", "run_1", "inst_1", true, &stdout)

		storeBatch := storedMessagesToReconciled([]store.StoredMessage{
			{
				ID: "m_human", SessionID: "sess_1", Seq: 1, RunID: "run_1", StepNo: 0,
				Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "hi"}},
			},
			{
				ID: "m_len", SessionID: "sess_1", Seq: 2, RunID: "run_1", StepNo: 2,
				Role:     model.RoleUser,
				Content:  []model.ContentBlock{{Type: model.BlockTypeText, Text: "continue"}},
				Metadata: core.SyntheticMessageMetadata(core.MessageSourceLengthContinue),
			},
		})
		if err := tr.reconcileMessages(storeBatch); err != nil {
			t.Fatal(err)
		}

		var httpBatch []reconciledMessage
		if err := json.Unmarshal([]byte(`[{
			"id":"m_comp","session_id":"sess_1","seq":3,"run_id":"run_1","step_no":3,
			"role":"user","content":[{"type":"text","text":"verify"}],
			"cost":{"cost_usd":null,"status":"unknown"},
			"metadata":{"synthetic":true,"source":"completion_check"}
		}]`), &httpBatch); err != nil {
			t.Fatalf("unmarshal http snapshot: %v", err)
		}
		if err := tr.reconcileMessages(httpBatch); err != nil {
			t.Fatal(err)
		}
		if code := tr.finish(store.RunStatusCompleted, "", &stderr); code != 0 {
			t.Fatalf("finish code = %d, want 0", code)
		}

		lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
		if len(lines) != 3 {
			t.Fatalf("got %d NDJSON lines, want 3: %s", len(lines), stdout.String())
		}
		want := []struct {
			wantSynth  bool
			wantSource string
		}{
			{wantSynth: false, wantSource: ""},
			{wantSynth: true, wantSource: "length_continue"},
			{wantSynth: true, wantSource: "completion_check"},
		}
		for i, w := range want {
			var ev core.Event
			if err := json.Unmarshal([]byte(lines[i]), &ev); err != nil {
				t.Fatalf("unmarshal line[%d]: %v", i, err)
			}
			var msgData core.MessageEventData
			if err := json.Unmarshal(ev.Data, &msgData); err != nil {
				t.Fatalf("unmarshal data[%d]: %v", i, err)
			}
			var meta map[string]any
			if err := json.Unmarshal(msgData.Metadata, &meta); err != nil {
				t.Fatalf("unmarshal metadata[%d] (%q): %v", i, string(msgData.Metadata), err)
			}
			syn, _ := meta["synthetic"].(bool)
			src, _ := meta["source"].(string)
			if syn != w.wantSynth || src != w.wantSource {
				t.Fatalf("line[%d] metadata = %s, want synthetic=%v source=%q", i, string(msgData.Metadata), w.wantSynth, w.wantSource)
			}
		}
	})

	t.Run("direct_transport_and_instance_match", func(t *testing.T) {
		t.Parallel()
		tr := newDirectHTTPTransport(cliAPITimeout)
		if tr.Proxy != nil {
			t.Fatal("expected direct HTTP transport Proxy to be nil")
		}
		if tr.ResponseHeaderTimeout != cliAPITimeout {
			t.Fatalf("ResponseHeaderTimeout = %v, want %v", tr.ResponseHeaderTimeout, cliAPITimeout)
		}
		if err := checkServerInstanceMatch("inst_a", "inst_a"); err != nil {
			t.Fatalf("matching instance_id errored: %v", err)
		}
		if err := checkServerInstanceMatch("inst_a", "inst_b"); err == nil {
			t.Fatal("expected error on mismatched server instance_id")
		}
	})
}
