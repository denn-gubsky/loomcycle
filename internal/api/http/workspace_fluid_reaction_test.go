package http

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
)

// RFC HM Amendment 3: the edges of a prepared reaction in the intake.

// reactionServer wires the fixture's surface with its own link handler and
// tree writer.
func reactionServer(f *exposureFixture, h *workspacelink.Handler, trees fluidTreeWriter) {
	srv := &Server{}
	srv.SetFluidIntake(h, trees, fluid.Limits{})
	f.fluid = srv.fluidSurface
	f.rebuild()
}

// movingTrees moves the stored tree to the agent's own next revision before
// the reaction's compare-and-set, as an agent's patch landing in between
// would.
type movingTrees struct {
	st    fluidTreeWriter
	agent string
}

func (m *movingTrees) WorkspaceExposureSetTree(ctx context.Context, tenantID, id string, from, to *string) (bool, error) {
	if ok, err := m.st.WorkspaceExposureSetTree(ctx, tenantID, id, from, &m.agent); err != nil || !ok {
		return ok, err
	}
	return m.st.WorkspaceExposureSetTree(ctx, tenantID, id, from, to)
}

// A reaction that loses the compare-and-set to the agent's own change is
// skipped: the agent's revision stands and the event is still published.
func TestFluidSurface_AReactionLosesToTheAgentsChange(t *testing.T) {
	f := surfaceExposureOf(t, false, reactionTree, `{"from": "app", "wake": true}`)
	bus := channels.NewBus()
	agent := strings.Replace(strings.Replace(reactionTree, `"rev":3`, `"rev":4`, 1), "Does it live in water?", "The agent's own question", 1)
	reactionServer(f, workspacelink.NewHandler(f.st, &channels.StorePublisher{Store: f.st, Bus: bus}, bus, 60), &movingTrees{st: f.st, agent: agent})
	w := f.postAs(alice, intakeEvent, "application/json", `{"node":"yes","name":"choose","value":true}`)
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"reaction":"skipped"`) {
		t.Fatalf("a click: %d %s", w.Code, w.Body)
	}
	if tr := f.storedTree(t); tr.Rev != 4 || headingText(t, tr) != "The agent's own question" {
		t.Errorf("stored: rev %d, heading %q; want the agent's", tr.Rev, headingText(t, tr))
	}
	if ev := f.surfaceMessages(t, "events"); len(ev) != 1 {
		t.Errorf("events = %d, want 1", len(ev))
	}
}

// The workspace's wake bound refuses an event before its reaction: the
// tree is not written.
func TestFluidSurface_TheWakeBoundRefusesBeforeTheReaction(t *testing.T) {
	f := surfaceExposureOf(t, false, reactionTree, `{"from": "app", "wake": true}`)
	bus := channels.NewBus()
	trees := &countingTrees{st: f.st}
	reactionServer(f, workspacelink.NewHandler(f.st, &channels.StorePublisher{Store: f.st, Bus: bus}, bus, 1), trees)
	if w := f.postAs(alice, intakeEvent, "application/json", `{"node":"yes","name":"choose","value":true}`); w.Code != http.StatusAccepted {
		t.Fatalf("first click: %d %s", w.Code, w.Body)
	}
	w := f.postAs(alice, intakeEvent, "application/json", `{"node":"yes","name":"choose","value":true}`)
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), `"reaction":"skipped"`) {
		t.Fatalf("second click: %d %s", w.Code, w.Body)
	}
	if n := trees.writes.Load(); n != 1 {
		t.Errorf("tree writes = %d, want 1 (the refused click's reaction must not run)", n)
	}
}

// failingWriter is a channel store that refuses every write.
type failingWriter struct{}

func (failingWriter) Write(context.Context, channels.WriteRequest) (channels.WriteResult, error) {
	return channels.WriteResult{}, errors.New("the store is down")
}

// When the event's write fails after its reaction was stored, the answer
// says so (503) and the reaction stands: putting the tree back would reuse
// a revision.
func TestFluidSurface_AFailedWriteLeavesTheReactionStanding(t *testing.T) {
	f := surfaceExposureOf(t, false, reactionTree, `{"from": "app", "wake": true}`)
	reactionServer(f, workspacelink.NewHandler(f.st, failingWriter{}, channels.NewBus(), 60), f.st)
	w := f.postAs(alice, intakeEvent, "application/json", `{"node":"yes","name":"choose","value":true}`)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"reaction":"applied"`) {
		t.Fatalf("a click: %d %s", w.Code, w.Body)
	}
	if tr := f.storedTree(t); tr.Rev != 4 {
		t.Errorf("rev %d, want 4: the reaction stands, never rolled back", tr.Rev)
	}
	if ev := f.surfaceMessages(t, "events"); len(ev) != 0 {
		t.Errorf("events = %d, want 0", len(ev))
	}
}

// With wake false the reaction happens instead of waking: the event waits
// on input.
func TestFluidSurface_AQuietEventsReactionAppliesWithoutWaking(t *testing.T) {
	quiet := strings.Replace(reactionTree, `"event":"choose","wake":true,"then":[
    {"op":"update"`, `"event":"choose","then":[
    {"op":"update"`, 1)
	if quiet == reactionTree {
		t.Fatal("the fixture did not change")
	}
	f := surfaceExposureOf(t, true, quiet, `{"from": "app", "wake": true}`)
	w := f.postAs(alice, intakeEvent, "application/json", `{"node":"yes","name":"choose","value":true}`)
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"reaction":"applied"`) {
		t.Fatalf("a click: %d %s", w.Code, w.Body)
	}
	if tr := f.storedTree(t); tr.Rev != 4 || headingText(t, tr) != "Does it have fins?" {
		t.Errorf("stored: rev %d", tr.Rev)
	}
	if ev := f.surfaceMessages(t, "events"); len(ev) != 0 {
		t.Errorf("a quiet event woke: %+v", ev)
	}
	if in := f.surfaceMessages(t, "input"); len(in) != 1 {
		t.Errorf("input = %d, want 1", len(in))
	}
}
