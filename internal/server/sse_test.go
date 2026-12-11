package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
)

const sseTestTimeout = 5 * time.Second

type sseItem struct {
	Comment, ID, Event, Data string
	HasID                    bool
}

type sseReader struct {
	reader *bufio.Reader
	body   io.Closer
}

func (r *sseReader) next(t *testing.T) (sseItem, error) {
	t.Helper()
	item, err := r.nextWithTimeout()
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timed out waiting for SSE frame")
	}
	return item, err
}

func (r *sseReader) nextWithTimeout() (sseItem, error) {
	type res struct {
		item sseItem
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		item, err := r.readItem()
		ch <- res{item, err}
	}()
	timer := time.NewTimer(sseTestTimeout)
	defer timer.Stop()
	select {
	case out := <-ch:
		return out.item, out.err
	case <-timer.C:
		_ = r.body.Close()
		return sseItem{}, context.DeadlineExceeded
	}
}

func (r *sseReader) readItem() (sseItem, error) {
	var item sseItem
	var hasFields bool
	var dataLines []string
	for {
		line, err := r.reader.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && line == "" && !hasFields {
				return sseItem{}, io.EOF
			}
			if line == "" {
				return sseItem{}, err
			}
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if hasFields {
				item.Data = strings.Join(dataLines, "\n")
				return item, nil
			}
			if err != nil {
				return sseItem{}, err
			}
			continue
		}
		if strings.HasPrefix(line, ":") && !hasFields {
			comment := strings.TrimPrefix(strings.TrimPrefix(line, ":"), " ")
			if nextLine, nextErr := r.reader.ReadString('\n'); nextErr != nil && !errors.Is(nextErr, io.EOF) {
				return sseItem{}, nextErr
			} else if strings.TrimRight(nextLine, "\r\n") != "" {
				return sseItem{}, fmt.Errorf("unexpected line after comment %q: %q", comment, nextLine)
			}
			return sseItem{Comment: comment}, nil
		}
		hasFields = true
		field, val, _ := strings.Cut(line, ":")
		val = strings.TrimPrefix(val, " ")
		switch field {
		case "id":
			item.HasID, item.ID = true, val
		case "event":
			item.Event = val
		case "data":
			dataLines = append(dataLines, val)
		}
		if err != nil {
			item.Data = strings.Join(dataLines, "\n")
			return item, err
		}
	}
}

func (r *sseReader) nextEvent(t *testing.T) (sseItem, core.Event) {
	t.Helper()
	item, ev, err := r.nextEventErr()
	if err != nil {
		t.Fatalf("unexpected SSE read error waiting for event: %v", err)
	}
	return item, ev
}

func (r *sseReader) nextEventErr() (sseItem, core.Event, error) {
	for {
		item, err := r.nextWithTimeout()
		if err != nil {
			return sseItem{}, core.Event{}, err
		}
		if item.Comment != "" {
			continue
		}
		var ev core.Event
		if err := json.Unmarshal([]byte(item.Data), &ev); err != nil {
			return sseItem{}, core.Event{}, fmt.Errorf("unmarshal SSE event (%q): %w", item.Data, err)
		}
		return item, ev, nil
	}
}

func newSSEServer(t *testing.T, opts ...core.Option) (*Server, *core.Runtime, *httptest.Server) {
	t.Helper()
	rt, err := core.New(append([]core.Option{core.WithHome(t.TempDir())}, opts...)...)
	if err != nil {
		t.Fatalf("core.New(): %v", err)
	}
	t.Cleanup(func() {
		if err := rt.Close(); err != nil {
			t.Errorf("rt.Close(): %v", err)
		}
	})
	srv, err := New(rt)
	if err != nil {
		t.Fatalf("server.New(): %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, rt, ts
}

func openSSEStream(t *testing.T, baseURL, path, lastEventID string) (int, http.Header, *sseReader, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path, http.NoBody)
	if err != nil {
		cancel()
		t.Fatalf("NewRequest(%s): %v", path, err)
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		cancel()
		t.Fatalf("GET %s: %v", path, err)
	}
	var closeOnce sync.Once
	closeStream := func() {
		closeOnce.Do(func() {
			cancel()
			_ = resp.Body.Close()
		})
	}
	t.Cleanup(closeStream)
	return resp.StatusCode, resp.Header.Clone(), &sseReader{reader: bufio.NewReader(resp.Body), body: resp.Body}, closeStream
}

func assertSSEHeaders(t *testing.T, status int, h http.Header, wantInst string) {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	for k, want := range map[string]string{
		"Content-Type":      contentTypeSSE,
		"Cache-Control":     "no-cache, no-transform",
		"Connection":        "keep-alive",
		"X-Accel-Buffering": "no",
		EventInstanceHeader: wantInst,
	} {
		if got := h.Get(k); got != want {
			t.Fatalf("header %s = %q, want %q", k, got, want)
		}
	}
	if seqStr := h.Get(SnapshotSeqHeader); seqStr == "" {
		t.Fatalf("missing %s header", SnapshotSeqHeader)
	} else if _, err := strconv.ParseUint(seqStr, 10, 64); err != nil {
		t.Fatalf("invalid %s = %q: %v", SnapshotSeqHeader, seqStr, err)
	}
}

func mustPublishServerEvent(t *testing.T, rt *core.Runtime, ev core.Event) core.Event {
	t.Helper()
	out, err := rt.Events().Publish(ev)
	if err != nil {
		t.Fatalf("Publish(%q): %v", ev.Type, err)
	}
	return out
}

func assertHTTPErrorEnvelope(t *testing.T, client *http.Client, method, url, lastEventID string, wantStatus int, wantCode string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, http.NoBody)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do(%s %s): %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != wantStatus || resp.Header.Get("Content-Type") != contentTypeJSON {
		t.Fatalf("status=%d Content-Type=%q, want %d JSON", resp.StatusCode, resp.Header.Get("Content-Type"), wantStatus)
	}
	if wantStatus == http.StatusMethodNotAllowed && !strings.Contains(resp.Header.Get("Allow"), http.MethodGet) {
		t.Fatalf("Allow = %q, want GET", resp.Header.Get("Allow"))
	}
	var env ErrorEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if env.Error.Code != wantCode {
		t.Fatalf("error.code = %q, want %q", env.Error.Code, wantCode)
	}
}

func TestSSEValidationAndErrorResponses(t *testing.T) {
	t.Parallel()

	_, _, ts := newSSEServer(t)
	badCases := []struct {
		name, method, path, lastID string
		status                     int
		code                       string
	}{
		{"negative after_seq", http.MethodGet, "/api/events?after_seq=-1", "", http.StatusBadRequest, ErrCodeInvalidInput},
		{"non-numeric after_seq", http.MethodGet, "/api/events?after_seq=abc", "", http.StatusBadRequest, ErrCodeInvalidInput},
		{"duplicate after_seq", http.MethodGet, "/api/events?after_seq=1&after_seq=2", "", http.StatusBadRequest, ErrCodeInvalidInput},
		{"colon in instance_id", http.MethodGet, "/api/events?after_seq=1&instance_id=eb:1", "", http.StatusBadRequest, ErrCodeInvalidInput},
		{"duplicate instance_id", http.MethodGet, "/api/events?instance_id=a&instance_id=b", "", http.StatusBadRequest, ErrCodeInvalidInput},
		{"duplicate session_id", http.MethodGet, "/api/events?session_id=s1&session_id=s2", "", http.StatusBadRequest, ErrCodeInvalidInput},
		{"whitespace in session_id", http.MethodGet, "/api/events?session_id=s%201", "", http.StatusBadRequest, ErrCodeInvalidInput},
		{"malformed query escaping", http.MethodGet, "/api/events?session_id=%ZZ", "", http.StatusBadRequest, ErrCodeInvalidInput},
		{"Last-Event-ID missing instance", http.MethodGet, "/api/events", "42", http.StatusBadRequest, ErrCodeInvalidInput},
		{"Last-Event-ID bad seq", http.MethodGet, "/api/events", "eb_1:xyz", http.StatusBadRequest, ErrCodeInvalidInput},
		{"POST method not allowed", http.MethodPost, "/api/events", "", http.StatusMethodNotAllowed, ErrCodeMethodNotAllowed},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertHTTPErrorEnvelope(t, ts.Client(), tc.method, ts.URL+tc.path, tc.lastID, tc.status, tc.code)
		})
	}

	t.Run("HEAD returns 200 SSE headers immediately", func(t *testing.T) {
		t.Parallel()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodHead, ts.URL+"/api/events", http.NoBody)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("HEAD /api/events: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != contentTypeSSE || len(body) != 0 {
			t.Fatalf("HEAD status=%d ct=%q len=%d", resp.StatusCode, resp.Header.Get("Content-Type"), len(body))
		}
	})

	t.Run("closed event bus returns 503 runtime_closed", func(t *testing.T) {
		t.Parallel()
		_, closedRT, closedTS := newSSEServer(t)
		if err := closedRT.Close(); err != nil {
			t.Fatalf("closedRT.Close(): %v", err)
		}
		assertHTTPErrorEnvelope(t, closedTS.Client(), http.MethodGet, closedTS.URL+"/api/events", "", http.StatusServiceUnavailable, ErrCodeRuntimeClosed)
	})

	t.Run("pre-header deadline or Subscribe timeout returns JSON error envelope instead of implicit 200", func(t *testing.T) {
		t.Parallel()
		srv, _ := newTestServer(t)

		recDeadline := httptest.NewRecorder()
		failingW := &failingDeadlineWriter{ResponseWriter: recDeadline, err: errors.New("boom deadline")}
		srv.Handler().ServeHTTP(failingW, httptest.NewRequest(http.MethodGet, "/api/events", http.NoBody))
		assertAPIError(t, recDeadline, http.StatusInternalServerError, ErrCodeInternalError)

		expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		recTimeout := httptest.NewRecorder()
		reqTimeout := httptest.NewRequest(http.MethodGet, "/api/events", http.NoBody).WithContext(expiredCtx)
		srv.Handler().ServeHTTP(recTimeout, reqTimeout)
		assertAPIError(t, recTimeout, http.StatusInternalServerError, ErrCodeInternalError)
	})
}

type failingDeadlineWriter struct {
	http.ResponseWriter
	err error
}

func (w *failingDeadlineWriter) Unwrap() http.ResponseWriter      { return w.ResponseWriter }
func (w *failingDeadlineWriter) SetWriteDeadline(time.Time) error { return w.err }

func TestSSELiveStreamReplayLastEventIDAndSessionFilter(t *testing.T) {
	t.Parallel()

	_, rt, ts := newSSEServer(t)
	instID := rt.Events().InstanceID()

	t.Run("live stream handshake and composite event ID", func(t *testing.T) {
		status, headers, reader, closeStream := openSSEStream(t, ts.URL, "/api/events", "")
		defer closeStream()
		assertSSEHeaders(t, status, headers, instID)

		if first, err := reader.next(t); err != nil || first.Comment != "connected" {
			t.Fatalf("first frame = (%+v, %v), want : connected", first, err)
		}
		pub := mustPublishServerEvent(t, rt, core.Event{
			Type:      core.EventStreamEvent,
			SessionID: "sess_live",
			RunID:     "run_1",
			StepNo:    1,
			Stream:    &model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "hello sse"},
		})
		item, ev := reader.nextEvent(t)
		wantID := core.EventCursor{InstanceID: instID, Seq: pub.Seq}.String()
		if !item.HasID || item.ID != wantID || item.Event != "run.stream" ||
			ev.InstanceID != instID || ev.Seq != pub.Seq || ev.Stream == nil || ev.Stream.Delta != "hello sse" {
			t.Fatalf("SSE frame=(%+v, %+v), want id=%q", item, ev, wantID)
		}
		// Wire-level raw JSON key check for a regular event with non-zero step_no.
		var raw map[string]any
		if err := json.Unmarshal([]byte(item.Data), &raw); err != nil {
			t.Fatalf("unmarshal raw wire JSON: %v", err)
		}
		if raw["instance_id"] != instID || raw["seq"] != float64(pub.Seq) || raw["type"] != "run.stream" || raw["step_no"] != float64(1) {
			t.Fatalf("unexpected raw wire JSON for run.stream: %v", raw)
		}

		// Also verify step_no == 0 is omitted on the wire.
		pubZeroStep := mustPublishServerEvent(t, rt, core.Event{
			Type:      core.EventStreamEvent,
			SessionID: "sess_live",
			RunID:     "run_1",
			Stream:    &model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "no step"},
		})
		item2, _ := reader.nextEvent(t)
		var rawZero map[string]any
		if err := json.Unmarshal([]byte(item2.Data), &rawZero); err != nil {
			t.Fatalf("unmarshal raw wire JSON (step_no=0): %v", err)
		}
		if rawZero["seq"] != float64(pubZeroStep.Seq) {
			t.Fatalf("rawZero seq = %v, want %d", rawZero["seq"], pubZeroStep.Seq)
		}
		if _, exists := rawZero["step_no"]; exists {
			t.Fatalf("expected step_no=0 to be omitted in raw wire JSON, got %v", rawZero)
		}
	})

	t.Run("snapshot watermark handoff replays concurrent gap and streams live", func(t *testing.T) {
		mustPublishServerEvent(t, rt, core.Event{Type: core.EventSessionUpdated, SessionID: "sess_snap"})
		capResp, err := ts.Client().Get(ts.URL + "/api/capabilities")
		if err != nil {
			t.Fatalf("GET /api/capabilities: %v", err)
		}
		_ = capResp.Body.Close()

		replayed := mustPublishServerEvent(t, rt, core.Event{Type: core.EventRunStarted, SessionID: "sess_snap", RunID: "run_snap"})
		path := fmt.Sprintf("/api/events?after_seq=%s&instance_id=%s", capResp.Header.Get(SnapshotSeqHeader), capResp.Header.Get(EventInstanceHeader))
		status, headers, reader, closeStream := openSSEStream(t, ts.URL, path, "")
		defer closeStream()
		assertSSEHeaders(t, status, headers, instID)

		if item1, ev1 := reader.nextEvent(t); item1.ID != fmt.Sprintf("%s:%d", instID, replayed.Seq) || ev1.Seq != replayed.Seq {
			t.Fatalf("replayed = (%+v, %+v), want seq=%d", item1, ev1, replayed.Seq)
		}
		live := mustPublishServerEvent(t, rt, core.Event{Type: core.EventRunFinished, SessionID: "sess_snap", RunID: "run_snap"})
		if item2, ev2 := reader.nextEvent(t); item2.ID != fmt.Sprintf("%s:%d", instID, live.Seq) || ev2.Seq != live.Seq {
			t.Fatalf("live = (%+v, %+v), want seq=%d", item2, ev2, live.Seq)
		}
	})

	t.Run("Last-Event-ID overrides stale query cursor and preserves session_id filter", func(t *testing.T) {
		e1 := mustPublishServerEvent(t, rt, core.Event{Type: core.EventMessageAppended, SessionID: "sess_filter_a"})
		_ = mustPublishServerEvent(t, rt, core.Event{Type: core.EventMessageAppended, SessionID: "sess_filter_b"})
		e3 := mustPublishServerEvent(t, rt, core.Event{Type: core.EventActionUpdated, SessionID: "sess_filter_a"})

		lastID := core.EventCursor{InstanceID: instID, Seq: e1.Seq}.String()
		_, _, reader, closeStream := openSSEStream(t, ts.URL, "/api/events?session_id=sess_filter_a&after_seq=0&instance_id=eb_stale", lastID)
		defer closeStream()

		if item3, ev3 := reader.nextEvent(t); item3.ID != fmt.Sprintf("%s:%d", instID, e3.Seq) || ev3.Seq != e3.Seq {
			t.Fatalf("got (%+v, %+v), want e3 seq=%d", item3, ev3, e3.Seq)
		}

		_ = mustPublishServerEvent(t, rt, core.Event{Type: core.EventRunStarted, SessionID: "sess_filter_b"})
		allTypes := []core.EventType{
			core.EventSessionUpdated, core.EventInboxUpdated, core.EventRunStarted, core.EventRunStepStarted,
			core.EventStreamEvent, core.EventMessageAppended, core.EventActionUpdated, core.EventRunFinished,
		}
		for idx, et := range allTypes {
			evIn := core.Event{Type: et, SessionID: "sess_filter_a", RunID: "run_filter", StepNo: idx + 1, Data: json.RawMessage(`{"ok":true}`)}
			if et == core.EventStreamEvent {
				evIn.Stream = &model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "chunk"}
			}
			pubEv := mustPublishServerEvent(t, rt, evIn)
			item, gotEv := reader.nextEvent(t)
			if item.ID != fmt.Sprintf("%s:%d", instID, pubEv.Seq) || item.Event != string(et) || gotEv.Seq != pubEv.Seq || gotEv.SessionID != "sess_filter_a" {
				t.Fatalf("event[%s] = (%+v, %+v), want seq=%d", et, item, gotEv, pubEv.Seq)
			}
		}
	})
}

func assertResyncAndEOF(t *testing.T, reader *sseReader, wantReason string, wantAfter, wantLatest, wantOldest uint64, wantExpectedInst, wantCurrentInst string) {
	t.Helper()
	item, ev := reader.nextEvent(t)
	if item.HasID {
		t.Fatalf("resync_required frame MUST NOT contain id: line, got id=%q", item.ID)
	}
	if item.Event != "resync_required" || ev.Seq != 0 || ev.Type != core.EventResyncRequired || ev.Resync == nil || ev.InstanceID != wantCurrentInst {
		t.Fatalf("unexpected resync frame=(%+v, %+v)", item, ev)
	}
	r := ev.Resync
	if string(r.Reason) != wantReason || r.RequestedAfterSeq != wantAfter || r.LatestSeq != wantLatest ||
		r.OldestBufferedSeq != wantOldest || r.ExpectedInstanceID != wantExpectedInst || r.CurrentInstanceID != wantCurrentInst {
		t.Fatalf("resync = %+v, want reason=%q after=%d latest=%d oldest=%d expected=%q current=%q",
			*r, wantReason, wantAfter, wantLatest, wantOldest, wantExpectedInst, wantCurrentInst)
	}

	// Raw JSON wire-contract assertion: prevents struct omitempty regressions from hiding missing zero-value fields
	// and pins literal wire reason strings ("cursor_evicted" / "server_restarted" / "slow_consumer").
	var raw map[string]any
	if err := json.Unmarshal([]byte(item.Data), &raw); err != nil {
		t.Fatalf("unmarshal raw resync wire JSON: %v", err)
	}
	if seqVal, ok := raw["seq"]; !ok || seqVal != float64(0) {
		t.Fatalf("raw resync JSON missing explicit seq=0: %v", raw)
	}
	if raw["type"] != "resync_required" || raw["instance_id"] != wantCurrentInst {
		t.Fatalf("raw resync envelope mismatch: %v", raw)
	}
	rawResync, ok := raw["resync"].(map[string]any)
	if !ok {
		t.Fatalf("raw resync payload missing or not object: %v", raw)
	}
	for k, want := range map[string]any{
		"reason":              wantReason,
		"requested_after_seq": float64(wantAfter),
		"latest_seq":          float64(wantLatest),
		"oldest_buffered_seq": float64(wantOldest),
		"current_instance_id": wantCurrentInst,
	} {
		if got, exists := rawResync[k]; !exists || got != want {
			t.Fatalf("raw resync[%q] = (%v, exists=%v), want %v (full=%v)", k, got, exists, want, rawResync)
		}
	}
	if wantExpectedInst == "" {
		if v, exists := rawResync["expected_instance_id"]; exists {
			t.Fatalf("expected expected_instance_id to be omitted on wire, got %q (full=%v)", v, rawResync)
		}
	} else if got, exists := rawResync["expected_instance_id"]; !exists || got != wantExpectedInst {
		t.Fatalf("raw resync[expected_instance_id] = (%v, exists=%v), want %q", got, exists, wantExpectedInst)
	}

	if nextItem, err := reader.next(t); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF after resync_required, got (%+v, %v)", nextItem, err)
	}
}

func TestSSEResyncRequiredAllReasons(t *testing.T) {
	t.Parallel()

	t.Run("cursor_evicted", func(t *testing.T) {
		t.Parallel()
		_, rt, ts := newSSEServer(t, core.WithEventBusOptions(core.WithRingCapacity(3)))
		instID := rt.Events().InstanceID()
		for range 5 {
			mustPublishServerEvent(t, rt, core.Event{Type: core.EventInboxUpdated, SessionID: "s_evict"})
		}
		_, _, reader, closeStream := openSSEStream(t, ts.URL, fmt.Sprintf("/api/events?after_seq=1&instance_id=%s", instID), "")
		defer closeStream()
		assertResyncAndEOF(t, reader, "cursor_evicted", 1, 5, 3, instID, instID)
	})

	t.Run("cursor_evicted with session_id filter bypasses session filtering", func(t *testing.T) {
		t.Parallel()
		_, rt, ts := newSSEServer(t, core.WithEventBusOptions(core.WithRingCapacity(3)))
		instID := rt.Events().InstanceID()
		// Advance global seq to 5 purely via sess_b while client subscribes to sess_a.
		for range 5 {
			mustPublishServerEvent(t, rt, core.Event{Type: core.EventInboxUpdated, SessionID: "sess_b"})
		}
		_, _, reader, closeStream := openSSEStream(t, ts.URL, fmt.Sprintf("/api/events?session_id=sess_a&after_seq=1&instance_id=%s", instID), "")
		defer closeStream()
		assertResyncAndEOF(t, reader, "cursor_evicted", 1, 5, 3, instID, instID)
	})

	t.Run("server_restarted at cold-start after_seq=0 on empty new instance", func(t *testing.T) {
		t.Parallel()
		_, rt1, ts1 := newSSEServer(t)
		inst1 := rt1.Events().InstanceID()
		ts1.Close()
		_ = rt1.Close()

		// Brand-new instance with latest_seq == 0: explicit after_seq=0 + stale inst1 MUST NOT be
		// confused with cursorless live-only mode.
		_, rt2, ts2 := newSSEServer(t)
		inst2 := rt2.Events().InstanceID()
		_, _, reader, closeStream := openSSEStream(t, ts2.URL, fmt.Sprintf("/api/events?after_seq=0&instance_id=%s", inst1), "")
		defer closeStream()
		assertResyncAndEOF(t, reader, "server_restarted", 0, 0, 0, inst1, inst2)
	})

	t.Run("server_restarted variants and full snapshot recovery", func(t *testing.T) {
		t.Parallel()
		_, rt1, ts1 := newSSEServer(t)
		inst1 := rt1.Events().InstanceID()
		mustPublishServerEvent(t, rt1, core.Event{Type: core.EventSessionUpdated, SessionID: "s_restart"})
		mustPublishServerEvent(t, rt1, core.Event{Type: core.EventRunStarted, SessionID: "s_restart"})

		_, _, r1, c1 := openSSEStream(t, ts1.URL, fmt.Sprintf("/api/events?after_seq=0&instance_id=%s", inst1), "")
		item1, _ := r1.nextEvent(t)
		c1()
		ts1.Close()
		_ = rt1.Close()

		_, rt2, ts2 := newSSEServer(t)
		inst2 := rt2.Events().InstanceID()
		for range 3 {
			mustPublishServerEvent(t, rt2, core.Event{Type: core.EventSessionUpdated, SessionID: "s_restart"})
		}

		cases := []struct {
			path, lastID, wantExpected string
			wantAfter                  uint64
		}{
			{fmt.Sprintf("/api/events?after_seq=2&instance_id=%s", inst2), item1.ID, inst1, 1},
			{"/api/events?after_seq=2&instance_id=eb_old", "", "eb_old", 2},
			{"/api/events?after_seq=2", "", "", 2},
			{fmt.Sprintf("/api/events?after_seq=99&instance_id=%s", inst2), "", inst2, 99},
		}
		for _, tc := range cases {
			_, _, reader, closeStream := openSSEStream(t, ts2.URL, tc.path, tc.lastID)
			assertResyncAndEOF(t, reader, "server_restarted", tc.wantAfter, 3, 1, tc.wantExpected, inst2)
			closeStream()
		}

		capResp, err := ts2.Client().Get(ts2.URL + "/api/capabilities")
		if err != nil {
			t.Fatalf("GET /api/capabilities: %v", err)
		}
		_ = capResp.Body.Close()
		recPath := fmt.Sprintf("/api/events?after_seq=%s&instance_id=%s", capResp.Header.Get(SnapshotSeqHeader), capResp.Header.Get(EventInstanceHeader))
		_, _, recReader, recClose := openSSEStream(t, ts2.URL, recPath, "")
		defer recClose()
		ev4 := mustPublishServerEvent(t, rt2, core.Event{Type: core.EventRunFinished, SessionID: "s_restart"})
		if gotItem, gotEv := recReader.nextEvent(t); gotItem.ID != fmt.Sprintf("%s:%d", inst2, ev4.Seq) || gotEv.Seq != 4 {
			t.Fatalf("recovered event = (%+v, %+v), want seq=4", gotItem, gotEv)
		}
	})

	t.Run("slow_consumer", func(t *testing.T) {
		t.Parallel()
		rt, err := core.New(core.WithHome(t.TempDir()), core.WithEventBusOptions(core.WithSubscriberBuffer(2)))
		if err != nil {
			t.Fatalf("core.New(): %v", err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		srv, err := New(rt)
		if err != nil {
			t.Fatalf("server.New(): %v", err)
		}

		instID := rt.Events().InstanceID()
		writingEvent1, releaseWrite := make(chan struct{}), make(chan struct{})
		var flushCount int
		var flushMu sync.Mutex

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			srv.Handler().ServeHTTP(&blockingFlushWriter{
				ResponseWriter: w,
				onFlush: func() {
					flushMu.Lock()
					flushCount++
					n := flushCount
					flushMu.Unlock()
					if n == 2 { // Flush 1 is ": connected"; Flush 2 is event seq=1.
						close(writingEvent1)
						<-releaseWrite
					}
				},
			}, r)
		}))
		t.Cleanup(func() {
			select {
			case <-releaseWrite:
			default:
				close(releaseWrite)
			}
			ts.Close()
		})

		_, _, reader, closeStream := openSSEStream(t, ts.URL, "/api/events", "")
		defer closeStream()
		if first, err := reader.next(t); err != nil || first.Comment != "connected" {
			t.Fatalf("first = (%+v, %v), want : connected", first, err)
		}

		mustPublishServerEvent(t, rt, core.Event{Type: core.EventRunStarted, SessionID: "s_slow"})
		<-writingEvent1
		for range 3 {
			mustPublishServerEvent(t, rt, core.Event{Type: core.EventStreamEvent, SessionID: "s_slow"})
		}
		close(releaseWrite)

		if item1, ev1 := reader.nextEvent(t); item1.ID != fmt.Sprintf("%s:1", instID) || ev1.Seq != 1 {
			t.Fatalf("first event = (%+v, %+v), want seq=1", item1, ev1)
		}
		assertResyncAndEOF(t, reader, "slow_consumer", 0, 4, 1, "", instID)
	})
}

type blockingFlushWriter struct {
	http.ResponseWriter
	onFlush func()
}

func (w *blockingFlushWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *blockingFlushWriter) FlushError() error {
	if w.onFlush != nil {
		w.onFlush()
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func TestSSEHeartbeatWriteTimeoutAndLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("heartbeat comments survive short server WriteTimeout", func(t *testing.T) {
		t.Parallel()
		srv, rt := newTestServer(t)
		instID := rt.Events().InstanceID()

		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
			srv.serveEvents(w, r, 15*time.Millisecond, defaultSSEWriteTimeout)
		})
		ts := httptest.NewUnstartedServer(srv.withAPIEnvelope(mux))
		ts.Config.WriteTimeout = 30 * time.Millisecond
		ts.Start()
		t.Cleanup(ts.Close)

		status, headers, reader, closeStream := openSSEStream(t, ts.URL, "/api/events", "")
		defer closeStream()
		assertSSEHeaders(t, status, headers, instID)

		if first, err := reader.next(t); err != nil || first.Comment != "connected" {
			t.Fatalf("first = (%+v, %v), want : connected", first, err)
		}
		for i := range 3 {
			if hb, err := reader.next(t); err != nil || hb.Comment != "keepalive" {
				t.Fatalf("heartbeat[%d] = (%+v, %v), want : keepalive", i, hb, err)
			}
		}

		pub := mustPublishServerEvent(t, rt, core.Event{Type: core.EventSessionUpdated, SessionID: "s_hb"})
		if item, ev := reader.nextEvent(t); item.ID != fmt.Sprintf("%s:%d", instID, pub.Seq) || ev.Seq != pub.Seq {
			t.Fatalf("post-heartbeat event = (%+v, %+v)", item, ev)
		}
	})

	t.Run("client early disconnect unregisters cleanly", func(t *testing.T) {
		t.Parallel()
		_, rt, ts := newSSEServer(t, core.WithEventBusOptions(core.WithSubscriberBuffer(2)))

		_, _, reader, closeStream := openSSEStream(t, ts.URL, "/api/events", "")
		if first, err := reader.next(t); err != nil || first.Comment != "connected" {
			t.Fatalf("first = (%+v, %v)", first, err)
		}
		closeStream()

		for range 8 {
			mustPublishServerEvent(t, rt, core.Event{Type: core.EventInboxUpdated, SessionID: "s_disc"})
		}
		if err := rt.Close(); err != nil {
			t.Fatalf("rt.Close(): %v", err)
		}
	})

	t.Run("runtime shutdown gracefully closes open SSE streams", func(t *testing.T) {
		t.Parallel()
		_, rt, ts := newSSEServer(t)

		_, _, reader, closeStream := openSSEStream(t, ts.URL, "/api/events", "")
		defer closeStream()
		if first, err := reader.next(t); err != nil || first.Comment != "connected" {
			t.Fatalf("first = (%+v, %v)", first, err)
		}
		if err := rt.Close(); err != nil {
			t.Fatalf("rt.Close(): %v", err)
		}
		if item, err := reader.next(t); !errors.Is(err, io.EOF) {
			t.Fatalf("expected EOF on EventBus close, got (%+v, %v)", item, err)
		}
	})

	t.Run("stalled write aborts within per-write deadline and clears deadline after healthy writes", func(t *testing.T) {
		t.Parallel()
		srv, rt := newTestServer(t)

		const testWriteTimeout = 40 * time.Millisecond
		handlerDone := make(chan struct{})
		var (
			mu         sync.Mutex
			deadlines  []time.Time
			flushCount int
			sawTimeout bool
		)
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
			defer close(handlerDone)
			dw := &deadlineTrackingWriter{
				ResponseWriter: w,
				onSetDeadline: func(d time.Time) {
					mu.Lock()
					deadlines = append(deadlines, d)
					mu.Unlock()
				},
				onFlush: func(currentDeadline time.Time) error {
					mu.Lock()
					flushCount++
					n := flushCount
					mu.Unlock()
					if n == 2 { // Flush 1 is ": connected"; Flush 2 stalls on seq=1 until per-write deadline.
						if currentDeadline.IsZero() {
							return errors.New("missing per-write deadline on SSE flush")
						}
						wait := time.Until(currentDeadline)
						if wait > 0 {
							time.Sleep(wait)
						}
						mu.Lock()
						sawTimeout = true
						mu.Unlock()
						return os.ErrDeadlineExceeded
					}
					return nil
				},
			}
			srv.serveEvents(dw, r, time.Hour, testWriteTimeout)
		})
		ts := httptest.NewServer(srv.withAPIEnvelope(mux))
		t.Cleanup(ts.Close)

		_, _, reader, closeStream := openSSEStream(t, ts.URL, "/api/events", "")
		defer closeStream()
		if first, err := reader.next(t); err != nil || first.Comment != "connected" {
			t.Fatalf("first = (%+v, %v), want : connected", first, err)
		}

		start := time.Now()
		mustPublishServerEvent(t, rt, core.Event{Type: core.EventRunStarted, SessionID: "s_stall"})

		select {
		case <-handlerDone:
		case <-time.After(2 * time.Second):
			t.Fatal("SSE handler did not exit after stalled write hit per-write deadline")
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("stalled write exit took %v, expected bounded exit near %v", elapsed, testWriteTimeout)
		}

		mu.Lock()
		gotDeadlines := append([]time.Time(nil), deadlines...)
		gotTimeout := sawTimeout
		mu.Unlock()
		if !gotTimeout {
			t.Fatal("expected stalled flush to hit per-write deadline")
		}
		// Expect: [0] initial clear (zero), [1] :connected deadline (non-zero),
		// [2] post-:connected clear (zero), [3] event deadline (non-zero).
		if len(gotDeadlines) < 4 {
			t.Fatalf("recorded deadlines = %v, want at least 4 transitions", gotDeadlines)
		}
		if !gotDeadlines[0].IsZero() || gotDeadlines[1].IsZero() || !gotDeadlines[2].IsZero() || gotDeadlines[3].IsZero() {
			t.Fatalf("unexpected deadline lifecycle transitions: %v", gotDeadlines)
		}
	})

	t.Run("Server.Close gracefully terminates active SSE streams and rejects new ones", func(t *testing.T) {
		t.Parallel()
		srv, _, ts := newSSEServer(t)

		_, _, reader, closeStream := openSSEStream(t, ts.URL, "/api/events", "")
		defer closeStream()
		if first, err := reader.next(t); err != nil || first.Comment != "connected" {
			t.Fatalf("first = (%+v, %v), want : connected", first, err)
		}

		// Close is idempotent and must unblock active SSE connections without closing Runtime.
		srv.Close()
		srv.Close()

		if item, err := reader.next(t); !errors.Is(err, io.EOF) {
			t.Fatalf("expected EOF on Server.Close, got (%+v, %v)", item, err)
		}

		assertHTTPErrorEnvelope(t, ts.Client(), http.MethodGet, ts.URL+"/api/events", "", http.StatusServiceUnavailable, ErrCodeRuntimeClosed)
	})
}

type deadlineTrackingWriter struct {
	http.ResponseWriter
	mu            sync.Mutex
	curDeadline   time.Time
	onSetDeadline func(time.Time)
	onFlush       func(time.Time) error
}

func (w *deadlineTrackingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *deadlineTrackingWriter) SetWriteDeadline(d time.Time) error {
	w.mu.Lock()
	w.curDeadline = d
	w.mu.Unlock()
	if w.onSetDeadline != nil {
		w.onSetDeadline(d)
	}
	return http.NewResponseController(w.ResponseWriter).SetWriteDeadline(d)
}

func (w *deadlineTrackingWriter) FlushError() error {
	w.mu.Lock()
	d := w.curDeadline
	w.mu.Unlock()
	if w.onFlush != nil {
		if err := w.onFlush(d); err != nil {
			return err
		}
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func TestSSEConcurrentMultiClients(t *testing.T) {
	t.Parallel()

	const numSessions, publishers, eventsPerSession = 4, 3, 15
	_, rt, ts := newSSEServer(t, core.WithEventBusOptions(core.WithRingCapacity(1024), core.WithSubscriberBuffer(512)))
	instID := rt.Events().InstanceID()

	for i := range 4 {
		mustPublishServerEvent(t, rt, core.Event{Type: core.EventSessionUpdated, SessionID: fmt.Sprintf("sess_%d", i%numSessions)})
	}
	seedEnd := rt.Events().SnapshotSeq()

	type clientSpec struct {
		path, sessionID string
		minSeq          uint64
		wantCount       int
	}
	totalAfterSeed := publishers * numSessions * eventsPerSession
	specs := []clientSpec{
		{path: "/api/events?after_seq=0&instance_id=" + instID, minSeq: 1, wantCount: int(seedEnd) + totalAfterSeed},
		{path: "/api/events?after_seq=0&instance_id=" + instID, minSeq: 1, wantCount: int(seedEnd) + totalAfterSeed},
		{path: fmt.Sprintf("/api/events?after_seq=%d&instance_id=%s", seedEnd, instID), minSeq: seedEnd + 1, wantCount: totalAfterSeed},
		{path: fmt.Sprintf("/api/events?after_seq=%d&instance_id=%s", seedEnd, instID), minSeq: seedEnd + 1, wantCount: totalAfterSeed},
	}
	for s := range numSessions {
		sid := fmt.Sprintf("sess_%d", s)
		specs = append(specs, clientSpec{
			path:      fmt.Sprintf("/api/events?session_id=%s&after_seq=%d&instance_id=%s", sid, seedEnd, instID),
			sessionID: sid,
			minSeq:    seedEnd + 1,
			wantCount: publishers * eventsPerSession,
		})
	}

	var clientWG, transientWG sync.WaitGroup
	errCh := make(chan error, len(specs)+publishers)
	for _, sp := range specs {
		_, _, reader, closeStream := openSSEStream(t, ts.URL, sp.path, "")
		defer closeStream()
		if first, err := reader.next(t); err != nil || first.Comment != "connected" {
			t.Fatalf("client %s handshake = (%+v, %v)", sp.path, first, err)
		}
		clientWG.Add(1)
		go func(spec clientSpec, r *sseReader) {
			defer clientWG.Done()
			var prevSeq uint64
			for idx := range spec.wantCount {
				item, ev, err := r.nextEventErr()
				if err != nil {
					errCh <- fmt.Errorf("%s event[%d]: %w", spec.path, idx, err)
					return
				}
				wantID := core.EventCursor{InstanceID: instID, Seq: ev.Seq}.String()
				if ev.Seq < spec.minSeq || ev.Seq <= prevSeq || item.ID != wantID {
					errCh <- fmt.Errorf("%s event[%d] bad seq/id: seq=%d prev=%d id=%q", spec.path, idx, ev.Seq, prevSeq, item.ID)
					return
				}
				if spec.sessionID != "" && ev.SessionID != spec.sessionID {
					errCh <- fmt.Errorf("%s received wrong session %q", spec.path, ev.SessionID)
					return
				}
				prevSeq = ev.Seq
			}
		}(sp, reader)
	}

	for range 2 {
		_, _, reader, closeStream := openSSEStream(t, ts.URL, "/api/events", "")
		if first, err := reader.next(t); err != nil || first.Comment != "connected" {
			t.Fatalf("transient handshake = (%+v, %v)", first, err)
		}
		transientWG.Add(1)
		go func(closeFn func()) {
			defer transientWG.Done()
			closeFn()
		}(closeStream)
	}
	t.Cleanup(transientWG.Wait)

	var pubWG sync.WaitGroup
	for range publishers {
		pubWG.Add(1)
		go func() {
			defer pubWG.Done()
			for i := range eventsPerSession {
				for s := range numSessions {
					if _, err := rt.Events().Publish(core.Event{
						Type:      core.EventMessageAppended,
						SessionID: fmt.Sprintf("sess_%d", s),
						StepNo:    i + 1,
					}); err != nil {
						errCh <- err
						return
					}
				}
			}
		}()
	}
	pubWG.Wait()
	clientWG.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
