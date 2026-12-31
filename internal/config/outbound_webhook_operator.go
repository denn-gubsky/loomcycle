package config

import (
	"errors"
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
	// MaxPendingPerTenant is the most queued deliveries a tenant may have
	// waiting; a send past it is refused. Default 10000.
	MaxPendingPerTenant int `yaml:"max_pending_per_tenant,omitempty"`
	// DeliveredRetentionDays is how long a finished delivery's row is kept
	// (delivered, failed or dead). Default 30.
	DeliveredRetentionDays int `yaml:"delivered_retention_days,omitempty"`
	// Concurrency is how many deliveries a replica attempts at once, of which
	// one tenant has at most half. Default 16. Read at start.
	Concurrency int `yaml:"concurrency,omitempty"`
}

// Defaults of outbound_webhooks.
const (
	DefaultOutboundMaxPendingPerTenant = 10_000
	DefaultOutboundRetentionDays       = 30
)

// Resolved is the block with its defaults filled in.
func (o OutboundWebhooksConfig) Resolved() OutboundWebhooksConfig {
	if o.MaxPendingPerTenant == 0 {
		o.MaxPendingPerTenant = DefaultOutboundMaxPendingPerTenant
	}
	if o.DeliveredRetentionDays == 0 {
		o.DeliveredRetentionDays = DefaultOutboundRetentionDays
	}
	if o.Concurrency == 0 {
		o.Concurrency = DefaultOutboundMaxConcurrency
	}
	return o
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
	if o.MaxPendingPerTenant < 0 || o.DeliveredRetentionDays < 0 || o.Concurrency < 0 {
		return errors.New("outbound_webhooks: max_pending_per_tenant, delivered_retention_days and concurrency may not be negative")
	}
	if err := netguard.ValidatePrivateHostAllowlist(o.PrivateHostAllowlist); err != nil {
		return fmt.Errorf("outbound_webhooks.private_host_allowlist: %w", err)
	}
	return nil
}
