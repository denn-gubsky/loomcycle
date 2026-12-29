package config

import (
	"net"
	"net/url"
	"slices"
	"strings"
)

// ProxyThrottleWarning is the warning, at boot and in doctor, for a server
// that limits sign-ins by client address, looks to be behind a reverse proxy
// and has no auth.trusted_proxies: every request then has the proxy's
// address, so one client's attempts use up the limit of all. "" when there is
// nothing to say.
//
// Every gate kind has such a limit except SCIM, which signs nobody in; so
// does a hand-set secret, which the token sign-in takes even with no gate
// listed.
func (c *Config) ProxyThrottleWarning() string {
	if len(c.ResolvedAuth.TrustedProxies) > 0 {
		return ""
	}
	sign := c.behindProxySign()
	if sign == "" {
		return ""
	}
	var limited []string
	for _, g := range c.ResolvedAuth.Gates {
		if what := g.Kind + " gate"; g.Kind != AuthGateKindSCIM && !slices.Contains(limited, what) {
			limited = append(limited, what)
		}
	}
	if c.Env.AuthToken != "" || c.DeclaresPrincipals() {
		limited = append(limited, "hand-set bearer secrets")
	}
	if len(limited) == 0 {
		return ""
	}
	return "auth: the server is probably behind a reverse proxy (" + sign + "), but auth.trusted_proxies is not set: " +
		"the limits on sign-in attempts then see every client as the proxy's address, so one client's attempts can hold " +
		"back everyone's (" + strings.Join(limited, ", ") + "). Set auth.trusted_proxies to the proxy's address (and " +
		"auth.client_ip_header, e.g. CF-Connecting-IP behind a Cloudflare tunnel)"
}

// behindProxySign is what in the config says a reverse proxy is in front, ""
// for nothing. The server serves no TLS itself.
func (c *Config) behindProxySign() string {
	for _, g := range c.ResolvedAuth.Gates {
		if g.Kind == AuthGateKindHeader {
			return "a header gate takes its sign-ins from one"
		}
	}
	u, err := url.Parse(strings.TrimSpace(c.Env.PublicURL))
	if err != nil || u.Host == "" {
		return ""
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "LOOMCYCLE_PUBLIC_URL is https"
	}
	if IsLoopbackListenAddr(c.Env.ListenAddr) && !IsLoopbackListenAddr(net.JoinHostPort(u.Hostname(), "0")) {
		return "LOOMCYCLE_PUBLIC_URL names another host while the server listens on loopback only"
	}
	return ""
}
