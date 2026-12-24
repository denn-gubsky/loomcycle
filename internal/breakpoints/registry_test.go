package breakpoints

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseSpec(t *testing.T) {
	for _, tc := range []struct {
		in, state, phase string
		ok               bool
	}{
		{"wave", "wave", "", true},
		{"wave:before_dispatch", "wave", BeforeDispatch, true},
		{"wave:review", "wave", Review, true},
		// Removed, and refused rather than read as a state id.
		{"wave:after_collection", "", "", false},
		// A state id may itself contain a colon, so only the LAST segment is a
		// phase candidate.
		{"team:wave:before_dispatch", "team:wave", BeforeDispatch, true},
		{"wave:typo", "", "", false},
		{"", "", "", false},
		{":before_dispatch", "", "", false},
	} {
		state, phase, err := ParseSpec(tc.in)
		if (err == nil) != tc.ok || state != tc.state || phase != tc.phase {
			t.Errorf("ParseSpec(%q) = (%q,%q,err=%v), want (%q,%q,ok=%v)",
				tc.in, state, phase, err, tc.state, tc.phase, tc.ok)
		}
	}
}

// TestSet_BareStateArmsTheDispatchPause: "wave" means "stop at this state",
// which is what an operator means when they click one node — the one pause
// there is. It does not arm review, which is a decision, not a debug mode.
func TestSet_BareStateArmsTheDispatchPause(t *testing.T) {
	s, err := NewSet([]string{"wave"})
	if err != nil {
		t.Fatal(err)
	}
	if !s.Armed("wave", BeforeDispatch) || s.Armed("wave", Review) {
		t.Errorf("a bare state armed %v, want before_dispatch only", s.List())
	}
	if s.Armed("other", BeforeDispatch) {
		t.Error("armed a state nobody named")
	}
}

// TestSet_ReplaceIsAtomicAndValidatesFirst: a rejected replace must leave the
// previous arming exactly as it was. An operator fixing a typo must not
// discover they have also disarmed everything that was working.
func TestSet_ReplaceIsAtomicAndValidatesFirst(t *testing.T) {
	s, err := NewSet([]string{"wave:before_dispatch"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Replace([]string{"review", "wave:typo"}); err == nil {
		t.Fatal("a malformed entry must refuse the whole list")
	}
	if !s.Armed("wave", BeforeDispatch) {
		t.Error("a REJECTED replace disarmed the previous set")
	}
	if s.Armed("review", BeforeDispatch) {
		t.Error("a REJECTED replace partially applied")
	}
	// And a good one does swap wholesale — this is a replace, not a merge.
	if err := s.Replace([]string{"review"}); err != nil {
		t.Fatal(err)
	}
	if s.Armed("wave", BeforeDispatch) {
		t.Error("Replace merged instead of replacing")
	}
	if !s.Armed("review", BeforeDispatch) {
		t.Error("Replace did not apply the new set")
	}
	// Disarming everything is the empty list — how a canvas turns Debug off.
	if err := s.Replace(nil); err != nil {
		t.Fatal(err)
	}
	if s.Armed("review", BeforeDispatch) || len(s.List()) != 0 {
		t.Errorf("the empty list must disarm everything, got %v", s.List())
	}
}

// TestSet_ListOfNothingArmedIsEmptyNotNil: the list is what the breakpoints
// endpoint encodes, and a nil slice encodes as null.
func TestSet_ListOfNothingArmedIsEmptyNotNil(t *testing.T) {
	s, _ := NewSet(nil)
	if got := s.List(); got == nil || len(got) != 0 {
		t.Errorf("a fresh set listed %#v, want an empty non-nil slice", got)
	}
	// Disarmed after being armed — the canvas's off switch.
	s, _ = NewSet([]string{"wave"})
	if err := s.Replace(nil); err != nil {
		t.Fatal(err)
	}
	if got := s.List(); got == nil || len(got) != 0 {
		t.Errorf("a disarmed set listed %#v, want an empty non-nil slice", got)
	}
}

// TestSet_ListIsCanonical: a caller reading back its own arming should see what
// the walk will do, not an echo of its shorthand.
func TestSet_ListIsCanonical(t *testing.T) {
	s, _ := NewSet([]string{"zeta", "alpha:review"})
	got := strings.Join(s.List(), " ")
	want := "alpha:review zeta:before_dispatch"
	if got != want {
		t.Errorf("List() = %q, want %q", got, want)
	}
}

// TestSet_NilIsNotArmed: the walk holds a source that may be nil on paths where
// nothing was opened; it must answer false rather than panic.
func TestSet_NilIsNotArmed(t *testing.T) {
	var s *Set
	if s.Armed("wave", BeforeDispatch) {
		t.Error("a nil Set claimed to be armed")
	}
}

func TestRegistry_OpenGetRelease(t *testing.T) {
	r := NewRegistry()
	set, release, err := r.Open("run_1", []string{"wave"}, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := r.Get("run_1")
	if !ok || got != set {
		t.Fatal("Open did not register the set under its run")
	}
	release()
	if _, ok := r.Get("run_1"); ok {
		t.Error("the set outlived the walk — a breakpoint surviving into a later run would pause a workflow nobody is watching")
	}
}

// TestRegistry_TwoWalksShareOneRunsSet: the second walk to finish must not
// delete a set the first is still consulting, and a walk starting later must
// not silently drop an operator's arming.
func TestRegistry_TwoWalksShareOneRunsSet(t *testing.T) {
	r := NewRegistry()
	first, releaseFirst, _ := r.Open("run_1", []string{"wave"}, 0, nil)
	second, releaseSecond, _ := r.Open("run_1", nil, 0, nil)
	if first != second {
		t.Fatal("two walks under one run must share the set")
	}
	if !second.Armed("wave", BeforeDispatch) {
		t.Error("the later walk replaced the arming instead of joining it")
	}
	releaseFirst()
	if _, ok := r.Get("run_1"); !ok {
		t.Fatal("releasing one walk removed a set the other is still using")
	}
	releaseSecond()
	if _, ok := r.Get("run_1"); ok {
		t.Error("the set outlived the last walk")
	}
}

// TestRegistry_NoRunIDIsDetached: a walk started outside a run has no handle to
// address, so it gets a working-but-unreachable set rather than a refusal.
func TestRegistry_NoRunIDIsDetached(t *testing.T) {
	r := NewRegistry()
	set, release, err := r.Open("", []string{"wave"}, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if !set.Armed("wave", BeforeDispatch) {
		t.Error("the dispatch-time arming must still work with no run id")
	}
	if _, ok := r.Get(""); ok {
		t.Error("a detached set must not be registered under the empty run id")
	}
}

// TestRegistry_OpenRefusesABadSeed: the run argument goes through the same
// parser as a mid-run arm, so a typo cannot enter by the other door.
func TestRegistry_OpenRefusesABadSeed(t *testing.T) {
	r := NewRegistry()
	if _, _, err := r.Open("run_1", []string{"wave:typo"}, 0, nil); err == nil {
		t.Fatal("a malformed seed was accepted")
	}
	if _, ok := r.Get("run_1"); ok {
		t.Error("a refused Open left an entry behind")
	}
}

// TestSet_ConcurrentArmAndReplace is the property the whole design rests on:
// the walk reads while an operator writes. Run with -race.
func TestSet_ConcurrentArmAndReplace(t *testing.T) {
	s, _ := NewSet(nil)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() { // the walk
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = s.Armed("wave", BeforeDispatch)
			}
		}
	}()
	for i := 0; i < 200; i++ { // the operator
		if err := s.Replace([]string{"wave", "review:before_dispatch"}); err != nil {
			t.Fatal(err)
		}
		if err := s.Replace(nil); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
}

// review is a phase an operator arms live, and the bare state form does NOT
// imply it: review is a separate decision, not a debugging mode.
func TestSet_ReviewPhaseIsArmedOnlyWhenNamed(t *testing.T) {
	s, err := NewSet([]string{"wave:review", "other"})
	if err != nil {
		t.Fatal(err)
	}
	if !s.Armed("wave", Review) || s.Armed("wave", BeforeDispatch) {
		t.Error("wave:review armed the wrong phases")
	}
	if s.Armed("other", Review) || !s.Armed("other", BeforeDispatch) {
		t.Error("the bare form armed review, or lost a debug pause")
	}
}

// Arming the removed pause live is refused, and the refusal says what to arm
// instead.
func TestParseSpec_TheRemovedPauseNamesItsReplacement(t *testing.T) {
	_, _, err := ParseSpec("wave:after_collection")
	if err == nil || !strings.Contains(err.Error(), "was removed") || !strings.Contains(err.Error(), `"wave:review"`) {
		t.Errorf("err = %v, want a refusal naming \"wave:review\"", err)
	}
}

// only accepts specs on the listed states — a walk's target check, reduced to
// what the registry needs from it.
func only(states ...string) Validator {
	return func(spec string) error {
		state, _, _ := ParseSpec(spec)
		for _, s := range states {
			if s == state {
				return nil
			}
		}
		return fmt.Errorf("no state %q", state)
	}
}

// TestRegistry_ReplaceRefusesAStateTheWalkDoesNotHave: a spec that parses but
// names a state the walk lacks would arm nothing, and the operator would watch
// a walk that never pauses. It is refused, and the previous arming stays.
func TestRegistry_ReplaceRefusesAStateTheWalkDoesNotHave(t *testing.T) {
	r := NewRegistry()
	set, release, err := r.Open("run_1", []string{"wave"}, 0, only("wave"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := set.Replace([]string{"wave:review", "nope"}); err == nil || !strings.Contains(err.Error(), `"nope"`) {
		t.Fatalf("Replace naming an unknown state = %v, want refused naming it", err)
	}
	if !set.Armed("wave", BeforeDispatch) || set.Armed("wave", Review) {
		t.Errorf("a refused Replace changed the arming: %v", set.List())
	}
	if err := set.Replace([]string{"wave:review"}); err != nil {
		t.Fatalf("a state the walk has was refused: %v", err)
	}
}

// TestRegistry_SharedSetAcceptsAStateInEitherWalk: two walks under one run come
// from different definitions, so a state in either is a real target — and one
// only the finished walk had stops being one when it leaves.
func TestRegistry_SharedSetAcceptsAStateInEitherWalk(t *testing.T) {
	r := NewRegistry()
	set, releaseFirst, _ := r.Open("run_1", nil, 0, only("wave"))
	_, releaseSecond, _ := r.Open("run_1", nil, 0, only("fanout"))
	defer releaseSecond()

	if err := set.Replace([]string{"wave", "fanout:review"}); err != nil {
		t.Fatalf("a state from each walk was refused: %v", err)
	}
	if err := set.Replace([]string{"elsewhere"}); err == nil {
		t.Fatal("a state in neither walk was accepted")
	}
	releaseFirst()
	if err := set.Replace([]string{"wave"}); err == nil {
		t.Error("a state only the finished walk had is still accepted")
	}
	if err := set.Replace([]string{"fanout"}); err != nil {
		t.Errorf("the remaining walk's state was refused: %v", err)
	}
}

// TestRegistry_OpenSeedsTheReviewDeadline: the walk's start-time deadline is
// what a hold gets until an operator changes it. A negative one is none, as at
// the run boundary; a second walk joining the run's set adopts its deadline
// along with the rest of the arming.
func TestRegistry_OpenSeedsTheReviewDeadline(t *testing.T) {
	r := NewRegistry()
	set, release, _ := r.Open("run_1", nil, time.Minute, nil)
	defer release()
	if got := set.ReviewTTL(); got != time.Minute {
		t.Errorf("seeded deadline = %v, want 1m", got)
	}
	joined, releaseJoined, _ := r.Open("run_1", nil, time.Hour, nil)
	defer releaseJoined()
	if got := joined.ReviewTTL(); got != time.Minute {
		t.Errorf("joining walk's deadline = %v, want the shared 1m", got)
	}
	neg, releaseNeg, _ := r.Open("run_2", nil, -time.Second, nil)
	defer releaseNeg()
	if got := neg.ReviewTTL(); got != 0 {
		t.Errorf("negative seed = %v, want none", got)
	}
}

// TestSet_ApplyChangesTheDeadlineWithTheSpecsOrNeither: a nil deadline leaves
// it as it was, and a refused spec keeps the previous deadline as well as the
// previous arming — an operator fixing a typo must not lose either.
func TestSet_ApplyChangesTheDeadlineWithTheSpecsOrNeither(t *testing.T) {
	r := NewRegistry()
	set, release, _ := r.Open("run_1", []string{"wave:review"}, time.Minute, only("wave"))
	defer release()
	hour := time.Hour
	if err := set.Apply([]string{"wave", "nope"}, &hour); err == nil {
		t.Fatal("a spec naming an unknown state was accepted")
	}
	if set.ReviewTTL() != time.Minute || !set.Armed("wave", Review) || set.Armed("wave", BeforeDispatch) {
		t.Errorf("a refused Apply changed the arming: ttl=%v armed=%v", set.ReviewTTL(), set.List())
	}
	if err := set.Apply([]string{"wave"}, &hour); err != nil {
		t.Fatal(err)
	}
	if set.ReviewTTL() != time.Hour || !set.Armed("wave", BeforeDispatch) {
		t.Errorf("after Apply ttl=%v armed=%v, want 1h and wave", set.ReviewTTL(), set.List())
	}
	if err := set.Replace([]string{"wave:review"}); err != nil {
		t.Fatal(err)
	}
	if set.ReviewTTL() != time.Hour {
		t.Errorf("a specs-only Replace changed the deadline to %v", set.ReviewTTL())
	}
}

func TestReviewTTLFromSeconds_RefusesWhatTheWalkCannotHonour(t *testing.T) {
	for _, tc := range []struct {
		in   int
		want time.Duration
		ok   bool
	}{
		{0, 0, true},
		{90, 90 * time.Second, true},
		{-1, 0, false},
		// Past time.Duration's range the conversion wraps negative, which
		// every reader takes as no deadline at all.
		{int(maxReviewTTLSeconds) + 1, 0, false},
	} {
		got, err := ReviewTTLFromSeconds(tc.in)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("ReviewTTLFromSeconds(%d) = (%v, err=%v), want (%v, ok=%v)", tc.in, got, err, tc.want, tc.ok)
		}
	}
}

// A waiter hears of a replacement made after it took the channel; a refused
// one changes nothing, so it is not announced.
func TestSet_ChangedClosesOnlyWhenTheArmedSetIsReplaced(t *testing.T) {
	s, _ := NewSet([]string{"wave"})
	changed := s.Changed()
	if err := s.Replace([]string{"wave:typo"}); err == nil {
		t.Fatal("a malformed spec was accepted")
	}
	select {
	case <-changed:
		t.Fatal("a refused replace was announced")
	default:
	}
	if err := s.Replace(nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	default:
		t.Fatal("the replacement was not announced")
	}
	select {
	case <-s.Changed():
		t.Fatal("the next channel is already closed")
	default:
	}
}
