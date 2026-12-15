package workspace

import (
	"fmt"

	"github.com/wax0629/eri/pkg/core"
)

// ModuleOption returns a core.Option that registers workspace SQLite migrations (for writable
// stores) and declares the pkg/modules/workspace capability.
//
// Following #148 and #149 (aligned with pi), it intentionally installs no path-fencing
// PolicyHook: bound local directories are ready to use immediately, file tools may access any
// local path, and hosts may still add their own core.PolicyHook (for example, sensitive-path
// protection).
//
// Host wiring MUST pass the exact same *store.Store instance to both core.WithStore and
// workspace.NewManager so runtime sessions and workspace bindings share one database view.
//
// It preserves Layer 4 module isolation by importing only pkg/core/... without
// referencing pkg/tools, sibling pkg/modules/*, or internal/*.
func ModuleOption(mgr *Manager) core.Option {
	return func(cfg *core.Config) error {
		if mgr == nil || mgr.store == nil {
			return fmt.Errorf("%w: workspace manager is nil", ErrInvalidConfig)
		}
		opts := make([]core.Option, 0, 2)
		if !mgr.store.ReadOnly() {
			opts = append(opts, core.WithStoreMigration(MigrationNamespace, Migrations()))
		}
		opts = append(opts,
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
