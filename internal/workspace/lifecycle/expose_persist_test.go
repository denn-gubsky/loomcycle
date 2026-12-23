package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RFC IH P4a: a surface that outlives its run.

const (
	persistAgent = "planner"
	persistTree  = `{"rev":1,"root":{"id":"root","type":"stack","children":[{"id":"pic","type":"image","file":"pics/a.png","alt":"a"},{"id":"big","type":"image","file":"pics/big.png","alt":"b"},{"id":"player","type":"audio","label":"Ding","src":{"file":"ding.mp3"}},{"id":"ding","type":"sound","src":{"file":"ding.mp3"}},{"id":"ball","type":"lottie","src":{"file":"ball.json"}}]}}`
)

// persistFixture is alice's run with a surface on her durable workspace
// board, its pictures in the workspace, made persistent by agent planner,
// with sharing on (bob and carol are the tenant's users) and persistence
// on.
type persistFixture struct {
	*fixture
	o     Owner
	r     store.WorkspaceRow
	e     store.WorkspaceExposure
	dir   *fakeDirectory
	audit *memAudit
	told  []SurfaceClosed
}

func newPersistFixture(t *testing.T) *persistFixture {
	t.Helper()
	return newPersistFixtureWith(t, false, true)
}

// newPersistFixtureWith is newPersistFixture where alice has a user row
// from before the page opened (userRow), and the surface is made
// persistent only with persist.
func newPersistFixtureWith(t *testing.T, userRow, persist bool) *persistFixture {
	t.Helper()
	ctx := context.Background()
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	f.m.SetDurable(DurableLimits{Enabled: true, MaxPerUser: 8})
	f.m.SetExpose(ExposeLimits{Enabled: true, MaxPerWorkspace: 2, IdleTimeout: 15 * time.Minute, MaxLease: time.Hour})
	f.m.SetSurfacePersist(PersistLimits{Enabled: true, MaxPerUser: 4})
	p := &persistFixture{fixture: f, dir: newFakeDirectory(), audit: &memAudit{}}
	f.m.SetAudit(p.audit)
	f.m.SetSurfaceNotifier(func(_ context.Context, _ string, c SurfaceClosed) { p.told = append(p.told, c) })
	for _, u := range []string{"bob", "carol"} {
		p.dir.setUser("acme", u, MemberFacts{View: true, Act: true})
	}
	f.m.SetSurfaceSharing(SharingLimits{Enabled: true, MaxMembers: 8, MaxMemberTTL: 7 * 24 * time.Hour}, p.dir)
	if userRow {
		if err := f.st.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant", Status: "active", CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	p.o = f.run(t, "alice")
	p.r = p.openBoard(t, p.o)
	f.put(t, p.o, "board", "pics/a.png", "\x89PNG small")
	f.put(t, p.o, "board", "pics/big.png", strings.Repeat("x", 4096))
	f.put(t, p.o, "board", "ding.mp3", "sound")
	f.put(t, p.o, "board", "ball.json", "ball")
	e, err := f.m.Expose(ctx, p.o, "board", 8790, "Board", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	tree := persistTree
	if ok, err := f.st.WorkspaceExposureSetTree(ctx, "acme", e.ID, nil, &tree); err != nil || !ok {
		t.Fatalf("set tree = %v, %v", ok, err)
	}
	e.FluidTree = &tree
	r, err := f.m.SetChannels(ctx, p.r, surfaceDecl(t))
	if err != nil {
		t.Fatalf("declare: %v", err)
	}
	p.r = r
	if !persist {
		p.e, _ = f.st.WorkspaceExposureGet(ctx, "acme", e.ID)
		return p
	}
	if p.e, err = f.m.PersistSurface(ctx, p.o, p.r, e, persistAgent, "", false); err != nil {
		t.Fatalf("persist: %v", err)
	}
	return p
}

func surfaceDecl(t *testing.T) store.WorkspaceChannels {
	t.Helper()
	raw, _ := json.Marshal(workspacelink.SurfaceChannels())
	d, err := workspacelink.ParseDeclaration(raw, 8)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (p *persistFixture) openBoard(t *testing.T, o Owner) store.WorkspaceRow {
	t.Helper()
	r, err := p.m.Open(context.Background(), o, OpenRequest{Name: "board", Toolchains: []string{"python", "node"}, Lifetime: store.WorkspaceLifetimeDurable})
	if err != nil {
		t.Fatalf("open board: %v", err)
	}
	return r
}

// endRun ends the run that holds the board, as its end's release does.
func (p *persistFixture) endRun(t *testing.T, o Owner) {
	t.Helper()
	p.finish(t, o.RunID, store.RunCompleted)
	if err := p.m.ReleaseRun(context.Background(), o.RunID); err != nil {
		t.Fatalf("release run: %v", err)
	}
}

func (p *persistFixture) row(t *testing.T) store.WorkspaceExposure {
	t.Helper()
	e, err := p.st.WorkspaceExposureGet(context.Background(), "acme", p.e.ID)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestSurfacePersist_RefusedOnEphemeralWorkspace(t *testing.T) {
	f, o, shared, _, _ := sharedFixture(t)
	r, err := f.m.Get(context.Background(), o, "web")
	if err != nil {
		t.Fatal(err)
	}
	e, err := f.st.WorkspaceExposureGet(context.Background(), "acme", shared.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.m.SetSurfacePersist(PersistLimits{Enabled: true})
	if _, err := f.m.PersistSurface(context.Background(), o, r, e, persistAgent, "", false); !errors.Is(err, ErrPersistNotDurable) {
		t.Fatalf("persist on an ephemeral workspace = %v; want ErrPersistNotDurable", err)
	}
}

func TestSurfacePersist_RefusedWithoutTheSwitch(t *testing.T) {
	p := newPersistFixture(t)
	if _, err := p.m.PersistSurface(context.Background(), p.o, p.r, p.e, persistAgent, "", true); err != nil {
		t.Fatalf("taking it back: %v", err)
	}
	p.m.SetSurfacePersist(PersistLimits{})
	if _, err := p.m.PersistSurface(context.Background(), p.o, p.r, p.row(t), persistAgent, "", false); !errors.Is(err, ErrPersistOff) {
		t.Fatalf("persist with the switch off = %v; want ErrPersistOff", err)
	}
}

func TestSurfacePersist_RefusedOverMCPServer(t *testing.T) {
	p := newPersistFixture(t)
	mcp := p.o
	mcp.Kind = store.WorkspaceOwnerPrincipal
	if _, err := p.m.PersistSurface(context.Background(), mcp, p.r, p.e, persistAgent, "", false); !errors.Is(err, ErrDurableOverMCP) {
		t.Fatalf("persist over the MCP server = %v; want ErrDurableOverMCP", err)
	}
}

func TestSurfacePersist_PerUserBoundRefuses(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	p.m.SetSurfacePersist(PersistLimits{Enabled: true, MaxPerUser: 1})
	r2, err := p.m.Open(ctx, p.o, OpenRequest{Name: "notes", Toolchains: []string{"python", "node"}, Lifetime: store.WorkspaceLifetimeDurable})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := p.m.Expose(ctx, p.o, "notes", 8790, "Notes", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	tree := `{"rev":1,"root":{"id":"root","type":"column"}}`
	if ok, err := p.st.WorkspaceExposureSetTree(ctx, "acme", e2.ID, nil, &tree); err != nil || !ok {
		t.Fatal(ok, err)
	}
	e2.FluidTree = &tree
	if _, err := p.m.PersistSurface(ctx, p.o, r2, e2, persistAgent, "", false); !errors.Is(err, ErrPersistLimit) {
		t.Fatalf("a second persistent surface past max_per_user 1 = %v; want ErrPersistLimit", err)
	}
}

// on_event is queue or start (RFC IH P4b); anything else is refused.
func TestSurfacePersist_RefusesAnUnknownOnEvent(t *testing.T) {
	p := newPersistFixture(t)
	if _, err := p.m.PersistSurface(context.Background(), p.o, p.r, p.e, persistAgent, "wake", false); !errors.Is(err, ErrPersistArgument) {
		t.Fatalf("on_event wake = %v; want ErrPersistArgument", err)
	}
	if e, err := p.m.PersistSurface(context.Background(), p.o, p.r, p.e, persistAgent, store.SurfaceOnEventStart, false); err != nil {
		t.Fatalf("on_event start = %v", err)
	} else if rec, _ := store.ParsePersist(e.Persist); rec.OnEvent != store.SurfaceOnEventStart {
		t.Fatalf("on_event = %q; want start", rec.OnEvent)
	}
}

// The run's end parks the surface instead of closing it: the page is still
// served to its owner and its members, as last drawn, with no run behind
// it, the run is told surface_parked, and the park is audited.
func TestSurfacePersist_RunEndParksAndKeepsPageAndMembers(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	share(t, p.fixture, p.o, p.e.ID, MemberEntry{Kind: store.WorkspaceMemberUser, ID: "bob", Role: store.WorkspaceRoleParticipant})
	p.endRun(t, p.o)
	e := p.row(t)
	if !e.Live() || !e.Parked() || e.RunID != "" || e.ParkedAt == nil {
		t.Fatalf("after the run's end = %+v; want live and parked, no run", e)
	}
	if _, _, err := p.m.OpenExposure(ctx, "acme", "alice", e.ID); err != nil {
		t.Fatalf("the owner's page after the park: %v", err)
	}
	if role, err := roleOf(t, p.fixture, "acme", "bob", e.ID); err != nil || role != store.WorkspaceRoleParticipant {
		t.Fatalf("bob after the park = %q, %v; want participant", role, err)
	}
	if !slices.ContainsFunc(p.told, func(c SurfaceClosed) bool { return c.ExposureID == e.ID && c.Reason == SurfaceParkedNotice }) {
		t.Errorf("the run was told %+v; want parked", p.told)
	}
	if slices.ContainsFunc(p.told, func(c SurfaceClosed) bool { return c.Reason != SurfaceParkedNotice }) {
		t.Errorf("the run was told a close: %+v", p.told)
	}
	if !slices.Contains(p.audit.actions(), "surface_parked user:alice") {
		t.Errorf("audit = %v; want surface_parked", p.audit.actions())
	}
}

// The park keeps the surface's own channels and every member's state, and
// drops the rest of the workspace's, as any park does.
func TestSurfacePersist_ParkKeepsOnlySurfaceChannels(t *testing.T) {
	p := newPersistFixture(t)
	kept := []string{wsspec.StoredName(p.r.ID, "events"), wsspec.StoredName(p.r.ID, "input"), wsspec.StoredName(p.r.ID, "state"),
		wsspec.StoredName(p.r.ID, wsspec.MemberStateChannel(p.e.ID, "bob"))}
	dropped := []string{wsspec.StoredName(p.r.ID, "done"), wsspec.StoredName(p.r.ID, wsspec.RuntimeChannel)}
	for _, c := range append(slices.Clone(kept), dropped...) {
		seedWS(t, p.st, "acme", c)
	}
	p.endRun(t, p.o)
	for _, c := range kept {
		if !heldWS(t, p.st, "acme", c) {
			t.Errorf("%s went with the park", c)
		}
	}
	for _, c := range dropped {
		if heldWS(t, p.st, "acme", c) {
			t.Errorf("%s survived the park", c)
		}
	}
}

// A surface never made persistent closes at its run's end, as before.
func TestSurfacePersist_NotPersistentClosesAtRunEndAsToday(t *testing.T) {
	p := newPersistFixture(t)
	if _, err := p.m.PersistSurface(context.Background(), p.o, p.r, p.e, persistAgent, "", true); err != nil {
		t.Fatal(err)
	}
	p.endRun(t, p.o)
	if e := p.row(t); e.Live() || e.ClosedReason != SurfaceReleased {
		t.Fatalf("after the run's end = %+v; want closed released", e)
	}
}

// A parked surface's pictures are the copies its park made: served with the
// worker gone and the workspace lost, never read from the workspace.
func TestSurfaceParked_ServedWithoutWorkerFromCopiedAssets(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	p.endRun(t, p.o)
	if ok, err := p.st.WorkspaceSetState(ctx, "acme", p.r.ID, store.WorkspaceReady, store.WorkspaceLost); err != nil || !ok {
		t.Fatalf("mark lost = %v, %v", ok, err)
	}
	e, _, err := p.m.OpenExposure(ctx, "acme", "alice", p.e.ID)
	if err != nil {
		t.Fatalf("a parked page on a lost workspace: %v", err)
	}
	a, err := p.m.SurfaceAsset(ctx, e, "pics/a.png")
	if err != nil || string(a.Bytes) != "\x89PNG small" || a.MediaType != "image/png" {
		t.Fatalf("asset = %+v, %v; want the copy", a, err)
	}
	if a, err := p.m.SurfaceAsset(ctx, e, "ding.mp3"); err != nil || string(a.Bytes) != "sound" {
		t.Errorf("the sound = %+v, %v; want the copy", a, err)
	}
	if a, err := p.m.SurfaceAsset(ctx, e, "ball.json"); err != nil || string(a.Bytes) != "ball" || a.MediaType != "application/json" {
		t.Errorf("the animation = %+v, %v; want the copy", a, err)
	}
}

// What the bound cannot take draws missing; the rest is copied.
func TestSurfaceParked_AssetOverBoundDrawsMissing(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	p.m.SetSurfacePersist(PersistLimits{Enabled: true, MaxPerUser: 4, MaxAssetBytes: 100})
	p.endRun(t, p.o)
	e := p.row(t)
	if _, err := p.m.SurfaceAsset(ctx, e, "pics/a.png"); err != nil {
		t.Errorf("the small picture: %v", err)
	}
	if _, err := p.m.SurfaceAsset(ctx, e, "pics/big.png"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the picture over the bound = %v; want not found", err)
	}
}

// A run of the same user and agent adopts the parked surface: it is the
// run's again, and the run reads its events from where the last run
// stopped, so it receives what was queued while parked and nothing before.
func TestSurfaceAdopt_SameUserSameAgentAdopts(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	events := wsspec.StoredName(p.r.ID, "events")
	publish(t, p.st, events, `{"seen":"before"}`)
	read, err := p.st.ChannelTailCursor(ctx, "acme", events, store.MemoryScopeTenant, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.st.ChannelAckAs(ctx, surfaceCursorKey(p.r, "events", p.o.RunID), read); err != nil {
		t.Fatal(err)
	}
	p.endRun(t, p.o)
	publish(t, p.st, events, `{"tick":"while parked"}`)
	if n, err := p.m.QueuedEvents(ctx, p.row(t)); err != nil || n != 1 {
		t.Fatalf("queued = %d, %v; want 1", n, err)
	}
	o2 := p.run(t, "alice")
	r2 := p.openBoard(t, o2)
	a, err := p.m.AdoptSurface(ctx, o2, r2, persistAgent)
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	e := a.Exposure
	if e.Parked() || e.RunID != o2.RunID || e.ParkedAt != nil {
		t.Fatalf("adopted = %+v", e)
	}
	// As the run's listener reads: from its own committed cursor.
	key := surfaceCursorKey(r2, "events", o2.RunID)
	from, err := p.st.ChannelCommittedCursorAs(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	msgs, _, err := p.st.ChannelReadAs(ctx, key, from, 10)
	if err != nil || len(msgs) != 1 || !strings.Contains(string(msgs[0].Payload), "while parked") {
		t.Fatalf("the adopter reads %d messages, %v; want only the one queued while parked", len(msgs), err)
	}
	if !slices.Contains(p.audit.actions(), "surface_adopted user:alice") {
		t.Errorf("audit = %v; want surface_adopted", p.audit.actions())
	}
}

func publish(t *testing.T, st store.Store, channel, payload string) {
	t.Helper()
	if _, _, err := st.ChannelPublish(context.Background(), store.ChannelMessage{TenantID: "acme", Channel: channel, Scope: store.MemoryScopeTenant,
		Payload: json.RawMessage(payload)}, 0); err != nil {
		t.Fatal(err)
	}
}

// A run of another agent of the same user opens the workspace, whose files
// are the user's, but cannot adopt: the surface stays parked and served,
// it may not declare the surface's channels, nor close or unexpose it.
func TestSurfaceAdopt_OtherAgentOfUserRefused(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	p.endRun(t, p.o)
	o2 := p.run(t, "alice")
	r2 := p.openBoard(t, o2)
	if _, err := p.m.AdoptSurface(ctx, o2, r2, "helper"); !errors.Is(err, ErrAdoptAgent) {
		t.Fatalf("adopt by another agent = %v; want ErrAdoptAgent", err)
	}
	if _, err := p.m.SetChannels(ctx, r2, surfaceDecl(t)); !errors.Is(err, ErrSurfaceChannelsParked) {
		t.Fatalf("declaring the surface's channels = %v; want ErrSurfaceChannelsParked", err)
	}
	if found, err := p.m.Unexpose(ctx, o2, "board", 8790); err != nil || found {
		t.Fatalf("unexpose of the parked surface = %v, %v; want nothing closed", found, err)
	}
	if err := p.m.CloseOwnSurface(ctx, o2, "board", p.e.ID); !errors.Is(err, ErrSurfaceParked) {
		t.Fatalf("op=close of the parked surface = %v; want ErrSurfaceParked", err)
	}
	// Its run ends too: the surface stays parked, not closed.
	p.endRun(t, o2)
	if e := p.row(t); !e.Live() || !e.Parked() {
		t.Fatalf("after another agent's run = %+v; want still parked", e)
	}
	if _, _, err := p.m.OpenExposure(ctx, "acme", "alice", p.e.ID); err != nil {
		t.Fatalf("the page after another agent's run: %v", err)
	}
}

// Another user never reaches the parked surface: not by an open, not by an
// adoption with a run of their own.
func TestSurfaceAdopt_OtherUserNeverReaches(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	p.endRun(t, p.o)
	bob := p.run(t, "bob")
	rb := p.openBoard(t, bob)
	if rb.ID == p.r.ID {
		t.Fatal("bob opened alice's durable workspace")
	}
	if _, err := p.m.AdoptSurface(ctx, bob, rb, persistAgent); !errors.Is(err, ErrNoParkedSurface) {
		t.Fatalf("bob's adoption = %v; want ErrNoParkedSurface", err)
	}
	if _, err := p.m.AdoptSurface(ctx, bob, p.r, persistAgent); !errors.Is(err, ErrNoParkedSurface) {
		t.Fatalf("bob's adoption of alice's row = %v; want ErrNoParkedSurface", err)
	}
	if _, _, err := p.m.OpenExposure(ctx, "acme", "bob", p.e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("bob opening alice's parked page = %v; want not found", err)
	}
}

func TestSurfaceParked_OtherTenantSameNotFound(t *testing.T) {
	p := newPersistFixture(t)
	p.endRun(t, p.o)
	for _, c := range []struct{ tenant, user string }{{"other", "alice"}, {"other", "bob"}} {
		if _, _, err := p.m.OpenExposureAs(context.Background(), c.tenant, c.user, p.e.ID); !errors.Is(err, ErrExposureNotFound) {
			t.Errorf("%s/%s = %v; want not found", c.tenant, c.user, err)
		}
		if err := p.m.CloseExposureAs(context.Background(), c.tenant, c.user, p.e.ID, true); !errors.Is(err, ErrExposureNotFound) {
			t.Errorf("%s/%s operator close = %v; want not found", c.tenant, c.user, err)
		}
	}
}

// The park stops the feeds (no run stands behind them) and marks their
// values stale; the feed lease ends with it.
func TestSurfaceFeeds_StoppedAtPark(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	feeds := `{"rev":1,"feeds":{"temp":{"channel":"weather","pick":"/t","into":"/t","source":{"channel":"weather","scope":"tenant"}}}}`
	if ok, err := p.st.WorkspaceExposureSetFeeds(ctx, "acme", p.e.ID, nil, &feeds); err != nil || !ok {
		t.Fatalf("set feeds = %v, %v", ok, err)
	}
	p.endRun(t, p.o)
	fed, err := p.st.WorkspaceExposureListFed(ctx)
	if err != nil || len(fed) != 0 {
		t.Fatalf("fed after the park = %d rows, %v; want none", len(fed), err)
	}
	e := p.row(t)
	d, err := fluid.ParseData([]byte(*e.FluidData))
	if err != nil {
		t.Fatal(err)
	}
	st, _ := d.Values[fluid.FeedsKey].(map[string]any)["temp"].(map[string]any)
	if s, _ := st["stale_since"].(string); s == "" {
		t.Fatalf("the feed's status after the park = %v; want stale_since", st)
	}
}

// The owner closes a parked surface over HTTP; a tenant operator may too; a
// member, another user or another tenant gets the unknown id. The close
// drops the surface's kept channels and copies.
func TestSurfaceClose_OwnerHTTPCloseParked(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	share(t, p.fixture, p.o, p.e.ID, MemberEntry{Kind: store.WorkspaceMemberUser, ID: "bob", Role: store.WorkspaceRoleParticipant})
	events := wsspec.StoredName(p.r.ID, "events")
	seedWS(t, p.st, "acme", events)
	p.endRun(t, p.o)
	if err := p.m.CloseExposureAs(ctx, "acme", "bob", p.e.ID, false); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("a member's close = %v; want not found", err)
	}
	if err := p.m.CloseExposureAs(ctx, "acme", "alice", p.e.ID, false); err != nil {
		t.Fatalf("the owner's close: %v", err)
	}
	e := p.row(t)
	if e.Live() || e.ClosedReason != SurfaceClosedReason {
		t.Fatalf("after the close = %+v; want closed", e)
	}
	if heldWS(t, p.st, "acme", events) {
		t.Error("the closed surface's queued events stayed")
	}
	if _, err := p.st.WorkspaceExposureAssetGet(ctx, "acme", p.e.ID, "pics/a.png"); err == nil {
		t.Error("the closed surface's copies stayed")
	}
	if !slices.Contains(p.audit.actions(), "surface_closed user:alice") {
		t.Errorf("audit = %v; want surface_closed", p.audit.actions())
	}
}

func TestSurfaceClose_OperatorClosesParked(t *testing.T) {
	p := newPersistFixture(t)
	p.endRun(t, p.o)
	if err := p.m.CloseExposureAs(context.Background(), "acme", "ops", p.e.ID, true); err != nil {
		t.Fatalf("a tenant operator's close: %v", err)
	}
	if e := p.row(t); e.Live() || e.ClosedReason != SurfaceClosedReason {
		t.Fatalf("after the operator's close = %+v", e)
	}
}

// A close over DELETE /v1/workspaces/exposures/{id} names who closed it:
// the operator's close is attributed to the operator, and a page that is
// not persistent is audited too.
func TestSurfaceClose_HTTPCloseAuditsItsActor(t *testing.T) {
	closedBy := func(a *memAudit, id string) (string, bool) {
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, e := range a.ev {
			if e.Action == "surface_closed" && e.TargetName == "exposure:"+id {
				return e.ActorSubject + "|" + e.WorkspaceOp, true
			}
		}
		return "", false
	}
	p := newPersistFixture(t)
	p.endRun(t, p.o)
	if err := p.m.CloseExposureAs(context.Background(), "acme", "ops", p.e.ID, true); err != nil {
		t.Fatal(err)
	}
	if got, ok := closedBy(p.audit, p.e.ID); !ok || got != "ops|operator ops" {
		t.Errorf("the operator's close audited as %q (%v); want actor ops, by operator ops", got, ok)
	}
	q := newPersistFixtureWith(t, false, false)
	if err := q.m.CloseExposureAs(context.Background(), "acme", "alice", q.e.ID, false); err != nil {
		t.Fatal(err)
	}
	if got, ok := closedBy(q.audit, q.e.ID); !ok || got != "alice|person alice" {
		t.Errorf("the owner's close of a page that is not persistent audited as %q (%v); want actor alice", got, ok)
	}
}

// Nobody used it for idle_close_s: the sweep closes it, expired.
func TestSurfaceClose_IdleExpiry(t *testing.T) {
	p := newPersistFixture(t)
	p.m.SetSurfacePersist(PersistLimits{Enabled: true, MaxPerUser: 4, IdleClose: time.Hour})
	p.endRun(t, p.o)
	p.m.now = func() time.Time { return time.Now().Add(30 * time.Minute) }
	if _, err := p.m.SweepExposures(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e := p.row(t); !e.Live() {
		t.Fatalf("closed before its idle bound: %+v", e)
	}
	p.m.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	if _, err := p.m.SweepExposures(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e := p.row(t); e.Live() || e.ClosedReason != SurfaceExpired {
		t.Fatalf("after the idle bound = %+v; want closed expired", e)
	}
}

func TestSurfaceClose_DiscardClosesSurface(t *testing.T) {
	p := newPersistFixture(t)
	p.endRun(t, p.o)
	o2 := p.run(t, "alice")
	if err := p.m.DiscardParked(context.Background(), o2, "board", "", nil, nil); err != nil {
		t.Fatalf("discard: %v", err)
	}
	if e := p.row(t); e.Live() || e.ClosedReason != SurfaceDiscarded {
		t.Fatalf("after the discard = %+v; want closed discarded", e)
	}
}

func TestSurfaceClose_ErasureRemovesSurfaceAndAssets(t *testing.T) {
	p := newPersistFixture(t)
	p.endRun(t, p.o)
	if _, err := p.m.EraseDurable(context.Background(), "acme", "alice"); err != nil {
		t.Fatalf("erase: %v", err)
	}
	if e := p.row(t); e.Live() || e.ClosedReason != SurfaceErased {
		t.Fatalf("after the erasure = %+v; want closed erased", e)
	}
	if _, err := p.st.WorkspaceExposureAssetGet(context.Background(), "acme", p.e.ID, "pics/a.png"); err == nil {
		t.Error("the erased surface's copies stayed")
	}
}

// An owner who can no longer sign in leaves no page reachable: the next
// admission, or the sweep, closes it owner_gone.
func TestSurfaceClose_OwnerDisabledClosesOwnerGone(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	share(t, p.fixture, p.o, p.e.ID, MemberEntry{Kind: store.WorkspaceMemberUser, ID: "bob", Role: store.WorkspaceRoleViewer})
	p.endRun(t, p.o)
	if err := p.st.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant", Status: "disabled", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.m.OpenExposureAs(ctx, "acme", "bob", p.e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("a member's admission with the owner disabled = %v; want not found", err)
	}
	if e := p.row(t); e.Live() || e.ClosedReason != SurfaceOwnerGone {
		t.Fatalf("after the admission = %+v; want closed owner_gone", e)
	}
}

// An owner with no user row (a deployment that keeps none) is not gone.
func TestSurfaceParked_OwnerWithoutUserRowIsServed(t *testing.T) {
	p := newPersistFixture(t)
	p.endRun(t, p.o)
	if _, err := p.m.SweepExposures(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.m.OpenExposure(context.Background(), "acme", "alice", p.e.ID); err != nil {
		t.Fatalf("the page of an owner with no user row: %v", err)
	}
}

// The operator turns persistence off: the next sweep closes every parked
// surface, persist_off, and none is served meanwhile.
func TestSurfaceClose_OperatorSwitchOffClosesParked(t *testing.T) {
	p := newPersistFixture(t)
	p.endRun(t, p.o)
	p.m.SetSurfacePersist(PersistLimits{})
	if _, _, err := p.m.OpenExposure(context.Background(), "acme", "alice", p.e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("a parked page with the switch off = %v; want not found", err)
	}
	if _, err := p.m.SweepExposures(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e := p.row(t); e.Live() || e.ClosedReason != SurfacePersistOff {
		t.Fatalf("after the sweep = %+v; want closed persist_off", e)
	}
}

// The owner takes persistence back while parked: there is no run to close
// with, so it closes now, released; on_event changes keep it parked.
func TestSurfacePersist_OwnerPatchWhileParked(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	p.endRun(t, p.o)
	q := store.SurfaceOnEventQueue
	if _, err := p.m.UpdatePersistAs(ctx, "acme", "bob", p.e.ID, &q, false, nil); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("another user's patch = %v; want not found", err)
	}
	if e, err := p.m.UpdatePersistAs(ctx, "acme", "alice", p.e.ID, &q, false, nil); err != nil || !e.Parked() {
		t.Fatalf("on_event queue = %+v, %v", e, err)
	}
	if _, err := p.m.UpdatePersistAs(ctx, "acme", "alice", p.e.ID, nil, true, nil); err != nil {
		t.Fatalf("persist false: %v", err)
	}
	if e := p.row(t); e.Live() || e.ClosedReason != SurfaceReleased {
		t.Fatalf("after persist false while parked = %+v; want closed released", e)
	}
}

// A park copies the clips the tree plays after its pictures, so a video
// never takes a picture's room (RFC IR §4.11).
func TestSurfaceParked_CopiesClipsAfterPictures(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	p.put(t, p.o, "board", "a.mp4", strings.Repeat("v", 60))
	p.put(t, p.o, "board", "b.mp3", strings.Repeat("s", 60))
	from, to := persistTree, `{"rev":2,"root":{"id":"root","type":"stack","children":[
	  {"id":"v","type":"video","src":{"file":"a.mp4"}},{"id":"s","type":"audio","src":{"file":"b.mp3"}},
	  {"id":"pic","type":"image","file":"pics/a.png","alt":"a"}]}}`
	if ok, err := p.st.WorkspaceExposureSetTree(ctx, "acme", p.e.ID, &from, &to); err != nil || !ok {
		t.Fatal(ok, err)
	}
	p.m.SetSurfacePersist(PersistLimits{Enabled: true, MaxPerUser: 4, MaxAssetBytes: 80})
	p.endRun(t, p.o)
	e := p.row(t)
	if _, err := p.m.SurfaceAsset(ctx, e, "pics/a.png"); err != nil {
		t.Errorf("the picture: %v", err)
	}
	if a, err := p.m.SurfaceAsset(ctx, e, "a.mp4"); err != nil || a.MediaType != "video/mp4" || len(a.Bytes) != 60 {
		t.Errorf("the video = %q, %d bytes, %v", a.MediaType, len(a.Bytes), err)
	}
	if _, err := p.m.SurfaceAsset(ctx, e, "b.mp3"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the sound past the bound = %v; want not found", err)
	}
}

func TestStatRow_DescribesAFileOfAReadyWorkspace(t *testing.T) {
	p := newPersistFixture(t)
	fi, err := p.m.StatRow(context.Background(), p.r, workspace.FStatArgs{Path: "pics/big.png"})
	if err != nil || fi.Type != workspace.EntryFile || fi.Size != 4096 || fi.MTime.IsZero() {
		t.Errorf("StatRow = %+v, %v", fi, err)
	}
	r := p.r
	r.State = store.WorkspaceLost
	if _, err := p.m.StatRow(context.Background(), r, workspace.FStatArgs{Path: "pics/big.png"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("a lost workspace: %v", err)
	}
}
