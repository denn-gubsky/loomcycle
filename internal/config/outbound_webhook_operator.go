package config

import (
	"fmt"
	"reflect"

	"gopkg.in/yaml.v3"

	"github.com/denn-gubsky/loomcycle/internal/netguard"
)

// OutboundWebhooksConfig is `outbound_webhooks`: the operator's bounds on the
// outbound webhooks tenants write (RFC HX §7).
type OutboundWebhooksConfig struct {
	// Hosts, when set, are the only hosts a definition may name: a host
	// matches an entry exactly or as a sub-domain of it. Unset, any public
	// host; a private or metadata address is refused when a request is made,
	// whatever this list holds. Bare host names.
	Hosts []string `yaml:"hosts,omitempty"`
	// PrivateHostAllowlist names hosts (suffix-matched, or CIDR ranges, like
	// http_private_host_allowlist) an outbound webhook may reach although
	// they resolve to a private, loopback or link-local address. Every
	// outbound webhook request dials through the private-address guard,
	// whoever wrote the definition; this is the operator's exception list.
	PrivateHostAllowlist []string `yaml:"private_host_allowlist,omitempty"`
}

func (o *OutboundWebhooksConfig) UnmarshalYAML(n *yaml.Node) error {
	if err := strictKeys(n, "outbound_webhooks", nil, reflect.TypeOf(*o)); err != nil {
		return err
	}
	type plain OutboundWebhooksConfig
	return n.Decode((*plain)(o))
}

func validateOutboundWebhooks(o OutboundWebhooksConfig) error {
	seen := map[string]bool{}
	for i, h := range o.Hosts {
		if !validBareHost(h) {
			return fmt.Errorf("outbound_webhooks.hosts[%d]: %q is not a bare host name (lowercase, no scheme, port or path)", i, h)
		}
		if seen[h] {
			return fmt.Errorf("outbound_webhooks.hosts[%d]: %q is listed twice", i, h)
		}
		seen[h] = true
	}
	if err := netguard.ValidatePrivateHostAllowlist(o.PrivateHostAllowlist); err != nil {
		return fmt.Errorf("outbound_webhooks.private_host_allowlist: %w", err)
	}
	return nil
}
