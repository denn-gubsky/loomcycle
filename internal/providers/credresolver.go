package providers

import (
	"context"
	"errors"
)

// ErrOperatorKeyForbidden is the RFC AX Layer-2 backstop refusal: a RESTRICTED
// run (OperatorKeyAllowed(ctx)==false) reached a driver's key-fallback with no
// own credential override for the requested key, so it must NOT touch the
// operator's host key. Returned by ResolveKeyOrOperator and propagated by each
// driver's Call as a fatal, NON-retryable error (classified permanent in
// errclass.go so tryProviderFallback treats it as terminal rather than
// cascading the same refusal across providers).
//
// This backstop is MANDATORY, not optional hardening: the restriction bit fails
// open (WithOperatorKeyAllowed defaults true when absent), and credential-aware
// routing (Layer 1) skips pinned agents, so only this driver-level refusal
// guarantees a restricted run never spends the operator's key.
var ErrOperatorKeyForbidden = errors.New("operator key forbidden for restricted run (RFC AX)")

// ErrNoOperatorKey says that nobody holds a key for the call: the operator has
// none and neither has the run. The refusal is an ErrOperatorKeyForbidden too,
// so a caller that words the two apart asks for this one first.
var ErrNoOperatorKey = errors.New("no key is set up for this provider")

// NoOperatorKey is the host key a provider is built with when the operator
// holds none: only a run with its own credential for it may call it. It is not
// a key. ResolveKeyOrOperator, where every driver picks the key to send, turns
// it into a refusal, so a run without a credential is refused rather than sent
// out unauthenticated.
const NoOperatorKey = "loomcycle:no-operator-key"

// noOperatorKeyError refuses a call that would need an operator key the server
// does not have. It is an ErrOperatorKeyForbidden to every caller that asks: a
// refusal before anything was sent, final for the run, and no fault of the
// model.
type noOperatorKeyError struct{ name string }

func (e noOperatorKeyError) Error() string {
	return "provider not configured: this server has no " + e.name + ", and the run has no credential of that name"
}

func (noOperatorKeyError) Is(target error) bool {
	return target == ErrOperatorKeyForbidden || target == ErrNoOperatorKey
}

// ErrCredentialUnusable is returned when the run HOLDS its own credential for a
// key but that credential may not be used (it has expired). It is not a miss:
// ResolveKeyOrOperator returns it instead of the operator's host key, whatever
// the run's operator-key permission, because a tenant's own key that lapsed
// must never be quietly replaced by the operator's. Classified permanent
// (errclass.go) so the provider cascade does not carry the call to another
// provider on the operator's key either. The resolver wraps the cause, so the
// message names the credential and why.
var ErrCredentialUnusable = errors.New("the run's own credential for this key cannot be used")

// ErrOwnProviderKey is returned when a tenant's own provider (RFC IU) has no key
// it can be called with: the credential it names is not in the tenant's scope,
// or may not be sent to its address. No other key is ever used there.
var ErrOwnProviderKey = errors.New("the key of the tenant's own provider cannot be used")

// credResolverKey is the ctx key for the per-run credential resolver.
type credResolverKey struct{}

// CredentialResolution is the result of resolving a credential override: the
// value to use plus WHICH scope owned the override, so a caller can attribute
// usage (RFC AV — operator vs tenant/user spend). Scope is "agent" | "user" |
// "tenant"; ScopeID is the owning subject/tenant id ("" for tenant scope).
type CredentialResolution struct {
	Value   string
	Scope   string
	ScopeID string
}

// CredentialResolver resolves a credential by its well-known env-var NAME (e.g.
// "ANTHROPIC_API_KEY", "BRAVE_API_KEY") for the run whose ctx this is, returning
// the resolution + true when the tenant/user has stored one that should OVERRIDE
// the operator's host key. It reads the run identity from ctx internally and
// applies scope precedence (agent > user > tenant). RFC AR: a tenant's own
// provider key is used for that tenant/user's requests; the operator key is the
// fallback. RFC AV: the returned Scope/ScopeID tag the usage record.
//
// A non-nil error means the run holds a credential of that name that must not
// be used, and must wrap ErrCredentialUnusable; it is never a miss. A lookup
// fault the resolver chooses to treat as a miss returns (_, false, nil).
//
// It lives on the leaf providers package so LLM drivers can consult it without
// importing internal/tools (the provider→loop→tools layering boundary); builtin
// tools (WebSearch) may import providers and use it too. The resolver returns a
// NAME→value lookup, never carries a secret in ctx — the value is fetched +
// decrypted on demand.
type CredentialResolver func(ctx context.Context, name string) (CredentialResolution, bool, error)

// WithCredentialResolver stamps r onto ctx. The run-launch sites set it from the
// credential engine; it flows via ctx to every provider Call and tool Execute.
func WithCredentialResolver(ctx context.Context, r CredentialResolver) context.Context {
	if r == nil {
		return ctx
	}
	return context.WithValue(ctx, credResolverKey{}, r)
}

// ResolveCredentialFull resolves the credential named name for the run's ctx,
// returning the full resolution (value + owning scope) + true on a hit. Safe
// when no resolver is stamped (returns zero, false → callers fall back to the
// operator's host key). A hit with an empty value is treated as a miss — an
// empty override must never blank the host key. The resolver's error (an
// override that exists but may not be used) is returned as is, never as a miss.
func ResolveCredentialFull(ctx context.Context, name string) (CredentialResolution, bool, error) {
	r, ok := ctx.Value(credResolverKey{}).(CredentialResolver)
	if !ok || r == nil {
		return CredentialResolution{}, false, nil
	}
	res, found, err := r(ctx, name)
	if err != nil {
		return CredentialResolution{}, false, err
	}
	if !found || res.Value == "" {
		return CredentialResolution{}, false, nil
	}
	return res, true, nil
}

// ResolveCredential is the value-only convenience over ResolveCredentialFull:
// the single call site a driver / tool uses when it needs only the key to send
// (the override value), not the owning scope.
func ResolveCredential(ctx context.Context, name string) (string, bool, error) {
	res, ok, err := ResolveCredentialFull(ctx, name)
	if err != nil || !ok {
		return "", false, err
	}
	return res.Value, true, nil
}

// operatorKeyAllowedKey is the ctx key for the RFC AX operator-key permission,
// mirrored here (drivers import providers, not auth/tools) as a ctx value so a
// driver's key-fallback path can consult it without an import cycle.
type operatorKeyAllowedKey struct{}

// WithOperatorKeyAllowed stamps whether the run on this ctx may fall back to the
// operator's host provider key (RFC AX). The run-launch sites set it from the
// negative permission bit (allowed = !OperatorKeyRestricted) right beside
// WithCredentialResolver, so it flows to every provider Call + tool Execute.
// Stage 1 only threads it; the driver backstop that reads it lands in stage 2.
func WithOperatorKeyAllowed(ctx context.Context, allowed bool) context.Context {
	return context.WithValue(ctx, operatorKeyAllowedKey{}, allowed)
}

// OperatorKeyAllowed reports whether the run may use the operator's host key. It
// DEFAULTS TO TRUE when absent (fail-open) — the same backward-safety posture as
// the negative bit itself: an un-stamped path (open mode, legacy, a missed
// stamp) keeps operator-key access.
func OperatorKeyAllowed(ctx context.Context) bool {
	allowed, ok := ctx.Value(operatorKeyAllowedKey{}).(bool)
	if !ok {
		return true
	}
	return allowed
}

// KeySource yields the key of one provider for a call (DriverOptions.KeySource).
type KeySource func(ctx context.Context) (CredentialResolution, error)

// ResolveKeyFrom is where a driver picks the key to send: src where it has one,
// and nothing else then; ResolveKeyOrOperator without one.
func ResolveKeyFrom(ctx context.Context, src KeySource, name, operatorKey string) (key, source, scopeID string, err error) {
	if src == nil {
		return ResolveKeyOrOperator(ctx, name, operatorKey)
	}
	r, err := src(ctx)
	if err != nil {
		return "", "", "", err
	}
	return r.Value, r.Scope, r.ScopeID, nil
}

// ResolveKeyOrOperator is the single choke point every LLM driver + WebSearch
// uses to pick the API key for a call under RFC AR (tenant override) + RFC AX
// (operator-key restriction). name is the well-known env-var name of the key
// (e.g. "ANTHROPIC_API_KEY"); operatorKey is the driver's host key. Precedence:
//
//   - a tenant/user override for name exists  → use it (source = its scope);
//   - an override exists but may not be used (expired) → its error, wrapping
//     ErrCredentialUnusable — never the operator key, restricted or not;
//   - no override + the run may use the operator key → the operator's host key
//     (source "operator");
//   - no override + the run is RESTRICTED → ErrOperatorKeyForbidden (never the
//     operator key);
//   - no override + the operator holds no key (NoOperatorKey) → refused too.
//
// The returned source/scopeID ride the per-call Usage so the server can
// attribute spend (RFC AV). It reads the run identity + the operator-key
// permission from ctx, so it works uniformly across every transport.
func ResolveKeyOrOperator(ctx context.Context, name, operatorKey string) (key, source, scopeID string, err error) {
	if name == "" {
		// A provider with no key name has no credential a tenant could own,
		// so nothing is looked up under "". With no operator key either it
		// is keyless (a self-hosted endpoint): there is nothing a restricted
		// run could spend, and routing already counts it as keyable. A
		// provider that authenticates with RequestAuth always has a key name
		// (providerbuild gives it the Bedrock key's), so it never lands here.
		if operatorKey == "" {
			return "", "operator", "", nil
		}
		if OperatorKeyAllowed(ctx) {
			return operatorKey, "operator", "", nil
		}
		return "", "", "", ErrOperatorKeyForbidden
	}
	r, ok, err := ResolveCredentialFull(ctx, name)
	if err != nil {
		return "", "", "", err
	}
	if ok {
		return r.Value, r.Scope, r.ScopeID, nil
	}
	if !OperatorKeyAllowed(ctx) {
		return "", "", "", ErrOperatorKeyForbidden
	}
	if operatorKey == NoOperatorKey {
		return "", "", "", noOperatorKeyError{name}
	}
	return operatorKey, "operator", "", nil
}
