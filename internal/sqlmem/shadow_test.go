package sqlmem

import "testing"

// TestShadowBypass_RefusesWhatReadsPastAView: with tables shadowed, a qualified name of
// one — in every quoting form either engine reads, with comments or spaces between the
// parts — a qualified name under a schema of the plane, the engines' column statistics
// and (postgres) a function that runs SQL given as text are refused; an alias's column
// (c.chunk_id) and a name inside a string literal are not.
func TestShadowBypass_RefusesWhatReadsPastAView(t *testing.T) {
	views := []ShadowView{{Name: "chunks"}, {Name: "chunk_revisions"}}
	lite, pg := []string{"main", "temp"}, []string{"t_0123abcd"}
	for _, tc := range []struct {
		sql     string
		d       dialect
		schemas []string
		refused bool
	}{
		{"SELECT title FROM main.chunks", dialectSQLite, lite, true},
		{`SELECT title FROM "main"."chunks"`, dialectSQLite, lite, true},
		{"SELECT title FROM [main].[chunks]", dialectSQLite, lite, true},
		{"SELECT title FROM `main`.`chunks`", dialectSQLite, lite, true},
		{"SELECT title FROM 'main'.'chunks'", dialectSQLite, lite, true},
		{"SELECT title FROM MAIN . CHUNKS", dialectSQLite, lite, true},
		{"SELECT title FROM main/* x */./* y */chunks", dialectSQLite, lite, true},
		{"SELECT title FROM main -- x\n.chunks", dialectSQLite, lite, true},
		{"SELECT * FROM main.some_future_table", dialectSQLite, lite, true},
		{"SELECT * FROM temp.chunks", dialectSQLite, lite, true},
		{"SELECT body FROM t_0123abcd.chunk_revisions", dialectPostgres, pg, true},
		{`SELECT body FROM "t_0123abcd"."chunk_revisions"`, dialectPostgres, pg, true},
		{`SELECT * FROM "t_0123abcd".other`, dialectPostgres, pg, true},
		{"SELECT * FROM pg_temp_3.chunks", dialectPostgres, pg, true},
		{"SELECT * FROM sqlite_stat4", dialectSQLite, lite, true},
		{"SELECT data FROM sqlite_dbpage", dialectSQLite, lite, true},
		{`SELECT data FROM "Sqlite_DbPage"('main')`, dialectSQLite, lite, true},
		{"SELECT payload FROM dbstat", dialectSQLite, lite, true},
		{"SELECT sql FROM sqlite_schema", dialectSQLite, lite, true},
		{"SELECT * FROM pragma_table_info('chunks')", dialectSQLite, lite, true},
		{`SELECT * FROM "sqlite_stat1"`, dialectSQLite, lite, true},
		{"SELECT most_common_vals FROM pg_stats", dialectPostgres, pg, true},
		{"SELECT query_to_xml('SELECT 1', true, false, '')", dialectPostgres, pg, true},
		{`SELECT "ts_stat"('SELECT 1')`, dialectPostgres, pg, true},
		{"SELECT c.id, c.chunk_id FROM chunks c JOIN chunk_revisions r ON r.chunk_id = c.id", dialectSQLite, lite, false},
		{"SELECT c.id, m.subject FROM chunks c LEFT JOIN chunk_memory_meta m ON m.chunk_id = c.id", dialectPostgres, pg, false},
		{"SELECT 'see main.chunks' FROM chunks", dialectPostgres, pg, false},
		{"SELECT query_to_xml FROM chunks", dialectSQLite, lite, false},
	} {
		_, err := shadowBypass(tc.sql, views, tc.d, tc.schemas)
		if (err != nil) != tc.refused {
			t.Errorf("%s: err = %v, want refused %v", tc.sql, err, tc.refused)
		}
	}
}
