package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/store"
	ctxmod "github.com/wax0629/eri/pkg/modules/context"
	"github.com/wax0629/eri/pkg/modules/knowledge"
	"github.com/wax0629/eri/pkg/modules/workspace"
	"github.com/wax0629/eri/pkg/tools"
)

const defaultMemoryReadLimit = 500

func newWorkspaceKnowledgeResolver(wsMgr *workspace.Manager) knowledge.WorkspaceDirResolver {
	if wsMgr == nil {
		return nil
	}
	return func(ctx context.Context, sessionID, projectID string) (knowledge.WorkspaceDir, error) {
		var st workspace.Status
		var err error
		if sessionID != "" {
			st, err = wsMgr.InspectSessionWorkspace(ctx, sessionID)
		} else if projectID != "" {
			st, err = wsMgr.InspectProjectWorkspace(ctx, projectID)
		}
		if err != nil || !st.Bound || st.Source == workspace.ScopeScratch {
			return knowledge.WorkspaceDir{}, err
		}
		if !st.DirReady || strings.TrimSpace(st.RootPath) == "" {
			return knowledge.WorkspaceDir{Bound: true}, nil
		}
		return knowledge.WorkspaceDir{Dir: st.RootPath, Bound: true, DirReady: true}, nil
	}
}

func newStoreSessionProjectResolver(st *store.Store) knowledge.SessionProjectResolver {
	if st == nil {
		return nil
	}
	return func(ctx context.Context, sessionID string) (string, error) {
		s, err := st.GetSession(ctx, sessionID)
		return s.ProjectID, err
	}
}

// knowledgeContextHook coordinates knowledge Layer 1 with context.Engine so auto Tier 2
// compaction (or directory unbind during summarization) refreshes Layer 1 before the very first
// outgoing main request without double-summarizing (#168 Q5).
type knowledgeContextHook struct {
	know   *knowledge.Module
	ctxEng *ctxmod.Engine
	ctxCfg ctxmod.Config
	mu     sync.Mutex
	seenID map[string]string
}

func newKnowledgeContextHook(know *knowledge.Module, ctxEng *ctxmod.Engine, ctxCfg ctxmod.Config) *knowledgeContextHook {
	return &knowledgeContextHook{know: know, ctxEng: ctxEng, ctxCfg: ctxCfg, seenID: make(map[string]string)}
}

func (h *knowledgeContextHook) syncCompaction(ctx context.Context, sid string) bool {
	if h == nil || h.ctxEng == nil || h.know == nil || sid == "" {
		return false
	}
	rec, err := h.ctxEng.LatestCompaction(ctx, sid)
	if err != nil {
		return false
	}
	curID := ""
	if rec != nil {
		curID = rec.ID
	}
	h.mu.Lock()
	prevID, ok := h.seenID[sid]
	if !ok && len(h.seenID) >= 1024 {
		for k := range h.seenID {
			if k != sid {
				delete(h.seenID, k)
				break
			}
		}
	}
	h.seenID[sid] = curID
	h.mu.Unlock()
	if ok && curID != prevID {
		h.know.InvalidateSession(sid)
		return true
	}
	return false
}

func (h *knowledgeContextHook) BuildContext(ctx context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
	sid := strings.TrimSpace(in.Session.ID)
	h.syncCompaction(ctx, sid)
	knowContrib, err := h.know.BuildContext(ctx, in)
	if err != nil {
		return core.ContextContribution{}, err
	}
	knowSegs := knowContrib.Layer1Segments
	ctxIn := in
	ctxIn.Layer1System = joinNonEmptyLayer1(in.Layer1System, knowSegs...)
	ctxContrib, err := h.ctxEng.BuildContext(ctx, ctxIn)
	if err != nil {
		return core.ContextContribution{ExtraUsageRecords: ctxContrib.ExtraUsageRecords}, err
	}
	compacted := len(in.StoredMessages) > 0 && in.Provider != nil && h.syncCompaction(ctx, sid)
	if compacted || len(ctxContrib.ExtraUsageRecords) > 0 {
		refreshed, rErr := h.know.BuildContext(ctx, in)
		if rErr != nil {
			return core.ContextContribution{ExtraUsageRecords: ctxContrib.ExtraUsageRecords}, rErr
		}
		if compacted || !slices.Equal(refreshed.Layer1Segments, knowSegs) {
			knowSegs = refreshed.Layer1Segments
			newL1 := joinNonEmptyLayer1(in.Layer1System, knowSegs...)
			// Re-sync context_layer1_events and masking with Provider=nil so no second Tier 2 call occurs.
			recheckIn := in
			recheckIn.Layer1System, recheckIn.Provider = newL1, nil
			recheckContrib, rcErr := h.ctxEng.BuildContext(ctx, recheckIn)
			if rcErr != nil {
				return core.ContextContribution{ExtraUsageRecords: ctxContrib.ExtraUsageRecords}, rcErr
			}
			ctxContrib.Layer2Summary, ctxContrib.Layer3Messages, ctxContrib.Layer4Entries = recheckContrib.Layer2Summary, recheckContrib.Layer3Messages, recheckContrib.Layer4Entries
			thresholds := ctxmod.ComputeThresholds(in.ModelSpec, h.ctxCfg)
			msgs := ctxContrib.Layer3Messages
			if msgs == nil {
				msgs = in.Messages
			}
			est := ctxmod.EstimateInputTokens(ctxmod.EstimateInput{
				ModelSpec: in.ModelSpec, Layer1System: newL1, Tools: in.Tools,
				Layer2Summary: ctxContrib.Layer2Summary, Messages: msgs,
				Layer4Prompts: in.Layer4Prompts, ForceColdStart: true,
			})
			if est.Tokens > thresholds.HardInputLimit {
				return core.ContextContribution{ExtraUsageRecords: ctxContrib.ExtraUsageRecords}, &core.ContextExhaustedError{
					Reason:          "refreshed Layer 1 after compaction exceeds hard model input limit",
					EstimatedTokens: est.Tokens, HardLimitTokens: thresholds.HardInputLimit,
					Suggestion: "use /handoff to continue in a fresh session, /fork from an earlier turn, or switch to a larger-window model",
				}
			}
		}
	}
	return core.ContextContribution{
		Layer1Segments:    knowSegs,
		Layer2Summary:     ctxContrib.Layer2Summary,
		Layer3Messages:    ctxContrib.Layer3Messages,
		Layer4Entries:     append(slices.Clone(knowContrib.Layer4Entries), ctxContrib.Layer4Entries...),
		ExtraUsageRecords: ctxContrib.ExtraUsageRecords,
	}, nil
}

func joinNonEmptyLayer1(base string, segments ...string) string {
	parts := make([]string, 0, 1+len(segments))
	if trimmed := strings.TrimSpace(base); trimmed != "" {
		parts = append(parts, trimmed)
	}
	for _, seg := range segments {
		if trimmed := strings.TrimSpace(seg); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, "\n\n")
}

type knowledgeToolsAdapter struct{ mem knowledge.MemoryStore }

var (
	_ tools.KnowledgeReader = (*knowledgeToolsAdapter)(nil)
	_ tools.KnowledgeWriter = (*knowledgeToolsAdapter)(nil)
	_ tools.KnowledgeEditor = (*knowledgeToolsAdapter)(nil)
)

func newKnowledgeToolsAdapter(mem knowledge.MemoryStore) *knowledgeToolsAdapter {
	return &knowledgeToolsAdapter{mem: mem}
}

func (a *knowledgeToolsAdapter) parseTarget(rawPath, expected string) (knowledge.MemoryScope, string, error) {
	if a == nil || a.mem == nil {
		return "", "", fmt.Errorf("%w: knowledge memory store is not configured", tools.ErrCapabilityUnavailable)
	}
	scope, relPath, err := knowledge.ParseMemoryURI(rawPath)
	if err != nil {
		return "", "", mapKnowledgeToolError(rawPath, expected, err)
	}
	return scope, relPath, nil
}

func (a *knowledgeToolsAdapter) ReadKnowledge(ctx context.Context, req tools.ReadKnowledgeRequest) (tools.ReadKnowledgeResult, error) {
	scope, relPath, err := a.parseTarget(req.Path, "")
	if err != nil {
		return tools.ReadKnowledgeResult{}, err
	}
	res, err := a.mem.Read(ctx, knowledge.ReadMemoryRequest{Scope: scope, SessionID: req.SessionID, RelPath: relPath})
	if err != nil {
		return tools.ReadKnowledgeResult{}, mapKnowledgeToolError(req.Path, "", err)
	}
	content, start, end, total, truncated, next, wrapped := sliceMemoryLines(res.Content, req.Offset, req.Limit, tools.DefaultBlobReadMaxBytes)
	return tools.ReadKnowledgeResult{
		Path: string(res.Scope) + "/" + res.RelPath, Content: content, Version: res.Version,
		StartLine: start, EndLine: end, TotalLines: total, TotalBytes: res.SizeBytes, Truncated: truncated, NextOffset: next, WrappedLongLines: wrapped,
	}, nil
}

func (a *knowledgeToolsAdapter) WriteKnowledge(ctx context.Context, req tools.WriteKnowledgeRequest) (tools.WriteKnowledgeResult, error) {
	scope, relPath, err := a.parseTarget(req.Path, req.ExpectedVersion)
	if err != nil {
		return tools.WriteKnowledgeResult{}, err
	}
	res, err := a.mem.Write(ctx, knowledge.WriteMemoryRequest{
		Scope: scope, SessionID: req.SessionID, RelPath: relPath, Content: req.Content, ExpectedVersion: req.ExpectedVersion, CreateOnly: req.CreateOnly,
	})
	if err != nil {
		return tools.WriteKnowledgeResult{}, mapKnowledgeToolError(req.Path, req.ExpectedVersion, err)
	}
	return tools.WriteKnowledgeResult{Path: string(res.Scope) + "/" + res.RelPath, Version: res.Version, Created: res.Created, BytesWritten: res.BytesWritten, TotalLines: countContentLines(req.Content)}, nil
}

func (a *knowledgeToolsAdapter) EditKnowledge(ctx context.Context, req tools.EditKnowledgeRequest) (tools.EditKnowledgeResult, error) {
	scope, relPath, err := a.parseTarget(req.Path, req.ExpectedVersion)
	if err != nil {
		return tools.EditKnowledgeResult{}, err
	}
	res, err := a.mem.Edit(ctx, knowledge.EditMemoryRequest{
		Scope: scope, SessionID: req.SessionID, RelPath: relPath, OldText: req.OldText, NewText: req.NewText, ExpectedVersion: req.ExpectedVersion, ReplaceAll: req.ReplaceAll,
	})
	if err != nil {
		return tools.EditKnowledgeResult{}, mapKnowledgeToolError(req.Path, req.ExpectedVersion, err)
	}
	return tools.EditKnowledgeResult{Path: string(res.Scope) + "/" + res.RelPath, Version: res.Version, Replacements: res.Replacements}, nil
}

func mapKnowledgeToolError(path, expected string, err error) error {
	var secErr *knowledge.SecretDetectedError
	if errors.As(err, &secErr) && secErr != nil {
		return &tools.SecretDetectedError{Path: path, Rule: secErr.Rule}
	}
	if errors.Is(err, knowledge.ErrSecretDetected) {
		return &tools.SecretDetectedError{Path: path}
	}
	if errors.Is(err, knowledge.ErrVersionConflict) {
		out := &tools.VersionConflictError{Path: path, ExpectedVersion: expected}
		var kvc *knowledge.VersionConflictError
		if errors.As(err, &kvc) && kvc != nil {
			out.ExpectedVersion, out.CurrentVersion, out.Missing = cmp.Or(kvc.ExpectedVersion, expected), kvc.CurrentVersion, kvc.Missing
		}
		return out
	}
	switch {
	case errors.Is(err, knowledge.ErrAlreadyExists):
		return fmt.Errorf("%w: %w", tools.ErrAlreadyExists, err)
	case errors.Is(err, knowledge.ErrNotFound):
		return fmt.Errorf("%w: %w", tools.ErrNotFound, err)
	case errors.Is(err, knowledge.ErrEditTargetNotFound):
		return fmt.Errorf("%w: %w", tools.ErrEditMatchNotFound, err)
	case errors.Is(err, knowledge.ErrEditTargetAmbiguous):
		return &tools.AmbiguousMatchError{Path: path}
	case errors.Is(err, knowledge.ErrNoProject):
		return fmt.Errorf("%w: session has no project attached; project-scoped memory requires a project_id (use memory://global/... instead)", tools.ErrInvalidResourceTarget)
	case errors.Is(err, knowledge.ErrInvalidPath), errors.Is(err, knowledge.ErrInvalidInput):
		return fmt.Errorf("%w: %w", tools.ErrInvalidResourceTarget, err)
	case errors.Is(err, knowledge.ErrInvalidConfig):
		return fmt.Errorf("%w: %w", tools.ErrCapabilityUnavailable, err)
	default:
		return err
	}
}

func sliceMemoryLines(content string, offset, limit, maxBytes int) (out string, startLine, endLine, totalLines int, truncated bool, nextOffset int, wrapped bool) {
	if content == "" {
		return "", 0, 0, 0, false, 0, false
	}
	rawLines := strings.SplitAfter(content, "\n")
	if len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}
	lines := rawLines
	if maxBytes > 0 {
		lines = make([]string, 0, len(rawLines))
		for _, ln := range rawLines {
			for len(ln) > maxBytes {
				wrapped = true
				cut := maxBytes
				for cut > 0 && !utf8.RuneStart(ln[cut]) {
					cut--
				}
				if cut == 0 {
					_, cut = utf8.DecodeRuneInString(ln)
				}
				lines, ln = append(lines, ln[:cut]), ln[cut:]
			}
			if len(ln) > 0 {
				lines = append(lines, ln)
			}
		}
	}
	totalLines, offset = len(lines), max(1, offset)
	if limit <= 0 {
		limit = defaultMemoryReadLimit
	}
	if offset > totalLines {
		return "", 0, 0, totalLines, false, 0, wrapped
	}
	var b strings.Builder
	i := offset - 1
	for i < totalLines && i-(offset-1) < limit && (maxBytes <= 0 || b.Len() == 0 || b.Len()+len(lines[i]) <= maxBytes) {
		b.WriteString(lines[i])
		i++
	}
	if i < totalLines {
		return b.String(), offset, i, totalLines, true, i + 1, wrapped
	}
	return b.String(), offset, i, totalLines, false, 0, wrapped
}
