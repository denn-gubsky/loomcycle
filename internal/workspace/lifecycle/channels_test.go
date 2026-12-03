package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RFC HL P2, PR 3: a workspace's declaration on open and op=channels, and
// the drop of its channels when it stops naming them and at its release.

func decl(names ...string) *store.WorkspaceChannels {
	d := store.WorkspaceChannels{}
	for _, n := range names {
		d[n] = store.WorkspaceChannel{From: store.WorkspaceChannelFromApp, MaxMessages: 16, TTLSeconds: 60, MaxPerMinute: 60, MaxBytes: 1024}
	}
	return &d
}

// seedWS publishes one message on a channel of the tenant scope and acks it
// as a named subscriber, so the channel holds a message and a cursor.
func seedWS(t *testing.T, st store.Store, tenant, channel string) {
	t.Helper()
	ctx := context.Background()
	if _, _, err := st.ChannelPublish(ctx, store.ChannelMessage{TenantID: tenant, Channel: channel, Scope: store.MemoryScopeTenant,
		Payload: json.RawMessage(`{"x":1}`)}, 0); err != nil {
		t.Fatalf("publish %s: %v", channel, err)
	}
	if err := st.ChannelAckAs(ctx, wsKey(tenant, channel), "cur_0"); err != nil {
		t.Fatalf("ack %s: %v", channel, err)
	}
}

func wsKey(tenant, channel string) store.ChannelCursorKey {
	return store.ChannelCursorKey{TenantID: tenant, Channel: channel, Scope: store.MemoryScopeTenant, Subscriber: "ws:test"}
}

// heldWS reports whether the channel still holds a message or a cursor.
func heldWS(t *testing.T, st store.Store, tenant, channel string) bool {
	t.Helper()
	ctx := context.Background()
	msgs, err := st.ChannelPeek(ctx, tenant, channel, store.MemoryScopeTenant, "", "", 10)
	if err != nil {
		t.Fatalf("peek %s: %v", channel, err)
	}
	cur, err := st.ChannelCommittedCursorAs(ctx, wsKey(tenant, channel))
	if err != nil {
		t.Fatalf("cursor %s: %v", channel, err)
	}
	return len(msgs) > 0 || cur != ""
}

func TestOpen_WithChannelsDeclaresAndARepeatedOpenReplaces(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	ctx := context.Background()
	o := f.run(t, "alice")
	r, err := f.m.Open(ctx, o, OpenRequest{Name: "sim", Toolchains: []string{"python", "node"}, Channels: decl("progress", "done")})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if r.Channels == nil || !reflect.DeepEqual(*r.Channels, *decl("progress", "done")) {
		t.Fatalf("open answered channels %#v", r.Channels)
	}
	seedWS(t, f.st, "acme", wsspec.StoredName(r.ID, "done"))
	seedWS(t, f.st, "acme", wsspec.StoredName(r.ID, "progress"))

	// Ruling 11: a repeated open with channels replaces the declaration.
	again, err := f.m.Open(ctx, o, OpenRequest{Name: "sim", Toolchains: []string{"python", "node"}, Channels: decl("progress")})
	if err != nil || again.ID != r.ID {
		t.Fatalf("repeated open: %v (id %s, want %s)", err, again.ID, r.ID)
	}
	got, err := f.st.WorkspaceGet(ctx, "acme", r.ID)
	if err != nil || got.Channels == nil || !reflect.DeepEqual(*got.Channels, *decl("progress")) {
		t.Fatalf("stored channels %#v, %v; want progress only", got.Channels, err)
	}
	if heldWS(t, f.st, "acme", wsspec.StoredName(r.ID, "done")) {
		t.Error("done, no longer declared, still holds messages or cursors")
	}
	if !heldWS(t, f.st, "acme", wsspec.StoredName(r.ID, "progress")) {
		t.Error("progress, still declared, was dropped")
	}
	// A repeated open without channels leaves the declaration alone.
	if _, err := f.m.Open(ctx, o, OpenRequest{Name: "sim", Toolchains: []string{"python", "node"}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.st.WorkspaceGet(ctx, "acme", r.ID); got.Channels == nil {
		t.Error("an open without channels cleared the declaration")
	}
}

func TestSetChannels_NoneDropsEveryChannelOfTheWorkspaceOnly(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	ctx := context.Background()
	o := f.run(t, "alice")
	r, err := f.m.Open(ctx, o, OpenRequest{Name: "sim", Toolchains: []string{"python", "node"}, Channels: decl("done")})
	if err != nil {
		t.Fatal(err)
	}
	other := f.open(t, o, "other")
	mine := []string{wsspec.StoredName(r.ID, "done"), wsspec.StoredName(r.ID, wsspec.RuntimeChannel)}
	theirs := wsspec.StoredName(other.ID, "done")
	for _, c := range append(mine, theirs) {
		seedWS(t, f.st, "acme", c)
	}
	r, err = f.m.SetChannels(ctx, r, nil)
	if err != nil || r.Channels != nil {
		t.Fatalf("set none = %#v, %v", r.Channels, err)
	}
	for _, c := range mine {
		if heldWS(t, f.st, "acme", c) {
			t.Errorf("%s survived a declaration of none", c)
		}
	}
	if !heldWS(t, f.st, "acme", theirs) {
		t.Error("another workspace's channel was dropped")
	}
	if got, _ := f.st.WorkspaceGet(ctx, "acme", r.ID); got.Channels != nil {
		t.Errorf("stored channels %#v, want none", got.Channels)
	}
}

func TestSetChannels_AStaleReadIsBusyAndChangesNothing(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	ctx := context.Background()
	stale := f.open(t, f.run(t, "alice"), "sim")
	if _, err := f.m.SetChannels(ctx, stale, *decl("done")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.SetChannels(ctx, stale, *decl("progress")); !errors.Is(err, ErrChannelsBusy) {
		t.Fatalf("a set from a stale read: %v, want ErrChannelsBusy", err)
	}
	if got, _ := f.st.WorkspaceGet(ctx, "acme", stale.ID); got.Channels == nil || !reflect.DeepEqual(*got.Channels, *decl("done")) {
		t.Errorf("stored channels %#v, want done", got.Channels)
	}
}

// Ruling 3: over the MCP server a workspace declares nothing, refused
// before anything is placed.
func TestOpen_APrincipalDeclaresNoChannels(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	ctx := context.Background()
	p := PrincipalOwner("acme", "alice", "tok-1")
	if _, err := f.m.Open(ctx, p, OpenRequest{Name: "sim", Toolchains: []string{"python", "node"}, Channels: decl("done")}); !errors.Is(err, ErrLinkOverMCP) {
		t.Fatalf("open with channels by a principal: %v, want ErrLinkOverMCP", err)
	}
	if n, _ := f.st.WorkspaceCountActiveByTenant(ctx, "acme"); n != 0 {
		t.Errorf("the refused open left %d rows", n)
	}
	r, err := f.m.Open(ctx, p, OpenRequest{Name: "sim", Toolchains: []string{"python", "node"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.SetChannels(ctx, r, *decl("done")); !errors.Is(err, ErrLinkOverMCP) {
		t.Errorf("SetChannels on a principal's workspace: %v, want ErrLinkOverMCP", err)
	}
}

// B15: a released workspace's channels go, messages and cursors, the
// runtime's own included; another workspace's stay.
func TestRelease_DropsTheWorkspacesChannels(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	ctx := context.Background()
	o := f.run(t, "alice")
	r, err := f.m.Open(ctx, o, OpenRequest{Name: "sim", Toolchains: []string{"python", "node"}, Channels: decl("done")})
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.m.Open(ctx, o, OpenRequest{Name: "other", Toolchains: []string{"python", "node"}, Channels: decl("done")})
	if err != nil {
		t.Fatal(err)
	}
	mine := []string{wsspec.StoredName(r.ID, "done"), wsspec.StoredName(r.ID, wsspec.RuntimeChannel)}
	theirs := wsspec.StoredName(other.ID, "done")
	for _, c := range append(mine, theirs) {
		seedWS(t, f.st, "acme", c)
	}
	if err := f.m.Release(ctx, r); err != nil {
		t.Fatalf("release: %v", err)
	}
	for _, c := range mine {
		if heldWS(t, f.st, "acme", c) {
			t.Errorf("%s survived the release", c)
		}
	}
	if !heldWS(t, f.st, "acme", theirs) {
		t.Error("another workspace's channel went with the release")
	}
}

// Ruling 2: parking a durable workspace drops its channels and clears its
// declaration; the next run finds none and declares again.
func TestRelease_ParkingADurableWorkspaceDropsItsChannelsAndDeclaration(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	f.m.SetDurable(DurableLimits{Enabled: true, MaxPerUser: 8})
	ctx := context.Background()
	req := OpenRequest{Name: "keep", Toolchains: []string{"python", "node"}, Lifetime: store.WorkspaceLifetimeDurable, Channels: decl("done")}
	r, err := f.m.Open(ctx, f.run(t, "alice"), req)
	if err != nil {
		t.Fatalf("open durable: %v", err)
	}
	ch := wsspec.StoredName(r.ID, "done")
	seedWS(t, f.st, "acme", ch)
	if err := f.m.Release(ctx, r); err != nil {
		t.Fatalf("park: %v", err)
	}
	if heldWS(t, f.st, "acme", ch) {
		t.Error("the parked workspace's channel survived")
	}
	req.Channels = nil
	again, err := f.m.Open(ctx, f.run(t, "alice"), req)
	if err != nil || again.ID != r.ID {
		t.Fatalf("pin again: %v (id %s, want %s)", err, again.ID, r.ID)
	}
	if again.Channels != nil {
		t.Errorf("the next run inherits channels %#v, want none", again.Channels)
	}
}

func TestSweepOrphanChannels_DropsOnlyRowlessWorkspaces(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	ctx := context.Background()
	live := f.open(t, f.run(t, "alice"), "live")
	keep := wsspec.StoredName(live.ID, "done")
	gone := []string{"_ws/ws_gone/done", "_ws/ws_gone/_runtime", "_ws/ws_other/done"}
	for _, c := range append(gone, keep, "done") {
		seedWS(t, f.st, "acme", c)
	}
	// One prefix a pass at limit 1: ws_gone's two channels, not ws_other's.
	n, err := SweepOrphanChannels(ctx, f.st, 1)
	if err != nil || n != 2 {
		t.Fatalf("sweep, limit 1 = %d, %v; want ws_gone's 2 messages", n, err)
	}
	if !heldWS(t, f.st, "acme", "_ws/ws_other/done") {
		t.Fatal("a sweep at limit 1 went past one prefix")
	}
	if _, err := SweepOrphanChannels(ctx, f.st, OrphanChannelSweepLimit); err != nil {
		t.Fatal(err)
	}
	for _, c := range gone {
		if heldWS(t, f.st, "acme", c) {
			t.Errorf("%s survived the sweep", c)
		}
	}
	for _, c := range []string{keep, "done"} {
		if !heldWS(t, f.st, "acme", c) {
			t.Errorf("%s was swept", c)
		}
	}
}

// Ruling 2 holds when the row the park is given is stale: another call of
// the run declared after it was read, the park clears that declaration,
// and its channels go too.
func TestRelease_ParkingDropsChannelsDeclaredAfterTheRowWasRead(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	f.m.SetDurable(DurableLimits{Enabled: true, MaxPerUser: 8})
	ctx := context.Background()
	stale, err := f.m.Open(ctx, f.run(t, "alice"), OpenRequest{Name: "keep", Toolchains: []string{"python", "node"}, Lifetime: store.WorkspaceLifetimeDurable})
	if err != nil {
		t.Fatalf("open durable: %v", err)
	}
	if _, err := f.m.SetChannels(ctx, stale, *decl("done")); err != nil {
		t.Fatal(err)
	}
	chans := []string{wsspec.StoredName(stale.ID, "done"), wsspec.StoredName(stale.ID, wsspec.RuntimeChannel)}
	for _, c := range chans {
		seedWS(t, f.st, "acme", c)
	}
	if err := f.m.Release(ctx, stale); err != nil {
		t.Fatalf("park: %v", err)
	}
	for _, c := range chans {
		if heldWS(t, f.st, "acme", c) {
			t.Errorf("%s survived a park given a row read before the declaration", c)
		}
	}
	if got, _ := f.st.WorkspaceGet(ctx, "acme", stale.ID); got.Channels != nil {
		t.Errorf("the parked row keeps channels %#v", got.Channels)
	}
}

// casLosingStore loses every declaration write, as a concurrent declaration
// would.
type casLosingStore struct{ store.Store }

func (casLosingStore) WorkspaceSetChannels(context.Context, string, string, *store.WorkspaceChannels, *store.WorkspaceChannels) (bool, error) {
	return false, nil
}

// An open whose declaration fails leaves the workspace open, and the error
// says so, naming it.
func TestOpen_AFailedDeclarationNamesTheOpenWorkspace(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	m := New(f.h.D, casLosingStore{f.st}, Limits{MaxPerRun: 4}, nil)
	ctx := context.Background()
	o := f.run(t, "alice")
	_, err := m.Open(ctx, o, OpenRequest{Name: "sim", Toolchains: []string{"python", "node"}, Channels: decl("done")})
	var nd *ChannelsNotDeclaredError
	if !errors.As(err, &nd) || !errors.Is(err, ErrChannelsBusy) {
		t.Fatalf("open = %v, want a ChannelsNotDeclaredError wrapping ErrChannelsBusy", err)
	}
	r, gerr := m.Get(ctx, o, "sim")
	if gerr != nil || r.State != store.WorkspaceReady || nd.ID != r.ID || nd.Name != "sim" {
		t.Errorf("the open workspace = %+v, %v; the error named %q (%s)", r, gerr, nd.Name, nd.ID)
	}
}

// A workspace opened declaring channels is placed only on a worker with the
// link; one without channels, or declaring none ({}, stored as none), asks
// for no label it does not need (RFC HL P2: a container worker without the
// relay holds none).
func TestPlaceRequest_AnOpenDeclaringChannelsNeedsTheLink(t *testing.T) {
	o := Owner{TenantID: "acme", UserID: "alice"}
	none := store.WorkspaceChannels{}
	for _, c := range []struct {
		name string
		req  OpenRequest
		want []string
	}{
		{"plain", OpenRequest{Name: "w"}, nil},
		{"git", OpenRequest{Name: "w", Git: &GitOpen{}}, []string{workspace.GitLabel}},
		{"channels", OpenRequest{Name: "w", Channels: decl("done")}, []string{workspace.LinkLabel}},
		{"no channels declared", OpenRequest{Name: "w", Channels: &none}, nil},
		{"git and channels", OpenRequest{Name: "w", Git: &GitOpen{}, Channels: decl("done")}, []string{workspace.GitLabel, workspace.LinkLabel}},
	} {
		if got := placeRequest(o, c.req).Labels; !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: labels %v, want %v", c.name, got, c.want)
		}
	}
}

// A declaration on a workspace whose worker gives its programs no link is
// refused no_link and stores nothing; declaring none still works.
func TestSetChannels_AWorkerWithoutTheLinkIsRefused(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	ctx := context.Background()
	r := f.open(t, f.run(t, "alice"), "sim")
	// Attached after the open, so the open is not placed on it (it serves
	// no op); the row as if that worker held it.
	r.WorkerID = f.h.AttachBareWorker("nolink", nil)
	if _, err := f.m.SetChannels(ctx, r, *decl("done")); !errors.Is(err, ErrNoLink) {
		t.Fatalf("declare on a worker without the link: %v, want ErrNoLink", err)
	}
	got, err := f.st.WorkspaceGet(ctx, "acme", r.ID)
	if err != nil || got.Channels != nil {
		t.Fatalf("stored channels %#v, %v; want none", got.Channels, err)
	}
	if _, err := f.m.SetChannels(ctx, r, store.WorkspaceChannels{}); err != nil {
		t.Fatalf("declaring none on a worker without the link: %v", err)
	}
}

// With only a worker without the link attached, an open declaring channels
// is refused no_worker naming the link, not the toolchains.
func TestOpen_WithChannelsNeedsAWorkerWithTheLink(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	f.h.StopWorker()
	f.h.WaitAttached(false)
	f.h.AttachBareWorker("nolink", nil)
	_, err := f.m.Open(context.Background(), f.run(t, "alice"), OpenRequest{Name: "sim", Toolchains: []string{"python", "node"}, Channels: decl("done")})
	if dispatch.ClassOf(err) != workspace.ClassNoWorker || !strings.Contains(err.Error(), "link") {
		t.Fatalf("open with channels on workers without the link: %v, want no_worker naming the link", err)
	}
}
