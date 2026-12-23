package fluidfeed

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IR §4.10: document and sql feeds are read as route feeds are fetched,
// once when declared and then each interval while watched.
func TestStoreFeeds_ReadOnceWhenDeclaredThenOnlyWhileWatched(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "s1", map[string]string{
		"note": `{"document":{"scope":"user","chunk_id":"c1"},"every_s":60,"pick":"/body","into":"/note"}`,
		"rows": `{"sql":{"scope":"user","query":"SELECT 1 AS a"},"every_s":60,"pick":"/rows","into":"/rows"}`,
	})
	r := newRunner(st)
	var mu sync.Mutex
	reads := 0
	body := "one"
	r.Read = func(_ context.Context, _ store.WorkspaceExposure, f fluid.StoredFeed) ([]byte, error) {
		mu.Lock()
		reads++
		mu.Unlock()
		if f.Document != nil {
			return []byte(`{"body":"` + body + `"}`), nil
		}
		return []byte(`{"rows":[{"a":"` + body + `"}]}`), nil
	}
	polled := map[string]time.Time{}
	check := func(n int, want string) {
		t.Helper()
		if v := st.data(t, "s1").Values; reads != n || fmt.Sprintf("%v %v", v["note"], v["rows"]) != want {
			t.Fatalf("reads = %d, data = %v; want %d, %s", reads, v, n, want)
		}
	}
	routePass(t, r, st, "s1", polled)
	check(2, "one [map[a:one]]")
	body = "two"
	clock = clock.Add(2 * time.Minute)
	routePass(t, r, st, "s1", polled)
	check(2, "one [map[a:one]]")
	st.setUsed("s1", clock)
	routePass(t, r, st, "s1", polled)
	check(4, "two [map[a:two]]")
}
