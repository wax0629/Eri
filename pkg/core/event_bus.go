package core

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

const (
	// DefaultRingCapacity is the default number of recent events retained in the EventBus ring buffer.
	DefaultRingCapacity = 4096
	// DefaultSubscriberBuffer is the default per-subscription bounded live delivery queue capacity.
	DefaultSubscriberBuffer = 256
)

var (
	// ErrEventBusClosed indicates an operation was attempted after EventBus.Close was called.
	ErrEventBusClosed = errors.New("event bus is closed")
	// ErrInvalidEventType indicates Publish received an unrecognized or bus-reserved EventType.
	ErrInvalidEventType = errors.New("invalid event type")
)

type eventBusConfig struct {
	ringCapacity int
	subBuffer    int
	now          func() time.Time
}

// EventBusOption configures an EventBus created by NewEventBus.
type EventBusOption func(*eventBusConfig)

// WithRingCapacity sets the bounded capacity of the EventBus replay ring buffer.
// Non-positive values (n <= 0) fall back to DefaultRingCapacity (4096).
func WithRingCapacity(n int) EventBusOption {
	return func(c *eventBusConfig) {
		if n <= 0 {
			c.ringCapacity = DefaultRingCapacity
			return
		}
		c.ringCapacity = n
	}
}

// WithSubscriberBuffer sets the default bounded live-queue capacity for each Subscription.
// Non-positive values (n <= 0) fall back to DefaultSubscriberBuffer (256).
func WithSubscriberBuffer(n int) EventBusOption {
	return func(c *eventBusConfig) {
		if n <= 0 {
			c.subBuffer = DefaultSubscriberBuffer
			return
		}
		c.subBuffer = n
	}
}

// WithEventClock overrides the clock used by EventBus to populate missing event timestamps.
// A nil function falls back to time.Now.
func WithEventClock(now func() time.Time) EventBusOption {
	return func(c *eventBusConfig) {
		if now == nil {
			c.now = time.Now
			return
		}
		c.now = now
	}
}

// SubscribeOptions configures an EventBus subscription.
type SubscribeOptions struct {
	// AfterSeq specifies the last sequence number already observed by the client.
	// When nil, only future live events are delivered. When non-nil, EventBus either
	// resumes from *AfterSeq+1 via the ring buffer or delivers an EventResyncRequired frame.
	AfterSeq *uint64
	// SessionID optionally restricts delivered domain events to a single session.
	// Empty SessionID subscribes globally to all sessions. Cursor validity is always
	// evaluated against the global EventBus sequence regardless of SessionID filtering.
	SessionID string
	// BufferSize optionally overrides the subscriber's live queue capacity when > 0.
	BufferSize int
}

// EventBus is a single-connection global event broadcaster with a bounded replay ring buffer
// and non-blocking per-subscriber slow-consumer isolation.
type EventBus struct {
	subBuffer int
	now       func() time.Time

	mu        sync.Mutex
	closed    bool
	closeDone chan struct{}
	latestSeq uint64
	ring      eventRing
	nextSubID uint64
	subs      map[uint64]*Subscription
	allSubs   map[uint64]*Subscription
}

// NewEventBus constructs an EventBus configured by opts.
func NewEventBus(opts ...EventBusOption) *EventBus {
	cfg := eventBusConfig{
		ringCapacity: DefaultRingCapacity,
		subBuffer:    DefaultSubscriberBuffer,
		now:          time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return &EventBus{
		subBuffer: cfg.subBuffer,
		now:       cfg.now,
		closeDone: make(chan struct{}),
		ring:      newEventRing(cfg.ringCapacity),
		subs:      make(map[uint64]*Subscription),
		allSubs:   make(map[uint64]*Subscription),
	}
}

// SnapshotSeq returns the latest sequence number assigned by Publish (0 if no event has been published).
// Callers fetch HTTP state snapshots around this watermark and pass it as SubscribeOptions.AfterSeq.
func (b *EventBus) SnapshotSeq() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.latestSeq
}

// Publish assigns the next strictly monotonic sequence number, normalizes the UTC timestamp,
// records the event in the ring buffer, and fans out deep copies to matching subscribers without blocking.
func (b *EventBus) Publish(ev Event) (Event, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return Event{}, ErrEventBusClosed
	}
	if !ev.Type.IsValid() || ev.Type == EventResyncRequired {
		return Event{}, fmt.Errorf("%w: %q", ErrInvalidEventType, ev.Type)
	}

	b.latestSeq++
	stored := ev.Clone()
	stored.Seq = b.latestSeq
	if stored.Timestamp.IsZero() {
		stored.Timestamp = b.now()
	}
	stored.Timestamp = stored.Timestamp.UTC().Round(0)

	b.ring.pushOverwrite(stored)
	oldestSeq := b.oldestSeqLocked()

	for id, sub := range b.subs {
		if sub.sessionID != "" && stored.SessionID != sub.sessionID {
			continue
		}
		if !sub.enqueueOrEvictSlow(stored.Clone(), b.latestSeq, oldestSeq) {
			delete(b.subs, id)
		}
	}

	return stored.Clone(), nil
}

// Subscribe creates an active event stream or a single-frame resync stream according to opts.AfterSeq.
// Canceling ctx or calling Subscription.Close unregisters the subscriber and closes Events().
func (b *EventBus) Subscribe(ctx context.Context, opts SubscribeOptions) (*Subscription, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, ErrEventBusClosed
	}
	if err := ctx.Err(); err != nil {
		b.mu.Unlock()
		return nil, err
	}

	latest := b.latestSeq
	oldest := b.oldestSeqLocked()

	var (
		replay            []Event
		requestedAfterSeq uint64
	)
	if opts.AfterSeq != nil {
		requestedAfterSeq = *opts.AfterSeq
		switch {
		case requestedAfterSeq > latest:
			resyncEv := b.newResyncEventLocked(ResyncReasonFutureCursor, requestedAfterSeq, latest, oldest, opts.SessionID)
			b.mu.Unlock()
			return newResyncSubscription(resyncEv), nil

		case requestedAfterSeq < latest && (b.ring.count == 0 || requestedAfterSeq+1 < oldest):
			resyncEv := b.newResyncEventLocked(ResyncReasonCursorEvicted, requestedAfterSeq, latest, oldest, opts.SessionID)
			b.mu.Unlock()
			return newResyncSubscription(resyncEv), nil

		case requestedAfterSeq < latest:
			replay = b.ring.collectFrom(requestedAfterSeq+1, opts.SessionID)
		}
	}

	subCap := b.subBuffer
	if opts.BufferSize > 0 {
		subCap = opts.BufferSize
	}
	b.nextSubID++
	sub := &Subscription{
		bus:               b,
		id:                b.nextSubID,
		sessionID:         opts.SessionID,
		requestedAfterSeq: requestedAfterSeq,
		replay:            replay,
		live:              newEventRing(subCap),
		wakeCh:            make(chan struct{}, 1),
		resyncCh:          make(chan struct{}),
		stopCh:            make(chan struct{}),
		out:               make(chan Event),
		done:              make(chan struct{}),
	}
	b.subs[sub.id] = sub
	b.allSubs[sub.id] = sub
	b.mu.Unlock()

	stopCtx := context.AfterFunc(ctx, sub.shutdown)
	go sub.pump(stopCtx)
	return sub, nil
}

// Close idempotently closes the EventBus, terminates all active subscriptions, and waits for pump exit.
// Subsequent Publish and Subscribe calls return ErrEventBusClosed.
func (b *EventBus) Close() error {
	b.mu.Lock()
	if b.closed {
		done := b.closeDone
		b.mu.Unlock()
		<-done
		return nil
	}
	b.closed = true
	subs := make([]*Subscription, 0, len(b.allSubs))
	for _, sub := range b.allSubs {
		subs = append(subs, sub)
	}
	b.subs = nil
	b.allSubs = nil
	b.mu.Unlock()

	for _, sub := range subs {
		sub.markClosed()
	}
	for _, sub := range subs {
		<-sub.done
	}
	close(b.closeDone)
	return nil
}

func (b *EventBus) oldestSeqLocked() uint64 {
	if b.ring.count == 0 {
		return 0
	}
	return b.ring.buf[b.ring.head].Seq
}

func (b *EventBus) newResyncEventLocked(reason ResyncReason, requested, latest, oldest uint64, sessionID string) Event {
	return Event{
		Seq:       0,
		Type:      EventResyncRequired,
		Timestamp: b.now().UTC().Round(0),
		SessionID: sessionID,
		Resync: &ResyncPayload{
			Reason:            reason,
			RequestedAfterSeq: requested,
			LatestSeq:         latest,
			OldestBufferedSeq: oldest,
		},
	}
}

func (b *EventBus) removeSubscription(id uint64) {
	b.mu.Lock()
	if b.subs != nil {
		delete(b.subs, id)
	}
	if b.allSubs != nil {
		delete(b.allSubs, id)
	}
	b.mu.Unlock()
}

// Subscription represents a single consumer's SSE event stream from EventBus.
type Subscription struct {
	bus               *EventBus
	id                uint64
	sessionID         string
	requestedAfterSeq uint64

	mu          sync.Mutex
	replay      []Event
	replayIdx   int
	live        eventRing
	slowDropped bool
	resyncEv    *Event
	closed      bool

	wakeCh   chan struct{}
	resyncCh chan struct{}
	stopCh   chan struct{}
	out      chan Event
	done     chan struct{}
}

func newResyncSubscription(ev Event) *Subscription {
	out := make(chan Event, 1)
	out <- ev
	close(out)
	done := make(chan struct{})
	close(done)
	return &Subscription{
		out:    out,
		done:   done,
		closed: true,
	}
}

// Events returns the read-only channel yielding replayed, live, or resync_required events.
// The channel closes once the subscription terminates due to resync_required, ctx cancellation, Close, or EventBus.Close.
func (s *Subscription) Events() <-chan Event {
	return s.out
}

// Close idempotently unregisters the subscription from EventBus and waits until its delivery loop exits.
func (s *Subscription) Close() error {
	if s.bus != nil {
		s.shutdown()
	}
	<-s.done
	return nil
}

func (s *Subscription) shutdown() {
	s.bus.removeSubscription(s.id)
	s.markClosed()
}

func (s *Subscription) markClosed() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.replay = nil
	s.replayIdx = 0
	s.live.clear()
	s.resyncEv = nil
	close(s.stopCh)
	s.mu.Unlock()
}

func (s *Subscription) enqueueOrEvictSlow(ev Event, latestSeq, oldestSeq uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || s.slowDropped {
		return false
	}
	if s.live.tryPush(ev) {
		// Only signal wakeCh when the combined delivery queue transitions from empty to non-empty.
		if s.replayIdx >= len(s.replay) && s.live.count == 1 {
			select {
			case s.wakeCh <- struct{}{}:
			default:
			}
		}
		return true
	}

	s.slowDropped = true
	s.replay = nil
	s.replayIdx = 0
	s.live.clear()
	s.resyncEv = &Event{
		Seq:       0,
		Type:      EventResyncRequired,
		Timestamp: ev.Timestamp,
		SessionID: s.sessionID,
		Resync: &ResyncPayload{
			Reason:            ResyncReasonSlowConsumer,
			RequestedAfterSeq: s.requestedAfterSeq,
			LatestSeq:         latestSeq,
			OldestBufferedSeq: oldestSeq,
		},
	}
	close(s.resyncCh)
	return false
}

type pumpState uint8

const (
	pumpStateEmpty pumpState = iota
	pumpStateReady
	pumpStateResync
	pumpStateClosed
)

func (s *Subscription) nextEvent() (Event, pumpState) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return Event{}, pumpStateClosed
	}
	if s.slowDropped && s.resyncEv != nil {
		return *s.resyncEv, pumpStateResync
	}
	if s.replayIdx < len(s.replay) {
		return s.replay[s.replayIdx], pumpStateReady
	}
	if ev, ok := s.live.peek(); ok {
		return ev, pumpStateReady
	}
	return Event{}, pumpStateEmpty
}

func (s *Subscription) ackEvent() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || s.slowDropped {
		return
	}
	if s.replayIdx < len(s.replay) {
		s.replay[s.replayIdx] = Event{}
		s.replayIdx++
		if s.replayIdx == len(s.replay) {
			s.replay = nil
			s.replayIdx = 0
		}
		return
	}
	s.live.pop()
}

func (s *Subscription) pump(stopCtx func() bool) {
	defer func() {
		if stopCtx != nil {
			stopCtx()
		}
		if s.bus != nil {
			s.bus.removeSubscription(s.id)
		}
		close(s.out)
		close(s.done)
	}()

	for {
		ev, state := s.nextEvent()
		switch state {
		case pumpStateClosed:
			return

		case pumpStateResync:
			select {
			case s.out <- ev:
			case <-s.stopCh:
			}
			return

		case pumpStateEmpty:
			select {
			case <-s.wakeCh:
			case <-s.resyncCh:
			case <-s.stopCh:
				return
			}

		case pumpStateReady:
			select {
			case s.out <- ev:
				s.ackEvent()
			case <-s.resyncCh:
			case <-s.stopCh:
				return
			}
		}
	}
}

type eventRing struct {
	buf   []Event
	head  int
	count int
}

func newEventRing(capacity int) eventRing {
	return eventRing{buf: make([]Event, capacity)}
}

func (r *eventRing) pushOverwrite(ev Event) {
	if r.count < len(r.buf) {
		idx := (r.head + r.count) % len(r.buf)
		r.buf[idx] = ev
		r.count++
		return
	}
	r.buf[r.head] = ev
	r.head = (r.head + 1) % len(r.buf)
}

func (r *eventRing) tryPush(ev Event) bool {
	if r.count >= len(r.buf) {
		return false
	}
	idx := (r.head + r.count) % len(r.buf)
	r.buf[idx] = ev
	r.count++
	return true
}

func (r *eventRing) peek() (Event, bool) {
	if r.count == 0 {
		return Event{}, false
	}
	return r.buf[r.head], true
}

func (r *eventRing) pop() {
	if r.count == 0 {
		return
	}
	r.buf[r.head] = Event{}
	r.head = (r.head + 1) % len(r.buf)
	r.count--
}

func (r *eventRing) clear() {
	clear(r.buf)
	r.head = 0
	r.count = 0
}

func (r *eventRing) collectFrom(firstSeq uint64, sessionID string) []Event {
	start := sort.Search(r.count, func(i int) bool {
		return r.buf[(r.head+i)%len(r.buf)].Seq >= firstSeq
	})
	if start >= r.count {
		return nil
	}
	out := make([]Event, 0, r.count-start)
	for i := start; i < r.count; i++ {
		ev := r.buf[(r.head+i)%len(r.buf)]
		if sessionID != "" && ev.SessionID != sessionID {
			continue
		}
		out = append(out, ev.Clone())
	}
	return out
}
