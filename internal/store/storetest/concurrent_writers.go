package storetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RunConcurrentWriters runs read-then-write store calls from several goroutines at
// once and requires every call to succeed. On SQLite such a call must open its
// transaction with BEGIN IMMEDIATE: a deferred one fails at once with SQLITE_BUSY
// when another connection commits between its read and its write (code review
// 2026-11-29, H-3: ChannelAck failed 52 of 2,000 calls with four writers). Its own
// runner, beside RunDefPromoter, so Run's table keeps its length.
func RunConcurrentWriters(t *testing.T, factory Factory) {
	t.Helper()
	t.Run("ChannelAckFromFourWritersNeverFails", func(t *testing.T) {
		s, cleanup := factory(t)
		defer cleanup()
		testChannelAckFromFourWritersNeverFails(t, s)
	})
	t.Run("ChannelAckConcurrentAcksKeepTheLargestCursor", func(t *testing.T) {
		s, cleanup := factory(t)
		defer cleanup()
		testChannelAckConcurrentAcksKeepTheLargestCursor(t, s)
	})
	t.Run("AgentDefSetRetiredFromFourWritersNeverFails", func(t *testing.T) {
		s, cleanup := factory(t)
		defer cleanup()
		testAgentDefSetRetiredFromFourWritersNeverFails(t, s)
	})
}

// concurrentWriters runs call n times from each of writers goroutines and returns
// the errors, at most a few, and how many there were.
func concurrentWriters(writers, n int, call func(w, i int) error) (int64, []error) {
	var failed int64
	var mu sync.Mutex
	var sample []error
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range n {
				if err := call(w, i); err != nil {
					atomic.AddInt64(&failed, 1)
					mu.Lock()
					if len(sample) < 3 {
						sample = append(sample, err)
					}
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return failed, sample
}

// testChannelAckFromFourWritersNeverFails: four writers ack one subscriber's cursor
// 2,000 times in all. A regression (an ack older than the one committed) is the
// contract's answer to interleaving, not a failure; anything else is.
func testChannelAckFromFourWritersNeverFails(t *testing.T, s store.Store) {
	ctx := context.Background()
	var seq atomic.Int64
	failed, sample := concurrentWriters(4, 500, func(_, _ int) error {
		n := seq.Add(1)
		cursor := store.EncodeChannelCursor(time.Unix(0, n), fmt.Sprintf("msg_%024x", n))
		err := s.ChannelAck(ctx, "", "acks", store.MemoryScopeUser, "u1", cursor)
		if errors.Is(err, store.ErrChannelCursorRegression) {
			return nil
		}
		return err
	})
	if failed > 0 {
		t.Fatalf("%d of 2000 concurrent ChannelAck calls failed, e.g. %v", failed, sample)
	}
}

// testChannelAckConcurrentAcksKeepTheLargestCursor: four writers ack four
// different cursors of one subscriber at once, 100 times over. Whatever the order
// they commit in, the largest is the one that stays; a smaller one stored over it
// delivers again what was already acked.
func testChannelAckConcurrentAcksKeepTheLargestCursor(t *testing.T, s store.Store) {
	ctx := context.Background()
	const writers = 4
	at := func(n int) string {
		return store.EncodeChannelCursor(time.Unix(0, int64(n)), fmt.Sprintf("msg_%024x", n))
	}
	for round := range 100 {
		base := round*writers + 1
		failed, sample := concurrentWriters(writers, 1, func(w, _ int) error {
			err := s.ChannelAck(ctx, "", "acks", store.MemoryScopeUser, "u1", at(base+w))
			if errors.Is(err, store.ErrChannelCursorRegression) {
				return nil
			}
			return err
		})
		if failed > 0 {
			t.Fatalf("round %d: %d acks failed, e.g. %v", round, failed, sample)
		}
		got, err := s.ChannelCommittedCursor(ctx, "", "acks", store.MemoryScopeUser, "u1")
		if want := at(base + writers - 1); err != nil || got != want {
			t.Fatalf("round %d: committed cursor = %q, %v; want the largest acked, %q", round, got, err, want)
		}
	}
}

// testAgentDefSetRetiredFromFourWritersNeverFails: four writers flip the retired
// flag of their own definitions, 800 calls in all; every call reads the row first.
func testAgentDefSetRetiredFromFourWritersNeverFails(t *testing.T, s store.Store) {
	ctx := context.Background()
	for w := range 4 {
		if _, err := s.AgentDefCreate(ctx, mkDef(fmt.Sprintf("cw-%d", w), fmt.Sprintf("cw-%d", w), "")); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	failed, sample := concurrentWriters(4, 200, func(w, i int) error {
		return s.AgentDefSetRetired(ctx, fmt.Sprintf("cw-%d", w), i%2 == 0)
	})
	if failed > 0 {
		t.Fatalf("%d of 800 concurrent AgentDefSetRetired calls failed, e.g. %v", failed, sample)
	}
}
