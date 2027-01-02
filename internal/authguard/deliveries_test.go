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
	if f := fails(l, x, FailureLimit-1); f.Paused || paused(l, x) != 0 {
		t.Error("paused below the limit")
	}
	if f := fails(l, x, 1); !f.Paused || paused(l, x) != FailureWindow {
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

// The answer must not tell a name that reaches a webhook from one that does not.
func TestDeliveries_CountsNothingOfAPausedAddress(t *testing.T) {
	l, clock := testDeliveries()
	counted := func(x Delivery, n int) (c int) {
		for range n {
			if fails(l, x, 1).Counted() {
				c++
			}
		}
		return c
	}
	x := Delivery{Name: "gh", Webhook: "acme:gh", Source: "203.0.113.7"}
	if n := counted(x, DeliveryCap+5); n != FailureLimit {
		t.Errorf("%d counted, want %d", n, FailureLimit)
	}
	other := x
	other.Source = "203.0.113.8"
	if counted(other, 1) != 1 {
		t.Error("another address's failure was not counted")
	}
	for what, none := range map[string]Delivery{"no webhook": {Name: "gh", Source: "203.0.113.9"}, "no address": {Name: "gh", Webhook: "acme:gh"}} {
		if counted(none, 1) != 0 {
			t.Errorf("%s: counted", what)
		}
	}
	clock.t = clock.t.Add(FailureWindow)
	if counted(x, 1) != 1 {
		t.Error("not counted after the pause")
	}
}

func TestDeliveries_PausesANameAlikeWhateverItReaches(t *testing.T) {
	// What the failures reached: nothing, one webhook, or one of many tenants'.
	for what, reach := range map[string]func(i int) string{
		"none":    func(int) string { return "" },
		"one":     func(int) string { return "acme:gh" },
		"by turn": func(i int) string { return []string{"", "acme:gh", "beta:gh"}[i%3] },
	} {
		l, _ := testDeliveries()
		for i := range 3 * FailureLimit {
			x := Delivery{Name: "gh", Webhook: reach(i), Source: "203.0.113.7"}
			if got, want := paused(l, x) != 0, i >= FailureLimit; got != want {
				t.Fatalf("%s: after %d failures paused = %v, want %v", what, i, got, want)
			}
			fails(l, x, 1)
		}
	}
}

// Failures at one tenant's webhook cost a sender nothing at another's of the
// same name.
func TestDeliveries_LimitsOnlyTheWebhookThatTheFailuresReached(t *testing.T) {
	l, _ := testDeliveries()
	x := Delivery{Name: "gh", Webhook: "acme:gh", Source: "203.0.113.7"}
	fails(l, x, DeliveryCap)
	fails(l, Delivery{Name: "gh", Source: x.Source}, DeliveryCap)
	if c := l.Begin(context.Background(), x); !c.limited || !c.capped {
		t.Errorf("acme's: limited %v, capped %v; want both", c.limited, c.capped)
	}
	x.Webhook = "beta:gh"
	if c := l.Begin(context.Background(), x); c.limited || c.capped {
		t.Errorf("beta's: limited %v, capped %v; want neither", c.limited, c.capped)
	}
}

// A paused address's failures still count towards the cap, and after the pause
// it starts anew.
func TestDeliveries_CapsAPausedAddressForTheWindow(t *testing.T) {
	l, clock := testDeliveries()
	x := Delivery{Name: "gh", Webhook: "acme:gh", Source: "203.0.113.7"}
	state := func() [2]bool {
		c := l.Begin(context.Background(), x)
		defer c.Done()
		return [2]bool{c.limited, c.capped}
	}
	for _, step := range []struct {
		more int
		want [2]bool
	}{{FailureLimit - 1, [2]bool{false, false}}, {1, [2]bool{true, false}}, {DeliveryCap - FailureLimit - 1, [2]bool{true, false}}, {1, [2]bool{true, true}}} {
		fails(l, x, step.more)
		if got := state(); got != step.want {
			t.Errorf("after %d more failures limited, capped = %v, want %v", step.more, got, step.want)
		}
	}
	clock.t = clock.t.Add(FailureWindow)
	if got := state(); got != [2]bool{} {
		t.Errorf("after the window limited, capped = %v", got)
	}
}

func TestDeliveryCheck_ChecksASecretByItsLengthInBytes(t *testing.T) {
	l, _ := testDeliveries()
	x := Delivery{Name: "gh", Webhook: "acme:gh", Source: "203.0.113.7"}
	done := 0
	for _, step := range []struct{ failures, least int }{
		{FailureLimit - 1, 0}, {FailureLimit, 16}, {DeliveryCap - 1, 16}, {DeliveryCap, 32}, {3 * DeliveryCap, 32},
	} {
		fails(l, x, step.failures-done)
		done = step.failures
		c := l.Begin(context.Background(), x)
		for _, length := range []int{1, 15, 16, 31, 32, 64} {
			if got, want := c.Checks(strings.Repeat("s", length)), length >= step.least; got != want {
				t.Errorf("after %d failures a secret of %d bytes: checked %v, want %v", step.failures, length, got, want)
			}
		}
		if !c.Checks(strings.Repeat("é", 16)) { // 32 bytes
			t.Errorf("after %d failures a secret is judged by its characters, not its bytes", step.failures)
		}
		c.Done()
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
		return Delivery{Name: "w", Webhook: "w", Source: fmt.Sprintf("10.0.%d.%d", i/250, i%250)}
	}
	earlier := Delivery{Name: "w", Webhook: "w", Source: "192.0.2.1"}
	fails(l, earlier, DeliveryLimitInAttack)
	for i := range DeliveryAttack {
		fails(l, at(i), 1)
	}
	if paused(l, earlier) != 0 || paused(l, Delivery{Name: "w", Source: "192.0.2.2"}) != 0 {
		t.Error("an address was paused by failures of others")
	}
	if f := fails(l, at(1000), DeliveryLimitInAttack); !f.Paused {
		t.Errorf("a new address may fail more than %d times", DeliveryLimitInAttack)
	}
	if f := fails(l, Delivery{Name: "other", Webhook: "other", Source: "192.0.2.3"}, DeliveryLimitInAttack); f.Paused {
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
	real := Delivery{Name: "w", Webhook: "acme:w", Source: "203.0.113.7"}
	fails(l, real, FailureLimit-1)
	for i := range pausedMax + 500 {
		fails(l, Delivery{Name: fmt.Sprint(i, strings.Repeat("x", 100)), Source: real.Source}, 1)
	}
	if n := len(l.names.failed); n > pausedMax {
		t.Errorf("%d counts are kept, want at most %d", n, pausedMax)
	}
	for k := range l.names.failed {
		if len(k) != 32 {
			t.Fatalf("a key of %d bytes is kept", len(k))
		}
	}
	// The count of the real webhook was not pushed out.
	if f := fails(l, real, 1); !f.Paused {
		t.Error("made-up names reset the count of a real webhook")
	}
	if n := len(l.names.checking) + len(l.webhooks.checking); n != 0 {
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
			c := l.Begin(context.Background(), Delivery{Name: "w", Webhook: "w", Source: "203.0.113.7"})
			if !c.limited {
				unpaused.Add(1)
			}
			time.Sleep(time.Millisecond)
			if c.Failed().Paused {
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
	x := Delivery{Name: "w", Webhook: "w", Source: "203.0.113.7"}
	for range maxChecking {
		l.Begin(context.Background(), x)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if c := l.Begin(ctx, x); c != nil {
		t.Error("a check began with no place")
	}
}
