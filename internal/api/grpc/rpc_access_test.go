package grpc

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/auth"
)

// Who passes the scope gate of a tenant RPC, as on its HTTP route: always an
// admin and a tenant operator; a member only where the route is on the member
// path; never an isolated user, nor a token limited to certain agents whatever
// its scopes. CredentialDef, the one an isolated user reaches, has its own test.
func TestEnforceScope_WhoReachesATenantRPC(t *testing.T) {
	const operatorsOnly, membersToo = false, true
	restricted := operatorP
	restricted.Restrictions = auth.Restrictions{Agents: []string{"judge"}}

	for _, tc := range []struct {
		rpc     string
		members bool
	}{
		// Each of these rewrites what the whole tenant reads (its vocabulary,
		// its people, its retention), so the routes are carved out of the
		// member path.
		{"AcceptOntologyChange", operatorsOnly},
		{"ApplyOntologyRollback", operatorsOnly},
		{"BindSubjectPrincipal", operatorsOnly},
		{"CreateOntologySchemeDocument", operatorsOnly},
		{"MergeSubjects", operatorsOnly},
		{"MoveOntologyScheme", operatorsOnly},
		{"OntologyPlacements", operatorsOnly},
		{"PlanOntology", operatorsOnly},
		{"RefitLensMap", operatorsOnly},
		{"RetentionOverride", operatorsOnly},
		// The job rewrites stored rows in every scope of the tenant.
		{"GetOntologyJob", operatorsOnly},
		{"ResumeOntologyJob", operatorsOnly},
		// A release keeps the ontology's text after an edit or an erasure
		// removed it.
		{"ListOntologyReleases", operatorsOnly},
		{"DiffOntologyReleases", operatorsOnly},
		// Decrypting with the tenant's keys reads what the tenant sealed.
		{"Crypto", operatorsOnly},

		{"OntologySchemeTree", membersToo},
		// The connector then asks the member's `review` grant.
		{"ListReviewQueue", membersToo},
		{"RuleStatements", membersToo},
		{"RevertRuling", membersToo},
		{"ListRulings", membersToo},
		{"ApplyReviewPolicy", membersToo},
	} {
		t.Run(tc.rpc, func(t *testing.T) {
			if got := requiredScopeForRPC(grpcMethodPrefix + tc.rpc); got != auth.ScopeTenant {
				t.Errorf("required scope = %q, want %q", got, auth.ScopeTenant)
			}
			for _, who := range []struct {
				name string
				p    auth.Principal
				want bool
			}{
				{"an admin", adminP, true},
				{"a tenant operator", operatorP, true},
				{"a member", memberP, tc.members},
				{"an isolated user", isolatedP, false},
				{"a restricted token", restricted, false},
			} {
				want := codes.OK
				if !who.want {
					want = codes.PermissionDenied
				}
				if err := enforceScope(as(who.p), grpcMethodPrefix+tc.rpc); status.Code(err) != want {
					t.Errorf("%s: %v, want %s", who.name, err, want)
				}
			}
		})
	}
}

// An RPC nobody mapped needs substrate:admin. These were each added as the
// twin of a narrower route, and the default would have locked its callers out.
func TestRequiredScopeForRPC_ATwinAsksItsRoutesScopeNotTheAdminDefault(t *testing.T) {
	for rpc, want := range map[string]string{
		"GetRun":              auth.ScopeRunsRead,
		"ListChildRuns":       auth.ScopeRunsRead,
		"ListWalkRuns":        auth.ScopeRunsRead,
		"ListWalkSteps":       auth.ScopeRunsRead,
		"CreateConfiguredRun": auth.ScopeRunsCreate,
		"UpdateConfiguredRun": auth.ScopeRunsCreate,
		"StartConfiguredRun":  auth.ScopeRunsCreate,
		"DeleteConfiguredRun": auth.ScopeRunsCreate,
		"HookDef":             auth.ScopeTenant,
		"ListTeamChannels":    auth.ScopeTenant,
		"PeekTeamChannel":     auth.ScopeTenant,
		"ReleaseTeamChannel":  auth.ScopeTenant,
	} {
		if got := requiredScopeForRPC(grpcMethodPrefix + rpc); got != want {
			t.Errorf("%s scope = %q, want %q", rpc, got, want)
		}
	}
}

// A credential made for one job outside this service reaches no RPC at all,
// the ones any authenticated principal may call included.
func TestEnforceScope_ASingleJobCredentialReachesNoRPC(t *testing.T) {
	for _, tc := range []struct {
		job string
		p   auth.Principal
	}{
		{"HTTP user management (RFC FA D16)", auth.Principal{TenantID: "acme", Subject: "site", Scopes: []string{auth.ScopeAuthManage}}},
		{"GET /metrics", auth.Principal{TenantID: "acme", Subject: "prometheus", Scopes: []string{auth.ScopeMetricsRead}}},
		{"/scim/v2 (RFC FA P6)", auth.Principal{TenantID: "acme", Subject: "idp", Scopes: []string{auth.ScopeSCIMProvision}}},
		{"attaching a worker (RFC GW Q2)", auth.Principal{TenantID: "acme", Subject: "worker-1", Scopes: []string{auth.ScopeWorkersAttach}}},
		{"attaching a shared worker", auth.Principal{TenantID: "ops", Subject: "pool", Scopes: []string{auth.ScopeWorkersAttach}, Restrictions: auth.Restrictions{WorkerShared: true}}},
	} {
		t.Run(tc.job, func(t *testing.T) {
			ctx := auth.WithPrincipal(context.Background(), tc.p)
			for _, rpc := range serviceRPCs() {
				if err := enforceScope(ctx, grpcMethodPrefix+rpc); status.Code(err) != codes.PermissionDenied {
					t.Errorf("%s: %v, want PermissionDenied", rpc, err)
				}
			}
		})
	}
}
