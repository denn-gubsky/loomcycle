package http

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// faultyRunReads answers the next `left` reads of one run with err.
type faultyRunReads struct {
	store.Store
	runID string
	err   error
	left  *atomic.Int32
}

func (s faultyRunReads) GetRun(ctx context.Context, runID string) (store.Run, error) {
	if runID == s.runID && s.left.Add(-1) >= 0 {
		return store.Run{}, s.err
	}
	return s.Store.GetRun(ctx, runID)
}

func (e *fanoutFaultEnv) retryPending(runID string) bool {
	_, pending := e.srv.resumeRetries.Load(runID)
	return pending
}

// A retry whose read of the run fails is one try spent, not the last one: the
// store that refused the run a moment ago may well fail that read too.
func TestRetryResume_AFailedReadOfTheRunIsOneTry(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		e := fanoutFaultFixture(t)
		run := e.pausedRun(t, "worker", "alice", "", runConfigRecord{})
		left := &atomic.Int32{}
		left.Store(1)
		e.srv.store = faultyRunReads{Store: e.srv.store, runID: run.ID, err: errors.New("connection reset"), left: left}

		e.srv.retryResume(run.ID)
		// Nothing else reads the run until the retry has met the fault.
		waitFor(t, "the retry's failed read", func() bool { return left.Load() <= 0 })
		if got := e.waitEnded(t, run); got.Status != store.RunCompleted {
			t.Fatalf("the run ended %s: %s", got.Status, got.ErrorMsg)
		}
	})
}

// A run whose row is gone is not tried again.
func TestRetryResume_StopsForARunThatIsGone(t *testing.T) {
	e := fanoutFaultFixture(t)
	left := &atomic.Int32{}
	left.Store(100)
	e.srv.store = faultyRunReads{Store: e.srv.store, runID: "r_gone", err: &store.ErrNotFound{Kind: "run", ID: "r_gone"}, left: left}
	e.srv.retryResume("r_gone")
	waitFor(t, "the retry to stop", func() bool { return !e.retryPending("r_gone") })
	if reads := 100 - left.Load(); reads != 1 {
		t.Errorf("the run was read %d times, want once", reads)
	}
}

// Two passes can overlap: this one is refused the child after the other took
// its parent. The parent waits for the child all the same, so this pass
// arranges the retry.
func TestResume_RefusedChildOfAParentAnotherPassTookIsRetried(t *testing.T) {
	for name, taken := range map[string]func(*testing.T, *fanoutFaultEnv, store.Run){
		"claimed before this pass listed it": func(t *testing.T, e *fanoutFaultEnv, parent store.Run) {
			if err := e.srv.store.SetRunPauseState(context.Background(), parent.ID, store.PauseStateRunning); err != nil {
				t.Fatal(err)
			}
		},
		"listed here and found live": func(t *testing.T, e *fanoutFaultEnv, parent store.Run) {
			if _, err := e.srv.cancelReg.Register(cancel.Entry{AgentID: parent.AgentID, RunID: parent.ID}, func(error) {}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			onFakeClock(t, func(t *testing.T) {
				e := fanoutFaultFixture(t)
				parent := e.pausedRun(t, "breeder", "alice", "", runConfigRecord{})
				child := e.pausedRun(t, "worker", "alice", parent.ID, runConfigRecord{})
				taken(t, e, parent)

				e.volumes.Store(true)
				if report := e.srv.resumePausedRunsReport(context.Background()); report.Resumed != 0 || len(report.Warnings) != 1 {
					t.Fatalf("report = %+v, want the child refused and nothing resumed", report)
				}
				if !e.retryPending(child.ID) {
					t.Fatal("nothing will try the refused child again")
				}
				e.volumes.Store(false)
				if got := e.waitEnded(t, child); got.Status != store.RunCompleted {
					t.Errorf("the child ended %s: %s", got.Status, got.ErrorMsg)
				}
			})
		})
	}
}

// A damaged volume row reads the same on every try, so a child refused for one
// is not tried again by the pass.
func TestResume_ChildWithACorruptVolumeIsNotRetried(t *testing.T) {
	e := fanoutFaultFixture(t)
	putVolume(t, e.srv.store, "", "stored", `{}`)
	parent := e.pausedRun(t, "breeder", "alice", "", runConfigRecord{})
	child := e.pausedRun(t, "worker", "alice", parent.ID, runConfigRecord{})

	report := e.srv.resumePausedRunsReport(context.Background())
	if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], "volume_corrupt") {
		t.Fatalf("report = %+v, want the child refused as volume_corrupt", report)
	}
	if e.retryPending(child.ID) {
		t.Error("the pass arranged a retry that cannot succeed")
	}
}

// A retry that meets the damage stops there and leaves the run paused, for the
// repair. The run has no parent: one that ended would have the run cancelled.
func TestRetryResume_StopsAtACorruptVolume(t *testing.T) {
	e := fanoutFaultFixture(t)
	putVolume(t, e.srv.store, "", "stored", `{}`)
	run := e.pausedRun(t, "worker", "alice", "", runConfigRecord{})
	e.srv.retryResume(run.ID)
	waitFor(t, "the retry to stop at the damaged volume", func() bool { return !e.retryPending(run.ID) })
	if !stillPaused(t, e.srv, run) {
		t.Error("the run is no longer paused; want it left for the repair")
	}
}

// A restored queued run that is held for its volume is reported as held, as one
// whose caller's rules cannot be read is, and not as queued again.
func TestRequeueRestoredRuns_AHeldVolumeRunIsReportedAsHeld(t *testing.T) {
	srv, _, failing, _ := volumeFaultServer(t)
	ctx := context.Background()
	sess, err := srv.store.CreateSession(ctx, "", "worker", "alice")
	if err != nil {
		t.Fatal(err)
	}
	run, err := srv.store.CreateQueuedRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_q_held", UserID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	srv.recordQueuedInput(ctx, run.ID, "", "", runner.RunInput{Agent: "worker", UserID: "alice", Segments: oneUserSeg("queued")})

	failing.Store(true)
	n, warnings := srv.requeueRestoredRuns(ctx, []string{run.ID})
	if n != 0 || len(warnings) != 1 || !strings.Contains(warnings[0], "left queued") || !strings.Contains(warnings[0], "volume_unavailable") {
		t.Fatalf("requeued %d, warnings %q; want none requeued and the run named as left queued", n, warnings)
	}
	if strings.Contains(warnings[0], "connection reset") {
		t.Errorf("the warning carries the store's error: %q", warnings[0])
	}
	if got, err := srv.store.GetRun(ctx, run.ID); err != nil || got.Status != store.RunQueued {
		t.Errorf("run is %q (%v), want still queued", got.Status, err)
	}
}

// ---- the other readers of a stored volume's row ----

// brokenVolumeReads answers every read of a volume's row with err.
type brokenVolumeReads struct {
	store.Store
	err error
}

func (s brokenVolumeReads) VolumeDefGetByName(context.Context, string, string) (store.VolumeDefRow, error) {
	return store.VolumeDefRow{}, s.err
}

// The File twin's keep and a volume download refuse on a volume they cannot
// read: neither says "not found", and neither repeats the store's error. keep
// tells a fault worth another try from a damaged row.
func TestVolumeFileReaders_RefuseAFaultWithoutTheStoresError(t *testing.T) {
	for _, tc := range []struct {
		err   error
		again bool
	}{
		{errors.New("connection reset"), true},
		{fmt.Errorf("%w: creator martian", store.ErrVolumeCorrupt), false},
	} {
		f := newVolumeFileFixture(t)
		runID := f.run(t, "acme", "alice", "")
		rec := f.capture(t, runID, "acme", "minutes.txt", "http", []byte("the minutes\n"), true)
		f.srv.store = brokenVolumeReads{Store: f.srv.store, err: tc.err}

		res, err := f.srv.File(sessionCtx(twinOwner), []byte(`{"run_id":"`+runID+`","op":"keep","from":"`+rec.Ref+`","to":"volume:docs:minutes.txt"}`))
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || strings.Contains(res.Text, "no volume named") || leaksStoreError(res.Text) {
			t.Errorf("%v: keep = %+v, want a refusal without the cause", tc.err, res)
		}
		if res.ErrorInfo == nil || res.ErrorInfo.Retryable != tc.again {
			t.Errorf("%v: keep's refusal is %+v, want retryable = %v", tc.err, res.ErrorInfo, tc.again)
		}

		resp := f.do(t, "GET", volURL("docs", "minutes.txt"), fileTokOwner, "", nil)
		if resp.Code != http.StatusInternalServerError || leaksStoreError(resp.Body.String()) {
			t.Errorf("%v: GET = %d %s, want a 500 without the cause", tc.err, resp.Code, resp.Body)
		}
	}
}

func leaksStoreError(s string) bool {
	return strings.Contains(s, "connection reset") || strings.Contains(s, "martian")
}
