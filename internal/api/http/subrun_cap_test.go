package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// slowTool is a tool call that computes for a while beside an Agent call.
type slowTool struct{ d time.Duration }

func (slowTool) Name() string                 { return "Slow" }
func (slowTool) Description() string          { return "computes" }
func (slowTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (s slowTool) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	select {
	case <-time.After(s.d):
	case <-ctx.Done():
	}
	return tools.Result{Text: "slow done"}, nil
}

// funcTool is the Slow tool with a body of the test's own.
type funcTool struct {
	slowTool
	name string
	run  func(context.Context) error
}

func (f *funcTool) Name() string { return f.name }
func (f *funcTool) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	return tools.Result{Text: "ran"}, f.run(ctx)
}

func agentAnd(others ...providers.ToolUse) []providers.Event {
	var evs []providers.Event
	for _, tu := range others {
		evs = append(evs, providers.Event{Type: providers.EventToolCall, ToolUse: &tu})
	}
	return append(evs, providers.Event{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}})
}

func use(id, name, input string) providers.ToolUse {
	return providers.ToolUse{ID: id, Name: name, Input: json.RawMessage(input)}
}

// subCapServer serves a top agent that starts mids, which start leaves. The
// leaves' and mids' model calls are metered on a provider of their own, so the
// peak is what the sub-run cap let work at once.
func subCapServer(t *testing.T, limit int, mid [][]providers.Event, top [][]providers.Event) (*Server, *httptest.Server, *flightMeter) {
	t.Helper()
	return subCapServerWith(t, limit, mid, top, slowTool{d: 60 * time.Millisecond})
}

func subCapServerWith(t *testing.T, limit int, mid [][]providers.Event, top [][]providers.Event, slow tools.Tool) (*Server, *httptest.Server, *flightMeter) {
	t.Helper()
	meter := &flightMeter{}
	sub := &meteredProvider{meter: meter, delay: 15 * time.Millisecond,
		scripts:  map[string][][]providers.Event{"mid-m": mid},
		fallback: map[string][]providers.Event{"leaf-m": textThenDone("leaf ok"), "mid-m": textThenDone("mid ok")}}
	lead := &meteredProvider{meter: &flightMeter{}, scripts: map[string][][]providers.Event{"top-m": top}}
	cfg := makeBaseConfig()
	cfg.Concurrency.MaxConcurrentSubRuns = limit
	cfg.Agents = map[string]config.AgentDef{
		"top":  {Provider: "T", Model: "top-m", Tools: []string{"Agent"}, MaxConcurrentChildren: 8},
		"mid":  {Provider: "S", Model: "mid-m", Tools: []string{"Agent", "Slow", "TeamDef"}, MaxConcurrentChildren: 8},
		"leaf": {Provider: "S", Model: "leaf-m", Tools: []string{}},
	}
	srv, _ := lanedServer(t, cfg, nil, map[string]providers.Provider{"T": lead, "S": sub}, slow)
	srv.SetSteerRegistry(steer.NewRegistry(0)) // a resident child parks on it
	td := &builtin.TeamDef{Store: srv.store}
	srv.tools = append(srv.tools, td)
	srv.SetTeamDefTool(td)
	seedTenantTeam(t, srv.store, "", "pair", strings.ReplaceAll(pollWalkTeam, `"worker"`, `"leaf"`))
	ts := memoryServer(t, srv.Mux())
	t.Cleanup(func() { cancelAllRuns(srv) })
	return srv, ts, meter
}

func finishes(t *testing.T, ts *httptest.Server, agentID string) string {
	t.Helper()
	got := make(chan string, 1)
	go func() { got <- postLaneRun(t, ts, laneRunBody("top", agentID)) }()
	select {
	case body := <-got:
		return body
	case <-time.After(20 * time.Second):
		t.Fatal("the tree never finished: a parent keeps the slot its child waits for")
		return ""
	}
}

func subRunsIdle(t *testing.T, s *Server) {
	t.Helper()
	if st := s.subRuns.Stats(); st.Active != 0 || st.Queued != 0 || st.Lent != 0 {
		t.Errorf("sub-run slots left over: %+v", st)
	}
}

// Every way a sub-agent waits for a child of its own finishes with one sub-run
// slot for the whole tree, and never more than one sub-agent computes.
func TestSubRunCap_ThreeLevelsFinishWithOneSlot(t *testing.T) {
	for name, mid := range map[string][][]providers.Event{
		"spawn":          {agentCall("m1", `{"op":"spawn","name":"leaf","prompt":"x"}`), answer("mid ok")},
		"parallel_spawn": {agentCall("m1", fanoutInput("leaf", 3)), answer("mid ok")},
		"beside another tool": {agentAnd(use("m1", "Agent", fanoutInput("leaf", 2)), use("m2", "Slow", `{}`)),
			answer("mid ok")},
		"background, polled": {agentCall("m1", `{"op":"parallel_spawn","mode":"poll","spawns":[{"name":"leaf","prompt":"x"},{"name":"leaf","prompt":"y"}]}`),
			agentCall("m2", `{"op":"poll","wait":"all"}`), answer("mid ok")},
		"background, parked on": {agentCall("m1", `{"op":"spawn","mode":"poll","name":"leaf","prompt":"x"}`),
			answer("waiting"), agentCall("m2", `{"op":"poll"}`), answer("mid ok")},
		"team": {toolThenDone("m1", "TeamDef", `{"op":"run","name":"pair","input":"x"}`), answer("mid ok")},
		"team, in background": {toolThenDone("m1", "TeamDef", `{"op":"run","name":"pair","input":"x","mode":"poll"}`), answer("waiting"),
			toolThenDone("m2", "TeamDef", `{"op":"poll"}`), answer("mid ok")},
		"resident": {agentCall("m1", `{"op":"open","name":"leaf","prompt":"x"}`), answer("mid ok")},
	} {
		t.Run(name, func(t *testing.T) {
			srv, ts, meter := subCapServer(t, 1, mid,
				[][]providers.Event{agentCall("t1", `{"op":"spawn","name":"mid","prompt":"go"}`), answer("top ok")})
			body := finishes(t, ts, "tree")
			if !strings.Contains(body, "top ok") || strings.Contains(body, `"is_error":true`) {
				t.Fatalf("the tree did not finish cleanly:\n%s", body)
			}
			if peak := meter.peakInFlight(); peak != 1 {
				t.Errorf("%d sub-agents called their model at once under a cap of 1", peak)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.WaitDetached(ctx)
			subRunsIdle(t, srv)
			mids, _ := srv.store.ListRunsByParentAgentID(context.Background(), "tree")
			if len(mids) != 1 {
				t.Fatalf("%d mid runs", len(mids))
			}
			if leaves, _ := srv.store.ListRunsByParentAgentID(context.Background(), mids[0].AgentID); len(leaves) == 0 {
				evs, _ := srv.store.GetRunEventsSince(context.Background(), mids[0].ID, 0, 500)
				for _, ev := range evs {
					t.Logf("%s %s", ev.Type, ev.Payload)
				}
				t.Error("mid started no leaf")
			}
		})
	}
}

// Over the cap sub-agents wait and are told why; none is refused, and the time
// waited is not taken from their timeout_ms.
func TestSubRunCap_ExcessWaitsAndTheTimeoutDoesNotRun(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		const children = 8
		spawns := make([]string, children)
		for i := range spawns {
			spawns[i] = fmt.Sprintf(`{"name":"leaf","prompt":"%d","timeout_ms":600}`, i)
		}
		srv, ts, meter := subCapServer(t, 1, nil, [][]providers.Event{
			agentCall("t1", `{"op":"parallel_spawn","spawns":[`+strings.Join(spawns, ",")+`]}`), answer("top ok")})
		holder := &concurrency.RunSlot{}
		endHolder := srv.subRuns.StartSubRun(holder, "other", "u")
		if err := holder.Reclaim(t.Context()); err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(900 * time.Millisecond) // longer than any child's timeout_ms
			endHolder()
		}()
		if body := finishes(t, ts, "fan"); !strings.Contains(body, "top ok") {
			t.Fatalf("not finished:\n%s", body)
		}
		if peak := meter.peakInFlight(); peak != 1 {
			t.Errorf("%d at once under a cap of 1", peak)
		}
		runs, err := srv.store.ListRunsByParentAgentID(context.Background(), "fan")
		if err != nil || len(runs) != children {
			t.Fatalf("%d children, %v", len(runs), err)
		}
		queued := 0
		for _, r := range runs {
			if r.Status != store.RunCompleted {
				t.Errorf("child %s ended %s: %s", r.ID, r.Status, r.ErrorMsg)
			}
			evs, err := srv.store.GetRunEventsSince(context.Background(), r.ID, 0, 500)
			if err != nil {
				t.Fatal(err)
			}
			for _, ev := range evs {
				if strings.Contains(string(ev.Payload), `"reason":"sub_run_cap"`) {
					queued++
				}
			}
		}
		if queued < children-1 {
			t.Errorf("%d of %d children say they waited for a sub-run slot", queued, children)
		}
		subRunsIdle(t, srv)
	})
}

// With no cap a sub-agent holds no slot of its own.
func TestSubRunCap_OffCountsNothing(t *testing.T) {
	srv, _, _ := subCapServer(t, 0, nil, nil)
	ctx, _ := srv.withSubRunSlot(context.Background(), store.RunIdentity{}, func() {})
	if concurrency.RunSlotFrom(ctx) != nil {
		t.Error("a sub-run slot without a cap")
	}
}

// A sub-agent cancelled while it waits for its slot ends, and leaves nothing.
func TestSubRunCap_CancelledWhileWaiting(t *testing.T) {
	srv, ts, _ := subCapServer(t, 1, nil, [][]providers.Event{
		agentCall("t1", `{"op":"spawn","name":"leaf","prompt":"x"}`), answer("top ok")})
	holder := &concurrency.RunSlot{}
	endHolder := srv.subRuns.StartSubRun(holder, "other", "u")
	_ = holder.Reclaim(t.Context())
	go func() {
		for srv.subRuns.Stats().Queued == 0 {
			time.Sleep(5 * time.Millisecond)
		}
		for _, e := range srv.cancelReg.ListAll() {
			if e.ParentAgentID != "" {
				srv.cancelReg.Cancel(e.AgentID, "test")
			}
		}
	}()
	if body := finishes(t, ts, "cancelled"); !strings.Contains(body, "top ok") {
		t.Fatalf("the parent did not go on:\n%s", body)
	}
	endHolder()
	subRunsIdle(t, srv)
}

// A tool that starts a child without saying that it waits for it does not
// block the tree either.
func TestSubRunCap_ATeamStartedByAnotherToolFinishes(t *testing.T) {
	var srv *Server
	nest := funcTool{name: "Slow", run: func(ctx context.Context) error {
		_, err := srv.runTeamMember(ctx, "leaf", teamrun.Prompt{Input: "x"}, "")
		return err
	}}
	var ts *httptest.Server
	srv, ts, _ = subCapServerWith(t, 1, [][]providers.Event{agentAnd(use("m1", "Slow", `{}`)), answer("mid ok")},
		[][]providers.Event{agentCall("t1", `{"op":"spawn","name":"mid","prompt":"go"}`), answer("top ok")}, &nest)
	if body := finishes(t, ts, "nest"); !strings.Contains(body, "top ok") {
		t.Fatalf("not finished:\n%s", body)
	}
	subRunsIdle(t, srv)
}

// A resumed run cancelled while it waits for a slot is recorded cancelled.
func TestResume_CancelledWhileItWaitsForASlotIsCancelled(t *testing.T) {
	prov := &blockingProvider{started: make(chan struct{}, 1)}
	cfg := resumeTreeConfig("stub", "", "")
	cfg.Concurrency.MaxConcurrentSubRuns = 1
	srv, _ := makeServer(t, prov, cfg)
	holder := &concurrency.RunSlot{}
	defer srv.subRuns.StartSubRun(holder, "other", "u")()
	_ = holder.Reclaim(t.Context())
	root := createTreeRun(t, srv, store.RunIdentity{AgentID: "a_root"})
	child := createTreeRun(t, srv, store.RunIdentity{AgentID: "a_child", ParentAgentID: "a_root", ParentRunID: root.ID})
	pauseMidTurn(t, srv, child)
	t.Cleanup(func() { cancelAllRuns(srv) })
	if n, warnings := srv.ResumePausedRuns(context.Background()); n != 1 {
		t.Fatalf("resumed %d: %v", n, warnings)
	}
	waitFor(t, "the child to wait for a slot", func() bool { return srv.subRuns.Stats().Queued == 1 })
	srv.cancelReg.Cancel("a_child", "operator stop")
	if got := waitRunStatus(t, srv.store, child.ID, store.RunCancelled); got.StopReason != "operator stop" {
		t.Errorf("stop reason %q", got.StopReason)
	}
}
