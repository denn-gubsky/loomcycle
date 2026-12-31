package http

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

const evictRunSegments = `"segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]`

// evictText describes a resolved context's evict block.
func evictText(c *config.Context) string {
	switch {
	case c == nil || c.Evict == nil:
		return "none"
	case c.Evict.Apply == nil:
		return "granted"
	}
	return *c.Evict.Apply
}

// The run's record is what a resume and a snapshot restore read, so a grant
// missing from it is a grant a resumed run loses.
func TestHandleRuns_ContextEvictIsMergedAndRecorded(t *testing.T) {
	now := config.ContextEvictApplyNow
	for name, tc := range map[string]struct {
		def  *config.Context
		run  string
		want string
	}{
		"neither":                    {nil, ``, "none"},
		"definition, empty block":    {&config.Context{Evict: &config.ContextEvict{}}, ``, "granted"},
		"run, empty block":           {nil, `"context":{"evict":{}},`, "granted"},
		"run wins over definition":   {&config.Context{Evict: &config.ContextEvict{Apply: &now}}, `"context":{"evict":{"apply":"deferred"}},`, "deferred"},
		"run's empty block keeps it": {&config.Context{Evict: &config.ContextEvict{Apply: &now}}, `"context":{"evict":{}},`, "now"},
	} {
		t.Run(name, func(t *testing.T) {
			srv, ts, _, st := promptCacheServer(t)
			srv.cfg().Agents["agent"] = config.AgentDef{Model: "stub-model", SystemPrompt: "hi", Context: tc.def}
			resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(`{"agent":"agent",`+tc.run+evictRunSegments+`}`))
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d: %s", resp.StatusCode, body)
			}
			rec, ok := decodeRunConfig(onlyRun(t, st, extractSessionID(string(body))).RunConfig)
			if !ok {
				t.Fatal("no run configuration record")
			}
			if got := evictText(rec.Context); got != tc.want {
				t.Errorf("recorded evict = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestRunIntake_RefusesAnInvalidContextEvictApply(t *testing.T) {
	srv, ts, prov, _ := promptCacheServer(t)
	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(`{"agent":"agent","context":{"evict":{"apply":"later"}},`+evictRunSegments+`}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "context.evict.apply") {
		t.Errorf("POST /v1/runs = %d %s, want a 400 naming context.evict.apply", resp.StatusCode, body)
	}
	later := "later"
	bad := &config.Context{Evict: &config.ContextEvict{Apply: &later}}
	if err := srv.RunOnce(context.Background(), runner.RunInput{Agent: "agent", Context: bad}, runner.RunCallbacks{}); !errors.Is(err, runner.ErrInvalidArgument) {
		t.Errorf("RunOnce = %v, want ErrInvalidArgument", err)
	}
	var d runDraft
	d.Agent, d.Context = "agent", bad
	d.Segments = []loop.PromptSegment{{Role: "user"}}
	if msg, ok := srv.validateDraft(context.Background(), "", d); ok || !strings.Contains(msg, "context.evict.apply") {
		t.Errorf("draft = %v %q, want it refused naming context.evict.apply", ok, msg)
	}
	if prov.last != nil {
		t.Error("the provider was called for a refused run")
	}
}

// A sub-agent takes its parent's block as it does the rest of `context`: the
// parent's value wins per field, and the child's own fills what it left unset.
func TestPrepareSubRun_ChildInheritsContextEvict(t *testing.T) {
	now, deferred := config.ContextEvictApplyNow, config.ContextEvictApplyDeferred
	for name, tc := range map[string]struct {
		parent, child *config.ContextEvict
		want          string
	}{
		"neither":                      {nil, nil, "none"},
		"parent's empty block":         {&config.ContextEvict{}, nil, "granted"},
		"child's own":                  {nil, &config.ContextEvict{Apply: &now}, "now"},
		"parent wins":                  {&config.ContextEvict{Apply: &deferred}, &config.ContextEvict{Apply: &now}, "deferred"},
		"child fills an unset setting": {&config.ContextEvict{}, &config.ContextEvict{Apply: &now}, "now"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newReviewHarness(t)
			h.srv.tools = []tools.Tool{&builtin.Context{}}
			h.srv.cfg().Agents["child"] = config.AgentDef{Model: "stub-model", SystemPrompt: "c", Tools: []string{"Context"}, Context: &config.Context{Evict: tc.child}}
			parent := tools.UpdateRunPolicy(tools.WithRunID(authz.WithMode(context.Background(), authz.ModeCompat), "r_parent"),
				func(rp *tools.RunPolicy) { rp.Context = &config.Context{Evict: tc.parent} })
			prep, err := h.srv.prepareSubRunValues(parent, "child", nameFromAgentTool, "", "go", "", false, func(providers.Event) {}, nil, nil, false, false)
			if err != nil {
				t.Fatal(err)
			}
			defer prep.cleanup()
			if got := evictText(tools.PolicyOf(prep.LoopCtx).Context); got != tc.want {
				t.Errorf("the child runs with evict = %s, want %s", got, tc.want)
			}
			// The definition the child's model is sent.
			if got := showsEvict(prep.Opts.Dispatcher.SpecsFor(prep.LoopCtx, prep.Opts.Tools)); got != (tc.want != "none") {
				t.Errorf("evict = %s: the child is shown the eviction ops = %v", tc.want, got)
			}
			// What a resume of the child reads.
			run, err := h.st.GetRun(context.Background(), prep.RunID)
			if err != nil {
				t.Fatal(err)
			}
			rec, _ := decodeRunConfig(run.RunConfig)
			if got := evictText(rec.Context); got != tc.want {
				t.Errorf("the child's record holds evict = %s, want %s", got, tc.want)
			}
		})
	}
}

// showsEvict reports whether the Context definition in specs offers op=evict.
func showsEvict(specs []providers.ToolSpec) bool {
	for _, sp := range specs {
		if sp.Name == "Context" {
			return slices.Contains(tools.SchemaEnum(sp.InputSchema, "op"), "evict")
		}
	}
	return false
}

// The eviction ops are in the definition the model is sent only where the run
// holds the grant, and a run that calls one anyway is told which grant it
// lacks. A resumed run is sent what the run it continues was: another
// definition would cost it its prompt cache.
func TestRun_ContextDefinitionOffersEvictOnlyWithTheGrant(t *testing.T) {
	for name, tc := range map[string]struct {
		def, run *config.Context
		want     bool
	}{
		"no block":        {nil, nil, false},
		"definition":      {&config.Context{Evict: &config.ContextEvict{}}, nil, true},
		"caller's grant":  {nil, &config.Context{Evict: &config.ContextEvict{}}, true},
		"another setting": {&config.Context{Mode: new(string)}, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.def != nil && tc.def.Mode != nil {
				*tc.def.Mode = "append"
			}
			prov := &evictScriptProvider{turns: [][]providers.Event{evictCallTurn("tu_1", "Context", `{"op":"evict","handles":["r00000000"]}`)}}
			cfg := evictTestConfig()
			def := cfg.Agents["default"]
			def.Tools, def.Context = []string{"Context"}, tc.def
			cfg.Agents["default"] = def
			srv, _ := makeServerWithTools(t, prov, cfg, []tools.Tool{&builtin.Context{}})
			ctx := authz.WithMode(context.Background(), authz.ModeCompat)
			var runID string
			if err := srv.RunOnce(ctx, runner.RunInput{Agent: "default", Context: tc.run, Segments: evictSegs("go")}, runner.RunCallbacks{
				OnRegistered: func(_, rid, _, _ string) { runID = rid }}); err != nil {
				t.Fatal(err)
			}
			reqs := prov.requests()
			if len(reqs) != 2 {
				t.Fatalf("%d model calls, want 2", len(reqs))
			}
			if got := showsEvict(reqs[0].Tools); got != tc.want {
				t.Errorf("the model is shown op=evict = %v, want %v", got, tc.want)
			}
			if got := toolResultFor(reqs[1].Messages, "tu_1"); strings.Contains(got, "eviction is not available for this run") == tc.want {
				t.Errorf("answer to op=evict = %s", got)
			}

			// A paused run holding the finished one's record: only a run
			// that has not ended is resumed.
			ended, err := srv.store.GetRun(ctx, runID)
			if err != nil {
				t.Fatal(err)
			}
			paused, err := srv.store.CreateRun(ctx, ended.SessionID, store.RunIdentity{AgentID: "a_paused", Model: "stub-model", RunConfig: ended.RunConfig})
			if err != nil {
				t.Fatal(err)
			}
			next := mkEvent("user_input", evictSegs("more"))
			if err := srv.store.AppendEvent(ctx, paused.ID, next.Type, next.Payload); err != nil {
				t.Fatal(err)
			}
			if err := srv.store.SetRunPauseState(ctx, paused.ID, store.PauseStatePaused); err != nil {
				t.Fatal(err)
			}
			if n, warnings := srv.ResumePausedRuns(ctx); n != 1 {
				t.Fatalf("resumed %d runs: %v", n, warnings)
			}
			for end := time.Now().Add(10 * time.Second); len(prov.requests()) < 3; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the resumed run made no model call")
				}
			}
			if resumed := prov.requests()[2].Tools; !reflect.DeepEqual(resumed, reqs[0].Tools) {
				t.Errorf("the resumed run is sent another tool definition: %+v", resumed)
			}
		})
	}
}
