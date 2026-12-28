package http

import (
	"net"
	"net/http"
	"net/netip"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/authgate"
	"github.com/denn-gubsky/loomcycle/internal/config"
)

// sourceIP is the address of the client a request came from, for throttling
// and audit. Behind a reverse proxy (a Cloudflare tunnel, tailscale serve)
// every request's peer is the proxy, so throttling by the peer would let one
// client's failures hold back everyone. A peer listed in auth.trusted_proxies
// may therefore say who its client is — in auth.client_ip_header when that is
// set, else as the right-most X-Forwarded-For entry that is not itself a
// trusted proxy. Any other peer is the client, whatever headers it sends: a
// header from an untrusted peer is the client's own word about itself.
func sourceIP(policy config.AuthPolicy, r *http.Request) string {
	peer, ok := authgate.PeerAddr(r)
	if !ok {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		return host
	}
	return clientIP(policy.TrustedProxies, policy.ClientIPHeader, peer, r.Header.Values)
}

// clientIP is sourceIP's rule over any transport: the peer, unless it is in
// proxies, in which case the client it names in header (one bare address in
// clientHeader when set, else the right-most X-Forwarded-For hop that is not
// itself in proxies). It carries no IPv6 zone: net.ParseIP refuses one, and a
// caller that then had no address would skip its limit.
func clientIP(proxies []netip.Prefix, clientHeader string, peer netip.Addr, header func(name string) []string) string {
	trusted := func(a netip.Addr) bool { return authgate.InPrefixes(a, proxies) }
	if !trusted(peer) {
		return peer.WithZone("").String()
	}
	if h := clientHeader; h != "" {
		// One value, a bare address. Anything else (two copies of the
		// header, a list) is not what the proxy sends, so the peer stands.
		vals := header(h)
		if len(vals) == 1 {
			if a, err := netip.ParseAddr(strings.TrimSpace(vals[0])); err == nil {
				return a.Unmap().WithZone("").String()
			}
		}
		return peer.WithZone("").String()
	}
	hops := strings.Split(strings.Join(header("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			// A malformed hop: nothing to its left can be trusted either.
			break
		}
		if a = a.Unmap(); !trusted(a) {
			return a.WithZone("").String()
		}
	}
	return peer.WithZone("").String()
}

// GRPCClientIP is the client address of a gRPC call: its peer, unless the
// peer is in auth.grpc_trusted_proxies, in which case the right-most
// x-forwarded-for hop that is not itself such a proxy. The HTTP list is not
// consulted: an HTTP proxy that overwrites X-Forwarded-For passes gRPC
// metadata through, so a client behind it could name any address.
func (s *Server) GRPCClientIP(peer netip.Addr, header func(name string) []string) net.IP {
	return net.ParseIP(clientIP(s.cfg().ResolvedAuth.GRPCTrustedProxies, "", peer.Unmap(), header))
}

// throttleSourceKey is the bucket a client address is throttled in: an IPv4
// address itself, an IPv6 address's /64 (one host usually holds a whole /64,
// so per-address buckets would let it rotate through 2^64 of them). A
// v4-in-v6 address is unmapped first. Audit records keep the full address;
// only throttling groups. Every source limiter goes through this one function
// so they cannot disagree.
func throttleSourceKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap()
	if a.Is6() {
		return netip.PrefixFrom(a, 64).Masked().String()
	}
	return a.String()
}

// RequestClientIP is the client address of an HTTP request served outside
// authMiddleware (an inbound webhook delivery, an A2A call), under the same
// auth.trusted_proxies rule, for a source_cidr condition (RFC FY Part E).
func (s *Server) RequestClientIP(r *http.Request) net.IP {
	return net.ParseIP(s.clientSource(r))
}

// clientSource is sourceIP under the live config.
func (s *Server) clientSource(r *http.Request) string {
	policy := s.cfg().ResolvedAuth
	s.warnUnlistedProxy(policy, r)
	return sourceIP(policy, r)
}

// warnUnlistedProxy logs that a request with a forwarding header came from a
// peer auth.trusted_proxies does not list: a proxy missing from the list,
// whose clients then all share its address in every per-address limit. It logs
// the peer and the header's name, never its value, which is the client's word.
// It repeats, because the request that draws the first one may be a stranger's
// who wrote the header themselves.
func (s *Server) warnUnlistedProxy(policy config.AuthPolicy, r *http.Request) {
	name := forwardingHeader(r.Header)
	if name == "" {
		return
	}
	peer, ok := authgate.PeerAddr(r)
	if !ok || authgate.InPrefixes(peer, policy.TrustedProxies) {
		return
	}
	warnEvery(&s.unlistedProxyWarnedAt, "auth: a request with a forwarding header came from a peer that auth.trusted_proxies does not list; "+
		"if the peer is your reverse proxy, add its address there: until then the limits on sign-in attempts see all of its clients as one. "+
		"If it is not, a client sent the header itself and it was not believed",
		"setting", "auth.trusted_proxies", "peer", peer.WithZone("").String(), "header", name)
}

// forwardingHeader is the header in h by which a reverse proxy names its
// client, "" for none.
func forwardingHeader(h http.Header) string {
	for _, name := range []string{"X-Forwarded-For", "Forwarded", "X-Real-Ip"} {
		if len(h.Values(name)) > 0 {
			return name
		}
	}
	return ""
}

// claimedClient is the client an unlisted peer names in the right-most
// X-Forwarded-For hop, the one a proxy adds itself; "" when the peer is
// listed (sourceIP is the client then) or names none. Anyone can write the
// header, so the only use it may have is to split a count that a count on the
// peer itself still bounds.
func (s *Server) claimedClient(r *http.Request) string {
	peer, ok := authgate.PeerAddr(r)
	if !ok || authgate.InPrefixes(peer, s.cfg().ResolvedAuth.TrustedProxies) {
		return ""
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	a, err := netip.ParseAddr(strings.TrimSpace(hops[len(hops)-1]))
	if err != nil {
		return ""
	}
	return a.Unmap().WithZone("").String()
}
