// connector_impl_channels.go — Connector method bodies for the v0.9.x
// Channel CRUD surface (publish / subscribe / peek / ack). Mirror of
// connector_impl_n8n.go's pattern: HTTP handlers are thin REST wrappers,
// the real business logic lives here so MCP / gRPC / future transports
// dispatch through the SAME code as the HTTP path.
//
// The four ops call the same store + bus helpers as the in-band
// `Channel` tool (internal/tools/builtin/channel.go) so wire callers
// see identical semantics to agents: same cursor advancement, same
// long-poll behaviour, same monotonic-cursor invariant.
package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// channelFanCap bounds the fan-in (await) / fan-out (broadcast) width on
// the wire surface — same cap as the in-band Channel tool's maxFanChannels.
const channelFanCap = 32

// maxChannelReleaseCount bounds one release — the wire twin of the in-band
// tool's builtin.maxReleaseCount. Kept in step by
// TestChannelRelease_WireAndToolCapsAgree in channels_hold_test.go: two caps
// that drift mean the same request is accepted on one surface and refused on
// the other.
const maxChannelReleaseCount = 1000

// resolveChannelScope maps the wire-string `scope` to the store enum
// and validates `scope_id` shape. Channel CRUD only supports global +
// user; agent scope isn't reachable from an HTTP boundary (the agent
// is not present). Returns ErrChannelScopeInvalid for any other value.
//
// A user-scoped channel is that user's own data: a member (auth.OwnRowsOnly,
// isolated or not) reaches only its own subject's, as the per-user HTTP routes
// and the gRPC channel RPCs already hold it. Another user's reads as a channel
// that is not declared, so the refusal is no existence oracle. A tenant
// operator reaches every user's channel of its tenant (the store confines the
// tenant), an admin every tenant's.
func resolveChannelScope(ctx context.Context, scopeStr, scopeID string) (store.MemoryScope, string, error) {
	switch scopeStr {
	case "global", "":
		return store.MemoryScopeGlobal, "", nil
	case "user":
		if scopeID == "" {
			return "", "", fmt.Errorf("%w: scope=user requires scope_id", connector.ErrChannelScopeInvalid)
		}
		if p, ok := auth.PrincipalFromContext(ctx); !auth.UserChannelAllowed(p, ok, scopeID) {
			return "", "", fmt.Errorf("%w: no such channel", connector.ErrChannelNotDeclared)
		}
		return store.MemoryScopeUser, scopeID, nil
	case "tenant":
		// Tenant-scoped: shared across the whole tenant (scope_id ""),
		// isolated from other tenants by the store's tenant_id column.
		return store.MemoryScopeTenant, "", nil
	default:
		return "", "", fmt.Errorf("%w: got %q", connector.ErrChannelScopeInvalid, scopeStr)
	}
}

// requireChannelDeclared resolves `name` against the yaml `cfg.Channels`
// block first, then the runtime channel store. F29: a channel declared at
// runtime (POST /v1/_channels) must be publishable/subscribable like a yaml
// channel — without the store fallback the admin publish/subscribe routes
// 404'd `channel_not_declared` for a perfectly valid runtime channel.
// Returns ErrChannelNotDeclared only when NEITHER source has it. Mirrors the
// in-band tool's allowlist check (channel.go:resolveChannel) and the per-run
// channelPolicyForAgent merge, at the wire boundary.
func (s *Server) requireChannelDeclared(ctx context.Context, name string) (channelDef, error) {
	if def, ok := s.cfg().Channels[name]; ok {
		return channelDef{
			MaxMessages: def.MaxMessages,
			DefaultTTL:  def.DefaultTTL,
		}, nil
	}
	if s.store != nil {
		// exp7 I5: point lookup (not an O(N) ChannelsList scan on every
		// publish/subscribe/peek/ack), and propagate a genuine store fault
		// instead of swallowing it — the old `if err == nil` masked any
		// transient error as a spurious channel_not_declared denial.
		row, err := s.store.ChannelGet(ctx, tenantFromCtx(ctx), name)
		switch {
		case err == nil:
			return channelDef{
				MaxMessages: row.MaxMessages,
				DefaultTTL:  row.DefaultTTL,
			}, nil
		case isNotFound(err):
			// fall through to the not-declared signal below
		default:
			return channelDef{}, fmt.Errorf("channel lookup %q: %w", name, err)
		}
	}
	return channelDef{}, fmt.Errorf("%w: %q", connector.ErrChannelNotDeclared, name)
}

// channelDef captures only the fields the Connector methods need —
// keeps this file free of the config package's wider surface.
type channelDef struct {
	MaxMessages int
	DefaultTTL  int
}

// PublishChannel publishes a message to a declared channel. Delegates
// to the wired SystemPublisher (the same writer the in-band Channel
// tool uses), so deferred-publish scheduling + Bus.Notify wake-up of
// long-poll subscribers are identical to the agent path.
func (s *Server) PublishChannel(ctx context.Context, req connector.ChannelPublishRequest) (connector.ChannelPublishResult, error) {
	if err := s.connectorAsk(ctx, *channelQuestion("publish", req.Channel)); err != nil {
		return connector.ChannelPublishResult{}, err
	}
	if s.systemPublisher == nil {
		return connector.ChannelPublishResult{}, connector.ErrSystemPublisherUnwired
	}
	if req.Channel == "" {
		return connector.ChannelPublishResult{}, fmt.Errorf("publish: missing required field: channel")
	}
	if len(req.Payload) == 0 || string(req.Payload) == "null" {
		return connector.ChannelPublishResult{}, fmt.Errorf("publish: missing required field: payload")
	}
	if !json.Valid(req.Payload) {
		return connector.ChannelPublishResult{}, fmt.Errorf("publish: payload is not valid JSON")
	}
	if cap := builtin.ChannelMaxValueBytes; len(req.Payload) > cap {
		return connector.ChannelPublishResult{}, fmt.Errorf("publish: payload (%d bytes) exceeds max %d", len(req.Payload), cap)
	}

	def, err := s.requireChannelDeclared(ctx, req.Channel)
	if err != nil {
		return connector.ChannelPublishResult{}, err
	}

	scope, scopeID, err := resolveChannelScope(ctx, req.Scope, req.ScopeID)
	if err != nil {
		return connector.ChannelPublishResult{}, err
	}

	var deliverAt time.Time
	if req.DeliverAt != "" {
		parsed, err := time.Parse(time.RFC3339, req.DeliverAt)
		if err != nil {
			return connector.ChannelPublishResult{}, fmt.Errorf("publish: invalid deliver_at %q: %w", req.DeliverAt, err)
		}
		deliverAt = parsed
	}
	// Recorded under the caller who published (H-N2), never the user it is
	// addressed to: a listening run's trusted line names this publisher.
	publishedBy := externalPublisher(ctx)

	// RFC N: the owning tenant is derived from the authenticated principal,
	// never from the request body or scope_id.
	tenantID := s.channelWriterTenant(ctx, scope, req.Channel)
	res, err := s.writeChannel(ctx, channels.WriteRequest{
		Channel: req.Channel, TenantID: tenantID, Scope: scope, ScopeID: scopeID,
		Payload: req.Payload, DeliverAt: deliverAt, PublishedBy: publishedBy,
		MaxMessages: def.MaxMessages, ExpiresAt: ttlExpiry(def.DefaultTTL),
	})
	if err != nil {
		return connector.ChannelPublishResult{}, fmt.Errorf("publish: %w", err)
	}
	msg := res.Message
	out := connector.ChannelPublishResult{
		MsgID:         msg.ID,
		Channel:       req.Channel,
		CreatedAt:     msg.PublishedAt.UTC().Format(time.RFC3339Nano),
		Held:          res.Held,
		AwaitingHooks: res.AwaitingHooks,
		DroppedOldest: res.Dropped,
		SubjectKnown:  s.channelSubjectKnown(ctx, scope, scopeID),
	}
	// A held or hook-held message's reserved instant is an implementation
	// marker, not a promise about when it is coming: the flags say that.
	if res.Deferred {
		out.VisibleAt = msg.VisibleAt.UTC().Format(time.RFC3339Nano)
	}
	return out, nil
}

// channelSubjectKnown is a publish answer's subject_known: false when a
// user-scoped message is addressed to a user the caller's tenant has no record
// of, nil (said nothing) otherwise. The caller itself is never unknown, open
// mode has no user records to look in, and a lookup that failed proves nothing
// and must not fail a message already accepted.
func (s *Server) channelSubjectKnown(ctx context.Context, scope store.MemoryScope, scopeID string) *bool {
	p, ok := auth.PrincipalFromContext(ctx)
	if scope != store.MemoryScopeUser || !ok || s.store == nil || scopeID == p.Subject {
		return nil
	}
	if _, err := s.store.UserGet(ctx, tenantFromCtx(ctx), scopeID); !isNotFound(err) {
		return nil
	}
	known := false
	return &known
}

// The publisher ids of an external publish that no subject names (H-N2):
// the legacy LOOMCYCLE_AUTH_TOKEN is the operator, and so is open mode, which
// has no sign-in at all.
const (
	publisherAdmin    = "_admin"
	publisherOperator = "_operator"
)

// externalPublisher is who a publish over HTTP, gRPC or MCP is recorded as:
// the authenticated caller's subject; _admin for the legacy token; _operator
// with no principal (open mode). A subject that is itself one of the
// runtime's publisher ids (a minted subject may be "_system") is recorded
// as "principal:<subject>", so it cannot read as the runtime or the operator.
func externalPublisher(ctx context.Context) string {
	p, ok := auth.PrincipalFromContext(ctx)
	switch {
	case !ok:
		return publisherOperator
	case p.Legacy || p.Subject == "":
		return publisherAdmin
	case strings.HasPrefix(p.Subject, "_"):
		return "principal:" + p.Subject
	}
	return p.Subject
}

// channelWriterTenant is the keyspace a caller's write to a channel lands in.
// A global channel is split by tenant over a shared operator layer (see
// store.ChannelReadTenants). An admin's write to a channel the operator
// declared (yaml) goes into that shared layer, which every tenant reads — the
// operator's broadcast. Anyone else's, and an admin's to a runtime channel
// (which belongs to the tenant that created it, where its definition
// resolves), goes into the caller's own tenant's layer.
func (s *Server) channelWriterTenant(ctx context.Context, scope store.MemoryScope, channel string) string {
	if scope == store.MemoryScopeGlobal {
		if _, operators := s.cfg().Channels[channel]; operators {
			if p, ok := auth.PrincipalFromContext(ctx); ok && auth.HasScope(p.Scopes, auth.ScopeAdmin) {
				return store.ChannelOperatorTenant
			}
		}
	}
	return tenantFromCtx(ctx)
}

// ttlExpiry is a channel's default TTL applied from now; zero = no expiry.
func ttlExpiry(defaultTTLSeconds int) time.Time {
	if defaultTTLSeconds <= 0 {
		return time.Time{}
	}
	return time.Now().Add(time.Duration(defaultTTLSeconds) * time.Second)
}

// writeChannel writes one message through the channel writer, reporting what
// it did. The system publisher is the writer everywhere it is wired; one that
// is not (a test double) is written through its Publish, and what it did is
// read back from the message.
func (s *Server) writeChannel(ctx context.Context, req channels.WriteRequest) (channels.WriteResult, error) {
	if w, ok := s.systemPublisher.(channels.Writer); ok {
		return w.Write(ctx, req)
	}
	ttl := 0
	if !req.ExpiresAt.IsZero() {
		ttl = int(time.Until(req.ExpiresAt).Seconds())
	}
	msg, err := s.systemPublisher.Publish(ctx, req.Channel, req.TenantID, req.Scope, req.ScopeID,
		req.Payload, req.DeliverAt, req.PublishedBy, req.MaxMessages, ttl)
	if err != nil {
		return channels.WriteResult{}, err
	}
	return channels.WriteResult{
		Message:       msg,
		Held:          store.IsChannelHeld(msg.VisibleAt),
		AwaitingHooks: store.IsChannelHookHeld(msg.VisibleAt),
		Deferred:      !store.IsChannelReservedVisibleAt(msg.VisibleAt) && msg.VisibleAt.After(msg.PublishedAt),
	}, nil
}

// ReleaseChannel implements the operator half of the hold breakpoint: hand
// the oldest Count held messages to subscribers and wake the long-poll bus,
// exactly as the publish would have done had the channel not been held.
//
// Deliberately NOT gated on the channel being declared hold: — a channel
// switched back to delivering can still have messages held from before, and
// refusing to release them would strand the queue with no way out but a
// purge.
func (s *Server) ReleaseChannel(ctx context.Context, req connector.ChannelReleaseRequest) (connector.ChannelReleaseResult, error) {
	if req.Channel == "" {
		return connector.ChannelReleaseResult{}, fmt.Errorf("release: missing required field: channel")
	}
	if req.Count > maxChannelReleaseCount {
		return connector.ChannelReleaseResult{}, fmt.Errorf("release: count %d exceeds max %d", req.Count, maxChannelReleaseCount)
	}
	if _, err := s.requireChannelDeclared(ctx, req.Channel); err != nil {
		return connector.ChannelReleaseResult{}, err
	}
	scope, scopeID, err := resolveChannelScope(ctx, req.Scope, req.ScopeID)
	if err != nil {
		return connector.ChannelReleaseResult{}, err
	}
	if s.store == nil {
		return connector.ChannelReleaseResult{}, fmt.Errorf("release: no store configured")
	}
	count := req.Count
	if count <= 0 {
		count = 1
	}
	// A release decides what the releaser's own layer delivers: an admin's,
	// on a global channel, is the operator layer — and its own tenant's, which
	// holds what its runs published.
	layers := []string{s.channelWriterTenant(ctx, scope, req.Channel)}
	if own := tenantFromCtx(ctx); own != layers[0] {
		layers = append(layers, own)
	}
	var released []string
	stillHeld := 0
	for _, t := range layers {
		ids, held, err := s.store.ChannelRelease(ctx, t, req.Channel, scope, scopeID, count-len(released))
		if err != nil {
			return connector.ChannelReleaseResult{}, fmt.Errorf("release: %w", err)
		}
		released = append(released, ids...)
		stillHeld += held
		if len(released) >= count {
			break
		}
	}
	if released == nil {
		released = []string{}
	}
	if len(released) > 0 && s.channelBus != nil {
		s.channelBus.Notify(req.Channel)
	}
	return connector.ChannelReleaseResult{
		Channel:       req.Channel,
		Released:      released,
		ReleasedCount: len(released),
		StillHeld:     stillHeld,
	}, nil
}

// SubscribeChannel reads the next batch of messages, optionally waiting
// up to WaitMS for new publishes. Auto-commits the cursor on a
// non-empty batch (at-most-once shape — mirrors the in-band tool). For
// at-least-once semantics, callers PeekChannel + AckChannel explicitly
// once processing is durable.
func (s *Server) SubscribeChannel(ctx context.Context, req connector.ChannelSubscribeRequest) (connector.ChannelSubscribeResult, error) {
	if err := s.connectorAsk(ctx, *channelQuestion("subscribe", req.Channel)); err != nil {
		return connector.ChannelSubscribeResult{}, err
	}
	if req.Channel == "" {
		return connector.ChannelSubscribeResult{}, fmt.Errorf("subscribe: missing required field: channel")
	}
	if _, err := s.requireChannelDeclared(ctx, req.Channel); err != nil {
		return connector.ChannelSubscribeResult{}, err
	}
	scope, scopeID, err := resolveChannelScope(ctx, req.Scope, req.ScopeID)
	if err != nil {
		return connector.ChannelSubscribeResult{}, err
	}

	limit := req.MaxMessages
	if limit <= 0 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}

	// RFC N: capture the principal's tenant once so the long-poll read
	// closure below uses the same authoritative value on the re-read.
	tenantID := tenantFromCtx(ctx)

	from := req.FromCursor
	if from == "" {
		committed, err := s.store.ChannelCommittedCursor(ctx, tenantID, req.Channel, scope, scopeID)
		if err != nil {
			return connector.ChannelSubscribeResult{}, fmt.Errorf("subscribe: read committed cursor: %w", err)
		}
		from = committed
	}

	read := func() ([]store.ChannelMessage, string, error) {
		return s.store.ChannelSubscribe(ctx, tenantID, req.Channel, scope, scopeID, from, limit)
	}
	// Long-poll if empty AND caller requested it. The waker is registered
	// BEFORE the first read, as the Channel tool does: a publish landing
	// between an empty read and a later registration would notify nobody,
	// and the subscriber would wait out the whole long-poll with data
	// present (code review 2026-11-29, H-4). The bus's wake signals "new
	// data present"; re-query to fetch the actual rows.
	cap := s.cfg().Env.ChannelsLongPollCapMS
	var waker chan struct{}
	if s.channelBus != nil && req.WaitMS > 0 && cap > 0 {
		waker = s.channelBus.Register(req.Channel)
		defer s.channelBus.Unregister(req.Channel, waker)
	}
	msgs, next, err := read()
	if err != nil {
		return connector.ChannelSubscribeResult{}, fmt.Errorf("subscribe: %w", err)
	}
	if len(msgs) == 0 && waker != nil {
		wait := req.WaitMS
		if wait > cap {
			wait = cap
		}
		t := time.NewTimer(time.Duration(wait) * time.Millisecond)
		defer t.Stop()
		select {
		case <-waker:
			msgs, next, err = read()
			if err != nil {
				return connector.ChannelSubscribeResult{}, fmt.Errorf("subscribe (after wait): %w", err)
			}
		case <-t.C:
		case <-ctx.Done():
		}
	}

	out := connector.ChannelSubscribeResult{
		Channel:    req.Channel,
		Messages:   make([]connector.ChannelMessage, 0, len(msgs)),
		NextCursor: next,
	}
	for _, m := range msgs {
		out.Messages = append(out.Messages, connector.ChannelMessage{
			ID:          m.ID,
			Value:       m.Payload,
			PublishedAt: m.PublishedAt.UTC().Format(time.RFC3339Nano),
		})
	}

	// Auto-commit on a non-empty batch. A failure to commit does not
	// withhold the batch: the caller receives it again on its next
	// subscribe, so the operator is told why. A regression is not one: a
	// later cursor is already committed (the caller read from an older
	// FromCursor, or another reader got ahead).
	if next != "" && len(msgs) > 0 {
		if err := s.store.ChannelAck(ctx, tenantID, req.Channel, scope, scopeID, next); err != nil && !errors.Is(err, store.ErrChannelCursorRegression) {
			slog.WarnContext(ctx, "channel: subscribe auto-ack failed (next double-delivery expected)",
				"channel", store.TeamChannelDisplayName(req.Channel), "tenant", tenantID, "scope", scope, "scope_id", scopeID, "err", err)
		}
	}
	return out, nil
}

// PeekChannel is a non-destructive read — never advances the committed
// cursor. Defaults to "cur_0" (the beginning) when FromCursor is empty,
// so a fresh-bearer caller can replay a channel's full history without
// disturbing any subscriber's progress.
func (s *Server) PeekChannel(ctx context.Context, req connector.ChannelPeekRequest) (connector.ChannelPeekResult, error) {
	if err := s.connectorAsk(ctx, *channelQuestion("peek", req.Channel)); err != nil {
		return connector.ChannelPeekResult{}, err
	}
	if req.Channel == "" {
		return connector.ChannelPeekResult{}, fmt.Errorf("peek: missing required field: channel")
	}
	if _, err := s.requireChannelDeclared(ctx, req.Channel); err != nil {
		return connector.ChannelPeekResult{}, err
	}
	scope, scopeID, err := resolveChannelScope(ctx, req.Scope, req.ScopeID)
	if err != nil {
		return connector.ChannelPeekResult{}, err
	}

	limit := req.MaxMessages
	if limit <= 0 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}

	tenantID := tenantFromCtx(ctx) // RFC N: authoritative principal tenant
	msgs, err := s.store.ChannelPeek(ctx, tenantID, req.Channel, scope, scopeID, req.FromCursor, limit)
	if err != nil {
		return connector.ChannelPeekResult{}, fmt.Errorf("peek: %w", err)
	}

	out := connector.ChannelPeekResult{
		Channel:    req.Channel,
		Messages:   make([]connector.ChannelMessage, 0, len(msgs)),
		NextCursor: store.ChannelPeekNextCursor(msgs, req.FromCursor),
	}
	for _, m := range msgs {
		out.Messages = append(out.Messages, connector.ChannelMessage{
			ID:          m.ID,
			Value:       m.Payload,
			PublishedAt: m.PublishedAt.UTC().Format(time.RFC3339Nano),
		})
	}
	return out, nil
}

// AckChannel advances the committed cursor for a (channel, scope,
// scope_id) tuple. Returns ErrChannelCursorRegression (at the
// connector boundary; mirror of store.ErrChannelCursorRegression) if
// Cursor is older than the committed value — the monotonic-cursor
// invariant is the same on the wire as in the tool.
func (s *Server) AckChannel(ctx context.Context, req connector.ChannelAckRequest) (connector.ChannelAckResult, error) {
	if err := s.connectorAsk(ctx, *channelQuestion("ack", req.Channel)); err != nil {
		return connector.ChannelAckResult{}, err
	}
	if req.Channel == "" {
		return connector.ChannelAckResult{}, fmt.Errorf("ack: missing required field: channel")
	}
	if req.Cursor == "" {
		return connector.ChannelAckResult{}, fmt.Errorf("ack: missing required field: cursor")
	}
	if _, err := s.requireChannelDeclared(ctx, req.Channel); err != nil {
		return connector.ChannelAckResult{}, err
	}
	scope, scopeID, err := resolveChannelScope(ctx, req.Scope, req.ScopeID)
	if err != nil {
		return connector.ChannelAckResult{}, err
	}

	if err := s.store.ChannelAck(ctx, tenantFromCtx(ctx), req.Channel, scope, scopeID, req.Cursor); err != nil {
		if errors.Is(err, store.ErrChannelCursorRegression) {
			return connector.ChannelAckResult{}, connector.ErrChannelCursorRegression
		}
		return connector.ChannelAckResult{}, fmt.Errorf("ack: %w", err)
	}
	return connector.ChannelAckResult{OK: true}, nil
}

// BroadcastChannels publishes one payload to a SET of channels — the
// wire-surface twin of the in-band Channel.broadcast op. Atomic at the
// declare/scope pre-flight: every channel is checked before ANY write, so
// one undeclared/invalid channel refuses the whole op (no partial
// broadcast). Per-channel storage errors after that are reported in that
// channel's result while the successful publishes stand. Goes through the
// SAME systemPublisher as PublishChannel, so deferred-publish scheduling +
// Bus wake-up of waiting subscribers (or awaiters) are identical.
func (s *Server) BroadcastChannels(ctx context.Context, req connector.ChannelBroadcastRequest) (connector.ChannelBroadcastResult, error) {
	if err := s.askChannels(ctx, "broadcast", req.Channels); err != nil {
		return connector.ChannelBroadcastResult{}, err
	}
	if s.systemPublisher == nil {
		return connector.ChannelBroadcastResult{}, connector.ErrSystemPublisherUnwired
	}
	if len(req.Channels) == 0 {
		return connector.ChannelBroadcastResult{}, fmt.Errorf("broadcast: missing required field: channels")
	}
	if len(req.Channels) > channelFanCap {
		return connector.ChannelBroadcastResult{}, fmt.Errorf("broadcast: too many channels (%d > max %d)", len(req.Channels), channelFanCap)
	}
	if len(req.Payload) == 0 || string(req.Payload) == "null" {
		return connector.ChannelBroadcastResult{}, fmt.Errorf("broadcast: missing required field: payload")
	}
	if !json.Valid(req.Payload) {
		return connector.ChannelBroadcastResult{}, fmt.Errorf("broadcast: payload is not valid JSON")
	}
	if cap := builtin.ChannelMaxValueBytes; len(req.Payload) > cap {
		return connector.ChannelBroadcastResult{}, fmt.Errorf("broadcast: payload (%d bytes) exceeds max %d", len(req.Payload), cap)
	}
	scope, scopeID, err := resolveChannelScope(ctx, req.Scope, req.ScopeID)
	if err != nil {
		return connector.ChannelBroadcastResult{}, err
	}
	var deliverAt time.Time
	if req.DeliverAt != "" {
		parsed, perr := time.Parse(time.RFC3339, req.DeliverAt)
		if perr != nil {
			return connector.ChannelBroadcastResult{}, fmt.Errorf("broadcast: invalid deliver_at %q: %w", req.DeliverAt, perr)
		}
		deliverAt = parsed
	}

	// Pre-flight: declare-check every (deduped) channel BEFORE any write.
	type target struct {
		name string
		def  channelDef
	}
	seen := make(map[string]bool, len(req.Channels))
	targets := make([]target, 0, len(req.Channels))
	for _, name := range req.Channels {
		if seen[name] {
			continue
		}
		seen[name] = true
		def, derr := s.requireChannelDeclared(ctx, name)
		if derr != nil {
			return connector.ChannelBroadcastResult{}, derr
		}
		targets = append(targets, target{name, def})
	}

	publishedBy := externalPublisher(ctx) // the caller, as for a publish (H-N2)
	out := connector.ChannelBroadcastResult{
		Results:      make([]connector.ChannelBroadcastEntry, 0, len(targets)),
		SubjectKnown: s.channelSubjectKnown(ctx, scope, scopeID),
	}
	for _, t := range targets {
		res, perr := s.writeChannel(ctx, channels.WriteRequest{
			// RFC N: the tenant is the authoritative principal's.
			Channel: t.name, TenantID: s.channelWriterTenant(ctx, scope, t.name), Scope: scope, ScopeID: scopeID,
			Payload: req.Payload, DeliverAt: deliverAt, PublishedBy: publishedBy,
			MaxMessages: t.def.MaxMessages, ExpiresAt: ttlExpiry(t.def.DefaultTTL),
		})
		if perr != nil {
			out.Failed++
			out.Results = append(out.Results, connector.ChannelBroadcastEntry{Channel: t.name, Error: perr.Error()})
			continue
		}
		out.Published++
		msg := res.Message
		entry := connector.ChannelBroadcastEntry{
			Channel:       t.name,
			MsgID:         msg.ID,
			CreatedAt:     msg.PublishedAt.UTC().Format(time.RFC3339Nano),
			Held:          res.Held,
			AwaitingHooks: res.AwaitingHooks,
		}
		// A held message's reserved instant is not a delivery time.
		if res.Deferred {
			entry.VisibleAt = msg.VisibleAt.UTC().Format(time.RFC3339Nano)
		}
		out.Results = append(out.Results, entry)
	}
	return out, nil
}

// AwaitChannels fans IN across a SET of channels — the wire-surface twin
// of the in-band Channel.await op. NON-committing (detection only): it
// reads via ChannelSubscribe but never advances the committed cursor, so
// the caller subscribe/acks exactly what it processes. Mirrors the in-band
// tool's race-free register-before-read + per-channel re-arm pattern over
// the SAME bus, so a publish/broadcast from any surface wakes it. A
// timeout is NOT an error — returns TimedOut:true with whatever partials
// accumulated.
func (s *Server) AwaitChannels(ctx context.Context, req connector.ChannelAwaitRequest) (connector.ChannelAwaitResult, error) {
	if err := s.askChannels(ctx, "await", req.Channels); err != nil {
		return connector.ChannelAwaitResult{}, err
	}
	if len(req.Channels) == 0 {
		return connector.ChannelAwaitResult{}, fmt.Errorf("await: missing required field: channels")
	}
	if len(req.Channels) > channelFanCap {
		return connector.ChannelAwaitResult{}, fmt.Errorf("await: too many channels (%d > max %d)", len(req.Channels), channelFanCap)
	}
	mode := req.Mode
	if mode == "" {
		mode = "any"
	}
	switch mode {
	case "any", "all", "at_least":
	default:
		return connector.ChannelAwaitResult{}, fmt.Errorf("await: unknown mode %q (must be one of: any, all, at_least)", mode)
	}
	if mode == "at_least" && req.N <= 0 {
		return connector.ChannelAwaitResult{}, fmt.Errorf("await: mode=at_least requires n > 0")
	}
	scope, scopeID, err := resolveChannelScope(ctx, req.Scope, req.ScopeID)
	if err != nil {
		return connector.ChannelAwaitResult{}, err
	}
	limit := req.MaxMessages
	if limit <= 0 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}

	// RFC N: capture the principal's tenant once so every read closure
	// (initial + long-poll re-read) uses the same authoritative value.
	tenantID := tenantFromCtx(ctx)

	type chanState struct {
		name string
		from string
		next string
		msgs []store.ChannelMessage
	}
	seen := make(map[string]bool, len(req.Channels))
	states := make([]*chanState, 0, len(req.Channels))
	for _, name := range req.Channels {
		if seen[name] {
			continue
		}
		seen[name] = true
		if _, derr := s.requireChannelDeclared(ctx, name); derr != nil {
			return connector.ChannelAwaitResult{}, derr
		}
		from := req.FromCursor
		if from == "" {
			committed, cerr := s.store.ChannelCommittedCursor(ctx, tenantID, name, scope, scopeID)
			if cerr != nil {
				return connector.ChannelAwaitResult{}, fmt.Errorf("await: read committed cursor for %q: %w", name, cerr)
			}
			from = committed
		}
		states = append(states, &chanState{name: name, from: from})
	}

	readChan := func(st *chanState) error {
		msgs, next, rerr := s.store.ChannelSubscribe(ctx, tenantID, st.name, scope, scopeID, st.from, limit)
		if rerr != nil {
			return rerr
		}
		st.msgs = msgs
		st.next = next
		return nil
	}
	satisfied := func() bool {
		nonEmpty, total := 0, 0
		for _, st := range states {
			if len(st.msgs) > 0 {
				nonEmpty++
			}
			total += len(st.msgs)
		}
		switch mode {
		case "any":
			return nonEmpty >= 1
		case "all":
			return nonEmpty == len(states)
		case "at_least":
			return total >= req.N
		}
		return false
	}

	cap := s.cfg().Env.ChannelsLongPollCapMS
	longPoll := s.channelBus != nil && req.WaitMS > 0 && cap > 0
	wait := req.WaitMS
	if longPoll && wait > cap {
		wait = cap
	}

	// Register all wakers BEFORE the initial read (race-free invariant);
	// re-arm the woken channel after each wake (one-shot wakers).
	wakers := make([]chan struct{}, len(states))
	if longPoll {
		for i, st := range states {
			wakers[i] = s.channelBus.Register(st.name)
		}
		defer func() {
			for i, w := range wakers {
				if w != nil {
					s.channelBus.Unregister(states[i].name, w)
				}
			}
		}()
	}
	for _, st := range states {
		if rerr := readChan(st); rerr != nil {
			return connector.ChannelAwaitResult{}, fmt.Errorf("await: read %q: %w", st.name, rerr)
		}
	}

	timedOut := false
	if !satisfied() && longPoll {
		timer := time.NewTimer(time.Duration(wait) * time.Millisecond)
		defer timer.Stop()
	loop:
		for {
			cases := make([]reflect.SelectCase, 0, len(wakers)+2)
			for _, w := range wakers {
				cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(w)})
			}
			timerIdx := len(cases)
			cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(timer.C)})
			ctxIdx := len(cases)
			cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())})

			chosen, _, _ := reflect.Select(cases)
			if chosen == timerIdx || chosen == ctxIdx {
				timedOut = true
				break loop
			}
			// Re-arm BEFORE re-reading (register-before-read), then re-read
			// the woken channel — `from` is non-advancing so it returns the
			// full window.
			st := states[chosen]
			s.channelBus.Unregister(st.name, wakers[chosen])
			wakers[chosen] = s.channelBus.Register(st.name)
			if rerr := readChan(st); rerr != nil {
				return connector.ChannelAwaitResult{}, fmt.Errorf("await: read %q (after wake): %w", st.name, rerr)
			}
			if satisfied() {
				break loop
			}
		}
	} else if !satisfied() {
		timedOut = true
	}

	sat := satisfied()
	out := connector.ChannelAwaitResult{
		Mode:    mode,
		Fired:   make([]string, 0, len(states)),
		Results: make(map[string]connector.ChannelAwaitEntry, len(states)),
	}
	for _, st := range states {
		msgs := make([]connector.ChannelMessage, 0, len(st.msgs))
		for _, m := range st.msgs {
			msgs = append(msgs, connector.ChannelMessage{
				ID:          m.ID,
				Value:       m.Payload,
				PublishedAt: m.PublishedAt.UTC().Format(time.RFC3339Nano),
			})
		}
		if len(st.msgs) > 0 {
			out.Fired = append(out.Fired, st.name)
		}
		out.Results[st.name] = connector.ChannelAwaitEntry{Messages: msgs, NextCursor: st.next}
		out.TotalMessages += len(st.msgs)
	}
	out.Satisfied = sat
	out.TimedOut = timedOut && !sat
	return out, nil
}
