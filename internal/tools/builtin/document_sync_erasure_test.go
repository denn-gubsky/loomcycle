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

// A binding from before RFC IC has no subject of its own: it acts as the
// document's first recorded writer. Erasing that writer keeps the revision
// under a marker, so the binding acts as nobody on record. An emptied name
// would have been skipped, and the binding would have started to act as the
// next person who wrote the document.
func TestDocumentSyncErasure_AnErasedFirstWriterLeavesALegacyBindingWithNoSubject(t *testing.T) {
	if releaseErasedTitle != erasure.ErasedName {
		t.Fatalf("the erasure writes %q and documentAuthor looks for %q", erasure.ErasedName, releaseErasedTitle)
	}
	d, ctx, _ := bindingFixture(t)
	ctx = tools.WithRunPolicy(ctx, tools.RunPolicy{
		Memory:       tools.MemoryPolicyValue{AllowedScopes: []string{"tenant"}},
		SqlMem:       tools.SqlMemPolicyValue{AllowedScopes: []string{"tenant"}},
		DocumentSync: tools.DocumentSyncPolicyValue{Pull: true, Push: true},
	})
	ident := tools.RunIdentity(ctx)
	ident.UserID = "u2"
	second := tools.WithRunIdentity(ctx, ident)
	docID := asStr(syncDo(t, d, ctx, `{"op":"create_document","scope":"tenant","title":"Old","path":"/kb/old"}`)["document_id"])
	root := asStr(syncDo(t, d, ctx, fmt.Sprintf(`{"op":"get_document","scope":"tenant","id":%q}`, docID))["root_chunk_id"])
	// Only a body records its writer, so each writes a part: u1 first.
	for _, writer := range []context.Context{ctx, second} {
		syncDo(t, d, writer, fmt.Sprintf(`{"op":"create_chunk","scope":"tenant","document_id":%q,"title":"Part","body":"text"}`, docID))
	}
	rev := syncDo(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"tenant","id":%q}`, root))["revision"]
	syncDo(t, d, ctx, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":%q,"revision":%v,"fields":{"_remote":{"source":"peerA","ref":"/docs/r"}}}`, root, rev))
	binding := func() map[string]any {
		return syncDo(t, d, ctx, fmt.Sprintf(`{"op":"get_binding","scope":"tenant","id":%q}`, docID))
	}
	if b := binding(); b["legacy"] != true || b["subject"] != "u1" {
		t.Fatalf("binding before the erasure = %v, want a legacy one acting as u1", b)
	}
	res, err := (&erasure.Service{Store: d.Store, SqlMem: d.SqlMem}).Execute(context.Background(),
		erasure.ExecuteRequest{Tenant: "tnt", Subject: "u1", Confirm: "u1"})
	if err != nil || len(res.Errors) > 0 || res.Deleted["document_actor_names"] == 0 {
		t.Fatalf("erasure = %v, errors %v, cleared %d names", err, res.Errors, res.Deleted["document_actor_names"])
	}
	if s, _ := binding()["subject"].(string); s != "" {
		t.Errorf("after its writer's erasure the binding acts as %q, want nobody", s)
	}
}
