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

// A user id starting with "_" is one of the runtime's own names, so
// POST /v1/_users refuses it with 400 reserved_subject, as it refuses the
// workspace application's ids, and stores nothing. An inner "_" is ordinary.
func TestCreateUser_RefusesASubjectStartingWithUnderscore(t *testing.T) {
	f := newGateFixture(t)
	for _, subject := range []string{"_system", "_admin", "_operator", "_x"} {
		code, body := f.call(t, bAcmeOp, "POST", "/v1/_users", `{"subject":"`+subject+`"}`)
		if code != http.StatusBadRequest || body["code"] != "reserved_subject" {
			t.Errorf("create %q: %d %v, want 400 reserved_subject", subject, code, body)
		}
		if _, err := f.st.UserGet(context.Background(), "acme", subject); err == nil {
			t.Errorf("user %q was created", subject)
		}
	}
	if code, body := f.call(t, bAcmeOp, "POST", "/v1/_users", `{"subject":"a_b"}`); code != http.StatusCreated {
		t.Errorf("create a_b: %d %v, want 201", code, body)
	}
}

// A user stored with a "_" id before the rule keeps its record, but no new
// personal token is minted for it: the token would carry the reserved
// subject. An ordinary user is minted as before.
func TestMintUserToken_RefusesAStoredUnderscoreUser(t *testing.T) {
	f := newGateFixture(t)
	f.addUser(t, "acme", "_admin", "tenant")
	f.addUser(t, "acme", "bob", "tenant")
	code, body := f.call(t, bAcmeOp, "POST", "/v1/_users/_admin/tokens", `{}`)
	if code != http.StatusBadRequest || body["code"] != "reserved_subject" {
		t.Errorf("mint for _admin: %d %v, want 400 reserved_subject", code, body)
	}
	if rows, err := f.st.OperatorTokenDefListBySubject(context.Background(), "acme", "_admin"); err != nil || len(rows) != 0 {
		t.Errorf("tokens for _admin after the refusal: %d (%v), want none", len(rows), err)
	}
	if _, err := f.st.UserGet(context.Background(), "acme", "_admin"); err != nil {
		t.Errorf("the stored _admin user is gone: %v", err)
	}
	if code, body := f.call(t, bAcmeOp, "POST", "/v1/_users/bob/tokens", `{}`); code != http.StatusCreated {
		t.Errorf("mint for bob: %d %v, want 201", code, body)
	}
}
