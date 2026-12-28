package http

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/keyrotation"
)

// secretsStatusTimeout bounds one count of the stores that depend on
// LOOMCYCLE_SECRET_KEY.
const secretsStatusTimeout = 30 * time.Second

// secretsStatusInterval is the least time between two counts on a replica. A
// count reads several whole tables, so requests in between get the last one
// with its age: a polling client costs the database no more than this.
const secretsStatusInterval = 30 * time.Second

// secretsStatusCache is the last count, or how it failed: a count that runs
// into its timeout costs the most, so a failure is spaced as well.
type secretsStatusCache struct {
	// mu is held for the length of a count, so requests that arrive during
	// one wait for it and share it.
	mu      sync.Mutex
	status  keyrotation.Status
	err     error
	started time.Time
	next    time.Time // no new count before this
}

// handleSecretsStatus is GET /v1/_secrets/status (RFC JE §4.5): how many rows
// of each store are under the current and the previous LOOMCYCLE_SECRET_KEY.
// substrate:admin only, because the counts cover every tenant. It answers
// counts and key ids; the names `loomcycle secrets status --list` prints are
// in another type and no parameter adds them. The audit chain is sampled: a
// request must not read a whole chain. The key ids are this replica's own.
// Age is the standard header: how old, in seconds, the counts are.
func (s *Server) handleSecretsStatus(w http.ResponseWriter, _ *http.Request) {
	st, started, err := s.secretsStatusCached(time.Now)
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "secrets_status_unavailable",
			"the count did not finish; see this server's log, or run `loomcycle secrets status`")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Age", strconv.FormatInt(int64(time.Since(started)/time.Second), 10))
	writeJSON(w, http.StatusOK, st)
}

// secretsStatusCached returns the last count and when it started, counting
// again if the interval has passed.
func (s *Server) secretsStatusCached(now func() time.Time) (keyrotation.Status, time.Time, error) {
	c := &s.secretsStatusLast
	c.mu.Lock()
	defer c.mu.Unlock()
	if started := now(); c.next.IsZero() || !started.Before(c.next) {
		// Detached from the request that starts it, so that one's disconnect
		// does not fail the others.
		ctx, cancel := context.WithTimeout(context.Background(), secretsStatusTimeout)
		defer cancel()
		c.started = started
		if c.status, c.err = s.secretsStatus(ctx); c.err != nil {
			slog.Error("secrets status: the count failed", "err", c.err)
		}
		c.next = now().Add(secretsStatusInterval)
	}
	return c.status, c.started, c.err
}

func (s *Server) secretsStatus(ctx context.Context) (keyrotation.Status, error) {
	if s.store == nil {
		return keyrotation.Status{}, errors.New("no store")
	}
	h, err := s.hasher()
	if err != nil {
		return keyrotation.Status{}, err
	}
	env := s.cfg().Env
	keys, err := keyrotation.NewKeys(env.SecretKey, env.SecretKeyPrevious, h)
	if err != nil {
		return keyrotation.Status{}, err
	}
	st, err := keyrotation.Survey(ctx, s.store, keys, false)
	st.ReplicaID = s.replicaID
	return st, err
}
