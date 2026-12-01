package lifecycle

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
)

// RFC HL B16, ruling 6: the hold's question, asked of a real host worker.

func declare(t *testing.T, f *fixture, r store.WorkspaceRow, d store.WorkspaceChannels) {
	t.Helper()
	ok, err := f.st.WorkspaceSetChannels(context.Background(), r.TenantID, r.ID, nil, &d)
	if err != nil || !ok {
		t.Fatalf("declare on %s = %v, %v", r.Name, ok, err)
	}
}

func startServer(t *testing.T, f *fixture, r store.WorkspaceRow, command string) string {
	t.Helper()
	args, _ := json.Marshal(workspace.ServerStartArgs{Command: command})
	res, err := f.m.Do(context.Background(), r, dispatch.Request{Op: workspace.OpServerStart, Args: args})
	if err != nil {
		t.Fatalf("server_start %q: %v", command, err)
	}
	var info workspace.ServerInfo
	if err := json.Unmarshal(res.Output, &info); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		args, _ := json.Marshal(workspace.ServerStopArgs{Server: info.Server})
		_, _ = f.m.Do(context.Background(), r, dispatch.Request{Op: workspace.OpServerStop, Args: args})
	})
	return info.Server
}

func wantLinkedApp(t *testing.T, f *fixture, runID string, want bool, what string) {
	t.Helper()
	got, err := f.m.RunLinkedAppRunning(context.Background(), runID)
	if err != nil || got != want {
		t.Errorf("%s: RunLinkedAppRunning = %v, %v; want %v", what, got, err, want)
	}
}

var wakeDone = store.WorkspaceChannels{
	"progress": {From: store.WorkspaceChannelFromApp},
	"done":     {From: store.WorkspaceChannelFromApp, Wake: true},
	"control":  {From: store.WorkspaceChannelFromAgent},
}

// Only a running server in a workspace that declares a from: app channel
// with wake holds the run.
func TestRunLinkedAppRunning_OnlyARunningServerUnderAWakingAppChannel(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	o := f.run(t, "alice")
	r := f.open(t, o, "sim")

	startServer(t, f, r, "sleep 60")
	wantLinkedApp(t, f, o.RunID, false, "no declaration")

	declare(t, f, r, store.WorkspaceChannels{
		"_runtime": {From: store.WorkspaceChannelFromApp, Wake: true},
		"progress": {From: store.WorkspaceChannelFromApp},
		"control":  {From: store.WorkspaceChannelFromAgent, Wake: true},
	})
	wantLinkedApp(t, f, o.RunID, false, "only _runtime, a non-waking app channel and an agent channel")

	// sim keeps its running server and its non-waking declaration.
	r2 := f.open(t, o, "job")
	declare(t, f, r2, wakeDone)
	wantLinkedApp(t, f, o.RunID, false, "a waking declaration with no server in its workspace")

	id := startServer(t, f, r2, "sleep 60")
	wantLinkedApp(t, f, o.RunID, true, "a running server under a waking declaration")

	bob := f.run(t, "bob")
	wantLinkedApp(t, f, bob.RunID, false, "another run")
	wantLinkedApp(t, f, "no-such-run", false, "an unknown run")

	args, _ := json.Marshal(workspace.ServerStopArgs{Server: id})
	if _, err := f.m.Do(context.Background(), r2, dispatch.Request{Op: workspace.OpServerStop, Args: args}); err != nil {
		t.Fatal(err)
	}
	wantLinkedApp(t, f, o.RunID, false, "the server stopped")
}

// A server that ended by itself holds nothing: the worker's answer at the
// deadline decides, not what was started.
func TestRunLinkedAppRunning_AnEndedServerHoldsNothing(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	o := f.run(t, "alice")
	r := f.open(t, o, "job")
	declare(t, f, r, wakeDone)
	startServer(t, f, r, "true")
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := f.m.RunLinkedAppRunning(context.Background(), o.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if !got {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a server that exited still holds the run")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A worker that cannot answer is an error, never a hold.
func TestRunLinkedAppRunning_AWorkerThatCannotAnswerIsAnError(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	o := f.run(t, "alice")
	r := f.open(t, o, "job")
	declare(t, f, r, wakeDone)
	startServer(t, f, r, "sleep 60")
	f.h.StopWorker()
	t.Cleanup(f.h.StartWorker)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if got, err := f.m.RunLinkedAppRunning(ctx, o.RunID); err == nil || got {
		t.Errorf("with the worker gone = %v, %v; want an error and no hold", got, err)
	}
}

// One workspace whose worker cannot answer does not cancel the hold another
// running application gives: the error is returned only when none runs.
// Rows are read in name order, so the failing one is asked first.
func TestRunLinkedAppRunning_AFailingWorkspaceDoesNotHideARunningOne(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	o := f.run(t, "alice")
	ctx := context.Background()
	decl := wakeDone
	if _, err := f.st.WorkspaceCreate(ctx, store.WorkspaceRow{ID: "ws_gone", TenantID: "acme", UserID: "alice", Name: "a-gone",
		WorkerID: "no-such-worker", Engine: "host", OwnerKind: store.WorkspaceOwnerRun, OwnerRunID: o.RunID, RootRunID: o.RunID,
		State: store.WorkspaceReady, Channels: &decl}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if got, err := f.m.RunLinkedAppRunning(ctx, o.RunID); err == nil || got {
		t.Fatalf("only the failing workspace = %v, %v; want its error and no hold", got, err)
	}
	r := f.open(t, o, "b-job")
	declare(t, f, r, wakeDone)
	startServer(t, f, r, "sleep 60")
	if got, err := f.m.RunLinkedAppRunning(ctx, o.RunID); err != nil || !got {
		t.Errorf("a failing workspace before a running one = %v, %v; want held", got, err)
	}
}
