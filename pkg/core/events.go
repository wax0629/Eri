package core

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
)

// EventType identifies the category of an event emitted through EventBus.
type EventType string

const (
	// EventSessionUpdated indicates a session metadata or lifecycle change (e.g. pause/resume/fork).
	EventSessionUpdated EventType = "session.updated"
	// EventInboxUpdated indicates an event_inbox enqueue or claim state transition.
	EventInboxUpdated EventType = "inbox.updated"
	// EventRunStarted indicates a Run was claimed and started executing.
	EventRunStarted EventType = "run.started"
	// EventRunStepStarted indicates a new inference/tool step began inside a Run.
	EventRunStepStarted EventType = "run.step.started"
	// EventStreamEvent carries an incremental model.StreamEvent chunk during inference.
	EventStreamEvent EventType = "run.stream"
	// EventMessageAppended indicates a message was persisted to the session history.
	EventMessageAppended EventType = "message.appended"
	// EventActionUpdated indicates a tool action state transition (pending/running/ACCEPTED/BLOCKED/UNKNOWN).
	EventActionUpdated EventType = "action.updated"
	// EventRunFinished indicates a Run reached a terminal state (completed/aborted/failed).
	EventRunFinished EventType = "run.finished"
	// EventResyncRequired is an out-of-band control frame instructing SSE clients to re-fetch a full snapshot.
	EventResyncRequired EventType = "resync_required"
)

// IsValid reports whether t is a supported EventType.
func (t EventType) IsValid() bool {
	switch t {
	case EventSessionUpdated,
		EventInboxUpdated,
		EventRunStarted,
		EventRunStepStarted,
		EventStreamEvent,
		EventMessageAppended,
		EventActionUpdated,
		EventRunFinished,
		EventResyncRequired:
		return true
	default:
		return false
	}
}

// ResyncReason classifies why an SSE subscription could not continue monotonically and requires a snapshot resync.
type ResyncReason string

const (
	// ResyncReasonCursorEvicted indicates after_seq + 1 is older than the oldest event retained in the ring buffer.
	ResyncReasonCursorEvicted ResyncReason = "cursor_evicted"
	// ResyncReasonFutureCursor indicates after_seq exceeds the current server latest_seq (e.g. after server restart).
	ResyncReasonFutureCursor ResyncReason = "server_restarted"
	// ResyncReasonSlowConsumer indicates the subscriber's bounded delivery queue overflowed.
	ResyncReasonSlowConsumer ResyncReason = "slow_consumer"
)

// IsValid reports whether r is a supported ResyncReason.
func (r ResyncReason) IsValid() bool {
	switch r {
	case ResyncReasonCursorEvicted, ResyncReasonFutureCursor, ResyncReasonSlowConsumer:
		return true
	default:
		return false
	}
}

// EventCursor pairs an EventBus startup InstanceID with a monotonic global event sequence.
// Its canonical wire representation for SSE `id:` / `Last-Event-ID` is "<instance_id>:<seq>".
type EventCursor struct {
	InstanceID string `json:"instance_id"`
	Seq        uint64 `json:"seq"`
}

// String formats c as "<instance_id>:<seq>" (or decimal seq when InstanceID is empty).
func (c EventCursor) String() string {
	if c.InstanceID == "" {
		return strconv.FormatUint(c.Seq, 10)
	}
	return c.InstanceID + ":" + strconv.FormatUint(c.Seq, 10)
}

// ParseEventCursor strictly parses a composite "<instance_id>:<seq>" SSE event cursor.
func ParseEventCursor(raw string) (EventCursor, error) {
	inst, seqStr, ok := strings.Cut(raw, ":")
	if !ok || inst == "" || seqStr == "" || strings.ContainsAny(inst, " \t\r\n:") || strings.Contains(seqStr, ":") {
		return EventCursor{}, fmt.Errorf("%w: invalid event cursor %q", ErrInvalidEventPayload, raw)
	}
	seq, err := strconv.ParseUint(seqStr, 10, 64)
	if err != nil {
		return EventCursor{}, fmt.Errorf("%w: invalid cursor sequence in %q", ErrInvalidEventPayload, raw)
	}
	return EventCursor{InstanceID: inst, Seq: seq}, nil
}

// ResyncPayload describes the sequence and instance watermarks attached to an EventResyncRequired control frame.
type ResyncPayload struct {
	Reason             ResyncReason `json:"reason"`
	RequestedAfterSeq  uint64       `json:"requested_after_seq"`
	LatestSeq          uint64       `json:"latest_seq"`
	OldestBufferedSeq  uint64       `json:"oldest_buffered_seq"`
	ExpectedInstanceID string       `json:"expected_instance_id,omitempty"`
	CurrentInstanceID  string       `json:"current_instance_id,omitempty"`
}

// Clone returns a deep copy of p, or nil if p is nil.
func (p *ResyncPayload) Clone() *ResyncPayload {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

// Event is the canonical envelope broadcast over the global single-connection SSE EventBus.
//
// Seq is strictly monotonically assigned starting at 1 by EventBus.Publish. Out-of-band
// EventResyncRequired control frames carry Seq == 0 (with server watermarks stored in Resync)
// so they never pollute the global monotonic event sequence.
//
// StepNo is 1-based for step-scoped run events; 0 denotes non-step events (such as
// session.updated, inbox.updated, or resync_required) and is omitted in JSON.
type Event struct {
	InstanceID string             `json:"instance_id,omitempty"`
	Seq        uint64             `json:"seq"`
	Type       EventType          `json:"type"`
	Timestamp  time.Time          `json:"timestamp"`
	SessionID  string             `json:"session_id,omitempty"`
	RunID      string             `json:"run_id,omitempty"`
	StepNo     int                `json:"step_no,omitempty"`
	Stream     *model.StreamEvent `json:"stream,omitempty"`
	Resync     *ResyncPayload     `json:"resync,omitempty"`
	Data       json.RawMessage    `json:"data,omitempty"`
}

// Clone returns a deep copy of e with independent serializable payload buffers
// (Stream.ToolInput, Stream.Usage, Resync, and Data).
//
// In-process Stream.Err (excluded from JSON via json:"-") is an opaque Go error
// interface value copied shallowly for read-only diagnostic inspection; callers
// must not mutate it.
func (e Event) Clone() Event {
	cp := e
	if e.Stream != nil {
		streamCopy := e.Stream.Clone()
		cp.Stream = &streamCopy
	}
	cp.Resync = e.Resync.Clone()
	if e.Data != nil {
		cp.Data = make(json.RawMessage, len(e.Data))
		copy(cp.Data, e.Data)
	}
	return cp
}
