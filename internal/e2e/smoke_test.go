//go:build e2e

package e2e_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/wax0629/eri/internal/server"
	"github.com/wax0629/eri/pkg/core"
)

func TestSmokeServerRoundTrip(t *testing.T) {
	t.Parallel()

	rt, err := core.New(core.WithHome(t.TempDir()))
	if err != nil {
		t.Fatalf("core.New() unexpected error: %v", err)
	}
	t.Cleanup(func() {
		if err := rt.Close(); err != nil {
			t.Errorf("rt.Close() error: %v", err)
		}
	})
	srv, err := server.New(rt)
	if err != nil {
		t.Fatalf("server.New() unexpected error: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := ts.Client().Get(ts.URL + "/api/capabilities")
	if err != nil {
		t.Fatalf("GET /api/capabilities failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	var caps server.Capabilities
	if err := json.NewDecoder(resp.Body).Decode(&caps); err != nil {
		t.Fatalf("decode capabilities failed: %v", err)
	}
	if len(caps.Modules) == 0 || caps.Modules[0] != "core" {
		t.Fatalf("modules = %v, want [core]", caps.Modules)
	}
}
