// Package netguard is the shared SSRF dial-time guard: it refuses to connect to
// private / loopback / link-local addresses (incl. the cloud metadata endpoint
// 169.254.169.254), filtering at DIAL time so DNS-rebinding and redirect targets
// are re-checked on every new connection — not at a one-shot validate. It is a
// leaf (only the standard library's net packages) so every outbound-HTTP caller
// (the HTTP/WebFetch tools, the MCP-HTTP client, hooks, A2A peers) shares ONE
// implementation and a new caller can't copy the weak first-layer URL check
// without this load-bearing guard — the drift class the v1.9.x security review
// found in a since-removed external memory-backend client.
package netguard

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"time"
)

// nonPublicV4 lists the IPv4 special-purpose ranges that are not globally
// reachable but that the stdlib classifiers (loopback / link-local / multicast /
// unspecified / RFC1918) miss. 100.64.0.0/10 is the one that matters most: it
// is carrier-grade NAT space, which is where Tailscale puts every tailnet peer
// and where Alibaba Cloud serves its metadata endpoint (100.100.100.200).
var nonPublicV4 = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this network": 0.x.y.z reaches the local host on Linux
	netip.MustParsePrefix("100.64.0.0/10"),   // CGNAT shared address space
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // documentation (TEST-NET-1)
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // documentation (TEST-NET-2)
	netip.MustParsePrefix("203.0.113.0/24"),  // documentation (TEST-NET-3)
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved, incl. broadcast 255.255.255.255
}

// nonPublicV6 lists IPv6 ranges refused outright rather than unwrapped: the
// special-purpose ranges that are not globally reachable but that the stdlib
// classifiers miss (they call every one of them global unicast).
//
// The local-use NAT64 prefix is operator-chosen in length (/48 to /96), so where
// the IPv4 sits inside it is not knowable here; it is never globally routed.
//
// Teredo is refused as a whole rather than unwrapped. An address carries two
// IPv4s, the relay server's (bits 32-63) and the client's, XOR-obfuscated, behind
// a NAT (bits 96-127), so a "public" verdict would have to judge both, and a
// public server with a private client still delivers into a private network.
// Nothing legitimate is served from Teredo space any more: the public servers
// were retired and current systems ship with it off.
var nonPublicV6 = []netip.Prefix{
	netip.MustParsePrefix("64:ff9b:1::/48"), // local-use IPv4/IPv6 translation
	netip.MustParsePrefix("100::/64"),       // discard-only
	netip.MustParsePrefix("2001::/32"),      // Teredo
	netip.MustParsePrefix("2001:2::/48"),    // benchmarking
	netip.MustParsePrefix("2001:10::/28"),   // ORCHID (deprecated)
	netip.MustParsePrefix("2001:db8::/32"),  // documentation
	netip.MustParsePrefix("3fff::/20"),      // documentation
	netip.MustParsePrefix("5f00::/16"),      // segment-routing SIDs, domain-internal
	netip.MustParsePrefix("fec0::/10"),      // site-local (deprecated, still routed on-site)
}

// embeddingV6 lists the IPv6 forms that carry an IPv4 address a gateway or the
// host stack forwards to, so the carried address is re-checked. Without this,
// 64:ff9b::a9fe:a9fe is the metadata service spelled as a "public" IPv6 address.
// v4-mapped (::ffff:a.b.c.d) never gets here: it is unmapped to IPv4 first.
var embeddingV6 = []struct {
	prefix netip.Prefix
	offset int // byte offset of the embedded IPv4 inside the 16 bytes
}{
	{netip.MustParsePrefix("64:ff9b::/96"), 12},    // well-known NAT64 prefix
	{netip.MustParsePrefix("::ffff:0:0:0/96"), 12}, // IPv4-translated
	{netip.MustParsePrefix("::/96"), 12},           // IPv4-compatible (deprecated)
	{netip.MustParsePrefix("2002::/16"), 2},        // 6to4
}

// IsPrivateIP reports whether ip is an address an outbound call must not reach
// unless the operator vouched for it: loopback, link-local (incl. the cloud
// metadata service 169.254.169.254), multicast, unspecified, RFC1918 / ULA, the
// other IPv4 and IPv6 ranges that are not globally reachable (CGNAT,
// benchmarking, documentation, "this network", reserved, Teredo, site-local,
// discard-only, ORCHID), and any IPv6 form that embeds such an IPv4. A nil or
// malformed ip is treated as private (fail-closed).
func IsPrivateIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	return isPrivateAddr(addr.Unmap())
}

func isPrivateAddr(a netip.Addr) bool {
	if a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() ||
		a.IsMulticast() || a.IsUnspecified() || a.IsPrivate() {
		return true
	}
	if a.Is4() {
		return inAnyPrefix(a, nonPublicV4)
	}
	if inAnyPrefix(a, nonPublicV6) {
		return true
	}
	b := a.As16()
	for _, e := range embeddingV6 {
		if e.prefix.Contains(a) {
			// The extracted address is IPv4, so this recursion is one level deep.
			return isPrivateAddr(netip.AddrFrom4([4]byte(b[e.offset : e.offset+4])))
		}
	}
	return false
}

func inAnyPrefix(a netip.Addr, prefixes []netip.Prefix) bool {
	for _, p := range prefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// metadataAddrs are cloud credential and metadata endpoints that sit outside
// link-local space: EC2 metadata and the EKS Pod Identity agent over IPv6
// (ULA), and Alibaba Cloud metadata (CGNAT).
var metadataAddrs = []netip.Addr{
	netip.MustParseAddr("fd00:ec2::254"),
	netip.MustParseAddr("fd00:ec2::23"),
	netip.MustParseAddr("100.100.100.200"),
}

// reachableOnlyByCIDR reports whether ip is a link-local or metadata address:
// one a vouched host name does not cover. Vouching a name trusts the
// operator's private network, but whoever controls the name's DNS (or any
// subdomain, as name entries are suffix-matched) decides where it resolves,
// so the name alone must not reach the metadata service. An operator who
// means such an address lists a CIDR entry covering it.
func reachableOnlyByCIDR(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	return isLinkLocalOrMetadata(addr.Unmap())
}

// opaqueEmbeddingV6 are IPv6 ranges that may carry an IPv4 address to a
// gateway at a position this guard cannot read (see nonPublicV6): local-use
// NAT64 (operator-chosen prefix length) and Teredo (obfuscated client
// address). A vouched name never reaches them, since the carried address could
// be link-local; a CIDR entry covering one does.
var opaqueEmbeddingV6 = []netip.Prefix{
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001::/32"),
}

func isLinkLocalOrMetadata(a netip.Addr) bool {
	if a.IsLinkLocalUnicast() || slices.Contains(metadataAddrs, a) {
		return true
	}
	if a.Is4() {
		return false
	}
	if inAnyPrefix(a, opaqueEmbeddingV6) {
		return true
	}
	b := a.As16()
	for _, e := range embeddingV6 {
		if e.prefix.Contains(a) {
			return isLinkLocalOrMetadata(netip.AddrFrom4([4]byte(b[e.offset : e.offset+4])))
		}
	}
	return false
}

// isCIDREntry reports whether a private-host allowlist entry is a CIDR range
// rather than a host name. A host name never contains '/'.
func isCIDREntry(entry string) bool { return strings.Contains(entry, "/") }

// ValidatePrivateHostAllowlist checks the CIDR entries of a private-host
// allowlist, so a typo fails at config load instead of silently never matching
// (the dial guard skips a malformed range: fail-closed, but invisible). A
// host-name entry may be any string (a suffix to match), except an IP literal
// in link-local or metadata space: a host entry never admits one, so it would
// silently do nothing, and the error names the CIDR form that does.
func ValidatePrivateHostAllowlist(entries []string) error {
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if !isCIDREntry(e) {
			if a, ok := ipLiteral(e); ok && isLinkLocalOrMetadata(a) {
				return fmt.Errorf("entry %q is a link-local or cloud metadata address, which a host entry never admits; list it as a CIDR range (%s) if this host must reach it", e, SingleAddressCIDR(a))
			}
			continue
		}
		if _, err := netip.ParsePrefix(e); err != nil {
			return fmt.Errorf("entry %q is not a valid CIDR range (want e.g. 100.64.0.0/10 or 100.101.102.103/32): %v", e, err)
		}
	}
	return nil
}

// The modes of a private-host allowlist (LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST_MODE).
const (
	// PrivateHostAllowlistModeAny accepts host-name and CIDR entries: a name
	// entry vouches for whatever its DNS answers. The default.
	PrivateHostAllowlistModeAny = "any"
	// PrivateHostAllowlistModeCIDROnly accepts CIDR entries only, so no
	// private address is ever admitted on the say-so of a DNS answer.
	PrivateHostAllowlistModeCIDROnly = "cidr_only"
)

// ValidatePrivateHostAllowlistMode checks entries against mode, after
// ValidatePrivateHostAllowlist's own checks. In cidr_only mode every entry
// must be a CIDR range: a host name is refused, and so is an IP literal, which
// the guard suffix-matches as a name (the error names the /32 or /128 that
// admits the same address). An empty mode is the default; any other value is
// refused, so a typo cannot quietly leave names trusted.
func ValidatePrivateHostAllowlistMode(mode string, entries []string) error {
	switch mode {
	case "", PrivateHostAllowlistModeAny:
		return nil
	case PrivateHostAllowlistModeCIDROnly:
	default:
		return fmt.Errorf("unknown mode %q (want %s or %s)", mode, PrivateHostAllowlistModeAny, PrivateHostAllowlistModeCIDROnly)
	}
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" || isCIDREntry(e) {
			continue
		}
		if a, ok := ipLiteral(e); ok {
			return fmt.Errorf("entry %q is not a CIDR range, and %s admits only CIDR ranges; write it as %s", e, PrivateHostAllowlistModeCIDROnly, SingleAddressCIDR(a))
		}
		return fmt.Errorf("entry %q is a host name, and %s admits only CIDR ranges (a name would trust its DNS answer)", e, PrivateHostAllowlistModeCIDROnly)
	}
	return nil
}

// Policy is the operator's private-address policy, held by every exemption
// the operator configures: the HTTP and hooks private-host allowlists, the
// hosts of the operator's own remote peers, and its MCP servers. Mode is
// LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST_MODE; under cidr_only no exemption may
// rest on a DNS answer, wherever it is configured.
type Policy struct {
	Mode string
}

// CIDROnly reports whether no private address may be admitted by name.
func (p Policy) CIDROnly() bool { return p.Mode == PrivateHostAllowlistModeCIDROnly }

// ValidateAllowlist checks one private-host allowlist: its entries
// (ValidatePrivateHostAllowlist) and, against the mode, their kind.
func (p Policy) ValidateAllowlist(entries []string) error {
	if err := ValidatePrivateHostAllowlist(entries); err != nil {
		return err
	}
	return ValidatePrivateHostAllowlistMode(p.Mode, entries)
}

// VouchEntryForHost is VouchEntryForHost under the policy: under cidr_only a
// host name is not vouched for (ok false), since that would trust its DNS; an
// IP literal still is, as its exact address.
func (p Policy) VouchEntryForHost(host string) (string, bool) {
	if _, isIP := ipLiteral(host); !isIP && p.CIDROnly() {
		return "", false
	}
	return VouchEntryForHost(host), true
}

// ipLiteral parses host as an IP address, in brackets or with a zone or not,
// unmapped to IPv4 where it is one.
func ipLiteral(host string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return netip.Addr{}, false
	}
	return a.WithZone("").Unmap(), true
}

// SingleAddressCIDR is the allowlist entry that admits exactly a: a.b.c.d/32
// or an IPv6 /128.
func SingleAddressCIDR(a netip.Addr) string {
	a = a.WithZone("").Unmap()
	return netip.PrefixFrom(a, a.BitLen()).String()
}

// VouchEntryForHost is the private-host allowlist entry that vouches for the
// host of a URL an operator configured: the host name itself, or, for an IP
// literal, that exact address as a CIDR entry. The operator named the address,
// not a name whose DNS someone else controls, so even a link-local or
// metadata address stays reachable.
func VouchEntryForHost(host string) string {
	if a, ok := ipLiteral(host); ok {
		return SingleAddressCIDR(a)
	}
	return host
}

// splitAllowlist separates an operator vouch list into host-name entries
// (suffix-matched against the dialed host) and CIDR entries (matched against
// each resolved address). A malformed CIDR is dropped: it can never match.
func splitAllowlist(entries []string) (hosts []string, cidrs []netip.Prefix) {
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if !isCIDREntry(e) {
			hosts = append(hosts, e)
			continue
		}
		if p, err := netip.ParsePrefix(e); err == nil {
			cidrs = append(cidrs, p.Masked())
		}
	}
	return hosts, cidrs
}

// ipAllowed reports whether ip falls inside one of the operator's CIDR entries.
func ipAllowed(ip net.IP, cidrs []netip.Prefix) bool {
	if len(cidrs) == 0 {
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	return ok && inAnyPrefix(addr.Unmap(), cidrs)
}

// IPLiteralAllowed reports whether host is an IP literal inside one of the CIDR
// entries of a private-host allowlist. Authoring-time checks use it so a def
// naming a tailnet IP is judged the way the dial guard will judge it.
func IPLiteralAllowed(host string, allowlist []string) bool {
	host = strings.Trim(host, "[]")
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	_, cidrs := splitAllowlist(allowlist)
	return ipAllowed(ip, cidrs)
}

// hostAllowed suffix-matches host against an operator vouch list (case- and
// trailing-dot-insensitive): an entry "internal.example" matches
// "internal.example" and "mcp.internal.example". Empty host / empty entries
// never match. Mirrors the HTTP tool's host matcher so the private-host
// allowlist means the same thing everywhere. CIDR entries are matched against
// resolved addresses (ipAllowed), never against the host name.
func hostAllowed(host string, allowlist []string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" {
		return false
	}
	for _, entry := range allowlist {
		entry = strings.ToLower(strings.TrimSuffix(entry, "."))
		if entry == "" || isCIDREntry(entry) {
			continue
		}
		if host == entry || strings.HasSuffix(host, "."+entry) {
			return true
		}
	}
	return false
}

// GuardedDialContext returns a DialContext that resolves the host and dials only
// public addresses, with a socket-level Control re-check after the OS resolves
// the address. allowPrivate lifts the block entirely (tests / an operator
// opt-out); privateHostAllowlist exempts what an operator has vouched is safe on
// a private network: a host-name entry (suffix-matched) exempts that host
// wherever it resolves except link-local and metadata addresses
// (reachableOnlyByCIDR), and a CIDR entry ("100.64.0.0/10") exempts only the
// resolved addresses inside the range, so a vouched range cannot be used to
// reach a private address outside it.
func GuardedDialContext(allowPrivate bool, privateHostAllowlist []string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return guardedDialContext(net.DefaultResolver, allowPrivate, privateHostAllowlist)
}

// ipResolver is the slice of *net.Resolver the guard uses; tests stub it to
// make a name resolve wherever the case needs.
type ipResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

func guardedDialContext(resolver ipResolver, allowPrivate bool, privateHostAllowlist []string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	exemptHosts, exemptCIDRs := splitAllowlist(privateHostAllowlist)
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		hostExempt := hostAllowed(host, exemptHosts)
		blocked := blockedFor(allowPrivate, hostExempt, exemptCIDRs)

		ips, err := resolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		var candidates []net.IPAddr
		for _, ip := range ips {
			if !blocked(ip.IP) {
				candidates = append(candidates, ip)
			}
		}
		if len(candidates) == 0 {
			if hostExempt && !allowPrivate {
				return nil, fmt.Errorf("blocked: %s resolves only to link-local or metadata addresses, which a vouched host name does not cover (an operator CIDR entry can allow one)", host)
			}
			return nil, fmt.Errorf("blocked: %s has no public addresses (got %d private)", host, len(ips))
		}
		d := net.Dialer{Timeout: 10 * time.Second, Control: socketControl(blocked)}
		var lastErr error
		for _, ip := range candidates {
			conn, derr := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if derr == nil {
				return conn, nil
			}
			lastErr = derr
		}
		return nil, lastErr
	}
}

// blockedFor returns the verdict for one dial: whether the guard refuses a
// resolved address. hostExempt is whether the dialed host matched a host-name
// entry of the operator's vouch list.
func blockedFor(allowPrivate, hostExempt bool, exemptCIDRs []netip.Prefix) func(net.IP) bool {
	return func(ip net.IP) bool {
		switch {
		case allowPrivate, ipAllowed(ip, exemptCIDRs):
			return false
		case hostExempt:
			return reachableOnlyByCIDR(ip)
		default:
			return IsPrivateIP(ip)
		}
	}
}

// socketControl is the net.Dialer Control hook: it re-checks the address the
// socket is actually connecting to, with the same verdict as the pre-dial
// filter. A zoned IPv6 address (fe80::1%en0) is judged by its address; one
// that does not parse is refused, never let through.
func socketControl(blocked func(net.IP) bool) func(network, address string, c syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return fmt.Errorf("blocked: socket-level address %q is not host:port", address)
		}
		a, ok := ipLiteral(host)
		if !ok {
			return fmt.Errorf("blocked: socket-level address %q is not an IP address", host)
		}
		if blocked(net.IP(a.AsSlice())) {
			return fmt.Errorf("blocked: socket-level address %s is private", host)
		}
		return nil
	}
}

// NewGuardedClient returns an *http.Client that BLOCKS private-IP dials (subject
// to privateHostAllowlist) and bounds redirects — each hop re-dials through the
// guard, so a 302 to an internal/metadata IP is refused too. A pinned request
// (see Pin) follows no redirect. For callers that always want the block (the
// MCP-HTTP client when the operator opts in).
func NewGuardedClient(timeout time.Duration, privateHostAllowlist []string) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext: GuardedDialContext(false, privateHostAllowlist),
			// Go's default is no limit: a connection would stay open until the
			// remote closed it, even after the client was dropped.
			IdleConnTimeout: 90 * time.Second,
		},
		CheckRedirect: RedirectPolicy(5),
	}
}
