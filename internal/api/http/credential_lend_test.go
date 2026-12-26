package http

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IK — a parent agent lends one stored credential to the children it
// starts.

const lendForgeURL = "https://git.example.com/acme/app"

// lendProbe records, per call, the agent it ran as, its credential lend,
// and what "forge" resolved to for it through the credential engine.
type lendProbe struct {
	engine *credential.Engine
	mu     sync.Mutex
	calls  []lendCall
}

type lendCall struct {
	agent string
	runID string
	lend  *runident.CredentialLend
	value string
	err   error
}

func (p *lendProbe) Name() string                 { return "probe" }
func (p *lendProbe) Description() string          { return "" }
func (p *lendProbe) InputSchema() json.RawMessage { return json.RawMessage(`{}`) }
func (p *lendProbe) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	ri := tools.RunIdentity(ctx)
	userID := ri.UserID
	if ri.NoUserScope() {
		userID = ""
	}
	c := lendCall{agent: tools.AgentName(ctx), runID: tools.RunID(ctx), lend: ri.CredentialLend.Clone()}
	res, _, err := p.engine.ResolveFor(netguard.WithPinnable(ctx), ri.TenantID, c.agent, userID, "forge", lendForgeURL)
	c.value, c.err = res.Value, err
	p.mu.Lock()
	p.calls = append(p.calls, c)
	p.mu.Unlock()
	return tools.Result{Text: "ok"}, nil
}

func (p *lendProbe) byAgent() map[string]lendCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]lendCall{}
	for _, c := range p.calls {
		out[c.agent] = c
	}
	return out
}

type lendRun struct {
	probe *lendProbe
	st    *storesqlite.Store
}

func lendKEK() string { return base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))) }

// runLendTree runs parent → child → grandchild. The parent's "forge" (in its
// agent scope, restricted to git.example.com) is lent per lendTo; the
// child's own "forge" is lent to the grandchild too, so a grandchild that
// resolved through its grandparent would show. The tenant holds "forge" too.
func runLendTree(t *testing.T, parentSpawn *config.SpawnList, lendTo []string, noUserScope bool, before func(*credential.Engine)) lendRun {
	t.Helper()
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "scripted", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"x/orchestrator": {Model: "stub-model", Tools: []string{"Agent", "probe"}, SystemPrompt: "p", Spawn: parentSpawn},
			"x/reviewer":     {Model: "stub-model", Tools: []string{"Agent", "probe"}, SystemPrompt: "c", Spawn: &config.SpawnList{"x/grandchild"}},
			"x/grandchild":   {Model: "stub-model", Tools: []string{"probe"}, SystemPrompt: "g"},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	call := func(id, name, input string) []providers.Event {
		return []providers.Event{
			{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: id, Name: name, Input: []byte(input)}},
			{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{}},
		}
	}
	done := []providers.Event{{Type: providers.EventText, Text: "done"}, {Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{}}}
	prov := &scriptedProvider{scripts: [][]providers.Event{
		call("tu1", "probe", `{}`),                                  // parent
		call("tu2", "Agent", `{"name":"x/reviewer","prompt":"go"}`), // parent
		call("tu3", "probe", `{}`),                                  // child
		call("tu4", "Agent", `{"name":"x/grandchild","prompt":"go"}`),
		call("tu5", "probe", `{}`), // grandchild
		done,                       // grandchild
		done,                       // child
		done,                       // parent
	}}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "lend.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sealer, err := credential.NewSealer(lendKEK(), "")
	if err != nil {
		t.Fatal(err)
	}
	engine := credential.NewEngine(st, sealer)
	ctx := context.Background()
	in := []string{"https://git.example.com/"}
	allowed, err := engine.NormalizeAllowedURLs(&in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.PutInline(ctx, credential.Identity{TenantID: "acme", Scope: "tenant", Name: "forge"}, "tenant-token", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.PutInlineLendTo(ctx, credential.Identity{TenantID: "acme", Scope: "agent", ScopeID: "x/orchestrator", Name: "forge"}, "parent-token", nil, allowed, nil, &lendTo); err != nil {
		t.Fatal(err)
	}
	// The child holds its own "pat", lent to the grandchild: the grandchild's
	// "forge" is not in it, so it must resolve as today.
	childLend := []string{"x/grandchild"}
	if _, err := engine.PutInlineLendTo(ctx, credential.Identity{TenantID: "acme", Scope: "agent", ScopeID: "x/reviewer", Name: "pat"}, "child-pat", nil, allowed, nil, &childLend); err != nil {
		t.Fatal(err)
	}
	if before != nil {
		before(engine)
	}
	probe := &lendProbe{engine: engine}
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{probe}, concurrency.New(4, 4, time.Second), st)
	stopDetachedOnCleanup(t, srv)
	srv.SetCredentialLends(engine.LentTo)
	err = srv.RunOnce(authz.WithMode(ctx, authz.ModeCompat), runner.RunInput{
		Agent: "x/orchestrator", TenantID: "acme", UserID: "webhook-user", CredentialsNoUserScope: noUserScope, LendEligible: noUserScope,
		Segments: []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "start"}}}},
	}, runner.RunCallbacks{})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	return lendRun{probe: probe, st: st}
}

func TestSubAgentLend_AListedChildResolvesTheParentsCredentialInAWebhookRun(t *testing.T) {
	r := runLendTree(t, &config.SpawnList{"x/reviewer"}, []string{"x/reviewer"}, true, nil)
	calls := r.probe.byAgent()
	child := calls["x/reviewer"]
	want := &runident.CredentialLend{Parent: "x/orchestrator", Child: "x/reviewer", Names: []string{"forge"}}
	if !reflect.DeepEqual(child.lend, want) {
		t.Errorf("child lend = %+v, want %+v", child.lend, want)
	}
	if child.err != nil || child.value != "parent-token" {
		t.Errorf("child resolved forge = %q err=%v, want the parent's token", child.value, child.err)
	}
	if p := calls["x/orchestrator"]; p.lend != nil || p.value != "parent-token" {
		t.Errorf("parent: lend=%+v value=%q", p.lend, p.value)
	}
	// One level only: the grandchild is lent the child's own "pat", and its
	// "forge" resolves as today, never through its grandparent.
	g := calls["x/grandchild"]
	if g.lend == nil || g.lend.Parent != "x/reviewer" || !reflect.DeepEqual(g.lend.Names, []string{"pat"}) {
		t.Errorf("grandchild lend = %+v, want pat from x/reviewer", g.lend)
	}
	if g.err != nil || g.value != "tenant-token" {
		t.Errorf("grandchild resolved forge = %q err=%v, want the tenant's as today", g.value, g.err)
	}
	// Persisted on the child's row, for resume and snapshot restore.
	run, err := r.st.GetRun(context.Background(), child.runID)
	if err != nil {
		t.Fatalf("child row: %v", err)
	}
	if !reflect.DeepEqual(run.CredentialLend, want) {
		t.Errorf("child row credential_lend = %+v, want %+v", run.CredentialLend, want)
	}
}

// Every case outside a lend resolves forge exactly as before: the tenant's.
func TestSubAgentLend_UnlentChildrenResolveAsToday(t *testing.T) {
	for name, tc := range map[string]struct {
		spawn       *config.SpawnList
		lendTo      []string
		noUserScope bool
	}{
		"a parent with no spawn list":          {nil, []string{"x/reviewer"}, true},
		"a spawn list that names another only": {&config.SpawnList{"x/*", "-x/reviewer"}, []string{"x/reviewer"}, true},
		"a child not in lend_to":               {&config.SpawnList{"x/reviewer"}, []string{"x/someone-else"}, true},
		"a person's run":                       {&config.SpawnList{"x/reviewer"}, []string{"x/reviewer"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.spawn != nil && !config.SpawnAllows(tc.spawn, "x/reviewer") {
				// The child cannot start at all: assert the lend step itself.
				s := &Server{credLends: func(context.Context, string, string, string) ([]string, error) { return []string{"forge"}, nil }}
				ctx := tools.WithAgentName(context.Background(), "x/orchestrator")
				parent := tools.RunIdentityValue{TenantID: "acme", CredentialsNoUserScope: true, LendEligible: true}
				lend, err := s.childCredentialLend(ctx, parent, tools.RunPolicy{Spawn: tc.spawn}, nameFromAgentTool, "x/reviewer")
				if err != nil || lend != nil {
					t.Errorf("lend = %+v err=%v, want none", lend, err)
				}
				return
			}
			r := runLendTree(t, tc.spawn, tc.lendTo, tc.noUserScope, nil)
			child := r.probe.byAgent()["x/reviewer"]
			if child.lend != nil {
				t.Errorf("child lend = %+v, want none", child.lend)
			}
			if child.err != nil || child.value != "tenant-token" {
				t.Errorf("child resolved forge = %q err=%v, want the tenant's as today", child.value, child.err)
			}
		})
	}
}

// A store fault while reading what the parent lends fails the spawn rather
// than starting a child that would send a lent name to the tenant's
// credential.
func TestSubAgentLend_AStoreFaultFailsTheLendStep(t *testing.T) {
	s := &Server{credLends: func(context.Context, string, string, string) ([]string, error) { return nil, errors.New("db down") }}
	ctx := tools.WithAgentName(context.Background(), "x/orchestrator")
	parent := tools.RunIdentityValue{TenantID: "acme", CredentialsNoUserScope: true, LendEligible: true}
	if _, err := s.childCredentialLend(ctx, parent, tools.RunPolicy{Spawn: &config.SpawnList{"x/reviewer"}}, nameFromAgentTool, "x/reviewer"); err == nil {
		t.Error("a store fault was swallowed")
	}
	// A team walk's member is not lent anything.
	s.credLends = func(context.Context, string, string, string) ([]string, error) { return []string{"forge"}, nil }
	if lend, err := s.childCredentialLend(ctx, parent, tools.RunPolicy{Spawn: &config.SpawnList{"x/reviewer"}}, nameFromDefinition, "x/reviewer"); lend != nil || err != nil {
		t.Errorf("a team member was lent %+v (err %v)", lend, err)
	}
}

// A resumed sub-run keeps what its parent lent it: the row is the only
// record once the parent's run is gone.
func TestResumePausedRuns_AResumedRunKeepsItsCredentialLend(t *testing.T) {
	prov := &identityRecorder{Provider: answeringProvider()}
	srv, _ := makeServer(t, prov, resumeTreeConfig("scripted", "", ""))
	lend := &runident.CredentialLend{Parent: "x/orchestrator", Child: "resumer", Names: []string{"forge"}}
	run := createTreeRun(t, srv, store.RunIdentity{AgentID: "a_lent", CredentialsNoUserScope: true, CredentialLend: lend, LendEligible: true})
	pauseMidTurn(t, srv, run)

	resumeOne(t, srv)
	waitRunStatus(t, srv.store, run.ID, store.RunCompleted)

	seen := prov.identities()
	if len(seen) == 0 {
		t.Fatal("the resumed run never called its model")
	}
	for _, ri := range seen {
		if !reflect.DeepEqual(ri.CredentialLend, lend) {
			t.Errorf("the resumed run called its model with lend %+v, want %+v", ri.CredentialLend, lend)
		}
		if !ri.LendEligible {
			t.Error("the resumed run lost LendEligible")
		}
	}
}

// RFC IK Q3: only a run tree a trigger started with no person behind it
// lends. A person's run whose user scope was withheld later (another user
// sent it a turn) is still a person's tree: neither it, nor its child (whose
// CredentialsNoUserScope is set from the withheld scope), nor that child's
// child records a lend.
func TestSubAgentLend_APersonsRunWithTheWithheldLatchAndItsTreeRecordNothing(t *testing.T) {
	s := &Server{credLends: func(context.Context, string, string, string) ([]string, error) { return []string{"forge"}, nil }}
	policy := tools.RunPolicy{Spawn: &config.SpawnList{"x/*"}}
	latch := &atomic.Bool{}
	latch.Store(true)
	person := tools.RunIdentityValue{TenantID: "acme", UserID: "ana", UserScopeWithheld: latch}
	if !person.NoUserScope() {
		t.Fatal("fixture: the latch should withhold the user scope")
	}
	child := subRunIdentityValue(person, config.AgentDef{}, "a_child", "s_child", "", "", &atomic.Bool{}, "")
	grandchild := subRunIdentityValue(child, config.AgentDef{}, "a_grand", "s_grand", "", "", &atomic.Bool{}, "")
	for _, tc := range []struct {
		name   string
		parent tools.RunIdentityValue
		agent  string
	}{
		{"the person's run", person, "x/orchestrator"},
		{"its child", child, "x/reviewer"},
		{"its grandchild", grandchild, "x/grandchild"},
	} {
		ctx := tools.WithAgentName(context.Background(), tc.agent)
		lend, err := s.childCredentialLend(ctx, tc.parent, policy, nameFromAgentTool, "x/next")
		if err != nil || lend != nil {
			t.Errorf("%s: lend = %+v err=%v, want none in a person's tree", tc.name, lend, err)
		}
	}
	// A webhook run's tree lends, down to the grandchild's parent.
	hook := tools.RunIdentityValue{TenantID: "acme", UserID: "hook-user", CredentialsNoUserScope: true, LendEligible: true}
	hookChild := subRunIdentityValue(hook, config.AgentDef{}, "a_hc", "s_hc", "", "", &atomic.Bool{}, "")
	for name, parent := range map[string]tools.RunIdentityValue{"a webhook run": hook, "its child": hookChild} {
		ctx := tools.WithAgentName(context.Background(), "x/orchestrator")
		if lend, err := s.childCredentialLend(ctx, parent, policy, nameFromAgentTool, "x/next"); err != nil || lend == nil {
			t.Errorf("%s: lend = %+v err=%v, want one", name, lend, err)
		}
	}
}
