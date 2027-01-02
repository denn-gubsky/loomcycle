package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// send posts to the harness's run as the principal on ctx, past the sign-in.
func (h *reviewHarness) send(ctx context.Context, path, body string) {
	h.t.Helper()
	rec := httptest.NewRecorder()
	h.srv.Mux().ServeHTTP(rec, newLocalRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx))
	if rec.Code/100 != 2 {
		h.t.Fatalf("POST %s = %d %s", path, rec.Code, rec.Body)
	}
}

func (h *reviewHarness) verdicts(runID string) string {
	h.t.Helper()
	got, err := h.st.RunVerdictsOf(context.Background(), []string{runID})
	if err != nil {
		h.t.Fatal(err)
	}
	var out []string
	for _, v := range got[runID] {
		out = append(out, fmt.Sprintf("%s/%d by %s of %s", v.Verdict, v.Round, v.RuledBy, v.RuledByTenant))
	}
	return strings.Join(out, ", ")
}

// Each ruling is stored with the person who signed in, whatever the request
// says, and the run's transcript has the same verdicts and never the person.
func TestReview_VerdictsAreStoredWithWhoRuled(t *testing.T) {
	h := newReviewHarness(t)
	runID, _, _, stop := h.start(reviewRunBody)
	defer stop()
	by := func(subject string) context.Context { return principalCtx("default", subject, auth.ScopeAdmin) }
	run := "/v1/runs/" + runID
	h.waitHeld(runID, 1)
	h.send(by("reviewer-1"), run+"/review", `{"decision":"reject","feedback":"cover the rollback","by":"mallory","sent_by":"mallory"}`)
	h.waitHeld(runID, 2)
	h.send(by("reviewer-2"), run+"/input", `{"text":"and the tests"}`)
	h.waitHeld(runID, 3)
	h.send(by("reviewer-3"), run+"/retune", `{"review":false}`)
	h.waitStatus(runID, store.RunCompleted)

	if got, want := h.verdicts(runID), "sent_back/1 by reviewer-1 of default, sent_back/2 by reviewer-2 of default, released/3 by reviewer-3 of default"; got != want {
		t.Errorf("stored verdicts = %s\nwant %s", got, want)
	}
	evs, err := h.st.GetRunEventsSince(context.Background(), runID, 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	var rounds []string
	for i, ev := range evs {
		if strings.Contains(string(ev.Payload), "reviewer-") {
			t.Errorf("event %s names the reviewer: %s", ev.Type, ev.Payload)
		}
		if ev.Type != string(providers.EventReviewVerdict) {
			continue
		}
		var p providers.Event
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			t.Fatal(err)
		}
		rounds = append(rounds, fmt.Sprintf("%s/%d", p.ReviewVerdict.Verdict, p.ReviewVerdict.Round))
		if p.ReviewVerdict.Verdict == providers.VerdictSentBack && evs[i+1].Type != "user_input" {
			t.Errorf("after the verdict comes %s, want its feedback", evs[i+1].Type)
		}
	}
	if got := strings.Join(rounds, " "); got != "sent_back/1 sent_back/2 released/3" {
		t.Errorf("transcript verdicts = %s", got)
	}
}

// The steps show each ruling with its feedback. A colleague whom a rule shows
// the walk sees that an answer was sent back, and never by whom, nor what for.
func TestWalkSteps_VerdictsAndWhoMaySeeTheReviewer(t *testing.T) {
	srv, mux := runReadServer(t)
	w := newRecordedWalk(t, srv, map[string]string{"project": "p_81"})
	w.enter(1)
	m := w.run("writer", w.id, &store.ParentContext{WalkID: w.id, StateVisit: 1, Labels: map[string]string{"project": "p_81"}})
	w.finish(m, store.RunCompleted, "final answer")
	w.leave(1, nil)
	ctx := context.Background()
	emit := srv.makeRecordingEmit(ctx, m, tools.RunIdentityValue{}, "", runStateMeta{}, func(providers.Event) {})
	t0 := time.Date(2027, 1, 2, 3, 4, 5, 6000, time.UTC)
	rule := func(verdict string, round int, subject, tenant, feedback string) {
		emit(providers.Event{Type: providers.EventReviewVerdict, ReviewVerdict: &providers.ReviewVerdictInfo{
			Verdict: verdict, Round: round, At: t0.Add(time.Duration(round) * time.Second), RuledBy: subject, RuledByTenant: tenant}})
		if feedback != "" {
			if err := srv.store.AppendEvent(ctx, m, "user_input", []byte(`[{"role":"user","content":[{"type":"trusted-text","text":"`+feedback+`"}]}]`)); err != nil {
				t.Fatal(err)
			}
		}
	}
	rule("sent_back", 1, "reviewer-1", "acme", "SECRET one")
	rule("sent_back", 2, "reviewer-2", "platform", strings.Repeat("y", maxStepText+1))
	rule("expired", 3, "", "", "")

	starter := auth.WithPrincipal(ctx, member("acme", "alice", memberBaselineSet(t, "acme", "alice")))
	for who, as := range map[string]context.Context{"starter": starter, "operator": principalCtx("acme", "op", auth.ScopeTenant), "admin": principalCtx("other", "root", auth.ScopeAdmin)} {
		_, got, body := getSteps(t, mux, as, w.id, nil)
		if len(got.Steps) != 1 || len(got.Steps[0].Members) != 1 || len(got.Steps[0].Members[0].Verdicts) != 3 || got.ByWithheld {
			t.Errorf("%s reads %s, want three verdicts", who, body)
			continue
		}
		v := got.Steps[0].Members[0].Verdicts
		if v[0].By != "reviewer-1" || v[0].ByTenant != "" || v[0].Feedback != "SECRET one" || v[0].FeedbackTruncated || v[0].At != "2027-01-02T03:04:06.000006Z" ||
			v[1].By != "reviewer-2" || v[1].ByTenant != "platform" || len(v[1].Feedback) > maxStepText || !v[1].FeedbackTruncated ||
			v[2].Verdict != "expired" || v[2].By != "" || v[2].Feedback != "" {
			t.Errorf("%s reads the verdicts %s", who, body)
		}
	}

	colleague := auth.WithPrincipal(ctx, member("acme", "bob", memberBaselineSet(t, "acme", "bob", walkRead(authz.Allow, "walk:project/p_81"))))
	_, got, body := getSteps(t, mux, colleague, w.id, nil)
	if !got.ByWithheld || strings.Contains(body, "reviewer-") || strings.Contains(body, "platform") || strings.Contains(body, "SECRET") || strings.Contains(body, "yyy") {
		t.Errorf("a colleague reads %s, want by_withheld and neither a reviewer nor feedback", body)
	}
	if len(got.Steps) != 1 || len(got.Steps[0].Members) != 1 || len(got.Steps[0].Members[0].Verdicts) != 3 || got.Steps[0].Members[0].Verdicts[0].Verdict != "sent_back" {
		t.Errorf("a colleague reads %s, want the verdicts themselves", body)
	}

	// `open` shows what was said, feedback included, and still not who ruled:
	// not here, and not in the member's own record.
	srv.SetTokenAudit(&captureSink{})
	opener := auth.WithPrincipal(ctx, member("acme", "bob", memberBaselineSet(t, "acme", "bob", walkRule(authz.Allow, "open", "walk:project/p_81"))))
	_, got, body = getSteps(t, mux, opener, w.id, nil)
	if !got.ByWithheld || got.Content != "" || strings.Contains(body, "reviewer-") || strings.Contains(body, "platform") {
		t.Errorf("a colleague with open reads %s, want the content, by_withheld and no reviewer", body)
	}
	if len(got.Steps) != 1 || len(got.Steps[0].Members) != 1 || len(got.Steps[0].Members[0].Verdicts) != 3 ||
		got.Steps[0].Members[0].Verdicts[0].Feedback != "SECRET one" || !got.Steps[0].Members[0].Verdicts[1].FeedbackTruncated {
		t.Errorf("a colleague with open reads %s, want the feedback", body)
	}
	run, err := srv.store.GetRun(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/runs/" + m, "/v1/runs/" + m + "/stream", "/v1/sessions/" + run.SessionID + "/transcript"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, newLocalRequest(http.MethodGet, path, nil).WithContext(opener))
		if b := rec.Body.String(); rec.Code != http.StatusOK || strings.Contains(b, "reviewer-") || strings.Contains(b, "platform") ||
			path != "/v1/runs/"+m && !strings.Contains(b, "review_verdict") {
			t.Errorf("a colleague with open: GET %s = %d %s, want the verdicts without a reviewer", path, rec.Code, b)
		}
	}
}

// A no-trace caller is not recorded as the reviewer.
func TestSentBy_ANoTraceCallerIsNotRecorded(t *testing.T) {
	p := auth.Principal{TenantID: "acme", Subject: "ghost"}
	for retention, want := range map[string]string{"": "ghost", "none": ""} {
		p.Restrictions.Retention = retention
		if m := sentBy(auth.WithPrincipal(context.Background(), p), steer.Message{}); m.SentBy != want {
			t.Errorf("retention %q: SentBy = %q, want %q", retention, m.SentBy, want)
		}
	}
}
