package concurrency

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// One tenant with 500 users waiting and one with 5, every user with work left:
// each tenant gets half the slots. With a flat round over users the small one
// got 1 in 101.
func TestTurns_TwoTenantsShareEquallyHoweverManyUsersTheyHave(t *testing.T) {
	const grants = 200
	users := map[string]int{"big": 500, "small": 5}
	var runs semQueue
	var calls laneQueue
	for tenant, n := range users {
		for u := range n {
			for range grants {
				user := fmt.Sprintf("u%d", u)
				runs.push(&semWaiter{key: userKey{tenant: tenant, user: user}})
				calls.push(&laneWaiter{info: CallInfo{TenantID: tenant, UserID: user}})
			}
		}
	}
	gotRuns, gotCalls := map[string]int{}, map[string]int{}
	smallUsers := map[string]int{}
	for range grants {
		w := runs.pop()
		gotRuns[w.key.tenant]++
		if w.key.tenant == "small" {
			smallUsers[w.key.user]++
		}
		gotCalls[calls.pop(func(*laneWaiter) bool { return true }).info.TenantID]++
	}
	if gotRuns["big"] != grants/2 || gotRuns["small"] != grants/2 {
		t.Errorf("run slots = %v, want %d each", gotRuns, grants/2)
	}
	if gotCalls["big"] != grants/2 || gotCalls["small"] != grants/2 {
		t.Errorf("provider calls = %v, want %d each", gotCalls, grants/2)
	}
	for u, n := range smallUsers {
		if n != grants/2/5 {
			t.Errorf("small tenant's user %s got %d turns, want %d", u, n, grants/2/5)
		}
	}
}

// The place a waiter is told is the order it is served in, for both queues, with
// several tenants and users and after cancels.
func TestTurns_ReportedPlaceIsTheServingOrder(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	all := func(*laneWaiter) bool { return true }
	for round := range 200 {
		s, l := New(1, 1000, 0), NewLane(LaneConfig{MaxConcurrent: 1})
		var runs []*semWaiter
		var calls []*laneWaiter
		for range 1 + rng.IntN(40) {
			tenant, user := fmt.Sprintf("t%d", rng.IntN(4)), fmt.Sprintf("u%d", rng.IntN(5))
			rw := &semWaiter{key: userKey{tenant: tenant, user: user}}
			cw := &laneWaiter{info: CallInfo{TenantID: tenant, UserID: user}}
			s.queue.push(rw)
			l.fg.push(cw)
			runs, calls = append(runs, rw), append(calls, cw)
			switch rng.IntN(5) {
			case 0: // serve one
				r, c := s.queue.pop(), l.fg.pop(all)
				runs, calls = without(runs, r), without(calls, c)
			case 1: // one gives up
				i := rng.IntN(len(runs))
				s.queue.remove(runs[i])
				l.fg.remove(calls[i])
				runs, calls = without(runs, runs[i]), without(calls, calls[i])
			}
		}
		runAt, callAt := map[*semWaiter]int{}, map[*laneWaiter]int{}
		for _, w := range runs {
			runAt[w] = s.positionLocked(w)
		}
		for _, w := range calls {
			callAt[w] = l.position(w)
		}
		for i := 1; s.queue.n > 0; i++ {
			if w := s.queue.pop(); runAt[w] != i {
				t.Fatalf("round %d: run of %v served at %d, was told %d", round, w.key, i, runAt[w])
			}
			if w := l.fg.pop(all); callAt[w] != i {
				t.Fatalf("round %d: call of %s/%s served at %d, was told %d", round, w.info.TenantID, w.info.UserID, i, callAt[w])
			}
		}
		if len(s.queue.buckets)+len(s.queue.turns.byTenant)+len(s.queue.turns.ring)+
			len(l.fg.buckets)+len(l.fg.turns.byTenant)+len(l.fg.turns.ring) != 0 {
			t.Fatalf("round %d: an emptied queue keeps buckets", round)
		}
	}
}

func without[T comparable](xs []T, x T) []T {
	out := make([]T, 0, len(xs))
	for _, y := range xs {
		if y != x {
			out = append(out, y)
		}
	}
	return out
}

// A tenant whose every call waits for a model at its cap keeps its turn, and
// does not hold up the others.
func TestTurns_ATenantWithNothingEligibleKeepsItsTurn(t *testing.T) {
	var q laneQueue
	add := func(tenant, model string) *laneWaiter {
		w := &laneWaiter{info: CallInfo{TenantID: tenant, UserID: "u", Model: model}}
		q.push(w)
		return w
	}
	blocked := add("t1", "busy")
	b1, b2 := add("t2", "free"), add("t2", "free")
	notBusy := func(w *laneWaiter) bool { return w.info.Model != "busy" }
	if got := q.pop(notBusy); got != b1 {
		t.Fatal("the blocked tenant held up the other")
	}
	if got := q.pop(func(*laneWaiter) bool { return true }); got != blocked {
		t.Fatal("the blocked tenant lost its turn")
	}
	if got := q.pop(notBusy); got != b2 {
		t.Fatal("the last call was not served")
	}
}
