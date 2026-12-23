package server

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/wax0629/eri/internal/builtin"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/knowledge"
)

// BuiltinSkillsFS exposes the embedded factory skills filesystem for host startup sync.
func BuiltinSkillsFS() (fs.FS, error) { return builtin.SkillsFS() }

type (
	memoryItemResponse struct {
		Path      string    `json:"path"`
		Version   string    `json:"version"`
		SizeBytes int64     `json:"size_bytes"`
		Lines     int       `json:"lines"`
		UpdatedAt time.Time `json:"updated_at"`
		IsIndex   bool      `json:"is_index"`
	}
	listMemoryResponse struct {
		Scope     knowledge.MemoryScope `json:"scope"`
		ProjectID string                `json:"project_id,omitempty"`
		Items     []memoryItemResponse  `json:"items"`
	}
	memoryFileResponse struct {
		Scope     knowledge.MemoryScope `json:"scope"`
		ProjectID string                `json:"project_id,omitempty"`
		Path      string                `json:"path"`
		Content   string                `json:"content"`
		Version   string                `json:"version"`
		SizeBytes int64                 `json:"size_bytes"`
		Lines     int                   `json:"lines"`
		UpdatedAt time.Time             `json:"updated_at"`
	}
	putMemoryFileRequest struct {
		Scope             patchField[string] `json:"scope"`
		ProjectID         patchField[string] `json:"project_id"`
		Path              patchField[string] `json:"path"`
		Content           patchField[string] `json:"content"`
		ExpectedVersion   patchField[string] `json:"expected_version"`
		CreateOnly        patchField[bool]   `json:"create_only"`
		SaveConflictDraft patchField[bool]   `json:"save_conflict_draft"`
	}
	putMemoryFileResponse struct {
		Scope        knowledge.MemoryScope `json:"scope"`
		ProjectID    string                `json:"project_id,omitempty"`
		Path         string                `json:"path"`
		Created      bool                  `json:"created"`
		Version      string                `json:"version"`
		BytesWritten int                   `json:"bytes_written"`
	}
	skillItemResponse struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Source      string `json:"source"`
		Path        string `json:"path"`
		Archived    bool   `json:"archived"`
	}
	agentsMDResponse struct {
		Path       string `json:"path"`
		Loaded     bool   `json:"loaded"`
		Truncated  bool   `json:"truncated"`
		Lines      int    `json:"lines"`
		TotalLines int    `json:"total_lines"`
	}
	listSkillsResponse struct {
		Items    []skillItemResponse `json:"items"`
		AgentsMD agentsMDResponse    `json:"agents_md"`
	}
)

func (s *Server) registerKnowledgeRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/memory", serveAPIJSON(s.listMemory))
	mux.HandleFunc("GET /api/memory/file", serveAPIJSON(s.getMemoryFile))
	mux.HandleFunc("PUT /api/memory/file", serveAPIJSON(s.putMemoryFile))
	mux.HandleFunc("DELETE /api/memory/file", serveAPIJSON(s.deleteMemoryFile))
	mux.HandleFunc("GET /api/skills", serveAPIJSON(s.getSkills))
}

func serveAPIJSON(fn func(http.ResponseWriter, *http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		payload, err := fn(w, r)
		if err != nil {
			writeAPIError(w, err)
			return
		}
		if payload == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusOK, payload)
	}
}

func (s *Server) listMemory(_ http.ResponseWriter, r *http.Request) (any, error) {
	_, scope, pid, err := s.parseMemoryScopeQuery(r)
	if err != nil {
		return nil, err
	}
	listed, err := s.knowledge.Memory().List(r.Context(), knowledge.ListMemoryRequest{Scope: scope, ProjectID: pid})
	if err != nil {
		return nil, err
	}
	items := make([]memoryItemResponse, len(listed.Items))
	for i, it := range listed.Items {
		items[i] = memoryItemResponse{Path: it.RelPath, Version: it.Version, SizeBytes: it.SizeBytes, Lines: it.Lines, UpdatedAt: it.UpdatedAt.UTC(), IsIndex: it.RelPath == "MEMORY.md"}
	}
	return listMemoryResponse{Scope: scope, ProjectID: pid, Items: items}, nil
}

func (s *Server) getMemoryFile(_ http.ResponseWriter, r *http.Request) (any, error) {
	q, scope, pid, err := s.parseMemoryScopeQuery(r)
	if err != nil {
		return nil, err
	}
	relPath, err := queryValue(q, "path", true, false)
	if err != nil {
		return nil, err
	}
	res, err := s.knowledge.Memory().Read(r.Context(), knowledge.ReadMemoryRequest{Scope: scope, ProjectID: pid, RelPath: relPath})
	if err != nil {
		return nil, err
	}
	return memoryFileResponse{Scope: res.Scope, ProjectID: res.ProjectID, Path: res.RelPath, Content: res.Content, Version: res.Version, SizeBytes: res.SizeBytes, Lines: res.Lines, UpdatedAt: res.UpdatedAt.UTC()}, nil
}

func (s *Server) putMemoryFile(w http.ResponseWriter, r *http.Request) (any, error) {
	req, err := decodeJSONObject[putMemoryFileRequest](w, r)
	if err != nil {
		return nil, err
	}
	writeReq, err := s.validatePutMemoryRequest(r.Context(), req)
	if err != nil {
		return nil, err
	}
	res, err := s.knowledge.Memory().Write(r.Context(), writeReq)
	if err != nil {
		return nil, err
	}
	return putMemoryFileResponse{Scope: res.Scope, ProjectID: res.ProjectID, Path: res.RelPath, Created: res.Created, Version: res.Version, BytesWritten: res.BytesWritten}, nil
}

func (s *Server) deleteMemoryFile(_ http.ResponseWriter, r *http.Request) (any, error) {
	q, scope, pid, err := s.parseMemoryScopeQuery(r)
	if err != nil {
		return nil, err
	}
	relPath, err := queryValue(q, "path", true, false)
	if err != nil {
		return nil, err
	}
	expected, err := queryValue(q, "expected_version", true, false)
	if err != nil || strings.TrimSpace(expected) == "" {
		return nil, cmp.Or(err, error(invalidFieldError("expected_version", "expected_version query parameter is required")))
	}
	return nil, s.knowledge.Memory().Delete(r.Context(), knowledge.DeleteMemoryRequest{Scope: scope, ProjectID: pid, RelPath: relPath, ExpectedVersion: expected})
}

func (s *Server) getSkills(_ http.ResponseWriter, r *http.Request) (any, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid query string", nil)
	}
	sid, err := queryValue(q, "session_id", false, true)
	if err != nil {
		return nil, err
	}
	pid, err := queryValue(q, "project_id", false, true)
	if err != nil {
		return nil, err
	}
	if sid != "" && pid != "" {
		return nil, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "specify either session_id or project_id, not both", nil)
	}
	if err := s.verifyTargetExists(r.Context(), sid, pid); err != nil {
		return nil, err
	}
	res, err := s.knowledge.ListSkills(r.Context(), knowledge.ListSkillsRequest{SessionID: sid, ProjectID: pid})
	if err != nil {
		return nil, err
	}
	items := make([]skillItemResponse, len(res.Items))
	for i, it := range res.Items {
		items[i] = skillItemResponse{Name: it.Name, Description: it.Description, Source: cmp.Or(it.SourceLabel, string(it.Source)), Path: it.Path, Archived: it.Archived}
	}
	agents := agentsMDResponse{Path: res.AgentsMD.Path, Loaded: res.AgentsMD.Loaded, Truncated: res.AgentsMD.Truncated}
	if res.AgentsMD.Loaded && res.AgentsMD.Path != "" {
		agents.Lines, agents.TotalLines = inspectAgentsMDLines(res.AgentsMD.Path, res.AgentsMD.Truncated)
	}
	return listSkillsResponse{Items: items, AgentsMD: agents}, nil
}

func (s *Server) verifyTargetExists(ctx context.Context, sid, pid string) error {
	if sid == "" && pid == "" {
		return nil
	}
	st, err := s.sessionStore()
	if err != nil {
		return err
	}
	if sid != "" {
		_, err = st.GetSession(ctx, sid)
	} else {
		_, err = st.GetProject(ctx, pid)
	}
	return err
}

func queryValue(q url.Values, name string, required, idFormat bool) (string, error) {
	val, ok, err := singleQueryValue(q, name)
	if err != nil || !ok || val == "" {
		if err == nil && required {
			err = invalidFieldError(name, name+" query parameter is required")
		}
		return "", err
	}
	if idFormat && (strings.IndexFunc(val, unicode.IsSpace) >= 0 || hasControlRune(val)) {
		return "", invalidFieldError(name, "invalid "+name+" format")
	}
	return val, nil
}

func (s *Server) parseMemoryScopeQuery(r *http.Request) (url.Values, knowledge.MemoryScope, string, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, "", "", newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid query string", nil)
	}
	rawScope, err := queryValue(q, "scope", true, false)
	if err != nil {
		return nil, "", "", err
	}
	pid, err := queryValue(q, "project_id", false, true)
	if err != nil {
		return nil, "", "", err
	}
	scope, pid, err := s.verifyMemoryScope(r.Context(), rawScope, pid)
	return q, scope, pid, err
}

func (s *Server) verifyMemoryScope(ctx context.Context, rawScope, projectID string) (knowledge.MemoryScope, string, error) {
	switch scope := knowledge.MemoryScope(rawScope); {
	case !scope.IsValid():
		return "", "", invalidFieldError("scope", "scope must be global or project")
	case scope == knowledge.ScopeGlobal && projectID != "":
		return "", "", invalidFieldError("project_id", "project_id is not allowed when scope is global")
	case scope == knowledge.ScopeGlobal:
		return scope, "", nil
	case projectID == "":
		return "", "", invalidFieldError("project_id", "project_id is required when scope is project")
	case strings.IndexFunc(projectID, unicode.IsSpace) >= 0 || hasControlRune(projectID):
		return "", "", invalidFieldError("project_id", "invalid project_id format")
	default:
		return scope, projectID, s.verifyTargetExists(ctx, "", projectID)
	}
}

func (s *Server) validatePutMemoryRequest(ctx context.Context, req putMemoryFileRequest) (knowledge.WriteMemoryRequest, error) {
	for _, c := range []struct {
		n string
		v bool
	}{{"scope", req.Scope.null}, {"project_id", req.ProjectID.null}, {"path", req.Path.null}, {"content", req.Content.null}, {"expected_version", req.ExpectedVersion.null}, {"create_only", req.CreateOnly.null}, {"save_conflict_draft", req.SaveConflictDraft.null}} {
		if c.v {
			return knowledge.WriteMemoryRequest{}, invalidFieldError(c.n, c.n+" must not be null")
		}
	}
	switch {
	case !req.Scope.set || req.Scope.value == "":
		return knowledge.WriteMemoryRequest{}, invalidFieldError("scope", "scope is required")
	case !req.Path.set || req.Path.value == "":
		return knowledge.WriteMemoryRequest{}, invalidFieldError("path", "path is required")
	case !req.Content.set:
		return knowledge.WriteMemoryRequest{}, invalidFieldError("content", "content is required")
	case req.ExpectedVersion.value != "" && strings.TrimSpace(req.ExpectedVersion.value) == "":
		return knowledge.WriteMemoryRequest{}, invalidFieldError("expected_version", "expected_version must not be whitespace-only")
	}
	scope, pid, err := s.verifyMemoryScope(ctx, req.Scope.value, req.ProjectID.value)
	return knowledge.WriteMemoryRequest{
		Scope: scope, ProjectID: pid, RelPath: req.Path.value, Content: req.Content.value,
		ExpectedVersion: strings.TrimSpace(req.ExpectedVersion.value), CreateOnly: req.CreateOnly.value, SaveConflictDraft: req.SaveConflictDraft.value,
	}, err
}

func (s *Server) effectiveLayer1System(ctx context.Context, sess store.Session) (string, error) {
	var parts []string
	if base := strings.TrimSpace(s.runtime.SystemPrompt()); base != "" {
		parts = append(parts, base)
	}
	if s.knowledge != nil {
		segs, err := s.knowledge.PeekLayer1Segments(ctx, sess.ID, sess.ProjectID)
		if err != nil {
			return "", err
		}
		for _, seg := range segs {
			if trimmed := strings.TrimSpace(seg); trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

func (s *Server) invalidateProjectKnowledge(ctx context.Context, projectID string) {
	st, err := s.sessionStore()
	if s.knowledge == nil || projectID == "" || err != nil {
		return
	}
	for marker := ""; ; {
		page, err := st.ListSessionsPage(ctx, store.ListSessionsFilter{ProjectID: projectID, IncludeArchived: true}, store.PageParams{Marker: marker, Limit: 200})
		if err != nil {
			return
		}
		for _, sess := range page.Items {
			// Skip sessions bound to a dedicated directory or managed worktree; project default changes do not affect them.
			if s.workspace != nil {
				if _, bErr := s.workspace.GetSessionBinding(ctx, sess.ID); bErr == nil {
					continue
				}
			}
			s.knowledge.InvalidateSession(sess.ID)
		}
		if !page.HasMore || page.NextMarker == "" {
			return
		}
		marker = page.NextMarker
	}
}

func inspectAgentsMDLines(agentsPath string, truncated bool) (int, int) {
	root, err := os.OpenRoot(filepath.Dir(agentsPath))
	if err != nil {
		return 0, 0
	}
	defer func() { _ = root.Close() }()
	base := filepath.Base(agentsPath)
	if info, sErr := root.Stat(base); sErr != nil || !info.Mode().IsRegular() {
		return 0, 0
	}
	f, err := root.Open(base)
	if err != nil {
		return 0, 0
	}
	defer func() { _ = f.Close() }()
	prefix, err := io.ReadAll(io.LimitReader(f, knowledge.MaxAgentsMDBytes+4096))
	if err != nil || len(prefix) == 0 {
		return 0, 0
	}
	total, lastByte, buf := bytes.Count(prefix, []byte{'\n'}), prefix[len(prefix)-1], make([]byte, 32*1024)
	for {
		n, rErr := f.Read(buf)
		if chunk := buf[:n]; len(chunk) > 0 {
			total, lastByte = total+bytes.Count(chunk, []byte{'\n'}), chunk[len(chunk)-1]
		}
		if rErr != nil {
			if !errors.Is(rErr, io.EOF) {
				return 0, 0
			}
			break
		}
	}
	if lastByte != '\n' {
		total++
	}
	if !truncated {
		return total, total
	}
	prefixLines := strings.SplitAfter(string(prefix), "\n")
	if len(prefixLines) > 0 && prefixLines[len(prefixLines)-1] == "" {
		prefixLines = prefixLines[:len(prefixLines)-1]
	}
	budget := max(0, knowledge.MaxAgentsMDBytes-len(fmt.Sprintf("\n\n[Truncated AGENTS.md at limit (%d lines / 32 KiB). Use read(\"AGENTS.md\", offset=%d) to continue reading.]", knowledge.MaxAgentsMDLines, len(prefixLines)+1)))
	kept, used := 0, 0
	for _, ln := range prefixLines {
		if kept >= knowledge.MaxAgentsMDLines || used+len(ln) > budget {
			break
		}
		used, kept = used+len(ln), kept+1
	}
	return kept, total
}
