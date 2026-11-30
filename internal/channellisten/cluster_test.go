package channellisten

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// loopback carries one replica's channel notifications to the other's bus,
// as the Postgres or Redis backplane does.
type loopback struct{ to chan coord.Event }

func (l *loopback) Publish(_ context.Context, topic string, payload []byte) error {
	l.to <- coord.Event{Topic: topic, Payload: payload}
	return nil
}
func (l *loopback) Subscribe(context.Context, string) (<-chan coord.Event, error) { return l.to, nil }
func (l *loopback) Close() error                                                  { return nil }

// A publish on one replica wakes a run parked on another, within the
// backplane's notification and not the pump's slow poll: the run's pump
// waits on its own replica's bus.
func TestPump_APublishOnAnotherReplicaWakesTheRun(t *testing.T) {
	h := newHarness(t)
	h.parked.Store(true)
	busA, busB := channels.NewBus(), channels.NewBus()
	feedB := make(chan coord.Event, 16)
	busA.SetBackplane(&loopback{to: feedB})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := busB.SubscribeBackplane(ctx, &loopback{to: feedB}); err != nil {
		t.Fatal(err)
	}

	h.bus = busB // the run's replica
	loud := appEvents
	loud.Wake = true
	p := h.pump("r1", func(o *Options) { o.Poll = time.Minute })
	if err := p.Listen(context.Background(), loud, FromNow); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // the pump is waiting on busB

	// Replica A: the write lands in the shared store, the notification on A's bus.
	if _, _, err := h.st.ChannelPublish(context.Background(), store.ChannelMessage{
		Channel: loud.Stored, TenantID: loud.TenantID, Scope: loud.Scope, ScopeID: loud.ScopeID,
		Payload: json.RawMessage(`{"from":"A"}`),
	}, 0); err != nil {
		t.Fatal(err)
	}
	busA.Notify(loud.Stored)

	m, ok := h.next(3 * time.Second)
	if !ok {
		t.Fatal("the run on replica B was not woken by a publish on replica A")
	}
	if got := payloads(m); len(got) != 1 || got[0] != `{"from":"A"}` {
		t.Fatalf("payloads = %v", got)
	}
}
