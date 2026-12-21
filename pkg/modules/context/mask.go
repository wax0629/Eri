package context

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const maxForkLineageDepth = 64

type actionLookupKey struct {
	assistantSeq int64
	toolUseID    string
}

type actionMeta struct {
	id, toolName     string
	state            store.ActionState
	resultIsError    bool
	manualResolution bool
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
		msgTokens := estimateBlocksTokens(msgs[i].Content)
		if i >= minTailStart {
			tailTokens += msgTokens
			tailStart = i
			continue
		}
		if tailTokens+msgTokens > tailTokenBudget {
			break
		}
		tailTokens += msgTokens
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

func latestInteractionStartIdx(activeStored []store.StoredMessage) int {
	n := len(activeStored)
	if n <= 1 {
		return 0
	}
	i := n - 1
	switch activeStored[i].Role {
	case model.RoleToolResult:
		for i > 0 && activeStored[i-1].Role == model.RoleToolResult {
			i--
		}
		if i > 0 && activeStored[i-1].Role == model.RoleAssistant {
			i--
		}
	case model.RoleAssistant:
		if i > 0 && activeStored[i-1].Role == model.RoleUser {
			i--
		}
	case model.RoleUser:
		for i > 0 && activeStored[i-1].Role == model.RoleUser {
			i--
		}
	}
	return i
}

func maskBlockPlaceholder(
	blk model.ContentBlock,
	coord resultBlockCoord,
	pairSeqs map[resultBlockCoord]int64,
	actions map[actionLookupKey]actionMeta,
) (string, int64, bool) {
	act, hasAct := actions[actionLookupKey{assistantSeq: pairSeqs[coord], toolUseID: blk.ToolUseID}]
	// Non-readable items (missing, non-ACCEPTED, or manually resolved UNKNOWN) are never masked.
	if !hasAct || act.id == "" || act.state != store.ActionStateAccepted || act.manualResolution {
		return "", 0, false
	}
	name := cmp.Or(strings.TrimSpace(blk.ToolName), strings.TrimSpace(act.toolName), "unknown")
	status := "ok"
	if blk.IsError || act.resultIsError {
		status = "error"
	}
	placeholder := fmt.Sprintf(
		"[tool_result masked: tool=%s, status=%s, original_bytes=%d, ref=blob://%s; use read(path=\"blob://%s\", offset=1, limit=200) to inspect full output]",
		name, status, len(blk.ToolOutput), act.id, act.id,
	)
	return placeholder, max(int64(0), estimateStringTokens(blk.ToolOutput)-estimateStringTokens(placeholder)), true
}

func buildToolResultAssistantSeqs(msgs []store.StoredMessage) map[resultBlockCoord]int64 {
	pending := make(map[toolUsePairingKey][]int64)
	lastByID := make(map[string]int64)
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
					lastByID[blk.ToolUseID] = m.Seq
				}
			case model.BlockTypeToolResult:
				if seqs := pending[k]; len(seqs) > 0 {
					out[resultBlockCoord{i, j}] = seqs[0]
					if len(seqs) == 1 {
						delete(pending, k)
					} else {
						pending[k] = seqs[1:]
					}
				} else if seq, ok := lastByID[blk.ToolUseID]; ok {
					out[resultBlockCoord{i, j}] = seq
				}
			}
		}
	}
	return out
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
		// Forked child sessions preserve parent seq coordinates without duplicating actions rows.
		curID, effectiveBound := sessionID, maxSeq
		visited := map[string]struct{}{sessionID: {}}
		for range maxForkLineageDepth {
			var (
				parentNS      sql.NullString
				forkedUpToSeq int64
			)
			err := tx.QueryRowContext(ctx, `SELECT parent_session_id, forked_up_to_seq FROM sessions WHERE id = ?`, curID).Scan(&parentNS, &forkedUpToSeq)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if !parentNS.Valid || parentNS.String == "" || forkedUpToSeq <= 0 {
				return nil
			}
			parentID := parentNS.String
			if _, seen := visited[parentID]; seen {
				return nil
			}
			visited[parentID] = struct{}{}
			effectiveBound = min(effectiveBound, forkedUpToSeq)
			if err := querySessionActionsTx(ctx, tx, parentID, effectiveBound, result); err != nil {
				return err
			}
			curID = parentID
		}
		return nil
	})
	return result, err
}

func querySessionActionsTx(ctx context.Context, tx *sql.Tx, sessionID string, maxSeq int64, dst map[actionLookupKey]actionMeta) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT a.id, m.seq, a.tool_use_id, a.tool_name, a.state, a.result_is_error, a.result_metadata_json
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
			actID, toolUseID, toolName, stateStr, metaRaw string
			asstSeq                                       int64
			resIsErr                                      int
		)
		if err := rows.Scan(&actID, &asstSeq, &toolUseID, &toolName, &stateStr, &resIsErr, &metaRaw); err != nil {
			return err
		}
		k := actionLookupKey{assistantSeq: asstSeq, toolUseID: toolUseID}
		if _, exists := dst[k]; !exists {
			dst[k] = actionMeta{
				id: actID, toolName: toolName, state: store.ActionState(stateStr),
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
			if _, saved, ok := maskBlockPlaceholder(blk, resultBlockCoord{i, j}, pairSeqs, actions); ok {
				count++
				reclaimableTokens += saved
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
			placeholder, _, ok := maskBlockPlaceholder(blk, resultBlockCoord{i, j}, pairSeqs, actions)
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
