package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluideffects"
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
	hub              *fluideffects.Hub
	alice, bob, erin *syncRecorder
}

func newEffectFixture(t *testing.T) *effectFixture {
	t.Helper()
	f := &effectFixture{sharedFixture: newSharedFixture(t, effectTree, lifecycle.SharingLimits{}), hub: fluideffects.NewHub()}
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
	return f.hub.Send(context.Background(), f.storedTree(t), fluideffects.Play{Exposure: sharedID, To: to, Effects: []fluid.Effect{{Motion: node, Attention: "pulse", DelayMS: 7}}})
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

// An effect on a node the agent has just drawn comes after that node.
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
	onFakeClock(t, func(t *testing.T) {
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
	})
}

// What a lottie's complete shares says so: the animations it plays there send
// no complete, or two pages could start each other's without end.
func TestFluidEffect_WhatACompleteSharesIsMarkedChained(t *testing.T) {
	f := newEffectFixture(t)
	f.setSharedTree(t, strings.Replace(strings.Replace(effectTree, `"rev":3`, `"rev":4`, 1), `
  {"id":"all"`, `
  {"id":"cat","type":"lottie","src":{"file":"cat.json"},"on":{"complete":{"event":"over","share":true,"effects":[{"lottie":"cat"}]}}},
  {"id":"all"`, 1))
	if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"cat","name":"over"}`); w.Code != http.StatusAccepted {
		t.Fatal(w.Code, w.Body.String())
	}
	f.alice.waitFor(t, `data: {"chained":true,"effects":[{"lottie":"cat"}]}`)
}

// A list sent to several people plays on each page as far as it shows its
// nodes: without one hidden from the person, or one the gesture's own
// reaction has just removed.
func TestFluidEffect_APagePlaysWhatOfAListItShows(t *testing.T) {
	const more = `
  {"id":"hint","type":"text","text":"Hint"},
  {"id":"r","type":"button","label":"R","on":{"press":{"event":"r","share":true,"effects":[{"motion":"all","attention":"shake"},{"motion":"hint","attention":"glow"}],"then":[{"op":"remove","id":"hint"}]}}},
  {"id":"m","type":"button","label":"M","on":{"press":{"event":"m","share":true,"effects":[{"motion":"all","attention":"glow"},{"motion":"mine","attention":"glow"}]}}},
  {"id":"all"`
	f := newEffectFixture(t)
	f.setSharedTree(t, strings.Replace(strings.Replace(effectTree, `"rev":3`, `"rev":4`, 1), `
  {"id":"all"`, more, 1))
	for _, e := range []string{"m", "r"} {
		if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"`+e+`","name":"`+e+`"}`); w.Code != http.StatusAccepted {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	f.alice.waitFor(t, `data: {"effects":[{"motion":"all","attention":"glow"},{"motion":"mine","attention":"glow"}]}`)
	f.erin.waitFor(t, `data: {"effects":[{"motion":"all","attention":"glow"}]}`)
	f.alice.waitFor(t, `data: {"effects":[{"motion":"all","attention":"shake"}]}`)
	f.erin.waitFor(t, `data: {"effects":[{"motion":"all","attention":"shake"}]}`)
	mustNotContain(t, "erin", f.erin.body(), []string{`"motion":"mine"`})
}

// otherReplica is a backplane whose messages the test writes.
type otherReplica struct{ in chan coord.Event }

func (o otherReplica) Publish(context.Context, string, []byte) error { return nil }
func (o otherReplica) Subscribe(context.Context, string) (<-chan coord.Event, error) {
	return o.in, nil
}
func (o otherReplica) Close() error { return nil }

// A play from another replica, which does not know this one's people, is held
// to what each sees, to whom it is for and to their role as it is now.
func TestFluidEffect_FromAnotherReplicaIsHeldToEachPerson(t *testing.T) {
	f := newEffectFixture(t)
	other := otherReplica{in: make(chan coord.Event, 8)}
	if err := f.hub.Join(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	play := func(delay int, node string, p fluideffects.Play) {
		p.Exposure, p.Effects = sharedID, []fluid.Effect{{Motion: node, Attention: "shake", DelayMS: delay}}
		b, _ := json.Marshal(p)
		other.in <- coord.Event{Payload: b}
	}
	got := func(w *syncRecorder, delay int) bool {
		return strings.Contains(w.body(), fmt.Sprintf(`"delay_ms":%d}`, delay))
	}
	play(11, "mine", fluideffects.Play{})
	play(12, "all", fluideffects.Play{To: []string{"user:erin"}})
	play(13, "all", fluideffects.Play{NotSubject: "bob"})
	play(14, "all", fluideffects.Play{})
	for _, c := range []struct {
		who  string
		w    *syncRecorder
		want []int
	}{{"alice", f.alice, []int{11, 13, 14}}, {"bob", f.bob, []int{14}}, {"erin", f.erin, []int{12, 13, 14}}} {
		c.w.waitFor(t, `"delay_ms":14}`)
		for d := 11; d <= 14; d++ {
			if got(c.w, d) != slices.Contains(c.want, d) {
				t.Errorf("%s: play %d arrived: %v", c.who, d, got(c.w, d))
			}
		}
	}

	// Erin, a viewer until now, is made a participant; their open page is told
	// so at its next recheck, and only then takes what is for participants.
	f.share(t, lifecycle.MemberEntry{Kind: "user", ID: "erin", Role: "participant"})
	f.erin.waitFor(t, `"role":"participant"`)
	if n := f.send(t, "all", "participants"); n != 2 {
		t.Errorf("to participants: %d pages, want bob's and erin's", n)
	}
}
