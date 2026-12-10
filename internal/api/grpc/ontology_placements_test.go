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
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// RFC HU P3 — the gRPC twin of POST /v1/_ontology/placements.

// Who may call it: an admin or a tenant operator, as on HTTP. A member, an isolated user
// and a token held to certain agents are refused at the scope gate; the connector checks
// the operator again behind it.
func TestOntologyPlacementsRPC_IsTheOperators(t *testing.T) {
	method := grpcMethodPrefix + "OntologyPlacements"
	if got := requiredScopeForRPC(method); got != auth.ScopeTenant {
		t.Errorf("required scope = %q, want %q", got, auth.ScopeTenant)
	}
	restricted := operatorP
	restricted.Restrictions = auth.Restrictions{Agents: []string{"judge"}}
	for what, tc := range map[string]struct {
		p    auth.Principal
		want bool
	}{
		"an admin":           {adminP, true},
		"a tenant operator":  {operatorP, true},
		"a member":           {memberP, false},
		"an isolated user":   {isolatedP, false},
		"a restricted token": {restricted, false},
	} {
		if err := enforceScope(as(tc.p), method); (err == nil) != tc.want {
			t.Errorf("%s: enforceScope = %v, want allowed=%v", what, err, tc.want)
		}
	}
}

// The RPC hands the request to the connector and renders every field of the answer; a
// refusal carries HTTP's code as its ErrorInfo reason, and an internal failure hides
// its text.
func TestOntologyPlacementsRPC_DelegatesToTheConnector(t *testing.T) {
	p := connector.OntologyPlacements{
		Scheme: "topics", DryRun: true, Counts: map[string]int{connector.PlacementMoved: 1, connector.PlacementRefused: 1},
		Results: []connector.OntologyPlacementOutcome{
			{Index: 0, DocumentID: "d1", Add: "topics/b", Remove: "topics/a", Outcome: connector.PlacementMoved,
				AddOutcome: connector.PlacementAdded, RemoveOutcome: connector.PlacementRemoved, StatementID: "e1"},
			{Index: 1, DocumentID: "d2", Add: "topics/b", Outcome: connector.PlacementRefused,
				Reason: connector.PlacementReasonWriteRefused, Detail: "statement_changed"},
		},
	}
	mc := &mockConnector{placementsRes: connector.OntologyPlacementsResult{Tenant: "acme", OntologyPlacements: p}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	res, err := client.OntologyPlacements(context.Background(), &loomcyclepb.OntologyPlacementsRequest{
		Tenant: "globex", Scheme: "topics", DryRun: true, Changes: []*loomcyclepb.OntologyPlacementChange{
			{DocumentId: "d1", Add: "topics/b", Remove: "topics/a"}, {DocumentId: "d2", Add: "topics/b"}}})
	if err != nil {
		t.Fatalf("OntologyPlacements: %v", err)
	}
	want := connector.OntologyPlacementsRequest{Tenant: "globex", Scheme: "topics", DryRun: true, Changes: []connector.OntologyPlacementChange{
		{DocumentID: "d1", Add: "topics/b", Remove: "topics/a"}, {DocumentID: "d2", Add: "topics/b"}}}
	if !reflect.DeepEqual(mc.placementsReq, want) {
		t.Errorf("asked the connector %+v, want %+v", mc.placementsReq, want)
	}
	if got := placementsFromProto(res); res.GetTenant() != "acme" || !reflect.DeepEqual(got, p) {
		t.Errorf("answer = %+v\nwant %+v", got, p)
	}

	for _, tc := range []struct {
		err    error
		code   codes.Code
		reason string
	}{
		{&connector.OntologyPlacementsRefusal{Code: connector.PlacementsInvalid, Message: "m"}, codes.InvalidArgument, "invalid_request"},
		{&connector.OntologyPlacementsRefusal{Code: connector.PlacementsForbidden, Message: "m"}, codes.PermissionDenied, "forbidden"},
		{&connector.OntologyPlacementsRefusal{Code: connector.PlacementsSchemeNotFound, Message: "m"}, codes.NotFound, "scheme_not_found"},
		{&connector.OntologyPlacementsRefusal{Code: connector.PlacementsUnavailable, Message: "m"}, codes.Unavailable, "ontology_unavailable"},
		{errors.New("open /var/lib/secret.db: denied"), codes.Internal, "ontology_write_failed"},
	} {
		mc.placementsErr = tc.err
		res, err := client.OntologyPlacements(context.Background(), &loomcyclepb.OntologyPlacementsRequest{Scheme: "topics"})
		code, info := errorInfoOf(err)
		if res != nil || code != tc.code || info == nil || info.GetReason() != tc.reason {
			t.Errorf("%v: %+v %s %+v, want %s %s", tc.err, res, code, info, tc.code, tc.reason)
		}
		if strings.Contains(status.Convert(err).Message(), "/var/lib") {
			t.Errorf("an internal failure's text reached the caller: %s", status.Convert(err).Message())
		}
	}
}

func placementsFromProto(r *loomcyclepb.OntologyPlacementsResponse) connector.OntologyPlacements {
	out := connector.OntologyPlacements{Scheme: r.GetScheme(), DryRun: r.GetDryRun(), Counts: map[string]int{}}
	for k, v := range r.GetCounts() {
		out.Counts[k] = int(v)
	}
	for _, o := range r.GetResults() {
		out.Results = append(out.Results, connector.OntologyPlacementOutcome{Index: int(o.GetIndex()), DocumentID: o.GetDocumentId(),
			Add: o.GetAdd(), Remove: o.GetRemove(), Outcome: o.GetOutcome(), Reason: o.GetReason(), Detail: o.GetDetail(),
			AddOutcome: o.GetAddOutcome(), RemoveOutcome: o.GetRemoveOutcome(), StatementID: o.GetStatementId()})
	}
	return out
}
