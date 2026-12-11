// Package core implements the minimal, headless Eri Agent microkernel runtime.
// It owns the main loop, option-based module wiring, and core lifecycle contracts
// without depending on any pkg/ext/* or internal/* packages.
package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/core/tool"
)

const (
	privateDirPerm         = 0o700
	defaultShutdownTimeout = 30 * time.Second
)

// ResolveHome resolves the runtime directory using precedence:
// explicit flag > $ERI_HOME > ~/.eri.
func ResolveHome(explicit string) (string, error) {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return filepath.Clean(trimmed), nil
	}
	if envVal := strings.TrimSpace(os.Getenv(EnvHome)); envVal != "" {
		return filepath.Clean(envVal), nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidHome, err)
	}
	return filepath.Join(userHome, DefaultHomeDirName), nil
}

// Runtime is the minimal headless Eri microkernel instance.
type Runtime struct {
	homeDir string

	store         *store.Store
	ownedStore    bool
	models        *model.ModelRegistry
	auth          *model.AuthStore
	tools         *tool.Registry
	toolFilterOpt []tool.FilterOption
	policies      *tool.PolicyChain
	events        *EventBus
	ownedEventBus bool
	router        *ProviderRouter
	executor      *ActionExecutor
	ctxBuilder    *ContextBuilder

	defaultModel       string
	systemPrompt       string
	maxSteps           int
	workerCount        int
	pollInterval       time.Duration
	coalesceLimit      int
	defaultToolProfile tool.ToolProfile
	extSchedLock       *SchedulerLock
	ownedSchedLock     *SchedulerLock
	borrowedExtLock    bool
	streamClientCfg    model.StreamClientConfig
	retryOpts          []model.RetryOption

	loopHooks    []LoopHook
	contextHooks []ContextHook
	capabilities RuntimeCapabilities
	closers      []capabilityCloser

	schedStarted    bool
	stopIntakeOnce  sync.Once
	stopIntakeCh    chan struct{}
	workerRunCtx    context.Context
	workerRunCancel context.CancelFunc
	wakeupCh        chan struct{}
	workerWG        sync.WaitGroup

	claimMu      sync.RWMutex
	activeMu     sync.Mutex
	activeRuns   map[string]*activeSessionSlot
	inboxOrderMu sync.RWMutex

	closeMu   sync.Mutex
	closed    atomic.Bool
	closeDone chan struct{}
	closeErr  error
	opWG      sync.WaitGroup

	// Test-only hooks (nil/zero in production) used by internal concurrency tests.
	beforeForkStore        func()
	beforeSessionUpdate    func()
	onActiveSlotWait       func()
	onWorkerIdle           func()
	onSteerSlotWait        func()
	afterClaimBeforeSlot   func()
	terminalPersistTimeout time.Duration
}

// New constructs a core Runtime with the provided functional options.
// Pure in-memory option and tool validations run before creating files or mutating stores;
// if any later initialization step fails, resources opened by New itself are immediately closed.
func New(opts ...Option) (*Runtime, error) {
	cfg := &Config{
		maxSteps:           DefaultMaxSteps,
		workerCount:        DefaultWorkerCount,
		pollInterval:       DefaultPollInterval,
		coalesceLimit:      DefaultCoalesceLimit,
		defaultToolProfile: DefaultToolProfile,
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(cfg); err != nil {
			return nil, err
		}
	}

	homeDir, err := ResolveHome(cfg.HomeDir)
	if err != nil {
		return nil, err
	}
	homeDir, err = filepath.Abs(homeDir)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve home directory: %w", ErrInvalidHome, err)
	}

	// Validate pure in-memory registries and declarations before touching disk or external stores.
	toolsReg := tool.NewRegistry()
	if err := toolsReg.Register(cfg.tools...); err != nil {
		return nil, fmt.Errorf("register runtime tools: %w", err)
	}
	policies := tool.NewPolicyChain(cfg.policyHooks...)
	caps, closers := buildCapabilities(cfg.capabilities)
	if err := validateInjectedSchedulerLock(homeDir, cfg.schedulerLock); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(homeDir, privateDirPerm); err != nil {
		return nil, fmt.Errorf("create home directory %s: %w", homeDir, err)
	}

	var (
		st            *store.Store
		ownedStore    bool
		bus           *EventBus
		ownedEventBus bool
		success       bool
	)
	defer func() {
		if success {
			return
		}
		if ownedEventBus && bus != nil {
			_ = bus.Close()
		}
		if ownedStore && st != nil {
			_ = st.Close()
		}
	}()

	if cfg.store != nil {
		st = cfg.store
		for i := range cfg.storeMigrations {
			m := cfg.storeMigrations[i]
			if err := st.RegisterMigration(m.namespace, m.sqls); err != nil {
				return nil, fmt.Errorf("register store migration %q: %w", m.namespace, err)
			}
		}
	} else {
		storeOpts := make([]store.Option, 0, len(cfg.storeMigrations))
		for i := range cfg.storeMigrations {
			m := cfg.storeMigrations[i]
			storeOpts = append(storeOpts, store.WithMigration(m.namespace, m.sqls))
		}
		st, err = store.Open(filepath.Join(homeDir, "state.db"), storeOpts...)
		if err != nil {
			return nil, fmt.Errorf("open runtime store: %w", err)
		}
		ownedStore = true
	}

	models := cfg.models
	if models == nil {
		models, err = model.OpenModelRegistry(filepath.Join(homeDir, "models.json"))
		if err != nil {
			return nil, fmt.Errorf("open model registry: %w", err)
		}
	}

	auth := cfg.auth
	if auth == nil {
		auth, err = model.OpenAuthStore(filepath.Join(homeDir, "auth.json"))
		if err != nil {
			return nil, fmt.Errorf("open auth store: %w", err)
		}
	}

	if cfg.eventBus != nil {
		bus = cfg.eventBus
	} else {
		bus = NewEventBus(cfg.eventBusOpts...)
		ownedEventBus = true
	}

	router, err := NewProviderRouter(ProviderRouterConfig{
		Models:       models,
		Auth:         auth,
		DefaultModel: cfg.defaultModel,
		StreamConfig: cfg.streamClientCfg,
		RetryOptions: cfg.retryOpts,
		Overrides:    cfg.providerOverrides,
		ModelSpecs:   cfg.modelSpecs,
	})
	if err != nil {
		return nil, fmt.Errorf("init provider router: %w", err)
	}
	executor, err := NewActionExecutor(ActionExecutorConfig{
		Store:      st,
		Tools:      toolsReg,
		Policies:   policies,
		Events:     bus,
		FilterOpts: cfg.toolFilterOpts,
		BlobsDir:   filepath.Join(homeDir, "blobs"),
	})
	if err != nil {
		return nil, fmt.Errorf("init action executor: %w", err)
	}
	ctxBuilder, err := NewContextBuilder(ContextBuilderConfig{
		Store:        st,
		Tools:        toolsReg,
		FilterOpts:   cfg.toolFilterOpts,
		SystemPrompt: cfg.systemPrompt,
		Hooks:        cfg.contextHooks,
	})
	if err != nil {
		return nil, fmt.Errorf("init context builder: %w", err)
	}

	rt := &Runtime{
		homeDir:            homeDir,
		store:              st,
		ownedStore:         ownedStore,
		models:             models,
		auth:               auth,
		tools:              toolsReg,
		toolFilterOpt:      slices.Clone(cfg.toolFilterOpts),
		policies:           policies,
		events:             bus,
		ownedEventBus:      ownedEventBus,
		router:             router,
		executor:           executor,
		ctxBuilder:         ctxBuilder,
		defaultModel:       cfg.defaultModel,
		systemPrompt:       cfg.systemPrompt,
		maxSteps:           cfg.maxSteps,
		workerCount:        cfg.workerCount,
		pollInterval:       cfg.pollInterval,
		coalesceLimit:      cfg.coalesceLimit,
		defaultToolProfile: cfg.defaultToolProfile,
		extSchedLock:       cfg.schedulerLock,
		streamClientCfg:    cfg.streamClientCfg,
		retryOpts:          slices.Clone(cfg.retryOpts),
		loopHooks:          slices.Clone(cfg.loopHooks),
		contextHooks:       slices.Clone(cfg.contextHooks),
		capabilities:       caps,
		closers:            closers,
		wakeupCh:           make(chan struct{}, 1),
		activeRuns:         make(map[string]*activeSessionSlot),
		closeDone:          make(chan struct{}),
	}
	success = true
	return rt, nil
}

// HomeDir returns the resolved runtime home directory.
func (r *Runtime) HomeDir() string {
	if r == nil {
		return ""
	}
	return r.homeDir
}

// IsClosed reports whether the runtime is nil or has begun shutting down.
func (r *Runtime) IsClosed() bool {
	return r == nil || r.closed.Load()
}

// ResolveProvider resolves modelRef into a ModelSpec and streaming Provider via ProviderRouter.
func (r *Runtime) ResolveProvider(modelRef string) (model.ModelSpec, model.Provider, error) {
	if r == nil {
		return model.ModelSpec{}, nil, fmt.Errorf("%w: runtime is nil", ErrInvalidProviderRouterConfig)
	}
	return r.router.Resolve(modelRef)
}

func (r *Runtime) beginOp() error {
	if r == nil || r.store == nil {
		return ErrRuntimeClosed
	}
	r.closeMu.Lock()
	defer r.closeMu.Unlock()
	if r.closed.Load() {
		return ErrRuntimeClosed
	}
	r.opWG.Add(1)
	return nil
}

// Close idempotently shuts down the runtime using a bounded default timeout.
func (r *Runtime) Close() error {
	if r == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
	defer cancel()
	return r.Shutdown(ctx)
}

// Shutdown idempotently stops the runtime: rejects new operations, waits for in-flight
// operations to complete, invokes registered capability closers in registration order,
// closes any runtime-owned EventBus, and finally closes any runtime-owned Store.
// Externally injected resources (WithStore, WithEventBus) are never closed.
//
// Both the first caller and concurrent callers respect ctx's deadline/cancellation.
// If ctx expires while in-flight operations or capability closers are still running,
// Shutdown returns ctx.Err() without closing in-use resources; the single background
// shutdown worker retains ownership of cleanup and closes owned EventBus/Store once
// in-flight operations finish. Callers may invoke Shutdown again to wait for completion.
func (r *Runtime) Shutdown(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	r.closeMu.Lock()
	if r.closeDone == nil {
		r.closeDone = make(chan struct{})
	}
	done := r.closeDone
	isFirst := !r.closed.Swap(true)
	if isFirst {
		r.stopSchedulerLocked()
		go r.runShutdown(ctx, done)
	}
	r.closeMu.Unlock()

	select {
	case <-done:
		if isFirst {
			return r.closeErr
		}
		return nil
	default:
	}

	select {
	case <-done:
		if isFirst {
			return r.closeErr
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Runtime) runShutdown(ctx context.Context, done chan struct{}) {
	defer close(done)

	r.workerWG.Wait()
	r.opWG.Wait()

	var errs []error
	for _, c := range r.closers {
		if err := invokeCapabilityCloser(ctx, c); err != nil {
			errs = append(errs, err)
		}
	}
	if r.ownedEventBus && r.events != nil {
		if err := r.events.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close event bus: %w", err))
		}
	}
	if r.ownedStore && r.store != nil {
		if err := r.store.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close store: %w", err))
		}
	}
	r.closeMu.Lock()
	ownedLock := r.ownedSchedLock
	r.ownedSchedLock = nil
	borrowedExt := r.borrowedExtLock
	r.borrowedExtLock = false
	extLock := r.extSchedLock
	r.closeMu.Unlock()

	if ownedLock != nil {
		if err := ownedLock.Release(); err != nil {
			errs = append(errs, fmt.Errorf("release scheduler lock: %w", err))
		}
	}
	if borrowedExt && extLock != nil {
		extLock.releaseBorrow()
	}
	r.closeErr = errors.Join(errs...)
}

func invokeCapabilityCloser(ctx context.Context, c capabilityCloser) (retErr error) {
	defer func() {
		if rec := recover(); rec != nil {
			retErr = fmt.Errorf("close capability %s panicked: %v", c.label, rec)
		}
	}()
	if err := c.closeFn(ctx); err != nil {
		return fmt.Errorf("close capability %s: %w", c.label, err)
	}
	return nil
}
