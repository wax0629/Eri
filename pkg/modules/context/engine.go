package context

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

var _ core.ContextHook = (*Engine)(nil)

// Engine manages persistent context compaction state, physical budget thresholds,
// anchored input token estimation, Tier 1 observation masking, Tier 2 bounded
// 6-section anchored compaction, manual /compact and /handoff, and transactional ForkHook.
type Engine struct {
	store              *store.Store
	cfg                Config
	unmigratedReadOnly bool

	failMu      sync.Mutex
	runFailures map[string]int
}

// NewEngine validates cfg, idempotently applies context SQLite migrations on writable stores,
// and returns a concurrency-safe Engine implementing core.ContextHook.
func NewEngine(cfg Config) (*Engine, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("%w: store is nil", ErrInvalidConfig)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	unmigratedRO := false
	if !cfg.Store.ReadOnly() {
		if err := RegisterMigrations(cfg.Store); err != nil {
			return nil, fmt.Errorf("register context migrations: %w", err)
		}
	} else {
		hasTables, err := hasContextTables(context.Background(), cfg.Store)
		if err != nil {
			return nil, fmt.Errorf("inspect context schema: %w", err)
		}
		unmigratedRO = !hasTables
	}
	return &Engine{
		store:              cfg.Store,
		cfg:                cfg.normalized(),
		unmigratedReadOnly: unmigratedRO,
		runFailures:        make(map[string]int),
	}, nil
}

// Close releases in-memory per-run circuit breaker counters owned by Engine.
func (e *Engine) Close(context.Context) error {
	if e == nil {
		return nil
	}
	e.failMu.Lock()
	clear(e.runFailures)
	e.failMu.Unlock()
	return nil
}

func (e *Engine) clock() string {
	return e.cfg.Clock().UTC().Format(fixedRFC3339NanoUTC)
}

func (e *Engine) recordCompactionFailure(key string) int {
	e.failMu.Lock()
	defer e.failMu.Unlock()
	if e.runFailures == nil {
		e.runFailures = make(map[string]int)
	}
	if _, exists := e.runFailures[key]; !exists && len(e.runFailures) >= 1024 {
		clear(e.runFailures)
	}
	e.runFailures[key]++
	return e.runFailures[key]
}

func (e *Engine) resetCompactionFailure(key string) {
	e.failMu.Lock()
	defer e.failMu.Unlock()
	delete(e.runFailures, key)
}

// Thresholds computes the physical budget and protected-tail thresholds for spec using the engine's configuration.
func (e *Engine) Thresholds(spec model.ModelSpec) Thresholds {
	if e == nil {
		return ComputeThresholds(spec, Config{})
	}
	return ComputeThresholds(spec, e.cfg)
}

func (e *Engine) requireSession(sessionID string) (string, error) {
	if e == nil || e.store == nil {
		return "", fmt.Errorf("%w: context engine is nil", ErrInvalidConfig)
	}
	trimmed := strings.TrimSpace(sessionID)
	if trimmed == "" {
		return "", fmt.Errorf("%w: session_id is required", ErrInvalidInput)
	}
	return trimmed, nil
}

// MaskState returns the persisted Tier 1 masking watermark for sessionID (zero watermark if unset).
func (e *Engine) MaskState(ctx context.Context, sessionID string) (MaskState, error) {
	sid, err := e.requireSession(sessionID)
	if err != nil {
		return MaskState{}, err
	}
	if e.unmigratedReadOnly {
		return MaskState{SessionID: sid}, nil
	}
	c := ctxOrBG(ctx)
	var out MaskState
	err = e.store.WithReadTx(c, func(tx *sql.Tx) error {
		var qErr error
		out, qErr = loadMaskStateTx(c, tx, sid)
		return qErr
	})
	return out, err
}

// AdvanceMaskWatermark monotonically advances and persists masked_up_to_seq for sessionID.
func (e *Engine) AdvanceMaskWatermark(ctx context.Context, sessionID string, upToSeq int64) (MaskState, error) {
	return e.advanceMaskWatermarkAt(ctx, sessionID, upToSeq, -1)
}

func (e *Engine) advanceMaskWatermarkAt(ctx context.Context, sessionID string, upToSeq, atSessionSeq int64) (MaskState, error) {
	sid, err := e.requireSession(sessionID)
	if err != nil {
		return MaskState{}, err
	}
	if upToSeq < 0 {
		return MaskState{}, fmt.Errorf("%w: up_to_seq must be >= 0", ErrInvalidInput)
	}
	c := ctxOrBG(ctx)
	var out MaskState
	err = e.store.WithTx(c, func(tx *sql.Tx) error {
		var wErr error
		out, wErr = advanceMaskWatermarkTx(c, tx, sid, upToSeq, atSessionSeq, e.cfg.Clock())
		return wErr
	})
	return out, err
}

// RecordCompaction persists a new immutable anchored compaction summary in context_compactions.
func (e *Engine) RecordCompaction(ctx context.Context, rec CompactionRecord) (CompactionRecord, error) {
	if e == nil || e.store == nil {
		return CompactionRecord{}, fmt.Errorf("%w: context engine is nil", ErrInvalidConfig)
	}
	c := ctxOrBG(ctx)
	var out CompactionRecord
	err := e.store.WithTx(c, func(tx *sql.Tx) error {
		var wErr error
		out, wErr = insertCompactionTx(c, tx, rec, e.cfg.Clock())
		return wErr
	})
	return out, err
}

func (e *Engine) recordCompactionCAS(ctx context.Context, rec CompactionRecord, expectedParentID, runID string, expectedRunEpoch int64) (CompactionRecord, error) {
	if e == nil || e.store == nil {
		return CompactionRecord{}, fmt.Errorf("%w: context engine is nil", ErrInvalidConfig)
	}
	c := ctxOrBG(ctx)
	var out CompactionRecord
	err := e.store.WithTx(c, func(tx *sql.Tx) error {
		if runID != "" {
			var (
				runSessID, runStatus string
				curEpoch             int64
			)
			if qErr := tx.QueryRowContext(c, `SELECT session_id, status, epoch FROM runs WHERE id = ?`, runID).Scan(&runSessID, &runStatus, &curEpoch); qErr != nil {
				if errors.Is(qErr, sql.ErrNoRows) {
					return fmt.Errorf("%w: run %s not found", store.ErrNotFound, runID)
				}
				return qErr
			}
			if runSessID != rec.SessionID || store.RunStatus(runStatus) != store.RunStatusRunning {
				return fmt.Errorf("%w: run %s is not active for session %s (status=%s)", store.ErrInvalidTransition, runID, rec.SessionID, runStatus)
			}
			if expectedRunEpoch > 0 && curEpoch != expectedRunEpoch {
				return fmt.Errorf("%w: run %s epoch got %d, current %d", store.ErrStaleEpoch, runID, expectedRunEpoch, curEpoch)
			}
		}
		var (
			curID   string
			curUpTo int64
		)
		qErr := tx.QueryRowContext(c,
			`SELECT id, up_to_seq FROM context_compactions WHERE session_id = ?
			 ORDER BY up_to_seq DESC, created_at DESC, id DESC LIMIT 1`, rec.SessionID,
		).Scan(&curID, &curUpTo)
		if qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
			return qErr
		}
		if curID != expectedParentID || rec.UpToSeq <= curUpTo {
			return fmt.Errorf("%w: compaction anchor changed concurrently", store.ErrConflict)
		}
		var wErr error
		out, wErr = insertCompactionTx(c, tx, rec, e.cfg.Clock())
		return wErr
	})
	return out, err
}

// LatestCompaction returns the latest compaction record for sessionID, or (nil, nil) if none exists.
func (e *Engine) LatestCompaction(ctx context.Context, sessionID string) (*CompactionRecord, error) {
	sid, err := e.requireSession(sessionID)
	if err != nil {
		return nil, err
	}
	if e.unmigratedReadOnly {
		return nil, nil
	}
	c := ctxOrBG(ctx)
	var out *CompactionRecord
	err = e.store.WithReadTx(c, func(tx *sql.Tx) error {
		rec, qErr := scanCompaction(tx.QueryRowContext(c,
			`SELECT `+compactionCols+` FROM context_compactions WHERE session_id = ?
			 ORDER BY up_to_seq DESC, created_at DESC, id DESC LIMIT 1`, sid,
		).Scan)
		if errors.Is(qErr, sql.ErrNoRows) {
			return nil
		}
		if qErr != nil {
			return qErr
		}
		out = &rec
		return nil
	})
	return out, err
}

// ListCompactions returns all compaction records for sessionID ordered by up_to_seq ASC.
func (e *Engine) ListCompactions(ctx context.Context, sessionID string) ([]CompactionRecord, error) {
	return e.listCompactions(ctx, sessionID, 0, false)
}

// ListCompactionsUpTo returns all compaction records for sessionID with up_to_seq <= upToSeq.
func (e *Engine) ListCompactionsUpTo(ctx context.Context, sessionID string, upToSeq int64) ([]CompactionRecord, error) {
	if upToSeq < 0 {
		return nil, fmt.Errorf("%w: up_to_seq must be >= 0", ErrInvalidInput)
	}
	if upToSeq == 0 {
		if _, err := e.requireSession(sessionID); err != nil {
			return nil, err
		}
		return []CompactionRecord{}, nil
	}
	return e.listCompactions(ctx, sessionID, upToSeq, true)
}

func (e *Engine) listCompactions(ctx context.Context, sessionID string, upToSeq int64, bounded bool) ([]CompactionRecord, error) {
	sid, err := e.requireSession(sessionID)
	if err != nil {
		return nil, err
	}
	if e.unmigratedReadOnly {
		return []CompactionRecord{}, nil
	}
	c := ctxOrBG(ctx)
	items := []CompactionRecord{}
	err = e.store.WithReadTx(c, func(tx *sql.Tx) error {
		query, args := `SELECT `+compactionCols+` FROM context_compactions WHERE session_id = ?`, []any{sid}
		if bounded {
			query += ` AND up_to_seq <= ?`
			args = append(args, upToSeq)
		}
		rows, qErr := tx.QueryContext(c, query+` ORDER BY up_to_seq ASC, created_at ASC, id ASC`, args...)
		if qErr != nil {
			return qErr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			rec, sErr := scanCompaction(rows.Scan)
			if sErr != nil {
				return sErr
			}
			items = append(items, rec)
		}
		return rows.Err()
	})
	return items, err
}

// BuildContext evaluates input budget thresholds, applies Tier 1 zero-model observation masking,
// and triggers Tier 2 bounded 6-section anchored compaction (or circuit breaking) when still >= T2.
func (e *Engine) BuildContext(ctx context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
	sid, err := e.requireSession(in.Session.ID)
	if err != nil {
		return core.ContextContribution{}, err
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return core.ContextContribution{}, err
	}
	if in.Messages != nil && len(in.Messages) != len(in.StoredMessages) {
		return core.ContextContribution{}, fmt.Errorf(
			"%w: upstream messages count (%d) does not match stored messages count (%d); register context.Engine before length-changing hooks",
			ErrInvalidInput, len(in.Messages), len(in.StoredMessages),
		)
	}
	if len(in.StoredMessages) == 0 {
		return core.ContextContribution{}, nil
	}

	maskState, err := e.MaskState(c, sid)
	if err != nil {
		return core.ContextContribution{}, fmt.Errorf("load context mask state: %w", err)
	}
	latestComp, err := e.LatestCompaction(c, sid)
	if err != nil {
		return core.ContextContribution{}, fmt.Errorf("load latest compaction: %w", err)
	}

	baseMsgs := in.Messages
	if baseMsgs == nil {
		baseMsgs = storedToModelMessages(in.StoredMessages)
	}
	activeStored, activeMsgs, layer2Summary, compactedUpTo, compactedAtSeq, compactedAt := sliceActiveHistory(in.StoredMessages, baseMsgs, latestComp)
	if len(activeStored) == 0 {
		if latestComp != nil {
			return core.ContextContribution{Layer2Summary: layer2Summary, Layer3Messages: []model.Message{}}, nil
		}
		return core.ContextContribution{}, nil
	}

	t1, err := e.applyTier1(c, sid, in, activeStored, activeMsgs, maskState, layer2Summary, compactedUpTo, compactedAtSeq, compactedAt)
	if err != nil {
		return core.ContextContribution{}, err
	}

	if t1.est.Tokens >= t1.thresholds.T2Compact && in.Provider != nil {
		return e.runAutoTier2(c, sid, in, activeStored, latestComp, layer2Summary, t1)
	}
	if !t1.modified && latestComp == nil {
		return core.ContextContribution{}, nil
	}
	return core.ContextContribution{Layer2Summary: layer2Summary, Layer3Messages: t1.projected}, nil
}

func (e *Engine) runAutoTier2(
	ctx context.Context, sid string, in core.ContextHookInput,
	activeStored []store.StoredMessage, latestComp *CompactionRecord, layer2Summary string, t1 tier1Outcome,
) (core.ContextContribution, error) {
	failKey := in.Run.ID
	if failKey == "" {
		failKey = "session:" + sid
	}
	attempt, err := e.executeTier2Compaction(ctx, tier2Params{
		sessionID: sid, runID: in.Run.ID, runEpoch: in.Run.Epoch, stepNo: in.StepNo, spec: in.ModelSpec, provider: in.Provider,
		thresholds: t1.thresholds, layer1System: in.Layer1System, tools: in.Tools, layer4Prompts: in.Layer4Prompts,
		allStored: in.StoredMessages, activeStored: activeStored, projectedMsgs: t1.projected,
		latestComp: latestComp, beforeEst: t1.est, trigger: "auto", pairSeqs: t1.pairSeqs, actions: t1.actions,
	})
	if err != nil {
		return core.ContextContribution{ExtraUsageRecords: attempt.usageRecords}, err
	}
	if attempt.ctxErr != nil {
		return core.ContextContribution{ExtraUsageRecords: attempt.usageRecords}, attempt.ctxErr
	}
	if attempt.providerErr != nil && isDirectPassthroughCompactionErr(attempt.providerErr) {
		return core.ContextContribution{ExtraUsageRecords: attempt.usageRecords}, attempt.providerErr
	}
	const exhaustedSuggestion = "use /handoff to continue in a fresh session, /fork from an earlier turn, or switch to a larger-window model"
	if attempt.compacted {
		e.resetCompactionFailure(failKey)
		if attempt.afterTokens > t1.thresholds.HardInputLimit {
			return core.ContextContribution{ExtraUsageRecords: attempt.usageRecords}, &core.ContextExhaustedError{
				Reason: "compacted context still exceeds hard model input limit", EstimatedTokens: attempt.afterTokens,
				HardLimitTokens: t1.thresholds.HardInputLimit, Suggestion: exhaustedSuggestion,
			}
		}
		return core.ContextContribution{Layer2Summary: attempt.record.SummaryText, Layer3Messages: attempt.remainingMsgs, ExtraUsageRecords: attempt.usageRecords}, nil
	}
	failures := e.recordCompactionFailure(failKey)
	if t1.est.Tokens > t1.thresholds.HardInputLimit || failures >= DefaultMaxConsecutiveFailures {
		if failures >= DefaultMaxConsecutiveFailures {
			e.resetCompactionFailure(failKey)
		}
		var reason string
		switch {
		case attempt.providerErr != nil && failures >= DefaultMaxConsecutiveFailures:
			reason = fmt.Sprintf("compaction call failed %d consecutive times: %s", failures, attempt.providerErr.Error())
		case attempt.providerErr != nil:
			reason = fmt.Sprintf("compaction call failed: %s", attempt.providerErr.Error())
		case failures >= DefaultMaxConsecutiveFailures:
			reason = fmt.Sprintf("compaction failed %d consecutive times (%s)", failures, attempt.reason)
		default:
			reason = fmt.Sprintf("compaction yielded no usable reduction (%s)", attempt.reason)
		}
		return core.ContextContribution{ExtraUsageRecords: attempt.usageRecords}, &core.ContextExhaustedError{
			Reason: reason, EstimatedTokens: t1.est.Tokens, HardLimitTokens: t1.thresholds.HardInputLimit, Suggestion: exhaustedSuggestion,
		}
	}
	if !t1.modified && latestComp == nil {
		return core.ContextContribution{ExtraUsageRecords: attempt.usageRecords}, nil
	}
	return core.ContextContribution{Layer2Summary: layer2Summary, Layer3Messages: t1.projected, ExtraUsageRecords: attempt.usageRecords}, nil
}

type tier1Outcome struct {
	projected  []model.Message
	modified   bool
	est        InputEstimate
	thresholds Thresholds
	pairSeqs   map[resultBlockCoord]int64
	actions    map[actionLookupKey]actionMeta
}

func (e *Engine) applyTier1(
	ctx context.Context, sessionID string, in core.ContextHookInput,
	activeStored []store.StoredMessage, activeMsgs []model.Message,
	maskState MaskState, layer2Summary string, compactedUpTo, compactedAtSeq int64, compactedAt time.Time,
) (tier1Outcome, error) {
	projected, modified := activeMsgs, false
	var (
		pairSeqs map[resultBlockCoord]int64
		actions  map[actionLookupKey]actionMeta
	)
	maxActiveSeq := activeStored[len(activeStored)-1].Seq
	ensureLookup := func() error {
		if pairSeqs == nil {
			pairSeqs = buildToolResultAssistantSeqs(activeStored)
		}
		if actions == nil {
			var err error
			actions, err = loadSessionActionMap(ctx, e.store, sessionID, maxActiveSeq)
			return err
		}
		return nil
	}

	if maskState.MaskedUpToSeq > 0 && hasLargeToolResultInRange(activeStored, activeMsgs, 0, maskState.MaskedUpToSeq, e.cfg.MaskMinBytes) {
		if err := ensureLookup(); err != nil {
			return tier1Outcome{}, fmt.Errorf("load action references for existing mask watermark: %w", err)
		}
		projected, modified = applyMaskWatermark(activeStored, activeMsgs, maskState.MaskedUpToSeq, e.cfg.MaskMinBytes, pairSeqs, actions)
	}

	curL1Hash, curL1Tokens := hashLayer1(in.Layer1System, in.Tools), estimateLayer1Tokens(in.Layer1System, in.Tools)
	if maskState.LastLayer1Hash != curL1Hash && !e.store.ReadOnly() && !e.unmigratedReadOnly {
		if err := e.store.WithTx(ctx, func(tx *sql.Tx) error {
			return recordLayer1EventTx(ctx, tx, sessionID, curL1Hash, curL1Tokens, maxActiveSeq, e.cfg.Clock())
		}); err != nil {
			return tier1Outcome{}, fmt.Errorf("sync layer1 fingerprint: %w", err)
		}
	}

	var anc anchorBaseline
	if anchorIdx, ok := findSameModelAnchor(activeStored, in.ModelSpec, compactedUpTo, compactedAtSeq, compactedAt); ok {
		var err error
		if anc, err = e.loadAnchorBaseline(ctx, sessionID, activeStored[anchorIdx], in.Run, curL1Hash, curL1Tokens, maskState.MaskedUpToSeq); err != nil {
			return tier1Outcome{}, err
		}
	}

	thresholds := ComputeThresholds(in.ModelSpec, e.cfg)
	estimateWith := func(msgs []model.Message, watermark int64) InputEstimate {
		return EstimateInputTokens(EstimateInput{
			ModelSpec: in.ModelSpec, Layer1System: in.Layer1System, Tools: in.Tools, Layer2Summary: layer2Summary,
			StoredMessages: activeStored, Messages: msgs, Layer4Prompts: in.Layer4Prompts,
			CompactedUpTo: compactedUpTo, CompactedAtSeq: compactedAtSeq, CompactedAt: compactedAt, MaskedUpTo: watermark,
			AnchorMaskedUpTo: anc.maskedUpTo, AnchorMaskedKnown: anc.maskedKnown,
			Layer1Delta: anc.layer1Delta, ForceColdStart: anc.forceColdStart,
		})
	}
	est := estimateWith(projected, maskState.MaskedUpToSeq)
	result := tier1Outcome{projected: projected, modified: modified, est: est, thresholds: thresholds, pairSeqs: pairSeqs, actions: actions}
	if est.Tokens < thresholds.T1Mask {
		return result, nil
	}

	maxSafeSeq, ok := FindProtectedTailBoundary(in.StoredMessages, activeStored, projected, thresholds.Tier1ProtectedTailTokens)
	if !ok || maxSafeSeq <= maskState.MaskedUpToSeq ||
		!hasLargeToolResultInRange(activeStored, activeMsgs, maskState.MaskedUpToSeq, maxSafeSeq, e.cfg.MaskMinBytes) {
		return result, nil
	}
	if err := ensureLookup(); err != nil {
		return tier1Outcome{}, fmt.Errorf("load action references for tier1 masking: %w", err)
	}
	result.pairSeqs, result.actions = pairSeqs, actions
	maskableCount, reclaimable := measureMaskableInRange(
		activeStored, activeMsgs, maskState.MaskedUpToSeq, maxSafeSeq, e.cfg.MaskMinBytes, pairSeqs, actions,
	)
	if maskableCount == 0 {
		return result, nil
	}
	if thresholds.MinReclaimTokens > 0 {
		if reclaimable < min(thresholds.MinReclaimTokens, max(int64(0), thresholds.T2Compact-est.Tokens)) {
			return result, nil
		}
	}
	updatedState, err := e.advanceMaskWatermarkAt(ctx, sessionID, maxSafeSeq, maxActiveSeq)
	if err != nil {
		return tier1Outcome{}, fmt.Errorf("persist context mask watermark: %w", err)
	}
	nextProjected, nextModified := applyMaskWatermark(activeStored, activeMsgs, updatedState.MaskedUpToSeq, e.cfg.MaskMinBytes, pairSeqs, actions)
	nextEst := estimateWith(nextProjected, updatedState.MaskedUpToSeq)
	// When anchor baseline mask state was unknown (e.g. orphaned fork), still credit tokens freshly reclaimed by this step.
	if nextEst.Source == EstimateSourceAnchored && !anc.maskedKnown && nextModified {
		var freshPreAnchorSaved int64
		for i := range activeStored {
			if activeStored[i].Seq >= nextEst.AnchorSeq {
				break
			}
			if saved := estimateBlocksTokens(projected[i].Content) - estimateBlocksTokens(nextProjected[i].Content); saved > 0 {
				freshPreAnchorSaved = addSatNonNeg(freshPreAnchorSaved, saved)
			}
		}
		if freshPreAnchorSaved > 0 {
			nextEst.Tokens = max(int64(0), nextEst.Tokens-freshPreAnchorSaved)
			nextEst.Delta -= freshPreAnchorSaved
		}
	}
	return tier1Outcome{
		projected: nextProjected, modified: modified || nextModified, est: nextEst,
		thresholds: thresholds, pairSeqs: pairSeqs, actions: actions,
	}, nil
}

type anchorBaseline struct {
	maskedUpTo, layer1Delta     int64
	maskedKnown, forceColdStart bool
}

func (e *Engine) loadAnchorBaseline(
	ctx context.Context, sessionID string, anchor store.StoredMessage, currentRun store.Run,
	curL1Hash string, curL1Tokens, currentWatermark int64,
) (anchorBaseline, error) {
	var out anchorBaseline
	err := e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		var (
			hops         []forkAncestorHop
			orphanedFork bool
		)
		if anchor.RunID == "" {
			rawHops, orphaned, hErr := walkVerifiedForkLineageTx(ctx, tx, sessionID, anchor.Seq)
			if hErr != nil {
				return fmt.Errorf("walk fork lineage for anchor baseline: %w", hErr)
			}
			orphanedFork = orphaned
			for _, h := range rawHops {
				if h.inheritedMaxSeq >= anchor.Seq {
					hops = append(hops, h)
				}
			}
		}

		hasAnchorL1 := false
		if !e.unmigratedReadOnly {
			aHash, aTokens, found, qErr := queryLayer1BeforeSeqTx(ctx, tx, sessionID, anchor.Seq)
			if qErr != nil {
				return fmt.Errorf("load anchor layer1 baseline: %w", qErr)
			}
			if !found && len(hops) > 0 {
				for _, hop := range hops {
					aHash, aTokens, found, qErr = queryLayer1BeforeSeqTx(ctx, tx, hop.sessionID, anchor.Seq)
					if qErr != nil {
						return fmt.Errorf("load ancestor layer1 baseline: %w", qErr)
					}
					if found {
						break
					}
				}
			}
			if found {
				hasAnchorL1 = true
				if aHash != curL1Hash {
					out.layer1Delta = curL1Tokens - aTokens
				}
			}
		}

		if !hasAnchorL1 {
			anchorRunID := anchor.RunID
			if anchorRunID == "" && len(hops) > 0 {
				for _, hop := range hops {
					var runNS sql.NullString
					if qErr := tx.QueryRowContext(ctx, `SELECT run_id FROM messages WHERE session_id = ? AND seq = ?`, hop.sessionID, anchor.Seq).Scan(&runNS); qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
						return fmt.Errorf("lookup ancestor anchor run_id: %w", qErr)
					}
					if runNS.Valid && runNS.String != "" {
						anchorRunID = runNS.String
						break
					}
				}
			}
			if anchorRunID == "" && orphanedFork {
				out.forceColdStart = true
			} else if anchorRunID != "" && (currentRun.ID == "" || anchorRunID != currentRun.ID) {
				var aProf, cProf string
				cProf = strings.TrimSpace(currentRun.ToolProfile)
				if qErr := tx.QueryRowContext(ctx, `SELECT tool_profile FROM runs WHERE id = ?`, anchorRunID).Scan(&aProf); qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
					return fmt.Errorf("check anchor run tool profile: %w", qErr)
				}
				if cProf == "" && currentRun.ID != "" {
					if qErr := tx.QueryRowContext(ctx, `SELECT tool_profile FROM runs WHERE id = ?`, currentRun.ID).Scan(&cProf); qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
						return fmt.Errorf("check current run tool profile: %w", qErr)
					}
				}
				if aProf = strings.TrimSpace(aProf); aProf != "" && cProf != "" && aProf != cProf {
					out.forceColdStart = true
				}
			}
		}

		if !out.forceColdStart && !e.unmigratedReadOnly {
			if currentWatermark == 0 {
				if anchor.RunID != "" {
					out.maskedUpTo, out.maskedKnown = 0, true
				} else if !orphanedFork {
					allZero := true
					for _, hop := range hops {
						ancState, sErr := loadMaskStateTx(ctx, tx, hop.sessionID)
						if sErr != nil {
							return fmt.Errorf("load ancestor mask state: %w", sErr)
						}
						if ancState.MaskedUpToSeq > 0 {
							allZero = false
							break
						}
					}
					if allZero {
						out.maskedUpTo, out.maskedKnown = 0, true
					}
				}
			} else {
				maxRec, atAnc, qErr := queryMaskEventsForAnchorTx(ctx, tx, sessionID, anchor.Seq)
				if qErr != nil {
					return fmt.Errorf("load anchor mask baseline: %w", qErr)
				}
				if maxRec == currentWatermark {
					complete := true
					if anchor.RunID == "" {
						if orphanedFork {
							complete = false
						} else {
							for _, hop := range hops {
								ancState, sErr := loadMaskStateTx(ctx, tx, hop.sessionID)
								if sErr != nil {
									return fmt.Errorf("load ancestor mask state: %w", sErr)
								}
								ancMaxRec, ancAtAnc, mErr := queryMaskEventsForAnchorTx(ctx, tx, hop.sessionID, anchor.Seq)
								if mErr != nil {
									return fmt.Errorf("load ancestor mask baseline: %w", mErr)
								}
								if ancState.MaskedUpToSeq > 0 && ancMaxRec != ancState.MaskedUpToSeq {
									complete = false
									break
								}
								atAnc = max(atAnc, min(ancAtAnc, hop.inheritedMaxSeq))
							}
						}
					}
					if complete {
						out.maskedUpTo, out.maskedKnown = min(atAnc, currentWatermark), true
					}
				}
			}
		}
		return nil
	})
	return out, err
}

func queryLayer1BeforeSeqTx(ctx context.Context, tx *sql.Tx, sessionID string, anchorSeq int64) (string, int64, bool, error) {
	var (
		hash   string
		tokens int64
	)
	err := tx.QueryRowContext(ctx,
		`SELECT layer1_hash, layer1_tokens FROM context_layer1_events
		 WHERE session_id = ? AND at_session_seq < ? ORDER BY at_session_seq DESC, id DESC LIMIT 1`,
		sessionID, anchorSeq,
	).Scan(&hash, &tokens)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	return hash, tokens, true, nil
}

func queryMaskEventsForAnchorTx(ctx context.Context, tx *sql.Tx, sessionID string, anchorSeq int64) (maxRecorded, atAnchor int64, err error) {
	err = tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(masked_up_to_seq), 0),
		        COALESCE(MAX(CASE WHEN at_session_seq < ? THEN masked_up_to_seq ELSE 0 END), 0)
		 FROM context_mask_events WHERE session_id = ?`,
		anchorSeq, sessionID,
	).Scan(&maxRecorded, &atAnchor)
	return maxRecorded, atAnchor, err
}

func sliceActiveHistory(stored []store.StoredMessage, msgs []model.Message, latestComp *CompactionRecord) ([]store.StoredMessage, []model.Message, string, int64, int64, time.Time) {
	if latestComp == nil || latestComp.UpToSeq <= 0 {
		return stored, msgs, "", 0, 0, time.Time{}
	}
	start := len(stored)
	for i := range stored {
		if stored[i].Seq > latestComp.UpToSeq {
			start = i
			break
		}
	}
	atSeq := parseCompactionMetadata(latestComp.Metadata).AtSessionSeq
	return stored[start:], msgs[start:], latestComp.SummaryText, latestComp.UpToSeq, atSeq, latestComp.CreatedAt
}

func isDirectPassthroughCompactionErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, model.ErrProviderCanceled) ||
		errors.Is(err, model.ErrProviderAuth) || errors.Is(err, model.ErrProviderInvalidInput)
}

func ctxOrBG(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
