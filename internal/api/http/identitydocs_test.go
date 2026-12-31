package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	meminject "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// identityDocsFixture is the ontology fixture plus a config holder, since a
// Server with no config deliberately does nothing.
func identityDocsFixture(t *testing.T) (*Server, memInject) {
	t.Helper()
	s, mi := ontologyFixture(t)
	s.cfgHolder = config.NewHolder(&config.Config{})
	return s, mi
}

// docExistsAt reports whether a document is present at path in scope, WITHOUT
// provisioning it — a probe that provisioned would make every assertion below vacuous.
func (s *Server) docExistsAt(t *testing.T, mi memInject, scope, path string) bool {
	t.Helper()
	doc := &builtin.Document{Store: s.store, SqlMem: s.sqlMem}
	dctx := s.docToolCtx(context.Background(), mi)
	dctx = tools.UpdateRunPolicy(dctx, func(rp *tools.RunPolicy) {
		rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"tenant", "user"}}
	})
	dctx = tools.UpdateRunPolicy(dctx, func(rp *tools.RunPolicy) {
		rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{"tenant", "user"}}
	})
	req, _ := json.Marshal(map[string]any{"op": "get_document", "scope": scope, "path": path})
	res, _ := doc.Execute(dctx, req)
	return !res.IsError
}

// sqlScopes lists the SQL Memory scopes that exist, as scope/id.
func (s *Server) sqlScopes(t *testing.T) []string {
	t.Helper()
	keys, err := s.sqlMem.DocPlane().ListScopes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, k := range keys {
		out = append(out, k.Scope+"/"+k.ScopeID)
	}
	return out
}

// assertNoProfile fails if user has a profile document or any scope of its own.
func (s *Server) assertNoProfile(t *testing.T, mi memInject) {
	t.Helper()
	if s.docExistsAt(t, mi, "user", meminject.UserRootPath) {
		t.Errorf("a profile was written for %s/%s before its owner saved one", mi.Tenant, mi.UserID)
	}
	if slices.Contains(s.sqlScopes(t), "user/"+mi.UserID) {
		t.Errorf("a SQL Memory scope was created for %s/%s, who has saved nothing", mi.Tenant, mi.UserID)
	}
}

func TestProvisionTenantDoc_CreatesTheTenantDocOnce(t *testing.T) {
	s, mi := identityDocsFixture(t)
	s.ProvisionTenantDoc(context.Background(), mi.Tenant)
	if !s.docExistsAt(t, mi, "tenant", meminject.TenantRootPath) {
		t.Fatal("the tenant-root document was not provisioned")
	}
	first := s.readTenantRootMarkdown(context.Background(), mi)
	s.ProvisionTenantDoc(context.Background(), mi.Tenant)
	if second := s.readTenantRootMarkdown(context.Background(), mi); first != second || first == "" {
		t.Errorf("a second provision changed the document.\nfirst:  %q\nsecond: %q", first, second)
	}
	s.assertNoProfile(t, mi)
}

// A person is still offered the template to fill in, its Identity section
// included, and it declares nobody until edited.
func TestReadUserRoot_AnUnsavedProfileIsTheTemplate(t *testing.T) {
	s, mi := identityDocsFixture(t)
	md, saved := s.readUserRootMarkdown(context.Background(), mi)
	if saved || !strings.Contains(md, "## Identity") || !strings.Contains(md, meminject.SelfNameDirective) {
		t.Fatalf("saved = %v, md = %q; want the template, not saved", saved, md)
	}
	if names := meminject.ParseSelfNames(md); len(names) != 0 {
		t.Errorf("an unsaved profile already declares %v", names)
	}
	s.assertNoProfile(t, mi)
}

// A Server with no config must not provision, and must not panic reaching for one.
func TestProvisionTenantDoc_NoConfigDoesNothingAndDoesNotPanic(t *testing.T) {
	s, mi := ontologyFixture(t) // no cfgHolder
	s.ProvisionTenantDoc(context.Background(), mi.Tenant)
	if s.docExistsAt(t, mi, "tenant", meminject.TenantRootPath) {
		t.Error("a Server with no config provisioned a document")
	}
}

func TestProvisionDeclaredPrincipalDocs_ProvisionsEachTenantAtBoot(t *testing.T) {
	s, _ := identityDocsFixture(t)
	cfg := s.cfg()
	cfg.ResolvedPrincipals = []auth.DeclaredPrincipal{
		{Principal: auth.Principal{TenantID: "acme", Subject: "alice"}},
		{Principal: auth.Principal{TenantID: "acme", Subject: "bob"}},
		{Principal: auth.Principal{TenantID: "acme", Subject: "alice"}},
		{Principal: auth.Principal{TenantID: "other", Subject: "carol"}},
	}

	s.ProvisionDeclaredPrincipalDocs(context.Background())

	for _, want := range []memInject{
		{Tenant: "acme", UserID: "alice"},
		{Tenant: "acme", UserID: "bob"},
		{Tenant: "other", UserID: "carol"},
	} {
		s.assertNoProfile(t, want)
		if !s.docExistsAt(t, want, "tenant", meminject.TenantRootPath) {
			t.Errorf("no tenant-root document for tenant %s", want.Tenant)
		}
	}
}

// Only `create` establishes a principal. rotate and retire act on one that already
// exists, and retire in particular must not resurrect a document for a principal being
// taken away.
func TestIsTokenCreateOp_OnlyCreateEstablishesAPrincipal(t *testing.T) {
	for body, want := range map[string]bool{
		`{"op":"create","name":"n"}`: true,
		`{"op":"rotate","name":"n"}`: false,
		`{"op":"retire","name":"n"}`: false,
		`{"op":"get","name":"n"}`:    false,
		`{"op":"list"}`:              false,
		`not json`:                   false,
	} {
		if got := isTokenCreateOp(json.RawMessage(body)); got != want {
			t.Errorf("isTokenCreateOp(%s) = %v, want %v", body, got, want)
		}
	}
}

// The tenant is read off the RESPONSE, where it is resolved.
func TestCreatedTokenTenant_ReadsTheResolvedTenantFromTheResponse(t *testing.T) {
	if tenant, ok := createdTokenTenant(`{"tenant_id":"acme","subject":"tok-ci-runner","name":"ci-runner"}`); !ok || tenant != "acme" {
		t.Errorf("got (%q, %v)", tenant, ok)
	}
	// No tenant means nothing to provision against.
	if _, ok := createdTokenTenant(`{"subject":"alice"}`); ok {
		t.Error("a response with no tenant_id must not be provisioned against")
	}
	if _, ok := createdTokenTenant(`nonsense`); ok {
		t.Error("an unparseable response must not be provisioned against")
	}
}

// TestOperatorTokenDef_MintProvisionsTheTenantDoc: a real mint reaches the pieces
// above, and writes nothing for the user.
func TestOperatorTokenDef_MintProvisionsTheTenantDoc(t *testing.T) {
	s, _ := identityDocsFixture(t)
	s.SetOperatorTokenDefTool(&builtin.OperatorTokenDef{Store: s.store})

	mi := memInject{Tenant: "acme", UserID: "alice"}
	if s.docExistsAt(t, mi, "user", meminject.UserRootPath) {
		t.Fatal("fixture: nothing should exist yet")
	}

	req, _ := json.Marshal(map[string]any{
		"op": "create", "name": "alice-cli", "tenant_id": "acme", "subject": "alice",
		"scopes": []string{"runs:create"},
	})
	res, err := s.OperatorTokenDef(tokenAdminCtx(), req)
	if err != nil {
		t.Fatalf("OperatorTokenDef: %v", err)
	}
	if res.IsError {
		t.Fatalf("create failed: %s", res.Text)
	}

	s.assertNoProfile(t, mi)
	if !s.docExistsAt(t, mi, "tenant", meminject.TenantRootPath) {
		t.Error("minting a token did not provision the tenant-root document")
	}
}

// Retiring a principal must not provision anything. A document appearing as a token is
// taken away would be the opposite of the intent.
func TestOperatorTokenDef_RetireProvisionsNothing(t *testing.T) {
	s, _ := identityDocsFixture(t)
	s.SetOperatorTokenDefTool(&builtin.OperatorTokenDef{Store: s.store})

	mk, _ := json.Marshal(map[string]any{
		"op": "create", "name": "temp", "tenant_id": "acme", "subject": "bob",
		"scopes": []string{"runs:create"},
	})
	if res, err := s.OperatorTokenDef(tokenAdminCtx(), mk); err != nil || res.IsError {
		t.Fatalf("seed create: %v %s", err, res.Text)
	}
	// Provisioning for a DIFFERENT principal, so the retire below has a clean target.
	mi := memInject{Tenant: "acme", UserID: "carol"}
	rt, _ := json.Marshal(map[string]any{"op": "retire", "name": "temp", "tenant_id": "acme"})
	if res, err := s.OperatorTokenDef(tokenAdminCtx(), rt); err != nil {
		t.Fatalf("retire: %v (%s)", err, res.Text)
	}
	s.assertNoProfile(t, mi)
}

// adminCtx grants the operator-admin policy the mint tool requires, which the real HTTP
// route stamps after its bearer check.
func tokenAdminCtx() context.Context {
	return tools.WithOperatorTokenDefPolicy(context.Background(),
		tools.OperatorTokenDefPolicyValue{Admin: true})
}

// Creating a user or minting a user's token writes the tenant's document and nothing
// for the user: a scope per user who never edits a profile is what RFC JM §2 removes.
// Two of these paths write their row directly, so each is asked.
func TestProvisionTenantDoc_NoUserCreationPathWritesAProfile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		subject string
		run     func(t *testing.T, s *Server, subject string)
	}{
		{
			name:    "POST /v1/_users",
			subject: "created-user",
			run: func(t *testing.T, s *Server, subject string) {
				body, _ := json.Marshal(map[string]string{"subject": subject, "display_name": "Created"})
				req := identityDocsReq(http.MethodPost, "/v1/_users", string(body))
				rec := httptest.NewRecorder()
				s.handleCreateUser(rec, req)
				if rec.Code != http.StatusCreated {
					t.Fatalf("create user = %d: %s", rec.Code, rec.Body.String())
				}
			},
		},
		{
			name:    "POST /v1/_users/{subject}/tokens",
			subject: "minted-user",
			run: func(t *testing.T, s *Server, subject string) {
				// The user must exist for the mint route to accept it.
				body, _ := json.Marshal(map[string]string{"subject": subject})
				cr := identityDocsReq(http.MethodPost, "/v1/_users", string(body))
				crRec := httptest.NewRecorder()
				s.handleCreateUser(crRec, cr)
				if crRec.Code != http.StatusCreated {
					t.Fatalf("seed user = %d: %s", crRec.Code, crRec.Body.String())
				}
				req := identityDocsReq(http.MethodPost, "/v1/_users/"+subject+"/tokens", `{}`)
				req.SetPathValue("subject", subject)
				rec := httptest.NewRecorder()
				s.handleMintUserToken(rec, req)
				if rec.Code != http.StatusCreated {
					t.Fatalf("mint = %d: %s", rec.Code, rec.Body.String())
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := identityDocsFixture(t)
			tc.run(t, s, tc.subject)

			mi := memInject{Tenant: identityDocsTenant, UserID: tc.subject}
			s.assertNoProfile(t, mi)
			if !s.docExistsAt(t, mi, "tenant", meminject.TenantRootPath) {
				t.Errorf("%s did not provision the tenant's document", tc.name)
			}
		})
	}
}

// identityDocsTenant is the tenant the guard test's principal belongs to. A token row
// requires a non-empty tenant, so the request has to carry a real principal.
const identityDocsTenant = "acme"

// identityDocsReq builds a request stamped with an admin principal in identityDocsTenant —
// what authMiddleware would have put there in production.
func identityDocsReq(method, path, body string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	return req.WithContext(auth.WithPrincipal(req.Context(), auth.Principal{
		TenantID: identityDocsTenant,
		Subject:  "operator",
		Scopes:   []string{auth.ScopeAdmin},
	}))
}

// A single-purpose machine credential (a scrape, SCIM or user-management
// token) is no person: its mint provisions nothing.
func TestOperatorTokenDef_AMachineCredentialMintProvisionsNothing(t *testing.T) {
	for _, scope := range []string{auth.ScopeMetricsRead, auth.ScopeSCIMProvision, auth.ScopeAuthManage} {
		s, _ := identityDocsFixture(t)
		s.SetOperatorTokenDefTool(&builtin.OperatorTokenDef{Store: s.store})
		req, _ := json.Marshal(map[string]any{
			"op": "create", "name": "machine", "tenant_id": "acme", "subject": "machine",
			"scopes": []string{scope},
		})
		res, err := s.OperatorTokenDef(tokenAdminCtx(), req)
		if err != nil || res.IsError {
			t.Fatalf("%s create failed: %v %s", scope, err, res.Text)
		}
		if scopes := s.sqlScopes(t); len(scopes) != 0 {
			t.Errorf("a %s token's mint provisioned %v", scope, scopes)
		}
	}
}
