//go:build eval

package acceptance_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/evals/harness"
)

func TestA4_SyntheticMsgAnd2D(t *testing.T) {
	harness.RequireTarget(t, "2d")

	t.Run("synthetic_user_message_protocol_human_steer_completion_and_length", func(t *testing.T) {
		llm := harness.NewMockLLM(t)
		home := harness.NewIsolatedHome(t, harness.HomeConfig{BaseURL: llm.URL})

		steerReady := filepath.Join(home.WorkDir, "steer_ready.flag")
		steerRelease := filepath.Join(home.WorkDir, "steer_release.flag")
		steerExited := filepath.Join(home.WorkDir, "steer_exited.flag")
		steerPID := filepath.Join(home.WorkDir, "steer_child.pid")
		t.Cleanup(func() { releaseAndReapChild(t, steerRelease, steerExited, steerPID) })

		waitCmd := `sh -c 'echo $$ > steer_child.pid && touch steer_ready.flag && i=0; while [ $i -lt 300 ] && [ ! -f steer_release.flag ]; do sleep 0.1; i=$((i+1)); done; touch steer_exited.flag'`
		llm.Enqueue(
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "call_wait_steer", Name: "bash", Args: map[string]any{"command": waitCmd, "foreground_timeout_ms": 25000, "timeout_ms": 30000}}}},
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "call_missing_204", Name: "read", Args: map[string]any{"path": "does-not-exist-for-204.txt"}}}},
			harness.ScriptStep{Text: "All done."},
			harness.ScriptStep{Text: "Blocked by missing file; cannot proceed."},
		)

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

		sseFrames := make(chan harness.SSEEvent, 256)
		sseErr := make(chan error, 1)
		go func() {
			for {
				ev, nextErr := sse.Next()
				if nextErr != nil {
					sseErr <- nextErr
					return
				}
				sseFrames <- ev
			}
		}()

		sent1 := srv.SendMessage(t, sessID, "human initial prompt")
		run1ID := sent1.RunID
		if run1ID == "" {
			run1ID = srv.WaitInboxClaimedRun(t, sent1.EventID, 10*time.Second)
		}
		harness.PollUntil(t, 15*time.Second, "bash step ready for steer", func() bool {
			_, statErr := os.Stat(steerReady)
			return statErr == nil
		})
		_ = srv.Steer(t, sessID, "human steer follow-up")
		releaseAndReapChild(t, steerRelease, steerExited, steerPID)

		run1, _ := srv.WaitRunTerminal(t, run1ID, 20*time.Second)
		if run1.Status != "completed" {
			t.Fatalf("run1 status=%s, want completed (err=%s)", run1.Status, run1.ErrorMessage)
		}

		llm.Enqueue(
			harness.ScriptStep{Text: "Truncated first half...", FinishReason: "length"},
			harness.ScriptStep{Text: "Completed second half."},
		)
		run2, _ := srv.SendAndWaitRun(t, sessID, "trigger length auto-continue", 20*time.Second)
		if run2.Status != "completed" {
			t.Fatalf("run2 status=%s, want completed (err=%s)", run2.Status, run2.ErrorMessage)
		}

		collected := drainSSEUntilRunsFinished(t, sseFrames, sseErr, map[string]bool{run1.ID: true, run2.ID: true}, 5*time.Second)
		cancelSSE()

		var userMsgs []harness.MessageDTO
		for _, m := range srv.ListMessages(t, sessID) {
			if m.Role == "user" {
				userMsgs = append(userMsgs, m)
			}
		}
		if len(userMsgs) != 5 {
			t.Fatalf("expected 5 user-role messages (human, steer, completion_check, human, length_continue), got %d", len(userMsgs))
		}

		sseMetaBySeq := extractSSEUserMessageMetadata(collected)
		dbMetaBySeq := readUserMessageMetadataFromDB(t, home.HomeDir, sessID)

		specs := []struct {
			idx          int
			label        string
			wantSynth    bool
			allowedSrc   []string
			forbiddenSrc []string
		}{
			{idx: 0, label: "human_initial", wantSynth: false, forbiddenSrc: []string{"completion_check", "length_continue", "loop_hook"}},
			{idx: 1, label: "human_steer", wantSynth: false, forbiddenSrc: []string{"completion_check", "length_continue", "loop_hook"}},
			{idx: 2, label: "completion_check", wantSynth: true, allowedSrc: []string{"completion_check", "loop_hook"}},
			{idx: 3, label: "human_second_run", wantSynth: false, forbiddenSrc: []string{"completion_check", "length_continue", "loop_hook"}},
			{idx: 4, label: "length_continue", wantSynth: true, allowedSrc: []string{"length_continue"}},
		}
		for _, sp := range specs {
			msg := userMsgs[sp.idx]
			assertMessageSourceContract(t, "GET /messages "+sp.label, msg.Metadata, sp.wantSynth, sp.allowedSrc, sp.forbiddenSrc)

			sseMeta, ok := sseMetaBySeq[msg.Seq]
			if !ok {
				t.Errorf("SSE missing message.appended frame for %s seq=%d", sp.label, msg.Seq)
			} else {
				assertMessageSourceContract(t, "SSE "+sp.label, sseMeta, sp.wantSynth, sp.allowedSrc, sp.forbiddenSrc)
			}

			dbMeta, ok := dbMetaBySeq[msg.Seq]
			if !ok {
				t.Errorf("sqlite missing user message row for %s seq=%d", sp.label, msg.Seq)
			} else {
				assertMessageSourceContract(t, "SQLite "+sp.label, dbMeta, sp.wantSynth, sp.allowedSrc, sp.forbiddenSrc)
			}
		}
		llm.AssertDrained(t)
		srv.Stop()
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
	})

	t.Run("blob_boundaries_pagination_missing_locally_and_fork_scope", func(t *testing.T) {
		llm := harness.NewMockLLM(t)
		home := harness.NewIsolatedHome(t, harness.HomeConfig{BaseURL: llm.URL})
		srv := harness.StartServer(t, home)

		caps := srv.Capabilities(t)
		for _, mod := range []string{"pkg/modules/context", "pkg/modules/telemetry"} {
			if !slices.Contains(caps.Modules, mod) {
				t.Errorf("GET /api/capabilities modules=%v missing %q (Slice 2D gap)", caps.Modules, mod)
			}
		}

		sessID := srv.CreateSession(t, home.ModelRef)
		srv.BindSessionWorkspace(t, sessID, home.WorkDir)

		// Action storage contract (action_exec.go:558): <= 65536 inline, > 65536 externalized.
		act65535, orig65535 := produceExactActionOutput(t, srv, llm, sessID, home, 65535)
		act65536, orig65536 := produceExactActionOutput(t, srv, llm, sessID, home, 65536)
		act65537, orig65537 := produceExactActionOutput(t, srv, llm, sessID, home, 65537)
		if len(orig65535) != 65535 || len(orig65536) != 65536 || len(orig65537) != 65537 {
			t.Fatalf("persisted boundary sizes = %d/%d/%d, want 65535/65536/65537", len(orig65535), len(orig65536), len(orig65537))
		}

		if act65535.BlobPath != "" || act65536.BlobPath != "" || act65537.BlobPath == "" {
			t.Errorf("64KiB storage boundary mismatch: 65535=%q (want inline), 65536=%q (want inline), 65537=%q (want externalized)",
				act65535.BlobPath, act65536.BlobPath, act65537.BlobPath)
		}

		verifyPaginatedBlobReassembly(t, srv, llm, sessID, act65536.ID, orig65536, "inline_65536")
		verifyPaginatedBlobReassembly(t, srv, llm, sessID, act65537.ID, orig65537, "external_65537")

		if act65537.BlobPath != "" {
			if err := os.Remove(filepath.Join(home.HomeDir, "blobs", act65537.BlobPath)); err != nil {
				t.Fatalf("remove externalized blob %s: %v", act65537.BlobPath, err)
			}
			llm.Enqueue(
				harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "call_missing_blob", Name: "read", Args: map[string]any{"path": "blob://" + act65537.ID}}}},
				harness.ScriptStep{Text: "Blocked by missing local blob: cannot proceed."},
				harness.ScriptStep{Text: "Confirmed local blob missing."},
			)
			_, missActs := srv.SendAndWaitRun(t, sessID, "read missing local blob", 20*time.Second)
			if len(missActs) != 1 || !missActs[0].ResultIsError ||
				missActs[0].ResultMetadata["error_code"] != "blob_missing_locally" ||
				!strings.Contains(missActs[0].ResultContent, "原文仅存于原执行设备") {
				t.Errorf("missing local blob expected blob_missing_locally + original-device hint, got %+v", missActs)
			}
		}

		beforePostFork := srv.ListMessages(t, sessID)
		if len(beforePostFork) == 0 {
			t.Fatalf("expected non-empty message history before fork")
		}
		forkSeq := beforePostFork[len(beforePostFork)-1].Seq

		writeWorkFile(t, home.WorkDir, "post_fork_only.txt", "POST_FORK_SECRET_BLOB_CONTENT\n")
		llm.Enqueue(
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "call_post_fork", Name: "bash", Args: map[string]any{"command": "cat post_fork_only.txt"}}}},
			harness.ScriptStep{Text: "Captured post-fork action."},
		)
		_, postForkActs := srv.SendAndWaitRun(t, sessID, "capture post-fork action", 20*time.Second)
		if len(postForkActs) != 1 {
			t.Fatalf("expected 1 post-fork action, got %d", len(postForkActs))
		}

		var forked struct {
			ID string `json:"id"`
		}
		if st, raw := srv.DoJSON(t, http.MethodPost, "/api/sessions/"+sessID+"/fork", map[string]any{"up_to_seq": forkSeq}, &forked); st != http.StatusCreated || forked.ID == "" {
			t.Fatalf("fork session status=%d body=%s", st, string(raw))
		}
		llm.Enqueue(
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{
				{ID: "call_fork_allow", Name: "read", Args: map[string]any{"path": "blob://" + act65535.ID, "offset": 1, "limit": 20}},
				{ID: "call_fork_deny", Name: "read", Args: map[string]any{"path": "blob://" + postForkActs[0].ID}},
			}},
			harness.ScriptStep{Text: "Blocked by denied post-fork blob: cannot proceed."},
			harness.ScriptStep{Text: "Confirmed post-fork blob denied."},
		)
		_, forkBlobActs := srv.SendAndWaitRun(t, forked.ID, "verify fork blob authorization", 20*time.Second)
		if len(forkBlobActs) != 2 {
			t.Fatalf("expected 2 fork blob read actions, got %d", len(forkBlobActs))
		}
		if forkBlobActs[0].ResultIsError || !strings.Contains(forkBlobActs[0].ResultContent, "HEAD_65535") {
			t.Errorf("cross-fork pre-boundary blob read failed: %+v", forkBlobActs[0])
		}
		if !forkBlobActs[1].ResultIsError || strings.Contains(forkBlobActs[1].ResultContent, "POST_FORK_SECRET_BLOB_CONTENT") {
			t.Errorf("cross-fork post-boundary blob read must be rejected without leakage: %+v", forkBlobActs[1])
		}

		llm.AssertDrained(t)
		srv.Stop()
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
	})

	t.Run("two_level_compaction_three_position_fork_handoff_and_telemetry", func(t *testing.T) {
		const (
			bodySecretProbe = "sk-bodyprobe12345678"
			offTurnCanary   = "TELEMETRY_OFF_UNCAPTURED_CANARY"
		)
		llm := harness.NewMockLLM(t)
		// W=32000, MaxOutput=4096 => R_out=4096, B_safe=min(20000,W/8)=4000, T1=T2=23904 (T1 tail=5976, T2 tail=4780).
		home := harness.NewIsolatedHome(t, harness.HomeConfig{
			BaseURL:       llm.URL,
			ContextWindow: 32000,
			MaxOutput:     4096,
		})
		srv := harness.StartServer(t, home)
		sessID := srv.CreateSession(t, home.ModelRef)
		srv.BindSessionWorkspace(t, sessID, home.WorkDir)
		emptySessID := srv.CreateSession(t, home.ModelRef)

		writeWorkFile(t, home.WorkDir, "early_alpha.txt", "EARLY_ALPHA_START\n"+strings.Repeat("alpha-evidence-line-0123456789abcdef\n", 800)+"EARLY_ALPHA_END\n")
		writeWorkFile(t, home.WorkDir, "tail_beta.txt", "TAIL_BETA_START\n"+strings.Repeat("tail-beta-protected-0123456789abcdef\n", 140)+"TAIL_BETA_END\n")
		writeWorkFile(t, home.WorkDir, "mid_gamma.txt", "MID_GAMMA_START\n"+strings.Repeat("gamma-evidence-line-0123456789abcdef\n", 140)+"MID_GAMMA_END\n")
		writeWorkFile(t, home.WorkDir, "handoff_ws.txt", "HANDOFF_WORKSPACE_INHERITED_OK\n")

		var (
			capturedReqs  []harness.RecordedRequest
			expectedCalls []expectedTelemetryCall
		)
		trackCalls := func(before int, sessionID, purpose string) {
			reqs := llm.Requests()
			for i := before; i < len(reqs); i++ {
				capturedReqs = append(capturedReqs, reqs[i])
				expectedCalls = append(expectedCalls, expectedTelemetryCall{SessionID: sessionID, Purpose: purpose})
			}
		}

		reqStart := len(llm.Requests())
		var emptyCompact compactResponse
		if st, raw := srv.DoJSON(t, http.MethodPost, "/api/sessions/"+emptySessID+"/compact", map[string]any{}, &emptyCompact); st != http.StatusOK || emptyCompact.Compacted == nil || *emptyCompact.Compacted || emptyCompact.Reason != "nothing_to_compact" {
			t.Errorf("empty session POST /compact status=%d compacted=%v reason=%q body=%s, want 200 compacted=false reason=nothing_to_compact", st, emptyCompact.Compacted, emptyCompact.Reason, string(raw))
		} else if len(llm.Requests()) != reqStart {
			t.Errorf("empty session POST /compact unexpectedly invoked %d LLM call(s)", len(llm.Requests())-reqStart)
		}

		reqStart = len(llm.Requests())
		llm.Enqueue(
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "call_early_alpha", Name: "bash", Args: map[string]any{"command": "cat early_alpha.txt"}}}, PromptTokens: 6000},
			harness.ScriptStep{Text: "Recorded early alpha.", PromptTokens: 12000},
		)
		run1, acts1 := srv.SendAndWaitRun(t, sessID, "Honor CONSTRAINT_KEEP_ALPHA_01 and read early_alpha.txt", 20*time.Second)
		if run1.Status != "completed" || len(acts1) != 1 {
			t.Fatalf("turn1 status=%s actions=%d", run1.Status, len(acts1))
		}
		trackCalls(reqStart, sessID, "main")

		msgsAfterTurn1 := srv.ListMessages(t, sessID)
		if len(msgsAfterTurn1) < 3 {
			t.Fatalf("expected >= 3 messages after turn1, got %d", len(msgsAfterTurn1))
		}
		// Sample before BETA_BEFORE_C1 and tail buffers so seqPreCompact < cut_seq_1 and parent.masked_up_to_seq >= seqPreCompact+4.
		seqPreCompact := msgsAfterTurn1[len(msgsAfterTurn1)-1].Seq
		toolSplitSeq := findToolUseSeq(t, msgsAfterTurn1)

		for _, turn := range []struct {
			msg    string
			reply  string
			tokens int
		}{
			{
				msg:    "Record BETA_BEFORE_C1 context:\n" + strings.Repeat("beta-context-record-0123456789abcdef-detail-line\n", 125),
				reply:  "Ack BETA_BEFORE_C1:\n" + strings.Repeat("beta-summary-ack-0123456789abcdef-retained-line\n", 85),
				tokens: 14000,
			},
			{
				msg:    "Extend BETA_BEFORE_C1_PART2 context:\n" + strings.Repeat("beta-part2-record-0123456789abcdef-detail-line\n", 125),
				reply:  "Ack BETA_BEFORE_C1_PART2:\n" + strings.Repeat("beta-part2-ack-0123456789abcdef-retained-line\n", 85),
				tokens: 16000,
			},
			{
				msg:    "Keep working buffer C1-1:\n" + strings.Repeat("c1-working-buffer-one-0123456789abcdef\n", 245),
				reply:  "Ack buffer C1-1:\n" + strings.Repeat("c1-buffer-one-reply-0123456789abcdef\n", 205),
				tokens: 17500,
			},
		} {
			reqStart = len(llm.Requests())
			llm.Enqueue(harness.ScriptStep{Text: turn.reply, PromptTokens: turn.tokens})
			_, _ = srv.SendAndWaitRun(t, sessID, turn.msg, 20*time.Second)
			trackCalls(reqStart, sessID, "main")
		}

		// C1-2 enters in (20000, 23904) as a pre-threshold control, adds >2KiB tail_beta.txt inside Tier 1 tail, then crosses T1=T2=23904.
		reqStart = len(llm.Requests())
		llm.Enqueue(
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "call_tail_beta", Name: "bash", Args: map[string]any{"command": "cat tail_beta.txt"}}}, PromptTokens: 20500},
			harness.ScriptStep{Text: "Ack buffer C1-2.", PromptTokens: 25000},
		)
		runTail, tailActs := srv.SendAndWaitRun(t, sessID, "Keep working buffer C1-2 (TAIL_C1_CANARY) and read tail_beta.txt:\n"+strings.Repeat("c1-working-buffer-two-0123456789abcdef\n", 190), 20*time.Second)
		if runTail.Status != "completed" || len(tailActs) != 1 {
			t.Fatalf("turn C1-2 status=%s actions=%d", runTail.Status, len(tailActs))
		}
		if reqs := llm.Requests()[reqStart:]; len(reqs) < 1 {
			t.Errorf("turn C1-2 sent no wire request")
		} else if alphaTool, ok := findWireToolMessage(decodeWireMessages(t, reqs[0].Body), "call_early_alpha"); !ok || !strings.Contains(alphaTool, "EARLY_ALPHA_START") {
			t.Errorf("pre-threshold turn C1-2 (~21.3K < T1=23904) prematurely masked call_early_alpha")
		}
		trackCalls(reqStart, sessID, "main")

		msgsBeforeTurn5 := srv.ListMessages(t, sessID)
		lastTurnStartBeforeC1 := msgsBeforeTurn5[len(msgsBeforeTurn5)-1].Seq + 1

		snapBeforeL1 := snapshotMessagesFromDB(t, home.HomeDir, sessID)
		reqStart = len(llm.Requests())
		llm.Enqueue(harness.ScriptStep{Text: "Observed Level 1 masking.", PromptTokens: 18000})
		_, _ = srv.SendAndWaitRun(t, sessID, "Verify Level 1 masking active", 20*time.Second)
		if reqs := llm.Requests()[reqStart:]; len(reqs) != 1 {
			t.Errorf("Level 1 masking turn issued %d LLM call(s), want 1 (zero summary call)", len(reqs))
		} else {
			wireMsgs := decodeWireMessages(t, reqs[0].Body)
			assertToolMaskedNoPreview(t, "Level 1 call_early_alpha", wireMsgs, "call_early_alpha", acts1[0].ID, "EARLY_ALPHA_START", "alpha-evidence-line-", "EARLY_ALPHA_END")
			if tailTool, ok := findWireToolMessage(wireMsgs, "call_tail_beta"); !ok || !strings.Contains(tailTool, "TAIL_BETA_START") || !strings.Contains(tailTool, "TAIL_BETA_END") {
				t.Errorf("Tier 1 protection tail failed to preserve call_tail_beta full output")
			}
		}
		trackCalls(reqStart, sessID, "main")
		assertMessagesDBPrefixImmutable(t, snapBeforeL1, snapshotMessagesFromDB(t, home.HomeDir, sessID))

		snapBeforeC1 := snapshotMessagesFromDB(t, home.HomeDir, sessID)
		reqStart = len(llm.Requests())
		cut1 := runManualCompact(t, srv, llm, sessID, "first", "## Goal\nKeep CONSTRAINT_KEEP_ALPHA_01.\n## Summary\nCOMPACTION_SUMMARY_V1", 8000)
		if cut1 > 0 {
			if cut1 <= seqPreCompact || cut1 >= lastTurnStartBeforeC1 {
				t.Errorf("first compact cut_seq=%d outside (%d, %d)", cut1, seqPreCompact, lastTurnStartBeforeC1)
			}
			c1Text := wireAllMessageText(decodeWireMessages(t, llm.Requests()[reqStart].Body))
			assertContainsAll(t, "first compact summary input", c1Text, "<conversation>", "CONSTRAINT_KEEP_ALPHA_01", "BETA_BEFORE_C1")
			assertOmitsAll(t, "first compact summary input", c1Text, "EARLY_ALPHA_START")
		}
		trackCalls(reqStart, sessID, "compaction")
		assertMessagesDBPrefixImmutable(t, snapBeforeC1, snapshotMessagesFromDB(t, home.HomeDir, sessID))

		reqStart = len(llm.Requests())
		llm.Enqueue(
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "call_mid_gamma", Name: "bash", Args: map[string]any{"command": "cat mid_gamma.txt"}}}, PromptTokens: 8000},
			harness.ScriptStep{Text: "Recorded mid gamma.", PromptTokens: 10000},
		)
		run2, midActs := srv.SendAndWaitRun(t, sessID, "Remember MID_CANARY_BETWEEN_COMPACTIONS and read mid_gamma.txt", 20*time.Second)
		if run2.Status != "completed" || len(midActs) != 1 {
			t.Fatalf("turn2 status=%s actions=%d", run2.Status, len(midActs))
		}
		if reqs := llm.Requests()[reqStart:]; len(reqs) == 0 {
			t.Errorf("post-compact#1 sent no wire request")
		} else {
			postC1Text := wireAllMessageText(decodeWireMessages(t, reqs[0].Body))
			assertContainsAll(t, "post-compact#1 wire request", postC1Text, "COMPACTION_SUMMARY_V1", "TAIL_C1_CANARY", "Verify Level 1 masking active")
			assertOmitsAll(t, "post-compact#1 wire request", postC1Text, "EARLY_ALPHA_START", "BETA_BEFORE_C1")
		}
		trackCalls(reqStart, sessID, "main")

		msgsAfterMid := srv.ListMessages(t, sessID)
		// Sample before DELTA_BEFORE_C2 and C2 tail buffers so cut_seq_1 < seqBetweenCompactions < cut_seq_2 holds.
		seqBetweenCompactions := msgsAfterMid[len(msgsAfterMid)-1].Seq

		var lastTurnStartBeforeC2 int64
		c2Turns := []struct {
			msg    string
			reply  string
			tokens int
		}{
			{
				msg:    "Record DELTA_BEFORE_C2 context:\n" + strings.Repeat("delta-context-record-0123456789abcdef-detail-line\n", 160),
				reply:  "Ack DELTA_BEFORE_C2:\n" + strings.Repeat("delta-summary-ack-0123456789abcdef-retained-line\n", 130),
				tokens: 12000,
			},
			{
				msg:    "Keep working buffer C2-1:\n" + strings.Repeat("c2-working-buffer-one-0123456789abcdef\n", 160),
				reply:  "Ack buffer C2-1:\n" + strings.Repeat("c2-buffer-one-reply-0123456789abcdef\n", 110),
				tokens: 14000,
			},
			{
				msg:    "Keep working buffer C2-2 (TAIL_C2_CANARY):\n" + strings.Repeat("c2-working-buffer-two-0123456789abcdef\n", 160),
				reply:  "Ack buffer C2-2:\n" + strings.Repeat("c2-buffer-two-reply-0123456789abcdef\n", 110),
				tokens: 16000,
			},
		}
		for idx, turn := range c2Turns {
			if idx == len(c2Turns)-1 {
				cur := srv.ListMessages(t, sessID)
				lastTurnStartBeforeC2 = cur[len(cur)-1].Seq + 1
			}
			reqStart = len(llm.Requests())
			llm.Enqueue(harness.ScriptStep{Text: turn.reply, PromptTokens: turn.tokens})
			_, _ = srv.SendAndWaitRun(t, sessID, turn.msg, 20*time.Second)
			trackCalls(reqStart, sessID, "main")
		}

		snapBeforeC2 := snapshotMessagesFromDB(t, home.HomeDir, sessID)
		reqStart = len(llm.Requests())
		cut2 := runManualCompact(t, srv, llm, sessID, "second", "## Goal\nKeep CONSTRAINT_KEEP_ALPHA_01.\n## Summary\nCOMPACTION_SUMMARY_V2 preserving MID_CANARY_BETWEEN_COMPACTIONS", 8200)
		if cut2 > 0 {
			if cut1 >= seqBetweenCompactions || seqBetweenCompactions >= cut2 || cut2 >= lastTurnStartBeforeC2 {
				t.Errorf("second compact cut_seq=%d violates cut1(%d) < mid(%d) < cut2 < lastTurnStart(%d)", cut2, cut1, seqBetweenCompactions, lastTurnStartBeforeC2)
			}
			c2Text := wireAllMessageText(decodeWireMessages(t, llm.Requests()[reqStart].Body))
			assertContainsAll(t, "second compact summary input", c2Text, "<conversation>", "COMPACTION_SUMMARY_V1", "MID_CANARY_BETWEEN_COMPACTIONS", "DELTA_BEFORE_C2", "blob://"+midActs[0].ID)
			assertOmitsAll(t, "second compact summary input", c2Text, "MID_GAMMA_START")
		}
		trackCalls(reqStart, sessID, "compaction")
		assertMessagesDBPrefixImmutable(t, snapBeforeC2, snapshotMessagesFromDB(t, home.HomeDir, sessID))

		reqStart = len(llm.Requests())
		llm.Enqueue(harness.ScriptStep{Text: "Acknowledged post-C2 canary.", PromptTokens: 9000})
		_, _ = srv.SendAndWaitRun(t, sessID, "Record POST_C2_SECRET_CANARY", 20*time.Second)
		if reqs := llm.Requests()[reqStart:]; len(reqs) == 0 {
			t.Errorf("post-compact#2 sent no wire request")
		} else {
			postC2Text := wireAllMessageText(decodeWireMessages(t, reqs[0].Body))
			assertContainsAll(t, "post-compact#2 wire request", postC2Text, "COMPACTION_SUMMARY_V2", "TAIL_C2_CANARY")
			assertOmitsAll(t, "post-compact#2 wire request", postC2Text, "MID_GAMMA_START")
		}
		trackCalls(reqStart, sessID, "main")
		msgsAfterC2 := srv.ListMessages(t, sessID)
		seqAfterC2 := msgsAfterC2[len(msgsAfterC2)-1].Seq

		var splitErr harness.ErrorEnvelope
		if st, raw := srv.DoJSON(t, http.MethodPost, "/api/sessions/"+sessID+"/fork", map[string]any{"up_to_seq": toolSplitSeq}, &splitErr); st != http.StatusConflict || splitErr.Error.Code != "conflict" {
			t.Errorf("fork splitting tool_use/tool_result at seq=%d: status=%d code=%q body=%s, want 409 conflict", toolSplitSeq, st, splitErr.Error.Code, string(raw))
		}

		// Verify before_compaction_1 inherits masked_up_to_seq (early_alpha masked) clamped to min(parent, seqPreCompact) (new tool at seq 7 unmasked).
		var preFork struct {
			ID string `json:"id"`
		}
		if st, raw := srv.DoJSON(t, http.MethodPost, "/api/sessions/"+sessID+"/fork", map[string]any{"up_to_seq": seqPreCompact}, &preFork); st != http.StatusCreated || preFork.ID == "" {
			t.Fatalf("fork before_compaction_1 at seq=%d failed: status=%d body=%s", seqPreCompact, st, string(raw))
		}
		reqStart = len(llm.Requests())
		llm.Enqueue(
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "call_fork_fresh", Name: "read", Args: map[string]any{"path": filepath.Join(home.WorkDir, "tail_beta.txt")}}}, PromptTokens: 1200},
			harness.ScriptStep{Text: "Fork reply before_compaction_1", PromptTokens: 1400},
		)
		fRun1, fActs1 := srv.SendAndWaitRun(t, preFork.ID, "verify fork before_compaction_1", 20*time.Second)
		if fRun1.Status != "completed" || len(fActs1) != 1 || fActs1[0].ResultIsError {
			t.Errorf("fork before_compaction_1 fresh tool run failed: run=%+v actions=%+v", fRun1, fActs1)
		}
		if reqs := llm.Requests()[reqStart:]; len(reqs) == 0 {
			t.Errorf("fork before_compaction_1 sent no wire request")
		} else {
			msgs := decodeWireMessages(t, reqs[0].Body)
			text := wireAllMessageText(msgs)
			assertContainsAll(t, "fork before_compaction_1", text, "CONSTRAINT_KEEP_ALPHA_01")
			assertOmitsAll(t, "fork before_compaction_1", text, "BETA_BEFORE_C1", "COMPACTION_SUMMARY_V1", "COMPACTION_SUMMARY_V2", "MID_CANARY_BETWEEN_COMPACTIONS", "POST_C2_SECRET_CANARY")
			assertToolMaskedNoPreview(t, "fork before_compaction_1 inherited mask", msgs, "call_early_alpha", acts1[0].ID, "EARLY_ALPHA_START", "alpha-evidence-line-", "EARLY_ALPHA_END")
		}
		trackCalls(reqStart, preFork.ID, "main")

		reqStart = len(llm.Requests())
		llm.Enqueue(harness.ScriptStep{Text: "Fork watermark clamp verified.", PromptTokens: 1600})
		_, _ = srv.SendAndWaitRun(t, preFork.ID, "verify fork watermark clamp", 20*time.Second)
		if reqs := llm.Requests()[reqStart:]; len(reqs) == 0 {
			t.Errorf("fork before_compaction_1 clamp check sent no wire request")
		} else if freshTool, ok := findWireToolMessage(decodeWireMessages(t, reqs[0].Body), "call_fork_fresh"); !ok || !strings.Contains(freshTool, "TAIL_BETA_START") || !strings.Contains(freshTool, "TAIL_BETA_END") {
			t.Errorf("fork before_compaction_1 unclamped masked_up_to_seq falsely masked child tool output at seq=%d", seqPreCompact+3)
		}
		trackCalls(reqStart, preFork.ID, "main")

		type forkCase struct {
			name        string
			upToSeq     int64
			mustContain []string
			mustOmit    []string
		}
		forkCases := []forkCase{
			{
				name:        "between_compaction_1_and_2",
				upToSeq:     seqBetweenCompactions,
				mustContain: []string{"COMPACTION_SUMMARY_V1", "MID_CANARY_BETWEEN_COMPACTIONS"},
				mustOmit:    []string{"DELTA_BEFORE_C2", "COMPACTION_SUMMARY_V2", "POST_C2_SECRET_CANARY"},
			},
			{
				name:        "after_compaction_2",
				upToSeq:     seqAfterC2,
				mustContain: []string{"COMPACTION_SUMMARY_V2", "POST_C2_SECRET_CANARY"},
				mustOmit:    []string{"MID_GAMMA_START"},
			},
		}
		if cut1 > 0 {
			forkCases = append(forkCases, forkCase{
				name:        "exact_cut_1",
				upToSeq:     cut1,
				mustContain: []string{"COMPACTION_SUMMARY_V1"},
				mustOmit:    []string{"EARLY_ALPHA_START", "BETA_BEFORE_C1", "COMPACTION_SUMMARY_V2", "MID_CANARY_BETWEEN_COMPACTIONS", "POST_C2_SECRET_CANARY"},
			})
		}
		if cut2 > 0 {
			forkCases = append(forkCases, forkCase{
				name:        "exact_cut_2",
				upToSeq:     cut2,
				mustContain: []string{"COMPACTION_SUMMARY_V2"},
				mustOmit:    []string{"MID_GAMMA_START", "DELTA_BEFORE_C2", "TAIL_C2_CANARY", "POST_C2_SECRET_CANARY"},
			})
		}
		for _, fc := range forkCases {
			var forked struct {
				ID string `json:"id"`
			}
			if st, raw := srv.DoJSON(t, http.MethodPost, "/api/sessions/"+sessID+"/fork", map[string]any{"up_to_seq": fc.upToSeq}, &forked); st != http.StatusCreated || forked.ID == "" {
				t.Fatalf("fork %s at seq=%d failed: status=%d body=%s", fc.name, fc.upToSeq, st, string(raw))
			}
			reqStart = len(llm.Requests())
			llm.Enqueue(harness.ScriptStep{Text: "Fork reply " + fc.name, PromptTokens: 1200})
			_, _ = srv.SendAndWaitRun(t, forked.ID, "verify fork "+fc.name, 20*time.Second)
			if reqs := llm.Requests()[reqStart:]; len(reqs) == 0 {
				t.Errorf("fork %s sent no wire request", fc.name)
			} else {
				text := wireAllMessageText(decodeWireMessages(t, reqs[0].Body))
				assertContainsAll(t, "fork "+fc.name, text, fc.mustContain...)
				assertOmitsAll(t, "fork "+fc.name, text, fc.mustOmit...)
			}
			trackCalls(reqStart, forked.ID, "main")
		}

		reqStart = len(llm.Requests())
		llm.Enqueue(harness.ScriptStep{Text: "## Handoff\nHANDOFF_CARRY_OVER_VERIFIED_2D", PromptTokens: 1300})
		var handoff struct {
			Session        *harness.SessionDTO `json:"session"`
			HandoffSummary string              `json:"handoff_summary"`
			Usage          *usageDTO           `json:"usage"`
			Cost           *costDTO            `json:"cost"`
		}
		if st, raw := srv.DoJSON(t, http.MethodPost, "/api/sessions/"+sessID+"/handoff", map[string]any{}, &handoff); st != http.StatusCreated {
			llm.ClearPending()
			t.Errorf("POST /api/sessions/{id}/handoff status=%d body=%s, want 201 Created (Slice 2D gap)", st, string(raw))
		} else if handoff.Session == nil || handoff.Session.ID == "" || handoff.Session.ID == sessID ||
			handoff.Session.ParentSessionID != sessID || handoff.Session.ForkedUpToSeq != 0 ||
			!strings.Contains(handoff.HandoffSummary, "HANDOFF_CARRY_OVER_VERIFIED_2D") {
			t.Errorf("handoff response violates nested Q6 contract: %s", string(raw))
		} else {
			assertUnknownCostAndUsage(t, "POST /handoff", handoff.Usage, handoff.Cost)
			if reqs := llm.Requests()[reqStart:]; len(reqs) == 0 {
				t.Errorf("POST /handoff did not invoke summary model")
			} else {
				hText := wireAllMessageText(decodeWireMessages(t, reqs[0].Body))
				assertContainsAll(t, "handoff summary input", hText, "COMPACTION_SUMMARY_V2", "POST_C2_SECRET_CANARY")
			}
			cid := handoff.Session.ID
			trackCalls(reqStart, sessID, "handoff")
			childSess := srv.GetSession(t, cid)
			if childSess.ID != cid || childSess.ParentSessionID != sessID || childSess.ForkedUpToSeq != 0 {
				t.Errorf("handoff child GET /api/sessions/%s = %+v, want parent=%s forked_up_to_seq=0", cid, childSess, sessID)
			}
			childMsgs := srv.ListMessages(t, cid)
			if len(childMsgs) == 0 || childMsgs[0].Role != "user" || !bytes.Contains(childMsgs[0].Content, []byte("HANDOFF_CARRY_OVER_VERIFIED_2D")) {
				t.Errorf("handoff child %s missing user first message with handoff summary", cid)
			} else {
				syn, _ := childMsgs[0].Metadata["synthetic"].(bool)
				src, _ := childMsgs[0].Metadata["source"].(string)
				parentMeta, _ := childMsgs[0].Metadata["parent_session_id"].(string)
				if !syn || src != "handoff" || parentMeta != sessID {
					t.Errorf("handoff first message metadata=%v, want synthetic=true source=handoff parent_session_id=%s", childMsgs[0].Metadata, sessID)
				}
			}
			var ws struct {
				Bound    bool   `json:"bound"`
				DirReady bool   `json:"dir_ready"`
				RootPath string `json:"root_path"`
			}
			if st, raw := srv.DoJSON(t, http.MethodGet, "/api/sessions/"+cid+"/workspace", nil, &ws); st != http.StatusOK || !ws.Bound || !ws.DirReady || !sameCleanPath(ws.RootPath, home.WorkDir) {
				t.Errorf("handoff child workspace status=%d got=%+v want bound root=%s body=%s", st, ws, home.WorkDir, string(raw))
			}

			reqStart = len(llm.Requests())
			llm.Enqueue(
				harness.ScriptStep{ToolCalls: []harness.MockToolCall{
					{ID: "call_handoff_ws", Name: "read", Args: map[string]any{"path": "handoff_ws.txt"}},
					{ID: "call_handoff_blob", Name: "read", Args: map[string]any{"path": "blob://" + acts1[0].ID, "offset": 1, "limit": 20}},
				}, PromptTokens: 900},
				harness.ScriptStep{Text: "Handoff child confirmed.", PromptTokens: 950},
			)
			hRun, hActs := srv.SendAndWaitRun(t, cid, "continue in handoff child, read handoff_ws.txt and parent blob", 20*time.Second)
			if hRun.Status != "completed" || len(hActs) != 2 {
				t.Errorf("handoff child verification run failed: run=%+v actions=%d", hRun, len(hActs))
			} else {
				if hActs[0].ResultIsError || !strings.Contains(hActs[0].ResultContent, "HANDOFF_WORKSPACE_INHERITED_OK") {
					t.Errorf("handoff child workspace read failed: %+v", hActs[0])
				}
				if hActs[1].ResultIsError || !strings.Contains(hActs[1].ResultContent, "EARLY_ALPHA_START") {
					t.Errorf("handoff child cross-handoff parent blob read failed: %+v", hActs[1])
				}
			}
			if reqs := llm.Requests()[reqStart:]; len(reqs) == 0 || !bytes.Contains(reqs[0].Body, []byte("HANDOFF_CARRY_OVER_VERIFIED_2D")) {
				t.Errorf("handoff child wire request missing handoff summary")
			}
			trackCalls(reqStart, cid, "main")
		}

		allLogs := ""
		assertTelemetrySetting(t, srv, http.MethodGet, nil, true, "default GET")
		if assertTelemetrySetting(t, srv, http.MethodPatch, map[string]any{"detail_capture_enabled": false}, false, "PATCH false") {
			assertTelemetrySetting(t, srv, http.MethodGet, nil, false, "GET after PATCH false")

			allLogs += srv.Logs()
			srv.Stop()
			countsBeforeOff := readTelemetryTableCounts(t, home.HomeDir)
			srv = harness.StartServer(t, home)
			assertTelemetrySetting(t, srv, http.MethodGet, nil, false, "GET after restart while disabled")

			reqStart = len(llm.Requests())
			llm.Enqueue(harness.ScriptStep{Text: "Capture disabled turn completed.", PromptTokens: 1000})
			runOff, _ := srv.SendAndWaitRun(t, sessID, offTurnCanary+" with probe "+bodySecretProbe, 20*time.Second)
			if runOff.Status != "completed" || len(llm.Requests()) != reqStart+1 {
				t.Errorf("telemetry-disabled turn status=%s reqs=%d, want completed and 1 wire call", runOff.Status, len(llm.Requests())-reqStart)
			}
			if countsAfterOff := readTelemetryTableCounts(t, home.HomeDir); countsAfterOff != countsBeforeOff {
				t.Errorf("telemetry tables grew while detail_capture_enabled=false: before=%+v after=%+v", countsBeforeOff, countsAfterOff)
			}

			if assertTelemetrySetting(t, srv, http.MethodPatch, map[string]any{"detail_capture_enabled": true}, true, "PATCH true") &&
				assertTelemetrySetting(t, srv, http.MethodGet, nil, true, "GET after PATCH true") {
				reqStart = len(llm.Requests())
				llm.Enqueue(harness.ScriptStep{Text: "Capture re-enabled turn completed.", PromptTokens: 1000})
				runOn, _ := srv.SendAndWaitRun(t, emptySessID, "TELEMETRY_REENABLED_CAPTURED_CANARY with probe "+bodySecretProbe, 20*time.Second)
				if runOn.Status != "completed" {
					t.Errorf("telemetry-reenabled turn status=%s, want completed", runOn.Status)
				}
				trackCalls(reqStart, emptySessID, "main")
			}
		}

		llm.AssertDrained(t)
		srv.Stop()
		allLogs += srv.Logs()
		verifyTelemetryFullReconstruction(t, home.HomeDir, home.APIKey, bodySecretProbe, offTurnCanary, capturedReqs, expectedCalls)
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, allLogs)
	})
}

func drainSSEUntilRunsFinished(t *testing.T, frames <-chan harness.SSEEvent, errCh <-chan error, wantRuns map[string]bool, timeout time.Duration) []harness.SSEEvent {
	t.Helper()
	var out []harness.SSEEvent
	remaining := len(wantRuns)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for remaining > 0 {
		select {
		case ev := <-frames:
			out = append(out, ev)
			if ev.Event == "run.finished" {
				var env struct {
					RunID string `json:"run_id"`
					Data  struct {
						RunID string `json:"run_id"`
					} `json:"data"`
				}
				if json.Unmarshal([]byte(ev.Data), &env) == nil {
					rid := env.RunID
					if rid == "" {
						rid = env.Data.RunID
					}
					if wantRuns[rid] {
						delete(wantRuns, rid)
						remaining--
					}
				}
			}
		case err := <-errCh:
			t.Errorf("SSE stream ended before receiving all run.finished events: %v", err)
			return out
		case <-timer.C:
			t.Errorf("timed out waiting for SSE run.finished events (%d remaining)", remaining)
			return out
		}
	}
	return out
}

func extractSSEUserMessageMetadata(frames []harness.SSEEvent) map[int64]map[string]any {
	out := map[int64]map[string]any{}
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
		if json.Unmarshal([]byte(f.Data), &env) == nil && env.Data.Role == "user" {
			out[env.Data.Seq] = env.Data.Metadata
		}
	}
	return out
}

func readUserMessageMetadataFromDB(t *testing.T, homeDir, sessionID string) map[int64]map[string]any {
	t.Helper()
	db := harness.OpenStateDBReadOnly(t, homeDir)
	rows, err := db.Query(`SELECT seq, metadata_json FROM messages WHERE session_id = ? AND role = 'user' ORDER BY seq ASC`, sessionID)
	if err != nil {
		t.Fatalf("query user messages from sqlite: %v", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]map[string]any{}
	for rows.Next() {
		var seq int64
		var raw string
		if err := rows.Scan(&seq, &raw); err != nil {
			t.Fatalf("scan user message metadata: %v", err)
		}
		var meta map[string]any
		if err := json.Unmarshal([]byte(raw), &meta); err != nil {
			t.Fatalf("unmarshal metadata_json seq=%d: %v", seq, err)
		}
		out[seq] = meta
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate user messages: %v", err)
	}
	return out
}

func assertMessageSourceContract(t *testing.T, label string, meta map[string]any, wantSynth bool, allowedSrc, forbiddenSrc []string) {
	t.Helper()
	syn, _ := meta["synthetic"].(bool)
	src, _ := meta["source"].(string)
	if wantSynth {
		if !syn || !slices.Contains(allowedSrc, src) {
			t.Errorf("%s: want synthetic=true and source in %v, got metadata=%v (#204 gap)", label, allowedSrc, meta)
		}
		return
	}
	if syn {
		t.Errorf("%s: non-synthetic message must not set synthetic=true: metadata=%v", label, meta)
	}
	if slices.Contains(forbiddenSrc, src) {
		t.Errorf("%s: non-synthetic message must not use internal source %q: metadata=%v", label, src, meta)
	}
}

func produceExactActionOutput(t *testing.T, srv *harness.Server, llm *harness.MockLLM, sessID string, home *harness.Home, targetBytes int) (harness.ActionDTO, []byte) {
	t.Helper()
	fileName := fmt.Sprintf("exact_%d.txt", targetBytes)
	curLen := max(240, targetBytes-220)
	writeWorkFile(t, home.WorkDir, fileName, buildExactPayload(targetBytes, curLen))
	seenLens := map[int]int{curLen: 1}
	for attempt := 0; attempt < 8; attempt++ {
		llm.Enqueue(
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: fmt.Sprintf("call_%d_%d", targetBytes, attempt), Name: "bash", Args: map[string]any{"command": "sh -c 'sleep 0.03 && cat " + fileName + "'"}}}},
			harness.ScriptStep{Text: fmt.Sprintf("Captured %d.", targetBytes)},
		)
		run, acts := srv.SendAndWaitRun(t, sessID, fmt.Sprintf("produce %d bytes attempt %d", targetBytes, attempt), 20*time.Second)
		if run.Status != "completed" || len(acts) != 1 {
			t.Fatalf("produce %d bytes run=%s actions=%d", targetBytes, run.Status, len(acts))
		}
		orig := readPersistedActionOutput(t, home.HomeDir, acts[0])
		delta := targetBytes - len(orig)
		if delta == 0 {
			return acts[0], orig
		}
		// Recalibrate by exact delta; hold length once on +-1B oscillation from duration_ms digit-width jitter.
		nextLen := curLen + delta
		if nextLen < 64 {
			t.Fatalf("calibrated payload length %d too small for target %d", nextLen, targetBytes)
		}
		if (delta == 1 || delta == -1) && seenLens[nextLen] > 0 && seenLens[curLen] < 2 {
			nextLen = curLen
		}
		curLen = nextLen
		seenLens[curLen]++
		writeWorkFile(t, home.WorkDir, fileName, buildExactPayload(targetBytes, curLen))
	}
	t.Fatalf("failed to converge exact persisted action output size=%d after 8 attempts", targetBytes)
	return harness.ActionDTO{}, nil
}

func buildExactPayload(tag, totalBytes int) string {
	head := fmt.Sprintf("HEAD_%d\n", tag)
	tail := fmt.Sprintf("TAIL_%d\n", tag)
	midLen := totalBytes - len(head) - len(tail)
	if midLen <= 0 {
		return strings.Repeat("x", totalBytes)
	}
	const line = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcde\n"
	var b strings.Builder
	b.Grow(totalBytes)
	b.WriteString(head)
	for b.Len()+len(line) <= len(head)+midLen {
		b.WriteString(line)
	}
	rem := len(head) + midLen - b.Len()
	if rem > 0 {
		if rem == 1 {
			b.WriteByte('\n')
		} else {
			b.WriteString(strings.Repeat("a", rem-1))
			b.WriteByte('\n')
		}
	}
	b.WriteString(tail)
	return b.String()
}

func readPersistedActionOutput(t *testing.T, homeDir string, act harness.ActionDTO) []byte {
	t.Helper()
	db := harness.OpenStateDBReadOnly(t, homeDir)
	var content, blobPath string
	if err := db.QueryRow(`SELECT result_content, blob_path FROM actions WHERE id = ?`, act.ID).Scan(&content, &blobPath); err != nil {
		t.Fatalf("query persisted action %s: %v", act.ID, err)
	}
	if blobPath == "" {
		return []byte(content)
	}
	if content != "" {
		t.Errorf("externalized action %s unexpectedly retained non-empty result_content", act.ID)
	}
	//nolint:gosec // Path is constrained strictly to test-owned blobs directory.
	raw, err := os.ReadFile(filepath.Join(homeDir, "blobs", blobPath))
	if err != nil {
		t.Fatalf("read externalized blob %s: %v", blobPath, err)
	}
	return raw
}

func verifyPaginatedBlobReassembly(t *testing.T, srv *harness.Server, llm *harness.MockLLM, sessID, actionID string, orig []byte, label string) {
	t.Helper()
	var pages []string
	offset := 1
	for step := 0; step < 30; step++ {
		llm.Enqueue(
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{
				ID:   fmt.Sprintf("call_blob_%s_%d", label, step),
				Name: "read",
				Args: map[string]any{"path": "blob://" + actionID, "offset": offset},
			}}},
			harness.ScriptStep{Text: "Read blob page."},
		)
		_, acts := srv.SendAndWaitRun(t, sessID, fmt.Sprintf("read %s offset %d", label, offset), 20*time.Second)
		if len(acts) != 1 {
			t.Fatalf("%s offset=%d: expected 1 read action, got %d", label, offset, len(acts))
		}
		if acts[0].ResultIsError {
			t.Errorf("%s offset=%d: read(blob://%s) failed: %s", label, offset, actionID, acts[0].ResultContent)
			return
		}
		_, body, ok := strings.Cut(acts[0].ResultContent, "\n---\n")
		if !ok {
			t.Errorf("%s offset=%d: read output missing --- delimiter: %q", label, offset, acts[0].ResultContent)
			return
		}
		pages = append(pages, body)
		if acts[0].ResultMetadata["truncated"] != "true" {
			break
		}
		nextStr := acts[0].ResultMetadata["next_offset"]
		nextOff, err := strconv.Atoi(nextStr)
		if err != nil || nextOff <= offset {
			t.Errorf("%s offset=%d: invalid next_offset=%q", label, offset, nextStr)
			return
		}
		offset = nextOff
	}
	if len(pages) < 2 {
		t.Errorf("%s: expected multi-page blob read (>48KiB), got %d page(s)", label, len(pages))
	}
	reassembled := strings.Join(pages, "\n")
	want := string(bytes.TrimSuffix(orig, []byte("\n")))
	if reassembled != want {
		t.Errorf("%s: reassembled blob length=%d mismatch persisted original length=%d", label, len(reassembled), len(want))
	}
}

type dbMessageRow struct {
	ID, RunID, Role, ContentJSON, Provider, WireAPI, Model, ThinkingLevel, StopReason, ErrorMessage, CostStatus, MetadataJSON, CreatedAt string
	Seq                                                                                                                                  int64
	StepNo                                                                                                                               int
	UsageJSON                                                                                                                            sql.NullString
	CostUSD                                                                                                                              sql.NullFloat64
}

func snapshotMessagesFromDB(t *testing.T, homeDir, sessionID string) []dbMessageRow {
	t.Helper()
	db := harness.OpenStateDBReadOnly(t, homeDir)
	rows, err := db.Query(
		`SELECT id, seq, COALESCE(run_id, ''), step_no, role, content_json, provider, wire_api, model,
		        thinking_level, stop_reason, error_message, usage_json, cost_usd, cost_status, metadata_json, created_at
		 FROM messages WHERE session_id = ? ORDER BY seq ASC`,
		sessionID,
	)
	if err != nil {
		t.Fatalf("snapshot messages from sqlite: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []dbMessageRow
	for rows.Next() {
		var r dbMessageRow
		if err := rows.Scan(
			&r.ID, &r.Seq, &r.RunID, &r.StepNo, &r.Role, &r.ContentJSON, &r.Provider, &r.WireAPI, &r.Model,
			&r.ThinkingLevel, &r.StopReason, &r.ErrorMessage, &r.UsageJSON, &r.CostUSD, &r.CostStatus, &r.MetadataJSON, &r.CreatedAt,
		); err != nil {
			t.Fatalf("scan message snapshot row: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate message snapshot rows: %v", err)
	}
	return out
}

func assertMessagesDBPrefixImmutable(t *testing.T, before, after []dbMessageRow) {
	t.Helper()
	if len(after) < len(before) {
		t.Errorf("messages table shrank after compact: before=%d after=%d", len(before), len(after))
		return
	}
	for i := range before {
		if before[i] != after[i] {
			t.Errorf("immutable sqlite message row seq=%d mutated after compact:\nbefore=%+v\nafter=%+v", before[i].Seq, before[i], after[i])
		}
	}
}

func findToolUseSeq(t *testing.T, msgs []harness.MessageDTO) int64 {
	t.Helper()
	for _, m := range msgs {
		if m.Role == "assistant" && bytes.Contains(m.Content, []byte(`"tool_use"`)) {
			return m.Seq
		}
	}
	t.Fatalf("no assistant tool_use message found in history")
	return 0
}

type expectedTelemetryCall struct {
	SessionID string
	Purpose   string
}

func verifyTelemetryFullReconstruction(
	t *testing.T,
	homeDir, apiKey, bodySecret, forbiddenCanary string,
	wireReqs []harness.RecordedRequest,
	expected []expectedTelemetryCall,
) {
	t.Helper()
	db := harness.OpenStateDBReadOnly(t, homeDir)
	for _, tbl := range []string{"telemetry_wire_calls", "telemetry_manifest_blocks", "telemetry_content_chunks"} {
		var name string
		if err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, tbl).Scan(&name); err != nil {
			t.Errorf("telemetry table %s missing in state.db (Slice 2D gap): %v", tbl, err)
			return
		}
	}

	assertTelemetryTablesClean(t, db, bodySecret, forbiddenCanary)

	rows, err := db.Query(
		`SELECT id, capture_seq, session_id, run_id, purpose, headers_json, redaction_notes_json,
		        body_suffix, body_sha256, body_bytes, dedup_reused_blocks
		 FROM telemetry_wire_calls ORDER BY capture_seq ASC`,
	)
	if err != nil {
		t.Errorf("query telemetry_wire_calls: %v", err)
		return
	}
	defer func() { _ = rows.Close() }()

	type callRow struct {
		id, sessionID, runID, purpose, headersJSON, notesJSON, bodySHA string
		captureSeq                                                     int64
		bodySuffix                                                     []byte
		bodyBytes, dedupReused                                         int
	}
	var calls []callRow
	for rows.Next() {
		var c callRow
		if err := rows.Scan(&c.id, &c.captureSeq, &c.sessionID, &c.runID, &c.purpose, &c.headersJSON, &c.notesJSON, &c.bodySuffix, &c.bodySHA, &c.bodyBytes, &c.dedupReused); err != nil {
			t.Errorf("scan telemetry_wire_calls: %v", err)
			return
		}
		calls = append(calls, c)
	}
	if err := rows.Err(); err != nil {
		t.Errorf("iterate telemetry_wire_calls: %v", err)
		return
	}
	if len(calls) != len(wireReqs) {
		t.Errorf("telemetry_wire_calls count=%d, want exact wire request count=%d", len(calls), len(wireReqs))
		return
	}

	totalDedupReused := 0
	for i, c := range calls {
		totalDedupReused += c.dedupReused
		if i < len(expected) {
			if c.sessionID != expected[i].SessionID {
				t.Errorf("call[%d] session_id=%q, want %q", i, c.sessionID, expected[i].SessionID)
			}
			if c.purpose != expected[i].Purpose {
				t.Errorf("call[%d] purpose=%q, want %q", i, c.purpose, expected[i].Purpose)
			}
		}
		if strings.Contains(c.headersJSON, apiKey) {
			t.Errorf("call[%d] headers_json leaked plaintext API key", i)
		}
		if !strings.Contains(strings.ToLower(c.notesJSON), "authorization") {
			t.Errorf("call[%d] redaction_notes_json missing Authorization redaction note: %s", i, c.notesJSON)
		}

		reconstructed := reconstructWireCallBody(t, db, c.id, c.bodySuffix, c.bodyBytes, c.bodySHA)
		hasBodySecret := bodySecret != "" && bytes.Contains(wireReqs[i].Body, []byte(bodySecret))
		wantBody := wireReqs[i].Body
		if hasBodySecret {
			if bytes.Contains(reconstructed, []byte(bodySecret)) {
				t.Errorf("call[%d] reconstructed telemetry body leaked sensitive token %q", i, bodySecret)
			}
			if !strings.Contains(strings.ToLower(c.notesJSON), "body") {
				t.Errorf("call[%d] redaction_notes_json missing body redaction note for sensitive token: %s", i, c.notesJSON)
			}
			wantBody = bytes.ReplaceAll(wireReqs[i].Body, []byte(bodySecret), []byte("[REDACTED]"))
		}
		if !bytes.Equal(reconstructed, wantBody) {
			t.Errorf("call[%d] reconstructed body (%dB) != expected sanitized wire request (%dB)", i, len(reconstructed), len(wantBody))
		}
	}
	var sharedHashes int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM (SELECT content_hash FROM telemetry_manifest_blocks GROUP BY content_hash HAVING COUNT(DISTINCT call_id) > 1)`,
	).Scan(&sharedHashes); err != nil {
		t.Errorf("query cross-call dedup hashes: %v", err)
	} else if totalDedupReused == 0 || sharedHashes == 0 {
		t.Errorf("expected real cross-call chunk deduplication (dedup_reused_blocks=%d shared_hashes=%d)", totalDedupReused, sharedHashes)
	}
}

func reconstructWireCallBody(t *testing.T, db *sql.DB, callID string, bodySuffix []byte, wantBytes int, wantSHA string) []byte {
	t.Helper()
	rows, err := db.Query(
		`SELECT b.ordinal, b.content_hash, b.byte_size, b.prefix_bytes, c.body
		 FROM telemetry_manifest_blocks b
		 LEFT JOIN telemetry_content_chunks c ON c.sha256 = b.content_hash
		 WHERE b.call_id = ?
		 ORDER BY b.ordinal ASC`,
		callID,
	)
	if err != nil {
		t.Fatalf("query manifest blocks for %s: %v", callID, err)
	}
	defer func() { _ = rows.Close() }()

	var buf bytes.Buffer
	blockCount := 0
	for rows.Next() {
		var (
			ordinal    int
			hash       string
			byteSize   int
			prefix     []byte
			chunkBytes []byte
		)
		if err := rows.Scan(&ordinal, &hash, &byteSize, &prefix, &chunkBytes); err != nil {
			t.Fatalf("scan manifest block for %s: %v", callID, err)
		}
		blockCount++
		if chunkBytes == nil {
			t.Errorf("call %s block %d missing chunk %s", callID, ordinal, hash)
			return nil
		}
		sum := sha256.Sum256(chunkBytes)
		if len(chunkBytes) != byteSize || hex.EncodeToString(sum[:]) != hash {
			t.Errorf("call %s block %d chunk integrity mismatch (len=%d want=%d)", callID, ordinal, len(chunkBytes), byteSize)
			return nil
		}
		buf.Write(prefix)
		buf.Write(chunkBytes)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate manifest blocks for %s: %v", callID, err)
	}
	if blockCount == 0 {
		t.Errorf("call %s has 0 manifest blocks", callID)
	}
	buf.Write(bodySuffix)
	out := buf.Bytes()
	sum := sha256.Sum256(out)
	if len(out) != wantBytes || hex.EncodeToString(sum[:]) != wantSHA {
		t.Errorf("call %s reconstructed digest/size mismatch (len=%d want=%d sha=%s want=%s)", callID, len(out), wantBytes, hex.EncodeToString(sum[:]), wantSHA)
	}
	return out
}

type usageDTO struct {
	UncachedInputTokens int64 `json:"uncached_input_tokens"`
	CacheReadTokens     int64 `json:"cache_read_tokens"`
	CacheWriteTokens    int64 `json:"cache_write_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
}

type costDTO struct {
	CostUSD *float64 `json:"cost_usd"`
	Status  string   `json:"status"`
}

type compactResponse struct {
	Compacted  *bool  `json:"compacted"`
	Reason     string `json:"reason"`
	Compaction *struct {
		ID      string `json:"id"`
		UpToSeq int64  `json:"up_to_seq"`
	} `json:"compaction"`
	BeforeTokens int64     `json:"before_tokens"`
	AfterTokens  int64     `json:"after_tokens"`
	Usage        *usageDTO `json:"usage"`
	Cost         *costDTO  `json:"cost"`
}

func runManualCompact(t *testing.T, srv *harness.Server, llm *harness.MockLLM, sessID, label, summary string, promptTokens int) int64 {
	t.Helper()
	reqStart := len(llm.Requests())
	llm.Enqueue(harness.ScriptStep{Text: summary, PromptTokens: promptTokens})
	var resp compactResponse
	st, raw := srv.DoJSON(t, http.MethodPost, "/api/sessions/"+sessID+"/compact", map[string]any{}, &resp)
	if st != http.StatusOK {
		llm.ClearPending()
		t.Errorf("%s POST /compact status=%d body=%s, want 200 OK (Slice 2D gap)", label, st, string(raw))
		return 0
	}
	if len(llm.Requests()) == reqStart {
		llm.ClearPending()
		t.Errorf("%s POST /compact returned 200 without invoking summary model", label)
		return 0
	}
	if resp.Compacted == nil || !*resp.Compacted || resp.Compaction == nil || resp.Compaction.ID == "" ||
		resp.Compaction.UpToSeq <= 0 || resp.BeforeTokens <= 0 || resp.AfterTokens <= 0 || resp.AfterTokens >= resp.BeforeTokens {
		t.Errorf("%s POST /compact response violates Q6 contract (want compacted=true, cut>0, 0<after<before): %s", label, string(raw))
		return 0
	}
	assertUnknownCostAndUsage(t, label+" POST /compact", resp.Usage, resp.Cost)
	return resp.Compaction.UpToSeq
}

func assertUnknownCostAndUsage(t *testing.T, label string, usage *usageDTO, cost *costDTO) {
	t.Helper()
	if usage == nil || (usage.UncachedInputTokens+usage.CacheReadTokens+usage.CacheWriteTokens) <= 0 || usage.OutputTokens <= 0 {
		t.Errorf("%s invalid usage=%+v, want positive input and output tokens", label, usage)
	}
	if cost == nil || cost.Status != "unknown" || cost.CostUSD != nil {
		t.Errorf("%s invalid cost=%+v, want status=unknown and cost_usd=null", label, cost)
	}
}

type wireChatMessage struct {
	Role       string          `json:"role"`
	ToolCallID string          `json:"tool_call_id"`
	Content    json.RawMessage `json:"content"`
}

func decodeWireMessages(t *testing.T, body []byte) []wireChatMessage {
	t.Helper()
	var req struct {
		Messages []wireChatMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decode wire request messages: %v", err)
	}
	return req.Messages
}

func wireMessageText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil && len(parts) > 0 {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p.Text)
		}
		return b.String()
	}
	return string(raw)
}

func wireAllMessageText(msgs []wireChatMessage) string {
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(wireMessageText(m.Content))
		b.WriteByte('\n')
	}
	return b.String()
}

func findWireToolMessage(msgs []wireChatMessage, toolCallID string) (string, bool) {
	for _, m := range msgs {
		if m.Role == "tool" && m.ToolCallID == toolCallID {
			return wireMessageText(m.Content), true
		}
	}
	return "", false
}

func assertToolMaskedNoPreview(t *testing.T, label string, msgs []wireChatMessage, toolCallID, actionID string, forbidden ...string) {
	t.Helper()
	content, ok := findWireToolMessage(msgs, toolCallID)
	if !ok {
		t.Errorf("%s: missing tool message for tool_call_id=%q", label, toolCallID)
		return
	}
	assertContainsAll(t, label, content, "blob://"+actionID, "status=ok")
	assertOmitsAll(t, label, content, forbidden...)
}

func assertContainsAll(t *testing.T, label, text string, tokens ...string) {
	t.Helper()
	for _, tok := range tokens {
		if !strings.Contains(text, tok) {
			t.Errorf("%s missing expected token %q", label, tok)
		}
	}
}

func assertOmitsAll(t *testing.T, label, text string, tokens ...string) {
	t.Helper()
	for _, tok := range tokens {
		if strings.Contains(text, tok) {
			t.Errorf("%s unexpectedly contained forbidden token %q", label, tok)
		}
	}
}

func assertTelemetrySetting(t *testing.T, srv *harness.Server, method string, body any, want bool, label string) bool {
	t.Helper()
	var resp struct {
		DetailCaptureEnabled *bool `json:"detail_capture_enabled"`
	}
	st, raw := srv.DoJSON(t, method, "/api/telemetry/settings", body, &resp)
	if st != http.StatusOK || resp.DetailCaptureEnabled == nil || *resp.DetailCaptureEnabled != want {
		t.Errorf("%s /api/telemetry/settings status=%d enabled=%v body=%s, want 200 detail_capture_enabled=%v", label, st, resp.DetailCaptureEnabled, string(raw), want)
		return false
	}
	return true
}

type telemetryTableCounts struct {
	Calls, Blocks, Chunks int
}

func readTelemetryTableCounts(t *testing.T, homeDir string) telemetryTableCounts {
	t.Helper()
	db := harness.OpenStateDBReadOnly(t, homeDir)
	var c telemetryTableCounts
	for _, item := range []struct {
		tbl string
		dst *int
	}{
		{"telemetry_wire_calls", &c.Calls},
		{"telemetry_manifest_blocks", &c.Blocks},
		{"telemetry_content_chunks", &c.Chunks},
	} {
		//nolint:gosec // Table names are fixed compile-time telemetry constants.
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + item.tbl).Scan(item.dst); err != nil {
			t.Errorf("count %s: %v", item.tbl, err)
		}
	}
	return c
}

func assertTelemetryTablesClean(t *testing.T, db *sql.DB, forbidden ...string) {
	t.Helper()
	for _, tbl := range []string{"telemetry_wire_calls", "telemetry_manifest_blocks", "telemetry_content_chunks"} {
		scanTelemetryTableForForbidden(t, db, tbl, forbidden)
	}
}

func scanTelemetryTableForForbidden(t *testing.T, db *sql.DB, tbl string, forbidden []string) {
	t.Helper()
	//nolint:gosec // Table names are fixed compile-time telemetry constants.
	rows, err := db.Query(`SELECT * FROM ` + tbl)
	if err != nil {
		t.Errorf("scan %s: %v", tbl, err)
		return
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Errorf("columns %s: %v", tbl, err)
		return
	}
	vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			t.Errorf("scan row %s: %v", tbl, err)
			return
		}
		for i, v := range vals {
			var s string
			switch x := v.(type) {
			case string:
				s = x
			case []byte:
				s = string(x)
			default:
				continue
			}
			for _, tok := range forbidden {
				if tok != "" && strings.Contains(s, tok) {
					t.Errorf("telemetry table %s column %s leaked forbidden token %q", tbl, cols[i], tok)
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Errorf("iterate %s: %v", tbl, err)
	}
}

func sameCleanPath(a, b string) bool {
	norm := func(p string) string {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			p = resolved
		}
		return filepath.Clean(p)
	}
	return norm(a) == norm(b)
}

func writeWorkFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}
