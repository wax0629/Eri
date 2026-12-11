package server_test

import (
	"encoding/json"
	"errors"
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
		if seq := rec.Header().Get(server.SnapshotSeqHeader); seq != "" {
			t.Fatalf("GET /healthz %s = %q, want empty", server.SnapshotSeqHeader, seq)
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
		if seq := rec.Header().Get(server.SnapshotSeqHeader); seq != "0" {
			t.Fatalf("GET /api/capabilities %s = %q, want \"0\"", server.SnapshotSeqHeader, seq)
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

	t.Run("api fallback returns JSON 404 with snapshot header", func(t *testing.T) {
		t.Parallel()
		for _, path := range []string{"/api", "/api/", "/api/does-not-exist", "/api/capabilities/extra"} {
			req := httptest.NewRequest(http.MethodGet, path, http.NoBody)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusNotFound {
				t.Fatalf("GET %s status = %d, want 404", path, rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
				t.Fatalf("GET %s Content-Type = %q, want JSON", path, ct)
			}
			if seq := rec.Header().Get(server.SnapshotSeqHeader); seq != "0" {
				t.Fatalf("GET %s %s = %q, want \"0\"", path, server.SnapshotSeqHeader, seq)
			}
			var env server.ErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("GET %s invalid JSON error envelope: %v", path, err)
			}
			if env.Error.Code != server.ErrCodeNotFound {
				t.Fatalf("GET %s error.code = %q, want %q", path, env.Error.Code, server.ErrCodeNotFound)
			}
		}
	})

	t.Run("api unsupported method returns JSON 405 with Allow and snapshot header", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodPost, "/api/capabilities", http.NoBody)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST /api/capabilities status = %d, want 405", rec.Code)
		}
		if allow := rec.Header().Get("Allow"); !strings.Contains(allow, http.MethodGet) {
			t.Fatalf("POST /api/capabilities Allow = %q, want GET", allow)
		}
		if seq := rec.Header().Get(server.SnapshotSeqHeader); seq != "0" {
			t.Fatalf("POST /api/capabilities %s = %q, want \"0\"", server.SnapshotSeqHeader, seq)
		}
		var env server.ErrorEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("POST /api/capabilities invalid JSON error envelope: %v", err)
		}
		if env.Error.Code != server.ErrCodeMethodNotAllowed {
			t.Fatalf("POST /api/capabilities error.code = %q, want %q", env.Error.Code, server.ErrCodeMethodNotAllowed)
		}
	})
}

func TestServerNewRejectsNilRuntime(t *testing.T) {
	t.Parallel()
	if _, err := server.New(nil); !errors.Is(err, core.ErrInvalidConfig) {
		t.Fatalf("server.New(nil) err = %v, want core.ErrInvalidConfig", err)
	}
}
