package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// maxModelConfigAgents bounds how many agents a configuration view and a
// change's effect cover. Each stored definition is one read.
const maxModelConfigAgents = 500

// tenantsOwnAgents counts the agents in use that belong to a tenant: a change of
// the deployment's configuration can reach them, and tenantAgents of the shared
// tenant leaves them out.
func (s *Server) tenantsOwnAgents(ctx context.Context) (int, error) {
	rows, err := s.store.AgentDefListNames(ctx)
	n := 0
	for _, r := range rows {
		if r.TenantID != "" && r.ActiveDefID != "" && !r.ActiveRetired {
			n++
		}
	}
	return n, err
}

type namedAgent struct {
	name string
	def  config.AgentDef
}

// tenantAgents are the agents tenant's runs can name, by name: the operator's
// and the tenant's own.
func (s *Server) tenantAgents(ctx context.Context, tenant string) (defs []namedAgent, truncated bool, err error) {
	seen := map[string]bool{}
	for name := range s.cfg().Agents {
		seen[name] = true
	}
	rows, err := s.store.AgentDefListNames(ctx)
	if err != nil {
		return nil, false, err
	}
	for _, r := range rows {
		// A shared agent runs for every tenant, on that tenant's models.
		if (r.TenantID == tenant || r.TenantID == "") && r.ActiveDefID != "" && !r.ActiveRetired {
			seen[r.Name] = true
		}
	}
	names := make([]string, 0, len(seen))
	for n := range seen {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) > maxModelConfigAgents {
		names, truncated = names[:maxModelConfigAgents], true
	}
	for _, n := range names {
		if def, ok := s.lookupAgent(ctx, tenant, n); ok {
			defs = append(defs, namedAgent{n, def})
		}
	}
	return defs, truncated, nil
}

// usableProviders are the providers tenant's runs have a key for where the
// policy keeps the operator's from them, else nil: any.
func (s *Server) usableProviders(ctx context.Context, tenant string, models *modelconfig.Effective) map[string]bool {
	if models.Policy.OperatorKey != modelconfig.OperatorKeyDeny {
		return nil
	}
	out := map[string]bool{}
	for id := range models.Config.KnownProviderIDs() {
		out[id] = s.modelKeySource(ctx, tenant, id, models) != connector.ModelConfigKeyMissing
	}
	return out
}

// modelRoute is where a run of def goes first under models: the configured
// first choice, whatever is up at the moment, so the answer is the same each
// time it is asked. usable is usableProviders. problem is why such a run is
// refused.
func (s *Server) modelRoute(models *modelconfig.Effective, usable map[string]bool, name string, def config.AgentDef, userTier string) (provider, model, problem string) {
	if err := brokenRoute(models, def, userTier); err != nil {
		return "", "", err.Error()
	}
	if routesByTier(def) {
		if s.resolver == nil {
			return "", "", "no resolver is configured"
		}
		cascade := s.resolver.Cascade(s.tierRequest(models, def, name, userTier))
		if len(cascade) == 0 {
			return "", "", fmt.Sprintf("tier %q has no model on a provider this agent may use", def.Tier)
		}
		for _, c := range cascade {
			if usable == nil || usable[c.Provider] {
				return c.Provider, c.Model, ""
			}
		}
		return "", "", fmt.Sprintf("the tenant has no key for any provider of tier %q, and may not use the operator's", def.Tier)
	}
	provider, model, pattern, err := models.Config.ResolveAgentDefModel(name, def)
	if err != nil {
		return "", "", err.Error()
	}
	if usable != nil && !usable[provider] {
		return "", "", fmt.Sprintf("the tenant has no key for provider %q, and may not use the operator's", provider)
	}
	if pattern != "" {
		model = pattern
	}
	return provider, model, ""
}

func (s *Server) modelConfigAgent(models *modelconfig.Effective, usable map[string]bool, a namedAgent) connector.ModelConfigAgent {
	out := connector.ModelConfigAgent{Name: a.name}
	if routesByTier(a.def) {
		out.Tier = a.def.Tier
		out.Fixed = len(a.def.Models[a.def.Tier]) > 0
	} else if ref, ok := models.Config.Models[a.def.Model]; ok && (a.def.Provider == "" || !ref.Stored) {
		out.Alias = a.def.Model
	} else {
		out.Fixed = a.def.Provider != "" || a.def.Model != ""
	}
	out.Provider, out.Model, out.Problem = s.modelRoute(models, usable, a.name, a.def, "")
	return out
}

// modelConfigEffect is what a change does to the agents, and what it may still
// get wrong.
func (s *Server) modelConfigEffect(ctx context.Context, call modelConfigCall, c *modelconfig.Change) ([]connector.ModelConfigMove, []connector.ModelConfigIssue, error) {
	agents, truncated, err := s.tenantAgents(ctx, call.tenant)
	if err != nil {
		return nil, nil, err
	}
	var warnings []connector.ModelConfigIssue
	warn := func(path, format string, args ...any) {
		warnings = append(warnings, connector.ModelConfigIssue{Path: path, Message: fmt.Sprintf(format, args...)})
	}
	if truncated {
		warn("", "only the first %d agents were checked", maxModelConfigAgents)
	}

	if call.scope == store.ModelConfigDeployment {
		n, err := s.tenantsOwnAgents(ctx)
		if err != nil {
			return nil, nil, err
		}
		if n > 0 {
			warn("", "%d agent(s) that tenants made themselves were not checked", n)
		}
	}

	usableBefore, usableAfter := s.usableProviders(ctx, call.tenant, c.Before), s.usableProviders(ctx, call.tenant, c.After)
	type key struct{ userTier, from, to, reason string }
	groups := map[key]*connector.ModelConfigMove{}
	for _, ut := range sharedUserTiers(c.Before.Config.UserTiers, c.After.Config.UserTiers) {
		for _, a := range agents {
			fromP, fromM, was := s.modelRoute(c.Before, usableBefore, a.name, a.def, ut)
			toP, toM, reason := s.modelRoute(c.After, usableAfter, a.name, a.def, ut)
			k := key{ut, modelLabel(fromP, fromM), modelLabel(toP, toM), reason}
			if k.from == k.to && was == reason {
				continue
			}
			if groups[k] == nil {
				groups[k] = &connector.ModelConfigMove{UserTier: ut, From: k.from, To: k.to, Reason: reason}
			}
			groups[k].Agents = append(groups[k].Agents, a.name)
		}
	}
	moves := make([]connector.ModelConfigMove, 0, len(groups))
	for _, m := range groups {
		moves = append(moves, *m)
	}
	sort.Slice(moves, func(i, j int) bool {
		a, b := moves[i], moves[j]
		if a.UserTier != b.UserTier {
			return a.UserTier < b.UserTier
		}
		if a.From != b.From {
			return a.From < b.From
		}
		return a.To+a.Reason < b.To+b.Reason
	})
	for _, m := range moves {
		if m.To == "" && m.From != "" {
			under := ""
			if m.UserTier != "" {
				under = fmt.Sprintf(" under user tier %q", m.UserTier)
			}
			warn("", "%d agent(s) will be refused%s, %q among them: %s", len(m.Agents), under, m.Agents[0], m.Reason)
		}
	}

	warnings = append(warnings, s.modelConfigSupplyWarnings(ctx, call, c.After)...)
	hidden, err := s.hiddenTierTriggers(ctx, call, c)
	if err != nil {
		return nil, nil, err
	}
	warnings = append(warnings, hidden...)
	tenants := make([]string, 0, len(c.Broken))
	for t := range c.Broken {
		tenants = append(tenants, t)
	}
	sort.Strings(tenants)
	for _, t := range tenants {
		warnings = append(warnings, modelConfigIssues(t, c.Broken[t])...)
	}
	return moves, warnings, nil
}

// modelConfigSupplyWarnings name what this layer lists and cannot get: a model
// its provider does not list, and a tier none of whose models has a key.
func (s *Server) modelConfigSupplyWarnings(ctx context.Context, call modelConfigCall, models *modelconfig.Effective) []connector.ModelConfigIssue {
	if s.resolver == nil {
		return nil
	}
	var out []connector.ModelConfigIssue
	snap := s.resolver.Snapshot()
	keys := map[string]string{}
	keyOf := func(provider string) string {
		if _, ok := keys[provider]; !ok {
			keys[provider] = s.modelKeySource(ctx, call.tenant, provider, models)
		}
		return keys[provider]
	}
	unlisted := func(path, provider, model string) {
		a := snap[provider]
		listed := false
		for _, m := range a.Models {
			listed = listed || m.Listed
		}
		// What the operator's key can see says nothing about the tenant's.
		if model == "" || !a.Reachable || !listed || modelListed(a.Models, model) || keyOf(provider) == connector.ModelConfigKeyTenant {
			return
		}
		out = append(out, connector.ModelConfigIssue{Path: path, Message: fmt.Sprintf("%s does not list a model named %q", provider, model)})
	}
	list := func(path string, cands []config.TierCandidate) {
		usable := false
		for _, cand := range cands {
			p, m, _ := config.ExpandModelAlias(models.Config.Models, cand.Provider, cand.Model)
			if cand.Provider != "" {
				unlisted(path, p, m)
			}
			usable = usable || keyOf(p) != connector.ModelConfigKeyMissing
		}
		if len(cands) > 0 && !usable {
			out = append(out, connector.ModelConfigIssue{Path: path, Message: "none of its models can run: no key is stored for their providers"})
		}
	}
	mine := func(path string) bool { return models.Source(path) == call.scope }
	for name, ref := range models.Config.Models {
		if path := "models." + name; mine(path) {
			unlisted(path, ref.Provider, ref.Model)
		}
	}
	for tier, cands := range models.Config.Tiers {
		if path := "tiers." + tier; mine(path) {
			list(path, cands)
		}
	}
	for name, ut := range models.Config.UserTiers {
		for tier, cands := range ut.Tiers {
			if path := "user_tiers." + name + ".tiers." + tier; mine(path) {
				list(path, cands)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Path < out[j].Path || out[i].Path == out[j].Path && out[i].Message < out[j].Message
	})
	return out
}

// modelKeySource is whose key tenant's runs would call provider with. A user's
// own key is not counted: it serves that user alone.
func (s *Server) modelKeySource(ctx context.Context, tenant, provider string, models *modelconfig.Effective) string {
	if _, err := s.providerIn(models, tenant, provider); err != nil {
		return connector.ModelConfigKeyMissing
	}
	_, isOwn, _ := models.Own(provider)
	key := s.tenantKeySource(ctx, tenant, s.modelKeyName(models, provider))
	if key != connector.ModelConfigKeyMissing {
		return key
	}
	if isOwn || models.Policy.OperatorKey == modelconfig.OperatorKeyDeny || s.resolver != nil && s.resolver.OwnKeyOnly(provider) {
		return connector.ModelConfigKeyMissing
	}
	return connector.ModelConfigKeyOperator
}

// tenantKeySource is whether tenant holds the credential name, or needs none.
func (s *Server) tenantKeySource(ctx context.Context, tenant, name string) string {
	if name == "" {
		return connector.ModelConfigKeyNone
	}
	if s.credHolder != nil {
		ctx := tools.WithRunIdentity(ctx, tools.RunIdentityValue{TenantID: tenant})
		if _, _, ok := s.credHolder(ctx, tenant, "", "", name); ok {
			return connector.ModelConfigKeyTenant
		}
	}
	return connector.ModelConfigKeyMissing
}

// modelKeyName is the credential that holds the tenant's key for provider, ""
// for a provider that takes none.
func (s *Server) modelKeyName(models *modelconfig.Effective, provider string) string {
	if own, ok, _ := models.Own(provider); ok {
		return own.Credential
	}
	return s.providerKeyName(provider)
}

// hiddenTierTriggers names the schedules and webhooks that start runs under a
// user tier the change takes away: those runs will be refused.
func (s *Server) hiddenTierTriggers(ctx context.Context, call modelConfigCall, c *modelconfig.Change) ([]connector.ModelConfigIssue, error) {
	gone := map[string]bool{}
	for name := range c.Before.Config.UserTiers {
		if _, still := c.After.Config.UserTiers[name]; !still {
			gone[name] = true
		}
	}
	if len(gone) == 0 {
		return nil, nil
	}
	var out []connector.ModelConfigIssue
	note := func(kind, name, userTier, tenant string) {
		if !gone[userTier] || call.tenant != "" && tenant != call.tenant {
			return
		}
		issue := connector.ModelConfigIssue{Path: "user_tiers." + userTier, Message: fmt.Sprintf("%s %q starts runs under this user tier, and they will be refused", kind, name)}
		if call.scope == store.ModelConfigDeployment {
			issue.Tenant = tenant
		}
		out = append(out, issue)
	}
	for name, w := range s.cfg().Webhooks {
		note("webhook", name, w.UserTier, w.TenantID)
	}
	schedules, err := s.store.ScheduleDefListNames(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range schedules {
		if r.ActiveDefID == "" || call.tenant != "" && r.TenantID != call.tenant {
			continue
		}
		row, err := s.store.ScheduleDefGet(ctx, r.ActiveDefID)
		if err != nil {
			return nil, err
		}
		if !row.Retired {
			note("schedule", r.Name, storedUserTier(row.Definition), r.TenantID)
		}
	}
	webhooks, err := s.store.WebhookDefListNames(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range webhooks {
		if r.ActiveDefID == "" || call.tenant != "" && r.TenantID != call.tenant {
			continue
		}
		row, err := s.store.WebhookDefGet(ctx, r.ActiveDefID)
		if err != nil {
			return nil, err
		}
		if !row.Retired {
			note("webhook", r.Name, storedUserTier(row.Definition), r.TenantID)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Tenant+out[i].Path+out[i].Message < out[j].Tenant+out[j].Path+out[j].Message
	})
	return out, nil
}

func storedUserTier(definition json.RawMessage) string {
	var d struct {
		UserTier string `json:"user_tier"`
	}
	_ = json.Unmarshal(definition, &d) // an unreadable definition starts no run
	return d.UserTier
}

// sharedUserTiers are the user tiers both configurations have; "" stands for
// having none. Nothing runs yet under one a change adds, and one it takes away
// is reported by what still names it.
func sharedUserTiers(before, after map[string]config.UserTier) []string {
	if len(before) == 0 || len(after) == 0 {
		return []string{""}
	}
	var out []string
	for name := range after {
		if _, ok := before[name]; ok {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func modelLabel(provider, model string) string {
	if provider == "" && model == "" {
		return ""
	}
	return provider + "/" + model
}

// modelConfigProviders are the providers a layer may name. One that runs
// agents as code is not among them (modelconfig.CanRoute).
func (s *Server) modelConfigProviders(ctx context.Context, call modelConfigCall, models *modelconfig.Effective) []connector.ModelConfigProvider {
	reachable := map[string]*bool{}
	if s.resolver != nil {
		for id, a := range s.resolver.Snapshot() {
			up := a.Reachable
			reachable[id] = &up
		}
	}
	var out []connector.ModelConfigProvider
	broken := models.BrokenOwn()
	for id, p := range broken {
		// Listed with what is wrong: the tenant can still change it or take it out.
		_, _, err := models.Own(id)
		out = append(out, connector.ModelConfigProvider{ID: id, Driver: p.Driver, Key: s.tenantKeySource(ctx, call.tenant, p.Credential),
			KeyName: p.Credential, Own: true, Refused: ownProblem(err)})
	}
	for id := range models.Config.KnownProviderIDs() {
		if _, taken := broken[id]; taken || !modelconfig.CanRoute(models.Config, id) {
			continue
		}
		if _, err := s.providerIn(models, call.tenant, id); err != nil {
			continue // not built on this server: nothing could run on it
		}
		p := connector.ModelConfigProvider{ID: id, Driver: modelconfig.DriverOf(models.Config, id), Key: s.modelKeySource(ctx, call.tenant, id, models),
			KeyName: s.modelKeyName(models, id), Reachable: reachable[id]}
		if p.Key == connector.ModelConfigKeyTenant && s.resolver != nil && s.resolver.OwnKeyDecides(id) {
			up := true // the check failed for want of the operator's key, not the tenant's
			p.Reachable = &up
		}
		if call.scope == store.ModelConfigTenant {
			p.Refused = models.Refuses(id, "")
		}
		_, p.Own, _ = models.Own(id)
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func ownProblem(err error) string {
	var p modelconfig.Problem
	if errors.As(err, &p) {
		return p.Message
	}
	return ""
}

// modelConfigWire is a merged configuration in the API's shape.
func modelConfigWire(e *modelconfig.Effective) *connector.ModelConfigView {
	c := e.Config
	problems := map[string]string{}
	for _, p := range e.Problems() {
		problems[p.Path] = p.Message
	}
	list := func(path string, in []config.TierCandidate, listOrder bool) connector.ModelConfigList {
		out := connector.ModelConfigList{Candidates: []connector.ModelConfigCandidate{}, ListOrder: listOrder, Source: e.Source(path), Problem: problems[path]}
		for _, cand := range in {
			p, m, pattern := config.ExpandModelAlias(c.Models, cand.Provider, cand.Model)
			w := connector.ModelConfigCandidate{Provider: p, Model: m}
			if pattern != "" {
				w.Model = pattern
			}
			if ref, ok := c.Models[cand.Model]; ok && (cand.Provider == "" || !ref.Stored) {
				w.Alias, w.ModelOnly = cand.Model, cand.Provider != ""
			} else if cand.Provider == "" {
				// An alias that is gone: named, so the reader sees what is missing.
				w = connector.ModelConfigCandidate{Alias: cand.Model}
			}
			out.Candidates = append(out.Candidates, w)
		}
		return out
	}
	v := &connector.ModelConfigView{
		Models: map[string]connector.ModelConfigAlias{}, Tiers: map[string]connector.ModelConfigList{}, UserTiers: map[string]connector.ModelConfigUserTier{},
		ProviderPriority: nonNil(c.ProviderPriority), ProviderPrioritySource: e.Source("provider_priority"),
		Defaults: connector.ModelConfigDefault{Provider: c.Defaults.Provider, Model: c.Defaults.Model, Source: e.Source("defaults"), Problem: problems["defaults"]},
		Pricing:  connector.ModelConfigPricing{Currency: c.Pricing.DefaultCurrency(), Models: map[string]connector.ModelConfigPrice{}},
	}
	for name, ref := range c.Models {
		path := "models." + name
		if stt := c.Transcription.STT; stt != nil && stt.Model == name && ref.Provider == "" {
			ref.Provider = stt.Provider // such an alias may leave it to transcription.stt
		}
		v.Models[name] = connector.ModelConfigAlias{Provider: ref.Provider, Model: ref.Model, ModelPattern: ref.ModelPattern, Kind: ref.Kind,
			Source: e.Source(path), Problem: problems[path]}
	}
	for tier, cands := range c.Tiers {
		v.Tiers[tier] = list("tiers."+tier, cands, e.ListOrder(tier))
	}
	for name, ut := range c.UserTiers {
		path := "user_tiers." + name
		w := connector.ModelConfigUserTier{Tiers: map[string]connector.ModelConfigList{}, ProviderPriority: ut.ProviderPriority,
			FallbackOnError: ut.FallbackOnError, MaxFallbackAttempts: ut.MaxFallbackAttempts, RetryAttempts: ut.RetryAttempts,
			RateLimitCooldownMs: ut.RateLimitCooldownMs, Source: e.Source(path)}
		for tier, cands := range ut.Tiers {
			w.Tiers[tier] = list(path+".tiers."+tier, cands, e.UserTierListOrder(name, tier))
		}
		v.UserTiers[name] = w
	}
	// A tenant's price first: it is the one its own key's calls are costed at.
	for pair, p := range e.TenantPricing.Models {
		v.Pricing.Models[pair] = modelConfigPrice(p, modelconfig.SourceTenant, e.TenantPricing.Currency)
	}
	for pair, p := range c.Pricing.Models {
		if _, own := v.Pricing.Models[pair]; !own {
			v.Pricing.Models[pair] = modelConfigPrice(p, e.Source("pricing."+pair), "")
		}
	}
	return v
}

// modelConfigPrice names the currency only where it is not the view's own.
func modelConfigPrice(p config.ModelPrice, source, currency string) connector.ModelConfigPrice {
	if p.Currency != "" {
		currency = p.Currency
	}
	return connector.ModelConfigPrice{Input: p.Input, Output: p.Output, CacheWrite: p.CacheWrite, CacheWriteLong: p.CacheWriteLong, CacheRead: p.CacheRead,
		PerMinute: p.PerMinute, PerMillionChars: p.PerMillionChars, PerPiece: p.PerPiece, ImageInput: p.ImageInput, ImageOutput: p.ImageOutput,
		Currency: currency, Source: source}
}
