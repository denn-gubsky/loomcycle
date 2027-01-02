package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/redact"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
)

// getSteps issues GET /v1/walks/{walkID}/steps through the mux.
func getSteps(t *testing.T, mux http.Handler, ctx context.Context, walkID string, q url.Values) (int, connector.WalkSteps, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newLocalRequest(http.MethodGet, "/v1/walks/"+walkID+"/steps?"+q.Encode(), nil).WithContext(ctx))
	var out connector.WalkSteps
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v: %s", err, rec.Body)
		}
	}
	return rec.Code, out, rec.Body.String()
}

var aliceCtx = principalCtx("acme", "alice", auth.ScopeTenant)

// recordedWalk is a walk of alice's whose record a test writes by hand.
type recordedWalk struct {
	t    *testing.T
	srv  *Server
	id   string
	sess string
}

func newRecordedWalk(t *testing.T, srv *Server, labels map[string]string) *recordedWalk {
	t.Helper()
	w := &recordedWalk{t: t, srv: srv}
	w.id = w.run("team:dev", "", &store.ParentContext{Labels: labels})
	return w
}

func (w *recordedWalk) run(agent, parent string, pc *store.ParentContext) string {
	w.t.Helper()
	sess, err := w.srv.store.CreateSession(context.Background(), "acme", agent, "alice")
	if err != nil {
		w.t.Fatal(err)
	}
	r, err := w.srv.store.CreateRun(context.Background(), sess.ID, store.RunIdentity{AgentID: agent, UserID: "alice", TenantID: "acme",
		ParentRunID: parent, ParentContext: pc})
	if err != nil {
		w.t.Fatal(err)
	}
	return r.ID
}

func (w *recordedWalk) finish(runID string, status store.RunStatus, text string) {
	w.t.Helper()
	result, _ := json.Marshal(map[string]string{"final_text": text})
	if err := w.srv.store.FinishRun(context.Background(), runID, status, "", store.Usage{Result: result}, ""); err != nil {
		w.t.Fatal(err)
	}
}

func (w *recordedWalk) enter(visit int) {
	w.srv.recordWalkProgress(context.Background(), w.id, teamrun.Progress{State: fmt.Sprintf("s%d", visit), Visit: visit})
}

func (w *recordedWalk) member(visit int, answer string) string {
	w.t.Helper()
	id := w.run("writer", w.id, &store.ParentContext{WalkID: w.id, StateVisit: visit})
	w.finish(id, store.RunCompleted, answer)
	return id
}

func (w *recordedWalk) leave(visit int, edit func(*teamrun.Step)) {
	s := teamrun.Step{StepRecord: teamrun.StepRecord{State: fmt.Sprintf("s%d", visit), Handler: "agent", Edge: "success", Next: "next"},
		Visit: visit, Outcome: teamrun.StepDone, StartedAt: time.Now(), EndedAt: time.Now()}
	if edit != nil {
		edit(&s)
	}
	w.srv.recordWalkStep(context.Background(), w.id, s)
}

// The steps read after a detached walk equal the list a waiting call gets,
// and each names the run that worked it with its answer.
func TestWalkSteps_EqualTheListAWaitingCallGets(t *testing.T) {
	h := newWalkHarness(t)
	seedTenantTeam(t, h.st, "acme", "loop", limitedLoopTeam)
	req := httptest.NewRequest(http.MethodPost, "/v1/_teamdef", strings.NewReader(`{"op":"run","name":"loop","input":"go"}`))
	rec := httptest.NewRecorder()
	h.srv.handleSubstrateTeamDef(rec, req.WithContext(alicePrincipal(authz.WithMode(req.Context(), authz.ModeCompat))))
	var waited struct {
		RunID string `json:"run_id"`
		Steps []struct{ State, Edge, Next, Output, Limit, Agent string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &waited); err != nil || len(waited.Steps) != 8 {
		t.Fatalf("waited = %s (%v), want 8 steps", rec.Body, err)
	}

	mux := h.srv.Mux()
	code, got, body := getSteps(t, mux, aliceCtx, waited.RunID, nil)
	if code != http.StatusOK || got.Status != "completed" || got.Terminal != "done" || got.Recorded != "full" || got.NextCursor != "" || got.Content != "" {
		t.Fatalf("steps = %d %s", code, body)
	}
	if len(got.Steps) != len(waited.Steps) {
		t.Fatalf("%d steps, want %d: %s", len(got.Steps), len(waited.Steps), body)
	}
	for i, want := range waited.Steps {
		st := got.Steps[i]
		if st.State != want.State || st.Edge != want.Edge || st.Next != want.Next || st.Limit != want.Limit || st.Agent != want.Agent ||
			st.Visit != i+1 || st.Outcome != "done" || st.Handler != "agent" || st.EndedAt == "" {
			t.Errorf("step %d = %+v, want %+v", i, st, want)
		}
		if len(st.Members) != 1 || st.Members[0].Answer != want.Output || st.Members[0].Agent != "writer" || st.Members[0].Status != "completed" {
			t.Errorf("step %d's members = %+v, want one that answered %q", i, st.Members, want.Output)
		}
	}

	// Page by page, each step once, with the same members.
	var paged []connector.WalkStep
	for q := (url.Values{"limit": {"3"}}); ; {
		_, page, body := getSteps(t, mux, aliceCtx, waited.RunID, q)
		paged = append(paged, page.Steps...)
		if page.NextCursor == "" {
			break
		}
		if len(page.Steps) != 3 || len(paged) > 8 {
			t.Fatalf("page = %s", body)
		}
		q.Set("cursor", page.NextCursor)
	}
	a, _ := json.Marshal(got.Steps)
	b, _ := json.Marshal(paged)
	if string(a) != string(b) {
		t.Errorf("paged = %s\nwant %s", b, a)
	}
}

// What the record lacks is said, and never made up.
func TestWalkSteps_SayHowCompleteTheRecordIs(t *testing.T) {
	srv, mux := runReadServer(t)
	for _, tc := range []struct {
		name     string
		write    func(w *recordedWalk)
		status   store.RunStatus // "" = still running
		recorded string
		outcomes string
	}{
		{"its server died in the second state", func(w *recordedWalk) { w.enter(1); w.leave(1, nil); w.enter(2) }, store.RunFailed, "partial", "done unfinished"},
		{"its server died in the first state", func(w *recordedWalk) { w.enter(1) }, store.RunFailed, "partial", "unfinished"},
		{"a step that could not be written", func(w *recordedWalk) { w.enter(1); w.enter(2); w.leave(2, nil) }, store.RunCompleted, "partial", "unfinished done"},
		{"the same, still running", func(w *recordedWalk) { w.enter(1); w.enter(2); w.leave(2, nil); w.enter(3) }, "", "partial", "unfinished done running"},
		{"running", func(w *recordedWalk) { w.enter(1); w.leave(1, nil); w.enter(2) }, "", "full", "done running"},
		{"in its first state", func(w *recordedWalk) { w.enter(1) }, "", "full", "running"},
		{"waiting to start", func(*recordedWalk) {}, "", "full", ""},
		{"started at an end state", func(w *recordedWalk) { w.enter(0) }, store.RunCompleted, "full", ""},
		{"from before the record", func(w *recordedWalk) { w.enter(1); w.enter(2); w.enter(0) }, store.RunCompleted, "none", ""},
		{"from before, with one state", func(w *recordedWalk) { w.enter(1); w.enter(0) }, store.RunCompleted, "none", ""},
		{"from before any event", func(*recordedWalk) {}, store.RunCompleted, "none", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newRecordedWalk(t, srv, nil)
			tc.write(w)
			if tc.status != "" {
				w.finish(w.id, tc.status, "")
			}
			code, got, body := getSteps(t, mux, aliceCtx, w.id, nil)
			var outcomes []string
			for _, s := range got.Steps {
				outcomes = append(outcomes, s.Outcome)
				if open := s.Outcome == "running" || s.Outcome == "unfinished"; open != (s.EndedAt == "") || open && (s.Edge != "" || s.Next != "") || s.StartedAt.IsZero() {
					t.Errorf("step = %+v", s)
				}
			}
			if code != http.StatusOK || got.Recorded != tc.recorded || strings.Join(outcomes, " ") != tc.outcomes || !strings.Contains(body, `"steps":[`) {
				t.Errorf("read = %d %s, want %s with %q", code, body, tc.recorded, tc.outcomes)
			}
		})
	}
}

// Only the runs the walk started are a step's members.
func TestWalkSteps_LeaveOutTheRunsBelowAMember(t *testing.T) {
	srv, mux := runReadServer(t)
	w := newRecordedWalk(t, srv, nil)
	w.enter(1)
	a, b := w.member(1, "one"), w.member(1, "two")
	w.run("helper", a, &store.ParentContext{WalkID: w.id, StateVisit: 1})
	w.run("team:inner", b, &store.ParentContext{WalkID: w.id, StateVisit: 1})
	w.run("observer", w.id, nil) // a child of the walk that worked no state
	w.leave(1, nil)
	_, got, body := getSteps(t, mux, aliceCtx, w.id, nil)
	if len(got.Steps) != 1 || len(got.Steps[0].Members) != 2 || got.Steps[0].Members[0].RunID != a || got.Steps[0].Members[1].RunID != b {
		t.Errorf("steps = %s, want the members %s and %s alone", body, a, b)
	}
}

// Long answers and large waves are cut, and pages end early, without losing a
// step.
func TestWalkSteps_StayWithinTheirSizes(t *testing.T) {
	srv, mux := runReadServer(t)
	w := newRecordedWalk(t, srv, nil)
	long := "x" + strings.Repeat("é", maxStepText) // the cut falls inside a character
	for visit := 1; visit <= 3; visit++ {
		w.enter(visit)
		for range maxStepMembers - 30 {
			w.member(visit, long)
		}
		w.leave(visit, nil)
	}
	w.enter(4)
	for range maxStepMembers + 1 {
		w.member(4, "short")
	}
	w.leave(4, nil)
	w.finish(w.id, store.RunCompleted, "")

	var visits []int
	for q := (url.Values{}); ; {
		code, page, body := getSteps(t, mux, aliceCtx, w.id, q)
		if code != http.StatusOK || len(page.Steps) == 0 {
			t.Fatalf("page = %d %.300s", code, body)
		}
		if len(body) > 2*maxStepsPageText {
			t.Errorf("a page of %d bytes", len(body))
		}
		for _, s := range page.Steps {
			visits = append(visits, s.Visit)
			want, cut := maxStepMembers-30, s.Visit < 4
			if !cut {
				want = maxStepMembers
			}
			if len(s.Members) != want || s.MembersTruncated == cut {
				t.Errorf("visit %d lists %d members, truncated %v", s.Visit, len(s.Members), s.MembersTruncated)
			}
			for _, m := range s.Members {
				if m.AnswerTruncated != cut || cut && m.Answer != long[:maxStepText-1] {
					t.Fatalf("visit %d: an answer of %d bytes, truncated %v", s.Visit, len(m.Answer), m.AnswerTruncated)
				}
			}
		}
		if page.NextCursor == "" {
			break
		}
		q.Set("cursor", page.NextCursor)
	}
	if !slices.Equal(visits, []int{1, 2, 3, 4}) {
		t.Errorf("read visits %v, want each once", visits)
	}
}

// A colleague whom a rule shows the walk reads its steps and labels, and
// nothing that was said. Nobody else learns that the walk exists.
func TestWalkSteps_WhoReadsWhat(t *testing.T) {
	srv, mux := runReadServer(t)
	w := newRecordedWalk(t, srv, map[string]string{"project": "p_81"})
	pc := func(visit int) *store.ParentContext {
		return &store.ParentContext{WalkID: w.id, StateVisit: visit, Labels: map[string]string{"project": "p_81"}}
	}
	w.enter(1)
	srv.recordWalkDecision(context.Background(), w.id, teamrun.DecisionVisit{State: "s1", Visit: 1, Edge: "conditional:yes", Next: "s2", Answer: `{"said":"SECRET decision"}`})
	w.leave(1, func(s *teamrun.Step) { s.Handler, s.Edge = "decision", "conditional:yes" })
	w.enter(2)
	m := w.run("writer", w.id, pc(2))
	w.finish(m, store.RunFailed, "SECRET answer")
	w.leave(2, func(s *teamrun.Step) {
		s.Outcome, s.Edge, s.Next, s.Err = teamrun.StepFailed, "", "", errors.New("SECRET error")
	})
	w.finish(w.id, store.RunFailed, "")
	plain := w.run("writer", "", nil) // no walk

	for who, ctx := range map[string]context.Context{"starter": auth.WithPrincipal(context.Background(), member("acme", "alice", memberBaselineSet(t, "acme", "alice"))), "operator": principalCtx("acme", "op", auth.ScopeTenant)} {
		code, got, body := getSteps(t, mux, ctx, w.id, nil)
		if code != http.StatusOK || len(got.Steps) != 2 || string(got.Steps[0].Decision) != `{"said":"SECRET decision"}` ||
			got.Steps[1].Error != "SECRET error" || got.Steps[1].Members[0].Answer != "SECRET answer" || got.Content != "" {
			t.Errorf("%s reads %d %s, want all of it", who, code, body)
		}
	}

	set := memberBaselineSet(t, "acme", "bob", walkRead(authz.Allow, "walk:project/p_81"))
	code, got, body := getSteps(t, mux, auth.WithPrincipal(context.Background(), member("acme", "bob", set)), w.id, nil)
	if code != http.StatusOK || strings.Contains(body, "SECRET") || got.Content != "withheld" || len(got.Steps) != 2 ||
		got.Steps[0].Edge != "conditional:yes" || got.Steps[1].Outcome != "failed" || len(got.Steps[1].Members) != 1 || got.Steps[1].Members[0].RunID != m {
		t.Errorf("a colleague reads %d %s, want the steps and labels without content", code, body)
	}

	// `open` shows what was said too, each page in the audit log, or not at all.
	sink := &captureSink{}
	srv.SetTokenAudit(sink)
	opener := auth.WithPrincipal(context.Background(), member("acme", "bob", memberBaselineSet(t, "acme", "bob", walkRule(authz.Allow, "open", "walk:project/p_81"))))
	code, got, body = getSteps(t, mux, opener, w.id, nil)
	if code != http.StatusOK || got.Content != "" || len(got.Steps) != 2 || string(got.Steps[0].Decision) != `{"said":"SECRET decision"}` ||
		got.Steps[1].Error != "SECRET error" || len(got.Steps[1].Members) != 1 || got.Steps[1].Members[0].Answer != "SECRET answer" {
		t.Errorf("a colleague with open reads %d %s, want what was said", code, body)
	}
	if len(sink.evs) != 1 || sink.evs[0].Action != "walk_opened" || sink.evs[0].ActorSubject != "bob" || sink.evs[0].TargetSubject != "alice" ||
		sink.evs[0].TargetName != "run:"+w.id || sink.evs[0].AclAction != "steps" {
		t.Errorf("the page recorded %+v, want one walk_opened of bob on alice's walk", sink.evs)
	}
	for _, q := range []url.Values{{"limit": {"1"}}, {"limit": {"1"}, "cursor": {"step_999999"}}} {
		getSteps(t, mux, opener, w.id, q)
	}
	if len(sink.evs) != 3 {
		t.Errorf("3 pages left %d records", len(sink.evs))
	}
	getSteps(t, mux, aliceCtx, w.id, nil)
	getSteps(t, mux, auth.WithPrincipal(context.Background(), member("acme", "bob", set)), w.id, nil)
	if len(sink.evs) != 3 {
		t.Errorf("the starter's read or a read without content was recorded, or a page was not: %+v", sink.evs)
	}
	srv.SetTokenAudit(failingSink{err: errors.New("audit store down")})
	if code, _, body := getSteps(t, mux, opener, w.id, nil); code != http.StatusServiceUnavailable || !strings.Contains(body, "audit_unavailable") || strings.Contains(body, "SECRET") {
		t.Errorf("a page that cannot be recorded = %d %s, want 503", code, body)
	}

	limited := member("acme", "bob", set)
	limited.Restrictions = auth.Restrictions{Agents: []string{"writer"}}
	for who, p := range map[string]auth.Principal{
		"no rule":                       member("acme", "bob", memberBaselineSet(t, "acme", "bob")),
		"another tenant":                member("evil", "alice", memberBaselineSet(t, "evil", "alice", walkRead(authz.Allow, "walk:*"))),
		"token limited to other agents": limited,
	} {
		if code, _, body := getSteps(t, mux, auth.WithPrincipal(context.Background(), p), w.id, nil); code != http.StatusNotFound || !strings.Contains(body, "unknown_walk_id") {
			t.Errorf("%s: %d %s, want 404", who, code, body)
		}
	}
	for path, want := range map[string]string{
		plain + "/steps":                       "404 unknown_walk_id",
		"r_nosuch/steps":                       "404 unknown_walk_id",
		"bad%20id/steps":                       "400 invalid_walk_id",
		w.id + "/steps?limit=0":                "400 invalid_limit",
		w.id + "/steps?limit=201":              "400 invalid_limit",
		w.id + "/steps?cursor=7":               "400 invalid_cursor",
		w.id + "/steps?cursor=step_x":          "400 invalid_cursor",
		w.id + "/steps?cursor=step_-1&limit=5": "400 invalid_cursor",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, newLocalRequest(http.MethodGet, "/v1/walks/"+path, nil).WithContext(aliceCtx))
		if got := fmt.Sprintf("%d %s", rec.Code, rec.Body); !strings.HasPrefix(got, want[:3]) || !strings.Contains(got, want[4:]) {
			t.Errorf("%s = %s, want %s", path, got, want)
		}
	}
}

// The connector's twin (MCP, gRPC) gives each reader what the route gives, and
// refuses what it refuses: no transport has an access rule of its own.
func TestConnectorListWalkSteps_AnswersEachReaderAsTheRouteDoes(t *testing.T) {
	srv, mux := runReadServer(t)
	sink := &captureSink{}
	srv.SetTokenAudit(sink)
	w := newRecordedWalk(t, srv, map[string]string{"project": "p_81"})
	for visit := 1; visit <= 2; visit++ {
		w.enter(visit)
		m := w.run("writer", w.id, &store.ParentContext{WalkID: w.id, StateVisit: visit, Labels: map[string]string{"project": "p_81"}})
		w.finish(m, store.RunCompleted, "SECRET answer")
		if err := srv.store.RunVerdictPut(context.Background(), store.RunVerdict{RunID: m, Verdict: "approved", Round: 1, At: time.Unix(100, 0).UTC(), RuledBy: "reviewer-1", RuledByTenant: "acme"}); err != nil {
			t.Fatal(err)
		}
		w.leave(visit, nil)
	}
	bob := func(rules ...authz.Rule) context.Context {
		return auth.WithPrincipal(context.Background(), member("acme", "bob", memberBaselineSet(t, "acme", "bob", rules...)))
	}
	opener := bob(walkRule(authz.Allow, "open", "walk:project/p_81"))
	for who, tc := range map[string]struct {
		ctx                  context.Context
		answer, by, recorded bool
	}{
		"starter":             {auth.WithPrincipal(context.Background(), member("acme", "alice", memberBaselineSet(t, "acme", "alice"))), true, true, false},
		"operator":            {aliceCtx, true, true, false},
		"colleague":           {bob(walkRead(authz.Allow, "walk:project/p_81")), false, false, false},
		"colleague with open": {opener, true, false, true},
	} {
		_, want, body := getSteps(t, mux, tc.ctx, w.id, url.Values{"limit": {"1"}})
		sink.mu.Lock()
		sink.evs = nil
		sink.mu.Unlock()
		got, err := srv.ListWalkSteps(tc.ctx, w.id, 1, "")
		if err != nil || got.NextCursor == "" || !sameJSON(t, got, want) {
			t.Errorf("%s: connector answers %+v, %v; the route %s", who, got, err, body)
			continue
		}
		b, _ := json.Marshal(got)
		if strings.Contains(string(b), "SECRET") != tc.answer || strings.Contains(string(b), "reviewer-1") != tc.by || (len(sink.evs) == 1) != tc.recorded {
			t.Errorf("%s reads %s (recorded %v), want answer %v, reviewer %v, record %v", who, b, sink.evs, tc.answer, tc.by, tc.recorded)
		}
		if next, err := srv.ListWalkSteps(tc.ctx, w.id, 0, got.NextCursor); err != nil || len(next.Steps) != 1 || next.Steps[0].Visit != 2 || next.NextCursor != "" {
			t.Errorf("%s: the second page = %+v, %v", who, next, err)
		}
	}

	var nf *store.ErrNotFound
	for who, ctx := range map[string]context.Context{"no rule": bob(), "another tenant": principalCtx("evil", "op", auth.ScopeTenant)} {
		if got, err := srv.ListWalkSteps(ctx, w.id, 0, ""); !errors.As(err, &nf) || len(got.Steps) > 0 {
			t.Errorf("%s: %+v, %v, want not found", who, got, err)
		}
	}
	srv.SetTokenAudit(failingSink{err: errors.New("audit store down")})
	if got, err := srv.ListWalkSteps(opener, w.id, 0, ""); !errors.Is(err, connector.ErrAuditUnavailable) || len(got.Steps) > 0 {
		t.Errorf("a page that cannot be recorded = %+v, %v", got, err)
	}
	for _, bad := range []struct {
		id, cursor string
		limit      int
	}{{"bad id", "", 0}, {w.id, "step_x", 0}, {w.id, "", -1}, {w.id, "", 201}} {
		if _, err := srv.ListWalkSteps(aliceCtx, bad.id, bad.limit, bad.cursor); !errors.Is(err, connector.ErrInvalidWalkSteps) {
			t.Errorf("%+v: %v, want ErrInvalidWalkSteps", bad, err)
		}
	}
}

func sameJSON(t *testing.T, a, b any) bool {
	t.Helper()
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	return string(x) == string(y)
}

// A step is recorded when the walk was cancelled under it, and its error is
// masked.
func TestWalkSteps_RecordSurvivesACancelAndIsMasked(t *testing.T) {
	srv, mux := runReadServer(t)
	srv.redactor = redact.New(map[string]string{"LOOMCYCLE_GITEA_TOKEN": "sk-very-secret-value-123456"}, true)
	w := newRecordedWalk(t, srv, nil)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	step := teamrun.Step{StepRecord: teamrun.StepRecord{State: "a", Handler: "agent"}, Visit: 1, Outcome: teamrun.StepFailed,
		Err: errors.New("refused key sk-very-secret-value-123456"), StartedAt: time.Now(), EndedAt: time.Now()}
	srv.recordWalkStep(gone, w.id, step)
	step.Visit, step.Outcome = 2, teamrun.StepCancelled
	srv.recordWalkStep(gone, w.id, step)
	w.finish(w.id, store.RunCancelled, "")

	_, got, body := getSteps(t, mux, aliceCtx, w.id, nil)
	if len(got.Steps) != 2 || !strings.HasPrefix(got.Steps[0].Error, "refused key ") || strings.Contains(body, "very-secret") ||
		got.Steps[1].Outcome != "cancelled" || got.Steps[1].Error != "" {
		t.Errorf("steps = %s, want the failure masked and the cancel without an error", body)
	}
	evs, err := srv.store.GetRunEventsSince(context.Background(), w.id, 0, 10)
	if err != nil || len(evs) != 2 || evs[0].Type != string(providers.EventTeamStep) || strings.Contains(string(evs[0].Payload), "very-secret") {
		t.Errorf("events = %+v (%v)", evs, err)
	}
}
