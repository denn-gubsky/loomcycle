package concurrency

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/safego"
)

// The tenant cap bounds how many runs of one tenant work at once, over every
// replica. A run counts from its admission until it ends, except while it has
// lent its slot to wait for a person: an idle chat costs the tenant nothing.
// A chat that wakes is counted again without being asked, since it was admitted
// once, so a tenant can be over its cap for a while; only new runs are held
// back. Sub-agents run under their parent's slot and are not counted, and
// neither are requests sent outside any run.
//
// Every replica counts its own runs, here, in memory, whether or not a cap is
// set (so a cap set by a reload starts from the truth). In a cluster it also
// writes that count, as an absolute number, to its own row per tenant
// (tenantGate), and admits a new run only if the sum over all replicas leaves
// room. Nothing ever increments a row: a write that was lost is put right by
// the next one, and a replica that died is put right by deleting its rows.

// ErrTenantQuotaExhausted refuses a run whose tenant has its cap of runs
// working: the run asked not to wait, or the tenant's runs waiting on the cap
// are at their bound (QueueCapacity and QueuedNow then say so). HTTP 429 with
// code "per_tenant_quota_exhausted" and Retry-After: 5.
type ErrTenantQuotaExhausted struct {
	TenantID                 string
	Cap                      int
	QueueCapacity, QueuedNow int
}

func (e *ErrTenantQuotaExhausted) Error() string {
	return fmt.Sprintf("per-tenant quota exhausted: tenant=%s cap=%d", e.TenantID, e.Cap) + queueSuffix(e.QueueCapacity, e.QueuedNow)
}

// Code is the typed identifier used in the HTTP error envelope.
func (e *ErrTenantQuotaExhausted) Code() string { return "per_tenant_quota_exhausted" }

// TenantCount is one tenant's runs on this replica: working (counted against
// the cap) and waiting on the cap.
type TenantCount struct {
	Tenant        string
	Held, Waiting int
}

// tenantGate is the cluster's shared count (coord.TenantRunStore). Calls for
// one tenant are never concurrent on one replica.
type tenantGate interface {
	// TryAdmit writes this replica's count for the tenant as own+1 when the
	// sum over the live replicas is then within cap, and as own otherwise.
	// more says runs of this replica still wait if this one is admitted,
	// waits that it will wait if it is not; the row tells the other replicas.
	// othersWait reports that another replica has runs of the tenant waiting.
	TryAdmit(ctx context.Context, tenantID string, own, cap int, more, waits bool) (ok, othersWait bool, err error)
	// Set writes this replica's count, whatever the cap.
	Set(ctx context.Context, tenantID string, own int, waiting bool) error
}

// tenantRuns is one tenant's state on this replica. Guarded by Semaphore.mu,
// but for io.
type tenantRuns struct {
	held  int
	queue semQueue // runs waiting on the cap, round-robin across users

	// The rest is for a cluster. io is held by whoever reads held and writes
	// the row, until held says what the row says: two writers in a race would
	// leave the older number.
	io chan struct{}
	// shared: the row may exist. dirty: it may differ from held.
	shared, dirty bool
	// othersWait: another replica has waiting runs of the tenant. This one then
	// takes a slot it freed itself only at its next poll, so the others, which
	// learn of it by polling, have the same chance.
	othersWait bool
	working    bool          // the worker runs
	kick       chan struct{} // wakes it
	users      int           // admissions that hold the pointer with mu released
}

// tenantIOTimeout bounds one read or write of the shared count.
const tenantIOTimeout = 5 * time.Second

// WithTenantCap sets how many runs of one tenant may work at once, over all
// replicas. 0, the default, is no cap. Safe at runtime: a raised or removed cap
// lets waiting runs go on at once, a lowered one takes nothing back.
func (s *Semaphore) WithTenantCap(n int) *Semaphore {
	s.mu.Lock()
	s.maxPerTenant = n
	for tenant, st := range s.tenants {
		s.tenantChangedLocked(tenant, st)
	}
	s.mu.Unlock()
	return s
}

// WithTenantGate makes the tenant cap count over the whole cluster. Call it at
// boot, before any run.
func (s *Semaphore) WithTenantGate(g tenantGate) *Semaphore {
	s.mu.Lock()
	s.tenantGate = g
	s.mu.Unlock()
	return s
}

// RunTenantSync rewrites this replica's counts every interval until ctx ends.
// It repairs rows that were deleted under a replica that lives: one cut off
// from the database for so long that the others took it for dead.
func (s *Semaphore) RunTenantSync(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.syncTenants()
		}
	}
}

func (s *Semaphore) syncTenants() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for tenant, st := range s.tenants {
		if s.maxPerTenant > 0 || st.shared {
			st.dirty = true
			s.workLocked(tenant, st)
		}
	}
}

func (s *Semaphore) tenantLocked(tenant string) *tenantRuns {
	st := s.tenants[tenant]
	if st == nil {
		if s.tenants == nil {
			s.tenants = map[string]*tenantRuns{}
		}
		st = &tenantRuns{io: make(chan struct{}, 1), kick: make(chan struct{}, 1)}
		s.tenants[tenant] = st
	}
	return st
}

// dropTenantLocked forgets a tenant nothing runs or waits for.
func (s *Semaphore) dropTenantLocked(tenant string, st *tenantRuns) {
	if st.held == 0 && st.queue.n == 0 && st.users == 0 && !st.working && !st.dirty && !st.shared {
		delete(s.tenants, tenant)
	}
}

// tenantEnterLocked counts a run that is not asked about the cap: one admitted
// before (resumed, or woken after a wait for a person).
func (s *Semaphore) tenantEnterLocked(tenant string) {
	st := s.tenantLocked(tenant)
	st.held++
	s.tenantChangedLocked(tenant, st)
}

// tenantLeaveLocked takes a run out of the count: it ended, or waits for a
// person.
func (s *Semaphore) tenantLeaveLocked(tenant string) {
	st := s.tenantLocked(tenant)
	st.held--
	s.tenantChangedLocked(tenant, st)
	s.dropTenantLocked(tenant, st)
}

// tenantChangedLocked acts on a new count or a new cap: waiting runs go on as
// far as it allows, and in a cluster the row is written.
func (s *Semaphore) tenantChangedLocked(tenant string, st *tenantRuns) {
	if s.tenantGate == nil || s.maxPerTenant <= 0 {
		for st.queue.n > 0 && (s.maxPerTenant <= 0 || st.held < s.maxPerTenant) {
			st.held++
			s.grantTenantLocked(st)
		}
	}
	if s.tenantGate != nil && (s.maxPerTenant > 0 || st.shared) {
		st.dirty = true
		s.workLocked(tenant, st)
	}
}

// grantTenantLocked sends the next run waiting on the cap on, already counted.
// It keeps its place in queued for the wait for a slot, as one that waited on
// its user's cap does.
func (s *Semaphore) grantTenantLocked(st *tenantRuns) {
	w := st.queue.pop()
	s.untrack(w)
	w.ch <- struct{}{}
}

// admitTenant counts a new run against its tenant's cap, waiting when the cap
// is reached. waited says the run already holds a place in the queue, and on
// return that it does. Without an error the run is counted; with one it is not,
// and it holds no place.
func (s *Semaphore) admitTenant(ctx context.Context, key userKey, counted bool, r AdmitRequest, waited bool) (bool, error) {
	s.mu.Lock()
	cap, gate := s.maxPerTenant, s.tenantGate
	st := s.tenantLocked(key.tenant)
	switch {
	case cap <= 0:
		s.tenantEnterLocked(key.tenant)
		s.mu.Unlock()
		return waited, nil
	case st.queue.n > 0: // behind the runs that wait
	case gate == nil:
		if st.held < cap {
			st.held++
			s.mu.Unlock()
			return waited, nil
		}
	default:
		st.users++
		s.mu.Unlock()
		ok, err := s.askTenant(ctx, gate, key.tenant, st, cap, !r.Reject)
		s.mu.Lock()
		st.users--
		if ok {
			s.mu.Unlock()
			return waited, nil
		}
		// A run that has waited is not turned away by a database hiccup: it
		// goes on waiting, and the worker asks again.
		if err != nil && !waited {
			s.dropTenantLocked(key.tenant, st)
			s.mu.Unlock()
			return false, err
		}
	}

	if !waited {
		if err := s.refuseTenantWaitLocked(st, key, counted, cap, r); err != nil {
			s.dropTenantLocked(key.tenant, st)
			s.mu.Unlock()
			return false, err
		}
		s.queued++
	}
	w := &semWaiter{ch: make(chan struct{}, 1), key: key, ticket: r.Ticket, reason: QueueReasonTenantCap}
	st.queue.push(w)
	s.track(w)
	pos := positionIn(&st.queue, w)
	// The cap may have been raised, or a run have ended, while mu was free.
	s.tenantChangedLocked(key.tenant, st)
	s.mu.Unlock()

	if r.OnQueued != nil {
		if err := r.OnQueued(QueueInfo{Reason: QueueReasonTenantCap, Position: pos}); err != nil {
			s.cancelTenantWaiter(w)
			return false, err
		}
	}
	select {
	case <-w.ch:
		return true, nil
	case <-ctx.Done():
		s.cancelTenantWaiter(w)
		return false, ctx.Err()
	}
}

// refuseTenantWaitLocked is why a run over its tenant's cap may not wait, or
// nil. The waiting runs count against the queue bound with every other, so one
// tenant may take half of it: with all of it, its waiting runs would turn every
// other tenant's away. counted says the run is counted against its user's cap,
// which then bounds the user's share; see admitGlobal.
func (s *Semaphore) refuseTenantWaitLocked(st *tenantRuns, key userKey, counted bool, cap int, r AdmitRequest) error {
	if r.Reject {
		return &ErrTenantQuotaExhausted{TenantID: key.tenant, Cap: cap}
	}
	if s.queued+s.lent >= s.maxQueue {
		return queueFull("queue full", s.maxQueue, s.queued+s.lent)
	}
	if bound := max(1, s.maxQueue/2); st.queue.n >= bound {
		return &ErrTenantQuotaExhausted{TenantID: key.tenant, Cap: cap, QueueCapacity: bound, QueuedNow: st.queue.n}
	}
	if !counted && s.maxQueuedPerUser > 0 {
		if b := st.queue.buckets[key]; b != nil && len(b.waiters) >= s.maxQueuedPerUser {
			return queueFull("queue full for this user", s.maxQueuedPerUser, len(b.waiters))
		}
	}
	return nil
}

// cancelTenantWaiter withdraws a run waiting on its tenant's cap. One that was
// sent on in the meantime is counted, and gives that back.
func (s *Semaphore) cancelTenantWaiter(w *semWaiter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queued--
	tenant := w.key.tenant
	st := s.tenantLocked(tenant)
	if st.queue.remove(w) {
		s.untrack(w)
		s.tenantChangedLocked(tenant, st) // the row says runs wait
		s.dropTenantLocked(tenant, st)
		return
	}
	<-w.ch // sent under s.mu
	s.tenantLeaveLocked(tenant)
}

// askTenant asks the cluster for a place for one run that is not queued, and
// counts it when it gets one.
func (s *Semaphore) askTenant(ctx context.Context, gate tenantGate, tenant string, st *tenantRuns, cap int, waits bool) (bool, error) {
	select {
	case st.io <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	defer func() { <-st.io }()
	s.mu.Lock()
	own := st.held
	st.shared = true
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, tenantIOTimeout)
	defer cancel()
	ok, others, err := gate.TryAdmit(ctx, tenant, own, cap, false, waits)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		// Whether the row was written is unknown.
		st.dirty = true
		s.workLocked(tenant, st)
		return false, fmt.Errorf("tenant_run_counts acquire: %w", err)
	}
	st.othersWait = others
	if ok {
		st.held++
	}
	return ok, nil
}

// workLocked wakes the tenant's worker, or starts it.
func (s *Semaphore) workLocked(tenant string, st *tenantRuns) {
	if st.working {
		select {
		case st.kick <- struct{}{}:
		default:
		}
		return
	}
	st.working = true
	safego.Go(context.Background(), "concurrency.tenant_count", func() { s.tenantWorker(tenant, st) })
}

// tenantWorker writes the tenant's row after a change, and while runs wait on
// the cap asks for places for them, until there is nothing left to do. It asks
// at once when a run of this replica ended, and about every second besides,
// since another replica's run ending cannot wake it.
func (s *Semaphore) tenantWorker(tenant string, st *tenantRuns) {
	logged := false
	ask := true // whether this round may ask for a place, or only write
	for {
		st.io <- struct{}{}
		s.mu.Lock()
		gate, cap, own, waiting := s.tenantGate, s.maxPerTenant, st.held, st.queue.n
		if waiting > 0 && cap <= 0 {
			waiting = 0 // tenantChangedLocked sends them on
		}
		if waiting == 0 && !st.dirty {
			st.working = false
			s.dropTenantLocked(tenant, st)
			s.mu.Unlock()
			<-st.io
			return
		}
		asked := waiting > 0 && ask
		st.dirty, st.shared = false, true
		s.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), tenantIOTimeout)
		var ok bool
		var err error
		others := st.othersWait
		if asked {
			ok, others, err = gate.TryAdmit(ctx, tenant, own, cap, waiting > 1, true)
		} else {
			err = gate.Set(ctx, tenant, own, waiting > 0)
		}
		cancel()

		s.mu.Lock()
		st.othersWait = others
		switch {
		case err != nil:
			st.dirty = true
		case ok && st.queue.n > 0:
			st.held++
			s.grantTenantLocked(st)
		case ok: // it stopped waiting meanwhile; the row is one too high
			st.dirty = true
		case !asked && own == 0 && waiting == 0:
			st.shared = false // Set deleted the row
		}
		s.mu.Unlock()
		<-st.io

		if err != nil && !logged {
			slog.Warn("concurrency: the tenant's shared run count could not be used; trying again", "tenant", tenant, "err", err)
		}
		logged = err != nil
		if ok || (err == nil && !s.tenantBusy(st)) {
			ask = true // for the next run that waits; with none, the worker ends
			continue
		}
		t := time.NewTimer(s.tenantPollDelay())
		select {
		case <-t.C:
			ask = true
		case <-st.kick:
			t.Stop()
			s.mu.Lock()
			ask = !st.othersWait
			s.mu.Unlock()
			if err != nil {
				time.Sleep(s.tenantPollDelay() / 4) // the database is away: no storm
			}
		}
	}
}

// tenantBusy reports whether the worker has something to wait for.
func (s *Semaphore) tenantBusy(st *tenantRuns) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return st.queue.n > 0
}

// tenantPollDelay is about userPollInterval, spread so that no replica always
// asks first.
func (s *Semaphore) tenantPollDelay() time.Duration {
	d := s.userPollInterval()
	return d/2 + rand.N(d)
}
