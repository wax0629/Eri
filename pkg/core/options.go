package core

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const (
	// EnvHome overrides the default ~/.eri runtime directory when no explicit --home is passed.
	EnvHome = "ERI_HOME"
	// DefaultHomeDirName is the default directory under the user's home directory.
	DefaultHomeDirName = ".eri"
	// DefaultMaxSteps is the default upper bound on inference/tool steps per Run.
	DefaultMaxSteps = 32
	// DefaultWorkerCount is the default number of concurrent scheduler workers.
	DefaultWorkerCount = 4
	// DefaultPollInterval is the fallback polling interval for idle scheduler workers.
	DefaultPollInterval = 200 * time.Millisecond
	// DefaultCoalesceLimit is the maximum number of adjacent inbox events coalesced at Run start.
	DefaultCoalesceLimit = 32
	// DefaultToolProfile is the default tool visibility profile for scheduler-claimed Runs.
	DefaultToolProfile = ToolProfileFull
)

var (
	// ErrInvalidHome indicates that the resolved runtime home path is invalid.
	ErrInvalidHome = errors.New("invalid eri home directory")
	// ErrInvalidConfig indicates an invalid Runtime option or configuration parameter.
	ErrInvalidConfig = errors.New("invalid core runtime configuration")
	// ErrRuntimeClosed indicates an operation was attempted after Runtime.Close or Shutdown.
	ErrRuntimeClosed = errors.New("core runtime is closed")
)

type storeMigration struct {
	namespace string
	sqls      []string
}

// Config holds the core runtime configuration assembled via functional Options.
type Config struct {
	HomeDir string

	store              *store.Store
	attachments        *AttachmentStore
	storeMigrations    []storeMigration
	forkHooks          []store.ForkHook
	models             *model.ModelRegistry
	auth               *model.AuthStore
	tools              []Tool
	toolFilterOpts     []FilterOption
	policyHooks        []PolicyHook
	eventBus           *EventBus
	eventBusOpts       []EventBusOption
	defaultModel       string
	systemPrompt       string
	maxSteps           int
	workerCount        int
	pollInterval       time.Duration
	coalesceLimit      int
	defaultToolProfile ToolProfile
	schedulerLock      *SchedulerLock
	schedulerReady     <-chan struct{}
	schedulerSessionID string
	streamClientCfg    model.StreamClientConfig
	retryOpts          []model.RetryOption
	providerOverrides  map[string]model.Provider
	modelSpecs         map[string]model.ModelSpec
	loopHooks          []LoopHook
	contextHooks       []ContextHook
	wireObservers      []model.WireObserver
	capabilities       []CapabilityRegistration
	subprocessReapers  []func(context.Context) error
}

// Option configures a core Runtime during construction.
// Native module packages in pkg/modules/* export their own Option constructors to attach
// capabilities without introducing reverse dependencies from pkg/core.
type Option func(*Config) error

// WithHome sets an explicit runtime home directory (highest precedence).
func WithHome(dir string) Option {
	return func(c *Config) error {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" {
			return fmt.Errorf("%w: empty path", ErrInvalidHome)
		}
		c.HomeDir = trimmed
		return nil
	}
}

// WithStore injects a caller-managed *store.Store instead of opening <HomeDir>/state.db.
// Caller-injected stores are never closed by Runtime.Close or Runtime.Shutdown.
func WithStore(st *store.Store) Option {
	return func(c *Config) error {
		if st == nil {
			return fmt.Errorf("%w: store is nil", ErrInvalidConfig)
		}
		c.store = st
		return nil
	}
}

// WithAttachmentStore injects a caller-managed *AttachmentStore instead of using <HomeDir>/attachments.
func WithAttachmentStore(st *AttachmentStore) Option {
	return func(c *Config) error {
		if st == nil {
			return fmt.Errorf("%w: attachment store is nil", ErrInvalidConfig)
		}
		c.attachments = st
		return nil
	}
}

// WithStoreMigration queues versioned SQL migrations for an extension namespace.
// Migrations are applied during New whether the store is opened by Runtime or injected via WithStore.
func WithStoreMigration(namespace string, sqls []string) Option {
	copied := slices.Clone(sqls)
	return func(c *Config) error {
		if trimmed := strings.TrimSpace(namespace); trimmed == "" || trimmed != namespace {
			return fmt.Errorf("%w: invalid store migration namespace %q", ErrInvalidConfig, namespace)
		}
		c.storeMigrations = append(c.storeMigrations, storeMigration{
			namespace: namespace,
			sqls:      slices.Clone(copied),
		})
		return nil
	}
}

// WithForkHook registers a store.ForkHook executed atomically inside Store.ForkSession's
// SQLite write transaction, whether the store is opened by Runtime or injected via WithStore.
func WithForkHook(fn store.ForkHook) Option {
	return func(c *Config) error {
		if fn == nil {
			return fmt.Errorf("%w: fork hook is nil", ErrInvalidConfig)
		}
		c.forkHooks = append(c.forkHooks, fn)
		return nil
	}
}

// WithModelRegistry injects a caller-managed *model.ModelRegistry instead of opening <HomeDir>/models.json.
func WithModelRegistry(reg *model.ModelRegistry) Option {
	return func(c *Config) error {
		if reg == nil {
			return fmt.Errorf("%w: model registry is nil", ErrInvalidConfig)
		}
		c.models = reg
		return nil
	}
}

// WithAuthStore injects a caller-managed *model.AuthStore instead of opening <HomeDir>/auth.json.
// A runtime home directory assumes a single writer for auth.json at a time; multiple Runtime
// instances in the same process targeting the same HomeDir must share one *model.AuthStore via
// WithAuthStore to avoid stale-snapshot overwrites.
func WithAuthStore(auth *model.AuthStore) Option {
	return func(c *Config) error {
		if auth == nil {
			return fmt.Errorf("%w: auth store is nil", ErrInvalidConfig)
		}
		c.auth = auth
		return nil
	}
}

// WithTools registers one or more stateless tools into the runtime tool registry.
func WithTools(tools ...Tool) Option {
	copied := slices.Clone(tools)
	return func(c *Config) error {
		c.tools = append(c.tools, copied...)
		return nil
	}
}

// WithToolFilterOptions appends tool visibility filter options applied when assembling tool declarations.
func WithToolFilterOptions(opts ...FilterOption) Option {
	copied := slices.Clone(opts)
	return func(c *Config) error {
		for _, opt := range copied {
			if opt != nil {
				c.toolFilterOpts = append(c.toolFilterOpts, opt)
			}
		}
		return nil
	}
}

// WithPolicyHooks appends pre-execution tool PolicyHooks to the runtime PolicyChain (nil hooks ignored).
func WithPolicyHooks(hooks ...PolicyHook) Option {
	copied := slices.Clone(hooks)
	return func(c *Config) error {
		c.policyHooks = append(c.policyHooks, copied...)
		return nil
	}
}

// WithEventBus injects a caller-managed *EventBus instead of constructing an owned bus.
// Caller-injected event buses are never closed by Runtime.Close or Runtime.Shutdown.
func WithEventBus(bus *EventBus) Option {
	return func(c *Config) error {
		if bus == nil {
			return fmt.Errorf("%w: event bus is nil", ErrInvalidConfig)
		}
		c.eventBus = bus
		return nil
	}
}

// WithEventBusOptions appends EventBusOptions used when Runtime constructs its owned EventBus.
// Ignored when WithEventBus injects an external bus.
func WithEventBusOptions(opts ...EventBusOption) Option {
	copied := slices.Clone(opts)
	return func(c *Config) error {
		for _, opt := range copied {
			if opt != nil {
				c.eventBusOpts = append(c.eventBusOpts, opt)
			}
		}
		return nil
	}
}

// WithDefaultModel sets the default model reference used when a session or run specifies none.
func WithDefaultModel(ref string) Option {
	return func(c *Config) error {
		c.defaultModel = strings.TrimSpace(ref)
		return nil
	}
}

// WithSystemPrompt sets the base Layer 1 static system prompt.
func WithSystemPrompt(prompt string) Option {
	return func(c *Config) error {
		c.systemPrompt = prompt
		return nil
	}
}

// WithMaxSteps sets the maximum number of steps per Run (must be > 0; defaults to DefaultMaxSteps).
// Calling WithMaxSteps after WithUnlimitedSteps restores a finite hard step cap.
func WithMaxSteps(n int) Option {
	return func(c *Config) error {
		if n <= 0 {
			return fmt.Errorf("%w: max steps must be > 0, got %d", ErrInvalidConfig, n)
		}
		c.maxSteps = n
		return nil
	}
}

// WithUnlimitedSteps disables the default 32-step per-Run hard limit (setting MaxSteps to 0).
// Runs then continue without a built-in step cap until natural completion, an explicit
// WithMaxSteps override, a Watchdog LoopHook halt, or user Abort.
func WithUnlimitedSteps() Option {
	return func(c *Config) error {
		c.maxSteps = 0
		return nil
	}
}

// WithWorkerCount sets the number of bounded scheduler worker goroutines (must be > 0; defaults to DefaultWorkerCount).
func WithWorkerCount(n int) Option {
	return func(c *Config) error {
		if n <= 0 {
			return fmt.Errorf("%w: worker count must be > 0, got %d", ErrInvalidConfig, n)
		}
		c.workerCount = n
		return nil
	}
}

// WithPollInterval sets the fallback idle polling interval for scheduler workers (must be > 0; defaults to DefaultPollInterval).
func WithPollInterval(d time.Duration) Option {
	return func(c *Config) error {
		if d <= 0 {
			return fmt.Errorf("%w: poll interval must be > 0, got %s", ErrInvalidConfig, d)
		}
		c.pollInterval = d
		return nil
	}
}

// WithCoalesceLimit sets the maximum number of queued same-session inbox events claimed together
// when starting a Run (must be > 0; defaults to DefaultCoalesceLimit).
func WithCoalesceLimit(n int) Option {
	return func(c *Config) error {
		if n <= 0 {
			return fmt.Errorf("%w: coalesce limit must be > 0, got %d", ErrInvalidConfig, n)
		}
		c.coalesceLimit = n
		return nil
	}
}

// WithDefaultToolProfile sets the ToolProfile assigned to Runs claimed from event_inbox
// (defaults to DefaultToolProfile).
func WithDefaultToolProfile(p ToolProfile) Option {
	return func(c *Config) error {
		if !p.IsValid() {
			return fmt.Errorf("%w: %w %q", ErrInvalidConfig, ErrInvalidProfile, p)
		}
		c.defaultToolProfile = p
		return nil
	}
}

// WithSchedulerLock injects an already-acquired *SchedulerLock owned by the caller
// (for example eri serve) so Runtime.Start does not re-acquire <HomeDir>/runtime.lock.
// Caller-injected locks are never released by Runtime.Close or Runtime.Shutdown.
func WithSchedulerLock(lock *SchedulerLock) Option {
	return func(c *Config) error {
		if lock == nil {
			return fmt.Errorf("%w: scheduler lock is nil", ErrInvalidConfig)
		}
		c.schedulerLock = lock
		return nil
	}
}

// WithSchedulerReady defers the first inbox claim until ready is closed. Start still
// acquires the lock and recovers orphans. A nil channel allows claims immediately.
func WithSchedulerReady(ready <-chan struct{}) Option {
	return func(c *Config) error {
		c.schedulerReady = ready
		return nil
	}
}

// WithSchedulerSession restricts scheduler orphan recovery and inbox claiming strictly
// to sessionID (used by standalone single-session CLI runs to avoid touching other sessions).
func WithSchedulerSession(sessionID string) Option {
	return func(c *Config) error {
		trimmed := strings.TrimSpace(sessionID)
		if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n") {
			return fmt.Errorf("%w: invalid scheduler session_id %q", ErrInvalidConfig, sessionID)
		}
		c.schedulerSessionID = trimmed
		return nil
	}
}

// WithStreamClientConfig configures the outbound streaming HTTP client parameters.
func WithStreamClientConfig(cfg model.StreamClientConfig) Option {
	return func(c *Config) error {
		c.streamClientCfg = cfg
		return nil
	}
}

// WithRetryOptions appends pre-first-event retry options for model providers.
func WithRetryOptions(opts ...model.RetryOption) Option {
	copied := slices.Clone(opts)
	return func(c *Config) error {
		for _, opt := range copied {
			if opt != nil {
				c.retryOpts = append(c.retryOpts, opt)
			}
		}
		return nil
	}
}

// WithProvider registers an explicit model.Provider override keyed by providerID, wireAPI, or "*".
// Matching overrides bypass AuthStore and RetryProvider in ProviderRouter.Resolve.
func WithProvider(key string, p model.Provider) Option {
	return func(c *Config) error {
		if key == "" || strings.ContainsAny(key, "/ \t\r\n") {
			return fmt.Errorf("%w: invalid override key %q", ErrInvalidProviderRouterConfig, key)
		}
		if isNilValue(p) {
			return fmt.Errorf("%w: override %q has nil provider", ErrInvalidProviderRouterConfig, key)
		}
		if c.providerOverrides == nil {
			c.providerOverrides = make(map[string]model.Provider)
		}
		c.providerOverrides[key] = p
		return nil
	}
}

// WithModelSpec registers a fallback programmatic ModelSpec keyed by model reference
// (such as "anthropic/claude-sonnet-4-5" or "my-model") used when the model registry does not match.
// Entries loaded from models.json take precedence over WithModelSpec; see ProviderRouter.Resolve.
func WithModelSpec(key string, spec model.ModelSpec) Option {
	return func(c *Config) error {
		if _, _, _, valid := splitModelRef(key); !valid {
			return fmt.Errorf("%w: invalid model spec key %q", ErrInvalidProviderRouterConfig, key)
		}
		if c.modelSpecs == nil {
			c.modelSpecs = make(map[string]model.ModelSpec)
		}
		c.modelSpecs[key] = spec.Clone()
		return nil
	}
}

// WithLoopHooks registers LoopHook callbacks invoked at step and run-end boundaries (nil hooks ignored).
func WithLoopHooks(hooks ...LoopHook) Option {
	copied := slices.Clone(hooks)
	return func(c *Config) error {
		for _, h := range copied {
			if !isNilValue(h) {
				c.loopHooks = append(c.loopHooks, h)
			}
		}
		return nil
	}
}

// WithContextHooks registers ContextHook callbacks invoked during 4-layer context assembly (nil hooks ignored).
func WithContextHooks(hooks ...ContextHook) Option {
	copied := slices.Clone(hooks)
	return func(c *Config) error {
		for _, h := range copied {
			if !isNilValue(h) {
				c.contextHooks = append(c.contextHooks, h)
			}
		}
		return nil
	}
}

// WithWireObservers registers model.WireObserver callbacks attached to every provider resolved
// through Runtime.ResolveProvider (covering main loop, compaction, and background calls; nil ignored).
func WithWireObservers(observers ...model.WireObserver) Option {
	copied := slices.Clone(observers)
	return func(c *Config) error {
		for _, obs := range copied {
			if !isNilValue(obs) {
				c.wireObservers = append(c.wireObservers, obs)
			}
		}
		return nil
	}
}

// WithCapability declares an extension module/pack capability and an optional shutdown callback.
// Close hooks are invoked only during Runtime.Shutdown/Close after New succeeds; callers should
// not rely on New's failure rollback to invoke CapabilityRegistration.Close.
func WithCapability(reg CapabilityRegistration) Option {
	return func(c *Config) error {
		if reg.Module != "" && strings.TrimSpace(reg.Module) != reg.Module {
			return fmt.Errorf("%w: invalid capability module name %q", ErrInvalidConfig, reg.Module)
		}
		if reg.Pack != "" && strings.TrimSpace(reg.Pack) != reg.Pack {
			return fmt.Errorf("%w: invalid capability pack name %q", ErrInvalidConfig, reg.Pack)
		}
		if reg.Module == "" && reg.Pack == "" && reg.Close == nil {
			return fmt.Errorf("%w: capability registration requires module, pack, or close hook", ErrInvalidConfig)
		}
		c.capabilities = append(c.capabilities, reg)
		return nil
	}
}

// WithSubprocessReaper registers a cleanup callback invoked during Runtime.Shutdown
// in registration order (nil functions are ignored). Reapers run in Step 2 after active
// Runs are canceled and before waiting for in-flight workers to finish persisting terminal state.
// Each callback must honor its context or bound its own waits. Shutdown cannot safely
// close shared resources while a callback is still using them.
func WithSubprocessReaper(fn func(context.Context) error) Option {
	return func(c *Config) error {
		if fn != nil {
			c.subprocessReapers = append(c.subprocessReapers, fn)
		}
		return nil
	}
}

func isNilValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Ptr, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}
