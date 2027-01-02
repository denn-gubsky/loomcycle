package http

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/runstate"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A rule on a label sends a colleague's walks to an open stream, without what
// was said in them, and stops when it is taken away. What the rules do not
// name never comes.
func TestStreamWalks_ARuleSendsAColleaguesWalkUntilItIsTakenAway(t *testing.T) {
	srv, _ := runReadServer(t)
	bus := runstate.NewBus()
	srv.SetRunStateBus(bus)
	walk, inner := seedWalk(t, srv.store, "acme", "alice", map[string]string{"project": "p_81"})
	denied, _ := seedWalk(t, srv.store, "acme", "alice", map[string]string{"project": "p_81", "area": "legal"})
	other, _ := seedWalk(t, srv.store, "acme", "alice", map[string]string{"project": "p_9"})
	plain, _ := seedWalk(t, srv.store, "acme", "alice", nil)
	foreign, _ := seedWalk(t, srv.store, "evil", "alice", map[string]string{"project": "p_81"})
	mine, _ := seedWalk(t, srv.store, "acme", "bob", nil)
	publish := func(ids ...string) {
		t.Helper()
		for _, id := range ids {
			r, err := srv.store.GetRun(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			bus.Publish(runstate.RunStateEvent{RunID: r.ID, AgentID: r.AgentID, UserID: r.UserID, TenantID: r.TenantID, Status: "cancelled",
				Error: "SECRET error", StopReason: "secret_typed_reason", ParentContext: r.ParentContext})
		}
	}

	granted := memberBaselineSet(t, "acme", "bob", walkRead(authz.Allow, "walk:project/*"), walkRead(authz.Deny, "walk:area/legal"), walkRead(authz.Deny, "walk:project/p_9"))
	plainRules := memberBaselineSet(t, "acme", "bob")
	type answer struct {
		eff *authz.Effective
		err error
	}
	var now atomic.Pointer[answer]
	now.Store(&answer{eff: granted})
	var reads atomic.Int64
	rules := func(_ context.Context, p auth.Principal) (auth.Principal, error) {
		defer reads.Add(1)
		a := now.Load()
		p.Effective = a.eff
		return p, a.err
	}
	// set changes the rules and returns once the stream has read and applied
	// them: the second read after the change starts after the first is applied.
	set := func(a answer) {
		t.Helper()
		now.Store(&a)
		for from, end := reads.Load(), time.Now().Add(5*time.Second); reads.Load() < from+3; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the stream never read the rules again")
			}
		}
	}

	ctx, cancel := context.WithCancel(auth.WithPrincipal(context.Background(), member("acme", "bob", granted)))
	frames, done := make(chan connector.WalkStreamFrame, 256), make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.streamWalks(ctx, connector.WalkStreamRequest{}, func(f connector.WalkStreamFrame) error { frames <- f; return nil }, 5*time.Millisecond, rules)
	}()
	defer func() { cancel(); <-done }()
	if f := <-frames; !f.Open {
		t.Fatalf("first frame = %+v, want open", f)
	}
	// got publishes ids, then bob's own walk, and returns what came before it.
	got := func() []string {
		t.Helper()
		publish(walk, inner, denied, other, plain, foreign, mine)
		ids := []string{}
		for {
			f := nextWalkFrame(t, frames, "bob's own walk", func(f connector.WalkStreamFrame) bool { return f.Event != nil })
			if f.Event.RunID == mine {
				if f.Event.Content != "" || f.Event.Error != "SECRET error" {
					t.Errorf("bob's own event = %+v, want it whole", f.Event)
				}
				return ids
			}
			if f.Event.Content != "withheld" || f.Event.Error != "" || f.Event.StopReason != "cancelled" {
				t.Errorf("a colleague's event = %+v, want it withheld", f.Event)
			}
			ids = append(ids, f.Event.RunID)
		}
	}
	if ids := got(); !slices.Equal(ids, []string{walk, inner}) {
		t.Errorf("with the rule: events of %v, want %v", ids, []string{walk, inner})
	}
	set(answer{eff: plainRules})
	if ids := got(); len(ids) != 0 {
		t.Errorf("after the rule was taken away: events of %v, want none", ids)
	}
	set(answer{eff: granted})
	if ids := got(); len(ids) != 2 {
		t.Errorf("after the rule came back: events of %v, want two", ids)
	}
	set(answer{eff: granted, err: errors.New("store down")})
	if ids := got(); len(ids) != 0 {
		t.Errorf("while the rules cannot be read: events of %v, want none", ids)
	}
	set(answer{eff: granted})
	if ids := got(); len(ids) != 2 {
		t.Errorf("once they can be read again: events of %v, want two", ids)
	}
	// `open` shows more on the recorded reads, not here.
	set(answer{eff: memberBaselineSet(t, "acme", "bob", walkRule(authz.Allow, "open", "walk:project/p_81"), walkRead(authz.Deny, "walk:area/legal"))})
	if ids := got(); len(ids) != 2 {
		t.Errorf("with open: events of %v, want two", ids)
	}
}

// The walk's row that says who is needed follows the same rule, also when the
// access ends between the change and the look that follows it.
func TestStreamWalks_WhoIsNeededIsNotSaidAfterAccessEnded(t *testing.T) {
	srv, _ := runReadServer(t)
	srv.SetRunStateBus(runstate.NewBus())
	sess, err := srv.store.CreateSession(context.Background(), "acme", "team:dev", "alice")
	if err != nil {
		t.Fatal(err)
	}
	r, err := srv.store.CreateRun(context.Background(), sess.ID, store.RunIdentity{AgentID: "team:dev", UserID: "alice", TenantID: "acme",
		ParentContext: &store.ParentContext{Labels: map[string]string{"project": "p"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		eff  *authz.Effective
		want int
	}{
		{"granted", memberBaselineSet(t, "acme", "bob", walkRead(authz.Allow, "walk:project/p")), 1},
		{"taken_away", memberBaselineSet(t, "acme", "bob"), 0},
	} {
		sent := 0
		w := &walkStream{s: srv, own: true, userID: "bob", tree: srv.runTree(context.Background()), told: map[string]string{},
			looks: map[string][]time.Time{r.ID: {time.Now().Add(-time.Second)}},
			visit: func(f connector.WalkStreamFrame) error {
				sent++
				if f.Event.Content != "withheld" || f.Event.NeedsPerson == nil {
					t.Errorf("%s: %+v, want a withheld row that says who is needed", tc.name, f.Event)
				}
				return nil
			}}
		w.allow(member("acme", "bob", tc.eff))
		if err := w.look(context.Background()); err != nil || sent != tc.want {
			t.Errorf("%s: %d rows (%v), want %d", tc.name, sent, err, tc.want)
		}
	}
}
