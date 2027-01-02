package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// walkRunRecorder stands in for the server's run opener.
type walkRunRecorder struct {
	mu         sync.Mutex
	opened     int
	finished   int
	lastErr    error
	lastOutput string
	// lastTerminal is the end state the last finished walk reported.
	lastTerminal string
	detach       bool
	spec         WalkRunSpec
}

func (w *walkRunRecorder) open(ctx context.Context, spec WalkRunSpec) (context.Context, string, func(WalkEnd), error) {
	detach := spec.Detach
	w.mu.Lock()
	w.opened++
	w.detach = detach
	w.spec = spec
	w.mu.Unlock()
	// Detached in the same way the server does it, so a test that outlives the
	// caller's ctx behaves like production.
	if detach {
		ctx = context.WithoutCancel(ctx)
	}
	// A poll-mode walk's run is created under the id it was handed, as the
	// server creates it.
	runID := "r_walk1"
	if spec.RunID != "" {
		runID = spec.RunID
	}
	return ctx, runID, func(end WalkEnd) {
		w.mu.Lock()
		w.finished++
		w.lastErr = end.Err
		w.lastOutput = end.FinalText
		w.lastTerminal = end.Terminal
		w.mu.Unlock()
	}, nil
}

func (w *walkRunRecorder) counts() (int, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.opened, w.finished
}

// TestTeamDefTool_Run_CarriesARunID: a walk is a run, so every run-scoped
// surface has a handle to reach it by. Reported on the synchronous path too —
// a caller holding a second connection can still arm this walk while it runs.
func TestTeamDefTool_Run_CarriesARunID(t *testing.T) {
	tool, ctx, _, _, done := breakFixture(t)
	defer done()
	rec := &walkRunRecorder{}
	tool.WalkRun = rec.open

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"triage","input":"x"}`))
	if res.IsError {
		t.Fatalf("run: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["run_id"] != "r_walk1" {
		t.Errorf("run_id = %v, want r_walk1", out["run_id"])
	}
	if opened, finished := rec.counts(); opened != 1 || finished != 1 {
		t.Errorf("opened=%d finished=%d, want 1/1", opened, finished)
	}
	if rec.detach {
		t.Error("a plain run asked for a detached ctx")
	}
}

// TestTeamDefTool_Run_DetachReturnsTheHandleBeforeTheWalkFinishes is the shape
// the canvas needs: over HTTP op=run is synchronous, so without this there is
// no moment at which a caller holds an identity for a walk that is still
// running — nothing to arm, nothing to answer, nothing to watch.
func TestTeamDefTool_Run_DetachReturnsTheHandleBeforeTheWalkFinishes(t *testing.T) {
	tool, ctx, io, _, done := breakFixture(t)
	defer done()
	rec := &walkRunRecorder{}
	tool.WalkRun = rec.open

	release := make(chan struct{})
	spawned := make(chan struct{}, 8)
	tool.Spawn = textSpawn(func(context.Context, string, teamrun.Prompt, string) (string, error) {
		spawned <- struct{}{}
		<-release // hold the walk open
		return "reviewed", nil
	})

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"triage","input":"x","mode":"detach"}`))
	if res.IsError {
		t.Fatalf("detach: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["run_id"] != "r_walk1" || out["status"] != "running" {
		t.Fatalf("detach response = %v, want {run_id, status:running}", out)
	}
	// Execute RETURNED while the walk is still in flight — that is the point.
	<-spawned
	if _, finished := rec.counts(); finished != 0 {
		t.Errorf("the walk finished before Execute returned — it was not detached")
	}
	if io.count() != 0 {
		t.Errorf("the walk had already published before the handle came back")
	}
	if !rec.detach {
		t.Error("detach did not ask for a detached ctx — the walk would die with the request")
	}

	close(release)
	waitFor(t, func() bool { _, f := rec.counts(); return f == 1 })
	if io.count() != 2 {
		t.Errorf("the detached walk published %d sink messages, want 2", io.count())
	}
}

// TestTeamDefTool_Run_DetachReleasesBreakpointsWhenTheWALKEnds pins the bug
// that a `defer` would have caused: a detached walk outlives Execute, so
// releasing the armed set on return would unregister it the moment the caller
// got its run id — leaving a running walk nobody could arm.
func TestTeamDefTool_Run_DetachReleasesBreakpointsWhenTheWALKEnds(t *testing.T) {
	tool, ctx, _, _, done := breakFixture(t)
	defer done()
	rec := &walkRunRecorder{}
	tool.WalkRun = rec.open
	tool.AskHuman = func(context.Context, string) (string, error) { return "continue", nil }

	var mu sync.Mutex
	released := 0
	tool.LiveBreakpoints = func(_ context.Context, seed []string, _ time.Duration, _ func(string) error) (teamrun.BreakpointSource, func(), error) {
		src, err := teamrun.NewStaticBreakpoints(seed)
		return src, func() { mu.Lock(); released++; mu.Unlock() }, err
	}
	gate := make(chan struct{})
	tool.Spawn = textSpawn(func(context.Context, string, teamrun.Prompt, string) (string, error) {
		<-gate
		return "reviewed", nil
	})

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"triage","input":"x","mode":"detach"}`))
	if res.IsError {
		t.Fatalf("detach: %s", res.Text)
	}
	mu.Lock()
	early := released
	mu.Unlock()
	if early != 0 {
		t.Fatal("the armed set was released when Execute returned — a detached walk would be unarmable")
	}
	close(gate)
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return released == 1 })
}

// TestTeamDefTool_Run_DetachRefusedWithoutRunTracking: a caller that asked for
// a handle and silently got a completed walk instead has no way to notice.
func TestTeamDefTool_Run_DetachRefusedWithoutRunTracking(t *testing.T) {
	tool, ctx, _, spawned, done := breakFixture(t)
	defer done()
	tool.WalkRun = nil

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"triage","input":"x","mode":"detach"}`))
	if !res.IsError || !strings.Contains(res.Text, "run tracking") {
		t.Fatalf("want a refusal naming the missing wiring, got IsError=%v: %s", res.IsError, res.Text)
	}
	if *spawned != 0 {
		t.Errorf("a refused detach ran the walk anyway: spawned=%d", *spawned)
	}
}

func TestTeamDefTool_Run_UnknownModeIsRefused(t *testing.T) {
	tool, ctx, _, spawned, done := breakFixture(t)
	defer done()
	tool.WalkRun = (&walkRunRecorder{}).open

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"triage","input":"x","mode":"bogus"}`))
	if !res.IsError || !strings.Contains(res.Text, "unknown mode") {
		t.Fatalf("want a refusal, got IsError=%v: %s", res.IsError, res.Text)
	}
	if *spawned != 0 {
		t.Errorf("a refused mode ran the walk anyway: spawned=%d", *spawned)
	}
}

func TestTeamDefTool_Run_UnknownAdmissionIsRefused(t *testing.T) {
	tool, ctx, _, spawned, done := breakFixture(t)
	defer done()
	tool.WalkRun = (&walkRunRecorder{}).open

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"triage","input":"x","admission":"later"}`))
	if !res.IsError || !strings.Contains(res.Text, "unknown admission") || *spawned != 0 {
		t.Fatalf("admission later = (error %v, spawned %d) %s, want it refused", res.IsError, *spawned, res.Text)
	}
}

// TestTeamDefTool_Run_FinishCarriesTheWalkError: the run row must record WHY a
// walk failed, or a failed detached walk is indistinguishable from one still
// going.
func TestTeamDefTool_Run_FinishCarriesTheWalkError(t *testing.T) {
	tool, ctx, _, _, done := breakFixture(t)
	defer done()
	rec := &walkRunRecorder{}
	tool.WalkRun = rec.open
	tool.Channels = nil // a starter with no channel executor fails the walk

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"triage","input":"x"}`))
	if !res.IsError {
		t.Fatalf("expected the walk to fail: %s", res.Text)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.finished != 1 || rec.lastErr == nil {
		t.Errorf("finish called %d times with err=%v, want 1 and an error", rec.finished, rec.lastErr)
	}
}

// waitFor polls a condition rather than sleeping a fixed interval, so the test
// is neither flaky on a slow machine nor slow on a fast one.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("condition not met within 3s")
}

// TestTeamDefTool_Run_WalkIDIsTheRunID is what makes a live view of a running
// workflow possible at all.
//
// A walk stamps its id on the parent_context of every run it spawns, and a
// caller holds the run_id that op=run returned. Until these were the same
// value, watching a walk meant knowing an id the API never handed out: the
// caller had a run_id, the spawned runs carried an internal `wlk_…`, and
// nothing connected them. Now one handle answers "which walk is this"
// everywhere — the response, the run row, every spawned run, and the stream
// filter.
func TestTeamDefTool_Run_WalkIDIsTheRunID(t *testing.T) {
	tool, ctx, _, _, done := breakFixture(t)
	defer done()
	rec := &walkRunRecorder{}
	tool.WalkRun = rec.open

	// WaveContext is called from EVERY dispatch goroutine, so the recorder has
	// to be guarded — a fan-out fixture that collects unguarded is a data race
	// the -race build catches and a plain run does not.
	var mu sync.Mutex
	var seenWalks []string
	tool.WaveContext = func(c context.Context, walkID, waveID string, index int) context.Context {
		mu.Lock()
		seenWalks = append(seenWalks, walkID)
		mu.Unlock()
		return c
	}
	// The walk state is handed out per state visit, for every handler kind —
	// the same id has to reach it too.
	var seenStates []string
	tool.WalkContext = func(c context.Context, walkID, state string, visit int) context.Context {
		mu.Lock()
		seenStates = append(seenStates, walkID+"/"+state+"/"+strconv.Itoa(visit))
		mu.Unlock()
		return c
	}

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"triage","input":"x"}`))
	if res.IsError {
		t.Fatalf("run: %s", res.Text)
	}
	runID, _ := decodeResult(t, res.Text)["run_id"].(string)
	if runID == "" {
		t.Fatal("no run_id on the response")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenWalks) == 0 {
		t.Fatal("no wave was dispatched — nothing stamped a walk id")
	}
	for i, got := range seenWalks {
		if got != runID {
			t.Errorf("spawn %d carried walk_id %q, but the caller was given run_id %q — "+
				"a caller cannot filter the stream by an id it was never told", i, got, runID)
		}
	}
	if want := runID + "/wave/1"; len(seenStates) != 1 || seenStates[0] != want {
		t.Errorf("walk state handed out = %v, want [%s]", seenStates, want)
	}
}

// TestTeamDefTool_Run_WalkIDFallsBackWhenThereIsNoRun: with no run tracking
// wired the walk still needs an id for its own correlation, so teamrun mints
// one. The absence of a run must not leave spawned runs unstamped.
func TestTeamDefTool_Run_WalkIDFallsBackWhenThereIsNoRun(t *testing.T) {
	tool, ctx, _, _, done := breakFixture(t)
	defer done()
	tool.WalkRun = nil

	var mu sync.Mutex
	var seen []string
	tool.WaveContext = func(c context.Context, walkID, _ string, _ int) context.Context {
		mu.Lock()
		seen = append(seen, walkID)
		mu.Unlock()
		return c
	}
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"triage","input":"x"}`))
	if res.IsError {
		t.Fatalf("run: %s", res.Text)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) == 0 || seen[0] == "" {
		t.Fatalf("spawned runs went unstamped with no run tracking: %v", seen)
	}
}

// A walk ends at a terminal state, which produces no output of its own, so the
// walk's answer is the last output threaded into it — never the empty terminal.
func TestWalkFinalOutput_IsTheLastNonEmptyStateOutput(t *testing.T) {
	trace := []teamrun.StepRecord{{State: "draft", Output: "v1"}, {State: "review", Output: "v2 approved"}, {State: "done"}}
	if got := walkFinalOutput(trace); got != "v2 approved" {
		t.Errorf("walkFinalOutput = %q, want the last non-empty output", got)
	}
	if got := walkFinalOutput(nil); got != "" {
		t.Errorf("walkFinalOutput(nil) = %q, want empty", got)
	}
}

// The walk run's finish is handed that output, so the walk's result is what it
// answered rather than nothing.
func TestTeamDefTool_Run_FinishReceivesTheWalksOutput(t *testing.T) {
	tool, ctx, _, _, done := breakFixture(t)
	defer done()
	rec := &walkRunRecorder{}
	tool.WalkRun = rec.open

	if res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"triage","input":"x"}`)); res.IsError {
		t.Fatalf("run: %s", res.Text)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.lastOutput == "" {
		t.Error("the walk's finish received no output — its run would have no result")
	}
}

// The walk's own hooks reach the run opener with who wrote the team, since the
// opener resolves them into the walk run's set before the walk starts.
func TestTeamDefTool_Run_HandsTheWalkItsHooks(t *testing.T) {
	for _, tc := range []struct {
		name string
		as   func(context.Context) context.Context
		want bool
	}{
		{"an operator's team", asOperator, true},
		{"an agent's team", func(c context.Context) context.Context { return c }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool, base, done := teamDefFixture(t)
			defer done()
			ctx := tc.as(base)
			createTeam(t, tool, ctx, "hooked", `{
			  "entry":"review",
			  "hooks":{"run_end":[{"name":"log","url":"https://hooks.example/log"}]},
			  "states":[
			    {"state":"review","handler":{"kind":"agent","agent":"reviewer"}},
			    {"state":"done","handler":{"kind":"terminal"}}
			  ],
			  "transitions":[{"from":"review","to":"done","on":"success"}]
			}`)
			tool.Spawn = textSpawn(func(context.Context, string, teamrun.Prompt, string) (string, error) { return "ok", nil })
			var got teamrun.WalkHooks
			rec := &walkRunRecorder{}
			tool.WalkRun = func(c context.Context, spec WalkRunSpec) (context.Context, string, func(WalkEnd), error) {
				got = teamrun.WalkHooksFrom(c)
				return rec.open(c, spec)
			}
			res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"hooked","input":"x"}`))
			if res.IsError {
				t.Fatalf("run: %s", res.Text)
			}
			if es := got.Hooks["run_end"]; len(es) != 1 || es[0].Inline == nil || es[0].Inline.Name != "log" {
				t.Fatalf("walk hooks = %+v, want the team's run_end hook", got.Hooks)
			}
			if got.OperatorAuthored != tc.want {
				t.Errorf("operator_authored = %v, want %v", got.OperatorAuthored, tc.want)
			}
		})
	}
}

// The walk's hooks carry the tenant that owns the team, where their references
// resolve: an admin running another tenant's team by def_id hands the walk the
// team's tenant, not its own.
func TestTeamDefTool_Run_HandsTheWalkTheTeamsTenant(t *testing.T) {
	tool, base, done := teamDefFixture(t)
	defer done()
	owner := tools.WithRunIdentity(base, tools.RunIdentityValue{AgentID: "a_test", TenantID: "acme"})
	created := createTeam(t, tool, owner, "hooked", `{
	  "entry":"review",
	  "hooks":{"run_end":["audit"]},
	  "states":[
	    {"state":"review","handler":{"kind":"agent","agent":"reviewer"}},
	    {"state":"done","handler":{"kind":"terminal"}}
	  ],
	  "transitions":[{"from":"review","to":"done","on":"success"}]
	}`)
	defID, _ := created["def_id"].(string)
	tool.Spawn = textSpawn(func(context.Context, string, teamrun.Prompt, string) (string, error) { return "ok", nil })
	var got teamrun.WalkHooks
	rec := &walkRunRecorder{}
	tool.WalkRun = func(c context.Context, spec WalkRunSpec) (context.Context, string, func(WalkEnd), error) {
		got = teamrun.WalkHooksFrom(c)
		return rec.open(c, spec)
	}
	admin := auth.WithPrincipal(tools.WithRunIdentity(base, tools.RunIdentityValue{AgentID: "a_root", TenantID: "globex"}),
		auth.Principal{TenantID: "globex", Subject: "root", Scopes: []string{auth.ScopeAdmin}})
	res, _ := tool.Execute(admin, json.RawMessage(`{"op":"run","def_id":"`+defID+`","input":"x"}`))
	if res.IsError {
		t.Fatalf("run: %s", res.Text)
	}
	if got.Tenant != "acme" {
		t.Fatalf("walk hooks tenant = %q, want the team's (acme)", got.Tenant)
	}
}

// The run is opened with what the walk resolved to — the version, how it was
// chosen, and where a board resumes it — so the walk's run can record it when
// the row is created rather than after the walk has already moved.
func TestTeamDefTool_Run_OpensTheRunWithTheResolvedVersionAndBoardResume(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	tool.Spawn = textSpawn(func(_ context.Context, agent string, _ teamrun.Prompt, _ string) (string, error) {
		return agent + "!", nil
	})
	tool.Board = &fakeBoard{exists: true, status: "b"} // a prior run left off at b
	rec := &walkRunRecorder{}
	tool.WalkRun = rec.open
	createTeam(t, tool, ctx, "board-walk", linearBoardTeam)

	res, _ := tool.Execute(ctx, json.RawMessage(
		`{"op":"run","name":"board-walk","input":"seed","board_chunk_id":"chunk-1","interrupt_on_cap":true}`))
	if res.IsError {
		t.Fatalf("run: %s", res.Text)
	}
	defID, _ := decodeResult(t, res.Text)["def_id"].(string)
	rec.mu.Lock()
	spec := rec.spec
	rec.mu.Unlock()
	if spec.Name != "board-walk" || spec.DefID == "" || spec.DefID != defID || spec.Version != 1 ||
		spec.ContentSHA256 == "" || spec.ResolvedBy != "name" || spec.Input != "seed" || !spec.InterruptOnCap {
		t.Errorf("walk opened with %+v, want the active v1 (%s) resolved by name", spec, defID)
	}
	if spec.Board == nil || spec.Board.ChunkID != "chunk-1" || spec.Board.Scope != "user" || spec.Board.ResumedFrom != "b" {
		t.Errorf("walk opened with board %+v, want chunk-1 in user, resumed from b", spec.Board)
	}
}

// twoEndsTeam has two end states: the judge's success publishes, its
// pushback:stop abandons.
const twoEndsTeam = `{
  "entry":"judge",
  "states":[
    {"state":"judge","handler":{"kind":"consolidator","agent":"judge"}},
    {"state":"published","handler":{"kind":"terminal"}},
    {"state":"abandoned","handler":{"kind":"terminal"}}
  ],
  "transitions":[
    {"from":"judge","to":"published","on":"success"},
    {"from":"judge","to":"abandoned","on":"pushback:stop"}
  ]}`

func (w *walkRunRecorder) ended() (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastTerminal, w.lastErr
}

// A walk with two end states tells its run which one it reached, on the
// synchronous and the detached path alike; a walk that failed reached none.
func TestTeamDefTool_Run_FinishNamesTheTerminalReached(t *testing.T) {
	for name, tc := range map[string]struct {
		answer string
		fail   bool
		mode   string
		want   string
	}{
		"success":           {answer: "ship it", want: "published"},
		"pushback":          {answer: "no good\nsignal: pushback:stop", want: "abandoned"},
		"detached pushback": {answer: "no good\nsignal: pushback:stop", mode: `,"mode":"detach"`, want: "abandoned"},
		"failed":            {fail: true, want: ""},
	} {
		t.Run(name, func(t *testing.T) {
			tool, ctx, done := teamDefFixture(t)
			defer done()
			createTeam(t, tool, ctx, "two-ends", twoEndsTeam)
			tool.Spawn = textSpawn(func(context.Context, string, teamrun.Prompt, string) (string, error) {
				if tc.fail {
					return "", errors.New("the judge broke")
				}
				return tc.answer, nil
			})
			rec := &walkRunRecorder{}
			tool.WalkRun = rec.open

			_, _ = tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"two-ends","input":"x"`+tc.mode+`}`))
			waitFor(t, func() bool { _, f := rec.counts(); return f == 1 })
			terminal, err := rec.ended()
			if terminal != tc.want {
				t.Errorf("finish terminal = %q, want %q", terminal, tc.want)
			}
			if tc.fail != (err != nil) {
				t.Errorf("finish err = %v, want failed=%v", err, tc.fail)
			}
		})
	}
}

// A board resumed at an end state enters it at once and runs no step, so the
// trace has nothing to read the end from — the walk still names it.
func TestTeamDefTool_Run_BoardResumedAtAnEndNamesIt(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	createTeam(t, tool, ctx, "board-walk", linearBoardTeam)
	tool.Spawn = textSpawn(func(context.Context, string, teamrun.Prompt, string) (string, error) {
		t.Error("a walk resumed at its end ran a member")
		return "", nil
	})
	tool.Board = &fakeBoard{exists: true, status: "done"}
	rec := &walkRunRecorder{}
	tool.WalkRun = rec.open

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"board-walk","input":"x","board_chunk_id":"chunk-1"}`))
	if res.IsError {
		t.Fatalf("run: %s", res.Text)
	}
	if terminal, err := rec.ended(); terminal != "done" || err != nil {
		t.Errorf("finish = (%q, %v), want (done, nil)", terminal, err)
	}
}
