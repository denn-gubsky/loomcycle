package concurrency

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

func startSub(t *testing.T, s *Semaphore, tenant string) (*RunSlot, func()) {
	t.Helper()
	rs := &RunSlot{}
	return rs, s.StartSubRun(rs, tenant, "u")
}

func subIdle(t *testing.T, s *Semaphore) {
	t.Helper()
	if st := s.Stats(); st.Active != 0 || st.Queued != 0 || st.Lent != 0 {
		t.Errorf("left over: %+v", st)
	}
}

// A sub-run's slot is lent only once every tool call of its turn waits or has
// ended, and taken back by a call that starts late.
func TestSubRun_LentOnlyWhileEveryCallOfTheTurnWaits(t *testing.T) {
	s := NewSubRuns(1)
	rs, end := startSub(t, s, "a")
	if err := rs.Reclaim(t.Context()); err != nil || rs.Lent() {
		t.Fatalf("first turn: lent=%v err=%v", rs.Lent(), err)
	}
	calls := rs.BeginCalls(2)
	agent, endAgent := calls.Start(t.Context())
	done := LendWhileWaiting(agent) // the other has not started
	if rs.Lent() {
		t.Error("lent before the second call started")
	}
	_, endOther := calls.Start(t.Context())
	if rs.Lent() {
		t.Error("lent while the second call computes")
	}
	endOther()
	if !rs.Lent() {
		t.Error("kept once only a waiting call was left")
	}
	_, endLate := calls.Start(t.Context())
	if rs.Lent() {
		t.Error("a call that starts late computes without the slot")
	}
	endLate()
	if !rs.Lent() {
		t.Error("kept after the late call ended")
	}
	done()
	endAgent()
	calls.End()
	LendWhileWaiting(agent)() // a background child, after its call ended
	if err := rs.Reclaim(t.Context()); err != nil || rs.Lent() {
		t.Errorf("next turn: lent=%v err=%v", rs.Lent(), err)
	}
	end()
	subIdle(t, s)
}

// Work beside the run takes the slot back during such a wait, and the slot is
// lent again when that work ends.
func TestSubRun_LentAgainAfterAHold(t *testing.T) {
	s := NewSubRuns(1)
	rs, end := startSub(t, s, "a")
	_ = rs.Reclaim(t.Context())
	calls := rs.BeginCalls(1)
	ctx, endCall := calls.Start(t.Context())
	release, _, err := rs.Hold(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	done := LendWhileWaiting(ctx)
	if rs.Lent() {
		t.Error("lent under a hold")
	}
	release()
	if !rs.Lent() {
		t.Error("not lent once the hold ended")
	}
	done()
	endCall()
	calls.End()
	end()
	subIdle(t, s)
}

// A turn stopped before all its calls started does not leave the run unable to
// lend its slot in the next one.
func TestSubRun_CallsThatNeverStartedAreForgotten(t *testing.T) {
	s := NewSubRuns(1)
	rs, end := startSub(t, s, "a")
	_ = rs.Reclaim(t.Context())
	rs.BeginCalls(3).End()
	calls := rs.BeginCalls(1)
	ctx, endCall := calls.Start(t.Context())
	done := LendWhileWaiting(ctx)
	if !rs.Lent() {
		t.Error("the slot is kept")
	}
	done()
	endCall()
	end()
	subIdle(t, s)
}

// Sub-runs wait their tenant's turn, and a cancelled one leaves nothing behind.
func TestSubRun_TenantsTakeTurnsAndACancelledOneLeaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewSubRuns(1)
		first, endFirst := startSub(t, s, "a")
		_ = first.Reclaim(t.Context())
		order := make(chan string, 4)
		for _, tenant := range []string{"a", "a", "a", "b"} {
			go func() {
				rs, end := startSub(t, s, tenant)
				defer end()
				if rs.Reclaim(t.Context()) == nil {
					order <- tenant
				}
			}()
			synctest.Wait()
		}
		ctx, cancel := context.WithCancel(t.Context())
		gone, endGone := startSub(t, s, "b")
		failed := make(chan error, 1)
		go func() { failed <- gone.Reclaim(ctx) }()
		synctest.Wait()
		cancel()
		if err := <-failed; !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled: %v", err)
		}
		endGone()
		endFirst()
		synctest.Wait()
		if got := [2]string{<-order, <-order}; got[0] != "b" && got[1] != "b" {
			t.Errorf("tenant b waited behind all of a's: %v first", got)
		}
		synctest.Wait()
		subIdle(t, s)
	})
}

// Taking the cap away lets everything that waits go.
func TestSubRun_NoCapLetsWaitersGo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewSubRuns(1)
		done := make(chan struct{}, 4)
		hold := make(chan struct{})
		for range 4 {
			go func() {
				rs, end := startSub(t, s, "a")
				defer end()
				_ = rs.Reclaim(t.Context())
				done <- struct{}{}
				<-hold
			}()
		}
		synctest.Wait()
		if len(done) != 1 {
			t.Fatalf("%d work under a cap of 1", len(done))
		}
		s.SetSubRunCap(0)
		synctest.Wait()
		if len(done) != 4 {
			t.Errorf("%d of 4 work with no cap", len(done))
		}
		close(hold)
		synctest.Wait()
		subIdle(t, s)
	})
}
