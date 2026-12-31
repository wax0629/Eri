package core

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

// Store returns the runtime's SQLite store.
func (r *Runtime) Store() *store.Store {
	if r == nil {
		return nil
	}
	return r.store
}

// Attachments returns the runtime's content-addressed AttachmentStore.
func (r *Runtime) Attachments() *AttachmentStore {
	if r == nil {
		return nil
	}
	return r.attachments
}

// Tools returns the runtime's stateless tool registry.
func (r *Runtime) Tools() *Registry {
	if r == nil {
		return nil
	}
	return r.tools
}

// Policies returns the runtime's immutable pre-execution PolicyChain.
func (r *Runtime) Policies() *PolicyChain {
	if r == nil {
		return nil
	}
	return r.policies
}

// Events returns the runtime's global SSE EventBus.
func (r *Runtime) Events() *EventBus {
	if r == nil {
		return nil
	}
	return r.events
}

// Models returns the runtime's ModelRegistry backed by models.json.
func (r *Runtime) Models() *model.ModelRegistry {
	if r == nil {
		return nil
	}
	return r.models
}

// Auth returns the runtime's AuthStore backed by auth.json.
func (r *Runtime) Auth() *model.AuthStore {
	if r == nil {
		return nil
	}
	return r.auth
}

// DefaultModel returns the configured default model reference.
func (r *Runtime) DefaultModel() string {
	if r == nil {
		return ""
	}
	return r.defaultModel
}

// SystemPrompt returns the configured base Layer 1 static system prompt.
func (r *Runtime) SystemPrompt() string {
	if r == nil {
		return ""
	}
	return r.systemPrompt
}

// MaxSteps returns the configured maximum step count per Run.
func (r *Runtime) MaxSteps() int {
	if r == nil {
		return 0
	}
	return r.maxSteps
}

// ForkRequest specifies how to fork an existing session at an inclusive message boundary
// (via explicit UpToSeq or by resolving (RunID, StepNo)) without modifying workspace files or Git state.
type ForkRequest struct {
	SourceSessionID string
	NewSessionID    string
	RunID           string
	StepNo          int
	UpToSeq         int64
	Title           string
	ActiveModel     string
	ThinkingLevel   *model.ThinkingLevel
}

type sessionForkEventData struct {
	Action          string              `json:"action"`
	SessionID       string              `json:"session_id"`
	ParentSessionID string              `json:"parent_session_id,omitempty"`
	ProjectID       string              `json:"project_id,omitempty"`
	ForkedUpToSeq   int64               `json:"forked_up_to_seq"`
	Title           string              `json:"title,omitempty"`
	ActiveModel     string              `json:"active_model,omitempty"`
	ThinkingLevel   model.ThinkingLevel `json:"thinking_level"`
	SourceRunID     string              `json:"source_run_id,omitempty"`
	SourceStepNo    *int                `json:"source_step_no,omitempty"`
}

// ForkSession atomically creates a child session containing immutable history messages with
// seq <= up_to_seq (resolved from (RunID, StepNo) when UpToSeq == 0 and RunID != ""),
// publishes EventSessionUpdated on the EventBus, and never modifies local workspace files or Git state.
func (r *Runtime) ForkSession(ctx context.Context, req ForkRequest) (store.Session, error) {
	if err := r.beginOp(); err != nil {
		return store.Session{}, err
	}
	defer r.opWG.Done()

	if req.UpToSeq < 0 || req.StepNo < 0 {
		return store.Session{}, fmt.Errorf("%w: up_to_seq and step_no must be non-negative", store.ErrInvalidInput)
	}
	if req.UpToSeq != 0 && req.RunID != "" {
		return store.Session{}, fmt.Errorf("%w: specify either up_to_seq or run_id, not both", store.ErrInvalidInput)
	}
	if req.RunID == "" && req.StepNo != 0 {
		return store.Session{}, fmt.Errorf("%w: step_no requires run_id", store.ErrInvalidInput)
	}
	if r.beforeForkStore != nil {
		r.beforeForkStore()
	}

	forked, err := r.store.ForkSession(ctx, store.ForkSessionParams{
		SourceSessionID: req.SourceSessionID,
		NewSessionID:    req.NewSessionID,
		RunID:           req.RunID,
		StepNo:          req.StepNo,
		UpToSeq:         req.UpToSeq,
		Title:           req.Title,
		ActiveModel:     req.ActiveModel,
		ThinkingLevel:   req.ThinkingLevel,
	})
	if err != nil {
		return store.Session{}, err
	}

	payload := sessionForkEventData{
		Action:          "forked",
		SessionID:       forked.ID,
		ParentSessionID: forked.ParentSessionID,
		ProjectID:       forked.ProjectID,
		ForkedUpToSeq:   forked.ForkedUpToSeq,
		Title:           forked.Title,
		ActiveModel:     forked.ActiveModel,
		ThinkingLevel:   forked.ThinkingLevel,
	}
	if req.UpToSeq == 0 && req.RunID != "" {
		stepNo := req.StepNo
		payload.SourceRunID = req.RunID
		payload.SourceStepNo = &stepNo
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return forked, fmt.Errorf("session %s forked, marshal session.updated payload: %w", forked.ID, err)
	}
	if r.events != nil {
		if _, err := r.events.Publish(Event{
			Type:      EventSessionUpdated,
			SessionID: forked.ID,
			Data:      raw,
		}); err != nil {
			return forked, fmt.Errorf("session %s forked, publish session.updated event: %w", forked.ID, err)
		}
	}
	return forked, nil
}
