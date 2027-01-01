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
	deadline := time.Now().Add(10 * time.Second)
	for f.rec.begun()[defID] < want {
		if time.Now().After(deadline) {
			f.t.Fatalf("%s: want %d walk(s); begun: %v", defID, want, f.rec.begun())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A walk that does not end used to hold the sweep: no team listed after it was
// walked, in this tick or any later one.
func TestSweepTeamSubscriptions_AHangingWalkDoesNotDelayAnotherTeam(t *testing.T) {
	f := newSweepFixture(t)
	hang, quick := f.arm("a", "hang"), f.arm("b", "quick")
	f.tick()
	f.waitWalks(hang, 1)
	f.waitWalks(quick, 1)

	// Nor does it delay the next tick, which leaves the team still walking alone.
	f.tick()
	f.waitWalks(quick, 2)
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
	f.tick()
	f.waitWalks(quick, 2)
	hanging := 0
	for id, n := range f.rec.begun() {
		if strings.Contains(id, "hang") {
			hanging += n
		}
	}
	if hanging > 2 {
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
