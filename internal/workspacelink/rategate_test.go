package workspacelink

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Unix(1_800_000_000, 0)} }

// A window allows limit calls, then refuses with the time left in it, and
// opens again once the minute has passed.
func TestRateGate_AllowsTheLimitAMinuteThenSaysWhenToRetry(t *testing.T) {
	clk := newFakeClock()
	g := NewRateGate(clk.now)
	for i := 0; i < 3; i++ {
		if ok, _ := g.Allow("ws_1/progress", 3); !ok {
			t.Fatalf("call %d refused", i+1)
		}
		clk.advance(10 * time.Second)
	}
	ok, retry := g.Allow("ws_1/progress", 3)
	if ok || retry != 30*time.Second {
		t.Fatalf("4th call: ok %v, retry %v; want refused, 30s", ok, retry)
	}
	clk.advance(29 * time.Second)
	if ok, retry := g.Allow("ws_1/progress", 3); ok || retry != time.Second {
		t.Fatalf("a second before the window closes: ok %v, retry %v", ok, retry)
	}
	clk.advance(time.Second)
	if ok, _ := g.Allow("ws_1/progress", 3); !ok {
		t.Fatal("refused after the window closed")
	}
}

// Keys are counted apart, and a refused call is not counted.
func TestRateGate_CountsKeysApartAndNotRefusals(t *testing.T) {
	clk := newFakeClock()
	g := NewRateGate(clk.now)
	if ok, _ := g.Allow("a", 1); !ok {
		t.Fatal("a refused")
	}
	for i := 0; i < 5; i++ {
		if ok, _ := g.Allow("a", 1); ok {
			t.Fatal("a allowed past its limit")
		}
	}
	if ok, _ := g.Allow("b", 1); !ok {
		t.Fatal("b refused for a's calls")
	}
	clk.advance(time.Minute)
	if ok, _ := g.Allow("a", 1); !ok {
		t.Fatal("a still refused a minute on: its refusals were counted")
	}
}

// A limit that did not resolve allows nothing.
func TestRateGate_ALimitBelowOneFailsClosed(t *testing.T) {
	g := NewRateGate(newFakeClock().now)
	for _, limit := range []int{0, -1} {
		if ok, retry := g.Allow("k", limit); ok || retry <= 0 {
			t.Errorf("limit %d: ok %v, retry %v", limit, ok, retry)
		}
	}
}

// Keys whose window has passed are dropped once the gate grows.
func TestRateGate_DropsClosedWindows(t *testing.T) {
	clk := newFakeClock()
	g := NewRateGate(clk.now)
	for i := 0; i < pruneAbove; i++ {
		g.Allow(fmt.Sprint("old", i), 1)
	}
	clk.advance(time.Minute)
	g.Allow("new", 1)
	g.mu.Lock()
	n := len(g.windows)
	g.mu.Unlock()
	if n != 1 {
		t.Errorf("%d keys held after the old windows closed, want 1", n)
	}
}

// Concurrent callers never pass the limit together.
func TestRateGate_HoldsTheLimitUnderConcurrency(t *testing.T) {
	g := NewRateGate(newFakeClock().now)
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _ := g.Allow("k", 10); ok {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if allowed != 10 {
		t.Errorf("%d allowed, want 10", allowed)
	}
}

func TestRetryAfterSeconds_RoundsUpToAtLeastOne(t *testing.T) {
	for d, want := range map[time.Duration]int{
		0:                       1,
		-time.Second:            1,
		time.Millisecond:        1,
		time.Second:             1,
		time.Second + 1:         2,
		59*time.Second + 999999: 60,
		time.Minute:             60,
	} {
		if got := RetryAfterSeconds(d); got != want {
			t.Errorf("RetryAfterSeconds(%v) = %d, want %d", d, got, want)
		}
	}
}
