package webhookout

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// shareFixture runs an Outbox over a real store, with an endpoint that never
// answers a tenant listed in hang until release is sent to.
type shareFixture struct {
	st      teststore.Store
	box     *Outbox
	release chan struct{} // one receive lets one hanging request end

	mu      sync.Mutex
	started map[string]int // host -> requests begun
}

func newShareFixture(t *testing.T, tenants ...string) *shareFixture {
	t.Helper()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "share.db"))
	if err != nil {
		t.Fatal(err)
	}
	f := &shareFixture{st: st, release: make(chan struct{}), started: map[string]int{}}
	for _, tenant := range tenants {
		r := row(fmt.Sprintf(`{"url":"https://%s.example.com/in","timeout_ms":60000}`, tenant))
		r.TenantID, r.DefID, r.ContentSHA256 = tenant, "owd_"+tenant, "sha-"+tenant
		if _, err := st.OutboundWebhookDefCreate(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	// Not sender(): it records requests without a lock.
	s := &Sender{transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		host := r.URL.Hostname()
		f.mu.Lock()
		f.started[host]++
		f.mu.Unlock()
		if host != "quick.example.com" {
			select {
			case <-f.release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return reply(200, "ok"), nil
	})}
	f.box = NewOutbox(OutboxConfig{Store: st, Sender: s, Poll: 10 * time.Millisecond})
	return f
}

// run starts the worker, and stops it before the store closes.
func (f *shareFixture) run(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.box.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done; _ = f.st.Close() })
}

// queue adds n deliveries of tenant, due since `due`.
func (f *shareFixture) queue(t *testing.T, tenant string, n int, due time.Time) {
	t.Helper()
	for i := range n {
		_, _, err := f.st.OutboundDeliveryEnqueue(context.Background(), store.OutboundDelivery{
			DeliveryID: fmt.Sprintf("whd_%s_%03d", tenant, i), TenantID: tenant, RunID: "run_1", RootRunID: "run_1",
			Name: "crm-alerts", Scope: store.OutboundWebhookScopeTenant, DefID: "owd_" + tenant,
			Mode: store.OutboundDeliveryModeSend, Body: json.RawMessage(`{"title":"hi"}`), MaxAttempts: 3,
			NextAttemptAt: due, CreatedAt: due, ExpiresAt: time.Now().Add(24 * time.Hour),
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
}

func (f *shareFixture) requests(tenant string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.started[tenant+".example.com"]
}

func (f *shareFixture) waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			f.mu.Lock()
			defer f.mu.Unlock()
			t.Fatalf("%s: did not happen; requests begun: %v", what, f.started)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestOutbox_AHangingTenantDoesNotHoldBackAnother(t *testing.T) {
	f := newShareFixture(t, "slow", "quick")
	old := time.Now().Add(-time.Hour)
	f.queue(t, "slow", 60, old)
	f.run(t)
	// A tenant alone in the queue has the 8 attempts at once it always had.
	f.waitFor(t, "the lone tenant's 8 attempts", func() bool { return f.requests("slow") == 8 })

	// Queued later than the whole backlog, and none of the backlog ends.
	f.queue(t, "quick", 1, time.Now().Add(-time.Minute))
	f.waitFor(t, "the other tenant's delivery", func() bool { return f.requests("quick") == 1 })
	if n := f.requests("slow"); n != 8 {
		t.Errorf("the hanging tenant holds %d attempts, want its share of 8", n)
	}
}

func TestOutbox_AFreedSlotGoesToTheTenantHoldingNone(t *testing.T) {
	// Two hanging tenants fill every slot; the third's row is the newest.
	f := newShareFixture(t, "slow", "stuck", "quick")
	old := time.Now().Add(-time.Hour)
	f.queue(t, "slow", 30, old)
	f.queue(t, "stuck", 30, old)
	f.run(t)
	f.waitFor(t, "both hanging tenants at their share", func() bool { return f.requests("slow") == 8 && f.requests("stuck") == 8 })
	f.queue(t, "quick", 1, time.Now().Add(-time.Minute))
	f.release <- struct{}{}
	f.waitFor(t, "the third tenant's delivery", func() bool { return f.requests("quick") == 1 })
}
