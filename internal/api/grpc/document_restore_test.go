package grpc

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// identityMock records the run identity each Document call reached the
// connector with.
type identityMock struct {
	*substrateMock
	reached []tools.RunIdentityValue
}

func (m *identityMock) Document(ctx context.Context, _ json.RawMessage) (connector.ToolResult, error) {
	m.reached = append(m.reached, tools.RunIdentity(ctx))
	return connector.ToolResult{Text: `{}`}, nil
}

// RFC HW P4a: restore_document and list_deleted reach gRPC through the
// Document RPC. The tool decides who may restore and what a list shows (the
// HTTP tests pin that); this pins the transport's share: the tenant and the
// subject the tool sees are the principal's, whatever the request names, so a
// tenant operator's restore or list never lands in another tenant.
func TestGrpcDocument_RestoreAndListDeletedRunInTheCallersOwnTenant(t *testing.T) {
	for _, in := range []string{
		`{"op":"list_deleted","scope":"tenant","tenant":"victim","tenant_id":"victim"}`,
		`{"op":"restore_document","scope":"tenant","id":"d1","tenant":"victim","tenant_id":"victim"}`,
		`{"op":"restore_document","scope":"user","id":"d1","scope_id":"victim-user"}`,
	} {
		for _, p := range []auth.Principal{
			{TenantID: "acme", Subject: "op", Scopes: []string{auth.ScopeTenant}},
			{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}},
		} {
			m := &identityMock{substrateMock: &substrateMock{}}
			s := &Server{connector: m}
			if _, err := s.Document(auth.WithPrincipal(context.Background(), p), &loomcyclepb.SubstrateRequest{InputJson: []byte(in)}); err != nil {
				t.Fatalf("%s as %s: %v", in, p.Subject, err)
			}
			if len(m.reached) != 1 {
				t.Fatalf("%s as %s reached the tool %d times", in, p.Subject, len(m.reached))
			}
			if got := m.reached[0]; got.TenantID != "acme" || (got.UserID != "" && got.UserID != p.Subject) {
				t.Errorf("%s as %s reached the tool as tenant %q user %q; want the caller's own", in, p.Subject, got.TenantID, got.UserID)
			}
		}
	}
}
