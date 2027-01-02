package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/runstate"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// A run must take what is sent to it by its id from the moment a client has
// that id. The tests here send from inside the announcement itself, while the
// run's start is stopped on it, so they do not depend on who is faster.

func announceRunInput() runner.RunInput {
	return runner.RunInput{Agent: "writer", Segments: []loop.PromptSegment{
		{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "go"}}},
	}}
}

// Every transport hands its caller the run id in OnRegistered (the SSE and
// gRPC "agent" frame, a spawn's answer, a webhook's 202).
func TestRunOnce_ARunTakesARetuneAndAMessageWhenItsCallerIsGivenItsID(t *testing.T) {
	h := newReviewHarness(t)
	post := func(runID, path, body string) (int, string) {
		resp, err := h.ts.Client().Post(h.ts.URL+"/v1/runs/"+runID+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Errorf("POST %s: %v", path, err)
			return 0, ""
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	called := false
	err := h.srv.RunOnce(authz.WithMode(context.Background(), authz.ModeCompat), announceRunInput(), runner.RunCallbacks{
		OnRegistered: func(_, runID, _, _ string) {
			called = true
			if code, body := post(runID, "/retune", `{"max_iterations":5}`); code != http.StatusOK {
				t.Errorf("retune = %d %s, want 200", code, body)
			}
			if code, body := post(runID, "/input", `{"text":"and be brief"}`); code != http.StatusOK {
				t.Errorf("input = %d %s, want 200", code, body)
			}
			// It has no turn to stop yet, which is not the same as no run.
			if code, body := post(runID, "/cancel", `{}`); code != http.StatusConflict {
				t.Errorf("turn cancel = %d %s, want 409", code, body)
			}
		},
	})
	if err != nil || !called {
		t.Fatalf("RunOnce = %v, registered %v", err, called)
	}
	if got := strings.Join(h.prov.seen(), "\n"); !strings.Contains(got, "and be brief") {
		t.Errorf("model calls = %q, want the message in one", got)
	}
	if n := h.srv.steerReg.Count(); n != 0 {
		t.Errorf("%d steer entries left after the run", n)
	}
}

// A run its caller refuses after it was registered leaves nothing behind.
func TestRunOnce_ARunNotAdmittedByItsCallerLeavesNoSteerEntry(t *testing.T) {
	h := newReviewHarness(t)
	refused := errors.New("no")
	err := h.srv.RunOnce(authz.WithMode(context.Background(), authz.ModeCompat), announceRunInput(), runner.RunCallbacks{
		Admit: func(string) error { return refused },
	})
	if !errors.Is(err, refused) {
		t.Fatalf("RunOnce = %v, want the caller's refusal", err)
	}
	if n := h.srv.steerReg.Count(); n != 0 {
		t.Errorf("%d steer entries left, want none", n)
	}
	if got := h.prov.seen(); len(got) != 0 {
		t.Errorf("the refused run called its model: %q", got)
	}
}

// onRunning is a run-state backplane that calls do with the run id of the
// first "running" event it is given for which want is true. The bus publishes
// to it on the publisher's own goroutine, so the run waits for do.
type onRunning struct {
	once sync.Once
	want func(runstate.RunStateEvent) bool
	do   func(runID string)
}

func (b *onRunning) Publish(_ context.Context, _ string, payload []byte) error {
	var ev runstate.RunStateEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		return err
	}
	if ev.Status == "running" && b.want(ev) {
		b.once.Do(func() { b.do(ev.RunID) })
	}
	return nil
}

func (b *onRunning) Subscribe(context.Context, string) (<-chan coord.Event, error) {
	return make(chan coord.Event), nil
}

func (b *onRunning) Close() error { return nil }

func announceTo(srv *Server, b *onRunning) {
	bus := runstate.NewBus()
	bus.SetBackplane(b)
	srv.SetRunStateBus(bus)
}

// The run-state stream names a run to everybody watching it, before or without
// its caller.
func TestRunState_ARunTakesAMessageOnceItIsAnnouncedRunning(t *testing.T) {
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	anyRun := func(runstate.RunStateEvent) bool { return true }
	// steered installs the watcher and returns what its message was answered.
	steered := func(srv *Server) <-chan error {
		got := make(chan error, 1)
		announceTo(srv, &onRunning{want: anyRun, do: func(runID string) {
			_, err := srv.SteerRun(ctx, runID, "and be brief", "api", connector.SteerSuggestion{})
			got <- err
		}})
		return got
	}
	check := func(t *testing.T, got <-chan error) {
		t.Helper()
		select {
		case err := <-got:
			if err != nil {
				t.Errorf("a message sent at the announcement was refused: %v", err)
			}
		default:
			t.Error("the run was never announced as running")
		}
	}

	t.Run("a run", func(t *testing.T) {
		h := newReviewHarness(t)
		got := steered(h.srv)
		if err := h.srv.RunOnce(ctx, announceRunInput(), runner.RunCallbacks{}); err != nil {
			t.Fatal(err)
		}
		check(t, got)
	})
	t.Run("a walk's member", func(t *testing.T) {
		h := newReviewHarness(t)
		walkRunID, _ := walkUnderReview(t, h)
		got := steered(h.srv)
		mctx := tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: "u1"})
		mctx = tools.WithRunID(mctx, walkRunID)
		mctx = store.WithWalkTask(mctx, store.WalkTask{WalkID: walkRunID, State: "draft", Visit: 1})
		if _, err := h.srv.runTeamMember(mctx, "writer", teamrun.Prompt{Input: "write the plan"}, ""); err != nil {
			t.Fatal(err)
		}
		check(t, got)
	})
	t.Run("a resumed run", func(t *testing.T) {
		srv := resumeAlignServer(t, &recordingScriptedProvider{defaultS: endTurn()})
		srv.SetSteerRegistry(steer.NewRegistry(0))
		run := pausedRunRow(t, srv, "worker", "a_announce_resume", false, oneUserSeg("go"))
		got := steered(srv)
		resumeOne(t, srv)
		check(t, got) // announced before the resume hands the run to its loop
		waitLoopGone(t, srv, run)
	})
}

// A walk can be stopped once it is announced. Stopped before it could be, it
// went on while its caller was told there was nothing to stop.
func TestOpenTeamWalkRun_CanBeStoppedOnceItIsAnnouncedRunning(t *testing.T) {
	srv, cleanup := channelFanFixture(t)
	defer cleanup()
	var stopped bool
	var cancelErr error
	announceTo(srv, &onRunning{
		want: func(ev runstate.RunStateEvent) bool { return strings.HasPrefix(ev.AgentID, teamWalkAgentPrefix) },
		do: func(runID string) {
			stopped, _, cancelErr = srv.CancelTurn(tenantOperatorCtx("acme"), runID, "stop")
		},
	})
	walkCtx, _, finish, err := srv.openTeamWalkRun(substrateAdminCtx(tenantOperatorCtx("acme")), builtin.WalkRunSpec{Name: "triage", Detach: true})
	if err != nil {
		t.Fatalf("openTeamWalkRun: %v", err)
	}
	defer finish(builtin.WalkEnd{})
	if !stopped || cancelErr != nil {
		t.Errorf("CancelTurn at the announcement = (%v, %v), want stopped", stopped, cancelErr)
	}
	if walkCtx.Err() == nil {
		t.Error("the walk goes on after its stop")
	}
}
