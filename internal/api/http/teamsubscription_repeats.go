package http

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A subscribed walk that its time limit ends before its Starter acked is run
// again, and billed again. The store counts those walks per message, and the
// maxWalkLimitHits'th acks the message instead, so one that can never be done
// in time does not repeat for ever. Every other end of a walk (a cancel, a
// shutdown, a failed wave, a lost lock) neither counts nor resets the count.

// maxWalkLimitHits is how many walks over one message may reach the time limit.
const maxWalkLimitHits = 3

// auditTeamMessageStopped records a message acked that way.
const auditTeamMessageStopped = "team_message_stopped"

// walkLimitStoreTimeout bounds the writes made for a walk that is over.
const walkLimitStoreTimeout = 30 * time.Second

type ctxKeySubscribedBatch struct{}

// subscribedBatch is what one subscribed walk read from its team's source and
// has not acked. A nil one records nothing.
type subscribedBatch struct {
	source string

	mu    sync.Mutex
	io    *teamChannelIO // the walk's own
	scope store.MemoryScope
	msgs  []store.ChannelMessage
}

// claimSubscribedBatch gives the batch on ctx to io, the first executor made
// under it: the subscribed walk's own. A walk that one of its members starts
// carries the same ctx value, and what that one reads is not this walk's.
func claimSubscribedBatch(ctx context.Context, io *teamChannelIO) *subscribedBatch {
	b, _ := ctx.Value(ctxKeySubscribedBatch{}).(*subscribedBatch)
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.io != nil {
		return nil
	}
	b.io = io
	return b
}

func (b *subscribedBatch) read(channel string, scope store.MemoryScope, msgs []store.ChannelMessage) {
	if b == nil || channel != b.source {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.scope, b.msgs = scope, msgs
}

func (b *subscribedBatch) acked(channel string) {
	if b == nil || channel != b.source {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.msgs = nil
}

// countWalkLimit counts a walk of sub that its time limit ended for every
// message it leaves unacked, and acks those that have had their last walk.
//
// The team's lock is still held, but it is the version's: a walk of the version
// promoted since, or of another team on the channel, may end beside this one.
// The count is one upsert in the store, so neither is lost.
func (s *Server) countWalkLimit(walkCtx context.Context, sub teamSubscription, b *subscribedBatch) {
	b.mu.Lock()
	io, scope, msgs := b.io, b.scope, b.msgs
	b.mu.Unlock()
	if len(msgs) == 0 {
		return // it had acked, or never read
	}
	// walkCtx is over; its identity is what the ack runs under.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(walkCtx), walkLimitStoreTimeout)
	defer cancel()
	counts, err := s.store.TeamWalkLimitRecord(ctx, store.TeamWalkLimitHit{TenantID: sub.TenantID, Team: sub.Name,
		Channel: sub.Source, Scope: scope, Messages: msgs, At: time.Now()})
	if err != nil {
		slog.ErrorContext(ctx, "team-subscriptions: a walk that reached its time limit was not counted; its message is run again",
			"tenant", sub.TenantID, "team", sub.Name, "channel", sub.Source, "err", err)
		return
	}
	// An ack is a position, so only the messages in front can go: one that came
	// later keeps the walks it has left.
	done := 0
	for done < len(msgs) && counts[done] >= maxWalkLimitHits {
		done++
	}
	if done == 0 {
		return
	}
	// Before the ack: a crash between it and the audit records leaves this line.
	for i, m := range msgs[:done] {
		slog.WarnContext(ctx, "team-subscriptions: acknowledging a message without a result; its walks kept reaching their time limit",
			"tenant", sub.TenantID, "team", sub.Name, "channel", sub.Source, "message", m.ID, "walks", counts[i])
	}
	last := msgs[done-1]
	if err := io.Ack(ctx, sub.Source, store.EncodeChannelCursor(last.VisibleAt, last.ID)); err != nil {
		if errors.Is(err, store.ErrChannelCursorRegression) {
			return // somebody acked past them meanwhile
		}
		// The counts stay, so the next walk that reaches the limit tries again.
		slog.ErrorContext(ctx, "team-subscriptions: a message whose walks keep reaching their time limit could not be acknowledged; it is run again",
			"tenant", sub.TenantID, "team", sub.Name, "channel", sub.Source, "message", last.ID, "err", err)
		return
	}
	s.reportStoppedMessages(ctx, sub, msgs[:done], counts)
}

// reportStoppedMessages logs and audits each message, and raises one alarm for
// them all.
func (s *Server) reportStoppedMessages(ctx context.Context, sub teamSubscription, msgs []store.ChannelMessage, counts []int) {
	for i, m := range msgs {
		slog.WarnContext(ctx, "team-subscriptions: acknowledged a message whose walks kept reaching their time limit; it is not run again",
			"action", auditTeamMessageStopped, "tenant", sub.TenantID, "team", sub.Name, "channel", sub.Source, "message", m.ID, "walks", counts[i])
		s.recordAuthAudit(audit.Event{Action: auditTeamMessageStopped, TargetTenant: sub.TenantID, TargetName: "team:" + sub.Name,
			StoppedMessageChannel: sub.Source, StoppedMessageID: m.ID, StoppedMessageWalks: counts[i]})
	}
	team := sub.Name
	if sub.TenantID != "" {
		team = sub.TenantID + "/" + team
	}
	if err := s.authWatch().TeamWalkStopped(ctx, "team "+team+", channel "+sub.Source); err != nil {
		slog.ErrorContext(ctx, "team-subscriptions: the alarm for a stopped message was not raised",
			"tenant", sub.TenantID, "team", sub.Name, "err", err)
	}
}
