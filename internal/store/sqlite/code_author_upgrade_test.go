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
