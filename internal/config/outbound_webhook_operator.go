package config

import (
	"fmt"
	"reflect"

	"gopkg.in/yaml.v3"
)

// OutboundWebhooksConfig is `outbound_webhooks`: the operator's bounds on the
// outbound webhooks tenants write (RFC HX §7).
type OutboundWebhooksConfig struct {
	// Hosts, when set, are the only hosts a definition may name: a host
	// matches an entry exactly or as a sub-domain of it. Unset, any public
	// host; a private or metadata address is refused when a request is made,
	// whatever this list holds. Bare host names.
	Hosts []string `yaml:"hosts,omitempty"`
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
	return nil
}
