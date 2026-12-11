package server

import (
	"bytes"
	"encoding/json"
	"hash/fnv"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/wax0629/eri/pkg/core/store"
)

const projectPatchStripes = 64

var projectPatchLocks [projectPatchStripes]sync.Mutex

func lockProjectPatch(projectID string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(projectID))
	mu := &projectPatchLocks[h.Sum32()%projectPatchStripes]
	mu.Lock()
	return mu.Unlock
}

// optionalString distinguishes an omitted JSON field from an explicit string or null.
type optionalString struct {
	Set   bool
	Null  bool
	Value string
}

// UnmarshalJSON preserves field presence and explicit null for strict PATCH/POST validation.
func (o *optionalString) UnmarshalJSON(data []byte) error {
	o.Set = true
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		o.Null = true
		o.Value = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return err
	}
	o.Null = false
	o.Value = s
	return nil
}

type createProjectRequest struct {
	ID       optionalString  `json:"id"`
	Name     optionalString  `json:"name"`
	RepoRef  optionalString  `json:"repo_ref"`
	Metadata json.RawMessage `json:"metadata"`
}

type patchProjectRequest struct {
	Name     optionalString  `json:"name"`
	RepoRef  optionalString  `json:"repo_ref"`
	Metadata json.RawMessage `json:"metadata"`
}

type projectResponse struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	RepoRef   string          `json:"repo_ref"`
	Metadata  json.RawMessage `json:"metadata"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

func (s *Server) registerProjectRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/projects", s.handleCreateProject)
	mux.HandleFunc("GET /api/projects", s.handleListProjects)
	mux.HandleFunc("GET /api/projects/{project_id}", s.handleGetProject)
	mux.HandleFunc("PATCH /api/projects/{project_id}", s.handlePatchProject)
	mux.HandleFunc("DELETE /api/projects/{project_id}", s.handleDeleteProject)
}

func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var req *createProjectRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeAPIError(w, err)
		return
	}
	if req == nil {
		writeAPIError(w, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "request body must be a JSON object", nil))
		return
	}
	if err := validateCreateProject(req); err != nil {
		writeAPIError(w, err)
		return
	}
	created, err := s.runtime.Store().CreateProject(r.Context(), store.Project{
		ID:       req.ID.Value,
		Name:     req.Name.Value,
		RepoRef:  req.RepoRef.Value,
		Metadata: req.Metadata,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toProjectResponse(created))
}

func (s *Server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	pageParams, err := parsePageParams(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	projects, err := s.runtime.Store().ListProjects(r.Context())
	if err != nil {
		writeAPIError(w, err)
		return
	}
	page, err := paginateByKey(projects, pageParams.Marker, pageParams.Limit, func(p store.Project) string {
		return p.ID
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	items := make([]projectResponse, len(page.Items))
	for i := range page.Items {
		items[i] = toProjectResponse(page.Items[i])
	}
	writeJSON(w, http.StatusOK, PageResponse[projectResponse]{
		Items:      items,
		NextMarker: page.NextMarker,
		HasMore:    page.HasMore,
	})
}

func (s *Server) handleGetProject(w http.ResponseWriter, r *http.Request) {
	projectID, err := requirePathParam(r, "project_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	proj, err := s.runtime.Store().GetProject(r.Context(), projectID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toProjectResponse(proj))
}

func (s *Server) handlePatchProject(w http.ResponseWriter, r *http.Request) {
	projectID, err := requirePathParam(r, "project_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var req *patchProjectRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeAPIError(w, err)
		return
	}
	if req == nil {
		writeAPIError(w, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "request body must be a JSON object", nil))
		return
	}
	if err := validatePatchProject(req); err != nil {
		writeAPIError(w, err)
		return
	}

	unlock := lockProjectPatch(projectID)
	defer unlock()

	proj, err := s.runtime.Store().GetProject(r.Context(), projectID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if req.Name.Set {
		proj.Name = req.Name.Value
	}
	if req.RepoRef.Set {
		proj.RepoRef = req.RepoRef.Value
	}
	if req.Metadata != nil {
		proj.Metadata = req.Metadata
	}

	updated, err := s.runtime.Store().UpdateProject(r.Context(), proj)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toProjectResponse(updated))
}

func (s *Server) handleDeleteProject(w http.ResponseWriter, r *http.Request) {
	projectID, err := requirePathParam(r, "project_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	unlock := lockProjectPatch(projectID)
	defer unlock()

	if err := s.runtime.Store().DeleteProject(r.Context(), projectID); err != nil {
		writeAPIError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func requirePathParam(r *http.Request, name string) (string, error) {
	val := r.PathValue(name)
	if strings.TrimSpace(val) == "" {
		return "", newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, name+" must not be empty", map[string]any{"field": name})
	}
	return val, nil
}

func validateCreateProject(req *createProjectRequest) error {
	if req.ID.Null {
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "project id must be a string", map[string]any{"field": "id"})
	}
	if req.ID.Set && req.ID.Value != "" {
		if err := store.ValidateID(req.ID.Value, store.IDPrefixProject); err != nil {
			return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid project id format", map[string]any{"field": "id"})
		}
	}
	if err := validateNameField(req.Name, true); err != nil {
		return err
	}
	if err := validateRepoRefField(req.RepoRef); err != nil {
		return err
	}
	return validateMetadataObject(req.Metadata)
}

func validatePatchProject(req *patchProjectRequest) error {
	if !req.Name.Set && !req.RepoRef.Set && req.Metadata == nil {
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "at least one updatable field is required", nil)
	}
	if err := validateNameField(req.Name, false); err != nil {
		return err
	}
	if err := validateRepoRefField(req.RepoRef); err != nil {
		return err
	}
	return validateMetadataObject(req.Metadata)
}

func validateNameField(name optionalString, required bool) error {
	if !name.Set {
		if required {
			return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "project name is required", map[string]any{"field": "name"})
		}
		return nil
	}
	if name.Null {
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "project name must not be null", map[string]any{"field": "name"})
	}
	if strings.TrimSpace(name.Value) == "" {
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "project name must not be empty", map[string]any{"field": "name"})
	}
	return nil
}

func validateRepoRefField(repoRef optionalString) error {
	if repoRef.Null {
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "repo_ref must be a string", map[string]any{"field": "repo_ref"})
	}
	return nil
}

func validateMetadataObject(raw json.RawMessage) error {
	if raw == nil {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !json.Valid(trimmed) || trimmed[0] != '{' {
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "metadata must be a JSON object", map[string]any{"field": "metadata"})
	}
	return nil
}

func toProjectResponse(p store.Project) projectResponse {
	meta := p.Metadata
	if len(bytes.TrimSpace(meta)) == 0 {
		meta = json.RawMessage("{}")
	}
	return projectResponse{
		ID:        p.ID,
		Name:      p.Name,
		RepoRef:   p.RepoRef,
		Metadata:  meta,
		CreatedAt: p.CreatedAt.UTC(),
		UpdatedAt: p.UpdatedAt.UTC(),
	}
}
