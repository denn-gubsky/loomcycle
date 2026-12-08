package grpc

import (
	"context"
	"encoding/json"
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

// RFC GM P1.5 PR7 — the gRPC twin of POST /v1/_ontology/schemes/move.

// Who may call it: an admin and a tenant operator, as on HTTP. A move rewrites where
// the tenant's vocabulary lives, so a member, an isolated user and a token held to
// the run plane are refused at the scope gate.
func TestMoveOntologySchemeRPC_IsOperatorOnly(t *testing.T) {
	as := func(scopes []string, r auth.Restrictions) context.Context {
		return auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "s", Scopes: scopes, Restrictions: r})
	}
	method := grpcMethodPrefix + "MoveOntologyScheme"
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

// The RPC hands the tenant, scheme, direction, document and fingerprint to the
// connector and renders every field of the report; a refusal carries HTTP's code as
// its ErrorInfo reason. plan_required and plan_stale carry both what HTTP's 409 body
// carries beside the code — the current fingerprint and the current plan (HTTP's
// JSON) — so a client can retry; scheme_move_refused passes its message through;
// invalid_request is INVALID_ARGUMENT; the plan's own refusals map as PlanOntology's;
// an internal failure hides its text.
func TestMoveOntologySchemeRPC_DelegatesToTheConnector(t *testing.T) {
	rep := connector.OntologySchemeMoveReport{
		Scheme: connector.OntologyPlanEntry{ChunkID: "s1", Name: "Topics", Section: "schemes", Kind: "scheme"},
		To:     "document", FromDocument: "d-onto", ToDocument: "d-new", DocumentCreated: true,
		Concepts: 4, Chunks: 6, ContentVersionBefore: "aaaa", ContentVersion: "bbbb", Release: 7,
		Notes: []string{"n"}, Warnings: []string{"w"},
	}
	mc := &mockConnector{moveRes: connector.MoveOntologySchemeResult{Tenant: "acme", Move: rep}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	res, err := client.MoveOntologyScheme(context.Background(), &loomcyclepb.MoveOntologySchemeRequest{
		Tenant: "globex", Scheme: "Topics", To: "document", DocumentId: "d-new", PlanFingerprint: "fp"})
	if err != nil {
		t.Fatalf("MoveOntologyScheme: %v", err)
	}
	if want := (connector.MoveOntologySchemeRequest{Tenant: "globex", Scheme: "Topics", To: "document", DocumentID: "d-new", PlanFingerprint: "fp"}); mc.moveReq != want {
		t.Errorf("asked the connector %+v, want %+v", mc.moveReq, want)
	}
	m := res.GetMove()
	e := m.GetScheme()
	got := connector.OntologySchemeMoveReport{
		Scheme: connector.OntologyPlanEntry{ChunkID: e.GetChunkId(), Name: e.GetName(), Section: e.GetSection(), Kind: e.GetKind()},
		To:     m.GetTo(), FromDocument: m.GetFromDocument(), ToDocument: m.GetToDocument(), DocumentCreated: m.GetDocumentCreated(),
		Concepts: int(m.GetConcepts()), Chunks: int(m.GetChunks()), ContentVersionBefore: m.GetContentVersionBefore(),
		ContentVersion: m.GetContentVersion(), Release: m.GetRelease(), Notes: m.GetNotes(), Warnings: m.GetWarnings(),
	}
	if res.GetTenant() != "acme" || !reflect.DeepEqual(got, rep) {
		t.Errorf("report = %+v\nwant %+v", got, rep)
	}

	plan := connector.PlanOntologyResult{Tenant: "acme", Fingerprint: "fp-now", ContentVersion: "bbbb",
		Changes: []connector.OntologyPlannedChange{{Op: "move_scheme", Entry: connector.OntologyPlanEntry{ChunkID: "s1", Name: "Topics"}, Risk: "none"}}}
	planJSON, _ := json.Marshal(plan)
	for _, tc := range []struct {
		err    error
		code   codes.Code
		reason string
		msg    string
		meta   map[string]string
	}{
		{&connector.OntologySchemeMoveRefusal{Code: "plan_required", Message: "m", Plan: &plan}, codes.FailedPrecondition, "plan_required", "m",
			map[string]string{"fingerprint": "fp-now", "plan": string(planJSON)}},
		{&connector.OntologySchemeMoveRefusal{Code: "plan_stale", Message: "m", Plan: &plan}, codes.FailedPrecondition, "plan_stale", "m",
			map[string]string{"fingerprint": "fp-now", "plan": string(planJSON)}},
		{&connector.OntologySchemeMoveRefusal{Code: "scheme_move_refused", Message: "the scheme is retired"}, codes.FailedPrecondition, "scheme_move_refused", "the scheme is retired", nil},
		{&connector.OntologySchemeMoveRefusal{Code: "invalid_request", Message: "to must be document or inline"}, codes.InvalidArgument, "invalid_request", "to must be document or inline", nil},
		{connector.WithMessage(connector.ErrOntologyPlanForbidden, "for an operator"), codes.PermissionDenied, "forbidden", "", nil},
		{connector.WithMessage(connector.ErrOntologyPlanNotFound, "no scheme Topics"), codes.NotFound, "entry_not_found", "", nil},
		{connector.WithMessage(connector.ErrOntologyPlanUnavailable, "no SQL Memory"), codes.Unavailable, "unavailable", "", nil},
		{errors.New("open /var/lib/secret.db: denied"), codes.Internal, "ontology_write_failed", "", nil},
	} {
		mc.moveErr = tc.err
		// A refusal answers a partly filled result; the RPC must not render it.
		mc.moveRes = connector.MoveOntologySchemeResult{Tenant: "acme", Move: connector.OntologySchemeMoveReport{To: "document"}}
		res, err := client.MoveOntologyScheme(context.Background(), &loomcyclepb.MoveOntologySchemeRequest{Scheme: "Topics", To: "document"})
		if res != nil {
			t.Errorf("%v: a refused move answered %+v", tc.err, res)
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
