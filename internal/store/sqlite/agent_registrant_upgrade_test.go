package sqlite

import (
	"context"
	"path/filepath"
	"testing"
)

// TestMigrate_AnExistingRegistrationReadsAsUnrecorded: an agent
// registered before the record was kept is nobody's in particular, never
// "nobody's", so only an operator may remove it. Mirrors postgres 0198.
func TestMigrate_AnExistingRegistrationReadsAsUnrecorded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy_registration.db")
	ctx := context.Background()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`ALTER TABLE dynamic_agents DROP COLUMN creator_subject`,
		`ALTER TABLE dynamic_agents DROP COLUMN creator_class`,
		`INSERT INTO dynamic_agents(tenant_id, name, definition, created_at, expires_at) VALUES ('acme', 'old', '{}', 1, 0)`,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(path); err != nil {
		t.Fatalf("reopen (the migration): %v", err)
	}
	defer s.Close()
	r, err := s.DynamicAgentGet(ctx, "acme", "old")
	if err != nil || r.Creator.Recorded() || r.Creator.Subject != nil {
		t.Errorf("creator %+v (%v), want unrecorded", r.Creator, err)
	}
}
