package sqlmem

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// RFC HY: per-installation scope names, and the offline commands that move a
// database between the legacy and the new names. Every test here runs in
// scratch databases of its own, so it controls the database's names version.

// scratchInstall is one scratch SQL Memory database at a chosen names version.
type scratchInstall struct {
	dsn, name string
	admin     *sql.DB
}

// newScratchInstall makes an empty scratch database and sets its names version
// (1 = an install from before RFC HY).
func newScratchInstall(t *testing.T, version int) scratchInstall {
	t.Helper()
	dsn, name, admin := pgScratchDB(t)
	ctx := context.Background()
	if err := ensureMetaTable(ctx, admin); err != nil {
		t.Fatalf("meta tables: %v", err)
	}
	if _, err := admin.ExecContext(ctx, `UPDATE sqlmem_meta.installation SET names_version = $1`, version); err != nil {
		t.Fatalf("set names version: %v", err)
	}
	t.Cleanup(func() { dropScratchScopeRoles(t, dsn) })
	return scratchInstall{dsn: dsn, name: name, admin: admin}
}

// dropScratchScopeRoles drops the scope roles the scratch database recorded, so
// the cluster is left clean. Registered after pgScratchDB, so it runs before
// the database is dropped; the schemas go first so DROP ROLE has nothing left.
func dropScratchScopeRoles(t *testing.T, dsn string) {
	ctx := context.Background()
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		return
	}
	defer func() { _ = admin.Close() }()
	rows, err := admin.QueryContext(ctx,
		`SELECT nspname FROM pg_namespace WHERE nspname ~ '^sqlmem_(s|d)2?_[0-9a-f]{32}$'`)
	if err == nil {
		var names []string
		for rows.Next() {
			var n string
			if rows.Scan(&n) == nil {
				names = append(names, n)
			}
		}
		rows.Close()
		for _, n := range names {
			_, _ = admin.ExecContext(ctx, `DROP SCHEMA IF EXISTS `+q(n)+` CASCADE`)
		}
	}
	rows, err = admin.QueryContext(ctx, `SELECT role_name FROM sqlmem_meta.scope_roles`)
	if err != nil {
		return
	}
	var roles []string
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			roles = append(roles, n)
		}
	}
	rows.Close()
	for _, r := range roles {
		_, _ = admin.ExecContext(ctx, `DROP OWNED BY `+q(r))
		_, _ = admin.ExecContext(ctx, `DROP ROLE IF EXISTS `+q(r))
	}
}

func (s scratchInstall) open(t *testing.T) *Manager {
	t.Helper()
	m, err := NewPostgres(context.Background(), Config{PgDSN: s.dsn, StatementTimeoutMS: 30000, MaxRows: 100})
	if err != nil {
		t.Fatalf("NewPostgres on %s: %v", s.name, err)
	}
	return m
}

func (s scratchInstall) installation(t *testing.T) pgInstallation {
	t.Helper()
	in, err := readInstallation(context.Background(), s.admin)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func (s scratchInstall) schemaExists(t *testing.T, name string) bool {
	t.Helper()
	var ok bool
	if err := s.admin.QueryRowContext(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, name).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

// writeScope puts one row in the agent plane and one in the document plane.
func writeScope(t *testing.T, m *Manager, key ScopeKey, body string) {
	t.Helper()
	ctx := context.Background()
	for _, s := range []string{"CREATE TABLE notes (id serial PRIMARY KEY, body TEXT)", "CREATE INDEX notes_body ON notes (body)", "INSERT INTO notes (body) VALUES ('" + body + "')"} {
		if _, err := m.Exec(ctx, key, s, nil, 0); err != nil {
			t.Fatalf("agent plane %q: %v", s, err)
		}
	}
	for _, s := range []string{"CREATE TABLE docs (body TEXT)", "INSERT INTO docs VALUES ('" + body + "')"} {
		if _, err := m.DocPlane().Exec(ctx, key, s, nil, 0); err != nil {
			t.Fatalf("doc plane %q: %v", s, err)
		}
	}
}

// readScope checks both planes hold body.
func readScopeBack(t *testing.T, m *Manager, key ScopeKey, body string) {
	t.Helper()
	ctx := context.Background()
	res, err := m.Query(ctx, key, "SELECT body FROM notes", nil)
	if err != nil {
		t.Fatalf("read agent plane of %v: %v", key, err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0] != body {
		t.Fatalf("agent plane of %v = %v, want [[%s]]", key, res.Rows, body)
	}
	res, err = m.DocPlane().Query(ctx, key, "SELECT body FROM docs", nil)
	if err != nil {
		t.Fatalf("read doc plane of %v: %v", key, err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0] != body {
		t.Fatalf("doc plane of %v = %v, want [[%s]]", key, res.Rows, body)
	}
}

func namesOf(t *testing.T, m *Manager, key ScopeKey) (schema, role string) {
	t.Helper()
	s, r, err := m.pgNames(key)
	if err != nil {
		t.Fatal(err)
	}
	return s, r
}

// TestPostgres_TwoInstallationsOnOneClusterDeriveDifferentNames: the same
// scope key in two fresh SQL Memory databases on one cluster gets different
// role and schema names, and each deployment keeps its own data.
func TestPostgres_TwoInstallationsOnOneClusterDeriveDifferentNames(t *testing.T) {
	a := newScratchInstall(t, 2)
	b := newScratchInstall(t, 2)
	key := agentKey("default", "same-key")
	mA, mB := a.open(t), b.open(t)
	defer func() { _ = mA.Close(); _ = mB.Close() }()
	writeScope(t, mA, key, "from-a")
	writeScope(t, mB, key, "from-b")
	sA, rA := namesOf(t, mA, key)
	sB, rB := namesOf(t, mB, key)
	if sA == sB || rA == rB {
		t.Fatalf("two installations derived the same names: %s/%s", sA, rA)
	}
	if !strings.HasPrefix(sA, "sqlmem_s2_") || !strings.HasPrefix(rA, "sqlmem_r2_") {
		t.Errorf("names %s/%s lack the version 2 prefixes", sA, rA)
	}
	readScopeBack(t, mA, key, "from-a")
	readScopeBack(t, mB, key, "from-b")
}

// TestPostgres_FreshDatabaseStartsAtNamesVersion2AndLegacyOneAt1: a database
// with no scope starts on the new names; one already holding a legacy schema
// starts on the legacy names, so an upgrade changes nothing until the rename.
func TestPostgres_FreshDatabaseStartsAtNamesVersion2AndLegacyOneAt1(t *testing.T) {
	_, _, fresh := pgScratchDB(t)
	ctx := context.Background()
	if err := ensureMetaTable(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if in, err := readInstallation(ctx, fresh); err != nil || in.namesVersion != 2 {
		t.Errorf("fresh database: names version %d (%v), want 2", in.namesVersion, err)
	}
	_, _, old := pgScratchDB(t)
	legacy, _, _ := pgNamer{version: 1}.names(agentKey("default", "old"))
	if _, err := old.ExecContext(ctx, `CREATE SCHEMA `+q(legacy)); err != nil {
		t.Fatal(err)
	}
	if err := ensureMetaTable(ctx, old); err != nil {
		t.Fatal(err)
	}
	if in, err := readInstallation(ctx, old); err != nil || in.namesVersion != 1 {
		t.Errorf("database with a legacy schema: names version %d (%v), want 1", in.namesVersion, err)
	}
}

// TestPostgres_OldAndNewServersShareLegacyNamesBeforeTheRename: before the
// rename a new-version server derives the legacy names, so it and a server of
// the old version serve one scope together.
func TestPostgres_OldAndNewServersShareLegacyNamesBeforeTheRename(t *testing.T) {
	s := newScratchInstall(t, 1)
	key := agentKey("default", "rolling")
	m1, m2 := s.open(t), s.open(t)
	defer func() { _ = m1.Close(); _ = m2.Close() }()
	writeScope(t, m1, key, "shared")
	readScopeBack(t, m2, key, "shared")
	legacy, lrole, _ := pgNamer{version: 1}.names(key)
	if got, role := namesOf(t, m2, key); got != legacy || role != lrole {
		t.Errorf("new server on a legacy database derives %s/%s, want the legacy %s/%s (what an old server derives)", got, role, legacy, lrole)
	}
}

// TestPostgres_MigrateNamesMovesScopesAndDownMovesThemBack: agent, user and
// document data survives the rename and its reversal; a legacy run scope left
// behind is dropped by run-scope drop under the new names.
func TestPostgres_MigrateNamesMovesScopesAndDownMovesThemBack(t *testing.T) {
	s := newScratchInstall(t, 1)
	ctx := context.Background()
	agent := agentKey("default", "mover")
	user := ScopeKey{Tenant: "default", Scope: "user", ScopeID: "alice"}
	run := ScopeKey{Tenant: "default", Scope: runScope, ScopeID: "run-left-behind"}
	m := s.open(t)
	writeScope(t, m, agent, "agent-data")
	writeScope(t, m, user, "user-data")
	if _, err := m.Exec(ctx, run, "CREATE TABLE scratch (x INT)", nil, 0); err != nil {
		t.Fatalf("run scope: %v", err)
	}
	legacyAgent, _ := namesOf(t, m, agent)
	legacyRun, _ := namesOf(t, m, run)
	_ = m.Close()

	rep, err := MigrateNames(ctx, s.dsn, false, NamesOptions{})
	if err != nil {
		t.Fatalf("migrate-names: %v", err)
	}
	if len(rep.Moved) != 2 || len(rep.Skipped) != 0 {
		t.Fatalf("migrate-names moved %d, skipped %v; want 2 moved, none skipped", len(rep.Moved), rep.Skipped)
	}
	if got := strings.Join(rep.Unregistered, ","); got != legacyRun {
		t.Errorf("unregistered schemas reported = %q, want the run scope %s", got, legacyRun)
	}
	if in := s.installation(t); in.namesVersion != 2 || in.migration != "" {
		t.Fatalf("after migrate-names: version %d, migration %q", in.namesVersion, in.migration)
	}
	if s.schemaExists(t, legacyAgent) {
		t.Errorf("legacy schema %s still exists after the rename", legacyAgent)
	}

	m2 := s.open(t)
	readScopeBack(t, m2, agent, "agent-data")
	readScopeBack(t, m2, user, "user-data")
	newAgent, _ := namesOf(t, m2, agent)
	if !strings.HasPrefix(newAgent, "sqlmem_s2_") || !s.schemaExists(t, newAgent) {
		t.Errorf("agent scope not under its new name %s", newAgent)
	}
	keys, err := m2.ListScopes(ctx)
	if err != nil || len(keys) != 2 {
		t.Errorf("snapshot listing after the rename = %v (%v), want both scopes", keys, err)
	}
	if removed, err := m2.DropRunScope(run.ScopeID); err != nil || !removed {
		t.Errorf("DropRunScope of a legacy run scope = %v, %v; want removed", removed, err)
	}
	if s.schemaExists(t, legacyRun) {
		t.Errorf("legacy run schema %s survived the run-scope drop", legacyRun)
	}
	_ = m2.Close()

	if again, err := MigrateNames(ctx, s.dsn, false, NamesOptions{}); err != nil || !again.Nothing || again.ToVersion != 2 {
		t.Errorf("a second migrate-names = %+v, %v; want nothing to do at version 2", again, err)
	}

	rep, err = MigrateNames(ctx, s.dsn, true, NamesOptions{})
	if err != nil {
		t.Fatalf("migrate-names --down: %v", err)
	}
	if len(rep.Moved) != 2 {
		t.Fatalf("--down moved %d, want 2 (skipped %v)", len(rep.Moved), rep.Skipped)
	}
	if in := s.installation(t); in.namesVersion != 1 {
		t.Fatalf("after --down: version %d, want 1", in.namesVersion)
	}
	m3 := s.open(t)
	defer func() { _ = m3.Close() }()
	readScopeBack(t, m3, agent, "agent-data")
	readScopeBack(t, m3, user, "user-data")
	if got, _ := namesOf(t, m3, agent); got != legacyAgent {
		t.Errorf("after --down the agent scope is %s, want the legacy %s", got, legacyAgent)
	}
	if !s.schemaExists(t, legacyAgent) {
		t.Errorf("legacy schema %s missing after --down", legacyAgent)
	}
}

// TestPostgres_InterruptedMigrationRefusesBootAndResumes: a rename cut short
// leaves the database half moved; a server refuses to start, and running the
// command again finishes it with every scope readable.
func TestPostgres_InterruptedMigrationRefusesBootAndResumes(t *testing.T) {
	s := newScratchInstall(t, 1)
	ctx := context.Background()
	first, second := agentKey("default", "first"), agentKey("default", "second")
	m := s.open(t)
	writeScope(t, m, first, "one")
	writeScope(t, m, second, "two")
	_ = m.Close()

	// The command's first steps, then a crash: one scope moved, no finish.
	c := &namesCmd{admin: s.admin, op: "up", report: &NamesReport{Operation: "up"}}
	c.secret = []byte(passwordOf(t, s.dsn))
	if err := s.admin.QueryRowContext(ctx, `SELECT current_user`).Scan(&c.adminID); err != nil {
		t.Fatal(err)
	}
	if started, err := c.begin(ctx, NamesOptions{}); err != nil || !started {
		t.Fatalf("begin = %v, %v", started, err)
	}
	legacyFirst, _, _ := pgNamer{version: 1}.names(first)
	if err := c.moveScope(ctx, legacyFirst, first); err != nil || len(c.report.Moved) != 1 {
		t.Fatalf("move one scope: %v (moved %d)", err, len(c.report.Moved))
	}

	if m, err := NewPostgres(ctx, Config{PgDSN: s.dsn, StatementTimeoutMS: 30000, MaxRows: 100}); err == nil {
		_ = m.Close()
		t.Fatal("a server started on a half-moved database")
	} else if !strings.Contains(err.Error(), "migrate-names") {
		t.Errorf("the boot refusal does not say what to run: %v", err)
	}

	rep, err := MigrateNames(ctx, s.dsn, false, NamesOptions{})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if rep.AlreadyDone != 1 || len(rep.Moved) != 1 {
		t.Errorf("resume: already done %d, moved %d; want 1 and 1", rep.AlreadyDone, len(rep.Moved))
	}
	m2 := s.open(t)
	defer func() { _ = m2.Close() }()
	readScopeBack(t, m2, first, "one")
	readScopeBack(t, m2, second, "two")
}

// passwordOf is the password in a DSN, for the in-package command tests. Never
// printed.
func passwordOf(t *testing.T, dsn string) string {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Password
}

// pgCopyDB copies a scratch database (CREATE DATABASE ... TEMPLATE, which needs
// the source idle) and returns the copy's DSN. The copy's scope roles and the
// copy are dropped at cleanup.
func pgCopyDB(t *testing.T, source string) (dsn, name string) {
	t.Helper()
	auxDSN := os.Getenv("LOOMCYCLE_TEST_SQLMEM_PG_DSN")
	aux, err := sql.Open("pgx", auxDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = aux.Close() }()
	name = source + "_copy"
	if _, err := aux.ExecContext(context.Background(), `CREATE DATABASE `+q(name)+` TEMPLATE `+q(source)); err != nil {
		t.Fatalf("copy database: %v", err)
	}
	t.Cleanup(func() {
		aux, err := sql.Open("pgx", auxDSN)
		if err != nil {
			return
		}
		defer func() { _ = aux.Close() }()
		if _, err := aux.ExecContext(context.Background(), `DROP DATABASE IF EXISTS `+q(name)); err != nil {
			t.Errorf("drop copy %s: %v", name, err)
		}
	})
	u, err := url.Parse(auxDSN)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	dsn = u.String()
	t.Cleanup(func() { dropScratchScopeRoles(t, dsn) })
	return dsn, name
}

// TestPostgres_MigrateNamesSkipsAndReportsASharedLegacyRole: a legacy role
// that owns objects in another database is shared with another deployment.
// The rename leaves that scope, with its data, under the old names and reports
// it; the new names never serve it as an empty scope.
func TestPostgres_MigrateNamesSkipsAndReportsASharedLegacyRole(t *testing.T) {
	s := newScratchInstall(t, 1)
	other := newScratchInstall(t, 1)
	ctx := context.Background()
	shared, mine := agentKey("default", "shared"), agentKey("default", "mine")
	m := s.open(t)
	writeScope(t, m, shared, "kept")
	writeScope(t, m, mine, "moved")
	bA := m.backend.(*postgresBackend)
	legacy, role := namesOf(t, m, shared)
	_ = m.Close()
	// The other deployment's database: the same legacy role owns a table there.
	if _, err := other.admin.ExecContext(ctx, `CREATE SCHEMA `+q(legacy)+`; GRANT USAGE, CREATE ON SCHEMA `+q(legacy)+` TO `+q(role)); err != nil {
		t.Fatal(err)
	}
	asRole := openAs(t, bA.baseCfg, other.name, role, bA.derivePassword(role))
	if _, err := asRole.ExecContext(ctx, `CREATE TABLE `+q(legacy)+`.theirs (x INT)`); err != nil {
		t.Fatal(err)
	}
	_ = asRole.Close()

	rep, err := MigrateNames(ctx, s.dsn, false, NamesOptions{})
	if err != nil {
		t.Fatalf("migrate-names: %v", err)
	}
	if len(rep.Skipped) != 1 || rep.Skipped[0].ScopeID != "shared" || !strings.Contains(rep.Skipped[0].Reason, "owns objects in another database") {
		t.Fatalf("skipped = %+v, want the shared scope, for its objects elsewhere", rep.Skipped)
	}
	if len(rep.Moved) != 1 || rep.Moved[0].ScopeID != "mine" {
		t.Errorf("moved = %+v, want only the scope this deployment alone uses", rep.Moved)
	}
	if !s.schemaExists(t, legacy) {
		t.Fatalf("the skipped scope's schema %s is gone", legacy)
	}
	var stillRole bool
	_ = s.admin.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, role).Scan(&stillRole)
	if !stillRole {
		t.Errorf("the shared role %s was renamed or dropped", role)
	}

	m2 := s.open(t)
	defer func() { _ = m2.Close() }()
	if _, err := m2.Query(ctx, shared, "SELECT 1", nil); !errors.Is(err, ErrScopeNotMigrated) {
		t.Errorf("the skipped scope under the new names: err = %v, want ErrScopeNotMigrated", err)
	}
	// Nor to a read that would leave a missing scope uncreated.
	if _, absent, err := m2.DocPlane().StandIn(ReadsCreateNothing(ctx, []string{"documents"}), shared); !errors.Is(err, ErrScopeNotMigrated) {
		t.Errorf("a read of the skipped scope's documents: absent = %v, err = %v, want ErrScopeNotMigrated", absent, err)
	}
	readScopeBack(t, m2, mine, "moved")
	// GC under the new names never sweeps the legacy one.
	// As a server with a scope TTL records it: the legacy scope, long idle.
	if _, err := s.admin.ExecContext(ctx,
		`INSERT INTO sqlmem_meta.scope_access (schema_name, last_used) VALUES ($1, now() - interval '1000 days')
		   ON CONFLICT (schema_name) DO UPDATE SET last_used = EXCLUDED.last_used`, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := m2.backend.(*postgresBackend).sweepStale(time.Now()); err != nil {
		t.Fatal(err)
	}
	if !s.schemaExists(t, legacy) {
		t.Errorf("GC dropped the skipped scope's legacy schema %s", legacy)
	}
	// Clean the other database's table so its role can be dropped.
	_, _ = other.admin.ExecContext(ctx, `DROP SCHEMA `+q(legacy)+` CASCADE`)
}

// TestPostgres_RenameCommandsRefuseWhileAServerIsLive: a running server's
// marker refuses every rename command; a stale one refuses until
// --force-stale, which clears only the stale marker.
func TestPostgres_RenameCommandsRefuseWhileAServerIsLive(t *testing.T) {
	s := newScratchInstall(t, 1)
	ctx := context.Background()
	m := s.open(t)
	writeScope(t, m, agentKey("default", "busy"), "x")
	for name, run := range map[string]func() error{
		"migrate-names":        func() error { _, err := MigrateNames(ctx, s.dsn, false, NamesOptions{ForceStale: true}); return err },
		"migrate-names --down": func() error { _, err := MigrateNames(ctx, s.dsn, true, NamesOptions{ForceStale: true}); return err },
		"new-installation":     func() error { _, err := NewInstallation(ctx, s.dsn, NamesOptions{ForceStale: true}); return err },
		"drop-empty-profiles":  func() error { _, err := CheckServersStopped(ctx, s.dsn, NamesOptions{ForceStale: true}); return err },
	} {
		if err := run(); !errors.Is(err, ErrServersRunning) {
			t.Errorf("%s with a live server: err = %v, want ErrServersRunning", name, err)
		}
	}
	if in := s.installation(t); in.migration != "" || in.namesVersion != 1 {
		t.Fatalf("a refused command changed the installation: %+v", in)
	}
	_ = m.Close()

	// A server that crashed: its marker stays and ages.
	if _, err := s.admin.ExecContext(ctx,
		`INSERT INTO sqlmem_meta.servers (id, host, pid, heartbeat_at) VALUES ('crashed', 'gone-host', 4242, now() - interval '5 minutes')`); err != nil {
		t.Fatal(err)
	}
	_, err := MigrateNames(ctx, s.dsn, false, NamesOptions{})
	if !errors.Is(err, ErrServersRunning) || !strings.Contains(err.Error(), "--force-stale") || !strings.Contains(err.Error(), "gone-host") {
		t.Fatalf("stale marker without --force-stale: err = %v, want a refusal naming the marker and --force-stale", err)
	}
	rep, err := MigrateNames(ctx, s.dsn, false, NamesOptions{ForceStale: true})
	if err != nil {
		t.Fatalf("with --force-stale: %v", err)
	}
	if len(rep.StaleCleared) != 1 || len(rep.Moved) != 1 {
		t.Errorf("--force-stale: cleared %v, moved %d; want the one stale marker cleared and the scope moved", rep.StaleCleared, len(rep.Moved))
	}
}

// TestPostgres_ServerThatMissedTheRenameRefusesSQLMemory: a server whose
// marker was cleared as stale while it still ran sees on its next heartbeat
// that the names changed, and refuses every operation from then on.
func TestPostgres_ServerThatMissedTheRenameRefusesSQLMemory(t *testing.T) {
	s := newScratchInstall(t, 1)
	ctx := context.Background()
	key := agentKey("default", "sleeper")
	m := s.open(t)
	defer func() { _ = m.Close() }()
	writeScope(t, m, key, "x")
	b := m.backend.(*postgresBackend)
	if _, err := s.admin.ExecContext(ctx, `UPDATE sqlmem_meta.installation SET names_version = 2`); err != nil {
		t.Fatal(err)
	}
	b.beat()
	if _, err := m.Query(ctx, key, "SELECT 1", nil); !errors.Is(err, ErrNamesChanged) {
		t.Errorf("after the names changed under the server: err = %v, want ErrNamesChanged", err)
	}
}

// TestPostgres_RestoreRewritesSchemaNamesFromAnotherInstallation: a dump's
// statements name the schema it came from. Restored into another installation
// it lands under that installation's names.
func TestPostgres_RestoreRewritesSchemaNamesFromAnotherInstallation(t *testing.T) {
	src, dst := newScratchInstall(t, 2), newScratchInstall(t, 2)
	ctx := context.Background()
	key := agentKey("default", "travels")
	mS := src.open(t)
	defer func() { _ = mS.Close() }()
	writeScope(t, mS, key, "carried")
	dump, err := mS.ExportScope(ctx, key)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	srcSchema, _ := namesOf(t, mS, key)
	if !strings.Contains(strings.Join(dump.DDL, "\n"), srcSchema) {
		t.Fatalf("the dump does not name its source schema; the test premise is wrong")
	}
	mD := dst.open(t)
	defer func() { _ = mD.Close() }()
	if err := mD.RestoreScope(ctx, key, dump); err != nil {
		t.Fatalf("restore into another installation: %v", err)
	}
	readScopeBack(t, mD, key, "carried")
	if dst.schemaExists(t, srcSchema) {
		t.Errorf("restore created the source installation's schema %s", srcSchema)
	}
}

// TestPostgres_RestoreRewritesLegacySchemaNamesAfterTheRename: a snapshot
// taken before the rename names the legacy schema; restored after it, it
// lands under the new names.
func TestPostgres_RestoreRewritesLegacySchemaNamesAfterTheRename(t *testing.T) {
	s := newScratchInstall(t, 1)
	ctx := context.Background()
	key := agentKey("default", "snapshotted")
	m := s.open(t)
	writeScope(t, m, key, "before")
	dump, err := m.ExportScope(ctx, key)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if _, err := m.DropScope(ctx, key); err != nil {
		t.Fatal(err)
	}
	legacy, _ := namesOf(t, m, key)
	_ = m.Close()
	if _, err := MigrateNames(ctx, s.dsn, false, NamesOptions{}); err != nil {
		t.Fatalf("migrate-names: %v", err)
	}
	m2 := s.open(t)
	defer func() { _ = m2.Close() }()
	if err := m2.RestoreScope(ctx, key, dump); err != nil {
		t.Fatalf("restore a legacy dump after the rename: %v", err)
	}
	readScopeBack(t, m2, key, "before")
	if s.schemaExists(t, legacy) {
		t.Errorf("restore recreated the legacy schema %s", legacy)
	}
}

// TestPostgres_NewInstallationSeparatesACopiedDatabase: a database copied into
// a second deployment keeps the installation id, so both derive the same
// names. new-installation gives the copy its own id, names and roles; both
// deployments then read their own data.
func TestPostgres_NewInstallationSeparatesACopiedDatabase(t *testing.T) {
	orig := newScratchInstall(t, 2)
	ctx := context.Background()
	key := agentKey("default", "copied")
	m := orig.open(t)
	writeScope(t, m, key, "original")
	origSchema, origRole := namesOf(t, m, key)
	_ = m.Close()

	// The copy: CREATE DATABASE ... TEMPLATE needs the original idle.
	_ = orig.admin.Close()
	copyDSN, copyName := pgCopyDB(t, orig.name)
	copyAdmin, err := sql.Open("pgx", copyDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = copyAdmin.Close() }()

	rep, err := NewInstallation(ctx, copyDSN, NamesOptions{})
	if err != nil {
		t.Fatalf("new-installation: %v", err)
	}
	if len(rep.Moved) != 1 || len(rep.Skipped) != 0 {
		t.Fatalf("new-installation moved %d, skipped %+v", len(rep.Moved), rep.Skipped)
	}
	mc, err := NewPostgres(ctx, Config{PgDSN: copyDSN, StatementTimeoutMS: 30000, MaxRows: 100})
	if err != nil {
		t.Fatalf("server on the copy %s: %v", copyName, err)
	}
	defer func() { _ = mc.Close() }()
	copySchema, copyRole := namesOf(t, mc, key)
	if copySchema == origSchema || copyRole == origRole {
		t.Fatalf("the copy still derives the original's names %s/%s", origSchema, origRole)
	}
	readScopeBack(t, mc, key, "original")
	if _, err := mc.Exec(ctx, key, "INSERT INTO notes (body) VALUES ('copy only')", nil, 0); err != nil {
		t.Fatalf("write on the copy: %v", err)
	}

	mo, err := NewPostgres(ctx, Config{PgDSN: orig.dsn, StatementTimeoutMS: 30000, MaxRows: 100})
	if err != nil {
		t.Fatalf("server on the original: %v", err)
	}
	defer func() { _ = mo.Close() }()
	readScopeBack(t, mo, key, "original")
}

// TestPostgres_ServerOlderThanTheMinVersionMarkerIsRefused: a database at
// names version 2 records the release that first served it; an older release
// is refused at boot with both versions named, an equal or newer release and a
// dev build are served.
func TestPostgres_ServerOlderThanTheMinVersionMarkerIsRefused(t *testing.T) {
	s := newScratchInstall(t, 2)
	ctx := context.Background()
	if _, err := s.admin.ExecContext(ctx, `UPDATE sqlmem_meta.installation SET min_version = '1.300.0'`); err != nil {
		t.Fatal(err)
	}
	openAt := func(version string) error {
		m, err := NewPostgres(ctx, Config{PgDSN: s.dsn, StatementTimeoutMS: 30000, MaxRows: 100, Version: version})
		if err == nil {
			_ = m.Close()
		}
		return err
	}
	err := openAt("1.299.9")
	if !errors.Is(err, ErrVersionTooOld) || !strings.Contains(err.Error(), "1.299.9") || !strings.Contains(err.Error(), "1.300.0") {
		t.Errorf("an older release: err = %v, want ErrVersionTooOld naming both versions", err)
	}
	for _, v := range []string{"1.300.0", "v1.300.0", "1.301.2", "", "unknown", "(devel)", "v1.299.1-0.20261212000000-abcdef123456"} {
		if err := openAt(v); err != nil {
			t.Errorf("version %q: refused (%v), want served", v, err)
		}
	}
}

// TestPostgres_MinVersionMarkerIsRecordedOnceAndClearedByDown: the first
// release to serve a version 2 database records itself; a later one does not
// move it; a dev build records nothing; --down clears it and migrate-names
// records the command's own version.
func TestPostgres_MinVersionMarkerIsRecordedOnceAndClearedByDown(t *testing.T) {
	s := newScratchInstall(t, 2)
	ctx := context.Background()
	marker := func() string {
		var v string
		if err := s.admin.QueryRowContext(ctx, `SELECT min_version FROM sqlmem_meta.installation`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, v := range []string{"", "1.250.0", "1.260.0"} {
		m, err := NewPostgres(ctx, Config{PgDSN: s.dsn, StatementTimeoutMS: 30000, MaxRows: 100, Version: v})
		if err != nil {
			t.Fatalf("open %q: %v", v, err)
		}
		_ = m.Close()
		if v == "" && marker() != "" {
			t.Fatalf("a dev build recorded the marker %q", marker())
		}
	}
	if got := marker(); got != "1.250.0" {
		t.Fatalf("marker = %q, want the first release that served it (1.250.0)", got)
	}
	if _, err := MigrateNames(ctx, s.dsn, true, NamesOptions{Version: "1.260.0"}); err != nil {
		t.Fatalf("--down: %v", err)
	}
	if got := marker(); got != "" {
		t.Errorf("marker after --down = %q, want cleared", got)
	}
	if _, err := MigrateNames(ctx, s.dsn, false, NamesOptions{Version: "1.270.0"}); err != nil {
		t.Fatalf("migrate-names: %v", err)
	}
	if got := marker(); got != "1.270.0" {
		t.Errorf("marker after migrate-names = %q, want the command's version", got)
	}
}

// superuserOn opens a superuser connection to database name on the test
// cluster (LOOMCYCLE_TEST_PG_DSN's role), or skips.
func superuserOn(t *testing.T, name string) *sql.DB {
	t.Helper()
	dsn := os.Getenv("LOOMCYCLE_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("LOOMCYCLE_TEST_PG_DSN unset: no superuser for this test")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Skip("LOOMCYCLE_TEST_PG_DSN is not a URL")
	}
	u.Path = "/" + name
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	var super bool
	if err := db.QueryRow(`SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&super); err != nil || !super {
		_ = db.Close()
		t.Skipf("LOOMCYCLE_TEST_PG_DSN's role is not a superuser (%v)", err)
	}
	return db
}

// TestPostgres_NewInstallationPrintsSQLThatFinishesARefusedScope: when
// Postgres will not let the admin move a scope's objects (it may not grant
// itself the original's role), new-installation skips the scope, stays
// unfinished (servers refuse to start), and prints a superuser script with no
// password. Run as a superuser, the script finishes the scope, and the next
// run finds nothing left.
func TestPostgres_NewInstallationPrintsSQLThatFinishesARefusedScope(t *testing.T) {
	orig := newScratchInstall(t, 2)
	ctx := context.Background()
	key := agentKey("default", "needs-superuser")
	m := orig.open(t)
	writeScope(t, m, key, "kept")
	_, agentRole := namesOf(t, m, key)
	docKey := key
	docKey.plane = planeDoc
	_, docRole := namesOf(t, m, docKey)
	_ = m.Close()
	_ = orig.admin.Close()
	copyDSN, copyName := pgCopyDB(t, orig.name)

	super := superuserOn(t, copyName)
	defer func() { _ = super.Close() }()
	var admin string
	cfg, err := pgx.ParseConfig(copyDSN)
	if err != nil {
		t.Fatal(err)
	}
	admin = cfg.User
	// The original deployment's roles were made by another admin: this one
	// holds no membership in them.
	for _, r := range []string{agentRole, docRole} {
		if _, err := super.ExecContext(ctx, `REVOKE `+q(r)+` FROM `+q(admin)); err != nil {
			t.Fatalf("revoke the admin's membership in %s: %v", r, err)
		}
	}
	t.Cleanup(func() { superuserDropScopeRoles(t, []string{copyName, orig.name}) })

	rep, err := NewInstallation(ctx, copyDSN, NamesOptions{})
	if err != nil {
		t.Fatalf("new-installation: %v", err)
	}
	if len(rep.Skipped) != 1 || rep.Skipped[0].FinishSQL == "" || !rep.Unfinished {
		t.Fatalf("report = %+v, want the scope skipped with a finishing script, unfinished", rep)
	}
	script := rep.Skipped[0].FinishSQL
	if strings.Contains(strings.ToUpper(script), "PASSWORD") || strings.Contains(script, passwordOf(t, copyDSN)) {
		t.Fatalf("the finishing script carries a password")
	}
	if !strings.Contains(script, "REASSIGN OWNED BY "+q(agentRole)) {
		t.Errorf("the script does not move the agent role's objects:\n%s", script)
	}
	if _, err := NewPostgres(ctx, Config{PgDSN: copyDSN, StatementTimeoutMS: 30000, MaxRows: 100}); err == nil {
		t.Fatal("a server started on the copy while new-installation is unfinished")
	}

	if _, err := super.ExecContext(ctx, script); err != nil {
		t.Fatalf("the finishing script, run as a superuser: %v\n%s", err, script)
	}
	rep, err = NewInstallation(ctx, copyDSN, NamesOptions{})
	if err != nil {
		t.Fatalf("second new-installation: %v", err)
	}
	if len(rep.Moved) != 0 || len(rep.Skipped) != 0 || rep.Unfinished || rep.AlreadyDone != 1 {
		t.Fatalf("second run = moved %d, skipped %+v, unfinished %v, already done %d; want nothing left", len(rep.Moved), rep.Skipped, rep.Unfinished, rep.AlreadyDone)
	}
	mc, err := NewPostgres(ctx, Config{PgDSN: copyDSN, StatementTimeoutMS: 30000, MaxRows: 100})
	if err != nil {
		t.Fatalf("server on the finished copy: %v", err)
	}
	defer func() { _ = mc.Close() }()
	readScopeBack(t, mc, key, "kept")
	if s, _ := namesOf(t, mc, key); !strings.Contains(script, q(s)) {
		t.Errorf("the copy serves %s, not the schema the script named", s)
	}
}

// superuserDropScopeRoles drops, as a superuser, every scope role owning
// anything in the named databases (the admin may no longer hold them).
func superuserDropScopeRoles(t *testing.T, dbs []string) {
	var roles []string
	seen := map[string]bool{}
	for _, name := range dbs {
		db := superuserOn(t, name)
		rows, err := db.Query(`SELECT DISTINCT r.rolname FROM pg_shdepend d JOIN pg_roles r ON r.oid = d.refobjid
		                        WHERE d.refclassid = 'pg_authid'::regclass AND r.rolname ~ '^sqlmem_(r|dr)2?_[0-9a-f]{32}$'
		                          AND d.dbid = (SELECT oid FROM pg_database WHERE datname = current_database())`)
		if err == nil {
			for rows.Next() {
				var r string
				if rows.Scan(&r) == nil && !seen[r] {
					seen[r] = true
					roles = append(roles, r)
				}
			}
			rows.Close()
		}
		_ = db.Close()
	}
	for _, name := range dbs {
		db := superuserOn(t, name)
		for _, r := range roles {
			_, _ = db.Exec(`DROP OWNED BY ` + q(r))
		}
		_ = db.Close()
	}
	db := superuserOn(t, dbs[0])
	defer func() { _ = db.Close() }()
	for _, r := range roles {
		_, _ = db.Exec(`DROP ROLE IF EXISTS ` + q(r))
	}
}
