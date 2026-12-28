package http

import (
	"context"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authgate"
)

// The limits on how many sign-ins an address may start: redirect and passkey
// logins, app sign-ins, device logins. A start checks no secret, so these
// guard storage (and, for a device login, the number of live codes), not
// guessing. Failed attempts are counted elsewhere, by the peer alone.

// startLimit is one kind of start's limit.
type startLimit struct {
	// name is the kind, and what else the count is kept apart by.
	name   string
	window time.Duration
	// perClient is what one client address may start.
	perClient int
	// perPeer is what a peer that names its clients, but is not in
	// auth.trusted_proxies, may start for all of them. perClient then holds
	// each client it names, so one of them cannot use up the starts of all,
	// and perPeer holds a caller who makes the names up.
	perPeer int
}

// startAllowed counts one start against l and reports whether it may go ahead.
// A count that cannot be kept refuses.
func (s *Server) startAllowed(ctx context.Context, r *http.Request, l startLimit) bool {
	h, err := s.hasher()
	if err != nil {
		return false
	}
	key := func(kind, id string) string {
		return "start:" + h.Hash("sign-in-start\x00"+l.name+"\x00"+kind+"\x00"+id)
	}
	guard := s.AuthGuard()
	source := throttleSourceKey(s.clientSource(r))
	claimed := s.claimedClient(r)
	if claimed == "" {
		return guard.Spend(ctx, key("source", source), l.window, l.perClient)
	}
	// The peer's hold is read first: past it, a made-up client must not cost a
	// row of the throttle table either. The peer is counted last, so a client
	// over its own limit does not use up the peer's.
	peer := key("peer", source)
	if guard.Held(ctx, peer) {
		return false
	}
	return guard.Spend(ctx, key("claimed", source+"\x00"+throttleSourceKey(claimed)), l.window, l.perClient) &&
		guard.Spend(ctx, peer, l.window, l.perPeer)
}

// claimedClient is the client an unlisted peer names in the right-most
// X-Forwarded-For hop, the one a proxy adds itself; "" when the peer is
// listed (sourceIP is the client then) or names none. Some proxies add the
// client's port to the address. Anyone can write the header, so the only use
// it may have is to split a count that a count on the peer itself still
// bounds.
func (s *Server) claimedClient(r *http.Request) string {
	peer, ok := authgate.PeerAddr(r)
	if !ok || authgate.InPrefixes(peer, s.cfg().ResolvedAuth.TrustedProxies) {
		return ""
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	hop := strings.TrimSpace(hops[len(hops)-1])
	a, err := netip.ParseAddr(hop)
	if err != nil {
		ap, err := netip.ParseAddrPort(hop)
		if err != nil {
			return ""
		}
		a = ap.Addr()
	}
	return a.Unmap().WithZone("").String()
}
