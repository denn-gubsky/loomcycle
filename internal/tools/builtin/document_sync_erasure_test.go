package builtin

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A binding set_remote records in the tenant scope names the subject it acts
// as (RFC IC 3.2). Erasing that subject keeps the binding and clears its
// identity, and the next sync, with access control on, refuses to act as
// nobody rather than as whoever calls it.
func TestDocumentSyncErasure_AnErasedSubjectsBindingStaysAndNoLongerSyncs(t *testing.T) {
	d, ctx, _ := bindingFixture(t)
	allow := authz.Rule{Effect: authz.Allow, Actions: []string{"read", "write", "sync"}, Resources: []string{"document:tenant"}}
	tenantRun := func(eff *authz.Effective) context.Context {
		return tools.WithRunPolicy(ctx, tools.RunPolicy{
			Memory:       tools.MemoryPolicyValue{AllowedScopes: []string{"tenant"}},
			SqlMem:       tools.SqlMemPolicyValue{AllowedScopes: []string{"tenant"}},
			DocumentSync: tools.DocumentSyncPolicyValue{Pull: true, Push: true},
			ACL:          eff,
		})
	}
	// The binder's set names its class, so its binding can be checked again
	// as it on every sync.
	subject := aclSet(t, allow)
	subject.Subject.ID, subject.Subject.TenantID, subject.Subject.Class = "u1", "tnt", "member"
	binder := tenantRun(subject)
	docID := asStr(syncDo(t, d, binder, `{"op":"create_document","scope":"tenant","title":"Shared","path":"/kb/shared"}`)["document_id"])
	syncDo(t, d, binder, fmt.Sprintf(`{"op":"set_remote","scope":"tenant","id":%q,"source":"peerA","remote_ref":"/docs/r"}`, docID))
	if b := syncDo(t, d, binder, fmt.Sprintf(`{"op":"get_binding","scope":"tenant","id":%q}`, docID)); b["subject"] != "u1" {
		t.Fatalf("binding before the erasure = %v, want subject u1", b)
	}

	res, err := (&erasure.Service{Store: d.Store, SqlMem: d.SqlMem}).Execute(context.Background(),
		erasure.ExecuteRequest{Tenant: "tnt", Subject: "u1", Confirm: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted["document_sync_binding_subjects"] != 1 {
		t.Errorf("erasure cleared %d bindings, want 1 (errors %v)", res.Deleted["document_sync_binding_subjects"], res.Errors)
	}
	b := syncDo(t, d, binder, fmt.Sprintf(`{"op":"get_binding","scope":"tenant","id":%q}`, docID))
	if b["bound"] != true || b["subject"] != "" || b["source"] != "peerA" {
		t.Errorf("binding after the erasure = %v, want it kept with no subject", b)
	}

	// The subject's rules would still allow the sync: only the erased identity
	// stops it.
	operator := aclSet(t, allow)
	operator.Subject.ID = "op1"
	d.SubjectACL = func(context.Context, authz.Subject) (*authz.Effective, error) { return aclSet(t, allow), nil }
	_, r := docExec(t, d, tenantRun(operator), fmt.Sprintf(`{"op":"sync","scope":"tenant","id":%q}`, docID))
	if !r.IsError || !strings.Contains(r.Text, "binding_subject_unverifiable") {
		t.Errorf("sync of an erased subject's binding = %v %s, want binding_subject_unverifiable", r.IsError, r.Text)
	}
}
