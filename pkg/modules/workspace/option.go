package workspace

import (
	"fmt"

	"github.com/wax0629/eri/pkg/core"
)

// ModuleOption returns a core.Option that registers workspace SQLite migrations,
// installs the workspace PolicyHook, and declares the pkg/modules/workspace capability.
//
// It preserves Layer 4 module isolation by importing only pkg/core/... without
// referencing pkg/tools, sibling pkg/modules/*, or internal/*.
func ModuleOption(mgr *Manager) core.Option {
	return func(cfg *core.Config) error {
		if mgr == nil || mgr.store == nil {
			return fmt.Errorf("%w: workspace manager is nil", ErrInvalidConfig)
		}
		for _, opt := range []core.Option{
			core.WithStoreMigration(MigrationNamespace, Migrations()),
			core.WithPolicyHooks(NewPolicyHook(mgr)),
			core.WithCapability(core.CapabilityRegistration{
				Module: CapabilityModule,
			}),
		} {
			if err := opt(cfg); err != nil {
				return err
			}
		}
		return nil
	}
}
