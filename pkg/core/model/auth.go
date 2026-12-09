package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

const (
	// CurrentAuthConfigVersion is the current schema version written to auth.json.
	CurrentAuthConfigVersion = 1

	defaultHeaderXAPIKey = "x-api-key"
	//nolint:gosec // HTTP header name constant, not a hardcoded credential.
	headerXGoogAPIKey = "x-goog-api-key"
)

var (
	// ErrInvalidCredential indicates malformed or incomplete credential metadata.
	ErrInvalidCredential = errors.New("invalid auth credential")
	// ErrAuthNotFound indicates no credential entry exists for the requested provider.
	ErrAuthNotFound = errors.New("auth credential not found")
	// ErrAuthNotConfigured indicates a credential entry exists but has an empty secret.
	ErrAuthNotConfigured = errors.New("auth credential secret is empty")
	// ErrNilHTTPRequest indicates AuthProvider.Apply received a nil *http.Request.
	ErrNilHTTPRequest = errors.New("http request is nil")
)

// AuthConfig represents the on-disk schema of ~/.eri/auth.json.
type AuthConfig struct {
	Version   int                       `json:"version"`
	Providers map[string]AuthCredential `json:"providers"`
}

// AuthCredential represents one provider entry inside auth.json.
// Key or Token may contain ${ENV_VAR} placeholders which are expanded only in memory at runtime.
type AuthCredential struct {
	Type   AuthType `json:"type"`
	Key    string   `json:"key,omitempty"`
	Token  string   `json:"token,omitempty"`
	Header string   `json:"header,omitempty"`
	Prefix string   `json:"prefix,omitempty"`
}

// Clone returns a copy of c.
func (c AuthCredential) Clone() AuthCredential {
	return c
}

func (c AuthCredential) rawSecret() string {
	if c.Type == AuthTypeBearer {
		if c.Token != "" {
			return c.Token
		}
		return c.Key
	}
	if c.Key != "" {
		return c.Key
	}
	return c.Token
}

// Validate checks credential fields and ${ENV_VAR} syntax without expanding environment values.
func (c AuthCredential) Validate() error {
	if !c.Type.IsValid() {
		return fmt.Errorf("%w: unsupported auth type %q", ErrInvalidCredential, c.Type)
	}
	if c.Key != "" && c.Token != "" && c.Key != c.Token {
		return fmt.Errorf("%w: key and token cannot both be set to different values", ErrInvalidCredential)
	}
	if strings.ContainsAny(c.Header, "\r\n:") {
		return fmt.Errorf("%w: invalid header name %q", ErrInvalidCredential, c.Header)
	}
	if strings.ContainsAny(c.Prefix, "\r\n") {
		return fmt.Errorf("%w: invalid header prefix", ErrInvalidCredential)
	}
	if raw := c.rawSecret(); raw != "" {
		if _, err := extractEnvPlaceholders(raw); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidCredential, err)
		}
	}
	return nil
}

// AuthCredentialView is the redacted credential summary safe to return from HTTP endpoints.
// It never exposes plaintext keys or resolved environment variable values.
type AuthCredentialView struct {
	Provider    string   `json:"provider"`
	Type        AuthType `json:"type"`
	Header      string   `json:"header,omitempty"`
	Configured  bool     `json:"configured"`
	MaskedValue string   `json:"masked_value,omitempty"`
	EnvVars     []string `json:"env_vars,omitempty"`
}

// ResolvedCredential holds a credential with ${ENV_VAR} placeholders expanded in memory.
type ResolvedCredential struct {
	Provider string
	Type     AuthType
	Secret   string
	Header   string
	Prefix   string
}

// AuthStoreOption configures an AuthStore instance.
type AuthStoreOption func(*AuthStore)

// WithEnvLookup overrides environment variable lookup (defaults to os.LookupEnv).
func WithEnvLookup(fn func(string) (string, bool)) AuthStoreOption {
	return func(s *AuthStore) {
		if fn != nil {
			s.lookupEnv = fn
		}
	}
}

// AuthStore manages concurrent, atomic persistence and runtime resolution of auth.json.
type AuthStore struct {
	mu        sync.RWMutex
	path      string
	cfg       AuthConfig
	lookupEnv func(string) (string, bool)
}

// OpenAuthStore loads auth.json from path, initializing an empty 0600 file if missing.
func OpenAuthStore(path string, opts ...AuthStoreOption) (*AuthStore, error) {
	cleanPath := filepath.Clean(path)
	if cleanPath == "" || cleanPath == "." {
		return nil, fmt.Errorf("%w: empty auth.json path", ErrInvalidCredential)
	}
	s := &AuthStore{
		path:      cleanPath,
		lookupEnv: os.LookupEnv,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if err := s.loadOrInit(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *AuthStore) loadOrInit() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := os.Lstat(s.path); errors.Is(err, os.ErrNotExist) {
		initCfg := AuthConfig{
			Version:   CurrentAuthConfigVersion,
			Providers: make(map[string]AuthCredential),
		}
		if err := atomicWriteJSON(s.path, initCfg, privateFilePerm, true); err != nil {
			return err
		}
		s.cfg = initCfg
		return nil
	} else if err != nil {
		return fmt.Errorf("stat %s: %w", s.path, err)
	}

	cfg, err := readAndValidateAuthFile(s.path)
	if err != nil {
		return err
	}
	s.cfg = cfg
	return nil
}

// Reload re-reads auth.json from disk and atomically replaces the in-memory view.
// On parse, validation, or permission errors, the previous in-memory state is preserved.
func (s *AuthStore) Reload() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := readAndValidateAuthFile(s.path)
	if err != nil {
		return err
	}
	s.cfg = cfg
	return nil
}

// Path returns the cleaned filesystem path of auth.json.
func (s *AuthStore) Path() string {
	return s.path
}

// SetCredential validates and persists a provider credential atomically (Unix 0600),
// preserving ${ENV_VAR} placeholders without expanding or writing plaintext back to disk.
func (s *AuthStore) SetCredential(providerID string, cred AuthCredential) error {
	if err := validateProviderID(providerID); err != nil {
		return err
	}
	if err := cred.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(cred.rawSecret()) == "" {
		return fmt.Errorf("%w: credential secret is empty", ErrAuthNotConfigured)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	next := cloneAuthConfig(s.cfg)
	next.Version = CurrentAuthConfigVersion
	next.Providers[providerID] = cred.Clone()

	if err := atomicWriteJSON(s.path, next, privateFilePerm, true); err != nil {
		return err
	}
	s.cfg = next
	return nil
}

// DeleteCredential removes a provider credential and persists auth.json atomically.
func (s *AuthStore) DeleteCredential(providerID string) error {
	if err := validateProviderID(providerID); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.cfg.Providers[providerID]; !exists {
		return fmt.Errorf("%w: %s", ErrAuthNotFound, providerID)
	}

	next := cloneAuthConfig(s.cfg)
	next.Version = CurrentAuthConfigVersion
	delete(next.Providers, providerID)

	if err := atomicWriteJSON(s.path, next, privateFilePerm, true); err != nil {
		return err
	}
	s.cfg = next
	return nil
}

// View returns the redacted credential view for providerID without exposing plaintext secrets.
func (s *AuthStore) View(providerID string) (AuthCredentialView, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	cred, ok := s.cfg.Providers[providerID]
	if !ok {
		return AuthCredentialView{}, false
	}
	return buildAuthCredentialView(providerID, cred, s.lookupEnv), true
}

// Views returns redacted credential views for all configured providers sorted by provider ID.
func (s *AuthStore) Views() []AuthCredentialView {
	s.mu.RLock()
	defer s.mu.RUnlock()

	ids := make([]string, 0, len(s.cfg.Providers))
	for id := range s.cfg.Providers {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	views := make([]AuthCredentialView, 0, len(ids))
	for _, id := range ids {
		views = append(views, buildAuthCredentialView(id, s.cfg.Providers[id], s.lookupEnv))
	}
	return views
}

// Resolve resolves a provider's credential in memory (expanding ${ENV_VAR}) without mutating disk state.
func (s *AuthStore) Resolve(providerID string) (ResolvedCredential, error) {
	s.mu.RLock()
	cred, ok := s.cfg.Providers[providerID]
	lookup := s.lookupEnv
	s.mu.RUnlock()

	if !ok {
		return ResolvedCredential{}, fmt.Errorf("%w: %s", ErrAuthNotFound, providerID)
	}
	raw := cred.rawSecret()
	if strings.TrimSpace(raw) == "" {
		return ResolvedCredential{}, fmt.Errorf("%w: %s", ErrAuthNotConfigured, providerID)
	}
	secret, _, err := expandEnvPlaceholders(raw, lookup)
	if err != nil {
		return ResolvedCredential{}, err
	}
	if strings.TrimSpace(secret) == "" {
		return ResolvedCredential{}, fmt.Errorf("%w: %s", ErrAuthNotConfigured, providerID)
	}

	return ResolvedCredential{
		Provider: providerID,
		Type:     cred.Type,
		Secret:   secret,
		Header:   cred.Header,
		Prefix:   cred.Prefix,
	}, nil
}

// AuthProvider builds a dynamic APIKeyAuthProvider or BearerAuthProvider bound to s for providerID.
func (s *AuthStore) AuthProvider(providerID string, wireAPI WireAPI) (AuthProvider, error) {
	s.mu.RLock()
	cred, ok := s.cfg.Providers[providerID]
	s.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrAuthNotFound, providerID)
	}

	switch cred.Type {
	case AuthTypeBearer:
		return &BearerAuthProvider{
			resolveFn: func(_ context.Context) (string, error) {
				res, err := s.Resolve(providerID)
				if err != nil {
					return "", err
				}
				if res.Type != AuthTypeBearer {
					return "", fmt.Errorf("%w: provider %s switched auth type to %s", ErrInvalidCredential, providerID, res.Type)
				}
				return res.Secret, nil
			},
		}, nil
	case AuthTypeAPIKey:
		defaultHeader := defaultHeaderForWireAPI(wireAPI)
		return &APIKeyAuthProvider{
			header: cred.Header,
			prefix: cred.Prefix,
			resolveFn: func(_ context.Context) (string, string, string, error) {
				res, err := s.Resolve(providerID)
				if err != nil {
					return "", "", "", err
				}
				if res.Type != AuthTypeAPIKey {
					return "", "", "", fmt.Errorf("%w: provider %s switched auth type to %s", ErrInvalidCredential, providerID, res.Type)
				}
				hdr := res.Header
				if hdr == "" {
					hdr = defaultHeader
				}
				return hdr, res.Prefix, res.Secret, nil
			},
		}, nil
	default:
		return nil, fmt.Errorf("%w: unsupported auth type %q", ErrInvalidCredential, cred.Type)
	}
}

func defaultHeaderForWireAPI(wireAPI WireAPI) string {
	if wireAPI == WireAPIGoogleGemini {
		return headerXGoogAPIKey
	}
	return defaultHeaderXAPIKey
}

func buildAuthCredentialView(providerID string, cred AuthCredential, lookup func(string) (string, bool)) AuthCredentialView {
	view := AuthCredentialView{
		Provider: providerID,
		Type:     cred.Type,
		Header:   cred.Header,
	}
	raw := cred.rawSecret()
	if strings.TrimSpace(raw) == "" {
		return view
	}

	resolved, vars, err := expandEnvPlaceholders(raw, lookup)
	if len(vars) > 0 {
		view.EnvVars = vars
	}
	if err != nil || strings.TrimSpace(resolved) == "" {
		return view
	}
	view.Configured = true
	view.MaskedValue = MaskSecret(resolved)
	return view
}

func readAndValidateAuthFile(path string) (AuthConfig, error) {
	if err := ensurePrivateFilePerm(path); err != nil {
		return AuthConfig{}, err
	}
	// #nosec G304 -- path is the store's configured auth.json path verified via ensurePrivateFilePerm.
	raw, err := os.ReadFile(path)
	if err != nil {
		return AuthConfig{}, fmt.Errorf("read %s: %w", path, err)
	}
	var cfg AuthConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return AuthConfig{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if cfg.Version == 0 {
		cfg.Version = CurrentAuthConfigVersion
	}
	if cfg.Version != CurrentAuthConfigVersion {
		return AuthConfig{}, fmt.Errorf("%w: unsupported auth.json version %d", ErrInvalidCredential, cfg.Version)
	}
	if cfg.Providers == nil {
		cfg.Providers = make(map[string]AuthCredential)
	}
	for id, cred := range cfg.Providers {
		if err := validateProviderID(id); err != nil {
			return AuthConfig{}, err
		}
		if err := cred.Validate(); err != nil {
			return AuthConfig{}, fmt.Errorf("provider %q: %w", id, err)
		}
	}
	return cfg, nil
}

func cloneAuthConfig(cfg AuthConfig) AuthConfig {
	cp := AuthConfig{
		Version:   cfg.Version,
		Providers: make(map[string]AuthCredential, len(cfg.Providers)),
	}
	for k, v := range cfg.Providers {
		cp.Providers[k] = v.Clone()
	}
	return cp
}

// APIKeyAuthProvider applies API key credentials via a configurable HTTP header (default x-api-key).
type APIKeyAuthProvider struct {
	header    string
	prefix    string
	apiKey    string
	resolveFn func(context.Context) (header string, prefix string, key string, err error)
}

// NewAPIKeyAuthProvider constructs an APIKeyAuthProvider using header (default "x-api-key") and apiKey.
func NewAPIKeyAuthProvider(header, apiKey string) *APIKeyAuthProvider {
	if strings.TrimSpace(header) == "" {
		header = defaultHeaderXAPIKey
	}
	return &APIKeyAuthProvider{
		header: header,
		apiKey: apiKey,
	}
}

// Type returns "api_key".
func (p *APIKeyAuthProvider) Type() string {
	return string(AuthTypeAPIKey)
}

// Apply sets the configured API key header on req.
func (p *APIKeyAuthProvider) Apply(ctx context.Context, req *http.Request) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if req == nil {
		return ErrNilHTTPRequest
	}
	header, prefix, key, err := p.resolve(ctx)
	if err != nil {
		return err
	}
	req.Header.Set(header, prefix+key)
	return nil
}

// Refresh verifies or reloads the API key credential.
func (p *APIKeyAuthProvider) Refresh(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	_, _, _, err := p.resolve(ctx)
	return err
}

func (p *APIKeyAuthProvider) resolve(ctx context.Context) (string, string, string, error) {
	if p.resolveFn != nil {
		return p.resolveFn(ctx)
	}
	if strings.TrimSpace(p.apiKey) == "" {
		return "", "", "", ErrAuthNotConfigured
	}
	hdr := p.header
	if strings.TrimSpace(hdr) == "" {
		hdr = defaultHeaderXAPIKey
	}
	return hdr, p.prefix, p.apiKey, nil
}

// BearerAuthProvider applies Authorization: Bearer <token> credentials to outbound requests.
type BearerAuthProvider struct {
	token     string
	resolveFn func(context.Context) (string, error)
}

// NewBearerAuthProvider constructs a BearerAuthProvider for a static bearer token.
func NewBearerAuthProvider(token string) *BearerAuthProvider {
	return &BearerAuthProvider{token: token}
}

// Type returns "bearer".
func (p *BearerAuthProvider) Type() string {
	return string(AuthTypeBearer)
}

// Apply sets Authorization: Bearer <token> on req.
func (p *BearerAuthProvider) Apply(ctx context.Context, req *http.Request) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if req == nil {
		return ErrNilHTTPRequest
	}
	token, err := p.resolve(ctx)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}

// Refresh verifies or reloads the bearer token credential.
func (p *BearerAuthProvider) Refresh(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	_, err := p.resolve(ctx)
	return err
}

func (p *BearerAuthProvider) resolve(ctx context.Context) (string, error) {
	if p.resolveFn != nil {
		return p.resolveFn(ctx)
	}
	if strings.TrimSpace(p.token) == "" {
		return "", ErrAuthNotConfigured
	}
	return p.token, nil
}
