package context

import (
	"cmp"
	"context"
	"database/sql"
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
	id, toolName string
	state        store.ActionState
}

type resultBlockCoord struct{ msgIdx, blockIdx int }

type toolUsePairingKey struct {
	runID     string
	stepNo    int
	toolUseID string
}

func maskBlockPlaceholder(
	blk model.ContentBlock,
	coord resultBlockCoord,
	pairSeqs map[resultBlockCoord]int64,
	actions map[actionLookupKey]actionMeta,
) (string, int64) {
	act, hasAct := actions[actionLookupKey{assistantSeq: pairSeqs[coord], toolUseID: blk.ToolUseID}]
	name := cmp.Or(strings.TrimSpace(blk.ToolName), strings.TrimSpace(act.toolName), "unknown")
	var placeholder string
	if hasAct && act.id != "" && act.state == store.ActionStateAccepted {
		placeholder = fmt.Sprintf(
			"[tool_result masked: tool=%s, original_bytes=%d, ref=blob://%s; use read(path=\"blob://%s\", offset=1, limit=200) to inspect full output]",
			name, len(blk.ToolOutput), act.id, act.id,
		)
	} else {
		placeholder = fmt.Sprintf("[tool_result masked: tool=%s, original_bytes=%d, ref=unavailable]", name, len(blk.ToolOutput))
	}
	return placeholder, max(int64(0), estimateStringTokens(blk.ToolOutput)-estimateStringTokens(placeholder))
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
		`SELECT a.id, m.seq, a.tool_use_id, a.tool_name, a.state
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
			actID, toolUseID, toolName, stateStr string
			asstSeq                              int64
		)
		if err := rows.Scan(&actID, &asstSeq, &toolUseID, &toolName, &stateStr); err != nil {
			return err
		}
		k := actionLookupKey{assistantSeq: asstSeq, toolUseID: toolUseID}
		if _, exists := dst[k]; !exists {
			dst[k] = actionMeta{id: actID, toolName: toolName, state: store.ActionState(stateStr)}
		}
	}
	return rows.Err()
}

func hasMaskableBlockInRange(stored []store.StoredMessage, msgs []model.Message, afterSeq, maxSeq int64, minBytes int) bool {
	for i := range stored {
		seq := stored[i].Seq
		if seq <= afterSeq {
			continue
		}
		if seq > maxSeq {
			break
		}
		for j := range msgs[i].Content {
			if blk := msgs[i].Content[j]; blk.Type == model.BlockTypeToolResult && len(blk.ToolOutput) > minBytes {
				return true
			}
		}
	}
	return false
}

func applyMaskWatermark(
	stored []store.StoredMessage,
	msgs []model.Message,
	watermark int64,
	minBytes int,
	pairSeqs map[resultBlockCoord]int64,
	actions map[actionLookupKey]actionMeta,
) ([]model.Message, bool) {
	if watermark <= 0 || len(msgs) == 0 {
		return msgs, false
	}
	var cloned []model.Message
	for i := range stored {
		if stored[i].Seq > watermark {
			break
		}
		for j := range msgs[i].Content {
			blk := msgs[i].Content[j]
			if blk.Type != model.BlockTypeToolResult || len(blk.ToolOutput) <= minBytes {
				continue
			}
			placeholder, _ := maskBlockPlaceholder(blk, resultBlockCoord{i, j}, pairSeqs, actions)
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

func selectTier1Watermark(
	allStored, activeStored []store.StoredMessage,
	activeMsgs []model.Message,
	currentWatermark, maxSafeSeq, runningTokens, hysteresisTarget int64,
	minBytes int,
	pairSeqs map[resultBlockCoord]int64,
	actions map[actionLookupKey]actionMeta,
) int64 {
	var (
		lastMaskedSeq, savedTokens int64
		hitTarget                  bool
	)
	for i := range activeStored {
		seq := activeStored[i].Seq
		if seq <= currentWatermark {
			continue
		}
		if seq > maxSafeSeq {
			break
		}
		for j := range activeMsgs[i].Content {
			blk := activeMsgs[i].Content[j]
			if blk.Type != model.BlockTypeToolResult || len(blk.ToolOutput) <= minBytes {
				continue
			}
			_, saved := maskBlockPlaceholder(blk, resultBlockCoord{i, j}, pairSeqs, actions)
			savedTokens += saved
			lastMaskedSeq = seq
		}
		if lastMaskedSeq > 0 && runningTokens-savedTokens <= hysteresisTarget {
			hitTarget = true
		}
		if hitTarget && store.ValidateSafeMessageBoundary(allStored, seq) == nil {
			return seq
		}
	}
	if lastMaskedSeq == 0 {
		return currentWatermark
	}
	for i := range allStored {
		seq := allStored[i].Seq
		if seq < lastMaskedSeq || (i+1 < len(allStored) && allStored[i+1].Seq == seq) {
			continue
		}
		if seq > maxSafeSeq {
			break
		}
		if store.ValidateSafeMessageBoundary(allStored, seq) == nil {
			return seq
		}
	}
	return maxSafeSeq
}
