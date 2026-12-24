package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
)

// RFC IH P3 (§6.10, D13, D18): agents as members of a shared surface, and
// a snapshot drawn as one person sees it.

// agentDirectory is the tenant's people: alice owns, bob and carol are
// members, dave is a user of the tenant who is no member.
type agentDirectory struct{}

func (agentDirectory) Member(_ context.Context, tenant, subject, _ string) (lifecycle.MemberFacts, error) {
	if tenant != "acme" {
		return lifecycle.MemberFacts{}, nil
	}
	switch subject {
	case "alice", "bob", "carol", "dave":
		return lifecycle.MemberFacts{Exists: true, View: true, Act: true}, nil
	}
	return lifecycle.MemberFacts{}, nil
}
func (agentDirectory) GroupExists(context.Context, string, string) (bool, error) { return false, nil }
func (agentDirectory) FloorGroup(string) bool                                    { return false }
func (agentDirectory) CallerCeiling(context.Context, string, string, string) (bool, bool) {
	return true, true
}

// fakeActor stands in for the core's intake: it records each act it is
// handed and accepts it.
type fakeActor struct {
	mu   sync.Mutex
	acts []lifecycle.AgentMember
	raws []string
}

func (a *fakeActor) SurfaceAgentAct(_ context.Context, m lifecycle.AgentMember, raw []byte) workspacelink.Answer {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.acts, a.raws = append(a.acts, m), append(a.raws, string(raw))
	return workspacelink.Answer{Status: http.StatusAccepted, Body: []byte(`{"id":"m1"}`)}
}

func (a *fakeActor) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.acts)
}

const sharedBoardTree = `{"id":"s","type":"screen","children":[
  {"id":"pick","type":"choice","label":"Take it","value":true,"on":{"press":{"event":"take","wake":true}}},
  {"id":"secret","type":"text","text":"owner eyes only","visible_to":["owner"]},
  {"id":"forbob","type":"text","text":"bob's own card","visible_to":["user:bob"]}
]}`

var (
	wsShare = tools.WorkspacePolicyValue{Read: true, Write: true, Open: true, Link: true, Expose: true, Surface: true, SurfaceShare: true}
	wsJoin  = tools.WorkspacePolicyValue{SurfaceJoin: true}
)

// agentSurfaceFixture is alice's surface on workspace board, shared with bob
// as a participant and carol as a viewer, with sharing on and a stand-in
// intake.
func agentSurfaceFixture(t *testing.T) (*fluidFixture, context.Context, string, *fakeActor) {
	t.Helper()
	f := newFluidFixture(t)
	f.tool.Manager.SetSurfaceSharing(lifecycle.SharingLimits{Enabled: true, MaxMembers: 8, EventsPerMember: 30, WakesPerMember: 6}, agentDirectory{})
	owner := f.runCtx(t, "alice", "", wsShare)
	f.mustOK(t, owner, `{"op":"open","name":"board"}`)
	out := f.surfaceOK(t, owner, `{"op":"open","workspace":"board","tree":`+sharedBoardTree+`}`)
	f.surfaceOK(t, owner, `{"op":"share","workspace":"board","members":[{"kind":"user","id":"bob","role":"participant"},{"kind":"user","id":"carol","role":"viewer"}]}`)
	actor := &fakeActor{}
	f.surface.Actor = actor
	f.surface.awaitPoll, f.surface.awaitRecheck = 20*time.Millisecond, 50*time.Millisecond
	return f, owner, out["exposure_id"].(string), actor
}

// childRunCtx is a sub-run of parent's run, of user, carrying agent id
// a_<user>, with pol: a helper its owning agent spawned.
func (f *fluidFixture) childRunCtx(t *testing.T, parent context.Context, user string, pol tools.WorkspacePolicyValue) context.Context {
	t.Helper()
	pid := tools.RunIdentity(parent)
	r, err := f.st.CreateRun(context.Background(), f.sess, store.RunIdentity{AgentID: "a_" + user, UserID: user, TenantID: "acme",
		ParentAgentID: pid.AgentID, ParentRunID: tools.RunID(parent)})
	if err != nil {
		t.Fatal(err)
	}
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{UserID: user, AgentID: "a_" + user, TenantID: "acme", RootRunID: pid.RootRunID})
	ctx = tools.WithRunID(ctx, r.ID)
	return tools.WithRunPolicy(ctx, tools.RunPolicy{Workspace: pol})
}

// otherTenantRun is a run of tenant other with pol.
func (f *fluidFixture) otherTenantRun(t *testing.T, user string, pol tools.WorkspacePolicyValue) context.Context {
	t.Helper()
	r, err := f.st.CreateRun(context.Background(), f.sess, store.RunIdentity{AgentID: "o_" + user, UserID: user, TenantID: "other"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{UserID: user, AgentID: "o_" + user, TenantID: "other", RootRunID: r.ID})
	ctx = tools.WithRunID(ctx, r.ID)
	return tools.WithRunPolicy(ctx, tools.RunPolicy{Workspace: pol})
}

// Every agent-member op passes the one gate: a caller it does not admit is
// refused alike by state, act and await, with the one not_found answer
// whatever the reason, and the intake is never reached.
func TestSurfaceAgentOps_EveryOpPassesTheOneGate(t *testing.T) {
	f, owner, id, actor := agentSurfaceFixture(t)
	noGrant := wsJoin
	noGrant.SurfaceJoin = false
	ops := map[string]string{
		"state": `{"op":"state","surface":"` + id + `"}`,
		"act":   `{"op":"act","surface":"` + id + `","node":"pick","name":"take","value":true}`,
		"await": `{"op":"await","surface":"` + id + `","timeout_s":0}`,
	}
	cases := []struct {
		name, class string
		ctx         context.Context
	}{
		{"a member's agent without surface_join", "not_granted", f.runCtx(t, "bob", "", noGrant)},
		{"a user of the tenant who is no member", "not_found", f.runCtx(t, "dave", "", wsJoin)},
		{"another tenant's run of a member's name", "not_found", f.otherTenantRun(t, "bob", wsJoin)},
		{"the owning run itself", "not_found", tools.UpdateRunPolicy(owner, func(rp *tools.RunPolicy) { rp.Workspace.SurfaceJoin = true })},
		{"another run of the owner, not added", "not_found", f.runCtx(t, "alice", "", wsJoin)},
	}
	var notFound string
	for _, c := range cases {
		for op, in := range ops {
			res := f.surfaceCall(t, c.ctx, in)
			refusedWith(t, res, c.class)
			if c.class == "not_found" {
				if notFound == "" {
					notFound = res.Text
				} else if res.Text != notFound {
					t.Errorf("%s, op=%s: %s; want the one not_found answer %s", c.name, op, res.Text, notFound)
				}
			}
		}
	}
	if n := actor.count(); n != 0 {
		t.Fatalf("the intake was reached %d times by callers the gate refuses", n)
	}
	// With sharing off every op is refused before the gate.
	f.tool.Manager.SetSurfaceSharing(lifecycle.SharingLimits{}, agentDirectory{})
	for op, in := range ops {
		refusedWith(t, f.surfaceCall(t, f.runCtx(t, "bob", "", wsJoin), in), "sharing_off")
		_ = op
	}
}

// visible_to applies to an agent member as to its user: bob's agent sees
// his card and not the owner's, carol's (a viewer) neither; the tree comes
// fenced, another agent's text.
func TestSurfaceAgentState_SeesWhatItsUserSees(t *testing.T) {
	f, _, id, _ := agentSurfaceFixture(t)
	bob := f.surfaceOK(t, f.runCtx(t, "bob", "", wsJoin), `{"op":"state","surface":"`+id+`","with_data":true}`)
	tree, _ := bob["tree"].(string)
	if !strings.HasPrefix(tree, "<untrusted>") || !strings.Contains(tree, "bob's own card") || strings.Contains(tree, "owner eyes only") {
		t.Fatalf("bob's agent's tree: %s", tree)
	}
	if bob["role"] != "participant" || bob["acting_for"] != "bob" || bob["via"] != "join" {
		t.Fatalf("bob's agent: %v", bob)
	}
	if _, ok := bob["data"]; !ok {
		t.Error("with_data gave no data")
	}
	carol := f.surfaceOK(t, f.runCtx(t, "carol", "", wsJoin), `{"op":"state","surface":"`+id+`"}`)
	ctree, _ := carol["tree"].(string)
	if carol["role"] != "viewer" || strings.Contains(ctree, "bob's own card") || strings.Contains(ctree, "owner eyes only") || !strings.Contains(ctree, "Take it") {
		t.Fatalf("carol's agent: %v", carol)
	}
	for _, k := range []string{"members", "people", "local", "host"} {
		if _, ok := bob[k]; ok {
			t.Errorf("an agent member's state carries %s: presence and members are the owning agent's alone (D12)", k)
		}
	}
}

// op=act hands the intake the agent's admission as read just now, never
// the owner's identity.
func TestSurfaceAgentAct_HandsTheIntakeItsOwnAdmission(t *testing.T) {
	f, _, id, actor := agentSurfaceFixture(t)
	ctx := f.runCtx(t, "bob", "", wsJoin)
	out := f.surfaceOK(t, ctx, `{"op":"act","surface":"`+id+`","node":"pick","name":"take","value":true,"seen_rev":1}`)
	if out["accepted"] != true || out["id"] != "m1" {
		t.Fatalf("act: %v", out)
	}
	if actor.count() != 1 {
		t.Fatalf("the intake got %d acts", actor.count())
	}
	m := actor.acts[0]
	if m.RunID != tools.RunID(ctx) || m.ActingFor != "bob" || m.Role != "participant" || m.Exposure.ID != id || m.Exposure.MemberRole != "participant" {
		t.Fatalf("admission handed on: %+v", m)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(actor.raws[0]), &raw); err != nil || raw["node"] != "pick" || raw["name"] != "take" || raw["seen_rev"] != float64(1) {
		t.Fatalf("the act's body: %s", actor.raws[0])
	}
	refusedWith(t, f.surfaceCall(t, ctx, `{"op":"act","surface":"`+id+`","node":"pick"}`), "invalid_argument")
	refusedWith(t, f.surfaceCall(t, ctx, `{"op":"act","workspace":"board","surface":"`+id+`","node":"pick","name":"take"}`), "invalid_argument")
}

// op=await ends on a change the agent can see, never on one hidden from
// it, and a revoke ends it as not_found.
func TestSurfaceAgentAwait_VisibleChangeOnlyAndRevokeEnds(t *testing.T) {
	f, owner, id, _ := agentSurfaceFixture(t)
	bob := f.runCtx(t, "bob", "", wsJoin)
	go func() {
		time.Sleep(100 * time.Millisecond)
		f.surfaceOK(t, owner, `{"op":"patch","workspace":"board","ops":[{"op":"update","id":"secret","props":{"text":"still only the owner's"}}]}`)
	}()
	out := f.surfaceOK(t, bob, `{"op":"await","surface":"`+id+`","timeout_s":1}`)
	if out["timed_out"] != true {
		t.Fatalf("a change hidden from bob ended his agent's wait: %v", out)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		f.surfaceOK(t, owner, `{"op":"patch","workspace":"board","ops":[{"op":"update","id":"forbob","props":{"text":"bob's new card"}}]}`)
	}()
	out = f.surfaceOK(t, bob, `{"op":"await","surface":"`+id+`","timeout_s":5}`)
	if out["changed"] != true || !strings.Contains(out["tree"].(string), "bob's new card") {
		t.Fatalf("a change bob sees: %v", out)
	}
	// A view the agent no longer sees is answered at once.
	if out := f.surfaceOK(t, bob, `{"op":"await","surface":"`+id+`","after_view":"stale","timeout_s":5}`); out["changed"] != true {
		t.Fatalf("after_view behind: %v", out)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		f.surfaceOK(t, owner, `{"op":"unshare","workspace":"board","members":[{"kind":"user","id":"bob"}]}`)
	}()
	refusedWith(t, f.surfaceCall(t, bob, `{"op":"await","surface":"`+id+`","timeout_s":5}`), "not_found")
}

// The owning agent adds a run as an agent member by its agent_id; the row
// is kept by run id, and the run joins without its user being a member.
func TestSurfaceShare_RunMemberJoinsByItsAgentID(t *testing.T) {
	f, owner, id, actor := agentSurfaceFixture(t)
	helper := f.childRunCtx(t, owner, "dave", wsJoin)
	out := f.surfaceOK(t, owner, `{"op":"share","workspace":"board","members":[{"kind":"run","id":"a_dave","role":"participant"}]}`)
	ms, _ := out["members"].([]any)
	if len(ms) != 1 || ms[0].(map[string]any)["status"] != "added" || ms[0].(map[string]any)["run_id"] != tools.RunID(helper) {
		t.Fatalf("share a run: %v", out)
	}
	st := f.surfaceOK(t, helper, `{"op":"state","surface":"`+id+`"}`)
	if st["via"] != "run" || st["acting_for"] != "dave" || st["role"] != "participant" {
		t.Fatalf("the added run: %v", st)
	}
	f.surfaceOK(t, helper, `{"op":"act","surface":"`+id+`","node":"pick","name":"take","value":true}`)
	if actor.count() != 1 || actor.acts[0].Via != lifecycle.AgentViaRun {
		t.Fatalf("the added run's act: %+v", actor.acts)
	}
}

// surface_join narrows for a sub-agent and is held to its author's grant
// at AgentDef create.
func TestSurfaceJoin_NarrowsAndIsHeldToTheAuthor(t *testing.T) {
	if got := tools.NarrowWorkspace(tools.WorkspacePolicyValue{}, wsJoin); got.SurfaceJoin {
		t.Fatal("a child holds surface_join its parent does not")
	}
	if got := tools.NarrowWorkspace(wsJoin, wsJoin); !got.SurfaceJoin {
		t.Fatal("a child of a joining parent lost surface_join")
	}
	if got := tools.WorkspaceFor(&config.AgentWorkspace{SurfaceJoin: true}); !got.SurfaceJoin || got.Grants() {
		t.Fatalf("surface_join alone: %+v; want it held with no workspace", got)
	}
	if g := wsJoin.Grant(); g == nil || !g.SurfaceJoin {
		t.Fatalf("the spawn record of surface_join alone: %+v", g)
	}
}

// RFC IH D18: a snapshot drawn as one person sees the surface, and only the
// owning run's.
func TestSurfaceSnapshot_AsMemberDrawsTheirView(t *testing.T) {
	f, owner, _, _ := agentSurfaceFixture(t)
	k := &keptSnapshotter{t: t}
	f.surface.Snapshotter = k
	f.surface.Config.Snapshot = config.WorkspaceSurfaceSnapshot{Enabled: true, MaxHeightPx: 4000, MaxPerMinute: 100}
	out := f.surfaceOK(t, owner, `{"op":"snapshot","workspace":"board","as":{"member":"bob"}}`)
	if as, _ := out["as"].(map[string]any); as["member"] != "bob" || as["role"] != "participant" {
		t.Fatalf("as = %v", out["as"])
	}
	if page := k.page(t); !strings.Contains(page, "bob's own card") || strings.Contains(page, "owner eyes only") {
		t.Fatal("as bob: the page is not bob's view")
	}
	f.surfaceOK(t, owner, `{"op":"snapshot","workspace":"board","as":{"role":"viewer"}}`)
	if page := k.page(t); strings.Contains(page, "bob's own card") || strings.Contains(page, "owner eyes only") || !strings.Contains(page, "Take it") {
		t.Fatal("as a viewer: hidden nodes were drawn")
	}
	f.surfaceOK(t, owner, `{"op":"snapshot","workspace":"board","as":{"role":"owner"}}`)
	if page := k.page(t); !strings.Contains(page, "owner eyes only") {
		t.Fatal("as the owner: the owner's node is missing")
	}
	refusedWith(t, f.surfaceCall(t, owner, `{"op":"snapshot","workspace":"board","as":{"member":"dave"}}`), "not_a_member")
	refusedWith(t, f.surfaceCall(t, owner, `{"op":"snapshot","workspace":"board","as":{"role":"viewer"},"actions":[{"tap":"pick"}]}`), "invalid_argument")
	refusedWith(t, f.surfaceCall(t, owner, `{"op":"snapshot","workspace":"board","as":{"role":"viewer","member":"bob"}}`), "invalid_argument")
	// An agent member has no snapshot: it is the owning run's op.
	refusedWith(t, f.surfaceCall(t, f.runCtx(t, "bob", "", wsJoin), `{"op":"snapshot","surface":"x","as":{"role":"viewer"}}`), "invalid_argument")
}

// after_view names what the agent saw: a change hidden from it since keeps
// the view, so the wait goes on; a visible one answers at once.
func TestSurfaceAgentAwait_AfterViewIgnoresHiddenChanges(t *testing.T) {
	f, owner, id, _ := agentSurfaceFixture(t)
	bob := f.runCtx(t, "bob", "", wsJoin)
	view, _ := f.surfaceOK(t, bob, `{"op":"state","surface":"`+id+`"}`)["view"].(string)
	if view == "" {
		t.Fatal("op=state with surface answered no view")
	}
	f.surfaceOK(t, owner, `{"op":"patch","workspace":"board","ops":[{"op":"update","id":"secret","props":{"text":"hidden from bob"}}]}`)
	out := f.surfaceOK(t, bob, `{"op":"await","surface":"`+id+`","after_view":"`+view+`","timeout_s":1}`)
	if out["timed_out"] != true || out["view"] != view {
		t.Fatalf("a change hidden from bob since his read: %v; want the wait to go on", out)
	}
	f.surfaceOK(t, owner, `{"op":"patch","workspace":"board","ops":[{"op":"update","id":"forbob","props":{"text":"bob sees this"}}]}`)
	if out := f.surfaceOK(t, bob, `{"op":"await","surface":"`+id+`","after_view":"`+view+`","timeout_s":5}`); out["changed"] != true {
		t.Fatalf("a change bob sees since his read: %v; want at once", out)
	}
}

// A run holds at most surfaceAwaitPerRun waits at once; past that it is
// refused, and a wait that ends gives its place back.
func TestSurfaceAgentAwait_BoundedPerRun(t *testing.T) {
	f, _, id, _ := agentSurfaceFixture(t)
	bob := f.runCtx(t, "bob", "", wsJoin)
	run := tools.RunID(bob)
	for range surfaceAwaitPerRun {
		if !f.surface.awaits.take(run, surfaceAwaitPerRun) {
			t.Fatal("a wait under the bound was refused")
		}
	}
	refusedWith(t, f.surfaceCall(t, bob, `{"op":"await","surface":"`+id+`","timeout_s":0}`), "too_many_waits")
	f.surface.awaits.give(run)
	if out := f.surfaceOK(t, bob, `{"op":"await","surface":"`+id+`","timeout_s":0}`); out["timed_out"] != true {
		t.Fatalf("a wait after one ended: %v", out)
	}
}

// A surface closed while an agent waits is answered closed, never not_found,
// however the wait's recheck falls against the close of its row. (A run that
// ends or a worker that is lost refuses the gate a moment before that row
// closes; a recheck in that moment is still not_found.)
func TestSurfaceAgentAwait_CloseAnswersClosed(t *testing.T) {
	f, owner, id, _ := agentSurfaceFixture(t)
	bob := f.runCtx(t, "bob", "", wsJoin)
	f.surface.awaitRecheck = time.Nanosecond
	run := tools.RunID(bob)
	go func() {
		// Close only once the wait holds its place, so it was let in.
		for waiting := false; !waiting; time.Sleep(time.Millisecond) {
			f.surface.awaits.mu.Lock()
			waiting = f.surface.awaits.runs[run] > 0
			f.surface.awaits.mu.Unlock()
		}
		f.surfaceOK(t, owner, `{"op":"close","workspace":"board"}`)
	}()
	if out := f.surfaceOK(t, bob, `{"op":"await","surface":"`+id+`","timeout_s":5}`); out["closed"] != true {
		t.Fatalf("a close mid-wait: %v; want closed", out)
	}
}

// getHookStore calls before ahead of every read of a surface's row, with
// how many reads came before it.
type getHookStore struct {
	store.Store
	mu     sync.Mutex
	reads  int
	before func(n int)
}

func (s *getHookStore) WorkspaceExposureGet(ctx context.Context, tenantID, id string) (store.WorkspaceExposure, error) {
	s.mu.Lock()
	n := s.reads
	s.reads++
	s.mu.Unlock()
	s.before(n)
	return s.Store.WorkspaceExposureGet(ctx, tenantID, id)
}

// The wait reads the surface and then has itself admitted again. A close
// between the two, at any read of the second, is answered closed; a revoke
// there is still not_found.
func TestSurfaceAgentAwait_CloseBetweenItsReadAndItsRecheck(t *testing.T) {
	for _, tc := range []struct {
		name   string
		at     int // the read it happens before: 0 and 1 let the wait in, 2 is its own
		revoke bool
	}{
		{"closed before the gate's first read", 3, false},
		{"closed before the gate's second read", 4, false},
		{"revoked before the gate's first read", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, owner, id, _ := agentSurfaceFixture(t)
			bob := f.runCtx(t, "bob", "", wsJoin)
			real := f.tool.Manager
			hooked := &getHookStore{Store: f.st}
			hooked.before = func(n int) {
				if n != tc.at {
					return
				}
				if !tc.revoke {
					if ok, err := f.st.WorkspaceExposureClose(context.Background(), "acme", id, lifecycle.SurfaceUnexposed, time.Now()); !ok || err != nil {
						t.Errorf("close: %v %v", ok, err)
					}
					return
				}
				own := &Surface{Workspace: &Workspace{Manager: real}, Store: f.st, Config: f.surface.Config}
				res, err := own.Execute(owner, json.RawMessage(`{"op":"unshare","workspace":"board","members":[{"kind":"user","id":"bob"}]}`))
				if err != nil || res.IsError {
					t.Errorf("unshare: %v %s", err, res.Text)
				}
			}
			m := lifecycle.New(f.h.D, hooked, lifecycle.Limits{MaxPerRun: 4}, nil)
			m.SetExpose(lifecycle.ExposeLimits{Enabled: true, MaxPerWorkspace: 4, IdleTimeout: 10 * time.Minute})
			m.SetSurfaceSharing(lifecycle.SharingLimits{Enabled: true, MaxMembers: 8, EventsPerMember: 30, WakesPerMember: 6}, agentDirectory{})
			f.tool.Manager = m
			f.surface.awaitRecheck = time.Nanosecond
			res := f.surfaceCall(t, bob, `{"op":"await","surface":"`+id+`","timeout_s":5}`)
			if tc.revoke {
				refusedWith(t, res, "not_found")
				return
			}
			if res.IsError || !strings.Contains(res.Text, `"closed":true`) {
				t.Fatalf("a close mid-recheck: %s; want closed", res.Text)
			}
		})
	}
}

// An agent member never reads the members or who is present, and an act
// is held to a command's size.
func TestSurfaceAgentOps_RefuseWithMembersAndAnOversizedAct(t *testing.T) {
	f, _, id, actor := agentSurfaceFixture(t)
	bob := f.runCtx(t, "bob", "", wsJoin)
	refusedWith(t, f.surfaceCall(t, bob, `{"op":"state","surface":"`+id+`","with_members":true}`), "invalid_argument")
	big := `"` + strings.Repeat("x", fluid.MaxCommandBytes) + `"`
	refusedWith(t, f.surfaceCall(t, bob, `{"op":"act","surface":"`+id+`","node":"pick","name":"take","value":`+big+`}`), "invalid_argument")
	if actor.count() != 0 {
		t.Fatalf("an oversized act reached the intake %d times", actor.count())
	}
}

// A run entry added by an agent that does not hold surface_join says that
// its own sub-agents cannot act yet.
func TestSurfaceShare_RunEntryNotesTheOwnersMissingJoin(t *testing.T) {
	f, owner, _, _ := agentSurfaceFixture(t)
	f.childRunCtx(t, owner, "dave", wsJoin)
	out := f.surfaceOK(t, owner, `{"op":"share","workspace":"board","members":[{"kind":"run","id":"a_dave","role":"viewer"}]}`)
	ms, _ := out["members"].([]any)
	if len(ms) != 1 || !strings.Contains(fmt.Sprint(ms[0].(map[string]any)["note"]), "surface_join") {
		t.Fatalf("share a run by an agent without surface_join: %v", out)
	}
}

// As a person's stream does, a revision that changed no node at all (the
// owning agent sending the same tree again) is everyone's: it ends the
// wait, while one that changed only what is hidden does not.
func TestSurfaceAgentAwait_SameTreeAgainIsEveryones(t *testing.T) {
	f, owner, id, _ := agentSurfaceFixture(t)
	bob := f.runCtx(t, "bob", "", wsJoin)
	go func() {
		time.Sleep(100 * time.Millisecond)
		f.surfaceOK(t, owner, `{"op":"render","workspace":"board","tree":`+sharedBoardTree+`}`)
	}()
	if out := f.surfaceOK(t, bob, `{"op":"await","surface":"`+id+`","timeout_s":5}`); out["changed"] != true {
		t.Fatalf("the same tree sent again: %v; want the wait to end", out)
	}
}

// RFC IO Q8: sharing a surface whose programs hold an app grant without
// workspace.app.shared tells the agent that its programs are refused while it is
// shared; with workspace.app.shared, or with no app grant, nothing is said.
func TestSurfaceShare_NotesTheProgramsRefusedWithoutAppShared(t *testing.T) {
	f, owner, _, _ := agentSurfaceFixture(t)
	share := `{"op":"share","workspace":"board","members":[{"kind":"user","id":"dan","role":"viewer"}]}`
	if out := f.surfaceOK(t, owner, share); out["app_note"] != nil {
		t.Fatalf("a share by an agent with no app grant: %v", out)
	}
	withApp := func(shared bool) context.Context {
		return tools.UpdateRunPolicy(owner, func(p *tools.RunPolicy) {
			p.Workspace.App = &config.AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, Shared: shared}
		})
	}
	if out := f.surfaceOK(t, withApp(false), share); !strings.Contains(fmt.Sprint(out["app_note"]), "app_surface_shared") {
		t.Fatalf("a share by an agent whose app grant lacks workspace.app.shared: %v", out)
	}
	if out := f.surfaceOK(t, withApp(true), share); out["app_note"] != nil {
		t.Fatalf("a share by an agent whose app grant sets workspace.app.shared: %v", out)
	}
}
