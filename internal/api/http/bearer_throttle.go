package http

import (
	"context"
	"net/http"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authguard"
)

// The HTTP server owns the failed-bearer limit (internal/authguard), which
// gRPC, A2A and the workspace worker endpoint share. The count is the device
// flow's store-backed throttle (AuthThrottle*), its key MAC'd so the store
// holds no address. A source is the client address (through
// auth.trusted_proxies), an IPv6 address by its /64. Behind a proxy that is
// not listed every client shares the proxy's address, as for the password
// gates (config.Config.ProxyThrottleWarning).

// AuthGuard is the limit on wrong bearers.
func (s *Server) AuthGuard() *authguard.Guard {
	s.guardOnce.Do(func() {
		// A nil store.Store must stay a nil authguard.Store.
		var st authguard.Store
		if s.store != nil {
			st = serverStore{s}
		}
		s.guard = authguard.New(st, s.bearerSourceKey)
	})
	return s.guard
}

// serverStore is the server's store as it is at each call.
type serverStore struct{ s *Server }

func (g serverStore) AuthThrottleGet(ctx context.Context, key string, now time.Time) (int, time.Time, error) {
	return g.s.store.AuthThrottleGet(ctx, key, now)
}

func (g serverStore) AuthThrottleRecordFailure(ctx context.Context, key string, now time.Time, window time.Duration, blockFor func(int) time.Duration) (int, time.Time, error) {
	return g.s.store.AuthThrottleRecordFailure(ctx, key, now, window, blockFor)
}

// bearerSourceKey is the throttle key of a client address in one count.
func (s *Server) bearerSourceKey(count, src string) string {
	src = throttleSourceKey(src)
	if h, err := s.hasher(); err == nil {
		return count + h.Hash("failed-bearer-source\x00"+src)
	}
	return count + src
}

// presentedBearer returns the bearer secret authenticateRequest will judge r
// by, and whether there is one ("" when an Authorization header holds no
// readable bearer, which is judged and refused): the Authorization header, the WebSocket bearer
// subprotocol, or the legacy bearer cookie. It follows authenticateRequest's
// order, so a request is counted by the credential that is actually tried.
// The other credentials are values the server minted at random (an exposure
// frame capability, a one-time ticket, a session id), never the hand-set
// secret, so they are not paced here, and a browser signed in with a session
// keeps working from a throttled address.
func (s *Server) presentedBearer(r *http.Request, strict bool) (string, bool) {
	if _, _, framed := exposureFrameOf(r); framed {
		return "", false
	}
	if r.Header.Get("Authorization") != "" {
		bearer, _ := extractBearer(r, strict)
		return bearer, true
	}
	if _, ok := clientToolsTicketOf(r); ok {
		return "", false
	}
	if _, _, ok := exposureTicketOf(r); ok {
		return "", false
	}
	if bearer, ok := extractBearer(r, strict); ok {
		return bearer, true
	}
	if _, ok := s.sessionIDFromCookie(r); ok {
		return "", false
	}
	return legacyBearerCookie(r, strict)
}

// writeBearerThrottled is the 429 a paused address gets.
func writeBearerThrottled(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "900")
	writeJSONError(w, http.StatusTooManyRequests, "throttled", "too many failed sign-ins from this address; try again later")
}
