package awaited_test

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/awaited"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

type walkFixture struct {
	t  *testing.T
	st store.Store
}

func newWalkFixture(t *testing.T) walkFixture {
	t.Helper()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "p.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return walkFixture{t, st}
}

// run writes a running run of agent inside walkID ("" = in no walk) and then
// its events, each a type and a payload.
func (f walkFixture) run(agent, walkID, state string, events ...string) store.Run {
	f.t.Helper()
	ctx := context.Background()
	sess, err := f.st.CreateSession(ctx, "t", agent, "u")
	if err != nil {
		f.t.Fatal(err)
	}
	id := store.RunIdentity{AgentID: agent, UserID: "u", TenantID: "t"}
	if walkID != "" {
		id.ParentContext = &store.ParentContext{WalkID: walkID, State: state, StateVisit: 1}
	}
	r, err := f.st.CreateRun(ctx, sess.ID, id)
	if err != nil {
		f.t.Fatal(err)
	}
	for i := 0; i < len(events); i += 2 {
		if err := f.st.AppendEvent(ctx, r.ID, events[i], []byte(events[i+1])); err != nil {
			f.t.Fatal(err)
		}
	}
	got, err := f.st.GetRun(ctx, r.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}

func (f walkFixture) ask(runID string, expires time.Time, pause *store.WalkPause) string {
	f.t.Helper()
	id, err := f.st.InterruptCreate(context.Background(), store.InterruptRow{InterruptID: "intr_" + runID + time.Now().Format("150405.000000000"),
		RunID: runID, Kind: store.InterruptKindQuestion, Status: store.InterruptStatusPending, Priority: "normal", Question: "?",
		CreatedAt: time.Now(), ExpiresAt: expires, WalkPause: pause})
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

const subscribing = `{"type":"tool_call","tool_use":{"id":"tu","name":"Channel","input":{"op":"subscribe","channel":"c"}}}`

// Every kind of wait, with the run to answer and where the walk stands; a run
// that waits for a channel or for its children, one that was answered, and one
// that has ended need nobody.
func TestPersonNeededBy_NamesEveryRunThatWaitsForAPerson(t *testing.T) {
	f := newWalkFixture(t)
	ctx := context.Background()
	walk := f.run("team:dev", "", "")
	asker := f.run("writer", walk.ID, "a", "tool_call", `{"type":"tool_call","tool_use":{"id":"q","name":"Interruption","input":{"op":"ask"}}}`,
		"tool_call", subscribing) // the newer open call must not hide the question
	exp := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	q := f.ask(asker.ID, exp, nil)
	parked := f.run("writer", walk.ID, "b", "awaiting_input", `{"type":"awaiting_input","awaiting_input":{"since_turn":1,"expires_at":"2027-01-01T00:00:00Z"}}`, "context_compaction", `{}`)
	held := f.run("reviewer", walk.ID, "c", "awaiting_review", `{"type":"awaiting_review","awaiting_review":{"round":1}}`)
	f.run("writer", walk.ID, "d", "tool_call", subscribing)
	f.run("writer", walk.ID, "e", "awaiting_children", `{"type":"awaiting_children","awaiting_children":{"child_run_ids":["r"]}}`)
	f.run("writer", walk.ID, "f", "awaiting_input", `{"type":"awaiting_input"}`, "user_input", `[]`)
	ended := f.run("writer", walk.ID, "g", "awaiting_input", `{"type":"awaiting_input"}`)
	if err := f.st.FinishRun(ctx, ended.ID, store.RunFailed, "", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	p := f.ask(walk.ID, time.Time{}, &store.WalkPause{Type: store.WalkPauseTransitionCap, Team: "dev", State: "qa"})
	quiet := f.run("team:dev", "", "")
	f.run("writer", quiet.ID, "a", "tool_call", subscribing)

	got := awaited.PersonNeededBy(ctx, f.st, walk, quiet)
	want := &awaited.PersonNeeded{Count: 4, Waits: []awaited.PersonWait{
		{Kind: "pause", RunID: walk.ID, State: "qa", InterruptID: p, PauseType: "transition_cap"},
		{Kind: "question", RunID: asker.ID, State: "a", Agent: "writer", InterruptID: q, ExpiresAt: exp.Format(time.RFC3339)},
		{Kind: "input", RunID: parked.ID, State: "b", Agent: "writer", ExpiresAt: "2027-01-01T00:00:00Z"},
		{Kind: "review", RunID: held.ID, State: "c", Agent: "reviewer"},
	}}
	if !reflect.DeepEqual(got[walk.ID], want) {
		t.Errorf("needs_person = %+v, want %+v", got[walk.ID], want)
	}
	if n, ok := got[quiet.ID]; ok {
		t.Errorf("a walk nobody is needed for = %+v, want it absent", n)
	}

	// Answered, the question is gone; the walk ended, nobody is needed.
	if err := f.st.InterruptResolve(ctx, q, "yes", "u", nil); err != nil {
		t.Fatal(err)
	}
	if n := awaited.PersonNeededBy(ctx, f.st, walk)[walk.ID]; n == nil || n.Count != 3 {
		t.Errorf("after the answer: %+v, want three waits", n)
	}
	walk.Status = store.RunFailed
	if n := awaited.PersonNeededBy(ctx, f.st, walk); len(n) != 0 {
		t.Errorf("an ended walk needs %+v, want nobody", n)
	}
}

// A walk started inside another pauses on both rows; what its members wait for
// is on its own.
func TestPersonNeededBy_AnInnerWalksPauseShowsOnTheOuterWalkToo(t *testing.T) {
	f := newWalkFixture(t)
	outer := f.run("team:outer", "", "")
	inner := f.run("team:inner", outer.ID, "sub")
	f.ask(inner.ID, time.Time{}, &store.WalkPause{Type: store.WalkPauseBreakpoint, Team: "inner", State: "x"})
	f.run("writer", inner.ID, "x", "awaiting_input", `{"type":"awaiting_input"}`)

	got := awaited.PersonNeededBy(context.Background(), f.st, outer, inner)
	if o := got[outer.ID]; o == nil || o.Count != 1 || o.Waits[0].RunID != inner.ID || o.Waits[0].Kind != "pause" {
		t.Errorf("outer = %+v, want the inner walk's pause alone", o)
	}
	if i := got[inner.ID]; i == nil || i.Count != 2 {
		t.Errorf("inner = %+v, want its pause and its member's wait", i)
	}
}

// cappedStore answers as if only the first n running runs fitted.
type cappedStore struct {
	store.Store
	n   int
	err error
}

func (c cappedStore) ListRunningRunsOfWalks(ctx context.Context, ids []string, _ int) ([]store.Run, bool, error) {
	if c.err != nil {
		return nil, false, c.err
	}
	return c.Store.ListRunningRunsOfWalks(ctx, ids, c.n)
}

// What was not looked at is said: a read that stopped short, or failed, never
// reads as "nobody is needed". The waits named are bounded, their count is not.
func TestPersonNeededBy_AnIncompleteReadIsPartial(t *testing.T) {
	f := newWalkFixture(t)
	ctx := context.Background()
	walk := f.run("team:dev", "", "")
	for range awaited.PersonWaitsMax + 3 {
		f.run("writer", walk.ID, "a", "awaiting_input", `{"type":"awaiting_input"}`)
	}
	if n := awaited.PersonNeededBy(ctx, f.st, walk)[walk.ID]; n == nil || n.Count != awaited.PersonWaitsMax+3 || len(n.Waits) != awaited.PersonWaitsMax || n.Partial {
		t.Errorf("complete read = %+v, want every wait counted and %d named", n, awaited.PersonWaitsMax)
	}
	if n := awaited.PersonNeededBy(ctx, cappedStore{Store: f.st, n: 1}, walk)[walk.ID]; n == nil || !n.Partial || n.Count != 0 {
		t.Errorf("a read that stopped at the walk's own run = %+v, want partial with no waits", n)
	}
	if n := awaited.PersonNeededBy(ctx, cappedStore{Store: f.st, err: errors.New("down")}, walk)[walk.ID]; n == nil || !n.Partial {
		t.Errorf("a failed read = %+v, want partial", n)
	}
}
