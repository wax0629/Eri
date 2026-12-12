package cli

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core"
)

func TestServeShutdownTimeoutKeepsLockUntilRuntimeDrains(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	lock, err := core.AcquireSchedulerLock(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	blocked := make(chan struct{})
	release := sync.OnceFunc(func() { close(blocked) })
	rt, err := core.New(core.WithHome(home), core.WithSchedulerLock(lock),
		core.WithSubprocessReaper(func(ctx context.Context) error {
			select {
			case <-blocked:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		release()
		_ = rt.Close()
	})
	if err := rt.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- shutdownServeRuntime(rt, lock, 25*time.Millisecond) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shutdown = %v, want deadline exceeded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serve waited for a second shutdown window")
	}
	if second, err := core.AcquireSchedulerLock(home); !errors.Is(err, core.ErrSchedulerLocked) {
		_ = second.Release()
		t.Fatalf("lock handed off while reaper blocked: %v", err)
	}
	release()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		second, err := core.AcquireSchedulerLock(home)
		if err == nil {
			defer func() { _ = second.Release() }()
			if rt.Store().DB() != nil {
				t.Fatal("lock released before the runtime store closed")
			}
			return
		}
		if !errors.Is(err, core.ErrSchedulerLocked) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("scheduler lock still held after draining")
}
