package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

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
		var (
			st  workspace.Status
			err error
		)
		switch {
		case sessionID != "":
			st, err = wsMgr.InspectSessionWorkspace(ctx, sessionID)
		case projectID != "":
			st, err = wsMgr.InspectProjectWorkspace(ctx, projectID)
		default:
			return knowledge.WorkspaceDir{}, nil
		}
		if err != nil {
			return knowledge.WorkspaceDir{}, err
		}
		if !st.Bound || st.Source == workspace.ScopeScratch {
			return knowledge.WorkspaceDir{}, nil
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
		sess, err := st.GetSession(ctx, sessionID)
		if err != nil {
			return "", err
		}
		return sess.ProjectID, nil
	}
}

type contextHookFunc func(context.Context, core.ContextHookInput) (core.ContextContribution, error)

func (f contextHookFunc) BuildContext(ctx context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
	return f(ctx, in)
}

// compactionInvalidator pairs before/after ContextHooks around context.Engine so auto Tier 2
// compaction invalidates the session's locked Layer 1 snapshot for the next request (#168 Q5).
type compactionInvalidator struct {
	ctxEng   *ctxmod.Engine
	mod      *knowledge.Module
	mu       sync.Mutex
	beforeID map[string]string
}

func newCompactionInvalidator(ctxEng *ctxmod.Engine, mod *knowledge.Module) *compactionInvalidator {
	return &compactionInvalidator{ctxEng: ctxEng, mod: mod, beforeID: make(map[string]string)}
}

func (c *compactionInvalidator) beforeHook() core.ContextHook {
	return contextHookFunc(func(ctx context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
		if sid := strings.TrimSpace(in.Session.ID); c != nil && c.ctxEng != nil && c.mod != nil && sid != "" {
			if rec, err := c.ctxEng.LatestCompaction(ctx, sid); err == nil {
				id := ""
				if rec != nil {
					id = rec.ID
				}
				c.mu.Lock()
				if len(c.beforeID) >= 1024 {
					clear(c.beforeID)
				}
				c.beforeID[sid] = id
				c.mu.Unlock()
			}
		}
		return core.ContextContribution{}, nil
	})
}

func (c *compactionInvalidator) afterHook() core.ContextHook {
	return contextHookFunc(func(ctx context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
		sid := strings.TrimSpace(in.Session.ID)
		if c == nil || c.ctxEng == nil || c.mod == nil || sid == "" {
			return core.ContextContribution{}, nil
		}
		c.mu.Lock()
		prevID, ok := c.beforeID[sid]
		delete(c.beforeID, sid)
		c.mu.Unlock()
		if ok {
			if rec, err := c.ctxEng.LatestCompaction(ctx, sid); err == nil && rec != nil && rec.ID != "" && rec.ID != prevID {
				c.mod.InvalidateSession(sid)
			}
		}
		return core.ContextContribution{}, nil
	})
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
	content, start, end, total, truncated, next := sliceMemoryLines(res.Content, req.Offset, req.Limit, tools.DefaultBlobReadMaxBytes)
	return tools.ReadKnowledgeResult{
		Path: string(res.Scope) + "/" + res.RelPath, Content: content, Version: res.Version,
		StartLine: start, EndLine: end, TotalLines: total, TotalBytes: res.SizeBytes,
		Truncated: truncated, NextOffset: next,
	}, nil
}

func (a *knowledgeToolsAdapter) WriteKnowledge(ctx context.Context, req tools.WriteKnowledgeRequest) (tools.WriteKnowledgeResult, error) {
	scope, relPath, err := a.parseTarget(req.Path, req.ExpectedVersion)
	if err != nil {
		return tools.WriteKnowledgeResult{}, err
	}
	res, err := a.mem.Write(ctx, knowledge.WriteMemoryRequest{
		Scope: scope, SessionID: req.SessionID, RelPath: relPath, Content: req.Content,
		ExpectedVersion: req.ExpectedVersion, CreateOnly: req.CreateOnly, SaveConflictDraft: false,
	})
	if err != nil {
		return tools.WriteKnowledgeResult{}, mapKnowledgeToolError(req.Path, req.ExpectedVersion, err)
	}
	return tools.WriteKnowledgeResult{
		Path: string(res.Scope) + "/" + res.RelPath, Version: res.Version,
		Created: res.Created, BytesWritten: res.BytesWritten, TotalLines: countContentLines(req.Content),
	}, nil
}

func (a *knowledgeToolsAdapter) EditKnowledge(ctx context.Context, req tools.EditKnowledgeRequest) (tools.EditKnowledgeResult, error) {
	scope, relPath, err := a.parseTarget(req.Path, req.ExpectedVersion)
	if err != nil {
		return tools.EditKnowledgeResult{}, err
	}
	res, err := a.mem.Edit(ctx, knowledge.EditMemoryRequest{
		Scope: scope, SessionID: req.SessionID, RelPath: relPath, OldText: req.OldText,
		NewText: req.NewText, ExpectedVersion: req.ExpectedVersion, ReplaceAll: req.ReplaceAll,
	})
	if err != nil {
		return tools.EditKnowledgeResult{}, mapKnowledgeToolError(req.Path, req.ExpectedVersion, err)
	}
	return tools.EditKnowledgeResult{
		Path: string(res.Scope) + "/" + res.RelPath, Version: res.Version, Replacements: res.Replacements,
	}, nil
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
			if kvc.ExpectedVersion != "" {
				out.ExpectedVersion = kvc.ExpectedVersion
			}
			out.CurrentVersion, out.Missing = kvc.CurrentVersion, kvc.Missing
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

func sliceMemoryLines(content string, offset, limit, maxBytes int) (out string, startLine, endLine, totalLines int, truncated bool, nextOffset int) {
	if content == "" {
		return "", 0, 0, 0, false, 0
	}
	rawLines := strings.SplitAfter(content, "\n")
	if len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}
	totalLines = len(rawLines)
	if offset <= 0 {
		offset = 1
	}
	if limit <= 0 {
		limit = defaultMemoryReadLimit
	}
	if offset > totalLines {
		return "", 0, 0, totalLines, false, 0
	}
	var b strings.Builder
	i, count := offset-1, 0
	for i < totalLines && count < limit && (maxBytes <= 0 || count == 0 || b.Len()+len(rawLines[i]) <= maxBytes) {
		b.WriteString(rawLines[i])
		i++
		count++
	}
	if i < totalLines {
		return b.String(), offset, i, totalLines, true, i + 1
	}
	return b.String(), offset, i, totalLines, false, 0
}
