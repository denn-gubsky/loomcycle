package storetest

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A cursor reader that reads and acks while many publishers write — some of
// them deferred a few milliseconds — receives every message exactly once. A
// cursor only moves forward, so a message that becomes readable at a position
// behind a cursor already committed is lost to that reader for good; a store
// whose delivery order can disagree with commit order fails this under load.
func testChannelCursorReaderGetsEveryConcurrentPublish(t *testing.T, s store.Store) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const (
		ch            = "commit-order"
		publishers    = 8
		perPublisher  = 40
		deferredEvery = 5
	)

	var (
		mu        sync.Mutex
		published = map[string]bool{}
	)
	var pubs sync.WaitGroup
	for p := 0; p < publishers; p++ {
		pubs.Add(1)
		go func(p int) {
			defer pubs.Done()
			for j := 0; j < perPublisher; j++ {
				msg := store.ChannelMessage{
					Channel: ch, Scope: store.MemoryScopeAgent, ScopeID: "x",
					Payload: json.RawMessage(fmt.Sprintf(`{"p":%d,"j":%d}`, p, j)),
				}
				if j%deferredEvery == 0 {
					msg.VisibleAt = time.Now().Add(time.Duration(5+j%15) * time.Millisecond)
				}
				id, _, err := s.ChannelPublish(ctx, msg, 0)
				if err != nil {
					t.Errorf("publish: %v", err)
					return
				}
				mu.Lock()
				published[id] = true
				mu.Unlock()
			}
		}(p)
	}

	received := map[string]int{}
	readOnce := func() int {
		cursor, err := s.ChannelCommittedCursor(ctx, "", ch, store.MemoryScopeAgent, "x")
		if err != nil {
			t.Fatalf("committed cursor: %v", err)
		}
		msgs, next, err := s.ChannelSubscribe(ctx, "", ch, store.MemoryScopeAgent, "x", cursor, 50)
		if err != nil {
			t.Fatalf("subscribe: %v", err)
		}
		for _, m := range msgs {
			received[m.ID]++
		}
		if next != "" {
			if err := s.ChannelAck(ctx, "", ch, store.MemoryScopeAgent, "x", next); err != nil {
				t.Fatalf("ack: %v", err)
			}
		}
		return len(msgs)
	}

	pubsDone := make(chan struct{})
	go func() { pubs.Wait(); close(pubsDone) }()
	for running := true; running; {
		select {
		case <-pubsDone:
			running = false
		default:
			if readOnce() == 0 {
				time.Sleep(time.Millisecond)
			}
		}
	}
	// Drain: the last deferred messages fall due within ~20ms of their publish.
	time.Sleep(50 * time.Millisecond)
	for readOnce() > 0 {
	}

	for id := range published {
		if received[id] == 0 {
			t.Errorf("message %s was published but never delivered to the cursor reader", id)
		}
	}
	for id, n := range received {
		if n > 1 {
			t.Errorf("message %s delivered %d times", id, n)
		}
	}
	if len(published) != publishers*perPublisher {
		t.Errorf("published %d messages, want %d", len(published), publishers*perPublisher)
	}
}
