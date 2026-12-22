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
	IdempotencyKey patchField[string]            `json:"idempotency_key"`
	Text           patchField[string]            `json:"text"`
	Blocks         patchField[[]json.RawMessage] `json:"blocks"`
	ThinkingLevel  patchField[string]            `json:"thinking_level"`
}

type parsedUserInput struct {
	idempotencyKey string
	text           string
	blocks         []model.ContentBlock
	thinkingLevel  model.ThinkingLevel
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

type cancelInboxResponse struct {
	Canceled bool               `json:"canceled"`
	Event    inboxEventResponse `json:"event"`
}

type expediteInboxResponse struct {
	Disposition  core.ExpediteDisposition `json:"disposition"`
	AbortedRunID string                   `json:"aborted_run_id"`
	Event        inboxEventResponse       `json:"event"`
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

type resolveActionRequest struct {
	Decision patchField[string] `json:"decision"`
	Note     patchField[string] `json:"note"`
}

func (s *Server) registerRunRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/sessions/{session_id}/messages", s.handleSendSessionMessage)
	mux.HandleFunc("GET /api/inbox/{event_id}", s.handleGetInboxEvent)
	mux.HandleFunc("POST /api/inbox/{event_id}/cancel", s.handleCancelInboxEvent)
	mux.HandleFunc("POST /api/inbox/{event_id}/expedite", s.handleExpediteInboxEvent)
	mux.HandleFunc("POST /api/sessions/{session_id}/pause", s.handlePauseSession)
	mux.HandleFunc("POST /api/sessions/{session_id}/resume", s.handleResumeSession)
	mux.HandleFunc("POST /api/sessions/{session_id}/steer", s.handleSteerSession)
	mux.HandleFunc("POST /api/sessions/{session_id}/abort", s.handleAbortSession)
	mux.HandleFunc("GET /api/sessions/{session_id}/runs", s.handleListSessionRuns)
	mux.HandleFunc("GET /api/runs/{run_id}", s.handleGetRun)
	mux.HandleFunc("POST /api/runs/{run_id}/abort", s.handleAbortRun)
	mux.HandleFunc("GET /api/runs/{run_id}/actions", s.handleListRunActions)
	mux.HandleFunc("POST /api/actions/{action_id}/resolve", s.handleResolveAction)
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
	unlock, ok := s.tryBeginSessionRunOp(sessionID)
	if !ok {
		writeAPIError(w, sessionMaintenanceConflictError("send message to"))
		return
	}
	defer unlock()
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
		ThinkingLevel:  input.thinkingLevel,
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

func inboxActionID(w http.ResponseWriter, r *http.Request) (string, error) {
	id, err := pathIDParam(r, "event_id")
	if err != nil {
		return "", err
	}
	_, err = decodeJSONObject[struct{}](w, r)
	return id, err
}

func (s *Server) handleCancelInboxEvent(w http.ResponseWriter, r *http.Request) {
	id, err := inboxActionID(w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	ev, canceled, err := s.runtime.CancelInboxEvent(r.Context(), id)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cancelInboxResponse{
		Canceled: canceled, Event: toInboxEventResponse(ev),
	})
}

func (s *Server) handleExpediteInboxEvent(w http.ResponseWriter, r *http.Request) {
	id, err := inboxActionID(w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	res, err := s.runtime.ExpediteInboxEvent(r.Context(), id)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, expediteInboxResponse{
		Disposition: res.Disposition, AbortedRunID: res.AbortedRunID, Event: toInboxEventResponse(res.Event),
	})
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
	if !pause {
		unlock, ok := s.tryBeginSessionRunOp(sessionID)
		if !ok {
			writeAPIError(w, sessionMaintenanceConflictError("resume"))
			return
		}
		defer unlock()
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
	unlock, ok := s.tryBeginSessionRunOp(sessionID)
	if !ok {
		writeAPIError(w, sessionMaintenanceConflictError("steer"))
		return
	}
	defer unlock()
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
		ThinkingLevel:  input.thinkingLevel,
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

func (s *Server) handleResolveAction(w http.ResponseWriter, r *http.Request) {
	actionID, err := pathIDParam(r, "action_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	req, err := decodeJSONObject[resolveActionRequest](w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if !req.Decision.set || req.Decision.null {
		writeAPIError(w, invalidFieldError("decision", "decision is required and must be \"accepted\" or \"discarded\""))
		return
	}
	decision := core.UnknownActionDecision(req.Decision.value)
	if !decision.IsValid() {
		writeAPIError(w, invalidFieldError("decision", "decision must be \"accepted\" or \"discarded\""))
		return
	}
	if req.Note.set && req.Note.null {
		writeAPIError(w, invalidFieldError("note", "note must not be null"))
		return
	}
	if strings.ContainsRune(req.Note.value, '\x00') {
		writeAPIError(w, invalidFieldError("note", "note must not contain NUL bytes"))
		return
	}

	updated, err := s.runtime.ResolveUnknownAction(r.Context(), core.ResolveUnknownActionParams{
		ActionID: actionID,
		Decision: decision,
		Note:     req.Note.value,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toActionResponse(updated))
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

	thinkingLevel, err := validateOptionalThinkingLevel(req.ThinkingLevel)
	if err != nil {
		return parsedUserInput{}, err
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
		blocks := make([]model.ContentBlock, len(req.Blocks.value))
		for i, raw := range req.Blocks.value {
			block, err := decodeExternalBlock(raw)
			if err != nil {
				return parsedUserInput{}, invalidFieldError("blocks", fmt.Sprintf("blocks[%d]: %v", i, err))
			}
			blocks[i] = block
		}
		return parsedUserInput{
			idempotencyKey: idemKey,
			blocks:         blocks,
			thinkingLevel:  thinkingLevel,
		}, nil
	case req.Text.set:
		if strings.TrimSpace(req.Text.value) == "" {
			return parsedUserInput{}, invalidFieldError("text", "text must not be empty")
		}
		return parsedUserInput{
			idempotencyKey: idemKey,
			text:           req.Text.value,
			thinkingLevel:  thinkingLevel,
		}, nil
	default:
		return parsedUserInput{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "either text or blocks is required", nil)
	}
}

// Each RawMessage is already one JSON value. Decode only the public input
// fields so additions to the internal IR cannot expand the HTTP contract.
func decodeExternalBlock(raw json.RawMessage) (model.ContentBlock, error) {
	var input struct {
		Type  model.BlockType    `json:"type"`
		Text  patchField[string] `json:"text"`
		Media json.RawMessage    `json:"media"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil {
		return model.ContentBlock{}, err
	}
	switch input.Type {
	case model.BlockTypeText:
		if strings.TrimSpace(input.Text.value) == "" || input.Media != nil {
			return model.ContentBlock{}, fmt.Errorf("text block requires only non-empty text")
		}
		return model.ContentBlock{Type: input.Type, Text: input.Text.value}, nil
	case model.BlockTypeMedia:
		if input.Text.set || input.Media == nil {
			return model.ContentBlock{}, fmt.Errorf("media block requires only a media payload")
		}
		var media struct {
			URL  patchField[string] `json:"url"`
			MIME patchField[string] `json:"mime"`
			Data []byte             `json:"data"`
		}
		dec = json.NewDecoder(bytes.NewReader(input.Media))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&media); err != nil {
			return model.ContentBlock{}, err
		}
		if media.URL.set && strings.TrimSpace(media.URL.value) == "" {
			return model.ContentBlock{}, fmt.Errorf("media.url must not be blank")
		}
		if media.MIME.set && strings.TrimSpace(media.MIME.value) == "" {
			return model.ContentBlock{}, fmt.Errorf("media.mime must not be blank")
		}
		if !media.URL.set && len(media.Data) == 0 {
			return model.ContentBlock{}, fmt.Errorf("media block requires url or data")
		}
		return model.ContentBlock{Type: input.Type, Media: &model.Media{
			URL: media.URL.value, MIME: media.MIME.value, Data: media.Data,
		}}, nil
	default:
		return model.ContentBlock{}, fmt.Errorf("unsupported block type %q", input.Type)
	}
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
	if usage == (model.UsageSummary{}) {
		usage = model.NewUsageSummary()
	} else if usage.Cost.Status == "" {
		usage.Cost = model.Cost{Status: model.CostStatusUnknown}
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
