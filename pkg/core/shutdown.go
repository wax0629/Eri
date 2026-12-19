package core

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	defaultShutdownTimeout        = 30 * time.Second
	defaultShutdownCleanupTimeout = 5 * time.Second
)

type shutdownStage uint8

const (
	shutdownStageAfterStopIntake shutdownStage = iota + 1
	shutdownStageAfterCancelRuns
	shutdownStageAfterReapSubprocesses
	shutdownStageAfterWorkersDrained
	shutdownStageAfterCloseCapabilities
	shutdownStageAfterCloseEventBus
	shutdownStageAfterCloseStore
	shutdownStageAfterReleaseLock
)

// Close idempotently shuts down the runtime using a bounded default timeout.
func (r *Runtime) Close() error {
	if r == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
	defer cancel()
	return r.Shutdown(ctx)
}

// Shutdown idempotently executes the strict 4-step graceful runtime shutdown:
//  1. Stop Intake: reject new write/start entrypoints and stop workers from claiming new events.
//  2. Cancel Runs & Reap: cancel active Runs, invoke registered SubprocessReapers in order,
//     and wait for in-flight workers and operations to persist terminal state (aborted) and exit.
//  3. Close Modules & EventBus: invoke CapabilityRegistration.Close hooks in order and close any
//     runtime-owned EventBus (using an independent bounded cleanup window if caller ctx expired).
//  4. Close Store & Release Lock: close any runtime-owned Store after all writes drain, then
//     release any runtime-owned SchedulerLock or return any caller-injected lock borrow.
//
// Externally injected resources (WithStore, WithEventBus, WithSchedulerLock) are never closed
// or released by Runtime.
//
// Both the first caller and concurrent callers respect ctx's deadline/cancellation.
// If ctx expires before shutdown completes, Shutdown returns ctx.Err() without aborting
// background cleanup; the single background shutdown worker retains ownership and finishes
// all 4 steps safely. Callers may invoke Shutdown again to wait for completion.
// Cleanup callbacks run synchronously with independent deadlines. If one ignores
// its deadline, cleanup retains the resources and lock until the callback returns.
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
		// Reject new work immediately and interrupt claims waiting on SQLite.
		if r.stopIntake != nil {
			r.stopIntake()
		}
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

func (r *Runtime) runShutdown(callerCtx context.Context, done chan struct{}) {
	defer close(done)

	slots := r.drainClaims()
	r.notifyShutdownStage(shutdownStageAfterStopIntake)

	// Step 2: Cancel active Runs, reap subprocesses, and wait for workers & in-flight ops
	// to finish persisting terminal states (aborted) before closing any module/bus/store.
	var errs []error
	r.cancelActiveRuns(slots)
	r.notifyShutdownStage(shutdownStageAfterCancelRuns)

	errs = append(errs, r.reapSubprocesses(callerCtx)...)
	r.notifyShutdownStage(shutdownStageAfterReapSubprocesses)

	r.workerWG.Wait()
	r.opWG.Wait()
	errs = append(errs, r.drainErr)
	r.notifyShutdownStage(shutdownStageAfterWorkersDrained)

	// Step 3: Close extension modules in registration order, then close runtime-owned EventBus.
	errs = append(errs, r.closeCapabilities(callerCtx)...)
	r.notifyShutdownStage(shutdownStageAfterCloseCapabilities)

	if r.ownedEventBus && r.events != nil {
		if err := r.events.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close event bus: %w", err))
		}
	}
	r.notifyShutdownStage(shutdownStageAfterCloseEventBus)

	// Step 4: Unregister any fork hooks attached to an external Store, close any runtime-owned
	// Store after all in-flight writes finish, then release/return lock.
	for _, unregister := range r.forkHookUnregisters {
		if unregister != nil {
			unregister()
		}
	}
	r.forkHookUnregisters = nil
	if r.ownedStore && r.store != nil {
		if err := r.store.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close store: %w", err))
		}
	}
	r.notifyShutdownStage(shutdownStageAfterCloseStore)

	if err := r.releaseSchedulerLocks(); err != nil {
		errs = append(errs, err)
	}
	r.closeErr = errors.Join(errs...)
	r.notifyShutdownStage(shutdownStageAfterReleaseLock)
}

// recordDrainError runs before the corresponding operation leaves opWG.
func (r *Runtime) recordDrainError(runID string, err error) {
	r.closeMu.Lock()
	defer r.closeMu.Unlock()
	if r.closed.Load() {
		r.drainErr = errors.Join(r.drainErr, fmt.Errorf("persist terminal state of run %s: %w", runID, err))
	}
}

// Finish Step 1 behind the last claim transaction and slot registration.
// Waiting here, outside closeMu, keeps caller deadlines effective.
func (r *Runtime) drainClaims() []*activeSessionSlot {
	r.claimMu.Lock()
	defer r.claimMu.Unlock()

	r.activeMu.Lock()
	defer r.activeMu.Unlock()
	slots := make([]*activeSessionSlot, 0, len(r.activeRuns))
	for _, slot := range r.activeRuns {
		if slot != nil {
			slots = append(slots, slot)
		}
	}
	return slots
}

func (r *Runtime) cancelActiveRuns(slots []*activeSessionSlot) {
	r.closeMu.Lock()
	direct := r.directRuns
	r.directRuns = nil
	r.closeMu.Unlock()
	for _, cancel := range direct {
		cancel()
	}
	for _, slot := range slots {
		slot.abort()
	}
}

func (r *Runtime) reapSubprocesses(callerCtx context.Context) []error {
	var errs []error
	for i, fn := range r.reapers {
		if fn == nil {
			continue
		}
		if err := r.invokeCleanupCallback(callerCtx, fmt.Sprintf("reap subprocesses[%d]", i), fn); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func (r *Runtime) closeCapabilities(callerCtx context.Context) []error {
	var errs []error
	for _, c := range r.closers {
		if c.closeFn == nil {
			continue
		}
		if err := r.invokeCleanupCallback(callerCtx, fmt.Sprintf("close capability %s", c.label), c.closeFn); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func (r *Runtime) invokeCleanupCallback(callerCtx context.Context, label string, fn func(context.Context) error) (retErr error) {
	cbCtx, cancel := r.newCleanupContext(callerCtx)
	defer cancel()
	defer func() {
		if rec := recover(); rec != nil {
			retErr = fmt.Errorf("%s panicked: %v", label, rec)
		}
	}()
	if err := fn(cbCtx); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	return nil
}

func (r *Runtime) newCleanupContext(callerCtx context.Context) (context.Context, context.CancelFunc) {
	base := context.Background()
	if callerCtx != nil {
		base = context.WithoutCancel(callerCtx)
	}
	return context.WithTimeout(base, r.cleanupWindow(callerCtx))
}

func (r *Runtime) cleanupWindow(ctx context.Context) time.Duration {
	if r != nil && r.shutdownCleanupTimeout > 0 {
		return r.shutdownCleanupTimeout
	}
	window := defaultShutdownCleanupTimeout
	if ctx != nil && ctx.Err() == nil {
		if deadline, ok := ctx.Deadline(); ok {
			if rem := time.Until(deadline); rem > window {
				window = min(rem, defaultShutdownTimeout)
			}
		}
	}
	return window
}

func (r *Runtime) releaseSchedulerLocks() error {
	r.closeMu.Lock()
	ownedLock := r.ownedSchedLock
	r.ownedSchedLock = nil
	borrowedExt := r.borrowedExtLock
	r.borrowedExtLock = false
	extLock := r.extSchedLock
	r.closeMu.Unlock()

	var lockErr error
	if ownedLock != nil {
		if err := ownedLock.Release(); err != nil {
			lockErr = fmt.Errorf("release scheduler lock: %w", err)
		}
	}
	if borrowedExt && extLock != nil {
		extLock.releaseBorrow()
	}
	return lockErr
}

func (r *Runtime) notifyShutdownStage(stage shutdownStage) {
	r.closeMu.Lock()
	fn := r.onShutdownStage
	r.closeMu.Unlock()
	if fn != nil {
		fn(stage)
	}
}
