package authz

import (
	"context"
	"net"
	"slices"
	"time"
)

// The transport gates share one evaluation (Evaluate) and read two
// request-wide facts from ctx: the rollout mode and the transport. Both are
// stamped by the surface that received the request, never by its body.

type ctxKeyMode struct{}
type ctxKeyTransport struct{}
type ctxKeySourceIP struct{}
type ctxKeyRunFacts struct{}

// WithMode stamps the rollout mode a request is evaluated under.
func WithMode(ctx context.Context, m Mode) context.Context {
	return context.WithValue(ctx, ctxKeyMode{}, m)
}

// ModeFrom returns the mode a request is evaluated under when no compiled set
// is at hand: the stamped one, else ModeOf's fallback.
func ModeFrom(ctx context.Context) Mode { return ModeOf(ctx, nil) }

// ModeOf returns the mode a request is evaluated under: the one its surface
// stamped, else the mode the set eff was compiled under (the resolver records
// its tenant's mode, acl_modes included: review B-5), else compat. An unstamped ctx used to read as compat
// even on an enforce deployment, so a path that forgot to stamp dropped
// enforce without a sound (review 2026-11-29, B-5). Every surface stamps
// today; this is the floor for one that does not.
func ModeOf(ctx context.Context, eff *Effective) Mode {
	if m, ok := ctx.Value(ctxKeyMode{}).(Mode); ok && m != "" {
		return m
	}
	noteUnstamped()
	if eff != nil && eff.mode != "" {
		return eff.mode
	}
	return ModeCompat
}

// WithTransport stamps which surface the request arrived on (one of
// Transports).
func WithTransport(ctx context.Context, t string) context.Context {
	return context.WithValue(ctx, ctxKeyTransport{}, t)
}

// TransportFrom returns the stamped transport, or "".
func TransportFrom(ctx context.Context) string {
	t, _ := ctx.Value(ctxKeyTransport{}).(string)
	return t
}

// WithSourceIP stamps the client address a request came from: the HTTP peer,
// or the client a trusted proxy names for it (auth.trusted_proxies), or the
// gRPC peer. Never the request's own word about itself.
func WithSourceIP(ctx context.Context, ip net.IP) context.Context {
	if ip == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKeySourceIP{}, ip)
}

type ctxKeyNoClient struct{}

// WithNoClient marks ctx as a request with no client by nature — a
// schedule's fire, a resumed run — so a source_cidr condition holds for
// neither effect rather than failing a deny closed. Sub-runs inherit it.
func WithNoClient(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxKeyNoClient{}, true)
}

func noClient(ctx context.Context) bool {
	v, _ := ctx.Value(ctxKeyNoClient{}).(bool)
	return v
}

// SourceIPFrom returns the stamped client address, or nil.
func SourceIPFrom(ctx context.Context) net.IP {
	ip, _ := ctx.Value(ctxKeySourceIP{}).(net.IP)
	return ip
}

// RunFacts is what a condition may ask about the run a question is asked in
// (or, at a run intake, the run about to start): its agent, its spawn depth
// (0 for a top-level run) and whether it is interactive. Each describes what
// the run IS — the agent it runs, how many spawns deep it sits, whether an
// operator is attached — so a caller that chose them chose the run they
// describe, and a rule on them holds for that run. The run entry points
// stamp them; a request outside any run carries none, and reads as a
// top-level, non-interactive caller with no agent.
//
// The model and user tiers are deliberately absent: a run request names
// both (`tier`, `user_tier`), and no principal, token or user row binds a
// tier the caller cannot choose, so a rule on them would be the caller's own
// say. They stay unknown, which holds a deny and never an allow.
type RunFacts struct {
	Agent       string
	Depth       int
	Interactive bool
}

// WithRunFacts stamps the run facts, replacing any a parent run stamped.
func WithRunFacts(ctx context.Context, f RunFacts) context.Context {
	return context.WithValue(ctx, ctxKeyRunFacts{}, f)
}

// RunFactsFrom returns the stamped run facts.
func RunFactsFrom(ctx context.Context) (RunFacts, bool) {
	f, ok := ctx.Value(ctxKeyRunFacts{}).(RunFacts)
	return f, ok
}

// ContextFrom is the condition context of a question asked under ctx: the
// transport, the client address and the run facts the surfaces stamped, and
// the clock now. Every gate decides with it, so a condition reads the same
// facts wherever it is asked.
func ContextFrom(ctx context.Context) Context {
	f, _ := RunFactsFrom(ctx)
	return Context{
		Transport:   TransportFrom(ctx),
		Now:         time.Now(),
		SourceIP:    SourceIPFrom(ctx),
		NoClient:    noClient(ctx),
		Agent:       f.Agent,
		Depth:       f.Depth,
		Interactive: f.Interactive,
	}
}

// GateResult is what a transport gate does with an evaluation.
type GateResult struct {
	// Allowed is the final answer under the mode.
	Allowed bool
	// Unavailable is set when enforce mode had no compiled set to decide
	// with (the resolver failed): the request is refused, and the refusal
	// is a 503-shaped "try again", not a 403.
	Unavailable bool
	// Diverged is set in shadow mode when the engine and the legacy gate
	// disagree; the caller audits it.
	Diverged bool
	// Evaluated is set when the engine actually decided (a set was
	// present); Decision is then meaningful.
	Evaluated bool
	Decision  Decision
}

// Evaluate is the one gate every transport calls after its legacy check:
// legacyAllowed is what the scope gate said. eff may be nil (no resolver,
// or the store could not be read).
func Evaluate(ctx context.Context, eff *Effective, action string, res Resource, legacyAllowed bool) GateResult {
	return evaluate(ctx, eff, action, res, legacyAllowed, (*Effective).Decide)
}

// EvaluateScope is Evaluate for a question about every instance of one scope
// (Effective.DecideScope); res.Name is the bare scope.
func EvaluateScope(ctx context.Context, eff *Effective, action string, res Resource, legacyAllowed bool) GateResult {
	return evaluate(ctx, eff, action, res, legacyAllowed, (*Effective).DecideScope)
}

func evaluate(ctx context.Context, eff *Effective, action string, res Resource, legacyAllowed bool, decide func(*Effective, Request) Decision) GateResult {
	mode := ModeOf(ctx, eff)
	if eff == nil {
		if mode == ModeEnforce {
			return GateResult{Unavailable: true}
		}
		return GateResult{Allowed: legacyAllowed}
	}
	if res.TenantID == "" {
		res.TenantID = eff.Subject.TenantID
	}
	d := decide(eff, Request{
		Subject:  eff.Subject,
		Action:   action,
		Resource: res,
		Context:  ContextFrom(ctx),
	})
	out := GateResult{Evaluated: true, Decision: d, Allowed: Resolve(mode, d, legacyAllowed)}
	if mode == ModeShadow {
		out.Diverged = Diverges(d, legacyAllowed)
	}
	return out
}

// EvaluateSurface is Evaluate for a transport surface.
func EvaluateSurface(ctx context.Context, eff *Effective, s Surface, legacyAllowed bool) GateResult {
	tenant := ""
	if eff != nil {
		tenant = eff.Subject.TenantID
	}
	return Evaluate(ctx, eff, s.Action, s.Resource(tenant), legacyAllowed)
}

// Grants reports whether a rule in eff explicitly ALLOWS action on res,
// whatever the rollout mode. It is the question for a verb that is only ever
// held by grant and never by a scope (RFC FS `review` on documents): in compat
// and shadow mode an unmatched question is decided by the scope gate, which
// would hand such a verb to every principal the route admits. No set grants
// nothing.
func Grants(ctx context.Context, eff *Effective, action string, res Resource) bool {
	if eff == nil {
		return false
	}
	if res.TenantID == "" {
		res.TenantID = eff.Subject.TenantID
	}
	d := eff.Decide(Request{
		Subject:  eff.Subject,
		Action:   action,
		Resource: res,
		Context:  ContextFrom(ctx),
	})
	return d.Outcome == Allowed
}

// GrantsBeyond is Grants counting only the rules of lists other than baseline:
// whether someone wrote a rule that gives eff action on res, as opposed to the
// built-in list every subject of a class has. A set held to others (Within)
// needs such a rule in each of them. A deny still wins.
func GrantsBeyond(ctx context.Context, eff *Effective, action string, res Resource, baseline string) bool {
	if eff == nil {
		return false
	}
	if res.TenantID == "" {
		res.TenantID = eff.Subject.TenantID
	}
	req := Request{Subject: eff.Subject, Action: action, Resource: res, Context: ContextFrom(ctx)}
	for e := eff; e != nil; e = e.ceiling {
		d := e.decideOwn(req)
		written := func(r Reason) bool { return r.Effect == Allow && r.ACL != baseline }
		if d.Outcome != Allowed || !slices.ContainsFunc(d.Reasons, written) {
			return false
		}
	}
	return true
}

// GrantsSomewhere reports whether eff could allow action on some instance of
// typ: an unconditional allow names one, or a conditional rule might. A caller
// asking for a grant-only verb with none of either holds it nowhere, and is
// refused as a whole rather than answered item by item.
func GrantsSomewhere(eff *Effective, typ, action string) bool {
	if eff == nil {
		return false
	}
	return len(eff.AllowPatterns(typ, action)) > 0 || eff.HasConditionalRules(typ, action)
}
