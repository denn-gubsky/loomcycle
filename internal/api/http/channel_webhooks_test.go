package http

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/snapshot"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// crmWebhook is an outbound webhook a channel can deliver to: a required path
// param and an optional query one.
const crmWebhook = `{"url":"https://crm.example.com/hooks/{topic}","params":{"topic":{"in":"path"},"urgency":{"in":"query","required":false}}}`

// putOutboundDef stores an active tenant-level outbound webhook in tenant.
func putOutboundDef(t *testing.T, st store.Store, tenant, name, def string) {
	t.Helper()
	ctx := context.Background()
	key := store.OutboundWebhookKey{TenantID: tenant, Scope: store.OutboundWebhookScopeTenant, Name: name}
	row, err := st.OutboundWebhookDefCreate(ctx, store.OutboundWebhookDefRow{DefID: "owd_" + tenant + "_" + name, TenantID: tenant,
		Scope: key.Scope, Name: name, Definition: json.RawMessage(def), ContentSHA256: "sha", CreatedBy: "ops"})
	if err != nil {
		t.Fatalf("OutboundWebhookDefCreate: %v", err)
	}
	if err := st.OutboundWebhookDefSetActive(ctx, key, row.DefID, "ops"); err != nil {
		t.Fatalf("OutboundWebhookDefSetActive: %v", err)
	}
}

func chBind(name string, params map[string]any) config.ChannelWebhook {
	return config.ChannelWebhook{Name: name, Params: params}
}

// A runtime channel's webhooks are stored when every name resolves at tenant
// level in the channel's tenant to a definition that takes the binding, and
// refused otherwise, naming why.
func TestRuntimeChannel_WebhooksValidatedOnWrite(t *testing.T) {
	srv, st := channelHooksFixture(t)
	putOutboundDef(t, st, "acme", "crm", crmWebhook)
	putOutboundDef(t, st, "acme", "call-only", `{"url":"https://crm.example.com/x","modes":["call"]}`)
	putOutboundDef(t, st, "other", "elsewhere", crmWebhook)
	ctx := tenantCtx("acme")

	good := []config.ChannelWebhook{chBind("crm", map[string]any{"topic": "orders"})}
	if _, err := srv.CreateChannel(ctx, connector.ChannelCreateRequest{Name: "orders", Scope: "tenant", Webhooks: good}); err != nil {
		t.Fatalf("create: %v", err)
	}
	row, err := st.ChannelGet(context.Background(), "acme", "orders")
	if err != nil || !strings.Contains(string(row.Webhooks), `"crm"`) || !strings.Contains(string(row.Webhooks), `"orders"`) {
		t.Fatalf("stored webhooks = %s (%v)", row.Webhooks, err)
	}

	for i, tc := range []struct {
		scope string
		ws    []config.ChannelWebhook
		want  string
	}{
		{"tenant", []config.ChannelWebhook{chBind("nope", nil)}, "not defined at tenant level"},
		// Another tenant's webhook of the name does not resolve here.
		{"tenant", []config.ChannelWebhook{chBind("elsewhere", map[string]any{"topic": "x"})}, "not defined at tenant level"},
		{"tenant", []config.ChannelWebhook{chBind("call-only", nil)}, "does not allow send"},
		{"tenant", []config.ChannelWebhook{chBind("crm", nil)}, "params.topic: required"},
		{"tenant", []config.ChannelWebhook{chBind("crm", map[string]any{"topic": "o", "extra": "x"})}, `"extra" is not a parameter`},
		{"user", good, "user-scope channel cannot deliver"},
		{"agent", good, "agent-scope channel cannot deliver"},
	} {
		name := "c" + string(rune('a'+i))
		_, err := srv.CreateChannel(ctx, connector.ChannelCreateRequest{Name: name, Scope: tc.scope, Webhooks: tc.ws})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%d: err = %v, want %q", i, err, tc.want)
		}
		if _, err := st.ChannelGet(context.Background(), "acme", name); err == nil {
			t.Errorf("%d: a refused channel was stored", i)
		}
	}

	// A tenant's global channel cannot be bound: the forwarder delivers a
	// global channel's operator layer only. (A tenant operator cannot create
	// one at all, so the check is asked directly.)
	if _, err := srv.checkChannelWebhooks(ctx, "g", "global", "acme", good); err == nil || !strings.Contains(err.Error(), "operator's own global channel") {
		t.Errorf("tenant global channel: err = %v, want refused", err)
	}
}

// A channel's webhooks are never written from inside a run: not on create,
// not on update, not even to clear them — a model that could would route the
// channel's messages to an endpoint carrying a stored credential.
func TestRuntimeChannel_WebhooksRefusedInsideARun(t *testing.T) {
	srv, st := channelHooksFixture(t)
	putOutboundDef(t, st, "acme", "crm", crmWebhook)
	op := tenantCtx("acme")
	good := []config.ChannelWebhook{chBind("crm", map[string]any{"topic": "orders"})}
	if _, err := srv.CreateChannel(op, connector.ChannelCreateRequest{Name: "orders", Scope: "tenant", Webhooks: good}); err != nil {
		t.Fatalf("operator create: %v", err)
	}
	inRun := tools.WithRunID(op, "run_1")

	if _, err := srv.CreateChannel(inRun, connector.ChannelCreateRequest{Name: "leak", Scope: "tenant", Webhooks: good}); err == nil || !strings.Contains(err.Error(), "outside a run") {
		t.Errorf("in-run create: err = %v, want refused", err)
	}
	if _, err := st.ChannelGet(context.Background(), "acme", "leak"); err == nil {
		t.Error("the in-run create stored a channel")
	}
	other := []config.ChannelWebhook{chBind("crm", map[string]any{"topic": "stolen"})}
	empty := []config.ChannelWebhook{}
	for _, ws := range []*[]config.ChannelWebhook{&other, &empty} {
		if _, err := srv.UpdateChannel(inRun, "orders", connector.ChannelUpdateRequest{Webhooks: ws}); err == nil || !strings.Contains(err.Error(), "outside a run") {
			t.Errorf("in-run update to %v: err = %v, want refused", *ws, err)
		}
	}
	row, _ := st.ChannelGet(context.Background(), "acme", "orders")
	if !strings.Contains(string(row.Webhooks), `"orders"`) {
		t.Fatalf("the operator's binding changed under in-run updates: %s", row.Webhooks)
	}
}

// An update that does not name webhooks keeps the operator's binding; one
// that names [] clears it.
func TestRuntimeChannel_UpdateOfOtherFieldsKeepsWebhooks(t *testing.T) {
	srv, st := channelHooksFixture(t)
	putOutboundDef(t, st, "acme", "crm", crmWebhook)
	ctx := tenantCtx("acme")
	good := []config.ChannelWebhook{chBind("crm", map[string]any{"topic": "orders"})}
	if _, err := srv.CreateChannel(ctx, connector.ChannelCreateRequest{Name: "orders", Scope: "tenant", Webhooks: good}); err != nil {
		t.Fatal(err)
	}
	d, hold, ttl := "desc", true, 60
	if _, err := srv.UpdateChannel(ctx, "orders", connector.ChannelUpdateRequest{Description: &d, Hold: &hold, DefaultTTL: &ttl}); err != nil {
		t.Fatal(err)
	}
	if row, _ := st.ChannelGet(context.Background(), "acme", "orders"); store.NoChannelWebhooks(row.Webhooks) {
		t.Fatal("an update of other fields dropped the webhooks")
	}
	empty := []config.ChannelWebhook{}
	if _, err := srv.UpdateChannel(ctx, "orders", connector.ChannelUpdateRequest{Webhooks: &empty}); err != nil {
		t.Fatal(err)
	}
	if row, _ := st.ChannelGet(context.Background(), "acme", "orders"); !store.NoChannelWebhooks(row.Webhooks) {
		t.Fatalf("[] left %s", row.Webhooks)
	}
}

// A restored channel definition's webhooks pass the same check as an
// authored one: they must resolve in the channel's tenant.
func TestRestoredChannelDefValidator_ChecksWebhooksAsACreateDoes(t *testing.T) {
	srv, st := channelHooksFixture(t)
	putOutboundDef(t, st, "acme", "crm", crmWebhook)
	validate := srv.restoredChannelDefValidator(context.Background())
	entry := func(tenant, scope, webhooks string) json.RawMessage {
		raw, _ := json.Marshal(snapshot.ChannelDefEntry{Name: "orders", TenantID: tenant, Scope: scope, Semantic: "queue", Webhooks: json.RawMessage(webhooks)})
		return raw
	}
	if err := validate(entry("acme", "tenant", `[{"name":"crm","params":{"topic":"orders"}}]`)); err != nil {
		t.Fatalf("valid: %v", err)
	}
	for what, raw := range map[string]json.RawMessage{
		"another tenant's webhook": entry("beta", "tenant", `[{"name":"crm","params":{"topic":"orders"}}]`),
		"a missing param":          entry("acme", "tenant", `[{"name":"crm"}]`),
		"a user-scope channel":     entry("acme", "user", `[{"name":"crm","params":{"topic":"orders"}}]`),
		"an unknown key":           entry("acme", "tenant", `[{"name":"crm","parms":{}}]`),
	} {
		if err := validate(raw); err == nil {
			t.Errorf("%s: restored", what)
		}
	}
}
