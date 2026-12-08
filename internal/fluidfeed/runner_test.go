package fluidfeed

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// fakeStore keeps one tenant's exposures and channel messages in memory,
// with the compare-and-set and lease rules the store contract states.
type fakeStore struct {
	mu        sync.Mutex
	exps      map[string]store.WorkspaceExposure
	msgs      map[string][]store.ChannelMessage // by channel
	loseWrite int                               // the next n feed writes lose their compare-and-set
	onLose    func(*fakeStore)                  // what the winning writer did meanwhile
	writes    int
	peeks     int         // ChannelPeek calls
	claimsAt  []int       // peeks made before each lease claim or renew
	lists     int         // WorkspaceExposureListFed calls
	onList    func(n int) // runs at the nth list, outside the lock
}

func newFakeStore() *fakeStore {
	return &fakeStore{exps: map[string]store.WorkspaceExposure{}, msgs: map[string][]store.ChannelMessage{}}
}

func eq(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (s *fakeStore) WorkspaceExposureListFed(ctx context.Context) ([]store.WorkspaceExposure, error) {
	s.mu.Lock()
	s.lists++
	n, hook := s.lists, s.onList
	s.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.WorkspaceExposure
	for _, e := range s.exps {
		if e.Live() && e.FluidFeeds != nil {
			out = append(out, e)
		}
	}
	return out, nil
}

func (s *fakeStore) WorkspaceExposureGet(ctx context.Context, tenantID, id string) (store.WorkspaceExposure, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.exps[id]
	if !ok || e.TenantID != tenantID {
		return store.WorkspaceExposure{}, &store.ErrNotFound{}
	}
	return e, nil
}

func (s *fakeStore) WorkspaceExposureClaimFeeds(ctx context.Context, tenantID, id, holder string, now, until time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.exps[id]
	if !ok || !e.Live() || e.FluidFeeds == nil {
		return false, nil
	}
	s.claimsAt = append(s.claimsAt, s.peeks)
	free := e.FeedLeaseHolder == "" || e.FeedLeaseExpiresAt == nil || !e.FeedLeaseExpiresAt.After(now)
	if !free && e.FeedLeaseHolder != holder {
		return false, nil
	}
	e.FeedLeaseHolder, e.FeedLeaseExpiresAt = holder, &until
	s.exps[id] = e
	return true, nil
}

func (s *fakeStore) WorkspaceExposureReleaseFeeds(ctx context.Context, tenantID, id, holder string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.exps[id]; ok && e.FeedLeaseHolder == holder {
		e.FeedLeaseHolder, e.FeedLeaseExpiresAt = "", nil
		s.exps[id] = e
	}
	return nil
}

func (s *fakeStore) WorkspaceExposureSetFeedWrite(ctx context.Context, tenantID, id string, dataFrom, dataTo, feedsFrom, feedsTo *string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loseWrite > 0 {
		s.loseWrite--
		if s.onLose != nil {
			s.onLose(s)
		}
		return false, nil
	}
	e, ok := s.exps[id]
	if !ok || !e.Live() || !eq(e.FluidData, dataFrom) || !eq(e.FluidFeeds, feedsFrom) {
		return false, nil
	}
	e.FluidData, e.FluidFeeds = dataTo, feedsTo
	s.exps[id] = e
	s.writes++
	return true, nil
}

func (s *fakeStore) ChannelPeek(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID, fromCursor string, limit int) ([]store.ChannelMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.peeks++
	at, id, oldest, err := store.DecodeChannelCursor(fromCursor)
	if err != nil {
		return nil, err
	}
	var out []store.ChannelMessage
	for _, m := range s.msgs[channel] {
		if m.TenantID != tenantID || m.Scope != scope || m.ScopeID != scopeID {
			continue
		}
		if !oldest && (m.VisibleAt.Before(at) || m.VisibleAt.Equal(at) && m.ID <= id) {
			continue
		}
		out = append(out, m)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

var clock = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

// publish adds a message to channel c of tenant t, scope user u1.
func (s *fakeStore) publish(c, payload string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	clock = clock.Add(time.Millisecond)
	s.msgs[c] = append(s.msgs[c], store.ChannelMessage{
		ID: store.MintChannelMessageID(clock), Channel: c, TenantID: "t", Scope: store.MemoryScopeUser, ScopeID: "u1",
		Payload: json.RawMessage(payload), PublishedAt: clock, VisibleAt: clock,
	})
}

func (s *fakeStore) addSurface(t *testing.T, id string, feeds map[string]string) {
	t.Helper()
	stored := fluid.StoredFeeds{Rev: 1, Feeds: map[string]fluid.StoredFeed{}}
	for name, raw := range feeds {
		parsed, err := fluid.ParseFeeds(json.RawMessage(`{"`+name+`": `+raw+`}`), fluid.FeedOptions{MinIntervalS: fluid.LeastMinIntervalS})
		if err != nil {
			t.Fatal(err)
		}
		f := parsed[name]
		src := fluid.FeedSource{Channel: f.Channel, Scope: "user", ScopeID: "u1"}
		if f.Polls() {
			src = fluid.FeedSource{Route: f.Route}
		}
		if f.MCP != nil {
			src = fluid.FeedSource{Tool: mcp.ToolName(f.MCP.Server, f.MCP.Tool), Agent: "dash"}
		}
		stored.Feeds[name] = fluid.StoredFeed{Feed: f, Source: src}
	}
	text, _ := encode(stored)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.exps[id] = store.WorkspaceExposure{ID: id, TenantID: "t", FluidFeeds: text}
}

func (s *fakeStore) data(t *testing.T, id string) fluid.Data {
	t.Helper()
	s.mu.Lock()
	e := s.exps[id]
	s.mu.Unlock()
	d, err := fluid.ParseData(bytesOf(e.FluidData))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (s *fakeStore) feeds(t *testing.T, id string) fluid.StoredFeeds {
	t.Helper()
	s.mu.Lock()
	e := s.exps[id]
	s.mu.Unlock()
	f, err := fluid.ParseStoredFeeds(bytesOf(e.FluidFeeds))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func newRunner(st *fakeStore) *Runner {
	return &Runner{Store: st, Bus: channels.NewBus(), Holder: "r1", Now: func() time.Time { return clock }}
}

func onePass(t *testing.T, r *Runner, st *fakeStore, id string) bool {
	t.Helper()
	exp, err := st.WorkspaceExposureGet(context.Background(), "t", id)
	if err != nil {
		t.Fatal(err)
	}
	more, err := r.pass(context.Background(), exp, nil)
	if err != nil {
		t.Fatal(err)
	}
	return more
}

func TestPass_ReplaysTheNewestRetainedMessageAtStart(t *testing.T) {
	st := newFakeStore()
	st.publish("scores", `{"home": 0, "away": 0}`)
	st.publish("scores", `{"home": 1, "away": 0}`)
	st.addSurface(t, "e1", map[string]string{"match": `{"channel": "scores", "pick": {"home": "/home", "away": "/away"}, "into": "/match"}`})
	onePass(t, newRunner(st), st, "e1")
	if got := jsonOf(st.data(t, "e1").Values["match"]); got != `{"away":0,"home":1}` {
		t.Fatalf("match = %s", got)
	}
	f := st.feeds(t, "e1").Feeds["match"]
	if !f.Started || f.Cursor == "" {
		t.Fatalf("feed = %+v", f)
	}
}

func TestPass_WithoutReplaySkipsWhatTheChannelHeldAndAppliesTheNext(t *testing.T) {
	st := newFakeStore()
	st.publish("scores", `{"home": 5}`)
	st.addSurface(t, "e1", map[string]string{"m": `{"channel": "scores", "pick": "/home", "into": "/home", "replay": false}`})
	r := newRunner(st)
	onePass(t, r, st, "e1")
	if v := st.data(t, "e1").Values["home"]; v != nil {
		t.Fatalf("home = %v, want nothing before a new message", v)
	}
	st.publish("scores", `{"home": 6}`)
	onePass(t, r, st, "e1")
	if got := jsonOf(st.data(t, "e1").Values["home"]); got != `6` {
		t.Fatalf("home = %s, want 6", got)
	}
}

func TestPass_WithoutReplayOnAnEmptyChannelAppliesTheFirstMessage(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "e1", map[string]string{"m": `{"channel": "scores", "pick": "/home", "into": "/home", "replay": false}`})
	r := newRunner(st)
	onePass(t, r, st, "e1")
	if !st.feeds(t, "e1").Feeds["m"].Started {
		t.Fatal("the feed was not marked started")
	}
	st.publish("scores", `{"home": 1}`)
	onePass(t, r, st, "e1")
	if got := jsonOf(st.data(t, "e1").Values["home"]); got != `1` {
		t.Fatalf("home = %s, want 1", got)
	}
}

func TestPass_ABurstCoalescesToTheNewestAndAppendsOnce(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "e1", map[string]string{"m": `{"channel": "c", "pick": "/v", "into": "/v", "append": {"from": "/v", "into": "/series"}}`})
	r := newRunner(st)
	onePass(t, r, st, "e1")
	for i := 1; i <= 3; i++ {
		st.publish("c", fmt.Sprintf(`{"v": %d}`, i))
	}
	onePass(t, r, st, "e1")
	d := st.data(t, "e1")
	if got := jsonOf(d.Values["v"]); got != `3` {
		t.Fatalf("v = %s", got)
	}
	if series := d.Values["series"].([]any); len(series) != 1 {
		t.Fatalf("series = %v, want one point for the one message applied", series)
	}
}

func TestPass_NothingNewWritesNothing(t *testing.T) {
	st := newFakeStore()
	st.publish("c", `{"v": 1}`)
	st.addSurface(t, "e1", map[string]string{"m": `{"channel": "c", "pick": "/v", "into": "/v"}`})
	r := newRunner(st)
	onePass(t, r, st, "e1")
	before := st.writes
	onePass(t, r, st, "e1")
	if st.writes != before {
		t.Fatalf("a pass with nothing new wrote (%d writes, was %d)", st.writes, before)
	}
}

func TestPass_ALostWriteKeepsTheWinnersValues(t *testing.T) {
	st := newFakeStore()
	st.publish("c", `{"v": 1}`)
	st.addSurface(t, "e1", map[string]string{"m": `{"channel": "c", "pick": "/v", "into": "/v"}`})
	st.loseWrite = 1
	st.onLose = func(s *fakeStore) {
		// The agent's op=data won the race.
		e := s.exps["e1"]
		d, _ := fluid.NewData(json.RawMessage(`{"title": "agent"}`), fluid.DataOptions{})
		e.FluidData, _ = encode(d)
		s.exps["e1"] = e
	}
	onePass(t, newRunner(st), st, "e1")
	d := st.data(t, "e1")
	if d.Values["title"] != "agent" || jsonOf(d.Values["v"]) != `1` {
		t.Fatalf("values = %v", d.Values)
	}
}

func TestPass_FiveFailuresInARowSendOneNote(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "e1", map[string]string{"m": `{"channel": "c", "pick": "/v", "into": "/v"}`})
	r := newRunner(st)
	var notes []string
	r.Note = func(ctx context.Context, exp store.WorkspaceExposure, feed, line string) error {
		notes = append(notes, feed+": "+line)
		return nil
	}
	onePass(t, r, st, "e1")
	for i := 0; i < 7; i++ {
		st.publish("c", `{"other": 1}`)
		onePass(t, r, st, "e1")
	}
	if len(notes) != 1 || notes[0] != "m: the message has nothing at /v" {
		t.Fatalf("notes = %q", notes)
	}
	st.publish("c", `{"v": 2}`)
	onePass(t, r, st, "e1")
	if f := st.feeds(t, "e1").Feeds["m"]; f.Fails != 0 || f.Noted {
		t.Fatalf("a success did not reset the run: %+v", f)
	}
	status := st.data(t, "e1").Values[fluid.FeedsKey].(map[string]any)["m"].(map[string]any)
	if status["ok"] != true {
		t.Fatalf("status = %v", status)
	}
}

func TestPass_AReadPastItsBoundReportsMore(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "e1", map[string]string{"m": `{"channel": "c", "pick": "/v", "into": "/v"}`})
	r := newRunner(st)
	onePass(t, r, st, "e1")
	for i := 0; i < pageSize*maxPages+1; i++ {
		st.publish("c", fmt.Sprintf(`{"v": %d}`, i))
	}
	if !onePass(t, r, st, "e1") {
		t.Fatal("the pass did not report more")
	}
	if onePass(t, r, st, "e1") {
		t.Fatal("the second pass reported more")
	}
	if got := jsonOf(st.data(t, "e1").Values["v"]); got != fmt.Sprint(pageSize*maxPages) {
		t.Fatalf("v = %s", got)
	}
}

// A feed first read with more backlog than one pass may read skips all of
// it: no message of the backlog reaches the data, and the next message does.
func TestPass_WithoutReplayABacklogPastOnePassIsSkippedWhole(t *testing.T) {
	st := newFakeStore()
	for i := 0; i < 2*pageSize*maxPages+5; i++ {
		st.publish("c", fmt.Sprintf(`{"v": %d}`, i))
	}
	st.addSurface(t, "e1", map[string]string{"m": `{"channel": "c", "pick": "/v", "into": "/v", "replay": false}`})
	r := newRunner(st)
	for i := 0; onePass(t, r, st, "e1"); i++ {
		if i > 5 {
			t.Fatal("the backlog never drained")
		}
	}
	if v, ok := st.data(t, "e1").Values["v"]; ok {
		t.Fatalf("a backlog message reached the data: v = %s", jsonOf(v))
	}
	if !st.feeds(t, "e1").Feeds["m"].Started {
		t.Fatal("the feed is not started after its backlog")
	}
	st.publish("c", `{"v": -1}`)
	onePass(t, r, st, "e1")
	if got := jsonOf(st.data(t, "e1").Values["v"]); got != "-1" {
		t.Fatalf("v = %s, want the message after the backlog", got)
	}
}

// A replaying feed first read with a backlog of exactly what one pass reads
// still replays the newest message, though the pass that reaches the end
// reads nothing new.
func TestPass_ReplayOfABacklogOfExactlyOnePassAppliesTheNewest(t *testing.T) {
	st := newFakeStore()
	last := pageSize*maxPages - 1
	for i := 0; i <= last; i++ {
		st.publish("c", fmt.Sprintf(`{"v": %d}`, i))
	}
	st.addSurface(t, "e1", map[string]string{"m": `{"channel": "c", "pick": "/v", "into": "/v"}`})
	r := newRunner(st)
	for i := 0; onePass(t, r, st, "e1"); i++ {
		if i > 5 {
			t.Fatal("the backlog never drained")
		}
	}
	if got := jsonOf(st.data(t, "e1").Values["v"]); got != fmt.Sprint(last) {
		t.Fatalf("v = %s, want %d", got, last)
	}
}

// A surface draining a backlog over several passes keeps renewing its
// lease: a drain longer than the lease must not let another replica in.
func TestSurface_RenewsTheLeaseWhileABacklogDrains(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "e1", map[string]string{"m": `{"channel": "c", "pick": "/v", "into": "/v"}`})
	r := &Runner{Store: st, Bus: channels.NewBus(), Holder: "r1", Renew: time.Millisecond, MinGap: 3 * time.Millisecond, Poll: time.Hour}
	onePass(t, r, st, "e1")
	total := 4*pageSize*maxPages + 1
	for i := 0; i < total; i++ {
		st.publish("c", fmt.Sprintf(`{"v": %d}`, i))
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.surface(ctx, "t", "e1"); close(done) }()
	waitFor(t, "the drain", func() bool { return jsonOf(st.data(t, "e1").Values["v"]) == fmt.Sprint(total-1) })
	st.mu.Lock()
	drained, claims := st.peeks, append([]int(nil), st.claimsAt...)
	st.mu.Unlock()
	cancel()
	<-done
	for _, at := range claims {
		if at > 0 && at < drained {
			return
		}
	}
	t.Fatalf("no renew while the backlog drained (renews after peeks %v, drained at %d)", claims, drained)
}

// A panic in the scan unwinds Run rather than hanging it on the surfaces it
// runs, so the supervisor can start the runner again.
func TestRun_APanicInTheScanEndsRun(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "e1", map[string]string{"m": `{"channel": "c", "pick": "/v", "into": "/v"}`})
	st.onList = func(n int) {
		if n == 2 {
			panic("scan fault")
		}
	}
	r := &Runner{Store: st, Bus: channels.NewBus(), Holder: "r1", Scan: 20 * time.Millisecond, Poll: time.Hour}
	done := make(chan any)
	go func() {
		defer func() { done <- recover() }()
		r.Run(context.Background())
	}()
	select {
	case p := <-done:
		if p != "scan fault" {
			t.Fatalf("recovered %v", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run hung after a panic in its scan")
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRun_AppliesAPublishedMessageAndReleasesWhenTheSurfaceCloses(t *testing.T) {
	st := newFakeStore()
	st.addSurface(t, "e1", map[string]string{"m": `{"channel": "c", "pick": "/v", "into": "/v"}`})
	bus := channels.NewBus()
	r := &Runner{Store: st, Bus: bus, Holder: "r1", Scan: 20 * time.Millisecond, MinGap: time.Millisecond, Poll: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()

	waitFor(t, "the lease", func() bool {
		e, _ := st.WorkspaceExposureGet(ctx, "t", "e1")
		return e.FeedLeaseHolder == "r1" && st.feeds(t, "e1").Feeds["m"].Started
	})
	st.publish("c", `{"v": 42}`)
	bus.Notify("c")
	waitFor(t, "the value", func() bool { return jsonOf(st.data(t, "e1").Values["v"]) == `42` })

	st.mu.Lock()
	e := st.exps["e1"]
	closed := clock
	e.ClosedAt, e.FluidFeeds = &closed, nil
	st.exps["e1"] = e
	st.mu.Unlock()
	bus.Notify(ChangedKey("e1"))
	waitFor(t, "the release", func() bool {
		e, _ := st.WorkspaceExposureGet(ctx, "t", "e1")
		return e.FeedLeaseHolder == ""
	})
	cancel()
	<-done
}

func TestRun_LeavesASurfaceAnotherReplicaHolds(t *testing.T) {
	st := newFakeStore()
	st.publish("c", `{"v": 1}`)
	st.addSurface(t, "e1", map[string]string{"m": `{"channel": "c", "pick": "/v", "into": "/v"}`})
	until := time.Now().Add(time.Hour)
	st.mu.Lock()
	e := st.exps["e1"]
	e.FeedLeaseHolder, e.FeedLeaseExpiresAt = "r2", &until
	st.exps["e1"] = e
	st.mu.Unlock()
	r := &Runner{Store: st, Bus: channels.NewBus(), Holder: "r1"}
	r.running = map[string]context.CancelFunc{}
	r.scanOnce(context.Background())
	r.wg.Wait()
	if st.data(t, "e1").Values["v"] != nil || st.writes != 0 {
		t.Fatal("a replica without the lease ran the surface's feeds")
	}
}
