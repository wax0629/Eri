package core_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/core/tool"
)

func TestShutdownAbortsInFlightToolWithoutReplayingSideEffects(t *testing.T) {
	for _, entry := range []string{"worker", "ExecuteRun"} {
		t.Run(entry, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			started := make(chan struct{})
			pipe := make(chan struct{})
			reap := sync.OnceFunc(func() { close(pipe) })
			var toolCtx context.Context
			mut := &countTool{name: "slow_write", sideEffect: tool.SideEffectMutating,
				execFn: func(ctx context.Context, _ tool.Call) (tool.Result, error) {
					toolCtx = ctx
					close(started)
					<-pipe
					return tool.Result{}, ctx.Err()
				}}
			pending := &countTool{name: "next_write", sideEffect: tool.SideEffectMutating}
			prov := model.NewReplayProvider([]model.ReplayTurn{
				turnEvents(model.StopReasonToolUse, nil,
					testkit.ToolUseBlock("a", mut.name, `{}`), testkit.ToolUseBlock("b", pending.name, `{}`)),
			})
			rt := newSchedulerTestRuntime(t, prov, core.WithStore(st), core.WithTools(mut, pending),
				core.WithSubprocessReaper(func(context.Context) error {
					defer reap()
					if toolCtx == nil || !errors.Is(toolCtx.Err(), context.Canceled) {
						return errors.New("reaper ran before Run cancellation")
					}
					return nil
				}))
			t.Cleanup(reap)
			var sess store.Session
			var executed chan error
			if entry == "worker" {
				sess = mustCreateSession(t, rt, store.Session{Title: entry})
				if _, _, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
					SessionID: sess.ID, IdempotencyKey: "start", Text: "write",
				}); err != nil {
					t.Fatal(err)
				}
				if err := rt.Start(ctx); err != nil {
					t.Fatal(err)
				}
			} else {
				var run store.Run
				sess, run = seedLoopSessionAndRun(t, rt, "", store.RunStatusQueued, "write")
				executed = make(chan error, 1)
				go func() {
					_, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{})
					executed <- err
				}()
			}
			waitForChan(t, started, "mutating tool")
			if err := rt.Shutdown(ctx); err != nil {
				t.Fatal(err)
			}
			if executed != nil {
				if err := <-executed; err != nil {
					t.Fatal(err)
				}
			}
			runs, err := st.ListRuns(ctx, sess.ID)
			if err != nil || len(runs) != 1 || runs[0].Status != store.RunStatusAborted {
				t.Fatalf("runs = (%v, %v), want one aborted", runs, err)
			}
			acts, err := st.ListActionsByRun(ctx, runs[0].ID)
			if err != nil || len(acts) != 2 || acts[0].State != store.ActionStateUnknown ||
				acts[1].State != store.ActionStateBlocked || mut.calls.Load() != 1 || pending.calls.Load() != 0 {
				t.Fatalf("unexpected actions after shutdown: %v, %v", acts, err)
			}
			msgs, err := st.ListMessages(ctx, sess.ID)
			if err != nil || len(msgs) != 3 || msgs[2].Role != model.RoleToolResult || len(msgs[2].Content) != 2 {
				t.Fatalf("missing paired tool results: %v, %v", msgs, err)
			}
			for i, block := range msgs[2].Content {
				if !block.IsError || block.ToolUseID != acts[i].ToolUseID {
					t.Fatalf("result %d = %+v", i, block)
				}
			}
		})
	}
}

func TestShutdownReportsFailedAbortedWriteAndStillReleasesLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	started := make(chan struct{})
	prov := &funcStreamProvider{name: "anthropic", streamFn: func(ctx context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	rt := newSchedulerTestRuntime(t, prov)
	sess := mustCreateSession(t, rt, store.Session{Title: "failure"})
	if _, err := rt.Store().DB().Exec(`CREATE TRIGGER fail_abort BEFORE UPDATE OF status ON runs
		WHEN NEW.status = 'aborted' BEGIN SELECT RAISE(FAIL, 'abort write failed'); END`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
		SessionID: sess.ID, IdempotencyKey: "start", Text: "start",
	}); err != nil {
		t.Fatal(err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitForChan(t, started, "in-flight run")
	if err := rt.Shutdown(ctx); err == nil || !strings.Contains(err.Error(), "abort write failed") {
		t.Fatalf("Shutdown = %v, want failed abort persistence", err)
	}
	if rt.Store().DB() != nil {
		t.Fatal("runtime-owned store still open")
	}
	lock, err := core.AcquireSchedulerLock(rt.HomeDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = lock.Release()
}

func TestShutdownSubprocessReaperPanicAndErrorIsolation(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), "reaper-isolation")
	errReaper := errors.New("reaper failed")
	errCloser := errors.New("closer failed")

	var mu sync.Mutex
	var order []string
	record := func(step string) {
		mu.Lock()
		order = append(order, step)
		mu.Unlock()
	}

	rt, err := core.New(
		core.WithHome(home),
		core.WithSubprocessReaper(nil),
		core.WithSubprocessReaper(func(context.Context) error {
			record("reaper-panic")
			panic("boom reaper")
		}),
		core.WithSubprocessReaper(func(context.Context) error {
			record("reaper-err")
			return errReaper
		}),
		core.WithSubprocessReaper(func(context.Context) error {
			record("reaper-ok")
			return nil
		}),
		core.WithCapability(core.CapabilityRegistration{
			Module: "cap-mod",
			Close: func(context.Context) error {
				record("cap-err")
				return errCloser
			},
		}),
	)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("rt.Start: %v", err)
	}

	shutdownErr := rt.Shutdown(context.Background())
	if shutdownErr == nil {
		t.Fatal("expected joined error from panicking/failing reaper and closer")
	}
	if !strings.Contains(shutdownErr.Error(), "boom reaper") {
		t.Fatalf("shutdownErr = %v, want panic message", shutdownErr)
	}
	if !errors.Is(shutdownErr, errReaper) || !errors.Is(shutdownErr, errCloser) {
		t.Fatalf("shutdownErr = %v, want errors.Is(errReaper) and errors.Is(errCloser)", shutdownErr)
	}

	wantOrder := []string{"reaper-panic", "reaper-err", "reaper-ok", "cap-err"}
	if !reflect.DeepEqual(order, wantOrder) {
		t.Fatalf("execution order = %v, want %v", order, wantOrder)
	}

	if _, err := rt.Events().Publish(core.Event{Type: core.EventSessionUpdated, SessionID: "s1"}); !errors.Is(err, core.ErrEventBusClosed) {
		t.Fatalf("owned EventBus not closed: %v", err)
	}
	if _, err := rt.Store().CreateSession(context.Background(), store.Session{Title: "Closed"}); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("owned Store not closed: %v", err)
	}
	// Release of runtime.lock + SQLite handle allows full directory removal even on Windows.
	if err := os.RemoveAll(home); err != nil {
		t.Fatalf("os.RemoveAll(%q) failed (handle leak): %v", home, err)
	}
}

func TestShutdownResourceOwnershipMatrix(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("all external resources stay open and OS lock remains held across Shutdown", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		extDir := t.TempDir()

		extStore, err := store.Open(filepath.Join(extDir, "ext.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = extStore.Close() })
		extBus := core.NewEventBus()
		t.Cleanup(func() { _ = extBus.Close() })
		extLock, err := core.AcquireSchedulerLock(home)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = extLock.Release() })

		rt1, err := core.New(
			core.WithHome(home),
			core.WithStore(extStore),
			core.WithEventBus(extBus),
			core.WithSchedulerLock(extLock),
			core.WithWorkerCount(1),
		)
		if err != nil {
			t.Fatalf("New(rt1): %v", err)
		}
		t.Cleanup(func() { _ = rt1.Close() })
		if err := rt1.Start(ctx); err != nil {
			t.Fatalf("rt1.Start: %v", err)
		}
		if err := rt1.Shutdown(ctx); err != nil {
			t.Fatalf("rt1.Shutdown: %v", err)
		}

		// External Store and EventBus remain open.
		if _, err := extStore.CreateSession(ctx, store.Session{Title: "ExtStoreAlive"}); err != nil {
			t.Fatalf("external store closed by Runtime.Shutdown: %v", err)
		}
		if _, err := extBus.Publish(core.Event{Type: core.EventSessionUpdated, SessionID: "s1"}); err != nil {
			t.Fatalf("external event bus closed by Runtime.Shutdown: %v", err)
		}
		// External lock OS handle remains held by caller, while borrow was returned cleanly.
		if _, err := core.AcquireSchedulerLock(home); !errors.Is(err, core.ErrSchedulerLocked) {
			t.Fatalf("external scheduler lock released by Runtime.Shutdown: %v", err)
		}
		rt2, err := core.New(
			core.WithHome(home),
			core.WithStore(extStore),
			core.WithEventBus(extBus),
			core.WithSchedulerLock(extLock),
			core.WithWorkerCount(1),
		)
		if err != nil {
			t.Fatalf("New(rt2): %v", err)
		}
		t.Cleanup(func() { _ = rt2.Close() })
		if err := rt2.Start(ctx); err != nil {
			t.Fatalf("rt2.Start after rt1 returned borrow: %v", err)
		}
		if err := rt2.Shutdown(ctx); err != nil {
			t.Fatalf("rt2.Shutdown: %v", err)
		}
	})

	t.Run("mixed ownership closes only runtime-owned resources", func(t *testing.T) {
		t.Parallel()
		homeOwnedStore := t.TempDir()
		extBus := core.NewEventBus()
		t.Cleanup(func() { _ = extBus.Close() })

		rtA, err := core.New(
			core.WithHome(homeOwnedStore),
			core.WithEventBus(extBus),
			core.WithWorkerCount(1),
		)
		if err != nil {
			t.Fatalf("New(rtA): %v", err)
		}
		if err := rtA.Start(ctx); err != nil {
			t.Fatalf("rtA.Start: %v", err)
		}
		if err := rtA.Shutdown(ctx); err != nil {
			t.Fatalf("rtA.Shutdown: %v", err)
		}
		// Owned Store & owned lock closed/released; external EventBus stayed open.
		if _, err := rtA.Store().CreateSession(ctx, store.Session{Title: "Closed"}); !errors.Is(err, store.ErrClosed) {
			t.Fatalf("owned Store not closed: %v", err)
		}
		if _, err := extBus.Publish(core.Event{Type: core.EventSessionUpdated, SessionID: "s1"}); err != nil {
			t.Fatalf("external EventBus closed prematurely: %v", err)
		}
		lockA, err := core.AcquireSchedulerLock(homeOwnedStore)
		if err != nil {
			t.Fatalf("owned SchedulerLock not released: %v", err)
		}
		_ = lockA.Release()

		// Reverse mix: external Store + owned EventBus + external Lock (not even started).
		homeExtLock := t.TempDir()
		extStore, err := store.Open(filepath.Join(t.TempDir(), "ext2.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = extStore.Close() })
		extLock, err := core.AcquireSchedulerLock(homeExtLock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = extLock.Release() })

		var capClosed atomic.Bool
		rtB, err := core.New(
			core.WithHome(homeExtLock),
			core.WithStore(extStore),
			core.WithSchedulerLock(extLock),
			core.WithCapability(core.CapabilityRegistration{
				Module: "m",
				Close: func(cbCtx context.Context) error {
					if err := cbCtx.Err(); err != nil {
						return err
					}
					capClosed.Store(true)
					return nil
				},
			}),
		)
		if err != nil {
			t.Fatalf("New(rtB): %v", err)
		}
		// Shut down without calling Start(): external lock must remain held and untouched.
		if err := rtB.Shutdown(ctx); err != nil {
			t.Fatalf("rtB.Shutdown: %v", err)
		}
		if !capClosed.Load() {
			t.Fatal("capability closer did not run")
		}
		if _, err := rtB.Events().Publish(core.Event{Type: core.EventSessionUpdated, SessionID: "s1"}); !errors.Is(err, core.ErrEventBusClosed) {
			t.Fatalf("owned EventBus not closed: %v", err)
		}
		if _, err := extStore.CreateSession(ctx, store.Session{Title: "StillOpen"}); err != nil {
			t.Fatalf("external Store closed prematurely: %v", err)
		}
		if _, err := core.AcquireSchedulerLock(homeExtLock); !errors.Is(err, core.ErrSchedulerLocked) {
			t.Fatalf("external SchedulerLock released prematurely: %v", err)
		}
	})

	t.Run("timeout during Shutdown returns caller ctx error while keeping resources open until cleanup finishes", func(t *testing.T) {
		t.Parallel()
		reaperStarted := make(chan struct{})
		releaseReaper := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-releaseReaper:
			default:
				close(releaseReaper)
			}
		})

		rt, err := core.New(
			core.WithHome(t.TempDir()),
			core.WithSubprocessReaper(func(context.Context) error {
				close(reaperStarted)
				<-releaseReaper
				return nil
			}),
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })

		shortCtx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
		defer cancel()
		if err := rt.Shutdown(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown(shortCtx) = %v, want DeadlineExceeded", err)
		}
		<-reaperStarted
		if _, err := rt.Store().CreateSession(ctx, store.Session{Title: "StillOpen"}); err != nil {
			t.Fatalf("Store closed while reaper still running: %v", err)
		}

		close(releaseReaper)
		if err := rt.Shutdown(ctx); err != nil {
			t.Fatalf("follow-up Shutdown = %v", err)
		}
		if _, err := rt.Store().CreateSession(ctx, store.Session{Title: "Closed"}); !errors.Is(err, store.ErrClosed) {
			t.Fatalf("Store not closed after reaper released: %v", err)
		}
	})
}
