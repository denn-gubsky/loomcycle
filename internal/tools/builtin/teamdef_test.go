package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

type admitMarkerKey struct{}

// A minimal valid team graph: entry state runs an agent, then a success edge
// to a terminal state. Validates cleanly (entry resolves, unique states, valid
// handlers, well-formed transition, terminal has no outbound, all reachable).
const validTeamGraph = `{
  "entry": "review",
  "states": [
    {"state": "review", "handler": {"kind": "agent", "agent": "reviewer"}},
    {"state": "done", "handler": {"kind": "terminal"}}
  ],
  "transitions": [
    {"from": "review", "to": "done", "on": "success"}
  ]
}`

// teamDefFixture builds a TeamDef tool over in-memory SQLite. The ctx carries a
// RunIdentity (shared "" tenant) so create/get/list/promote/retire resolve
// against the same tenant.
func teamDefFixture(t *testing.T) (*TeamDef, context.Context, func()) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	tool := &TeamDef{
		Store:               s,
		MaxDefinitionBytes:  131072,
		MaxDescriptionBytes: 8192,
	}
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_test"})
	return tool, ctx, func() { _ = s.Close() }
}

func createTeam(t *testing.T, tool *TeamDef, ctx context.Context, name, overlay string) map[string]any {
	t.Helper()
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"`+name+`","overlay":`+overlay+`}`))
	if res.IsError {
		t.Fatalf("create %q: %s", name, res.Text)
	}
	return decodeResult(t, res.Text)
}

func TestTeamDefTool_Run_LinearTeam(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()

	var spawned []string
	tool.Spawn = textSpawn(func(_ context.Context, agent string, p teamrun.Prompt, defID string) (string, error) {
		// Stand in for the SERVER, which substitutes data slots after placeholder
		// expansion. A threaded node's Input is the {{thread.output}} marker, so a
		// spawner reading Input raw sees the marker rather than the agent's input.
		input := p.Input
		for marker, content := range p.DataSlots {
			input = strings.ReplaceAll(input, marker, content)
		}

		spawned = append(spawned, agent)
		return agent + "(" + input + ")", nil
	})

	createTeam(t, tool, ctx, "run-linear", `{
	  "entry":"a",
	  "states":[
	    {"state":"a","handler":{"kind":"agent","agent":"agent-a"}},
	    {"state":"b","handler":{"kind":"agent","agent":"agent-b"}},
	    {"state":"done","handler":{"kind":"terminal"}}
	  ],
	  "transitions":[
	    {"from":"a","to":"b","on":"success"},
	    {"from":"b","to":"done","on":"success"}
	  ]}`)

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"run-linear","input":"seed"}`))
	if res.IsError {
		t.Fatalf("run: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["status"] != "completed" {
		t.Errorf("status = %v, want completed", out["status"])
	}
	if out["final_state"] != "done" {
		t.Errorf("final_state = %v, want done", out["final_state"])
	}
	if out["final_output"] != "agent-b(agent-a(seed))" {
		t.Errorf("final_output = %v, want agent-b(agent-a(seed)) (threaded)", out["final_output"])
	}
	if len(spawned) != 2 || spawned[0] != "agent-a" || spawned[1] != "agent-b" {
		t.Errorf("spawned %v, want [agent-a agent-b]", spawned)
	}
	if steps, _ := out["steps"].([]any); len(steps) != 2 {
		t.Errorf("steps len = %d, want 2", len(steps))
	}
}

func TestTeamDefTool_Run_AdmitRefusalAbortsBeforeSpawn(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()

	spawnCalled := false
	tool.Spawn = textSpawn(func(_ context.Context, agent string, p teamrun.Prompt, defID string) (string, error) {

		spawnCalled = true
		return "ok", nil
	})
	// Admit refuses (e.g. token budget exceeded / too deep) → the walk must not
	// start and no agent may be spawned.
	tool.Admit = func(c context.Context) (context.Context, error) {
		return nil, errors.New("token budget exceeded: tenant acme over hard ceiling")
	}
	createTeam(t, tool, ctx, "admit-refuse", `{
	  "entry":"a",
	  "states":[
	    {"state":"a","handler":{"kind":"agent","agent":"agent-a"}},
	    {"state":"done","handler":{"kind":"terminal"}}
	  ],
	  "transitions":[{"from":"a","to":"done","on":"success"}]}`)

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"admit-refuse","input":"x"}`))
	if !res.IsError || !strings.Contains(res.Text, "token budget exceeded") {
		t.Fatalf("admission refusal should abort the run; got %q (isErr=%v)", res.Text, res.IsError)
	}
	if spawnCalled {
		t.Errorf("no agent may be spawned when admission refuses")
	}
}

func TestTeamDefTool_Run_AdmittedCtxFlowsToSpawn(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()

	// Admit enriches the ctx; the Spawn closure must run under THAT ctx (proving
	// the operator-key restriction / depth increment the real Admit stamps reach
	// every spawned agent).
	tool.Admit = func(c context.Context) (context.Context, error) {
		return context.WithValue(c, admitMarkerKey{}, "admitted"), nil
	}
	sawMarker := false
	tool.Spawn = textSpawn(func(c context.Context, agent string, p teamrun.Prompt, defID string) (string, error) {

		if c.Value(admitMarkerKey{}) == "admitted" {
			sawMarker = true
		}
		return "ok", nil
	})
	createTeam(t, tool, ctx, "admit-ctx", `{
	  "entry":"a",
	  "states":[
	    {"state":"a","handler":{"kind":"agent","agent":"agent-a"}},
	    {"state":"done","handler":{"kind":"terminal"}}
	  ],
	  "transitions":[{"from":"a","to":"done","on":"success"}]}`)

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"admit-ctx","input":"x"}`))
	if res.IsError {
		t.Fatalf("run: %s", res.Text)
	}
	if !sawMarker {
		t.Errorf("spawn did not run under the admitted ctx")
	}
}

func TestTeamDefTool_Run_NotConfigured(t *testing.T) {
	tool, ctx, done := teamDefFixture(t) // fixture leaves Spawn nil
	defer done()
	createTeam(t, tool, ctx, "run-nocfg", `{
	  "entry":"a",
	  "states":[{"state":"a","handler":{"kind":"terminal"}}]}`)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"run-nocfg","input":"x"}`))
	if !res.IsError || !strings.Contains(res.Text, "not configured for execution") {
		t.Fatalf("run without a wired runner should error; got %q (isErr=%v)", res.Text, res.IsError)
	}
}

func TestTeamDefTool_Run_IterationCap(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	tool.Spawn = textSpawn(func(_ context.Context, agent string, p teamrun.Prompt, defID string) (string, error) {
		return "ok", nil
	})

	// a ⇄ b ping-pong on success (no terminal reachable) → the walk never
	// converges and the per-state cap must fire.
	createTeam(t, tool, ctx, "run-loop", `{
	  "entry":"a",
	  "max_iterations":2,
	  "states":[
	    {"state":"a","handler":{"kind":"agent","agent":"a"}},
	    {"state":"b","handler":{"kind":"agent","agent":"b"}}
	  ],
	  "transitions":[
	    {"from":"a","to":"b","on":"success"},
	    {"from":"b","to":"a","on":"success"}
	  ]}`)

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"run-loop","input":"x"}`))
	if res.IsError {
		t.Fatalf("iteration cap should be a reported outcome, not a tool error: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["status"] != "iteration_cap" {
		t.Errorf("status = %v, want iteration_cap", out["status"])
	}
	if out["capped_state"] != "a" {
		t.Errorf("capped_state = %v, want a (entry entered first each cycle)", out["capped_state"])
	}
}

// A used-up transition is an outcome of its own, and a declared route shows in
// the trace as what a limit decided.
func TestTeamDefTool_Run_UsedUpTransitionIsReported(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	tool.Spawn = textSpawn(func(_ context.Context, agent string, _ teamrun.Prompt, _ string) (string, error) {
		return agent + " done", nil
	})
	graph := func(route string) string {
		return `{"entry":"a","states":[
		 {"state":"a","handler":{"kind":"agent","agent":"a"}},{"state":"b","handler":{"kind":"agent","agent":"b"}},
		 {"state":"end","handler":{"kind":"terminal"}}],
		 "transitions":[{"from":"a","to":"b","on":"success"},{"from":"a","to":"end","on":"pushback:stop"},
		 {"from":"b","to":"a","on":"success","max_takes":1` + route + `}]}`
	}
	run := func(name, route string) map[string]any {
		createTeam(t, tool, ctx, name, graph(route))
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"`+name+`","input":"x"}`))
		if res.IsError {
			t.Fatalf("%s: %s", name, res.Text)
		}
		return decodeResult(t, res.Text)
	}
	out := run("limited", "")
	if out["status"] != "transition_cap" || out["capped_state"] != "b" || out["capped_transition"] != "success" ||
		out["max_takes"] != 1.0 || out["take_count"] != 2.0 {
		t.Errorf("answer = %v, want transition_cap for b's success at 1", out)
	}
	out = run("routed", `,"on_exhausted":"end"`)
	steps := out["steps"].([]any)
	last := steps[len(steps)-1].(map[string]any)
	if out["status"] != "completed" || out["final_state"] != "end" || last["limit"] != "transition" || last["next"] != "end" {
		t.Errorf("answer = %v, want completed at end, the last step sent there by a limit", out)
	}
	if first := steps[0].(map[string]any); first["limit"] != nil {
		t.Errorf("an ordinary step carries limit: %v", first)
	}
}

func TestTeamDefTool_Run_UnknownTeam(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	tool.Spawn = textSpawn(func(_ context.Context, agent string, p teamrun.Prompt, defID string) (string, error) {
		return "", nil
	})
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"ghost","input":"x"}`))
	if !res.IsError || !strings.Contains(res.Text, "not found") {
		t.Fatalf("unknown team should be not-found; got %q (isErr=%v)", res.Text, res.IsError)
	}
}

func TestTeamDefTool_Run_ParallelFanOutConsolidates(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	// x/y fan out concurrently; the consolidator c reads their results and
	// selects the success edge via the signal convention.
	tool.Spawn = textSpawn(func(_ context.Context, agent string, p teamrun.Prompt, defID string) (string, error) {

		if agent == "c" {
			return "signal: success", nil
		}
		return agent + "-out", nil
	})
	createTeam(t, tool, ctx, "run-parallel", `{
	  "entry":"fan",
	  "states":[
	    {"state":"fan","handler":{"kind":"parallel","agents":["x","y"],"consolidator":"c"}},
	    {"state":"end","handler":{"kind":"terminal"}}
	  ],
	  "transitions":[{"from":"fan","to":"end","on":"success"}]}`)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"run-parallel","input":"x"}`))
	if res.IsError {
		t.Fatalf("parallel op=run should execute; got error %q", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["status"] != "completed" {
		t.Errorf("status = %v, want completed", out["status"])
	}
	if out["final_state"] != "end" {
		t.Errorf("final_state = %v, want end", out["final_state"])
	}
}

func TestTeamDefTool_RenderDiagram(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()

	createTeam(t, tool, ctx, "rd-team", `{
	  "entry":"implementation",
	  "states":[
	    {"state":"implementation","handler":{"kind":"agent","agent":"code-guru"}},
	    {"state":"review","handler":{"kind":"parallel","agents":["sec-rev","code-rev"],"wait":"all","consolidator":"rev-consol"}},
	    {"state":"pr","handler":{"kind":"terminal"}}
	  ],
	  "transitions":[
	    {"from":"implementation","to":"review","on":"success"},
	    {"from":"review","to":"pr","on":"success"},
	    {"from":"review","to":"implementation","on":"pushback:code-fix"}
	  ]}`)

	// Render the active version by name, highlighting the current state.
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"render_diagram","name":"rd-team","highlight_state":"review"}`))
	if res.IsError {
		t.Fatalf("render_diagram: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["format"] != "mermaid" {
		t.Errorf("format = %v, want mermaid", out["format"])
	}
	diagram, _ := out["diagram"].(string)
	for _, want := range []string{"stateDiagram-v2", "[*] --> implementation", "note right of review", "classDef c", "class review c", "_hl"} {
		if !strings.Contains(diagram, want) {
			t.Errorf("diagram missing %q\n---\n%s", want, diagram)
		}
	}

	// d2 is deferred → clear error.
	if res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"render_diagram","name":"rd-team","format":"d2"}`)); !res.IsError || !strings.Contains(res.Text, "d2") {
		t.Errorf("format=d2 should error as deferred; got %q (isErr=%v)", res.Text, res.IsError)
	}

	// Unknown team → not found (no leak).
	if res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"render_diagram","name":"ghost"}`)); !res.IsError || !strings.Contains(res.Text, "not found") {
		t.Errorf("unknown team should be not-found; got %q (isErr=%v)", res.Text, res.IsError)
	}
}

// op=delete hard-removes a whole team by name (all versions + active pointer),
// scoped to the caller's tenant; a missing team is a not-found error.
func TestTeamDefTool_Delete(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()

	createTeam(t, tool, ctx, "del-team", `{
	  "entry":"a",
	  "states":[{"state":"a","handler":{"kind":"agent","agent":"x"}},{"state":"b","handler":{"kind":"terminal"}}],
	  "transitions":[{"from":"a","to":"b","on":"success"}]}`)

	// It renders (active) before the delete.
	if r, _ := tool.Execute(ctx, json.RawMessage(`{"op":"render_diagram","name":"del-team"}`)); r.IsError {
		t.Fatalf("pre-delete render: %s", r.Text)
	}

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"delete","name":"del-team"}`))
	if res.IsError {
		t.Fatalf("delete: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["deleted"] != true {
		t.Errorf("deleted = %v, want true", out["deleted"])
	}

	// Gone: rendering the active version is now not-found.
	if r, _ := tool.Execute(ctx, json.RawMessage(`{"op":"render_diagram","name":"del-team"}`)); !r.IsError || !strings.Contains(r.Text, "not found") {
		t.Errorf("after delete, render should be not-found; got %q (isErr=%v)", r.Text, r.IsError)
	}

	// Deleting a missing team → not-found error (no leak, no panic).
	if r, _ := tool.Execute(ctx, json.RawMessage(`{"op":"delete","name":"ghost"}`)); !r.IsError || !strings.Contains(r.Text, "not found") {
		t.Errorf("delete missing should be not-found; got %q (isErr=%v)", r.Text, r.IsError)
	}
}

// Dry-run preview: render_diagram with an inline overlay renders (and
// syntax-checks) an UNSAVED graph without persisting anything — this backs the
// Web UI editor's "refresh diagram" preview.
func TestTeamDefTool_RenderDiagram_InlineOverlayDryRun(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()

	overlay := `{
	  "entry":"draft",
	  "states":[
	    {"state":"draft","handler":{"kind":"agent","agent":"writer"}},
	    {"state":"done","handler":{"kind":"terminal"}}
	  ],
	  "transitions":[{"from":"draft","to":"done","on":"success"}]}`

	// Render the unsaved overlay directly — no create first.
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"render_diagram","name":"preview-team","overlay":`+overlay+`}`))
	if res.IsError {
		t.Fatalf("dry-run render_diagram: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["preview"] != true {
		t.Errorf("preview flag = %v, want true", out["preview"])
	}
	if out["def_id"] != "" {
		t.Errorf("def_id = %q, want empty (dry-run persists nothing)", out["def_id"])
	}
	if d, _ := out["diagram"].(string); !strings.Contains(d, "[*] --> draft") {
		t.Errorf("dry-run diagram missing entry edge:\n%s", d)
	}

	// It persisted NOTHING — rendering the same name (no overlay) is still not-found.
	if r, _ := tool.Execute(ctx, json.RawMessage(`{"op":"render_diagram","name":"preview-team"}`)); !r.IsError || !strings.Contains(r.Text, "not found") {
		t.Errorf("dry-run must not persist; got %q (isErr=%v)", r.Text, r.IsError)
	}

	// The syntax check runs exactly like create: an invalid graph (dangling
	// transition to a non-existent state) is refused, no diagram returned.
	bad := `{"op":"render_diagram","name":"bad","overlay":{"entry":"a","states":[{"state":"a","handler":{"kind":"agent","agent":"x"}},{"state":"b","handler":{"kind":"terminal"}}],"transitions":[{"from":"a","to":"ghost","on":"success"}]}}`
	if r, _ := tool.Execute(ctx, json.RawMessage(bad)); !r.IsError {
		t.Errorf("invalid overlay should fail the syntax check; got %q", r.Text)
	}
}

func TestTeamDefTool_CreateValidGraphPersists(t *testing.T) {
	tool, ctx, cleanup := teamDefFixture(t)
	defer cleanup()

	out := createTeam(t, tool, ctx, "review-team", validTeamGraph)
	if out["name"] != "review-team" {
		t.Errorf("name = %v, want review-team", out["name"])
	}
	if out["version"].(float64) != 1 {
		t.Errorf("version = %v, want 1", out["version"])
	}
	if out["promoted"].(bool) != true {
		t.Errorf("create default promote = false; want true")
	}
	sha, _ := out["content_sha256"].(string)
	if !strings.HasPrefix(sha, "sha256:") {
		t.Errorf("content_sha256 = %q, want sha256:-prefixed", sha)
	}
}

// TestTeamDefTool_CreateInvalidGraphRefusedPersistsNothing pins the RFC AP
// validate-before-write invariant: an invalid graph is refused AND nothing is
// stored (fail-before: drop the teamgraph.Validate call in execCreate and the
// dangling-transition graph persists, so list would return 1 version).
func TestTeamDefTool_CreateInvalidGraphRefusedPersistsNothing(t *testing.T) {
	tool, ctx, cleanup := teamDefFixture(t)
	defer cleanup()

	// A dangling transition (to a non-existent state).
	dangling := `{
      "entry": "review",
      "states": [{"state": "review", "handler": {"kind": "agent", "agent": "reviewer"}}],
      "transitions": [{"from": "review", "to": "ghost", "on": "success"}]
    }`
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"bad-team","overlay":`+dangling+`}`))
	if !res.IsError {
		t.Fatalf("dangling-transition graph should refuse; got %s", res.Text)
	}
	if !strings.Contains(res.Text, "does not resolve to a state") {
		t.Errorf("refusal should name the validation failure; got %s", res.Text)
	}

	// A parallel handler missing its consolidator.
	noConsolidator := `{
      "entry": "fan",
      "states": [
        {"state": "fan", "handler": {"kind": "parallel", "agents": ["a","b"]}},
        {"state": "done", "handler": {"kind": "terminal"}}
      ],
      "transitions": [{"from": "fan", "to": "done", "on": "success"}]
    }`
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"bad-team","overlay":`+noConsolidator+`}`))
	if !res.IsError {
		t.Fatalf("parallel-without-consolidator should refuse; got %s", res.Text)
	}
	if !strings.Contains(res.Text, "consolidator") {
		t.Errorf("refusal should mention the missing consolidator; got %s", res.Text)
	}

	// Nothing persisted for the refused name.
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"list","name":"bad-team"}`))
	if res.IsError {
		t.Fatalf("list: %s", res.Text)
	}
	versions := decodeResult(t, res.Text)["versions"].([]any)
	if len(versions) != 0 {
		t.Errorf("refused creates persisted %d versions; want 0", len(versions))
	}
}

// TestTeamDefTool_ForkColoursOnlyKeepsHash: a fork applying only a `colors`
// overlay produces a new version whose content_sha256 EQUALS the parent's,
// because colours are excluded from the content hash (teamgraph.Sign).
func TestTeamDefTool_ForkColoursOnlyKeepsHash(t *testing.T) {
	tool, ctx, cleanup := teamDefFixture(t)
	defer cleanup()

	parent := createTeam(t, tool, ctx, "colour-team", validTeamGraph)
	parentSHA := parent["content_sha256"].(string)

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"colour-team","overlay":{"colors":{"states":{"review":"#eeeeee"}}}}`))
	if res.IsError {
		t.Fatalf("colours-only fork: %s", res.Text)
	}
	fork := decodeResult(t, res.Text)
	if fork["version"].(float64) != 2 {
		t.Errorf("fork version = %v, want 2", fork["version"])
	}
	if fork["content_sha256"].(string) != parentSHA {
		t.Errorf("colours-only fork changed the hash: got %s, want %s (parent)", fork["content_sha256"], parentSHA)
	}
	// The colours DID land in the persisted definition.
	defBytes, err := json.Marshal(fork["definition"])
	if err != nil {
		t.Fatalf("marshal fork definition: %v", err)
	}
	if !strings.Contains(string(defBytes), "#eeeeee") {
		t.Errorf("fork definition missing the overlay colours: %v", fork["definition"])
	}
}

// TestTeamDefTool_ForkGraphReplacingChangesHash: a fork whose overlay replaces
// the graph (new entry + states + transitions) changes the content_sha256.
func TestTeamDefTool_ForkGraphReplacingChangesHash(t *testing.T) {
	tool, ctx, cleanup := teamDefFixture(t)
	defer cleanup()

	parent := createTeam(t, tool, ctx, "graph-team", validTeamGraph)
	parentSHA := parent["content_sha256"].(string)

	replacement := `{
      "entry": "plan",
      "states": [
        {"state": "plan", "handler": {"kind": "agent", "agent": "planner"}},
        {"state": "end", "handler": {"kind": "terminal"}}
      ],
      "transitions": [{"from": "plan", "to": "end", "on": "success"}]
    }`
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"graph-team","overlay":`+replacement+`}`))
	if res.IsError {
		t.Fatalf("graph-replacing fork: %s", res.Text)
	}
	fork := decodeResult(t, res.Text)
	if fork["content_sha256"].(string) == parentSHA {
		t.Errorf("graph-replacing fork should change the hash; both = %s", parentSHA)
	}
}

// TestTeamDefTool_RoundTrip exercises get / list / retire / promote / verify.
func TestTeamDefTool_RoundTrip(t *testing.T) {
	tool, ctx, cleanup := teamDefFixture(t)
	defer cleanup()

	created := createTeam(t, tool, ctx, "rt-team", validTeamGraph)
	defID := created["def_id"].(string)
	sha := created["content_sha256"].(string)

	// get by def_id.
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"get","def_id":"`+defID+`"}`))
	if res.IsError {
		t.Fatalf("get: %s", res.Text)
	}
	if decodeResult(t, res.Text)["def_id"].(string) != defID {
		t.Errorf("get returned wrong def_id")
	}

	// list has exactly the one version.
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"list","name":"rt-team"}`))
	if res.IsError {
		t.Fatalf("list: %s", res.Text)
	}
	if n := len(decodeResult(t, res.Text)["versions"].([]any)); n != 1 {
		t.Errorf("list returned %d versions, want 1", n)
	}

	// verify: correct hash matches; a bogus one does not (deployed stays true).
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"verify","name":"rt-team","content_sha256":"`+sha+`"}`))
	if res.IsError {
		t.Fatalf("verify(match): %s", res.Text)
	}
	v := decodeResult(t, res.Text)
	if v["matches"].(bool) != true || v["deployed"].(bool) != true {
		t.Errorf("verify(match) = %v, want matches+deployed true", v)
	}
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"verify","name":"rt-team","content_sha256":"sha256:deadbeef"}`))
	if decodeResult(t, res.Text)["matches"].(bool) != false {
		t.Error("verify(mismatch) should report matches=false")
	}

	// retire true → false round-trip.
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"retire","def_id":"`+defID+`","retired":true}`))
	if res.IsError || decodeResult(t, res.Text)["retired"].(bool) != true {
		t.Fatalf("retire(true): %s", res.Text)
	}
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"retire","def_id":"`+defID+`","retired":false}`))
	if res.IsError || decodeResult(t, res.Text)["retired"].(bool) != false {
		t.Fatalf("retire(false): %s", res.Text)
	}

	// A fork (not auto-promoted) then explicit promote flips the active pointer.
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"rt-team","overlay":{"colors":{"states":{"review":"#abcabc"}}}}`))
	if res.IsError {
		t.Fatalf("fork: %s", res.Text)
	}
	forkID := decodeResult(t, res.Text)["def_id"].(string)
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"promote","def_id":"`+forkID+`"}`))
	if res.IsError || decodeResult(t, res.Text)["promoted"].(bool) != true {
		t.Fatalf("promote: %s", res.Text)
	}
}

// --- op=run: Document board binding + Interruption-on-cap (RFC AP/BD) ---

// fakeBoard is an in-memory teamBoard for op=run board tests: it records every
// SetChunkStatus in order and can pre-seed a status so a run RESUMES from it.
type fakeBoard struct {
	status   string   // current persisted status (seeds resume; updated by Set)
	exists   bool     // whether GetChunkStatus reports the chunk as present
	setCalls []string // states persisted, in order
}

func (f *fakeBoard) GetChunkStatus(_ context.Context, _, _ string) (string, bool, error) {
	return f.status, f.exists, nil
}

func (f *fakeBoard) SetChunkStatus(_ context.Context, _, _, status string) error {
	f.setCalls = append(f.setCalls, status)
	f.status = status
	return nil
}

const linearBoardTeam = `{
  "entry":"a",
  "states":[
    {"state":"a","handler":{"kind":"agent","agent":"agent-a"}},
    {"state":"b","handler":{"kind":"agent","agent":"agent-b"}},
    {"state":"done","handler":{"kind":"terminal"}}
  ],
  "transitions":[
    {"from":"a","to":"b","on":"success"},
    {"from":"b","to":"done","on":"success"}
  ]}`

// pingPongTeam is an a↔b success loop with no terminal + cap 2 — it never
// converges, so the per-state cap always fires (drives the interrupt-on-cap path).
const pingPongTeam = `{
  "entry":"a","max_iterations":2,
  "states":[{"state":"a","handler":{"kind":"agent","agent":"a"}},{"state":"b","handler":{"kind":"agent","agent":"b"}}],
  "transitions":[{"from":"a","to":"b","on":"success"},{"from":"b","to":"a","on":"success"}]}`

// TestTeamDefTool_Run_BoardPersistsStatusAcrossTransitions: a board-bound run
// upserts chunk.status on entering each state — including the terminal, so a
// completed board lands on the end state.
func TestTeamDefTool_Run_BoardPersistsStatusAcrossTransitions(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	tool.Spawn = textSpawn(func(_ context.Context, agent string, p teamrun.Prompt, defID string) (string, error) {
		return agent + "!", nil
	})
	board := &fakeBoard{exists: true}
	tool.Board = board
	createTeam(t, tool, ctx, "board-linear", linearBoardTeam)

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"board-linear","input":"seed","board_chunk_id":"chunk-1"}`))
	if res.IsError {
		t.Fatalf("run: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["status"] != "completed" {
		t.Errorf("status = %v, want completed", out["status"])
	}
	if out["board_chunk_id"] != "chunk-1" {
		t.Errorf("board_chunk_id = %v, want chunk-1", out["board_chunk_id"])
	}
	if got := strings.Join(board.setCalls, ","); got != "a,b,done" {
		t.Errorf("persisted status sequence %q, want a,b,done (terminal included)", got)
	}
}

// A state's board_status is what the walk writes, and what it resumes from:
// at the first of the states that share it.
func TestTeamDefTool_Run_BoardStatusIsWrittenAndResumedFrom(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	var spawned []string
	tool.Spawn = textSpawn(func(_ context.Context, agent string, p teamrun.Prompt, defID string) (string, error) {
		spawned = append(spawned, agent)
		return agent + "!", nil
	})
	team := strings.NewReplacer(`{"state":"a",`, `{"state":"a","board_status":"doing",`,
		`{"state":"b",`, `{"state":"b","board_status":"doing",`).Replace(linearBoardTeam)
	createTeam(t, tool, ctx, "board-mapped", team)
	for _, tc := range []struct{ status, wrote, resumed, ran string }{
		{"", "doing,doing,done", "", "agent-a,agent-b"},
		{"doing", "doing,doing,done", "a", "agent-a,agent-b"},
		{"b", "doing,done", "b", "agent-b"}, // written before the mapping
	} {
		board := &fakeBoard{exists: true, status: tc.status}
		tool.Board, spawned = board, nil
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"board-mapped","input":"seed","board_chunk_id":"chunk-1"}`))
		if res.IsError {
			t.Fatalf("run from %q: %s", tc.status, res.Text)
		}
		resumed, _ := decodeResult(t, res.Text)["resumed_from"].(string)
		if got := strings.Join(board.setCalls, ","); got != tc.wrote || resumed != tc.resumed || strings.Join(spawned, ",") != tc.ran {
			t.Errorf("from %q: wrote %q, resumed from %q, ran %v; want %q, %q, %q", tc.status, got, resumed, spawned, tc.wrote, tc.resumed, tc.ran)
		}
	}
}

// TestTeamDefTool_Run_BoardResumesFromPersistedState: a run whose board chunk
// already holds a mid-graph status resumes THERE — the earlier state's agent is
// not re-spawned. This is the durable-resume guarantee.
func TestTeamDefTool_Run_BoardResumesFromPersistedState(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	var spawned []string
	tool.Spawn = textSpawn(func(_ context.Context, agent string, p teamrun.Prompt, defID string) (string, error) {

		spawned = append(spawned, agent)
		return agent + "!", nil
	})
	board := &fakeBoard{exists: true, status: "b"} // a prior run left off at b
	tool.Board = board
	createTeam(t, tool, ctx, "board-resume", linearBoardTeam)

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"board-resume","input":"seed","board_chunk_id":"chunk-1"}`))
	if res.IsError {
		t.Fatalf("run: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["resumed_from"] != "b" {
		t.Errorf("resumed_from = %v, want b", out["resumed_from"])
	}
	if len(spawned) != 1 || spawned[0] != "agent-b" {
		t.Errorf("spawned %v, want [agent-b] (resumed at b, agent-a skipped)", spawned)
	}
	if out["final_state"] != "done" {
		t.Errorf("final_state = %v, want done", out["final_state"])
	}
	if got := strings.Join(board.setCalls, ","); got != "b,done" {
		t.Errorf("persisted status sequence %q, want b,done", got)
	}
}

// TestTeamDefTool_Run_InterruptOnCapContinuesThenAborts: the cap escalates to a
// human; `continue` grants another window, a later `abort` terminates. The run
// still reports the iteration_cap outcome (termination preserved).
func TestTeamDefTool_Run_InterruptOnCapContinuesThenAborts(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	tool.Spawn = textSpawn(func(_ context.Context, agent string, p teamrun.Prompt, defID string) (string, error) {
		return "ok", nil
	})
	asked := 0
	tool.AskHuman = func(_ context.Context, _ string) (string, error) {
		asked++
		if asked == 1 {
			return "continue", nil
		}
		return "abort", nil
	}
	createTeam(t, tool, ctx, "intr-loop", pingPongTeam)

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"intr-loop","input":"x","interrupt_on_cap":true}`))
	if res.IsError {
		t.Fatalf("iteration cap should be a reported outcome, not a tool error: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["status"] != "iteration_cap" {
		t.Errorf("status = %v, want iteration_cap (human aborted)", out["status"])
	}
	if asked != 2 {
		t.Errorf("AskHuman called %d times, want 2 (continue then abort)", asked)
	}
	if out["interruptions"].(float64) != 2 {
		t.Errorf("interruptions = %v, want 2", out["interruptions"])
	}
	if out["cap_decision"] != "abort" {
		t.Errorf("cap_decision = %v, want abort", out["cap_decision"])
	}
}

// TestTeamDefTool_Run_InterruptOnCapReroutesToTerminal: a human `reroute:<state>`
// answer jumps the walk to a terminal, completing the run instead of aborting.
func TestTeamDefTool_Run_InterruptOnCapReroutesToTerminal(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	tool.Spawn = textSpawn(func(_ context.Context, agent string, p teamrun.Prompt, defID string) (string, error) {
		return "ok", nil
	})
	tool.AskHuman = func(_ context.Context, _ string) (string, error) { return "reroute:done", nil }
	createTeam(t, tool, ctx, "intr-reroute", `{
	  "entry":"a","max_iterations":2,
	  "states":[
	    {"state":"a","handler":{"kind":"agent","agent":"a"}},
	    {"state":"b","handler":{"kind":"agent","agent":"b"}},
	    {"state":"done","handler":{"kind":"terminal"}}
	  ],
	  "transitions":[
	    {"from":"a","to":"b","on":"success"},
	    {"from":"b","to":"a","on":"success"},
	    {"from":"b","to":"done","on":"pushback:stop"}
	  ]}`)

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"intr-reroute","input":"x","interrupt_on_cap":true}`))
	if res.IsError {
		t.Fatalf("run: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["status"] != "completed" {
		t.Errorf("status = %v, want completed (rerouted to terminal)", out["status"])
	}
	if out["final_state"] != "done" {
		t.Errorf("final_state = %v, want done", out["final_state"])
	}
	if out["cap_decision"] != "reroute:done" {
		t.Errorf("cap_decision = %v, want reroute:done", out["cap_decision"])
	}
}

// TestTeamDefTool_Run_DefaultPathIgnoresBoardAndInterrupt pins the additive
// contract: with a board + AskHuman WIRED but neither board_chunk_id nor
// interrupt_on_cap set, the run is byte-identical to the ephemeral path — the
// board is never touched, the human never asked, and the opt-in response fields
// are absent. (Fail-before: pass opts unconditionally and this test breaks.)
func TestTeamDefTool_Run_DefaultPathIgnoresBoardAndInterrupt(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	tool.Spawn = textSpawn(func(_ context.Context, agent string, p teamrun.Prompt, defID string) (string, error) {
		return "ok", nil
	})
	board := &fakeBoard{exists: true}
	tool.Board = board
	asked := 0
	tool.AskHuman = func(_ context.Context, _ string) (string, error) { asked++; return "continue", nil }
	createTeam(t, tool, ctx, "plain-loop", pingPongTeam)

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"plain-loop","input":"x"}`))
	if res.IsError {
		t.Fatalf("run: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["status"] != "iteration_cap" {
		t.Errorf("status = %v, want iteration_cap (unchanged default)", out["status"])
	}
	if out["capped_state"] != "a" {
		t.Errorf("capped_state = %v, want a", out["capped_state"])
	}
	if asked != 0 {
		t.Errorf("AskHuman called %d times, want 0 (interrupt_on_cap not set)", asked)
	}
	if len(board.setCalls) != 0 {
		t.Errorf("board written %d times, want 0 (board_chunk_id not set)", len(board.setCalls))
	}
	if _, ok := out["board_chunk_id"]; ok {
		t.Errorf("board_chunk_id must be absent from the default response: %v", out)
	}
	if _, ok := out["interruptions"]; ok {
		t.Errorf("interruptions must be absent from the default response: %v", out)
	}
}

// TestTeamDefTool_Run_BoardChunkIDWithoutBoardWiredErrors: requesting a board
// without one wired fails loud rather than silently dropping durability.
func TestTeamDefTool_Run_BoardChunkIDWithoutBoardWiredErrors(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	tool.Spawn = textSpawn(func(_ context.Context, agent string, p teamrun.Prompt, defID string) (string, error) {
		return "ok", nil
	})
	// tool.Board left nil.
	createTeam(t, tool, ctx, "board-missing", linearBoardTeam)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"board-missing","input":"x","board_chunk_id":"c1"}`))
	if !res.IsError || !strings.Contains(res.Text, "no Document board wired") {
		t.Fatalf("board_chunk_id without a wired board should error; got %q (isErr=%v)", res.Text, res.IsError)
	}
}

// seedLegacyTeam writes a team row straight through the store, the way a team
// created before the name grammar existed sits in a database: no tool-level
// name check, promoted to active.
func seedLegacyTeam(t *testing.T, tool *TeamDef, tenant, name string) string {
	t.Helper()
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	row, err := tool.Store.TeamDefCreate(ctx, store.TeamDefRow{
		DefID:      mintTeamDefID(),
		Name:       name,
		Definition: json.RawMessage(validTeamGraph),
		TenantID:   tenant,
	})
	if err != nil {
		t.Fatalf("seed TeamDefCreate %q: %v", name, err)
	}
	if err := tool.Store.TeamDefSetActive(ctx, tenant, name, row.DefID, "a_seed", store.TeamDefPromoter{}); err != nil {
		t.Fatalf("seed TeamDefSetActive %q: %v", name, err)
	}
	return row.DefID
}

func TestTeamDefTool_CreateNewInvalidNameRefusedPersistsNothing(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()

	for _, name := range []string{"a/b", "a:b", "a b", "a.b", "..", strings.Repeat("a", 65)} {
		in, _ := json.Marshal(map[string]any{"op": "create", "name": name, "overlay": json.RawMessage(validTeamGraph)})
		res, _ := tool.Execute(ctx, in)
		if !res.IsError {
			t.Errorf("create %q succeeded, want a name refusal", name)
			continue
		}
		if !strings.Contains(res.Text, "team name") {
			t.Errorf("create %q refused with %q, want the team-name rule", name, res.Text)
		}
		rows, err := tool.Store.TeamDefListByName(ctx, name)
		if err != nil {
			t.Fatalf("TeamDefListByName %q: %v", name, err)
		}
		if len(rows) != 0 {
			t.Errorf("create %q persisted %d row(s) despite the refusal", name, len(rows))
		}
	}
}

func TestTeamDefTool_CreateUnderExistingLegacyNameAddsVersion(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	seedLegacyTeam(t, tool, "", "legacy/team:1")

	// The operator, off-run: the seeded pointer's holder is unrecorded.
	out := createTeam(t, tool, tools.WithCallerTier(ctx, tools.TierOperatorPlane), "legacy/team:1", validTeamGraph)
	if v, _ := out["version"].(float64); v != 2 {
		t.Errorf("version = %v, want 2 (a new version under the existing legacy name)", out["version"])
	}
}

func TestTeamDefTool_LegacyNameStillReadsRunsAndForks(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	tool.Spawn = textSpawn(func(_ context.Context, agent string, _ teamrun.Prompt, _ string) (string, error) {
		return agent + " ok", nil
	})
	const name = "legacy/team:1"
	defID := seedLegacyTeam(t, tool, "", name)
	// The operator, off-run: the seeded pointer's holder is unrecorded.
	ctx = tools.WithCallerTier(ctx, tools.TierOperatorPlane)

	for _, in := range []map[string]any{
		{"op": "get", "def_id": defID},
		{"op": "list", "name": name},
		{"op": "verify", "name": name},
		{"op": "run", "name": name, "input": "seed"},
		{"op": "fork", "name": name, "overlay": map[string]any{}},
		{"op": "promote", "def_id": defID},
		{"op": "retire", "def_id": defID, "retired": true},
		{"op": "delete", "name": name},
	} {
		raw, _ := json.Marshal(in)
		res, _ := tool.Execute(ctx, raw)
		if res.IsError {
			t.Errorf("%s on legacy team %q: %s", in["op"], name, res.Text)
		}
	}
}

// The existence that exempts a name is the CALLER's tenant's. Another tenant's
// team of the same name must not admit it — in either direction.
func TestTeamDefTool_CreateInvalidNameHeldOnlyByAnotherTenantRefused(t *testing.T) {
	tool, _, done := teamDefFixture(t)
	defer done()
	seedLegacyTeam(t, tool, "acme", "legacy/team")
	in := json.RawMessage(`{"op":"create","name":"legacy/team","overlay":` + validTeamGraph + `}`)

	for _, tenant := range []string{"", "globex"} {
		ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_test", TenantID: tenant})
		if res, _ := tool.Execute(ctx, in); !res.IsError {
			t.Errorf("tenant %q created %q, held only by tenant acme; want a name refusal", tenant, "legacy/team")
		}
	}
	own := tools.WithCallerTier(tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_test", TenantID: "acme"}), tools.TierOperatorPlane)
	if res, _ := tool.Execute(own, in); res.IsError {
		t.Errorf("tenant acme could not add a version to its own legacy team: %s", res.Text)
	}
}

// Forking the shared base lands a row under the caller's tenant, so it can
// bring a name into a tenant that never held it.
func TestTeamDefTool_ForkSharedLegacyNameIntoNewTenantRefused(t *testing.T) {
	tool, _, done := teamDefFixture(t)
	defer done()
	sharedID := seedLegacyTeam(t, tool, "", "legacy/team")
	seedLegacyTeam(t, tool, "", "sdlc")
	acme := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_test", TenantID: "acme"})

	for _, in := range []string{
		`{"op":"fork","name":"legacy/team","overlay":{}}`,
		`{"op":"fork","name":"legacy/team","parent_def_id":"` + sharedID + `","overlay":{}}`,
	} {
		res, _ := tool.Execute(acme, json.RawMessage(in))
		if !res.IsError || !strings.Contains(res.Text, "team name") {
			t.Errorf("%s: IsError=%v text=%q, want the team-name refusal", in, res.IsError, res.Text)
		}
	}
	rows, err := tool.Store.TeamDefListByName(acme, "legacy/team")
	if err != nil {
		t.Fatalf("TeamDefListByName: %v", err)
	}
	for _, r := range rows {
		if r.TenantID == "acme" {
			t.Errorf("a refused fork persisted def %s under tenant acme", r.DefID)
		}
	}
	// A shared base with a valid name still forks into a tenant.
	if res, _ := tool.Execute(acme, json.RawMessage(`{"op":"fork","name":"sdlc","overlay":{}}`)); res.IsError {
		t.Errorf("fork of the valid shared name sdlc into acme: %s", res.Text)
	}
}
