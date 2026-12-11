package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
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
	// ErrInvalidEventPayload indicates Publish received malformed JSON or a reserved payload field.
	ErrInvalidEventPayload = errors.New("invalid event payload")
)

type eventBusConfig struct {
	ringCapacity int
	subBuffer    int
	now          func() time.Time
	instanceID   string
}

var eventBusIDFallback atomic.Uint64

func generateEventBusInstanceID() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return "eb_" + hex.EncodeToString(raw[:])
	}
	seq := eventBusIDFallback.Add(1)
	return fmt.Sprintf("eb_%x_%d", time.Now().UTC().UnixNano(), seq)
}

// WithInstanceID sets an explicit startup InstanceID for the EventBus (useful in deterministic tests).
// Empty or whitespace-only values are ignored in favor of a random generated ID.
func WithInstanceID(id string) EventBusOption {
	return func(c *eventBusConfig) {
		trimmed := strings.TrimSpace(id)
		if trimmed != "" && !strings.ContainsAny(trimmed, " \t\r\n:") {
			c.instanceID = trimmed
		}
	}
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
	// InstanceID is the EventBus startup instance identifier paired with AfterSeq.
	// When non-empty and different from the current EventBus InstanceID, Subscribe immediately
	// emits EventResyncRequired(server_restarted) even if *AfterSeq <= latestSeq.
	InstanceID string
	// RequireInstanceMatch enforces that any non-nil AfterSeq must carry a matching non-empty
	// InstanceID; missing InstanceID triggers EventResyncRequired(server_restarted).
	RequireInstanceMatch bool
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
	instanceID string
	subBuffer  int
	now        func() time.Time

	mu        sync.Mutex
	closed    bool
	closeDone chan struct{}
	latestSeq uint64
	ring      eventRing
	nextSubID uint64
	subs      map[uint64]*Subscription
	allSubs   map[uint64]*Subscription

	// subWG tracks every active Subscription until its out and done channels have closed.
	// pumpWG tracks every temporary replay pump goroutine until it has returned.
	// Both are incremented under b.mu while !b.closed, making Close() a strict completion barrier.
	subWG  sync.WaitGroup
	pumpWG sync.WaitGroup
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
	instanceID := cfg.instanceID
	if instanceID == "" {
		instanceID = generateEventBusInstanceID()
	}
	return &EventBus{
		instanceID: instanceID,
		subBuffer:  cfg.subBuffer,
		now:        cfg.now,
		closeDone:  make(chan struct{}),
		ring:       newEventRing(cfg.ringCapacity),
		subs:       make(map[uint64]*Subscription),
		allSubs:    make(map[uint64]*Subscription),
	}
}

// InstanceID returns the immutable process-scoped startup identifier for this EventBus.
func (b *EventBus) InstanceID() string {
	if b == nil {
		return ""
	}
	return b.instanceID
}

// SnapshotCursor atomically returns the EventBus startup InstanceID and latest assigned sequence.
func (b *EventBus) SnapshotCursor() EventCursor {
	b.mu.Lock()
	defer b.mu.Unlock()
	return EventCursor{InstanceID: b.instanceID, Seq: b.latestSeq}
}

// SnapshotSeq returns the latest sequence number assigned by Publish (0 if no event has been published).
// Callers fetch HTTP state snapshots around this watermark and pass it as SubscribeOptions.AfterSeq.
func (b *EventBus) SnapshotSeq() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.latestSeq
}

// Publish validates the event, assigns the next strictly monotonic sequence number, normalizes
// the UTC timestamp, records the event in the ring buffer, and fans out deep copies to matching
// subscribers without blocking.
//
// Serializable payload buffers (Data, Stream.ToolInput, Stream.Usage) are isolated via Event.Clone;
// in-process Stream.Err (json:"-") is passed through as read-only diagnostic metadata.
func (b *EventBus) Publish(ev Event) (Event, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return Event{}, ErrEventBusClosed
	}
	if err := validatePublishEvent(ev); err != nil {
		b.mu.Unlock()
		return Event{}, err
	}

	b.latestSeq++
	stored := ev.Clone()
	if len(stored.Data) == 0 {
		stored.Data = nil
	}
	if stored.Stream != nil && len(stored.Stream.ToolInput) == 0 {
		stored.Stream.ToolInput = nil
	}
	stored.InstanceID = b.instanceID
	stored.Seq = b.latestSeq
	if stored.Timestamp.IsZero() {
		stored.Timestamp = b.now()
	}
	stored.Timestamp = stored.Timestamp.UTC().Round(0)

	b.ring.pushOverwrite(stored)
	oldestSeq := b.oldestSeqLocked()

	var stopCTXs []func() bool
	for id, sub := range b.subs {
		if sub.sessionID != "" && stored.SessionID != sub.sessionID {
			continue
		}
		keep, finished, stopCtx := sub.enqueueOrEvictSlow(stored.Clone(), b.latestSeq, oldestSeq)
		if !keep {
			delete(b.subs, id)
		}
		if finished {
			delete(b.allSubs, id)
		}
		if stopCtx != nil {
			stopCTXs = append(stopCTXs, stopCtx)
		}
	}
	out := stored.Clone()
	b.mu.Unlock()

	for _, stop := range stopCTXs {
		stop()
	}
	return out, nil
}

func validatePublishEvent(ev Event) error {
	if !ev.Type.IsValid() || ev.Type == EventResyncRequired {
		return fmt.Errorf("%w: %q", ErrInvalidEventType, ev.Type)
	}
	if ev.Resync != nil {
		return fmt.Errorf("%w: non-control event must not carry resync payload", ErrInvalidEventPayload)
	}
	if len(ev.Data) > 0 && !json.Valid(ev.Data) {
		return fmt.Errorf("%w: data is not valid JSON", ErrInvalidEventPayload)
	}
	if ev.Stream != nil && len(ev.Stream.ToolInput) > 0 && !json.Valid(ev.Stream.ToolInput) {
		return fmt.Errorf("%w: stream tool_input is not valid JSON", ErrInvalidEventPayload)
	}
	return nil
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
		case (opts.InstanceID != "" && opts.InstanceID != b.instanceID) || (opts.RequireInstanceMatch && opts.InstanceID == ""):
			resyncEv := b.newResyncEventLocked(ResyncReasonFutureCursor, requestedAfterSeq, latest, oldest, opts.SessionID, opts.InstanceID)
			b.mu.Unlock()
			return newResyncSubscription(resyncEv), nil

		case requestedAfterSeq > latest:
			resyncEv := b.newResyncEventLocked(ResyncReasonFutureCursor, requestedAfterSeq, latest, oldest, opts.SessionID, opts.InstanceID)
			b.mu.Unlock()
			return newResyncSubscription(resyncEv), nil

		case requestedAfterSeq < latest && (b.ring.count == 0 || requestedAfterSeq+1 < oldest):
			resyncEv := b.newResyncEventLocked(ResyncReasonCursorEvicted, requestedAfterSeq, latest, oldest, opts.SessionID, opts.InstanceID)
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
	needPump := len(replay) > 0
	outCap := subCap
	if needPump {
		outCap = 1
	}

	b.nextSubID++
	sub := &Subscription{
		bus:               b,
		id:                b.nextSubID,
		sessionID:         opts.SessionID,
		requestedAfterSeq: requestedAfterSeq,
		pumping:           needPump,
		replay:            replay,
		out:               make(chan Event, outCap),
		done:              make(chan struct{}),
	}
	if needPump {
		sub.live = newEventRing(subCap)
		sub.wakeCh = make(chan struct{}, 1)
		sub.resyncCh = make(chan struct{})
		sub.stopCh = make(chan struct{})
		b.pumpWG.Add(1)
	}
	b.subs[sub.id] = sub
	b.allSubs[sub.id] = sub
	b.subWG.Add(1)
	sub.mu.Lock()
	sub.stopCtx = context.AfterFunc(ctx, sub.shutdown)
	sub.mu.Unlock()
	b.mu.Unlock()

	if needPump {
		go sub.pump()
	}
	return sub, nil
}

// Close idempotently closes the EventBus, terminates all active subscriptions, releases the ring
// buffer, and blocks until every subscription channel is closed and every replay pump has exited.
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
	b.ring = eventRing{}
	b.mu.Unlock()

	for _, sub := range subs {
		sub.markClosed()
	}
	b.subWG.Wait()
	b.pumpWG.Wait()
	close(b.closeDone)
	return nil
}

func (b *EventBus) oldestSeqLocked() uint64 {
	if b.ring.count == 0 {
		return 0
	}
	return b.ring.buf[b.ring.head].Seq
}

func (b *EventBus) newResyncEventLocked(reason ResyncReason, requested, latest, oldest uint64, sessionID, expectedInstance string) Event {
	return Event{
		InstanceID: b.instanceID,
		Seq:        0,
		Type:       EventResyncRequired,
		Timestamp:  b.now().UTC().Round(0),
		SessionID:  sessionID,
		Resync: &ResyncPayload{
			Reason:             reason,
			RequestedAfterSeq:  requested,
			LatestSeq:          latest,
			OldestBufferedSeq:  oldest,
			ExpectedInstanceID: expectedInstance,
			CurrentInstanceID:  b.instanceID,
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
	pumping     bool
	replay      []Event
	replayIdx   int
	live        eventRing
	slowDropped bool
	resyncEv    *Event
	closed      bool
	stopCtx     func() bool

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

// Close idempotently unregisters the subscription from EventBus and waits until Events() is closed.
func (s *Subscription) Close() error {
	if s.bus != nil {
		s.shutdown()
	}
	<-s.done
	return nil
}

func (s *Subscription) shutdown() {
	s.markClosed()
	s.bus.removeSubscription(s.id)
}

func (s *Subscription) markClosed() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if s.pumping {
		s.closed = true
		s.replay = nil
		s.replayIdx = 0
		s.live = eventRing{}
		s.resyncEv = nil
		close(s.stopCh)
		s.mu.Unlock()
		return
	}
	stopCtx := s.finishClosedLocked()
	s.mu.Unlock()

	if stopCtx != nil {
		stopCtx()
	}
}

// finishClosedLocked closes s.out and s.done exactly once and decrements b.subWG.
// Caller must hold s.mu and own write/close access to s.out (either !s.pumping, or caller is pump).
func (s *Subscription) finishClosedLocked() func() bool {
	s.closed = true
	s.pumping = false
	s.replay = nil
	s.replayIdx = 0
	s.live = eventRing{}
	s.resyncEv = nil
	stopCtx := s.stopCtx
	s.stopCtx = nil
	close(s.out)
	close(s.done)
	s.bus.subWG.Done()
	return stopCtx
}

func (s *Subscription) enqueueOrEvictSlow(ev Event, latestSeq, oldestSeq uint64) (keep, finished bool, stopCtx func() bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || s.slowDropped {
		return false, false, nil
	}

	// Steady-state direct mode (0 background goroutines): write directly into bounded s.out.
	if !s.pumping {
		select {
		case s.out <- ev:
			return true, false, nil
		default:
			s.slowDropped = true
			resyncEv := s.newSlowResyncEvent(ev.Timestamp, latestSeq, oldestSeq)
			drainOutAndSendResync(s.out, resyncEv)
			return false, true, s.finishClosedLocked()
		}
	}

	// Replay-backed subscription: queue live events behind replay without consuming replay slots.
	if s.live.tryPush(ev) {
		select {
		case s.wakeCh <- struct{}{}:
		default:
		}
		return true, false, nil
	}

	s.slowDropped = true
	s.replay = nil
	s.replayIdx = 0
	s.live = eventRing{}
	resyncEv := s.newSlowResyncEvent(ev.Timestamp, latestSeq, oldestSeq)
	s.resyncEv = &resyncEv
	close(s.resyncCh)
	return false, false, nil
}

func (s *Subscription) newSlowResyncEvent(ts time.Time, latestSeq, oldestSeq uint64) Event {
	instID := s.bus.instanceID
	return Event{
		InstanceID: instID,
		Seq:        0,
		Type:       EventResyncRequired,
		Timestamp:  ts,
		SessionID:  s.sessionID,
		Resync: &ResyncPayload{
			Reason:            ResyncReasonSlowConsumer,
			RequestedAfterSeq: s.requestedAfterSeq,
			LatestSeq:         latestSeq,
			OldestBufferedSeq: oldestSeq,
			CurrentInstanceID: instID,
		},
	}
}

// drainOutAndSendResync discards any unread buffered events in out and enqueues resyncEv without blocking.
// Caller must be the sole writer to out (holding s.mu while !s.pumping, or pump itself while s.pumping)
// and cap(out) must be >= 1.
func drainOutAndSendResync(out chan Event, resyncEv Event) {
	for {
		select {
		case <-out:
		default:
			out <- resyncEv
			return
		}
	}
}

type pumpAction uint8

const (
	pumpActionSend pumpAction = iota
	pumpActionWait
	pumpActionFinish
)

func (s *Subscription) popForPump() (Event, pumpAction, func() bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return Event{}, pumpActionFinish, s.finishClosedLocked()
	}
	if s.slowDropped && s.resyncEv != nil {
		drainOutAndSendResync(s.out, *s.resyncEv)
		return Event{}, pumpActionFinish, s.finishClosedLocked()
	}
	if s.replayIdx < len(s.replay) {
		ev := s.replay[s.replayIdx]
		s.replay[s.replayIdx] = Event{}
		s.replayIdx++
		if s.replayIdx == len(s.replay) {
			s.replay = nil
			s.replayIdx = 0
		}
		return ev, pumpActionSend, nil
	}
	if ev, ok := s.live.peek(); ok {
		s.live.pop()
		return ev, pumpActionSend, nil
	}
	return Event{}, pumpActionWait, nil
}

func (s *Subscription) pump() {
	defer s.bus.pumpWG.Done()

	for {
		ev, action, stopCtx := s.popForPump()
		switch action {
		case pumpActionWait:
			select {
			case <-s.wakeCh:
			case <-s.resyncCh:
			case <-s.stopCh:
			}

		case pumpActionFinish:
			if stopCtx != nil {
				stopCtx()
			}
			s.bus.removeSubscription(s.id)
			return

		case pumpActionSend:
			select {
			case s.out <- ev:
			case <-s.resyncCh:
			case <-s.stopCh:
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

func (r *eventRing) collectFrom(firstSeq uint64, sessionID string) []Event {
	start := sort.Search(r.count, func(i int) bool {
		return r.buf[(r.head+i)%len(r.buf)].Seq >= firstSeq
	})
	if start >= r.count {
		return nil
	}
	capacity := r.count - start
	if sessionID != "" {
		matched := 0
		for i := start; i < r.count; i++ {
			if r.buf[(r.head+i)%len(r.buf)].SessionID == sessionID {
				matched++
			}
		}
		if matched == 0 {
			return nil
		}
		capacity = matched
	}
	out := make([]Event, 0, capacity)
	for i := start; i < r.count; i++ {
		ev := r.buf[(r.head+i)%len(r.buf)]
		if sessionID != "" && ev.SessionID != sessionID {
			continue
		}
		out = append(out, ev.Clone())
	}
	return out
}
