package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// A workspace lost or ready again outside the run's own tool call (a sweep,
// a worker's attach) is told on the run's transcript, which a re-attached
// stream reads: workspace_lost with its pages, then workspace_ready. Only
// the name and page ids: no host path, no worker address.
func TestWorkspaceState_AChangeOutsideTheRunIsInItsTranscript(t *testing.T) {
	f, ctx, live := surfaceFixture(t)
	runID := tools.RunID(ctx)
	notify := WorkspaceStateNotifier(f.st)
	// The marker's ctx is a sweep's: not the run's own.
	notify(context.Background(), runID, lifecycle.WorkspaceStateChange{State: store.WorkspaceLost, Name: "game",
		Surfaces: []lifecycle.SurfaceState{{ExposureID: "x1", Kept: true}, {ExposureID: "x2"}}})
	notify(context.Background(), runID, lifecycle.WorkspaceStateChange{State: store.WorkspaceReady, Name: "game",
		Surfaces: []lifecycle.SurfaceState{{ExposureID: "x1", Kept: true}}})
	if n := len(live.ofType(providers.EventWorkspaceLost)) + len(live.ofType(providers.EventWorkspaceReady)); n != 0 {
		t.Errorf("%d workspace events on the live stream; want them in the transcript only", n)
	}
	evs, err := f.st.GetRunEventsSince(context.Background(), runID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var got []providers.Event
	for _, ev := range evs {
		if ev.Type != string(providers.EventWorkspaceLost) && ev.Type != string(providers.EventWorkspaceReady) {
			continue
		}
		if strings.Contains(string(ev.Payload), "/") {
			t.Errorf("a workspace event carries a path: %s", ev.Payload)
		}
		var pe providers.Event
		if err := json.Unmarshal(ev.Payload, &pe); err != nil {
			t.Fatal(err)
		}
		got = append(got, pe)
	}
	if len(got) != 2 || got[0].Type != providers.EventWorkspaceLost || got[1].Type != providers.EventWorkspaceReady {
		t.Fatalf("transcript workspace events %+v; want lost then ready", got)
	}
	lost := got[0].WorkspaceState
	if lost == nil || lost.Workspace != "game" || len(lost.Surfaces) != 2 ||
		lost.Surfaces[0] != (providers.WorkspaceSurfaceState{ExposureID: "x1", PageKept: true}) ||
		lost.Surfaces[1] != (providers.WorkspaceSurfaceState{ExposureID: "x2"}) {
		t.Errorf("workspace_lost payload %+v", lost)
	}
	if ready := got[1].WorkspaceState; ready == nil || ready.Workspace != "game" || len(ready.Surfaces) != 1 || !ready.Surfaces[0].PageKept {
		t.Errorf("workspace_ready payload %+v", ready)
	}
}

// When the run itself is the marker, the event goes on its own stream (which
// records it), as surface_closed does.
func TestWorkspaceState_TheRunsOwnCallTellsItsStream(t *testing.T) {
	_, ctx, live := surfaceFixture(t)
	WorkspaceStateNotifier(nil)(ctx, tools.RunID(ctx), lifecycle.WorkspaceStateChange{State: store.WorkspaceLost, Name: "web"})
	got := live.ofType(providers.EventWorkspaceLost)
	if len(got) != 1 || got[0].WorkspaceState == nil || got[0].WorkspaceState.Workspace != "web" || got[0].WorkspaceState.Surfaces != nil {
		t.Errorf("stream workspace_lost %+v; want one of web with no pages", got)
	}
}
