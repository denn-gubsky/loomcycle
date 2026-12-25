package auth

import (
	"fmt"
	"slices"

	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// RFC L scope catalog — a CLOSED, documented set. Operators cannot
// invent scope names (the runtime wouldn't enforce them), so create/
// rotate validate every requested scope against this catalog. Which route,
// RPC or MCP tool demands which scope is the route table in internal/authz
// (RFC EZ P6), which also defines the values of the scopes it names; this
// file is the vocabulary.

const (
	// ScopeAdmin is full operator power, including minting/rotating/
	// retiring tokens (the OperatorTokenDef substrate). The create-time
	// default so "single token, full power" is preserved.
	ScopeAdmin = authz.ScopeAdmin

	// ScopeTenant (RFC AF) is the TENANT-OPERATOR scope: full power WITHIN the
	// principal's own tenant — runs, channels, and all substrate def-authoring /
	// hook registration / dynamic-MCP ingestion — but NOT the operator plane
	// (token minting, runtime admin, cross-tenant focus) and NOT is_admin. It
	// lets a self-provisioning tenant (e.g. JobEmber's boot-time AgentDef sync +
	// hooks) author its own surface without holding ScopeAdmin (cross-tenant
	// superuser). The per-route confinement is enforced in the handlers (the
	// RFC L "principal-wins tenant" rule, extended from reads to writes).
	ScopeTenant = authz.ScopeTenant

	// ScopeUser (RFC BX P2b) is the ISOLATED-MEMBER scope: operate within the
	// principal's own tenant but confined to the caller's OWN user-scope
	// (scope=user, scope_id=<my subject>) and own agents — NO access to the
	// tenant's shared (tenant/global) data, no other users, no operator plane.
	// It is DELIBERATELY NOT tenant-implied: unlike substrate:tenant it does not
	// satisfy ScopeTenant/ScopeAdmin (so every /v1/_* tenant-admin route
	// auto-denies it), and the data tools additionally refuse the tenant/global
	// keyspace for a run stamped isolated (see tools.ConfineIsolatedScope). It
	// implies only runs:create/runs:read (userImplied) — an isolated member must
	// be able to run + read their own runs.
	ScopeUser = "substrate:user"

	ScopeRunsCreate     = authz.ScopeRunsCreate
	ScopeRunsRead       = authz.ScopeRunsRead
	ScopeChannelPublish = authz.ScopeChannelPublish
	ScopeChannelRead    = authz.ScopeChannelRead

	// ScopeProvidersOperatorKey (RFC AX) gates whether a run may fall back to
	// the operator's HOST provider API key. It is tenant-implied (below), so
	// substrate:admin and substrate:tenant retain operator-key access. It exists
	// so an operator running LOOMCYCLE_OPERATOR_KEY_RESTRICTION can mint granular
	// tokens that OMIT this scope, forcing that tenant to bring its own key
	// (RFC AR CredentialDef). Absent the deployment gate the scope is inert.
	ScopeProvidersOperatorKey = "providers:operator-key"

	// ScopeRunsDelete permits deleting a run tree: the run, its descendants and
	// what is stored about them. It is tenant-implied (below), so substrate:admin
	// and substrate:tenant hold it. It is DELIBERATELY absent from userImplied
	// and from GrantableUserScopes: a run's record is also the accounting trail
	// of what a member's token spent, so a member or an isolated user removes
	// runs only when an operator granted this scope at mint.
	ScopeRunsDelete = authz.ScopeRunsDelete

	// ScopeLLMGateway gates the raw model endpoints: the LLM gateway and the
	// OpenAI-compatible chat and embeddings shims. They reach a model with no
	// agent, no definition and no allowlist in the way, and trust the provider
	// and model the caller names. It is tenant-implied, and a non-isolated
	// member is admitted by the same rule that opens the tenant plane to it,
	// so every token that could use them before still can — except an
	// ISOLATED user's, which must be granted this scope by name. A sandboxed
	// user is the one principal for whom "any model, any prompt" was never
	// intended.
	ScopeLLMGateway = authz.ScopeLLMGateway

	// ScopeAuthManage (RFC FA D16) is the user-management credential of a
	// website that runs its own sign-up: it reaches the password gate's
	// management API (/v1/_authgate/*) and the /v1/_users create / list /
	// update / delete, ACROSS tenants, and NOTHING else — no runs, no data, no
	// token minting, no group or ACL authoring. It is not tenant-implied and
	// implies nothing, and it is minted alone (ValidateScopeSet): mixed into a
	// wider token it would either be pointless or widen that token across
	// tenants. The route list is enforced by the HTTP gate (authManageRoute);
	// gRPC and every other transport refuse a principal holding only it.
	ScopeAuthManage = "auth:manage"

	// ScopeSCIMProvision (RFC FA P6) is an identity provider's SCIM 2.0
	// client credential: it reaches /scim/v2/* and nothing else, in its OWN
	// token's tenant — never another, never the shared tenant. Like
	// auth:manage it implies nothing and is minted alone (ValidateScopeSet);
	// the route list is enforced by the HTTP gate (scimRoute), gRPC refuses
	// it, and every other transport lacks the scopes it would need.
	ScopeSCIMProvision = authz.ScopeSCIMProvision

	// ScopeMetricsRead is a Prometheus scraper's credential: it reaches GET
	// /metrics and nothing else. A scrape token sits in a file on a
	// monitoring host, so it must open no other route, which is why it is a
	// credential of its own rather than a scope a wider token could also
	// carry. Like auth:manage it implies nothing and is minted alone
	// (ValidateScopeSet); the HTTP gate admits it to /metrics only, and gRPC
	// and every other transport refuse it.
	ScopeMetricsRead = "metrics:read"

	// ScopeWorkersAttach is a workspace worker's credential (RFC GW §8,
	// ruling Q2): it attaches a worker to the core's worker endpoint and
	// does nothing else. The token sits on a machine that runs model-chosen
	// commands, where one of them can read it, so it must open no other
	// surface: like metrics:read it implies nothing, is minted alone
	// (ValidateScopeSet), and every API transport refuses it. Which tenants
	// the worker serves is WorkerAttachment's answer, never HasScope's.
	ScopeWorkersAttach = "workers:attach"

	// NOTE: memory:read / memory:write are intentionally NOT in the
	// catalog. They were inert — grantable but enforced by no route: the
	// HTTP memory surface (/v1/_memory/*) is operator-admin, and
	// per-tenant memory read/write is the agent-facing Memory tool gated
	// by the run's memory policy, not an HTTP scope. A scope the runtime
	// never checks is a false limitation, so it's removed (same
	// dead-config posture as the retired WebhookDefScopes /
	// MemoryBackendDefScopes). Reintroduce only alongside a route that
	// actually enforces them.
)

// scopeCatalog is the closed set — every entry is enforced by at least
// one route in the route table (authz.HTTPRoute). A map for O(1) validation.
var scopeCatalog = map[string]struct{}{
	ScopeAdmin:                {},
	ScopeTenant:               {},
	ScopeUser:                 {},
	ScopeRunsCreate:           {},
	ScopeRunsRead:             {},
	ScopeChannelPublish:       {},
	ScopeChannelRead:          {},
	ScopeProvidersOperatorKey: {},
	ScopeRunsDelete:           {},
	ScopeLLMGateway:           {},
	ScopeAuthManage:           {},
	ScopeSCIMProvision:        {},
	ScopeMetricsRead:          {},
	// Enforced by the worker endpoint (RFC GW P1), not by an API route: every
	// API route refuses it.
	ScopeWorkersAttach: {},
}

// tenantImplied is the set ScopeTenant satisfies. A tenant operator covers
// every operation inside its own tenant — runs + channels + the tenant-confined
// def/hook/MCP gate (ScopeTenant itself) — but NOT ScopeAdmin (the operator
// plane: minting, runtime admin, cross-tenant). Confinement to the principal's
// tenant is enforced per-handler, NOT here.
var tenantImplied = map[string]struct{}{
	ScopeTenant:               {},
	ScopeRunsCreate:           {},
	ScopeRunsRead:             {},
	ScopeChannelPublish:       {},
	ScopeChannelRead:          {},
	ScopeProvidersOperatorKey: {},
	ScopeRunsDelete:           {},
	ScopeLLMGateway:           {},
}

// userImplied is the set ScopeUser satisfies (RFC BX P2b). An isolated member
// may create + read their OWN runs (subject-stamped; the data tools confine the
// scope_id). It DELIBERATELY does NOT contain ScopeTenant, ScopeAdmin, or the
// channel scopes — an isolated member has no tenant-shared authority, so it must
// not satisfy any tenant-plane gate. ScopeUser satisfies itself (present here) so
// a substrate:user token passes an explicit substrate:user check.
var userImplied = map[string]struct{}{
	ScopeUser:       {},
	ScopeRunsCreate: {},
	ScopeRunsRead:   {},
}

// ValidScope reports whether s is in the closed catalog.
func ValidScope(s string) bool {
	_, ok := scopeCatalog[s]
	return ok
}

// UnknownScopes returns any of the supplied scopes that are NOT in the
// catalog (nil if all are valid) — so create/rotate can refuse with a
// precise "these scopes don't exist" message rather than silently
// granting an unenforceable name.
func UnknownScopes(scopes []string) []string {
	var bad []string
	for _, s := range scopes {
		if !ValidScope(s) {
			bad = append(bad, s)
		}
	}
	return bad
}

// singlePurposeScopes are the scopes that each make a token a credential
// confined to its own route list: minted alone, implying nothing, and never
// a person's token.
var singlePurposeScopes = []string{ScopeAuthManage, ScopeSCIMProvision, ScopeMetricsRead, ScopeWorkersAttach}

// HoldsSinglePurposeScope reports whether scopes contain any single-purpose
// scope (auth:manage, scim:provision, metrics:read, workers:attach). Such a token is a
// machine credential an operator minted: no member surface lists, revokes or
// retires it, and it is never taken for a person's hand-minted token.
func HoldsSinglePurposeScope(scopes []string) bool {
	return slices.ContainsFunc(scopes, func(s string) bool { return slices.Contains(singlePurposeScopes, s) })
}

// ValidateScopeSet refuses a scope set that combines auth:manage,
// scim:provision, metrics:read or workers:attach with any other scope (RFC FA
// D16, P6; RFC GW Q2).
// Callers check UnknownScopes first.
func ValidateScopeSet(scopes []string) error {
	for _, alone := range singlePurposeScopes {
		if slices.Contains(scopes, alone) && slices.ContainsFunc(scopes, func(s string) bool { return s != alone }) {
			return fmt.Errorf("%s must be a token's only scope: it is a credential confined to its own route list, "+
				"and combined with another scope it would carry that reach into the other's surfaces", alone)
		}
	}
	return nil
}

// IsAuthManager reports whether p is a user-management credential (RFC FA
// D16): it holds auth:manage, which ValidateScopeSet keeps alone. Every
// transport admits such a principal only to the user-management routes.
func IsAuthManager(p Principal) bool {
	return !p.Legacy && len(p.Scopes) > 0 && slices.Contains(p.Scopes, ScopeAuthManage)
}

// IsSCIMProvisioner reports whether p is an identity provider's SCIM
// credential (RFC FA P6): it holds scim:provision, which ValidateScopeSet
// keeps alone. Every transport admits such a principal only to /scim/v2/*.
func IsSCIMProvisioner(p Principal) bool {
	return !p.Legacy && len(p.Scopes) > 0 && slices.Contains(p.Scopes, ScopeSCIMProvision)
}

// IsMetricsReader reports whether p is a metrics scraper's credential: it
// holds metrics:read, which ValidateScopeSet keeps alone. Every transport
// admits such a principal only to GET /metrics.
func IsMetricsReader(p Principal) bool {
	return !p.Legacy && len(p.Scopes) > 0 && slices.Contains(p.Scopes, ScopeMetricsRead)
}

// IsWorkerAttacher reports whether p is a workspace worker's credential: it
// holds workers:attach, which ValidateScopeSet keeps alone. Every API
// transport refuses such a principal. It reads the scope itself, not HasScope:
// substrate:admin satisfies every scope there, and an admin is not a worker.
func IsWorkerAttacher(p Principal) bool {
	return !p.Legacy && len(p.Scopes) > 0 && slices.Contains(p.Scopes, ScopeWorkersAttach)
}

// HasScope reports whether the granted set includes want. ScopeAdmin is a
// superuser scope: it satisfies every required scope. ScopeTenant satisfies the
// tenant-confined scopes (runs / channels / the def/hook/MCP gate) but NOT
// ScopeAdmin — so a tenant operator passes the def/hook/MCP route gate yet is
// refused the operator-plane routes (minting, runtime admin).
func HasScope(granted []string, want string) bool {
	for _, g := range granted {
		if g == want || g == ScopeAdmin {
			return true
		}
		if g == ScopeTenant {
			if _, ok := tenantImplied[want]; ok {
				return true
			}
		}
		// RFC BX P2b: ScopeUser satisfies ONLY the userImplied set (itself +
		// runs:create/read). It intentionally does NOT satisfy ScopeTenant or
		// ScopeAdmin — an isolated member is auto-denied every tenant-plane /
		// operator-plane gate.
		if g == ScopeUser {
			if _, ok := userImplied[want]; ok {
				return true
			}
		}
	}
	return false
}

// IsIsolated reports whether principal p is an ISOLATED MEMBER (RFC BX P2b): its
// authority tops out at substrate:user — it holds ScopeUser but neither
// ScopeTenant nor ScopeAdmin. The isolation decision is SERVER-DERIVED from the
// resolved principal's scopes, never from a request body / URL / model text. ok
// is the PrincipalFromContext presence bool (false = open mode → never isolated).
//
// Note HasScope treats substrate:admin as satisfying every scope, so an admin
// would pass HasScope(_, ScopeUser); the explicit !HasScope(_, ScopeAdmin) /
// !HasScope(_, ScopeTenant) guards below exclude admin + tenant, leaving exactly
// the substrate:user-topped principals. A token holding BOTH substrate:user and
// substrate:tenant is NOT isolated (it has tenant-shared authority).
func IsIsolated(p Principal, ok bool) bool {
	return ok &&
		HasScope(p.Scopes, ScopeUser) &&
		!HasScope(p.Scopes, ScopeTenant) &&
		!HasScope(p.Scopes, ScopeAdmin)
}

// OwnRowsOnly reports whether p reads only the runs and sessions it started
// itself: every principal that is not an operator. An isolated member and a
// non-isolated tenant member alike — a person reads its own conversations, not
// a colleague's, and not a tenant-level run no user started. A tenant operator
// (substrate:tenant), an admin, the legacy operator and open mode (ok false)
// are not confined.
func OwnRowsOnly(p Principal, ok bool) bool {
	return ok && !p.Legacy && !HasScope(p.Scopes, ScopeAdmin) && !HasScope(p.Scopes, ScopeTenant)
}

// UserChannelAllowed reports whether p may use the messages userID holds on a
// user-scoped channel. They are that user's own, so a member (OwnRowsOnly)
// reaches only its own subject's; a tenant operator reaches every user's, an
// admin, the legacy operator and open mode (ok false) too. It decides the
// user, never the tenant: the caller keys the store by the principal's tenant,
// so the same user id in another tenant is another keyspace.
func UserChannelAllowed(p Principal, ok bool, userID string) bool {
	return !OwnRowsOnly(p, ok) || userID == p.Subject
}

// OwnedRowVisible is the read rule for a row that belongs to one user in one
// tenant — a run's content (its prompt, result, spec or draft) as well as a
// session. No principal (open mode), the legacy operator and substrate:admin
// see every row; a tenant operator sees every row of its tenant; every other
// principal (OwnRowsOnly) sees only its OWN rows in its tenant. A row with no
// user — a run an operator, a schedule or a webhook started — is nobody's own,
// so only an operator sees it. Callers fold false into the opaque not-found a
// missing row gets.
//
// The same rule gates acting on the row (cancel, steer, compact, retune,
// review, delete): a caller acts only on what it may read.
func OwnedRowVisible(p Principal, ok bool, rowTenant, rowUser string) bool {
	if !ok || p.Legacy || HasScope(p.Scopes, ScopeAdmin) {
		return true
	}
	if rowTenant != p.TenantID {
		return false
	}
	if !OwnRowsOnly(p, ok) {
		return true
	}
	return p.Subject != "" && rowUser == p.Subject
}

// OperatorKeyRestricted reports whether a run under principal p must be denied
// the operator's host provider key (RFC AX §2). It is a NEGATIVE bit stored as
// false = allowed, so every unstamped / default path fails OPEN — the deliberate
// backward-safety trade (a granular token minted before the scope existed must
// not silently lose operator-key access on upgrade).
//
// "Restricted" ≝ gate on ∧ principal present ∧ non-legacy ∧ non-admin ∧
// ¬HasScope(providers:operator-key). Admin is covered because HasScope treats
// substrate:admin as satisfying every scope; substrate:tenant is covered because
// the scope is tenant-implied — so both pass (not restricted). ok is the
// PrincipalFromContext presence bool (false = open mode → never restricted);
// gateOn is cfg.Env.OperatorKeyRestriction.
func OperatorKeyRestricted(p Principal, ok bool, gateOn bool) bool {
	if !ok || !gateOn || p.Legacy || HasScope(p.Scopes, ScopeProvidersOperatorKey) {
		return false
	}
	return true
}
