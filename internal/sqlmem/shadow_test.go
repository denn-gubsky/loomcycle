package sqlmem

import "testing"

// TestShadowBypass_RefusesWhatReadsPastAView: with a table shadowed, its
// schema-qualified name, the engines' column statistics and (postgres) a function that
// runs SQL given as text are refused; an alias's column (c.chunk_id) and a name inside a
// string literal are not.
func TestShadowBypass_RefusesWhatReadsPastAView(t *testing.T) {
	views := []ShadowView{{Name: "chunks"}, {Name: "chunk_revisions"}}
	for _, tc := range []struct {
		sql     string
		d       dialect
		refused bool
	}{
		{"SELECT title FROM main.chunks", dialectSQLite, true},
		{`SELECT title FROM "main"."chunks"`, dialectSQLite, true},
		{"SELECT title FROM main . chunks", dialectSQLite, true},
		{"SELECT title FROM main./* x */chunks", dialectSQLite, true},
		{"SELECT body FROM s.chunk_revisions", dialectPostgres, true},
		{"SELECT * FROM sqlite_stat4", dialectSQLite, true},
		{"SELECT most_common_vals FROM pg_stats", dialectPostgres, true},
		{"SELECT query_to_xml('SELECT 1', true, false, '')", dialectPostgres, true},
		{`SELECT "ts_stat"('SELECT 1')`, dialectPostgres, true},
		{"SELECT c.id, c.chunk_id FROM chunks c JOIN chunk_revisions r ON r.chunk_id = c.id", dialectSQLite, false},
		{"SELECT 'see main.chunks' FROM chunks", dialectSQLite, false},
		{"SELECT query_to_xml FROM chunks", dialectSQLite, false},
	} {
		err := shadowBypass(tc.sql, views, tc.d)
		if (err != nil) != tc.refused {
			t.Errorf("%s: err = %v, want refused %v", tc.sql, err, tc.refused)
		}
	}
}
