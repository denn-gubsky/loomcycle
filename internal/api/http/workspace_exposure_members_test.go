package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RFC IH P1 at the route: several people of one tenant in one surface,
// each with their own credential and role.

const sharedID = "fedcba9876543210fedcba98"

var (
	sharedBase = exposurePrefix + sharedID
	carol      = &auth.Principal{TenantID: "acme", Subject: "carol", Scopes: []string{"runs:read"}}
	dave       = &auth.Principal{TenantID: "acme", Subject: "dave", Scopes: []string{"runs:read"}}
	zedElse    = &auth.Principal{TenantID: "other", Subject: "bob", Scopes: []string{"runs:read"}}
	opAcme     = &auth.Principal{TenantID: "acme", Subject: "olga", Scopes: []string{"substrate:tenant"}}
)

// memberDirectory is the tenant's people for these tests.
type memberDirectory map[string]lifecycle.MemberFacts

func (d memberDirectory) Member(_ context.Context, tenant, subject, _ string) (lifecycle.MemberFacts, error) {
	return d[tenant+"/"+subject], nil
}
func (d memberDirectory) GroupExists(_ context.Context, tenant, group string) (bool, error) {
	return tenant == "acme" && group == "proj", nil
}
func (memberDirectory) FloorGroup(string) bool { return false }

// CallerCeiling is the server's own: it reads only the request's credential.
func (memberDirectory) CallerCeiling(ctx context.Context, tenant, subject, agent string) (bool, bool) {
	return surfaceMemberDirectory{}.CallerCeiling(ctx, tenant, subject, agent)
}

// sharedFixture is a surface opened by alice's run of agent planner on
// workspace web2, shared with bob (participant) and carol (viewer), with
// sharing on and the link wired; erin is in group proj.
type sharedFixture struct {
	*exposureFixture
	srv *Server
}

func newSharedFixture(t *testing.T, tree string, lim lifecycle.SharingLimits) *sharedFixture {
	t.Helper()
	f := newExposureFixture(t)
	ctx := context.Background()
	sess, err := f.st.CreateSession(ctx, "acme", "planner", "alice")
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_alice", UserID: "alice", TenantID: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.WorkspaceCreate(ctx, store.WorkspaceRow{ID: "ws_2", TenantID: "acme", UserID: "alice", Name: "web2",
		WorkerID: "wk1", Engine: "host", OwnerRunID: run.ID, RootRunID: run.ID, State: store.WorkspaceReady}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.WorkspaceExposureCreate(ctx, store.WorkspaceExposure{ID: sharedID, TenantID: "acme", UserID: "alice",
		WorkspaceID: "ws_2", Port: 8790, Kind: store.WorkspaceExposurePage, RunID: run.ID, WorkspaceName: "web2"}, 2); err != nil {
		t.Fatal(err)
	}
	decl, err := workspacelink.ParseDeclaration(json.RawMessage(`{
		"events": {"from": "app", "wake": true}, "input": {"from": "app"},
		"state": {"from": "app", "max_messages": 1, "listen": false}}`), 8)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.st.WorkspaceSetChannels(ctx, "acme", "ws_2", nil, &decl); err != nil || !ok {
		t.Fatalf("declare: %v, %v", ok, err)
	}
	if ok, err := f.st.WorkspaceExposureSetTree(ctx, "acme", sharedID, nil, &tree); err != nil || !ok {
		t.Fatalf("tree: %v, %v", ok, err)
	}
	all := lifecycle.MemberFacts{Exists: true, View: true, Act: true}
	erin := all
	erin.Groups = []string{"proj"}
	lim.Enabled = true
	if lim.MaxMembers == 0 {
		lim.MaxMembers = 8
	}
	if lim.EventsPerMember == 0 {
		lim.EventsPerMember, lim.WakesPerMember = 30, 6
	}
	f.m.SetSurfaceSharing(lim, memberDirectory{"acme/bob": all, "acme/carol": all, "acme/dave": all, "acme/erin": erin})
	srv := &Server{}
	bus := channels.NewBus()
	srv.SetFluidIntake(workspacelink.NewHandler(f.st, &channels.StorePublisher{Store: f.st, Bus: bus}, bus, 60), f.st, fluid.Limits{})
	srv.exposures = newExposureHandler(testExposures{Manager: f.m, f: f}, f.lim)
	f.fluid = srv.fluidSurface
	f.recheck = 50 * time.Millisecond
	f.rebuild()
	if _, err := f.m.ShareSurface(ctx, "acme", sharedID, lifecycle.MemberGrantor{Kind: "run", ID: run.ID},
		[]lifecycle.MemberEntry{{Kind: "user", ID: "bob", Role: "participant"}, {Kind: "user", ID: "carol", Role: "viewer"}}, false, false); err != nil {
		t.Fatal(err)
	}
	return &sharedFixture{exposureFixture: f, srv: srv}
}

func (f *sharedFixture) messages(t *testing.T, channel string) []store.ChannelMessage {
	t.Helper()
	msgs, err := f.st.ChannelPeek(context.Background(), "acme", wsspec.StoredName("ws_2", channel), store.MemoryScopeTenant, "", "", 50)
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}

// call serves one member-route request as p, with a bearer header.
func (f *sharedFixture) call(p *auth.Principal, method, path, body string, h func(http.ResponseWriter, *http.Request), hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer lc_test")
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	r.SetPathValue("id", sharedID)
	// The middleware stamps the rollout mode on every request.
	r = r.WithContext(authz.WithMode(auth.WithPrincipal(r.Context(), *p), authz.ModeCompat))
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

func TestFluidIntake_ViewerPostRefused(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	for _, c := range []struct{ path, body string }{
		{fluidEventPath, `{"node":"yes","name":"choose","value":true}`},
		{fluidStatePath, `{"local":{"note":"hi"}}`},
		// The decoder matches keys without case: the gate must too.
		{fluidStatePath, `{"LOCAL":{"note":"hi"}}`},
		{fluidStatePath, `{"Local":{"note":"hi"},"host":{"color_scheme":"dark"}}`},
		{fluidComponentEventPath, `{"node":"x","name":"y"}`},
		// A render error is the runtime's notice: a viewer forges none.
		{fluidErrorPath, `{"rev":3,"message":"boom"}`},
	} {
		w := f.postAs(carol, sharedBase+c.path, "application/json", c.body)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"viewer"`) {
			t.Errorf("a viewer's %s: %d %s; want 403 viewer", c.path, w.Code, w.Body)
		}
	}
	if n := len(f.messages(t, "events")) + len(f.messages(t, "input")) + len(f.messages(t, "state")); n != 0 {
		t.Fatalf("a viewer's refused posts published %d messages", n)
	}
	// Their own host context is all a viewer posts, kept apart from the
	// owner's state.
	w := f.postAs(carol, sharedBase+fluidStatePath, "application/json", `{"host":{"color_scheme":"dark"}}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("a viewer's host context: %d %s", w.Code, w.Body)
	}
	if n := len(f.messages(t, "state")); n != 0 {
		t.Fatalf("a viewer's host context landed on the owner's state (%d)", n)
	}
	// A participant's event and state pass.
	if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"yes","name":"choose","value":true}`); w.Code != http.StatusAccepted {
		t.Fatalf("a participant's event: %d %s", w.Code, w.Body)
	}
	if w := f.postAs(bob, sharedBase+fluidStatePath, "application/json", `{"local":{"note":"hi"}}`); w.Code != http.StatusAccepted {
		t.Fatalf("a participant's state: %d %s", w.Code, w.Body)
	}
}

// A participant's render error is held to their own record and bound: it
// never uses up the owner's once-per-revision report.
func TestFluidIntake_MemberErrorKeptApartFromOwners(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	report := `{"rev":3,"message":"boom"}`
	if w := f.postAs(bob, sharedBase+fluidErrorPath, "application/json", report); w.Code != http.StatusAccepted {
		t.Fatalf("bob's error: %d %s", w.Code, w.Body)
	}
	// A repeat is answered as the first (the answer never says whether it
	// was one) and not published again.
	if w := f.postAs(bob, sharedBase+fluidErrorPath, "application/json", report); w.Code != http.StatusAccepted {
		t.Fatalf("bob's second report of rev 3: %d %s; want 202 as the first", w.Code, w.Body)
	}
	if w := f.postAs(alice, sharedBase+fluidErrorPath, "application/json", report); w.Code != http.StatusAccepted {
		t.Fatalf("the owner's report of the same revision: %d %s; want it published", w.Code, w.Body)
	}
	// An older revision is no new report: it cannot be cycled.
	if w := f.postAs(alice, sharedBase+fluidErrorPath, "application/json", `{"rev":2,"message":"boom"}`); w.Code != http.StatusAccepted {
		t.Fatalf("the owner's report of an older revision: %d %s; want 202", w.Code, w.Body)
	}
	if n := len(f.messages(t, "input")); n != 2 {
		t.Fatalf("input holds %d notices; want bob's and the owner's, once each", n)
	}
}

// A removal by the owner or an operator changes who may act on a run's
// page, so it takes runs:create; a member leaves with the token that opens
// the page.
func TestExposureMembers_ChangesNeedARunsCreateToken(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	aliceRead := &auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{"runs:read"}}
	if w := f.call(aliceRead, http.MethodDelete, "/", `{"all":true}`, f.srv.handleExposureMembersDelete, nil); w.Code != http.StatusForbidden {
		t.Fatalf("the owner's removal with a read token: %d %s; want 403", w.Code, w.Body)
	}
	if _, err := roleAt(t, f, "bob"); err != nil {
		t.Fatal("a refused removal removed bob")
	}
	aliceRun := &auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{"runs:read", "runs:create"}}
	if w := f.call(aliceRun, http.MethodDelete, "/", `{"members":[{"kind":"user","id":"bob"}]}`, f.srv.handleExposureMembersDelete, nil); w.Code != http.StatusOK {
		t.Fatalf("the owner's removal with runs:create: %d %s", w.Code, w.Body)
	}
	if w := f.call(carol, http.MethodDelete, "/", ``, f.srv.handleExposureMembersDelete, nil); w.Code != http.StatusOK {
		t.Fatalf("carol leaves with a read token: %d %s", w.Code, w.Body)
	}
}

// An owner's removal asks the access-control question the PUT route asks,
// steer run:*: a deny refuses it, whatever the token's scopes.
func TestExposureMembers_RemovalAsksTheSteerRule(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	deny := authz.Rule{Effect: authz.Deny, Actions: []string{"steer"}, Resources: []string{"run:*"}}
	denied := &auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{"runs:read", "runs:create"},
		Effective: memberBaselineSet(t, "acme", "alice", deny)}
	w := f.call(denied, http.MethodDelete, "/", `{"all":true}`, func(w http.ResponseWriter, r *http.Request) {
		f.srv.handleExposureMembersDelete(w, r.WithContext(authz.WithMode(r.Context(), authz.ModeEnforce)))
	}, nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("the owner's removal under a steer deny: %d %s; want 403", w.Code, w.Body)
	}
	if _, err := roleAt(t, f, "bob"); err != nil {
		t.Fatal("a denied removal removed bob")
	}
	allowed := &auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{"runs:read", "runs:create"},
		Effective: memberBaselineSet(t, "acme", "alice")}
	w = f.call(allowed, http.MethodDelete, "/", `{"members":[{"kind":"user","id":"bob"}]}`, func(w http.ResponseWriter, r *http.Request) {
		f.srv.handleExposureMembersDelete(w, r.WithContext(authz.WithMode(r.Context(), authz.ModeEnforce)))
	}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("the owner's removal under the member baseline: %d %s", w.Code, w.Body)
	}
}

func TestFluidIntake_ParticipantEventPublishedUnderOwnId(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"yes","name":"choose","value":true}`); w.Code != http.StatusAccepted {
		t.Fatalf("bob's event: %d %s", w.Code, w.Body)
	}
	if w := f.postAs(alice, sharedBase+fluidEventPath, "application/json", `{"node":"yes","name":"choose","value":true}`); w.Code != http.StatusAccepted {
		t.Fatalf("alice's event: %d %s", w.Code, w.Body)
	}
	ev := f.messages(t, "events")
	if len(ev) != 2 || ev[0].PublishedByUserID != wsspec.PersonPublisher("bob") || ev[1].PublishedByUserID != wsspec.PersonPublisher("alice") {
		t.Fatalf("events = %+v", ev)
	}
}

// A custom component's event on a participant's page is published as the
// component's on that participant's page, with their role recorded, never
// as the owner's or as the participant's own action (RFC IH §6.6).
func TestFluidIntake_ParticipantComponentEventAttributedToTheirPage(t *testing.T) {
	f := newSharedFixture(t, componentTree, lifecycle.SharingLimits{})
	w := f.postAs(bob, sharedBase+fluidComponentEventPath, "application/json", `{"node":"dial","name":"turn","value":{"to":7}}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("bob's component event: %d %s", w.Code, w.Body)
	}
	ev := f.messages(t, "events")
	if len(ev) != 1 {
		t.Fatalf("events = %+v", ev)
	}
	if ev[0].PublishedByUserID != wsspec.ComponentPublisher("bob") {
		t.Errorf("publisher %q; want the component on bob's page", ev[0].PublishedByUserID)
	}
	if ev[0].Origin != wsspec.SurfaceRoleOrigin("participant") {
		t.Errorf("origin %q; want bob's role at publish, participant", ev[0].Origin)
	}
	b := &steer.ChannelBatch{Channel: "@web2/events", Stored: wsspec.StoredName("ws_2", "events"), RunUser: "alice",
		Messages: []steer.ChannelItem{{ID: ev[0].ID, Publisher: ev[0].PublishedByUserID, Payload: string(ev[0].Payload), Role: "participant"}}}
	if line := loop.ChannelTurnContent(b)[1].Text; !strings.Contains(line, "on the page of bob, a participant of its surface") {
		t.Errorf("the run's line %q does not name bob as a participant", line)
	}
}

// A recorded delivery keeps the run's user, so a replayed turn names a
// surface's people as the live one did (L3).
func TestChannelInputRow_ReplayKeepsTheRunsUser(t *testing.T) {
	live := &steer.ChannelBatch{Channel: "@web2/events", Stored: "_ws/ws_2/events", RunUser: "alice",
		Messages: []steer.ChannelItem{{ID: "m1", Publisher: wsspec.PersonPublisher("bob"), Payload: "{}"}}}
	row := channelInputRow{Channel: live.Channel, Stored: live.Stored, RunUser: live.RunUser,
		Messages: []channelInputRowEntry{{ID: "m1", Publisher: live.Messages[0].Publisher, Payload: "{}"}}}
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	var back channelInputRow
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if got, want := loop.ChannelTurnContent(back.batch())[1].Text, loop.ChannelTurnContent(live)[1].Text; got != want {
		t.Fatalf("replayed line %q; want the live one %q", got, want)
	}
}

func TestFluidIntake_RoleRecordedAtPublish(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"yes","name":"choose","value":true}`)
	f.postAs(alice, sharedBase+fluidEventPath, "application/json", `{"node":"yes","name":"choose","value":true}`)
	ev := f.messages(t, "events")
	if len(ev) != 2 || ev[0].Origin != wsspec.SurfaceRoleOrigin("participant") || ev[1].Origin != wsspec.SurfaceRoleOrigin("owner") {
		t.Fatalf("origins = %q, %q; want the roles at publish", ev[0].Origin, ev[1].Origin)
	}
	// bob's role changing later does not rewrite what he did.
	if _, err := f.m.ShareSurface(context.Background(), "acme", sharedID, lifecycle.MemberGrantor{Kind: "person", ID: "alice"},
		[]lifecycle.MemberEntry{{Kind: "user", ID: "bob", Role: "viewer"}}, false, false); err != nil {
		t.Fatal(err)
	}
	if ev := f.messages(t, "events"); ev[0].Origin != wsspec.SurfaceRoleOrigin("participant") {
		t.Fatalf("bob's recorded role moved to %q", ev[0].Origin)
	}
}

func TestSharedSurface_OwnerOnlySurfaceUnchanged(t *testing.T) {
	f := surfaceExposure(t, true)
	if w := f.postAs(alice, intakeEvent, "application/json", `{"node":"yes","name":"choose","value":true}`); w.Code != http.StatusAccepted {
		t.Fatalf("alice's event: %d %s", w.Code, w.Body)
	}
	if ev := f.surfaceMessages(t, "events"); len(ev) != 1 || ev[0].Origin != "" {
		t.Fatalf("an owner-only surface's event carries origin %q", ev[0].Origin)
	}
}

func TestFluidIntake_MemberStateKeptApartFromOwners(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	if w := f.postAs(alice, sharedBase+fluidStatePath, "application/json", `{"local":{"note":"mine"}}`); w.Code != http.StatusAccepted {
		t.Fatalf("alice's state: %d %s", w.Code, w.Body)
	}
	if w := f.postAs(bob, sharedBase+fluidStatePath, "application/json", `{"local":{"note":"bobs"}}`); w.Code != http.StatusAccepted {
		t.Fatalf("bob's state: %d %s", w.Code, w.Body)
	}
	st := f.messages(t, "state")
	if len(st) != 1 || !strings.Contains(string(st[0].Payload), `"mine"`) || st[0].PublishedByUserID != wsspec.PersonPublisher("alice") {
		t.Fatalf("the owner's state = %+v", st)
	}
	own := f.messages(t, wsspec.MemberStateChannel(sharedID, "bob"))
	if len(own) != 1 || !strings.Contains(string(own[0].Payload), `"bobs"`) || own[0].PublishedByUserID != wsspec.PersonPublisher("bob") {
		t.Fatalf("bob's state = %+v", own)
	}
}

func TestFluidPicture_MemberGetsOnlyTreesPictures(t *testing.T) {
	tree := `{"rev":1,"root":{"id":"s1","type":"screen","children":[{"id":"img","type":"image","file":"shown.png","alt":"x"}]}}`
	f := newSharedFixture(t, tree, lifecycle.SharingLimits{})
	// Both pictures exist, so a 404 is the route's refusal, not a miss.
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	f.files = map[string][]byte{"shown.png": png, "secret.png": png}
	if w := f.as(alice, http.MethodGet, sharedBase+fluidFilesPath+"secret.png", nil); w.Code != http.StatusOK {
		t.Fatalf("the owner's picture the tree does not name: %d; want 200, the file exists", w.Code)
	}
	if w := f.as(carol, http.MethodGet, sharedBase+fluidFilesPath+"shown.png", nil); w.Code != http.StatusOK {
		t.Fatalf("a member's picture the tree names: %d; want 200", w.Code)
	}
	f.mu.Lock()
	f.fileReads = nil
	f.mu.Unlock()
	if w := f.as(carol, http.MethodGet, sharedBase+fluidFilesPath+"secret.png", nil); w.Code != http.StatusNotFound {
		t.Fatalf("a member's picture the tree does not name: %d", w.Code)
	}
	f.mu.Lock()
	reads := slices.Clone(f.fileReads)
	f.mu.Unlock()
	if len(reads) != 0 {
		t.Fatalf("a member's refused picture was read from the workspace: %v", reads)
	}
	e, err := f.st.WorkspaceExposureGet(context.Background(), "acme", sharedID)
	if err != nil {
		t.Fatal(err)
	}
	e.MemberRole = store.WorkspaceRoleViewer
	if !fluidMemberMayShow(e, "shown.png") || fluidMemberMayShow(e, "secret.png") {
		t.Fatal("a member may load only the pictures the tree names")
	}
	e.MemberRole = ""
	if !fluidMemberMayShow(e, "secret.png") {
		t.Fatal("the owner's pictures are narrowed")
	}
}

func TestExposure_MemberOpensSharedSurfaceAtTheRoute(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	for _, p := range []*auth.Principal{alice, bob, carol} {
		if w := f.as(p, http.MethodGet, sharedBase+fluidTreePath, nil); w.Code != http.StatusOK {
			t.Errorf("%s reads the tree: %d", p.Subject, w.Code)
		}
	}
	unknown := f.as(alice, http.MethodGet, exposurePrefix+"aaaaaaaaaaaaaaaaaaaaaaaa"+fluidTreePath, nil)
	for _, p := range []*auth.Principal{dave, zedElse} {
		w := f.as(p, http.MethodGet, sharedBase+fluidTreePath, nil)
		if w.Code != http.StatusNotFound || w.Body.String() != unknown.Body.String() {
			t.Errorf("%s/%s: %d %q; want the unknown id's 404", p.TenantID, p.Subject, w.Code, w.Body)
		}
	}
}

// One person's prepared reaction moves the tree everyone sees (D7).
func TestFluidIntake_ParticipantReactionSeenByOtherMembers(t *testing.T) {
	f := newSharedFixture(t, reactionTree, lifecycle.SharingLimits{})
	w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"yes","name":"choose","value":true}`)
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"reaction":"applied"`) {
		t.Fatalf("bob's tap: %d %s", w.Code, w.Body)
	}
	for _, p := range []*auth.Principal{carol, alice} {
		if w := f.as(p, http.MethodGet, sharedBase+fluidTreePath, nil); !strings.Contains(w.Body.String(), `"rev":4`) || !strings.Contains(w.Body.String(), "fins") {
			t.Errorf("%s reads %s", p.Subject, w.Body)
		}
	}
}

func TestFluidBounds_OneMemberOverBoundOthersUnaffected(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{EventsPerMember: 2, WakesPerMember: 2})
	ev := `{"node":"yes","name":"choose","value":true}`
	for i := 0; i < 2; i++ {
		if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", ev); w.Code != http.StatusAccepted {
			t.Fatalf("bob's event %d: %d", i, w.Code)
		}
	}
	if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", ev); w.Code != http.StatusTooManyRequests {
		t.Fatalf("bob over his bound: %d %s; want 429", w.Code, w.Body)
	}
	if w := f.postAs(alice, sharedBase+fluidEventPath, "application/json", ev); w.Code != http.StatusAccepted {
		t.Fatalf("alice after bob's bound: %d %s", w.Code, w.Body)
	}
}

// A deny bound to the member's token after their stream opened ends it at
// the next recheck (the security review of L6): the recheck admits the
// member again under the credential it has just resolved, not the one the
// stream opened with.
func TestFluidStream_TokenDenyAddedLaterEndsMemberStream(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	var mu sync.Mutex
	denied := false
	f.reauth = func(*http.Request) (auth.Principal, error) {
		mu.Lock()
		defer mu.Unlock()
		p := *carol
		if denied {
			p.Effective = memberBaselineSet(t, "acme", "carol",
				authz.Rule{Effect: authz.Deny, Actions: []string{"view"}, Resources: []string{"surface:planner"}})
		}
		return p, nil
	}
	f.rebuild()
	bound := 5 * time.Second
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "1" {
		bound = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), bound+5*time.Second)
	defer cancel()
	r := httptest.NewRequest(http.MethodGet, sharedBase+fluidStreamPath, nil).WithContext(auth.WithPrincipal(ctx, *carol))
	r.Host = "board.example"
	r.Header.Set("Authorization", "Bearer lc_test")
	w := &syncRecorder{ResponseRecorder: httptest.NewRecorder()}
	done := make(chan struct{})
	go func() { defer close(done); f.mux.ServeHTTP(w, r) }()
	w.waitFor(t, `"rev":3`)
	mu.Lock()
	denied = true
	mu.Unlock()
	select {
	case <-done:
	case <-time.After(bound):
		t.Fatalf("the member's stream stayed open past %s after a deny on their token", bound)
	}
	if !strings.Contains(w.body(), `"closed":true`) {
		t.Errorf("the stream did not say the page closed:\n%s", w.body())
	}
}

// A member's open stream rechecks its membership every
// memberStreamRecheck, whatever the owner's streams' recheck is (the
// re-review of L2): an unshare ends it within that bound. Here the owner's
// recheck is an hour, so only the member's own bound can end it.
func TestFluidStream_RevokeEndsMemberStreamWithinFiveSeconds(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
		f.recheck = time.Hour
		f.rebuild()
		bound := memberStreamRecheck + 2*time.Second
		if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "1" {
			bound = 3 * time.Minute
		}
		ctx, cancel := context.WithTimeout(context.Background(), bound+5*time.Second)
		defer cancel()
		r := httptest.NewRequest(http.MethodGet, sharedBase+fluidStreamPath, nil).WithContext(auth.WithPrincipal(ctx, *carol))
		r.Host = "board.example"
		r.Header.Set("Authorization", "Bearer lc_test")
		w := &syncRecorder{ResponseRecorder: httptest.NewRecorder()}
		done := make(chan struct{})
		go func() { defer close(done); f.mux.ServeHTTP(w, r) }()
		w.waitFor(t, `"rev":3`)
		if _, err := f.m.UnshareSurface(context.Background(), "acme", sharedID, lifecycle.MemberGrantor{Kind: "person", ID: "alice"},
			[]store.WorkspaceExposureMemberKey{{Kind: "user", MemberID: "carol"}}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(bound):
			t.Fatalf("a revoked member's stream stayed open past %s", bound)
		}
		if !strings.Contains(w.body(), `"closed":true`) {
			t.Errorf("the revoked stream did not say the page closed:\n%s", w.body())
		}
	})
}

func TestExposure_RevokeEndsMemberStreamWithin30s(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	// The bound is wall-clock: LOOMCYCLE_TEST_SKIP_TIMING=1 (CI on a pull
	// request, a loaded runner) waits far longer, so only a stream that
	// never ends fails there. The closed frame is checked either way: a
	// stream ended by the test's own deadline sends none.
	bound := 15 * time.Second
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "1" {
		bound = 3 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), bound+5*time.Second)
	defer cancel()
	r := httptest.NewRequest(http.MethodGet, sharedBase+fluidStreamPath, nil).WithContext(auth.WithPrincipal(ctx, *carol))
	r.Host = "board.example"
	r.Header.Set("Authorization", "Bearer lc_test")
	w := &syncRecorder{ResponseRecorder: httptest.NewRecorder()}
	done := make(chan struct{})
	go func() { defer close(done); f.mux.ServeHTTP(w, r) }()
	w.waitFor(t, `"rev":3`)
	if _, err := f.m.UnshareSurface(context.Background(), "acme", sharedID, lifecycle.MemberGrantor{Kind: "person", ID: "alice"},
		[]store.WorkspaceExposureMemberKey{{Kind: "user", MemberID: "carol"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(bound):
		t.Fatalf("a revoked member's stream stayed open past %s", bound)
	}
	if !strings.Contains(w.body(), `"closed":true`) {
		t.Errorf("the revoked stream did not say the page closed:\n%s", w.body())
	}
}

func TestExposureMembers_OwnerSharesWithAGroupOverHTTP(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	w := f.call(alice, http.MethodPut, "/", `{"members":[{"kind":"group","id":"proj","role":"participant"},{"kind":"group","id":"nope","role":"viewer"}]}`, f.srv.handleExposureMembersPut, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"proj","role":"participant","status":"added"`) ||
		!strings.Contains(w.Body.String(), `"error":"member_not_found"`) {
		t.Fatalf("owner shares with a group: %d %s", w.Code, w.Body)
	}
	erin := &auth.Principal{TenantID: "acme", Subject: "erin", Scopes: []string{"runs:read"}}
	if w := f.postAs(erin, sharedBase+fluidEventPath, "application/json", `{"node":"yes","name":"choose","value":true}`); w.Code != http.StatusAccepted {
		t.Fatalf("erin, a participant through proj: %d %s", w.Code, w.Body)
	}
}

func TestSurfaceShare_MemberCannotShareOrChangeRole(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	for _, p := range []*auth.Principal{bob, carol, opAcme, dave} {
		w := f.call(p, http.MethodPut, "/", `{"members":[{"kind":"user","id":"carol","role":"participant"}]}`, f.srv.handleExposureMembersPut, nil)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s adds a member: %d %s; want 404", p.Subject, w.Code, w.Body)
		}
	}
	// A member removes no one but themselves.
	if w := f.call(carol, http.MethodDelete, "/", `{"members":[{"kind":"user","id":"bob"}]}`, f.srv.handleExposureMembersDelete, nil); w.Code != http.StatusNotFound {
		t.Fatalf("carol removes bob: %d", w.Code)
	}
	if role, _ := roleAt(t, f, "carol"); role != store.WorkspaceRoleViewer {
		t.Fatalf("carol's role became %q", role)
	}
	if w := f.call(carol, http.MethodDelete, "/", ``, f.srv.handleExposureMembersDelete, nil); w.Code != http.StatusOK {
		t.Fatalf("carol leaves: %d %s", w.Code, w.Body)
	}
	if _, err := roleAt(t, f, "carol"); err == nil {
		t.Fatal("carol still opens the page after leaving")
	}
	// A tenant operator lists and removes, and adds nothing (above).
	if w := f.call(opAcme, http.MethodGet, "/", ``, f.srv.handleExposureMembers, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"bob"`) {
		t.Fatalf("operator lists: %d %s", w.Code, w.Body)
	}
	if w := f.call(opAcme, http.MethodDelete, "/", `{"all":true}`, f.srv.handleExposureMembersDelete, nil); w.Code != http.StatusOK {
		t.Fatalf("operator removes: %d %s", w.Code, w.Body)
	}
	if _, err := roleAt(t, f, "bob"); err == nil {
		t.Fatal("bob still opens the page after the operator removed everyone")
	}
}

func roleAt(t *testing.T, f *sharedFixture, subject string) (string, error) {
	t.Helper()
	e, _, err := f.m.OpenExposureAs(context.Background(), "acme", subject, sharedID)
	return e.MemberRole, err
}

func TestSharedExposureList_RoleOwnerAgentAndETag(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	list := func(p *auth.Principal, hdr map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/v1/workspaces/exposures?shared=true", nil)
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		r = r.WithContext(auth.WithPrincipal(r.Context(), *p))
		w := httptest.NewRecorder()
		f.srv.handleExposureList(w, r)
		return w
	}
	w := list(carol, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"role":"viewer","owner":"alice","agent":"planner"`) {
		t.Fatalf("carol's shared list: %d %s", w.Code, w.Body)
	}
	tag := w.Header().Get("ETag")
	if tag == "" {
		t.Fatal("no ETag")
	}
	if w := list(carol, map[string]string{"If-None-Match": tag}); w.Code != http.StatusNotModified {
		t.Fatalf("unchanged list: %d", w.Code)
	}
	if _, err := f.m.UnshareSurface(context.Background(), "acme", sharedID, lifecycle.MemberGrantor{Kind: "person", ID: "alice"},
		[]store.WorkspaceExposureMemberKey{{Kind: "user", MemberID: "carol"}}); err != nil {
		t.Fatal(err)
	}
	if w := list(carol, map[string]string{"If-None-Match": tag}); w.Code != http.StatusOK || strings.Contains(w.Body.String(), sharedID) {
		t.Fatalf("after the revoke: %d %s", w.Code, w.Body)
	}
	if w := list(dave, nil); !strings.Contains(w.Body.String(), `"exposures":[]`) {
		t.Fatalf("dave's shared list: %s", w.Body)
	}
}

// A member reads neither the owner's run id nor the workspace's name (L1
// of the review of #3561): not in the page's state, not in the listing of
// the surfaces shared with them. The owner still reads both.
func TestExposureState_MemberGetsNoRunIdOrWorkspace(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	read := func(p *auth.Principal, path string, h func(http.ResponseWriter, *http.Request)) map[string]any {
		t.Helper()
		w := f.call(p, http.MethodGet, path, "", h, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s reads %s: %d %s", p.Subject, path, w.Code, w.Body)
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	owner := read(alice, "/", f.srv.handleExposureState)
	if owner["run_id"] == "" || owner["workspace"] != "web2" {
		t.Fatalf("the owner's state = %v; want the run id and the workspace", owner)
	}
	member := read(carol, "/", f.srv.handleExposureState)
	if member["run_id"] != "" || member["workspace"] != "" {
		t.Errorf("a member's state carries run_id %v, workspace %v; want both blank", member["run_id"], member["workspace"])
	}
	list := read(carol, "/v1/workspaces/exposures?shared=true", f.srv.handleExposureList)
	rows, _ := list["exposures"].([]any)
	if len(rows) != 1 {
		t.Fatalf("carol's shared list = %v", list)
	}
	if row := rows[0].(map[string]any); row["run_id"] != "" || row["workspace"] != "" {
		t.Errorf("a member's listing carries run_id %v, workspace %v; want both blank", row["run_id"], row["workspace"])
	}
}

// A member's open stream reads the member list only on its recheck tick
// (L2 of the review of #3561): its 500 ms poll reads the page's row
// alone, never asking as the member.
func TestFluidStream_MemberPollDoesNotReadTheMemberList(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
		f.recheck = time.Hour
		f.rebuild()
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		defer func() { cancel(); wg.Wait() }()
		if n := openMemberStreams(t, ctx, f, carol, 1, &wg); n != 1 {
			t.Fatal("carol's stream did not open")
		}
		f.mu.Lock()
		f.stateAs = nil
		f.mu.Unlock()
		time.Sleep(3 * fluidStreamPoll)
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.stateAs) == 0 {
			t.Fatal("the stream did not poll")
		}
		for _, as := range f.stateAs {
			if as == "carol" {
				t.Fatalf("the stream's poll asked as the member (%v); want the row read as its owner's", f.stateAs)
			}
		}
	})
}

// A member's page still open when they are erased writes no presence back:
// the erasure removes their rows and their entry, the stream ends at its
// recheck, and its end removes its own page row and records no last_seen
// (the review of #3591).
func TestFluidStream_ErasedMembersEndingWritesNoPresence(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
		f.recheck = time.Hour
		f.rebuild()
		bound := memberStreamRecheck + 2*time.Second
		if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "1" {
			bound = 3 * time.Minute
		}
		ctx, cancel := context.WithTimeout(context.Background(), bound+5*time.Second)
		defer cancel()
		r := httptest.NewRequest(http.MethodGet, sharedBase+fluidStreamPath, nil).WithContext(auth.WithPrincipal(ctx, *carol))
		r.Host = "board.example"
		r.Header.Set("Authorization", "Bearer lc_test")
		w := &syncRecorder{ResponseRecorder: httptest.NewRecorder()}
		done := make(chan struct{})
		go func() { defer close(done); f.mux.ServeHTTP(w, r) }()
		w.waitFor(t, `"rev":3`)
		bg := context.Background()
		// The stream records it after sending its first frame.
		waitUntil(t, "carol's open page to record her page row", func() bool {
			n, err := f.st.WorkspaceExposurePresenceCountSubject(bg, "acme", "carol")
			return err == nil && n > 0
		})
		// The erasure's two steps on this surface: her rows, then her entry.
		if _, err := f.st.WorkspaceExposurePresenceDeleteSubject(bg, "acme", "carol"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.WorkspaceExposureMemberDelete(bg, "acme", sharedID, []store.WorkspaceExposureMemberKey{{Kind: "user", MemberID: "carol"}}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(bound):
			t.Fatalf("the erased member's stream stayed open past %s", bound)
		}
		if n, err := f.st.WorkspaceExposurePresenceCountSubject(bg, "acme", "carol"); err != nil || n != 0 {
			t.Fatalf("after the erased member's stream ended: %d presence rows, %v; want none", n, err)
		}
	})
}

// A member erased while their page is open who closes the tab before the
// stream's next recheck writes no presence back: the stream ends normally,
// its deferred leave runs, and the store's write finds no entry of theirs
// left (the follow-up to #3591).
func TestFluidStream_ErasedMemberClosingTheirTabWritesNoPresence(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	f.recheck = time.Hour
	f.rebuild()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequest(http.MethodGet, sharedBase+fluidStreamPath, nil).WithContext(auth.WithPrincipal(ctx, *carol))
	r.Host = "board.example"
	r.Header.Set("Authorization", "Bearer lc_test")
	w := &syncRecorder{ResponseRecorder: httptest.NewRecorder()}
	done := make(chan struct{})
	go func() { defer close(done); f.mux.ServeHTTP(w, r) }()
	w.waitFor(t, `"rev":3`)
	bg := context.Background()
	// The stream records it after sending its first frame.
	waitUntil(t, "carol's open page to record her page row", func() bool {
		n, err := f.st.WorkspaceExposurePresenceCountSubject(bg, "acme", "carol")
		return err == nil && n > 0
	})
	// The erasure's two steps on this surface: her entry, then her rows.
	if _, err := f.st.WorkspaceExposureMemberDelete(bg, "acme", sharedID, []store.WorkspaceExposureMemberKey{{Kind: "user", MemberID: "carol"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.WorkspaceExposurePresenceDeleteSubject(bg, "acme", "carol"); err != nil {
		t.Fatal(err)
	}
	// She closes the tab well inside the 5 s recheck: the stream ends on its
	// context, not on a refusal.
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the closed page's stream did not end")
	}
	if n, err := f.st.WorkspaceExposurePresenceCountSubject(bg, "acme", "carol"); err != nil || n != 0 {
		t.Fatalf("after the erased member closed her page: %d presence rows, %v; want none", n, err)
	}
}
