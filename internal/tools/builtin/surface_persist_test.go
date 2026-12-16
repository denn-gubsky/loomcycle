package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// RFC IH P4a: the Surface tool keeps a surface past its run and adopts it.

var wsPersist = tools.WorkspacePolicyValue{Read: true, Write: true, Open: true, Link: true, Expose: true, Surface: true, Durable: true, SurfacePersist: true}

const boardTree = `{"id":"b","type":"stack","children":[{"id":"todo","type":"choice","label":"Ship it","value":true,"on":{"press":{"event":"tick","wake":true}}}]}`

func newPersistToolFixture(t *testing.T) *fluidFixture {
	t.Helper()
	f := newFluidFixture(t)
	f.tool.Manager.SetDurable(lifecycle.DurableLimits{Enabled: true, MaxPerUser: 8})
	f.tool.Manager.SetSurfacePersist(lifecycle.PersistLimits{Enabled: true, MaxPerUser: 4})
	return f
}

// agentRun is a run of user's agent agent with pol.
func (f *fluidFixture) agentRun(t *testing.T, user, agent string, pol tools.WorkspacePolicyValue) context.Context {
	t.Helper()
	return tools.WithAgentName(f.runCtx(t, user, "", pol), agent)
}

// listedParkedSurface is the surface Workspace op=list names on its first
// parked entry, nil with none.
func listedParkedSurface(t *testing.T, f *fluidFixture, ctx context.Context) map[string]any {
	t.Helper()
	var listed struct {
		Parked []map[string]any `json:"parked"`
	}
	if err := json.Unmarshal([]byte(f.mustOK(t, ctx, `{"op":"list"}`).Text), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Parked) == 0 {
		return nil
	}
	s, _ := listed.Parked[0]["surface"].(map[string]any)
	return s
}

// endToolRun ends the run of ctx, as its end's release does.
func (f *fluidFixture) endToolRun(t *testing.T, ctx context.Context) {
	t.Helper()
	runID := tools.RunID(ctx)
	if err := f.st.FinishRun(context.Background(), runID, store.RunCompleted, "", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.tool.Manager.ReleaseRun(context.Background(), runID); err != nil {
		t.Fatal(err)
	}
}

func refusedWith(t *testing.T, res tools.Result, class string) {
	t.Helper()
	if !res.IsError || !strings.Contains(res.Text, class) {
		t.Fatalf("answer = %s; want refused %s", res.Text, class)
	}
}

// openKeptBoard opens a persistent surface on alice's durable board as
// agent planner and ends that run, leaving the surface parked.
func (f *fluidFixture) openKeptBoard(t *testing.T) string {
	t.Helper()
	ctx := f.agentRun(t, "alice", "planner", wsPersist)
	f.mustOK(t, ctx, `{"op":"open","name":"board","lifetime":"durable"}`)
	out := f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","title":"Board","persist":true,"tree":`+boardTree+`}`)
	if out["persist"] != true || out["on_event"] != store.SurfaceOnEventQueue {
		t.Fatalf("open with persist answered %v", out)
	}
	f.endToolRun(t, ctx)
	return out["exposure_id"].(string)
}

func TestSurfacePersist_RefusedWithoutGrantOrSwitch(t *testing.T) {
	f := newPersistToolFixture(t)
	noGrant := wsPersist
	noGrant.SurfacePersist = false
	ctx := f.agentRun(t, "alice", "planner", noGrant)
	f.mustOK(t, ctx, `{"op":"open","name":"board","lifetime":"durable"}`)
	refusedWith(t, f.surfaceCall(t, ctx, `{"op":"open","workspace":"board","persist":true,"tree":`+boardTree+`}`), "surface_persist")

	ctx = f.agentRun(t, "alice", "planner", wsPersist)
	f.mustOK(t, ctx, `{"op":"open","name":"scratch"}`)
	refusedWith(t, f.surfaceCall(t, ctx, `{"op":"open","workspace":"scratch","persist":true,"tree":`+boardTree+`}`), "not_durable")

	f.tool.Manager.SetSurfacePersist(lifecycle.PersistLimits{})
	refusedWith(t, f.surfaceCall(t, ctx, `{"op":"open","workspace":"scratch","persist":true,"tree":`+boardTree+`}`), "persist_off")
	// A refused open leaves no page behind.
	if live, _ := f.st.WorkspaceExposureListByWorkspace(context.Background(), "acme", f.row(t, ctx, "scratch").ID); len(live) != 0 {
		t.Fatalf("a refused persistent open left %d pages", len(live))
	}
}

// The next run of the same agent and user opens the board, is told of the
// parked surface, may not change it until it adopts it, then adopts it and
// renders again.
func TestSurfaceAdopt_SameUserSameAgentAdoptsThroughTheTool(t *testing.T) {
	f := newPersistToolFixture(t)
	id := f.openKeptBoard(t)
	ctx := f.agentRun(t, "alice", "planner", wsPersist)
	if s := listedParkedSurface(t, f, ctx); s == nil || s["exposure_id"] != id || s["adoptable"] != true {
		t.Fatalf("list's parked entry names surface %v; want the parked one, adoptable", s)
	}
	var opened map[string]any
	if err := json.Unmarshal([]byte(f.mustOK(t, ctx, `{"op":"open","name":"board","lifetime":"durable"}`).Text), &opened); err != nil {
		t.Fatal(err)
	}
	s, _ := opened["surface"].(map[string]any)
	if s == nil || s["exposure_id"] != id || s["adoptable"] != true {
		t.Fatalf("open answered surface %v; want the parked one, adoptable", opened["surface"])
	}
	refusedWith(t, f.surfaceCall(t, ctx, `{"op":"render","workspace":"board","tree":`+boardTree+`}`), "parked")
	refusedWith(t, f.surfaceCall(t, ctx, `{"op":"close","workspace":"board"}`), "parked")
	out := f.surfaceOK(t, ctx, `{"op":"adopt","workspace":"board"}`)
	if out["exposure_id"] != id || out["adopted"] != true {
		t.Fatalf("adopt answered %v", out)
	}
	r := f.row(t, ctx, "board")
	if r.Channels == nil {
		t.Fatal("adopt declared no channels")
	}
	for _, ch := range fluid.Channels {
		if _, ok := (*r.Channels)[ch]; !ok {
			t.Errorf("adopt did not declare %q", ch)
		}
	}
	f.surfaceOK(t, ctx, `{"op":"patch","workspace":"board","base_rev":1,"ops":[{"op":"update","id":"todo","props":{"label":"Shipped"}}]}`)
}

// A run of another agent of the user may open the workspace but not adopt
// its surface: it is told so, and the surface stays parked and served.
func TestSurfaceAdopt_OtherAgentOfUserRefusedThroughTheTool(t *testing.T) {
	f := newPersistToolFixture(t)
	id := f.openKeptBoard(t)
	ctx := f.agentRun(t, "alice", "helper", wsPersist)
	if s := listedParkedSurface(t, f, ctx); s == nil || s["adoptable"] != false {
		t.Fatalf("list's parked entry names surface %v; want not adoptable", s)
	}
	var opened map[string]any
	if err := json.Unmarshal([]byte(f.mustOK(t, ctx, `{"op":"open","name":"board","lifetime":"durable"}`).Text), &opened); err != nil {
		t.Fatal(err)
	}
	if s, _ := opened["surface"].(map[string]any); s == nil || s["adoptable"] != false {
		t.Fatalf("open answered surface %v; want not adoptable", opened["surface"])
	}
	refusedWith(t, f.surfaceCall(t, ctx, `{"op":"adopt","workspace":"board"}`), "another agent")
	refusedWith(t, f.surfaceCall(t, ctx, `{"op":"open","workspace":"board","tree":`+boardTree+`}`), "parked surface")
	e, err := f.st.WorkspaceExposureGet(context.Background(), "acme", id)
	if err != nil || !e.Live() || !e.Parked() {
		t.Fatalf("after another agent's run = %+v, %v; want parked", e, err)
	}
}

// An adopting run's agent must hold surface_persist as its definition is
// now: a definition forked without it cannot adopt.
func TestSurfaceAdopt_DefForkedWithoutPersistGrantRefused(t *testing.T) {
	f := newPersistToolFixture(t)
	f.openKeptBoard(t)
	forked := wsPersist
	forked.SurfacePersist = false
	ctx := f.agentRun(t, "alice", "planner", forked)
	f.mustOK(t, ctx, `{"op":"open","name":"board","lifetime":"durable"}`)
	refusedWith(t, f.surfaceCall(t, ctx, `{"op":"adopt","workspace":"board"}`), "surface_persist")
	f.endToolRun(t, ctx)
	for _, missing := range []func(*tools.WorkspacePolicyValue){
		func(p *tools.WorkspacePolicyValue) { p.Link = false },
		func(p *tools.WorkspacePolicyValue) { p.Expose = false },
	} {
		pol := wsPersist
		missing(&pol)
		ctx := f.agentRun(t, "alice", "planner", pol)
		f.mustOK(t, ctx, `{"op":"open","name":"board","lifetime":"durable"}`)
		refusedWith(t, f.surfaceCall(t, ctx, `{"op":"adopt","workspace":"board"}`), "not_granted")
		f.endToolRun(t, ctx)
	}
}

// readableOnly lets a feed read the channels it names, nothing else: the
// adopting run's own authority.
type readableOnly map[string]bool

func (r readableOnly) ResolveReadable(_ context.Context, name string) (string, store.MemoryScope, string, error) {
	if !r[name] {
		return "", "", "", errors.New("not readable by this run")
	}
	return name, store.MemoryScopeTenant, "", nil
}

// Feeds stop at the park and are checked again at the adoption, against
// the adopting run: one it may no longer run is dropped and named.
func TestSurfaceFeeds_StoppedAtParkRecheckedAtAdopt(t *testing.T) {
	f := newPersistToolFixture(t)
	f.surface.Channels = readableOnly{"weather": true, "secret": true}
	ctx := f.agentRun(t, "alice", "planner", wsPersist)
	f.mustOK(t, ctx, `{"op":"open","name":"board","lifetime":"durable"}`)
	out := f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","persist":true,"tree":`+boardTree+`,
		"feeds":{"temp":{"channel":"weather","pick":"/t","into":"/t"},"keys":{"channel":"secret","pick":"/k","into":"/k"}}}`)
	id := out["exposure_id"].(string)
	f.endToolRun(t, ctx)
	if fed, err := f.st.WorkspaceExposureListFed(context.Background()); err != nil || len(fed) != 0 {
		t.Fatalf("fed while parked = %d, %v; want none", len(fed), err)
	}
	// The adopting run may read weather, no longer secret.
	f.surface.Channels = readableOnly{"weather": true}
	ctx = f.agentRun(t, "alice", "planner", wsPersist)
	f.mustOK(t, ctx, `{"op":"open","name":"board","lifetime":"durable"}`)
	out = f.surfaceOK(t, ctx, `{"op":"adopt","workspace":"board"}`)
	if got, _ := json.Marshal(out["feeds"]); string(got) != `["temp"]` {
		t.Errorf("kept feeds = %s; want [temp]", got)
	}
	if got, _ := json.Marshal(out["feeds_dropped"]); string(got) != `["keys"]` {
		t.Errorf("dropped feeds = %s; want [keys]", got)
	}
	e, err := f.st.WorkspaceExposureGet(context.Background(), "acme", id)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := fluid.ParseStoredFeeds([]byte(*e.FluidFeeds))
	if err != nil || len(stored.Feeds) != 1 {
		t.Fatalf("stored feeds after the adoption = %+v, %v; want temp only", stored, err)
	}
	if strings.Contains(storedText(e.FluidData), "stale_since") {
		t.Errorf("the adoption kept the park's stale marks: %s", storedText(e.FluidData))
	}
}

// A persistent open refused after its channels were declared (here by the
// per-user bound) closes its page with the tree still set, so the
// surface's channels go with it: none stays declared without the tree
// whose presence keeps a program from speaking as the person on them.
func TestSurfacePersist_RefusedOpenLeavesNoSurfaceChannelsDeclared(t *testing.T) {
	f := newPersistToolFixture(t)
	f.tool.Manager.SetSurfacePersist(lifecycle.PersistLimits{Enabled: true, MaxPerUser: 1})
	ctx := f.agentRun(t, "alice", "planner", wsPersist)
	f.mustOK(t, ctx, `{"op":"open","name":"board","lifetime":"durable"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","persist":true,"tree":`+boardTree+`}`)
	f.mustOK(t, ctx, `{"op":"open","name":"notes","lifetime":"durable"}`)
	refusedWith(t, f.surfaceCall(t, ctx, `{"op":"open","workspace":"notes","persist":true,"tree":`+boardTree+`}`), "limit")
	r := f.row(t, ctx, "notes")
	if r.Channels != nil {
		for _, ch := range fluid.Channels {
			if _, ok := (*r.Channels)[ch]; ok {
				t.Errorf("a refused persistent open left %q declared", ch)
			}
		}
	}
	if live, _ := f.st.WorkspaceExposureListByWorkspace(context.Background(), "acme", r.ID); len(live) != 0 {
		t.Fatalf("a refused persistent open left %d pages", len(live))
	}
}
