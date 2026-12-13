package http

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HW P4a: restore_document and list_deleted reach the HTTP surface through
// POST /v1/_document, as every Document op does. These pin the off-run rules
// on that route: tenant isolation, who may restore, what a list may show, and
// that a refusal reads as the tool's own.

func restoreCall(t *testing.T, f *browseFixture, p auth.Principal, query, body string) (int, string) {
	t.Helper()
	rec := f.call(t, p, "POST", "/v1/_document"+query, body)
	return rec.Code, rec.Body.String()
}

func deletedIDs(t *testing.T, body string) string {
	t.Helper()
	var out map[string]any
	_ = json.Unmarshal([]byte(body), &out)
	return fmt.Sprint(out["documents"])
}

// A tenant operator cannot list or restore another tenant's deleted
// documents, not even by focusing the other tenant with ?tenant=.
func TestDocumentRestoreHTTP_ATenantOperatorReachesOnlyItsOwnTenant(t *testing.T) {
	f := newBrowseFixture(t)
	doc, _ := f.newDoc(t, f.writer, "tenant", "/hw/tenant-doc")
	f.op(t, f.writer, fmt.Sprintf(`{"op":"delete_document","scope":"tenant","id":%q}`, doc))

	own := auth.Principal{TenantID: "tnt", Subject: "ops", Scopes: []string{auth.ScopeTenant}}
	if code, body := restoreCall(t, f, own, "", `{"op":"list_deleted","scope":"tenant"}`); code != 200 || !strings.Contains(deletedIDs(t, body), doc) {
		t.Fatalf("the tenant's own operator: %d %s; want its deleted document listed", code, body)
	}
	other := auth.Principal{TenantID: "other", Subject: "ops2", Scopes: []string{auth.ScopeTenant}}
	for _, q := range []string{"", "?tenant=tnt"} {
		if _, body := restoreCall(t, f, other, q, `{"op":"list_deleted","scope":"tenant"}`); strings.Contains(body, doc) || strings.Contains(body, "tenant-doc") {
			t.Errorf("another tenant's operator (%q) listed tnt's deleted document: %s", q, body)
		}
		restoreCall(t, f, other, q, fmt.Sprintf(`{"op":"restore_document","scope":"tenant","id":%q}`, doc))
	}
	// Still deleted: the other tenant's restore reached nothing.
	if _, body := restoreCall(t, f, own, "", `{"op":"list_deleted","scope":"tenant"}`); !strings.Contains(deletedIDs(t, body), doc) {
		t.Fatalf("another tenant's operator restored tnt's document: %s", body)
	}
}

// A member never restores in the tenant scope off-run, whatever its rules
// allow; in its own user scope it needs the delete permission on documents.
func TestDocumentRestoreHTTP_AMemberNeedsTheScopeAndTheDeletePermission(t *testing.T) {
	f := newBrowseFixture(t)
	tdoc, _ := f.newDoc(t, f.writer, "tenant", "/hw/tenant-only")
	f.op(t, f.writer, fmt.Sprintf(`{"op":"delete_document","scope":"tenant","id":%q}`, tdoc))
	allowAll := authz.Rule{Effect: authz.Allow, Actions: []string{"read", "write", "delete"}, Resources: []string{"document:*"}}
	member := auth.Principal{TenantID: "tnt", Subject: "alice", Scopes: []string{auth.ScopeRunsCreate},
		Effective: memberBaselineSet(t, "tnt", "alice", allowAll)}
	if code, body := restoreCall(t, f, member, "", fmt.Sprintf(`{"op":"restore_document","scope":"tenant","id":%q}`, tdoc)); code == 200 && !strings.Contains(body, "error") {
		t.Fatalf("a member restored in the tenant scope: %d %s", code, body)
	}

	udoc, _ := f.newDoc(t, f.writer, "user", "/hw/mine")
	f.op(t, f.writer, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, udoc))
	noDelete := member
	noDelete.Effective = memberBaselineSet(t, "tnt", "alice", allowAll,
		authz.Rule{Effect: authz.Deny, Actions: []string{"delete"}, Resources: []string{"document:*"}})
	if _, body := restoreCall(t, f, noDelete, "", fmt.Sprintf(`{"op":"restore_document","scope":"user","id":%q}`, udoc)); strings.Contains(body, `"restored":true`) {
		t.Fatalf("a member whose rules deny delete restored its own document: %s", body)
	}
	if code, body := restoreCall(t, f, member, "", fmt.Sprintf(`{"op":"restore_document","scope":"user","id":%q}`, udoc)); code != 200 || !strings.Contains(body, `"restored":true`) {
		t.Fatalf("the owner with the delete permission: %d %s; want restored", code, body)
	}
}

// list_deleted never shows the title or path of a document the caller may
// not read: a rule narrower than the scope refuses the whole list.
func TestDocumentRestoreHTTP_ListDeletedShowsNothingTheCallerMayNotRead(t *testing.T) {
	f := newBrowseFixture(t)
	f.op(t, f.writer, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, f.secretDoc))
	allowAll := authz.Rule{Effect: authz.Allow, Actions: []string{"read", "write", "delete"}, Resources: []string{"document:*"}}
	noRead := auth.Principal{TenantID: "tnt", Subject: "alice", Scopes: []string{auth.ScopeRunsCreate},
		Effective: memberBaselineSet(t, "tnt", "alice", allowAll,
			authz.Rule{Effect: authz.Deny, Actions: []string{"read"}, Resources: []string{"document:user:/secret/**"}})}
	_, body := restoreCall(t, f, noRead, "", `{"op":"list_deleted","scope":"user"}`)
	if strings.Contains(body, "Plan") || strings.Contains(body, "/secret") || strings.Contains(body, f.secretDoc) {
		t.Fatalf("list_deleted showed a document the caller may not read: %s", body)
	}
	reader := noRead
	reader.Effective = memberBaselineSet(t, "tnt", "alice", allowAll)
	if _, body := restoreCall(t, f, reader, "", `{"op":"list_deleted","scope":"user"}`); !strings.Contains(body, f.secretDoc) {
		t.Fatalf("the owner who may read it does not see it: %s", body)
	}
}

// A restore over HTTP of a document whose name was taken since is refused
// with the tool's own error, and changes nothing.
func TestDocumentRestoreHTTP_ATakenNameIsRefusedAsTheToolRefusesIt(t *testing.T) {
	f := newBrowseFixture(t)
	f.op(t, f.writer, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, f.secretDoc))
	f.op(t, f.writer, `{"op":"create_document","scope":"user","title":"Usurper","path":"/secret/plan"}`)

	tool, err := f.doc.Execute(restoreOperatorCtx(f), json.RawMessage(fmt.Sprintf(`{"op":"restore_document","scope":"user","id":%q}`, f.secretDoc)))
	if err != nil || !tool.IsError {
		t.Fatalf("the tool restored over a taken name: %v %s", err, tool.Text)
	}
	owner := auth.Principal{TenantID: "tnt", Subject: "alice", Scopes: []string{auth.ScopeRunsCreate}}
	_, body := restoreCall(t, f, owner, "", fmt.Sprintf(`{"op":"restore_document","scope":"user","id":%q}`, f.secretDoc))
	if !strings.Contains(body, "the name /secret/plan was taken by something else since the delete") || !strings.Contains(tool.Text, "the name /secret/plan was taken") {
		t.Fatalf("HTTP answer %s; tool answer %s; want both to name the taken path", body, tool.Text)
	}
	if _, body := restoreCall(t, f, owner, "", `{"op":"list_deleted","scope":"user"}`); !strings.Contains(deletedIDs(t, body), f.secretDoc) {
		t.Fatalf("the refused restore changed the document: %s", body)
	}
}

// restoreOperatorCtx is the Document tool called directly as the operator,
// for alice's scopes.
func restoreOperatorCtx(f *browseFixture) context.Context {
	return tools.WithCallerTier(f.writer, tools.TierOperatorPlane)
}

// The operator's purge: true is reachable on the one document delete route,
// POST /v1/_document: it removes at once, leaving nothing to restore. A member's
// purge is refused and deletes nothing.
func TestDocumentRestoreHTTP_PurgeIsTheOperatorsOnTheDocumentRoute(t *testing.T) {
	f := newBrowseFixture(t)
	member := auth.Principal{TenantID: "tnt", Subject: "alice", Scopes: []string{auth.ScopeRunsCreate}}
	if _, body := restoreCall(t, f, member, "", fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q,"purge":true}`, f.secretDoc)); !strings.Contains(body, "purge") {
		t.Fatalf("a member's purge: %s; want refused, naming purge", body)
	}
	if _, body := restoreCall(t, f, member, "", `{"op":"list_deleted","scope":"user"}`); strings.Contains(body, f.secretDoc) {
		t.Fatalf("a refused purge deleted the document: %s", body)
	}
	op := auth.Principal{TenantID: "tnt", Subject: "ops", Scopes: []string{auth.ScopeTenant}}
	if code, body := restoreCall(t, f, op, "?scope_id=alice", fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q,"purge":true}`, f.secretDoc)); code != 200 {
		t.Fatalf("the operator's purge: %d %s", code, body)
	}
	if _, body := restoreCall(t, f, member, "", `{"op":"list_deleted","scope":"user"}`); strings.Contains(body, f.secretDoc) {
		t.Fatalf("a purged document is still restorable: %s", body)
	}
	if code, body := restoreCall(t, f, member, "", fmt.Sprintf(`{"op":"get_document","scope":"user","id":%q}`, f.secretDoc)); code == 200 {
		t.Fatalf("the operator's purge left the document live: %s", body)
	}
}
