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
//
// The sign-in gates (password, passkey, device, invitation, OAuth, external)
// have limits of their own, by login, link or person as well as by address.
// They keep them, and count through this package (counts.go), so every
// count by address, login, link or person is kept in one place. The lock on a
// password account is not here: it is a column of the account.
//
// An inbound webhook delivery is no sign-in, but its secret can be guessed like
// one: Deliveries (deliveries.go) limits that by the same numbers.
package authguard

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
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
	// maxChecking bounds how many hand-set bearers of one address are looked
	// up at once. A pause is set by a recorded failure, so guesses that
	// arrive together would all be looked up before the first one counts;
	// with this at most FailureLimit-1+maxChecking are, on one replica.
	maxChecking = FailureLimit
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
	// SurfaceConversion is the conversion workers' service on the same
	// endpoint.
	SurfaceConversion Surface = "conversion"
)

// The counts a wrong bearer can go to. The API's surfaces share one. The worker
// endpoint has its own: a machine whose worker holds a stale secret retries it
// for ever, and must not pause the API clients beside it.
const (
	apiCount    = "bearersrc:"
	workerCount = "workersrc:"
	// The conversion workers share one secret, unrelated to the workspace
	// workers' tokens.
	conversionCount = "convsrc:"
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
	// release gives back the attempt's place among the checks in progress
	// for its address; nil when it took none.
	release func()
}

// unguessable reports whether the credential has a minted token's form, which
// is never paused. The conversion service has no minted tokens, so there the
// form says nothing.
func (a *Attempt) unguessable() bool {
	return a.Surface != SurfaceConversion && auth.LooksMinted(a.Credential)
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
	AuthThrottleGet(ctx context.Context, key string, now time.Time) (failures int, blockedUntil time.Time, err error)
	AuthThrottleRecordFailure(ctx context.Context, key string, now time.Time, window time.Duration, blockFor func(failures int) time.Duration) (int, time.Time, error)
}

// Guard holds the limits. A nil *Guard limits nothing.
type Guard struct {
	store Store
	key   func(count, source string) string

	// watcher is told of every finished attempt (SetWatcher).
	watcher atomic.Pointer[Watcher]
	// counts is by surface; the map itself never changes.
	counts map[Surface]*outcomes

	// held has a place for each refusal that waits.
	held chan struct{}

	mu sync.Mutex
	// paused is the process-local cache of paused addresses by throttle key.
	// Before reads only this, so a valid bearer costs no store read. A replica
	// learns of a pause on the first failure it records past the limit.
	paused map[string]time.Time
	// failed counts this process's own failures by throttle key, so a pause
	// does not wait for the store.
	failed map[string]tally
	// swept is when ended tallies were last looked for in a full map.
	swept time.Time
	// checking holds, by throttle key, the places of the checks in progress.
	checking map[string]*places
}

// tally is the failures of one window.
type tally struct {
	n   int
	end time.Time
}

// places admits maxChecking checks at once; users counts who holds or waits
// for one, so an idle key is dropped.
type places struct {
	slots chan struct{}
	users int
}

// New builds a guard. key makes the store key of an address in one count; it
// should not reveal the address.
func New(store Store, key func(count, source string) string) *Guard {
	return &Guard{store: store, key: key, counts: newCounts(), held: make(chan struct{}, maxHeld), paused: map[string]time.Time{}, failed: map[string]tally{}, checking: map[string]*places{}}
}

// Before decides whether a's credential is checked. A hand-set one may wait for
// others from its address to be looked up first; After gives its place back,
// and so does the end of ctx, for a caller that never got to After.
func (g *Guard) Before(ctx context.Context, a *Attempt) Decision {
	if g == nil {
		return Check
	}
	a.began = time.Now()
	if a.Source == "" || a.unguessable() {
		return Check
	}
	key := g.keyOf(a)
	if !g.isPaused(key, a.began) {
		release, ok := g.takePlace(ctx, key)
		// Asked again: the checks waited for may have paused the address.
		if ok && !g.isPaused(key, time.Now()) {
			stop := context.AfterFunc(ctx, release)
			a.release = func() { stop(); release() }
			return Check
		}
		release()
	}
	g.count(a.Surface, refused)
	g.hold(ctx, a.began)
	return Refuse
}

// takePlace waits for a place among key's checks in progress; false when ctx
// ends first. release is safe to call in either case, and more than once.
func (g *Guard) takePlace(ctx context.Context, key string) (release func(), ok bool) {
	g.mu.Lock()
	p := g.checking[key]
	if p == nil {
		p = &places{slots: make(chan struct{}, maxChecking)}
		g.checking[key] = p
	}
	p.users++
	g.mu.Unlock()
	select {
	case p.slots <- struct{}{}:
		ok = true
	case <-ctx.Done():
	}
	return sync.OnceFunc(func() {
		if ok {
			<-p.slots
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		if p.users--; p.users == 0 {
			delete(g.checking, key)
		}
	}), ok
}

// After reports the result of a checked attempt. A failure is recorded under
// ctx's values but not its cancellation: a client that hangs up has still had
// its guess checked.
func (g *Guard) After(ctx context.Context, a *Attempt, accepted bool) {
	if g == nil {
		return
	}
	counted := !accepted && g.countLocally(a)
	// The next check sees the failure, and waits neither for the store's
	// write, which can take seconds when the store is slow, nor for the hold.
	if a.release != nil {
		a.release()
	}
	g.saw(a, accepted)
	if accepted {
		return
	}
	if counted {
		g.record(ctx, a)
	}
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

// countLocally counts a's failure in this process and pauses its address at
// the limit; false when the failure is not one to count.
func (g *Guard) countLocally(a *Attempt) bool {
	if g.store == nil || a.Source == "" {
		return false
	}
	minted := a.unguessable()
	// A healthy worker opens streams all the time, and one holding a retired
	// token retries it: neither says anything about the address.
	if minted && a.Surface == SurfaceWorker {
		return false
	}
	key, now := g.keyOf(a), time.Now()
	// Only a minted-form bearer is checked while its address is paused. It
	// adds nothing: counting it would let a flood of them write to the store
	// on every request.
	if minted && g.isPaused(key, now) {
		return false
	}
	g.addFailure(key, now, FailureLimit)
	return true
}

// addFailure adds one to key's failures of the window that runs, and pauses key
// for a window when that reaches limit. It returns the count. A limit of 0
// pauses nothing.
func (g *Guard) addFailure(key string, now time.Time, limit int) int {
	g.mu.Lock()
	t, ok := g.failed[key]
	if !t.end.After(now) {
		t = tally{end: now.Add(FailureWindow)}
		if !ok && len(g.failed) >= pausedMax {
			g.dropTalliesLocked(now)
		}
	}
	t.n++
	g.failed[key] = t
	g.mu.Unlock()
	if limit > 0 && t.n >= limit {
		g.pause(key, now.Add(FailureWindow), now)
	}
	return t.n
}

// failures is key's failures in the window that runs.
func (g *Guard) failures(key string, now time.Time) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if t := g.failed[key]; t.end.After(now) {
		return t.n
	}
	return 0
}

// dropTalliesLocked makes room: every ended tally, or, with none ended, one
// other. The store still has a bearer's count that is dropped. Ended ones are
// looked for once a minute at most, so that a flood of new keys does not read the
// whole map for each.
func (g *Guard) dropTalliesLocked(now time.Time) {
	if now.Sub(g.swept) >= time.Minute {
		g.swept = now
		for k, t := range g.failed {
			if !t.end.After(now) {
				delete(g.failed, k)
			}
		}
	}
	for k := range g.failed {
		if len(g.failed) >= pausedMax {
			delete(g.failed, k)
		}
		return
	}
}

// record writes a's failure to the store, which counts for every replica.
func (g *Guard) record(ctx context.Context, a *Attempt) {
	key, now := g.keyOf(a), time.Now()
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

func (g *Guard) keyOf(a *Attempt) string {
	switch a.Surface {
	case SurfaceWorker:
		return g.key(workerCount, a.Source)
	case SurfaceConversion:
		return g.key(conversionCount, a.Source)
	}
	return g.key(apiCount, a.Source)
}

func (g *Guard) isPaused(key string, now time.Time) bool { return g.pausedFor(key, now) > 0 }

// pausedFor is how long key stays paused, 0 when it is not.
func (g *Guard) pausedFor(key string, now time.Time) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	u, ok := g.paused[key]
	if ok && !u.After(now) {
		delete(g.paused, key)
		ok = false
	}
	if !ok {
		return 0
	}
	return u.Sub(now)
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
