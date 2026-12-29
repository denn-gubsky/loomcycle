package sqlite

import (
	"context"
	"path/filepath"
	"testing"
)

// TestMigrate_AnExistingVolumeReadsWithAnUnrecordedCreator: a volume made
// before the creator was kept is nobody's in particular, never "nobody's", so
// only an operator may remove it. Mirrors postgres 0194.
func TestMigrate_AnExistingVolumeReadsWithAnUnrecordedCreator(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy_volume.db")
	ctx := context.Background()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`ALTER TABLE volume_defs DROP COLUMN creator_subject`,
		`ALTER TABLE volume_defs DROP COLUMN creator_class`,
		`INSERT INTO volume_defs(tenant_id, name, definition, created_at, updated_at) VALUES ('acme', 'old', '{"path":"/x","mode":"rw"}', 1, 1)`,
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
	r, err := s.VolumeDefGetByName(ctx, "acme", "old")
	if err != nil || r.Creator.Recorded() || r.Creator.Subject != nil {
		t.Errorf("creator %+v (%v), want unrecorded", r.Creator, err)
	}
}
