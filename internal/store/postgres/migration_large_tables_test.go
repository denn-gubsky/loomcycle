package postgres

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// largeTables grow with use and are never small on a busy deployment. While a
// migration builds an index on one, rewrites it or updates its rows, the boot
// waits and so does every write to it: hours, on a table of 100M rows.
var largeTables = []string{"events", "runs", "sessions", "token_usage", "memory", "memory_embeddings", "channel_messages"}

// largeTablesCheckedAfter is the last migration written before the rule.
const largeTablesCheckedAfter = 200

var (
	sqlComment = regexp.MustCompile(`(?s)--[^\n]*|/\*.*?\*/`)
	sqlFunc    = regexp.MustCompile(`(?is)\bCREATE\s+(?:OR\s+REPLACE\s+)?FUNCTION\b[^;]*?\$\w*\$.*?\$\w*\$`)
	sqlSpace   = regexp.MustCompile(`\s+`)
	onLarge    = `(?:ONLY )?(?:"?PUBLIC"?\.)?"?(?:` + strings.ToUpper(strings.Join(largeTables, "|")) + `)"?(?:[ (;]|$)`

	createIndexOnLarge = regexp.MustCompile(`\bCREATE (?:UNIQUE )?INDEX .*?\bON ` + onLarge)
	writeLarge         = regexp.MustCompile(`\b(?:UPDATE|DELETE FROM|MERGE INTO) ` + onLarge)
	copyIntoLarge      = regexp.MustCompile(`\bINSERT INTO ` + onLarge + `.*\bSELECT\b`)
	repackLarge        = regexp.MustCompile(`\b(?:CLUSTER|VACUUM FULL|REINDEX TABLE) ` + onLarge)
	alterLarge         = regexp.MustCompile(`\bALTER TABLE (?:IF EXISTS )?` + onLarge)

	changesType   = regexp.MustCompile(`\bALTER (?:COLUMN )?\S+ (?:SET DATA )?TYPE\b`)
	setsNotNull   = regexp.MustCompile(`\bSET NOT NULL\b`)
	filledColumn  = regexp.MustCompile(`\bADD (?:COLUMN )?.*(?:\bSTORED\b|\b(?:BIG|SMALL)?SERIAL\b|\bAS IDENTITY\b|\bDEFAULT \(?(?:GEN_RANDOM_UUID|UUID_GENERATE_\w+|RANDOM|CLOCK_TIMESTAMP|NEXTVAL)\()`)
	addsKey       = regexp.MustCompile(`\bADD .*(?:\bPRIMARY KEY\b|\bUNIQUE\b|\bEXCLUDE\b)`)
	usesIndex     = regexp.MustCompile(`\bUSING INDEX\b`)
	addsCheck     = regexp.MustCompile(`\bADD .*(?:\bCHECK ?\(|\bFOREIGN KEY\b|\bREFERENCES\b)`)
	notValid      = regexp.MustCompile(`\bNOT VALID\b`)
	movesTheTable = regexp.MustCompile(`\bSET (?:LOGGED|UNLOGGED|TABLESPACE)\b`)
)

// largeTableWork returns what a migration's text does to a large table that takes
// time in proportion to its size, one line for each statement.
func largeTableWork(text string) []string {
	var out []string
	text = sqlComment.ReplaceAllString(text, " ")
	text = sqlFunc.ReplaceAllString(text, " ") // its statements run later, for the rows a trigger names
	for _, stmt := range strings.Split(text, ";") {
		stmt = strings.ToUpper(strings.TrimSpace(sqlSpace.ReplaceAllString(stmt, " ")))
		why := ""
		switch {
		case createIndexOnLarge.MatchString(stmt):
			why = "builds an index"
		case writeLarge.MatchString(stmt), copyIntoLarge.MatchString(stmt):
			why = "writes rows in bulk"
		case repackLarge.MatchString(stmt):
			why = "rewrites the table"
		case alterLarge.MatchString(stmt):
			switch {
			case changesType.MatchString(stmt), filledColumn.MatchString(stmt), movesTheTable.MatchString(stmt):
				why = "rewrites the table"
			case addsKey.MatchString(stmt) && !usesIndex.MatchString(stmt):
				why = "builds an index"
			case setsNotNull.MatchString(stmt), addsCheck.MatchString(stmt) && !notValid.MatchString(stmt):
				why = "reads the whole table under a lock that blocks everyone"
			}
		}
		if why != "" {
			out = append(out, why+": "+stmt)
		}
	}
	return out
}

// TestMigrations_LargeTablesTakeNoWorkInProportionToTheirSize holds every new
// migration to the policy in docs/MULTI-REPLICA.md, "Rules for a new migration".
func TestMigrations_LargeTablesTakeNoWorkInProportionToTheirSize(t *testing.T) {
	name := regexp.MustCompile(`^(\d+)_[a-z0-9_]+\.up\.sql$`)
	entries, err := migrationsFS.ReadDir(migrationsSubdir)
	if err != nil {
		t.Fatal(err)
	}
	var older int
	for _, e := range entries {
		m := name.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		text, err := migrationsFS.ReadFile(migrationsSubdir + "/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		work := largeTableWork(string(text))
		if v, _ := strconv.Atoi(m[1]); v <= largeTablesCheckedAfter {
			older += len(work)
			continue
		}
		for _, w := range work {
			t.Errorf("%s %s\nOn a large table a migration may only add columns and other work that does not grow with the table. "+
				"See docs/MULTI-REPLICA.md, \"Rules for a new migration\".", e.Name(), w)
		}
	}
	// The migrations before the rule do such work. Finding none means the check
	// reads nothing.
	if older == 0 {
		t.Error("the check found no work on a large table in the older migrations, which have some")
	}
}

func TestLargeTableWork(t *testing.T) {
	refused := map[string]string{
		"CREATE INDEX IF NOT EXISTS a ON runs (started_at) WHERE status = 'running'": "builds an index",
		"create unique index concurrently a\n  on public.events using btree (id)":    "builds an index",
		`CREATE INDEX a ON "memory"(key)`:                                            "builds an index",
		"ALTER TABLE runs ADD CONSTRAINT u UNIQUE (id)":                              "builds an index",
		"UPDATE sessions SET a = 1":                                                  "writes rows in bulk",
		"DO $$ BEGIN\n UPDATE ONLY memory SET a = 1; END $$":                         "writes rows in bulk",
		"WITH x AS (SELECT 1) DELETE FROM events WHERE id IN (SELECT 1)":             "writes rows in bulk",
		"INSERT INTO token_usage (a) SELECT a FROM old":                              "writes rows in bulk",
		"ALTER TABLE events ALTER COLUMN id TYPE bigint":                             "rewrites the table",
		"ALTER TABLE events ALTER id SET DATA TYPE bigint":                           "rewrites the table",
		"ALTER TABLE runs ADD COLUMN u uuid DEFAULT gen_random_uuid()":               "rewrites the table",
		"ALTER TABLE memory ADD COLUMN t tsvector GENERATED ALWAYS AS (x) STORED":    "rewrites the table",
		"ALTER TABLE IF EXISTS runs ALTER COLUMN a SET NOT NULL":                     "reads the whole table",
		"ALTER TABLE runs ADD CONSTRAINT c CHECK (a > 0)":                            "reads the whole table",
	}
	for sql, why := range refused {
		if got := largeTableWork(sql + ";"); len(got) != 1 || !strings.HasPrefix(got[0], why) {
			t.Errorf("%q = %q, want one line starting %q", sql, got, why)
		}
	}
	allowed := []string{
		"ALTER TABLE runs ADD COLUMN IF NOT EXISTS a TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE runs ADD COLUMN a TIMESTAMPTZ DEFAULT now()",
		"ALTER TABLE runs ADD CONSTRAINT c CHECK (a > 0) NOT VALID",
		"ALTER TABLE runs ADD CONSTRAINT u UNIQUE USING INDEX runs_u",
		"INSERT INTO sessions (id) VALUES ('a')",
		"CREATE INDEX a ON runs_archive (id)",
		"CREATE INDEX runs ON memory_scopes (id)",
		"UPDATE channel_cursors SET a = (SELECT max(id) FROM events)",
		"-- CREATE INDEX a ON runs (id);\n/* UPDATE runs SET a = 1; */ SELECT 1",
		"DROP INDEX IF EXISTS runs_old",
		"CREATE OR REPLACE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN UPDATE sessions SET a = 1; END $$",
	}
	for _, sql := range allowed {
		if got := largeTableWork(sql + ";"); len(got) != 0 {
			t.Errorf("%q = %q, want nothing", sql, got)
		}
	}
}
