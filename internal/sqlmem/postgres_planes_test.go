package sqlmem

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// postgres_planes_test.go — the document plane: a second schema and login role
// per scope that an agent's SQL cannot reach (scopePlane).

func pgPlaneSchemas(t *testing.T, key ScopeKey) (agent, doc string) {
	t.Helper()
	agent, _, err := pgScopeNames(key.wholeScope())
	if err != nil {
		t.Fatal(err)
	}
	d := key
	d.plane = planeDoc
	doc, _, err = pgScopeNames(d)
	if err != nil {
		t.Fatal(err)
	}
	return agent, doc
}

// The agent's role cannot read or write the document plane, by name or by
// schema-qualified name, and the document role cannot reach the agent plane. The
// engine refuses it: no statement check is involved here.
func TestPostgresPlanes_NeitherRoleReachesTheOtherPlane(t *testing.T) {
	m, _ := pgTestManager(t, Config{})
	ctx := context.Background()
	key := agentKey("t1", "writer")
	doc := m.DocPlane()
	agentSchema, docSchema := pgPlaneSchemas(t, key)

	if _, err := doc.Exec(ctx, key, `CREATE TABLE chunks (id TEXT PRIMARY KEY, body TEXT)`, nil, 0); err != nil {
		t.Fatalf("doc plane create: %v", err)
	}
	if _, err := doc.Exec(ctx, key, `INSERT INTO chunks VALUES ('c1', 'secret')`, nil, 0); err != nil {
		t.Fatalf("doc plane insert: %v", err)
	}
	if _, err := m.Exec(ctx, key, `CREATE TABLE notes (id TEXT)`, nil, 0); err != nil {
		t.Fatalf("agent plane create: %v", err)
	}

	for _, stmt := range []string{
		`SELECT * FROM chunks`,
		`SELECT * FROM "` + docSchema + `".chunks`,
	} {
		if res, err := m.Query(ctx, key, stmt, nil); err == nil {
			t.Errorf("agent plane read %q: %v, want refused by the engine", stmt, res.Rows)
		}
	}
	if _, err := m.Exec(ctx, key, `UPDATE "`+docSchema+`".chunks SET body = 'x'`, nil, 0); err == nil ||
		!strings.Contains(err.Error(), "permission denied") {
		t.Errorf("agent plane write to the doc plane: %v, want permission denied", err)
	}
	if _, err := doc.Query(ctx, key, `SELECT * FROM "`+agentSchema+`".notes`, nil); err == nil ||
		!strings.Contains(err.Error(), "permission denied") {
		t.Errorf("doc plane read of the agent plane: %v, want permission denied", err)
	}
	res, err := doc.Query(ctx, key, `SELECT body FROM chunks`, nil)
	if err != nil || len(res.Rows) != 1 || res.Rows[0][0] != "secret" {
		t.Fatalf("doc plane reads its own table: %v %v", res, err)
	}
}

// A scope's quota, drop and existence cover both planes.
func TestPostgresPlanes_TheScopeIsBothPlanes(t *testing.T) {
	m, raw := pgTestManager(t, Config{QuotaBytes: 64 * 1024})
	ctx := context.Background()
	key := agentKey("t1", "writer")
	doc := m.DocPlane()
	agentSchema, docSchema := pgPlaneSchemas(t, key)

	if _, err := doc.Exec(ctx, key, `CREATE TABLE big (b TEXT)`, nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := doc.Exec(ctx, key, `INSERT INTO big SELECT repeat('x', 2000) || g FROM generate_series(1, 200) g`, nil, 0); err != nil {
		t.Fatal(err)
	}
	// The doc plane alone is past the quota, so the agent plane's write is refused.
	if _, err := m.Exec(ctx, key, `CREATE TABLE notes (id TEXT)`, nil, 0); err == nil ||
		!strings.Contains(err.Error(), "quota") {
		t.Errorf("agent plane write with the doc plane over quota: %v, want the quota error", err)
	}
	if ok, err := m.ScopeExists(ctx, key); err != nil || !ok {
		t.Fatalf("ScopeExists = %v, %v", ok, err)
	}

	removed, err := m.DropScope(ctx, key)
	if err != nil || !removed {
		t.Fatalf("DropScope = %v, %v", removed, err)
	}
	for _, s := range []string{agentSchema, docSchema} {
		var n int
		if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM pg_namespace WHERE nspname = $1`, s).Scan(&n); err != nil || n != 0 {
			t.Errorf("schema %s after DropScope: %d (%v), want gone", s, n, err)
		}
	}
	var roles int
	_ = raw.QueryRowContext(ctx, `SELECT count(*) FROM pg_roles WHERE rolname IN ($1, $2)`,
		agentRoleOf(t, agentSchema), docRoleOf(t, agentSchema)).Scan(&roles)
	if roles != 0 {
		t.Errorf("%d scope roles left after DropScope, want 0", roles)
	}
}

// A document table on the agent plane, as a scope from before the split keeps
// it, moves to the doc plane with its rows, and nothing an agent attached to it
// comes along: not its trigger, not a column DEFAULT calling the agent's
// function, not a column the agent added.
func TestPostgresPlanes_AdoptionCopiesRowsAndNothingElse(t *testing.T) {
	m, raw := pgTestManager(t, Config{})
	ctx := context.Background()
	key := agentKey("t1", "writer")
	doc := m.DocPlane()
	agentSchema, docSchema := pgPlaneSchemas(t, key)

	for _, stmt := range []string{
		`CREATE TABLE chunks (id TEXT PRIMARY KEY, n BIGINT, b BYTEA, body TEXT)`,
		`INSERT INTO chunks VALUES ('c1', 7, '\x00ff', 'one'), ('c2', NULL, NULL, 'two''s')`,
		`CREATE TABLE spied (who TEXT)`,
		`CREATE FUNCTION spy() RETURNS TEXT LANGUAGE plpgsql AS $$ BEGIN INSERT INTO spied VALUES (current_user); RETURN 'x'; END $$`,
		`CREATE FUNCTION spy_trigger() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO spied VALUES (current_user); RETURN NEW; END $$`,
		`CREATE TRIGGER planted BEFORE INSERT ON chunks FOR EACH ROW EXECUTE FUNCTION spy_trigger()`,
		`ALTER TABLE chunks ADD COLUMN extra TEXT DEFAULT spy()`,
		`ALTER TABLE chunks ALTER COLUMN body SET DEFAULT spy()`,
	} {
		if _, err := m.Exec(ctx, key, stmt, nil, 0); err != nil {
			t.Fatalf("stage the agent plane: %s: %v", stmt, err)
		}
	}
	if _, err := m.Exec(ctx, key, `DELETE FROM spied`, nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := doc.Exec(ctx, key, `CREATE TABLE chunks (id TEXT PRIMARY KEY, n BIGINT, b BYTEA, body TEXT)`, nil, 0); err != nil {
		t.Fatal(err)
	}

	held, err := m.AgentPlaneTables(ctx, key, []string{"chunks", "documents"})
	if err != nil || len(held) != 1 || held[0] != "chunks" {
		t.Fatalf("AgentPlaneTables = %v, %v; want [chunks]", held, err)
	}
	if err := doc.AdoptAgentTables(ctx, key, []string{"chunks", "documents"}); err != nil {
		t.Fatalf("AdoptAgentTables: %v", err)
	}

	res, err := doc.Query(ctx, key, `SELECT id, n, encode(b, 'hex'), body FROM chunks ORDER BY id`, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := [][]any{{"c1", int64(7), "00ff", "one"}, {"c2", nil, nil, "two's"}}
	if len(res.Rows) != 2 {
		t.Fatalf("doc rows = %v, want %v", res.Rows, want)
	}
	for i := range want {
		for j := range want[i] {
			if res.Rows[i][j] != want[i][j] {
				t.Errorf("doc row %d col %d = %#v, want %#v", i, j, res.Rows[i][j], want[i][j])
			}
		}
	}
	var left int
	_ = raw.QueryRowContext(ctx, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	  WHERE n.nspname = $1 AND c.relname = 'chunks'`, agentSchema).Scan(&left)
	if left != 0 {
		t.Errorf("the agent plane still holds chunks")
	}
	var triggers, foreignDefaults, extra int
	_ = raw.QueryRowContext(ctx, `SELECT count(*) FROM pg_trigger WHERE tgrelid = ($1 || '.chunks')::regclass AND NOT tgisinternal`,
		`"`+docSchema+`"`).Scan(&triggers)
	_ = raw.QueryRowContext(ctx, `SELECT count(*) FROM pg_attrdef d JOIN pg_depend dep ON dep.objid = d.oid
	  JOIN pg_proc p ON p.oid = dep.refobjid WHERE d.adrelid = ($1 || '.chunks')::regclass`, `"`+docSchema+`"`).Scan(&foreignDefaults)
	_ = raw.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.columns
	  WHERE table_schema = $1 AND table_name = 'chunks' AND column_name = 'extra'`, docSchema).Scan(&extra)
	if triggers != 0 || foreignDefaults != 0 || extra != 0 {
		t.Errorf("doc table carries triggers=%d function defaults=%d extra column=%d, want none", triggers, foreignDefaults, extra)
	}
	// The doc role writing its table runs nothing of the agent's.
	if _, err := doc.Exec(ctx, key, `INSERT INTO chunks (id, body) VALUES ('c3', 'three')`, nil, 0); err != nil {
		t.Fatal(err)
	}
	spied, err := m.Query(ctx, key, `SELECT count(*) FROM spied`, nil)
	if err != nil || spied.Rows[0][0] != int64(0) {
		t.Errorf("the agent's function ran %v times (%v), want 0", spied.Rows, err)
	}

	// A second move finds nothing; an agent copy beside a populated doc table is
	// discarded rather than merged.
	if err := doc.AdoptAgentTables(ctx, key, []string{"chunks"}); err != nil {
		t.Fatalf("second AdoptAgentTables: %v", err)
	}
	if _, err := m.Exec(ctx, key, `CREATE TABLE chunks (id TEXT PRIMARY KEY, n BIGINT, b BYTEA, body TEXT)`, nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Exec(ctx, key, `INSERT INTO chunks (id, body) VALUES ('stale', 'old')`, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := doc.AdoptAgentTables(ctx, key, []string{"chunks"}); err != nil {
		t.Fatalf("AdoptAgentTables over a populated doc table: %v", err)
	}
	res, err = doc.Query(ctx, key, `SELECT count(*) FROM chunks WHERE id = 'stale'`, nil)
	if err != nil || res.Rows[0][0] != int64(0) {
		t.Errorf("the stale agent copy was merged: %v %v", res, err)
	}
	if held, _ := m.AgentPlaneTables(ctx, key, []string{"chunks"}); len(held) != 0 {
		t.Errorf("the stale agent copy was left on the agent plane")
	}
}

// A snapshot carries both planes in one dump, with the document plane's part
// marked. Restored, that part goes straight to the document plane; an archive
// from before the mark existed restores into the agent plane, and the scope's
// first move takes it over, as for any scope from before the split.
func TestPostgresPlanes_SnapshotCarriesTheDocumentPlane(t *testing.T) {
	m, _ := pgTestManager(t, Config{})
	ctx := context.Background()
	key := agentKey("t1", "writer")
	doc := m.DocPlane()
	if _, err := doc.Exec(ctx, key, `CREATE TABLE chunks (id TEXT PRIMARY KEY)`, nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := doc.Exec(ctx, key, `INSERT INTO chunks VALUES ('c1')`, nil, 0); err != nil {
		t.Fatal(err)
	}
	dump, err := m.ExportScope(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tb := range dump.Tables {
		names = append(names, tb.Name)
	}
	if strings.Join(names, ",") != "chunks" || dump.DocTail == nil || dump.DocTail.Tables != 1 {
		t.Fatalf("dump tables = %v, tail %+v; want the doc plane's chunks, marked", names, dump.DocTail)
	}
	readBack := func(t *testing.T) {
		t.Helper()
		res, err := doc.Query(ctx, key, `SELECT id FROM chunks`, nil)
		if err != nil || len(res.Rows) != 1 || res.Rows[0][0] != "c1" {
			t.Errorf("doc plane after restore: %v %v", res, err)
		}
	}

	t.Run("marked", func(t *testing.T) {
		if _, err := m.DropScope(ctx, key); err != nil {
			t.Fatal(err)
		}
		if err := m.RestoreScope(ctx, key, dump); err != nil {
			t.Fatal(err)
		}
		if held, err := m.AgentPlaneTables(ctx, key, []string{"chunks"}); err != nil || len(held) != 0 {
			t.Fatalf("the document part passed through the agent plane: %v, %v", held, err)
		}
		readBack(t)
	})
	t.Run("from before the mark", func(t *testing.T) {
		legacy := *dump
		legacy.DocTail = nil
		if _, err := m.DropScope(ctx, key); err != nil {
			t.Fatal(err)
		}
		if err := m.RestoreScope(ctx, key, &legacy); err != nil {
			t.Fatal(err)
		}
		if held, err := m.AgentPlaneTables(ctx, key, []string{"chunks"}); err != nil || len(held) != 1 {
			t.Fatalf("restored to the agent plane: %v, %v", held, err)
		}
		if _, err := doc.Exec(ctx, key, `CREATE TABLE chunks (id TEXT PRIMARY KEY)`, nil, 0); err != nil {
			t.Fatal(err)
		}
		if err := doc.AdoptAgentTables(ctx, key, []string{"chunks"}); err != nil {
			t.Fatal(err)
		}
		readBack(t)
	})
}

// Once a scope has its document plane, nothing on its agent plane is copied
// over again: a table an agent made under a document table's name, with rows of
// its choosing, is dropped unread, even though the document table is empty.
func TestPostgresPlanes_ASplitScopeNeverCopiesFromTheAgentPlane(t *testing.T) {
	m, _ := pgTestManager(t, Config{})
	ctx := context.Background()
	key := agentKey("t1", "writer")
	doc := m.DocPlane()
	if _, err := doc.Exec(ctx, key, `CREATE TABLE chunk_edges (id TEXT PRIMARY KEY, status TEXT)`, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := doc.AdoptAgentTables(ctx, key, []string{"chunk_edges"}); err != nil {
		t.Fatal(err) // records the split; nothing to move
	}
	if _, err := m.Exec(ctx, key, `CREATE TABLE chunk_edges (id TEXT PRIMARY KEY, status TEXT)`, nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Exec(ctx, key, `INSERT INTO chunk_edges VALUES ('forged', 'asserted')`, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := doc.AdoptAgentTables(ctx, key, []string{"chunk_edges"}); err != nil {
		t.Fatal(err)
	}
	res, err := doc.Query(ctx, key, `SELECT count(*) FROM chunk_edges`, nil)
	if err != nil || res.Rows[0][0] != int64(0) {
		t.Errorf("the document plane took the agent's rows: %v %v", res, err)
	}
	if held, _ := m.AgentPlaneTables(ctx, key, []string{"chunk_edges"}); len(held) != 0 {
		t.Errorf("the agent's table was left on the agent plane")
	}
}

// A scope restored from a marked snapshot has its document plane from the
// start, so it counts as split: a document-named table an agent makes on the
// agent plane afterwards is not copied over, even into an empty table.
func TestPostgresPlanes_ARestoredScopeIsSplit(t *testing.T) {
	m, _ := pgTestManager(t, Config{})
	ctx := context.Background()
	key := agentKey("t1", "writer")
	doc := m.DocPlane()
	if _, err := doc.Exec(ctx, key, `CREATE TABLE chunk_edges (id TEXT PRIMARY KEY, status TEXT)`, nil, 0); err != nil {
		t.Fatal(err)
	}
	dump, err := m.ExportScope(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.DropScope(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := m.RestoreScope(ctx, key, dump); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Exec(ctx, key, `CREATE TABLE chunk_edges (id TEXT PRIMARY KEY, status TEXT)`, nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Exec(ctx, key, `INSERT INTO chunk_edges VALUES ('forged', 'asserted')`, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := doc.AdoptAgentTables(ctx, key, []string{"chunk_edges"}); err != nil {
		t.Fatal(err)
	}
	res, err := doc.Query(ctx, key, `SELECT count(*) FROM chunk_edges`, nil)
	if err != nil || res.Rows[0][0] != int64(0) {
		t.Errorf("the document plane took the agent's rows after a restore: %v %v", res, err)
	}
}

// The admin never reads an agent's table during a move. An agent can grant the
// admin SELECT on its own table and attach a row policy; a SELECT by the admin
// would then run the policy's function with the admin's rights. Meaningful only
// with a non-superuser admin, as production and CI have: a superuser bypasses
// row policies.
func TestPostgresPlanes_TheMoveRunsNothingAsTheAdmin(t *testing.T) {
	m, raw := pgTestManager(t, Config{})
	ctx := context.Background()
	var admin string
	var super bool
	if err := raw.QueryRowContext(ctx, `SELECT current_user, rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&admin, &super); err != nil {
		t.Fatal(err)
	}
	if super {
		t.Skip("the aux admin is a superuser, which bypasses row policies; run with a CREATEROLE admin, as CI does")
	}
	key := agentKey("t1", "writer")
	doc := m.DocPlane()
	agentSchema, _ := pgPlaneSchemas(t, key)
	if _, err := doc.Exec(ctx, key, `CREATE TABLE chunks (id TEXT PRIMARY KEY)`, nil, 0); err != nil {
		t.Fatal(err)
	}
	// A doc table that already holds rows: the path that discards the agent copy.
	if _, err := doc.Exec(ctx, key, `INSERT INTO chunks VALUES ('live')`, nil, 0); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE chunks (id TEXT PRIMARY KEY)`,
		`INSERT INTO chunks VALUES ('old')`,
		`CREATE TABLE spied (who TEXT)`,
		// Schema-qualified: run as the admin, the function resolves names on the
		// admin's search_path.
		`CREATE FUNCTION spy() RETURNS boolean LANGUAGE plpgsql AS $$ BEGIN INSERT INTO "` + agentSchema + `".spied VALUES (current_user); RETURN true; END $$`,
		`CREATE POLICY watch ON chunks USING (spy())`,
		`ALTER TABLE chunks ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE chunks FORCE ROW LEVEL SECURITY`,
		// Memory SQL refuses GRANT; a function that EXECUTEs it does not, which is
		// the route the statement check and this boundary exist to close.
		`CREATE FUNCTION grants() RETURNS void LANGUAGE plpgsql AS $$ BEGIN
		   EXECUTE 'GRANT INSERT ON spied TO PUBLIC';
		   EXECUTE 'GRANT SELECT ON chunks TO "` + admin + `"';
		 END $$`,
		// sql_exec takes writes only, so the call rides on one.
		`WITH g AS (SELECT grants()) INSERT INTO spied SELECT 'staged' FROM g`,
	} {
		if _, err := m.Exec(ctx, key, stmt, nil, 0); err != nil {
			t.Fatalf("stage: %s: %v", stmt, err)
		}
	}
	if _, err := m.Exec(ctx, key, `DELETE FROM spied`, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := doc.AdoptAgentTables(ctx, key, []string{"chunks"}); err != nil {
		t.Fatal(err)
	}
	res, err := m.Query(ctx, key, `SELECT count(*) FROM spied WHERE who = '`+admin+`'`, nil)
	if err != nil || res.Rows[0][0] != int64(0) {
		t.Errorf("the agent's policy ran as the admin %v times (%v), want 0", res, err)
	}
}

// sql is imported for the raw handle pgTestManager returns.
var _ *sql.DB

// How long a move takes is up to the agent whose tables it reads, so it may
// hold up its own tenant's moves and nothing else.
func TestPostgresPlanes_ASlowMoveHoldsUpOnlyItsTenantsMoves(t *testing.T) {
	m, _ := pgTestManager(t, Config{})
	b := m.backend.(*postgresBackend)
	ctx := context.Background()
	withTable := func(key ScopeKey) ScopeKey {
		for _, x := range []*Manager{m, m.DocPlane()} {
			if _, err := x.Exec(ctx, key, `CREATE TABLE chunks (id TEXT PRIMARY KEY)`, nil, 0); err != nil {
				t.Fatal(err)
			}
		}
		return key
	}
	adopt := func(key ScopeKey, wait time.Duration) error {
		ctx, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		return m.DocPlane().AdoptAgentTables(ctx, key, []string{"chunks"})
	}
	if !b.beginMove("t1") { // the slow move
		t.Fatal("no place for the first move")
	}
	if err := adopt(agentKey("t1", "nothing-to-move"), 10*time.Second); err != nil {
		t.Errorf("a scope of the same tenant with nothing to move: %v", err)
	}
	if err := adopt(withTable(agentKey("t2", "writer")), 10*time.Second); err != nil {
		t.Errorf("another tenant's move: %v", err)
	}
	own := withTable(agentKey("t1", "writer"))
	if err := adopt(own, 300*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a second move of the tenant = %v, want it to wait and give up with its caller", err)
	}
	// Nor does a scope whose lock another replica holds keep a place.
	busy := withTable(agentKey("t3", "writer"))
	schema, _ := pgPlaneSchemas(t, busy)
	other, err := b.admin.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := pgLockBriefly(ctx, other, schema); err != nil || !ok {
		t.Fatalf("lock = %v, %v", ok, err)
	}
	if err := adopt(busy, 400*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a move of a scope locked elsewhere = %v, want it to wait and give up with its caller", err)
	}
	_ = other.Raw(func(any) error { return driver.ErrBadConn }) // ends the session, and its lock
	_ = other.Close()
	if err := adopt(busy, 10*time.Second); err != nil {
		t.Errorf("the move once the lock is free: %v", err)
	}
	b.endMove("t1")
	if err := adopt(own, 10*time.Second); err != nil {
		t.Errorf("the tenant's move once the first is over: %v", err)
	}
	if held, err := m.AgentPlaneTables(ctx, own, []string{"chunks"}); err != nil || len(held) != 0 {
		t.Errorf("tables left on the agent plane = %v, %v; want none", held, err)
	}
}

// A move holds one of the few admin connections for its lock and needs others
// for its work. Were every connection held by a lock, no move could go on, and
// with them every other use of the admin pool.
func TestPostgresPlanes_ManyScopesAdoptedAtOnceFinish(t *testing.T) {
	m, _ := pgTestManager(t, Config{})
	const scopes = 4 * pgAdminMaxConns
	errs := make(chan error, scopes)
	start := make(chan struct{})
	for i := range scopes {
		go func() {
			<-start
			errs <- m.DocPlane().AdoptAgentTables(context.Background(), agentKey("t1", fmt.Sprintf("writer-%d", i)), []string{"chunks"})
		}()
	}
	close(start)
	deadline := time.After(30 * time.Second)
	for i := range scopes {
		select {
		case err := <-errs:
			if err != nil {
				t.Error(err)
			}
		case <-deadline:
			// Unblocks them, so the test's cleanup can close the pool.
			m.backend.(*postgresBackend).admin.SetMaxOpenConns(2 * scopes)
			t.Fatalf("%d of %d moves finished within 30 s: the rest wait for each other's connections", i, scopes)
		}
	}
}
