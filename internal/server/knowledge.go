package server

import (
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
	"github.com/wax0629/eri/pkg/modules/knowledge"
)

const maxAgentsMDInspectBytes int64 = 1 << 20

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
	mux.HandleFunc("GET /api/memory", s.handleListMemory)
	mux.HandleFunc("GET /api/memory/file", s.handleGetMemoryFile)
	mux.HandleFunc("PUT /api/memory/file", s.handlePutMemoryFile)
	mux.HandleFunc("DELETE /api/memory/file", s.handleDeleteMemoryFile)
	mux.HandleFunc("GET /api/skills", s.handleGetSkills)
}

func (s *Server) handleListMemory(w http.ResponseWriter, r *http.Request) {
	_, scope, pid, err := s.parseMemoryScopeQuery(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	mem := s.knowledge.Memory()
	listed, err := mem.List(r.Context(), knowledge.ListMemoryRequest{Scope: scope, ProjectID: pid})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	items := make([]memoryItemResponse, 0, len(listed.Items))
	for _, it := range listed.Items {
		file, rErr := mem.Read(r.Context(), knowledge.ReadMemoryRequest{Scope: scope, ProjectID: pid, RelPath: it.RelPath})
		if errors.Is(rErr, knowledge.ErrNotFound) {
			continue
		}
		if rErr != nil {
			writeAPIError(w, rErr)
			return
		}
		items = append(items, memoryItemResponse{
			Path: file.RelPath, Version: file.Version, SizeBytes: file.SizeBytes,
			Lines: countTextLines(file.Content), UpdatedAt: file.UpdatedAt.UTC(), IsIndex: file.RelPath == "MEMORY.md",
		})
	}
	writeJSON(w, http.StatusOK, listMemoryResponse{Scope: scope, ProjectID: pid, Items: items})
}

func (s *Server) handleGetMemoryFile(w http.ResponseWriter, r *http.Request) {
	q, scope, pid, err := s.parseMemoryScopeQuery(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	relPath, err := requiredQueryValue(q, "path")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	res, err := s.knowledge.Memory().Read(r.Context(), knowledge.ReadMemoryRequest{Scope: scope, ProjectID: pid, RelPath: relPath})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, memoryFileResponse{
		Scope: res.Scope, ProjectID: res.ProjectID, Path: res.RelPath, Content: res.Content,
		Version: res.Version, SizeBytes: res.SizeBytes, Lines: countTextLines(res.Content), UpdatedAt: res.UpdatedAt.UTC(),
	})
}

func (s *Server) handlePutMemoryFile(w http.ResponseWriter, r *http.Request) {
	req, err := decodeJSONObject[putMemoryFileRequest](w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeReq, err := s.validatePutMemoryRequest(r.Context(), req)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	res, err := s.knowledge.Memory().Write(r.Context(), writeReq)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, putMemoryFileResponse{
		Scope: res.Scope, ProjectID: res.ProjectID, Path: res.RelPath,
		Created: res.Created, Version: res.Version, BytesWritten: res.BytesWritten,
	})
}

func (s *Server) handleDeleteMemoryFile(w http.ResponseWriter, r *http.Request) {
	q, scope, pid, err := s.parseMemoryScopeQuery(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	relPath, err := requiredQueryValue(q, "path")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	expected, err := requiredQueryValue(q, "expected_version")
	if err != nil || strings.TrimSpace(expected) == "" {
		if err == nil {
			err = invalidFieldError("expected_version", "expected_version query parameter is required")
		}
		writeAPIError(w, err)
		return
	}
	if err := s.knowledge.Memory().Delete(r.Context(), knowledge.DeleteMemoryRequest{
		Scope: scope, ProjectID: pid, RelPath: relPath, ExpectedVersion: expected,
	}); err != nil {
		writeAPIError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleGetSkills(w http.ResponseWriter, r *http.Request) {
	q, err := parseQueryValues(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sid, err := parseOptionalIDQueryParam(q, "session_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	pid, err := parseOptionalIDQueryParam(q, "project_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if sid != "" && pid != "" {
		writeAPIError(w, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "specify either session_id or project_id, not both", nil))
		return
	}
	if err := s.verifySkillTargetExists(r.Context(), sid, pid); err != nil {
		writeAPIError(w, err)
		return
	}
	res, err := s.knowledge.ListSkills(r.Context(), knowledge.ListSkillsRequest{SessionID: sid, ProjectID: pid})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	items := make([]skillItemResponse, len(res.Items))
	for i, it := range res.Items {
		items[i] = skillItemResponse{Name: it.Name, Description: it.Description, Source: cmp.Or(it.SourceLabel, string(it.Source)), Path: it.Path, Archived: it.Archived}
	}
	agents := agentsMDResponse{Path: res.AgentsMD.Path, Loaded: res.AgentsMD.Loaded, Truncated: res.AgentsMD.Truncated}
	if res.AgentsMD.Loaded && res.AgentsMD.Path != "" {
		agents.Lines, agents.TotalLines = inspectAgentsMDLines(res.AgentsMD.Path, res.AgentsMD.Truncated)
	}
	writeJSON(w, http.StatusOK, listSkillsResponse{Items: items, AgentsMD: agents})
}

func (s *Server) verifySkillTargetExists(ctx context.Context, sid, pid string) error {
	if sid == "" && pid == "" {
		return nil
	}
	st, err := s.sessionStore()
	if err != nil {
		return err
	}
	if sid != "" {
		_, err = st.GetSession(ctx, sid)
		return err
	}
	_, err = st.GetProject(ctx, pid)
	return err
}

func parseQueryValues(r *http.Request) (url.Values, error) {
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return url.Values{}, nil
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid query string", nil)
	}
	return q, nil
}

func requiredQueryValue(q url.Values, name string) (string, error) {
	val, ok, err := singleQueryValue(q, name)
	if err != nil || !ok || val == "" {
		if err == nil {
			err = invalidFieldError(name, fmt.Sprintf("%s query parameter is required", name))
		}
		return "", err
	}
	return val, nil
}

func parseOptionalIDQueryParam(q url.Values, name string) (string, error) {
	val, ok, err := singleQueryValue(q, name)
	if err != nil || !ok || val == "" {
		return "", err
	}
	if strings.IndexFunc(val, unicode.IsSpace) >= 0 || hasControlRune(val) {
		return "", invalidFieldError(name, fmt.Sprintf("invalid %s format", name))
	}
	return val, nil
}

func (s *Server) parseMemoryScopeQuery(r *http.Request) (url.Values, knowledge.MemoryScope, string, error) {
	q, err := parseQueryValues(r)
	if err != nil {
		return nil, "", "", err
	}
	rawScope, err := requiredQueryValue(q, "scope")
	if err != nil {
		return nil, "", "", err
	}
	pid, err := parseOptionalIDQueryParam(q, "project_id")
	if err != nil {
		return nil, "", "", err
	}
	scope, pid, err := s.verifyMemoryScope(r.Context(), rawScope, pid)
	return q, scope, pid, err
}

func (s *Server) verifyMemoryScope(ctx context.Context, rawScope, projectID string) (knowledge.MemoryScope, string, error) {
	scope := knowledge.MemoryScope(rawScope)
	switch {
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
	}
	if err := s.verifySkillTargetExists(ctx, "", projectID); err != nil {
		return "", "", err
	}
	return scope, projectID, nil
}

func (s *Server) validatePutMemoryRequest(ctx context.Context, req putMemoryFileRequest) (knowledge.WriteMemoryRequest, error) {
	for _, c := range []struct {
		name string
		null bool
	}{
		{"scope", req.Scope.null}, {"project_id", req.ProjectID.null}, {"path", req.Path.null},
		{"content", req.Content.null}, {"expected_version", req.ExpectedVersion.null},
		{"create_only", req.CreateOnly.null}, {"save_conflict_draft", req.SaveConflictDraft.null},
	} {
		if c.null {
			return knowledge.WriteMemoryRequest{}, invalidFieldError(c.name, fmt.Sprintf("%s must not be null", c.name))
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
	if err != nil {
		return knowledge.WriteMemoryRequest{}, err
	}
	return knowledge.WriteMemoryRequest{
		Scope: scope, ProjectID: pid, RelPath: req.Path.value, Content: req.Content.value,
		ExpectedVersion: strings.TrimSpace(req.ExpectedVersion.value),
		CreateOnly:      req.CreateOnly.value, SaveConflictDraft: req.SaveConflictDraft.value,
	}, nil
}

func countTextLines(content string) int {
	if content == "" {
		return 0
	}
	n := strings.Count(content, "\n")
	if !strings.HasSuffix(content, "\n") {
		n++
	}
	return n
}

func inspectAgentsMDLines(agentsPath string, truncated bool) (int, int) {
	root, err := os.OpenRoot(filepath.Dir(agentsPath))
	if err != nil {
		return 0, 0
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filepath.Base(agentsPath))
	if err != nil {
		return 0, 0
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxAgentsMDInspectBytes))
	if err != nil {
		return 0, 0
	}
	rawLines := strings.SplitAfter(string(raw), "\n")
	if len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}
	total := len(rawLines)
	if !truncated {
		return total, total
	}
	hintReserve := len(fmt.Sprintf("\n\n[Truncated AGENTS.md at limit (%d lines / 32 KiB). Use read(\"AGENTS.md\", offset=%d) to continue reading.]", knowledge.MaxAgentsMDLines, total+1))
	budget, kept, used := max(0, knowledge.MaxAgentsMDBytes-hintReserve), 0, 0
	for _, ln := range rawLines {
		if kept >= knowledge.MaxAgentsMDLines || used+len(ln) > budget {
			break
		}
		used += len(ln)
		kept++
	}
	return kept, total
}
