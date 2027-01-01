// Package runstate implements an in-process pub/sub for run-state
// transition events. The SSE handler GET /v1/users/{user_id}/agents/stream
// subscribes; the five finishRun* paths plus the run-creation moment
// publish.
//
// This package is intentionally a sibling to channels.Bus rather than
// a reuse of it — the channels Bus is a "presence of new data" tap
// (waiters block, get woken, re-query the store). Run-state events
// need to carry their payload to the subscriber directly so the SSE
// stream can emit the run_id + status delta without a follow-up DB
// read; the natural shape is per-subscriber buffered channels.
//
// Cross-process delivery is OUT OF SCOPE for v0.9.x (same punt as
// channels.Bus). Multi-replica HA work can swap the backplane for
// Postgres LISTEN/NOTIFY or Redis pub/sub without changing the
// Subscribe / Publish surface.
//
// Concurrency: Bus is safe for concurrent Publish + Subscribe calls.
// Each subscription holds its own buffered channel; the publisher
// fan-outs with a non-blocking send so a stalled subscriber never
// blocks a finishRun write. Buffer overflow increments DroppedEvents
// on the subscription and is logged at unsubscribe time.
package runstate

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RunStateEvent is the payload published on every run state transition.
// Fields mirror the SSE frame the handler will emit.
type RunStateEvent struct {
	RunID   string `json:"run_id"`
	AgentID string `json:"agent_id"`
	Agent   string `json:"agent"`
	UserID  string `json:"user_id"`
	// TenantID is the run's authoritative tenant (RFC L/N), carried so the
	// HTTP user-agents stream can drop events outside a tenant principal's
	// tenant (a tenant token must not see another tenant's run transitions —
	// run_ids/user_ids aren't secret). Serialised so it survives the cluster
	// backplane JSON round-trip (the filter runs after a remote replica
	// re-publishes locally). "" = the shared/default tenant.
	TenantID      string    `json:"tenant_id,omitempty"`
	ParentAgentID string    `json:"parent_agent_id,omitempty"`
	ParentRunID   string    `json:"parent_run_id,omitempty"` // the spawning run; unlike parent_agent_id (reused by every run of an agent) it names one run. Empty for a top-level run.
	Status        string    `json:"status"`
	StopReason    string    `json:"stop_reason,omitempty"`
	Error         string    `json:"error,omitempty"`
	TS            time.Time `json:"ts"`
	// ParentContext echoes the run's opaque tracking lineage (v0.12.x)
	// on each state transition, so a subscriber to the user agents
	// stream learns which root request a finishing sub-agent belongs to
	// without a follow-up fetch. Nil when the run carried no context.
	ParentContext *store.ParentContext `json:"parent_context,omitempty"`
	// AwaitedState is what a "running" run has started waiting on — "review",
	// "input", "channel" or "interrupted", the values the run reads report (see
	// internal/awaited). A wait is announced as its own "running" event, and
	// its end as another "running" event with this empty, so a subscriber
	// folding the stream always holds the run's current wait. Empty on every
	// other transition.
	AwaitedState string `json:"awaited_state,omitempty"`
	// AwaitedOn names what the run waits on: the channel, the interruption
	// kind, or the agent_stop hook holding a review (empty when review arming
	// took the hold).
	AwaitedOn string `json:"awaited_on,omitempty"`
	// HoldExpiresAt (RFC 3339, UTC) is when a review hold ends as rejected if
	// nobody rules on it. Empty when the wait has no deadline.
	HoldExpiresAt string `json:"hold_expires_at,omitempty"`
	// Lost > 0 makes this no transition at all but a mark, on a
	// SubscribeMatching subscription only: at least this many events were
	// dropped at this place in the sequence. Every other field is empty.
	Lost int64 `json:"-"`
}

// subscription is one active subscriber's state.
type subscription struct {
	userID  string
	ch      chan RunStateEvent
	dropped int64 // atomic counter incremented on buffer overflow

	// SubscribeMatching only. match picks the events that take a place in the
	// buffer; lost counts those dropped since the last mark, under Bus.mu.
	match func(RunStateEvent) bool
	lost  int64
}

// send delivers one event without blocking, under Bus.mu.
func (s *subscription) send(evt RunStateEvent) {
	if s.match != nil {
		if !s.match(evt) {
			return
		}
		if s.lost > 0 {
			// The mark goes where the events are missing, ahead of the next
			// one, and only with room for both. Told early, a subscriber that
			// reads the current state would then apply the older events still
			// buffered on top of it.
			if cap(s.ch)-len(s.ch) < 2 {
				s.lost++
				atomic.AddInt64(&s.dropped, 1)
				return
			}
			s.ch <- RunStateEvent{Lost: s.lost}
			s.lost = 0
		}
	}
	select {
	case s.ch <- evt:
	default:
		atomic.AddInt64(&s.dropped, 1)
		if s.match != nil {
			s.lost++
		}
	}
}

// DroppedEvents returns the cumulative number of events that were
// dropped because the subscriber's buffer was full. Useful for the
// SSE handler to surface as diagnostic info on the close frame.
func (s *subscription) DroppedEvents() int64 {
	return atomic.LoadInt64(&s.dropped)
}

// Bus is the in-process run-state pub/sub. v0.12.3 Phase 4 adds an
// optional backplane fanout: when SetBackplane is called, every local
// Publish ALSO publishes on `loomcycle.runstate` so remote replicas'
// SubscribeBackplane goroutine wakes their local subscribers. The
// PostgresBackplane self-filter prevents the originating replica from
// receiving its own NOTIFY.
type Bus struct {
	mu         sync.Mutex
	byUser     map[string][]*subscription
	bufferSize int

	// bp is the cluster-mode backplane. Nil = single-replica mode
	// (v0.11.x behavior unchanged — local-only publish).
	bp coord.Backplane
}

// NewBus returns a fresh, empty bus. Single instance per loomcycle
// process; injected into *http.Server.
//
// bufferSize is the per-subscription channel capacity. 64 is a
// reasonable default — a healthy SSE consumer drains in <1ms; 64
// covers ~64 in-flight runs between drains before the publisher
// starts dropping for that subscriber.
func NewBus() *Bus {
	return &Bus{
		byUser:     make(map[string][]*subscription),
		bufferSize: 64,
	}
}

// Subscription is the public handle returned by Subscribe. The
// subscriber reads RunStateEvents from C and calls Close() when done.
type Subscription struct {
	bus *Bus
	sub *subscription
	C   <-chan RunStateEvent
}

// Close unregisters the subscription. Idempotent.
func (s *Subscription) Close() {
	if s == nil || s.bus == nil {
		return
	}
	s.bus.unsubscribe(s.sub)
	s.bus = nil
}

// DroppedEvents returns the cumulative number of events dropped
// because the subscription's buffer was full. Safe to call at any
// time, including after Close.
func (s *Subscription) DroppedEvents() int64 {
	if s == nil || s.sub == nil {
		return 0
	}
	return s.sub.DroppedEvents()
}

// Subscribe registers a new subscriber for events on the given user
// scope. Returns a Subscription whose C channel delivers events until
// Close is called.
//
// An empty userID subscribes to ALL events (admin / operator-side
// debugging). Used by the gRPC streaming RPC when callers pass no
// filter. The HTTP handler always provides a concrete user_id.
func (b *Bus) Subscribe(userID string) *Subscription {
	sub := &subscription{
		userID: userID,
		ch:     make(chan RunStateEvent, b.bufferSize),
	}
	b.mu.Lock()
	b.byUser[userID] = append(b.byUser[userID], sub)
	b.mu.Unlock()
	return &Subscription{bus: b, sub: sub, C: sub.ch}
}

// SubscribeMatching is Subscribe for a subscriber that must know when it
// missed something. Only events match accepts take a place in its buffer, of
// the given size (at least 2), and dropped events are reported: by an event
// whose Lost is set, where they are missing, or by TakeLost when nothing came
// after them.
//
// match runs under the bus's lock, on the publisher's goroutine: it must be
// fast and must not block or call the bus.
func (b *Bus) SubscribeMatching(userID string, buffer int, match func(RunStateEvent) bool) *Subscription {
	sub := &subscription{userID: userID, ch: make(chan RunStateEvent, max(2, buffer)), match: match}
	b.mu.Lock()
	b.byUser[userID] = append(b.byUser[userID], sub)
	b.mu.Unlock()
	return &Subscription{bus: b, sub: sub, C: sub.ch}
}

// TakeLost returns how many events were dropped after the last one received,
// and forgets them. 0 while events are still buffered: their mark comes with
// the next event, or here once the buffer is empty.
func (s *Subscription) TakeLost() int64 {
	if s == nil || s.bus == nil {
		return 0
	}
	s.bus.mu.Lock()
	defer s.bus.mu.Unlock()
	if len(s.sub.ch) > 0 {
		return 0
	}
	n := s.sub.lost
	s.sub.lost = 0
	return n
}

// Publish fans out an event to every matching subscriber.
//
// "Matching" means: the subscriber's userID equals event.UserID, OR
// the subscriber's userID is "" (subscribe-all). Non-blocking send on
// each subscriber — a full buffer increments the subscriber's
// DroppedEvents counter rather than blocking the publisher. This is
// the right trade-off: a stalled SSE consumer must NEVER block a
// finishRun write.
//
// Idempotent + safe to call from any goroutine, including the request
// handler goroutine.
func (b *Bus) Publish(evt RunStateEvent) {
	b.publishLocal(evt)
	// v0.12.3 Phase 4: cluster-mode fanout. Non-blocking — backplane
	// errors are logged but never fail Publish (a local subscriber on
	// THIS replica already received the event; cross-replica delivery
	// is best-effort).
	b.mu.Lock()
	bp := b.bp
	b.mu.Unlock()
	if bp != nil {
		if payload, err := json.Marshal(evt); err == nil {
			if pubErr := bp.Publish(context.Background(), "loomcycle.runstate", payload); pubErr != nil {
				slog.Warn("runstate: backplane publish failed", "err", pubErr)
			}
		}
	}
}

// publishLocal is the v0.12.3 fan-out-to-local-subscribers half of
// Publish. Extracted so SubscribeBackplane can call it on remote
// events WITHOUT triggering another backplane publish (which would
// loop). The PostgresBackplane self-filter already prevents the
// originating replica from looping, but the dedicated entry point
// keeps the no-re-publish invariant explicit.
func (b *Bus) publishLocal(evt RunStateEvent) {
	if evt.TS.IsZero() {
		evt.TS = time.Now().UTC()
	}
	// Deliver UNDER b.mu — the SAME lock unsubscribe() closes sub.ch under.
	// Previously publishLocal snapshotted the subscribers, released the lock,
	// then sent — so unsubscribe()'s close() could interleave between the
	// snapshot and the send and panic with "send on closed channel". The
	// non-blocking select does NOT save it: a send on a closed channel is a
	// "ready" case, so the runtime chooses it (and panics) rather than taking
	// default. That panic fires on the backplane fan-out goroutine (no recover)
	// → process crash. A non-blocking select can't stall the critical section
	// (a full buffer takes default instantly), so holding the lock through
	// delivery is cheap and makes send-vs-close mutually exclusive.
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, sub := range b.byUser[evt.UserID] {
		sub.send(evt)
	}
	if evt.UserID != "" {
		// Global (user="") subscribers also see every user-scoped event.
		for _, sub := range b.byUser[""] {
			sub.send(evt)
		}
	}
}

// SetBackplane installs the v0.12.3 Phase 4 cluster-mode fanout.
// When set, every Publish ALSO publishes on `loomcycle.runstate`.
// Nil-safe: calling with nil disables fanout (e.g. for tests).
func (b *Bus) SetBackplane(bp coord.Backplane) {
	b.mu.Lock()
	b.bp = bp
	b.mu.Unlock()
}

// SubscribeBackplane starts a goroutine that listens for remote
// run-state events on `loomcycle.runstate` and fans them out to
// local subscribers via publishLocal (which does NOT re-publish on
// the backplane). Exits on ctx.Done.
func (b *Bus) SubscribeBackplane(ctx context.Context, bp coord.Backplane) error {
	ch, err := bp.Subscribe(ctx, "loomcycle.runstate")
	if err != nil {
		return err
	}
	safego.Go(ctx, "runstate.backplane_listener", func() {
		for evt := range ch {
			if evt.Resync {
				safego.Run(ctx, "runstate.backplane_listener", b.markLost)
				continue
			}
			var rs RunStateEvent
			if err := json.Unmarshal(evt.Payload, &rs); err != nil {
				slog.Warn("runstate: malformed backplane event", "err", err)
				continue
			}
			// Recovered per event, so one bad event does not stop the listener.
			safego.Run(ctx, "runstate.backplane_listener", func() { b.publishLocal(rs) })
		}
	})
	return nil
}

// markLost tells every SubscribeMatching subscriber that events of other
// replicas may be missing here: one is counted as lost, their number being
// unknown. The mark goes out at once to a subscriber that has read everything,
// and otherwise as any other (send, TakeLost). A plain Subscribe has no mark
// and is told nothing.
func (b *Bus) markLost() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, subs := range b.byUser {
		for _, sub := range subs {
			if sub.match == nil {
				continue
			}
			sub.lost++
			if len(sub.ch) == 0 {
				sub.ch <- RunStateEvent{Lost: sub.lost}
				sub.lost = 0
			}
		}
	}
}

// unsubscribe is called by Subscription.Close. Removes the
// subscription from the per-user slice and closes its channel so a
// goroutine still ranging over C exits cleanly.
func (b *Bus) unsubscribe(sub *subscription) {
	if sub == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	subs := b.byUser[sub.userID]
	for i, s := range subs {
		if s == sub {
			subs[i] = subs[len(subs)-1]
			subs = subs[:len(subs)-1]
			break
		}
	}
	if len(subs) == 0 {
		delete(b.byUser, sub.userID)
	} else {
		b.byUser[sub.userID] = subs
	}
	// Close under b.mu — publishLocal now delivers under the same lock, so a
	// concurrent Publish can no longer interleave a send between the
	// subscriber snapshot and the close (which panicked "send on closed
	// channel"). The removal above + this close are one atomic critical
	// section: once removed from b.byUser, no publishLocal can observe this
	// sub, so the close is safe.
	close(sub.ch)
}

// ActiveSubscriberCount returns the total number of active
// subscriptions. Diagnostic / test helper.
func (b *Bus) ActiveSubscriberCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, subs := range b.byUser {
		n += len(subs)
	}
	return n
}
