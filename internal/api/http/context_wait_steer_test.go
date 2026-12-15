package http

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/pause"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// waitThenAnswerProvider asks for one Context op=wait, then ends its turn,
// recording what it was sent.
type waitThenAnswerProvider struct {
	scriptedProvider
	mu   sync.Mutex
	reqs []providers.Request
}

func (p *waitThenAnswerProvider) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()
	return p.scriptedProvider.Call(ctx, req)
}

// A message sent to a run blocked in Context op=wait ends the wait, and the
// run's next model call has it: the wait reads the run's own steer queue
// without taking from it (RFC II).
func TestContextWait_ASteerEndsTheWaitAndReachesTheNextCall(t *testing.T) {
	cfg := makeBaseConfig()
	cfg.Defaults.Provider = "scripted"
	cfg.Agents = map[string]config.AgentDef{"default": {Model: "stub-model", Tools: []string{"Context"}}}
	usage := &providers.Usage{InputTokens: 1, OutputTokens: 1}
	prov := &waitThenAnswerProvider{scriptedProvider: scriptedProvider{
		scripts: [][]providers.Event{{
			{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "tu_wait", Name: "Context", Input: json.RawMessage(`{"op":"wait","ms":20000}`)}},
			{Type: providers.EventDone, StopReason: "tool_use", Usage: usage},
		}},
		defaultS: []providers.Event{
			{Type: providers.EventText, Text: "ok"},
			{Type: providers.EventDone, StopReason: "end_turn", Usage: usage},
		},
	}}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "wait.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{&builtin.Context{WaitCapMs: 60_000}}, concurrency.New(8, 8, 5*time.Second), st)
	reg := steer.NewRegistry(0)
	srv.SetSteerRegistry(reg)

	var runID string
	err = srv.RunOnce(authz.WithMode(context.Background(), authz.ModeCompat), runner.RunInput{
		Agent:    "default",
		Segments: []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "go"}}}},
	}, runner.RunCallbacks{
		OnRegistered: func(_, rid, _, _ string) { runID = rid },
		OnEvent: func(ev providers.Event) {
			// The call is announced after this iteration's read of the queue
			// and before the tool runs, so the message is the wait's to see.
			if ev.Type == providers.EventToolCall {
				if ok, err := reg.Push(context.Background(), runID, steer.Message{Text: "stop waiting"}); !ok || err != nil {
					t.Errorf("push: %v %v", ok, err)
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	prov.mu.Lock()
	defer prov.mu.Unlock()
	if len(prov.reqs) != 2 {
		t.Fatalf("%d model calls, want 2", len(prov.reqs))
	}
	var result, sent string
	for _, m := range prov.reqs[1].Messages {
		for _, c := range m.Content {
			switch {
			case c.Type == "tool_result":
				result = c.Text
			case m.Role == "user" && strings.Contains(c.Text, "stop waiting"):
				sent = c.Text
			}
		}
	}
	if !strings.Contains(result, `"ended_by":"steer"`) {
		t.Errorf("the wait answered %q, want ended_by steer", result)
	}
	if sent == "" {
		t.Error("the message that ended the wait never reached the model")
	}
}

// inputProbe records whether the calling run's steer signal reports input.
type inputProbe struct{ seen []bool }

func (p *inputProbe) Name() string                 { return "InputProbe" }
func (p *inputProbe) Description() string          { return "" }
func (p *inputProbe) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (p *inputProbe) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	waiting := false
	if sig := tools.SteerSignalFromContext(ctx); sig != nil {
		_, waiting = sig.InputWatch()
	}
	p.seen = append(p.seen, waiting)
	return tools.Result{Text: "ok"}, nil
}

// A sub-agent's ctx descends from its parent's, but a message waiting for the
// parent is not the child's: it must not end the child's wait.
func TestContextWait_ASubAgentDoesNotSeeItsParentsInput(t *testing.T) {
	cfg := makeBaseConfig()
	cfg.Defaults.Provider = "scripted"
	cfg.Agents = map[string]config.AgentDef{
		"parent": {Model: "stub-model", Tools: []string{"Agent"}},
		"child":  {Model: "stub-model", Tools: []string{"InputProbe"}},
	}
	usage := &providers.Usage{InputTokens: 1, OutputTokens: 1}
	call := func(name, input string) []providers.Event {
		return []providers.Event{
			{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "tu_" + name, Name: name, Input: json.RawMessage(input)}},
			{Type: providers.EventDone, StopReason: "tool_use", Usage: usage},
		}
	}
	prov := &scriptedProvider{
		scripts: [][]providers.Event{call("Agent", `{"name":"child","prompt":"hi"}`), call("InputProbe", `{}`)},
		defaultS: []providers.Event{
			{Type: providers.EventText, Text: "ok"},
			{Type: providers.EventDone, StopReason: "end_turn", Usage: usage},
		},
	}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "wait.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	probe := &inputProbe{}
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{probe}, concurrency.New(8, 8, 5*time.Second), st)
	reg := steer.NewRegistry(0)
	srv.SetSteerRegistry(reg)

	var runID string
	pushed := false
	err = srv.RunOnce(authz.WithMode(context.Background(), authz.ModeCompat), runner.RunInput{
		Agent:    "parent",
		Segments: []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "go"}}}},
	}, runner.RunCallbacks{
		OnRegistered: func(_, rid, _, _ string) { runID = rid },
		OnEvent: func(ev providers.Event) {
			if ev.Type == providers.EventToolCall && !pushed {
				pushed = true
				if ok, err := reg.Push(context.Background(), runID, steer.Message{Text: "for the parent"}); !ok || err != nil {
					t.Errorf("push: %v %v", ok, err)
				}
			}
		},
	})
	if err != nil || !pushed {
		t.Fatalf("run: %v (pushed %v)", err, pushed)
	}
	if len(probe.seen) != 1 || probe.seen[0] {
		t.Errorf("the child's calls saw input waiting = %v, want one call that saw none", probe.seen)
	}
}

// waitServer is a server whose agent "waiter" asks for one 20 s wait and then
// ends its turn.
func waitServer(t *testing.T) (*Server, *recordingScriptedProvider) {
	t.Helper()
	cfg := makeBaseConfig()
	cfg.Agents = map[string]config.AgentDef{"waiter": {Model: "stub-model", Tools: []string{"Context"}}}
	prov := &recordingScriptedProvider{
		scripts: [][]providers.Event{{
			{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "tu_wait", Name: "Context", Input: json.RawMessage(`{"op":"wait","ms":20000}`)}},
			{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
		}},
		defaultS: endTurn(),
	}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "wait.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{&builtin.Context{WaitCapMs: 60_000}}, concurrency.New(8, 8, 5*time.Second), st)
	return srv, prov
}

// newestToolAnswer is the newest tool result a model request carries.
func newestToolAnswer(req providers.Request) string {
	out := ""
	for _, m := range req.Messages {
		for _, c := range m.Content {
			if c.Type == "tool_result" {
				out = c.Text
			}
		}
	}
	return out
}

// A run re-dispatched after a restart has its own steer signal too: a message
// ends its wait. Resume builds the loop's context apart from a fresh run's.
func TestContextWait_AMessageEndsAResumedRunsWait(t *testing.T) {
	srv, prov := waitServer(t)
	reg := steer.NewRegistry(0)
	srv.SetSteerRegistry(reg)
	stopDetachedOnCleanup(t, srv)
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	sess, err := srv.store.CreateSession(ctx, "", "waiter", "alice")
	if err != nil {
		t.Fatal(err)
	}
	run, err := srv.store.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_wait", UserID: "alice", Model: "stub-model"})
	if err != nil {
		t.Fatal(err)
	}
	appendResumeEvent(t, srv, run.ID, "user_input", []loop.PromptSegment{
		{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "watch the build"}}},
	})
	if err := srv.store.SetRunPauseState(ctx, run.ID, store.PauseStatePaused); err != nil {
		t.Fatal(err)
	}
	if n, warnings := srv.ResumePausedRuns(ctx); n != 1 {
		t.Fatalf("ResumePausedRuns re-dispatched %d, want 1 (warnings: %v)", n, warnings)
	}
	prov.waitForRequests(t, 1) // the first call's queue read is behind us
	if ok, err := reg.Push(ctx, run.ID, steer.Message{Text: "stop waiting"}); !ok || err != nil {
		t.Fatalf("push: %v %v", ok, err)
	}
	if got := newestToolAnswer(prov.waitForRequests(t, 2)[1]); !strings.Contains(got, `"ended_by":"steer"`) {
		t.Errorf("the resumed run's wait answered %q, want ended_by steer", got)
	}
}

// Pausing the runtime ends a wait, so the run parks long before the pause's
// timeout, and the model reads ended_by pause once the runtime resumes.
func TestContextWait_ARuntimePauseParksTheWaitingRun(t *testing.T) {
	srv, prov := waitServer(t)
	mgr := pause.NewManager(srv.store, 15*time.Second)
	srv.SetPauseManager(mgr)
	ctx, cancel := context.WithTimeout(authz.WithMode(context.Background(), authz.ModeCompat), 60*time.Second)
	defer cancel()
	called := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- srv.RunOnce(ctx, runner.RunInput{
			Agent:    "waiter",
			Segments: []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "go"}}}},
		}, runner.RunCallbacks{OnEvent: func(ev providers.Event) {
			if ev.Type == providers.EventToolCall {
				called <- struct{}{}
			}
		}})
	}()
	select {
	case <-called:
	case err := <-done:
		t.Fatalf("the run ended before its wait: %v", err)
	}
	time.Sleep(100 * time.Millisecond) // let the wait block

	// The wait outlasts the pause's timeout: only a wait that ended early
	// leaves the run parked and the pause without a warning.
	start := time.Now()
	res, err := mgr.Pause(ctx, 15*time.Second)
	took := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if res.PausedRunsCount != 1 || len(res.Warnings) != 0 {
		t.Errorf("pause = %+v, want the one run parked and no warning", res)
	}
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" && took > 5*time.Second {
		t.Errorf("the pause took %s of its 15s timeout", took)
	}
	if _, err := mgr.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
	if reqs := prov.requests(); len(reqs) != 2 || !strings.Contains(newestToolAnswer(reqs[1]), `"ended_by":"pause"`) {
		t.Errorf("%d model calls; the wait's answer = %q, want ended_by pause", len(reqs), newestToolAnswer(reqs[len(reqs)-1]))
	}
}
