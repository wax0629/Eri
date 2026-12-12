package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

type userInputRequest struct {
	IdempotencyKey patchField[string]               `json:"idempotency_key"`
	Text           patchField[string]               `json:"text"`
	Blocks         patchField[[]model.ContentBlock] `json:"blocks"`
}

type parsedUserInput struct {
	idempotencyKey string
	text           string
	blocks         []model.ContentBlock
}

type sendMessageResponse struct {
	EventID        string                 `json:"event_id"`
	IdempotencyKey string                 `json:"idempotency_key"`
	SessionID      string                 `json:"session_id"`
	Status         store.InboxEventStatus `json:"status"`
	RunID          string                 `json:"run_id"`
	Deduplicated   bool                   `json:"deduplicated"`
}

type steerResponse struct {
	Disposition    core.SteerDisposition  `json:"disposition"`
	EventID        string                 `json:"event_id"`
	IdempotencyKey string                 `json:"idempotency_key"`
	SessionID      string                 `json:"session_id"`
	RunID          string                 `json:"run_id"`
	Duplicate      bool                   `json:"duplicate"`
	EventStatus    store.InboxEventStatus `json:"event_status"`
}

type inboxEventResponse struct {
	EventID        string                 `json:"event_id"`
	IdempotencyKey string                 `json:"idempotency_key"`
	SessionID      string                 `json:"session_id"`
	Type           string                 `json:"type"`
	Status         store.InboxEventStatus `json:"status"`
	RunID          string                 `json:"run_id"`
	CreatedAt      time.Time              `json:"created_at"`
	ClaimedAt      *time.Time             `json:"claimed_at"`
	DiscardedAt    *time.Time             `json:"discarded_at"`
}

type abortSessionResponse struct {
	SessionID string `json:"session_id"`
	Aborted   bool   `json:"aborted"`
}

type abortRunResponse struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
	Aborted   bool   `json:"aborted"`
}

type runResponse struct {
	ID           string             `json:"id"`
	SessionID    string             `json:"session_id"`
	ParentRunID  string             `json:"parent_run_id"`
	ToolProfile  string             `json:"tool_profile"`
	Status       store.RunStatus    `json:"status"`
	CurrentStep  int                `json:"current_step"`
	Epoch        int64              `json:"epoch"`
	StopReason   model.StopReason   `json:"stop_reason"`
	ErrorMessage string             `json:"error_message"`
	UsageTotal   model.UsageSummary `json:"usage_total"`
	Metadata     json.RawMessage    `json:"metadata"`
	StartedAt    *time.Time         `json:"started_at"`
	CreatedAt    time.Time          `json:"created_at"`
	UpdatedAt    time.Time          `json:"updated_at"`
	FinishedAt   *time.Time         `json:"finished_at"`
}

type actionResponse struct {
	ID             string            `json:"id"`
	RunID          string            `json:"run_id"`
	SessionID      string            `json:"session_id"`
	MessageID      string            `json:"message_id"`
	StepNo         int               `json:"step_no"`
	ActionIndex    int               `json:"action_index"`
	ToolUseID      string            `json:"tool_use_id"`
	ToolName       string            `json:"tool_name"`
	ResolvedTarget string            `json:"resolved_target"`
	ArgsJSON       json.RawMessage   `json:"args_json"`
	SideEffect     bool              `json:"side_effect"`
	State          store.ActionState `json:"state"`
	ResultSummary  string            `json:"result_summary"`
	ErrorMessage   string            `json:"error_message"`
	ResultContent  string            `json:"result_content"`
	ResultIsError  bool              `json:"result_is_error"`
	ResultMedia    *model.Media      `json:"result_media"`
	ResultMetadata map[string]string `json:"result_metadata"`
	BlobPath       string            `json:"blob_path"`
	EditDiffRef    string            `json:"edit_diff_ref"`
	StartedAt      *time.Time        `json:"started_at"`
	FinishedAt     *time.Time        `json:"finished_at"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

type runActionsResponse struct {
	RunID   string           `json:"run_id"`
	Actions []actionResponse `json:"actions"`
}

func (s *Server) registerRunRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/sessions/{session_id}/messages", s.handleSendSessionMessage)
	mux.HandleFunc("GET /api/inbox/{event_id}", s.handleGetInboxEvent)
	mux.HandleFunc("POST /api/sessions/{session_id}/pause", s.handlePauseSession)
	mux.HandleFunc("POST /api/sessions/{session_id}/resume", s.handleResumeSession)
	mux.HandleFunc("POST /api/sessions/{session_id}/steer", s.handleSteerSession)
	mux.HandleFunc("POST /api/sessions/{session_id}/abort", s.handleAbortSession)
	mux.HandleFunc("GET /api/sessions/{session_id}/runs", s.handleListSessionRuns)
	mux.HandleFunc("GET /api/runs/{run_id}", s.handleGetRun)
	mux.HandleFunc("POST /api/runs/{run_id}/abort", s.handleAbortRun)
	mux.HandleFunc("GET /api/runs/{run_id}/actions", s.handleListRunActions)
}

func (s *Server) handleSendSessionMessage(w http.ResponseWriter, r *http.Request) {
	sessionID, err := pathIDParam(r, "session_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	input, err := parseUserInputRequest(w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	st, err := s.sessionStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if _, err := st.GetSession(r.Context(), sessionID); err != nil {
		writeAPIError(w, err)
		return
	}
	ev, inserted, err := s.runtime.SendUserMessage(r.Context(), core.SendUserMessageRequest{
		IdempotencyKey: input.idempotencyKey,
		SessionID:      sessionID,
		Text:           input.text,
		Blocks:         input.blocks,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, sendMessageResponse{
		EventID:        ev.ID,
		IdempotencyKey: ev.IdempotencyKey,
		SessionID:      ev.SessionID,
		Status:         ev.Status,
		RunID:          ev.RunID,
		Deduplicated:   !inserted,
	})
}

func (s *Server) handleGetInboxEvent(w http.ResponseWriter, r *http.Request) {
	eventID, err := pathIDParam(r, "event_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	st, err := s.sessionStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	ev, err := st.GetEventByID(r.Context(), eventID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toInboxEventResponse(ev))
}

func (s *Server) handlePauseSession(w http.ResponseWriter, r *http.Request) {
	s.handleSessionPauseTransition(w, r, true)
}

func (s *Server) handleResumeSession(w http.ResponseWriter, r *http.Request) {
	s.handleSessionPauseTransition(w, r, false)
}

func (s *Server) handleSessionPauseTransition(w http.ResponseWriter, r *http.Request, pause bool) {
	sessionID, err := pathIDParam(r, "session_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := decodeEmptyActionBody(w, r); err != nil {
		writeAPIError(w, err)
		return
	}
	if s.runtime.IsClosed() {
		writeAPIError(w, core.ErrRuntimeClosed)
		return
	}
	var sess store.Session
	if pause {
		sess, err = s.runtime.PauseSession(r.Context(), sessionID)
	} else {
		sess, err = s.runtime.ResumeSession(r.Context(), sessionID)
	}
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toSessionResponse(sess))
}

func (s *Server) handleSteerSession(w http.ResponseWriter, r *http.Request) {
	sessionID, err := pathIDParam(r, "session_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	input, err := parseUserInputRequest(w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	st, err := s.sessionStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if _, err := st.GetSession(r.Context(), sessionID); err != nil {
		writeAPIError(w, err)
		return
	}
	res, err := s.runtime.Steer(r.Context(), core.SteerRequest{
		IdempotencyKey: input.idempotencyKey,
		SessionID:      sessionID,
		Text:           input.text,
		Blocks:         input.blocks,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, steerResponse{
		Disposition:    res.Disposition,
		EventID:        res.EventID,
		IdempotencyKey: input.idempotencyKey,
		SessionID:      sessionID,
		RunID:          res.RunID,
		Duplicate:      res.Duplicate,
		EventStatus:    res.EventStatus,
	})
}

func (s *Server) handleAbortSession(w http.ResponseWriter, r *http.Request) {
	sessionID, err := pathIDParam(r, "session_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := decodeEmptyActionBody(w, r); err != nil {
		writeAPIError(w, err)
		return
	}
	st, err := s.sessionStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if _, err := st.GetSession(r.Context(), sessionID); err != nil {
		writeAPIError(w, err)
		return
	}
	aborted, err := s.runtime.AbortSession(r.Context(), sessionID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, abortSessionResponse{
		SessionID: sessionID,
		Aborted:   aborted,
	})
}

func (s *Server) handleAbortRun(w http.ResponseWriter, r *http.Request) {
	runID, err := pathIDParam(r, "run_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := decodeEmptyActionBody(w, r); err != nil {
		writeAPIError(w, err)
		return
	}
	st, err := s.sessionStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	run, err := st.GetRun(r.Context(), runID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	aborted, err := s.runtime.AbortRun(r.Context(), run.ID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, abortRunResponse{
		RunID:     run.ID,
		SessionID: run.SessionID,
		Aborted:   aborted,
	})
}

func (s *Server) handleListSessionRuns(w http.ResponseWriter, r *http.Request) {
	sessionID, err := pathIDParam(r, "session_id")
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
	rawPage, err := st.ListRunsPage(r.Context(), sessionID, store.PageParams{
		Marker: pageParams.Marker,
		Limit:  pageParams.Limit,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	dtos := make([]runResponse, len(rawPage.Items))
	for i := range rawPage.Items {
		dtos[i] = toRunResponse(rawPage.Items[i])
	}
	writeJSON(w, http.StatusOK, PageResponse[runResponse]{
		Items:      dtos,
		NextMarker: rawPage.NextMarker,
		HasMore:    rawPage.HasMore,
	})
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	runID, err := pathIDParam(r, "run_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	st, err := s.sessionStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	run, err := st.GetRun(r.Context(), runID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toRunResponse(run))
}

func (s *Server) handleListRunActions(w http.ResponseWriter, r *http.Request) {
	runID, err := pathIDParam(r, "run_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	st, err := s.sessionStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	run, err := st.GetRun(r.Context(), runID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	actions, err := st.ListActionsByRun(r.Context(), run.ID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	dtos := make([]actionResponse, len(actions))
	for i := range actions {
		dtos[i] = toActionResponse(actions[i])
	}
	writeJSON(w, http.StatusOK, runActionsResponse{
		RunID:   run.ID,
		Actions: dtos,
	})
}

func pathIDParam(r *http.Request, name string) (string, error) {
	val := r.PathValue(name)
	if val == "" || strings.IndexFunc(val, unicode.IsSpace) >= 0 || hasControlRune(val) {
		return "", invalidFieldError(name, fmt.Sprintf("invalid %s path parameter", name))
	}
	return val, nil
}

func decodeEmptyActionBody(w http.ResponseWriter, r *http.Request) error {
	var empty struct{}
	return decodeJSONObjectBody(w, r, &empty, true)
}

func parseUserInputRequest(w http.ResponseWriter, r *http.Request) (parsedUserInput, error) {
	req, err := decodeJSONObject[userInputRequest](w, r)
	if err != nil {
		return parsedUserInput{}, err
	}
	if req.IdempotencyKey.set && req.IdempotencyKey.null {
		return parsedUserInput{}, invalidFieldError("idempotency_key", "idempotency_key must not be null")
	}
	if hasControlRune(req.IdempotencyKey.value) {
		return parsedUserInput{}, invalidFieldError("idempotency_key", "idempotency_key must not contain control characters")
	}
	idemKey := strings.TrimSpace(req.IdempotencyKey.value)
	if req.IdempotencyKey.set && req.IdempotencyKey.value != "" && idemKey == "" {
		return parsedUserInput{}, invalidFieldError("idempotency_key", "idempotency_key must not be whitespace-only")
	}
	if idemKey == "" {
		idemKey = newIdempotencyKey()
	}

	if req.Text.set && req.Text.null {
		return parsedUserInput{}, invalidFieldError("text", "text must not be null")
	}
	if req.Blocks.set && req.Blocks.null {
		return parsedUserInput{}, invalidFieldError("blocks", "blocks must not be null")
	}
	if req.Text.set && req.Blocks.set {
		return parsedUserInput{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "specify either text or blocks, not both", nil)
	}

	switch {
	case req.Blocks.set:
		if len(req.Blocks.value) == 0 {
			return parsedUserInput{}, invalidFieldError("blocks", "blocks must not be empty")
		}
		if err := validateExternalUserBlocks(req.Blocks.value); err != nil {
			return parsedUserInput{}, err
		}
		return parsedUserInput{
			idempotencyKey: idemKey,
			blocks:         req.Blocks.value,
		}, nil
	case req.Text.set:
		if strings.TrimSpace(req.Text.value) == "" {
			return parsedUserInput{}, invalidFieldError("text", "text must not be empty")
		}
		return parsedUserInput{
			idempotencyKey: idemKey,
			text:           req.Text.value,
		}, nil
	default:
		return parsedUserInput{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "either text or blocks is required", nil)
	}
}

func validateExternalUserBlocks(blocks []model.ContentBlock) error {
	for i, blk := range blocks {
		switch blk.Type {
		case model.BlockTypeText:
			if strings.TrimSpace(blk.Text) == "" {
				return invalidFieldError("blocks", fmt.Sprintf("blocks[%d]: text block requires non-empty text", i))
			}
			if hasDisallowedTextBlockFields(blk) {
				return invalidFieldError("blocks", fmt.Sprintf("blocks[%d]: text block contains disallowed fields", i))
			}
		case model.BlockTypeMedia:
			if blk.Media == nil {
				return invalidFieldError("blocks", fmt.Sprintf("blocks[%d]: media block requires media payload", i))
			}
			if hasDisallowedMediaBlockFields(blk) {
				return invalidFieldError("blocks", fmt.Sprintf("blocks[%d]: media block contains disallowed fields", i))
			}
			if strings.TrimSpace(blk.Media.URL) == "" && len(blk.Media.Data) == 0 {
				return invalidFieldError("blocks", fmt.Sprintf("blocks[%d]: media block requires url or data", i))
			}
			if blk.Media.URL != "" && strings.TrimSpace(blk.Media.URL) == "" {
				return invalidFieldError("blocks", fmt.Sprintf("blocks[%d]: media.url must not be whitespace-only", i))
			}
			if blk.Media.MIME != "" && strings.TrimSpace(blk.Media.MIME) == "" {
				return invalidFieldError("blocks", fmt.Sprintf("blocks[%d]: media.mime must not be whitespace-only", i))
			}
		default:
			return invalidFieldError("blocks", fmt.Sprintf("blocks[%d]: block type %q is not allowed; only %q and %q are permitted", i, blk.Type, model.BlockTypeText, model.BlockTypeMedia))
		}
	}
	return nil
}

func hasDisallowedTextBlockFields(blk model.ContentBlock) bool {
	return blk.Media != nil || hasDisallowedCommonInternalFields(blk)
}

func hasDisallowedMediaBlockFields(blk model.ContentBlock) bool {
	return blk.Text != "" || hasDisallowedCommonInternalFields(blk)
}

func hasDisallowedCommonInternalFields(blk model.ContentBlock) bool {
	return blk.Signature != "" ||
		blk.RedactedData != "" ||
		blk.ToolUseID != "" ||
		blk.ToolName != "" ||
		len(bytes.TrimSpace(blk.ToolInput)) > 0 ||
		blk.ThoughtSignature != "" ||
		blk.ToolOutput != "" ||
		blk.IsError
}

func newIdempotencyKey() string {
	return "idem_" + strings.TrimPrefix(store.NewEventID(), store.IDPrefixEvent+"_")
}

func toInboxEventResponse(ev store.InboxEvent) inboxEventResponse {
	return inboxEventResponse{
		EventID:        ev.ID,
		IdempotencyKey: ev.IdempotencyKey,
		SessionID:      ev.SessionID,
		Type:           ev.Type,
		Status:         ev.Status,
		RunID:          ev.RunID,
		CreatedAt:      ev.CreatedAt.UTC(),
		ClaimedAt:      utcTimePtr(ev.ClaimedAt),
		DiscardedAt:    utcTimePtr(ev.DiscardedAt),
	}
}

func toRunResponse(r store.Run) runResponse {
	usage := r.UsageTotal.Clone()
	if usage.Cost.Status == "" {
		usage = model.NewUsageSummary()
	}
	return runResponse{
		ID:           r.ID,
		SessionID:    r.SessionID,
		ParentRunID:  r.ParentRunID,
		ToolProfile:  r.ToolProfile,
		Status:       r.Status,
		CurrentStep:  r.CurrentStep,
		Epoch:        r.Epoch,
		StopReason:   r.StopReason,
		ErrorMessage: r.ErrorMessage,
		UsageTotal:   usage,
		Metadata:     fallbackMetadata(r.Metadata),
		StartedAt:    utcTimePtr(r.StartedAt),
		CreatedAt:    r.CreatedAt.UTC(),
		UpdatedAt:    r.UpdatedAt.UTC(),
		FinishedAt:   utcTimePtr(r.FinishedAt),
	}
}

func toActionResponse(a store.Action) actionResponse {
	meta := make(map[string]string, len(a.ResultMetadata))
	for k, v := range a.ResultMetadata {
		meta[k] = v
	}
	return actionResponse{
		ID:             a.ID,
		RunID:          a.RunID,
		SessionID:      a.SessionID,
		MessageID:      a.MessageID,
		StepNo:         a.StepNo,
		ActionIndex:    a.ActionIndex,
		ToolUseID:      a.ToolUseID,
		ToolName:       a.ToolName,
		ResolvedTarget: a.ResolvedTarget,
		ArgsJSON:       fallbackMetadata(a.ArgsJSON),
		SideEffect:     a.SideEffect,
		State:          a.State,
		ResultSummary:  a.ResultSummary,
		ErrorMessage:   a.ErrorMessage,
		ResultContent:  a.ResultContent,
		ResultIsError:  a.ResultIsError,
		ResultMedia:    a.ResultMedia.Clone(),
		ResultMetadata: meta,
		BlobPath:       a.BlobPath,
		EditDiffRef:    a.EditDiffRef,
		StartedAt:      utcTimePtr(a.StartedAt),
		FinishedAt:     utcTimePtr(a.FinishedAt),
		CreatedAt:      a.CreatedAt.UTC(),
		UpdatedAt:      a.UpdatedAt.UTC(),
	}
}
