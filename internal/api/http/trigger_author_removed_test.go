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
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A schedule or a webhook written by a tenant operator runs as whatever user
// the definition names, or as none, so the check on a run's own user says
// nothing about the operator who wrote it. These tests author definitions as
// the operator `author`, with no user_id, end that account through each path
// that ends one, and fire them for real.

// operatorCtx is the ctx the tenant operator acme/author writes a definition
// under, with an active account in the tenant.
func (e *aclResumeEnv) operatorCtx(t *testing.T) context.Context {
	t.Helper()
	seedUser(t, e.st, "acme", "author", "tenant", "active")
	p, err := e.srv.ACLResolver().Resolve(context.Background(), auth.Principal{TenantID: "acme", Subject: "author", TokenDefID: "def_author", Scopes: []string{auth.ScopeTenant}})
	if err != nil || p.Effective == nil {
		t.Fatalf("resolve the operator: %v", err)
	}
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{TenantID: "acme", UserID: "author"})
	return auth.WithPrincipal(ctx, p)
}

func (e *aclResumeEnv) patchAuthor(t *testing.T, status string) {
	t.Helper()
	rec := httptest.NewRecorder()
	e.srv.handleUpdateUser(rec, bodyReq("PATCH", "/v1/_users/author", `{"status":"`+status+`"}`, userOperator("acme"), "subject", "author"))
	if rec.Code != http.StatusOK {
		t.Fatalf("set the author %s = %d: %s", status, rec.Code, rec.Body.String())
	}
}

// endAuthor is each path that ends an account. SCIM and the removal policy
// end one through startRemoval, as a gate does.
var endAuthor = map[string]struct {
	end    func(t *testing.T, e *aclResumeEnv)
	reason string
}{
	"disabled by an operator": {func(t *testing.T, e *aclResumeEnv) { e.patchAuthor(t, "disabled") }, "user disabled"},
	"removed by a gate": {func(t *testing.T, e *aclResumeEnv) {
		if err := e.srv.startRemoval(context.Background(), "acme", "author", "corp", "revoked", "corp"); err != nil {
			t.Fatal(err)
		}
	}, "user disabled"},
	"deleted": {func(t *testing.T, e *aclResumeEnv) {
		rec := httptest.NewRecorder()
		// The fixture has an access-control resolver, so the delete asks the
		// caller's compiled set, which the middleware puts on a real request.
		req := bodyReq("DELETE", "/v1/_users/author", "", userOperator("acme"), "subject", "author")
		e.srv.handleDeleteUser(rec, req.WithContext(e.principalCtxWith(t, "ops", auth.ScopeTenant)))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("delete the author = %d: %s", rec.Code, rec.Body.String())
		}
	}, "user deleted"},
}

func TestScheduleFire_ARemovedAuthorsScheduleStartsNothing(t *testing.T) {
	for name, tc := range endAuthor {
		t.Run(name, func(t *testing.T) {
			e := aclResumeFixture(t, false, map[string][][]providers.Event{"worker": {endTurn()}})
			defID := e.createSchedule(t, e.operatorCtx(t), "nightly", "worker")
			tc.end(t, e)
			stop := e.startScheduler(t)
			state := e.waitScheduleStatus(t, defID, "failed")
			stop()
			if !strings.Contains(state.LastError, "author") || !strings.Contains(state.LastError, tc.reason) {
				t.Errorf("last_error = %q; want it to name the author's account and %q", state.LastError, tc.reason)
			}
			if state.LastRunID != "" || state.FireCount != 0 || !state.NextRunAt.After(time.Now()) {
				t.Errorf("state = run %q, fire_count %d, next %v; want no run, 0, advanced", state.LastRunID, state.FireCount, state.NextRunAt)
			}
			if n := e.prov.callsOf("worker"); n != 0 {
				t.Errorf("the refused fire made %d model call(s)", n)
			}
			if row, err := e.st.ScheduleDefGet(context.Background(), defID); err != nil || row.Retired {
				t.Errorf("the definition was not left in place: retired %v, %v", row.Retired, err)
			}
		})
	}
}

func TestWebhookDelivery_ARemovedAuthorsWebhookStartsNothing(t *testing.T) {
	for name, tc := range endAuthor {
		t.Run(name, func(t *testing.T) {
			e := aclResumeFixture(t, false, map[string][][]providers.Event{"worker": {endTurn()}})
			mux := e.createWebhook(t, e.operatorCtx(t), "hook", "worker")
			tc.end(t, e)
			if w := deliverSigned(mux, "hook"); w.Code != http.StatusForbidden {
				t.Errorf("delivery = %d %s; want 403", w.Code, w.Body.String())
			}
			if n := e.prov.callsOf("worker"); n != 0 {
				t.Errorf("the refused delivery made %d model call(s)", n)
			}
		})
	}
}

// The refusal is the account's state now, not a mark on the definition: the
// same delivery is accepted again once the author is active again.
func TestWebhookDelivery_AReEnabledAuthorsWebhookFiresAgain(t *testing.T) {
	e := aclResumeFixture(t, false, map[string][][]providers.Event{"worker": {endTurn()}})
	mux := e.createWebhook(t, e.operatorCtx(t), "hook", "worker")
	e.patchAuthor(t, "disabled")
	if w := deliverSigned(mux, "hook"); w.Code != http.StatusForbidden {
		t.Fatalf("delivery with the author disabled = %d %s; want 403", w.Code, w.Body.String())
	}
	e.patchAuthor(t, "active")
	if w := deliverSigned(mux, "hook"); w.Code != http.StatusAccepted {
		t.Errorf("delivery with the author active again = %d %s; want 202", w.Code, w.Body.String())
	}
}

// An armed team subscription starts its walks on its promoter's authority, so
// a removed promoter's starts none, and the message stays on the source.
func TestTeamSubscription_ARemovedPromotersTeamStartsNoWalk(t *testing.T) {
	for name, tc := range endAuthor {
		t.Run(name, func(t *testing.T) {
			e := subscriptionFixture(t, false, map[string][][]providers.Event{"worker": {endTurn()}})
			if res, err := e.srv.TeamDef(e.operatorCtx(t), json.RawMessage(`{"op":"promote","def_id":"`+e.defID+`"}`)); err != nil || res.IsError {
				t.Fatalf("promote: %v %s", err, res.Text)
			}
			tc.end(t, e.aclResumeEnv)
			e.publish(t)
			if n := e.sweep(t); n != 0 {
				t.Errorf("the sweep started %d walk(s) for a removed promoter", n)
			}
			if _, ok := e.walkRun(t); ok {
				t.Error("a removed promoter's subscription started a walk")
			}
			if n := e.prov.callsOf("worker"); n != 0 {
				t.Errorf("the refused walk made %d model call(s)", n)
			}
			if !e.sourceStillHasWork(t) {
				t.Error("the refused walk acked its source")
			}
		})
	}
}

// A user made again under a deleted subject may be another person, and the
// deleted one may still hold a webhook's secret. What was written before the
// deletion stays refused; what the new account writes fires.
func TestTriggerFire_ARecreatedSubjectDoesNotReviveTheDeletedAuthorsDefinitions(t *testing.T) {
	t.Run("schedule", func(t *testing.T) {
		e := aclResumeFixture(t, false, map[string][][]providers.Event{"worker": {endTurn()}})
		old := e.createSchedule(t, e.operatorCtx(t), "old", "worker")
		endAuthor["deleted"].end(t, e)
		fresh := e.createSchedule(t, e.operatorCtx(t), "fresh", "worker")
		stop := e.startScheduler(t)
		state := e.waitScheduleStatus(t, old, "failed")
		e.waitScheduleStatus(t, fresh, "completed")
		stop()
		if !strings.Contains(state.LastError, "user deleted") || state.LastRunID != "" {
			t.Errorf("the old schedule: run %q, last_error %q; want no run, user deleted", state.LastRunID, state.LastError)
		}
	})
	t.Run("webhook", func(t *testing.T) {
		e := aclResumeFixture(t, false, map[string][][]providers.Event{"worker": {endTurn()}})
		e.createWebhook(t, e.operatorCtx(t), "old", "worker")
		endAuthor["deleted"].end(t, e)
		mux := e.createWebhook(t, e.operatorCtx(t), "fresh", "worker")
		if w := deliverSigned(mux, "old"); w.Code != http.StatusForbidden {
			t.Errorf("delivery to the old webhook = %d %s; want 403", w.Code, w.Body.String())
		}
		if w := deliverSigned(mux, "fresh"); w.Code != http.StatusAccepted {
			t.Errorf("delivery to the new webhook = %d %s; want 202", w.Code, w.Body.String())
		}
	})
	t.Run("team subscription", func(t *testing.T) {
		e := subscriptionFixture(t, false, map[string][][]providers.Event{"worker": {endTurn()}})
		if res, err := e.srv.TeamDef(e.operatorCtx(t), json.RawMessage(`{"op":"promote","def_id":"`+e.defID+`"}`)); err != nil || res.IsError {
			t.Fatalf("promote: %v %s", err, res.Text)
		}
		endAuthor["deleted"].end(t, e.aclResumeEnv)
		seedUser(t, e.st, "acme", "author", "tenant", "active")
		subs, err := e.srv.listTeamSubscriptions(context.Background())
		if err != nil || len(subs) != 1 {
			t.Fatalf("subscriptions = %+v, %v", subs, err)
		}
		// The ctx a sweep starts a walk under.
		ctx := e.srv.subscriptionCtx(authz.WithMode(context.Background(), authz.ModeCompat), subs[0])
		if _, err := e.srv.subscriptionOwnerCtx(ctx, subs[0]); err == nil || !strings.Contains(err.Error(), "user deleted") {
			t.Errorf("the old promote: %v; want user deleted", err)
		}
		subs[0].PromotedAt = time.Now() // promoted again by the new account
		if _, err := e.srv.subscriptionOwnerCtx(ctx, subs[0]); err != nil {
			t.Errorf("promoted by the new account: %v", err)
		}
	})
}

// userReadFault fails the read of one subject's account.
type userReadFault struct {
	store.Store
	subject string
}

func (f userReadFault) UserGet(ctx context.Context, tenant, subject string) (store.UserRow, error) {
	if subject == f.subject {
		return store.UserRow{}, errors.New("store down")
	}
	return f.Store.UserGet(ctx, tenant, subject)
}

// A definition a run acting as its user wrote is held to the author of the
// webhook that started the run. With that account gone the run would not have
// started, so what it left behind starts nothing either.
func TestTriggerAuthorRemoved_AsksAboutEveryoneTheAuthorIsHeldTo(t *testing.T) {
	e := aclResumeFixture(t, false, nil)
	seedUser(t, e.st, "acme", "eve", "tenant", "active")
	seedUser(t, e.st, "acme", "boss", "tenant", "active")
	seedUser(t, e.st, "acme", "gone", "tenant", "disabled")
	seedUser(t, e.st, "other", "boss", "tenant", "disabled") // not the one named
	ref := func(subject string, held ...string) *authz.SubjectRef {
		r := &authz.SubjectRef{TenantID: "acme", Subject: subject, Class: "tenant"}
		for _, h := range held {
			r.HeldTo = append(r.HeldTo, authz.SubjectRef{TenantID: "acme", Subject: h, Class: "tenant"})
		}
		return r
	}
	for name, tc := range map[string]struct {
		author *authz.SubjectRef
		want   string // a prefix of the reason; "" when it may fire
	}{
		"nobody recorded":                 {nil, ""},
		"active":                          {ref("eve"), ""},
		"no user record":                  {ref("config-principal"), ""},
		"disabled":                        {ref("gone"), "user disabled"},
		"active, held to an active one":   {ref("eve", "boss"), ""},
		"active, held to a disabled one":  {ref("eve", "gone"), "user disabled"},
		"active, the last held is ended":  {ref("eve", "boss", "gone"), "user disabled"},
		"active, held to one with no row": {ref("eve", "config-principal"), ""},
	} {
		got, err := e.srv.TriggerAuthorRemoved(context.Background(), tc.author, time.Now())
		if err != nil || (got == "") != (tc.want == "") || !strings.HasPrefix(got, tc.want) {
			t.Errorf("%s: %q, %v; want %q", name, got, err, tc.want)
		}
	}
	e.srv.store = userReadFault{e.st, "boss"}
	for name, author := range map[string]*authz.SubjectRef{"the author": ref("boss"), "one held to": ref("eve", "boss")} {
		if got, err := e.srv.TriggerAuthorRemoved(context.Background(), author, time.Now()); err == nil {
			t.Errorf("%s cannot be read: %q and no error", name, got)
		}
	}
}
