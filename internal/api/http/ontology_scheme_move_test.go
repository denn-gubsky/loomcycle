package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	meminject "github.com/denn-gubsky/loomcycle/internal/memory"
)

// RFC GM P1.5 PR7 — moving a scheme's concepts between documents over HTTP.

const schemeMoveOntologyMD = "# Tenant Ontology\n\n" +
	"## Classes\n@section classes\n\n### Provision\n\n" +
	"## Schemes\n@section schemes\n\n### topics\nSubjects we track.\n\n#### Risk\n\n##### Market risk\n"

func (s *Server) postSchemeMove(t *testing.T, ctx context.Context, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/_ontology/schemes/move", strings.NewReader(body)).WithContext(ctx)
	rec := httptest.NewRecorder()
	s.handleOntologySchemeMove(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// TestOntologySchemeMoveRoute_OperatorMovesWithThePlansFingerprint — the route is the
// operator's: the gate refuses a member and admits the tenant operator, asking write
// document, and the handler refuses a member itself. Without a fingerprint the answer is
// 409 plan_required carrying the plan; with it the scheme moves into a new document and
// back, every concept keeping its chunk id; a move the scheme is already in is 409
// scheme_move_refused, a bad direction 422 and an unknown key 400.
func TestOntologySchemeMoveRoute_OperatorMovesWithThePlansFingerprint(t *testing.T) {
	gate, st := tokenAuthServer(t, "legacy")
	memberScopes, _ := auth.GrantableUserScopes("tenant")
	seedToken(t, st, "lct_member", "acme", "bob", memberScopes, time.Time{})
	seedToken(t, st, "lct_operator", "acme", "ops", []string{auth.ScopeTenant}, time.Time{})
	if reached, code := runMW(t, gate, http.MethodPost, "/v1/_ontology/schemes/move", "lct_member"); reached || code != http.StatusForbidden {
		t.Errorf("a member on POST /v1/_ontology/schemes/move = %d reached=%v, want 403", code, reached)
	}
	if reached, code := runMW(t, gate, http.MethodPost, "/v1/_ontology/schemes/move", "lct_operator"); !reached || code == http.StatusForbidden {
		t.Errorf("the tenant operator on POST /v1/_ontology/schemes/move = %d reached=%v, want admitted", code, reached)
	}
	if sf, ok := authz.HTTPSurface(http.MethodPost, "/v1/_ontology/schemes/move"); !ok || sf.Action != "write" || sf.Type != "document" {
		t.Errorf("POST /v1/_ontology/schemes/move asks %+v (governed %v), want write document", sf, ok)
	}

	s, mi := ontologyFixture(t)
	doc, dctx := s.ontologyDocument(), s.ontologyDocCtx(context.Background(), mi)
	call := func(v map[string]any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(v)
		res, err := doc.Execute(dctx, b)
		if err != nil || res.IsError {
			t.Fatalf("%v: %v %s", v["op"], err, res.Text)
		}
		var out map[string]any
		_ = json.Unmarshal([]byte(res.Text), &out)
		return out
	}
	out := call(map[string]any{"op": "import_md", "scope": "tenant", "markdown": schemeMoveOntologyMD})
	call(map[string]any{"op": "set_path", "scope": "tenant", "id": out["document_id"], "path": meminject.OntologyPath})
	root := out["root_chunk_id"].(string)
	call(map[string]any{"op": "update_chunk", "scope": "tenant", "id": root, "status": meminject.OntologyConfirmedStatus,
		"revision": call(map[string]any{"op": "get_chunk", "scope": "tenant", "id": root})["revision"]})
	concepts := func() string {
		t.Helper()
		page, err := doc.TenantSchemeConceptsPage(dctx, "topics", "", 500)
		if err != nil {
			t.Fatalf("concepts: %v", err)
		}
		b, _ := json.Marshal(page.Concepts)
		return string(b)
	}
	before := concepts()

	member := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: mi.Tenant, Subject: "m", Scopes: []string{auth.ScopeRunsCreate}})
	if code, out := s.postSchemeMove(t, member, `{"scheme":"topics","to":"document"}`); code != http.StatusForbidden {
		t.Errorf("a member's move = %d %v, want 403", code, out)
	}
	op := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: mi.Tenant, Subject: "o", Scopes: []string{auth.ScopeTenant}})
	code, refused := s.postSchemeMove(t, op, `{"scheme":"topics","to":"document"}`)
	plan, _ := refused["plan"].(map[string]any)
	fp, _ := refused["fingerprint"].(string)
	if code != http.StatusConflict || refused["code"] != "plan_required" || fp == "" || plan == nil || plan["fingerprint"] != fp {
		t.Fatalf("a move without a fingerprint = %d %v, want 409 plan_required with the plan", code, refused)
	}
	code, moved := s.postSchemeMove(t, op, `{"scheme":"topics","to":"document","fingerprint":"`+fp+`"}`)
	mv, _ := moved["move"].(map[string]any)
	if code != http.StatusOK || mv == nil || mv["document_created"] != true || mv["chunks"] != float64(2) || mv["to_document"] == "" {
		t.Fatalf("the move = %d %v", code, moved)
	}
	if got := concepts(); got != before {
		t.Errorf("concepts after the move = %s, want %s", got, before)
	}

	code, again := s.postSchemeMove(t, op, `{"scheme":"topics","to":"document","fingerprint":"`+fp+`"}`)
	if code != http.StatusConflict || again["code"] != "scheme_move_refused" {
		t.Errorf("a move the scheme is already in = %d %v, want 409 scheme_move_refused", code, again)
	}
	if code, bad := s.postSchemeMove(t, op, `{"scheme":"topics","to":"sideways"}`); code != http.StatusUnprocessableEntity || bad["code"] != "invalid_request" {
		t.Errorf("to sideways = %d %v, want 422 invalid_request", code, bad)
	}
	if code, bad := s.postSchemeMove(t, op, `{"scheme":"topics","to":"inline","extra":1}`); code != http.StatusBadRequest {
		t.Errorf("an unknown key = %d %v, want 400", code, bad)
	}
	if code, bad := s.postSchemeMove(t, op, `{"scheme":"nonesuch","to":"inline"}`); code != http.StatusNotFound {
		t.Errorf("an unknown scheme = %d %v, want 404", code, bad)
	}

	_, refused = s.postSchemeMove(t, op, `{"scheme":"topics","to":"inline"}`)
	fp, _ = refused["fingerprint"].(string)
	if code, back := s.postSchemeMove(t, op, `{"scheme":"topics","to":"inline","fingerprint":"`+fp+`"}`); code != http.StatusOK {
		t.Fatalf("the move back = %d %v", code, back)
	}
	if got := concepts(); got != before {
		t.Errorf("concepts after the move back = %s, want %s", got, before)
	}
}
