package webhookout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The outbox delivers queued sends (RFC HX §5.5): a Webhook op=send, and
// later a channel's message, becomes a row, and a worker attempts it until
// it is delivered, failed or dead.
//
// At least once. A row is settled by a compare-and-set on its lease token, so
// one attempt's outcome is recorded once; but a worker that dies after the
// endpoint answered and before the row was settled leaves it to be attempted
// again when its lease runs out. A receiver de-duplicates on
// X-Loomcycle-Delivery, which is the same on every attempt.
//
// Leases, not a lock, as the channel-hook worker: a replica that dies stops
// holding its rows when their leases expire, and no database connection is
// pinned while an endpoint takes its time.
//
// No credential is stored with a row. Each attempt resolves the definition's
// credentials again, so a rotation applies to deliveries already waiting.

// OutboxStore is what the worker needs of the store. store.Store satisfies it.
type OutboxStore interface {
	OutboundDeliveryClaim(ctx context.Context, now, leaseUntil time.Time, limit int, share store.OutboundDeliveryShare) ([]store.OutboundDelivery, error)
	OutboundDeliverySettle(ctx context.Context, deliveryID, leaseToken string, s store.OutboundDeliverySettlement) (bool, error)
	OutboundDeliveryPurgeFinished(ctx context.Context, before time.Time, limit int) (int, error)
	OutboundWebhookDefGet(ctx context.Context, tenantID, defID string) (store.OutboundWebhookDefRow, error)
}

// OutboxConfig wires an Outbox.
type OutboxConfig struct {
	Store  OutboxStore
	Sender *Sender
	// Audit is told every attempt. Nil records none.
	Audit func(Line)
	// Limiter applies each definition's rate_limit. It should be the one the
	// Webhook tool's calls use, so a webhook has one allowance per replica.
	// Nil: a limiter of the outbox's own.
	Limiter *Limiter
	// Concurrency bounds the deliveries attempted at once, on this replica.
	// One tenant has at most half of them (see tenantShare), so the default,
	// 16, lets a tenant alone in the queue make 8 attempts at once.
	Concurrency int
	// Lease is how long a claim holds. It must outlast one attempt (at most
	// config.MaxOutboundTimeoutMS). Default 3 minutes.
	Lease time.Duration
	// Poll is how often the worker looks for due rows when nothing wakes it.
	// Default 5 s.
	Poll time.Duration
	// Retention is how long a finished row is kept. 0 keeps every row.
	Retention time.Duration
	// Now is the clock. Nil: time.Now.
	Now func() time.Time
	// Jitter spreads a retry's delay: it returns a factor around 1. Nil: no
	// jitter (tests).
	Jitter func() float64
	Logger *slog.Logger
}

// Outbox attempts queued deliveries. Run starts it.
type Outbox struct {
	cfg  OutboxConfig
	wake chan struct{}
	sem  chan struct{}

	mu       sync.Mutex
	inFlight map[string]int // tenant -> attempts in progress here
}

// NewOutbox returns an Outbox with cfg's defaults filled in.
func NewOutbox(cfg OutboxConfig) *Outbox {
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 16
	}
	if cfg.Lease <= 0 {
		cfg.Lease = 3 * time.Minute
	}
	if cfg.Poll <= 0 {
		cfg.Poll = 5 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Limiter == nil {
		cfg.Limiter = &Limiter{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Outbox{cfg: cfg, wake: make(chan struct{}, 1), sem: make(chan struct{}, cfg.Concurrency), inFlight: map[string]int{}}
}

// tenantShare is how many attempts one tenant may have in progress here: half
// the slots, at least one. An endpoint that never answers holds a slot for its
// whole timeout, so without a bound one tenant's backlog for it would hold
// every slot, and every other tenant's deliveries would wait behind it.
//
// The bound holds even when nobody else is waiting: a slot lent to a hanging
// endpoint cannot be taken back when another tenant's delivery arrives.
func (o *Outbox) tenantShare() store.OutboundDeliveryShare {
	o.mu.Lock()
	defer o.mu.Unlock()
	return store.OutboundDeliveryShare{PerTenant: max(1, cap(o.sem)/2), InFlight: maps.Clone(o.inFlight)}
}

func (o *Outbox) begin(tenant string) {
	o.sem <- struct{}{}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.inFlight[tenant]++
}

func (o *Outbox) end(tenant string) {
	o.mu.Lock()
	if o.inFlight[tenant]--; o.inFlight[tenant] <= 0 {
		delete(o.inFlight, tenant)
	}
	o.mu.Unlock()
	<-o.sem
}

// Kick wakes the worker without waiting: a delivery was just queued on this
// replica. Another replica finds it at its next poll.
func (o *Outbox) Kick() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

// Run attempts due deliveries until ctx ends, then waits for the attempts in
// flight.
func (o *Outbox) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	t := time.NewTicker(o.cfg.Poll)
	defer t.Stop()
	lastPurge := time.Time{}
	for {
		o.drain(ctx, &wg)
		if now := o.cfg.Now(); o.cfg.Retention > 0 && now.Sub(lastPurge) >= time.Hour {
			lastPurge = now
			o.purge(ctx, now)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-o.wake:
		}
	}
}

// drain claims and attempts due rows until none is due, every slot is busy, or
// only tenants at their share have rows waiting.
func (o *Outbox) drain(ctx context.Context, wg *sync.WaitGroup) {
	for ctx.Err() == nil {
		free := cap(o.sem) - len(o.sem)
		if free == 0 {
			return
		}
		now := o.cfg.Now()
		rows, err := o.cfg.Store.OutboundDeliveryClaim(ctx, now, now.Add(o.cfg.Lease), free, o.tenantShare())
		if err != nil {
			if ctx.Err() == nil {
				o.cfg.Logger.WarnContext(ctx, "outbound webhooks: claiming deliveries failed", "err", err)
			}
			return
		}
		if len(rows) == 0 {
			return
		}
		for _, d := range rows {
			o.begin(d.TenantID)
			wg.Add(1)
			safego.Go(ctx, "outbound-webhook-delivery", func() {
				defer wg.Done()
				defer o.end(d.TenantID)
				o.Process(ctx, d)
			})
		}
	}
}

func (o *Outbox) purge(ctx context.Context, now time.Time) {
	// Bounded per pass, so one pass never holds the table long; the next
	// hour's pass takes what is left.
	if _, err := o.cfg.Store.OutboundDeliveryPurgeFinished(ctx, now.Add(-o.cfg.Retention), 5000); err != nil && ctx.Err() == nil {
		o.cfg.Logger.WarnContext(ctx, "outbound webhooks: purging finished deliveries failed", "err", err)
	}
}

// Process makes one attempt at a claimed delivery and settles it. Exported
// for tests and for a caller that drives the outbox itself.
func (o *Outbox) Process(ctx context.Context, d store.OutboundDelivery) {
	now := o.cfg.Now()
	line := Line{
		TenantID: d.TenantID, UserID: d.UserID, RunID: d.RunID,
		Webhook: d.Name, Level: d.Scope, DefID: d.DefID,
		Mode: d.Mode, DeliveryID: d.DeliveryID, Attempt: d.Attempts + 1,
	}
	if !d.ExpiresAt.IsZero() && !now.Before(d.ExpiresAt) {
		o.finish(ctx, d, line, store.OutboundDeliveryDead, d.Attempts, 0, "not delivered within the webhook's max age")
		return
	}
	// The version fixed when the delivery was queued: a definition changed
	// since does not change where a body already accepted is sent.
	row, err := o.cfg.Store.OutboundWebhookDefGet(ctx, d.TenantID, d.DefID)
	var nf *store.ErrNotFound
	switch {
	case errors.As(err, &nf):
		o.finish(ctx, d, line, store.OutboundDeliveryDead, d.Attempts, 0, "the webhook's definition was deleted")
		return
	case err != nil:
		// The store's fault, not the delivery's: try again shortly without
		// spending an attempt.
		o.requeue(ctx, d, d.Attempts, now.Add(o.cfg.Poll), 0, "the definition could not be read")
		return
	case row.Retired:
		o.finish(ctx, d, line, store.OutboundDeliveryDead, d.Attempts, 0, "the webhook's definition was retired")
		return
	}
	var params map[string]json.RawMessage
	if len(d.Params) > 0 {
		if err := json.Unmarshal(d.Params, &params); err != nil {
			o.finish(ctx, d, line, store.OutboundDeliveryFailed, d.Attempts, 0, "the delivery's stored params cannot be read")
			return
		}
	}
	var def config.OutboundWebhook
	if p, perr := o.cfg.Sender.prepare(Request{Row: row, Params: params, Body: d.Body}); perr == nil {
		def = p.def
		line.Host = p.host
	}
	if ok, wait := o.cfg.Limiter.Allow(row.Key(), def.RateLimit, now); !ok {
		// Over the webhook's rate: wait out the bucket. Not an attempt.
		o.requeue(ctx, d, d.Attempts, now.Add(wait), d.LastStatus, d.LastError)
		return
	}

	attempts := d.Attempts + 1
	resp, err := o.cfg.Sender.Attempt(ctx, Request{Row: row, Params: params, Body: d.Body, DeliveryID: d.DeliveryID})
	var refusal *Refusal
	var transport *TransportError
	switch {
	case errors.As(err, &refusal):
		// Not made, and making it again changes nothing until an operator
		// changes the definition or the credential.
		o.finish(ctx, d, line, store.OutboundDeliveryFailed, attempts, 0, refusal.Msg)
	case errors.As(err, &transport):
		if ctx.Err() != nil {
			// The worker is stopping: the attempt was cut short by us, not
			// refused by the endpoint. Leave the row to its lease.
			return
		}
		o.audit(line, 0, int64(len(d.Body)), transport.Msg, 0)
		o.retry(ctx, d, line, attempts, 0, transport.Msg, 0)
	case err != nil:
		o.audit(line, 0, 0, "the request could not be made", 0)
		o.retry(ctx, d, line, attempts, 0, "the request could not be made", 0)
	case resp.Status >= 200 && resp.Status <= 299:
		o.audit(line, resp.Status, int64(len(d.Body)+len(resp.Body)), "", resp.DurationMS)
		o.settle(ctx, d, store.OutboundDeliverySettlement{State: store.OutboundDeliveryDelivered, Attempts: attempts, LastStatus: resp.Status, FinishedAt: o.cfg.Now()})
	case RetryableStatus(resp.Status):
		o.audit(line, resp.Status, int64(len(d.Body)+len(resp.Body)), "", resp.DurationMS)
		after, _ := RetryAfter(resp, o.cfg.Now())
		o.retry(ctx, d, line, attempts, resp.Status, fmt.Sprintf("the endpoint answered %d", resp.Status), after)
	default:
		// The endpoint refused this request (a 4xx, a redirect): the same
		// bytes will be refused again.
		o.audit(line, resp.Status, int64(len(d.Body)+len(resp.Body)), "", resp.DurationMS)
		o.settle(ctx, d, store.OutboundDeliverySettlement{
			State: store.OutboundDeliveryFailed, Attempts: attempts, LastStatus: resp.Status,
			LastError: fmt.Sprintf("the endpoint answered %d", resp.Status), FinishedAt: o.cfg.Now(),
		})
	}
}

// retry queues the delivery's next attempt, or ends it as dead when it is
// out of attempts or would not be attempted again before it expires.
func (o *Outbox) retry(ctx context.Context, d store.OutboundDelivery, line Line, attempts, status int, why string, retryAfter time.Duration) {
	now := o.cfg.Now()
	if d.MaxAttempts > 0 && attempts >= d.MaxAttempts {
		o.settle(ctx, d, store.OutboundDeliverySettlement{
			State: store.OutboundDeliveryDead, Attempts: attempts, LastStatus: status,
			LastError: fmt.Sprintf("%s; out of attempts (%d)", why, attempts), FinishedAt: now,
		})
		return
	}
	wait := Backoff(attempts)
	if o.cfg.Jitter != nil {
		wait = time.Duration(float64(wait) * o.cfg.Jitter())
	}
	// The endpoint's own word on when, when it is longer than ours, up to
	// the longest wait we make.
	if retryAfter > wait {
		wait = min(retryAfter, maxBackoff)
	}
	next := now.Add(wait)
	if !d.ExpiresAt.IsZero() && !next.Before(d.ExpiresAt) {
		o.settle(ctx, d, store.OutboundDeliverySettlement{
			State: store.OutboundDeliveryDead, Attempts: attempts, LastStatus: status,
			LastError: why + "; the next attempt would be past the webhook's max age", FinishedAt: now,
		})
		return
	}
	o.requeue(ctx, d, attempts, next, status, why)
}

func (o *Outbox) requeue(ctx context.Context, d store.OutboundDelivery, attempts int, next time.Time, status int, why string) {
	o.settle(ctx, d, store.OutboundDeliverySettlement{State: store.OutboundDeliveryQueued, Attempts: attempts, NextAttemptAt: next, LastStatus: status, LastError: why})
}

// finish ends a delivery without an attempt having been answered, and
// records why.
func (o *Outbox) finish(ctx context.Context, d store.OutboundDelivery, line Line, state string, attempts, status int, why string) {
	o.audit(line, status, 0, why, 0)
	o.settle(ctx, d, store.OutboundDeliverySettlement{State: state, Attempts: attempts, LastStatus: status, LastError: why, FinishedAt: o.cfg.Now()})
}

func (o *Outbox) settle(ctx context.Context, d store.OutboundDelivery, s store.OutboundDeliverySettlement) {
	// Settled even while stopping: the attempt was made, and its outcome
	// must not be lost to the shutdown that followed it.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	ok, err := o.cfg.Store.OutboundDeliverySettle(sctx, d.DeliveryID, d.LeaseToken, s)
	switch {
	case err != nil:
		// The row keeps its lease and is attempted again when it expires:
		// at least once, as documented.
		o.cfg.Logger.WarnContext(ctx, "outbound webhooks: settling a delivery failed", "delivery_id", d.DeliveryID, "tenant", d.TenantID, "err", err)
	case !ok:
		o.cfg.Logger.InfoContext(ctx, "outbound webhooks: a delivery's lease was lost before it was settled", "delivery_id", d.DeliveryID, "tenant", d.TenantID)
	}
}

func (o *Outbox) audit(line Line, status int, bytes int64, refused string, durationMS int64) {
	if o.cfg.Audit == nil {
		return
	}
	line.Status, line.Bytes, line.Refused, line.DurationMS = status, bytes, refused, durationMS
	o.cfg.Audit(line)
}

// maxBackoff is the longest wait between two attempts.
const maxBackoff = time.Hour

// Backoff is the wait after the nth failed attempt: 30 s, doubling, at most
// an hour. Eight attempts, the default, span a little over an hour; the
// attempts and the max age a definition sets bound it either way.
func Backoff(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	if n > 8 {
		return maxBackoff
	}
	return min(30*time.Second<<(n-1), maxBackoff)
}
