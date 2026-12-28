// Package codeslots limits how many code-js bodies run at once.
//
// goja looks at an interrupt between JavaScript instructions only. One long call
// into native code (a regular expression that backtracks, JSON.stringify of a
// very deep value) runs on after the budget ends or the run is cancelled, and so
// does goja's parser, which knows no interrupt at all. Go cannot stop the
// goroutine they run on. So a body runs on its own goroutine, whoever waits for
// it stops waiting a moment after the interrupt, and the slot it holds until it
// has really ended is what bounds the harm.
package codeslots

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"runtime/debug"
	"sync"
	"time"
)

// Grace is how long an interrupted body may take to stop before nobody waits
// for it any more.
const Grace = 2 * time.Second

// ErrAbandoned: the body was interrupted and did not stop.
var ErrAbandoned = errors.New("the body did not stop when it was interrupted")

// ErrNoSlot: the body was not started, since too many already run.
var ErrNoSlot = errors.New("not started: too many code bodies run")

// Set holds the pools of a server. A body takes a slot before it is compiled or
// started and gives it back when it has really ended, so a pool's limits hold
// for running and abandoned bodies together. An abandoned body holds a core,
// some for good, and only a restart ends those.
//
// Each kind has a pool of its own, so that agents cannot use up the slots of
// hooks, which may be what guards a tool call. In each, one tenant has at most a
// quarter of the slots.
//
// A server makes one set and gives it to everything that runs a body: the cores
// are shared, so a set per provider, of which there may be several, would
// multiply the limits.
type Set struct {
	Agents      *Pool // agent turns
	Hooks       *Pool // hook calls
	Definitions *Pool // compiling an agent's or a hook's code when it is saved
}

// New returns the pools for this machine. A tenant has 8 slots for agent turns
// and 8 for hooks: that many runs a server admits at once by default, so a turn
// waits for a slot only beyond that, and an honest body holds one for
// milliseconds. On fewer than 16 cores it has half as many slots as there are
// cores, since each may turn into a core that is busy for good, but no fewer
// than 4: with fewer, two or three slow hooks of an honest tenant would have its
// next tool call refused.
func New() *Set {
	perTenant := tenantSlots(runtime.GOMAXPROCS(0))
	return &Set{
		Agents:      NewPool("agent", perTenant, 4*perTenant),
		Hooks:       NewPool("hook", perTenant, 4*perTenant),
		Definitions: NewPool("definition", 2, 8),
	}
}

func tenantSlots(cores int) int { return min(max(cores/2, 4), 8) }

// Abandoned is how many abandoned bodies run now, by kind.
func (s *Set) Abandoned() map[string]int {
	n := map[string]int{}
	for _, p := range []*Pool{s.Agents, s.Hooks, s.Definitions} {
		n[p.kind] = p.Abandoned()
	}
	return n
}

// Pool limits the bodies of one kind that run at once, per tenant and in all.
type Pool struct {
	kind             string
	perTenant, total int

	mu      sync.Mutex
	all     usage
	tenants map[string]usage // no entry for a tenant without a body
	changed chan struct{}    // closed and replaced whenever a count changes
}

// usage counts bodies that have not ended; abandoned ones are in running too.
type usage struct{ running, abandoned int }

// NewPool returns a pool with these limits.
func NewPool(kind string, perTenant, total int) *Pool {
	return &Pool{kind: kind, perTenant: perTenant, total: total, tenants: map[string]usage{}, changed: make(chan struct{})}
}

// add changes the counts of a tenant and of the pool. p.mu is held.
func (p *Pool) add(tenant string, running, abandoned int) {
	u := p.tenants[tenant]
	u.running += running
	u.abandoned += abandoned
	if p.tenants[tenant] = u; u.running == 0 {
		delete(p.tenants, tenant)
	}
	p.all.running += running
	p.all.abandoned += abandoned
	close(p.changed)
	p.changed = make(chan struct{})
}

// Abandoned is how many abandoned bodies are still running.
func (p *Pool) Abandoned() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.all.abandoned
}

// Acquire takes a slot for one body of tenant, waiting up to wait for one. It
// returns ErrNoSlot when none comes free, at once when abandoned bodies hold
// all it may have, and ctx's error when ctx ends first.
func (p *Pool) Acquire(ctx context.Context, tenant string, wait time.Duration) (*Slot, error) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		p.mu.Lock()
		own := p.tenants[tenant]
		if own.running < p.perTenant && p.all.running < p.total {
			p.add(tenant, 1, 0)
			p.mu.Unlock()
			return &Slot{pool: p, tenant: tenant}, nil
		}
		all, changed := p.all, p.changed
		p.mu.Unlock()
		if own.abandoned >= p.perTenant {
			return nil, fmt.Errorf("%w: %d of this tenant did not stop when their time was up; it can run no other until one ends or the server restarts", ErrNoSlot, own.abandoned)
		}
		if all.abandoned >= p.total {
			return nil, fmt.Errorf("%w: %d did not stop when their time was up; the server can run no other until one ends or it restarts", ErrNoSlot, all.abandoned)
		}
		select {
		case <-changed:
		case <-timer.C:
			return nil, fmt.Errorf("%w: no slot came free within %s", ErrNoSlot, wait.Round(time.Millisecond))
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Running is how many slots are taken, by abandoned bodies too.
func (p *Pool) Running() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.all.running
}

// Slot is the right to run one body.
type Slot struct {
	pool   *Pool
	tenant string
	used   bool
}

// Close gives back a slot whose Run was not called; after Run it does nothing.
func (s *Slot) Close() {
	if !s.used {
		s.used = true
		s.add(-1, 0)
	}
}

func (s *Slot) add(running, abandoned int) {
	s.pool.mu.Lock()
	defer s.pool.mu.Unlock()
	s.pool.add(s.tenant, running, abandoned)
}

// Run calls body on its own goroutine and waits for it. interrupted must be
// closed once body was told to stop, or should not be waited for any more. When
// body does not end within Grace after that, Run returns ErrAbandoned and body
// keeps its goroutine, a processor core, its memory and the slot until the
// native call it is in returns: the caller must neither read nor write anything
// body writes. A panic in body is returned as an error.
func (s *Slot) Run(ctx context.Context, what string, interrupted <-chan struct{}, body func()) error {
	s.used = true
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		var err error
		defer func() {
			if p := recover(); p != nil {
				slog.ErrorContext(ctx, "code-js body panicked; recovered",
					"body", what, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
				err = fmt.Errorf("the JavaScript engine panicked: %v", p)
			}
			done <- err
		}()
		body()
	}()

	select {
	case err := <-done:
		s.add(-1, 0)
		return err
	case <-interrupted:
	}
	grace := time.NewTimer(Grace)
	defer grace.Stop()
	select {
	case err := <-done:
		s.add(-1, 0)
		return err
	case <-grace.C:
	}
	s.add(0, 1)
	slog.WarnContext(ctx, "code-js body did not stop when interrupted; it uses a processor core until its native call ends",
		"body", what, "tenant", s.tenant, "abandoned_running", s.pool.Abandoned())
	go func() {
		<-done
		s.add(-1, -1)
		slog.InfoContext(ctx, "abandoned code-js body ended",
			"body", what, "tenant", s.tenant, "after", time.Since(start).Round(time.Millisecond), "abandoned_running", s.pool.Abandoned())
	}()
	return ErrAbandoned
}
