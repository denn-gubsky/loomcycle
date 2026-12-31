package sqlmem

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/safego"
)

// The installation and its live servers (RFC HY §1, §4).
//
// sqlmem_meta.installation is one row per SQL Memory database: a random id
// that separates this installation's role names from every other's on the
// cluster, the names version in force, and the rename command running, if
// any. sqlmem_meta.servers holds one row per running server, refreshed by a
// heartbeat, so the rename commands can refuse while any server runs.

// pgMetaLockKey serialises the meta tables' creation, a server's registration
// and a rename command's start (hashtextextended of this text).
const pgMetaLockKey = "sqlmem_meta.installation"

const pgMetaLockSQL = `SELECT pg_advisory_xact_lock(hashtextextended('` + pgMetaLockKey + `', 0))`

// Heartbeat timing: a server refreshes its marker every pgHeartbeatEvery; a
// marker older than pgMarkerStaleAfter is a server that is gone (crashed).
const (
	pgHeartbeatEvery   = 15 * time.Second
	pgMarkerStaleAfter = 60 * time.Second
)

// pgInstallation is the installation row.
type pgInstallation struct {
	id           string
	namesVersion int
	migration    string // "" when no rename command is running
}

// ensureMetaTable provisions the bookkeeping schema: scope_access (Phase-3d GC
// last-used), scope_registry (Phase-3e snapshot identity — maps the one-way
// hashed schema name back to its key), scope_split, scope_schema, scope_roles, and the
// installation and servers tables (RFC HY). It runs in one transaction under
// the meta lock, so concurrent boots neither race the DDL nor make two
// installation ids.
//
// A database seen for the first time with no scope in it starts at names
// version 2; one that already holds legacy scopes starts at 1 and moves with
// `loomcycle sqlmem migrate-names`.
func ensureMetaTable(ctx context.Context, admin *sql.DB) error {
	tx, err := admin.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, pgMetaLockSQL); err != nil {
		return err
	}
	for _, s := range []string{
		`CREATE SCHEMA IF NOT EXISTS sqlmem_meta`,
		`CREATE TABLE IF NOT EXISTS sqlmem_meta.scope_access (schema_name text PRIMARY KEY, last_used timestamptz NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS sqlmem_meta.scope_registry (schema_name text PRIMARY KEY, tenant text NOT NULL, scope text NOT NULL, scope_id text NOT NULL)`,
		// The scopes whose document tables have moved to their own plane, by
		// agent schema (adoptTables).
		`CREATE TABLE IF NOT EXISTS sqlmem_meta.scope_split (schema_name text PRIMARY KEY)`,
		// The document schema each scope was last provisioned at, by doc schema
		// (postgres_stamp.go).
		`CREATE TABLE IF NOT EXISTS sqlmem_meta.scope_schema (
		   schema_name text PRIMARY KEY, schema_oid oid NOT NULL,
		   version text NOT NULL, updated_at timestamptz NOT NULL DEFAULT now())`,
		// The scope roles this deployment created, by name and oid (provisionTx).
		`CREATE TABLE IF NOT EXISTS sqlmem_meta.scope_roles (role_name text PRIMARY KEY, role_oid oid NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS sqlmem_meta.installation (
		   one boolean PRIMARY KEY DEFAULT true CHECK (one),
		   id text NOT NULL,
		   names_version int NOT NULL,
		   migration text NOT NULL DEFAULT '',
		   next_id text NOT NULL DEFAULT '',
		   min_version text NOT NULL DEFAULT '',
		   created_at timestamptz NOT NULL DEFAULT now())`,
		`CREATE TABLE IF NOT EXISTS sqlmem_meta.servers (
		   id text PRIMARY KEY,
		   host text NOT NULL,
		   pid int NOT NULL,
		   started_at timestamptz NOT NULL DEFAULT now(),
		   heartbeat_at timestamptz NOT NULL DEFAULT now())`,
	} {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return err
		}
	}
	// A database made by an earlier build of this feature lacks the column.
	if _, err := tx.ExecContext(ctx,
		`ALTER TABLE sqlmem_meta.installation ADD COLUMN IF NOT EXISTS min_version text NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	id, err := newInstallationID()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO sqlmem_meta.installation (id, names_version)
		 SELECT $1, CASE WHEN EXISTS (SELECT 1 FROM sqlmem_meta.scope_roles)
		                   OR EXISTS (SELECT 1 FROM sqlmem_meta.scope_registry)
		                   OR EXISTS (SELECT 1 FROM pg_catalog.pg_namespace
		                               WHERE left(nspname, 9) IN ('sqlmem_s_', 'sqlmem_d_'))
		                 THEN 1 ELSE 2 END
		 ON CONFLICT (one) DO NOTHING`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// newInstallationID is 128 random bits in hex. It is not a secret: it only
// separates names.
func newInstallationID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("sqlmem: installation id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// readInstallation reads the installation row.
func readInstallation(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (pgInstallation, error) {
	var in pgInstallation
	err := q.QueryRowContext(ctx,
		`SELECT id, names_version, migration FROM sqlmem_meta.installation`).Scan(&in.id, &in.namesVersion, &in.migration)
	if err != nil {
		return pgInstallation{}, fmt.Errorf("sqlmem: read installation: %w", err)
	}
	if !pgInstallationRe.MatchString(in.id) || (in.namesVersion != 1 && in.namesVersion != 2) {
		return pgInstallation{}, fmt.Errorf("sqlmem: the installation row is not valid (names version %d)", in.namesVersion)
	}
	return in, nil
}

// errMigrationRunning is the boot refusal on a half-done rename.
func errMigrationRunning(op string) error {
	hint := "run it again to finish, or run `loomcycle sqlmem migrate-names --down` to reverse it"
	if op == "new-installation" {
		hint = "run `loomcycle sqlmem new-installation` again to finish it"
	}
	return fmt.Errorf("sqlmem: `loomcycle sqlmem %s` has not finished on this SQL Memory database, so its role and schema names are half changed; %s, with every server stopped", opCommand(op), hint)
}

func opCommand(op string) string {
	switch op {
	case "up":
		return "migrate-names"
	case "down":
		return "migrate-names --down"
	}
	return op
}

// registerServer reads the installation and writes this server's live marker,
// in one transaction under the meta lock: a rename command that has started
// is seen here (the server refuses to start), and one that starts later sees
// the marker (the command refuses).
func registerServer(ctx context.Context, admin *sql.DB, version string) (pgInstallation, string, error) {
	markerID, err := newInstallationID()
	if err != nil {
		return pgInstallation{}, "", err
	}
	host, _ := os.Hostname()
	tx, err := admin.BeginTx(ctx, nil)
	if err != nil {
		return pgInstallation{}, "", err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, pgMetaLockSQL); err != nil {
		return pgInstallation{}, "", err
	}
	in, err := readInstallation(ctx, tx)
	if err != nil {
		return pgInstallation{}, "", err
	}
	if in.migration != "" {
		return pgInstallation{}, "", errMigrationRunning(in.migration)
	}
	if err := checkMinVersion(ctx, tx, in.namesVersion, version); err != nil {
		return pgInstallation{}, "", err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO sqlmem_meta.servers (id, host, pid) VALUES ($1, $2, $3)`, markerID, host, os.Getpid()); err != nil {
		return pgInstallation{}, "", err
	}
	if err := tx.Commit(); err != nil {
		return pgInstallation{}, "", err
	}
	return in, markerID, nil
}

// startHeartbeat refreshes the marker until stop closes, and checks on every
// beat that the names this server derives are still the database's: a rename
// command run while this server was thought gone (a stale marker cleared with
// --force-stale) makes SQL Memory refuse every operation (ErrNamesChanged)
// rather than recreate scopes under the old names.
func (b *postgresBackend) startHeartbeat() {
	b.hbStop = make(chan struct{})
	b.hbDone = make(chan struct{})
	safego.Go(context.Background(), "sqlmem.heartbeat", func() {
		defer close(b.hbDone)
		t := time.NewTicker(pgHeartbeatEvery)
		defer t.Stop()
		for {
			select {
			case <-b.hbStop:
				return
			case <-t.C:
				// A panicking beat costs that beat, not the heartbeat.
				safego.Run(context.Background(), "sqlmem.heartbeat", b.beat)
			}
		}
	})
}

// beat is one heartbeat.
func (b *postgresBackend) beat() {
	ctx, cancel := context.WithTimeout(context.Background(), pgHeartbeatEvery)
	defer cancel()
	res, err := b.admin.ExecContext(ctx,
		`UPDATE sqlmem_meta.servers SET heartbeat_at = now() WHERE id = $1`, b.markerID)
	if err != nil {
		slog.Warn("sqlmem: heartbeat failed", "err", err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// Cleared by a command run with --force-stale: this server was taken
		// for gone. Whatever ran meanwhile, the check below decides.
		slog.Error("sqlmem: this server's live marker was removed by another process")
		_, _ = b.admin.ExecContext(ctx,
			`INSERT INTO sqlmem_meta.servers (id, host, pid) VALUES ($1, $2, $3) ON CONFLICT (id) DO NOTHING`,
			b.markerID, b.markerHost, os.Getpid())
	}
	in, err := readInstallation(ctx, b.admin)
	if err != nil {
		slog.Warn("sqlmem: heartbeat could not read the installation", "err", err)
		return
	}
	if in.migration != "" || in.namesVersion != b.names.version || in.id != b.names.installation {
		if !b.namesStale.Swap(true) {
			slog.Error("sqlmem: the database's role and schema names changed while this server was running; SQL Memory is refused until the server restarts",
				"names_version_at_boot", b.names.version, "names_version_now", in.namesVersion, "migration", in.migration)
		}
	}
}

// stopHeartbeat ends the heartbeat and removes this server's marker (a clean
// shutdown).
func (b *postgresBackend) stopHeartbeat() {
	if b.hbStop == nil {
		return
	}
	close(b.hbStop)
	<-b.hbDone
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := b.admin.ExecContext(ctx, `DELETE FROM sqlmem_meta.servers WHERE id = $1`, b.markerID); err != nil {
		slog.Warn("sqlmem: could not remove this server's live marker; a rename command will see it as stale after a minute", "err", err)
	}
}

// checkNames refuses an operation once the names changed under this server.
func (b *postgresBackend) checkNames() error {
	if b.namesStale.Load() {
		return ErrNamesChanged
	}
	return nil
}

// refuseUnmigrated refuses a durable scope that has no schema under this
// database's v2 names but still has one under the legacy names: the rename
// skipped it, and provisioning it now would serve an empty scope while its data
// sits under the old name.
func (b *postgresBackend) refuseUnmigrated(ctx context.Context, schema string, key ScopeKey) error {
	if b.names.version != 2 || key.Scope == runScope {
		return nil
	}
	legacy, _, err := pgNamer{version: 1}.names(key)
	if err != nil {
		return err
	}
	var stranded bool
	if err := b.admin.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1)
		    AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $2)`, legacy, schema).Scan(&stranded); err != nil {
		return fmt.Errorf("sqlmem: check legacy names: %w", err)
	}
	if stranded {
		slog.ErrorContext(ctx, "sqlmem: a scope still under its legacy names was refused; resolve it and run loomcycle sqlmem migrate-names again",
			"legacy_schema", legacy)
		return ErrScopeNotMigrated
	}
	return nil
}

// The minimum-version marker (RFC HY, owner ruling 2026-12-12). A database at
// names version 2 records, in installation.min_version, the release that first
// served it so (a server at boot, or migrate-names / new-installation when it
// sets version 2). A later release older than that refuses to start, naming
// both versions: it may predate the new names, and would then recreate the
// scopes empty under the legacy ones. Releases from before this feature cannot
// read the marker; the docs and release notes say not to run them on such a
// database. --down clears the marker, since every release reads version 1.
//
// Only a plain release version (X.Y.Z, an optional leading v) counts. A dev
// build ("unknown", "(devel)", a pseudo-version, a pre-release, "") is never
// refused and never recorded, so tests and local builds run against any
// database.

// releaseVersion parses a plain release version.
func releaseVersion(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(v), "v"), ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		if p == "" || len(p) > 6 {
			return out, false
		}
		n := 0
		for _, r := range p {
			if r < '0' || r > '9' {
				return out, false
			}
			n = n*10 + int(r-'0')
		}
		out[i] = n
	}
	return out, true
}

func versionLess(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// ErrVersionTooOld is a server refused because the SQL Memory database was
// first served at names version 2 by a newer release.
var ErrVersionTooOld = errors.New("sqlmem: this loomcycle version is older than the one recorded on the SQL Memory database")

// checkMinVersion refuses a release older than the marker and records this
// release as the marker when the database is at version 2 and has none yet.
// tx holds the meta lock.
func checkMinVersion(ctx context.Context, tx *sql.Tx, namesVersion int, version string) error {
	own, release := releaseVersion(version)
	var marker string
	if err := tx.QueryRowContext(ctx, `SELECT min_version FROM sqlmem_meta.installation`).Scan(&marker); err != nil {
		return err
	}
	if min, ok := releaseVersion(marker); ok && release && versionLess(own, min) {
		return fmt.Errorf("%w: this server is %s and the database's role and schema names (names version 2) were first served by %s; run %s or later, or move the database back with `loomcycle sqlmem migrate-names --down` (run by %s or later, every server stopped)",
			ErrVersionTooOld, version, marker, marker, marker)
	}
	return recordMinVersion(ctx, tx, namesVersion, version)
}

// recordMinVersion sets the marker to version when the database is at names
// version 2, has no marker yet, and version is a release.
func recordMinVersion(ctx context.Context, tx *sql.Tx, namesVersion int, version string) error {
	if _, release := releaseVersion(version); !release || namesVersion != 2 {
		return nil
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE sqlmem_meta.installation SET min_version = $1 WHERE min_version = ''`, strings.TrimSpace(version))
	return err
}
