package http

// The phases of a run start after admission: from the toolset to the launch
// of the loop. RunOnce (server.go) calls them in order; runAdmission and the
// earlier phases are in run_admission.go.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

// narrowTools builds the run's toolset: the agent's tools, the caller's
// narrowing, the Recall grant, the caller's ACL removing what it may not
// invoke, and the caller's host list (narrowing the operator's, never
// widening it).
func (a *runAdmission) narrowTools() {
	s := a.s
	s.runPhase("tools")
	// ---- Tool filtering + host narrowing ----
	// RFC N FIX 2-mcp: advertise MCP tools at the run's authoritative
	// tenant (effectiveTenantID), not the ctx tenant — WithRunIdentity
	// isn't stamped yet, so for non-HTTP-principal spawn surfaces the ctx
	// tenant is "" and the run would not see its OWN dynamic MCP tools.
	//
	// The run's own credentials go to the run-start MCP discovery: the run is
	// not stamped yet, and a server that authenticates tools/list with
	// ${run.credentials.<name>} would otherwise refuse the handshake and leave
	// the run with none of its tools (a sub-agent, discovering on its parent's
	// stamped ctx, never had this gap).
	discoverCtx := tools.WithMCPDiscoveryCredentials(a.ctx, a.in.UserBearer, a.in.UserCredentials)
	// RFC EY §3.7: the caller's ACL removes what it may not invoke, from
	// the schema the model sees and not only on call (owner decision D6).
	a.callerACL = runCallerACL(a.ctx)
	// RFC CT: context.recall auto-grants the Recall tool so enabling recall works
	// without also listing Recall in tools:.
	a.allowedTools, a.aclRemovedTools, a.mcpFailed = s.runToolset(a.ctx, discoverCtx, a.effectiveTenantID, a.agentDef, a.in.Tools,
		config.MergeContext(a.agentDef.Context, a.in.Context), a.callerACL, func(in []tools.Tool) []tools.Tool {
			if a.in.AllowedHosts == nil && !s.cfg().Env.HTTPCallerAuthoritative {
				return in
			}
			var caller []string
			if a.in.AllowedHosts != nil {
				caller = *a.in.AllowedHosts
			}
			// A locked caller's list only narrows, in every mode.
			narrowOnly := a.in.AllowedHosts != nil && callerHostsNarrowOnly(a.ctx, a.agentDef)
			a.hostPolicy = tools.HostPolicyValue{
				AllowedHosts:    caller,
				HasList:         a.in.AllowedHosts != nil,
				WebSearchFilter: a.in.WebSearchFilter,
				NarrowOnly:      narrowOnly,
			}
			return builtin.NarrowHosts(in, caller, a.in.WebSearchFilter, s.cfg().Env.HTTPCallerAuthoritative && !narrowOnly)
		})
	a.dispatcher = s.newDispatcher(a.allowedTools, a.agentDef.ToolModes)
}

// runToolset builds a run's toolset in the one order a fresh run and a
// resumed one share: the agent's tools narrowed by the caller's tools list,
// the Recall grant, the caller's ACL removing what it may not invoke, then
// narrowHosts — the caller's host list narrowing, never widening, the
// operator's. discoverCtx is the MCP discovery's (a fresh run's carries its
// credentials); the ACL is asked on ctx. It returns the tools, those the ACL
// removed, and the MCP servers whose tools could not be listed.
func (s *Server) runToolset(ctx, discoverCtx context.Context, tenantID string, def config.AgentDef, callerTools []string,
	recallCtx *config.Context, acl *authz.Effective, narrowHosts func([]tools.Tool) []tools.Tool) ([]tools.Tool, []string, []tools.MCPDiscoveryFailure) {
	s.runPhase("tools.filter")
	candidates, mcpFailed := s.candidateTools(discoverCtx, tenantID, def.Tools)
	allowed := filterTools(candidates, def.Tools, callerTools)
	s.runPhase("tools.recall")
	allowed = s.grantRecallTool(allowed, recallCtx)
	s.runPhase("tools.acl")
	allowed, removed := tools.NarrowToolsByACL(ctx, acl, allowed)
	s.runPhase("tools.hosts")
	return narrowHosts(allowed), removed, mcpFailed
}

// emitRunStartWarnings says once, at a run's start, what the run holds and
// cannot use: a tool its definition grants inertly, a tool the caller's ACL
// withheld, the tools of an MCP server that could not be listed, an
// interruption setting on an agent without the tool.
func emitRunStartWarnings(def config.AgentDef, aclRemoved []string, mcpFailed []tools.MCPDiscoveryFailure, allowed []tools.Tool, interruption *config.AgentInterruptionACL, emit func(providers.Event)) {
	emitInertCapabilityWarnings(def, emit)
	emitACLRemovedTools(aclRemoved, emit)
	emitMCPDiscoveryFailures(mcpFailed, emit)
	emitInertInterruption(holdsInterruptionTool(allowed), interruption, emit)
}

// emitMCPDiscoveryFailures reports, once at run start, each MCP server the
// agent names whose tools could not be listed, so the run holds none of them
// (RFC IJ). The model is not told: its prompt is unchanged.
func emitMCPDiscoveryFailures(failed []tools.MCPDiscoveryFailure, emit func(providers.Event)) {
	for _, f := range failed {
		emit(providers.Event{
			Type:            providers.EventCapabilityInert,
			Text:            f.Message,
			CapabilityInert: &providers.CapabilityInertInfo{Tool: f.Tool, Gate: "mcp_discovery", Message: f.Message},
		})
	}
}

// buildPrompt resolves the system prompt (skill bodies, memory injection)
// from the toolset narrowTools left, and prepends it to the segments.
func (a *runAdmission) buildPrompt() {
	s := a.s
	s.runPhase("prompt")
	// ---- Segments: prepend agent's system prompt ----
	a.segments = a.in.Segments
	// v0.8.22: rebuild SystemPrompt from per-run SkillDef bodies
	// when any of the agent's skills has a DB-active row. No-op
	// fast path when none do.
	// RFC N: resolve skills at the run's authoritative tenant
	// (effectiveTenantID), NOT tenantFromCtx(ctx) — WithRunIdentity isn't
	// stamped until below, so for non-HTTP-principal spawn surfaces the
	// ctx tenant is wrong here. Mirrors the lookupAgent fix above.
	a.agentDef, a.promptProv = s.resolveSkillBodiesForRun(a.ctx, a.effectiveTenantID, a.agentDef)
	// RFC BL P1: expand {{memory:...}} + core memory blocks into the system
	// prompt and resolve the effective core-block set (for the Memory tool's
	// write enforcement + inherit_core_blocks sub-agents). ctx has no parent
	// policy here (top-level run) → no inheritance.
	a.agentDef, a.coreBlocks = s.applyMemoryInjection(a.ctx, a.agentDef, memInject{
		Tenant: a.effectiveTenantID, UserID: a.effectiveUserID, AgentName: a.effectiveAgentName,
		InitialInput: firstUserText(a.in.Segments), Tools: a.allowedTools,
		ACL: a.callerACL, ACLRemovedTools: a.aclRemovedTools,
	})
	if a.agentDef.SystemPrompt != "" {
		a.segments = append([]loop.PromptSegment{{
			Role: "system",
			Content: []loop.PromptContentBlock{{
				Type: "trusted-text", Text: a.agentDef.SystemPrompt, Cacheable: true,
			}},
		}}, a.segments...)
	}
	a.preloadHistory()
}

// preloadHistory adds the user's recent chats with this agent to the first run
// of a NEW session of an agent with history_preload (RFC HE F3). It goes into
// what the model receives, not into the persisted user input: like the run
// metadata it is the runtime's framing of the turn, and History and later
// recaps must not read another chat's text back as this one's.
func (a *runAdmission) preloadHistory() {
	hp := historyPreloadFor(a.agentDef, a.in, a.isContinuation, a.effectiveUserID)
	if hp == nil {
		return
	}
	seg, ok := a.s.recentHistorySegment(a.ctx, *hp, a.effectiveTenantID, a.effectiveUserID,
		a.effectiveAgentName, a.ownSessionID(), time.Now())
	if !ok {
		return
	}
	a.segments = withPreloadSegment(a.segments, seg)
}

// ownSessionID is the new run's session when it already exists before its run
// row starts: one that queued for its slot, or one restarted from the queue.
// A started draft's session holds a configured run, which ListSessions leaves
// out by itself. "" when the session is created only by createRows.
func (a *runAdmission) ownSessionID() string {
	if a.queued != nil {
		return a.queued.sessionID
	}
	if a.restarting && a.s.store != nil {
		if r, err := a.s.store.GetRun(a.ctx, a.in.QueuedRunID); err == nil {
			return r.SessionID
		}
	}
	return ""
}

// mergeRunConfig merges the run's configuration once, for the loop and the
// durable run record alike.
func (a *runAdmission) mergeRunConfig() {
	s := a.s
	s.runPhase("run_config")
	// The run's own resolved configuration, merged ONCE here — after agentDef
	// has taken its final form — and used both by the loop below and by the
	// durable run_config record, so the two cannot drift. A resumed run comes
	// back on these values rather than on whatever the definition resolves to
	// by then.
	a.runCfg = runConfigRecord{
		Sampling:          config.MergeSampling(a.agentDef.Sampling, a.in.Sampling), // per-run wins per field
		EphemeralReadOnly: a.agentDef.EphemeralVolumes == config.EphemeralVolumesReadOnly,
		ToolChoice:        config.MergeToolChoice(a.agentDef.ToolChoice, a.in.ToolChoice), // per-run replaces whole
		OutputFormat:      config.MergeOutputFormat(a.agentDef.OutputFormat, a.in.OutputFormat),
		Compaction:        config.MergeCompaction(a.agentDef.Compaction, a.in.Compaction),    // per-run wins per field
		PromptCache:       config.MergePromptCache(a.agentDef.PromptCache, a.in.PromptCache), // per-run wins per field (RFC IL)
		Suggestions:       config.MergeSuggestions(a.agentDef.Suggestions, a.in.Suggestions), // per-run wins per field (RFC IS)
		Context:           config.MergeContext(a.agentDef.Context, a.in.Context),             // per-run wins per field
		MaxContextTokens:  config.MergeMaxContextTokens(a.agentDef.MaxContextTokens, a.in.MaxContextTokens),
		RunTimeoutSeconds: pickRunTimeout(a.in.RunTimeoutSeconds, a.agentDef.RunTimeoutSeconds),
		MaxWallSeconds:    a.in.MaxWallSeconds,
		Routing:           persistedRouting(a.runRouting),
		QueueRouting:      a.in.Routing.Clone(),
		Resources:         persistedResources(a.runResources),
		Tuning:            persistedTuning(a.runTuning),
		Hosts:             hostRecordOf(a.hostPolicy),
		Tools:             toolsRecordOf(a.in.Tools),       // the caller's tool narrowing, for a resume
		ACLOrigin:         aclOriginOf(a.ctx, a.callerACL), // whose rules a resume narrows it by again
		Review:            reviewRecord(a.in.Review),
		WakeOnChildEnd:    reviewRecord(a.in.WakeOnChildEnd), // the same absent-when-off shape
		ReviewTTLSeconds:  positiveOrZero(a.in.ReviewTTLSeconds),
		Hooks:             additionsRecord(hooks.Additions{Hooks: a.in.Hooks, ToolHooks: a.in.ToolHooks}),
		Interruption:      a.in.Interruption,          // the run's own block, so a resume re-narrows from it
		HistoryPreload:    a.in.HistoryPreload,        // the run's own "off", for the effective-config report
		AgentVersion:      agentVersionOf(a.agentDef), // the version it resumes on
		TeamScope:         teamScopeRecordOf(a.ctx),   // a continued team session's; nil for a fresh run
		IterationLimit:    s.startIterationLimit(a.agentDef, a.provider, a.in.Interactive),
	}
	a.runCfg.Metadata, a.runCfg.MetadataOmitted = runMetadataRecord(s.redactor, a.in.Metadata)
}

// resolveVolumes reads the run's filesystem-volume bindings (RFC AH) while a
// refusal still costs nothing: an unbound agent gets an inactive policy (every
// file tool refuses), and a volume that cannot be read refuses the run.
//
// A run a restart is queuing again stays queued on a volume that cannot be read
// now, as one whose caller's rules cannot be read does (startQueuedAgain).
func (a *runAdmission) resolveVolumes() error {
	a.s.runPhase("volumes")
	ctx := tools.WithRunIdentity(a.runCtx, tools.RunIdentityValue{TenantID: a.effectiveTenantID})
	pol, err := a.s.volumePolicyForAgent(ctx, a.agentDef)
	if err != nil {
		if a.queued != nil && !(a.restarting && errors.Is(err, store.ErrVolumeUnavailable)) {
			a.s.endQueuedRun(a.queued.runID, err)
		}
		if errors.Is(err, context.Canceled) {
			// As a run cancelled while it waited for its slot (admissionError).
			return fmt.Errorf("%w: %w", runner.ErrInternal, err)
		}
		return err
	}
	a.volumes = pol
	return nil
}

// createRows writes the run's row (and session): a queued or restarted run's
// row moves to running, a draft starts, otherwise a new run is created.
func (a *runAdmission) createRows() error {
	s := a.s
	s.runPhase("rows")
	// ---- Session+run creation ----
	identity := store.RunIdentity{AgentID: a.agentID, UserID: a.effectiveUserID, TenantID: a.effectiveTenantID, UserTier: a.in.UserTier, Model: a.model, ReplicaID: s.replicaID, ParentContext: a.in.ParentContext, IdempotencyKey: a.in.IdempotencyKey, DeliveryAltKey: a.in.DeliveryAltKey, Interactive: a.in.Interactive, OperatorKeyRestricted: a.operatorKeyRestricted, Isolated: a.isolated, CredentialsNoUserScope: a.in.CredentialsNoUserScope, LendEligible: a.in.LendEligible && a.in.CredentialsNoUserScope, Retention: a.retention, RunConfig: a.runCfg.marshal(),
		// What the admission counted, for the resume of a run whose replica
		// stops (RFC ES C4). Known only now: a queued row is written before it.
		UserSlot: a.runSlot.SharedUserCount()}
	switch {
	case a.queued != nil || a.restarting:
		// It waited, or was waiting when loomcycle restarted: its row exists,
		// queued, and only moves to running now. A cancel that ended it
		// meanwhile wins.
		qRunID := a.in.QueuedRunID
		if a.queued != nil {
			qRunID = a.queued.runID
		} else if r, err := s.store.GetRun(a.ctx, qRunID); err == nil {
			// Restarted into a free slot: its transcript says queued, so it
			// says admitted too, counting the wait from when it first queued.
			s.emitAdmissionEvent(a.ctx, qRunID, a.cb.OnEvent, providers.Event{
				Type:      providers.EventAdmitted,
				Admission: &providers.AdmissionInfo{WaitMs: time.Since(r.StartedAt).Milliseconds()},
			})
		}
		started, err := s.store.StartQueuedRun(a.ctx, qRunID, identity)
		if err != nil {
			if errors.Is(err, store.ErrRunNotQueued) {
				return fmt.Errorf("%w: run %s was cancelled while it was queued", runner.ErrInternal, qRunID)
			}
			s.endQueuedRun(qRunID, err)
			return fmt.Errorf("%w: %v", runner.ErrInternal, err)
		}
		a.sessionID, a.runID = started.SessionID, started.ID
		// As for a draft below: the row the start left decides, never wider.
		a.in.CredentialsNoUserScope = a.in.CredentialsNoUserScope || started.CredentialsNoUserScope
	case a.startingDraft:
		// RFC DI D5: after admission, so a refusal above leaves the draft as it
		// was; before registration, so every failure path below finds a
		// running row that FinishRun can end.
		started, err := s.store.StartConfiguredRun(a.ctx, a.in.ConfiguredRunID, identity, a.in.ConfiguredDraft)
		if err != nil {
			return draftStartErr(err, a.in.ConfiguredRunID)
		}
		a.sessionID, a.runID = started.SessionID, started.ID
		// The row as the start left it decides, not the read the input was
		// built from: an edit by another user that landed in between marked the
		// row before writing the draft this start just matched. The bit only
		// ever narrows, so a later read can be no wider than the start.
		a.in.CredentialsNoUserScope = a.in.CredentialsNoUserScope || started.CredentialsNoUserScope
	default:
		var sessErr error
		a.sessionID, a.runID, sessErr = s.openOrCreateSessionAndRun(a.ctx, a.in.SessionID, a.effectiveAgentName, a.effectiveTenantID, a.effectiveUserID, identity)
		if sessErr != nil {
			return a.runRowErr(sessErr)
		}
	}
	if a.in.ActsAsUser != nil {
		s.auditActsAsUser(a.in.ActsAsUser, a.in.ACLOwner, a.effectiveTenantID, a.effectiveUserID, a.runID)
	}
	return nil
}

// wireRun opens the run span, registers the run for cancel and for steering,
// and only then publishes it as running; it persists the run's input and system
// prompt, hands the caller the run's ids, and asks the caller's Admit.
func (a *runAdmission) wireRun() error {
	s := a.s
	s.runPhase("wiring")
	// v0.10.0 OTEL: top-level loomcycle.run span covers the entire
	// run. Loop iterations + provider calls + tool dispatch nest
	// under it via context propagation. Span name + attribute set
	// stable across the run-creation sites (RunOnce, runSubAgent).
	a.runCtx, a.runSpan = s.startRunSpan(a.runCtx, a.agentDef, lcotel.RunStartAttrs{
		RunID:     a.runID,
		AgentID:   a.agentID,
		AgentName: a.effectiveAgentName,
		UserID:    a.effectiveUserID,
		Tenant:    a.effectiveTenantID,
		SessionID: a.sessionID,
		NoTrace:   a.retention == retentionmode.None,
	})
	s.recordRunTraceID(a.runCtx, a.runID)
	a.deferToEnd(func() {
		if !a.handOff {
			a.runSpan.End()
		}
	})
	// v0.10.1: surface the semaphore queue wait on the run span. 0
	// means immediate acquire; a sustained non-zero distribution per
	// user_id is the operator's signal that fairness is engaging.
	lcotel.RecordQueueWait(a.runSpan, a.queueWait)
	// A run that queued was registered before it waited (admitRun's announce).
	var regErr error
	if !a.registered {
		a.releaseCancel, regErr = s.cancelReg.Register(cancel.Entry{
			AgentID:   a.agentID,
			RunID:     a.runID,
			SessionID: a.sessionID,
			UserID:    a.effectiveUserID,
			StartedAt: time.Now(),
		}, a.cancelFn)
	}
	// v0.9.x n8n RFC Phase 0: identity bundle for runstate.Bus
	// publishes. Constructed once; passed to every finishRun* below
	// AND used right now for the "running" transition.
	a.meta = runStateMeta{
		RunID:         a.runID,
		AgentID:       a.agentID,
		Agent:         a.effectiveAgentName,
		UserID:        a.effectiveUserID,
		TenantID:      a.effectiveTenantID,
		ParentContext: a.in.ParentContext,
		// RFC AH Phase 2b: this is a TOP-LEVEL run — it owns the ephemeral
		// volume tree purge at completion. RootRunID is its own id.
		IsTopLevel: true,
		RootRunID:  a.runID,
		// RFC HE F3: the chat is recapped when this run ends, so the next new
		// chat has a summary to list. A run that switched its own preload off
		// is still recapped: the switch is about what THIS chat starts with.
		SessionID:         a.sessionID,
		RecapSessionOnEnd: a.agentDef.HistoryPreload != nil,
	}
	// Stash the run span on the meta so finishRun* can close it with
	// final attrs (usage totals + stop_reason + error status).
	a.meta.otelSpan = a.runSpan
	if errors.Is(regErr, cancel.ErrInUse) {
		s.finishRunFailedReason(a.runID, "agent_id collision; run never started", a.meta)
		return fmt.Errorf("%w: agent_id %q is already mapped to an active run", runner.ErrAgentIDInUse, a.agentID)
	}
	if regErr != nil {
		s.finishRunFailedReason(a.runID, "registry register failed: "+regErr.Error(), a.meta)
		return fmt.Errorf("%w: %v", runner.ErrInternal, regErr)
	}
	if !a.registered {
		a.deferToEnd(func() {
			if !a.handOff {
				a.releaseCancel()
			}
		})
	}
	// The owner is checked now it is registered: a removal of the user that
	// commits after this read lists the run and cancels it, and one before
	// is seen here, so the run ends at once, cancelled owner removed.
	s.cancelIfOwnerRemoved(context.WithoutCancel(a.ctx), a.effectiveTenantID, a.effectiveUserID, a.agentID, a.runID, time.Now())
	// Known to this replica as one of its session's runs until it has ended
	// and let the session go: a continuation that finds the session busy
	// waits out its end only while it is being cancelled or finishing with
	// its input closed (takeSession).
	a.untrackRun = s.sessionRuns.track(a.sessionID, a.agentID, a.runID)
	if a.sessHold != nil {
		a.sessHold.onRelease = a.untrackRun // after the session is let go
		s.fenceRun(a.runID, a.sessHold)
	} else {
		a.deferToEnd(func() {
			if !a.handOff {
				a.untrackRun()
			}
		})
	}
	// Before the run is announced, on the run-state stream here and to its
	// caller below: a client may act on a run id the moment it has one.
	a.openSteering()
	s.publishRunState(a.meta, "running", "", "")

	// ---- Persist input segments ----
	s.persistUserInput(a.runParent, a.runID, a.sessionID, a.effectiveTenantID, a.effectiveUserID, a.in.Segments)
	// v0.9.x: persist the resolved system prompt + provenance so the
	// transcript carries WHAT the agent received, not just WHAT the
	// model emitted. The companion Web UI rendering surfaces this as
	// the first card on /ui run views. agent_def_id is empty here —
	// RunInput doesn't pin a def, so the field stays unset (operators
	// inspecting can look up the run row's AgentDefID column directly).
	s.emitSystemPromptEvent(a.runParent, a.runID, a.agentDef.SystemPrompt, "", a.promptProv)

	// ---- Caller registration callback ----
	// A run that queued told its caller before it waited, and so did a
	// restarted run that had to be ready to wait out a pause (admitRun
	// announced both).
	if a.cb.OnRegistered != nil && !a.registered {
		a.cb.OnRegistered(a.agentID, a.runID, a.sessionID, "")
	}
	// The caller's last word before the loop — a run that queued is asked
	// now that it leaves the queue. A refusal fails the run before its first
	// model call.
	if a.cb.Admit != nil {
		if aerr := a.cb.Admit(a.runID); aerr != nil {
			s.finishRunFailedReason(a.runID, "not admitted by its caller: "+aerr.Error(), a.meta)
			return fmt.Errorf("run not admitted by its caller: %w", aerr)
		}
	}
	return nil
}

// openSteering builds the run's recording emit and registers the run for
// steering: from here a message, a retune, a compaction, a verdict or a turn
// cancel sent by run id finds it. wireRun calls it before anything names the
// run to a client. It emits nothing: an event must not reach the caller ahead
// of the run's own ids (OnRegistered).
func (a *runAdmission) openSteering() {
	s := a.s
	// ---- Build emit chain (record + forward to caller) ----
	// Hoisted so the recording emit attributes usage under the run's true
	// identity (makeRecordingEmit is built before WithRunIdentity below) and
	// both consumers stamp the SAME value.
	a.rid = tools.RunIdentityValue{
		UserID:                a.effectiveUserID,
		TenantID:              a.effectiveTenantID, // RFC L: authoritative tenant (memory tenancy key)
		AgentID:               a.agentID,
		RootRunID:             a.runID,     // RFC AH Phase 2b: top-level run roots its own spawn tree
		SessionID:             a.sessionID, // the chat a run-time write records itself against
		UserTier:              a.in.UserTier,
		ModelTier:             usageModelTier(a.agentDef),
		InternalAgent:         a.agentDef.Internal,
		UserBearer:            a.in.UserBearer,      // v0.8.x: per-run MCP bearer
		UserCredentials:       a.in.UserCredentials, // v1.x RFC F: per-tool named credentials
		ParentContext:         a.in.ParentContext,   // v0.12.x: opaque tracking lineage, inherited by sub-agents
		OperatorKeyRestricted: a.operatorKeyRestricted,
		Isolated:              a.isolated, // RFC BX P2b: confine data tools to own scope
		Retention:             a.retention,
		// A trigger's: $cred: resolves without the user's own scope.
		CredentialsNoUserScope: a.in.CredentialsNoUserScope,
		UserScopeWithheld:      s.userScopeLatch(a.runID), // set if another user sends it a turn
		// RFC IK: a trigger's run with no person behind it.
		LendEligible: a.in.LendEligible && a.in.CredentialsNoUserScope,
	}
	fwd := func(ev providers.Event) {
		if a.cb.OnEvent != nil {
			a.cb.OnEvent(ev)
		}
	}
	// Forwarding to the caller stops once it has gone (callerGone), and
	// recording goes on: a detached run's later reader re-attaches from the
	// store. Every run's caller goes when RunOnce returns, and a background
	// child winding down after its parent's end still emits through this emit
	// — into a transport whose handler may have returned.
	fwd, a.callerGone = forwardWhileAttached(fwd)
	a.deferToEnd(a.callerGone)
	a.emit = s.makeRecordingEmit(a.runParent, a.runID, a.rid, a.sessionID, a.meta, fwd)
	// PR 2: operator steering queue for this run (in-flight input injection).
	a.steerQ, a.onSteer, a.closeSteer, a.deregSteer = s.makeSteer(a.runParent, a.runID, a.agentID, a.sessionID, a.effectiveUserID, a.emit)
	s.clearStarting(a.runID) // after the run is registered: startingRunErr
	a.closeSteer = s.sessionRuns.finishingWhenClosed(a.sessionID, a.runID, a.closeSteer)
	a.deferToEnd(func() {
		if !a.handOff {
			a.deregSteer()
		}
	})
}

// buildEmit emits the run's start-time warnings.
func (a *runAdmission) buildEmit() {
	s := a.s
	s.runPhase("emit")
	// RFC AW: emit any soft budget crossings the admission check found, so the
	// warning lands at run start in the transcript/stream (dedup'd once-per-run
	// by makeRecordingEmit's seenLimit set).
	for _, info := range a.limitDec.Soft {
		a.emit(providers.Event{Type: providers.EventLimit, Limit: &info})
	}

	// A tool the agent holds and cannot use, said once here rather than
	// discovered by the model being refused mid-task.
	emitRunStartWarnings(a.agentDef, a.aclRemovedTools, a.mcpFailed, a.allowedTools, a.in.Interruption, a.emit)
}

// buildLoopCtx stamps the run's identity, policy and per-run services on the
// loop context, and makes the cooperative pause gate.
func (a *runAdmission) buildLoopCtx() {
	s := a.s
	s.runPhase("loop_ctx")
	// The run's own turn calls lend its global slot while they wait for a
	// provider lane (concurrency.RunSlot).
	a.loopCtx = concurrency.WithRunSlot(a.runCtx, a.runSlot)
	// RFC AR: honor a tenant/user provider-key override (ANTHROPIC_API_KEY,
	// BRAVE_API_KEY, …) for this run. Sub-agents inherit it via subRunCtx←ctx.
	a.loopCtx = s.withRunCredentials(a.loopCtx)
	// RFC AX: mirror the negative permission bit onto ctx for the stage-2
	// driver backstop (drivers import providers, not auth/tools).
	a.loopCtx = providers.WithOperatorKeyAllowed(a.loopCtx, !a.operatorKeyRestricted)
	a.loopCtx = tools.WithRunIdentity(a.loopCtx, a.rid)
	// The Memory tool resolves `agent` scope to this name.
	a.loopCtx = tools.WithAgentName(a.loopCtx, a.effectiveAgentName)
	// The run's whole policy, after its identity: its memory, SQL and history
	// defaults resolve from the user, tenant and isolation on ctx.
	a.mergedContext = a.runCfg.Context // per-run > per-agent (RFC CR); resolved once, above
	var runPolicy tools.RunPolicy
	runPolicy, a.liveInterruption = s.agentRunPolicy(a.loopCtx, a.agentDef, a.effectiveAgentName, runPolicySource{
		Tools:           a.allowedTools,
		Hosts:           a.hostPolicy,
		ACL:             a.callerACL,
		ACLRemovedTools: a.aclRemovedTools,
		// RFC AH: the run's filesystem-volume bindings (resolveVolumes);
		// sub-agents inherit and narrow this.
		Volumes:    a.volumes,
		CoreBlocks: a.coreBlocks,
		Crypto:     cryptoPolicyForAgent(a.agentDef),
		Restore:    restorePolicyForAgent(a.agentDef),
		Release:    releasePolicyForAgent(a.agentDef),
		// The Document sync grant (RFC IC): a top-level run holds what its
		// definition lists.
		DocumentSync: documentSyncPolicyForAgent(a.agentDef),
		// Resolved compaction and layered-context settings flow down the spawn
		// tree: a sub-agent inherits the parent's effective policy (its def
		// fills any gaps the parent left unset), compaction overridable
		// per-spawn by the Agent tool.
		Compaction:  a.runCfg.Compaction,
		PromptCache: a.runCfg.PromptCache, // RFC IL: flows down like compaction
		Context:     a.mergedContext,
		// RFC DC P2: the run's own fan-out width. It is otherwise resolved from
		// the calling agent's NAME at spawn time, which a per-run value cannot
		// reach.
		FanoutCap: a.agentDef.MaxConcurrentChildren,
		// RFC DC P5: offer this run's overrides to its children. Only a child of
		// the SAME definition will take them (RunOverridesValue.SameDefinitionAs).
		// A top-level run pins no def_id (RunInput does not carry one), so
		// identity here is the agent NAME.
		Overrides:    tools.RunOverridesValue{Record: a.runCfg.marshal(), AgentName: a.effectiveAgentName, RunID: a.runID},
		Interruption: a.in.Interruption,
	})
	a.loopCtx = tools.WithRunPolicy(a.loopCtx, runPolicy)
	// Shadow mode narrowed nothing above; record what enforce would have.
	a.loopCtx = s.recordShadowNarrowing(a.loopCtx, a.runID, runPolicy)
	// RFC AH Phase 2b: a FRESH run-scoped ephemeral volume set, attached ONCE
	// at this top-level start. Sub-agents inherit this SAME pointer via the
	// ctx chain (runSubAgent must not re-attach it) — never shared across
	// top-level runs (the load-bearing isolation property).
	// Registered under the tree's root, so a run of this tree that resume
	// starts again joins this set and not a copy of it. Dropped with the
	// tree's purge.
	treeSet, _ := s.treeSets.acquire(a.runID)
	a.loopCtx = tools.WithEphemeralVolumes(a.loopCtx, treeSet)
	// RFC FF: the tree's inbox, where files its tools return are kept. An
	// interactive run's is its chat's (RFC HE F2): it outlives the run, and
	// a run continuing the chat attaches what an earlier one kept here.
	inboxSession := ""
	if a.in.Interactive {
		inboxSession = a.sessionID
	}
	a.loopCtx = inbox.With(a.loopCtx, s.inboxService(), s.treeInbox(a.loopCtx, a.runID, inboxSession))
	a.loopCtx = s.withEphemeralRecord(a.loopCtx, a.runID)
	if err := inbox.AttachExisting(a.loopCtx); err != nil {
		// The run goes on: its tools keep files as soon as one is captured,
		// which retries the attach.
		slog.WarnContext(a.loopCtx, "session inbox: could not attach the chat's inbox", "run_id", a.runID, "session_id", a.sessionID, "err", err)
	}
	a.loopCtx = tools.WithEventEmitter(a.loopCtx, a.emit)
	// RFC BB: per-agent web-search fallback list (empty = global search_priority).
	a.loopCtx = tools.WithSearchProviders(a.loopCtx, a.agentDef.SearchProviders)
	a.loopCtx = tools.WithRunID(a.loopCtx, a.runID)
	// RFC HL §1: the run's listener, which the Channel tool's listen reaches.
	// A sub-agent inherits it with the ctx and is refused by run id.
	a.listener = s.newRunListener(a.runCtx, a.runID, a.effectiveTenantID, a.effectiveUserID,
		loop.StatefulMode(a.mergedContext, a.provider.Capabilities().Local, a.in.Interactive), a.emit)
	a.loopCtx = tools.WithChannelListener(a.loopCtx, a.listener)
	a.deferToEnd(func() {
		if !a.handOff {
			a.listener.stop()
		}
	})
	// RFC EZ §1.2: where a definition op this run's tools ask is refused is
	// recorded, as an off-run one is. Sub-agents inherit it with the ctx.
	a.loopCtx = tools.WithACLRecorder(a.loopCtx, s.recordToolACLEvent)
	a.loopCtx = s.withRunHooks(a.loopCtx, a.runID, a.effectiveAgentName, a.agentDef, hooks.Additions{Hooks: a.in.Hooks, ToolHooks: a.in.ToolHooks})
	a.loopCtx = tools.WithDispatcher(a.loopCtx, a.dispatcher)

	a.heartbeat = s.makeHeartbeat(a.runID)

	// Cooperative pause quiesce (RFC X / F41): park at an iteration boundary
	// while paused. Deregistered here, or by the detached goroutine.
	a.gate, a.deregGate = s.newPauseGate(a.runID, a.retention == retentionmode.None)
	a.deferToEnd(func() {
		if !a.handOff {
			a.deregGate()
		}
	})
	// RFC X Phase 3: expose the gate to the Agent tool so a parallel_spawn
	// fan-out parent can park mid-tool-call.
	a.loopCtx = tools.WithPauseGate(a.loopCtx, a.gate)
	// RFC II: Context op=wait ends when input arrives for this run.
	a.loopCtx = tools.WithSteerSignal(a.loopCtx, s.steerReg.Signal(a.runID))
}

// buildOptions builds the loop's options.
func (a *runAdmission) buildOptions() {
	s := a.s
	s.runPhase("options")
	fbPolicy, fbReResolve := s.fallbackForRun(a.loopCtx, a.effectiveTenantID, a.effectiveUserID, a.effectiveAgentName, a.in.UserTier, a.operatorKeyRestricted, a.runRouting)
	seed, seeded := statefulContinuationSeed(a.sessionEvents, a.mergedContext, a.provider.Capabilities().Local, a.in.Interactive, a.segments)
	if seeded {
		a.priorMessages = nil
	}
	// RFC HI D4: a leased page keeps the parked run; RFC HL B16: so does its
	// workspace's running application. The later answer wins.
	idleExtend := laterIdleExtend(s.idleExtendFor(a.runID),
		s.workspaceHoldFor(a.runID, loop.StatefulMode(a.mergedContext, a.provider.Capabilities().Local, a.in.Interactive)))
	keys := &runKeys{ctx: a.loopCtx, tenantID: a.effectiveTenantID, agentName: a.effectiveAgentName, userID: a.effectiveUserID}
	a.runOpts = loop.RunOptions{
		Provider:            a.provider,
		Model:               a.model,
		PriceCall:           s.priceCallFor(a.loopCtx, a.effectiveTenantID),
		Tools:               builtin.ContextToolForRun(a.allowedTools, a.mergedContext),
		Dispatcher:          a.dispatcher,
		Segments:            injectMetadataSegments(a.segments, a.provider.Capabilities().MetadataViaInput, a.in.Metadata, a.in.PayloadMetadata),
		PriorMessages:       a.priorMessages,
		Evictions:           a.evictions,
		InitialState:        seed.Sigma,
		InitialObservation:  seed.Observation,
		PauseGate:           a.gate,
		BudgetGate:          s.budgetGate(a.effectiveTenantID, a.effectiveUserID),
		ChargeEstimate:      s.estimateCharger(a.runParent, a.runID, a.rid),
		OnEvent:             a.emit,
		OnHeartbeat:         a.heartbeat,
		MaxTokens:           a.agentDef.MaxTokens,      // RFC DC: the run's own budget
		MaxContextTokens:    a.runCfg.MaxContextTokens, // RFC CJ; per-run wins, 0 → provider/driver default
		MaxIterations:       a.agentDef.MaxIterations,  // 0 → loop default (16)
		UnboundedIterations: a.agentDef.UnboundedIterations,
		SteerQueue:          a.steerQ,
		OnSteer:             restartMediaOnTurn(a.loopCtx, a.in.Interactive, a.listener.withOwnerTurn(a.onSteer)), // an operator turn lifts the wake ceiling (H-N1)
		CloseSteerIfEmpty:   a.closeSteer,
		OnChannel:           a.listener.onChannel, // RFC HL §1
		ChannelBacklog:      a.listener.backlog,
		WorkspaceNote:       s.workspaceNoteFor(a.runID),        // its workspaces lost or ready again
		IdleTimeout:         s.cfg().Env.InteractiveIdleTimeout, // top-level only: sub-agents start elsewhere, with their own lifecycle
		IdleExtend:          idleExtend,                         // a leased page or a linked application keeps the parked run
		Effort:              a.effort,
		MarkStalled:         s.markStalledFn(keys),
		ObserveCall:         s.callObserver(a.runID),
		MarkRateLimited:     s.markRateLimitedFn(a.in.UserTier, keys),
		ClearStall:          s.clearStallFn(keys),
		AgentName:           a.effectiveAgentName,
		CodeBody:            a.agentDef.Code, // inline code-js body (RFC J); "" → FS fallback
		Metadata:            a.in.Metadata,
		PayloadMetadata:     a.in.PayloadMetadata,
		RunTimeoutSeconds:   a.runCfg.RunTimeoutSeconds,
		MaxWallSeconds:      a.runCfg.MaxWallSeconds,
		OnWallLimit:         s.wallLimitCancel(a.agentID, a.runID),
		Interactive:         a.in.Interactive,
		InteractiveNow:      s.interactiveNowFn(a.runID, a.in.Interactive),
		ArmTurnCancel:       s.armTurnCancelIf(a.in.Interactive, a.runID), // an interactive run's turn can be stopped; it parks
		Review:              a.in.Review,
		ReviewNow:           s.reviewNowFn(a.runID, a.in.Review),
		WakeOnChildEnd:      a.in.WakeOnChildEnd, // RFC IA
		WakeOnChildEndNow:   s.wakeOnChildEndNowFn(a.runID, a.in.WakeOnChildEnd),
		ChildWakeAllowed:    a.listener.childWakeGate(), // the shared wake ceiling, the hard budget, the audit
		ReviewTTL:           a.runCfg.reviewTTL(),
		Sampling:            a.runCfg.Sampling,   // merged once, above
		ToolChoice:          a.runCfg.ToolChoice, // merged once, above
		OutputFormat:        a.runCfg.OutputFormat,
		Compaction:          a.runCfg.Compaction,  // merged once, above
		PromptCache:         a.runCfg.PromptCache, // merged once, above (RFC IL)
		Context:             a.mergedContext,      // merged once, above (RFC CR)
		// RFC IS: top-level runs only. A sub-agent's options are built
		// elsewhere and carry none: it has no operator to suggest to.
		Suggestions:       a.runCfg.Suggestions,
		SuggestionTimeout: time.Duration(s.cfg().Env.SuggestionTimeoutMS) * time.Millisecond,
		SuggestionsHeld:   s.suggestionsHeld(a.effectiveTenantID, a.effectiveUserID),
		// Recall-augmented distillation: nil unless the agent set context.recall AND
		// an embedder is configured, so an unopted run is byte-identical (RFC CT).
		RecallIndex: s.recallIndexForRun(a.mergedContext),
		// RFC BL P3 + RFC CT P2: installed when compaction.memory_flush OR
		// context.harvest_to_memory is set, else nil (unopted path byte-identical).
		BankCompactedSpan:      s.bankCompactedSpanFn(a.agentDef, config.HarvestToMemoryEnabled(a.mergedContext), a.rid.TenantID, a.effectiveUserID, a.effectiveAgentName, a.runID, a.sessionID),
		ContextPlugins:         s.contextPlugins, // RFC Z runtime-wide chain (code-js exempt in the loop)
		UserTier:               a.in.UserTier,
		FallbackPolicy:         fbPolicy,
		ReResolve:              fbReResolve,
		MoveForQueue:           s.queueMoveFn(a.agentDef, a.runCfg.Routing, a.runID, a.effectiveTenantID, a.effectiveUserID, a.effectiveAgentName, a.in.UserTier, a.operatorKeyRestricted),
		Hooks:                  s.hookDispatcher,
		MaxSameProviderRetries: s.retryAttemptsForAgent(a.loopCtx, a.effectiveTenantID, a.agentDef, a.in.UserTier),
		// RFC DC P3: a parked run adopts a retune on its next operator turn.
		ReResolveOnOperatorTurn: s.reResolveOnOperatorTurnFn(a.runID, a.effectiveTenantID, a.effectiveUserID, a.effectiveAgentName, a.in.UserTier, a.operatorKeyRestricted, a.runCfg.Routing, a.liveInterruption),

		// A parked run adopts a retuned tool_choice / output_format at the same
		// boundary; the baseline is what the run starts with.
		ReReadShapeOnOperatorTurn: s.reReadShapeOnOperatorTurnFn(a.runID, a.runCfg.ToolChoice, a.runCfg.OutputFormat),
	}
	// A refusal of the operator's own key: the provider leaves routing if its probe agrees.
	a.runOpts.ReportOperatorKeyRefusal = s.operatorKeyRefusalFn()
	if a.sessHold != nil {
		stateful := loop.StatefulMode(a.mergedContext, a.provider.Capabilities().Local, a.in.Interactive)
		s.releaseSessionWhileParked(&a.runOpts, &parkLock{hold: a.sessHold, sessionID: a.in.SessionID, runID: a.runID, slotPatience: slotRetakePatience}, a.loopCtx, stateful,
			func(reason string) { s.cancelReg.CancelLocalRun(a.agentID, a.runID, reason) })
	}
}

// launch runs the loop: in a goroutine that owns the teardown for a detached
// run, else inline until it ends.
func (a *runAdmission) launch() error {
	s := a.s
	s.runPhase("launch")
	if a.detached {
		a.handOff = true
		done := s.startDetachedLoop(detachedLoop{
			runID: a.runID, meta: a.meta, loopCtx: a.loopCtx, runCtx: a.runCtx, opts: a.runOpts, emit: a.emit,
			teardown: func() {
				defer a.release()
				a.listener.stop()
				a.deregSteer()
				a.deregGate()
				a.releaseCancel()
				a.runSpan.End()
				a.cancelFn(nil)
				// A continuation's session is the run's until it ends: no
				// other turn on it meanwhile, whoever is attached.
				a.sessHold.release()
				if a.sessHold == nil {
					a.untrackRun()
				}
			},
		})
		// Forward to the caller until the run ends or the caller leaves; the
		// run is not stopped by the latter, and keeps all it holds.
		select {
		case <-done:
		case <-a.ctx.Done():
		}
		a.callerGone()
		return nil
	}
	res, runErr := s.runLoop(a.loopCtx, a.runOpts)
	if runErr != nil && a.cb.OnRunError != nil {
		a.cb.OnRunError(runErr)
	}
	s.finishRunWithCancel(a.ctx, a.runCtx, a.runID, res, runErr, a.meta)
	return nil
}
