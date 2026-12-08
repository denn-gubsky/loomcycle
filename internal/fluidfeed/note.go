package fluidfeed

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// Publisher writes a channel message as the runtime: the system publisher.
type Publisher interface {
	PublishNow(ctx context.Context, channel, tenantID string, scope store.MemoryScope, scopeID string,
		payload json.RawMessage, publishedByUserID string, maxMessages int, defaultTTLSeconds int) (store.ChannelMessage, error)
}

// InputNoter is the Noter that puts the failure note on the surface's
// workspace input channel (RFC HR §3.2), published by the runtime: the
// channel that never wakes the agent, read with its next turn. The note
// carries the feed's name and its status line, which never holds a
// credential.
func InputNoter(p Publisher) Noter {
	return func(ctx context.Context, exp store.WorkspaceExposure, feed, errLine string) error {
		payload, err := json.Marshal(map[string]string{
			"note": fmt.Sprintf("feed %s is failing: %s", feed, errLine),
			"feed": feed,
		})
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, err = p.PublishNow(ctx, wsspec.StoredName(exp.WorkspaceID, fluid.ChannelInput), exp.TenantID, store.MemoryScopeTenant, "", payload, wsspec.PublisherRuntime, 0, 0)
		return err
	}
}
