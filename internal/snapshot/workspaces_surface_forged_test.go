package snapshot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A snapshot file is input nobody has checked: a forged parked surface's
// copies and members are held to what a park and a share would write
// (security review of RFC IH P4a's D31 restore). Each test failed before.

const forgedID = "0123456789abcdef01234567"

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// forgedTarget is a target store with alice's durable workspace board.
func forgedTarget(t *testing.T) (store.Store, store.WorkspaceRow) {
	t.Helper()
	dst, closeDst := newTestStore(t)
	t.Cleanup(closeDst)
	row, err := dst.WorkspaceCreate(context.Background(), store.WorkspaceRow{ID: "ws_board", TenantID: "acme", UserID: "alice", Name: "board",
		WorkerID: "tenant:acme/w1", Lifetime: store.WorkspaceLifetimeDurable, OwnerKind: store.WorkspaceOwnerParked,
		OwnerRunID: store.WorkspaceParkedKey("ws_board"), State: store.WorkspaceLost})
	if err != nil {
		t.Fatal(err)
	}
	return dst, row
}

func forgedEntry() *WorkspaceSurfaceEntry {
	return &WorkspaceSurfaceEntry{ExposureID: forgedID, Kind: store.WorkspaceExposurePage, Port: 8790,
		Tree: `{"rev":1,"root":{"id":"s","type":"stack","children":[` +
			`{"id":"a","type":"image","file":"pics/a.png","alt":"a"},{"id":"b","type":"image","file":"pics/b.png","alt":"b"},` +
			`{"id":"x","type":"x-gauge"}]}}`,
		Persist: `{"agent":"planner","on_event":"queue"}`, ParkedAt: time.Now(),
		Members: []WorkspaceSurfaceMemberEntry{}, Assets: []WorkspaceSurfaceAssetEntry{}}
}

// sharingOn is a target whose sharing is on: bob and carol are active
// users, proj a group.
func sharingOn(allowFeeds bool) *SurfaceMemberCheck {
	return &SurfaceMemberCheck{Enabled: true, MaxMembers: 8, MaxTTL: 7 * 24 * time.Hour, AllowWithFeeds: allowFeeds,
		ValidID: func(id string) bool { return id != "" && !strings.HasPrefix(id, "_") && id != "*" },
		UserActive: func(_ context.Context, tenant, s string) (bool, error) {
			return tenant == "acme" && (s == "bob" || s == "carol"), nil
		},
		GroupExists: func(_ context.Context, tenant, g string) (bool, error) { return tenant == "acme" && g == "proj", nil }}
}

// A copy's media type comes from its path and its hash from its bytes; a
// copy over its bound, named twice or not named by the tree is dropped.
func TestSnapshotSurface_ForgedAssetsAreHeldToWhatAParkWrites(t *testing.T) {
	dst, row := forgedTarget(t)
	sec := forgedEntry()
	png := []byte("PNG")
	sec.Assets = []WorkspaceSurfaceAssetEntry{
		{Path: "pics/a.png", SHA256: sum(png), MediaType: "text/html", Bytes: png},                      // a forged type: served as the png it is
		{Path: "pics/a.png", SHA256: sum(png), MediaType: "image/png", Bytes: png},                      // named twice: dropped
		{Path: "pics/b.png", SHA256: sum([]byte("other")), MediaType: "image/png", Bytes: png},          // a hash that does not match: dropped
		{Path: "components/gauge.js", SHA256: "", MediaType: "image/png", Bytes: make([]byte, 600<<10)}, // over the script bound: dropped
	}
	var res RestoreResult
	restoreParkedSurface(context.Background(), dst, row, sec, RestoreOptions{SurfaceMembers: sharingOn(false)}, "ws", &res)
	a, err := dst.WorkspaceExposureAssetGet(context.Background(), "acme", forgedID, "pics/a.png")
	if err != nil || a.MediaType != "image/png" || a.SHA256 != sum(png) {
		t.Fatalf("pics/a.png restored as %+v, %v; want image/png with its own hash", a, err)
	}
	for _, p := range []string{"pics/b.png", "components/gauge.js"} {
		if _, err := dst.WorkspaceExposureAssetGet(context.Background(), "acme", forgedID, p); err == nil {
			t.Errorf("%s was restored; want dropped", p)
		}
	}
	if len(res.Warnings) == 0 {
		t.Error("dropped copies raised no warning")
	}
}

// Members are held to a share's checks on the target: a reserved or
// unknown id, the owner, an expired entry or one past the TTL bound is
// dropped; sharing off restores none; the feeds opt-in needs the target's
// allow_with_feeds.
func TestSnapshotSurface_ForgedMembersAreHeldToAShare(t *testing.T) {
	ctx := context.Background()
	past, far := time.Now().Add(-time.Hour), time.Now().Add(30*24*time.Hour)
	members := []WorkspaceSurfaceMemberEntry{
		{Kind: store.WorkspaceMemberUser, MemberID: "bob", Role: store.WorkspaceRoleParticipant},
		{Kind: store.WorkspaceMemberGroup, MemberID: "proj", Role: store.WorkspaceRoleViewer},
		{Kind: store.WorkspaceMemberUser, MemberID: "_person:eve", Role: store.WorkspaceRoleParticipant},
		{Kind: store.WorkspaceMemberUser, MemberID: "alice", Role: store.WorkspaceRoleParticipant},
		{Kind: store.WorkspaceMemberUser, MemberID: "mallory", Role: store.WorkspaceRoleParticipant},
		{Kind: store.WorkspaceMemberUser, MemberID: "carol", Role: store.WorkspaceRoleViewer, ExpiresAt: &past},
		{Kind: store.WorkspaceMemberGroup, MemberID: "proj2", Role: store.WorkspaceRoleViewer},
		{Kind: store.WorkspaceMemberUser, MemberID: "carol", Role: store.WorkspaceRoleViewer, ExpiresAt: &far},
	}
	dst, row := forgedTarget(t)
	sec := forgedEntry()
	sec.Members = members
	var res RestoreResult
	restoreParkedSurface(ctx, dst, row, sec, RestoreOptions{SurfaceMembers: sharingOn(false)}, "ws", &res)
	ms, err := dst.WorkspaceExposureMemberList(ctx, "acme", forgedID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, m := range ms {
		got[m.Kind+":"+m.MemberID] = true
	}
	if len(ms) != 2 || !got["user:bob"] || !got["group:proj"] {
		t.Fatalf("restored members = %v; want bob and proj only", got)
	}

	for _, opts := range []RestoreOptions{{}, {SurfaceMembers: &SurfaceMemberCheck{}}} {
		dst, row := forgedTarget(t)
		sec := forgedEntry()
		sec.Members = members[:1]
		restoreParkedSurface(ctx, dst, row, sec, opts, "ws", &res)
		if ms, _ := dst.WorkspaceExposureMemberList(ctx, "acme", forgedID); len(ms) != 0 {
			t.Fatalf("sharing off on the target restored %d members", len(ms))
		}
	}

	// A share that opted in to feeds keeps it only where the target allows.
	dst, row = forgedTarget(t)
	sec = forgedEntry()
	feeds := `{"rev":1,"feeds":{}}`
	sec.Feeds, sec.Shared, sec.WithFeeds, sec.Members = &feeds, true, true, members[:1]
	restoreParkedSurface(ctx, dst, row, sec, RestoreOptions{SurfaceMembers: sharingOn(false)}, "ws", &res)
	if e, err := dst.WorkspaceExposureGet(ctx, "acme", forgedID); err == nil && e.SharedWithFeeds {
		t.Fatal("the feeds opt-in was restored where the target does not allow it")
	}
}

// A surface whose owner was deleted on the target after the surface came
// to be (its persisted_at, or its created_at) is not restored: a snapshot
// taken before a delete never brings the deleted owner's page back.
func TestSnapshotSurface_OwnerDeletedOnTheTargetIsNotRestored(t *testing.T) {
	ctx := context.Background()
	dst, row := forgedTarget(t)
	if err := dst.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant", Status: "active", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if ok, err := dst.UserDelete(ctx, "acme", "alice"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	sec := forgedEntry()
	sec.CreatedAt = time.Now().Add(-48 * time.Hour)
	sec.Persist = `{"agent":"planner","on_event":"queue","persisted_at":"` + time.Now().Add(-24*time.Hour).UTC().Format(time.RFC3339) + `"}`
	var res RestoreResult
	restoreParkedSurface(ctx, dst, row, sec, RestoreOptions{SurfaceMembers: sharingOn(false)}, "ws", &res)
	if e, err := dst.WorkspaceExposureGet(ctx, "acme", forgedID); err == nil && e.Live() {
		t.Fatalf("a deleted owner's surface was restored: %+v", e)
	}
}
