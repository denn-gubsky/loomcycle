package http

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/resolve"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// tenantModels is the model configuration tenant's calls resolve against now
// (RFC IU): the operator's YAML with the stored layers over it. Every read of
// the aliases, tiers, user tiers, provider order, defaults and prices goes
// through it. One read straight from the operator's config would send a tenant
// to a model it did not choose, so internal/archtest refuses one.
//
// Take it once per resolution and use it throughout: a change saved in between
// must not mix two configurations.
//
// An error means the tenant's configuration is not known (modelconfig.
// ErrUnavailable). The caller refuses the run rather than use the operator's.
func (s *Server) tenantModels(ctx context.Context, tenant string) (*modelconfig.Effective, error) {
	cfg := s.cfg()
	if cfg == nil { // a minimal test server
		cfg = &config.Config{}
	} else if s.modelConfig != nil {
		return s.modelConfig.Effective(ctx, tenant)
	}
	return modelconfig.Build(cfg, nil, nil, modelconfig.DefaultPolicy().With(cfg.ModelConfig.TenantPolicy)), nil
}

// tierRequest is the resolver's question for a definition routed by its tier.
func (s *Server) tierRequest(models *modelconfig.Effective, def config.AgentDef, agentName, userTier string) resolve.AgentRequest {
	return resolve.AgentRequest{
		Name:      agentName,
		Tier:      def.Tier,
		Effort:    def.Effort,
		Providers: def.Providers,
		Models:    convertConfigCandidates(def.Models, models.Config.Models),
		UserTier:  userTierOverlay(models, userTier),
		Library:   libraryOf(models),
	}
}

// libraryOf is the library policy a request resolves against, nil while no
// stored layer changes it: the resolver then uses the operator's own, exactly
// as before there were layers.
func libraryOf(models *modelconfig.Effective) *resolve.Library {
	if !models.Layered() {
		return nil
	}
	lib := &resolve.Library{
		ProviderPriority: models.Config.ProviderPriority,
		Tiers:            convertConfigCandidates(models.Config.Tiers, models.Config.Models),
		ListOrder:        map[string]bool{},
	}
	if own := models.OwnProviders(); len(own) > 0 && len(lib.ProviderPriority) == 0 {
		// The default order cannot name the tenant's, and what an order does not
		// name is never run.
		lib.ProviderPriority = append(slices.Sorted(maps.Keys(own)), resolve.DefaultLibraryPriority()...)
	}
	for tier := range models.Config.Tiers {
		lib.ListOrder[tier] = models.ListOrder(tier)
	}
	return lib
}

// brokenRoute is why def cannot be routed under models, or nil: an entry it
// depends on was removed, hidden or forbidden after a layer was saved. The run
// is refused with that reason. Falling through to another model would send the
// tenant's text to a provider it may have avoided on purpose (RFC IU §4.4).
func brokenRoute(models *modelconfig.Effective, def config.AgentDef, userTier string) error {
	if !models.Layered() {
		return nil
	}
	if err := unknownUserTier(models, userTier); err != nil {
		return err
	}
	if routesByTier(def) {
		own := def.Models[def.Tier]
		for _, c := range own {
			if err := models.ModelProblem(c.Provider, c.Model); err != nil {
				return invalidModels(err)
			}
		}
		list := own
		if len(list) == 0 {
			list = models.Config.Tiers[def.Tier]
			if ut := models.Config.UserTiers[cmp.Or(userTier, "default")].Tiers[def.Tier]; len(ut) > 0 {
				list = ut
			}
		}
		if err := tenantDecidesCode(models, list, len(own) > 0, userTier); err != nil {
			return invalidModels(err)
		}
		tier := def.Tier
		if len(own) > 0 {
			tier = "" // the agent's own list: only the order is the tenant's
		}
		return invalidModels(models.TierProblem(userTier, tier))
	}
	if err := models.ModelProblem(def.Provider, def.Model); err != nil {
		return invalidModels(err)
	}
	if def.Provider == config.CodeJSProvider {
		return nil // runs its code, on no model
	}
	if def.Provider == "" && models.AliasOverCode(def.Model) {
		return invalidModels(fmt.Errorf("the agent runs code under the name %q, which the tenant's configuration may not turn into a model", def.Model))
	}
	provider, model, pattern := config.ExpandModelAlias(models.Config.Models, def.Provider, def.Model)
	if provider == "" || (model == "" && pattern == "") {
		return invalidModels(models.DefaultsProblem())
	}
	return nil
}

// tenantDecidesCode refuses a list that names both a code provider and a model
// where the tenant has a hand in which of them runs. It made the user tier,
// which then leaves no provider out; it set the order an agent's own list is
// walked in (own); or it gave an alias in the list its meaning, and an alias
// pointed at a model that does not exist is passed over for the next entry.
// The merge judges the order of the lists it holds; an agent's own is not one.
func tenantDecidesCode(models *modelconfig.Effective, list []config.TierCandidate, own bool, userTier string) error {
	name := cmp.Or(userTier, "default")
	ut := "user_tiers." + name
	theirs := models.UserTierAnyProvider(name) && models.Source(ut) == modelconfig.SourceTenant ||
		own && (models.Source("provider_priority") == modelconfig.SourceTenant || models.Source(ut+".provider_priority") == modelconfig.SourceTenant)
	var code, model bool
	for _, c := range list {
		provider, _, _ := config.ExpandModelAlias(models.Config.Models, c.Provider, c.Model)
		if modelconfig.RunsCode(models.Config, provider) {
			code = true
		} else {
			model = true
		}
		theirs = theirs || c.Provider == "" && models.Source("models."+c.Model) == modelconfig.SourceTenant
	}
	if theirs && code && model {
		return errors.New("the agent's models include both a code provider and a model, and the tenant's configuration may not choose between them")
	}
	return nil
}

// refuseFallbackToCode stops a run that began on a model from going on as code
// (or the other way) where a stored layer shapes its routing. A tenant can turn
// fallback on, or name a model that always fails; that must not decide how the
// operator's agent runs. The merge refuses it for the lists it sees, but an
// agent definition's own list is not one of them.
func (s *Server) refuseFallbackToCode(ctx context.Context, tenant, from, to string) error {
	models, err := s.tenantModels(ctx, tenant)
	if err != nil {
		return err
	}
	if models.Layered() && modelconfig.RunsCode(models.Config, from) != modelconfig.RunsCode(models.Config, to) {
		return invalidModels(fmt.Errorf("the run may not fall back from provider %q to %q: only one of them runs agents as code", from, to))
	}
	return nil
}

func invalidModels(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: model configuration: %v", runner.ErrInvalidArgument, err)
}

// unknownUserTier refuses a user tier models does not have. "" is the default.
func unknownUserTier(models *modelconfig.Effective, name string) error {
	tiers := models.Config.UserTiers
	if name == "" || len(tiers) == 0 {
		return nil
	}
	if _, ok := tiers[name]; !ok {
		return fmt.Errorf("%w: unknown user_tier %q", runner.ErrInvalidArgument, name)
	}
	return nil
}

// TenantConfig is the operator's config with tenant's model settings.
func (s *Server) TenantConfig(ctx context.Context, tenant string) (*config.Config, error) {
	models, err := s.tenantModels(ctx, tenant)
	if err != nil {
		return nil, err
	}
	return models.Config, nil
}

// UserTierKnown reports whether tenant's runs may name this user tier. True
// when its configuration is not known: the run itself is then refused, with
// the reason.
func (s *Server) UserTierKnown(ctx context.Context, tenant, name string) bool {
	models, err := s.tenantModels(ctx, tenant)
	return err != nil || unknownUserTier(models, name) == nil
}

// UserActive reports whether subject is an active user of tenant.
func (s *Server) UserActive(ctx context.Context, tenant, subject string) (bool, error) {
	u, err := s.store.UserGet(ctx, tenant, subject)
	if isNotFound(err) {
		return false, nil
	}
	return err == nil && u.Status == "active", err
}

// tenantDeniesOperatorKey reports whether the operator's policy keeps tenant's
// runs off the operator's provider keys (model_config.tenant_policy.
// operator_key). It has the effect of RFC AX's restriction, for every token of
// the tenant. A policy that cannot be read denies: such a tenant's runs are
// refused anyway, and a call that resolves no model must not be the exception.
func (s *Server) tenantDeniesOperatorKey(ctx context.Context, tenant string) bool {
	models, err := s.tenantModels(ctx, tenant)
	return err != nil || models.Policy.OperatorKey == modelconfig.OperatorKeyDeny
}

// restrictedView reports whether a view must leave out the providers the
// caller cannot key: the deployment's gate, or its tenant's policy.
func (s *Server) restrictedView(ctx context.Context, admin bool) bool {
	if admin {
		return false
	}
	if s.cfg() != nil && s.cfg().Env.OperatorKeyRestriction {
		return true
	}
	_, ok := auth.PrincipalFromContext(ctx)
	return ok && s.tenantDeniesOperatorKey(ctx, tenantFromCtx(ctx))
}

// operatorPricing prices calls the operator's key paid for: the YAML's table
// with the deployment layer over it, the same for every tenant. A tenant's own
// prices are never in it, so they cannot make spending the operator's money
// look cheaper.
func (s *Server) operatorPricing(ctx context.Context) config.PricingConfig {
	if models, err := s.tenantModels(ctx, ""); err == nil {
		return models.Config.Pricing
	}
	if cfg := s.cfg(); cfg != nil {
		return cfg.Pricing
	}
	return config.PricingConfig{}
}

// callPricing lists the tables that price a call, in the order they are asked.
// source is whose key paid (providers.Usage.CredentialSource). Only a call on
// the tenant's own key, or its user's, is priced by the tenant (RFC IU §4.7).
func (s *Server) callPricing(ctx context.Context, tenant, source string) []config.PricingConfig {
	operators := s.operatorPricing(ctx)
	if source == "" || source == "operator" {
		return []config.PricingConfig{operators}
	}
	models, err := s.tenantModels(ctx, tenant)
	if err != nil {
		return []config.PricingConfig{operators}
	}
	return []config.PricingConfig{models.TenantPricing, operators}
}

// priceCallFor is loop.RunOptions.PriceCall for a run of tenant. The prices are
// read at each call, so a price saved during a run applies to its next one.
func (s *Server) priceCallFor(ctx context.Context, tenant string) func(provider, model string, u *providers.Usage) (float64, string) {
	return func(provider, model string, u *providers.Usage) (float64, string) {
		return s.priceCall(ctx, tenant, provider, model, u)
	}
}

// wireTenant is the tenant a run start is for, before the start itself settles
// it: the principal's, else the one the request names.
func wireTenant(ctx context.Context, named string) string {
	p, ok := auth.PrincipalFromContext(ctx)
	tenant, _ := auth.ResolveWireIdentity(p, ok, named, "")
	return tenant
}

// continuedTenant is the tenant a continuation that names userTier runs in: the
// session's, which an admin may continue from another one. A session the caller
// may not continue is not looked into: its tenant's user tiers would show in
// which error the request gets.
func (s *Server) continuedTenant(ctx context.Context, sessionID, userTier string) string {
	if userTier != "" {
		if sess, err := s.store.GetSession(ctx, sessionID); err == nil && sessionOwnershipOK(ctx, sess) {
			return sess.TenantID
		}
	}
	return tenantFromCtx(ctx)
}

// parentForChild is the identity a child run takes from the parent on ctx. A
// policy tightened while the parent runs binds the children it starts.
func (s *Server) parentForChild(ctx context.Context) (context.Context, tools.RunIdentityValue) {
	parent := tools.RunIdentity(ctx)
	if !parent.OperatorKeyRestricted && s.tenantDeniesOperatorKey(ctx, parent.TenantID) {
		parent.OperatorKeyRestricted = true
		ctx = providers.WithOperatorKeyAllowed(ctx, false)
	}
	return ctx, parent
}
