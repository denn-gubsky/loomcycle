package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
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

// plannerDef is the surface's agent as its run needs it: every grant to
// reopen the durable workspace and adopt the surface.
func plannerDef() config.AgentDef {
	return config.AgentDef{Model: "stub-model", SystemPrompt: "plan", Tools: []string{"Workspace", "Surface"},
		Workspace: &config.AgentWorkspace{Open: true, Durable: true, Link: true, Expose: true, Surface: true, SurfacePersist: true}}
}

// startHarness is the parked fixture served by a real server (New), so the
// start reads the owner's standing and the agent's definition, and RunOnce
// is the real one unless a test sets a fake runner.
type startHarness struct {
	*sharedFixture
	cfg  *config.Config
	prov *numberedProvider
}

// newStartHarness is newParkedFixture with on_event start, its record
// holding starter as whom started runs run as, served by a real server.
func newStartHarness(t *testing.T, starter store.WorkspaceSurfaceStarter) *startHarness {
	t.Helper()
	f := newParkedFixture(t)
	ctx := context.Background()
	e, err := f.st.WorkspaceExposureGet(ctx, "acme", parkedID)
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := store.ParsePersist(e.Persist)
	rec.OnEvent = store.SurfaceOnEventStart
	rec.Starter = &starter
	b, _ := json.Marshal(rec)
	next := string(b)
	if ok, err := f.st.WorkspaceExposureSetPersist(ctx, "acme", parkedID, e.Persist, &next, 0); err != nil || !ok {
		t.Fatal(ok, err)
	}
	cfg := makeBaseConfig()
	cfg.Agents = map[string]config.AgentDef{"planner": plannerDef()}
	prov := &numberedProvider{answer: "done"}
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{}, concurrency.New(4, 4, 100*time.Millisecond), f.st)
	srv.SetFluidIntake(f.srv.fluidLink, f.st, fluid.Limits{})
	srv.exposures = f.srv.exposures
	f.srv = srv
	f.fluid = srv.fluidSurface
	f.rebuild()
	return &startHarness{sharedFixture: f, cfg: cfg, prov: prov}
}

// aliceStarter is the starter alice's own run records.
var aliceStarter = store.WorkspaceSurfaceStarter{Isolated: true, ACLTenantID: "acme", ACLSubject: "alice", ACLClass: "member"}

// newStartFixture is newStartHarness with alice's own starter and a fake
// runner whose registered run is a running row of alice's.
func newStartFixture(t *testing.T) (*startHarness, *fakeSurfaceRunner) {
	t.Helper()
	h := newStartHarness(t, aliceStarter)
	ctx := context.Background()
	sess, err := h.st.CreateSession(ctx, "acme", "planner", "alice")
	if err != nil {
		t.Fatal(err)
	}
	run, err := h.st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_started", UserID: "alice", TenantID: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	fr := &fakeSurfaceRunner{runID: run.ID}
	h.srv.surfaceRunner = fr.run
	return h, fr
}

// claimReleased reports the parked surface's record holds no start.
func (h *startHarness) claimReleased(t *testing.T) bool {
	t.Helper()
	e, err := h.st.WorkspaceExposureGet(context.Background(), "acme", parkedID)
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := store.ParsePersist(e.Persist)
	return rec.Starting == nil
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
	if c.transport != authz.TransportSurface {
		t.Errorf("the run's transport = %q; want the runtime's own %q", c.transport, authz.TransportSurface)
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
	if w.Code != http.StatusAccepted || answerStart(t, w.Body.String()) != surfaceStartStarting {
		t.Fatalf("second tap: %d %s; want 202 with start starting", w.Code, w.Body)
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
	onFakeClock(t, func(t *testing.T) {
		f, _ := newStartFixture(t)
		release := make(chan struct{})
		defer close(release)
		f.srv.surfaceRunner = func(context.Context, runner.RunInput, runner.RunCallbacks) error {
			<-release
			return nil
		}
		asked := time.Now()
		w := f.postAs(bob, parkedBase+fluidEventPath, "application/json", startEvent)
		if answerStart(t, w.Body.String()) != surfaceStartStarting {
			t.Fatalf("a run that never registered: %s; want start starting", w.Body)
		}
		// On the fake clock even an hour's wait passes at once, so it is measured.
		if took := time.Since(asked); took > surfaceStartWait && os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") != "1" {
			t.Errorf("the answer took %v, want at most %v", took, surfaceStartWait)
		}
	})
}

// The run's transport is the runtime's own, whatever the member's event
// arrived on: a member never chooses how the owner's rules read it.
func TestSurfaceStart_MemberCannotChooseTheTransport(t *testing.T) {
	f, fr := newStartFixture(t)
	r := httptest.NewRequest(http.MethodPost, parkedBase+fluidEventPath, strings.NewReader(startEvent))
	r.Host = "board.example"
	r.Header.Set("Authorization", "Bearer lc_test")
	r.Header.Set("Content-Type", "application/json")
	r = r.WithContext(authz.WithTransport(auth.WithPrincipal(r.Context(), *bob), "webui"))
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("tap: %d %s", w.Code, w.Body)
	}
	calls := fr.called()
	if len(calls) != 1 || calls[0].transport != authz.TransportSurface {
		t.Fatalf("calls = %+v; want one run on transport %q", calls, authz.TransportSurface)
	}
	if !authz.IsTransportStamped(authz.TransportSurface) || !slices.Contains(authz.Transports, authz.TransportSurface) {
		t.Fatal("surface is not a transport a rule may name")
	}
}

// A recorded token that no longer authenticates (retired) starts nothing,
// before any admission: the claim is let go and the event stays queued.
func TestSurfaceStart_RetiredOwnerTokenRefuses(t *testing.T) {
	starter := aliceStarter
	starter.ACLTokenDefID = "tok_alice"
	h := newStartHarness(t, starter)
	ctx := context.Background()
	if _, err := h.st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{DefID: "tok_alice", Name: "u-alice", TenantID: "acme", Subject: "alice",
		TokenHash: "hash-alice", AllowedScopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}}); err != nil {
		t.Fatal(err)
	}
	fr := &fakeSurfaceRunner{runID: "run_x"}
	h.srv.surfaceRunner = fr.run
	if err := h.st.OperatorTokenDefSetRetiredAt(ctx, "tok_alice", time.Now().Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	w := h.postAs(bob, parkedBase+fluidEventPath, "application/json", startEvent)
	if w.Code != http.StatusAccepted || answerStart(t, w.Body.String()) != surfaceStartUnavailable {
		t.Fatalf("a tap with the owner's token retired: %d %s", w.Code, w.Body)
	}
	if n := len(fr.called()); n != 0 {
		t.Fatalf("%d runs started on a retired token", n)
	}
	if !h.claimReleased(t) {
		t.Fatal("the refused start kept its claim")
	}
	if n := len(h.parkedMessages(t, "events")); n != 1 {
		t.Fatalf("events queued = %d; want the tap kept", n)
	}
}

// A live token's current standing is taken: an isolated token makes the
// run isolated even when the record says otherwise.
func TestSurfaceStart_LiveTokenStandingNeverWidens(t *testing.T) {
	starter := aliceStarter
	starter.Isolated = false
	starter.ACLTokenDefID = "tok_alice"
	h := newStartHarness(t, starter)
	ctx := context.Background()
	if _, err := h.st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{DefID: "tok_alice", Name: "u-alice", TenantID: "acme", Subject: "alice",
		TokenHash: "hash-alice", AllowedScopes: []string{auth.ScopeRunsCreate, auth.ScopeUser}}); err != nil {
		t.Fatal(err)
	}
	fr := &fakeSurfaceRunner{runID: "run_x"}
	h.srv.surfaceRunner = fr.run
	h.postAs(bob, parkedBase+fluidEventPath, "application/json", startEvent)
	calls := fr.called()
	if len(calls) != 1 || !calls[0].in.Isolated {
		t.Fatalf("calls = %+v; want one isolated run", calls)
	}
}

// An agent definition that no longer holds what adopting needs starts no
// run: nothing is admitted or charged for a run that could not adopt.
func TestSurfaceStart_AgentWithoutGrantsRefused(t *testing.T) {
	f, fr := newStartFixture(t)
	def := plannerDef()
	def.Workspace.SurfacePersist = false
	f.cfg.Agents["planner"] = def
	w := f.postAs(bob, parkedBase+fluidEventPath, "application/json", startEvent)
	if answerStart(t, w.Body.String()) != surfaceStartUnavailable {
		t.Fatalf("a tap for an agent without surface_persist: %d %s", w.Code, w.Body)
	}
	if n := len(fr.called()); n != 0 {
		t.Fatalf("%d runs started for an agent that cannot adopt", n)
	}
	if !f.claimReleased(t) {
		t.Fatal("the refused start kept its claim")
	}
}

// The real RunOnce: an owner over their hard budget gets no run and no model
// call; the claim is let go and the event stays queued.
func TestSurfaceStart_RealRunOnceOwnerHardBudgetRefuses(t *testing.T) {
	h := newStartHarness(t, aliceStarter)
	one := int64(1)
	h.srv.limits.PutLimit(store.TokenLimitRow{TenantID: "acme", Scope: "user", ScopeID: "alice", HardLimit: &one})
	h.srv.limits.Add("acme", "alice", 5)
	w := h.postAs(bob, parkedBase+fluidEventPath, "application/json", startEvent)
	if w.Code != http.StatusAccepted || answerStart(t, w.Body.String()) != surfaceStartUnavailable {
		t.Fatalf("a tap over the owner's budget: %d %s; want start unavailable", w.Code, w.Body)
	}
	if n := len(h.prov.seen()); n != 0 {
		t.Fatalf("the model was called %d times over the owner's budget", n)
	}
	if !h.claimReleased(t) {
		t.Fatal("the refused start kept its claim")
	}
	if n := len(h.parkedMessages(t, "events")); n != 1 {
		t.Fatalf("events queued = %d; want the tap kept", n)
	}
}

// The real RunOnce: the owner's access-control rules deny `run agent:` for
// the surface's agent; the start is refused, the claim let go, and the
// event stays queued.
func TestSurfaceStart_RealRunOnceOwnerACLDenyRefuses(t *testing.T) {
	h := newStartHarness(t, aliceStarter)
	h.cfg.ACLs = map[string]config.ACLDefConfig{"no-planner": {Description: "d",
		Rules: []map[string]any{{"effect": "deny", "actions": []any{"run"}, "resources": []any{"agent:planner"}}}}}
	h.cfg.ACLBindings = []config.ACLBindingConfig{{Tenant: "acme", ACL: "no-planner", User: "alice"}}
	if err := config.ResolveACLConfig(h.cfg); err != nil {
		t.Fatal(err)
	}
	h.srv.SetACLResolver(aclres.New(h.st, authz.ModeCompat, 0))
	w := h.postAs(bob, parkedBase+fluidEventPath, "application/json", startEvent)
	if w.Code != http.StatusAccepted || answerStart(t, w.Body.String()) != surfaceStartUnavailable {
		t.Fatalf("a tap the owner's rules deny: %d %s; want start unavailable", w.Code, w.Body)
	}
	if n := len(h.prov.seen()); n != 0 {
		t.Fatalf("the model was called %d times on a denied start", n)
	}
	if !h.claimReleased(t) {
		t.Fatal("the refused start kept its claim")
	}
	if n := len(h.parkedMessages(t, "events")); n != 1 {
		t.Fatalf("events queued = %d; want the tap kept", n)
	}
}

// declaredAlice is alice signing in with a config-declared principal
// (RFC AO), whose runs record the principal's "cfg:" id as their token.
func declaredAlice(secret string) auth.DeclaredPrincipal {
	return auth.DeclaredPrincipal{Secret: secret, Principal: auth.Principal{TenantID: "acme", Subject: "alice",
		Scopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}, TokenDefID: "cfg:alice"}}
}

// newDeclaredStartHarness is a start harness whose record holds alice's
// declared principal as the starter, with a fake runner.
func newDeclaredStartHarness(t *testing.T, declared ...auth.DeclaredPrincipal) (*startHarness, *fakeSurfaceRunner) {
	t.Helper()
	starter := aliceStarter
	starter.ACLTokenDefID = "cfg:alice"
	h := newStartHarness(t, starter)
	h.cfg.ResolvedPrincipals = declared
	fr := &fakeSurfaceRunner{runID: "run_x"}
	h.srv.surfaceRunner = fr.run
	return h, fr
}

// A surface recorded from a declared principal's run starts while the
// principal is still declared: its "cfg:" id is the config's, not a minted
// token's, so it is read from the config as it is now.
func TestSurfaceStart_DeclaredPrincipalOwnerStarts(t *testing.T) {
	h, fr := newDeclaredStartHarness(t, declaredAlice("alice-declared-secret-0123456789"))
	w := h.postAs(bob, parkedBase+fluidEventPath, "application/json", startEvent)
	if got := answerStart(t, w.Body.String()); got == surfaceStartUnavailable {
		t.Fatalf("a tap on a surface of a declared principal: %d %s", w.Code, w.Body)
	}
	if n := len(fr.called()); n != 1 {
		t.Fatalf("%d runs started; want one", n)
	}
}

// A declared principal taken out of the config (or left with no secret)
// starts nothing: the starter is re-read at each start, as a minted token
// is.
func TestSurfaceStart_RemovedDeclaredPrincipalRefuses(t *testing.T) {
	inert := declaredAlice("")
	for name, declared := range map[string][]auth.DeclaredPrincipal{"removed": nil, "inert": {inert}} {
		t.Run(name, func(t *testing.T) {
			h, fr := newDeclaredStartHarness(t, declared...)
			w := h.postAs(bob, parkedBase+fluidEventPath, "application/json", startEvent)
			if answerStart(t, w.Body.String()) != surfaceStartUnavailable {
				t.Fatalf("a tap with the owner's principal gone: %d %s", w.Code, w.Body)
			}
			if n := len(fr.called()); n != 0 {
				t.Fatalf("%d runs started on a principal no longer declared", n)
			}
			if !h.claimReleased(t) {
				t.Fatal("the refused start kept its claim")
			}
		})
	}
}

// ownerStarterView is the starter fields of the owner's listing and state
// read of the parked surface.
type ownerStarterView struct {
	StarterState  string `json:"starter_state"`
	StarterReason string `json:"starter_reason"`
	StarterFix    string `json:"starter_fix"`
}

// ownerStarterViews reads the parked surface's starter fields from the
// owner's persistent listing and from the owner's state read.
func (h *startHarness) ownerStarterViews(t *testing.T) (listed, read ownerStarterView) {
	t.Helper()
	aliceRun := &auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{"runs:read", "runs:create"}}
	w := h.call(aliceRun, http.MethodGet, "/v1/workspaces/exposures?persistent=true", "", h.srv.handleExposureList, nil)
	var list struct {
		Exposures []ownerStarterView `json:"exposures"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); w.Code != http.StatusOK || err != nil || len(list.Exposures) != 1 {
		t.Fatalf("persistent list: %d %s", w.Code, w.Body)
	}
	w = h.call(aliceRun, http.MethodGet, "/", "", func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("id", parkedID)
		h.srv.handleExposureState(w, r)
	}, nil)
	if err := json.Unmarshal(w.Body.Bytes(), &read); w.Code != http.StatusOK || err != nil {
		t.Fatalf("state read: %d %s", w.Code, w.Body)
	}
	return list.Exposures[0], read
}

// The owner sees, without a tap, that their surface's starts would be
// refused for a token retired since it was recorded, and what fixes it;
// and sees ok while the recorded identity stands.
func TestSurfaceStart_OwnerSeesStaleStarter(t *testing.T) {
	starter := aliceStarter
	starter.ACLTokenDefID = "tok_alice"
	h := newStartHarness(t, starter)
	ctx := context.Background()
	if _, err := h.st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{DefID: "tok_alice", Name: "u-alice", TenantID: "acme", Subject: "alice",
		TokenHash: "hash-alice", AllowedScopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}}); err != nil {
		t.Fatal(err)
	}
	for _, v := range h.ownerStarterViewsSlice(t) {
		if v.StarterState != "ok" || v.StarterReason != "" || v.StarterFix != "" {
			t.Fatalf("a standing starter reads %+v; want ok", v)
		}
	}
	if err := h.st.OperatorTokenDefSetRetiredAt(ctx, "tok_alice", time.Now().Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, v := range h.ownerStarterViewsSlice(t) {
		if v.StarterState != "stale" || v.StarterReason != surfaceRefusedTokenGone || v.StarterFix == "" {
			t.Fatalf("a retired token's starter reads %+v; want stale, owner_token_gone, a fix", v)
		}
	}
}

// A surface with no starter recorded reads stale (no_starter); one on
// on_event queue says nothing of a starter.
func TestSurfaceStart_OwnerSeesMissingStarter(t *testing.T) {
	h := newStartHarness(t, store.WorkspaceSurfaceStarter{})
	for _, v := range h.ownerStarterViewsSlice(t) {
		if v.StarterState != "stale" || v.StarterReason != surfaceRefusedNoStarter || v.StarterFix == "" {
			t.Fatalf("no starter reads %+v; want stale, no_starter, a fix", v)
		}
	}
	q := newParkedFixture(t)
	aliceRun := &auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{"runs:read", "runs:create"}}
	w := q.call(aliceRun, http.MethodGet, "/v1/workspaces/exposures?persistent=true", "", q.srv.handleExposureList, nil)
	if strings.Contains(w.Body.String(), "starter_state") {
		t.Fatalf("a queue surface's listing names a starter: %s", w.Body)
	}
}

func (h *startHarness) ownerStarterViewsSlice(t *testing.T) []ownerStarterView {
	l, r := h.ownerStarterViews(t)
	return []ownerStarterView{l, r}
}

// A declared principal re-pointed at another subject or tenant since the
// start was recorded is not the owner: no starter.
func TestSurfaceStart_RepointedDeclaredPrincipalRefuses(t *testing.T) {
	for name, edit := range map[string]func(*auth.Principal){
		"subject": func(p *auth.Principal) { p.Subject = "carol" },
		"tenant":  func(p *auth.Principal) { p.TenantID = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			d := declaredAlice("alice-declared-secret-0123456789")
			edit(&d.Principal)
			h, fr := newDeclaredStartHarness(t, d)
			for _, v := range h.ownerStarterViewsSlice(t) {
				if v.StarterState != "stale" || v.StarterReason != surfaceRefusedNoStarter {
					t.Fatalf("a re-pointed principal reads %+v; want stale, no_starter", v)
				}
			}
			w := h.postAs(bob, parkedBase+fluidEventPath, "application/json", startEvent)
			if answerStart(t, w.Body.String()) != surfaceStartUnavailable || len(fr.called()) != 0 {
				t.Fatalf("a tap with the principal re-pointed: %d %s, %d runs", w.Code, w.Body, len(fr.called()))
			}
		})
	}
}

// A declared principal whose secret a minted token now shadows (the bearer
// path resolves the minted token first) is no longer the recorded identity.
func TestSurfaceStart_ShadowedDeclaredPrincipalRefuses(t *testing.T) {
	const secret = "alice-declared-secret-0123456789"
	h, fr := newDeclaredStartHarness(t, declaredAlice(secret))
	hasher, err := h.srv.hasher()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.OperatorTokenDefCreate(context.Background(), store.OperatorTokenDefRow{DefID: "tok_shadow", Name: "shadow",
		TenantID: "acme", Subject: "alice", TokenHash: hasher.Hash(secret), AllowedScopes: []string{auth.ScopeRunsCreate}}); err != nil {
		t.Fatal(err)
	}
	for _, v := range h.ownerStarterViewsSlice(t) {
		if v.StarterState != "stale" || v.StarterReason != surfaceRefusedTokenGone {
			t.Fatalf("a shadowed principal reads %+v; want stale, owner_token_gone", v)
		}
	}
	w := h.postAs(bob, parkedBase+fluidEventPath, "application/json", startEvent)
	if answerStart(t, w.Body.String()) != surfaceStartUnavailable || len(fr.called()) != 0 {
		t.Fatalf("a tap with the principal shadowed: %d %s, %d runs", w.Code, w.Body, len(fr.called()))
	}
}
