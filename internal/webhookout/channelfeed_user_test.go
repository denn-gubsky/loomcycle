package webhookout

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HX P4b: a user-scope channel delivers each user's stream to that user's
// own webhook of the bound name, else the tenant's.

const (
	tenantCRM = `{"url":"https://tenant.example.com/hooks/{topic}","auth":{"credential":"$cred:tok"},"params":{"topic":{"in":"path"}}}`
	u1CRM     = `{"url":"https://u1.example.com/hooks/{topic}","auth":{"credential":"$cred:tok"},"params":{"topic":{"in":"path"}}}`
	inboxBind = `[{"name":"crm","params":{"topic":"inbox"}}]`
)

// defineUserWebhook stores an active user-level outbound webhook.
func defineUserWebhook(t *testing.T, st store.Store, tenant, user, name, def string) string {
	t.Helper()
	ctx := context.Background()
	key := store.OutboundWebhookKey{TenantID: tenant, Scope: store.OutboundWebhookScopeUser, ScopeID: user, Name: name}
	row, err := st.OutboundWebhookDefCreate(ctx, store.OutboundWebhookDefRow{DefID: "owd_" + tenant + "_" + user + "_" + name, TenantID: tenant,
		Scope: key.Scope, ScopeID: user, Name: name, Definition: json.RawMessage(def), ContentSHA256: "sha", CreatedBy: "ops"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.OutboundWebhookDefSetActive(ctx, key, row.DefID, "ops"); err != nil {
		t.Fatal(err)
	}
	return row.DefID
}

func publishUser(t *testing.T, st store.Store, tenant, channel, user, payload string) string {
	t.Helper()
	id, _, err := st.ChannelPublish(context.Background(), store.ChannelMessage{Channel: channel, TenantID: tenant,
		Scope: store.MemoryScopeUser, ScopeID: user, Payload: json.RawMessage(payload)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// byUser groups a tenant's deliveries by the user they were queued for.
func byUser(t *testing.T, st store.Store, tenant string) map[string][]store.OutboundDelivery {
	t.Helper()
	out := map[string][]store.OutboundDelivery{}
	for _, d := range deliveries(t, st, tenant) {
		out[d.UserID] = append(out[d.UserID], d)
	}
	return out
}

// Two users' messages on one channel each go to their own webhook when they
// have one and to the tenant's otherwise: the queued row names that version
// and that user, and the request goes to that definition's URL with the
// credential of that definition's level.
func TestChannelFeed_EachUsersStreamGoesToTheirOwnWebhookElseTheTenants(t *testing.T) {
	st := newFeedStore(t)
	tenantDef := defineWebhook(t, st, "acme", "crm", tenantCRM)
	u1Def := defineUserWebhook(t, st, "acme", "u1", "crm", u1CRM)
	bindChannel(t, st, "acme", "inbox", "user", inboxBind)
	f := newFeedFixture(t, st, nil)
	ctx := context.Background()
	f.feed.Pass(ctx)
	publishUser(t, st, "acme", "inbox", "u1", `{"for":"u1"}`)
	publishUser(t, st, "acme", "inbox", "u2", `{"for":"u2"}`)
	f.feed.Pass(ctx)

	got := byUser(t, st, "acme")
	if len(got["u1"]) != 1 || got["u1"][0].DefID != u1Def || !strings.Contains(string(got["u1"][0].Body), `"for":"u1"`) {
		t.Fatalf("u1 deliveries = %+v, want one through u1's own webhook %s", got["u1"], u1Def)
	}
	if len(got["u2"]) != 1 || got["u2"][0].DefID != tenantDef || !strings.Contains(string(got["u2"][0].Body), `"for":"u2"`) {
		t.Fatalf("u2 deliveries = %+v, want one through the tenant's webhook %s", got["u2"], tenantDef)
	}
	if len(got) != 2 {
		t.Fatalf("deliveries for %d users, want 2: %+v", len(got), got)
	}

	// End to end: the URL and the credential each attempt actually used.
	creds := &fakeCreds{rows: map[string]credential.Resolved{
		"tenant//tok": cred("TENANT-SECRET", "https://tenant.example.com/hooks"),
		"user/u1/tok": cred("U1-SECRET", "https://u1.example.com/hooks"),
		"user/u2/tok": cred("U2-SECRET", "https://tenant.example.com/hooks"),
	}}
	sent := map[string]string{}
	snd := NewWithTransport(creds, nil, roundTrip(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		sent[r.URL.String()] = r.Header.Get("Authorization") + " " + string(b)
		return reply(200, "ok"), nil
	}))
	box := NewOutbox(OutboxConfig{Store: st, Sender: snd})
	now := time.Now()
	rows, err := st.OutboundDeliveryClaim(ctx, now, now.Add(time.Minute), 10, store.OutboundDeliveryShare{})
	if err != nil || len(rows) != 2 {
		t.Fatalf("claim: %v, %d rows", err, len(rows))
	}
	for _, d := range rows {
		box.Process(ctx, d)
	}
	if v := sent["https://u1.example.com/hooks/inbox"]; !strings.HasPrefix(v, "Bearer U1-SECRET ") || !strings.Contains(v, `"for":"u1"`) {
		t.Errorf("u1's request = %q, want u1's credential and u1's message", v)
	}
	// The tenant's definition takes the tenant's credential, never u2's.
	if v := sent["https://tenant.example.com/hooks/inbox"]; !strings.HasPrefix(v, "Bearer TENANT-SECRET ") || !strings.Contains(v, `"for":"u2"`) {
		t.Errorf("u2's request = %q, want the tenant's credential and u2's message", v)
	}
	if len(sent) != 2 {
		t.Errorf("sent %v, want two requests", sent)
	}
}

// A user whose name resolves nowhere (no webhook of their own, none at tenant
// level) gets an audit line per message and does not hold up another user.
func TestChannelFeed_UserWithNoWebhookIsRecordedAndDoesNotBlockOthers(t *testing.T) {
	st := newFeedStore(t)
	defineUserWebhook(t, st, "acme", "u1", "crm", u1CRM)
	bindChannel(t, st, "acme", "inbox", "user", inboxBind)
	f := newFeedFixture(t, st, nil)
	ctx := context.Background()
	f.feed.Pass(ctx)
	publishUser(t, st, "acme", "inbox", "u2", `{"n":1}`)
	publishUser(t, st, "acme", "inbox", "u1", `{"n":2}`)
	f.feed.Pass(ctx)
	got := byUser(t, st, "acme")
	if len(got["u1"]) != 1 || len(got["u2"]) != 0 {
		t.Fatalf("deliveries = %+v, want u1's only", got)
	}
	if len(f.lines) != 1 || f.lines[0].UserID != "u2" || f.lines[0].Mode != "channel" || !strings.Contains(f.lines[0].Refused, "neither for this user nor at tenant level") {
		t.Fatalf("audit = %+v, want one refusal for u2", f.lines)
	}
	f.feed.Pass(ctx)
	if len(f.lines) != 1 {
		t.Fatalf("u2's message was recorded again: %+v", f.lines)
	}
}

// A user whose stream first appears after the binding gets every message of
// it: the stream starts at the binding's start, not at the moment it was
// found. What a user had before the binding is not replayed.
func TestChannelFeed_UserStreamThatAppearsAfterTheBindingDeliversAllItsMessages(t *testing.T) {
	st := newFeedStore(t)
	defineWebhook(t, st, "acme", "crm", tenantCRM)
	bindChannel(t, st, "acme", "inbox", "user", inboxBind)
	publishUser(t, st, "acme", "inbox", "old", `{"before":true}`)
	f := newFeedFixture(t, st, nil)
	ctx := context.Background()
	f.feed.Pass(ctx)
	for i := 0; i < 3; i++ {
		publishUser(t, st, "acme", "inbox", "late", `{"n":`+string(rune('1'+i))+`}`)
	}
	publishUser(t, st, "acme", "inbox", "old", `{"after":true}`)
	f.feed.Pass(ctx)
	got := byUser(t, st, "acme")
	if len(got["late"]) != 3 {
		t.Fatalf("late's deliveries = %d, want all 3", len(got["late"]))
	}
	if len(got["old"]) != 1 || !strings.Contains(string(got["old"][0].Body), "after") {
		t.Fatalf("old's deliveries = %+v, want only the message after the binding", got["old"])
	}
}

// A restart (a new feed over the same store) neither replays what was queued
// nor loses what arrived while no feed ran, even for a user it never saw.
func TestChannelFeed_UserStreamsSurviveARestartWithoutReplayOrLoss(t *testing.T) {
	st := newFeedStore(t)
	defineWebhook(t, st, "acme", "crm", tenantCRM)
	bindChannel(t, st, "acme", "inbox", "user", inboxBind)
	ctx := context.Background()
	a := newFeedFixture(t, st, nil)
	a.feed.Pass(ctx)
	publishUser(t, st, "acme", "inbox", "u1", `{"n":1}`)
	a.feed.Pass(ctx)

	// Down: messages for a known user and a new one.
	publishUser(t, st, "acme", "inbox", "u1", `{"n":2}`)
	publishUser(t, st, "acme", "inbox", "u2", `{"n":3}`)
	b := newFeedFixture(t, st, nil)
	b.feed.Pass(ctx)
	got := byUser(t, st, "acme")
	if len(got["u1"]) != 2 || len(got["u2"]) != 1 {
		t.Fatalf("after the restart: %+v, want u1 2 and u2 1", got)
	}
	if b.feed.Stats().Queued != 2 {
		t.Fatalf("the restarted feed queued %d, want 2 (nothing replayed)", b.feed.Stats().Queued)
	}
}

// One busy user does not starve the others: each stream gets at most one
// batch per pass, the users listed are bounded per pass, and the rest are
// taken in turn on the next.
func TestChannelFeed_BusyUserDoesNotStarveTheOthers(t *testing.T) {
	st := newFeedStore(t)
	defineWebhook(t, st, "acme", "crm", tenantCRM)
	bindChannel(t, st, "acme", "inbox", "user", inboxBind)
	f := newFeedFixture(t, st, func(c *ChannelFeedConfig) { c.Batch, c.StreamsPerPass = 2, 2 })
	ctx := context.Background()
	f.feed.Pass(ctx)
	for i := 0; i < 10; i++ {
		publishUser(t, st, "acme", "inbox", "u0", `{"busy":true}`)
	}
	for _, u := range []string{"u1", "u2", "u3"} {
		publishUser(t, st, "acme", "inbox", u, `{"quiet":true}`)
	}
	f.feed.Pass(ctx)
	f.feed.Pass(ctx)
	got := byUser(t, st, "acme")
	for _, u := range []string{"u1", "u2", "u3"} {
		if len(got[u]) != 1 {
			t.Errorf("after two passes %s has %d deliveries, want 1", u, len(got[u]))
		}
	}
	if n := len(got["u0"]); n != 4 {
		t.Errorf("after two passes the busy user has %d deliveries, want 4 (one batch of 2 per pass)", n)
	}
	for i := 0; i < 10 && f.feed.Pass(ctx); i++ {
	}
	if n := len(byUser(t, st, "acme")["u0"]); n != 10 {
		t.Fatalf("the busy user ends with %d deliveries, want 10", n)
	}
}

// A user's message is never delivered through another user's webhook or
// another tenant's: beta's u1 has no webhook, so its message is refused
// rather than sent through acme's u1 or acme's tenant webhook.
func TestChannelFeed_UserStreamsStayInTheirTenant(t *testing.T) {
	st := newFeedStore(t)
	defineWebhook(t, st, "acme", "crm", tenantCRM)
	defineUserWebhook(t, st, "acme", "u1", "crm", u1CRM)
	defineWebhook(t, st, store.ChannelOperatorTenant, "crm", tenantCRM)
	bindChannel(t, st, "acme", "inbox", "user", inboxBind)
	bindChannel(t, st, "beta", "inbox", "user", inboxBind)
	f := newFeedFixture(t, st, nil)
	ctx := context.Background()
	f.feed.Pass(ctx)
	publishUser(t, st, "beta", "inbox", "u1", `{"secret":"beta"}`)
	f.feed.Pass(ctx)
	for _, tenant := range []string{store.ChannelOperatorTenant, "acme", "beta"} {
		if d := deliveries(t, st, tenant); len(d) != 0 {
			t.Fatalf("beta's message was queued in tenant %q: %+v", tenant, d)
		}
	}
	if len(f.lines) != 1 || f.lines[0].TenantID != "beta" || f.lines[0].UserID != "u1" {
		t.Fatalf("audit = %+v, want beta/u1's refusal", f.lines)
	}
}

// wrongUserStore answers a user's resolve with another user's definition, as
// a store bug would; the feed's floor refuses it.
type wrongUserStore struct {
	FeedStore
	row store.OutboundWebhookDefRow
}

func (w wrongUserStore) OutboundWebhookDefResolve(context.Context, string, string, string) (store.OutboundWebhookDefRow, error) {
	return w.row, nil
}

func TestChannelFeed_RefusesADefinitionResolvedForAnotherUser(t *testing.T) {
	st := newFeedStore(t)
	defineUserWebhook(t, st, "acme", "u1", "crm", u1CRM)
	u1Row, err := st.OutboundWebhookDefResolve(context.Background(), "acme", "u1", "crm")
	if err != nil {
		t.Fatal(err)
	}
	bindChannel(t, st, "acme", "inbox", "user", inboxBind)
	f := newFeedFixture(t, st, func(c *ChannelFeedConfig) { c.Store = wrongUserStore{FeedStore: st, row: u1Row} })
	ctx := context.Background()
	f.feed.Pass(ctx)
	publishUser(t, st, "acme", "inbox", "u2", `{"for":"u2"}`)
	f.feed.Pass(ctx)
	if d := deliveries(t, st, "acme"); len(d) != 0 {
		t.Fatalf("u2's message was queued through u1's webhook: %+v", d)
	}
	if len(f.lines) != 1 || !strings.Contains(f.lines[0].Refused, "did not resolve in this stream's tenant and user") {
		t.Fatalf("audit = %+v", f.lines)
	}
}

// An operator's user-scope channel delivers each tenant's users, each to its
// own level in its own tenant; the runtime's _system user is no user and
// resolves at tenant level.
func TestChannelFeed_StaticUserChannelDeliversEachTenantsUsers(t *testing.T) {
	st := newFeedStore(t)
	defineUserWebhook(t, st, "acme", "u1", "crm", u1CRM)
	betaDef := defineWebhook(t, st, "beta", "crm", tenantCRM)
	static := map[string]config.Channel{"inbox": {Scope: "user", Webhooks: []config.ChannelWebhook{{Name: "crm", Params: map[string]any{"topic": "inbox"}}}}}
	f := newFeedFixture(t, st, func(c *ChannelFeedConfig) { c.Static = func() map[string]config.Channel { return static } })
	ctx := context.Background()
	f.feed.Pass(ctx)
	publishUser(t, st, "acme", "inbox", "u1", `{"t":"acme"}`)
	publishUser(t, st, "beta", "inbox", "_system", `{"t":"beta"}`)
	f.feed.Pass(ctx)
	if got := byUser(t, st, "acme"); len(got["u1"]) != 1 {
		t.Fatalf("acme deliveries = %+v", got)
	}
	got := deliveries(t, st, "beta")
	if len(got) != 1 || got[0].UserID != "" || got[0].DefID != betaDef {
		t.Fatalf("beta deliveries = %+v, want one at tenant level with no user", got)
	}
}
