package authguard

import (
	"context"
	"crypto/sha256"
	"net/netip"
	"strings"
	"time"
)

// The limit on inbound webhook deliveries that fail verification. It is the
// guard's own rule, one address paused for FailureWindow at FailureLimit
// failures, asked for each webhook name apart.
//
// A pause is not a refusal by itself: many senders can share an address (a
// forge's pool, a NAT, a proxy), so the receiver goes on checking a paused
// address where it safely can (DeliveryCheck.Paused). Only an address's own
// failures pause it; failures from many addresses lower what each may fail.
const (
	// DeliveryAttack is this many failures at one name in FailureWindow, all
	// addresses together. From then on...
	DeliveryAttack = 100
	// ...an address is paused at this many.
	DeliveryLimitInAttack = 3
)

// Deliveries counts in this process alone, as the receiver's rate limit does:
// with several replicas an address has the limit on each. What it holds is
// bounded as the guard's maps are.
type Deliveries struct {
	g   *Guard
	now func() time.Time
}

// NewDeliveries builds the limit; now is time.Now when nil.
func NewDeliveries(now func() time.Time) *Deliveries {
	if now == nil {
		now = time.Now
	}
	// A guard with no store: Deliveries uses only what it keeps in memory.
	return &Deliveries{g: New(nil, nil), now: now}
}

// Delivery is what a failure is counted by.
type Delivery struct {
	// Name is the webhook as the sender names it, less the tenant: every tenant
	// prefix may reach one shared webhook. It is all that the limit goes by, so
	// a name has the same limit whether a webhook takes its deliveries or not.
	Name string
	// Webhook is the webhook the name reached, "" for none. Only what the
	// operator is told goes by it.
	Webhook string
	// Source is the client address, through the trusted proxies. A delivery
	// with none is not limited.
	Source string
}

// deliveryKey is hashed, so that a long name costs no more memory than a short
// one.
func deliveryKey(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return string(sum[:])
}

func (x Delivery) sourceKey() string {
	return deliveryKey("source", SourceBucket(x.Source), x.Name)
}

// DeliveryCheck is a delivery being verified.
type DeliveryCheck struct {
	// Paused is how long x's address stays paused, 0 when it is not. The
	// receiver decides what it still checks then.
	Paused  time.Duration
	l       *Deliveries
	x       Delivery
	release func()
}

// Begin is asked when x is about to be verified; Done must follow. Deliveries
// of one address to one name that arrive together may wait for each other, or
// all of them would be checked before the first failure counts. It returns nil
// when ctx ended in that wait.
func (l *Deliveries) Begin(ctx context.Context, x Delivery) *DeliveryCheck {
	if x.Source == "" {
		return &DeliveryCheck{l: l, x: x, release: func() {}}
	}
	key := x.sourceKey()
	release, ok := l.g.takePlace(ctx, key)
	if !ok {
		release()
		return nil
	}
	return &DeliveryCheck{Paused: l.g.pausedFor(key, l.now()), l: l, x: x, release: release}
}

// Done ends the check. Calling it again does nothing.
func (c *DeliveryCheck) Done() { c.release() }

// Failure is what a failed verification led to.
type Failure struct {
	// Paused is how long the address is paused from now on, 0 when this failure
	// did not pause it.
	Paused time.Duration
	// Total is the failures at the webhook in the window, from every address.
	// It is 0 when the name reached none.
	Total int
}

// Notable reports whether the failure is one to tell the operator of: it paused
// an address, or the webhook's failures reached DeliveryAttack. After that no
// other is until the window ends, so a webhook has at most DeliveryAttack in
// one, and that only if each was the last failure of another address.
func (f Failure) Notable() bool {
	return f.Total == DeliveryAttack || f.Paused > 0 && f.Total > 0 && f.Total < DeliveryAttack
}

// Failed counts the delivery as one that did not verify, and ends the check. A
// paused address's failures do not count, so its pause ends in time however
// many it sends.
func (c *DeliveryCheck) Failed() Failure {
	// Released last: the next check must see this failure.
	defer c.Done()
	g, now := c.l.g, c.l.now()
	// Asked again: another check that began with this one may have paused it.
	if c.x.Source == "" || c.Paused > 0 || g.isPaused(c.x.sourceKey(), now) {
		return Failure{}
	}
	var f Failure
	if c.x.Webhook != "" {
		f.Total = g.addFailure(deliveryKey("webhook", c.x.Webhook), now, 0)
	}
	limit := FailureLimit
	if g.addFailure(deliveryKey("name", c.x.Name), now, 0) >= DeliveryAttack {
		limit = DeliveryLimitInAttack
	}
	if g.addFailure(c.x.sourceKey(), now, limit) >= limit {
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
