package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

type sessionResponse struct {
	ID              string          `json:"id"`
	ProjectID       string          `json:"project_id"`
	ParentSessionID string          `json:"parent_session_id"`
	ForkedUpToSeq   int64           `json:"forked_up_to_seq"`
	Title           string          `json:"title"`
	ActiveModel     string          `json:"active_model"`
	Paused          bool            `json:"paused"`
	ArchivedAt      *time.Time      `json:"archived_at"`
	Version         int64           `json:"version"`
	Metadata        json.RawMessage `json:"metadata"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
}

type messageResponse struct {
	ID            string               `json:"id"`
	SessionID     string               `json:"session_id"`
	Seq           int64                `json:"seq"`
	RunID         string               `json:"run_id,omitempty"`
	StepNo        int                  `json:"step_no"`
	Role          model.Role           `json:"role"`
	Content       []model.ContentBlock `json:"content"`
	Provider      string               `json:"provider,omitempty"`
	WireAPI       model.WireAPI        `json:"wire_api,omitempty"`
	Model         string               `json:"model,omitempty"`
	ThinkingLevel model.ThinkingLevel  `json:"thinking_level,omitempty"`
	StopReason    model.StopReason     `json:"stop_reason,omitempty"`
	ErrorMessage  string               `json:"error_message,omitempty"`
	Usage         *model.Usage         `json:"usage"`
	Cost          model.Cost           `json:"cost"`
	Metadata      json.RawMessage      `json:"metadata"`
	CreatedAt     time.Time            `json:"created_at"`
}

type patchField[T any] struct {
	set   bool
	null  bool
	value T
}

func (p *patchField[T]) UnmarshalJSON(data []byte) error {
	p.set = true
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		p.null = true
		var zero T
		p.value = zero
		return nil
	}
	p.null = false
	return json.Unmarshal(data, &p.value)
}

type createSessionRequest struct {
	ProjectID   string          `json:"project_id"`
	Title       string          `json:"title"`
	ActiveModel string          `json:"active_model"`
	Metadata    json.RawMessage `json:"metadata"`
}

type patchSessionRequest struct {
	Version     patchField[int64]           `json:"version"`
	ProjectID   patchField[string]          `json:"project_id"`
	Title       patchField[string]          `json:"title"`
	ActiveModel patchField[string]          `json:"active_model"`
	Archived    patchField[bool]            `json:"archived"`
	Metadata    patchField[json.RawMessage] `json:"metadata"`
}

type forkSessionRequest struct {
	RunID       string             `json:"run_id"`
	StepNo      *int               `json:"step_no"`
	UpToSeq     *int64             `json:"up_to_seq"`
	Title       string             `json:"title"`
	ActiveModel patchField[string] `json:"active_model"`
}

type sessionEventData struct {
	Action      string     `json:"action"`
	SessionID   string     `json:"session_id"`
	ProjectID   string     `json:"project_id,omitempty"`
	Title       string     `json:"title,omitempty"`
	ActiveModel string     `json:"active_model,omitempty"`
	Paused      *bool      `json:"paused,omitempty"`
	ArchivedAt  *time.Time `json:"archived_at,omitempty"`
	Version     int64      `json:"version,omitempty"`
}

func (s *Server) registerSessionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/sessions", s.handleCreateSession)
	mux.HandleFunc("GET /api/sessions", s.handleListSessions)
	mux.HandleFunc("GET /api/sessions/{session_id}", s.handleGetSession)
	mux.HandleFunc("PATCH /api/sessions/{session_id}", s.handlePatchSession)
	mux.HandleFunc("DELETE /api/sessions/{session_id}", s.handleDeleteSession)
	mux.HandleFunc("GET /api/sessions/{session_id}/messages", s.handleListSessionMessages)
	mux.HandleFunc("POST /api/sessions/{session_id}/fork", s.handleForkSession)
}

func decodeJSONObject[T any](w http.ResponseWriter, r *http.Request) (T, error) {
	var dst *T
	if err := decodeJSONBody(w, r, &dst); err != nil {
		var zero T
		return zero, err
	}
	if dst == nil {
		var zero T
		return zero, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "request body must be a JSON object", nil)
	}
	return *dst, nil
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	req, err := decodeJSONObject[createSessionRequest](w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := validateOptionalID(req.ProjectID, "project_id"); err != nil {
		writeAPIError(w, err)
		return
	}
	activeModel, err := resolveSessionCreateModel(s.runtime, req.ActiveModel)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	created, err := s.runtime.Store().CreateSession(r.Context(), store.Session{
		ProjectID: req.ProjectID, Title: req.Title, ActiveModel: activeModel, Metadata: req.Metadata,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := s.publishSessionEvent("created", created); err != nil && !errors.Is(err, core.ErrEventBusClosed) {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toSessionResponse(created))
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	pageParams, err := parsePageParams(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	filter, err := parseListSessionsFilter(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sessions, err := s.runtime.Store().ListSessions(r.Context(), filter)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	rawPage, err := paginateByKey(sessions, pageParams.Marker, pageParams.Limit, func(item store.Session) string {
		return item.ID
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	dtos := make([]sessionResponse, len(rawPage.Items))
	for i := range rawPage.Items {
		dtos[i] = toSessionResponse(rawPage.Items[i])
	}
	writeJSON(w, http.StatusOK, PageResponse[sessionResponse]{
		Items:      dtos,
		NextMarker: rawPage.NextMarker,
		HasMore:    rawPage.HasMore,
	})
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	sessionID, err := pathSessionID(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sess, err := s.runtime.Store().GetSession(r.Context(), sessionID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toSessionResponse(sess))
}

func (s *Server) handlePatchSession(w http.ResponseWriter, r *http.Request) {
	sessionID, err := pathSessionID(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	req, err := decodeJSONObject[patchSessionRequest](w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := validatePatchSessionRequest(req); err != nil {
		writeAPIError(w, err)
		return
	}
	cur, err := s.runtime.Store().GetSession(r.Context(), sessionID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if cur.Version != req.Version.value {
		writeAPIError(w, fmt.Errorf("%w: session %s version %d is stale", store.ErrConflict, sessionID, req.Version.value))
		return
	}
	next, err := applySessionPatch(s.runtime, cur, req)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	updated, err := s.runtime.Store().UpdateSession(r.Context(), next)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := s.publishSessionEvent("updated", updated); err != nil && !errors.Is(err, core.ErrEventBusClosed) {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toSessionResponse(updated))
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	sessionID, err := pathSessionID(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := s.runtime.Store().DeleteSession(r.Context(), sessionID); err != nil {
		writeAPIError(w, err)
		return
	}
	if err := s.publishSessionEvent("deleted", store.Session{ID: sessionID}); err != nil && !errors.Is(err, core.ErrEventBusClosed) {
		writeAPIError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListSessionMessages(w http.ResponseWriter, r *http.Request) {
	sessionID, err := pathSessionID(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	pageParams, err := parsePageParams(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	st := s.runtime.Store()
	if _, err := st.GetSession(r.Context(), sessionID); err != nil {
		writeAPIError(w, err)
		return
	}
	msgs, err := st.ListMessages(r.Context(), sessionID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	rawPage, err := paginateByKey(msgs, pageParams.Marker, pageParams.Limit, func(item store.StoredMessage) string {
		return strconv.FormatInt(item.Seq, 10)
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	dtos := make([]messageResponse, len(rawPage.Items))
	for i := range rawPage.Items {
		dtos[i] = toMessageResponse(rawPage.Items[i])
	}
	writeJSON(w, http.StatusOK, PageResponse[messageResponse]{
		Items:      dtos,
		NextMarker: rawPage.NextMarker,
		HasMore:    rawPage.HasMore,
	})
}

func (s *Server) handleForkSession(w http.ResponseWriter, r *http.Request) {
	sessionID, err := pathSessionID(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	req, err := decodeJSONObject[forkSessionRequest](w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	forkReq, err := buildForkRequest(s.runtime, sessionID, req)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	forked, err := s.runtime.ForkSession(r.Context(), forkReq)
	if err != nil {
		if forked.ID == "" || !errors.Is(err, core.ErrEventBusClosed) {
			writeAPIError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusCreated, toSessionResponse(forked))
}

func invalidFieldError(field, message string) *APIError {
	return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, message, map[string]any{"field": field})
}

func pathSessionID(r *http.Request) (string, error) {
	id := r.PathValue("session_id")
	if strings.TrimSpace(id) == "" || strings.TrimSpace(id) != id {
		return "", invalidFieldError("session_id", "invalid session_id path parameter")
	}
	return id, nil
}

func validateOptionalID(val, field string) error {
	if val != "" && (strings.TrimSpace(val) == "" || strings.TrimSpace(val) != val) {
		return invalidFieldError(field, fmt.Sprintf("invalid %s format", field))
	}
	return nil
}

func parseListSessionsFilter(r *http.Request) (store.ListSessionsFilter, error) {
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return store.ListSessionsFilter{}, nil
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return store.ListSessionsFilter{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid query string", nil)
	}
	var filter store.ListSessionsFilter
	if vals, ok := q["project_id"]; ok {
		if len(vals) > 1 {
			return store.ListSessionsFilter{}, invalidFieldError("project_id", "project_id query parameter must not be repeated")
		}
		if err := validateOptionalID(vals[0], "project_id"); err != nil {
			return store.ListSessionsFilter{}, err
		}
		filter.ProjectID = vals[0]
	}
	if vals, ok := q["include_archived"]; ok {
		if len(vals) > 1 {
			return store.ListSessionsFilter{}, invalidFieldError("include_archived", "include_archived query parameter must not be repeated")
		}
		switch vals[0] {
		case "true":
			filter.IncludeArchived = true
		case "false":
			filter.IncludeArchived = false
		default:
			return store.ListSessionsFilter{}, invalidFieldError("include_archived", "include_archived must be true or false")
		}
	}
	return filter, nil
}

func validatePatchSessionRequest(req patchSessionRequest) error {
	if !req.Version.set || req.Version.null || req.Version.value < 1 {
		return invalidFieldError("version", "version must be an integer >= 1")
	}
	if !req.ProjectID.set && !req.Title.set && !req.ActiveModel.set && !req.Archived.set && !req.Metadata.set {
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "at least one mutable field must be provided", nil)
	}
	if req.ProjectID.set && !req.ProjectID.null {
		if err := validateOptionalID(req.ProjectID.value, "project_id"); err != nil {
			return err
		}
	}
	for _, chk := range []struct {
		field       string
		set, isNull bool
	}{
		{"title", req.Title.set, req.Title.null},
		{"active_model", req.ActiveModel.set, req.ActiveModel.null},
		{"archived", req.Archived.set, req.Archived.null},
		{"metadata", req.Metadata.set, req.Metadata.null},
	} {
		if chk.set && chk.isNull {
			return invalidFieldError(chk.field, fmt.Sprintf("%s must not be null", chk.field))
		}
	}
	if req.ActiveModel.set && req.ActiveModel.value != "" {
		return validateModelRefSyntax(req.ActiveModel.value)
	}
	return nil
}

func applySessionPatch(rt *core.Runtime, cur store.Session, req patchSessionRequest) (store.Session, error) {
	next := cur
	next.Version = req.Version.value
	if req.ProjectID.set {
		next.ProjectID = req.ProjectID.value
	}
	if req.Title.set {
		next.Title = req.Title.value
	}
	if req.ActiveModel.set {
		if req.ActiveModel.value == "" {
			next.ActiveModel = ""
		} else {
			resolved, err := resolveExplicitModelRef(rt, req.ActiveModel.value)
			if err != nil {
				return store.Session{}, err
			}
			next.ActiveModel = resolved
		}
	}
	if req.Archived.set {
		if req.Archived.value && next.ArchivedAt == nil {
			now := time.Now().UTC()
			next.ArchivedAt = &now
		} else if !req.Archived.value {
			next.ArchivedAt = nil
		}
	}
	if req.Metadata.set {
		next.Metadata = req.Metadata.value
	}
	return next, nil
}

func buildForkRequest(rt *core.Runtime, sessionID string, req forkSessionRequest) (core.ForkRequest, error) {
	if err := validateOptionalID(req.RunID, "run_id"); err != nil {
		return core.ForkRequest{}, err
	}
	switch {
	case req.UpToSeq != nil && req.RunID != "":
		return core.ForkRequest{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "specify either up_to_seq or run_id, not both", nil)
	case req.RunID == "" && req.StepNo != nil:
		return core.ForkRequest{}, invalidFieldError("step_no", "step_no requires run_id")
	case req.RunID != "" && req.StepNo == nil:
		return core.ForkRequest{}, invalidFieldError("step_no", "step_no is required when run_id is specified")
	case req.RunID == "" && req.UpToSeq == nil:
		return core.ForkRequest{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "either up_to_seq or (run_id, step_no) is required", nil)
	case req.UpToSeq != nil && *req.UpToSeq < 0:
		return core.ForkRequest{}, invalidFieldError("up_to_seq", "up_to_seq must be >= 0")
	case req.StepNo != nil && *req.StepNo < 0:
		return core.ForkRequest{}, invalidFieldError("step_no", "step_no must be >= 0")
	}

	var activeModel string
	if req.ActiveModel.set {
		if req.ActiveModel.null {
			return core.ForkRequest{}, invalidFieldError("active_model", "active_model must not be null")
		}
		if req.ActiveModel.value != "" {
			var err error
			activeModel, err = resolveExplicitModelRef(rt, req.ActiveModel.value)
			if err != nil {
				return core.ForkRequest{}, err
			}
		}
	}
	out := core.ForkRequest{
		SourceSessionID: sessionID, RunID: req.RunID, Title: req.Title, ActiveModel: activeModel,
	}
	if req.StepNo != nil {
		out.StepNo = *req.StepNo
	}
	if req.UpToSeq != nil {
		out.UpToSeq = *req.UpToSeq
	}
	return out, nil
}

func resolveSessionCreateModel(rt *core.Runtime, requested string) (string, error) {
	if requested != "" {
		return resolveExplicitModelRef(rt, requested)
	}
	if rt == nil {
		return "", nil
	}
	def := strings.TrimSpace(rt.DefaultModel())
	if def == "" {
		return "", nil
	}
	if reg := rt.Models(); reg != nil {
		if spec, err := reg.Resolve(def); err == nil {
			return model.FormatModelRef(spec.Provider, spec.Model), nil
		}
	}
	return def, nil
}

func validateModelRefSyntax(ref string) error {
	if strings.ContainsAny(ref, " \t\r\n") {
		return invalidFieldError("active_model", "active_model must not contain whitespace")
	}
	if prov, mod, hasSlash := strings.Cut(ref, "/"); hasSlash && (prov == "" || mod == "") {
		return invalidFieldError("active_model", "active_model must be <provider>/<model> or <model>")
	}
	return nil
}

func resolveExplicitModelRef(rt *core.Runtime, ref string) (string, error) {
	if err := validateModelRefSyntax(ref); err != nil {
		return "", err
	}
	if rt == nil || rt.Models() == nil {
		return ref, nil
	}
	spec, err := rt.Models().Resolve(ref)
	if err != nil {
		return "", err
	}
	return model.FormatModelRef(spec.Provider, spec.Model), nil
}

func (s *Server) publishSessionEvent(action string, sess store.Session) error {
	bus := s.runtime.Events()
	if bus == nil {
		return nil
	}
	payload := sessionEventData{
		Action:      action,
		SessionID:   sess.ID,
		ProjectID:   sess.ProjectID,
		Title:       sess.Title,
		ActiveModel: sess.ActiveModel,
		ArchivedAt:  utcTimePtr(sess.ArchivedAt),
		Version:     sess.Version,
	}
	if action != "deleted" {
		paused := sess.Paused
		payload.Paused = &paused
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal session.updated payload: %w", err)
	}
	_, err = bus.Publish(core.Event{Type: core.EventSessionUpdated, SessionID: sess.ID, Data: raw})
	return err
}

func toSessionResponse(sess store.Session) sessionResponse {
	return sessionResponse{
		ID:              sess.ID,
		ProjectID:       sess.ProjectID,
		ParentSessionID: sess.ParentSessionID,
		ForkedUpToSeq:   sess.ForkedUpToSeq,
		Title:           sess.Title,
		ActiveModel:     sess.ActiveModel,
		Paused:          sess.Paused,
		ArchivedAt:      utcTimePtr(sess.ArchivedAt),
		Version:         sess.Version,
		Metadata:        fallbackMetadata(sess.Metadata),
		CreatedAt:       sess.CreatedAt.UTC(),
		UpdatedAt:       sess.UpdatedAt.UTC(),
	}
}

func toMessageResponse(m store.StoredMessage) messageResponse {
	content := make([]model.ContentBlock, len(m.Content))
	for i := range m.Content {
		content[i] = m.Content[i].Clone()
	}
	cost := m.Cost.Clone()
	if cost.Status == "" {
		cost.Status = model.CostStatusUnknown
		cost.CostUSD = nil
	}
	return messageResponse{
		ID:            m.ID,
		SessionID:     m.SessionID,
		Seq:           m.Seq,
		RunID:         m.RunID,
		StepNo:        m.StepNo,
		Role:          m.Role,
		Content:       content,
		Provider:      m.Provider,
		WireAPI:       m.WireAPI,
		Model:         m.Model,
		ThinkingLevel: m.ThinkingLevel,
		StopReason:    m.StopReason,
		ErrorMessage:  m.ErrorMessage,
		Usage:         m.Usage.Clone(),
		Cost:          cost,
		Metadata:      fallbackMetadata(m.Metadata),
		CreatedAt:     m.CreatedAt.UTC(),
	}
}

func utcTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func fallbackMetadata(raw json.RawMessage) json.RawMessage {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 {
		return append(json.RawMessage(nil), trimmed...)
	}
	return json.RawMessage("{}")
}
