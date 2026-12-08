package fluidfeed

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HR P3: route feeds — fetched once when declared, then every interval
// only while someone watches the surface, outside the compare-and-set, and
// bounded in flight per replica.

// fakeFetch answers each request with body, or err when set, counting the
// requests and the most in flight at once.
type fakeFetch struct {
	mu       sync.Mutex
	body     string
	err      error
	calls    int
	paths    []string
	hold     time.Duration
	inFlight atomic.Int32
	most     atomic.Int32
}

func (f *fakeFetch) fetch(ctx context.Context, exp store.WorkspaceExposure, route, path string) ([]byte, error) {
	n := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for {
		m := f.most.Load()
		if n <= m || f.most.CompareAndSwap(m, n) {
			break
		}
	}
	if f.hold > 0 {
		time.Sleep(f.hold)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.paths = append(f.paths, route+"/"+path)
	if f.err != nil {
		return nil, f.err
	}
	return []byte(f.body), nil
}

func (f *fakeFetch) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

const tempFeed = `{"route": "weather", "path": "v1/now", "every_s": 60, "pick": "/t", "into": "/temp"}`

func (s *fakeStore) setUsed(id string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.exps[id]
	e.LastUsedAt = at
	s.exps[id] = e
}

// routePass is one turn of the surface loop: fetch what is due, then apply.
func routePass(t *testing.T, r *Runner, st *fakeStore, id string, polled map[string]time.Time) time.Time {
	t.Helper()
	exp, err := st.WorkspaceExposureGet(context.Background(), "t", id)
	if err != nil {
		t.Fatal(err)
	}
	feeds := st.feeds(t, id)
	fetched, due := r.fetchDue(context.Background(), exp, feeds, polled)
	if _, err := r.pass(context.Background(), exp, fetched); err != nil {
		t.Fatal(err)
	}
	return due
}

func TestRouteFeed_FetchedOnceWhenDeclaredThenOnlyWhileWatched(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "s1", map[string]string{"temp": tempFeed})
	ff := &fakeFetch{body: `{"t": 4}`}
	r := newRunner(st)
	r.Fetch = ff.fetch
	polled := map[string]time.Time{}

	// Nobody watching: fetched once, so the first view has data.
	due := routePass(t, r, st, "s1", polled)
	if ff.count() != 1 || fmt.Sprint(st.data(t, "s1").Values["temp"]) != "4" || !st.feeds(t, "s1").Feeds["temp"].Started {
		t.Fatalf("calls = %d, data = %v", ff.count(), st.data(t, "s1").Values)
	}
	if want := clock.Add(DefaultWatchCheck); !due.Equal(want) {
		t.Fatalf("due = %v, want a look again at %v", due, want)
	}
	// Still nobody, even past the interval and on a replica taking over.
	clock = clock.Add(2 * time.Minute)
	routePass(t, r, st, "s1", polled)
	routePass(t, r, st, "s1", map[string]time.Time{})
	if ff.count() != 1 {
		t.Fatalf("calls = %d while nobody watched, want 1", ff.count())
	}

	// Watched: fetched at once, then not again before the interval.
	st.setUsed("s1", clock)
	ff.body = `{"t": 5}`
	due = routePass(t, r, st, "s1", polled)
	if ff.count() != 2 || fmt.Sprint(st.data(t, "s1").Values["temp"]) != "5" {
		t.Fatalf("calls = %d, data = %v", ff.count(), st.data(t, "s1").Values)
	}
	if want := clock.Add(time.Minute); !due.Equal(want) {
		t.Fatalf("due = %v, want %v", due, want)
	}
	clock = clock.Add(30 * time.Second)
	routePass(t, r, st, "s1", polled)
	if ff.count() != 2 {
		t.Fatalf("calls = %d before the interval passed", ff.count())
	}
	clock = clock.Add(30 * time.Second)
	routePass(t, r, st, "s1", polled)
	if ff.count() != 3 {
		t.Fatalf("calls = %d once the interval passed, want 3", ff.count())
	}
	// The page closed: past the watch window, polling stops.
	clock = clock.Add(DefaultWatchWindow + time.Minute)
	routePass(t, r, st, "s1", polled)
	if ff.count() != 3 {
		t.Fatalf("calls = %d after the page closed", ff.count())
	}
	if got := ff.paths[0]; got != "weather/v1/now" {
		t.Fatalf("path = %q", got)
	}
}

func TestRouteFeed_FailuresAreStatusAndOneNoteAfterFive(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "s1", map[string]string{"temp": tempFeed})
	st.setUsed("s1", clock)
	ff := &fakeFetch{body: `{"t": 4}`}
	r := newRunner(st)
	r.Fetch = ff.fetch
	var notes []string
	r.Note = func(ctx context.Context, exp store.WorkspaceExposure, feed, line string) error {
		notes = append(notes, feed+": "+line)
		return nil
	}
	polled := map[string]time.Time{}
	routePass(t, r, st, "s1", polled)

	ff.err = errors.New("upstream answered 503")
	for i := 0; i < FailuresBeforeNote+2; i++ {
		clock = clock.Add(time.Minute)
		st.setUsed("s1", clock)
		routePass(t, r, st, "s1", polled)
	}
	d := st.data(t, "s1")
	status := d.Values["_feeds"].(map[string]any)["temp"].(map[string]any)
	if status["ok"] != false || status["error"] != "upstream answered 503" || status["last_ok"] == nil || fmt.Sprint(status["stale_after_s"]) != "180" {
		t.Fatalf("status = %v", status)
	}
	if fmt.Sprint(d.Values["temp"]) != "4" {
		t.Fatalf("temp = %v, want the last value kept", d.Values["temp"])
	}
	if len(notes) != 1 || notes[0] != "temp: upstream answered 503" {
		t.Fatalf("notes = %v, want one", notes)
	}
	ff.err = nil
	clock = clock.Add(time.Minute)
	st.setUsed("s1", clock)
	routePass(t, r, st, "s1", polled)
	if f := st.feeds(t, "s1").Feeds["temp"]; f.Fails != 0 || f.Noted {
		t.Fatalf("after a success: fails %d noted %v", f.Fails, f.Noted)
	}
}

// An answer fetched for a feed declared again since with another path is
// not written under the new declaration; the new one is fetched itself.
func TestRouteFeed_AnAnswerIsAppliedOnlyToTheFeedItWasFetchedFor(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "s1", map[string]string{"temp": tempFeed})
	ff := &fakeFetch{body: `{"t": 4}`}
	r := newRunner(st)
	r.Fetch = ff.fetch
	exp, _ := st.WorkspaceExposureGet(context.Background(), "t", "s1")
	fetched, _ := r.fetchDue(context.Background(), exp, st.feeds(t, "s1"), map[string]time.Time{})

	st.addSurface(t, "s1", map[string]string{"temp": `{"route": "weather", "path": "v1/other", "every_s": 60, "pick": "/t", "into": "/temp"}`})
	exp, _ = st.WorkspaceExposureGet(context.Background(), "t", "s1")
	if _, err := r.pass(context.Background(), exp, fetched); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.data(t, "s1").Values["temp"]; ok || st.feeds(t, "s1").Feeds["temp"].Started {
		t.Fatalf("the old path's answer was written: %v", st.data(t, "s1").Values)
	}
}

// A write that loses to another writer applies the same answer again; it
// never sends the request again.
func TestRouteFeed_ALostWriteIsAppliedAgainNotFetchedAgain(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "s1", map[string]string{"temp": tempFeed})
	st.loseWrite = 2
	ff := &fakeFetch{body: `{"t": 4}`}
	r := newRunner(st)
	r.Fetch = ff.fetch
	routePass(t, r, st, "s1", map[string]time.Time{})
	if ff.count() != 1 || fmt.Sprint(st.data(t, "s1").Values["temp"]) != "4" {
		t.Fatalf("calls = %d, data = %v", ff.count(), st.data(t, "s1").Values)
	}
}

func TestRouteFeed_RequestsInFlightAreBoundedPerReplica(t *testing.T) {
	st := newFakeStore()
	feeds := map[string]string{}
	for i := 0; i < 4; i++ {
		feeds[fmt.Sprintf("f%d", i)] = fmt.Sprintf(`{"route": "weather", "path": "v%d", "every_s": 60, "pick": "/t", "into": "/t%d"}`, i, i)
	}
	st.addSurface(t, "s1", feeds)
	ff := &fakeFetch{body: `{"t": 1}`, hold: 30 * time.Millisecond}
	r := newRunner(st)
	r.Fetch = ff.fetch
	r.MaxCalls = 2
	routePass(t, r, st, "s1", map[string]time.Time{})
	if ff.count() != 4 || ff.most.Load() != 2 {
		t.Fatalf("calls = %d, most in flight = %d, want 4 and 2", ff.count(), ff.most.Load())
	}
}

func TestRouteFeed_WithoutAFetcherTheFeedSaysSo(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "s1", map[string]string{"temp": tempFeed})
	r := newRunner(st)
	routePass(t, r, st, "s1", map[string]time.Time{})
	status := st.data(t, "s1").Values["_feeds"].(map[string]any)["temp"].(map[string]any)
	if status["error"] != "this runtime fetches no route feeds" {
		t.Fatalf("status = %v", status)
	}
}

// The surface loop polls a watched surface's route feed every interval.
func TestRun_PollsAWatchedRouteFeedEveryInterval(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "s1", map[string]string{"temp": `{"route": "weather", "every_s": 2, "pick": "/t", "into": "/temp"}`})
	st.setUsed("s1", time.Now())
	ff := &fakeFetch{body: `{"t": 4}`}
	r := newRunner(st)
	r.Now = nil
	r.Fetch = ff.fetch
	r.Scan = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for ff.count() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	if n := ff.count(); n < 2 {
		t.Fatalf("calls = %d, want at least 2 (one at once, one an interval later)", n)
	}
}
