// Package server wires Eri's HTTP/SSE routes, built-in Pack registry,
// capability declarations, and embedded web assets.
package server

import (
	"encoding/json"
	"io/fs"
	"net/http"

	"github.com/wax0629/eri/internal/builtin"
	"github.com/wax0629/eri/internal/webui"
	"github.com/wax0629/eri/pkg/core"
)

// Capabilities describes the active runtime modules and packs exposed via GET /api/capabilities.
type Capabilities struct {
	Version    string   `json:"version"`
	WebUIEmbed bool     `json:"webui_embedded"`
	Modules    []string `json:"modules"`
	Packs      []string `json:"packs"`
}

// Server wraps the assembled HTTP handler for an Eri Runtime.
type Server struct {
	runtime      *core.Runtime
	webFS        fs.FS
	builtinFS    fs.FS
	webUIEmbed   bool
	capabilities Capabilities
}

// New constructs the HTTP server around a core Runtime.
func New(rt *core.Runtime) (*Server, error) {
	skillsFS, err := builtin.SkillsFS()
	if err != nil {
		return nil, err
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
	return &Server{
		runtime:    rt,
		webFS:      webFS,
		builtinFS:  skillsFS,
		webUIEmbed: embedded,
		capabilities: Capabilities{
			Version:    "0.0.0-dev",
			WebUIEmbed: embedded,
			Modules:    modules,
			Packs:      packs,
		},
	}, nil
}

// Handler builds the HTTP router for core endpoints and optional embedded UI.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /api/capabilities", s.handleCapabilities)

	if s.webUIEmbed && s.webFS != nil {
		mux.Handle("GET /", http.FileServer(http.FS(s.webFS)))
	} else {
		mux.HandleFunc("GET /", s.handleDevFallback)
	}
	return mux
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

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "internal encoding error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
