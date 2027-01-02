package store

import (
	"context"
	"time"
)

// TeamWalkLimitHit is one subscribed walk of a team that its time limit ended
// before it had acknowledged what it read.
type TeamWalkLimitHit struct {
	TenantID string
	Team     string
	Channel  string
	Scope    MemoryScope
	// Messages are what it read and did not acknowledge, in the order read.
	Messages []ChannelMessage
	At       time.Time
}

// TeamWalkLimitStore counts, per team and message, how many of the team's
// subscribed walks over that message its time limit ended. The message is run
// again after each of them, so the count is what bounds the repeats; it is
// stored because those walks are a day apart and may be on different replicas.
//
// A count goes with its message: the shared cursor's ack past it, a purge, or
// the deletion of the channel or the team deletes it, and ChannelSweepExpired
// those whose message is gone in any other way.
type TeamWalkLimitStore interface {
	// TeamWalkLimitRecord adds one to the count of each of hit's messages and
	// returns the counts in their order. Nothing is counted on an error. Two
	// calls at once both count.
	TeamWalkLimitRecord(ctx context.Context, hit TeamWalkLimitHit) ([]int, error)
}
