// Package channellisten reads the channels a run listens to and offers their
// messages to the run's input queue (RFC HL §1).
//
// One Pump per top-level run, on the replica that runs its loop. It reads
// each channel under the run's own cursor (store.ChannelRunSubscriber), so
// the agent's other readers take nothing from it nor it from them, and it
// offers at most one batch per channel at a time. The cursor moves only when
// the loop reports, through the delivery's Settle, that it recorded the
// batch: a batch the run refused, or one still queued when the run ends, is
// read again. Delivery is at least once, and each message carries its id.
//
// While the run is parked waiting for its operator, only a channel listened
// to with wake is offered, at most MaxWakesPerMinute times a minute and only
// while WakeAllowed says the run's budget allows a model call. Every other
// channel's messages wait in the channel and come with the next turn the run
// takes for any reason (Backlog). The loop refuses a non-waking delivery that
// reaches a parked run, so the pump must not offer one.
package channellisten

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// Store is what the pump reads and commits with.
type Store interface {
	ChannelReadAs(ctx context.Context, key store.ChannelCursorKey, fromCursor string, limit int) ([]store.ChannelMessage, string, error)
	ChannelAckAs(ctx context.Context, key store.ChannelCursorKey, cursor string) error
	ChannelCommittedCursorAs(ctx context.Context, key store.ChannelCursorKey) (string, error)
	ChannelTailCursor(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID string) (string, error)
}

// Bus is the publish notification the pump waits on (channels.Bus).
type Bus interface {
	Register(channel string) chan struct{}
	Unregister(channel string, waker chan struct{})
}

// Channel is one channel the run listens to.
type Channel struct {
	// Name is the channel as the agent named it, shown to the model.
	Name string
	// Stored is the name its messages are stored and notified under (a
	// team's own channel's differs from Name).
	Stored   string
	TenantID string
	Scope    store.MemoryScope
	ScopeID  string
	// Wake lets a message on the channel start a turn of a parked run.
	Wake bool
}

// Bounded reports whether the channel counts against Options.MaxPerRun. A
// workspace's own channel does not (RFC HL B5): the run listens to it
// because the workspace declared it. The pump does not bound those; the
// run's listener does, by dropping a workspace's listens once it no longer
// resolves for the run before it adds any, which leaves at most
// workspace.max_per_run workspaces of workspace.link.max_channels+1
// channels. It is read from the stored name, which only the run's own
// workspace resolves to, so a caller cannot claim it.
func (c Channel) Bounded() bool {
	return !strings.HasPrefix(c.Stored, wsspec.ChannelPrefix)
}

func (c Channel) key(runID string) store.ChannelCursorKey {
	return store.ChannelCursorKey{TenantID: c.TenantID, Channel: c.Stored, Scope: c.Scope, ScopeID: c.ScopeID,
		Subscriber: store.ChannelRunSubscriber(runID)}
}

// Where a new listen starts.
const (
	// FromNow starts after the newest message the channel holds now.
	FromNow = "now"
	// FromOldest starts from the oldest message the channel still holds.
	FromOldest = "oldest"
	// FromStored goes on from the run's stored cursor: a resumed run's listen.
	FromStored = "stored"
)

// SurfaceEventsBatch is the most waking events of a FluidUI surface one
// turn takes together (RFC IH D10, D20): what several people did while the
// run was busy, or since the first of them woke it, comes in one turn, not
// one each. It applies to a workspace's events channel, where a surface's
// people's waking events are published.
const SurfaceEventsBatch = 20

// surfaceEventsChannel is the name a surface publishes its waking events
// under (fluid.ChannelEvents).
const surfaceEventsChannel = "events"

// batchLimit is how many messages one delivery of ch carries.
func (p *Pump) batchLimit(ch Channel) int {
	if _, name, ok := wsspec.Split(ch.Stored); ok && name == surfaceEventsChannel {
		return max(p.o.BatchLimit, SurfaceEventsBatch)
	}
	return p.o.BatchLimit
}

// ErrLimit refuses a listen past Options.MaxPerRun.
var ErrLimit = errors.New("channellisten: the run listens to as many channels as it may")

// Options configure a Pump.
type Options struct {
	RunID string
	// UserID is the run's user. Each batch carries it, so the run's turn
	// never names another person of a shared surface as its user.
	UserID string
	Store  Store
	Bus    Bus
	// Offer puts a delivery on the run's queue and reports whether it did.
	// A delivery it did not take is never settled. It is called with the
	// pump's lock held: it must not block, settle the delivery or call the
	// pump.
	Offer func(steer.Message) bool
	// Parked reports whether the run waits for its operator.
	Parked func() bool
	// Paused reports whether the runtime is paused: nothing is offered then.
	Paused func() bool
	// MaxPerRun bounds the channels one run listens to at once.
	MaxPerRun int
	// MaxWakesPerMinute bounds the parks a waking channel ends a minute.
	MaxWakesPerMinute int
	// MaxWakesPerOwnerTurn bounds the parks waking channels end between two
	// turns of the run's operator (H-N1): over it, waking messages wait in
	// their channels until OwnerTurn. 0 = no bound.
	MaxWakesPerOwnerTurn int
	// OnWakeCeiling is told once, the first time MaxWakesPerOwnerTurn holds
	// a wake back after an operator turn. Nil = not told.
	OnWakeCeiling func()
	// OwnerWakes, when set, is a wake ceiling shared with the run's other
	// wakes (RFC IA: a child's end wakes the parked run too). The pump then
	// reserves and settles its wakes through it instead of counting against
	// MaxWakesPerOwnerTurn, and OnWakeCeiling is not told: the counter's
	// owner resets it at the operator's turn and tells of the ceiling. Nil =
	// the pump counts on its own, as before.
	OwnerWakes OwnerWakes
	// WakeAllowed reports whether a wake may cost a model call now (the run's
	// hard token budget, RFC AW). Nil allows.
	WakeAllowed func() error
	// OnWake is told of each wake: the channel and how many messages it
	// brought. Nil = not told.
	OnWake func(ch Channel, messages int)
	// BatchLimit is the most messages one delivery carries. Default 16; a
	// workspace's events channel takes at least SurfaceEventsBatch.
	BatchLimit int
	// Retry is how long a refused or untaken delivery waits before it is
	// offered again, unless something wakes the pump first. Default 2s.
	Retry time.Duration
	// Poll bounds how long the pump waits with nothing to wake it: a publish
	// whose notification was lost (another replica's, over a backplane that
	// dropped it) is still read. Default 30s.
	Poll time.Duration
	// Now is the clock. Default time.Now.
	Now func() time.Time
}

// OwnerWakes is a wake ceiling counted outside the pump (Options.OwnerWakes).
type OwnerWakes interface {
	// ReserveWake asks for a place for a waking delivery about to be
	// offered. A WakeReserved place is held until SettleWake.
	ReserveWake() WakeReservation
	// SettleWake turns a reserved place into a taken wake, or gives it back.
	SettleWake(taken bool)
}

// WakeReservation is OwnerWakes.ReserveWake's answer.
type WakeReservation int

const (
	// WakeReserved holds a place.
	WakeReserved WakeReservation = iota
	// WakePending refuses for now: the last places are held by wakes not
	// yet settled, so look again soon.
	WakePending
	// WakeAtCeiling refuses until the operator's next turn.
	WakeAtCeiling
)

type listened struct {
	Channel
	// inflight is true while a batch is being read, or is offered and not
	// yet settled; offered, only in the second case.
	inflight bool
	offered  bool
	// notBefore holds back an offer after a refusal, a full queue, an
	// exhausted wake bound or a refused budget.
	notBefore time.Time
}

// Pump reads a run's listened channels and offers their messages to it.
type Pump struct {
	o    Options
	kick chan struct{}

	mu    sync.Mutex
	chans map[string]*listened // by Name
	// draining holds a channel unlistened while a batch of it was offered,
	// until that batch settles: a listen again in the meantime takes it back
	// still in flight, so the batch is not read and offered twice. A batch
	// only being read is dropped instead, and a listen again starts afresh.
	draining map[string]*listened
	wakes    []time.Time // the wakes the run took in the last minute
	// pendingWakes are waking deliveries offered and not yet settled. They
	// hold their place in the bound until settled, so offers made before
	// any of them is taken cannot pass it together.
	pendingWakes int
	// ownerWakes are the wakes the run took since its operator's last turn
	// (MaxWakesPerOwnerTurn); ceilingTold, whether OnWakeCeiling was told
	// since then.
	ownerWakes  int
	ceilingTold bool
}

// New returns a pump; Run starts it.
func New(o Options) *Pump {
	if o.BatchLimit <= 0 {
		o.BatchLimit = 16
	}
	if o.Retry <= 0 {
		o.Retry = 2 * time.Second
	}
	if o.Poll <= 0 {
		o.Poll = 30 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Parked == nil {
		o.Parked = func() bool { return false }
	}
	if o.Paused == nil {
		o.Paused = func() bool { return false }
	}
	return &Pump{o: o, kick: make(chan struct{}, 1), chans: map[string]*listened{}, draining: map[string]*listened{}}
}

// Listen adds ch, or changes its wake when the run listens to it already
// (the cursor then stays where it is). from says where a new listen starts.
func (p *Pump) Listen(ctx context.Context, ch Channel, from string) error {
	p.mu.Lock()
	if cur, ok := p.chans[ch.Name]; ok {
		if cur.key(p.o.RunID) == ch.key(p.o.RunID) {
			cur.Wake = ch.Wake
			p.mu.Unlock()
			p.Kick()
			return nil
		}
		// The name stands for another channel now (a workspace released and
		// opened again under its name has a new id): the old one is no
		// longer listened to, and this is a new listen.
		p.unlistenLocked(ch.Name)
	}
	if p.overLimit(ch) {
		p.mu.Unlock()
		return ErrLimit
	}
	p.mu.Unlock()

	if from == FromNow || from == "" {
		tail, err := p.o.Store.ChannelTailCursor(ctx, ch.TenantID, ch.Stored, ch.Scope, ch.ScopeID)
		if err != nil {
			return err
		}
		// A cursor at or past the tail (the run listened before) is kept.
		if tail != "" {
			if err := p.o.Store.ChannelAckAs(ctx, ch.key(p.o.RunID), tail); err != nil && !errors.Is(err, store.ErrChannelCursorRegression) {
				return err
			}
		}
	}

	p.mu.Lock()
	if _, ok := p.chans[ch.Name]; !ok {
		if p.overLimit(ch) {
			p.mu.Unlock()
			return ErrLimit
		}
		// A batch still in flight is taken back only for the same channel;
		// another channel's starts afresh and the old batch settles alone.
		if d, ok := p.draining[ch.Name]; ok && d.key(p.o.RunID) == ch.key(p.o.RunID) {
			delete(p.draining, ch.Name)
			d.Channel = ch
			p.chans[ch.Name] = d
		} else {
			p.chans[ch.Name] = &listened{Channel: ch}
		}
	}
	p.mu.Unlock()
	p.Kick()
	return nil
}

// overLimit reports whether a new listen of ch would pass MaxPerRun: only
// bounded channels count, and only a bounded one is refused. Called with mu
// held.
func (p *Pump) overLimit(ch Channel) bool {
	if p.o.MaxPerRun <= 0 || !ch.Bounded() {
		return false
	}
	n := 0
	for _, l := range p.chans {
		if l.Bounded() {
			n++
		}
	}
	return n >= p.o.MaxPerRun
}

// Unlisten stops reading the channel named name, and reports whether the run
// listened to it. Once it returns, nothing more is offered from the channel:
// a batch being read is dropped with the cursor before it. A delivery already
// offered still reaches the run and is settled.
func (p *Pump) Unlisten(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.unlistenLocked(name)
}

// unlistenLocked is Unlisten with mu held.
func (p *Pump) unlistenLocked(name string) bool {
	l, ok := p.chans[name]
	if ok && l.offered {
		p.draining[name] = l
	}
	delete(p.chans, name)
	return ok
}

// Listening returns the channels the run listens to.
func (p *Pump) Listening() []Channel {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Channel, 0, len(p.chans))
	for _, l := range p.chans {
		out = append(out, l.Channel)
	}
	return out
}

// OwnerTurn tells the pump the run's operator took a turn: the wakes counted
// against MaxWakesPerOwnerTurn start again from none, and a channel the
// ceiling held back is offered again at once.
func (p *Pump) OwnerTurn() {
	p.mu.Lock()
	held := p.ceilingTold
	p.ownerWakes, p.ceilingTold = 0, false
	if held {
		for _, l := range p.chans {
			l.notBefore = time.Time{}
		}
	}
	p.mu.Unlock()
	p.Kick()
}

// Kick makes the pump look again now: the run stopped waiting, or a channel
// was added.
func (p *Pump) Kick() {
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

// Backlog returns a delivery for each listened channel with messages waiting
// and none in flight, for the turn the run is starting. Each is settled by
// the loop as it takes it.
func (p *Pump) Backlog(ctx context.Context) []steer.Message {
	p.mu.Lock()
	var due []*listened
	for _, l := range p.chans {
		if !l.inflight {
			l.inflight = true
			due = append(due, l)
		}
	}
	p.mu.Unlock()

	var out []steer.Message
	for _, l := range due {
		m, ok := p.read(ctx, l, false)
		if !ok || !p.take(l) {
			p.release(l)
			continue
		}
		out = append(out, m)
	}
	return out
}

// take marks l's batch as offered, for the turn that asked for it, and
// reports whether it may be: not when the run stopped listening to l since.
func (p *Pump) take(l *listened) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	l.offered = p.chans[l.Name] == l
	return l.offered
}

// Run offers deliveries until ctx ends: when the run ends.
func (p *Pump) Run(ctx context.Context) {
	for ctx.Err() == nil {
		// Wakers are registered BEFORE the read, so a publish between the
		// read and the wait is not lost (channels.Bus.Register).
		wakers := p.register()
		wait := p.offerDue(ctx)
		p.wait(ctx, wakers, wait)
		p.unregister(wakers)
	}
}

type waker struct {
	stored string
	ch     chan struct{}
}

func (p *Pump) register() []waker {
	if p.o.Bus == nil {
		return nil
	}
	p.mu.Lock()
	seen := map[string]bool{}
	var names []string
	for _, l := range p.chans {
		if !seen[l.Stored] {
			seen[l.Stored] = true
			names = append(names, l.Stored)
		}
	}
	p.mu.Unlock()
	out := make([]waker, 0, len(names))
	for _, n := range names {
		out = append(out, waker{stored: n, ch: p.o.Bus.Register(n)})
	}
	return out
}

func (p *Pump) unregister(ws []waker) {
	for _, w := range ws {
		p.o.Bus.Unregister(w.stored, w.ch)
	}
}

func (p *Pump) wait(ctx context.Context, ws []waker, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	cases := make([]reflect.SelectCase, 0, len(ws)+3)
	cases = append(cases,
		reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())},
		reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(p.kick)},
		reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(t.C)})
	for _, w := range ws {
		cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(w.ch)})
	}
	reflect.Select(cases)
}

// offerDue offers what may be offered now, and returns how long to wait
// before looking again when nothing wakes the pump.
func (p *Pump) offerDue(ctx context.Context) time.Duration {
	wait := p.o.Poll
	if p.o.Paused() {
		return min(wait, p.o.Retry)
	}
	parked := p.o.Parked()
	now := p.o.Now()

	p.mu.Lock()
	var due []*listened
	for _, l := range p.chans {
		switch {
		case l.inflight:
			continue
		case now.Before(l.notBefore):
			wait = min(wait, l.notBefore.Sub(now))
			continue
		case parked && !l.Wake:
			// It comes with the next turn (Backlog); a kick says when.
			continue
		}
		l.inflight = true
		due = append(due, l)
	}
	p.mu.Unlock()

	for _, l := range due {
		// Read before reserving: the read commits nothing (settle does), and
		// a place reserved for an empty channel would refuse a background
		// child's end wake (RFC IA) that came during the read.
		m, ok := p.read(ctx, l, parked)
		if !ok {
			p.release(l)
			continue
		}
		if parked {
			if hold, ok := p.reserveWake(now); !ok {
				p.holdBack(l, hold)
				wait = min(wait, hold.Sub(now))
				continue
			}
		}
		offered, listening := p.offer(l, m)
		if offered {
			continue
		}
		// Not on the queue, so never settled: free it here.
		if parked {
			p.unreserveWake()
		}
		if !listening {
			p.release(l)
			continue
		}
		p.holdBack(l, now.Add(p.o.Retry))
		wait = min(wait, p.o.Retry)
	}
	return max(wait, 10*time.Millisecond)
}

// offer puts m, read for l, on the run's queue unless the run stopped
// listening to l since the pass chose it. The check and the push are one step
// under mu, so nothing is offered from a channel once Unlisten has returned.
// Offer must therefore not block or call the pump back.
func (p *Pump) offer(l *listened, m steer.Message) (offered, listening bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.chans[l.Name] != l {
		return false, false
	}
	l.offered = p.o.Offer(m)
	return l.offered, true
}

// reserveWake reports whether a waking delivery may end a park now, and when
// to look again if not. A yes holds a place in the bound until the delivery
// is settled (or not offered after all: unreserveWake).
func (p *Pump) reserveWake(now time.Time) (time.Time, bool) {
	if p.o.WakeAllowed != nil {
		if err := p.o.WakeAllowed(); err != nil {
			slog.Info("channellisten: a wake waits: the run's budget is spent", "run_id", p.o.RunID, "err", err)
			return now.Add(time.Minute), false
		}
	}
	shared := p.o.OwnerWakes
	if shared != nil {
		switch shared.ReserveWake() {
		case WakePending:
			return now.Add(p.o.Retry), false
		case WakeAtCeiling:
			p.mu.Lock()
			p.ceilingTold = true // OwnerTurn offers what it held back at once
			p.mu.Unlock()
			return now.Add(time.Minute), false
		}
	} else if hold, held, tell := p.ownerCeiling(now); held {
		if tell && p.o.OnWakeCeiling != nil {
			p.o.OnWakeCeiling() // off the lock: it may log or write
		}
		return hold, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	cut := now.Add(-time.Minute)
	kept := p.wakes[:0]
	for _, w := range p.wakes {
		if w.After(cut) {
			kept = append(kept, w)
		}
	}
	p.wakes = kept
	if p.o.MaxWakesPerMinute <= 0 || len(p.wakes)+p.pendingWakes < p.o.MaxWakesPerMinute {
		p.pendingWakes++
		return now, true
	}
	if shared != nil {
		shared.SettleWake(false) // the minute's bound refused: give the place back
	}
	if len(p.wakes) == 0 {
		// Every place is held by an offer not yet settled.
		return now.Add(p.o.Retry), false
	}
	return p.wakes[0].Add(time.Minute), false
}

// ownerCeiling reports whether MaxWakesPerOwnerTurn holds a wake back now,
// until when, and whether this is the first hold since the operator's last
// turn (OnWakeCeiling is told once).
func (p *Pump) ownerCeiling(now time.Time) (until time.Time, held, tell bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	max := p.o.MaxWakesPerOwnerTurn
	if max <= 0 || p.ownerWakes+p.pendingWakes < max {
		return time.Time{}, false, false
	}
	if p.ownerWakes < max {
		// The last places are held by offers not yet settled.
		return now.Add(p.o.Retry), true, false
	}
	tell = !p.ceilingTold
	p.ceilingTold = true
	// Looked at again each minute; OwnerTurn lifts it at once.
	return now.Add(time.Minute), true, tell
}

func (p *Pump) unreserveWake() {
	p.mu.Lock()
	p.pendingWakes--
	p.mu.Unlock()
	if p.o.OwnerWakes != nil {
		p.o.OwnerWakes.SettleWake(false)
	}
}

// settleWake turns a reserved wake into a taken one, or gives its place back.
func (p *Pump) settleWake(now time.Time, taken bool) {
	p.mu.Lock()
	p.pendingWakes--
	if taken {
		p.wakes = append(p.wakes, now)
		p.ownerWakes++
	}
	p.mu.Unlock()
	if p.o.OwnerWakes != nil {
		p.o.OwnerWakes.SettleWake(taken)
	}
}

func (p *Pump) holdBack(l *listened, until time.Time) {
	p.mu.Lock()
	l.inflight, l.offered = false, false
	l.notBefore = until
	p.undrain(l)
	p.mu.Unlock()
}

func (p *Pump) release(l *listened) {
	p.mu.Lock()
	l.inflight, l.offered = false, false
	p.undrain(l)
	p.mu.Unlock()
}

// undrain forgets an unlistened channel once its last batch has settled.
// Called with mu held.
func (p *Pump) undrain(l *listened) {
	if p.draining[l.Name] == l {
		delete(p.draining, l.Name)
	}
}

// read reads l's next batch from the run's committed cursor and returns it as
// a delivery, or false when nothing waits (or the read failed). waking marks
// one offered to a parked run: it counts as a wake if the run takes it. A
// run held for review is parked too and refuses it, and that is no wake.
func (p *Pump) read(ctx context.Context, l *listened, waking bool) (steer.Message, bool) {
	// Listen may change the channel's wake while it is in flight: read a copy.
	p.mu.Lock()
	ch := l.Channel
	p.mu.Unlock()
	key := ch.key(p.o.RunID)
	from, err := p.o.Store.ChannelCommittedCursorAs(ctx, key)
	if err != nil {
		slog.Warn("channellisten: read the cursor", "run_id", p.o.RunID, "channel", ch.Name, "err", err)
		return steer.Message{}, false
	}
	msgs, next, err := p.o.Store.ChannelReadAs(ctx, key, from, p.batchLimit(ch))
	if err != nil {
		slog.Warn("channellisten: read the channel", "run_id", p.o.RunID, "channel", ch.Name, "err", err)
		return steer.Message{}, false
	}
	if len(msgs) == 0 {
		return steer.Message{}, false
	}
	batch := &steer.ChannelBatch{Channel: ch.Name, Stored: ch.Stored, Wake: ch.Wake, RunUser: p.o.UserID, Messages: make([]steer.ChannelItem, 0, len(msgs))}
	for _, m := range msgs {
		batch.Messages = append(batch.Messages, steer.ChannelItem{ID: m.ID, Publisher: m.PublishedByUserID, Payload: string(m.Payload), Role: surfaceRoleOf(ch.Stored, m.Origin), ActingFor: surfaceActingFor(ch.Stored, m.Origin)})
	}
	var once sync.Once
	settle := func(recorded bool) {
		once.Do(func() { p.settle(l, ch, key, next, recorded, waking, len(batch.Messages)) })
	}
	return steer.Message{Kind: steer.KindChannel, EnqueuedAt: p.o.Now(), Channel: batch, Settle: settle}, true
}

// settle commits a recorded batch's cursor, or holds back a refused one.
// Called by the loop, once per delivery it read.
func (p *Pump) settle(l *listened, ch Channel, key store.ChannelCursorKey, next string, recorded, waking bool, n int) {
	if waking {
		p.settleWake(p.o.Now(), recorded)
		if recorded && p.o.OnWake != nil {
			p.o.OnWake(ch, n)
		}
	}
	if recorded {
		// The context of the run may be ending: the commit is what keeps the
		// batch from being delivered again, so it is not tied to it.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := p.o.Store.ChannelAckAs(ctx, key, next)
		cancel()
		if err != nil && !errors.Is(err, store.ErrChannelCursorRegression) {
			slog.Warn("channellisten: commit the cursor (the batch will be delivered again)", "run_id", p.o.RunID, "channel", ch.Name, "err", err)
		}
		p.release(l)
	} else {
		p.holdBack(l, p.o.Now().Add(p.o.Retry))
	}
	p.Kick()
}

// surfaceRoleOf is the role a stored message's origin records for a person
// of a shared surface (RFC IH §6.6), read only on a workspace's own channel,
// where only the core's intake writes it.
func surfaceRoleOf(stored, origin string) string {
	if !strings.HasPrefix(stored, wsspec.ChannelPrefix) {
		return ""
	}
	role, _ := wsspec.SurfaceRoleOf(origin)
	return role
}

// surfaceActingFor is the user a stored message's origin records an agent
// member of a shared surface acted for (RFC IH §6.10), read only on a
// workspace's own channel, where only the core's intake writes it.
func surfaceActingFor(stored, origin string) string {
	if !strings.HasPrefix(stored, wsspec.ChannelPrefix) {
		return ""
	}
	u, _ := wsspec.SurfaceActingFor(origin)
	return u
}
