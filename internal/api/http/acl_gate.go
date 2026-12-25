package http

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC EY P2 — the HTTP transport's access-control gate. It runs AFTER the
// scope gate in authMiddleware and asks the engine the route's type-level
// question (authz.HTTPSurface); the run intakes then ask the instance
// question for the agent (admitPrincipalAgent). What the answer means is the
// rollout mode's call (authz.Evaluate): compat honours an explicit deny on
// top of the scope answer, shadow logs a divergence, enforce decides.

// SetACLResolver wires the RFC EY resolver. Nil leaves every gate on the
// scope answer alone (the pre-EY behaviour).
func (s *Server) SetACLResolver(r *aclres.Resolver) {
	s.aclResolver = r
	if r != nil {
		// The config-declared lists, groups and bindings (RFC EY §9), read
		// from the live config on every compile so a reload is honoured.
		r.SetStatic(func() *authz.Static {
			if c := s.cfg(); c != nil {
				return c.ResolvedACL
			}
			return nil
		})
		// And the tenants' acl_modes, so a set records its tenant's mode
		// for an unstamped evaluation's floor (authz.ModeOf, review B-5).
		r.SetTenantModes(func() map[string]authz.Mode {
			if c := s.cfg(); c != nil {
				return c.ResolvedACLModes
			}
			return nil
		})
	}
}

// ACLResolver returns the wired resolver (nil when none).
func (s *Server) ACLResolver() *aclres.Resolver { return s.aclResolver }

// aclMode is the rollout mode: the resolver's, or compat when none is wired.
func (s *Server) aclMode() authz.Mode {
	if s.aclResolver == nil {
		return authz.ModeCompat
	}
	return s.aclResolver.Mode()
}

// ACLModeFor is tenant's rollout mode (RFC EZ P5): its acl_modes entry from
// the live config when stricter than the deployment's, else the deployment's.
// Every place that stamps a mode on a ctx asks it with the tenant the work
// runs for: the principal's on a request, the origin record's on a resumed,
// queued or trigger-started run.
func (s *Server) ACLModeFor(tenant string) authz.Mode {
	var modes map[string]authz.Mode
	if c := s.cfg(); c != nil {
		modes = c.ResolvedACLModes
	}
	return authz.TenantMode(s.aclMode(), modes, tenant)
}

// enrichPrincipal fills the principal's groups and compiled set. A store
// fault is counted (loomcycle_acl_resolution_failures_total), logged and
// audited (acl_resolution_failed) — in compat it drops every stored deny for
// the request, which an operator must be able to see (RFC FY Part E). Enforce
// then refuses at the gate (Effective nil, authz.Evaluate) and shadow decides
// on the scope answer. Compat keeps the class baseline, which needs no store
// read, so its explicit denies (the isolated user's tenant-wide data) still
// hold; its allows widen nothing in compat.
func (s *Server) enrichPrincipal(ctx context.Context, p auth.Principal) auth.Principal {
	if s.aclResolver == nil {
		return p
	}
	out, err := s.aclResolver.Resolve(ctx, p)
	if err == nil {
		return out
	}
	mode := s.ACLModeFor(p.TenantID)
	// Recorded, so a check that grants from the caller's own rules refuses
	// rather than taking the class baseline in their place.
	p.ACLFault = true
	s.aclResolutionFailures.Add(1)
	slog.Error("authz: resolving the set failed", "tenant", p.TenantID, "subject", p.Subject, "mode", mode, "err", err)
	if s.tokenAudit != nil {
		ev := audit.Event{Action: "acl_resolution_failed", ActorTenant: p.TenantID, ActorSubject: p.Subject,
			ActorTokenSuffix: p.TokenSuffix, AclOutcome: string(mode)}
		if aerr := s.tokenAudit.Record(ev); aerr != nil {
			slog.Error("authz: audit write failed", "err", aerr)
		}
	}
	if mode == authz.ModeCompat {
		if eff, berr := s.aclResolver.StaticBaseline(p); berr == nil {
			p.Effective = eff
		} else {
			slog.Error("authz: compiling the class baseline failed", "tenant", p.TenantID, "subject", p.Subject, "err", berr)
		}
	}
	return p
}

// aclGateHTTP asks the route's type-level question. It returns false after
// writing the refusal, else the ctx the handler runs under, which records
// the question it answered (withRouteGate) so an operation behind the route
// that holds the same question itself does not ask it twice.
// legacyAllowed is always true here: the scope gate already admitted the
// request.
func (s *Server) aclGateHTTP(w http.ResponseWriter, r *http.Request, p auth.Principal) (context.Context, bool) {
	ctx := r.Context()
	rt := requestRoute(r)
	surface, governed := rt.Question(r.Method, r.URL.Path)
	if !governed {
		return ctx, true
	}
	if ownIdentityRequest(p, r) {
		// RFC FA D14: a user's own sign-in identities are its own to read and
		// change, as its password is; the handlers admit that self path only
		// for the caller's own subject and, for a link or an unlink, only
		// from its own Web UI session after a recent sign-in. Anyone else's
		// identities go through the route's question like the user plane.
		return ctx, true
	}
	res := authz.EvaluateSurface(ctx, p.Effective, surface, true)
	if reply := s.gateReply(ctx, p, surface, res); reply != nil {
		if reply.status == http.StatusForbidden && rt.DeniesAsNotFound() {
			// Recorded as acl_denied all the same; only the caller is told
			// what a missing resource would tell it.
			writeJSONError(w, http.StatusNotFound, "not_found", opaqueNotFoundText)
			return ctx, false
		}
		writeACLReply(w, *reply)
		return ctx, false
	}
	return withRouteGate(ctx, surface), true
}

// opaqueNotFoundText is the not-found of a route that DeniesAsNotFound: its
// gate's deny and its handler's every miss answer it alike. The gRPC gate of
// a twin RPC answers the same text (authz.OpaqueNotFoundText).
const opaqueNotFoundText = authz.OpaqueNotFoundText

// applyGate turns a gate result into a response. It is shared by the route
// gate and the instance checks that can write their own refusal.
func (s *Server) applyGate(ctx context.Context, w http.ResponseWriter, p auth.Principal, surface authz.Surface, res authz.GateResult) bool {
	if r := s.gateReply(ctx, p, surface, res); r != nil {
		writeACLReply(w, *r)
		return false
	}
	return true
}

// gateReply is applyGate's decision as a reply, for a caller that answers
// on a transport other than HTTP: the refusal (after recording it), or nil
// when the request may proceed (a shadow divergence is recorded and let
// through).
func (s *Server) gateReply(ctx context.Context, p auth.Principal, surface authz.Surface, res authz.GateResult) *aclReply {
	switch {
	case res.Unavailable:
		s.recordACLEvent(ctx, p, "acl_unavailable", surface, res.Decision)
		r := aclFail(http.StatusServiceUnavailable, "acl_unavailable", "access control could not be evaluated; retry")
		return &r
	case res.Diverged:
		s.recordACLEvent(ctx, p, "acl_shadow_diverged", surface, res.Decision)
		return nil
	case !res.Allowed:
		s.recordACLEvent(ctx, p, "acl_denied", surface, res.Decision)
		r := aclReply{http.StatusForbidden, aclDeniedBody(surface, res.Decision)}
		return &r
	}
	return nil
}

// aclDeniedReply is the refusal body: the action, the resource and the rules
// that decided. The reasons are the caller's own decision, so they are shown.
type aclDeniedReply struct {
	Code     string         `json:"code"`
	Error    string         `json:"error"`
	Action   string         `json:"action"`
	Resource string         `json:"resource"`
	Reasons  []authz.Reason `json:"reasons,omitempty"`
}

func aclDeniedBody(surface authz.Surface, d authz.Decision) aclDeniedReply {
	return aclDeniedReply{"acl_denied", aclDeniedText(surface, d), surface.Action, surface.Type + ":" + surface.Name, d.Reasons}
}

// writeACLDenied writes the refusal.
func writeACLDenied(w http.ResponseWriter, surface authz.Surface, d authz.Decision) {
	writeJSONErrorBody(w, http.StatusForbidden, aclDeniedBody(surface, d))
}

func aclDeniedText(surface authz.Surface, d authz.Decision) string {
	if d.Outcome == authz.Denied && len(d.Reasons) > 0 {
		return fmt.Sprintf("%s %s:%s is denied by %s rule %d", surface.Action, surface.Type, surface.Name, d.Reasons[0].ACL, d.Reasons[0].RuleIndex)
	}
	return fmt.Sprintf("no rule allows %s %s:%s", surface.Action, surface.Type, surface.Name)
}

// errACLDenied is the instance-check form, carried through the run intakes
// like runner.ErrAgentNotAllowed and written by writeAgentNotAllowed's
// sibling below.
type errACLDenied struct {
	surface  authz.Surface
	decision authz.Decision
	// unavailable: the rules could not be read (enforce mode with no set),
	// not a deny. The intakes treat both alike; a transport mapping a shared
	// operation's refusal tells them apart (ACLRefusal).
	unavailable bool
}

func (e *errACLDenied) Error() string {
	if e.unavailable {
		return "acl_unavailable: access control could not be evaluated; retry"
	}
	return "acl_denied: " + aclDeniedText(e.surface, e.decision)
}

// ACLRefusal reports whether the refusal is an unreadable rule set rather than
// a deny. The gRPC handlers of the shared operations that ask a question
// themselves (retention, erasure) read it through an interface, so a refusal
// maps to PermissionDenied or Unavailable as the gRPC gate's does.
func (e *errACLDenied) ACLRefusal() (unavailable bool) { return e.unavailable }

// Is lets the existing intake error paths that test for ErrAgentNotAllowed
// treat an ACL refusal of a run the same way (a 403 with its own code).
func (e *errACLDenied) Is(target error) bool { return target == runner.ErrAgentNotAllowed }

// aclAdmitAgent is the instance question at a run intake: may the principal
// run this agent. Called from admitPrincipalAgent, which every row-creating
// intake calls, so the census test covers it.
func (s *Server) aclAdmitAgent(ctx context.Context, p auth.Principal, ok bool, agent string) error {
	if !ok {
		return nil // no principal: open mode or a trigger firing under a definition
	}
	// The question is about the run this intake starts: an `agent` condition
	// reads its agent, whichever intake asks (RunOnce stamps the rest).
	if f, _ := authz.RunFactsFrom(ctx); f.Agent != agent {
		f.Agent = agent
		ctx = authz.WithRunFacts(ctx, f)
	}
	return s.aclAdmit(ctx, p, authz.Surface{Action: "run", Type: "agent", Name: agent})
}

// aclAdmit asks surface of p's set, audits a refusal or a shadow divergence,
// and returns the refusal (an *errACLDenied) or nil.
func (s *Server) aclAdmit(ctx context.Context, p auth.Principal, surface authz.Surface) error {
	res := authz.EvaluateSurface(ctx, p.Effective, surface, true)
	switch {
	case res.Unavailable:
		s.recordACLEvent(ctx, p, "acl_unavailable", surface, res.Decision)
		return &errACLDenied{surface: surface, decision: res.Decision, unavailable: true}
	case res.Diverged:
		s.recordACLEvent(ctx, p, "acl_shadow_diverged", surface, res.Decision)
	case !res.Allowed:
		s.recordACLEvent(ctx, p, "acl_denied", surface, res.Decision)
		return &errACLDenied{surface: surface, decision: res.Decision}
	}
	return nil
}

// recordACLEvent writes a refusal or a shadow divergence to the audit sink
// (best-effort) and the log. Names and ids only, never a bearer.
func (s *Server) recordACLEvent(ctx context.Context, p auth.Principal, action string, surface authz.Surface, d authz.Decision) {
	s.recordACLEventIn(ctx, p, action, surface, d, "")
}

// recordACLEventIn is recordACLEvent for a question found in run runID; ""
// records exactly what recordACLEvent does.
func (s *Server) recordACLEventIn(ctx context.Context, p auth.Principal, action string, surface authz.Surface, d authz.Decision, runID string) {
	reasons := make([]string, 0, len(d.Reasons))
	for _, r := range d.Reasons {
		reasons = append(reasons, fmt.Sprintf("%s#%d:%s", r.ACL, r.RuleIndex, r.Effect))
	}
	attrs := []any{"tenant", p.TenantID, "subject", p.Subject, "action", surface.Action,
		"resource", surface.Type + ":" + surface.Name, "outcome", d.Outcome.String(), "rules", reasons, "transport", authz.TransportFrom(ctx)}
	if runID != "" {
		attrs = append(attrs, "run_id", runID)
	}
	// A workspace program's call (RFC IO) is judged as its run's, so the
	// ACL transport stays the run's; the record says it was the program's.
	var transport string
	if _, ok := tools.AppCallOf(ctx); ok {
		transport = "app"
		attrs = append(attrs, "app", true)
	}
	slog.Warn("authz: "+action, attrs...)
	if s.tokenAudit == nil {
		return
	}
	ev := audit.Event{
		Action: action, ActorTenant: p.TenantID, ActorSubject: p.Subject, ActorTokenSuffix: p.TokenSuffix,
		TargetName: surface.Type + ":" + surface.Name, AclAction: surface.Action, AclOutcome: d.Outcome.String(), AclRules: reasons,
		AclRunID: runID, Transport: transport,
	}
	if err := s.tokenAudit.Record(ev); err != nil {
		slog.Error("authz: audit write failed", "err", err)
	}
}

// recordToolACLEvent is the audit sink of a question a tool asked
// (tools.WithACLRecorder): the principal on ctx, named by the set the
// question was judged by when the ctx is a run's, as aclAdmitSpawn does.
func (s *Server) recordToolACLEvent(ctx context.Context, event string, surface authz.Surface, d authz.Decision) {
	p, _ := auth.PrincipalFromContext(ctx)
	if eff := tools.PolicyOf(ctx).ACL; tools.RunID(ctx) != "" && eff != nil {
		p.TenantID, p.Subject = eff.Subject.TenantID, eff.Subject.ID
	}
	s.recordACLEvent(ctx, p, event, surface, d)
}

// principalACL is the compiled set of the principal on ctx, or nil.
func principalACL(ctx context.Context) *authz.Effective {
	p, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return nil
	}
	return p.Effective
}

// recordedCaller is the caller of a run that outlived its request — a queued
// run started after a restart — whose set was compiled again from the run's
// record (recordedCallerACL). It stands in for the principal's set only: no
// principal is put on ctx, so nothing else the run does reads scopes it
// never had.
type recordedCaller struct {
	origin aclOriginRecord
	eff    *authz.Effective
}

type ctxKeyRecordedCaller struct{}

func withRecordedCaller(ctx context.Context, o aclOriginRecord, eff *authz.Effective) context.Context {
	return context.WithValue(ctx, ctxKeyRecordedCaller{}, recordedCaller{origin: o, eff: eff})
}

func recordedCallerFrom(ctx context.Context) (recordedCaller, bool) {
	rc, ok := ctx.Value(ctxKeyRecordedCaller{}).(recordedCaller)
	return rc, ok && rc.eff != nil
}

// runCallerACL is the set a run starting on ctx is narrowed by: its
// principal's, or with no principal the recorded caller's; nil when neither.
func runCallerACL(ctx context.Context) *authz.Effective {
	if eff := principalACL(ctx); eff != nil {
		return eff
	}
	if _, ok := auth.PrincipalFromContext(ctx); ok {
		return nil
	}
	if rc, ok := recordedCallerFrom(ctx); ok {
		return rc.eff
	}
	return nil
}

// triggerOwnerCtx is ctx for a run a trigger fires (RFC EZ §1.5): with owner
// set and no caller on ctx, the owner's CURRENT set compiled and carried as a
// recorded caller — so RunOnce narrows the run by it (runCallerACL), records
// it on the run for a resume (acl_origin), and asks `run agent:<agent>` for
// the owner (admitPrincipalAgent), exactly as for a queued run restarted
// after a restart. The transport is the trigger's own, stamped on ctx by the
// surface that fired it.
//
// No owner (a yaml trigger, a definition written with no set in force), or a
// principal or recorded caller already on ctx: ctx as it is. No resolver
// wired: ctx as it is too — access control is not configured, so a live
// request carries no set either (enrichPrincipal); every boot wires one. A set
// that cannot be compiled refuses the run with ErrACLUnavailable — logged and
// audited by recordedCallerACL — never runs it without the set.
//
// acting is the user the trigger's run acts as (actingUser), nil for every
// other run: its set binds beside the owner's (triggerOrigin).
func (s *Server) triggerOwnerCtx(ctx context.Context, owner, acting *authz.SubjectRef, agent string) (context.Context, error) {
	if (owner == nil && acting == nil) || s.aclResolver == nil {
		return ctx, nil
	}
	if _, ok := auth.PrincipalFromContext(ctx); ok {
		return ctx, nil
	}
	if _, ok := recordedCallerFrom(ctx); ok {
		return ctx, nil
	}
	o := triggerOrigin(ctx, owner, acting)
	ctx, eff, err := s.recordedCallerACL(ctx, &o, agent)
	if err != nil {
		return ctx, fmt.Errorf("%w: the access-control rules of the owner of the trigger that fired %q, or of the user it acts as (tenant %q, subject %q) could not be read (%v); the run is refused rather than run without them",
			runner.ErrACLUnavailable, agent, o.TenantID, o.Subject, err)
	}
	return withRecordedCaller(ctx, o, eff), nil
}

// triggerWalkOwnerCtx is triggerOwnerCtx for a team walk a trigger starts
// (RFC EZ §1.5): the owner's CURRENT set compiled, `run team:<team>` asked
// for it, and the set put on ctx's run policy — the carrier a walk's members
// inherit it through (prepareSubRunValues reads the parent policy's ACL),
// exactly as the members of a walk an agent starts inherit that run's. So
// each member is narrowed by the owner's set, asked `spawn agent:` for it,
// and records it for a resume. A trigger's start has no principal on ctx
// (runner.TeamWalkStarter); the transport is the trigger's own. A team
// subscription's walk is bound the same way by its promoter
// (subscriptionOwnerCtx).
//
// No owner, or no resolver wired: ctx as it is, as triggerOwnerCtx. A set
// that cannot be compiled refuses the start with ErrACLUnavailable; a deny,
// with an *errACLDenied (which Is ErrAgentNotAllowed). Both are audited.
func (s *Server) triggerWalkOwnerCtx(ctx context.Context, owner, acting *authz.SubjectRef, team string) (context.Context, error) {
	if (owner == nil && acting == nil) || s.aclResolver == nil {
		return ctx, nil
	}
	surface := authz.Surface{Action: "run", Type: "team", Name: team}
	o := triggerOrigin(ctx, owner, acting)
	ctx, eff, err := s.recordedCallerACLFor(ctx, &o, surface)
	if err != nil {
		return ctx, fmt.Errorf("%w: the access-control rules of the owner of the trigger that started team %q, or of the user it acts as (tenant %q, subject %q) could not be read (%v); the walk is refused rather than run without them",
			runner.ErrACLUnavailable, team, o.TenantID, o.Subject, err)
	}
	p := o.principal()
	p.Effective = eff
	if err := s.aclAdmit(ctx, p, surface); err != nil {
		return ctx, err
	}
	return tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.ACL = eff }), nil
}

// triggerOrigin records whose rules bind a run a trigger fires: the owner's,
// or, when the run acts as a user, that user's held to the owner's — so acting
// as a user never widens what the owner could start, and a definition the run
// writes is bound as one its user wrote.
func triggerOrigin(ctx context.Context, owner, acting *authz.SubjectRef) aclOriginRecord {
	who, held := owner, []authz.SubjectRef(nil)
	if acting != nil {
		who = acting
		if owner != nil && *owner != *acting {
			held = []authz.SubjectRef{*owner}
		}
	}
	return aclOriginRecord{TenantID: who.TenantID, Subject: who.Subject, TokenDefID: who.TokenDefID, Class: who.Class,
		Transport: authz.TransportFrom(ctx), SourceIP: sourceIPString(ctx), HeldTo: held}
}

// resolveHeld compiles subject's CURRENT set, held to that of each of heldTo.
func (s *Server) resolveHeld(ctx context.Context, subject authz.Subject, heldTo []authz.SubjectRef) (*authz.Effective, error) {
	eff, err := s.aclResolver.ResolveSubject(ctx, subject)
	if err != nil {
		return nil, err
	}
	for _, h := range heldTo {
		ceiling, err := s.aclResolver.ResolveSubject(ctx, h.AsSubject())
		if err != nil {
			return nil, err
		}
		eff = eff.Within(ceiling)
	}
	return eff, nil
}

// strictestACLMode is the rollout mode of a run of tenant that heldTo's rules
// bind too: the strictest of their tenants' modes.
func (s *Server) strictestACLMode(tenant string, heldTo []authz.SubjectRef) authz.Mode {
	mode := s.ACLModeFor(tenant)
	for _, h := range heldTo {
		if m := s.ACLModeFor(h.TenantID); m.Strictness() > mode.Strictness() {
			mode = m
		}
	}
	return mode
}

// actingUser reads the user a trigger's run acts as (runner.RunInput.
// ActsAsUser): its reference, compiled as the user its row makes it, and
// whether it is isolated. The receiver asked before it started the run; this
// is the read the run is bound by. A user who is not active refuses the run
// with ErrAgentNotAllowed; one who cannot be read, with ErrACLUnavailable.
func (s *Server) actingUser(ctx context.Context, tenant, subject string) (*authz.SubjectRef, bool, error) {
	if s.store == nil || subject == "" {
		return nil, false, fmt.Errorf("%w: the trigger acts as its user, and names none this server can look up", runner.ErrAgentNotAllowed)
	}
	u, err := s.store.UserGet(ctx, tenant, subject)
	if err != nil && !isNotFound(err) {
		return nil, false, fmt.Errorf("%w: the user the trigger acts as could not be read (%v)", runner.ErrACLUnavailable, err)
	}
	if err != nil || u.Status != "active" {
		return nil, false, fmt.Errorf("%w: the user the trigger acts as is not an active user of the tenant", runner.ErrAgentNotAllowed)
	}
	return aclres.RefOf(aclres.RowPrincipal(tenant, subject, u.AccessMode)), u.AccessMode == "isolated", nil
}

// auditActsAsUser records that a trigger started runID as its user.
func (s *Server) auditActsAsUser(by *runner.ActsAsUser, owner *authz.SubjectRef, tenant, subject, runID string) {
	slog.Info("run: a trigger started a run as its user", "trigger", by.Trigger, "def_id", by.DefID, "tenant", tenant, "subject", subject, "run_id", runID)
	if s.tokenAudit == nil {
		return
	}
	ev := audit.Event{Action: "trigger_acts_as_user", TargetName: by.Trigger, TargetDefID: by.DefID,
		TargetTenant: tenant, TargetSubject: subject, AclRunID: runID}
	if owner != nil {
		ev.ActorTenant, ev.ActorSubject = owner.TenantID, owner.Subject
	}
	if err := s.tokenAudit.Record(ev); err != nil {
		slog.Error("authz: audit write failed", "err", err)
	}
}

// aclAdmitSpawn is the `spawn agent:<name>` question a parent asks before it
// starts a child, against the ORIGINATING principal's set the parent policy
// carries. No set (open mode, a trigger's run): nothing to ask.
func (s *Server) aclAdmitSpawn(ctx context.Context, eff *authz.Effective, child string) error {
	surface := authz.Surface{Action: "spawn", Type: "agent", Name: child}
	res := authz.EvaluateSurface(ctx, eff, surface, true)
	// Shadow mode lets the spawn through; one enforce would refuse is
	// recorded against the parent's run, as the run-start narrowing is.
	if authz.ModeFrom(ctx) == authz.ModeShadow && res.Evaluated && !authz.Resolve(authz.ModeEnforce, res.Decision, true) {
		s.recordRunShadowDivergence(ctx, tools.RunID(ctx), eff, surface, res.Decision)
	}
	if res.Unavailable || !res.Allowed {
		p, _ := auth.PrincipalFromContext(ctx)
		if eff != nil {
			p.TenantID, p.Subject = eff.Subject.TenantID, eff.Subject.ID
		}
		s.recordACLEvent(ctx, p, "acl_denied", surface, res.Decision)
		return &errACLDenied{surface: surface, decision: res.Decision}
	}
	return nil
}

// aclAdmitUse asks `use <typ>:<name>` (a model or a tier) of eff, the set a
// run's resolution is judged by, as aclAdmitSpawn asks a spawn: a refusal is
// audited and returned as an *errACLDenied; no set refuses nothing outside
// enforce mode.
func (s *Server) aclAdmitUse(ctx context.Context, eff *authz.Effective, typ, name string) error {
	if name == "" {
		return nil
	}
	surface := authz.Surface{Action: "use", Type: typ, Name: name}
	res := authz.EvaluateSurface(ctx, eff, surface, true)
	if authz.ModeFrom(ctx) == authz.ModeShadow && res.Evaluated && !authz.Resolve(authz.ModeEnforce, res.Decision, true) {
		s.recordRunShadowDivergence(ctx, tools.RunID(ctx), eff, surface, res.Decision)
	}
	if res.Unavailable || !res.Allowed {
		p, _ := auth.PrincipalFromContext(ctx)
		if eff != nil {
			p.TenantID, p.Subject = eff.Subject.TenantID, eff.Subject.ID
		}
		s.recordACLEvent(ctx, p, "acl_denied", surface, res.Decision)
		return &errACLDenied{surface: surface, decision: res.Decision}
	}
	return nil
}

// ModelUseGate is the check a model call outside the resolver makes of the
// model it is about to call (decision.Service.SetModelGate): `use
// model:<model>` of the caller's set, nil when there is no caller to ask for
// (RFC FY Part E).
func (s *Server) ModelUseGate(ctx context.Context, model string) error {
	return s.askPinnedModelUse(ctx, model)
}

// recordShadowNarrowing records, in shadow mode, what enforce would take
// from run runID's policy p at its start (tools.ShadowACLNarrowing) — one
// acl_shadow_diverged entry each, the run keeping all of it. It returns ctx
// with the run tree's record of what was already recorded, which the run's
// children inherit (shadowRecorded); compat, enforce and a run with no set
// get ctx back as it is.
func (s *Server) recordShadowNarrowing(ctx context.Context, runID string, p tools.RunPolicy) context.Context {
	if p.ACL == nil || authz.ModeOf(ctx, p.ACL) != authz.ModeShadow {
		return ctx
	}
	ctx = withShadowRecorded(ctx)
	for _, d := range tools.ShadowACLNarrowing(ctx, p) {
		s.recordRunShadowDivergence(ctx, runID, p.ACL, d.Surface, d.Decision)
	}
	return ctx
}

// recordRunShadowDivergence records one divergence found in run runID,
// judged by eff, unless the run's tree already recorded the same question of
// the same set. The entry names eff's subject; the token suffix is the
// principal's on ctx only when that principal IS the subject.
func (s *Server) recordRunShadowDivergence(ctx context.Context, runID string, eff *authz.Effective, surface authz.Surface, d authz.Decision) {
	if eff == nil || !shadowFirstRecord(ctx, eff, surface) {
		return
	}
	p := auth.Principal{TenantID: eff.Subject.TenantID, Subject: eff.Subject.ID}
	if cp, ok := auth.PrincipalFromContext(ctx); ok && cp.TenantID == p.TenantID && cp.Subject == p.Subject {
		p.TokenSuffix = cp.TokenSuffix
	}
	s.recordACLEventIn(ctx, p, "acl_shadow_diverged", surface, d, runID)
}

// shadowRecorded is what a run tree has recorded as in-run shadow
// divergences. A sub-agent is narrowed by its parent's set, the same
// pointer (RunPolicy.Inherit), so a question its parent's start already
// recorded — the same tool, volume or keyspace in both definitions, the same
// child spawned twice — is recorded once per tree, under the run that met
// it first. Keyed by the set as well, so a run in the tree bound by another
// caller's set records its own. A resumed run starts a new record: it is
// narrowed again by its caller's rules as they stand then.
type shadowRecorded struct {
	mu   sync.Mutex
	seen map[shadowRecordKey]struct{}
}

type shadowRecordKey struct {
	eff    *authz.Effective
	action string
	typ    string
	name   string
}

type ctxKeyShadowRecorded struct{}

func withShadowRecorded(ctx context.Context) context.Context {
	if _, ok := ctx.Value(ctxKeyShadowRecorded{}).(*shadowRecorded); ok {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyShadowRecorded{}, &shadowRecorded{seen: map[shadowRecordKey]struct{}{}})
}

// shadowFirstRecord reports whether surface, judged by eff, is new to the
// tree on ctx, marking it recorded. No record on ctx: always new.
func shadowFirstRecord(ctx context.Context, eff *authz.Effective, surface authz.Surface) bool {
	r, ok := ctx.Value(ctxKeyShadowRecorded{}).(*shadowRecorded)
	if !ok {
		return true
	}
	k := shadowRecordKey{eff: eff, action: surface.Action, typ: surface.Type, name: surface.Name}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.seen[k]; dup {
		return false
	}
	r.seen[k] = struct{}{}
	return true
}

// emitACLRemovedTools reports, once at run start, each tool the definition
// granted and the caller's ACL removed — the RFC DE inert-grant event with
// the gate named `acl`, so "the agent didn't use Bash" reads as "the caller
// may not".
func emitACLRemovedTools(removed []string, emit func(providers.Event)) {
	for _, name := range removed {
		msg := fmt.Sprintf("tool %s is granted by the agent definition but the caller's access-control rules do not allow invoking it; it is withheld from this run", name)
		emit(providers.Event{
			Type:            providers.EventCapabilityInert,
			Text:            msg,
			CapabilityInert: &providers.CapabilityInertInfo{Tool: name, Gate: "acl", Message: msg},
		})
	}
}

// stampWalkStarterACL is ctx for a team walk about to open its run, with the
// starter's set on its run policy — the carrier its members inherit it
// through (prepareSubRunValues reads the parent policy's ACL), so each is
// narrowed by it and asked `spawn agent:` for it (RFC EZ §1.5). The starter
// is the caller on ctx (runCallerACL): a principal on the HTTP, gRPC or MCP
// plane, or a recorded caller.
//
// A set already on the policy is kept: an enclosing run's (a walk an agent
// starts is bound by that run's originating caller) or a trigger owner's or
// a subscription promoter's (triggerWalkOwnerCtx). Inside a run with no set,
// nothing is stamped either: the run's caller had none, and a principal on
// its ctx is not the run's authority. No set to stamp (open mode, a
// subscription with no recorded promoter): ctx as it is.
func stampWalkStarterACL(ctx context.Context) context.Context {
	if tools.PolicyOf(ctx).ACL != nil || tools.RunID(ctx) != "" {
		return ctx
	}
	eff := runCallerACL(ctx)
	if eff == nil {
		return ctx
	}
	return tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) { p.ACL = eff })
}
