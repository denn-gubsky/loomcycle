package http

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// In shadow mode a run starts though its caller's rules could not be read. It
// used to record no caller, as a run nobody started does, so a later resume
// (or a restart, for a queued one) gave it its agent's full grants even after
// the deployment had moved to enforce. These tests start such runs for real,
// with an ACL store that cannot be read, and resume them in each mode.

// setACL puts e under mode, its ACL store readable or not.
func (e *aclResumeEnv) setACL(mode authz.Mode, readable bool) {
	var st aclres.Store = e.st
	if !readable {
		st = failingACLStore{e.st}
	}
	e.srv.SetACLResolver(aclres.New(st, mode, 0))
}

// assertHeldToDev fails unless p is narrowed by dev's list.
func assertHeldToDev(t *testing.T, what string, p aclNarrowed) {
	t.Helper()
	if p.ACLSubject != "acme/dev" || slices.Contains(p.Tools, "Bash") || !slices.Contains(p.Tools, "Probe") ||
		len(p.Volumes) != 1 || !p.Volumes[0].ReadOnly || slices.Contains(p.Memory, "tenant") {
		t.Errorf("%s is not narrowed by dev's list: %+v", what, p)
	}
}

// assertUnnarrowed fails unless p holds everything its agent grants.
func assertUnnarrowed(t *testing.T, what string, p aclNarrowed) {
	t.Helper()
	if !slices.Contains(p.Tools, "Bash") || len(p.Volumes) != 1 || p.Volumes[0].ReadOnly {
		t.Fatalf("%s is narrowed: %+v", what, p)
	}
}

// Started under shadow and resumed under enforce, a run is held to its
// caller's rules, whether or not they could be read when it started: paused
// while they cannot be read, with a reason an operator sees, then narrowed.
func TestResume_AShadowRunIsHeldToItsCallersRulesUnderEnforce(t *testing.T) {
	for name, readableAtStart := range map[string]bool{"rules unreadable at start": false, "rules read at start": true} {
		t.Run(name, func(t *testing.T) {
			e, sink := shadowRunEnv(t, authz.ModeShadow, true, map[string][][]providers.Event{
				"worker": {probeTurn("tu_live"), endTurn(), probeTurn("tu_resumed"), endTurn()},
			})
			e.setACL(authz.ModeShadow, readableAtStart)
			run := e.startAs(t, "worker", "a_shadow_start")
			assertUnnarrowed(t, "fixture: the live shadow run", aclNarrowingOf(e.waitProbes(t, 1)[0]))
			parkForResume(t, e.srv, run.ID)

			e.setACL(authz.ModeEnforce, false)
			n, warnings := e.srv.ResumePausedRuns(context.Background())
			if n != 0 || len(warnings) != 1 || !strings.Contains(warnings[0], "acl_unavailable") {
				t.Fatalf("resumed %d (warnings %v); want none resumed and an acl_unavailable warning", n, warnings)
			}
			if got, err := e.st.GetRun(context.Background(), run.ID); err != nil || got.Status != store.RunRunning || got.PauseState != store.PauseStatePaused {
				t.Fatalf("run is %s/%s (%v); want it still paused", got.Status, got.PauseState, err)
			}
			sink.mu.Lock()
			audited := slices.ContainsFunc(sink.events, func(ev audit.Event) bool {
				return ev.Action == "acl_unavailable" && ev.ActorTenant == "acme" && ev.ActorSubject == "dev"
			})
			sink.mu.Unlock()
			if !audited {
				t.Error("no acl_unavailable audit event names dev")
			}

			e.setACL(authz.ModeEnforce, true)
			resumeOne(t, e.srv)
			assertHeldToDev(t, "the resumed run", aclNarrowingOf(e.waitProbes(t, 2)[1]))
			if offered := e.prov.toolsOf("worker"); len(offered) < 3 || slices.Contains(offered[2], "Bash") {
				t.Errorf("the resumed turn offered the model %v; Bash must be withheld", offered)
			}
		})
	}
}

// Resumed while still under shadow, it runs with its agent's grants as before,
// and what enforce would take from it is recorded against its caller.
func TestResume_AShadowRunStartedThroughAnACLFaultRecordsItsDivergences(t *testing.T) {
	e, sink := shadowRunEnv(t, authz.ModeShadow, true, map[string][][]providers.Event{
		"worker": {probeTurn("tu_live"), endTurn(), probeTurn("tu_resumed"), endTurn()},
	})
	e.setACL(authz.ModeShadow, false)
	run := e.startAs(t, "worker", "a_shadow_again")
	if evs := sink.allDiverged(); len(evs) != 0 {
		t.Fatalf("fixture: a run whose rules were unreadable recorded divergences: %+v", evs)
	}
	parkForResume(t, e.srv, run.ID)
	e.setACL(authz.ModeShadow, true)
	resumeOne(t, e.srv)
	assertUnnarrowed(t, "the run resumed under shadow", aclNarrowingOf(e.waitProbes(t, 2)[1]))
	assertOneDivergence(t, sink, "invoke", "tool:Bash", run.ID)
	assertOneDivergence(t, sink, "write", "volume:scratch", run.ID)
}

// A sub-agent of such a run is bound by the same caller, so it is held to the
// caller's rules when it is resumed on its own.
func TestResume_ASubRunOfAShadowRunStartedThroughAnACLFaultIsHeldToItsCaller(t *testing.T) {
	e, _ := shadowRunEnv(t, authz.ModeShadow, true, map[string][][]providers.Event{
		"worker": {toolCallTurn("tu_child", "Agent", `{"name":"child","prompt":"work"}`), endTurn()},
		"child":  {probeTurn("tu_live"), endTurn(), probeTurn("tu_resumed"), endTurn()},
	})
	e.setACL(authz.ModeShadow, false)
	e.startAs(t, "worker", "a_fault_parent")
	kids, err := e.st.ListRunsByParentAgentID(context.Background(), "a_fault_parent")
	if err != nil || len(kids) != 1 {
		t.Fatalf("children of a_fault_parent: %d, %v", len(kids), err)
	}
	assertUnnarrowed(t, "fixture: the live sub-run", aclNarrowingOf(e.waitProbes(t, 1)[0]))
	parkForResume(t, e.srv, kids[0].ID)
	e.setACL(authz.ModeEnforce, true)
	resumeOne(t, e.srv)
	assertHeldToDev(t, "the resumed sub-run", aclNarrowingOf(e.waitProbes(t, 2)[1]))
}

// A run that queued under shadow while the rules were unreadable starts after
// a restart under enforce held to them too.
func TestRestartQueuedRuns_ARunQueuedThroughAnACLFaultIsHeldToItsCaller(t *testing.T) {
	e, _ := shadowRunEnv(t, authz.ModeShadow, true, map[string][][]providers.Event{"worker": {probeTurn("tu_q"), endTurn()}})
	ctx := context.Background()
	sess, err := e.st.CreateSession(ctx, "acme", "worker", "dev")
	if err != nil {
		t.Fatal(err)
	}
	run, err := e.st.CreateQueuedRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_q_fault", TenantID: "acme", UserID: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	e.setACL(authz.ModeShadow, false)
	live := authz.WithTransport(authz.WithMode(ctx, authz.ModeShadow), "http")
	dev := e.srv.enrichPrincipal(live, auth.Principal{TenantID: "acme", Subject: "dev", TokenDefID: "def_worker", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}})
	if !dev.ACLFault || dev.Effective != nil {
		t.Fatalf("fixture: dev's rules were read: %+v", dev)
	}
	e.srv.recordQueuedInput(auth.WithPrincipal(live, dev), run.ID, "acme", "", runner.RunInput{Agent: "worker", TenantID: "acme", UserID: "dev", Segments: oneUserSeg("queued")})

	e.setACL(authz.ModeEnforce, true)
	if restarted, failed := e.restart(t); restarted != 1 || failed != 0 {
		t.Fatalf("restarted %d, failed %d; want 1/0", restarted, failed)
	}
	assertHeldToDev(t, "the restarted run", aclNarrowingOf(e.waitProbes(t, 1)[0]))
}

// Only a caller whose rules could not be read is recorded without a set: with
// no caller (open mode, a yaml trigger), no access control configured, or a
// caller with no subject, a run still records none and resumes as it started.
func TestACLOriginOf_NamesACallerWithNoSetOnlyWhenItsRulesCouldNotBeRead(t *testing.T) {
	member := auth.Principal{TenantID: "acme", Subject: "dev", TokenDefID: "def_worker", Scopes: []string{auth.ScopeRunsCreate}}
	faulted := member
	faulted.ACLFault = true
	nameless := faulted
	nameless.Subject = ""
	ctx := authz.WithTransport(context.Background(), "http")
	for name, c := range map[string]struct {
		ctx  context.Context
		want *aclOriginRecord
	}{
		"no caller":                    {ctx, nil},
		"no access control configured": {auth.WithPrincipal(ctx, member), nil},
		"no subject":                   {auth.WithPrincipal(ctx, nameless), nil},
		"rules unreadable": {auth.WithPrincipal(ctx, faulted),
			&aclOriginRecord{TenantID: "acme", Subject: "dev", TokenDefID: "def_worker", Class: "member", Transport: "http"}},
	} {
		if got := aclOriginOf(c.ctx, nil); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: recorded %+v, want %+v", name, got, c.want)
		}
	}
}
