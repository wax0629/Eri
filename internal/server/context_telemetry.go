package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	ctxmod "github.com/wax0629/eri/pkg/modules/context"
	"github.com/wax0629/eri/pkg/modules/workspace"
	"github.com/wax0629/eri/pkg/tools"
)

type compactSessionRequest struct {
	Instructions patchField[string] `json:"instructions"`
}

type compactSessionResponse struct {
	Compacted    bool                     `json:"compacted"`
	Reason       string                   `json:"reason,omitempty"`
	Compaction   *ctxmod.CompactionRecord `json:"compaction,omitempty"`
	BeforeTokens int64                    `json:"before_tokens,omitempty"`
	AfterTokens  int64                    `json:"after_tokens,omitempty"`
	Usage        *model.Usage             `json:"usage,omitempty"`
	Cost         *model.Cost              `json:"cost,omitempty"`
}

type handoffSessionRequest struct {
	Title         patchField[string] `json:"title"`
	ActiveModel   patchField[string] `json:"active_model"`
	ThinkingLevel patchField[string] `json:"thinking_level"`
	Instructions  patchField[string] `json:"instructions"`
}

type handoffSessionResponse struct {
	Session        sessionResponse `json:"session"`
	HandoffSummary string          `json:"handoff_summary"`
	Usage          *model.Usage    `json:"usage"`
	Cost           *model.Cost     `json:"cost"`
}

type telemetrySettingsPayload struct {
	DetailCaptureEnabled bool `json:"detail_capture_enabled"`
}

type patchTelemetrySettingsRequest struct {
	DetailCaptureEnabled patchField[bool] `json:"detail_capture_enabled"`
}

func (s *Server) registerContextRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/sessions/{session_id}/compact", s.handleCompactSession)
	mux.HandleFunc("POST /api/sessions/{session_id}/handoff", s.handleHandoffSession)
}

func (s *Server) registerTelemetryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/telemetry/settings", s.handleGetTelemetrySettings)
	mux.HandleFunc("PATCH /api/telemetry/settings", s.handlePatchTelemetrySettings)
}

func (s *Server) handleCompactSession(w http.ResponseWriter, r *http.Request) {
	resp, err := s.compactSession(w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) compactSession(w http.ResponseWriter, r *http.Request) (compactSessionResponse, error) {
	sessionID, err := pathSessionID(r)
	if err != nil {
		return compactSessionResponse{}, err
	}
	var req compactSessionRequest
	if err := decodeJSONObjectBody(w, r, &req, true); err != nil {
		return compactSessionResponse{}, err
	}
	if req.Instructions.set && req.Instructions.null {
		return compactSessionResponse{}, invalidFieldError("instructions", "instructions must not be null")
	}
	_, sess, err := s.loadIdleSession(r.Context(), sessionID, "compact")
	if err != nil {
		return compactSessionResponse{}, err
	}
	spec, prov, err := s.runtime.ResolveProvider(cmp.Or(strings.TrimSpace(sess.ActiveModel), strings.TrimSpace(s.runtime.DefaultModel())))
	if err != nil {
		return compactSessionResponse{}, err
	}
	var toolDefs []model.ToolDefinition
	if reg := s.runtime.Tools(); reg != nil {
		toolDefs, _ = reg.FilterModelDefinitions(core.ToolProfileFull)
	}
	res, err := s.context.CompactSession(r.Context(), ctxmod.CompactSessionInput{
		SessionID:    sess.ID,
		Instructions: req.Instructions.value,
		Layer1System: s.runtime.SystemPrompt(),
		ModelSpec:    spec,
		Provider:     prov,
		Tools:        toolDefs,
	})
	if err != nil {
		return compactSessionResponse{}, err
	}
	if !res.Compacted && res.Reason == ctxmod.ReasonNothingToCompact && res.Usage == nil && res.Cost == nil {
		return compactSessionResponse{Compacted: false, Reason: res.Reason}, nil
	}
	return compactSessionResponse{
		Compacted:    res.Compacted,
		Reason:       res.Reason,
		Compaction:   res.Compaction,
		BeforeTokens: res.BeforeTokens,
		AfterTokens:  res.AfterTokens,
		Usage:        res.Usage,
		Cost:         normalizeOptionalCost(res.Cost, res.Compacted),
	}, nil
}

func (s *Server) handleHandoffSession(w http.ResponseWriter, r *http.Request) {
	resp, err := s.handoffSession(w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) handoffSession(w http.ResponseWriter, r *http.Request) (handoffSessionResponse, error) {
	sessionID, err := pathSessionID(r)
	if err != nil {
		return handoffSessionResponse{}, err
	}
	var req handoffSessionRequest
	if err := decodeJSONObjectBody(w, r, &req, true); err != nil {
		return handoffSessionResponse{}, err
	}
	overrideModel, overrideThinking, err := validateHandoffRequest(s.runtime, req)
	if err != nil {
		return handoffSessionResponse{}, err
	}
	st, src, err := s.loadIdleSession(r.Context(), sessionID, "handoff")
	if err != nil {
		return handoffSessionResponse{}, err
	}
	dedicatedRoot, err := s.resolveDedicatedRootForHandoff(r.Context(), src.ID)
	if err != nil {
		return handoffSessionResponse{}, err
	}
	title, activeModel, thinkingLevel := cmp.Or(req.Title.value, src.Title), cmp.Or(overrideModel, src.ActiveModel), src.ThinkingLevel
	if req.ThinkingLevel.set {
		thinkingLevel = overrideThinking
	}
	spec, prov, err := s.runtime.ResolveProvider(cmp.Or(strings.TrimSpace(activeModel), strings.TrimSpace(src.ActiveModel), strings.TrimSpace(s.runtime.DefaultModel())))
	if err != nil {
		return handoffSessionResponse{}, err
	}
	res, err := s.context.BuildHandoff(r.Context(), ctxmod.BuildHandoffInput{
		SessionID:    src.ID,
		Instructions: req.Instructions.value,
		ModelSpec:    spec,
		Provider:     prov,
	})
	if err != nil {
		return handoffSessionResponse{}, err
	}
	created, firstMsg, err := s.persistHandoffChild(r.Context(), st, src, dedicatedRoot, title, activeModel, thinkingLevel, res)
	if err != nil {
		return handoffSessionResponse{}, err
	}
	s.publishSessionEvent("created", created)
	s.publishMessageAppendedEvent(firstMsg)
	return handoffSessionResponse{
		Session:        toSessionResponse(created),
		HandoffSummary: res.Summary,
		Usage:          res.Usage,
		Cost:           normalizeOptionalCost(res.Cost, true),
	}, nil
}

func (s *Server) persistHandoffChild(
	ctx context.Context, st *store.Store, src store.Session, dedicatedRoot, title, activeModel string,
	thinkingLevel model.ThinkingLevel, res ctxmod.BuildHandoffResult,
) (store.Session, store.StoredMessage, error) {
	childMeta, err := buildHandoffSessionMetadata(src.Metadata, src.ID, res.SourceUpToSeq)
	if err != nil {
		return store.Session{}, store.StoredMessage{}, err
	}
	created, err := st.CreateSession(ctx, store.Session{
		ProjectID:       src.ProjectID,
		ParentSessionID: src.ID,
		ForkedUpToSeq:   0,
		Title:           title,
		ActiveModel:     activeModel,
		ThinkingLevel:   thinkingLevel,
		Metadata:        childMeta,
	})
	if err != nil {
		return store.Session{}, store.StoredMessage{}, err
	}
	rollback := func(cause error) (store.Session, store.StoredMessage, error) {
		_ = st.DeleteSession(context.WithoutCancel(ctx), created.ID)
		return store.Session{}, store.StoredMessage{}, cause
	}
	if dedicatedRoot != "" {
		if _, err := s.workspace.BindSessionDir(ctx, created.ID, dedicatedRoot); err != nil {
			return rollback(err)
		}
	}
	msgMeta, err := json.Marshal(map[string]any{
		core.MessageMetadataKeySynthetic: true,
		core.MessageMetadataKeySource:    "handoff",
		"parent_session_id":              src.ID,
	})
	if err != nil {
		return rollback(err)
	}
	firstMsg, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: created.ID,
		Role:      model.RoleUser,
		Content:   []model.ContentBlock{{Type: model.BlockTypeText, Text: res.Summary}},
		Metadata:  msgMeta,
	})
	if err != nil {
		return rollback(err)
	}
	return created, firstMsg, nil
}

func (s *Server) handleGetTelemetrySettings(w http.ResponseWriter, r *http.Request) {
	enabled, err := s.telemetry.DetailCaptureEnabled(r.Context())
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, telemetrySettingsPayload{DetailCaptureEnabled: enabled})
}

func (s *Server) handlePatchTelemetrySettings(w http.ResponseWriter, r *http.Request) {
	req, err := decodeJSONObject[patchTelemetrySettingsRequest](w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if !req.DetailCaptureEnabled.set || req.DetailCaptureEnabled.null {
		writeAPIError(w, invalidFieldError("detail_capture_enabled", "detail_capture_enabled is required and must be a boolean"))
		return
	}
	if err := s.telemetry.SetDetailCaptureEnabled(r.Context(), req.DetailCaptureEnabled.value); err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, telemetrySettingsPayload{DetailCaptureEnabled: req.DetailCaptureEnabled.value})
}

func (s *Server) loadIdleSession(ctx context.Context, sessionID, action string) (*store.Store, store.Session, error) {
	st, err := s.sessionStore()
	if err != nil {
		return nil, store.Session{}, err
	}
	sess, err := st.GetSession(ctx, sessionID)
	if err != nil {
		return nil, store.Session{}, err
	}
	activeRuns, err := st.ListActiveRunsBySession(ctx, sessionID)
	if err != nil {
		return nil, store.Session{}, err
	}
	if len(activeRuns) > 0 {
		return nil, store.Session{}, newAPIError(http.StatusConflict, ErrCodeConflict, fmt.Sprintf("cannot %s session while a run is active", action), nil)
	}
	return st, sess, nil
}

func (s *Server) resolveDedicatedRootForHandoff(ctx context.Context, sessionID string) (string, error) {
	if s.workspace == nil {
		return "", nil
	}
	binding, err := s.workspace.GetSessionBinding(ctx, sessionID)
	if errors.Is(err, workspace.ErrBindingNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if _, err := s.workspace.ResolveSessionWorkspace(ctx, sessionID); err != nil {
		return "", err
	}
	return binding.RootPath, nil
}

func validateHandoffRequest(rt *core.Runtime, req handoffSessionRequest) (string, model.ThinkingLevel, error) {
	for _, chk := range []struct {
		field       string
		set, isNull bool
	}{
		{"title", req.Title.set, req.Title.null},
		{"active_model", req.ActiveModel.set, req.ActiveModel.null},
		{"instructions", req.Instructions.set, req.Instructions.null},
	} {
		if chk.set && chk.isNull {
			return "", "", invalidFieldError(chk.field, fmt.Sprintf("%s must not be null", chk.field))
		}
	}
	thinkingLevel, err := validateOptionalThinkingLevel(req.ThinkingLevel)
	if err != nil || req.ActiveModel.value == "" {
		return "", thinkingLevel, err
	}
	activeModel, err := resolveExplicitModelRef(rt, req.ActiveModel.value)
	return activeModel, thinkingLevel, err
}

func buildHandoffSessionMetadata(srcMeta json.RawMessage, parentSessionID string, sourceUpToSeq int64) (json.RawMessage, error) {
	obj := make(map[string]any)
	if trimmed := bytes.TrimSpace(srcMeta); len(trimmed) > 0 && trimmed[0] == '{' {
		_ = json.Unmarshal(trimmed, &obj)
	}
	delete(obj, tools.SessionMetadataKeyHandoffParentSessionID)
	delete(obj, tools.SessionMetadataKeyHandoffUpToSeq)
	if sourceUpToSeq > 0 {
		obj[tools.SessionMetadataKeyHandoffParentSessionID] = parentSessionID
		obj[tools.SessionMetadataKeyHandoffUpToSeq] = sourceUpToSeq
	}
	return json.Marshal(obj)
}

func normalizeOptionalCost(c *model.Cost, requireDefault bool) *model.Cost {
	if c == nil {
		if !requireDefault {
			return nil
		}
		return &model.Cost{Status: model.CostStatusUnknown}
	}
	cp := c.Clone()
	if cp.Status == "" {
		cp.Status = model.CostStatusUnknown
		cp.CostUSD = nil
	}
	return &cp
}

func (s *Server) publishMessageAppendedEvent(m store.StoredMessage) {
	bus := s.runtime.Events()
	if bus == nil {
		return
	}
	raw, err := json.Marshal(core.MessageEventData{
		MessageID: m.ID,
		SessionID: m.SessionID,
		Seq:       m.Seq,
		StepNo:    m.StepNo,
		Role:      m.Role,
		Content:   m.Content,
		Usage:     m.Usage.Clone(),
		Cost:      *normalizeOptionalCost(&m.Cost, true),
		Metadata:  fallbackMetadata(m.Metadata),
	})
	if err == nil {
		_, _ = bus.Publish(core.Event{Type: core.EventMessageAppended, SessionID: m.SessionID, Data: raw})
	}
}
