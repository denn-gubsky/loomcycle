package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/usageest"
)

// A workspace program's model calls (RFC IO §5.1, Amendment 1 Q-B, §6; build
// plan P3b). A call that runs a model — Decision, File extract:ocr and
// transcribe, Document classify, Memory add with infer, and Llm chat — is
// spent from its binding's model_budget:
//
//   - Before it runs, the tenant's and user's hard token limits (RFC AW) are
//     asked, and an estimate of its input plus its output allowance is
//     reserved from what the binding has left; either refuses it.
//   - While it runs, every usage row its model calls write under the call's
//     ctx is charged to the binding (appendUsageRow reads the meter off the
//     ctx), as the provider reported it. Embedding and rerank rows are
//     ledgered with origin app and spend nothing of the budget (Q-B).
//   - At 80% of the budget the run gets one EventLimit, scope app_binding.
//
// The budget lives on the binding and ends with it: a new binding starts a
// new one.

// The refusals a program's model call adds (RFC IO §5.1).
const (
	// AppBudgetExhausted: the call's estimate is over what is left of the
	// binding's model_budget.
	AppBudgetExhausted = "app_budget_exhausted"
	// AppTokenLimitExceeded: the run's tenant or user is at a hard token
	// limit (RFC AW), which refuses a program's model call as it refuses a
	// new run. The code is the one a refused run start carries.
	AppTokenLimitExceeded = "token_limit_exceeded"
)

// appBindingLimitScope is LimitInfo.Scope of a binding's model budget warning.
const appBindingLimitScope = "app_binding"

const (
	// appModelCallReserve is the output a model call other than Llm chat is
	// estimated to make. Its input is estimated from the call's own input,
	// which for OCR and speech-to-text is a file reference, not the pages
	// or minutes: those are bounded by the tools' own page and minute caps,
	// and what the call really spent is charged once it is reported, so one
	// such call may pass what is left and the next is refused.
	appModelCallReserve = 1024
	// appLlmMaxTokens bounds an Llm chat's max_tokens; its default is the
	// gateway's.
	appLlmMaxTokens = 32768
	// appLlmMaxMessages bounds the messages one chat call carries.
	appLlmMaxMessages = 256
	// appLlmMaxSchemaBytes bounds an Llm chat's output schema, as JSON. A
	// schema rides on every attempt, and in the system prompt of a target
	// that cannot enforce it.
	appLlmMaxSchemaBytes = 16 << 10
	// appLlmMaxTemperature is the widest temperature any provider takes
	// (OpenAI, Gemini), and a provider's when its Capabilities name none.
	appLlmMaxTemperature = 2.0
)

// appModelEstimateTokens is the input estimate of a call with this input.
func appModelEstimateTokens(input string) int64 { return usageest.Tokens(len(input)) }

// appSpendsModel reports whether a call Check allowed runs a model and so is
// admitted against the budget: a call naming a model op, and a plain File
// extract whose grant lets it transcribe a recording (Check cannot see the
// file's type, so it may).
func appSpendsModel(tool string, d appgrant.Decision) bool {
	return d.Model || (tool == "File" && d.ForceOCRNever && !d.ForceNoSTT)
}

// appRefusedBeforeModel reports whether a call's result is a refusal given
// before any model was reached: a grant, policy or input refusal (the
// permission and validation categories). Any other error may have come back
// from a provider that was reached and may have billed, and nothing tells
// those apart in general, so it is treated as reached.
func appRefusedBeforeModel(res tools.Result) bool {
	if !res.IsError || res.Error == nil {
		return false
	}
	return res.Error.Category == tools.CategoryPermission || res.Error.Category == tools.CategoryValidation
}

// appBudget is one binding's model_budget and what it has spent.
type appBudget struct {
	tokens int64
	usd    float64
	// scopeID names the binding in its warning: workspace id and generation.
	scopeID string

	mu       sync.Mutex
	used     int64
	usedUSD  float64
	reserved int64
	warned   bool
}

// newAppBudget is a binding's budget; nil for a grant that bounds no tokens.
func newAppBudget(b *config.AppModelBudget, key AppBindingKey) *appBudget {
	if b == nil || b.Tokens <= 0 {
		return nil
	}
	return &appBudget{tokens: b.Tokens, usd: b.USD, scopeID: fmt.Sprintf("%s#%d", key.WorkspaceID, key.Gen)}
}

// reserve holds est tokens for one call until the returned release: calls
// running at once each count what the others may still spend, so four of
// them cannot each pass on the same remainder. The cost bound has no
// estimate (a call's price is known only once it is reported), so it
// refuses once the cost spent reaches it.
func (b *appBudget) reserve(est int64) (func(), *appgrant.Error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.usd > 0 && b.usedUSD >= b.usd {
		return nil, appRefused(AppBudgetExhausted, "the binding's model budget of $%.4f is spent ($%.4f)", b.usd, b.usedUSD)
	}
	if left := b.tokens - b.used - b.reserved; est > left {
		return nil, appRefused(AppBudgetExhausted, "the call is estimated at %d tokens, and the binding's model budget has %d of %d left", est, max(left, 0), b.tokens)
	}
	b.reserved += est
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			b.reserved -= est
			b.mu.Unlock()
		})
	}, nil
}

// charge counts what a call spent, and returns the warning to send when this
// charge takes the budget to 80% of its tokens or of its cost, once per
// binding.
func (b *appBudget) charge(tokens int64, usd float64) *providers.LimitInfo {
	if tokens <= 0 && usd <= 0 {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.used += max(tokens, 0)
	b.usedUSD += max(usd, 0)
	if b.warned || (b.used*5 < b.tokens*4 && (b.usd <= 0 || b.usedUSD < 0.8*b.usd)) {
		return nil
	}
	b.warned = true
	msg := fmt.Sprintf("a workspace program has spent %d of its binding's %d model tokens", b.used, b.tokens)
	if b.usd > 0 {
		msg += fmt.Sprintf(" and $%.4f of $%.4f", b.usedUSD, b.usd)
	}
	return &providers.LimitInfo{Scope: appBindingLimitScope, ScopeID: b.scopeID, Severity: "soft", Window: "binding",
		Used: b.used, Limit: b.tokens, Message: msg}
}

// state is the budget as GET /v1/self reports it; nil for none.
func (b *appBudget) state() *appSelfBudget {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return &appSelfBudget{Tokens: b.tokens, TokensUsed: b.used, TokensLeft: max(b.tokens-b.used, 0), USD: b.usd, USDUsed: b.usedUSD}
}

// appSelfBudget is the binding's model budget as GET /v1/self reports it.
type appSelfBudget struct {
	Tokens     int64   `json:"tokens"`
	TokensUsed int64   `json:"tokens_used"`
	TokensLeft int64   `json:"tokens_left"`
	USD        float64 `json:"usd,omitempty"`
	USDUsed    float64 `json:"usd_used,omitempty"`
}

// appMeter charges the model calls made under one program call's ctx to its
// binding's budget.
type appMeter struct {
	budget *appBudget
	// emit is the run's emit, closed once the run ends.
	emit func(providers.Event)
	// tokens is what the call has charged so far, and modelRows how many
	// model rows (not embedding or rerank) it wrote, whatever their
	// tokens. A model call that charged no tokens is charged its admission
	// estimate as a floor (spendFloor).
	tokens    atomic.Int64
	modelRows atomic.Int64
}

type ctxKeyAppMeter struct{}

func withAppMeter(ctx context.Context, m *appMeter) context.Context {
	return context.WithValue(ctx, ctxKeyAppMeter{}, m)
}

// appMeterOf is the meter of the program call ctx belongs to; nil outside
// one, and for a binding with no budget.
func appMeterOf(ctx context.Context) *appMeter {
	m, _ := ctx.Value(ctxKeyAppMeter{}).(*appMeter)
	return m
}

// spendRow charges one ledger row written under the call: every token the
// row counts, and its cost when it is priced in USD. Embedding and rerank
// rows are not the program's model calls (Q-B) and spend nothing.
func (m *appMeter) spendRow(row store.TokenUsageRow) {
	switch row.Purpose {
	case store.UsagePurposeEmbedding, store.UsagePurposeRerank:
		return
	}
	m.modelRows.Add(1)
	usd := 0.0
	if row.CostCurrency == "USD" {
		usd = row.Cost
	}
	m.spend(int64(row.InputTokens+row.OutputTokens+row.CacheCreationTokens+row.CacheReadTokens), usd)
}

func (m *appMeter) spend(tokens int64, usd float64) {
	if tokens > 0 {
		m.tokens.Add(tokens)
	}
	if w := m.budget.charge(tokens, usd); w != nil && m.emit != nil {
		m.emit(providers.Event{Type: providers.EventLimit, Limit: w})
	}
}

// spendFloor charges est when the call's model work charged no tokens. Not
// every model call writes tokens: an STT engine billed by the second writes
// its seconds and no tokens, an OCR engine billed by the page likewise, a
// decision or classifier call whose provider reports no usage writes
// nothing, and Memory add with infer queues its model call for the
// consolidator, which runs later as its own work. Without the floor such a
// call would spend nothing from a tokens-only budget, however often it ran.
//
// definite says the call is a model call by its grant (Decision.Model): it
// gets the floor even when it wrote no row. A call that only may run a
// model (a plain File extract, which transcribes only a recording) gets it
// only when it wrote a model row: a PDF extract writes none and spends
// nothing.
func (m *appMeter) spendFloor(est int64, definite bool) {
	if est <= 0 || m.tokens.Load() != 0 {
		return
	}
	if definite || m.modelRows.Load() > 0 {
		m.spend(est, 0)
	}
}

// admitModel admits one model call of binding b: the run's tenant and user
// must be under their hard token limits, and the call's estimate must fit in
// what the budget has left. It returns the estimate and the release of what the
// call holds of the budget.
func (r *appRuns) admitModel(e *appLiveRun, b *appBinding, tool string, input json.RawMessage, llm appLlmInput) (int64, func(), *appgrant.Error) {
	if r.limitCheck != nil {
		rid := tools.RunIdentity(e.live.Ctx)
		if dec := r.limitCheck(rid.TenantID, rid.UserID); !dec.Allowed {
			msg := "a hard token limit is reached"
			if dec.Refusal != nil && dec.Refusal.Message != "" {
				msg = dec.Refusal.Message
			}
			return 0, nil, appRefused(AppTokenLimitExceeded, "%s", msg)
		}
	}
	if b.budget == nil {
		// Check refuses a model call of a grant without a budget first; a
		// budget that bounds nothing is none.
		return 0, nil, appRefused(appgrant.RefuseBudgetRequired, "%s calls a model, and the grant has no model budget", tool)
	}
	est := appModelEstimateTokens(string(input))
	if tool == appgrant.LlmToolName {
		est += int64(llm.MaxTokens)
	} else {
		est += appModelCallReserve
	}
	release, refusal := b.budget.reserve(est)
	return est, release, refusal
}

// appSlotWait is how long work beside a run waits for the run's slot when the
// run has lent it: a program's model call, and a manual compaction's summary.
// Short beside a model call, so a caller that expects one to take a while is
// not surprised, and long enough that a freed slot reaches it.
const appSlotWait = 10 * time.Second

// holdSlot holds the run's slot for a model call of its program, which computes
// under it. The run may have lent it, while it waits for a person, a provider's
// lane or a slot of its own: the call then waits for one in its user's turn, at
// most slotWait, and is refused after that, to be tried again. The wait ends
// with the call, the run and the binding. waited reports that it waited, so what
// was checked before must be checked again.
func (r *appRuns) holdSlot(callCtx context.Context, e *appLiveRun, b *appBinding) (letGo func(), waited bool, refusal *appgrant.Error) {
	ctx, cancel := context.WithTimeout(callCtx, r.slotWait)
	defer cancel()
	defer context.AfterFunc(b.standing, cancel)()
	letGo, waited, err := concurrency.RunSlotFrom(e.live.Ctx).Hold(ctx)
	switch {
	case err == nil:
		return letGo, waited, nil
	case b.standing.Err() != nil:
		return nil, waited, appRefused(AppBindingEnded, "the binding ended while the call waited for a run slot")
	case callCtx.Err() != nil:
		return nil, waited, appRefused(AppRunNotLive, "the run or the call ended while the call waited for a run slot")
	}
	return nil, waited, appRefused(AppRateLimited, "the run is waiting and no run slot came free for this call; try again")
}

// holdSlotOf holds the slot of a run live on this server for work done for it
// outside its loop, waiting at most appSlotWait. A run that is not live here
// holds nothing.
func (s *Server) holdSlotOf(ctx context.Context, runID string) (letGo func(), err error) {
	if s.appRuns == nil {
		return func() {}, nil
	}
	e, ok := s.appRuns.live(runID)
	if !ok {
		return func() {}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, s.appRuns.slotWait)
	defer cancel()
	letGo, _, err = concurrency.RunSlotFrom(e.live.Ctx).Hold(ctx)
	return letGo, err
}

// appLlmInput is a program's chat call (RFC IO §5.1): messages, max_tokens,
// temperature and an output schema, and nothing else. It names no provider,
// model, tier, user tier or tools: the call runs on the run's own model, as a
// single completion (owner ruling, RFC IO §12.3).
type appLlmInput struct {
	// Op may be "chat" or absent: Llm takes no other.
	Op        string          `json:"op,omitempty"`
	Messages  []appLlmMessage `json:"messages"`
	MaxTokens int             `json:"max_tokens,omitempty"`
	// Temperature, 0 to 2. A target with a narrower range gets it clamped
	// to that range (appLlmTemperatureFor).
	Temperature *float64 `json:"temperature,omitempty"`
	// OutputFormat holds the answer to a JSON schema, in the shape a run's
	// output_format takes; its schema at most appLlmMaxSchemaBytes.
	OutputFormat *config.OutputFormat `json:"output_format,omitempty"`

	// schema is OutputFormat's schema as sent; set by parseAppLlm.
	schema json.RawMessage
	// est is what one attempt is admitted at, as admitModel estimates the
	// first; set by callLlm. Each fallback attempt reserves it again.
	est int64
}

type appLlmMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// parseAppLlm reads a chat call. Any key it does not know is refused, not
// dropped: a program asking for a model, a tier or tools must learn it is
// not given them. encoding/json matches keys without regard to case, so
// "Provider" is unknown as "provider" is.
func parseAppLlm(input json.RawMessage) (appLlmInput, *appgrant.Error) {
	invalid := func(format string, a ...any) (appLlmInput, *appgrant.Error) {
		return appLlmInput{}, appRefused(appgrant.RefuseInputInvalid, "Llm: "+format, a...)
	}
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.DisallowUnknownFields()
	var in appLlmInput
	if err := dec.Decode(&in); err != nil {
		return invalid("%v; a chat call takes messages, max_tokens, temperature and output_format only, and runs on the run's own model with no tools", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return invalid("the input is more than one JSON object")
	}
	switch {
	case in.Op != "" && in.Op != "chat":
		return invalid("op %q; the only op is chat", in.Op)
	case len(in.Messages) == 0:
		return invalid("messages is required")
	case len(in.Messages) > appLlmMaxMessages:
		return invalid("%d messages, at most %d", len(in.Messages), appLlmMaxMessages)
	case in.MaxTokens < 0 || in.MaxTokens > appLlmMaxTokens:
		return invalid("max_tokens %d is out of range (0 for the default %d, or 1 to %d)", in.MaxTokens, llmGatewayDefaultMaxTokens, appLlmMaxTokens)
	case in.Temperature != nil && !(*in.Temperature >= 0 && *in.Temperature <= appLlmMaxTemperature):
		// Refused, not clamped: no provider takes it, so the program asked
		// for something no model can give. A value one provider takes and
		// another does not is clamped per target instead.
		return invalid("temperature %v is out of range (0 to %v)", *in.Temperature, appLlmMaxTemperature)
	}
	if in.OutputFormat != nil {
		if err := in.OutputFormat.Validate(); err != nil {
			return invalid("%v", err)
		}
		schema, err := json.Marshal(in.OutputFormat.Schema)
		if err != nil {
			return invalid("output_format.schema: %v", err)
		}
		if len(schema) > appLlmMaxSchemaBytes {
			return invalid("output_format.schema is %d bytes, at most %d", len(schema), appLlmMaxSchemaBytes)
		}
		in.schema = schema
	}
	for i, m := range in.Messages {
		switch m.Role {
		case "system", "user", "assistant":
		default:
			return invalid("messages[%d].role %q; a chat call takes system, user and assistant turns", i, m.Role)
		}
		if m.Content == "" {
			return invalid("messages[%d].content is empty", i)
		}
	}
	if in.MaxTokens == 0 {
		in.MaxTokens = llmGatewayDefaultMaxTokens
	}
	return in, nil
}

// callLlm runs a program's chat call after the run's pre-hooks: the input
// they leave is checked and read again, and may not ask for more output than
// was reserved for it.
func (r *appRuns) callLlm(ctx context.Context, e *appLiveRun, g appgrant.Grant, input json.RawMessage, reserved int) tools.Result {
	d := appgrant.Check(g, appgrant.LlmToolName, input)
	if d.Refusal != nil {
		return tools.AppRefusal(d.Refusal)
	}
	in, refusal := parseAppLlm(input)
	if refusal != nil {
		return tools.AppRefusal(refusal)
	}
	in.MaxTokens = min(in.MaxTokens, reserved)
	in.est = appModelEstimateTokens(string(input)) + int64(in.MaxTokens)
	if r.llm == nil {
		return tools.AppRefusal(appRefused(AppModelUnavailable, "this server makes no chat calls for programs"))
	}
	// The call's usage rows carry origin app, as a tool's do (usageOrigin).
	ctx = tools.WithAppCall(ctx, &tools.AppCall{Grant: g, Tool: appgrant.LlmToolName, Decision: d})
	return r.llm(ctx, e.live, in)
}

// appLlmAnswer is an Llm chat call's result: the completion's text, and
// where and at what size it ran.
type appLlmAnswer struct {
	Provider   string   `json:"provider"`
	Model      string   `json:"model"`
	Text       string   `json:"text"`
	StopReason string   `json:"stop_reason"`
	Usage      llmUsage `json:"usage"`
}

// appLlmChat makes a program's chat call on the live run l (RFC IO §5.1,
// §12.3): first on the provider and model the run's turns resolved to, so it
// reaches nothing the run could not; on a failure the loop would cascade on,
// down the run's own provider cascade (l.Fallback), as the run's turns go.
// Each target is checked as the run's first: not a provider that runs no
// model, and the run's `use model:` asked again, so a rule removed since the
// run started takes effect. A restricted run's calls are made with the
// operator's key refused (RFC AX), on every target. No tools; the provider's
// own slot taken as any call of the run takes it. Every attempt's usage is
// charged to the run, with origin app and the run id, through
// settleAppLlm, which spends it from the binding's budget (the meter on
// ctx). The chat carries text only, so no target needs vision.
func (s *Server) appLlmChat(ctx context.Context, l loop.LiveRun, in appLlmInput) tools.Result {
	if l.Provider == nil || l.Model == "" {
		return tools.AppRefusal(appRefused(AppModelUnavailable, "the run has no model to call"))
	}
	// The run's ctx carries its operator-key stamp (RFC AX); the identity's
	// mark is read again so a ctx that lost the stamp cannot widen the call.
	if tools.RunIdentity(ctx).OperatorKeyRestricted {
		ctx = providers.WithOperatorKeyAllowed(ctx, false)
	}
	prov, model := l.Provider, l.Model
	var failed error
	for moves := 0; ; moves++ {
		if refusal := s.appLlmTargetRefusal(ctx, prov, model); refusal != nil {
			if failed == nil {
				return tools.AppRefusal(refusal)
			}
			return appLlmFailed(fmt.Errorf("%w; the fallback to %s/%s is refused: %s", failed, prov.ID(), model, refusal.Detail))
		}
		var res tools.Result
		var err error
		if moves == 0 {
			// Admitted by callChecked before the call.
			res, err = s.appLlmAttempt(ctx, prov, model, in)
		} else {
			var refusal *appgrant.Error
			res, refusal, err = s.appLlmFallbackAttempt(ctx, prov, model, in)
			if refusal != nil {
				refusal.Detail = fmt.Sprintf("Llm chat: the model call failed: %v; the fallback to %s/%s is refused: %s", failed, prov.ID(), model, refusal.Detail)
				return tools.AppRefusal(refusal)
			}
		}
		if err == nil {
			return res
		}
		failed = err
		// The run's re-resolve feeds the failure to the shared resolver as
		// the run's own does: a 429 cools the (provider, model) and a model
		// fault stalls it, for every tenant. It is what makes the re-resolve
		// walk past the failed pair (the resolver takes no per-call
		// exclusion), so it cannot be skipped here. A program cannot fake
		// such an error: it is the provider's answer to a real call, and a
		// request error (4xx) or a tenant key's refusal touches nothing
		// shared. The owner accepted this effect on 2026-12-20 (RFC IO PR9
		// review); SECURITY.md lists it among the known gaps.
		next, nextModel, ok := l.Fallback(ctx, prov.ID(), model, err, moves)
		if !ok {
			return appLlmFailed(failed)
		}
		prov, model = next, nextModel
	}
}

// appLlmFallbackAttempt admits one fallback attempt and makes it. The
// reservation is released in a defer, so an attempt that panics leaves none
// behind to shrink the binding's budget for the rest of its life.
func (s *Server) appLlmFallbackAttempt(ctx context.Context, prov providers.Provider, model string, in appLlmInput) (tools.Result, *appgrant.Error, error) {
	release, refusal := s.admitAppLlmFallback(ctx, in.est)
	if refusal != nil {
		return tools.Result{}, refusal, nil
	}
	defer release()
	res, err := s.appLlmAttempt(ctx, prov, model, in)
	return res, nil, err
}

// admitAppLlmFallback admits one fallback attempt of a chat call as
// admitModel admits the first: the run's tenant and user under their hard
// token limits, and est reserved against the binding's budget, so a cascade
// of N attempts cannot spend N estimates on one admission. The release is
// called once the attempt is charged.
func (s *Server) admitAppLlmFallback(ctx context.Context, est int64) (func(), *appgrant.Error) {
	rid := tools.RunIdentity(ctx)
	if dec := s.limits.Check(rid.TenantID, rid.UserID); !dec.Allowed {
		msg := "a hard token limit is reached"
		if dec.Refusal != nil && dec.Refusal.Message != "" {
			msg = dec.Refusal.Message
		}
		return nil, appRefused(AppTokenLimitExceeded, "%s", msg)
	}
	m := appMeterOf(ctx)
	if m == nil {
		// A chat is admitted only under a budget (admitModel); a ctx with
		// no meter is no program's call.
		return func() {}, nil
	}
	return m.budget.reserve(est)
}

// appLlmRefusedHere reports whether a call's error was raised by this
// server before any network I/O, so nothing can have been billed: the
// operator key refused to a restricted run (RFC AX), or a lane with no room.
// A cancel is not among them: one that lands after the request left may
// still be billed, and a program could cancel every call on purpose (a ctx
// done before the call is caught by appLlmAttempt, which never calls).
func appLlmRefusedHere(err error) bool {
	var exhausted *concurrency.ErrProviderConcurrencyExhausted
	return errors.Is(err, providers.ErrOperatorKeyForbidden) || errors.As(err, &exhausted) || concurrency.IsQueueFull(err)
}

func appLlmFailed(err error) tools.Result {
	return tools.Result{Text: "Llm chat: the model call failed: " + err.Error(), IsError: true}
}

// appLlmTargetRefusal is why a program's chat may not be made on (prov,
// model), or nil.
func (s *Server) appLlmTargetRefusal(ctx context.Context, prov providers.Provider, model string) *appgrant.Error {
	if s.appLlmSynthetic(prov.ID()) {
		return appRefused(AppModelUnavailable, "the run's provider %s is no model: a chat call has nothing to ask", prov.ID())
	}
	if err := s.askPinnedModelUse(ctx, model); err != nil {
		return appRefused(appgrant.RefuseOpNotGranted, "Llm chat: the run may no longer use model %s: %v", model, err)
	}
	return nil
}

// appLlmAttempt makes one chat call on (prov, model) and charges it. err is
// the provider's failure, for the caller to cascade on; a request that cannot
// be built is an answered refusal, not an error.
func (s *Server) appLlmAttempt(ctx context.Context, prov providers.Provider, model string, in appLlmInput) (tools.Result, error) {
	req := &llmChatRequest{MaxTokens: in.MaxTokens, Temperature: appLlmTemperatureFor(prov, in.Temperature)}
	for _, m := range in.Messages {
		req.Messages = append(req.Messages, llmChatMessage{Role: m.Role, Content: m.Content})
	}
	provReq, err := llmRequestToProviderRequest(req, model, "")
	if err != nil {
		return tools.AppRefusal(appRefused(appgrant.RefuseInputInvalid, "Llm: %v", err)), nil
	}
	provReq.Stream = true
	provReq.Tools = nil
	if in.schema != nil {
		// Sent only to a target that enforces it, and shown in the system
		// prompt to one that does not show it itself, as a run's turn is.
		if providers.EnforcesStructuredOutput(prov, model, false) {
			provReq.OutputFormat = &providers.OutputFormat{Name: in.OutputFormat.EffectiveName(), Schema: in.schema}
		}
		if note, ok := loop.OutputFormatPromptNote(prov, model, false, in.schema); ok {
			provReq.System = append(provReq.System, note)
		}
	}
	providerID := prov.ID()
	if err := ctx.Err(); err != nil {
		// Gone before the call: nothing sent, nothing charged.
		return tools.Result{}, err
	}
	// Every attempt past this point is settled once. One a panic cuts off
	// (in the driver, the stream, the collector) may have reached the
	// provider and produced up to max_tokens of output: it is charged its
	// admission estimate (input plus max_tokens). Its stream's meter is not
	// read, as the meter's tap may still be writing it. The charge also
	// keeps callChecked's floor from charging the call a second time.
	settled := false
	defer func() {
		if settled {
			return
		}
		if r := recover(); r != nil {
			settled = true
			s.chargeAppLlmEstimate(ctx, in.est)
			panic(r)
		}
		s.settleAppLlm(ctx, providerID, model, newGatewayMeter(provReq))
	}()
	ch, meter, err := s.callGateway(ctx, prov, provReq)
	if err != nil {
		// Refused before a stream: charged by the request's size, as a call
		// that reported nothing is, when the provider may have billed it.
		settled = appLlmRefusedHere(err)
		return tools.Result{}, err
	}
	resp, callErr := collectProviderEventsIntoResponse(ch, newLLMID(), newRequestID(), providerID, model)
	// Marked before settling, so a panic inside the settle never charges
	// the attempt a second time.
	settled = true
	s.settleAppLlm(ctx, providerID, model, meter)
	if callErr != nil {
		return tools.Result{}, callErr
	}
	out := appLlmAnswer{Provider: providerID, Model: model, StopReason: resp.StopReason, Usage: resp.Usage}
	// A request with no tools gets no tool calls; one a model sends anyway
	// is dropped, never answered.
	for _, c := range resp.Content {
		if c.Type == "text" {
			out.Text += c.Text
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return tools.Result{Text: "Llm chat: " + err.Error(), IsError: true}, nil
	}
	return tools.Result{Text: string(b)}, nil
}

// appLlmTemperatureFor is t kept within prov's range (its MaxTemperature,
// 2 when it names none); parseAppLlm refused anything outside 0 to 2.
// Clamped rather than refused, since the program cannot know which target of
// the cascade its call lands on.
func appLlmTemperatureFor(prov providers.Provider, t *float64) *float64 {
	if t == nil {
		return nil
	}
	limit := prov.Capabilities().MaxTemperature
	if limit <= 0 {
		limit = appLlmMaxTemperature
	}
	v := *t
	if v > limit {
		v = limit
	}
	return &v
}

// appLlmSynthetic reports whether provider id is served by a driver that
// runs no model: code-js runs the agent's script, and mock answers canned
// text. A program's chat call to either would be answered by something
// that is not a model.
func (s *Server) appLlmSynthetic(id string) bool {
	cfg := s.cfg()
	if cfg == nil {
		return false
	}
	switch cfg.Providers[id].Driver {
	case config.CodeJSProvider, "mock":
		return true
	}
	return false
}

// settleAppLlm charges a program's chat call to the run on ctx, as
// settleGatewayCall charges a gateway call to its caller: a reported call is
// written to the ledger (and spent from the binding through it); one that
// reported nothing is counted against the run's token budgets and the
// binding's by an estimate from its size, and not written to the ledger.
func (s *Server) settleAppLlm(ctx context.Context, providerID, model string, m *gatewayMeter) {
	runID, rid := tools.RunID(ctx), tools.RunIdentity(ctx)
	// On a ctx that outlives the call: the tokens were spent whether or not
	// the program is still there to hear the answer.
	ctx = context.WithoutCancel(ctx)
	if u := m.usage; m.reported && u.InputTokens+u.OutputTokens+u.CacheCreationTokens+u.CacheReadTokens > 0 {
		u.Provider, u.Model = providerID, model
		_ = s.recordCallUsage(ctx, runID, rid, rid.SessionID, 0, &u, store.UsagePurposeGateway)
		return
	}
	s.chargeAppLlmEstimate(ctx, usageest.Tokens(m.inputBytes+m.outputBytes))
}

// chargeAppLlmEstimate charges est tokens of an attempt whose provider
// reported no usage: to the tenant and user limits and to the binding.
func (s *Server) chargeAppLlmEstimate(ctx context.Context, est int64) {
	if est <= 0 {
		return
	}
	rid := tools.RunIdentity(ctx)
	ctx = context.WithoutCancel(ctx)
	s.chargeEstimatedTokens(ctx, rid.TenantID, rid.UserID, est)
	if meter := appMeterOf(ctx); meter != nil {
		meter.spend(est, 0)
	}
}
