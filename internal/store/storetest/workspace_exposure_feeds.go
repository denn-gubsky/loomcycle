package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HR P2 contract: a surface's feeds (fluid_feeds), a feed's own write
// (data and feeds in one update) and the feed lease one replica runs them
// under.

func strp(v string) *string { return &v }

// exposureRow reads the tenant's exposure and returns it whole.
func exposureRow(t *testing.T, s store.Store, tenantID, id string) store.WorkspaceExposure {
	t.Helper()
	e, err := s.WorkspaceExposureGet(context.Background(), tenantID, id)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// newFedExposure creates a live exposure ex1 of tenant acme and, when feeds
// is not nil, gives it those feeds.
func newFedExposure(t *testing.T, s store.Store, feeds *string) {
	t.Helper()
	ctx := context.Background()
	createWorkspace(t, s, mkWorkspace("ws1", "acme", "run1", "w", "wk1"))
	if _, err := s.WorkspaceExposureCreate(ctx, mkExposure("ex1", "acme", "ws1", 8790), 4); err != nil {
		t.Fatal(err)
	}
	if feeds != nil {
		if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", nil, feeds); err != nil || !ok {
			t.Fatalf("set feeds = %v, %v", ok, err)
		}
	}
}

// A surface's feeds move as its data does: a write lands only while the
// feeds are still the text it was written against, another tenant writes
// nothing, the write moves neither the tree nor the data, and a closed
// page's feeds are never written.
func testWorkspaceExposureFeedsAreACompareAndSet(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, nil)
	if e := exposureRow(t, s, "acme", "ex1"); e.FluidFeeds != nil || e.FeedLeaseHolder != "" || e.FeedLeaseExpiresAt != nil {
		t.Fatalf("a new exposure has feeds %v, lease %q until %v; want none", e.FluidFeeds, e.FeedLeaseHolder, e.FeedLeaseExpiresAt)
	}
	data := strp(`{"rev":1,"values":{"t":20}}`)
	if ok, err := s.WorkspaceExposureSetData(ctx, "acme", "ex1", nil, data); err != nil || !ok {
		t.Fatalf("set data = %v, %v", ok, err)
	}
	f1, f2 := strp(`[{"id":"temp","channel":"c","cursor":0}]`), strp(`[{"id":"temp","channel":"c","cursor":7}]`)
	if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", f1, f2); err != nil || ok {
		t.Fatalf("a write against feeds that are not there = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", nil, f1); err != nil || !ok {
		t.Fatalf("the first feeds = %v, %v", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", nil, f2); err != nil || ok {
		t.Fatalf("a second first feeds = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetFeeds(ctx, "other", "ex1", f1, f2); err != nil || ok {
		t.Fatalf("another tenant's write = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", f1, f2); err != nil || !ok {
		t.Fatalf("the next feeds = %v, %v", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", f1, f1); err != nil || ok {
		t.Fatalf("a write against stale feeds = %v, %v; want false", ok, err)
	}
	e := exposureRow(t, s, "acme", "ex1")
	if e.FluidFeeds == nil || *e.FluidFeeds != *f2 {
		t.Fatalf("feeds = %v, want the second", e.FluidFeeds)
	}
	if e.FluidData == nil || *e.FluidData != *data || e.FluidTree != nil {
		t.Fatalf("a feeds write moved the data to %v or the tree to %v", e.FluidData, e.FluidTree)
	}
	list, err := s.WorkspaceExposureListByWorkspace(ctx, "acme", "ws1")
	if err != nil || len(list) != 1 || list[0].FluidFeeds == nil || *list[0].FluidFeeds != *f2 {
		t.Fatalf("the list does not carry the feeds: %+v, %v", list, err)
	}
	if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", f2, nil); err != nil || !ok {
		t.Fatalf("clearing = %v, %v", ok, err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); e.FluidFeeds != nil {
		t.Fatalf("cleared feeds read %q", *e.FluidFeeds)
	}
	if _, err := s.WorkspaceExposureClose(ctx, "acme", "ex1", store.WorkspaceExposureClosedUnexposed, time.Now()); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", nil, f1); err != nil || ok {
		t.Fatalf("a closed page's feeds were written: %v, %v", ok, err)
	}
}

// A feed's own write sets the data and the feeds in one update (RFC HR
// Storage), and only while BOTH still hold the text it read: if either has
// moved, neither is written.
func testWorkspaceExposureFeedWriteNeedsBothColumnsUnmoved(t *testing.T, s store.Store) {
	ctx := context.Background()
	feeds0 := strp(`[{"id":"temp","channel":"c","cursor":0}]`)
	newFedExposure(t, s, feeds0)
	data1, feeds1 := strp(`{"rev":1,"values":{"t":20}}`), strp(`[{"id":"temp","channel":"c","cursor":1}]`)

	// From no data and feeds0: both columns move together.
	if ok, err := s.WorkspaceExposureSetFeedWrite(ctx, "acme", "ex1", nil, data1, feeds0, feeds1); err != nil || !ok {
		t.Fatalf("the first feed write = %v, %v", ok, err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); e.FluidData == nil || *e.FluidData != *data1 || e.FluidFeeds == nil || *e.FluidFeeds != *feeds1 {
		t.Fatalf("after a feed write: data %v, feeds %v; want both written", e.FluidData, e.FluidFeeds)
	}

	data2, feeds2 := strp(`{"rev":2,"values":{"t":21}}`), strp(`[{"id":"temp","channel":"c","cursor":2}]`)
	// The data moved under the feed (the agent wrote): nothing is written.
	agentData := strp(`{"rev":2,"values":{"t":99}}`)
	if ok, err := s.WorkspaceExposureSetData(ctx, "acme", "ex1", data1, agentData); err != nil || !ok {
		t.Fatalf("the agent's data write = %v, %v", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetFeedWrite(ctx, "acme", "ex1", data1, data2, feeds1, feeds2); err != nil || ok {
		t.Fatalf("a feed write against stale data = %v, %v; want false", ok, err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); e.FluidFeeds == nil || *e.FluidFeeds != *feeds1 || *e.FluidData != *agentData {
		t.Fatalf("a refused feed write moved feeds %v or data %v", e.FluidFeeds, e.FluidData)
	}

	// The feeds moved under the feed (the agent redeclared): nothing is
	// written either.
	agentFeeds := strp(`[{"id":"other","channel":"d","cursor":0}]`)
	if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", feeds1, agentFeeds); err != nil || !ok {
		t.Fatalf("the agent's feeds write = %v, %v", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetFeedWrite(ctx, "acme", "ex1", agentData, data2, feeds1, feeds2); err != nil || ok {
		t.Fatalf("a feed write against stale feeds = %v, %v; want false", ok, err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); *e.FluidData != *agentData || *e.FluidFeeds != *agentFeeds {
		t.Fatalf("a refused feed write moved data %v or feeds %v", e.FluidData, e.FluidFeeds)
	}

	// Another tenant writes nothing; a write against both current values lands.
	if ok, err := s.WorkspaceExposureSetFeedWrite(ctx, "other", "ex1", agentData, data2, agentFeeds, feeds2); err != nil || ok {
		t.Fatalf("another tenant's feed write = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetFeedWrite(ctx, "acme", "ex1", agentData, data2, agentFeeds, feeds2); err != nil || !ok {
		t.Fatalf("a feed write against both current values = %v, %v", ok, err)
	}
	if _, err := s.WorkspaceExposureClose(ctx, "acme", "ex1", store.WorkspaceExposureClosedUnexposed, time.Now()); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.WorkspaceExposureSetFeedWrite(ctx, "acme", "ex1", nil, data1, nil, feeds1); err != nil || ok {
		t.Fatalf("a closed page took a feed write: %v, %v", ok, err)
	}
}

// One holder at a time runs a surface's feeds: a free lease is taken,
// another holder is refused while it is unexpired and takes it over once it
// lapses, the holder renews its own, and only the holder releases it.
func testWorkspaceExposureFeedLeaseIsHeldByOneHolder(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, strp(`[{"id":"temp","channel":"c","cursor":0}]`))
	now := time.Now().UTC().Truncate(time.Millisecond)

	if ok, err := s.WorkspaceExposureClaimFeeds(ctx, "acme", "ex1", "r1", now, now.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("r1 claims a free lease = %v, %v", ok, err)
	}
	e := exposureRow(t, s, "acme", "ex1")
	if e.FeedLeaseHolder != "r1" || e.FeedLeaseExpiresAt == nil || !e.FeedLeaseExpiresAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("lease = %q until %v; want r1 until %v", e.FeedLeaseHolder, e.FeedLeaseExpiresAt, now.Add(time.Minute))
	}
	if ok, err := s.WorkspaceExposureClaimFeeds(ctx, "acme", "ex1", "r2", now.Add(30*time.Second), now.Add(2*time.Minute)); err != nil || ok {
		t.Fatalf("r2 claims r1's unexpired lease = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureClaimFeeds(ctx, "other", "ex1", "r2", now.Add(2*time.Minute), now.Add(3*time.Minute)); err != nil || ok {
		t.Fatalf("another tenant claims = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureClaimFeeds(ctx, "acme", "ex1", "", now.Add(2*time.Minute), now.Add(3*time.Minute)); err != nil || ok {
		t.Fatalf("an empty holder claims = %v, %v; want false", ok, err)
	}
	// r1 renews its own lease before it lapses.
	if ok, err := s.WorkspaceExposureClaimFeeds(ctx, "acme", "ex1", "r1", now.Add(30*time.Second), now.Add(90*time.Second)); err != nil || !ok {
		t.Fatalf("r1 renews = %v, %v", ok, err)
	}
	// A renewal that writes the same values still holds.
	if ok, err := s.WorkspaceExposureClaimFeeds(ctx, "acme", "ex1", "r1", now.Add(30*time.Second), now.Add(90*time.Second)); err != nil || !ok {
		t.Fatalf("r1 renews unchanged = %v, %v", ok, err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); e.FeedLeaseHolder != "r1" || !e.FeedLeaseExpiresAt.Equal(now.Add(90*time.Second)) {
		t.Fatalf("after renewal lease = %q until %v", e.FeedLeaseHolder, e.FeedLeaseExpiresAt)
	}
	if ok, err := s.WorkspaceExposureClaimFeeds(ctx, "acme", "ex1", "r2", now.Add(60*time.Second), now.Add(3*time.Minute)); err != nil || ok {
		t.Fatalf("r2 claims the renewed lease = %v, %v; want false", ok, err)
	}
	// r1 stopped renewing: at expiry the lease is free, and r2 takes it.
	if ok, err := s.WorkspaceExposureClaimFeeds(ctx, "acme", "ex1", "r2", now.Add(90*time.Second), now.Add(3*time.Minute)); err != nil || !ok {
		t.Fatalf("r2 takes the lapsed lease over = %v, %v", ok, err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); e.FeedLeaseHolder != "r2" || !e.FeedLeaseExpiresAt.Equal(now.Add(3*time.Minute)) {
		t.Fatalf("after takeover lease = %q until %v; want r2", e.FeedLeaseHolder, e.FeedLeaseExpiresAt)
	}
	if ok, err := s.WorkspaceExposureClaimFeeds(ctx, "acme", "ex1", "r1", now.Add(2*time.Minute), now.Add(4*time.Minute)); err != nil || ok {
		t.Fatalf("r1 claims back r2's lease = %v, %v; want false", ok, err)
	}
	// Only the holder releases.
	if err := s.WorkspaceExposureReleaseFeeds(ctx, "acme", "ex1", "r1"); err != nil {
		t.Fatal(err)
	}
	if err := s.WorkspaceExposureReleaseFeeds(ctx, "other", "ex1", "r2"); err != nil {
		t.Fatal(err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); e.FeedLeaseHolder != "r2" {
		t.Fatalf("a non-holder's release cleared the lease: %q", e.FeedLeaseHolder)
	}
	if err := s.WorkspaceExposureReleaseFeeds(ctx, "acme", "ex1", "r2"); err != nil {
		t.Fatal(err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); e.FeedLeaseHolder != "" || e.FeedLeaseExpiresAt != nil {
		t.Fatalf("after release lease = %q until %v; want none", e.FeedLeaseHolder, e.FeedLeaseExpiresAt)
	}
	// Released, it is free at once, well before r2's old expiry.
	if ok, err := s.WorkspaceExposureClaimFeeds(ctx, "acme", "ex1", "r1", now.Add(2*time.Minute), now.Add(4*time.Minute)); err != nil || !ok {
		t.Fatalf("r1 claims the released lease = %v, %v", ok, err)
	}
	if err := s.WorkspaceExposureReleaseFeeds(ctx, "acme", "nope", "r1"); err != nil {
		t.Fatalf("releasing an absent exposure = %v, want nil", err)
	}
}

// There is no feed lease on a page without feeds, nor on a closed page.
func testWorkspaceExposureFeedLeaseNeedsFeedsAndALiveRow(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, nil)
	now := time.Now().UTC()
	if ok, err := s.WorkspaceExposureClaimFeeds(ctx, "acme", "ex1", "r1", now, now.Add(time.Minute)); err != nil || ok {
		t.Fatalf("a claim on a page without feeds = %v, %v; want false", ok, err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); e.FeedLeaseHolder != "" || e.FeedLeaseExpiresAt != nil {
		t.Fatalf("a page without feeds took a lease: %q until %v", e.FeedLeaseHolder, e.FeedLeaseExpiresAt)
	}
	if ok, err := s.WorkspaceExposureSetFeeds(ctx, "acme", "ex1", nil, strp(`[]`)); err != nil || !ok {
		t.Fatalf("set feeds = %v, %v", ok, err)
	}
	if _, err := s.WorkspaceExposureClose(ctx, "acme", "ex1", store.WorkspaceExposureClosedIdle, now); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.WorkspaceExposureClaimFeeds(ctx, "acme", "ex1", "r1", now, now.Add(time.Minute)); err != nil || ok {
		t.Fatalf("a claim on a closed page = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureClaimFeeds(ctx, "acme", "missing", "r1", now, now.Add(time.Minute)); err != nil || ok {
		t.Fatalf("a claim on no page = %v, %v; want false", ok, err)
	}
}

// The feed runner's discovery reads every tenant's live pages with feeds,
// by id, and skips pages without feeds and closed ones.
func testWorkspaceExposureListFedTakesEveryTenantLiveOnly(t *testing.T, s store.Store) {
	ctx := context.Background()
	createWorkspace(t, s, mkWorkspace("ws1", "acme", "run1", "w", "wk1"))
	createWorkspace(t, s, mkWorkspace("ws2", "beta", "run2", "w", "wk1"))
	if l, err := s.WorkspaceExposureListFed(ctx); err != nil || len(l) != 0 {
		t.Fatalf("an empty store lists %d fed, %v", len(l), err)
	}
	feeds := strp(`[{"id":"temp","channel":"c","cursor":0}]`)
	for _, e := range []store.WorkspaceExposure{
		mkExposure("ex_c", "acme", "ws1", 8001),
		mkExposure("ex_a", "beta", "ws2", 8002),
		mkExposure("ex_b", "acme", "ws1", 8003), // no feeds
		mkExposure("ex_d", "beta", "ws2", 8004), // closed
	} {
		if _, err := s.WorkspaceExposureCreate(ctx, e, 8); err != nil {
			t.Fatal(err)
		}
		if e.ID == "ex_b" {
			continue
		}
		if ok, err := s.WorkspaceExposureSetFeeds(ctx, e.TenantID, e.ID, nil, feeds); err != nil || !ok {
			t.Fatalf("set feeds on %s = %v, %v", e.ID, ok, err)
		}
	}
	if _, err := s.WorkspaceExposureClose(ctx, "beta", "ex_d", store.WorkspaceExposureClosedReleased, time.Now()); err != nil {
		t.Fatal(err)
	}
	l, err := s.WorkspaceExposureListFed(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(l) != 2 || l[0].ID != "ex_a" || l[0].TenantID != "beta" || l[1].ID != "ex_c" || l[1].TenantID != "acme" {
		t.Fatalf("fed = %+v; want ex_a (beta) then ex_c (acme)", l)
	}
	if l[0].FluidFeeds == nil || *l[0].FluidFeeds != *feeds {
		t.Fatalf("a fed row does not carry its feeds: %v", l[0].FluidFeeds)
	}
}

// Closing a page drops its feeds and its feed lease in the same write: a
// closed page's feeds stop, and the next discovery does not find it.
func testWorkspaceExposureCloseDropsFeedsAndLease(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, strp(`[{"id":"temp","channel":"c","cursor":3}]`))
	now := time.Now().UTC()
	if ok, err := s.WorkspaceExposureClaimFeeds(ctx, "acme", "ex1", "r1", now, now.Add(time.Hour)); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	if ok, err := s.WorkspaceExposureClose(ctx, "acme", "ex1", store.WorkspaceExposureClosedReleased, now); err != nil || !ok {
		t.Fatalf("close = %v, %v", ok, err)
	}
	e := exposureRow(t, s, "acme", "ex1")
	if e.FluidFeeds != nil || e.FeedLeaseHolder != "" || e.FeedLeaseExpiresAt != nil {
		t.Fatalf("a closed page holds feeds %v, lease %q until %v; want none", e.FluidFeeds, e.FeedLeaseHolder, e.FeedLeaseExpiresAt)
	}
	if l, err := s.WorkspaceExposureListFed(ctx); err != nil || len(l) != 0 {
		t.Fatalf("a closed page is still discovered: %+v, %v", l, err)
	}
}
