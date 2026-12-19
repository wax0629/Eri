package model

import (
	"context"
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
	if c.Header != "" && !isValidHTTPHeaderName(c.Header) {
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
		created, createErr := createExclusiveJSON(s.path, initCfg, privateFilePerm, true)
		if createErr != nil {
			return createErr
		}
		if created {
			s.cfg = initCfg
			return nil
		}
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
	cred, ok := s.cfg.Providers[providerID]
	lookup := s.lookupEnv
	s.mu.RUnlock()

	if !ok {
		return AuthCredentialView{}, false
	}
	return buildAuthCredentialView(providerID, cred, lookup), true
}

// Views returns redacted credential views for all configured providers sorted by provider ID.
func (s *AuthStore) Views() []AuthCredentialView {
	type snapshotEntry struct {
		id   string
		cred AuthCredential
	}

	s.mu.RLock()
	entries := make([]snapshotEntry, 0, len(s.cfg.Providers))
	for id, cred := range s.cfg.Providers {
		entries = append(entries, snapshotEntry{id: id, cred: cred})
	}
	lookup := s.lookupEnv
	s.mu.RUnlock()

	slices.SortFunc(entries, func(a, b snapshotEntry) int {
		return strings.Compare(a.id, b.id)
	})

	views := make([]AuthCredentialView, 0, len(entries))
	for _, entry := range entries {
		views = append(views, buildAuthCredentialView(entry.id, entry.cred, lookup))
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

// AuthProvider builds a dynamic AuthProvider bound to s for providerID.
// It resolves the latest credential on each Apply/Refresh call and adapts automatically
// if the provider switches between api_key and bearer credentials via SetCredential.
func (s *AuthStore) AuthProvider(providerID string, wireAPI WireAPI) (AuthProvider, error) {
	s.mu.RLock()
	cred, ok := s.cfg.Providers[providerID]
	s.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrAuthNotFound, providerID)
	}
	if !cred.Type.IsValid() {
		return nil, fmt.Errorf("%w: unsupported auth type %q", ErrInvalidCredential, cred.Type)
	}

	return &storeAuthProvider{
		store:         s,
		providerID:    providerID,
		defaultHeader: defaultHeaderForWireAPI(wireAPI),
		fallbackType:  cred.Type,
	}, nil
}

type storeAuthProvider struct {
	store         *AuthStore
	providerID    string
	defaultHeader string
	fallbackType  AuthType
}

func (p *storeAuthProvider) Type() string {
	p.store.mu.RLock()
	cred, ok := p.store.cfg.Providers[p.providerID]
	p.store.mu.RUnlock()
	if ok && cred.Type.IsValid() {
		return string(cred.Type)
	}
	return string(p.fallbackType)
}

func (p *storeAuthProvider) Apply(ctx context.Context, req *http.Request) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if req == nil {
		return ErrNilHTTPRequest
	}
	res, err := p.store.Resolve(p.providerID)
	if err != nil {
		return err
	}
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	switch res.Type {
	case AuthTypeBearer:
		req.Header.Set("Authorization", "Bearer "+res.Secret)
		return nil
	case AuthTypeAPIKey:
		hdr := res.Header
		if strings.TrimSpace(hdr) == "" {
			hdr = p.defaultHeader
		}
		req.Header.Set(hdr, res.Prefix+res.Secret)
		return nil
	default:
		return fmt.Errorf("%w: unsupported auth type %q", ErrInvalidCredential, res.Type)
	}
}

func (p *storeAuthProvider) RedactionHints() AuthRedactionHints {
	p.store.mu.RLock()
	cred, ok := p.store.cfg.Providers[p.providerID]
	p.store.mu.RUnlock()
	if !ok {
		return AuthRedactionHints{
			HeaderNames: []string{"Authorization", p.defaultHeader},
		}
	}
	switch cred.Type {
	case AuthTypeBearer:
		return AuthRedactionHints{HeaderNames: []string{"Authorization"}}
	case AuthTypeAPIKey:
		hdr := strings.TrimSpace(cred.Header)
		if hdr == "" {
			hdr = p.defaultHeader
		}
		return AuthRedactionHints{HeaderNames: []string{hdr}}
	default:
		hdrs := []string{"Authorization", p.defaultHeader}
		if h := strings.TrimSpace(cred.Header); h != "" {
			hdrs = append(hdrs, h)
		}
		return AuthRedactionHints{HeaderNames: hdrs}
	}
}

func (p *storeAuthProvider) Refresh(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	res, err := p.store.Resolve(p.providerID)
	if err != nil {
		return err
	}
	if !res.Type.IsValid() {
		return fmt.Errorf("%w: unsupported auth type %q", ErrInvalidCredential, res.Type)
	}
	return nil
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
	raw, err := readConfigFile(path, true)
	if err != nil {
		return AuthConfig{}, err
	}
	var cfg AuthConfig
	if err := unmarshalJSONObject(raw, &cfg); err != nil {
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
	header string
	prefix string
	apiKey string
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
	header, prefix, key, err := p.resolve()
	if err != nil {
		return err
	}
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Set(header, prefix+key)
	return nil
}

// RedactionHints declares the HTTP header name carrying the API key for wire observation redaction.
func (p *APIKeyAuthProvider) RedactionHints() AuthRedactionHints {
	hdr := strings.TrimSpace(p.header)
	if hdr == "" {
		hdr = defaultHeaderXAPIKey
	}
	return AuthRedactionHints{HeaderNames: []string{hdr}}
}

// Refresh verifies the API key credential is configured.
func (p *APIKeyAuthProvider) Refresh(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	_, _, _, err := p.resolve()
	return err
}

func (p *APIKeyAuthProvider) resolve() (string, string, string, error) {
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
	token string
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
	token, err := p.resolve()
	if err != nil {
		return err
	}
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}

// RedactionHints declares the Authorization header for wire observation redaction.
func (p *BearerAuthProvider) RedactionHints() AuthRedactionHints {
	return AuthRedactionHints{HeaderNames: []string{"Authorization"}}
}

// Refresh verifies the bearer token credential is configured.
func (p *BearerAuthProvider) Refresh(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	_, err := p.resolve()
	return err
}

func (p *BearerAuthProvider) resolve() (string, error) {
	if strings.TrimSpace(p.token) == "" {
		return "", ErrAuthNotConfigured
	}
	return p.token, nil
}

// isValidHTTPHeaderName validates RFC 7230 token syntax (1*tchar) for HTTP field names.
func isValidHTTPHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		if !isHTTPTokenChar(name[i]) {
			return false
		}
	}
	return true
}

func isHTTPTokenChar(c byte) bool {
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
		return true
	}
	switch c {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	default:
		return false
	}
}
