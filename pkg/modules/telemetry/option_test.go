package telemetry_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/telemetry"
)

func openTestStore(t *testing.T, opts ...store.Option) *store.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(dbPath, opts...)
	if err != nil {
		t.Fatalf("store.Open(%s): %v", dbPath, err)
	}
	t.Cleanup(func() {
		_ = st.Close()
	})
	return st
}

func TestMigrationsAndImmutabilityTriggers(t *testing.T) {
	// Verify store.WithMigration applies telemetry schema during store.Open.
	st := openTestStore(t, store.WithMigration(telemetry.MigrationNamespace, telemetry.Migrations()))

	// RegisterMigrations is idempotent and rejects nil store.
	if err := telemetry.RegisterMigrations(nil); !errors.Is(err, telemetry.ErrInvalidConfig) {
		t.Fatalf("RegisterMigrations(nil) err = %v, want ErrInvalidConfig", err)
	}
	if err := telemetry.RegisterMigrations(st); err != nil {
		t.Fatalf("idempotent RegisterMigrations: %v", err)
	}

	// Verify schema_migrations recorded namespace "telemetry".
	var count int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE namespace = ?`, telemetry.MigrationNamespace).Scan(&count); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if count != len(telemetry.Migrations()) {
		t.Fatalf("applied telemetry migrations = %d, want %d", count, len(telemetry.Migrations()))
	}

	// Record one wire call and verify SQLite BEFORE UPDATE triggers enforce immutability.
	rec, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	res, err := rec.RecordWireCall(context.Background(), telemetry.WireCallInput{
		SessionID: "ses_immut",
		Model:     "claude-sonnet-4-5",
		Body:      []byte(`{"model":"claude-sonnet-4-5","system":"immutable prompt","messages":[{"role":"user","content":"hi"}]}`),
	})
	if err != nil {
		t.Fatalf("RecordWireCall: %v", err)
	}

	manifest, err := rec.GetContextManifest(context.Background(), res.CallID)
	if err != nil {
		t.Fatalf("GetContextManifest: %v", err)
	}
	if len(manifest.Blocks) == 0 {
		t.Fatalf("expected non-empty manifest blocks")
	}

	// Attempt direct UPDATEs on each immutable table; all must abort via trigger.
	if _, err := st.DB().Exec(`UPDATE telemetry_wire_calls SET model = 'tampered' WHERE id = ?`, res.CallID); err == nil {
		t.Fatalf("expected UPDATE on telemetry_wire_calls to be rejected by immutability trigger")
	}
	if _, err := st.DB().Exec(`UPDATE telemetry_manifest_blocks SET label = 'tampered' WHERE call_id = ?`, res.CallID); err == nil {
		t.Fatalf("expected UPDATE on telemetry_manifest_blocks to be rejected by immutability trigger")
	}
	if _, err := st.DB().Exec(`UPDATE telemetry_content_chunks SET body = X'00' WHERE sha256 = ?`, manifest.Blocks[0].ContentHash); err == nil {
		t.Fatalf("expected UPDATE on telemetry_content_chunks to be rejected by immutability trigger")
	}
}

func TestNewRecorder_Validation(t *testing.T) {
	if _, err := telemetry.NewRecorder(nil); !errors.Is(err, telemetry.ErrInvalidConfig) {
		t.Fatalf("NewRecorder(nil) err = %v, want ErrInvalidConfig", err)
	}
	st := openTestStore(t)
	if _, err := telemetry.NewRecorder(st, telemetry.WithClock(nil)); !errors.Is(err, telemetry.ErrInvalidConfig) {
		t.Fatalf("NewRecorder(WithClock(nil)) err = %v, want ErrInvalidConfig", err)
	}
	if _, err := telemetry.NewRecorder(st, telemetry.WithTokenEstimator(nil)); !errors.Is(err, telemetry.ErrInvalidConfig) {
		t.Fatalf("NewRecorder(WithTokenEstimator(nil)) err = %v, want ErrInvalidConfig", err)
	}
}

func TestModuleOption_CapabilityLifecycleAndReadOnlyStore(t *testing.T) {
	// Nil recorder rejected.
	if _, err := core.New(core.WithHome(t.TempDir()), telemetry.ModuleOption(nil)); !errors.Is(err, telemetry.ErrInvalidConfig) {
		t.Fatalf("core.New(ModuleOption(nil)) err = %v, want ErrInvalidConfig", err)
	}

	// Writable store: registers migrations, capability, and close hook.
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	rec, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	rt, err := core.New(
		core.WithHome(t.TempDir()),
		core.WithStore(st),
		telemetry.ModuleOption(rec),
	)
	if err != nil {
		t.Fatalf("core.New(telemetry.ModuleOption): %v", err)
	}

	caps := rt.Capabilities()
	if !slices.Contains(caps.Modules, telemetry.CapabilityModule) {
		t.Fatalf("Capabilities.Modules = %v, want %q", caps.Modules, telemetry.CapabilityModule)
	}

	res, err := rec.RecordWireCall(context.Background(), telemetry.WireCallInput{
		SessionID: "ses_ro_check",
		Model:     "gpt-4o",
		Body:      []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`),
	})
	if err != nil {
		t.Fatalf("RecordWireCall: %v", err)
	}

	// Closing Runtime invokes Recorder.Close without closing caller-owned store.
	if err := rt.Close(); err != nil {
		t.Fatalf("rt.Close: %v", err)
	}
	if _, err := rec.DetailCaptureEnabled(context.Background()); !errors.Is(err, telemetry.ErrRecorderClosed) {
		t.Fatalf("DetailCaptureEnabled after rt.Close err = %v, want ErrRecorderClosed", err)
	}
	// Idempotent second Close.
	if err := rec.Close(context.Background()); err != nil {
		t.Fatalf("second rec.Close: %v", err)
	}

	// Read-only store: ModuleOption skips migrations; historical snapshots remain readable.
	roStore, err := store.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("store.OpenReadOnly: %v", err)
	}
	defer func() { _ = roStore.Close() }()

	roRec, err := telemetry.NewRecorder(roStore)
	if err != nil {
		t.Fatalf("NewRecorder(roStore): %v", err)
	}
	roRT, err := core.New(
		core.WithHome(t.TempDir()),
		core.WithStore(roStore),
		telemetry.ModuleOption(roRec),
	)
	if err != nil {
		t.Fatalf("core.New(roStore, telemetry.ModuleOption): %v", err)
	}
	defer func() { _ = roRT.Close() }()

	reconstructed, err := roRec.ReconstructWireCall(context.Background(), res.CallID)
	if err != nil {
		t.Fatalf("roRec.ReconstructWireCall: %v", err)
	}
	if string(reconstructed.Body) != `{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}` {
		t.Fatalf("reconstructed body mismatch: %s", reconstructed.Body)
	}

	if err := roRec.SetDetailCaptureEnabled(context.Background(), false); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("roRec.SetDetailCaptureEnabled err = %v, want store.ErrReadOnly", err)
	}
}
