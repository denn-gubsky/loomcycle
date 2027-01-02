package builtin

import (
	"context"
	"encoding/json"
	"fmt"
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

func loadTestHelpSet(t *testing.T) (*help.Set, error) {
	t.Helper()
	return help.LoadSet("")
}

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

func TestContextTool_SelfReturnsIdentity(t *testing.T) {
	tool, ctx := contextFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	if res.IsError {
		t.Fatalf("self: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["agent_name"] != "researcher" {
		t.Errorf("agent_name = %v, want researcher", out["agent_name"])
	}
	if out["agent_id"] != "a_test" {
		t.Errorf("agent_id = %v, want a_test", out["agent_id"])
	}
	if out["user_id"] != "alice" {
		t.Errorf("user_id = %v, want alice", out["user_id"])
	}
	// tenant_id: the RFC L isolation boundary, surfaced so an agent can identify
	// which tenant it acts within.
	if out["tenant_id"] != "acme" {
		t.Errorf("tenant_id = %v, want acme", out["tenant_id"])
	}
	if out["user_tier"] != "medium" {
		t.Errorf("user_tier = %v, want medium", out["user_tier"])
	}
	// v0.8.7 PR 1 review fix: agent_def_id surfaced from RunIdentity.
	if out["agent_def_id"] != "def_abc" {
		t.Errorf("agent_def_id = %v, want def_abc", out["agent_def_id"])
	}
	// v0.12.x — run_id surfaced so an agent can pass its own run_id
	// through Channel messages, enabling cross-agent Evaluation.submit
	// (which requires run_id, not agent_id) without a separate lookup.
	if out["run_id"] != "r_test123" {
		t.Errorf("run_id = %v, want r_test123", out["run_id"])
	}
	// Resolved provider + model — non-secret introspection so the agent
	// knows what it is running on.
	if out["provider"] != "anthropic" {
		t.Errorf("provider = %v, want anthropic", out["provider"])
	}
	if out["model"] != "claude-opus-4-test" {
		t.Errorf("model = %v, want claude-opus-4-test", out["model"])
	}
	// sampling: the resolved LLM params surface so a self-evolving agent can
	// read its own temperature. Decoded JSON → map with "temperature": 0.7.
	samp, ok := out["sampling"].(map[string]any)
	if !ok {
		t.Fatalf("sampling = %v (%T), want an object", out["sampling"], out["sampling"])
	}
	if samp["temperature"] != 0.7 {
		t.Errorf("sampling.temperature = %v, want 0.7", samp["temperature"])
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

// TestContextTool_SelfReportsMaxContextTokens: the CONFIGURED per-agent context
// window (RFC CJ, stamped from opts.MaxContextTokens) surfaces in op=self so an
// agent can read its own cap even before the first turn completes. Decoded JSON
// numbers are float64. The effective window tools size output by is a separate
// value and must not replace the configured cap here.
func TestContextTool_SelfReportsMaxContextTokens(t *testing.T) {
	tool, ctx := contextFixture(t)
	ctx = tools.WithMaxContextTokens(ctx, 131072)
	ctx = tools.WithEffectiveContextWindow(ctx, 32768)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	if res.IsError {
		t.Fatalf("self: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["max_context_tokens"] != float64(131072) {
		t.Errorf("max_context_tokens = %v (%T), want 131072", out["max_context_tokens"], out["max_context_tokens"])
	}
}

// TestContextTool_SelfOmitsMaxContextTokensWhenUnset: with no configured cap
// (the common case — the run defers to the provider/driver default), op=self
// omits the key rather than reporting 0 — even though the model still has an
// effective window, which is not a configured cap.
func TestContextTool_SelfOmitsMaxContextTokensWhenUnset(t *testing.T) {
	tool, ctx := contextFixture(t) // fixture stamps no max-context cap
	ctx = tools.WithEffectiveContextWindow(ctx, 32768)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	out := decodeResult(t, res.Text)
	if _, ok := out["max_context_tokens"]; ok {
		t.Errorf("max_context_tokens present (%v), want omitted when unset", out["max_context_tokens"])
	}
}

// TestContextTool_SelfReportsNoFilesystemAndNetwork: RFC AH Phase 3 retired
// the legacy jail, so an agent with no volume bound reports
// `filesystem: "none …"` (sandbox-by-default — the file/exec tools refuse)
// rather than read/write roots. The effective host allowlist still surfaces;
// with no per-run caller list, the operator's static allowlist is reported as
// the floor (source=operator_default).
func TestContextTool_SelfReportsNoFilesystemAndNetwork(t *testing.T) {
	tool, ctx := contextFixture(t)
	tool.Cfg = &config.Config{Env: config.Env{
		HTTPHostAllowlist: []string{"api.example.com", "docs.example.com"},
	}}
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	if res.IsError {
		t.Fatalf("self: %s", res.Text)
	}
	out := decodeResult(t, res.Text)

	if _, ok := out["sandbox"]; ok {
		t.Errorf("legacy `sandbox` block must be gone post-Phase-3, got %v", out["sandbox"])
	}
	fs, _ := out["filesystem"].(string)
	if !strings.Contains(fs, "none") || !strings.Contains(fs, "volume") {
		t.Errorf("filesystem = %q, want a 'none — no volume bound' report", fs)
	}

	net, ok := out["network"].(map[string]any)
	if !ok {
		t.Fatalf("network = %v (%T), want an object", out["network"], out["network"])
	}
	if net["source"] != "operator_default" {
		t.Errorf("network.source = %v, want operator_default", net["source"])
	}
	hosts, _ := net["allowed_hosts"].([]any)
	if len(hosts) != 2 || hosts[0] != "api.example.com" {
		t.Errorf("network.allowed_hosts = %v, want [api.example.com docs.example.com]", net["allowed_hosts"])
	}
}

// TestContextTool_SelfNetworkCallerList: a per-run caller allowed_hosts list
// (HasList) is reported as source=caller and wins over the operator default.
func TestContextTool_SelfNetworkCallerList(t *testing.T) {
	tool, ctx := contextFixture(t)
	tool.Cfg = &config.Config{Env: config.Env{HTTPHostAllowlist: []string{"operator-floor.example.com"}}}
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Hosts = tools.HostPolicyValue{
			AllowedHosts: []string{"caller.example.com"},
			HasList:      true,
		}
	})
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	if res.IsError {
		t.Fatalf("self: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	net, ok := out["network"].(map[string]any)
	if !ok {
		t.Fatalf("network missing from op=self")
	}
	if net["source"] != "caller" {
		t.Errorf("network.source = %v, want caller", net["source"])
	}
	hosts, _ := net["allowed_hosts"].([]any)
	if len(hosts) != 1 || hosts[0] != "caller.example.com" {
		t.Errorf("network.allowed_hosts = %v, want [caller.example.com]", net["allowed_hosts"])
	}
}

// TestContextTool_SelfOmitsNetworkWhenNoCfg: a bare fixture (no Cfg, no host
// policy) omits network rather than emitting an empty object. The filesystem
// report does NOT depend on Cfg post-Phase-3 — with no volume bound it always
// reports "none" (sandbox-by-default).
func TestContextTool_SelfOmitsNetworkWhenNoCfg(t *testing.T) {
	tool, ctx := contextFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	out := decodeResult(t, res.Text)
	if _, ok := out["sandbox"]; ok {
		t.Errorf("legacy `sandbox` block must never appear post-Phase-3, got %v", out["sandbox"])
	}
	fs, _ := out["filesystem"].(string)
	if !strings.Contains(fs, "none") {
		t.Errorf("filesystem should report 'none' with no volume bound, got %q", fs)
	}
	if _, ok := out["network"]; ok {
		t.Errorf("network should be omitted with no caller list and nil Cfg, got %v", out["network"])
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

// TestContextTool_SelfOmitsSamplingWhenUnset: no sampling stamped → no
// "sampling" key (the agent sees provider defaults; the key isn't a misleading
// empty object).
func TestContextTool_SelfOmitsSamplingWhenUnset(t *testing.T) {
	tool := &Context{}
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_x"})
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	out := decodeResult(t, res.Text)
	if _, present := out["sampling"]; present {
		t.Errorf("sampling key present (%v) with no sampling configured — want omitted", out["sampling"])
	}
	if _, present := out["compaction"]; present {
		t.Errorf("compaction key present (%v) with none configured — want omitted", out["compaction"])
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

// op=self reports the resolved compaction settings when configured (so an agent
// can decide whether to self-compact).
func TestContextTool_SelfReportsCompaction(t *testing.T) {
	tool := &Context{}
	enabled := true
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_x"})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Compaction = &config.Compaction{Enabled: &enabled} })
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	out := decodeResult(t, res.Text)
	if _, present := out["compaction"]; !present {
		t.Error("compaction key missing from op=self with a configured policy")
	}
}

// op=self reports the current context footprint (used/max/pct) so an agent can
// decide whether to self-compact; omitted before the first turn completes.
func TestContextTool_SelfReportsContextUsage(t *testing.T) {
	tool := &Context{}
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_x"})
	// No usage yet → omitted.
	res0, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	if _, present := decodeResult(t, res0.Text)["context"]; present {
		t.Error("context key present with no usage — want omitted")
	}
	// With usage → reported with used_tokens/max_tokens/used_pct.
	ctx = tools.WithContextUsage(ctx, 160000, 200000)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	out := decodeResult(t, res.Text)
	cu, ok := out["context"].(map[string]any)
	if !ok {
		t.Fatalf("context key missing/wrong type: %v", out["context"])
	}
	if int(cu["used_tokens"].(float64)) != 160000 || int(cu["used_pct"].(float64)) != 80 {
		t.Errorf("context usage wrong: %+v (want used=160000, pct=80)", cu)
	}
}

// op=self reports the last distillation DECLINE, so an agent at 99% of its
// window can tell "compacting will help" from "compacting already isn't
// working". Omitted when distillation has not declined.
func TestContextTool_SelfReportsADistillationDecline(t *testing.T) {
	tool := &Context{}
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_x"})
	// Nothing declined → omitted. A field that is always present, reading
	// "none", trains the model to skip it.
	res0, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	if _, present := decodeResult(t, res0.Text)["context_distill_declined"]; present {
		t.Error("context_distill_declined present with no decline — want omitted")
	}

	ctx = tools.WithLastDistill(ctx, tools.LastDistillValue{
		Mode: "recap", Reason: "split_declined",
		Message: "context recap declined: context.keep_last_n 6 pins all 7 message(s)",
	})
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	out := decodeResult(t, res.Text)
	d, ok := out["context_distill_declined"].(map[string]any)
	if !ok {
		t.Fatalf("context_distill_declined missing/wrong type: %v", out["context_distill_declined"])
	}
	if d["reason"] != "split_declined" || d["mode"] != "recap" {
		t.Errorf("decline = %+v, want mode recap / reason split_declined", d)
	}
	// The message is the actionable half: an agent that knows only "declined"
	// can repeat op=compact forever without learning anything.
	if msg, _ := d["message"].(string); !strings.Contains(msg, "keep_last_n") {
		t.Errorf("decline message does not name the gate: %q", msg)
	}
}

// An empty reason must not produce an empty block — the no-op guard on the
// setter is what keeps "no decline" and "a decline with no detail" distinct.
func TestContextTool_AnEmptyDeclineIsNotReported(t *testing.T) {
	tool := &Context{}
	ctx := tools.WithLastDistill(authz.WithMode(context.Background(), authz.ModeCompat), tools.LastDistillValue{})
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	if _, present := decodeResult(t, res.Text)["context_distill_declined"]; present {
		t.Error("an empty LastDistillValue was reported as a decline")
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
	// No flag on ctx → not available → error.
	res2, _ := tool.Execute(context.Background(), json.RawMessage(`{"op":"compact"}`))
	if !res2.IsError {
		t.Error("op=compact should error when compaction isn't available for the run")
	}
}

// Provider/model are present-as-empty (not missing keys) when the run was
// started outside the loop's stamping path — mirrors the agent_def_id
// surfaced-even-when-empty contract so callers can rely on the shape.
func TestContextTool_SelfProviderModelEmptyWhenUnset(t *testing.T) {
	tool := &Context{}
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_x"})
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	out := decodeResult(t, res.Text)
	if v, ok := out["provider"]; !ok || v != "" {
		t.Errorf("provider = %v (ok=%v), want present empty string", v, ok)
	}
	if v, ok := out["model"]; !ok || v != "" {
		t.Errorf("model = %v (ok=%v), want present empty string", v, ok)
	}
}

// PR 1 review fix: empty AgentDefID (static-resolved run, no pin)
// surfaces as empty string, not as a missing key.
func TestContextTool_SelfEmptyAgentDefIDStillSurfaced(t *testing.T) {
	tool := &Context{}
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{
		AgentID: "a_static",
	})
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	out := decodeResult(t, res.Text)
	if _, ok := out["agent_def_id"]; !ok {
		t.Error("agent_def_id key missing — should be present (empty string) for static runs")
	}
	if out["agent_def_id"] != "" {
		t.Errorf("agent_def_id = %v, want empty string", out["agent_def_id"])
	}
}

func TestContextTool_SelfWithEmptyCtxReturnsZeros(t *testing.T) {
	tool := &Context{}
	res, _ := tool.Execute(context.Background(), json.RawMessage(`{"op":"self"}`))
	if res.IsError {
		t.Fatalf("self: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["agent_name"] != "" {
		t.Errorf("agent_name = %v, want empty", out["agent_name"])
	}
}

// ---- tools ----

func TestContextTool_ToolsFiltersByAgentToolsList(t *testing.T) {
	tool, ctx := contextFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"tools"}`))
	if res.IsError {
		t.Fatalf("tools: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	// 4 of the 5 fake tools are in the run policy's Tools (Bash is excluded).
	if out["count"].(float64) != 4 {
		t.Errorf("count = %v, want 4 (Bash excluded by ctx allowlist)", out["count"])
	}
	got := out["tools"].([]any)
	gotNames := map[string]bool{}
	for _, e := range got {
		gotNames[e.(map[string]any)["name"].(string)] = true
	}
	if gotNames["Bash"] {
		t.Error("Bash should be filtered out (not in the run policy's Tools)")
	}
	if !gotNames["Read"] || !gotNames["Memory"] || !gotNames["Context"] || !gotNames["mcp__jobs__patchApp"] {
		t.Errorf("missing expected tool in catalog: %v", gotNames)
	}
}

func TestContextTool_ToolsSortedByName(t *testing.T) {
	tool, ctx := contextFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"tools"}`))
	out := decodeResult(t, res.Text)
	got := out["tools"].([]any)
	var prev string
	for _, e := range got {
		name := e.(map[string]any)["name"].(string)
		if prev != "" && name < prev {
			t.Errorf("tools not sorted: %q after %q", name, prev)
		}
		prev = name
	}
}

func TestContextTool_ToolsSideEffectClass(t *testing.T) {
	tool, ctx := contextFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"tools"}`))
	out := decodeResult(t, res.Text)
	classes := map[string]string{}
	for _, e := range out["tools"].([]any) {
		m := e.(map[string]any)
		classes[m["name"].(string)] = m["side_effect_class"].(string)
	}
	if classes["Read"] != "filesystem" {
		t.Errorf("Read class = %q, want filesystem", classes["Read"])
	}
	if classes["Memory"] != "state" {
		t.Errorf("Memory class = %q, want state", classes["Memory"])
	}
	if classes["Context"] != "pure" {
		t.Errorf("Context class = %q, want pure", classes["Context"])
	}
	if classes["mcp__jobs__patchApp"] != "unknown" {
		t.Errorf("mcp__ class = %q, want unknown", classes["mcp__jobs__patchApp"])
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

func TestContextTool_DocMissingName(t *testing.T) {
	tool, ctx := contextFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"doc"}`))
	if !res.IsError {
		t.Fatalf("doc without name should refuse; got %s", res.Text)
	}
	if !strings.Contains(res.Text, "name") {
		t.Errorf("error should mention name; got %q", res.Text)
	}
}

func TestContextTool_DocUnknownTool(t *testing.T) {
	tool, ctx := contextFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"doc","name":"Nonexistent"}`))
	if !res.IsError {
		t.Fatalf("doc for unknown tool should refuse; got %s", res.Text)
	}
	if !strings.Contains(res.Text, "not found") {
		t.Errorf("error should mention not found; got %q", res.Text)
	}
}

func TestContextTool_DocOutsideAllowlist(t *testing.T) {
	// Tool exists in the catalog but isn't in the ctx allowlist.
	// Should refuse rather than leak the docs.
	tool, ctx := contextFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"doc","name":"Bash"}`))
	if !res.IsError {
		t.Fatalf("doc for out-of-allowlist tool should refuse; got %s", res.Text)
	}
	if !strings.Contains(res.Text, "tools") {
		t.Errorf("error should mention tools; got %q", res.Text)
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

func TestContextTool_UnknownOp(t *testing.T) {
	tool, ctx := contextFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"frob"}`))
	if !res.IsError {
		t.Fatalf("unknown op should refuse; got %s", res.Text)
	}
}

func TestContextTool_MissingOp(t *testing.T) {
	tool, ctx := contextFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{}`))
	if !res.IsError {
		t.Fatalf("missing op should refuse; got %s", res.Text)
	}
}

func TestContextTool_MalformedJSON(t *testing.T) {
	tool, ctx := contextFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{not json`))
	if !res.IsError {
		t.Fatal("malformed JSON should error")
	}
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

func TestContextTool_AgentsListsAll(t *testing.T) {
	tool, _, ctx, _, _, _ := substrateFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"agents"}`))
	if res.IsError {
		t.Fatalf("agents: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["count"].(float64) != 2 {
		t.Errorf("count = %v, want 2 (researcher + qa)", out["count"])
	}
	got := out["agents"].([]any)
	// Sorted alphabetically; qa_ prefix sorts before researcher_.
	first := got[0].(map[string]any)
	if !strings.HasPrefix(first["name"].(string), "qa_") {
		t.Errorf("first agent = %q, want qa_* prefix", first["name"])
	}
}

func TestContextTool_AgentsPrefixFilter(t *testing.T) {
	tool, _, ctx, _, _, _ := substrateFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"agents","prefix":"researcher_"}`))
	out := decodeResult(t, res.Text)
	if out["count"].(float64) != 1 {
		t.Errorf("prefix=researcher_ count = %v, want 1", out["count"])
	}
	first := out["agents"].([]any)[0].(map[string]any)
	if !strings.HasPrefix(first["name"].(string), "researcher_") {
		t.Errorf("name = %q, want researcher_ prefix", first["name"])
	}
}

func TestContextTool_AgentsIncludesActiveDefID(t *testing.T) {
	tool, _, ctx, _, _, v2ID := substrateFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"agents","prefix":"researcher_"}`))
	out := decodeResult(t, res.Text)
	first := out["agents"].([]any)[0].(map[string]any)
	if first["active_def_id"] != v2ID {
		t.Errorf("active_def_id = %v, want %s", first["active_def_id"], v2ID)
	}
}

func TestContextTool_AgentsRefusesWithoutCfg(t *testing.T) {
	tool := &Context{} // no Cfg
	res, _ := tool.Execute(context.Background(), json.RawMessage(`{"op":"agents"}`))
	if !res.IsError {
		t.Fatal("agents without Cfg should refuse")
	}
}

// ---- lineage ----

func TestContextTool_LineageWalksAncestorsAndDescendants(t *testing.T) {
	tool, _, ctx, _, v1ID, v2ID := substrateFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"lineage","def_id":"`+v1ID+`"}`))
	if res.IsError {
		t.Fatalf("lineage: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	root := out["root"].(map[string]any)
	if root["def_id"] != v1ID {
		t.Errorf("root.def_id = %v, want %s", root["def_id"], v1ID)
	}
	// v1 has no ancestors (it's the root).
	if anc := out["ancestors"]; anc != nil {
		if a, _ := anc.([]any); len(a) != 0 {
			t.Errorf("ancestors = %v, want []", a)
		}
	}
	// v1 has one descendant: v2.
	desc := out["descendants"].([]any)
	if len(desc) != 1 {
		t.Fatalf("descendants len = %d, want 1", len(desc))
	}
	if d := desc[0].(map[string]any); d["def_id"] != v2ID {
		t.Errorf("descendant.def_id = %v, want %s", d["def_id"], v2ID)
	}
}

func TestContextTool_LineageFromChildShowsAncestor(t *testing.T) {
	tool, _, ctx, _, v1ID, v2ID := substrateFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"lineage","def_id":"`+v2ID+`"}`))
	out := decodeResult(t, res.Text)
	anc := out["ancestors"].([]any)
	if len(anc) != 1 {
		t.Fatalf("ancestors len = %d, want 1", len(anc))
	}
	if a := anc[0].(map[string]any); a["def_id"] != v1ID {
		t.Errorf("ancestor.def_id = %v, want %s", a["def_id"], v1ID)
	}
}

func TestContextTool_LineageMissingDefID(t *testing.T) {
	tool, _, ctx, _, _, _ := substrateFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"lineage"}`))
	if !res.IsError {
		t.Fatal("lineage without def_id should refuse")
	}
	if !strings.Contains(res.Text, "def_id") {
		t.Errorf("error should mention def_id; got %q", res.Text)
	}
}

func TestContextTool_LineageUnknownDefID(t *testing.T) {
	tool, _, ctx, _, _, _ := substrateFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"lineage","def_id":"def_nope_does_not_exist"}`))
	if !res.IsError {
		t.Fatal("lineage for unknown def_id should refuse")
	}
	if !strings.Contains(res.Text, "not found") {
		t.Errorf("error should mention not found; got %q", res.Text)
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
	if len(desc) > 500 {
		t.Errorf("descendants len = %d, want <= 500 (the cap)", len(desc))
	}
	if !out["truncated"].(bool) {
		t.Error("truncated should be true when cap hit")
	}
}

func TestContextTool_LineageRefusesWithoutStore(t *testing.T) {
	tool := &Context{Cfg: &config.Config{}} // no Store
	res, _ := tool.Execute(context.Background(), json.RawMessage(`{"op":"lineage","def_id":"x"}`))
	if !res.IsError {
		t.Fatal("lineage without Store should refuse")
	}
}

// ---- evaluations ----

func TestContextTool_EvaluationsAggregate(t *testing.T) {
	tool, _, ctx, _, _, v2ID := substrateFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"evaluations","def_id":"`+v2ID+`"}`))
	if res.IsError {
		t.Fatalf("evaluations: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["def_id"] != v2ID {
		t.Errorf("def_id = %v, want %s", out["def_id"], v2ID)
	}
	if out["count"].(float64) != 1 {
		t.Errorf("count = %v, want 1", out["count"])
	}
	score := out["score"].(map[string]any)
	if score["mean"].(float64) != 0.8 {
		t.Errorf("mean = %v, want 0.8", score["mean"])
	}
}

func TestContextTool_EvaluationsEmptyDef(t *testing.T) {
	tool, _, ctx, _, v1ID, _ := substrateFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"evaluations","def_id":"`+v1ID+`"}`))
	if res.IsError {
		t.Fatalf("evaluations: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["count"].(float64) != 0 {
		t.Errorf("count = %v, want 0 (no evaluations for v1)", out["count"])
	}
}

func TestContextTool_EvaluationsMissingDefID(t *testing.T) {
	tool, _, ctx, _, _, _ := substrateFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"evaluations"}`))
	if !res.IsError {
		t.Fatal("evaluations without def_id should refuse")
	}
}

func TestContextTool_EvaluationsRefusesWithoutStore(t *testing.T) {
	tool := &Context{Cfg: &config.Config{}} // no Store
	res, _ := tool.Execute(context.Background(), json.RawMessage(`{"op":"evaluations","def_id":"x"}`))
	if !res.IsError {
		t.Fatal("evaluations without Store should refuse")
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

func TestContextTool_HelpRefusesWithoutHelpRegistry(t *testing.T) {
	tool, ctx := contextFixture(t)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"help"}`))
	if !res.IsError {
		t.Fatalf("help with nil Help should refuse; got %s", res.Text)
	}
	if !strings.Contains(res.Text, "not configured") {
		t.Errorf("error text = %q, want 'not configured'", res.Text)
	}
}

func TestContextTool_HelpIndexListsAllTopics(t *testing.T) {
	tool, ctx := contextFixture(t)
	helpSet, err := loadTestHelpSet(t)
	if err != nil {
		t.Fatalf("loadTestHelpSet: %v", err)
	}
	tool.Help = helpSet
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"help"}`))
	if res.IsError {
		t.Fatalf("help index: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	topics, ok := out["topics"].([]any)
	if !ok || len(topics) == 0 {
		t.Fatalf("topics missing/empty: %v", out)
	}
	first := topics[0].(map[string]any)
	if first["name"] == "" || first["description"] == "" {
		t.Errorf("topic entry missing name/description: %v", first)
	}
	if _, has := first["content"]; has {
		t.Error("index entries must NOT include content")
	}
	if out["hint"] == "" {
		t.Error("hint missing from index response")
	}
}

func TestContextTool_HelpDetailReturnsContent(t *testing.T) {
	tool, ctx := contextFixture(t)
	helpSet, err := loadTestHelpSet(t)
	if err != nil {
		t.Fatalf("loadTestHelpSet: %v", err)
	}
	tool.Help = helpSet
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"help","topic":"scopes"}`))
	if res.IsError {
		t.Fatalf("help detail: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["name"] != "scopes" {
		t.Errorf("name = %v, want scopes", out["name"])
	}
	content, _ := out["content"].(string)
	if !strings.Contains(content, "scope") {
		t.Errorf("content didn't include scope topic body: %q", content)
	}
}

func TestContextTool_HelpUnknownTopic(t *testing.T) {
	tool, ctx := contextFixture(t)
	helpSet, err := loadTestHelpSet(t)
	if err != nil {
		t.Fatalf("loadTestHelpSet: %v", err)
	}
	tool.Help = helpSet
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"help","topic":"does-not-exist"}`))
	if !res.IsError {
		t.Fatalf("unknown topic should refuse; got %s", res.Text)
	}
	if !strings.Contains(res.Text, "available:") {
		t.Errorf("error should list available topics: %q", res.Text)
	}
}

// TestContextTool_SelfPrincipalAndServer pins the identity additions to op=self:
// the `principal` block (the authenticated credential — subject/tenant/scopes/
// token id + suffix, NEVER the bearer) and the `server` block (listen_addr +
// the advertised public url), so an MCP agent can identify its credentials and
// the server it's connected to.
func TestContextTool_SelfPrincipalAndServer(t *testing.T) {
	tool := &Context{
		Cfg: &config.Config{Env: config.Env{
			ListenAddr: "0.0.0.0:8787",
			PublicURL:  "https://loomcycle.example.com",
		}},
	}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "worker")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a1", UserID: "tok-acme-svc", TenantID: "acme"})
	ctx = auth.WithPrincipal(ctx, auth.Principal{
		TenantID:    "acme",
		Subject:     "tok-acme-svc",
		Scopes:      []string{auth.ScopeTenant, auth.ScopeRunsCreate},
		TokenDefID:  "def_marketing",
		TokenSuffix: "ab12cd",
	})

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	if res.IsError {
		t.Fatalf("self: %s", res.Text)
	}
	out := decodeResult(t, res.Text)

	if out["tenant_id"] != "acme" {
		t.Errorf("tenant_id = %v, want acme", out["tenant_id"])
	}

	p, ok := out["principal"].(map[string]any)
	if !ok {
		t.Fatalf("principal block missing/wrong type: %v (%T)", out["principal"], out["principal"])
	}
	if p["subject"] != "tok-acme-svc" || p["tenant_id"] != "acme" {
		t.Errorf("principal identity wrong: %+v", p)
	}
	if p["token_def_id"] != "def_marketing" || p["token_suffix"] != "ab12cd" {
		t.Errorf("principal token id/suffix wrong: %+v", p)
	}
	if p["is_admin"] != false || p["legacy"] != false {
		t.Errorf("principal flags wrong: is_admin=%v legacy=%v", p["is_admin"], p["legacy"])
	}
	if p["authority"] != auth.AuthorityFrozen {
		t.Errorf("principal authority = %v, want frozen for a token minted without inherit", p["authority"])
	}
	scopes, _ := p["scopes"].([]any)
	if len(scopes) != 2 {
		t.Errorf("principal scopes = %v, want 2", p["scopes"])
	}
	// The bearer must NEVER appear.
	if strings.Contains(res.Text, "Bearer") || strings.Contains(strings.ToLower(res.Text), "secret") {
		t.Errorf("self leaked a secret-looking field:\n%s", res.Text)
	}

	srv, ok := out["server"].(map[string]any)
	if !ok {
		t.Fatalf("server block missing/wrong type: %v", out["server"])
	}
	if srv["listen_addr"] != "0.0.0.0:8787" {
		t.Errorf("server.listen_addr = %v, want 0.0.0.0:8787", srv["listen_addr"])
	}
	if srv["url"] != "https://loomcycle.example.com" {
		t.Errorf("server.url = %v, want the public url", srv["url"])
	}
}

// RFC EY §8: an agent run under an inherit token learns its scopes are its
// user's current access_mode's, not fixed on the token.
func TestContextTool_SelfReportsInheritAuthority(t *testing.T) {
	tool := &Context{Cfg: &config.Config{}}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "worker")
	ctx = auth.WithPrincipal(ctx, auth.Principal{
		TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeUser},
		TokenDefID: "def_alice", InheritsAuthority: true,
	})
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	if res.IsError {
		t.Fatalf("self: %s", res.Text)
	}
	p, _ := decodeResult(t, res.Text)["principal"].(map[string]any)
	if p["authority"] != auth.AuthorityInherit {
		t.Errorf("principal authority = %v, want inherit", p["authority"])
	}
}

// TestContextTool_SelfReportsBuildInfo: an agent (or an MCP client deciding
// whether a feature exists on this deployment) had no way to ask which
// loomcycle build it is talking to. The values are threaded from main() rather
// than re-resolved, so op=self and --version cannot disagree.
func TestContextTool_SelfReportsBuildInfo(t *testing.T) {
	tool := &Context{
		Cfg:   &config.Config{Env: config.Env{ListenAddr: "127.0.0.1:8787"}},
		Build: BuildInfo{Version: "v1.34.0", Commit: "abc1234", Time: "2026-07-25T10:00:00Z"},
	}
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a1"})
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	if res.IsError {
		t.Fatalf("self: %s", res.Text)
	}
	lc, ok := decodeResult(t, res.Text)["loomcycle"].(map[string]any)
	if !ok {
		t.Fatalf("loomcycle block missing/wrong type in:\n%s", res.Text)
	}
	if lc["version"] != "v1.34.0" || lc["commit"] != "abc1234" || lc["build_time"] != "2026-07-25T10:00:00Z" {
		t.Errorf("build info wrong: %+v", lc)
	}

	// A fixture that never wired it omits the block rather than reporting
	// empty strings that read like a broken build.
	bare := &Context{Cfg: &config.Config{Env: config.Env{ListenAddr: "127.0.0.1:8787"}}}
	res2, _ := bare.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	if _, has := decodeResult(t, res2.Text)["loomcycle"]; has {
		t.Errorf("loomcycle block should be omitted when no build info is wired:\n%s", res2.Text)
	}
}

// TestContextTool_SelfServerFallsBackToA2AURL pins that when LOOMCYCLE_PUBLIC_URL
// is unset, server.url falls back to the A2A advertise URL (and listen_addr is
// always present).
func TestContextTool_SelfServerFallsBackToA2AURL(t *testing.T) {
	tool := &Context{Cfg: &config.Config{Env: config.Env{
		ListenAddr:       "127.0.0.1:8787",
		A2APublicBaseURL: "https://a2a.example.com",
	}}}
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a1"})
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	out := decodeResult(t, res.Text)
	srv, _ := out["server"].(map[string]any)
	if srv == nil || srv["url"] != "https://a2a.example.com" || srv["listen_addr"] != "127.0.0.1:8787" {
		t.Errorf("server fallback wrong: %+v", out["server"])
	}
	// Open mode (no principal) → no principal block, but identity still present.
	if _, hasP := out["principal"]; hasP {
		t.Errorf("principal block should be omitted in open mode (no auth principal)")
	}
}
