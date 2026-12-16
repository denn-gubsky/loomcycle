package lifecycle

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IH P3 (§6.10, D13, D29): agents as members of a shared surface,
// admitted through one gate.

func admit(f *fixture, c AgentCaller, id string) (AgentMember, error) {
	return f.m.AdmitAgent(context.Background(), c, id)
}

func joiner(o Owner) AgentCaller {
	return AgentCaller{TenantID: o.TenantID, UserID: o.UserID, RunID: o.RunID, Join: true}
}

func TestAdmitAgent_JoinAgentHoldsItsUsersRole(t *testing.T) {
	f, o, e, _, _ := sharedFixture(t)
	share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "bob", Role: "participant"}, MemberEntry{Kind: "user", ID: "carol", Role: "viewer"})
	for user, want := range map[string]string{"bob": "participant", "carol": "viewer"} {
		m, err := admit(f, joiner(f.run(t, user)), e.ID)
		if err != nil || m.Role != want || m.ActingFor != user || m.Via != AgentViaJoin || m.Exposure.MemberRole != want {
			t.Errorf("%s's agent: %+v, %v; want %s via join", user, m, err, want)
		}
	}
}

func TestAdmitAgent_RefusedWithoutSurfaceJoin(t *testing.T) {
	f, o, e, _, _ := sharedFixture(t)
	share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "bob", Role: "participant"})
	c := joiner(f.run(t, "bob"))
	c.Join = false
	if _, err := admit(f, c, e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("an agent without surface_join was admitted: %v", err)
	}
}

// A demoted user demotes their agent at its next call, and a removed one
// removes it: the role is read again on every admission.
func TestSurfaceAct_AgentRoleNeverAboveItsUser(t *testing.T) {
	f, o, e, d, _ := sharedFixture(t)
	share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "bob", Role: "participant"})
	c := joiner(f.run(t, "bob"))
	if m, err := admit(f, c, e.ID); err != nil || m.Role != "participant" {
		t.Fatalf("before: %+v, %v", m, err)
	}
	share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "bob", Role: "viewer"})
	if m, err := admit(f, c, e.ID); err != nil || m.Role != "viewer" {
		t.Fatalf("after the demotion: %+v, %v; want viewer", m, err)
	}
	// The ACL ceiling narrows the agent as it narrows its user: a user
	// the rules keep from acting has an agent that only views.
	share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "bob", Role: "participant"})
	d.caller["acme/bob"] = [2]bool{true, false}
	if m, err := admit(f, c, e.ID); err != nil || m.Role != "viewer" {
		t.Fatalf("under a credential that may not act: %+v, %v; want viewer", m, err)
	}
	if _, err := f.m.UnshareSurface(context.Background(), "acme", e.ID, MemberGrantor{Kind: "run", ID: o.RunID}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := admit(f, c, e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("after the removal: %v; want not found", err)
	}
}

// The owner is no member of its own surface: neither the owning run nor
// another run of the owner joins it, unless its agent added that run.
func TestAdmitAgent_OwnerRunsJoinOnlyWhenAdded(t *testing.T) {
	f, o, e, d, _ := sharedFixture(t)
	d.setUser("acme", "alice", MemberFacts{Groups: []string{"proj"}, View: true, Act: true})
	// alice is in proj: a group entry must not make her a member of her own.
	share(t, f, o, e.ID, MemberEntry{Kind: "group", ID: "proj", Role: "participant"})
	if _, err := admit(f, joiner(o), e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("the owning run joined its own surface: %v", err)
	}
	helper := f.childOf(t, o, "alice", "a_helper")
	if _, err := admit(f, joiner(helper), e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("another run of the owner joined with no entry: %v", err)
	}
	out := share(t, f, o, e.ID, MemberEntry{Kind: "run", ID: "a_helper", Role: "participant"})
	if out[0].Refused != "" || out[0].RunID != helper.RunID {
		t.Fatalf("adding the helper: %+v", out)
	}
	m, err := admit(f, joiner(helper), e.ID)
	if err != nil || m.Role != "participant" || m.Via != AgentViaRun || m.ActingFor != "alice" {
		t.Fatalf("the added helper: %+v, %v", m, err)
	}
}

func TestAdmitAgent_OtherTenantRunSameNotFound(t *testing.T) {
	f, o, e, d, _ := sharedFixture(t)
	share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "bob", Role: "participant"})
	d.setUser("other", "bob", MemberFacts{View: true, Act: true})
	bob := f.run(t, "bob")
	for _, c := range []AgentCaller{
		{TenantID: "other", UserID: "bob", RunID: bob.RunID, Join: true},
		{TenantID: "acme", UserID: "zed", RunID: bob.RunID, Join: true},
	} {
		if _, err := admit(f, c, e.ID); !errors.Is(err, ErrExposureNotFound) {
			t.Errorf("%+v admitted: %v", c, err)
		}
	}
	if _, err := admit(f, joiner(bob), "000000000000000000000000"); !errors.Is(err, ErrExposureNotFound) {
		t.Errorf("an unknown id: %v; want the same not found", err)
	}
}

// A run entry is kept by run id: a later run that reuses the handle the
// share named gains nothing, and the owner over HTTP, the owning run itself,
// another tenant's run and an ended run are never added.
func TestSurfaceShare_RunEntryKeptByRunID(t *testing.T) {
	f, o, e, _, _ := sharedFixture(t)
	helper := f.childOf(t, o, "bob", "a_shared_handle")
	out := share(t, f, o, e.ID, MemberEntry{Kind: "run", ID: "a_shared_handle", Role: "participant"})
	if out[0].RunID != helper.RunID {
		t.Fatalf("outcome %+v; want it kept by run id %s", out[0], helper.RunID)
	}
	f.finish(t, helper.RunID, store.RunCompleted)
	later := f.childOf(t, o, "bob", "a_shared_handle")
	if _, err := admit(f, AgentCaller{TenantID: "acme", UserID: "bob", RunID: later.RunID, Join: true}, e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("a later run with the same handle was admitted: %v", err)
	}
	// The ended run is no member to add.
	if out := share(t, f, o, e.ID, MemberEntry{Kind: "run", ID: helper.RunID, Role: "viewer"}); out[0].Refused != MemberNotFound {
		t.Fatalf("an ended run: %+v; want member_not_found", out[0])
	}
	if _, err := f.m.ShareSurface(context.Background(), "acme", e.ID, MemberGrantor{Kind: "person", ID: "alice", Subject: "alice"},
		[]MemberEntry{{Kind: "run", ID: later.RunID, Role: "viewer"}}, false, false); !errors.Is(err, ErrShareArgument) {
		t.Fatalf("the owner over HTTP added a run: %v", err)
	}
	if _, err := f.m.ShareSurface(context.Background(), "acme", e.ID, MemberGrantor{Kind: "run", ID: o.RunID},
		[]MemberEntry{{Kind: "run", ID: o.RunID, Role: "viewer"}}, false, false); !errors.Is(err, ErrShareArgument) {
		t.Fatalf("the owning run added itself: %v", err)
	}
}

// D29: run members end at the park; an agent that joined through its user
// may still read and act (queued) while the surface is parked.
func TestSurfacePark_RunMembersEndJoinAgentsStay(t *testing.T) {
	f, o, e, _, a := sharedFixture(t)
	helper := f.childOf(t, o, "bob", "a_helper")
	share(t, f, o, e.ID, MemberEntry{Kind: "run", ID: "a_helper", Role: "participant"}, MemberEntry{Kind: "user", ID: "carol", Role: "participant"})
	f.m.dropRunMembers(context.Background(), e, "", "park")
	rows, err := f.st.WorkspaceExposureMemberList(context.Background(), "acme", e.ID)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(rows, func(r store.WorkspaceExposureMember) bool { return r.Kind == store.WorkspaceMemberRun }) {
		t.Fatalf("a run member outlived the park: %+v", rows)
	}
	if !slices.ContainsFunc(a.actions(), func(s string) bool { return strings.HasPrefix(s, "surface_member_removed run:") }) {
		t.Errorf("the park's removal was not audited: %v", a.actions())
	}
	if _, err := admit(f, AgentCaller{TenantID: "acme", UserID: "bob", RunID: helper.RunID, Join: true}, e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("the removed run member was admitted: %v", err)
	}
	if m, err := admit(f, joiner(f.run(t, "carol")), e.ID); err != nil || m.Role != "participant" {
		t.Fatalf("carol's agent: %+v, %v", m, err)
	}
}

// A parked surface admits no run member even with its entry still there
// (a park whose removal failed).
func TestAdmitAgent_ParkedSurfaceAdmitsNoRunMember(t *testing.T) {
	f, o, e, _, _ := sharedFixture(t)
	helper := f.childOf(t, o, "bob", "a_helper")
	share(t, f, o, e.ID, MemberEntry{Kind: "run", ID: "a_helper", Role: "participant"})
	e.OwnerState = store.WorkspaceExposureOwnerParked
	role, err := f.m.runMemberRole(context.Background(), e, AgentCaller{TenantID: "acme", UserID: "bob", RunID: helper.RunID, Join: true})
	if err != nil || role != "" {
		t.Fatalf("parked: role %q, %v; want none", role, err)
	}
}

// A surface showing its owner's feeds admits an agent only as it would a
// person (D11).
func TestAdmitAgent_FeedsSurfaceRefusesAgentsAsPeople(t *testing.T) {
	f, o, e, _, _ := sharedFixture(t)
	share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "bob", Role: "participant"})
	cur, err := f.st.WorkspaceExposureGet(context.Background(), "acme", e.ID)
	if err != nil {
		t.Fatal(err)
	}
	feeds := `{}`
	cur.FluidFeeds = &feeds
	if role, _, err := f.m.agentRole(context.Background(), cur, joiner(f.run(t, "bob"))); err != nil || role != "" {
		t.Fatalf("an agent on a surface with feeds not shared with them: %q, %v", role, err)
	}
}

func TestSurfacePersonRole_OwnerAndMembers(t *testing.T) {
	f, o, e, _, _ := sharedFixture(t)
	share(t, f, o, e.ID, MemberEntry{Kind: "group", ID: "proj", Role: "viewer"})
	e, err := f.st.WorkspaceExposureGet(context.Background(), "acme", e.ID)
	if err != nil {
		t.Fatal(err)
	}
	for subject, want := range map[string]string{"alice": "owner", "erin": "viewer", "bob": ""} {
		if got, err := f.m.SurfacePersonRole(context.Background(), e, subject); err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", subject, got, err, want)
		}
	}
}
