package http

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// publishAfterFirstRead publishes once, right after the first subscribe read has
// found nothing: the window between a long-poll's read and its wait.
type publishAfterFirstRead struct {
	store.Store
	publish func()
	done    bool
}

func (p *publishAfterFirstRead) ChannelSubscribe(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID, from string, limit int) ([]store.ChannelMessage, string, error) {
	msgs, next, err := p.Store.ChannelSubscribe(ctx, tenantID, channel, scope, scopeID, from, limit)
	if !p.done && err == nil && len(msgs) == 0 {
		p.done = true
		p.publish()
	}
	return msgs, next, err
}

// TestSubscribeChannel_APublishBetweenTheReadAndTheWaitIsDelivered: the long-poll read
// finds nothing, a message is published, and only then does the subscriber wait. The
// waker must be registered before the read, as the Channel tool does, or the publish's
// wakeup is lost and the subscriber waits out the whole long-poll with data present
// (code review 2026-11-29, H-4).
func TestSubscribeChannel_APublishBetweenTheReadAndTheWaitIsDelivered(t *testing.T) {
	srv, cleanup := channelFanFixture(t)
	defer cleanup()
	ctx := context.Background()
	hook := &publishAfterFirstRead{Store: srv.store}
	hook.publish = func() {
		if _, err := srv.PublishChannel(ctx, connector.ChannelPublishRequest{Channel: "c1", Payload: json.RawMessage(`{"n":1}`)}); err != nil {
			t.Errorf("publish: %v", err)
		}
	}
	srv.store = hook

	start := time.Now()
	res, err := srv.SubscribeChannel(ctx, connector.ChannelSubscribeRequest{Channel: "c1", MaxMessages: 10, WaitMS: 2000})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if !hook.done {
		t.Fatal("the publish between the read and the wait never ran")
	}
	if len(res.Messages) != 1 {
		t.Fatalf("subscribe returned %d messages after %v, want the one published while it was about to wait", len(res.Messages), time.Since(start))
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("subscribe took %v, want it woken by the publish, not the long-poll cap", d)
	}
}
