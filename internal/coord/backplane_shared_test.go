package coord

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestPostgresBackplane_AFullSubscriberIsToldToResync: a subscriber that falls
// behind loses its own events only, and learns that it did.
func TestPostgresBackplane_AFullSubscriberIsToldToResync(t *testing.T) {
	b := newPostgresBackplane(PostgresBackplaneConfig{ReplicaID: "me"})
	defer b.Close()
	b.retryResync = 5 * time.Millisecond
	b.listenOnce = func(ctx context.Context, up func()) error { up(); <-ctx.Done(); return nil }
	slow, err := b.Subscribe(t.Context(), "loomcycle.test.slow")
	if err != nil {
		t.Fatal(err)
	}
	quick, err := b.Subscribe(t.Context(), "loomcycle.test.quick")
	if err != nil {
		t.Fatal(err)
	}
	const other = `{"r":"other","p":"eA=="}`
	for range cap(slow) + 5 {
		b.deliver("loomcycle.test.slow", other)
	}
	b.deliver("loomcycle.test.quick", other)
	if ev := nextEvent(t, quick); ev.Resync || string(ev.Payload) != "x" {
		t.Errorf("the quick subscriber got %+v, want its event", ev)
	}
	for i := range cap(slow) {
		if ev := nextEvent(t, slow); ev.Resync {
			t.Fatalf("event %d is a Resync, ahead of older buffered events", i)
		}
	}
	// Nothing further is published: the notice must not wait for an event.
	if ev := nextEvent(t, slow); !ev.Resync {
		t.Errorf("after the overflow = %+v, want a Resync", ev)
	}
}

// TestPostgresBackplane_ClosingEndsEverySubscription covers both ends of a
// subscription: its own ctx, and the backplane's Close.
func TestPostgresBackplane_ClosingEndsEverySubscription(t *testing.T) {
	b := newPostgresBackplane(PostgresBackplaneConfig{ReplicaID: "me"})
	b.listenOnce = func(ctx context.Context, up func()) error { up(); <-ctx.Done(); return nil }
	ctx, cancel := context.WithCancel(t.Context())
	one, _ := b.Subscribe(ctx, "loomcycle.test.one")
	two, _ := b.Subscribe(t.Context(), "loomcycle.test.two")
	cancel()
	wantClosed(t, one)
	select {
	case ev, ok := <-two:
		t.Fatalf("the other subscription got %+v (open %v)", ev, ok)
	default:
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	wantClosed(t, two)
	if _, err := b.Subscribe(t.Context(), "loomcycle.test.one"); !errors.Is(err, ErrBackplaneClosed) {
		t.Errorf("Subscribe after Close = %v", err)
	}
}

func wantClosed(t *testing.T, ch <-chan Event) {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if ok {
			t.Fatalf("got %+v, want a closed channel", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the channel did not close")
	}
}

// TestPostgresBackplane_AllTopicsShareOneConnection: any number of topics
// takes one server connection, and one added later is listened to as well.
// Ending that connection resyncs every topic, and all deliver again.
func TestPostgresBackplane_AllTopicsShareOneConnection(t *testing.T) {
	dsn := pgDSNFromEnv(t)
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	mk := func(name string) *PostgresBackplane {
		b, err := NewPostgresBackplane(PostgresBackplaneConfig{Pool: pool, DSN: dsn, ReplicaID: testReplicaID(t, name)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { b.Close() })
		return b
	}
	listener, sender := mk("listen-"), mk("send-")
	prefix := fmt.Sprintf("loomcycle.test.shared.%d.", time.Now().UnixNano())
	subs := map[string]<-chan Event{}
	add := func(name string) {
		ch, err := listener.Subscribe(t.Context(), prefix+name)
		if err != nil {
			t.Fatal(err)
		}
		subs[prefix+name] = ch
	}
	roundtrip := func(want string) {
		t.Helper()
		for topic, ch := range subs {
			deadline := time.Now().Add(10 * time.Second)
			for got := false; !got; {
				// The LISTEN is issued in the background, so publish until heard.
				if err := sender.Publish(t.Context(), topic, []byte(want)); err != nil {
					t.Fatal(err)
				}
				select {
				case ev := <-ch:
					got = !ev.Resync && string(ev.Payload) == want && ev.Topic == topic
				case <-time.After(100 * time.Millisecond):
				}
				if time.Now().After(deadline) {
					t.Fatalf("topic %s delivered no %q", topic, want)
				}
			}
		}
	}
	// The last statement of a listening connection names its topic.
	const mine = `SELECT count(*) FROM pg_stat_activity WHERE query LIKE 'LISTEN "' || $1 || '%'`
	count := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(t.Context(), mine, prefix).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for i := range 5 {
		add(fmt.Sprintf("t%d", i))
	}
	roundtrip("one")
	add("late")
	roundtrip("two")
	if n := count(); n != 1 {
		t.Errorf("%d listening connections for %d topics, want 1", n, len(subs))
	}

	for _, ch := range subs { // what roundtrip's repeats left behind
		for len(ch) > 0 {
			<-ch
		}
	}
	if _, err := pool.Exec(t.Context(), `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE query LIKE 'LISTEN "' || $1 || '%'`, prefix); err != nil {
		t.Fatal(err)
	}
	for topic, ch := range subs {
		for {
			if ev := nextEvent(t, ch); ev.Resync {
				if ev.Topic != topic {
					t.Errorf("resync of %s names %s", topic, ev.Topic)
				}
				break
			}
		}
	}
	roundtrip("three")
}
