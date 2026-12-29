package core

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
)

var (
	// ErrInvalidStreamInput indicates ConsumeProviderStream received a nil Provider or Request.
	ErrInvalidStreamInput = errors.New("invalid stream step input")
	// ErrStreamClosedBeforeDone indicates the provider closed its stream channel before emitting a terminal event.
	ErrStreamClosedBeforeDone = errors.New("stream closed before done event")
	// ErrStreamError indicates a provider stream failed without supplying a Go error value.
	ErrStreamError = errors.New("provider stream error")
)

// StreamStepInput configures a single streaming inference step consumed by ConsumeProviderStream.
type StreamStepInput struct {
	Provider         model.Provider
	Request          *model.GenerateRequest
	Events           *EventBus
	SessionID, RunID string
	StepNo           int
	// Clock optionally overrides the time source used to measure TTFTMs (defaults to time.Now).
	Clock func() time.Time
}

// StreamStepResult holds the aggregated assistant message, 5-bucket Cost, frozen UsageRecord,
// optional time-to-first-token latency in milliseconds, and terminal error chain produced by one step.
type StreamStepResult struct {
	Message     model.Message
	Cost        model.Cost
	UsageRecord model.UsageRecord
	TTFTMs      *int64
	Err         error
}

type toolAccState struct {
	blockIdx        int
	argsBuf         strings.Builder
	finalSet, ended bool
}

// StreamAccumulator incrementally aggregates one Provider.Stream turn into an ordered Canonical IR
// assistant Message and frozen 5-bucket UsageRecord/Cost snapshot.
type StreamAccumulator struct {
	spec          model.ModelSpec
	thinkingLevel model.ThinkingLevel
	purpose       model.UsagePurpose
	blocks        []model.ContentBlock
	activeIdx     int
	activeBuf     strings.Builder
	toolStates    []*toolAccState
	toolByID      map[string]*toolAccState
	activeTool    *toolAccState
	latestUsage   *model.Usage
	terminated    bool
	stopReason    model.StopReason
	errMsg        string
	err           error
}

// NewStreamAccumulator initializes a StreamAccumulator from req's provenance, thinking level,
// and usage purpose (defaulting to model.UsagePurposeMain).
func NewStreamAccumulator(req *model.GenerateRequest) *StreamAccumulator {
	acc := &StreamAccumulator{purpose: model.UsagePurposeMain, activeIdx: -1, toolByID: make(map[string]*toolAccState)}
	if req != nil {
		acc.spec, acc.thinkingLevel = req.Model.Clone(), req.ThinkingLevel
		if p := model.UsagePurpose(req.Metadata[model.MetadataKeyPurpose]); p.IsValid() {
			acc.purpose = p
		}
	}
	return acc
}

// ConsumeProviderStream runs one Provider.Stream turn, broadcasts every StreamEvent to in.Events
// in real time, aggregates ordered Canonical IR blocks and 5-bucket Usage/Cost, and converges
// runtime failures, cancellation, or premature closure into StreamStepResult.
// After a terminal event it drains until the provider closes its channel (so wrappers such as
// RecordingProvider finish flushing) or ctx is done; callers needing a bounded tail wait should
// pass a ctx with a deadline. Only nil Provider or nil Request returns a non-nil error.
func ConsumeProviderStream(ctx context.Context, in StreamStepInput) (StreamStepResult, error) {
	if isNilValue(in.Provider) || in.Request == nil {
		return StreamStepResult{}, fmt.Errorf("%w: provider and request are required", ErrInvalidStreamInput)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	acc := NewStreamAccumulator(in.Request)
	var ttftMs *int64
	finalize := func() StreamStepResult {
		res := acc.Finalize()
		if ttftMs != nil {
			v := *ttftMs
			res.TTFTMs = &v
		}
		return res
	}
	fail := func(ctxErr, err error, msg string) (StreamStepResult, error) {
		acc.applyFailure(ctxErr, err, msg)
		return finalize(), nil
	}
	if err := ctx.Err(); err != nil {
		return fail(err, nil, "")
	}
	now := in.Clock
	if now == nil {
		now = time.Now
	}
	startedAt := now()
	ch, err := in.Provider.Stream(ctx, in.Request)
	if err != nil {
		return fail(ctx.Err(), err, "")
	}
	if ch == nil {
		return fail(ctx.Err(), fmt.Errorf("%w: provider returned nil stream channel", ErrStreamError), "")
	}

	busClosed := in.Events == nil
	for {
		if err := ctx.Err(); err != nil {
			return fail(err, nil, "")
		}
		select {
		case <-ctx.Done():
			return fail(ctx.Err(), nil, "")
		case ev, ok := <-ch:
			if !ok {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return fail(ctxErr, nil, "")
				}
				return fail(nil, ErrStreamClosedBeforeDone, "")
			}
			if ttftMs == nil && isFirstTokenDelta(ev) {
				ms := max(int64(0), now().Sub(startedAt).Milliseconds())
				ttftMs = &ms
			}
			if !busClosed {
				busClosed = publishStreamEvent(in, ev)
			}
			acc.apply(ev, ctx.Err())
			if acc.terminated {
				drainClosedOrCanceled(ctx, ch)
				return finalize(), nil
			}
		}
	}
}

// Apply folds a single model.StreamEvent into the accumulator, ignoring events after termination.
func (a *StreamAccumulator) Apply(ev model.StreamEvent) { a.apply(ev, nil) }

func (a *StreamAccumulator) apply(ev model.StreamEvent, ctxErr error) {
	if a.terminated {
		return
	}
	if ev.Usage != nil {
		a.latestUsage = ev.Usage.Clone()
	}
	switch ev.Type {
	case model.StreamEventTextDelta:
		a.appendTextualDelta(model.BlockTypeText, ev.Delta, ev.ThoughtSignature)
	case model.StreamEventThinkingDelta:
		a.appendTextualDelta(model.BlockTypeThinking, ev.Delta, ev.ThoughtSignature)
	case model.StreamEventThinkingSignature:
		a.applyThinkingSignature(ev.Signature, ev.ThoughtSignature)
	case model.StreamEventRedactedThinking:
		if ev.RedactedData != "" {
			a.flushActiveBuf()
			a.blocks = append(a.blocks, model.ContentBlock{Type: model.BlockTypeRedactedThinking, RedactedData: ev.RedactedData})
		}
	case model.StreamEventToolUseStart:
		a.activeTool = a.upsertTool(ev, false, false)
	case model.StreamEventToolUseDelta:
		st := a.upsertTool(ev, false, false)
		st.argsBuf.WriteString(ev.Delta)
		a.activeTool = st
	case model.StreamEventToolUseEnd:
		st := a.upsertTool(ev, true, true)
		if trimmed := bytes.TrimSpace(ev.ToolInput); len(trimmed) > 0 && json.Valid(trimmed) {
			a.blocks[st.blockIdx].ToolInput = json.RawMessage(bytes.Clone(trimmed))
			st.finalSet = true
		}
		st.ended = true
		if a.activeTool == st {
			a.activeTool = nil
			for i := len(a.toolStates) - 1; i >= 0; i-- {
				if !a.toolStates[i].ended {
					a.activeTool = a.toolStates[i]
					break
				}
			}
		}
	case model.StreamEventUsage:
		// Cumulative usage snapshot already updated above without breaking text/thinking merging.
	case model.StreamEventDone:
		switch ev.StopReason {
		case model.StopReasonStop, model.StopReasonToolUse, model.StopReasonLength:
			a.stopReason, a.terminated = ev.StopReason, true
		case model.StopReasonAborted:
			fallback := cmp.Or(ctxErr, context.Canceled)
			if isAbortError(ev.Err) {
				fallback = ctxErr
			}
			a.applyFailure(fallback, ev.Err, ev.Error)
		case model.StopReasonError:
			a.applyFailure(nil, ev.Err, ev.Error)
		default:
			a.applyFailure(nil, fmt.Errorf("%w: invalid stop_reason %q", ErrStreamError, ev.StopReason), ev.Error)
		}
	case model.StreamEventError:
		a.applyFailure(ctxErr, ev.Err, ev.Error)
	}
}

// Finalize builds an independent StreamStepResult with ordered content blocks, 5-bucket usage,
// tri-state cost accounting (#5 §3.2 #6), and terminal StopReason/Err.
func (a *StreamAccumulator) Finalize() StreamStepResult {
	a.flushActiveBuf()
	blocks := make([]model.ContentBlock, len(a.blocks))
	for i := range a.blocks {
		blocks[i] = a.blocks[i].Clone()
	}
	for _, st := range a.toolStates {
		if !st.finalSet {
			blocks[st.blockIdx].ToolInput = normalizeToolInput([]byte(st.argsBuf.String()))
		}
	}
	stopReason, errMsg, resErr := a.stopReason, a.errMsg, a.err
	if !a.terminated {
		stopReason, resErr, errMsg = model.StopReasonError, ErrStreamClosedBeforeDone, ErrStreamClosedBeforeDone.Error()
	}
	usageRec := model.NewUsageRecord(a.purpose, a.latestUsage, a.spec.Pricing)
	return StreamStepResult{
		Message: model.Message{
			Role: model.RoleAssistant, Content: blocks,
			Provider: a.spec.Provider, WireAPI: a.spec.WireAPI, Model: a.spec.Model,
			ThinkingLevel: a.thinkingLevel, StopReason: stopReason, ErrorMessage: errMsg,
			Usage: a.latestUsage.Clone(),
		},
		Cost: usageRec.Cost.Clone(), UsageRecord: usageRec, Err: resErr,
	}
}

func (a *StreamAccumulator) appendTextualDelta(kind model.BlockType, delta, thoughtSig string) {
	if delta == "" && thoughtSig == "" {
		return
	}
	if a.activeIdx >= 0 {
		if cur := &a.blocks[a.activeIdx]; cur.Type == kind && cur.Signature == "" &&
			(cur.ThoughtSignature == thoughtSig || (cur.ThoughtSignature == "" && delta != "")) {
			a.activeBuf.WriteString(delta)
			cur.ThoughtSignature = cmp.Or(thoughtSig, cur.ThoughtSignature)
			return
		}
	}
	a.flushActiveBuf()
	a.blocks = append(a.blocks, model.ContentBlock{Type: kind, ThoughtSignature: thoughtSig})
	a.activeIdx = len(a.blocks) - 1
	a.activeBuf.WriteString(delta)
}

func (a *StreamAccumulator) applyThinkingSignature(sig, thoughtSig string) {
	if sig == "" && thoughtSig == "" {
		return
	}
	if lastIdx := len(a.blocks) - 1; lastIdx >= 0 && a.blocks[lastIdx].Type == model.BlockTypeThinking &&
		(sig == "" || a.blocks[lastIdx].Signature == "") && (thoughtSig == "" || a.blocks[lastIdx].ThoughtSignature == "") {
		if a.activeIdx == lastIdx {
			a.flushActiveBuf()
		}
		a.blocks[lastIdx].Signature = cmp.Or(sig, a.blocks[lastIdx].Signature)
		a.blocks[lastIdx].ThoughtSignature = cmp.Or(thoughtSig, a.blocks[lastIdx].ThoughtSignature)
		return
	}
	a.flushActiveBuf()
	a.blocks = append(a.blocks, model.ContentBlock{Type: model.BlockTypeThinking, Signature: sig, ThoughtSignature: thoughtSig})
}

func (a *StreamAccumulator) upsertTool(ev model.StreamEvent, allowEnded, overwrite bool) *toolAccState {
	a.flushActiveBuf()
	var st *toolAccState
	switch {
	case ev.ToolUseID != "":
		if existing, ok := a.toolByID[ev.ToolUseID]; ok && (allowEnded || !existing.ended) {
			st = existing
		}
	case ev.Type != model.StreamEventToolUseStart:
		st = a.activeTool
	}
	if st == nil {
		a.blocks = append(a.blocks, model.ContentBlock{
			Type: model.BlockTypeToolUse, ToolUseID: ev.ToolUseID, ToolName: ev.ToolName, ThoughtSignature: ev.ThoughtSignature,
		})
		st = &toolAccState{blockIdx: len(a.blocks) - 1}
		a.toolStates = append(a.toolStates, st)
		if ev.ToolUseID != "" {
			a.toolByID[ev.ToolUseID] = st
		}
		return st
	}
	blk := &a.blocks[st.blockIdx]
	if ev.ToolName != "" && (overwrite || blk.ToolName == "") {
		blk.ToolName = ev.ToolName
	}
	if ev.ThoughtSignature != "" && (overwrite || blk.ThoughtSignature == "") {
		blk.ThoughtSignature = ev.ThoughtSignature
	}
	return st
}

func (a *StreamAccumulator) flushActiveBuf() {
	if a.activeIdx >= 0 {
		a.blocks[a.activeIdx].Text = a.activeBuf.String()
		a.activeBuf.Reset()
		a.activeIdx = -1
	}
}

func (a *StreamAccumulator) applyFailure(ctxErr, err error, msg string) {
	a.terminated = true
	if ctxErr != nil || isAbortError(err) {
		a.stopReason = model.StopReasonAborted
		if err != nil && ctxErr != nil && !errors.Is(err, ctxErr) {
			a.err = fmt.Errorf("%w: %w", ctxErr, err)
		} else {
			a.err = cmp.Or(err, ctxErr, context.Canceled)
		}
	} else {
		a.stopReason = model.StopReasonError
		switch {
		case err != nil:
			a.err = err
		case msg != "":
			a.err = fmt.Errorf("%w: %s", ErrStreamError, msg)
		default:
			a.err = ErrStreamError
		}
	}
	a.errMsg = cmp.Or(msg, a.err.Error())
}

func publishStreamEvent(in StreamStepInput, ev model.StreamEvent) bool {
	streamCopy := ev
	if len(streamCopy.ToolInput) > 0 && !json.Valid(streamCopy.ToolInput) {
		streamCopy.ToolInput = nil
	}
	_, err := in.Events.Publish(Event{
		Type: EventStreamEvent, SessionID: in.SessionID, RunID: in.RunID, StepNo: in.StepNo, Stream: &streamCopy,
	})
	return errors.Is(err, ErrEventBusClosed)
}

func drainClosedOrCanceled(ctx context.Context, ch <-chan model.StreamEvent) {
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

func isFirstTokenDelta(ev model.StreamEvent) bool {
	switch ev.Type {
	case model.StreamEventTextDelta, model.StreamEventThinkingDelta:
		return ev.Delta != ""
	case model.StreamEventToolUseStart:
		return true
	case model.StreamEventToolUseDelta:
		return ev.Delta != "" || ev.ToolUseID != "" || ev.ToolName != ""
	case model.StreamEventToolUseEnd:
		return ev.ToolUseID != "" || ev.ToolName != "" || len(bytes.TrimSpace(ev.ToolInput)) > 0
	default:
		return false
	}
}

func isAbortError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, model.ErrProviderCanceled)
}

func normalizeToolInput(raw []byte) json.RawMessage {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && json.Valid(trimmed) {
		return json.RawMessage(bytes.Clone(trimmed))
	}
	return json.RawMessage("{}")
}
