package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/help"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// fakeTool is a minimal tools.Tool used for the Context tool's
// catalog tests. Name + Description + InputSchema are caller-supplied;
// Execute is a no-op (Context never calls Execute on its catalog).
type fakeTool struct {
	NameVal   string
	DescVal   string
	SchemaVal string
}

func (f *fakeTool) Name() string                 { return f.NameVal }
func (f *fakeTool) Description() string          { return f.DescVal }
func (f *fakeTool) InputSchema() json.RawMessage { return json.RawMessage(f.SchemaVal) }
func (f *fakeTool) Execute(context.Context, json.RawMessage) (tools.Result, error) {
	return tools.Result{}, nil
}

func contextFixture(t *testing.T) (*Context, context.Context) {
	t.Helper()
	tool := &Context{
		Tools: []tools.Tool{
			&fakeTool{NameVal: "Read", DescVal: "Read a file", SchemaVal: `{"type":"object"}`},
			&fakeTool{NameVal: "Memory", DescVal: "Persistent KV", SchemaVal: `{"type":"object"}`},
			&fakeTool{NameVal: "Context", DescVal: "Introspect", SchemaVal: `{"type":"object"}`},
			&fakeTool{NameVal: "Bash", DescVal: "Run shell", SchemaVal: `{"type":"object"}`},
			&fakeTool{NameVal: "mcp__jobs__patchApp", DescVal: "MCP", SchemaVal: `{"type":"object"}`},
		},
	}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "researcher")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{
		AgentID:    "a_test",
		UserID:     "alice",
		TenantID:   "acme",
		UserTier:   "medium",
		AgentDefID: "def_abc",
	})
	ctx = tools.WithRunID(ctx, "r_test123")
	ctx = tools.WithResolvedProvider(ctx, "anthropic")
	ctx = tools.WithResolvedModel(ctx, "claude-opus-4-test")
	temp := 0.7
	ctx = tools.WithResolvedSampling(ctx, &config.Sampling{Temperature: &temp})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Tools = []string{"Read", "Memory", "Context", "mcp__jobs__patchApp"} })
	return tool, ctx
}

// ---- self ----

// What op=self answers, by dotted path. A key whose setting is absent is left
// out, so that it does not read as an empty or broken setting; the identity
// keys are always there, empty when unset, so a caller can rely on the shape.
func TestContextTool_SelfReports(t *testing.T) {
	fixture, run := contextFixture(t)
	bare := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_x"})
	withEnv := func(env config.Env) *Context { return &Context{Cfg: &config.Config{Env: env}} }
	enabled := true

	for _, tc := range []struct {
		rule   string
		tool   *Context
		ctx    context.Context
		want   map[string]any
		absent []string
	}{
		{"the run's identity and routing", fixture, run, map[string]any{
			"agent_name": "researcher",
			"agent_id":   "a_test",
			"user_id":    "alice",
			// The RFC L isolation boundary the agent acts within.
			"tenant_id":    "acme",
			"user_tier":    "medium",
			"agent_def_id": "def_abc",
			// An agent passes it on through Channel messages, for another to
			// call Evaluation.submit, which takes a run_id.
			"run_id":   "r_test123",
			"provider": "anthropic",
			"model":    "claude-opus-4-test",
			// So that a self-evolving agent can read its own temperature.
			"sampling.temperature": 0.7,
		}, nil},
		{"nothing set", &Context{}, context.Background(), map[string]any{
			"agent_name": "", "agent_def_id": "", "provider": "", "model": "",
			// RFC AH Phase 3 retired the legacy jail and its `sandbox`
			// block: no volume bound means no filesystem.
			"filesystem": "none — no volume bound; Read/Write/Edit/Glob/Grep refuse. Bind a volume via the agent's `volumes:` list (operator declares the universe in the top-level `volumes:` config).",
		}, []string{"sandbox", "sampling", "compaction", "context", "context_distill_declined", "max_context_tokens",
			"network", "principal", "loomcycle", "run_budget", "tool_choice", "output_format"}},

		// RFC CJ: an agent can read its own cap before the first turn ends. The
		// effective window, which tools size their output by, is not that cap.
		{"the configured context cap", fixture, tools.WithEffectiveContextWindow(tools.WithMaxContextTokens(run, 131072), 32768),
			map[string]any{"max_context_tokens": float64(131072)}, nil},
		{"an effective window is not a cap", fixture, tools.WithEffectiveContextWindow(run, 32768),
			nil, []string{"max_context_tokens"}},
		{"the compaction settings", &Context{}, tools.UpdateRunPolicy(bare, func(rp *tools.RunPolicy) { rp.Compaction = &config.Compaction{Enabled: &enabled} }),
			map[string]any{"compaction.enabled": true}, nil},
		{"how full the context is", &Context{}, tools.WithContextUsage(bare, 160000, 200000),
			map[string]any{"context.used_tokens": float64(160000), "context.max_tokens": float64(200000), "context.used_pct": float64(80)}, nil},

		// So that an agent at 99% of its window can tell "compacting will
		// help" from "compacting already isn't working". The message is the
		// actionable half: knowing only "declined", it can repeat op=compact
		// forever.
		{"the last distillation that declined", &Context{}, tools.WithLastDistill(bare, tools.LastDistillValue{
			Mode: "recap", Reason: "split_declined", Message: "context.keep_last_n 6 pins all 7 message(s)",
		}), map[string]any{
			"context_distill_declined.mode":    "recap",
			"context_distill_declined.reason":  "split_declined",
			"context_distill_declined.message": "context.keep_last_n 6 pins all 7 message(s)",
		}, nil},
		{"an empty decline is none", &Context{}, tools.WithLastDistill(bare, tools.LastDistillValue{}),
			nil, []string{"context_distill_declined"}},

		{"the operator's hosts when the caller gave none", withEnv(config.Env{HTTPHostAllowlist: []string{"api.example.com", "docs.example.com"}}), run,
			map[string]any{"network.source": "operator_default", "network.allowed_hosts": []any{"api.example.com", "docs.example.com"}}, nil},
		{"the caller's hosts over the operator's", withEnv(config.Env{HTTPHostAllowlist: []string{"operator-floor.example.com"}}),
			tools.UpdateRunPolicy(run, func(rp *tools.RunPolicy) {
				rp.Hosts = tools.HostPolicyValue{AllowedHosts: []string{"caller.example.com"}, HasList: true}
			}),
			map[string]any{"network.source": "caller", "network.allowed_hosts": []any{"caller.example.com"}}, nil},

		// The credential an MCP agent came in with, never its bearer.
		{"the principal", &Context{}, auth.WithPrincipal(bare, auth.Principal{
			TenantID: "acme", Subject: "tok-acme-svc", Scopes: []string{auth.ScopeTenant, auth.ScopeRunsCreate},
			TokenDefID: "def_marketing", TokenSuffix: "ab12cd",
		}), map[string]any{
			"principal.subject":      "tok-acme-svc",
			"principal.tenant_id":    "acme",
			"principal.token_def_id": "def_marketing",
			"principal.token_suffix": "ab12cd",
			"principal.is_admin":     false,
			"principal.legacy":       false,
			"principal.scopes":       []any{auth.ScopeTenant, auth.ScopeRunsCreate},
			"principal.authority":    auth.AuthorityFrozen, // minted without inherit
		}, nil},
		// RFC EY §8: the scopes are the user's current access_mode's, not
		// fixed on the token.
		{"an inherit token's authority", &Context{}, auth.WithPrincipal(bare, auth.Principal{
			TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeUser}, TokenDefID: "def_alice", InheritsAuthority: true,
		}), map[string]any{"principal.authority": auth.AuthorityInherit}, nil},

		{"the server's public address", withEnv(config.Env{ListenAddr: "0.0.0.0:8787", PublicURL: "https://loomcycle.example.com", A2APublicBaseURL: "https://a2a.example.com"}), bare,
			map[string]any{"server.listen_addr": "0.0.0.0:8787", "server.url": "https://loomcycle.example.com"}, nil},
		{"the A2A address without LOOMCYCLE_PUBLIC_URL", withEnv(config.Env{ListenAddr: "127.0.0.1:8787", A2APublicBaseURL: "https://a2a.example.com"}), bare,
			map[string]any{"server.listen_addr": "127.0.0.1:8787", "server.url": "https://a2a.example.com"}, nil},
		// So that a client can tell whether this deployment has a feature.
		// main() passes the values on, so op=self and --version agree.
		{"the build", &Context{Build: BuildInfo{Version: "v1.34.0", Commit: "abc1234", Time: "2026-07-25T10:00:00Z"}}, bare,
			map[string]any{"loomcycle.version": "v1.34.0", "loomcycle.commit": "abc1234", "loomcycle.build_time": "2026-07-25T10:00:00Z"}, nil},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			out := mustDef(t, tc.tool, tc.ctx, `{"op":"self"}`)
			for path, want := range tc.want {
				if got := atPath(out, path); !reflect.DeepEqual(got, want) {
					t.Errorf("%s = %v (%T), want %v", path, got, got, want)
				}
			}
			for _, key := range tc.absent {
				if v, has := out[key]; has {
					t.Errorf("%s = %v, want no such key", key, v)
				}
			}
			if text := fmt.Sprint(out); strings.Contains(text, "Bearer") || strings.Contains(strings.ToLower(text), "secret") {
				t.Errorf("the answer holds a secret-looking field: %s", text)
			}
		})
	}
}

// A model-driven run bounded by its own max_wall_seconds has no time budget to
// report, but it can still see the limit and how much of it is gone. A run
// with neither reports no run_budget.
func TestContextTool_SelfReportsARunsOwnWallLimit(t *testing.T) {
	tool, ctx := contextFixture(t)
	if res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`)); decodeResult(t, res.Text)["run_budget"] != nil {
		t.Fatalf("a run with no clock reports a run_budget: %s", res.Text)
	}
	clock := providers.NewRunClock(time.Now(), providers.RunClockState{Wall: 20 * time.Second})
	clock.SetWallLimit(60 * time.Second)
	res, _ := tool.Execute(providers.WithRunClock(ctx, clock), json.RawMessage(`{"op":"self"}`))
	if res.IsError {
		t.Fatalf("self: %s", res.Text)
	}
	rb, _ := decodeResult(t, res.Text)["run_budget"].(map[string]any)
	if rb["wall_limit_ms"] != float64(60000) {
		t.Errorf("run_budget = %v, want wall_limit_ms 60000", rb)
	}
	if elapsed, _ := rb["wall_elapsed_ms"].(float64); elapsed < 20000 || elapsed > 25000 {
		t.Errorf("wall_elapsed_ms = %v, want about 20000", rb["wall_elapsed_ms"])
	}
	if _, has := rb["budget_ms"]; has {
		t.Errorf("a run with no time budget reports one: %v", rb)
	}
}

// TestSandboxedToolPaths_DescribedRelative is the regression guard for the
// root-cause fix: the file/exec tools must describe their path params as
// RELATIVE to the sandbox root, not "Absolute file path" (which led jailed
// agents to pass host paths that resolve outside the root).
func TestSandboxedToolPaths_DescribedRelative(t *testing.T) {
	cases := []struct {
		name   string
		schema string
	}{
		{"Read", string((&Read{}).InputSchema())},
		{"Write", string((&Write{}).InputSchema())},
		{"Edit", string((&Edit{}).InputSchema())},
	}
	for _, c := range cases {
		if strings.Contains(c.schema, "Absolute file path") {
			t.Errorf("%s schema still says %q — should describe paths as RELATIVE to the root", c.name, "Absolute file path")
		}
		if !strings.Contains(c.schema, "RELATIVE") {
			t.Errorf("%s schema should mention RELATIVE path guidance, got: %s", c.name, c.schema)
		}
	}
}

// op=self reads tool_choice / output_format from what the loop LAST published,
// not from a value fixed when the ctx was built: the loop publishes again when
// a first_call is spent after the call, and op=self runs after that call.
func TestContextTool_SelfReportsThePublishedAnswerShape(t *testing.T) {
	tool := &Context{}
	var shape atomic.Pointer[tools.AnswerShape]
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_x"})
	ctx = tools.WithAnswerShape(ctx, &shape)

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	if out := decodeResult(t, res.Text); out["tool_choice"] != nil || out["output_format"] != nil {
		t.Errorf("nothing published yet, but op=self reported %v / %v", out["tool_choice"], out["output_format"])
	}

	shape.Store(&tools.AnswerShape{
		ToolChoice: &tools.ToolChoiceReport{Mode: "none", Until: "first_call", InEffect: true},
		OutputFormat: &tools.OutputFormatReport{Type: "json_schema", Name: "output",
			Schema: map[string]any{"type": "object"}, Enforcement: tools.EnforcementGrammar},
	})
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	out := decodeResult(t, res.Text)
	tc, _ := out["tool_choice"].(map[string]any)
	if tc["mode"] != "none" || tc["in_effect"] != true || tc["enforced"] != false {
		t.Errorf("tool_choice = %v", out["tool_choice"])
	}
	of, _ := out["output_format"].(map[string]any)
	if of["enforcement"] != "grammar" || of["name"] != "output" {
		t.Errorf("output_format = %v", out["output_format"])
	}
}

// op=compact sets the loop's compact-request flag; without one wired it errors.
func TestContextTool_CompactSetsFlag(t *testing.T) {
	tool := &Context{}
	var flag atomic.Bool
	ctx := tools.WithCompactRequest(authz.WithMode(context.Background(), authz.ModeCompat), &flag)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"compact"}`))
	if res.IsError {
		t.Fatalf("op=compact errored with a flag wired: %s", res.Text)
	}
	if !flag.Load() {
		t.Error("op=compact did not set the compact-request flag")
	}
	wantRefused(t, execDef(t, tool, context.Background(), `{"op":"compact"}`), "op=compact in a run without compaction", "compaction is not available")
}

// ---- tools ----

// The agent's own tools with the class of what each may affect, by name. Bash
// is in the catalog but not in the run policy's Tools.
func TestContextTool_ToolsListsTheAgentsOwnSortedByName(t *testing.T) {
	tool, ctx := contextFixture(t)
	out := mustDef(t, tool, ctx, `{"op":"tools"}`)
	var got []string
	for _, e := range out["tools"].([]any) {
		got = append(got, fmt.Sprint(atPath(e, "name"), " ", atPath(e, "side_effect_class")))
	}
	want := []string{"Context pure", "Memory state", "Read filesystem", "mcp__jobs__patchApp unknown"}
	if !reflect.DeepEqual(got, want) || out["count"] != float64(4) {
		t.Errorf("tools = %q (count %v), want %q", got, out["count"], want)
	}
}

func TestContextTool_ToolsWithoutCtxDisclosesNothing(t *testing.T) {
	// c.Tools is the runtime-wide CATALOG — the server points the shared Context
	// tool at its complete tool set. So "no allowlist on ctx" is a runtime
	// misconfiguration, and the only safe reading of it is "disclose nothing".
	//
	// This test asserted the opposite until the disclosure filter was fixed: the
	// fallback showed the full catalog, which is the wrong direction for a filter
	// whose entire job is to keep an agent's introspection inside its own grant.
	// Convenient in a unit test, and a silent enumeration of every tool in the
	// deployment anywhere the stamp was ever missed.
	tool := &Context{Tools: []tools.Tool{
		&fakeTool{NameVal: "Read", DescVal: "x", SchemaVal: `{}`},
		&fakeTool{NameVal: "Bash", DescVal: "x", SchemaVal: `{}`},
	}}
	res, _ := tool.Execute(context.Background(), json.RawMessage(`{"op":"tools"}`))
	out := decodeResult(t, res.Text)
	if out["count"].(float64) != 0 {
		t.Errorf("count = %v, want 0 — an unstamped ctx must not enumerate the catalog", out["count"])
	}
}

// ---- doc ----

func TestContextTool_DocReturnsFullSchema(t *testing.T) {
	tool, ctx := contextFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"doc","name":"Read"}`))
	if res.IsError {
		t.Fatalf("doc: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["name"] != "Read" {
		t.Errorf("name = %v, want Read", out["name"])
	}
	if out["description"] != "Read a file" {
		t.Errorf("description = %v, want \"Read a file\"", out["description"])
	}
	if out["input_schema"] == nil {
		t.Error("input_schema missing")
	}
}

// ---- permissions ----

func TestContextTool_PermissionsBundle(t *testing.T) {
	tool, ctx := contextFixture(t)
	// Attach a host policy + memory policy so they appear in the output.
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Hosts = tools.HostPolicyValue{
			AllowedHosts: []string{"api.example.com"},
			HasList:      true,
		}
	})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Memory = tools.MemoryPolicyValue{
			AllowedScopes: []string{"agent", "user"},
			QuotaBytes:    1024,
		}
	})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Channel = tools.ChannelPolicyValue{
			Publish:   []string{"findings"},
			Subscribe: []string{"findings"},
		}
	})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.AgentDef = tools.AgentDefPolicyValue{
			Scopes:   []string{"self"},
			SelfName: "researcher",
		}
	})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Skill = tools.SkillPolicyValue{
			Granted:  true,
			Patterns: []string{"doc/*"},
		}
	})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Evaluation = tools.EvaluationPolicyValue{
			Scopes: []string{"submit_self", "read_any"},
		}
	})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Crypto = tools.CryptoPolicyValue{Scopes: []string{"user"}} })

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"permissions"}`))
	if res.IsError {
		t.Fatalf("permissions: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if got := out["tools"].([]any); len(got) != 4 {
		t.Errorf("tools len = %d, want 4", len(got))
	}
	if hp := out["host_policy"].(map[string]any); hp["has_list"].(bool) != true {
		t.Error("host_policy.has_list != true")
	}
	if mem := out["memory"].(map[string]any); mem["quota_bytes"].(float64) != 1024 {
		t.Errorf("memory.quota_bytes = %v, want 1024", mem["quota_bytes"])
	}
	if ch := out["channels"].(map[string]any); len(ch["publish"].([]any)) != 1 {
		t.Errorf("channels.publish len = %d, want 1", len(ch["publish"].([]any)))
	}
	if adScopes := out["agent_def_scopes"].([]any); adScopes[0] != "self" {
		t.Errorf("agent_def_scopes[0] = %v, want self", adScopes[0])
	}
	if skills := out["skills"].([]any); skills[0] != "doc/*" {
		t.Errorf("skills[0] = %v, want doc/* (RFC BA allowlist)", skills[0])
	}
	if cs, _ := out["crypto_scopes"].([]any); len(cs) != 1 || cs[0] != "user" {
		t.Errorf("crypto_scopes = %v, want [user]", out["crypto_scopes"])
	}
}

// ---- dispatch ----

func TestContextTool_Refusals(t *testing.T) {
	tool, ctx := contextFixture(t)
	wantCallsRefused(t, tool, ctx, []refusedCall{
		{"not JSON", `{not json`, "invalid input JSON"},
		{"no op", `{}`, "missing required field: op"},
		{"an unknown op", `{"op":"frob"}`, `unknown op "frob"`},
		{"doc without a name", `{"op":"doc"}`, "missing required field: name"},
		{"doc of a tool there is not", `{"op":"doc","name":"Nonexistent"}`, `tool "Nonexistent" not found`},
		// Bash is in the catalog; its documentation must not leak.
		{"doc of a tool the agent does not hold", `{"op":"doc","name":"Bash"}`, `tool "Bash" is not in this agent's tools`},
		{"help without a help registry", `{"op":"help"}`, "help: not configured"},
		{"agents without a config", `{"op":"agents"}`, "agents: not configured"},
		{"lineage without a store", `{"op":"lineage","def_id":"x"}`, "lineage: not configured"},
		{"evaluations without a store", `{"op":"evaluations","def_id":"x"}`, "evaluations: not configured"},
	})
	withStore, _, ctx, _, _, _ := substrateFixture(t)
	wantCallsRefused(t, withStore, ctx, []refusedCall{
		{"lineage without a def_id", `{"op":"lineage"}`, "missing required field: def_id"},
		{"lineage of a def there is not", `{"op":"lineage","def_id":"def_nope_does_not_exist"}`, `"def_nope_does_not_exist" not found`},
		{"evaluations without a def_id", `{"op":"evaluations"}`, "missing required field: def_id"},
	})
}

// ---- agents / lineage / evaluations fixtures + tests (PR 2) ----

// substrateFixture builds a Context tool with Cfg + an in-memory
// sqlite store seeded with two agent_defs rows (a v1 + a v2-child)
// for a per-test unique name, and one Evaluation row against v2.
//
// The `:memory:` sqlite DSN uses `cache=shared`, so every Open returns
// the same physical database within one test process — subtests share
// state. Defeating that requires either a per-test file:: DSN or
// per-test unique keys. We pick unique keys (per t.Name()) so the
// fixture remains race-clean across subtests without filesystem
// shenanigans.
func substrateFixture(t *testing.T) (*Context, store.Store, context.Context, string, string, string) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	// `:memory:` with cache=shared persists for the lifetime of any
	// open connection — without explicit Close, later tests that
	// reopen `:memory:` see stale rows. Registering the close on
	// t.Cleanup ensures the connection pool drains at test exit.
	t.Cleanup(func() { _ = s.Close() })
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)

	// Per-test unique IDs so subtests don't collide on the shared
	// in-memory DB. t.Name() is unique per subtest.
	suffix := strings.ReplaceAll(t.Name(), "/", "_")
	suffix = strings.ReplaceAll(suffix, "TestContextTool_", "")
	agentName := "researcher_" + suffix
	v1ID := "def_v1_" + suffix
	v2ID := "def_v2_" + suffix

	v1, err := s.AgentDefCreate(ctx, store.AgentDefRow{
		DefID:      v1ID,
		Name:       agentName,
		Definition: json.RawMessage(`{"system_prompt":"v1"}`),
	})
	if err != nil {
		t.Fatalf("AgentDefCreate v1: %v", err)
	}
	v2, err := s.AgentDefCreate(ctx, store.AgentDefRow{
		DefID:       v2ID,
		Name:        agentName,
		ParentDefID: v1.DefID,
		Definition:  json.RawMessage(`{"system_prompt":"v2"}`),
		Description: "experimental",
	})
	if err != nil {
		t.Fatalf("AgentDefCreate v2: %v", err)
	}
	if err := s.AgentDefSetActive(ctx, "", agentName, v2.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("AgentDefSetActive: %v", err)
	}

	sess, _ := s.CreateSession(ctx, "t", agentName, "alice")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_eval", AgentDefID: v2.DefID})
	_, _ = s.EvaluationSubmit(ctx, store.EvaluationRow{
		EvalID:      "eval_" + suffix,
		RunID:       run.ID,
		DefID:       v2.DefID,
		Score:       0.8,
		EmitterRole: "self",
	})

	cfg := &config.Config{
		Agents: map[string]config.AgentDef{
			agentName: {
				Tier:     "low",
				Provider: "anthropic",
				Model:    "claude-haiku-4-5",
				Tools:    []string{"Read", "Context"},
			},
			"qa_" + suffix: {
				Tier:  "middle",
				Tools: []string{"Read"},
			},
		},
	}
	tool := &Context{
		Tools: []tools.Tool{
			&fakeTool{NameVal: "Read", DescVal: "Read a file", SchemaVal: `{}`},
			&fakeTool{NameVal: "Context", DescVal: "Introspect", SchemaVal: `{}`},
		},
		Cfg:   cfg,
		Store: s,
	}
	runCtx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), agentName)
	runCtx = tools.WithRunIdentity(runCtx, tools.RunIdentityValue{AgentID: "a_test", UserID: "alice"})
	runCtx = tools.UpdateRunPolicy(runCtx, func(rp *tools.RunPolicy) { rp.Tools = []string{"Read", "Context"} })
	return tool, s, runCtx, agentName, v1.DefID, v2.DefID
}

// ---- agents ----

func TestContextTool_AgentsListsThemByNameWithTheActiveDef(t *testing.T) {
	tool, _, ctx, agentName, _, v2ID := substrateFixture(t)
	other := strings.Replace(agentName, "researcher_", "qa_", 1)
	for _, tc := range []struct {
		rule, call string
		want       []string // name and active_def_id
	}{
		{"all", `{"op":"agents"}`, []string{other + " ", agentName + " " + v2ID}},
		{"those with the prefix", `{"op":"agents","prefix":"researcher_"}`, []string{agentName + " " + v2ID}},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			out := mustDef(t, tool, ctx, tc.call)
			var got []string
			for _, a := range out["agents"].([]any) {
				active, _ := atPath(a, "active_def_id").(string)
				got = append(got, fmt.Sprint(atPath(a, "name"), " ", active))
			}
			if !reflect.DeepEqual(got, tc.want) || out["count"] != float64(len(tc.want)) {
				t.Errorf("agents = %q (count %v), want %q", got, out["count"], tc.want)
			}
		})
	}
}

// ---- lineage ----

func TestContextTool_LineageWalksBothWays(t *testing.T) {
	tool, _, ctx, _, v1ID, v2ID := substrateFixture(t)
	for _, tc := range []struct {
		rule, defID            string
		ancestors, descendants []string
	}{
		{"from the root", v1ID, nil, []string{v2ID}},
		{"from the child", v2ID, []string{v1ID}, nil},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			out := mustDef(t, tool, ctx, `{"op":"lineage","def_id":"`+tc.defID+`"}`)
			if got := atPath(out, "root.def_id"); got != tc.defID {
				t.Errorf("root = %v, want the def asked for, %s", got, tc.defID)
			}
			for key, want := range map[string][]string{"ancestors": tc.ancestors, "descendants": tc.descendants} {
				var got []string
				rows, _ := out[key].([]any)
				for _, r := range rows {
					got = append(got, fmt.Sprint(atPath(r, "def_id")))
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s = %v, want %v", key, got, want)
				}
			}
		})
	}
}

// PR 2 review fix: lineage BFS caps total node count (not just
// depth) so a high-fan-out lineage doesn't blow up the response.
// Seed > maxDescendants children and verify truncated=true.
func TestContextTool_LineageTruncatesAtNodeCap(t *testing.T) {
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	suffix := strings.ReplaceAll(t.Name(), "/", "_")

	root, _ := s.AgentDefCreate(ctx, store.AgentDefRow{
		DefID:      "def_root_" + suffix,
		Name:       "fanout_" + suffix,
		Definition: json.RawMessage(`{}`),
	})
	// Create > 500 children (the maxDescendants cap). Just barely
	// over the cap is enough to trigger truncation.
	for i := 0; i < 510; i++ {
		_, err := s.AgentDefCreate(ctx, store.AgentDefRow{
			DefID:       fmt.Sprintf("def_child_%d_%s", i, suffix),
			Name:        "fanout_" + suffix,
			ParentDefID: root.DefID,
			Definition:  json.RawMessage(`{}`),
		})
		if err != nil {
			t.Fatalf("seed child %d: %v", i, err)
		}
	}

	tool := &Context{Cfg: &config.Config{}, Store: s}
	res, _ := tool.Execute(context.Background(), json.RawMessage(`{"op":"lineage","def_id":"`+root.DefID+`"}`))
	if res.IsError {
		t.Fatalf("lineage: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	desc := out["descendants"].([]any)
	if len(desc) != 500 {
		t.Errorf("descendants len = %d, want 500 (the cap)", len(desc))
	}
	if !out["truncated"].(bool) {
		t.Error("truncated should be true when cap hit")
	}
}

// ---- evaluations ----

func TestContextTool_EvaluationsAggregatesTheDefsScores(t *testing.T) {
	tool, _, ctx, _, v1ID, v2ID := substrateFixture(t)
	out := mustDef(t, tool, ctx, `{"op":"evaluations","def_id":"`+v2ID+`"}`)
	if out["def_id"] != v2ID || out["count"] != float64(1) || atPath(out, "score.mean") != 0.8 {
		t.Errorf("v2 = %v, want its one score, 0.8", out)
	}
	if out = mustDef(t, tool, ctx, `{"op":"evaluations","def_id":"`+v1ID+`"}`); out["count"] != float64(0) {
		t.Errorf("v1 count = %v, want 0: nobody scored it", out["count"])
	}
}

// ---- tenant boundary on def reads by id ----

// tenantDefsFixture adds, beside substrateFixture's shared ("") v1→v2 chain, a
// private def in tenant-a and tenant-a's fork of the shared v1. It returns a
// tenant-b run ctx.
func tenantDefsFixture(t *testing.T) (tool *Context, tenantB context.Context, sharedV1, privateA, forkA string) {
	t.Helper()
	tool, s, _, _, v1ID, _ := substrateFixture(t)
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	suffix := strings.ReplaceAll(t.Name(), "/", "_")
	privateA = "def_private_a_" + suffix
	forkA = "def_fork_a_" + suffix
	if _, err := s.AgentDefCreate(ctx, store.AgentDefRow{
		DefID: privateA, TenantID: "tenant-a", Name: "pricing_" + suffix,
		Definition: json.RawMessage(`{"system_prompt":"a"}`),
	}); err != nil {
		t.Fatalf("AgentDefCreate private: %v", err)
	}
	shared, err := s.AgentDefGet(ctx, v1ID)
	if err != nil {
		t.Fatalf("AgentDefGet v1: %v", err)
	}
	if _, err := s.AgentDefCreate(ctx, store.AgentDefRow{
		DefID: forkA, TenantID: "tenant-a", Name: shared.Name, ParentDefID: v1ID,
		Definition: json.RawMessage(`{"system_prompt":"a-fork"}`),
	}); err != nil {
		t.Fatalf("AgentDefCreate fork: %v", err)
	}
	sess, _ := s.CreateSession(ctx, "tenant-a", "pricing_"+suffix, "alice")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_eval", AgentDefID: privateA})
	if _, err := s.EvaluationSubmit(ctx, store.EvaluationRow{
		EvalID: "eval_a_" + suffix, RunID: run.ID, DefID: privateA, Score: 0.3, EmitterRole: "self",
	}); err != nil {
		t.Fatalf("EvaluationSubmit: %v", err)
	}
	tenantB = tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_b", UserID: "bob", TenantID: "tenant-b"})
	return tool, tenantB, v1ID, privateA, forkA
}

// Another tenant's def_id must read exactly like one that does not exist: the
// same refusal text, so a guessed id tells nothing across the boundary.
func TestContextTool_AnotherTenantsDefReadsLikeAMissingOne(t *testing.T) {
	tool, ctx, _, privateA, _ := tenantDefsFixture(t)
	const missing = "def_nope_does_not_exist"
	for _, op := range []string{"lineage", "evaluations"} {
		theirs, _ := tool.Execute(ctx, json.RawMessage(`{"op":"`+op+`","def_id":"`+privateA+`"}`))
		none, _ := tool.Execute(ctx, json.RawMessage(`{"op":"`+op+`","def_id":"`+missing+`"}`))
		if !theirs.IsError || !none.IsError {
			t.Fatalf("%s: both must refuse; theirs=%q none=%q", op, theirs.Text, none.Text)
		}
		if got, want := strings.ReplaceAll(theirs.Text, privateA, "ID"), strings.ReplaceAll(none.Text, missing, "ID"); got != want {
			t.Errorf("%s: another tenant's def reads differently from a missing one:\n theirs: %s\n none:   %s", op, got, want)
		}
		// The structured error is read by the model too: a different category
		// or next step would be the same oracle, moved out of the text.
		if theirs.Error == nil || none.Error == nil ||
			theirs.Error.Category != none.Error.Category ||
			theirs.Error.Description != none.Error.Description ||
			theirs.Error.Category == tools.CategoryPermission {
			t.Errorf("%s: another tenant's def is classified differently from a missing one: %+v vs %+v", op, theirs.Error, none.Error)
		}
		if strings.Contains(theirs.Text, "0.3") || strings.Contains(theirs.Text, "pricing_") {
			t.Errorf("%s: refusal leaks the other tenant's def: %s", op, theirs.Text)
		}
	}
}

// The shared base is forked by every tenant; its lineage must not list another
// tenant's fork.
func TestContextTool_LineageOfSharedDefHidesOtherTenantsForks(t *testing.T) {
	tool, ctx, sharedV1, _, forkA := tenantDefsFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"lineage","def_id":"`+sharedV1+`"}`))
	if res.IsError {
		t.Fatalf("lineage of the shared def: %s", res.Text)
	}
	if strings.Contains(res.Text, forkA) {
		t.Errorf("lineage lists tenant-a's fork to a tenant-b run: %s", res.Text)
	}
	if n := len(decodeResult(t, res.Text)["descendants"].([]any)); n != 1 {
		t.Errorf("descendants = %d, want 1 (the shared v2 only)", n)
	}
}

// The owning tenant and a substrate:admin still read the def.
func TestContextTool_OwnTenantAndAdminReadTheDef(t *testing.T) {
	tool, _, _, privateA, _ := tenantDefsFixture(t)
	own := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_a", UserID: "alice", TenantID: "tenant-a"})
	admin := auth.WithPrincipal(
		tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_op", TenantID: "ops"}),
		auth.Principal{TenantID: "ops", Subject: "op", Scopes: []string{auth.ScopeAdmin}})
	for name, ctx := range map[string]context.Context{"own tenant": own, "admin": admin} {
		for _, op := range []string{"lineage", "evaluations"} {
			res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"`+op+`","def_id":"`+privateA+`"}`))
			if res.IsError {
				t.Errorf("%s %s: %s", name, op, res.Text)
			}
		}
	}
}

// A shared def is run, and scored, from every tenant: its aggregate counts only
// the caller's tenant's runs, and every tenant's for a substrate:admin.
func TestContextTool_EvaluationsOfSharedDefCountOnlyTheCallersTenant(t *testing.T) {
	tool, s, _, agentName, _, v2ID := substrateFixture(t)
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	// substrateFixture scored v2 once from a "" tenant run; add tenant-a's score.
	sess, _ := s.CreateSession(ctx, "tenant-a", agentName, "alice")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_a", TenantID: "tenant-a", AgentDefID: v2ID})
	if _, err := s.EvaluationSubmit(ctx, store.EvaluationRow{
		EvalID: "eval_a_" + v2ID, RunID: run.ID, DefID: v2ID, Score: 0.1, EmitterRole: "self",
	}); err != nil {
		t.Fatalf("EvaluationSubmit: %v", err)
	}
	in := func(tenant string) context.Context {
		return tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_x", UserID: "u", TenantID: tenant})
	}
	admin := auth.WithPrincipal(in("ops"), auth.Principal{TenantID: "ops", Subject: "op", Scopes: []string{auth.ScopeAdmin}})
	for name, tc := range map[string]struct {
		ctx   context.Context
		count float64
	}{
		"tenant-a": {in("tenant-a"), 1},
		"tenant-b": {in("tenant-b"), 0},
		"admin":    {admin, 2},
	} {
		res, _ := tool.Execute(tc.ctx, json.RawMessage(`{"op":"evaluations","def_id":"`+v2ID+`"}`))
		if res.IsError {
			t.Fatalf("%s: evaluations: %s", name, res.Text)
		}
		if got := decodeResult(t, res.Text)["count"]; got != tc.count {
			t.Errorf("%s: count = %v, want %v", name, got, tc.count)
		}
	}
}

// An isolated member's run is confined to its own user, and a def's aggregate
// counts every user's runs: it is refused exactly as an unknown def_id is, even
// for the caller's own tenant's def. A non-isolated member still reads it.
func TestContextTool_EvaluationsRefusedToAnIsolatedRunLikeAMissingDef(t *testing.T) {
	tool, s, _, agentName, _, v2ID := substrateFixture(t)
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	sess, _ := s.CreateSession(ctx, "tenant-a", agentName, "alice")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_a", UserID: "alice", TenantID: "tenant-a", AgentDefID: v2ID})
	if _, err := s.EvaluationSubmit(ctx, store.EvaluationRow{
		EvalID: "eval_a_" + v2ID, RunID: run.ID, DefID: v2ID, Score: 0.1, EmitterRole: "self",
	}); err != nil {
		t.Fatalf("EvaluationSubmit: %v", err)
	}
	bob := func(isolated bool) context.Context {
		return tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_b", UserID: "bob", TenantID: "tenant-a", Isolated: isolated})
	}
	const missing = "def_nope_does_not_exist"
	theirs, _ := tool.Execute(bob(true), json.RawMessage(`{"op":"evaluations","def_id":"`+v2ID+`"}`))
	none, _ := tool.Execute(bob(true), json.RawMessage(`{"op":"evaluations","def_id":"`+missing+`"}`))
	if !theirs.IsError || !none.IsError {
		t.Fatalf("both must refuse; theirs=%q none=%q", theirs.Text, none.Text)
	}
	if got, want := strings.ReplaceAll(theirs.Text, v2ID, "ID"), strings.ReplaceAll(none.Text, missing, "ID"); got != want {
		t.Errorf("the def reads differently from a missing one:\n theirs: %s\n none:   %s", got, want)
	}
	if theirs.Error == nil || none.Error == nil || *theirs.Error != *none.Error {
		t.Errorf("the def is classified differently from a missing one: %+v vs %+v", theirs.Error, none.Error)
	}

	res, _ := tool.Execute(bob(false), json.RawMessage(`{"op":"evaluations","def_id":"`+v2ID+`"}`))
	if res.IsError {
		t.Fatalf("non-isolated: evaluations: %s", res.Text)
	}
	if got := decodeResult(t, res.Text)["count"]; got != float64(1) {
		t.Errorf("non-isolated: count = %v, want 1 (alice's score)", got)
	}
}

// ---- channels (PR 3) ----

func TestContextTool_ChannelsListsAccessible(t *testing.T) {
	tool, _, ctx, _, _, _ := substrateFixture(t)
	chCtx := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Channel = tools.ChannelPolicyValue{
			Publish:   []string{"findings", "findings/*"},
			Subscribe: []string{"findings", "alerts"},
			Channels: map[string]tools.ChannelDef{
				"findings": {Name: "findings", Scope: "agent", Semantic: "queue"},
				"alerts":   {Name: "alerts", Scope: "global", DefaultTTL: 3600},
			},
		}
	})
	res, _ := tool.Execute(chCtx, json.RawMessage(`{"op":"channels"}`))
	if res.IsError {
		t.Fatalf("channels: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["count"].(float64) != 2 {
		t.Errorf("count = %v, want 2", out["count"])
	}
	// Wildcards surface separately.
	w := out["publish_wildcards"].([]any)
	if len(w) != 1 || w[0].(string) != "findings/*" {
		t.Errorf("publish_wildcards = %v, want [findings/*]", w)
	}
	// Per-channel bools.
	got := out["channels"].([]any)
	for _, c := range got {
		m := c.(map[string]any)
		switch m["name"].(string) {
		case "findings":
			if !m["publish"].(bool) || !m["subscribe"].(bool) {
				t.Errorf("findings: publish=%v subscribe=%v, want true/true", m["publish"], m["subscribe"])
			}
		case "alerts":
			if m["publish"].(bool) || !m["subscribe"].(bool) {
				t.Errorf("alerts: publish=%v subscribe=%v, want false/true", m["publish"], m["subscribe"])
			}
		}
	}
}

// RFC HL: the channels listing and the permissions report say where the agent
// may listen; a channel it may not listen to carries no listen key at all, so
// the listing of an agent without channels.listen reads as it did.
func TestContextTool_ChannelsAndPermissionsReportListen(t *testing.T) {
	tool, _, ctx, _, _, _ := substrateFixture(t)
	chCtx := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Channel = tools.ChannelPolicyValue{
			Subscribe: []string{"alerts"},
			Listen:    []string{"app/events", "app/*"},
			Channels: map[string]tools.ChannelDef{
				"app/events": {Name: "app/events", Scope: "user"},
				"alerts":     {Name: "alerts", Scope: "global"},
			},
		}
	})
	res, _ := tool.Execute(chCtx, json.RawMessage(`{"op":"channels"}`))
	if res.IsError {
		t.Fatalf("channels: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if w := out["listen_wildcards"].([]any); len(w) != 1 || w[0].(string) != "app/*" {
		t.Errorf("listen_wildcards = %v, want [app/*]", w)
	}
	for _, c := range out["channels"].([]any) {
		m := c.(map[string]any)
		switch m["name"].(string) {
		case "app/events":
			if m["listen"] != true {
				t.Errorf("app/events: listen = %v, want true", m["listen"])
			}
		case "alerts":
			if _, ok := m["listen"]; ok {
				t.Errorf("alerts: carries listen = %v, want no key", m["listen"])
			}
		}
	}
	res, _ = tool.Execute(chCtx, json.RawMessage(`{"op":"permissions"}`))
	if res.IsError {
		t.Fatalf("permissions: %s", res.Text)
	}
	perm := decodeResult(t, res.Text)
	if l := perm["channels"].(map[string]any)["listen"].([]any); len(l) != 2 || l[0] != "app/events" {
		t.Errorf("permissions channels.listen = %v, want [app/events app/*]", l)
	}
}

// ---- help ----

func TestContextTool_HelpIndexAndTopic(t *testing.T) {
	tool, ctx := contextFixture(t)
	helpSet, err := help.LoadSet("")
	if err != nil {
		t.Fatal(err)
	}
	tool.Help = helpSet

	out := mustDef(t, tool, ctx, `{"op":"help"}`)
	topics, _ := out["topics"].([]any)
	if len(topics) == 0 {
		t.Fatalf("topics missing/empty: %v", out)
	}
	for _, topic := range topics {
		e := topic.(map[string]any)
		if e["name"] == "" || e["description"] == "" {
			t.Errorf("topic entry missing name/description: %v", e)
		}
		if _, has := e["content"]; has {
			t.Errorf("index entry %v includes its content", e["name"])
		}
	}
	if hint, _ := out["hint"].(string); hint == "" {
		t.Error("hint missing from index response")
	}

	out = mustDef(t, tool, ctx, `{"op":"help","topic":"scopes"}`)
	if content, _ := out["content"].(string); out["name"] != "scopes" || !strings.Contains(content, "scope") {
		t.Errorf("topic = %v, want scopes and its text", out)
	}
	wantRefused(t, execDef(t, tool, ctx, `{"op":"help","topic":"does-not-exist"}`), "an unknown topic", `"does-not-exist" not found (available: `)
}
