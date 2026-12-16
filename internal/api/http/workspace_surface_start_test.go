package http

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IH P4b at the route: a member's event on a parked surface with
// on_event start starts one run of the owner's agent, as the owner.

// startCall is one run a surface's event asked the runner for.
type startCall struct {
	in           runner.RunInput
	hasPrincipal bool
	transport    string
}

// fakeSurfaceRunner stands in for RunOnce: it records each call and either
// refuses it (refuse) or registers the run as runID (a run row the test
// made, so the claim can read whether it lives).
type fakeSurfaceRunner struct {
	mu     sync.Mutex
	calls  []startCall
	refuse error
	runID  string
}

func (r *fakeSurfaceRunner) run(ctx context.Context, in runner.RunInput, cb runner.RunCallbacks) error {
	_, hasP := auth.PrincipalFromContext(ctx)
	r.mu.Lock()
	r.calls = append(r.calls, startCall{in: in, hasPrincipal: hasP, transport: authz.TransportFrom(ctx)})
	refuse, runID := r.refuse, r.runID
	r.mu.Unlock()
	if refuse != nil {
		return refuse
	}
	cb.OnRegistered("agent_1", runID, "sess_1", "")
	return nil
}

func (r *fakeSurfaceRunner) called() []startCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]startCall(nil), r.calls...)
}

// newStartFixture is newParkedFixture with on_event start, its record
// holding alice's identity as whom started runs run as, and the runner a
// fake whose registered run is a running row of alice's.
func newStartFixture(t *testing.T) (*sharedFixture, *fakeSurfaceRunner) {
	t.Helper()
	f := newParkedFixture(t)
	ctx := context.Background()
	e, err := f.st.WorkspaceExposureGet(ctx, "acme", parkedID)
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := store.ParsePersist(e.Persist)
	rec.OnEvent = store.SurfaceOnEventStart
	rec.Starter = &store.WorkspaceSurfaceStarter{Isolated: true, ACLTenantID: "acme", ACLSubject: "alice", ACLClass: "member"}
	b, _ := json.Marshal(rec)
	next := string(b)
	if ok, err := f.st.WorkspaceExposureSetPersist(ctx, "acme", parkedID, e.Persist, &next, 0); err != nil || !ok {
		t.Fatal(ok, err)
	}
	sess, err := f.st.CreateSession(ctx, "acme", "planner", "alice")
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_started", UserID: "alice", TenantID: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	fr := &fakeSurfaceRunner{runID: run.ID}
	f.srv.surfaceRunner = fr.run
	return f, fr
}

const startEvent = `{"node":"yes","name":"choose","value":true}`

func answerStart(t *testing.T, body string) string {
	t.Helper()
	var out struct {
		Start string `json:"start"`
	}
	_ = json.Unmarshal([]byte(body), &out)
	return out.Start
}

// A participant's tap starts one run of the owner's agent, as the owner,
// in the owner's tenant, on a context with no principal, with the
// identity the record holds, refused rather than queued for a slot; the
// event itself stays queued for the run.
func TestSurfaceStart_RunsAsOwnerChargedToOwner(t *testing.T) {
	f, fr := newStartFixture(t)
	w := f.postAs(bob, parkedBase+fluidEventPath, "application/json", startEvent)
	if w.Code != http.StatusAccepted || answerStart(t, w.Body.String()) != surfaceStartStarted {
		t.Fatalf("a participant's tap: %d %s; want 202 with start started", w.Code, w.Body)
	}
	calls := fr.called()
	if len(calls) != 1 {
		t.Fatalf("%d runs started; want 1", len(calls))
	}
	c := calls[0]
	if c.in.Agent != "planner" || c.in.UserID != "alice" || c.in.TenantID != "acme" {
		t.Errorf("run = agent %q user %q tenant %q; want the owner's planner in acme", c.in.Agent, c.in.UserID, c.in.TenantID)
	}
	if c.hasPrincipal {
		t.Error("the run's context carries a principal: the member's credential must not reach it")
	}
	if c.in.Admission != runner.AdmissionReject || !c.in.Isolated || c.in.CredentialsNoUserScope {
		t.Errorf("run admission %q isolated %v no_user_scope %v; want reject, the recorded isolation, the user's scope", c.in.Admission, c.in.Isolated, c.in.CredentialsNoUserScope)
	}
	if c.in.ACLOwner == nil || c.in.ACLOwner.Subject != "alice" || c.in.ACLOwner.TenantID != "acme" {
		t.Errorf("acl owner = %+v; want alice's", c.in.ACLOwner)
	}
	if c.transport == "" {
		t.Error("the run's context names no transport")
	}
	if n := len(f.parkedMessages(t, "events")); n != 1 {
		t.Errorf("events queued = %d; want the tap kept for the run", n)
	}
}

// The started run's prompt is the runtime's own text: nothing of the
// member's event (its name, node, value) nor the member's name is in it,
// and the surface's title goes only fenced as untrusted.
func TestSurfaceStart_MemberTextNeverInPrompt(t *testing.T) {
	f, fr := newStartFixture(t)
	w := f.postAs(bob, parkedBase+fluidEventPath, "application/json", startEvent)
	if w.Code != http.StatusAccepted {
		t.Fatalf("tap: %d %s", w.Code, w.Body)
	}
	calls := fr.called()
	if len(calls) != 1 {
		t.Fatalf("%d runs; want 1", len(calls))
	}
	trusted := 0
	for _, seg := range calls[0].in.Segments {
		for _, b := range seg.Content {
			for _, member := range []string{"bob", "choose", `"yes"`, "true"} {
				if strings.Contains(b.Text, member) {
					t.Fatalf("the prompt carries %q of the member's event: %q", member, b.Text)
				}
			}
			if b.Type == "trusted-text" {
				trusted++
				if !strings.Contains(b.Text, `"board"`) {
					t.Fatalf("the trusted prompt %q does not name the workspace", b.Text)
				}
			}
		}
	}
	if trusted != 1 {
		t.Fatalf("%d trusted blocks; want the runtime's one", trusted)
	}
}

// A second tap while the started run is live starts nothing; the tap is
// still queued.
func TestSurfaceStart_SingleFlight(t *testing.T) {
	f, fr := newStartFixture(t)
	if w := f.postAs(bob, parkedBase+fluidEventPath, "application/json", startEvent); answerStart(t, w.Body.String()) != surfaceStartStarted {
		t.Fatalf("first tap: %d %s", w.Code, w.Body)
	}
	w := f.postAs(alice, parkedBase+fluidEventPath, "application/json", startEvent)
	if w.Code != http.StatusAccepted || answerStart(t, w.Body.String()) != surfaceStartUnavailable {
		t.Fatalf("second tap: %d %s; want 202 with start unavailable", w.Code, w.Body)
	}
	if n := len(fr.called()); n != 1 {
		t.Fatalf("%d runs started; want 1", n)
	}
	if n := len(f.parkedMessages(t, "events")); n != 2 {
		t.Fatalf("events queued = %d; want both taps", n)
	}
}

// A viewer's post starts nothing (it is refused before anything is
// queued).
func TestSurfaceStart_ViewerPostStartsNothing(t *testing.T) {
	f, fr := newStartFixture(t)
	if w := f.postAs(carol, parkedBase+fluidEventPath, "application/json", startEvent); w.Code != http.StatusForbidden {
		t.Fatalf("a viewer's tap: %d %s; want 403", w.Code, w.Body)
	}
	if n := len(fr.called()); n != 0 {
		t.Fatalf("a viewer's post started %d runs", n)
	}
}

// An owner over their hard budget gets no run: the page is told the agent
// is unavailable, the event stays queued, and the claim is let go so a
// later tap may try again.
func TestSurfaceStart_OwnerHardBudgetRefusesAndKeepsEvent(t *testing.T) {
	f, fr := newStartFixture(t)
	fr.refuse = runner.ErrTokenLimitExceeded
	w := f.postAs(bob, parkedBase+fluidEventPath, "application/json", startEvent)
	if w.Code != http.StatusAccepted || answerStart(t, w.Body.String()) != surfaceStartUnavailable {
		t.Fatalf("a tap over the owner's budget: %d %s; want 202 with start unavailable", w.Code, w.Body)
	}
	if n := len(f.parkedMessages(t, "events")); n != 1 {
		t.Fatalf("events queued = %d; want the tap kept", n)
	}
	e, err := f.st.WorkspaceExposureGet(context.Background(), "acme", parkedID)
	if err != nil {
		t.Fatal(err)
	}
	if rec, _ := store.ParsePersist(e.Persist); rec.Starting != nil {
		t.Fatalf("a refused start kept its claim: %+v", rec.Starting)
	}
	f.postAs(bob, parkedBase+fluidEventPath, "application/json", startEvent)
	if n := len(fr.called()); n != 2 {
		t.Fatalf("%d starts asked; want a second once the first was refused", n)
	}
}

// With on_event queue, a tap starts nothing and the answer says nothing of
// a start.
func TestSurfaceStart_QueueSurfaceStartsNothing(t *testing.T) {
	f := newParkedFixture(t)
	fr := &fakeSurfaceRunner{runID: "run_x"}
	f.srv.surfaceRunner = fr.run
	w := f.postAs(bob, parkedBase+fluidEventPath, "application/json", startEvent)
	if w.Code != http.StatusAccepted || answerStart(t, w.Body.String()) != "" {
		t.Fatalf("a tap on a queue surface: %d %s", w.Code, w.Body)
	}
	if n := len(fr.called()); n != 0 {
		t.Fatalf("%d runs started on a queue surface", n)
	}
}

// The owner's own tap on their parked surface starts its run too.
func TestSurfaceStart_OwnersTapStarts(t *testing.T) {
	f, fr := newStartFixture(t)
	if w := f.postAs(alice, parkedBase+fluidEventPath, "application/json", startEvent); answerStart(t, w.Body.String()) != surfaceStartStarted {
		t.Fatalf("the owner's tap: %d %s", w.Code, w.Body)
	}
	if calls := fr.called(); len(calls) != 1 || calls[0].in.UserID != "alice" {
		t.Fatalf("calls = %+v", calls)
	}
}

// The started run's answer waits a bounded time: a run that has neither
// registered nor been refused by then is reported starting.
func TestSurfaceStart_AnswerIsBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("waits surfaceStartWait")
	}
	f, _ := newStartFixture(t)
	release := make(chan struct{})
	defer close(release)
	f.srv.surfaceRunner = func(context.Context, runner.RunInput, runner.RunCallbacks) error {
		<-release
		return nil
	}
	w := f.postAs(bob, parkedBase+fluidEventPath, "application/json", startEvent)
	if answerStart(t, w.Body.String()) != surfaceStartStarting {
		t.Fatalf("a run that never registered: %s; want start starting", w.Body)
	}
}
