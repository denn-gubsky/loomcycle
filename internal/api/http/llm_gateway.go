package http

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lanegate"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/resolve"
)

// llm_gateway.go — v0.11.0 LLM Gateway endpoint.
//
// POST /v1/_llm/chat exposes the resolver + provider auth + retry
// layer as a direct LLM call surface, bypassing the agent loop.
//
// What this handler DOES:
//   - Parse + validate the wire request shape
//   - Run the resolver with the request's tier / explicit-pin hints
//   - Look up the chosen provider from the registry
//   - Acquire a per-user semaphore slot when user_id is set
//   - Translate the wire shape into a providers.Request
//   - Call provider.Call() directly (no agent loop)
//   - Stream events as SSE OR collect into a non-streaming response
//   - Log a structured "llm_gateway: ..." line per request for
//     always-on audit (v0.11.1 will add a dedicated audit-event table)
//
// What this handler does NOT do (deliberately):
//   - No runs-table row per request — gateway calls are too high-cardinality
//   - No cross-provider mid-call fallback — single call per request;
//     same-provider rate-limit retry inside the driver still applies
//   - No hooks, no snapshots, no transcript persistence
//   - No `runs/<id>` audit-event row (the events table has a NOT NULL
//     FK to runs which we don't want to fake)
//
// Bearer-authed admin scope (same authMiddleware as every /v1/_*
// endpoint). Operator-trust callers only.

const (
	llmGatewayMaxRequestBytes  = 1 << 20 // 1 MiB cap on request body
	llmGatewayDefaultMaxTokens = 4096
)

// handleLLMChat serves POST /v1/_llm/chat. Supports both stream:false
// (single JSON response) and stream:true (SSE) based on the request
// body flag.
func (s *Server) handleLLMChat(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, llmGatewayMaxRequestBytes))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "read body: "+err.Error())
		return
	}
	if len(body) == 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "empty body")
		return
	}

	var req llmChatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
		return
	}

	d, ok := s.prepareGatewayDispatch(w, r, &req)
	if !ok {
		return
	}
	defer d.release()
	r = r.WithContext(d.ctx)

	if req.Stream {
		s.serveLLMChatStream(w, r, &req, d.requestID, d.providerID, d.modelID, d.provider, d.provReq, d.startedAt)
		return
	}
	s.serveLLMChatJSON(w, r, &req, d.requestID, d.providerID, d.modelID, d.provider, d.provReq, d.startedAt)
}

// gatewayDispatch carries the validated + resolved state both the
// native loomcycle handler and the v0.11.3 OpenAI-compat shim need to
// proceed past the parse step. Centralising the validation +
// resolve + semaphore-acquire flow here keeps security policy
// (per-user quota, resolver pin precedence, log auditing) in one
// place — the shim is a wire-format translator, not a separate
// dispatch path.
type gatewayDispatch struct {
	// ctx is the request's, with what picks the call's provider key on it; the
	// call must be made on it.
	ctx        context.Context
	requestID  string
	providerID string
	modelID    string
	provider   providers.Provider
	provReq    providers.Request
	startedAt  time.Time
	release    func()
}

// prepareGatewayDispatch runs the shared validation + resolution +
// quota-acquire steps. Writes the error response and returns ok=false
// when any step fails; otherwise returns a dispatch handle the caller
// uses to serve the response in its native wire format. Caller MUST
// defer dispatch.release() to release the semaphore slot.
func (s *Server) prepareGatewayDispatch(w http.ResponseWriter, r *http.Request, req *llmChatRequest) (gatewayDispatch, bool) {
	if len(req.Messages) == 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "messages is required and must be non-empty")
		return gatewayDispatch{}, false
	}
	if req.MaxTokens <= 0 {
		req.MaxTokens = llmGatewayDefaultMaxTokens
	}

	// The call is made on the caller's own stored key when it has one, as a
	// run's is, and a restricted caller (RFC AX) never on the operator's.
	ctx := s.withOffRunCredentials(r.Context(), s.operatorKeyRestrictedForCtx(r.Context()))

	// The caller's token budget, checked as a run's admission checks it. A
	// gateway call spends the same tokens a run does; without this a caller at
	// its hard ceiling was refused new runs and could go on calling the model
	// here.
	if !s.admitGatewayBudget(w, r, req.UserID) {
		return gatewayDispatch{}, false
	}

	requestID := newRequestID()
	startedAt := time.Now()

	providerID, modelID, effort, err := s.resolveGatewayRequest(ctx, req)
	var denied *errACLDenied
	if errors.As(err, &denied) {
		writeACLDenied(w, denied.surface, denied.decision)
		return gatewayDispatch{}, false
	}
	if errors.Is(err, resolve.ErrOperatorKeyRestricted) {
		writeJSONError(w, http.StatusForbidden, "operator_key_restricted", operatorKeyRestrictedMsg)
		return gatewayDispatch{}, false
	}
	if err != nil {
		// Mirror the agent-run path: ErrTierUnavailable /
		// ErrPinUnavailable map to 503 (retryable) so adapter
		// consumers can apply retry-with-backoff. Everything else
		// stays 400 (client config issue).
		writeJSONError(w, resolveErrorToStatus(err), "resolve_failed", err.Error())
		return gatewayDispatch{}, false
	}
	provider, err := s.providerFor(ctx, tenantFromCtx(ctx), providerID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "provider_unavailable", err.Error())
		return gatewayDispatch{}, false
	}
	keys := offRunKeys(ctx)
	// Both asked before the first byte is written: the driver would refuse the
	// call too, but inside a stream that has already answered 200.
	if !providers.OperatorKeyAllowed(ctx) && !s.providerKeyable(ctx, providerID, keys.tenantID, "", keys.userID) {
		writeJSONError(w, http.StatusForbidden, "operator_key_restricted", operatorKeyRestrictedMsg)
		return gatewayDispatch{}, false
	}
	if err := s.checkOwnKey(keys, providerID); err != nil {
		writeJSONError(w, http.StatusBadRequest, "provider_unavailable", err.Error())
		return gatewayDispatch{}, false
	}

	provReq, err := llmRequestToProviderRequest(req, modelID, effort)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return gatewayDispatch{}, false
	}
	// Force-stream the provider call: every driver streams natively,
	// and we re-aggregate for the non-streaming response path. Lets
	// us emit content_block_delta frames live when stream:true.
	provReq.Stream = true

	// The provider Hold returns makes the request's one call: when the provider
	// is capped it is the driver itself, on the call slot already held.
	held := provider
	release, err := s.acquireDirectSlots(ctx, req.UserID, func(ctx context.Context) (func(), error) {
		p, rel, err := lanegate.Hold(ctx, provider, provReq)
		if err == nil {
			held = p
		}
		return rel, err
	})
	if err != nil {
		writeQuotaError(w, err)
		return gatewayDispatch{}, false
	}
	provider = held

	return gatewayDispatch{
		ctx:        ctx,
		requestID:  requestID,
		providerID: providerID,
		modelID:    modelID,
		provider:   provider,
		provReq:    provReq,
		startedAt:  startedAt,
		release:    release,
	}, true
}

// acquireDirectSlots takes what a request sent DIRECTLY — outside any run — runs
// on: its place under the caller's per-user cap, a global slot, and its
// provider's call slot. hold takes that provider slot, under the ctx it is given
// (which carries the queue bound and the caller's fairness identity). The LLM
// gateway and POST /v1/embeddings use it.
//
// Nothing else limits how many direct requests can pile onto a saturated
// provider. Two rules keep one caller from hurting everyone else, and both are
// about never BLOCKING on one slot while holding the other:
//
//   - It never waits for the provider while holding a global slot. Otherwise
//     every request queued on a saturated provider would sit on a global slot,
//     and a handful of them would use the global cap up for every tenant.
//   - It never waits for a global slot while holding the provider's. A run
//     takes its global slot and then waits for the provider; a request holding
//     the provider and waiting for a global slot would face it the other way
//     round.
//
// The caller's per-user cap is a third thing, and it is held THROUGHOUT: the
// request is counted against its user from before it takes anything until it is
// over, waiting for the provider included. Counted only while it held a global
// slot, one user could pile waiting requests onto the provider past their cap
// and fill its bounded queue for everyone else.
//
// So: the per-user reservation, then a global slot, then the provider slot only
// if one is free at once. The global slot is waited for in the run queue, taking
// turns with runs and other users and with no timeout, as a run waits (RFC EI
// P3); only the caller leaving ends that wait, and a full queue refuses it
// (backpressure). If the provider is busy the global slot is given back
// and the request queues for the provider — still counted against its user,
// taking turns with other users, bounded by provider_queue_depth (past it:
// provider_concurrency_exhausted). Once it has the provider slot it takes a
// global slot without waiting; if none is free it gives the provider slot back
// and is refused (backpressure). The errors are the ones writeQuotaError maps.
func (s *Server) acquireDirectSlots(ctx context.Context, wireUserID string, hold func(ctx context.Context) (func(), error)) (func(), error) {
	tenantID := tenantFromCtx(ctx)
	// RFC L: an authenticated principal's Subject is the authoritative fairness
	// key (a caller can't forge a different user_id to dodge their cap); the
	// wire user_id is only the fallback for open / un-authed mode. An empty key
	// bypasses the per-user cap (global semaphore only).
	userID := auth.SubjectForFairness(ctx, wireUserID)

	user, err := s.sem.ReserveUser(ctx, tenantID, userID)
	if err != nil {
		return nil, err
	}
	global, err := s.sem.AdmitSlot(ctx, tenantID, userID)
	if err != nil {
		user()
		return nil, err
	}
	// The provider's queue takes turns across (tenant, user), which it reads off
	// the run identity on ctx. A direct request is no run — no run id, so it
	// earns no lease — but it has the same fairness identity as a run would.
	laneCtx := providers.WithRunMeta(ctx, providers.RunMeta{TenantID: tenantID, UserID: userID})
	// Bound 0: take the provider's slot only if that needs no wait.
	lane, err := hold(lanegate.WithQueueBound(laneCtx, 0))
	if err == nil {
		return func() { lane(); global(); user() }, nil
	}
	global()
	if !concurrency.IsProviderConcurrencyExhausted(err) {
		user()
		return nil, err
	}

	lane, err = hold(lanegate.WithQueueBound(laneCtx, s.cfg().Concurrency.ProviderQueueDepthOrDefault()))
	if err != nil {
		user()
		return nil, err
	}
	global, err = s.sem.TryAcquire()
	if err != nil {
		lane()
		user()
		return nil, err
	}
	return func() { lane(); global(); user() }, nil
}

// serveLLMChatJSON drains the provider channel and writes a single
// JSON response per the non-streaming wire shape.
func (s *Server) serveLLMChatJSON(
	w http.ResponseWriter, r *http.Request,
	req *llmChatRequest, requestID, providerID, modelID string,
	provider providers.Provider, provReq providers.Request,
	startedAt time.Time,
) {
	ch, meter, err := s.callGateway(r.Context(), provider, provReq)
	if err != nil {
		writeGatewayCallError(w, err)
		return
	}
	// Deferred: however this function leaves, the call is settled.
	defer s.settleGatewayCall(r.Context(), req, providerID, modelID, meter)
	id := newLLMID()
	resp, err := collectProviderEventsIntoResponse(ch, id, requestID, providerID, modelID)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "provider_call_failed", err.Error())
		return
	}
	logGatewayRequest(requestID, providerID, modelID, req.Tier, req.UserID,
		resp.Usage.InputTokens, resp.Usage.OutputTokens, resp.StopReason,
		time.Since(startedAt), nil)
	writeJSONOK(w, resp)
}

// writeGatewayCallError answers a call that failed before it streamed anything.
// The caller's own key being unusable (expired, for one) is for the caller to
// fix: a 502 would have its client retry it.
func writeGatewayCallError(w http.ResponseWriter, err error) {
	if errors.Is(err, providers.ErrCredentialUnusable) || errors.Is(err, providers.ErrOwnProviderKey) {
		writeJSONError(w, http.StatusBadRequest, "credential_unusable", err.Error())
		return
	}
	writeJSONError(w, http.StatusBadGateway, "provider_call_failed", err.Error())
}

// serveLLMChatStream proxies the provider event channel out as SSE
// frames in the Anthropic-style streaming format. Emits provider_chosen
// first, then content_block_delta per token, message_delta + done at
// completion.
func (s *Server) serveLLMChatStream(
	w http.ResponseWriter, r *http.Request,
	req *llmChatRequest, requestID, providerID, modelID string,
	provider providers.Provider, provReq providers.Request,
	startedAt time.Time,
) {
	stream, ok := newSSE(w)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming_unsupported",
			"response writer does not support streaming")
		return
	}
	stream.start()
	stream.startKeepalive(r.Context(), 15*time.Second)
	defer stream.end()
	stream.sendRaw("provider_chosen", llmStreamProviderChosen{
		Provider:  providerID,
		Model:     modelID,
		RequestID: requestID,
	})

	ch, meter, err := s.callGateway(r.Context(), provider, provReq)
	if err != nil {
		stream.sendRaw("error", llmStreamError{
			Type:    "provider_error",
			Code:    "provider_call_failed",
			Message: err.Error(),
		})
		logGatewayRequest(requestID, providerID, modelID, req.Tier, req.UserID, 0, 0, "error", time.Since(startedAt), err)
		return
	}
	defer s.settleGatewayCall(r.Context(), req, providerID, modelID, meter)

	// Block-index lifecycle: the gateway owns the index exclusively
	// here (translate helpers in llm_gateway_translate.go don't
	// mutate it). nextBlockIndex is the index that WILL be assigned
	// to the next content_block_start. openBlockIndex is the index
	// of the currently-open block, or -1 when no block is open.
	// Starting at 0 guarantees the first block — text or tool_use —
	// lands at index 0, matching Anthropic's protocol contract that
	// adapters key off.
	nextBlockIndex := 0
	openBlockIndex := -1
	var (
		usage      llmUsage
		stopReason string
		id         = newLLMID()
		runErr     error
	)
	closeOpenBlock := func() {
		if openBlockIndex >= 0 {
			stream.sendRaw("content_block_stop", llmStreamContentBlockStop{Index: openBlockIndex})
			openBlockIndex = -1
		}
	}
	for ev := range ch {
		switch ev.Type {
		case providers.EventText:
			if openBlockIndex < 0 {
				stream.sendRaw("content_block_start", llmStreamContentBlockStart{
					Index: nextBlockIndex,
					Block: llmContentBlock{Type: "text", Text: ""},
				})
				openBlockIndex = nextBlockIndex
				nextBlockIndex++
			}
			stream.sendRaw("content_block_delta", llmStreamContentBlockDelta{
				Index: openBlockIndex,
				Delta: llmStreamDelta{Type: "text_delta", Text: ev.Text},
			})
		case providers.EventToolCall:
			block := toolUseBlockFromEvent(ev)
			if block == nil {
				continue
			}
			closeOpenBlock()
			stream.sendRaw("content_block_start", llmStreamContentBlockStart{
				Index: nextBlockIndex,
				Block: *block,
			})
			openBlockIndex = nextBlockIndex
			nextBlockIndex++
			closeOpenBlock()
		case providers.EventUsage, providers.EventDone:
			// Usage rides on Done for every real driver (gatewayUsageOf).
			if u, ok := gatewayUsageOf(ev); ok {
				usage = u
			}
			if ev.StopReason != "" {
				stopReason = ev.StopReason
			}
			if frame := usageFrameFromEvent(ev); frame != nil {
				stream.sendRaw("message_delta", *frame)
			}
		case providers.EventError:
			closeOpenBlock()
			stream.sendRaw("error", llmStreamError{
				Type:    "provider_error",
				Code:    "provider_call_failed",
				Message: ev.Error,
			})
			runErr = errors.New(ev.Error)
		}
	}
	closeOpenBlock()
	if stopReason == "" && runErr == nil {
		stopReason = "end_turn"
	}
	if runErr == nil {
		stream.sendRaw("done", llmStreamDone{
			ID:         id,
			StopReason: stopReason,
			Usage:      usage,
		})
	}
	logGatewayRequest(requestID, providerID, modelID, req.Tier, req.UserID,
		usage.InputTokens, usage.OutputTokens, stopReason,
		time.Since(startedAt), runErr)
}

// resolveGatewayRequest applies the RFC §"Provider routing" precedence:
//
//  1. Explicit provider + model — both pinned; resolver still validates.
//  2. Explicit provider only — resolver picks the best model in that
//     provider given tier/user_tier.
//  3. Explicit model only — resolver picks the provider hosting that
//     model.
//  4. Neither — full resolver pick by tier/user_tier.
//
// All paths honor the user_tier overlay when set.
//
// Every path asks the caller's `use tier:` and `use model:` as a run's
// resolution does (RFC FY Part E): a raw model call must not reach a model
// the caller's rules keep its runs from.
func (s *Server) resolveGatewayRequest(ctx context.Context, req *llmChatRequest) (providerID, modelID, effort string, err error) {
	// When BOTH provider and model are set, the resolver's pin path
	// is essentially a validation pass: it checks the candidate is in
	// the operator's matrix (or accepts it as an explicit pin). No
	// tier needed.
	if req.Provider != "" && req.Model != "" {
		// v1 simplifies by trusting an explicit pin. The provider
		// lookup downstream (s.providers.Get) is the validation
		// gate — registry returns an error if the provider isn't
		// registered.
		if err := s.askPinnedModelUse(ctx, req.Model); err != nil {
			return "", "", "", err
		}
		return req.Provider, req.Model, "", nil
	}

	// Tier-driven path. Need a resolver for any path that isn't a
	// full explicit pin.
	if s.resolver == nil {
		return "", "", "", errors.New("resolver not configured; explicit provider+model required")
	}
	tier := req.Tier
	if tier == "" {
		tier = "default"
	}
	models, err := s.tenantModels(ctx, tenantFromCtx(ctx))
	if err != nil {
		return "", "", "", err
	}
	if err := brokenRoute(models, config.AgentDef{Provider: req.Provider, Model: req.Model, Tier: tier}, req.UserTier); err != nil {
		return "", "", "", err
	}
	r := resolve.AgentRequest{
		Name:        "llm_gateway",
		PinProvider: req.Provider,
		PinModel:    req.Model,
		Tier:        tier,
		UserTier:    userTierOverlay(models, req.UserTier),
		Library:     libraryOf(models),
	}
	// Judged by the key the call will use, as a run's resolution is.
	keys := offRunKeys(ctx)
	if !providers.OperatorKeyAllowed(ctx) {
		r.KeyableProviders = s.keyableProvidersFor(ctx, r, keys.tenantID, "", keys.userID)
	}
	r.KeyOwners = s.keyOwners(keys, r)
	dec, err := s.resolveInference(ctx, r)
	if err != nil {
		return "", "", "", err
	}
	return dec.Provider, dec.Model, dec.Effort, nil
}

// admitGatewayBudget refuses a raw model call from a caller at its hard token
// ceiling, with the answer a run start gets. wireUser is the request's own
// user field, used only when there is no principal.
func (s *Server) admitGatewayBudget(w http.ResponseWriter, r *http.Request, wireUser string) bool {
	dec := s.limits.Check(tenantFromCtx(r.Context()), auth.SubjectForFairness(r.Context(), wireUser))
	if dec.Allowed {
		return true
	}
	writeTokenLimitError(w, dec.Refusal)
	return false
}

// logGatewayRequest emits the always-on structured audit line. The
// `llm_gateway:` prefix lets operators scrape via `grep llm_gateway`
// or a log shipper rule. v0.11.1 follow-up adds a dedicated gateway
// events table backed by a queryable HTTP endpoint.
func logGatewayRequest(
	requestID, providerID, modelID, tier, userID string,
	inputTokens, outputTokens int,
	stopReason string,
	latency time.Duration,
	runErr error,
) {
	status := "ok"
	if runErr != nil {
		status = "error"
	}
	slog.Info("llm_gateway: request",
		"request_id", requestID, "provider", providerID, "model", modelID, "tier", tier, "user_id", userID,
		"input_tokens", inputTokens, "output_tokens", outputTokens, "stop_reason", stopReason,
		"latency_ms", latency.Milliseconds(),
		"status", status,
		"err", errString(runErr),
	)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "req_" + hex.EncodeToString(b[:])
}

func newLLMID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "llm_" + hex.EncodeToString(b[:])
}
