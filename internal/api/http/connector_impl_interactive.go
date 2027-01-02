package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/walkaccess"
)

// connector_impl_interactive.go — RFC AI. The interactive-session operations
// (steer + re-attach) lifted onto the Connector so gRPC dispatches through the
// SAME in-process steer registry / store the HTTP handlers own (one process →
// a gRPC steer reaches an HTTP-started run and vice versa). Mirrors the v0.33.0
// CompactRun lift; the HTTP handlers (handleRunInput / handleRunStream) call
// these too, so there's one implementation per operation.

// SteerRun implements connector.Connector. It is the transport-agnostic core of
// POST /v1/runs/{run_id}/input: tenant-ownership gate + steerReg.Push. `source`
// is resolved by the caller at its auth boundary (HTTP: cookie→webui else api;
// gRPC: always api) — never trusted from the wire. Cross-replica routing is
// inherited from steerReg.Push (a local miss delegates to the cluster
// coordinator).
func (s *Server) SteerRun(ctx context.Context, runID, text, source string, sg connector.SteerSuggestion) (bool, error) {
	if s.steerReg == nil {
		return false, connector.ErrSteeringUnavailable
	}
	text = strings.TrimSpace(text)
	if text == "" {
		// Callers validate too (HTTP 422 / gRPC InvalidArgument); this is a
		// defensive floor so an empty turn never reaches the loop.
		return false, connector.ErrRunNotInFlight
	}
	return s.steerRun(ctx, runID, withSuggestion(steer.Message{Text: text, Source: source}, sg))
}

// withSuggestion stamps what the turn says about the suggestion shown at the
// park (RFC IS) onto the message the loop receives.
func withSuggestion(m steer.Message, sg connector.SteerSuggestion) steer.Message {
	m.SuggestionUsed, m.SkipSuggestion = sg.Used, sg.Skip
	return m
}

// SteerRunContent is SteerRun for a turn given as content blocks: checked,
// the caller's runtime-only kinds demoted as every intake does, and pushed
// with the fenced text beside the blocks (steer.Message.Content).
func (s *Server) SteerRunContent(ctx context.Context, runID string, content []loop.PromptContentBlock, source string, sg connector.SteerSuggestion) (bool, error) {
	if s.steerReg == nil {
		return false, connector.ErrSteeringUnavailable
	}
	blocks, err := steerBlocks(content)
	if err != nil {
		return false, err
	}
	return s.steerRun(ctx, runID, withSuggestion(steer.Message{Text: loop.SteerTurnText(blocks), Content: blocks, Source: source}, sg))
}

// steerBlocks checks a turn given as content blocks: at least one, each
// trusted-text (or untyped) or untrusted-block with non-blank text.
func steerBlocks(content []loop.PromptContentBlock) ([]steer.Block, error) {
	if len(content) == 0 {
		return nil, fmt.Errorf("%w: content has no block", connector.ErrSteerContentInvalid)
	}
	segs := loop.DemoteRuntimeKinds([]loop.PromptSegment{{Role: "user", Content: content}})
	out := make([]steer.Block, 0, len(content))
	for i, c := range segs[0].Content {
		switch c.Type {
		case "", "trusted-text", "untrusted-block":
		default:
			return nil, fmt.Errorf("%w: content[%d]: type %q is not taken here (trusted-text or untrusted-block)", connector.ErrSteerContentInvalid, i, c.Type)
		}
		if strings.TrimSpace(c.Text) == "" {
			return nil, fmt.Errorf("%w: content[%d]: text is empty", connector.ErrSteerContentInvalid, i)
		}
		out = append(out, steer.Block{Type: c.Type, Kind: c.Kind, Text: c.Text})
	}
	return out, nil
}

// steerRun is SteerRun's gates and push, for a checked message.
func (s *Server) steerRun(ctx context.Context, runID string, m steer.Message) (bool, error) {
	// A caller whose own runs are no-trace does not get its words stored by
	// writing them into somebody's ordinary run. Before the run is looked at:
	// the answer is the same whatever the run is, so it tells the caller
	// nothing about one.
	if principalIsNoTrace(ctx) {
		return false, errNoTracePrincipalWrite
	}
	// Tenant-ownership gate: a cross-tenant (or unknown) run is folded into an
	// opaque ErrRunNotInFlight — run_ids are not secret, so the gate must not
	// become an existence oracle. Mirrors handleRunInput's gate exactly. A run
	// this replica does not have is gated as retune gates it: live on the
	// replica that owns it, where the push below routes. A run of the caller's
	// that has not started is ErrRunQueued from either.
	if err := s.startingRunErr(ctx, runID); err != nil {
		return false, err
	}
	if entry, ok := s.steerReg.Get(runID); ok {
		if !s.liveRunOwnershipOK(ctx, entry) {
			return false, connector.ErrRunNotInFlight
		}
	} else if s.store == nil {
		return false, connector.ErrRunNotInFlight
	} else if _, err := s.remoteRunForSteer(ctx, runID); err != nil {
		return false, err
	}
	// Every message is a run start, as a continuation is, and is counted the
	// same way: otherwise a token with a rate drives one interactive run as
	// fast as it likes. Not only a message to a parked run: one sent mid turn
	// is still queued when the turn ends, and the run answers it in another
	// turn instead of parking (finishSteer). Whether a message starts a turn
	// is settled only then, after it was sent, so no check made here can
	// tell, and a "parked?" test would be a free pass for a caller who times
	// its messages. After the ownership gate, so the refusal says nothing
	// about a run the caller may not reach. A retune sent with the message
	// (HTTP input, gRPC RunInput) has been stored by now; it is a merge of
	// the same values, so the caller's retry after the wait applies it
	// unchanged.
	if err := s.admitPrincipalRate(ctx); err != nil {
		return false, err
	}
	// A message to a run is stored as its input and, in a cluster, carried to
	// the replica that owns the run in a notification. A no-trace run takes
	// what it was started with and nothing after.
	if s.runIsNoTrace(ctx, runID) {
		return false, &noTraceRefusal{Status: 409, Msg: "a no-trace run cannot be sent a message: it would be stored and relayed"}
	}
	// A turn someone other than the run's user sends is acted on without the
	// user's own credentials, from that turn on. Recorded before it is pushed,
	// so the run (here or on another replica) finds it when it takes the turn.
	if err := s.withholdForOtherSender(ctx, runID); err != nil {
		return false, err
	}
	m.EnqueuedAt = time.Now()
	delivered, err := s.steerReg.Push(ctx, runID, sentBy(ctx, m))
	switch {
	case errors.Is(err, steer.ErrQueueFull):
		return false, connector.ErrSteerQueueFull
	case errors.Is(err, steer.ErrRunNotFound):
		return false, connector.ErrRunNotInFlight
	case err != nil:
		return false, err
	}
	return delivered, nil
}

// liveRunOwnershipOK is the ownership gate for a run live in this replica's
// steer registry, shared by SteerRun, CancelTurn and runForSteer. The entry's
// session decides; an entry with no session is gated on the run's own row,
// read through the tenant-scoped store. Both used to be skipped when the
// entry carried no session (or the server had no store), so any caller could
// steer, retune or stop such a run. No production path registers one today —
// every run is created under a session, and no entry is registered without a
// store — so this closes the gate for the next path that does.
//
// Fails closed: no store, an unreadable session or row, or one outside the
// caller's reach all read as not owned. Callers fold a false into the opaque
// not-in-flight, so the gate is no existence oracle.
func (s *Server) liveRunOwnershipOK(ctx context.Context, entry steer.Entry) bool {
	if s.store == nil {
		return false
	}
	if entry.SessionID != "" {
		sess, err := s.store.GetSession(ctx, entry.SessionID)
		if err != nil || !sessionOwnershipOK(ctx, sess) {
			return false
		}
	} else if run, err := s.tenantStore(ctx).GetRun(ctx, entry.RunID); err != nil || !runOwnershipOK(ctx, run) {
		return false
	}
	return s.allowlistReachesRun(ctx, entry.RunID)
}

// StreamRunEvents implements connector.Connector — the transport-agnostic core
// of GET /v1/runs/{run_id}/stream: tenant-ownership gate + the shared
// streamRunEvents tail engine (which replays the operator's own turns per RFC
// AI S1). It needs only the store (no steerReg). The HTTP handler emits its own
// side-channel `agent` frame; a gRPC StreamRun handler synthesizes an `agent`
// Event before calling this.
func (s *Server) StreamRunEvents(ctx context.Context, runID string, fromSeq int64, visit connector.RunEventVisitor) error {
	if s.store == nil {
		return connector.ErrSteeringUnavailable
	}
	// Tenant-ownership gate via the tenant-scoped accessor: a cross-tenant or
	// missing run both fold into the opaque ErrRunNotInFlight (no existence
	// oracle). Super-admin / legacy / open see all.
	// A member reads its own runs, and those of a walk a rule opens to it: the
	// replay carries the run's input and answer.
	run, err := s.tenantStore(ctx).GetRun(ctx, runID)
	if err != nil {
		return connector.ErrRunNotInFlight
	}
	view := walkaccess.Of(ctx, run)
	if view < walkaccess.Open || !s.allowlistReachesRow(ctx, run) {
		return connector.ErrRunNotInFlight
	}
	if view == walkaccess.Open {
		if err := s.RecordWalkOpened(ctx, run, "stream"); err != nil {
			return err
		}
	}
	return s.streamRunEvents(ctx, runID, fromSeq, openedRunVisitor(view, visit))
}

// CancelTurn implements connector.Connector — the transport-agnostic core of
// POST /v1/runs/{run_id}/cancel (RFC BH). It stops the current turn of a LIVE
// interactive run and parks it at awaiting_input; it is NOT whole-run cancel.
// Both handleCancelTurn (HTTP) and the gRPC CancelTurn RPC call this, so the
// session-ownership gate + cross-replica owner-routing live in one place.
//
// Two paths (RFC BH P3a):
//   - Live on THIS replica (steer registry hit): the P1 local flow — ownership
//     gate + IsArmed + fire the local token.
//   - Not live here (steer registry miss): gate ownership via the SHARED store
//     (a cross-tenant / unknown run folds into the opaque ErrRunNotInFlight) and
//     route to the owning replica by runs.replica_id via the registry's cluster
//     fallback. Single-process (no coordinator) folds back to ErrRunNotInFlight,
//     byte-identical to P1's steer-miss.
func (s *Server) CancelTurn(ctx context.Context, runID, reason string) (bool, bool, error) {
	// A cancel always works; the reason somebody typed with it is content. It
	// is dropped for a no-trace run (it would be relayed to the run's replica
	// and recorded) and for a caller whose token makes its own words no-trace
	// — first, before anything below is handed it.
	if reason != "" && (principalIsNoTrace(ctx) || s.runIsNoTrace(ctx, runID)) {
		reason = ""
	}
	// A team walk has no turns to stop — it is a container for the runs it
	// spawns — so cancelling it ends it: stopped, not parked.
	if stopped, isWalk, err := s.cancelTeamWalk(ctx, runID, reason); isWalk {
		return stopped, false, err
	}
	if s.turnCancelReg == nil || s.steerReg == nil {
		return false, false, connector.ErrTurnCancelUnavailable
	}
	reason = strings.TrimSpace(reason)
	if err := s.startingRunErr(ctx, runID); err != nil {
		return false, false, err
	}
	// Local fast path: the run is live on THIS replica. Gate ownership as
	// SteerRun does, then fire the local armed token.
	if entry, ok := s.steerReg.Get(runID); ok {
		if !s.liveRunOwnershipOK(ctx, entry) {
			return false, false, connector.ErrRunNotInFlight
		}
		// Only an armed run (interactive + in-flight) is turn-cancellable.
		if !s.turnCancelReg.IsArmed(runID) {
			// Distinguish a non-interactive run for a clearer error (best-effort;
			// the caller already passed the ownership gate above).
			if s.store != nil {
				if run, err := s.tenantStore(ctx).GetRun(ctx, runID); err == nil && !run.Interactive {
					return false, false, connector.ErrTurnNotInteractive
				}
			}
			return false, false, connector.ErrTurnNotMidTurn
		}
		if !s.stopParksRun(runID) {
			return false, false, connector.ErrTurnNotInteractive
		}
		// Fire the local armed token. A false return means the token vanished
		// between IsArmed and here (turn just ended / a concurrent cancel won).
		if !s.turnCancelReg.CancelLocal(runID, reason) {
			return false, false, connector.ErrTurnNotMidTurn
		}
		return true, true, nil
	}

	// Cross-replica fallback: the run is not live here. Gate ownership via the
	// shared store (a cross-tenant / unknown run folds into the opaque
	// ErrRunNotInFlight), then route the cancel to the run's owning replica.
	if s.store == nil {
		return false, false, connector.ErrRunNotInFlight
	}
	// The tenant fold alone would let a member stop another user's
	// turn on another replica; the local path confines it via liveRunOwnershipOK.
	run, err := s.tenantStore(ctx).GetRun(ctx, runID)
	if err != nil || !runOwnershipOK(ctx, run) || !s.allowlistReachesRun(ctx, runID) {
		return false, false, connector.ErrRunNotInFlight
	}
	if queuedForSteer(run) {
		return false, false, connector.ErrRunQueued // no turn anywhere to route to
	}
	// A walk live on another replica: asked here, before the cancel is routed
	// to its owner, which stops it without asking (stopLocalWalk).
	if err := s.authorizeWalkCancel(ctx, run.AgentID); err != nil {
		return false, false, err
	}
	if !turnMayBeStopped(run) {
		return false, false, connector.ErrTurnNotInteractive
	}
	fired, err := s.turnCancelReg.Cancel(ctx, runID, reason)
	if err != nil {
		return false, false, err
	}
	if !fired {
		// A run no live loop holds anywhere (its replica is gone, or it was
		// left by a crash) has no turn to stop and nobody to end it: its row
		// is finished as cancelled.
		if s.finishUnheldRun(ctx, run, reason) {
			return true, false, nil
		}
		// Not armed on any reachable replica (parked / just ended), or
		// single-process with no coordinator wired. "No in-flight turn."
		return false, false, connector.ErrRunNotInFlight
	}
	// A team walk its owner stopped has ended, as one stopped here does: it has
	// no turn to park.
	return true, !strings.HasPrefix(run.AgentID, teamWalkAgentPrefix), nil
}

// ResolveInterrupt implements connector.Connector — the transport-agnostic core
// of POST /v1/runs/{run_id}/interrupts/{interrupt_id}/resolve (RFC BH). It
// resolves a pending interruption as an answer (disposition "" / "answer") or a
// decline (disposition "declined": carries no answer, skips option validation,
// writes the terminal "declined" status). Both handleResolveInterrupt (HTTP) and
// the gRPC ResolveInterrupt RPC call this, so the tenant-ownership gate + the
// validation + persist + wake + system-publish live in one place.
//
// `resolvedBy` is resolved at the caller's auth boundary (HTTP cookie→webui else
// api; gRPC api) — never wire-trusted. Returns the terminal status. Errors are
// wrapped via connector.WithMessage so each transport classifies on the sentinel
// while surfacing the verbatim (byte-identical, for HTTP) message.
//
// Distinct from InterruptionResolve (the MCP-facing method), which keeps its own
// shipped wording + "mcp" attribution default and lacks the decline disposition.
func (s *Server) ResolveInterrupt(ctx context.Context, runID, interruptID, kind, answer, resolvedBy, disposition string, act connector.InterruptAction) (string, error) {
	if s.store == nil {
		return "", connector.WithMessage(connector.ErrInterruptStoreUnavailable, "interrupts require persistence (Store not configured)")
	}
	// An answer is stored beside the question it answers. A caller whose
	// token makes its words no-trace cannot leave one.
	typed := act != connector.InterruptAction{}
	if (answer != "" || typed) && principalIsNoTrace(ctx) {
		return "", errNoTracePrincipalWrite
	}
	if kind == "" {
		kind = store.InterruptKindQuestion
	}
	if kind != store.InterruptKindQuestion {
		return "", connector.WithMessage(connector.ErrInterruptUnsupportedKind,
			fmt.Sprintf("unsupported kind %q (v0.8.16 supports: question)", kind))
	}
	if resolvedBy == "" {
		// Defensive floor — HTTP/gRPC resolve this at their auth boundary and
		// pass a non-empty value; keep the ledger attributed if one slips through.
		resolvedBy = store.InterruptResolvedByAPI
	}

	// Disposition gate (RFC BH P2). Only "" / "answer" / "declined" are valid.
	switch disposition {
	case "", dispositionAnswer, dispositionDeclined:
		// ok
	default:
		return "", connector.WithMessage(connector.ErrInterruptUnsupportedDisposition,
			fmt.Sprintf("unsupported disposition %q (valid: answer, declined)", disposition))
	}
	declined := disposition == dispositionDeclined
	if declined && (answer != "" || typed) {
		return "", connector.WithMessage(connector.ErrInterruptDeclineWithAnswer,
			"declined disposition must not carry an answer")
	}

	// Validate the stored row's ownership + options + expiry.
	row, err := s.store.InterruptGet(ctx, interruptID)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return "", connector.WithMessage(connector.ErrInterruptNotFound, "interrupt not found")
	}
	if err != nil {
		return "", err
	}
	if row.RunID != runID {
		// The URL/path run_id must match the stored row's run_id — blocks
		// retargeting a resolve at another run's interrupt WITHIN a tenant.
		return "", connector.WithMessage(connector.ErrInterruptNotFound, "interrupt does not belong to that run")
	}
	// Ownership gate (RFC L/N): the run this interrupt belongs to must be the
	// caller's to answer — in its tenant (else a resolve steers ANOTHER tenant's
	// paused run), and for a member one of its own. A run it may not
	// answer is the same opaque not-found as one that does not exist.
	if owns, err := s.callerOwnsRun(ctx, row.RunID); err != nil {
		return "", err
	} else if !owns {
		return "", connector.WithMessage(connector.ErrInterruptNotFound, "interrupt not found")
	}
	if row.Status != store.InterruptStatusPending {
		if row.Status == store.InterruptStatusTimedOut && !row.ExpiresAt.IsZero() && row.ExpiresAt.Before(time.Now()) {
			return "", connector.WithMessage(connector.ErrInterruptExpired, "interrupt expired")
		}
		return "", connector.WithMessage(connector.ErrInterruptAlreadyTerminal,
			fmt.Sprintf("interrupt already %s", row.Status))
	}
	if !row.ExpiresAt.IsZero() && row.ExpiresAt.Before(time.Now()) {
		return "", connector.WithMessage(connector.ErrInterruptExpired, "interrupt expired")
	}

	// A decline (RFC BH P2) carries no answer, so it SKIPS option-list validation
	// entirely. The answer path is unchanged.
	if !declined {
		if answer, err = connector.AnswerForInterrupt(row, answer, act); err != nil {
			return "", err
		}
		if err := connector.CheckInterruptAnswer(row, answer); err != nil {
			return "", err
		}
	}

	// Persist the terminal state. A decline uses InterruptFinish (the answer-less
	// terminal writer) → status=declined; an answer uses InterruptResolve →
	// status=resolved. Both reject an already-terminal row with
	// ErrInterruptAlreadyTerminal.
	finalStatus := store.InterruptStatusResolved
	var persistErr error
	if declined {
		finalStatus = store.InterruptStatusDeclined
		persistErr = s.store.InterruptFinish(ctx, interruptID, store.InterruptStatusDeclined, resolvedBy)
	} else {
		persistErr = s.store.InterruptResolve(ctx, interruptID, answer, resolvedBy, nil)
	}
	if persistErr != nil {
		if errors.Is(persistErr, store.ErrInterruptAlreadyTerminal) {
			return "", connector.WithMessage(connector.ErrInterruptAlreadyTerminal,
				"interrupt already resolved, timed out, or cancelled")
		}
		return "", persistErr
	}

	// Wake the blocked tool (best-effort — no waiter is a no-op).
	if s.interruptionBus != nil {
		s.interruptionBus.Notify(channels.PersonAnswerKeyPrefix + interruptID)
	}

	// Publish the external _system/interrupts/resolved signal so non-run Channel
	// subscribers see the terminal state. Best-effort.
	if s.systemPublisher != nil && row.UserID != "" {
		payload, _ := json.Marshal(map[string]any{
			"interrupt_id": interruptID,
			"run_id":       runID,
			"kind":         row.Kind,
			"status":       finalStatus,
			"answer":       answer,
			"resolved_by":  resolvedBy,
		})
		_, _ = s.systemPublisher.PublishNow(
			ctx,
			"_system/interrupts/resolved",
			tenantFromCtx(ctx), // RFC N: authoritative principal/run tenant
			store.MemoryScopeUser, row.UserID,
			payload, channels.SystemPublisherUserID, 0, 0,
		)
	}

	return finalStatus, nil
}

// RetuneRun is the canonical retune — see connector.Connector.
//
// The conversion to the HTTP wire shape is deliberate rather than incidental:
// runOverridesWire is what retuneRun merges, validates and stores, so routing
// every transport through it means a gRPC retune and an HTTP one cannot diverge
// about what an override means or which are permitted.
func (s *Server) RetuneRun(ctx context.Context, runID string, ov connector.RunOverrides) error {
	if ov.IsZero() {
		return fmt.Errorf("retune: at least one override is required")
	}
	run, err := s.runForSteer(ctx, runID)
	if err != nil {
		// Unknown and cross-tenant collapse to the same answer on purpose.
		return err
	}
	wire := runOverridesWire{
		Model: ov.Model, Provider: ov.Provider, Tier: ov.Tier, Effort: ov.Effort,
		MaxTokens: ov.MaxTokens, MaxIterations: ov.MaxIterations,
		UnboundedIterations: ov.UnboundedIterations, MaxConcurrentChildren: ov.MaxConcurrentChildren,
		RetryAttempts: ov.RetryAttempts, MemoryInjectMaxTokens: ov.MemoryInjectMaxTokens,
		MemoryIndexMaxBytes: ov.MemoryIndexMaxBytes, InjectToolGuide: ov.InjectToolGuide,
		Interactive: ov.Interactive, Interruption: ov.Interruption, Review: ov.Review,
		ToolChoice: ov.ToolChoice, OutputFormat: ov.OutputFormat,
		Routing: ov.Routing, WakeOnChildEnd: ov.WakeOnChildEnd, InteractiveTTLSeconds: ov.InteractiveTTLSeconds,
	}
	_, err = s.retuneRun(ctx, run, &wire)
	return err
}
