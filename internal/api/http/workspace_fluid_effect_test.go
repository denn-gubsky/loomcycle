package http

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluid/effects"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

const effectTree = `{"rev":3,"root":{"id":"s1","type":"screen","children":[
  {"id":"all","type":"text","text":"All"},
  {"id":"mine","type":"text","text":"Mine","visible_to":["owner"]},
  {"id":"b","type":"button","label":"Go","on":{"press":{"event":"go","share":true,"effects":[{"motion":"all","attention":"shake"}]}}},
  {"id":"q","type":"button","label":"Quiet","on":{"press":{"event":"quiet","effects":[{"motion":"all","attention":"shake"}]}}},
  {"id":"x","type":"button","label":"Once","on":{"press":{"event":"once","exclusive":true,"share":true,"effects":[{"motion":"all","attention":"glow"}]}}}
]}}`

type effectFixture struct {
	*sharedFixture
	hub              *effects.Hub
	alice, bob, erin *syncRecorder
}

func newEffectFixture(t *testing.T) *effectFixture {
	t.Helper()
	f := &effectFixture{sharedFixture: newSharedFixture(t, effectTree, lifecycle.SharingLimits{}), hub: effects.NewHub()}
	f.srv.SetFluidEffects(f.hub)
	f.share(t, lifecycle.MemberEntry{Kind: "user", ID: "erin", Role: "viewer"})
	f.alice, f.bob, f.erin = f.streamAs(t, alice, sharedBase), f.streamAs(t, bob, sharedBase), f.streamAs(t, erin, sharedBase)
	for _, w := range []*syncRecorder{f.alice, f.bob, f.erin} {
		w.waitFor(t, "event: data\n")
	}
	// A page is known to the hub just after its first frames.
	for end := time.Now().Add(5 * time.Second); f.send(t, "all") < 3; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the three pages are not known")
		}
	}
	return f
}

func (f *effectFixture) send(t *testing.T, node string, to ...string) int {
	t.Helper()
	return f.hub.Send(context.Background(), f.storedTree(t), effects.Play{Exposure: sharedID, To: to, Effects: []fluid.Effect{{Motion: node, Attention: "pulse", DelayMS: 7}}})
}

// An effect goes to the pages of the people it is for who see its node.
func TestFluidEffect_ReachesWhoSeesIt(t *testing.T) {
	f := newEffectFixture(t)
	for _, c := range []struct {
		node string
		to   []string
		want int
	}{
		{"all", nil, 3}, {"mine", nil, 1}, {"gone", nil, 0},
		{"all", []string{"participants"}, 1}, {"all", []string{"user:erin", "owner"}, 2},
		{"all", []string{"group:proj"}, 1}, {"mine", []string{"viewers"}, 0},
	} {
		if n := f.send(t, c.node, c.to...); n != c.want {
			t.Errorf("%s to %v: %d pages, want %d", c.node, c.to, n, c.want)
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.alice.waitFor(t, `data: {"effects":[{"motion":"mine","attention":"pulse","delay_ms":7}]}`)
	mustNotContain(t, "bob", f.bob.body(), []string{`"mine"`})
	mustNotContain(t, "erin", f.erin.body(), []string{`"mine"`})
}

// An effect on a node the agent has just drawn comes after that node; one
// from another replica, whose sender does not know the person, is held to
// what they see here.
func TestFluidEffect_ComesAfterTheTreeItNames(t *testing.T) {
	f := newEffectFixture(t)
	f.setSharedTree(t, strings.Replace(strings.Replace(effectTree, `"rev":3`, `"rev":4`, 1), `{"id":"all"`, `{"id":"fresh","type":"text"},{"id":"all"`, 1))
	if n := f.send(t, "fresh"); n != 3 {
		t.Errorf("%d pages, want 3", n)
	}
	f.bob.waitFor(t, `{"motion":"fresh"`)
	body := f.bob.body()
	if at := strings.Index(body, `"id":"fresh"`); at < 0 || at > strings.Index(body, `{"motion":"fresh"`) {
		t.Errorf("the effect came before its node:\n%s", body)
	}
}

// A person's shared effects play on the others' pages, once the event is
// accepted and never when it is refused.
func TestFluidEffect_AGestureIsSharedWithTheOthers(t *testing.T) {
	f := newEffectFixture(t)
	press := func(body string, want int) {
		t.Helper()
		if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", body); w.Code != want {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body.String())
		}
	}
	press(`{"node":"q","name":"quiet"}`, http.StatusAccepted)
	press(`{"node":"x","name":"once","seen_rev":1}`, http.StatusConflict)
	press(`{"node":"b","name":"go"}`, http.StatusAccepted)
	const shared = `{"effects":[{"motion":"all","attention":"shake"}]}`
	f.alice.waitFor(t, shared)
	f.erin.waitFor(t, shared)
	f.send(t, "all", "participants")
	time.Sleep(2 * fluidStreamPoll)
	if n := strings.Count(f.alice.body(), shared); n != 1 {
		t.Errorf("the owner's page got %d, want only the shared one", n)
	}
	mustNotContain(t, "bob", f.bob.body(), []string{"event: effect\ndata: " + shared})
	mustNotContain(t, "alice", f.alice.body(), []string{`"attention":"glow"}]}` + "\n\n"})
}
