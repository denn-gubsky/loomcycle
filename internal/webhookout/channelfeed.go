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

	"github.com/denn-gubsky/loomcycle/internal/channels"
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
// global channel is not delivered); and, for a user-scope channel, each
// user's stream in its tenant, delivered to that user's own webhook of the
// name, else the tenant's (RFC HX P4b). Agent-scope channels cannot be bound
// (config.ValidateChannelWebhooks).

// FeedStore is what the channel feed needs of the store. store.Store
// satisfies it.
type FeedStore interface {
	ChannelsList(ctx context.Context) ([]store.ChannelRow, error)
	ChannelStats(ctx context.Context) ([]store.ChannelStats, error)
	ChannelReadAs(ctx context.Context, key store.ChannelCursorKey, fromCursor string, limit int) ([]store.ChannelMessage, string, error)
	ChannelAckAs(ctx context.Context, key store.ChannelCursorKey, cursor string) error
	ChannelCommittedCursorAs(ctx context.Context, key store.ChannelCursorKey) (string, error)
	ChannelActiveScopeIDs(ctx context.Context, tenantID, channel string, scope store.MemoryScope, after time.Time, afterScopeID string, limit int) ([]string, error)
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
	// StreamsPerPass bounds the users of one user-scope channel handled in
	// a pass: up to this many streams listed as new, and up to this many
	// left over from earlier passes (a full batch, or a full queue), taken
	// in turn so one busy user does not starve the others. Default 100.
	StreamsPerPass int
	// Slack is how far before its watermark a user-scope channel is listed
	// again, to cover a message whose visible_at was stamped before its
	// transaction committed (postgres NOW() is the transaction's start) or
	// by a replica whose clock is behind. A stream listed twice is read
	// from its own cursor, so this costs reads, never a duplicate.
	// Default 1 minute.
	Slack time.Duration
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
	// users holds, per user-scope stream set, where listing its users is
	// (RFC HX P4b). Touched by Pass only.
	users map[string]*userStreams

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
	if cfg.StreamsPerPass <= 0 {
		cfg.StreamsPerPass = 100
	}
	if cfg.Slack <= 0 {
		cfg.Slack = time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &ChannelFeed{cfg: cfg, since: map[string]time.Time{}, users: map[string]*userStreams{}}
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
// the webhooks its definition names. For a user-scope channel it is the set
// of every user's stream in that tenant, listed as they get messages.
type feedStream struct {
	tenant   string
	channel  string
	scope    store.MemoryScope
	webhooks []config.ChannelWebhook
	// owner names the definition the binding is on, for since: "static",
	// or the runtime row's tenant. ownerTenant is that definition's tenant:
	// "" (the operator) for a config channel.
	owner       string
	ownerTenant string
}

// userStreams is where listing one user-scope stream set's users is: the
// watermark it lists from, the page it is on, and the streams with work
// left over from earlier passes.
type userStreams struct {
	wm, cycleStart time.Time
	after          string
	pending        []string
}

// Pass forwards one batch per bound (stream, webhook). It reports whether
// more may be waiting now (a full batch was handled, or a list of a
// channel's users is part way through), so Run goes again at once. Exported
// for tests and for a caller that drives the feed itself. Not safe for
// concurrent use: one feed makes one pass at a time.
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
	liveUsers := map[string]bool{}
	more := false
	for _, st := range streams {
		if st.scope == store.MemoryScopeUser {
			gk := st.owner + "\x00" + st.tenant + "\x00" + st.channel
			liveUsers[gk] = true
			sinces := make(map[string]time.Time, len(st.webhooks))
			ok := true
			for _, w := range st.webhooks {
				k := st.owner + "\x00" + st.channel + "\x00" + w.Name
				live[k] = true
				since, err := f.userSince(ctx, k, st, w, now)
				if err != nil {
					ok = false
					if ctx.Err() == nil {
						f.cfg.Logger.WarnContext(ctx, "channel webhooks: reading where a binding starts failed", "tenant", st.ownerTenant, "channel", st.channel, "webhook", w.Name, "err", err)
					}
					break
				}
				sinces[w.Name] = since
			}
			if ok && f.forwardUsers(ctx, gk, st, sinces) {
				more = true
			}
			continue
		}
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
			if full, _ := f.forward(ctx, st, "", w, since); full {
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
	for k := range f.users {
		if !liveUsers[k] {
			delete(f.users, k)
		}
	}
	return more
}

// userAnchor is the cursor row that holds where a user-scope binding starts:
// the binding's own key, on the definition's tenant, with no user (scope_id
// "" — a user stream always has one). It is the same subscriber as the
// binding's per-user cursors, so deleting the subscriber (an unbind) or the
// channel removes it with them.
func userAnchor(st feedStream, w config.ChannelWebhook) store.ChannelCursorKey {
	return store.ChannelCursorKey{TenantID: st.ownerTenant, Channel: st.channel, Scope: store.MemoryScopeUser,
		Subscriber: ChannelSubscriber(st.ownerTenant, st.channel, w.Name)}
}

// userSince is when a user-scope binding was first seen, by any replica,
// durably: every user's stream starts there, so a user whose first message
// comes after the binding gets all of it, and a restart neither replays nor
// skips. The first replica to see the binding writes it; everyone reads back
// what is stored.
func (f *ChannelFeed) userSince(ctx context.Context, k string, st feedStream, w config.ChannelWebhook, now time.Time) (time.Time, error) {
	f.mu.Lock()
	since, ok := f.since[k]
	f.mu.Unlock()
	if ok {
		return since, nil
	}
	key := userAnchor(st, w)
	cur, err := f.cfg.Store.ChannelCommittedCursorAs(ctx, key)
	if err != nil {
		return time.Time{}, err
	}
	if cur == "" {
		err := f.cfg.Store.ChannelAckAs(ctx, key, store.EncodeChannelCursor(now, zeroMsgID))
		if err != nil && !errors.Is(err, store.ErrChannelCursorRegression) {
			return time.Time{}, err
		}
		if cur, err = f.cfg.Store.ChannelCommittedCursorAs(ctx, key); err != nil {
			return time.Time{}, err
		}
	}
	since, _, _, err = store.DecodeChannelCursor(cur)
	if err != nil {
		return time.Time{}, err
	}
	f.mu.Lock()
	f.since[k] = since
	f.mu.Unlock()
	return since, nil
}

// forwardUsers handles one pass of a user-scope stream set: the streams
// left over from earlier passes, in turn, and the streams listed with a
// message newer than the watermark, each up to StreamsPerPass, one batch
// per webhook per stream.
func (f *ChannelFeed) forwardUsers(ctx context.Context, gk string, st feedStream, sinces map[string]time.Time) bool {
	g := f.users[gk]
	if g == nil {
		g = &userStreams{}
		for _, since := range sinces {
			if g.wm.IsZero() || since.Before(g.wm) {
				g.wm = since
			}
		}
		f.users[gk] = g
	}
	take := min(len(g.pending), f.cfg.StreamsPerPass)
	order := append([]string(nil), g.pending[:take]...)
	rest := g.pending[take:]

	if g.after == "" {
		g.cycleStart = f.cfg.Now()
	}
	ids, err := f.cfg.Store.ChannelActiveScopeIDs(ctx, st.tenant, st.channel, store.MemoryScopeUser, g.wm.Add(-f.cfg.Slack), g.after, f.cfg.StreamsPerPass)
	switch {
	case err != nil:
		if ctx.Err() == nil {
			f.cfg.Logger.WarnContext(ctx, "channel webhooks: listing a channel's users failed", "tenant", st.tenant, "channel", st.channel, "err", err)
		}
	case len(ids) == f.cfg.StreamsPerPass:
		g.after = ids[len(ids)-1] // the rest on the next pass
	default:
		g.after, g.wm = "", g.cycleStart
	}
	seen := make(map[string]bool, len(order)+len(ids))
	for _, id := range order {
		seen[id] = true
	}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			order = append(order, id)
		}
	}
	var pending []string
	for _, id := range rest {
		if !seen[id] {
			pending = append(pending, id)
		}
	}
	more := g.after != ""
	for _, id := range order {
		if ctx.Err() != nil {
			return false
		}
		again := false
		for _, w := range st.webhooks {
			full, retry := f.forward(ctx, st, id, w, sinces[w.Name])
			more = more || full
			again = again || full || retry
		}
		if again {
			pending = append(pending, id) // after the ones still waiting: in turn
		}
	}
	g.pending = pending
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
	var perTenant []string
	for name, ch := range static {
		if len(ch.Webhooks) == 0 {
			continue
		}
		switch store.MemoryScope(ch.Scope) {
		case store.MemoryScopeGlobal:
			out = append(out, feedStream{tenant: store.ChannelOperatorTenant, channel: name, scope: store.MemoryScopeGlobal, webhooks: ch.Webhooks, owner: "static"})
		case store.MemoryScopeTenant, store.MemoryScopeUser:
			perTenant = append(perTenant, name)
		}
	}
	if len(perTenant) > 0 {
		tenantsOf, err := f.channelTenants(ctx)
		if err != nil {
			return nil, err
		}
		for _, name := range perTenant {
			ch := static[name]
			for _, t := range append([]string{store.ChannelOperatorTenant}, tenantsOf[name]...) {
				out = append(out, feedStream{tenant: t, channel: name, scope: store.MemoryScope(ch.Scope), webhooks: ch.Webhooks, owner: "static"})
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
		case scope == store.MemoryScopeTenant, scope == store.MemoryScopeUser,
			scope == store.MemoryScopeGlobal && r.TenantID == store.ChannelOperatorTenant:
			out = append(out, feedStream{tenant: r.TenantID, channel: r.Name, scope: scope, webhooks: ws, owner: "runtime:" + r.TenantID, ownerTenant: r.TenantID})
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

// streamUser is the user a stream's messages are delivered for: the scope id
// of a user-scope stream, except the runtime's own _system user, which is no
// user (its stream resolves at tenant level); "" for every other scope.
func streamUser(scope store.MemoryScope, scopeID string) string {
	if scope != store.MemoryScopeUser || scopeID == channels.SystemPublisherUserID {
		return ""
	}
	return scopeID
}

// forward handles one batch of one stream (scopeID "" except on a
// user-scope channel) for one webhook. full reports that the batch was full
// and wholly handled; retry that work was left for a later pass (the store
// failed, or the tenant's queue was full).
func (f *ChannelFeed) forward(ctx context.Context, st feedStream, scopeID string, w config.ChannelWebhook, since time.Time) (full, retry bool) {
	key := store.ChannelCursorKey{TenantID: st.tenant, Channel: st.channel, Scope: st.scope, ScopeID: scopeID, Subscriber: ChannelSubscriber(st.tenant, st.channel, w.Name)}
	user := streamUser(st.scope, scopeID)
	log := f.cfg.Logger.With("tenant", st.tenant, "channel", st.channel, "webhook", w.Name, "user", user)
	committed, err := f.cfg.Store.ChannelCommittedCursorAs(ctx, key)
	if err != nil {
		log.WarnContext(ctx, "channel webhooks: reading the cursor failed", "err", err)
		return false, true
	}
	from := committed
	if from == "" {
		from = store.EncodeChannelCursor(since, zeroMsgID)
	}
	msgs, _, err := f.cfg.Store.ChannelReadAs(ctx, key, from, f.cfg.Batch)
	if err != nil {
		log.WarnContext(ctx, "channel webhooks: reading the channel failed", "err", err)
		return false, true
	}
	if len(msgs) == 0 {
		if committed == "" && st.scope != store.MemoryScopeUser {
			// Persist where a new binding starts, so a restart before its
			// first message does not move the start later. (A user-scope
			// binding's start is its anchor row; see userSince.)
			f.ack(ctx, log, key, from)
		}
		return false, false
	}

	row, why, retry := f.resolve(ctx, st.tenant, user, w)
	if retry {
		f.deferred.Add(1)
		return false, true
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
		id := ChannelDeliveryID(st.tenant, st.channel, st.scope, scopeID, m.ID, w.Name)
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
			f.refuse(st.tenant, user, w.Name, row, id, reason)
			handled++
			continue
		}
		now := f.cfg.Now()
		d := store.OutboundDelivery{
			// UserID is the stream's user, so subject erasure, which
			// deletes a user's deliveries, takes these with them.
			DeliveryID: id, TenantID: st.tenant, UserID: user,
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
			retry = true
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
	return handled == len(msgs) && len(msgs) == f.cfg.Batch, retry
}

// resolve finds the definition a binding names for one stream: at the
// stream's user's level first, then the tenant's, for a user's stream; at
// tenant level only for any other (a tenant- or global-scope stream has no
// user, and a user's own webhook must never receive a tenant's messages).
// why is set when it cannot be used (recorded per message); retry when the
// store failed (nothing is acknowledged, the batch is read again later).
func (f *ChannelFeed) resolve(ctx context.Context, tenant, user string, w config.ChannelWebhook) (store.OutboundWebhookDefRow, string, bool) {
	row, err := f.cfg.Store.OutboundWebhookDefResolve(ctx, tenant, user, w.Name)
	var nf *store.ErrNotFound
	switch {
	case errors.As(err, &nf):
		if user != "" {
			return row, fmt.Sprintf("outbound webhook %q is defined neither for this user nor at tenant level (or is retired)", w.Name), false
		}
		return row, fmt.Sprintf("outbound webhook %q is not defined at tenant level (or is retired)", w.Name), false
	case err != nil:
		if ctx.Err() == nil {
			f.cfg.Logger.WarnContext(ctx, "channel webhooks: resolving a webhook failed", "tenant", tenant, "webhook", w.Name, "err", err)
		}
		return row, "", true
	}
	// The store matched the tenant and level in its query; this is the
	// floor under it. A definition of another tenant, or of a user other
	// than the stream's, would send the message (and sign it with a
	// credential) where its owner never chose.
	if row.TenantID != tenant || !(row.Scope == store.OutboundWebhookScopeTenant && row.ScopeID == "" ||
		user != "" && row.Scope == store.OutboundWebhookScopeUser && row.ScopeID == user) {
		f.cfg.Logger.ErrorContext(ctx, "channel webhooks: a webhook resolved outside the stream's tenant or user; refused", "tenant", tenant, "webhook", w.Name, "def_id", row.DefID)
		return store.OutboundWebhookDefRow{}, fmt.Sprintf("outbound webhook %q did not resolve in this stream's tenant and user", w.Name), false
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
func (f *ChannelFeed) refuse(tenant, user, webhook string, row store.OutboundWebhookDefRow, deliveryID, reason string) {
	f.refused.Add(1)
	if f.cfg.Audit == nil {
		return
	}
	level := row.Scope
	if level == "" {
		level = store.OutboundWebhookScopeTenant
	}
	f.cfg.Audit(Line{
		TenantID: tenant, UserID: user, Webhook: webhook, Level: level, DefID: row.DefID,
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
