package server

import (
	"net/http"
	"net/url"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

type gitStatusEntryDTO struct {
	Path      string `json:"path"`
	OldPath   string `json:"old_path,omitempty"`
	Code      string `json:"code"`
	Staged    bool   `json:"staged"`
	Unstaged  bool   `json:"unstaged"`
	Untracked bool   `json:"untracked"`
}

type gitStatusResponse struct {
	ProjectID       string              `json:"project_id,omitempty"`
	SessionID       string              `json:"session_id,omitempty"`
	IsGitRepo       bool                `json:"is_git_repo"`
	RootPath        string              `json:"root_path"`
	RepoRoot        string              `json:"repo_root,omitempty"`
	Branch          string              `json:"branch,omitempty"`
	HeadSHA         string              `json:"head_sha,omitempty"`
	Detached        bool                `json:"detached"`
	IsWorktree      bool                `json:"is_worktree"`
	ManagedWorktree bool                `json:"managed_worktree"`
	Ahead           int                 `json:"ahead"`
	Behind          int                 `json:"behind"`
	Clean           bool                `json:"clean"`
	Entries         []gitStatusEntryDTO `json:"entries"`
}

type gitDiffResponse struct {
	ProjectID    string `json:"project_id,omitempty"`
	SessionID    string `json:"session_id,omitempty"`
	Path         string `json:"path"`
	OldPath      string `json:"old_path,omitempty"`
	Staged       bool   `json:"staged"`
	Patch        string `json:"patch"`
	OldContent   string `json:"old_content"`
	NewContent   string `json:"new_content"`
	IsBinary     bool   `json:"is_binary"`
	IsNewFile    bool   `json:"is_new_file"`
	IsDeleted    bool   `json:"is_deleted"`
	AddedLines   int    `json:"added_lines"`
	RemovedLines int    `json:"removed_lines"`
	Truncated    bool   `json:"truncated"`
}

type createWorktreeRequest struct {
	Branch  patchField[string] `json:"branch"`
	BaseRef patchField[string] `json:"base_ref"`
}

type worktreeResponse struct {
	SessionID string              `json:"session_id"`
	ProjectID string              `json:"project_id"`
	RepoRoot  string              `json:"repo_root"`
	Path      string              `json:"path"`
	Branch    string              `json:"branch"`
	BaseRef   string              `json:"base_ref,omitempty"`
	HeadSHA   string              `json:"head_sha,omitempty"`
	Binding   workspaceBindingDTO `json:"binding"`
}

type gitDiffQuery struct {
	sessionID string
	path      string
	staged    bool
}

func (s *Server) registerGitRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/projects/{project_id}/git/status", s.handleGetProjectGitStatus)
	mux.HandleFunc("GET /api/sessions/{session_id}/git/status", s.handleGetSessionGitStatus)
	mux.HandleFunc("GET /api/projects/{project_id}/git/diff", s.handleGetProjectGitDiff)
	mux.HandleFunc("GET /api/sessions/{session_id}/git/diff", s.handleGetSessionGitDiff)
	mux.HandleFunc("POST /api/sessions/{session_id}/worktree", s.handleCreateSessionWorktree)
	mux.HandleFunc("DELETE /api/sessions/{session_id}/worktree", s.handleDeleteSessionWorktree)
}

func (s *Server) gitService() (*workspace.GitService, error) {
	if s == nil || s.runtime == nil || s.runtime.IsClosed() {
		return nil, core.ErrRuntimeClosed
	}
	if s.git == nil {
		return nil, newAPIError(http.StatusNotFound, ErrCodeNotFound, "git service is not enabled", nil)
	}
	return s.git, nil
}

func (s *Server) handleGetProjectGitStatus(w http.ResponseWriter, r *http.Request) {
	gs, err := s.gitService()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	projectID, err := pathIDParam(r, "project_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sessionID, err := parseGitStatusQuery(r, true)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	res, err := gs.InspectGitStatus(r.Context(), workspace.GitScope{
		ProjectID: projectID,
		SessionID: sessionID,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toGitStatusResponse(projectID, sessionID, res))
}

func (s *Server) handleGetSessionGitStatus(w http.ResponseWriter, r *http.Request) {
	gs, err := s.gitService()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sessionID, err := pathIDParam(r, "session_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if _, err := parseGitStatusQuery(r, false); err != nil {
		writeAPIError(w, err)
		return
	}
	res, err := gs.InspectGitStatus(r.Context(), workspace.GitScope{
		SessionID: sessionID,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toGitStatusResponse("", sessionID, res))
}

func (s *Server) handleGetProjectGitDiff(w http.ResponseWriter, r *http.Request) {
	gs, err := s.gitService()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	projectID, err := pathIDParam(r, "project_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	q, err := parseGitDiffQuery(r, true)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	res, err := gs.GetGitDiff(r.Context(), workspace.GitDiffRequest{
		ProjectID: projectID,
		SessionID: q.sessionID,
		Path:      q.path,
		Staged:    q.staged,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toGitDiffResponse(projectID, q.sessionID, q.staged, res))
}

func (s *Server) handleGetSessionGitDiff(w http.ResponseWriter, r *http.Request) {
	gs, err := s.gitService()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sessionID, err := pathIDParam(r, "session_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	q, err := parseGitDiffQuery(r, false)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	res, err := gs.GetGitDiff(r.Context(), workspace.GitDiffRequest{
		SessionID: sessionID,
		Path:      q.path,
		Staged:    q.staged,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toGitDiffResponse("", sessionID, q.staged, res))
}

func (s *Server) handleCreateSessionWorktree(w http.ResponseWriter, r *http.Request) {
	gs, err := s.gitService()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sessionID, err := pathIDParam(r, "session_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var req createWorktreeRequest
	if err := decodeJSONObjectBody(w, r, &req, true); err != nil {
		writeAPIError(w, err)
		return
	}
	if req.Branch.set && req.Branch.null {
		writeAPIError(w, invalidFieldError("branch", "branch must not be null"))
		return
	}
	if req.BaseRef.set && req.BaseRef.null {
		writeAPIError(w, invalidFieldError("base_ref", "base_ref must not be null"))
		return
	}
	info, err := gs.CreateSessionWorktree(r.Context(), workspace.CreateWorktreeRequest{
		SessionID: sessionID,
		Branch:    req.Branch.value,
		BaseRef:   req.BaseRef.value,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if s.knowledge != nil {
		s.knowledge.InvalidateSession(sessionID)
	}
	writeJSON(w, http.StatusCreated, toWorktreeResponse(info))
}

func (s *Server) handleDeleteSessionWorktree(w http.ResponseWriter, r *http.Request) {
	gs, err := s.gitService()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sessionID, err := pathIDParam(r, "session_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	force, err := parseOptionalBoolQuery(r, "force")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := gs.RemoveSessionWorktree(r.Context(), workspace.RemoveWorktreeRequest{
		SessionID: sessionID,
		Force:     force,
	}); err != nil {
		writeAPIError(w, err)
		return
	}
	if s.knowledge != nil {
		s.knowledge.InvalidateSession(sessionID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func parseGitStatusQuery(r *http.Request, allowSessionQuery bool) (string, error) {
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return "", nil
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid query string", nil)
	}
	if allowSessionQuery {
		return parseOptionalSessionIDQuery(q)
	}
	if _, hasSess := q["session_id"]; hasSess {
		return "", invalidFieldError("session_id", "session_id query parameter is not allowed on session-scoped git endpoint")
	}
	return "", nil
}

func parseGitDiffQuery(r *http.Request, allowSessionQuery bool) (gitDiffQuery, error) {
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return gitDiffQuery{}, invalidFieldError("path", "path query parameter is required")
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return gitDiffQuery{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid query string", nil)
	}
	var out gitDiffQuery
	pathVal, hasPath, err := singleQueryValue(q, "path")
	if err != nil {
		return gitDiffQuery{}, err
	}
	if !hasPath || pathVal == "" {
		return gitDiffQuery{}, invalidFieldError("path", "path query parameter is required")
	}
	out.path = pathVal

	if allowSessionQuery {
		if out.sessionID, err = parseOptionalSessionIDQuery(q); err != nil {
			return gitDiffQuery{}, err
		}
	} else if _, hasSess := q["session_id"]; hasSess {
		return gitDiffQuery{}, invalidFieldError("session_id", "session_id query parameter is not allowed on session-scoped git endpoint")
	}

	if out.staged, err = parseBoolQueryValue(q, "staged"); err != nil {
		return gitDiffQuery{}, err
	}
	return out, nil
}

func parseOptionalBoolQuery(r *http.Request, name string) (bool, error) {
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return false, nil
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return false, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid query string", nil)
	}
	return parseBoolQueryValue(q, name)
}

func parseBoolQueryValue(q url.Values, name string) (bool, error) {
	val, ok, err := singleQueryValue(q, name)
	if err != nil || !ok {
		return false, err
	}
	switch val {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, invalidFieldError(name, name+" must be true or false")
	}
}

func toGitStatusResponse(projectID, sessionID string, res workspace.GitStatusResult) gitStatusResponse {
	entries := make([]gitStatusEntryDTO, len(res.Entries))
	for i := range res.Entries {
		e := res.Entries[i]
		entries[i] = gitStatusEntryDTO{
			Path:      e.Path,
			OldPath:   e.OldPath,
			Code:      e.Code,
			Staged:    e.Staged,
			Unstaged:  e.Unstaged,
			Untracked: e.Untracked,
		}
	}
	return gitStatusResponse{
		ProjectID:       projectID,
		SessionID:       sessionID,
		IsGitRepo:       res.IsGitRepo,
		RootPath:        res.RootPath,
		RepoRoot:        res.RepoRoot,
		Branch:          res.Branch,
		HeadSHA:         res.HeadSHA,
		Detached:        res.Detached,
		IsWorktree:      res.IsWorktree,
		ManagedWorktree: res.ManagedWorktree,
		Ahead:           res.Ahead,
		Behind:          res.Behind,
		Clean:           res.Clean,
		Entries:         entries,
	}
}

func toGitDiffResponse(projectID, sessionID string, staged bool, res workspace.GitDiffResult) gitDiffResponse {
	return gitDiffResponse{
		ProjectID:    projectID,
		SessionID:    sessionID,
		Path:         res.Path,
		OldPath:      res.OldPath,
		Staged:       staged,
		Patch:        res.Patch,
		OldContent:   res.OldContent,
		NewContent:   res.NewContent,
		IsBinary:     res.IsBinary,
		IsNewFile:    res.IsNewFile,
		IsDeleted:    res.IsDeleted,
		AddedLines:   res.AddedLines,
		RemovedLines: res.RemovedLines,
		Truncated:    res.Truncated,
	}
}

func toWorktreeResponse(info workspace.WorktreeInfo) worktreeResponse {
	return worktreeResponse{
		SessionID: info.SessionID,
		ProjectID: info.ProjectID,
		RepoRoot:  info.RepoRoot,
		Path:      info.Path,
		Branch:    info.Branch,
		BaseRef:   info.BaseRef,
		HeadSHA:   info.HeadSHA,
		Binding: workspaceBindingDTO{
			Scope:     info.Binding.Scope,
			ScopeID:   info.Binding.ScopeID,
			ProjectID: info.Binding.ProjectID,
			SessionID: info.Binding.SessionID,
			RootPath:  info.Binding.RootPath,
			CreatedAt: info.Binding.CreatedAt.UTC(),
			UpdatedAt: info.Binding.UpdatedAt.UTC(),
		},
	}
}
