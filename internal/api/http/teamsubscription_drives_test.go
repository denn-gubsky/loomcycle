package http

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// walkRecorder stands in for the TeamDef tool: op=run counts the walk, and a
// walk of a team whose name starts with "hang" does not end until the test
// does. It never reads the source, so every team keeps its work.
type walkRecorder struct {
	mu    sync.Mutex
	walks map[string]int // def id -> walks begun
}

func (w *walkRecorder) Name() string                 { return "TeamDef" }
func (w *walkRecorder) Description() string          { return "" }
func (w *walkRecorder) InputSchema() json.RawMessage { return json.RawMessage(`{}`) }
func (w *walkRecorder) Execute(ctx context.Context, in json.RawMessage) (tools.Result, error) {
	var req struct {
		DefID string `json:"def_id"`
	}
	if err := json.Unmarshal(in, &req); err != nil {
		return tools.Result{}, err
	}
	w.mu.Lock()
	w.walks[req.DefID]++
	w.mu.Unlock()
	if strings.Contains(req.DefID, "hang") {
		<-ctx.Done()
		return tools.Result{}, ctx.Err()
	}
	return tools.Result{Text: "{}"}, nil
}

func (w *walkRecorder) begun() map[string]int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return maps.Clone(w.walks)
}

// sweepFixture is a server whose subscribed teams all have work waiting.
type sweepFixture struct {
	t      *testing.T
	srv    *Server
	rec    *walkRecorder
	ctx    context.Context
	sweeps sync.WaitGroup
}

func newSweepFixture(t *testing.T) *sweepFixture {
	t.Helper()
	srv, closeStore := channelFanFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	f := &sweepFixture{t: t, srv: srv, ctx: ctx, rec: &walkRecorder{walks: map[string]int{}}}
	t.Cleanup(func() { cancel(); f.sweeps.Wait(); closeStore() })
	srv.SetTeamDefTool(f.rec)
	// c1 is scope: global, and every tenant reads the operator's layer of it.
	if _, err := srv.systemPublisher.PublishNow(ctx, "c1", "", store.MemoryScopeGlobal, "",
		json.RawMessage(`{"pr":1}`), "_system", 0, 0); err != nil {
		t.Fatal(err)
	}
	return f
}

// arm promotes a team over c1 and returns its def id.
func (f *sweepFixture) arm(tenant, name string) string {
	f.t.Helper()
	seedTenantTeam(f.t, f.srv.store, tenant, name, subStarterGraph)
	return "tdf_" + tenant + "_" + name
}

// tick runs one sweep as the ticker does, without waiting for its walks.
func (f *sweepFixture) tick() {
	f.sweeps.Add(1)
	go func() {
		defer f.sweeps.Done()
		if _, err := f.srv.SweepTeamSubscriptions(f.ctx); err != nil && f.ctx.Err() == nil {
			f.t.Errorf("sweep: %v", err)
		}
	}()
}

// waitWalks waits until want walks of a def have begun.
func (f *sweepFixture) waitWalks(defID string, want int) {
	f.t.Helper()
	waitFor(f.t, fmt.Sprintf("%d walk(s) of %s", want, defID), func() bool {
		return f.rec.begun()[defID] >= want
	})
}

// tickUntilWalks ticks until want walks of a def have begun. One tick may come
// before the team's last walk is done with, and passes over it then.
func (f *sweepFixture) tickUntilWalks(defID string, want int) {
	f.t.Helper()
	waitFor(f.t, fmt.Sprintf("%d walk(s) of %s", want, defID), func() bool {
		if f.rec.begun()[defID] >= want {
			return true
		}
		f.tick()
		return false
	})
}

// hanging counts the walks begun of the teams whose walks do not end.
func (f *sweepFixture) hanging() int {
	n := 0
	for id, walks := range f.rec.begun() {
		if strings.Contains(id, "hang") {
			n += walks
		}
	}
	return n
}

// walkTimers stands in for the clock of the walks' time limit: nothing is due
// until expire.
type walkTimers struct {
	mu    sync.Mutex
	next  int
	armed map[int]func()
	limit time.Duration // the last one asked for
}

func (w *walkTimers) after(d time.Duration, f func()) func() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.armed == nil {
		w.armed = map[int]func(){}
	}
	id := w.next
	w.next++
	w.armed[id], w.limit = f, d
	return func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		_, ok := w.armed[id]
		delete(w.armed, id)
		return ok
	}
}

// expire lets the limit of every walk now running pass, and reports how many
// walks that was and the limit last asked for.
func (w *walkTimers) expire() (walks int, limit time.Duration) {
	w.mu.Lock()
	due, limit := w.armed, w.limit
	w.armed = nil
	w.mu.Unlock()
	for _, f := range due {
		f()
	}
	return len(due), limit
}

// A walk that does not end used to hold the sweep: no team listed after it was
// walked, in this tick or any later one.
func TestSweepTeamSubscriptions_AHangingWalkDoesNotDelayAnotherTeam(t *testing.T) {
	f := newSweepFixture(t)
	hang, quick := f.arm("a", "hang"), f.arm("b", "quick")
	f.tick()
	f.waitWalks(hang, 1)
	f.waitWalks(quick, 1)

	// Nor does it delay a later tick, which leaves the team still walking alone.
	f.tickUntilWalks(quick, 2)
	if n := f.rec.begun()[hang]; n != 1 {
		t.Errorf("%d walks of the hanging team at once, want 1", n)
	}
}

// One tenant's hanging walks leave room for another tenant's.
func TestSweepTeamSubscriptions_ATenantHasAtMostHalfOfTheWalks(t *testing.T) {
	f := newSweepFixture(t)
	for i := range 6 {
		f.arm("a", fmt.Sprintf("hang-%d", i))
	}
	quick := f.arm("b", "quick")
	f.tick()
	f.waitWalks(quick, 1)
	f.tickUntilWalks(quick, 2)
	if hanging := f.hanging(); hanging > 2 {
		t.Errorf("one tenant has %d walks at once, want at most 2", hanging)
	}
}

// A team retired while its walk waits for a place is out of service: it is not
// walked when its turn comes.
func TestSweepTeamSubscriptions_ATeamRetiredWhileItWaitsIsNotWalked(t *testing.T) {
	f := newSweepFixture(t)
	f.arm("a", "quick")
	subs, err := f.srv.listTeamSubscriptions(f.ctx)
	if err != nil || len(subs) != 1 {
		t.Fatalf("subscriptions: %v, %v", subs, err)
	}
	sub := subs[0]
	var holds []func()
	for range maxSubscribedWalksPerTenant {
		release, _ := f.srv.subDrives.place(f.ctx, "a")
		holds = append(holds, release)
	}
	type result struct {
		ran bool
		err error
	}
	got := make(chan result, 1)
	go func() {
		ran, err := f.srv.driveInTurn(f.ctx, sub)
		got <- result{ran, err}
	}()
	if err := f.srv.store.TeamDefSetRetired(f.ctx, sub.DefID, true); err != nil {
		t.Fatal(err)
	}
	for _, release := range holds {
		release()
	}
	if r := <-got; r.ran || r.err != nil || len(f.rec.begun()) != 0 {
		t.Errorf("ran=%v err=%v walks=%v, want no walk of a retired team", r.ran, r.err, f.rec.begun())
	}
}

// A walk that reaches its time limit is cancelled. Its place goes to a team
// that waits for one, and its own team, whose source it never acked, is walked
// again by a later sweep.
func TestSweepTeamSubscriptions_AWalkOverItsTimeLimitGivesUpItsPlace(t *testing.T) {
	f := newSweepFixture(t)
	timers := &walkTimers{}
	f.srv.subDrives.after = timers.after
	// The backoff's clock stands still, so a slow run does not outlast it.
	now := time.Now()
	f.srv.subBackoff.now = func() time.Time { return now }
	ids := []string{f.arm("a", "hang-0"), f.arm("a", "hang-1"), f.arm("a", "hang-2")}
	f.tick()
	waitFor(t, "the tenant's two places to be taken", func() bool { return f.hanging() == 2 })
	if n, limit := timers.expire(); n != 2 || limit != 24*time.Hour {
		t.Fatalf("%d walks had a limit of %v, want 2 with 24h", n, limit)
	}
	waitFor(t, "the third team to get a place", func() bool { return f.hanging() == 3 })
	timers.expire()
	f.sweeps.Wait() // every walk has ended

	for _, id := range ids {
		if f.srv.subBackoff.ready(id) {
			t.Errorf("%s may be walked again at once, want it paced like any failed walk", id)
		}
	}
	now = now.Add(maxSubscriptionBackoff)
	f.tick()
	waitFor(t, "two teams to be walked again", func() bool { return f.hanging() == 5 })
}

// beganProvider hangs like hangingProvider, and says when a call has begun.
type beganProvider struct {
	hangingProvider
	began chan struct{}
}

func (p beganProvider) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	select {
	case p.began <- struct{}{}:
	default:
	}
	return p.hangingProvider.Call(ctx, req)
}

// The time limit ends the runs of the walk's members with it, and leaves the
// message on the source.
func TestSweepTeamSubscriptions_TheTimeLimitEndsTheMembersRuns(t *testing.T) {
	h := newWalkHarness(t)
	prov := beganProvider{began: make(chan struct{}, 1)}
	h.srv.providers = &stubResolver{p: prov}
	timers := &walkTimers{}
	h.srv.subDrives.after = timers.after
	seedTenantTeam(t, h.st, "acme", "wave", waveTeam)
	h.feed("acme")
	ctx, cancel := context.WithCancel(context.Background())
	var sweepErr error
	swept := make(chan struct{})
	go func() {
		defer close(swept)
		_, sweepErr = h.srv.SweepTeamSubscriptions(ctx)
	}()
	t.Cleanup(func() { cancel(); <-swept })

	select {
	case <-prov.began:
	case <-swept:
		t.Fatalf("the sweep ended before its member ran: %v", sweepErr)
	}
	ids := h.srv.walks.runIDs()
	if len(ids) != 1 {
		t.Fatalf("live walks = %v, want one", ids)
	}
	walkID := ids[0]
	member, ok := memberOf(t, h.st, channels.SystemPublisherUserID, walkID)
	if !ok {
		t.Fatal("the walk has no member run")
	}
	if n, _ := timers.expire(); n != 1 {
		t.Fatalf("%d walks had a time limit, want 1", n)
	}
	select {
	case <-swept: // the sweep returns once the walk and its members have ended
	case <-time.After(30 * time.Second): // a safety net, not a measurement
		t.Fatal("the walk did not end at its time limit")
	}
	if sweepErr != nil {
		t.Fatal(sweepErr)
	}
	for what, id := range map[string]string{"walk": walkID, "member": member.ID} {
		run, err := h.st.GetRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status != store.RunCancelled || !strings.Contains(run.StopReason, "24 hour limit") {
			t.Errorf("%s run ended %s/%q, want cancelled by the time limit", what, run.Status, run.StopReason)
		}
	}
	subs, err := h.srv.listTeamSubscriptions(ctx)
	if err != nil || len(subs) != 1 {
		t.Fatalf("subscriptions: %v, %v", subs, err)
	}
	if has, err := h.srv.sourceHasWork(ctx, subs[0]); err != nil || !has {
		t.Errorf("source has work = %v, %v; want the message still there", has, err)
	}
}
