package http

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/tools"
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
			h.srv.cfg().Agents["child"] = config.AgentDef{Model: "stub-model", SystemPrompt: "c", Tools: []string{}, Context: &config.Context{Evict: tc.child}}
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
