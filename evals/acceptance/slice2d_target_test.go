//go:build eval

package acceptance_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/evals/harness"
)

func TestA4_SyntheticMsgAnd2D(t *testing.T) {
	harness.RequireTarget(t, "2d")

	t.Run("synthetic_user_message_has_structured_source_metadata", func(t *testing.T) {
		llm := harness.NewMockLLM(t,
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "call_missing", Name: "read", Args: map[string]any{"path": "does-not-exist-for-204.txt"}}}},
			harness.ScriptStep{Text: "All done."},
			harness.ScriptStep{Text: "Blocked by missing file; cannot proceed."},
		)
		home := harness.NewIsolatedHome(t, harness.HomeConfig{BaseURL: llm.URL})
		srv := harness.StartServer(t, home)
		sessID := srv.CreateSession(t, home.ModelRef)
		srv.BindSessionWorkspace(t, sessID, home.WorkDir)

		sseCtx, cancelSSE := context.WithCancel(context.Background())
		defer cancelSSE()
		sse, err := srv.OpenSSE(sseCtx, "session_id="+sessID)
		if err != nil {
			t.Fatalf("open SSE: %v", err)
		}
		defer func() { _ = sse.Close() }()

		sseDone := make(chan []harness.SSEEvent, 1)
		go func() {
			var frames []harness.SSEEvent
			for ev, err := sse.Next(); err == nil; ev, err = sse.Next() {
				frames = append(frames, ev)
				if ev.Event == "run.finished" {
					break
				}
			}
			sseDone <- frames
		}()

		run, _ := srv.SendAndWaitRun(t, sessID, "inspect missing file", 20*time.Second)
		cancelSSE()
		if run.Status != "completed" {
			t.Fatalf("run status=%s, want completed (err=%s)", run.Status, run.ErrorMessage)
		}

		var userMsgs []harness.MessageDTO
		for _, m := range srv.ListMessages(t, sessID) {
			if m.Role == "user" {
				userMsgs = append(userMsgs, m)
			}
		}
		if len(userMsgs) < 2 {
			t.Fatalf("expected CompletionChecker synthetic user message, got %d user message(s)", len(userMsgs))
		}
		if syn, ok := userMsgs[0].Metadata["synthetic"].(bool); ok && syn {
			t.Errorf("human user message seq=%d must not be marked synthetic", userMsgs[0].Seq)
		}
		syntheticSeq := userMsgs[1].Seq
		if !hasSyntheticSourceMetadata(userMsgs[1].Metadata) {
			t.Errorf("synthetic user message seq=%d lacks structured internal source metadata (#204 gap): %v", syntheticSeq, userMsgs[1].Metadata)
		}
		assertSSESyntheticMetadata(t, sseDone, syntheticSeq)
	})

	t.Run("slice2d_capabilities_blob_compact_handoff_fork_telemetry", func(t *testing.T) {
		llm := harness.NewMockLLM(t)
		home := harness.NewIsolatedHome(t, harness.HomeConfig{BaseURL: llm.URL})
		srv := harness.StartServer(t, home)

		caps := srv.Capabilities(t)
		for _, mod := range []string{"pkg/modules/context", "pkg/modules/telemetry"} {
			if !slices.Contains(caps.Modules, mod) {
				t.Errorf("GET /api/capabilities modules=%v missing %q (Slice 2D gap)", caps.Modules, mod)
			}
		}

		writeWorkFile(t, home.WorkDir, "small.txt", "SMALL_BLOB_MARKER_2D\n"+strings.Repeat("small\n", 40))
		writeWorkFile(t, home.WorkDir, "large.txt", "LARGE_BLOB_HEAD_2D\n"+strings.Repeat("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcde\n", 1150)+"LARGE_BLOB_TAIL_2D\n")

		sessID := srv.CreateSession(t, home.ModelRef)
		srv.BindSessionWorkspace(t, sessID, home.WorkDir)

		llm.Enqueue(
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{
				{ID: "call_small", Name: "bash", Args: map[string]any{"command": "cat small.txt"}},
				{ID: "call_large", Name: "bash", Args: map[string]any{"command": "cat large.txt"}},
			}},
			harness.ScriptStep{Text: "Captured small and large outputs."},
		)
		run1, acts1 := srv.SendAndWaitRun(t, sessID, "produce small and large outputs", 20*time.Second)
		if run1.Status != "completed" || len(acts1) != 2 {
			t.Fatalf("run1 status=%s actions=%d, want completed and 2", run1.Status, len(acts1))
		}
		if acts1[0].BlobPath != "" || acts1[1].BlobPath == "" {
			t.Errorf("blob externalization mismatch: small=%q large=%q", acts1[0].BlobPath, acts1[1].BlobPath)
		}

		llm.Enqueue(
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{
				{ID: "call_read_small", Name: "read", Args: map[string]any{"path": "blob://" + acts1[0].ID}},
				{ID: "call_read_large", Name: "read", Args: map[string]any{"path": "blob://" + acts1[1].ID}},
			}},
			harness.ScriptStep{Text: "Read both blobs."},
		)
		run2, acts2 := srv.SendAndWaitRun(t, sessID, "read both blobs", 20*time.Second)
		if run2.Status != "completed" || len(acts2) != 2 {
			t.Fatalf("run2 status=%s actions=%d, want completed and 2", run2.Status, len(acts2))
		}
		if acts2[0].ResultIsError || !strings.Contains(acts2[0].ResultContent, "SMALL_BLOB_MARKER_2D") {
			t.Errorf("read(blob://<64KiB>) failed: is_error=%v content=%q", acts2[0].ResultIsError, acts2[0].ResultContent)
		}
		if acts2[1].ResultIsError || !strings.Contains(acts2[1].ResultContent, "LARGE_BLOB_HEAD_2D") {
			t.Errorf("read(blob://>=64KiB) failed: is_error=%v content=%q", acts2[1].ResultIsError, acts2[1].ResultContent)
		}

		beforeCompact := srv.ListMessages(t, sessID)
		forkSeq := beforeCompact[len(beforeCompact)-1].Seq

		llm.Enqueue(harness.ScriptStep{Text: "## Goal\nRetained summary.\n## Constraints\nKeep invariants."})
		if st, raw := srv.DoJSON(t, http.MethodPost, "/api/sessions/"+sessID+"/compact", map[string]any{}, nil); st < 200 || st >= 300 {
			llm.ClearPending()
			t.Errorf("POST /api/sessions/{id}/compact status=%d body=%s, want 2xx (Slice 2D gap)", st, string(raw))
		}
		assertMessagesPrefixImmutable(t, beforeCompact, srv.ListMessages(t, sessID))

		const canary = "POST_COMPACT_SECRET_CANARY_999"
		llm.Enqueue(harness.ScriptStep{Text: "Acknowledged canary."})
		_, _ = srv.SendAndWaitRun(t, sessID, "remember "+canary, 20*time.Second)

		var forked struct {
			ID string `json:"id"`
		}
		if st, raw := srv.DoJSON(t, http.MethodPost, "/api/sessions/"+sessID+"/fork", map[string]any{"up_to_seq": forkSeq}, &forked); st != http.StatusCreated || forked.ID == "" {
			t.Fatalf("fork session status=%d body=%s", st, string(raw))
		}
		reqStart := len(llm.Requests())
		llm.Enqueue(harness.ScriptStep{Text: "Fork child response."})
		_, _ = srv.SendAndWaitRun(t, forked.ID, "verify fork isolation", 20*time.Second)
		if forkReqs := llm.Requests()[reqStart:]; len(forkReqs) == 0 || bytes.Contains(forkReqs[0].Body, []byte(canary)) {
			t.Errorf("forked child wire request missing or leaked post-fork canary")
		}

		llm.Enqueue(harness.ScriptStep{Text: "## Handoff\nCarry forward verified context."})
		var handoff struct {
			ID              string `json:"id"`
			ParentSessionID string `json:"parent_session_id"`
			Session         *struct {
				ID              string `json:"id"`
				ParentSessionID string `json:"parent_session_id"`
			} `json:"session"`
		}
		if st, raw := srv.DoJSON(t, http.MethodPost, "/api/sessions/"+sessID+"/handoff", map[string]any{}, &handoff); st < 200 || st >= 300 {
			llm.ClearPending()
			t.Errorf("POST /api/sessions/{id}/handoff status=%d body=%s, want 2xx (Slice 2D gap)", st, string(raw))
		} else {
			cid, pid := handoff.ID, handoff.ParentSessionID
			if cid == "" && handoff.Session != nil {
				cid, pid = handoff.Session.ID, handoff.Session.ParentSessionID
			}
			if cid == "" || cid == sessID || pid != sessID {
				t.Errorf("handoff response invalid lineage: id=%q parent=%q want parent=%q", cid, pid, sessID)
			}
		}

		verifyTelemetryCapture(t, home.HomeDir, sessID, llm.Requests())
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
	})
}

func writeWorkFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func assertSSESyntheticMetadata(t *testing.T, ch <-chan []harness.SSEEvent, seq int64) {
	t.Helper()
	select {
	case frames := <-ch:
		for _, f := range frames {
			if f.Event != "message.appended" {
				continue
			}
			var env struct {
				Data struct {
					Seq      int64          `json:"seq"`
					Role     string         `json:"role"`
					Metadata map[string]any `json:"metadata"`
				} `json:"data"`
			}
			if json.Unmarshal([]byte(f.Data), &env) == nil && env.Data.Seq == seq && env.Data.Role == "user" && hasSyntheticSourceMetadata(env.Data.Metadata) {
				return
			}
		}
		t.Errorf("SSE message.appended for synthetic message seq=%d missing structured internal source metadata (#204 gap)", seq)
	case <-time.After(3 * time.Second):
		t.Errorf("timed out waiting for SSE frames")
	}
}

func hasSyntheticSourceMetadata(meta map[string]any) bool {
	if syn, ok := meta["synthetic"].(bool); ok && syn {
		return true
	}
	for _, k := range []string{"source", "internal_source", "origin", "kind"} {
		if v, ok := meta[k].(string); ok && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

func assertMessagesPrefixImmutable(t *testing.T, before, after []harness.MessageDTO) {
	t.Helper()
	if len(after) < len(before) {
		t.Errorf("messages shrank after compact: before=%d after=%d", len(before), len(after))
		return
	}
	for i := range before {
		if before[i].ID != after[i].ID || before[i].Seq != after[i].Seq || before[i].Role != after[i].Role || !bytes.Equal(before[i].Content, after[i].Content) {
			t.Errorf("immutable message seq=%d mutated after compact", before[i].Seq)
		}
	}
}

func verifyTelemetryCapture(t *testing.T, homeDir, sessionID string, wireReqs []harness.RecordedRequest) {
	t.Helper()
	db := harness.OpenStateDBReadOnly(t, homeDir)
	var tableName string
	if err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'telemetry_wire_calls'`).Scan(&tableName); err != nil {
		t.Errorf("telemetry_wire_calls table not present in state.db (Slice 2D telemetry gap): %v", err)
		return
	}
	rows, err := db.Query(`SELECT body_sha256 FROM telemetry_wire_calls WHERE session_id = ?`, sessionID)
	if err != nil {
		t.Errorf("query telemetry_wire_calls: %v", err)
		return
	}
	defer func() { _ = rows.Close() }()

	captured := map[string]bool{}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			t.Errorf("scan body_sha256: %v", err)
			return
		}
		captured[h] = true
	}
	if err := rows.Err(); err != nil {
		t.Errorf("iterate telemetry_wire_calls: %v", err)
		return
	}
	delete(captured, "")
	if len(captured) == 0 {
		t.Errorf("telemetry_wire_calls recorded 0 rows for session %s (Slice 2D telemetry gap)", sessionID)
		return
	}
	for _, r := range wireReqs {
		sum := sha256.Sum256(r.Body)
		if captured[hex.EncodeToString(sum[:])] {
			return
		}
	}
	t.Errorf("none of %d captured telemetry body_sha256 hashes matched actual wire requests", len(captured))
}
