package knowledge

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/wax0629/eri/pkg/core"
)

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
	return &Module{homeDir: home, memory: mem, workspaceDir: cfg.WorkspaceDir, sessionProject: cfg.SessionProject, packSkills: slices.Clone(cfg.PackSkills), cache: make(map[string]sessionL1Snapshot), gen: make(map[string]uint64)}, nil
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
	if m == nil {
		return
	}
	if sid := strings.TrimSpace(sessionID); sid != "" {
		m.mu.Lock()
		m.gen[sid]++
		delete(m.cache, sid)
		m.mu.Unlock()
	}
}

// BuildContext assembles and session-locks Layer 1 segments (Skill L0 -> root AGENTS.md -> global MEMORY.md -> project MEMORY.md).
func (m *Module) BuildContext(ctx context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
	if m == nil {
		return core.ContextContribution{}, fmt.Errorf("%w: knowledge module is nil", ErrInvalidConfig)
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return core.ContextContribution{}, err
	}
	sid, pid := strings.TrimSpace(in.Session.ID), strings.TrimSpace(in.Session.ProjectID)
	if pid == "" && sid != "" && m.sessionProject != nil {
		resolvedPID, err := m.sessionProject(c, sid)
		if err != nil {
			return core.ContextContribution{}, fmt.Errorf("resolve session project: %w", err)
		}
		pid = strings.TrimSpace(resolvedPID)
	}
	boundDir, err := m.resolveBoundDir(c, sid, pid)
	if err != nil {
		return core.ContextContribution{}, err
	}

	var startGen uint64
	if sid != "" {
		m.mu.RLock()
		snap, ok := m.cache[sid]
		startGen = m.gen[sid]
		m.mu.RUnlock()
		if ok && snap.boundDir == boundDir && snap.projectID == pid {
			return core.ContextContribution{Layer1Segments: slices.Clone(snap.segments)}, nil
		}
	}
	var segments []string
	skills, err := scanFourSourceSkills(c, m.homeDir, boundDir, m.packSkills)
	if err != nil {
		return core.ContextContribution{}, err
	}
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
			return core.ContextContribution{}, mErr
		}
		if seg != "" {
			segments = append(segments, seg)
		}
	}
	if sid != "" {
		m.mu.Lock()
		if m.gen[sid] == startGen {
			m.gen[sid]++
			m.cache[sid] = sessionL1Snapshot{boundDir: boundDir, projectID: pid, segments: slices.Clone(segments)}
		}
		m.mu.Unlock()
	}
	return core.ContextContribution{Layer1Segments: segments}, nil
}

func (m *Module) loadMemoryIndexSegment(ctx context.Context, scope MemoryScope, projectID, title string) (string, error) {
	if m.memory == nil {
		return "", nil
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
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrNoProject) || errors.Is(err, ErrInvalidPath) || errors.Is(err, ErrInvalidInput) {
			return "", nil
		}
		return "", err
	}
	if strings.TrimSpace(content) == "" {
		return "", nil
	}
	uri := FormatMemoryURI(scope, "MEMORY.md")
	body, _ := truncateLinesAndBytes(content, MaxMemoryIndexLines, MaxMemoryIndexBytes, func(nextLine int) string {
		return fmt.Sprintf("\n\n[Truncated %s at limit (%d lines / 25 KiB). Use read(%q, offset=%d) to continue reading.]", uri, MaxMemoryIndexLines, uri, nextLine)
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
	absDir, err := filepath.Abs(strings.TrimSpace(ws.Dir))
	if err != nil {
		return "", fmt.Errorf("resolve workspace dir: %w", err)
	}
	return filepath.Clean(absDir), nil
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
