package sqlmem

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A snapshot's schema statements run on the runtime's own connection, so a dump
// carrying anything but single CREATE statements is refused before any of it runs.
func TestRestoreScope_RefusesADumpStatementThatIsNotACreate(t *testing.T) {
	ctx := context.Background()
	for name, stmt := range map[string]string{
		"vacuum into":      `VACUUM INTO '%s'`,
		"attach":           `ATTACH DATABASE '%s' AS other`,
		"pragma":           `PRAGMA user_version = 7`,
		"second in line":   `CREATE TABLE b (x TEXT); ATTACH DATABASE '%s' AS other`,
		"behind comment":   `/* CREATE */ VACUUM INTO '%s'`,
		"trigger body":     `CREATE TRIGGER tr AFTER INSERT ON a BEGIN DELETE FROM a; END`,
		"data, not schema": `INSERT INTO a VALUES ('planted')`,
		"drop":             `DROP TABLE a`,
	} {
		for _, post := range []bool{false, true} {
			m := newTestManager(t, Config{})
			key := agentKey("t1", "ddl")
			outside := filepath.Join(t.TempDir(), "outside.db")
			dump := &ScopeDump{DDL: []string{`CREATE TABLE a (x TEXT)`}}
			bad := strings.Replace(stmt, "%s", outside, 1)
			if post {
				dump.PostDDL = []string{bad}
			} else {
				dump.DDL = append(dump.DDL, bad)
			}
			if err := m.RestoreScope(ctx, key, dump); err == nil {
				t.Errorf("%s (post=%v): the restore took it", name, post)
			}
			if _, err := os.Stat(outside); !os.IsNotExist(err) {
				t.Errorf("%s (post=%v): a file outside the scope was created", name, post)
			}
			if keys, err := m.ListScopes(ctx); err != nil || len(keys) != 0 {
				t.Errorf("%s (post=%v): the refused dump left scopes %v, %v", name, post, keys, err)
			}
		}
	}
}
