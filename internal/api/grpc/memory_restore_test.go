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

// memoryIdentityMock records the run identity each Memory call reached the
// connector with.
type memoryIdentityMock struct {
	*substrateMock
	reached []tools.RunIdentityValue
}

func (m *memoryIdentityMock) Memory(ctx context.Context, _ json.RawMessage) (connector.ToolResult, error) {
	m.reached = append(m.reached, tools.RunIdentity(ctx))
	return connector.ToolResult{Text: `{}`}, nil
}

// RFC HW P4b: Memory restore and get previous reach gRPC through the Memory
// RPC. The tool decides who may restore; this pins the transport's share: the
// tenant and the user the tool keys on are the caller's, whatever the request
// names, so neither op lands in another tenant's or another user's keyspace.
func TestGrpcMemory_RestoreAndGetPreviousRunInTheCallersOwnScope(t *testing.T) {
	for _, in := range []string{
		`{"op":"restore","scope":"user","key":"k","tenant":"victim","scope_id":"victim-user"}`,
		`{"op":"get","scope":"user","key":"k","previous":true,"tenant_id":"victim","user_id":"victim-user"}`,
		`{"op":"restore","scope":"tenant","key":"k","tenant":"victim"}`,
	} {
		for _, p := range []auth.Principal{
			{TenantID: "acme", Subject: "op", Scopes: []string{auth.ScopeTenant}},
			{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}},
		} {
			m := &memoryIdentityMock{substrateMock: &substrateMock{}}
			s := &Server{connector: m}
			if _, err := s.Memory(auth.WithPrincipal(context.Background(), p), &loomcyclepb.SubstrateRequest{InputJson: []byte(in)}); err != nil {
				t.Fatalf("%s as %s: %v", in, p.Subject, err)
			}
			if len(m.reached) != 1 {
				t.Fatalf("%s as %s reached the tool %d times", in, p.Subject, len(m.reached))
			}
			if got := m.reached[0]; got.TenantID != "acme" || got.UserID != p.Subject {
				t.Errorf("%s as %s reached the tool as tenant %q user %q; want the caller's own", in, p.Subject, got.TenantID, got.UserID)
			}
		}
	}
}
