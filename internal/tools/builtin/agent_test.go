package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// recordingAgentTool is an Agent tool with every runner wired. Each appends its
// arguments to *calls and gives back answer's output and state.
func recordingAgentTool(calls *[][]any, answer residentChildResult) *AgentTool {
	record := func(args ...any) { *calls = append(*calls, args) }
	return &AgentTool{
		Run: func(_ context.Context, name, prompt, defID string) (string, error) {
			record("run", name, prompt, defID)
			return answer.Output, nil
		},
		OpenChild: func(_ context.Context, name, prompt, defID string, ttl, timeoutMs int) (string, string, string, error) {
			record("open", name, prompt, defID, ttl, timeoutMs)
			return answer.ChildRunID, answer.Output, answer.State, nil
		},
		SendChild: func(_ context.Context, id, prompt string, timeoutMs int) (string, string, error) {
			record("send", id, prompt, timeoutMs)
			return answer.Output, answer.State, nil
		},
		PollChild: func(_ context.Context, id string, timeoutMs int) (string, string, error) {
			record("poll", id, timeoutMs)
			return answer.Output, answer.State, nil
		},
		CancelChild: func(_ context.Context, id string) (string, string, error) {
			record("cancel", id)
			return answer.Output, answer.State, nil
		},
		CloseChild: func(_ context.Context, id string) error {
			record("close", id)
			return nil
		},
	}
}

// atAgentDepth is the context of a run that many levels below the top one.
func atAgentDepth(n int) context.Context {
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	for i := 0; i < n; i++ {
		ctx = IncrementAgentDepth(ctx)
	}
	return ctx
}

// def_id pins the sub-run to one agent_defs row. The tool only passes it on;
// the lookup is the HTTP server's runSubAgent's, and tested there.
func TestAgentTool_SpawnPassesTheCallOnAndAnswersTheChildsText(t *testing.T) {
	for _, tc := range []struct{ rule, call, defID string }{
		{"no def_id", `{"name":"cv-adapter","prompt":"Generate CV"}`, ""},
		{"a def_id", `{"name":"cv-adapter","prompt":"Generate CV","def_id":"def_abc"}`, "def_abc"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			var calls [][]any
			a := recordingAgentTool(&calls, residentChildResult{Output: "sub-agent output"})
			res := execDef(t, a, context.Background(), tc.call)
			if res.IsError || res.Text != "sub-agent output" {
				t.Errorf("answer = %+v, want the child's text", res)
			}
			if want := [][]any{{"run", "cv-adapter", "Generate CV", tc.defID}}; !reflect.DeepEqual(calls, want) {
				t.Errorf("runner got %v, want %v", calls, want)
			}
		})
	}
}

// A bad call comes back as an IsError tool_result, so the model can correct
// it, never as a Go error, which would tear down the run. No child starts.
func TestAgentTool_MalformedCallIsRefusedBeforeAnyChildStarts(t *testing.T) {
	tooMany := strings.TrimSuffix(strings.Repeat(`{"name":"x","prompt":"y"},`, MaxParallelSpawns+1), ",")
	for _, tc := range []refusedCall{
		{"not JSON", `{not json`, "invalid input JSON"},
		// "parallel" for "parallel_spawn" must not fall through to a spawn.
		{"an unknown op", `{"op":"parallel","spawns":[{"name":"x","prompt":"y"}]}`, `unknown op "parallel"`},

		{"spawn without a name", `{"prompt":"X"}`, "missing required field: name"},
		{"spawn without a prompt", `{"name":"foo"}`, "missing required field: prompt"},
		// Else the runner answers a confusing "unknown agent".
		{"spawn with a blank name", `{"name":"   ","prompt":"X"}`, "missing required field: name"},
		{"spawn with a spawns array", `{"op":"spawn","name":"x","prompt":"y","spawns":[{"name":"z","prompt":"w"}]}`, "must not carry a 'spawns' array"},

		{"parallel_spawn of nothing", `{"op":"parallel_spawn","spawns":[]}`, "requires a non-empty 'spawns' array"},
		{"parallel_spawn over the ceiling", `{"op":"parallel_spawn","spawns":[` + tooMany + `]}`, "per-call ceiling"},
		{"parallel_spawn with a stray top-level name", `{"op":"parallel_spawn","name":"stray","spawns":[{"name":"x","prompt":"y"}]}`, "must not carry top-level name"},
		// The whole call fails, not just the bad entry.
		{"parallel_spawn with an entry without a name", `{"op":"parallel_spawn","spawns":[{"name":"good","prompt":"x"},{"prompt":"no name"}]}`, "spawns[1]: missing required field: name"},

		{"open without a name", `{"op":"open","prompt":"y"}`, "missing required field: name"},
		{"open without a prompt", `{"op":"open","name":"x"}`, "missing required field: prompt"},
		{"open of an existing child", `{"op":"open","name":"x","prompt":"y","child_run_id":"run_1"}`, "mints a NEW child"},
		{"open with a negative timeout_ms", `{"op":"open","name":"x","prompt":"y","timeout_ms":-1}`, "timeout_ms must be >= 0"},

		{"send without a child_run_id", `{"op":"send","prompt":"y"}`, "missing required field: child_run_id"},
		{"send without a prompt", `{"op":"send","child_run_id":"r"}`, "missing required field: prompt"},
		{"send with a negative timeout_ms", `{"op":"send","child_run_id":"r","prompt":"y","timeout_ms":-1}`, "timeout_ms must be >= 0"},

		{"poll that names no child", `{"op":"poll"}`, "no background children to poll"},
		{"poll with a negative timeout_ms", `{"op":"poll","child_run_id":"r","timeout_ms":-5}`, "timeout_ms must be >= 0"},
		{"cancel without a child_run_id", `{"op":"cancel"}`, "missing required field: child_run_id"},
		{"close without a child_run_id", `{"op":"close"}`, "missing required field: child_run_id"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			var calls [][]any
			a := recordingAgentTool(&calls, residentChildResult{})
			wantRefused(t, execDef(t, a, context.Background(), tc.call), tc.call, tc.mentions)
			if len(calls) != 0 {
				t.Errorf("the refused call reached a runner: %v", calls)
			}
		})
	}
}

// Runner errors propagate to the model as IsError tool_results — the
// parent run continues so the model can decide how to recover (try a
// different sub-agent, fall back, give up gracefully).
func TestAgentTool_RunnerError(t *testing.T) {
	a := &AgentTool{Run: func(context.Context, string, string, string) (string, error) {
		return "", errors.New("provider returned 500")
	}}
	wantRefused(t, execDef(t, a, context.Background(), `{"name":"x","prompt":"y"}`), "a failed child", "provider returned 500")
}

// A sub-agent that ends_turn with no text is rare but possible (made
// only tool calls, then stopped). Surface a hint so the parent's
// model has something concrete to read instead of empty Text.
func TestAgentTool_EmptyOutputHint(t *testing.T) {
	var calls [][]any
	a := recordingAgentTool(&calls, residentChildResult{})
	res := execDef(t, a, context.Background(), `{"name":"silent-agent","prompt":"x"}`)
	if res.IsError {
		t.Errorf("empty output is not an error: %+v", res)
	}
	if !strings.Contains(res.Text, "silent-agent") || !strings.Contains(res.Text, "no final text") {
		t.Errorf("hint should name the agent and explain: %q", res.Text)
	}
}

// The recursion guard fires at the limit, not above it: one level below still
// starts children. parallel_spawn is refused once as a whole, since an envelope
// of refused rows would mislead.
func TestAgentTool_StartsAChildOnlyBelowTheDepthLimit(t *testing.T) {
	for op, call := range map[string]string{
		"spawn":          `{"name":"x","prompt":"y"}`,
		"parallel_spawn": `{"op":"parallel_spawn","spawns":[{"name":"x","prompt":"y"}]}`,
		"open":           `{"op":"open","name":"x","prompt":"y"}`,
	} {
		t.Run(op, func(t *testing.T) {
			var calls [][]any
			a := recordingAgentTool(&calls, residentChildResult{Output: "ok"})
			wantRefused(t, execDef(t, a, atAgentDepth(config.MaxAgentDepthDefault), call), op+" at the limit", "max sub-agent recursion depth")
			if len(calls) != 0 {
				t.Errorf("a child started at the limit: %v", calls)
			}
			res := execDef(t, a, atAgentDepth(config.MaxAgentDepthDefault-1), call)
			if res.IsError || len(calls) != 1 {
				t.Errorf("one below the limit: %d children, answer %+v; want one child", len(calls), res)
			}
		})
	}
}

// A top-level run is depth 0, and each increment adds exactly one.
func TestIncrementAgentDepth_CountsFromZero(t *testing.T) {
	for want := 0; want <= 5; want++ {
		if got := AgentDepth(atAgentDepth(want)); got != want {
			t.Errorf("after %d increments: depth = %d", want, got)
		}
	}
}

// A server that wired no runner for an op says so, instead of accepting a call
// it cannot carry out.
func TestAgentTool_OpWithoutARunnerIsRefused(t *testing.T) {
	onlyRun := &AgentTool{Run: func(context.Context, string, string, string) (string, error) { return "", nil }}
	for _, tc := range []struct {
		op   string
		tool *AgentTool
		call string
		says string
	}{
		{"spawn", &AgentTool{}, `{"name":"x","prompt":"y"}`, "not wired"},
		{"open", onlyRun, `{"op":"open","name":"x","prompt":"y"}`, "op=open (resident sub-agent) is not available"},
		{"send", onlyRun, `{"op":"send","child_run_id":"r","prompt":"y"}`, "op=send (resident sub-agent) is not available"},
		{"poll", onlyRun, `{"op":"poll","child_run_id":"r"}`, "op=poll (resident sub-agent) is not available"},
		{"cancel", onlyRun, `{"op":"cancel","child_run_id":"r"}`, "op=cancel (resident sub-agent) is not available"},
		{"close", onlyRun, `{"op":"close","child_run_id":"r"}`, "op=close (resident sub-agent) is not available"},
	} {
		t.Run(tc.op, func(t *testing.T) {
			wantRefused(t, execDef(t, tc.tool, context.Background(), tc.call), tc.call, tc.says)
		})
	}
}

// ---- v0.11.8 parallel_spawn op tests ----

// parallelRows is the envelope of a parallel_spawn that was carried out.
func parallelRows(t *testing.T, res tools.Result) []ParallelSpawnResult {
	t.Helper()
	if res.IsError {
		t.Fatalf("parallel_spawn: %s", res.Text)
	}
	var env struct {
		Results []ParallelSpawnResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(res.Text), &env); err != nil {
		t.Fatalf("envelope: %v; raw=%s", err, res.Text)
	}
	return env.Results
}

// The rows keep the input's order, each child gets its own def_id, and a child
// that fails is reported in its row, not as an error of the call: the others
// still run and report success.
func TestAgentTool_ParallelSpawn_OneRowPerChildInInputOrder(t *testing.T) {
	a := &AgentTool{Run: func(_ context.Context, name, prompt, defID string) (string, error) {
		if name == "boom" {
			return "", errors.New("backend unreachable")
		}
		return strings.Join([]string{name, prompt, defID}, "|"), nil
	}}
	rows := parallelRows(t, execDef(t, a, context.Background(), `{"op":"parallel_spawn","spawns":[
		{"name":"researcher","prompt":"topic-A","def_id":"def_aaa"},
		{"name":"boom","prompt":"y"},
		{"name":"summarizer","prompt":"X"}]}`))
	if len(rows) != 3 {
		t.Fatalf("rows = %+v, want 3", rows)
	}
	for i, want := range []struct{ agent, output, err string }{
		{"researcher", "researcher|topic-A|def_aaa", ""},
		{"boom", "", "backend unreachable"},
		{"summarizer", "summarizer|X|", ""},
	} {
		r := rows[i]
		if r.Index != i || r.Agent != want.agent || r.Output != want.output || r.Ok != (want.err == "") {
			t.Errorf("row %d = %+v, want agent %q, output %q, ok %v", i, r, want.agent, want.output, want.err == "")
		}
		if (want.err == "") != (r.Error == "") || !strings.Contains(r.Error, want.err) {
			t.Errorf("row %d error = %q, want %q", i, r.Error, want.err)
		}
	}
}

// As many children run at once as the calling agent's cap allows, and no more.
func TestAgentTool_ParallelSpawn_RunsUpToTheCapAtOnce(t *testing.T) {
	for _, tc := range []struct {
		rule   string
		lookup func(context.Context, string) int
		want   int
	}{
		{"the calling agent's own cap", func(_ context.Context, callingAgent string) int {
			if callingAgent == "parent-with-cap" {
				return 2
			}
			return 0
		}, 2},
		{"the default without a lookup", nil, DefaultMaxConcurrentChildren},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			var mu sync.Mutex
			active, peak := 0, 0
			full := make(chan struct{}) // closed once the wanted number run together
			a := &AgentTool{CapLookup: tc.lookup, Run: func(context.Context, string, string, string) (string, error) {
				mu.Lock()
				active++
				if active > peak {
					if peak = active; peak == tc.want {
						close(full)
					}
				}
				mu.Unlock()
				select {
				case <-full:
				case <-time.After(5 * time.Second):
				}
				time.Sleep(10 * time.Millisecond) // room for a child over the cap to start
				mu.Lock()
				active--
				mu.Unlock()
				return "ok", nil
			}}
			// Two more than the cap, or exceeding it could not show.
			spawns := strings.TrimSuffix(strings.Repeat(`{"name":"child","prompt":"a"},`, tc.want+2), ",")
			ctx := tools.WithAgentName(atAgentDepth(0), "parent-with-cap")
			if rows := parallelRows(t, execDef(t, a, ctx, `{"op":"parallel_spawn","spawns":[`+spawns+`]}`)); len(rows) != tc.want+2 {
				t.Errorf("%d rows, want %d", len(rows), tc.want+2)
			}
			if peak != tc.want {
				t.Errorf("at most %d children ran at once, want %d", peak, tc.want)
			}
		})
	}
}

// ---- RFC X Phase 3: parallel_spawn park watcher + spawn ledger ----

// fanoutFakeGate is a tools.PauseGate stub for the parallel_spawn park-watcher
// test. triggerPause closes the current PauseCh (one pause cycle); Park rearms a
// fresh open channel BEFORE blocking (mirrors the real gate's
// fresh-channel-per-resume contract) so the watcher's re-watch select blocks
// rather than spinning on a permanently-closed channel.
type fanoutFakeGate struct {
	mu        sync.Mutex
	ch        chan struct{}
	parkCalls int32
	parked    chan struct{}
	parkOnce  sync.Once
	release   chan struct{}
}

func newFanoutFakeGate() *fanoutFakeGate {
	return &fanoutFakeGate{ch: make(chan struct{}), parked: make(chan struct{}), release: make(chan struct{})}
}

func (g *fanoutFakeGate) PauseRequested() bool { return false }

func (g *fanoutFakeGate) PauseCh() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ch
}

func (g *fanoutFakeGate) triggerPause() {
	g.mu.Lock()
	defer g.mu.Unlock()
	close(g.ch)
}

func (g *fanoutFakeGate) Park(ctx context.Context) error {
	atomic.AddInt32(&g.parkCalls, 1)
	g.parkOnce.Do(func() { close(g.parked) })
	g.mu.Lock()
	g.ch = make(chan struct{}) // rearm so the watcher re-watch blocks
	g.mu.Unlock()
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestAgentTool_ParallelSpawn_ParksParentOnPause: when a pause is declared while
// the fan-out parent is blocked in wg.Wait, the Phase-3 watcher parks the parent
// (gate.Park) WITHOUT disturbing the in-flight child; on resume the fan-out
// completes and the envelope is correct. Fail-before: pre-Phase-3 there was no
// watcher, so the parent never parked mid-tool-call.
func TestAgentTool_ParallelSpawn_ParksParentOnPause(t *testing.T) {
	gate := newFanoutFakeGate()
	childStarted := make(chan struct{})
	childRelease := make(chan struct{})
	var startedOnce sync.Once

	a := &AgentTool{
		RunDetailed: func(_ context.Context, name, _, _ string) (string, map[string]any, string, error) {
			startedOnce.Do(func() { close(childStarted) })
			<-childRelease // simulate a long child still running when the pause hits
			return "child-out-" + name, nil, "run_child_0", nil
		},
	}
	// Run is a thin wrapper so a.runChild prefers RunDetailed.
	a.Run = func(ctx context.Context, name, prompt, defID string) (string, error) {
		out, _, _, err := a.RunDetailed(ctx, name, prompt, defID)
		return out, err
	}

	var emu sync.Mutex
	var events []providers.Event
	emit := func(ev providers.Event) { emu.Lock(); events = append(events, ev); emu.Unlock() }

	ctx := tools.WithPauseGate(authz.WithMode(context.Background(), authz.ModeCompat), gate)
	ctx = tools.WithToolUseID(ctx, "tu_fan")
	ctx = tools.WithEventEmitter(ctx, emit)

	resCh := make(chan tools.Result, 1)
	go func() {
		res, _ := a.Execute(ctx, json.RawMessage(`{"op":"parallel_spawn","spawns":[{"name":"solver","prompt":"p"}]}`))
		resCh <- res
	}()

	<-childStarted      // child is running
	gate.triggerPause() // declare a pause
	select {
	case <-gate.parked:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher never parked the fan-out parent on pause")
	}
	if got := atomic.LoadInt32(&gate.parkCalls); got != 1 {
		t.Fatalf("park called %d times, want exactly 1", got)
	}

	close(childRelease) // child returns → wg.Wait completes → Execute returns via defer
	close(gate.release) // let Park return so the watcher exits + is joined

	var res tools.Result
	select {
	case res = <-resCh:
	case <-time.After(2 * time.Second):
		t.Fatal("Execute did not return after resume (watcher join hung?)")
	}
	if rows := parallelRows(t, res); len(rows) != 1 || !rows[0].Ok || rows[0].Output != "child-out-solver" {
		t.Fatalf("post-resume envelope wrong: %+v", rows)
	}
	// The ledger recorded the completed child (spawn_child_result on the parent).
	emu.Lock()
	defer emu.Unlock()
	var sawResult bool
	for _, ev := range events {
		if ev.Type == providers.EventSpawnChildResult && ev.SpawnChild != nil && ev.SpawnChild.ToolUseID == "tu_fan" {
			sawResult = true
		}
	}
	if !sawResult {
		t.Errorf("expected a spawn_child_result ledger event for tu_fan; got %d events", len(events))
	}
}

// --- RFC BK resident sub-agent ops (open / send / close) ---

// parseResident decodes the JSON envelope open/send/close return.
func parseResident(t *testing.T, res tools.Result) residentChildResult {
	t.Helper()
	if res.IsError {
		t.Fatalf("unexpected error result: %s", res.Text)
	}
	var out residentChildResult
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatalf("envelope not JSON: %q (%v)", res.Text, err)
	}
	return out
}

// Each resident op hands its arguments to its runner and answers with the
// child's id, state and output. A long first turn can come back "running".
func TestAgentTool_ResidentOpPassesTheCallOnAndAnswersTheChildsState(t *testing.T) {
	for _, tc := range []struct {
		call string
		args []any
		want residentChildResult
	}{
		{`{"op":"open","name":"dev/sandbox","prompt":"build it","def_id":"def_x","idle_ttl_seconds":120}`,
			[]any{"open", "dev/sandbox", "build it", "def_x", 120, 0},
			residentChildResult{ChildRunID: "run_child_1", State: "awaiting_input", Output: "first turn output"}},
		{`{"op":"open","name":"x","prompt":"y","timeout_ms":250}`,
			[]any{"open", "x", "y", "", 0, 250},
			residentChildResult{ChildRunID: "run_child_1", State: "running", Output: "partial"}},
		{`{"op":"send","child_run_id":"run_child_1","prompt":"now test it","timeout_ms":5000}`,
			[]any{"send", "run_child_1", "now test it", 5000},
			residentChildResult{ChildRunID: "run_child_1", State: "awaiting_input", Output: "turn 2 output"}},
		{`{"op":"poll","child_run_id":"run_child_1","timeout_ms":2000}`,
			[]any{"poll", "run_child_1", 2000},
			residentChildResult{ChildRunID: "run_child_1", State: "running", Output: "partial so far"}},
		{`{"op":"cancel","child_run_id":"run_child_1"}`,
			[]any{"cancel", "run_child_1"},
			residentChildResult{ChildRunID: "run_child_1", State: "awaiting_input", Output: "stopped mid-turn"}},
		{`{"op":"close","child_run_id":"run_child_1"}`,
			[]any{"close", "run_child_1"},
			residentChildResult{ChildRunID: "run_child_1", State: "closed"}},
	} {
		t.Run(tc.call, func(t *testing.T) {
			var calls [][]any
			a := recordingAgentTool(&calls, tc.want)
			if got := parseResident(t, execDef(t, a, context.Background(), tc.call)); got != tc.want {
				t.Errorf("answer = %+v, want %+v", got, tc.want)
			}
			if !reflect.DeepEqual(calls, [][]any{tc.args}) {
				t.Errorf("runner got %v, want %v", calls, tc.args)
			}
		})
	}
}

// Every parallel_spawn row names the child's run — the failed one included,
// since a failure is exactly when the parent wants to look the run up — and a
// row with no run (the runner never created one) carries no run_id key.
func TestAgentTool_ParallelSpawn_EnvelopeRowsCarryTheChildRunID(t *testing.T) {
	a := &AgentTool{
		Run: func(context.Context, string, string, string) (string, error) { return "", nil },
		RunDetailed: func(_ context.Context, name, prompt, _ string) (string, map[string]any, string, error) {
			switch prompt {
			case "fail":
				return "", nil, "r_failed", errors.New("child failed")
			case "unresolved":
				return "", nil, "", errors.New("unknown sub-agent")
			}
			return "ok", nil, "r_" + name, nil
		},
	}
	res, _ := a.Execute(context.Background(), json.RawMessage(`{"op":"parallel_spawn","spawns":[
		{"name":"one","prompt":"go"},{"name":"two","prompt":"fail"},{"name":"three","prompt":"unresolved"}]}`))
	if res.IsError {
		t.Fatalf("parallel_spawn: %s", res.Text)
	}
	var env struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal([]byte(res.Text), &env); err != nil {
		t.Fatalf("envelope: %v; raw=%s", err, res.Text)
	}
	if got := env.Results[0]["run_id"]; got != "r_one" {
		t.Errorf("ok row run_id = %v, want r_one; raw=%s", got, res.Text)
	}
	if got := env.Results[1]["run_id"]; got != "r_failed" {
		t.Errorf("failed row run_id = %v, want r_failed; raw=%s", got, res.Text)
	}
	if _, has := env.Results[2]["run_id"]; has {
		t.Errorf("a row with no run carries run_id: %s", res.Text)
	}
}
