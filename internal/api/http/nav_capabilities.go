package http

import (
	"context"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// navSurface is one Web UI page — a left-nav item or an account-menu link —
// and the route its page loads first. GET /v1/_me
// reports, per page, whether the caller may reach that route, so the UI
// shows the pages a principal can actually use instead of guessing from its
// role (RFC EZ §4). The route is the page's PRIMARY call: the one whose
// refusal leaves the page with nothing to show.
type navSurface struct {
	// ID is the page's id in the Web UI: NavItem.id in
	// web/src/components/navItems.ts or AccountLinkId in
	// web/src/lib/accountMenu.ts. TestNavSurfaces_CoverEveryWebUIPage
	// holds the two lists equal.
	ID     string
	Method string
	// Path is a concrete request path; "{subject}" becomes the caller's own
	// subject (the page reads the caller's own rows).
	Path string
	// Operator marks a page that administers the tenant through a route
	// which also admits members or isolated users for something narrower —
	// the credential store's self-service path, the any-principal user
	// list. Its handler serves the page's purpose only to a tenant operator,
	// admin or legacy (the same rule aclEnter applies), so the page needs
	// that role as well as the route.
	Operator bool
	// Reviewer marks a page for those who rule on the tenant's statements:
	// an operator, or a member holding the access-control review grant on
	// some document path. Its route admits any member, who without the grant
	// could only read a queue it may not rule on.
	Reviewer bool
}

// navSurfaces is the one table. A page with no row falls back to the UI's
// role rule; TestNavSurfaces_EveryEntryRouteIsRegistered holds every route
// to one the mux serves and an ACL governs.
var navSurfaces = []navSurface{
	// The left nav.
	{ID: "run", Method: "POST", Path: "/v1/runs"},
	{ID: "runs", Method: "GET", Path: "/v1/users/{subject}/agents"},
	{ID: "library", Method: "GET", Path: "/v1/_library/agents"},
	{ID: "integrations", Method: "GET", Path: "/v1/_webhookdef/names"},
	{ID: "volumes", Method: "GET", Path: "/v1/_volumes"},
	{ID: "paths", Method: "POST", Path: "/v1/_path"},
	{ID: "channels", Method: "GET", Path: "/v1/_channels"},
	{ID: "schedules", Method: "GET", Path: "/v1/_schedules/list-all"},
	{ID: "teams", Method: "GET", Path: "/v1/_teamdef/names"},
	// The tenant's stored design systems (RFC HM Amendment 4): carved out of
	// the member path, so a member's answer is no.
	{ID: "designs", Method: "POST", Path: "/v1/_designsystemdef"},
	{ID: "interrupts", Method: "GET", Path: "/v1/users/{subject}/interrupts"},
	{ID: "memory", Method: "GET", Path: "/v1/_memory/scopes"},
	{ID: "snapshots", Method: "GET", Path: "/v1/_snapshots"},
	{ID: "audit", Method: "GET", Path: "/v1/_events"},
	{ID: "usage", Method: "GET", Path: "/v1/_usage"},
	{ID: "activity", Method: "GET", Path: "/v1/_metrics/summary"},
	// The left nav's access group: each section of /access is gated by the
	// route it loads first, so an operator an ACL denies the rule lists
	// still manages users.
	{ID: "users", Method: "GET", Path: "/v1/_users", Operator: true},
	{ID: "groups", Method: "GET", Path: "/v1/_groups"},
	{ID: "policies", Method: "POST", Path: "/v1/_acldef"},
	{ID: "bindings", Method: "GET", Path: "/v1/_aclbinding"},
	// The simulator's own route asks no ACL question (any principal may ask
	// about itself), and the page cannot build a question without the rule
	// catalog, which it reads from the policies route.
	{ID: "simulator", Method: "POST", Path: "/v1/_acldef"},
	// Anchored on the names listing the page loads first, which stays the
	// admin's: a tenant operator may mint its own scrape tokens through POST
	// /v1/_operatortokendef, but the page lists and acts on every token.
	{ID: "tokens", Method: "GET", Path: "/v1/_operatortokendef/names"},
	// The pages that were the Settings hub's tabs, now in the left nav's
	// groups. Credentials is the tenant's credential authoring; a member's
	// own credentials are the account menu's my-credentials page below.
	{ID: "credentials", Method: "POST", Path: "/v1/_credentialdef", Operator: true},
	{ID: "limits", Method: "GET", Path: "/v1/_limits"},
	{ID: "routing", Method: "GET", Path: "/v1/_routing"},
	{ID: "ontology", Method: "GET", Path: "/v1/_ontology"},
	// The taxonomy studio clusters and edits drafts through POST /v1/_document,
	// which admits a member too, but op=cluster and op=cluster_edit are an
	// operator's. Anchored on the ontology read the page loads first.
	{ID: "taxonomy-studio", Method: "GET", Path: "/v1/_ontology", Operator: true},
	// The statement review queue. Its route admits a member too, but only an
	// operator or a member granted review somewhere sees the page.
	{ID: "review", Method: "GET", Path: "/v1/_statements/review", Reviewer: true},
	// A tenant's own trace export: carved out of the member path.
	{ID: "telemetry", Method: "GET", Path: "/v1/_telemetry"},
	{ID: "retention", Method: "GET", Path: "/v1/_retention"},
	{ID: "erasure", Method: "GET", Path: "/v1/_erasure"},
	{ID: "presets", Method: "GET", Path: "/v1/_presets"},
	{ID: "sign-in-attacks", Method: "GET", Path: "/v1/_authguard"},
	{ID: "runtime", Method: "GET", Path: "/v1/_state"},
	{ID: "lanes", Method: "GET", Path: "/v1/_concurrency/stats"},
	{ID: "maintenance", Method: "POST", Path: "/v1/_memory/repair-tenant"},
	// Health reads the open /healthz, which no gate governs; the tab is part
	// of the operator's runtime panel, so it is anchored on the runtime
	// state route rather than shown to every principal.
	{ID: "health", Method: "GET", Path: "/v1/_state"},
	// The account menu's links.
	{ID: "my-credentials", Method: "POST", Path: "/v1/_credentialdef"},
}

// whoamiEffective is GET /v1/_me's capability summary: bounded by the
// table above, no per-instance data, nothing secret.
type whoamiEffective struct {
	Surfaces map[string]bool `json:"surfaces"`
}

// openModeEffective is the summary with no principal: every page.
func openModeEffective() whoamiEffective {
	out := make(map[string]bool, len(navSurfaces))
	for _, ns := range navSurfaces {
		out[ns.ID] = true
	}
	return whoamiEffective{Surfaces: out}
}

// navEffective answers, per page, whether p may reach it. ctx is the
// /v1/_me request's, which authMiddleware stamped with the rollout mode and
// transport, so the ACL is asked under the mode a request would face.
func navEffective(ctx context.Context, p auth.Principal) whoamiEffective {
	operator := p.Legacy || auth.HasScope(p.Scopes, auth.ScopeTenant)
	reviewer := operator || authz.GrantsSomewhere(p.Effective, "document", "review")
	subject := p.Subject
	if subject == "" {
		subject = "_"
	}
	out := make(map[string]bool, len(navSurfaces))
	for _, ns := range navSurfaces {
		path := strings.ReplaceAll(ns.Path, "{subject}", subject)
		out[ns.ID] = (!ns.Operator || operator) && (!ns.Reviewer || reviewer) && routeGatesAdmit(ctx, p, ns.Method, path)
	}
	return whoamiEffective{Surfaces: out}
}

// routeGatesAdmit is authMiddleware's sequence of gates for a resolved
// principal — scope, run plane, the route's type-level ACL question —
// asked without serving or refusing anything. Unlike the middleware it
// records nothing: a whoami is not a request to those routes, so a "no"
// here must not write an acl_denied audit row. An ACL set enforce mode
// could not evaluate is a "no", as the request would be refused.
func routeGatesAdmit(ctx context.Context, p auth.Principal, method, path string) bool {
	rt := routeAt(method, path)
	if _, ok := scopeGate(p, rt, method, path); !ok {
		return false
	}
	if confinedOffRoute(p, rt, method, path) {
		return false
	}
	surface, governed := rt.Question(method, path)
	if !governed {
		return true
	}
	res := authz.EvaluateSurface(ctx, p.Effective, surface, true)
	return res.Allowed && !res.Unavailable
}

// The surfaces that are not Web UI pages: calls a client draws controls for
// (RFC FK P3). Kept out of navSurfaces, whose rows a test holds equal to the
// UI's page list. Each is true only when its engine is on AND the caller
// would get past its route's gates, so a client can show a microphone or a
// read-aloud button without probing with a request that costs a ledger row.
const (
	surfaceSpeech        = "speech"
	surfaceTranscription = "transcription"
)

// withAudioSurfaces adds the audio routes to a whoami summary.
func (s *Server) withAudioSurfaces(ctx context.Context, eff whoamiEffective) whoamiEffective {
	eff.Surfaces[surfaceSpeech] = s.speechEnabled() && s.callerMayUse(ctx, audioSpeechPath)
	eff.Surfaces[surfaceTranscription] = s.transcriptionEnabled() && s.callerMayUse(ctx, audioTranscriptionsPath)
	return eff
}

// withGatedSurfaces hides the pages of a feature the operator has not turned
// on: the route would only answer feature_disabled.
func (s *Server) withGatedSurfaces(eff whoamiEffective) whoamiEffective {
	if s.tenantTelemetry == nil {
		eff.Surfaces["telemetry"] = false
	}
	return eff
}
