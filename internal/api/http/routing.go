package http

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/resolve"
)

// routingResponse is GET /v1/_routing: for each user_tier × tier, the ordered
// provider/model cascade a consumer would hit (top → fallbacks), so an operator
// can see which providers/models runs resolve to right now.
//
// Both principals get live availability per candidate + an active-providers
// header — a tenant needs to see which of its providers are actually up right
// now (RFC AX bring-your-own-key visibility). They differ in two ways:
//   - admin: the FULL provider set, with the raw last_error string per provider.
//   - substrate:tenant: last_error is redacted (it can leak operator infra
//     detail), and when the operator-key gate restricts this tenant the cascade
//     and header are filtered to providers the tenant can key itself.
type routingResponse struct {
	GeneratedAt time.Time         `json:"generated_at"`
	Admin       bool              `json:"admin"`
	Providers   []routingProvider `json:"providers,omitempty"`
	UserTiers   []routingUserTier `json:"user_tiers"`
	// OperatorKeyRestricted is true when the RFC AX operator-key gate
	// (LOOMCYCLE_OPERATOR_KEY_RESTRICTION) is ON and this caller is a restricted
	// (non-admin) tenant — the cascade below has then been filtered to providers
	// the tenant can key itself (needs no operator key, or has an own
	// CredentialDef for it). Lets the UI show a "bring-your-own-key" note.
	OperatorKeyRestricted bool `json:"operator_key_restricted,omitempty"`

	// ThroughputMode is timeout_scaling.mode when the throughput estimate is on
	// ("measure": each candidate's multiplier is reported, no timeout applies
	// it). Omitted when off.
	ThroughputMode string `json:"throughput_mode,omitempty"`

	// Search is the RFC BB web-search provider cascade — a single flat list
	// (search has no tier/model dimension), each with keyability + live
	// availability. Omitted when no search providers are configured.
	Search []searchRoutingProvider `json:"search,omitempty"`

	// Embedder is the memory embedder (memory.embedder) and what its calls have
	// done since boot. Omitted when no embedder is configured.
	Embedder *routingEmbedder `json:"embedder,omitempty"`

	// Decision is the decision block: its default and the models a caller may
	// name, each with its provider's live state. Omitted when no decision models
	// are configured.
	Decision *routingDecision `json:"decision,omitempty"`

	// Media is the profiles of the media block: what each makes, the model behind
	// it and its provider's live state. Omitted when nothing generates media.
	Media *routingMedia `json:"media,omitempty"`
}

// routingEmbedder is the memory embedder for the routing view. Its status is
// the embedder's observed health, not the provider probe: the embedder may call
// an endpoint other than its provider's (Voyage behind the anthropic slot, a
// base_url override, Bedrock's runtime host), so the provider's reachability
// can describe the wrong host. The health carries no error text or address.
type routingEmbedder struct {
	providers.EmbedderHealth
	// Alias is the models: alias memory.embedder names, when it names one.
	Alias string `json:"alias,omitempty"`
	// Dimension is the vector width; 0 until the embedder has learned it.
	Dimension int `json:"dimension,omitempty"`
}

// routingDecision is the decision block for the routing view.
type routingDecision struct {
	// Default is the model a call that names none is asked.
	Default string                 `json:"default"`
	Models  []routingDecisionModel `json:"models"`
}

// routingDecisionModel is one decision model. A decision call goes to the
// provider's own endpoint, so the provider probe applies to it: Reachable is
// the provider's state and Listed says the provider's model list carries the
// model (for Ollama, the one decision driver, that it is pulled). Both, and
// Available, are omitted when the provider has not been probed; Listed is also
// omitted while the provider is unreachable, because there is no list to read.
type routingDecisionModel struct {
	// Name is what a caller names: a models: alias or a plain model name.
	Name      string `json:"name"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Default   bool   `json:"default,omitempty"`
	Available *bool  `json:"available,omitempty"`
	Reachable *bool  `json:"reachable,omitempty"`
	Listed    *bool  `json:"listed,omitempty"`
}

// routingMedia is the media block for the routing view.
type routingMedia struct {
	Profiles []routingMediaProfile `json:"profiles"`
}

// routingMediaProfile is one generation profile. Reachable is its provider's
// probe, omitted when the provider has not been probed. Listed says whether the
// provider's model list carries the model; it is omitted when there is no list
// to read. It is a hint: a call is made whether the model is listed or not, so
// there is no "available" here.
type routingMediaProfile struct {
	Name      string `json:"name"`
	Makes     string `json:"makes"`
	Default   bool   `json:"default,omitempty"` // what a call naming only makes gets
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Reachable *bool  `json:"reachable,omitempty"`
	Listed    *bool  `json:"listed,omitempty"`
	// Problem is why a call to it is refused now, as for a tier.
	Problem string `json:"problem,omitempty"`
}

// searchRoutingProvider is one entry in the search cascade for the routing view.
type searchRoutingProvider struct {
	Provider string `json:"provider"`
	Primary  bool   `json:"primary"` // first in the (post-filter) cascade
	// Keyable: this caller has a usable key (operator host key when allowed, an
	// own CredentialDef, or the provider is keyless). Available: keyable AND not
	// in a failure cooldown. Selected: the first available provider (what runs
	// now). Reachable: not in a cooldown, regardless of key.
	Keyable   *bool  `json:"keyable,omitempty"`
	Available *bool  `json:"available,omitempty"`
	Selected  *bool  `json:"selected,omitempty"`
	Reachable *bool  `json:"reachable,omitempty"`
	LastError string `json:"last_error,omitempty"` // admin-only
}

type routingProvider struct {
	Provider  string `json:"provider"`
	Reachable bool   `json:"reachable"`
	Excluded  bool   `json:"excluded"`
	// LastError is the raw provider probe error — admin-only (redacted to "" for
	// a tenant, since it can leak operator infra detail).
	LastError string `json:"last_error,omitempty"`
	// Auth says how the provider authenticates when it is not a key (RFC EM),
	// e.g. "aws_sigv4 (eu-central-1)". Admin-only, as it describes the
	// operator's deployment.
	Auth string `json:"auth,omitempty"`
}

type routingUserTier struct {
	// Name is the user_tier name; "" in library-mode (no user_tiers configured).
	Name  string        `json:"name"`
	Tiers []routingTier `json:"tiers"`
	// Source is the layer that last changed the user tier: yaml, deployment or
	// tenant (RFC IU). Each tier carries its own.
	Source string `json:"source"`
}

type routingTier struct {
	Tier    string             `json:"tier"` // low / middle / high
	Cascade []routingCandidate `json:"cascade"`
	// Source is the layer that set the list this cascade comes from.
	Source string `json:"source"`
	// Problem is why runs on this tier are refused now, e.g. an alias it lists
	// that the operator has since removed. No candidate is selected then.
	Problem string `json:"problem,omitempty"`
}

// userTierSource is the layer that last changed a user tier.
func userTierSource(models *modelconfig.Effective, name string) string {
	return models.Source("user_tiers." + name)
}

// tierSource is the layer that set the list tier resolves to for a user tier:
// its own list, else the library's.
func tierSource(models *modelconfig.Effective, userTier, tier string) string {
	if len(models.Config.UserTiers[userTier].Tiers[tier]) > 0 {
		return models.Source("user_tiers." + userTier + ".tiers." + tier)
	}
	return models.Source("tiers." + tier)
}

type routingCandidate struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Primary  bool   `json:"primary"` // first in config order (the configured top)
	// Live-availability fields — populated for ALL principals (admin + tenant).
	Available   *bool `json:"available,omitempty"`
	Selected    *bool `json:"selected,omitempty"` // first AVAILABLE — what runs now
	Stalled     *bool `json:"stalled,omitempty"`
	RateLimited *bool `json:"rate_limited,omitempty"`
	Reachable   *bool `json:"reachable,omitempty"`
	// Throughput is this (provider, model)'s measured speed against the
	// reference machine (RFC DT). Omitted when timeout_scaling.mode is off.
	Throughput *routingThroughput `json:"throughput,omitempty"`
}

// routingThroughput is the throughput estimate for one candidate. Multiplier is
// what a scaled timeout WOULD be multiplied by — reported, not applied, under
// throughput_mode "measure". Non-secret telemetry, shown to every principal
// except the queue time, which describes the operator's box and is admin-only.
type routingThroughput struct {
	Slowdown   float64 `json:"slowdown,omitempty"`
	Multiplier float64 `json:"multiplier"`
	Samples    int     `json:"samples"`
	Source     string  `json:"source"`
	DecodeTPS  float64 `json:"decode_tps,omitempty"`
	PrefillTPS float64 `json:"prefill_tps,omitempty"`
	TTFTMs     float64 `json:"ttft_ms,omitempty"`
	ColdLoadMs float64 `json:"cold_load_ms,omitempty"`
	QueueMsP50 int64   `json:"queue_ms_p50,omitempty"` // admin-only

	// MaxMultiplier is the cap on this model's multiplier: its own
	// timeout_scaling.models max_multiplier, else the global one.
	MaxMultiplier float64 `json:"max_multiplier,omitempty"`
}

// candidateThroughput builds the block for one candidate, stripping the
// admin-only queue time for anyone else. nil when the estimate is off.
func (s *Server) candidateThroughput(provider, model string, admin bool) *routingThroughput {
	if s.throughput == nil {
		return nil
	}
	st := s.throughput.Stat(provider, model)
	rt := &routingThroughput{
		Slowdown: st.Slowdown, Multiplier: st.Multiplier, Samples: st.Samples, Source: st.Source,
		DecodeTPS: st.DecodeTPS, PrefillTPS: st.PrefillTPS, TTFTMs: st.TTFTMs, ColdLoadMs: st.ColdLoadMs,
		MaxMultiplier: st.MaxMultiplier,
	}
	if admin {
		rt.QueueMsP50 = st.QueueMsP50
	}
	return rt
}

// handleRouting serves GET /v1/_routing. Tenant-readable (see the route table, authz.HTTPRoute):
// every principal gets the cascade + live availability + the active-providers
// header; a non-admin has last_error redacted, and a gate-restricted tenant sees
// only the providers it can key itself.
func (s *Server) handleRouting(w http.ResponseWriter, r *http.Request) {
	if s.resolver == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "resolver_unavailable",
			"resolver not configured; the server is in degraded startup mode")
		return
	}
	// admin gates last_error exposure (raw provider errors can leak infra detail)
	// and disables the operator-key keyable filter. Open mode (no principal
	// stamped) is dev/admin, so it gets the full view.
	admin := true
	if p, ok := auth.PrincipalFromContext(r.Context()); ok {
		admin = auth.HasScope(p.Scopes, auth.ScopeAdmin)
	}

	snap := s.callerSnapshot(r.Context(), admin)

	// user_tiers, sorted; library-mode (none configured) → a single "" entry.
	models, err := s.tenantModels(r.Context(), s.adminFocusedTenant(r.Context(), r.URL.Query().Get("tenant")))
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "model_config_unavailable", err.Error())
		return
	}
	snap = s.withOwnProviders(snap, s.adminFocusedTenant(r.Context(), r.URL.Query().Get("tenant")), models)
	utNames := make([]string, 0, len(models.Config.UserTiers))
	for name := range models.Config.UserTiers {
		utNames = append(utNames, name)
	}
	sort.Strings(utNames)
	if len(utNames) == 0 {
		utNames = []string{""}
	}

	tierNames := routingTierNames(models)

	// RFC AX operator-key gate: when LOOMCYCLE_OPERATOR_KEY_RESTRICTION is ON and
	// this is a non-admin (tenant) caller, filter the advertised cascade to
	// providers the tenant can actually reach at run time — otherwise it would see
	// a candidate it would be refused with ErrOperatorKeyRestricted. gate-off ⇒
	// off; admin/legacy/open (admin==true) ⇒ off (unchanged, show all).
	//
	// NOTE: keyed off (gate && !admin), NOT operatorKeyRestrictedForCtx, on
	// purpose. That helper returns false for a substrate:tenant principal because
	// ScopeProvidersOperatorKey is tenant-implied (auth.tenantImplied) — and since
	// /v1/_routing is gated at ScopeTenant, EVERY non-admin caller reaching this
	// handler holds substrate:tenant, so the helper would never fire here (dead
	// filter). This predicate meets the two documented criteria (admin ⇒ off,
	// gate-off ⇒ off) while actually filtering the tenant view.
	restricted := s.restrictedView(r.Context(), admin)
	var restrictTenant, restrictUser string
	if restricted {
		if p, ok := auth.PrincipalFromContext(r.Context()); ok {
			restrictTenant, restrictUser = p.TenantID, p.Subject
		}
	}

	resp := routingResponse{GeneratedAt: time.Now().UTC(), Admin: admin, OperatorKeyRestricted: restricted,
		ThroughputMode: s.throughput.Mode()}
	// When restricted, the active-providers header is filtered to the union of
	// the tenant's keyable providers across all tiers (never advertise a provider
	// it can't use). nil ⇒ unrestricted (the header lists every snapshot provider).
	var keyableUnion map[string]bool
	if restricted {
		keyableUnion = map[string]bool{}
	}
	for _, ut := range utNames {
		overlay := userTierOverlay(models, ut)
		// Non-nil so an empty tier set serializes as [] not null (the routing-view
		// UI does [...ut.tiers] / tier.cascade.length and blanks on a null).
		rut := routingUserTier{Name: ut, Source: userTierSource(models, ut), Tiers: []routingTier{}}
		for _, tier := range tierNames {
			req := resolve.AgentRequest{Name: "routing-view", Tier: tier, UserTier: overlay, Library: libraryOf(models)}
			req.KeyOwners = s.callerKeyOwners(r.Context(), admin, req)
			casc := s.resolver.Cascade(req)
			// Keyability is provider-based (KeyEnvName + own CredentialDef),
			// independent of rank. keyableProvidersFor walks this same cascade, so
			// the set is exactly the providers appearing here the tenant can key
			// (agent="" — routing has no agent, so only tenant/user creds count).
			// An empty set ⇒ the tier renders no candidates, the true picture of
			// what the tenant may run.
			var keyable map[string]bool
			if restricted {
				keyable = s.keyableProvidersFor(r.Context(), req, restrictTenant, "", restrictUser)
				for p := range keyable {
					keyableUnion[p] = true
				}
			}
			// Non-nil cascade so a tier with zero resolved candidates (a valid
			// config state) serializes as [] not null — a null crashes the routing
			// view's TierCard (tier.cascade.length).
			rt := routingTier{Tier: tier, Cascade: []routingCandidate{}, Source: tierSource(models, ut, tier)}
			selectedMarked := false
			if err := models.TierProblem(ut, tier); err != nil {
				// Every run on it is refused, whatever is available.
				rt.Problem, selectedMarked = err.Error(), true
			}
			for _, c := range casc {
				if restricted && !keyable[c.Provider] {
					continue
				}
				// Primary = first entry in the (post-filter) displayed cascade. For
				// an unrestricted caller nothing is filtered, so this equals i==0.
				rc := routingCandidate{Provider: c.Provider, Model: c.Model, Primary: len(rt.Cascade) == 0}
				// WHY availability for all principals: a tenant needs to see which
				// of its (keyable) providers are up right now (RFC AX). Only the raw
				// last_error string stays admin-only — redacted in the header below.
				av, stalled, rateLimited, reachable := availStatus(snap, c.Provider, c.Model)
				sel := av && !selectedMarked
				if sel {
					selectedMarked = true
				}
				rc.Available = &av
				rc.Selected = &sel
				rc.Stalled = &stalled
				rc.RateLimited = &rateLimited
				rc.Reachable = &reachable
				rc.Throughput = s.candidateThroughput(c.Provider, c.Model, admin)
				rt.Cascade = append(rt.Cascade, rc)
			}
			rut.Tiers = append(rut.Tiers, rt)
		}
		resp.UserTiers = append(resp.UserTiers, rut)
	}

	// Active-providers header — shown to every principal. WHY the admin split:
	// reachable/excluded status is tenant-safe visibility, but the raw last_error
	// string can leak operator infra detail (DSNs, internal hostnames, upstream
	// bodies), so it is populated for admins only. Restricted ⇒ list only the
	// tenant's keyable providers.
	provNames := make([]string, 0, len(snap))
	for p := range snap {
		if restricted && !keyableUnion[p] {
			continue
		}
		provNames = append(provNames, p)
	}
	sort.Strings(provNames)
	for _, p := range provNames {
		a := snap[p]
		rp := routingProvider{Provider: p, Reachable: a.Reachable, Excluded: a.Excluded}
		if admin {
			rp.LastError = a.LastError
			if pa := s.cfg().Providers[p].Auth; pa != nil {
				rp.Auth = pa.Type + " (" + pa.Region + ")"
			}
		}
		resp.Providers = append(resp.Providers, rp)
	}

	// RFC BB: the search-provider cascade — a flat list with keyability + live
	// availability, same admin/tenant posture as the LLM cascade above (admin
	// sees last_error; a restricted tenant sees only providers it can key).
	if s.searchResolver != nil && s.searchRegistry != nil {
		callerTenant, callerUser := "", ""
		if !admin {
			if p, ok := auth.PrincipalFromContext(r.Context()); ok {
				callerTenant, callerUser = p.TenantID, p.Subject
			}
		}
		allowOperatorKey := !restricted // a restricted tenant can't spend the operator host key
		snap := s.searchResolver.Snapshot()
		selectedMarked := false
		for _, id := range s.searchResolver.Cascade(nil) {
			p, ok := s.searchRegistry.Get(id)
			if !ok {
				continue
			}
			keyable := s.searchProviderKeyable(r.Context(), id, p.KeyEnvName(), callerTenant, callerUser, allowOperatorKey)
			if restricted && !keyable {
				continue // a restricted tenant sees only providers it can key
			}
			av := snap[id]
			available := keyable && av.Reachable
			sel := available && !selectedMarked
			if sel {
				selectedMarked = true
			}
			reachable := av.Reachable
			sp := searchRoutingProvider{
				Provider:  id,
				Primary:   len(resp.Search) == 0,
				Keyable:   &keyable,
				Available: &available,
				Selected:  &sel,
				Reachable: &reachable,
			}
			if admin {
				sp.LastError = av.LastError
			}
			resp.Search = append(resp.Search, sp)
		}
	}

	resp.Embedder = s.routingEmbedder(models)
	resp.Decision = s.routingDecision(r.Context(), snap, restricted, restrictTenant, restrictUser)
	resp.Media = s.routingMedia(r.Context(), models, snap, restricted, restrictTenant, restrictUser)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(resp)
}

// routingEmbedder reports the configured embedder, or nil when there is none.
func (s *Server) routingEmbedder(models *modelconfig.Effective) *routingEmbedder {
	h := s.embedderHealth()
	if h.State == providers.EmbedderAbsent {
		return nil
	}
	e := &routingEmbedder{EmbedderHealth: h, Dimension: s.embedder.Dimension()}
	if m := s.cfg().Memory.Embedder.Model; m != "" {
		if _, ok := models.Config.Models[m]; ok {
			e.Alias = m
		}
	}
	return e
}

// routingDecision reports the decision models the server built at boot, or nil
// when there are none. A restricted tenant sees only the models whose provider
// it can key, as with the LLM and search cascades: a decision call that would
// spend the operator's key is refused for it.
func (s *Server) routingDecision(ctx context.Context, snap map[string]resolve.Availability, restricted bool, tenantID, userID string) *routingDecision {
	list, ok := s.DecisionModels(ctx)
	if !ok {
		return nil
	}
	out := &routingDecision{Default: list.Default, Models: []routingDecisionModel{}}
	for _, m := range list.Models {
		if restricted && !s.providerKeyable(ctx, m.Provider, tenantID, "", userID) {
			continue
		}
		dm := routingDecisionModel{Name: m.Name, Provider: m.Provider, Model: m.Model, Default: m.Name == list.Default}
		if a, probed := snap[m.Provider]; probed {
			reachable := a.Reachable && !a.Excluded
			available := false
			dm.Reachable = &reachable
			if reachable {
				available = modelListed(a.Models, m.Model)
				if available || !a.OwnKeyOnly && !a.KeyRefused {
					listed := available
					dm.Listed = &listed
				} else {
					// Nothing says what the provider lists on the caller's own key.
					available = true
				}
			}
			dm.Available = &available
		}
		out.Models = append(out.Models, dm)
	}
	return out
}

// routingMedia reports the generation profiles the server was started with, or
// nil when there are none. They are read from the tool, not the live config:
// a changed media block needs a restart. A model that a stored layer changed is
// the one in models. A restricted tenant sees only the profiles whose provider
// it can key, the ones its calls are not refused.
func (s *Server) routingMedia(ctx context.Context, models *modelconfig.Effective, snap map[string]resolve.Availability, restricted bool, tenantID, userID string) *routingMedia {
	tool := s.mediaTool()
	if tool == nil || !tool.Config.Enabled() {
		return nil
	}
	out := &routingMedia{Profiles: []routingMediaProfile{}}
	for _, name := range tool.Config.ProfileNames() {
		makes := tool.Config.Profiles[name].Makes
		p := routingMediaProfile{Name: name, Makes: makes, Default: tool.Config.Defaults[makes] == name}
		e, stored, err := s.mediaEngine(ctx, models, tenantID, tool.Config.Profiles[name].Model, false)
		if err != nil {
			ref := models.Config.Models[tool.Config.Profiles[name].Model]
			p.Provider, p.Model, p.Problem = ref.Provider, ref.Model, err.Error()
			out.Profiles = append(out.Profiles, p)
			continue
		}
		if !stored {
			e = tool.Engines[name]
		}
		if restricted && !s.providerKeyable(ctx, e.Provider, tenantID, "", userID) {
			continue
		}
		p.Provider, p.Model = e.Provider, e.Model
		if a, probed := snap[e.Provider]; probed {
			reachable := a.Reachable && !a.Excluded
			p.Reachable = &reachable
			if reachable && len(a.Models) > 0 {
				listed := modelListed(a.Models, e.Model)
				p.Listed = &listed
			}
		}
		out.Profiles = append(out.Profiles, p)
	}
	return out
}

// providerKeyable reports whether the caller can key provider itself: the
// provider takes no key, or the caller holds its own credential under the
// provider's key name. agent is "" where there is none, as in the routing view.
// keyableProvidersFor answers the same question for a whole cascade.
func (s *Server) providerKeyable(ctx context.Context, provider, tenantID, agent, userID string) bool {
	env := ""
	if p, err := s.providerFor(ctx, tenantID, provider); err == nil {
		if kp, ok := providers.As[providers.KeyedProvider](p); ok {
			env = kp.KeyEnvName()
		}
	}
	return env == "" || (s.credKeyable != nil && s.credKeyable(ctx, tenantID, agent, userID, env))
}

// modelListed reports whether a provider's probed model list carries model. A
// name without a tag also matches its ":latest": Ollama lists every pulled model
// with its tag, and a config usually writes the bare name.
func modelListed(models map[string]resolve.ModelStatus, model string) bool {
	if ms, ok := models[model]; ok && ms.Listed {
		return true
	}
	if !strings.Contains(model, ":") {
		if ms, ok := models[model+":latest"]; ok && ms.Listed {
			return true
		}
	}
	return false
}

// searchProviderKeyable reports whether this caller can supply a key for a
// search provider: keyless (searxng) is always keyable; an operator host key
// counts when allowed (a restricted tenant is denied it); otherwise the caller
// must hold its own CredentialDef of the provider's env-var name (agent="" —
// the routing view has no agent).
func (s *Server) searchProviderKeyable(ctx context.Context, id, env, tenantID, userID string, allowOperatorKey bool) bool {
	if env == "" {
		return true
	}
	if allowOperatorKey && s.searchHostKeys[id] != "" {
		return true
	}
	return s.credKeyable != nil && s.credKeyable(ctx, tenantID, "", userID, env)
}

// routingTierNames returns the configured tier names of models in a
// stable, human order: low → middle → high first, then any others sorted.
func routingTierNames(models *modelconfig.Effective) []string {
	pref := []string{"low", "middle", "high"}
	seen := map[string]bool{}
	var out []string
	for _, p := range pref {
		if _, ok := models.Config.Tiers[p]; ok {
			out = append(out, p)
			seen[p] = true
		}
	}
	var extra []string
	for name := range models.Config.Tiers {
		if !seen[name] {
			extra = append(extra, name)
		}
	}
	sort.Strings(extra)
	return append(out, extra...)
}

// availStatus derives one candidate's live availability from the resolver
// snapshot, mirroring ModelStatus's usability rule (provider reachable + model
// listed + not stalled + not rate-limited-unexpired).
func availStatus(snap map[string]resolve.Availability, provider, model string) (available, stalled, rateLimited, reachable bool) {
	a, ok := snap[provider]
	if !ok {
		return false, false, false, false
	}
	reachable = a.Reachable && !a.Excluded
	ms, ok := a.Models[model]
	if !ok {
		// No probe says what a provider on the caller's own key lists: the
		// resolver tries a concrete model there. A pattern still unexpanded
		// here matched nothing.
		return (a.OwnKeyOnly || a.KeyRefused) && reachable && !strings.ContainsAny(model, "*?["), false, false, reachable
	}
	stalled = ms.Stalled
	rateLimited = ms.RateLimited && time.Now().Before(ms.RateLimitedUntil)
	available = reachable && ms.Listed && !ms.Stalled && !rateLimited
	return available, stalled, rateLimited, reachable
}
