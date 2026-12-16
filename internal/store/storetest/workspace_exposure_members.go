package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IH P1 contract: a FluidUI surface's member entries.

func mkMember(kind, id, role string) store.WorkspaceExposureMember {
	return store.WorkspaceExposureMember{Kind: kind, MemberID: id, Role: role, GrantedByKind: "run", GrantedBy: "run1"}
}

func memberIDs(ms []store.WorkspaceExposureMember) []string {
	out := []string{}
	for _, m := range ms {
		out = append(out, m.Kind+":"+m.MemberID+"="+m.Role)
	}
	return out
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Entries are written and read in the surface's tenant only: another tenant
// neither reads nor writes them, a write past max is refused whole, a put
// replaces an entry of the same kind and id, replace drops the others, and
// delete returns what it removed.
func testWorkspaceExposureMembersAreTenantScopedAndBounded(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, nil)
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", []store.WorkspaceExposureMember{
		mkMember(store.WorkspaceMemberUser, "bob", store.WorkspaceRoleViewer),
		mkMember(store.WorkspaceMemberGroup, "proj", store.WorkspaceRoleParticipant),
	}, false, 3, false); err != nil {
		t.Fatal(err)
	}
	var nf *store.ErrNotFound
	if err := s.WorkspaceExposureMemberPut(ctx, "other", "ex1", []store.WorkspaceExposureMember{mkMember(store.WorkspaceMemberUser, "eve", store.WorkspaceRoleParticipant)}, false, 3, false); !errors.As(err, &nf) {
		t.Fatalf("another tenant's put = %v; want not found", err)
	}
	if got, err := s.WorkspaceExposureMemberList(ctx, "other", "ex1"); err != nil || len(got) != 0 {
		t.Fatalf("another tenant's list = %v, %v; want none", memberIDs(got), err)
	}
	var lim *store.ErrExposureMemberLimit
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", []store.WorkspaceExposureMember{
		mkMember(store.WorkspaceMemberUser, "carol", store.WorkspaceRoleViewer),
		mkMember(store.WorkspaceMemberUser, "dave", store.WorkspaceRoleViewer),
	}, false, 3, false); !errors.As(err, &lim) {
		t.Fatalf("a put past max = %v; want the limit", err)
	}
	// The refused put wrote nothing; a role change replaces the entry.
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", []store.WorkspaceExposureMember{mkMember(store.WorkspaceMemberUser, "bob", store.WorkspaceRoleParticipant)}, false, 3, false); err != nil {
		t.Fatal(err)
	}
	got, err := s.WorkspaceExposureMemberList(ctx, "acme", "ex1")
	if want := []string{"group:proj=participant", "user:bob=participant"}; err != nil || !sameStrings(memberIDs(got), want) {
		t.Fatalf("list = %v, %v; want %v", memberIDs(got), err, want)
	}
	if got[0].TenantID != "acme" || got[0].ExposureID != "ex1" || got[0].GrantedByKind != "run" || got[0].CreatedAt.IsZero() {
		t.Fatalf("entry reads back as %+v", got[0])
	}
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", []store.WorkspaceExposureMember{mkMember(store.WorkspaceMemberUser, "carol", store.WorkspaceRoleViewer)}, true, 3, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.WorkspaceExposureMemberList(ctx, "acme", "ex1"); !sameStrings(memberIDs(got), []string{"user:carol=viewer"}) {
		t.Fatalf("after replace = %v", memberIDs(got))
	}
	if gone, err := s.WorkspaceExposureMemberDelete(ctx, "other", "ex1", nil); err != nil || len(gone) != 0 {
		t.Fatalf("another tenant's delete = %v, %v; want none", memberIDs(gone), err)
	}
	gone, err := s.WorkspaceExposureMemberDelete(ctx, "acme", "ex1", []store.WorkspaceExposureMemberKey{{Kind: store.WorkspaceMemberUser, MemberID: "carol"}})
	if err != nil || !sameStrings(memberIDs(gone), []string{"user:carol=viewer"}) {
		t.Fatalf("delete = %v, %v", memberIDs(gone), err)
	}
	if got, _ := s.WorkspaceExposureMemberList(ctx, "acme", "ex1"); len(got) != 0 {
		t.Fatalf("after delete = %v", memberIDs(got))
	}
}

// A closed surface has no entries, none can be written to it, and its
// workspace's delete takes them too.
func testWorkspaceExposureMembersGoWithTheClose(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, nil)
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", []store.WorkspaceExposureMember{mkMember(store.WorkspaceMemberUser, "bob", store.WorkspaceRoleViewer)}, false, 8, false); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.WorkspaceExposureClose(ctx, "acme", "ex1", store.WorkspaceExposureClosedUnexposed, time.Now()); err != nil || !ok {
		t.Fatalf("close = %v, %v", ok, err)
	}
	if got, err := s.WorkspaceExposureMembershipsOf(ctx, "acme", "bob", nil); err != nil || len(got) != 0 {
		t.Fatalf("memberships after close = %v, %v; want none", memberIDs(got), err)
	}
	if gone, err := s.WorkspaceExposureMemberDelete(ctx, "acme", "ex1", nil); err != nil || len(gone) != 0 {
		t.Fatalf("entries left after close = %v, %v; want none", memberIDs(gone), err)
	}
	var nf *store.ErrNotFound
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", []store.WorkspaceExposureMember{mkMember(store.WorkspaceMemberUser, "bob", store.WorkspaceRoleViewer)}, false, 8, false); !errors.As(err, &nf) {
		t.Fatalf("a put on a closed surface = %v; want not found", err)
	}
	// A second surface on another workspace, deleted with it.
	createWorkspace(t, s, mkWorkspace("ws2", "acme", "run2", "w2", "wk1"))
	if _, err := s.WorkspaceExposureCreate(ctx, mkExposure("ex2", "acme", "ws2", 8790), 4); err != nil {
		t.Fatal(err)
	}
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex2", []store.WorkspaceExposureMember{mkMember(store.WorkspaceMemberUser, "bob", store.WorkspaceRoleViewer)}, false, 8, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WorkspaceDelete(ctx, "acme", "ws2"); err != nil {
		t.Fatal(err)
	}
	if gone, err := s.WorkspaceExposureMemberDelete(ctx, "acme", "ex2", nil); err != nil || len(gone) != 0 {
		t.Fatalf("entries left after the workspace's delete = %v, %v; want none", memberIDs(gone), err)
	}
}

// The listing's lookup finds the entries naming the user directly or one
// of the groups given, in the tenant asked, on live surfaces only.
func testWorkspaceExposureMembershipsOfFindsUserAndGroups(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, nil)
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", []store.WorkspaceExposureMember{
		mkMember(store.WorkspaceMemberUser, "bob", store.WorkspaceRoleViewer),
		mkMember(store.WorkspaceMemberGroup, "proj", store.WorkspaceRoleParticipant),
		mkMember(store.WorkspaceMemberGroup, "other-group", store.WorkspaceRoleParticipant),
	}, false, 8, false); err != nil {
		t.Fatal(err)
	}
	got, err := s.WorkspaceExposureMembershipsOf(ctx, "acme", "bob", []string{"proj", "x"})
	if want := []string{"group:proj=participant", "user:bob=viewer"}; err != nil || !sameStrings(memberIDs(got), want) {
		t.Fatalf("memberships = %v, %v; want %v", memberIDs(got), err, want)
	}
	if got, err := s.WorkspaceExposureMembershipsOf(ctx, "other", "bob", []string{"proj"}); err != nil || len(got) != 0 {
		t.Fatalf("another tenant's memberships = %v, %v; want none", memberIDs(got), err)
	}
	if got, err := s.WorkspaceExposureMembershipsOf(ctx, "acme", "carol", nil); err != nil || len(got) != 0 {
		t.Fatalf("a non-member's memberships = %v, %v; want none", memberIDs(got), err)
	}
}

// The sweep's purge removes and returns the entries expired at its time,
// every tenant's, and leaves the others.
func testWorkspaceExposureMemberPurgeExpiredReturnsRows(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, nil)
	now := time.Now().UTC().Truncate(time.Second)
	past, future := now.Add(-time.Minute), now.Add(time.Hour)
	old, live := mkMember(store.WorkspaceMemberUser, "bob", store.WorkspaceRoleViewer), mkMember(store.WorkspaceMemberUser, "carol", store.WorkspaceRoleViewer)
	old.ExpiresAt, live.ExpiresAt = &past, &future
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", []store.WorkspaceExposureMember{old, live}, false, 8, false); err != nil {
		t.Fatal(err)
	}
	got, _ := s.WorkspaceExposureMemberList(ctx, "acme", "ex1")
	if len(got) != 2 || got[0].ExpiresAt == nil || !got[0].ExpiresAt.Equal(past) || got[0].Active(now) || !got[1].Active(now) {
		t.Fatalf("expiries read back as %+v", got)
	}
	gone, err := s.WorkspaceExposureMemberPurgeExpired(ctx, now)
	if err != nil || !sameStrings(memberIDs(gone), []string{"user:bob=viewer"}) || gone[0].TenantID != "acme" || gone[0].ExposureID != "ex1" {
		t.Fatalf("purge = %+v, %v", gone, err)
	}
	if got, _ := s.WorkspaceExposureMemberList(ctx, "acme", "ex1"); !sameStrings(memberIDs(got), []string{"user:carol=viewer"}) {
		t.Fatalf("after purge = %v", memberIDs(got))
	}
}

// A viewer's lease has a column of its own: the latest wins, it leaves the
// page's lease (the one that holds a parked run) alone, and a closed page
// takes none.
func testWorkspaceExposureViewerLeaseIsApartFromTheLease(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, nil)
	until := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	end, err := s.WorkspaceExposureExtendViewerLease(ctx, "acme", "ex1", until)
	if err != nil || !end.Equal(until) {
		t.Fatalf("viewer lease = %v, %v", end, err)
	}
	if end, _ := s.WorkspaceExposureExtendViewerLease(ctx, "acme", "ex1", until.Add(-time.Minute)); !end.Equal(until) {
		t.Fatalf("an earlier viewer lease moved the end to %v", end)
	}
	e := exposureRow(t, s, "acme", "ex1")
	if e.LeaseExpiresAt != nil || e.ViewerLeaseExpiresAt == nil || !e.ViewerLeaseExpiresAt.Equal(until) || !e.LatestLease().Equal(until) {
		t.Fatalf("row leases = %v, %v", e.LeaseExpiresAt, e.ViewerLeaseExpiresAt)
	}
	var nf *store.ErrNotFound
	if _, err := s.WorkspaceExposureExtendViewerLease(ctx, "other", "ex1", until); !errors.As(err, &nf) {
		t.Fatalf("another tenant's viewer lease = %v; want not found", err)
	}
	if _, err := s.WorkspaceExposureClose(ctx, "acme", "ex1", store.WorkspaceExposureClosedIdle, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WorkspaceExposureExtendViewerLease(ctx, "acme", "ex1", until.Add(time.Hour)); !errors.As(err, &nf) {
		t.Fatalf("a closed page's viewer lease = %v; want not found", err)
	}
}

// Feeds and members on one surface need the share's opt-in, whichever
// comes first (RFC IH D11): feeds are refused on a shared surface whose
// share did not opt in, members on a surface with feeds by a share that did
// not, and a surface left with no member takes feeds again.
func testWorkspaceExposureFeedsAndMembersNeedTheOptIn(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, nil)
	bob := []store.WorkspaceExposureMember{mkMember(store.WorkspaceMemberUser, "bob", store.WorkspaceRoleViewer)}
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", bob, false, 8, false); err != nil {
		t.Fatal(err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); !e.Shared || e.SharedWithFeeds {
		t.Fatalf("after a share: shared %v, with feeds %v", e.Shared, e.SharedWithFeeds)
	}
	feeds := strp(`{"t":{"channel":"c"}}`)
	var fs *store.ErrFeedsShared
	if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", nil, feeds); ok || !errors.As(err, &fs) {
		t.Fatalf("feeds after a share without the opt-in = %v, %v; want ErrFeedsShared", ok, err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); e.FluidFeeds != nil {
		t.Fatalf("the refused feeds were stored: %s", *e.FluidFeeds)
	}
	if _, err := s.WorkspaceExposureMemberDelete(ctx, "acme", "ex1", nil); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", nil, feeds); err != nil || !ok {
		t.Fatalf("feeds on a surface no longer shared = %v, %v", ok, err)
	}
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", bob, false, 8, false); !errors.As(err, &fs) {
		t.Fatalf("a share of a surface with feeds without the opt-in = %v; want ErrFeedsShared", err)
	}
	if got, _ := s.WorkspaceExposureMemberList(ctx, "acme", "ex1"); len(got) != 0 {
		t.Fatalf("the refused share wrote %v", memberIDs(got))
	}
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", bob, false, 8, true); err != nil {
		t.Fatal(err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); !e.Shared || !e.SharedWithFeeds {
		t.Fatalf("after an opted-in share: shared %v, with feeds %v", e.Shared, e.SharedWithFeeds)
	}
	if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", feeds, strp(`{"u":{"channel":"c"}}`)); err != nil || !ok {
		t.Fatalf("feeds on an opted-in share = %v, %v", ok, err)
	}
}

// A read returns the origin a message was published with (RFC IH §6.6: the
// role a shared surface's person held), so a listener's delivery can name
// it; a message published with none reads none.
func testWorkspaceChannelReadCarriesTheOrigin(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, m := range []store.ChannelMessage{
		{Channel: "_ws/ws1/events", TenantID: "acme", Scope: store.MemoryScopeTenant, Payload: []byte(`{"n":1}`), PublishedByUserID: "_person:bob", Origin: "surface_role:participant"},
		{Channel: "_ws/ws1/events", TenantID: "acme", Scope: store.MemoryScopeTenant, Payload: []byte(`{"n":2}`), PublishedByUserID: "_person:alice"},
	} {
		if _, _, err := s.ChannelPublish(ctx, m, 0); err != nil {
			t.Fatal(err)
		}
	}
	peek, err := s.ChannelPeek(ctx, "acme", "_ws/ws1/events", store.MemoryScopeTenant, "", "", 10)
	if err != nil || len(peek) != 2 || peek[0].Origin != "surface_role:participant" || peek[1].Origin != "" {
		t.Fatalf("peek = %+v, %v; want the origins as published", peek, err)
	}
	read, _, err := s.ChannelReadAs(ctx, store.ChannelCursorKey{TenantID: "acme", Channel: "_ws/ws1/events", Scope: store.MemoryScopeTenant, Subscriber: "_run:r1"}, "", 10)
	if err != nil || len(read) != 2 || read[0].Origin != "surface_role:participant" {
		t.Fatalf("read as = %+v, %v; want the origins as published", read, err)
	}
}

// The opt-in follows the members it was given for: a replace without it,
// or an additive share without it, leaves a surface that takes no feeds.
func testWorkspaceExposureFeedsOptInFollowsItsMembers(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, nil)
	bob := []store.WorkspaceExposureMember{mkMember(store.WorkspaceMemberUser, "bob", store.WorkspaceRoleViewer)}
	carol := []store.WorkspaceExposureMember{mkMember(store.WorkspaceMemberUser, "carol", store.WorkspaceRoleViewer)}
	feeds := strp(`{"t":{"channel":"c"}}`)
	var fs *store.ErrFeedsShared
	for _, c := range []struct {
		name    string
		replace bool
	}{{"replace", true}, {"add", false}} {
		if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", bob, true, 8, true); err != nil {
			t.Fatal(err)
		}
		if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", carol, c.replace, 8, false); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", nil, feeds); ok || !errors.As(err, &fs) {
			t.Fatalf("%s without the opt-in, then feeds = %v, %v; want ErrFeedsShared", c.name, ok, err)
		}
	}
}

// An expired entry's purge recomputes the surface's mark: an opted-in
// share that expired leaves no opt-in for a later share without one.
func testWorkspaceExposurePurgeRecomputesTheSharedMark(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, nil)
	now := time.Now().UTC().Truncate(time.Second)
	past := now.Add(-time.Minute)
	old := mkMember(store.WorkspaceMemberUser, "bob", store.WorkspaceRoleViewer)
	old.ExpiresAt = &past
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", []store.WorkspaceExposureMember{old}, false, 8, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WorkspaceExposureMemberPurgeExpired(ctx, now); err != nil {
		t.Fatal(err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); e.Shared || e.SharedWithFeeds {
		t.Fatalf("after the purge: shared %v, with feeds %v; want neither", e.Shared, e.SharedWithFeeds)
	}
	feeds := strp(`{"t":{"channel":"c"}}`)
	if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", nil, feeds); err != nil || !ok {
		t.Fatalf("feeds on a surface whose only member expired = %v, %v", ok, err)
	}
	var fs *store.ErrFeedsShared
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", []store.WorkspaceExposureMember{mkMember(store.WorkspaceMemberUser, "carol", store.WorkspaceRoleViewer)}, false, 8, false); !errors.As(err, &fs) {
		t.Fatalf("a share without the opt-in after the purge = %v; want ErrFeedsShared", err)
	}
	// And the other order: an opted-in share expires, feeds are set while
	// it is purged, a later share without the opt-in is refused.
	if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", feeds, nil); err != nil || !ok {
		t.Fatalf("clearing feeds = %v, %v", ok, err)
	}
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", []store.WorkspaceExposureMember{old}, false, 8, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WorkspaceExposureMemberPurgeExpired(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", []store.WorkspaceExposureMember{mkMember(store.WorkspaceMemberUser, "carol", store.WorkspaceRoleViewer)}, false, 8, false); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", nil, feeds); ok || !errors.As(err, &fs) {
		t.Fatalf("feeds after an expired opt-in and a share without one = %v, %v; want ErrFeedsShared", ok, err)
	}
}
