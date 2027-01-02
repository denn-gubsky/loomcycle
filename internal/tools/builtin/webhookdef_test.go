package builtin

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// webhookDefFixture builds a WebhookDef tool over in-memory SQLite + a
// stub Config with one yaml template (a spawn-delivery hmac webhook).
// Mirrors a2aAgentDefFixture (RFC H WH-2).
func webhookDefFixture(t *testing.T) (*WebhookDef, context.Context, func()) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	cfg := &config.Config{
		Webhooks: map[string]config.Webhook{
			"gh-push": {
				Enabled:  true,
				Delivery: "spawn",
				Agent:    "intake",
				Auth: config.WebhookAuth{
					Kind:             "hmac",
					Algorithm:        "sha256",
					SigningSecretEnv: "LOOMCYCLE_WH_SECRET",
				},
			},
		},
	}
	tool := &WebhookDef{
		Store:               s,
		Cfg:                 cfg,
		MaxDefinitionBytes:  131072,
		MaxDescriptionBytes: 8192,
	}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "webhook-orchestrator")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test"})
	// Off a run, as the operator: whom the promote guard lets through is
	// def_guard_trigger_families_test.go's subject.
	ctx = tools.WithCallerTier(ctx, tools.TierOperatorPlane)
	ctx = tools.WithWebhookDefPolicy(ctx, tools.WebhookDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: "webhook-orchestrator",
	})
	return tool, ctx, func() { _ = s.Close() }
}

// TestWebhookDefTool_CreateStampsTenant is the F30 regression: a runtime
// webhook created under a principal whose tenant is "default" must persist
// that tenant in its definition, so the spawn path resolves a dynamic agent
// under the SAME tenant the AgentDef substrate stored it. Before the fix the
// tenant was left "" → `lookup.Webhook` returned TenantID="" → buildRunInput
// spawned under "" → "unknown agent". Asserts through the resolution path the
// webhook receiver actually uses.
func TestWebhookDefTool_CreateStampsTenant(t *testing.T) {
	tool, ctx, cleanup := webhookDefFixture(t)
	defer cleanup()
	// Re-stamp the run identity with a tenant (the legacy token resolves "default").
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test", TenantID: "default"})

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"adhoc","overlay":{"delivery":"spawn","agent":"intake","auth":{"kind":"hmac","signing_secret_env":"LOOMCYCLE_S"}}}`))
	if res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	wd, ok := lookup.Webhook(ctx, tool.Store, tool.Cfg, "default", "adhoc")
	if !ok {
		t.Fatalf("lookup.Webhook(adhoc): not found")
	}
	if wd.TenantID != "default" {
		t.Errorf("resolved TenantID = %q, want %q (F30: un-stamped tenant → unknown agent at spawn)", wd.TenantID, "default")
	}
}

// TestWebhookDefTool_ForkStampsTenant — the fork twin of the F30 regression.
// Forks a DYNAMIC webhook (not in yaml; lookup.Webhook is yaml-first, so a
// forked yaml name would be shadowed by the static def). The parent is created
// under no tenant, so the FORK — not the create — is what must stamp it.
func TestWebhookDefTool_ForkStampsTenant(t *testing.T) {
	tool, ctx, cleanup := webhookDefFixture(t)
	defer cleanup()

	// Create the dynamic parent under the fixture ctx (no tenant → TenantID "").
	if res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"adhoc","overlay":{"delivery":"spawn","agent":"intake","auth":{"kind":"hmac","signing_secret_env":"LOOMCYCLE_S"}}}`)); res.IsError {
		t.Fatalf("create parent: %s", res.Text)
	}
	// Fork it under a tenant.
	tctx := tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test", TenantID: "default"})
	if res, _ := tool.Execute(tctx, json.RawMessage(`{"op":"fork","name":"adhoc","overlay":{"agent":"intake2"}}`)); res.IsError {
		t.Fatalf("fork: %s", res.Text)
	}
	wd, ok := lookup.Webhook(tctx, tool.Store, tool.Cfg, "default", "adhoc")
	if !ok {
		t.Fatalf("lookup.Webhook(adhoc): not found")
	}
	if wd.TenantID != "default" {
		t.Errorf("forked TenantID = %q, want %q", wd.TenantID, "default")
	}
}

func TestWebhookDefTool_CreateRefusesAWebhookThatCannotDeliver(t *testing.T) {
	tool, ctx, cleanup := webhookDefFixture(t)
	defer cleanup()
	const auth = `"auth":{"signing_secret_env":"LOOMCYCLE_S"}`
	wantCreatesRefused(t, tool, ctx, []badOverlay{
		{"unknown delivery", `{"delivery":"carrier-pigeon","agent":"a",` + auth + `}`, "unknown delivery"},
		{"spawn without agent", `{"delivery":"spawn",` + auth + `}`, "requires agent"},
		{"channel with agent", `{"delivery":"channel","channel":"c","agent":"a",` + auth + `}`, "forbids agent"},
		// RFC H Decision 11: a channel message carries no credentials, not
		// from the environment and not from the payload.
		{"channel with credentials", `{"delivery":"channel","channel":"c",` + auth + `,"user_credentials_from_env":{"peer":"LOOMCYCLE_PEER_TOKEN"}}`, "user_credentials_from_env"},
		{"channel with a credential from the payload", `{"delivery":"channel","channel":"c",` + auth + `,"payload_mapping":{"user_credentials.token":"$.token"}}`, "user_credentials.token"},
		{"hmac without its secret", `{"delivery":"spawn","agent":"a","auth":{"kind":"hmac"}}`, "signing_secret_env"},
		{"bearer without its token", `{"delivery":"spawn","agent":"a","auth":{"kind":"bearer"}}`, "bearer_token_env"},
		{"secret is not a variable name", `{"delivery":"spawn","agent":"a","auth":{"kind":"hmac","signing_secret_env":"lower-case"}}`, "valid env-var name"},
		{"sync timeout out of range", `{"delivery":"spawn","agent":"a",` + auth + `,"sync_response":{"enabled":true,"timeout_ms":120000}}`, "timeout_ms"},
	})
	mustDef(t, tool, ctx, createInput("to-channel", `{"delivery":"channel","channel":"_system/webhooks","auth":{"kind":"bearer","bearer_token_env":"LOOMCYCLE_TOKEN"}}`))
}

// TestWebhookDefTool_ForkFlipsDeliveryMode verifies the overlay can flip
// a webhook from spawn to channel without leaving the stale agent that
// would trip the channel-forbids-agent refusal.
func TestWebhookDefTool_ForkFlipsDeliveryMode(t *testing.T) {
	tool, ctx, cleanup := webhookDefFixture(t)
	defer cleanup()

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"gh-push","overlay":{"delivery":"channel","channel":"_system/webhooks"}}`))
	if res.IsError {
		t.Fatalf("fork flip: %s", res.Text)
	}
	def := decodeResult(t, res.Text)["definition"].(map[string]any)
	if _, ok := def["agent"]; ok {
		t.Errorf("agent should be cleared after flipping to channel; got %v", def["agent"])
	}
	if def["channel"] != "_system/webhooks" {
		t.Errorf("channel = %v, want _system/webhooks", def["channel"])
	}
}
