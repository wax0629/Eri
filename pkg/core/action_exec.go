package core

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const (
	invalidArgsSentinelKey = "__eri_invalid_args__"
	maxInvalidArgsRawBytes = 4096
	maxResultSummaryBytes  = 512

	// DefaultInlineActionResultBytes is the max byte length stored inline in actions.result_content;
	// larger outputs are atomically written to <HomeDir>/blobs/<action_id>.txt and referenced via blob_path.
	DefaultInlineActionResultBytes = 64 << 10
	blobDirPerm                    = 0o700
	blobFilePerm                   = 0o600
)

var (
	// ErrInvalidActionConfig indicates an invalid ActionExecutorConfig (such as a nil Store).
	ErrInvalidActionConfig = errors.New("invalid action executor config")
	// ErrInvalidActionInput indicates malformed inputs passed to PrepareStepActions or ExecuteStepActions.
	ErrInvalidActionInput = errors.New("invalid action input")
)

// ActionEventData is the JSON payload emitted in EventActionUpdated events.
type ActionEventData struct {
	ActionID       string            `json:"action_id"`
	ActionIndex    int               `json:"action_index"`
	ToolUseID      string            `json:"tool_use_id"`
	ToolName       string            `json:"tool_name"`
	ResolvedTarget string            `json:"resolved_target,omitempty"`
	SideEffect     bool              `json:"side_effect"`
	State          store.ActionState `json:"state"`
	ResultSummary  string            `json:"result_summary,omitempty"`
	ErrorMessage   string            `json:"error_message,omitempty"`
	EditDiffRef    string            `json:"edit_diff_ref,omitempty"`
}

// ActionExecutorConfig configures an ActionExecutor.
type ActionExecutorConfig struct {
	// Store is required and persists per-action state transitions under run epoch fencing.
	Store *store.Store
	// Tools is optional; when nil, all tool calls are treated as unregistered and blocked.
	Tools *Registry
	// Policies is an optional custom PolicyChain evaluated after the built-in profile guard.
	Policies *PolicyChain
	// Events is optional; when non-nil, EventActionUpdated is emitted best-effort after each
	// persisted TransitionActionState call (ErrEventBusClosed is ignored).
	Events *EventBus
	// FilterOpts optionally configures the built-in NewProfilePolicyHook guard.
	FilterOpts []FilterOption
	// BlobsDir overrides the directory where oversized action outputs (> InlineResultLimit)
	// are atomically written. Defaults to <dir(Store.Path())>/blobs when Store.Path() is set.
	BlobsDir string
	// InlineResultLimit sets the maximum byte length stored inline in actions.result_content.
	// Values <= 0 default to DefaultInlineActionResultBytes (64 KiB).
	InlineResultLimit int
}

// ActionExecutor prepares step actions, enforces pre-execution policy/profile/argument guards,
// and schedules read-only concurrency versus conservative serial execution for side-effecting steps.
type ActionExecutor struct {
	store       *store.Store
	tools       *Registry
	policies    *PolicyChain
	events      *EventBus
	blobsDir    string
	inlineLimit int
}

// NewActionExecutor validates cfg and constructs a concurrency-safe ActionExecutor.
func NewActionExecutor(cfg ActionExecutorConfig) (*ActionExecutor, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("%w: store is required", ErrInvalidActionConfig)
	}
	policies := NewPolicyChain(NewProfilePolicyHook(cfg.FilterOpts...))
	if cfg.Policies != nil && cfg.Policies.Len() > 0 {
		policies = policies.Append(cfg.Policies)
	}
	blobsDir := strings.TrimSpace(cfg.BlobsDir)
	if blobsDir == "" && cfg.Store.Path() != "" {
		blobsDir = filepath.Join(filepath.Dir(cfg.Store.Path()), "blobs")
	}
	inlineLimit := cfg.InlineResultLimit
	if inlineLimit <= 0 {
		inlineLimit = DefaultInlineActionResultBytes
	}
	return &ActionExecutor{
		store: cfg.Store, tools: cfg.Tools, policies: policies, events: cfg.Events,
		blobsDir: blobsDir, inlineLimit: inlineLimit,
	}, nil
}

// PrepareStepActions resolves conservative per-action metadata and normalizes arguments
// into valid JSON objects suitable for store.CommitAssistantStepActions.
//
// Invariant #5 §3.2 #2: Action.SideEffect is false only when the tool is registered,
// arguments are a valid JSON object, ResolveCallMetadata succeeds, and meta.SideEffect.IsReadOnly().
func (e *ActionExecutor) PrepareStepActions(ctx context.Context, run store.Run, stepNo int, toolUses []model.ContentBlock) ([]store.Action, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if stepNo < 0 {
		return nil, fmt.Errorf("%w: negative step_no %d", ErrInvalidActionInput, stepNo)
	}
	actions := make([]store.Action, 0, len(toolUses))
	for i, blk := range toolUses {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if blk.Type != model.BlockTypeToolUse {
			return nil, fmt.Errorf("%w: block[%d] type %q is not %q", ErrInvalidActionInput, i, blk.Type, model.BlockTypeToolUse)
		}
		if blk.ToolUseID == "" || blk.ToolName == "" {
			return nil, fmt.Errorf("%w: block[%d] missing tool_use_id or tool_name", ErrInvalidActionInput, i)
		}

		argsJSON, invalidReason, argsOK := parseActionArgs(blk.ToolInput, false)
		if !argsOK {
			argsJSON = wrapInvalidArgs(blk.ToolInput, invalidReason)
		}

		resolvedTarget, sideEffect := "", true // Conservative default until proven read-only.
		if argsOK && e.tools != nil {
			if t, ok := e.tools.Get(blk.ToolName); ok {
				call := Call{
					ToolUseID: blk.ToolUseID, ToolName: blk.ToolName, Input: bytes.Clone(argsJSON),
					SessionID: run.SessionID, RunID: run.ID, StepNo: stepNo,
				}
				meta, err := ResolveCallMetadata(ctx, t, call)
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, ctxErr
				}
				resolvedTarget = meta.ResolvedTarget
				if err == nil && meta.SideEffect.IsReadOnly() {
					sideEffect = false
				}
			}
		}

		actions = append(actions, store.Action{
			RunID: run.ID, SessionID: run.SessionID, StepNo: stepNo, ActionIndex: i,
			ToolUseID: blk.ToolUseID, ToolName: blk.ToolName, ResolvedTarget: resolvedTarget,
			ArgsJSON: argsJSON, SideEffect: sideEffect, State: store.ActionStatePending,
		})
	}
	return actions, nil
}

type plannedAction struct {
	slot       int
	action     store.Action
	tool       Tool
	call       Call
	sideEffect bool
}

// ExecuteStepActions evaluates pre-execution guards for every pending action in the step,
// marks blocked actions as BLOCKED without calling Tool.Execute, and runs all allowed
// actions concurrently only when every allowed action is strictly read-only.
//
// Callers must pass only ActionStatePending actions; interrupted running actions must be
// reconciled by crash recovery rather than re-submitted here. In-flight cancellation of
// blocking Tool.Execute calls is driven by ctx (the caller's run context), while run.Epoch
// acts as the durable write fence rejecting stale state transitions and canceling concurrent
// sibling goroutines once observed.
//
// Returned tool_result ContentBlocks match len(actions) and are strictly ordered by ActionIndex.
func (e *ActionExecutor) ExecuteStepActions(ctx context.Context, run store.Run, actions []store.Action) ([]model.ContentBlock, error) {
	res, err := e.executeStepActions(ctx, run, actions, waitExecDisallowSync)
	if err != nil {
		return nil, err
	}
	return res.blocks, nil
}

type waitExecMode uint8

const (
	waitExecDisallowSync waitExecMode = iota
	waitExecAllow
	waitExecDisallowMultiple
	waitExecDisallowRecovery
)

func (m waitExecMode) notSuspendedReason() string {
	switch m {
	case waitExecDisallowMultiple:
		return "only one background task wait may suspend a step; task is still running"
	case waitExecDisallowRecovery:
		return "run suspension is unavailable during crash recovery; task is still running"
	default:
		return "run suspension is unavailable in synchronous ExecuteRun; task is still running"
	}
}

func (e *ActionExecutor) executeStepActions(ctx context.Context, run store.Run, actions []store.Action, mode waitExecMode) (loopStepExecResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return loopStepExecResult{}, err
	}
	if len(actions) == 0 {
		return loopStepExecResult{blocks: []model.ContentBlock{}}, nil
	}
	ordered, err := orderAndValidateActions(run, actions)
	if err != nil {
		return loopStepExecResult{}, err
	}

	results := make([]model.ContentBlock, len(ordered))
	waits := make([]*waitActionSignal, len(ordered))
	planned := make([]plannedAction, 0, len(ordered))
	anySideEffect := false

	// Stage A: Per-action pre-execution validation and PolicyChain evaluation.
	for slot, act := range ordered {
		if err := ctx.Err(); err != nil {
			return loopStepExecResult{}, err
		}
		item, blockReason, evalErr := e.evaluateAction(ctx, run, slot, act)
		if evalErr != nil {
			return loopStepExecResult{}, evalErr
		}
		if blockReason != "" {
			blk, err := e.blockAction(ctx, run, act, blockReason)
			if err != nil {
				return loopStepExecResult{}, err
			}
			results[slot] = blk
			continue
		}
		if item.sideEffect {
			anySideEffect = true
		}
		planned = append(planned, item)
	}
	if len(planned) == 0 {
		return loopStepExecResult{blocks: results}, nil
	}

	// Stage B: Strictly read-only multi-action steps run concurrently; any side-effect serializes.
	if !anySideEffect && len(planned) > 1 {
		if err := e.executeConcurrentActions(ctx, run, planned, results, waits, mode); err != nil {
			return loopStepExecResult{}, err
		}
	} else {
		hasPrimaryWait := false
		for _, item := range planned {
			itemMode := mode
			if mode == waitExecAllow && hasPrimaryWait {
				itemMode = waitExecDisallowMultiple
			}
			blk, sig, err := e.executeOneAction(ctx, run, item, itemMode)
			if err != nil {
				return loopStepExecResult{}, err
			}
			results[item.slot] = blk
			if sig != nil {
				waits[item.slot] = sig
				hasPrimaryWait = true
			}
		}
	}

	var primary *waitActionSignal
	for i := range waits {
		sig := waits[i]
		if sig == nil {
			continue
		}
		if primary == nil {
			primary = sig
			continue
		}
		// Only one wait action per step remains suspended; finalize any additional
		// concurrent read-only wait action with an explicit non-suspended result.
		if sig.leftRunning {
			degraded := buildWaitNotSuspendedResult(sig.taskID, sig.initialResult, waitExecDisallowMultiple.notSuspendedReason())
			blk, err := e.acceptActionResult(ctx, run, sig.action, degraded)
			if err != nil {
				return loopStepExecResult{}, err
			}
			results[sig.slot] = blk
		}
	}
	return loopStepExecResult{blocks: results, wait: primary}, nil
}

func orderAndValidateActions(run store.Run, actions []store.Action) ([]store.Action, error) {
	if run.ID == "" || run.Epoch <= 0 {
		return nil, fmt.Errorf("%w: run must have non-empty id and positive epoch", ErrInvalidActionInput)
	}
	ordered := slices.Clone(actions)
	slices.SortFunc(ordered, func(a, b store.Action) int { return cmp.Compare(a.ActionIndex, b.ActionIndex) })
	seenIDs := make(map[string]struct{}, len(ordered))
	stepNo := ordered[0].StepNo
	for i, act := range ordered {
		if act.ID == "" || act.ToolUseID == "" || act.ToolName == "" || act.ActionIndex < 0 || act.StepNo < 0 {
			return nil, fmt.Errorf("%w: action[%d] has invalid id, index, step, or tool identity", ErrInvalidActionInput, i)
		}
		if act.RunID != run.ID {
			return nil, fmt.Errorf("%w: action %s belongs to run %q, expected %q", ErrInvalidActionInput, act.ID, act.RunID, run.ID)
		}
		if act.StepNo != stepNo {
			return nil, fmt.Errorf("%w: action %s step_no %d differs from step_no %d", ErrInvalidActionInput, act.ID, act.StepNo, stepNo)
		}
		if act.State != store.ActionStatePending {
			return nil, fmt.Errorf("%w: action %s state %q is not %q", ErrInvalidActionInput, act.ID, act.State, store.ActionStatePending)
		}
		if _, dup := seenIDs[act.ID]; dup {
			return nil, fmt.Errorf("%w: duplicate action id %q", ErrInvalidActionInput, act.ID)
		}
		seenIDs[act.ID] = struct{}{}
		if i > 0 && ordered[i-1].ActionIndex == act.ActionIndex {
			return nil, fmt.Errorf("%w: duplicate action_index %d", ErrInvalidActionInput, act.ActionIndex)
		}
	}
	return ordered, nil
}

func (e *ActionExecutor) evaluateAction(ctx context.Context, run store.Run, slot int, act store.Action) (plannedAction, string, error) {
	compactedArgs, invalidReason, argsOK := parseActionArgs(act.ArgsJSON, true)
	if !argsOK {
		return plannedAction{}, invalidReason, nil
	}
	if e.tools == nil {
		return plannedAction{}, fmt.Sprintf("tool %q is not registered", act.ToolName), nil
	}
	t, ok := e.tools.Get(act.ToolName)
	def, defOK := e.tools.Definition(act.ToolName)
	if !ok || !defOK {
		return plannedAction{}, fmt.Sprintf("tool %q is not registered", act.ToolName), nil
	}

	call := Call{
		ToolUseID: act.ToolUseID, ToolName: act.ToolName, Input: bytes.Clone(compactedArgs),
		SessionID: cmp.Or(act.SessionID, run.SessionID), RunID: run.ID, ActionID: act.ID, StepNo: act.StepNo,
	}
	meta, err := ResolveCallMetadata(ctx, t, call)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return plannedAction{}, "", ctxErr
	}
	if err != nil {
		return plannedAction{}, fmt.Sprintf("tool %q metadata classification failed: %v", act.ToolName, err), nil
	}

	policyReq := PolicyRequest{
		Call:                call,
		Definition:          def,
		Profile:             ToolProfile(run.ToolProfile),
		ResolvedTarget:      cmp.Or(meta.ResolvedTarget, act.ResolvedTarget),
		EffectiveSideEffect: meta.SideEffect.Effective(),
	}
	decision, err := e.policies.Evaluate(ctx, policyReq)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return plannedAction{}, "", ctxErr
	}
	if err != nil {
		return plannedAction{}, fmt.Sprintf("policy evaluation failed: %v", err), nil
	}
	if !decision.IsAllowed() {
		return plannedAction{}, cmp.Or(strings.TrimSpace(decision.Reason), "denied by policy"), nil
	}

	// Fail closed if live classification escalated above the immutable read-only DB snapshot;
	// executing a mutating/unknown call under SideEffect=false would violate #5 §3.2 #2 on crash recovery.
	resolvedSE := policyReq.ResolvedSideEffect()
	if !act.SideEffect && !resolvedSE.IsReadOnly() {
		return plannedAction{}, fmt.Sprintf("tool %q side_effect escalated from read_only to %q after commit", act.ToolName, resolvedSE), nil
	}

	return plannedAction{
		slot: slot, action: act, tool: t, call: call,
		sideEffect: act.SideEffect,
	}, "", nil
}

func (e *ActionExecutor) blockAction(ctx context.Context, run store.Run, act store.Action, reason string) (model.ContentBlock, error) {
	fullReason := cmp.Or(reason, "denied by policy")
	errMsg := cmp.Or(summarizeOutput(fullReason), "denied by policy")
	params := store.TransitionActionParams{
		ActionID: act.ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateBlocked,
		ErrorMessage: errMsg, ResultIsError: true,
	}
	if err := e.attachRecoverableResult(&params, act.ID, fullReason); err != nil {
		return model.ContentBlock{}, err
	}
	updated, err := e.store.TransitionActionState(ctx, params)
	if err != nil {
		return model.ContentBlock{}, err
	}
	e.publishActionUpdated(updated)
	return Result{Output: fullReason, IsError: true}.ToContentBlock(act.ToolUseID, act.ToolName), nil
}

func (e *ActionExecutor) executeConcurrentActions(
	ctx context.Context,
	run store.Run,
	planned []plannedAction,
	results []model.ContentBlock,
	waits []*waitActionSignal,
	mode waitExecMode,
) error {
	execCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	recordErr := func(err error) {
		errMu.Lock()
		// Prefer a non-cancellation fatal error (e.g. ErrStaleEpoch) over sibling cancel cascades.
		if firstErr == nil || (ctx.Err() == nil && isContextErr(firstErr) && !isContextErr(err)) {
			firstErr = err
		}
		errMu.Unlock()
		cancel()
	}

	for _, item := range planned {
		wg.Add(1)
		go func(it plannedAction) {
			defer wg.Done()
			blk, sig, err := e.executeOneAction(execCtx, run, it, mode)
			if err != nil {
				recordErr(err)
				return
			}
			results[it.slot] = blk
			if waits != nil {
				waits[it.slot] = sig
			}
		}(item)
	}
	wg.Wait()
	return firstErr
}

// executeOneAction implements Stage C: pending -> running, Tool.Execute, and either
// running -> ACCEPTED or (when mode == waitExecAllow and WaitForTaskID is set) returning
// a waitActionSignal for durable suspension.
func (e *ActionExecutor) executeOneAction(ctx context.Context, run store.Run, item plannedAction, mode waitExecMode) (model.ContentBlock, *waitActionSignal, error) {
	if err := ctx.Err(); err != nil {
		return model.ContentBlock{}, nil, err
	}
	runningAct, err := e.store.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: item.action.ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
	})
	if err != nil {
		return model.ContentBlock{}, nil, err
	}
	e.publishActionUpdated(runningAct)

	res, execErr := item.tool.Execute(ctx, item.call.Clone())
	if ctxErr := ctx.Err(); ctxErr != nil {
		return model.ContentBlock{}, nil, ctxErr
	}
	if execErr != nil {
		res = Result{Output: execErr.Error(), IsError: true}
	}

	waitTaskID := res.ResolvedWaitForTaskID()
	if waitTaskID != "" && mode == waitExecAllow {
		resCopy := res.Clone()
		if resCopy.Metadata == nil {
			resCopy.Metadata = make(map[string]string, 1)
		}
		resCopy.Metadata[MetadataKeyWaitForTaskID] = waitTaskID

		// Keep read-only wait actions (such as task(action="wait")) in ActionStateRunning
		// while suspended so they transition to ACCEPTED with the real completion outcome.
		// Mutating tools that declare WaitForTaskID transition to ACCEPTED immediately so
		// an abort or crash never misclassifies their already-completed side effect as UNKNOWN.
		if !item.sideEffect {
			return resCopy.ToContentBlock(item.action.ToolUseID, item.action.ToolName), &waitActionSignal{
				slot:          item.slot,
				action:        runningAct,
				taskID:        waitTaskID,
				initialResult: resCopy,
				leftRunning:   true,
			}, nil
		}
		blk, accAct, err := e.acceptActionResultWithAction(ctx, run, runningAct, resCopy)
		if err != nil {
			return model.ContentBlock{}, nil, err
		}
		return blk, &waitActionSignal{
			slot:          item.slot,
			action:        accAct,
			taskID:        waitTaskID,
			initialResult: resCopy,
			leftRunning:   false,
		}, nil
	}

	if waitTaskID != "" {
		res = buildWaitNotSuspendedResult(waitTaskID, res, mode.notSuspendedReason())
	}
	blk, err := e.acceptActionResult(ctx, run, runningAct, res)
	if err != nil {
		return model.ContentBlock{}, nil, err
	}
	return blk, nil, nil
}

func (e *ActionExecutor) acceptActionResult(ctx context.Context, run store.Run, act store.Action, res Result) (model.ContentBlock, error) {
	blk, _, err := e.acceptActionResultWithAction(ctx, run, act, res)
	return blk, err
}

func (e *ActionExecutor) acceptActionResultWithAction(ctx context.Context, run store.Run, act store.Action, res Result) (model.ContentBlock, store.Action, error) {
	params := store.TransitionActionParams{
		ActionID: act.ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateAccepted,
		ResultIsError: res.IsError, ResultMedia: res.Media.Clone(),
		ResultMetadata: maps.Clone(res.Metadata), EditDiffRef: res.EditDiffRef,
	}
	if res.IsError {
		params.ErrorMessage = cmp.Or(summarizeOutput(res.Output), "tool returned error")
	} else {
		params.ResultSummary = summarizeOutput(res.Output)
	}
	if err := e.attachRecoverableResult(&params, act.ID, res.Output); err != nil {
		return model.ContentBlock{}, store.Action{}, err
	}
	acceptedAct, err := e.store.TransitionActionState(ctx, params)
	if err != nil {
		return model.ContentBlock{}, store.Action{}, err
	}
	e.publishActionUpdated(acceptedAct)
	return res.ToContentBlock(act.ToolUseID, act.ToolName), acceptedAct, nil
}

func (e *ActionExecutor) attachRecoverableResult(params *store.TransitionActionParams, actionID, output string) error {
	if len(output) <= e.inlineLimit {
		params.ResultContent = output
		params.BlobPath = ""
		return nil
	}
	if e.blobsDir == "" {
		return fmt.Errorf("%w: blobs directory is required to persist oversized action output (%d bytes)", ErrInvalidActionConfig, len(output))
	}
	relPath, err := writeActionBlobAtomic(e.blobsDir, actionID, output)
	if err != nil {
		return err
	}
	params.ResultContent = ""
	params.BlobPath = relPath
	return nil
}

func writeActionBlobAtomic(blobsDir, actionID, content string) (string, error) {
	if actionID == "" || strings.ContainsAny(actionID, `/\`) || actionID == "." || actionID == ".." {
		return "", fmt.Errorf("%w: invalid action id %q for blob storage", ErrInvalidActionInput, actionID)
	}
	if err := os.MkdirAll(blobsDir, blobDirPerm); err != nil {
		return "", fmt.Errorf("create blobs directory %s: %w", blobsDir, err)
	}
	fileName := actionID + ".txt"
	finalPath := filepath.Join(blobsDir, fileName)
	tmp, err := os.CreateTemp(blobsDir, ".blob-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp blob file: %w", err)
	}
	tmpPath := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(blobFilePerm); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("chmod temp blob file: %w", err)
	}
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write temp blob file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("sync temp blob file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temp blob file: %w", err)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return "", fmt.Errorf("rename blob file %s: %w", finalPath, err)
	}
	renamed = true
	return fileName, nil
}

// RebuildToolResultBlock reconstructs the canonical tool_result ContentBlock from a terminal
// persisted Action (ACCEPTED or BLOCKED), reading externalized blobs from blobsDir when BlobPath is set.
func RebuildToolResultBlock(act store.Action, blobsDir string) (model.ContentBlock, error) {
	if !act.State.IsTerminal() {
		return model.ContentBlock{}, fmt.Errorf("%w: cannot rebuild tool_result from non-terminal action %s (state=%q)", ErrInvalidActionInput, act.ID, act.State)
	}
	if act.ToolUseID == "" || act.ToolName == "" {
		return model.ContentBlock{}, fmt.Errorf("%w: action %s missing tool identity", ErrInvalidActionInput, act.ID)
	}
	output := act.ResultContent
	if act.BlobPath != "" {
		if blobsDir == "" {
			return model.ContentBlock{}, fmt.Errorf("%w: blobs directory is required to read blob %q", ErrInvalidActionInput, act.BlobPath)
		}
		if filepath.IsAbs(act.BlobPath) || filepath.Base(act.BlobPath) != act.BlobPath || act.BlobPath == "." || act.BlobPath == ".." {
			return model.ContentBlock{}, fmt.Errorf("%w: unsafe action blob path %q", ErrInvalidActionInput, act.BlobPath)
		}
		raw, err := readActionBlob(blobsDir, act.BlobPath)
		if err != nil {
			return model.ContentBlock{}, fmt.Errorf("read action blob %q: %w", act.BlobPath, err)
		}
		output = string(raw)
	} else if output == "" {
		if act.ResultIsError {
			output = act.ErrorMessage
		} else {
			output = act.ResultSummary
		}
	}
	res := Result{
		Output:      output,
		IsError:     act.ResultIsError || act.State == store.ActionStateBlocked,
		EditDiffRef: act.EditDiffRef,
		Media:       act.ResultMedia.Clone(),
		Metadata:    maps.Clone(act.ResultMetadata),
	}
	return res.ToContentBlock(act.ToolUseID, act.ToolName), nil
}

func readActionBlob(blobsDir, relPath string) ([]byte, error) {
	root, err := os.OpenRoot(blobsDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(relPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
}

func (e *ActionExecutor) publishActionUpdated(act store.Action) {
	if e.events == nil {
		return
	}
	data, err := json.Marshal(ActionEventData{
		ActionID: act.ID, ActionIndex: act.ActionIndex, ToolUseID: act.ToolUseID, ToolName: act.ToolName,
		ResolvedTarget: act.ResolvedTarget, SideEffect: act.SideEffect, State: act.State,
		ResultSummary: act.ResultSummary, ErrorMessage: act.ErrorMessage, EditDiffRef: act.EditDiffRef,
	})
	if err != nil {
		return
	}
	// Best-effort notification after durable DB commit; ignore ErrEventBusClosed during shutdown.
	_, _ = e.events.Publish(Event{
		Type: EventActionUpdated, SessionID: act.SessionID, RunID: act.RunID, StepNo: act.StepNo, Data: data,
	})
}

type invalidArgsEnvelope struct {
	Invalid bool   `json:"__eri_invalid_args__"`
	Reason  string `json:"reason,omitempty"`
	Raw     string `json:"raw,omitempty"`
}

func parseActionArgs(raw json.RawMessage, trustEnvelopeReason bool) (json.RawMessage, string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return json.RawMessage("{}"), "", true
	}
	if !utf8.Valid(trimmed) {
		return nil, "invalid tool arguments: invalid UTF-8", false
	}
	var buf bytes.Buffer
	buf.Grow(len(trimmed))
	if err := json.Compact(&buf, trimmed); err != nil {
		return nil, "invalid tool arguments: malformed JSON", false
	}
	compacted := json.RawMessage(buf.Bytes())
	if compacted[0] != '{' {
		return nil, "invalid tool arguments: expected JSON object", false
	}
	if reason, bad := extractInvalidArgsReason(compacted, trustEnvelopeReason); bad {
		return nil, reason, false
	}
	return compacted, "", true
}

func wrapInvalidArgs(raw []byte, reason string) json.RawMessage {
	encoded, err := json.Marshal(invalidArgsEnvelope{
		Invalid: true, Reason: reason, Raw: truncateUTF8(string(raw), maxInvalidArgsRawBytes),
	})
	if err != nil {
		return json.RawMessage(`{"__eri_invalid_args__":true,"reason":"invalid tool arguments"}`)
	}
	return json.RawMessage(encoded)
}

func extractInvalidArgsReason(raw []byte, trustReason bool) (string, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", false
	}
	rawFlag, ok := obj[invalidArgsSentinelKey]
	if !ok {
		return "", false
	}
	var invalid bool
	if err := json.Unmarshal(rawFlag, &invalid); err != nil || !invalid {
		return "", false
	}
	if !trustReason {
		return "invalid tool arguments: reserved sentinel key", true
	}
	var reason string
	if rawReason, ok := obj["reason"]; ok {
		_ = json.Unmarshal(rawReason, &reason)
	}
	return cmp.Or(strings.TrimSpace(reason), "invalid tool arguments"), true
}

func summarizeOutput(output string) string {
	trimmed := strings.TrimSpace(output)
	if len(trimmed) <= maxResultSummaryBytes {
		return trimmed
	}
	return truncateUTF8(trimmed, maxResultSummaryBytes-3) + "..."
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func isContextErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
