package fluidfeed

import (
	"context"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IH D30: a parked surface's feeds never run, at the runner too. The
// store lists no parked surface and refuses its lease; this fake does
// neither, so only the runner's own check stands between a parked row with
// feeds and a read of its source: no peek, no write, the lease let go.
func TestSurfaceFeeds_NeverRunWhileParked(t *testing.T) {
	st := newFakeStore()
	st.publish("c", `{"v": 1}`)
	st.addSurface(t, "e1", map[string]string{"m": `{"channel": "c", "pick": "/v", "into": "/v", "replay": true}`})
	st.mu.Lock()
	e := st.exps["e1"]
	e.OwnerState = store.WorkspaceExposureOwnerParked
	st.exps["e1"] = e
	st.mu.Unlock()
	if !e.Parked() {
		t.Fatal("the fixture's surface is not parked")
	}
	r := &Runner{Store: st, Bus: channels.NewBus(), Holder: "r1"}
	r.running = map[string]context.CancelFunc{}
	// Bounded, so a loop that ran the feed ends and is reported rather
	// than hanging the test.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	r.scanOnce(ctx)
	r.wg.Wait()
	st.mu.Lock()
	peeks, writes := st.peeks, st.writes
	got := st.exps["e1"]
	st.mu.Unlock()
	if peeks != 0 || writes != 0 || st.data(t, "e1").Values["v"] != nil {
		t.Fatalf("a parked surface's feed ran: %d reads, %d writes", peeks, writes)
	}
	if got.FeedLeaseHolder != "" {
		t.Fatalf("the runner kept a parked surface's lease (%q)", got.FeedLeaseHolder)
	}
}
