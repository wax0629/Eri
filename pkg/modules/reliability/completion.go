package reliability

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const (
	compMaxEvidenceRunes = 200
	compMaxPromptGaps    = 6

	compConvergeNilChecker   = "checker_nil"
	compConvergeMaxSteps     = "max_steps_reached"
	compConvergeNoGaps       = "no_gaps"
	compConvergeMissingRunID = "missing_run_id"
	compConvergeMaxChecks    = "max_checks_reached"
	compConvergeUnchanged    = "unchanged_gaps"
)

var (
	compBlockerKeywords = []string{
		"blocked by",
		"cannot proceed",
		"unable to proceed",
		"cannot continue",
		"unable to continue",
		"need your",
		"needs your",
		"requires your",
		"please provide",
		"please confirm",
		"awaiting user",
		"waiting for your",
		"waiting on user",
		"missing credentials",
		"missing token",
		"missing api key",
		"permission denied",
		"no permission",
		"not authorized",
		"lack authorization",
		"lacks authorization",
		"out of scope",
		"blocker:",
		"concrete blocker",
		"blocked:",
		"受阻",
		"被阻塞",
		"因阻塞",
		"无法继续",
		"无法推进",
		"缺少必要",
		"缺乏权限",
		"权限不足",
		"未授权",
		"需要您",
		"需要你",
		"请提供",
		"请确认",
		"等待您",
		"等待你",
		"缺少凭据",
		"缺少密钥",
	}

	compInlineUnfinishedLabels = map[string]struct{}{
		"todo":              {},
		"fixme":             {},
		"remaining":         {},
		"remaining work":    {},
		"remaining tasks":   {},
		"remaining items":   {},
		"unfinished":        {},
		"unfinished items":  {},
		"pending items":     {},
		"pending tasks":     {},
		"not yet completed": {},
		"未完成":               {},
		"未完成项":              {},
		"待完成":               {},
		"待办":                {},
		"待办事项":              {},
		"下一步待做":             {},
		"剩余工作":              {},
		"剩余事项":              {},
	}

	compHeadingUnfinishedLabels = map[string]struct{}{
		"todo":              {},
		"todos":             {},
		"remaining":         {},
		"remaining work":    {},
		"remaining tasks":   {},
		"remaining items":   {},
		"unfinished":        {},
		"unfinished items":  {},
		"pending":           {},
		"pending items":     {},
		"pending tasks":     {},
		"not yet completed": {},
		"未完成":               {},
		"未完成项":              {},
		"待完成":               {},
		"待办":                {},
		"待办事项":              {},
		"下一步待做":             {},
		"剩余工作":              {},
		"剩余事项":              {},
	}

	compEmptyMarkers = map[string]struct{}{
		"none": {},
		"n/a":  {},
		"na":   {},
		"nil":  {},
		"0":    {},
		"无":    {},
		"暂无":   {},
		"没有":   {},
		"无剩余":  {},
		"全部完成": {},
		"已完成":  {},
	}
)

var _ core.LoopHook = (*CompletionChecker)(nil)

type compRunState struct {
	checks          int
	lastFingerprint string
	lastSeenSeq     uint64
}

// CompletionChecker implements core.LoopHook to perform pure-rule completion checks
// within the same Run before the core main loop commits completed.
//
// It inspects required non-daemon running background tasks, unresolved recent tool
// errors, and explicit unfinished items in the assistant's closing text, returning
// core.ContinueWithPromptDecision when an actionable gap exists while converging
// cleanly on unchanged gaps, check caps, or step-budget boundaries.
type CompletionChecker struct {
	store                   *store.Store
	tasks                   RunningTaskInspector
	maxChecks               int
	recentSteps             int
	maxTrackedRuns          int
	disableTextGapHeuristic bool

	mu   sync.Mutex
	seq  uint64
	runs map[string]compRunState
}

// NewCompletionChecker constructs a validated CompletionChecker.
func NewCompletionChecker(cfg CompletionConfig) (*CompletionChecker, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("%w: completion checker requires a non-nil store", store.ErrInvalidInput)
	}
	if cfg.MaxChecks < 0 {
		return nil, fmt.Errorf("%w: completion checker max_checks must be >= 0, got %d", store.ErrInvalidInput, cfg.MaxChecks)
	}
	if cfg.RecentSteps < 0 {
		return nil, fmt.Errorf("%w: completion checker recent_steps must be >= 0, got %d", store.ErrInvalidInput, cfg.RecentSteps)
	}
	if cfg.MaxTrackedRuns < 0 {
		return nil, fmt.Errorf("%w: completion checker max_tracked_runs must be >= 0, got %d", store.ErrInvalidInput, cfg.MaxTrackedRuns)
	}
	maxChecks := cfg.MaxChecks
	if maxChecks == 0 {
		maxChecks = DefaultCompletionMaxChecks
	}
	recentSteps := cfg.RecentSteps
	if recentSteps == 0 {
		recentSteps = DefaultCompletionRecentSteps
	}
	maxTrackedRuns := cfg.MaxTrackedRuns
	if maxTrackedRuns == 0 {
		maxTrackedRuns = DefaultCompletionMaxTrackedRuns
	}
	return &CompletionChecker{
		store:                   cfg.Store,
		tasks:                   cfg.Tasks,
		maxChecks:               maxChecks,
		recentSteps:             recentSteps,
		maxTrackedRuns:          maxTrackedRuns,
		disableTextGapHeuristic: cfg.DisableTextGapHeuristic,
		runs:                    make(map[string]compRunState),
	}, nil
}

// BeforeStep implements core.LoopHook and always allows normal step progression.
func (c *CompletionChecker) BeforeStep(_ context.Context, _ core.StepHookContext) (core.LoopDecision, error) {
	return core.ProceedDecision(), nil
}

// BeforeRunEnd implements core.LoopHook and decides whether the Run may finish or
// should continue in the same Run with a targeted completion follow-up prompt.
func (c *CompletionChecker) BeforeRunEnd(ctx context.Context, info core.RunEndHookContext) (core.LoopDecision, error) {
	_, dec, err := c.Check(ctx, info)
	return dec, err
}

// Check runs the completion assessment and updates per-Run convergence state,
// returning both the structured CompletionCheckResult and the core.LoopDecision.
func (c *CompletionChecker) Check(ctx context.Context, info core.RunEndHookContext) (CompletionCheckResult, core.LoopDecision, error) {
	if c == nil {
		return CompletionCheckResult{
			RunID:          strings.TrimSpace(info.Run.ID),
			StepNo:         info.StepNo,
			AllowedToEnd:   true,
			ConvergeReason: compConvergeNilChecker,
		}, core.ProceedDecision(), nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return CompletionCheckResult{}, core.LoopDecision{}, err
	}

	runID := strings.TrimSpace(info.Run.ID)
	sessionID := cmp.Or(strings.TrimSpace(info.Session.ID), strings.TrimSpace(info.Run.SessionID))
	result := CompletionCheckResult{
		RunID:     runID,
		StepNo:    info.StepNo,
		MaxChecks: c.maxChecks,
	}

	// Never inject another step when the Run has already reached its explicit step budget;
	// otherwise core would fail the Run on the next iteration with "max steps exceeded".
	if info.MaxSteps > 0 && info.StepNo >= info.MaxSteps {
		c.ForgetRun(runID)
		result.AllowedToEnd = true
		result.ConvergeReason = compConvergeMaxSteps
		return result, core.ProceedDecision(), nil
	}

	gaps, err := c.compCollectGaps(ctx, sessionID, runID, &info.LastMessage)
	if err != nil {
		return CompletionCheckResult{}, core.LoopDecision{}, err
	}
	if len(gaps) == 0 {
		c.ForgetRun(runID)
		result.AllowedToEnd = true
		result.ConvergeReason = compConvergeNoGaps
		return result, core.ProceedDecision(), nil
	}

	fingerprint := compFingerprintGaps(gaps)
	result.Gaps = gaps
	result.Fingerprint = fingerprint

	if runID == "" {
		result.AllowedToEnd = true
		result.ConvergeReason = compConvergeMissingRunID
		return result, core.ProceedDecision(), nil
	}

	c.mu.Lock()
	state := c.runs[runID]
	if state.checks >= c.maxChecks {
		delete(c.runs, runID)
		c.mu.Unlock()
		result.CheckCount = state.checks
		result.AllowedToEnd = true
		result.ConvergeReason = compConvergeMaxChecks
		return result, core.ProceedDecision(), nil
	}
	if state.checks > 0 && state.lastFingerprint == fingerprint {
		delete(c.runs, runID)
		c.mu.Unlock()
		result.CheckCount = state.checks
		result.AllowedToEnd = true
		result.ConvergeReason = compConvergeUnchanged
		return result, core.ProceedDecision(), nil
	}
	c.seq++
	state.checks++
	state.lastFingerprint = fingerprint
	state.lastSeenSeq = c.seq
	c.runs[runID] = state
	c.compEvictOverflowLocked()
	c.mu.Unlock()

	prompt := compBuildFollowUpPrompt(gaps, state.checks, c.maxChecks)
	result.CheckCount = state.checks
	result.AllowedToEnd = false
	result.FollowUpPrompt = prompt
	return result, core.ContinueWithPromptDecision(prompt).WithSource(core.MessageSourceCompletionCheck), nil
}

// ForgetRun releases any tracked in-memory state for runID (safe to call for unknown or empty IDs).
func (c *CompletionChecker) ForgetRun(runID string) {
	if c == nil {
		return
	}
	id := strings.TrimSpace(runID)
	if id == "" {
		return
	}
	c.mu.Lock()
	delete(c.runs, id)
	c.mu.Unlock()
}

// TrackedRuns reports the number of Runs currently tracked in memory.
func (c *CompletionChecker) TrackedRuns() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	n := len(c.runs)
	c.mu.Unlock()
	return n
}

func (c *CompletionChecker) compEvictOverflowLocked() {
	if len(c.runs) <= c.maxTrackedRuns {
		return
	}
	var (
		oldestID  string
		oldestSeq uint64
		first     = true
	)
	for id, st := range c.runs {
		if first || st.lastSeenSeq < oldestSeq || (st.lastSeenSeq == oldestSeq && id < oldestID) {
			oldestID = id
			oldestSeq = st.lastSeenSeq
			first = false
		}
	}
	delete(c.runs, oldestID)
}

func (c *CompletionChecker) compCollectGaps(ctx context.Context, sessionID, runID string, lastMsg *model.Message) ([]CompletionGap, error) {
	var gaps []CompletionGap

	taskGaps, err := c.compCollectRunningTaskGaps(ctx, sessionID, runID)
	if err != nil {
		return nil, err
	}
	gaps = append(gaps, taskGaps...)

	actionGaps, err := c.compCollectActionErrorGaps(ctx, runID)
	if err != nil {
		return nil, err
	}
	gaps = append(gaps, actionGaps...)

	if !c.disableTextGapHeuristic && lastMsg != nil {
		gaps = append(gaps, compCollectTextGaps(lastMsg)...)
	}

	return gaps, nil
}

func (c *CompletionChecker) compCollectRunningTaskGaps(ctx context.Context, sessionID, runID string) ([]CompletionGap, error) {
	if c.tasks == nil {
		return nil, nil
	}
	tasks, err := c.tasks.ListRunningTasks(ctx, sessionID, runID)
	if err != nil {
		return nil, fmt.Errorf("reliability: inspect running tasks: %w", err)
	}
	filtered := make([]RunningTask, 0, len(tasks))
	for _, t := range tasks {
		if t.Daemon {
			continue
		}
		if t.SessionID != "" && sessionID != "" && t.SessionID != sessionID {
			continue
		}
		if t.RunID != "" && runID != "" && t.RunID != runID {
			continue
		}
		filtered = append(filtered, t)
	}
	if len(filtered) == 0 {
		return nil, nil
	}
	slices.SortFunc(filtered, func(a, b RunningTask) int {
		if d := cmp.Compare(a.TaskID, b.TaskID); d != 0 {
			return d
		}
		return cmp.Compare(a.Command, b.Command)
	})

	gaps := make([]CompletionGap, 0, len(filtered))
	seen := make(map[string]struct{}, len(filtered))
	for _, t := range filtered {
		taskID := strings.TrimSpace(t.TaskID)
		cmd := compTruncateRunes(compNormalizeText(t.Command), compMaxEvidenceRunes)
		key := "task:" + taskID
		if taskID == "" {
			key = "task:cmd:" + compNormalizeKey(cmd)
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}

		summary := "Required non-daemon background task is still running"
		if taskID != "" {
			summary = fmt.Sprintf("Required non-daemon background task %s is still running", taskID)
		}
		evidence := ""
		if cmd != "" {
			evidence = fmt.Sprintf("command=%q", cmd)
		}
		gaps = append(gaps, CompletionGap{
			Kind:     CompletionGapRunningTask,
			Key:      key,
			Summary:  summary,
			Evidence: evidence,
		})
	}
	return gaps, nil
}

func (c *CompletionChecker) compCollectActionErrorGaps(ctx context.Context, runID string) ([]CompletionGap, error) {
	if c.store == nil || runID == "" {
		return nil, nil
	}
	actions, err := c.store.ListActionsByRun(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("reliability: list actions for run %s: %w", runID, err)
	}
	if len(actions) == 0 {
		return nil, nil
	}

	latestStep := 0
	for i := range actions {
		if actions[i].StepNo > latestStep {
			latestStep = actions[i].StepNo
		}
	}
	minStep := latestStep - c.recentSteps + 1
	if minStep < 1 {
		minStep = 1
	}

	// Track the latest resolution state per logical tool/target key in execution order.
	// Only authorized executed tool errors (ActionStateAccepted + ResultIsError) are treated
	// as actionable unresolved errors; ActionStateBlocked (policy deny) and ActionStateUnknown
	// (crash-interrupted side effect, Invariant #2) must never be auto-retried.
	type compUnresolved struct {
		key    string
		action store.Action
	}
	unresolvedByKey := make(map[string]compUnresolved)
	for i := range actions {
		act := actions[i]
		if act.State != store.ActionStateAccepted {
			continue
		}
		resKey := compActionResolutionKey(&act)
		if !act.ResultIsError {
			if existing, ok := unresolvedByKey[resKey]; ok && existing.action.StepNo < act.StepNo {
				delete(unresolvedByKey, resKey)
			}
			tool := strings.ToLower(strings.TrimSpace(act.ToolName))
			if tool == "write" || tool == "edit" {
				if writeTarget := compNormalizeKey(compActionTargetPath(&act)); writeTarget != "" {
					if readErr, ok := unresolvedByKey["read"]; ok && readErr.action.StepNo < act.StepNo {
						if compNormalizeKey(compActionTargetPath(&readErr.action)) == writeTarget {
							delete(unresolvedByKey, "read")
						}
					}
				}
			}
			continue
		}
		if act.StepNo < minStep {
			continue
		}
		unresolvedByKey[resKey] = compUnresolved{
			key:    resKey,
			action: act,
		}
	}
	if len(unresolvedByKey) == 0 {
		return nil, nil
	}

	items := make([]compUnresolved, 0, len(unresolvedByKey))
	for _, item := range unresolvedByKey {
		items = append(items, item)
	}
	slices.SortFunc(items, func(a, b compUnresolved) int {
		if d := cmp.Compare(a.action.StepNo, b.action.StepNo); d != 0 {
			return d
		}
		if d := cmp.Compare(a.action.ActionIndex, b.action.ActionIndex); d != 0 {
			return d
		}
		return cmp.Compare(a.key, b.key)
	})

	gaps := make([]CompletionGap, 0, len(items))
	for _, item := range items {
		act := item.action
		errText := compActionErrorText(&act)
		targetSuffix := ""
		if target := strings.TrimSpace(act.ResolvedTarget); target != "" {
			targetSuffix = fmt.Sprintf(" on %q", compTruncateRunes(target, 80))
		}
		gaps = append(gaps, CompletionGap{
			Kind:     CompletionGapUnresolvedActionError,
			Key:      "action:" + item.key,
			Summary:  fmt.Sprintf("Step %d tool %q%s failed without a subsequent successful follow-up", act.StepNo, act.ToolName, targetSuffix),
			Evidence: errText,
		})
	}
	return gaps, nil
}

func compActionResolutionKey(act *store.Action) string {
	tool := strings.ToLower(strings.TrimSpace(act.ToolName))
	switch tool {
	case "bash", "read", "search":
		return tool
	case "write", "edit":
		target := compActionTargetPath(act)
		if target != "" {
			return "file_mutate:" + compNormalizeKey(target)
		}
		return "file_mutate"
	default:
		if target := strings.TrimSpace(act.ResolvedTarget); target != "" {
			return tool + ":" + compNormalizeKey(target)
		}
		return tool
	}
}

func compActionTargetPath(act *store.Action) string {
	return cmp.Or(strings.TrimSpace(act.ResolvedTarget), compExtractJSONPath(act.ArgsJSON))
}

func compExtractJSONPath(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var payload struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return strings.TrimSpace(payload.Path)
}

func compActionErrorText(act *store.Action) string {
	raw := cmp.Or(
		strings.TrimSpace(act.ErrorMessage),
		strings.TrimSpace(act.ResultSummary),
		strings.TrimSpace(act.ResultContent),
		"tool returned an error",
	)
	return compTruncateRunes(compNormalizeText(raw), compMaxEvidenceRunes)
}

func compCollectTextGaps(msg *model.Message) []CompletionGap {
	text := compExtractAssistantText(msg)
	if text == "" {
		return nil
	}

	proseLines := compExtractProseLines(text)
	if len(proseLines) == 0 || compHasBlockerSignal(strings.Join(proseLines, "\n")) {
		return nil
	}

	var (
		inUnfinishedSec  bool
		rawItems         []string
		seenNormalized   = make(map[string]struct{})
		addUnfinishedRow = func(item string) {
			cleaned := compTruncateRunes(compNormalizeText(item), compMaxEvidenceRunes)
			norm := compNormalizeKey(cleaned)
			if norm == "" {
				return
			}
			if compIsEmptyItem(norm) {
				return
			}
			if _, dup := seenNormalized[norm]; dup {
				return
			}
			seenNormalized[norm] = struct{}{}
			rawItems = append(rawItems, cleaned)
		}
	)

	for _, rawLine := range proseLines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}

		if item, checked, isTask := compParseTaskCheckbox(trimmed); isTask {
			if !checked {
				addUnfinishedRow(item)
			}
			continue
		}

		if item, ok := compMatchInlineUnfinished(trimmed); ok {
			addUnfinishedRow(item)
			inUnfinishedSec = false
			continue
		}

		if compIsUnfinishedHeading(trimmed) {
			inUnfinishedSec = true
			continue
		}

		if strings.HasPrefix(trimmed, "#") || compIsHorizontalRule(trimmed) {
			inUnfinishedSec = false
			continue
		}

		if inUnfinishedSec {
			if item, ok := compStripListMarker(trimmed); ok {
				if compIsEmptyItem(compNormalizeKey(item)) {
					inUnfinishedSec = false
					continue
				}
				addUnfinishedRow(item)
				continue
			}
			inUnfinishedSec = false
		}
	}

	if len(rawItems) == 0 {
		return nil
	}
	gaps := make([]CompletionGap, 0, len(rawItems))
	for _, item := range rawItems {
		gaps = append(gaps, CompletionGap{
			Kind:     CompletionGapUnfinishedText,
			Key:      "text:" + compNormalizeKey(item),
			Summary:  fmt.Sprintf("Assistant response lists an unfinished item: %q", item),
			Evidence: item,
		})
	}
	return gaps
}

func compExtractProseLines(text string) []string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	prose := make([]string, 0, len(lines))
	var (
		inFence   bool
		fenceChar byte
		fenceLen  int
	)
	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if !inFence {
			if ch, n, ok := compParseFenceOpen(trimmed); ok {
				inFence = true
				fenceChar = ch
				fenceLen = n
				continue
			}
			prose = append(prose, rawLine)
			continue
		}
		if compIsFenceClose(trimmed, fenceChar, fenceLen) {
			inFence = false
			fenceChar = 0
			fenceLen = 0
		}
	}
	return prose
}

func compExtractAssistantText(msg *model.Message) string {
	if msg == nil || len(msg.Content) == 0 {
		return ""
	}
	var b strings.Builder
	for _, blk := range msg.Content {
		if blk.Type != model.BlockTypeText || strings.TrimSpace(blk.Text) == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(blk.Text)
	}
	return strings.TrimSpace(b.String())
}

func compHasBlockerSignal(text string) bool {
	normalized := strings.ReplaceAll(strings.ToLower(text), "：", ":")
	for _, kw := range compBlockerKeywords {
		if strings.Contains(normalized, kw) {
			return true
		}
	}
	return false
}

func compParseFenceOpen(trimmed string) (byte, int, bool) {
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	// Per CommonMark, backtick fence info strings cannot contain backticks;
	// this prevents inline code like ```cmd``` from opening a fenced block.
	if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func compIsFenceClose(trimmed string, fenceChar byte, openLen int) bool {
	if len(trimmed) < openLen || trimmed[0] != fenceChar {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == fenceChar {
		n++
	}
	return n >= openLen && strings.TrimSpace(trimmed[n:]) == ""
}

func compIsHorizontalRule(trimmed string) bool {
	if len(trimmed) < 3 {
		return false
	}
	ch := trimmed[0]
	if ch != '-' && ch != '*' && ch != '_' {
		return false
	}
	count := 0
	for i := 0; i < len(trimmed); i++ {
		switch trimmed[i] {
		case ch:
			count++
		case ' ', '\t':
		default:
			return false
		}
	}
	return count >= 3
}

func compParseTaskCheckbox(trimmed string) (string, bool, bool) {
	rest, ok := compStripListMarker(trimmed)
	if !ok {
		return "", false, false
	}
	if len(rest) < 3 || rest[0] != '[' || rest[2] != ']' {
		return "", false, false
	}
	switch rest[1] {
	case ' ':
		return strings.TrimSpace(rest[3:]), false, true
	case 'x', 'X':
		return strings.TrimSpace(rest[3:]), true, true
	default:
		return "", false, false
	}
}

func compMatchInlineUnfinished(trimmed string) (string, bool) {
	candidate := trimmed
	if stripped, ok := compStripListMarker(trimmed); ok {
		candidate = stripped
	}
	normalized := strings.ReplaceAll(candidate, "：", ":")
	label, rest, ok := strings.Cut(normalized, ":")
	if !ok {
		return "", false
	}
	rawLabel := strings.TrimSpace(strings.TrimLeft(label, "#"))
	hadEmphasis := strings.HasPrefix(rawLabel, "*") || strings.HasPrefix(rawLabel, "_")
	cleanLabel := strings.ToLower(compNormalizeText(strings.Trim(rawLabel, "*_ ")))
	if _, matched := compInlineUnfinishedLabels[cleanLabel]; !matched {
		return "", false
	}
	// Strip leading emphasis markers left over from "**TODO:** rest" without touching inline code backticks.
	if hadEmphasis {
		rest = strings.TrimLeft(rest, "*_ ")
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", false
	}
	return rest, true
}

func compIsUnfinishedHeading(trimmed string) bool {
	cleaned := compCleanHeading(trimmed)
	if cleaned == "" {
		return false
	}
	_, ok := compHeadingUnfinishedLabels[strings.ToLower(compNormalizeText(cleaned))]
	return ok
}

func compCleanHeading(trimmed string) string {
	s := strings.TrimLeft(trimmed, "#")
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, ":：")
	s = compStripMarkdownEmphasis(s)
	s = strings.TrimRight(s, ":：")
	return strings.TrimSpace(s)
}

func compStripMarkdownEmphasis(s string) string {
	s = strings.TrimSpace(s)
	for _, wrap := range []string{"**", "__"} {
		if strings.HasPrefix(s, wrap) && strings.HasSuffix(s, wrap) && len(s) >= 2*len(wrap) {
			s = strings.TrimSpace(s[len(wrap) : len(s)-len(wrap)])
		}
	}
	return s
}

func compStripListMarker(trimmed string) (string, bool) {
	if len(trimmed) >= 2 && (trimmed[0] == '-' || trimmed[0] == '*' || trimmed[0] == '+') && trimmed[1] == ' ' {
		return strings.TrimSpace(trimmed[2:]), true
	}
	// Ordered list: "1. item" or "1) item"
	i := 0
	for i < len(trimmed) && trimmed[i] >= '0' && trimmed[i] <= '9' {
		i++
	}
	if i > 0 && i+1 < len(trimmed) && (trimmed[i] == '.' || trimmed[i] == ')') && trimmed[i+1] == ' ' {
		return strings.TrimSpace(trimmed[i+2:]), true
	}
	return "", false
}

func compIsEmptyItem(normalized string) bool {
	trimmed := strings.Trim(normalized, ".。!！;；,， ")
	_, ok := compEmptyMarkers[trimmed]
	return ok
}

func compNormalizeKey(s string) string {
	return strings.ToLower(compNormalizeText(s))
}

func compNormalizeText(s string) string {
	fields := strings.FieldsFunc(strings.TrimSpace(s), unicode.IsSpace)
	return strings.Join(fields, " ")
}

func compTruncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func compFingerprintGaps(gaps []CompletionGap) string {
	entries := make([]string, 0, len(gaps))
	for _, g := range gaps {
		entries = append(entries, fmt.Sprintf("%s|%s|%s",
			g.Kind,
			compNormalizeKey(g.Key),
			compNormalizeKey(g.Evidence),
		))
	}
	slices.Sort(entries)
	sum := sha256.Sum256([]byte(strings.Join(entries, "\n")))
	return hex.EncodeToString(sum[:])
}

func compBuildFollowUpPrompt(gaps []CompletionGap, checkNo, maxChecks int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Completion check (%d/%d) found %d unresolved item(s) before finishing this run:\n", checkNo, maxChecks, len(gaps))
	limit := min(len(gaps), compMaxPromptGaps)
	for i := 0; i < limit; i++ {
		g := gaps[i]
		if g.Evidence != "" {
			fmt.Fprintf(&b, "- [%s] %s (evidence: %s)\n", g.Kind, g.Summary, g.Evidence)
		} else {
			fmt.Fprintf(&b, "- [%s] %s\n", g.Kind, g.Summary)
		}
	}
	if len(gaps) > limit {
		fmt.Fprintf(&b, "- ... and %d more unresolved item(s)\n", len(gaps)-limit)
	}
	b.WriteString("\nIf an authorized next step can make concrete progress (such as checking/waiting for the running task, fixing and re-running the failed action, or finishing the listed item), continue in this run. If you are blocked by missing prerequisites or lack authorization, state clearly what is completed, what remains unfinished, and the concrete blocker so this run can conclude.")
	return b.String()
}
