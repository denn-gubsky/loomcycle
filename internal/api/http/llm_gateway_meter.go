package http

import (
	"context"
	"log/slog"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/limits"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/usageest"
)

// gatewayMeter accounts for one raw model call: what the provider reported it
// used, and, for a call that ends without a report, how much went in and came
// out.
//
// A gateway call used to be a log line and nothing else. It is metered here
// by watching the provider's own event stream, so every path that serves a
// call — either wire format, streamed or not, ended normally or not — is
// metered by putting its channel through tap, with nothing to remember in the
// path itself.
type gatewayMeter struct {
	// usage is the provider's last usage report; reported says there was one.
	usage    providers.Usage
	reported bool
	// inputBytes is the size of what was sent; outputBytes of what came back.
	// Used only when the provider reported nothing.
	inputBytes, outputBytes int
	// span is the call's model-call span, ended by tap; nil for none.
	span *loop.ModelCall
}

// callGateway calls provider for one gateway request inside a
// loomcycle.model.call span (purpose gateway) that names the caller's tenant,
// so the call is traced like a run's own and the tenant sampler applies to
// it. It returns the call's events through the meter's tap, which ends the
// span with the stream; on a refused call the span is already ended.
func (s *Server) callGateway(ctx context.Context, provider providers.Provider, req providers.Request) (<-chan providers.Event, *gatewayMeter, error) {
	return s.callDirect(ctx, tenantFromCtx(ctx), provider, req)
}

// callDirect is callGateway for a call charged to tenant, which an admin's own
// may not be.
func (s *Server) callDirect(ctx context.Context, tenant string, provider providers.Provider, req providers.Request) (<-chan providers.Event, *gatewayMeter, error) {
	ctx = lcotel.WithTenant(ctx, tenant)
	// A no-trace caller's call is traced by class: a provider's error text
	// can quote the request, which such a caller's content may not leave in.
	mc := loop.StartModelCall(ctx, gatewayModelPurpose, provider, req, s.priceCallFor(ctx, tenant), principalIsNoTrace(ctx))
	ch, err := provider.Call(mc.Ctx(), req)
	if err != nil {
		mc.End(err.Error())
		return nil, nil, err
	}
	m := newGatewayMeter(req)
	m.span = mc
	return m.tap(ch), m, nil
}

// gatewayModelPurpose is loomcycle.model.purpose for a gateway call.
const gatewayModelPurpose = "gateway"

// newGatewayMeter starts a meter for a request about to be sent.
func newGatewayMeter(req providers.Request) *gatewayMeter {
	return &gatewayMeter{inputBytes: usageest.RequestBytes(req)}
}

// tap returns a channel that carries every event of ch, having noted each one
// first. It closes when ch does, after the last event was noted, so a reader
// that has read it to its end may read the meter.
//
// Every reader of a gateway call's events reads to the end, including after an
// error: a usage report is often the LAST thing a provider sends.
func (m *gatewayMeter) tap(ch <-chan providers.Event) <-chan providers.Event {
	out := make(chan providers.Event)
	safego.Go(context.Background(), "gateway.meter_tap", func() {
		finished := false
		defer func() {
			if !finished {
				failGatewayStream(m, ch, out)
			}
			close(out)
		}()
		for ev := range ch {
			m.note(ev)
			if m.span != nil {
				m.span.Observe(ev)
			}
			out <- ev
		}
		finished = true
		if m.span != nil {
			m.span.End("the response stream ended before the model finished")
		}
	})
	return out
}

// errGatewayTapPanicked is the error a gateway call reports when its tap
// panicked mid-stream (safego logs and counts the panic).
const errGatewayTapPanicked = "the response stream failed on an internal error"

// failGatewayStream ends a call whose tap panicked: the reader gets an error
// event, so a truncated stream is never answered as a finished completion; the
// span is ended; and the provider's stream is read to its end, so its driver is
// not left blocked on a send nobody receives. Each step recovers on its own:
// the tap already failed once.
func failGatewayStream(m *gatewayMeter, ch <-chan providers.Event, out chan<- providers.Event) {
	out <- providers.Event{Type: providers.EventError, Error: errGatewayTapPanicked}
	if m.span != nil {
		safego.Run(context.Background(), "gateway.meter_tap_end", func() { m.span.End(errGatewayTapPanicked) })
	}
	safego.Go(context.Background(), "gateway.meter_tap_drain", func() {
		for range ch {
		}
	})
}

// note records what one event says about the call's size.
func (m *gatewayMeter) note(ev providers.Event) {
	if ev.Usage != nil {
		// Where a report rides is the driver's choice: on Done for every
		// real driver, on a usage event for a stream the run loop produced.
		m.usage, m.reported = *ev.Usage, true
	}
	m.outputBytes += usageest.EventBytes(ev)
}

// settleGatewayCall closes the account for one gateway call.
//
// A call the provider reported on is written to the usage ledger and counted
// against the caller's budget, whole: cache-creation and cache-read tokens
// are tokens a run's budget counts, so they count here.
//
// A call that ended with NO report — the caller hung up, the provider failed
// first, or it reported zero — is counted against the BUDGET by an estimate
// from its size, and written to the log, but not to the ledger. Counting
// nothing would make "read the answer, then drop the connection before the
// usage arrives" a way to call the model for free under a hard limit. Writing
// a guess into the ledger would put a number nobody measured into what an
// operator bills from. The budget is the control; the ledger is the record.
//
// The estimate is kept in the store's budget state (UsageEstimateAdd), which
// the counter is rebuilt from at a restart, so a restart does not give the
// tokens back. A failed write is logged and the call still counts on this
// replica: a budgeting fault never fails a call that was already served.
//
// req.UserID is the request's own user field, used only when there is no
// principal. The call belongs to no run, so it is filed under the caller
// alone, as an off-run decision is.
func (s *Server) settleGatewayCall(ctx context.Context, req *llmChatRequest, providerID, modelID string, m *gatewayMeter) {
	tenant, user := tenantFromCtx(ctx), auth.SubjectForFairness(ctx, req.UserID)
	s.settleDirectCall(ctx, tools.RunIdentityValue{TenantID: tenant, UserID: user, UserTier: req.UserTier, ModelTier: gatewayUsageTier(req)}, providerID, modelID, m)
}

// settleDirectCall is settleGatewayCall for the payer rid names.
func (s *Server) settleDirectCall(ctx context.Context, rid tools.RunIdentityValue, providerID, modelID string, m *gatewayMeter) {
	tenant, user := rid.TenantID, rid.UserID
	// A report of zero tokens for a call that sent a prompt is not a report:
	// it is a driver or a provider that did not count. Treating it as "this
	// call was free" would let any provider that omits its usage serve
	// unmetered calls, so it falls through to the estimate like no report.
	if u := m.usage; m.reported && u.InputTokens+u.OutputTokens+u.CacheCreationTokens+u.CacheReadTokens > 0 {
		// The provider and model the call was dispatched to: a usage row is
		// priced by them.
		u.Provider, u.Model = providerID, modelID
		// On a ctx that outlives the request: the tokens were spent whether
		// or not the caller is still there to hear the answer.
		_ = s.recordCallUsage(context.WithoutCancel(ctx), "", rid, "", 0, &u, store.UsagePurposeGateway)
		return
	}
	est, kept := s.chargeEstimate(ctx, tenant, user, m.inputBytes+m.outputBytes)
	if est == 0 {
		return
	}
	slog.Warn("llm_gateway: no usage report (call ended early or failed) — counted estimated tokens against the budget, not written to the usage ledger",
		"provider", providerID, "model", modelID, "user_id", user, "estimated_tokens", est, "persisted", kept)
}

// chargeEstimate counts a call that reported no usage against its caller's
// budget, by an estimate from its size in bytes, and keeps the estimate in
// the store's budget state so a restart does not give it back. It returns
// the estimate and how it was kept, for the caller's log line. Not written
// to the ledger: see settleGatewayCall.
func (s *Server) chargeEstimate(ctx context.Context, tenant, user string, bytes int) (est int64, kept string) {
	est = usageest.Tokens(bytes)
	if est == 0 {
		return 0, ""
	}
	return est, s.chargeEstimatedTokens(ctx, tenant, user, est)
}

// chargeEstimatedTokens counts est estimated tokens against (tenant, user)'s
// budget and keeps them in the store's budget state, returning how they were
// kept for the caller's log line.
func (s *Server) chargeEstimatedTokens(ctx context.Context, tenant, user string, est int64) (kept string) {
	s.limits.Add(tenant, user, est)
	kept = "kept"
	if s.store == nil {
		kept = "not kept across a restart (no store)"
	} else if err := s.store.UsageEstimateAdd(context.WithoutCancel(ctx), tenant, user, limits.MonthStart(time.Now()), est); err != nil {
		kept = "not kept across a restart: " + err.Error()
	}
	return kept
}

// estimateCharger is a run's loop.RunOptions.ChargeEstimate: a model call of
// the run that ended before its done event (a cancel, a mid-stream failure)
// reported no usage, and is counted against the budget of the identity its
// measured calls are recorded under (recordCallUsage) by the loop's estimate,
// as an unreported gateway call is: kept across a restart, not written to the
// ledger. ctx is the run's; the write outlives its cancel, which is often what
// cut the call off.
func (s *Server) estimateCharger(ctx context.Context, runID string, rid tools.RunIdentityValue) func(int64) {
	return func(est int64) {
		kept := s.chargeEstimatedTokens(ctx, rid.TenantID, rid.UserID, est)
		slog.InfoContext(ctx, "run: a model call ended before its usage report — counted estimated tokens against the budget, not written to the usage ledger",
			"run_id", runID, "tenant", rid.TenantID, "user_id", rid.UserID, "estimated_tokens", est, "persisted", kept)
	}
}

// gatewayUsageTier is the tier a gateway call is recorded under: pinned when
// the request names its model (the resolver at most finds the provider hosting
// it), else the tier it was resolved through, "default" when it named none —
// the same defaulting resolveGatewayRequest applies.
func gatewayUsageTier(req *llmChatRequest) string {
	if req.Model != "" {
		return store.UsageTierPinned
	}
	if req.Tier == "" {
		return "default"
	}
	return req.Tier
}
