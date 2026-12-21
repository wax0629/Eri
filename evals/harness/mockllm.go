package harness

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// MockToolCall describes a scripted OpenAI tool call emitted by MockLLM.
type MockToolCall struct {
	ID, Name string
	Args     any
}

// ScriptStep defines one scripted OpenAI Chat Completions SSE response turn.
type ScriptStep struct {
	Text             string
	ToolCalls        []MockToolCall
	FinishReason     string
	PromptTokens     int
	CompletionTokens int
}

// RecordedRequest captures the raw HTTP request sent by eri to MockLLM.
type RecordedRequest struct {
	Method string
	Path   string
	Header http.Header
	Body   []byte
}

// MockLLM serves a strict scripted OpenAI Chat Completions streaming SSE endpoint over local HTTP.
type MockLLM struct {
	URL        string
	srv        *httptest.Server
	mu         sync.Mutex
	steps      []ScriptStep
	requests   []RecordedRequest
	unexpected []string
}

// NewMockLLM starts a strict local HTTP Wire Mock LLM server and asserts full script consumption on cleanup.
func NewMockLLM(t testing.TB, steps ...ScriptStep) *MockLLM {
	t.Helper()
	m := &MockLLM{steps: append([]ScriptStep(nil), steps...)}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	m.URL = m.srv.URL + "/v1"
	t.Cleanup(func() {
		m.srv.Close()
		m.mu.Lock()
		unexp := append([]string(nil), m.unexpected...)
		rem := len(m.steps)
		m.mu.Unlock()
		if len(unexp) > 0 {
			t.Errorf("MockLLM received %d unexpected request(s) after script exhaustion: %v", len(unexp), unexp)
		}
		if !t.Failed() && rem > 0 {
			t.Errorf("MockLLM had %d unconsumed scripted step(s) at test end", rem)
		}
	})
	return m
}

// Enqueue appends additional scripted response turns to MockLLM.
func (m *MockLLM) Enqueue(steps ...ScriptStep) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.steps = append(m.steps, steps...)
}

// ClearPending drops any unconsumed scripted turns without clearing recorded requests.
func (m *MockLLM) ClearPending() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.steps = nil
}

// AssertDrained verifies zero unexpected requests occurred and every enqueued step was consumed.
func (m *MockLLM) AssertDrained(t testing.TB) {
	t.Helper()
	m.mu.Lock()
	unexp := append([]string(nil), m.unexpected...)
	rem := len(m.steps)
	m.mu.Unlock()
	if len(unexp) > 0 {
		t.Errorf("MockLLM received %d unexpected request(s): %v", len(unexp), unexp)
	}
	if rem > 0 {
		t.Errorf("MockLLM has %d unconsumed scripted step(s)", rem)
	}
}

// Requests returns a snapshot of all HTTP requests received by MockLLM.
func (m *MockLLM) Requests() []RecordedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]RecordedRequest, len(m.requests))
	for i, r := range m.requests {
		out[i] = RecordedRequest{
			Method: r.Method,
			Path:   r.Path,
			Header: r.Header.Clone(),
			Body:   append([]byte(nil), r.Body...),
		}
	}
	return out
}

func (m *MockLLM) nextStep(rec RecordedRequest) (ScriptStep, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = append(m.requests, rec)
	if len(m.steps) == 0 {
		m.unexpected = append(m.unexpected, fmt.Sprintf("#%d %s %s (%d bytes)", len(m.requests), rec.Method, rec.Path, len(rec.Body)))
		return ScriptStep{}, false
	}
	step := m.steps[0]
	m.steps = m.steps[1:]
	return step, true
}

func (m *MockLLM) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	step, ok := m.nextStep(RecordedRequest{Method: r.Method, Path: r.URL.Path, Header: r.Header.Clone(), Body: body})
	if !ok {
		http.Error(w, "mockllm: script exhausted; unexpected model request", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	emit := func(payload any) {
		raw, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		if flusher != nil {
			flusher.Flush()
		}
	}

	if step.Text != "" {
		emit(map[string]any{"choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": step.Text}}}})
	}
	for idx, tc := range step.ToolCalls {
		argsJSON := "{}"
		switch v := tc.Args.(type) {
		case nil:
		case string:
			argsJSON = v
		case json.RawMessage:
			argsJSON = string(v)
		default:
			if encoded, err := json.Marshal(v); err == nil {
				argsJSON = string(encoded)
			}
		}
		callID := tc.ID
		if callID == "" {
			callID = fmt.Sprintf("call_%d", idx+1)
		}
		emit(map[string]any{"choices": []map[string]any{{"index": 0, "delta": map[string]any{
			"tool_calls": []map[string]any{{
				"index": idx, "id": callID, "type": "function",
				"function": map[string]any{"name": tc.Name, "arguments": argsJSON},
			}},
		}}}})
	}

	reason := step.FinishReason
	if reason == "" {
		reason = "stop"
		if len(step.ToolCalls) > 0 {
			reason = "tool_calls"
		}
	}
	promptTokens := step.PromptTokens
	if promptTokens <= 0 {
		promptTokens = 100
	}
	compTokens := step.CompletionTokens
	if compTokens <= 0 {
		compTokens = 20
	}
	emit(map[string]any{
		"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": reason}},
		"usage":   map[string]any{"prompt_tokens": promptTokens, "completion_tokens": compTokens},
	})
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}
