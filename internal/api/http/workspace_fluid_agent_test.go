package http

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RFC IH P3 at the core's intake: an agent member's act takes a person's
// path with the agent's identity (§6.10), and every page's stream records
// who is here (§6.8).

const agentTree = `{"rev":3,"root":{"id":"s1","type":"screen","children":[
  {"id":"yes","type":"choice","label":"Yes","value":true,"on":{"press":{"event":"choose","wake":true}}},
  {"id":"task","type":"choice","label":"Take the task","value":true,"on":{"press":{"event":"take","wake":true,"claim":true}}},
  {"id":"own","type":"choice","label":"Owner only","value":true,"visible_to":["owner"],"on":{"press":{"event":"secret","wake":true}}}
]}}`

// agentOf admits user's run of the shared fixture's surface as an agent
// member that holds surface_join.
func agentOf(t *testing.T, f *sharedFixture, user string) lifecycle.AgentMember {
	t.Helper()
	return agentOfOn(t, f, user, sharedID)
}

// agentOfOn is agentOf on surface id.
func agentOfOn(t *testing.T, f *sharedFixture, user, id string) lifecycle.AgentMember {
	t.Helper()
	ctx := context.Background()
	sess, err := f.st.CreateSession(ctx, "acme", "assistant", user)
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_" + user + "_assistant", UserID: user, TenantID: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := f.m.AdmitAgent(ctx, lifecycle.AgentCaller{TenantID: "acme", UserID: user, RunID: run.ID, Join: true}, id)
	if err != nil {
		t.Fatalf("admit %s's agent: %v", user, err)
	}
	return m
}

func act(f *sharedFixture, m lifecycle.AgentMember, body string) workspacelink.Answer {
	return f.srv.SurfaceAgentAct(context.Background(), m, []byte(body))
}

// D13: an agent member's act is published as _agent:<run>, kind agent, for
// its user, never as a person: not its user, not the owner.
func TestSurfaceAct_AgentMemberPublishedAsAgentNeverPerson(t *testing.T) {
	f := newSharedFixture(t, agentTree, lifecycle.SharingLimits{})
	m := agentOf(t, f, "bob")
	if a := act(f, m, `{"node":"yes","name":"choose","value":true,"seen_rev":3}`); a.Status != http.StatusAccepted {
		t.Fatalf("bob's agent's act: %d %s", a.Status, a.Body)
	}
	ev := f.messages(t, "events")
	if len(ev) != 1 {
		t.Fatalf("events = %+v", ev)
	}
	stored := wsspec.StoredName("ws_2", "events")
	if ev[0].PublishedByUserID != wsspec.AgentPublisher(m.RunID) || wsspec.PublisherKind(stored, ev[0].PublishedByUserID) != wsspec.PublisherKindAgent {
		t.Fatalf("publisher %q; want the agent's own", ev[0].PublishedByUserID)
	}
	if role, _ := wsspec.SurfaceRoleOf(ev[0].Origin); role != wsspec.RoleAgent {
		t.Errorf("recorded role %q; want agent", role)
	}
	if u, _ := wsspec.SurfaceActingFor(ev[0].Origin); u != "bob" {
		t.Errorf("acting for %q; want bob", u)
	}
	var msg fluid.Message
	if err := json.Unmarshal(ev[0].Payload, &msg); err != nil || msg.Node != "yes" || msg.SeenRev == nil || *msg.SeenRev != 3 {
		t.Fatalf("the act's message: %s", ev[0].Payload)
	}
	b := &steer.ChannelBatch{Channel: "@web2/events", Stored: stored, RunUser: "alice",
		Messages: []steer.ChannelItem{{ID: ev[0].ID, Publisher: ev[0].PublishedByUserID, Payload: string(ev[0].Payload), Role: wsspec.RoleAgent, ActingFor: "bob"}}}
	line := loop.ChannelTurnContent(b)[1].Text
	if !strings.Contains(line, "an agent acting for bob") || strings.Contains(line, "the person using its surface") {
		t.Errorf("the run's line %q does not name an agent acting for bob", line)
	}
}

// A viewer's agent acts on nothing, as a viewer posts nothing; a node
// hidden from the agent's user answers stale, as a node the tree lacks.
func TestSurfaceAct_ViewerRefusedAndHiddenNodeStale(t *testing.T) {
	f := newSharedFixture(t, agentTree, lifecycle.SharingLimits{})
	if a := act(f, agentOf(t, f, "carol"), `{"node":"yes","name":"choose","value":true}`); a.Status != http.StatusForbidden || !strings.Contains(string(a.Body), "viewer") {
		t.Fatalf("carol's (viewer) agent: %d %s; want 403 viewer", a.Status, a.Body)
	}
	if a := act(f, agentOf(t, f, "bob"), `{"node":"own","name":"secret","value":true}`); a.Status != http.StatusConflict || !strings.Contains(string(a.Body), "stale") {
		t.Fatalf("an act on a node only the owner sees: %d %s; want 409 stale", a.Status, a.Body)
	}
	if ev := f.messages(t, "events"); len(ev) != 0 {
		t.Fatalf("a refused act was published: %+v", ev)
	}
}

// A claim an agent makes is the agent's, never its user's: its user's own
// gesture on the node is then refused claimed.
func TestSurfaceAct_AgentClaimIsTheAgentsOwn(t *testing.T) {
	f := newSharedFixture(t, agentTree, lifecycle.SharingLimits{})
	m := agentOf(t, f, "bob")
	if a := act(f, m, `{"node":"task","name":"take","value":true,"seen_rev":3}`); a.Status != http.StatusAccepted || !strings.Contains(string(a.Body), `"claim":"applied"`) {
		t.Fatalf("the agent's claim: %d %s", a.Status, a.Body)
	}
	e, err := f.st.WorkspaceExposureGet(context.Background(), "acme", sharedID)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := fluid.ParseTree([]byte(*e.FluidTree))
	if err != nil {
		t.Fatal(err)
	}
	if by := fluid.ClaimedBy(tr, "task"); by != wsspec.AgentPublisher(m.RunID) {
		t.Fatalf("claimed by %q; want the agent", by)
	}
	if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"task","name":"take","value":true,"seen_rev":4}`); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "claimed") {
		t.Fatalf("bob's own gesture on his agent's claim: %d %s; want 409 claimed", w.Code, w.Body)
	}
	// A claim's repeat is refused for everyone, the claimer included
	// (RFC IH §6.7): the agent's own again is 409 claimed too.
	if a := act(f, m, `{"node":"task","name":"take","value":true,"seen_rev":4}`); a.Status != http.StatusConflict || !strings.Contains(string(a.Body), "claimed") {
		t.Fatalf("the agent's own claim again: %d %s; want 409 claimed", a.Status, a.Body)
	}
}

// An agent's seen_rev past the stored revision is taken as the stored one,
// never refused and never named (RFC IH §6.4), as a page's is.
func TestSurfaceAct_AgentSeenRevAboveStoredIsClamped(t *testing.T) {
	f := newSharedFixture(t, agentTree, lifecycle.SharingLimits{})
	m := agentOf(t, f, "bob")
	if a := act(f, m, `{"node":"yes","name":"choose","value":true,"seen_rev":999}`); a.Status != http.StatusAccepted {
		t.Fatalf("an act with seen_rev past the stored one: %d %s; want accepted", a.Status, a.Body)
	}
	ev := f.messages(t, "events")
	var msg fluid.Message
	if len(ev) != 1 || json.Unmarshal(ev[0].Payload, &msg) != nil || msg.SeenRev == nil || msg.Rev == nil || *msg.SeenRev != *msg.Rev {
		t.Fatalf("the act's message: %+v; want seen_rev taken as the stored rev", ev)
	}
}

// An agent's acts spend its user's own bound: with one event a minute,
// bob's page and bob's agent share it, and alice's is untouched.
func TestSurfaceAct_CountsInItsUsersBounds(t *testing.T) {
	f := newSharedFixture(t, agentTree, lifecycle.SharingLimits{EventsPerMember: 1, WakesPerMember: 1})
	ev := `{"node":"yes","name":"choose","value":true}`
	if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", ev); w.Code != http.StatusAccepted {
		t.Fatalf("bob's event: %d %s", w.Code, w.Body)
	}
	if a := act(f, agentOf(t, f, "bob"), ev); a.Status != http.StatusTooManyRequests {
		t.Fatalf("bob's agent past bob's bound: %d %s; want 429", a.Status, a.Body)
	}
	if w := f.postAs(alice, sharedBase+fluidEventPath, "application/json", ev); w.Code != http.StatusAccepted {
		t.Fatalf("alice: %d %s", w.Code, w.Body)
	}
}

// presenceFixture is the shared fixture with presence_events on, its
// workspace row, and person's admission to the surface.
func presenceFixture(t *testing.T, person string) (*sharedFixture, store.WorkspaceRow, store.WorkspaceExposure) {
	t.Helper()
	f := newSharedFixture(t, agentTree, lifecycle.SharingLimits{})
	ctx := context.Background()
	if err := f.m.SetSurfacePresenceEvents(ctx, "acme", sharedID, true); err != nil {
		t.Fatal(err)
	}
	row, err := f.st.WorkspaceGet(ctx, "acme", "ws_2")
	if err != nil {
		t.Fatal(err)
	}
	e, _, err := f.m.OpenExposureAs(ctx, "acme", person, sharedID)
	if err != nil || !e.PresenceEvents {
		t.Fatalf("%s's admission: %+v, %v", person, e, err)
	}
	return f, row, e
}

// presenceTold is the presence notices on the surface's input, in order;
// any published by other than the runtime fails the test.
func presenceTold(t *testing.T, f *sharedFixture) []map[string]any {
	t.Helper()
	var told []map[string]any
	for _, msg := range f.messages(t, "input") {
		if msg.PublishedByUserID != wsspec.PublisherRuntime {
			t.Errorf("a presence notice published by %q; want the runtime", msg.PublishedByUserID)
		}
		var p map[string]any
		if json.Unmarshal(msg.Payload, &p) == nil && p["kind"] == fluid.KindPresence {
			told = append(told, p)
		}
	}
	return told
}

// Presence lives in the store and a person is present while any page of
// theirs is open, on any replica: bob's second page (replica B) is no
// coming, his first page's leaving is no going while the second is open,
// and the second's is. The owning agent is told on input, as the runtime,
// with no wake.
func TestSurfacePresence_AcrossReplicasAndPages(t *testing.T) {
	f, row, e := presenceFixture(t, "bob")
	ctx := context.Background()
	pageA := f.srv.fluidPresence(f.srv.exposures, row, *bob)
	b := &Server{}
	bus := channels.NewBus()
	b.SetFluidIntake(workspacelink.NewHandler(f.st, &channels.StorePublisher{Store: f.st, Bus: bus}, bus, 60), f.st, fluid.Limits{})
	b.exposures = newExposureHandler(testExposures{Manager: f.m, f: f.exposureFixture}, f.lim)
	pageB := b.fluidPresence(b.exposures, row, *bob)
	pageA(ctx, e, presenceHere)
	pageB(ctx, e, presenceHere)
	seen, err := workspacelink.ReadPresence(ctx, f.st, "acme", sharedID, time.Now())
	if err != nil || !seen["bob"].Present(time.Now()) || seen["bob"].Role != "participant" {
		t.Fatalf("presence read on another replica: %+v, %v", seen, err)
	}
	pageA(ctx, e, presenceGone)
	if told := presenceTold(t, f); len(told) != 1 || told[0]["member"] != "bob" || told[0]["present"] != true {
		t.Fatalf("after page A went, page B open: %v; want only bob came", told)
	}
	pageB(ctx, e, presenceGone)
	if told := presenceTold(t, f); len(told) != 2 || told[1]["present"] != false {
		t.Fatalf("after both went: %v; want bob came, then went", told)
	}
	if seen, _ := workspacelink.ReadPresence(ctx, f.st, "acme", sharedID, time.Now()); seen["bob"].Present(time.Now()) || seen["bob"].At.IsZero() {
		t.Fatalf("after both went: %+v; want bob not present, with a last_seen", seen["bob"])
	}
	if ev := f.messages(t, "events"); len(ev) != 0 {
		t.Fatalf("a presence notice woke the run: %+v", ev)
	}
}

// A quick come-and-go on one replica still tells the going: a coming and a
// going are each counted on their own.
func TestSurfacePresence_QuickComeAndGoStillTellsWent(t *testing.T) {
	f, row, e := presenceFixture(t, "bob")
	ctx := context.Background()
	page := f.srv.fluidPresence(f.srv.exposures, row, *bob)
	page(ctx, e, presenceHere)
	page(ctx, e, presenceGone)
	if told := presenceTold(t, f); len(told) != 2 || told[0]["present"] != true || told[1]["present"] != false {
		t.Fatalf("a quick come-and-go: %v; want came, then went", told)
	}
}

// The owner's page is recorded too, but never told as a coming: the owner
// is the run's own user (D12). A surface with no members records nothing.
func TestSurfacePresence_OwnerRecordedNeverToldUnsharedNotRecorded(t *testing.T) {
	f, row, e := presenceFixture(t, "alice")
	ctx := context.Background()
	f.srv.fluidPresence(f.srv.exposures, row, *alice)(ctx, e, presenceHere)
	if seen, err := workspacelink.ReadPresence(ctx, f.st, "acme", sharedID, time.Now()); err != nil || seen["alice"].Role != "owner" {
		t.Fatalf("the owner's presence: %+v, %v", seen, err)
	}
	if in := f.messages(t, "input"); len(in) != 0 {
		t.Fatalf("the owner's coming was told: %+v", in)
	}
	unshared := e
	unshared.Shared = false
	f.srv.fluidPresence(f.srv.exposures, row, auth.Principal{TenantID: "acme", Subject: "carol"})(ctx, unshared, presenceHere)
	if seen, _ := workspacelink.ReadPresence(ctx, f.st, "acme", sharedID, time.Now()); seen["carol"].Subject != "" {
		t.Fatalf("a page of a surface with no members was recorded: %+v", seen["carol"])
	}
}

// D29: an agent's act on a parked on_event start surface is queued and
// starts no run; a person's tap there does (TestSurfaceStart_*).
func TestSurfaceAct_AgentOnParkedStartSurfaceQueuesAndStartsNothing(t *testing.T) {
	f, fr := newStartFixture(t)
	m := agentOfOn(t, f.sharedFixture, "bob", parkedID)
	a := act(f.sharedFixture, m, startEvent)
	if a.Status != http.StatusAccepted || answerStart(t, string(a.Body)) != "" {
		t.Fatalf("bob's agent's act on a parked start surface: %d %s; want accepted, no start", a.Status, a.Body)
	}
	if n := len(fr.called()); n != 0 {
		t.Fatalf("an agent's act started %d runs", n)
	}
	if !f.claimReleased(t) {
		t.Fatal("an agent's act left a start claimed")
	}
}

// An agent has no page: its act on a theme switch is refused 422 and the
// stored design is unchanged.
func TestSurfaceAct_AgentThemePickRefusedDesignUnchanged(t *testing.T) {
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
	a := act(f, agentOf(t, f, "bob"), `{"node":"look","name":"theme","value":"sepia","seen_rev":2}`)
	if a.Status != http.StatusUnprocessableEntity || !strings.Contains(string(a.Body), errAgentThemePick) {
		t.Fatalf("an agent's theme pick: %d %s; want 422", a.Status, a.Body)
	}
	e, err := f.st.WorkspaceExposureGet(context.Background(), "acme", sharedID)
	if err != nil {
		t.Fatal(err)
	}
	if *e.FluidDesign != design {
		t.Fatalf("an agent's theme pick changed the design: %s", *e.FluidDesign)
	}
	if in := f.messages(t, fluid.ChannelInput); len(in) != 0 {
		t.Fatalf("a refused theme pick was published: %+v", in)
	}
}

// An agent's dismiss of a dialog only its user sees is published, but the
// dialog stays open in the stored tree: closing it would close its user's
// page (D7).
func TestSurfaceAct_AgentDismissLeavesStoredDialogOpen(t *testing.T) {
	f := newSharedFixture(t, dialogsTree, lifecycle.SharingLimits{})
	if a := act(f, agentOf(t, f, "bob"), `{"node":"bobs","name":"closed_bobs","seen_rev":2}`); a.Status != http.StatusAccepted {
		t.Fatalf("bob's agent dismisses bob's dialog: %d %s", a.Status, a.Body)
	}
	if n := fluid.FindNode(f.storedTree(t), "bobs"); n == nil || string(n.Props["open"]) != "true" {
		t.Fatalf("an agent's dismiss closed the stored dialog: %+v", n)
	}
}

// A person comes when their first page opens: a page's own refresh, or a
// second page while one is open, is no coming, and a page closing while
// another lives is no going.
func TestSurfacePresence_RefreshIsNoComing(t *testing.T) {
	f, _, _ := presenceFixture(t, "bob")
	ctx := context.Background()
	h := f.srv.fluidLink
	person := workspacelink.SurfacePerson{Subject: "bob", Role: store.WorkspaceRoleParticipant}
	got := []bool{
		h.NotePresence(ctx, "acme", sharedID, "pageA", person),
		h.NotePresence(ctx, "acme", sharedID, "pageA", person),
		h.NotePresence(ctx, "acme", sharedID, "pageB", person),
		h.LeavePresence(ctx, "acme", sharedID, "pageB", person),
		h.LeavePresence(ctx, "acme", sharedID, "pageA", person),
	}
	want := []bool{true, false, false, false, true}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("came/went per step: %v; want %v (A, A refresh, B, B closes, A closes)", got, want)
		}
	}
}
