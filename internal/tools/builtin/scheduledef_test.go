package builtin

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/scheduler"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// scheduleDefFixture builds a ScheduleDef tool over in-memory SQLite +
// a stub Config with one yaml template. Returns a ctx with a
// permissive policy (scopes=[any]); per-test code overrides for
// scope-specific cases.
func scheduleDefFixture(t *testing.T) (*ScheduleDef, context.Context, func()) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	cfg := &config.Config{
		Agents: map[string]config.AgentDef{
			"job-search-batch": {Provider: "anthropic", Model: "claude-haiku-4-5"},
		},
		ScheduledRuns: map[string]config.ScheduledRun{
			"job-search-template": {
				Agent: "job-search-batch",
				Prompt: []config.ScheduledRunSegment{
					{Role: "user", Content: []config.ScheduledRunSegmentContent{
						{Type: "trusted-text", Text: "run the search"},
					}},
				},
				UserTierSchedules:   map[string]string{"low": "0 6 1 * *", "high": "0 6 * * *"},
				RequiredCredentials: []string{"jobs", "slack"},
				Timezone:            "Europe/Berlin",
				Enabled:             true,
			},
		},
	}
	tool := &ScheduleDef{
		Store:               s,
		Cfg:                 cfg,
		MaxDefinitionBytes:  131072,
		MaxDescriptionBytes: 8192,
	}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "scheduler-orchestrator")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test"})
	// Off a run, as the operator: whom the promote guard lets through is
	// def_guard_trigger_families_test.go's subject.
	ctx = tools.WithCallerTier(ctx, tools.TierOperatorPlane)
	ctx = tools.WithScheduleDefPolicy(ctx, tools.ScheduleDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: "scheduler-orchestrator",
	})
	return tool, ctx, func() { _ = s.Close() }
}

// ctxForTenant builds a ScheduleDef tool ctx scoped to a principal tenant,
// for the F38 body-tenant tests.
func ctxForTenant(tenant string) context.Context {
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "scheduler-orchestrator")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test", TenantID: tenant})
	ctx = tools.WithScheduleDefPolicy(ctx, tools.ScheduleDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: "scheduler-orchestrator",
	})
	return ctx
}

// bodyTenant reads the persisted def body's tenant_id (the run-execution
// tenant) for the active version under owningTenant.
func bodyTenant(t *testing.T, tool *ScheduleDef, owningTenant, name string) string {
	t.Helper()
	row, err := tool.Store.ScheduleDefGetActive(context.Background(), owningTenant, name)
	if err != nil {
		t.Fatalf("get active %s/%s: %v", owningTenant, name, err)
	}
	var m map[string]any
	if err := json.Unmarshal(row.Definition, &m); err != nil {
		t.Fatalf("unmarshal def: %v", err)
	}
	s, _ := m["tenant_id"].(string)
	return s
}

// TestScheduleDefTool_CreateStampsBodyTenant (F38): create stamps the
// run-execution tenant (def body tenant_id) from the authoritative principal,
// so the scheduler-fired run resolves the creator's substrate agents (which
// live under that tenant) instead of failing at the shared "" tenant.
// Fail-before: the body tenant_id stays "" (only the row was stamped).
func TestScheduleDefTool_CreateStampsBodyTenant(t *testing.T) {
	tool, _, cleanup := scheduleDefFixture(t)
	defer cleanup()

	res, _ := tool.Execute(ctxForTenant("tnt-a"), json.RawMessage(`{"op":"create","name":"tenant-sched","overlay":{"agent":"job-search-batch","schedule":"0 9 * * 1","user_id":"alice"}}`))
	if res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	if got := bodyTenant(t, tool, "tnt-a", "tenant-sched"); got != "tnt-a" {
		t.Errorf("def body tenant_id = %q, want tnt-a (F38: a fired run would resolve agents at the wrong tenant)", got)
	}
}

// TestScheduleDefTool_CreateExplicitBodyTenantWins: an explicit overlay
// tenant_id overrides the principal-tenant default (the documented
// owning-vs-execution split — an admin can author a def that runs as another
// tenant; a non-admin is refused, see trigger_exec_tenant_test.go).
func TestScheduleDefTool_CreateExplicitBodyTenantWins(t *testing.T) {
	tool, _, cleanup := scheduleDefFixture(t)
	defer cleanup()

	adminCtx := auth.WithPrincipal(ctxForTenant("tnt-a"), auth.Principal{TenantID: "tnt-a", Subject: "op", Scopes: []string{auth.ScopeAdmin}})
	res, _ := tool.Execute(adminCtx, json.RawMessage(`{"op":"create","name":"explicit-sched","overlay":{"agent":"job-search-batch","schedule":"0 9 * * 1","tenant_id":"exec-b"}}`))
	if res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	if got := bodyTenant(t, tool, "tnt-a", "explicit-sched"); got != "exec-b" {
		t.Errorf("def body tenant_id = %q, want exec-b (explicit overlay must win)", got)
	}
}

// TestScheduleDefTool_ForkStampsBodyTenant: a fork inherits the parent body's
// tenant, and an empty inherited tenant defaults to the fork-owner's tenant
// (F38). Here a dynamic base created under tnt-b is forked under tnt-b; the
// fork's body tenant must be tnt-b.
func TestScheduleDefTool_ForkStampsBodyTenant(t *testing.T) {
	tool, _, cleanup := scheduleDefFixture(t)
	defer cleanup()
	ctx := ctxForTenant("tnt-b")

	if res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"fork-base","overlay":{"agent":"job-search-batch","schedule":"0 9 * * 1","user_id":"alice"}}`)); res.IsError {
		t.Fatalf("create base: %s", res.Text)
	}
	if res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"fork-base","overlay":{"user_id":"bob"}}`)); res.IsError {
		t.Fatalf("fork: %s", res.Text)
	}
	if got := bodyTenant(t, tool, "tnt-b", "fork-base"); got != "tnt-b" {
		t.Errorf("forked def body tenant_id = %q, want tnt-b", got)
	}
}

func TestScheduleDefTool_CreateRefusesAScheduleThatCannotFire(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()
	wantCreatesRefused(t, tool, ctx, []badOverlay{
		{"invalid cron", `{"agent":"job-search-batch","schedule":"not a cron","user_id":"alice"}`, "invalid cron"},
		{"no agent", `{"schedule":"0 0 * * *"}`, "agent"},
	})
}

// The sweeper joins the active definition with its run state, so a schedule
// whose tool call wrote no state never fired (v1.x review finding 1). The
// fork's next fire comes from the tier it picks, which a fork once dropped
// (finding 2): the schedule then parked at the sweeper.
func TestScheduleDefTool_CreateAndForkSeedTheNextFire(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		what, call string
		loc        *time.Location
		hour       int
		within     time.Duration
	}{
		{"create", `{"op":"create","name":"seed-check","overlay":{"agent":"job-search-batch","schedule":"0 9 * * 1","user_id":"alice"}}`, time.UTC, 9, 7 * 24 * time.Hour},
		{"fork with a tier", `{"op":"fork","name":"job-search-template","overlay":{"user_id":"alice","user_tier":"high","user_credentials":{"jobs":"j","slack":"s"}}}`, berlin, 6, 25 * time.Hour},
	} {
		t.Run(tc.what, func(t *testing.T) {
			now := time.Now()
			out := mustDef(t, tool, ctx, tc.call)
			state, err := tool.Store.ScheduleRunStateGet(ctx, out["def_id"].(string))
			if err != nil {
				t.Fatalf("no run state after %s: %v", tc.what, err)
			}
			if next := state.NextRunAt; !next.After(now) || next.Sub(now) > tc.within || next.In(tc.loc).Hour() != tc.hour {
				t.Errorf("next_run_at = %v, want the schedule's next %02d:00 (now %v)", next, tc.hour, now)
			}
			if tier := atPath(out["definition"], "user_tier"); tc.what != "create" && tier != "high" {
				t.Errorf("stored user_tier = %v, want high", tier)
			}
		})
	}
}

func TestScheduleDefTool_ForkRefusesMissingRequiredCredentials(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()

	// Template requires credentials {jobs, slack}; supply only jobs.
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"job-search-template","overlay":{"user_id":"alice","user_credentials":{"jobs":"x"}}}`))
	if !res.IsError {
		t.Fatalf("fork with missing required cred should refuse; got %s", res.Text)
	}
	if !strings.Contains(res.Text, "required credential") || !strings.Contains(res.Text, "slack") {
		t.Errorf("refusal should name the missing key; got %s", res.Text)
	}
}

func TestScheduleDefTool_ForkPartialCredentialMerge(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()

	// First fork with full credentials.
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"job-search-template","overlay":{"user_id":"alice","user_credentials":{"jobs":"j1","slack":"s1"}}}`))
	if res.IsError {
		t.Fatalf("first fork: %s", res.Text)
	}
	out1 := decodeResult(t, res.Text)
	v1DefID := out1["def_id"].(string)

	// Second fork rotates ONLY slack — substrate must merge with v2's
	// credentials map so jobs is preserved.
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"job-search-template","parent_def_id":"`+v1DefID+`","overlay":{"user_credentials":{"slack":"s2"}}}`))
	if res.IsError {
		t.Fatalf("rotation fork: %s", res.Text)
	}
	// Verify the v3 row's persisted definition includes both jobs
	// (preserved from v2) + slack (rotated from v2's s1 → s2).
	// Read from the store: an answer shows a mask in place of a literal.
	out2 := decodeResult(t, res.Text)
	if out2["parent_def_id"].(string) != v1DefID {
		t.Errorf("parent_def_id = %q, want %q (rotation should chain)", out2["parent_def_id"], v1DefID)
	}
	row, err := tool.Store.ScheduleDefGet(ctx, out2["def_id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	var def mergedScheduleDef
	if err := json.Unmarshal(row.Definition, &def); err != nil {
		t.Fatal(err)
	}
	creds := def.UserCredentials
	if creds["jobs"] != "j1" {
		t.Errorf("jobs not preserved from parent fork; got %v, want j1 (RFC E §6: partial merge)", creds["jobs"])
	}
	if creds["slack"] != "s2" {
		t.Errorf("slack not rotated by overlay; got %v, want s2", creds["slack"])
	}
}

// TestScheduleDefTool_MaxFiresOverlaySemantics pins the *int reset
// semantics (RFC S / F36): a create sets the cap, a fork that OMITS
// max_fires inherits the parent's cap, and a fork with an EXPLICIT
// {max_fires:0} LIFTS the cap (unbounded) — the distinction a plain int
// (zero-sentinel) couldn't express. Fails on the int version of the field.
func TestScheduleDefTool_MaxFiresOverlaySemantics(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()

	// Create a bounded schedule (max_fires:3).
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"bounded-task","overlay":{"agent":"job-search-batch","schedule":"0 9 * * 1","user_id":"alice","max_fires":3}}`))
	if res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	v1 := out["def_id"].(string)
	if def := out["definition"].(map[string]any); def["max_fires"] != float64(3) {
		t.Fatalf("create max_fires = %v, want 3", def["max_fires"])
	}

	// Fork omitting max_fires → inherits the parent's 3.
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"bounded-task","parent_def_id":"`+v1+`","overlay":{"user_id":"bob"}}`))
	if res.IsError {
		t.Fatalf("inherit fork: %s", res.Text)
	}
	if def := decodeResult(t, res.Text)["definition"].(map[string]any); def["max_fires"] != float64(3) {
		t.Errorf("fork-omit max_fires = %v, want 3 inherited", def["max_fires"])
	}

	// Fork with explicit {max_fires:0} → resets to unbounded. The field is
	// either absent or present-as-0; both mean unbounded to the sweeper.
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"bounded-task","parent_def_id":"`+v1+`","overlay":{"max_fires":0}}`))
	if res.IsError {
		t.Fatalf("reset fork: %s", res.Text)
	}
	def := decodeResult(t, res.Text)["definition"].(map[string]any)
	if v, present := def["max_fires"]; present && v != float64(0) {
		t.Errorf("reset fork max_fires = %v, want unbounded (absent or 0)", v)
	}
}

// TestScheduleDefTool_AddHook adds a channel.publish hook to a forked
// def. Verifies: new version created, parent_def_id chains, hooks list
// now contains the appended hook, auto-promote landed.
func TestScheduleDefTool_AddHook(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()

	// Create a freestanding schedule with no hooks initially.
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"hook-target","overlay":{"agent":"job-search-batch","schedule":"0 9 * * 1","user_id":"alice"}}`))
	if res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	parentDefID := decodeResult(t, res.Text)["def_id"].(string)

	// Add a channel.publish hook.
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"add_hook","def_id":"`+parentDefID+`","hook":{"kind":"channel.publish","channel":"results-alice","payload":{"top":3}}}`))
	if res.IsError {
		t.Fatalf("add_hook: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if out["parent_def_id"].(string) != parentDefID {
		t.Errorf("parent_def_id = %q, want %q", out["parent_def_id"], parentDefID)
	}
	if out["promoted"].(bool) != true {
		t.Errorf("add_hook should auto-promote")
	}
	def := out["definition"].(map[string]any)
	hooks, ok := def["on_complete"].([]any)
	if !ok || len(hooks) != 1 {
		t.Fatalf("on_complete = %v, want 1-element slice", def["on_complete"])
	}
	h := hooks[0].(map[string]any)
	if h["kind"] != "channel.publish" || h["channel"] != "results-alice" {
		t.Errorf("hook = %v, want {kind:channel.publish, channel:results-alice}", h)
	}
}

// TestScheduleDefTool_RemoveHook removes a hook by index. Verifies the
// remaining hooks survive + index stability.
func TestScheduleDefTool_RemoveHook(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()

	// Create with 3 hooks via the create-with-overlay path.
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"hook-rm","overlay":{"agent":"job-search-batch","schedule":"0 9 * * 1","user_id":"alice","on_complete":[
		{"kind":"channel.publish","channel":"c1"},
		{"kind":"channel.publish","channel":"c2"},
		{"kind":"channel.publish","channel":"c3"}
	]}}`))
	if res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	parentDefID := decodeResult(t, res.Text)["def_id"].(string)

	// Remove the middle hook (index 1).
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"remove_hook","def_id":"`+parentDefID+`","hook_index":1}`))
	if res.IsError {
		t.Fatalf("remove_hook: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	def := out["definition"].(map[string]any)
	hooks := def["on_complete"].([]any)
	if len(hooks) != 2 {
		t.Fatalf("after remove, hook count = %d, want 2", len(hooks))
	}
	if hooks[0].(map[string]any)["channel"] != "c1" {
		t.Errorf("survivors[0].channel = %v, want c1", hooks[0].(map[string]any)["channel"])
	}
	if hooks[1].(map[string]any)["channel"] != "c3" {
		t.Errorf("survivors[1].channel = %v, want c3 (c2 was removed)", hooks[1].(map[string]any)["channel"])
	}
}

// TestMergedScheduleDef_DriftDetection_CaptureDisabledMarker pins the marker
// a snapshot restore writes on a def whose literal credentials were stripped.
// The tag-set tests above catch it going missing from ONE mirror; this one
// also catches it leaving all three at once, and pins the nested keys
// pairwise — the restore writes them as raw JSON, the fork reads them here,
// and the sweeper reads them there.
func TestMergedScheduleDef_DriftDetection_CaptureDisabledMarker(t *testing.T) {
	for name, tags := range map[string]map[string]bool{
		"builtin.mergedScheduleDef":   jsonTagsOfFields(reflect.TypeOf(mergedScheduleDef{})),
		"lookup.SubstrateScheduleDef": jsonTagsOfFields(reflect.TypeOf(lookup.SubstrateScheduleDef{})),
		"scheduler.scheduleDef":       scheduler.ScheduleDefJSONTagsForDrift(),
	} {
		if !tags["capture_disabled"] {
			t.Errorf("%s has no capture_disabled field; a def restored without its credentials would lose its marker there", name)
		}
	}
	want := map[string]bool{"stripped_credentials": true}
	for name, tags := range map[string]map[string]bool{
		"builtin.mergedScheduleCaptureDisabled":   jsonTagsOfFields(reflect.TypeOf(mergedScheduleCaptureDisabled{})),
		"lookup.SubstrateScheduleCaptureDisabled": jsonTagsOfFields(reflect.TypeOf(lookup.SubstrateScheduleCaptureDisabled{})),
		"scheduler.scheduleCaptureDisabled":       scheduler.ScheduleCaptureDisabledJSONTagsForDrift(),
	} {
		if !reflect.DeepEqual(tags, want) {
			t.Errorf("%s keys = %v, want %v", name, tags, want)
		}
	}
}

// TestMergedScheduleDef_DriftDetection_OperatorLayerBit pins the authority bit
// the scheduler reads to let a tenant-less consolidation fan-out sweep every
// tenant. The tag-set tests above catch it going missing from ONE mirror; this
// one also catches it leaving all three at once — which would silently confine
// every operator fan-out the tool wrote to tenant "".
func TestMergedScheduleDef_DriftDetection_OperatorLayerBit(t *testing.T) {
	for name, tags := range map[string]map[string]bool{
		"builtin.mergedScheduleDef":   jsonTagsOfFields(reflect.TypeOf(mergedScheduleDef{})),
		"lookup.SubstrateScheduleDef": jsonTagsOfFields(reflect.TypeOf(lookup.SubstrateScheduleDef{})),
		"scheduler.scheduleDef":       scheduler.ScheduleDefJSONTagsForDrift(),
	} {
		if !tags["operator_layer"] {
			t.Errorf("%s has no operator_layer field; an operator-authored fan-out would lose its reach there", name)
		}
	}
	raw, err := json.Marshal(mergedScheduleDef{Agent: "a", OperatorLayer: true})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var read lookup.SubstrateScheduleDef
	if err := json.Unmarshal(raw, &read); err != nil || !read.OperatorLayer {
		t.Errorf("operator_layer did not round-trip write → lookup (err %v): %s", err, raw)
	}
}

// A hook edit writes a new version, so it is held to what any write of the
// definition is: valid content, and a grant on the schedule's name.
func TestScheduleDefTool_HookEditsAreRefused(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()
	id := createDefFor(t, tool, ctx, "hooked", `{"agent":"job-search-batch","schedule":"0 9 * * 1","user_id":"alice","on_complete":[{"kind":"channel.publish","channel":"c1"}]}`)
	elsewhere := tools.WithScheduleDefPolicy(ctx, tools.ScheduleDefPolicyValue{Scopes: []string{"named:other-sched"}})
	for _, tc := range []struct {
		rule     string
		ctx      context.Context
		edit     string
		mentions string
	}{
		{"unknown hook kind", ctx, `"op":"add_hook","hook":{"kind":"slack.post","channel":"x"}`, "unknown kind"},
		{"index past the last hook", ctx, `"op":"remove_hook","hook_index":5`, "out of range"},
		{"add without a grant on the name", elsewhere, `"op":"add_hook","hook":{"kind":"channel.publish","channel":"x"}`, "schedule_def_scopes"},
		{"remove without a grant on the name", elsewhere, `"op":"remove_hook","hook_index":0`, "schedule_def_scopes"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			wantRefused(t, execDef(t, tool, tc.ctx, `{"def_id":"`+id+`",`+tc.edit+`}`), tc.edit, tc.mentions)
		})
	}
	if v := listedVersions(t, tool, ctx, "hooked"); len(v) != 1 {
		t.Errorf("the refused edits wrote %d versions", len(v)-1)
	}
}

// TestScheduleDefTool_BootstrapStaticSchedules — the autonomous-firing fix:
// a yaml-declared schedule with no active substrate version is materialized
// (create v1 + promote + seed run_state) so the sweeper's substrate-only
// due-query finds it. Symmetric with dynamically-created schedules.
func TestScheduleDefTool_BootstrapStaticSchedules(t *testing.T) {
	tool, _, cleanup := scheduleDefFixture(t)
	defer cleanup()
	// A simple-cron static schedule alongside the fixture's tier template.
	tool.Cfg.ScheduledRuns["nightly"] = config.ScheduledRun{
		Agent:    "job-search-batch",
		Schedule: "0 3 * * *",
		Prompt: []config.ScheduledRunSegment{{Role: "user", Content: []config.ScheduledRunSegmentContent{
			{Type: "trusted-text", Text: "go"},
		}}},
		Enabled: true,
	}
	bg := context.Background()

	// Pre-state: neither static name has an active substrate version.
	for _, n := range []string{"nightly", "job-search-template"} {
		if _, err := tool.Store.ScheduleDefGetActive(bg, "", n); err == nil {
			t.Fatalf("%s unexpectedly has an active version before bootstrap", n)
		}
	}

	n, err := tool.BootstrapStaticSchedules(bg)
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if n != 2 {
		t.Errorf("bootstrapped %d, want 2", n)
	}

	// Both now have an active, bootstrapped-from-static version.
	for _, name := range []string{"nightly", "job-search-template"} {
		row, gerr := tool.Store.ScheduleDefGetActive(bg, "", name)
		if gerr != nil {
			t.Errorf("%s: no active version after bootstrap: %v", name, gerr)
			continue
		}
		if !row.BootstrappedFromStatic {
			t.Errorf("%s: expected BootstrappedFromStatic=true", name)
		}
	}

	// The cron schedule is now fireable — appears in the substrate due-set
	// within a window past its next fire (proves run_state was seeded).
	due, err := tool.Store.ScheduleRunStateListDue(bg, time.Now().Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range due {
		if d.Name == "nightly" {
			found = true
		}
	}
	if !found {
		t.Error("nightly not in the due-set within 48h — run_state was not seeded (won't fire autonomously)")
	}

	// Idempotent: a second boot bootstraps nothing.
	n2, err := tool.BootstrapStaticSchedules(bg)
	if err != nil {
		t.Fatal(err)
	}
	if n2 != 0 {
		t.Errorf("second bootstrap seeded %d, want 0 (idempotent)", n2)
	}
}

// TestScheduleDefTool_BootstrapStaticSchedules_ReconcilesChangedYaml is the
// regression for the shadowed-config bug: an operator set `enabled: true` in
// yaml and restarted, and the schedule stayed disabled forever. The def had
// been materialized while it was `enabled: false`, and bootstrap treated any
// existing active version as done — so the yaml was permanently shadowed by
// whatever was persisted first, silently, with no way to tell config from
// reality.
//
// Boot once, edit the yaml, boot again: the change must take effect.
func TestScheduleDefTool_BootstrapStaticSchedules_ReconcilesChangedYaml(t *testing.T) {
	tool, _, cleanup := scheduleDefFixture(t)
	defer cleanup()
	bg := context.Background()

	tool.Cfg.ScheduledRuns["nightly"] = config.ScheduledRun{
		Agent:    "job-search-batch",
		Schedule: "0 3 * * *",
		Prompt: []config.ScheduledRunSegment{{Role: "user", Content: []config.ScheduledRunSegmentContent{
			{Type: "trusted-text", Text: "go"},
		}}},
		Enabled: false, // the state the operator later flips
	}
	if _, err := tool.BootstrapStaticSchedules(bg); err != nil {
		t.Fatalf("first bootstrap: %v", err)
	}
	first, err := tool.Store.ScheduleDefGetActive(bg, "", "nightly")
	if err != nil {
		t.Fatalf("get active after first bootstrap: %v", err)
	}
	if enabled, _ := scheduleDefEnabled(t, first); enabled {
		t.Fatal("fixture precondition: the first materialized def should be disabled")
	}

	// The operator edits the yaml and restarts.
	sr := tool.Cfg.ScheduledRuns["nightly"]
	sr.Enabled = true
	sr.Schedule = "0 4 * * *"
	tool.Cfg.ScheduledRuns["nightly"] = sr

	n, err := tool.BootstrapStaticSchedules(bg)
	if err != nil {
		t.Fatalf("second bootstrap: %v", err)
	}
	if n != 1 {
		t.Errorf("second bootstrap reconciled %d, want 1 — the yaml edit must take effect", n)
	}

	after, err := tool.Store.ScheduleDefGetActive(bg, "", "nightly")
	if err != nil {
		t.Fatalf("get active after reconcile: %v", err)
	}
	if after.DefID == first.DefID {
		t.Fatal("the active def is unchanged — the yaml is still shadowed by the first-materialized copy")
	}
	if !after.BootstrappedFromStatic {
		t.Error("the reconciled def must stay bootstrapped-from-static, or the NEXT yaml edit is shadowed again")
	}
	enabled, schedule := scheduleDefEnabled(t, after)
	if !enabled {
		t.Error("yaml said enabled: true but the active def is still disabled — this is the reported bug")
	}
	if schedule != "0 4 * * *" {
		t.Errorf("active def cron = %q, want the edited 0 4 * * *", schedule)
	}

	// ...and reconciliation is still idempotent: a third boot with unchanged
	// yaml must not churn a new version (which would reset next_run_at forever).
	n3, err := tool.BootstrapStaticSchedules(bg)
	if err != nil {
		t.Fatal(err)
	}
	if n3 != 0 {
		t.Errorf("third bootstrap materialized %d, want 0 — unchanged yaml must not re-version", n3)
	}
}

// scheduleDefEnabled reads `enabled` + `schedule` out of a persisted schedule
// definition. Enabled is a *bool on the write side; absent = not enabled.
func scheduleDefEnabled(t *testing.T, row store.ScheduleDefRow) (bool, string) {
	t.Helper()
	var def struct {
		Enabled  *bool  `json:"enabled"`
		Schedule string `json:"schedule"`
	}
	if err := json.Unmarshal(row.Definition, &def); err != nil {
		t.Fatalf("parse definition %s: %v", row.DefID, err)
	}
	return def.Enabled != nil && *def.Enabled, def.Schedule
}

// TestScheduleDefTool_BootstrapStaticSchedules_DoesNotClobberFork — a static
// name that already has an active FORK is left untouched (yaml never clobbers
// a deliberate operator override).
func TestScheduleDefTool_BootstrapStaticSchedules_DoesNotClobberFork(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"job-search-template","overlay":{"user_id":"alice","user_tier":"high","user_credentials":{"jobs":"j","slack":"s"}}}`))
	if res.IsError {
		t.Fatalf("fork: %s", res.Text)
	}
	before, err := tool.Store.ScheduleDefGetActive(context.Background(), "", "job-search-template")
	if err != nil {
		t.Fatalf("get active after fork: %v", err)
	}

	n, err := tool.BootstrapStaticSchedules(context.Background())
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if n != 0 {
		t.Errorf("bootstrap seeded %d, want 0 — an active fork must be preserved", n)
	}
	after, _ := tool.Store.ScheduleDefGetActive(context.Background(), "", "job-search-template")
	if before.DefID != after.DefID {
		t.Errorf("bootstrap clobbered the active fork: %s → %s", before.DefID, after.DefID)
	}
	if after.BootstrappedFromStatic {
		t.Error("active version is now bootstrapped-from-static — the fork was overwritten")
	}
}
