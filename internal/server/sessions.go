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
	"unicode"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

type sessionResponse struct {
	ID              string              `json:"id"`
	ProjectID       string              `json:"project_id"`
	ParentSessionID string              `json:"parent_session_id"`
	ForkedUpToSeq   int64               `json:"forked_up_to_seq"`
	Title           string              `json:"title"`
	ActiveModel     string              `json:"active_model"`
	ThinkingLevel   model.ThinkingLevel `json:"thinking_level"`
	Paused          bool                `json:"paused"`
	ArchivedAt      *time.Time          `json:"archived_at"`
	Version         int64               `json:"version"`
	Metadata        json.RawMessage     `json:"metadata"`
	CreatedAt       time.Time           `json:"created_at"`
	UpdatedAt       time.Time           `json:"updated_at"`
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
	ProjectID     patchField[string]          `json:"project_id"`
	Title         patchField[string]          `json:"title"`
	ActiveModel   patchField[string]          `json:"active_model"`
	ThinkingLevel patchField[string]          `json:"thinking_level"`
	Metadata      patchField[json.RawMessage] `json:"metadata"`
}

type patchSessionRequest struct {
	Version       patchField[int64]           `json:"version"`
	ProjectID     patchField[string]          `json:"project_id"`
	Title         patchField[string]          `json:"title"`
	ActiveModel   patchField[string]          `json:"active_model"`
	ThinkingLevel patchField[string]          `json:"thinking_level"`
	Archived      patchField[bool]            `json:"archived"`
	Metadata      patchField[json.RawMessage] `json:"metadata"`
}

type forkSessionRequest struct {
	RunID         patchField[string] `json:"run_id"`
	StepNo        *int               `json:"step_no"`
	UpToSeq       *int64             `json:"up_to_seq"`
	Title         patchField[string] `json:"title"`
	ActiveModel   patchField[string] `json:"active_model"`
	ThinkingLevel patchField[string] `json:"thinking_level"`
}

type sessionEventData struct {
	Action          string              `json:"action"`
	SessionID       string              `json:"session_id"`
	ProjectID       string              `json:"project_id"`
	ParentSessionID string              `json:"parent_session_id"`
	ForkedUpToSeq   int64               `json:"forked_up_to_seq"`
	Title           string              `json:"title"`
	ActiveModel     string              `json:"active_model"`
	ThinkingLevel   model.ThinkingLevel `json:"thinking_level"`
	Paused          bool                `json:"paused"`
	ArchivedAt      *time.Time          `json:"archived_at"`
	Version         int64               `json:"version"`
	UpdatedAt       time.Time           `json:"updated_at"`
}

type sessionDeletedEventData struct {
	Action    string `json:"action"`
	SessionID string `json:"session_id"`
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

func (s *Server) sessionStore() (*store.Store, error) {
	if s.runtime.IsClosed() {
		return nil, core.ErrRuntimeClosed
	}
	return s.runtime.Store(), nil
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	req, err := decodeJSONObject[createSessionRequest](w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := validateCreateSessionRequest(req); err != nil {
		writeAPIError(w, err)
		return
	}
	st, err := s.sessionStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	activeModel, err := resolveSessionCreateModel(s.runtime, req.ActiveModel.value)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	created, err := st.CreateSession(r.Context(), store.Session{
		ProjectID:     req.ProjectID.value,
		Title:         req.Title.value,
		ActiveModel:   activeModel,
		ThinkingLevel: model.ThinkingLevel(req.ThinkingLevel.value),
		Metadata:      req.Metadata.value,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	s.publishSessionEvent("created", created)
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
	st, err := s.sessionStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	rawPage, err := st.ListSessionsPage(r.Context(), filter, store.PageParams{
		Marker: pageParams.Marker,
		Limit:  pageParams.Limit,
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
	st, err := s.sessionStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sess, err := st.GetSession(r.Context(), sessionID)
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
	st, err := s.sessionStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	cur, err := st.GetSession(r.Context(), sessionID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if req.ProjectID.set && cur.ProjectID != req.ProjectID.value {
		unlock, ok := s.tryBeginSessionMaintenance(sessionID)
		if !ok {
			writeAPIError(w, sessionMaintenanceConflictError("update project_id"))
			return
		}
		defer unlock()
		if _, cur, err = s.loadIdleSession(r.Context(), sessionID, "change project"); err != nil {
			writeAPIError(w, err)
			return
		}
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
	updated, err := st.UpdateSession(r.Context(), next)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if s.knowledge != nil && cur.ProjectID != updated.ProjectID {
		s.knowledge.InvalidateSession(sessionID)
	}
	if req.Archived.set && req.Archived.value && updated.ArchivedAt != nil {
		s.reapSessionProcesses(r.Context(), sessionID)
	}
	s.publishSessionEvent("updated", updated)
	writeJSON(w, http.StatusOK, toSessionResponse(updated))
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	sessionID, err := pathSessionID(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	st, err := s.sessionStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := st.DeleteSession(r.Context(), sessionID); err != nil {
		writeAPIError(w, err)
		return
	}
	if s.knowledge != nil {
		s.knowledge.InvalidateSession(sessionID)
	}
	if s.runtime != nil {
		abortCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), sessionReapTimeout)
		_, _ = s.runtime.AbortSession(abortCtx, sessionID)
		cancel()
	}
	s.reapSessionProcesses(r.Context(), sessionID)
	s.publishSessionDeletedEvent(sessionID)
	w.WriteHeader(http.StatusNoContent)
}

const sessionReapTimeout = 10 * time.Second

func (s *Server) reapSessionProcesses(reqCtx context.Context, sessionID string) {
	if s == nil || s.processes == nil || sessionID == "" {
		return
	}
	base := context.Background()
	if reqCtx != nil {
		base = context.WithoutCancel(reqCtx)
	}
	reapCtx, cancel := context.WithTimeout(base, sessionReapTimeout)
	defer cancel()
	_ = s.processes.ReapSession(reapCtx, sessionID)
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
	st, err := s.sessionStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	rawPage, err := st.ListMessagesPage(r.Context(), sessionID, store.PageParams{
		Marker: pageParams.Marker,
		Limit:  pageParams.Limit,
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
	if id == "" || strings.IndexFunc(id, unicode.IsSpace) >= 0 {
		return "", invalidFieldError("session_id", "invalid session_id path parameter")
	}
	return id, nil
}

func validateOptionalID(val, field string) error {
	if val != "" && strings.IndexFunc(val, unicode.IsSpace) >= 0 {
		return invalidFieldError(field, fmt.Sprintf("invalid %s format", field))
	}
	return nil
}

func validateOptionalThinkingLevel(field patchField[string]) (model.ThinkingLevel, error) {
	if !field.set {
		return "", nil
	}
	if field.null {
		return "", invalidFieldError("thinking_level", "thinking_level must not be null")
	}
	if field.value == "" {
		return "", nil
	}
	lvl := model.ThinkingLevel(field.value)
	if !lvl.IsValid() {
		return "", invalidFieldError("thinking_level", fmt.Sprintf("invalid thinking_level %q", field.value))
	}
	return lvl, nil
}

func validateCreateSessionRequest(req createSessionRequest) error {
	for _, chk := range []struct {
		field       string
		set, isNull bool
	}{
		{"project_id", req.ProjectID.set, req.ProjectID.null},
		{"title", req.Title.set, req.Title.null},
		{"active_model", req.ActiveModel.set, req.ActiveModel.null},
		{"metadata", req.Metadata.set, req.Metadata.null},
	} {
		if chk.set && chk.isNull {
			return invalidFieldError(chk.field, fmt.Sprintf("%s must not be null", chk.field))
		}
	}
	if _, err := validateOptionalThinkingLevel(req.ThinkingLevel); err != nil {
		return err
	}
	if err := validateOptionalID(req.ProjectID.value, "project_id"); err != nil {
		return err
	}
	if req.Metadata.set {
		if err := validateMetadataObject(req.Metadata.value); err != nil {
			return err
		}
		if err := rejectReservedSessionMetadataKeys(req.Metadata.value); err != nil {
			return err
		}
	}
	if req.ActiveModel.value != "" {
		return validateModelRefSyntax(req.ActiveModel.value)
	}
	return nil
}

func parseListSessionsFilter(r *http.Request) (store.ListSessionsFilter, error) {
	raw := r.URL.RawQuery
	if raw == "" || (!strings.Contains(raw, "project_id") && !strings.Contains(raw, "include_archived")) {
		return store.ListSessionsFilter{}, nil
	}
	q, err := url.ParseQuery(raw)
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
	if !req.ProjectID.set && !req.Title.set && !req.ActiveModel.set && !req.ThinkingLevel.set && !req.Archived.set && !req.Metadata.set {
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
	if _, err := validateOptionalThinkingLevel(req.ThinkingLevel); err != nil {
		return err
	}
	if req.Metadata.set {
		if err := validateMetadataObject(req.Metadata.value); err != nil {
			return err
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
	if req.ThinkingLevel.set {
		next.ThinkingLevel = model.ThinkingLevel(req.ThinkingLevel.value)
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
		merged, err := mergeProtectedSessionMetadata(cur.Metadata, req.Metadata.value)
		if err != nil {
			return store.Session{}, err
		}
		next.Metadata = merged
	}
	return next, nil
}

func buildForkRequest(rt *core.Runtime, sessionID string, req forkSessionRequest) (core.ForkRequest, error) {
	for _, chk := range []struct {
		field       string
		set, isNull bool
	}{
		{"run_id", req.RunID.set, req.RunID.null},
		{"title", req.Title.set, req.Title.null},
		{"active_model", req.ActiveModel.set, req.ActiveModel.null},
	} {
		if chk.set && chk.isNull {
			return core.ForkRequest{}, invalidFieldError(chk.field, fmt.Sprintf("%s must not be null", chk.field))
		}
	}
	thinkingLevel, err := validateOptionalThinkingLevel(req.ThinkingLevel)
	if err != nil {
		return core.ForkRequest{}, err
	}
	runID := req.RunID.value
	if err := validateOptionalID(runID, "run_id"); err != nil {
		return core.ForkRequest{}, err
	}
	switch {
	case req.UpToSeq != nil && runID != "":
		return core.ForkRequest{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "specify either up_to_seq or run_id, not both", nil)
	case runID == "" && req.StepNo != nil:
		return core.ForkRequest{}, invalidFieldError("step_no", "step_no requires run_id")
	case runID != "" && req.StepNo == nil:
		return core.ForkRequest{}, invalidFieldError("step_no", "step_no is required when run_id is specified")
	case runID == "" && req.UpToSeq == nil:
		return core.ForkRequest{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "either up_to_seq or (run_id, step_no) is required", nil)
	case req.UpToSeq != nil && *req.UpToSeq < 0:
		return core.ForkRequest{}, invalidFieldError("up_to_seq", "up_to_seq must be >= 0")
	case req.StepNo != nil && *req.StepNo < 0:
		return core.ForkRequest{}, invalidFieldError("step_no", "step_no must be >= 0")
	}

	var activeModel string
	if req.ActiveModel.value != "" {
		var err error
		activeModel, err = resolveExplicitModelRef(rt, req.ActiveModel.value)
		if err != nil {
			return core.ForkRequest{}, err
		}
	}
	out := core.ForkRequest{
		SourceSessionID: sessionID, RunID: runID, Title: req.Title.value, ActiveModel: activeModel,
	}
	if req.ThinkingLevel.set {
		out.ThinkingLevel = &thinkingLevel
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
	def := strings.TrimSpace(rt.DefaultModel())
	if def == "" {
		return "", nil
	}
	if spec, err := rt.Models().Resolve(def); err == nil {
		return model.FormatModelRef(spec.Provider, spec.Model), nil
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
	spec, err := rt.Models().Resolve(ref)
	if err != nil {
		return "", err
	}
	return model.FormatModelRef(spec.Provider, spec.Model), nil
}

func (s *Server) publishSessionEvent(action string, sess store.Session) {
	bus := s.runtime.Events()
	if bus == nil {
		return
	}
	payload := sessionEventData{
		Action:          action,
		SessionID:       sess.ID,
		ProjectID:       sess.ProjectID,
		ParentSessionID: sess.ParentSessionID,
		ForkedUpToSeq:   sess.ForkedUpToSeq,
		Title:           sess.Title,
		ActiveModel:     sess.ActiveModel,
		ThinkingLevel:   sess.ThinkingLevel,
		Paused:          sess.Paused,
		ArchivedAt:      utcTimePtr(sess.ArchivedAt),
		Version:         sess.Version,
		UpdatedAt:       sess.UpdatedAt.UTC(),
	}
	if raw, err := json.Marshal(payload); err == nil {
		_, _ = bus.Publish(core.Event{Type: core.EventSessionUpdated, SessionID: sess.ID, Data: raw})
	}
}

func (s *Server) publishSessionDeletedEvent(sessionID string) {
	bus := s.runtime.Events()
	if bus == nil {
		return
	}
	if raw, err := json.Marshal(sessionDeletedEventData{Action: "deleted", SessionID: sessionID}); err == nil {
		_, _ = bus.Publish(core.Event{Type: core.EventSessionUpdated, SessionID: sessionID, Data: raw})
	}
}

func toSessionResponse(sess store.Session) sessionResponse {
	return sessionResponse{
		ID:              sess.ID,
		ProjectID:       sess.ProjectID,
		ParentSessionID: sess.ParentSessionID,
		ForkedUpToSeq:   sess.ForkedUpToSeq,
		Title:           sess.Title,
		ActiveModel:     sess.ActiveModel,
		ThinkingLevel:   sess.ThinkingLevel,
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
