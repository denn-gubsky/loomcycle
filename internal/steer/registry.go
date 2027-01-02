// Package steer implements the in-memory per-run input registry for operator
// "steering" — unsolicited instructions injected into an in-flight run's
// conversation between iterations (Claude-Code-style interjection).
//
// It mirrors internal/cancel: an in-memory map (run_id → live handle) that
// vanishes when the process exits; the run's transcript (persisted user_input
// events) is the durable record. Two differences from cancel/interruption:
//   - Direction: cancel + interruption are agent- or lifecycle-initiated;
//     steering is OPERATOR-initiated and asynchronous (the operator produces
//     while the loop consumes).
//   - Mechanism: a buffered channel per run (not a one-shot bus.Wait), so the
//     producing HTTP handler is decoupled from the consuming loop goroutine
//     and ordering + multiple queued messages are preserved.
//
// Keyed by run_id (not agent_id): a steering message targets one in-flight
// run, and the loop knows its run_id. Cross-replica delivery (a Push that
// lands on a replica not running the target) is the ClusterSteerer seam —
// nil here = single-replica (local miss → ErrRunNotFound).
package steer

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// ErrRunNotFound is returned by Push when no in-flight run is registered for
// the run_id (and, in cluster mode, no replica owns it). HTTP maps it to 404.
var ErrRunNotFound = errors.New("steer: no in-flight run for run_id")

// ErrQueueFull is returned by Push when the run's buffer is full — the
// operator is outpacing the loop's drain. HTTP maps it to 429 (retry).
var ErrQueueFull = errors.New("steer: run input queue full")

// KindCompact marks a Message as a context-compaction control rather than an
// operator steering turn (RFC: interactive context compaction). The loop, on
// draining a compact Message, REPLACES its in-memory conversation with a
// summary pair built from Text instead of appending Text as a user turn. The
// empty Kind ("") is the default — an ordinary steering/continuation message.
const KindCompact = "compact"

// KindApprove and KindReject are an operator's verdict on a run held for
// review. Approve lets the held run complete. Reject with Text sends Text back
// as feedback, and the run revises and is held again. Reject with no Text ends
// the run rejected. Only a run parked for review acts on a verdict: every other
// consumer of the queue drops one, so a verdict can never be read as an
// operator turn.
const (
	KindApprove = "approve"
	KindReject  = "reject"
)

// SourceRetune is the Source of a verdict the server sends because review was
// turned off while the run was held: it releases the hold, and nobody approved
// the answer.
const SourceRetune = "retune"

// IsVerdict reports whether m is a review verdict rather than a turn or a
// compaction.
func (m Message) IsVerdict() bool { return m.Kind == KindApprove || m.Kind == KindReject }

// KindRelease ends an interactive park whose run was just retuned to stop
// parking, so it finishes now rather than at its next message. Only a park
// acts on it, and only once the run no longer parks; every other consumer of
// the queue drops it. It is never the operator's turn.
const KindRelease = "release"

// IsControl reports whether m only steers a hold or a park — a verdict or a
// release — and carries no input for the run.
func (m Message) IsControl() bool { return m.IsVerdict() || m.Kind == KindRelease }

// KindChannel is a delivery from a channel the run listens to (RFC HL §1):
// messages other parties published, put into the run by the runtime. It is
// never the operator's turn. The loop appends it as a fenced turn of its own
// and reports through Settle whether it did, so the deliverer commits the
// run's cursor only for what the run took.
//
// A delivery is local to the replica running the run: Settle is a function
// and cannot cross the backplane, so Push never routes one elsewhere.
const KindChannel = "channel"

// IsChannel reports whether m is a channel delivery.
func (m Message) IsChannel() bool { return m.Kind == KindChannel }

// SettleChannel tells the deliverer what became of a channel delivery:
// recorded is true when the run appended it to its conversation, false when
// it refused it (held for review, no iteration left, parked and the channel
// does not wake it), so it stays in the channel to be offered again. Every
// path that reads a delivery from the queue calls it exactly once.
func (m Message) SettleChannel(recorded bool) {
	if m.Settle != nil {
		m.Settle(recorded)
	}
}

// ChannelBatch is what one delivery carries: messages of one channel, oldest
// first.
type ChannelBatch struct {
	// Channel is the name the run listens under, as the agent wrote it.
	Channel string
	// Stored is the name its messages are stored under. Only a workspace's
	// own channel (wsspec.ChannelPrefix) has its sentinel publishers named
	// for what they are (RFC HL B6).
	Stored string
	// Wake is whether the channel was listened to with wake: such a delivery
	// may end a park.
	Wake bool
	// RunUser is the user of the run the batch is for: a person of a
	// shared surface who is not it is never named as the run's user (RFC
	// IH §6.6). "" on a turn recorded before it.
	RunUser  string
	Messages []ChannelItem
}

// ChannelItem is one channel message. Publisher is the runtime's record of
// who published it, not anything the publisher wrote; Payload is what the
// publisher wrote and is untrusted.
type ChannelItem struct {
	ID        string
	Publisher string
	Payload   string
	// Role is the role the person held on a shared surface when the core
	// published the message (RFC IH §6.6): the runtime's record, from the
	// stored message's origin, never the payload. "" elsewhere.
	Role string
	// ActingFor is the user an agent member of a shared surface acted for
	// (RFC IH §6.10), from the stored origin as Role is; its Role is then
	// "agent". "" elsewhere.
	ActingFor string
}

// Message is one operator-injected steering instruction (Kind == "") or a
// control message (e.g. KindCompact). Carried over the same per-run queue so
// the loop applies it at its next iteration / park boundary.
type Message struct {
	Text       string
	Source     string // "api" | "webui" — resolved at the auth boundary, never the wire
	EnqueuedAt time.Time
	// SentBy is the subject of the person who sent it, of the tenant
	// SentByTenant, resolved from their sign-in and never from the wire. Empty
	// for the runtime, an agent and a caller with no sign-in.
	SentBy, SentByTenant string
	// Kind discriminates the message. "" = an operator turn (append Text as a
	// user message). KindCompact = replace the conversation with a summary
	// built from Text. New kinds extend this without changing the queue plumbing.
	Kind string
	// KeepN / KeepFirst accompany a KindCompact control: keep the last KeepN
	// messages verbatim and pin the first user turn when KeepFirst. Computed by
	// the server (snapped to a clean boundary) so the loop applies them verbatim.
	KeepN     int
	KeepFirst bool
	// Round, on a verdict, is the review round it rules on: a hold at another
	// round discards it. 0 rules on whatever is held.
	Round int
	// Content, when set, is an operator turn given as content blocks
	// (trusted-text and untrusted-block) instead of Text alone: the loop
	// fences each untrusted-block exactly as one in a run's prompt (RFC HE,
	// owner ruling 2026-11-24). Text then holds the turn as the model reads
	// it, fences included, for whatever reads only Text (a stateful
	// provider, an error naming the turn).
	Content []Block
	// Channel and Settle accompany a KindChannel delivery. Settle is called
	// once by whichever path reads the message (see SettleChannel). Neither
	// is serialised: a delivery never leaves the replica.
	Channel *ChannelBatch
	Settle  func(recorded bool)
	// SuggestionUsed and SkipSuggestion accompany an operator turn (RFC IS):
	// the turn took the suggestion shown at the park (which resets the
	// run's unused-suggestion count), and the next park makes no suggestion
	// call. Both are the client's word about its own UI, never a trust input.
	SuggestionUsed bool
	SkipSuggestion bool
}

// Block is one content block of an operator turn: Type is "trusted-text" (or
// "") or "untrusted-block"; Kind labels an untrusted-block's source.
type Block struct {
	Type string `json:"type"`
	Kind string `json:"kind,omitempty"`
	Text string `json:"text"`
}

// Entry is the live handle for one run's steering queue.
type Entry struct {
	RunID     string
	AgentID   string
	SessionID string
	UserID    string
	// VerdictsOnly marks a run that takes nothing but a review verdict: a
	// sub-agent the Agent tool started, which its parent drives. It is given a
	// queue only so a hold can be ruled on; a steer, a compaction or any other
	// message is refused as if the run were not live.
	VerdictsOnly bool
	ch           chan Message
	// parked reports whether the run is currently parked at end_turn awaiting
	// operator input (an interactive run between turns) vs. actively mid-turn.
	// A pointer so the value-copied Entry returned by Get still observes
	// updates. Flipped by SetParked (driven by the run's awaiting_input /
	// resume events); read by IsParked for the compaction boundary gate.
	parked *atomic.Bool
	// suggestion is the suggested next message shown at the run's current
	// park (RFC IS), nil when none. Live state only: a suggestion is never
	// persisted, so a re-attaching stream reads it from here. A pointer, as
	// parked is, so the value-copied Entry shares it.
	suggestion *atomic.Pointer[Suggestion]
	// closed is set by CloseIfEmpty when the run has read its queue for the
	// last time: every later push is refused as if the run had ended. Written
	// and read only under the registry lock (see offer).
	closed bool
	// input tells a tool call blocked inside the run (Context op=wait) that
	// something arrived for it, without taking it off the queue. A pointer,
	// as parked is, so the value-copied Entry shares it.
	input *inputSignal
}

// inputSignal wakes a waiter when input arrives for a run (RFC II). Each
// arrival closes the current channel and installs a fresh one, so a waiter
// that fetched the channel before an arrival sees it closed.
type inputSignal struct {
	mu sync.Mutex
	ch chan struct{}
}

func (s *inputSignal) current() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ch
}

func (s *inputSignal) wake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.ch)
	s.ch = make(chan struct{})
}

// Closed reports whether the run has closed its queue: it is finishing, and
// takes nothing more.
func (e Entry) Closed() bool { return e.closed }

// offer puts m on the run's queue. A message the run refuses gets
// ErrRunNotFound, so a refusal reads exactly like a run that has ended.
//
// The caller must hold the registry lock (read is enough). Holding it across
// the closed check AND the send is what makes CloseIfEmpty, which takes the
// write lock, atomic with respect to a push: no message can land between its
// emptiness check and the close.
func (e Entry) offer(m Message) (bool, error) {
	if e.closed || (e.VerdictsOnly && !m.IsVerdict()) {
		return false, ErrRunNotFound
	}
	select {
	case e.ch <- m:
		// After the send, so a waiter that misses the wake sees the message
		// in the queue (Signal.InputWatch reads both under the lock).
		if e.input != nil && !m.IsControl() {
			e.input.wake()
		}
		return true, nil
	default:
		return false, ErrQueueFull
	}
}

// ClusterSteerer is the cross-replica fallback (mirror of
// cancel.ClusterCanceller). When set, a Push that misses the local map
// delegates to PushRemote, which routes by runs.replica_id over the backplane.
// Nil = single-replica mode; a local miss returns ErrRunNotFound directly.
// The interface lives here so this package stays free of internal/coord.
type ClusterSteerer interface {
	PushRemote(ctx context.Context, runID string, m Message) (delivered bool, found bool, err error)
}

// Registry maps run_id → buffered steering channel. Safe for concurrent use
// by the HTTP handler goroutines and the run goroutines that deregister on
// completion.
type Registry struct {
	mu      sync.RWMutex
	entries map[string]Entry
	cap     int
	cluster ClusterSteerer // nil in single-replica mode
}

// NewRegistry returns an empty registry. perRunCap is the per-run buffer
// depth (<=0 → default 16) — a bound so an operator can't unbounded-buffer
// against a stuck run; a full buffer surfaces as ErrQueueFull → 429.
func NewRegistry(perRunCap int) *Registry {
	if perRunCap <= 0 {
		perRunCap = 16
	}
	return &Registry{entries: make(map[string]Entry), cap: perRunCap}
}

// SetClusterSteerer installs the cross-replica fallback. Called from main.go
// in cluster mode after the backplane is wired; not designed for mid-flight
// swaps.
func (r *Registry) SetClusterSteerer(c ClusterSteerer) {
	r.mu.Lock()
	r.cluster = c
	r.mu.Unlock()
}

// Register installs a steering queue for a run and returns the receive side
// the loop drains plus a deregister func (defer it so even a panic cleans
// up). A run terminating deregisters; a Push after that returns ErrRunNotFound.
func (r *Registry) Register(e Entry) (<-chan Message, func()) {
	ch := make(chan Message, r.cap)
	e.ch = ch
	e.parked = &atomic.Bool{}
	e.suggestion = &atomic.Pointer[Suggestion]{}
	e.input = &inputSignal{ch: make(chan struct{})}
	r.mu.Lock()
	r.entries[e.RunID] = e
	r.mu.Unlock()
	return ch, func() {
		r.mu.Lock()
		// Guard against clobbering a newer entry that reused the run_id
		// (shouldn't happen — run_ids are unique — but cheap insurance).
		if cur, ok := r.entries[e.RunID]; ok && cur.ch == ch {
			delete(r.entries, e.RunID)
		}
		r.mu.Unlock()
	}
}

// Push enqueues a message for run_id. Returns:
//   - (true, nil)              delivered to the local buffer (or a remote replica)
//   - (false, ErrQueueFull)    local buffer full
//   - (false, ErrRunNotFound)  no local entry and no cluster route
//
// A run that has closed its queue (CloseIfEmpty) refuses with ErrRunNotFound,
// locally, without asking the cluster: the run is here, and finishing.
func (r *Registry) Push(ctx context.Context, runID string, m Message) (bool, error) {
	r.mu.RLock()
	e, ok := r.entries[runID]
	cluster := r.cluster
	if ok {
		delivered, err := e.offer(m)
		r.mu.RUnlock()
		return delivered, err
	}
	r.mu.RUnlock()
	if cluster == nil || m.IsChannel() {
		// A delivery is offered only to a run on this replica: its Settle
		// cannot travel to another one.
		return false, ErrRunNotFound
	}
	// A verdict-only run on another replica refuses there (PushLocal).
	delivered, found, err := cluster.PushRemote(ctx, runID, m)
	if err != nil {
		return false, err
	}
	if !found {
		return false, ErrRunNotFound
	}
	return delivered, nil
}

// PushLocal is Push without cluster delegation — for a cluster subscriber
// dispatching an inbound backplane event to the local registry (mirror of
// cancel.CancelLocal; using Push there would re-broadcast on a local miss).
// found=false on a local miss; delivered=false (found=true) on a full buffer.
// closed=true (found=true) when the run is here but has closed its queue: the
// owner answers that, so the sender can refuse at once as it would for a run
// that has ended, rather than wait out its ack timeout.
func (r *Registry) PushLocal(runID string, m Message) (delivered, found, closed bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.entries[runID]
	if !ok || (e.VerdictsOnly && !m.IsVerdict()) {
		return false, false, false
	}
	if e.closed {
		return false, true, true
	}
	delivered, _ = e.offer(m)
	return delivered, true, false
}

// CloseIfEmpty closes run_id's queue to new messages if nothing is waiting in
// it, and reports whether it did. A run calls it at its last read of the
// queue, as it finishes: from then on a push is refused as if the run had
// ended, rather than accepted into a queue nobody will read again.
//
// false means a message is waiting. The caller reads it and answers it, then
// tries again; the queue is never closed on an unread message. Done under the
// write lock, so a push lands either before the check (and is seen) or after
// the close (and is refused), never in between.
//
// An unregistered run_id reports true: nothing can be delivered to it here.
func (r *Registry) CloseIfEmpty(runID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[runID]
	if !ok {
		return true
	}
	if len(e.ch) > 0 {
		return false
	}
	e.closed = true
	r.entries[runID] = e
	return true
}

// Clustered reports whether a push that misses locally is routed to the
// replica that owns the run.
func (r *Registry) Clustered() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cluster != nil
}

// Get returns the live entry for run_id (and a presence bool). Used by the
// HTTP handler to resolve the run's session for the tenant-ownership gate
// before pushing. The returned Entry's channel is unexported, so callers
// can only read its metadata (RunID/SessionID/UserID/AgentID).
func (r *Registry) Get(runID string) (Entry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.entries[runID]
	return e, ok
}

// Count returns the number of live entries. Test/diagnostic helper.
func (r *Registry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.entries)
}

// SetParked records whether a registered run is parked at end_turn awaiting
// input. Driven by the run's awaiting_input event (true) and the events that
// signal it resumed work (false). No-op for an unregistered run_id.
func (r *Registry) SetParked(runID string, parked bool) {
	r.mu.RLock()
	e, ok := r.entries[runID]
	r.mu.RUnlock()
	if ok && e.parked != nil {
		e.parked.Store(parked)
	}
}

// Suggestion is a suggested next message shown at a park (RFC IS). Each one
// is its own value: a reader tells a new one from one it has seen by pointer.
type Suggestion struct {
	Text      string
	SinceTurn int
}

// SetSuggestion records the suggestion shown at a registered run's current
// park, or clears it (nil). No-op for an unregistered run_id.
func (r *Registry) SetSuggestion(runID string, sg *Suggestion) {
	r.mu.RLock()
	e, ok := r.entries[runID]
	r.mu.RUnlock()
	if ok && e.suggestion != nil {
		e.suggestion.Store(sg)
	}
}

// CurrentSuggestion is the suggestion shown at a LOCALLY-registered run's
// current park, or nil.
func (r *Registry) CurrentSuggestion(runID string) *Suggestion {
	r.mu.RLock()
	e, ok := r.entries[runID]
	r.mu.RUnlock()
	if !ok || e.suggestion == nil {
		return nil
	}
	return e.suggestion.Load()
}

// IsParked reports whether a LOCALLY-registered run is parked awaiting input —
// the safe boundary for context compaction. False when the run_id is unknown
// locally (terminated, or owned by another replica): the caller treats those
// via the terminal / cross-replica paths, not as "parked here".
func (r *Registry) IsParked(runID string) bool {
	r.mu.RLock()
	e, ok := r.entries[runID]
	r.mu.RUnlock()
	return ok && e.parked != nil && e.parked.Load()
}

// Signal is a run's view of its own queue for a tool call that blocks inside
// the run (Context op=wait, RFC II): it reports input the loop has not taken
// yet and never takes it, so the loop still delivers it at its next iteration
// boundary as usual.
//
// One Signal belongs to one run: it also carries whether a wait of that run
// ended on input, which the stateful loop asks (TakeWaitEnded).
type Signal struct {
	r         *Registry
	runID     string
	waitEnded atomic.Bool
}

// NoteWaitEnded records that a tool call of the run stopped waiting because of
// input in its queue.
func (s *Signal) NoteWaitEnded() {
	if s != nil {
		s.waitEnded.Store(true)
	}
}

// TakeWaitEnded reports whether a wait ended on input since it was last asked,
// and clears that.
func (s *Signal) TakeWaitEnded() bool { return s != nil && s.waitEnded.Swap(false) }

// Signal returns runID's Signal; nil on a nil registry or an empty run id.
// The run's entry is looked up on every InputWatch, so a Signal made before
// the run registers, or used after it deregisters, is safe.
func (r *Registry) Signal(runID string) *Signal {
	if r == nil || runID == "" {
		return nil
	}
	return &Signal{r: r, runID: runID}
}

// InputWatch returns a channel closed when input next arrives for the run,
// and whether input is already waiting in its queue. A review verdict is not
// input here: only a run parked for review reads one. With no live entry the
// channel is nil, which never fires.
func (s *Signal) InputWatch() (arrived <-chan struct{}, waiting bool) {
	if s == nil {
		return nil, false
	}
	s.r.mu.RLock()
	defer s.r.mu.RUnlock()
	e, ok := s.r.entries[s.runID]
	if !ok || e.input == nil {
		return nil, false
	}
	// The channel before the length: a push between the two either shows in
	// the length or closes the channel fetched here.
	arrived = e.input.current()
	return arrived, !e.VerdictsOnly && len(e.ch) > 0
}
