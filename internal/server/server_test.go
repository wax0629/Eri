package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/wax0629/eri/internal/server"
	"github.com/wax0629/eri/pkg/core"
)

func TestServerEndpoints(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	rt, err := core.New(core.WithHome(home))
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
	handler := srv.Handler()

	t.Run("healthz", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodGet, "/healthz", http.NoBody)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET /healthz status = %d, want %d", rec.Code, http.StatusOK)
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("GET /healthz invalid json: %v", err)
		}
		if body["status"] != "ok" || body["home_dir"] != home {
			t.Fatalf("GET /healthz body = %v, want status=ok home_dir=%s", body, home)
		}
	})

	t.Run("capabilities", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodGet, "/api/capabilities", http.NoBody)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/capabilities status = %d, want %d", rec.Code, http.StatusOK)
		}
		var caps server.Capabilities
		if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil {
			t.Fatalf("GET /api/capabilities invalid json: %v", err)
		}
		if !reflect.DeepEqual(caps.Modules, []string{"core"}) || caps.Packs == nil || len(caps.Packs) != 0 {
			t.Fatalf("capabilities = %+v, want modules=[core] packs=[]", caps)
		}
	})

	t.Run("capabilities reflects registered runtime modules and packs", func(t *testing.T) {
		t.Parallel()
		extRT, err := core.New(
			core.WithHome(t.TempDir()),
			core.WithCapability(core.CapabilityRegistration{Module: "coding", Pack: "coding-pack"}),
		)
		if err != nil {
			t.Fatalf("core.New() unexpected error: %v", err)
		}
		t.Cleanup(func() {
			if err := extRT.Close(); err != nil {
				t.Errorf("extRT.Close() error: %v", err)
			}
		})
		extSrv, err := server.New(extRT)
		if err != nil {
			t.Fatalf("server.New() unexpected error: %v", err)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/capabilities", http.NoBody)
		rec := httptest.NewRecorder()
		extSrv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/capabilities status = %d, want %d", rec.Code, http.StatusOK)
		}
		var caps server.Capabilities
		if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil {
			t.Fatalf("GET /api/capabilities invalid json: %v", err)
		}
		if !reflect.DeepEqual(caps.Modules, []string{"coding", "core"}) || !reflect.DeepEqual(caps.Packs, []string{"coding-pack"}) {
			t.Fatalf("capabilities = %+v, want modules=[coding core] packs=[coding-pack]", caps)
		}
	})

	t.Run("dev fallback", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET / status = %d, want %d", rec.Code, http.StatusOK)
		}
		if !strings.Contains(rec.Body.String(), "embedweb") {
			t.Fatalf("GET / body = %q, want mention of embedweb", rec.Body.String())
		}
	})
}
