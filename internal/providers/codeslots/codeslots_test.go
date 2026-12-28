package codeslots

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// The slot is taken before a body starts, so bodies admitted together cannot
// pass the limits when they are all abandoned later.
func TestPool_LimitsHoldForRunningBodies(t *testing.T) {
	p := NewPool("agent", 2, 3)
	take := func(tenant string) (*Slot, error) { return p.Acquire(context.Background(), tenant, time.Millisecond) }
	var slots []*Slot
	for _, tenant := range []string{"a", "a", "b"} {
		s, err := take(tenant)
		if err != nil {
			t.Fatal(err)
		}
		slots = append(slots, s)
	}
	for _, tenant := range []string{"a", "b", "c"} {
		if _, err := take(tenant); !errors.Is(err, ErrNoSlot) {
			t.Errorf("tenant %s: err = %v, want %v", tenant, err, ErrNoSlot)
		}
	}
	slots[2].Close()
	if _, err := take("a"); !errors.Is(err, ErrNoSlot) {
		t.Errorf("tenant a passed its own limit: %v", err)
	}
	// A waiter gets the slot of a body that ends.
	got := make(chan error, 1)
	go func() {
		_, err := p.Acquire(context.Background(), "a", time.Minute)
		got <- err
	}()
	if err := slots[0].Run(context.Background(), "test", nil, func() {}); err != nil {
		t.Fatal(err)
	}
	slots[0].Close() // nothing after Run
	if err := <-got; err != nil {
		t.Errorf("the waiter got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Acquire(ctx, "a", time.Minute); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the cancel", err)
	}
	slots[1].Close()
	if p.all.running != 1 || len(p.tenants) != 1 {
		t.Errorf("%d running, %d tenants, want 1 and 1", p.all.running, len(p.tenants))
	}
}

func TestPool_ABodyHoldsItsSlotUntilItEnds(t *testing.T) {
	p := NewPool("agent", 1, 1)
	slot, err := p.Acquire(context.Background(), "a", 0)
	if err != nil {
		t.Fatal(err)
	}
	release, interrupted := make(chan struct{}), make(chan struct{})
	close(interrupted)
	if err := slot.Run(context.Background(), "test", interrupted, func() { <-release }); err != ErrAbandoned {
		t.Fatalf("err = %v, want ErrAbandoned", err)
	}
	slot.Close()
	if n := p.Abandoned(); n != 1 {
		t.Errorf("%d counted while the body runs, want 1", n)
	}
	if _, err := p.Acquire(context.Background(), "b", time.Minute); !errors.Is(err, ErrNoSlot) {
		t.Errorf("err = %v, want %v at once", err, ErrNoSlot)
	}
	close(release)
	for deadline := time.Now().Add(30 * time.Second); p.Abandoned() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the body ended and is still counted")
		}
	}
	if _, err := p.Acquire(context.Background(), "a", 0); err != nil {
		t.Errorf("the body ended and still holds its slot: %v", err)
	}
}

func TestSlot_APanicIsAnError(t *testing.T) {
	p := NewPool("agent", 1, 1)
	slot, err := p.Acquire(context.Background(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := slot.Run(context.Background(), "test", nil, func() { panic("boom") }); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("err = %v, want the panic", err)
	}
	if p.all.running != 0 {
		t.Error("the slot was not given back")
	}
}

// The guide and posture.md state these limits.
func TestNew_TheLimitsAreFixed(t *testing.T) {
	s := New()
	for _, tc := range []struct {
		pool             *Pool
		kind             string
		perTenant, total int
	}{{s.Agents, "agent", 8, 32}, {s.Hooks, "hook", 8, 32}, {s.Definitions, "definition", 2, 8}} {
		if tc.pool.kind != tc.kind || tc.pool.perTenant != tc.perTenant || tc.pool.total != tc.total {
			t.Errorf("%s: %q with %d for a tenant and %d in all, want %d and %d", tc.kind, tc.pool.kind, tc.pool.perTenant, tc.pool.total, tc.perTenant, tc.total)
		}
	}
	if got := s.Abandoned(); len(got) != 3 {
		t.Errorf("Abandoned() = %v, want the three kinds", got)
	}
}
