// Package breakpoints implements the in-memory per-run debug arming for a team
// walk. It mirrors internal/turncancel's run-keyed shape: a map (run_id → the
// live armed set) that vanishes when the process exits.
//
// WHY IT IS MUTABLE AND NOT A RUN ARGUMENT. Breakpoints arrived as an argument
// fixed at dispatch, which serves the case where you already know the workflow
// is broken. It does not serve the common one: you start a run expecting it to
// work, watch a wave go wrong, and want to stop before the next one. There is
// nothing to pass at that point — the run is already going — so the armed set
// has to be something the walk RE-READS rather than something it captured.
//
// That is the whole design: the walk consults a Set at every pause point, and
// an operator can change what that Set says while the walk is running.
//
// WHY IT IS NOT PERSISTED. The arming is live debugger state, meaningful only
// while a particular walk is in flight. Persisting it would create a worse
// problem than it solves — a breakpoint surviving into a later run of the same
// team, pausing a workflow nobody is watching, with the ask timing out and
// aborting the walk. The set dies with the walk, deliberately.
//
// The set also carries the walk's review deadline, for the same reason: a
// walk started with no deadline, or the wrong one, is exactly the walk an
// operator is watching when they decide it needs one. Like the specs it is
// not persisted — a member restored after a restart holds on the deadline
// recorded in its own run, which is the one in force when that member started.
package breakpoints

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
)

// Phase mirrors teamrun.BreakpointPhase. It is duplicated as a string constant
// rather than imported because this package must stay a leaf — teamrun consumes
// it through an interface, and an import in the other direction would put the
// HTTP registry inside the graph-walker's dependency set.
//
// ParseSpec below is the single parser both sides use, so the two spellings
// cannot drift into accepting different arguments.
const (
	BeforeDispatch = "before_dispatch"
	// removedAfterCollection was a pause after the wave, holding its results
	// off the sink. It is refused by name: holding results is each member run's
	// review hold now (Review).
	removedAfterCollection = "after_collection"
	// Review holds a state's member runs for an operator's verdict. Never
	// implied by the bare "<state>" form, which arms the two debug pauses:
	// review is a separate decision, not a debugging mode.
	Review = "review"
)

// Set is one run's armed breakpoints: state id → the phases armed on it.
//
// Safe for concurrent use by the walk goroutine (Armed, at every pause) and an
// API goroutine (Replace, when an operator changes the arming mid-run).
type Set struct {
	mu sync.RWMutex
	at map[string]map[string]bool
	// checks are the target checks of the walks consulting this set, in the
	// order they joined. A spec that parses can still name a state its walk
	// does not have, or one of a kind that phase cannot arm — and that arming
	// would be silently never hit.
	checks    []check
	nextCheck int
	// reviewTTL is the deadline a member's hold for review gets when it
	// begins; 0 is none. Read at each hold's start, never re-applied to a hold
	// in progress: that hold announced its expires_at when it began.
	reviewTTL time.Duration
	// changed is closed when the armed set is replaced, and made again on the
	// next Changed call. nil while nobody waits.
	changed chan struct{}
}

// Validator refuses a spec whose target its walk's definition cannot arm. It
// sees one spec at a time, already parsed, so a set shared by two walks can
// accept a spec either walk can arm.
type Validator func(spec string) error

type check struct {
	id int
	fn Validator
}

// NewSet builds a Set from breakpoint specs, refusing the whole list if any
// entry is malformed — a partially-applied arming is how an operator ends up
// watching a walk that never pauses at the state they typed.
func NewSet(specs []string) (*Set, error) {
	s := &Set{at: map[string]map[string]bool{}}
	if err := s.Replace(specs); err != nil {
		return nil, err
	}
	return s, nil
}

// Armed reports whether this state pauses at this phase. Called by the walk at
// every pause point, so it is the read that makes mid-run arming work.
func (s *Set) Armed(state, phase string) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.at[state][phase]
}

// Changed returns a channel closed at the next replacement of the armed set. A
// walk parked at a pause waits on it, to notice that it was disarmed. Take the
// channel BEFORE reading Armed: the other order misses a change in between.
func (s *Set) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.changed == nil {
		s.changed = make(chan struct{})
	}
	return s.changed
}

// ReviewTTL is the review deadline a hold beginning now gets (0 = none).
func (s *Set) ReviewTTL() time.Duration {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.reviewTTL
}

// maxReviewTTLSeconds is the largest deadline a time.Duration can hold.
// Past it the conversion wraps negative, which every reader takes as "no
// deadline" — the opposite of what was asked for.
const maxReviewTTLSeconds = math.MaxInt64 / int64(time.Second)

// ReviewTTLFromSeconds converts a review_ttl_seconds value into a deadline,
// refusing one the walk could not honour. 0 is no deadline, as it is when the
// walk starts.
func ReviewTTLFromSeconds(n int) (time.Duration, error) {
	if n < 0 || int64(n) > maxReviewTTLSeconds {
		return 0, fmt.Errorf("review_ttl_seconds %d: want 0 (no deadline) or a positive number of seconds up to %d",
			n, maxReviewTTLSeconds)
	}
	return time.Duration(n) * time.Second, nil
}

// Replace swaps the whole armed set atomically, keeping the review deadline.
//
// A whole-set replace rather than arm/disarm deltas: the caller holds the
// desired configuration and pushes it, so there is no read-modify-write race
// between two operators and no ordering question about which delta won.
// Disarming everything is the empty list, which is also how a canvas turns
// Debug off.
//
// It VALIDATES BEFORE it mutates, so a rejected call leaves the previous arming
// exactly as it was — an operator fixing a typo must not discover they have
// also disarmed everything that was working. That covers the targets too: a
// spec naming a state no walk on this set has is refused, not armed on nothing.
func (s *Set) Replace(specs []string) error {
	return s.Apply(specs, nil)
}

// Apply replaces the armed set and, when reviewTTL is non-nil, the review
// deadline — together, under one lock, so a hold beginning during the call
// sees either the old arming or the new one, never half of each. A refused
// spec changes neither. reviewTTL must be non-negative (ReviewTTLFromSeconds).
func (s *Set) Apply(specs []string, reviewTTL *time.Duration) error {
	next := make(map[string]map[string]bool, len(specs))
	for _, spec := range specs {
		state, phase, err := ParseSpec(spec)
		if err != nil {
			return err
		}
		if next[state] == nil {
			next[state] = map[string]bool{}
		}
		if phase == "" {
			next[state][BeforeDispatch] = true
			continue
		}
		next[state][phase] = true
	}
	if err := s.checkTargets(specs); err != nil {
		return err
	}
	s.mu.Lock()
	s.at = next
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
	if reviewTTL != nil {
		s.reviewTTL = *reviewTTL
	}
	s.mu.Unlock()
	return nil
}

// SetReviewTTL replaces the review deadline alone and leaves the armed set as it
// is — a call that names only a deadline has not asked to change the arming.
// ttl must be non-negative (ReviewTTLFromSeconds).
func (s *Set) SetReviewTTL(ttl time.Duration) {
	s.mu.Lock()
	s.reviewTTL = ttl
	s.mu.Unlock()
}

// checkTargets accepts a spec when ANY walk on the set can arm it: two walks
// sharing one run's set come from different definitions, and a state in either
// is a real target. A spec neither can arm reports the first walk's reason.
// A set no walk has checked (a detached or test set) accepts every spec.
func (s *Set) checkTargets(specs []string) error {
	s.mu.RLock()
	checks := append([]check(nil), s.checks...)
	s.mu.RUnlock()
	if len(checks) == 0 {
		return nil
	}
	for _, spec := range specs {
		var first error
		for _, c := range checks {
			err := c.fn(spec)
			if err == nil {
				first = nil
				break
			}
			if first == nil {
				first = err
			}
		}
		if first != nil {
			return first
		}
	}
	return nil
}

// addCheck registers a walk's target check and returns its withdrawal. A nil
// check is a walk that cannot say what its targets are, so it accepts every
// spec — which, in a union, means the set does too for as long as it runs.
func (s *Set) addCheck(fn Validator) func() {
	if fn == nil {
		fn = func(string) error { return nil }
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.nextCheck
	s.nextCheck++
	s.checks = append(s.checks, check{id: id, fn: fn})
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for i, c := range s.checks {
			if c.id == id {
				s.checks = append(s.checks[:i:i], s.checks[i+1:]...)
				return
			}
		}
	}
}

// List renders the armed set back as canonical specs, sorted, always
// phase-qualified. Canonical rather than echoing what was sent: a caller
// reading back its own arming should see exactly what the walk will do, not its
// own shorthand.
//
// Nothing armed is an empty slice, never nil: the endpoint encodes this as
// "armed", and a nil slice there reads null, which a client indexing or
// joining the list crashes on.
func (s *Set) List() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []string{}
	for state, phases := range s.at {
		for phase, on := range phases {
			if on {
				out = append(out, state+":"+phase)
			}
		}
	}
	sort.Strings(out)
	return out
}

// ParseSpec splits one breakpoint spec into a state id and an optional phase.
//
//	"wave"                  the before_dispatch pause
//	"wave:before_dispatch"  the same, spelled out
//	"wave:review"           hold the state's member runs for review
//
// A state id may itself contain a colon, so only the LAST segment is a phase
// candidate; if it is not a phase, the whole spec is refused rather than
// silently read as a state id that does not exist.
func ParseSpec(spec string) (state, phase string, err error) {
	state = spec
	if i := strings.LastIndex(spec, ":"); i >= 0 {
		state, phase = spec[:i], spec[i+1:]
		if phase == removedAfterCollection {
			// Named rather than lumped in with a typo: someone arming it is
			// following instructions that used to be right, and the fix is a
			// different phase, not a spelling.
			return "", "", fmt.Errorf("breakpoint %q: the after_collection pause was removed — to hold a wave's results "+
				"before they reach the sink, arm \"%s:%s\" instead: each member run is held for a verdict", spec, state, Review)
		}
		if phase != BeforeDispatch && phase != Review {
			return "", "", fmt.Errorf("breakpoint %q: expected \"<state>\" or \"<state>:%s\" or \"<state>:%s\"",
				spec, BeforeDispatch, Review)
		}
	}
	if strings.TrimSpace(state) == "" {
		return "", "", fmt.Errorf("breakpoint %q: missing the state id", spec)
	}
	return state, phase, nil
}

// Registry maps a live run_id → the armed set of the team walk running under
// it. An entry exists only while a walk is in flight.
//
// Keyed by RUN, not by walk: "debug this run" is what an operator means when
// they hit the button, and the run id is the handle every other run-scoped
// surface already uses (cancel, steer, interrupts). A single run driving two
// walks concurrently shares one set — the state ids come from different
// definitions, so they do not collide in practice, and one arming for one run
// is the behaviour an operator expects either way.
type Registry struct {
	mu   sync.Mutex
	sets map[string]*entry
}

type entry struct {
	set *Set
	// refs counts the walks sharing this run's set, so the second walk to
	// finish does not delete a set the first is still consulting.
	refs int
}

func NewRegistry() *Registry {
	return &Registry{sets: map[string]*entry{}}
}

// Open registers a walk's armed set under runID, seeded with the run argument
// and the walk's review deadline (0, or less, is none — as at the run
// boundary), and returns it plus the release to call when the walk ends.
// targets is the walk's check that a later Replace names states it can
// actually arm; the seed is not re-checked here, because the run boundary
// already did.
//
// An empty runID gets a detached Set: the arming still works for whatever was
// passed at dispatch, but nothing can reach it to change it. That is the honest
// outcome for a walk started outside a run (there is no handle to address), and
// it fails by being un-armable rather than by refusing to run.
func (r *Registry) Open(runID string, seed []string, reviewTTL time.Duration, targets Validator) (*Set, func(), error) {
	set, err := NewSet(seed)
	if err != nil {
		return nil, nil, err
	}
	set.reviewTTL = max(reviewTTL, 0)
	// A nil registry (a Server assembled without one) degrades to a detached
	// set: the dispatch-time arming still works and nothing can reach it. That
	// is the documented fallback, and it must not be a panic inside a live walk.
	if r == nil || runID == "" {
		return set, func() {}, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.sets[runID]; ok {
		// A second walk under the same run joins the existing set rather than
		// replacing it, so an operator's arming is not silently dropped by a
		// walk that started later. Its check joins too, and leaves with it: a
		// state only the finished walk had is no longer a target. The review
		// deadline is part of that arming, so the joiner adopts it too.
		e.refs++
		withdraw := e.set.addCheck(targets)
		return e.set, func() { withdraw(); r.release(runID) }, nil
	}
	withdraw := set.addCheck(targets)
	r.sets[runID] = &entry{set: set, refs: 1}
	return set, func() { withdraw(); r.release(runID) }, nil
}

func (r *Registry) release(runID string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.sets[runID]
	if !ok {
		return
	}
	e.refs--
	if e.refs <= 0 {
		delete(r.sets, runID)
	}
}

// Get returns the live set for a run, or false when no walk is in flight under
// it on this replica.
func (r *Registry) Get(runID string) (*Set, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.sets[runID]
	if !ok {
		return nil, false
	}
	return e.set, true
}
