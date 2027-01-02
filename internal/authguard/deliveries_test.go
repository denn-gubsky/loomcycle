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
func fails(l *Deliveries, x Delivery, n int) (f Failure) {
	for range n {
		f = l.Begin(context.Background(), x).Failed()
	}
	return f
}

// paused is how long x's address is paused.
func paused(l *Deliveries, x Delivery) time.Duration {
	c := l.Begin(context.Background(), x)
	defer c.Done()
	return c.Paused
}

func TestDeliveries_PausesTheAddressThatFailsAtThatNameAlone(t *testing.T) {
	l, clock := testDeliveries()
	x := Delivery{Name: "gh", Webhook: "acme:gh", Source: "203.0.113.7"}
	if f := fails(l, x, FailureLimit-1); f.Paused != 0 || paused(l, x) != 0 {
		t.Error("paused below the limit")
	}
	if f := fails(l, x, 1); f.Paused != FailureWindow || paused(l, x) != FailureWindow {
		t.Errorf("at the limit paused for %v, want %v", paused(l, x), FailureWindow)
	}
	for name, other := range map[string]Delivery{
		"another address": {Name: x.Name, Webhook: x.Webhook, Source: "203.0.113.8"},
		"another name":    {Name: "gl", Webhook: x.Webhook, Source: x.Source},
		"no address":      {Name: x.Name, Webhook: x.Webhook},
	} {
		if paused(l, other) != 0 {
			t.Errorf("%s is paused too", name)
		}
	}
	// What the address sends while paused does not prolong it.
	clock.t = clock.t.Add(FailureWindow - time.Second)
	fails(l, x, FailureLimit)
	clock.t = clock.t.Add(time.Second)
	if left := paused(l, x); left != 0 {
		t.Errorf("still paused for %v after the window", left)
	}
}

// The pause must not tell a name that reaches a webhook from one that does not.
func TestDeliveries_LimitsANameAlikeWhateverItReaches(t *testing.T) {
	for _, webhook := range []string{"", "static::gh", "acme:gh"} {
		l, _ := testDeliveries()
		for i := range FailureLimit {
			reached := ""
			if i%2 == 0 {
				reached = webhook
			}
			fails(l, Delivery{Name: "gh", Webhook: reached, Source: "203.0.113.7"}, 1)
		}
		for _, reached := range []string{"", webhook} {
			if paused(l, Delivery{Name: "gh", Webhook: reached, Source: "203.0.113.7"}) == 0 {
				t.Errorf("failures at %q: a delivery that reaches %q is not paused", webhook, reached)
			}
		}
	}
}

// One host holds a whole IPv6 /64.
func TestDeliveries_TakesAnIPv6AddressByItsNetwork(t *testing.T) {
	l, _ := testDeliveries()
	for i := range FailureLimit {
		fails(l, Delivery{Name: "w", Source: fmt.Sprintf("2001:db8::%x", i+1)}, 1)
	}
	if paused(l, Delivery{Name: "w", Source: "2001:db8::ffff"}) == 0 {
		t.Error("addresses of one /64 are counted apart")
	}
}

// Failures from many addresses lower what each may fail, and pause no address
// that has not failed since.
func TestDeliveries_ManyFailingAddressesPauseOnlyThemselves(t *testing.T) {
	l, _ := testDeliveries()
	at := func(i int) Delivery {
		return Delivery{Name: "w", Source: fmt.Sprintf("10.0.%d.%d", i/250, i%250)}
	}
	earlier := Delivery{Name: "w", Source: "192.0.2.1"}
	fails(l, earlier, DeliveryLimitInAttack)
	for i := range DeliveryAttack {
		fails(l, at(i), 1)
	}
	if paused(l, earlier) != 0 || paused(l, Delivery{Name: "w", Source: "192.0.2.2"}) != 0 {
		t.Error("an address was paused by failures of others")
	}
	if f := fails(l, at(1000), DeliveryLimitInAttack); f.Paused == 0 {
		t.Errorf("a new address may fail more than %d times", DeliveryLimitInAttack)
	}
	if f := fails(l, Delivery{Name: "other", Source: "192.0.2.3"}, DeliveryLimitInAttack); f.Paused != 0 {
		t.Error("another name's limit was lowered")
	}
}

func TestDeliveries_TellsTheOperatorOfWebhooksAFewTimes(t *testing.T) {
	for webhook, most := range map[string]int{"acme:w": DeliveryAttack/FailureLimit + 1, "": 0} {
		l, _ := testDeliveries()
		told := 0
		for i := range 500 {
			for range FailureLimit {
				if fails(l, Delivery{Name: "w", Webhook: webhook, Source: fmt.Sprintf("10.0.%d.%d", i/250, i%250)}, 1).Notable() {
					told++
				}
			}
		}
		if told > most || most > 0 && told == 0 {
			t.Errorf("webhook %q: told %d times, want at most %d", webhook, told, most)
		}
	}
}

func TestDeliveries_MemoryStaysBoundedUnderMadeUpNames(t *testing.T) {
	l, _ := testDeliveries()
	for i := range pausedMax + 500 {
		fails(l, Delivery{Name: fmt.Sprint(i, strings.Repeat("x", 100)), Source: "203.0.113.7"}, 1)
	}
	if n := len(l.g.failed); n > pausedMax {
		t.Errorf("%d counts are kept, want at most %d", n, pausedMax)
	}
	for k := range l.g.failed {
		if len(k) != 32 {
			t.Fatalf("a key of %d bytes is kept", len(k))
		}
	}
	if n := len(l.g.checking); n != 0 {
		t.Errorf("%d checks are still held", n)
	}
}

// Of deliveries that arrive together, only so many are checked before the first
// failure counts, and one of them pauses the address.
func TestDeliveries_ABurstIsNotCheckedWholeBeforeThePause(t *testing.T) {
	l, _ := testDeliveries()
	var unpaused, pauses atomic.Int64
	var wg sync.WaitGroup
	for range 300 {
		wg.Go(func() {
			c := l.Begin(context.Background(), Delivery{Name: "w", Source: "203.0.113.7"})
			if c.Paused == 0 {
				unpaused.Add(1)
			}
			time.Sleep(time.Millisecond)
			if c.Failed().Paused > 0 {
				pauses.Add(1)
			}
		})
	}
	wg.Wait()
	if most := int64(FailureLimit - 1 + maxChecking); unpaused.Load() > most {
		t.Errorf("%d checked before the pause, want at most %d", unpaused.Load(), most)
	}
	if pauses.Load() == 0 {
		t.Error("the address was not paused")
	}
}

func TestDeliveries_ACallerGoneWhileWaitingIsNotChecked(t *testing.T) {
	l, _ := testDeliveries()
	x := Delivery{Name: "w", Source: "203.0.113.7"}
	for range maxChecking {
		l.Begin(context.Background(), x)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if c := l.Begin(ctx, x); c != nil {
		t.Error("a check began with no place")
	}
}
