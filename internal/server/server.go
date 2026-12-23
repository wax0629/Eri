// Package server wires Eri's HTTP/SSE routes, built-in Pack registry,
// capability declarations, and embedded web assets.
package server

import (
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"sync"

	"github.com/wax0629/eri/internal/webui"
	"github.com/wax0629/eri/pkg/core"
	ctxmod "github.com/wax0629/eri/pkg/modules/context"
	"github.com/wax0629/eri/pkg/modules/knowledge"
	"github.com/wax0629/eri/pkg/modules/telemetry"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

// Capabilities describes the active runtime modules and packs exposed via GET /api/capabilities.
type Capabilities struct {
	Version    string   `json:"version"`
	WebUIEmbed bool     `json:"webui_embedded"`
	Modules    []string `json:"modules"`
	Packs      []string `json:"packs"`
}

// Option configures optional Server dependencies such as native runtime modules.
type Option func(*Server) error

// WithWorkspace injects a *workspace.Manager to mount local directory binding
// and read-only file browsing endpoints under /api/*.
func WithWorkspace(mgr *workspace.Manager) Option {
	return func(s *Server) error {
		if mgr == nil {
			return fmt.Errorf("%w: workspace manager is nil", core.ErrInvalidConfig)
		}
		s.workspace = mgr
		return nil
	}
}

// WithProcesses injects a *workspace.ProcessManager to mount background task inspection
// and control endpoints under /api/* and reap session process groups on session archive.
func WithProcesses(pm *workspace.ProcessManager) Option {
	return func(s *Server) error {
		if pm == nil {
			return fmt.Errorf("%w: process manager is nil", core.ErrInvalidConfig)
		}
		s.processes = pm
		return nil
	}
}

// WithGit injects a *workspace.GitService to mount read-only Git status/diff
// and session-managed Git worktree endpoints under /api/*.
func WithGit(gs *workspace.GitService) Option {
	return func(s *Server) error {
		if gs == nil {
			return fmt.Errorf("%w: git service is nil", core.ErrInvalidConfig)
		}
		s.git = gs
		return nil
	}
}

// WithContext injects a *context.Engine to mount manual /compact and /handoff endpoints under /api/*.
func WithContext(eng *ctxmod.Engine) Option {
	return func(s *Server) error {
		if eng == nil {
			return fmt.Errorf("%w: context engine is nil", core.ErrInvalidConfig)
		}
		s.context = eng
		return nil
	}
}

// WithTelemetry injects a *telemetry.Recorder to mount telemetry settings endpoints under /api/*.
func WithTelemetry(rec *telemetry.Recorder) Option {
	return func(s *Server) error {
		if rec == nil {
			return fmt.Errorf("%w: telemetry recorder is nil", core.ErrInvalidConfig)
		}
		s.telemetry = rec
		return nil
	}
}

// WithKnowledge injects a *knowledge.Module to mount white-box memory and Skill endpoints under /api/*.
func WithKnowledge(mod *knowledge.Module) Option {
	return func(s *Server) error {
		if mod == nil {
			return fmt.Errorf("%w: knowledge module is nil", core.ErrInvalidConfig)
		}
		s.knowledge = mod
		return nil
	}
}

// Server wraps the assembled HTTP handler for an Eri Runtime.
type Server struct {
	runtime      *core.Runtime
	workspace    *workspace.Manager
	processes    *workspace.ProcessManager
	git          *workspace.GitService
	context      *ctxmod.Engine
	telemetry    *telemetry.Recorder
	knowledge    *knowledge.Module
	webFS        fs.FS
	webUIEmbed   bool
	capabilities Capabilities

	closeOnce sync.Once
	closedCh  chan struct{}

	maintMu       sync.Mutex
	maintSessions map[string]*sessionMaintState
}

// New constructs the HTTP server around a core Runtime and optional module options.
func New(rt *core.Runtime, opts ...Option) (*Server, error) {
	if rt == nil {
		return nil, fmt.Errorf("%w: runtime is nil", core.ErrInvalidConfig)
	}
	webFS, embedded := webui.DistFS()
	caps := rt.Capabilities()
	modules := caps.Modules
	if len(modules) == 0 {
		modules = []string{"core"}
	}
	packs := caps.Packs
	if packs == nil {
		packs = []string{}
	}
	srv := &Server{
		runtime:    rt,
		webFS:      webFS,
		webUIEmbed: embedded,
		capabilities: Capabilities{
			Version:    "0.0.0-dev",
			WebUIEmbed: embedded,
			Modules:    modules,
			Packs:      packs,
		},
		closedCh: make(chan struct{}),
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(srv); err != nil {
			return nil, err
		}
	}
	return srv, nil
}

// Close signals active long-lived HTTP streams (such as SSE connections) to exit
// promptly so http.Server.Shutdown can drain without blocking until its timeout.
// Close is idempotent and safe for concurrent use.
func (s *Server) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		if s.closedCh != nil {
			close(s.closedCh)
		}
	})
}

func (s *Server) isClosed() bool {
	if s == nil || s.closedCh == nil {
		return false
	}
	select {
	case <-s.closedCh:
		return true
	default:
		return false
	}
}

// Handler builds the HTTP router for core endpoints and optional embedded UI.
func (s *Server) Handler() http.Handler {
	rootMux := http.NewServeMux()
	rootMux.HandleFunc("GET /healthz", s.handleHealthz)
	if s.webUIEmbed && s.webFS != nil {
		rootMux.Handle("GET /", http.FileServer(http.FS(s.webFS)))
	} else {
		rootMux.HandleFunc("GET /", s.handleDevFallback)
	}

	apiMux := http.NewServeMux()
	s.registerCoreRoutes(apiMux)
	apiHandler := s.withAPIEnvelope(apiMux)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isAPIPath(r.URL.Path) {
			apiHandler.ServeHTTP(w, r)
			return
		}
		rootMux.ServeHTTP(w, r)
	})
}

func isAPIPath(path string) bool {
	return path == "/api" || strings.HasPrefix(path, "/api/")
}

// registerCoreRoutes mounts core /api/* endpoints onto the API sub-mux.
// Downstream route modules attach their routes here to inherit X-Eri-Snapshot-Seq
// watermarking and uniform JSON 404/405 handling automatically.
func (s *Server) registerCoreRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/capabilities", s.handleCapabilities)
	s.registerSessionRoutes(mux)
	s.registerRunRoutes(mux)
	s.registerEventRoutes(mux)
	s.registerProjectRoutes(mux)
	s.registerModelAndAuthRoutes(mux)
	if s.workspace != nil {
		s.registerWorkspaceRoutes(mux)
	}
	if s.git != nil {
		s.registerGitRoutes(mux)
	}
	if s.processes != nil {
		s.registerTaskRoutes(mux)
	}
	if s.context != nil {
		s.registerContextRoutes(mux)
	}
	if s.telemetry != nil {
		s.registerTelemetryRoutes(mux)
	}
	if s.knowledge != nil {
		s.registerKnowledgeRoutes(mux)
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"home_dir": s.runtime.HomeDir(),
	})
}

func (s *Server) handleCapabilities(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.capabilities)
}

func (s *Server) handleDevFallback(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("Eri API server is running (dev build without -tags embedweb). Use Vite dev server or rebuild via `task build`.\n"))
}
