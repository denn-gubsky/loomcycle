// ontology_scheme_tree.go — the gRPC twin of GET /v1/_ontology/schemes/tree (RFC HU
// P1). The connector holds which tenant is read and the read itself, so this transport
// only maps the shapes and the refusals, as MoveOntologyScheme does.
package grpc

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// OntologySchemeTree lists one level of a scheme as a document tree.
func (s *Server) OntologySchemeTree(ctx context.Context, req *loomcyclepb.OntologySchemeTreeRequest) (*loomcyclepb.OntologySchemeTreeResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unimplemented, "OntologySchemeTree requires a connector; this Server was constructed without one")
	}
	if req.GetScheme() == "" {
		return nil, statusWithReason(codes.InvalidArgument, "invalid_scheme", "scheme is required: a scheme's name from the ontology")
	}
	// proto3 cannot tell an unset limit from 0, so 0 is the default here, where HTTP
	// refuses ?limit=0; a negative limit is out of range on both.
	res, err := s.connector.OntologySchemeTree(ctx, connector.OntologySchemeTreeRequest{
		Tenant: req.GetTenant(), Scheme: req.GetScheme(), Node: req.GetNode(), After: req.GetAfter(),
		Limit: int(req.GetLimit()), IncludeProposed: req.GetIncludeProposed(),
	})
	if err != nil {
		return nil, ontologySchemeTreeErrToStatus(err)
	}
	t := res.OntologySchemeTree
	out := &loomcyclepb.OntologySchemeTreeResponse{
		Tenant: res.Tenant,
		Scheme: &loomcyclepb.OntologySchemeTreeScheme{
			Name: t.Scheme.Name, ChunkId: t.Scheme.ChunkID, Domain: t.Scheme.Domain, Origin: t.Scheme.Origin,
			Retired: t.Scheme.Retired, Members: int32(t.Scheme.Members), Unplaced: int32(t.Scheme.Unplaced),
		},
		NextCursor: t.NextCursor,
	}
	if t.Node != nil {
		out.Node = schemeTreeNodeToProto(*t.Node)
	}
	for _, c := range t.Children {
		out.Children = append(out.Children, schemeTreeNodeToProto(c))
	}
	for _, d := range t.Documents {
		pd := &loomcyclepb.OntologySchemeTreeDocument{
			DocumentId: d.DocumentID, Title: d.Title, Type: d.Type, Path: d.Path, Brief: d.Brief, Also: d.Also,
		}
		if p := d.Placement; p != nil {
			pd.Placement = &loomcyclepb.OntologySchemeTreePlacement{Status: p.Status, Method: p.Method}
			if p.Confidence != nil {
				pd.Placement.Confidence = proto.Float64(*p.Confidence)
			}
		}
		out.Documents = append(out.Documents, pd)
	}
	return out, nil
}

func schemeTreeNodeToProto(n connector.OntologySchemeTreeNode) *loomcyclepb.OntologySchemeTreeNode {
	return &loomcyclepb.OntologySchemeTreeNode{
		ChunkId: n.ChunkID, Tag: n.Tag, Name: n.Name, Members: int32(n.Members),
		DirectMembers: int32(n.DirectMembers), HasChildren: n.HasChildren, Retired: n.Retired,
	}
}

// ontologySchemeTreeErrToStatus maps a refused read onto the gRPC code matching HTTP's
// status, with HTTP's code as the ErrorInfo reason. An internal failure's text is not
// returned.
func ontologySchemeTreeErrToStatus(err error) error {
	var ref *connector.OntologySchemeTreeRefusal
	if !errors.As(err, &ref) {
		return statusWithReason(codes.Internal, "ontology_read_failed", "the scheme tree could not be read; see the server log")
	}
	code := codes.Unavailable
	switch ref.Code {
	case connector.SchemeTreeInvalidLimit:
		code = codes.InvalidArgument
	case connector.SchemeTreeForbidden:
		code = codes.PermissionDenied
	case connector.SchemeTreeSchemeNotFound, connector.SchemeTreeNodeNotFound:
		code = codes.NotFound
	}
	return statusWithReason(code, ref.Code, ref.Message)
}
