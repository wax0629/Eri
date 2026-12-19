package reliability

import (
	"context"
	"fmt"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/store"
)

// CapabilityModule is the canonical module capability identifier declared in Runtime.Capabilities.
const CapabilityModule = "pkg/modules/reliability"

// ModuleConfig configures reliability.ModuleOption to attach CompletionChecker and Watchdog
// core.LoopHook instances and declare the "pkg/modules/reliability" capability on a core.Runtime.
//
// Callers may pass pre-constructed Completion / Watchdog hooks, or provide Store (and optional
// Tasks / CompletionConfig / WatchdogConfig overrides) for ModuleOption to construct them.
type ModuleConfig struct {
	// Store supplies read-only access to persisted Run actions when constructing hooks whose
	// individual configs leave Store nil.
	Store *store.Store
	// Tasks optionally inspects active background tasks for a constructed CompletionChecker
	// when CompletionConfig.Tasks is nil.
	Tasks RunningTaskInspector

	// Completion optionally supplies a pre-constructed CompletionChecker LoopHook.
	// Ignored when DisableCompletion is true.
	Completion *CompletionChecker
	// CompletionConfig configures CompletionChecker construction when Completion is nil
	// and DisableCompletion is false.
	CompletionConfig CompletionConfig
	// DisableCompletion omits CompletionChecker registration when true.
	DisableCompletion bool

	// Watchdog optionally supplies a pre-constructed Watchdog LoopHook.
	// Ignored when DisableWatchdog is true.
	Watchdog *Watchdog
	// WatchdogConfig configures Watchdog construction when Watchdog is nil
	// and DisableWatchdog is false.
	WatchdogConfig WatchdogConfig
	// DisableWatchdog omits Watchdog registration when true.
	DisableWatchdog bool
}

// ModuleOption returns a core.Option that registers CompletionChecker (first) and Watchdog
// (second, so BeforeRunEnd continuations run before Watchdog retires per-run state) as
// core.LoopHook instances, declares the "pkg/modules/reliability" capability, and hooks
// Watchdog.Close into Runtime.Shutdown/Close.
//
// It preserves Layer 4 module isolation by importing only pkg/core/... without referencing
// pkg/tools, sibling pkg/modules/*, or internal/*.
func ModuleOption(cfg ModuleConfig) core.Option {
	return func(coreCfg *core.Config) error {
		if cfg.DisableCompletion && cfg.DisableWatchdog {
			return fmt.Errorf("%w: reliability module requires at least one enabled hook", core.ErrInvalidConfig)
		}

		hooks := make([]core.LoopHook, 0, 2)

		if !cfg.DisableCompletion {
			checker := cfg.Completion
			if checker == nil {
				compCfg := cfg.CompletionConfig
				if compCfg.Store == nil {
					compCfg.Store = cfg.Store
				}
				if compCfg.Tasks == nil {
					compCfg.Tasks = cfg.Tasks
				}
				var err error
				checker, err = NewCompletionChecker(compCfg)
				if err != nil {
					return err
				}
			}
			hooks = append(hooks, checker)
		}

		var closeFn func(context.Context) error
		if !cfg.DisableWatchdog {
			wd := cfg.Watchdog
			if wd == nil {
				wdCfg := cfg.WatchdogConfig
				if wdCfg.Store == nil {
					wdCfg.Store = cfg.Store
				}
				var err error
				wd, err = NewWatchdog(wdCfg)
				if err != nil {
					return err
				}
			}
			hooks = append(hooks, wd)
			closeFn = wd.Close
		}

		opts := []core.Option{
			core.WithLoopHooks(hooks...),
			core.WithCapability(core.CapabilityRegistration{
				Module: CapabilityModule,
				Close:  closeFn,
			}),
		}
		for _, opt := range opts {
			if err := opt(coreCfg); err != nil {
				return err
			}
		}
		return nil
	}
}
