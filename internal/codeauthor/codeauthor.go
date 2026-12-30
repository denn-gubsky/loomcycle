// Package codeauthor decides who may store new or changed code: the code_body
// of an agent (a team's own agent included) and the source of a code-js hook.
//
// A body runs in the server's own process, and one that means harm can end it
// for every tenant, so who may write one is the operator's to say for the
// whole deployment (RFC JF). This package holds the setting, the default it
// takes on an installation with one principal, and the short-lived cache of
// that default. Which caller is which is asked where the caller is known
// (internal/tools/builtin).
package codeauthor

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// EnvVar names the setting. It has no yaml form, so no config file or preset
// can open code authoring.
const EnvVar = "LOOMCYCLE_CODEJS_AUTHORING"

// Value is the widest group that may author code.
type Value string

const (
	// Admin: the operator of the deployment, outside a run.
	Admin Value = "admin"
	// Tenant: also a tenant's operators, outside a run.
	Tenant Value = "tenant"
	// Member: also members who are not isolated, and runs whose agent holds the
	// matching *_def_scopes grant.
	Member Value = "member"
)

// Parse reads the setting. "" is "not set". Anything else that is not a value
// is an error: a typo must not read as open, nor silently as closed.
func Parse(s string) (Value, error) {
	switch v := Value(strings.ToLower(strings.TrimSpace(s))); v {
	case "", Admin, Tenant, Member:
		return v, nil
	}
	return "", fmt.Errorf("%s: unknown value %q (want admin, tenant or member, or leave it unset)", EnvVar, s)
}

// Count is what the default is decided on.
type Count struct {
	// Principals is how many principals can sign in: open mode's caller, the
	// legacy token, each config principal and each live stored token.
	Principals int
	// Gate is whether a sign-in gate is configured: whoever it admits is a
	// principal, so it counts as more than one before anybody signed in.
	Gate bool
	// ClosedBefore is whether this deployment was ever seen with more than one
	// principal, or a gate, which the store remembers. A principal that goes
	// does not reopen the default: a member could end its own token, or wait
	// for one to expire, and store code as the only one left.
	ClosedBefore bool
}

func (c Count) single() bool { return !c.Gate && c.Principals <= 1 }

// Several reports more than one principal now, whatever was before.
func (c Count) Several() bool { return !c.single() }

// Decision is the value in effect and why.
type Decision struct {
	Value Value
	// Explicit: the setting named the value; Count is then not consulted.
	Explicit bool
	Count    Count
}

// Decide applies the default rule: an explicit value always wins; unset is
// Member while at most one principal exists, no gate is configured and neither
// was ever otherwise, and Admin from then on.
func Decide(explicit Value, c Count) Decision {
	if explicit != "" {
		return Decision{Value: explicit, Explicit: true, Count: c}
	}
	if c.single() && !c.ClosedBefore {
		return Decision{Value: Member, Count: c}
	}
	return Decision{Value: Admin, Count: c}
}

// Reason says why the value is in effect, for a person.
func (d Decision) Reason() string {
	const closed = ": closed; set the value explicitly to reopen"
	switch {
	case d.Explicit:
		return EnvVar + " is set"
	case d.Count.Gate:
		return EnvVar + " is not set and a sign-in gate is configured" + closed
	case !d.Count.single():
		return fmt.Sprintf("%s is not set and %d principals exist%s", EnvVar, d.Count.Principals, closed)
	case d.Count.ClosedBefore:
		return EnvVar + " is not set and this deployment has had more than one principal or a sign-in gate" + closed
	}
	return EnvVar + " is not set and at most one principal exists"
}

// OpenedForSeveral reports a value the operator opened by hand on a deployment
// others use too: any of them who may write code can then stop it for all.
func (d Decision) OpenedForSeveral() bool {
	return d.Explicit && d.Value != Admin && !d.Count.single()
}

// cacheTTL is how long the closed default is answered without a count. The open
// one is not kept at all: a replica that missed the message about the second
// principal would let code be stored for as long.
const cacheTTL = 30 * time.Second

// changedTimeout bounds the count PrincipalsChanged makes inside the call that
// changed them.
const changedTimeout = 5 * time.Second

// Policy answers the value in effect at each write of code. A nil one answers
// Admin, the closed value.
type Policy struct {
	explicit func() Value
	count    func(context.Context) (Count, error)
	remember func(context.Context) error
	log      *slog.Logger
	now      func() time.Time

	mu     sync.Mutex
	cached Decision
	until  time.Time
	gen    uint64
	logged *Decision
	// severalSeen: a count of this process found more than one principal. The
	// store's mark is what decides; this only says that the mark is there, or
	// is still to be written.
	severalSeen bool
}

// NewPolicy builds the policy. explicit returns the parsed setting now ("" =
// not set); count counts the principals now and then reads whether the default
// was closed before, in that order: a principal that came and went between the
// two is then remembered by the read. On an error it returns what it did count.
// remember stores that it is closed, for
// every replica and every later start. log takes the lines written when the
// value in effect changes.
func NewPolicy(explicit func() Value, count func(context.Context) (Count, error), remember func(context.Context) error, log *slog.Logger) *Policy {
	return &Policy{explicit: explicit, count: count, remember: remember, log: log, now: time.Now}
}

// counted is count, storing the first sight of more than one principal. A token
// that makes the second is marked where it is inserted
// (store.CodeAuthorStore.SetCodeAuthoringRule); this covers the configuration's
// principals and gates, and a store from before the mark. What a failed count
// did see counts too.
func (p *Policy) counted(ctx context.Context) (Count, error) {
	c, countErr := p.count(ctx)
	p.mu.Lock()
	p.severalSeen = p.severalSeen || !c.single()
	store := p.severalSeen && !c.ClosedBefore
	p.mu.Unlock()
	if !store {
		return c, countErr
	}
	c.ClosedBefore = true
	if err := p.remember(ctx); err != nil {
		// Closed all the same. Dropping the cache makes the next question
		// store it.
		p.Flush()
		if p.log != nil {
			p.log.ErrorContext(ctx, "code authoring: could not record that the default is closed; it stays closed on this replica until it is recorded", "err", err)
		}
	}
	return c, countErr
}

// InEffect returns the value in effect. An error means the principals could
// not be counted, or what is remembered of them not read: the caller refuses
// the write, since a store that cannot answer has not said the installation
// has one operator. The value beside the error is the closed one, and the next
// question counts again.
func (p *Policy) InEffect(ctx context.Context) (Decision, error) {
	if p == nil {
		return Decision{Value: Admin}, nil
	}
	if v := p.explicit(); v != "" {
		return Decide(v, Count{}), nil
	}
	p.mu.Lock()
	if p.now().Before(p.until) {
		d := p.cached
		p.mu.Unlock()
		return d, nil
	}
	gen := p.gen
	p.mu.Unlock()

	// Outside the lock: it reads the store.
	c, err := p.counted(ctx)
	if err != nil {
		return Decision{Value: Admin, Count: c}, fmt.Errorf("counting the principals that decide who may author code: %w", err)
	}
	d := Decide("", c)

	p.mu.Lock()
	// A flush while the count ran: the mark is still to be stored (counted), or
	// the principals changed. Answer this call, but count again for the next.
	if d.Value == Admin && p.gen == gen {
		p.cached, p.until = d, p.now().Add(cacheTTL)
	}
	p.mu.Unlock()
	p.noteChange(ctx, d)
	return d, nil
}

// Flush drops the cached default. Called where a token is minted, rotated or
// retired, on every replica, and on a config reload.
func (p *Policy) Flush() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.gen++
	p.until = time.Time{}
	p.mu.Unlock()
}

// PrincipalsChanged is Flush, called where the principals may have changed. It
// counts them there and then, so a second one is remembered though it goes
// before anybody asks who may author code, and so a value opened by hand is
// said to be open for several, which nothing else would count them for. Once
// both are settled it counts nothing.
func (p *Policy) PrincipalsChanged(ctx context.Context) {
	if p == nil {
		return
	}
	p.Flush()
	v := p.explicit()
	opened := v != "" && v != Admin
	p.mu.Lock()
	settled := p.severalSeen && (!opened || (p.logged != nil && p.logged.OpenedForSeveral()))
	p.mu.Unlock()
	if settled {
		return
	}
	// The request that changed them may be gone; what it did still counts.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changedTimeout)
	defer cancel()
	if _, err := p.Describe(ctx); err != nil && p.log != nil {
		p.log.WarnContext(ctx, "code authoring: could not check how many principals there are now", "err", err)
	}
}

// Describe is InEffect with the principals counted also when the setting is
// explicit, for a report. It logs the value when it differs from the last one
// logged.
func (p *Policy) Describe(ctx context.Context) (Decision, error) {
	if p == nil {
		return Decision{Value: Admin}, nil
	}
	v := p.explicit()
	if v == "" {
		return p.InEffect(ctx)
	}
	c, err := p.counted(ctx)
	if err != nil {
		// The value does not depend on the count, so it is still known.
		d := Decide(v, Count{})
		p.noteChange(ctx, d)
		return d, fmt.Errorf("counting the principals: %w", err)
	}
	d := Decide(v, c)
	p.noteChange(ctx, d)
	return d, nil
}

// noteChange logs the value in effect the first time, whenever it changes, and
// when a value opened by hand is first seen to be open for several principals.
// A count that failed or fell afterwards says nothing new.
func (p *Policy) noteChange(ctx context.Context, d Decision) {
	p.mu.Lock()
	same := p.logged != nil && p.logged.Value == d.Value && p.logged.Explicit == d.Explicit &&
		(p.logged.OpenedForSeveral() || !d.OpenedForSeveral())
	if !same {
		p.logged = &d
	}
	p.mu.Unlock()
	if same || p.log == nil {
		return
	}
	p.log.InfoContext(ctx, "code authoring: value in effect", "value", string(d.Value), "reason", d.Reason())
	if d.OpenedForSeveral() {
		p.log.WarnContext(ctx, "code authoring is open on a deployment with more than one principal: "+
			"a code body can end the server process, which every tenant shares", "value", string(d.Value), "setting", EnvVar)
	}
}
