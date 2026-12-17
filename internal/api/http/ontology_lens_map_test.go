package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	loomapi "github.com/denn-gubsky/loomcycle/api"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// RFC HU P6 — POST /v1/_ontology/lenses/refit: refit a lens's map of the documents
// now. The map itself is the Document's (builtin TestLensMap_Refit*); what is
// checked here is who may ask, the body and the refusals.

// lensRefitRoute drives the refit as the principal on ctx.
func (s *Server) lensRefitRoute(t *testing.T, ctx context.Context, target, body string) (int, map[string]any) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/_ontology/lenses/refit", s.handleOntologyLensRefit)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, target, strings.NewReader(body)).WithContext(ctx))
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// TestOpenAPISpec_PublishesTheLensRefitRoute — the route is in the published spec.
func TestOpenAPISpec_PublishesTheLensRefitRoute(t *testing.T) {
	var doc map[string]any
	if err := yaml.Unmarshal(loomapi.OpenAPISpecYAML, &doc); err != nil {
		t.Fatal(err)
	}
	if dig(doc, "paths", "/v1/_ontology/lenses/refit", "post") == nil {
		t.Error("api/openapi.yaml lacks POST /v1/_ontology/lenses/refit")
	}
}

// TestOntologyLensRefitRoute_MemberIsRefused — a refit rewrites the tenant's map, so it
// is the operator's: the gate refuses a member and admits the tenant operator, the
// route asks write document, and the connector refuses a member, an isolated user and
// a run-plane operator itself (the check the gRPC and MCP twins reach past the route's).
func TestOntologyLensRefitRoute_MemberIsRefused(t *testing.T) {
	gate, st := tokenAuthServer(t, "legacy")
	memberScopes, _ := auth.GrantableUserScopes("tenant")
	seedToken(t, st, "lct_member", "acme", "bob", memberScopes, time.Time{})
	seedToken(t, st, "lct_operator", "acme", "ops", []string{auth.ScopeTenant}, time.Time{})
	const path = "/v1/_ontology/lenses/refit"
	if reached, code := runMW(t, gate, http.MethodPost, path, "lct_member"); reached || code != http.StatusForbidden {
		t.Errorf("a member = %d reached=%v, want 403", code, reached)
	}
	if reached, code := runMW(t, gate, http.MethodPost, path, "lct_operator"); !reached || code == http.StatusForbidden {
		t.Errorf("the tenant operator = %d reached=%v, want admitted", code, reached)
	}
	if sf, ok := authz.HTTPSurface(http.MethodPost, path); !ok || sf.Action != "write" || sf.Type != "document" {
		t.Errorf("the route asks %+v (governed %v), want write document", sf, ok)
	}

	s, mi := ontologyFixture(t)
	installPlanOntology(t, s, mi)
	for what, p := range map[string]auth.Principal{
		"a member":             {TenantID: mi.Tenant, Subject: "m", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}},
		"an isolated user":     {TenantID: mi.Tenant, Subject: "u", Scopes: []string{auth.ScopeUser}},
		"a run-plane operator": {TenantID: mi.Tenant, Subject: "o", Scopes: []string{auth.ScopeTenant}, Restrictions: auth.Restrictions{Agents: []string{"judge"}}},
	} {
		ctx := auth.WithPrincipal(context.Background(), p)
		if code, out := s.lensRefitRoute(t, ctx, path, `{"lens":"raw"}`); code != http.StatusForbidden || out["code"] != "forbidden" {
			t.Errorf("%s's refit: %d %v, want 403 forbidden", what, code, out)
		}
	}
}

// TestOntologyLensRefitRoute_AnswersAndRefusals — an undeclared lens is 409
// lens_unavailable; the built-in raw lens with the 3D map off answers 200 skipped
// with a note; a body without a lens, or a malformed one, is 400 invalid_body.
func TestOntologyLensRefitRoute_AnswersAndRefusals(t *testing.T) {
	s, mi := ontologyFixture(t)
	installPlanOntology(t, s, mi)
	op := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: mi.Tenant, Subject: "o", Scopes: []string{auth.ScopeTenant}})
	const path = "/v1/_ontology/lenses/refit"

	if code, out := s.lensRefitRoute(t, op, path, `{"lens":"nosuch"}`); code != http.StatusConflict || out["code"] != "lens_unavailable" {
		t.Errorf("an undeclared lens = %d %v, want 409 lens_unavailable", code, out)
	}
	code, out := s.lensRefitRoute(t, op, path, `{"lens":"raw"}`)
	if note, _ := out["note"].(string); code != http.StatusOK || out["status"] != "skipped" || out["tenant"] != mi.Tenant ||
		out["lens"] != "raw" || !strings.Contains(note, "off") {
		t.Errorf("raw with the map off = %d %v, want 200 skipped with a note", code, out)
	}
	for _, body := range []string{"", "{}", `{"lens":""}`, `{"lens":7}`, `{"lens":"raw","x":1}`} {
		if code, out := s.lensRefitRoute(t, op, path, body); code != http.StatusBadRequest || out["code"] != "invalid_body" {
			t.Errorf("body %q = %d %v, want 400 invalid_body", body, code, out)
		}
	}
}
