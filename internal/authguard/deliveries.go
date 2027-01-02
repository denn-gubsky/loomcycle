package authguard

import (
	"context"
	"crypto/sha256"
	"net/netip"
	"time"
)

// The limit on inbound webhook deliveries that fail verification. It is the
// guard's own rule: FailureLimit failures of one address pause it for
// FailureWindow. Each failure is counted twice, because what a sender is told
// and what is checked must not go by the same count:
//
//   - By the name in the URL, tenant left out, whether or not a webhook takes its
//     deliveries. It decides only the answer to a delivery that failed
//     (DeliveryCheck.Paused), which is therefore the same for every name.
//   - By the webhook that was reached. It alone decides what is still checked
//     (Checks), so failures at another tenant's webhook of the same
//     name never cost this one's sender a right delivery.
const (
	// DeliveryAttack is this many failures in FailureWindow, all addresses
	// together. From then on...
	DeliveryAttack = 100
	// ...an address is paused at this many.
	DeliveryLimitInAttack = 3
	// DeliveryCap is the failures of one address at one webhook in a window
	// after which it is checked there only against a long secret. It is far
	// above what a sender with a wrong secret reaches, since other senders at
	// its address are then refused too.
	DeliveryCap = 1000
)

// What a paused address is still checked against goes by the length of the
// secret: the bytes of the resolved value as it is compared, so a hex secret
// counts its digits.
const (
	// minPausedSecret: a shorter one is not checked for a paused address.
	minPausedSecret = 16
	// minUncappedSecret: a shorter one is not checked after DeliveryCap
	// failures. One this long always is, so its senders are never refused for
	// another's failures. Length does not make a secret a good one: the guide
	// asks for random bytes.
	minUncappedSecret = 32
)

// Deliveries counts in this process alone, as the receiver's rate limit does:
// with several replicas an address has the limit on each.
type Deliveries struct {
	// webhooks is apart from names so that made-up names cannot push out the
	// count of a real webhook. Each is bounded as the guard's maps are.
	names, webhooks *Guard
	now             func() time.Time
}

// NewDeliveries builds the limit; now is time.Now when nil.
func NewDeliveries(now func() time.Time) *Deliveries {
	if now == nil {
		now = time.Now
	}
	// Guards with no store: Deliveries uses only what they keep in memory.
	return &Deliveries{names: New(nil, nil), webhooks: New(nil, nil), now: now}
}

// Delivery is what a failure is counted by.
type Delivery struct {
	// Name is the webhook as the sender names it, less the tenant: every tenant
	// prefix may reach one shared webhook.
	Name string
	// Webhook is the webhook the name reached, its owner included; "" for none.
	Webhook string
	// Source is the client address, through the trusted proxies. A delivery
	// with none is not limited.
	Source string
}

// addressKey is x's address at what; totalKey is what alone. They are hashed, so
// that a long name costs no more memory than a short one.
func (x Delivery) addressKey(what string) string { return deliveryKey(SourceBucket(x.Source), what) }
func totalKey(what string) string                { return deliveryKey("", what) }

// capKey is what counts towards DeliveryCap: unlike addressKey's count, also the
// failures of a paused address.
func (x Delivery) capKey() string { return x.addressKey(x.Webhook + "\x00cap") }

func deliveryKey(source, what string) string {
	sum := sha256.Sum256([]byte(source + "\x00" + what))
	return string(sum[:])
}

// DeliveryCheck is a delivery being verified.
type DeliveryCheck struct {
	// Paused is how long x's address stays paused at the name, 0 when it is not.
	// It is for the answer only.
	Paused time.Duration
	// limited: x's address is paused at the webhook. capped: it also has
	// DeliveryCap failures there.
	limited, capped bool

	l       *Deliveries
	x       Delivery
	release func()
}

// Begin is asked when x is about to be verified; Done must follow. Deliveries
// of one address to one webhook that arrive together may wait for each other,
// or all of them would be checked before the first failure counts. It returns
// nil when ctx ended in that wait.
func (l *Deliveries) Begin(ctx context.Context, x Delivery) *DeliveryCheck {
	c := &DeliveryCheck{l: l, x: x, release: func() {}}
	if x.Source == "" {
		return c
	}
	if x.Webhook != "" {
		key := x.addressKey(x.Webhook)
		release, ok := l.webhooks.takePlace(ctx, key)
		if !ok {
			release()
			return nil
		}
		now := l.now()
		c.release = release
		c.limited = l.webhooks.isPaused(key, now)
		c.capped = c.limited && l.webhooks.failures(x.capKey(), now) >= DeliveryCap
	}
	c.Paused = l.names.pausedFor(x.addressKey(x.Name), l.now())
	return c
}

// Checks reports whether the delivery may be compared with secret. Of several
// secrets each goes by its own length.
func (c *DeliveryCheck) Checks(secret string) bool {
	switch {
	case c.capped:
		return len(secret) >= minUncappedSecret
	case c.limited:
		return len(secret) >= minPausedSecret
	}
	return true
}

// Done ends the check. Calling it again does nothing.
func (c *DeliveryCheck) Done() { c.release() }

// Failure is what a failed verification led to at the webhook; all zero when the
// name reached none.
type Failure struct {
	// Paused: this failure paused the address there.
	Paused bool
	// Total is the failures there in the window, from every address.
	Total int
}

// Counted reports whether the failure was counted at the webhook: the address was
// not paused there. Only such a failure may be passed on to a store, as in
// countLocally: what a paused address sends has no limit, so it would fill the
// queue that the sign-in targets' failures share.
func (f Failure) Counted() bool { return f.Total > 0 }

// Notable reports whether the failure is one to tell the operator of: it paused
// an address, or the webhook's failures reached DeliveryAttack. After that no
// other is until the window ends, so a webhook has at most
// DeliveryAttack/FailureLimit+1 in one.
func (f Failure) Notable() bool {
	return f.Total == DeliveryAttack || f.Paused && f.Total < DeliveryAttack
}

// Failed counts the delivery as one that did not verify, or was refused
// unchecked, and ends the check.
func (c *DeliveryCheck) Failed() (f Failure) {
	// Released last: the next check must see this failure.
	defer c.Done()
	if c.x.Source == "" {
		return f
	}
	now := c.l.now()
	// What an address sends while paused does not prolong its pause.
	if name := c.x.addressKey(c.x.Name); !c.l.names.isPaused(name, now) {
		total := c.l.names.addFailure(totalKey(c.x.Name), now, 0)
		c.l.names.addFailure(name, now, deliveryLimit(total))
	}
	if c.x.Webhook == "" {
		return f
	}
	g, key := c.l.webhooks, c.x.addressKey(c.x.Webhook)
	g.addFailure(c.x.capKey(), now, 0)
	if g.isPaused(key, now) {
		return f
	}
	f.Total = g.addFailure(totalKey(c.x.Webhook), now, 0)
	limit := deliveryLimit(f.Total)
	f.Paused = g.addFailure(key, now, limit) >= limit
	return f
}

// deliveryLimit is the failures an address is paused at where total were counted
// from all of them.
func deliveryLimit(total int) int {
	if total >= DeliveryAttack {
		return DeliveryLimitInAttack
	}
	return FailureLimit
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
