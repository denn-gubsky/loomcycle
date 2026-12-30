package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// tailReadsStore counts what a tail costs the store.
type tailReadsStore struct {
	store.Store
	events, rows atomic.Int64
}

func (s *tailReadsStore) GetRunEventsSince(ctx context.Context, runID string, after int64, limit int) ([]store.Event, error) {
	s.events.Add(1)
	return s.Store.GetRunEventsSince(ctx, runID, after, limit)
}

func (s *tailReadsStore) GetRun(ctx context.Context, runID string) (store.Run, error) {
	s.rows.Add(1)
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
// goes through the production timing on the real clock, so a slow machine can
// only make fewer reads.
func TestStreamRunEvents_AParkedRunIsPolledLessAndLess(t *testing.T) {
	f := newTailFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := f.srv.streamRunEvents(ctx, f.run.ID, 0, func(providers.Event) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if n := f.reads.events.Load() + f.reads.rows.Load(); n > 14 {
		t.Errorf("one viewer of a parked run made %d store reads in 4 s, want at most 14", n)
	}
}

// An event after a long idle reaches a viewer on the replica that wrote it at
// once, not at the end of a backed-off interval.
func TestStreamRunEvents_AWriteOnThisReplicaWakesAnIdleViewer(t *testing.T) {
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
