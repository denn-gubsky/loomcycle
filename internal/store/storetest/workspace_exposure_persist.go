package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RFC IH P4a contract: a FluidUI surface that outlives its run.

const persistRecord = `{"agent":"planner","on_event":"queue","persisted_at":"2026-12-16T10:00:00Z","persisted_by":"run run1"}`

// newPersistentSurface makes exposure id of workspace ws1 (run run1) a
// surface with a tree and a persistence record.
func newPersistentSurface(t *testing.T, s store.Store, id string, port int) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.WorkspaceExposureCreate(ctx, mkExposure(id, "acme", "ws1", port), 8); err != nil {
		t.Fatal(err)
	}
	tree := `{"rev":1}`
	if ok, err := s.WorkspaceExposureSetTree(ctx, "acme", id, nil, &tree); err != nil || !ok {
		t.Fatalf("set tree = %v, %v", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetPersist(ctx, "acme", id, nil, strp(persistRecord), 0); err != nil || !ok {
		t.Fatalf("set persist = %v, %v", ok, err)
	}
}

// A persistence record is a compare-and-set, another tenant writes none,
// and a user's live persistent surfaces are bounded: a record on a row that
// had none is refused past the bound, whole.
func testWorkspaceExposurePersistIsBoundedPerUser(t *testing.T, s store.Store) {
	ctx := context.Background()
	createWorkspace(t, s, mkWorkspace("ws1", "acme", "run1", "w", "wk1"))
	for i, id := range []string{"ex1", "ex2"} {
		if _, err := s.WorkspaceExposureCreate(ctx, mkExposure(id, "acme", "ws1", 8790+i), 4); err != nil {
			t.Fatal(err)
		}
	}
	if e := exposureRow(t, s, "acme", "ex1"); e.Persist != nil || e.OwnerState != store.WorkspaceExposureOwnerRun || e.ParkedAt != nil {
		t.Fatalf("a new exposure reads persist %v, owner state %q, parked at %v; want none, run, none", e.Persist, e.OwnerState, e.ParkedAt)
	}
	if ok, err := s.WorkspaceExposureSetPersist(ctx, "other", "ex1", nil, strp(persistRecord), 1); err != nil || ok {
		t.Fatalf("another tenant's set = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetPersist(ctx, "acme", "ex1", nil, strp(persistRecord), 1); err != nil || !ok {
		t.Fatalf("set = %v, %v; want true", ok, err)
	}
	var lim *store.ErrPersistLimit
	if ok, err := s.WorkspaceExposureSetPersist(ctx, "acme", "ex2", nil, strp(persistRecord), 1); !errors.As(err, &lim) || ok {
		t.Fatalf("a second persistent surface past a bound of 1 = %v, %v; want the limit", ok, err)
	}
	if e := exposureRow(t, s, "acme", "ex2"); e.Persist != nil {
		t.Fatalf("the refused set wrote %q", *e.Persist)
	}
	// Changing a record already there counts nothing; a stale from writes
	// nothing.
	other := `{"agent":"planner","on_event":"start"}`
	if ok, err := s.WorkspaceExposureSetPersist(ctx, "acme", "ex1", strp(persistRecord), &other, 1); err != nil || !ok {
		t.Fatalf("a change = %v, %v; want true", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetPersist(ctx, "acme", "ex1", strp(persistRecord), nil, 1); err != nil || ok {
		t.Fatalf("a stale clear = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetPersist(ctx, "acme", "ex1", &other, nil, 1); err != nil || !ok {
		t.Fatalf("a clear = %v, %v; want true", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetPersist(ctx, "acme", "ex2", nil, strp(persistRecord), 1); err != nil || !ok {
		t.Fatalf("set after the other's clear = %v, %v; want true", ok, err)
	}
	// A closed row is not a live persistent one: it frees its place.
	if _, err := s.WorkspaceExposureClose(ctx, "acme", "ex2", store.WorkspaceExposureClosedClosed, time.Now()); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.WorkspaceExposureSetPersist(ctx, "acme", "ex1", nil, strp(persistRecord), 1); err != nil || !ok {
		t.Fatalf("set after the other's close = %v, %v; want true", ok, err)
	}
}

// A park takes only the live persistent row its run holds, clears its run
// and feed lease, and stamps its time; an adopt takes only a parked row.
// A parked row's feeds are neither listed nor leased (RFC IH D30).
func testWorkspaceExposureParkAndAdoptMoveTheOwner(t *testing.T, s store.Store) {
	ctx := context.Background()
	createWorkspace(t, s, mkWorkspace("ws1", "acme", "run1", "w", "wk1"))
	held := mkExposure("ex1", "acme", "ws1", 8790)
	held.RunID = "run1"
	if _, err := s.WorkspaceExposureCreate(ctx, held, 4); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", nil, strp(`{"rev":1,"feeds":{}}`)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	tree := `{"rev":1}`
	if ok, err := s.WorkspaceExposureSetTree(ctx, "acme", "ex1", nil, &tree); err != nil || !ok {
		t.Fatal(ok, err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if ok, err := s.WorkspaceExposurePark(ctx, "acme", "ex1", "run1", persistRecord, now); err != nil || ok {
		t.Fatalf("a park of a row with no record = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetPersist(ctx, "acme", "ex1", nil, strp(persistRecord), 0); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := s.WorkspaceExposureClaimFeeds(ctx, "acme", "ex1", "r1", now, now.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	for _, c := range []struct{ tenant, run string }{{"other", "run1"}, {"acme", "run2"}} {
		if ok, err := s.WorkspaceExposurePark(ctx, c.tenant, "ex1", c.run, persistRecord, now); err != nil || ok {
			t.Fatalf("park by %s/%s = %v, %v; want false", c.tenant, c.run, ok, err)
		}
	}
	parked := `{"agent":"planner","on_event":"queue","cursors":{"events":"7"}}`
	if ok, err := s.WorkspaceExposurePark(ctx, "acme", "ex1", "run1", parked, now); err != nil || !ok {
		t.Fatalf("park = %v, %v; want true", ok, err)
	}
	e := exposureRow(t, s, "acme", "ex1")
	if !e.Parked() || e.RunID != "" || e.ParkedAt == nil || !e.ParkedAt.Equal(now) || !e.LastUsedAt.Equal(now) ||
		e.Persist == nil || *e.Persist != parked || e.FeedLeaseHolder != "" || e.FluidFeeds == nil || !e.Live() {
		t.Fatalf("parked row = %+v", e)
	}
	if ok, err := s.WorkspaceExposurePark(ctx, "acme", "ex1", "run1", parked, now); err != nil || ok {
		t.Fatalf("a second park = %v, %v; want false", ok, err)
	}
	if fed, err := s.WorkspaceExposureListFed(ctx); err != nil || len(fed) != 0 {
		t.Fatalf("fed = %d rows, %v; want a parked surface left out", len(fed), err)
	}
	if ok, err := s.WorkspaceExposureClaimFeeds(ctx, "acme", "ex1", "r1", now, now.Add(time.Minute)); err != nil || ok {
		t.Fatalf("a parked surface's feed lease = %v, %v; want refused", ok, err)
	}
	if got, err := s.WorkspaceExposureListParked(ctx); err != nil || len(got) != 1 || got[0].ID != "ex1" || got[0].TenantID != "acme" {
		t.Fatalf("parked = %v, %v; want ex1 of acme", got, err)
	}
	// The owner sweep's brief listing: every live row, none of its large
	// columns.
	brief, err := s.WorkspaceExposureListLiveBrief(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, b := range brief {
		if b.ID != "ex1" {
			continue
		}
		found = true
		if b.TenantID != "acme" || !b.Parked() || b.Persist == nil || b.FluidTree != nil || b.FluidData != nil || b.FluidFeeds != nil || b.FluidDesign != nil {
			t.Fatalf("brief row = %+v; want its owner and record, no tree, data, feeds or design", b)
		}
	}
	if !found {
		t.Fatalf("brief listing = %v; want ex1", brief)
	}
	feeds := strp(`{"rev":1,"feeds":{}}`)
	if ok, err := s.WorkspaceExposureAdopt(ctx, "other", "ex1", "run2", feeds, now); err != nil || ok {
		t.Fatalf("another tenant's adopt = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureAdopt(ctx, "acme", "ex1", "run2", nil, now); err != nil || ok {
		t.Fatalf("an adopt against feeds that moved = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureAdopt(ctx, "acme", "ex1", "run2", feeds, now); err != nil || !ok {
		t.Fatalf("adopt = %v, %v; want true", ok, err)
	}
	// The adopt clears the feeds in its own write (RFC IH D30): none
	// runs until the adopter stores back what it may run.
	if e := exposureRow(t, s, "acme", "ex1"); e.Parked() || e.RunID != "run2" || e.ParkedAt != nil || e.FluidFeeds != nil {
		t.Fatalf("adopted row = %+v", e)
	}
	if ok, err := s.WorkspaceExposureAdopt(ctx, "acme", "ex1", "run3", nil, now); err != nil || ok {
		t.Fatalf("an adopt of a held row = %v, %v; want false", ok, err)
	}
}

// Assets are read in their tenant only, a put replaces them whole, and they
// go with the close, the purge and the workspace's delete.
func testWorkspaceExposureAssetsGoWithTheirSurface(t *testing.T, s store.Store) {
	ctx := context.Background()
	createWorkspace(t, s, mkWorkspace("ws1", "acme", "run1", "w", "wk1"))
	newPersistentSurface(t, s, "ex1", 8790)
	newPersistentSurface(t, s, "ex2", 8791)
	pic := store.WorkspaceExposureAsset{Path: "img/a.png", SHA256: "aa", MediaType: "image/png", Bytes: []byte{1, 2, 3}}
	var nf *store.ErrNotFound
	if err := s.WorkspaceExposureAssetsPut(ctx, "other", "ex1", []store.WorkspaceExposureAsset{pic}); !errors.As(err, &nf) {
		t.Fatalf("another tenant's put = %v; want not found", err)
	}
	for _, id := range []string{"ex1", "ex2"} {
		if err := s.WorkspaceExposureAssetsPut(ctx, "acme", id, []store.WorkspaceExposureAsset{pic}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.WorkspaceExposureAssetGet(ctx, "acme", "ex1", "img/a.png")
	if err != nil || string(got.Bytes) != "\x01\x02\x03" || got.Size != 3 || got.MediaType != "image/png" || got.SHA256 != "aa" {
		t.Fatalf("get = %+v, %v", got, err)
	}
	if _, err := s.WorkspaceExposureAssetGet(ctx, "other", "ex1", "img/a.png"); !errors.As(err, &nf) {
		t.Fatalf("another tenant's get = %v; want not found", err)
	}
	script := store.WorkspaceExposureAsset{Path: "components/x.js", SHA256: "bb", MediaType: "text/javascript", Bytes: []byte("x")}
	if err := s.WorkspaceExposureAssetsPut(ctx, "acme", "ex1", []store.WorkspaceExposureAsset{script}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WorkspaceExposureAssetGet(ctx, "acme", "ex1", "img/a.png"); !errors.As(err, &nf) {
		t.Fatalf("a replaced asset = %v; want not found", err)
	}
	if _, err := s.WorkspaceExposureClose(ctx, "acme", "ex1", store.WorkspaceExposureClosedClosed, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WorkspaceExposureAssetGet(ctx, "acme", "ex1", "components/x.js"); !errors.As(err, &nf) {
		t.Fatalf("a closed surface's asset = %v; want not found", err)
	}
	if err := s.WorkspaceExposureAssetsPut(ctx, "acme", "ex1", []store.WorkspaceExposureAsset{pic}); !errors.As(err, &nf) {
		t.Fatalf("a put on a closed surface = %v; want not found", err)
	}
	if _, err := s.WorkspaceDelete(ctx, "acme", "ws1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WorkspaceExposureAssetGet(ctx, "acme", "ex2", "img/a.png"); !errors.As(err, &nf) {
		t.Fatalf("an asset past its workspace's delete = %v; want not found", err)
	}
}

// A selective drop takes only what it names, or with keep everything else
// under the one workspace's prefix, and no other workspace's or tenant's.
func testWorkspaceChannelDropSelectionKeepsTheRest(t *testing.T, s store.Store) {
	ctx := context.Background()
	prefix := wsspec.WorkspaceChannelPrefix("ws_1")
	all := []dropChan{
		{tenant: "acme", channel: wsspec.StoredName("ws_1", "events")},
		{tenant: "acme", channel: wsspec.StoredName("ws_1", "state")},
		{tenant: "acme", channel: prefix + "_state/ex1/aa"},
		{tenant: "acme", channel: wsspec.StoredName("ws_1", "progress")},
		{tenant: "acme", channel: wsspec.StoredName("ws_1", wsspec.RuntimeChannel)},
		{tenant: "acme", channel: prefix + "_state/ex2/aa"},
	}
	outside := []dropChan{
		{tenant: "acme", channel: wsspec.StoredName("ws_2", "progress")},
		{tenant: "other", channel: wsspec.StoredName("ws_1", "progress")},
	}
	for _, c := range append(append([]dropChan{}, all...), outside...) {
		seedDropChannel(t, s, c)
	}
	keep := []string{"events", "state", "_state/ex1/"}
	if _, err := s.ChannelDropWorkspaceChannels(ctx, "acme", prefix, keep, true); err != nil {
		t.Fatal(err)
	}
	for i, c := range all {
		m, _ := dropChannelState(t, s, c)
		if kept := i < 3; kept != (m == 2) {
			t.Errorf("%v after the keep drop: %d messages; kept %v", c, m, kept)
		}
	}
	for _, c := range outside {
		if m, _ := dropChannelState(t, s, c); m != 2 {
			t.Errorf("%v outside the drop: %d messages; want 2", c, m)
		}
	}
	if _, err := s.ChannelDropWorkspaceChannels(ctx, "acme", prefix, keep, false); err != nil {
		t.Fatal(err)
	}
	for _, c := range all[:3] {
		if m, cur := dropChannelState(t, s, c); m != 0 || cur != 0 {
			t.Errorf("%v after the named drop: %d messages, %d cursors; want none", c, m, cur)
		}
	}
	if _, err := s.ChannelDropWorkspaceChannels(ctx, "acme", "_ws/", nil, true); err == nil {
		t.Error("a drop of every workspace's channels was taken; want refused")
	}
}

// A user's delete marks itself in its own transaction, in its tenant only,
// and the mark outlives a user made again under the subject (RFC IH
// §6.13.5): what tells a deleted owner from one with no row ever.
func testWorkspaceUserDeleteLeavesAMark(t *testing.T, s store.Store) {
	ctx := context.Background()
	if _, marked, err := s.UserLastDeletedAt(ctx, "acme", "alice"); err != nil || marked {
		t.Fatalf("a user never deleted reads marked %v, %v", marked, err)
	}
	if err := s.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant", Status: "active", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	before := time.Now().Add(-time.Second)
	if ok, err := s.UserDelete(ctx, "acme", "alice"); err != nil || !ok {
		t.Fatalf("delete = %v, %v", ok, err)
	}
	at, marked, err := s.UserLastDeletedAt(ctx, "acme", "alice")
	if err != nil || !marked || at.Before(before) {
		t.Fatalf("after the delete = %v, %v, %v; want marked now", at, marked, err)
	}
	if _, marked, _ := s.UserLastDeletedAt(ctx, "other", "alice"); marked {
		t.Fatal("another tenant's alice reads deleted")
	}
	if err := s.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant", Status: "active", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, marked, _ := s.UserLastDeletedAt(ctx, "acme", "alice"); !marked {
		t.Fatal("a user made again cleared the old one's mark")
	}
	if n, err := s.UserDeletionMarks(ctx, "acme", "alice"); err != nil || n != 1 {
		t.Fatalf("marks = %d, %v; want 1", n, err)
	}
	if n, _ := s.UserDeletionMarks(ctx, "other", "alice"); n != 0 {
		t.Fatalf("another tenant's alice has %d marks", n)
	}
}
