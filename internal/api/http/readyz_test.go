package http

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlite"
)

// pingStore answers Ping with err and counts the calls.
type pingStore struct {
	store.Store
	err   error
	pings int
}

func (p *pingStore) Ping(context.Context) error {
	p.pings++
	return p.err
}

func readyzServer(t *testing.T) (*Server, *pingStore) {
	t.Helper()
	inner, err := sqlite.Open(":memory:")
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
	if st.pings != 0 {
		t.Errorf("store asked %d times while the last answer was fresh", st.pings)
	}
	srv.ready.checked = time.Now().Add(-readyCacheFor)
	getReadyz(t, srv)
	if st.pings != 1 {
		t.Errorf("store asked %d times once the answer was old, want 1", st.pings)
	}
}
