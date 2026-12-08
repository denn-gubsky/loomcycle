package fluidfeed

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HR P4: mcp feeds — called as route feeds are fetched (once when
// declared, then each interval while watched), one call at a time per
// server for a surface, and within the replica's places in flight shared
// with route feeds.

// fakeCall answers each call with body, counting calls and the most in
// flight at once per server and overall.
type fakeCall struct {
	mu       sync.Mutex
	body     string
	calls    int
	hold     time.Duration
	inFlight map[string]int
	most     map[string]int
	all, top int
	agents   []string
}

func (f *fakeCall) call(ctx context.Context, exp store.WorkspaceExposure, feed fluid.StoredFeed) ([]byte, error) {
	srv := feed.MCP.Server
	f.mu.Lock()
	if f.inFlight == nil {
		f.inFlight, f.most = map[string]int{}, map[string]int{}
	}
	f.inFlight[srv]++
	f.most[srv] = max(f.most[srv], f.inFlight[srv])
	f.all++
	f.top = max(f.top, f.all)
	f.calls++
	f.agents = append(f.agents, feed.Source.Agent)
	body := f.body
	f.mu.Unlock()
	if f.hold > 0 {
		time.Sleep(f.hold)
	}
	f.mu.Lock()
	f.inFlight[srv]--
	f.all--
	f.mu.Unlock()
	return []byte(body), nil
}

func (f *fakeCall) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func mcpFeedJSON(server, tool string) string {
	return `{"mcp": {"server": "` + server + `", "tool": "` + tool + `", "args": {"flight": "LH1490"}}, "every_s": 60, "pick": "/gate", "into": "/` + tool + `"}`
}

func TestMCPFeed_CalledOnceWhenDeclaredThenOnlyWhileWatched(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "s1", map[string]string{"flight": mcpFeedJSON("flights", "status")})
	fc := &fakeCall{body: `{"gate": "B12"}`}
	r := newRunner(st)
	r.Call = fc.call
	polled := map[string]time.Time{}

	routePass(t, r, st, "s1", polled)
	if fc.count() != 1 || fmt.Sprint(st.data(t, "s1").Values["status"]) != "B12" {
		t.Fatalf("calls = %d, data = %v", fc.count(), st.data(t, "s1").Values)
	}
	if fc.agents[0] != "dash" {
		t.Fatalf("called as agent %q, want the declaring agent", fc.agents[0])
	}
	clock = clock.Add(2 * time.Minute)
	routePass(t, r, st, "s1", polled)
	if fc.count() != 1 {
		t.Fatalf("calls = %d while nobody watched, want 1", fc.count())
	}
	st.setUsed("s1", clock)
	fc.body = `{"gate": "C3"}`
	routePass(t, r, st, "s1", polled)
	if fc.count() != 2 || fmt.Sprint(st.data(t, "s1").Values["status"]) != "C3" {
		t.Fatalf("calls = %d, data = %v", fc.count(), st.data(t, "s1").Values)
	}
}

func TestMCPFeed_OneCallAtATimePerServer(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "s1", map[string]string{
		"a": mcpFeedJSON("flights", "status"),
		"b": mcpFeedJSON("flights", "eta"),
		"c": mcpFeedJSON("flights", "gate"),
		"d": mcpFeedJSON("trains", "status"),
	})
	fc := &fakeCall{body: `{"gate": "B12"}`, hold: 40 * time.Millisecond}
	r := newRunner(st)
	r.Call = fc.call
	routePass(t, r, st, "s1", map[string]time.Time{})
	if fc.count() != 4 {
		t.Fatalf("calls = %d, want 4", fc.count())
	}
	if fc.most["flights"] != 1 {
		t.Fatalf("%d calls to one server in flight at once, want 1", fc.most["flights"])
	}
	if fc.top < 2 {
		t.Fatalf("most in flight = %d: two servers' calls should run side by side", fc.top)
	}
}

func TestMCPFeed_SharesThePlacesInFlightWithRouteFeeds(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "s1", map[string]string{
		"a": mcpFeedJSON("flights", "status"),
		"b": mcpFeedJSON("trains", "status"),
		"c": tempFeed,
	})
	fc := &fakeCall{body: `{"gate": "B12"}`, hold: 30 * time.Millisecond}
	ff := &fakeFetch{body: `{"t": 4}`, hold: 30 * time.Millisecond}
	r := newRunner(st)
	r.Call, r.Fetch, r.MaxCalls = fc.call, ff.fetch, 1
	routePass(t, r, st, "s1", map[string]time.Time{})
	if fc.count() != 2 || ff.count() != 1 {
		t.Fatalf("mcp calls = %d, route requests = %d", fc.count(), ff.count())
	}
	if fc.top > 1 || ff.most.Load() > 1 {
		t.Fatalf("more than the one place in flight was used: mcp %d, route %d", fc.top, ff.most.Load())
	}
}

func TestMCPFeed_NoCallerRecordsAFailure(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "s1", map[string]string{"flight": mcpFeedJSON("flights", "status")})
	r := newRunner(st)
	routePass(t, r, st, "s1", map[string]time.Time{})
	feeds, _ := st.data(t, "s1").Values[fluid.FeedsKey].(map[string]any)
	status, _ := feeds["flight"].(map[string]any)
	if status["ok"] != false || !strings.Contains(fmt.Sprint(status["error"]), "calls no MCP tools") {
		t.Fatalf("status = %v", status)
	}
}

func TestMCPFeed_OtherArgumentsAreAnotherFeed(t *testing.T) {
	a := fluid.StoredFeed{Feed: fluid.Feed{MCP: &fluid.FeedMCP{Server: "s", Tool: "t", Args: []byte(`{"x":1}`)}}}
	b := fluid.StoredFeed{Feed: fluid.Feed{MCP: &fluid.FeedMCP{Server: "s", Tool: "t", Args: []byte(`{"x":2}`)}}}
	if pollKey("f", a) == pollKey("f", b) {
		t.Fatal("a feed declared again with other arguments kept its poll key")
	}
}

func TestMCPFeed_OneServersCallsShareOneDeadlineAndASkipIsNoFailure(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "s1", map[string]string{
		"a": mcpFeedJSON("flights", "status"),
		"b": mcpFeedJSON("flights", "eta"),
		"c": mcpFeedJSON("flights", "gate"),
	})
	fc := &fakeCall{body: `{"gate": "B12"}`, hold: 40 * time.Millisecond}
	r := newRunner(st)
	r.Call, r.FetchTimeout = fc.call, 60*time.Millisecond
	polled := map[string]time.Time{}
	due := routePass(t, r, st, "s1", polled)
	if fc.count() != 2 {
		t.Fatalf("calls = %d: the lane's deadline should leave the third no time", fc.count())
	}
	feeds, _ := st.data(t, "s1").Values[fluid.FeedsKey].(map[string]any)
	if _, wrote := feeds["c"]; wrote {
		t.Fatalf("the feed left no time wrote a status: %v", feeds["c"])
	}
	if f := st.feeds(t, "s1").Feeds["c"]; f.Fails != 0 || f.Started {
		t.Fatalf("the feed left no time was counted: %+v", f)
	}
	if !due.Equal(clock) {
		t.Fatalf("due = %v, want at once (%v)", due, clock)
	}
	// The next pass holds only the feed still due, and makes its call.
	routePass(t, r, st, "s1", polled)
	if fc.count() != 3 || fmt.Sprint(st.data(t, "s1").Values["gate"]) != "B12" {
		t.Fatalf("calls = %d, data = %v", fc.count(), st.data(t, "s1").Values)
	}
}
