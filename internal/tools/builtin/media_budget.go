package builtin

import (
	"context"
	"fmt"
	"sync"

	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

// What a run tree has spent on generation (RFC IT §4.9), kept with the tree's
// inbox state as the speech-to-text minutes are.

type mediaBudgetKey struct{}

// mediaSpent is one counter: what was used or is reserved.
type mediaSpent struct {
	pictures int
	cost     float64
}

type mediaBudget struct {
	mu   sync.Mutex
	tree *mediaSpent
	runs map[string]*mediaSpent
}

// mediaCaps are the bounds of one counter. maxCost <= 0 is no money cap.
type mediaCaps struct {
	pictures int
	maxCost  float64
}

func mediaBudgetFor(ctx context.Context) (*mediaBudget, bool) {
	v, ok := inbox.Shared(ctx, mediaBudgetKey{}, func() any { return newMediaBudget() })
	if !ok {
		return nil, false
	}
	return v.(*mediaBudget), true
}

func newMediaBudget() *mediaBudget {
	return &mediaBudget{tree: &mediaSpent{}, runs: map[string]*mediaSpent{}}
}

// RestartMediaBudget starts the counts of ctx's run tree again: a person sent
// an interactive run a new message, and such a run is a whole conversation, so
// one count for all of it would stop the pictures halfway through a project.
// A call in flight settles against the counts it was reserved from.
func RestartMediaBudget(ctx context.Context) {
	b, ok := mediaBudgetFor(ctx)
	if !ok {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tree, b.runs = &mediaSpent{}, map[string]*mediaSpent{}
}

// used returns the run's and the tree's counts.
func (b *mediaBudget) used(runID string) (run, tree mediaSpent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r := b.runs[runID]; r != nil {
		run = *r
	}
	return run, *b.tree
}

// mediaHold is what one call reserved. Each picture of it ends in exactly one
// of settle and release, or stays counted when nobody knows what it cost.
type mediaHold struct {
	b         *mediaBudget
	run, tree *mediaSpent
	each      float64
}

// reserve takes n pictures of about each in cost from the run's and the
// tree's counts, or refuses naming the limit that stops it and takes nothing.
func (b *mediaBudget) reserve(runID string, n int, each float64, run, tree mediaCaps, currency string) (*mediaHold, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.runs[runID]
	if r == nil {
		r = &mediaSpent{}
		b.runs[runID] = r
	}
	for _, c := range []struct {
		who  string
		used *mediaSpent
		caps mediaCaps
	}{{"this run", r, run}, {"this run and its sub-agents", b.tree, tree}} {
		if c.used.pictures+n > c.caps.pictures {
			return nil, fmt.Sprintf("max_pictures_per_run is %d for %s: %d used, %d asked", c.caps.pictures, c.who, c.used.pictures, n)
		}
		if ask := each * float64(n); c.caps.maxCost > 0 && ask > 0 && c.used.cost+ask > c.caps.maxCost {
			return nil, fmt.Sprintf("max_cost_per_run is %s for %s: %s used, about %s asked",
				mediaMoney(c.caps.maxCost, currency), c.who, mediaMoney(c.used.cost, currency), mediaMoney(ask, currency))
		}
	}
	for _, s := range []*mediaSpent{r, b.tree} {
		s.pictures += n
		s.cost += each * float64(n)
	}
	return &mediaHold{b: b, run: r, tree: b.tree, each: each}, ""
}

// overspent names the money cap the counts are past, "" for none: what was made
// can cost more than was reserved for it.
func (h *mediaHold) overspent(run, tree mediaCaps, currency string) string {
	h.b.mu.Lock()
	defer h.b.mu.Unlock()
	for _, c := range []struct {
		who  string
		used float64
		max  float64
	}{{"this run", h.run.cost, run.maxCost}, {"this run and its sub-agents", h.tree.cost, tree.maxCost}} {
		if c.max > 0 && c.used > c.max {
			return fmt.Sprintf("max_cost_per_run is %s for %s: the files so far, and what is reserved, come to %s",
				mediaMoney(c.max, currency), c.who, mediaMoney(c.used, currency))
		}
	}
	return ""
}

// settle replaces one picture's estimate with what it cost.
func (h *mediaHold) settle(cost float64) { h.adjust(0, cost-h.each) }

// release gives n pictures back that were not made.
func (h *mediaHold) release(n int) { h.adjust(-n, -h.each*float64(n)) }

func (h *mediaHold) adjust(pictures int, cost float64) {
	h.b.mu.Lock()
	defer h.b.mu.Unlock()
	for _, s := range []*mediaSpent{h.run, h.tree} {
		s.pictures += pictures
		// Never below nothing: sums of estimates do not cancel exactly.
		s.cost = max(s.cost+cost, 0)
	}
}

func mediaMoney(v float64, currency string) string { return fmt.Sprintf("%.4g %s", v, currency) }
