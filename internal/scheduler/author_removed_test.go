package scheduler

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/runner"
)

// countingWriter counts channel writes.
type countingWriter struct{ n int }

func (w *countingWriter) Write(context.Context, channels.WriteRequest) (channels.WriteResult, error) {
	w.n++
	return channels.WriteResult{}, nil
}

// authorDefs is one def of each delivery, all written by t1/op, none run as op.
func authorDefs() map[string]scheduleDef {
	enabled := true
	op := &authz.SubjectRef{TenantID: "t1", Subject: "op", Class: "tenant"}
	sync, team := syncDeliveryDef(), teamTick(0)
	sync.ACLOwner, team.ACLOwner = op, op
	return map[string]scheduleDef{
		"run":     {Agent: "worker", Schedule: "0 * * * *", Enabled: &enabled, TenantID: "t1", UserID: "bob", ACLOwner: op},
		"channel": {Delivery: "channel", Channel: "ticks", Schedule: "0 * * * *", Enabled: &enabled, TenantID: "t1", ACLOwner: op},
		"team":    team,
		"sync":    sync,
	}
}

// fireAs fires def with the author's account answering check, and returns how
// many things the tick started and the schedule's state.
func fireAs(t *testing.T, def scheduleDef, check runner.TriggerAuthorCheck) (started int, status, lastErr string, fires int, next time.Time) {
	t.Helper()
	sched, fr, _, defID, st := schedulerFixture(t, def, time.Now().Add(-time.Minute))
	teams, syncer, writer := &fakeTeams{}, &fakeSyncer{out: runner.DocumentSyncOutcome{OK: true}}, &countingWriter{}
	sched.SetTeamWalkStarter(teams)
	sched.SetDocumentSyncer(syncer)
	sched.SetChannelWriter(writer)
	sched.SetAuthorCheck(check)
	fireT(t, sched)
	state := runState(t, st, defID)
	return len(fr.Calls()) + len(teams.Calls()) + len(syncer.calls) + writer.n, state.LastStatus, state.LastError, state.FireCount, state.NextRunAt
}

// Whatever a schedule delivers, a disabled author's starts nothing: the reason
// is its last error, no fire is counted, and the slot is spent.
func TestScheduler_ADisabledAuthorsScheduleStartsNothing(t *testing.T) {
	for name, def := range authorDefs() {
		t.Run(name, func(t *testing.T) {
			var asked *authz.SubjectRef
			var since time.Time
			before := time.Now()
			started, status, lastErr, fires, next := fireAs(t, def, func(_ context.Context, a *authz.SubjectRef, authored time.Time) (string, error) {
				asked, since = a, authored
				return "user disabled", nil
			})
			if started != 0 {
				t.Errorf("the tick started %d thing(s)", started)
			}
			if asked == nil || asked.TenantID != "t1" || asked.Subject != "op" {
				t.Errorf("asked about %+v, want the author t1/op", asked)
			}
			if since.Before(before) || since.After(time.Now()) {
				t.Errorf("asked as of %v, want when the def was written", since)
			}
			if status != "failed" || !strings.Contains(lastErr, "user disabled") || fires != 0 || !next.After(time.Now()) {
				t.Errorf("state = %q %q fires %d next %v; want failed with the reason, 0, advanced", status, lastErr, fires, next)
			}
		})
	}
}

// An account that cannot be read starts nothing either, but the slot is given
// back for the next tick.
func TestScheduler_AnUnreadableAuthorHoldsTheSlot(t *testing.T) {
	for name, def := range authorDefs() {
		t.Run(name, func(t *testing.T) {
			started, status, lastErr, fires, next := fireAs(t, def, func(context.Context, *authz.SubjectRef, time.Time) (string, error) {
				return "", errors.New("store down")
			})
			if started != 0 || status != "failed" || !strings.Contains(lastErr, "store down") || fires != 0 {
				t.Errorf("started %d, state %q %q fires %d; want 0, failed with the fault, 0", started, status, lastErr, fires)
			}
			if next.After(time.Now()) {
				t.Errorf("next_run_at = %v; the slot was not given back", next)
			}
		})
	}
}

// A standing author's schedule fires, and one with no recorded author (the
// operator's yaml, open mode) is not asked about.
func TestScheduler_AStandingOrUnrecordedAuthorFires(t *testing.T) {
	for name, def := range authorDefs() {
		t.Run(name, func(t *testing.T) {
			if started, status, lastErr, _, _ := fireAs(t, def, func(context.Context, *authz.SubjectRef, time.Time) (string, error) { return "", nil }); started != 1 {
				t.Errorf("a standing author: started %d (%s %s), want 1", started, status, lastErr)
			}
			if name == "sync" {
				return // a runtime sync def with no author is refused on its own account
			}
			def.ACLOwner = nil
			if started, status, lastErr, _, _ := fireAs(t, def, func(context.Context, *authz.SubjectRef, time.Time) (string, error) { return "user disabled", nil }); started != 1 {
				t.Errorf("no recorded author: started %d (%s %s), want 1", started, status, lastErr)
			}
		})
	}
}
