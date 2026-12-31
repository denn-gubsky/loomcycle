package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// liveRun is a run row of (tenant, user) held by a "loop" in this process:
// registered in the cancel registry with a context whose cause tells the
// test whether, and why, it was cancelled.
type liveRun struct {
	run store.Run
	ctx context.Context
}

func (l liveRun) cancelledWith() (string, bool) {
	if l.ctx.Err() == nil {
		return "", false
	}
	return cancel.ReasonFromCause(context.Cause(l.ctx)), true
}

func seedOwnedRunRow(t *testing.T, st store.Store, tenant, user, agentID string) store.Run {
	t.Helper()
	ctx := context.Background()
	sess, err := st.CreateSession(ctx, tenant, "helper", user)
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: agentID, UserID: user, TenantID: tenant})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func seedOwnedLiveRun(t *testing.T, s *Server, st store.Store, tenant, user, agentID string) liveRun {
	t.Helper()
	run := seedOwnedRunRow(t, st, tenant, user, agentID)
	ctx, stop := context.WithCancelCause(context.Background())
	t.Cleanup(func() { stop(nil) })
	if _, err := s.cancelReg.Register(cancel.Entry{AgentID: agentID, RunID: run.ID, SessionID: run.SessionID, UserID: user}, stop); err != nil {
		t.Fatal(err)
	}
	return liveRun{run: run, ctx: ctx}
}

func userOperator(tenant string) auth.Principal {
	return auth.Principal{TenantID: tenant, Subject: "ops", Scopes: []string{auth.ScopeTenant}}
}

// Deleting a user cancels its live runs in the tenant, with reason owner
// removed, and records them in the audit trail; another tenant's run of a
// user with the same subject is left alone.
func TestDeleteUser_CancelsTheUsersLiveRuns(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	sink := &recordingSink{}
	s.tokenAudit = sink
	seedUser(t, st, "acme", "alice", "tenant", "active")
	mine := seedOwnedLiveRun(t, s, st, "acme", "alice", "a_alice_1")
	other := seedOwnedLiveRun(t, s, st, "other", "alice", "a_other_alice")
	bob := seedOwnedLiveRun(t, s, st, "acme", "bob", "a_bob")

	rec := httptest.NewRecorder()
	s.handleDeleteUser(rec, bodyReq("DELETE", "/v1/_users/alice", "", userOperator("acme"), "subject", "alice"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d: %s", rec.Code, rec.Body.String())
	}
	if reason, ok := mine.cancelledWith(); !ok || reason != reasonOwnerDeleted {
		t.Fatalf("acme/alice's run: cancelled=%v reason=%q; want cancelled %q", ok, reason, reasonOwnerDeleted)
	}
	if _, ok := other.cancelledWith(); ok {
		t.Fatal("other/alice's run was cancelled by acme's delete of alice")
	}
	if _, ok := bob.cancelledWith(); ok {
		t.Fatal("acme/bob's run was cancelled by the delete of alice")
	}
	var found bool
	for _, ev := range sink.events {
		if ev.Action == auditUserRunsCancelled {
			found = true
			if ev.TargetTenant != "acme" || ev.TargetSubject != "alice" || ev.AuthReason != reasonOwnerDeleted ||
				len(ev.OwnerRemovedRunIDs) != 1 || ev.OwnerRemovedRunIDs[0] != mine.run.ID {
				t.Fatalf("audit = %+v; want acme/alice, %q, [%s]", ev, reasonOwnerDeleted, mine.run.ID)
			}
		}
	}
	if !found {
		t.Fatalf("no %s audit record in %+v", auditUserRunsCancelled, sink.events)
	}
}

// Disabling a user cancels its live runs and says how many in the answer;
// re-enabling it starts nothing again.
func TestDisableUser_CancelsTheUsersLiveRuns(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	seedUser(t, st, "acme", "alice", "tenant", "active")
	mine := seedOwnedLiveRun(t, s, st, "acme", "alice", "a_alice_1")
	other := seedOwnedLiveRun(t, s, st, "other", "alice", "a_other_alice")

	rec := httptest.NewRecorder()
	s.handleUpdateUser(rec, bodyReq("PATCH", "/v1/_users/alice", `{"status":"disabled"}`, userOperator("acme"), "subject", "alice"))
	if rec.Code != http.StatusOK {
		t.Fatalf("disable = %d: %s", rec.Code, rec.Body.String())
	}
	var out wireUserRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.RunsCancelled == nil || *out.RunsCancelled != 1 {
		t.Fatalf("runs_cancelled = %v; want 1 (body %s)", out.RunsCancelled, rec.Body.String())
	}
	if reason, ok := mine.cancelledWith(); !ok || reason != reasonOwnerDisabled {
		t.Fatalf("acme/alice's run: cancelled=%v reason=%q; want cancelled %q", ok, reason, reasonOwnerDisabled)
	}
	if _, ok := other.cancelledWith(); ok {
		t.Fatal("other/alice's run was cancelled by acme's disable of alice")
	}

	// Re-enable: nothing is started, and the registry holds no run of alice.
	rec = httptest.NewRecorder()
	s.handleUpdateUser(rec, bodyReq("PATCH", "/v1/_users/alice", `{"status":"active"}`, userOperator("acme"), "subject", "alice"))
	if rec.Code != http.StatusOK {
		t.Fatalf("re-enable = %d: %s", rec.Code, rec.Body.String())
	}
	if _, live := s.cancelReg.Get("a_alice_1"); live {
		t.Fatal("alice's cancelled run is live again after the re-enable")
	}
	if strings.Contains(rec.Body.String(), "runs_cancelled") {
		t.Fatalf("a re-enable reports runs_cancelled: %s", rec.Body.String())
	}
}

// An erasure cancels the subject's live runs and reports the count; a dry
// run counts them and cancels none.
func TestErasure_CancelsAndReportsTheSubjectsRuns(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	seedUser(t, st, "acme", "alice", "tenant", "active")
	mine := seedOwnedLiveRun(t, s, st, "acme", "alice", "a_alice_1")
	other := seedOwnedLiveRun(t, s, st, "other", "alice", "a_other_alice")
	ctx := context.Background()

	dry, err := s.erasureService().Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.RunsCancelled == nil || *dry.RunsCancelled != 1 {
		t.Fatalf("dry run runs_cancelled = %v; want 1", dry.RunsCancelled)
	}
	if _, ok := mine.cancelledWith(); ok {
		t.Fatal("a dry run cancelled the subject's run")
	}

	res, err := s.erasureService().Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if res.RunsCancelled == nil || *res.RunsCancelled != 1 {
		t.Fatalf("runs_cancelled = %v; want 1 (errors %v)", res.RunsCancelled, res.Errors)
	}
	if reason, ok := mine.cancelledWith(); !ok || reason != reasonOwnerErased {
		t.Fatalf("acme/alice's run: cancelled=%v reason=%q; want cancelled %q", ok, reason, reasonOwnerErased)
	}
	if _, ok := other.cancelledWith(); ok {
		t.Fatal("other/alice's run was cancelled by acme's erasure of alice")
	}
}

// A removed user's run that no loop holds — paused, or restored from a
// snapshot — is ended in the store by the removal, so nothing resumes it.
func TestDisableUser_EndsTheUsersPausedRun(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	s.unheldRunGrace = time.Nanosecond
	seedUser(t, st, "acme", "alice", "tenant", "active")
	ctx := context.Background()
	run := seedOwnedRunRow(t, st, "acme", "alice", "a_paused")
	if err := st.SetRunPauseState(ctx, run.ID, store.PauseStatePaused); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)

	rec := httptest.NewRecorder()
	s.handleUpdateUser(rec, bodyReq("PATCH", "/v1/_users/alice", `{"status":"disabled"}`, userOperator("acme"), "subject", "alice"))
	if rec.Code != http.StatusOK {
		t.Fatalf("disable = %d: %s", rec.Code, rec.Body.String())
	}
	got, err := st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.RunCancelled || got.StopReason != reasonOwnerDisabled {
		t.Fatalf("paused run = %s / %q; want cancelled / %q", got.Status, got.StopReason, reasonOwnerDisabled)
	}
}

// A paused run whose user was removed while it was not held anywhere (a
// snapshot restored after the delete) is not resumed: it ends cancelled,
// owner removed.
func TestResumePausedRuns_DoesNotResumeARemovedUsersRun(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	seedUser(t, st, "acme", "alice", "tenant", "active")
	ctx := context.Background()
	run := seedOwnedRunRow(t, st, "acme", "alice", "a_paused")
	if err := st.SetRunPauseState(ctx, run.ID, store.PauseStatePaused); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	if _, err := st.UserDelete(ctx, "acme", "alice"); err != nil {
		t.Fatal(err)
	}

	n, _ := s.ResumePausedRuns(ctx)
	if n != 0 {
		t.Fatalf("resumed %d runs; want 0", n)
	}
	got, err := st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.RunCancelled || got.StopReason != reasonOwnerDeleted {
		t.Fatalf("paused run = %s / %q; want cancelled / %q", got.Status, got.StopReason, reasonOwnerDeleted)
	}
}

// A run admitted after its user was removed (a schedule or a surface start
// acting for the user, or a request that authenticated just before the
// revoke) is cancelled at its own owner check, once registered.
func TestCancelIfOwnerRemoved_CancelsARunOfADisabledUser(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	seedUser(t, st, "acme", "alice", "tenant", "disabled")
	seedUser(t, st, "acme", "bob", "tenant", "active")
	ctx := context.Background()
	alice := seedOwnedLiveRun(t, s, st, "acme", "alice", "a_alice")
	bob := seedOwnedLiveRun(t, s, st, "acme", "bob", "a_bob")
	stranger := seedOwnedLiveRun(t, s, st, "acme", "no-row", "a_stranger")

	s.cancelIfOwnerRemoved(ctx, "acme", "alice", "a_alice", alice.run.ID, time.Now())
	s.cancelIfOwnerRemoved(ctx, "acme", "bob", "a_bob", bob.run.ID, time.Now())
	s.cancelIfOwnerRemoved(ctx, "acme", "no-row", "a_stranger", stranger.run.ID, time.Now())
	if reason, ok := alice.cancelledWith(); !ok || reason != reasonOwnerDisabled {
		t.Fatalf("disabled alice's run: cancelled=%v reason=%q", ok, reason)
	}
	if _, ok := bob.cancelledWith(); ok {
		t.Fatal("active bob's run was cancelled")
	}
	if _, ok := stranger.cancelledWith(); ok {
		t.Fatal("a run of a user with no row and no deletion mark was cancelled")
	}
}

// A run started for a removed user — disabled, or deleted with no row left —
// ends cancelled with the owner-removed reason at its own owner check, before
// any model call. Removing the check after the run's cancel registration
// (runAdmission.wireRun) fails this.
func TestRunOnce_ARemovedUsersRunEndsCancelledWithNoModelCall(t *testing.T) {
	for _, c := range []struct {
		name, reason string
		remove       func(t *testing.T, st store.Store)
	}{
		{"disabled", reasonOwnerDisabled, func(t *testing.T, st store.Store) {
			seedUser(t, st, "acme", "alice", "tenant", "disabled")
		}},
		{"deleted, no row", reasonOwnerDeleted, func(t *testing.T, st store.Store) {
			seedUser(t, st, "acme", "alice", "tenant", "active")
			if _, err := st.UserDelete(context.Background(), "acme", "alice"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			prov := &scriptedProvider{defaultS: []providers.Event{{Type: providers.EventText, Text: "answer"}, spend("end_turn", 2)}}
			srv, _ := makeServer(t, prov, noTraceConfig())
			c.remove(t, srv.store)
			segs := []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "hi"}}}}
			_ = srv.RunOnce(authz.WithMode(context.Background(), authz.ModeCompat),
				runner.RunInput{Agent: "child", AgentID: "a_removed", UserID: "alice", TenantID: "acme", Segments: segs}, runner.RunCallbacks{})
			run := runOfAgent(t, srv, "a_removed")
			if run.Status != store.RunCancelled || run.StopReason != c.reason {
				t.Fatalf("run = %s / %q; want cancelled / %q", run.Status, run.StopReason, c.reason)
			}
			if n := prov.calls.Load(); n != 0 {
				t.Fatalf("the provider was called %d times for a removed user's run", n)
			}
		})
	}
}

// A walk for a removed user starts nothing: the walk admission every start
// passes (admitTeamRun) refuses it.
func TestAdmitTeamRun_RefusesARemovedUser(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	s.cfgHolder = config.NewHolder(&config.Config{})
	seedUser(t, st, "acme", "alice", "tenant", "disabled")
	seedUser(t, st, "acme", "bob", "tenant", "active")
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	if _, err := s.admitTeamRun(tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_x", TenantID: "acme", UserID: "alice"})); err == nil || !strings.Contains(err.Error(), reasonOwnerDisabled) {
		t.Fatalf("a walk for disabled alice: err = %v; want refused %q", err, reasonOwnerDisabled)
	}
	if _, err := s.admitTeamRun(tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_y", TenantID: "acme", UserID: "bob"})); err != nil {
		t.Fatalf("a walk for active bob: %v", err)
	}
}

// A schedule's or webhook's team delivery for a disabled user starts no walk.
func TestStartTeamWalk_RefusesADisabledUser(t *testing.T) {
	h := newTriggerWalkHarness(t)
	seedTenantTeam(t, h.st, "acme", "pr-review", varsTeam)
	seedUser(t, h.st, "acme", "u-1", "tenant", "disabled")
	_, err := h.srv.StartTeamWalk(authz.WithMode(context.Background(), authz.ModeCompat), runner.TeamWalkInput{Team: "pr-review", TenantID: "acme", UserID: "u-1"})
	if !errors.Is(err, runner.ErrTeamNotStartable) || !strings.Contains(err.Error(), reasonOwnerDisabled) {
		t.Fatalf("err = %v; want ErrTeamNotStartable, %q", err, reasonOwnerDisabled)
	}
	if h.walkStarted("pr-review") {
		t.Error("a disabled user's delivery opened a walk run")
	}
}

// A sub-run spawn for a removed owner is refused before anything is written:
// a walk live elsewhere, or a resident child's own context, gets no new child
// for a user who is gone.
func TestPrepareSubRun_RefusesARemovedOwner(t *testing.T) {
	prov := &scriptedProvider{defaultS: []providers.Event{{Type: providers.EventText, Text: "answer"}, spend("end_turn", 2)}}
	srv, _ := makeServer(t, prov, noTraceConfig())
	seedUser(t, srv.store, "acme", "alice", "tenant", "active")
	if _, err := srv.store.UserDelete(context.Background(), "acme", "alice"); err != nil {
		t.Fatal(err)
	}
	inside := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_parent", TenantID: "acme", UserID: "alice"})
	_, err := srv.prepareSubRun(inside, "child", "", "hi", "", true, func(providers.Event) {})
	if err == nil || !strings.Contains(err.Error(), reasonOwnerDeleted) {
		t.Fatalf("err = %v; want refused %q", err, reasonOwnerDeleted)
	}
	if runs, _, _ := srv.store.ListRunsByUser(context.Background(), "acme", "alice", nil, 10, ""); len(runs) != 0 {
		t.Fatalf("a refused spawn wrote %d run rows", len(runs))
	}
}

// Rejecting a pending user (a disable of a pending user runs as a removal)
// ends its live run once and reports it, rather than a second pass finding
// the run still unwinding and answering 500.
func TestDisableUser_RejectingAPendingUserReportsItsCancelledRun(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	seedUser(t, st, "acme", "alice", "tenant", "pending")
	mine := seedOwnedLiveRun(t, s, st, "acme", "alice", "a_pending")

	rec := httptest.NewRecorder()
	s.handleUpdateUser(rec, bodyReq("PATCH", "/v1/_users/alice", `{"status":"disabled"}`, userOperator("acme"), "subject", "alice"))
	if rec.Code != http.StatusOK {
		t.Fatalf("reject = %d: %s", rec.Code, rec.Body.String())
	}
	var out wireUserRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.RunsCancelled == nil || *out.RunsCancelled != 1 {
		t.Fatalf("runs_cancelled = %v; want 1 (body %s)", out.RunsCancelled, rec.Body.String())
	}
	if reason, ok := mine.cancelledWith(); !ok || reason != reasonOwnerDisabled {
		t.Fatalf("pending alice's run: cancelled=%v reason=%q", ok, reason)
	}
}

// finishingListStore ends each run it lists as soon as it has listed it: a
// run that finishes between the removal's listing and its cancel.
type finishingListStore struct{ store.Store }

func (f finishingListStore) ListRunsByUser(ctx context.Context, tenantID, userID string, statuses []store.RunStatus, limit int, cursor string) ([]store.Run, string, error) {
	runs, next, err := f.Store.ListRunsByUser(ctx, tenantID, userID, statuses, limit, cursor)
	for _, r := range runs {
		_ = f.Store.FinishRun(ctx, r.ID, store.RunCompleted, "end_turn", store.Usage{}, "")
	}
	return runs, next, err
}

// A run that ends by itself between the listing and the cancel is not a
// run the removal failed to end.
func TestCancelRemovedOwnerRuns_ARunThatEndedMeanwhileIsNoFailure(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	run := seedOwnedRunRow(t, st, "acme", "alice", "a_ending")
	s.store = finishingListStore{st}
	if _, err := s.cancelRemovedOwnerRuns(context.Background(), "acme", "alice", reasonOwnerDeleted); err != nil {
		t.Fatalf("a run that ended meanwhile failed the removal: %v", err)
	}
	if got, _ := st.GetRun(context.Background(), run.ID); got.Status != store.RunCompleted {
		t.Fatalf("run = %s; want left completed", got.Status)
	}
}
