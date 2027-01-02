package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// repeatsFixture is a team subscribed to `in` whose member never answers, so
// each of its walks ends only when the test ends it.
type repeatsFixture struct {
	*walkHarness
	prov   beganProvider
	timers *walkTimers
	sink   *captureSink
	now    time.Time // the backoff's clock
}

func newRepeatsFixture(t *testing.T, team string) *repeatsFixture {
	f := &repeatsFixture{walkHarness: newWalkHarness(t), prov: beganProvider{began: make(chan struct{}, 1)},
		timers: &walkTimers{}, sink: &captureSink{}, now: time.Now()}
	f.srv.providers = &stubResolver{p: f.prov}
	f.srv.subDrives.after = f.timers.after
	f.srv.subBackoff.now = func() time.Time { return f.now }
	f.srv.tokenAudit = f.sink
	seedTenantTeam(t, f.st, "acme", "wave", team)
	return f
}

// walk sweeps once, lets end end the walk it started, and returns when the
// walk is over.
func (f *repeatsFixture) walk(end func()) {
	f.t.Helper()
	select {
	case <-f.prov.began: // left by another member of the last walk
	default:
	}
	f.now = f.now.Add(maxSubscriptionBackoff)
	ctx, stop := context.WithCancel(context.Background())
	swept := make(chan error, 1)
	go func() {
		_, err := f.srv.SweepTeamSubscriptions(ctx)
		swept <- err
	}()
	defer stop()
	select {
	case <-f.prov.began:
	case err := <-swept:
		f.t.Fatalf("the sweep ended before a member ran: %v", err)
	}
	end()
	select {
	case err := <-swept:
		if err != nil {
			f.t.Fatal(err)
		}
	case <-time.After(30 * time.Second): // a safety net, not a measurement
		f.t.Fatal("the walk did not end")
	}
}

func (f *repeatsFixture) timeLimit() {
	f.t.Helper()
	if n, _ := f.timers.expire(); n != 1 {
		f.t.Fatalf("%d walks had a time limit, want 1", n)
	}
}

// waiting is the ids of the messages the team has not acknowledged.
func (f *repeatsFixture) waiting() []string {
	f.t.Helper()
	ctx := context.Background()
	from, err := f.st.ChannelCommittedCursor(ctx, "acme", "in", store.MemoryScopeTenant, "")
	if err != nil {
		f.t.Fatal(err)
	}
	msgs, err := f.st.ChannelPeek(ctx, "acme", "in", store.MemoryScopeTenant, "", from, 10)
	if err != nil {
		f.t.Fatal(err)
	}
	ids := []string{}
	for _, m := range msgs {
		ids = append(ids, m.ID)
	}
	return ids
}

// stopped is the audit records of messages given up on.
func (f *repeatsFixture) stopped() []audit.Event {
	f.sink.mu.Lock()
	defer f.sink.mu.Unlock()
	var out []audit.Event
	for _, ev := range f.sink.evs {
		if ev.Action == auditTeamMessageStopped {
			out = append(out, ev)
		}
	}
	return out
}

func (f *repeatsFixture) alarms() []store.AuthAlarmRow {
	f.t.Helper()
	rows, err := f.st.AuthAlarmList(context.Background(), 10)
	if err != nil {
		f.t.Fatal(err)
	}
	return rows
}

// wantStillRun fails unless every message waits and nobody was told anything.
func (f *repeatsFixture) wantStillRun(when string, ids []string) {
	f.t.Helper()
	if got := f.waiting(); fmt.Sprint(got) != fmt.Sprint(ids) {
		f.t.Fatalf("%s: waiting = %v, want %v", when, got, ids)
	}
	if evs, alarms := f.stopped(), f.alarms(); len(evs) != 0 || len(alarms) != 0 {
		f.t.Fatalf("%s: audit %+v, alarms %+v; want none", when, evs, alarms)
	}
}

// A message whose walks reach the time limit every time was run, and billed,
// once a day for ever.
func TestSweepTeamSubscriptions_TheThirdTimeLimitAcknowledgesTheMessage(t *testing.T) {
	f := newRepeatsFixture(t, waveTeam)
	f.feed("acme")
	ids := f.waiting()
	for i := 1; i < maxWalkLimitHits; i++ {
		f.walk(f.timeLimit)
		f.wantStillRun(fmt.Sprintf("after walk %d", i), ids)
	}
	f.walk(f.timeLimit)

	if got := f.waiting(); len(got) != 0 {
		t.Errorf("waiting = %v, want the message acknowledged", got)
	}
	evs := f.stopped()
	if len(evs) != 1 {
		t.Fatalf("%d audit records, want 1", len(evs))
	}
	if ev := evs[0]; ev.TargetTenant != "acme" || ev.TargetName != "team:wave" || ev.StoppedMessageChannel != "in" ||
		ev.StoppedMessageID != ids[0] || ev.StoppedMessageWalks != 3 {
		t.Errorf("audit = %+v", ev)
	}
	if raw, _ := json.Marshal(evs[0]); strings.Contains(string(raw), `write`) {
		t.Errorf("the message's body is in the audit record: %s", raw)
	}
	if got := f.alarms(); len(got) != 1 || got[0].Kind != store.AuthAlarmTeamWalkStopped || got[0].Target != "team acme/wave, channel in" {
		t.Errorf("alarms = %+v, want one that names the team", got)
	}
	f.now = f.now.Add(maxSubscriptionBackoff)
	if n, err := f.srv.SweepTeamSubscriptions(context.Background()); n != 0 || err != nil {
		t.Errorf("the next sweep started %d walks, %v; want none", n, err)
	}
}

// An operator's cancel is no time limit: it does not count, and the walks that
// were counted stay counted.
func TestSweepTeamSubscriptions_ACancelledWalkIsNotCounted(t *testing.T) {
	f := newRepeatsFixture(t, waveTeam)
	f.feed("acme")
	ids := f.waiting()
	f.walk(f.timeLimit)
	f.walk(f.timeLimit)
	f.walk(func() {
		for _, id := range f.srv.walks.runIDs() {
			if w, ok := f.srv.walks.get(id); ok {
				w.cancel(cancel.CauseWithReason("stopped by an operator"))
			}
		}
	})
	f.wantStillRun("after the cancel", ids)
	f.walk(f.timeLimit)
	if got, evs := f.waiting(), f.stopped(); len(got) != 0 || len(evs) != 1 || evs[0].StoppedMessageWalks != 3 {
		t.Errorf("waiting = %v, audit = %+v; want it stopped by its third time limit", got, evs)
	}
}

// A wave reads several messages, and an ack is a position: one that came later
// keeps the walks it has left.
func TestSweepTeamSubscriptions_ALaterMessageKeepsItsOwnCount(t *testing.T) {
	f := newRepeatsFixture(t, strings.Replace(waveTeam, `"max":1`, `"max":2`, 1))
	f.feed("acme")
	f.walk(f.timeLimit)
	f.walk(f.timeLimit)
	f.feed("acme")
	ids := f.waiting()
	f.walk(f.timeLimit)
	if got, evs := f.waiting(), f.stopped(); fmt.Sprint(got) != fmt.Sprint(ids[1:]) || len(evs) != 1 || evs[0].StoppedMessageID != ids[0] {
		t.Fatalf("waiting = %v, audit = %+v; want only %s stopped", got, evs, ids[0])
	}
	f.walk(f.timeLimit)
	if got := f.waiting(); len(got) != 1 {
		t.Fatalf("waiting = %v after the second message's second walk, want it still there", got)
	}
	f.walk(f.timeLimit)
	if got, evs := f.waiting(), f.stopped(); len(got) != 0 || len(evs) != 2 || evs[1].StoppedMessageWalks != 3 {
		t.Errorf("waiting = %v, audit = %+v; want the second stopped after its third", got, evs)
	}
}

// ackFailsStore refuses acks while down.
type ackFailsStore struct {
	store.Store
	down bool
}

func (s *ackFailsStore) ChannelAck(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID, cursor string) error {
	if s.down {
		return errors.New("the store is down")
	}
	return s.Store.ChannelAck(ctx, tenantID, channel, scope, scopeID, cursor)
}

// An ack that fails leaves the message and its count, and the next time limit
// tries again.
func TestSweepTeamSubscriptions_AFailedAckIsTriedAgainAtTheNextTimeLimit(t *testing.T) {
	f := newRepeatsFixture(t, waveTeam)
	st := &ackFailsStore{Store: f.srv.store, down: true}
	f.srv.store = st
	f.feed("acme")
	ids := f.waiting()
	var mu sync.Mutex
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(lockedWriter{&mu, &logs}, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	for range maxWalkLimitHits {
		f.walk(f.timeLimit)
	}
	f.wantStillRun("while acks fail", ids)
	// Logged before the ack, so a crash right after it leaves a trace.
	mu.Lock()
	got := logs.String()
	mu.Unlock()
	if !strings.Contains(got, "acknowledging a message without a result") || !strings.Contains(got, "message="+ids[0]+" walks=3") {
		t.Errorf("no log line before the ack of %s:\n%s", ids[0], got)
	}
	st.down = false
	f.walk(f.timeLimit)
	if got, evs := f.waiting(), f.stopped(); len(got) != 0 || len(evs) != 1 || evs[0].StoppedMessageWalks != 4 {
		t.Errorf("waiting = %v, audit = %+v; want it stopped with four walks counted", got, evs)
	}
}
