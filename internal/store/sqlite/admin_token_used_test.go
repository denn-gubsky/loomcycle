package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TestMigrate_AnAdminTokenFromBeforeTheMarkLeavesIt: opening a store of an
// earlier release marks it when it holds an admin token row, a retired one
// included, and only then. Mirrors postgres 0201.
func TestMigrate_AnAdminTokenFromBeforeTheMarkLeavesIt(t *testing.T) {
	for _, tc := range []struct {
		name, scope string
		want        bool
	}{
		{"a retired admin token", auth.ScopeAdmin, true},
		{"only a user token", auth.ScopeRunsCreate, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "legacy_tokens.db")
			s, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{DefID: "def_old", Name: "old", TenantID: "acme", Subject: "old",
				TokenHash: "h", AllowedScopes: []string{tc.scope}, RetiredAt: time.Now().Add(-time.Hour)}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.ExecContext(ctx, `DROP TABLE admin_token_used`); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if s, err = Open(path); err != nil {
				t.Fatalf("reopen (the migration): %v", err)
			}
			defer s.Close()
			// Without the row, only the mark can answer.
			if _, err := s.db.ExecContext(ctx, `DELETE FROM operator_token_defs`); err != nil {
				t.Fatal(err)
			}
			if got, err := s.OperatorTokenDefAdminEverStored(ctx); err != nil || got != tc.want {
				t.Errorf("ever stored = %v (%v), want %v", got, err, tc.want)
			}
		})
	}
}

// TestOperatorTokenDefCreate_IsUndoneWhenTheAdminMarkCannotBeWritten: an admin
// token the store cannot remember does not come into being.
func TestOperatorTokenDefCreate_IsUndoneWhenTheAdminMarkCannotBeWritten(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "mark.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER no_mark BEFORE INSERT ON admin_token_used BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{DefID: "def_t", Name: "t", TenantID: "acme", Subject: "t",
		TokenHash: "h", AllowedScopes: []string{auth.ScopeAdmin}}); err == nil {
		t.Error("the admin token was created without the mark")
	}
	if _, err := s.OperatorTokenDefGet(ctx, "def_t"); err == nil {
		t.Error("the refused token is stored")
	}
}
