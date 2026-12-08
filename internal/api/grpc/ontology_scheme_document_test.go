package grpc

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// RFC GM P1.5 — the gRPC twin of POST /v1/_ontology/schemes/document. Tenant
// confinement lives in the connector method (internal/api/http,
// TestCreateOntologySchemeDocument_TenantOperatorCannotTargetAnotherTenant).

// Who may call it: an admin and a tenant operator, as on HTTP. A member, an isolated
// user and a token held to the run plane are refused at the scope gate.
func TestCreateOntologySchemeDocumentRPC_IsOperatorOnly(t *testing.T) {
	as := func(scopes []string, r auth.Restrictions) context.Context {
		return auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "s", Scopes: scopes, Restrictions: r})
	}
	method := grpcMethodPrefix + "CreateOntologySchemeDocument"
	if got := requiredScopeForRPC(method); got != auth.ScopeTenant {
		t.Errorf("required scope = %q, want %q", got, auth.ScopeTenant)
	}
	for what, tc := range map[string]struct {
		ctx  context.Context
		want bool
	}{
		"an admin":           {as([]string{auth.ScopeAdmin}, auth.Restrictions{}), true},
		"a tenant operator":  {as([]string{auth.ScopeTenant}, auth.Restrictions{}), true},
		"a member":           {as([]string{auth.ScopeRunsCreate, auth.ScopeRunsRead}, auth.Restrictions{}), false},
		"an isolated user":   {as([]string{auth.ScopeUser}, auth.Restrictions{}), false},
		"a restricted token": {as([]string{auth.ScopeTenant}, auth.Restrictions{Agents: []string{"judge"}}), false},
	} {
		if err := enforceScope(tc.ctx, method); (err == nil) != tc.want {
			t.Errorf("%s: enforceScope = %v, want allowed=%v", what, err, tc.want)
		}
	}
}

// The RPC hands the tenant, scheme, title, path and fingerprint to the connector and
// renders every field of the answer; a refusal carries HTTP's code as its ErrorInfo
// reason, with the current fingerprint on plan_required and plan_stale; an internal
// failure hides its text.
func TestCreateOntologySchemeDocumentRPC_DelegatesToTheConnector(t *testing.T) {
	want := connector.CreateOntologySchemeDocumentResult{Tenant: "acme", Scheme: "topics", DocumentID: "d-new",
		Path: "/ontology-schemes/topics", ContentVersion: "bbbb"}
	mc := &mockConnector{schemeDocRes: want}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	res, err := client.CreateOntologySchemeDocument(context.Background(), &loomcyclepb.CreateOntologySchemeDocumentRequest{
		Tenant: "globex", Scheme: "topics", Title: "Topics", Path: "/t", PlanFingerprint: "fp"})
	if err != nil {
		t.Fatalf("CreateOntologySchemeDocument: %v", err)
	}
	if w := (connector.CreateOntologySchemeDocumentRequest{Tenant: "globex", Scheme: "topics", Title: "Topics", Path: "/t", PlanFingerprint: "fp"}); mc.schemeDocReq != w {
		t.Errorf("asked the connector %+v, want %+v", mc.schemeDocReq, w)
	}
	got := connector.CreateOntologySchemeDocumentResult{Tenant: res.GetTenant(), Scheme: res.GetScheme(),
		DocumentID: res.GetDocumentId(), Path: res.GetPath(), ContentVersion: res.GetContentVersion()}
	if got != want {
		t.Errorf("answer = %+v, want %+v", got, want)
	}

	for _, tc := range []struct {
		err    error
		code   codes.Code
		reason string
		msg    string
		meta   map[string]string
	}{
		{&connector.OntologySchemeDocumentRefusal{Code: "plan_required", Message: "m", Fingerprint: "fp-now"}, codes.FailedPrecondition, "plan_required", "m",
			map[string]string{"fingerprint": "fp-now"}},
		{&connector.OntologySchemeDocumentRefusal{Code: "plan_stale", Message: "m", Fingerprint: "fp-now"}, codes.FailedPrecondition, "plan_stale", "m",
			map[string]string{"fingerprint": "fp-now"}},
		{&connector.OntologySchemeDocumentRefusal{Code: "scheme_retired", Message: "retired"}, codes.FailedPrecondition, "scheme_retired", "retired", nil},
		{&connector.OntologySchemeDocumentRefusal{Code: "scheme_has_document", Message: "m"}, codes.FailedPrecondition, "scheme_has_document", "m", nil},
		{&connector.OntologySchemeDocumentRefusal{Code: "scheme_not_empty", Message: "m"}, codes.FailedPrecondition, "scheme_not_empty", "m", nil},
		{&connector.OntologySchemeDocumentRefusal{Code: "entry_locked", Message: "m"}, codes.FailedPrecondition, "entry_locked", "m", nil},
		{&connector.OntologySchemeDocumentRefusal{Code: "entry_write_refused", Message: "m"}, codes.FailedPrecondition, "entry_write_refused", "m", nil},
		{&connector.OntologySchemeDocumentRefusal{Code: "scheme_not_found", Message: "no scheme nope"}, codes.NotFound, "scheme_not_found", "no scheme nope", nil},
		{&connector.OntologySchemeDocumentRefusal{Code: "invalid_body", Message: "scheme is required"}, codes.InvalidArgument, "invalid_body", "scheme is required", nil},
		{&connector.OntologySchemeDocumentRefusal{Code: "document_refused", Message: "bad path"}, codes.InvalidArgument, "document_refused", "bad path", nil},
		{&connector.OntologySchemeDocumentRefusal{Code: "forbidden", Message: "m"}, codes.PermissionDenied, "forbidden", "m", nil},
		{&connector.OntologySchemeDocumentRefusal{Code: "ontology_unavailable", Message: "m"}, codes.Unavailable, "ontology_unavailable", "m", nil},
		{errors.New("open /var/lib/secret.db: denied"), codes.Internal, "ontology_write_failed", "", nil},
	} {
		mc.schemeDocErr = tc.err
		mc.schemeDocRes = connector.CreateOntologySchemeDocumentResult{Tenant: "acme", Scheme: "topics"}
		res, err := client.CreateOntologySchemeDocument(context.Background(), &loomcyclepb.CreateOntologySchemeDocumentRequest{Scheme: "topics"})
		if res != nil {
			t.Errorf("%v: a refused call answered %+v", tc.err, res)
		}
		code, info := errorInfoOf(err)
		if code != tc.code || info == nil || info.GetReason() != tc.reason || !reflect.DeepEqual(info.GetMetadata(), tc.meta) {
			t.Errorf("%v: %s %+v, want %s %s %v", tc.err, code, info, tc.code, tc.reason, tc.meta)
		}
		if tc.msg != "" && status.Convert(err).Message() != tc.msg {
			t.Errorf("%v: message %q, want %q", tc.err, status.Convert(err).Message(), tc.msg)
		}
		if strings.Contains(status.Convert(err).Message(), "/var/lib") {
			t.Errorf("an internal failure's text reached the caller: %s", status.Convert(err).Message())
		}
	}
}
