package http

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// newResidentTestServer builds a server whose stub provider parks an interactive
// run after every turn (text "ok" → end_turn), with the steer registry wired so
// a resident child can park + be steered. The provider replays its events on
// each Call, so open + N sends all park cleanly.
func newResidentTestServer(t *testing.T) *Server {
	t.Helper()
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"child": {Model: "stub-model", SystemPrompt: "be brief"},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 8, MaxQueueDepth: 8},
	}
	cfg.Env.AuthToken = ""
	provider := &stubProvider{events: []providers.Event{
		{Type: providers.EventText, Text: "ok"},
		{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
	}}
	sem := concurrency.New(8, 8, 100*time.Millisecond)
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "resident.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(cfg, &stubResolver{p: provider}, []tools.Tool{}, sem, st)
	srv.SetSteerRegistry(steer.NewRegistry(0))
	return srv
}

func residentParentCtx(agentID, tenant string) context.Context {
	return tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{
		AgentID: agentID, TenantID: tenant,
	})
}

// waitResidentGone polls until the child is removed from the resident registry
// (its loop goroutine ran its teardown after a cancel).
func waitResidentGone(t *testing.T, srv *Server, runID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := srv.residentReg.get(runID); !ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("resident child %s was not reaped within the deadline", runID)
}

// TestResidentChild_OpenSendClose is the core RFC BK loop: open parks the child
// (state awaiting_input, first output captured), send resumes it for another
// turn, close reaps it — and a closed child is gone (send errors, re-close is a
// no-op). Everything below is real (prepareSubRun → loop → steer → park); only
// the provider is stubbed.
func TestResidentChild_OpenSendClose(t *testing.T) {
	srv := newResidentTestServer(t)
	ctx := residentParentCtx("parent-agent", "")

	runID, out, state, err := srv.openResidentChild(ctx, "child", "start", "", 0, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if runID == "" || state != "awaiting_input" || !strings.Contains(out, "ok") {
		t.Fatalf("open result: runID=%q state=%q out=%q", runID, state, out)
	}
	if n := srv.residentReg.countByParent("parent-agent"); n != 1 {
		t.Fatalf("expected 1 resident child, got %d", n)
	}

	out2, state2, err := srv.sendResidentChild(ctx, runID, "again", 0)
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if state2 != "awaiting_input" || !strings.Contains(out2, "ok") {
		t.Fatalf("send result: state=%q out=%q", state2, out2)
	}

	if err := srv.closeResidentChild(ctx, runID); err != nil {
		t.Fatalf("close: %v", err)
	}
	waitResidentGone(t, srv, runID)

	// Idempotent: closing an already-gone child is not an error.
	if err := srv.closeResidentChild(ctx, runID); err != nil {
		t.Errorf("second close should be a no-op, got %v", err)
	}
	// Sending to a gone child errors (not found).
	if _, _, err := srv.sendResidentChild(ctx, runID, "x", 0); err == nil {
		t.Error("send to a closed child should error")
	}
}

// TestResidentChild_PerRunCapErrors asserts op=open errors (not queues) once the
// opener holds the configured maximum resident children.
func TestResidentChild_PerRunCapErrors(t *testing.T) {
	srv := newResidentTestServer(t)
	srv.cfg().Env.MaxInteractiveChildren = 1
	ctx := residentParentCtx("parent-agent", "")

	runID, _, _, err := srv.openResidentChild(ctx, "child", "one", "", 0, 0)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	defer func() { _ = srv.closeResidentChild(ctx, runID) }()

	_, _, _, err = srv.openResidentChild(ctx, "child", "two", "", 0, 0)
	if err == nil {
		t.Fatal("second open should hit the per-run cap")
	}
	if !strings.Contains(err.Error(), "cap reached") {
		t.Errorf("unexpected cap error: %v", err)
	}
}

// TestResidentChild_TenantIsolation asserts a child is addressable only within
// its opener's tenant — a different tenant gets an opaque not-found on send and
// an opaque no-op on close (which must NOT reap the owner's child).
func TestResidentChild_TenantIsolation(t *testing.T) {
	srv := newResidentTestServer(t)
	owner := residentParentCtx("parent-a", "tenant-a")
	intruder := residentParentCtx("parent-b", "tenant-b")

	runID, _, _, err := srv.openResidentChild(owner, "child", "start", "", 0, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = srv.closeResidentChild(owner, runID) }()

	if _, _, err := srv.sendResidentChild(intruder, runID, "x", 0); err == nil {
		t.Error("cross-tenant send should be refused")
	}
	if err := srv.closeResidentChild(intruder, runID); err != nil {
		t.Errorf("cross-tenant close should be an opaque no-op, got %v", err)
	}
	if _, ok := srv.residentReg.get(runID); !ok {
		t.Error("cross-tenant close must NOT reap the owner's child")
	}
}

// residentPeers are runs in the opener's tenant that did not open its child
// and may still address it: the same user's other runs, isolated or not.
var residentPeers = []struct {
	name string
	id   tools.RunIdentityValue
}{
	{"same user, another run", tools.RunIdentityValue{AgentID: "a_alice_other", UserID: "alice", TenantID: "acme"}},
	{"same user isolated, another run", tools.RunIdentityValue{AgentID: "a_alice_other", UserID: "alice", TenantID: "acme", Isolated: true}},
}

// residentStrangers are runs in the opener's tenant that may not address its
// child: another user's run, isolated or not, whatever its agent id, and a
// tenant-level run no user started. A child's turns are its opener's
// conversation, and a person reads only its own.
var residentStrangers = []struct {
	name string
	id   tools.RunIdentityValue
}{
	{"other user", tools.RunIdentityValue{AgentID: "a_bob_run", UserID: "bob", TenantID: "acme"}},
	{"other user, opener's id", tools.RunIdentityValue{AgentID: "a_alice_lead", UserID: "bob", TenantID: "acme"}},
	{"tenant-level run", tools.RunIdentityValue{AgentID: "a_schedule_run", TenantID: "acme"}},
	{"other user isolated", tools.RunIdentityValue{AgentID: "a_bob_run", UserID: "bob", TenantID: "acme", Isolated: true}},
	{"other user isolated, opener's id", tools.RunIdentityValue{AgentID: "a_alice_lead", UserID: "bob", TenantID: "acme", Isolated: true}},
}

func residentOwnerCtx() context.Context {
	return tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{
		AgentID: "a_alice_lead", UserID: "alice", TenantID: "acme",
	})
}

func residentLastUsed(t *testing.T, srv *Server, runID string) time.Time {
	t.Helper()
	rc, ok := srv.residentReg.get(runID)
	if !ok {
		t.Fatalf("resident child %s not registered", runID)
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return rc.lastUsed
}

// TestResidentChild_SameUsersRunsCanAddressIt asserts a run of the opener's
// user that did not open the child — another run of the same user, isolated or
// not — drives it with send, poll and cancel, and that such a run can close it.
func TestResidentChild_SameUsersRunsCanAddressIt(t *testing.T) {
	srv := newResidentTestServer(t)
	owner := residentOwnerCtx()
	runID, _, _, err := srv.openResidentChild(owner, "child", "start", "", 0, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = srv.closeResidentChild(owner, runID) }()

	for _, c := range residentPeers {
		t.Run(c.name, func(t *testing.T) {
			caller := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), c.id)
			if out, state, err := srv.sendResidentChild(caller, runID, "again", 0); err != nil || state != "awaiting_input" || !strings.Contains(out, "ok") {
				t.Fatalf("send: out=%q state=%q err=%v", out, state, err)
			}
			if _, state, err := srv.pollResidentChild(caller, runID, 0); err != nil || state != "awaiting_input" {
				t.Fatalf("poll: state=%q err=%v", state, err)
			}
			if _, _, err := srv.cancelResidentChildTurn(caller, runID); err != nil {
				t.Fatalf("cancel: %v", err)
			}
		})
	}

	peer := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), residentPeers[0].id)
	if err := srv.closeResidentChild(peer, runID); err != nil {
		t.Fatalf("peer close: %v", err)
	}
	waitResidentGone(t, srv, runID)
}

// TestResidentChild_OtherUsersRunsCannotAddressIt asserts another user's run,
// isolated or not, and a tenant-level run get the unknown-id answer on send,
// poll, cancel and close for a user's child in their tenant, cannot move its
// idle clock, and cannot close it — while the opening run still drives it.
func TestResidentChild_OtherUsersRunsCannotAddressIt(t *testing.T) {
	srv := newResidentTestServer(t)
	owner := residentOwnerCtx()
	runID, _, _, err := srv.openResidentChild(owner, "child", "start", "", 0, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = srv.closeResidentChild(owner, runID) }()

	for _, c := range residentStrangers {
		t.Run(c.name, func(t *testing.T) {
			caller := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), c.id)
			ageResidentChild(t, srv, runID, time.Minute)
			before := residentLastUsed(t, srv, runID)
			if _, _, err := srv.sendResidentChild(caller, runID, "x", 0); err == nil || !strings.Contains(err.Error(), "not found") {
				t.Errorf("send: %v, want not found", err)
			}
			if _, _, err := srv.pollResidentChild(caller, runID, 0); err == nil || !strings.Contains(err.Error(), "not found") {
				t.Errorf("poll: %v, want not found", err)
			}
			if _, _, err := srv.cancelResidentChildTurn(caller, runID); err == nil || !strings.Contains(err.Error(), "not found") {
				t.Errorf("cancel: %v, want not found", err)
			}
			if got := residentLastUsed(t, srv, runID); !got.Equal(before) {
				t.Errorf("idle clock moved from %v to %v", before, got)
			}
			if err := srv.closeResidentChild(caller, runID); err != nil {
				t.Errorf("close: %v, want the opaque no-op", err)
			}
			// Close tears down asynchronously: give a wrongly honoured close time
			// to land before checking the child is still there.
			time.Sleep(50 * time.Millisecond)
			if _, ok := srv.residentReg.get(runID); !ok {
				t.Fatal("an isolated run's close reaped another user's child")
			}
		})
	}

	if _, state, err := srv.pollResidentChild(owner, runID, 0); err != nil || state != "awaiting_input" {
		t.Fatalf("owner poll: state=%q err=%v", state, err)
	}
	if out, state, err := srv.sendResidentChild(owner, runID, "again", 0); err != nil || state != "awaiting_input" || !strings.Contains(out, "ok") {
		t.Fatalf("owner send: out=%q state=%q err=%v", out, state, err)
	}
	if err := srv.closeResidentChild(owner, runID); err != nil {
		t.Fatalf("owner close: %v", err)
	}
	waitResidentGone(t, srv, runID)
}

// TestResidentChild_ReapReasonFollowsAddressing asserts why a child was reaped
// is told to every run that could have addressed it and to no isolated run of
// another user.
func TestResidentChild_ReapReasonFollowsAddressing(t *testing.T) {
	srv := newResidentTestServer(t)
	owner := residentOwnerCtx()
	runID, _, _, err := srv.openResidentChild(owner, "child", "start", "", 0, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv.sweepResidentChildren(time.Now().Add(24 * time.Hour))
	waitResidentGone(t, srv, runID)

	for _, c := range residentStrangers {
		caller := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), c.id)
		if _, _, err := srv.pollResidentChild(caller, runID, 0); err == nil || strings.Contains(err.Error(), "idle timeout") {
			t.Errorf("%s: poll %v, want a bare not-found", c.name, err)
		}
	}
	for _, c := range residentPeers {
		caller := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), c.id)
		if _, _, err := srv.pollResidentChild(caller, runID, 0); err == nil || !strings.Contains(err.Error(), "idle timeout") {
			t.Errorf("%s: poll %v, want the idle reason", c.name, err)
		}
	}
	if _, _, err := srv.pollResidentChild(owner, runID, 0); err == nil || !strings.Contains(err.Error(), "idle timeout") {
		t.Errorf("owner poll: %v, want the idle reason", err)
	}
}

// TestResidentChild_ParentTeardownReaps asserts the finishRunWithCancel backstop
// closes resident children a parent opened but never closed itself.
func TestResidentChild_ParentTeardownReaps(t *testing.T) {
	srv := newResidentTestServer(t)
	ctx := residentParentCtx("parent-agent", "")

	runID, _, _, err := srv.openResidentChild(ctx, "child", "start", "", 0, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv.closeResidentChildrenOf("parent-agent") // simulate the parent run ending
	waitResidentGone(t, srv, runID)
}

// TestResidentChild_IdleSweepReaps asserts an idle child (no send past its TTL)
// is reaped by the sweeper.
func TestResidentChild_IdleSweepReaps(t *testing.T) {
	srv := newResidentTestServer(t)
	ctx := residentParentCtx("parent-agent", "")

	runID, _, _, err := srv.openResidentChild(ctx, "child", "start", "", 0, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// One sweep far in the future → past any idle TTL → the child is reaped.
	srv.sweepResidentChildren(time.Now().Add(24 * time.Hour))
	waitResidentGone(t, srv, runID)
	// The parent's next call says why, not a bare not-found.
	if _, _, err := srv.sendResidentChild(ctx, runID, "again", 0); err == nil || !strings.Contains(err.Error(), "idle timeout") {
		t.Errorf("send to an idle-reaped child: %v, want the idle reason", err)
	}
}

// ageResidentChild moves a child's idle clock back by d, as if nothing had
// touched it for that long.
func ageResidentChild(t *testing.T, srv *Server, runID string, d time.Duration) {
	t.Helper()
	rc, ok := srv.residentReg.get(runID)
	if !ok {
		t.Fatalf("resident child %s not registered", runID)
	}
	rc.mu.Lock()
	rc.lastUsed = rc.lastUsed.Add(-d)
	rc.mu.Unlock()
}

// ageResidentTurn moves the start of a child's current turn back by d, as if
// the turn had been running that long.
func ageResidentTurn(t *testing.T, srv *Server, runID string, d time.Duration) {
	t.Helper()
	rc, ok := srv.residentReg.get(runID)
	if !ok {
		t.Fatalf("resident child %s not registered", runID)
	}
	rc.mu.Lock()
	rc.turnStarted = rc.turnStarted.Add(-d)
	rc.mu.Unlock()
}

// startRunningTurn opens a gated child and leaves a second turn running.
func startRunningTurn(t *testing.T, srv *Server, ctx context.Context, gate chan struct{}) string {
	t.Helper()
	gate <- struct{}{}
	runID, _, state, err := srv.openResidentChild(ctx, "child", "start", "", 0, 0)
	if err != nil || state != "awaiting_input" {
		t.Fatalf("open: state=%q err=%v", state, err)
	}
	t.Cleanup(func() { _ = srv.closeResidentChild(ctx, runID) })
	if _, state, err = srv.sendResidentChild(ctx, runID, "slow work", 100); err != nil || state != "running" {
		t.Fatalf("send: state=%q err=%v", state, err)
	}
	return runID
}

// A turn that has run past the ceiling is reaped, whatever the idle clock
// says, and the parent's calls name the ceiling as the reason — while the
// teardown is under way and after it.
func TestResidentChild_SweepReapsATurnPastTheCeiling(t *testing.T) {
	srv, gate := newGatedResidentServer(t)
	ctx := residentParentCtx("parent-agent", "")
	runID := startRunningTurn(t, srv, ctx, gate)

	ageResidentTurn(t, srv, runID, srv.residentMaxTurn()+time.Minute)
	srv.sweepResidentChildren(time.Now())

	if _, _, err := srv.pollResidentChild(ctx, runID, 5000); err == nil || !strings.Contains(err.Error(), "turn ceiling") {
		t.Errorf("poll of a child past the turn ceiling: %v, want the ceiling reason", err)
	}
	waitResidentGone(t, srv, runID)
	if _, _, err := srv.pollResidentChild(ctx, runID, 0); err == nil || !strings.Contains(err.Error(), "turn ceiling") {
		t.Errorf("poll after the teardown: %v, want the ceiling reason", err)
	}
	// The reason is not an oracle for another tenant.
	if _, _, err := srv.pollResidentChild(residentParentCtx("intruder", "other"), runID, 0); err == nil || strings.Contains(err.Error(), "ceiling") {
		t.Errorf("another tenant's poll: %v, want a bare not-found", err)
	}
}

// Polling a running turn keeps the child from going idle, but never from the
// turn ceiling: the ceiling's clock starts when the turn does.
func TestResidentChild_PollDoesNotExtendTheTurnCeiling(t *testing.T) {
	srv, gate := newGatedResidentServer(t)
	ctx := residentParentCtx("parent-agent", "")
	runID := startRunningTurn(t, srv, ctx, gate)

	ageResidentTurn(t, srv, runID, srv.residentMaxTurn()+time.Minute)
	if _, state, err := srv.pollResidentChild(ctx, runID, 0); err != nil || state != "running" {
		t.Fatalf("poll: state=%q err=%v", state, err)
	}
	srv.sweepResidentChildren(time.Now())
	waitResidentGone(t, srv, runID)
}

// The run that opened resident children closes them when it ends, completed
// or cancelled — the backstop the sweeper's rules do not replace.
func TestResidentChild_ParentRunEndClosesItsChildren(t *testing.T) {
	for _, end := range []string{"completed", "cancelled"} {
		t.Run(end, func(t *testing.T) {
			srv, parentAgentID, release, finish := startParentWithResidentChild(t)
			var children []residentInfo
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if children = srv.residentReg.listInfo(); len(children) == 1 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if len(children) != 1 || children[0].ParentAgentID != parentAgentID {
				t.Fatalf("the parent's resident child never opened: %+v", children)
			}
			// The parent is held in its next model call until here, so the
			// child is observed before the parent can end.
			if end == "cancelled" {
				if _, found := srv.cancelReg.Cancel(parentAgentID, "test cancel"); !found {
					t.Fatal("the parent run was not cancellable")
				}
			} else {
				close(release)
			}
			finish()
			waitResidentGone(t, srv, children[0].ChildRunID)
		})
	}
}

// startParentWithResidentChild posts a run of "lead" that opens a resident
// "child" and then holds its next model call until release is closed (it then
// answers and completes) or the run is cancelled. finish waits for the
// parent's POST to return.
func startParentWithResidentChild(t *testing.T) (*Server, string, chan struct{}, func()) {
	t.Helper()
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"lead":  {Model: "stub-model", SystemPrompt: "lead", Tools: []string{"Agent"}},
			"child": {Model: "stub-model", SystemPrompt: "child"},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 8, MaxQueueDepth: 8},
	}
	cfg.Env.AuthToken = ""
	done := func(text string) []providers.Event {
		return []providers.Event{
			{Type: providers.EventText, Text: text},
			{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
		}
	}
	prov := &parentChildProvider{
		scripts: [][]providers.Event{
			{
				{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "tu_open", Name: "Agent", Input: json.RawMessage(`{"op":"open","name":"child","prompt":"stay"}`)}},
				{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
			},
			done("child parked"),
		},
		release: make(chan struct{}),
		final:   done("lead done"),
	}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "parent_end.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{}, concurrency.New(8, 8, time.Second), st)
	srv.SetSteerRegistry(steer.NewRegistry(0))
	ts := httptest.NewServer(srv.Mux())
	t.Cleanup(ts.Close)

	const parentAgentID = "a_lead_parent"
	posted := make(chan struct{})
	go func() {
		defer close(posted)
		resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
			`{"agent":"lead","agent_id":"`+parentAgentID+`","segments":[{"role":"user","content":[{"type":"trusted-text","text":"go"}]}]}`))
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	return srv, parentAgentID, prov.release, func() {
		select {
		case <-posted:
		case <-time.After(10 * time.Second):
			t.Fatal("the parent run did not end")
		}
	}
}

// parentChildProvider replays scripts in call order; past them it waits for
// release (then answers final) or the call's ctx to be cancelled.
type parentChildProvider struct {
	calls   atomic.Int32
	scripts [][]providers.Event
	release chan struct{}
	final   []providers.Event
}

func (p *parentChildProvider) ID() string                    { return "stub" }
func (p *parentChildProvider) Probe(_ context.Context) error { return nil }
func (p *parentChildProvider) ListModels(_ context.Context) ([]string, error) {
	return []string{"stub-model"}, nil
}
func (p *parentChildProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}
func (p *parentChildProvider) Call(ctx context.Context, _ providers.Request) (<-chan providers.Event, error) {
	i := int(p.calls.Add(1)) - 1
	ch := make(chan providers.Event, 4)
	go func() {
		defer close(ch)
		if i < len(p.scripts) {
			for _, ev := range p.scripts[i] {
				ch <- ev
			}
			return
		}
		select {
		case <-p.release:
		case <-ctx.Done():
			return
		}
		for _, ev := range p.final {
			ch <- ev
		}
	}()
	return ch, nil
}

// A child whose turn is still running is working, not idle: a sweep far past
// its TTL leaves it alone, and the parent collects the turn with poll.
func TestResidentChild_SweepNeverReapsARunningTurn(t *testing.T) {
	srv, gate := newGatedResidentServer(t)
	ctx := residentParentCtx("parent-agent", "")

	gate <- struct{}{}
	runID, _, state, err := srv.openResidentChild(ctx, "child", "start", "", 0, 0)
	if err != nil || state != "awaiting_input" {
		t.Fatalf("open: state=%q err=%v", state, err)
	}
	defer func() { _ = srv.closeResidentChild(ctx, runID) }()

	if _, state, err = srv.sendResidentChild(ctx, runID, "slow work", 100); err != nil || state != "running" {
		t.Fatalf("send: state=%q err=%v", state, err)
	}
	// Long past the idle TTL by the idle clock, well inside the turn ceiling.
	ageResidentChild(t, srv, runID, 2*srv.residentChildIdleTTL())
	srv.sweepResidentChildren(time.Now())

	gate <- struct{}{}
	if out, state, err := srv.pollResidentChild(ctx, runID, 5000); err != nil || state != "awaiting_input" {
		t.Fatalf("poll after a sweep mid-turn: state=%q out=%q err=%v", state, out, err)
	}
	// A reaped child can still report its interrupted turn as parked; only a
	// further turn shows it is alive.
	assertResidentChildAlive(t, srv, ctx, gate, runID)
}

// assertResidentChildAlive runs one more turn on the child and requires it to
// park again: a reaped child's loop has exited, so the turn never completes.
func assertResidentChildAlive(t *testing.T, srv *Server, ctx context.Context, gate chan struct{}, runID string) {
	t.Helper()
	gate <- struct{}{}
	out, state, err := srv.sendResidentChild(ctx, runID, "are you there", 5000)
	if err != nil || state != "awaiting_input" {
		t.Fatalf("a further turn: state=%q out=%q err=%v — the child was reaped", state, out, err)
	}
}

// poll and cancel are uses of a child: each restarts its idle clock, so a
// parent that only polls does not lose the child to the sweeper.
func TestResidentChild_PollAndCancelRestartTheIdleClock(t *testing.T) {
	for _, op := range []string{"poll", "cancel"} {
		t.Run(op, func(t *testing.T) {
			srv := newResidentTestServer(t)
			ctx := residentParentCtx("parent-agent", "")
			runID, _, _, err := srv.openResidentChild(ctx, "child", "start", "", 0, 0)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer func() { _ = srv.closeResidentChild(ctx, runID) }()

			ttl := srv.residentChildIdleTTL()
			ageResidentChild(t, srv, runID, 2*ttl)
			if op == "poll" {
				_, _, err = srv.pollResidentChild(ctx, runID, 0)
			} else {
				_, _, err = srv.cancelResidentChildTurn(ctx, runID)
			}
			if err != nil {
				t.Fatalf("%s: %v", op, err)
			}
			srv.sweepResidentChildren(time.Now())

			out, state, err := srv.sendResidentChild(ctx, runID, "again", 0)
			if err != nil || state != "awaiting_input" {
				t.Fatalf("send after %s + sweep: state=%q out=%q err=%v — the child was reaped", op, state, out, err)
			}
		})
	}
}

// The idle clock restarts when a turn ends: a turn that ran longer than the
// TTL leaves the parent the whole TTL to collect it, not a reap at the next
// sweep.
func TestResidentChild_IdleClockStartsWhenTheTurnEnds(t *testing.T) {
	srv, gate := newGatedResidentServer(t)
	ctx := residentParentCtx("parent-agent", "")

	gate <- struct{}{}
	runID, _, _, err := srv.openResidentChild(ctx, "child", "start", "", 0, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = srv.closeResidentChild(ctx, runID) }()

	if _, state, err := srv.sendResidentChild(ctx, runID, "slow work", 100); err != nil || state != "running" {
		t.Fatalf("send: state=%q err=%v", state, err)
	}
	ageResidentChild(t, srv, runID, 2*srv.residentChildIdleTTL()) // the turn began long ago
	rc, _ := srv.residentReg.get(runID)
	td, _ := rc.currentTurnDone()
	gate <- struct{}{}
	select {
	case <-td:
	case <-time.After(5 * time.Second):
		t.Fatal("the turn did not end")
	}
	srv.sweepResidentChildren(time.Now())

	assertResidentChildAlive(t, srv, ctx, gate, runID)
}

// gatedProvider emits a line of text, then blocks before end_turn until the test
// releases its gate (or the turn's ctx is cancelled — RFC BH turn-cancel). Lets
// a test hold a turn "running" to exercise send timeout_ms / poll / cancel.
type gatedProvider struct {
	text string
	gate chan struct{} // one token per turn that should complete
}

func (g *gatedProvider) ID() string                    { return "stub" }
func (g *gatedProvider) Probe(_ context.Context) error { return nil }
func (g *gatedProvider) ListModels(_ context.Context) ([]string, error) {
	return []string{"stub-model"}, nil
}
func (g *gatedProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}
func (g *gatedProvider) Call(ctx context.Context, _ providers.Request) (<-chan providers.Event, error) {
	ch := make(chan providers.Event, 4)
	go func() {
		defer close(ch)
		ch <- providers.Event{Type: providers.EventText, Text: g.text}
		select {
		case <-g.gate:
			ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}
		case <-ctx.Done():
			// turn cancelled → emit nothing more; the loop re-parks the run.
		}
	}()
	return ch, nil
}

// newGatedResidentServer builds a resident-capable server driven by a gated
// provider. gate is buffered so the caller pre-fills a token for the open turn.
func newGatedResidentServer(t *testing.T) (*Server, chan struct{}) {
	t.Helper()
	cfg := &config.Config{
		Defaults:    config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents:      map[string]config.AgentDef{"child": {Model: "stub-model", SystemPrompt: "be brief"}},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 8, MaxQueueDepth: 8},
	}
	cfg.Env.AuthToken = ""
	gate := make(chan struct{}, 4)
	sem := concurrency.New(8, 8, 100*time.Millisecond)
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "gated.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(cfg, &stubResolver{p: &gatedProvider{text: "working", gate: gate}}, []tools.Tool{}, sem, st)
	srv.SetSteerRegistry(steer.NewRegistry(0))
	return srv, gate
}

// partialWhileRunning checks that a turn still running hands its output so
// far to its caller. out is what the bounded open or send returned at its
// timeout. On a loaded machine that timeout can run out before the child's
// turn has produced any text, so an empty out is not a failure by itself: the
// output must then show up in a snapshot while the turn is still running.
func partialWhileRunning(t *testing.T, srv *Server, ctx context.Context, runID, out string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out, "working") {
		if time.Now().After(deadline) {
			t.Fatalf("no partial output from the running turn: %q", out)
		}
		time.Sleep(10 * time.Millisecond)
		var state string
		var err error
		if out, state, err = srv.pollResidentChild(ctx, runID, 0); err != nil || state != "running" {
			t.Fatalf("snapshot of the gated turn: state=%q out=%q err=%v", state, out, err)
		}
	}
}

// TestResidentChild_SendTimeoutThenPoll: a slow turn makes send return
// state "running" + partial output; poll then awaits its completion.
func TestResidentChild_SendTimeoutThenPoll(t *testing.T) {
	srv, gate := newGatedResidentServer(t)
	ctx := residentParentCtx("parent-agent", "")

	gate <- struct{}{} // let the open turn complete + park
	runID, _, state, err := srv.openResidentChild(ctx, "child", "start", "", 0, 0)
	if err != nil || state != "awaiting_input" {
		t.Fatalf("open: state=%q err=%v", state, err)
	}
	defer func() { _ = srv.closeResidentChild(ctx, runID) }()

	// send with a short timeout while the turn is gated → returns "running".
	out, state, err := srv.sendResidentChild(ctx, runID, "do slow work", 100)
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if state != "running" {
		t.Fatalf("expected state=running on a gated turn, got %q (out=%q)", state, out)
	}
	partialWhileRunning(t, srv, ctx, runID, out)

	// a second send is refused while the turn is still in flight.
	if _, _, err := srv.sendResidentChild(ctx, runID, "again", 100); err == nil {
		t.Error("send during a running turn should be refused")
	}

	gate <- struct{}{} // release the turn
	out, state, err = srv.pollResidentChild(ctx, runID, 2000)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if state != "awaiting_input" {
		t.Fatalf("poll after release: state=%q out=%q", state, out)
	}
}

// open with timeout_ms returns the child_run_id while a slow first turn is
// still going, state "running" with the partial output; poll collects the
// turn and the child is parked and usable.
func TestResidentChild_OpenTimeoutReturnsRunningThenPollCollects(t *testing.T) {
	srv, gate := newGatedResidentServer(t)
	ctx := residentParentCtx("parent-agent", "")

	// open runs on its own goroutine so an open that ignores timeout_ms fails
	// here in seconds instead of hanging on the gated turn until the suite's
	// timeout.
	type opened struct {
		runID, out, state string
		err               error
	}
	got := make(chan opened, 1)
	go func() {
		runID, out, state, err := srv.openResidentChild(ctx, "child", "start", "", 0, 100)
		got <- opened{runID, out, state, err}
	}()
	var o opened
	select {
	case o = <-got:
	case <-time.After(5 * time.Second):
		gate <- struct{}{} // let the blocked open return so the server can stop
		t.Fatal("open with timeout_ms blocked on a slow first turn")
	}
	runID, out, state, err := o.runID, o.out, o.state, o.err
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = srv.closeResidentChild(ctx, runID) }()
	if runID == "" || state != "running" {
		t.Fatalf("open with timeout_ms on a gated first turn: runID=%q state=%q out=%q", runID, state, out)
	}
	partialWhileRunning(t, srv, ctx, runID, out)

	gate <- struct{}{}
	if out, state, err = srv.pollResidentChild(ctx, runID, 5000); err != nil || state != "awaiting_input" {
		t.Fatalf("poll: state=%q out=%q err=%v", state, out, err)
	}
	assertResidentChildAlive(t, srv, ctx, gate, runID)
}

// TestResidentChild_CancelStopsTurn: cancel turn-cancels a running turn and the
// child re-parks (stays alive).
func TestResidentChild_CancelStopsTurn(t *testing.T) {
	srv, gate := newGatedResidentServer(t)
	ctx := residentParentCtx("parent-agent", "")

	gate <- struct{}{} // open turn completes + parks
	runID, _, state, err := srv.openResidentChild(ctx, "child", "start", "", 0, 0)
	if err != nil || state != "awaiting_input" {
		t.Fatalf("open: state=%q err=%v", state, err)
	}
	defer func() { _ = srv.closeResidentChild(ctx, runID) }()

	// start a gated (never-released) turn → send times out "running".
	_, state, err = srv.sendResidentChild(ctx, runID, "loop forever", 100)
	if err != nil || state != "running" {
		t.Fatalf("send: state=%q err=%v", state, err)
	}

	// cancel stops the turn and re-parks the child (alive).
	_, state, err = srv.cancelResidentChildTurn(ctx, runID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if state != "awaiting_input" {
		t.Fatalf("cancel should re-park the child, got state=%q", state)
	}
	// the child is still resident (cancel != close).
	if _, ok := srv.residentReg.get(runID); !ok {
		t.Error("cancel must keep the child resident")
	}
}

// --- RFC BK P3: Web-UI visibility + operator control ---

// TestResidentP3_ListAndClose drives GET /v1/_resident + POST close through the
// real HTTP mux (open mode → the caller sees all tenants).
func TestResidentP3_ListAndClose(t *testing.T) {
	srv := newResidentTestServer(t)
	ctx := residentParentCtx("parent-agent", "")
	runID, _, _, err := srv.openResidentChild(ctx, "child", "start", "", 0, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	// GET /v1/_resident lists the child with its state.
	resp, err := http.Get(ts.URL + "/v1/_resident")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	var listBody struct {
		Resident []residentInfo `json:"resident"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&listBody)
	resp.Body.Close()
	if len(listBody.Resident) != 1 {
		t.Fatalf("expected 1 resident child, got %d (%+v)", len(listBody.Resident), listBody.Resident)
	}
	got := listBody.Resident[0]
	if got.ChildRunID != runID || got.Agent != "child" || got.State != "awaiting_input" {
		t.Errorf("resident info = %+v", got)
	}

	// POST close reaps it.
	cresp, err := http.Post(ts.URL+"/v1/_resident/"+runID+"/close", "application/json", nil)
	if err != nil {
		t.Fatalf("POST close: %v", err)
	}
	if cresp.StatusCode != 200 {
		t.Fatalf("close status = %d", cresp.StatusCode)
	}
	cresp.Body.Close()
	waitResidentGone(t, srv, runID)

	// GET again → empty.
	resp2, _ := http.Get(ts.URL + "/v1/_resident")
	var after struct {
		Resident []residentInfo `json:"resident"`
	}
	_ = json.NewDecoder(resp2.Body).Decode(&after)
	resp2.Body.Close()
	if len(after.Resident) != 0 {
		t.Errorf("expected empty list after close, got %+v", after.Resident)
	}
}

// TestResidentP3_FillResidentState checks the Activity-view enrichment: a run
// that's a live resident child gets resident=true + its state; others don't.
func TestResidentP3_FillResidentState(t *testing.T) {
	srv := newResidentTestServer(t)
	ctx := residentParentCtx("parent-agent", "")
	runID, _, _, err := srv.openResidentChild(ctx, "child", "start", "", 0, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = srv.closeResidentChild(ctx, runID) }()

	rows := []agentResponse{{RunID: runID}, {RunID: "not-a-resident-run"}}
	srv.fillResidentState(rows)
	if !rows[0].Resident || rows[0].ResidentState != "awaiting_input" {
		t.Errorf("resident row = %+v", rows[0])
	}
	if rows[1].Resident {
		t.Errorf("non-resident row should not be flagged: %+v", rows[1])
	}
}

// TestResidentP3_OperatorTenantGate: an operator sees/acts on a child only in
// its own tenant; admin (all) sees any.
func TestResidentP3_OperatorTenantGate(t *testing.T) {
	srv := newResidentTestServer(t)
	ctx := residentParentCtx("parent-a", "tenant-a")
	runID, _, _, err := srv.openResidentChild(ctx, "child", "start", "", 0, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = srv.closeResidentChild(ctx, runID) }()

	if _, ok := srv.residentForOperator(context.Background(), runID, "tenant-b", false); ok {
		t.Error("cross-tenant operator must NOT resolve the child")
	}
	if _, ok := srv.residentForOperator(context.Background(), runID, "tenant-a", false); !ok {
		t.Error("owning-tenant operator should resolve the child")
	}
	if _, ok := srv.residentForOperator(context.Background(), runID, "", true); !ok {
		t.Error("admin (all) should resolve the child")
	}
}

// A resident child is a child of its parent like a one-shot one: the parent's
// subagent_start hooks decide whether it opens, and its subagent_stop hooks
// see every output the child hands back, at each turn. A refused output leaves
// the child open.
func TestResidentChild_TheParentsSubagentHooksApply(t *testing.T) {
	srv := newResidentTestServer(t)
	ctx := tools.WithAgentName(residentParentCtx("parent-agent", ""), "lead")

	deny := newRecordingHook(t, `{"decision":"deny","reason":"no residents"}`)
	register(t, srv, &hooks.Hook{Owner: "ops", Name: "gate", Phase: hooks.PhaseSubagentStart, Agents: []string{"lead"}, CallbackURL: deny.srv.URL})
	if _, _, _, err := srv.openResidentChild(ctx, "child", "start", "", 0, 0); err == nil || !strings.Contains(err.Error(), "was not started: no residents") {
		t.Fatalf("open under a start deny: %v", err)
	}
	if n := srv.residentReg.countByParent("parent-agent"); n != 0 {
		t.Fatalf("a refused child was opened (%d)", n)
	}
	srv.resetTestHooks()

	var verdict atomic.Value
	verdict.Store(`{"decision":"deny","reason":"not yet"}`)
	var bodies atomic.Int32
	stop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodies.Add(1)
		_, _ = w.Write([]byte(verdict.Load().(string)))
	}))
	t.Cleanup(stop.Close)
	register(t, srv, &hooks.Hook{Owner: "ops", Name: "check", Phase: hooks.PhaseSubagentStop, Agents: []string{"lead"}, CallbackURL: stop.URL})

	runID, out, _, err := srv.openResidentChild(ctx, "child", "start", "", 0, 0)
	if err == nil || !strings.Contains(err.Error(), "was refused: not yet") || out != "" {
		t.Fatalf("open under a stop deny: out %q err %v", out, err)
	}
	if runID == "" || !strings.Contains(err.Error(), runID) {
		t.Fatalf("the refusal does not name the open child %q: %v", runID, err)
	}
	if _, _, err := srv.sendResidentChild(ctx, runID, "again", 0); err == nil || !strings.Contains(err.Error(), "was refused: not yet") {
		t.Fatalf("send under a stop deny: %v", err)
	}
	verdict.Store(`{"additional_context":"(checked)"}`)
	out, state, err := srv.sendResidentChild(ctx, runID, "again", 0)
	if err != nil || state != "awaiting_input" || !strings.HasSuffix(out, "(checked)") {
		t.Fatalf("send after the hook relents: out %q state %q err %v", out, state, err)
	}
	if n := bodies.Load(); n != 3 {
		t.Errorf("subagent_stop ran %d times, want once per turn handed back (3)", n)
	}
	_ = srv.closeResidentChild(ctx, runID)
	waitResidentGone(t, srv, runID)
}
