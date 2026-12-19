package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/cli"
	"github.com/wax0629/eri/internal/server"
	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func seedRunModelsAndAuth(t *testing.T, home, baseURL string) {
	t.Helper()
	reg, err := model.OpenModelRegistry(filepath.Join(home, "models.json"))
	if err != nil {
		t.Fatalf("OpenModelRegistry: %v", err)
	}
	if err := reg.UpsertProvider("mock", testkit.ProviderCfg(
		"Mock",
		model.WireAPIOpenAICompletions,
		baseURL,
		testkit.ModelCfg("m1"),
	)); err != nil {
		t.Fatalf("UpsertProvider(mock): %v", err)
	}
	if err := reg.UpsertProvider("other", testkit.ProviderCfg(
		"Other",
		model.WireAPIOpenAICompletions,
		baseURL,
		testkit.ModelCfg("m2"),
	)); err != nil {
		t.Fatalf("UpsertProvider(other): %v", err)
	}
	auth, err := model.OpenAuthStore(filepath.Join(home, "auth.json"))
	if err != nil {
		t.Fatalf("OpenAuthStore: %v", err)
	}
	for _, prov := range []string{"mock", "other"} {
		if err := auth.SetCredential(prov, model.AuthCredential{
			Type: model.AuthTypeAPIKey,
			Key:  "sk-mock-cli-run-test",
		}); err != nil {
			t.Fatalf("SetCredential(%s): %v", prov, err)
		}
	}
}

func waitForRunServerEndpoint(t *testing.T, home string, doneCh <-chan int, stderr *syncBuffer) core.ServerEndpoint {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		ep, err := core.ReadServerEndpoint(home)
		if err == nil && ep.Addr != "" && ep.InstanceID != "" {
			return ep
		}
		select {
		case code := <-doneCh:
			t.Fatalf("serve exited prematurely with code %d before publishing server.json (stderr=%q)", code, stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for server.json in %s (stderr=%q)", home, stderr.String())
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func startServeInBackground(t *testing.T, home string) (context.CancelFunc, core.ServerEndpoint, <-chan int, *syncBuffer, *syncBuffer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr syncBuffer
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- cli.Run(ctx, []string{"serve", "--home", home, "--addr", "127.0.0.1:0"}, &stdout, &stderr)
	}()
	ep := waitForRunServerEndpoint(t, home, doneCh, &stderr)
	t.Cleanup(func() {
		cancel()
		select {
		case <-doneCh:
		case <-time.After(15 * time.Second):
		}
	})
	return cancel, ep, doneCh, &stdout, &stderr
}

func httpPostJSON[T any](t *testing.T, client *http.Client, url string, body any) (int, T) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("Marshal(%s): %v", url, err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("NewRequest(%s): %v", url, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out T
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode POST %s: %v", url, err)
	}
	return resp.StatusCode, out
}

func decodeNDJSONEvents(t *testing.T, raw string) []core.Event {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	events := make([]core.Event, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev core.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("decode NDJSON line %q: %v", line, err)
		}
		events = append(events, ev)
	}
	return events
}

func TestRunCLIArgsStdinAndHelp(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		args     []string
		stdin    string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		{name: "root help lists run", args: []string{"help"}, wantCode: 0, wantOut: "  run      "},
		{name: "run help flag", args: []string{"run", "--help"}, wantCode: 0, wantOut: "Usage:\n  eri run"},
		{name: "run short help", args: []string{"run", "-h"}, wantCode: 0, wantOut: "--session <id>"},
		{name: "unknown flag", args: []string{"run", "--nope", "hi"}, wantCode: 2, wantErr: "flag provided but not defined"},
		{name: "empty prompt and empty stdin", args: []string{"run"}, stdin: "", wantCode: 2, wantErr: "prompt must not be empty"},
		{name: "whitespace stdin", args: []string{"run"}, stdin: " \t\r\n ", wantCode: 2, wantErr: "prompt must not be empty"},
		{name: "dash prompt with empty stdin", args: []string{"run", "-"}, stdin: "", wantCode: 2, wantErr: "prompt must not be empty"},
		{name: "empty home flag", args: []string{"run", "--home", "   ", "hi"}, wantCode: 2, wantErr: "non-empty directory path"},
		{name: "home missing value before json", args: []string{"run", "--home", "--json", "hi"}, wantCode: 2, wantErr: "flag needs an argument"},
		{name: "empty session flag", args: []string{"run", "--session", " ", "hi"}, wantCode: 2, wantErr: "non-empty session ID"},
		{name: "session missing value before json", args: []string{"run", "--session", "--json", "hi"}, wantCode: 2, wantErr: "flag needs an argument"},
		{name: "empty project flag", args: []string{"run", "--project", " ", "hi"}, wantCode: 2, wantErr: "non-empty project ID"},
		{name: "empty model flag", args: []string{"run", "--model", " ", "hi"}, wantCode: 2, wantErr: "non-empty model reference"},
		{name: "malformed model slash", args: []string{"run", "--model", "mock/", "hi"}, wantCode: 2, wantErr: "<provider>/<model>"},
		{name: "model with whitespace", args: []string{"run", "--model", "mock m1", "hi"}, wantCode: 2, wantErr: "whitespace"},
		{name: "zero max-steps", args: []string{"run", "--max-steps", "0", "hi"}, wantCode: 2, wantErr: "positive integer"},
		{name: "negative max-steps", args: []string{"run", "--max-steps=-3", "hi"}, wantCode: 2, wantErr: "positive integer"},
		{name: "zero max-budget", args: []string{"run", "--max-budget", "0", "hi"}, wantCode: 2, wantErr: "positive finite USD"},
		{name: "negative max-budget", args: []string{"run", "--max-budget=-0.5", "hi"}, wantCode: 2, wantErr: "positive finite USD"},
		{name: "nan max-budget", args: []string{"run", "--max-budget", "NaN", "hi"}, wantCode: 2, wantErr: "positive finite USD"},
		{name: "inf max-budget", args: []string{"run", "--max-budget", "Inf", "hi"}, wantCode: 2, wantErr: "positive finite USD"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			code := cli.RunWithInput(context.Background(), tc.args, strings.NewReader(tc.stdin), &stdout, &stderr)
			if code != tc.wantCode {
				t.Fatalf("RunWithInput(%v) code = %d, want %d (stdout=%q stderr=%q)", tc.args, code, tc.wantCode, stdout.String(), stderr.String())
			}
			if tc.wantOut != "" && !strings.Contains(stdout.String(), tc.wantOut) {
				t.Fatalf("stdout = %q, want substring %q", stdout.String(), tc.wantOut)
			}
			if tc.wantErr != "" && !strings.Contains(stderr.String(), tc.wantErr) {
				t.Fatalf("stderr = %q, want substring %q", stderr.String(), tc.wantErr)
			}
		})
	}

	t.Run("stdin prompt, dash prompt, double dash, and interleaved flags", func(t *testing.T) {
		t.Parallel()
		var prompts []string
		var mu sync.Mutex
		mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Messages []struct {
					Role    string `json:"role"`
					Content any    `json:"content"`
				} `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if len(body.Messages) > 0 {
				mu.Lock()
				prompts = append(prompts, fmt.Sprint(body.Messages[len(body.Messages)-1].Content))
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}))
		defer mockLLM.Close()

		home := t.TempDir()
		seedRunModelsAndAuth(t, home, mockLLM.URL+"/v1")

		var out1, err1 bytes.Buffer
		if code := cli.RunWithInput(context.Background(), []string{"run", "--home", home, "--model", "mock/m1"}, strings.NewReader("from stdin"), &out1, &err1); code != 0 {
			t.Fatalf("stdin run failed: code=%d stderr=%q", code, err1.String())
		}
		if out1.String() != "ok\n" {
			t.Fatalf("stdout1 = %q, want %q", out1.String(), "ok\n")
		}

		var out2, err2 bytes.Buffer
		if code := cli.RunWithInput(context.Background(), []string{"run", "--home", home, "--model", "mock/m1", "-"}, strings.NewReader("from dash stdin"), &out2, &err2); code != 0 {
			t.Fatalf("dash stdin run failed: code=%d stderr=%q", code, err2.String())
		}

		unseededHome := filepath.Join(t.TempDir(), "unseeded")
		var out3, err3 bytes.Buffer
		if code := cli.RunWithInput(context.Background(), []string{"run", "--home", unseededHome, "--model", "mock/m1", "--", "-literal-dash"}, nil, &out3, &err3); code == 0 {
			t.Fatalf("expected non-zero exit when model is missing in unseeded home, got code 0")
		}
		var out4, err4 bytes.Buffer
		if code := cli.RunWithInput(context.Background(), []string{"run", "--home", home, "--model", "mock/m1", "--", "-literal-dash"}, nil, &out4, &err4); code != 0 {
			t.Fatalf("double-dash prompt failed: code=%d stderr=%q", code, err4.String())
		}

		var out5, err5 bytes.Buffer
		if code := cli.RunWithInput(context.Background(), []string{"run", "interleaved", "words", "--home", home, "--model", "mock/m1"}, nil, &out5, &err5); code != 0 {
			t.Fatalf("interleaved run failed: code=%d stderr=%q", code, err5.String())
		}

		mu.Lock()
		defer mu.Unlock()
		joined := strings.Join(prompts, "\n")
		for _, want := range []string{"from stdin", "from dash stdin", "-literal-dash", "interleaved words"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("prompts = %q, missing %q", joined, want)
			}
		}
	})
}

func TestRunModeAProxyFullLoop(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		requests []string
	)
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		turn := len(requests) + 1
		requests = append(requests, string(raw))
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"reply-\"}}]}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"%d\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", turn)
	}))
	defer mockLLM.Close()

	home := filepath.Join(t.TempDir(), "proxy-home")
	seedRunModelsAndAuth(t, home, mockLLM.URL+"/v1")

	cancelServe, ep, serveDone, _, serveErr := startServeInBackground(t, home)
	apiClient := &http.Client{Timeout: 3 * time.Second}

	// 1. New session via Mode A (does not touch scheduler lock).
	var out1, err1 bytes.Buffer
	code := cli.Run(context.Background(), []string{"run", "--home", home, "--model", "mock/m1", "first turn"}, &out1, &err1)
	if code != 0 {
		t.Fatalf("Mode A first run failed: code=%d stderr=%q", code, err1.String())
	}
	if out1.String() != "reply-1\n" {
		t.Fatalf("stdout1 = %q, want %q", out1.String(), "reply-1\n")
	}

	// Find created session ID via HTTP API.
	type sessPage struct {
		Items []struct {
			ID          string `json:"id"`
			ActiveModel string `json:"active_model"`
			Version     int64  `json:"version"`
		} `json:"items"`
	}
	_, sessions := httpGetJSON[sessPage](t, apiClient, "http://"+ep.Addr+"/api/sessions")
	if len(sessions.Items) != 1 || sessions.Items[0].ActiveModel != "mock/m1" {
		t.Fatalf("unexpected sessions after Mode A first run: %+v", sessions.Items)
	}
	sessID := sessions.Items[0].ID

	// 2. Continue --session with --json NDJSON output.
	var out2, err2 bytes.Buffer
	code = cli.Run(context.Background(), []string{"run", "--home", home, "--session", sessID, "--json", "second turn"}, &out2, &err2)
	if code != 0 {
		t.Fatalf("Mode A --session --json failed: code=%d stderr=%q", code, err2.String())
	}
	events := decodeNDJSONEvents(t, out2.String())
	var sawClaimed, sawStarted, sawStream, sawMsgAppended, sawFinished bool
	for _, ev := range events {
		if ev.SessionID != sessID {
			t.Fatalf("unexpected session_id %q in NDJSON event %+v, want %q", ev.SessionID, ev, sessID)
		}
		switch ev.Type {
		case core.EventInboxUpdated:
			var d core.InboxEventData
			if json.Unmarshal(ev.Data, &d) == nil && d.Status == store.InboxEventStatusClaimed && d.RunID != "" {
				sawClaimed = true
			}
		case core.EventRunStarted:
			sawStarted = true
		case core.EventStreamEvent:
			sawStream = true
		case core.EventMessageAppended:
			sawMsgAppended = true
		case core.EventRunFinished:
			var d core.RunEventData
			if json.Unmarshal(ev.Data, &d) == nil && d.Status == store.RunStatusCompleted {
				sawFinished = true
			}
		}
	}
	if !sawClaimed || !sawStarted || !sawStream || !sawMsgAppended || !sawFinished {
		t.Fatalf("missing expected NDJSON lifecycle events: claimed=%v started=%v stream=%v msg=%v finished=%v\nraw=%s",
			sawClaimed, sawStarted, sawStream, sawMsgAppended, sawFinished, out2.String())
	}

	// Verify second LLM call received prior history with structured roles and order.
	mu.Lock()
	if len(requests) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 LLM requests, got %d", len(requests))
	}
	secondReqRaw := requests[1]
	mu.Unlock()
	var secondReq struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(secondReqRaw), &secondReq); err != nil {
		t.Fatalf("decode second LLM request: %v (raw=%s)", err, secondReqRaw)
	}
	var nonSys []struct {
		Role string
		Text string
	}
	for _, m := range secondReq.Messages {
		if m.Role == "system" {
			continue
		}
		nonSys = append(nonSys, struct {
			Role string
			Text string
		}{Role: m.Role, Text: fmt.Sprint(m.Content)})
	}
	if len(nonSys) != 3 ||
		nonSys[0].Role != "user" || !strings.Contains(nonSys[0].Text, "first turn") ||
		nonSys[1].Role != "assistant" || !strings.Contains(nonSys[1].Text, "reply-1") ||
		nonSys[2].Role != "user" || !strings.Contains(nonSys[2].Text, "second turn") {
		t.Fatalf("unexpected second turn messages order/roles: %+v", nonSys)
	}

	// 3. Create project + new session with --project and bare --model, then verify --session --model semantics.
	type projResp struct {
		ID string `json:"id"`
	}
	projCode, proj := httpPostJSON[projResp](t, apiClient, "http://"+ep.Addr+"/api/projects", map[string]string{"name": "ProjA"})
	if projCode != http.StatusCreated || proj.ID == "" {
		t.Fatalf("create project failed: %d %+v", projCode, proj)
	}

	var out3, err3 bytes.Buffer
	if code := cli.Run(context.Background(), []string{"run", "--home", home, "--project", proj.ID, "--model", "m1", "project turn"}, &out3, &err3); code != 0 {
		t.Fatalf("Mode A --project run failed: code=%d stderr=%q", code, err3.String())
	}
	_, sessionsAfterProj := httpGetJSON[sessPage](t, apiClient, "http://"+ep.Addr+"/api/sessions?project_id="+proj.ID)
	if len(sessionsAfterProj.Items) != 1 || sessionsAfterProj.Items[0].ActiveModel != "mock/m1" {
		t.Fatalf("unexpected project session: %+v", sessionsAfterProj.Items)
	}
	projSessID := sessionsAfterProj.Items[0].ID
	origVersion := sessionsAfterProj.Items[0].Version

	// Matching bare --model on --session succeeds without mutating session version.
	var out4, err4 bytes.Buffer
	if code := cli.Run(context.Background(), []string{"run", "--home", home, "--session", projSessID, "--model", "m1", "same model"}, &out4, &err4); code != 0 {
		t.Fatalf("matching bare --model on --session failed: code=%d stderr=%q", code, err4.String())
	}

	// Conflicting --model on --session must fail non-zero without calling LLM or mutating session.
	mu.Lock()
	callsBeforeMismatch := len(requests)
	mu.Unlock()
	var out5, err5 bytes.Buffer
	if code := cli.Run(context.Background(), []string{"run", "--home", home, "--session", projSessID, "--model", "other/m2", "bad model"}, &out5, &err5); code == 0 {
		t.Fatalf("conflicting --model on --session unexpectedly succeeded: stdout=%q", out5.String())
	}
	if !strings.Contains(err5.String(), "does not match") {
		t.Fatalf("unexpected stderr for --model conflict: %q", err5.String())
	}
	mu.Lock()
	callsAfterMismatch := len(requests)
	mu.Unlock()
	if callsAfterMismatch != callsBeforeMismatch {
		t.Fatalf("LLM was called on --model mismatch (%d != %d)", callsAfterMismatch, callsBeforeMismatch)
	}
	type singleSess struct {
		ActiveModel string `json:"active_model"`
		Version     int64  `json:"version"`
	}
	_, gotProjSess := httpGetJSON[singleSess](t, apiClient, "http://"+ep.Addr+"/api/sessions/"+projSessID)
	if gotProjSess.ActiveModel != "mock/m1" || gotProjSess.Version != origVersion {
		t.Fatalf("session mutated after --model mismatch: %+v (want model=mock/m1, version=%d)", gotProjSess, origVersion)
	}

	// Conflicting --project on --session must fail non-zero.
	var out6, err6 bytes.Buffer
	if code := cli.Run(context.Background(), []string{"run", "--home", home, "--session", projSessID, "--project", "prj_wrong", "bad proj"}, &out6, &err6); code == 0 {
		t.Fatalf("conflicting --project on --session unexpectedly succeeded")
	}

	// Pause session via HTTP and verify eri run refuses to hang.
	pauseCode, _ := httpPostJSON[map[string]any](t, apiClient, "http://"+ep.Addr+"/api/sessions/"+projSessID+"/pause", struct{}{})
	if pauseCode != http.StatusOK {
		t.Fatalf("pause status = %d", pauseCode)
	}
	var out7, err7 bytes.Buffer
	if code := cli.Run(context.Background(), []string{"run", "--home", home, "--session", projSessID, "paused"}, &out7, &err7); code == 0 || !strings.Contains(err7.String(), "paused") {
		t.Fatalf("paused session run = (%d, %q, %q), want non-zero with paused error", code, out7.String(), err7.String())
	}

	cancelServe()
	if sc := <-serveDone; sc != 0 {
		t.Fatalf("serve exit code = %d, stderr=%q", sc, serveErr.String())
	}

	// Verify persisted DB messages match streamed output.
	st, err := store.OpenReadOnly(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	msgs, err := st.ListMessages(context.Background(), sessID)
	if err != nil || len(msgs) != 4 {
		t.Fatalf("persisted messages = (%d, %v), want 4", len(msgs), err)
	}
	if msgs[1].Content[0].Text != "reply-1" || msgs[3].Content[0].Text != "reply-2" {
		t.Fatalf("unexpected persisted assistant replies: %q, %q", msgs[1].Content[0].Text, msgs[3].Content[0].Text)
	}
}

func TestRunModeACtrlCAbortSafety(t *testing.T) {
	t.Parallel()

	var (
		mu             sync.Mutex
		run1Started    = make(chan struct{})
		releaseRun1    = make(chan struct{})
		run1StartedSet bool
		callNum        atomic.Int32
	)
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"chunk-%d\"}}]}\n\n", n)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if n == 1 {
			// Wait for abort via request context cancellation (Subtest 1).
			<-r.Context().Done()
			return
		}
		if n == 2 {
			// Subtest 2: Run 1 blocks on releaseRun1, must NOT be killed by canceling queued Run 2's CLI!
			mu.Lock()
			if !run1StartedSet {
				run1StartedSet = true
				close(run1Started)
			}
			mu.Unlock()
			select {
			case <-releaseRun1:
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"-done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			case <-r.Context().Done():
			}
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"-after\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer mockLLM.Close()

	home := filepath.Join(t.TempDir(), "proxy-cancel")
	seedRunModelsAndAuth(t, home, mockLLM.URL+"/v1")

	cancelServe, ep, serveDone, _, _ := startServeInBackground(t, home)
	apiClient := &http.Client{Timeout: 3 * time.Second}

	// Subtest 1: Cancel AFTER targetRunID is obtained -> calls AbortRun(targetRunID) and exits 1.
	ctx1, cancel1 := context.WithCancel(context.Background())
	var out1, err1 syncBuffer
	done1 := make(chan int, 1)
	go func() {
		done1 <- cli.Run(ctx1, []string{"run", "--home", home, "--model", "mock/m1", "abort me"}, &out1, &err1)
	}()

	// Wait until mockLLM starts call #1 and CLI prints chunk-1 (meaning targetRunID is already bound).
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(out1.String(), "chunk-1") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(out1.String(), "chunk-1") {
		cancel1()
		t.Fatalf("did not receive chunk-1 before cancel (out=%q err=%q)", out1.String(), err1.String())
	}
	cancel1()
	if code1 := <-done1; code1 != 1 {
		t.Fatalf("canceled run with run_id exit code = %d, want 1 (stderr=%q)", code1, err1.String())
	}

	// Verify Run 1 persisted as aborted.
	type sessPage struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	_, sessList := httpGetJSON[sessPage](t, apiClient, "http://"+ep.Addr+"/api/sessions")
	if len(sessList.Items) != 1 {
		t.Fatalf("expected 1 session, got %+v", sessList.Items)
	}
	sessID := sessList.Items[0].ID

	type runsPage struct {
		Items []struct {
			ID     string          `json:"id"`
			Status store.RunStatus `json:"status"`
		} `json:"items"`
	}
	_, runsAfterAbort := httpGetJSON[runsPage](t, apiClient, "http://"+ep.Addr+"/api/sessions/"+sessID+"/runs")
	if len(runsAfterAbort.Items) != 1 || runsAfterAbort.Items[0].Status != store.RunStatusAborted {
		t.Fatalf("runs after AbortRun = %+v, want 1 aborted", runsAfterAbort.Items)
	}

	// Subtest 2: Cancel BEFORE targetRunID is obtained while Run 2 is active in the same session.
	// Must print "task may still be queued" to stderr, exit 1, and NOT kill Run 2!
	postCode, _ := httpPostJSON[map[string]any](t, apiClient, "http://"+ep.Addr+"/api/sessions/"+sessID+"/messages", map[string]string{
		"idempotency_key": "blocker-run",
		"text":            "keep session busy",
	})
	if postCode != http.StatusAccepted {
		t.Fatalf("enqueue blocker message status = %d", postCode)
	}
	select {
	case <-run1Started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for blocker Run to start in mockLLM")
	}

	ctxQueued, cancelQueued := context.WithCancel(context.Background())
	var outQ, errQ bytes.Buffer
	doneQ := make(chan int, 1)
	go func() {
		doneQ <- cli.Run(ctxQueued, []string{"run", "--home", home, "--session", sessID, "queued behind blocker"}, &outQ, &errQ)
	}()

	// Wait until the queued event appears in event_inbox as pending (with run_id == "").
	stRO, err := store.OpenReadOnly(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stRO.Close() }()
	for deadline = time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		pending, pErr := stRO.ListPendingEvents(context.Background(), sessID)
		if pErr == nil && len(pending) == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancelQueued()

	if codeQ := <-doneQ; codeQ != 1 {
		close(releaseRun1)
		t.Fatalf("queued cancel exit code = %d, want 1", codeQ)
	}
	if !strings.Contains(errQ.String(), "task may still be queued") {
		close(releaseRun1)
		t.Fatalf("stderr = %q, want 'task may still be queued'", errQ.String())
	}

	// Unblock blocker Run and verify BOTH blocker Run and queued Run complete cleanly!
	close(releaseRun1)
	for deadline = time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		_, rp := httpGetJSON[runsPage](t, apiClient, "http://"+ep.Addr+"/api/sessions/"+sessID+"/runs")
		completed := 0
		for _, r := range rp.Items {
			if r.Status == store.RunStatusCompleted {
				completed++
			}
		}
		if completed == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, finalRuns := httpGetJSON[runsPage](t, apiClient, "http://"+ep.Addr+"/api/sessions/"+sessID+"/runs")
	if len(finalRuns.Items) != 3 || finalRuns.Items[0].Status != store.RunStatusCompleted || finalRuns.Items[1].Status != store.RunStatusCompleted {
		t.Fatalf("expected blocker and queued runs to both complete untouched, got %+v", finalRuns.Items)
	}

	cancelServe()
	<-serveDone
}

func TestRunModeADisconnectDoesNotFallbackOrReplay(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	var llmCalls atomic.Int32
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		llmCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"half\"}}]}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-started:
		default:
			close(started)
		}
		<-r.Context().Done()
	}))
	defer mockLLM.Close()

	home := filepath.Join(t.TempDir(), "proxy-disconnect")
	seedRunModelsAndAuth(t, home, mockLLM.URL+"/v1")

	cancelServe, _, serveDone, _, _ := startServeInBackground(t, home)

	var stdout, stderr syncBuffer
	runDone := make(chan int, 1)
	go func() {
		runDone <- cli.Run(context.Background(), []string{"run", "--home", home, "--model", "mock/m1", "disconnect mid-stream"}, &stdout, &stderr)
	}()

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for mockLLM request")
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if strings.Contains(stdout.String(), "half") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(stdout.String(), "half") {
		t.Fatalf("did not receive streamed chunk 'half' before server shutdown (stdout=%q stderr=%q)", stdout.String(), stderr.String())
	}

	// Shut down eri serve mid-run; eri run must fail non-zero and never spawn a local Runtime or replay.
	cancelServe()
	<-serveDone

	code := <-runDone
	if code == 0 {
		t.Fatalf("expected non-zero exit when server disconnects mid-run, got 0 (stdout=%q)", stdout.String())
	}
	if !strings.Contains(stderr.String(), "disconnected") {
		t.Fatalf("stderr = %q, want disconnect error", stderr.String())
	}
	if got := llmCalls.Load(); got != 1 {
		t.Fatalf("mockLLM call count = %d, want 1 (must never replay or start local runtime)", got)
	}
}

func TestRunModeAResyncAndMissedClaimRecovery(t *testing.T) {
	t.Parallel()

	for _, jsonMode := range []bool{false, true} {
		name := "text"
		if jsonMode {
			name = "json"
		}
		t.Run("resync_required_"+name, func(t *testing.T) {
			t.Parallel()
			mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hel\"}}]}\n\n")
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				time.Sleep(40 * time.Millisecond)
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer mockLLM.Close()

			home := t.TempDir()
			seedRunModelsAndAuth(t, home, mockLLM.URL+"/v1")

			rt, err := core.New(core.WithHome(home), core.WithWorkerCount(1), core.WithPollInterval(20*time.Millisecond))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rt.Close() }()
			if err := rt.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			srv, err := server.New(rt)
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()

			var (
				postMessagesCount atomic.Int32
				sseAttempt        atomic.Int32
			)
			proxyHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages") {
					postMessagesCount.Add(1)
				}
				if r.Method == http.MethodGet && r.URL.Path == "/api/events" && sseAttempt.Add(1) == 1 {
					// On first SSE connection, wait until Run starts and emits first text chunk "Hel",
					// then inject a resync_required control frame to force deterministic HTTP recovery.
					cursor, _ := server.ParseSSECursor(r)
					sub, sErr := rt.Events().Subscribe(r.Context(), core.SubscribeOptions{
						AfterSeq:             cursor.AfterSeq,
						InstanceID:           cursor.InstanceID,
						RequireInstanceMatch: cursor.RequireInstanceMatch,
						SessionID:            r.URL.Query().Get("session_id"),
						BufferSize:           32,
					})
					if sErr != nil {
						http.Error(w, sErr.Error(), http.StatusInternalServerError)
						return
					}
					defer func() { _ = sub.Close() }()

					w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, ": connected\n\n")
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					for ev := range sub.Events() {
						b, _ := json.Marshal(ev)
						_, _ = fmt.Fprintf(w, "id: %s:%d\nevent: %s\ndata: %s\n\n", ev.InstanceID, ev.Seq, ev.Type, b)
						if f, ok := w.(http.Flusher); ok {
							f.Flush()
						}
						if ev.Type == core.EventStreamEvent && ev.Stream != nil && ev.Stream.Delta == "Hel" {
							resync := core.Event{
								InstanceID: rt.Events().InstanceID(),
								Seq:        0,
								Type:       core.EventResyncRequired,
								Timestamp:  time.Now().UTC(),
								Resync: &core.ResyncPayload{
									Reason:            core.ResyncReasonCursorEvicted,
									CurrentInstanceID: rt.Events().InstanceID(),
								},
							}
							rb, _ := json.Marshal(resync)
							_, _ = fmt.Fprintf(w, "event: resync_required\ndata: %s\n\n", rb)
							if f, ok := w.(http.Flusher); ok {
								f.Flush()
							}
							return
						}
					}
					return
				}
				srv.Handler().ServeHTTP(w, r)
			})

			ts := httptest.NewServer(proxyHandler)
			defer ts.Close()
			if err := core.WriteServerEndpoint(home, core.ServerEndpoint{
				PID: os.Getpid(), Addr: ts.Listener.Addr().String(), InstanceID: rt.Events().InstanceID(),
			}); err != nil {
				t.Fatal(err)
			}

			args := []string{"run", "--home", home, "--model", "mock/m1"}
			if jsonMode {
				args = append(args, "--json")
			}
			args = append(args, "resync test")

			var stdout, stderr bytes.Buffer
			code := cli.Run(context.Background(), args, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("resync run failed: code=%d stderr=%q", code, stderr.String())
			}
			if postMessagesCount.Load() != 1 {
				t.Fatalf("POST /messages called %d times, want 1", postMessagesCount.Load())
			}
			if !jsonMode {
				if stdout.String() != "Hello\n" {
					t.Fatalf("stdout = %q, want %q", stdout.String(), "Hello\n")
				}
			} else {
				evs := decodeNDJSONEvents(t, stdout.String())
				var sawFinished bool
				for _, ev := range evs {
					if ev.Type == core.EventRunFinished {
						sawFinished = true
					}
				}
				if !sawFinished {
					t.Fatalf("NDJSON missing run.finished after resync: %s", stdout.String())
				}
			}
		})
	}

	t.Run("missed_inbox_claim_frame_recovers_via_inbox_api", func(t *testing.T) {
		t.Parallel()
		mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"RecoveredAttr\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}))
		defer mockLLM.Close()

		home := t.TempDir()
		seedRunModelsAndAuth(t, home, mockLLM.URL+"/v1")

		rt, err := core.New(core.WithHome(home), core.WithWorkerCount(1), core.WithPollInterval(20*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rt.Close() }()
		if err := rt.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		srv, err := server.New(rt)
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		var inboxLookups atomic.Int32
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/inbox/") {
				inboxLookups.Add(1)
			}
			if r.Method == http.MethodGet && r.URL.Path == "/api/events" {
				cursor, _ := server.ParseSSECursor(r)
				// Drop inbox.updated frames so client must recover attribution via GET /api/inbox/{event_id}.
				sub, sErr := rt.Events().Subscribe(r.Context(), core.SubscribeOptions{
					AfterSeq:             cursor.AfterSeq,
					InstanceID:           cursor.InstanceID,
					RequireInstanceMatch: cursor.RequireInstanceMatch,
					SessionID:            r.URL.Query().Get("session_id"),
					BufferSize:           32,
				})
				if sErr != nil {
					http.Error(w, sErr.Error(), http.StatusInternalServerError)
					return
				}
				defer func() { _ = sub.Close() }()
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, ": connected\n\n")
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				for {
					select {
					case <-r.Context().Done():
						return
					case ev, ok := <-sub.Events():
						if !ok {
							return
						}
						if ev.Type == core.EventInboxUpdated {
							continue
						}
						b, _ := json.Marshal(ev)
						_, _ = fmt.Fprintf(w, "id: %s:%d\nevent: %s\ndata: %s\n\n", ev.InstanceID, ev.Seq, ev.Type, b)
						if f, ok := w.(http.Flusher); ok {
							f.Flush()
						}
					}
				}
			}
			srv.Handler().ServeHTTP(w, r)
		})

		ts := httptest.NewServer(handler)
		defer ts.Close()
		if err := core.WriteServerEndpoint(home, core.ServerEndpoint{
			PID: os.Getpid(), Addr: ts.Listener.Addr().String(), InstanceID: rt.Events().InstanceID(),
		}); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		if code := cli.Run(context.Background(), []string{"run", "--home", home, "--model", "mock/m1", "missed claim"}, &stdout, &stderr); code != 0 {
			t.Fatalf("missed claim run failed: code=%d stderr=%q", code, stderr.String())
		}
		if stdout.String() != "RecoveredAttr\n" {
			t.Fatalf("stdout = %q, want %q", stdout.String(), "RecoveredAttr\n")
		}
		if inboxLookups.Load() == 0 {
			t.Fatal("expected GET /api/inbox/{event_id} fallback lookup when inbox.updated was dropped")
		}
	})
}

func TestRunModeBStandaloneAndErrors(t *testing.T) {
	t.Parallel()

	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		lastText := ""
		if len(body.Messages) > 0 {
			lastText = fmt.Sprint(body.Messages[len(body.Messages)-1].Content)
		}
		if strings.Contains(lastText, "fail-upstream") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"bad model request"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"standalone-ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer mockLLM.Close()

	home := filepath.Join(t.TempDir(), "standalone-home")
	seedRunModelsAndAuth(t, home, mockLLM.URL+"/v1")

	// Seed a stale server.json pointing to a closed local port; Mode B should proceed cleanly.
	if err := core.WriteServerEndpoint(home, core.ServerEndpoint{PID: 999999, Addr: "127.0.0.1:1"}); err != nil {
		t.Fatal(err)
	}
	stSeed, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	proj, err := stSeed.CreateProject(context.Background(), store.Project{Name: "StandaloneProj"})
	if err != nil {
		_ = stSeed.Close()
		t.Fatal(err)
	}
	_ = stSeed.Close()

	// 1. Standalone new session with --project and --model.
	var out1, err1 bytes.Buffer
	if code := cli.Run(context.Background(), []string{"run", "--home", home, "--project", proj.ID, "--model", "m1", "hi standalone"}, &out1, &err1); code != 0 {
		t.Fatalf("Mode B new session failed: code=%d stderr=%q", code, err1.String())
	}
	if out1.String() != "standalone-ok\n" {
		t.Fatalf("stdout = %q, want %q", out1.String(), "standalone-ok\n")
	}

	// Lock must be released cleanly after Mode B finishes.
	lock, err := core.AcquireSchedulerLock(home)
	if err != nil {
		t.Fatalf("expected scheduler lock released after Mode B: %v", err)
	}

	// 2. While another process holds runtime.lock, Mode B must fail fast.
	var lockOut, lockErr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"run", "--home", home, "blocked"}, &lockOut, &lockErr); code == 0 || !strings.Contains(lockErr.String(), "locked") {
		_ = lock.Release()
		t.Fatalf("Mode B lock contention = (%d, %q, %q), want fail-fast lock error", code, lockOut.String(), lockErr.String())
	}
	_ = lock.Release()

	// 3. Continue existing session with --json + check --model mismatch + failing run exit 1.
	stRO, err := store.OpenReadOnly(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := stRO.ListSessions(context.Background(), store.ListSessionsFilter{})
	_ = stRO.Close()
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions = (%+v, %v), want 1", sessions, err)
	}
	sessID := sessions[0].ID

	var out2, err2 bytes.Buffer
	if code := cli.Run(context.Background(), []string{"run", "--home", home, "--session", sessID, "--json", "continue standalone"}, &out2, &err2); code != 0 {
		t.Fatalf("Mode B --session --json failed: code=%d stderr=%q", code, err2.String())
	}
	if evs := decodeNDJSONEvents(t, out2.String()); len(evs) == 0 {
		t.Fatal("expected NDJSON events in Mode B --json")
	}

	var outMismatch, errMismatch bytes.Buffer
	if code := cli.Run(context.Background(), []string{"run", "--home", home, "--session", sessID, "--model", "other/m2", "bad"}, &outMismatch, &errMismatch); code == 0 || !strings.Contains(errMismatch.String(), "does not match") {
		t.Fatalf("Mode B model mismatch = (%d, %q)", code, errMismatch.String())
	}

	var outFail, errFail bytes.Buffer
	if code := cli.Run(context.Background(), []string{"run", "--home", home, "--session", sessID, "fail-upstream"}, &outFail, &errFail); code != 1 {
		t.Fatalf("Mode B failed run exit code = %d, want 1 (stderr=%q)", code, errFail.String())
	}

	var errWrite bytes.Buffer
	if code := cli.Run(context.Background(), []string{"run", "--home", home, "--session", sessID, "write fail"}, failingWriter{}, &errWrite); code != 1 || !strings.Contains(errWrite.String(), "write output failed") {
		t.Fatalf("Mode B failing stdout = (%d, %q), want write output failed", code, errWrite.String())
	}
}

func TestRunModeBSingleSessionIsolationBlackBox(t *testing.T) {
	t.Parallel()

	var llmCallsB atomic.Int32
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "SessionB-Secret") {
			llmCallsB.Add(1)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"A-only\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer mockLLM.Close()

	home := filepath.Join(t.TempDir(), "modeb-iso")
	seedRunModelsAndAuth(t, home, mockLLM.URL+"/v1")

	ctx := context.Background()
	st, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	sessA, err := st.CreateSession(ctx, store.Session{Title: "A", ActiveModel: "mock/m1"})
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	sessB, err := st.CreateSession(ctx, store.Session{Title: "B", ActiveModel: "mock/m1"})
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if _, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "bb-b-1",
		SessionID:      sessB.ID,
		Type:           core.InboxEventTypeUserMessage,
		Payload:        json.RawMessage(`{"text":"SessionB-Secret"}`),
	}); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	_ = st.Close()

	var stdout, stderr bytes.Buffer
	if code := cli.Run(ctx, []string{"run", "--home", home, "--session", sessA.ID, "SessionA-Prompt"}, &stdout, &stderr); code != 0 {
		t.Fatalf("Mode B Session A failed: code=%d stderr=%q", code, stderr.String())
	}
	if stdout.String() != "A-only\n" {
		t.Fatalf("stdout = %q, want A-only\\n", stdout.String())
	}
	if llmCallsB.Load() != 0 {
		t.Fatalf("Session B LLM called %d times, want 0", llmCallsB.Load())
	}

	verifyST, err := store.OpenReadOnly(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = verifyST.Close() }()
	evB, err := verifyST.GetEvent(ctx, "bb-b-1")
	if err != nil || evB.Status != store.InboxEventStatusPending || evB.RunID != "" || evB.ClaimedAt != nil {
		t.Fatalf("Session B inbox event touched: (%+v, %v)", evB, err)
	}
	if runsB, err := verifyST.ListRuns(ctx, sessB.ID); err != nil || len(runsB) != 0 {
		t.Fatalf("Session B runs = (%+v, %v), want 0", runsB, err)
	}
	if msgsB, err := verifyST.ListMessages(ctx, sessB.ID); err != nil || len(msgsB) != 0 {
		t.Fatalf("Session B messages = (%+v, %v), want 0", msgsB, err)
	}
	if errors.Is(err, store.ErrNotFound) {
		t.Fatal("unexpected ErrNotFound")
	}
}

type cancelableTestReader struct {
	mu       sync.Mutex
	deadline time.Time
	notify   chan struct{}
}

func newCancelableTestReader() *cancelableTestReader {
	return &cancelableTestReader{notify: make(chan struct{}, 1)}
}

func (r *cancelableTestReader) SetReadDeadline(t time.Time) error {
	r.mu.Lock()
	r.deadline = t
	r.mu.Unlock()
	select {
	case r.notify <- struct{}{}:
	default:
	}
	return nil
}

func (r *cancelableTestReader) Read([]byte) (int, error) {
	for {
		r.mu.Lock()
		d := r.deadline
		r.mu.Unlock()
		if !d.IsZero() && !time.Now().Before(d) {
			return 0, os.ErrDeadlineExceeded
		}
		<-r.notify
	}
}

func TestRunStdinRespondsToContextCancel(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	reader := newCancelableTestReader()
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- cli.RunWithInput(ctx, []string{"run", "--home", t.TempDir()}, reader, &stdout, &stderr)
	}()

	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case code := <-done:
		if code != 1 {
			t.Fatalf("stdin cancel exit code = %d, want 1 (stderr=%q)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "canceled while reading prompt") {
			t.Fatalf("stderr = %q, want cancel message", stderr.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunWithInput blocked on stdin after context cancel")
	}
}

func TestRunModeAFetchMsgsFailureNeverReturnsZero(t *testing.T) {
	t.Parallel()

	for _, jsonMode := range []bool{false, true} {
		name := "text"
		if jsonMode {
			name = "json"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"must-not-be-silently-dropped\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer mockLLM.Close()

			home := t.TempDir()
			seedRunModelsAndAuth(t, home, mockLLM.URL+"/v1")

			rt, err := core.New(core.WithHome(home), core.WithWorkerCount(1), core.WithPollInterval(20*time.Millisecond))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rt.Close() }()
			if err := rt.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			srv, err := server.New(rt)
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()

			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Intercept GET /api/sessions/{id}/messages with 503 runtime_closed.
				if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/sessions/") && strings.HasSuffix(r.URL.Path, "/messages") {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, `{"error":{"code":"runtime_closed","message":"runtime is shutting down"}}`)
					return
				}
				// Drop inbox.updated so client must recover via GET /api/inbox/{event_id} + GET /messages.
				if r.Method == http.MethodGet && r.URL.Path == "/api/events" {
					cursor, _ := server.ParseSSECursor(r)
					sub, sErr := rt.Events().Subscribe(r.Context(), core.SubscribeOptions{
						AfterSeq:             cursor.AfterSeq,
						InstanceID:           cursor.InstanceID,
						RequireInstanceMatch: cursor.RequireInstanceMatch,
						SessionID:            r.URL.Query().Get("session_id"),
						BufferSize:           32,
					})
					if sErr != nil {
						http.Error(w, sErr.Error(), http.StatusInternalServerError)
						return
					}
					defer func() { _ = sub.Close() }()
					w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, ": connected\n\n")
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					for {
						select {
						case <-r.Context().Done():
							return
						case ev, ok := <-sub.Events():
							if !ok {
								return
							}
							// Drop inbox.updated and early run.started so recovery MUST fetch messages on later event/poll.
							if ev.Type == core.EventInboxUpdated || ev.Type == core.EventRunStarted {
								continue
							}
							b, _ := json.Marshal(ev)
							_, _ = fmt.Fprintf(w, "id: %s:%d\nevent: %s\ndata: %s\n\n", ev.InstanceID, ev.Seq, ev.Type, b)
							if f, ok := w.(http.Flusher); ok {
								f.Flush()
							}
						}
					}
				}
				srv.Handler().ServeHTTP(w, r)
			})

			ts := httptest.NewServer(handler)
			defer ts.Close()
			if err := core.WriteServerEndpoint(home, core.ServerEndpoint{
				PID: os.Getpid(), Addr: ts.Listener.Addr().String(), InstanceID: rt.Events().InstanceID(),
			}); err != nil {
				t.Fatal(err)
			}

			args := []string{"run", "--home", home, "--model", "mock/m1"}
			if jsonMode {
				args = append(args, "--json")
			}
			args = append(args, "trigger message recovery failure")
			var stdout, stderr bytes.Buffer
			code := cli.Run(context.Background(), args, &stdout, &stderr)
			if code != 1 {
				t.Fatalf("expected non-zero exit when message recovery fails, got code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			if !strings.Contains(stderr.String(), "recover session messages") {
				t.Fatalf("stderr = %q, want message recovery failure diagnostic", stderr.String())
			}
			if jsonMode && strings.Contains(stdout.String(), `"run.finished"`) {
				t.Fatalf("JSON mode must not emit run.finished when message recovery failed: %s", stdout.String())
			}
		})
	}
}

func TestRunModeASSEConnectHangRespondsToCancel(t *testing.T) {
	t.Parallel()

	llmStarted := make(chan struct{}, 1)
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case llmStarted <- struct{}{}:
		default:
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"slow\"}}]}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer mockLLM.Close()

	home := t.TempDir()
	seedRunModelsAndAuth(t, home, mockLLM.URL+"/v1")

	rt, err := core.New(core.WithHome(home), core.WithWorkerCount(1), core.WithPollInterval(20*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Close() }()
	if err := rt.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(rt)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	var (
		sseEntered   = make(chan struct{}, 1)
		inboxLookups atomic.Int32
		abortCalls   atomic.Int32
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/inbox/"):
			inboxLookups.Add(1)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/abort"):
			abortCalls.Add(1)
		case r.Method == http.MethodGet && r.URL.Path == "/api/events":
			// Hang before writing response headers until client cancels the request.
			select {
			case sseEntered <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			return
		}
		srv.Handler().ServeHTTP(w, r)
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()
	if err := core.WriteServerEndpoint(home, core.ServerEndpoint{
		PID: os.Getpid(), Addr: ts.Listener.Addr().String(), InstanceID: rt.Events().InstanceID(),
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- cli.Run(ctx, []string{"run", "--home", home, "--model", "mock/m1", "hang sse connect"}, &stdout, &stderr)
	}()

	select {
	case <-sseEntered:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for GET /api/events")
	}
	select {
	case <-llmStarted:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for background run to start")
	}

	cancel()
	select {
	case code := <-done:
		if code != 1 {
			t.Fatalf("cancel during SSE connect code = %d, want 1 (stderr=%q)", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cli.Run hung during SSE connect instead of reacting to cancel")
	}

	if inboxLookups.Load() == 0 {
		t.Fatal("expected GET /api/inbox/{event_id} lookup on cancel")
	}
	if abortCalls.Load() == 0 {
		t.Fatal("expected POST /api/runs/{run_id}/abort call on cancel")
	}

	// Verify DB Run converged to aborted.
	sessions, err := rt.Store().ListSessions(context.Background(), store.ListSessionsFilter{})
	if err != nil || len(sessions) != 1 {
		t.Fatalf("ListSessions = (%+v, %v), want 1", sessions, err)
	}
	runs, err := rt.Store().ListRuns(context.Background(), sessions[0].ID)
	if err != nil || len(runs) != 1 || runs[0].Status != store.RunStatusAborted {
		t.Fatalf("runs = (%+v, %v), want 1 aborted run", runs, err)
	}
}

func TestRunModeAQueuedSessionNoInboxPollStorm(t *testing.T) {
	t.Parallel()

	turn1Started := make(chan struct{}, 1)
	releaseTurn1 := make(chan struct{})
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(string(raw), "queued turn 2") {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"turn-2-reply\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		select {
		case turn1Started <- struct{}{}:
		default:
		}
		<-releaseTurn1
		for i := range 100 {
			_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"t%d \"}}]}\n\n", i)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer mockLLM.Close()

	home := t.TempDir()
	seedRunModelsAndAuth(t, home, mockLLM.URL+"/v1")

	rt, err := core.New(core.WithHome(home), core.WithWorkerCount(1), core.WithPollInterval(20*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Close() }()
	if err := rt.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(rt)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	sess, err := rt.Store().CreateSession(context.Background(), store.Session{Title: "QueuedSession", ActiveModel: "mock/m1"})
	if err != nil {
		t.Fatal(err)
	}

	var (
		inboxLookups atomic.Int32
		turn2Queued  = make(chan struct{}, 1)
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/inbox/") {
			inboxLookups.Add(1)
		}
		srv.Handler().ServeHTTP(w, r)
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages") {
			select {
			case turn2Queued <- struct{}{}:
			default:
			}
		}
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()
	if err := core.WriteServerEndpoint(home, core.ServerEndpoint{
		PID: os.Getpid(), Addr: ts.Listener.Addr().String(), InstanceID: rt.Events().InstanceID(),
	}); err != nil {
		t.Fatal(err)
	}

	// Start turn 1 directly on the session so run_1 is actively streaming.
	if _, _, err := rt.SendUserMessage(context.Background(), core.SendUserMessageRequest{
		IdempotencyKey: "storm-turn-1",
		SessionID:      sess.ID,
		Text:           "long turn 1",
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-turn1Started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn 1 to start")
	}

	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- cli.Run(context.Background(), []string{"run", "--home", home, "--session", sess.ID, "queued turn 2"}, &stdout, &stderr)
	}()

	select {
	case <-turn2Queued:
	case <-time.After(5 * time.Second):
		close(releaseTurn1)
		t.Fatal("timed out waiting for turn 2 submission")
	}
	// Give SSE subscription a brief moment to connect, then release all 100 token deltas from turn 1.
	time.Sleep(30 * time.Millisecond)
	close(releaseTurn1)

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("queued turn 2 failed: code=%d stderr=%q", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for queued turn 2")
	}

	if stdout.String() != "turn-2-reply\n" {
		t.Fatalf("stdout = %q, want %q", stdout.String(), "turn-2-reply\n")
	}
	if lookups := inboxLookups.Load(); lookups > 5 {
		t.Fatalf("GET /api/inbox/{event_id} called %d times during 100-token prior run, want <= 5", lookups)
	}
}

func TestRunMaxStepsAndMaxBudgetEnforcementAndServerModeGuard(t *testing.T) {
	t.Parallel()

	// 1. Standalone mode: --max-steps=2 stops a multi-step tool loop cleanly with non-zero exit code.
	t.Run("standalone --max-steps enforces explicit cap", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			chunk := fmt.Sprintf(
				`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_%d","type":"function","function":{"name":"read","arguments":"{\"path\":\"step_%d.txt\"}"}}]}}]}`,
				n, n,
			)
			_, _ = io.WriteString(w, "data: "+chunk+"\n\n")
			_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer mockLLM.Close()

		home := filepath.Join(t.TempDir(), "run-max-steps-home")
		seedRunModelsAndAuth(t, home, mockLLM.URL+"/v1")

		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), []string{
			"run", "--home", home, "--model", "mock/m1", "--max-steps", "2", "loop forever",
		}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("expected non-zero exit when exceeding --max-steps=2, got 0 (stdout=%q stderr=%q)", stdout.String(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "max steps exceeded (2)") {
			t.Fatalf("stderr = %q, want 'max steps exceeded (2)'", stderr.String())
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("LLM calls = %d, want 2", got)
		}
	})

	// 1b. Standalone mode: --max-budget halts before next step once exact configured pricing spend exceeds budget.
	t.Run("standalone --max-budget halts on exact pricing spend", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			chunk := fmt.Sprintf(
				`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"bcall_%d","type":"function","function":{"name":"read","arguments":"{\"path\":\"b_%d.txt\"}"}}]}}]}`,
				n, n,
			)
			_, _ = io.WriteString(w, "data: "+chunk+"\n\n")
			_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10000,"completion_tokens":10000}}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer mockLLM.Close()

		home := filepath.Join(t.TempDir(), "run-max-budget-exact-home")
		reg, err := model.OpenModelRegistry(filepath.Join(home, "models.json"))
		if err != nil {
			t.Fatalf("OpenModelRegistry: %v", err)
		}
		rate := 100.0
		pricedModel := testkit.ModelCfg("m1")
		pricedModel.Pricing = &model.Pricing{
			Source:             model.PricingSourceConfigured,
			InputUncachedPer1M: &rate,
			OutputPer1M:        &rate,
		}
		if err := reg.UpsertProvider("mock", testkit.ProviderCfg(
			"Mock",
			model.WireAPIOpenAICompletions,
			mockLLM.URL+"/v1",
			pricedModel,
		)); err != nil {
			t.Fatalf("UpsertProvider: %v", err)
		}
		auth, err := model.OpenAuthStore(filepath.Join(home, "auth.json"))
		if err != nil {
			t.Fatalf("OpenAuthStore: %v", err)
		}
		if err := auth.SetCredential("mock", model.AuthCredential{Type: model.AuthTypeAPIKey, Key: "sk-budget-test"}); err != nil {
			t.Fatalf("SetCredential: %v", err)
		}

		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), []string{
			"run", "--home", home, "--model", "mock/m1", "--max-budget", "0.50", "spend budget",
		}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("expected non-zero exit when exceeding --max-budget=0.50, got 0 (stdout=%q stderr=%q)", stdout.String(), stderr.String())
		}
		lowerErr := strings.ToLower(stderr.String())
		if !strings.Contains(lowerErr, "budget") {
			t.Fatalf("stderr = %q, want budget halt explanation", stderr.String())
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("LLM calls = %d, want 1 (halted before step 2)", got)
		}
	})

	// 1c. Standalone mode: --max-budget halts fail-closed when cost.status is unknown (#5 §3.2 Invariant #6).
	t.Run("standalone --max-budget halts fail-closed on unknown cost", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			chunk := fmt.Sprintf(
				`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"ucall_%d","type":"function","function":{"name":"read","arguments":"{\"path\":\"u_%d.txt\"}"}}]}}]}`,
				n, n,
			)
			_, _ = io.WriteString(w, "data: "+chunk+"\n\n")
			_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer mockLLM.Close()

		home := filepath.Join(t.TempDir(), "run-max-budget-unknown-home")
		seedRunModelsAndAuth(t, home, mockLLM.URL+"/v1")

		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), []string{
			"run", "--home", home, "--model", "mock/m1", "--max-budget", "1.00", "unknown cost run",
		}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("expected non-zero exit on unknown cost with --max-budget=1.00, got 0 (stdout=%q stderr=%q)", stdout.String(), stderr.String())
		}
		lowerErr := strings.ToLower(stderr.String())
		if !strings.Contains(lowerErr, "budget") || !strings.Contains(lowerErr, "unknown") {
			t.Fatalf("stderr = %q, want unknown cost budget halt explanation", stderr.String())
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("LLM calls = %d, want 1 (fail-closed halted before step 2)", got)
		}
	})

	// 2. Active server mode: --max-steps and --max-budget are rejected clearly without submitting.
	t.Run("server mode rejects --max-steps and --max-budget", func(t *testing.T) {
		t.Parallel()
		home := filepath.Join(t.TempDir(), "run-server-guard-home")
		serveCtx, cancelServe := context.WithCancel(context.Background())
		var sOut, sErr syncBuffer
		serveDone := make(chan int, 1)
		go func() {
			serveDone <- cli.Run(serveCtx, []string{"serve", "--home", home, "--addr", "127.0.0.1:0", "--max-steps", "10", "--max-budget", "1.5"}, &sOut, &sErr)
		}()

		waitForRunServerEndpoint(t, home, serveDone, &sErr)
		t.Cleanup(func() {
			cancelServe()
			select {
			case code := <-serveDone:
				if code != 0 {
					t.Errorf("serve exit code = %d, want 0 (stderr=%q)", code, sErr.String())
				}
			case <-time.After(15 * time.Second):
				t.Errorf("timed out waiting for serve shutdown (stderr=%q)", sErr.String())
			}
		})

		for _, args := range [][]string{
			{"run", "--home", home, "--max-steps", "3", "hello"},
			{"run", "--home", home, "--max-budget", "0.5", "hello"},
		} {
			var out, errBuf bytes.Buffer
			code := cli.Run(context.Background(), args, &out, &errBuf)
			if code != 1 {
				t.Fatalf("run %v against active server code = %d, want 1 (stderr=%q)", args, code, errBuf.String())
			}
			if !strings.Contains(errBuf.String(), "standalone mode") {
				t.Fatalf("run %v stderr = %q, want standalone mode hint", args, errBuf.String())
			}
		}
	})
}
