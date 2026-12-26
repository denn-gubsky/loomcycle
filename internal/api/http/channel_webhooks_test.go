package http

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/snapshot"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/webhookout"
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

	// A user-scope channel is accepted, even naming a webhook with no
	// tenant-level definition (a user's own may be the only one); a
	// tenant-level definition that exists is still checked.
	if _, err := srv.CreateChannel(ctx, connector.ChannelCreateRequest{Name: "inbox", Scope: "user",
		Webhooks: []config.ChannelWebhook{chBind("personal", nil), chBind("crm", map[string]any{"topic": "inbox"})}}); err != nil {
		t.Errorf("user-scope binding: %v", err)
	}
	if _, err := srv.CreateChannel(ctx, connector.ChannelCreateRequest{Name: "inbox2", Scope: "user",
		Webhooks: []config.ChannelWebhook{chBind("crm", nil)}}); err == nil || !strings.Contains(err.Error(), "params.topic: required") {
		t.Errorf("user-scope binding to a tenant webhook missing a param: err = %v, want refused", err)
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
		"an agent-scope channel":   entry("acme", "agent", `[{"name":"crm","params":{"topic":"orders"}}]`),
		"an unknown key":           entry("acme", "tenant", `[{"name":"crm","parms":{}}]`),
	} {
		if err := validate(raw); err == nil {
			t.Errorf("%s: restored", what)
		}
	}
}

// Removing a binding deletes its forwarding cursor, so binding the webhook
// again later starts at new messages instead of replaying what the channel
// received in between. A binding the update keeps keeps its cursor.
func TestRuntimeChannel_UnbindingDeletesTheForwardingCursor(t *testing.T) {
	srv, st := channelHooksFixture(t)
	putOutboundDef(t, st, "acme", "crm", crmWebhook)
	putOutboundDef(t, st, "acme", "audit", `{"url":"https://audit.example.com/in"}`)
	ctx := tenantCtx("acme")
	both := []config.ChannelWebhook{chBind("crm", map[string]any{"topic": "orders"}), chBind("audit", nil)}
	if _, err := srv.CreateChannel(ctx, connector.ChannelCreateRequest{Name: "orders", Scope: "tenant", Webhooks: both}); err != nil {
		t.Fatal(err)
	}
	cursor := store.EncodeChannelCursor(time.Unix(1_800_000_000, 0), "msg_"+strings.Repeat("a", 24))
	keyOf := func(w string) store.ChannelCursorKey {
		return store.ChannelCursorKey{TenantID: "acme", Channel: "orders", Scope: store.MemoryScopeTenant, Subscriber: webhookout.ChannelSubscriber("acme", "orders", w)}
	}
	for _, w := range []string{"crm", "audit"} {
		if err := st.ChannelAckAs(context.Background(), keyOf(w), cursor); err != nil {
			t.Fatal(err)
		}
	}
	keep := both[1:]
	if _, err := srv.UpdateChannel(ctx, "orders", connector.ChannelUpdateRequest{Webhooks: &keep}); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.ChannelCommittedCursorAs(context.Background(), keyOf("crm")); got != "" {
		t.Errorf("the unbound webhook's cursor survived: %q", got)
	}
	if got, _ := st.ChannelCommittedCursorAs(context.Background(), keyOf("audit")); got != cursor {
		t.Errorf("the kept webhook's cursor = %q, want %q", got, cursor)
	}
}

// Unbinding a user-scope channel's webhook clears every user's forwarding
// cursor and the binding's start (its anchor, scope_id ""), so binding it
// again starts afresh for every user.
func TestRuntimeChannel_UnbindingAUserChannelClearsEveryUsersCursor(t *testing.T) {
	srv, st := channelHooksFixture(t)
	putOutboundDef(t, st, "acme", "crm", crmWebhook)
	ctx := tenantCtx("acme")
	ws := []config.ChannelWebhook{chBind("crm", map[string]any{"topic": "inbox"})}
	if _, err := srv.CreateChannel(ctx, connector.ChannelCreateRequest{Name: "inbox", Scope: "user", Webhooks: ws}); err != nil {
		t.Fatal(err)
	}
	cursor := store.EncodeChannelCursor(time.Unix(1_800_000_000, 0), "msg_"+strings.Repeat("a", 24))
	sub := webhookout.ChannelSubscriber("acme", "inbox", "crm")
	keys := []store.ChannelCursorKey{}
	for _, user := range []string{"", "u1", "u2"} { // "" is the binding's anchor
		k := store.ChannelCursorKey{TenantID: "acme", Channel: "inbox", Scope: store.MemoryScopeUser, ScopeID: user, Subscriber: sub}
		if err := st.ChannelAckAs(context.Background(), k, cursor); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	none := []config.ChannelWebhook{}
	if _, err := srv.UpdateChannel(ctx, "inbox", connector.ChannelUpdateRequest{Webhooks: &none}); err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if got, _ := st.ChannelCommittedCursorAs(context.Background(), k); got != "" {
			t.Errorf("cursor for %q survived the unbind: %q", k.ScopeID, got)
		}
	}
}

// A runtime channel's binding reads back on the listing and on the write
// that made it, so an operator can see where a channel's messages go; and
// only to the channel's own tenant, as the channel itself.
func TestListChannels_ARuntimeChannelShowsItsWebhooksToItsTenantOnly(t *testing.T) {
	srv, st := channelHooksFixture(t)
	putOutboundDef(t, st, "acme", "crm", crmWebhook)
	good := []config.ChannelWebhook{chBind("crm", map[string]any{"topic": "orders"})}
	created, err := srv.CreateChannel(tenantCtx("acme"), connector.ChannelCreateRequest{Name: "orders", Scope: "tenant", Webhooks: good})
	if err != nil {
		t.Fatal(err)
	}
	if len(created.Webhooks) != 1 || created.Webhooks[0].Name != "crm" {
		t.Fatalf("create returned webhooks %+v", created.Webhooks)
	}

	resp, err := srv.ListChannels(tenantCtx("acme"))
	if err != nil {
		t.Fatal(err)
	}
	ch, ok := findChannel(t, resp, "orders")
	if !ok {
		t.Fatal("orders is not listed to its tenant")
	}
	raw, _ := json.Marshal(ch.Webhooks)
	if string(raw) != `[{"name":"crm","params":{"topic":"orders"}}]` {
		t.Fatalf("listed webhooks = %s", raw)
	}

	resp, err = srv.ListChannels(tenantCtx("globex"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := findChannel(t, resp, "orders"); ok {
		t.Fatal("another tenant is shown acme's channel")
	}
}

// An operator yaml channel's binding shows which webhooks it delivers to;
// the values the operator bound are the operator's, as a yaml hook's
// endpoint is, so a tenant operator sees the names only.
func TestListChannels_ATenantSeesAYamlChannelsWebhookNamesNotParams(t *testing.T) {
	srv, _ := channelHooksFixture(t)
	cfg := *srv.cfg()
	cfg.Channels = map[string]config.Channel{
		"notify": {Scope: "global", Semantic: "queue",
			Webhooks: []config.ChannelWebhook{chBind("crm", map[string]any{"topic": "param-secret"})}},
	}
	srv.cfgHolder = config.NewHolder(&cfg)

	resp, err := srv.ListChannels(tenantCtx("acme"))
	if err != nil {
		t.Fatal(err)
	}
	ch, _ := findChannel(t, resp, "notify")
	if raw, _ := json.Marshal(ch.Webhooks); string(raw) != `[{"name":"crm"}]` {
		t.Fatalf("a tenant sees the webhooks as %s", raw)
	}

	resp, err = srv.ListChannels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ch, _ = findChannel(t, resp, "notify")
	if raw, _ := json.Marshal(ch.Webhooks); !strings.Contains(string(raw), "param-secret") {
		t.Fatalf("the operator sees the webhooks as %s", raw)
	}
}
