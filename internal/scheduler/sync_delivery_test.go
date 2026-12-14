package scheduler

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/runner"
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
