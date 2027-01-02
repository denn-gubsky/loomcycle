package http

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// pingStore answers Ping with err and counts the calls.
type pingStore struct {
	store.Store
	err   error
	pings atomic.Int64
	// asked and release, when set, hold a check open.
	asked   chan struct{}
	release chan struct{}
}

func (p *pingStore) Ping(context.Context) error {
	p.pings.Add(1)
	if p.asked != nil {
		p.asked <- struct{}{}
		<-p.release
	}
	return p.err
}

func readyzServer(t *testing.T) (*Server, *pingStore) {
	t.Helper()
	inner, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inner.Close() })
	st := &pingStore{Store: inner}
	cfg := &config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1}}
	// A token is configured, so the route is seen to need none.
	cfg.Env.AuthToken = "a-token-the-probe-does-not-send"
	return New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), st), st
}

func getReadyz(t *testing.T, srv *Server) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, newLocalRequest("GET", "/readyz", nil))
	if ct, cc := rec.Header().Get("Content-Type"), rec.Header().Get("Cache-Control"); ct != "application/json" || cc != "no-store" {
		t.Errorf("Content-Type %q, Cache-Control %q; want application/json, no-store", ct, cc)
	}
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

const (
	readyBody    = `{"status":"ready"}`
	notReadyBody = `{"status":"not_ready"}`
)

// Ready from the end of boot to the start of shutdown, with no credential.
func TestReadyz_FollowsBootAndShutdown(t *testing.T) {
	srv, _ := readyzServer(t)
	if code, body := getReadyz(t, srv); code != http.StatusServiceUnavailable || body != notReadyBody {
		t.Errorf("during boot = %d %s", code, body)
	}
	srv.SetServing(true)
	if code, body := getReadyz(t, srv); code != http.StatusOK || body != readyBody {
		t.Errorf("after boot = %d %s", code, body)
	}
	srv.SetServing(false)
	if code, body := getReadyz(t, srv); code != http.StatusServiceUnavailable || body != notReadyBody {
		t.Errorf("during shutdown = %d %s", code, body)
	}
}

// A store that does not answer makes it not ready, says nothing of why, and
// leaves /healthz alone.
func TestReadyz_AStoreThatDoesNotAnswerIsNotReady(t *testing.T) {
	srv, st := readyzServer(t)
	srv.SetServing(true)
	st.err = errors.New("dial tcp db.internal:5432: refused")
	if code, body := getReadyz(t, srv); code != http.StatusServiceUnavailable || body != notReadyBody {
		t.Errorf("store away = %d %s, want 503 and the status only", code, body)
	}
	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, newLocalRequest("GET", "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("/healthz = %d, want 200: the process is alive", rec.Code)
	}

	// Back again once the check is due.
	st.err = nil
	srv.ready.checked = time.Time{}
	if code, _ := getReadyz(t, srv); code != http.StatusOK {
		t.Errorf("store back = %d, want 200", code)
	}
}

// The route is open, so asking fast must not become load on the database.
func TestReadyz_AsksTheStoreAtMostOncePerInterval(t *testing.T) {
	srv, st := readyzServer(t)
	srv.SetServing(true)
	// A check that stays fresh however slow this machine is.
	srv.ready.checked = time.Now().Add(time.Hour)
	for range 20 {
		if code, _ := getReadyz(t, srv); code != http.StatusOK {
			t.Fatalf("status = %d", code)
		}
	}
	if n := st.pings.Load(); n != 0 {
		t.Errorf("store asked %d times while the last answer was fresh", n)
	}
	srv.ready.checked = time.Now().Add(-readyCacheFor)
	getReadyz(t, srv)
	if n := st.pings.Load(); n != 1 {
		t.Errorf("store asked %d times once the answer was old, want 1", n)
	}
}

// slowStore makes srv's next store check wait until the test releases it.
func slowStore(st *pingStore) {
	st.asked, st.release = make(chan struct{}, 32), make(chan struct{})
}

// Probes that arrive while the store is being asked share that one check.
func TestReadyz_ConcurrentProbesShareOneCheck(t *testing.T) {
	srv, st := readyzServer(t)
	srv.SetServing(true)
	slowStore(st)
	codes := make(chan int, 16)
	for range cap(codes) {
		go func() {
			code, _ := getReadyz(t, srv)
			codes <- code
		}()
	}
	<-st.asked
	close(st.release)
	for range cap(codes) {
		if code := <-codes; code != http.StatusOK {
			t.Errorf("status = %d, want 200", code)
		}
	}
	// A probe that starts after the check ended finds its answer fresh. On a
	// machine slower than that a second check is right.
	if n := st.pings.Load(); n != 1 && os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" {
		t.Errorf("store asked %d times, want 1", n)
	}
}

// Shutdown does not wait for a store check, and a probe caught in one answers
// for the shutdown, not for the store.
func TestReadyz_AShutdownDuringASlowCheckIsNotHeldUp(t *testing.T) {
	srv, st := readyzServer(t)
	srv.SetServing(true)
	slowStore(st)
	code := make(chan int, 1)
	go func() {
		c, _ := getReadyz(t, srv)
		code <- c
	}()
	<-st.asked

	// Were these to wait for the check, the test would hang: only the last
	// line below releases it.
	srv.SetServing(false)
	if c, _ := getReadyz(t, srv); c != http.StatusServiceUnavailable {
		t.Errorf("a new probe during shutdown = %d, want 503", c)
	}
	close(st.release)
	if c := <-code; c != http.StatusServiceUnavailable {
		t.Errorf("the probe that was waiting = %d, want 503", c)
	}
}

// A prober that hangs up is let go; the check goes on for the others.
func TestReadyz_AProberThatLeavesDoesNotWait(t *testing.T) {
	srv, st := readyzServer(t)
	srv.SetServing(true)
	slowStore(st)
	ctx, leave := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Mux().ServeHTTP(httptest.NewRecorder(), newLocalRequest("GET", "/readyz", nil).WithContext(ctx))
	}()
	<-st.asked
	leave()
	<-done // before the store has answered
	close(st.release)
	if code, _ := getReadyz(t, srv); code != http.StatusOK {
		t.Errorf("the next probe = %d, want 200", code)
	}
}

// A replica that another process took the id from refuses every new run until
// it is restarted, so no traffic should come to it.
func TestReadyz_AClaimedReplicaIDIsNotReady(t *testing.T) {
	srv, _ := readyzServer(t)
	srv.SetServing(true)
	srv.SetReplicaIDClash()
	if code, body := getReadyz(t, srv); code != http.StatusServiceUnavailable || body != notReadyBody {
		t.Errorf("claimed id = %d %s, want 503", code, body)
	}
}
