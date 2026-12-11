package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

func lookupWebhooks(t *testing.T, tool *AgentDef, name string) string {
	t.Helper()
	def, ok := lookup.Agent(context.Background(), tool.Store, tool.Cfg, "", name)
	if !ok {
		t.Fatalf("%s not found", name)
	}
	return strings.Join(def.Webhooks, ",")
}

// RFC HX D7: webhooks authored over the substrate survive persist and
// resolve, a fork that does not send them keeps its parent's, and a create or
// fork that changes only them mints a new version (they are not part of the
// content hash, so the create dedup has to compare them).
func TestAgentDefTool_WebhooksSurviveCreateAndFork(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctx = operatorPlane(ctx)

	for _, tc := range []struct{ name, field, want string }{
		{"hook-absent", ``, ""},
		{"hook-one", `,"webhooks":["deploy"]`, "deploy"},
		{"hook-two", `,"webhooks":["deploy","notify"]`, "deploy,notify"},
	} {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"`+tc.name+`","promote":true,"overlay":{
			"system_prompt":"call","tools":["Webhook"]`+tc.field+`}}`))
		if res.IsError {
			t.Fatalf("create %s: %s", tc.name, res.Text)
		}
		if got := lookupWebhooks(t, tool, tc.name); got != tc.want {
			t.Errorf("%s: webhooks = %q, want %q", tc.name, got, tc.want)
		}
	}

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"hook-one","promote":true,"overlay":{
		"system_prompt":"call","tools":["Webhook"],"webhooks":["deploy","notify"]}}`))
	if res.IsError {
		t.Fatalf("re-create changing only webhooks: %s", res.Text)
	}
	if got := lookupWebhooks(t, tool, "hook-one"); got != "deploy,notify" {
		t.Errorf("a create changing only webhooks deduplicated: webhooks = %q, want deploy,notify", got)
	}

	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"hook-two","promote":true,"overlay":{"system_prompt":"call more"}}`))
	if res.IsError {
		t.Fatalf("fork: %s", res.Text)
	}
	if got := lookupWebhooks(t, tool, "hook-two"); got != "deploy,notify" {
		t.Errorf("after a fork that did not send them: webhooks = %q, want deploy,notify", got)
	}

	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"hook-two","promote":true,"overlay":{"webhooks":["notify"]}}`))
	if res.IsError {
		t.Fatalf("fork changing only webhooks: %s", res.Text)
	}
	if got := lookupWebhooks(t, tool, "hook-two"); got != "notify" {
		t.Errorf("after a fork that changed only them: webhooks = %q, want notify", got)
	}
}

// A fork of a YAML agent keeps the YAML agent's webhooks. Read from the fork's
// own stored row: lookup would answer from the static agent itself.
func TestAgentDefTool_ForkOfAStaticAgentKeepsItsWebhooks(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	tool.Cfg.Agents["notifier"] = config.AgentDef{Model: "m", SystemPrompt: "notify", Tools: []string{"Webhook"}, Webhooks: []string{"deploy", "notify"}}

	res, _ := tool.Execute(operatorPlane(ctx), json.RawMessage(`{"op":"fork","name":"notifier","promote":true,"overlay":{"system_prompt":"notify carefully"}}`))
	if res.IsError {
		t.Fatalf("fork: %s", res.Text)
	}
	row, err := tool.Store.AgentDefGetActive(context.Background(), tools.RunIdentity(ctx).TenantID, "notifier")
	if err != nil {
		t.Fatalf("AgentDefGetActive: %v", err)
	}
	var stored lookup.SubstrateAgentDef
	if err := json.Unmarshal(row.Definition, &stored); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(stored.Webhooks, ","); got != "deploy,notify" {
		t.Errorf("the stored fork of a static agent has webhooks %q, want deploy,notify", got)
	}
}

// The write path refuses a grant yaml would refuse, even for the operator.
func TestAgentDefTool_RefusesAnInvalidWebhooksGrant(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	for _, tc := range []struct{ what, list, mentions string }{
		{"a pattern", `["deploy-*"]`, "webhooks[0]"},
		{"a wildcard", `["*"]`, "webhooks[0]"},
		{"a duplicate", `["deploy","deploy"]`, "listed twice"},
	} {
		res, _ := tool.Execute(operatorPlane(ctx), json.RawMessage(`{"op":"create","name":"caller","overlay":{"webhooks":`+tc.list+`}}`))
		wantRefused(t, res, tc.what, tc.mentions)
	}
}

// The ceiling (RFC HX D7): an in-run author may grant only the webhooks its
// own run may call, plus what a forked version already had. Unset and [] grant
// nothing and are within every ceiling.
func TestAgentDefCreate_WebhooksCeilingHoldsAnAuthorToItsOwnGrant(t *testing.T) {
	tool, ctx := ceilingFixture(t) // in-run author holding no webhook

	for name, list := range map[string]string{"sdlc/unset": ``, "sdlc/empty": `,"webhooks":[]`} {
		if res := agentDefOp(t, tool, ctx, "create", name, `{"history_scope":["user"]`+list+`}`); res.IsError {
			t.Fatalf("%s: a grant of nothing was refused: %s", name, res.Text)
		}
	}
	wantRefused(t, agentDefOp(t, tool, ctx, "create", "sdlc/h0", `{"history_scope":["user"],"webhooks":["deploy"]}`),
		"a webhook granted by an author holding none", "webhooks:", `"deploy"`)

	caller := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Webhooks = tools.WebhookGrant{Names: []string{"deploy"}}
	})
	if res := agentDefOp(t, tool, caller, "create", "sdlc/h1", `{"history_scope":["user"],"webhooks":["deploy"]}`); res.IsError {
		t.Fatalf("a webhook within the author's own grant refused: %s", res.Text)
	}
	wantRefused(t, agentDefOp(t, tool, caller, "create", "sdlc/h2", `{"history_scope":["user"],"webhooks":["deploy","billing"]}`),
		"a webhook the author does not hold", "webhooks:", `"billing"`)

	// An operator mints an agent holding billing; an author holding only
	// deploy may fork it keeping billing (the forked version's), but cannot
	// fork its own deploy-only agent into a billing caller.
	op := operatorPlane(authz.WithMode(context.Background(), authz.ModeCompat))
	op = tools.UpdateRunPolicy(op, func(rp *tools.RunPolicy) { rp.AgentDef = tools.AgentDefPolicyValue{Scopes: []string{"any"}} })
	if res, _ := tool.Execute(op, json.RawMessage(`{"op":"create","name":"sdlc/biller","promote":true,
		"overlay":{"history_scope":["user"],"webhooks":["billing"]}}`)); res.IsError {
		t.Fatalf("operator create: %s", res.Text)
	}
	if res := agentDefOp(t, tool, caller, "fork", "sdlc/biller", `{"system_prompt":"again"}`); res.IsError {
		t.Fatalf("fork keeping the base's webhooks: %s", res.Text)
	}
	wantRefused(t, agentDefOp(t, tool, caller, "fork", "sdlc/h1", `{"webhooks":["deploy","billing"]}`),
		"fork widening to a webhook neither holds", "webhooks:", `"billing"`)
}
