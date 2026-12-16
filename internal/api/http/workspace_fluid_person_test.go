package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RFC IH P2 at the route: what each person of a shared surface sees
// (visible_to), and gestures held against each other's (seen_rev,
// exclusive, claim), per-person theme and dialog close.

var erin = &auth.Principal{TenantID: "acme", Subject: "erin", Scopes: []string{"runs:read"}}

// visibleTree has a node for everyone, a card for bob alone (with a
// button and a picture), a button for the owner alone, a note for group
// proj, and a public button whose then names the owner's button. Its
// node_rev names hidden nodes too: no view may carry those ids.
const visibleTree = `{"rev":3,"node_rev":{"open":1,"bobbtn":3,"mine":3},"root":{"id":"s1","type":"screen","children":[
  {"id":"open","type":"button","label":"Everyone","on":{"press":{"event":"go","wake":true}}},
  {"id":"hand","type":"card","title":"Bob only card","visible_to":["user:bob"],"children":[
    {"id":"bobbtn","type":"button","label":"Play card","on":{"press":{"event":"play","wake":true}}},
    {"id":"bobpic","type":"image","file":"bob.png","alt":"x"}]},
  {"id":"mine","type":"button","label":"Owner secret","visible_to":["owner"],"on":{"press":{"event":"mine","wake":true}}},
  {"id":"team","type":"text","text":"Team note","visible_to":["group:proj"]},
  {"id":"leak","type":"button","label":"Reveal","on":{"press":{"event":"reveal","then":[{"op":"update","id":"mine","props":{"label":"Owner moved"}}]}}}
]}}`

// hiddenFrom is everything of a node hidden from someone that must never
// reach their page.
var (
	bobsOwn   = []string{`"hand"`, "Bob only card", `"bobbtn"`, "Play card", "bob.png"}
	ownersOwn = []string{`"mine"`, "Owner secret", "Owner moved"}
	teamOwn   = []string{`"team"`, "Team note"}
)

func mustNotContain(t *testing.T, who, body string, hidden []string) {
	t.Helper()
	for _, h := range hidden {
		if strings.Contains(body, h) {
			t.Errorf("%s was served %q:\n%s", who, h, body)
		}
	}
}

func mustContain(t *testing.T, who, body string, shown []string) {
	t.Helper()
	for _, h := range shown {
		if !strings.Contains(body, h) {
			t.Errorf("%s was not served %q:\n%s", who, h, body)
		}
	}
}

// setSharedTree replaces the shared fixture's stored tree, as the agent's
// command would.
func (f *sharedFixture) setSharedTree(t *testing.T, tree string) {
	t.Helper()
	e, err := f.st.WorkspaceExposureGet(context.Background(), "acme", sharedID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.st.WorkspaceExposureSetTree(context.Background(), "acme", sharedID, e.FluidTree, &tree); err != nil || !ok {
		t.Fatalf("set tree: %v, %v", ok, err)
	}
}

func (f *sharedFixture) storedTree(t *testing.T) fluid.Tree {
	t.Helper()
	e, err := f.st.WorkspaceExposureGet(context.Background(), "acme", sharedID)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := fluid.ParseTree([]byte(*e.FluidTree))
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// streamAs opens the surface's stream at base as p.
func (f *sharedFixture) streamAs(t *testing.T, p *auth.Principal, base string) *syncRecorder {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	r := httptest.NewRequest(http.MethodGet, base+fluidStreamPath, nil).WithContext(auth.WithPrincipal(ctx, *p))
	r.Host = "board.example"
	r.Header.Set("Authorization", "Bearer lc_test")
	w := &syncRecorder{ResponseRecorder: httptest.NewRecorder()}
	done := make(chan struct{})
	go func() { defer close(done); f.mux.ServeHTTP(w, r) }()
	t.Cleanup(func() { cancel(); <-done })
	return w
}

func (f *sharedFixture) share(t *testing.T, entries ...lifecycle.MemberEntry) {
	t.Helper()
	if _, err := f.m.ShareSurface(context.Background(), "acme", sharedID, lifecycle.MemberGrantor{Kind: "person", ID: "alice"}, entries, false, false); err != nil {
		t.Fatal(err)
	}
}

// A node hidden from a person, its subtree, its picture and a then that
// names it never reach that person: not in the tree, not on the stream.
func TestFluidVisibleTo_HiddenNodeNeverServed(t *testing.T) {
	f := newSharedFixture(t, visibleTree, lifecycle.SharingLimits{})
	f.share(t, lifecycle.MemberEntry{Kind: "user", ID: "erin", Role: "viewer"})
	tree := func(p *auth.Principal) string {
		w := f.as(p, http.MethodGet, sharedBase+fluidTreePath, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s's tree: %d", p.Subject, w.Code)
		}
		return w.Body.String()
	}
	carolTree := tree(carol)
	mustNotContain(t, "carol", carolTree, slices.Concat(bobsOwn, ownersOwn, teamOwn, []string{`"then"`, "node_rev"}))
	mustContain(t, "carol", carolTree, []string{`"open"`, `"leak"`})
	bobTree := tree(bob)
	mustNotContain(t, "bob", bobTree, slices.Concat(ownersOwn, teamOwn, []string{`"then"`}))
	mustContain(t, "bob", bobTree, bobsOwn[:4])
	aliceTree := tree(alice)
	mustNotContain(t, "alice", aliceTree, slices.Concat(bobsOwn, teamOwn, []string{"node_rev"}))
	mustContain(t, "alice", aliceTree, []string{`"mine"`, `"then"`})
	erinTree := tree(erin)
	mustContain(t, "erin (group proj)", erinTree, teamOwn)
	mustNotContain(t, "erin", erinTree, slices.Concat(bobsOwn, ownersOwn))

	w := f.streamAs(t, carol, sharedBase)
	w.waitFor(t, `"rev":3`)
	mustNotContain(t, "carol's stream", w.body(), slices.Concat(bobsOwn, ownersOwn, teamOwn, []string{`"then"`, "node_rev"}))

	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	f.files = map[string][]byte{"bob.png": png}
	if w := f.as(bob, http.MethodGet, sharedBase+fluidFilesPath+"bob.png", nil); w.Code != http.StatusOK {
		t.Fatalf("bob's own picture: %d", w.Code)
	}
	if w := f.as(carol, http.MethodGet, sharedBase+fluidFilesPath+"bob.png", nil); w.Code != http.StatusNotFound {
		t.Fatalf("a picture only a hidden node names, for carol: %d; want 404", w.Code)
	}
}

// An event on a node hidden from the person is refused exactly as one on a
// node the tree does not have, and nothing is published.
func TestFluidVisibleTo_EventOnHiddenNodeStale(t *testing.T) {
	f := newSharedFixture(t, visibleTree, lifecycle.SharingLimits{})
	hidden := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"mine","name":"mine","seen_rev":3}`)
	if hidden.Code != http.StatusConflict {
		t.Fatalf("bob's event on the owner's node: %d %s; want 409", hidden.Code, hidden.Body)
	}
	if w := f.postAs(alice, sharedBase+fluidEventPath, "application/json", `{"node":"bobbtn","name":"play","seen_rev":3}`); w.Code != http.StatusConflict {
		t.Fatalf("the owner's event on bob's node: %d %s; want 409", w.Code, w.Body)
	}
	if n := len(f.messages(t, "events")); n != 0 {
		t.Fatalf("events on hidden nodes published %d messages", n)
	}
	// The same post once the node is gone from the tree answers the same.
	without := strings.Replace(visibleTree, `{"id":"mine","type":"button","label":"Owner secret","visible_to":["owner"],"on":{"press":{"event":"mine","wake":true}}},`, "", 1)
	without = strings.Replace(without, `"then":[{"op":"update","id":"mine","props":{"label":"Owner moved"}}]`, `"wake":false`, 1)
	f.setSharedTree(t, without)
	gone := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"mine","name":"mine","seen_rev":3}`)
	if gone.Code != hidden.Code || gone.Body.String() != hidden.Body.String() {
		t.Fatalf("a hidden node answers %d %s; a missing one %d %s", hidden.Code, hidden.Body, gone.Code, gone.Body)
	}
	// A then that names a hidden node is still applied to the stored tree
	// when someone who sees the button presses it: the reaction is the
	// agent's, not the person's view.
	f.setSharedTree(t, visibleTree)
	if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"leak","name":"reveal","seen_rev":3}`); w.Code != http.StatusAccepted {
		t.Fatalf("bob's tap on a public button: %d %s", w.Code, w.Body)
	}
	if n := fluid.FindNode(f.storedTree(t), "mine"); n == nil || string(n.Props["label"]) != `"Owner moved"` {
		t.Fatalf("the stored tree after the reaction: %+v", n)
	}
}

const exclusiveTree = `{"rev":5,"node_rev":{"approve":4},"root":{"id":"s1","type":"screen","children":[
  {"id":"approve","type":"button","label":"Approve v4","on":{"press":{"event":"approve","wake":true,"exclusive":true}}}]}}`

// An exclusive gesture is accepted only when its node has not changed since
// the revision the person's page drew, and the event says both revisions.
func TestFluidExclusive_StaleSeenRevRefused(t *testing.T) {
	f := newSharedFixture(t, exclusiveTree, lifecycle.SharingLimits{})
	for _, body := range []string{`{"node":"approve","name":"approve","seen_rev":3}`, `{"node":"approve","name":"approve"}`} {
		w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", body)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"stale"`) {
			t.Fatalf("%s: %d %s; want 409 stale", body, w.Code, w.Body)
		}
	}
	if n := len(f.messages(t, "events")); n != 0 {
		t.Fatalf("refused exclusive gestures published %d", n)
	}
	if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"approve","name":"approve","seen_rev":9}`); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a seen_rev past the stored revision: %d %s; want 422", w.Code, w.Body)
	}
	if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"approve","name":"approve","seen_rev":4}`); w.Code != http.StatusAccepted {
		t.Fatalf("a gesture on what the node still is: %d %s", w.Code, w.Body)
	}
	ev := f.messages(t, "events")
	var m fluid.Message
	if len(ev) != 1 || json.Unmarshal(ev[0].Payload, &m) != nil || m.SeenRev == nil || *m.SeenRev != 4 || *m.Rev != 5 {
		t.Fatalf("published = %+v", ev)
	}
}

// fixedRows answers a commit's re-read with one stored tree.
type fixedRows struct{ e store.WorkspaceExposure }

func (r fixedRows) ExposureState(context.Context, string, string, string) (store.WorkspaceExposure, error) {
	return r.e, nil
}

// The commit holds an exclusive gesture to the tree as stored at publish
// time, not only as read when the post arrived: a change in between
// refuses it.
func TestFluidExclusive_ChangedAfterTheCheckRefused(t *testing.T) {
	moved := strings.Replace(exclusiveTree, `"rev":5,"node_rev":{"approve":4}`, `"rev":6,"node_rev":{"approve":6}`, 1)
	e := store.WorkspaceExposure{ID: sharedID, TenantID: "acme", UserID: "alice", FluidTree: &moved}
	seen := 4
	c := &fluidCommit{trees: nopTrees{}, rows: fixedRows{e: e}, e: e, viewer: fluid.Viewer{Subject: "bob", Role: fluid.RoleParticipant},
		msg: fluid.Message{Node: "approve", Name: "approve", SeenRev: &seen}, guards: fluid.Guards{Exclusive: true}, by: "bob", now: time.Now, from: exclusiveTree}
	if a, refused := c.apply(context.Background()); !refused || a.Status != http.StatusConflict {
		t.Fatalf("a node changed after the check: refused %v, %d %s", refused, a.Status, a.Body)
	}
}

// The commit refuses, with the stale answer of a node the tree lacks, a
// node hidden from the person after the post was checked, and a claim
// someone made after it; nothing is written.
func TestFluidCommit_HiddenOrClaimedSinceTheCheckRefused(t *testing.T) {
	hiddenNow := strings.Replace(claimTree, `"label":"Take task",`, `"label":"Take task","visible_to":["owner"],`, 1)
	claimedNow := strings.Replace(claimTree, `"label":"Take task",`, `"label":"Take task","claimed_by":"dave","claimed_at":"2026-12-16T10:00:00Z",`, 1)
	for name, c := range map[string]struct {
		stored string
		guards fluid.Guards
		want   string
	}{
		"hidden since, exclusive": {hiddenNow, fluid.Guards{Exclusive: true}, `"stale"`},
		"hidden since, claim":     {hiddenNow, fluid.Guards{Claim: true}, `"stale"`},
		"claimed since":           {claimedNow, fluid.Guards{Claim: true}, `"claimed"`},
	} {
		e := store.WorkspaceExposure{ID: sharedID, TenantID: "acme", UserID: "alice", FluidTree: &c.stored}
		seen := 2
		w := &treeWriteCounter{}
		commit := &fluidCommit{trees: w, rows: fixedRows{e: e}, e: e, viewer: fluid.Viewer{Subject: "bob", Role: fluid.RoleParticipant},
			msg: fluid.Message{Node: "task", Name: "take", SeenRev: &seen}, guards: c.guards, by: "bob", now: time.Now, from: claimTree}
		a, refused := commit.apply(context.Background())
		if !refused || a.Status != http.StatusConflict || !strings.Contains(string(a.Body), c.want) || w.n != 0 {
			t.Errorf("%s: refused %v, %d %s, %d writes", name, refused, a.Status, a.Body, w.n)
		}
	}
}

type treeWriteCounter struct{ n int }

func (c *treeWriteCounter) WorkspaceExposureSetTree(context.Context, string, string, *string, *string) (bool, error) {
	c.n++
	return true, nil
}

type nopTrees struct{}

func (nopTrees) WorkspaceExposureSetTree(context.Context, string, string, *string, *string) (bool, error) {
	return true, nil
}

const claimTree = `{"rev":2,"root":{"id":"s1","type":"screen","children":[
  {"id":"task","type":"button","label":"Take task","on":{"press":{"event":"take","wake":true,"claim":true}}}]}}`

// Of several people claiming one node at once, exactly one gets it; the
// rest are answered 409 claimed and publish nothing, until the agent
// changes the node.
func TestFluidClaim_SecondClaimRefused(t *testing.T) {
	f := newSharedFixture(t, claimTree, lifecycle.SharingLimits{})
	f.share(t, lifecycle.MemberEntry{Kind: "user", ID: "dave", Role: "participant"})
	people := []*auth.Principal{alice, bob, dave}
	codes := make([]int, len(people))
	bodies := make([]string, len(people))
	var wg sync.WaitGroup
	for i, p := range people {
		wg.Go(func() {
			w := f.postAs(p, sharedBase+fluidEventPath, "application/json", `{"node":"task","name":"take","seen_rev":2}`)
			codes[i], bodies[i] = w.Code, w.Body.String()
		})
	}
	wg.Wait()
	winner := ""
	for i, c := range codes {
		switch {
		case c == http.StatusAccepted && strings.Contains(bodies[i], `"claim":"applied"`):
			if winner != "" {
				t.Fatalf("two claims accepted: %s and %s", winner, people[i].Subject)
			}
			winner = people[i].Subject
		case c == http.StatusConflict && strings.Contains(bodies[i], `"claimed"`):
		default:
			t.Fatalf("%s: %d %s", people[i].Subject, c, bodies[i])
		}
	}
	if winner == "" {
		t.Fatalf("no claim accepted: %v %v", codes, bodies)
	}
	stored := f.storedTree(t)
	if got := fluid.ClaimedBy(stored, "task"); got != winner || stored.Rev != 3 {
		t.Fatalf("stored claim = %q at rev %d; want %q at 3", got, stored.Rev, winner)
	}
	if n := len(f.messages(t, "events")); n != 1 {
		t.Fatalf("published %d events; want the winner's only", n)
	}
	// The agent changes the node: the claim is released, and the next
	// person claims it.
	next, err := fluid.Apply(stored, fluid.Command{Fluid: 1, Kind: fluid.KindPatch, Ops: []fluid.PatchOp{{Op: fluid.PatchUpdate, ID: "task", Props: map[string]json.RawMessage{"label": json.RawMessage(`"Take task 2"`)}}}}, fluid.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(next)
	f.setSharedTree(t, string(b))
	loser := alice
	if winner == "alice" {
		loser = bob
	}
	if w := f.postAs(loser, sharedBase+fluidEventPath, "application/json", `{"node":"task","name":"take","seen_rev":4}`); w.Code != http.StatusAccepted {
		t.Fatalf("a claim after the agent changed the node: %d %s", w.Code, w.Body)
	}
	if got := fluid.ClaimedBy(f.storedTree(t), "task"); got != loser.Subject {
		t.Fatalf("claimed by %q; want %q", got, loser.Subject)
	}
}

// Every event carries the revision the page drew, beside the stored one,
// on a surface nobody shares too.
func TestFluidIntake_EventCarriesSeenRev(t *testing.T) {
	f := surfaceExposure(t, true)
	if w := f.postAs(alice, intakeEvent, "application/json", `{"node":"yes","name":"choose","value":true,"seen_rev":2}`); w.Code != http.StatusAccepted {
		t.Fatalf("an event with seen_rev: %d %s", w.Code, w.Body)
	}
	ev := f.surfaceMessages(t, fluid.ChannelEvents)
	var m fluid.Message
	if len(ev) != 1 || json.Unmarshal(ev[0].Payload, &m) != nil || m.SeenRev == nil || *m.SeenRev != 2 || *m.Rev != 3 {
		t.Fatalf("published = %+v", ev)
	}
}

const memberSwitchTree = `{"rev":2,"root":{"id":"s1","type":"screen","children":[
  {"id":"look","type":"theme_switch","label":"Theme","themes":["auto","light","dark","sepia"]}]}}`

// A member's theme pick is theirs (D6): the stored design stays the
// owner's, the event is theirs, and their own stream draws their theme
// once their page has kept it; the owner's pick is stored as before.
func TestFluidIntake_MemberThemePickIsTheirsAlone(t *testing.T) {
	f := newSharedFixture(t, memberSwitchTree, lifecycle.SharingLimits{})
	d, err := fluid.ResolveDesign(fluid.DesignSelection{System: "paper", Theme: "light"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(d)
	design := string(b)
	if ok, err := f.st.WorkspaceExposureSetDesign(context.Background(), "acme", sharedID, nil, &design); err != nil || !ok {
		t.Fatal(ok, err)
	}
	stored := func() fluid.DesignState {
		e, err := f.st.WorkspaceExposureGet(context.Background(), "acme", sharedID)
		if err != nil {
			t.Fatal(err)
		}
		d, err := fluid.ParseDesignState([]byte(*e.FluidDesign))
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"look","name":"theme","value":"sepia","seen_rev":2}`)
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"theme":"personal"`) {
		t.Fatalf("bob's pick: %d %s", w.Code, w.Body)
	}
	if got := stored(); got.Theme != "light" {
		t.Fatalf("a member's pick changed the stored design to %q", got.Theme)
	}
	in := f.messages(t, fluid.ChannelInput)
	if len(in) != 1 || in[0].PublishedByUserID != wsspec.PersonPublisher("bob") {
		t.Fatalf("input = %+v; want bob's pick", in)
	}
	// Bob's page keeps it in his host context; his stream draws it, the
	// owner's does not.
	if w := f.postAs(bob, sharedBase+fluidStatePath, "application/json", `{"host":{"theme":"sepia"}}`); w.Code != http.StatusAccepted {
		t.Fatalf("bob's state: %d %s", w.Code, w.Body)
	}
	bs := f.streamAs(t, bob, sharedBase)
	bs.waitFor(t, "event: design\n")
	if !strings.Contains(bs.body(), `"theme":"sepia"`) {
		t.Fatalf("bob's design frame does not draw his pick:\n%s", bs.body())
	}
	as := f.streamAs(t, alice, sharedBase)
	as.waitFor(t, "event: design\n")
	if strings.Contains(as.body(), `"theme":"sepia"`) {
		t.Fatalf("the owner's stream draws a member's pick:\n%s", as.body())
	}
	if w := f.postAs(alice, sharedBase+fluidEventPath, "application/json", `{"node":"look","name":"theme","value":"dark","seen_rev":2}`); w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"theme":"applied"`) {
		t.Fatalf("the owner's pick: %d %s", w.Code, w.Body)
	}
	if got := stored(); got.Theme != "dark" {
		t.Fatalf("the owner's pick was not stored: %q", got.Theme)
	}
}

const dialogsTree = `{"rev":2,"root":{"id":"s1","type":"screen","children":[
  {"id":"all","type":"dialog","title":"For all","open":true,"on":{"dismiss":{"event":"closed_all"}},"children":[{"id":"t1","type":"text","text":"a"}]},
  {"id":"bobs","type":"dialog","title":"Bob's","open":true,"visible_to":["user:bob"],"on":{"dismiss":{"event":"closed_bobs"}},"children":[{"id":"t2","type":"text","text":"b"}]}
]}}`

// A dialog several people see closes on the page of the one who closed it:
// the stored tree keeps it open for the others, and their dismiss is
// published as theirs (D7). One only they see closes in the stored tree.
func TestFluidIntake_SharedDialogCloseIsThePersons(t *testing.T) {
	f := newSharedFixture(t, dialogsTree, lifecycle.SharingLimits{})
	if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"all","name":"closed_all","seen_rev":2}`); w.Code != http.StatusAccepted {
		t.Fatalf("bob closes the shared dialog: %d %s", w.Code, w.Body)
	}
	if n := fluid.FindNode(f.storedTree(t), "all"); n == nil || string(n.Props["open"]) != "true" {
		t.Fatalf("a shared dialog was closed for everyone: %+v", n)
	}
	in := f.messages(t, fluid.ChannelInput)
	if len(in) != 1 || in[0].PublishedByUserID != wsspec.PersonPublisher("bob") {
		t.Fatalf("input = %+v; want bob's dismiss", in)
	}
	if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"bobs","name":"closed_bobs","seen_rev":2}`); w.Code != http.StatusAccepted {
		t.Fatalf("bob closes his own dialog: %d %s", w.Code, w.Body)
	}
	if n := fluid.FindNode(f.storedTree(t), "bobs"); n == nil || string(n.Props["open"]) != "false" {
		t.Fatalf("a dialog only bob sees stays open in the stored tree: %+v", n)
	}
}

// On a parked surface a participant's claim and prepared reaction apply to
// the stored tree as on a live one (RFC IH §6.13.4), and the event is
// queued for the run that adopts it.
func TestSurfaceParked_PreparedReactionAndClaimStillApply(t *testing.T) {
	f := newParkedFixture(t)
	tree := `{"rev":3,"root":{"id":"s1","type":"screen","children":[
  {"id":"q","type":"text","text":"Pick one"},
  {"id":"task","type":"button","label":"Take task","on":{"press":{"event":"take","wake":true,"claim":true,"then":[{"op":"update","id":"q","props":{"text":"Taken"}}]}}}]}}`
	e, err := f.st.WorkspaceExposureGet(context.Background(), "acme", parkedID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.st.WorkspaceExposureSetTree(context.Background(), "acme", parkedID, e.FluidTree, &tree); err != nil || !ok {
		t.Fatal(ok, err)
	}
	w := f.postAs(bob, parkedBase+fluidEventPath, "application/json", `{"node":"task","name":"take","seen_rev":3}`)
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"claim":"applied"`) || !strings.Contains(w.Body.String(), `"reaction":"applied"`) {
		t.Fatalf("bob's claim on a parked surface: %d %s", w.Code, w.Body)
	}
	e, err = f.st.WorkspaceExposureGet(context.Background(), "acme", parkedID)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := fluid.ParseTree([]byte(*e.FluidTree))
	if err != nil {
		t.Fatal(err)
	}
	if fluid.ClaimedBy(stored, "task") != "bob" || string(fluid.FindNode(stored, "q").Props["text"]) != `"Taken"` {
		t.Fatalf("the parked tree after bob's claim: %s", *e.FluidTree)
	}
	if n := len(f.parkedMessages(t, "events")); n != 1 {
		t.Fatalf("queued %d events; want bob's", n)
	}
	if w := f.postAs(alice, parkedBase+fluidEventPath, "application/json", `{"node":"task","name":"take","seen_rev":5}`); w.Code != http.StatusConflict {
		t.Fatalf("a second claim on a parked surface: %d %s; want 409", w.Code, w.Body)
	}
}
