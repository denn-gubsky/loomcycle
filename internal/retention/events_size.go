package retention

import (
	"context"
	"log/slog"
	"time"
)

// Chats are kept until an operator turns their retention on (RFC JM), and the
// events table holds every step of every one. So its size is watched whether or
// not the sweeper runs, and a table past this many rows is worth a warning:
// backups, index builds and the audit reads slow down with it.
const eventsWarnRows = 50_000_000

const eventsWatchInterval = 24 * time.Hour

// EventsEstimator tells about how many event rows the store holds, without
// counting them.
type EventsEstimator interface {
	EventsEstimate(ctx context.Context) (int64, error)
}

// WatchEventsSize warns once at start and then daily while events is past
// eventsWarnRows. chatsPruned says that aged chats are already being deleted.
func WatchEventsSize(ctx context.Context, store EventsEstimator, chatsPruned bool, logger *slog.Logger) {
	t := time.NewTicker(eventsWatchInterval)
	defer t.Stop()
	for {
		checkEventsSize(ctx, store, chatsPruned, logger)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func checkEventsSize(ctx context.Context, store EventsEstimator, chatsPruned bool, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	rows, err := store.EventsEstimate(ctx)
	switch {
	case err != nil:
		if ctx.Err() == nil {
			logger.Warn("retention: could not read the size of the events table", "err", err)
		}
	case rows <= eventsWarnRows:
	case chatsPruned:
		logger.Warn("retention: the events table is very large although aged chats are deleted; a shorter retention.chats.max_age deletes more", "rows_about", rows, "warns_above", eventsWarnRows)
	default:
		logger.Warn("retention: the events table is very large and no chat is ever deleted; retention.enabled with retention.chats.mode deletes aged ones", "rows_about", rows, "warns_above", eventsWarnRows)
	}
}
