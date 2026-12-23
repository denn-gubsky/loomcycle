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
	// seconds are of sound.
	seconds float64
	cost    float64
}

func (s mediaSpent) times(n float64) mediaSpent {
	return mediaSpent{pictures: s.pictures * int(n), seconds: s.seconds * n, cost: s.cost * n}
}

type mediaBudget struct {
	mu   sync.Mutex
	tree *mediaSpent
	runs map[string]*mediaSpent
}

// mediaCaps are the bounds of one counter. maxCost <= 0 is no money cap.
type mediaCaps struct {
	pictures int
	seconds  float64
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
// one count for all of it would stop the files halfway through a project.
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

// mediaHold is what one call reserved. Each file of it ends in exactly one
// of settle and release, or stays counted when nobody knows what it cost.
type mediaHold struct {
	b         *mediaBudget
	run, tree *mediaSpent
	each      mediaSpent
}

// reserve takes n files of about each from the run's and the tree's counts, or refuses naming the limit that stops it and takes nothing.
func (b *mediaBudget) reserve(runID string, n int, each mediaSpent, run, tree mediaCaps, currency string) (*mediaHold, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.runs[runID]
	if r == nil {
		r = &mediaSpent{}
		b.runs[runID] = r
	}
	ask := each.times(float64(n))
	for _, c := range []struct {
		who  string
		used *mediaSpent
		caps mediaCaps
	}{{"this run", r, run}, {"this run and its sub-agents", b.tree, tree}} {
		if ask.pictures > 0 && c.used.pictures+ask.pictures > c.caps.pictures {
			return nil, fmt.Sprintf("max_pictures_per_run is %d for %s: %d used, %d asked", c.caps.pictures, c.who, c.used.pictures, ask.pictures)
		}
		if ask.seconds > 0 && c.used.seconds+ask.seconds > c.caps.seconds {
			return nil, fmt.Sprintf("max_audio_seconds_per_run is %s for %s: %s used, %s needed",
				trimFloat(c.caps.seconds), c.who, trimFloat(c.used.seconds), trimFloat(ask.seconds))
		}
		if c.caps.maxCost > 0 && ask.cost > 0 && c.used.cost+ask.cost > c.caps.maxCost {
			return nil, fmt.Sprintf("max_cost_per_run is %s for %s: %s used, about %s asked",
				mediaMoney(c.caps.maxCost, currency), c.who, mediaMoney(c.used.cost, currency), mediaMoney(ask.cost, currency))
		}
	}
	h := &mediaHold{b: b, run: r, tree: b.tree, each: each}
	h.add(ask)
	return h, ""
}

// overspent names the cap the counts are past, "" for none: what was made can
// cost more, or be longer, than was reserved for it.
func (h *mediaHold) overspent(run, tree mediaCaps, currency string) string {
	h.b.mu.Lock()
	defer h.b.mu.Unlock()
	for _, c := range []struct {
		who  string
		used *mediaSpent
		caps mediaCaps
	}{{"this run", h.run, run}, {"this run and its sub-agents", h.tree, tree}} {
		if c.caps.maxCost > 0 && c.used.cost > c.caps.maxCost {
			return fmt.Sprintf("max_cost_per_run is %s for %s: the files so far, and what is reserved, come to %s",
				mediaMoney(c.caps.maxCost, currency), c.who, mediaMoney(c.used.cost, currency))
		}
		if h.each.seconds > 0 && c.used.seconds > c.caps.seconds {
			return fmt.Sprintf("max_audio_seconds_per_run is %s for %s: the files so far, and what is reserved, come to %s",
				trimFloat(c.caps.seconds), c.who, trimFloat(c.used.seconds))
		}
	}
	return ""
}

// settle replaces one file's estimate with its cost and, for a sound, its
// length.
func (h *mediaHold) settle(cost, seconds float64) {
	h.adjust(mediaSpent{cost: cost - h.each.cost, seconds: seconds - h.each.seconds})
}

// release gives n files back that were not made.
func (h *mediaHold) release(n int) { h.adjust(h.each.times(float64(-n))) }

func (h *mediaHold) adjust(by mediaSpent) {
	h.b.mu.Lock()
	defer h.b.mu.Unlock()
	h.add(by)
}

// add is adjust with the lock held.
func (h *mediaHold) add(by mediaSpent) {
	for _, s := range []*mediaSpent{h.run, h.tree} {
		s.pictures += by.pictures
		// Never below nothing: sums of estimates do not cancel exactly.
		s.cost, s.seconds = max(s.cost+by.cost, 0), max(s.seconds+by.seconds, 0)
	}
}

func mediaMoney(v float64, currency string) string { return fmt.Sprintf("%.4g %s", v, currency) }
