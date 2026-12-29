// Package core implements the minimal, headless Eri Agent microkernel runtime.
// It owns the main loop, stateless Tool/Registry/ToolProfile/PolicyHook contracts,
// option-based module wiring, and core lifecycle contracts without depending on
// any pkg/tools, pkg/modules/*, or internal/* packages.
package core

import (
	"context"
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
)

const privateDirPerm = 0o700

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
	attachments   *AttachmentStore
	models        *model.ModelRegistry
	auth          *model.AuthStore
	tools         *Registry
	policies      *PolicyChain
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
	defaultToolProfile ToolProfile
	extSchedLock       *SchedulerLock
	ownedSchedLock     *SchedulerLock
	borrowedExtLock    bool

	loopHooks           []LoopHook
	wireObservers       []model.WireObserver
	forkHookUnregisters []func()
	capabilities        RuntimeCapabilities
	closers             []capabilityCloser
	reapers             []func(context.Context) error

	schedStarted       bool
	schedulerReady     <-chan struct{}
	schedulerSessionID string
	intakeCtx          context.Context
	stopIntake         context.CancelFunc
	workerRunCtx       context.Context
	wakeupCh           chan struct{}
	workerWG           sync.WaitGroup

	claimMu      sync.RWMutex
	activeMu     sync.Mutex
	activeRuns   map[string]*activeSessionSlot
	inboxOrderMu sync.RWMutex

	closeMu    sync.Mutex
	closed     atomic.Bool
	closeDone  chan struct{}
	closeErr   error
	drainErr   error
	directRuns map[context.Context]context.CancelFunc
	opWG       sync.WaitGroup

	// Test-only hooks (nil/zero in production) used by internal concurrency tests.
	beforeForkStore        func()
	beforeSessionUpdate    func()
	onActiveSlotWait       func()
	onWorkerIdle           func()
	onSteerSlotWait        func()
	afterClaimBeforeSlot   func()
	onShutdownStage        func(shutdownStage)
	terminalPersistTimeout time.Duration
	shutdownCleanupTimeout time.Duration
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
	toolsReg := NewRegistry()
	if err := toolsReg.Register(cfg.tools...); err != nil {
		return nil, fmt.Errorf("register runtime tools: %w", err)
	}
	policies := NewPolicyChain(cfg.policyHooks...)
	caps, closers := buildCapabilities(cfg.capabilities)
	if err := validateInjectedSchedulerLock(homeDir, cfg.schedulerLock); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(homeDir, privateDirPerm); err != nil {
		return nil, fmt.Errorf("create home directory %s: %w", homeDir, err)
	}

	var (
		st                  *store.Store
		ownedStore          bool
		forkHookUnregisters []func()
		bus                 *EventBus
		ownedEventBus       bool
		success             bool
	)
	defer func() {
		if success {
			return
		}
		for _, unregister := range forkHookUnregisters {
			if unregister != nil {
				unregister()
			}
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
		for i, fh := range cfg.forkHooks {
			unregister, err := st.RegisterForkHook(fh)
			if err != nil {
				return nil, fmt.Errorf("register store fork hook[%d]: %w", i, err)
			}
			forkHookUnregisters = append(forkHookUnregisters, unregister)
		}
	} else {
		storeOpts := make([]store.Option, 0, len(cfg.storeMigrations)+len(cfg.forkHooks))
		for i := range cfg.storeMigrations {
			m := cfg.storeMigrations[i]
			storeOpts = append(storeOpts, store.WithMigration(m.namespace, m.sqls))
		}
		for _, fh := range cfg.forkHooks {
			storeOpts = append(storeOpts, store.WithForkHook(fh))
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
	attachments := cfg.attachments
	if attachments == nil && homeDir != "" {
		attachments, err = NewAttachmentStore(filepath.Join(homeDir, "attachments"))
		if err != nil {
			return nil, fmt.Errorf("init attachment store: %w", err)
		}
	}

	ctxBuilder, err := NewContextBuilder(ContextBuilderConfig{
		Store:        st,
		Attachments:  attachments,
		Tools:        toolsReg,
		FilterOpts:   cfg.toolFilterOpts,
		SystemPrompt: cfg.systemPrompt,
		Hooks:        cfg.contextHooks,
	})
	if err != nil {
		return nil, fmt.Errorf("init context builder: %w", err)
	}

	rt := &Runtime{
		homeDir:             homeDir,
		store:               st,
		ownedStore:          ownedStore,
		attachments:         attachments,
		models:              models,
		auth:                auth,
		tools:               toolsReg,
		policies:            policies,
		events:              bus,
		ownedEventBus:       ownedEventBus,
		router:              router,
		executor:            executor,
		ctxBuilder:          ctxBuilder,
		defaultModel:        cfg.defaultModel,
		systemPrompt:        cfg.systemPrompt,
		maxSteps:            cfg.maxSteps,
		workerCount:         cfg.workerCount,
		pollInterval:        cfg.pollInterval,
		coalesceLimit:       cfg.coalesceLimit,
		defaultToolProfile:  cfg.defaultToolProfile,
		extSchedLock:        cfg.schedulerLock,
		schedulerReady:      cfg.schedulerReady,
		schedulerSessionID:  cfg.schedulerSessionID,
		directRuns:          make(map[context.Context]context.CancelFunc),
		loopHooks:           slices.Clone(cfg.loopHooks),
		wireObservers:       slices.Clone(cfg.wireObservers),
		forkHookUnregisters: forkHookUnregisters,
		capabilities:        caps,
		closers:             closers,
		reapers:             slices.Clone(cfg.subprocessReapers),
		wakeupCh:            make(chan struct{}, 1),
		activeRuns:          make(map[string]*activeSessionSlot),
		closeDone:           make(chan struct{}),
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
	spec, prov, err := r.router.Resolve(modelRef)
	if err != nil || prov == nil || len(r.wireObservers) == 0 {
		return spec, prov, err
	}
	return spec, &wireObserverProvider{inner: prov, observers: r.wireObservers}, nil
}

type wireObserverProvider struct {
	inner     model.Provider
	observers []model.WireObserver
}

func (p *wireObserverProvider) Name() string {
	return p.inner.Name()
}

func (p *wireObserverProvider) Stream(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	obsCtx := ctx
	for _, obs := range p.observers {
		obsCtx = model.WithWireObserver(obsCtx, obs)
	}
	return p.inner.Stream(obsCtx, req)
}

func (r *Runtime) beginOp() error {
	if r == nil || r.store == nil {
		return ErrRuntimeClosed
	}
	r.closeMu.Lock()
	defer r.closeMu.Unlock()
	return r.beginOpLocked()
}

func (r *Runtime) beginOpLocked() error {
	if r.closed.Load() {
		return ErrRuntimeClosed
	}
	r.opWG.Add(1)
	return nil
}
