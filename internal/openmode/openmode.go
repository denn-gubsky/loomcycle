// Package openmode holds the header comparisons of the open-mode request
// guard, shared by the HTTP and gRPC transports so both answer for the same
// names. With no credential configured a server authenticates nobody; these
// checks refuse what a browser sends it on another site's behalf (DNS
// rebinding, a cross-site page). They are no access control against a client
// that chooses its own headers.
package openmode

import (
	"net"
	"net/url"
	"strings"
)

// RefusalCode is the error code of every open-mode refusal, on each transport.
const RefusalCode = "open_mode_cross_site"

// HostAllowed reports whether hostport (an HTTP Host, a gRPC :authority) names
// this server: a loopback literal, localhost, the host of listenAddr (the
// transport's own listener) or the host of publicURL. The port is not
// compared.
func HostAllowed(hostport, listenAddr, publicURL string) bool {
	host := strings.ToLower(hostOnly(hostport))
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	if lh := strings.ToLower(hostOnly(listenAddr)); lh != "" && lh == host {
		return true
	}
	if u, err := url.Parse(strings.TrimSpace(publicURL)); err == nil && u.Host != "" {
		return strings.ToLower(u.Hostname()) == host
	}
	return false
}

// SameOrigin reports whether a browser, if one sent the request, sent it from
// this server's own pages: fetchSite is its Sec-Fetch-Site, origins its Origin
// values, hostport the name it was sent to. A request with neither header (a
// script, a server-to-server call) is not a browser's cross-site request and
// passes.
func SameOrigin(fetchSite string, origins []string, hostport string) bool {
	if fetchSite != "" && fetchSite != "same-origin" && fetchSite != "none" {
		return false
	}
	if len(origins) == 0 {
		return true
	}
	if len(origins) > 1 {
		return false
	}
	u, err := url.Parse(origins[0])
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false // "null" and every opaque origin
	}
	return strings.EqualFold(withoutDefaultPort(u.Scheme, u.Host), withoutDefaultPort(u.Scheme, hostport))
}

// hostOnly strips the port and IPv6 brackets from a host[:port].
func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]")
}

// withoutDefaultPort drops the scheme's default port, which a browser leaves
// out of Origin but a client may keep in Host.
func withoutDefaultPort(scheme, hostport string) string {
	if (scheme == "http" && strings.HasSuffix(hostport, ":80")) || (scheme == "https" && strings.HasSuffix(hostport, ":443")) {
		return hostport[:strings.LastIndexByte(hostport, ':')]
	}
	return hostport
}
