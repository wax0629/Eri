package telemetry

import (
	"fmt"

	"github.com/wax0629/eri/pkg/core"
)

// ModuleOption returns a core.Option that registers telemetry SQLite migrations (for writable
// stores), declares the "pkg/modules/telemetry" capability, and hooks Recorder.Close into
// Runtime.Shutdown/Close.
//
// Host wiring MUST pass the same *store.Store instance to both core.WithStore and
// telemetry.NewRecorder so runtime records and telemetry snapshots share one database view.
//
// It preserves Layer 4 module isolation by importing only pkg/core/... without referencing
// pkg/tools, sibling pkg/modules/*, or internal/*.
func ModuleOption(rec *Recorder) core.Option {
	return func(cfg *core.Config) error {
		if rec == nil || rec.store == nil {
			return fmt.Errorf("%w: telemetry recorder is nil", ErrInvalidConfig)
		}
		opts := make([]core.Option, 0, 2)
		if !rec.store.ReadOnly() {
			opts = append(opts, core.WithStoreMigration(MigrationNamespace, Migrations()))
		}
		opts = append(opts,
			core.WithCapability(core.CapabilityRegistration{
				Module: CapabilityModule,
				Close:  rec.Close,
			}),
		)
		for _, opt := range opts {
			if err := opt(cfg); err != nil {
				return err
			}
		}
		return nil
	}
}
