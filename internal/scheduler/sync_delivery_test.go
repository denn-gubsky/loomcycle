package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// fakeSyncer records what a sync tick asked for and answers as told.
type fakeSyncer struct {
	mu    sync.Mutex
	calls []runner.DocumentSyncInput
	out   runner.DocumentSyncOutcome
	err   error
}

func (f *fakeSyncer) SyncDocument(_ context.Context, in runner.DocumentSyncInput) (runner.DocumentSyncOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, in)
	return f.out, f.err
}

func syncDeliveryDef() scheduleDef {
	enabled := true
	return scheduleDef{
		Delivery:     "sync",
		Schedule:     "0 * * * *",
		Enabled:      &enabled,
		TenantID:     "t1",
		DocumentSync: &config.TriggerDocumentSync{Scope: "tenant", DocumentID: "doc1", Direction: "push"},
		ACLOwner:     &authz.SubjectRef{TenantID: "t1", Subject: "alice", Class: "member"},
	}
}

// A `delivery: sync` tick syncs the def's target as the def's author and
// starts no run; the fire is recorded like any other.
func TestScheduler_SyncDeliverySyncsTheTargetAsTheAuthorWithoutARun(t *testing.T) {
	sched, fr, _, defID, st := schedulerFixture(t, syncDeliveryDef(), time.Now().Add(-1*time.Minute))
	fs := &fakeSyncer{out: runner.DocumentSyncOutcome{OK: true}}
	sched.SetDocumentSyncer(fs)

	fireT(t, sched)

	if got := len(fr.Calls()); got != 0 {
		t.Fatalf("RunOnce calls = %d, want 0", got)
	}
	if len(fs.calls) != 1 {
		t.Fatalf("sync calls = %d, want 1", len(fs.calls))
	}
	in := fs.calls[0]
	if in.TenantID != "t1" || in.Scope != "tenant" || in.DocumentID != "doc1" || in.Direction != "push" ||
		in.ACLOwner == nil || in.ACLOwner.Subject != "alice" {
		t.Errorf("sync input = %+v, want the def's target, tenant and author", in)
	}
	state, err := st.ScheduleRunStateGet(context.Background(), defID)
	if err != nil {
		t.Fatal(err)
	}
	if state.LastStatus != "completed" || state.FireCount != 1 {
		t.Errorf("state = %q fires %d, want completed and one fire", state.LastStatus, state.FireCount)
	}
}

// A sync the Document tool refuses, or no syncer at all, is a recorded
// failure that still advances the schedule.
func TestScheduler_SyncDeliveryARefusedSyncIsARecordedFailure(t *testing.T) {
	for name, fs := range map[string]*fakeSyncer{
		"refused": {out: runner.DocumentSyncOutcome{OK: false, Message: "may no longer write"}},
		"error":   {err: errors.New("not bound")},
		"unwired": nil,
	} {
		t.Run(name, func(t *testing.T) {
			sched, _, _, defID, st := schedulerFixture(t, syncDeliveryDef(), time.Now().Add(-1*time.Minute))
			if fs != nil {
				sched.SetDocumentSyncer(fs)
			}
			fireT(t, sched)
			state, err := st.ScheduleRunStateGet(context.Background(), defID)
			if err != nil {
				t.Fatal(err)
			}
			if state.LastStatus != "failed" || state.NextRunAt.Before(time.Now()) {
				t.Errorf("state = %q next %v, want failed and advanced", state.LastStatus, state.NextRunAt)
			}
		})
	}
}

// A stored body whose sync target is malformed is refused at decode, never
// fired as some other delivery.
func TestUnmarshalDef_ASyncDeliveryNeedsAValidTarget(t *testing.T) {
	for _, body := range []string{
		`{"delivery":"sync","schedule":"0 * * * *"}`,
		`{"delivery":"sync","document_sync":{"scope":"agent","document_id":"d"}}`,
		`{"delivery":"sync","document_sync":{"scope":"tenant"}}`,
	} {
		if _, err := unmarshalDef([]byte(body)); err == nil {
			t.Errorf("unmarshalDef(%s) = nil error", body)
		}
	}
	if _, err := unmarshalDef([]byte(`{"delivery":"sync","document_sync":{"scope":"user","under_path":"/kb"}}`)); err != nil {
		t.Errorf("a folder target: %v", err)
	}
}

// Security review (P4, finding 1): a runtime-written def with no recorded
// author would sync as the binding's subject in whatever user scope its
// user_id names. Only a yaml or operator-layer def may act without an author.
func TestScheduler_SyncDeliveryARuntimeDefWithNoAuthorSyncsNothing(t *testing.T) {
	def := syncDeliveryDef()
	def.ACLOwner = nil
	def.DocumentSync = &config.TriggerDocumentSync{Scope: "user", DocumentID: "doc1"}
	def.UserID = "victim"
	sched, _, _, defID, st := schedulerFixture(t, def, time.Now().Add(-1*time.Minute))
	fs := &fakeSyncer{out: runner.DocumentSyncOutcome{OK: true}}
	sched.SetDocumentSyncer(fs)
	fireT(t, sched)
	if len(fs.calls) != 0 {
		t.Fatalf("a runtime def with no author synced: %+v", fs.calls)
	}
	state, err := st.ScheduleRunStateGet(context.Background(), defID)
	if err != nil {
		t.Fatal(err)
	}
	if state.LastStatus != "failed" {
		t.Errorf("state = %q, want failed", state.LastStatus)
	}
}

// The writer's document_sync grant recorded on the def reaches the syncer.
func TestScheduler_SyncDeliveryCarriesTheWritersGrant(t *testing.T) {
	def := syncDeliveryDef()
	def.DocumentSync.AuthorGrant = []string{"pull"}
	sched, _, _, _, _ := schedulerFixture(t, def, time.Now().Add(-1*time.Minute))
	fs := &fakeSyncer{out: runner.DocumentSyncOutcome{OK: true}}
	sched.SetDocumentSyncer(fs)
	fireT(t, sched)
	if len(fs.calls) != 1 || len(fs.calls[0].AllowedDirections) != 1 || fs.calls[0].AllowedDirections[0] != "pull" {
		t.Fatalf("sync calls = %+v, want the writer's grant [pull]", fs.calls)
	}
}

// slowSyncer is a remote that answers when gate is closed.
type slowSyncer struct {
	fakeSyncer
	started chan string
	gate    chan struct{}
}

func (f *slowSyncer) SyncDocument(ctx context.Context, in runner.DocumentSyncInput) (runner.DocumentSyncOutcome, error) {
	f.started <- in.TenantID
	<-f.gate
	return f.fakeSyncer.SyncDocument(ctx, in)
}

// addSync adds another due sync schedule to the fixture's store.
func addSync(t *testing.T, st store.Store, defID, tenant string) {
	t.Helper()
	def := syncDeliveryDef()
	def.TenantID, def.ACLOwner.TenantID = tenant, tenant
	body, err := json.Marshal(def)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := st.ScheduleDefCreate(ctx, store.ScheduleDefRow{DefID: defID, Name: defID, TenantID: tenant, Definition: body}); err != nil {
		t.Fatal(err)
	}
	if err := st.ScheduleDefSetActive(ctx, tenant, defID, defID, "test", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if err := st.ScheduleRunStateSeed(ctx, defID, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func slowSyncFixture(t *testing.T) (*Scheduler, *slowSyncer, string, store.Store, func()) {
	t.Helper()
	sched, _, _, defID, st := schedulerFixture(t, syncDeliveryDef(), time.Now().Add(-time.Minute))
	fs := &slowSyncer{
		fakeSyncer: fakeSyncer{out: runner.DocumentSyncOutcome{OK: true}},
		started:    make(chan string, 64), gate: make(chan struct{}),
	}
	sched.SetDocumentSyncer(fs)
	release := sync.OnceFunc(func() { close(fs.gate) })
	t.Cleanup(release)
	return sched, fs, defID, st, release
}

// tickReturns runs one tick and fails the test if it waits for a sync.
func tickReturns(t *testing.T, s *Scheduler) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); s.tick(context.Background()) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the tick waits for the sync")
	}
}

// A remote that does not answer holds up neither the tick nor a second sync of
// the same schedule: the slot that comes due meanwhile is skipped.
func TestScheduler_ASlowSyncDoesNotHoldTheTick(t *testing.T) {
	sched, fs, defID, st, release := slowSyncFixture(t)
	ctx := context.Background()

	tickReturns(t, sched)
	<-fs.started
	if err := st.ScheduleRunStateSeed(ctx, defID, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	tickReturns(t, sched)
	if state := runState(t, st, defID); state.LastStatus != "skipped_overlap" || !state.NextRunAt.After(time.Now()) {
		t.Errorf("a slot due during the sync: status %q, next %v; want skipped_overlap and advanced", state.LastStatus, state.NextRunAt)
	}

	release()
	sched.sweeps.Wait()
	if len(fs.calls) != 1 {
		t.Errorf("syncs = %d, want 1", len(fs.calls))
	}
	if state := runState(t, st, defID); state.LastStatus != "completed" {
		t.Errorf("status after the sync = %q, want completed", state.LastStatus)
	}
}

// One tenant's slow syncs take that tenant's places only; what is over the
// limit stays due and runs once a place is free.
func TestScheduler_SyncsAreLimitedPerTenant(t *testing.T) {
	sched, fs, _, st, release := slowSyncFixture(t)
	for i := range maxTenantSyncs + 1 { // with the fixture's own, two over
		addSync(t, st, fmt.Sprintf("sd-t1-%d", i), "t1")
	}
	addSync(t, st, "sd-t2", "t2")

	tickReturns(t, sched)
	got := map[string]int{}
	for range maxTenantSyncs + 1 {
		got[<-fs.started]++
	}
	if got["t1"] != maxTenantSyncs || got["t2"] != 1 {
		t.Fatalf("syncs started = %v, want %d for t1 and 1 for t2", got, maxTenantSyncs)
	}
	due, err := st.ScheduleRunStateListDue(context.Background(), time.Now())
	if err != nil || len(due) != 2 {
		t.Fatalf("schedules still due = %d, %v; want the 2 over the limit", len(due), err)
	}

	release()
	sched.sweeps.Wait()
	fireT(t, sched)
	if len(fs.calls) != maxTenantSyncs+3 {
		t.Errorf("syncs in all = %d, want %d", len(fs.calls), maxTenantSyncs+3)
	}
}
