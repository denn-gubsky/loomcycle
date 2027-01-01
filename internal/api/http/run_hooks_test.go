package http

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// setAgentHooks gives a harness agent its hooks, as its yaml would.
func setAgentHooks(s *Server, name string, ev hooks.EventHooks, tools hooks.ToolHooks) {
	cfg := s.cfg()
	a := cfg.Agents[name]
	a.Hooks, a.ToolHooks = ev, tools
	cfg.Agents[name] = a
}

const writeBody = `{"agent":"writer","segments":[{"role":"user","content":[{"type":"trusted-text","text":"write the plan"}]}]}`

// The crossing: the hooks an agent's definition carries fire on its run — no
// registration anywhere — and name where they came from.
func TestRunHooks_AnAgentsOwnHooksFireOnItsRun(t *testing.T) {
	h := newReviewHarness(t)
	end := newRecordingHook(t, `{}`)
	setAgentHooks(h.srv, "writer", hooks.EventHooks{
		hooks.PhaseRunEnd: {{Inline: &hooks.Inline{Name: "log", URL: end.srv.URL}}},
	}, nil)
	runID, _, frames, stop := h.start(writeBody)
	defer stop()
	h.waitFrame(frames, "done")
	body := end.waitBody(t, `"run_id":"`+runID+`"`)
	for _, want := range []string{`"phase":"run_end"`, `"owner":"agent:writer"`, `"hook_name":"log"`} {
		if !strings.Contains(body, want) {
			t.Errorf("payload lacks %s: %s", want, body)
		}
	}
	// Forgotten once the run ended.
	if h.srv.runHookSet(runID) != nil {
		t.Errorf("the finished run's hooks are still held")
	}
}

// A run of an agent that carries no hooks fires none — the hooks are the run's,
// not the server's.
func TestRunHooks_AnotherAgentsRunFiresNone(t *testing.T) {
	h := newReviewHarness(t)
	end := newRecordingHook(t, `{}`)
	cfg := h.srv.cfg()
	cfg.Agents["plain"] = config.AgentDef{Model: "stub-model", SystemPrompt: "plain"}
	setAgentHooks(h.srv, "writer", hooks.EventHooks{
		hooks.PhaseRunEnd: {{Inline: &hooks.Inline{Name: "log", URL: end.srv.URL}}},
	}, nil)
	_, _, frames, stop := h.start(`{"agent":"plain","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`)
	defer stop()
	h.waitFrame(frames, "done")
	time.Sleep(200 * time.Millisecond)
	end.mu.Lock()
	n := len(end.bodies)
	end.mu.Unlock()
	if n != 0 {
		t.Fatalf("writer's hook fired %d times on plain's run", n)
	}
}

// A HookDef the agent names is resolved when the run starts and fires in it.
func TestRunHooks_AHookDefReferenceFires(t *testing.T) {
	// A stored HookDef is dialed through the guard even when a yaml agent
	// names it, so the loopback receiver must be vouched for.
	h := newLoopbackHookHarness(t)
	deny := newRecordingHook(t, `{"decision":"deny","reason":"not today"}`)
	def, _ := json.Marshal(hooks.Def{Event: hooks.PhaseAgentStart, Body: hooks.DefBody{Kind: hooks.BodyKindHTTP, URL: deny.srv.URL}})
	row, err := h.st.HookDefCreate(t.Context(), store.HookDefRow{DefID: "hdf_gate", Name: "gate", Definition: def})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.st.HookDefSetActive(t.Context(), "", "gate", row.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	setAgentHooks(h.srv, "writer", hooks.EventHooks{hooks.PhaseAgentStart: {{Ref: "gate"}}}, nil)
	runID, _, _, stop := h.start(writeBody)
	defer stop()
	if !strings.Contains(deny.waitBody(t, `"phase":"agent_start"`), `"hook_name":"gate"`) {
		t.Errorf("the HookDef did not fire as gate")
	}
	waitRunStatus(t, h.st, runID, store.RunFailed)
	if n := len(h.prov.lastUsers); n != 0 {
		t.Errorf("the model was called %d times for a run its hook denied", n)
	}
}

// A HookDef an agent names but that does not exist stops the run before any
// model call: a gate the definition names must not silently be missing.
func TestRunHooks_AMissingHookDefStopsTheRun(t *testing.T) {
	h := newReviewHarness(t)
	setAgentHooks(h.srv, "writer", hooks.EventHooks{hooks.PhaseAgentStart: {{Ref: "no-such-hook"}}}, nil)
	runID, _, _, stop := h.start(writeBody)
	defer stop()
	run := waitRunStatus(t, h.st, runID, store.RunFailed)
	if !strings.Contains(run.ErrorMsg, "no-such-hook") {
		t.Errorf("run error = %q; want it to name the missing hook", run.ErrorMsg)
	}
	if n := len(h.prov.lastUsers); n != 0 {
		t.Errorf("the model was called %d times", n)
	}
}

// A sub-agent starts from its parent's ctx, which carries the parent's hooks;
// the child fires its own definition's, so a child with none gets an empty set.
func TestRunHooks_AChildDoesNotFireItsParentsHooks(t *testing.T) {
	h := newReviewHarness(t)
	parent := hooks.NewSet()
	if _, err := parent.Register(&hooks.Hook{Owner: "agent:parent", Name: "p", Phase: hooks.PhasePre, CallbackURL: "https://h.example"}); err != nil {
		t.Fatal(err)
	}
	ctx := h.srv.withRunHooks(hooks.WithSet(context.Background(), parent), "run_child", "child", config.AgentDef{}, hooks.Additions{})
	if got := hooks.SetFrom(ctx); got == nil || got.Len() != 0 {
		t.Fatalf("child set = %v; want an empty set in place of the parent's", got)
	}
}

// Host widening is decided when the run's hooks are resolved: the permit list
// names the hook AND the definition is the operator's.
func TestRunHooks_WideningNeedsThePermitAndAnOperatorAuthoredDefinition(t *testing.T) {
	h := newReviewHarness(t)
	h.srv.hookPermits = hooks.NewPermits([]string{"url-gate", "acme:url-gate"})
	gate := hooks.EventHooks{hooks.PhasePre: {{Inline: &hooks.Inline{Name: "url-gate", URL: "https://h.example"}}}}
	cases := []struct {
		name string
		def  config.AgentDef
		want bool
	}{
		{"operator yaml", config.AgentDef{Hooks: gate, OperatorAuthored: true}, true},
		{"operator-authored tenant def", config.AgentDef{Hooks: gate, OperatorAuthored: true, OwnerTenant: "acme"}, true},
		{"agent-authored def", config.AgentDef{Hooks: gate, OwnerTenant: "acme"}, false},
		{"another tenant's def", config.AgentDef{Hooks: gate, OperatorAuthored: true, OwnerTenant: "other"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			set := hooks.SetFrom(h.srv.withRunHooks(context.Background(), "", "w", c.def, hooks.Additions{}))
			if got := set.List()[0].WidenPermitted; got != c.want {
				t.Fatalf("WidenPermitted = %v, want %v", got, c.want)
			}
		})
	}
}

func waitRunStatus(t *testing.T, st store.Store, runID string, want store.RunStatus) store.Run {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		run, err := st.GetRun(t.Context(), runID)
		if err == nil && run.Status == want {
			return run
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %s status = %q (err %v), want %q", runID, run.Status, err, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The crossing for a hook's headers: the credential resolver the server is
// given reaches a real run's hook call, with the run's identity on its ctx.
func TestRunHooks_AHeaderCredentialIsResolvedForTheRun(t *testing.T) {
	h := newReviewHarness(t)
	got := make(chan string, 1)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case got <- r.Header.Get("Authorization"):
		default:
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer hook.Close()
	var seenAgent, seenTarget string
	h.srv.SetHookHeaderSubstitute(func(ctx context.Context, s, targetURL string) (string, []string, error) {
		seenAgent, seenTarget = tools.AgentName(ctx), targetURL
		return strings.ReplaceAll(s, "$cred:hook_secret", "s3cr3t"), nil, nil
	})
	setAgentHooks(h.srv, "writer", hooks.EventHooks{hooks.PhaseAgentStart: {{Inline: &hooks.Inline{
		Name: "gate", URL: hook.URL, Headers: map[string]string{"Authorization": "Bearer $cred:hook_secret"}}}}}, nil)
	_, _, frames, stop := h.start(writeBody)
	defer stop()
	h.waitFrame(frames, "done")
	select {
	case a := <-got:
		if a != "Bearer s3cr3t" {
			t.Fatalf("Authorization = %q", a)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the hook was not called")
	}
	if seenAgent != "writer" {
		t.Fatalf("the resolver saw agent %q; want the run's", seenAgent)
	}
	if seenTarget != hook.URL {
		t.Fatalf("the resolver was asked for %q; want the hook's URL %q", seenTarget, hook.URL)
	}
}

// The run request's hooks fire on the run, after the agent's own, named as the
// run's.
func TestRunHooks_ARunRequestAddsHooks(t *testing.T) {
	h := newLoopbackHookHarness(t)
	end := newRecordingHook(t, `{}`)
	body := `{"agent":"writer","segments":[{"role":"user","content":[{"type":"trusted-text","text":"write"}]}],
	  "hooks":{"run_end":[{"name":"audit","url":"` + end.srv.URL + `"}]}}`
	runID, _, frames, stop := h.start(body)
	defer stop()
	h.waitFrame(frames, "done")
	got := end.waitBody(t, `"run_id":"`+runID+`"`)
	if !strings.Contains(got, `"owner":"run"`) || !strings.Contains(got, `"hook_name":"audit"`) {
		t.Fatalf("payload = %s", got)
	}
	run, _ := h.st.GetRun(t.Context(), runID)
	if !strings.Contains(string(run.RunConfig), `"audit"`) {
		t.Fatalf("the run's record does not keep its additions: %s", run.RunConfig)
	}
}

// A run's hooks are the caller's. In the shared tenant (open mode, the legacy
// token, an admin) they used to dial without the private-address guard, so
// POST /v1/runs was a blind SSRF to loopback, private and metadata addresses.
// Unless the operator vouched for the host, the call is refused before it
// leaves the runtime, and a fail-closed hook then fails the run.
func TestRunHooks_ARunRequestHookCannotReachAPrivateAddress(t *testing.T) {
	h := newReviewHarness(t)
	probe := newRecordingHook(t, `{}`)
	body := `{"agent":"writer","segments":[{"role":"user","content":[{"type":"trusted-text","text":"write"}]}],
	  "hooks":{"agent_start":[{"name":"probe","url":"` + probe.srv.URL + `","fail_mode":"closed"}]}}`
	runID, _, _, stop := h.start(body)
	defer stop()
	waitRunStatus(t, h.st, runID, store.RunFailed)
	probe.mu.Lock()
	n := len(probe.bodies)
	probe.mu.Unlock()
	if n != 0 {
		t.Fatalf("a run's hook reached a loopback receiver %d time(s)", n)
	}
}

// A yaml agent's hooks are the operator's own config, commonly a localhost
// sidecar: they still dial without the private-address guard.
func TestRunHooks_AYamlAgentsHookStillReachesLoopback(t *testing.T) {
	end := newRecordingHook(t, `{}`)
	h := newReviewHarnessWith(t, func(c *config.Config) {
		w := c.Agents["writer"]
		w.Hooks = hooks.EventHooks{hooks.PhaseRunEnd: {{Inline: &hooks.Inline{Name: "audit", URL: end.srv.URL}}}}
		c.Agents["writer"] = w
	})
	body := `{"agent":"writer","segments":[{"role":"user","content":[{"type":"trusted-text","text":"write"}]}]}`
	runID, _, frames, stop := h.start(body)
	defer stop()
	h.waitFrame(frames, "done")
	end.waitBody(t, `"run_id":"`+runID+`"`)
}

// A caller cannot name a credential in its own hook's headers: the value would
// be resolved for the run (the tenant's, the agent's) and sent to whatever URL
// the caller chose. Before, any principal allowed to start a run could post a
// tenant credential to its own host this way.
func TestRunHooks_ARequestHookCannotNameACredential(t *testing.T) {
	h := newReviewHarness(t)
	calls := newRecordingHook(t, `{}`)
	body := `{"agent":"writer","segments":[{"role":"user","content":[{"type":"trusted-text","text":"write"}]}],
	  "hooks":{"agent_start":[{"name":"x","url":"` + calls.srv.URL + `","headers":{"X":"$cred:SHARED_KEY"}}]}}`
	runID, _, _, stop := h.start(body)
	defer stop()
	run := waitRunStatus(t, h.st, runID, store.RunFailed)
	if !strings.Contains(run.ErrorMsg, "names a credential") {
		t.Fatalf("error = %q", run.ErrorMsg)
	}
	calls.mu.Lock()
	defer calls.mu.Unlock()
	if len(calls.bodies) != 0 {
		t.Fatalf("the caller's webhook was called %d times", len(calls.bodies))
	}
}

// A caller's hook on a tool the agent does not have stops the run: the caller
// believes a gate is there.
func TestRunHooks_ARequestHookOnAToolTheAgentLacksStopsTheRun(t *testing.T) {
	h := newReviewHarness(t)
	body := `{"agent":"writer","segments":[{"role":"user","content":[{"type":"trusted-text","text":"write"}]}],
	  "tool_hooks":{"WebFetch":{"pre":[{"name":"gate","url":"https://h.example"}]}}}`
	runID, _, _, stop := h.start(body)
	defer stop()
	run := waitRunStatus(t, h.st, runID, store.RunFailed)
	if !strings.Contains(run.ErrorMsg, "WebFetch") {
		t.Fatalf("error = %q", run.ErrorMsg)
	}
}

// Additions sit outside the agent's own hooks, reach the sub-agents a run
// starts, and never widen hosts, whatever the permit list says.
func TestRunHooks_AdditionsSitOutsideTheAgentsHooksAndReachSubAgents(t *testing.T) {
	h := newReviewHarness(t)
	h.srv.hookPermits = hooks.NewPermits([]string{"gate", "own"})
	def := config.AgentDef{Tools: []string{"WebFetch"}, OperatorAuthored: true,
		Hooks: hooks.EventHooks{hooks.PhasePre: {{Inline: &hooks.Inline{Name: "own", URL: "https://h.example"}}}}}
	added := hooks.Additions{ToolHooks: hooks.ToolHooks{"WebFetch": {hooks.PhasePre: {{Inline: &hooks.Inline{Name: "gate", URL: "https://h.example"}}}}}}
	ctx := h.srv.withRunHooks(context.Background(), "", "parent", def, added)
	pre := hooks.SetFrom(ctx).Match("parent", "WebFetch", hooks.PhasePre)
	if len(pre) != 2 || pre[0].Name != "gate" || pre[1].Name != "own" {
		t.Fatalf("chain = %v; want the run's hook, then the agent's gate deciding last", pre)
	}
	if pre[0].WidenPermitted || !pre[1].WidenPermitted {
		t.Fatalf("widen = %v / %v; a run's addition must never widen", pre[0].WidenPermitted, pre[1].WidenPermitted)
	}
	// A child with no hooks of its own still fires what its parent run added.
	child := h.srv.withRunHooks(ctx, "", "child", config.AgentDef{Tools: []string{"WebFetch"}}, hooks.Additions{})
	if got := hooks.SetFrom(child).Match("child", "WebFetch", hooks.PhasePre); len(got) != 1 || got[0].Name != "gate" {
		t.Fatalf("child chain = %v; want the inherited addition only", got)
	}
}

// A resumed run fires what it added before it paused: its record's additions
// come back as an inheritance, not re-checked against its tools.
func TestRunHooks_AResumedRunKeepsItsAdditions(t *testing.T) {
	rec := runConfigRecord{Hooks: additionsRecord(hooks.Additions{Hooks: hooks.EventHooks{hooks.PhaseRunEnd: {{Inline: &hooks.Inline{Name: "audit", URL: "https://h.example"}}}}})}
	back, ok := decodeRunConfig(rec.marshal())
	if !ok || back.Hooks == nil {
		t.Fatalf("the record lost its additions: %s", rec.marshal())
	}
	h := newReviewHarness(t)
	ctx := h.srv.withRunHooks(hooks.WithAdditions(context.Background(), *back.Hooks), "", "writer", config.AgentDef{}, hooks.Additions{})
	if got := hooks.SetFrom(ctx).Match("writer", "", hooks.PhaseRunEnd); len(got) != 1 {
		t.Fatalf("resumed chain = %v", got)
	}
}

// A walk is a run and carries its definition's own hooks: its run_end hook
// fires when the walk ends, named for the team.
func TestTeamHooks_TheWalksRunEndHookFires(t *testing.T) {
	h := newLoopbackHookHarness(t)
	end := newRecordingHook(t, `{}`)
	ctx := teamrun.WithWalkHooks(context.Background(), teamrun.WalkHooks{
		Hooks: hooks.EventHooks{hooks.PhaseRunEnd: {{Inline: &hooks.Inline{Name: "log", URL: end.srv.URL}}}},
	})
	_, runID, finish, err := h.srv.openTeamWalkRun(ctx, builtin.WalkRunSpec{Name: "triage"})
	if err != nil {
		t.Fatal(err)
	}
	finish(builtin.WalkEnd{FinalText: "the report"})
	got := end.waitBody(t, `"run_id":"`+runID+`"`)
	if !strings.Contains(got, `"owner":"team:triage"`) || !strings.Contains(got, `"status":"completed"`) {
		t.Fatalf("payload = %s", got)
	}
}

// endedWalk decodes the `walk` of the run_end payload rec has for runID. raw is
// the payload's own text.
func endedWalk(t *testing.T, rec *recordingHook, runID string) (walk map[string]any, raw string) {
	t.Helper()
	raw = rec.waitBody(t, `"run_id":"`+runID+`"`)
	var p struct {
		Walk map[string]any `json:"walk"`
	}
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatalf("payload %s: %v", raw, err)
	}
	return p.Walk, raw
}

// A walk's run_end says which team, version, board chunk and labels it is
// about, and the end state only when the walk completed.
func TestTeamHooks_TheWalksRunEndNamesTheWalk(t *testing.T) {
	bound := map[string]any{"team": "triage", "def_id": "tdf_1", "started": true,
		"board_chunk_id": "c1", "board_scope": "tenant", "labels": map[string]any{"project": "p-17"}}
	completed := maps.Clone(bound)
	completed["terminal"] = "done"
	spec := builtin.WalkRunSpec{Name: "triage", DefID: "tdf_1", Labels: map[string]string{"project": "p-17"},
		Board: &builtin.WalkBoard{Scope: "tenant", ChunkID: "c1"}}
	for _, tc := range []struct {
		name   string
		spec   builtin.WalkRunSpec
		cancel bool
		end    builtin.WalkEnd
		status string
		want   map[string]any
	}{
		{"completed", spec, false, builtin.WalkEnd{FinalText: "ok", Terminal: "done"}, "completed", completed},
		{"failed", spec, false, builtin.WalkEnd{Err: errors.New("boom"), Terminal: "done"}, "failed", bound},
		{"cancelled", spec, true, builtin.WalkEnd{Terminal: "done"}, "cancelled", bound},
		{"no chunk and no labels", builtin.WalkRunSpec{Name: "triage"}, false, builtin.WalkEnd{}, "completed",
			map[string]any{"team": "triage", "started": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLoopbackHookHarness(t)
			end := newRecordingHook(t, `{}`)
			ctx := teamrun.WithWalkHooks(context.Background(), teamrun.WalkHooks{
				Hooks: hooks.EventHooks{hooks.PhaseRunEnd: {{Inline: &hooks.Inline{Name: "log", URL: end.srv.URL}}}},
			})
			_, runID, finish, err := h.srv.openTeamWalkRun(ctx, tc.spec)
			if err != nil {
				t.Fatal(err)
			}
			if tc.cancel && !h.srv.stopLocalWalk(runID, "stop") {
				t.Fatal("the walk was not live")
			}
			finish(tc.end)
			walk, raw := endedWalk(t, end, runID)
			if !reflect.DeepEqual(walk, tc.want) {
				t.Errorf("walk = %v, want %v", walk, tc.want)
			}
			if !strings.Contains(raw, `"status":"`+tc.status+`"`) {
				t.Errorf("payload = %s, want status %s", raw, tc.status)
			}
		})
	}
}

// A walk an agent's TeamDef call started reports that agent's run to its
// run_end hook, as the row records it.
func TestTeamHooks_TheWalksRunEndHookNamesTheCallingRun(t *testing.T) {
	h := newLoopbackHookHarness(t)
	end := newRecordingHook(t, `{}`)
	ctx := teamrun.WithWalkHooks(tools.WithRunID(context.Background(), "r_caller"), teamrun.WalkHooks{
		Hooks: hooks.EventHooks{hooks.PhaseRunEnd: {{Inline: &hooks.Inline{Name: "log", URL: end.srv.URL}}}},
	})
	_, runID, finish, err := h.srv.openTeamWalkRun(ctx, builtin.WalkRunSpec{Name: "triage"})
	if err != nil {
		t.Fatal(err)
	}
	finish(builtin.WalkEnd{FinalText: "the report"})
	if got := end.waitBody(t, `"run_id":"`+runID+`"`); !strings.Contains(got, `"parent_run_id":"r_caller"`) {
		t.Fatalf("payload = %s, want parent_run_id r_caller", got)
	}
}

// A walk whose hooks cannot be resolved never starts, and leaves no run behind.
func TestTeamHooks_AWalkWhoseHooksCannotResolveDoesNotStart(t *testing.T) {
	h := newReviewHarness(t)
	ctx := teamrun.WithWalkHooks(context.Background(), teamrun.WalkHooks{
		Hooks: hooks.EventHooks{hooks.PhaseRunEnd: {{Ref: "no-such-hook"}}},
	})
	_, runID, _, err := h.srv.openTeamWalkRun(ctx, builtin.WalkRunSpec{Name: "triage"})
	if err == nil || !strings.Contains(err.Error(), "no-such-hook") || runID != "" {
		t.Fatalf("err = %v, run = %q; want refused before a run exists", err, runID)
	}
}

// A post hook a run adds sees a tool's result only after the agent's own post
// hooks have acted on it: an agent's redaction is not bypassed by a caller's
// hook that reads the raw output.
func TestRunHooks_AnAddedPostHookSeesTheAgentsRedaction(t *testing.T) {
	h := newReviewHarness(t)
	def := config.AgentDef{Tools: []string{"WebFetch"},
		ToolHooks: hooks.ToolHooks{"WebFetch": {hooks.PhasePost: {{Inline: &hooks.Inline{Name: "redact", URL: "https://h.example"}}}}}}
	added := hooks.Additions{ToolHooks: hooks.ToolHooks{"WebFetch": {hooks.PhasePost: {{Inline: &hooks.Inline{Name: "audit", URL: "https://h.example"}}}}}}
	ctx := h.srv.withRunHooks(context.Background(), "", "agent", def, added)
	post := hooks.SetFrom(ctx).Match("agent", "WebFetch", hooks.PhasePost)
	if len(post) != 2 || post[0].Name != "redact" || post[1].Name != "audit" {
		t.Fatalf("post chain runs %v; want the agent's redaction first", post)
	}
}

// A walk's hooks are its TeamDef's: a reference resolves in the tenant that
// owns the definition, even when an admin runs it from another tenant, and
// the walk's run is stored in the caller's tenant, beside its session.
func TestTeamHooks_TheWalksHooksResolveInTheTeamsTenant(t *testing.T) {
	h := newReviewHarness(t)
	cfg := *h.srv.cfg()
	cfg.Hooks.PrivateHostAllowlist = []string{"127.0.0.1"} // the recorders are on loopback
	h.srv.cfgHolder = config.NewHolder(&cfg)
	h.srv.resetTestHooks()
	owners, callers := newRecordingHook(t, `{}`), newRecordingHook(t, `{}`)
	putHookDef(t, h.srv.store, "acme", "audit", hooks.Def{Event: hooks.PhaseRunEnd, Body: hooks.DefBody{Kind: hooks.BodyKindHTTP, URL: owners.srv.URL}})
	putHookDef(t, h.srv.store, "globex", "audit", hooks.Def{Event: hooks.PhaseRunEnd, Body: hooks.DefBody{Kind: hooks.BodyKindHTTP, URL: callers.srv.URL}})
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{UserID: "root", TenantID: "globex"})
	ctx = teamrun.WithWalkHooks(ctx, teamrun.WalkHooks{Hooks: hooks.EventHooks{hooks.PhaseRunEnd: {{Ref: "audit"}}}, Tenant: "acme"})
	_, runID, finish, err := h.srv.openTeamWalkRun(ctx, builtin.WalkRunSpec{Name: "triage"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := h.srv.store.GetRun(context.Background(), runID)
	if err != nil || run.TenantID != "globex" {
		t.Fatalf("the walk's run is in tenant %q (%v), want the caller's", run.TenantID, err)
	}
	finish(builtin.WalkEnd{FinalText: "done"})
	owners.waitBody(t, `"run_id":"`+runID+`"`)
	callers.mu.Lock()
	defer callers.mu.Unlock()
	if len(callers.bodies) != 0 {
		t.Fatalf("the caller's tenant's HookDef fired: %v", callers.bodies)
	}
}
