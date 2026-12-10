package store

import (
	"encoding/json"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
)

// RunStatus identifies the lifecycle state of a Run in the 5-state machine.
type RunStatus string

// Supported 5-state RunStatus lifecycle values.
const (
	RunStatusQueued    RunStatus = "queued"
	RunStatusRunning   RunStatus = "running"
	RunStatusCompleted RunStatus = "completed"
	RunStatusAborted   RunStatus = "aborted"
	RunStatusFailed    RunStatus = "failed"
)

// IsValid reports whether s is a supported 5-state RunStatus.
func (s RunStatus) IsValid() bool {
	switch s {
	case RunStatusQueued, RunStatusRunning, RunStatusCompleted, RunStatusAborted, RunStatusFailed:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether s is a terminal RunStatus.
func (s RunStatus) IsTerminal() bool {
	return s == RunStatusCompleted || s == RunStatusAborted || s == RunStatusFailed
}

// ActionState identifies the execution state of a persisted tool Action.
type ActionState string

// Supported 5-state ActionState execution values.
const (
	ActionStatePending  ActionState = "pending"
	ActionStateRunning  ActionState = "running"
	ActionStateAccepted ActionState = "ACCEPTED"
	ActionStateBlocked  ActionState = "BLOCKED"
	ActionStateUnknown  ActionState = "UNKNOWN"
)

// IsValid reports whether s is a supported 5-state ActionState.
func (s ActionState) IsValid() bool {
	switch s {
	case ActionStatePending, ActionStateRunning, ActionStateAccepted, ActionStateBlocked, ActionStateUnknown:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether s is a final non-executable ActionState (ACCEPTED or BLOCKED).
func (s ActionState) IsTerminal() bool {
	return s == ActionStateAccepted || s == ActionStateBlocked
}

// Project represents a cross-device stable project identity.
type Project struct {
	ID, Name, RepoRef string
	Metadata          json.RawMessage
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// Session represents a conversation thread with optimistic concurrency versioning.
type Session struct {
	ID, ProjectID, ParentSessionID string
	ForkedUpToSeq                  int64
	Title, ActiveModel             string
	Paused                         bool
	ArchivedAt                     *time.Time
	Version                        int64
	Metadata                       json.RawMessage
	CreatedAt, UpdatedAt           time.Time
}

// ListSessionsFilter filters sessions returned by ListSessions.
type ListSessionsFilter struct {
	ProjectID       string
	IncludeArchived bool
}

// ForkSessionParams specifies how to fork a Session up to an inclusive message boundary.
type ForkSessionParams struct {
	SourceSessionID, NewSessionID, RunID string
	StepNo                               int
	UpToSeq                              int64
	Title, ActiveModel                   string
}

// Run represents a single execution run within a Session under a monotonic lease epoch.
type Run struct {
	ID, SessionID, ParentRunID, ToolProfile string
	Status                                  RunStatus
	CurrentStep                             int
	Epoch                                   int64
	StopReason                              model.StopReason
	ErrorMessage                            string
	UsageTotal                              model.UsageSummary
	Metadata                                json.RawMessage
	StartedAt                               *time.Time
	CreatedAt, UpdatedAt                    time.Time
	FinishedAt                              *time.Time
}

// TransitionRunParams configures an epoch-fenced RunStatus transition.
type TransitionRunParams struct {
	RunID         string
	ExpectedEpoch int64
	ToStatus      RunStatus
	StopReason    model.StopReason
	ErrorMessage  string
	CurrentStep   *int
	UsageTotal    *model.UsageSummary
}

// StoredMessage is an immutable persisted message row with linear session sequence ordering.
type StoredMessage struct {
	ID, SessionID string
	Seq           int64
	RunID         string
	StepNo        int
	Role          model.Role
	Content       []model.ContentBlock
	Provider      string
	WireAPI       model.WireAPI
	Model         string
	ThinkingLevel model.ThinkingLevel
	StopReason    model.StopReason
	ErrorMessage  string
	Usage         *model.Usage
	Cost          model.Cost
	Metadata      json.RawMessage
	CreatedAt     time.Time
}

// ToModelMessage returns a deep-copied Canonical IR model.Message derived from m.
func (m StoredMessage) ToModelMessage() model.Message {
	return model.Message{
		Role: m.Role, Content: m.Content, Provider: m.Provider, WireAPI: m.WireAPI,
		Model: m.Model, ThinkingLevel: m.ThinkingLevel, StopReason: m.StopReason,
		ErrorMessage: m.ErrorMessage, Usage: m.Usage,
	}.Clone()
}

// Action is a persisted tool execution record with an immutable invocation snapshot and mutable state.
type Action struct {
	ID, RunID, SessionID, MessageID string
	StepNo, ActionIndex             int
	ToolUseID, ToolName             string
	ResolvedTarget                  string
	ArgsJSON                        json.RawMessage
	SideEffect                      bool
	State                           ActionState
	ResultSummary, ErrorMessage     string
	BlobPath, EditDiffRef           string
	StartedAt, FinishedAt           *time.Time
	CreatedAt, UpdatedAt            time.Time
}

// CommitStepActionsParams atomically persists an assistant message and its step actions as pending.
type CommitStepActionsParams struct {
	RunID         string
	ExpectedEpoch int64
	StepNo        int
	Message       StoredMessage
	Actions       []Action
	UsageTotal    *model.UsageSummary
}

// TransitionActionParams updates an Action's state while preserving its immutable execution snapshot.
type TransitionActionParams struct {
	ActionID                    string
	ExpectedEpoch               int64
	ToState                     ActionState
	ResultSummary, ErrorMessage string
	BlobPath, EditDiffRef       string
}

// InboxEvent represents a persisted event_inbox record keyed by IdempotencyKey.
type InboxEvent struct {
	ID, IdempotencyKey, SessionID, Type string
	Payload                             json.RawMessage
	RunID                               string
	ClaimedAt                           *time.Time
	CreatedAt                           time.Time
}

// ClaimedSessionRun pairs a newly created running Run with the inbox event it claimed.
type ClaimedSessionRun struct {
	Run   Run
	Event InboxEvent
}
