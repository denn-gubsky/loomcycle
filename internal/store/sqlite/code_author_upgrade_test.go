package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TestMigrate_CodeStoredBeforeTheAuthorWasKeptReadsAsUnknown: a definition of
// an earlier release says nothing about who wrote its code, and must not read
// as the operator's. Mirrors postgres 0197.
func TestMigrate_CodeStoredBeforeTheAuthorWasKeptReadsAsUnknown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy_code.db")
	ctx := context.Background()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	row, err := s.AgentDefCreate(ctx, store.AgentDefRow{DefID: "def_old", Name: "old", TenantID: "acme",
		Definition: []byte(`{"provider":"code-js","code_body":"function run(){}"}`), ContentSHA256: "x", CodeAuthorClass: store.CodeAuthorAdmin, OperatorAuthored: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AgentDefSetActive(ctx, "acme", "old", row.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"agent_defs", "teamdefs", "hook_defs"} {
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE `+table+` DROP COLUMN code_author_class`); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(path); err != nil {
		t.Fatalf("reopen (the migration): %v", err)
	}
	defer s.Close()
	got, err := s.AgentDefGet(ctx, "def_old")
	if err != nil || got.CodeAuthorClass != "" {
		t.Errorf("author %q (%v), want none recorded", got.CodeAuthorClass, err)
	}
	var seen []store.ActiveCodeDef
	if err := s.EachActiveCodeDef(ctx, func(d store.ActiveCodeDef) error { seen = append(seen, d); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0].Name != "old" || seen[0].Author != "" {
		t.Errorf("active code definitions = %+v, want the old one with no author", seen)
	}
}

// TestOperatorTokenDefCreate_IsUndoneWhenTheMarkCannotBeWritten: a second
// principal the store cannot remember does not come into being.
func TestOperatorTokenDefCreate_IsUndoneWhenTheMarkCannotBeWritten(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "mark.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.SetCodeAuthoringRule(func(principals, _ int) bool { return principals > 0 })
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER no_mark BEFORE INSERT ON code_authoring_closed BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{DefID: "def_t", Name: "t", TenantID: "acme", Subject: "t", TokenHash: "h"}); err == nil {
		t.Error("the token was created without the mark")
	}
	if _, err := s.OperatorTokenDefGet(ctx, "def_t"); err == nil {
		t.Error("the refused token is stored")
	}
}
