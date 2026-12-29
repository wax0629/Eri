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
	"github.com/wax0629/eri/pkg/core/store"
)

const (
	// MessageMetadataKeyTTFTMs is the integer metadata key storing streaming time-to-first-token latency in milliseconds.
	MessageMetadataKeyTTFTMs = "ttft_ms"

	defaultTerminalPersistTimeout = 5 * time.Second
	truncatedToolUseFeedback      = "Output truncated due to max_tokens limit before tool execution completed; tools were not executed. Please retry with shorter or fewer tool calls."
	truncatedTextContinue         = "Your previous response was truncated due to the token limit. Please continue cleanly from where you left off."
)

// SteerInput carries a steering input injected at a step or run-end boundary.
// Blocks takes precedence when non-empty; otherwise non-empty Text is wrapped as a text block.
// If EventID is non-empty, CommitRunStep marks that event_inbox row claimed atomically with message persistence.
type SteerInput struct {
	EventID       string               `json:"event_id,omitempty"`
	Text          string               `json:"text,omitempty"`
	Blocks        []model.ContentBlock `json:"blocks,omitempty"`
	ThinkingLevel model.ThinkingLevel  `json:"thinking_level,omitempty"`
}

// RunExecOptions configures a single ExecuteRun invocation.
type RunExecOptions struct {
	// ModelRef optionally overrides Session.ActiveModel and Runtime.DefaultModel for this Run.
	ModelRef string
	// DesiredThinking requests a reasoning effort level clamped to the resolved ModelSpec.
	DesiredThinking model.ThinkingLevel
	// DrainSteers drains pending steering inputs at step entry and after StopReasonStop.
	DrainSteers func() []SteerInput
	// TryBeginFinalize runs after BeforeRunEnd hooks pass and immediately before committing completed.
	// Returning non-empty steers or ok == false persists any returned steers and continues the loop;
	// nil defaults to allowing completion.
	TryBeginFinalize func() ([]SteerInput, bool)

	// onSuspend is an internal scheduler callback invoked when a tool call suspends
	// the Run to wait for a background task and release its worker goroutine.
	onSuspend func(store.Run, store.RunTaskWait, model.ThinkingLevel)
}

// InboxEventData is the JSON payload emitted in EventInboxUpdated events.
type InboxEventData struct {
	EventID   string                 `json:"event_id"`
	SessionID string                 `json:"session_id"`
	RunID     string                 `json:"run_id,omitempty"`
	Status    store.InboxEventStatus `json:"status"`
}

// RunEventData is the JSON payload emitted in EventRunStarted and EventRunFinished events.
type RunEventData struct {
	RunID        string             `json:"run_id"`
	SessionID    string             `json:"session_id"`
	Status       store.RunStatus    `json:"status"`
	CurrentStep  int                `json:"current_step"`
	Epoch        int64              `json:"epoch"`
	StopReason   model.StopReason   `json:"stop_reason,omitempty"`
	ErrorCode    string             `json:"error_code,omitempty"`
	ErrorMessage string             `json:"error_message,omitempty"`
	UsageTotal   model.UsageSummary `json:"usage_total"`
}

// RunStepEventData is the JSON payload emitted in EventRunStepStarted events.
type RunStepEventData struct {
	RunID         string              `json:"run_id"`
	SessionID     string              `json:"session_id"`
	StepNo        int                 `json:"step_no"`
	Provider      string              `json:"provider,omitempty"`
	WireAPI       model.WireAPI       `json:"wire_api,omitempty"`
	Model         string              `json:"model,omitempty"`
	ThinkingLevel model.ThinkingLevel `json:"thinking_level,omitempty"`
}

// MessageEventData is the JSON payload emitted in EventMessageAppended events.
type MessageEventData struct {
	MessageID     string               `json:"message_id"`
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
	Usage         *model.Usage         `json:"usage,omitempty"`
	Cost          model.Cost           `json:"cost"`
	Metadata      json.RawMessage      `json:"metadata,omitempty"`
}

// ExecuteRun drives a single Run through multi-step inference, tool execution, LoopHooks,
// boundary steers, and explicit 5-branch stop_reason transitions until terminal persistence.
func (r *Runtime) ExecuteRun(ctx context.Context, run store.Run, opts RunExecOptions) (store.Run, error) {
	if r == nil || r.store == nil {
		return store.Run{}, ErrRuntimeClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// Admission and cancellation registration must be atomic with Shutdown.
	runCtx, cancel := context.WithCancel(ctx)
	r.closeMu.Lock()
	if err := r.beginOpLocked(); err != nil {
		r.closeMu.Unlock()
		cancel()
		return store.Run{}, err
	}
	r.directRuns[runCtx] = cancel
	r.closeMu.Unlock()
	defer func() {
		cancel()
		r.closeMu.Lock()
		delete(r.directRuns, runCtx)
		r.closeMu.Unlock()
		r.opWG.Done()
	}()

	out, err := r.executeRun(runCtx, run, opts)
	if err != nil && runCtx.Err() != nil && out.ID != "" && !out.Status.IsTerminal() {
		r.recordDrainError(run.ID, err)
	}
	return out, err
}

func (r *Runtime) executeRun(ctx context.Context, run store.Run, opts RunExecOptions) (store.Run, error) {

	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateExecutableRun(run); err != nil {
		return store.Run{}, err
	}
	if run.Status == store.RunStatusQueued {
		if ctx.Err() != nil {
			return r.abortRun(ctx, run, nil, nil, "")
		}
		leased, err := r.store.AcquireRunLease(ctx, run.ID, run.Epoch)
		if err != nil {
			if ctx.Err() != nil && isContextErr(err) {
				return r.abortRun(ctx, run, nil, nil, "")
			}
			return store.Run{}, err
		}
		run = leased
		r.publishRunEvent(EventRunStarted, run)
	} else {
		current, err := r.verifyRunningLease(ctx, run)
		if err != nil {
			if ctx.Err() != nil && isContextErr(err) {
				return r.abortRun(ctx, run, nil, nil, "")
			}
			return store.Run{}, err
		}
		run = current
	}

	maxSteps := r.maxSteps
	if maxSteps < 0 {
		maxSteps = DefaultMaxSteps
	}
	activeOpts := opts
	for {
		var cont bool
		var err error
		run, cont, err = r.executeStep(ctx, run, maxSteps, &activeOpts)
		if err != nil || !cont {
			return run, err
		}
	}
}

func (r *Runtime) executeStep(ctx context.Context, run store.Run, maxSteps int, opts *RunExecOptions) (store.Run, bool, error) {
	if ctx.Err() != nil {
		out, err := r.abortRun(ctx, run, nil, nil, "")
		return out, false, err
	}
	stepNo := run.CurrentStep + 1
	if maxSteps > 0 && stepNo > maxSteps {
		out, err := r.failRun(ctx, run, "", fmt.Sprintf("max steps exceeded (%d)", maxSteps), nil, nil)
		return out, false, err
	}

	if steers := drainSteers(opts.DrainSteers); len(steers) > 0 {
		applySteerThinking(opts, steers)
		var err error
		if run, _, err = r.commitSteerMessages(ctx, run, stepNo, steers); err != nil {
			out, cerr := r.abortOrFail(ctx, run, "", nil, nil, err)
			return out, false, cerr
		}
	}

	sess, err := r.store.GetSession(ctx, run.SessionID)
	if err != nil {
		out, ferr := r.abortOrFail(ctx, run, "", nil, nil, fmt.Errorf("load session %s: %w", run.SessionID, err))
		return out, false, ferr
	}

	layer4Prompts, outRun, halted, err := r.runBeforeStepHooks(ctx, sess, run, stepNo, maxSteps)
	if err != nil || halted {
		return outRun, false, err
	}

	modelRef := cmp.Or(strings.TrimSpace(opts.ModelRef), strings.TrimSpace(sess.ActiveModel))
	spec, prov, err := r.ResolveProvider(modelRef)
	if err != nil {
		out, ferr := r.abortOrFail(ctx, run, "", nil, nil, err)
		return out, false, ferr
	}

	buildRes, err := r.ctxBuilder.BuildWithResult(ctx, BuildRequestInput{
		Session: sess, Run: run, StepNo: stepNo, ModelSpec: spec, Provider: prov,
		DesiredThinking: cmp.Or(opts.DesiredThinking, sess.ThinkingLevel), Layer4Prompts: layer4Prompts,
	})
	for _, rec := range buildRes.ExtraUsageRecords {
		run.UsageTotal.Add(rec)
	}
	if err != nil {
		if errors.Is(err, ErrContextExhausted) {
			out, ferr := r.failRun(ctx, run, model.StopReasonError, formatContextExhaustedMessage(err), nil, nil)
			return out, false, ferr
		}
		out, ferr := r.abortOrFail(ctx, run, "", nil, nil, err)
		return out, false, ferr
	}
	req := buildRes.Request
	if len(buildRes.ExtraUsageRecords) > 0 {
		// Durably persist auxiliary context-building usage (e.g. compaction summaries) under
		// ExpectedEpoch fencing before dispatching main inference so crash recovery never loses cost.
		updatedRun, perr := r.store.UpdateRunProgress(ctx, run.ID, run.Epoch, run.CurrentStep, run.UsageTotal)
		if perr != nil {
			out, ferr := r.abortOrFail(ctx, run, "", nil, nil, perr)
			return out, false, ferr
		}
		run = updatedRun

		postPrompts, outRun, halted, herr := r.runPostContextHooks(ctx, sess, run, stepNo, maxSteps)
		if herr != nil || halted {
			return outRun, false, herr
		}
		if len(postPrompts) > 0 {
			appendLayer4PromptsToRequest(&req, buildRes.MessageLayers, postPrompts)
		}
	}

	r.publishJSON(EventRunStepStarted, run.SessionID, run.ID, stepNo, RunStepEventData{
		RunID: run.ID, SessionID: run.SessionID, StepNo: stepNo,
		Provider: req.Model.Provider, WireAPI: req.Model.WireAPI, Model: req.Model.Model, ThinkingLevel: req.ThinkingLevel,
	})

	res, err := ConsumeProviderStream(ctx, StreamStepInput{
		Provider: prov, Request: &req, Events: r.events,
		SessionID: run.SessionID, RunID: run.ID, StepNo: stepNo,
	})
	if err != nil {
		out, ferr := r.abortOrFail(ctx, run, "", nil, nil, err)
		return out, false, ferr
	}

	run.UsageTotal.Add(res.UsageRecord)
	msg := assistantStoredMsg(run, stepNo, res)

	switch res.Message.StopReason {
	case model.StopReasonAborted:
		errMsg := cmp.Or(strings.TrimSpace(res.Message.ErrorMessage), errString(res.Err), context.Canceled.Error())
		out, aerr := r.abortRun(ctx, run, &stepNo, []store.StoredMessage{msg}, errMsg)
		return out, false, aerr
	case model.StopReasonError:
		errMsg := cmp.Or(strings.TrimSpace(res.Message.ErrorMessage), errString(res.Err), "model inference failed")
		out, ferr := r.failRun(ctx, run, model.StopReasonError, errMsg, &stepNo, []store.StoredMessage{msg})
		return out, false, ferr
	case model.StopReasonLength:
		return r.handleLengthBranch(ctx, run, stepNo, maxSteps, msg)
	case model.StopReasonToolUse:
		return r.handleToolUseBranch(ctx, run, stepNo, msg, opts)
	case model.StopReasonStop:
		return r.handleStopBranch(ctx, sess, run, stepNo, maxSteps, msg, res.Message, opts)
	default:
		out, ferr := r.failRun(ctx, run, model.StopReasonError, fmt.Sprintf("unsupported stop_reason %q", res.Message.StopReason), &stepNo, []store.StoredMessage{msg})
		return out, false, ferr
	}
}

func validateExecutableRun(run store.Run) error {
	if run.ID == "" || run.SessionID == "" || run.CurrentStep < 0 || !run.Status.IsValid() {
		return fmt.Errorf("%w: invalid run fields for execution", store.ErrInvalidInput)
	}
	if run.Status.IsTerminal() {
		return fmt.Errorf("%w: run %s is already terminal (%s)", store.ErrInvalidTransition, run.ID, run.Status)
	}
	if run.Status == store.RunStatusRunning && run.Epoch <= 0 {
		return fmt.Errorf("%w: running run %s must have positive epoch", store.ErrInvalidInput, run.ID)
	}
	return nil
}

func (r *Runtime) verifyRunningLease(ctx context.Context, run store.Run) (store.Run, error) {
	if err := ctx.Err(); err != nil {
		return store.Run{}, err
	}
	current, err := r.store.GetRun(ctx, run.ID)
	if err != nil {
		return store.Run{}, err
	}
	if current.SessionID != run.SessionID {
		return store.Run{}, fmt.Errorf("%w: run %s belongs to session %s, got %s", store.ErrInvalidInput, run.ID, current.SessionID, run.SessionID)
	}
	if current.Epoch != run.Epoch {
		return store.Run{}, fmt.Errorf("%w: got %d, current %d", store.ErrStaleEpoch, run.Epoch, current.Epoch)
	}
	if current.Status != store.RunStatusRunning {
		return store.Run{}, fmt.Errorf("%w: run %s status is %s, expected %s", store.ErrInvalidTransition, run.ID, current.Status, store.RunStatusRunning)
	}
	return current, nil
}

func (r *Runtime) runBeforeStepHooks(ctx context.Context, sess store.Session, run store.Run, stepNo, maxSteps int) ([]string, store.Run, bool, error) {
	if len(r.loopHooks) == 0 {
		return nil, store.Run{}, false, nil
	}
	hookCtx := StepHookContext{Session: cloneSession(sess), Run: cloneRun(run), StepNo: stepNo, MaxSteps: maxSteps}
	var prompts []string
	for i, hook := range r.loopHooks {
		dec, err := hook.BeforeStep(ctx, hookCtx)
		if err != nil || ctx.Err() != nil {
			out, ferr := r.abortOrFail(ctx, run, "", nil, nil, cmp.Or(err, ctx.Err()))
			return nil, out, true, ferr
		}
		switch dec.Kind {
		case LoopDecisionProceed:
		case LoopDecisionContinueWithPrompt:
			if strings.TrimSpace(dec.Prompt) != "" {
				prompts = append(prompts, dec.Prompt)
			}
		case LoopDecisionHalt:
			out, ferr := r.failRun(ctx, run, "", cmp.Or(strings.TrimSpace(dec.Reason), "halted by before step hook"), nil, nil)
			return nil, out, true, ferr
		default:
			out, ferr := r.failRun(ctx, run, "", fmt.Sprintf("before step hook[%d]: invalid decision %q", i, dec.Kind), nil, nil)
			return nil, out, true, ferr
		}
	}
	return prompts, store.Run{}, false, nil
}

func (r *Runtime) runPostContextHooks(ctx context.Context, sess store.Session, run store.Run, stepNo, maxSteps int) ([]string, store.Run, bool, error) {
	if len(r.loopHooks) == 0 {
		return nil, store.Run{}, false, nil
	}
	hookCtx := StepHookContext{Session: cloneSession(sess), Run: cloneRun(run), StepNo: stepNo, MaxSteps: maxSteps}
	var prompts []string
	for i, hook := range r.loopHooks {
		postHook, ok := hook.(PostContextHook)
		if !ok {
			continue
		}
		dec, err := postHook.AfterContextBuild(ctx, hookCtx)
		if err != nil || ctx.Err() != nil {
			out, ferr := r.abortOrFail(ctx, run, "", nil, nil, cmp.Or(err, ctx.Err()))
			return nil, out, true, ferr
		}
		switch dec.Kind {
		case LoopDecisionProceed:
		case LoopDecisionContinueWithPrompt:
			if strings.TrimSpace(dec.Prompt) != "" {
				prompts = append(prompts, dec.Prompt)
			}
		case LoopDecisionHalt:
			out, ferr := r.failRun(ctx, run, "", cmp.Or(strings.TrimSpace(dec.Reason), "halted by post context hook"), nil, nil)
			return nil, out, true, ferr
		default:
			out, ferr := r.failRun(ctx, run, "", fmt.Sprintf("post context hook[%d]: invalid decision %q", i, dec.Kind), nil, nil)
			return nil, out, true, ferr
		}
	}
	return prompts, store.Run{}, false, nil
}

func (r *Runtime) handleStopBranch(
	ctx context.Context,
	sess store.Session,
	run store.Run,
	stepNo, maxSteps int,
	msg store.StoredMessage,
	lastMsg model.Message,
	opts *RunExecOptions,
) (store.Run, bool, error) {
	commitRes, err := r.commitRunStepAndPublish(ctx, store.CommitRunStepParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: &stepNo,
		UsageTotal: &run.UsageTotal, Messages: []store.StoredMessage{msg},
	})
	if err != nil {
		out, cerr := r.abortOrFail(ctx, run, "", &stepNo, []store.StoredMessage{msg}, err)
		return out, false, cerr
	}
	run = commitRes.Run
	nextStep := stepNo + 1

	if maxSteps <= 0 || nextStep <= maxSteps {
		if steers := drainSteers(opts.DrainSteers); len(steers) > 0 {
			applySteerThinking(opts, steers)
			var appended bool
			if run, appended, err = r.commitSteerMessages(ctx, run, nextStep, steers); err != nil {
				out, cerr := r.abortOrFail(ctx, run, "", nil, nil, err)
				return out, false, cerr
			}
			if appended {
				return run, true, nil
			}
		}
	}

	if nextRun, cont, done, err := r.runBeforeRunEndHooks(ctx, sess, run, stepNo, maxSteps, lastMsg); err != nil || done {
		return nextRun, cont, err
	}

	if ctx.Err() != nil {
		out, err := r.abortRun(ctx, run, nil, nil, "")
		return out, false, err
	}
	if opts.TryBeginFinalize != nil {
		if maxSteps > 0 && nextStep > maxSteps {
			// Run already reached maxSteps and converged naturally on StopReasonStop.
			// Close it as completed without injecting another step so pending steers
			// stay in event_inbox and seamlessly start the next Run with a fresh budget.
			if !r.tryFinalizeAtMaxSteps(run.ID) && ctx.Err() != nil {
				out, err := r.abortRun(ctx, run, nil, nil, "")
				return out, false, err
			}
		} else {
			steers, ok := opts.TryBeginFinalize()
			if len(steers) > 0 {
				applySteerThinking(opts, steers)
				if run, _, err = r.commitSteerMessages(ctx, run, nextStep, steers); err != nil {
					out, cerr := r.abortOrFail(ctx, run, "", nil, nil, err)
					return out, false, cerr
				}
				return run, true, nil
			}
			if !ok {
				if ctx.Err() != nil {
					out, err := r.abortRun(ctx, run, nil, nil, "")
					return out, false, err
				}
				return run, true, nil
			}
		}
	}

	completed, err := r.finishTerminal(ctx, run, store.RunStatusCompleted, model.StopReasonStop, "", &run.CurrentStep, nil)
	if err != nil {
		out, cerr := r.abortOrFail(ctx, run, "", nil, nil, err)
		return out, false, cerr
	}
	return completed, false, nil
}

func (r *Runtime) runBeforeRunEndHooks(
	ctx context.Context,
	sess store.Session,
	run store.Run,
	stepNo, maxSteps int,
	lastMsg model.Message,
) (store.Run, bool, bool, error) {
	if len(r.loopHooks) == 0 {
		return run, false, false, nil
	}
	endCtx := RunEndHookContext{
		Session: cloneSession(sess), Run: cloneRun(run),
		StepNo: stepNo, MaxSteps: maxSteps, LastMessage: lastMsg.Clone(),
	}
	for i, hook := range r.loopHooks {
		dec, err := hook.BeforeRunEnd(ctx, endCtx)
		if err != nil || ctx.Err() != nil {
			out, ferr := r.abortOrFail(ctx, run, "", nil, nil, cmp.Or(err, ctx.Err()))
			return out, false, true, ferr
		}
		switch dec.Kind {
		case LoopDecisionProceed:
		case LoopDecisionContinueWithPrompt:
			if strings.TrimSpace(dec.Prompt) == "" {
				out, ferr := r.failRun(ctx, run, "", fmt.Sprintf("before run end hook[%d] returned empty continue_with_prompt", i), nil, nil)
				return out, false, true, ferr
			}
			res, err := r.commitRunStepAndPublish(ctx, store.CommitRunStepParams{
				RunID: run.ID, ExpectedEpoch: run.Epoch,
				Messages: []store.StoredMessage{{
					StepNo:   stepNo + 1,
					Role:     model.RoleUser,
					Content:  []model.ContentBlock{{Type: model.BlockTypeText, Text: dec.Prompt}},
					Metadata: SyntheticMessageMetadata(beforeRunEndSyntheticSource(dec.Source)),
				}},
			})
			if err != nil {
				out, cerr := r.abortOrFail(ctx, run, "", nil, nil, err)
				return out, false, true, cerr
			}
			return res.Run, true, true, nil
		case LoopDecisionHalt:
			out, ferr := r.failRun(ctx, run, "", cmp.Or(strings.TrimSpace(dec.Reason), "halted by before run end hook"), nil, nil)
			return out, false, true, ferr
		default:
			out, ferr := r.failRun(ctx, run, "", fmt.Sprintf("before run end hook[%d]: invalid decision %q", i, dec.Kind), nil, nil)
			return out, false, true, ferr
		}
	}
	return run, false, false, nil
}

func beforeRunEndSyntheticSource(source string) string {
	if strings.TrimSpace(source) == MessageSourceCompletionCheck {
		return MessageSourceCompletionCheck
	}
	return MessageSourceLoopHook
}

func (r *Runtime) handleLengthBranch(ctx context.Context, run store.Run, stepNo, maxSteps int, msg store.StoredMessage) (store.Run, bool, error) {
	toolUses := extractToolUseBlocks(msg.Content)
	reachedLimit := maxSteps > 0 && stepNo >= maxSteps

	durableMsgs := make([]store.StoredMessage, 0, 2)
	durableMsgs = append(durableMsgs, msg)
	if len(toolUses) > 0 {
		// Invariant #1: never execute truncated tool_use blocks; append ordered synthetic error tool_result.
		if resMsg, ok := syntheticToolResultMsg(stepNo, toolUses, truncatedToolUseFeedback); ok {
			durableMsgs = append(durableMsgs, resMsg)
		}
	}
	stepMsgs := durableMsgs
	if len(toolUses) == 0 && !reachedLimit {
		stepMsgs = append(append([]store.StoredMessage(nil), durableMsgs...), store.StoredMessage{
			StepNo:   stepNo + 1,
			Role:     model.RoleUser,
			Content:  []model.ContentBlock{{Type: model.BlockTypeText, Text: truncatedTextContinue}},
			Metadata: SyntheticMessageMetadata(MessageSourceLengthContinue),
		})
	}

	params := store.CommitRunStepParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: &stepNo,
		UsageTotal: &run.UsageTotal, Messages: stepMsgs,
	}
	if reachedLimit {
		params.ToStatus = store.RunStatusFailed
		params.StopReason = model.StopReasonLength
		params.ErrorMessage = fmt.Sprintf("output truncated at max steps (%d)", maxSteps)
		params.DiscardPendingSteer = true
	}

	commitRes, err := r.commitRunStepAndPublish(ctx, params)
	if err != nil {
		out, cerr := r.abortOrFail(ctx, run, "", &stepNo, durableMsgs, err)
		return out, false, cerr
	}
	return commitRes.Run, !reachedLimit, nil
}

func (r *Runtime) handleToolUseBranch(ctx context.Context, run store.Run, stepNo int, msg store.StoredMessage, opts *RunExecOptions) (store.Run, bool, error) {
	toolUses := extractToolUseBlocks(msg.Content)
	if len(toolUses) == 0 {
		out, err := r.failRun(ctx, run, model.StopReasonError, "model returned toolUse stop reason without tool_use blocks", &stepNo, []store.StoredMessage{msg})
		return out, false, err
	}

	prepared, err := r.executor.PrepareStepActions(ctx, run, stepNo, toolUses)
	if err != nil {
		reason := unexecutedToolReason(ctx, err, "prepare step actions")
		out, ferr := r.abortOrFail(ctx, run, model.StopReasonError, &stepNo, unexecutedToolStepMessages(stepNo, msg, toolUses, reason), fmt.Errorf("prepare step actions: %w", err))
		return out, false, ferr
	}

	committedMsg, committedActions, err := r.store.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: stepNo,
		Message: msg, Actions: prepared, UsageTotal: &run.UsageTotal,
	})
	if err != nil {
		reason := unexecutedToolReason(ctx, err, "commit assistant step actions")
		out, cerr := r.abortOrFail(ctx, run, "", &stepNo, unexecutedToolStepMessages(stepNo, msg, toolUses, reason), err)
		return out, false, cerr
	}
	run.CurrentStep = stepNo
	r.publishMessageAppended(committedMsg)
	for i := range committedActions {
		r.executor.publishActionUpdated(committedActions[i])
	}

	waitMode := waitExecDisallowSync
	if opts != nil && opts.onSuspend != nil {
		waitMode = waitExecAllow
	}
	execRes, err := r.executor.executeStepActions(ctx, run, committedActions, waitMode)
	if err != nil {
		out, ferr := r.reconcileCommittedToolStepAndTerminate(ctx, run, stepNo, nil, fmt.Errorf("execute step actions: %w", err))
		return out, false, ferr
	}
	if execRes.wait != nil {
		return r.handleToolUseWait(ctx, run, stepNo, execRes, opts)
	}

	commitRes, err := r.commitRunStepAndPublish(ctx, store.CommitRunStepParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: &stepNo, UsageTotal: &run.UsageTotal,
		Messages: []store.StoredMessage{{StepNo: stepNo, Role: model.RoleToolResult, Content: execRes.blocks}},
	})
	if err != nil {
		out, cerr := r.reconcileCommittedToolStepAndTerminate(ctx, run, stepNo, execRes.blocks, err)
		return out, false, cerr
	}
	return commitRes.Run, true, nil
}

func (r *Runtime) reconcileCommittedToolStepAndTerminate(
	ctx context.Context,
	run store.Run,
	stepNo int,
	completedBlocks []model.ContentBlock,
	cause error,
) (store.Run, error) {
	if errors.Is(cause, store.ErrStaleEpoch) || errors.Is(cause, store.ErrClosed) {
		return run, cause
	}
	isAbort := ctx.Err() != nil || isContextErr(cause)
	out, err := r.persistReconciledToolStep(ctx, run, stepNo, completedBlocks, cause, isAbort)
	if err != nil && !isAbort && (ctx.Err() != nil || isContextErr(err)) && !errors.Is(err, store.ErrStaleEpoch) && !errors.Is(err, store.ErrClosed) {
		return r.persistReconciledToolStep(ctx, run, stepNo, completedBlocks, ctx.Err(), true)
	}
	return out, err
}

func (r *Runtime) persistReconciledToolStep(
	ctx context.Context,
	run store.Run,
	stepNo int,
	completedBlocks []model.ContentBlock,
	cause error,
	isAbort bool,
) (store.Run, error) {
	writeCtx := ctx
	toStatus := store.RunStatusFailed
	stopReason := model.StopReasonError
	errMsg := errString(cause)
	if isAbort {
		toStatus = store.RunStatusAborted
		stopReason = model.StopReasonAborted
		errMsg = cmp.Or(strings.TrimSpace(errString(cause)), errString(ctx.Err()), context.Canceled.Error())
		var cancel context.CancelFunc
		writeCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), r.abortPersistTimeout())
		defer cancel()
	}

	resultBlocks := completedBlocks
	if resultBlocks == nil {
		var err error
		resultBlocks, err = r.reconcileStepActions(writeCtx, run, stepNo, isAbort, errMsg)
		if err != nil {
			return run, err
		}
	}

	var msgs []store.StoredMessage
	if len(resultBlocks) > 0 {
		msgs = []store.StoredMessage{{StepNo: stepNo, Role: model.RoleToolResult, Content: resultBlocks}}
	}
	res, err := r.commitRunStepAndPublish(writeCtx, store.CommitRunStepParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: &stepNo, UsageTotal: &run.UsageTotal,
		Messages: msgs, ToStatus: toStatus, StopReason: stopReason, ErrorMessage: errMsg,
		DiscardPendingSteer: true,
	})
	if err != nil {
		return run, err
	}
	return res.Run, nil
}

func (r *Runtime) reconcileStepActions(ctx context.Context, run store.Run, stepNo int, isAbort bool, errMsg string) ([]model.ContentBlock, error) {
	allActions, err := r.store.ListActionsByRun(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	var stepActions []store.Action
	for _, act := range allActions {
		if act.StepNo == stepNo {
			stepActions = append(stepActions, act)
		}
	}
	blocks := make([]model.ContentBlock, 0, len(stepActions))
	for _, act := range stepActions {
		blk, err := r.reconcileOneAction(ctx, run, act, isAbort, errMsg)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, blk)
	}
	return blocks, nil
}

func (r *Runtime) reconcileOneAction(ctx context.Context, run store.Run, act store.Action, isAbort bool, errMsg string) (model.ContentBlock, error) {
	switch act.State {
	case store.ActionStateAccepted, store.ActionStateBlocked:
		blk, err := RebuildToolResultBlock(act, r.executor.blobsDir)
		if err != nil {
			fallback := cmp.Or(act.ErrorMessage, act.ResultSummary, "action result unavailable after recovery")
			return model.ContentBlock{
				Type: model.BlockTypeToolResult, ToolUseID: act.ToolUseID, ToolName: act.ToolName,
				ToolOutput: fallback, IsError: true,
			}, nil
		}
		return blk, nil
	case store.ActionStatePending:
		reason := interruptedActionReason("before dispatch", false, isAbort, errMsg)
		return r.transitionReconciledAction(ctx, run, act, store.ActionStateBlocked, reason)
	case store.ActionStateRunning:
		// Invariant #5 §3.2 #2: interrupted side-effect actions must transition to UNKNOWN (never ACCEPTED or re-run).
		toState := store.ActionStateBlocked
		if act.SideEffect {
			toState = store.ActionStateUnknown
		}
		reason := interruptedActionReason("while running", act.SideEffect, isAbort, errMsg)
		return r.transitionReconciledAction(ctx, run, act, toState, reason)
	case store.ActionStateUnknown:
		reason := cmp.Or(act.ResultContent, act.ErrorMessage, "tool execution outcome unknown")
		return model.ContentBlock{
			Type: model.BlockTypeToolResult, ToolUseID: act.ToolUseID, ToolName: act.ToolName,
			ToolOutput: reason, IsError: true,
		}, nil
	default:
		return model.ContentBlock{
			Type: model.BlockTypeToolResult, ToolUseID: act.ToolUseID, ToolName: act.ToolName,
			ToolOutput: cmp.Or(act.ErrorMessage, "tool execution interrupted"), IsError: true,
		}, nil
	}
}

func (r *Runtime) transitionReconciledAction(ctx context.Context, run store.Run, act store.Action, toState store.ActionState, reason string) (model.ContentBlock, error) {
	updated, err := r.store.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID:      act.ID,
		ExpectedEpoch: run.Epoch,
		ToState:       toState,
		ErrorMessage:  summarizeOutput(reason),
		ResultContent: reason,
		ResultIsError: true,
	})
	if err != nil {
		return model.ContentBlock{}, err
	}
	r.executor.publishActionUpdated(updated)
	return model.ContentBlock{
		Type: model.BlockTypeToolResult, ToolUseID: act.ToolUseID, ToolName: act.ToolName,
		ToolOutput: reason, IsError: true,
	}, nil
}

func interruptedActionReason(phase string, sideEffectUnknown, isAbort bool, errMsg string) string {
	verb := "halted"
	if isAbort {
		verb = "aborted"
	}
	suffix := ""
	if sideEffectUnknown {
		suffix = "; side effect unknown"
	}
	if !isAbort && strings.TrimSpace(errMsg) != "" {
		return fmt.Sprintf("tool execution %s %s%s: %s", verb, phase, suffix, strings.TrimSpace(errMsg))
	}
	return fmt.Sprintf("tool execution %s %s%s", verb, phase, suffix)
}

func unexecutedToolReason(ctx context.Context, err error, stage string) string {
	if ctx.Err() != nil || isContextErr(err) {
		return "tool execution aborted before dispatch"
	}
	return fmt.Sprintf("tool call not executed (%s failed: %s)", stage, errString(err))
}

func unexecutedToolStepMessages(stepNo int, msg store.StoredMessage, toolUses []model.ContentBlock, reason string) []store.StoredMessage {
	msgs := []store.StoredMessage{msg}
	if resMsg, ok := syntheticToolResultMsg(stepNo, toolUses, reason); ok {
		msgs = append(msgs, resMsg)
	}
	return msgs
}

func syntheticToolResultMsg(stepNo int, toolUses []model.ContentBlock, reason string) (store.StoredMessage, bool) {
	blocks := make([]model.ContentBlock, 0, len(toolUses))
	for _, blk := range toolUses {
		if blk.ToolUseID == "" {
			continue
		}
		blocks = append(blocks, model.ContentBlock{
			Type: model.BlockTypeToolResult, ToolUseID: blk.ToolUseID, ToolName: blk.ToolName,
			ToolOutput: reason, IsError: true,
		})
	}
	if len(blocks) == 0 {
		return store.StoredMessage{}, false
	}
	return store.StoredMessage{StepNo: stepNo, Role: model.RoleToolResult, Content: blocks}, true
}

func (r *Runtime) commitSteerMessages(ctx context.Context, run store.Run, stepNo int, steers []SteerInput) (store.Run, bool, error) {
	msgs := make([]store.StoredMessage, 0, len(steers))
	consumeIDs := make([]string, 0, len(steers))
	for _, s := range steers {
		if s.EventID != "" {
			consumeIDs = append(consumeIDs, s.EventID)
		}
		if blocks := steerContentBlocks(s); len(blocks) > 0 {
			msgs = append(msgs, store.StoredMessage{StepNo: stepNo, Role: model.RoleUser, Content: blocks})
		}
	}
	if len(msgs) == 0 && len(consumeIDs) == 0 {
		return run, false, nil
	}
	res, err := r.commitRunStepAndPublish(ctx, store.CommitRunStepParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, ConsumeEventIDs: consumeIDs, Messages: msgs,
	})
	if err != nil {
		return run, false, err
	}
	return res.Run, len(res.Messages) > 0, nil
}

func (r *Runtime) abortOrFail(ctx context.Context, run store.Run, stopReason model.StopReason, stepNo *int, msgs []store.StoredMessage, err error) (store.Run, error) {
	if errors.Is(err, store.ErrStaleEpoch) || errors.Is(err, store.ErrClosed) {
		return run, err
	}
	if ctx.Err() != nil || isContextErr(err) {
		return r.abortRun(ctx, run, stepNo, msgs, errString(err))
	}
	return r.failRun(ctx, run, stopReason, errString(err), stepNo, msgs)
}

func (r *Runtime) abortRun(ctx context.Context, run store.Run, stepNo *int, msgs []store.StoredMessage, errMsg string) (store.Run, error) {
	msg := cmp.Or(strings.TrimSpace(errMsg), errString(ctx.Err()), context.Canceled.Error())
	return r.finishTerminal(ctx, run, store.RunStatusAborted, model.StopReasonAborted, msg, stepNo, msgs)
}

func (r *Runtime) failRun(ctx context.Context, run store.Run, stopReason model.StopReason, errMsg string, stepNo *int, msgs []store.StoredMessage) (store.Run, error) {
	out, err := r.finishTerminal(ctx, run, store.RunStatusFailed, stopReason, errMsg, stepNo, msgs)
	if err != nil && (ctx.Err() != nil || isContextErr(err)) && !errors.Is(err, store.ErrStaleEpoch) {
		return r.abortRun(ctx, run, stepNo, msgs, "")
	}
	return out, err
}

func (r *Runtime) finishTerminal(
	ctx context.Context,
	run store.Run,
	toStatus store.RunStatus,
	stopReason model.StopReason,
	errMsg string,
	stepNo *int,
	msgs []store.StoredMessage,
) (store.Run, error) {
	writeCtx := ctx
	var cancel context.CancelFunc
	if toStatus == store.RunStatusAborted || toStatus == store.RunStatusCompleted {
		writeCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), r.abortPersistTimeout())
		defer cancel()
	}

	if run.Status == store.RunStatusRunning && run.Epoch > 0 {
		res, err := r.commitRunStepAndPublish(writeCtx, store.CommitRunStepParams{
			RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: stepNo, UsageTotal: &run.UsageTotal,
			Messages: msgs, ToStatus: toStatus, StopReason: stopReason, ErrorMessage: errMsg,
			DiscardPendingSteer: toStatus == store.RunStatusAborted || toStatus == store.RunStatusFailed,
		})
		if err != nil {
			return run, err
		}
		return res.Run, nil
	}

	updated, err := r.transitionRunAndPublish(writeCtx, store.TransitionRunParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, ToStatus: toStatus, StopReason: stopReason,
		ErrorMessage: errMsg, CurrentStep: stepNo, UsageTotal: &run.UsageTotal,
	})
	if err != nil {
		return run, err
	}
	return updated, nil
}

func (r *Runtime) commitRunStepAndPublish(ctx context.Context, p store.CommitRunStepParams) (store.CommitRunStepResult, error) {
	isTerminal := p.ToStatus.IsTerminal()
	if isTerminal {
		abortedOrFailed := p.ToStatus == store.RunStatusAborted || p.ToStatus == store.RunStatusFailed
		r.markActiveSlotClosing(p.RunID, abortedOrFailed)
	}
	res, err := r.store.CommitRunStep(ctx, p)
	if err != nil {
		return store.CommitRunStepResult{}, err
	}
	if isTerminal {
		r.markActiveSlotCommitted(p.RunID)
	}
	if len(p.ConsumeEventIDs) > 0 {
		r.inboxOrderMu.Lock()
		for _, evID := range p.ConsumeEventIDs {
			r.publishJSON(EventInboxUpdated, res.Run.SessionID, res.Run.ID, 0, InboxEventData{
				EventID:   evID,
				SessionID: res.Run.SessionID,
				RunID:     res.Run.ID,
				Status:    store.InboxEventStatusClaimed,
			})
		}
		r.inboxOrderMu.Unlock()
	}
	r.publishDiscardedInboxEvents(res.Run.SessionID, res.Run.ID, res.DiscardedSteerEventIDs)
	r.publishDiscardedInboxEvents(res.Run.SessionID, res.Run.ID, res.DiscardedTaskEventIDs)
	for i := range res.Messages {
		r.publishMessageAppended(res.Messages[i])
	}
	if isTerminal {
		r.publishRunEvent(EventRunFinished, res.Run)
	}
	return res, nil
}

func (r *Runtime) transitionRunAndPublish(ctx context.Context, p store.TransitionRunParams) (store.Run, error) {
	isTerminal := p.ToStatus.IsTerminal()
	if isTerminal {
		abortedOrFailed := p.ToStatus == store.RunStatusAborted || p.ToStatus == store.RunStatusFailed
		r.markActiveSlotClosing(p.RunID, abortedOrFailed)
	}
	res, err := r.store.TransitionRunStatusWithResult(ctx, p)
	if err != nil {
		return store.Run{}, err
	}
	if isTerminal {
		r.markActiveSlotCommitted(p.RunID)
	}
	r.publishDiscardedInboxEvents(res.Run.SessionID, res.Run.ID, res.DiscardedSteerEventIDs)
	r.publishDiscardedInboxEvents(res.Run.SessionID, res.Run.ID, res.DiscardedTaskEventIDs)
	if isTerminal {
		r.publishRunEvent(EventRunFinished, res.Run)
	}
	return res.Run, nil
}

func (r *Runtime) publishDiscardedInboxEvents(sessionID, runID string, eventIDs []string) {
	if len(eventIDs) == 0 {
		return
	}
	r.inboxOrderMu.Lock()
	for _, evID := range eventIDs {
		r.publishJSON(EventInboxUpdated, sessionID, runID, 0, InboxEventData{
			EventID:   evID,
			SessionID: sessionID,
			RunID:     runID,
			Status:    store.InboxEventStatusDiscarded,
		})
	}
	r.inboxOrderMu.Unlock()
}

func (r *Runtime) publishRunEvent(evType EventType, run store.Run) {
	errCode := ""
	if run.Status == store.RunStatusFailed && IsContextExhaustedMessage(run.ErrorMessage) {
		errCode = ErrorCodeContextExhausted
	}
	r.publishJSON(evType, run.SessionID, run.ID, 0, RunEventData{
		RunID: run.ID, SessionID: run.SessionID, Status: run.Status, CurrentStep: run.CurrentStep,
		Epoch: run.Epoch, StopReason: run.StopReason, ErrorCode: errCode, ErrorMessage: run.ErrorMessage,
		UsageTotal: run.UsageTotal.Clone(),
	})
}

func formatContextExhaustedMessage(err error) string {
	var ce *ContextExhaustedError
	if errors.As(err, &ce) && ce != nil {
		return ce.Error()
	}
	msg := strings.TrimSpace(errString(err))
	if idx := strings.Index(msg, ErrorCodeContextExhausted); idx >= 0 {
		return msg[idx:]
	}
	if msg == "" {
		return ErrorCodeContextExhausted
	}
	return ErrorCodeContextExhausted + ": " + msg
}

func (r *Runtime) publishMessageAppended(m store.StoredMessage) {
	content := m.Content
	if content == nil {
		content = []model.ContentBlock{}
	}
	r.publishJSON(EventMessageAppended, m.SessionID, m.RunID, m.StepNo, MessageEventData{
		MessageID: m.ID, SessionID: m.SessionID, Seq: m.Seq, RunID: m.RunID, StepNo: m.StepNo,
		Role: m.Role, Content: content, Provider: m.Provider, WireAPI: m.WireAPI, Model: m.Model,
		ThinkingLevel: m.ThinkingLevel, StopReason: m.StopReason, ErrorMessage: m.ErrorMessage,
		Usage: m.Usage.Clone(), Cost: m.Cost.Clone(), Metadata: normalizeMessageMetadata(m.Metadata),
	})
}

func normalizeMessageMetadata(raw json.RawMessage) json.RawMessage {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		return append(json.RawMessage(nil), trimmed...)
	}
	return json.RawMessage("{}")
}

func applySteerThinking(opts *RunExecOptions, steers []SteerInput) {
	if opts == nil {
		return
	}
	for _, s := range steers {
		if s.ThinkingLevel != "" && s.ThinkingLevel.IsValid() {
			opts.DesiredThinking = s.ThinkingLevel
		}
	}
}

func (r *Runtime) publishJSON(evType EventType, sessionID, runID string, stepNo int, payload any) {
	if r.events == nil {
		return
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_, _ = r.events.Publish(Event{
		Type: evType, SessionID: sessionID, RunID: runID, StepNo: stepNo, Data: data,
	})
}

func drainSteers(fn func() []SteerInput) []SteerInput {
	if fn == nil {
		return nil
	}
	return fn()
}

func steerContentBlocks(s SteerInput) []model.ContentBlock {
	if len(s.Blocks) > 0 {
		out := make([]model.ContentBlock, len(s.Blocks))
		for i := range s.Blocks {
			out[i] = s.Blocks[i].Clone()
		}
		return out
	}
	if s.Text != "" {
		return []model.ContentBlock{{Type: model.BlockTypeText, Text: s.Text}}
	}
	return nil
}

func assistantStoredMsg(run store.Run, stepNo int, res StreamStepResult) store.StoredMessage {
	m := res.Message.Clone()
	msg := store.StoredMessage{
		SessionID: run.SessionID, RunID: run.ID, StepNo: stepNo, Role: model.RoleAssistant,
		Content: m.Content, Provider: m.Provider, WireAPI: m.WireAPI, Model: m.Model,
		ThinkingLevel: m.ThinkingLevel, StopReason: m.StopReason, ErrorMessage: m.ErrorMessage,
		Usage: m.Usage, Cost: res.Cost.Clone(),
	}
	if res.TTFTMs != nil {
		msg.Metadata = mergeMessageMetadataInt64(msg.Metadata, MessageMetadataKeyTTFTMs, *res.TTFTMs)
	}
	return msg
}

func mergeMessageMetadataInt64(existing json.RawMessage, key string, value int64) json.RawMessage {
	obj := make(map[string]json.RawMessage)
	if trimmed := bytes.TrimSpace(existing); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		_ = json.Unmarshal(trimmed, &obj)
	}
	rawVal, err := json.Marshal(value)
	if err != nil {
		return existing
	}
	obj[key] = rawVal
	out, err := json.Marshal(obj)
	if err != nil {
		return existing
	}
	return out
}

func extractToolUseBlocks(blocks []model.ContentBlock) []model.ContentBlock {
	var uses []model.ContentBlock
	for i := range blocks {
		if blocks[i].Type == model.BlockTypeToolUse {
			uses = append(uses, blocks[i].Clone())
		}
	}
	return uses
}

func (r *Runtime) abortPersistTimeout() time.Duration {
	if r != nil && r.terminalPersistTimeout > 0 {
		return r.terminalPersistTimeout
	}
	return defaultTerminalPersistTimeout
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
