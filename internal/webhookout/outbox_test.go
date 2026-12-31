package webhookout

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// memOutbox is the slice of the store an Outbox uses, in memory.
type memOutbox struct {
	mu      sync.Mutex
	defs    map[string]store.OutboundWebhookDefRow
	rows    map[string]store.OutboundDelivery
	settled []store.OutboundDeliverySettlement
	tokens  []string
	leases  int
}

func newMemOutbox() *memOutbox {
	return &memOutbox{defs: map[string]store.OutboundWebhookDefRow{}, rows: map[string]store.OutboundDelivery{}}
}

func (m *memOutbox) OutboundDeliveryClaim(_ context.Context, now, leaseUntil time.Time, limit int, _ store.OutboundDeliveryShare) ([]store.OutboundDelivery, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.OutboundDelivery
	for id, d := range m.rows {
		if len(out) == limit {
			break
		}
		if d.State != store.OutboundDeliveryQueued || d.NextAttemptAt.After(now) || d.LeaseUntil.After(now) {
			continue
		}
		m.leases++
		d.LeaseToken, d.LeaseUntil = "lease-"+id+"-"+strings.Repeat("x", m.leases), leaseUntil
		m.rows[id] = d
		out = append(out, d)
	}
	return out, nil
}

func (m *memOutbox) OutboundDeliverySettle(_ context.Context, id, token string, s store.OutboundDeliverySettlement) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.rows[id]
	if !ok || d.State != store.OutboundDeliveryQueued || d.LeaseToken != token {
		return false, nil
	}
	d.State, d.Attempts, d.NextAttemptAt, d.LastStatus, d.LastError, d.FinishedAt = s.State, s.Attempts, s.NextAttemptAt, s.LastStatus, s.LastError, s.FinishedAt
	d.LeaseToken, d.LeaseUntil = "", time.Time{}
	m.rows[id] = d
	m.settled = append(m.settled, s)
	m.tokens = append(m.tokens, token)
	return true, nil
}

func (m *memOutbox) OutboundDeliveryPurgeFinished(context.Context, time.Time, int) (int, error) {
	return 0, nil
}

func (m *memOutbox) OutboundWebhookDefGet(_ context.Context, tenantID, defID string) (store.OutboundWebhookDefRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.defs[defID]
	if !ok || r.TenantID != tenantID {
		return store.OutboundWebhookDefRow{}, &store.ErrNotFound{Kind: "outbound_webhook_def", ID: defID}
	}
	return r, nil
}

func (m *memOutbox) get(id string) store.OutboundDelivery {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rows[id]
}

var outboxEpoch = time.Unix(1_800_000_000, 0)

type outboxFixture struct {
	st    *memOutbox
	box   *Outbox
	now   time.Time
	sent  int
	lines []Line
	reply func(n int) (*http.Response, error)
}

func newOutboxFixture(t *testing.T, def string) *outboxFixture {
	t.Helper()
	f := &outboxFixture{st: newMemOutbox(), now: outboxEpoch}
	r := row(def)
	r.DefID = "owd_1"
	f.st.defs[r.DefID] = r
	s, _ := sender(nil, func(*http.Request) (*http.Response, error) {
		f.sent++
		if f.reply != nil {
			return f.reply(f.sent)
		}
		return reply(200, "ok"), nil
	})
	f.box = NewOutbox(OutboxConfig{
		Store: f.st, Sender: s, Now: func() time.Time { return f.now },
		Audit: func(l Line) { f.lines = append(f.lines, l) },
	})
	return f
}

// queue adds a delivery due now, with 3 attempts and a day to live unless
// edit changes it, and returns it claimed.
func (f *outboxFixture) queue(t *testing.T, edit func(*store.OutboundDelivery)) store.OutboundDelivery {
	t.Helper()
	d := store.OutboundDelivery{
		DeliveryID: "whd_1", TenantID: "acme", UserID: "u1", RunID: "run_1", RootRunID: "run_1",
		Name: "crm-alerts", Scope: store.OutboundWebhookScopeTenant, DefID: "owd_1",
		Mode: store.OutboundDeliveryModeSend, Body: json.RawMessage(`{"title":"hi"}`),
		State: store.OutboundDeliveryQueued, MaxAttempts: 3,
		NextAttemptAt: f.now, CreatedAt: f.now, ExpiresAt: f.now.Add(24 * time.Hour),
	}
	if edit != nil {
		edit(&d)
	}
	f.st.rows[d.DeliveryID] = d
	return f.claim(t)
}

func (f *outboxFixture) claim(t *testing.T) store.OutboundDelivery {
	t.Helper()
	rows, err := f.st.OutboundDeliveryClaim(context.Background(), f.now, f.now.Add(time.Minute), 1, store.OutboundDeliveryShare{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("claim: %v, %d rows", err, len(rows))
	}
	return rows[0]
}

const plainDef = `{"url":"https://crm.example.com/in"}`

func TestOutbox_A2xxAnswerEndsTheDeliveryAsDelivered(t *testing.T) {
	f := newOutboxFixture(t, plainDef)
	f.box.Process(context.Background(), f.queue(t, nil))
	d := f.st.get("whd_1")
	if d.State != store.OutboundDeliveryDelivered || d.Attempts != 1 || d.LastStatus != 200 || !d.FinishedAt.Equal(f.now) || f.sent != 1 {
		t.Fatalf("delivery: %+v, %d requests", d, f.sent)
	}
	l := f.lines[0]
	if len(f.lines) != 1 || l.Mode != "send" || l.Attempt != 1 || l.Status != 200 || l.DeliveryID != "whd_1" || l.UserID != "u1" || l.Host != "crm.example.com" {
		t.Fatalf("audit: %+v", f.lines)
	}
}

func TestOutbox_APassingFailureIsTriedAgainLaterWithAGrowingWait(t *testing.T) {
	f := newOutboxFixture(t, plainDef)
	f.reply = func(int) (*http.Response, error) { return reply(503, "busy"), nil }
	f.box.Process(context.Background(), f.queue(t, func(d *store.OutboundDelivery) { d.MaxAttempts = 5 }))
	d := f.st.get("whd_1")
	if d.State != store.OutboundDeliveryQueued || d.Attempts != 1 || d.LastStatus != 503 || !d.NextAttemptAt.Equal(f.now.Add(30*time.Second)) {
		t.Fatalf("after attempt 1: %+v", d)
	}
	// Not due yet: nothing to claim.
	if rows, _ := f.st.OutboundDeliveryClaim(context.Background(), f.now.Add(29*time.Second), f.now.Add(time.Hour), 1, store.OutboundDeliveryShare{}); len(rows) != 0 {
		t.Fatal("claimed before its next attempt was due")
	}
	f.now = f.now.Add(30 * time.Second)
	f.reply = func(int) (*http.Response, error) { return nil, errors.New("connection reset") }
	f.box.Process(context.Background(), f.claim(t))
	d = f.st.get("whd_1")
	if d.State != store.OutboundDeliveryQueued || d.Attempts != 2 || d.LastStatus != 0 || !d.NextAttemptAt.Equal(f.now.Add(time.Minute)) {
		t.Fatalf("after attempt 2: %+v", d)
	}
	// The endpoint's own Retry-After, when longer than ours, is the wait.
	f.now = f.now.Add(time.Minute)
	f.reply = func(int) (*http.Response, error) { return reply(429, "slow down", "Retry-After", "900"), nil }
	f.box.Process(context.Background(), f.claim(t))
	if d = f.st.get("whd_1"); !d.NextAttemptAt.Equal(f.now.Add(15 * time.Minute)) {
		t.Fatalf("after attempt 3: next in %v", d.NextAttemptAt.Sub(f.now))
	}
	f.now = f.now.Add(15 * time.Minute)
	f.reply = nil
	f.box.Process(context.Background(), f.claim(t))
	if d = f.st.get("whd_1"); d.State != store.OutboundDeliveryDelivered || d.Attempts != 4 || f.sent != 4 {
		t.Fatalf("after attempt 4: %+v", d)
	}
}

func TestOutbox_OutOfAttemptsOrTimeEndsTheDeliveryAsDead(t *testing.T) {
	f := newOutboxFixture(t, plainDef)
	f.reply = func(int) (*http.Response, error) { return reply(500, "boom"), nil }
	f.box.Process(context.Background(), f.queue(t, func(d *store.OutboundDelivery) { d.Attempts, d.MaxAttempts = 2, 3 }))
	d := f.st.get("whd_1")
	if d.State != store.OutboundDeliveryDead || d.Attempts != 3 || !strings.Contains(d.LastError, "out of attempts") || d.FinishedAt.IsZero() {
		t.Fatalf("out of attempts: %+v", d)
	}

	// The next attempt would fall past the max age.
	f = newOutboxFixture(t, plainDef)
	f.reply = func(int) (*http.Response, error) { return reply(500, "boom"), nil }
	f.box.Process(context.Background(), f.queue(t, func(d *store.OutboundDelivery) { d.ExpiresAt = d.CreatedAt.Add(20 * time.Second) }))
	if d = f.st.get("whd_1"); d.State != store.OutboundDeliveryDead || !strings.Contains(d.LastError, "max age") {
		t.Fatalf("next past max age: %+v", d)
	}

	// Already past it when claimed: no request is made.
	f = newOutboxFixture(t, plainDef)
	claimed := f.queue(t, func(d *store.OutboundDelivery) { d.ExpiresAt = d.CreatedAt.Add(time.Minute) })
	f.now = f.now.Add(2 * time.Minute)
	f.box.Process(context.Background(), claimed)
	if d = f.st.get("whd_1"); d.State != store.OutboundDeliveryDead || f.sent != 0 {
		t.Fatalf("expired: %+v, %d requests", d, f.sent)
	}
}

func TestOutbox_AnAnswerTheSameBytesWouldGetAgainEndsItAsFailed(t *testing.T) {
	for _, status := range []int{400, 401, 404, 410, 422, 302} {
		f := newOutboxFixture(t, plainDef)
		f.reply = func(int) (*http.Response, error) { return reply(status, "no"), nil }
		f.box.Process(context.Background(), f.queue(t, nil))
		if d := f.st.get("whd_1"); d.State != store.OutboundDeliveryFailed || d.LastStatus != status || d.Attempts != 1 {
			t.Errorf("status %d: %+v", status, d)
		}
	}
}

func TestOutbox_ARefusedAttemptFailsWithoutARequest(t *testing.T) {
	// The definition names a credential that no longer exists.
	f := newOutboxFixture(t, `{"url":"https://crm.example.com/in","auth":{"credential":"$cred:gone"}}`)
	f.box.Process(context.Background(), f.queue(t, nil))
	d := f.st.get("whd_1")
	if d.State != store.OutboundDeliveryFailed || f.sent != 0 || d.LastError == "" || d.LastStatus != 0 {
		t.Fatalf("delivery: %+v, %d requests", d, f.sent)
	}
	if len(f.lines) != 1 || f.lines[0].Refused == "" {
		t.Fatalf("audit: %+v", f.lines)
	}
}

func TestOutbox_ADefinitionGoneOrRetiredEndsItsDeliveriesAsDead(t *testing.T) {
	f := newOutboxFixture(t, plainDef)
	claimed := f.queue(t, nil)
	r := f.st.defs["owd_1"]
	r.Retired = true
	f.st.defs["owd_1"] = r
	f.box.Process(context.Background(), claimed)
	if d := f.st.get("whd_1"); d.State != store.OutboundDeliveryDead || !strings.Contains(d.LastError, "retired") || f.sent != 0 {
		t.Fatalf("retired: %+v", d)
	}
	f = newOutboxFixture(t, plainDef)
	claimed = f.queue(t, nil)
	delete(f.st.defs, "owd_1")
	f.box.Process(context.Background(), claimed)
	if d := f.st.get("whd_1"); d.State != store.OutboundDeliveryDead || !strings.Contains(d.LastError, "deleted") || f.sent != 0 {
		t.Fatalf("deleted: %+v", d)
	}
	// Another tenant's definition with the same id is not this delivery's.
	f = newOutboxFixture(t, plainDef)
	claimed = f.queue(t, func(d *store.OutboundDelivery) { d.TenantID = "globex" })
	f.box.Process(context.Background(), claimed)
	if d := f.st.get("whd_1"); d.State != store.OutboundDeliveryDead || f.sent != 0 {
		t.Fatalf("cross-tenant: %+v, %d requests", d, f.sent)
	}
}

func TestOutbox_OverTheRateLimitWaitsWithoutSpendingAnAttempt(t *testing.T) {
	f := newOutboxFixture(t, `{"url":"https://crm.example.com/in","rate_limit":{"requests_per_minute":60,"burst":1}}`)
	f.box.Process(context.Background(), f.queue(t, nil))
	if f.sent != 1 {
		t.Fatalf("%d requests", f.sent)
	}
	second := f.queue(t, func(d *store.OutboundDelivery) { d.DeliveryID = "whd_2" })
	f.box.Process(context.Background(), second)
	d := f.st.get("whd_2")
	if f.sent != 1 || d.State != store.OutboundDeliveryQueued || d.Attempts != 0 || !d.NextAttemptAt.After(f.now) {
		t.Fatalf("rate limited: %+v, %d requests", d, f.sent)
	}
}

func TestOutbox_AnOutcomeIsSettledOnceUnderItsLease(t *testing.T) {
	f := newOutboxFixture(t, plainDef)
	claimed := f.queue(t, nil)
	// The lease runs out and another worker claims and delivers it.
	f.now = f.now.Add(2 * time.Minute)
	f.box.Process(context.Background(), f.claim(t))
	// The first worker's late outcome must not overwrite it.
	f.reply = func(int) (*http.Response, error) { return reply(404, "gone"), nil }
	f.box.Process(context.Background(), claimed)
	d := f.st.get("whd_1")
	if d.State != store.OutboundDeliveryDelivered || len(f.st.settled) != 1 {
		t.Fatalf("delivery: %+v, settled %d times", d, len(f.st.settled))
	}
}

func TestOutbox_RunDeliversWhatIsQueuedAndStopsWithItsContext(t *testing.T) {
	f := newOutboxFixture(t, plainDef)
	f.st.rows["whd_1"] = store.OutboundDelivery{
		DeliveryID: "whd_1", TenantID: "acme", Name: "crm-alerts", Scope: store.OutboundWebhookScopeTenant, DefID: "owd_1",
		Mode: store.OutboundDeliveryModeSend, State: store.OutboundDeliveryQueued, MaxAttempts: 3,
		NextAttemptAt: f.now, CreatedAt: f.now, ExpiresAt: f.now.Add(time.Hour),
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.box.Run(ctx); close(done) }()
	f.box.Kick()
	deadline := time.After(5 * time.Second)
	for f.st.get("whd_1").State != store.OutboundDeliveryDelivered {
		select {
		case <-deadline:
			t.Fatalf("not delivered: %+v", f.st.get("whd_1"))
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop with its context")
	}
}

func TestBackoff_DoublesFromThirtySecondsToAnHour(t *testing.T) {
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour}
	for i, w := range want {
		if got := Backoff(i + 1); got != w {
			t.Errorf("Backoff(%d) = %v, want %v", i+1, got, w)
		}
	}
}
