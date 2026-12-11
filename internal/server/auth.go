package server

import (
	"fmt"
	"net/http"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
)

type authListResponse struct {
	Credentials []model.AuthCredentialView `json:"credentials"`
}

type upsertAuthRequest struct {
	Provider string         `json:"provider,omitempty"`
	Type     model.AuthType `json:"type"`
	Key      string         `json:"key,omitempty"`
	Token    string         `json:"token,omitempty"`
	Header   string         `json:"header,omitempty"`
	Prefix   string         `json:"prefix,omitempty"`
}

func (s *Server) registerAuthRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/auth", s.handleListAuth)
	mux.HandleFunc("GET /api/auth/{provider_id}", s.handleGetAuth)
	mux.HandleFunc("PUT /api/auth/{provider_id}", s.handleUpsertAuth)
	mux.HandleFunc("DELETE /api/auth/{provider_id}", s.handleDeleteAuth)
}

func (s *Server) authStore() (*model.AuthStore, error) {
	if s == nil || s.runtime == nil || s.runtime.IsClosed() || s.runtime.Auth() == nil {
		return nil, core.ErrRuntimeClosed
	}
	return s.runtime.Auth(), nil
}

func (s *Server) handleListAuth(w http.ResponseWriter, _ *http.Request) {
	auth, err := s.authStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	views := auth.Views()
	if views == nil {
		views = []model.AuthCredentialView{}
	}
	writeJSON(w, http.StatusOK, authListResponse{Credentials: views})
}

func (s *Server) handleGetAuth(w http.ResponseWriter, r *http.Request) {
	auth, err := s.authStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	providerID := r.PathValue("provider_id")
	if err := validateProviderIDParam(providerID); err != nil {
		writeAPIError(w, err)
		return
	}
	view, ok := auth.View(providerID)
	if !ok {
		writeAPIError(w, fmt.Errorf("%w: %s", model.ErrAuthNotFound, providerID))
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleUpsertAuth(w http.ResponseWriter, r *http.Request) {
	auth, err := s.authStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	providerID := r.PathValue("provider_id")
	if err := validateProviderIDParam(providerID); err != nil {
		writeAPIError(w, err)
		return
	}
	var req upsertAuthRequest
	if _, err := decodeJSONObjectBody(w, r, &req, false); err != nil {
		writeAPIError(w, err)
		return
	}
	if req.Provider != "" && req.Provider != providerID {
		writeAPIError(w, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "body provider must match path provider_id", map[string]any{"field": "provider"}))
		return
	}
	cred := model.AuthCredential{
		Type:   req.Type,
		Key:    req.Key,
		Token:  req.Token,
		Header: req.Header,
		Prefix: req.Prefix,
	}
	if err := auth.SetCredential(providerID, cred); err != nil {
		writeAPIError(w, err)
		return
	}
	view, ok := auth.View(providerID)
	if !ok {
		writeAPIError(w, fmt.Errorf("%w: %s", model.ErrAuthNotFound, providerID))
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleDeleteAuth(w http.ResponseWriter, r *http.Request) {
	auth, err := s.authStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	providerID := r.PathValue("provider_id")
	if err := validateProviderIDParam(providerID); err != nil {
		writeAPIError(w, err)
		return
	}
	if err := auth.DeleteCredential(providerID); err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted":  true,
		"provider": providerID,
	})
}
