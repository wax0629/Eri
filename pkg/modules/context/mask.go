package context

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const maxForkLineageDepth = 64

type actionLookupKey struct {
	assistantSeq int64
	toolUseID    string
}

type actionMeta struct {
	id, toolName, resolvedTarget string
	state                        store.ActionState
	resultIsError                bool
	manualResolution             bool
}

type resultBlockCoord struct{ msgIdx, blockIdx int }

type toolUsePairingKey struct {
	runID     string
	stepNo    int
	toolUseID string
}

// FindProtectedTailBoundary computes the largest safe message sequence in activeStored
// before the Layer 3 token-protected tail of size tailTokenBudget.
// It sums Layer 3 message tokens in reverse (excluding Layer 1), hard-floors at least
// the latest complete interaction, and aligns via store.FindSafeBoundarySeq so tool pairs
// are never split.
func FindProtectedTailBoundary(
	allStored, activeStored []store.StoredMessage,
	activeMsgs []model.Message,
	tailTokenBudget int64,
) (int64, bool) {
	n := len(activeStored)
	if n <= 1 {
		return 0, false
	}
	msgs := activeMsgs
	if len(msgs) != n {
		msgs = storedToModelMessages(activeStored)
	}
	if tailTokenBudget < 0 {
		tailTokenBudget = 0
	}

	minTailStart := latestInteractionStartIdx(activeStored)
	var tailTokens int64
	tailStart := n
	for i := n - 1; i >= 0; i-- {
		var msgTokens int64
		if !isDroppedAssistant(activeStored[i]) {
			msgTokens = estimateBlocksTokens(msgs[i].Content)
		}
		if i >= minTailStart {
			tailTokens = addSatNonNeg(tailTokens, msgTokens)
			tailStart = i
			continue
		}
		if addSatNonNeg(tailTokens, msgTokens) > tailTokenBudget {
			break
		}
		tailTokens = addSatNonNeg(tailTokens, msgTokens)
		tailStart = i
	}
	if tailStart <= 0 {
		return 0, false
	}
	safeSeq, ok := store.FindSafeBoundarySeq(allStored, activeStored[tailStart-1].Seq)
	if !ok || safeSeq < activeStored[0].Seq {
		return 0, false
	}
	return safeSeq, true
}

func isDroppedAssistant(m store.StoredMessage) bool {
	return m.Role == model.RoleAssistant && (m.StopReason == model.StopReasonAborted || m.StopReason == model.StopReasonError)
}

func latestInteractionStartIdx(activeStored []store.StoredMessage) int {
	n := len(activeStored)
	if n <= 1 {
		return 0
	}
	i := n - 1
	// Skip trailing aborted/errored assistant messages stripped by model.TransformMessages.
	for i > 0 && isDroppedAssistant(activeStored[i]) {
		i--
	}
	switch activeStored[i].Role {
	case model.RoleToolResult:
		return rewindToolStepStart(activeStored, i)
	case model.RoleAssistant:
		if isDroppedAssistant(activeStored[i]) {
			return 0
		}
		j := i - 1
		for j >= 0 && isDroppedAssistant(activeStored[j]) {
			j--
		}
		if j >= 0 && activeStored[j].Role == model.RoleUser {
			i = j
			for i > 0 && (activeStored[i-1].Role == model.RoleUser || isDroppedAssistant(activeStored[i-1])) {
				i--
			}
		}
		return i
	case model.RoleUser:
		// Cross any interleaved steer/retry user messages and stripped aborted/errored assistant turns
		// so unconsumed tool_result blocks immediately before them remain protected.
		for i > 0 && (activeStored[i-1].Role == model.RoleUser || isDroppedAssistant(activeStored[i-1])) {
			i--
		}
		if i > 0 && activeStored[i-1].Role == model.RoleToolResult {
			return rewindToolStepStart(activeStored, i-1)
		}
		return i
	}
	return i
}

func rewindToolStepStart(activeStored []store.StoredMessage, i int) int {
	for i > 0 && (activeStored[i-1].Role == model.RoleToolResult || isDroppedAssistant(activeStored[i-1])) {
		i--
	}
	if i > 0 && activeStored[i-1].Role == model.RoleAssistant && !isDroppedAssistant(activeStored[i-1]) {
		i--
	}
	return i
}

func storedBlockFor(storedMsg store.StoredMessage, blockIdx int, curBlk model.ContentBlock) model.ContentBlock {
	if blockIdx >= 0 && blockIdx < len(storedMsg.Content) {
		sb := storedMsg.Content[blockIdx]
		if sb.Type == model.BlockTypeToolResult && sb.ToolUseID == curBlk.ToolUseID {
			return sb
		}
	}
	return curBlk
}

func maskBlockPlaceholder(
	storedBlk, curBlk model.ContentBlock,
	minBytes int,
	coord resultBlockCoord,
	pairSeqs map[resultBlockCoord]int64,
	actions map[actionLookupKey]actionMeta,
) (string, int64, bool) {
	act, hasAct := actions[actionLookupKey{assistantSeq: pairSeqs[coord], toolUseID: curBlk.ToolUseID}]
	// Non-readable items (missing, non-ACCEPTED, or manually resolved UNKNOWN) are never masked.
	if !hasAct || act.id == "" || act.state != store.ActionStateAccepted || act.manualResolution {
		return "", 0, false
	}
	name := cmp.Or(strings.TrimSpace(storedBlk.ToolName), strings.TrimSpace(curBlk.ToolName), strings.TrimSpace(act.toolName), "unknown")
	status := "ok"
	if storedBlk.IsError || curBlk.IsError || act.resultIsError {
		status = "error"
	}
	placeholder := fmt.Sprintf(
		"[tool_result masked: tool=%s, status=%s, original_bytes=%d, ref=blob://%s; use read(path=\"blob://%s\", offset=1, limit=200) to inspect full output]",
		name, status, len(storedBlk.ToolOutput), act.id, act.id,
	)
	if curBlk.ToolOutput == placeholder || len(curBlk.ToolOutput) <= minBytes || len(storedBlk.ToolOutput) <= minBytes {
		return "", 0, false
	}
	return placeholder, max(int64(0), estimateStringTokens(curBlk.ToolOutput)-estimateStringTokens(placeholder)), true
}

func buildToolResultAssistantSeqs(msgs []store.StoredMessage) map[resultBlockCoord]int64 {
	pending := make(map[toolUsePairingKey][]int64)
	out := make(map[resultBlockCoord]int64)
	for i := range msgs {
		m := msgs[i]
		if m.Role == model.RoleAssistant && (m.StopReason == model.StopReasonAborted || m.StopReason == model.StopReasonError) {
			continue
		}
		for j := range m.Content {
			blk := m.Content[j]
			if blk.ToolUseID == "" {
				continue
			}
			k := toolUsePairingKey{runID: m.RunID, stepNo: m.StepNo, toolUseID: blk.ToolUseID}
			switch blk.Type {
			case model.BlockTypeToolUse:
				if m.Role == model.RoleAssistant {
					pending[k] = append(pending[k], m.Seq)
				}
			case model.BlockTypeToolResult:
				if seqs := pending[k]; len(seqs) > 0 {
					out[resultBlockCoord{i, j}] = seqs[0]
					if len(seqs) == 1 {
						delete(pending, k)
					} else {
						pending[k] = seqs[1:]
					}
				}
			}
		}
	}
	return out
}

type forkAncestorHop struct {
	sessionID       string
	inheritedMaxSeq int64
}

func walkVerifiedForkLineageTx(
	ctx context.Context, tx *sql.Tx, sessionID string, maxSeq int64,
) (hops []forkAncestorHop, orphanedFork bool, err error) {
	// Forked child sessions copy an inherited prefix with run_id=NULL; verify each hop's
	// actual inherited prefix so inflated forked_up_to_seq can never claim post-fork parent records.
	curID, effectiveBound := sessionID, maxSeq
	visited := map[string]struct{}{sessionID: {}}
	for range maxForkLineageDepth {
		var (
			parentNS      sql.NullString
			forkedUpToSeq int64
			curCreatedRaw string
		)
		qErr := tx.QueryRowContext(ctx, `SELECT parent_session_id, forked_up_to_seq, created_at FROM sessions WHERE id = ?`, curID).
			Scan(&parentNS, &forkedUpToSeq, &curCreatedRaw)
		if errors.Is(qErr, sql.ErrNoRows) {
			return hops, orphanedFork, nil
		}
		if qErr != nil {
			return nil, false, qErr
		}
		if forkedUpToSeq <= 0 {
			return hops, orphanedFork, nil
		}
		if !parentNS.Valid || parentNS.String == "" {
			return hops, true, nil
		}
		parentID := parentNS.String
		if _, seen := visited[parentID]; seen {
			return hops, orphanedFork, nil
		}
		visited[parentID] = struct{}{}
		curCreated, pErr := time.Parse(time.RFC3339Nano, curCreatedRaw)
		if pErr != nil {
			return nil, false, fmt.Errorf("parse session created_at %q: %w", curCreatedRaw, pErr)
		}
		effectiveBound = min(effectiveBound, forkedUpToSeq)
		inheritedMaxSeq, vErr := verifiedForkPrefixSeqTx(ctx, tx, curID, parentID, curCreated.UTC(), effectiveBound)
		if vErr != nil {
			return nil, false, vErr
		}
		if inheritedMaxSeq <= 0 {
			return hops, orphanedFork, nil
		}
		effectiveBound = inheritedMaxSeq
		hops = append(hops, forkAncestorHop{sessionID: parentID, inheritedMaxSeq: effectiveBound})
		curID = parentID
	}
	return hops, orphanedFork, nil
}

func loadSessionActionMap(ctx context.Context, st *store.Store, sessionID string, maxSeq int64) (map[actionLookupKey]actionMeta, error) {
	result := make(map[actionLookupKey]actionMeta)
	if st == nil || strings.TrimSpace(sessionID) == "" || maxSeq <= 0 {
		return result, nil
	}
	err := st.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := querySessionActionsTx(ctx, tx, sessionID, maxSeq, result); err != nil {
			return err
		}
		hops, _, err := walkVerifiedForkLineageTx(ctx, tx, sessionID, maxSeq)
		if err != nil {
			return err
		}
		for _, hop := range hops {
			if err := querySessionActionsTx(ctx, tx, hop.sessionID, hop.inheritedMaxSeq, result); err != nil {
				return err
			}
		}
		return nil
	})
	return result, err
}

func verifiedForkPrefixSeqTx(ctx context.Context, tx *sql.Tx, childID, parentID string, childCreatedAt time.Time, maxSeq int64) (int64, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT cm.seq, cm.run_id, cm.role, cm.step_no, cm.content_json, cm.stop_reason,
		        pm.role, pm.step_no, pm.content_json, pm.stop_reason, pm.created_at
		 FROM messages cm
		 LEFT JOIN messages pm ON pm.session_id = ? AND pm.seq = cm.seq
		 WHERE cm.session_id = ? AND cm.seq <= ?
		 ORDER BY cm.seq ASC`,
		parentID, childID, maxSeq,
	)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()

	var inheritedMaxSeq int64
	for rows.Next() {
		var (
			seq                                 int64
			cRunID                              sql.NullString
			cRole, cContent, cStop              string
			cStep                               int
			pRole, pContent, pStop, pCreatedRaw sql.NullString
			pStep                               sql.NullInt64
		)
		if err := rows.Scan(&seq, &cRunID, &cRole, &cStep, &cContent, &cStop, &pRole, &pStep, &pContent, &pStop, &pCreatedRaw); err != nil {
			return 0, err
		}
		if cRunID.Valid || !pRole.Valid || !pStep.Valid || !pContent.Valid || !pStop.Valid || !pCreatedRaw.Valid {
			break
		}
		if cRole != pRole.String || int64(cStep) != pStep.Int64 || cContent != pContent.String || cStop != pStop.String {
			break
		}
		pCreated, err := time.Parse(time.RFC3339Nano, pCreatedRaw.String)
		if err != nil || pCreated.UTC().After(childCreatedAt) {
			break
		}
		inheritedMaxSeq = seq
	}
	return inheritedMaxSeq, rows.Err()
}

func querySessionActionsTx(ctx context.Context, tx *sql.Tx, sessionID string, maxSeq int64, dst map[actionLookupKey]actionMeta) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT a.id, m.seq, a.tool_use_id, a.tool_name, a.resolved_target, a.state, a.result_is_error, a.result_metadata_json
		 FROM actions a JOIN messages m ON m.id = a.message_id
		 WHERE a.session_id = ? AND m.seq <= ?
		 ORDER BY m.seq ASC, a.action_index ASC`,
		sessionID, maxSeq,
	)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			actID, toolUseID, toolName, resolvedTarget, stateStr, metaRaw string
			asstSeq                                                       int64
			resIsErr                                                      int
		)
		if err := rows.Scan(&actID, &asstSeq, &toolUseID, &toolName, &resolvedTarget, &stateStr, &resIsErr, &metaRaw); err != nil {
			return err
		}
		k := actionLookupKey{assistantSeq: asstSeq, toolUseID: toolUseID}
		if _, exists := dst[k]; !exists {
			dst[k] = actionMeta{
				id: actID, toolName: toolName, resolvedTarget: resolvedTarget, state: store.ActionState(stateStr),
				resultIsError: resIsErr != 0, manualResolution: hasManualResolution(metaRaw),
			}
		}
	}
	return rows.Err()
}

func hasManualResolution(metaRaw string) bool {
	if !strings.Contains(metaRaw, "resolution_decision") {
		return false
	}
	var meta struct {
		ResolutionDecision string `json:"resolution_decision"`
	}
	if err := json.Unmarshal([]byte(metaRaw), &meta); err != nil {
		return false
	}
	return strings.TrimSpace(meta.ResolutionDecision) != ""
}

func hasLargeToolResultInRange(stored []store.StoredMessage, msgs []model.Message, afterSeq, maxSeq int64, minBytes int) bool {
	for i := range stored {
		if seq := stored[i].Seq; seq <= afterSeq {
			continue
		} else if seq > maxSeq {
			break
		}
		for _, blk := range msgs[i].Content {
			if blk.Type == model.BlockTypeToolResult && len(blk.ToolOutput) > minBytes {
				return true
			}
		}
	}
	return false
}

func measureMaskableInRange(
	stored []store.StoredMessage, msgs []model.Message, afterSeq, maxSeq int64, minBytes int,
	pairSeqs map[resultBlockCoord]int64, actions map[actionLookupKey]actionMeta,
) (count int, reclaimableTokens int64) {
	for i := range stored {
		if seq := stored[i].Seq; seq <= afterSeq {
			continue
		} else if seq > maxSeq {
			break
		}
		for j, blk := range msgs[i].Content {
			if blk.Type != model.BlockTypeToolResult || len(blk.ToolOutput) <= minBytes {
				continue
			}
			storedBlk := storedBlockFor(stored[i], j, blk)
			if _, saved, ok := maskBlockPlaceholder(storedBlk, blk, minBytes, resultBlockCoord{i, j}, pairSeqs, actions); ok {
				count++
				reclaimableTokens = addSatNonNeg(reclaimableTokens, saved)
			}
		}
	}
	return count, reclaimableTokens
}

func applyMaskWatermark(
	stored []store.StoredMessage, msgs []model.Message, watermark int64, minBytes int,
	pairSeqs map[resultBlockCoord]int64, actions map[actionLookupKey]actionMeta,
) ([]model.Message, bool) {
	if watermark <= 0 || len(msgs) == 0 {
		return msgs, false
	}
	var cloned []model.Message
	for i := range stored {
		if stored[i].Seq > watermark {
			break
		}
		for j, blk := range msgs[i].Content {
			if blk.Type != model.BlockTypeToolResult || len(blk.ToolOutput) <= minBytes {
				continue
			}
			storedBlk := storedBlockFor(stored[i], j, blk)
			placeholder, _, ok := maskBlockPlaceholder(storedBlk, blk, minBytes, resultBlockCoord{i, j}, pairSeqs, actions)
			if !ok {
				continue
			}
			if cloned == nil {
				cloned = model.CloneMessages(msgs)
			}
			cloned[i].Content[j].ToolOutput = placeholder
		}
	}
	if cloned == nil {
		return msgs, false
	}
	return cloned, true
}
