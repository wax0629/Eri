package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
)

const testEventTimeout = 5 * time.Second

func mustPublish(tb testing.TB, bus *core.EventBus, ev core.Event) core.Event {
	tb.Helper()
	got, err := bus.Publish(ev)
	if err != nil {
		tb.Fatalf("Publish(%q) error: %v", ev.Type, err)
	}
	return got
}

func mustSubscribe(tb testing.TB, bus *core.EventBus, opts core.SubscribeOptions) *core.Subscription {
	tb.Helper()
	sub, err := bus.Subscribe(context.Background(), opts)
	if err != nil {
		tb.Fatalf("Subscribe(%+v) error: %v", opts, err)
	}
	return sub
}

func mustSubscribeCtx(ctx context.Context, tb testing.TB, bus *core.EventBus, opts core.SubscribeOptions) *core.Subscription {
	tb.Helper()
	sub, err := bus.Subscribe(ctx, opts)
	if err != nil {
		tb.Fatalf("Subscribe(%+v) error: %v", opts, err)
	}
	return sub
}

func readN(tb testing.TB, sub *core.Subscription, n int) []core.Event {
	tb.Helper()
	out := make([]core.Event, 0, n)
	timer := time.NewTimer(testEventTimeout)
	defer timer.Stop()

	for len(out) < n {
		select {
		case ev, ok := <-sub.Events():
			if !ok {
				tb.Fatalf("subscription closed early after %d/%d events", len(out), n)
			}
			out = append(out, ev)
		case <-timer.C:
			tb.Fatalf("timed out waiting for event %d/%d", len(out)+1, n)
		}
	}
	return out
}

func drainToClose(tb testing.TB, sub *core.Subscription) []core.Event {
	tb.Helper()
	var out []core.Event
	timer := time.NewTimer(testEventTimeout)
	defer timer.Stop()

	for {
		select {
		case ev, ok := <-sub.Events():
			if !ok {
				return out
			}
			out = append(out, ev)
		case <-timer.C:
			tb.Fatalf("timed out waiting for subscription channel to close (received %d events)", len(out))
		}
	}
}

func assertSingleResyncFrame(tb testing.TB, sub *core.Subscription, wantReason core.ResyncReason, wantAfter, wantLatest, wantOldest uint64) core.Event {
	tb.Helper()
	events := drainToClose(tb, sub)
	if len(events) != 1 {
		tb.Fatalf("expected exactly 1 resync_required frame before close, got %d: %+v", len(events), events)
	}
	ev := events[0]
	if ev.Type != core.EventResyncRequired || ev.Seq != 0 || ev.Resync == nil || ev.InstanceID == "" || ev.Resync.CurrentInstanceID != ev.InstanceID {
		tb.Fatalf("unexpected resync frame: %+v", ev)
	}
	if ev.Resync.Reason != wantReason ||
		ev.Resync.RequestedAfterSeq != wantAfter ||
		ev.Resync.LatestSeq != wantLatest ||
		ev.Resync.OldestBufferedSeq != wantOldest {
		tb.Fatalf("resync payload = %+v, want reason=%q after=%d latest=%d oldest=%d",
			*ev.Resync, wantReason, wantAfter, wantLatest, wantOldest)
	}
	return ev
}

func assertSeqValues(tb testing.TB, events []core.Event, want []uint64) {
	tb.Helper()
	if len(events) != len(want) {
		got := make([]uint64, len(events))
		for i, ev := range events {
			got[i] = ev.Seq
		}
		tb.Fatalf("event count = %d (seqs=%v), want %d (seqs=%v)", len(events), got, len(want), want)
	}
	for i, ev := range events {
		if ev.Seq != want[i] {
			tb.Fatalf("event[%d].Seq = %d, want %d", i, ev.Seq, want[i])
		}
	}
}

func waitForGoroutines(tb testing.TB, maxAllowed int) {
	tb.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > maxAllowed && time.Now().Before(deadline) {
		runtime.Gosched()
		time.Sleep(5 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > maxAllowed {
		tb.Fatalf("goroutine count = %d, want <= %d", got, maxAllowed)
	}
}

func TestEventEnumsAndJSONRoundtrip(t *testing.T) {
	t.Parallel()

	validTypes := []core.EventType{
		core.EventSessionUpdated, core.EventInboxUpdated, core.EventRunStarted,
		core.EventRunStepStarted, core.EventStreamEvent, core.EventMessageAppended,
		core.EventActionUpdated, core.EventRunFinished, core.EventResyncRequired,
	}
	for _, et := range validTypes {
		if !et.IsValid() {
			t.Errorf("EventType(%q).IsValid() = false, want true", et)
		}
	}
	for _, bad := range []core.EventType{"", "unknown", "RUN.STARTED"} {
		if bad.IsValid() {
			t.Errorf("EventType(%q).IsValid() = true, want false", bad)
		}
	}

	validReasons := []core.ResyncReason{
		core.ResyncReasonCursorEvicted, core.ResyncReasonFutureCursor, core.ResyncReasonSlowConsumer,
	}
	for _, r := range validReasons {
		if !r.IsValid() {
			t.Errorf("ResyncReason(%q).IsValid() = false, want true", r)
		}
	}
	for _, bad := range []core.ResyncReason{"", "evicted", "SLOW_CONSUMER"} {
		if bad.IsValid() {
			t.Errorf("ResyncReason(%q).IsValid() = true, want false", bad)
		}
	}

	ts := time.Date(2026, 12, 10, 9, 30, 0, 0, time.UTC)
	events := []core.Event{
		{
			Seq:       1,
			Type:      core.EventStreamEvent,
			Timestamp: ts,
			SessionID: "sess_1",
			RunID:     "run_1",
			StepNo:    2,
			Stream: &model.StreamEvent{
				Type:      model.StreamEventToolUseEnd,
				ToolUseID: "call_1",
				ToolName:  "read",
				ToolInput: json.RawMessage(`{"path":"pkg/core/events.go"}`),
				Usage:     &model.Usage{UncachedInputTokens: 120, OutputTokens: 35},
			},
		},
		{
			Seq:       0,
			Type:      core.EventResyncRequired,
			Timestamp: ts,
			SessionID: "sess_1",
			Resync: &core.ResyncPayload{
				Reason:            core.ResyncReasonCursorEvicted,
				RequestedAfterSeq: 5,
				LatestSeq:         5000,
				OldestBufferedSeq: 905,
			},
		},
		{
			Seq:       2,
			Type:      core.EventActionUpdated,
			Timestamp: ts,
			SessionID: "sess_1",
			RunID:     "run_1",
			StepNo:    1,
			Data:      json.RawMessage(`{"action_id":"act_1","state":"ACCEPTED"}`),
		},
	}
	for _, ev := range events {
		testkit.AssertJSONRoundtrip(t, ev)
	}

	resyncCopy := events[1].Clone()
	resyncCopy.Resync.Reason = core.ResyncReasonSlowConsumer
	if events[1].Resync.Reason != core.ResyncReasonCursorEvicted {
		t.Fatalf("Clone mutated original ResyncPayload: got %q", events[1].Resync.Reason)
	}
}

func TestEventBusOptionsAndPublishValidation(t *testing.T) {
	t.Parallel()

	t.Run("non-positive options fall back to defaults", func(t *testing.T) {
		t.Parallel()

		bus := core.NewEventBus(
			nil,
			core.WithRingCapacity(0),
			core.WithRingCapacity(-10),
			core.WithSubscriberBuffer(0),
			core.WithSubscriberBuffer(-5),
			core.WithEventClock(nil),
		)
		t.Cleanup(func() { _ = bus.Close() })

		// DefaultSubscriberBuffer (256): 256 unread publishes fit cleanly; 257th triggers slow_consumer.
		slowSub := mustSubscribe(t, bus, core.SubscribeOptions{})
		for i := range core.DefaultSubscriberBuffer {
			ev := mustPublish(t, bus, core.Event{Type: core.EventInboxUpdated, SessionID: "s1", StepNo: i + 1})
			if ev.Seq != uint64(i+1) {
				t.Fatalf("Seq = %d, want %d", ev.Seq, i+1)
			}
			if ev.Timestamp.Location() != time.UTC || ev.Timestamp.IsZero() {
				t.Fatalf("unexpected Timestamp %v", ev.Timestamp)
			}
		}
		for i := core.DefaultSubscriberBuffer; i < core.DefaultRingCapacity; i++ {
			mustPublish(t, bus, core.Event{Type: core.EventInboxUpdated, SessionID: "s1", StepNo: i + 1})
		}
		assertSingleResyncFrame(t, slowSub, core.ResyncReasonSlowConsumer, 0, uint64(core.DefaultSubscriberBuffer+1), 1)

		// DefaultRingCapacity (4096): after_seq=0 replays 1..4096 before 4097th evicts seq=1.
		catchup := mustSubscribe(t, bus, core.SubscribeOptions{AfterSeq: testkit.Ptr[uint64](0), BufferSize: 8})
		got := readN(t, catchup, core.DefaultRingCapacity)
		if got[0].Seq != 1 || got[len(got)-1].Seq != core.DefaultRingCapacity {
			t.Fatalf("replay bounds = [%d..%d], want [1..%d]", got[0].Seq, got[len(got)-1].Seq, core.DefaultRingCapacity)
		}
		_ = catchup.Close()

		mustPublish(t, bus, core.Event{Type: core.EventInboxUpdated, SessionID: "s1"})
		evicted := mustSubscribe(t, bus, core.SubscribeOptions{AfterSeq: testkit.Ptr[uint64](0)})
		assertSingleResyncFrame(t, evicted, core.ResyncReasonCursorEvicted, 0, uint64(core.DefaultRingCapacity+1), 2)
	})

	t.Run("rejects poison JSON and reserved resync payload without advancing seq", func(t *testing.T) {
		t.Parallel()

		fixed := time.Date(2026, 12, 10, 18, 0, 0, 0, time.FixedZone("UTC+8", 8*3600))
		bus := core.NewEventBus(core.WithRingCapacity(8), core.WithEventClock(func() time.Time { return fixed }))
		t.Cleanup(func() { _ = bus.Close() })

		// Publish 2 valid events (including empty non-nil RawMessage normalized to nil).
		mustPublish(t, bus, core.Event{
			Type:      core.EventRunStarted,
			SessionID: "s1",
			Data:      json.RawMessage{},
		})
		mustPublish(t, bus, core.Event{
			Type:      core.EventStreamEvent,
			SessionID: "s1",
			Stream:    &model.StreamEvent{Type: model.StreamEventToolUseStart, ToolInput: json.RawMessage{}},
		})
		if bus.SnapshotSeq() != 2 {
			t.Fatalf("SnapshotSeq = %d, want 2", bus.SnapshotSeq())
		}

		for _, badType := range []core.EventType{"", "bogus", core.EventResyncRequired} {
			if _, err := bus.Publish(core.Event{Type: badType}); !errors.Is(err, core.ErrInvalidEventType) {
				t.Fatalf("Publish(%q) err = %v, want %v", badType, err, core.ErrInvalidEventType)
			}
		}

		badPayloads := []core.Event{
			{Type: core.EventActionUpdated, Data: json.RawMessage("{bad")},
			{Type: core.EventActionUpdated, Data: json.RawMessage("   ")},
			{
				Type:   core.EventStreamEvent,
				Stream: &model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolInput: json.RawMessage("{bad")},
			},
			{
				Type:   core.EventRunStarted,
				Resync: &core.ResyncPayload{Reason: core.ResyncReasonCursorEvicted},
			},
		}
		for i, ev := range badPayloads {
			if _, err := bus.Publish(ev); !errors.Is(err, core.ErrInvalidEventPayload) {
				t.Fatalf("badPayloads[%d] err = %v, want %v", i, err, core.ErrInvalidEventPayload)
			}
		}
		if bus.SnapshotSeq() != 2 {
			t.Fatalf("SnapshotSeq changed after rejected publishes: %d", bus.SnapshotSeq())
		}

		// Ring remains clean and every replayed event marshals to JSON cleanly.
		replaySub := mustSubscribe(t, bus, core.SubscribeOptions{AfterSeq: testkit.Ptr[uint64](0)})
		defer func() { _ = replaySub.Close() }()
		for _, ev := range readN(t, replaySub, 2) {
			if _, err := json.Marshal(ev); err != nil {
				t.Fatalf("json.Marshal(seq=%d) failed: %v", ev.Seq, err)
			}
		}

		// Immediate resync_required frame has strictly 1 event and uses UTC clock.
		futureSub := mustSubscribe(t, bus, core.SubscribeOptions{AfterSeq: testkit.Ptr[uint64](99)})
		resyncEv := assertSingleResyncFrame(t, futureSub, core.ResyncReasonFutureCursor, 99, 2, 1)
		if !resyncEv.Timestamp.Equal(fixed.UTC()) || resyncEv.Timestamp.Location() != time.UTC {
			t.Fatalf("resync Timestamp = %v (%v), want %v", resyncEv.Timestamp, resyncEv.Timestamp.Location(), fixed.UTC())
		}
	})

	t.Run("clock normalization and end-to-end deep-copy isolation across subscribers and replays", func(t *testing.T) {
		t.Parallel()

		fixed := time.Date(2026, 12, 10, 18, 0, 0, 0, time.FixedZone("UTC+8", 8*3600))
		bus := core.NewEventBus(core.WithRingCapacity(8), core.WithEventClock(func() time.Time { return fixed }))
		t.Cleanup(func() { _ = bus.Close() })

		sub1 := mustSubscribe(t, bus, core.SubscribeOptions{})
		defer func() { _ = sub1.Close() }()
		sub2 := mustSubscribe(t, bus, core.SubscribeOptions{})
		defer func() { _ = sub2.Close() }()

		input := core.Event{
			Seq:       999, // must be overwritten by EventBus
			Type:      core.EventStreamEvent,
			SessionID: "sess_iso",
			Stream: &model.StreamEvent{
				Type:      model.StreamEventToolUseEnd,
				ToolInput: json.RawMessage(`{"k":"v1"}`),
				Usage:     &model.Usage{UncachedInputTokens: 42, OutputTokens: 7},
			},
			Data: json.RawMessage(`{"flag":true}`),
		}
		published := mustPublish(t, bus, input)
		if published.Seq != 1 || bus.SnapshotSeq() != 1 {
			t.Fatalf("published.Seq=%d SnapshotSeq=%d, want 1", published.Seq, bus.SnapshotSeq())
		}
		if !published.Timestamp.Equal(fixed.UTC()) || published.Timestamp.Location() != time.UTC {
			t.Fatalf("published.Timestamp = %v (%v), want %v", published.Timestamp, published.Timestamp.Location(), fixed.UTC())
		}

		// Mutate caller input and Publish return value.
		input.Stream.ToolInput[2] = 'A'
		input.Stream.Usage.UncachedInputTokens = 1111
		input.Data[2] = 'B'
		published.Stream.ToolInput[2] = 'C'
		published.Data[2] = 'D'

		assertIntact := func(label string, ev core.Event) {
			t.Helper()
			if string(ev.Stream.ToolInput) != `{"k":"v1"}` ||
				ev.Stream.Usage.UncachedInputTokens != 42 ||
				ev.Stream.Usage.OutputTokens != 7 ||
				string(ev.Data) != `{"flag":true}` {
				t.Fatalf("%s observed mutated payload: %+v (stream=%+v)", label, ev, ev.Stream)
			}
		}

		// Consumer 1 mutates its delivered event in-place; consumer 2 and replays must remain unaffected.
		evSub1 := readN(t, sub1, 1)[0]
		assertIntact("sub1", evSub1)
		evSub1.Stream.ToolInput[2] = 'X'
		evSub1.Stream.Usage.OutputTokens = 999
		evSub1.Data[2] = 'Y'

		evSub2 := readN(t, sub2, 1)[0]
		assertIntact("sub2", evSub2)

		// Replay consumer 1 mutates its replayed event in-place; replay consumer 2 must remain unaffected.
		replay1 := mustSubscribe(t, bus, core.SubscribeOptions{AfterSeq: testkit.Ptr[uint64](0)})
		defer func() { _ = replay1.Close() }()
		evRep1 := readN(t, replay1, 1)[0]
		assertIntact("replay1", evRep1)
		evRep1.Stream.ToolInput[2] = 'M'
		evRep1.Stream.Usage.OutputTokens = 888
		evRep1.Data[2] = 'N'

		replay2 := mustSubscribe(t, bus, core.SubscribeOptions{AfterSeq: testkit.Ptr[uint64](0)})
		defer func() { _ = replay2.Close() }()
		evRep2 := readN(t, replay2, 1)[0]
		assertIntact("replay2", evRep2)

		// Explicit non-UTC timestamp is normalized to UTC.
		explicitTS := time.Date(2026, 12, 10, 20, 0, 0, 0, time.FixedZone("UTC+2", 2*3600))
		ev2 := mustPublish(t, bus, core.Event{Type: core.EventRunStarted, Timestamp: explicitTS, SessionID: "sess_iso"})
		if ev2.Seq != 2 || ev2.Timestamp.Location() != time.UTC || !ev2.Timestamp.Equal(explicitTS.UTC()) {
			t.Fatalf("explicit timestamp normalization failed: %+v", ev2)
		}
	})
}

func TestEventBusAfterSeqBranches(t *testing.T) {
	t.Parallel()

	t.Run("empty bus zero cursor catches live events", func(t *testing.T) {
		t.Parallel()
		bus := core.NewEventBus(core.WithRingCapacity(4))
		t.Cleanup(func() { _ = bus.Close() })

		sub := mustSubscribe(t, bus, core.SubscribeOptions{AfterSeq: testkit.Ptr[uint64](0)})
		defer func() { _ = sub.Close() }()

		mustPublish(t, bus, core.Event{Type: core.EventRunStarted, SessionID: "s1"})
		mustPublish(t, bus, core.Event{Type: core.EventRunFinished, SessionID: "s1"})
		assertSeqValues(t, readN(t, sub, 2), []uint64{1, 2})
	})

	t.Run("all four AfterSeq branches on populated ring", func(t *testing.T) {
		t.Parallel()
		bus := core.NewEventBus(core.WithRingCapacity(4), core.WithSubscriberBuffer(4))
		t.Cleanup(func() { _ = bus.Close() })

		// Publish 6 events with cap=4 => ring retains [3, 4, 5, 6] (oldest=3, latest=6).
		for range 6 {
			mustPublish(t, bus, core.Event{Type: core.EventMessageAppended, SessionID: "s1"})
		}

		subNil := mustSubscribe(t, bus, core.SubscribeOptions{AfterSeq: nil})
		defer func() { _ = subNil.Close() }()

		subExact := mustSubscribe(t, bus, core.SubscribeOptions{AfterSeq: testkit.Ptr[uint64](6)})
		defer func() { _ = subExact.Close() }()

		subBoundary := mustSubscribe(t, bus, core.SubscribeOptions{AfterSeq: testkit.Ptr[uint64](2)})
		defer func() { _ = subBoundary.Close() }()

		subEvicted1 := mustSubscribe(t, bus, core.SubscribeOptions{AfterSeq: testkit.Ptr[uint64](1)})
		assertSingleResyncFrame(t, subEvicted1, core.ResyncReasonCursorEvicted, 1, 6, 3)

		subEvicted0 := mustSubscribe(t, bus, core.SubscribeOptions{AfterSeq: testkit.Ptr[uint64](0)})
		assertSingleResyncFrame(t, subEvicted0, core.ResyncReasonCursorEvicted, 0, 6, 3)

		subFuture := mustSubscribe(t, bus, core.SubscribeOptions{AfterSeq: testkit.Ptr[uint64](99)})
		assertSingleResyncFrame(t, subFuture, core.ResyncReasonFutureCursor, 99, 6, 3)

		mustPublish(t, bus, core.Event{Type: core.EventMessageAppended, SessionID: "s1"})
		mustPublish(t, bus, core.Event{Type: core.EventRunFinished, SessionID: "s1"})

		assertSeqValues(t, readN(t, subNil, 2), []uint64{7, 8})
		assertSeqValues(t, readN(t, subExact, 2), []uint64{7, 8})
		assertSeqValues(t, readN(t, subBoundary, 6), []uint64{3, 4, 5, 6, 7, 8})
	})

	t.Run("replay larger than subscriber buffer succeeds without false slow_consumer", func(t *testing.T) {
		t.Parallel()
		bus := core.NewEventBus(core.WithRingCapacity(64), core.WithSubscriberBuffer(4))
		t.Cleanup(func() { _ = bus.Close() })

		for range 20 {
			mustPublish(t, bus, core.Event{Type: core.EventStreamEvent, SessionID: "s1"})
		}

		sub := mustSubscribe(t, bus, core.SubscribeOptions{AfterSeq: testkit.Ptr[uint64](0)})
		defer func() { _ = sub.Close() }()

		want := make([]uint64, 20)
		for i := range want {
			want[i] = uint64(i + 1)
		}
		assertSeqValues(t, readN(t, sub, 20), want)

		// After replay drains and hands off to direct mode, live events still arrive seamlessly.
		mustPublish(t, bus, core.Event{Type: core.EventRunFinished, SessionID: "s1"})
		assertSeqValues(t, readN(t, sub, 1), []uint64{21})
	})
}

func TestEventBusConcurrentReplayToLiveTransition(t *testing.T) {
	t.Parallel()

	const (
		preSeeded   = 50
		publishers  = 5
		perPub      = 110
		totalEvents = preSeeded + publishers*perPub
		subscribers = 12
	)
	// Buffer >= publishers*perPub (550) so heavy CI scheduling never causes a spurious slow_consumer drop.
	bus := core.NewEventBus(core.WithRingCapacity(2048), core.WithSubscriberBuffer(publishers*perPub+64))
	t.Cleanup(func() { _ = bus.Close() })

	for range preSeeded {
		mustPublish(t, bus, core.Event{Type: core.EventStreamEvent, SessionID: "s_concurrent", StepNo: 1})
	}

	var pubWG sync.WaitGroup
	startCh := make(chan struct{})
	for p := range publishers {
		pubWG.Add(1)
		go func(pid int) {
			defer pubWG.Done()
			<-startCh
			for i := range perPub {
				mustPublish(t, bus, core.Event{
					Type:      core.EventStreamEvent,
					SessionID: "s_concurrent",
					StepNo:    pid*1000 + i + 1,
				})
			}
		}(p)
	}

	type subRun struct {
		sub      *core.Subscription
		afterSeq uint64
	}
	runs := make([]subRun, subscribers)
	var subWG sync.WaitGroup
	errCh := make(chan error, subscribers)

	close(startCh)
	for s := range subscribers {
		after := bus.SnapshotSeq()
		if s%2 == 0 {
			after = 0
		} else if after > 10 {
			after -= 10
		}
		sub := mustSubscribe(t, bus, core.SubscribeOptions{AfterSeq: testkit.Ptr(after)})
		runs[s] = subRun{sub: sub, afterSeq: after}

		subWG.Add(1)
		go func(sr subRun) {
			defer subWG.Done()
			defer func() { _ = sr.sub.Close() }()

			wantCount := totalEvents - int(sr.afterSeq)
			got := readN(t, sr.sub, wantCount)
			expectedSeq := sr.afterSeq + 1
			for _, ev := range got {
				if ev.Seq != expectedSeq {
					errCh <- fmt.Errorf("afterSeq=%d got Seq=%d, want %d", sr.afterSeq, ev.Seq, expectedSeq)
					return
				}
				expectedSeq++
			}
		}(runs[s])
	}

	pubWG.Wait()
	subWG.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestEventBus50ConcurrentSessionsAndSlowConsumerIsolation(t *testing.T) {
	t.Parallel()

	const (
		numSessions      = 50
		eventsPerSession = 25
		totalEvents      = numSessions * eventsPerSession
	)
	bus := core.NewEventBus(core.WithRingCapacity(4096), core.WithSubscriberBuffer(512))
	t.Cleanup(func() { _ = bus.Close() })

	// 1 slow consumer that never reads Events() during the entire concurrent burst.
	slowSub := mustSubscribe(t, bus, core.SubscribeOptions{BufferSize: 8})

	// 50 normal consumers (each subscribed to its own session) reading concurrently.
	var consumerWG sync.WaitGroup
	consumerErrs := make(chan error, numSessions)
	for i := range numSessions {
		sid := fmt.Sprintf("sess-%02d", i)
		sub := mustSubscribe(t, bus, core.SubscribeOptions{
			SessionID:  sid,
			BufferSize: 128,
		})
		consumerWG.Add(1)
		go func(sessionID string, s *core.Subscription) {
			defer consumerWG.Done()
			defer func() { _ = s.Close() }()

			got := readN(t, s, eventsPerSession)
			var prev uint64
			for idx, ev := range got {
				if ev.SessionID != sessionID {
					consumerErrs <- fmt.Errorf("%s received event for %s", sessionID, ev.SessionID)
					return
				}
				if ev.Seq <= prev {
					consumerErrs <- fmt.Errorf("%s non-monotonic seq %d after %d", sessionID, ev.Seq, prev)
					return
				}
				if ev.StepNo != idx+1 {
					consumerErrs <- fmt.Errorf("%s step_no = %d, want %d", sessionID, ev.StepNo, idx+1)
					return
				}
				prev = ev.Seq
			}
		}(sid, sub)
	}

	// Publish concurrently from 50 session publishers while slowSub blocks completely.
	pubDone := make(chan struct{})
	go func() {
		var pubWG sync.WaitGroup
		for i := range numSessions {
			pubWG.Add(1)
			go func(sessionID string) {
				defer pubWG.Done()
				for step := 1; step <= eventsPerSession; step++ {
					mustPublish(t, bus, core.Event{
						Type:      core.EventRunStepStarted,
						SessionID: sessionID,
						StepNo:    step,
					})
				}
			}(fmt.Sprintf("sess-%02d", i))
		}
		pubWG.Wait()
		close(pubDone)
	}()

	select {
	case <-pubDone:
	case <-time.After(testEventTimeout):
		t.Fatal("Publish blocked due to slow consumer")
	}

	consumerWG.Wait()
	close(consumerErrs)
	for err := range consumerErrs {
		t.Fatal(err)
	}

	if bus.SnapshotSeq() != totalEvents {
		t.Fatalf("SnapshotSeq = %d, want %d", bus.SnapshotSeq(), totalEvents)
	}

	// Slow consumer must receive exactly 1 resync_required(slow_consumer) triggered at overflow (BufferSize+1 == 9).
	assertSingleResyncFrame(t, slowSub, core.ResyncReasonSlowConsumer, 0, 9, 1)
}

func TestEventBusSlowConsumerBoundariesAndBufferSizeOneInterleaving(t *testing.T) {
	t.Parallel()

	t.Run("exact BufferSize unread boundary", func(t *testing.T) {
		t.Parallel()
		bus := core.NewEventBus(core.WithRingCapacity(32))
		t.Cleanup(func() { _ = bus.Close() })

		// Exactly BufferSize (4) unread publishes must succeed once consumer starts draining.
		subOK := mustSubscribe(t, bus, core.SubscribeOptions{BufferSize: 4})
		defer func() { _ = subOK.Close() }()
		for range 4 {
			mustPublish(t, bus, core.Event{Type: core.EventInboxUpdated, SessionID: "s1"})
		}
		assertSeqValues(t, readN(t, subOK, 4), []uint64{1, 2, 3, 4})

		// BufferSize + 1 (5) unread publishes triggers slow_consumer on the 5th event.
		subSlow := mustSubscribe(t, bus, core.SubscribeOptions{
			AfterSeq:   testkit.Ptr[uint64](4),
			BufferSize: 4,
		})
		for range 5 {
			mustPublish(t, bus, core.Event{Type: core.EventInboxUpdated, SessionID: "s1"})
		}
		ev := assertSingleResyncFrame(t, subSlow, core.ResyncReasonSlowConsumer, 4, 9, 1)
		if ev.InstanceID != bus.InstanceID() || ev.Resync.CurrentInstanceID != bus.InstanceID() {
			t.Fatalf("slow_consumer instance mismatch: ev=%+v want=%q", ev, bus.InstanceID())
		}
	})

	t.Run("BufferSize=1 receive then immediate publish never false-overflows", func(t *testing.T) {
		t.Parallel()
		bus := core.NewEventBus(core.WithRingCapacity(64))
		t.Cleanup(func() { _ = bus.Close() })

		// Direct mode: receive e_i then immediately publish e_{i+1} with BufferSize=1.
		subDirect := mustSubscribe(t, bus, core.SubscribeOptions{BufferSize: 1})
		defer func() { _ = subDirect.Close() }()
		for i := 1; i <= 100; i++ {
			mustPublish(t, bus, core.Event{Type: core.EventStreamEvent, SessionID: "s1", StepNo: i})
			got := readN(t, subDirect, 1)[0]
			if got.Seq != uint64(i) {
				t.Fatalf("direct seq = %d, want %d", got.Seq, i)
			}
		}

		// Replay-to-direct handoff with BufferSize=1.
		subReplay := mustSubscribe(t, bus, core.SubscribeOptions{
			AfterSeq:   testkit.Ptr[uint64](98),
			BufferSize: 1,
		})
		defer func() { _ = subReplay.Close() }()
		assertSeqValues(t, readN(t, subReplay, 2), []uint64{99, 100})
		for i := 101; i <= 150; i++ {
			mustPublish(t, bus, core.Event{Type: core.EventStreamEvent, SessionID: "s1", StepNo: i})
			got := readN(t, subReplay, 1)[0]
			if got.Seq != uint64(i) {
				t.Fatalf("replay-handoff seq = %d, want %d", got.Seq, i)
			}
		}
	})

	t.Run("SessionID filtered backlog during replay overflows to single slow_consumer frame", func(t *testing.T) {
		t.Parallel()
		fixed := time.Date(2026, 12, 10, 19, 15, 0, 0, time.FixedZone("UTC+8", 8*3600))
		bus := core.NewEventBus(core.WithRingCapacity(64), core.WithEventClock(func() time.Time { return fixed }))
		t.Cleanup(func() { _ = bus.Close() })

		// Pre-publish 5 sess-a events so replay holds 5 items while BufferSize=2.
		for step := 1; step <= 5; step++ {
			mustPublish(t, bus, core.Event{Type: core.EventRunStepStarted, SessionID: "sess-a", StepNo: step})
		}
		sub := mustSubscribe(t, bus, core.SubscribeOptions{
			AfterSeq:   testkit.Ptr[uint64](0),
			SessionID:  "sess-a",
			BufferSize: 2,
		})

		// 10 sess-b events must NOT affect sess-a's buffer.
		for range 10 {
			mustPublish(t, bus, core.Event{Type: core.EventStreamEvent, SessionID: "sess-b"})
		}
		// 3 unread sess-a live events while pump is stalled on full s.out overflow s.live (BufferSize=2).
		for step := 6; step <= 8; step++ {
			mustPublish(t, bus, core.Event{Type: core.EventRunStepStarted, SessionID: "sess-a", StepNo: step})
		}

		// Backlogged replay frames (Seq 2..5) must be cleared without leaking; at most the single
		// pre-buffered out slot (Seq 1) could be read if drainToClose raced pump's drain, followed by resync.
		events := drainToClose(t, sub)
		if len(events) == 0 || len(events) > 2 {
			t.Fatalf("expected 1..2 frames (at most 1 pre-buffered + resync_required), got %d: %+v", len(events), events)
		}
		if len(events) == 2 && events[0].Seq != 1 {
			t.Fatalf("unexpected non-resync frame leaked from backlog: %+v", events[0])
		}
		ev := events[len(events)-1]
		if ev.Type != core.EventResyncRequired || ev.Seq != 0 || ev.Resync == nil ||
			ev.Resync.Reason != core.ResyncReasonSlowConsumer ||
			ev.Resync.RequestedAfterSeq != 0 || ev.Resync.LatestSeq != 18 || ev.Resync.OldestBufferedSeq != 1 {
			t.Fatalf("unexpected terminal resync frame: %+v", ev)
		}
		if ev.SessionID != "sess-a" {
			t.Fatalf("resync SessionID = %q, want sess-a", ev.SessionID)
		}
		if !ev.Timestamp.Equal(fixed.UTC()) || ev.Timestamp.Location() != time.UTC {
			t.Fatalf("resync Timestamp = %v (%v), want %v", ev.Timestamp, ev.Timestamp.Location(), fixed.UTC())
		}
	})
}

func TestEventBusSessionFiltering(t *testing.T) {
	t.Parallel()

	t.Run("filters replay and live stream without overflowing on other sessions", func(t *testing.T) {
		t.Parallel()
		bus := core.NewEventBus(core.WithRingCapacity(64))
		t.Cleanup(func() { _ = bus.Close() })

		mustPublish(t, bus, core.Event{Type: core.EventRunStarted, SessionID: "sess-a"})     // 1
		mustPublish(t, bus, core.Event{Type: core.EventRunStarted, SessionID: "sess-b"})     // 2
		mustPublish(t, bus, core.Event{Type: core.EventRunStepStarted, SessionID: "sess-a"}) // 3

		subA := mustSubscribe(t, bus, core.SubscribeOptions{
			AfterSeq:   testkit.Ptr[uint64](0),
			SessionID:  "sess-a",
			BufferSize: 2,
		})
		defer func() { _ = subA.Close() }()

		for range 10 {
			mustPublish(t, bus, core.Event{Type: core.EventStreamEvent, SessionID: "sess-b"})
		}
		mustPublish(t, bus, core.Event{Type: core.EventRunFinished, SessionID: "sess-a"}) // 14

		got := readN(t, subA, 3)
		assertSeqValues(t, got, []uint64{1, 3, 14})
		for _, ev := range got {
			if ev.SessionID != "sess-a" {
				t.Fatalf("unexpected session %q in sess-a stream", ev.SessionID)
			}
		}
	})

	t.Run("zero-match session replay seamlessly enters live stream", func(t *testing.T) {
		t.Parallel()
		bus := core.NewEventBus(core.WithRingCapacity(16))
		t.Cleanup(func() { _ = bus.Close() })

		for range 10 {
			mustPublish(t, bus, core.Event{Type: core.EventStreamEvent, SessionID: "sess-b"})
		}
		subA := mustSubscribe(t, bus, core.SubscribeOptions{
			AfterSeq:  testkit.Ptr[uint64](0),
			SessionID: "sess-a",
		})
		defer func() { _ = subA.Close() }()

		mustPublish(t, bus, core.Event{Type: core.EventRunStarted, SessionID: "sess-a"}) // 11
		assertSeqValues(t, readN(t, subA, 1), []uint64{11})
	})

	t.Run("cursor validity still uses global seq when SessionID is set", func(t *testing.T) {
		t.Parallel()
		bus := core.NewEventBus(core.WithRingCapacity(2))
		t.Cleanup(func() { _ = bus.Close() })

		mustPublish(t, bus, core.Event{Type: core.EventRunStarted, SessionID: "sess-a"})  // 1 (evicted)
		mustPublish(t, bus, core.Event{Type: core.EventRunStarted, SessionID: "sess-b"})  // 2
		mustPublish(t, bus, core.Event{Type: core.EventRunFinished, SessionID: "sess-b"}) // 3

		sub := mustSubscribe(t, bus, core.SubscribeOptions{
			AfterSeq:  testkit.Ptr[uint64](0),
			SessionID: "sess-a",
		})
		ev := assertSingleResyncFrame(t, sub, core.ResyncReasonCursorEvicted, 0, 3, 2)
		if ev.SessionID != "sess-a" {
			t.Fatalf("resync SessionID = %q, want sess-a", ev.SessionID)
		}
	})
}

func TestEventBusContextCancelAbandonedSlowAndCloseBarrier(t *testing.T) {
	// Sequential so runtime.NumGoroutine baseline cannot race with parallel tests.
	baseline := runtime.NumGoroutine()

	bus := core.NewEventBus(core.WithRingCapacity(64), core.WithSubscriberBuffer(4))

	// Already-canceled context returns ctx.Err() without leaking.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := bus.Subscribe(canceledCtx, core.SubscribeOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Subscribe(canceled ctx) err = %v, want context.Canceled", err)
	}

	// Abandoned slow consumers (both direct and replay-pumping) using context.Background() must
	// terminate immediately on overflow without waiting for reads, Close(), or EventBus.Close().
	for range 5 {
		mustPublish(t, bus, core.Event{Type: core.EventStreamEvent, SessionID: "s_abandoned"})
	}
	abandonedDirect := mustSubscribe(t, bus, core.SubscribeOptions{BufferSize: 2})
	abandonedReplay := mustSubscribe(t, bus, core.SubscribeOptions{
		AfterSeq:   testkit.Ptr[uint64](0),
		BufferSize: 2,
	})
	for range 4 {
		mustPublish(t, bus, core.Event{Type: core.EventStreamEvent, SessionID: "s_abandoned"})
	}
	// Even BEFORE reading either channel or closing bus, all pump goroutines must have exited.
	waitForGoroutines(t, baseline)
	assertSingleResyncFrame(t, abandonedDirect, core.ResyncReasonSlowConsumer, 0, 8, 1)
	assertSingleResyncFrame(t, abandonedReplay, core.ResyncReasonSlowConsumer, 0, 8, 1)

	// Active subscription canceled mid-stream while unread closes channel cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	subCtx := mustSubscribeCtx(ctx, t, bus, core.SubscribeOptions{})
	mustPublish(t, bus, core.Event{Type: core.EventRunStarted, SessionID: "s1"})
	cancel()
	if got := drainToClose(t, subCtx); len(got) > 1 {
		t.Fatalf("expected at most 1 pre-cancel event before closure, got %d", len(got))
	}
	if err := subCtx.Close(); err != nil {
		t.Fatalf("subCtx.Close() error: %v", err)
	}
	if err := subCtx.Close(); err != nil {
		t.Fatalf("second subCtx.Close() error: %v", err)
	}

	// One-shot resync subscription Close() is idempotent.
	resyncSub := mustSubscribe(t, bus, core.SubscribeOptions{AfterSeq: testkit.Ptr[uint64](999)})
	if err := resyncSub.Close(); err != nil {
		t.Fatalf("resyncSub.Close() error: %v", err)
	}

	// Race concurrent ctx cancel + Subscription.Close against EventBus.Close; Close must act as a strict barrier.
	const racingSubs = 20
	subs := make([]*core.Subscription, racingSubs)
	cancels := make([]context.CancelFunc, racingSubs)
	for i := range racingSubs {
		c, fn := context.WithCancel(context.Background())
		cancels[i] = fn
		opts := core.SubscribeOptions{BufferSize: 2}
		if i%2 == 0 {
			opts.AfterSeq = testkit.Ptr[uint64](0) // triggers replay pump
		}
		subs[i] = mustSubscribeCtx(c, t, bus, opts)
	}

	var raceWG sync.WaitGroup
	start := make(chan struct{})
	for i := range racingSubs {
		raceWG.Add(1)
		go func(idx int) {
			defer raceWG.Done()
			<-start
			switch idx % 3 {
			case 0:
				cancels[idx]()
			case 1:
				_ = subs[idx].Close()
			}
		}(i)
	}
	for range 4 {
		raceWG.Add(1)
		go func() {
			defer raceWG.Done()
			<-start
			if err := bus.Close(); err != nil {
				t.Errorf("bus.Close() error: %v", err)
			}
		}()
	}
	close(start)
	raceWG.Wait()

	// After EventBus.Close returns, every subscription's Events() channel must already be closed.
	for i, s := range subs {
		cancels[i]()
		_ = drainToClose(t, s)
	}

	// Subsequent Publish and Subscribe fail with ErrEventBusClosed.
	if _, err := bus.Publish(core.Event{Type: core.EventRunStarted}); !errors.Is(err, core.ErrEventBusClosed) {
		t.Fatalf("Publish after Close err = %v, want %v", err, core.ErrEventBusClosed)
	}
	if _, err := bus.Subscribe(context.Background(), core.SubscribeOptions{}); !errors.Is(err, core.ErrEventBusClosed) {
		t.Fatalf("Subscribe after Close err = %v, want %v", err, core.ErrEventBusClosed)
	}
	if _, err := bus.Subscribe(canceledCtx, core.SubscribeOptions{}); !errors.Is(err, core.ErrEventBusClosed) {
		t.Fatalf("Subscribe(canceled) after Close err = %v, want %v", err, core.ErrEventBusClosed)
	}

	waitForGoroutines(t, baseline)
}
