package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A team member reports its terminal status, so a walk can tell a rejected
// member from a failed one — which the error alone cannot, since a rejected
// run did its work and returns no error.
func TestTeamMember_ReportsItsTerminalStatus(t *testing.T) {
	h := newReviewHarness(t)
	res, err := h.srv.runTeamMember(authz.WithMode(context.Background(), authz.ModeCompat), "writer", teamrun.Prompt{Input: "go"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != string(store.RunCompleted) || res.RunID == "" {
		t.Errorf("result = %+v, want completed with a run id", res)
	}
	if run, _ := h.st.GetRun(context.Background(), res.RunID); string(run.Status) != res.Status {
		t.Errorf("reported %q, the row says %q", res.Status, run.Status)
	}
}

// memberUnderReview starts a team member the walk arms for review and returns
// its run id once it is held.
func memberUnderReview(t *testing.T, h *reviewHarness) (string, <-chan teamrun.SpawnResult) {
	t.Helper()
	// A walk's members run under the walk's identity; the user is what lets
	// the test find the run.
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{UserID: "u1"})
	ctx = teamrun.WithReviewArming(ctx, func(context.Context) bool { return true })
	done := make(chan teamrun.SpawnResult, 1)
	go func() {
		res, _ := h.srv.runTeamMember(ctx, "writer", teamrun.Prompt{Input: "write the plan"}, "")
		done <- res
	}()
	var runID string
	deadline := time.Now().Add(3 * time.Second)
	for runID == "" && time.Now().Before(deadline) {
		runs, _ := h.st.ListActiveRunsByUser(context.Background(), "", "u1", store.RunRunning)
		for _, r := range runs {
			if heldForReview(context.Background(), h.st, r.ID) {
				runID = r.ID
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if runID == "" {
		t.Fatal("the armed member was never held")
	}
	return runID, done
}

func awaitMember(t *testing.T, done <-chan teamrun.SpawnResult) teamrun.SpawnResult {
	t.Helper()
	select {
	case res := <-done:
		return res
	case <-time.After(3 * time.Second):
		t.Fatal("the member never returned")
	}
	return teamrun.SpawnResult{}
}

// A member the walk arms is held when it finishes, is REACHABLE by the
// ordinary review verb (it has a steer queue now), and a rejection ends it
// rejected — reported as such to the walk.
func TestTeamMember_ArmedMemberIsHeldAndReviewable(t *testing.T) {
	h := newReviewHarness(t)
	runID, done := memberUnderReview(t, h)
	select {
	case <-done:
		t.Fatal("a held member returned to the walk without a verdict")
	case <-time.After(50 * time.Millisecond):
	}
	if code, body := h.review(runID, `{"decision":"reject"}`); code != http.StatusOK {
		t.Fatalf("verdict on a member = %d %s — the member is not reachable", code, body)
	}
	if res := awaitMember(t, done); res.Status != string(store.RunRejected) || res.RunID != runID {
		t.Errorf("member result = %+v, want rejected", res)
	}
}

// Feedback reaches the member and it revises; approving the revision completes it.
func TestTeamMember_RevisesOnFeedbackThenCompletes(t *testing.T) {
	h := newReviewHarness(t)
	runID, done := memberUnderReview(t, h)
	if code, _ := h.review(runID, `{"decision":"reject","feedback":"cover the rollback"}`); code != http.StatusOK {
		t.Fatalf("reject = %d", code)
	}
	h.waitHeld(runID, 2)
	if seen := h.prov.seen(); len(seen) != 2 || seen[1] != "cover the rollback" {
		t.Errorf("model saw %q, want the feedback as the revision's turn", seen)
	}
	if code, _ := h.review(runID, `{"decision":"approve"}`); code != http.StatusOK {
		t.Fatalf("approve = %d", code)
	}
	if res := awaitMember(t, done); res.Status != string(store.RunCompleted) {
		t.Errorf("member result = %+v, want completed", res)
	}
}

// A plain message to a held member is feedback, not an edit of the answer on
// review: the member takes another turn on it and is held again, and a verdict
// for the answer shown before the message does not approve the new one.
func TestTeamMember_MessageWhileHeldIsHeldAgain(t *testing.T) {
	h := newReviewHarness(t)
	walkRunID, set := walkUnderReview(t, h, "draft:review")
	runID, done := startWalkMember(t, h, walkRunID, set, "draft")

	resp, err := h.ts.Client().Post(h.ts.URL+"/v1/runs/"+runID+"/input", "application/json", strings.NewReader(`{"text":"cover the rollback"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("message to a held member = %d, want 200", resp.StatusCode)
	}
	h.waitHeld(runID, 2)
	if seen := h.prov.seen(); len(seen) != 2 || seen[1] != "cover the rollback" {
		t.Errorf("model saw %q, want the message as the next turn", seen)
	}

	if code, body := h.review(runID, `{"decision":"approve","round":1}`); code != http.StatusConflict {
		t.Errorf("approving the answer from before the message = %d %s, want 409", code, body)
	}
	select {
	case res := <-done:
		t.Fatalf("the member went on with an answer nobody approved: %+v", res)
	case <-time.After(50 * time.Millisecond):
	}

	if code, body := h.review(runID, `{"decision":"approve","round":2}`); code != http.StatusOK {
		t.Fatalf("approve = %d %s", code, body)
	}
	res := awaitMember(t, done)
	if res.Status != string(store.RunCompleted) || !strings.Contains(res.Output, "answer 2") {
		t.Errorf("member result = %+v, want completed on the approved answer 2", res)
	}
	if seen := h.prov.seen(); len(seen) != 2 {
		t.Errorf("the model was called %d times, want no turn after the approval", len(seen))
	}
}

// The status rule and the terminal write cannot drift: for each way a run can
// end, the row finishRunWithCancel writes is the status terminalStatusOf gives.
func TestTerminalStatusOf_MatchesTheWrittenRow(t *testing.T) {
	apiCancelled, cancelAPI := context.WithCancelCause(context.Background())
	cancelAPI(cancel.ErrCancelledByAPI)
	gone, leave := context.WithCancel(context.Background())
	leave()
	for name, tc := range map[string]struct {
		ctx context.Context
		res loop.RunResult
		err error
	}{
		"completed":      {context.Background(), loop.RunResult{StopReason: "end_turn"}, nil},
		"failed":         {context.Background(), loop.RunResult{}, errors.New("boom")},
		"rejected":       {context.Background(), loop.RunResult{StopReason: loop.StopReasonRejected}, nil},
		"review expired": {context.Background(), loop.RunResult{StopReason: loop.StopReasonReviewExpired}, nil},
		"api cancel":     {apiCancelled, loop.RunResult{StopReason: "cancelled"}, context.Canceled},
		"caller left":    {gone, loop.RunResult{StopReason: "cancelled"}, context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			h := newReviewHarness(t)
			runID := seedRunInTenant(t, h.st, "", "u", "a_"+name[:3])
			h.srv.finishRunWithCancel(context.Background(), tc.ctx, runID, tc.res, tc.err, runStateMeta{})
			run, _ := h.st.GetRun(context.Background(), runID)
			if want := terminalStatusOf(tc.ctx, tc.res, tc.err); run.Status != want {
				t.Errorf("row = %q, terminalStatusOf = %q", run.Status, want)
			}
		})
	}
}

// The walk's review deadline reaches its member: a hold nobody rules on ends
// the member rejected, and the walk is told so.
func TestTeamMember_WalkDeadlineExpiresTheHold(t *testing.T) {
	h := newReviewHarness(t)
	ctx := teamrun.WithReviewArming(authz.WithMode(context.Background(), authz.ModeCompat), func(context.Context) bool { return true })
	ctx = teamrun.WithReviewTTL(ctx, func() time.Duration { return 150 * time.Millisecond })
	res, err := h.srv.runTeamMember(ctx, "writer", teamrun.Prompt{Input: "write the plan"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != teamrun.MemberRejected {
		t.Errorf("status = %q, want rejected on the deadline", res.Status)
	}
	if run, _ := h.st.GetRun(context.Background(), res.RunID); run.StopReason != "review_expired" {
		t.Errorf("stop reason = %q, want review_expired", run.StopReason)
	}
}

// heldUntil is the expiry the run's latest hold announced, as the time it names
// less when the hold began: the deadline that hold was given. 0 = none.
func (h *reviewHarness) heldUntil(runID string) time.Duration {
	h.t.Helper()
	ev, err := h.st.GetLastEventForRun(context.Background(), runID)
	if err != nil {
		h.t.Fatal(err)
	}
	var p providers.Event
	if err := json.Unmarshal(ev.Payload, &p); err != nil || p.AwaitingReview == nil {
		h.t.Fatalf("latest event %s is not a hold (%v)", ev.Type, err)
	}
	if p.AwaitingReview.ExpiresAt == "" {
		return 0
	}
	due, err := time.Parse(time.RFC3339, p.AwaitingReview.ExpiresAt)
	if err != nil {
		h.t.Fatalf("expires_at %q: %v", p.AwaitingReview.ExpiresAt, err)
	}
	return due.Sub(ev.Timestamp).Round(time.Minute)
}

// A member reads the walk's deadline when each hold begins, not once when it
// starts: a deadline the walk changes while the member runs applies from the
// member's next hold.
func TestTeamMember_ReadsTheWalksDeadlineAtEachHold(t *testing.T) {
	h := newReviewHarness(t)
	var ttl atomic.Int64 // none when the member starts
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{UserID: "u1"})
	ctx = teamrun.WithReviewArming(ctx, func(context.Context) bool { return true })
	ctx = teamrun.WithReviewTTL(ctx, func() time.Duration { return time.Duration(ttl.Load()) })
	done := make(chan teamrun.SpawnResult, 1)
	go func() {
		res, _ := h.srv.runTeamMember(ctx, "writer", teamrun.Prompt{Input: "write the plan"}, "")
		done <- res
	}()
	var runID string
	waitFor(t, "the member to be held", func() bool {
		runs, _ := h.st.ListActiveRunsByUser(context.Background(), "", "u1", store.RunRunning)
		for _, r := range runs {
			if heldForReview(context.Background(), h.st, r.ID) {
				runID = r.ID
			}
		}
		return runID != ""
	})
	if got := h.heldUntil(runID); got != 0 {
		t.Fatalf("round 1 deadline = %v, want none", got)
	}
	ttl.Store(int64(2 * time.Hour))
	if code, _ := h.review(runID, `{"decision":"reject","feedback":"cover the rollback"}`); code != http.StatusOK {
		t.Fatalf("reject = %d", code)
	}
	h.waitHeld(runID, 2)
	if got := h.heldUntil(runID); got != 2*time.Hour {
		t.Errorf("round 2 deadline = %v, want the walk's new 2h", got)
	}
	if code, _ := h.review(runID, `{"decision":"approve"}`); code != http.StatusOK {
		t.Fatalf("approve = %d", code)
	}
	awaitMember(t, done)
}

// teamrun cannot import the store, so it names the rejected status itself;
// the two spellings must be the same value or a rejected member reads as a
// success to the walk.
func TestTeamMember_RejectedStatusMatchesTheStore(t *testing.T) {
	if teamrun.MemberRejected != string(store.RunRejected) {
		t.Errorf("teamrun.MemberRejected = %q, store.RunRejected = %q", teamrun.MemberRejected, store.RunRejected)
	}
}

// Aborting the walk closes a member it is holding: the walk's cancellation
// reaches the member through its context, and the member ends cancelled — not
// completed on an answer nobody approved, and not left waiting for a verdict
// nobody will give.
func TestTeamMember_WalkAbortClosesAHeldMember(t *testing.T) {
	h := newReviewHarness(t)
	walkCtx, abort := context.WithCancel(tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{UserID: "u1"}))
	ctx := teamrun.WithReviewArming(walkCtx, func(context.Context) bool { return true })
	done := make(chan teamrun.SpawnResult, 1)
	go func() {
		res, _ := h.srv.runTeamMember(ctx, "writer", teamrun.Prompt{Input: "write the plan"}, "")
		done <- res
	}()
	deadline := time.Now().Add(3 * time.Second)
	held := false
	for !held && time.Now().Before(deadline) {
		runs, _ := h.st.ListActiveRunsByUser(context.Background(), "", "u1", store.RunRunning)
		for _, r := range runs {
			held = held || heldForReview(context.Background(), h.st, r.ID)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !held {
		t.Fatal("the member was never held")
	}
	abort()
	res := awaitMember(t, done)
	if res.Status != string(store.RunCancelled) {
		t.Errorf("member after the walk aborted = %q, want cancelled", res.Status)
	}
}

// A member the walk arms records the arming and the walk's deadline in its own
// run record, which is all a restored member has to go on: its walk is gone.
func TestTeamMember_RecordsItsReviewArmingForAResume(t *testing.T) {
	h := newReviewHarness(t)
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{UserID: "u1"})
	ctx = teamrun.WithReviewArming(ctx, func(context.Context) bool { return true })
	ctx = teamrun.WithReviewTTL(ctx, func() time.Duration { return time.Hour })
	done := make(chan teamrun.SpawnResult, 1)
	go func() {
		res, _ := h.srv.runTeamMember(ctx, "writer", teamrun.Prompt{Input: "write the plan"}, "")
		done <- res
	}()
	var runID string
	waitFor(t, "the member to be held", func() bool {
		runs, _ := h.st.ListActiveRunsByUser(context.Background(), "", "u1", store.RunRunning)
		for _, r := range runs {
			if heldForReview(context.Background(), h.st, r.ID) {
				runID = r.ID
			}
		}
		return runID != ""
	})
	run, _ := h.st.GetRun(context.Background(), runID)
	rec, _ := decodeRunConfig(run.RunConfig)
	if rec.Review == nil || !*rec.Review || rec.ReviewTTLSeconds != 3600 {
		t.Errorf("record review = %v ttl = %d, want armed with the walk's 3600s deadline", rec.Review, rec.ReviewTTLSeconds)
	}
	if code, _ := h.review(runID, `{"decision":"approve"}`); code != http.StatusOK {
		t.Fatalf("approve = %d", code)
	}
	awaitMember(t, done)
}

// A member the walk never arms leaves its record as it was.
func TestTeamMember_UnarmedMemberRecordsNoReview(t *testing.T) {
	h := newReviewHarness(t)
	ctx := teamrun.WithReviewArming(authz.WithMode(context.Background(), authz.ModeCompat), func(context.Context) bool { return false })
	res, err := h.srv.runTeamMember(ctx, "writer", teamrun.Prompt{Input: "go"}, "")
	if err != nil {
		t.Fatal(err)
	}
	run, _ := h.st.GetRun(context.Background(), res.RunID)
	if rec, _ := decodeRunConfig(run.RunConfig); rec.Review != nil {
		t.Errorf("record review = %v, want absent for a member never armed", *rec.Review)
	}
}

// A member tells its walk when it is held and when the hold ends, so a state's
// timeout_ms clock stops while a person is deciding rather than racing them.
func TestTeamMember_ReportsItsHoldToTheWalksClock(t *testing.T) {
	h := newReviewHarness(t)
	holds := make(chan bool, 4)
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{UserID: "u1"})
	ctx = teamrun.WithReviewArming(ctx, func(context.Context) bool { return true })
	ctx = teamrun.WithHoldObserver(ctx, func(held bool) { holds <- held })
	done := make(chan teamrun.SpawnResult, 1)
	go func() {
		res, _ := h.srv.runTeamMember(ctx, "writer", teamrun.Prompt{Input: "write the plan"}, "")
		done <- res
	}()
	next := func() bool {
		t.Helper()
		select {
		case v := <-holds:
			return v
		case <-time.After(3 * time.Second):
			t.Fatal("the member never reported its hold")
		}
		return false
	}
	if !next() {
		t.Fatal("first report was not the hold beginning")
	}
	var runID string
	waitFor(t, "the member to be held", func() bool {
		runs, _ := h.st.ListActiveRunsByUser(context.Background(), "", "u1", store.RunRunning)
		for _, r := range runs {
			if heldForReview(context.Background(), h.st, r.ID) {
				runID = r.ID
			}
		}
		return runID != ""
	})
	if code, _ := h.review(runID, `{"decision":"approve"}`); code != http.StatusOK {
		t.Fatalf("approve = %d", code)
	}
	if next() {
		t.Error("second report was not the hold ending")
	}
	awaitMember(t, done)
}
