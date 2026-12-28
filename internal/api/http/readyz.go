package http

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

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
	errIDClaimed  = errors.New("another process claimed this replica's LOOMCYCLE_REPLICA_ID; restart with a unique id")
)

// readiness is what GET /readyz answers from. Zero value: not ready.
type readiness struct {
	// serving is set once boot has finished and the listeners are open, and
	// cleared when shutdown begins. Atomic, so neither a shutdown nor a probe
	// that sees one waits for a store check.
	serving atomic.Bool
	// said is the last answer, so a change is logged once.
	said atomic.Bool

	flight singleflight.Group // the store check under way, shared
	mu     sync.Mutex         // guards what follows; never held across a check
	// checked is when the store last answered, or failed to, with storeErr.
	checked  time.Time
	storeErr error
}

// SetServing records that boot has finished (true) or that shutdown has begun
// (false). Until the first call the server is not ready.
func (s *Server) SetServing(serving bool) { s.ready.serving.Store(serving) }

// notReady says why this process cannot serve now, nil when it can.
func (s *Server) notReady(ctx context.Context) error {
	err := s.cannotAdmit()
	if err == nil {
		if s.store == nil {
			err = errNoStore
		} else {
			err = s.ready.storeAnswers(ctx, s.store)
		}
	}
	if err == nil {
		// Again: the check may have taken two seconds.
		err = s.cannotAdmit()
	}
	if ctx.Err() != nil {
		return err // the prober left; that says nothing about this process
	}
	if ready := err == nil; s.ready.said.Swap(ready) != ready {
		if ready {
			slog.Info("readyz: ready")
		} else {
			slog.Warn("readyz: not ready", "err", err)
		}
	}
	return err
}

// cannotAdmit is the part of readiness this process knows by itself. A paused
// runtime is not in it: the resume call must still get through a balancer.
func (s *Server) cannotAdmit() error {
	if !s.ready.serving.Load() {
		return errNotServing
	}
	if s.replicaIDClash.Load() {
		return errIDClaimed
	}
	return nil
}

// storeAnswers is the store's last answer while it is fresh, else a new one.
// Probes that arrive during a check share it instead of each taking a
// connection, and each waits no longer than its own ctx.
func (r *readiness) storeAnswers(ctx context.Context, st store.HealthStore) error {
	if fresh, err := r.lastAnswer(); fresh {
		return err
	}
	check := r.flight.DoChan("store", func() (any, error) {
		// A check may have ended between the look above and here.
		if fresh, err := r.lastAnswer(); fresh {
			return nil, err
		}
		// Not a request's ctx: the answer is shared, and one prober hanging
		// up must not make it a failure for the others.
		ctx, cancel := context.WithTimeout(context.Background(), readyStoreTimeout)
		defer cancel()
		err := st.Ping(ctx)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.checked, r.storeErr = time.Now(), err
		return nil, err
	})
	select {
	case res := <-check:
		return res.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *readiness) lastAnswer() (fresh bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Since(r.checked) < readyCacheFor, r.storeErr
}

// handleReadyz answers whether this process can serve requests now: boot has
// finished, shutdown has not begun, no other process claimed its replica id,
// and the store answers. The body is the
// status and nothing else, because anyone may ask; the reason is in the log.
// /healthz, which stays 200 while the process lives, is for the probe that
// restarts it.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if s.notReady(r.Context()) != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"not_ready"}` + "\n"))
		return
	}
	_, _ = w.Write([]byte(`{"status":"ready"}` + "\n"))
}
