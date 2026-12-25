package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IH P4b: the claim of a run a member's event starts on a parked
// persistent surface.

// aliceStarter is what alice's run records as whom started runs run as.
var aliceStarter = store.WorkspaceSurfaceStarter{Isolated: true, ACLTenantID: "acme", ACLSubject: "alice", ACLClass: "member"}

// newStartFixture is alice's persistent surface on board with on_event
// start, made so by a run whose identity is aliceStarter, then parked.
func newStartFixture(t *testing.T) *persistFixture {
	t.Helper()
	p := newPersistFixture(t)
	o := p.o
	starter := aliceStarter
	o.Starter = &starter
	e, err := p.m.PersistSurface(context.Background(), o, p.r, p.e, persistAgent, store.SurfaceOnEventStart, false)
	if err != nil {
		t.Fatalf("persist with start: %v", err)
	}
	p.e = e
	p.endRun(t, p.o)
	if !p.row(t).Parked() {
		t.Fatal("the surface did not park")
	}
	return p
}

func (p *persistFixture) record(t *testing.T) store.WorkspaceSurfacePersist {
	t.Helper()
	rec, ok := store.ParsePersist(p.row(t).Persist)
	if !ok {
		t.Fatal("no persist record")
	}
	return rec
}

func refusedFor(t *testing.T, err error, reason string) {
	t.Helper()
	var r *StartRefusal
	if !errors.As(err, &r) || r.Reason != reason {
		t.Fatalf("claim = %v; want refused %s", err, reason)
	}
}

// A claim names the surface's own agent, owner, tenant and recorded
// identity; the event's subject is only the trigger.
func TestSurfaceStart_ClaimTakesTheOwnersAgentAndIdentity(t *testing.T) {
	p := newStartFixture(t)
	st, ok, err := p.m.ClaimSurfaceStart(context.Background(), "acme", p.e.ID, "bob")
	if err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	if st.Agent != persistAgent || st.UserID != "alice" || st.TenantID != "acme" || st.TriggeredBy != "bob" ||
		st.WorkspaceName != "board" || !reflect.DeepEqual(st.Starter, aliceStarter) {
		t.Fatalf("claim = %+v", st)
	}
	rec := p.record(t)
	if rec.Starting == nil || rec.Starting.By != "bob" || len(rec.Starts) != 1 {
		t.Fatalf("record after the claim = %+v", rec)
	}
}

// Another tenant's caller claims nothing on the surface: the tenant is the
// caller's.
func TestSurfaceStart_OtherTenantClaimsNothing(t *testing.T) {
	p := newStartFixture(t)
	if _, ok, err := p.m.ClaimSurfaceStart(context.Background(), "other", p.e.ID, "bob"); ok || err != nil {
		t.Fatalf("another tenant's claim = %v, %v; want none", ok, err)
	}
}

// One start at a time: a second claim while one is in flight, or while its
// run is live, is refused busy; once the run ended, another may start.
func TestSurfaceStart_SingleFlight(t *testing.T) {
	p := newStartFixture(t)
	ctx := context.Background()
	st, ok, err := p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "bob")
	if err != nil || !ok {
		t.Fatalf("first claim = %v, %v", ok, err)
	}
	_, _, err = p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "alice")
	refusedFor(t, err, StartRefusedBusy)
	started := p.run(t, "alice")
	p.m.SurfaceStartRegistered(ctx, st, started.RunID)
	if rec := p.record(t); rec.Starting == nil || rec.Starting.RunID != started.RunID {
		t.Fatalf("record after registration = %+v", rec)
	}
	_, _, err = p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "bob")
	refusedFor(t, err, StartRefusedBusy)
	p.finish(t, started.RunID, store.RunCompleted)
	if _, ok, err := p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "bob"); err != nil || !ok {
		t.Fatalf("a claim once the started run ended = %v, %v", ok, err)
	}
}

// Claims racing on one surface (as two replicas' would, through the same
// store) start exactly one run.
func TestSurfaceStart_ConcurrentClaimsStartOne(t *testing.T) {
	p := newStartFixture(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ok, _ := p.m.ClaimSurfaceStart(context.Background(), "acme", p.e.ID, "bob")
			if ok {
				mu.Lock()
				won++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if won != 1 {
		t.Fatalf("%d claims won; want exactly 1", won)
	}
}

// max_starts_per_hour counts every claim of the last hour, a refused one
// too; an hour on, the window has room again.
func TestSurfaceStart_HourlyBound(t *testing.T) {
	p := newStartFixture(t)
	p.m.SetSurfacePersist(PersistLimits{Enabled: true, MaxPerUser: 4, MaxStartsPerHour: 2})
	now := time.Now()
	p.m.now = func() time.Time { return now }
	ctx := context.Background()
	for i := range 2 {
		st, ok, err := p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "bob")
		if err != nil || !ok {
			t.Fatalf("claim %d = %v, %v", i, ok, err)
		}
		p.m.SurfaceStartRefused(ctx, st, "budget")
	}
	_, _, err := p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "bob")
	refusedFor(t, err, StartRefusedHourly)
	now = now.Add(time.Hour)
	if _, ok, err := p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "bob"); err != nil || !ok {
		t.Fatalf("a claim an hour on = %v, %v", ok, err)
	}
}

// A claim that got no run within startClaimTTL (its replica died) holds
// the surface no longer.
func TestSurfaceStart_UnregisteredClaimLapses(t *testing.T) {
	p := newStartFixture(t)
	now := time.Now()
	p.m.now = func() time.Time { return now }
	ctx := context.Background()
	if _, ok, err := p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "bob"); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	now = now.Add(startClaimTTL + time.Second)
	if _, ok, err := p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "bob"); err != nil || !ok {
		t.Fatalf("a claim past the lapsed one = %v, %v", ok, err)
	}
}

// With on_event queue (the default), an event claims no start.
func TestSurfaceStart_QueueModeStartsNothing(t *testing.T) {
	p := newPersistFixture(t)
	p.endRun(t, p.o)
	if _, ok, err := p.m.ClaimSurfaceStart(context.Background(), "acme", p.e.ID, "bob"); ok || err != nil {
		t.Fatalf("a claim on a queue surface = %v, %v; want none", ok, err)
	}
	if rec := p.record(t); rec.Starting != nil || len(rec.Starts) != 0 {
		t.Fatalf("record = %+v; want no start", rec)
	}
}

// A surface whose record names no identity to start as (its run recorded
// none) starts nothing, and says so.
func TestSurfaceStart_NoRecordedStarterStartsNothing(t *testing.T) {
	p := newPersistFixture(t)
	e, err := p.m.PersistSurface(context.Background(), p.o, p.r, p.e, persistAgent, store.SurfaceOnEventStart, false)
	if err != nil {
		t.Fatal(err)
	}
	p.e = e
	p.endRun(t, p.o)
	_, _, err = p.m.ClaimSurfaceStart(context.Background(), "acme", p.e.ID, "bob")
	refusedFor(t, err, StartRefusedNoStarter)
}

// An owner who can no longer sign in has no run started for them.
func TestSurfaceStart_DisabledOwnerStartsNothing(t *testing.T) {
	p := newStartFixture(t)
	if err := p.st.UserCreate(context.Background(), store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant", Status: "disabled", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	_, _, err := p.m.ClaimSurfaceStart(context.Background(), "acme", p.e.ID, "bob")
	refusedFor(t, err, StartRefusedOwnerGone)
	if rec := p.record(t); rec.Starting != nil {
		t.Fatalf("a refused claim wrote %+v", rec.Starting)
	}
}

// A run of the owner that holds the workspace (it may adopt the surface
// itself) is not raced by a started one.
func TestSurfaceStart_WorkspaceHeldByARunStartsNothing(t *testing.T) {
	p := newStartFixture(t)
	o2 := p.run(t, "alice")
	p.openBoard(t, o2)
	_, _, err := p.m.ClaimSurfaceStart(context.Background(), "acme", p.e.ID, "bob")
	refusedFor(t, err, StartRefusedHeld)
}

// faultyRuns fails every run read: the claim cannot tell whether a start
// is in flight.
type faultyRuns struct{ Store }

func (faultyRuns) GetRun(context.Context, string) (store.Run, error) {
	return store.Run{}, errors.New("store down")
}

// A fault reading whether the started run still lives refuses the claim:
// a second run is never started on an unknown.
func TestSurfaceStart_RunReadFaultFailsClosed(t *testing.T) {
	p := newStartFixture(t)
	ctx := context.Background()
	st, ok, err := p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "bob")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	p.m.SurfaceStartRegistered(ctx, st, p.run(t, "alice").RunID)
	p.m.store = faultyRuns{p.m.store}
	_, _, err = p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "bob")
	refusedFor(t, err, StartRefusedUnavailable)
}

// Every claim and refusal is audited with the event's subject as the
// trigger; a refused run lets the claim go.
func TestSurfaceStart_AuditsTriggerAndRefusal(t *testing.T) {
	p := newStartFixture(t)
	ctx := context.Background()
	st, ok, err := p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "bob")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	p.m.SurfaceStartRefused(ctx, st, "budget")
	if rec := p.record(t); rec.Starting != nil {
		t.Fatalf("a refused start kept its claim: %+v", rec.Starting)
	}
	st, _, _ = p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "bob")
	p.m.SurfaceStartRegistered(ctx, st, "run_x")
	var refused, started bool
	for _, ev := range p.audit.ev {
		switch ev.Action {
		case "surface_start_refused":
			refused = ev.ActorSubject == "bob" && ev.WorkspaceAccess == "budget" && ev.TargetSubject == "user:alice"
		case "surface_run_started":
			started = ev.ActorSubject == "bob" && ev.WorkspaceOwnerRunID == "run_x" && ev.WorkspaceOp == "triggered_by bob"
		}
	}
	if !refused || !started {
		t.Fatalf("audit = %v; want a refusal and a start, each triggered by bob", p.audit.actions())
	}
}

// The run that adopts records its own identity as whom later starts run
// as, and ends the start in flight.
func TestSurfaceStart_AdoptionRecordsAdopterAndEndsStart(t *testing.T) {
	p := newStartFixture(t)
	ctx := context.Background()
	if _, ok, err := p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "bob"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	o2 := p.run(t, "alice")
	o2.Starter = &store.WorkspaceSurfaceStarter{OperatorKeyRestricted: true, ACLTenantID: "acme", ACLSubject: "alice", ACLTokenDefID: "tok_2"}
	r2 := p.openBoard(t, o2)
	if _, err := p.m.AdoptSurface(ctx, o2, r2, persistAgent); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	rec := p.record(t)
	if rec.Starting != nil || rec.Starter == nil || !reflect.DeepEqual(*rec.Starter, *o2.Starter) {
		t.Fatalf("record after the adoption = %+v", rec)
	}
}

// The owner's own change to start over HTTP records the owner's identity.
func TestSurfacePersist_OwnerPatchToStartRecordsOwnersIdentity(t *testing.T) {
	p := newPersistFixture(t)
	p.endRun(t, p.o)
	start := store.SurfaceOnEventStart
	mine := store.WorkspaceSurfaceStarter{ACLTenantID: "acme", ACLSubject: "alice", ACLClass: "member"}
	if _, err := p.m.UpdatePersistAs(context.Background(), "acme", "alice", p.e.ID, &start, false, &mine); err != nil {
		t.Fatal(err)
	}
	rec := p.record(t)
	if rec.OnEvent != store.SurfaceOnEventStart || rec.Starter == nil || !reflect.DeepEqual(*rec.Starter, mine) {
		t.Fatalf("record = %+v", rec)
	}
	if _, ok, err := p.m.ClaimSurfaceStart(context.Background(), "acme", p.e.ID, "bob"); err != nil || !ok {
		t.Fatalf("a claim after the owner chose start = %v, %v", ok, err)
	}
}

// Whom a start runs as is recorded only when it is the owner's own
// standing: a run an operator, the legacy token or a trigger's author
// started for alice carries the caller's access-control set and bits, and
// a run whose user credentials were withheld could not reopen the
// workspace. Each records none, so no start runs as anyone but alice.
func TestSurfaceStart_StarterRecordedOnlyFromTheOwner(t *testing.T) {
	for name, s := range map[string]*store.WorkspaceSurfaceStarter{
		"an operator's run":       {ACLTenantID: "acme", ACLSubject: "ops", ACLClass: "tenant-operator"},
		"the legacy token's run":  {},
		"another tenant's caller": {ACLTenantID: "other", ACLSubject: "alice", ACLClass: "member"},
		"credentials withheld":    {ACLTenantID: "acme", ACLSubject: "alice", ACLClass: "member", NoUserScope: true},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPersistFixture(t)
			o := p.o
			o.Starter = s
			e, err := p.m.PersistSurface(context.Background(), o, p.r, p.e, persistAgent, store.SurfaceOnEventStart, false)
			if err != nil {
				t.Fatal(err)
			}
			p.e = e
			if rec := p.record(t); rec.Starter != nil {
				t.Fatalf("recorded starter %+v; want none", *rec.Starter)
			}
			p.endRun(t, p.o)
			_, _, err = p.m.ClaimSurfaceStart(context.Background(), "acme", p.e.ID, "bob")
			refusedFor(t, err, StartRefusedNoStarter)
		})
	}
}

// The same holds for an adopting run and for the owner's PATCH.
func TestSurfaceStart_AdopterAndPatchRecordOnlyTheOwner(t *testing.T) {
	p := newStartFixture(t)
	ctx := context.Background()
	o2 := p.run(t, "alice")
	o2.Starter = &store.WorkspaceSurfaceStarter{ACLTenantID: "acme", ACLSubject: "ops", ACLClass: "tenant-operator"}
	r2 := p.openBoard(t, o2)
	if _, err := p.m.AdoptSurface(ctx, o2, r2, persistAgent); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if rec := p.record(t); rec.Starter != nil {
		t.Fatalf("an operator's adopting run recorded %+v", *rec.Starter)
	}
	q := newPersistFixture(t)
	q.endRun(t, q.o)
	start := store.SurfaceOnEventStart
	if _, err := q.m.UpdatePersistAs(ctx, "acme", "alice", q.e.ID, &start, false, &store.WorkspaceSurfaceStarter{ACLTenantID: "acme", ACLSubject: "ops"}); err != nil {
		t.Fatal(err)
	}
	if rec := q.record(t); rec.Starter != nil {
		t.Fatalf("a PATCH carrying another subject recorded %+v", *rec.Starter)
	}
}

// A record whose starter is not the owner's (written before this check, or
// by hand) starts nothing.
func TestSurfaceStart_ForeignStarterOnRecordStartsNothing(t *testing.T) {
	p := newStartFixture(t)
	ctx := context.Background()
	e := p.row(t)
	rec := p.record(t)
	rec.Starter = &store.WorkspaceSurfaceStarter{ACLTenantID: "acme", ACLSubject: "ops"}
	if ok, err := p.m.casPersist(ctx, e, rec); err != nil || !ok {
		t.Fatal(ok, err)
	}
	_, _, err := p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "bob")
	refusedFor(t, err, StartRefusedNoStarter)
}

// A refusal is audited at most once a minute per surface and reason.
func TestSurfaceStart_RefusalAuditIsRateLimited(t *testing.T) {
	p := newStartFixture(t)
	ctx := context.Background()
	now := time.Now()
	p.m.now = func() time.Time { return now }
	if _, ok, err := p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "bob"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	count := func() int {
		n := 0
		for _, ev := range p.audit.ev {
			if ev.Action == "surface_start_refused" && ev.WorkspaceAccess == StartRefusedBusy {
				n++
			}
		}
		return n
	}
	for range 5 {
		_, _, err := p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "bob")
		refusedFor(t, err, StartRefusedBusy)
	}
	if n := count(); n != 1 {
		t.Fatalf("%d busy refusals audited in a minute; want 1", n)
	}
	now = now.Add(time.Minute + time.Second)
	_, _, err := p.m.ClaimSurfaceStart(ctx, "acme", p.e.ID, "bob")
	refusedFor(t, err, StartRefusedBusy)
	if n := count(); n != 2 {
		t.Fatalf("%d busy refusals audited across two minutes; want 2", n)
	}
}

// The refusal limiter stays bounded when more surfaces than it remembers
// are refused within one window (every key is still recent, so pruning what
// is older frees nothing), and an eviction forgets only the older keys: one
// refused lately stays held back across it.
func TestRefusalAudits_BoundedWithinOneWindow(t *testing.T) {
	var a refusalAudits
	start := time.Now()
	hot := "exp_hot\x00busy"
	for i := range 3 * maxRefusalAuditKeys {
		now := start.Add(time.Duration(i) * time.Millisecond)
		if !a.allow(fmt.Sprintf("exp_%d\x00busy", i), now) {
			t.Fatalf("key %d's first refusal was not audited", i)
		}
		if n := len(a.last); n > maxRefusalAuditKeys {
			t.Fatalf("the limiter remembers %d keys; want at most %d", n, maxRefusalAuditKeys)
		}
		// The hot surface is refused again every 100 keys: audited once,
		// then held back for the whole window, evictions included.
		if i%100 == 0 {
			if got := a.allow(hot, now); got != (i == 0) {
				t.Fatalf("hot refusal at key %d audited = %v; want only the first", i, got)
			}
		}
	}
}
