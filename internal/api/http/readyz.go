package http

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

const (
	// readyStoreTimeout is how long the store may take to answer. A pool with
	// no free connection for that long serves nobody else either.
	readyStoreTimeout = 2 * time.Second
	// readyCacheFor is how long one store check answers for. The route takes
	// no credential, so however fast it is asked it costs the database one
	// query per second.
	readyCacheFor = time.Second
)

var (
	errNotServing = errors.New("starting or shutting down")
	errNoStore    = errors.New("no store")
)

// readiness is what GET /readyz answers from. Zero value: not ready.
type readiness struct {
	mu sync.Mutex
	// serving is set once boot has finished and the listeners are open, and
	// cleared when shutdown begins.
	serving bool
	// checked is when the store last answered, or failed to, with storeErr.
	checked  time.Time
	storeErr error
	// said is the last answer, so a change is logged once.
	said bool
}

// SetServing records that boot has finished (true) or that shutdown has begun
// (false). Until the first call the server is not ready.
func (s *Server) SetServing(serving bool) {
	s.ready.mu.Lock()
	defer s.ready.mu.Unlock()
	s.ready.serving = serving
}

// notReady says why this process cannot serve now, nil when it can.
//
// The lock is held across the store check on purpose: probes that arrive
// meanwhile wait for its answer instead of each taking a connection.
func (r *readiness) notReady(st store.HealthStore) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	err := r.checkLocked(st)
	if ready := err == nil; ready != r.said {
		r.said = ready
		if ready {
			slog.Info("readyz: ready")
		} else {
			slog.Warn("readyz: not ready", "err", err)
		}
	}
	return err
}

func (r *readiness) checkLocked(st store.HealthStore) error {
	if !r.serving {
		return errNotServing
	}
	if st == nil {
		return errNoStore
	}
	if time.Since(r.checked) >= readyCacheFor {
		// Not the request's ctx: the answer is shared, and one prober hanging
		// up must not make it a failure for the others.
		ctx, cancel := context.WithTimeout(context.Background(), readyStoreTimeout)
		defer cancel()
		r.storeErr = st.Ping(ctx)
		r.checked = time.Now()
	}
	return r.storeErr
}

// handleReadyz answers whether this process can serve requests now: boot has
// finished, shutdown has not begun, and the store answers. The body is the
// status and nothing else, because anyone may ask; the reason is in the log.
// /healthz, which stays 200 while the process lives, is for the probe that
// restarts it.
func (s *Server) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	var st store.HealthStore
	if s.store != nil {
		st = s.store
	}
	if s.ready.notReady(st) != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"not_ready"}` + "\n"))
		return
	}
	_, _ = w.Write([]byte(`{"status":"ready"}` + "\n"))
}
