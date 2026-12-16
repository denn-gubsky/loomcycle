package lifecycle

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// fakeDirectory is a tenant's people for the sharing tests: users with
// their groups and ACL answers, keyed by tenant and subject.
type fakeDirectory struct {
	mu     sync.Mutex
	users  map[string]MemberFacts
	groups map[string]bool
	floor  map[string]bool
	// caller is the request credential's view and act, by tenant and
	// subject: absent, it narrows nothing.
	caller map[string][2]bool
}

func newFakeDirectory() *fakeDirectory {
	return &fakeDirectory{users: map[string]MemberFacts{}, groups: map[string]bool{}, floor: map[string]bool{}, caller: map[string][2]bool{}}
}

func (d *fakeDirectory) setUser(tenant, subject string, f MemberFacts) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f.Exists = true
	d.users[tenant+"/"+subject] = f
}

func (d *fakeDirectory) Member(_ context.Context, tenant, subject, _ string) (MemberFacts, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.users[tenant+"/"+subject], nil
}

func (d *fakeDirectory) GroupExists(_ context.Context, tenant, group string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.groups[tenant+"/"+group], nil
}

func (d *fakeDirectory) FloorGroup(group string) bool { return d.floor[group] }

func (d *fakeDirectory) CallerCeiling(_ context.Context, tenant, subject, _ string) (bool, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, ok := d.caller[tenant+"/"+subject]
	if !ok {
		return true, true
	}
	return c[0], c[1]
}

type memAudit struct {
	mu sync.Mutex
	ev []audit.Event
}

func (a *memAudit) Record(e audit.Event) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ev = append(a.ev, e)
	return nil
}

func (a *memAudit) actions() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []string{}
	for _, e := range a.ev {
		out = append(out, e.Action+" "+e.TargetSubject)
	}
	return out
}

// sharedFixture is a surface opened by alice's run on workspace web, with
// sharing on and bob (participant-capable), carol and erin (in group proj)
// as the tenant's users.
func sharedFixture(t *testing.T) (*fixture, Owner, store.WorkspaceExposure, *fakeDirectory, *memAudit) {
	t.Helper()
	f, o := exposeStateFixture(t, ExposeLimits{IdleTimeout: 15 * time.Minute, MaxLease: time.Hour})
	e := mustExpose(t, f, o, 8790, 0)
	tree := `{"rev":1,"root":{"id":"root","type":"column"}}`
	if ok, err := f.st.WorkspaceExposureSetTree(context.Background(), "acme", e.ID, nil, &tree); err != nil || !ok {
		t.Fatalf("set tree = %v, %v", ok, err)
	}
	d := newFakeDirectory()
	for _, u := range []string{"bob", "carol", "dave"} {
		d.setUser("acme", u, MemberFacts{View: true, Act: true})
	}
	d.setUser("acme", "erin", MemberFacts{Groups: []string{"proj"}, View: true, Act: true})
	d.groups["acme/proj"] = true
	a := &memAudit{}
	f.m.SetAudit(a)
	f.m.SetSurfaceSharing(SharingLimits{Enabled: true, MaxMembers: 8, MaxMemberTTL: 7 * 24 * time.Hour}, d)
	return f, o, e, d, a
}

func share(t *testing.T, f *fixture, o Owner, id string, entries ...MemberEntry) []MemberOutcome {
	t.Helper()
	out, err := f.m.ShareSurface(context.Background(), "acme", id, MemberGrantor{Kind: "run", ID: o.RunID, Subject: o.UserID}, entries, false, false)
	if err != nil {
		t.Fatalf("share: %v", err)
	}
	return out
}

func roleOf(t *testing.T, f *fixture, tenant, subject, id string) (string, error) {
	t.Helper()
	e, _, err := f.m.OpenExposureAs(context.Background(), tenant, subject, id)
	return e.MemberRole, err
}

// The request's own credential narrows a member's role at every admission
// (L6 of the review of #3561): a rule bound to the token may deny what the
// user's rules allow. It is never cached: the next request, with another
// credential, gets the user's role again.
func TestExposure_CallerCredentialNarrowsTheMembersRole(t *testing.T) {
	f, o, e, d, _ := sharedFixture(t)
	share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "bob", Role: "participant"})
	if role, err := roleOf(t, f, "acme", "bob", e.ID); err != nil || role != store.WorkspaceRoleParticipant {
		t.Fatalf("bob = %q, %v; want participant", role, err)
	}
	set := func(c [2]bool, ok bool) {
		d.mu.Lock()
		defer d.mu.Unlock()
		if ok {
			d.caller["acme/bob"] = c
		} else {
			delete(d.caller, "acme/bob")
		}
	}
	set([2]bool{true, false}, true)
	if role, err := roleOf(t, f, "acme", "bob", e.ID); err != nil || role != store.WorkspaceRoleViewer {
		t.Fatalf("bob with a credential denied act = %q, %v; want viewer", role, err)
	}
	set([2]bool{false, false}, true)
	if _, err := roleOf(t, f, "acme", "bob", e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("bob with a credential denied view = %v; want not found", err)
	}
	if _, err := f.m.ExposureState(context.Background(), "acme", "bob", e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("bob's state with a credential denied view = %v; want not found", err)
	}
	set([2]bool{}, false)
	if role, err := roleOf(t, f, "acme", "bob", e.ID); err != nil || role != store.WorkspaceRoleParticipant {
		t.Fatalf("bob with another credential = %q, %v; want participant again", role, err)
	}
}

func TestExposure_MemberOpensSharedSurface(t *testing.T) {
	f, o, e, _, a := sharedFixture(t)
	share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "bob", Role: "participant"}, MemberEntry{Kind: "user", ID: "carol", Role: "viewer"})
	if role, err := roleOf(t, f, "acme", "bob", e.ID); err != nil || role != store.WorkspaceRoleParticipant {
		t.Fatalf("bob = %q, %v; want participant", role, err)
	}
	if role, err := roleOf(t, f, "acme", "carol", e.ID); err != nil || role != store.WorkspaceRoleViewer {
		t.Fatalf("carol = %q, %v; want viewer", role, err)
	}
	// A path that never learned of roles stays the owner's alone.
	if _, _, err := f.m.OpenExposure(context.Background(), "acme", "bob", e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("OpenExposure admits a member: %v", err)
	}
	// The owner's path is today's: no role.
	if role, err := roleOf(t, f, "acme", "alice", e.ID); err != nil || role != "" {
		t.Fatalf("alice = %q, %v; want the owner's empty role", role, err)
	}
	if st, err := f.m.ExposureState(context.Background(), "acme", "carol", e.ID); err != nil || !st.Live() || st.MemberRole != store.WorkspaceRoleViewer {
		t.Fatalf("carol's state = %+v, %v", st, err)
	}
	if got := a.actions(); !slices.Equal(got, []string{"surface_member_added user:bob", "surface_member_added user:carol"}) {
		t.Fatalf("audit = %v", got)
	}
}

func TestExposure_NonMemberGetsSameNotFound(t *testing.T) {
	f, o, e, _, _ := sharedFixture(t)
	share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "bob", Role: "viewer"})
	for _, c := range []struct{ tenant, subject string }{{"acme", "dave"}, {"other", "bob"}, {"other", "alice"}} {
		if _, err := roleOf(t, f, c.tenant, c.subject, e.ID); !errors.Is(err, ErrExposureNotFound) {
			t.Errorf("%s/%s opens the page: %v", c.tenant, c.subject, err)
		}
		if _, err := f.m.ExposureState(context.Background(), c.tenant, c.subject, e.ID); !errors.Is(err, ErrExposureNotFound) {
			t.Errorf("%s/%s reads its state: %v", c.tenant, c.subject, err)
		}
	}
	// Sharing turned off lets no member in, whatever the entries say.
	f.m.SetSurfaceSharing(SharingLimits{}, newFakeDirectory())
	if _, err := roleOf(t, f, "acme", "bob", e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Errorf("bob opens the page with sharing off: %v", err)
	}
}

func TestExposure_OtherTenantMemberIdRefusedAtShare(t *testing.T) {
	f, o, e, d, _ := sharedFixture(t)
	// zed is a user of another tenant only: the same answer as no user.
	d.setUser("other", "zed", MemberFacts{View: true, Act: true})
	d.groups["other/ops"] = true
	out := share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "zed", Role: "viewer"}, MemberEntry{Kind: "user", ID: "nobody", Role: "viewer"},
		MemberEntry{Kind: "group", ID: "ops", Role: "viewer"}, MemberEntry{Kind: "user", ID: "bob", Role: "viewer"})
	for i, want := range []string{MemberNotFound, MemberNotFound, MemberNotFound, ""} {
		if out[i].Refused != want {
			t.Errorf("entry %d refused %q; want %q", i, out[i].Refused, want)
		}
	}
	if _, err := roleOf(t, f, "other", "zed", e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("zed opens the page: %v", err)
	}
	ms, _ := f.m.SurfaceMembers(context.Background(), "acme", e.ID)
	if len(ms) != 1 || ms[0].MemberID != "bob" {
		t.Fatalf("members = %+v; want bob only", ms)
	}
}

func TestExposure_GroupMemberAdmittedAndRemovedWithGroup(t *testing.T) {
	f, o, e, d, _ := sharedFixture(t)
	share(t, f, o, e.ID, MemberEntry{Kind: "group", ID: "proj", Role: "participant"})
	if role, err := roleOf(t, f, "acme", "erin", e.ID); err != nil || role != store.WorkspaceRoleParticipant {
		t.Fatalf("erin = %q, %v; want participant through proj", role, err)
	}
	// erin leaves proj: within the recheck window the cached groups may
	// still admit her; past it she is out.
	d.setUser("acme", "erin", MemberFacts{View: true, Act: true})
	base := time.Now()
	f.m.now = func() time.Time { return base.Add(memberRecheck + time.Second) }
	if _, err := roleOf(t, f, "acme", "erin", e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("erin still opens the page %v after leaving the group: %v", memberRecheck, err)
	}
}

func TestExposure_RevokeEndsMemberAccessAtOnce(t *testing.T) {
	f, o, e, _, a := sharedFixture(t)
	share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "bob", Role: "participant"})
	if _, err := roleOf(t, f, "acme", "bob", e.ID); err != nil {
		t.Fatal(err)
	}
	gone, err := f.m.UnshareSurface(context.Background(), "acme", e.ID, MemberGrantor{Kind: "person", ID: "alice", Subject: "alice"},
		[]store.WorkspaceExposureMemberKey{{Kind: "user", MemberID: "bob"}})
	if err != nil || len(gone) != 1 {
		t.Fatalf("unshare = %v, %v", gone, err)
	}
	// A direct entry is read on every admission: no cache to wait out.
	if _, err := roleOf(t, f, "acme", "bob", e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("bob opens the page after the revoke: %v", err)
	}
	if got := a.actions(); got[len(got)-1] != "surface_member_removed user:bob" {
		t.Fatalf("audit = %v", got)
	}
}

func TestSurfaceShare_ACLDenyRemovesMember(t *testing.T) {
	f, o, e, d, _ := sharedFixture(t)
	d.setUser("acme", "carol", MemberFacts{View: true})
	d.setUser("acme", "dave", MemberFacts{})
	out := share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "carol", Role: "participant"}, MemberEntry{Kind: "user", ID: "dave", Role: "viewer"},
		MemberEntry{Kind: "user", ID: "bob", Role: "participant"})
	for i, want := range []string{MemberACLDenied, MemberACLDenied, ""} {
		if out[i].Refused != want {
			t.Errorf("entry %d refused %q; want %q", i, out[i].Refused, want)
		}
	}
	// A deny added after the share: act taken away makes bob a viewer,
	// view taken away removes him, each within the recheck window.
	d.setUser("acme", "bob", MemberFacts{View: true})
	base := time.Now()
	f.m.now = func() time.Time { return base.Add(memberRecheck + time.Second) }
	if role, err := roleOf(t, f, "acme", "bob", e.ID); err != nil || role != store.WorkspaceRoleViewer {
		t.Fatalf("bob without act = %q, %v; want viewer", role, err)
	}
	d.setUser("acme", "bob", MemberFacts{})
	f.m.now = func() time.Time { return base.Add(2*memberRecheck + 2*time.Second) }
	if _, err := roleOf(t, f, "acme", "bob", e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("bob without view opens the page: %v", err)
	}
}

func TestSurfaceShare_ArgumentsRefusedWhole(t *testing.T) {
	f, o, e, _, _ := sharedFixture(t)
	past, far := time.Now().Add(-time.Minute), time.Now().Add(8*24*time.Hour)
	for name, entries := range map[string][]MemberEntry{
		"person marker":    {{Kind: "user", ID: "_person:bob", Role: "viewer"}},
		"component marker": {{Kind: "user", ID: "_component:bob", Role: "viewer"}},
		"wildcard":         {{Kind: "group", ID: "*", Role: "viewer"}},
		"the owner":        {{Kind: "user", ID: "alice", Role: "participant"}},
		"no role above":    {{Kind: "user", ID: "bob", Role: "owner"}},
		"tenant-wide":      {{Kind: "tenant", ID: "acme", Role: "viewer"}},
		"twice":            {{Kind: "user", ID: "bob", Role: "viewer"}, {Kind: "user", ID: "bob", Role: "participant"}},
		"expired":          {{Kind: "user", ID: "bob", Role: "viewer", ExpiresAt: &past}},
		"past the ttl":     {{Kind: "user", ID: "bob", Role: "viewer", ExpiresAt: &far}},
	} {
		if _, err := f.m.ShareSurface(context.Background(), "acme", e.ID, MemberGrantor{Kind: "run", ID: o.RunID}, entries, false, false); !errors.Is(err, ErrShareArgument) {
			t.Errorf("%s: share = %v; want ErrShareArgument", name, err)
		}
	}
	if ms, _ := f.m.SurfaceMembers(context.Background(), "acme", e.ID); len(ms) != 0 {
		t.Fatalf("a refused share wrote %+v", ms)
	}
}

func TestSharedSurface_FeedsRefusedWithoutWithFeeds(t *testing.T) {
	f, o, e, d, _ := sharedFixture(t)
	feeds := `{"temp":{"channel":"c"}}`
	if ok, err := f.st.WorkspaceExposureSetFeeds(context.Background(), "acme", e.ID, nil, &feeds); err != nil || !ok {
		t.Fatal(ok, err)
	}
	bob := []MemberEntry{{Kind: "user", ID: "bob", Role: "viewer"}}
	by := MemberGrantor{Kind: "run", ID: o.RunID}
	if _, err := f.m.ShareSurface(context.Background(), "acme", e.ID, by, bob, false, false); !errors.Is(err, ErrFeedsShared) {
		t.Fatalf("share without with_feeds = %v; want ErrFeedsShared", err)
	}
	// with_feeds alone is not enough: the operator must allow it too.
	if _, err := f.m.ShareSurface(context.Background(), "acme", e.ID, by, bob, false, true); !errors.Is(err, ErrFeedsShared) {
		t.Fatalf("share with_feeds, operator off = %v; want ErrFeedsShared", err)
	}
	f.m.SetSurfaceSharing(SharingLimits{Enabled: true, MaxMembers: 8, AllowWithFeeds: true}, d)
	if _, err := f.m.ShareSurface(context.Background(), "acme", e.ID, by, bob, false, true); err != nil {
		t.Fatalf("share with_feeds, operator on = %v", err)
	}
}

// A replace that leaves no members shares nothing, so a surface with feeds
// is not refused feeds_shared for it (L5 of the review of #3561): the
// owner can always take every member away, even once the operator turned
// allow_with_feeds off.
func TestSharedSurface_ReplaceWithNoMembersClearsASurfaceWithFeeds(t *testing.T) {
	f, o, e, d, _ := sharedFixture(t)
	feeds := `{"temp":{"channel":"c"}}`
	if ok, err := f.st.WorkspaceExposureSetFeeds(context.Background(), "acme", e.ID, nil, &feeds); err != nil || !ok {
		t.Fatal(ok, err)
	}
	by := MemberGrantor{Kind: "run", ID: o.RunID}
	f.m.SetSurfaceSharing(SharingLimits{Enabled: true, MaxMembers: 8, AllowWithFeeds: true}, d)
	if _, err := f.m.ShareSurface(context.Background(), "acme", e.ID, by, []MemberEntry{{Kind: "user", ID: "bob", Role: "viewer"}}, false, true); err != nil {
		t.Fatalf("share with_feeds: %v", err)
	}
	f.m.SetSurfaceSharing(SharingLimits{Enabled: true, MaxMembers: 8}, d)
	if _, err := f.m.ShareSurface(context.Background(), "acme", e.ID, by, nil, true, false); err != nil {
		t.Fatalf("replace with no members = %v; want it to clear them", err)
	}
	ms, err := f.st.WorkspaceExposureMemberList(context.Background(), "acme", e.ID)
	if err != nil || len(ms) != 0 {
		t.Fatalf("members after the clear = %+v, %v; want none", ms, err)
	}
}

// The other order (D11 both ways): feeds declared on a surface already
// shared without the opt-in are refused, and a member of a surface whose
// operator has since turned allow_with_feeds off is admitted no longer.
func TestSharedSurface_FeedsAfterShareRefused(t *testing.T) {
	f, o, e, d, _ := sharedFixture(t)
	share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "bob", Role: "viewer"})
	feeds := `{"temp":{"channel":"c"}}`
	var fs *store.ErrFeedsShared
	if ok, err := f.st.WorkspaceExposureSetFeeds(context.Background(), "acme", e.ID, nil, &feeds); ok || !errors.As(err, &fs) {
		t.Fatalf("feeds after the share = %v, %v; want ErrFeedsShared", ok, err)
	}
	if _, err := roleOf(t, f, "acme", "bob", e.ID); err != nil {
		t.Fatalf("bob after the refused feeds: %v", err)
	}
	// An opted-in share, then the operator turns it off: bob is out.
	f.m.SetSurfaceSharing(SharingLimits{Enabled: true, MaxMembers: 8, AllowWithFeeds: true}, d)
	if _, err := f.m.ShareSurface(context.Background(), "acme", e.ID, MemberGrantor{Kind: "run", ID: o.RunID},
		[]MemberEntry{{Kind: "user", ID: "bob", Role: "viewer"}}, false, true); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.st.WorkspaceExposureSetFeeds(context.Background(), "acme", e.ID, nil, &feeds); err != nil || !ok {
		t.Fatalf("feeds on an opted-in share = %v, %v", ok, err)
	}
	if _, err := roleOf(t, f, "acme", "bob", e.ID); err != nil {
		t.Fatalf("bob on an opted-in surface with feeds: %v", err)
	}
	f.m.SetSurfaceSharing(SharingLimits{Enabled: true, MaxMembers: 8}, d)
	if _, err := roleOf(t, f, "acme", "bob", e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("bob opens a surface with feeds after allow_with_feeds went off: %v", err)
	}
}

func TestSurfaceShare_MemberLimitRefusesWhole(t *testing.T) {
	f, o, e, d, _ := sharedFixture(t)
	f.m.SetSurfaceSharing(SharingLimits{Enabled: true, MaxMembers: 2}, d)
	share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "bob", Role: "viewer"}, MemberEntry{Kind: "user", ID: "carol", Role: "viewer"})
	if _, err := f.m.ShareSurface(context.Background(), "acme", e.ID, MemberGrantor{Kind: "run", ID: o.RunID},
		[]MemberEntry{{Kind: "user", ID: "dave", Role: "viewer"}}, false, false); !errors.Is(err, ErrMemberLimit) {
		t.Fatalf("a third member = %v; want ErrMemberLimit", err)
	}
}

func TestSurfaceShare_ExpiredEntryAdmitsNoOneAndIsSwept(t *testing.T) {
	f, o, e, _, a := sharedFixture(t)
	until := time.Now().Add(time.Hour)
	share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "bob", Role: "viewer", ExpiresAt: &until})
	if _, err := roleOf(t, f, "acme", "bob", e.ID); err != nil {
		t.Fatal(err)
	}
	f.m.now = func() time.Time { return until.Add(time.Second) }
	// The lease keeps the page itself open for the test's late clock.
	if _, err := f.st.WorkspaceExposureExtendLease(context.Background(), "acme", e.ID, until.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := roleOf(t, f, "acme", "bob", e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("an expired entry admits bob: %v", err)
	}
	if _, err := f.m.SweepExposures(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := a.actions(); got[len(got)-1] != "surface_member_removed user:bob" {
		t.Fatalf("audit = %v; want the expiry recorded", got)
	}
}

func TestSurfaceLease_ViewerKeepsPageButHoldsNoRun(t *testing.T) {
	f, o, e, _, _ := sharedFixture(t)
	share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "bob", Role: "participant"}, MemberEntry{Kind: "user", ID: "carol", Role: "viewer"})
	ctx := context.Background()
	if _, err := f.m.LeaseExposure(ctx, "acme", "carol", e.ID, 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	if end, err := f.m.RunLeaseEnd(ctx, o.RunID); err != nil || !end.IsZero() {
		t.Fatalf("a viewer's lease holds the run until %v, %v; want not at all", end, err)
	}
	st, _ := f.m.ExposureState(ctx, "acme", "alice", e.ID)
	if d := f.m.ExposureDeadline(st); d.Before(time.Now().Add(29 * time.Minute)) {
		t.Fatalf("a viewer's lease does not keep the page: deadline %v", d)
	}
	if _, err := f.m.LeaseExposure(ctx, "acme", "bob", e.ID, 20*time.Minute); err != nil {
		t.Fatal(err)
	}
	if end, err := f.m.RunLeaseEnd(ctx, o.RunID); err != nil || end.IsZero() {
		t.Fatalf("a participant's lease does not hold the run: %v, %v", end, err)
	}
	// A member's release ends nobody's lease, the owner's included.
	if err := f.m.ReleaseExposureLease(ctx, "acme", "bob", e.ID); err != nil {
		t.Fatal(err)
	}
	if end, _ := f.m.RunLeaseEnd(ctx, o.RunID); end.IsZero() {
		t.Fatal("a member's release ended the lease that holds the run")
	}
}

func TestSurfaceLeave_RemovesOnlyTheOwnDirectEntry(t *testing.T) {
	f, o, e, _, a := sharedFixture(t)
	share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "bob", Role: "viewer"}, MemberEntry{Kind: "group", ID: "proj", Role: "viewer"})
	if err := f.m.LeaveSurface(context.Background(), "acme", "erin", e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("erin, a member through a group, leaves: %v", err)
	}
	if err := f.m.LeaveSurface(context.Background(), "acme", "bob", e.ID); err != nil {
		t.Fatal(err)
	}
	ms, _ := f.m.SurfaceMembers(context.Background(), "acme", e.ID)
	if len(ms) != 1 || ms[0].Kind != "group" {
		t.Fatalf("members after bob left = %+v", ms)
	}
	if got := a.actions(); got[len(got)-1] != "surface_member_left user:bob" {
		t.Fatalf("audit = %v", got)
	}
}

func TestSharedExposures_ListsTheCallersSurfacesWithRole(t *testing.T) {
	f, o, e, _, _ := sharedFixture(t)
	share(t, f, o, e.ID, MemberEntry{Kind: "group", ID: "proj", Role: "viewer"})
	got, err := f.m.SharedExposures(context.Background(), "acme", "erin")
	if err != nil || len(got) != 1 || got[0].Exposure.ID != e.ID || got[0].Exposure.MemberRole != store.WorkspaceRoleViewer ||
		got[0].Exposure.UserID != "alice" || got[0].Agent != "a" {
		t.Fatalf("erin's shared surfaces = %+v, %v", got, err)
	}
	for _, c := range []struct{ tenant, subject string }{{"acme", "dave"}, {"other", "erin"}, {"acme", "alice"}} {
		if got, err := f.m.SharedExposures(context.Background(), c.tenant, c.subject); err != nil || len(got) != 0 {
			t.Errorf("%s/%s lists %+v, %v; want none", c.tenant, c.subject, got, err)
		}
	}
}

func TestSurfaceShare_FloorGroupIsAudited(t *testing.T) {
	f, o, e, d, a := sharedFixture(t)
	d.groups["acme/everyone"] = true
	d.floor["everyone"] = true
	share(t, f, o, e.ID, MemberEntry{Kind: "group", ID: "everyone", Role: "viewer"})
	if got := a.actions(); !slices.Contains(got, "surface_shared_with_floor_group group:everyone") {
		t.Fatalf("audit = %v", got)
	}
}

// A member's user deleted or erased (CloseUserSurfaces) is refused at
// their next admission, not up to memberRecheck later on a cached answer.
func TestExposure_ClosingAUsersSurfacesForgetsTheirMemberStanding(t *testing.T) {
	f, o, e, d, _ := sharedFixture(t)
	share(t, f, o, e.ID, MemberEntry{Kind: "group", ID: "proj", Role: "participant"})
	if role, err := roleOf(t, f, "acme", "erin", e.ID); err != nil || role != store.WorkspaceRoleParticipant {
		t.Fatalf("erin = %q, %v; want participant through proj", role, err)
	}
	d.setUser("acme", "erin", MemberFacts{})
	if err := f.m.CloseErasedUserSurfaces(context.Background(), "acme", "erin"); err != nil {
		t.Fatal(err)
	}
	if _, err := roleOf(t, f, "acme", "erin", e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("erin, erased, still opens the page: %v", err)
	}
}
