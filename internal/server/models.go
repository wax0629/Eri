package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
)

type discoveryHTTPClientKey struct{}

// withDiscoveryHTTPClient attaches a custom HTTP client for model discovery in tests.
func withDiscoveryHTTPClient(ctx context.Context, client *http.Client) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, discoveryHTTPClientKey{}, client)
}

func discoveryHTTPClientFromContext(ctx context.Context) *http.Client {
	if ctx == nil {
		return nil
	}
	client, _ := ctx.Value(discoveryHTTPClientKey{}).(*http.Client)
	return client
}

type setFavoritesRequest struct {
	Favorites []string `json:"favorites"`
}

type favoritesResponse struct {
	Favorites []string `json:"favorites"`
}

type providerResponse struct {
	ProviderID string              `json:"provider_id"`
	Name       string              `json:"name,omitempty"`
	WireAPI    model.WireAPI       `json:"wire_api"`
	BaseURL    string              `json:"base_url,omitempty"`
	Compat     *model.CompatConfig `json:"compat,omitempty"`
	Models     []model.ModelConfig `json:"models"`
}

type providersListResponse struct {
	Providers []providerResponse `json:"providers"`
}

type upsertProviderRequest struct {
	ProviderID string              `json:"provider_id,omitempty"`
	Name       string              `json:"name,omitempty"`
	WireAPI    model.WireAPI       `json:"wire_api"`
	BaseURL    string              `json:"base_url,omitempty"`
	Compat     *model.CompatConfig `json:"compat,omitempty"`
	Models     []model.ModelConfig `json:"models"`
}

type providerModelResponse struct {
	ProviderID string            `json:"provider_id"`
	Model      model.ModelConfig `json:"model"`
	Spec       model.ModelSpec   `json:"spec"`
}

type setThinkingMapRequest struct {
	ThinkingLevelMap map[model.ThinkingLevel]*string `json:"thinking_level_map"`
}

type discoverModelsRequest struct {
	Merge *bool `json:"merge"`
}

type discoverModelsResponse struct {
	ProviderID   string                  `json:"provider_id"`
	Merged       bool                    `json:"merged"`
	EndpointURL  string                  `json:"endpoint_url"`
	UsedFallback bool                    `json:"used_fallback"`
	Models       []model.DiscoveredModel `json:"models"`
}

func (s *Server) registerModelAndAuthRoutes(mux *http.ServeMux) {
	s.registerModelRoutes(mux)
	s.registerAuthRoutes(mux)
}

func (s *Server) registerModelRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/models", s.handleGetModels)
	mux.HandleFunc("PUT /api/models/favorites", s.handleSetFavorites)
	mux.HandleFunc("GET /api/providers", s.handleListProviders)
	mux.HandleFunc("PUT /api/providers/{provider_id}", s.handleUpsertProvider)
	mux.HandleFunc("DELETE /api/providers/{provider_id}", s.handleDeleteProvider)
	mux.HandleFunc("PUT /api/providers/{provider_id}/models/{model_id}", s.handleUpsertModel)
	mux.HandleFunc("DELETE /api/providers/{provider_id}/models/{model_id}", s.handleDeleteModel)
	mux.HandleFunc("PUT /api/providers/{provider_id}/models/{model_id}/thinking-map", s.handleSetThinkingMap)
	mux.HandleFunc("POST /api/providers/{provider_id}/discover", s.handleDiscoverModels)
}

func (s *Server) modelRegistry() (*model.ModelRegistry, error) {
	if s == nil || s.runtime == nil || s.runtime.IsClosed() || s.runtime.Models() == nil {
		return nil, core.ErrRuntimeClosed
	}
	return s.runtime.Models(), nil
}

func (s *Server) handleGetModels(w http.ResponseWriter, _ *http.Request) {
	reg, err := s.modelRegistry()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	grouped := reg.GroupedModels()
	if grouped.Favorites == nil {
		grouped.Favorites = []model.CatalogEntry{}
	}
	if grouped.Providers == nil {
		grouped.Providers = []model.ProviderModelGroup{}
	}
	for i := range grouped.Providers {
		if grouped.Providers[i].Models == nil {
			grouped.Providers[i].Models = []model.CatalogEntry{}
		}
	}
	writeJSON(w, http.StatusOK, grouped)
}

func (s *Server) handleSetFavorites(w http.ResponseWriter, r *http.Request) {
	reg, err := s.modelRegistry()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var req setFavoritesRequest
	if err := decodeJSONObjectBody(w, r, &req, false); err != nil {
		writeAPIError(w, err)
		return
	}
	if req.Favorites == nil {
		writeAPIError(w, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "favorites array is required", map[string]any{"field": "favorites"}))
		return
	}
	cleaned := make([]string, len(req.Favorites))
	for i, fav := range req.Favorites {
		trimmed := strings.TrimSpace(fav)
		if trimmed == "" {
			writeAPIError(w, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "favorite model reference must not be empty", map[string]any{"field": "favorites"}))
			return
		}
		cleaned[i] = trimmed
	}
	if err := reg.SetFavorites(cleaned); err != nil {
		writeAPIError(w, err)
		return
	}
	favs := reg.Config().Favorites
	if favs == nil {
		favs = []string{}
	}
	writeJSON(w, http.StatusOK, favoritesResponse{Favorites: favs})
}

func (s *Server) handleListProviders(w http.ResponseWriter, _ *http.Request) {
	reg, err := s.modelRegistry()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	cfg := reg.Config()
	ids := make([]string, 0, len(cfg.Providers))
	for id := range cfg.Providers {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	providers := make([]providerResponse, 0, len(ids))
	for _, id := range ids {
		providers = append(providers, newProviderResponse(id, cfg.Providers[id]))
	}
	writeJSON(w, http.StatusOK, providersListResponse{Providers: providers})
}

func (s *Server) handleUpsertProvider(w http.ResponseWriter, r *http.Request) {
	reg, err := s.modelRegistry()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	providerID := r.PathValue("provider_id")
	if err := validateProviderIDParam(providerID); err != nil {
		writeAPIError(w, err)
		return
	}
	var req upsertProviderRequest
	if err := decodeJSONObjectBody(w, r, &req, false); err != nil {
		writeAPIError(w, err)
		return
	}
	if req.ProviderID != "" && req.ProviderID != providerID {
		writeAPIError(w, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "body provider_id must match path provider_id", map[string]any{"field": "provider_id"}))
		return
	}
	for i := range req.Models {
		if err := validateModelIDParam(req.Models[i].ID); err != nil {
			writeAPIError(w, err)
			return
		}
	}
	err = reg.UpsertProvider(providerID, model.ProviderConfig{
		Name:    req.Name,
		WireAPI: req.WireAPI,
		BaseURL: req.BaseURL,
		Compat:  req.Compat,
		Models:  req.Models,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	prov, ok := reg.Provider(providerID)
	if !ok {
		writeAPIError(w, fmt.Errorf("%w: %s", model.ErrProviderNotFound, providerID))
		return
	}
	writeJSON(w, http.StatusOK, newProviderResponse(providerID, prov))
}

func (s *Server) handleDeleteProvider(w http.ResponseWriter, r *http.Request) {
	reg, err := s.modelRegistry()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	providerID := r.PathValue("provider_id")
	if err := validateProviderIDParam(providerID); err != nil {
		writeAPIError(w, err)
		return
	}
	if err := reg.DeleteProvider(providerID); err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted":     true,
		"provider_id": providerID,
	})
}

func (s *Server) handleUpsertModel(w http.ResponseWriter, r *http.Request) {
	reg, err := s.modelRegistry()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	providerID, modelID, err := parseProviderAndModelPath(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var req model.ModelConfig
	if err := decodeJSONObjectBody(w, r, &req, false); err != nil {
		writeAPIError(w, err)
		return
	}
	if req.ID == "" {
		req.ID = modelID
	} else if req.ID != modelID {
		writeAPIError(w, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "body id must match path model_id", map[string]any{"field": "id"}))
		return
	}
	if err := reg.UpsertModel(providerID, req); err != nil {
		writeAPIError(w, err)
		return
	}
	resp, err := lookupProviderModel(reg, providerID, modelID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDeleteModel(w http.ResponseWriter, r *http.Request) {
	reg, err := s.modelRegistry()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	providerID, modelID, err := parseProviderAndModelPath(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := reg.DeleteModel(providerID, modelID); err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted":     true,
		"provider_id": providerID,
		"model_id":    modelID,
	})
}

func (s *Server) handleSetThinkingMap(w http.ResponseWriter, r *http.Request) {
	reg, err := s.modelRegistry()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	providerID, modelID, err := parseProviderAndModelPath(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var req setThinkingMapRequest
	if err := decodeJSONObjectBody(w, r, &req, false); err != nil {
		writeAPIError(w, err)
		return
	}
	if req.ThinkingLevelMap == nil {
		writeAPIError(w, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "thinking_level_map object is required", map[string]any{"field": "thinking_level_map"}))
		return
	}
	if err := reg.SetThinkingLevelMap(providerID, modelID, req.ThinkingLevelMap); err != nil {
		writeAPIError(w, err)
		return
	}
	resp, err := lookupProviderModel(reg, providerID, modelID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDiscoverModels(w http.ResponseWriter, r *http.Request) {
	reg, err := s.modelRegistry()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	providerID := r.PathValue("provider_id")
	if err := validateProviderIDParam(providerID); err != nil {
		writeAPIError(w, err)
		return
	}
	merge, err := parseDiscoverMergeParam(w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}

	var opts []model.DiscoveryOption
	if auth := s.runtime.Auth(); auth != nil {
		opts = append(opts, model.WithDiscoveryAuthStore(auth))
	}
	if client := discoveryHTTPClientFromContext(r.Context()); client != nil {
		opts = append(opts, model.WithDiscoveryHTTPClient(client))
	}

	var res model.DiscoveryResult
	if merge {
		res, err = reg.DiscoverAndMerge(r.Context(), providerID, opts...)
	} else {
		res, err = reg.DiscoverModels(r.Context(), providerID, opts...)
	}
	if err != nil {
		writeAPIError(w, err)
		return
	}
	models := res.Models
	if models == nil {
		models = []model.DiscoveredModel{}
	}
	writeJSON(w, http.StatusOK, discoverModelsResponse{
		ProviderID:   providerID,
		Merged:       merge,
		EndpointURL:  res.EndpointURL,
		UsedFallback: res.UsedFallback,
		Models:       models,
	})
}

func parseDiscoverMergeParam(w http.ResponseWriter, r *http.Request) (bool, error) {
	var queryMerge *bool
	if r != nil && r.URL != nil && r.URL.RawQuery != "" {
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return false, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid query string", nil)
		}
		if vals, ok := q["merge"]; ok {
			if len(vals) > 1 {
				return false, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "merge query parameter must not be repeated", map[string]any{"field": "merge"})
			}
			b, parseErr := strconv.ParseBool(vals[0])
			if parseErr != nil {
				return false, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "merge query parameter must be a boolean", map[string]any{"field": "merge"})
			}
			queryMerge = &b
		}
	}

	var req discoverModelsRequest
	if err := decodeJSONObjectBody(w, r, &req, true); err != nil {
		return false, err
	}
	if queryMerge != nil && req.Merge != nil && *queryMerge != *req.Merge {
		return false, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "conflicting merge values in query and request body", map[string]any{"field": "merge"})
	}
	if req.Merge != nil {
		return *req.Merge, nil
	}
	if queryMerge != nil {
		return *queryMerge, nil
	}
	return false, nil
}

func newProviderResponse(providerID string, prov model.ProviderConfig) providerResponse {
	models := prov.Models
	if models == nil {
		models = []model.ModelConfig{}
	}
	return providerResponse{
		ProviderID: providerID,
		Name:       prov.Name,
		WireAPI:    prov.WireAPI,
		BaseURL:    prov.BaseURL,
		Compat:     prov.Compat,
		Models:     models,
	}
}

func lookupProviderModel(reg *model.ModelRegistry, providerID, modelID string) (providerModelResponse, error) {
	prov, ok := reg.Provider(providerID)
	if !ok {
		return providerModelResponse{}, fmt.Errorf("%w: %s", model.ErrProviderNotFound, providerID)
	}
	for i := range prov.Models {
		if prov.Models[i].ID == modelID {
			m := prov.Models[i]
			return providerModelResponse{
				ProviderID: providerID,
				Model:      m,
				Spec:       m.ToSpec(providerID, prov),
			}, nil
		}
	}
	return providerModelResponse{}, fmt.Errorf("%w: %s/%s", model.ErrModelNotFound, providerID, modelID)
}

func parseProviderAndModelPath(r *http.Request) (string, string, error) {
	providerID := r.PathValue("provider_id")
	if err := validateProviderIDParam(providerID); err != nil {
		return "", "", err
	}
	modelID := r.PathValue("model_id")
	if err := validateModelIDParam(modelID); err != nil {
		return "", "", err
	}
	return providerID, modelID, nil
}

func validateProviderIDParam(id string) error {
	if id == "" || strings.TrimSpace(id) != id || strings.ContainsAny(id, "/ \t\r\n") || hasControlRune(id) {
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid provider_id", map[string]any{"field": "provider_id"})
	}
	return nil
}

func validateModelIDParam(id string) error {
	if id == "" || strings.TrimSpace(id) != id || hasControlRune(id) {
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid model_id", map[string]any{"field": "model_id"})
	}
	return nil
}

func hasControlRune(s string) bool {
	return strings.ContainsFunc(s, unicode.IsControl)
}

// decodeJSONObjectBody strictly decodes a single JSON object from r.Body into dst.
// When allowEmpty is true, nil or whitespace-only bodies return nil.
func decodeJSONObjectBody(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) error {
	if r == nil || r.Body == nil {
		if allowEmpty {
			return nil
		}
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "request body is required", nil)
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxJSONBodyBytes))
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return requestTooLargeError(maxBytesErr.Limit)
		}
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "failed to read request body", nil)
	}
	if !utf8.Valid(raw) {
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "request body must be valid UTF-8", nil)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		if allowEmpty {
			return nil
		}
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "request body must not be empty", nil)
	}
	if trimmed[0] != '{' {
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "request body must be a JSON object", nil)
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return classifyJSONDecodeError(err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "request body must contain a single JSON value", nil)
	}
	return nil
}
