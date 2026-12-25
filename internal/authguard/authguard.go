// Package authguard is the one place that decides whether a sign-in attempt is
// checked, for every interface that takes a bearer (RFC JB §4). An interface
// asks Before it resolves a credential and reports After it has. Both hold a
// refusal until MinRefusal has passed since Before, so the time an answer
// takes does not say why it was refused; an accepted one is never held. A census test
// (census_test.go) lists every caller of the token resolver and fails on one
// that does not come through here: A2A once had no limit because nothing did.
//
// The rule today is ruling R10's: a client address that sends FailureLimit
// wrong bearers in FailureWindow is paused for the window. While it is paused a
// bearer from it is refused unchecked, a right one included, or the pause would
// pace nothing. A bearer of a minted token's form is always checked (RFC JB
// §4.1, Q3): it cannot be guessed, so refusing a valid one only locks out the
// people who share the address.
package authguard

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
)

// The limit, fixed values with no config key (ruling R10).
const (
	FailureLimit  = 20
	FailureWindow = 15 * time.Minute
	// pausedMax bounds the process-local cache of paused addresses. Each entry
	// costs an attacker FailureLimit failures from one address (or one IPv6
	// /64); past the bound the entry ending soonest is dropped.
	pausedMax = 16384
	// MinRefusal is the least time a refusal takes (RFC JB §5).
	MinRefusal = 100 * time.Millisecond
	// maxHeld bounds how many refusals wait at once. Past it a refusal is
	// answered at once, so the wait cannot be used to exhaust the server.
	maxHeld = 1024
	// recordTimeout bounds the write of one failure.
	recordTimeout = 5 * time.Second
)

// Surface is the interface a credential arrived on.
type Surface string

const (
	// SurfaceHTTP is the HTTP API, MCP over /v1/_mcp included.
	SurfaceHTTP    Surface = "http"
	SurfaceGRPC    Surface = "grpc"
	SurfaceA2A     Surface = "a2a"
	SurfaceUIToken Surface = "ui_token"
	// SurfaceWorker is the workspace worker endpoint.
	SurfaceWorker Surface = "worker"
)

// The counts a wrong bearer can go to. The API's surfaces share one. The worker
// endpoint has its own: a machine whose worker holds a stale secret retries it
// for ever, and must not pause the API clients beside it.
const (
	apiCount    = "bearersrc:"
	workerCount = "workersrc:"
)

// Attempt is one try to sign in.
type Attempt struct {
	Surface Surface
	// Source is the client address, through the trusted proxies. An attempt
	// with none is checked and not counted.
	Source string
	// Credential is the bearer as presented, "" when it was unreadable. It is
	// looked at for its form only: never stored, never logged.
	Credential string

	// began is when Before was asked.
	began time.Time
}

// Decision is what to do with an attempt.
type Decision int

const (
	// Check: resolve the credential, then report the result to After.
	Check Decision = iota
	// Refuse: answer without resolving it. After is not called, and the wait
	// is already over.
	Refuse
)

// Store is the shared failure count (store.PasswordGateStore), so replicas
// agree on it.
type Store interface {
	AuthThrottleRecordFailure(ctx context.Context, key string, now time.Time, window time.Duration, blockFor func(failures int) time.Duration) (int, time.Time, error)
}

// Guard holds the limits. A nil *Guard limits nothing.
type Guard struct {
	store Store
	key   func(count, source string) string

	// held has a place for each refusal that waits.
	held chan struct{}

	mu sync.Mutex
	// paused is the process-local cache of paused addresses by throttle key.
	// Before reads only this, so a valid bearer costs no store read. A replica
	// learns of a pause on the first failure it records past the limit.
	paused map[string]time.Time
}

// New builds a guard. key makes the store key of an address in one count; it
// should not reveal the address.
func New(store Store, key func(count, source string) string) *Guard {
	return &Guard{store: store, key: key, held: make(chan struct{}, maxHeld), paused: map[string]time.Time{}}
}

// Before decides whether a's credential is checked.
func (g *Guard) Before(ctx context.Context, a *Attempt) Decision {
	if g == nil {
		return Check
	}
	a.began = time.Now()
	if a.Source == "" || auth.LooksMinted(a.Credential) {
		return Check
	}
	if g.isPaused(g.keyOf(*a), a.began) {
		g.hold(ctx, a.began)
		return Refuse
	}
	return Check
}

// After reports the result of a checked attempt. A failure is recorded under
// ctx's values but not its cancellation: a client that hangs up has still had
// its guess checked.
func (g *Guard) After(ctx context.Context, a *Attempt, accepted bool) {
	if g == nil || accepted {
		return
	}
	g.record(ctx, *a)
	g.hold(ctx, a.began)
}

// hold waits until MinRefusal after began, or until the caller is gone.
func (g *Guard) hold(ctx context.Context, began time.Time) {
	left := MinRefusal - time.Since(began)
	if left <= 0 {
		return
	}
	select {
	case g.held <- struct{}{}:
		defer func() { <-g.held }()
	default:
		return
	}
	t := time.NewTimer(left)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

func (g *Guard) record(ctx context.Context, a Attempt) {
	if g.store == nil || a.Source == "" {
		return
	}
	minted := auth.LooksMinted(a.Credential)
	// A healthy worker opens streams all the time, and one holding a retired
	// token retries it: neither says anything about the address.
	if minted && a.Surface == SurfaceWorker {
		return
	}
	key, now := g.keyOf(a), time.Now()
	// Only a minted-form bearer is checked while its address is paused. It
	// adds nothing: counting it would let a flood of them write to the store
	// on every request.
	if minted && g.isPaused(key, now) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	_, until, err := g.store.AuthThrottleRecordFailure(ctx, key, now, FailureWindow, func(n int) time.Duration {
		if n >= FailureLimit {
			return FailureWindow
		}
		return 0
	})
	if err != nil {
		slog.WarnContext(ctx, "auth: recording a failed bearer failed", "surface", string(a.Surface), "err", err)
		return
	}
	if until.After(now) {
		g.pause(key, until, now)
	}
}

func (g *Guard) keyOf(a Attempt) string {
	if a.Surface == SurfaceWorker {
		return g.key(workerCount, a.Source)
	}
	return g.key(apiCount, a.Source)
}

func (g *Guard) isPaused(key string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	u, ok := g.paused[key]
	if ok && !u.After(now) {
		delete(g.paused, key)
		return false
	}
	return ok
}

func (g *Guard) pause(key string, until, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.paused[key]; !ok && len(g.paused) >= pausedMax {
		var soonest string
		for k, u := range g.paused {
			if !u.After(now) {
				delete(g.paused, k)
				continue
			}
			if soonest == "" || u.Before(g.paused[soonest]) {
				soonest = k
			}
		}
		if len(g.paused) >= pausedMax && soonest != "" {
			delete(g.paused, soonest)
		}
	}
	g.paused[key] = until
}
