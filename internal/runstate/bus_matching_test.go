package runstate

import (
	"slices"
	"strconv"
	"testing"
)

func publishN(b *Bus, from, to int) {
	for i := from; i <= to; i++ {
		b.Publish(RunStateEvent{RunID: strconv.Itoa(i), UserID: "u"})
	}
}

// drain reads what is buffered: run ids, and "lost N" for a mark.
func drain(s *Subscription) []string {
	var out []string
	for len(s.C) > 0 {
		e := <-s.C
		if e.Lost > 0 {
			out = append(out, "lost "+strconv.FormatInt(e.Lost, 10))
		} else {
			out = append(out, e.RunID)
		}
	}
	return out
}

// Dropped events are marked where they are missing: after the older events
// still buffered and before the next one. A mark that came early would have
// its reader apply those older events on top of a fresh listing.
func TestSubscribeMatching_MarksLostEventsWhereTheyAreMissing(t *testing.T) {
	b := NewBus()
	sub := b.SubscribeMatching("", 3, func(e RunStateEvent) bool { return e.RunID != "2" })
	defer sub.Close()
	publishN(b, 1, 6) // 2 is not wanted and takes no place; 5 and 6 do not fit
	if n := sub.TakeLost(); n != 0 {
		t.Errorf("TakeLost with events still buffered = %d, want 0", n)
	}
	<-sub.C           // 1
	publishN(b, 7, 7) // one place free: no room for the mark and the event
	if got := drain(sub); !slices.Equal(got, []string{"3", "4"}) {
		t.Errorf("buffered = %v, want 3 4", got)
	}
	publishN(b, 8, 9)
	if got := drain(sub); !slices.Equal(got, []string{"lost 3", "8", "9"}) {
		t.Errorf("after room was made = %v, want the mark for 5, 6 and 7, then 8 9", got)
	}

	publishN(b, 10, 14)
	drain(sub)
	if n := sub.TakeLost(); n != 2 {
		t.Errorf("lost with nothing after = %d, want 2", n)
	}
	if n := sub.TakeLost(); n != 0 {
		t.Errorf("told twice: %d", n)
	}
	if n := sub.DroppedEvents(); n != 5 {
		t.Errorf("dropped in all = %d, want 5", n)
	}
}
