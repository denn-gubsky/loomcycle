package coord

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// TestPostgresBackplane_APanickingListenReconnectsAndKeepsDelivering: a panic
// in one LISTEN session is treated like a dropped connection, so the
// subscription reconnects and its channel keeps delivering instead of closing
// and leaving every listener on it stale.
func TestPostgresBackplane_APanickingListenReconnectsAndKeepsDelivering(t *testing.T) {
	b := newPostgresBackplane(PostgresBackplaneConfig{ReplicaID: "me"})
	defer b.Close()
	var calls atomic.Int32
	b.listenOnce = func(ctx context.Context, up func()) error {
		if calls.Add(1) == 1 {
			panic("listen bug")
		}
		up()
		b.deliver("loomcycle.test", `{"r":"other","p":"YWZ0ZXI="}`)
		<-ctx.Done()
		return nil
	}
	out, err := b.Subscribe(t.Context(), "loomcycle.test")
	if err != nil {
		t.Fatal(err)
	}
	if ev := nextEvent(t, out); !ev.Resync {
		t.Fatalf("first event after the reconnect = %+v, want a Resync", ev)
	}
	if ev := nextEvent(t, out); string(ev.Payload) != "after" {
		t.Fatalf("payload %q", ev.Payload)
	}
}

func nextEvent(t *testing.T, ch <-chan Event) Event {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("the subscription closed")
		}
		return ev
	case <-time.After(10 * time.Second):
		t.Fatal("no event within 10s")
	}
	return Event{}
}
