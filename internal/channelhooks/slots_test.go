package channelhooks

import (
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

func slotMsg(tenant, ch string) store.ChannelMessage {
	return store.ChannelMessage{TenantID: tenant, Channel: ch}
}

// takingBack starts sl.takeBack and returns a channel closed when it returns.
func takingBack(t *testing.T, sl *slot) chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() { sl.takeBack(); close(done) }()
	// Returned or in the line: what the test does next is then after it.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sl.s.mu.Lock()
		asked := sl.ready != nil
		sl.s.mu.Unlock()
		if asked {
			return done
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("takeBack never asked for its slot")
	return nil
}

func isDone(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	case <-time.After(20 * time.Millisecond):
		return false
	}
}

// A job back from a person's answer waits for room in its channel without
// holding anything, and takes the room before a claim can.
func TestSlots_AReturningJobWaitsWithoutASlot(t *testing.T) {
	s := newSlots(4, 1)
	back := s.begin(slotMsg("a", "x"))
	back.giveUp()
	other := s.begin(slotMsg("a", "x"))
	done := takingBack(t, back)
	if isDone(done) || s.inUse() != 1 {
		t.Fatalf("the channel is full, yet the job came back (in use %d)", s.inUse())
	}
	other.end()
	<-done
	if free, share := s.startClaim(); free != 3 || share.Tenants["a"] != 1 {
		t.Fatalf("free %d, share %+v; want the returned job counted", free, share)
	}
	s.endClaim()
}

// What a claim was promised stays free until the claim is over.
func TestSlots_AReturningJobTakesNothingFromAClaim(t *testing.T) {
	s := newSlots(2, 2)
	back := s.begin(slotMsg("a", "x"))
	back.giveUp()
	free, _ := s.startClaim()
	done := takingBack(t, back)
	s.begin(slotMsg("b", "y"))
	claimed := s.begin(slotMsg("c", "z"))
	if free != 2 || isDone(done) {
		t.Fatalf("free %d; the job took a slot the claim was promised", free)
	}
	s.endClaim()
	if isDone(done) {
		t.Fatal("the job came back to a full worker")
	}
	claimed.end()
	<-done
	if s.inUse() != 2 {
		t.Fatalf("in use %d, want 2", s.inUse())
	}
}

// A hook body abandoned at its timeout may come back from its ask after its
// message was settled. It must not take a slot nobody will free.
func TestSlots_AnEndedJobTakesNothingBack(t *testing.T) {
	s := newSlots(1, 1)
	late := s.begin(slotMsg("a", "x"))
	late.giveUp()
	late.end()
	late.takeBack()
	if s.inUse() != 0 {
		t.Fatalf("in use %d after the job ended", s.inUse())
	}
	// The same when it was waiting already.
	waits := s.begin(slotMsg("a", "x"))
	waits.giveUp()
	s.begin(slotMsg("b", "y"))
	done := takingBack(t, waits)
	waits.end()
	<-done
	if s.inUse() != 1 {
		t.Fatalf("in use %d, want only the other job", s.inUse())
	}
}
