//go:build e2e

package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	"github.com/wax0629/eri/pkg/core/tool"
)

const slice1WaitTimeout = 10 * time.Second

// -----------------------------------------------------------------------------
// Counting Tools & Gated Replay Provider Fixtures
// -----------------------------------------------------------------------------

type slice1CountingTool struct {
	name       string
	sideEffect tool.SideEffect
	prefix     string
	calls      atomic.Int32
	mu         sync.Mutex
	inputs     []string
}

func (ct *slice1CountingTool) Name() string                { return ct.name }
func (ct *slice1CountingTool) Description() string         { return "slice1 e2e counting tool: " + ct.name }
func (ct *slice1CountingTool) Schema() json.RawMessage     { return json.RawMessage(`{"type":"object"}`) }
func (ct *slice1CountingTool) SideEffect() tool.SideEffect { return ct.sideEffect }
func (ct *slice1CountingTool) Execute(_ context.Context, call tool.Call) (tool.Result, error) {
	ct.calls.Add(1)
	raw := string(bytes.TrimSpace(call.Input))
	ct.mu.Lock()
	ct.inputs = append(ct.inputs, raw)
	ct.mu.Unlock()
	return tool.Result{
		Output: ct.prefix + ":" + raw,
		Metadata: map[string]string{
			"tool": ct.name,
		},
	}, nil
}

func (ct *slice1CountingTool) Inputs() []string {
	ct.mu.Lock()
	defer ct.mu.Unlock()
	return slices.Clone(ct.inputs)
}

// gatedReplayProvider wraps a ReplayProvider and pauses turn 0 after emitting gateAfter
// events until release is closed. This makes mid-stream SSE disconnect/reconnect deterministic.
type gatedReplayProvider struct {
	inner     *model.ReplayProvider
	gateAfter int
	release   <-chan struct{}
	gatedOnce sync.Once
	turnCount atomic.Int32
}

func (g *gatedReplayProvider) Name() string { return g.inner.Name() }

func (g *gatedReplayProvider) Stream(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	turn := g.turnCount.Add(1)
	src, err := g.inner.Stream(ctx, req)
	if err != nil || turn != 1 || g.gateAfter <= 0 || g.release == nil {
		return src, err
	}
	out := make(chan model.StreamEvent)
	go func() {
		defer close(out)
		emitted := 0
		for ev := range src {
			select {
			case <-ctx.Done():
				return
			case out <- ev:
			}
			emitted++
			if emitted == g.gateAfter {
				g.gatedOnce.Do(func() {
					select {
					case <-ctx.Done():
					case <-g.release:
					}
				})
			}
		}
	}()
	return out, nil
}

// -----------------------------------------------------------------------------
// E2E HTTP Client & DTO Helpers
// -----------------------------------------------------------------------------

type e2eAPIClient struct {
	baseURL string
	client  *http.Client
}

func newDirectE2ETransport() *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return tr
}

func newE2EAPIClient(baseURL string) *e2eAPIClient {
	return &e2eAPIClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		client: &http.Client{
			Timeout:   slice1WaitTimeout,
			Transport: newDirectE2ETransport(),
		},
	}
}

func (c *e2eAPIClient) doJSON(t *testing.T, method, path string, body any, wantStatus int) ([]byte, http.Header) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s request: %v", method, path, err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, c.baseURL+path, reader)
	if err != nil {
		t.Fatalf("build request %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s failed: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response %s %s: %v", method, path, err)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s status = %d, want %d; body=%s", method, path, resp.StatusCode, wantStatus, string(rawResp))
	}
	if strings.HasPrefix(path, "/api/") {
		if wantStatus != http.StatusNoContent {
			ct := resp.Header.Get("Content-Type")
			if !strings.HasPrefix(ct, "application/json") {
				t.Fatalf("%s %s Content-Type = %q, want application/json", method, path, ct)
			}
		}
		_ = parseSnapshotCursor(t, resp.Header)
	}
	return rawResp, resp.Header.Clone()
}

func parseSnapshotCursor(t *testing.T, h http.Header) core.EventCursor {
	t.Helper()
	inst := strings.TrimSpace(h.Get(server.EventInstanceHeader))
	seqRaw := strings.TrimSpace(h.Get(server.SnapshotSeqHeader))
	if inst == "" {
		t.Fatalf("missing %s header", server.EventInstanceHeader)
	}
	seq, err := strconv.ParseUint(seqRaw, 10, 64)
	if err != nil {
		t.Fatalf("invalid %s header %q: %v", server.SnapshotSeqHeader, seqRaw, err)
	}
	return core.EventCursor{InstanceID: inst, Seq: seq}
}

func mustDecodeJSON[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode JSON failed: %v\nraw=%s", err, string(raw))
	}
	return out
}

type e2eSessionDTO struct {
	ID              string     `json:"id"`
	ProjectID       string     `json:"project_id"`
	ParentSessionID string     `json:"parent_session_id"`
	ForkedUpToSeq   int64      `json:"forked_up_to_seq"`
	Title           string     `json:"title"`
	ActiveModel     string     `json:"active_model"`
	Paused          bool       `json:"paused"`
	ArchivedAt      *time.Time `json:"archived_at"`
	Version         int64      `json:"version"`
}

type e2eMessageDTO struct {
	ID         string               `json:"id"`
	SessionID  string               `json:"session_id"`
	Seq        int64                `json:"seq"`
	RunID      string               `json:"run_id,omitempty"`
	StepNo     int                  `json:"step_no"`
	Role       model.Role           `json:"role"`
	Content    []model.ContentBlock `json:"content"`
	Provider   string               `json:"provider,omitempty"`
	Model      string               `json:"model,omitempty"`
	StopReason model.StopReason     `json:"stop_reason,omitempty"`
	Usage      *model.Usage         `json:"usage"`
	Cost       model.Cost           `json:"cost"`
}

type e2eSendMessageDTO struct {
	EventID        string                 `json:"event_id"`
	IdempotencyKey string                 `json:"idempotency_key"`
	SessionID      string                 `json:"session_id"`
	Status         store.InboxEventStatus `json:"status"`
	RunID          string                 `json:"run_id"`
	Deduplicated   bool                   `json:"deduplicated"`
}

type e2eRunDTO struct {
	ID           string             `json:"id"`
	SessionID    string             `json:"session_id"`
	Status       store.RunStatus    `json:"status"`
	CurrentStep  int                `json:"current_step"`
	StopReason   model.StopReason   `json:"stop_reason"`
	ErrorMessage string             `json:"error_message"`
	UsageTotal   model.UsageSummary `json:"usage_total"`
}

type e2eActionDTO struct {
	ID             string            `json:"id"`
	RunID          string            `json:"run_id"`
	StepNo         int               `json:"step_no"`
	ActionIndex    int               `json:"action_index"`
	ToolUseID      string            `json:"tool_use_id"`
	ToolName       string            `json:"tool_name"`
	SideEffect     bool              `json:"side_effect"`
	State          store.ActionState `json:"state"`
	ResultContent  string            `json:"result_content"`
	ResultIsError  bool              `json:"result_is_error"`
	ResultMetadata map[string]string `json:"result_metadata"`
}

type e2eRunActionsDTO struct {
	RunID   string         `json:"run_id"`
	Actions []e2eActionDTO `json:"actions"`
}

type e2eAuthListDTO struct {
	Credentials []model.AuthCredentialView `json:"credentials"`
}

type e2eHealthDTO struct {
	Status  string `json:"status"`
	HomeDir string `json:"home_dir"`
}

type e2eLSSessionDTO struct {
	ID          string `json:"id"`
	ActiveModel string `json:"active_model"`
	State       string `json:"state"`
	LastRun     *struct {
		ID          string           `json:"id"`
		Status      store.RunStatus  `json:"status"`
		CurrentStep int              `json:"current_step"`
		StopReason  model.StopReason `json:"stop_reason"`
	} `json:"last_run"`
}

// -----------------------------------------------------------------------------
// Wire-Level SSE Reader
// -----------------------------------------------------------------------------

type e2eSSEFrame struct {
	ID        string
	EventType string
	Data      string
	Event     core.Event
}

type e2eSSEStream struct {
	resp      *http.Response
	cancel    context.CancelFunc
	frames    chan e2eSSEFrame
	doneCh    chan struct{}
	readErr   error
	closeOnce sync.Once
}

func openE2ESSE(t *testing.T, baseURL string, query url.Values, lastEventID string) (*e2eSSEStream, core.EventCursor) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	u := strings.TrimRight(baseURL, "/") + "/api/events"
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		cancel()
		t.Fatalf("build SSE request %s: %v", u, err)
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	client := &http.Client{Transport: newDirectE2ETransport()}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("open SSE %s failed: %v", u, err)
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		cancel()
		t.Fatalf("GET %s status = %d, want 200; body=%s", u, resp.StatusCode, string(raw))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		_ = resp.Body.Close()
		cancel()
		t.Fatalf("GET %s Content-Type = %q, want text/event-stream", u, ct)
	}
	cursor := parseSnapshotCursor(t, resp.Header)

	s := &e2eSSEStream{
		resp:   resp,
		cancel: cancel,
		frames: make(chan e2eSSEFrame, 256),
		doneCh: make(chan struct{}),
	}
	go s.readLoop()
	return s, cursor
}

func (s *e2eSSEStream) readLoop() {
	defer func() {
		close(s.frames)
		close(s.doneCh)
	}()
	scanner := bufio.NewScanner(s.resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var (
		id        string
		eventType string
		dataLines []string
	)
	flush := func() error {
		if id == "" && eventType == "" && len(dataLines) == 0 {
			return nil
		}
		rawData := strings.Join(dataLines, "\n")
		var ev core.Event
		if err := json.Unmarshal([]byte(rawData), &ev); err != nil {
			return fmt.Errorf("decode SSE frame data %q: %w", rawData, err)
		}
		frame := e2eSSEFrame{
			ID:        id,
			EventType: eventType,
			Data:      rawData,
			Event:     ev,
		}
		id, eventType, dataLines = "", "", nil
		s.frames <- frame
		return nil
	}

	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if err := flush(); err != nil {
				s.readErr = err
				return
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, hasColon := strings.Cut(line, ":")
		if hasColon && strings.HasPrefix(value, " ") {
			value = value[1:]
		}
		switch field {
		case "id":
			id = value
		case "event":
			eventType = value
		case "data":
			dataLines = append(dataLines, value)
		}
	}
	if err := scanner.Err(); err != nil {
		s.readErr = err
		return
	}
	if err := flush(); err != nil {
		s.readErr = err
		return
	}
	s.readErr = io.EOF
}

func (s *e2eSSEStream) nextFrame(t *testing.T, timeout time.Duration) (e2eSSEFrame, bool) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case frame, ok := <-s.frames:
		return frame, ok
	case <-timer.C:
		t.Fatalf("timed out after %s waiting for SSE frame", timeout)
		return e2eSSEFrame{}, false
	}
}

func (s *e2eSSEStream) waitClosed(t *testing.T, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case frame, ok := <-s.frames:
			if !ok {
				<-s.doneCh
				if s.readErr != nil && !errors.Is(s.readErr, io.EOF) {
					t.Fatalf("SSE stream closed with unexpected error: %v", s.readErr)
				}
				return
			}
			t.Fatalf("expected SSE stream to close after resync_required, got extra frame: %+v", frame)
		case <-timer.C:
			t.Fatalf("timed out after %s waiting for SSE stream to close", timeout)
		}
	}
}

func (s *e2eSSEStream) Close() {
	s.closeOnce.Do(func() {
		s.cancel()
		_ = s.resp.Body.Close()
		for range s.frames {
		}
		<-s.doneCh
	})
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if fn() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, desc)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func waitLatestSessionRunTerminal(t *testing.T, api *e2eAPIClient, sessionID string) e2eRunDTO {
	t.Helper()
	var got e2eRunDTO
	waitForCondition(t, slice1WaitTimeout, "latest run for session "+sessionID+" terminal", func() bool {
		raw, _ := api.doJSON(t, http.MethodGet, "/api/sessions/"+sessionID+"/runs?limit=1", nil, http.StatusOK)
		page := mustDecodeJSON[server.PageResponse[e2eRunDTO]](t, raw)
		if len(page.Items) == 0 {
			return false
		}
		got = page.Items[0]
		return got.Status.IsTerminal()
	})
	return got
}

// -----------------------------------------------------------------------------
// Loopback OpenAI Chat Completions SSE Stub ($0 Offline)
// -----------------------------------------------------------------------------

type loopbackOpenAIRequest struct {
	AuthHeader string
	Model      string
	Stream     bool
	Messages   []map[string]any
}

type loopbackOpenAITurn struct {
	Deltas           []string
	PromptTokens     int64
	CachedTokens     int64
	CompletionTokens int64
	ReasoningTokens  int64
}

type loopbackOpenAIStub struct {
	Server *httptest.Server

	mu       sync.Mutex
	turns    []loopbackOpenAITurn
	next     int
	requests []loopbackOpenAIRequest
}

func startLoopbackOpenAIStub(t *testing.T, expectedBearer string, turns []loopbackOpenAITurn) *loopbackOpenAIStub {
	t.Helper()
	stub := &loopbackOpenAIStub{turns: slices.Clone(turns)}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if expectedBearer != "" && auth != "Bearer "+expectedBearer {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key","type":"authentication_error"}}`))
			return
		}
		var payload struct {
			Model    string           `json:"model"`
			Stream   bool             `json:"stream"`
			Messages []map[string]any `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}

		stub.mu.Lock()
		stub.requests = append(stub.requests, loopbackOpenAIRequest{
			AuthHeader: auth,
			Model:      payload.Model,
			Stream:     payload.Stream,
			Messages:   payload.Messages,
		})
		if stub.next >= len(stub.turns) {
			stub.mu.Unlock()
			http.Error(w, "stub turns exhausted", http.StatusInternalServerError)
			return
		}
		turn := stub.turns[stub.next]
		stub.next++
		stub.mu.Unlock()

		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)

		for _, delta := range turn.Deltas {
			chunk := map[string]any{
				"id":     "chatcmpl-loopback",
				"object": "chat.completion.chunk",
				"model":  payload.Model,
				"choices": []map[string]any{
					{
						"index": 0,
						"delta": map[string]any{"content": delta},
					},
				},
			}
			raw, _ := json.Marshal(chunk)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
			flusher.Flush()
		}

		finishChunk := map[string]any{
			"id":     "chatcmpl-loopback",
			"object": "chat.completion.chunk",
			"model":  payload.Model,
			"choices": []map[string]any{
				{
					"index":         0,
					"delta":         map[string]any{},
					"finish_reason": "stop",
				},
			},
		}
		rawFinish, _ := json.Marshal(finishChunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", rawFinish)
		flusher.Flush()

		usageChunk := map[string]any{
			"id":      "chatcmpl-loopback",
			"object":  "chat.completion.chunk",
			"model":   payload.Model,
			"choices": []any{},
			"usage": map[string]any{
				"prompt_tokens":     turn.PromptTokens,
				"completion_tokens": turn.CompletionTokens,
				"prompt_tokens_details": map[string]any{
					"cached_tokens": turn.CachedTokens,
				},
				"completion_tokens_details": map[string]any{
					"reasoning_tokens": turn.ReasoningTokens,
				},
			},
		}
		rawUsage, _ := json.Marshal(usageChunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", rawUsage)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	})

	stub.Server = httptest.NewServer(mux)
	t.Cleanup(stub.Server.Close)
	return stub
}

func (s *loopbackOpenAIStub) Requests() []loopbackOpenAIRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// -----------------------------------------------------------------------------
// Real `eri serve` Process-Entry Harness
// -----------------------------------------------------------------------------

type runningServeHandle struct {
	endpoint core.ServerEndpoint
	baseURL  string
	cancel   context.CancelFunc
	doneCh   chan int
	stdout   *lockedBuffer
	stderr   *lockedBuffer
}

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

func startRealServe(t *testing.T, home string) *runningServeHandle {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stdout := &lockedBuffer{}
	stderr := &lockedBuffer{}
	doneCh := make(chan int, 1)

	go func() {
		doneCh <- cli.Run(ctx, []string{"serve", "--home", home, "--addr", "127.0.0.1:0"}, stdout, stderr)
	}()

	var ep core.ServerEndpoint
	var baseURL string
	probeClient := &http.Client{Timeout: 500 * time.Millisecond, Transport: newDirectE2ETransport()}

	waitForCondition(t, slice1WaitTimeout, "real eri serve ready", func() bool {
		select {
		case code := <-doneCh:
			t.Fatalf("eri serve exited prematurely with code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		default:
		}
		readEP, err := core.ReadServerEndpoint(home)
		if err != nil || readEP.Addr == "" || readEP.InstanceID == "" {
			return false
		}
		candidate := "http://" + readEP.Addr
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, candidate+"/healthz", nil)
		if err != nil {
			return false
		}
		resp, err := probeClient.Do(req)
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return false
		}
		var health e2eHealthDTO
		if err := json.NewDecoder(resp.Body).Decode(&health); err != nil || health.Status != "ok" {
			return false
		}
		ep = readEP
		baseURL = candidate
		return true
	})

	h := &runningServeHandle{
		endpoint: ep,
		baseURL:  baseURL,
		cancel:   cancel,
		doneCh:   doneCh,
		stdout:   stdout,
		stderr:   stderr,
	}
	return h
}

func (h *runningServeHandle) Stop(t *testing.T) {
	t.Helper()
	h.cancel()
	select {
	case code := <-h.doneCh:
		if code != 0 {
			t.Fatalf("eri serve graceful shutdown exited code=%d, want 0; stdout=%q stderr=%q", code, h.stdout.String(), h.stderr.String())
		}
	case <-time.After(slice1WaitTimeout):
		t.Fatalf("timed out waiting for eri serve graceful shutdown; stderr=%q", h.stderr.String())
	}
}

// =============================================================================
// 1. Component Closed-Loop Layer
//    (core.New + server.New + httptest + ReplayProvider + Read/Mutate Tools)
// =============================================================================

func TestSlice1ComponentClosedLoop(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), "slice1-component-home")
	const (
		plainSecret = "sk-plain-secret-1234567890-wxyz"
		envSecret   = "sk-env-secret-9876543210-abcd"
		envVarName  = "E2E_SLICE1_ENV_KEY"
		unsetEnvVar = "E2E_SLICE1_UNSET_KEY"
	)

	authStore, err := model.OpenAuthStore(
		filepath.Join(home, "auth.json"),
		model.WithEnvLookup(testkit.EnvLookup(map[string]string{
			envVarName: envSecret,
		})),
	)
	if err != nil {
		t.Fatalf("OpenAuthStore: %v", err)
	}

	readTool := &slice1CountingTool{name: "slice1_read", sideEffect: tool.SideEffectReadOnly, prefix: "read"}
	mutateTool := &slice1CountingTool{name: "slice1_mutate", sideEffect: tool.SideEffectMutating, prefix: "mutated"}

	// Priced provider runs a 3-step loop: Step 1 read-only tool -> Step 2 mutating tool -> Step 3 final text.
	step1Usage := testkit.UsageWithCache(1000, 500, 200, 100, 50)
	step2Usage := testkit.UsageWithCache(400, 600, 0, 150, 0)
	step3Usage := testkit.UsageWithCache(300, 900, 0, 250, 50)

	replayPriced := model.NewReplayProvider([]model.ReplayTurn{
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "step1-inspecting"},
				{Type: model.StreamEventToolUseStart, ToolUseID: "call_read_1", ToolName: "slice1_read"},
				{Type: model.StreamEventToolUseEnd, ToolUseID: "call_read_1", ToolName: "slice1_read", ToolInput: json.RawMessage(`{"path":"go.mod"}`)},
				{Type: model.StreamEventUsage, Usage: step1Usage},
				{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
			},
		},
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "step2-mutating"},
				{Type: model.StreamEventToolUseStart, ToolUseID: "call_mutate_1", ToolName: "slice1_mutate"},
				{Type: model.StreamEventToolUseEnd, ToolUseID: "call_mutate_1", ToolName: "slice1_mutate", ToolInput: json.RawMessage(`{"op":"touch","target":"demo.txt"}`)},
				{Type: model.StreamEventUsage, Usage: step2Usage},
				{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
			},
		},
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "step3-"},
				{Type: model.StreamEventTextDelta, Delta: "complete"},
				{Type: model.StreamEventUsage, Usage: step3Usage},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		},
	}, model.WithReplayName("priced"))

	// Unpriced provider runs 1 step with usage but no configured pricing -> cost_usd MUST be null, never 0.
	unpricedUsage := testkit.UsageWithCache(2000, 1000, 0, 400, 100)
	replayUnpriced := model.NewReplayProvider([]model.ReplayTurn{
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "unpriced-reply"},
				{Type: model.StreamEventUsage, Usage: unpricedUsage},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		},
	}, model.WithReplayName("unpriced"))

	rt, err := core.New(
		core.WithHome(home),
		core.WithAuthStore(authStore),
		core.WithTools(readTool, mutateTool),
		core.WithProvider("priced", replayPriced),
		core.WithProvider("unpriced", replayUnpriced),
		core.WithPollInterval(20*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() {
		if err := rt.Close(); err != nil {
			t.Errorf("rt.Close: %v", err)
		}
	})
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("rt.Start: %v", err)
	}

	srv, err := server.New(rt)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(srv.Close)

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	api := newE2EAPIClient(ts.URL)

	// --- Stage 1: Configure providers, plaintext + ${ENV_VAR} auth, verify redaction & probes ---
	pricing := testkit.WithReasoningRate(testkit.Pricing(model.PricingSourceConfigured, 2.0, 0.5, 1.0, 8.0), 12.0)

	api.doJSON(t, http.MethodPut, "/api/providers/priced", map[string]any{
		"name":     "Priced Provider",
		"wire_api": model.WireAPIOpenAICompletions,
		"base_url": "https://priced.local/v1",
		"models": []model.ModelConfig{
			testkit.ModelCfg("m-priced", func(c *model.ModelConfig) {
				c.DisplayName = "Priced Model"
				c.Pricing = pricing
			}),
		},
	}, http.StatusOK)

	api.doJSON(t, http.MethodPut, "/api/providers/unpriced", map[string]any{
		"name":     "Unpriced Provider",
		"wire_api": model.WireAPIAnthropicMessages,
		"base_url": "https://unpriced.local",
		"models": []model.ModelConfig{
			testkit.ModelCfg("m-unpriced", func(c *model.ModelConfig) {
				c.DisplayName = "Unpriced Model"
			}),
		},
	}, http.StatusOK)

	api.doJSON(t, http.MethodPut, "/api/models/favorites", map[string]any{
		"favorites": []string{"priced/m-priced"},
	}, http.StatusOK)

	rawPutPlain, _ := api.doJSON(t, http.MethodPut, "/api/auth/priced", map[string]any{
		"type":   model.AuthTypeAPIKey,
		"key":    plainSecret,
		"header": "x-api-key",
	}, http.StatusOK)
	rawPutEnv, _ := api.doJSON(t, http.MethodPut, "/api/auth/unpriced", map[string]any{
		"type":  model.AuthTypeBearer,
		"token": "${" + envVarName + "}",
	}, http.StatusOK)
	rawPutMissing, _ := api.doJSON(t, http.MethodPut, "/api/auth/missing", map[string]any{
		"type":  model.AuthTypeBearer,
		"token": "${" + unsetEnvVar + "}",
	}, http.StatusOK)

	rawAuthList, _ := api.doJSON(t, http.MethodGet, "/api/auth", nil, http.StatusOK)
	rawAuthEnvGet, _ := api.doJSON(t, http.MethodGet, "/api/auth/unpriced", nil, http.StatusOK)

	// Strict redaction check across every auth response payload.
	for name, payload := range map[string][]byte{
		"PUT /api/auth/priced":   rawPutPlain,
		"PUT /api/auth/unpriced": rawPutEnv,
		"PUT /api/auth/missing":  rawPutMissing,
		"GET /api/auth":          rawAuthList,
		"GET /api/auth/unpriced": rawAuthEnvGet,
	} {
		s := string(payload)
		if strings.Contains(s, plainSecret) || strings.Contains(s, envSecret) {
			t.Fatalf("%s leaked plaintext/expanded secret: %s", name, s)
		}
	}

	authList := mustDecodeJSON[e2eAuthListDTO](t, rawAuthList)
	if len(authList.Credentials) != 3 {
		t.Fatalf("GET /api/auth count = %d, want 3", len(authList.Credentials))
	}
	byProvider := make(map[string]model.AuthCredentialView, 3)
	for _, c := range authList.Credentials {
		byProvider[c.Provider] = c
	}
	if v := byProvider["priced"]; !v.Configured || v.MaskedValue != "sk-****wxyz" || v.Header != "x-api-key" {
		t.Fatalf("unexpected redacted view for priced: %+v", v)
	}
	if v := byProvider["unpriced"]; !v.Configured || v.MaskedValue != "sk-****abcd" || !slices.Equal(v.EnvVars, []string{envVarName}) {
		t.Fatalf("unexpected redacted view for unpriced: %+v", v)
	}
	if v := byProvider["missing"]; v.Configured || v.MaskedValue != "" || !slices.Equal(v.EnvVars, []string{unsetEnvVar}) {
		t.Fatalf("unexpected redacted view for missing env var: %+v", v)
	}

	// Verify auth.json on disk keeps ${ENV_VAR} placeholder verbatim and never writes expanded env value.
	diskAuth, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil {
		t.Fatalf("read auth.json: %v", err)
	}
	if !strings.Contains(string(diskAuth), "${"+envVarName+"}") || strings.Contains(string(diskAuth), envSecret) {
		t.Fatalf("auth.json must preserve ${ENV_VAR} placeholder and never persist expanded value: %s", string(diskAuth))
	}

	// Verify GET /api/models contract: favorites are pinned at top and excluded from remaining provider groups.
	rawModels, _ := api.doJSON(t, http.MethodGet, "/api/models", nil, http.StatusOK)
	grouped := mustDecodeJSON[model.GroupedModels](t, rawModels)
	if len(grouped.Favorites) != 1 || grouped.Favorites[0].Ref != "priced/m-priced" {
		t.Fatalf("unexpected favorites in GET /api/models: %+v", grouped.Favorites)
	}
	if len(grouped.Providers) != 1 || grouped.Providers[0].ProviderID != "unpriced" ||
		len(grouped.Providers[0].Models) != 1 || grouped.Providers[0].Models[0].Ref != "unpriced/m-unpriced" {
		t.Fatalf("unexpected remaining provider groups in GET /api/models: %+v", grouped.Providers)
	}

	// Verify GET /api/capabilities and GET /healthz.
	rawCaps, _ := api.doJSON(t, http.MethodGet, "/api/capabilities", nil, http.StatusOK)
	caps := mustDecodeJSON[server.Capabilities](t, rawCaps)
	if !slices.Contains(caps.Modules, "core") || caps.Packs == nil {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	rawHealth, healthHdr := api.doJSON(t, http.MethodGet, "/healthz", nil, http.StatusOK)
	if healthHdr.Get(server.SnapshotSeqHeader) != "" {
		t.Fatalf("/healthz must not include %s header", server.SnapshotSeqHeader)
	}
	health := mustDecodeJSON[e2eHealthDTO](t, rawHealth)
	if health.Status != "ok" || health.HomeDir == "" {
		t.Fatalf("unexpected /healthz body: %+v", health)
	}

	// --- Stage 2: Multi-step (read-only + mutating) tools & global SSE ---
	rawSess, sessHdr := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{
		"title":        "slice1-tools-session",
		"active_model": "priced/m-priced",
	}, http.StatusCreated)
	sess := mustDecodeJSON[e2eSessionDTO](t, rawSess)
	snapCursor := parseSnapshotCursor(t, sessHdr)

	sseStream, _ := openE2ESSE(t, ts.URL, url.Values{
		"after_seq":   {strconv.FormatUint(snapCursor.Seq, 10)},
		"instance_id": {snapCursor.InstanceID},
		"session_id":  {sess.ID},
	}, "")
	defer sseStream.Close()

	// Submit user message with explicit idempotency key and verify deduplicated retry.
	rawSend1, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", map[string]any{
		"idempotency_key": "slice1-idem-1",
		"text":            "inspect go.mod and touch demo.txt",
	}, http.StatusAccepted)
	send1 := mustDecodeJSON[e2eSendMessageDTO](t, rawSend1)
	if send1.Deduplicated {
		t.Fatalf("first message submission unexpectedly deduplicated: %+v", send1)
	}
	rawSendDup, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", map[string]any{
		"idempotency_key": "slice1-idem-1",
		"text":            "inspect go.mod and touch demo.txt",
	}, http.StatusAccepted)
	sendDup := mustDecodeJSON[e2eSendMessageDTO](t, rawSendDup)
	if !sendDup.Deduplicated || sendDup.EventID != send1.EventID {
		t.Fatalf("idempotent retry mismatch: got %+v, want event_id=%s deduplicated=true", sendDup, send1.EventID)
	}

	// Collect SSE events until run.finished and validate strict monotonic ordering & composite IDs.
	var (
		prevSeq     = snapCursor.Seq
		runID       string
		stepNos     []int
		streamText  strings.Builder
		actionCount int
		msgAppends  int
		finished    bool
	)
	for !finished {
		frame, ok := sseStream.nextFrame(t, slice1WaitTimeout)
		if !ok {
			t.Fatalf("SSE stream closed before run.finished")
		}
		ev := frame.Event
		if ev.InstanceID != snapCursor.InstanceID {
			t.Fatalf("SSE event instance_id = %q, want %q", ev.InstanceID, snapCursor.InstanceID)
		}
		if ev.Seq <= prevSeq {
			t.Fatalf("SSE event seq = %d not strictly greater than prev %d (type=%s)", ev.Seq, prevSeq, ev.Type)
		}
		wantFrameID := core.EventCursor{InstanceID: ev.InstanceID, Seq: ev.Seq}.String()
		if frame.ID != wantFrameID {
			t.Fatalf("SSE frame id = %q, want %q", frame.ID, wantFrameID)
		}
		if frame.EventType != string(ev.Type) {
			t.Fatalf("SSE event header = %q, want %q", frame.EventType, ev.Type)
		}
		prevSeq = ev.Seq

		switch ev.Type {
		case core.EventRunStarted:
			runID = ev.RunID
		case core.EventRunStepStarted:
			stepNos = append(stepNos, ev.StepNo)
		case core.EventStreamEvent:
			if ev.Stream != nil && ev.Stream.Type == model.StreamEventTextDelta {
				streamText.WriteString(ev.Stream.Delta)
			}
		case core.EventActionUpdated:
			actionCount++
		case core.EventMessageAppended:
			msgAppends++
		case core.EventRunFinished:
			var fin core.RunEventData
			if err := json.Unmarshal(ev.Data, &fin); err != nil {
				t.Fatalf("decode run.finished: %v", err)
			}
			if fin.Status != store.RunStatusCompleted {
				t.Fatalf("run.finished status = %q, want completed", fin.Status)
			}
			if runID == "" {
				runID = ev.RunID
			}
			finished = true
		}
	}

	if runID == "" {
		t.Fatalf("expected non-empty runID from SSE events")
	}
	if !slices.Equal(stepNos, []int{1, 2, 3}) {
		t.Fatalf("observed run.step.started step_nos = %v, want [1 2 3]", stepNos)
	}
	if streamText.String() != "step1-inspectingstep2-mutatingstep3-complete" {
		t.Fatalf("combined SSE text_delta = %q, want %q", streamText.String(), "step1-inspectingstep2-mutatingstep3-complete")
	}
	if actionCount == 0 || msgAppends < 5 {
		t.Fatalf("unexpected event counts: action.updated=%d message.appended=%d", actionCount, msgAppends)
	}
	if readTool.calls.Load() != 1 || mutateTool.calls.Load() != 1 {
		t.Fatalf("tool call counts = (read=%d, mutate=%d), want (1, 1)", readTool.calls.Load(), mutateTool.calls.Load())
	}
	if !slices.Equal(readTool.Inputs(), []string{`{"path":"go.mod"}`}) {
		t.Fatalf("readTool inputs = %v", readTool.Inputs())
	}
	if !slices.Equal(mutateTool.Inputs(), []string{`{"op":"touch","target":"demo.txt"}`}) {
		t.Fatalf("mutateTool inputs = %v", mutateTool.Inputs())
	}

	// Verify GET /api/runs/{id}/actions ordering, side_effect flags, and ACCEPTED states.
	rawActions, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+runID+"/actions", nil, http.StatusOK)
	actionsResp := mustDecodeJSON[e2eRunActionsDTO](t, rawActions)
	if actionsResp.RunID != runID || len(actionsResp.Actions) != 2 {
		t.Fatalf("GET /api/runs/%s/actions = %+v, want 2 actions", runID, actionsResp)
	}
	a0, a1 := actionsResp.Actions[0], actionsResp.Actions[1]
	if a0.StepNo != 1 || a0.ActionIndex != 0 || a0.ToolName != "slice1_read" || a0.SideEffect || a0.State != store.ActionStateAccepted || a0.ResultContent != `read:{"path":"go.mod"}` {
		t.Fatalf("unexpected action[0]: %+v", a0)
	}
	if a1.StepNo != 2 || a1.ActionIndex != 0 || a1.ToolName != "slice1_mutate" || !a1.SideEffect || a1.State != store.ActionStateAccepted || a1.ResultContent != `mutated:{"op":"touch","target":"demo.txt"}` {
		t.Fatalf("unexpected action[1]: %+v", a1)
	}

	// --- Stage 3: 5-Bucket Usage Accounting (Exact Pricing + Unknown Cost == null) ---
	rawRun, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+runID, nil, http.StatusOK)
	runObj := mustDecodeJSON[e2eRunDTO](t, rawRun)
	wantTokens := model.TokenTotals{
		UncachedInputTokens: 1000 + 400 + 300,
		CacheReadTokens:     500 + 600 + 900,
		CacheWriteTokens:    200 + 0 + 0,
		OutputTokens:        100 + 150 + 250,
		ReasoningTokens:     50 + 0 + 50,
	}
	if runObj.UsageTotal.Tokens != wantTokens {
		t.Fatalf("run usage_total.tokens = %+v, want %+v", runObj.UsageTotal.Tokens, wantTokens)
	}
	if runObj.UsageTotal.CallCount != 3 || runObj.UsageTotal.UnknownCostCount != 0 {
		t.Fatalf("run usage_total call/unknown counts = (%d, %d), want (3, 0)", runObj.UsageTotal.CallCount, runObj.UsageTotal.UnknownCostCount)
	}
	// Exact USD: (1700*2.0 + 2000*0.5 + 200*1.0 + 500*8.0 + 100*12.0) / 1e6 = 9800 / 1e6 = 0.0098.
	const wantExactCost = 0.0098
	if runObj.UsageTotal.Cost.Status != model.CostStatusExact || runObj.UsageTotal.Cost.CostUSD == nil || math.Abs(*runObj.UsageTotal.Cost.CostUSD-wantExactCost) > 1e-12 {
		t.Fatalf("run usage_total.cost = %+v, want exact %v", runObj.UsageTotal.Cost, wantExactCost)
	}
	// Main cache hit rate: cache_read=2000 / total_input=(1700+2000+200)=3900.
	wantHitRate := 2000.0 / 3900.0
	if runObj.UsageTotal.MainCacheReadTokens != 2000 || runObj.UsageTotal.MainCacheInputTokens != 3900 ||
		runObj.UsageTotal.MainCacheHitRate == nil || math.Abs(*runObj.UsageTotal.MainCacheHitRate-wantHitRate) > 1e-12 {
		t.Fatalf("unexpected main cache metrics: read=%d input=%d rate=%v",
			runObj.UsageTotal.MainCacheReadTokens, runObj.UsageTotal.MainCacheInputTokens, runObj.UsageTotal.MainCacheHitRate)
	}

	// Verify unknown pricing strictly reports cost_usd == null (never 0) on both Run and Message.
	rawUnpricedSess, _ := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{
		"title":        "slice1-unpriced-session",
		"active_model": "unpriced/m-unpriced",
	}, http.StatusCreated)
	unpricedSess := mustDecodeJSON[e2eSessionDTO](t, rawUnpricedSess)

	api.doJSON(t, http.MethodPost, "/api/sessions/"+unpricedSess.ID+"/messages", map[string]any{
		"text": "check unknown cost invariant",
	}, http.StatusAccepted)
	unpricedRun := waitLatestSessionRunTerminal(t, api, unpricedSess.ID)
	if unpricedRun.Status != store.RunStatusCompleted {
		t.Fatalf("unpriced run status = %q, want completed", unpricedRun.Status)
	}

	rawUnpricedRun, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+unpricedRun.ID, nil, http.StatusOK)
	if !bytes.Contains(rawUnpricedRun, []byte(`"cost_usd":null`)) {
		t.Fatalf("unpriced run JSON must explicitly encode \"cost_usd\":null, got: %s", string(rawUnpricedRun))
	}
	if unpricedRun.UsageTotal.Cost.Status != model.CostStatusUnknown || unpricedRun.UsageTotal.Cost.CostUSD != nil {
		t.Fatalf("unpriced run cost = %+v, want status=unknown cost_usd=nil", unpricedRun.UsageTotal.Cost)
	}
	if unpricedRun.UsageTotal.UnknownCostCount != 1 || unpricedRun.UsageTotal.KnownCostUSD != 0 {
		t.Fatalf("unpriced run unknown_cost_count=%d known_cost_usd=%v, want (1, 0)",
			unpricedRun.UsageTotal.UnknownCostCount, unpricedRun.UsageTotal.KnownCostUSD)
	}
	if unpricedRun.UsageTotal.Tokens.UncachedInputTokens != 2000 || unpricedRun.UsageTotal.Tokens.CacheReadTokens != 1000 ||
		unpricedRun.UsageTotal.Tokens.OutputTokens != 400 || unpricedRun.UsageTotal.Tokens.ReasoningTokens != 100 {
		t.Fatalf("unexpected unpriced tokens: %+v", unpricedRun.UsageTotal.Tokens)
	}

	rawUnpricedMsgs, _ := api.doJSON(t, http.MethodGet, "/api/sessions/"+unpricedSess.ID+"/messages", nil, http.StatusOK)
	unpricedMsgs := mustDecodeJSON[server.PageResponse[e2eMessageDTO]](t, rawUnpricedMsgs)
	if len(unpricedMsgs.Items) != 2 {
		t.Fatalf("unpriced session message count = %d, want 2", len(unpricedMsgs.Items))
	}
	assistMsg := unpricedMsgs.Items[1]
	if assistMsg.Role != model.RoleAssistant || assistMsg.Cost.Status != model.CostStatusUnknown || assistMsg.Cost.CostUSD != nil {
		t.Fatalf("unpriced assistant message cost = %+v, want unknown/nil", assistMsg.Cost)
	}

	// --- Stage 4: Exact Fork Truncation by (run_id, step_no) + Incomplete-Step Rejection ---
	rawSrcMsgs, _ := api.doJSON(t, http.MethodGet, "/api/sessions/"+sess.ID+"/messages", nil, http.StatusOK)
	srcMsgs := mustDecodeJSON[server.PageResponse[e2eMessageDTO]](t, rawSrcMsgs)
	// Expected source history: seq 1 user, seq 2 step1 assistant(tool_use), seq 3 step1 tool_result,
	// seq 4 step2 assistant(tool_use), seq 5 step2 tool_result, seq 6 step3 assistant(final).
	if len(srcMsgs.Items) != 6 {
		t.Fatalf("source session messages = %d, want 6", len(srcMsgs.Items))
	}

	// Attempting to split step 1 assistant(tool_use) at seq=2 without its paired tool_result at seq=3 must fail with 409.
	rawBadFork, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sess.ID+"/fork", map[string]any{
		"up_to_seq": 2,
	}, http.StatusConflict)
	badForkErr := mustDecodeJSON[server.ErrorEnvelope](t, rawBadFork)
	if badForkErr.Error.Code != server.ErrCodeConflict {
		t.Fatalf("incomplete-step fork error code = %q, want %q", badForkErr.Error.Code, server.ErrCodeConflict)
	}

	// Fork exactly at (run_id, step_no=1): keeps seq 1..3 (user + step1 assistant + step1 tool_result) and truncates step 2 & 3.
	rawFork, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sess.ID+"/fork", map[string]any{
		"run_id":  runID,
		"step_no": 1,
		"title":   "fork-after-step1",
	}, http.StatusCreated)
	forked := mustDecodeJSON[e2eSessionDTO](t, rawFork)
	if forked.ParentSessionID != sess.ID || forked.ForkedUpToSeq != 3 || forked.Title != "fork-after-step1" || forked.ActiveModel != "priced/m-priced" {
		t.Fatalf("unexpected forked session metadata: %+v", forked)
	}

	rawForkMsgs, _ := api.doJSON(t, http.MethodGet, "/api/sessions/"+forked.ID+"/messages", nil, http.StatusOK)
	forkMsgs := mustDecodeJSON[server.PageResponse[e2eMessageDTO]](t, rawForkMsgs)
	if len(forkMsgs.Items) != 3 {
		t.Fatalf("forked session messages = %d, want 3", len(forkMsgs.Items))
	}
	wantRoles := []model.Role{model.RoleUser, model.RoleAssistant, model.RoleToolResult}
	for i, wantRole := range wantRoles {
		if forkMsgs.Items[i].Seq != int64(i+1) || forkMsgs.Items[i].Role != wantRole {
			t.Fatalf("fork message[%d] = (seq=%d, role=%q), want (%d, %q)",
				i, forkMsgs.Items[i].Seq, forkMsgs.Items[i].Role, i+1, wantRole)
		}
	}
	if forkMsgs.Items[2].Content[0].ToolOutput != `read:{"path":"go.mod"}` {
		t.Fatalf("forked step1 tool_result output = %q, want read:{\"path\":\"go.mod\"}", forkMsgs.Items[2].Content[0].ToolOutput)
	}
}

// =============================================================================
// 2. Three-Category SSE Disconnect Reconnect & Resync Matrix
// =============================================================================

func TestSlice1SSEReconnectAndResync(t *testing.T) {
	t.Parallel()

	t.Run("InBufferSeamlessReplay_LastEventIDAndQueryCursor", func(t *testing.T) {
		t.Parallel()

		home := filepath.Join(t.TempDir(), "sse-inbuf")
		release := make(chan struct{})
		replay := model.NewReplayProvider([]model.ReplayTurn{
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "part-1-"},
					{Type: model.StreamEventTextDelta, Delta: "part-2-"},
					{Type: model.StreamEventTextDelta, Delta: "part-3-"},
					{Type: model.StreamEventTextDelta, Delta: "part-4"},
					{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				},
			},
		}, model.WithReplayName("replay"))
		gated := &gatedReplayProvider{
			inner:     replay,
			gateAfter: 2, // Pause right after "part-2-" so client can deterministically disconnect mid-stream.
			release:   release,
		}

		rt, err := core.New(
			core.WithHome(home),
			core.WithDefaultModel("replay/r1"),
			core.WithProvider("replay", gated),
			core.WithPollInterval(20*time.Millisecond),
		)
		if err != nil {
			t.Fatalf("core.New: %v", err)
		}
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
			_ = rt.Close()
		})
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("rt.Start: %v", err)
		}
		srv, err := server.New(rt)
		if err != nil {
			t.Fatalf("server.New: %v", err)
		}
		t.Cleanup(srv.Close)
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)
		api := newE2EAPIClient(ts.URL)

		api.doJSON(t, http.MethodPut, "/api/providers/replay", map[string]any{
			"name":     "Replay",
			"wire_api": model.WireAPIOpenAICompletions,
			"models":   []model.ModelConfig{testkit.ModelCfg("r1")},
		}, http.StatusOK)

		rawSess, sessHdr := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{
			"active_model": "replay/r1",
		}, http.StatusCreated)
		sess := mustDecodeJSON[e2eSessionDTO](t, rawSess)
		snapCursor := parseSnapshotCursor(t, sessHdr)

		// Connection 1: subscribe from HTTP snapshot cursor.
		sse1, _ := openE2ESSE(t, ts.URL, url.Values{
			"after_seq":   {strconv.FormatUint(snapCursor.Seq, 10)},
			"instance_id": {snapCursor.InstanceID},
			"session_id":  {sess.ID},
		}, "")

		api.doJSON(t, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", map[string]any{
			"text": "stream four chunks",
		}, http.StatusAccepted)

		var (
			part1Events []core.Event
			textBuf     strings.Builder
			lastFrameID string
			deltaCount  int
		)
		for deltaCount < 2 {
			frame, ok := sse1.nextFrame(t, slice1WaitTimeout)
			if !ok {
				t.Fatalf("SSE connection 1 closed before receiving first 2 deltas")
			}
			part1Events = append(part1Events, frame.Event)
			lastFrameID = frame.ID
			if frame.Event.Type == core.EventStreamEvent && frame.Event.Stream != nil && frame.Event.Stream.Type == model.StreamEventTextDelta {
				textBuf.WriteString(frame.Event.Stream.Delta)
				deltaCount++
			}
		}
		// Simulate abrupt client disconnect mid-stream before releasing remaining chunks.
		sse1.Close()
		if textBuf.String() != "part-1-part-2-" {
			t.Fatalf("pre-disconnect text = %q, want %q", textBuf.String(), "part-1-part-2-")
		}

		// Let the remaining chunks and run completion emit while disconnected.
		close(release)
		runObj := waitLatestSessionRunTerminal(t, api, sess.ID)
		if runObj.Status != store.RunStatusCompleted {
			t.Fatalf("run status = %q, want completed", runObj.Status)
		}

		// Connection 2: reconnect with stale query params + newer composite Last-Event-ID.
		// Per spec, Last-Event-ID strictly takes precedence over URL query parameters.
		sse2, _ := openE2ESSE(t, ts.URL, url.Values{
			"after_seq":   {"0"},
			"instance_id": {snapCursor.InstanceID},
			"session_id":  {sess.ID},
		}, lastFrameID)
		defer sse2.Close()

		var part2Events []core.Event
		for {
			frame, ok := sse2.nextFrame(t, slice1WaitTimeout)
			if !ok {
				t.Fatalf("SSE connection 2 closed before replaying run.finished")
			}
			part2Events = append(part2Events, frame.Event)
			if frame.Event.Type == core.EventStreamEvent && frame.Event.Stream != nil && frame.Event.Stream.Type == model.StreamEventTextDelta {
				textBuf.WriteString(frame.Event.Stream.Delta)
			}
			if frame.Event.Type == core.EventRunFinished {
				break
			}
		}

		// Verify zero gap and zero duplication across connection 1 + connection 2.
		if textBuf.String() != "part-1-part-2-part-3-part-4" {
			t.Fatalf("reconstructed text across disconnect = %q, want %q", textBuf.String(), "part-1-part-2-part-3-part-4")
		}
		combined := append(slices.Clone(part1Events), part2Events...)
		seenSeq := make(map[uint64]struct{}, len(combined))
		lastSeq := snapCursor.Seq
		for _, ev := range combined {
			if _, dup := seenSeq[ev.Seq]; dup {
				t.Fatalf("duplicate event seq %d detected across SSE reconnect", ev.Seq)
			}
			seenSeq[ev.Seq] = struct{}{}
			if ev.Seq != lastSeq+1 {
				t.Fatalf("non-contiguous event seq: got %d after %d (gap or reordering)", ev.Seq, lastSeq)
			}
			lastSeq = ev.Seq
		}

		// Also verify query-parameter-only in-buffer replay from midCursor (without Last-Event-ID).
		midCursor, err := core.ParseEventCursor(lastFrameID)
		if err != nil {
			t.Fatalf("ParseEventCursor(%q): %v", lastFrameID, err)
		}
		sse3, _ := openE2ESSE(t, ts.URL, url.Values{
			"after_seq":   {strconv.FormatUint(midCursor.Seq, 10)},
			"instance_id": {midCursor.InstanceID},
			"session_id":  {sess.ID},
		}, "")
		defer sse3.Close()

		var queryTail strings.Builder
		var querySeqs []uint64
		for {
			frame, ok := sse3.nextFrame(t, slice1WaitTimeout)
			if !ok {
				t.Fatalf("query replay SSE closed before run.finished")
			}
			querySeqs = append(querySeqs, frame.Event.Seq)
			if frame.Event.Type == core.EventStreamEvent && frame.Event.Stream != nil && frame.Event.Stream.Type == model.StreamEventTextDelta {
				queryTail.WriteString(frame.Event.Stream.Delta)
			}
			if frame.Event.Type == core.EventRunFinished {
				break
			}
		}
		if queryTail.String() != "part-3-part-4" {
			t.Fatalf("query-param replay tail = %q, want %q", queryTail.String(), "part-3-part-4")
		}
		wantTailSeqs := make([]uint64, len(part2Events))
		for i, ev := range part2Events {
			wantTailSeqs[i] = ev.Seq
		}
		if !slices.Equal(querySeqs, wantTailSeqs) {
			t.Fatalf("query replay seqs = %v, want %v", querySeqs, wantTailSeqs)
		}
	})

	t.Run("SmallRingBufferEviction_TriggersCursorEvictedAndSnapshotResync", func(t *testing.T) {
		t.Parallel()

		home := filepath.Join(t.TempDir(), "sse-evicted")
		replay := model.NewReplayProvider([]model.ReplayTurn{
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "chunk-1-"},
					{Type: model.StreamEventTextDelta, Delta: "chunk-2-"},
					{Type: model.StreamEventTextDelta, Delta: "chunk-3-"},
					{Type: model.StreamEventTextDelta, Delta: "chunk-4-"},
					{Type: model.StreamEventTextDelta, Delta: "chunk-5"},
					{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				},
			},
		}, model.WithReplayName("replay"))

		// Tiny ring capacity (4) ensures a single multi-chunk run evicts the initial cursor.
		rt, err := core.New(
			core.WithHome(home),
			core.WithDefaultModel("replay/r1"),
			core.WithProvider("replay", replay),
			core.WithEventBusOptions(core.WithRingCapacity(4)),
			core.WithPollInterval(20*time.Millisecond),
		)
		if err != nil {
			t.Fatalf("core.New: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("rt.Start: %v", err)
		}
		srv, err := server.New(rt)
		if err != nil {
			t.Fatalf("server.New: %v", err)
		}
		t.Cleanup(srv.Close)
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)
		api := newE2EAPIClient(ts.URL)

		api.doJSON(t, http.MethodPut, "/api/providers/replay", map[string]any{
			"name":     "Replay",
			"wire_api": model.WireAPIOpenAICompletions,
			"models":   []model.ModelConfig{testkit.ModelCfg("r1")},
		}, http.StatusOK)

		rawSess, sessHdr := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{
			"active_model": "replay/r1",
		}, http.StatusCreated)
		sess := mustDecodeJSON[e2eSessionDTO](t, rawSess)
		oldCursor := parseSnapshotCursor(t, sessHdr)

		api.doJSON(t, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", map[string]any{
			"text": "overflow ring buffer",
		}, http.StatusAccepted)
		runObj := waitLatestSessionRunTerminal(t, api, sess.ID)
		if runObj.Status != store.RunStatusCompleted {
			t.Fatalf("run status = %q, want completed", runObj.Status)
		}

		// Reconnect with evicted cursor -> must emit resync_required(cursor_evicted) with no id: line and close.
		sseEvicted, _ := openE2ESSE(t, ts.URL, url.Values{
			"after_seq":   {strconv.FormatUint(oldCursor.Seq, 10)},
			"instance_id": {oldCursor.InstanceID},
			"session_id":  {sess.ID},
		}, "")
		defer sseEvicted.Close()

		frame, ok := sseEvicted.nextFrame(t, slice1WaitTimeout)
		if !ok {
			t.Fatalf("expected resync_required frame, got EOF")
		}
		if frame.ID != "" {
			t.Fatalf("resync_required frame must NOT carry SSE id:, got %q", frame.ID)
		}
		if frame.EventType != string(core.EventResyncRequired) || frame.Event.Type != core.EventResyncRequired || frame.Event.Seq != 0 {
			t.Fatalf("unexpected resync frame envelope: %+v", frame)
		}
		if frame.Event.Resync == nil ||
			frame.Event.Resync.Reason != core.ResyncReasonCursorEvicted ||
			frame.Event.Resync.RequestedAfterSeq != oldCursor.Seq ||
			frame.Event.Resync.OldestBufferedSeq <= oldCursor.Seq+1 ||
			frame.Event.Resync.CurrentInstanceID != oldCursor.InstanceID {
			t.Fatalf("unexpected cursor_evicted payload: %+v", frame.Event.Resync)
		}
		sseEvicted.waitClosed(t, slice1WaitTimeout)

		// Perform client resync: re-fetch HTTP history snapshot, verify consistency, and resubscribe from new cursor.
		rawMsgs, msgHdr := api.doJSON(t, http.MethodGet, "/api/sessions/"+sess.ID+"/messages", nil, http.StatusOK)
		resyncCursor := parseSnapshotCursor(t, msgHdr)
		msgs := mustDecodeJSON[server.PageResponse[e2eMessageDTO]](t, rawMsgs)
		if len(msgs.Items) != 2 || msgs.Items[1].Content[0].Text != "chunk-1-chunk-2-chunk-3-chunk-4-chunk-5" {
			t.Fatalf("snapshot messages mismatch after cursor_evicted resync: %+v", msgs.Items)
		}

		sseLive, _ := openE2ESSE(t, ts.URL, url.Values{
			"after_seq":   {strconv.FormatUint(resyncCursor.Seq, 10)},
			"instance_id": {resyncCursor.InstanceID},
			"session_id":  {sess.ID},
		}, "")
		defer sseLive.Close()

		api.doJSON(t, http.MethodPatch, "/api/sessions/"+sess.ID, map[string]any{
			"version": sess.Version,
			"title":   "resynced-ok",
		}, http.StatusOK)

		liveFrame, ok := sseLive.nextFrame(t, slice1WaitTimeout)
		if !ok || liveFrame.Event.Type != core.EventSessionUpdated || liveFrame.Event.Seq <= resyncCursor.Seq {
			t.Fatalf("expected live session.updated after resync, got (%+v, ok=%v)", liveFrame, ok)
		}
	})

	t.Run("ServerRestart_NewSeqOvertakesOldCursor_TriggersServerRestarted", func(t *testing.T) {
		t.Parallel()

		home := filepath.Join(t.TempDir(), "sse-restart")

		// --- Instance 1: generate a small initial cursor (e.g. seq=1) and capture old Last-Event-ID ---
		rt1, err := core.New(core.WithHome(home), core.WithPollInterval(20*time.Millisecond))
		if err != nil {
			t.Fatalf("core.New (inst1): %v", err)
		}
		if err := rt1.Start(context.Background()); err != nil {
			t.Fatalf("rt1.Start: %v", err)
		}
		srv1, err := server.New(rt1)
		if err != nil {
			t.Fatalf("server.New (inst1): %v", err)
		}
		ts1 := httptest.NewServer(srv1.Handler())
		api1 := newE2EAPIClient(ts1.URL)

		api1.doJSON(t, http.MethodPut, "/api/providers/replay", map[string]any{
			"name":     "Replay",
			"wire_api": model.WireAPIOpenAICompletions,
			"models":   []model.ModelConfig{testkit.ModelCfg("r1")},
		}, http.StatusOK)

		rawSess1, _ := api1.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{
			"title":        "before-restart",
			"active_model": "replay/r1",
		}, http.StatusCreated)
		sess1 := mustDecodeJSON[e2eSessionDTO](t, rawSess1)

		// Capture a valid Last-Event-ID from Instance 1 (seq == 1 after session creation).
		_, afterCreateHdr := api1.doJSON(t, http.MethodGet, "/api/sessions/"+sess1.ID, nil, http.StatusOK)
		oldCursor := parseSnapshotCursor(t, afterCreateHdr)
		if oldCursor.Seq == 0 {
			t.Fatalf("expected non-zero snapshot seq after session creation in inst1")
		}
		oldLastEventID := oldCursor.String()

		// Cleanly shut down Instance 1.
		srv1.Close()
		ts1.Close()
		if err := rt1.Close(); err != nil {
			t.Fatalf("rt1.Close: %v", err)
		}

		// --- Instance 2: restart on the same home, advance seq well PAST oldCursor.Seq ---
		replay2 := model.NewReplayProvider([]model.ReplayTurn{
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "after-restart-1-"},
					{Type: model.StreamEventTextDelta, Delta: "after-restart-2"},
					{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				},
			},
		}, model.WithReplayName("replay"))

		rt2, err := core.New(
			core.WithHome(home),
			core.WithProvider("replay", replay2),
			core.WithPollInterval(20*time.Millisecond),
		)
		if err != nil {
			t.Fatalf("core.New (inst2): %v", err)
		}
		t.Cleanup(func() { _ = rt2.Close() })
		if err := rt2.Start(context.Background()); err != nil {
			t.Fatalf("rt2.Start: %v", err)
		}
		srv2, err := server.New(rt2)
		if err != nil {
			t.Fatalf("server.New (inst2): %v", err)
		}
		t.Cleanup(srv2.Close)
		ts2 := httptest.NewServer(srv2.Handler())
		t.Cleanup(ts2.Close)
		api2 := newE2EAPIClient(ts2.URL)

		// Drive a full run on Instance 2 so its latest_seq strictly overtakes oldCursor.Seq.
		api2.doJSON(t, http.MethodPost, "/api/sessions/"+sess1.ID+"/messages", map[string]any{
			"text": "advance sequence past old cursor",
		}, http.StatusAccepted)
		run2 := waitLatestSessionRunTerminal(t, api2, sess1.ID)
		if run2.Status != store.RunStatusCompleted {
			t.Fatalf("inst2 run status = %q, want completed", run2.Status)
		}
		_, inst2Hdr := api2.doJSON(t, http.MethodGet, "/api/sessions/"+sess1.ID, nil, http.StatusOK)
		inst2Cursor := parseSnapshotCursor(t, inst2Hdr)
		if inst2Cursor.InstanceID == oldCursor.InstanceID {
			t.Fatalf("restarted server generated identical instance_id %q", inst2Cursor.InstanceID)
		}
		if inst2Cursor.Seq <= oldCursor.Seq {
			t.Fatalf("test precondition failed: inst2 latest_seq (%d) must overtake oldCursor.Seq (%d)",
				inst2Cursor.Seq, oldCursor.Seq)
		}

		// Reconnect with old composite Last-Event-ID even though inst2 latest_seq > oldCursor.Seq:
		// MUST 100% emit resync_required(server_restarted).
		sseRestarted, _ := openE2ESSE(t, ts2.URL, url.Values{
			"session_id": {sess1.ID},
		}, oldLastEventID)
		defer sseRestarted.Close()

		frame, ok := sseRestarted.nextFrame(t, slice1WaitTimeout)
		if !ok {
			t.Fatalf("expected resync_required(server_restarted), got EOF")
		}
		if frame.ID != "" {
			t.Fatalf("resync_required frame must NOT carry SSE id:, got %q", frame.ID)
		}
		if frame.EventType != string(core.EventResyncRequired) || frame.Event.Type != core.EventResyncRequired || frame.Event.Seq != 0 {
			t.Fatalf("unexpected resync frame: %+v", frame)
		}
		if frame.Event.Resync == nil ||
			frame.Event.Resync.Reason != core.ResyncReasonFutureCursor ||
			frame.Event.Resync.RequestedAfterSeq != oldCursor.Seq ||
			frame.Event.Resync.LatestSeq <= oldCursor.Seq ||
			frame.Event.Resync.ExpectedInstanceID != oldCursor.InstanceID ||
			frame.Event.Resync.CurrentInstanceID != inst2Cursor.InstanceID {
			t.Fatalf("unexpected server_restarted payload: %+v (old=%+v new=%+v)",
				frame.Event.Resync, oldCursor, inst2Cursor)
		}
		sseRestarted.waitClosed(t, slice1WaitTimeout)

		// Verify stale query cursor (after_seq + old instance_id) also triggers server_restarted.
		sseQueryRestarted, _ := openE2ESSE(t, ts2.URL, url.Values{
			"after_seq":   {strconv.FormatUint(oldCursor.Seq, 10)},
			"instance_id": {oldCursor.InstanceID},
			"session_id":  {sess1.ID},
		}, "")
		defer sseQueryRestarted.Close()
		qFrame, qOK := sseQueryRestarted.nextFrame(t, slice1WaitTimeout)
		if !qOK || qFrame.ID != "" || qFrame.Event.Type != core.EventResyncRequired || qFrame.Event.Resync == nil ||
			qFrame.Event.Resync.Reason != core.ResyncReasonFutureCursor ||
			qFrame.Event.Resync.ExpectedInstanceID != oldCursor.InstanceID ||
			qFrame.Event.Resync.CurrentInstanceID != inst2Cursor.InstanceID {
			t.Fatalf("unexpected query server_restarted frame: (%+v, ok=%v)", qFrame, qOK)
		}
		sseQueryRestarted.waitClosed(t, slice1WaitTimeout)

		// Resync via HTTP snapshot and verify persisted history + fresh SSE subscription work cleanly.
		rawMsgs, resyncHdr := api2.doJSON(t, http.MethodGet, "/api/sessions/"+sess1.ID+"/messages", nil, http.StatusOK)
		freshCursor := parseSnapshotCursor(t, resyncHdr)
		msgs := mustDecodeJSON[server.PageResponse[e2eMessageDTO]](t, rawMsgs)
		if len(msgs.Items) != 2 || msgs.Items[1].Content[0].Text != "after-restart-1-after-restart-2" {
			t.Fatalf("unexpected history after restart resync: %+v", msgs.Items)
		}

		sseFresh, _ := openE2ESSE(t, ts2.URL, url.Values{
			"after_seq":   {strconv.FormatUint(freshCursor.Seq, 10)},
			"instance_id": {freshCursor.InstanceID},
			"session_id":  {sess1.ID},
		}, "")
		defer sseFresh.Close()

		api2.doJSON(t, http.MethodPatch, "/api/sessions/"+sess1.ID, map[string]any{
			"version": sess1.Version,
			"title":   "after-restart-resynced",
		}, http.StatusOK)
		nextFrame, ok := sseFresh.nextFrame(t, slice1WaitTimeout)
		if !ok || nextFrame.Event.Type != core.EventSessionUpdated || nextFrame.Event.InstanceID != inst2Cursor.InstanceID {
			t.Fatalf("expected live event on new instance after resync, got (%+v, ok=%v)", nextFrame, ok)
		}
	})
}

// =============================================================================
// 3. Real Process-Entry Layer
//    (Real cli.Run(serve) + cli.Run(run/ls) + Loopback OpenAI SSE Protocol Stub)
// =============================================================================

func TestSlice1RealServeAndCLIProcessLoop(t *testing.T) {
	// Not t.Parallel(): exercises real cli.Run(serve) expanding an actual OS environment variable via t.Setenv.
	const (
		stubEnvVar = "ERI_E2E_LOOPBACK_API_KEY"
		stubAPIKey = "sk-loopback-e2e-99887766"
	)
	t.Setenv(stubEnvVar, stubAPIKey)

	home := filepath.Join(t.TempDir(), "real-serve-home")

	// Start a deterministic local loopback OpenAI Chat Completions SSE protocol stub ($0, zero internet).
	stub := startLoopbackOpenAIStub(t, stubAPIKey, []loopbackOpenAITurn{
		{
			Deltas:           []string{"hello ", "from ", "loopback!"},
			PromptTokens:     1200,
			CachedTokens:     200,
			CompletionTokens: 150,
			ReasoningTokens:  50,
		},
		{
			Deltas:           []string{"second ", "turn ok"},
			PromptTokens:     1600,
			CachedTokens:     600,
			CompletionTokens: 200,
			ReasoningTokens:  0,
		},
	})

	// Launch real `eri serve --home <temp> --addr 127.0.0.1:0`.
	serve1 := startRealServe(t, home)
	serve1Stopped := false
	t.Cleanup(func() {
		if !serve1Stopped {
			serve1.Stop(t)
		}
	})

	api1 := newE2EAPIClient(serve1.baseURL)

	// Configure loopback provider (with exact pricing) and ${ENV_VAR} auth via the live serve HTTP API.
	stubPricing := testkit.WithReasoningRate(testkit.Pricing(model.PricingSourceConfigured, 1.0, 0.25, 0.5, 4.0), 6.0)
	api1.doJSON(t, http.MethodPut, "/api/providers/loopback", map[string]any{
		"name":     "Loopback OpenAI Stub",
		"wire_api": model.WireAPIOpenAICompletions,
		"base_url": stub.Server.URL + "/v1",
		"models": []model.ModelConfig{
			testkit.ModelCfg("gpt-stub", func(c *model.ModelConfig) {
				c.DisplayName = "Loopback Stub Model"
				c.Pricing = stubPricing
			}),
		},
	}, http.StatusOK)

	rawAuthPut, _ := api1.doJSON(t, http.MethodPut, "/api/auth/loopback", map[string]any{
		"type":  model.AuthTypeBearer,
		"token": "${" + stubEnvVar + "}",
	}, http.StatusOK)
	if strings.Contains(string(rawAuthPut), stubAPIKey) {
		t.Fatalf("PUT /api/auth/loopback leaked secret: %s", string(rawAuthPut))
	}
	authView := mustDecodeJSON[model.AuthCredentialView](t, rawAuthPut)
	if !authView.Configured || authView.MaskedValue != "sk-****7766" || !slices.Equal(authView.EnvVars, []string{stubEnvVar}) {
		t.Fatalf("unexpected loopback auth view: %+v", authView)
	}

	// Confirm the live `eri serve` process holds runtime.lock exclusively.
	if lock, err := core.AcquireSchedulerLock(home); err == nil {
		_ = lock.Release()
		t.Fatalf("expected runtime.lock to be held by running eri serve")
	} else if !errors.Is(err, core.ErrSchedulerLocked) {
		t.Fatalf("AcquireSchedulerLock error = %v, want ErrSchedulerLocked", err)
	}

	// Run turn 1 via real `eri run --home <home> ...` -> must proxy over HTTP/SSE without stealing runtime.lock.
	var runOut1, runErr1 bytes.Buffer
	if code := cli.Run(context.Background(), []string{"run", "--home", home, "--model", "loopback/gpt-stub", "hello loopback"}, &runOut1, &runErr1); code != 0 {
		t.Fatalf("eri run turn 1 failed: code=%d stderr=%q", code, runErr1.String())
	}
	if runOut1.String() != "hello from loopback!\n" {
		t.Fatalf("eri run turn 1 stdout = %q, want %q", runOut1.String(), "hello from loopback!\n")
	}

	// Verify the loopback protocol stub actually received the authenticated streaming request.
	reqs1 := stub.Requests()
	if len(reqs1) != 1 || reqs1[0].AuthHeader != "Bearer "+stubAPIKey || reqs1[0].Model != "gpt-stub" || !reqs1[0].Stream {
		t.Fatalf("unexpected loopback stub requests after turn 1: %+v", reqs1)
	}

	// While `eri serve` is running, verify read-only `eri ls --json` works without lock contention.
	var lsOut1, lsErr1 bytes.Buffer
	if code := cli.Run(context.Background(), []string{"ls", "--home", home, "--json"}, &lsOut1, &lsErr1); code != 0 {
		t.Fatalf("eri ls while serve running failed: code=%d stderr=%q", code, lsErr1.String())
	}
	sessions1 := mustDecodeJSON[[]e2eLSSessionDTO](t, lsOut1.Bytes())
	if len(sessions1) != 1 || sessions1[0].ActiveModel != "loopback/gpt-stub" ||
		sessions1[0].LastRun == nil || sessions1[0].LastRun.Status != store.RunStatusCompleted {
		t.Fatalf("unexpected eri ls output after turn 1: %s", lsOut1.String())
	}
	sessionID := sessions1[0].ID

	// Run turn 2 with `--session <id> --json` and prove every NDJSON event originated from serve1's EventBus instance.
	var runOut2, runErr2 bytes.Buffer
	if code := cli.Run(context.Background(), []string{"run", "--home", home, "--session", sessionID, "--json", "follow up"}, &runOut2, &runErr2); code != 0 {
		t.Fatalf("eri run turn 2 failed: code=%d stderr=%q", code, runErr2.String())
	}
	var (
		turn2Finished   bool
		turn2LastCursor core.EventCursor
	)
	for line := range bytes.SplitSeq(bytes.TrimSpace(runOut2.Bytes()), []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		ev := mustDecodeJSON[core.Event](t, line)
		if ev.InstanceID != serve1.endpoint.InstanceID {
			t.Fatalf("turn 2 NDJSON event instance_id = %q, want live serve1 instance %q (must proxy, not bypass)",
				ev.InstanceID, serve1.endpoint.InstanceID)
		}
		if ev.Seq > turn2LastCursor.Seq {
			turn2LastCursor = core.EventCursor{InstanceID: ev.InstanceID, Seq: ev.Seq}
		}
		if ev.Type == core.EventRunFinished {
			var fin core.RunEventData
			if err := json.Unmarshal(ev.Data, &fin); err != nil {
				t.Fatalf("decode turn 2 run.finished: %v", err)
			}
			if fin.Status != store.RunStatusCompleted {
				t.Fatalf("turn 2 run.finished status = %q, want completed", fin.Status)
			}
			turn2Finished = true
		}
	}
	if !turn2Finished || turn2LastCursor.Seq == 0 {
		t.Fatalf("turn 2 NDJSON incomplete: finished=%v cursor=%+v\nraw=%s", turn2Finished, turn2LastCursor, runOut2.String())
	}
	if gotReqs := stub.Requests(); len(gotReqs) != 2 {
		t.Fatalf("loopback stub request count = %d, want 2", len(gotReqs))
	}

	// Graceful shutdown of serve1; verify server.json is retired cleanly.
	serve1.Stop(t)
	serve1Stopped = true
	if _, err := core.ReadServerEndpoint(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected server.json to be removed on graceful shutdown, got err=%v", err)
	}

	// Verify offline read-only `eri ls --json` still reads persisted session/run state after shutdown.
	var lsOfflineOut, lsOfflineErr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"ls", "--home", home, "--json"}, &lsOfflineOut, &lsOfflineErr); code != 0 {
		t.Fatalf("offline eri ls failed: code=%d stderr=%q", code, lsOfflineErr.String())
	}
	offlineSessions := mustDecodeJSON[[]e2eLSSessionDTO](t, lsOfflineOut.Bytes())
	if len(offlineSessions) != 1 || offlineSessions[0].ID != sessionID ||
		offlineSessions[0].LastRun == nil || offlineSessions[0].LastRun.Status != store.RunStatusCompleted {
		t.Fatalf("unexpected offline eri ls output: %s", lsOfflineOut.String())
	}

	// Restart real `eri serve` on the same home and verify full persistence via HTTP + `eri ls --json`.
	serve2 := startRealServe(t, home)
	defer serve2.Stop(t)

	if serve2.endpoint.InstanceID == serve1.endpoint.InstanceID {
		t.Fatalf("restarted eri serve reused old instance_id %q", serve2.endpoint.InstanceID)
	}

	api2 := newE2EAPIClient(serve2.baseURL)

	rawSessAfter, _ := api2.doJSON(t, http.MethodGet, "/api/sessions/"+sessionID, nil, http.StatusOK)
	sessAfter := mustDecodeJSON[e2eSessionDTO](t, rawSessAfter)
	if sessAfter.ID != sessionID || sessAfter.ActiveModel != "loopback/gpt-stub" {
		t.Fatalf("persisted session mismatch after restart: %+v", sessAfter)
	}

	rawMsgsAfter, _ := api2.doJSON(t, http.MethodGet, "/api/sessions/"+sessionID+"/messages", nil, http.StatusOK)
	msgsAfter := mustDecodeJSON[server.PageResponse[e2eMessageDTO]](t, rawMsgsAfter)
	if len(msgsAfter.Items) != 4 {
		t.Fatalf("persisted messages after restart = %d, want 4", len(msgsAfter.Items))
	}
	wantTexts := []string{"hello loopback", "hello from loopback!", "follow up", "second turn ok"}
	for i, want := range wantTexts {
		if len(msgsAfter.Items[i].Content) == 0 || msgsAfter.Items[i].Content[0].Text != want {
			t.Fatalf("persisted message[%d] text = %+v, want %q", i, msgsAfter.Items[i].Content, want)
		}
	}

	rawRunsAfter, _ := api2.doJSON(t, http.MethodGet, "/api/sessions/"+sessionID+"/runs", nil, http.StatusOK)
	runsAfter := mustDecodeJSON[server.PageResponse[e2eRunDTO]](t, rawRunsAfter)
	if len(runsAfter.Items) != 2 {
		t.Fatalf("persisted runs after restart = %d, want 2", len(runsAfter.Items))
	}
	for i, r := range runsAfter.Items {
		if r.Status != store.RunStatusCompleted {
			t.Fatalf("persisted run[%d] status = %q, want completed", i, r.Status)
		}
		if r.UsageTotal.Cost.Status != model.CostStatusExact || r.UsageTotal.Cost.CostUSD == nil || *r.UsageTotal.Cost.CostUSD <= 0 {
			t.Fatalf("persisted run[%d] usage cost = %+v, want positive exact USD", i, r.UsageTotal.Cost)
		}
	}

	// Verify restarted real `eri serve` also rejects stale Last-Event-ID from serve1 with server_restarted.
	sseStale, _ := openE2ESSE(t, serve2.baseURL, url.Values{"session_id": {sessionID}}, turn2LastCursor.String())
	defer sseStale.Close()
	resyncFrame, ok := sseStale.nextFrame(t, slice1WaitTimeout)
	if !ok || resyncFrame.Event.Type != core.EventResyncRequired || resyncFrame.Event.Resync == nil ||
		resyncFrame.Event.Resync.Reason != core.ResyncReasonFutureCursor ||
		resyncFrame.Event.Resync.ExpectedInstanceID != serve1.endpoint.InstanceID ||
		resyncFrame.Event.Resync.CurrentInstanceID != serve2.endpoint.InstanceID {
		t.Fatalf("expected server_restarted from restarted real serve, got (%+v, ok=%v)", resyncFrame, ok)
	}
	sseStale.waitClosed(t, slice1WaitTimeout)

	var lsAfterOut, lsAfterErr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"ls", "--home", home, "--json"}, &lsAfterOut, &lsAfterErr); code != 0 {
		t.Fatalf("eri ls after restart failed: code=%d stderr=%q", code, lsAfterErr.String())
	}
	afterSessions := mustDecodeJSON[[]e2eLSSessionDTO](t, lsAfterOut.Bytes())
	if len(afterSessions) != 1 || afterSessions[0].ID != sessionID ||
		afterSessions[0].LastRun == nil || afterSessions[0].LastRun.Status != store.RunStatusCompleted {
		t.Fatalf("unexpected eri ls after restart: %s", lsAfterOut.String())
	}
}
