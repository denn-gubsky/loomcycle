package webhookout

import (
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Line is the audit record of one attempt (RFC HX D10): who, which webhook
// and version, where, how it ended. Never a body, a URL's query, a header or
// a credential.
type Line struct {
	TenantID string
	UserID   string
	RunID    string
	// Webhook is the name, Level its level (tenant or user), DefID its version.
	Webhook    string
	Level      string
	DefID      string
	Mode       string // call, send, channel, test
	DeliveryID string
	Attempt    int
	Host       string
	// Status is the response's status; 0 when no response came back.
	Status int
	// Bytes are the request body's and the kept response's, together.
	Bytes      int64
	DurationMS int64
	// Refused is why the attempt was not made or got no response ("" for
	// one that returned a status).
	Refused string
}

// Limiter holds a token bucket per outbound webhook, from the definition's
// rate_limit. Per replica, as the inbound webhooks' limiter is: it bounds one
// replica's requests, and a cluster of N sends at most N times the rate. The
// zero value is ready to use.
type Limiter struct {
	mu      sync.Mutex
	buckets map[store.OutboundWebhookKey]*bucket
}

type bucket struct {
	limits config.WebhookRateLimit
	tokens float64
	last   time.Time
}

// Allow takes one request from key's bucket. With no rate_limit it always
// allows. Refused, it reports how long until a request would be allowed.
func (l *Limiter) Allow(key store.OutboundWebhookKey, limits *config.WebhookRateLimit, now time.Time) (bool, time.Duration) {
	if limits == nil || limits.RequestsPerMinute <= 0 {
		return true, 0
	}
	capacity := float64(limits.Burst)
	if capacity <= 0 {
		// No burst written: up to a minute's worth at once.
		capacity = float64(limits.RequestsPerMinute)
	}
	perSec := float64(limits.RequestsPerMinute) / 60
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = map[store.OutboundWebhookKey]*bucket{}
	}
	b := l.buckets[key]
	if b == nil || b.limits != *limits {
		// A new version changed the limits: start from a full bucket.
		b = &bucket{limits: *limits, tokens: capacity, last: now}
		l.buckets[key] = b
	}
	if el := now.Sub(b.last).Seconds(); el > 0 {
		b.tokens = min(capacity, b.tokens+el*perSec)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / perSec * float64(time.Second))
}
