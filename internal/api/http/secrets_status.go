package http

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/keyrotation"
)

// secretsStatusTimeout bounds one count of the stores that depend on
// LOOMCYCLE_SECRET_KEY.
const secretsStatusTimeout = 30 * time.Second

// handleSecretsStatus is GET /v1/_secrets/status (RFC JE §4.5): how many rows
// of each store are under the current and the previous LOOMCYCLE_SECRET_KEY.
// substrate:admin only, because the counts cover every tenant. It answers
// counts and key ids; the names `loomcycle secrets status --list` prints are
// in another type and no parameter adds them. The audit chain is sampled: a
// request must not read a whole chain. The key ids are this replica's own.
func (s *Server) handleSecretsStatus(w http.ResponseWriter, _ *http.Request) {
	// Requests that arrive during a count share it. Do, not DoChan: a panic
	// then unwinds through a request, where recoveryMiddleware is. The count
	// is detached from the request that started it, so that one's disconnect
	// does not fail the others.
	v, err, _ := s.secretsStatusSF.Do("", func() (any, error) {
		ctx, cancel := context.WithTimeout(context.Background(), secretsStatusTimeout)
		defer cancel()
		return s.secretsStatus(ctx)
	})
	if err != nil {
		slog.Error("secrets status: the count failed", "err", err)
		writeJSONError(w, http.StatusServiceUnavailable, "secrets_status_unavailable",
			"the count did not finish; see this server's log, or run `loomcycle secrets status`")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, v)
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
