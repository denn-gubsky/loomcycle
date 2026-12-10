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

// RFC HU P1 — the gRPC twin of GET /v1/_ontology/schemes/tree.

// Who may call it: a member as well as an operator, as on HTTP, where the route is on
// the member path as GET /v1/_ontology is. An isolated user and a token held to
// certain agents are refused at the scope gate.
func TestOntologySchemeTreeRPC_IsOpenToMembers(t *testing.T) {
	method := grpcMethodPrefix + "OntologySchemeTree"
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
		"a member":           {memberP, true},
		"an isolated user":   {isolatedP, false},
		"a restricted token": {restricted, false},
	} {
		if err := enforceScope(as(tc.p), method); (err == nil) != tc.want {
			t.Errorf("%s: enforceScope = %v, want allowed=%v", what, err, tc.want)
		}
	}
}

// The RPC hands the request to the connector and renders every field of the level; a
// refusal carries HTTP's code as its ErrorInfo reason, and an internal failure hides
// its text.
func TestOntologySchemeTreeRPC_DelegatesToTheConnector(t *testing.T) {
	conf := 0.75
	tree := connector.OntologySchemeTree{
		Scheme: connector.OntologySchemeTreeScheme{Name: "topics", ChunkID: "s1", Domain: "Report", Origin: "native", Members: 3, Unplaced: 1},
		Node:   &connector.OntologySchemeTreeNode{ChunkID: "c1", Tag: "topics/risk", Name: "Risk", Members: 3, DirectMembers: 1, HasChildren: true},
		Children: []connector.OntologySchemeTreeNode{
			{ChunkID: "c2", Tag: "topics/risk/market", Name: "Market", Members: 2, DirectMembers: 2},
			{ChunkID: "c3", Tag: "topics/risk/old", Name: "Old", Retired: true},
		},
		Documents: []connector.OntologySchemeTreeDocument{
			{DocumentID: "d1", Title: "Note", Type: "Report", Path: "/kb/n", Brief: "b",
				Placement: &connector.OntologySchemeTreePlacement{Status: "proposed", Method: "classify", Confidence: &conf}, Also: []string{"topics/other"}},
			{DocumentID: "d2", Title: "Bare", Placement: &connector.OntologySchemeTreePlacement{Status: "asserted", Method: "manual"}},
		},
		NextCursor: "d2",
	}
	mc := &mockConnector{treeRes: connector.OntologySchemeTreeResult{Tenant: "acme", OntologySchemeTree: tree}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	res, err := client.OntologySchemeTree(context.Background(), &loomcyclepb.OntologySchemeTreeRequest{
		Tenant: "globex", Scheme: "topics", Node: "topics/risk", After: "d0", Limit: 5, IncludeProposed: true})
	if err != nil {
		t.Fatalf("OntologySchemeTree: %v", err)
	}
	if want := (connector.OntologySchemeTreeRequest{Tenant: "globex", Scheme: "topics", Node: "topics/risk", After: "d0", Limit: 5, IncludeProposed: true}); mc.treeReq != want {
		t.Errorf("asked the connector %+v, want %+v", mc.treeReq, want)
	}
	if got := schemeTreeFromProto(res); res.GetTenant() != "acme" || !reflect.DeepEqual(got, tree) {
		t.Errorf("level = %+v\nwant %+v", got, tree)
	}

	// At the top there is no node; an unset limit is the connector's default.
	mc.treeRes = connector.OntologySchemeTreeResult{Tenant: "acme", OntologySchemeTree: connector.OntologySchemeTree{Scheme: tree.Scheme}}
	res, err = client.OntologySchemeTree(context.Background(), &loomcyclepb.OntologySchemeTreeRequest{Scheme: "topics"})
	if err != nil || res.Node != nil || mc.treeReq.Limit != 0 {
		t.Errorf("top = %+v %v (limit %d), want no node and the default limit", res, err, mc.treeReq.Limit)
	}

	for _, tc := range []struct {
		req    *loomcyclepb.OntologySchemeTreeRequest
		err    error
		code   codes.Code
		reason string
	}{
		{&loomcyclepb.OntologySchemeTreeRequest{}, nil, codes.InvalidArgument, "invalid_scheme"},
		{nil, &connector.OntologySchemeTreeRefusal{Code: connector.SchemeTreeInvalidLimit, Message: "m"}, codes.InvalidArgument, "invalid_limit"},
		{nil, &connector.OntologySchemeTreeRefusal{Code: connector.SchemeTreeForbidden, Message: "m"}, codes.PermissionDenied, "forbidden"},
		{nil, &connector.OntologySchemeTreeRefusal{Code: connector.SchemeTreeSchemeNotFound, Message: "m"}, codes.NotFound, "scheme_not_found"},
		{nil, &connector.OntologySchemeTreeRefusal{Code: connector.SchemeTreeNodeNotFound, Message: "m"}, codes.NotFound, "node_not_found"},
		{nil, &connector.OntologySchemeTreeRefusal{Code: connector.SchemeTreeUnavailable, Message: "m"}, codes.Unavailable, "ontology_unavailable"},
		{nil, errors.New("open /var/lib/secret.db: denied"), codes.Internal, "ontology_read_failed"},
	} {
		mc.treeErr = tc.err
		req := tc.req
		if req == nil {
			req = &loomcyclepb.OntologySchemeTreeRequest{Scheme: "topics"}
		}
		res, err := client.OntologySchemeTree(context.Background(), req)
		code, info := errorInfoOf(err)
		if res != nil || code != tc.code || info == nil || info.GetReason() != tc.reason {
			t.Errorf("%v: %+v %s %+v, want %s %s", tc.err, res, code, info, tc.code, tc.reason)
		}
		if strings.Contains(status.Convert(err).Message(), "/var/lib") {
			t.Errorf("an internal failure's text reached the caller: %s", status.Convert(err).Message())
		}
	}
}

func schemeTreeFromProto(r *loomcyclepb.OntologySchemeTreeResponse) connector.OntologySchemeTree {
	node := func(n *loomcyclepb.OntologySchemeTreeNode) connector.OntologySchemeTreeNode {
		return connector.OntologySchemeTreeNode{ChunkID: n.GetChunkId(), Tag: n.GetTag(), Name: n.GetName(), Members: int(n.GetMembers()),
			DirectMembers: int(n.GetDirectMembers()), HasChildren: n.GetHasChildren(), Retired: n.GetRetired()}
	}
	s := r.GetScheme()
	out := connector.OntologySchemeTree{
		Scheme: connector.OntologySchemeTreeScheme{Name: s.GetName(), ChunkID: s.GetChunkId(), Domain: s.GetDomain(), Origin: s.GetOrigin(),
			Retired: s.GetRetired(), Members: int(s.GetMembers()), Unplaced: int(s.GetUnplaced())},
		NextCursor: r.GetNextCursor(),
	}
	if r.Node != nil {
		n := node(r.Node)
		out.Node = &n
	}
	for _, c := range r.GetChildren() {
		out.Children = append(out.Children, node(c))
	}
	for _, d := range r.GetDocuments() {
		doc := connector.OntologySchemeTreeDocument{DocumentID: d.GetDocumentId(), Title: d.GetTitle(), Type: d.GetType(),
			Path: d.GetPath(), Brief: d.GetBrief(), Also: d.GetAlso()}
		if p := d.GetPlacement(); p != nil {
			doc.Placement = &connector.OntologySchemeTreePlacement{Status: p.GetStatus(), Method: p.GetMethod()}
			if p.Confidence != nil {
				c := p.GetConfidence()
				doc.Placement.Confidence = &c
			}
		}
		out.Documents = append(out.Documents, doc)
	}
	return out
}
