package authguard

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func testDeliveries() (*Deliveries, *fakeClock) {
	c := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	return NewDeliveries(c.now), c
}

// fails records n failures and returns the last.
func fails(t *testing.T, l *Deliveries, x Delivery, n int) (f Failure) {
	t.Helper()
	for i := range n {
		c, left := l.Begin(context.Background(), x)
		if c == nil {
			t.Fatalf("%+v: refused for %v after %d failures", x, left, i)
		}
		f = c.Failed()
	}
	return f
}

func TestDeliveries_PausesTheAddressThatFailsAtThatWebhookAlone(t *testing.T) {
	for _, live := range []bool{true, false} {
		l, clock := testDeliveries()
		x := Delivery{Webhook: "acme:gh", Live: live, Source: "203.0.113.7"}
		if f := fails(t, l, x, FailureLimit-1); f.Paused != 0 || l.Paused(x) != 0 {
			t.Errorf("live=%v: paused below the limit", live)
		}
		if f := fails(t, l, x, 1); f.Paused != FailureWindow || l.Paused(x) != FailureWindow {
			t.Errorf("live=%v: at the limit paused for %v, want %v", live, l.Paused(x), FailureWindow)
		}
		if c, left := l.Begin(context.Background(), x); c != nil || left != FailureWindow {
			t.Errorf("live=%v: a paused address is verified (left %v)", live, left)
		}
		for name, other := range map[string]Delivery{
			"another address":              {Webhook: x.Webhook, Live: live, Source: "203.0.113.8"},
			"another webhook":              {Webhook: "beta:gh", Live: live, Source: x.Source},
			"the name once it is not that": {Webhook: x.Webhook, Live: !live, Source: x.Source},
			"no address":                   {Webhook: x.Webhook, Live: live},
		} {
			if c, _ := l.Begin(context.Background(), other); c == nil {
				t.Errorf("live=%v: %s is refused too", live, name)
			}
		}
		clock.t = clock.t.Add(FailureWindow)
		if left := l.Paused(x); left != 0 {
			t.Errorf("live=%v: still paused for %v after the window", live, left)
		}
	}
}

// One host holds a whole IPv6 /64.
func TestDeliveries_TakesAnIPv6AddressByItsNetwork(t *testing.T) {
	l, _ := testDeliveries()
	for i := range FailureLimit {
		fails(t, l, Delivery{Webhook: "w", Live: true, Source: fmt.Sprintf("2001:db8::%x", i+1)}, 1)
	}
	if l.Paused(Delivery{Webhook: "w", Live: true, Source: "2001:db8::ffff"}) == 0 {
		t.Error("addresses of one /64 are counted apart")
	}
}

// Failures from many addresses lower what each may fail, and refuse no address
// that has not failed since.
func TestDeliveries_ManyFailingAddressesPauseOnlyThemselves(t *testing.T) {
	l, _ := testDeliveries()
	at := func(i int) Delivery {
		return Delivery{Webhook: "w", Live: true, Source: fmt.Sprintf("10.0.%d.%d", i/250, i%250)}
	}
	earlier := Delivery{Webhook: "w", Live: true, Source: "192.0.2.1"}
	fails(t, l, earlier, DeliveryLimitInAttack)
	for i := range DeliveryAttack {
		fails(t, l, at(i), 1)
	}
	if l.Paused(earlier) != 0 {
		t.Error("an address was paused by failures of others")
	}
	if c, _ := l.Begin(context.Background(), Delivery{Webhook: "w", Live: true, Source: "192.0.2.2"}); c == nil {
		t.Error("an address that never failed is refused")
	}
	if f := fails(t, l, at(1000), DeliveryLimitInAttack); f.Paused == 0 {
		t.Errorf("a new address may fail more than %d times", DeliveryLimitInAttack)
	}
	if f := fails(t, l, Delivery{Webhook: "other", Live: true, Source: "192.0.2.3"}, DeliveryLimitInAttack); f.Paused != 0 {
		t.Error("another webhook's limit was lowered")
	}
}

func TestDeliveries_TellsTheOperatorAFewTimesPerWebhookAndWindow(t *testing.T) {
	l, _ := testDeliveries()
	told := 0
	for i := range 500 {
		x := Delivery{Webhook: "w", Live: true, Source: fmt.Sprintf("10.0.%d.%d", i/250, i%250)}
		for l.Paused(x) == 0 {
			if fails(t, l, x, 1).Notable() {
				told++
			}
		}
	}
	if most := DeliveryAttack/FailureLimit + 1; told == 0 || told > most {
		t.Errorf("told %d times, want 1 to %d", told, most)
	}
}

func TestDeliveries_MemoryStaysBoundedUnderMadeUpNames(t *testing.T) {
	l, _ := testDeliveries()
	real := Delivery{Webhook: "w", Live: true, Source: "203.0.113.7"}
	fails(t, l, real, FailureLimit-1)
	for i := range pausedMax + 500 {
		fails(t, l, Delivery{Webhook: fmt.Sprint(i, strings.Repeat("x", 100)), Source: real.Source}, 1)
	}
	if n := len(l.absent.failed); n > pausedMax {
		t.Errorf("%d counts are kept, want at most %d", n, pausedMax)
	}
	for k := range l.absent.failed {
		if len(k) != 32 {
			t.Fatalf("a key of %d bytes is kept", len(k))
		}
	}
	if n := len(l.absent.checking) + len(l.live.checking); n != 0 {
		t.Errorf("%d checks are still held", n)
	}
	// The count of the real webhook was not pushed out.
	if f := fails(t, l, real, 1); f.Paused == 0 {
		t.Error("made-up names reset the count of a real webhook")
	}
}

// Deliveries that arrive together are not all verified before the first failure
// counts.
func TestDeliveries_ABurstIsNotVerifiedWhole(t *testing.T) {
	l, _ := testDeliveries()
	x := Delivery{Webhook: "w", Live: true, Source: "203.0.113.7"}
	var verified atomic.Int64
	var wg sync.WaitGroup
	for range 300 {
		wg.Go(func() {
			if c, _ := l.Begin(context.Background(), x); c != nil {
				verified.Add(1)
				time.Sleep(time.Millisecond)
				c.Failed()
			}
		})
	}
	wg.Wait()
	if most := int64(FailureLimit - 1 + maxChecking); verified.Load() > most {
		t.Errorf("%d verified, want at most %d", verified.Load(), most)
	}
}

// A caller that answers by left must not take a check that never began for one
// that passed.
func TestDeliveries_ACallerGoneWhileWaitingIsRefused(t *testing.T) {
	l, _ := testDeliveries()
	x := Delivery{Webhook: "w", Live: true, Source: "203.0.113.7"}
	for range maxChecking {
		if c, _ := l.Begin(context.Background(), x); c == nil {
			t.Fatal("refused with no failure")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if c, left := l.Begin(ctx, x); c != nil || left <= 0 {
		t.Errorf("check %v, left %v; want none and a time", c, left)
	}
}
