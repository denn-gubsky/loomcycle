package snapshot

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func pageBounds() *SurfacePageBounds {
	return &SurfacePageBounds{MinIdleTimeoutS: 60, MaxIdleTimeoutS: 3600}
}

// A restored page's idle timeout is held to this host's range: one outside
// it (a huge value, a negative one) restores as the operator's default,
// one inside it is kept.
func TestSnapshotSurface_IdleTimeoutHeldToTheHostBound(t *testing.T) {
	for name, tc := range map[string]struct {
		in   int
		kept bool
	}{
		"huge":     {in: 1 << 30},
		"negative": {in: -5},
		"inside":   {in: 600, kept: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dst, row := forgedTarget(t)
			sec := forgedEntry()
			v := tc.in
			sec.IdleTimeoutS = &v
			var res RestoreResult
			restoreParkedSurface(ctx, dst, row, sec, RestoreOptions{SurfacePages: pageBounds()}, "ws", &res)
			e, err := dst.WorkspaceExposureGet(ctx, "acme", forgedID)
			if err != nil {
				t.Fatalf("not restored: %v (warnings %v)", err, res.Warnings)
			}
			switch {
			case tc.kept && (e.IdleTimeoutS == nil || *e.IdleTimeoutS != tc.in):
				t.Fatalf("idle_timeout_s = %v; want %d kept", e.IdleTimeoutS, tc.in)
			case !tc.kept && e.IdleTimeoutS != nil:
				t.Fatalf("idle_timeout_s = %d; want the operator's default (nil)", *e.IdleTimeoutS)
			case !tc.kept && len(res.Warnings) == 0:
				t.Fatal("a dropped idle timeout raised no warning")
			}
		})
	}
}

// parkWatch records whether a restore wrote feeds on a row not yet parked.
type parkWatch struct {
	store.Store
	unparked bool
}

func (w *parkWatch) WorkspaceExposureSetFeeds(ctx context.Context, tenantID, id string, from, to *string) (bool, error) {
	if e, err := w.Store.WorkspaceExposureGet(ctx, tenantID, id); err == nil && to != nil && !e.Parked() {
		w.unparked = true
	}
	return w.Store.WorkspaceExposureSetFeeds(ctx, tenantID, id, from, to)
}

const forgedFeeds = `{"rev":3,"feeds":{"temp":{"channel":"weather","pick":"/t","into":"/t",` +
	`"source":{"channel":"_ws/ws_other/secret","scope":"user","scope_id":"bob"},"cursor":"m_999","started":true,"fails":7,"noted":true}}}`

// A restored surface's feeds are written only once its row is parked, never
// on a live row a run id holds, and are rebuilt from their declarations:
// the snapshot's resolved source, cursor and failure state are never kept.
func TestSnapshotSurface_FeedsRebuiltAndWrittenOnlyParked(t *testing.T) {
	ctx := context.Background()
	dst, row := forgedTarget(t)
	w := &parkWatch{Store: dst}
	sec := forgedEntry()
	feeds := forgedFeeds
	sec.Feeds = &feeds
	var res RestoreResult
	restoreParkedSurface(ctx, w, row, sec, RestoreOptions{SurfacePages: pageBounds()}, "ws", &res)
	if w.unparked {
		t.Fatal("the feeds were written on the row before it was parked")
	}
	e, err := dst.WorkspaceExposureGet(ctx, "acme", forgedID)
	if err != nil || e.FluidFeeds == nil {
		t.Fatalf("restored = %+v, %v (warnings %v); want the feed kept", e, err, res.Warnings)
	}
	got, err := fluid.ParseStoredFeeds([]byte(*e.FluidFeeds))
	if err != nil {
		t.Fatal(err)
	}
	f, ok := got.Feeds["temp"]
	if !ok || f.Channel != "weather" {
		t.Fatalf("feeds = %+v; want temp's declaration kept", got.Feeds)
	}
	if f.Source != (fluid.FeedSource{}) || f.Cursor != "" || f.Started || f.Fails != 0 || f.Noted {
		t.Fatalf("feed temp = %+v; want no source, cursor or failure state from the snapshot", f)
	}
}
