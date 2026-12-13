package webhookout

import (
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func TestLimiter_AllowsTheBurstThenRefillsAtTheRate(t *testing.T) {
	var l Limiter
	key := store.OutboundWebhookKey{TenantID: "acme", Scope: "tenant", Name: "a"}
	limits := &config.WebhookRateLimit{RequestsPerMinute: 60, Burst: 2}
	now := time.Unix(1_800_000_000, 0)
	for i := 0; i < 2; i++ {
		if ok, _ := l.Allow(key, limits, now); !ok {
			t.Fatalf("request %d of the burst refused", i+1)
		}
	}
	ok, wait := l.Allow(key, limits, now)
	if ok || wait <= 0 || wait > time.Second {
		t.Fatalf("third request: ok=%v wait=%v, want refused with a wait of up to 1s", ok, wait)
	}
	if ok, _ := l.Allow(key, limits, now.Add(time.Second)); !ok {
		t.Fatal("a token did not refill after a second")
	}
	// Another webhook, and the same name at a user's level, have their own.
	other := key
	other.Scope, other.ScopeID = "user", "u1"
	if ok, _ := l.Allow(other, limits, now); !ok {
		t.Fatal("a user-level webhook shares the tenant-level one's bucket")
	}
	if ok, _ := l.Allow(key, nil, now); !ok {
		t.Fatal("no rate_limit must always allow")
	}
}
