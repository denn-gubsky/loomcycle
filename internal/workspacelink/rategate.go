package workspacelink

import (
	"sync"
	"time"
)

// rateWindow is the length of one counting window.
const rateWindow = time.Minute

// pruneAbove is how many keys the gate holds before it drops the ones whose
// window has passed, so a gate that saw many workspaces does not keep them.
const pruneAbove = 1024

// RateGate counts calls per key in windows of a minute (RFC HL §2, plan
// B10: a channel's max_per_minute, the run's wake bound). A window opens at
// a key's first call and closes a minute later; a call past the limit is
// refused, not counted, with how long until the window closes. Counted per
// replica: the gate is in memory.
//
// It is a fixed window per key, not a sliding one: a caller that spends its
// limit at the end of one window and again at the start of the next passes
// up to 2×limit calls within any one minute that spans the boundary. Good
// enough for a bound on chattiness; the run's own wake bound (the pump's) is
// the exact one that bounds model calls.
//
// Safe for concurrent use. The zero value is not usable; use NewRateGate.
type RateGate struct {
	now func() time.Time

	mu      sync.Mutex
	windows map[string]rateCount
}

type rateCount struct {
	start time.Time
	n     int
	// sub is how many of n were a share's (AllowShare), in the same window.
	sub int
}

// NewRateGate returns a gate reading now, or the wall clock when now is nil.
func NewRateGate(now func() time.Time) *RateGate {
	if now == nil {
		now = time.Now
	}
	return &RateGate{now: now, windows: map[string]rateCount{}}
}

// Allow counts one call under key against limit calls a minute. When the
// window is full it answers false and how long until it closes, which is
// what Retry-After says. A limit below 1 allows nothing: a bound that did
// not resolve fails closed.
func (g *RateGate) Allow(key string, limit int) (bool, time.Duration) {
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	w, ok := g.windows[key]
	if !ok || !now.Before(w.start.Add(rateWindow)) {
		if len(g.windows) >= pruneAbove {
			g.prune(now)
		}
		w = rateCount{start: now}
	}
	if limit < 1 || w.n >= limit {
		g.windows[key] = w
		return false, w.start.Add(rateWindow).Sub(now)
	}
	w.n++
	g.windows[key] = w
	return true, 0
}

// AllowShare is Allow for a key some callers share a part of: a call with
// inShare set counts against both limit and share, others against limit
// only, all in key's one window. So the share is a part of the window the
// limit counts, never a window of its own that could close in the middle of
// limit's and let the share's callers take more than share of it.
func (g *RateGate) AllowShare(key string, limit, share int, inShare bool) (bool, time.Duration) {
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	w, ok := g.windows[key]
	if !ok || !now.Before(w.start.Add(rateWindow)) {
		if len(g.windows) >= pruneAbove {
			g.prune(now)
		}
		w = rateCount{start: now}
	}
	if limit < 1 || w.n >= limit || (inShare && (share < 1 || w.sub >= share)) {
		g.windows[key] = w
		return false, w.start.Add(rateWindow).Sub(now)
	}
	w.n++
	if inShare {
		w.sub++
	}
	g.windows[key] = w
	return true, 0
}

// prune drops the keys whose window has closed. Called with mu held.
func (g *RateGate) prune(now time.Time) {
	for k, w := range g.windows {
		if !now.Before(w.start.Add(rateWindow)) {
			delete(g.windows, k)
		}
	}
}

// RetryAfterSeconds is d as a Retry-After value: whole seconds, rounded up,
// at least 1, so a client told to wait never retries at once.
func RetryAfterSeconds(d time.Duration) int {
	s := int((d + time.Second - 1) / time.Second)
	if s < 1 {
		return 1
	}
	return s
}
