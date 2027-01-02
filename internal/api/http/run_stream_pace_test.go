package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runstate"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// tailReadsStore counts what a tail costs the store.
type tailReadsStore struct {
	store.Store
	events, rows atomic.Int64
	down         atomic.Bool // run rows cannot be read
}

func (s *tailReadsStore) GetRunEventsSince(ctx context.Context, runID string, after int64, limit int) ([]store.Event, error) {
	s.events.Add(1)
	return s.Store.GetRunEventsSince(ctx, runID, after, limit)
}

func (s *tailReadsStore) GetRun(ctx context.Context, runID string) (store.Run, error) {
	s.rows.Add(1)
	if s.down.Load() {
		return store.Run{}, errors.New("store down")
	}
	return s.Store.GetRun(ctx, runID)
}

// tailFixture is a server with bearer auth, bob's token and a run of bob's
// that is parked, waiting for his next message.
type tailFixture struct {
	srv   *Server
	st    store.Store
	reads *tailReadsStore
	run   store.Run
}

func newTailFixture(t *testing.T) *tailFixture {
	t.Helper()
	srv, st := tokenAuthServer(t, "legacy-secret")
	reads := &tailReadsStore{Store: st}
	srv.store = wrapStore(reads)
	ctx := context.Background()
	if _, err := st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{
		DefID: "def_bob", Name: "bob", TenantID: "tnt", Subject: "bob",
		TokenHash:     auth.HashToken(testTokenPepper, "bob-token"),
		AllowedScopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead},
	}); err != nil {
		t.Fatal(err)
	}
	sess, err := st.CreateSession(ctx, "tnt", "default", "bob")
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_tail", TenantID: "tnt", UserID: "bob"})
	if err != nil {
		t.Fatal(err)
	}
	f := &tailFixture{srv: srv, st: st, reads: reads, run: run}
	f.emit(t, srv.store, providers.Event{Type: providers.EventText, Text: "hello"})
	f.emit(t, srv.store, providers.Event{Type: providers.EventAwaitingInput})
	return f
}

func (f *tailFixture) emit(t *testing.T, st store.Store, ev providers.Event) {
	t.Helper()
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(context.Background(), f.run.ID, string(ev.Type), b); err != nil {
		t.Fatal(err)
	}
}

// tail is one open run stream: its frames, and done once it has ended.
type tail struct {
	frames chan providers.Event
	done   chan struct{}
}

func (tl *tail) next(t *testing.T) providers.Event {
	t.Helper()
	select {
	case ev := <-tl.frames:
		return ev
	case <-tl.done:
		t.Fatal("the stream ended")
	case <-time.After(15 * time.Second):
		t.Fatal("no frame in 15 s")
	}
	return providers.Event{}
}

// open tails the run through the real auth middleware, as GET
// /v1/runs/{run_id}/stream does, presenting bearer when set.
func (f *tailFixture) open(t *testing.T, bearer string, tm runTailTiming) *tail {
	t.Helper()
	tl := &tail{frames: make(chan providers.Event, 64), done: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest(http.MethodGet, "/v1/runs/"+f.run.ID+"/stream", nil).WithContext(ctx)
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	h := f.srv.authMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_ = f.srv.tailRunEvents(f.srv.withRunStreamReauth(r), f.run.ID, 0, func(ev providers.Event) error {
			tl.frames <- ev
			return nil
		}, tm)
	}))
	go func() {
		defer close(tl.done)
		h.ServeHTTP(httptest.NewRecorder(), r)
	}()
	t.Cleanup(func() { cancel(); <-tl.done })
	return tl
}

// quickTail is a tail's timing with real, short waits and the clock a test
// moves by hand, so only the access window depends on the test.
func quickTail(clock *feedClock) runTailTiming {
	tm := defaultRunTailTiming()
	tm.base, tm.max, tm.now = 5*time.Millisecond, 20*time.Millisecond, clock.Now
	return tm
}

// A viewer of a run that waits for a person stops asking the store four times
// a second: over 4 s it used to make some 16 passes of two reads each. This
// goes through the production timing, on a clock that takes no time.
func TestStreamRunEvents_AParkedRunIsPolledLessAndLess(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		f := newTailFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		if err := f.srv.streamRunEvents(ctx, f.run.ID, 0, func(providers.Event) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if n := f.reads.events.Load() + f.reads.rows.Load(); n > 14 {
			t.Errorf("one viewer of a parked run made %d store reads in 4 s, want at most 14", n)
		}
	})
}

// An event after a long idle reaches a viewer on the replica that wrote it at
// once, not at the end of a backed-off interval.
func TestStreamRunEvents_AWriteOnThisReplicaWakesAnIdleViewer(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		f := newTailFixture(t)
		tm := defaultRunTailTiming()
		tm.base, tm.max = 10*time.Millisecond, 30*time.Second
		tl := f.open(t, "bob-token", tm)
		tl.next(t)
		tl.next(t)
		// Doubling from 10 ms, the wait that began at about 1.26 s lasts 1.28 s.
		time.Sleep(1500 * time.Millisecond)

		wrote := time.Now()
		f.emit(t, f.srv.store, providers.Event{Type: providers.EventText, Text: "again"})
		if ev := tl.next(t); ev.Text != "again" {
			t.Fatalf("frame = %+v, want the new text", ev)
		}
		if took := time.Since(wrote); os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" && took > 500*time.Millisecond {
			t.Errorf("the event took %s to reach an idle viewer on the same replica", took)
		}
	})
}

// A token retired while its stream is open ends the stream at the next
// re-check. The run is parked, so nothing else would ever end it.
func TestRunStream_ARevokedTokenEndsTheStream(t *testing.T) {
	f := newTailFixture(t)
	clock := &feedClock{now: time.Now()}
	tl := f.open(t, "bob-token", quickTail(clock))
	tl.next(t)
	tl.next(t)
	if err := f.st.OperatorTokenDefSetRetiredAt(context.Background(), "def_bob", time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	clock.Add(time.Minute)
	select {
	case <-tl.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the stream of a retired token stayed open")
	}
}

// A credential that still holds keeps its stream across re-checks, as do the
// legacy token and open mode (no credential at all).
func TestRunStream_AValidCallerKeepsItsStream(t *testing.T) {
	for name, bearer := range map[string]string{"minted token": "bob-token", "legacy token": "legacy-secret", "open mode": ""} {
		t.Run(name, func(t *testing.T) {
			f := newTailFixture(t)
			if bearer == "" {
				if err := f.st.OperatorTokenDefSetRetiredAt(context.Background(), "def_bob", time.Now().Add(-time.Hour)); err != nil {
					t.Fatal(err)
				}
				f.srv.cfg().Env.AuthToken = ""
			}
			clock := &feedClock{now: time.Now()}
			tl := f.open(t, bearer, quickTail(clock))
			tl.next(t)
			tl.next(t)
			for range 3 {
				clock.Add(time.Minute)
				f.emit(t, f.srv.store, providers.Event{Type: providers.EventText, Text: "still here"})
				if ev := tl.next(t); ev.Text != "still here" {
					t.Fatalf("frame = %+v, want the new text", ev)
				}
			}
		})
	}
}

// A simulated minute of a parked run costs one viewer a tenth of what the
// fixed interval did (240 events reads and 240 row reads). The clock moves only
// as the tail waits, so nothing here depends on the machine.
func TestStreamRunEvents_AnIdleMinuteCostsFewReads(t *testing.T) {
	f := newTailFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := &feedClock{now: time.Now()}
	end := clock.Now().Add(time.Minute)
	tm := defaultRunTailTiming()
	tm.now = clock.Now
	tm.after = func(d time.Duration) (<-chan time.Time, func()) {
		if clock.Add(d); !clock.Now().Before(end) {
			cancel()
			return nil, func() {} // only the cancelled ctx is left to pick
		}
		c := make(chan time.Time, 1)
		c <- clock.Now()
		return c, func() {}
	}
	if err := f.srv.tailRunEvents(ctx, f.run.ID, 0, func(providers.Event) error { return nil }, tm); err != nil {
		t.Fatal(err)
	}
	if clock.Now().Before(end) {
		t.Fatal("the tail stopped before the minute was over")
	}
	if ev, rows := f.reads.events.Load(), f.reads.rows.Load(); ev > 30 || rows > 18 {
		t.Errorf("an idle minute cost %d events reads and %d row reads, want at most 30 and 18", ev, rows)
	}
}

// A run nobody is waiting on keeps the fast interval through a quiet spell: a
// model's first token on another replica comes with no signal.
func TestStreamRunEvents_AWorkingRunIsPolledFastThroughAQuietSpell(t *testing.T) {
	f := newTailFixture(t)
	f.emit(t, f.srv.store, providers.Event{Type: providers.EventText, Text: "working"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := &feedClock{now: time.Now()}
	end := clock.Now().Add(runStreamQuietGrace - time.Second)
	tm := defaultRunTailTiming()
	tm.now = clock.Now
	tm.after = func(d time.Duration) (<-chan time.Time, func()) {
		if d != runStreamPollInterval {
			t.Errorf("waited %s, want the base interval", d)
		}
		if clock.Add(d); !clock.Now().Before(end) {
			cancel()
			return nil, func() {} // only the cancelled ctx is left to pick
		}
		c := make(chan time.Time, 1)
		c <- clock.Now()
		return c, func() {}
	}
	if err := f.srv.tailRunEvents(ctx, f.run.ID, 0, func(providers.Event) error { return nil }, tm); err != nil {
		t.Fatal(err)
	}
}

// A viewer on another replica sees no local write. The run-state change that
// ends the wait reaches it over the bus's backplane, and wakes it.
func TestStreamRunEvents_ARunStateChangeWakesAnIdleViewer(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		f := newTailFixture(t)
		bus := runstate.NewBus()
		f.srv.SetRunStateBus(bus)
		tm := defaultRunTailTiming()
		tm.base, tm.max = 10*time.Millisecond, time.Hour
		tl := f.open(t, "bob-token", tm)
		tl.next(t)
		tl.next(t)
		time.Sleep(1500 * time.Millisecond)

		// Written past this server's store handle, as another replica writes.
		f.emit(t, f.reads, providers.Event{Type: providers.EventText, Text: "elsewhere"})
		wrote := time.Now()
		bus.Publish(runstate.RunStateEvent{RunID: f.run.ID, UserID: "bob", Status: "running"})
		if ev := tl.next(t); ev.Text != "elsewhere" {
			t.Fatalf("frame = %+v, want the new text", ev)
		}
		if took := time.Since(wrote); os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" && took > 500*time.Millisecond {
			t.Errorf("the event took %s to reach a viewer the bus woke", took)
		}
	})
}

// The run's end, written on this replica, ends an idle viewer's stream without
// waiting for the backed-off interval (an hour here).
func TestStreamRunEvents_TheRunsEndWakesAnIdleViewer(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		f := newTailFixture(t)
		tm := defaultRunTailTiming()
		// The status read's own interval is out of reach too, so only the wake can
		// end the stream.
		tm.base, tm.max, tm.status = 10*time.Millisecond, time.Hour, time.Hour
		tl := f.open(t, "bob-token", tm)
		tl.next(t)
		tl.next(t)
		time.Sleep(1500 * time.Millisecond)
		if err := f.srv.store.FinishRun(context.Background(), f.run.ID, store.RunCancelled, "cancelled", store.Usage{}, ""); err != nil {
			t.Fatal(err)
		}
		select {
		case <-tl.done:
		case <-time.After(10 * time.Second):
			t.Fatal("the stream of an ended run stayed open")
		}
	})
}

// A caller that still authenticates but may no longer read the run loses the
// stream too.
func TestRunStream_ACallerThatLostTheRunLosesTheStream(t *testing.T) {
	f := newTailFixture(t)
	other := auth.Principal{TenantID: "tnt", Subject: "carol", Scopes: []string{auth.ScopeRunsRead}}
	ctx := connector.WithStreamReauth(context.Background(), func(ctx context.Context) (context.Context, error) {
		return auth.WithPrincipal(ctx, other), nil
	})
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	clock := &feedClock{now: time.Now()}
	if err := f.srv.tailRunEvents(ctx, f.run.ID, 0, func(ev providers.Event) error {
		if ev.Type == providers.EventAwaitingInput {
			clock.Add(time.Minute)
		}
		return nil
	}, quickTail(clock)); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatal("the stream stayed open for a caller that may not read the run")
	}
}

// While the store cannot answer the re-check, the stream neither ends (the
// refusal may only be the outage) nor sends anything; it goes on when the store
// is back.
func TestRunStream_AStoreFaultHoldsTheStreamAndSendsNothing(t *testing.T) {
	f := newTailFixture(t)
	clock := &feedClock{now: time.Now()}
	var refuse atomic.Bool
	refuse.Store(true)
	ctx, cancel := context.WithCancel(connector.WithStreamReauth(context.Background(), func(ctx context.Context) (context.Context, error) {
		if refuse.Load() {
			return nil, errFeedCredentialRevoked
		}
		return ctx, nil
	}))
	tl := &tail{frames: make(chan providers.Event, 64), done: make(chan struct{})}
	go func() {
		defer close(tl.done)
		_ = f.srv.tailRunEvents(ctx, f.run.ID, 0, func(ev providers.Event) error {
			tl.frames <- ev
			return nil
		}, quickTail(clock))
	}()
	t.Cleanup(func() { cancel(); <-tl.done })
	tl.next(t)
	tl.next(t)

	f.reads.down.Store(true)
	clock.Add(time.Minute)
	before := f.reads.rows.Load()
	for deadline := time.Now().Add(10 * time.Second); f.reads.rows.Load() < before+3; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the tail stopped asking")
		}
	}
	f.emit(t, f.st, providers.Event{Type: providers.EventText, Text: "held"})
	time.Sleep(100 * time.Millisecond)
	select {
	case ev := <-tl.frames:
		t.Fatalf("a frame (%+v) was sent while the caller could not be checked", ev)
	case <-tl.done:
		t.Fatal("a store fault ended the stream")
	default:
	}

	refuse.Store(false)
	f.reads.down.Store(false)
	if ev := tl.next(t); ev.Text != "held" {
		t.Fatalf("frame = %+v, want the held text", ev)
	}
}

// The re-check authenticates a Web UI session without counting as its
// activity: a chat left open must not keep the session from idling out.
func TestRunStream_TheRecheckIsNotSessionActivity(t *testing.T) {
	s, st, _ := sessionTestServer(t, "legacy-secret")
	ctx := context.Background()
	c := mustSession(t, s, "legacy-secret")
	r := sessionReq(http.MethodGet, "/v1/runs/r_x/stream", c)
	id, ok := s.sessionIDFromCookie(r)
	if !ok {
		t.Fatal("the request carries no session")
	}
	seen := time.Now().Add(-10 * time.Minute).UTC().Truncate(time.Second)
	if err := st.UISessionTouch(ctx, sessionHash(id), seen, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	lastSeen := func() time.Time {
		t.Helper()
		row, err := st.UISessionGet(ctx, sessionHash(id))
		if err != nil {
			t.Fatal(err)
		}
		return row.LastSeenAt
	}
	p, _, ok := s.authenticateRequest(r.WithContext(context.WithValue(ctx, streamRecheckKey{}, true)))
	if !ok {
		t.Fatal("the session did not authenticate")
	}
	if !lastSeen().Equal(seen) {
		t.Error("authenticating for a re-check moved the session's last activity")
	}
	// The mode and the principal as authMiddleware stamps them on a request.
	admitted := auth.WithPrincipal(authz.WithMode(ctx, authz.ModeCompat), p)
	reauth := connector.StreamReauthFrom(s.withRunStreamReauth(r.WithContext(admitted)))
	if _, err := reauth(ctx); err != nil {
		t.Fatalf("re-check of a live session: %v", err)
	}
	if !lastSeen().Equal(seen) {
		t.Error("a stream's re-check moved the session's last activity")
	}
	if _, _, ok := s.authenticateRequest(r); !ok || lastSeen().Equal(seen) {
		t.Error("a real request did not move the session's last activity")
	}
}

// Authentication cannot tell a failed store read from a revoked token, so one
// refusal alone, the store readable again right after, does not end the stream.
func TestRunStream_OneRefusalDoesNotEndTheStream(t *testing.T) {
	f := newTailFixture(t)
	clock := &feedClock{now: time.Now()}
	var checks atomic.Int64
	ctx, cancel := context.WithCancel(connector.WithStreamReauth(context.Background(), func(ctx context.Context) (context.Context, error) {
		if checks.Add(1) == 1 {
			return nil, errFeedCredentialRevoked
		}
		return ctx, nil
	}))
	tl := &tail{frames: make(chan providers.Event, 64), done: make(chan struct{})}
	go func() {
		defer close(tl.done)
		_ = f.srv.tailRunEvents(ctx, f.run.ID, 0, func(ev providers.Event) error {
			tl.frames <- ev
			return nil
		}, quickTail(clock))
	}()
	t.Cleanup(func() { cancel(); <-tl.done })
	tl.next(t)
	tl.next(t)
	clock.Add(time.Minute)
	for deadline := time.Now().Add(10 * time.Second); checks.Load() < 2; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the refused caller was not checked again")
		}
	}
	f.emit(t, f.srv.store, providers.Event{Type: providers.EventText, Text: "after"})
	if ev := tl.next(t); ev.Text != "after" {
		t.Fatalf("frame = %+v, want the new text", ev)
	}
}
