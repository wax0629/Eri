package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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

func queueControlSteer(t *testing.T, rt *core.Runtime, sessionID, key string) core.SteerResult {
	t.Helper()
	s, err := rt.Steer(t.Context(), core.SteerRequest{SessionID: sessionID, IdempotencyKey: key, Text: key})
	if err != nil || s.Disposition != core.SteerMergedActiveRun || s.Duplicate {
		t.Fatalf("Steer(%q) = %+v, %v", key, s, err)
	}
	return s
}

func TestInboxControlExpediteSlowToolPreservesPendingSteersInvariant7(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	slow := &countTool{name: "slow", sideEffect: tool.SideEffectReadOnly,
		execFn: func(ctx context.Context, _ tool.Call) (tool.Result, error) {
			close(started)
			<-ctx.Done()
			return tool.Result{}, ctx.Err()
		}}
	prov := model.NewReplayProvider([]model.ReplayTurn{
		turnEvents(model.StopReasonToolUse, nil, testkit.ToolUseBlock("call", "slow", "{}")),
		turnEvents(model.StopReasonStop, nil, testkit.TextBlock("done")),
	})
	rt := newSchedulerTestRuntime(t, prov, core.WithWorkerCount(2), core.WithTools(slow), core.WithPollInterval(time.Minute))
	id := mustCreateSession(t, rt, store.Session{}).ID
	sub := mustSubscribeSession(t, rt, id)
	mustStartScheduler(t, rt)
	mustSendMsg(t, rt, id, "start", "start")
	waitForChan(t, started, "slow tool")
	first := queueControlSteer(t, rt, id, "first")
	withdraw := queueControlSteer(t, rt, id, "withdraw")
	last := queueControlSteer(t, rt, id, "last")
	ctx := t.Context()
	for _, want := range []bool{true, false} {
		ev, canceled, err := rt.CancelInboxEvent(ctx, withdraw.EventID)
		if err != nil || canceled != want || ev.Status != store.InboxEventStatusDiscarded || ev.RunID != first.RunID || ev.DiscardedAt == nil {
			t.Fatalf("cancel = %+v, %v, %v", ev, canceled, err)
		}
	}
	res, err := rt.ExpediteInboxEvent(ctx, last.EventID)
	if err != nil || res.Disposition != core.ExpediteInterrupted || res.AbortedRunID != first.RunID || res.Event.RunID != "" {
		t.Fatalf("expedite = %+v, %v", res, err)
	}
	runs := waitForAllRunsSettled(t, rt, id)
	if len(runs) != 2 || runs[0].Status != store.RunStatusAborted || runs[1].Status != store.RunStatusCompleted {
		t.Fatalf("runs = %+v", runs)
	}
	msgs, err := rt.Store().ListMessages(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, msg := range msgs {
		if msg.Role == model.RoleUser && msg.RunID == runs[1].ID {
			got = append(got, msg.Content[0].Text)
		}
	}
	if !slices.Equal(got, []string{"first", "last"}) {
		t.Fatalf("replacement inputs = %v", got)
	}
	updates := map[string][]string{}
	for _, e := range drainSubEvents(sub) {
		if e.Type == core.EventInboxUpdated {
			var d core.InboxEventData
			if err := json.Unmarshal(e.Data, &d); err != nil {
				t.Fatal(err)
			}
			updates[d.EventID] = append(updates[d.EventID], string(d.Status)+"/"+d.RunID)
		}
	}
	for _, eventID := range []string{first.EventID, last.EventID} {
		if !slices.Equal(updates[eventID], []string{"pending/" + first.RunID, "pending/", "claimed/" + runs[1].ID}) {
			t.Fatalf("transfer updates = %v", updates[eventID])
		}
	}
	if !slices.Equal(updates[withdraw.EventID], []string{"pending/" + first.RunID, "discarded/" + first.RunID}) {
		t.Fatalf("withdraw updates = %v", updates[withdraw.EventID])
	}
}

func TestInboxControlBoundaryRaceExactlyOnceInvariant7(t *testing.T) {
	for _, boundary := range []string{"DrainSteers", "TryBeginFinalize"} {
		t.Run(boundary, func(t *testing.T) {
			t.Parallel()
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			gate := func(ctx context.Context) {
				once.Do(func() {
					close(entered)
					select {
					case <-release:
					case <-ctx.Done():
					}
				})
			}
			prov := &funcStreamProvider{name: "control-race", streamFn: func(ctx context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				ch := make(chan model.StreamEvent, 2)
				go func() {
					defer close(ch)
					if boundary == "DrainSteers" {
						gate(ctx)
					}
					ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "ok"}
					ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
				}()
				return ch, nil
			}}
			hook := beforeRunEndHook(func(ctx context.Context, _ core.RunEndHookContext) (core.LoopDecision, error) {
				if boundary == "TryBeginFinalize" {
					gate(ctx)
				}
				return core.ProceedDecision(), nil
			})
			rt := newSchedulerTestRuntime(t, prov, core.WithWorkerCount(3), core.WithLoopHooks(hook))
			id := mustCreateSession(t, rt, store.Session{}).ID
			mustStartScheduler(t, rt)
			mustSendMsg(t, rt, id, "start", "start")
			waitForChan(t, entered, boundary)
			var events [12]core.SteerResult
			for i := range events {
				events[i] = queueControlSteer(t, rt, id, fmt.Sprint(i))
			}
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			var wg sync.WaitGroup
			var interrupts atomic.Int32
			var canceled [6]bool
			for i := range 24 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-release
					if i < len(canceled) {
						ev, ok, err := rt.CancelInboxEvent(ctx, events[i].EventID)
						if errors.Is(err, store.ErrInvalidTransition) {
							return
						}
						if err != nil || !ok || ev.Status != store.InboxEventStatusDiscarded {
							t.Errorf("cancel %d = %+v, %v, %v", i, ev, ok, err)
						}
						canceled[i] = ok
						return
					}
					res, err := rt.ExpediteInboxEvent(ctx, events[6].EventID)
					switch {
					case err != nil:
						t.Errorf("expedite: %v", err)
					case res.Disposition == core.ExpediteInterrupted:
						interrupts.Add(1)
						if res.AbortedRunID != events[6].RunID {
							t.Errorf("interrupted successor %s", res.AbortedRunID)
						}
					case res.Disposition == core.ExpediteAlreadyClaimed, res.Disposition == core.ExpediteQueued:
						if res.AbortedRunID != "" || (res.Disposition == core.ExpediteAlreadyClaimed) != (res.Event.Status == store.InboxEventStatusClaimed) {
							t.Errorf("retry = %+v", res)
						}
					default:
						t.Errorf("unknown result = %+v", res)
					}
				}()
			}
			close(release)
			wg.Wait()
			runs := waitForAllRunsSettled(t, rt, id)
			if interrupts.Load() > 1 || len(runs) != 1+int(interrupts.Load()) || runs[len(runs)-1].Status != store.RunStatusCompleted ||
				(len(runs) == 2 && runs[0].Status != store.RunStatusAborted) {
				t.Fatalf("interrupts=%d runs=%+v", interrupts.Load(), runs)
			}
			msgs, err := rt.Store().ListMessages(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			counts := map[string]int{}
			for _, msg := range msgs {
				if msg.Role == model.RoleUser {
					counts[msg.Content[0].Text]++
				}
			}
			for i, s := range events {
				status, count := store.InboxEventStatusClaimed, 1
				if i < len(canceled) && canceled[i] {
					status, count = store.InboxEventStatusDiscarded, 0
				}
				ev, err := rt.Store().GetEventByID(ctx, s.EventID)
				if err != nil || ev.Status != status || counts[fmt.Sprint(i)] != count ||
					(count == 1 && ev.RunID != runs[len(runs)-1].ID) {
					t.Fatalf("steer %d: %+v, %v, message counts=%v", i, ev, err, counts)
				}
			}
		})
	}
}
