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

// InboxEventStatus identifies the processing lifecycle of an event_inbox row.
type InboxEventStatus string

const (
	// InboxEventStatusPending marks an unclaimed event eligible for Worker pickup.
	InboxEventStatusPending InboxEventStatus = "pending"
	// InboxEventStatusClaimed marks an event claimed and associated with a Run.
	InboxEventStatusClaimed InboxEventStatus = "claimed"
	// InboxEventStatusDiscarded marks an unconsumed steer event invalidated when its Run aborted/failed.
	InboxEventStatusDiscarded InboxEventStatus = "discarded"
)

// IsValid reports whether s is a supported InboxEventStatus.
func (s InboxEventStatus) IsValid() bool {
	return s == InboxEventStatusPending || s == InboxEventStatusClaimed || s == InboxEventStatusDiscarded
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
	ThinkingLevel                  model.ThinkingLevel
	Paused                         bool
	ArchivedAt                     *time.Time
	Version                        int64
	Metadata                       json.RawMessage
	CreatedAt, UpdatedAt           time.Time
}

// ListSessionsFilter filters sessions returned by ListSessions and ListSessionsPage.
type ListSessionsFilter struct {
	ProjectID       string
	IncludeArchived bool
}

const (
	// DefaultPageLimit is the default page size when PageParams.Limit is zero.
	DefaultPageLimit = 50
	// MaxPageLimit is the maximum page size accepted by paginated Store queries.
	MaxPageLimit = 200
)

// PageParams configures keyset cursor pagination on Store list queries.
// A zero Limit defaults to DefaultPageLimit; negative values or values above MaxPageLimit fail with ErrInvalidInput.
type PageParams struct {
	Marker string
	Limit  int
}

// PageResult holds a single keyset-paginated slice of items and its continuation cursor.
type PageResult[T any] struct {
	Items      []T
	NextMarker string
	HasMore    bool
}

// ForkSessionParams specifies how to fork a Session up to an inclusive message boundary.
type ForkSessionParams struct {
	SourceSessionID, NewSessionID, RunID string
	StepNo                               int
	UpToSeq                              int64
	Title, ActiveModel                   string
	ThinkingLevel                        *model.ThinkingLevel
}

// ForkSessionEvent describes the source session, newly created child session, and
// inclusive sequence boundary passed to ForkHook callbacks inside ForkSession's write transaction.
type ForkSessionEvent struct {
	SourceSessionID string
	NewSessionID    string
	UpToSeq         int64
	SourceSession   Session
	NewSession      Session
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
	ResultContent                   string
	ResultIsError                   bool
	ResultMedia                     *model.Media
	ResultMetadata                  map[string]string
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

// CommitRunStepParams atomically persists run-scoped messages, step progress, inbox consumption,
// and an optional terminal RunStatus transition under monotonic ExpectedEpoch fencing.
type CommitRunStepParams struct {
	RunID               string
	ExpectedEpoch       int64
	Messages            []StoredMessage
	StepNo              *int
	UsageTotal          *model.UsageSummary
	ConsumeEventIDs     []string
	ToStatus            RunStatus
	StopReason          model.StopReason
	ErrorMessage        string
	DiscardPendingSteer bool
}

// CommitRunStepResult returns the updated Run, appended messages, and discarded pending inbox event details.
type CommitRunStepResult struct {
	Run                    Run
	Messages               []StoredMessage
	DiscardedSteerCount    int64
	DiscardedSteerEventIDs []string
	DiscardedTaskEventIDs  []string
}

// TransitionRunResult returns the updated Run and any pending inbox EventIDs discarded in the same transaction.
type TransitionRunResult struct {
	Run                    Run
	DiscardedSteerEventIDs []string
	DiscardedTaskEventIDs  []string
}

// TransitionActionParams updates an Action's state while preserving its immutable execution snapshot.
type TransitionActionParams struct {
	ActionID                    string
	ExpectedEpoch               int64
	ToState                     ActionState
	ResultSummary, ErrorMessage string
	ResultContent               string
	ResultIsError               bool
	ResultMedia                 *model.Media
	ResultMetadata              map[string]string
	BlobPath, EditDiffRef       string
}

// InboxEvent represents a persisted event_inbox record keyed by IdempotencyKey.
type InboxEvent struct {
	ID, IdempotencyKey, SessionID, Type string
	Payload                             json.RawMessage
	Status                              InboxEventStatus
	RunID                               string
	ClaimedAt                           *time.Time
	DiscardedAt                         *time.Time
	CreatedAt                           time.Time
}

// ClaimedSessionRun pairs a newly created running Run with the inbox event it claimed.
type ClaimedSessionRun struct {
	Run   Run
	Event InboxEvent
}

// ClaimSessionBatchParams configures atomic single-transaction session claim, event coalescing,
// and optional initial message persistence. When SessionID is non-empty, claiming is restricted
// strictly to that session.
type ClaimSessionBatchParams struct {
	SessionID     string
	ToolProfile   string
	CoalesceLimit int
	BuildMessage  func(InboxEvent) (StoredMessage, error)
}

// ClaimedSessionBatch pairs a newly created running Run with all atomically claimed
// inbox events and any initial messages persisted in the same transaction.
type ClaimedSessionBatch struct {
	Run      Run
	Events   []InboxEvent
	Messages []StoredMessage
}
