package workspace

import (
	"fmt"

	"github.com/wax0629/eri/pkg/core"
)

// ModuleOption returns a core.Option that registers workspace SQLite migrations (for writable
// stores), installs the workspace PolicyHook, and declares the pkg/modules/workspace capability.
//
// Host wiring MUST pass the exact same *store.Store instance to both core.WithStore and
// workspace.NewManager so runtime sessions and workspace policy evaluations share one database
// view.
//
// It preserves Layer 4 module isolation by importing only pkg/core/... without
// referencing pkg/tools, sibling pkg/modules/*, or internal/*.
func ModuleOption(mgr *Manager) core.Option {
	return func(cfg *core.Config) error {
		if mgr == nil || mgr.store == nil {
			return fmt.Errorf("%w: workspace manager is nil", ErrInvalidConfig)
		}
		opts := make([]core.Option, 0, 3)
		if !mgr.store.ReadOnly() {
			opts = append(opts, core.WithStoreMigration(MigrationNamespace, Migrations()))
		}
		opts = append(opts,
			core.WithPolicyHooks(NewPolicyHook(mgr)),
			core.WithCapability(core.CapabilityRegistration{
				Module: CapabilityModule,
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
