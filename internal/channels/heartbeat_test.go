package channels

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// Heartbeat runner emits the expected count of messages with the
// fixed-shape payload over a short observation window.
func TestHeartbeatRunner_EmitsAtCadence(t *testing.T) {
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer s.Close()

	pub := &StorePublisher{Store: s, Bus: NewBus()}
	specs := []HeartbeatSpec{{
		Name:       "_system/heartbeat-test",
		Period:     100 * time.Millisecond,
		DefaultTTL: 60,
	}}
	runner := NewHeartbeatRunner(pub, "v0.8.6-test", specs)
	runner.Start(context.Background())
	// 350ms = 3 expected ticks at 100ms (with some scheduler slack).
	time.Sleep(350 * time.Millisecond)
	runner.Stop()

	msgs, _, err := s.ChannelSubscribe(context.Background(), "",
		"_system/heartbeat-test", store.MemoryScopeGlobal, "", "cur_0", 100)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if len(msgs) < 2 || len(msgs) > 5 {
		t.Errorf("got %d heartbeats in 350ms at 100ms period, want 2..5", len(msgs))
	}

	// Verify payload shape on the first message.
	var p HeartbeatPayload
	if err := json.Unmarshal(msgs[0].Payload, &p); err != nil {
		t.Fatalf("payload unmarshal: %v", err)
	}
	if p.Version != "v0.8.6-test" {
		t.Errorf("payload Version = %q, want v0.8.6-test", p.Version)
	}
	if p.Timestamp == "" {
		t.Error("payload Timestamp empty")
	}
	if p.UptimeSec < 0 {
		t.Errorf("payload UptimeSec = %d, want >= 0", p.UptimeSec)
	}
	if msgs[0].PublishedByUserID != SystemPublisherUserID {
		t.Errorf("PublishedByUserID = %q, want %q", msgs[0].PublishedByUserID, SystemPublisherUserID)
	}
}

// Stop is idempotent + drains all goroutines.
func TestHeartbeatRunner_StopIdempotent(t *testing.T) {
	s, _ := teststore.Open(t, ":memory:")
	defer s.Close()
	pub := &StorePublisher{Store: s}
	runner := NewHeartbeatRunner(pub, "test", []HeartbeatSpec{
		{Name: "_system/test", Period: 50 * time.Millisecond},
	})
	runner.Start(context.Background())
	time.Sleep(60 * time.Millisecond)
	runner.Stop()
	runner.Stop() // should not panic / hang
}

// TestHeartbeatRunner_ConcurrentStartStopRaceFree is the exp7 regression for
// the data race: Start() wrote h.cancel with no synchronization against Stop()'s
// read. Run Start and Stop concurrently; under -race the unfixed code reports a
// data race on h.cancel. The parent ctx is cancelled on cleanup so a goroutine
// that outlives a Stop-before-Start still drains.
func TestHeartbeatRunner_ConcurrentStartStopRaceFree(t *testing.T) {
	s, _ := teststore.Open(t, ":memory:")
	defer s.Close()
	pub := &StorePublisher{Store: s, Bus: NewBus()}
	h := NewHeartbeatRunner(pub, "v", []HeartbeatSpec{
		{Name: "_system/hb-race", Period: time.Millisecond},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); h.Start(ctx) }()
	go func() { defer wg.Done(); h.Stop() }()
	wg.Wait()
	h.Stop() // idempotent
}

// TestHeartbeatRunner_StartAfterStopStartsNothing: a Stop that wins the race
// against Start must leave nothing running. Before, Start after Stop launched
// a heartbeat goroutine no one would wait for (Stop runs once), and its
// wg.Add raced Stop's wg.Wait — the data race the concurrent test above hit
// on CI now and then.
func TestHeartbeatRunner_StartAfterStopStartsNothing(t *testing.T) {
	s, _ := teststore.Open(t, ":memory:")
	defer s.Close()
	pub := &StorePublisher{Store: s, Bus: NewBus()}
	h := NewHeartbeatRunner(pub, "v", []HeartbeatSpec{
		{Name: "_system/hb-after-stop", Period: time.Millisecond},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h.Stop()
	h.Start(ctx)
	time.Sleep(50 * time.Millisecond)
	cancel()
	h.wg.Wait()

	msgs, _, err := s.ChannelSubscribe(context.Background(), "",
		"_system/hb-after-stop", store.MemoryScopeGlobal, "", "cur_0", 100)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if len(msgs) != 0 {
		t.Errorf("a Start after Stop published %d heartbeats, want 0", len(msgs))
	}
}

// TestHeartbeatRunner_DoubleStartNoOp pins the idempotent-Start guard: a second
// Start must not spawn a second goroutine batch. On the unfixed code the second
// Start overwrites h.cancel (orphaning the first batch's cancel), so the single
// Stop cancels only the second context and wg.Wait blocks on the first batch
// forever. FAIL-BEFORE: Stop hangs and this times out.
func TestHeartbeatRunner_DoubleStartNoOp(t *testing.T) {
	s, _ := teststore.Open(t, ":memory:")
	defer s.Close()
	pub := &StorePublisher{Store: s, Bus: NewBus()}
	h := NewHeartbeatRunner(pub, "v", []HeartbeatSpec{
		{Name: "_system/hb-double", Period: 50 * time.Millisecond},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h.Start(ctx)
	h.Start(ctx) // must be a no-op, not a second batch

	done := make(chan struct{})
	go func() { h.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop() hung — a second Start spawned an un-cancelled goroutine batch")
	}
}

// Empty specs is a no-op (no goroutines started, Stop returns immediately).
func TestHeartbeatRunner_NoSpecsNoOp(t *testing.T) {
	pub := &StorePublisher{}
	runner := NewHeartbeatRunner(pub, "test", nil)
	runner.Start(context.Background())
	runner.Stop()
}

// LoadHeartbeatSpecs filters channels correctly: only those with
// publisher: system AND non-empty period.
func TestLoadHeartbeatSpecs_Filters(t *testing.T) {
	specs, err := LoadHeartbeatSpecs(map[string]struct {
		Period      string
		Publisher   string
		DefaultTTL  int
		MaxMessages int
	}{
		"_system/heartbeat-1m":    {Period: "1m", Publisher: "system"},
		"_system/heartbeat-5m":    {Period: "5m", Publisher: "system", DefaultTTL: 300},
		"_system/runtime-state":   {Publisher: "system"}, // event-driven, no period — should be skipped
		"_system/alarms/critical": {Publisher: ""},       // not system — should be skipped
		"random/channel":          {Publisher: ""},
	})
	if err != nil {
		t.Fatalf("LoadHeartbeatSpecs: %v", err)
	}
	if len(specs) != 2 {
		t.Fatalf("got %d specs, want 2", len(specs))
	}
	for _, s := range specs {
		if s.Name != "_system/heartbeat-1m" && s.Name != "_system/heartbeat-5m" {
			t.Errorf("unexpected spec %q", s.Name)
		}
	}
}

// Malformed period returns an error.
func TestLoadHeartbeatSpecs_BadPeriod(t *testing.T) {
	_, err := LoadHeartbeatSpecs(map[string]struct {
		Period      string
		Publisher   string
		DefaultTTL  int
		MaxMessages int
	}{
		"_system/bad": {Period: "not-a-duration", Publisher: "system"},
	})
	if err == nil {
		t.Fatal("expected error for malformed period")
	}
}
