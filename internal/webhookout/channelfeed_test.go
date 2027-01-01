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
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// The channel feed against a real store: what a named subscriber reads (held
// and hook-held messages included) is the store's, not a fake's.

const feedCRM = `{"url":"https://crm.example.com/hooks/{topic}","params":{"topic":{"in":"path"}},"send":{"max_attempts":3,"max_age_seconds":600}}`

type feedFixture struct {
	t     *testing.T
	st    teststore.Store
	feed  *ChannelFeed
	lines []Line
	kicks int
}

func newFeedStore(t *testing.T) teststore.Store {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func newFeedFixture(t *testing.T, st teststore.Store, edit func(*ChannelFeedConfig)) *feedFixture {
	t.Helper()
	f := &feedFixture{t: t, st: st}
	s, _ := sender(nil, nil)
	cfg := ChannelFeedConfig{
		Store: st, Sender: s, Rescan: time.Nanosecond,
		Audit: func(l Line) { f.lines = append(f.lines, l) },
		Kick:  func() { f.kicks++ },
	}
	if edit != nil {
		edit(&cfg)
	}
	f.feed = NewChannelFeed(cfg)
	return f
}

// defineWebhook stores an active tenant-level outbound webhook.
func defineWebhook(t *testing.T, st store.Store, tenant, name, def string) string {
	t.Helper()
	ctx := context.Background()
	key := store.OutboundWebhookKey{TenantID: tenant, Scope: store.OutboundWebhookScopeTenant, Name: name}
	row, err := st.OutboundWebhookDefCreate(ctx, store.OutboundWebhookDefRow{DefID: "owd_" + tenant + "_" + name, TenantID: tenant,
		Scope: key.Scope, Name: name, Definition: json.RawMessage(def), ContentSHA256: "sha", CreatedBy: "ops"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.OutboundWebhookDefSetActive(ctx, key, row.DefID, "ops"); err != nil {
		t.Fatal(err)
	}
	return row.DefID
}

// bindChannel stores a runtime channel in tenant with the given webhooks.
func bindChannel(t *testing.T, st store.Store, tenant, name, scope, webhooks string) {
	t.Helper()
	if err := st.ChannelsCreate(context.Background(), store.ChannelRow{Name: name, TenantID: tenant, Scope: scope, Semantic: "queue", Webhooks: json.RawMessage(webhooks)}); err != nil {
		t.Fatal(err)
	}
}

func publish(t *testing.T, st store.Store, tenant, channel, payload string, visibleAt time.Time) store.ChannelMessageKey {
	t.Helper()
	m := store.ChannelMessage{Channel: channel, TenantID: tenant, Scope: store.MemoryScopeTenant, Payload: json.RawMessage(payload), VisibleAt: visibleAt}
	id, _, err := st.ChannelPublish(context.Background(), m, 0)
	if err != nil {
		t.Fatal(err)
	}
	return store.ChannelMessageKey{TenantID: tenant, Channel: channel, Scope: store.MemoryScopeTenant, ID: id}
}

func deliveries(t *testing.T, st store.Store, tenant string) []store.OutboundDelivery {
	t.Helper()
	out, err := st.OutboundDeliveryList(context.Background(), tenant, store.OutboundDeliveryFilter{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A published message is queued once per bound webhook: mode channel, the
// binding's params, the resolved version, the definition's send bounds, and
// the envelope as the body. A second pass queues nothing more.
func TestChannelFeed_QueuesEachMessageOncePerBoundWebhook(t *testing.T) {
	st := newFeedStore(t)
	crmID := defineWebhook(t, st, "acme", "crm", feedCRM)
	defineWebhook(t, st, "acme", "audit-sink", `{"url":"https://audit.example.com/in"}`)
	bindChannel(t, st, "acme", "orders", "tenant", `[{"name":"crm","params":{"topic":"orders"}},{"name":"audit-sink"}]`)
	f := newFeedFixture(t, st, nil)
	ctx := context.Background()
	f.feed.Pass(ctx) // the bindings are first seen: they start here

	key := publish(t, st, "acme", "orders", `{"order":42}`, time.Time{})
	f.feed.Pass(ctx)
	got := deliveries(t, st, "acme")
	if len(got) != 2 {
		t.Fatalf("deliveries = %d, want 2 (one per webhook)", len(got))
	}
	var crm store.OutboundDelivery
	for _, d := range got {
		if d.Name == "crm" {
			crm = d
		}
	}
	if crm.Mode != store.OutboundDeliveryModeChannel || crm.DefID != crmID || crm.UserID != "" || crm.RunID != "" ||
		string(crm.Params) != `{"topic":"orders"}` || crm.MaxAttempts != 3 || crm.ExpiresAt.Sub(crm.CreatedAt) != 600*time.Second {
		t.Fatalf("crm delivery = %+v", crm)
	}
	if crm.DeliveryID != ChannelDeliveryID("acme", "orders", store.MemoryScopeTenant, "", key.ID, "crm") {
		t.Fatalf("delivery id %q is not the message's", crm.DeliveryID)
	}
	var env map[string]any
	if err := json.Unmarshal(crm.Body, &env); err != nil {
		t.Fatal(err)
	}
	if env["channel"] != "orders" || env["message_id"] != key.ID || env["payload"].(map[string]any)["order"] != float64(42) {
		t.Fatalf("envelope = %s", crm.Body)
	}
	if _, err := time.Parse(time.RFC3339Nano, env["published_at"].(string)); err != nil || !strings.HasSuffix(env["published_at"].(string), "Z") {
		t.Fatalf("published_at = %v (%v), want RFC 3339 UTC", env["published_at"], err)
	}
	if f.kicks == 0 {
		t.Error("the outbox was not woken")
	}
	f.feed.Pass(ctx)
	if n := len(deliveries(t, st, "acme")); n != 2 || f.feed.Stats().Queued != 2 {
		t.Fatalf("after a second pass: %d deliveries, stats %+v; want 2 and nothing more queued", n, f.feed.Stats())
	}
}

// Two feeds over one store (two replicas) queue a message once: the delivery
// id is the message's, and enqueue is idempotent on it, even when the second
// reads the message again because it never saw the first's cursor.
func TestChannelFeed_TwoFeedsQueueAMessageOnce(t *testing.T) {
	st := newFeedStore(t)
	defineWebhook(t, st, "acme", "crm", feedCRM)
	bindChannel(t, st, "acme", "orders", "tenant", `[{"name":"crm","params":{"topic":"orders"}}]`)
	a, b := newFeedFixture(t, st, nil), newFeedFixture(t, st, nil)
	ctx := context.Background()
	a.feed.Pass(ctx)
	b.feed.Pass(ctx)
	publish(t, st, "acme", "orders", `{"n":1}`, time.Time{})
	a.feed.Pass(ctx)
	// b raced a: it read before a's cursor landed.
	if _, err := st.ChannelDeleteSubscriber(ctx, ChannelSubscriber("acme", "orders", "crm")); err != nil {
		t.Fatal(err)
	}
	b.feed.Pass(ctx)
	if n := len(deliveries(t, st, "acme")); n != 1 {
		t.Fatalf("deliveries = %d, want 1", n)
	}
	if a.feed.Stats().Queued+b.feed.Stats().Queued != 1 {
		t.Fatalf("queued a=%+v b=%+v, want one insert between them", a.feed.Stats(), b.feed.Stats())
	}
}

// A message held on a hold: channel is not queued until it is released; one
// awaiting its channel's hooks is not queued until a hook releases it, and
// never when a hook drops it.
func TestChannelFeed_HeldAndHookedMessagesWaitForTheirRelease(t *testing.T) {
	st := newFeedStore(t)
	defineWebhook(t, st, "acme", "crm", feedCRM)
	bindChannel(t, st, "acme", "orders", "tenant", `[{"name":"crm","params":{"topic":"orders"}}]`)
	f := newFeedFixture(t, st, nil)
	ctx := context.Background()
	f.feed.Pass(ctx)

	publish(t, st, "acme", "orders", `{"held":true}`, store.ChannelHeldVisibleAt())
	dropped := publish(t, st, "acme", "orders", `{"hook":"drop"}`, store.ChannelHookHeldVisibleAt())
	f.feed.Pass(ctx)
	if n := len(deliveries(t, st, "acme")); n != 0 {
		t.Fatalf("%d deliveries before any release, want 0", n)
	}

	now := time.Now()
	work, err := st.ChannelHookClaim(ctx, "hooks", now, now.Add(time.Hour), 10, store.ChannelHookShare{})
	if err != nil || len(work) != 1 {
		t.Fatalf("claim: %v, %d", err, len(work))
	}
	if ok, err := st.ChannelDropHookHeld(ctx, dropped, work[0].Lease); err != nil || !ok {
		t.Fatalf("drop: %v %v", ok, err)
	}
	f.feed.Pass(ctx)
	if n := len(deliveries(t, st, "acme")); n != 0 {
		t.Fatalf("%d deliveries after a drop, want 0", n)
	}

	if ids, _, err := st.ChannelRelease(ctx, "acme", "orders", store.MemoryScopeTenant, "", 1); err != nil || len(ids) != 1 {
		t.Fatalf("release: %v %v", ids, err)
	}
	released := publish(t, st, "acme", "orders", `{"hook":"release"}`, store.ChannelHookHeldVisibleAt())
	work, err = st.ChannelHookClaim(ctx, "hooks", time.Now(), time.Now().Add(time.Hour), 10, store.ChannelHookShare{})
	if err != nil || len(work) != 1 {
		t.Fatalf("claim: %v, %d", err, len(work))
	}
	if ok, err := st.ChannelReleaseHookHeld(ctx, released, work[0].Lease, nil, time.Time{}); err != nil || !ok {
		t.Fatalf("hook release: %v %v", ok, err)
	}
	f.feed.Pass(ctx)
	got := deliveries(t, st, "acme")
	if len(got) != 2 {
		t.Fatalf("%d deliveries after the releases, want 2", len(got))
	}
	for _, d := range got {
		if strings.Contains(string(d.Body), `"drop"`) {
			t.Fatalf("the dropped message was delivered: %s", d.Body)
		}
	}
}

// A new binding delivers new messages only: what the channel held when the
// binding was first seen is not replayed.
func TestChannelFeed_NewBindingDoesNotReplayTheBacklog(t *testing.T) {
	st := newFeedStore(t)
	defineWebhook(t, st, "acme", "crm", feedCRM)
	bindChannel(t, st, "acme", "orders", "tenant", `[{"name":"crm","params":{"topic":"orders"}}]`)
	publish(t, st, "acme", "orders", `{"old":1}`, time.Time{})
	publish(t, st, "acme", "orders", `{"old":2}`, time.Time{})
	f := newFeedFixture(t, st, nil)
	ctx := context.Background()
	f.feed.Pass(ctx)
	if n := len(deliveries(t, st, "acme")); n != 0 {
		t.Fatalf("the backlog was replayed: %d deliveries", n)
	}
	publish(t, st, "acme", "orders", `{"new":3}`, time.Time{})
	f.feed.Pass(ctx)
	got := deliveries(t, st, "acme")
	if len(got) != 1 || !strings.Contains(string(got[0].Body), `"new":3`) {
		t.Fatalf("deliveries = %+v, want only the new message", got)
	}
	// A restart (a fresh feed) resumes from the persisted cursor: no replay.
	g := newFeedFixture(t, st, nil)
	g.feed.Pass(ctx)
	if n := len(deliveries(t, st, "acme")); n != 1 {
		t.Fatalf("a restarted feed queued again: %d deliveries", n)
	}
}

// A full queue leaves the cursor where it was: the message waits in the
// channel and is queued on a later pass.
func TestChannelFeed_QueueFullLeavesTheMessageForALaterPass(t *testing.T) {
	st := newFeedStore(t)
	defineWebhook(t, st, "acme", "crm", feedCRM)
	bindChannel(t, st, "acme", "orders", "tenant", `[{"name":"crm","params":{"topic":"orders"}}]`)
	maxPending := 1
	f := newFeedFixture(t, st, func(c *ChannelFeedConfig) { c.MaxPending = func() int { return maxPending } })
	ctx := context.Background()
	f.feed.Pass(ctx)
	publish(t, st, "acme", "orders", `{"n":1}`, time.Time{})
	publish(t, st, "acme", "orders", `{"n":2}`, time.Time{})
	f.feed.Pass(ctx)
	if n := len(deliveries(t, st, "acme")); n != 1 || f.feed.Stats().Deferred == 0 {
		t.Fatalf("deliveries = %d, stats %+v; want 1 queued and the second deferred", n, f.feed.Stats())
	}
	f.feed.Pass(ctx)
	if n := len(deliveries(t, st, "acme")); n != 1 {
		t.Fatalf("deliveries = %d while the queue is still full, want 1", n)
	}
	maxPending = 10
	f.feed.Pass(ctx)
	got := deliveries(t, st, "acme")
	if len(got) != 2 {
		t.Fatalf("deliveries = %d once the queue had room, want 2", len(got))
	}
}

// A webhook that does not resolve is recorded once per message as a refused
// channel delivery, and does not hold up the stream or the other binding.
func TestChannelFeed_UnresolvableWebhookIsRecordedAndDoesNotBlock(t *testing.T) {
	st := newFeedStore(t)
	defineWebhook(t, st, "acme", "crm", feedCRM)
	bindChannel(t, st, "acme", "orders", "tenant", `[{"name":"ghost"},{"name":"crm","params":{"topic":"orders"}}]`)
	f := newFeedFixture(t, st, nil)
	ctx := context.Background()
	f.feed.Pass(ctx)
	publish(t, st, "acme", "orders", `{"n":1}`, time.Time{})
	publish(t, st, "acme", "orders", `{"n":2}`, time.Time{})
	f.feed.Pass(ctx)
	if n := len(deliveries(t, st, "acme")); n != 2 {
		t.Fatalf("crm deliveries = %d, want 2", n)
	}
	if len(f.lines) != 2 || f.feed.Stats().Refused != 2 {
		t.Fatalf("audit lines %+v, stats %+v; want 2 refusals", f.lines, f.feed.Stats())
	}
	for _, l := range f.lines {
		if l.Webhook != "ghost" || l.Mode != "channel" || l.TenantID != "acme" || !strings.Contains(l.Refused, "not defined") || l.DeliveryID == "" {
			t.Fatalf("audit line = %+v", l)
		}
	}
	publish(t, st, "acme", "orders", `{"n":3}`, time.Time{})
	f.feed.Pass(ctx)
	if n := len(deliveries(t, st, "acme")); n != 3 || len(f.lines) != 3 {
		t.Fatalf("after a third message: %d deliveries, %d lines; want 3 and 3 (the first two not recorded again)", n, len(f.lines))
	}
}

// A message on one tenant's stream resolves the webhook in that tenant only:
// tenant beta's channel of the same name never queues to acme's webhook or
// the operator's, and acme's messages never reach beta's stream.
func TestChannelFeed_ResolvesTheWebhookInTheStreamsTenantOnly(t *testing.T) {
	st := newFeedStore(t)
	defineWebhook(t, st, "acme", "crm", feedCRM)
	defineWebhook(t, st, store.ChannelOperatorTenant, "crm", feedCRM)
	const binding = `[{"name":"crm","params":{"topic":"orders"}}]`
	bindChannel(t, st, "acme", "orders", "tenant", binding)
	bindChannel(t, st, "beta", "orders", "tenant", binding)
	f := newFeedFixture(t, st, nil)
	ctx := context.Background()
	f.feed.Pass(ctx)
	publish(t, st, "beta", "orders", `{"secret":"beta"}`, time.Time{})
	publish(t, st, "acme", "orders", `{"mine":"acme"}`, time.Time{})
	f.feed.Pass(ctx)
	for _, tenant := range []string{store.ChannelOperatorTenant, "acme", "beta"} {
		for _, d := range deliveries(t, st, tenant) {
			if strings.Contains(string(d.Body), "beta") {
				t.Fatalf("beta's message was queued in tenant %q: %+v", tenant, d)
			}
		}
	}
	if got := deliveries(t, st, "acme"); len(got) != 1 || !strings.Contains(string(got[0].Body), "acme") {
		t.Fatalf("acme deliveries = %+v, want its own message only", got)
	}
	if len(f.lines) != 1 || f.lines[0].TenantID != "beta" {
		t.Fatalf("audit = %+v, want beta's refusal", f.lines)
	}
}

// A channel in the operator's config delivers every tenant's stream, each to
// the webhook of that tenant, including a tenant whose first message came
// after the binding was seen.
func TestChannelFeed_StaticTenantChannelDeliversEachTenantsStream(t *testing.T) {
	st := newFeedStore(t)
	defineWebhook(t, st, "acme", "crm", feedCRM)
	defineWebhook(t, st, "beta", "crm", feedCRM)
	static := map[string]config.Channel{"events": {Scope: "tenant", Webhooks: []config.ChannelWebhook{{Name: "crm", Params: map[string]any{"topic": "events"}}}}}
	f := newFeedFixture(t, st, func(c *ChannelFeedConfig) {
		c.Static = func() map[string]config.Channel { return static }
	})
	ctx := context.Background()
	f.feed.Pass(ctx)
	publish(t, st, "acme", "events", `{"t":"acme"}`, time.Time{})
	publish(t, st, "beta", "events", `{"t":"beta"}`, time.Time{})
	f.feed.Pass(ctx)
	for _, tenant := range []string{"acme", "beta"} {
		got := deliveries(t, st, tenant)
		if len(got) != 1 || !strings.Contains(string(got[0].Body), `"t":"`+tenant+`"`) {
			t.Fatalf("%s deliveries = %+v", tenant, got)
		}
	}
}

// End to end: a published message goes through the feed and the outbox to the
// endpoint, which receives the envelope with the delivery id the receiver
// de-duplicates on.
func TestChannelFeed_EndToEndThroughTheOutbox(t *testing.T) {
	st := newFeedStore(t)
	defineWebhook(t, st, "acme", "crm", feedCRM)
	bindChannel(t, st, "acme", "orders", "tenant", `[{"name":"crm","params":{"topic":"orders"}}]`)
	f := newFeedFixture(t, st, nil)
	ctx := context.Background()
	f.feed.Pass(ctx)
	key := publish(t, st, "acme", "orders", `{"order":7}`, time.Time{})
	f.feed.Pass(ctx)

	var got *http.Request
	var body string
	snd := NewWithTransport(nil, nil, roundTrip(func(r *http.Request) (*http.Response, error) {
		got = r
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		return reply(200, "ok"), nil
	}))
	box := NewOutbox(OutboxConfig{Store: st, Sender: snd})
	now := time.Now()
	rows, err := st.OutboundDeliveryClaim(ctx, now, now.Add(time.Minute), 10, store.OutboundDeliveryShare{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("claim: %v, %d rows", err, len(rows))
	}
	box.Process(ctx, rows[0])
	if got == nil {
		t.Fatal("nothing was sent")
	}
	if got.URL.String() != "https://crm.example.com/hooks/orders" || got.Header.Get(HeaderDelivery) != rows[0].DeliveryID {
		t.Fatalf("sent %s with delivery %q, want the crm url and %q", got.URL, got.Header.Get(HeaderDelivery), rows[0].DeliveryID)
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(body), &env); err != nil || env["message_id"] != key.ID || env["channel"] != "orders" {
		t.Fatalf("body = %s (%v)", body, err)
	}
	if d, _ := st.OutboundDeliveryGet(ctx, "acme", rows[0].DeliveryID); d.State != store.OutboundDeliveryDelivered {
		t.Fatalf("delivery state = %q, want delivered", d.State)
	}
}
