package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// POST /v1/_operatortokendef (the route the Web UI and the CLI mint through)
// refuses a subject starting with "_", the prefix reserved for the runtime's
// own names, as it refuses any other invalid subject: 422 tool_refused, and
// nothing stored.
func TestOperatorTokenDefRoute_RefusesASubjectStartingWithUnderscore(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	hasher, err := s.cfg().Env.TokenHasher()
	if err != nil {
		t.Fatal(err)
	}
	s.SetOperatorTokenDefTool(&builtin.OperatorTokenDef{Store: st, Hasher: hasher, Audit: audit.NopSink{}})
	body := `{"op":"create","name":"sys","tenant_id":"acme","subject":"_system","scopes":["runs:create"]}`
	r := httptest.NewRequest(http.MethodPost, "/v1/_operatortokendef", strings.NewReader(body))
	r = r.WithContext(auth.WithPrincipal(authz.WithMode(r.Context(), authz.ModeCompat),
		auth.Principal{Subject: "_admin", Legacy: true, Scopes: []string{auth.ScopeAdmin}}))
	rr := httptest.NewRecorder()
	s.handleSubstrateOperatorTokenDef(rr, r)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d %s, want 422", rr.Code, rr.Body.String())
	}
	var env struct{ Code, Error string }
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env.Code != "tool_refused" || !strings.Contains(env.Error, "reserved") {
		t.Errorf("body = %+v, want tool_refused naming the subject reserved", env)
	}
	if _, err := st.OperatorTokenDefGetCurrentByName(context.Background(), "sys"); err == nil {
		t.Error("a token was stored although the mint was refused")
	}
}

// A token minted before subjects starting with "_" were refused keeps
// working: the refusal is at mint, never at sign-in, so no deployment is
// locked out by the upgrade.
func TestResolvePrincipal_AStoredUnderscoreSubjectStillAuthenticates(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	seedToken(t, st, "lct_old_sys", "acme", "_system", []string{auth.ScopeRunsCreate}, time.Time{})
	p, ok := s.resolvePrincipal(context.Background(), "lct_old_sys")
	if !ok {
		t.Fatal("a stored token with subject _system no longer authenticates")
	}
	if p.Subject != "_system" || p.TenantID != "acme" || p.Legacy {
		t.Errorf("principal = %+v, want the stored token's own identity", p)
	}
}
