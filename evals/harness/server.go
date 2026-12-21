package harness

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Server manages a real `eri serve` subprocess and exposes black-box HTTP/SSE clients.
type Server struct {
	BaseURL  string
	Home     *Home
	Client   *http.Client
	cmd      *exec.Cmd
	logs     *lockedBuffer
	doneCh   chan struct{}
	exitErr  atomic.Pointer[error]
	stopOnce sync.Once
}

// StartServer launches a real `eri serve` subprocess on an ephemeral loopback port and waits for /healthz.
func StartServer(t testing.TB, home *Home, extraEnv ...string) *Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral loopback port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	//nolint:gosec // Black-box test harness intentionally launches compiled eri binary.
	cmd := exec.Command(ResolveBinary(t), "serve", "--home", home.HomeDir, "--addr", addr)
	cmd.Dir, cmd.Env = home.WorkDir, CleanEnv(extraEnv...)
	logs := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start eri serve: %v", err)
	}

	doneCh := make(chan struct{})
	srv := &Server{
		BaseURL: "http://" + addr,
		Home:    home,
		Client:  &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}},
		cmd:     cmd,
		logs:    logs,
		doneCh:  doneCh,
	}
	go func() {
		if err := cmd.Wait(); err != nil {
			srv.exitErr.Store(&err)
		}
		close(doneCh)
	}()
	t.Cleanup(srv.Stop)

	if err := srv.waitHealthy(15 * time.Second); err != nil {
		srv.Stop()
		t.Fatalf("eri serve did not become healthy: %v\nlogs:\n%s", err, srv.Logs())
	}
	return srv
}

func (s *Server) waitHealthy(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-s.doneCh:
			var err error
			if ep := s.exitErr.Load(); ep != nil {
				err = *ep
			}
			return fmt.Errorf("process exited prematurely: %w", err)
		default:
		}
		if resp, err := s.Client.Get(s.BaseURL + "/healthz"); err == nil {
			var body struct {
				Status string `json:"status"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && body.Status == "ok" {
				return nil
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	return fmt.Errorf("timeout after %s", timeout)
}

// Stop gracefully interrupts `eri serve` and falls back to Kill after a timeout.
func (s *Server) Stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		if s.cmd != nil && s.cmd.Process != nil {
			_ = s.cmd.Process.Signal(os.Interrupt)
			select {
			case <-s.doneCh:
			case <-time.After(5 * time.Second):
				_ = s.cmd.Process.Kill()
				<-s.doneCh
			}
		}
		if tr, ok := s.Client.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	})
}

// Kill forcefully terminates `eri serve` with SIGKILL/Process.Kill without graceful shutdown.
func (s *Server) Kill(t testing.TB) {
	t.Helper()
	if s == nil || s.cmd == nil || s.cmd.Process == nil {
		t.Fatalf("server process is not running")
	}
	s.stopOnce.Do(func() {
		if err := s.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Fatalf("kill eri serve: %v", err)
		}
		<-s.doneCh
		if tr, ok := s.Client.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	})
}

// Logs returns the combined stdout/stderr output captured from `eri serve`.
func (s *Server) Logs() string {
	if s == nil || s.logs == nil {
		return ""
	}
	return s.logs.String()
}

// DoJSON sends an HTTP JSON request and returns the status code and raw response bytes.
func (s *Server) DoJSON(t testing.TB, method, path string, reqBody, dst any) (int, []byte) {
	t.Helper()
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, path, err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, s.BaseURL+path, bodyReader)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	rawResp, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, path, err)
	}
	if dst != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		if err := json.Unmarshal(rawResp, dst); err != nil {
			t.Fatalf("decode %s %s (status=%d): %v\nbody=%s", method, path, resp.StatusCode, err, string(rawResp))
		}
	}
	return resp.StatusCode, rawResp
}

func (s *Server) mustJSON(t testing.TB, method, path string, reqBody, dst any, wantStatus int) {
	t.Helper()
	if st, raw := s.DoJSON(t, method, path, reqBody, dst); st != wantStatus {
		t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, st, wantStatus, string(raw))
	}
}

// ErrorEnvelope mirrors Eri's standard /api/* JSON error envelope.
type ErrorEnvelope struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// CapabilitiesDTO mirrors GET /api/capabilities.
type CapabilitiesDTO struct {
	Modules []string `json:"modules"`
}

// SendMessageResult mirrors POST /api/sessions/{id}/messages.
type SendMessageResult struct {
	EventID string `json:"event_id"`
	RunID   string `json:"run_id"`
}

// RunDTO mirrors GET /api/runs/{id}.
type RunDTO struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	ErrorMessage string `json:"error_message"`
}

// ActionDTO mirrors items in GET /api/runs/{id}/actions and POST /api/actions/{id}/resolve.
type ActionDTO struct {
	ID             string            `json:"id"`
	SideEffect     bool              `json:"side_effect"`
	State          string            `json:"state"`
	ResultSummary  string            `json:"result_summary"`
	ResultContent  string            `json:"result_content"`
	ResultIsError  bool              `json:"result_is_error"`
	ResultMetadata map[string]string `json:"result_metadata"`
	BlobPath       string            `json:"blob_path"`
}

// MessageDTO mirrors items in GET /api/sessions/{id}/messages.
type MessageDTO struct {
	ID       string          `json:"id"`
	Seq      int64           `json:"seq"`
	Role     string          `json:"role"`
	Content  json.RawMessage `json:"content"`
	Metadata map[string]any  `json:"metadata"`
}

// CreateSession creates a new session configured with modelRef.
func (s *Server) CreateSession(t testing.TB, modelRef string) string {
	t.Helper()
	var resp struct {
		ID string `json:"id"`
	}
	s.mustJSON(t, http.MethodPost, "/api/sessions", map[string]any{"active_model": modelRef}, &resp, http.StatusCreated)
	return resp.ID
}

// BindSessionWorkspace binds a session-dedicated working directory via HTTP API.
func (s *Server) BindSessionWorkspace(t testing.TB, sessionID, rootPath string) {
	t.Helper()
	s.mustJSON(t, http.MethodPut, "/api/sessions/"+sessionID+"/workspace", map[string]any{"root_path": rootPath}, nil, http.StatusOK)
}

// SendMessage enqueues a user message on sessionID.
func (s *Server) SendMessage(t testing.TB, sessionID, text string) SendMessageResult {
	t.Helper()
	var res SendMessageResult
	s.mustJSON(t, http.MethodPost, "/api/sessions/"+sessionID+"/messages", map[string]any{"text": text}, &res, http.StatusAccepted)
	return res
}

// PollUntil repeats fn every 25ms until it returns true or timeout expires.
func PollUntil(t testing.TB, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if fn() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s after %s", desc, timeout)
}

// WaitInboxClaimedRun polls GET /api/inbox/{eventID} until a Run ID is assigned.
func (s *Server) WaitInboxClaimedRun(t testing.TB, eventID string, timeout time.Duration) string {
	t.Helper()
	var runID string
	PollUntil(t, timeout, "inbox claim "+eventID, func() bool {
		var ev struct {
			RunID string `json:"run_id"`
		}
		s.mustJSON(t, http.MethodGet, "/api/inbox/"+eventID, nil, &ev, http.StatusOK)
		runID = ev.RunID
		return runID != ""
	})
	return runID
}

// SendAndWaitRun sends a user message, waits for run claim and terminal completion, and returns the run and actions.
func (s *Server) SendAndWaitRun(t testing.TB, sessionID, text string, timeout time.Duration) (RunDTO, []ActionDTO) {
	t.Helper()
	sent := s.SendMessage(t, sessionID, text)
	runID := sent.RunID
	if runID == "" {
		runID = s.WaitInboxClaimedRun(t, sent.EventID, timeout)
	}
	var run RunDTO
	PollUntil(t, timeout, "run terminal "+runID, func() bool {
		s.mustJSON(t, http.MethodGet, "/api/runs/"+runID, nil, &run, http.StatusOK)
		return run.Status == "completed" || run.Status == "failed" || run.Status == "aborted"
	})
	return run, s.ListActions(t, run.ID)
}

// ListActions fetches all actions recorded under runID.
func (s *Server) ListActions(t testing.TB, runID string) []ActionDTO {
	t.Helper()
	var resp struct {
		Actions []ActionDTO `json:"actions"`
	}
	s.mustJSON(t, http.MethodGet, "/api/runs/"+runID+"/actions", nil, &resp, http.StatusOK)
	return resp.Actions
}

// ListMessages fetches all paginated history messages for sessionID in ascending seq order.
func (s *Server) ListMessages(t testing.TB, sessionID string) []MessageDTO {
	t.Helper()
	var all []MessageDTO
	for marker := ""; ; {
		path := "/api/sessions/" + sessionID + "/messages?limit=200"
		if marker != "" {
			path += "&marker=" + marker
		}
		var page struct {
			Items      []MessageDTO `json:"items"`
			NextMarker string       `json:"next_marker"`
			HasMore    bool         `json:"has_more"`
		}
		s.mustJSON(t, http.MethodGet, path, nil, &page, http.StatusOK)
		all = append(all, page.Items...)
		if !page.HasMore || page.NextMarker == "" {
			return all
		}
		marker = page.NextMarker
	}
}

// Capabilities fetches GET /api/capabilities.
func (s *Server) Capabilities(t testing.TB) CapabilitiesDTO {
	t.Helper()
	var capDTO CapabilitiesDTO
	s.mustJSON(t, http.MethodGet, "/api/capabilities", nil, &capDTO, http.StatusOK)
	return capDTO
}

// SSEEvent represents one parsed Server-Sent Events frame from GET /api/events.
type SSEEvent struct {
	ID, Event, Data string
}

// SSEReader streams parsed frames from an open GET /api/events connection.
type SSEReader struct {
	resp    *http.Response
	scanner *bufio.Scanner
}

// OpenSSE opens a live GET /api/events stream using a dedicated non-timeout HTTP client.
func (s *Server) OpenSSE(ctx context.Context, rawQuery string) (*SSEReader, error) {
	u := s.BaseURL + "/api/events"
	if rawQuery != "" {
		u += "?" + strings.TrimPrefix(rawQuery, "?")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	//nolint:bodyclose // Caller owns response body lifetime via SSEReader.Close.
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return nil, fmt.Errorf("open SSE status=%d body=%s", resp.StatusCode, string(body))
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	return &SSEReader{resp: resp, scanner: sc}, nil
}

// Next reads the next non-comment SSE event frame until EOF or context cancellation.
func (r *SSEReader) Next() (SSEEvent, error) {
	var ev SSEEvent
	var data []string
	for r.scanner.Scan() {
		line := r.scanner.Text()
		if line == "" {
			if ev.ID != "" || ev.Event != "" || len(data) > 0 {
				ev.Data = strings.Join(data, "\n")
				return ev, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		k, v, _ := strings.Cut(line, ":")
		switch k {
		case "id":
			ev.ID = strings.TrimPrefix(v, " ")
		case "event":
			ev.Event = strings.TrimPrefix(v, " ")
		case "data":
			data = append(data, strings.TrimPrefix(v, " "))
		}
	}
	if err := r.scanner.Err(); err != nil {
		return SSEEvent{}, err
	}
	return SSEEvent{}, io.EOF
}

// Close terminates the underlying SSE HTTP response stream.
func (r *SSEReader) Close() error {
	if r == nil || r.resp == nil || r.resp.Body == nil {
		return nil
	}
	return r.resp.Body.Close()
}

// CLIEvent mirrors one NDJSON event emitted by `eri run --json`.
type CLIEvent struct {
	Type string `json:"type"`
}

// CLIResult captures the exit code, raw streams, and parsed NDJSON events from `eri run --json`.
type CLIResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
	Events   []CLIEvent
}

// RunCLIJSON runs `eri run --home <home> --json ...` and parses its NDJSON stdout stream.
func RunCLIJSON(t testing.TB, home *Home, extraEnv []string, extraArgs ...string) CLIResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	//nolint:gosec // Black-box test harness intentionally launches compiled eri binary.
	cmd := exec.CommandContext(ctx, ResolveBinary(t), append([]string{"run", "--home", home.HomeDir, "--json"}, extraArgs...)...)
	cmd.Dir, cmd.Env = home.WorkDir, CleanEnv(extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	exitCode := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("exec eri run: %v", err)
		}
		exitCode = ee.ExitCode()
	}

	var events []CLIEvent
	sc := bufio.NewScanner(bytes.NewReader(stdout.Bytes()))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			var ev CLIEvent
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				t.Fatalf("parse eri run --json line %q: %v", line, err)
			}
			events = append(events, ev)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan eri run --json stdout: %v", err)
	}
	return CLIResult{ExitCode: exitCode, Stdout: stdout.String(), Stderr: stderr.String(), Events: events}
}
