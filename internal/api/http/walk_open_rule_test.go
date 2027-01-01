package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func walkRule(effect authz.Effect, verb string, resources ...string) authz.Rule {
	return authz.Rule{Effect: effect, Actions: []string{verb}, Resources: resources}
}

// seedWalkTalk writes what a run records while it talks: the prompt it was
// built with, its input, and its answer.
func seedWalkTalk(t *testing.T, st store.Store, runID, say string) {
	t.Helper()
	for _, e := range []struct {
		typ     string
		payload any
	}{
		{"system_prompt", map[string]any{"text": "MEMORY of the starter"}},
		{string(providers.EventPromptSnapshot), providers.Event{Type: providers.EventPromptSnapshot, PromptSnapshot: &providers.PromptSnapshotInfo{
			System: []providers.ContentBlock{{Text: "MEMORY of the starter"}}}}},
		{"text", providers.Event{Type: providers.EventText, Text: say}},
	} {
		b, err := json.Marshal(e.payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.AppendEvent(context.Background(), runID, e.typ, b); err != nil {
			t.Fatal(err)
		}
	}
}

// `open` on a label shows a colleague what was said in the walk and in its
// runs, in every rollout mode, without the prompt the run was built with, and
// each such read is in the audit log.
func TestWalkOpen_ARuleShowsWhatWasSaidAndRecordsEachRead(t *testing.T) {
	srv, mux := runReadServer(t)
	sink := &captureSink{}
	srv.SetTokenAudit(sink)
	ctx := context.Background()
	walk, inner := seedWalk(t, srv.store, "acme", "alice", map[string]string{"project": "p_81"})
	run, err := srv.store.GetRun(ctx, inner)
	if err != nil {
		t.Fatal(err)
	}
	seedWalkTalk(t, srv.store, inner, "said in the walk")
	// Alice went on in the member's session by herself: not in the walk.
	later, err := srv.store.CreateRun(ctx, run.SessionID, store.RunIdentity{AgentID: "a_later", UserID: "alice", TenantID: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	seedWalkTalk(t, srv.store, later.ID, "PRIVATE afterwards")

	eff := memberBaselineSet(t, "acme", "bob", walkRule(authz.Allow, "open", "walk:project/p_81"))
	for _, mode := range []authz.Mode{authz.ModeCompat, authz.ModeShadow, authz.ModeEnforce} {
		bob := authz.WithMode(auth.WithPrincipal(ctx, member("acme", "bob", eff)), mode)
		for _, tc := range []struct{ path, want, read string }{
			{"/v1/runs/" + walk, "SECRET answer", "run"},
			{"/v1/agents/a_" + walk, "SECRET answer", "run"},
			{"/v1/sessions/" + run.SessionID + "/transcript", "said in the walk", "transcript"},
			{"/v1/runs/" + inner + "/stream", "said in the walk", "stream"},
		} {
			sink.mu.Lock()
			sink.evs = nil
			sink.mu.Unlock()
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, newLocalRequest(http.MethodGet, tc.path, nil).WithContext(bob))
			body := rec.Body.String()
			if rec.Code != http.StatusOK || !strings.Contains(body, tc.want) || strings.Contains(body, `"withheld"`) {
				t.Errorf("%s: GET %s = %d %s, want what was said", mode, tc.path, rec.Code, body)
			}
			if strings.Contains(body, "MEMORY") || strings.Contains(body, "PRIVATE") {
				t.Errorf("%s: GET %s shows the prompt or a run outside the walk: %s", mode, tc.path, body)
			}
			sink.mu.Lock()
			if len(sink.evs) != 1 || sink.evs[0].Action != "walk_opened" || sink.evs[0].ActorSubject != "bob" ||
				sink.evs[0].TargetSubject != "alice" || sink.evs[0].TargetTenant != "acme" || sink.evs[0].AclAction != tc.read {
				t.Errorf("%s: GET %s recorded %+v, want one walk_opened of bob on alice's run", mode, tc.path, sink.evs)
			}
			sink.mu.Unlock()
		}

		// A listing would show text unrecorded, so its rows stay without.
		sink.mu.Lock()
		sink.evs = nil
		sink.mu.Unlock()
		for path, rows := range map[string]int{"/v1/walks": 1, "/v1/runs?walk_id=" + walk: 2} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, newLocalRequest(http.MethodGet, path, nil).WithContext(bob))
			if b := rec.Body.String(); rec.Code != http.StatusOK || strings.Count(b, `"withheld"`) != rows || strings.Contains(strings.ToUpper(b), "SECRET") {
				t.Errorf("%s: GET %s = %d %s, want %d rows without content", mode, path, rec.Code, b, rows)
			}
		}
		list, err1 := srv.ListWalks(bob, connector.WalkFilter{})
		runs, err2 := srv.ListWalkRuns(bob, walk, 0, "")
		b, _ := json.Marshal(append(list.Runs, runs.Runs...))
		if err1 != nil || err2 != nil || strings.Count(string(b), `"withheld"`) != 3 || strings.Contains(strings.ToUpper(string(b)), "SECRET") {
			t.Errorf("%s: connector rows = %s (%v, %v), want 3 without content", mode, b, err1, err2)
		}
		if len(sink.evs) != 0 {
			t.Errorf("%s: a listing recorded %+v", mode, sink.evs)
		}

		// The connector's twins (MCP, and gRPC's stream).
		if r, err := srv.GetRunByRunID(bob, walk); err != nil || r.Content != "" || !strings.Contains(string(r.Result), "SECRET answer") {
			t.Errorf("%s: GetRunByRunID = %+v, %v; want it whole", mode, r, err)
		}
		var said []string
		if err := srv.StreamRunEvents(bob, inner, 0, func(ev providers.Event) error {
			said = append(said, string(ev.Type)+":"+ev.Text)
			return nil
		}); err != nil || !slices.Equal(said, []string{"text:said in the walk"}) {
			t.Errorf("%s: StreamRunEvents = %q, %v", mode, said, err)
		}
	}

	// Alice's own reads are whole, and nobody's business.
	sink.mu.Lock()
	sink.evs = nil
	sink.mu.Unlock()
	alice := auth.WithPrincipal(ctx, member("acme", "alice", memberBaselineSet(t, "acme", "alice", walkRule(authz.Allow, "open", "walk:*"))))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newLocalRequest(http.MethodGet, "/v1/sessions/"+run.SessionID+"/transcript", nil).WithContext(alice))
	if b := rec.Body.String(); !strings.Contains(b, "MEMORY") || !strings.Contains(b, "PRIVATE") || len(sink.evs) != 0 {
		t.Errorf("the starter's own transcript = %s (recorded %v), want all of it, unrecorded", b, sink.evs)
	}
}

// What was said is not served when the read cannot be recorded.
func TestWalkOpen_AReadThatCannotBeRecordedIsRefused(t *testing.T) {
	srv, mux := runReadServer(t)
	srv.SetTokenAudit(failingSink{err: errors.New("audit store down")})
	walk, inner := seedWalk(t, srv.store, "acme", "alice", map[string]string{"project": "p_81"})
	run, _ := srv.store.GetRun(context.Background(), inner)
	seedWalkTalk(t, srv.store, inner, "SECRET words")
	bob := auth.WithPrincipal(context.Background(), member("acme", "bob", memberBaselineSet(t, "acme", "bob", walkRule(authz.Allow, "open", "walk:*"))))
	for _, path := range []string{"/v1/runs/" + walk, "/v1/agents/a_" + walk, "/v1/sessions/" + run.SessionID + "/transcript", "/v1/runs/" + inner + "/stream"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, newLocalRequest(http.MethodGet, path, nil).WithContext(bob))
		if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "SECRET") {
			t.Errorf("GET %s = %d %s, want 503", path, rec.Code, rec.Body)
		}
	}
	if _, err := srv.GetRunByRunID(bob, walk); !errors.Is(err, connector.ErrAuditUnavailable) {
		t.Errorf("GetRunByRunID: %v", err)
	}
	if _, err := srv.GetRun(bob, "a_"+walk); !errors.Is(err, connector.ErrAuditUnavailable) {
		t.Errorf("GetRun: %v", err)
	}
	if err := srv.StreamRunEvents(bob, inner, 0, func(providers.Event) error { t.Error("an event was sent"); return nil }); !errors.Is(err, connector.ErrAuditUnavailable) {
		t.Errorf("StreamRunEvents: %v", err)
	}
}

// Who the verb does not reach, and what it never opens.
func TestWalkOpen_WhatStaysClosed(t *testing.T) {
	srv, mux := runReadServer(t)
	walk, inner := seedWalk(t, srv.store, "acme", "alice", map[string]string{"project": "p_81", "area": "legal"})
	run, _ := srv.store.GetRun(context.Background(), inner)
	seedWalkTalk(t, srv.store, inner, "SECRET words")
	set := func(rules ...authz.Rule) auth.Principal {
		return member("acme", "bob", memberBaselineSet(t, "acme", "bob", rules...))
	}
	openAll := walkRule(authz.Allow, "open", "walk:*")
	isolated := set(openAll)
	isolated.Scopes = []string{auth.ScopeUser}
	limited := set(openAll)
	limited.Restrictions = auth.Restrictions{Agents: []string{"writer"}}
	get := func(p auth.Principal, mode authz.Mode, method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, newLocalRequest(method, path, strings.NewReader(body)).WithContext(authz.WithMode(auth.WithPrincipal(context.Background(), p), mode)))
		return rec
	}
	content := []string{"/v1/sessions/" + run.SessionID + "/transcript", "/v1/runs/" + inner + "/stream"}
	for name, tc := range map[string]struct {
		p   auth.Principal
		row bool // the walk's row is still shown, without its content
	}{
		"no rule":                         {set(), false},
		"read alone":                      {set(walkRead(authz.Allow, "walk:*")), true},
		"another project":                 {set(walkRule(authz.Allow, "open", "walk:project/p_9")), false},
		"open denied on a second label":   {set(openAll, walkRead(authz.Allow, "walk:*"), walkRule(authz.Deny, "open", "walk:area/legal")), true},
		"read denied on a second label":   {set(openAll, walkRead(authz.Deny, "walk:area/legal")), false},
		"isolated":                        {isolated, false},
		"a token limited to other agents": {limited, false},
		"another tenant":                  {member("evil", "bob", memberBaselineSet(t, "evil", "bob", openAll)), false},
	} {
		for _, mode := range []authz.Mode{authz.ModeCompat, authz.ModeShadow, authz.ModeEnforce} {
			for _, path := range content {
				if rec := get(tc.p, mode, "GET", path, ""); rec.Code != http.StatusNotFound {
					t.Errorf("%s, %s: GET %s = %d %s, want 404", name, mode, path, rec.Code, rec.Body)
				}
			}
			rec := get(tc.p, mode, "GET", "/v1/runs/"+walk, "")
			if want := map[bool]int{true: 200, false: 404}[tc.row]; rec.Code != want || strings.Contains(rec.Body.String(), "SECRET") || tc.row != strings.Contains(rec.Body.String(), `"withheld"`) {
				t.Errorf("%s, %s: GET the walk = %d %s", name, mode, rec.Code, rec.Body)
			}
		}
	}
	// With the verb, the run's prompt and settings stay closed, and nobody acts.
	for _, id := range []string{walk, inner} {
		r, _ := srv.store.GetRun(context.Background(), id)
		for _, c := range []struct{ method, path, body string }{
			{"GET", "/v1/runs/" + id + "/prompt", ""},
			{"GET", "/v1/runs/" + id + "/config", ""},
			{"GET", "/v1/runs?parent_run_id=" + id, ""},
			{"POST", "/v1/runs/" + id + "/input", `{"text":"hi"}`},
			{"POST", "/v1/runs/" + id + "/review", `{"decision":"approve"}`},
			{"POST", "/v1/runs/" + id + "/compact", `{}`},
			{"POST", "/v1/runs/" + id + "/cancel", `{}`},
			{"PATCH", "/v1/runs/" + id + "/config", `{"max_iterations":3}`},
			{"POST", "/v1/agents/" + r.AgentID + "/cancel", `{}`},
			{"POST", "/v1/sessions/" + r.SessionID + "/messages", `{"segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`},
		} {
			if rec := get(set(openAll), authz.ModeCompat, c.method, c.path, c.body); rec.Code < 400 || rec.Code == 500 || strings.Contains(rec.Body.String(), "SECRET") {
				t.Errorf("%s %s = %d %s, want it refused", c.method, c.path, rec.Code, rec.Body)
			}
		}
	}
}

// An open event stream ends once the rule that opened it is gone.
func TestWalkOpen_TheStreamEndsWhenTheRuleIsTakenAway(t *testing.T) {
	f := newTailFixture(t)
	ctx := context.Background()
	sess, err := f.srv.store.CreateSession(ctx, "acme", "team:dev", "alice")
	if err != nil {
		t.Fatal(err)
	}
	walk, err := f.srv.store.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "team:dev", UserID: "alice", TenantID: "acme",
		ParentContext: &store.ParentContext{Labels: map[string]string{"project": "p"}}})
	if err != nil {
		t.Fatal(err)
	}
	seedWalkTalk(t, f.srv.store, walk.ID, "hello")
	for name, tc := range map[string]struct {
		rules []authz.Rule
		ends  bool
	}{
		"kept": {[]authz.Rule{walkRule(authz.Allow, "open", "walk:*")}, false},
		"gone": {nil, true},
		"read": {[]authz.Rule{walkRead(authz.Allow, "walk:*")}, true},
	} {
		now := member("acme", "bob", memberBaselineSet(t, "acme", "bob", tc.rules...))
		limit := 20 * time.Second
		if !tc.ends {
			limit = 500 * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(connector.WithStreamReauth(context.Background(), func(ctx context.Context) (context.Context, error) {
			return auth.WithPrincipal(ctx, now), nil
		}), limit)
		clock := &feedClock{now: time.Now()}
		if err := f.srv.tailRunEvents(ctx, walk.ID, 0, func(providers.Event) error { clock.Add(time.Minute); return nil }, quickTail(clock)); err != nil {
			t.Fatal(err)
		}
		if ended := ctx.Err() == nil; ended != tc.ends {
			t.Errorf("rule %s: the stream ended by itself = %v, want %v", name, ended, tc.ends)
		}
		cancel()
	}
}
