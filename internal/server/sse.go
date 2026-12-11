package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wax0629/eri/pkg/core"
)

const (
	contentTypeSSE              = "text/event-stream; charset=utf-8"
	defaultSSEHeartbeatInterval = 15 * time.Second
	defaultSSEWriteTimeout      = 10 * time.Second
)

func (s *Server) registerEventRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/events", s.handleEvents)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	s.serveEvents(w, r, defaultSSEHeartbeatInterval, defaultSSEWriteTimeout)
}

func (s *Server) serveEvents(w http.ResponseWriter, r *http.Request, heartbeatInterval, writeTimeout time.Duration) {
	if s == nil || s.isClosed() || s.runtime == nil || s.runtime.Events() == nil {
		writeAPIError(w, core.ErrRuntimeClosed)
		return
	}
	if r == nil {
		writeAPIError(w, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "request is required", nil))
		return
	}

	opts, err := parseSSERequest(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}

	bus := s.runtime.Events()
	sub, err := bus.Subscribe(r.Context(), opts)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		writeAPIError(w, err)
		return
	}
	defer func() { _ = sub.Close() }()

	if r.Method == http.MethodHead {
		writeSSEHeaders(w)
		w.WriteHeader(http.StatusOK)
		return
	}

	rc := http.NewResponseController(w)
	if err := setSSEWriteDeadline(rc, time.Time{}); err != nil {
		return
	}

	if writeTimeout <= 0 {
		writeTimeout = defaultSSEWriteTimeout
	}

	writeSSEHeaders(w)
	w.WriteHeader(http.StatusOK)
	if err := writeSSEComment(w, rc, writeTimeout, "connected"); err != nil {
		return
	}

	if heartbeatInterval <= 0 {
		heartbeatInterval = defaultSSEHeartbeatInterval
	}
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()

	events := sub.Events()
	instID := bus.InstanceID()
	for {
		if r.Context().Err() != nil || s.isClosed() {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-s.closedCh:
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			if err := writeSSEEvent(w, rc, writeTimeout, instID, ev); err != nil {
				return
			}
			if ev.Type == core.EventResyncRequired {
				return
			}
			ticker.Reset(heartbeatInterval)
		case <-ticker.C:
			if err := writeSSEComment(w, rc, writeTimeout, "keepalive"); err != nil {
				return
			}
		}
	}
}

func parseSSERequest(r *http.Request) (core.SubscribeOptions, error) {
	cursor, err := ParseSSECursor(r)
	if err != nil {
		return core.SubscribeOptions{}, err
	}
	sessionID, err := parseSSESessionID(r)
	if err != nil {
		return core.SubscribeOptions{}, err
	}
	return core.SubscribeOptions{
		AfterSeq:             cursor.AfterSeq,
		InstanceID:           cursor.InstanceID,
		RequireInstanceMatch: cursor.RequireInstanceMatch,
		SessionID:            sessionID,
	}, nil
}

func parseSSESessionID(r *http.Request) (string, error) {
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return "", nil
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid query string", nil)
	}
	vals, ok := q["session_id"]
	if !ok {
		return "", nil
	}
	if len(vals) > 1 {
		return "", newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "session_id query parameter must not be repeated", map[string]any{"field": "session_id"})
	}
	if vals[0] != "" && strings.ContainsAny(vals[0], " \t\r\n") {
		return "", newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid session_id format", map[string]any{"field": "session_id"})
	}
	return vals[0], nil
}

func writeSSEHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", contentTypeSSE)
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
}

func setSSEWriteDeadline(rc *http.ResponseController, deadline time.Time) error {
	if err := rc.SetWriteDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}

func writeAndFlushSSE(w http.ResponseWriter, rc *http.ResponseController, writeTimeout time.Duration, data []byte) error {
	if err := setSSEWriteDeadline(rc, time.Now().Add(writeTimeout)); err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		return err
	}
	if err := rc.Flush(); err != nil {
		return err
	}
	return setSSEWriteDeadline(rc, time.Time{})
}

func writeSSEComment(w http.ResponseWriter, rc *http.ResponseController, writeTimeout time.Duration, comment string) error {
	return writeAndFlushSSE(w, rc, writeTimeout, fmt.Appendf(nil, ": %s\n\n", comment))
}

func writeSSEEvent(w http.ResponseWriter, rc *http.ResponseController, writeTimeout time.Duration, busInstanceID string, ev core.Event) error {
	out := normalizeSSEEvent(busInstanceID, ev)
	payload, err := json.Marshal(out)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if out.Type != core.EventResyncRequired && out.Seq > 0 {
		cursor := core.EventCursor{InstanceID: out.InstanceID, Seq: out.Seq}.String()
		buf.WriteString("id: ")
		buf.WriteString(cursor)
		buf.WriteByte('\n')
	}
	buf.WriteString("event: ")
	buf.WriteString(string(out.Type))
	buf.WriteByte('\n')
	buf.WriteString("data: ")
	buf.Write(payload)
	buf.WriteString("\n\n")

	return writeAndFlushSSE(w, rc, writeTimeout, buf.Bytes())
}

func normalizeSSEEvent(busInstanceID string, ev core.Event) core.Event {
	if ev.InstanceID == "" && busInstanceID != "" {
		ev.InstanceID = busInstanceID
	}
	if ev.Type == core.EventResyncRequired && ev.Resync != nil && ev.Resync.CurrentInstanceID == "" && busInstanceID != "" {
		resyncCopy := ev.Resync.Clone()
		resyncCopy.CurrentInstanceID = busInstanceID
		ev.Resync = resyncCopy
	}
	return ev
}
