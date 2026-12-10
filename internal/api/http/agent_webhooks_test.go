package http

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// webhookProbe records the outbound webhook grant on ctx at each call, which
// is what the Webhook tool reads.
type webhookProbe struct {
	mu   sync.Mutex
	seen [][]string
}

func (p *webhookProbe) Name() string                 { return "probe" }
func (p *webhookProbe) Description() string          { return "" }
func (p *webhookProbe) InputSchema() json.RawMessage { return json.RawMessage(`{}`) }
func (p *webhookProbe) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	p.mu.Lock()
	p.seen = append(p.seen, tools.PolicyOf(ctx).Webhooks.Names)
	p.mu.Unlock()
	return tools.Result{Text: "ok"}, nil
}

func webhookScript(steps ...[]providers.Event) *scriptedProvider {
	return &scriptedProvider{scripts: steps}
}

func webhookCall(id, name, input string) []providers.Event {
	return []providers.Event{
		{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: id, Name: name, Input: []byte(input)}},
		{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{}},
	}
}

func webhookDone() []providers.Event {
	return []providers.Event{{Type: providers.EventText, Text: "done"}, {Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{}}}
}

func webhookRunInput(agent string) runner.RunInput {
	return runner.RunInput{
		Agent: agent, TenantID: "acme", UserID: "bob",
		Segments: []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "start"}}}},
	}
}

// RFC HX D7, the crossing: a top-level run of a static yaml agent holds its
// definition's webhooks, and a sub-agent it spawns holds only the names both
// its own definition lists and its parent holds — [a b c] under [a b] is
// [a b]. The parent's grant is recorded on the child's run for a resume.
func TestRunOnce_WebhooksNarrowFromParentToSubAgent(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "scripted", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"parent": {Model: "stub-model", Tools: []string{"Agent", "probe"}, SystemPrompt: "parent", Webhooks: []string{"a", "b"}},
			"child":  {Model: "stub-model", Tools: []string{"probe"}, SystemPrompt: "child", Webhooks: []string{"a", "b", "c"}},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	prov := webhookScript(
		webhookCall("tu1", "probe", `{}`),                             // parent
		webhookCall("tu2", "Agent", `{"name":"child","prompt":"go"}`), // parent
		webhookCall("tu3", "probe", `{}`),                             // child
		webhookDone(),                                                 // child
		webhookDone(),                                                 // parent
	)
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "webhooks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	probe := &webhookProbe{}
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{probe}, concurrency.New(4, 4, time.Second), st)
	if err := srv.RunOnce(authz.WithMode(context.Background(), authz.ModeCompat), webhookRunInput("parent"), runner.RunCallbacks{}); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	if len(probe.seen) != 2 {
		t.Fatalf("probe calls = %d, want 2 (parent and child)", len(probe.seen))
	}
	if got := probe.seen[0]; !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("parent's webhooks = %v, want [a b]", got)
	}
	if got := probe.seen[1]; !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("child's webhooks = %v, want [a b] (its own [a b c] narrowed to the parent's)", got)
	}

	runs, _, err := st.ListRunsByUser(context.Background(), "acme", "bob", nil, 10, "")
	if err != nil {
		t.Fatalf("ListRunsByUser: %v", err)
	}
	var child *store.Run
	for i := range runs {
		if runs[i].Agent == "child" {
			child = &runs[i]
		}
	}
	if child == nil {
		t.Fatalf("no child run among %d runs", len(runs))
	}
	rec, ok := decodeRunConfig(child.RunConfig)
	if !ok || rec.Spawn == nil {
		t.Fatalf("child run has no spawn record: %s", child.RunConfig)
	}
	if !slices.Equal(rec.Spawn.Webhooks, []string{"a", "b"}) {
		t.Errorf("recorded parent webhooks = %v, want [a b]", rec.Spawn.Webhooks)
	}
}

// An agent that lists no webhooks holds none, and a parent that holds none
// passes none on to a child that lists some.
func TestRunOnce_WebhooksDefaultToNone(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "scripted", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"parent": {Model: "stub-model", Tools: []string{"Agent", "probe"}, SystemPrompt: "parent"},
			"child":  {Model: "stub-model", Tools: []string{"probe"}, SystemPrompt: "child", Webhooks: []string{"a"}},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	prov := webhookScript(
		webhookCall("tu1", "probe", `{}`),
		webhookCall("tu2", "Agent", `{"name":"child","prompt":"go"}`),
		webhookCall("tu3", "probe", `{}`),
		webhookDone(),
		webhookDone(),
	)
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "webhooks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	probe := &webhookProbe{}
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{probe}, concurrency.New(4, 4, time.Second), st)
	if err := srv.RunOnce(authz.WithMode(context.Background(), authz.ModeCompat), webhookRunInput("parent"), runner.RunCallbacks{}); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if len(probe.seen) != 2 {
		t.Fatalf("probe calls = %d, want 2", len(probe.seen))
	}
	for i, who := range []string{"parent (lists none)", "child (its parent holds none)"} {
		if len(probe.seen[i]) != 0 {
			t.Errorf("%s holds webhooks %v, want none", who, probe.seen[i])
		}
	}
}

// A runtime-authored agent — a stored AgentDef row, as the AgentDef tool's
// create writes it — runs holding the webhooks its definition lists.
func TestRunOnce_StoredAgentDefinitionCarriesItsWebhooks(t *testing.T) {
	cfg := &config.Config{
		Defaults:    config.Defaults{Provider: "scripted", Model: "stub-model"},
		Agents:      map[string]config.AgentDef{},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "webhooks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	putAgentDef(t, st, "def_caller", "caller", 1,
		`{"provider":"scripted","model":"stub-model","system_prompt":"call","tools":["probe"],"webhooks":["deploy","notify"]}`, true)
	prov := webhookScript(webhookCall("tu1", "probe", `{}`), webhookDone())
	probe := &webhookProbe{}
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{probe}, concurrency.New(4, 4, time.Second), st)
	in := webhookRunInput("caller")
	in.TenantID = ""
	if err := srv.RunOnce(authz.WithMode(context.Background(), authz.ModeCompat), in, runner.RunCallbacks{}); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if len(probe.seen) != 1 {
		t.Fatalf("probe calls = %d, want 1", len(probe.seen))
	}
	if got := probe.seen[0]; !slices.Equal(got, []string{"deploy", "notify"}) {
		t.Errorf("stored agent's webhooks = %v, want [deploy notify]", got)
	}
}

// A resume rebuilds the grant the run had live: a top-level run its
// definition's (nil: agentRunPolicy reads it), a sub-run its definition's
// narrowed again to the recorded parent's. A record without the field means
// the parent held none, and a sub-run with no record fails closed.
func TestResumedWebhooks_SubRunIsNarrowedAgainstItsRecordedParent(t *testing.T) {
	def := config.AgentDef{Webhooks: []string{"a", "b", "c"}}
	top := store.Run{ID: "r1"}
	sub := store.Run{ID: "r2", ParentRunID: "r1"}
	grant := func(names ...string) *tools.WebhookGrant { return &tools.WebhookGrant{Names: names} }
	for _, tc := range []struct {
		name string
		run  store.Run
		rec  *spawnRecord
		want *tools.WebhookGrant
	}{
		{"top-level run reads its definition", top, nil, nil},
		{"sub-run narrowed to its parent", sub, &spawnRecord{Webhooks: []string{"a", "b"}}, grant("a", "b")},
		{"sub-run whose parent held none", sub, &spawnRecord{}, grant()},
		{"sub-run with no record fails closed", sub, nil, grant()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := resumedWebhooks(tc.run, tc.rec, def)
			if (got == nil) != (tc.want == nil) || (got != nil && !slices.Equal(got.Names, tc.want.Names)) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
	// The spawn record carries the grant through JSON, and none is not
	// written at all.
	for _, in := range [][]string{nil, {"a", "b"}} {
		raw, err := json.Marshal(spawnRecord{Webhooks: in})
		if err != nil {
			t.Fatal(err)
		}
		var out spawnRecord
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(out.Webhooks, in) {
			t.Errorf("%v round-tripped as %v (%s)", in, out.Webhooks, raw)
		}
	}
}

// An agent registered over MCP (register_agent) keeps its webhooks grant, as
// an AgentDef does, and a list config.ValidateAgentWebhooks refuses is
// refused here too.
func TestRegisterAgent_WebhooksRoundTrip(t *testing.T) {
	cfg := &config.Config{
		Defaults:    config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents:      map[string]config.AgentDef{},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "dyn.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	srv := New(cfg, &stubResolver{p: &stubProvider{}}, []tools.Tool{}, concurrency.New(4, 4, time.Second), st)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for name, declared := range map[string][]string{"dyn-two": {"deploy", "notify"}, "dyn-none": nil} {
		if _, err := srv.RegisterAgent(ctx, connector.RegisterAgentRequest{
			Name: name, SystemPrompt: "send", Tools: []string{"Webhook"}, Provider: "stub", Model: "stub-model",
			Webhooks: declared, TTLSeconds: 600,
		}); err != nil {
			t.Fatalf("RegisterAgent %s: %v", name, err)
		}
		def, ok := lookup.Agent(ctx, st, cfg, "", name)
		if !ok {
			t.Fatalf("%s not found after RegisterAgent", name)
		}
		if got, want := strings.Join(def.Webhooks, ","), strings.Join(declared, ","); got != want {
			t.Errorf("%s: Webhooks = %q, want %q", name, got, want)
		}
	}

	for _, bad := range [][]string{{"Deploy"}, {"deploy", "deploy"}, {"dep*"}} {
		if _, err := srv.RegisterAgent(ctx, connector.RegisterAgentRequest{
			Name: "dyn-bad", SystemPrompt: "send", Tools: []string{"Webhook"}, Provider: "stub", Model: "stub-model",
			Webhooks: bad,
		}); err == nil || !strings.Contains(err.Error(), "webhooks") {
			t.Errorf("RegisterAgent with webhooks %v: err = %v, want a webhooks refusal", bad, err)
		}
	}
}
