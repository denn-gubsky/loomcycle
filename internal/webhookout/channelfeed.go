package webhookout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The channel feed delivers a channel's messages to the outbound webhooks the
// channel is bound to (RFC HX §5A): it reads each bound stream and queues one
// delivery per message per webhook in the outbox, which sends it. No agent is
// in between.
//
// It reads as a NAMED SUBSCRIBER of its own per (stream, webhook), so it takes
// no message from any other reader of the channel and sees exactly what every
// reader sees: a message held on a hold: channel, or awaiting its channel's
// hooks, sits at a reserved visible_at in the future and is not returned until
// it is released (at visible_at = the release instant), and never when a hook
// drops it.
//
// Every replica runs one. Two replicas reading the same stream queue each
// message once: a delivery's id is derived from the message and the webhook,
// and enqueue is idempotent on it. The cursor is acknowledged only past
// messages queued or deliberately refused, so a full queue or a store fault
// leaves the rest in the channel (until their own TTL) for the next pass.
//
// Which streams: a tenant-scope channel's stream in its tenant — a runtime
// channel's own tenant, or, for a channel in the operator's config, the
// operator layer and every tenant that has published to it; a global
// channel's operator layer only (what a tenant writes into its own layer of a
// global channel is not delivered). User- and agent-scope channels cannot be
// bound (config.ValidateChannelWebhooks).

// FeedStore is what the channel feed needs of the store. store.Store
// satisfies it.
type FeedStore interface {
	ChannelsList(ctx context.Context) ([]store.ChannelRow, error)
	ChannelStats(ctx context.Context) ([]store.ChannelStats, error)
	ChannelReadAs(ctx context.Context, key store.ChannelCursorKey, fromCursor string, limit int) ([]store.ChannelMessage, string, error)
	ChannelAckAs(ctx context.Context, key store.ChannelCursorKey, cursor string) error
	ChannelCommittedCursorAs(ctx context.Context, key store.ChannelCursorKey) (string, error)
	OutboundWebhookDefResolve(ctx context.Context, tenantID, userID, name string) (store.OutboundWebhookDefRow, error)
	OutboundDeliveryEnqueue(ctx context.Context, d store.OutboundDelivery, maxPending int) (store.OutboundDelivery, bool, error)
}

// ChannelFeedConfig wires a ChannelFeed.
type ChannelFeedConfig struct {
	Store FeedStore
	// Sender checks each delivery before it is queued (Sender.Check: the
	// body against the webhook's schema and size, the host allowlist), so a
	// delivery that could never be made is refused here and recorded. Nil
	// skips the check; the outbox makes it again at every attempt.
	Sender *Sender
	// Static returns the operator's config channels as they are now. Nil:
	// none.
	Static func() map[string]config.Channel
	// MaxPending returns the most queued deliveries a tenant may have; 0 for
	// no cap. Nil: no cap.
	MaxPending func() int
	// Kick wakes the outbox after something was queued. Nil: it finds it at
	// its next poll.
	Kick func()
	// Audit is told each (message, webhook) the feed refused to queue. Nil
	// records none.
	Audit func(Line)
	// Poll is the pause between passes. Default 2 s.
	Poll time.Duration
	// Rescan is how often the tenants that have a stream on an operator's
	// tenant-scope channel are re-listed (a full-table aggregate, so not
	// every pass). Default 30 s.
	Rescan time.Duration
	// Batch is the most messages read from one stream for one webhook in a
	// pass. Default 50.
	Batch int
	// Now is the clock. Nil: time.Now.
	Now    func() time.Time
	Logger *slog.Logger
}

// ChannelFeedStats counts what the feed did since it started.
type ChannelFeedStats struct {
	// Queued counts deliveries this feed inserted (not the ones another
	// replica had already queued).
	Queued int64 `json:"queued"`
	// Refused counts (message, webhook) pairs recorded and skipped: the
	// webhook did not resolve or could not take the message.
	Refused int64 `json:"refused"`
	// Deferred counts batches left for a later pass: the tenant's queue
	// was full, or the store failed.
	Deferred int64 `json:"deferred"`
}

// ChannelFeed forwards bound channels' messages to the outbox. Run starts it.
type ChannelFeed struct {
	cfg ChannelFeedConfig

	mu sync.Mutex
	// since is when this process first saw each binding: a stream the
	// binding has no cursor on yet starts there, so a new binding delivers
	// new messages only.
	since map[string]time.Time
	// tenantsOf caches, per operator channel name, the tenants with a
	// stream on it; refreshed every Rescan.
	tenantsOf map[string][]string
	tenantsAt time.Time

	queued, refused, deferred atomic.Int64
}

// NewChannelFeed returns a ChannelFeed with cfg's defaults filled in.
func NewChannelFeed(cfg ChannelFeedConfig) *ChannelFeed {
	if cfg.Poll <= 0 {
		cfg.Poll = 2 * time.Second
	}
	if cfg.Rescan <= 0 {
		cfg.Rescan = 30 * time.Second
	}
	if cfg.Batch <= 0 {
		cfg.Batch = 50
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &ChannelFeed{cfg: cfg, since: map[string]time.Time{}}
}

// Stats returns the feed's counters.
func (f *ChannelFeed) Stats() ChannelFeedStats {
	return ChannelFeedStats{Queued: f.queued.Load(), Refused: f.refused.Load(), Deferred: f.deferred.Load()}
}

// Run makes passes until ctx ends. A pass that left a full batch behind is
// followed at once by another.
func (f *ChannelFeed) Run(ctx context.Context) {
	t := time.NewTicker(f.cfg.Poll)
	defer t.Stop()
	for ctx.Err() == nil {
		if f.Pass(ctx) {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ChannelSubscriber is the named subscriber the feed reads one stream as for
// one webhook. It names the stream's tenant and channel (hashed: neither is
// limited to a subscriber name's alphabet), so deleting it removes exactly
// one binding's cursor and nothing of another tenant's.
func ChannelSubscriber(tenantID, channel, webhook string) string {
	h := sha256.Sum256([]byte(tenantID + "\x00" + channel))
	return "webhook:" + webhook + ":" + hex.EncodeToString(h[:8])
}

// ChannelDeliveryID is the outbox id of one message's delivery to one
// webhook: the same on every replica, so a message is queued once however
// many forward it.
func ChannelDeliveryID(tenantID, channel string, scope store.MemoryScope, scopeID, msgID, webhook string) string {
	h := sha256.Sum256([]byte(strings.Join([]string{tenantID, channel, string(scope), scopeID, msgID, webhook}, "\x00")))
	return "whc_" + hex.EncodeToString(h[:])[:24]
}

// channelEnvelope is the body a channel delivers (RFC HX §5A, ruled): the
// message as published, with where and when it came from.
type channelEnvelope struct {
	Channel     string          `json:"channel"`
	MessageID   string          `json:"message_id"`
	PublishedAt string          `json:"published_at"`
	Payload     json.RawMessage `json:"payload"`
}

// ChannelEnvelope builds the body a channel's message is delivered as.
func ChannelEnvelope(channel string, m store.ChannelMessage) (json.RawMessage, error) {
	payload := m.Payload
	if len(payload) == 0 {
		payload = json.RawMessage("null")
	}
	return json.Marshal(channelEnvelope{
		Channel: channel, MessageID: m.ID,
		PublishedAt: m.PublishedAt.UTC().Format(time.RFC3339Nano),
		Payload:     payload,
	})
}

// feedStream is one bound stream: (tenant, channel, scope, scope_id "") and
// the webhooks its definition names.
type feedStream struct {
	tenant   string
	channel  string
	scope    store.MemoryScope
	webhooks []config.ChannelWebhook
	// owner names the definition the binding is on, for since: "static",
	// or the runtime row's tenant.
	owner string
}

// Pass forwards one batch per bound (stream, webhook). It reports whether
// some stream had a full batch handled, so more may be waiting. Exported for
// tests and for a caller that drives the feed itself.
func (f *ChannelFeed) Pass(ctx context.Context) bool {
	streams, err := f.streams(ctx)
	if err != nil {
		if ctx.Err() == nil {
			f.cfg.Logger.WarnContext(ctx, "channel webhooks: reading the bound channels failed", "err", err)
		}
		return false
	}
	now := f.cfg.Now()
	live := map[string]bool{}
	more := false
	for _, st := range streams {
		for _, w := range st.webhooks {
			if ctx.Err() != nil {
				return false
			}
			k := st.owner + "\x00" + st.channel + "\x00" + w.Name
			live[k] = true
			f.mu.Lock()
			since, ok := f.since[k]
			if !ok {
				since = now
				f.since[k] = since
			}
			f.mu.Unlock()
			if f.forward(ctx, st, w, since) {
				more = true
			}
		}
	}
	// A binding removed and later added again is new again.
	f.mu.Lock()
	for k := range f.since {
		if !live[k] {
			delete(f.since, k)
		}
	}
	f.mu.Unlock()
	return more
}

// streams lists every bound stream: the operator's config channels, then the
// runtime channels (a runtime row whose name a config channel holds is
// shadowed by it, as every writer resolves it).
func (f *ChannelFeed) streams(ctx context.Context) ([]feedStream, error) {
	var static map[string]config.Channel
	if f.cfg.Static != nil {
		static = f.cfg.Static()
	}
	var out []feedStream
	var tenantScoped []string
	for name, ch := range static {
		if len(ch.Webhooks) == 0 {
			continue
		}
		switch store.MemoryScope(ch.Scope) {
		case store.MemoryScopeGlobal:
			out = append(out, feedStream{tenant: store.ChannelOperatorTenant, channel: name, scope: store.MemoryScopeGlobal, webhooks: ch.Webhooks, owner: "static"})
		case store.MemoryScopeTenant:
			tenantScoped = append(tenantScoped, name)
		}
	}
	if len(tenantScoped) > 0 {
		tenantsOf, err := f.channelTenants(ctx)
		if err != nil {
			return nil, err
		}
		for _, name := range tenantScoped {
			for _, t := range append([]string{store.ChannelOperatorTenant}, tenantsOf[name]...) {
				out = append(out, feedStream{tenant: t, channel: name, scope: store.MemoryScopeTenant, webhooks: static[name].Webhooks, owner: "static"})
			}
		}
	}
	rows, err := f.cfg.Store.ChannelsList(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if store.NoChannelWebhooks(r.Webhooks) {
			continue
		}
		if _, shadowed := static[r.Name]; shadowed {
			continue
		}
		var ws []config.ChannelWebhook
		if err := json.Unmarshal(r.Webhooks, &ws); err != nil {
			// Validated before it was written; a row that does not decode
			// is skipped, not guessed at.
			f.cfg.Logger.WarnContext(ctx, "channel webhooks: a channel's stored webhooks do not decode", "tenant", r.TenantID, "channel", r.Name, "err", err)
			continue
		}
		scope := store.MemoryScope(r.Scope)
		switch {
		case scope == store.MemoryScopeTenant,
			scope == store.MemoryScopeGlobal && r.TenantID == store.ChannelOperatorTenant:
			out = append(out, feedStream{tenant: r.TenantID, channel: r.Name, scope: scope, webhooks: ws, owner: "runtime:" + r.TenantID})
		}
	}
	return out, nil
}

// channelTenants returns, per channel name, the tenants (other than the
// operator layer) that hold messages on it, from a cache refreshed every
// Rescan. A tenant found late loses nothing: its stream starts at the
// binding's since, not at the moment it was found.
func (f *ChannelFeed) channelTenants(ctx context.Context) (map[string][]string, error) {
	f.mu.Lock()
	cached, at := f.tenantsOf, f.tenantsAt
	f.mu.Unlock()
	now := f.cfg.Now()
	if cached != nil && now.Sub(at) < f.cfg.Rescan {
		return cached, nil
	}
	stats, err := f.cfg.Store.ChannelStats(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, s := range stats {
		if s.TenantID != store.ChannelOperatorTenant {
			out[s.Channel] = append(out[s.Channel], s.TenantID)
		}
	}
	f.mu.Lock()
	f.tenantsOf, f.tenantsAt = out, now
	f.mu.Unlock()
	return out, nil
}

// zeroMsgID sorts before every minted message id, so a cursor at (t,
// zeroMsgID) reads every message visible at t or later.
var zeroMsgID = "msg_" + strings.Repeat("0", 24)

// forward handles one batch of one stream for one webhook and reports
// whether the batch was full and wholly handled.
func (f *ChannelFeed) forward(ctx context.Context, st feedStream, w config.ChannelWebhook, since time.Time) bool {
	key := store.ChannelCursorKey{TenantID: st.tenant, Channel: st.channel, Scope: st.scope, Subscriber: ChannelSubscriber(st.tenant, st.channel, w.Name)}
	log := f.cfg.Logger.With("tenant", st.tenant, "channel", st.channel, "webhook", w.Name)
	committed, err := f.cfg.Store.ChannelCommittedCursorAs(ctx, key)
	if err != nil {
		log.WarnContext(ctx, "channel webhooks: reading the cursor failed", "err", err)
		return false
	}
	from := committed
	if from == "" {
		from = store.EncodeChannelCursor(since, zeroMsgID)
	}
	msgs, _, err := f.cfg.Store.ChannelReadAs(ctx, key, from, f.cfg.Batch)
	if err != nil {
		log.WarnContext(ctx, "channel webhooks: reading the channel failed", "err", err)
		return false
	}
	if len(msgs) == 0 {
		if committed == "" {
			// Persist where a new binding starts, so a restart before its
			// first message does not move the start later.
			f.ack(ctx, log, key, from)
		}
		return false
	}

	row, why, retry := f.resolve(ctx, st.tenant, w)
	if retry {
		f.deferred.Add(1)
		return false
	}
	params, err := w.ParamsJSON()
	if err != nil && why == "" {
		why = err.Error()
	}
	maxPending := 0
	if f.cfg.MaxPending != nil {
		maxPending = f.cfg.MaxPending()
	}
	var def config.OutboundWebhook
	if why == "" {
		_ = json.Unmarshal(row.Definition, &def) // read by resolve already
		def = def.Resolved()
	}
	handled, queued := 0, 0
	for _, m := range msgs {
		id := ChannelDeliveryID(st.tenant, st.channel, st.scope, "", m.ID, w.Name)
		reason := why
		var body json.RawMessage
		if reason == "" {
			if body, err = ChannelEnvelope(st.channel, m); err != nil {
				reason = "the message cannot be put in an envelope (its payload is not JSON)"
			}
		}
		if reason == "" && f.cfg.Sender != nil {
			if err := f.cfg.Sender.Check(Request{Row: row, Params: params, Body: body}); err != nil {
				reason = err.Error()
			}
		}
		if reason != "" {
			f.refuse(st.tenant, w.Name, row, id, reason)
			handled++
			continue
		}
		now := f.cfg.Now()
		d := store.OutboundDelivery{
			DeliveryID: id, TenantID: st.tenant,
			Name: row.Name, Scope: row.Scope, ScopeID: row.ScopeID, DefID: row.DefID,
			Mode: store.OutboundDeliveryModeChannel, Params: rawParams(params), Body: body,
			State: store.OutboundDeliveryQueued, MaxAttempts: def.Send.MaxAttempts,
			NextAttemptAt: now, CreatedAt: now,
			ExpiresAt: now.Add(time.Duration(def.Send.MaxAgeSeconds) * time.Second),
		}
		_, created, err := f.cfg.Store.OutboundDeliveryEnqueue(ctx, d, maxPending)
		if err != nil {
			// Not acknowledged: the message waits in the channel for the
			// next pass. A full queue is expected under load; anything else
			// is the store's fault.
			f.deferred.Add(1)
			if errors.Is(err, store.ErrOutboundQueueFull) {
				log.DebugContext(ctx, "channel webhooks: the tenant's outbound queue is full; retrying later")
			} else if ctx.Err() == nil {
				log.WarnContext(ctx, "channel webhooks: queuing a delivery failed", "err", err)
			}
			break
		}
		if created {
			queued++
		}
		handled++
	}
	if handled > 0 {
		last := msgs[handled-1]
		f.ack(ctx, log, key, store.EncodeChannelCursor(last.VisibleAt, last.ID))
	}
	if queued > 0 {
		f.queued.Add(int64(queued))
		if f.cfg.Kick != nil {
			f.cfg.Kick()
		}
	}
	return handled == len(msgs) && len(msgs) == f.cfg.Batch
}

// resolve finds the definition a binding names for a tenant-level stream.
// why is set when it cannot be used (recorded per message); retry when the
// store failed (nothing is acknowledged, the batch is read again later).
func (f *ChannelFeed) resolve(ctx context.Context, tenant string, w config.ChannelWebhook) (store.OutboundWebhookDefRow, string, bool) {
	// Tenant level only: a tenant- or global-scope stream has no user, and
	// a user's own webhook must never receive a tenant's messages.
	row, err := f.cfg.Store.OutboundWebhookDefResolve(ctx, tenant, "", w.Name)
	var nf *store.ErrNotFound
	switch {
	case errors.As(err, &nf):
		return row, fmt.Sprintf("outbound webhook %q is not defined at tenant level (or is retired)", w.Name), false
	case err != nil:
		if ctx.Err() == nil {
			f.cfg.Logger.WarnContext(ctx, "channel webhooks: resolving a webhook failed", "tenant", tenant, "webhook", w.Name, "err", err)
		}
		return row, "", true
	}
	var def config.OutboundWebhook
	if err := json.Unmarshal(row.Definition, &def); err != nil {
		return row, fmt.Sprintf("the definition of %q cannot be read", w.Name), false
	}
	// Checked here as well as when the binding was written: the definition
	// may have changed since, and a static channel's binding was never
	// checked against it at all.
	if err := config.CheckChannelWebhookDef(w, def); err != nil {
		return row, err.Error(), false
	}
	return row, "", false
}

// refuse records one (message, webhook) the feed did not queue.
func (f *ChannelFeed) refuse(tenant, webhook string, row store.OutboundWebhookDefRow, deliveryID, reason string) {
	f.refused.Add(1)
	if f.cfg.Audit == nil {
		return
	}
	level := row.Scope
	if level == "" {
		level = store.OutboundWebhookScopeTenant
	}
	f.cfg.Audit(Line{
		TenantID: tenant, Webhook: webhook, Level: level, DefID: row.DefID,
		Mode: store.OutboundDeliveryModeChannel, DeliveryID: deliveryID, Refused: reason,
	})
}

// ack commits the feed's cursor. Another replica may have committed past it
// already; that is the race the idempotent enqueue makes harmless.
func (f *ChannelFeed) ack(ctx context.Context, log *slog.Logger, key store.ChannelCursorKey, cursor string) {
	err := f.cfg.Store.ChannelAckAs(ctx, key, cursor)
	if err != nil && !errors.Is(err, store.ErrChannelCursorRegression) && ctx.Err() == nil {
		log.WarnContext(ctx, "channel webhooks: acknowledging the cursor failed", "err", err)
	}
}

func rawParams(p map[string]json.RawMessage) json.RawMessage {
	if len(p) == 0 {
		return nil
	}
	raw, _ := json.Marshal(p)
	return raw
}
