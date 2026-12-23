package knowledge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/wax0629/eri/pkg/core"
)

// CapabilityModule is the runtime capability identifier declared by pkg/modules/knowledge.
const CapabilityModule = "pkg/modules/knowledge"

var (
	// ErrInvalidConfig indicates an invalid Module, FileMemoryStore, or ModuleOption configuration.
	ErrInvalidConfig = errors.New("knowledge: invalid configuration")
	// ErrInvalidInput indicates a missing, malformed, or out-of-range request argument.
	ErrInvalidInput = errors.New("knowledge: invalid input")
	// ErrInvalidPath indicates a memory path violates .md, relative, hidden, or traversal rules.
	ErrInvalidPath = errors.New("knowledge: invalid memory path")
	// ErrNoProject indicates project-scoped memory was requested without an associated project_id.
	ErrNoProject = errors.New("knowledge: session has no associated project; use memory://global/... instead")
	// ErrNotFound indicates the requested memory file does not exist.
	ErrNotFound = errors.New("knowledge: memory file not found")
	// ErrAlreadyExists indicates a create-only write targeted an existing memory file.
	ErrAlreadyExists = errors.New("knowledge: memory file already exists")
	// ErrVersionConflict indicates an optimistic-lock expected_version mismatch (#5 §3.2 #8).
	ErrVersionConflict = errors.New("knowledge: memory version conflict")
	// ErrEditTargetNotFound indicates Edit could not locate OldText in the target memory file.
	ErrEditTargetNotFound = errors.New("knowledge: edit target text not found")
	// ErrEditTargetAmbiguous indicates Edit matched OldText multiple times without ReplaceAll.
	ErrEditTargetAmbiguous = errors.New("knowledge: edit target text matched multiple locations")
	// ErrSecretDetected indicates memory content matched a plaintext secret pattern or known key.
	ErrSecretDetected = errors.New("knowledge: plaintext secret detected in memory content")

	builtinSecretRules = []struct {
		name    string
		pattern *regexp.Regexp
	}{
		{"private_key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)},
		{"provider_sk_key", regexp.MustCompile(`sk-(?:ant|proj|live|test)-[A-Za-z0-9_-]{16,}`)},
		{"github_token", regexp.MustCompile(`ghp_[A-Za-z0-9]{20,}`)},
		{"github_pat", regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`)},
		{"google_api_key", regexp.MustCompile(`AIza[0-9A-Za-z_-]{30,}`)},
		{"aws_access_key", regexp.MustCompile(`AKIA[0-9A-Z]{16}`)},
		{"slack_token", regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`)},
		{"bearer_token", regexp.MustCompile(`(?i)authorization\s*:\s*bearer\s+[A-Za-z0-9._-]{20,}`)},
		{"url_credentials", regexp.MustCompile(`https?://[^/\s:@]+:[^/\s@]+@`)},
	}
)

// VersionConflictError wraps ErrVersionConflict with current on-disk state and optional conflict draft path.
type VersionConflictError struct {
	Scope                                                                       MemoryScope
	RelPath, ExpectedVersion, CurrentVersion, CurrentContent, ConflictDraftPath string
	Missing                                                                     bool
}

// Error formats a human-readable version conflict message without echoing file content.
func (e *VersionConflictError) Error() string {
	if e == nil {
		return ErrVersionConflict.Error()
	}
	target := e.RelPath
	if e.Scope != "" && target != "" {
		target = FormatMemoryURI(e.Scope, target)
	}
	if e.Missing && e.ExpectedVersion != "" {
		return fmt.Sprintf("%s: %s does not exist (expected %s)", ErrVersionConflict, target, e.ExpectedVersion)
	}
	return fmt.Sprintf("%s: %s (expected %q, current %q)", ErrVersionConflict, target, e.ExpectedVersion, e.CurrentVersion)
}

// Unwrap allows errors.Is(err, ErrVersionConflict) to match VersionConflictError.
func (e *VersionConflictError) Unwrap() error { return ErrVersionConflict }

// SecretDetectedError wraps ErrSecretDetected with the matched rule name and never echoes plaintext secrets.
type SecretDetectedError struct{ Rule string }

// Error formats a redacted error message naming only the matched rule.
func (e *SecretDetectedError) Error() string {
	if e == nil || strings.TrimSpace(e.Rule) == "" {
		return ErrSecretDetected.Error()
	}
	return fmt.Sprintf("%s (rule=%s): store environment variable names instead of plaintext credentials", ErrSecretDetected, e.Rule)
}

// Unwrap allows errors.Is(err, ErrSecretDetected) to match SecretDetectedError.
func (e *SecretDetectedError) Unwrap() error { return ErrSecretDetected }

// ContentVersion returns the canonical "sha256:<hex>" version fingerprint for data.
func ContentVersion(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// KnownSecretsFunc returns known real provider secrets for exact literal matching.
type KnownSecretsFunc func() []string

type secretDetector struct {
	staticSecrets []string
	dynamicFn     KnownSecretsFunc
}

func normalizeKnownSecret(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || (strings.HasPrefix(s, "${") && strings.HasSuffix(s, "}") && !strings.Contains(s[2:len(s)-1], "}")) {
		return "", false
	}
	return s, true
}

func newSecretDetector(staticSecrets []string, dynamicFn KnownSecretsFunc) *secretDetector {
	var cleaned []string
	for _, s := range staticSecrets {
		if norm, ok := normalizeKnownSecret(s); ok {
			cleaned = append(cleaned, norm)
		}
	}
	return &secretDetector{staticSecrets: cleaned, dynamicFn: dynamicFn}
}

func (d *secretDetector) check(content string) error {
	if content == "" {
		return nil
	}
	for _, r := range builtinSecretRules {
		if r.pattern.MatchString(content) {
			return &SecretDetectedError{Rule: r.name}
		}
	}
	if d == nil {
		return nil
	}
	for _, s := range d.staticSecrets {
		if strings.Contains(content, s) {
			return &SecretDetectedError{Rule: "known_secret"}
		}
	}
	if d.dynamicFn != nil {
		for _, s := range d.dynamicFn() {
			if norm, ok := normalizeKnownSecret(s); ok && strings.Contains(content, norm) {
				return &SecretDetectedError{Rule: "known_secret"}
			}
		}
	}
	return nil
}

// ModuleConfig configures the headless knowledge Module.
type ModuleConfig struct {
	HomeDir            string
	Memory             MemoryStore
	WorkspaceDir       WorkspaceDirResolver
	SessionProject     SessionProjectResolver
	PackSkills         []PackSkillSource
	KnownSecrets       []string
	KnownSecretsFunc   KnownSecretsFunc
	MaxMemoryFileBytes int64
}

type sessionL1Snapshot struct {
	boundDir, projectID string
	segments            []string
}

type sessionBuildLock struct {
	sem  chan struct{}
	refs int
}

// Module owns the white-box MemoryStore, four-source skill scanner, root AGENTS.md loader,
// and session-locked Layer 1 ContextHook.
type Module struct {
	homeDir        string
	memory         MemoryStore
	workspaceDir   WorkspaceDirResolver
	sessionProject SessionProjectResolver
	packSkills     []PackSkillSource
	mu             sync.RWMutex
	cache          map[string]sessionL1Snapshot
	gen            map[string]uint64
	buildLocks     map[string]*sessionBuildLock
}

var _ core.ContextHook = (*Module)(nil)

// NewModule validates cfg and constructs a concurrency-safe knowledge Module.
func NewModule(cfg ModuleConfig) (*Module, error) {
	home := strings.TrimSpace(cfg.HomeDir)
	if home == "" && cfg.Memory == nil {
		return nil, fmt.Errorf("%w: home_dir or memory store is required", ErrInvalidConfig)
	}
	if home != "" {
		absHome, err := filepath.Abs(home)
		if err != nil {
			return nil, fmt.Errorf("%w: resolve home_dir: %w", ErrInvalidConfig, err)
		}
		home = filepath.Clean(absHome)
	}
	mem := cfg.Memory
	if mem == nil {
		var err error
		if mem, err = NewFileMemoryStore(FileMemoryStoreConfig{RootDir: filepath.Join(home, "memory"), SessionProject: cfg.SessionProject, KnownSecrets: cfg.KnownSecrets, KnownSecretsFunc: cfg.KnownSecretsFunc, MaxFileBytes: cfg.MaxMemoryFileBytes}); err != nil {
			return nil, err
		}
	}
	return &Module{homeDir: home, memory: mem, workspaceDir: cfg.WorkspaceDir, sessionProject: cfg.SessionProject, packSkills: slices.Clone(cfg.PackSkills), cache: make(map[string]sessionL1Snapshot), gen: make(map[string]uint64), buildLocks: make(map[string]*sessionBuildLock)}, nil
}

// Memory returns the module's MemoryStore instance.
func (m *Module) Memory() MemoryStore {
	if m == nil {
		return nil
	}
	return m.memory
}

// ListSkills scans all four skill sources and inspects bound workspace AGENTS.md status.
func (m *Module) ListSkills(ctx context.Context, req ListSkillsRequest) (ListSkillsResult, error) {
	if m == nil {
		return ListSkillsResult{}, fmt.Errorf("%w: knowledge module is nil", ErrInvalidConfig)
	}
	c := ctxOrBG(ctx)
	boundDir, err := m.resolveBoundDir(c, strings.TrimSpace(req.SessionID), strings.TrimSpace(req.ProjectID))
	if err != nil {
		return ListSkillsResult{}, err
	}
	items, err := scanFourSourceSkills(c, m.homeDir, boundDir, m.packSkills)
	if err != nil {
		return ListSkillsResult{}, err
	}
	_, agentsStatus := loadRootAgentsMD(boundDir)
	return ListSkillsResult{Items: items, AgentsMD: agentsStatus}, nil
}

// InvalidateSession drops the cached Layer 1 snapshot for sessionID so the next BuildContext reloads from disk.
func (m *Module) InvalidateSession(sessionID string) {
	if sid := strings.TrimSpace(sessionID); m != nil && sid != "" {
		m.mu.Lock()
		m.gen[sid]++
		delete(m.cache, sid)
		m.mu.Unlock()
	}
}

func (m *Module) lockSessionBuild(ctx context.Context, sid string) (func(), error) {
	m.mu.Lock()
	entry := m.buildLocks[sid]
	if entry == nil {
		entry = &sessionBuildLock{sem: make(chan struct{}, 1)}
		m.buildLocks[sid] = entry
	}
	entry.refs++
	m.mu.Unlock()
	drop := func() {
		m.mu.Lock()
		if entry.refs--; entry.refs == 0 && m.buildLocks[sid] == entry {
			delete(m.buildLocks, sid)
		}
		m.mu.Unlock()
	}
	select {
	case entry.sem <- struct{}{}:
		return func() { <-entry.sem; drop() }, nil
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
}

// PeekLayer1Segments returns the session's locked Layer 1 segments if cached, or builds them
// from disk without populating the session cache (used for side-effect-free budget inspection).
func (m *Module) PeekLayer1Segments(ctx context.Context, sessionID, projectID string) ([]string, error) {
	return m.buildLayer1(ctx, sessionID, projectID, false)
}

// BuildContext assembles and session-locks Layer 1 segments (Skill L0 -> root AGENTS.md -> global MEMORY.md -> project MEMORY.md).
func (m *Module) BuildContext(ctx context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
	segs, err := m.buildLayer1(ctx, in.Session.ID, in.Session.ProjectID, true)
	if err != nil {
		return core.ContextContribution{}, err
	}
	return core.ContextContribution{Layer1Segments: segs}, nil
}

func (m *Module) buildLayer1(ctx context.Context, rawSID, rawPID string, cacheResult bool) ([]string, error) {
	if m == nil {
		return nil, fmt.Errorf("%w: knowledge module is nil", ErrInvalidConfig)
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return nil, err
	}
	sid, pid, startGen := strings.TrimSpace(rawSID), strings.TrimSpace(rawPID), uint64(0)
	if sid != "" {
		unlock, err := m.lockSessionBuild(c, sid)
		if err != nil {
			return nil, err
		}
		defer unlock()
		m.mu.RLock()
		startGen = m.gen[sid]
		m.mu.RUnlock()
	}
	if pid == "" && sid != "" && m.sessionProject != nil {
		resolvedPID, err := m.sessionProject(c, sid)
		if err != nil {
			return nil, fmt.Errorf("resolve session project: %w", err)
		}
		pid = strings.TrimSpace(resolvedPID)
	}
	boundDir, err := m.resolveBoundDir(c, sid, pid)
	if err != nil {
		return nil, err
	}
	if sid != "" {
		m.mu.RLock()
		snap, ok := m.cache[sid]
		genNow := m.gen[sid]
		m.mu.RUnlock()
		if ok && genNow == startGen && snap.boundDir == boundDir && snap.projectID == pid {
			return slices.Clone(snap.segments), nil
		}
	}
	skills, err := scanFourSourceSkills(c, m.homeDir, boundDir, m.packSkills)
	if err != nil {
		return nil, err
	}
	var segments []string
	if l0 := formatSkillL0Index(skills); l0 != "" {
		segments = append(segments, l0)
	}
	if agentsSeg, _ := loadRootAgentsMD(boundDir); agentsSeg != "" {
		segments = append(segments, agentsSeg)
	}
	for _, r := range []struct {
		scope      MemoryScope
		pid, title string
	}{{ScopeGlobal, "", "Global Memory"}, {ScopeProject, pid, "Project Memory"}} {
		if r.scope == ScopeProject && r.pid == "" {
			continue
		}
		seg, mErr := m.loadMemoryIndexSegment(c, r.scope, r.pid, r.title)
		if mErr != nil {
			return nil, mErr
		}
		if seg != "" {
			segments = append(segments, seg)
		}
	}
	if cacheResult && sid != "" {
		m.mu.Lock()
		if m.gen[sid] == startGen {
			m.gen[sid]++
			m.cache[sid] = sessionL1Snapshot{boundDir: boundDir, projectID: pid, segments: slices.Clone(segments)}
		}
		m.mu.Unlock()
	}
	return segments, nil
}

func (m *Module) loadMemoryIndexSegment(ctx context.Context, scope MemoryScope, projectID, title string) (string, error) {
	if m.memory == nil {
		return "", nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	content, err := "", error(nil)
	if fsStore, ok := m.memory.(*FileMemoryStore); ok {
		content, err = fsStore.readBoundedPrefix(ctx, scope, projectID, "MEMORY.md", MaxMemoryIndexBytes+4096)
	} else if res, rErr := m.memory.Read(ctx, ReadMemoryRequest{Scope: scope, ProjectID: projectID, RelPath: "MEMORY.md"}); rErr == nil {
		content = res.Content
	} else {
		err = rErr
	}
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrNoProject) || errors.Is(err, ErrInvalidPath) || errors.Is(err, ErrInvalidInput) || errors.Is(err, os.ErrPermission) {
			return "", nil
		}
		return "", err
	}
	if strings.TrimSpace(content) == "" {
		return "", nil
	}
	uri := FormatMemoryURI(scope, "MEMORY.md")
	body, _ := truncateLinesAndBytes(content, MaxMemoryIndexLines, MaxMemoryIndexBytes, func(n int) string {
		return fmt.Sprintf("\n\n[Truncated %s at limit (%d lines / 25 KiB). Use read(%q, offset=%d) to continue reading.]", uri, MaxMemoryIndexLines, uri, n)
	})
	return fmt.Sprintf("# %s (%s)\n%s", title, uri, strings.TrimRight(body, "\r\n")), nil
}

func (m *Module) resolveBoundDir(ctx context.Context, sessionID, projectID string) (string, error) {
	if err := ctx.Err(); err != nil || m.workspaceDir == nil || (sessionID == "" && projectID == "") {
		return "", err
	}
	ws, err := m.workspaceDir(ctx, sessionID, projectID)
	if err != nil {
		return "", fmt.Errorf("resolve workspace dir: %w", err)
	}
	if !ws.Bound || !ws.DirReady || strings.TrimSpace(ws.Dir) == "" {
		return "", nil
	}
	if !filepath.IsAbs(ws.Dir) {
		return "", fmt.Errorf("%w: workspace dir must be an absolute path", ErrInvalidConfig)
	}
	return filepath.Clean(ws.Dir), nil
}

// ModuleOption returns a core.Option registering m as a Layer 1 ContextHook and declaring CapabilityModule.
func ModuleOption(m *Module) core.Option {
	return func(cfg *core.Config) error {
		if m == nil {
			return fmt.Errorf("%w: knowledge module is nil", ErrInvalidConfig)
		}
		if err := core.WithContextHooks(m)(cfg); err != nil {
			return err
		}
		return core.WithCapability(core.CapabilityRegistration{Module: CapabilityModule})(cfg)
	}
}
