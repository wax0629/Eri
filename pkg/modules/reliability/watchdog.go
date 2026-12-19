package reliability

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const (
	// DefaultWatchdogStallThreshold is the default number of consecutive non-progressing
	// action steps before Watchdog injects a Stage 1 Layer 4 soft-correction prompt.
	DefaultWatchdogStallThreshold = 3

	wdMaxTrackedRuns         = 1024
	wdMaxRetiredRuns         = 64
	wdMaxSeenOutcomes        = 256
	wdMaxProgressMilestones  = 8
	wdMaxErrorExcerptRunes   = 160
	wdMaxActionLabelRunes    = 72
	wdMaxStepLabels          = 3
	wdSoftResetReadOnlySteps = 2
)

// ErrInvalidWatchdogConfig indicates an invalid WatchdogConfig passed to NewWatchdog.
var ErrInvalidWatchdogConfig = errors.New("invalid watchdog config")

// WatchdogUnknownCostPolicy defines how Watchdog enforces MaxBudgetUSD when Run.UsageTotal
// reports CostStatusUnknown (Issue #5 §3.2 Invariant #6: unknown cost must never be treated as $0).
type WatchdogUnknownCostPolicy string

const (
	// WatchdogUnknownCostHalt halts the Run whenever MaxBudgetUSD > 0 and Run.UsageTotal has
	// CostStatusUnknown (fail-closed strict budget enforcement).
	WatchdogUnknownCostHalt WatchdogUnknownCostPolicy = "halt"

	// WatchdogUnknownCostWarn injects a Layer 4 budget limitation notice whenever MaxBudgetUSD > 0
	// and Run.UsageTotal has CostStatusUnknown, while still halting immediately if
	// KnownCostUSD >= MaxBudgetUSD.
	WatchdogUnknownCostWarn WatchdogUnknownCostPolicy = "warn"
)

// IsValid reports whether p is a supported WatchdogUnknownCostPolicy value.
func (p WatchdogUnknownCostPolicy) IsValid() bool {
	return p == WatchdogUnknownCostHalt || p == WatchdogUnknownCostWarn
}

// WatchdogConfig configures a progress-aware Watchdog core.LoopHook.
type WatchdogConfig struct {
	// Store is required to inspect persisted Run actions on each step.
	Store *store.Store

	// StallThreshold is the number of consecutive non-progressing action steps before
	// injecting a Stage 1 soft-correction prompt. Zero defaults to DefaultWatchdogStallThreshold (3).
	// Must be 0 or >= 2.
	StallThreshold int

	// PostCorrectionThreshold is the number of consecutive non-progressing action steps after
	// a Stage 1 soft correction before triggering the Stage 2 circuit breaker (HaltDecision).
	// Zero defaults to StallThreshold. Must be >= 0.
	PostCorrectionThreshold int

	// MaxSteps is an optional explicit step limit (> 0 enables). When StepNo > MaxSteps,
	// BeforeStep halts the Run. Zero disables the explicit Watchdog step limit.
	MaxSteps int

	// MaxBudgetUSD is an optional explicit USD spend limit (> 0 enables).
	// Zero disables the budget guardrail. Negative, NaN, or Inf values are rejected.
	MaxBudgetUSD float64

	// UnknownCostPolicy controls budget enforcement when MaxBudgetUSD > 0 and Run.UsageTotal
	// has CostStatusUnknown. Empty defaults to WatchdogUnknownCostHalt.
	UnknownCostPolicy WatchdogUnknownCostPolicy
}

// Watchdog implements core.LoopHook with progress-aware stall detection, two-stage
// intervention (Layer 4 soft correction followed by circuit-breaker halt), and explicit
// MaxSteps / MaxBudgetUSD guardrails that strictly obey Issue #5 §3.2 Invariant #6.
//
// Watchdog is safe for concurrent use across multiple Runs. When composing multiple
// core.LoopHook instances (such as CompletionChecker and Watchdog), register Watchdog
// after hooks that may continue a Run from BeforeRunEnd; Watchdog also preserves
// retired per-run state across continuations and boundary steers.
type Watchdog struct {
	store                   *store.Store
	stallThreshold          int
	postCorrectionThreshold int
	maxSteps                int
	maxBudgetUSD            float64
	unknownCostPolicy       WatchdogUnknownCostPolicy

	mu       sync.Mutex
	touchSeq uint64
	runs     map[string]*wdRunState
}

var (
	_ core.LoopHook        = (*Watchdog)(nil)
	_ core.PostContextHook = (*Watchdog)(nil)
)

type wdRunState struct {
	lastProcessedStep      int
	hasPrev                bool
	prevStep               wdStepSignal
	consecutiveSame        int
	noProgress             int
	softCorrected          bool
	postCorrectionSteps    int
	postCorrectionProgress int
	stallKind              string
	seenOutcomes           map[string]struct{}
	seenOrder              []string
	progressSteps          int
	progressMilestones     []string
	retired                bool
	lastTouch              uint64
}

type wdActionSignal struct {
	ToolName          string
	ArgsFingerprint   string
	ErrorSignature    string
	ProgressSignature string
	HasError          bool
	SideEffect        bool
	Label             string
	ErrorExcerpt      string
}

type wdStepSignal struct {
	StepNo            int
	ActionFingerprint string
	ErrorSignature    string
	ProgressSignature string
	HasError          bool
	HasSuccess        bool
	HasMutatingOK     bool
	SummaryLabel      string
	ErrorExcerpt      string
}

type wdBudgetOutcome int

const (
	wdBudgetOK wdBudgetOutcome = iota
	wdBudgetExceeded
	wdBudgetUnknownHalt
	wdBudgetUnknownWarn
)

type wdBudgetAssessment struct {
	outcome      wdBudgetOutcome
	isUnknown    bool
	spentUSD     float64
	remainingUSD float64
	knownSubUSD  float64
	unknownCount int
	costStatus   model.CostStatus
	message      string
}

var (
	wdReDurationHeader   = regexp.MustCompile(`(?im)^(duration_ms\s*:\s*)\d+`)
	wdReBlobActionHeader = regexp.MustCompile(`(?im)^(blob_action_id\s*:\s*)\S+`)
	wdReEditDiffHeader   = regexp.MustCompile(`(?im)^(edit_diff_ref\s*:\s*)\S+`)
	wdReTimestamp        = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b`)
	wdReElapsedDuration  = regexp.MustCompile(`\(\d+(?:\.\d+)?s\)|\b\d+\.\d+s\b|\b\d+(?:\.\d+)?(?:ms|µs|us|ns)\b`)
	wdReMultiSpace       = regexp.MustCompile(`[ \t]+`)
)

// NewWatchdog validates cfg and constructs a concurrency-safe Watchdog LoopHook.
func NewWatchdog(cfg WatchdogConfig) (*Watchdog, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("%w: store is required", ErrInvalidWatchdogConfig)
	}
	if cfg.StallThreshold < 0 || cfg.StallThreshold == 1 {
		return nil, fmt.Errorf("%w: stall threshold must be 0 (default %d) or >= 2, got %d", ErrInvalidWatchdogConfig, DefaultWatchdogStallThreshold, cfg.StallThreshold)
	}
	if cfg.PostCorrectionThreshold < 0 {
		return nil, fmt.Errorf("%w: post-correction threshold must be >= 0, got %d", ErrInvalidWatchdogConfig, cfg.PostCorrectionThreshold)
	}
	if cfg.MaxSteps < 0 {
		return nil, fmt.Errorf("%w: max steps must be >= 0, got %d", ErrInvalidWatchdogConfig, cfg.MaxSteps)
	}
	if math.IsNaN(cfg.MaxBudgetUSD) || math.IsInf(cfg.MaxBudgetUSD, 0) || cfg.MaxBudgetUSD < 0 {
		return nil, fmt.Errorf("%w: max budget USD must be finite and >= 0, got %v", ErrInvalidWatchdogConfig, cfg.MaxBudgetUSD)
	}

	policy := cfg.UnknownCostPolicy
	if policy == "" {
		policy = WatchdogUnknownCostHalt
	}
	if !policy.IsValid() {
		return nil, fmt.Errorf("%w: unsupported unknown cost policy %q", ErrInvalidWatchdogConfig, cfg.UnknownCostPolicy)
	}

	stallThreshold := cfg.StallThreshold
	if stallThreshold == 0 {
		stallThreshold = DefaultWatchdogStallThreshold
	}
	postThreshold := cfg.PostCorrectionThreshold
	if postThreshold == 0 {
		postThreshold = stallThreshold
	}

	return &Watchdog{
		store:                   cfg.Store,
		stallThreshold:          stallThreshold,
		postCorrectionThreshold: postThreshold,
		maxSteps:                cfg.MaxSteps,
		maxBudgetUSD:            cfg.MaxBudgetUSD,
		unknownCostPolicy:       policy,
		runs:                    make(map[string]*wdRunState),
	}, nil
}

// BeforeStep enforces explicit MaxSteps / MaxBudgetUSD guardrails and runs progress-aware
// stall detection against persisted actions for info.Run.
func (w *Watchdog) BeforeStep(ctx context.Context, info core.StepHookContext) (core.LoopDecision, error) {
	if w == nil || w.store == nil {
		return core.LoopDecision{}, fmt.Errorf("%w: watchdog is not initialized", ErrInvalidWatchdogConfig)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return core.LoopDecision{}, err
	}

	budget := wdInspectBudget(info.Run.UsageTotal, w.maxBudgetUSD, w.unknownCostPolicy)

	// 1. Explicit MaxSteps hard guardrail.
	if w.maxSteps > 0 && info.StepNo > w.maxSteps {
		progressSummary := w.wdTakeProgressSummaryAndForget(info.Run.ID)
		reason := wdBuildMaxStepsHaltReason(info.StepNo, w.maxSteps, budget, w.maxBudgetUSD, progressSummary)
		return core.HaltDecision(reason), nil
	}

	// 2. Explicit MaxBudgetUSD hard guardrail (strictly honoring Issue #5 §3.2 Invariant #6).
	switch budget.outcome {
	case wdBudgetExceeded, wdBudgetUnknownHalt:
		progressSummary := w.wdTakeProgressSummaryAndForget(info.Run.ID)
		reason := budget.message
		if progressSummary != "" {
			reason = reason + "; " + progressSummary
		}
		return core.HaltDecision(reason), nil
	}

	// 3. Read persisted actions outside the mutex so concurrent Runs never block each other on SQLite I/O,
	// pre-filtering steps already folded for this Run to avoid O(N^2) work on long tasks.
	var (
		stallDecision core.LoopDecision
		hasStallDec   bool
	)
	if info.Run.ID != "" {
		actions, err := w.store.ListActionsByRun(ctx, info.Run.ID)
		if err != nil {
			return core.LoopDecision{}, fmt.Errorf("watchdog list actions for run %s: %w", info.Run.ID, err)
		}
		afterStep := w.wdLastProcessedStep(info.Run.ID)
		stepSignals := wdBuildStepSignals(actions, afterStep, info.StepNo)
		var needFullRebuild bool
		stallDecision, hasStallDec, needFullRebuild = w.wdEvaluateRunStall(info, stepSignals, afterStep, budget)
		if needFullRebuild {
			stepSignals = wdBuildStepSignals(actions, 0, info.StepNo)
			stallDecision, hasStallDec, _ = w.wdEvaluateRunStall(info, stepSignals, 0, budget)
		}
	}

	if hasStallDec {
		if stallDecision.Kind == core.LoopDecisionHalt {
			return stallDecision, nil
		}
		if stallDecision.Kind == core.LoopDecisionContinueWithPrompt {
			// Stage 1 soft-correction prompt already includes the budget headroom/unknown-cost
			// notice when MaxBudgetUSD > 0, so avoid duplicating budget.message.
			return stallDecision, nil
		}
	}

	if budget.outcome == wdBudgetUnknownWarn {
		return core.ContinueWithPromptDecision(budget.message), nil
	}
	return core.ProceedDecision(), nil
}

// AfterContextBuild enforces MaxBudgetUSD and UnknownCostPolicy after auxiliary
// context-building calls (such as compaction summaries) update Run.UsageTotal,
// without re-running stateful stall detection.
func (w *Watchdog) AfterContextBuild(ctx context.Context, info core.StepHookContext) (core.LoopDecision, error) {
	if w == nil || w.maxBudgetUSD <= 0 {
		return core.ProceedDecision(), nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return core.LoopDecision{}, err
		}
	}
	budget := wdInspectBudget(info.Run.UsageTotal, w.maxBudgetUSD, w.unknownCostPolicy)
	switch budget.outcome {
	case wdBudgetExceeded, wdBudgetUnknownHalt:
		progressSummary := w.wdTakeProgressSummaryAndForget(info.Run.ID)
		reason := budget.message
		if progressSummary != "" {
			reason = reason + "; " + progressSummary
		}
		return core.HaltDecision(reason), nil
	case wdBudgetUnknownWarn:
		return core.ContinueWithPromptDecision(budget.message), nil
	default:
		return core.ProceedDecision(), nil
	}
}

// BeforeRunEnd marks per-run tracking state as retired (excluded from active TrackedRuns
// and prioritized for bounded eviction) while allowing seamless continuation if another
// LoopHook or boundary Steer keeps the same Run alive, and allows the Run to finalize.
func (w *Watchdog) BeforeRunEnd(ctx context.Context, info core.RunEndHookContext) (core.LoopDecision, error) {
	if w == nil {
		return core.ProceedDecision(), nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return core.LoopDecision{}, err
		}
	}
	w.wdRetireRun(info.Run.ID)
	return core.ProceedDecision(), nil
}

// ForgetRun removes in-memory tracking state for runID, if present.
func (w *Watchdog) ForgetRun(runID string) {
	if w == nil || runID == "" {
		return
	}
	w.mu.Lock()
	delete(w.runs, runID)
	w.mu.Unlock()
}

// TrackedRuns returns the number of active (non-retired) Runs currently tracked in memory by Watchdog.
func (w *Watchdog) TrackedRuns() int {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	n := 0
	for _, st := range w.runs {
		if !st.retired {
			n++
		}
	}
	w.mu.Unlock()
	return n
}

// Close clears all tracked Run state from memory. It is safe to call multiple times.
func (w *Watchdog) Close(_ context.Context) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	clear(w.runs)
	w.mu.Unlock()
	return nil
}

func (w *Watchdog) wdTakeProgressSummaryAndForget(runID string) string {
	if runID == "" {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	st, ok := w.runs[runID]
	if !ok {
		return ""
	}
	summary := wdFormatProgressSummary(st.progressSteps, st.progressMilestones)
	delete(w.runs, runID)
	return summary
}

func (w *Watchdog) wdLastProcessedStep(runID string) int {
	if runID == "" {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if st, ok := w.runs[runID]; ok {
		return st.lastProcessedStep
	}
	return 0
}

func (w *Watchdog) wdRetireRun(runID string) {
	if runID == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	st, ok := w.runs[runID]
	if !ok {
		return
	}
	st.retired = true
	w.touchSeq++
	st.lastTouch = w.touchSeq

	retiredCount := 0
	for _, entry := range w.runs {
		if entry.retired {
			retiredCount++
		}
	}
	for retiredCount > wdMaxRetiredRuns {
		if !wdEvictOldestRunLocked(w.runs, true) {
			break
		}
		retiredCount--
	}
}

func (w *Watchdog) wdEvaluateRunStall(
	info core.StepHookContext,
	steps []wdStepSignal,
	afterStep int,
	budget wdBudgetAssessment,
) (core.LoopDecision, bool, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	st := w.wdGetOrCreateRunLocked(info.Run.ID)
	if afterStep > 0 && st.lastProcessedStep < afterStep {
		// State was concurrently evicted or cleared between wdLastProcessedStep and here;
		// ask caller to rebuild signals from step 0 outside the mutex.
		return core.LoopDecision{}, false, true
	}

	newStepsProcessed := 0
	for i := range steps {
		sig := steps[i]
		if sig.StepNo <= st.lastProcessedStep {
			continue
		}
		wdFoldStep(st, sig)
		st.lastProcessedStep = sig.StepNo
		newStepsProcessed++
	}
	if newStepsProcessed == 0 {
		return core.LoopDecision{}, false, false
	}

	// Only evaluate stall decisions when the immediately preceding step actually produced
	// finalized actions. This avoids replaying stale stall prompts after zero-action steps
	// (such as text-only stop + boundary Steer or length continuation).
	if info.StepNo > 1 && st.lastProcessedStep != info.StepNo-1 {
		return core.LoopDecision{}, false, false
	}

	// Stage 2: soft correction already delivered; halt if follow-up window remains stalled.
	if st.softCorrected {
		if st.postCorrectionSteps >= w.postCorrectionThreshold {
			reason := wdBuildHaltReason(st, info, w.maxSteps, w.maxBudgetUSD, budget)
			delete(w.runs, info.Run.ID)
			return core.HaltDecision(reason), true, false
		}
		return core.LoopDecision{}, false, false
	}

	// Stage 1: first stall window reached; inject Layer 4 soft-correction prompt.
	effectiveStall := max(st.consecutiveSame, st.noProgress)
	if effectiveStall >= w.stallThreshold {
		st.softCorrected = true
		st.postCorrectionSteps = 0
		st.postCorrectionProgress = 0
		prompt := wdBuildSoftCorrectionPrompt(st, info, w.maxSteps, w.maxBudgetUSD, budget)
		return core.ContinueWithPromptDecision(prompt), true, false
	}

	return core.LoopDecision{}, false, false
}

func (w *Watchdog) wdGetOrCreateRunLocked(runID string) *wdRunState {
	w.touchSeq++
	if st, ok := w.runs[runID]; ok {
		st.retired = false
		st.lastTouch = w.touchSeq
		return st
	}
	if len(w.runs) >= wdMaxTrackedRuns {
		if !wdEvictOldestRunLocked(w.runs, true) {
			wdEvictOldestRunLocked(w.runs, false)
		}
	}
	st := &wdRunState{
		seenOutcomes: make(map[string]struct{}),
		lastTouch:    w.touchSeq,
	}
	w.runs[runID] = st
	return st
}

func wdEvictOldestRunLocked(runs map[string]*wdRunState, retiredOnly bool) bool {
	var (
		oldestID    string
		oldestTouch uint64
		found       bool
	)
	for id, st := range runs {
		if retiredOnly && !st.retired {
			continue
		}
		if !found || st.lastTouch < oldestTouch {
			oldestID = id
			oldestTouch = st.lastTouch
			found = true
		}
	}
	if !found {
		return false
	}
	delete(runs, oldestID)
	return true
}

func wdFoldStep(st *wdRunState, cur wdStepSignal) {
	outcomeKey := cur.ActionFingerprint + "|" + cur.ProgressSignature
	_, alreadySeen := st.seenOutcomes[outcomeKey]

	sameActionOutcome := st.hasPrev &&
		cur.ActionFingerprint == st.prevStep.ActionFingerprint &&
		cur.ProgressSignature == st.prevStep.ProgressSignature

	sameErrorNoProgress := st.hasPrev &&
		cur.HasError && !cur.HasSuccess &&
		st.prevStep.HasError &&
		cur.ErrorSignature != "" &&
		cur.ErrorSignature == st.prevStep.ErrorSignature

	switch {
	case sameActionOutcome:
		st.consecutiveSame++
		st.noProgress++
		if st.softCorrected {
			st.postCorrectionSteps++
			st.postCorrectionProgress = 0
		}
		st.stallKind = "repeated identical action with unchanged outcome"
	case sameErrorNoProgress:
		st.consecutiveSame++
		st.noProgress++
		if st.softCorrected {
			st.postCorrectionSteps++
			st.postCorrectionProgress = 0
		}
		st.stallKind = "repeated identical error without progress"
	case alreadySeen:
		st.consecutiveSame = 1
		st.noProgress++
		if st.softCorrected {
			st.postCorrectionSteps++
			st.postCorrectionProgress = 0
		}
		st.stallKind = "repeated previously observed action cycle without new progress"
	default:
		// Unseen outcome: reset immediate stall counters and record outcome.
		st.consecutiveSame = 1
		st.noProgress = 0
		st.stallKind = ""
		wdRecordSeenOutcome(st, outcomeKey)

		newErrorSignature := cur.HasError &&
			st.hasPrev && st.prevStep.HasError &&
			cur.ErrorSignature != "" &&
			cur.ErrorSignature != st.prevStep.ErrorSignature
		sameActionRecovered := st.hasPrev &&
			st.prevStep.HasError &&
			!cur.HasError && cur.HasSuccess &&
			cur.ActionFingerprint == st.prevStep.ActionFingerprint

		if st.softCorrected {
			// During soft correction, do not penalize unseen diagnostic reads, but only clear
			// softCorrected upon substantive breakthrough (successful mutating action, same
			// failing action recovering, new error signature) or sustained new read-only steps.
			if cur.HasMutatingOK || sameActionRecovered || newErrorSignature {
				st.softCorrected = false
				st.postCorrectionSteps = 0
				st.postCorrectionProgress = 0
			} else {
				st.postCorrectionProgress++
				if st.postCorrectionProgress >= wdSoftResetReadOnlySteps {
					st.softCorrected = false
					st.postCorrectionSteps = 0
					st.postCorrectionProgress = 0
				}
			}
		} else {
			st.postCorrectionSteps = 0
			st.postCorrectionProgress = 0
		}

		if cur.HasSuccess || newErrorSignature {
			wdRecordProgress(st, cur.SummaryLabel)
		}
	}

	st.prevStep = cur
	st.hasPrev = true
}

func wdRecordSeenOutcome(st *wdRunState, key string) {
	if _, exists := st.seenOutcomes[key]; exists {
		return
	}
	if len(st.seenOrder) >= wdMaxSeenOutcomes {
		oldest := st.seenOrder[0]
		st.seenOrder = st.seenOrder[1:]
		delete(st.seenOutcomes, oldest)
	}
	st.seenOutcomes[key] = struct{}{}
	st.seenOrder = append(st.seenOrder, key)
}

func wdRecordProgress(st *wdRunState, label string) {
	st.progressSteps++
	if label == "" {
		return
	}
	if len(st.progressMilestones) >= wdMaxProgressMilestones {
		st.progressMilestones = append(st.progressMilestones[1:], label)
		return
	}
	st.progressMilestones = append(st.progressMilestones, label)
}

func wdInspectBudget(usage model.UsageSummary, maxBudgetUSD float64, policy WatchdogUnknownCostPolicy) wdBudgetAssessment {
	if maxBudgetUSD <= 0 {
		return wdBudgetAssessment{outcome: wdBudgetOK}
	}

	// Canonical empty identity (0 model calls made yet and not explicitly marked unknown).
	isEmptyIdentity := usage.CallCount == 0 &&
		usage.UnknownCostCount == 0 &&
		usage.KnownCostUSD == 0 &&
		((usage.Cost.Status == "" && usage.Cost.CostUSD == nil) ||
			(usage.Cost.Status == model.CostStatusExact && usage.Cost.CostUSD != nil && *usage.Cost.CostUSD == 0))
	if isEmptyIdentity {
		return wdBudgetAssessment{
			outcome:      wdBudgetOK,
			spentUSD:     0,
			remainingUSD: maxBudgetUSD,
			costStatus:   model.CostStatusExact,
		}
	}

	isUnknown := usage.Cost.Status == model.CostStatusUnknown ||
		usage.Cost.CostUSD == nil ||
		!usage.Cost.IsValid() ||
		!wdIsFiniteNonNeg(usage.KnownCostUSD) ||
		usage.UnknownCostCount > 0

	if isUnknown {
		unknownCount := usage.UnknownCostCount
		if unknownCount <= 0 {
			unknownCount = 1
		}
		if !wdIsFiniteNonNeg(usage.KnownCostUSD) {
			return wdBudgetAssessment{
				outcome:      wdBudgetUnknownHalt,
				isUnknown:    true,
				unknownCount: unknownCount,
				costStatus:   model.CostStatusUnknown,
				message:      fmt.Sprintf("watchdog budget guardrail: cannot verify MaxBudgetUSD ($%.4f) because run cost is unknown with invalid known_cost_usd (status=unknown, cost_usd=null, unknown_cost_count=%d)", maxBudgetUSD, unknownCount),
			}
		}
		if usage.KnownCostUSD >= maxBudgetUSD {
			return wdBudgetAssessment{
				outcome:      wdBudgetExceeded,
				isUnknown:    true,
				knownSubUSD:  usage.KnownCostUSD,
				unknownCount: unknownCount,
				costStatus:   model.CostStatusUnknown,
				message:      fmt.Sprintf("watchdog budget guardrail: explicit MaxBudgetUSD ($%.4f) exceeded by known cost subtotal $%.4f (status=unknown, cost_usd=null, unknown_cost_count=%d; unknown cost is not counted as $0)", maxBudgetUSD, usage.KnownCostUSD, unknownCount),
			}
		}
		if policy == WatchdogUnknownCostWarn {
			return wdBudgetAssessment{
				outcome:      wdBudgetUnknownWarn,
				isUnknown:    true,
				knownSubUSD:  usage.KnownCostUSD,
				unknownCount: unknownCount,
				costStatus:   model.CostStatusUnknown,
				message:      fmt.Sprintf("[Watchdog Budget Notice] Explicit MaxBudgetUSD ($%.4f) cannot be strictly verified because total run cost is unknown (status=unknown, cost_usd=null, known_cost_usd=$%.4f, unknown_cost_count=%d). Unknown cost is NOT $0; keep steps concise and avoid unnecessary calls.", maxBudgetUSD, usage.KnownCostUSD, unknownCount),
			}
		}
		return wdBudgetAssessment{
			outcome:      wdBudgetUnknownHalt,
			isUnknown:    true,
			knownSubUSD:  usage.KnownCostUSD,
			unknownCount: unknownCount,
			costStatus:   model.CostStatusUnknown,
			message:      fmt.Sprintf("watchdog budget guardrail: cannot verify explicit MaxBudgetUSD ($%.4f) because run cost is unknown (status=unknown, cost_usd=null, known_cost_usd=$%.4f, unknown_cost_count=%d; unknown cost is never treated as $0)", maxBudgetUSD, usage.KnownCostUSD, unknownCount),
		}
	}

	spent := *usage.Cost.CostUSD
	if spent >= maxBudgetUSD {
		return wdBudgetAssessment{
			outcome:    wdBudgetExceeded,
			spentUSD:   spent,
			costStatus: usage.Cost.Status,
			message:    fmt.Sprintf("watchdog budget guardrail: explicit MaxBudgetUSD ($%.4f) reached (spent=$%.4f, status=%s)", maxBudgetUSD, spent, usage.Cost.Status),
		}
	}

	return wdBudgetAssessment{
		outcome:      wdBudgetOK,
		spentUSD:     spent,
		remainingUSD: maxBudgetUSD - spent,
		costStatus:   usage.Cost.Status,
	}
}

func wdBuildStepSignals(actions []store.Action, afterStep, currentStepNo int) []wdStepSignal {
	if len(actions) == 0 {
		return nil
	}
	grouped := make(map[int][]store.Action)
	var stepNos []int
	for i := range actions {
		act := actions[i]
		if !wdIsFinalizedActionState(act.State) {
			continue
		}
		if afterStep > 0 && act.StepNo <= afterStep {
			continue
		}
		if currentStepNo > 0 && act.StepNo >= currentStepNo {
			continue
		}
		if _, ok := grouped[act.StepNo]; !ok {
			stepNos = append(stepNos, act.StepNo)
		}
		grouped[act.StepNo] = append(grouped[act.StepNo], act)
	}
	if len(stepNos) == 0 {
		return nil
	}
	slices.Sort(stepNos)

	signals := make([]wdStepSignal, 0, len(stepNos))
	for _, stepNo := range stepNos {
		stepActs := grouped[stepNo]
		slices.SortFunc(stepActs, func(a, b store.Action) int {
			return cmp.Compare(a.ActionIndex, b.ActionIndex)
		})

		actionParts := make([]string, 0, len(stepActs)*2)
		progressParts := make([]string, 0, len(stepActs))
		var errorParts []string
		var labels []string
		var firstErrExcerpt string
		hasErr := false
		hasSuccess := false
		hasMutatingOK := false

		for i := range stepActs {
			s := wdExtractActionSignal(stepActs[i])
			actionParts = append(actionParts, s.ToolName, s.ArgsFingerprint)
			progressParts = append(progressParts, s.ProgressSignature)
			labels = append(labels, s.Label)
			if s.HasError {
				hasErr = true
				errorParts = append(errorParts, s.ToolName, s.ErrorSignature)
				if firstErrExcerpt == "" && s.ErrorExcerpt != "" {
					firstErrExcerpt = s.ErrorExcerpt
				}
			} else if stepActs[i].State == store.ActionStateAccepted {
				hasSuccess = true
				if s.SideEffect {
					hasMutatingOK = true
				}
			}
		}

		errSig := ""
		if len(errorParts) > 0 {
			errSig = wdHashParts(errorParts...)
		}
		signals = append(signals, wdStepSignal{
			StepNo:            stepNo,
			ActionFingerprint: wdHashParts(actionParts...),
			ErrorSignature:    errSig,
			ProgressSignature: wdHashParts(progressParts...),
			HasError:          hasErr,
			HasSuccess:        hasSuccess,
			HasMutatingOK:     hasMutatingOK,
			SummaryLabel:      wdFormatStepLabel(labels),
			ErrorExcerpt:      firstErrExcerpt,
		})
	}
	return signals
}

func wdIsFinalizedActionState(state store.ActionState) bool {
	return state == store.ActionStateAccepted ||
		state == store.ActionStateBlocked ||
		state == store.ActionStateUnknown
}

func wdExtractActionSignal(act store.Action) wdActionSignal {
	toolName := strings.TrimSpace(act.ToolName)
	target := strings.TrimSpace(act.ResolvedTarget)
	canonArgs := wdCanonicalArgsJSON(act.ArgsJSON)
	argsFP := wdHashParts(toolName, target, canonArgs)

	isErr := act.ResultIsError ||
		act.State == store.ActionStateBlocked ||
		act.State == store.ActionStateUnknown ||
		strings.TrimSpace(act.ErrorMessage) != ""

	rawOutput := cmp.Or(act.ResultContent, act.ErrorMessage, act.ResultSummary)
	normOutput := wdNormalizeText(rawOutput)

	errSig := ""
	errExcerpt := ""
	if isErr {
		errSource := cmp.Or(act.ResultContent, act.ErrorMessage, act.ResultSummary, string(act.State))
		normErr := wdNormalizeText(errSource)
		errSig = wdHashParts(
			toolName,
			string(act.State),
			act.ResultMetadata["error_code"],
			act.ResultMetadata["exit_code"],
			normErr,
		)
		errExcerpt = wdExtractErrorExcerpt(errSource)
	}

	metaDigest := wdStableMetadataDigest(act.ResultMetadata)
	progressSig := wdHashParts(
		toolName,
		target,
		string(act.State),
		fmt.Sprintf("%t", isErr),
		metaDigest,
		errSig,
		normOutput,
	)

	return wdActionSignal{
		ToolName:          toolName,
		ArgsFingerprint:   argsFP,
		ErrorSignature:    errSig,
		ProgressSignature: progressSig,
		HasError:          isErr,
		SideEffect:        act.SideEffect,
		Label:             wdFormatActionLabel(toolName, target, canonArgs),
		ErrorExcerpt:      errExcerpt,
	}
}

func wdCanonicalArgsJSON(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "{}"
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return string(trimmed)
	}
	// Ensure no trailing garbage after the first JSON value.
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return string(trimmed)
	}
	canon, err := json.Marshal(parsed)
	if err != nil {
		return string(trimmed)
	}
	return string(canon)
}

func wdStableMetadataDigest(meta map[string]string) string {
	if len(meta) == 0 {
		return ""
	}
	keys := make([]string, 0, len(meta))
	for k := range meta {
		// Skip per-invocation volatile fields that do not represent semantic progress.
		if k == "duration_ms" || k == "blob_action_id" || k == "edit_diff_ref" {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return ""
	}
	slices.Sort(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(meta[k])
		b.WriteByte('\n')
	}
	return b.String()
}

func wdNormalizeText(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	norm := strings.ReplaceAll(s, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	norm = wdReDurationHeader.ReplaceAllString(norm, "${1}<N>")
	norm = wdReBlobActionHeader.ReplaceAllString(norm, "${1}<ID>")
	norm = wdReEditDiffHeader.ReplaceAllString(norm, "${1}<ID>")
	norm = wdReTimestamp.ReplaceAllString(norm, "")
	norm = wdReElapsedDuration.ReplaceAllString(norm, "")

	lines := strings.Split(norm, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		l := strings.TrimSpace(wdReMultiSpace.ReplaceAllString(line, " "))
		if l != "" {
			cleaned = append(cleaned, l)
		}
	}
	return strings.Join(cleaned, "\n")
}

func wdIsMetadataHeaderLine(lower string) bool {
	for _, prefix := range []string{
		"status:",
		"exit_code:",
		"backgrounded:",
		"daemon:",
		"duration_ms:",
		"cwd:",
		"target:",
		"task_id:",
		"output_offset:",
		"next_offset:",
		"total_bytes:",
		"truncated:",
		"blob_action_id:",
		"edit_diff_ref:",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func wdExtractErrorExcerpt(raw string) string {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	var picked []string
	for _, line := range lines {
		l := strings.TrimSpace(line)
		if l == "" || l == "---" {
			continue
		}
		if wdIsMetadataHeaderLine(strings.ToLower(l)) {
			continue
		}
		picked = append(picked, l)
		if len(picked) >= 2 {
			break
		}
	}
	if len(picked) == 0 {
		for _, line := range lines {
			if l := strings.TrimSpace(line); l != "" {
				picked = append(picked, l)
				break
			}
		}
	}
	return wdTruncateRunes(strings.Join(picked, " | "), wdMaxErrorExcerptRunes)
}

func wdFormatActionLabel(toolName, target, canonArgs string) string {
	name := cmp.Or(toolName, "tool")
	detail := target
	if detail == "" && canonArgs != "" && canonArgs != "{}" {
		detail = canonArgs
	}
	if detail == "" {
		return name
	}
	return name + "(" + wdTruncateRunes(detail, wdMaxActionLabelRunes) + ")"
}

func wdFormatStepLabel(labels []string) string {
	if len(labels) == 0 {
		return "step"
	}
	if len(labels) <= wdMaxStepLabels {
		return strings.Join(labels, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(labels[:wdMaxStepLabels], ", "), len(labels)-wdMaxStepLabels)
}

func wdBuildSoftCorrectionPrompt(
	st *wdRunState,
	info core.StepHookContext,
	explicitMaxSteps int,
	explicitMaxBudgetUSD float64,
	budget wdBudgetAssessment,
) string {
	repeatCount := max(st.consecutiveSame, st.noProgress)
	var b strings.Builder
	fmt.Fprintf(&b, "[Watchdog Soft Correction] Detected %d consecutive steps without measurable progress (%s).\n", repeatCount, cmp.Or(st.stallKind, "repeated behavior"))
	fmt.Fprintf(&b, "- Repeated action: %s\n", cmp.Or(st.prevStep.SummaryLabel, "unknown"))
	if st.prevStep.ErrorExcerpt != "" {
		fmt.Fprintf(&b, "- Recent error: %s\n", st.prevStep.ErrorExcerpt)
	} else {
		b.WriteString("- Recent outcome: unchanged result across repeated calls\n")
	}
	if stepLine := wdFormatStepsLine(info.StepNo, wdPickEffectiveMaxSteps(explicitMaxSteps, info.MaxSteps)); stepLine != "" {
		fmt.Fprintf(&b, "- %s\n", stepLine)
	}
	if budgetLine := wdFormatBudgetLine(explicitMaxBudgetUSD, budget); budgetLine != "" {
		fmt.Fprintf(&b, "- %s\n", budgetLine)
	}
	b.WriteString("- Guidance: Do not repeat the same call or failing strategy. Diagnose the root cause, change your approach or target, or report the concrete blocker with completed progress if no authorized path remains. Continued lack of progress will halt this Run.")
	return b.String()
}

func wdBuildHaltReason(
	st *wdRunState,
	info core.StepHookContext,
	explicitMaxSteps int,
	explicitMaxBudgetUSD float64,
	budget wdBudgetAssessment,
) string {
	var parts []string
	parts = append(parts, fmt.Sprintf(
		"watchdog circuit breaker: stalled without progress after soft correction (%s; post_correction_stalls=%d, total_streak=%d)",
		cmp.Or(st.stallKind, "repeated behavior"),
		st.postCorrectionSteps,
		max(st.consecutiveSame, st.noProgress),
	))
	parts = append(parts, fmt.Sprintf("repeated_action=%s", cmp.Or(st.prevStep.SummaryLabel, "unknown")))
	if st.prevStep.ErrorExcerpt != "" {
		parts = append(parts, fmt.Sprintf("last_error=%q", st.prevStep.ErrorExcerpt))
	}
	parts = append(parts, wdFormatProgressSummary(st.progressSteps, st.progressMilestones))
	if stepLine := wdFormatStepsLine(info.StepNo, wdPickEffectiveMaxSteps(explicitMaxSteps, info.MaxSteps)); stepLine != "" {
		parts = append(parts, stepLine)
	}
	if budgetLine := wdFormatBudgetLine(explicitMaxBudgetUSD, budget); budgetLine != "" {
		parts = append(parts, budgetLine)
	}
	return strings.Join(parts, "; ")
}

func wdBuildMaxStepsHaltReason(
	stepNo, maxSteps int,
	budget wdBudgetAssessment,
	maxBudgetUSD float64,
	progressSummary string,
) string {
	parts := []string{
		fmt.Sprintf("watchdog step guardrail: step %d exceeds explicit MaxSteps limit (%d)", stepNo, maxSteps),
	}
	if progressSummary != "" {
		parts = append(parts, progressSummary)
	}
	if budgetLine := wdFormatBudgetLine(maxBudgetUSD, budget); budgetLine != "" {
		parts = append(parts, budgetLine)
	}
	return strings.Join(parts, "; ")
}

func wdFormatProgressSummary(progressSteps int, milestones []string) string {
	if progressSteps <= 0 || len(milestones) == 0 {
		return "completed_progress=none"
	}
	return fmt.Sprintf("completed_progress=%d distinct step(s) (recent: %s)", progressSteps, strings.Join(milestones, " -> "))
}

func wdPickEffectiveMaxSteps(explicitMaxSteps, hookMaxSteps int) int {
	switch {
	case explicitMaxSteps > 0 && hookMaxSteps > 0:
		return min(explicitMaxSteps, hookMaxSteps)
	case explicitMaxSteps > 0:
		return explicitMaxSteps
	case hookMaxSteps > 0:
		return hookMaxSteps
	default:
		return 0
	}
}

func wdFormatStepsLine(stepNo, maxSteps int) string {
	if maxSteps <= 0 {
		return ""
	}
	remaining := maxSteps - stepNo + 1
	if remaining < 0 {
		remaining = 0
	}
	return fmt.Sprintf("MaxSteps headroom: step %d/%d (%d remaining)", stepNo, maxSteps, remaining)
}

func wdFormatBudgetLine(maxBudgetUSD float64, budget wdBudgetAssessment) string {
	if maxBudgetUSD <= 0 {
		return ""
	}
	if budget.isUnknown {
		return fmt.Sprintf(
			"MaxBudgetUSD headroom: cannot be strictly verified against $%.4f (cost status=unknown, cost_usd=null, known_cost_usd=$%.4f, unknown_cost_count=%d; unknown cost is NOT $0)",
			maxBudgetUSD, budget.knownSubUSD, budget.unknownCount,
		)
	}
	return fmt.Sprintf(
		"MaxBudgetUSD headroom: spent $%.4f / $%.4f ($%.4f remaining, status=%s)",
		budget.spentUSD, maxBudgetUSD, budget.remainingUSD, cmp.Or(budget.costStatus, model.CostStatusExact),
	)
}

func wdHashParts(parts ...string) string {
	h := sha256.New()
	for i, p := range parts {
		if i > 0 {
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func wdTruncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func wdIsFiniteNonNeg(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}
