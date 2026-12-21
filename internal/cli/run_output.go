package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

type reconciledMessage struct {
	ID            string               `json:"id"`
	SessionID     string               `json:"session_id"`
	Seq           int64                `json:"seq"`
	RunID         string               `json:"run_id"`
	StepNo        int                  `json:"step_no"`
	Role          model.Role           `json:"role"`
	Content       []model.ContentBlock `json:"content"`
	Provider      string               `json:"provider"`
	WireAPI       model.WireAPI        `json:"wire_api"`
	Model         string               `json:"model"`
	ThinkingLevel model.ThinkingLevel  `json:"thinking_level,omitempty"`
	StopReason    model.StopReason     `json:"stop_reason"`
	ErrorMessage  string               `json:"error_message"`
	Usage         *model.Usage         `json:"usage"`
	Cost          model.Cost           `json:"cost"`
	Metadata      json.RawMessage      `json:"metadata"`
	CreatedAt     time.Time            `json:"created_at"`
}

type reconciledRun struct {
	ID           string             `json:"id"`
	SessionID    string             `json:"session_id"`
	Status       store.RunStatus    `json:"status"`
	CurrentStep  int                `json:"current_step"`
	Epoch        int64              `json:"epoch"`
	StopReason   model.StopReason   `json:"stop_reason"`
	ErrorMessage string             `json:"error_message"`
	UsageTotal   model.UsageSummary `json:"usage_total"`
	UpdatedAt    time.Time          `json:"updated_at"`
}

type runOutputTracker struct {
	sessionID                string
	eventID                  string
	targetRunID              string
	jsonOutput               bool
	stdout                   io.Writer
	jsonEnc                  *json.Encoder
	lastInstanceID           string
	lastEventSeq             uint64
	reconciledUpToSeq        int64
	reconciledAssistantSteps map[int]bool
	streamedByStep           map[int]*strings.Builder
	lastSeenStep             int
	deferStreamUpToStep      int
	lastTextStep             int
	wroteAnyText             bool
	lastByteNewline          bool
	runFinishedEmitted       bool
}

func newRunOutputTracker(sessionID, eventID, initialRunID, initialInstanceID string, jsonOutput bool, stdout io.Writer) *runOutputTracker {
	var enc *json.Encoder
	if jsonOutput {
		enc = json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
	}
	return &runOutputTracker{
		sessionID:                sessionID,
		eventID:                  eventID,
		targetRunID:              initialRunID,
		jsonOutput:               jsonOutput,
		stdout:                   stdout,
		jsonEnc:                  enc,
		lastInstanceID:           initialInstanceID,
		reconciledAssistantSteps: make(map[int]bool),
		streamedByStep:           make(map[int]*strings.Builder),
	}
}

func (t *runOutputTracker) setInstanceID(id string) {
	if id != "" && id != t.lastInstanceID {
		t.lastInstanceID = id
		t.lastEventSeq = 0
	}
}

func (t *runOutputTracker) deferStreamUpTo(stepNo int) {
	if stepNo > t.deferStreamUpToStep {
		t.deferStreamUpToStep = stepNo
	}
}

func (t *runOutputTracker) emitJSONEvent(ev core.Event) error {
	if !t.jsonOutput || t.jsonEnc == nil {
		return nil
	}
	return t.jsonEnc.Encode(ev)
}

func (t *runOutputTracker) handleEvent(ev core.Event) (status store.RunStatus, errMsg string, done bool, err error) {
	if ev.Type == core.EventResyncRequired {
		return "", "", false, nil
	}
	if ev.InstanceID != "" {
		t.setInstanceID(ev.InstanceID)
	}
	if ev.Seq > 0 {
		if ev.Seq <= t.lastEventSeq {
			return "", "", false, nil
		}
		t.lastEventSeq = ev.Seq
	}
	if t.sessionID != "" && ev.SessionID != "" && ev.SessionID != t.sessionID {
		return "", "", false, nil
	}

	switch ev.Type {
	case core.EventInboxUpdated:
		var data core.InboxEventData
		if len(ev.Data) > 0 && json.Unmarshal(ev.Data, &data) == nil {
			if t.eventID != "" && data.EventID != t.eventID {
				return "", "", false, nil
			}
			if data.RunID != "" {
				t.targetRunID = data.RunID
			}
			if err := t.emitJSONEvent(ev); err != nil {
				return "", "", false, err
			}
			if data.Status == store.InboxEventStatusDiscarded {
				return store.RunStatusFailed, "inbox event was discarded before execution", true, nil
			}
		}
		return "", "", false, nil

	case core.EventRunStarted,
		core.EventRunStepStarted,
		core.EventStreamEvent,
		core.EventMessageAppended,
		core.EventActionUpdated,
		core.EventRunFinished:
		if t.targetRunID == "" || ev.RunID != t.targetRunID {
			return "", "", false, nil
		}
		if ev.StepNo > t.lastSeenStep {
			t.lastSeenStep = ev.StepNo
		}
		if ev.Type == core.EventStreamEvent && t.reconciledAssistantSteps[ev.StepNo] {
			return "", "", false, nil
		}
		var (
			msgData    core.MessageEventData
			hasMsgData bool
		)
		if ev.Type == core.EventMessageAppended && len(ev.Data) > 0 && json.Unmarshal(ev.Data, &msgData) == nil {
			hasMsgData = true
			if msgData.StepNo > t.lastSeenStep {
				t.lastSeenStep = msgData.StepNo
			}
			if msgData.Seq > 0 && msgData.Seq <= t.reconciledUpToSeq {
				return "", "", false, nil
			}
		}
		if ev.Type != core.EventRunFinished || !t.runFinishedEmitted {
			if err := t.emitJSONEvent(ev); err != nil {
				return "", "", false, err
			}
		}

		switch ev.Type {
		case core.EventStreamEvent:
			if !t.jsonOutput && ev.Stream != nil && ev.Stream.Type == model.StreamEventTextDelta {
				if ev.StepNo <= t.deferStreamUpToStep {
					return "", "", false, nil
				}
				if err := t.writeStreamDelta(ev.StepNo, ev.Stream.Delta); err != nil {
					return "", "", false, err
				}
			}
		case core.EventMessageAppended:
			if hasMsgData {
				if t.jsonOutput {
					if msgData.Seq > t.reconciledUpToSeq {
						t.reconciledUpToSeq = msgData.Seq
					}
					if msgData.Role == model.RoleAssistant {
						t.reconciledAssistantSteps[msgData.StepNo] = true
					}
				} else if err := t.reconcileOneMessage(msgData.Seq, msgData.StepNo, msgData.Role, msgData.Content); err != nil {
					return "", "", false, err
				}
			}
		case core.EventRunFinished:
			t.runFinishedEmitted = true
			var data core.RunEventData
			if len(ev.Data) > 0 {
				if err := json.Unmarshal(ev.Data, &data); err == nil {
					return data.Status, data.ErrorMessage, true, nil
				}
			}
			return store.RunStatusFailed, "malformed run.finished event payload", true, nil
		}
	}
	return "", "", false, nil
}

func (t *runOutputTracker) reconcileMessages(msgs []reconciledMessage) error {
	if t.targetRunID == "" {
		return nil
	}
	for i := range msgs {
		m := msgs[i]
		if m.RunID != t.targetRunID || m.Seq <= t.reconciledUpToSeq {
			continue
		}
		if t.jsonOutput {
			content := m.Content
			if content == nil {
				content = []model.ContentBlock{}
			}
			raw, err := json.Marshal(core.MessageEventData{
				MessageID:     m.ID,
				SessionID:     m.SessionID,
				Seq:           m.Seq,
				RunID:         m.RunID,
				StepNo:        m.StepNo,
				Role:          m.Role,
				Content:       content,
				Provider:      m.Provider,
				WireAPI:       m.WireAPI,
				Model:         m.Model,
				ThinkingLevel: m.ThinkingLevel,
				StopReason:    m.StopReason,
				ErrorMessage:  m.ErrorMessage,
				Usage:         m.Usage.Clone(),
				Cost:          m.Cost.Clone(),
				Metadata:      normalizeCLIMessageMetadata(m.Metadata),
			})
			if err != nil {
				return err
			}
			ts := m.CreatedAt
			if ts.IsZero() {
				ts = time.Now().UTC()
			}
			if err := t.emitJSONEvent(core.Event{
				InstanceID: t.lastInstanceID,
				Seq:        0,
				Type:       core.EventMessageAppended,
				Timestamp:  ts.UTC(),
				SessionID:  m.SessionID,
				RunID:      m.RunID,
				StepNo:     m.StepNo,
				Data:       raw,
			}); err != nil {
				return err
			}
			t.reconciledUpToSeq = m.Seq
			if m.Role == model.RoleAssistant {
				t.reconciledAssistantSteps[m.StepNo] = true
			}
			continue
		}
		if err := t.reconcileOneMessage(m.Seq, m.StepNo, m.Role, m.Content); err != nil {
			return err
		}
	}
	return nil
}

func (t *runOutputTracker) emitRecoveredRunFinished(run reconciledRun) error {
	if !t.jsonOutput || t.runFinishedEmitted {
		return nil
	}
	t.runFinishedEmitted = true
	raw, err := json.Marshal(core.RunEventData{
		RunID:        run.ID,
		SessionID:    run.SessionID,
		Status:       run.Status,
		CurrentStep:  run.CurrentStep,
		Epoch:        run.Epoch,
		StopReason:   run.StopReason,
		ErrorMessage: run.ErrorMessage,
		UsageTotal:   run.UsageTotal.Clone(),
	})
	if err != nil {
		return err
	}
	ts := run.UpdatedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	return t.emitJSONEvent(core.Event{
		InstanceID: t.lastInstanceID,
		Seq:        0,
		Type:       core.EventRunFinished,
		Timestamp:  ts.UTC(),
		SessionID:  run.SessionID,
		RunID:      run.ID,
		Data:       raw,
	})
}

func (t *runOutputTracker) reconcileOneMessage(seq int64, stepNo int, role model.Role, content []model.ContentBlock) error {
	if seq > t.reconciledUpToSeq {
		t.reconciledUpToSeq = seq
	}
	if role != model.RoleAssistant {
		return nil
	}
	t.reconciledAssistantSteps[stepNo] = true
	var fullBuf strings.Builder
	for _, blk := range content {
		if blk.Type == model.BlockTypeText && blk.Text != "" {
			fullBuf.WriteString(blk.Text)
		}
	}
	fullText := fullBuf.String()
	if fullText == "" {
		return nil
	}
	already := ""
	if sb := t.streamedByStep[stepNo]; sb != nil {
		already = sb.String()
	}
	if strings.HasPrefix(fullText, already) {
		missing := fullText[len(already):]
		if missing != "" {
			return t.writeStreamDelta(stepNo, missing)
		}
		return nil
	}
	if already == "" {
		return t.writeStreamDelta(stepNo, fullText)
	}
	return nil
}

func (t *runOutputTracker) writeStreamDelta(stepNo int, delta string) error {
	if delta == "" {
		return nil
	}
	if t.wroteAnyText && t.lastTextStep != 0 && stepNo != t.lastTextStep && !t.lastByteNewline {
		if _, err := io.WriteString(t.stdout, "\n"); err != nil {
			return err
		}
		t.lastByteNewline = true
	}
	if _, err := io.WriteString(t.stdout, delta); err != nil {
		return err
	}
	sb := t.streamedByStep[stepNo]
	if sb == nil {
		sb = &strings.Builder{}
		t.streamedByStep[stepNo] = sb
	}
	sb.WriteString(delta)
	t.lastTextStep = stepNo
	t.wroteAnyText = true
	t.lastByteNewline = delta[len(delta)-1] == '\n'
	return nil
}

func (t *runOutputTracker) finish(status store.RunStatus, errMsg string, stderr io.Writer) int {
	if !t.jsonOutput && t.wroteAnyText && !t.lastByteNewline {
		if _, err := io.WriteString(t.stdout, "\n"); err != nil {
			_, _ = fmt.Fprintf(stderr, "write output failed: %v\n", err)
			return 1
		}
		t.lastByteNewline = true
	}
	switch status {
	case store.RunStatusCompleted:
		return 0
	case store.RunStatusAborted:
		if strings.TrimSpace(errMsg) != "" {
			_, _ = fmt.Fprintf(stderr, "run %s aborted: %s\n", t.targetRunID, errMsg)
		} else {
			_, _ = fmt.Fprintf(stderr, "run %s aborted\n", t.targetRunID)
		}
		return 1
	default:
		if strings.TrimSpace(errMsg) != "" {
			_, _ = fmt.Fprintf(stderr, "run %s failed: %s\n", t.targetRunID, errMsg)
		} else {
			_, _ = fmt.Fprintf(stderr, "run %s failed (status=%s)\n", t.targetRunID, status)
		}
		return 1
	}
}

func storedMessagesToReconciled(msgs []store.StoredMessage) []reconciledMessage {
	out := make([]reconciledMessage, len(msgs))
	for i := range msgs {
		m := msgs[i]
		out[i] = reconciledMessage{
			ID:            m.ID,
			SessionID:     m.SessionID,
			Seq:           m.Seq,
			RunID:         m.RunID,
			StepNo:        m.StepNo,
			Role:          m.Role,
			Content:       m.Content,
			Provider:      m.Provider,
			WireAPI:       m.WireAPI,
			Model:         m.Model,
			ThinkingLevel: m.ThinkingLevel,
			StopReason:    m.StopReason,
			ErrorMessage:  m.ErrorMessage,
			Usage:         m.Usage,
			Cost:          m.Cost,
			Metadata:      normalizeCLIMessageMetadata(m.Metadata),
			CreatedAt:     m.CreatedAt,
		}
	}
	return out
}

func normalizeCLIMessageMetadata(raw json.RawMessage) json.RawMessage {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		return append(json.RawMessage(nil), trimmed...)
	}
	return json.RawMessage("{}")
}

func storeRunToReconciled(r store.Run) reconciledRun {
	return reconciledRun{
		ID:           r.ID,
		SessionID:    r.SessionID,
		Status:       r.Status,
		CurrentStep:  r.CurrentStep,
		Epoch:        r.Epoch,
		StopReason:   r.StopReason,
		ErrorMessage: r.ErrorMessage,
		UsageTotal:   r.UsageTotal,
		UpdatedAt:    r.UpdatedAt,
	}
}
