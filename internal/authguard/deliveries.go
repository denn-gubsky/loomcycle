package authguard

import (
	"context"
	"crypto/sha256"
	"net/netip"
	"time"
)

// The limit on inbound webhook deliveries that fail verification. It is the
// guard's own rule, one address paused for FailureWindow at FailureLimit
// failures, asked for each webhook apart: a forge sends many tenants' webhooks
// from the same few addresses, so one webhook with a wrong secret must not pause
// them for the others.
//
// Only an address that fails is ever paused, and only by its own failure. A
// webhook whose deliveries fail from many addresses at once therefore refuses no
// one else: it allows each address fewer failures.
const (
	// DeliveryAttack is this many failures at one webhook in FailureWindow, all
	// addresses together. From then on...
	DeliveryAttack = 100
	// ...an address is paused at this many.
	DeliveryLimitInAttack = 3
)

// Deliveries counts in this process alone, as the receiver's rate limit does:
// with several replicas an address has the limit on each. What it holds is
// bounded as the guard's maps are.
type Deliveries struct {
	// absent counts deliveries to names that take none. It is apart from live so
	// that made-up names cannot push out the count of a real webhook.
	live, absent *Guard
	now          func() time.Time
}

// NewDeliveries builds the limit; now is time.Now when nil.
func NewDeliveries(now func() time.Time) *Deliveries {
	if now == nil {
		now = time.Now
	}
	// Guards with no store: Deliveries uses only what they keep in memory.
	return &Deliveries{live: New(nil, nil), absent: New(nil, nil), now: now}
}

// Delivery is what a failure is counted by.
type Delivery struct {
	// Webhook names the webhook, or for a name that takes no deliveries the
	// requested one. Nothing is limited when it is "".
	Webhook string
	// Live: the webhook exists and takes deliveries. The limit is the same
	// either way, so that it does not tell the two apart.
	Live bool
	// Source is the client address, through the trusted proxies. A delivery
	// with none is not limited.
	Source string
}

func (x Delivery) limited() bool { return x.Webhook != "" && x.Source != "" }

// keys are the key of x's address at its webhook, and of the webhook alone.
// Hashed, so that a long name costs no more memory than a short one.
func (x Delivery) keys() (source, webhook string) {
	hash := func(kind, v string) string {
		sum := sha256.Sum256([]byte(kind + "\x00" + v))
		return string(sum[:])
	}
	return hash("source", SourceBucket(x.Source)+"\x00"+x.Webhook), hash("webhook", x.Webhook)
}

func (l *Deliveries) guard(x Delivery) *Guard {
	if x.Live {
		return l.live
	}
	return l.absent
}

// Paused is how long x's address stays paused for its webhook, 0 when it is not.
func (l *Deliveries) Paused(x Delivery) time.Duration {
	if !x.limited() {
		return 0
	}
	key, _ := x.keys()
	return l.guard(x).pausedFor(key, l.now())
}

// DeliveryCheck is a delivery being verified.
type DeliveryCheck struct {
	l       *Deliveries
	x       Delivery
	release func()
}

// Begin is asked when x is about to be verified; Done must follow. Deliveries
// of one address to one webhook that arrive together may wait for each other, or
// all of them would be checked before the first failure counts. A nil check says
// not to verify x: its address is paused, or ctx ended. left is then how long to
// stay away, never 0.
func (l *Deliveries) Begin(ctx context.Context, x Delivery) (c *DeliveryCheck, left time.Duration) {
	c = &DeliveryCheck{l: l, x: x, release: func() {}}
	if !x.limited() {
		return c, 0
	}
	g := l.guard(x)
	key, _ := x.keys()
	release, ok := g.takePlace(ctx, key)
	if left = g.pausedFor(key, l.now()); left > 0 || !ok {
		release()
		return nil, max(left, time.Second)
	}
	c.release = release
	return c, 0
}

// Done ends the check. Calling it again does nothing.
func (c *DeliveryCheck) Done() { c.release() }

// Failure is what a failed verification led to.
type Failure struct {
	// Paused is how long the address is now refused, 0 when it is not.
	Paused time.Duration
	// Total is the failures at the webhook in the window, from every address.
	Total int
}

// Notable reports whether the failure is one to tell the operator of: it paused
// an address, or the webhook's failures reached DeliveryAttack. After that no
// other is until the window ends, so a webhook has at most
// DeliveryAttack/FailureLimit+1 in one.
func (f Failure) Notable() bool {
	return f.Total == DeliveryAttack || f.Paused > 0 && f.Total < DeliveryAttack
}

// Failed counts the delivery as one that did not verify, and ends the check.
func (c *DeliveryCheck) Failed() Failure {
	// Released last: the next check must see this failure.
	defer c.Done()
	if !c.x.limited() {
		return Failure{}
	}
	g, now := c.l.guard(c.x), c.l.now()
	source, webhook := c.x.keys()
	f := Failure{Total: g.addFailure(webhook, now, 0)}
	limit := FailureLimit
	if f.Total >= DeliveryAttack {
		limit = DeliveryLimitInAttack
	}
	if g.addFailure(source, now, limit) >= limit {
		f.Paused = FailureWindow
	}
	return f
}

// SourceBucket is the bucket a client address is limited in: an IPv4 address
// itself, an IPv6 address's /64 (one host usually holds a whole /64, so
// per-address buckets would let it rotate through 2^64 of them). A v4-in-v6
// address is unmapped first. Audit records keep the full address; only limits
// group. Every limit by address goes through this one function so they cannot
// disagree.
func SourceBucket(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap()
	if a.Is6() {
		return netip.PrefixFrom(a, 64).Masked().String()
	}
	return a.String()
}
