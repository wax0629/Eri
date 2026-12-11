package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/core/tool"
)

type sampleTool struct {
	name       string
	sideEffect tool.SideEffect
}

func (s sampleTool) Name() string                { return s.name }
func (s sampleTool) Description() string         { return s.name + " tool" }
func (s sampleTool) Schema() json.RawMessage     { return json.RawMessage(`{"type":"object"}`) }
func (s sampleTool) SideEffect() tool.SideEffect { return s.sideEffect }
func (s sampleTool) Execute(_ context.Context, call tool.Call) (tool.Result, error) {
	return tool.Result{Output: call.ToolName}, nil
}

func newTestRuntime(t *testing.T, opts ...core.Option) *core.Runtime {
	t.Helper()
	allOpts := append([]core.Option{core.WithHome(t.TempDir())}, opts...)
	rt, err := core.New(allOpts...)
	if err != nil {
		t.Fatalf("core.New() unexpected error: %v", err)
	}
	t.Cleanup(func() {
		if err := rt.Close(); err != nil {
			t.Errorf("rt.Close() unexpected error: %v", err)
		}
	})
	return rt
}

func TestResolveHomePrecedence(t *testing.T) {
	tempEnv := filepath.Join(t.TempDir(), "env-home")
	tempExplicit := filepath.Join(t.TempDir(), "explicit-home")

	t.Setenv(core.EnvHome, tempEnv)

	gotExplicit, err := core.ResolveHome(tempExplicit)
	if err != nil || gotExplicit != filepath.Clean(tempExplicit) {
		t.Fatalf("ResolveHome(explicit) = (%q, %v), want %q", gotExplicit, err, filepath.Clean(tempExplicit))
	}
	gotEnv, err := core.ResolveHome("")
	if err != nil || gotEnv != filepath.Clean(tempEnv) {
		t.Fatalf("ResolveHome(env) = (%q, %v), want %q", gotEnv, err, filepath.Clean(tempEnv))
	}

	t.Setenv(core.EnvHome, "")
	gotDefault, err := core.ResolveHome("")
	if err != nil || filepath.Base(gotDefault) != core.DefaultHomeDirName {
		t.Fatalf("ResolveHome(default) = (%q, %v), want base %q", gotDefault, err, core.DefaultHomeDirName)
	}
}

func TestNewRuntimeDefaultAssemblyAndAccessors(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), "eri-home")
	readTool := sampleTool{name: "read", sideEffect: tool.SideEffectReadOnly}
	writeTool := sampleTool{name: "write", sideEffect: tool.SideEffectMutating}

	rt, err := core.New(
		nil,
		core.WithHome(home),
		core.WithDefaultModel("  anthropic/claude-sonnet-4-5  "),
		core.WithSystemPrompt("You are Eri."),
		core.WithMaxSteps(48),
		core.WithTools(writeTool, readTool),
		core.WithToolFilterOptions(nil, tool.WithDenyTools("write")),
		core.WithPolicyHooks(nil, tool.NewProfilePolicyHook()),
		core.WithEventBusOptions(nil, core.WithRingCapacity(32)),
		core.WithStreamClientConfig(model.StreamClientConfig{IdleTimeout: 15 * time.Second}),
		core.WithRetryOptions(nil, model.WithMaxRetries(2)),
		core.WithLoopHooks(nil),
		core.WithContextHooks(nil),
	)
	if err != nil {
		t.Fatalf("core.New() unexpected error: %v", err)
	}
	t.Cleanup(func() {
		if err := rt.Close(); err != nil {
			t.Errorf("rt.Close() error: %v", err)
		}
	})

	if rt.HomeDir() != filepath.Clean(home) {
		t.Fatalf("HomeDir() = %q, want %q", rt.HomeDir(), filepath.Clean(home))
	}
	if rt.DefaultModel() != "anthropic/claude-sonnet-4-5" || rt.SystemPrompt() != "You are Eri." || rt.MaxSteps() != 48 {
		t.Fatalf("runtime settings = (%q, %q, %d)", rt.DefaultModel(), rt.SystemPrompt(), rt.MaxSteps())
	}

	info, err := os.Stat(home)
	if err != nil || !info.IsDir() {
		t.Fatalf("stat home dir %q = (%v, %v), want dir", home, info, err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("home dir perm = %04o, want 0700", info.Mode().Perm())
	}
	for _, name := range []string{"state.db", "models.json", "auth.json"} {
		if _, err := os.Stat(filepath.Join(home, name)); err != nil {
			t.Fatalf("expected %s to be initialized in home dir: %v", name, err)
		}
	}

	ctx := context.Background()
	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "Bootstrap"})
	if err != nil || sess.ID == "" {
		t.Fatalf("Store().CreateSession() = (%+v, %v)", sess, err)
	}
	if err := rt.Models().UpsertProvider("anthropic", model.ProviderConfig{
		WireAPI: model.WireAPIAnthropicMessages,
		Models:  []model.ModelConfig{{ID: "claude-sonnet-4-5"}},
	}); err != nil {
		t.Fatalf("Models().UpsertProvider() error: %v", err)
	}
	if spec, err := rt.Models().Resolve(rt.DefaultModel()); err != nil || spec.Model != "claude-sonnet-4-5" {
		t.Fatalf("Models().Resolve(DefaultModel) = (%+v, %v)", spec, err)
	}
	if err := rt.Auth().SetCredential("anthropic", model.AuthCredential{
		Type: model.AuthTypeAPIKey,
		Key:  "sk-ant-test-1234567890",
	}); err != nil {
		t.Fatalf("Auth().SetCredential() error: %v", err)
	}
	if view, ok := rt.Auth().View("anthropic"); !ok || !view.Configured {
		t.Fatalf("Auth().View(anthropic) = (%+v, %v), want configured", view, ok)
	}
	if gotNames := rt.Tools().Names(); !reflect.DeepEqual(gotNames, []string{"read", "write"}) {
		t.Fatalf("Tools().Names() = %v, want [read write]", gotNames)
	}
	writeDef, _ := rt.Tools().Definition("write")
	dec, err := rt.Policies().Evaluate(ctx, tool.PolicyRequest{
		Call:       tool.Call{ToolName: "write"},
		Definition: writeDef,
		Profile:    tool.ToolProfileReadOnly,
	})
	if err != nil || !dec.IsDenied() {
		t.Fatalf("Policies().Evaluate(write under readonly) = (%+v, %v), want deny", dec, err)
	}
	if ev, err := rt.Events().Publish(core.Event{Type: core.EventSessionUpdated, SessionID: sess.ID}); err != nil || ev.Seq != 1 {
		t.Fatalf("Events().Publish() = (%+v, %v), want seq=1", ev, err)
	}

	defaultRT := newTestRuntime(t)
	if defaultRT.MaxSteps() != core.DefaultMaxSteps {
		t.Fatalf("default MaxSteps() = %d, want %d", defaultRT.MaxSteps(), core.DefaultMaxSteps)
	}
}

func TestNewRuntimeStoreMigrationsManagedAndExternal(t *testing.T) {
	t.Parallel()

	const createTableSQL = `CREATE TABLE ext_notes (id TEXT PRIMARY KEY, body TEXT NOT NULL)`
	ctx := context.Background()

	assertExtTableWorks := func(t *testing.T, st *store.Store, id, body string) {
		t.Helper()
		if _, err := st.DB().ExecContext(ctx, `INSERT INTO ext_notes (id, body) VALUES (?, ?)`, id, body); err != nil {
			t.Fatalf("insert into migrated table failed: %v", err)
		}
		var got string
		if err := st.DB().QueryRowContext(ctx, `SELECT body FROM ext_notes WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatalf("select from migrated table failed: %v", err)
		}
		if got != body {
			t.Fatalf("migrated table body = %q, want %q", got, body)
		}
	}

	t.Run("managed store applies WithStoreMigration and clones sql slice", func(t *testing.T) {
		t.Parallel()
		sqls := []string{createTableSQL}
		opt := core.WithStoreMigration("ext_notes", sqls)
		sqls[0] = "INVALID SQL"

		rt := newTestRuntime(t, opt)
		assertExtTableWorks(t, rt.Store(), "n1", "managed")
	})

	t.Run("external WithStore applies WithStoreMigration and remains open after Close", func(t *testing.T) {
		t.Parallel()
		extStore, err := store.Open(filepath.Join(t.TempDir(), "external.db"))
		if err != nil {
			t.Fatalf("store.Open() error: %v", err)
		}
		t.Cleanup(func() { _ = extStore.Close() })

		rt, err := core.New(
			core.WithHome(t.TempDir()),
			core.WithStore(extStore),
			core.WithStoreMigration("ext_notes", []string{createTableSQL}),
		)
		if err != nil {
			t.Fatalf("core.New(WithStore + WithStoreMigration) error: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close() })

		assertExtTableWorks(t, rt.Store(), "n2", "external")
		if err := rt.Close(); err != nil {
			t.Fatalf("rt.Close() error: %v", err)
		}
		assertExtTableWorks(t, extStore, "n3", "still-open")
	})
}

func TestNewRuntimeValidationAndRollbackCleanup(t *testing.T) {
	t.Parallel()

	dup := sampleTool{name: "read", sideEffect: tool.SideEffectReadOnly}
	invalidCases := []struct {
		name    string
		opts    []core.Option
		wantErr error
	}{
		{name: "empty home", opts: []core.Option{core.WithHome("   ")}, wantErr: core.ErrInvalidHome},
		{name: "zero max steps", opts: []core.Option{core.WithMaxSteps(0)}, wantErr: core.ErrInvalidConfig},
		{name: "negative max steps", opts: []core.Option{core.WithMaxSteps(-3)}, wantErr: core.ErrInvalidConfig},
		{name: "nil store", opts: []core.Option{core.WithStore(nil)}, wantErr: core.ErrInvalidConfig},
		{name: "nil model registry", opts: []core.Option{core.WithModelRegistry(nil)}, wantErr: core.ErrInvalidConfig},
		{name: "nil auth store", opts: []core.Option{core.WithAuthStore(nil)}, wantErr: core.ErrInvalidConfig},
		{name: "nil event bus", opts: []core.Option{core.WithEventBus(nil)}, wantErr: core.ErrInvalidConfig},
		{name: "empty migration namespace", opts: []core.Option{core.WithStoreMigration("", []string{"SELECT 1"})}, wantErr: core.ErrInvalidConfig},
		{name: "untrimmed migration namespace", opts: []core.Option{core.WithStoreMigration(" ext ", []string{"SELECT 1"})}, wantErr: core.ErrInvalidConfig},
		{name: "empty capability", opts: []core.Option{core.WithCapability(core.CapabilityRegistration{})}, wantErr: core.ErrInvalidConfig},
		{name: "untrimmed capability module", opts: []core.Option{core.WithCapability(core.CapabilityRegistration{Module: " coding "})}, wantErr: core.ErrInvalidConfig},
		{name: "untrimmed capability pack", opts: []core.Option{core.WithCapability(core.CapabilityRegistration{Pack: " pack "})}, wantErr: core.ErrInvalidConfig},
		{name: "nil tool", opts: []core.Option{core.WithTools(nil)}, wantErr: tool.ErrInvalidTool},
		{name: "duplicate tools across options", opts: []core.Option{core.WithTools(dup), core.WithTools(dup)}, wantErr: tool.ErrDuplicateTool},
		{name: "empty provider override key", opts: []core.Option{core.WithProvider("", model.NewReplayProvider(nil))}, wantErr: core.ErrInvalidProviderRouterConfig},
		{name: "slash provider override key", opts: []core.Option{core.WithProvider("a/b", model.NewReplayProvider(nil))}, wantErr: core.ErrInvalidProviderRouterConfig},
		{name: "nil provider override", opts: []core.Option{core.WithProvider("openai", nil)}, wantErr: core.ErrInvalidProviderRouterConfig},
		{name: "invalid model spec key", opts: []core.Option{core.WithModelSpec("bad/", model.ModelSpec{})}, wantErr: core.ErrInvalidProviderRouterConfig},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := filepath.Join(t.TempDir(), "fail-home")
			_, err := core.New(append([]core.Option{core.WithHome(home)}, tc.opts...)...)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("core.New(%s) err = %v, want %v", tc.name, err, tc.wantErr)
			}
			// Validation failures must not create or leave locked files on disk.
			if _, statErr := os.Stat(home); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("failed validation unexpectedly created %q (err=%v)", home, statErr)
			}
		})
	}

	t.Run("corrupt models.json and auth.json roll back owned store cleanly", func(t *testing.T) {
		t.Parallel()
		for _, fileName := range []string{"models.json", "auth.json"} {
			home := filepath.Join(t.TempDir(), "corrupt-"+fileName)
			if err := os.MkdirAll(home, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, fileName), []byte("{corrupt"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := core.New(core.WithHome(home)); err == nil {
				t.Fatalf("core.New(corrupt %s) unexpectedly succeeded", fileName)
			}
			// Explicit os.RemoveAll proves SQLite handles were closed on rollback (strict on Windows).
			if err := os.RemoveAll(home); err != nil {
				t.Fatalf("os.RemoveAll(%q) after corrupt %s failed (handle leak): %v", home, fileName, err)
			}
		}
	})

	t.Run("failed init preserves external store and bus and rejects reserved core migration", func(t *testing.T) {
		t.Parallel()
		extStore, err := store.Open(filepath.Join(t.TempDir(), "ext.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = extStore.Close() })
		extBus := core.NewEventBus()
		t.Cleanup(func() { _ = extBus.Close() })

		// Duplicate tool fails before applying migrations or touching external store/bus.
		_, err = core.New(
			core.WithHome(t.TempDir()),
			core.WithStore(extStore),
			core.WithEventBus(extBus),
			core.WithStoreMigration("ext_should_not_run", []string{`CREATE TABLE ext_should_not_run (id TEXT)`}),
			core.WithTools(dup, dup),
		)
		if !errors.Is(err, tool.ErrDuplicateTool) {
			t.Fatalf("err = %v, want %v", err, tool.ErrDuplicateTool)
		}
		var tblCount int
		if err := extStore.DB().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='ext_should_not_run'`).Scan(&tblCount); err != nil || tblCount != 0 {
			t.Fatalf("migration ran despite invalid tool registration: count=%d err=%v", tblCount, err)
		}
		if _, err := extBus.Publish(core.Event{Type: core.EventSessionUpdated, SessionID: "s1"}); err != nil {
			t.Fatalf("external event bus closed on failed core.New: %v", err)
		}

		// Reserved core namespace fails cleanly on both managed and external stores.
		if _, err := core.New(core.WithHome(t.TempDir()), core.WithStoreMigration("core", []string{"SELECT 1"})); !errors.Is(err, store.ErrMigrationConflict) {
			t.Fatalf("managed reserved migration err = %v, want %v", err, store.ErrMigrationConflict)
		}
		if _, err := core.New(core.WithHome(t.TempDir()), core.WithStore(extStore), core.WithStoreMigration("core", []string{"SELECT 1"})); !errors.Is(err, store.ErrMigrationConflict) {
			t.Fatalf("external reserved migration err = %v, want %v", err, store.ErrMigrationConflict)
		}
	})
}

func TestRuntimeShutdownEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("waiter respects canceled ctx during active shutdown and returns nil after completion", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{})
		release := make(chan struct{})

		rt, err := core.New(
			core.WithHome(t.TempDir()),
			core.WithCapability(core.CapabilityRegistration{
				Module: "slow",
				Close: func(context.Context) error {
					close(started)
					<-release
					return nil
				},
			}),
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })

		firstDone := make(chan error, 1)
		go func() { firstDone <- rt.Shutdown(context.Background()) }()
		<-started

		waitCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := rt.Shutdown(waitCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("concurrent Shutdown(canceled) = %v, want %v", err, context.Canceled)
		}

		close(release)
		if err := <-firstDone; err != nil {
			t.Fatalf("primary Shutdown() error = %v", err)
		}
		// After completion, even an already-canceled context deterministically returns nil.
		if err := rt.Shutdown(waitCtx); err != nil {
			t.Fatalf("post-shutdown Shutdown(canceled) = %v, want nil", err)
		}
	})

	t.Run("first Shutdown respects deadline when closer blocks and completes cleanup after unblock", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{})
		release := make(chan struct{})

		rt, err := core.New(
			core.WithHome(t.TempDir()),
			core.WithCapability(core.CapabilityRegistration{
				Module: "blocking",
				Close: func(context.Context) error {
					close(started)
					<-release
					return nil
				},
			}),
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
			_ = rt.Close()
		})

		shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		if err := rt.Shutdown(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first Shutdown(shortCtx) = %v, want %v", err, context.DeadlineExceeded)
		}
		<-started

		// Owned resources must stay open until the blocking closer exits.
		if _, err := rt.Events().Publish(core.Event{Type: core.EventSessionUpdated, SessionID: "still-open"}); err != nil {
			t.Fatalf("owned EventBus closed before closer finished: %v", err)
		}
		if _, err := rt.Store().CreateSession(context.Background(), store.Session{Title: "StillOpen"}); err != nil {
			t.Fatalf("owned Store closed before closer finished: %v", err)
		}

		close(release)
		if err := rt.Shutdown(context.Background()); err != nil {
			t.Fatalf("follow-up Shutdown() = %v, want nil", err)
		}
		if _, err := rt.Events().Publish(core.Event{Type: core.EventSessionUpdated, SessionID: "closed"}); !errors.Is(err, core.ErrEventBusClosed) {
			t.Fatalf("owned EventBus not closed after unblock: %v", err)
		}
		if _, err := rt.Store().CreateSession(context.Background(), store.Session{Title: "Closed"}); !errors.Is(err, store.ErrClosed) {
			t.Fatalf("owned Store not closed after unblock: %v", err)
		}
	})

	t.Run("panicking capability closer is recovered into error and closes remaining resources", func(t *testing.T) {
		t.Parallel()
		home := filepath.Join(t.TempDir(), "panic-close-home")
		var secondCloserRan atomic.Bool
		rt, err := core.New(
			core.WithHome(home),
			core.WithCapability(core.CapabilityRegistration{
				Module: "panicky",
				Close:  func(context.Context) error { panic("closer panic") },
			}),
			core.WithCapability(core.CapabilityRegistration{
				Module: "survivor",
				Close: func(context.Context) error {
					secondCloserRan.Store(true)
					return nil
				},
			}),
		)
		if err != nil {
			t.Fatal(err)
		}

		err = rt.Close()
		if err == nil || !strings.Contains(err.Error(), "closer panic") {
			t.Fatalf("rt.Close() err = %v, want recovered panic error", err)
		}
		if !secondCloserRan.Load() {
			t.Fatal("subsequent capability closer did not run after earlier closer panic")
		}
		if _, err := rt.Events().Publish(core.Event{Type: core.EventSessionUpdated, SessionID: "s1"}); !errors.Is(err, core.ErrEventBusClosed) {
			t.Fatalf("EventBus not closed after closer panic: %v", err)
		}
		if err := os.RemoveAll(home); err != nil {
			t.Fatalf("os.RemoveAll(%q) after closer panic failed (SQLite handle leaked): %v", home, err)
		}
	})

	t.Run("nil and zero-value Runtime receivers are safe", func(t *testing.T) {
		t.Parallel()
		var nilRT *core.Runtime
		if nilRT.HomeDir() != "" || nilRT.Store() != nil || nilRT.Tools() != nil ||
			nilRT.Policies() != nil || nilRT.Events() != nil || nilRT.Models() != nil ||
			nilRT.Auth() != nil || nilRT.DefaultModel() != "" || nilRT.SystemPrompt() != "" ||
			nilRT.MaxSteps() != 0 {
			t.Fatal("expected zero values from nil *Runtime accessors")
		}
		if caps := nilRT.Capabilities(); caps.Modules == nil || caps.Packs == nil || len(caps.Modules) != 0 || len(caps.Packs) != 0 {
			t.Fatalf("nil Capabilities() = %#v, want non-nil empty slices", caps)
		}
		if err := nilRT.Close(); err != nil {
			t.Fatalf("(*Runtime)(nil).Close() = %v", err)
		}
		if err := nilRT.Shutdown(context.Background()); err != nil {
			t.Fatalf("(*Runtime)(nil).Shutdown() = %v", err)
		}
		if _, _, err := nilRT.ResolveProvider(""); !errors.Is(err, core.ErrInvalidProviderRouterConfig) {
			t.Fatalf("(*Runtime)(nil).ResolveProvider() = %v, want ErrInvalidProviderRouterConfig", err)
		}

		var zeroRT core.Runtime
		if _, err := zeroRT.ForkSession(context.Background(), core.ForkRequest{SourceSessionID: "s1", UpToSeq: 1}); !errors.Is(err, core.ErrRuntimeClosed) {
			t.Fatalf("zero Runtime.ForkSession() = %v, want %v", err, core.ErrRuntimeClosed)
		}
		if _, _, err := zeroRT.ResolveProvider(""); !errors.Is(err, core.ErrInvalidProviderRouterConfig) {
			t.Fatalf("zero Runtime.ResolveProvider() = %v, want ErrInvalidProviderRouterConfig", err)
		}
		if err := zeroRT.Close(); err != nil {
			t.Fatalf("zero Runtime.Close() = %v", err)
		}
		if err := zeroRT.Shutdown(context.Background()); err != nil {
			t.Fatalf("zero Runtime.Shutdown() = %v", err)
		}
	})

	t.Run("with_model_spec_is_registry_fallback_not_override", func(t *testing.T) {
		t.Parallel()

		home := t.TempDir()
		regPath := filepath.Join(home, "models.json")
		reg, err := model.OpenModelRegistry(regPath)
		if err != nil {
			t.Fatalf("OpenModelRegistry: %v", err)
		}
		if err := reg.UpsertProvider("p", model.ProviderConfig{
			WireAPI: model.WireAPIOpenAICompletions,
			BaseURL: "https://example.invalid/v1",
			Models: []model.ModelConfig{{
				ID:            "m",
				ContextWindow: 128000,
				Pricing:       testkit.Pricing(model.PricingSourceConfigured, 1.5, 0.15, 1.8, 6.0),
			}},
		}); err != nil {
			t.Fatalf("UpsertProvider: %v", err)
		}

		fallbackSame := model.ModelSpec{
			Provider:      "p",
			WireAPI:       model.WireAPIOpenAICompletions,
			Model:         "m",
			ContextWindow: 4096,
			Pricing:       testkit.Pricing(model.PricingSourceConfigured, 99.0, 9.9, 120.0, 199.0),
		}
		fallbackOnly := model.ModelSpec{
			Provider:      "p",
			WireAPI:       model.WireAPIOpenAICompletions,
			Model:         "extra",
			ContextWindow: 64000,
		}
		prov := model.NewReplayProvider(nil)
		rt, err := core.New(
			core.WithHome(home),
			core.WithModelRegistry(reg),
			core.WithProvider("p", prov),
			core.WithModelSpec("p/m", fallbackSame),
			core.WithModelSpec("p/extra", fallbackOnly),
		)
		if err != nil {
			t.Fatalf("core.New: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close() })

		// Registry entry wins over WithModelSpec when both define "p/m".
		gotReg, _, err := rt.ResolveProvider("p/m")
		if err != nil {
			t.Fatalf("ResolveProvider(p/m): %v", err)
		}
		if gotReg.ContextWindow != 128000 || gotReg.Pricing == nil || gotReg.Pricing.InputUncachedPer1M == nil || *gotReg.Pricing.InputUncachedPer1M != 1.5 {
			t.Fatalf("ResolveProvider(p/m) = %+v, want registry spec (ctx=128000, input=1.5)", gotReg)
		}

		// WithModelSpec supplies fallback metadata when registry does not contain the model.
		gotFallback, _, err := rt.ResolveProvider("p/extra")
		if err != nil {
			t.Fatalf("ResolveProvider(p/extra): %v", err)
		}
		if gotFallback.ContextWindow != 64000 || gotFallback.Model != "extra" {
			t.Fatalf("ResolveProvider(p/extra) = %+v, want fallback spec (ctx=64000)", gotFallback)
		}
	})
}
