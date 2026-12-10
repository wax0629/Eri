package core

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

// TestForkSessionDeterministicShutdownInterleaving deterministically verifies that:
//  1. First Shutdown(ctx) obeys ctx.DeadlineExceeded while an in-flight ForkSession is blocked,
//     without prematurely closing owned EventBus/Store or running capability closers.
//  2. New operations are rejected immediately once Shutdown begins.
//  3. Once the in-flight ForkSession is released, it commits, publishes EventSessionUpdated,
//     and the background shutdown worker completes cleanup and closes owned EventBus/Store.
func TestForkSessionDeterministicShutdownInterleaving(t *testing.T) {
	t.Parallel()

	var closerRan atomic.Bool
	rt, err := New(
		WithHome(t.TempDir()),
		WithCapability(CapabilityRegistration{
			Module: "ext",
			Close: func(context.Context) error {
				closerRan.Store(true)
				return nil
			},
		}),
	)
	if err != nil {
		t.Fatalf("New() unexpected error: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	ctx := context.Background()
	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "DeterministicSource"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID,
		Role:      model.RoleUser,
		Content:   []model.ContentBlock{testkit.TextBlock("seed")},
	}); err != nil {
		t.Fatal(err)
	}

	sub, err := rt.Events().Subscribe(ctx, SubscribeOptions{BufferSize: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Close() })

	inFork := make(chan struct{})
	releaseFork := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseFork:
		default:
			close(releaseFork)
		}
	})
	rt.beforeForkStore = func() {
		close(inFork)
		<-releaseFork
	}

	type forkResult struct {
		sess store.Session
		err  error
	}
	forkDone := make(chan forkResult, 1)
	go func() {
		forked, forkErr := rt.ForkSession(ctx, ForkRequest{SourceSessionID: sess.ID, UpToSeq: 1})
		forkDone <- forkResult{sess: forked, err: forkErr}
	}()

	// Wait until ForkSession is guaranteed to have registered in opWG.
	<-inFork

	// First Shutdown(shortCtx) must honor its deadline instead of hanging forever.
	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := rt.Shutdown(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first Shutdown(shortCtx) = %v, want %v", err, context.DeadlineExceeded)
	}

	// While in-flight ForkSession is still paused:
	// - new ops must already be rejected,
	// - capability closers must not have run yet,
	// - owned EventBus and Store must remain open.
	if _, err := rt.ForkSession(ctx, ForkRequest{SourceSessionID: sess.ID, UpToSeq: 1}); !errors.Is(err, ErrRuntimeClosed) {
		t.Fatalf("new ForkSession during Shutdown = %v, want %v", err, ErrRuntimeClosed)
	}
	if closerRan.Load() {
		t.Fatal("capability closer ran before in-flight ForkSession finished")
	}
	if _, err := rt.Store().GetSession(ctx, sess.ID); err != nil {
		t.Fatalf("owned Store closed while ForkSession still in flight: %v", err)
	}

	// Start a waiter for full shutdown completion and confirm it does not finish before release.
	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- rt.Shutdown(context.Background())
	}()
	select {
	case err := <-shutdownDone:
		t.Fatalf("Shutdown completed before in-flight ForkSession released (err=%v)", err)
	case <-time.After(20 * time.Millisecond):
	}

	// Release in-flight ForkSession and verify end-to-end commit, event delivery, and cleanup.
	close(releaseFork)

	res := <-forkDone
	if res.err != nil {
		t.Fatalf("in-flight ForkSession failed: %v", res.err)
	}
	if err := <-shutdownDone; err != nil {
		t.Fatalf("Shutdown completion error: %v", err)
	}
	if !closerRan.Load() {
		t.Fatal("capability closer did not run after in-flight ForkSession finished")
	}

	sawEvent := false
	for ev := range sub.Events() {
		if ev.Type == EventSessionUpdated && ev.SessionID == res.sess.ID {
			sawEvent = true
		}
	}
	if !sawEvent {
		t.Fatalf("in-flight ForkSession %s missed EventSessionUpdated before EventBus closed", res.sess.ID)
	}
	if _, err := rt.Events().Publish(Event{Type: EventSessionUpdated, SessionID: "after"}); !errors.Is(err, ErrEventBusClosed) {
		t.Fatalf("owned EventBus not closed after Shutdown completed: %v", err)
	}
	if _, err := rt.Store().GetSession(ctx, sess.ID); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("owned Store not closed after Shutdown completed: %v", err)
	}
}
