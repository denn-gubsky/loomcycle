package modelconfig

import (
	"fmt"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// Limits of a tenant's own provider (RFC IU §6).
const (
	MaxOwnProviders = 20
	maxURLLen       = 2048
	minContext      = 1_024
	maxContext      = 10_000_000
	minTimeoutMs    = 1_000
	maxTimeoutMs    = 600_000
)

// OwnProvider is an endpoint a tenant brought: the server calls BaseURL with
// the key the tenant stored under the name Credential, and with no other.
//
// The options are this short list on purpose. The operator's `providers:` entry
// can also name AWS credentials, files and capabilities; those are not a
// tenant's to set.
type OwnProvider struct {
	Driver  string `json:"driver"`
	BaseURL string `json:"base_url"`
	// Credential names a credential in the tenant's own scope. Empty is an
	// endpoint that takes no key.
	Credential string `json:"credential,omitempty"`
	// MaxContextTokens is the context window of its models, where it is not the
	// driver's.
	MaxContextTokens int `json:"max_context_tokens,omitempty"`
	HeaderTimeoutMs  int `json:"header_timeout_ms,omitempty"`
	IdleTimeoutMs    int `json:"idle_timeout_ms,omitempty"`
}

var (
	// No slash: a price is keyed provider/model.
	ownIDPattern      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	credentialPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

// Own is the tenant's own provider id, or false for one of the operator's. The
// error is why the tenant's entry of that name cannot be used: a run that names
// it is refused, and never sent to an operator's provider of the same name.
func (e *Effective) Own(id string) (OwnProvider, bool, error) {
	if err := e.problemAt("providers." + id); err != nil {
		return OwnProvider{}, false, err
	}
	p, ok := e.own[id]
	return p, ok, nil
}

// OwnProviders are the tenant's own providers that can be used, by id.
func (e *Effective) OwnProviders() map[string]OwnProvider { return maps.Clone(e.own) }

// HasOwn reports whether OwnProviders has any.
func (e *Effective) HasOwn() bool { return len(e.own) > 0 }

// BrokenOwn are the tenant's entries that cannot be used, by id: Own says why.
func (e *Effective) BrokenOwn() map[string]OwnProvider { return maps.Clone(e.brokenOwn) }

// isOwn reports whether id is an entry of the tenant's, usable or not.
func (e *Effective) isOwn(id string) bool {
	_, broken := e.problems["providers."+id]
	_, ok := e.own[id]
	return ok || broken
}

// providers takes in a layer's own providers. It runs before the blocks that
// name them.
func (b *builder) providers(in map[string]OwnProvider, source string) {
	if len(in) == 0 {
		return
	}
	c := b.e.Config
	c.Providers = cloned(c.Providers)
	known := maps.Clone(b.known)
	b.e.own, b.e.brokenOwn = map[string]OwnProvider{}, map[string]OwnProvider{}
	if len(in) > MaxOwnProviders {
		b.problem("providers", "%d entries, and the limit is %d", len(in), MaxOwnProviders)
	}
	for id, p := range in {
		path := "providers." + id
		b.e.sources[path] = source
		if msg := b.refusesOwn(id, p, source); msg != "" {
			b.problem(path, "%s", msg)
			b.e.brokenOwn[id] = p
			continue
		}
		b.e.own[id] = p
		c.Providers[id] = config.ProviderConfig{Driver: p.Driver, BaseURL: p.BaseURL}
		known[id] = true
	}
	b.known = known
	// An inherited order, of a user tier or for all, also says which providers it
	// may use, and could not name these: an inherited list with an alias the tenant
	// points at one would skip it without a word. The policy already allowed them.
	// They come first: such an alias is the only way one gets into that list, and
	// after the operator's the run would go on spending on those.
	// An order of the tenant's own replaces this one, and then says it itself. No
	// order at all is the resolver's default one, extended where that is chosen.
	ids := slices.Sorted(maps.Keys(b.e.own))
	if len(c.ProviderPriority) > 0 {
		c.ProviderPriority = slices.Concat(ids, c.ProviderPriority)
	}
	c.UserTiers = cloned(c.UserTiers)
	for name, ut := range c.UserTiers {
		if len(ut.ProviderPriority) > 0 {
			ut.ProviderPriority = slices.Concat(ids, ut.ProviderPriority)
			c.UserTiers[name] = ut
		}
	}
}

func (b *builder) refusesOwn(id string, p OwnProvider, source string) string {
	switch {
	case source != SourceTenant:
		return "only a tenant's configuration can add a provider: the deployment's are in the YAML"
	case b.known[id]:
		return fmt.Sprintf("%q is one of the operator's providers: choose another name", id)
	case !ownIDPattern.MatchString(id):
		return "the name must be 1 to 64 of a-z, 0-9, dot, dash and underscore, and start with a letter or a digit"
	case !b.e.Policy.OwnProviders:
		return "the operator does not let this tenant add its own providers"
	case !tenantDrivers[p.Driver]:
		return fmt.Sprintf("driver %q is not one of anthropic, openai, gemini, deepseek, ollama, vllm and llamacpp", p.Driver)
	case p.Credential != "" && !credentialPattern.MatchString(p.Credential):
		return "credential is not a credential's name"
	}
	if msg := badBaseURL(p.BaseURL); msg != "" {
		return msg
	}
	for _, f := range []struct {
		name      string
		v, lo, hi int
	}{
		{"max_context_tokens", p.MaxContextTokens, minContext, maxContext},
		{"header_timeout_ms", p.HeaderTimeoutMs, minTimeoutMs, maxTimeoutMs},
		{"idle_timeout_ms", p.IdleTimeoutMs, minTimeoutMs, maxTimeoutMs},
	} {
		if f.v != 0 && (f.v < f.lo || f.v > f.hi) {
			return fmt.Sprintf("%s must be between %d and %d", f.name, f.lo, f.hi)
		}
	}
	return ""
}

// badBaseURL is what is wrong with an address by its text. Where its name leads
// is asked at each connection, by the client that makes it.
func badBaseURL(raw string) string {
	if raw == "" {
		return "base_url is required"
	}
	if len(raw) > maxURLLen {
		return fmt.Sprintf("base_url is longer than %d characters", maxURLLen)
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return "base_url is not a URL" // the parse error quotes it, a password included
	case u.Scheme != "https":
		return "base_url must start with https://"
	case u.Hostname() == "":
		return "base_url names no host"
	case u.User != nil:
		return "base_url must not hold a user name or a password: store the key as a credential"
	case u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#"):
		return "base_url must not hold a query or a fragment"
	case u.Path != "" && path.Clean(u.Path) != strings.TrimSuffix(u.Path, "/") && u.Path != "/", u.RawPath != "":
		return "base_url must hold a plain path, without dots, doubled slashes or escapes"
	}
	return ""
}
