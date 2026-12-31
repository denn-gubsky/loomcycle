package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// The profile's path reads as its template until its owner saves one, and the first
// save makes it an ordinary document.
func TestDocumentUserRoot_ReadsAsTheTemplateUntilSaved(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	ident := tools.RunIdentity(ctx)
	if err := d.Store.UserCreate(context.Background(), store.UserRow{TenantID: ident.TenantID, Subject: ident.UserID, DisplayName: "Ada", AccessMode: "tenant", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	const read = `{"op":"export_md","scope":"user","path":"/memory/user_root","include_metadata":false}`
	out, r := docExec(t, d, ctx, read)
	if r.IsError {
		t.Fatal(r.Text)
	}
	if out["provisioned"] != false || out["document_id"] != nil || out["title"] != memrank.UserRootTitle || out["markdown"] != memrank.UserRootTemplateFor("Ada") {
		t.Errorf("an unsaved profile reads as %s", r.Text)
	}
	key := sqlmem.ScopeKey{Tenant: sqlmem.ScopeTenant(ident.TenantID), Scope: "user", ScopeID: ident.UserID}
	if there, _ := d.SqlMem.ScopeExists(ctx, key); there {
		t.Error("reading it created the user's scope")
	}

	mj, _ := json.Marshal("# User Profile\n\n## Identity\n\n- `@name` Ada\n")
	saved, r := docExec(t, d, ctx, `{"op":"import_md","scope":"user","path":"/memory/user_root","markdown":`+string(mj)+`}`)
	if r.IsError {
		t.Fatal(r.Text)
	}
	out, r = docExec(t, d, ctx, read)
	if _, marked := out["provisioned"]; r.IsError || marked || out["document_id"] != saved["document_id"] {
		t.Errorf("a saved profile reads as %s", r.Text)
	}
}

// Only the profile's own path, in a user scope, has a template to stand in.
func TestDocumentUserRoot_AnyOtherMissingPathIsStillMissing(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	for _, call := range []string{
		`{"op":"export_md","scope":"agent","path":"/memory/user_root"}`,
		`{"op":"export_md","scope":"user","path":"/memory/other"}`,
		`{"op":"get_document","scope":"user","path":"/memory/user_root"}`,
	} {
		if _, r := docExec(t, d, ctx, call); !r.IsError || !strings.Contains(r.Text, "no such path") {
			t.Errorf("%s = %s, want not found", call, r.Text)
		}
	}
}
