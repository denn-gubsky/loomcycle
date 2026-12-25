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

// ProxyThrottleWarning is the boot warning for a gate that throttles sign-in
// by client address (token, password, awsiam, external) evidently behind a
// TLS-terminating proxy (an https LOOMCYCLE_PUBLIC_URL, which the server
// itself does not serve) with no auth.trusted_proxies: every request then
// comes from the proxy's address, so one client's failed logins slow every
// client's. "" when there is nothing to say.
func ProxyThrottleWarning(cfg *config.Config) string {
	if len(cfg.ResolvedAuth.TrustedProxies) > 0 || !strings.HasPrefix(strings.ToLower(cfg.Env.PublicURL), "https://") {
		return ""
	}
	throttled := ""
	for _, g := range cfg.ResolvedAuth.Gates {
		switch g.Kind {
		case config.AuthGateKindToken, config.AuthGateKindPassword, config.AuthGateKindAWSIAM, config.AuthGateKindExternal:
			throttled = g.Kind
		}
	}
	if throttled == "" {
		return ""
	}
	return "auth: a " + throttled + " gate is configured and LOOMCYCLE_PUBLIC_URL is https, so the server is probably " +
		"behind a TLS-terminating proxy, but auth.trusted_proxies is not set: sign-in throttling then sees every " +
		"client as the proxy's address. Set auth.trusted_proxies (and auth.client_ip_header, e.g. CF-Connecting-IP " +
		"behind a Cloudflare tunnel)"
}

// RequestClientIP is the client address of an HTTP request served outside
// authMiddleware (an inbound webhook delivery, an A2A call), under the same
// auth.trusted_proxies rule, for a source_cidr condition (RFC FY Part E).
func (s *Server) RequestClientIP(r *http.Request) net.IP {
	return net.ParseIP(s.clientSource(r))
}

// clientSource is sourceIP under the live config.
func (s *Server) clientSource(r *http.Request) string {
	return sourceIP(s.cfg().ResolvedAuth, r)
}
