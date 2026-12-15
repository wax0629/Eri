package server

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

const (
	// maxWorkspaceListEntries bounds the max_entries query parameter for GET /api/projects/{project_id}/files.
	maxWorkspaceListEntries = 5000
	// maxWorkspaceReadLines bounds the limit query parameter for GET /api/projects/{project_id}/files/content.
	maxWorkspaceReadLines = 2000
)

type bindWorkspaceRequest struct {
	RootPath patchField[string] `json:"root_path"`
	Trusted  patchField[bool]   `json:"trusted"`
}

type parsedBindWorkspace struct {
	rootPath string
	trusted  *bool
}

func (p parsedBindWorkspace) bindOpts() []workspace.BindOption {
	if p.trusted == nil {
		return nil
	}
	return []workspace.BindOption{workspace.WithTrusted(*p.trusted)}
}

type workspaceBindingDTO struct {
	Scope     workspace.BindingScope `json:"scope"`
	ScopeID   string                 `json:"scope_id"`
	ProjectID string                 `json:"project_id,omitempty"`
	SessionID string                 `json:"session_id,omitempty"`
	RootPath  string                 `json:"root_path"`
	Trusted   bool                   `json:"trusted"`
	TrustedAt *time.Time             `json:"trusted_at"`
	RevokedAt *time.Time             `json:"revoked_at"`
	CreatedAt time.Time              `json:"created_at"`
	UpdatedAt time.Time              `json:"updated_at"`
}

type workspaceStatusResponse struct {
	ProjectID      string                 `json:"project_id,omitempty"`
	SessionID      string                 `json:"session_id,omitempty"`
	Bound          bool                   `json:"bound"`
	Source         workspace.BindingScope `json:"source"`
	RootPath       string                 `json:"root_path"`
	Trusted        bool                   `json:"trusted"`
	DirReady       bool                   `json:"dir_ready"`
	Dedicated      bool                   `json:"dedicated"`
	BlockingReason string                 `json:"blocking_reason"`
	Binding        *workspaceBindingDTO   `json:"binding"`
}

type workspaceDirEntryDTO struct {
	Name           string    `json:"name"`
	RelPath        string    `json:"rel_path"`
	ResolvedTarget string    `json:"resolved_target"`
	IsDir          bool      `json:"is_dir"`
	IsSymlink      bool      `json:"is_symlink"`
	SizeBytes      int64     `json:"size_bytes"`
	ModTime        time.Time `json:"mod_time"`
}

type workspaceFilesResponse struct {
	ProjectID      string                 `json:"project_id,omitempty"`
	SessionID      string                 `json:"session_id,omitempty"`
	RootPath       string                 `json:"root_path"`
	RelPath        string                 `json:"rel_path"`
	ResolvedTarget string                 `json:"resolved_target"`
	Entries        []workspaceDirEntryDTO `json:"entries"`
	Truncated      bool                   `json:"truncated"`
}

type workspaceFileContentResponse struct {
	ProjectID        string `json:"project_id,omitempty"`
	SessionID        string `json:"session_id,omitempty"`
	RelPath          string `json:"rel_path"`
	ResolvedTarget   string `json:"resolved_target"`
	Content          string `json:"content"`
	Version          string `json:"version"`
	TotalLines       int    `json:"total_lines"`
	StartLine        int    `json:"start_line"`
	EndLine          int    `json:"end_line"`
	NextOffset       int    `json:"next_offset"`
	SizeBytes        int64  `json:"size_bytes"`
	IsBinary         bool   `json:"is_binary"`
	Truncated        bool   `json:"truncated"`
	WrappedLongLines bool   `json:"wrapped_long_lines,omitempty"`
}

type listWorkspaceFilesQuery struct {
	sessionID  string
	path       string
	recursive  bool
	maxDepth   int
	maxEntries int
}

type readWorkspaceFileContentQuery struct {
	sessionID string
	path      string
	offset    int
	limit     int
}

func (s *Server) registerWorkspaceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/projects/{project_id}/workspace", s.handleGetProjectWorkspace)
	mux.HandleFunc("PUT /api/projects/{project_id}/workspace", s.handlePutProjectWorkspace)
	mux.HandleFunc("DELETE /api/projects/{project_id}/workspace", s.handleDeleteProjectWorkspace)
	mux.HandleFunc("POST /api/projects/{project_id}/workspace/trust", s.handleTrustProjectWorkspace)
	mux.HandleFunc("POST /api/projects/{project_id}/workspace/revoke-trust", s.handleRevokeProjectWorkspaceTrust)

	mux.HandleFunc("GET /api/sessions/{session_id}/workspace", s.handleGetSessionWorkspace)
	mux.HandleFunc("PUT /api/sessions/{session_id}/workspace", s.handlePutSessionWorkspace)
	mux.HandleFunc("DELETE /api/sessions/{session_id}/workspace", s.handleDeleteSessionWorkspace)

	mux.HandleFunc("GET /api/projects/{project_id}/files", s.handleListWorkspaceFiles)
	mux.HandleFunc("GET /api/projects/{project_id}/files/content", s.handleReadWorkspaceFileContent)
	mux.HandleFunc("GET /api/sessions/{session_id}/files", s.handleListSessionWorkspaceFiles)
	mux.HandleFunc("GET /api/sessions/{session_id}/files/content", s.handleReadSessionWorkspaceFileContent)
}

func (s *Server) workspaceManager() (*workspace.Manager, error) {
	if s == nil || s.runtime == nil || s.runtime.IsClosed() {
		return nil, core.ErrRuntimeClosed
	}
	if s.workspace == nil {
		return nil, newAPIError(http.StatusNotFound, ErrCodeNotFound, "workspace module is not enabled", nil)
	}
	return s.workspace, nil
}

func (s *Server) handleGetProjectWorkspace(w http.ResponseWriter, r *http.Request) {
	mgr, err := s.workspaceManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	projectID, err := pathIDParam(r, "project_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	status, err := mgr.InspectProjectWorkspace(r.Context(), projectID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toWorkspaceStatusResponse(projectID, "", status))
}

func (s *Server) handlePutProjectWorkspace(w http.ResponseWriter, r *http.Request) {
	mgr, err := s.workspaceManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	projectID, err := pathIDParam(r, "project_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	parsed, err := parseBindWorkspaceRequest(w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if _, err := mgr.BindProjectDir(r.Context(), projectID, parsed.rootPath, parsed.bindOpts()...); err != nil {
		writeAPIError(w, err)
		return
	}
	status, err := mgr.InspectProjectWorkspace(r.Context(), projectID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toWorkspaceStatusResponse(projectID, "", status))
}

func (s *Server) handleDeleteProjectWorkspace(w http.ResponseWriter, r *http.Request) {
	mgr, err := s.workspaceManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	projectID, err := pathIDParam(r, "project_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := mgr.UnbindProjectDir(r.Context(), projectID); err != nil {
		writeAPIError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTrustProjectWorkspace(w http.ResponseWriter, r *http.Request) {
	s.handleProjectTrustTransition(w, r, true)
}

func (s *Server) handleRevokeProjectWorkspaceTrust(w http.ResponseWriter, r *http.Request) {
	s.handleProjectTrustTransition(w, r, false)
}

func (s *Server) handleProjectTrustTransition(w http.ResponseWriter, r *http.Request, trust bool) {
	mgr, err := s.workspaceManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	projectID, err := pathIDParam(r, "project_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := decodeEmptyActionBody(w, r); err != nil {
		writeAPIError(w, err)
		return
	}
	if trust {
		_, err = mgr.TrustBinding(r.Context(), workspace.ScopeProject, projectID)
	} else {
		_, err = mgr.RevokeTrust(r.Context(), workspace.ScopeProject, projectID)
	}
	if err != nil {
		writeAPIError(w, err)
		return
	}
	status, err := mgr.InspectProjectWorkspace(r.Context(), projectID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toWorkspaceStatusResponse(projectID, "", status))
}

func (s *Server) handleGetSessionWorkspace(w http.ResponseWriter, r *http.Request) {
	mgr, err := s.workspaceManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sessionID, err := pathIDParam(r, "session_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	status, err := mgr.InspectSessionWorkspace(r.Context(), sessionID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toWorkspaceStatusResponse("", sessionID, status))
}

func (s *Server) handlePutSessionWorkspace(w http.ResponseWriter, r *http.Request) {
	mgr, err := s.workspaceManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sessionID, err := pathIDParam(r, "session_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	parsed, err := parseBindWorkspaceRequest(w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if _, err := mgr.BindSessionDir(r.Context(), sessionID, parsed.rootPath, parsed.bindOpts()...); err != nil {
		writeAPIError(w, err)
		return
	}
	status, err := mgr.InspectSessionWorkspace(r.Context(), sessionID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toWorkspaceStatusResponse("", sessionID, status))
}

func (s *Server) handleDeleteSessionWorkspace(w http.ResponseWriter, r *http.Request) {
	mgr, err := s.workspaceManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sessionID, err := pathIDParam(r, "session_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := mgr.UnbindSessionDir(r.Context(), sessionID); err != nil {
		writeAPIError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListWorkspaceFiles(w http.ResponseWriter, r *http.Request) {
	mgr, err := s.workspaceManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	projectID, err := pathIDParam(r, "project_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	q, err := parseListWorkspaceFilesQuery(r, true)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	res, err := mgr.ListDir(r.Context(), workspace.ListDirRequest{
		ProjectID:  projectID,
		SessionID:  q.sessionID,
		Path:       q.path,
		Recursive:  q.recursive,
		MaxDepth:   q.maxDepth,
		MaxEntries: q.maxEntries,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toWorkspaceFilesResponse(projectID, q.sessionID, res))
}

func (s *Server) handleReadWorkspaceFileContent(w http.ResponseWriter, r *http.Request) {
	mgr, err := s.workspaceManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	projectID, err := pathIDParam(r, "project_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	q, err := parseReadWorkspaceFileContentQuery(r, true)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	res, err := mgr.ReadFile(r.Context(), workspace.ReadFileRequest{
		ProjectID: projectID,
		SessionID: q.sessionID,
		Path:      q.path,
		Offset:    q.offset,
		Limit:     q.limit,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toWorkspaceFileContentResponse(projectID, q.sessionID, res))
}

func (s *Server) handleListSessionWorkspaceFiles(w http.ResponseWriter, r *http.Request) {
	mgr, err := s.workspaceManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sessionID, err := pathIDParam(r, "session_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	q, err := parseListWorkspaceFilesQuery(r, false)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	res, err := mgr.ListDir(r.Context(), workspace.ListDirRequest{
		SessionID:  sessionID,
		Path:       q.path,
		Recursive:  q.recursive,
		MaxDepth:   q.maxDepth,
		MaxEntries: q.maxEntries,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toWorkspaceFilesResponse("", sessionID, res))
}

func (s *Server) handleReadSessionWorkspaceFileContent(w http.ResponseWriter, r *http.Request) {
	mgr, err := s.workspaceManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sessionID, err := pathIDParam(r, "session_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	q, err := parseReadWorkspaceFileContentQuery(r, false)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	res, err := mgr.ReadFile(r.Context(), workspace.ReadFileRequest{
		SessionID: sessionID,
		Path:      q.path,
		Offset:    q.offset,
		Limit:     q.limit,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toWorkspaceFileContentResponse("", sessionID, res))
}

func parseBindWorkspaceRequest(w http.ResponseWriter, r *http.Request) (parsedBindWorkspace, error) {
	req, err := decodeJSONObject[bindWorkspaceRequest](w, r)
	if err != nil {
		return parsedBindWorkspace{}, err
	}
	if !req.RootPath.set || req.RootPath.null || strings.TrimSpace(req.RootPath.value) == "" {
		return parsedBindWorkspace{}, invalidFieldError("root_path", "root_path must be a non-empty string")
	}
	if req.Trusted.set && req.Trusted.null {
		return parsedBindWorkspace{}, invalidFieldError("trusted", "trusted must be a boolean")
	}
	out := parsedBindWorkspace{rootPath: req.RootPath.value}
	if req.Trusted.set {
		v := req.Trusted.value
		out.trusted = &v
	}
	return out, nil
}

func parseListWorkspaceFilesQuery(r *http.Request, allowSessionQuery bool) (listWorkspaceFilesQuery, error) {
	var out listWorkspaceFilesQuery
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return out, nil
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return listWorkspaceFilesQuery{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid query string", nil)
	}
	if allowSessionQuery {
		if out.sessionID, err = parseOptionalSessionIDQuery(q); err != nil {
			return listWorkspaceFilesQuery{}, err
		}
	} else if _, hasSess := q["session_id"]; hasSess {
		return listWorkspaceFilesQuery{}, invalidFieldError("session_id", "session_id query parameter is not allowed on session-scoped files endpoint")
	}
	if val, ok, err := singleQueryValue(q, "path"); err != nil {
		return listWorkspaceFilesQuery{}, err
	} else if ok {
		out.path = val
	}
	if val, ok, err := singleQueryValue(q, "recursive"); err != nil {
		return listWorkspaceFilesQuery{}, err
	} else if ok && val != "" {
		switch val {
		case "true":
			out.recursive = true
		case "false":
			out.recursive = false
		default:
			return listWorkspaceFilesQuery{}, invalidFieldError("recursive", "recursive must be true or false")
		}
	}
	if val, ok, err := singleQueryValue(q, "max_depth"); err != nil {
		return listWorkspaceFilesQuery{}, err
	} else if ok && val != "" {
		n, parseErr := strconv.Atoi(val)
		if parseErr != nil || n < 1 {
			return listWorkspaceFilesQuery{}, newAPIError(
				http.StatusBadRequest,
				ErrCodeInvalidInput,
				"max_depth must be an integer >= 1",
				map[string]any{"field": "max_depth", "min": 1},
			)
		}
		out.maxDepth = n
	}
	if val, ok, err := singleQueryValue(q, "max_entries"); err != nil {
		return listWorkspaceFilesQuery{}, err
	} else if ok && val != "" {
		n, parseErr := strconv.Atoi(val)
		if parseErr != nil || n < 1 || n > maxWorkspaceListEntries {
			return listWorkspaceFilesQuery{}, newAPIError(
				http.StatusBadRequest,
				ErrCodeInvalidInput,
				fmt.Sprintf("max_entries must be an integer between 1 and %d", maxWorkspaceListEntries),
				map[string]any{"field": "max_entries", "min": 1, "max": maxWorkspaceListEntries},
			)
		}
		out.maxEntries = n
	}
	return out, nil
}

func parseReadWorkspaceFileContentQuery(r *http.Request, allowSessionQuery bool) (readWorkspaceFileContentQuery, error) {
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return readWorkspaceFileContentQuery{}, invalidFieldError("path", "path query parameter is required")
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return readWorkspaceFileContentQuery{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid query string", nil)
	}
	var out readWorkspaceFileContentQuery
	pathVal, hasPath, err := singleQueryValue(q, "path")
	if err != nil {
		return readWorkspaceFileContentQuery{}, err
	}
	if !hasPath || pathVal == "" {
		return readWorkspaceFileContentQuery{}, invalidFieldError("path", "path query parameter is required")
	}
	out.path = pathVal

	if allowSessionQuery {
		if out.sessionID, err = parseOptionalSessionIDQuery(q); err != nil {
			return readWorkspaceFileContentQuery{}, err
		}
	} else if _, hasSess := q["session_id"]; hasSess {
		return readWorkspaceFileContentQuery{}, invalidFieldError("session_id", "session_id query parameter is not allowed on session-scoped files endpoint")
	}
	if val, ok, err := singleQueryValue(q, "offset"); err != nil {
		return readWorkspaceFileContentQuery{}, err
	} else if ok && val != "" {
		n, parseErr := strconv.Atoi(val)
		if parseErr != nil || n < 1 {
			return readWorkspaceFileContentQuery{}, newAPIError(
				http.StatusBadRequest,
				ErrCodeInvalidInput,
				"offset must be an integer >= 1",
				map[string]any{"field": "offset", "min": 1},
			)
		}
		out.offset = n
	}
	if val, ok, err := singleQueryValue(q, "limit"); err != nil {
		return readWorkspaceFileContentQuery{}, err
	} else if ok && val != "" {
		n, parseErr := strconv.Atoi(val)
		if parseErr != nil || n < 1 || n > maxWorkspaceReadLines {
			return readWorkspaceFileContentQuery{}, newAPIError(
				http.StatusBadRequest,
				ErrCodeInvalidInput,
				fmt.Sprintf("limit must be an integer between 1 and %d", maxWorkspaceReadLines),
				map[string]any{"field": "limit", "min": 1, "max": maxWorkspaceReadLines},
			)
		}
		out.limit = n
	}
	return out, nil
}

func singleQueryValue(q url.Values, name string) (string, bool, error) {
	vals, ok := q[name]
	if !ok {
		return "", false, nil
	}
	if len(vals) > 1 {
		return "", false, invalidFieldError(name, fmt.Sprintf("%s query parameter must not be repeated", name))
	}
	return vals[0], true, nil
}

func parseOptionalSessionIDQuery(q url.Values) (string, error) {
	val, ok, err := singleQueryValue(q, "session_id")
	if err != nil || !ok || val == "" {
		return "", err
	}
	if strings.IndexFunc(val, unicode.IsSpace) >= 0 || hasControlRune(val) {
		return "", invalidFieldError("session_id", "invalid session_id format")
	}
	return val, nil
}

func toWorkspaceStatusResponse(projectID, sessionID string, st workspace.Status) workspaceStatusResponse {
	resp := workspaceStatusResponse{
		ProjectID:      projectID,
		SessionID:      sessionID,
		Bound:          st.Bound,
		Source:         st.Source,
		RootPath:       st.RootPath,
		Trusted:        st.Trusted,
		DirReady:       st.DirReady,
		Dedicated:      st.Dedicated,
		BlockingReason: st.BlockingReason,
	}
	if st.Binding != nil {
		b := st.Binding
		resp.Binding = &workspaceBindingDTO{
			Scope:     b.Scope,
			ScopeID:   b.ScopeID,
			ProjectID: b.ProjectID,
			SessionID: b.SessionID,
			RootPath:  b.RootPath,
			Trusted:   b.Trusted,
			TrustedAt: utcTimePtr(b.TrustedAt),
			RevokedAt: utcTimePtr(b.RevokedAt),
			CreatedAt: b.CreatedAt.UTC(),
			UpdatedAt: b.UpdatedAt.UTC(),
		}
	}
	return resp
}

func toWorkspaceFilesResponse(projectID, sessionID string, res workspace.ListDirResult) workspaceFilesResponse {
	entries := make([]workspaceDirEntryDTO, len(res.Entries))
	for i := range res.Entries {
		e := res.Entries[i]
		entries[i] = workspaceDirEntryDTO{
			Name:           e.Name,
			RelPath:        e.RelPath,
			ResolvedTarget: e.ResolvedTarget,
			IsDir:          e.IsDir,
			IsSymlink:      e.IsSymlink,
			SizeBytes:      e.SizeBytes,
			ModTime:        e.ModTime.UTC(),
		}
	}
	return workspaceFilesResponse{
		ProjectID:      projectID,
		SessionID:      sessionID,
		RootPath:       res.RootPath,
		RelPath:        res.RelPath,
		ResolvedTarget: res.ResolvedTarget,
		Entries:        entries,
		Truncated:      res.Truncated,
	}
}

func toWorkspaceFileContentResponse(projectID, sessionID string, res workspace.ReadFileResult) workspaceFileContentResponse {
	return workspaceFileContentResponse{
		ProjectID:        projectID,
		SessionID:        sessionID,
		RelPath:          res.RelPath,
		ResolvedTarget:   res.ResolvedTarget,
		Content:          res.Content,
		Version:          res.Version,
		TotalLines:       res.TotalLines,
		StartLine:        res.StartLine,
		EndLine:          res.EndLine,
		NextOffset:       res.NextOffset,
		SizeBytes:        res.SizeBytes,
		IsBinary:         res.IsBinary,
		Truncated:        res.Truncated,
		WrappedLongLines: res.WrappedLongLines,
	}
}
