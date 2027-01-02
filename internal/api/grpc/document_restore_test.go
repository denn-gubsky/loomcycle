package grpc

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HW P4: restoring a document or a memory value, and reading what was
// deleted or replaced, reach gRPC through the Document and Memory RPCs. The
// tool decides who may restore and what a list shows (the HTTP tests pin
// that); this pins the transport's share: the tenant and the user the tool
// keys on are the caller's, whatever the request names, so neither lands in
// another tenant or another user's rows.
func TestGrpcRestore_RunsInTheCallersOwnScope(t *testing.T) {
	for _, in := range []struct{ rpc, body string }{
		{"Document", `{"op":"list_deleted","scope":"tenant","tenant":"victim","tenant_id":"victim"}`},
		{"Document", `{"op":"restore_document","scope":"tenant","id":"d1","tenant":"victim","tenant_id":"victim"}`},
		{"Document", `{"op":"restore_document","scope":"user","id":"d1","scope_id":"victim-user"}`},
		{"Memory", `{"op":"restore","scope":"user","key":"k","tenant":"victim","scope_id":"victim-user"}`},
		{"Memory", `{"op":"get","scope":"user","key":"k","previous":true,"tenant_id":"victim","user_id":"victim-user"}`},
		{"Memory", `{"op":"restore","scope":"tenant","key":"k","tenant":"victim"}`},
	} {
		for _, p := range []auth.Principal{operatorP, memberP} {
			m := &substrateMock{}
			call := (&Server{connector: m}).Document
			if in.rpc == "Memory" {
				call = (&Server{connector: m}).Memory
			}
			if _, err := call(as(p), &loomcyclepb.SubstrateRequest{InputJson: []byte(in.body)}); err != nil {
				t.Fatalf("%s %s as %s: %v", in.rpc, in.body, p.Subject, err)
			}
			if m.tool != in.rpc {
				t.Fatalf("%s %s as %s reached the tool %q", in.rpc, in.body, p.Subject, m.tool)
			}
			if got := tools.RunIdentity(m.ctx); got.TenantID != p.TenantID || got.UserID != p.Subject {
				t.Errorf("%s %s as %s reached the tool as tenant %q user %q; want the caller's own", in.rpc, in.body, p.Subject, got.TenantID, got.UserID)
			}
		}
	}
}
