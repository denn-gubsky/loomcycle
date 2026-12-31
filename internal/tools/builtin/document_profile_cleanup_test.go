package builtin

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

func TestDropUneditedProfile_DropsOnlyAnUntouchedProfile(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	testDropUneditedProfile(t, d, ctx)
}

func TestDropUneditedProfile_DropsOnlyAnUntouchedProfile_Postgres(t *testing.T) {
	d, ctx := pgDocumentOrSkip(t)
	testDropUneditedProfile(t, d, ctx)
}

func testDropUneditedProfile(t *testing.T, d *Document, base context.Context) {
	tenant := tools.RunIdentity(base).TenantID
	shipped := func(name string) string {
		b, err := os.ReadFile("../../memory/templates/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	named := memrank.UserRootTemplateFor("Ada")
	for i, tc := range []struct {
		name, profile string
		then          func(t *testing.T, ctx context.Context, call func(string) map[string]any, key sqlmem.ScopeKey, id string)
		kept          string // a part of the reason; "" is dropped
	}{
		{name: "the first template", profile: shipped("user_root_v1.md")},
		{name: "the second template", profile: shipped("user_root_v2.md")},
		{name: "today's template", profile: shipped("user_root.md")},
		{name: "today's template with the user's name", profile: named},
		{name: "another name", profile: memrank.UserRootTemplateFor("Grace"), kept: "differs from the template"},
		{name: "saved with an edit", profile: named + "\nMine.\n", kept: "differs from the template"},
		{name: "saved with a section more", profile: named + "\n## Mine\n", kept: "differs from the template"},
		{name: "edited and put back", profile: named, kept: "was edited",
			then: func(t *testing.T, ctx context.Context, call func(string) map[string]any, key sqlmem.ScopeKey, id string) {
				root := call(`{"op":"get_document","scope":"user","document_id":"` + id + `"}`)["root_chunk_id"].(string)
				call(`{"op":"update_chunk","scope":"user","id":"` + root + `","revision":1,"title":"Other"}`)
				call(`{"op":"update_chunk","scope":"user","id":"` + root + `","revision":2,"title":"User Profile"}`)
			}},
		{name: "another document", profile: named, kept: "2 documents",
			then: func(t *testing.T, ctx context.Context, call func(string) map[string]any, key sqlmem.ScopeKey, id string) {
				call(`{"op":"create_document","scope":"user","title":"Notes"}`)
			}},
		{name: "a deleted document", profile: named, kept: "2 documents",
			then: func(t *testing.T, ctx context.Context, call func(string) map[string]any, key sqlmem.ScopeKey, id string) {
				gone := call(`{"op":"create_document","scope":"user","title":"Notes"}`)["document_id"].(string)
				call(`{"op":"delete_document","scope":"user","id":"` + gone + `"}`)
			}},
		{name: "an empty table of the agent's", profile: named, kept: "agent's own tables",
			then: func(t *testing.T, ctx context.Context, call func(string) map[string]any, key sqlmem.ScopeKey, id string) {
				if _, err := d.SqlMem.Exec(ctx, key, `CREATE TABLE mine (x INTEGER)`, nil, 0); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "a tag", profile: named, kept: "more than the profile",
			then: func(t *testing.T, ctx context.Context, call func(string) map[string]any, key sqlmem.ScopeKey, id string) {
				if err := d.exec(ctx, key, `INSERT INTO document_tags (document_id, tag) VALUES (?, 'x')`, id); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "moved", profile: named, kept: "not at /memory/user_root",
			then: func(t *testing.T, ctx context.Context, call func(string) map[string]any, key sqlmem.ScopeKey, id string) {
				call(`{"op":"set_path","scope":"user","id":"` + id + `","path":"/me"}`)
			}},
		{name: "a cleanup cut short", profile: named,
			then: func(t *testing.T, ctx context.Context, call func(string) map[string]any, key sqlmem.ScopeKey, id string) {
				res, err := d.docSQL().Query(ctx, key, `SELECT id FROM chunks ORDER BY id`, nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range res.Rows[:2] {
					if _, err := d.Store.MemoryDelete(ctx, tenant, store.MemoryScopeUser, key.ScopeID, chunkBodyKey(asStr(r[0]))); err != nil {
						t.Fatal(err)
					}
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := "cleanup-" + string(rune('a'+i))
			ctx := tools.WithRunIdentity(base, tools.RunIdentityValue{UserID: user, TenantID: tenant})
			call := func(in string) map[string]any {
				t.Helper()
				out, r := docExec(t, d, ctx, in)
				if r.IsError {
					t.Fatalf("%s: %s", in, r.Text)
				}
				return out
			}
			if err := d.Store.UserCreate(ctx, store.UserRow{TenantID: tenant, Subject: user, DisplayName: "Ada", AccessMode: "tenant", Status: "active"}); err != nil {
				t.Fatal(err)
			}
			md, _ := json.Marshal(tc.profile)
			id := call(`{"op":"import_md","scope":"user","path":"/memory/user_root","markdown":` + string(md) + `}`)["document_id"].(string)
			key := sqlmem.ScopeKey{Tenant: sqlmem.ScopeTenant(tenant), Scope: "user", ScopeID: user}
			// The agent's own key/value memory is not the scope's, and stays.
			if err := d.Store.MemorySet(ctx, tenant, store.MemoryScopeUser, user, "mine", json.RawMessage(`"kept"`), 0); err != nil {
				t.Fatal(err)
			}
			if tc.then != nil {
				tc.then(t, ctx, call, key, id)
			}

			for _, apply := range []bool{false, true} {
				kept, err := d.DropUneditedProfile(context.Background(), key, apply)
				if err != nil {
					t.Fatal(err)
				}
				if (tc.kept == "") != (kept == "") || !strings.Contains(kept, tc.kept) {
					t.Fatalf("apply=%v: kept = %q, want %q", apply, kept, tc.kept)
				}
				there, err := d.SqlMem.ScopeExists(ctx, key)
				if err != nil {
					t.Fatal(err)
				}
				if want := !apply || tc.kept != ""; there != want {
					t.Fatalf("apply=%v: the scope exists = %v, want %v", apply, there, want)
				}
			}
			mem, _, err := d.Store.MemoryList(ctx, tenant, store.MemoryScopeUser, user, "", 100)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := d.Store.DirentListByDocuments(ctx, tenant, "user", user, []string{id})
			if err != nil {
				t.Fatal(err)
			}
			if tc.kept != "" {
				if len(mem) < 2 || len(rows) == 0 {
					t.Errorf("a kept profile lost something: %d memory rows, %d tree entries", len(mem), len(rows))
				}
				return
			}
			if len(mem) != 1 || mem[0].Key != "mine" || len(rows) != 0 {
				t.Errorf("after the drop: %d memory rows, %d tree entries, want the agent's own row only", len(mem), len(rows))
			}
			if out := call(`{"op":"export_md","scope":"user","path":"/memory/user_root","include_metadata":false}`); out["provisioned"] != false || out["markdown"] != named {
				t.Errorf("the dropped profile reads as %v", out)
			}
		})
	}
}

// An idle user's scope is often still laid out as before the document tables had a
// plane of their own, since only a use moves it. It is recognised where it is, and so
// is an agent's table beside it.
func TestDropUneditedProfile_AScopeFromBeforeThePlaneSplit_Postgres(t *testing.T) {
	d, base := pgDocumentOrSkip(t)
	for _, own := range []bool{false, true} {
		user := map[bool]string{false: "old-idle", true: "old-table"}[own]
		ctx := tools.WithRunIdentity(base, tools.RunIdentityValue{UserID: user, TenantID: "tnt"})
		md, _ := json.Marshal(memrank.UserRootTemplate())
		if _, r := docExec(t, d, ctx, `{"op":"import_md","scope":"user","path":"/memory/user_root","markdown":`+string(md)+`}`); r.IsError {
			t.Fatal(r.Text)
		}
		key, _, _ := d.resolveScope(ctx, "user")
		dump, err := d.SqlMem.ExportScope(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		dump.DocTail = nil
		if _, err := d.SqlMem.DropScope(ctx, key); err != nil {
			t.Fatal(err)
		}
		if err := d.SqlMem.RestoreScope(ctx, key, dump); err != nil {
			t.Fatal(err)
		}
		if own {
			if _, err := d.SqlMem.Exec(ctx, key, `CREATE TABLE mine (x INTEGER)`, nil, 0); err != nil {
				t.Fatal(err)
			}
		}
		if held, err := d.SqlMem.AgentPlaneTables(ctx, key, []string{"documents"}); err != nil || len(held) != 1 {
			t.Fatalf("fixture: the documents table is not on the agent plane: %v, %v", held, err)
		}
		kept, err := d.DropUneditedProfile(context.Background(), key, true)
		if err != nil {
			t.Fatal(err)
		}
		there, err := d.SqlMem.ScopeExists(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if own != there || own != strings.Contains(kept, "agent's own tables") {
			t.Errorf("own table = %v: kept = %q, the scope exists = %v", own, kept, there)
		}
	}
}
