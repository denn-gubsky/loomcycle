package http

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const (
	modelTestPrompt = "Reply with the single word: ok"
	// modelTestTokens leaves room for a model that thinks before it answers.
	modelTestTokens  = 512
	modelTestTimeout = 60 * time.Second
	modelTestAnswer  = 500 // characters shown
)

// asLayerTenant puts on ctx whose key a call made for a configuration uses: the
// tenant's own, else the operator's where the policy allows it. A user's or an
// agent's key is never used, so what a test shows is what every run of the
// tenant gets.
func (s *Server) asLayerTenant(ctx context.Context, call modelConfigCall, models *modelconfig.Effective) context.Context {
	restricted := models.Policy.OperatorKey == modelconfig.OperatorKeyDeny
	if !call.admin {
		restricted = restricted || tools.AuthorOperatorKeyRestricted(ctx, s.cfg().Env.OperatorKeyRestriction)
	}
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{TenantID: call.tenant, OperatorKeyRestricted: restricted})
	ctx = tools.WithAgentName(ctx, "")
	ctx = s.withRunCredentials(ctx)
	return providers.WithOperatorKeyAllowed(ctx, !restricted)
}

// callableProvider is the driver of a provider the layer may name.
func (s *Server) callableProvider(ctx context.Context, call modelConfigCall, models *modelconfig.Effective, id, model string) (providers.Provider, error) {
	refused := ""
	if call.scope == store.ModelConfigTenant {
		refused = models.Refuses(id, model)
	} else if !models.Config.KnownProviderIDs()[id] {
		refused = fmt.Sprintf("unknown provider %q", id)
	} else if !modelconfig.CanRoute(models.Config, id) {
		refused = fmt.Sprintf("provider %q serves no model that can be called here", id)
	}
	if refused != "" {
		return nil, connector.WithMessage(connector.ErrModelConfigInvalid, refused)
	}
	p, err := s.providerIn(models, call.tenant, id)
	if err != nil {
		return nil, connector.WithMessage(connector.ErrModelConfigProvider, fmt.Sprintf("provider %q is not configured on this server", id))
	}
	if s.modelKeySource(ctx, call.tenant, id, models) == connector.ModelConfigKeyMissing {
		return nil, connector.WithMessage(connector.ErrModelConfigProvider,
			fmt.Sprintf("there is no key for provider %q: store a credential named %s", id, s.modelKeyName(models, id)))
	}
	return p, nil
}

// providerFailure is a provider's error for the caller. A tenant operator gets
// the kind of failure: the error's own text can name the operator's addresses
// and quote what the provider said about the operator's account. The log has it.
func (c modelConfigCall) providerFailure(ctx context.Context, id string, err error) string {
	if c.admin {
		return err.Error()
	}
	slog.WarnContext(ctx, "model configuration: a provider call failed", "tenant", c.tenant, "provider", id, "err", err)
	status := providers.StatusFromError(err)
	switch {
	case providers.IsKeyRefusal(err):
		return "it refused the key"
	case status == http.StatusTooManyRequests:
		return "it is limiting requests: try again later"
	case status == http.StatusNotFound:
		return "it does not serve this model (HTTP 404)"
	case status != 0:
		return fmt.Sprintf("it answered HTTP %d", status)
	}
	return "it could not be reached or did not answer as expected"
}

func (s *Server) modelConfigCallAllowed(call modelConfigCall, what string) error {
	if !call.m.MayCall(call.scope + "\x00" + call.tenant + "\x00" + what) {
		return connector.WithMessage(connector.ErrModelConfigRateLimited, fmt.Sprintf("asked again too soon: wait %s between calls", modelconfig.CallInterval))
	}
	return nil
}

// modelConfigProviderModels lists what a provider serves on the key the
// tenant's runs would use, less what the policy keeps from it.
func (s *Server) modelConfigProviderModels(ctx context.Context, call modelConfigCall, id string) (connector.ModelConfigResult, error) {
	res := connector.ModelConfigResult{Scope: call.scope, Tenant: call.tenant, Models: []string{}}
	models, err := call.m.Effective(ctx, call.tenant)
	if err != nil {
		return res, err
	}
	p, err := s.callableProvider(ctx, call, models, id, "")
	if err != nil {
		return res, err
	}
	// By provider: a page that fills two pickers asks two providers at once.
	if err := s.modelConfigCallAllowed(call, "models\x00"+id); err != nil {
		return res, err
	}
	ctx, cancel := context.WithTimeout(s.asLayerTenant(ctx, call, models), listModelsTimeout)
	defer cancel()
	names, err := p.ListModels(ctx)
	if err != nil {
		return res, connector.WithMessage(connector.ErrModelConfigProvider, fmt.Sprintf("%s did not list its models: %s", id, call.providerFailure(ctx, id, err)))
	}
	for _, n := range names {
		if call.scope == store.ModelConfigTenant && models.Refuses(id, n) != "" {
			continue
		}
		res.Models = append(res.Models, n)
	}
	slices.Sort(res.Models)
	return res, nil
}

// modelConfigTest sends one short prompt to a model the layer may name, on the
// key its runs would use, and charges it as any model call.
func (s *Server) modelConfigTest(ctx context.Context, call modelConfigCall, id, model string) (connector.ModelConfigResult, error) {
	res := connector.ModelConfigResult{Scope: call.scope, Tenant: call.tenant}
	models, err := call.m.Effective(ctx, call.tenant)
	if err != nil {
		return res, err
	}
	invalid := func(format string, args ...any) (connector.ModelConfigResult, error) {
		return res, connector.WithMessage(connector.ErrModelConfigInvalid, fmt.Sprintf(format, args...))
	}
	if model == "" {
		return invalid("name the model to test")
	}
	if id == "" {
		if ref, ok := models.Config.Models[model]; models.ModelProblem("", model) == nil && (!ok || ref.Provider == "") {
			return invalid("there is no model alias %q: name a provider beside the model", model)
		}
	}
	// Read as a tier's entry is: a yaml alias beside a provider means its model
	// there too, and an alias of another kind is not one to chat with.
	if err := models.ModelProblem(id, model); err != nil {
		return invalid("%v", err)
	}
	if err := models.Config.CheckModelKind(model, config.ModelKindChat); err != nil {
		return invalid("%v", err)
	}
	alias := model
	id, model, pattern := config.ExpandModelAlias(models.Config.Models, id, model)
	if pattern != "" {
		return invalid("the alias %q finds its model by the pattern %q: name one of the provider's models to test", alias, pattern)
	}
	provider, err := s.callableProvider(ctx, call, models, id, model)
	if err != nil {
		return res, err
	}
	if err := s.askPinnedModelUse(ctx, model); err != nil {
		return res, err
	}
	// The payer's budget, where it is not the caller's: admitOffRunCall below
	// asks the caller's.
	payer := tools.RunIdentityValue{TenantID: call.tenant}
	if p, ok := auth.PrincipalFromContext(ctx); ok && p.TenantID == call.tenant {
		payer.UserID = p.Subject
	} else if dec := s.limits.Check(call.tenant, ""); !dec.Allowed {
		return res, &connector.TokenLimitError{Info: *dec.Refusal}
	}
	if err := s.modelConfigCallAllowed(call, "test"); err != nil {
		return res, err
	}
	callCtx, release, err := s.admitOffRunCall(ctx, "a model test", "")
	if err != nil {
		return res, err
	}
	defer release()
	callCtx, cancel := context.WithTimeout(s.asLayerTenant(callCtx, call, models), modelTestTimeout)
	defer cancel()

	req, err := llmRequestToProviderRequest(&llmChatRequest{
		Messages: []llmChatMessage{{Role: "user", Content: modelTestPrompt}}, MaxTokens: modelTestTokens,
	}, model, "")
	if err != nil {
		return res, err
	}
	req.Stream = true
	test := &connector.ModelConfigTest{Provider: id, Model: model, Key: s.modelKeySource(ctx, call.tenant, id, models)}
	res.Test = test
	start := time.Now()
	ch, meter, err := s.callDirect(callCtx, call.tenant, provider, req)
	if err == nil {
		var answer llmChatResponse
		answer, err = collectProviderEventsIntoResponse(ch, "", "", id, model)
		s.settleDirectCall(callCtx, payer, id, model, meter)
		for _, b := range answer.Content {
			test.Answer += b.Text
		}
		test.InputTokens, test.OutputTokens = meter.usage.InputTokens, meter.usage.OutputTokens
		if src := meter.usage.CredentialSource; src != "" {
			test.Key = src
		}
		test.Cost, test.Currency = s.priceCall(callCtx, call.tenant, id, model, &meter.usage)
	}
	test.DurationMS = time.Since(start).Milliseconds()
	if err != nil {
		test.Error = call.providerFailure(ctx, id, err)
		if errors.Is(err, context.DeadlineExceeded) {
			test.Error = fmt.Sprintf("no answer within %s", modelTestTimeout)
		}
		return res, nil
	}
	test.OK = true
	if r := []rune(strings.TrimSpace(test.Answer)); len(r) > modelTestAnswer {
		test.Answer = string(r[:modelTestAnswer]) + "…"
	} else {
		test.Answer = string(r)
	}
	return res, nil
}
