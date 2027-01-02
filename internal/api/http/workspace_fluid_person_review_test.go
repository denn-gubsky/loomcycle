package http

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// RFC IH P2, the review of #3578: what an open stream sends as a person's
// standing changes, a claim whose event was not published, side channels,
// and the paths that must refuse a hidden node as a missing one.

// SurfacePersonGroups reads the fixture's personGroups when set, else the
// directory's cache.
func (x testExposures) SurfacePersonGroups(ctx context.Context, e store.WorkspaceExposure, subject string) ([]string, error) {
	if x.f.personGroups != nil {
		return x.f.personGroups(subject), nil
	}
	return x.Manager.SurfacePersonGroups(ctx, e, subject)
}

// lastSnapshot is the data of the last snapshot frame a stream sent.
func lastSnapshot(body string) string {
	i := strings.LastIndex(body, "event: snapshot\ndata: ")
	if i < 0 {
		return ""
	}
	rest := body[i+len("event: snapshot\ndata: "):]
	if j := strings.Index(rest, "\n"); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// waitLastSnapshot waits until the stream's last snapshot satisfies ok.
func waitLastSnapshot(t *testing.T, w *syncRecorder, what string, ok func(string) bool) {
	t.Helper()
	limit := 10 * time.Second
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "1" {
		limit = 3 * time.Minute
	}
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if ok(lastSnapshot(w.body())) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s: the stream's last snapshot is %s", what, lastSnapshot(w.body()))
}

const rolesTree = `{"rev":3,"root":{"id":"s1","type":"screen","children":[
  {"id":"all","type":"text","text":"For everyone"},
  {"id":"pnode","type":"text","text":"Only participants","visible_to":["participants"]},
  {"id":"team","type":"text","text":"Team note","visible_to":["group:proj"]}
]}}`

// A member demoted while their stream is open stops being sent what their
// old role saw, by the stream's next recheck.
func TestFluidStream_DemotedMemberLosesTheOldRolesNodes(t *testing.T) {
	f := newSharedFixture(t, rolesTree, lifecycle.SharingLimits{})
	w := f.streamAs(t, bob, sharedBase)
	w.waitFor(t, "Only participants")
	f.share(t, lifecycle.MemberEntry{Kind: "user", ID: "bob", Role: "viewer"})
	waitLastSnapshot(t, w, "bob demoted to viewer", func(s string) bool {
		return strings.Contains(s, "For everyone") && !strings.Contains(s, "Only participants")
	})
}

// A person who leaves a group while their stream is open stops being sent
// the group's nodes by the stream's next recheck.
func TestFluidStream_LeavingAGroupWithdrawsItsNode(t *testing.T) {
	f := newSharedFixture(t, rolesTree, lifecycle.SharingLimits{})
	var groups atomic.Value
	groups.Store([]string{"proj"})
	f.personGroups = func(subject string) []string {
		if subject != "erin" {
			return nil
		}
		return groups.Load().([]string)
	}
	f.share(t, lifecycle.MemberEntry{Kind: "user", ID: "erin", Role: "viewer"})
	w := f.streamAs(t, erin, sharedBase)
	w.waitFor(t, "Team note")
	groups.Store([]string{})
	waitLastSnapshot(t, w, "erin left proj", func(s string) bool {
		return strings.Contains(s, "For everyone") && !strings.Contains(s, "Team note")
	})
}

// A change only of what is hidden from a person sends them nothing: no
// revision, no transition. The next change they can see is sent.
func TestFluidStream_HiddenOnlyChangeSendsNothing(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		f := newSharedFixture(t, rolesTree, lifecycle.SharingLimits{})
		w := f.streamAs(t, carol, sharedBase)
		w.waitFor(t, `"rev":3`)
		f.setSharedTree(t, strings.Replace(strings.Replace(rolesTree, `"rev":3`, `"rev":4`, 1), "Only participants", "Participants, moved", 1))
		// A data change after it: the poll that sends carol the data frame has
		// read the hidden change too.
		data := `{"rev":1,"values":{"n":1}}`
		if ok, err := f.st.WorkspaceExposureSetData(context.Background(), "acme", sharedID, nil, &data); err != nil || !ok {
			t.Fatalf("set data: %v, %v", ok, err)
		}
		w.waitFor(t, `"values":{"n":1}`)
		f.setSharedTree(t, strings.Replace(strings.Replace(rolesTree, `"rev":3`, `"rev":5`, 1), "For everyone", "Everyone, moved", 1))
		w.waitFor(t, "Everyone, moved")
		if strings.Contains(w.body(), `"rev":4`) {
			t.Fatalf("carol was sent a revision that changed only a node hidden from her:\n%s", w.body())
		}
	})
}

// A claim whose event could not be published is taken back, so nobody,
// the claimer included, is locked out by a gesture the agent never got.
func TestFluidClaim_ReleasedWhenItsEventIsNotPublished(t *testing.T) {
	f := newSharedFixture(t, claimTree, lifecycle.SharingLimits{})
	writer := f.srv.fluidLink.Writer
	f.srv.fluidLink.Writer = failingWriter{}
	if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"task","name":"take","seen_rev":2}`); w.Code == http.StatusAccepted {
		t.Fatalf("a claim whose event failed: %d %s", w.Code, w.Body)
	}
	if by := fluid.ClaimedBy(f.storedTree(t), "task"); by != "" {
		t.Fatalf("the claim of an unpublished event stays, by %q", by)
	}
	f.srv.fluidLink.Writer = writer
	if w := f.postAs(alice, sharedBase+fluidEventPath, "application/json", `{"node":"task","name":"take","seen_rev":4}`); w.Code != http.StatusAccepted {
		t.Fatalf("a claim after the failed one was released: %d %s", w.Code, w.Body)
	}
}

// RFC §6.7: a later event on a claimed node is 409 claimed for everyone,
// the claimer included, until the agent changes the node: a double-click
// publishes once.
func TestFluidClaim_TheClaimersDoubleClickPublishesOnce(t *testing.T) {
	f := newSharedFixture(t, claimTree, lifecycle.SharingLimits{})
	if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"task","name":"take","seen_rev":2}`); w.Code != http.StatusAccepted {
		t.Fatalf("bob's claim: %d %s", w.Code, w.Body)
	}
	if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"task","name":"take","seen_rev":3}`); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"claimed"`) {
		t.Fatalf("bob's second tap: %d %s; want 409 claimed", w.Code, w.Body)
	}
	if n := len(f.messages(t, "events")); n != 1 {
		t.Fatalf("published %d events; want bob's one", n)
	}
}

// A seen_rev above the stored revision is taken as the stored revision: the
// answer is the same as for the exact one, so a post cannot probe how far
// the stored tree has moved (hidden changes included). The same holds for
// a render error's rev.
func TestFluidIntake_ATooHighRevisionAnswersAsTheStoredOne(t *testing.T) {
	f := newSharedFixture(t, visibleTree, lifecycle.SharingLimits{})
	exact := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"open","name":"go","seen_rev":3}`)
	high := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"open","name":"go","seen_rev":999999}`)
	if exact.Code != http.StatusAccepted || high.Code != exact.Code {
		t.Fatalf("exact seen_rev %d %s; too high %d %s", exact.Code, exact.Body, high.Code, high.Body)
	}
	ev := f.messages(t, "events")
	if len(ev) != 2 || !strings.Contains(canonJSON(t, ev[1].Payload), `"seen_rev":3`) {
		t.Fatalf("the too-high seen_rev was not taken as the stored revision: %+v", ev)
	}
	for _, body := range []string{`{"node":"open","name":"go","seen_rev":-1}`} {
		if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", body); strings.Contains(w.Body.String(), "3") {
			t.Errorf("%s: the answer names the stored revision: %s", body, w.Body)
		}
	}
	// A render error of a too-high revision is answered as a published one,
	// and dropped: the page never drew that revision.
	errHigh := f.postAs(bob, sharedBase+fluidErrorPath, "application/json", `{"rev":999999,"message":"boom"}`)
	if errHigh.Code != http.StatusAccepted || strings.TrimSpace(errHigh.Body.String()) != `{"reported":true}` {
		t.Fatalf("a render error of a too-high revision: %d %s", errHigh.Code, errHigh.Body)
	}
	if in := f.messages(t, "input"); len(in) != 0 {
		t.Fatalf("a render error of a revision never drawn was published: %+v", in)
	}
}

// The commit reads the entry's guards as stored now: a claim the agent added
// after the post was checked holds, and a refused claim's answer says
// nothing of the tree's sizes.
func TestFluidCommit_ReadsTheGuardsAsStoredNow(t *testing.T) {
	claimedNow := strings.Replace(claimTree, `"label":"Take task",`, `"label":"Take task","claimed_by":"dave","claimed_at":"2026-12-16T10:00:00Z",`, 1)
	e := store.WorkspaceExposure{ID: sharedID, TenantID: "acme", UserID: "alice", FluidTree: &claimedNow}
	seen := 2
	c := &fluidCommit{trees: &treeWriteCounter{}, rows: fixedRows{e: e}, e: e, viewer: fluid.Viewer{Subject: "bob", Role: fluid.RoleParticipant},
		msg: fluid.Message{Node: "task", Name: "take", SeenRev: &seen}, guards: fluid.Guards{Exclusive: true}, by: "bob", now: time.Now, from: claimTree}
	if a, refused := c.apply(context.Background()); !refused || !strings.Contains(string(a.Body), `"claimed"`) {
		t.Fatalf("a claim stored since the check: refused %v, %s", refused, a.Body)
	}
	e.FluidTree = new(string)
	*e.FluidTree = claimTree
	c = &fluidCommit{trees: &treeWriteCounter{}, rows: fixedRows{e: e}, e: e, viewer: fluid.Viewer{Subject: "bob", Role: fluid.RoleParticipant},
		msg: fluid.Message{Node: "task", Name: "take", SeenRev: &seen}, guards: fluid.Guards{Claim: true}, by: "bob", now: time.Now, from: claimTree,
		limits: fluid.Limits{MaxTreeBytes: len(claimTree) - 40}}
	a, refused := c.apply(context.Background())
	if !refused || strings.Contains(string(a.Body), "bytes") || strings.Contains(string(a.Body), "over") {
		t.Fatalf("a claim over the tree's bound: refused %v, %s", refused, a.Body)
	}
}

// A reaction the person's view does not hold (its then names what they
// cannot see) is applied, and the answer says nothing of it to them.
func TestFluidIntake_AReactionHiddenFromThePersonIsNotAnswered(t *testing.T) {
	f := newSharedFixture(t, visibleTree, lifecycle.SharingLimits{})
	w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"leak","name":"reveal","seen_rev":3}`)
	if w.Code != http.StatusAccepted || strings.Contains(w.Body.String(), "reaction") {
		t.Fatalf("bob's tap: %d %s; want no reaction field", w.Code, w.Body)
	}
	f.setSharedTree(t, visibleTree)
	if w := f.postAs(alice, sharedBase+fluidEventPath, "application/json", `{"node":"leak","name":"reveal","seen_rev":3}`); !strings.Contains(w.Body.String(), `"reaction":"applied"`) {
		t.Fatalf("the owner's tap: %d %s", w.Code, w.Body)
	}
}

const hiddenInputsTree = `{"rev":2,"root":{"id":"s1","type":"screen","children":[
  {"id":"pub","type":"text_input","bind":"pub","max_length":20},
  {"id":"secret","type":"text_input","bind":"secret","max_length":20,"visible_to":["owner"]},
  {"id":"dial","type":"x-dial","label":"Volume","visible_to":["owner"],"on":{"turn":{"event":"turn"}}}
]}}`

// A bound input and a component hidden from a person refuse their state
// post and component event exactly as ones the tree does not have, and the
// component's script is not served to them.
func TestFluidVisibleTo_HiddenInputAndComponentAnswerAsMissing(t *testing.T) {
	f := newSharedFixture(t, hiddenInputsTree, lifecycle.SharingLimits{})
	f.files = map[string][]byte{"components/dial.js": []byte("export default class {}")}
	state := `{"local":{"secret":"x"}}`
	event := `{"node":"dial","name":"turn","value":1}`
	hiddenState := f.postAs(bob, sharedBase+fluidStatePath, "application/json", state)
	hiddenEvent := f.postAs(bob, sharedBase+fluidComponentEventPath, "application/json", event)
	if hiddenState.Code == http.StatusAccepted || hiddenEvent.Code == http.StatusAccepted {
		t.Fatalf("posts on hidden nodes: state %d %s, component %d %s", hiddenState.Code, hiddenState.Body, hiddenEvent.Code, hiddenEvent.Body)
	}
	if w := f.as(bob, http.MethodGet, sharedBase+fluidComponentPath+"dial.js", nil); w.Code != http.StatusNotFound {
		t.Fatalf("a hidden component's script for bob: %d", w.Code)
	}
	if w := f.as(alice, http.MethodGet, sharedBase+fluidComponentPath+"dial.js", nil); w.Code != http.StatusOK {
		t.Fatalf("the owner's component script: %d", w.Code)
	}
	f.setSharedTree(t, `{"rev":2,"root":{"id":"s1","type":"screen","children":[{"id":"pub","type":"text_input","bind":"pub","max_length":20}]}}`)
	missingState := f.postAs(bob, sharedBase+fluidStatePath, "application/json", state)
	missingEvent := f.postAs(bob, sharedBase+fluidComponentEventPath, "application/json", event)
	for name, pair := range map[string][2]*struct {
		code int
		body string
	}{
		"state":     {{hiddenState.Code, hiddenState.Body.String()}, {missingState.Code, missingState.Body.String()}},
		"component": {{hiddenEvent.Code, hiddenEvent.Body.String()}, {missingEvent.Code, missingEvent.Body.String()}},
	} {
		if *pair[0] != *pair[1] {
			t.Errorf("%s: hidden answers %d %s; missing %d %s", name, pair[0].code, pair[0].body, pair[1].code, pair[1].body)
		}
	}
}

// A map hidden from a person serves them no tile, and fetches none.
func TestFluidVisibleTo_HiddenMapServesNoTile(t *testing.T) {
	f, fetched := mapSurface(t, strings.Replace(mapTree, `"type":"map",`, `"type":"map","visible_to":["participants"],`, 1), testMapTiles)
	if w := f.as(alice, http.MethodGet, surfaceBase+fluidTilesPath+"3/4/2", nil); w.Code != http.StatusNotFound {
		t.Fatalf("a tile of a map hidden from the owner: %d", w.Code)
	}
	if len(*fetched) != 0 {
		t.Fatalf("a hidden map's tile was fetched: %v", *fetched)
	}
}

// On a parked surface a hidden picture is not served and an event on a
// hidden node is the stale answer of a missing one; the owner's are served.
func TestSurfaceParked_HiddenNodesAnswerAsMissing(t *testing.T) {
	f := newParkedFixture(t)
	hidden := `{"rev":3,"root":{"id":"s1","type":"screen","children":[
  {"id":"pic","type":"image","file":"pics/a.png","alt":"a","visible_to":["owner"]},
  {"id":"yes","type":"choice","label":"Yes","value":true,"visible_to":["owner"],"on":{"press":{"event":"choose","wake":true}}}]}}`
	e, err := f.st.WorkspaceExposureGet(context.Background(), "acme", parkedID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.st.WorkspaceExposureSetTree(context.Background(), "acme", parkedID, e.FluidTree, &hidden); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if w := f.as(bob, http.MethodGet, parkedBase+fluidFilesPath+"pics/a.png", nil); w.Code != http.StatusNotFound {
		t.Fatalf("a hidden picture of a parked surface for bob: %d", w.Code)
	}
	if w := f.as(alice, http.MethodGet, parkedBase+fluidFilesPath+"pics/a.png", nil); w.Code != http.StatusOK {
		t.Fatalf("the owner's picture of a parked surface: %d", w.Code)
	}
	w := f.postAs(bob, parkedBase+fluidEventPath, "application/json", `{"node":"yes","name":"choose","value":true,"seen_rev":3}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "no such node") {
		t.Fatalf("bob's event on a hidden node of a parked surface: %d %s", w.Code, w.Body)
	}
	if n := len(f.parkedMessages(t, "events")); n != 0 {
		t.Fatalf("queued %d events on a hidden node", n)
	}
}
