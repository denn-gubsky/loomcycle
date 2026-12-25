package http

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
)

// The failed-bearer throttle (ruling R10 of the 2026-12-06 re-grade, A-7).
// A minted token cannot be guessed, but a hand-set LOOMCYCLE_AUTH_TOKEN or
// principal secret can be short, and nothing paced the guesses: HTTP (MCP
// over /v1/_mcp included), gRPC, A2A and the paste login answered every wrong
// bearer at once. Now a source address that sends bearerFailureLimit wrong
// bearers in bearerFailureWindow is refused with 429 for the window, before
// any compare, a right bearer included (else the block would pace nothing).
//
// The count is the device flow's store-backed throttle (AuthThrottle*, the
// key MAC'd so the store holds no address), so replicas share it. The check
// before the compare reads only a process-local cache of the blocks the
// store reported when a failure was recorded here: no store read on the hot
// path of a valid bearer. A replica learns a block on the first failure it
// records once the shared count is over the limit.
//
// A source is the client address (through auth.trusted_proxies), an IPv6
// address by its /64. Behind a proxy that is not listed every client shares
// the proxy's address, as for the password gates (ProxyThrottleWarning).
// Fixed values, no config key (ruling R10).
const (
	bearerFailureLimit  = 20
	bearerFailureWindow = 15 * time.Minute
	// bearerBlockCacheMax bounds the process-local block cache. Each entry
	// costs an attacker bearerFailureLimit failures from one address (or
	// one IPv6 /64); past the bound the entry ending soonest is dropped.
	bearerBlockCacheMax = 16384
)

// bearerBlocks is the process-local cache of blocked sources, keyed by the
// throttle key. The zero value is ready to use.
type bearerBlocks struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func (b *bearerBlocks) blocked(key string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	u, ok := b.until[key]
	if ok && !u.After(now) {
		delete(b.until, key)
		return false
	}
	return ok
}

func (b *bearerBlocks) block(key string, until, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.until == nil {
		b.until = make(map[string]time.Time)
	}
	if _, ok := b.until[key]; !ok && len(b.until) >= bearerBlockCacheMax {
		var soonest string
		for k, u := range b.until {
			if !u.After(now) {
				delete(b.until, k)
				continue
			}
			if soonest == "" || u.Before(b.until[soonest]) {
				soonest = k
			}
		}
		if len(b.until) >= bearerBlockCacheMax && soonest != "" {
			delete(b.until, soonest)
		}
	}
	b.until[key] = until
}

// The counts a wrong bearer can go to. The API's surfaces share one. The
// workspace worker endpoint has its own: a machine whose worker holds a stale
// secret retries it for ever, and must not block the API clients beside it.
const (
	apiBearerCount    = "bearersrc:"
	workerBearerCount = "workersrc:"
)

// bearerSourceKey is the throttle key of a client address in one count.
func (s *Server) bearerSourceKey(count, src string) string {
	src = throttleSourceKey(src)
	if h, err := s.hasher(); err == nil {
		return count + h.Hash("failed-bearer-source\x00"+src)
	}
	return count + src
}

// BearerThrottle is the API's failed-bearer throttle, for the A2A surface.
func (s *Server) BearerThrottle() auth.BearerThrottle {
	return auth.BearerThrottle{Blocked: s.BearerThrottled, Failed: s.RecordBearerFailure}
}

// WorkerBearerThrottle is the same limit under the workspace worker endpoint's
// own count.
func (s *Server) WorkerBearerThrottle() auth.BearerThrottle {
	return auth.BearerThrottle{
		Blocked: func(src string) bool { return s.sourceThrottled(workerBearerCount, src) },
		Failed:  func(ctx context.Context, src string) { s.recordSourceBearerFailure(ctx, workerBearerCount, src) },
	}
}

// BearerThrottled reports whether the client address src is blocked for
// sending too many wrong bearers. The gRPC server asks it before resolving a
// bearer.
func (s *Server) BearerThrottled(src string) bool { return s.sourceThrottled(apiBearerCount, src) }

func (s *Server) sourceThrottled(count, src string) bool {
	if src == "" {
		return false
	}
	return s.bearerBlocks.blocked(s.bearerSourceKey(count, src), time.Now())
}

// RecordBearerFailure counts one wrong bearer from src. Recorded under the
// request's values but not its cancellation (recordingContext): a client
// that hangs up has still had its guess checked.
func (s *Server) RecordBearerFailure(ctx context.Context, src string) {
	s.recordSourceBearerFailure(ctx, apiBearerCount, src)
}

func (s *Server) recordSourceBearerFailure(ctx context.Context, count, src string) {
	if s.store == nil || src == "" {
		return
	}
	key := s.bearerSourceKey(count, src)
	ctx, cancel := recordingContext(ctx)
	defer cancel()
	now := time.Now()
	_, until, err := s.store.AuthThrottleRecordFailure(ctx, key, now, bearerFailureWindow, deviceThrottleBlock(bearerFailureLimit))
	if err != nil {
		slog.WarnContext(ctx, "auth: recording a failed bearer failed", "err", err)
		return
	}
	if until.After(now) {
		s.bearerBlocks.block(key, until, now)
	}
}

// bearerSecretPresented reports whether authenticateRequest will judge r by
// a bearer secret: the Authorization header, the WebSocket bearer
// subprotocol, or the legacy bearer cookie. It follows authenticateRequest's
// order, so a request is counted by the credential that is actually tried.
// The other credentials are values the server minted at random (an exposure
// frame capability, a one-time ticket, a session id), never the hand-set
// secret, so they are not paced here, and a browser signed in with a session
// keeps working from a throttled address.
func (s *Server) bearerSecretPresented(r *http.Request, strict bool) bool {
	if _, _, framed := exposureFrameOf(r); framed {
		return false
	}
	if r.Header.Get("Authorization") != "" {
		return true
	}
	if _, ok := clientToolsTicketOf(r); ok {
		return false
	}
	if _, _, ok := exposureTicketOf(r); ok {
		return false
	}
	if _, ok := extractBearer(r, strict); ok {
		return true
	}
	if _, ok := s.sessionIDFromCookie(r); ok {
		return false
	}
	_, ok := legacyBearerCookie(r, strict)
	return ok
}

// writeBearerThrottled is the 429 a blocked source gets.
func writeBearerThrottled(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "900")
	writeJSONError(w, http.StatusTooManyRequests, "throttled", "too many failed sign-ins from this address; try again later")
}
