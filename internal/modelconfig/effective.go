package modelconfig

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// Where an effective entry comes from.
const (
	SourceYAML       = "yaml"
	SourceDeployment = "deployment"
	SourceTenant     = "tenant"
)

// Problem is one entry that cannot work, named by its path in the document
// ("tiers.middle"). Saving a layer that causes one is refused; one that
// appears later (the operator removed an alias, or tightened the policy) fails
// the runs that need the entry, with this reason.
type Problem struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

func (p Problem) Error() string { return p.Path + ": " + p.Message }

// Effective is the merged configuration one tenant's runs resolve against. It
// is immutable: every reader shares it.
type Effective struct {
	// Config is the operator's config with the model blocks replaced by the
	// merged ones. Its Pricing holds the operator's prices only (YAML and the
	// deployment layer); a tenant's are in TenantPricing.
	Config *config.Config
	// TenantPricing prices the calls the tenant's own key paid for.
	TenantPricing config.PricingConfig
	// Policy is the tenant's.
	Policy Policy

	listOrder     map[string]bool            // tier
	userListOrder map[string]map[string]bool // user tier → tier
	sources       map[string]string
	problems      map[string]string
	layered       bool
}

// Layered reports whether any stored layer changed the operator's YAML.
func (e *Effective) Layered() bool { return e.layered }

// ListOrder reports whether the library list of tier runs in the order it is
// written, rather than in provider_priority order (RFC IU §4.2). True for a
// list a stored layer set, unless that layer or a later one sets
// provider_priority. Someone who puts a provider first in a list expects it to
// run first, and with the priority walk a provider the priority leaves out is
// never tried at all.
func (e *Effective) ListOrder(tier string) bool { return e.listOrder[tier] }

// UserTierListOrder is ListOrder of a user tier's own list.
func (e *Effective) UserTierListOrder(userTier, tier string) bool {
	return e.userListOrder[userTier][tier]
}

// Source is the layer that last set the entry at path: "models.<name>",
// "tiers.<tier>", "user_tiers.<name>", "user_tiers.<name>.tiers.<tier>",
// "provider_priority", "defaults" or "pricing.<provider/model>".
func (e *Effective) Source(path string) string {
	if s := e.sources[path]; s != "" {
		return s
	}
	return SourceYAML
}

// Problems lists every broken entry, by path.
func (e *Effective) Problems() []Problem {
	out := make([]Problem, 0, len(e.problems))
	for p, m := range e.problems {
		out = append(out, Problem{Path: p, Message: m})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// TierProblem is why a run cannot resolve tier for userTier, or nil. Only the
// list the run would use is asked about: the user tier's own, else the library's.
func (e *Effective) TierProblem(userTier, tier string) error {
	if len(e.problems) == 0 {
		return nil
	}
	if ut, ok := e.Config.UserTiers[userTier]; ok {
		if err := e.problemAt("user_tiers." + userTier + ".provider_priority"); err != nil {
			return err
		}
		if len(ut.Tiers[tier]) > 0 {
			return e.problemAt("user_tiers." + userTier + ".tiers." + tier)
		}
	}
	if err := e.problemAt("tiers." + tier); err != nil {
		return err
	}
	return e.problemAt("provider_priority")
}

// ModelProblem is why a definition that names model (an alias or a literal)
// cannot resolve, or nil. Without it, an alias that a layer hid would be sent
// to the default provider as if it were a model's own name.
func (e *Effective) ModelProblem(model string) error {
	if model == "" {
		return nil
	}
	return e.problemAt("models." + model)
}

// DefaultsProblem is why the default model cannot be used, or nil.
func (e *Effective) DefaultsProblem() error { return e.problemAt("defaults") }

func (e *Effective) problemAt(path string) error {
	if m, ok := e.problems[path]; ok {
		return Problem{Path: path, Message: m}
	}
	return nil
}

// Build merges the layers over base. It never fails: an entry that cannot work
// becomes a Problem, because a tenant's other tiers must keep running. base is
// not modified. A nil layer is one that changes nothing.
func Build(base *config.Config, deployment, tenant *Layer, policy Policy) *Effective {
	e := &Effective{
		Config: base, Policy: policy,
		listOrder: map[string]bool{}, userListOrder: map[string]map[string]bool{},
		sources: map[string]string{}, problems: map[string]string{},
	}
	if deployment.Empty() && tenant.Empty() {
		return e
	}
	e.layered = true
	c := *base
	c.Models = cloned(base.Models)
	c.Tiers = cloned(base.Tiers)
	c.UserTiers = cloned(base.UserTiers)
	for name, ut := range c.UserTiers {
		ut.Tiers = cloned(ut.Tiers)
		c.UserTiers[name] = ut
	}
	c.Pricing.Models = cloned(base.Pricing.Models)
	e.Config = &c

	b := &builder{e: e, known: base.KnownProviderIDs(), hidden: map[string]string{}}
	b.apply(deployment, SourceDeployment)
	b.apply(tenant, SourceTenant)
	b.check()
	return e
}

func cloned[K comparable, V any](m map[K]V) map[K]V {
	if m == nil {
		return map[K]V{}
	}
	return maps.Clone(m)
}

type builder struct {
	e     *Effective
	known map[string]bool
	// hidden is each alias a layer hid and nothing set again → who hid it.
	hidden map[string]string
}

// problem records the first thing wrong at path: later ones usually follow
// from it.
func (b *builder) problem(path, format string, args ...any) {
	if _, dup := b.e.problems[path]; !dup {
		b.e.problems[path] = fmt.Sprintf(format, args...)
	}
}

func (b *builder) apply(l *Layer, source string) {
	if l.Empty() {
		return
	}
	c := b.e.Config
	b.sizes(l)
	// Hide first: an entry a layer both hides and sets is a contradiction
	// (reported), and setting it is the safer reading.
	if l.Hide != nil {
		b.hide(l, source)
	}
	for name, a := range l.Models {
		path := "models." + name
		b.checkAlias(path, name, a, source)
		c.Models[name] = a.ref()
		delete(b.hidden, name)
		b.e.sources[path] = source
	}
	if len(l.ProviderPriority) > 0 {
		c.ProviderPriority = slices.Clone(l.ProviderPriority)
		b.e.sources["provider_priority"] = source
		clear(b.e.listOrder) // the lists inherited so far follow it
	}
	for tier, list := range l.Tiers {
		path := "tiers." + tier
		b.checkList(path, tier, list, source)
		c.Tiers[tier] = candidates(list)
		b.e.sources[path] = source
		b.e.listOrder[tier] = len(l.ProviderPriority) == 0
	}
	for name, ut := range l.UserTiers {
		b.userTier(name, ut, source)
	}
	if l.Defaults != nil {
		b.defaults(*l.Defaults, source)
	}
	if l.Pricing != nil {
		b.pricing(*l.Pricing, source)
	}
}

func (b *builder) sizes(l *Layer) {
	for _, s := range []struct {
		path   string
		n, max int
	}{
		{"models", len(l.Models), MaxAliases},
		{"user_tiers", len(l.UserTiers), maxUserTiers},
	} {
		if s.n > s.max {
			b.problem(s.path, "%d entries, and the limit is %d", s.n, s.max)
		}
	}
	if l.Pricing != nil && len(l.Pricing.Models) > maxPrices {
		b.problem("pricing", "%d prices, and the limit is %d", len(l.Pricing.Models), maxPrices)
	}
}

func (b *builder) hide(l *Layer, source string) {
	c := b.e.Config
	for _, name := range l.Hide.Models {
		path := "models." + name
		if _, set := l.Models[name]; set {
			b.problem(path, "the same layer both sets and hides it")
			continue
		}
		ref, ok := c.Models[name]
		if !ok {
			// Gone since: there is nothing left to hide, but a definition
			// naming it is still broken.
			b.hidden[name] = source
			continue
		}
		b.checkShadow(path, ref, source)
		delete(c.Models, name)
		b.hidden[name] = source
		b.e.sources[path] = source
	}
	for _, tier := range l.Hide.Tiers {
		if _, set := l.Tiers[tier]; set {
			b.problem("tiers."+tier, "the same layer both sets and hides it")
			continue
		}
		delete(c.Tiers, tier)
		b.e.sources["tiers."+tier] = source
	}
	for _, name := range l.Hide.UserTiers {
		path := "user_tiers." + name
		if _, set := l.UserTiers[name]; set {
			b.problem(path, "the same layer both sets and hides it")
			continue
		}
		if name == "default" {
			b.problem(path, "the default user tier cannot be hidden: a run that names no user tier uses it")
			continue
		}
		delete(c.UserTiers, name)
		delete(b.e.userListOrder, name)
		b.e.sources[path] = source
	}
}

// checkShadow refuses to replace or hide an operator alias this layer must not
// touch: one that makes an agent run as code (a tenant's layer may not decide
// that either way), and one of a kind the layers do not carry yet.
func (b *builder) checkShadow(path string, was config.ModelRef, source string) {
	if source == SourceTenant && was.Provider != "" && !tenantDrivers[driverOf(b.e.Config, was.Provider)] {
		b.problem(path, "the operator's alias of this name runs on provider %q, which a tenant may not replace or hide", was.Provider)
	}
	if was.Kind != "" && was.Kind != config.ModelKindChat {
		b.problem(path, "the alias it replaces or hides is kind: %s, and only chat models can be changed here", was.Kind)
	}
}

func (b *builder) checkAlias(path, name string, a Alias, source string) {
	if msg := badName(name); msg != "" {
		b.problem(path, "%s", msg)
	}
	if was, ok := b.e.Config.Models[name]; ok {
		b.checkShadow(path, was, source)
	}
	if a.Provider == "" {
		b.problem(path, "provider is required")
		return
	}
	if (a.Model == "") == (a.ModelPattern == "") {
		b.problem(path, "exactly one of model and model_pattern is required")
	}
	if a.ModelPattern != "" {
		if _, err := pathMatch(a.ModelPattern); err != nil {
			b.problem(path, "invalid model_pattern %q: %v", a.ModelPattern, err)
		}
	}
	if a.Kind != "" && a.Kind != config.ModelKindChat {
		b.problem(path, "kind %q: only chat models can be configured here", a.Kind)
	}
	b.checkUse(path, a.Provider, a.Model, a.ModelPattern, source)
}

// checkUse asks whether source's layer may name a concrete model.
func (b *builder) checkUse(path, provider, model, pattern, source string) {
	if !b.known[provider] {
		b.problem(path, "unknown provider %q", provider)
		return
	}
	if source != SourceTenant {
		return
	}
	if d := driverOf(b.e.Config, provider); !tenantDrivers[d] {
		b.problem(path, "provider %q (driver %q) cannot be used in a tenant's configuration", provider, d)
		return
	}
	if msg := b.e.Policy.refuses(provider, model, pattern); msg != "" {
		b.problem(path, "%s", msg)
	}
}

func (b *builder) checkList(path, tier string, list []Candidate, source string) {
	if !config.ValidTierName(tier) {
		b.problem(path, "unknown tier: want one of low, middle, high")
	}
	if len(list) == 0 {
		b.problem(path, "the list is empty: name at least one model, or hide the tier")
	}
	if len(list) > maxCandidates {
		b.problem(path, "%d models, and the limit is %d", len(list), maxCandidates)
	}
	for i, cand := range list {
		switch {
		case cand.Model == "":
			b.problem(path, "entry %d names no model", i+1)
		case cand.Provider != "":
			// The pair as it will run: a model that is an alias's name is
			// expanded even beside a provider (config.ExpandModelAlias).
			p, m, pattern := config.ExpandModelAlias(b.e.Config.Models, cand.Provider, cand.Model)
			b.checkUse(path, p, m, pattern, source)
		case source == SourceTenant:
			// An alias the tenant did not define itself is still a choice of
			// the tenant's, so it is held to the policy too. One missing here
			// may be reported by check, after every layer is applied.
			if ref, ok := b.e.Config.Models[cand.Model]; ok && ref.Provider != "" {
				b.checkUse(path, ref.Provider, ref.Model, ref.ModelPattern, source)
			}
		}
	}
}

func (b *builder) userTier(name string, in UserTier, source string) {
	c := b.e.Config
	path := "user_tiers." + name
	if msg := badName(name); msg != "" {
		b.problem(path, "%s", msg)
	}
	ut := c.UserTiers[name]
	ut.Tiers = cloned(ut.Tiers)
	order := b.e.userListOrder[name]
	if order == nil {
		order = map[string]bool{}
		b.e.userListOrder[name] = order
	}
	if len(in.ProviderPriority) > 0 {
		ut.ProviderPriority = slices.Clone(in.ProviderPriority)
		b.e.sources[path+".provider_priority"] = source
		clear(order)
	}
	for tier, list := range in.Tiers {
		p := path + ".tiers." + tier
		b.checkList(p, tier, list, source)
		ut.Tiers[tier] = candidates(list)
		b.e.sources[p] = source
		order[tier] = len(in.ProviderPriority) == 0
	}
	if in.FallbackOnError != nil {
		ut.FallbackOnError = *in.FallbackOnError
	}
	for _, f := range []struct {
		name string
		in   *int
		out  *int
		max  int
	}{
		{"max_fallback_attempts", in.MaxFallbackAttempts, &ut.MaxFallbackAttempts, 20},
		{"retry_attempts", in.RetryAttempts, &ut.RetryAttempts, 5},
		{"rate_limit_cooldown_ms", in.RateLimitCooldownMs, &ut.RateLimitCooldownMs, 600_000},
	} {
		if f.in == nil {
			continue
		}
		if *f.in < 0 || *f.in > f.max {
			b.problem(path+"."+f.name, "must be between 0 and %d", f.max)
			continue
		}
		*f.out = *f.in
	}
	c.UserTiers[name] = ut
	b.e.sources[path] = source
}

// defaults merges the default model. The result is always a concrete pair:
// config.ResolveAgentDefModel reads defaults.model as a model's own name.
func (b *builder) defaults(d Defaults, source string) {
	c := b.e.Config
	b.e.sources["defaults"] = source
	provider, model := d.Provider, d.Model
	if model == "" {
		if provider != "" {
			b.problem("defaults", "a provider needs a model beside it: the inherited model belongs to provider %q", c.Defaults.Provider)
		}
		return
	}
	if ref, ok := c.Models[model]; ok {
		if ref.ModelPattern != "" {
			b.problem("defaults", "%q is a pattern alias: the default needs a named model", model)
			return
		}
		if ref.Kind != "" && ref.Kind != config.ModelKindChat {
			b.problem("defaults", "models.%s is kind: %s, and the default must be a chat model", model, ref.Kind)
			return
		}
		model = ref.Model
		if provider == "" {
			provider = ref.Provider
		}
	} else if _, gone := b.hidden[model]; gone {
		b.problem("defaults", "alias %q is hidden", model)
		return
	}
	if provider == "" {
		b.problem("defaults", "%q is not an alias: name its provider too", d.Model)
		return
	}
	b.checkUse("defaults", provider, model, "", source)
	c.Defaults = config.Defaults{Provider: provider, Model: model}
}

func (b *builder) pricing(p Pricing, source string) {
	dst := &b.e.Config.Pricing
	if source == SourceTenant {
		b.e.TenantPricing = config.PricingConfig{Models: map[string]config.ModelPrice{}}
		dst = &b.e.TenantPricing
	}
	if !validCurrency(p.Currency) {
		b.problem("pricing.currency", "%q is not a three-letter currency code", p.Currency)
	}
	inherited := dst.DefaultCurrency()
	if p.Currency != "" && p.Currency != inherited {
		// Prices already in the table were written in the old default; name
		// it on each, so changing the default does not re-read them.
		for k, mp := range dst.Models {
			if mp.Currency == "" {
				mp.Currency = inherited
				dst.Models[k] = mp
			}
		}
		dst.Currency = p.Currency
	}
	for key, pr := range p.Models {
		path := "pricing." + key
		provider, model, ok := strings.Cut(key, "/")
		switch {
		case !ok || model == "":
			b.problem(path, "a price is keyed provider/model, with the model's own name rather than an alias")
		case !b.known[provider]:
			b.problem(path, "unknown provider %q", provider)
		}
		for _, v := range []float64{pr.Input, pr.Output, pr.CacheWrite, pr.CacheWriteLong, pr.CacheRead, pr.PerMinute,
			pr.PerMillionChars, pr.PerPiece, pr.ImageInput, pr.ImageOutput} {
			if v < 0 {
				b.problem(path, "a price cannot be negative")
			}
		}
		if !validCurrency(pr.Currency) {
			b.problem(path, "%q is not a three-letter currency code", pr.Currency)
		}
		dst.Models[key] = config.ModelPrice(pr)
		b.e.sources[path] = source
	}
}

// check looks at the merged result, where an entry of one layer may be broken
// by another: a tier naming an alias the tenant hid, or one that the operator
// has since removed from the YAML.
func (b *builder) check() {
	c := b.e.Config
	for name, by := range b.hidden {
		b.problem("models."+name, "the %s configuration hides this alias", by)
	}
	for i, p := range c.ProviderPriority {
		if !b.known[p] {
			b.problem("provider_priority", "entry %d: unknown provider %q", i+1, p)
		}
	}
	for tier, list := range c.Tiers {
		b.checkMerged("tiers."+tier, list)
	}
	if _, ok := c.UserTiers["default"]; len(c.UserTiers) > 0 && !ok {
		b.problem("user_tiers.default", "a default user tier is required once any user tier exists: a run that names none uses it")
	}
	for name, ut := range c.UserTiers {
		for i, p := range ut.ProviderPriority {
			if !b.known[p] {
				b.problem("user_tiers."+name+".provider_priority", "entry %d: unknown provider %q", i+1, p)
			}
		}
		for tier, list := range ut.Tiers {
			b.checkMerged("user_tiers."+name+".tiers."+tier, list)
		}
	}
}

func (b *builder) checkMerged(path string, list []config.TierCandidate) {
	for _, cand := range list {
		if err := b.e.Config.CheckModelKind(cand.Model, config.ModelKindChat); err != nil {
			b.problem(path, "%v", err)
			continue
		}
		if by, gone := b.hidden[cand.Model]; gone {
			b.problem(path, "it names alias %q, which the %s configuration hides", cand.Model, by)
			continue
		}
		if _, isAlias := b.e.Config.Models[cand.Model]; isAlias {
			if m, bad := b.e.problems["models."+cand.Model]; bad {
				b.problem(path, "alias %q: %s", cand.Model, m)
			}
			continue
		}
		if cand.Provider == "" && cand.Model != "" {
			b.problem(path, "%q is not a model alias: define it under models, or name its provider", cand.Model)
		}
	}
}

// Caused lists the problems of e that are not in without, the same
// configuration built without one layer: the ones that layer answers for.
func Caused(e, without *Effective) []Problem {
	var out []Problem
	for _, p := range e.Problems() {
		if without.problems[p.Path] != p.Message {
			out = append(out, p)
		}
	}
	return out
}

func pathMatch(glob string) (bool, error) { return path.Match(glob, "") }

func badName(name string) string {
	switch {
	case strings.TrimSpace(name) == "":
		return "the name is empty"
	case len(name) > maxNameLen:
		return fmt.Sprintf("the name is longer than %d characters", maxNameLen)
	case strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r == 0x7f }):
		return "the name holds a control character"
	}
	return ""
}

func validCurrency(c string) bool {
	return c == "" || len(c) == 3 && strings.Trim(c, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == ""
}
