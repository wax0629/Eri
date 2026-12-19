package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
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
	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

func TestRunBasicCommands(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		args     []string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		{
			name:     "no args prints usage",
			args:     nil,
			wantCode: 2,
			wantErr:  "Usage:",
		},
		{
			name:     "help",
			args:     []string{"help"},
			wantCode: 0,
			wantOut:  "  ls       ",
		},
		{
			name:     "version",
			args:     []string{"version"},
			wantCode: 0,
			wantOut:  "eri " + cli.Version,
		},
		{
			name:     "unknown command",
			args:     []string{"bogus"},
			wantCode: 2,
			wantErr:  "unknown command",
		},
		{
			name:     "serve invalid flag",
			args:     []string{"serve", "--nope"},
			wantCode: 2,
			wantErr:  "flag provided but not defined",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			code := cli.Run(context.Background(), tc.args, &stdout, &stderr)
			if code != tc.wantCode {
				t.Fatalf("Run(%v) code = %d, want %d (stderr=%q)", tc.args, code, tc.wantCode, stderr.String())
			}
			if tc.wantOut != "" && !strings.Contains(stdout.String(), tc.wantOut) {
				t.Fatalf("stdout = %q, want substring %q", stdout.String(), tc.wantOut)
			}
			if tc.wantErr != "" && !strings.Contains(stderr.String(), tc.wantErr) {
				t.Fatalf("stderr = %q, want substring %q", stderr.String(), tc.wantErr)
			}
		})
	}
}

func TestRunServeGracefulShutdownAndIsolatedHome(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), "dev-home")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stdout, stderr bytes.Buffer
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- cli.Run(ctx, []string{"serve", "--home", home, "--addr", "127.0.0.1:0"}, &stdout, &stderr)
	}()

	ep := waitForServerEndpoint(t, home, doneCh)
	cancel()

	code := <-doneCh
	if code != 0 {
		t.Fatalf("Run(serve) code = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "eri listening on http://"+ep.Addr) {
		t.Fatalf("stdout = %q, want listening banner for %s", stdout.String(), ep.Addr)
	}

	info, err := os.Stat(home)
	if err != nil {
		t.Fatalf("expected isolated home dir %q to be created: %v", home, err)
	}
	if !info.IsDir() {
		t.Fatalf("expected %q to be a directory", home)
	}
}

func TestRunServeWritesEndpointLockBlocksSecondServeAndAllowsReadOnlyLS(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), "serve-home")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stdout1, stderr1 bytes.Buffer
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- cli.Run(ctx, []string{"serve", "--home", home, "--addr", "127.0.0.1:0"}, &stdout1, &stderr1)
	}()

	// Wait until server.json is published by the live eri serve instance.
	var ep core.ServerEndpoint
	deadline := time.Now().Add(5 * time.Second)
	for {
		var err error
		ep, err = core.ReadServerEndpoint(home)
		if err == nil && ep.Addr != "" && ep.InstanceID != "" {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-doneCh
			t.Fatalf("timed out waiting for server.json (stdout=%q stderr=%q)", stdout1.String(), stderr1.String())
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Second concurrent eri serve on the same ERI_HOME must fail fast with scheduler lock error.
	var stdout2, stderr2 bytes.Buffer
	if code := cli.Run(context.Background(), []string{"serve", "--home", home, "--addr", "127.0.0.1:0"}, &stdout2, &stderr2); code == 0 {
		cancel()
		<-doneCh
		t.Fatal("second concurrent eri serve succeeded, want fail-fast scheduler lock error")
	}
	if !strings.Contains(stderr2.String(), "locked") {
		t.Fatalf("second serve stderr = %q, want scheduler lock error", stderr2.String())
	}
	epAfterConflict, err := core.ReadServerEndpoint(home)
	if err != nil || epAfterConflict.PID != ep.PID || epAfterConflict.Addr != ep.Addr || epAfterConflict.InstanceID != ep.InstanceID {
		t.Fatalf("server.json mutated after lock conflict: got=(%+v, %v), want=%+v", epAfterConflict, err, ep)
	}

	// Read-only `eri ls` MUST succeed unblocked while `eri serve` holds runtime.lock.
	var lsOut, lsErr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"ls", "--home", home, "--json"}, &lsOut, &lsErr); code != 0 {
		t.Fatalf("eri ls while serve active failed (code=%d stderr=%q)", code, lsErr.String())
	}

	cancel()
	if code := <-doneCh; code != 0 {
		t.Fatalf("first serve exit code = %d, want 0 (stderr=%q)", code, stderr1.String())
	}
	if _, err := core.ReadServerEndpoint(home); !os.IsNotExist(err) {
		t.Fatalf("server.json should be removed on clean shutdown, got err=%v", err)
	}
}

func TestRunServeGracefulShutdownWithActiveSSEClient(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), "serve-sse-home")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stdout, stderr bytes.Buffer
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- cli.Run(ctx, []string{"serve", "--home", home, "--addr", "127.0.0.1:0"}, &stdout, &stderr)
	}()

	var ep core.ServerEndpoint
	deadline := time.Now().Add(5 * time.Second)
	for {
		var err error
		ep, err = core.ReadServerEndpoint(home)
		if err == nil && ep.Addr != "" && ep.InstanceID != "" {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-doneCh
			t.Fatalf("timed out waiting for server.json (stdout=%q stderr=%q)", stdout.String(), stderr.String())
		}
		time.Sleep(15 * time.Millisecond)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+ep.Addr+"/api/events", nil)
	if err != nil {
		cancel()
		<-doneCh
		t.Fatalf("NewRequest: %v", err)
	}
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		<-doneCh
		t.Fatalf("GET /api/events: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		cancel()
		<-doneCh
		t.Fatalf("GET /api/events status = %d, want 200", resp.StatusCode)
	}
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != ": connected" {
		cancel()
		<-doneCh
		t.Fatalf("initial SSE line = (%q, %v), want \": connected\"", line, err)
	}

	// Trigger SIGTERM/Ctrl+C equivalent while an active SSE client is connected.
	// Shutdown must complete promptly with exit code 0 rather than hitting the 5s timeout.
	shutdownStart := time.Now()
	cancel()

	var exitCode int
	select {
	case exitCode = <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("eri serve did not shut down promptly with an active SSE client")
	}
	if exitCode != 0 {
		t.Fatalf("eri serve exit code = %d, want 0 (elapsed=%v stderr=%q)", exitCode, time.Since(shutdownStart), stderr.String())
	}
	if elapsed := time.Since(shutdownStart); elapsed >= 3*time.Second {
		t.Fatalf("eri serve shutdown took %v, expected prompt exit well below 5s timeout", elapsed)
	}

	// Active SSE client should observe clean EOF after server shutdown.
	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("reading remaining SSE stream after shutdown: %v", err)
	}
	if strings.TrimSpace(string(rest)) != "" {
		t.Fatalf("unexpected trailing SSE data after shutdown: %q", string(rest))
	}
	if _, err := core.ReadServerEndpoint(home); !os.IsNotExist(err) {
		t.Fatalf("server.json should be removed on clean shutdown, got err=%v", err)
	}
}

func waitForServerEndpoint(t *testing.T, home string, doneCh <-chan int) core.ServerEndpoint {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		ep, err := core.ReadServerEndpoint(home)
		if err == nil && ep.Addr != "" && ep.InstanceID != "" {
			return ep
		}
		select {
		case code := <-doneCh:
			t.Fatalf("serve exited prematurely with code %d before publishing server.json", code)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for server.json in %s", home)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func seedServeModelAndAuth(t *testing.T, home, baseURL string) {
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
		t.Fatalf("UpsertProvider: %v", err)
	}
	auth, err := model.OpenAuthStore(filepath.Join(home, "auth.json"))
	if err != nil {
		t.Fatalf("OpenAuthStore: %v", err)
	}
	if err := auth.SetCredential("mock", model.AuthCredential{
		Type: model.AuthTypeAPIKey,
		Key:  "sk-mock-cli-test-1234",
	}); err != nil {
		t.Fatalf("SetCredential: %v", err)
	}
}

func httpGetJSON[T any](t *testing.T, client *http.Client, url string) (int, T) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, http.NoBody)
	if err != nil {
		t.Fatalf("NewRequest(%s): %v", url, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out T
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode GET %s: %v", url, err)
	}
	return resp.StatusCode, out
}

// An assistant message is visible one transaction before the Run is completed.
func waitForCompletedRun(home, sessionID, runID string) error {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		code, out, stderr := runCLI(context.Background(), "ls", "--home", home, "--json")
		if code != 0 {
			return errors.New(stderr)
		}
		var sessions []lsSessionJSON
		if err := json.Unmarshal([]byte(out), &sessions); err != nil {
			return err
		}
		for _, s := range sessions {
			if s.ID == sessionID && s.LastRun != nil && s.LastRun.ID == runID && runID != "" && s.LastRun.Status == store.RunStatusCompleted {
				return nil
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return errors.New("ls did not report last_run.status=completed for run " + runID)
}

func TestRunServeEndToEndSingleInstanceClaimsInboxAndCompletesRun(t *testing.T) {
	t.Parallel()

	var llmCalls atomic.Int32
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		llmCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"serve-e2e-ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer mockLLM.Close()

	home := filepath.Join(t.TempDir(), "serve-e2e-single")
	seedServeModelAndAuth(t, home, mockLLM.URL+"/v1")

	ctx := context.Background()
	st, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	sess, err := st.CreateSession(ctx, store.Session{Title: "SeededServe", ActiveModel: "mock/m1"})
	if err != nil {
		_ = st.Close()
		t.Fatalf("CreateSession: %v", err)
	}
	if _, inserted, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "seed-msg-1",
		SessionID:      sess.ID,
		Type:           core.InboxEventTypeUserMessage,
		Payload:        json.RawMessage(`{"text":"hello from seeded inbox"}`),
	}); err != nil || !inserted {
		_ = st.Close()
		t.Fatalf("EnqueueEvent = (%v, %v)", inserted, err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("seed store Close: %v", err)
	}

	serveCtx, cancelServe := context.WithCancel(context.Background())
	defer cancelServe()
	var stdout, stderr bytes.Buffer
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- cli.Run(serveCtx, []string{"serve", "--home", home, "--addr", "127.0.0.1:0"}, &stdout, &stderr)
	}()

	ep := waitForServerEndpoint(t, home, doneCh)
	client := &http.Client{Timeout: 2 * time.Second}

	healthCode, healthBody := httpGetJSON[map[string]any](t, client, "http://"+ep.Addr+"/healthz")
	if healthCode != http.StatusOK || healthBody["status"] != "ok" {
		cancelServe()
		<-doneCh
		t.Fatalf("GET /healthz = (%d, %v)", healthCode, healthBody)
	}

	type msgItem struct {
		RunID      string               `json:"run_id"`
		Role       string               `json:"role"`
		StopReason string               `json:"stop_reason"`
		Content    []model.ContentBlock `json:"content"`
	}
	type msgPage struct {
		Items []msgItem `json:"items"`
	}
	deadline := time.Now().Add(5 * time.Second)
	var assistantText, runID string
	for time.Now().Before(deadline) {
		code, page := httpGetJSON[msgPage](t, client, "http://"+ep.Addr+"/api/sessions/"+sess.ID+"/messages")
		if code == http.StatusOK && len(page.Items) == 2 && page.Items[1].Role == string(model.RoleAssistant) && page.Items[1].StopReason == string(model.StopReasonStop) {
			if len(page.Items[1].Content) > 0 {
				assistantText = page.Items[1].Content[0].Text
				runID = page.Items[1].RunID
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if assistantText != "serve-e2e-ok" {
		cancelServe()
		<-doneCh
		t.Fatalf("expected seeded inbox to produce assistant reply \"serve-e2e-ok\", got %q", assistantText)
	}
	if llmCalls.Load() != 1 {
		cancelServe()
		<-doneCh
		t.Fatalf("mock LLM calls = %d, want 1", llmCalls.Load())
	}

	if err := waitForCompletedRun(home, sess.ID, runID); err != nil {
		cancelServe()
		<-doneCh
		t.Fatal(err)
	}

	cancelServe()
	if code := <-doneCh; code != 0 {
		t.Fatalf("serve exit code = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "eri listening on http://"+ep.Addr) {
		t.Fatalf("stdout = %q, want ready banner for %s", stdout.String(), ep.Addr)
	}
	if _, err := core.ReadServerEndpoint(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("server.json not removed after shutdown: %v", err)
	}

	verifyST, err := store.OpenReadOnly(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = verifyST.Close() }()
	ev, err := verifyST.GetEvent(ctx, "seed-msg-1")
	if err != nil || ev.Status != store.InboxEventStatusClaimed || ev.RunID == "" {
		t.Fatalf("seeded inbox event = (%+v, %v), want claimed with RunID", ev, err)
	}
	runs, err := verifyST.ListRuns(ctx, sess.ID)
	if err != nil || len(runs) != 1 || runs[0].Status != store.RunStatusCompleted {
		t.Fatalf("persisted runs = (%+v, %v), want 1 completed", runs, err)
	}
}

func TestRunServeFailureLeavesNoServerJSONAndReleasesLock(t *testing.T) {
	t.Parallel()

	t.Run("endpoint publication failure leaves inbox untouched", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		sess, err := st.CreateSession(ctx, store.Session{Title: "unpublished"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
			IdempotencyKey: "keep", SessionID: sess.ID, Type: core.InboxEventTypeUserMessage,
			Payload: json.RawMessage(`{"text":"keep me"}`),
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(home, core.ServerEndpointFileName), 0o700); err != nil {
			t.Fatal(err)
		}
		code, out, stderr := runCLI(ctx, "serve", "--home", home, "--addr", "127.0.0.1:0")
		if code != 1 || out != "" || !strings.Contains(stderr, "write server endpoint failed") {
			t.Fatalf("serve = (%d, %q, %q)", code, out, stderr)
		}
		ev, err := st.GetEvent(ctx, "keep")
		if err != nil || ev.Status != store.InboxEventStatusPending || ev.RunID != "" || ev.ClaimedAt != nil {
			t.Fatalf("event = (%+v, %v), want untouched pending event", ev, err)
		}
		if runs, err := st.ListRuns(ctx, sess.ID); err != nil || len(runs) != 0 {
			t.Fatalf("runs before publication = (%v, %v)", runs, err)
		}
		lock, err := core.AcquireSchedulerLock(home)
		if err != nil {
			t.Fatal(err)
		}
		_ = lock.Release()
	})

	t.Run("listen failure leaves no server.json and releases scheduler lock", func(t *testing.T) {
		t.Parallel()
		home := filepath.Join(t.TempDir(), "listen-fail")
		var lc net.ListenConfig
		occupied, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("occupy port: %v", err)
		}
		defer func() { _ = occupied.Close() }()

		// Seed a stale server.json (e.g. from a previous crash); failed start must not leave it behind.
		if err := core.WriteServerEndpoint(home, core.ServerEndpoint{PID: 999999, Addr: "127.0.0.1:9999"}); err != nil {
			t.Fatalf("seed stale server.json: %v", err)
		}

		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), []string{"serve", "--home", home, "--addr", occupied.Addr().String()}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("serve on occupied port code = %d, want 1", code)
		}
		if _, err := core.ReadServerEndpoint(home); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("server.json remained after listen failure: err=%v", err)
		}
		if stdout.Len() != 0 {
			t.Fatalf("unexpected stdout on failed listen: %q", stdout.String())
		}
		lock, err := core.AcquireSchedulerLock(home)
		if err != nil {
			t.Fatalf("scheduler lock not released after listen failure: %v", err)
		}
		_ = lock.Release()
	})

	t.Run("runtime Start failure with canceled ctx leaves no server.json and releases lock", func(t *testing.T) {
		t.Parallel()
		home := filepath.Join(t.TempDir(), "start-fail")
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		var stdout, stderr bytes.Buffer
		code := cli.Run(canceledCtx, []string{"serve", "--home", home, "--addr", "127.0.0.1:0"}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("serve with canceled ctx code = %d, want 1 (stderr=%q)", code, stderr.String())
		}
		if _, err := core.ReadServerEndpoint(home); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("server.json created on Start failure: err=%v", err)
		}
		if stdout.Len() != 0 {
			t.Fatalf("unexpected stdout on Start failure: %q", stdout.String())
		}
		lock, err := core.AcquireSchedulerLock(home)
		if err != nil {
			t.Fatalf("scheduler lock not released after Start failure: %v", err)
		}
		_ = lock.Release()
	})

	t.Run("corrupt models.json fails core.New without server.json and releases lock", func(t *testing.T) {
		t.Parallel()
		home := filepath.Join(t.TempDir(), "corrupt-models")
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "models.json"), []byte("{invalid"), 0o600); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), []string{"serve", "--home", home, "--addr", "127.0.0.1:0"}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("serve with corrupt models.json code = %d, want 1", code)
		}
		if _, err := core.ReadServerEndpoint(home); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("server.json exists after init failure: err=%v", err)
		}
		lock, err := core.AcquireSchedulerLock(home)
		if err != nil {
			t.Fatalf("scheduler lock not released after init failure: %v", err)
		}
		_ = lock.Release()
	})

	t.Run("explicit empty --home is rejected without falling back", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), []string{"serve", "--home", "   "}, &stdout, &stderr)
		if code != 2 {
			t.Fatalf("serve --home '' code = %d, want 2 (stderr=%q)", code, stderr.String())
		}
	})

	t.Run("invalid --max-steps and --max-budget flags are rejected", func(t *testing.T) {
		t.Parallel()
		for _, args := range [][]string{
			{"serve", "--max-steps", "0"},
			{"serve", "--max-steps", "-2"},
			{"serve", "--max-budget", "0"},
			{"serve", "--max-budget", "-1.5"},
			{"serve", "--max-budget", "NaN"},
			{"serve", "--max-budget", "Inf"},
		} {
			var stdout, stderr bytes.Buffer
			if code := cli.Run(context.Background(), args, &stdout, &stderr); code != 2 {
				t.Fatalf("serve %v code = %d, want 2 (stderr=%q)", args, code, stderr.String())
			}
		}
	})
}

func hasRestartFrame(body []byte) bool {
	for _, frame := range strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n\n") {
		var name, data string
		for _, line := range strings.Split(frame, "\n") {
			field, value, _ := strings.Cut(line, ":")
			switch field {
			case "event":
				name = strings.TrimSpace(value)
			case "data":
				data += value + "\n"
			}
		}
		if name == string(core.EventResyncRequired) {
			var ev core.Event
			return json.Unmarshal([]byte(data), &ev) == nil && ev.Type == core.EventResyncRequired &&
				ev.Resync != nil && ev.Resync.Reason == core.ResyncReasonFutureCursor
		}
	}
	return false
}

func TestRunServeRestartRecoversAbortedAndOrphanRunsAndResumesInbox(t *testing.T) {
	t.Parallel()

	var (
		mu              sync.Mutex
		blockFirstTurn  = true
		firstReqStarted = make(chan struct{})
		reqCount        atomic.Int32
	)
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		mu.Lock()
		shouldBlock := blockFirstTurn
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		if shouldBlock {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"in-flight\"}}]}\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-firstReqStarted:
			default:
				close(firstReqStarted)
			}
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"recovered-reply\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer mockLLM.Close()

	home := filepath.Join(t.TempDir(), "serve-restart")
	seedServeModelAndAuth(t, home, mockLLM.URL+"/v1")

	ctx := context.Background()
	st, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	sess, err := st.CreateSession(ctx, store.Session{Title: "RestartRecovery", ActiveModel: "mock/m1"})
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if _, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "phase1-msg",
		SessionID:      sess.ID,
		Type:           core.InboxEventTypeUserMessage,
		Payload:        json.RawMessage(`{"text":"interrupt me cleanly"}`),
	}); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// Phase 1: Start serve #1, wait until Run #1 is actively streaming, then trigger graceful shutdown.
	ctx1, cancel1 := context.WithCancel(ctx)
	defer cancel1()
	var stdout1, stderr1 bytes.Buffer
	done1 := make(chan int, 1)
	go func() {
		done1 <- cli.Run(ctx1, []string{"serve", "--home", home, "--addr", "127.0.0.1:0"}, &stdout1, &stderr1)
	}()

	ep1 := waitForServerEndpoint(t, home, done1)
	select {
	case <-firstReqStarted:
	case <-time.After(5 * time.Second):
		cancel1()
		<-done1
		t.Fatal("timed out waiting for Run #1 stream to start")
	}

	cancel1()
	if code := <-done1; code != 0 {
		t.Fatalf("serve #1 shutdown code = %d, want 0 (stderr=%q)", code, stderr1.String())
	}
	if _, err := core.ReadServerEndpoint(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("server.json not removed after serve #1 shutdown: %v", err)
	}

	// Phase 2: Before restarting, verify Run #1 persisted aborted, then inject an orphan crashed
	// running Run with an in-flight side-effect action plus a fresh pending inbox event.
	st2, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	runsAfterShutdown, err := st2.ListRuns(ctx, sess.ID)
	if err != nil || len(runsAfterShutdown) != 1 || runsAfterShutdown[0].Status != store.RunStatusAborted {
		_ = st2.Close()
		t.Fatalf("runs after serve #1 shutdown = (%+v, %v), want 1 aborted", runsAfterShutdown, err)
	}
	orphanSess, err := st2.CreateSession(ctx, store.Session{Title: "CrashOrphan", ActiveModel: "mock/m1"})
	if err != nil {
		_ = st2.Close()
		t.Fatal(err)
	}
	orphanRun, err := st2.CreateRun(ctx, store.Run{SessionID: orphanSess.ID, Status: store.RunStatusRunning})
	if err != nil {
		_ = st2.Close()
		t.Fatal(err)
	}
	_, orphanActions, err := st2.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID:         orphanRun.ID,
		ExpectedEpoch: orphanRun.Epoch,
		StepNo:        1,
		Message: store.StoredMessage{
			Role:       model.RoleAssistant,
			StopReason: model.StopReasonToolUse,
			Content:    []model.ContentBlock{testkit.ToolUseBlock("tu_crash", "write_file", `{"path":"crash.txt"}`)},
		},
		Actions: []store.Action{{
			ActionIndex:    0,
			ToolUseID:      "tu_crash",
			ToolName:       "write_file",
			ResolvedTarget: "crash.txt",
			ArgsJSON:       json.RawMessage(`{"path":"crash.txt"}`),
			SideEffect:     true,
		}},
	})
	if err != nil || len(orphanActions) != 1 {
		_ = st2.Close()
		t.Fatalf("CommitAssistantStepActions(orphan) = (%+v, %v)", orphanActions, err)
	}
	if _, err := st2.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID:      orphanActions[0].ID,
		ExpectedEpoch: orphanRun.Epoch,
		ToState:       store.ActionStateRunning,
	}); err != nil {
		_ = st2.Close()
		t.Fatal(err)
	}
	if _, _, err := st2.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "phase2-msg",
		SessionID:      sess.ID,
		Type:           core.InboxEventTypeUserMessage,
		Payload:        json.RawMessage(`{"text":"resume after restart"}`),
	}); err != nil {
		_ = st2.Close()
		t.Fatal(err)
	}
	if err := st2.Close(); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	blockFirstTurn = false
	mu.Unlock()

	ctx2, cancel2 := context.WithCancel(ctx)
	defer cancel2()
	var stdout2, stderr2 bytes.Buffer
	done2 := make(chan int, 1)
	go func() {
		done2 <- cli.Run(ctx2, []string{"serve", "--home", home, "--addr", "127.0.0.1:0"}, &stdout2, &stderr2)
	}()

	ep2 := waitForServerEndpoint(t, home, done2)
	if ep2.InstanceID == ep1.InstanceID {
		cancel2()
		<-done2
		t.Fatalf("restarted serve reused identical InstanceID %q", ep2.InstanceID)
	}

	// Stale SSE cursor from serve #1 must trigger resync_required(server_restarted).
	sseReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ep2.Addr+"/api/events?after_seq=1&instance_id="+ep1.InstanceID, http.NoBody)
	if err != nil {
		cancel2()
		<-done2
		t.Fatal(err)
	}
	sseResp, err := (&http.Client{Timeout: 2 * time.Second}).Do(sseReq)
	if err != nil {
		cancel2()
		<-done2
		t.Fatalf("GET /api/events after restart: %v", err)
	}
	sseBytes, readErr := io.ReadAll(sseResp.Body)
	_ = sseResp.Body.Close()
	if readErr != nil || sseResp.StatusCode != http.StatusOK || !hasRestartFrame(sseBytes) {
		cancel2()
		<-done2
		t.Fatalf("expected resync_required(server_restarted), got (%q, %v)", string(sseBytes), readErr)
	}

	type msgItem struct {
		RunID      string               `json:"run_id"`
		Role       string               `json:"role"`
		StopReason string               `json:"stop_reason"`
		Content    []model.ContentBlock `json:"content"`
	}
	type msgPage struct {
		Items []msgItem `json:"items"`
	}
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(5 * time.Second)
	var recoveredText, recoveredRunID string
	for time.Now().Before(deadline) {
		code, page := httpGetJSON[msgPage](t, client, "http://"+ep2.Addr+"/api/sessions/"+sess.ID+"/messages")
		if code == http.StatusOK && len(page.Items) == 4 && page.Items[3].Role == string(model.RoleAssistant) && page.Items[3].StopReason == string(model.StopReasonStop) {
			if len(page.Items[3].Content) > 0 {
				recoveredText = page.Items[3].Content[0].Text
				recoveredRunID = page.Items[3].RunID
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if recoveredText != "recovered-reply" {
		cancel2()
		<-done2
		t.Fatalf("expected resumed inbox message to complete with \"recovered-reply\", got %q", recoveredText)
	}

	if err := waitForCompletedRun(home, sess.ID, recoveredRunID); err != nil {
		cancel2()
		<-done2
		t.Fatal(err)
	}
	cancel2()
	if code := <-done2; code != 0 {
		t.Fatalf("serve #2 shutdown code = %d, want 0 (stderr=%q)", code, stderr2.String())
	}
	if _, err := core.ReadServerEndpoint(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("server.json not removed after serve #2 shutdown: %v", err)
	}

	// Verify final DB state: Phase 1 aborted, orphan failed with UNKNOWN action (never re-run), Phase 2 completed.
	finalST, err := store.OpenReadOnly(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatalf("final OpenReadOnly: %v", err)
	}
	defer func() { _ = finalST.Close() }()

	sessRuns, err := finalST.ListRuns(ctx, sess.ID)
	if err != nil || len(sessRuns) != 2 || sessRuns[0].Status != store.RunStatusAborted || sessRuns[1].Status != store.RunStatusCompleted {
		t.Fatalf("sess runs = (%+v, %v), want [aborted, completed]", sessRuns, err)
	}
	orphanRuns, err := finalST.ListRuns(ctx, orphanSess.ID)
	if err != nil || len(orphanRuns) != 1 || orphanRuns[0].Status != store.RunStatusFailed {
		t.Fatalf("orphan runs = (%+v, %v), want [failed]", orphanRuns, err)
	}
	orphanAct, err := finalST.GetAction(ctx, orphanActions[0].ID)
	if err != nil || orphanAct.State != store.ActionStateUnknown {
		t.Fatalf("orphan side-effect action = (%+v, %v), want UNKNOWN", orphanAct, err)
	}
	if gotCalls := reqCount.Load(); gotCalls != 2 {
		t.Fatalf("mock LLM total calls = %d, want 2 (orphan run must never replay)", gotCalls)
	}
}
