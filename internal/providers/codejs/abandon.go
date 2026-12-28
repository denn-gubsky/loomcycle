package codejs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/dlclark/regexp2"
)

// goja looks at an interrupt between JavaScript instructions only. One long call
// into native code (a regular expression that backtracks, JSON.stringify of a
// very deep value) runs on after the budget ends or the run is cancelled, and
// Go cannot stop the goroutine it runs on. So the body runs on its own
// goroutine, and whoever waits for it stops waiting a moment after the
// interrupt.
const (
	// abandonGrace is how long an interrupted body may take to stop before
	// nobody waits for it any more.
	abandonGrace = 2 * time.Second

	// maxStretch bounds the JavaScript between two tool calls. It holds however
	// large the run's budget is, for the sake of matchTimeout. A turn replays the
	// stretches before the new one, and each has this long again.
	maxStretch = 5 * time.Minute

	// matchTimeout ends a match of goja's backtracking regular-expression
	// engine, so an abandoned one frees its core. goja reports a match that
	// timed out as "no match", which a body would act on, so it must end only
	// after the turn was interrupted and abandoned: later than maxStretch.
	matchTimeout = maxStretch + abandonGrace + 3*time.Second
)

// The engine reads its default when goja compiles a pattern, and goja offers no
// way to set it for one runtime. Nothing else in the process uses the engine.
func init() { regexp2.DefaultMatchTimeout = matchTimeout }

// ErrAbandoned: the body was interrupted and did not stop.
var ErrAbandoned = errors.New("the body did not stop when it was interrupted")

// ErrNoSlot: the body was not started, since too many already run.
var ErrNoSlot = errors.New("not started: too many code bodies run")

// The pools of the process. A body takes a slot before it starts and gives it
// back when it has really ended, so a pool's limits hold for running and
// abandoned bodies together. An abandoned body holds a core, some for good, and
// only a restart ends those.
//
// Each kind has a pool of its own, so that agents cannot use up the slots of
// hooks, which may be what guards a tool call. In each, one tenant has at most a
// quarter of the slots. 8 is the number of runs a server admits at once by
// default, so a turn waits for a slot only beyond that; an honest body holds one
// for milliseconds.
//
// They are global on purpose, like internal/safego's panic counter: the cores
// are the process's, and a server may build several code-js providers, also
// while it runs. A pool in each would multiply the limits.
var pools = map[string]*Pool{
	"agent":             NewPool(8, 32),
	"hook":              NewPool(8, 32),
	"hook_registration": NewPool(2, 8),
}

// AgentPool, HookPool and RegistrationPool hold agent turns, hook calls and the
// evaluation of a hook body that is being registered.
func AgentPool() *Pool        { return pools["agent"] }
func HookPool() *Pool         { return pools["hook"] }
func RegistrationPool() *Pool { return pools["hook_registration"] }

// AbandonedBodies is how many abandoned bodies run now, by kind.
func AbandonedBodies() map[string]int {
	n := make(map[string]int, len(pools))
	for kind, p := range pools {
		n[kind] = p.Abandoned()
	}
	return n
}

// Pool limits the bodies of one kind that run at once, per tenant and in all.
type Pool struct {
	perTenant, total int

	mu      sync.Mutex
	all     usage
	tenants map[string]usage // no entry for a tenant without a body
	changed chan struct{}    // closed and replaced whenever a count changes
}

// usage counts bodies that have not ended; abandoned ones are in running too.
type usage struct{ running, abandoned int }

// NewPool returns a pool with these limits.
func NewPool(perTenant, total int) *Pool {
	return &Pool{perTenant: perTenant, total: total, tenants: map[string]usage{}, changed: make(chan struct{})}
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

// Run calls body, which uses one goja runtime, on its own goroutine and waits
// for it. interrupted must be closed once that runtime has been interrupted.
// When body does not end within abandonGrace after that, Run returns
// ErrAbandoned and body keeps its goroutine, a processor core, its memory and
// the slot until the native call it is in returns: the caller must not touch
// anything body writes. A panic in body is returned as an error.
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
	grace := time.NewTimer(abandonGrace)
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
