package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	ctxmod "github.com/wax0629/eri/pkg/modules/context"
	"github.com/wax0629/eri/pkg/modules/knowledge"
	"github.com/wax0629/eri/pkg/modules/telemetry"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

const (
	// SnapshotSeqHeader carries the EventBus watermark sampled before executing an /api/* handler.
	SnapshotSeqHeader = "X-Eri-Snapshot-Seq"
	// EventInstanceHeader carries the immutable EventBus startup InstanceID paired with SnapshotSeqHeader.
	EventInstanceHeader = "X-Eri-Event-Instance"
	// MaxJSONBodyBytes limits JSON request bodies accepted by API endpoints (1 MiB).
	MaxJSONBodyBytes int64 = 1 << 20
	// DefaultPageLimit is the default page size when the limit query parameter is omitted.
	DefaultPageLimit = store.DefaultPageLimit
	// MaxPageLimit is the maximum page size accepted by paginated list endpoints.
	MaxPageLimit = store.MaxPageLimit

	contentTypeJSON           = "application/json; charset=utf-8"
	fallbackInternalErrorJSON = `{"error":{"code":"internal_error","message":"internal server error"}}`
)

// Stable machine-readable API error codes documented in docs/api/README.md.
const (
	ErrCodeInvalidInput              = "invalid_input"
	ErrCodeForbidden                 = "forbidden"
	ErrCodeNotFound                  = "not_found"
	ErrCodeMethodNotAllowed          = "method_not_allowed"
	ErrCodeConflict                  = "conflict"
	ErrCodeStaleEpoch                = "stale_epoch"
	ErrCodeInvalidTransition         = "invalid_transition"
	ErrCodeRequestTooLarge           = "request_too_large"
	ErrCodeUnsupportedMediaType      = "unsupported_media_type"
	ErrCodeAuthNotConfigured         = "auth_not_configured"
	ErrCodeWorkspaceUnbound          = "workspace_unbound"
	ErrCodeWorkspaceMissing          = "workspace_missing"
	ErrCodeDedicatedWorkspaceMissing = "dedicated_workspace_missing"
	ErrCodeFileTooLarge              = "file_too_large"
	ErrCodeNotGitRepo                = "not_git_repo"
	ErrCodeGitUnavailable            = "git_unavailable"
	ErrCodeWorktreeDirty             = "worktree_dirty"
	ErrCodeWorktreeExists            = "worktree_exists"
	ErrCodeWorktreeNotManaged        = "worktree_not_managed"
	ErrCodeTaskNotRunning            = "task_not_running"
	ErrCodeContextExhausted          = "context_exhausted"
	ErrCodeSecretDetected            = "secret_detected"
	ErrCodeRateLimited               = "rate_limited"
	ErrCodeUpstreamError             = "upstream_error"
	ErrCodeRuntimeClosed             = "runtime_closed"
	ErrCodeInternalError             = "internal_error"
)

// ErrorEnvelope is the canonical JSON error response returned by all /api/* endpoints.
type ErrorEnvelope struct {
	Error APIError `json:"error"`
}

// APIError describes a structured, client-safe API error payload.
type APIError struct {
	Status  int            `json:"-"`
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

// Error implements the error interface.
func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func newAPIError(status int, code, message string, details map[string]any) *APIError {
	return &APIError{Status: status, Code: code, Message: message, Details: details}
}

func requestTooLargeError(limit int64) *APIError {
	return newAPIError(
		http.StatusRequestEntityTooLarge,
		ErrCodeRequestTooLarge,
		"request body exceeds maximum allowed size",
		map[string]any{"max_bytes": limit},
	)
}

func invalidLimitError() *APIError {
	return newAPIError(
		http.StatusBadRequest,
		ErrCodeInvalidInput,
		fmt.Sprintf("limit must be an integer between 1 and %d", MaxPageLimit),
		map[string]any{"field": "limit", "min": 1, "max": MaxPageLimit},
	)
}

type domainErrorRule struct {
	target  error
	status  int
	code    string
	message string
}

// domainErrorRules maps domain sentinel errors to HTTP statuses and client-safe messages.
// Ordering is significant: store.ErrStaleEpoch must precede store.ErrConflict, local
// credential errors must precede model.ErrDiscoveryAuth, workspace.ErrBindingNotFound and
// workspace.ErrTaskNotFound must precede store.ErrNotFound, workspace.ErrDedicatedWorkspaceMissing
// must precede workspace.ErrWorkspaceMissing, and workspace.ErrFileTooLarge and
// workspace.ErrCommandInvalid must precede workspace.ErrInvalidInput.
var domainErrorRules = []domainErrorRule{
	{store.ErrStaleEpoch, http.StatusConflict, ErrCodeStaleEpoch, "run lease epoch is stale"},
	{store.ErrIncompleteStep, http.StatusConflict, ErrCodeConflict, "cannot fork an incomplete step boundary"},
	{store.ErrInvalidTransition, http.StatusConflict, ErrCodeInvalidTransition, "invalid state transition"},

	{core.ErrRuntimeClosed, http.StatusServiceUnavailable, ErrCodeRuntimeClosed, "runtime is closed"},
	{core.ErrEventBusClosed, http.StatusServiceUnavailable, ErrCodeRuntimeClosed, "runtime is closed"},
	{store.ErrClosed, http.StatusServiceUnavailable, ErrCodeRuntimeClosed, "runtime is closed"},
	{workspace.ErrProcessManagerClosed, http.StatusServiceUnavailable, ErrCodeRuntimeClosed, "runtime is closed"},
	{telemetry.ErrRecorderClosed, http.StatusServiceUnavailable, ErrCodeRuntimeClosed, "runtime is closed"},
	{workspace.ErrGitUnavailable, http.StatusServiceUnavailable, ErrCodeGitUnavailable, "git executable is unavailable on this host"},

	{core.ErrContextExhausted, http.StatusUnprocessableEntity, ErrCodeContextExhausted, "context window exhausted; start a handoff, fork, or switch to a larger model"},
	{knowledge.ErrSecretDetected, http.StatusUnprocessableEntity, ErrCodeSecretDetected, "plaintext secret detected in memory content"},
	{core.ErrAuthStoreRequired, http.StatusUnprocessableEntity, ErrCodeAuthNotConfigured, "authentication store is not configured"},
	{model.ErrAuthNotConfigured, http.StatusUnprocessableEntity, ErrCodeAuthNotConfigured, "authentication credential is not configured"},
	{model.ErrMissingEnvVar, http.StatusUnprocessableEntity, ErrCodeAuthNotConfigured, "required environment variable is not set"},

	{workspace.ErrDedicatedWorkspaceMissing, http.StatusUnprocessableEntity, ErrCodeDedicatedWorkspaceMissing, "dedicated session workspace directory is missing or inaccessible"},
	{workspace.ErrWorkspaceMissing, http.StatusUnprocessableEntity, ErrCodeWorkspaceMissing, "bound workspace directory is missing or inaccessible"},
	{workspace.ErrWorkspaceUnbound, http.StatusUnprocessableEntity, ErrCodeWorkspaceUnbound, "no local workspace directory is bound"},
	{workspace.ErrFileTooLarge, http.StatusUnprocessableEntity, ErrCodeFileTooLarge, "workspace file exceeds size limit"},
	{workspace.ErrNotGitRepo, http.StatusUnprocessableEntity, ErrCodeNotGitRepo, "workspace directory is not a git repository"},
	{workspace.ErrWorktreeNotManaged, http.StatusUnprocessableEntity, ErrCodeWorktreeNotManaged, "session workspace is not a managed git worktree"},

	{model.ErrInvalidCredential, http.StatusBadRequest, ErrCodeInvalidInput, "invalid authentication credential"},
	{model.ErrInvalidEnvPlaceholder, http.StatusBadRequest, ErrCodeInvalidInput, "invalid environment variable placeholder"},

	{workspace.ErrPermissionDenied, http.StatusForbidden, ErrCodeForbidden, "permission denied"},
	{workspace.ErrBindingNotFound, http.StatusNotFound, ErrCodeNotFound, "workspace binding not found"},
	{workspace.ErrTaskNotFound, http.StatusNotFound, ErrCodeNotFound, "task not found"},
	{workspace.ErrFileNotFound, http.StatusNotFound, ErrCodeNotFound, "workspace file or directory not found"},
	{store.ErrNotFound, http.StatusNotFound, ErrCodeNotFound, "resource not found"},
	{model.ErrProviderNotFound, http.StatusNotFound, ErrCodeNotFound, "provider not found"},
	{model.ErrModelNotFound, http.StatusNotFound, ErrCodeNotFound, "model not found"},
	{model.ErrAuthNotFound, http.StatusNotFound, ErrCodeNotFound, "authentication credential not found"},
	{model.ErrDiscoveryNotFound, http.StatusNotFound, ErrCodeNotFound, "upstream models endpoint not found"},
	{telemetry.ErrNotFound, http.StatusNotFound, ErrCodeNotFound, "telemetry record not found"},
	{knowledge.ErrNotFound, http.StatusNotFound, ErrCodeNotFound, "memory file not found"},

	{model.ErrDiscoveryRateLimited, http.StatusTooManyRequests, ErrCodeRateLimited, "upstream provider rate limited"},
	{model.ErrProviderRateLimited, http.StatusTooManyRequests, ErrCodeRateLimited, "upstream provider rate limited"},
	{model.ErrDiscoveryInvalidInput, http.StatusBadRequest, ErrCodeInvalidInput, "invalid model discovery input"},
	{model.ErrProviderInvalidInput, http.StatusBadRequest, ErrCodeInvalidInput, "invalid provider request"},
	{model.ErrDiscoveryAuth, http.StatusBadGateway, ErrCodeUpstreamError, "upstream provider authentication failed"},
	{model.ErrProviderAuth, http.StatusBadGateway, ErrCodeUpstreamError, "upstream provider authentication failed"},
	{model.ErrDiscoveryUpstream, http.StatusBadGateway, ErrCodeUpstreamError, "upstream provider returned an error"},
	{model.ErrProviderUpstream, http.StatusBadGateway, ErrCodeUpstreamError, "upstream provider returned an error"},
	{model.ErrProviderBadRequest, http.StatusBadGateway, ErrCodeUpstreamError, "upstream provider rejected request"},
	{model.ErrProviderTimeout, http.StatusBadGateway, ErrCodeUpstreamError, "upstream provider request timed out"},
	{model.ErrDiscoveryNetwork, http.StatusBadGateway, ErrCodeUpstreamError, "upstream provider network error"},
	{model.ErrProviderNetwork, http.StatusBadGateway, ErrCodeUpstreamError, "upstream provider network error"},
	{model.ErrDiscoveryInvalidResponse, http.StatusBadGateway, ErrCodeUpstreamError, "upstream provider returned an invalid response"},
	{model.ErrStreamIdleTimeout, http.StatusBadGateway, ErrCodeUpstreamError, "upstream provider stream timed out"},
	{model.ErrProviderStream, http.StatusBadGateway, ErrCodeUpstreamError, "upstream provider stream error"},
	{core.ErrStreamClosedBeforeDone, http.StatusBadGateway, ErrCodeUpstreamError, "upstream provider stream closed prematurely"},
	{core.ErrStreamError, http.StatusBadGateway, ErrCodeUpstreamError, "upstream provider stream error"},
	{model.ErrProviderCanceled, http.StatusBadGateway, ErrCodeUpstreamError, "upstream provider request canceled"},

	{workspace.ErrWorktreeDirty, http.StatusConflict, ErrCodeWorktreeDirty, "git worktree has uncommitted or untracked changes"},
	{workspace.ErrWorktreeExists, http.StatusConflict, ErrCodeWorktreeExists, "git worktree or branch already exists"},
	{workspace.ErrSessionHasDedicatedWorkspace, http.StatusConflict, ErrCodeConflict, "session already has a dedicated workspace"},
	{workspace.ErrTaskNotRunning, http.StatusConflict, ErrCodeTaskNotRunning, "task is not running"},
	{store.ErrConflict, http.StatusConflict, ErrCodeConflict, "resource conflict"},
	{model.ErrAmbiguousModel, http.StatusConflict, ErrCodeConflict, "ambiguous model reference across multiple providers"},
	{model.ErrProviderModified, http.StatusConflict, ErrCodeConflict, "provider configuration changed concurrently"},
	{workspace.ErrVersionConflict, http.StatusConflict, ErrCodeConflict, "workspace file version conflict"},
	{workspace.ErrAlreadyExists, http.StatusConflict, ErrCodeConflict, "directory or file already exists"},
	{workspace.ErrEditTargetNotFound, http.StatusConflict, ErrCodeConflict, "edit target text not found"},
	{workspace.ErrEditTargetAmbiguous, http.StatusConflict, ErrCodeConflict, "edit target text matched multiple locations"},
	{knowledge.ErrAlreadyExists, http.StatusConflict, ErrCodeConflict, "memory file already exists"},
	{knowledge.ErrVersionConflict, http.StatusConflict, ErrCodeConflict, "memory file version conflict"},
	{knowledge.ErrEditTargetNotFound, http.StatusConflict, ErrCodeConflict, "edit target text not found"},
	{knowledge.ErrEditTargetAmbiguous, http.StatusConflict, ErrCodeConflict, "edit target text matched multiple locations"},

	{store.ErrInvalidInput, http.StatusBadRequest, ErrCodeInvalidInput, "invalid input"},
	{model.ErrInvalidModelConfig, http.StatusBadRequest, ErrCodeInvalidInput, "invalid model configuration"},
	{core.ErrInvalidConfig, http.StatusBadRequest, ErrCodeInvalidInput, "invalid runtime configuration"},
	{core.ErrModelRequired, http.StatusBadRequest, ErrCodeInvalidInput, "model reference is required"},
	{core.ErrUnsupportedWireAPI, http.StatusBadRequest, ErrCodeInvalidInput, "unsupported wire_api"},
	{core.ErrInvalidEventType, http.StatusBadRequest, ErrCodeInvalidInput, "invalid event type"},
	{core.ErrInvalidEventPayload, http.StatusBadRequest, ErrCodeInvalidInput, "invalid event payload"},
	{workspace.ErrIsDirectory, http.StatusBadRequest, ErrCodeInvalidInput, "target path is a directory"},
	{workspace.ErrNotDirectory, http.StatusBadRequest, ErrCodeInvalidInput, "target path is not a directory"},
	{workspace.ErrBinaryFile, http.StatusBadRequest, ErrCodeInvalidInput, "target file is binary"},
	{workspace.ErrCommandInvalid, http.StatusBadRequest, ErrCodeInvalidInput, "invalid command request"},
	{workspace.ErrInvalidInput, http.StatusBadRequest, ErrCodeInvalidInput, "invalid workspace input"},
	{workspace.ErrInvalidConfig, http.StatusBadRequest, ErrCodeInvalidInput, "invalid workspace configuration"},
	{ctxmod.ErrInvalidInput, http.StatusBadRequest, ErrCodeInvalidInput, "invalid context input"},
	{ctxmod.ErrInvalidConfig, http.StatusBadRequest, ErrCodeInvalidInput, "invalid context configuration"},
	{telemetry.ErrInvalidInput, http.StatusBadRequest, ErrCodeInvalidInput, "invalid telemetry input"},
	{telemetry.ErrInvalidConfig, http.StatusBadRequest, ErrCodeInvalidInput, "invalid telemetry configuration"},
	{knowledge.ErrInvalidPath, http.StatusBadRequest, ErrCodeInvalidInput, "invalid memory path"},
	{knowledge.ErrNoProject, http.StatusBadRequest, ErrCodeInvalidInput, "project_id is required for project memory scope"},
	{knowledge.ErrInvalidInput, http.StatusBadRequest, ErrCodeInvalidInput, "invalid knowledge input"},
	{knowledge.ErrInvalidConfig, http.StatusBadRequest, ErrCodeInvalidInput, "invalid knowledge configuration"},
}

func mapDomainError(err error) APIError {
	if err == nil {
		return APIError{Status: http.StatusInternalServerError, Code: ErrCodeInternalError, Message: "internal server error"}
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr != nil {
		out := *apiErr
		if out.Status <= 0 {
			out.Status = http.StatusInternalServerError
		}
		if out.Code == "" {
			out.Code = ErrCodeInternalError
		}
		if out.Message == "" {
			out.Message = http.StatusText(out.Status)
		}
		return out
	}
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return *requestTooLargeError(maxBytesErr.Limit)
	}
	if errors.Is(err, store.ErrInvalidMarker) {
		return APIError{
			Status:  http.StatusBadRequest,
			Code:    ErrCodeInvalidInput,
			Message: "invalid or expired pagination marker",
			Details: map[string]any{"field": "marker"},
		}
	}
	if errors.Is(err, workspace.ErrPathEscape) {
		return APIError{
			Status:  http.StatusForbidden,
			Code:    ErrCodeForbidden,
			Message: "path escapes workspace root",
			Details: map[string]any{"reason": workspace.ReasonPathEscape},
		}
	}
	var secErr *knowledge.SecretDetectedError
	if errors.As(err, &secErr) && secErr != nil {
		var details map[string]any
		if rule := strings.TrimSpace(secErr.Rule); rule != "" {
			details = map[string]any{"rule": rule}
		}
		return APIError{Status: http.StatusUnprocessableEntity, Code: ErrCodeSecretDetected, Message: "plaintext secret detected in memory content", Details: details}
	}
	var kvcErr *knowledge.VersionConflictError
	if errors.As(err, &kvcErr) && kvcErr != nil {
		details := map[string]any{"current_version": kvcErr.CurrentVersion, "current_content": kvcErr.CurrentContent}
		if kvcErr.ConflictDraftPath != "" {
			details["conflict_draft_path"] = kvcErr.ConflictDraftPath
		}
		return APIError{Status: http.StatusConflict, Code: ErrCodeConflict, Message: "memory file version conflict", Details: details}
	}
	for _, r := range domainErrorRules {
		if errors.Is(err, r.target) {
			return APIError{Status: r.status, Code: r.code, Message: r.message}
		}
	}
	return APIError{Status: http.StatusInternalServerError, Code: ErrCodeInternalError, Message: "internal server error"}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		w.Header().Set("Content-Type", contentTypeJSON)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(fallbackInternalErrorJSON))
		return
	}
	w.Header().Set("Content-Type", contentTypeJSON)
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeAPIError(w http.ResponseWriter, err error) {
	apiErr := mapDomainError(err)
	writeJSON(w, apiErr.Status, ErrorEnvelope{Error: apiErr})
}

// decodeJSONBody strictly decodes a single JSON value from r.Body into dst.
// Bodies over MaxJSONBodyBytes fail with 413 request_too_large; unknown fields,
// empty bodies, malformed JSON, and trailing tokens fail with 400 invalid_input.
func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	if r == nil || r.Body == nil {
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
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		return classifyJSONDecodeError(err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "request body must contain a single JSON value", nil)
	}
	return nil
}

func classifyJSONDecodeError(err error) error {
	var invalidDstErr *json.InvalidUnmarshalError
	if errors.As(err, &invalidDstErr) {
		return err
	}
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.Is(err, io.EOF):
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "request body must not be empty", nil)
	case errors.Is(err, io.ErrUnexpectedEOF), errors.As(err, &syntaxErr):
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "malformed JSON request body", nil)
	case errors.As(err, &typeErr):
		if typeErr.Field != "" {
			return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, fmt.Sprintf("invalid type for field %q", typeErr.Field), map[string]any{"field": typeErr.Field})
		}
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid JSON value type", nil)
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "request body contains unknown field", nil)
	default:
		return newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid JSON request body", nil)
	}
}

// PageParams holds parsed cursor pagination query parameters (marker + limit).
type PageParams struct {
	Marker string
	Limit  int
}

// PageResponse is the canonical cursor-paginated list response envelope.
type PageResponse[T any] struct {
	Items      []T    `json:"items"`
	NextMarker string `json:"next_marker"`
	HasMore    bool   `json:"has_more"`
}

func parsePageParams(r *http.Request) (PageParams, error) {
	params := PageParams{Limit: DefaultPageLimit}
	if r == nil || r.URL == nil {
		return params, nil
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return PageParams{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid query string", nil)
	}
	if vals, ok := q["marker"]; ok {
		if len(vals) > 1 {
			return PageParams{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "marker query parameter must not be repeated", map[string]any{"field": "marker"})
		}
		params.Marker = vals[0]
	}
	if vals, ok := q["limit"]; ok {
		if len(vals) > 1 {
			return PageParams{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "limit query parameter must not be repeated", map[string]any{"field": "limit"})
		}
		n, err := strconv.Atoi(vals[0])
		if err != nil || n < 1 || n > MaxPageLimit {
			return PageParams{}, invalidLimitError()
		}
		params.Limit = n
	}
	return params, nil
}

// SSECursorParams holds parsed SSE reconnect cursor parameters (Last-Event-ID takes precedence
// over query after_seq + instance_id per WHATWG EventSource semantics).
type SSECursorParams struct {
	AfterSeq             *uint64
	InstanceID           string
	RequireInstanceMatch bool
	FromLastEventID      bool
}

// ParseSSECursor extracts reconnect cursor parameters from r.
// When Last-Event-ID is present and non-empty, it takes strict precedence over query after_seq
// and instance_id and must parse as "<instance_id>:<seq>".
func ParseSSECursor(r *http.Request) (SSECursorParams, error) {
	if r == nil {
		return SSECursorParams{}, nil
	}
	if lastID := strings.TrimSpace(r.Header.Get("Last-Event-ID")); lastID != "" {
		cur, err := core.ParseEventCursor(lastID)
		if err != nil {
			return SSECursorParams{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid Last-Event-ID cursor format", map[string]any{"field": "Last-Event-ID"})
		}
		seq := cur.Seq
		return SSECursorParams{
			AfterSeq:             &seq,
			InstanceID:           cur.InstanceID,
			RequireInstanceMatch: true,
			FromLastEventID:      true,
		}, nil
	}
	if r.URL == nil || r.URL.RawQuery == "" {
		return SSECursorParams{}, nil
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return SSECursorParams{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid query string", nil)
	}
	var out SSECursorParams
	if vals, ok := q["after_seq"]; ok {
		if len(vals) > 1 {
			return SSECursorParams{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "after_seq query parameter must not be repeated", map[string]any{"field": "after_seq"})
		}
		if vals[0] != "" {
			seq, parseErr := strconv.ParseUint(vals[0], 10, 64)
			if parseErr != nil {
				return SSECursorParams{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "after_seq must be an unsigned integer", map[string]any{"field": "after_seq"})
			}
			out.AfterSeq = &seq
			out.RequireInstanceMatch = true
		}
	}
	if vals, ok := q["instance_id"]; ok {
		if len(vals) > 1 {
			return SSECursorParams{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "instance_id query parameter must not be repeated", map[string]any{"field": "instance_id"})
		}
		if vals[0] != "" {
			if strings.ContainsAny(vals[0], " \t\r\n:") {
				return SSECursorParams{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid instance_id format", map[string]any{"field": "instance_id"})
			}
			out.InstanceID = vals[0]
		}
	}
	return out, nil
}

func (s *Server) withSnapshotSeqHeader(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s != nil && s.runtime != nil {
			if bus := s.runtime.Events(); bus != nil {
				cur := bus.SnapshotCursor()
				w.Header().Set(EventInstanceHeader, cur.InstanceID)
				w.Header().Set(SnapshotSeqHeader, strconv.FormatUint(cur.Seq, 10))
			}
		}
		next.ServeHTTP(w, r)
	})
}

func isSafeHTTPMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

func validateAPIWriteRequest(r *http.Request) error {
	if r == nil || isSafeHTTPMethod(r.Method) {
		return nil
	}
	if err := validateWriteOrigin(r); err != nil {
		return err
	}
	return validateWriteContentType(r)
}

func validateWriteOrigin(r *http.Request) error {
	fetchSiteVals := r.Header.Values("Sec-Fetch-Site")
	if len(fetchSiteVals) > 1 {
		return newAPIError(http.StatusForbidden, ErrCodeForbidden, "cross-site write request rejected", nil)
	}
	if len(fetchSiteVals) == 1 && fetchSiteVals[0] != "" {
		switch strings.ToLower(strings.TrimSpace(fetchSiteVals[0])) {
		case "same-origin", "none":
			return nil
		default:
			return newAPIError(http.StatusForbidden, ErrCodeForbidden, "cross-site write request rejected", nil)
		}
	}

	originVals := r.Header.Values("Origin")
	if len(originVals) > 1 {
		return newAPIError(http.StatusForbidden, ErrCodeForbidden, "cross-site write request rejected", nil)
	}
	if len(originVals) == 0 || originVals[0] == "" {
		return nil
	}
	u, err := url.Parse(originVals[0])
	if err != nil || u.Host == "" || r.Host == "" ||
		(u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" ||
		u.Host != r.Host {
		return newAPIError(http.StatusForbidden, ErrCodeForbidden, "cross-origin write request rejected", nil)
	}
	return nil
}

func validateWriteContentType(r *http.Request) error {
	ctVals := r.Header.Values("Content-Type")
	if len(ctVals) > 1 {
		return newAPIError(http.StatusUnsupportedMediaType, ErrCodeUnsupportedMediaType, "Content-Type must be application/json", nil)
	}
	if len(ctVals) == 0 || ctVals[0] == "" {
		return nil
	}
	mediaType, _, err := mime.ParseMediaType(ctVals[0])
	if err != nil || mediaType != "application/json" {
		return newAPIError(http.StatusUnsupportedMediaType, ErrCodeUnsupportedMediaType, "Content-Type must be application/json", nil)
	}
	return nil
}

func (s *Server) withAPIEnvelope(apiMux *http.ServeMux) http.Handler {
	return s.withSnapshotSeqHeader(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := validateAPIWriteRequest(r); err != nil {
			writeAPIError(w, err)
			return
		}
		if s == nil || s.runtime == nil || s.runtime.IsClosed() {
			writeAPIError(w, core.ErrRuntimeClosed)
			return
		}
		h, pattern := apiMux.Handler(r)
		if pattern != "" {
			// Dispatch via ServeMux so Go 1.24 populates r.PathValue(...) and passes
			// the unwrapped ResponseWriter (preserving http.Flusher for SSE routes).
			apiMux.ServeHTTP(w, r)
			return
		}
		probe := &statusProbeWriter{header: make(http.Header)}
		h.ServeHTTP(probe, r)
		switch probe.status {
		case http.StatusMethodNotAllowed:
			if allow := probe.header.Get("Allow"); allow != "" {
				w.Header().Set("Allow", allow)
			}
			writeAPIError(w, newAPIError(http.StatusMethodNotAllowed, ErrCodeMethodNotAllowed, "method not allowed", nil))
		case http.StatusMovedPermanently, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			if loc := probe.header.Get("Location"); loc != "" {
				w.Header().Set("Location", loc)
			}
			w.WriteHeader(probe.status)
		default:
			writeAPIError(w, newAPIError(http.StatusNotFound, ErrCodeNotFound, "api endpoint not found", nil))
		}
	}))
}

type statusProbeWriter struct {
	header http.Header
	status int
}

func (w *statusProbeWriter) Header() http.Header { return w.header }

func (w *statusProbeWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}

func (w *statusProbeWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return len(p), nil
}
