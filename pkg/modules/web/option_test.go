package web_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/modules/web"
)

func TestModuleOption_CapabilityDeclarationAndCloseLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Passing nil client fails cleanly with ErrInvalidConfig.
	if _, err := core.New(core.WithHome(t.TempDir()), web.ModuleOption(nil)); !errors.Is(err, web.ErrInvalidConfig) {
		t.Fatalf("core.New(web.ModuleOption(nil)) err = %v, want ErrInvalidConfig", err)
	}

	var fetchCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetchCount.Add(1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html><head><title>Lifecycle</title></head><body><p>Cached page</p></body></html>")
	}))
	t.Cleanup(srv.Close)

	client, err := web.NewClient(web.WithAllowPrivateNetworksForTesting())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	rt, err := core.New(
		core.WithHome(t.TempDir()),
		web.ModuleOption(client),
	)
	if err != nil {
		t.Fatalf("core.New(web.ModuleOption): %v", err)
	}

	caps := rt.Capabilities()
	if !slices.Contains(caps.Modules, web.CapabilityModule) {
		t.Fatalf("Runtime.Capabilities().Modules = %v, want %q", caps.Modules, web.CapabilityModule)
	}

	// Populate the extraction cache before closing the Runtime.
	if res1, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/item"}); err != nil || res1.CacheHit {
		t.Fatalf("initial ReadPage = (%+v, %v)", res1, err)
	}
	if res2, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/item"}); err != nil || !res2.CacheHit {
		t.Fatalf("cached ReadPage = (%+v, %v)", res2, err)
	}
	if fetchCount.Load() != 1 {
		t.Fatalf("fetchCount before Close = %d, want 1", fetchCount.Load())
	}

	// Runtime.Close must invoke the registered Client.Close hook, clearing the cache idempotently.
	if err := rt.Close(); err != nil {
		t.Fatalf("Runtime.Close: %v", err)
	}
	if err := client.Close(ctx); err != nil {
		t.Fatalf("idempotent client.Close: %v", err)
	}

	// After Close clears the cache, reading the same URL fetches fresh from the server.
	res3, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/item"})
	if err != nil || res3.CacheHit || fetchCount.Load() != 2 {
		t.Fatalf("post-Close ReadPage = (%+v, %v) fetchCount=%d, want fresh fetch (2)", res3, err, fetchCount.Load())
	}
}
