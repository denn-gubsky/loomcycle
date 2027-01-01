// Package concurrency caps simultaneous agent runs and queues bursts.
//
// A counting semaphore plus a bounded queue with an optional per-acquire
// timeout. The queue is served round-robin across tenants, then across a
// tenant's users, FIFO within one. Excess returns BackpressureError. Wait is
// the second entry point: it queues for a slot with no timeout and no
// queue-depth check, for work that was already admitted, and is served ahead of
// the round-robin queue.
//
// v0.10.1 — per-tenant fairness. AcquireForUser(ctx, userID) enforces a
// per-user cap on (active + queued) runs. When the cap is exceeded the
// caller gets ErrPerUserQuotaExhausted (mapped to HTTP 429 +
// Retry-After: 5). When maxPerUser==0 or userID=="", the per-user check
// is skipped — back-compat for the existing Acquire path and for
// anonymous / system-initiated calls.
package concurrency

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/safego"
)

// BackpressureError signals the queue is full; the caller should HTTP 429.
//
// QueueCapacity and QueuedNow are set when the refusal is a full queue: the
// bound that was reached and how many runs held it, so a caller can size its
// next batch (RFC GK D6). Both 0 on a refusal that is not about a queue
// ("no free slot", "queue timeout").
type BackpressureError struct {
	msg                      string
	QueueCapacity, QueuedNow int
}

func (e *BackpressureError) Error() string { return e.msg + queueSuffix(e.QueueCapacity, e.QueuedNow) }

// queueFull is the refusal of a run that found a queue at its bound.
func queueFull(msg string, capacity, queuedNow int) *BackpressureError {
	return &BackpressureError{msg: msg, QueueCapacity: capacity, QueuedNow: queuedNow}
}

// queueSuffix names a full queue's figures in a refusal's text, which is all
// a transport with no structured field for them (a gRPC batch child) carries.
func queueSuffix(capacity, queuedNow int) string {
	if capacity <= 0 {
		return ""
	}
	return fmt.Sprintf(" (queue_capacity=%d, queued_now=%d)", capacity, queuedNow)
}

// Code is the typed identifier used in the HTTP error envelope so
// adapter consumers can branch retry strategies on the wire shape.
func (e *BackpressureError) Code() string { return "backpressure" }

// ErrPerUserQuotaExhausted signals that the user's per-tenant cap was
// hit. The caller should surface HTTP 429 with `Retry-After: 5` and
// `code: "per_user_quota_exhausted"` in the JSON body. Distinct from
// BackpressureError (queue full) because the appropriate retry
// strategy differs — backpressure is operator-wide load, per-user
// quota is "you specifically need to wait."
type ErrPerUserQuotaExhausted struct {
	TenantID string
	UserID   string
	Cap      int
	// QueueCapacity / QueuedNow: set when a run that would have waited was
	// refused because the user's waiting runs are at their bound, as on
	// BackpressureError. 0 when the run asked not to wait.
	QueueCapacity, QueuedNow int
}

func (e *ErrPerUserQuotaExhausted) Error() string {
	q := queueSuffix(e.QueueCapacity, e.QueuedNow)
	if e.TenantID == "" {
		return fmt.Sprintf("per-user quota exhausted: user=%s cap=%d", e.UserID, e.Cap) + q
	}
	return fmt.Sprintf("per-user quota exhausted: tenant=%s user=%s cap=%d", e.TenantID, e.UserID, e.Cap) + q
}

// Code is the typed identifier used in the HTTP error envelope.
func (e *ErrPerUserQuotaExhausted) Code() string { return "per_user_quota_exhausted" }

// userQuotaGate is the contract the v0.12.1 cluster-wide per-user
// counter must satisfy. coord.UserQuotaStore implements this implicitly;
// keeping the interface in this package (rather than importing coord)
// means concurrency stays a low-level dependency-free package and tests
// can stub the gate without standing up Postgres.
//
// TryAcquire returns (acquired, err). false+nil = the user is at cap;
// false+non-nil = infrastructure error (DB unreachable, etc).
type userQuotaGate interface {
	TryAcquire(ctx context.Context, tenantID, userID string, cap int) (bool, error)
	// CountAdmitted counts a run that was admitted before, whatever the cap:
	// a resumed run (WaitForUser).
	CountAdmitted(ctx context.Context, tenantID, userID string) error
	// Release gives one slot back. An error means it was not given back:
	// the caller retries (releaseInBackground).
	Release(ctx context.Context, tenantID, userID string) error
	// Snapshot is every user with a run held, as (tenant, user) pairs.
	Snapshot(ctx context.Context) ([]UserCount, error)
}

// UserCount is one user's runs held (active and queued) against the
// per-user cap.
type UserCount struct {
	Tenant string
	User   string
	Held   int
}

// userKey is the per-user fairness identity: a (tenant, user) pair, so
// same-named subjects in different tenants get independent caps. It
// replaces the bare user_id the counter keyed on before — a single value
// still threads through the accounting (map key, release, cancel), just
// as a struct instead of a string. tenant=="" is the shared/legacy tenant
// (single-tenant / open mode), for which the fairness identity collapses
// back to the bare user (see fairnessDisplayKey), keeping that path
// byte-identical to the pre-tenant behaviour.
type userKey struct {
	tenant string
	user   string
}

// Semaphore caps concurrent acquisitions. Acquire blocks (up to the timeout,
// if one is set) when slots are full and the queue has room; returns
// BackpressureError when the queue is also full.
type Semaphore struct {
	maxConcurrent int
	maxQueue      int
	maxPerUser    int           // 0 = disabled (no per-user check)
	maxParked     int           // see DefaultMaxParked
	timeout       time.Duration // <= 0 = an Acquire waits until a slot frees or ctx ends

	mu     sync.Mutex
	active int
	queued int
	// lent counts the admitted runs that lent their global slot (RunSlot) and
	// are not yet taking it back. They hold no slot and wait in no queue here,
	// so they count against maxQueue with queued: runs alive stay within
	// maxConcurrent + maxQueue, as without lending.
	lent int
	// parked counts the admitted runs that lent their slot while they wait for
	// a person (RunSlot.LendParked). Not against maxQueue; see maxParked.
	parked int
	// woken counts those of them that wait in queue to take a slot back
	// (RunSlot.Reclaim), or whose program does (RunSlot.Hold). Not against maxQueue either, or a person returning to
	// many chats at once would have every other user's new run refused.
	woken int
	// perUser tracks active+queued runs per non-empty user_id.
	// Both Acquire (with empty userID) and AcquireForUser write to
	// the same global active/queued counters; only AcquireForUser
	// with a non-empty userID touches this map.
	//
	// In v0.12.1 cluster mode (quotaStore != nil), perUser is left
	// untouched — the DB-backed counter is authoritative. Single-
	// replica deployments (quotaStore == nil) use perUser exactly as
	// v0.10.1 did.
	perUser map[userKey]int
	// admitted holds Wait-ers (work that was already admitted) in FIFO order;
	// they are served before any new request. queue holds Acquire waiters and
	// woken runs, round-robin across tenants and then a tenant's users: when a
	// slot frees, the next user in turn gets it, so neither one user's burst nor
	// a tenant's many users hold everyone else back.
	admitted []*semWaiter
	queue    semQueue

	// Admit's wait on the per-user cap (see admit.go). userWait is each
	// user's FIFO of runs over its cap (single-replica mode); userPolling
	// counts the runs polling the shared counter (cluster mode). Both count
	// in queued. tickets finds a waiting run by name for Position.
	maxQueuedPerUser int
	userWait         map[userKey][]*semWaiter
	userPolling      map[userKey]int
	tickets          map[string]*semWaiter
	userPoll         time.Duration // cluster-mode poll interval; 0 = 1s

	// The cap on a tenant's runs, 0 for none, and each tenant's runs on this
	// replica (tenantcap.go). tenantGate is the cluster's shared count, nil on
	// a single replica.
	maxPerTenant int
	tenants      map[string]*tenantRuns
	tenantGate   tenantGate

	// quotaStore is the v0.12.1 cluster-wide per-user counter. Nil in
	// single-replica mode (LOOMCYCLE_REPLICA_ID unset); set by
	// WithUserQuotaStore in cluster mode. When non-nil, AcquireForUser
	// delegates the per-user cap enforcement to the DB instead of the
	// in-memory perUser map. Set via WithUserQuotaStore.
	quotaStore userQuotaGate
}

// Stats is a point-in-time snapshot of the semaphore's accounting.
// Returned by Stats() so future fields can be added without churning
// the call signature.
type Stats struct {
	Active int
	// Queued is the runs waiting for a slot. It includes the runs taking one
	// back after a wait for a person, which do not count against the queue
	// bound.
	Queued int
	// Lent is the admitted runs holding no global slot (RunSlot): a call of
	// theirs waits for a provider lane, or they wait for a person.
	Lent int
	// Parked is those of Lent that wait for a person. The others count
	// against the queue bound with Queued; these do not.
	Parked int
	// ParkedPlaces is what counts against ParkedMax: Parked, and the runs of
	// Queued that take a slot back after such a wait.
	ParkedPlaces int
	ParkedMax    int
	// PerUser is Users keyed by the display key ("tenant/user", or the bare
	// user with no tenant) for the stats route. The key is for reading, not
	// parsing back: a user id may hold a "/".
	PerUser map[string]int
	// Users is the same counts as (tenant, user) pairs, for a reader that
	// needs the pair itself.
	Users []UserCount
	// Tenants is this replica's runs per tenant, while the tenant cap is on.
	Tenants []TenantCount
}

// New constructs a Semaphore. timeout is the max wait per acquire; a timeout
// <= 0 means no wait timeout (a queued Acquire ends only on a slot or ctx).
// Per-tenant fairness is off by default; opt in via WithPerUserCap.
// This keeps the constructor signature stable across the 58 existing
// callers (mostly tests) — only main.go needs to chain the new setter.
func New(maxConcurrent, maxQueue int, timeout time.Duration) *Semaphore {
	return &Semaphore{
		maxConcurrent: maxConcurrent,
		maxQueue:      maxQueue,
		maxParked:     DefaultMaxParked,
		timeout:       timeout,
	}
}

// WithPerUserCap configures the per-tenant fairness limit. n=0 (the
// default) disables the check entirely — global-quota behavior is
// unchanged. n>0 caps each non-empty user_id at n active+queued runs;
// excess Acquire calls return *ErrPerUserQuotaExhausted.
//
// Fluent: `concurrency.New(...).WithPerUserCap(4)`. Safe to call after
// the Semaphore is in use; the new cap applies to subsequent Acquire
// calls. In-flight counts are NOT retroactively trimmed (a user at 6
// in-flight when the cap drops to 4 stays at 6 until releases unwind
// the count below the new cap).
//
// A raised or removed cap moves the runs waiting on it on at once, as far as
// the new cap allows: nothing else would, until one of their user's runs ended.
func (s *Semaphore) WithPerUserCap(n int) *Semaphore {
	s.mu.Lock()
	s.maxPerUser = n
	for key := range s.userWait {
		s.wakeUserWaiter(key)
	}
	s.mu.Unlock()
	return s
}

// WithUserQuotaStore installs the v0.12.1 cluster-wide per-user
// counter. Pass *coord.UserQuotaStore here in cluster mode; pass nil
// (or skip the call) for single-replica mode. When set, AcquireForUser
// delegates the per-user cap check to the DB-backed counter; Stats()
// reads per-user breakdowns from the DB instead of the in-memory map.
//
// Idempotent on identical input; safe to call after the Semaphore is
// in use (the next AcquireForUser picks up the new gate). Existing
// in-flight slots accounted to the in-memory map stay there until they
// release — there is no retroactive migration of counts.
func (s *Semaphore) WithUserQuotaStore(qs userQuotaGate) *Semaphore {
	s.mu.Lock()
	s.quotaStore = qs
	s.mu.Unlock()
	return s
}

// SetCaps updates the global concurrency + queue-depth caps at runtime (RFC CK
// config reload). Both maxConcurrent and maxQueue are read under s.mu on the
// acquire path, so this is race-safe. A raised cap admits runs already waiting
// at once, oldest first, ahead of any new run. In-flight runs are NOT
// retroactively trimmed — shrinking a cap lets the excess drain as releases
// unwind, matching WithPerUserCap. The queue TIMEOUT is deliberately not
// changed here: it is read unlocked on the wait path, so it stays boot-fixed (a
// restart changes it).
func (s *Semaphore) SetCaps(maxConcurrent, maxQueue int) {
	s.mu.Lock()
	s.maxConcurrent = maxConcurrent
	s.maxQueue = maxQueue
	s.wakeNextLocked()
	s.mu.Unlock()
}

// Acquire returns a release func. Call release exactly once when done.
// Returns ctx.Err() if ctx cancels first; *BackpressureError if queue is full.
// Semantically equivalent to AcquireForUser(ctx, "") — i.e. no per-user
// accounting. Existing call sites that don't care about per-tenant
// fairness keep using this entry point.
func (s *Semaphore) Acquire(ctx context.Context) (release func(), err error) {
	return s.AcquireForUser(ctx, "", "")
}

// AcquireForUser is Acquire with a per-user cap layered on top. When
// maxPerUser==0 or userID=="", the per-user check is skipped and the
// call is semantically identical to Acquire.
//
// The per-user count tracks active+queued — a user at cap can't enqueue
// more runs even when the global queue has slack, otherwise a noisy
// user could fill the queue with their own runs and starve everyone
// else for the queue's lifetime.
//
// On per-user-cap rejection, returns *ErrPerUserQuotaExhausted (HTTP
// 429 + Retry-After: 5). On global-queue rejection or timeout,
// returns *BackpressureError (HTTP 429). On ctx cancel, returns
// ctx.Err().
func (s *Semaphore) AcquireForUser(ctx context.Context, tenantID, userID string) (release func(), err error) {
	// The per-user cap is keyed on the (tenant, user) pair so same-named
	// subjects in different tenants don't share a counter (migration 0067).
	// tenant=="" collapses to the bare-user behaviour (single-tenant / open
	// mode), keeping that path byte-identical.
	key := userKey{tenant: tenantID, user: userID}

	// v0.12.1: snapshot the quotaStore reference (and cap) outside the
	// global-state mutex so the cluster-mode DB round-trip doesn't hold
	// s.mu. Capturing here means a concurrent WithUserQuotaStore call
	// can't swap modes mid-Acquire — the release/cancel paths use the
	// same captured qs. perUserActive is derived from this LOCKED snapshot,
	// not a second unlocked read of s.maxPerUser — WithPerUserCap writes it
	// under s.mu, so an unlocked read here is a data race (flagged by -race;
	// the cap setter is boot-time today but the API doc promises runtime-safe).
	s.mu.Lock()
	qs := s.quotaStore
	cap := s.maxPerUser
	s.mu.Unlock()

	perUserActive := cap > 0 && key.user != ""

	// Cluster mode: acquire the per-user quota slot FIRST via the DB.
	// On any later rejection (global-queue full, timeout, cancel), we
	// compensate-Release so the cluster-wide count stays balanced.
	if perUserActive && qs != nil {
		ok, qerr := qs.TryAcquire(ctx, key.tenant, key.user, cap)
		if qerr != nil {
			return nil, fmt.Errorf("user_quotas acquire: %w", qerr)
		}
		if !ok {
			return nil, &ErrPerUserQuotaExhausted{TenantID: key.tenant, UserID: key.user, Cap: cap}
		}
	}

	s.mu.Lock()
	// Single-replica mode keeps the v0.10.1 in-memory check. In cluster
	// mode the DB TryAcquire above already enforced the cap and we
	// skip this block — perUser stays untouched.
	if perUserActive && qs == nil {
		if s.perUser == nil {
			s.perUser = map[userKey]int{}
		}
		// Use the locked snapshot `cap` (not s.maxPerUser) — consistent with the
		// perUserActive gate above, and the error is built AFTER Unlock so a bare
		// s.maxPerUser read there would be a data race with WithPerUserCap.
		if s.perUser[key] >= cap {
			s.mu.Unlock()
			return nil, &ErrPerUserQuotaExhausted{TenantID: key.tenant, UserID: key.user, Cap: cap}
		}
	}

	if s.active < s.maxConcurrent {
		s.active++
		if perUserActive && qs == nil {
			s.perUser[key]++
		}
		s.mu.Unlock()
		return s.releaseFn(key, qs), nil
	}
	if s.queued+s.lent >= s.maxQueue {
		refusal := queueFull("queue full", s.maxQueue, s.queued+s.lent) // read under s.mu
		s.mu.Unlock()
		// Cluster mode: compensate-Release the DB slot we just took.
		if perUserActive && qs != nil {
			releaseInBackground(qs, key)
		}
		return nil, refusal
	}
	w := &semWaiter{ch: make(chan struct{}, 1), key: key}
	s.queue.push(w)
	s.queued++
	if perUserActive && qs == nil {
		s.perUser[key]++
	}
	s.mu.Unlock()

	// A nil channel never fires, so with no timeout the select below waits on
	// the slot and ctx only.
	var timeout <-chan time.Time
	if s.timeout > 0 {
		timer := time.NewTimer(s.timeout)
		defer timer.Stop()
		timeout = timer.C
	}

	select {
	case <-w.ch:
		// Slot acquired. The releaseFn from the previous holder
		// already promoted us (queued--; active++). Our perUser count
		// (or DB slot) stays the same — increment happened at enqueue,
		// decrement happens at release.
		return s.releaseFn(key, qs), nil
	case <-ctx.Done():
		s.cancelWaiter(w, key, qs)
		return nil, ctx.Err()
	case <-timeout:
		s.cancelWaiter(w, key, qs)
		return nil, &BackpressureError{msg: "queue timeout"}
	}
}

// ReserveUser counts one request against (tenantID, userID)'s per-user cap
// WITHOUT taking an execution slot, and returns the release for that count.
// Over the cap it returns *ErrPerUserQuotaExhausted. With no cap configured, or
// an empty user, nothing is counted and the release does nothing.
//
// AcquireForUser takes the count and a slot as one step, which fits a request
// that keeps its slot for its whole life. A request that has to give its slot
// up while it waits for something else (the LLM gateway, waiting for a
// provider) must STAY counted against its user for that time, or one user could
// pile up waiting requests past their cap. Such a request reserves here once,
// takes and re-takes its slot with Acquire / TryAcquire (which count no user),
// and releases the reservation when it is over.
//
// In cluster mode the count is the cluster-wide one, as for AcquireForUser.
func (s *Semaphore) ReserveUser(ctx context.Context, tenantID, userID string) (release func(), err error) {
	key := userKey{tenant: tenantID, user: userID}
	s.mu.Lock()
	qs := s.quotaStore
	cap := s.maxPerUser
	s.mu.Unlock()
	if cap <= 0 || key.user == "" {
		return noopRelease, nil
	}
	var once sync.Once
	if qs != nil {
		ok, qerr := qs.TryAcquire(ctx, key.tenant, key.user, cap)
		if qerr != nil {
			return nil, fmt.Errorf("user_quotas acquire: %w", qerr)
		}
		if !ok {
			return nil, &ErrPerUserQuotaExhausted{TenantID: key.tenant, UserID: key.user, Cap: cap}
		}
		return func() { once.Do(func() { releaseInBackground(qs, key) }) }, nil
	}
	s.mu.Lock()
	if s.perUser == nil {
		s.perUser = map[userKey]int{}
	}
	if s.perUser[key] >= cap {
		s.mu.Unlock()
		return nil, &ErrPerUserQuotaExhausted{TenantID: key.tenant, UserID: key.user, Cap: cap}
	}
	s.perUser[key]++
	s.mu.Unlock()
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.decrementPerUser(key)
			s.mu.Unlock()
		})
	}, nil
}

// TryAcquire takes an execution slot only if one is free right now, and
// otherwise returns *BackpressureError at once: it never queues and never
// waits. It counts no user (see ReserveUser). It is for a caller that already
// holds something others queue for and must not block on a slot while holding
// it.
func (s *Semaphore) TryAcquire() (release func(), err error) {
	s.mu.Lock()
	if s.active < s.maxConcurrent {
		s.active++
		s.mu.Unlock()
		return s.releaseFn(userKey{}, nil), nil
	}
	s.mu.Unlock()
	return nil, &BackpressureError{msg: "no free slot"}
}

// Wait takes a slot for work that was ALREADY admitted — a sub-agent of an
// admitted run, a resumed run, a mid-run provider fallback — so it never
// refuses: it ignores maxQueue and the timeout, and ends only when a slot frees
// or ctx ends (ctx.Err()). Wait-ers are served first, in FIFO order, before any
// Acquire waiter: their work already started once. A request that takes
// no admission slot must not use it: queue depth is that request's only bound.
// Refusing here would cancel work that already started, which a queue limit
// must never do; the limits exist to turn away NEW requests.
//
// It does no per-user accounting (no cap check, no count): the work it admits
// was counted, or deliberately not counted, when it was first admitted — a
// resumed run was admitted before its pause, and its sub-agents never take a
// per-user slot. Holding it to the per-user cap here could only refuse it.
// A Wait-er does count in Queued while it waits, so a provider whose slots are
// taken by already-admitted work also turns NEW requests away sooner.
//
// rs, when not nil, binds the slot to a run that may lend it while its calls
// wait for a provider lane (RunSlot): the release ends rs. onQueue, when not
// nil, is called once, outside the lock, when no slot is free and the caller
// is about to block for one — so it can let go of what it should not hold
// while it waits. waited reports that it queued.
//
// Call the returned release exactly once when done (it is idempotent).
func (s *Semaphore) Wait(ctx context.Context, rs *RunSlot, onQueue func()) (release func(), waited bool, err error) {
	// The zero key and a nil quota store: the release and cancelWaiter then
	// touch only the global active/queued counters.
	var key userKey
	s.mu.Lock()
	if s.active < s.maxConcurrent {
		s.active++
		s.mu.Unlock()
		return s.runRelease(key, key, nil, rs, false), false, nil
	}
	w := &semWaiter{ch: make(chan struct{}, 1)}
	s.admitted = append(s.admitted, w)
	s.queued++
	s.mu.Unlock()
	if onQueue != nil {
		onQueue()
	}

	select {
	case <-w.ch:
		return s.runRelease(key, key, nil, rs, false), true, nil
	case <-ctx.Done():
		s.cancelWaiter(w, key, nil)
		return nil, true, ctx.Err()
	}
}

// WaitForUser is Wait for a resumed run (RFC ES F1): it takes a global slot
// as Wait does — never refused, served before Acquire waiters — and counts the
// run against (tenantID, userID)'s per-user cap while it runs, without
// refusing it at the cap: it was admitted before its pause, and refusing would
// cancel work that already started. It is counted against its tenant's cap the
// same way. The counts go back with the release.
//
// A cluster count that cannot be written is logged and skipped: the run is not
// failed over an accounting write, and is then not counted, so its release
// gives nothing back either.
//
// sharedCount reports that the run is counted in the cluster's shared counter,
// which outlives this process: the caller records it on the run's row, so a
// resume after this process stops gives back exactly that slot. rs and waited
// and onQueue are Wait's.
func (s *Semaphore) WaitForUser(ctx context.Context, tenantID, userID string, rs *RunSlot, onQueue func()) (release func(), sharedCount, waited bool, err error) {
	key := userKey{tenant: tenantID, user: userID}
	s.mu.Lock()
	qs := s.quotaStore
	counted := s.maxPerUser > 0 && key.user != ""
	s.mu.Unlock()
	// What the release (or a cancelled wait) gives back: the in-process count,
	// the cluster count, or nothing.
	relKey, relQS := userKey{}, userQuotaGate(nil)
	if counted && qs != nil {
		if cerr := qs.CountAdmitted(ctx, key.tenant, key.user); cerr != nil {
			slog.Warn("concurrency: count a resumed run against its user failed; it runs uncounted",
				"tenant", key.tenant, "user", key.user, "err", cerr)
		} else {
			relKey, relQS = key, qs
		}
	}
	s.mu.Lock()
	if counted && qs == nil {
		if s.perUser == nil {
			s.perUser = map[userKey]int{}
		}
		s.perUser[key]++
		relKey = key
	}
	shared := relQS != nil
	s.tenantEnterLocked(tenantID)
	if s.active < s.maxConcurrent {
		s.active++
		s.mu.Unlock()
		return s.runRelease(key, relKey, relQS, rs, true), shared, false, nil
	}
	w := &semWaiter{ch: make(chan struct{}, 1)}
	s.admitted = append(s.admitted, w)
	s.queued++
	s.mu.Unlock()
	if onQueue != nil {
		onQueue()
	}

	select {
	case <-w.ch:
		return s.runRelease(key, relKey, relQS, rs, true), shared, true, nil
	case <-ctx.Done():
		s.cancelWaiter(w, relKey, relQS)
		s.mu.Lock()
		s.tenantLeaveLocked(tenantID)
		s.mu.Unlock()
		return nil, false, true, ctx.Err()
	}
}

// ReleaseUserSlot gives back one cluster-wide per-user slot that a process now
// gone took for a run it admitted and parked: the run's resume, which
// succeeds once per park, calls it before the run takes its own slot
// (WaitForUser). A single replica's counts went with its process, so there it
// does nothing.
func (s *Semaphore) ReleaseUserSlot(ctx context.Context, tenantID, userID string) {
	s.mu.Lock()
	qs := s.quotaStore
	s.mu.Unlock()
	if qs == nil || userID == "" {
		return
	}
	if err := qs.Release(ctx, tenantID, userID); err != nil {
		slog.Error("concurrency: giving back a resumed run's per-user slot failed; the sweeper's recount restores it", "tenant", tenantID, "user", userID, "err", err)
	}
}

// releaseInBackground decouples the caller from a slow DB Release.
// Used on the compensate path (queue full after TryAcquire) and on
// every release/cancel in cluster mode. The defer release() pattern
// in handler code expects fast return; the Release goroutine carries
// its own bounded context so a permanently-down DB can't leak
// goroutines indefinitely. It returns at once; the Release runs in its own
// goroutine.
//
// A failed Release is tried again with a doubling delay, releaseAttempts
// times in all (about 16 s of waiting): a slot whose release was dropped
// after one try stayed counted for good, and at the cap kept its user out on
// every replica (H-1 of the 2026-11-29 review). After the last attempt the
// replicas sweeper's recount gives it back (coord reconcileQuotas).
func releaseInBackground(qs userQuotaGate, key userKey) {
	safego.Go(context.Background(), "concurrency.quota_release", func() {
		delay := releaseFirstRetry
		for attempt := 1; ; attempt++ {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := qs.Release(ctx, key.tenant, key.user)
			cancel()
			if err == nil {
				return
			}
			if attempt == releaseAttempts {
				slog.Error("concurrency: per-user slot release failed; the sweeper's recount restores it", "tenant", key.tenant, "user", key.user, "attempts", attempt, "err", err)
				return
			}
			slog.Warn("concurrency: per-user slot release failed; retrying", "tenant", key.tenant, "user", key.user, "attempt", attempt, "retry_in", delay, "err", err)
			time.Sleep(delay)
			delay *= 2
		}
	})
}

// releaseAttempts and releaseFirstRetry bound releaseInBackground's retry:
// 250 ms doubling, six attempts. The whole budget stays well inside the
// recount's grace, so a release still being retried is never recounted too.
const (
	releaseAttempts   = 6
	releaseFirstRetry = 250 * time.Millisecond
)

// Stats returns a snapshot for /metrics or admin views. The PerUser
// map is a defensive copy — callers can iterate without holding s.mu.
// The map is nil when no per-user accounting has been done yet
// (maxPerUser==0 always, OR maxPerUser>0 but no users have hit the
// substrate).
func (s *Semaphore) Stats() Stats {
	s.mu.Lock()
	qs := s.quotaStore
	out := Stats{Active: s.active, Queued: s.queued + s.woken, Lent: s.lent + s.parked, Parked: s.parked,
		ParkedPlaces: s.parked + s.woken, ParkedMax: s.maxParked}
	if s.maxPerTenant > 0 {
		for tenant, st := range s.tenants {
			if st.held > 0 || st.queue.n > 0 {
				out.Tenants = append(out.Tenants, TenantCount{Tenant: tenant, Held: st.held, Waiting: st.queue.n})
			}
		}
	}
	// In-memory perUser is only authoritative in single-replica mode.
	// Cluster mode reads from the DB below (after releasing s.mu so
	// the round-trip doesn't block Acquire callers).
	if qs == nil && len(s.perUser) > 0 {
		for k, v := range s.perUser {
			out.Users = append(out.Users, UserCount{Tenant: k.tenant, User: k.user, Held: v})
		}
	}
	s.mu.Unlock()

	if qs != nil {
		// 1s timeout: the admin /v1/_concurrency/stats endpoint hits
		// this; a permanently-down DB shouldn't stall the operator's
		// dashboard. On error we log and return Stats with PerUser=nil
		// (active+queued remain accurate; the DB hiccup is observable).
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		users, err := qs.Snapshot(ctx)
		if err != nil {
			slog.Warn("concurrency: quota snapshot failed", "err", err)
		} else {
			out.Users = users
		}
	}
	if len(out.Users) > 0 {
		out.PerUser = make(map[string]int, len(out.Users))
		for _, u := range out.Users {
			out.PerUser[fairnessDisplayKey(u.Tenant, u.User)] = u.Held
		}
	}
	return out
}

// releaseFn captures the qs reference at acquire time so a later
// WithUserQuotaStore swap can't make a still-in-flight slot decrement
// against the wrong gate. qs == nil means we used the in-memory path;
// non-nil means the DB-backed Release fires in a goroutine.
func (s *Semaphore) releaseFn(key userKey, qs userQuotaGate) func() {
	var once sync.Once
	return func() {
		once.Do(func() { s.endRun(key, qs, true) })
	}
}

// endRun gives back what an admitted holder holds: its global slot when
// holdsGlobal (a run that lent its slot holds none — see RunSlot), and its
// per-user count.
func (s *Semaphore) endRun(key userKey, qs userQuotaGate, holdsGlobal bool) {
	s.mu.Lock()
	if holdsGlobal {
		s.active--
	}
	if qs == nil {
		s.decrementPerUser(key)
	}
	if holdsGlobal {
		// NOTE: the woken waiter's perUser count (or DB slot) stays as-is —
		// its increment happened at enqueue, its decrement happens when ITS
		// release fires.
		s.wakeNextLocked()
	}
	s.mu.Unlock()
	// Cluster mode: DB Release after the mutex is released so the network
	// round-trip doesn't block other Acquire callers. Background goroutine
	// with a 5s timeout for safety.
	if qs != nil && key.user != "" {
		releaseInBackground(qs, key)
	}
}

// wakeNextLocked hands free global slots to waiters, in nextWaiter's order,
// until the slots or the waiters run out. Caller holds s.mu. Checking the cap here, not
// in the callers, is what makes a reload hold: a lowered cap leaves a freed
// slot unfilled while more than the cap still run, and a raised one fills
// every new slot at once (SetCaps).
func (s *Semaphore) wakeNextLocked() {
	for s.active < s.maxConcurrent {
		w := s.nextWaiter()
		if w == nil {
			return
		}
		if w.woken {
			s.woken--
		} else {
			s.queued--
		}
		s.active++
		select {
		case w.ch <- struct{}{}:
		default:
		}
	}
}

func (s *Semaphore) cancelWaiter(target *semWaiter, key userKey, qs userQuotaGate) {
	s.mu.Lock()
	needRelease := false
	if s.removeWaiter(target) {
		s.queued--
		if qs == nil {
			s.decrementPerUser(key)
		} else {
			needRelease = true
		}
		s.mu.Unlock()
		if needRelease && key.user != "" {
			releaseInBackground(qs, key)
		}
		return
	}
	// Not found: releaseFn already won the race and transferred a slot to
	// us. The buffered chan holds a stranded token; drain it and decrement
	// active to give the slot back, otherwise it's accounted to a goroutine
	// that returned with ctx.Err() and never released. perUser (or the
	// DB slot in cluster mode) is decremented in the same arm so the
	// accounting stays balanced.
	//
	// The `default:` arm is unreachable under the current invariants
	// (target is a buffered-1 chan with releaseFn as its only sender,
	// and releaseFn holds s.mu while sending — by the time we reach
	// this select with s.mu held, releaseFn has already either
	// (a) still held target in a queue and removeWaiter above found it, or
	// (b) removed target from its queue AND placed the token in the
	// buffer, so the case <-target arm will fire). The panic is the
	// CLAUDE.md "intentional panic('unreachable') site" pattern — a
	// future refactor that changes the buffer size or introduces a
	// second sender turns a silent active-counter leak into an
	// immediate, debuggable crash.
	select {
	case <-target.ch:
		s.active--
		// The slot this waiter was handed and never used goes to the next one;
		// left idle it would wait for the next release or new run.
		s.wakeNextLocked()
		if qs == nil {
			s.decrementPerUser(key)
		} else {
			needRelease = true
		}
		s.mu.Unlock()
		if needRelease && key.user != "" {
			releaseInBackground(qs, key)
		}
	default:
		s.mu.Unlock()
		panic("concurrency: cancelWaiter stranded-token default arm fired — invariant violation (buffered-1 chan, single sender)")
	}
}

// decrementPerUser is the single place perUser counts decrement. No-op
// when userID is empty OR the map hasn't been initialized (back-compat
// with Acquire's empty-userID path). Removes the entry when the count
// hits zero so Stats().PerUser doesn't accumulate stale entries for
// users no longer in flight.
func (s *Semaphore) decrementPerUser(key userKey) {
	if key.user == "" || s.perUser == nil {
		return
	}
	s.perUser[key]--
	if s.perUser[key] <= 0 {
		delete(s.perUser, key)
	}
	// One of the user's runs ended: a run of theirs waiting on the cap moves on.
	s.wakeUserWaiter(key)
}

// wrapQuotaErr is how a failure of the cluster-wide per-user counter reads.
func wrapQuotaErr(err error) error {
	return fmt.Errorf("user_quotas acquire: %w", err)
}

// fairnessDisplayKey renders a (tenant, user) pair as the single string
// used as the map key in Stats().PerUser (the /v1/_concurrency/stats +
// Prometheus per_user surface). tenant=="" renders as the bare user so
// the single-tenant stats wire is byte-identical to the pre-tenant shape;
// a real tenant renders as "tenant/user". DISPLAY ONLY — enforcement keys
// on the userKey struct, so a "/" in an id can at worst merge two rows in
// the display, never merge two caps. Both modes build it here from
// Stats.Users, so the stats wire is the same in single-replica and cluster
// mode.
func fairnessDisplayKey(tenantID, userID string) string {
	if tenantID == "" {
		return userID
	}
	return tenantID + "/" + userID
}

// IsBackpressure reports whether err is a BackpressureError.
func IsBackpressure(err error) bool {
	var b *BackpressureError
	return errors.As(err, &b)
}

// QueueBound reports the bound and the number of runs holding it when err is
// a refusal for a full queue (a *BackpressureError, *ErrPerUserQuotaExhausted or
// *ErrTenantQuotaExhausted carrying them); ok is false otherwise.
func QueueBound(err error) (capacity, queuedNow int, ok bool) {
	var b *BackpressureError
	if errors.As(err, &b) && b.QueueCapacity > 0 {
		return b.QueueCapacity, b.QueuedNow, true
	}
	var p *ErrPerUserQuotaExhausted
	if errors.As(err, &p) && p.QueueCapacity > 0 {
		return p.QueueCapacity, p.QueuedNow, true
	}
	var t *ErrTenantQuotaExhausted
	if errors.As(err, &t) && t.QueueCapacity > 0 {
		return t.QueueCapacity, t.QueuedNow, true
	}
	return 0, 0, false
}

// IsPerUserQuotaExhausted reports whether err is an
// *ErrPerUserQuotaExhausted. Mirrors IsBackpressure.
func IsPerUserQuotaExhausted(err error) bool {
	var e *ErrPerUserQuotaExhausted
	return errors.As(err, &e)
}

// IsTenantQuotaExhausted reports whether err is an *ErrTenantQuotaExhausted.
func IsTenantQuotaExhausted(err error) bool {
	var e *ErrTenantQuotaExhausted
	return errors.As(err, &e)
}
