package modelconfig

import (
	"cmp"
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
	hidden        map[string]hiddenAlias // hidden by a layer, and not set again
	newUserTiers  map[string]bool
	overCode      map[string]bool // a tenant's aliases of names that ran code
	own           map[string]OwnProvider
	brokenOwn     map[string]OwnProvider
	layered       bool
}

// hiddenAlias is an alias a layer took away.
type hiddenAlias struct {
	by string
	// beside: the name was an alias next to an explicit provider too. A stored
	// alias is not one there, so hiding it leaves such a pair alone.
	beside bool
}

// hides says which layer hides alias name for a definition that names it, with
// an explicit provider or without.
func (e *Effective) hides(provider, name string) (by string, ok bool) {
	h, ok := e.hidden[name]
	return h.by, ok && (provider == "" || h.beside)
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

// UserTierAnyProvider reports whether a stored layer made this user tier. One
// of those without a provider_priority limits no agent; the YAML's does.
func (e *Effective) UserTierAnyProvider(userTier string) bool { return e.newUserTiers[userTier] }

// AliasOverCode reports that a definition naming only name ran its code on the
// default provider until the tenant made the name an alias.
func (e *Effective) AliasOverCode(name string) bool { return e.overCode[name] }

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
// list the run would use is asked about (the user tier's own, else the
// library's), and an order only where that list follows it. An empty userTier
// is the default one.
func (e *Effective) TierProblem(userTier, tier string) error {
	if len(e.problems) == 0 {
		return nil
	}
	if userTier == "" {
		userTier = "default"
	}
	path := "user_tiers." + userTier
	ut, own := e.Config.UserTiers[userTier], false
	if own = len(ut.Tiers[tier]) > 0; own {
		if err := e.problemAt(path + ".tiers." + tier); err != nil || e.UserTierListOrder(userTier, tier) {
			return err
		}
	} else {
		// A hidden user tier brought back without the list it had.
		if err := e.problemAt(path + ".tiers." + tier); err != nil {
			return err
		}
		if err := e.problemAt("tiers." + tier); err != nil {
			return err
		}
	}
	switch {
	case len(ut.ProviderPriority) > 0:
		return e.problemAt(path + ".provider_priority")
	case own || !e.ListOrder(tier):
		return e.problemAt("provider_priority")
	}
	return nil
}

// ModelProblem is why a definition that names model (an alias or a literal),
// with or without a provider, cannot resolve, or nil. Without it, an alias that
// a layer hid would be sent on as if it were a model's own name.
func (e *Effective) ModelProblem(provider, model string) error {
	if err := e.problemAt("providers." + provider); err != nil {
		return err
	}
	if model == "" {
		return nil
	}
	if by, gone := e.hides(provider, model); gone {
		return Problem{Path: "models." + model, Message: "the " + by + " configuration hides this alias"}
	}
	if provider != "" && e.Config.Models[model].Stored {
		return nil // a stored alias has no part in a name beside a provider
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
		hidden: map[string]hiddenAlias{}, newUserTiers: map[string]bool{}, overCode: map[string]bool{},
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

	b := &builder{e: e, known: base.KnownProviderIDs(), gone: gone{
		models: map[string]config.ModelRef{}, tiers: map[string][]config.TierCandidate{}, userTiers: map[string]config.UserTier{},
	}}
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
	// was holds the aliases as they stood before the layer being applied,
	// those an earlier layer hid included. What a list ran on before this
	// layer is read with it: with the aliases as this layer leaves them, a
	// layer that also retargets the alias of a code provider would make a list
	// that runs code look like one that does not.
	was map[string]config.ModelRef
	// wasTiers is the same for the library's lists, which a user tier without
	// its own runs.
	wasTiers map[string][]config.TierCandidate
	gone     gone
}

// gone is what earlier layers hid. Bringing a name back is a change of what it
// was, not a new entry: an agent that names it ran on the old one.
type gone struct {
	models    map[string]config.ModelRef
	tiers     map[string][]config.TierCandidate
	userTiers map[string]config.UserTier
}

// problem records the first thing wrong at path: later ones usually follow
// from it.
func (b *builder) problem(path, format string, args ...any) {
	if _, dup := b.e.problems[path]; !dup {
		b.e.problems[path] = fmt.Sprintf(format, args...)
	}
}

// replace forgets what was wrong with the entry at path: this layer sets or
// hides it, so an earlier layer's version no longer matters.
func (b *builder) replace(path string) { delete(b.e.problems, path) }

func (b *builder) apply(l *Layer, source string) {
	if l.Empty() {
		return
	}
	c := b.e.Config
	b.sizes(l)
	b.providers(l.Providers, source)
	b.was = maps.Clone(b.gone.models)
	maps.Copy(b.was, c.Models)
	b.wasTiers = maps.Clone(b.gone.tiers)
	maps.Copy(b.wasTiers, c.Tiers)
	// An entry a layer both hides and sets is a contradiction (reported), and
	// setting it is the safer reading.
	hide := Hide{}
	if l.Hide != nil {
		hide = *l.Hide
		b.hide(l, source)
	}
	both := func(path string, hidden []string, name string) {
		if slices.Contains(hidden, name) {
			b.problem(path, "the same layer both sets and hides it")
		}
	}
	for name, a := range l.Models {
		path := "models." + name
		b.replace(path)
		both(path, hide.Models, name)
		b.checkAlias(path, name, a, source)
		was, had := b.was[name]
		// What ran the name before: the alias's provider or, for no alias or one
		// that names none, the default below the tenant's own (which merges
		// after this).
		b.e.overCode[name] = source == SourceTenant && RunsCode(c, cmp.Or(was.Provider, c.Defaults.Provider))
		c.Models[name] = a.ref(was, had)
		delete(b.e.hidden, name)
		b.e.sources[path] = source
	}
	if len(l.ProviderPriority) > 0 {
		b.replace("provider_priority")
		b.checkPriority("provider_priority", l.ProviderPriority, source)
		for _, list := range c.Tiers {
			b.checkRunsCode("provider_priority", list, source)
		}
		for _, ut := range c.UserTiers {
			if len(ut.ProviderPriority) > 0 {
				continue // its own order decides
			}
			for _, list := range ut.Tiers {
				b.checkRunsCode("provider_priority", list, source)
			}
		}
		c.ProviderPriority = slices.Clone(l.ProviderPriority)
		b.e.sources["provider_priority"] = source
		clear(b.e.listOrder) // the lists inherited so far follow it
	}
	for tier, list := range l.Tiers {
		path := "tiers." + tier
		b.replace(path)
		both(path, hide.Tiers, tier)
		b.checkRunsCode(path, b.wasTiers[tier], source)
		b.checkList(path, tier, list, source)
		c.Tiers[tier] = candidates(list)
		b.e.sources[path] = source
		b.e.listOrder[tier] = len(l.ProviderPriority) == 0
	}
	for name, ut := range l.UserTiers {
		b.userTier(name, ut, source)
		both("user_tiers."+name, hide.UserTiers, name)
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
			continue
		}
		b.replace(path)
		ref, ok := c.Models[name]
		if !ok {
			if _, already := b.e.hidden[name]; !already {
				b.e.hidden[name] = hiddenAlias{by: source}
			}
			// Gone since: there is nothing left to hide, but a definition
			// naming it is still broken.
			continue
		}
		b.checkShadow(path, ref, "", source)
		_, beside := ref.BesideProvider()
		b.e.hidden[name] = hiddenAlias{by: source, beside: beside}
		b.gone.models[name] = ref
		delete(c.Models, name)
		b.e.sources[path] = source
	}
	for _, tier := range l.Hide.Tiers {
		if _, set := l.Tiers[tier]; set {
			continue
		}
		b.replace("tiers." + tier)
		b.checkRunsCode("tiers."+tier, c.Tiers[tier], source)
		if list, ok := c.Tiers[tier]; ok {
			b.gone.tiers[tier] = list
		}
		delete(c.Tiers, tier)
		delete(b.e.listOrder, tier)
		b.e.sources["tiers."+tier] = source
	}
	for _, name := range l.Hide.UserTiers {
		path := "user_tiers." + name
		if _, set := l.UserTiers[name]; set {
			continue
		}
		if name == "default" {
			b.problem(path, "the default user tier cannot be hidden: a run that names no user tier uses it")
			continue
		}
		b.replace(path)
		for tier, list := range c.UserTiers[name].Tiers {
			b.checkRunsCode(path, list, source)
			b.replace(path + ".tiers." + tier)
		}
		for _, f := range []string{"provider_priority", "fallback_on_error", "max_fallback_attempts", "retry_attempts", "rate_limit_cooldown_ms"} {
			b.replace(path + "." + f)
		}
		delete(b.e.newUserTiers, name)
		if ut, ok := c.UserTiers[name]; ok {
			b.gone.userTiers[name] = ut
		}
		delete(c.UserTiers, name)
		delete(b.e.userListOrder, name)
		b.e.sources[path] = source
	}
}

// checkRunsCode refuses a tenant's change to a list, its order or the default
// model where that may run agents as code. Whether an agent is code is the operator's
// decision either way: a prompt agent must not become code, and a code agent's
// source must not be sent to a model as a prompt.
func (b *builder) checkRunsCode(path string, was []config.TierCandidate, source string) {
	if source != SourceTenant {
		return
	}
	for _, cand := range was {
		if p, _, _ := config.ExpandModelAlias(b.was, cand.Provider, cand.Model); RunsCode(b.e.Config, p) {
			b.problem(path, "the operator's configuration here runs agents as code (provider %q), which a tenant may not change", p)
			return
		}
	}
}

// checkPriority holds an order to what source may use. A tenant's order picks
// among the entries of lists it inherits, so a provider it may not name in a
// list is not one it may put first either. Which of a provider's models those
// inherited lists hold stays the operator's choice.
func (b *builder) checkPriority(path string, order []string, source string) {
	for i, p := range order {
		if msg := b.refusesProvider(p, source); msg != "" {
			b.problem(path, "entry %d: %s", i+1, msg)
		}
	}
}

// checkShadow refuses to replace or hide an operator alias this layer must not
// touch: one that runs agents as code (checkRunsCode), and one that something
// other than an agent calls. to is the kind it would become, "" when hidden: a
// speech or media alias may only become another of its kind (checkService).
func (b *builder) checkShadow(path string, was config.ModelRef, to, source string) {
	if source == SourceTenant && RunsCode(b.e.Config, was.Provider) {
		b.problem(path, "the operator's alias of this name runs agents as code (provider %q), which a tenant may not change", was.Provider)
	}
	switch {
	case was.Kind == "" || was.Kind == config.ModelKindChat:
	case !serviceKind(was.Kind):
		b.problem(path, "the alias it replaces or hides is kind: %s, and only chat, speech, transcription and media models can be changed here", was.Kind)
	case to == "":
		b.problem(path, "the alias is kind: %s and cannot be hidden, because the operator's settings name it: point it at another model", was.Kind)
	case to != was.Kind:
		b.problem(path, "the alias it replaces is kind: %s: give the new one that kind", was.Kind)
	}
}

// serviceKind reports a kind that the operator's speech, transcription and media
// settings name an alias of.
func serviceKind(kind string) bool {
	return kind == config.ModelKindSynthesizer || kind == config.ModelKindTranscriber || config.IsMediaKind(kind)
}

// checkService holds such an alias to what config load holds the YAML's to: a
// named model, on a driver that does what the settings ask of it.
func (b *builder) checkService(path, name string, a Alias, source string) {
	if b.was[name].Kind != a.Kind {
		b.problem(path, "the operator's configuration has no alias of this name with kind: %s, so nothing would use it", a.Kind)
		return
	}
	if a.Model == "" {
		b.problem(path, "a kind: %s alias must name its model", a.Kind)
		return
	}
	if b.refusesProvider(a.Provider, source) != "" {
		return // checkUse says why
	}
	driver, baseURL := a.Provider, ""
	if p, ok := b.e.Config.Providers[a.Provider]; ok {
		driver, baseURL = p.Driver, p.BaseURL
	}
	if config.IsMediaKind(a.Kind) {
		for _, profile := range b.mediaProfiles(name) {
			makes := b.e.Config.Media.Profiles[profile].Makes
			switch drivers := config.MediaDrivers(makes); {
			case !slices.Contains(drivers, driver):
				b.problem(path, "media profile %q makes %s, and provider %q on the %q driver does not (drivers that do: %s)",
					profile, makes, a.Provider, driver, strings.Join(drivers, ", "))
			case makes == config.MediaMakesSound && baseURL == "":
				b.problem(path, "media profile %q makes sound, which OpenAI itself does not: name a provider with a base_url", profile)
			}
		}
		return
	}
	if driver != "openai" {
		b.problem(path, "provider %q is on the %q driver, and only a provider on the openai driver serves kind: %s", a.Provider, driver, a.Kind)
	}
}

// mediaProfiles are the media profiles that use the alias name, in name order.
func (b *builder) mediaProfiles(name string) []string {
	m := b.e.Config.Media
	return slices.DeleteFunc(m.ProfileNames(), func(p string) bool { return m.Profiles[p].Model != name })
}

func (b *builder) checkAlias(path, name string, a Alias, source string) {
	if msg := badName(name); msg != "" {
		b.problem(path, "%s", msg)
	}
	if was, ok := b.was[name]; ok {
		b.checkShadow(path, was, cmp.Or(a.Kind, config.ModelKindChat), source)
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
	switch {
	case serviceKind(a.Kind):
		b.checkService(path, name, a, source)
	case a.Kind != "" && a.Kind != config.ModelKindChat:
		b.problem(path, "kind %q: only chat, speech, transcription and media models can be configured here", a.Kind)
	}
	b.checkUse(path, a.Provider, a.Model, a.ModelPattern, source)
}

// checkUse asks whether source's layer may name a concrete model.
func (b *builder) checkUse(path, provider, model, pattern, source string) {
	if msg := b.refusesProvider(provider, source); msg != "" {
		b.problem(path, "%s", msg)
		return
	}
	if source != SourceTenant {
		return
	}
	if b.e.isOwn(provider) { // the policy is about the operator's
		if pattern != "" {
			b.problem(path, "a model of your own provider must be named: a model_pattern is matched against a model list the server does not keep for it")
		}
		return
	}
	if msg := b.e.Policy.refuses(provider, model, pattern); msg != "" {
		b.problem(path, "%s", msg)
	}
}

// refusesProvider is why source's layer may not name provider, or "".
func (b *builder) refusesProvider(provider, source string) string {
	if msg, broken := b.e.problems["providers."+provider]; broken {
		return fmt.Sprintf("provider %q: %s", provider, msg)
	}
	switch {
	case !b.known[provider]:
		return fmt.Sprintf("unknown provider %q", provider)
	case source != SourceTenant:
		return ""
	case !tenantMayUse(b.e.Config, provider):
		return fmt.Sprintf("provider %q (driver %q) cannot be used in a tenant's configuration", provider, DriverOf(b.e.Config, provider))
	case b.e.isOwn(provider):
		return ""
	}
	return b.e.Policy.refusesProvider(provider)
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
			// The pair as it will run: the name of a YAML alias is expanded
			// even beside a provider (config.ExpandModelAlias).
			p, m, pattern := config.ExpandModelAlias(b.e.Config.Models, cand.Provider, cand.Model)
			b.checkUse(path, p, m, pattern, source)
		default:
			// An alias the tenant did not define itself is still a choice of
			// the tenant's, so it is held to the policy too. One missing here
			// is reported by check, after every layer is applied.
			ref, ok := b.e.Config.Models[cand.Model]
			switch {
			case ok && ref.Provider == "":
				b.problem(path, "alias %q names no provider, so it cannot run on its own: name one beside it", cand.Model)
			case ok && !ref.Stored:
				b.checkUse(path, ref.Provider, ref.Model, ref.ModelPattern, source)
			case ok && source == SourceTenant && b.e.Source("models."+cand.Model) != SourceTenant:
				b.checkUse(path, ref.Provider, ref.Model, ref.ModelPattern, source)
			}
		}
	}
}

func (b *builder) userTier(name string, in UserTier, source string) {
	c := b.e.Config
	path := "user_tiers." + name
	ut, had := c.UserTiers[name]
	if !had {
		b.e.newUserTiers[name] = true
		b.replace(path)
		for tier, list := range b.gone.userTiers[name].Tiers {
			b.checkRunsCode(path+".tiers."+tier, list, source)
		}
	}
	if msg := badName(name); msg != "" {
		b.problem(path, "%s", msg)
	} else if !had && strings.Contains(name, ".") {
		b.problem(path, "a user tier's name cannot hold a dot")
	}
	ut.Tiers = cloned(ut.Tiers)
	order := b.e.userListOrder[name]
	if order == nil {
		order = map[string]bool{}
		b.e.userListOrder[name] = order
	}
	if len(in.ProviderPriority) > 0 {
		b.replace(path + ".provider_priority")
		b.checkPriority(path+".provider_priority", in.ProviderPriority, source)
		for tier, list := range b.wasTiers {
			if len(ut.Tiers[tier]) == 0 {
				b.checkRunsCode(path+".provider_priority", list, source)
			}
		}
		for _, list := range ut.Tiers {
			b.checkRunsCode(path+".provider_priority", list, source)
		}
		ut.ProviderPriority = slices.Clone(in.ProviderPriority)
		b.e.sources[path+".provider_priority"] = source
		clear(order)
	}
	for tier, list := range in.Tiers {
		p := path + ".tiers." + tier
		b.replace(p)
		// Without a list of its own the user tier runs the library's.
		was := ut.Tiers[tier]
		if len(was) == 0 {
			was = b.wasTiers[tier]
		}
		b.checkRunsCode(p, was, source)
		b.checkRunsCode(p, b.gone.userTiers[name].Tiers[tier], source)
		b.checkList(p, tier, list, source)
		ut.Tiers[tier] = candidates(list)
		b.e.sources[p] = source
		order[tier] = len(in.ProviderPriority) == 0
	}
	if in.FallbackOnError != nil {
		p := path + ".fallback_on_error"
		b.replace(p)
		// Turned on over a list that also names a code provider, a failed
		// model call would send a prompt agent's run there. No tier asks about
		// this path, so the value is not taken rather than only reported.
		if *in.FallbackOnError && !ut.FallbackOnError {
			for tier, list := range b.wasTiers {
				if len(ut.Tiers[tier]) == 0 {
					b.checkRunsCode(p, list, source)
				}
			}
			for _, list := range ut.Tiers {
				b.checkRunsCode(p, list, source)
			}
		}
		if _, refused := b.e.problems[p]; !refused {
			ut.FallbackOnError = *in.FallbackOnError
		}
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
		b.replace(path + "." + f.name)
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
	b.replace("defaults")
	b.checkRunsCode("defaults", []config.TierCandidate{{Provider: c.Defaults.Provider, Model: c.Defaults.Model}}, source)
	provider, model := d.Provider, d.Model
	if model == "" {
		if provider != "" {
			b.problem("defaults", "a provider needs a model beside it: the inherited model belongs to provider %q", c.Defaults.Provider)
		}
		return
	}
	ref, ok := c.Models[model]
	if ok && provider != "" {
		ref, ok = ref.BesideProvider()
	}
	if ok {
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
	} else if _, gone := b.e.hides(provider, model); gone {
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
		// A price that names no currency is in the operator's, as every other
		// amount the tenant is shown.
		b.e.TenantPricing = config.PricingConfig{Currency: dst.Currency, Models: map[string]config.ModelPrice{}}
		dst = &b.e.TenantPricing
	}
	b.replace("pricing.currency")
	if !validCurrency(p.Currency) {
		b.problem("pricing.currency", "%q is not a three-letter currency code", p.Currency)
	}
	inherited := dst.DefaultCurrency()
	if p.Currency != "" && p.Currency != inherited {
		if source != SourceTenant && b.mediaLimits() {
			b.problem("pricing.currency", "the money limits on generated media are amounts in %s: change the currency in the YAML, with those limits", inherited)
		}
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
		b.replace(path)
		provider, model, ok := strings.Cut(key, "/")
		switch {
		case !ok || model == "":
			b.problem(path, "a price is keyed provider/model, with the model's own name rather than an alias")
		case !b.known[provider]:
			b.problem(path, "%s", b.refusesProvider(provider, source))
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
		if source != SourceTenant && pr.Currency != "" && pr.Currency != inherited && b.mediaLimits() && b.isMedia(provider, model) {
			b.problem(path, "the money limits on generated media are amounts in %s, and could not count this model's cost in %s", inherited, pr.Currency)
		}
		dst.Models[key] = config.ModelPrice(pr)
		b.e.sources[path] = source
	}
}

// mediaLimits reports whether generated media is configured here, which counts
// money against limits written in the operator's default currency.
func (b *builder) mediaLimits() bool {
	m := b.e.Config.Media
	return m != nil && len(m.Profiles) > 0
}

func (b *builder) isMedia(provider, model string) bool {
	for _, ref := range b.e.Config.Models {
		if ref.Provider == provider && ref.Model == model && config.IsMediaKind(ref.Kind) {
			return true
		}
	}
	return false
}

// check looks at the merged result, where an entry of one layer may be broken
// by another: a tier naming an alias the tenant hid, or one that the operator
// has since removed from the YAML.
func (b *builder) check() {
	c := b.e.Config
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
	b.checkMediaPrices()
}

// checkMediaPrices holds the prices of media models to what the money limits on
// generation can count: amounts in the operator's currency. A model a layer chose
// must have such a price while a limit is in force, as config load asks of the
// YAML's.
func (b *builder) checkMediaPrices() {
	c := b.e.Config
	if !b.mediaLimits() {
		return
	}
	want := c.Pricing.DefaultCurrency()
	for name, ref := range c.Models {
		if !config.IsMediaKind(ref.Kind) || ref.Model == "" {
			continue
		}
		key := ref.Provider + "/" + ref.Model
		theirs, priced := b.e.TenantPricing.CurrencyOf(ref.Provider, ref.Model)
		if priced && theirs != want {
			b.problem("pricing."+key, "the money limits on generated media are amounts in %s, and could not count this model's cost in %s", want, theirs)
		}
		if !ref.Stored || !c.Media.CapsMoney() || len(b.mediaProfiles(name)) == 0 {
			continue
		}
		// On an operator's provider the operator's price is needed whoever pays:
		// the tenant's key may be gone at the next call.
		if b.e.isOwn(ref.Provider) {
			if !priced || theirs != want {
				b.problem("models."+name, "a money limit on generated media is in force, so %q needs a price in %s: add it under pricing (0 for a model that costs nothing)", key, want)
			}
		} else if cur, ok := c.Pricing.CurrencyOf(ref.Provider, ref.Model); !ok || cur != want {
			b.problem("models."+name, "a money limit on generated media is in force, and the deployment has no price in %s for %q: an operator adds it to the deployment's prices", want, key)
		}
	}
}

func (b *builder) checkMerged(path string, list []config.TierCandidate) {
	for _, cand := range list {
		if err := b.e.Config.CheckModelKind(cand.Model, config.ModelKindChat); err != nil {
			b.problem(path, "%v", err)
			continue
		}
		if by, gone := b.e.hides(cand.Provider, cand.Model); gone {
			b.problem(path, "it names alias %q, which the %s configuration hides", cand.Model, by)
			continue
		}
		// The operator's own list names a provider whose id the tenant also
		// took: which one is meant is not a guess to make with a tenant's text.
		if p, _, _ := config.ExpandModelAlias(b.e.Config.Models, cand.Provider, cand.Model); p != "" {
			if m, bad := b.e.problems["providers."+p]; bad {
				b.problem(path, "provider %q: %s", p, m)
				continue
			}
		}
		if cand.Provider != "" {
			continue
		}
		if _, isAlias := b.e.Config.Models[cand.Model]; isAlias {
			if m, bad := b.e.problems["models."+cand.Model]; bad {
				b.problem(path, "alias %q: %s", cand.Model, m)
			}
			continue
		}
		if cand.Model != "" {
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
