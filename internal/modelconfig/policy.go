package modelconfig

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// Whose key a tenant's runs may spend (Policy.OperatorKey).
const (
	OperatorKeyAllow = "allow"
	OperatorKeyDeny  = "deny"
)

// Policy is what the operator lets a tenant change (RFC IU §4.5). It limits
// what the tenant's own layer may name. The operator's YAML and deployment
// layer are the operator's choice and are not held to it, and neither is a
// model an agent definition pins, which `use model` rules cover.
type Policy struct {
	// SelfService: a tenant operator may edit its own layer. An admin always may.
	SelfService bool
	// Providers are the operator's providers a layer may name, by glob.
	Providers []string
	// Models are the models it may name on them, by glob, matched against the
	// model and against provider/model. `*` also matches a slash.
	Models []string
	// OwnProviders: the tenant may add its own endpoints.
	OwnProviders bool
	// OperatorKey is OperatorKeyAllow or OperatorKeyDeny.
	OperatorKey string
}

// DefaultPolicy is the policy where the operator set none (RFC IU Q2).
func DefaultPolicy() Policy {
	return Policy{SelfService: true, Providers: []string{"*"}, Models: []string{"*"}, OperatorKey: OperatorKeyAllow}
}

// With returns p with the fields set in over replaced.
func (p Policy) With(over config.ModelTenantPolicy) Policy {
	if over.SelfService != nil {
		p.SelfService = *over.SelfService
	}
	if over.Providers != nil {
		p.Providers = slices.Clone(*over.Providers)
	}
	if over.Models != nil {
		p.Models = slices.Clone(*over.Models)
	}
	if over.OwnProviders != nil {
		p.OwnProviders = *over.OwnProviders
	}
	if over.OperatorKey != "" {
		p.OperatorKey = over.OperatorKey
	}
	return p
}

// DecodePolicy reads a per-tenant policy document and returns it in canonical
// form. A null is refused: it would read as "not set", so `"models": null`
// would allow every model where its writer may have meant none.
func DecodePolicy(body []byte) (config.ModelTenantPolicy, []byte, error) {
	var none config.ModelTenantPolicy
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return none, nil, fmt.Errorf("%w: the policy: %v", ErrInvalidLayer, err)
	}
	if fields == nil {
		return none, nil, fmt.Errorf("%w: the policy must be a JSON object", ErrInvalidLayer)
	}
	for k, v := range fields {
		if string(v) == "null" {
			return none, nil, fmt.Errorf("%w: the policy: %s is null: leave it out for the default, or use [] for none", ErrInvalidLayer, k)
		}
	}
	var p config.ModelTenantPolicy
	if err := strictDecode(body, &p); err != nil {
		return none, nil, fmt.Errorf("%w: the policy: %v", ErrInvalidLayer, err)
	}
	if err := p.Validate(); err != nil {
		return none, nil, fmt.Errorf("%w: the policy: %v", ErrInvalidLayer, err)
	}
	out, err := json.Marshal(p)
	if err != nil {
		return none, nil, err
	}
	return p, out, nil
}

func anyGlob(globs []string, names ...string) bool {
	for _, g := range globs {
		for _, n := range names {
			if config.GlobMatch(g, n) {
				return true
			}
		}
	}
	return false
}

func (p Policy) refusesProvider(provider string) string {
	if !anyGlob(p.Providers, provider) {
		return fmt.Sprintf("the operator does not let this tenant use provider %q", provider)
	}
	return ""
}

// refuses says why the policy does not let a tenant layer name (provider,
// model), or "" when it does. pattern is a model_pattern alias's glob: which
// model it finds is not known here, so it is allowed only when every model of
// the provider is, or the policy lists that very glob.
func (p Policy) refuses(provider, model, pattern string) string {
	if msg := p.refusesProvider(provider); msg != "" {
		return msg
	}
	if pattern == "" {
		if !anyGlob(p.Models, model, provider+"/"+model) {
			return fmt.Sprintf("the operator does not let this tenant use model %q", provider+"/"+model)
		}
		return ""
	}
	for _, g := range p.Models {
		if g == "*" || g == provider+"/*" || g == pattern || g == provider+"/"+pattern {
			return ""
		}
	}
	return fmt.Sprintf("the operator limits which models this tenant may use, and which one the pattern %q finds is not known in advance: name a model", pattern)
}

// tenantDrivers are the wire drivers a tenant's layer may route to. code-js
// and mock are absent on purpose: whether an agent runs as code is decided by
// the provider it resolves to, so an alias onto code-js would turn a prompt
// agent into a code agent. A driver added later is refused until it is judged.
var tenantDrivers = map[string]bool{
	"anthropic": true, "openai": true, "gemini": true, "deepseek": true,
	"ollama": true, "vllm": true, "llamacpp": true,
}

// tenantMayUse says whether a tenant's layer may route to provider at all,
// before any policy. The id is asked about too: an agent on "code-js" runs as
// code whatever driver the config gives that id.
func tenantMayUse(c *config.Config, provider string) bool {
	return tenantDrivers[driverOf(c, provider)] && !RunsCode(c, provider)
}

// RunsCode reports whether an agent on provider runs as code.
func RunsCode(c *config.Config, provider string) bool {
	return provider == codeProvider || driverOf(c, provider) == codeProvider
}

const codeProvider = "code-js"

// driverOf is the wire driver behind provider id. A built-in that the config
// does not declare is served by the driver of its own name; the dev-only
// OAuth provider is not, and stays out of a tenant's reach.
func driverOf(c *config.Config, id string) string {
	if pc, ok := c.Providers[id]; ok {
		return strings.TrimSpace(pc.Driver)
	}
	if id == "ollama-local" {
		return "ollama"
	}
	return id
}
