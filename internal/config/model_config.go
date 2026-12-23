package config

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// ModelConfigConfig is the `model_config:` block (RFC IU): what the model
// configuration stored while the service runs may do.
type ModelConfigConfig struct {
	// TenantPolicy is what a tenant may change, unless an admin stored a
	// policy for that tenant.
	TenantPolicy ModelTenantPolicy `yaml:"tenant_policy,omitempty"`
}

// ModelTenantPolicy is one policy with only the fields that were set: the
// `model_config.tenant_policy:` block, and the per-tenant document in the
// store. A list is a pointer because an empty one means "none", which must not
// be read as the default "all".
type ModelTenantPolicy struct {
	// SelfService lets a tenant operator edit its tenant's configuration.
	// Default true. An admin always may.
	SelfService *bool `yaml:"self_service,omitempty" json:"self_service,omitempty"`
	// Providers are the operator's providers a tenant's configuration may
	// name, as globs. Default all.
	Providers *[]string `yaml:"providers,omitempty" json:"providers,omitempty"`
	// Models are the models it may name on them, as globs matched against the
	// model and against provider/model. Default all.
	Models *[]string `yaml:"models,omitempty" json:"models,omitempty"`
	// OwnProviders lets a tenant add endpoints of its own. Default false.
	OwnProviders *bool `yaml:"own_providers,omitempty" json:"own_providers,omitempty"`
	// OperatorKey is "allow" (the default) or "deny": whether the tenant's
	// runs may spend the operator's provider keys.
	OperatorKey string `yaml:"operator_key,omitempty" json:"operator_key,omitempty"`
}

// UnmarshalYAML refuses a null and an unknown key. Either would leave a field
// unset, and an unset list allows everything: `models:` with nothing after it,
// or `modles: []`, would do the opposite of what its writer meant.
func (p *ModelTenantPolicy) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: model_config.tenant_policy must be a mapping", n.Line)
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		switch k.Value {
		case "self_service", "providers", "models", "own_providers", "operator_key":
		default:
			return fmt.Errorf("line %d: model_config.tenant_policy: unknown field %q", k.Line, k.Value)
		}
		if v.Tag == "!!null" {
			return fmt.Errorf("line %d: model_config.tenant_policy.%s is empty: leave it out for the default, or use [] for none", k.Line, k.Value)
		}
	}
	type plain ModelTenantPolicy
	return n.Decode((*plain)(p))
}

// Validate checks the values that are set.
func (p ModelTenantPolicy) Validate() error {
	switch p.OperatorKey {
	case "", "allow", "deny":
	default:
		return fmt.Errorf("operator_key %q: want allow or deny", p.OperatorKey)
	}
	for _, l := range []struct {
		name string
		list *[]string
	}{{"providers", p.Providers}, {"models", p.Models}} {
		if l.list == nil {
			continue
		}
		if len(*l.list) > 200 {
			return fmt.Errorf("%s: %d entries, and the limit is 200", l.name, len(*l.list))
		}
		for i, g := range *l.list {
			if strings.TrimSpace(g) == "" {
				return fmt.Errorf("%s[%d]: empty", l.name, i)
			}
		}
	}
	return nil
}
