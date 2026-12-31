// Package cancel implements the in-memory registry that maps an
// agent_id to a context.CancelCauseFunc, so an external HTTP request
// can cancel a still-running loop.
//
// Why in-memory: the registry holds a goroutine-safe mapping that
// vanishes when the loomcycle process exits. Persistent recording
// (status=running rows in the store) is the durable source of truth;
// the registry is the live-cancellation surface bolted on top. A
// process restart loses the cancelFns but leaves the DB intact, which
// is the correct shape — the runs they referenced were torn down by
// the same restart.
//
// Trust + scope:
//   - Bearer-only at the HTTP layer (matches the existing pattern).
//     Per-user authorization is the host application's responsibility.
//   - agent_id uniqueness is ENFORCED here, not at the DB level —
//     historical rows can share an agent_id (a caller may legitimately
//     reuse it after the previous run terminated). Two simultaneously
//     active runs sharing one agent_id is a programming error and is
//     refused via ErrInUse.
//
// Lifecycle:
//
//	┌────────────────────────────────────────────────────────────────┐
//	│ HTTP req in →  Server creates session+run → Register(agentID)  │
//	│                          │                                     │
//	│                          ▼                                     │
//	│              ┌─ loop.Run(runCtx) ──────────────┐                │
//	│              │  (subloops inherit runCtx —     │                │
//	│              │   parent cancel cascades)       │                │
//	│              └─────────────────────────────────┘                │
//	│                          │                                     │
//	│                          ▼                                     │
//	│              FinishRun (writes terminal status)                 │
//	│                          │                                     │
//	│                          ▼                                     │
//	│              release()  ← what Register returned, deferred so   │
//	│                           even panics release cleanly          │
//	└────────────────────────────────────────────────────────────────┘
//
// Cancel from a separate request:
//
//	POST /v1/agents/<id>/cancel
//	↓
//	Registry.Cancel("a_id", "user_clicked_stop")
//	↓
//	1. cancelFn(ErrCancelledByAPI) — runCtx becomes cancelled with cause
//	2. Walk children: each direct child's cancelFn fires too
//	   (recursively descends because each child's cancelFn ALSO triggers
//	   ITS subtree's ctx cascade)
//	3. Loop iterations exit on next ctx check; FinishRun sees the cause
//	   and writes RunCancelled (rather than RunFailed) via the cause-
//	   aware logic in server.finishRun.
package cancel

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrCancelledByAPI is the cause attached to runCtx when the cancel
// API is invoked. The HTTP server's finishRun checks this via
// `errors.Is(context.Cause(runCtx), ErrCancelledByAPI)` and writes
// status=cancelled rather than the default failed.
//
// Distinguishing API-cancel from client-disconnect (which produces
// context.Canceled with no cause) matters: the former is a deliberate
// terminal state worth recording; the latter is a transport hiccup
// that should still mark the run as failed (or completed if the loop
// happened to finish first).
var ErrCancelledByAPI = errors.New("cancelled by api")

// ErrInUse is returned by Register when an agent_id is already mapped
// to a still-active run. The HTTP layer surfaces this as a 409.
var ErrInUse = errors.New("agent_id already registered")

// Entry is one row in the registry — the live cancel handle plus the
// metadata needed for cascade lookups and observability.
type Entry struct {
	AgentID       string
	RunID         string
	SessionID     string
	UserID        string
	ParentAgentID string
	StartedAt     time.Time
	cancelFn      context.CancelCauseFunc
	// reg is this registration's identity: what Register's release compares,
	// so it removes its own entry and no later one under the same agent id.
	reg *registration
}

// registration is one Register call. Non-empty, so that no two share an address.
type registration struct{ _ byte }

// CancelResult is what Cancel returns: whether the cancel actually
// fired, the reason text recorded, and the agent_ids of every direct
// or transitive child that was cancelled as part of the cascade.
//
// Idempotency: a Cancel of an already-released agent_id returns
// {Cancelled: false, Cascaded: nil} — the caller's HTTP response
// becomes "already terminated" with whatever status the store records.
type CancelResult struct {
	Cancelled bool
	Reason    string
	Cascaded  []string
}

// ClusterCanceller is the v0.12.2 Phase 3 fallback for cross-replica
// cancel. When set on a Registry, a Cancel that misses the local
// in-process map delegates to CancelRemote — which broadcasts on the
// backplane, awaits an ack from the owning replica, and returns the
// CancelResult shape the local fast-path would have returned. Nil =
// single-replica mode; local miss returns false directly (v0.11.x
// behaviour, byte-identical).
//
// The interface lives here (not in internal/coord) so the cancel
// package stays free of the coord dependency. internal/coord
// implements this interface on a CancelCoordinator type that wraps
// the backplane.
type ClusterCanceller interface {
	CancelRemote(ctx context.Context, agentID, reason string) (CancelResult, bool, error)
}

// Registry maps agent_id → live cancel handle. Safe for concurrent
// use by the HTTP handler goroutines AND the run goroutines that
// deregister on completion.
type Registry struct {
	mu               sync.RWMutex
	entries          map[string]Entry
	clusterCanceller ClusterCanceller // nil in single-replica mode
}

// NewRegistry returns an empty registry. The HTTP server constructs
// one at boot and threads it through every handler that creates a run.
func NewRegistry() *Registry {
	return &Registry{entries: make(map[string]Entry)}
}

// SetClusterCanceller installs the v0.12.2 cross-replica fallback.
// Called from main.go in cluster mode after the backplane is wired.
// Safe to call once during boot; not designed for mid-flight swaps.
func (r *Registry) SetClusterCanceller(c ClusterCanceller) {
	r.mu.Lock()
	r.clusterCanceller = c
	r.mu.Unlock()
}

// Register adds an agent_id → entry mapping. Returns ErrInUse if the
// agent_id is already mapped to an active run. The caller MUST call the
// returned release when the run terminates (typically via `defer` so even
// panics clean up); it is nil when Register fails.
//
// release removes only the entry this call added. A cancel frees the agent_id
// at once, while the cancelled run is still winding down, so a new run may hold
// the id by the time the old one's teardown runs; removing by id took the new
// run's entry away, and no cancel, wall-clock limit or cascade reached it.
// Idempotent, and a no-op once a cancel removed the entry.
//
// The cancelFn passed in must be the result of context.WithCancelCause
// — Cancel invokes it with ErrCancelledByAPI as the cause.
func (r *Registry) Register(e Entry, cancelFn context.CancelCauseFunc) (release func(), err error) {
	if e.AgentID == "" {
		return nil, errors.New("registry: agent_id is required")
	}
	if cancelFn == nil {
		return nil, errors.New("registry: cancelFn is required")
	}
	e.cancelFn = cancelFn
	e.reg = &registration{}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.entries[e.AgentID]; exists {
		return nil, ErrInUse
	}
	r.entries[e.AgentID] = e
	return func() { r.release(e.AgentID, e.reg) }, nil
}

// release removes the entry under agentID if it is still registration reg.
func (r *Registry) release(agentID string, reg *registration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cur, ok := r.entries[agentID]; ok && cur.reg == reg {
		delete(r.entries, agentID)
	}
}

// Get returns the entry for an agent_id, or zero value + false. Used
// by the GET /v1/agents/{agent_id} endpoint to determine "is this run
// still in flight?" — when present, the answer is yes (the live entry
// has not been released). When absent, the endpoint falls back to
// the store to surface the terminal status.
func (r *Registry) Get(agentID string) (Entry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.entries[agentID]
	return e, ok
}

// CancelLocal is identical to Cancel except it NEVER delegates to the
// cluster canceller on local miss. v0.12.2 RunCancelSubscriber uses
// this to dispatch incoming backplane events to the local registry —
// using Cancel would re-broadcast on local miss (the registry's
// ClusterCanceller is set), producing a O(replicas × timeout)
// broadcast storm of cancel events that nobody can honor.
//
// Returns (CancelResult, true) on local hit (with cascade), or
// (CancelResult{}, false) on local miss. The caller treats false as
// "not on this replica" and silently skips — the owning replica's
// subscriber will handle it.
func (r *Registry) CancelLocal(agentID, reason string) (CancelResult, bool) {
	return r.cancelLocal(agentID, "", reason)
}

// CancelLocalRun is CancelLocal for ONE run: it cancels the entry under
// agentID only if that entry is run runID, and reports a miss otherwise.
//
// An agent id outlives a run — a continuation, or a caller that names its own,
// registers the next run under the same id. Something that decides to cancel
// "this run" some time after it started (a run's own lifetime limit) must not
// reach whichever run holds the id by then. The check and the removal happen
// under one lock, so no other run can take the id between them.
func (r *Registry) CancelLocalRun(agentID, runID, reason string) (CancelResult, bool) {
	if runID == "" {
		return CancelResult{}, false
	}
	return r.cancelLocal(agentID, runID, reason)
}

// cancelLocal cancels the local entry under agentID and its descendants.
// onlyRunID, when set, limits it to an entry for that run.
func (r *Registry) cancelLocal(agentID, onlyRunID, reason string) (CancelResult, bool) {
	cause := ErrCancelledByAPI
	if reason != "" || onlyRunID != "" {
		cause = &cancelWithReason{reason: reason, notAsked: onlyRunID != ""}
	}
	r.mu.Lock()
	root, ok := r.entries[agentID]
	if !ok || (onlyRunID != "" && root.RunID != onlyRunID) {
		r.mu.Unlock()
		return CancelResult{}, false
	}
	delete(r.entries, agentID)
	r.mu.Unlock()
	root.cancelFn(cause)

	cascaded := []string{}
	queue := []string{agentID}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		r.mu.Lock()
		var children []Entry
		for id, e := range r.entries {
			if e.ParentAgentID == parent {
				children = append(children, e)
				delete(r.entries, id)
			}
		}
		r.mu.Unlock()
		for _, c := range children {
			c.cancelFn(&cancelWithReason{reason: reason, notAsked: true})
			cascaded = append(cascaded, c.AgentID)
			queue = append(queue, c.AgentID)
		}
	}
	return CancelResult{Cancelled: true, Reason: reason, Cascaded: cascaded}, true
}

// Cancel invokes the cancelFn for agentID and recursively cancels
// every direct child (an entry whose ParentAgentID equals one of the
// already-cancelled ids). The reason is attached as the cancel-cause
// argument so the HTTP server's finishRun can record it as
// runs.stop_reason.
//
// Idempotent: a second Cancel for an already-cancelled agentID returns
// (CancelResult{Cancelled: false}, false). The caller can map this to
// either "200 already done" or "404 unknown" by checking the store.
//
// Concurrency note: the cascade walk takes a single read-lock-then-
// release-then-fire pattern (snapshot under RLock, then call
// cancelFns outside the lock). Holding the lock while invoking
// cancelFns would deadlock if a cancelFn synchronously triggers
// release via run goroutine cleanup.
func (r *Registry) Cancel(agentID, reason string) (CancelResult, bool) {
	cause := ErrCancelledByAPI
	if reason != "" {
		// Wrap the sentinel so context.Cause carries both the type
		// (errors.Is(..., ErrCancelledByAPI) still works) and the
		// human reason.
		cause = &cancelWithReason{reason: reason}
	}

	// Snapshot and fire the requested entry under lock.
	r.mu.Lock()
	root, ok := r.entries[agentID]
	if !ok {
		// Local miss. v0.12.2: in cluster mode delegate to the
		// CancelCoordinator which broadcasts on the backplane and
		// awaits the owning replica's ack. In single-replica mode
		// (clusterCanceller == nil), return (false) unchanged so the
		// HTTP handler falls through to the store for idempotent
		// terminal-status response (v0.11.x behaviour).
		cc := r.clusterCanceller
		r.mu.Unlock()
		if cc == nil {
			return CancelResult{}, false
		}
		// Use Background context with the coordinator's own timeout
		// inside CancelRemote — the HTTP request context may be
		// shorter than the ack window if the client disconnects.
		res, ok, err := cc.CancelRemote(context.Background(), agentID, reason)
		if err != nil {
			// Treat as miss so the handler falls through to the
			// store's terminal-status lookup.
			return CancelResult{}, false
		}
		return res, ok
	}
	delete(r.entries, agentID)
	r.mu.Unlock()
	root.cancelFn(cause)

	// Walk children. We iterate over a snapshot so we never hold the
	// lock while invoking cancelFns. New children registered during
	// the cascade are correctly cancelled because the parent's
	// cancelFn already cancelled their parent's runCtx, which they
	// inherit via runSubAgent's ctx threading; the registry walk is a
	// belt-and-braces measure for grandchildren whose parent already
	// deregistered.
	cascaded := []string{}
	queue := []string{agentID}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]

		r.mu.Lock()
		var children []Entry
		for id, e := range r.entries {
			if e.ParentAgentID == parent {
				children = append(children, e)
				delete(r.entries, id)
			}
		}
		r.mu.Unlock()

		for _, c := range children {
			c.cancelFn(&cancelWithReason{reason: reason, notAsked: true})
			cascaded = append(cascaded, c.AgentID)
			queue = append(queue, c.AgentID)
		}
	}

	return CancelResult{Cancelled: true, Reason: reason, Cascaded: cascaded}, true
}

// ListByUser returns a snapshot of every entry whose UserID matches.
// Used by GET /v1/users/{user_id}/agents to surface what's running
// for a user (the store has the terminal-state info; the registry
// has the live in-flight info — together they let the UI reason
// about both).
func (r *Registry) ListByUser(userID string) []Entry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if userID == "" {
		return nil
	}
	var out []Entry
	for _, e := range r.entries {
		if e.UserID == userID {
			out = append(out, e)
		}
	}
	return out
}

// ListChildren returns direct children of an agent_id from the live
// registry. Recursion is the caller's job (Cancel does this internally
// via its queue walk). Exposed for tests and possible future
// "list-tree" endpoints.
func (r *Registry) ListChildren(parentAgentID string) []Entry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if parentAgentID == "" {
		return nil
	}
	var out []Entry
	for _, e := range r.entries {
		if e.ParentAgentID == parentAgentID {
			out = append(out, e)
		}
	}
	return out
}

// Count returns the number of live entries. Test-only helper; not
// part of the public lifecycle.
func (r *Registry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.entries)
}

// ListAll returns a snapshot of every live entry regardless of
// user or parent. General-purpose accessor for diagnostics and
// future cross-cutting consumers (the v0.8.x metrics sampler
// already gates on `concurrency.Semaphore.Stats()` for its
// active-runs count; this method exists for richer per-agent
// snapshots a future PR may need). The caller MUST NOT mutate
// the returned slice; treat as read-only. O(n) under RLock; cheap
// for typical run counts (≤ MaxConcurrentRuns).
func (r *Registry) ListAll() []Entry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Entry, 0, len(r.entries))
	for _, e := range r.entries {
		out = append(out, e)
	}
	return out
}

// cancelWithReason wraps the API-cancel sentinel with a human reason
// so context.Cause carries both. errors.Is(cause, ErrCancelledByAPI)
// continues to identify the cancel as API-originated; cause.Error()
// surfaces the operator-facing reason for inclusion in stop_reason.
type cancelWithReason struct {
	reason string
	// notAsked marks a cancel nobody asked for of THIS run: one that reached it
	// from a run above it, or one the runtime made of one run by its id
	// (CancelLocalRun), such as its wall-time limit.
	notAsked bool
}

func (c *cancelWithReason) Error() string {
	if c.reason == "" {
		return ErrCancelledByAPI.Error()
	}
	return ErrCancelledByAPI.Error() + ": " + c.reason
}
func (c *cancelWithReason) Is(target error) bool {
	return target == ErrCancelledByAPI
}

// Reason returns the reason text. The HTTP server's finishRun uses
// this to populate runs.stop_reason when the cause is API-cancel.
func (c *cancelWithReason) Reason() string { return c.reason }

// CauseWithReason builds the API-cancel cause Cancel attaches, for a caller
// that owns its own cancel func rather than a registry entry: ErrCancelledByAPI
// when reason is empty, the reason-carrying wrapper otherwise. Either way
// errors.Is(cause, ErrCancelledByAPI) holds, so the run is recorded as
// cancelled rather than failed.
func CauseWithReason(reason string) error {
	if reason == "" {
		return ErrCancelledByAPI
	}
	return &cancelWithReason{reason: reason}
}

// WasRequested reports whether cause is a cancel somebody asked for of that
// run itself, rather than one that cascaded to it from a run above, or that the
// runtime made for a limit of the run's own (CancelLocalRun).
func WasRequested(cause error) bool {
	if !errors.Is(cause, ErrCancelledByAPI) {
		return false
	}
	var withReason *cancelWithReason
	return !errors.As(cause, &withReason) || !withReason.notAsked
}

// ReasonFromCause extracts the reason text from a context.Cause value
// produced by Cancel. Returns "" for non-API causes (e.g. plain
// context.Canceled from client-disconnect, or a sentinel without a
// reason wrapper).
func ReasonFromCause(cause error) string {
	if cause == nil {
		return ""
	}
	var withReason *cancelWithReason
	if errors.As(cause, &withReason) {
		return withReason.reason
	}
	return ""
}
