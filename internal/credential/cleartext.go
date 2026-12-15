package credential

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/netguard"
)

// CleartextPolicy is the operator's private-host allowlist
// (LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST and its _MODE) as it governs a
// restricted credential sent over plain http (RFC IG). An http allowed_urls
// entry, and the send it covers, puts the secret on the wire unencrypted; the
// operator accepts that risk for a network segment by listing the host. There
// is no second list.
//
// The zero value names no host, so it admits no http at all.
type CleartextPolicy struct {
	// Allowlist is the operator's private-host allowlist as configured.
	Allowlist []string
	// CIDROnly is the allowlist's cidr_only mode: no host name qualifies,
	// only an IP literal inside a listed range.
	CIDROnly bool
}

// HostQualifies reports whether a credential may be sent to host over http.
//
// A host name qualifies only when an entry names it EXACTLY (case- and
// trailing-dot-insensitive). The allowlist itself suffix-matches names for the
// SSRF guard, but a suffix entry such as "internal" vouches that a whole zone
// may be reached, not that every name in it is a place a secret may travel in
// the clear. An IP literal qualifies when it is inside a listed CIDR range.
// Under cidr_only only an IP literal can qualify.
func (p CleartextPolicy) HostQualifies(host string) bool {
	if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		return netguard.IPLiteralAllowed(host, p.Allowlist)
	}
	if p.CIDROnly {
		return false
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" {
		return false
	}
	for _, e := range p.Allowlist {
		e = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(e), "."))
		if e != "" && !strings.Contains(e, "/") && e == host {
			return true
		}
	}
	return false
}

// check is the refusal canonicalURL gives an http URL whose host does not
// qualify. It names the host, so an operator can see what to list.
func (p CleartextPolicy) check(host string) error {
	if p.HostQualifies(host) {
		return nil
	}
	if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err != nil && p.CIDROnly {
		return fmt.Errorf("http is allowed only to a host on LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST; %q is a host name, and its mode cidr_only admits only an IP address inside a listed range", host)
	}
	return fmt.Errorf("http is allowed only to a host on LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST, named exactly or inside a listed range; %q is not on it", host)
}
