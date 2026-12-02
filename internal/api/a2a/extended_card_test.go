package a2a

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
)

// The extended card is bound to the caller (finding B13): served only to an
// operator of the card's own tenant (substrate:tenant) or to an admin, who
// may read any tenant's. The card's tenant comes from the host label; the
// caller's from its credential.

func tenantOperator(tenant string) auth.Principal {
	return auth.Principal{TenantID: tenant, Subject: "op", Scopes: []string{auth.ScopeTenant}}
}

func tenantMember(tenant string) auth.Principal {
	return auth.Principal{TenantID: tenant, Subject: "member", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}}
}

func adminPrincipal(tenant string) auth.Principal {
	return auth.Principal{TenantID: tenant, Subject: "root", Scopes: []string{auth.ScopeAdmin}}
}

// stampPrincipal stands in for the HTTP authMiddleware the server passes
// Mount: it authenticates the request as p.
func stampPrincipal(p auth.Principal) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
		})
	}
}

func TestExtendedCardRoute_ServedOnlyToOwnTenantOperatorOrAdmin(t *testing.T) {
	cases := []struct {
		name   string
		caller auth.Principal
		host   string
		want   int
	}{
		{"own tenant operator", tenantOperator("acme"), "tenant-acme.agents.example", http.StatusOK},
		{"other tenant operator", tenantOperator("acme"), "tenant-globex.agents.example", http.StatusNotFound},
		{"other tenant member", tenantMember("acme"), "tenant-globex.agents.example", http.StatusNotFound},
		{"own tenant member without substrate:tenant", tenantMember("acme"), "tenant-acme.agents.example", http.StatusNotFound},
		{"tenant operator on the bare host", tenantOperator("acme"), "agents.example", http.StatusNotFound},
		{"admin on another tenant", adminPrincipal("default"), "tenant-globex.agents.example", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t, "host", "https://agents.example")
			mux := http.NewServeMux()
			srv.Mount(mux, stampPrincipal(tc.caller))
			req := httptest.NewRequest(http.MethodGet, "/.well-known/agent-card.json/extended", nil)
			req.Host = tc.host
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

// The ?extended=true query form sits on the public base-card route, so it
// authenticates through the A2A frontier Authenticator. A refused caller gets
// the base card (200), so the decision is asserted on the gate directly.
func TestExtendedCardQuery_GrantedOnlyToOwnTenantOperatorOrAdmin(t *testing.T) {
	peerAs := func(p *auth.Principal) Authenticator {
		return func(context.Context, http.Header) (Peer, bool) {
			if p == nil {
				return Peer{}, false
			}
			return Peer{Name: p.Subject, Tenant: p.TenantID, Principal: p}, true
		}
	}
	op, member, admin := tenantOperator("acme"), tenantMember("acme"), adminPrincipal("default")
	cases := []struct {
		name   string
		auth   Authenticator
		tenant string
		want   bool
	}{
		{"own tenant operator", peerAs(&op), "acme", true},
		{"other tenant operator", peerAs(&op), "globex", false},
		{"other tenant member", peerAs(&member), "globex", false},
		{"own tenant member without substrate:tenant", peerAs(&member), "acme", false},
		{"admin on another tenant", peerAs(&admin), "globex", true},
		{"unauthenticated", peerAs(nil), "acme", false},
		// Open mode: the frontier authenticates everyone without a
		// credential, as the HTTP plane does.
		{"open mode", func(context.Context, http.Header) (Peer, bool) { return Peer{Name: "anonymous"}, true }, "acme", true},
		{"no authenticator", nil, "acme", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t, "host", "https://agents.example")
			srv.deps.Auth = tc.auth
			req := httptest.NewRequest(http.MethodGet, "/.well-known/agent-card.json?extended=true", nil)
			if got := srv.mayReadExtendedCard(req, tc.tenant); got != tc.want {
				t.Fatalf("mayReadExtendedCard = %v, want %v", got, tc.want)
			}
		})
	}
}

// A refused ?extended=true is the base card, unchanged: 200, never an error.
func TestExtendedCardQuery_RefusedCallerGetsBaseCard(t *testing.T) {
	srv := newTestServer(t, "host", "https://agents.example")
	member := tenantMember("acme")
	srv.deps.Auth = func(context.Context, http.Header) (Peer, bool) {
		return Peer{Name: member.Subject, Tenant: member.TenantID, Principal: &member}, true
	}
	rec, card := fetchCard(t, mountedHandler(srv), "/.well-known/agent-card.json?extended=true", "tenant-globex.agents.example")
	if rec.Code != http.StatusOK || card == nil {
		t.Fatalf("status = %d, want the base card (body=%s)", rec.Code, rec.Body.String())
	}
}
