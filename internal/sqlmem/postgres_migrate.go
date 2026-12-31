package sqlmem

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// The offline rename commands (RFC HY §3, §4, §6, §7):
//
//	loomcycle sqlmem migrate-names          legacy names -> per-installation names
//	loomcycle sqlmem migrate-names --down   back
//	loomcycle sqlmem new-installation       a copied database gets its own id
//
// Each runs with every server stopped (the live markers say so), records the
// operation in sqlmem_meta.installation before it changes a scope, moves one
// scope per transaction, and clears the record at the end. A run cut short
// resumes: a scope already under its target names is passed over. Servers
// refuse to start while the record is set.

// NamesOptions tunes a rename command.
type NamesOptions struct {
	// ForceStale deletes live-server markers whose heartbeat is older than a
	// minute (servers that crashed) instead of refusing. A live marker always
	// refuses.
	ForceStale bool
	// Version is the command binary's version, checked against and recorded
	// as the database's minimum-version marker like a server's.
	Version string
}

// ScopeNames is one scope in a rename report: its key, and its agent schema
// before and after. Never a password.
type ScopeNames struct {
	Tenant, Scope, ScopeID string
	From, To               string
	Reason                 string // why it was skipped
	// FinishSQL (new-installation only) is the script a superuser runs,
	// connected to this database, to finish a scope Postgres would not let
	// the admin move. It holds names only, never a password: the new roles
	// get theirs when a server first provisions them.
	FinishSQL string
}

// NamesReport is what a rename command did.
type NamesReport struct {
	Operation    string // up, down, new-installation
	FromVersion  int
	ToVersion    int
	Moved        []ScopeNames
	AlreadyDone  int
	Skipped      []ScopeNames
	Unregistered []string // schemas under the old names the registry does not name
	StaleCleared []string // stale live markers removed (host/pid)
	Nothing      bool     // the database was already where the command takes it
	// Unfinished: new-installation skipped a scope, so the copy keeps its
	// old id and servers refuse to start until the skipped scopes are
	// finished (FinishSQL) and the command is run again.
	Unfinished bool
}

// ErrServersRunning is a rename command refused because a server is running
// against the SQL Memory database, or a stale marker is left without
// ForceStale. Its text names the markers.
var ErrServersRunning = errors.New("sqlmem: servers are running against this SQL Memory database")

// MigrateNames moves the database's scopes between the legacy names and the
// per-installation names: to version 2, or back to 1 when down.
func MigrateNames(ctx context.Context, dsn string, down bool, opt NamesOptions) (*NamesReport, error) {
	op := "up"
	if down {
		op = "down"
	}
	return runNamesCommand(ctx, dsn, op, opt)
}

// NewInstallation gives a copied SQL Memory database its own installation id
// and moves every scope to the names under it, with roles of its own.
func NewInstallation(ctx context.Context, dsn string, opt NamesOptions) (*NamesReport, error) {
	return runNamesCommand(ctx, dsn, "new-installation", opt)
}

// namesCmd is one command's connection and plan.
type namesCmd struct {
	admin   *sql.DB
	secret  []byte
	op      string
	from    pgNamer
	to      pgNamer
	report  *NamesReport
	adminID string // the admin role's name (current_user)
	version string // the command binary's version (min_version marker)
}

func runNamesCommand(ctx context.Context, dsn, op string, opt NamesOptions) (*NamesReport, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlmem: parse SQL Memory DSN: %w", err)
	}
	if cfg.Password == "" {
		return nil, fmt.Errorf("sqlmem: the SQL Memory DSN must use password authentication (the admin password keys the scope role passwords)")
	}
	admin := stdlib.OpenDB(*cfg)
	defer func() { _ = admin.Close() }()
	admin.SetMaxOpenConns(2)
	if err := admin.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("sqlmem: connect to the SQL Memory database: %w", err)
	}
	if err := ensureMetaTable(ctx, admin); err != nil {
		return nil, fmt.Errorf("sqlmem: meta tables: %w", err)
	}
	c := &namesCmd{admin: admin, secret: []byte(cfg.Password), op: op, report: &NamesReport{Operation: op}}
	if err := admin.QueryRowContext(ctx, `SELECT current_user`).Scan(&c.adminID); err != nil {
		return nil, err
	}
	started, err := c.begin(ctx, opt)
	if err != nil {
		return c.report, err
	}
	if !started {
		c.report.Nothing = true
		return c.report, nil
	}
	if err := c.moveScopes(ctx); err != nil {
		return c.report, err
	}
	if err := c.findUnregistered(ctx); err != nil {
		return c.report, err
	}
	if op == "new-installation" && len(c.report.Skipped) > 0 {
		// A scope left under the old id's names would be served empty under
		// the new id's: the operation stays recorded, so servers refuse to
		// start, until the skipped scopes are finished and the command runs
		// again (it resumes with the same new id).
		c.report.Unfinished = true
		return c.report, nil
	}
	return c.report, c.finish(ctx)
}

// begin checks the live markers and records the operation, under the meta
// lock. It reports false when there is nothing to do.
func (c *namesCmd) begin(ctx context.Context, opt NamesOptions) (bool, error) {
	tx, err := c.admin.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, pgMetaLockSQL); err != nil {
		return false, err
	}
	in, err := readInstallation(ctx, tx)
	if err != nil {
		return false, err
	}
	var nextID string
	if err := tx.QueryRowContext(ctx, `SELECT next_id FROM sqlmem_meta.installation`).Scan(&nextID); err != nil {
		return false, err
	}
	switch {
	case in.migration == "new-installation" && c.op != "new-installation":
		return false, fmt.Errorf("sqlmem: `loomcycle sqlmem new-installation` has not finished on this database; run it again first")
	case in.migration != "" && in.migration != "new-installation" && c.op == "new-installation":
		return false, fmt.Errorf("sqlmem: `loomcycle sqlmem %s` has not finished on this database; finish or reverse it first", opCommand(in.migration))
	}
	if err := c.checkMarkers(ctx, tx, opt); err != nil {
		return false, err
	}
	if err := checkMinVersion(ctx, tx, 1, opt.Version); err != nil { // 1: check only, never record here
		return false, err
	}
	c.version = opt.Version
	switch c.op {
	case "up", "down":
		target := 2
		if c.op == "down" {
			target = 1
		}
		c.from = pgNamer{installation: in.id, version: 3 - target}
		c.to = pgNamer{installation: in.id, version: target}
		c.report.FromVersion, c.report.ToVersion = c.from.version, c.to.version
		if in.migration == "" && in.namesVersion == target {
			return false, tx.Commit() // the markers may have been cleared
		}
	case "new-installation":
		if nextID == "" {
			if nextID, err = newInstallationID(); err != nil {
				return false, err
			}
		}
		// A resumed run keeps the id it chose (next_id); the scopes it already
		// moved are recognised by their target names.
		c.from = pgNamer{installation: in.id, version: in.namesVersion}
		c.to = pgNamer{installation: nextID, version: 2}
	}
	c.report.FromVersion, c.report.ToVersion = c.from.version, c.to.version
	if _, err := tx.ExecContext(ctx,
		`UPDATE sqlmem_meta.installation SET migration = $1, next_id = $2`, c.op, nextID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// CheckServersStopped refuses, with ErrServersRunning, while a server is running
// against the SQL Memory database, as the rename commands do. It returns the stale
// markers it cleared under opt.ForceStale. For an offline command that then opens the
// database as a server would.
func CheckServersStopped(ctx context.Context, dsn string, opt NamesOptions) (cleared []string, err error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlmem: parse SQL Memory DSN: %w", err)
	}
	admin := stdlib.OpenDB(*cfg)
	defer func() { _ = admin.Close() }()
	if err := ensureMetaTable(ctx, admin); err != nil {
		return nil, fmt.Errorf("sqlmem: meta tables: %w", err)
	}
	tx, err := admin.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, pgMetaLockSQL); err != nil {
		return nil, err
	}
	c := &namesCmd{admin: admin, report: &NamesReport{}}
	if err := c.checkMarkers(ctx, tx, opt); err != nil {
		return nil, err
	}
	return c.report.StaleCleared, tx.Commit()
}

// checkMarkers refuses while a server is live; a stale marker refuses too
// unless opt.ForceStale, which deletes the stale ones.
func (c *namesCmd) checkMarkers(ctx context.Context, tx *sql.Tx, opt NamesOptions) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, host, pid, now() - heartbeat_at < make_interval(secs => $1), EXTRACT(EPOCH FROM now() - heartbeat_at)::bigint
		   FROM sqlmem_meta.servers ORDER BY heartbeat_at DESC`, pgMarkerStaleAfter.Seconds())
	if err != nil {
		return err
	}
	type marker struct {
		id, host string
		pid      int
		live     bool
		ageS     int64
	}
	var live, stale []marker
	for rows.Next() {
		var m marker
		if err := rows.Scan(&m.id, &m.host, &m.pid, &m.live, &m.ageS); err != nil {
			rows.Close()
			return err
		}
		if m.live {
			live = append(live, m)
		} else {
			stale = append(stale, m)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	describe := func(ms []marker) string {
		var parts []string
		for _, m := range ms {
			parts = append(parts, fmt.Sprintf("%s pid %d (last seen %s ago)", m.host, m.pid, time.Duration(m.ageS)*time.Second))
		}
		return strings.Join(parts, ", ")
	}
	if len(live) > 0 {
		return fmt.Errorf("%w: %s. Stop every loomcycle server that uses this SQL Memory database, then run the command again", ErrServersRunning, describe(live))
	}
	if len(stale) > 0 && !opt.ForceStale {
		return fmt.Errorf("%w: stale markers %s, left by servers that did not shut down cleanly. If those servers are stopped, run the command again with --force-stale", ErrServersRunning, describe(stale))
	}
	for _, m := range stale {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sqlmem_meta.servers WHERE id = $1`, m.id); err != nil {
			return err
		}
		c.report.StaleCleared = append(c.report.StaleCleared, fmt.Sprintf("%s pid %d", m.host, m.pid))
	}
	return nil
}

// moveScopes moves every registered durable scope, one transaction each.
func (c *namesCmd) moveScopes(ctx context.Context) error {
	rows, err := c.admin.QueryContext(ctx,
		`SELECT schema_name, tenant, scope, scope_id FROM sqlmem_meta.scope_registry
		  WHERE scope <> $1 ORDER BY schema_name`, runScope)
	if err != nil {
		return err
	}
	type reg struct {
		schema string
		key    ScopeKey
	}
	var regs []reg
	for rows.Next() {
		var r reg
		if err := rows.Scan(&r.schema, &r.key.Tenant, &r.key.Scope, &r.key.ScopeID); err != nil {
			rows.Close()
			return err
		}
		regs = append(regs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range regs {
		if err := c.moveScope(ctx, r.schema, r.key); err != nil {
			return err
		}
	}
	return nil
}

// planePair is one plane's names before and after.
type planePair struct {
	fromSchema, fromRole, toSchema, toRole string
}

// moveScope moves one scope (both planes) in one transaction. A scope it
// cannot move safely is skipped and reported; only a database error stops the
// command.
func (c *namesCmd) moveScope(ctx context.Context, registered string, key ScopeKey) error {
	docKey := key
	docKey.plane = planeDoc
	var planes [2]planePair
	for i, k := range []ScopeKey{key, docKey} {
		fs, fr, err := c.from.names(k)
		if err != nil {
			return c.skip(key, registered, "", "its key does not derive valid names: "+err.Error())
		}
		ts, tr, err := c.to.names(k)
		if err != nil {
			return err
		}
		planes[i] = planePair{fs, fr, ts, tr}
	}
	entry := ScopeNames{Tenant: key.Tenant, Scope: key.Scope, ScopeID: key.ScopeID, From: planes[0].fromSchema, To: planes[0].toSchema}
	switch registered {
	case planes[0].toSchema:
		c.report.AlreadyDone++
		return nil
	case planes[0].fromSchema:
	default:
		return c.skip(key, registered, planes[0].toSchema, "its registered schema is under neither the old nor the new names")
	}

	tx, err := c.admin.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, p := range planes {
		for _, r := range []string{p.fromRole, p.toRole} {
			if _, err := tx.ExecContext(ctx, roleLockSQL, r); err != nil {
				return err
			}
		}
	}
	for _, p := range planes {
		reason, err := c.checkPlane(ctx, tx, p)
		if err != nil {
			return err
		}
		if reason != "" {
			return c.skip(key, registered, planes[0].toSchema, reason)
		}
	}
	for _, p := range planes {
		if reason, err := c.movePlane(ctx, tx, p); err != nil {
			return err
		} else if reason != "" {
			if err := tx.Rollback(); err != nil {
				return err
			}
			script, err := c.finishSQL(ctx, planes)
			if err != nil {
				return err
			}
			c.report.Skipped = append(c.report.Skipped, ScopeNames{
				Tenant: key.Tenant, Scope: key.Scope, ScopeID: key.ScopeID,
				From: registered, To: planes[0].toSchema, Reason: reason, FinishSQL: script,
			})
			return nil
		}
	}
	for _, s := range []struct{ sql, from, to string }{
		{`UPDATE sqlmem_meta.scope_registry SET schema_name = $2 WHERE schema_name = $1`, planes[0].fromSchema, planes[0].toSchema},
		{`UPDATE sqlmem_meta.scope_access SET schema_name = $2 WHERE schema_name = $1`, planes[0].fromSchema, planes[0].toSchema},
		{`UPDATE sqlmem_meta.scope_split SET schema_name = $2 WHERE schema_name = $1`, planes[0].fromSchema, planes[0].toSchema},
		// Not carried over: the first use under the new names provisions in full.
		{`DELETE FROM sqlmem_meta.scope_schema WHERE schema_name IN ($1, $2)`, planes[1].fromSchema, planes[1].toSchema},
	} {
		if _, err := tx.ExecContext(ctx, s.sql, s.from, s.to); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	c.report.Moved = append(c.report.Moved, entry)
	return nil
}

func (c *namesCmd) skip(key ScopeKey, from, to, reason string) error {
	c.report.Skipped = append(c.report.Skipped, ScopeNames{
		Tenant: key.Tenant, Scope: key.Scope, ScopeID: key.ScopeID, From: from, To: to, Reason: reason,
	})
	return nil
}

// pgExists reports which of the names exist: schemas in this database, roles
// on the cluster.
func pgExists(ctx context.Context, tx *sql.Tx, schema, role string) (schemaOK, roleOK bool, err error) {
	err = tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1),
		        EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = $2)`, schema, role).Scan(&schemaOK, &roleOK)
	return
}

// checkPlane says why a plane may not move ("" when it may).
func (c *namesCmd) checkPlane(ctx context.Context, tx *sql.Tx, p planePair) (string, error) {
	toSchema, toRole, err := pgExists(ctx, tx, p.toSchema, p.toRole)
	if err != nil {
		return "", err
	}
	if toSchema || toRole {
		return fmt.Sprintf("%s or %s already exists, beside the scope's old names", p.toSchema, p.toRole), nil
	}
	_, fromRole, err := pgExists(ctx, tx, p.fromSchema, p.fromRole)
	if err != nil || !fromRole {
		return "", err
	}
	if c.op == "new-installation" {
		// The old role is the original deployment's: it is left to it, and only
		// its objects in this database move (movePlane).
		return "", nil
	}
	st, err := roleOwnership(ctx, tx, p.fromSchema, p.fromRole)
	if err != nil {
		return "", err
	}
	if !st.owned {
		return fmt.Sprintf("role %s was not created by this deployment", p.fromRole), nil
	}
	var signals []string
	if st.shared {
		signals = append(signals, "it owns objects in another database")
	}
	if st.grantElsewhere {
		signals = append(signals, "it is granted a schema in another database")
	}
	if st.sessionElsewhere {
		signals = append(signals, "it has a session on another database")
	}
	if len(signals) > 0 {
		return fmt.Sprintf("role %s may be shared with another deployment: %s", p.fromRole, strings.Join(signals, "; ")), nil
	}
	return "", nil
}

// movePlane renames (or, for a new installation, re-creates) one plane. A
// refusal by Postgres that the operator must resolve comes back as a reason.
func (c *namesCmd) movePlane(ctx context.Context, tx *sql.Tx, p planePair) (string, error) {
	fromSchema, fromRole, err := pgExists(ctx, tx, p.fromSchema, p.fromRole)
	if err != nil {
		return "", err
	}
	if fromSchema {
		// #nosec G201 -- both names are runtime-derived hex checked by pgIdentRe and go in through q()
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s`, q(p.fromSchema), q(p.toSchema))); err != nil {
			return "", err
		}
	}
	if c.op == "new-installation" {
		return c.newRole(ctx, tx, p, fromSchema, fromRole)
	}
	if !fromRole {
		return "", nil
	}
	// #nosec G201 -- runtime-derived hex names through q(); the password is hex through lit()
	for _, s := range []string{
		fmt.Sprintf(`ALTER ROLE %s RENAME TO %s`, q(p.fromRole), q(p.toRole)),
		// The password is HMAC(admin password, role name), and a rename also
		// clears an MD5 password.
		fmt.Sprintf(`ALTER ROLE %s WITH PASSWORD %s`, q(p.toRole), lit(c.password(p.toRole))),
	} {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return "", err
		}
	}
	if err := c.rewriteSearchPath(ctx, tx, p); err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, `UPDATE sqlmem_meta.scope_roles SET role_name = $2 WHERE role_name = $1`, p.fromRole, p.toRole)
	return "", err
}

// newRole gives the moved schema a role of this installation's own: create it,
// move the old role's objects in this database to it, swap the schema grants,
// and record it. The old role belongs to the original deployment and stays.
func (c *namesCmd) newRole(ctx context.Context, tx *sql.Tx, p planePair, schemaMoved, oldRole bool) (string, error) {
	if !schemaMoved {
		return "", nil
	}
	if !oldRole {
		return fmt.Sprintf("role %s does not exist on this cluster, so the owner of the schema's objects cannot be moved; a superuser must finish this scope", p.fromRole), nil
	}
	// #nosec G201 -- runtime-derived hex names through q(); the password is hex through lit()
	create := fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD %s NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION`, q(p.toRole), lit(c.password(p.toRole)))
	if _, err := tx.ExecContext(ctx, create); err != nil {
		return "", err
	}
	// REASSIGN OWNED needs the admin to hold both roles' privileges, and acts
	// in this database only, so the original deployment's objects stay its
	// own. Behind a savepoint: Postgres refusing it skips the scope rather than
	// ending the command.
	if _, err := tx.ExecContext(ctx, `SAVEPOINT sqlmem_reassign`); err != nil {
		return "", err
	}
	// #nosec G201 -- runtime-derived hex names through q(); the admin's own name through q()
	reassign := []string{
		fmt.Sprintf(`GRANT %s TO %s`, q(p.fromRole), q(c.adminID)),
		fmt.Sprintf(`GRANT %s TO %s`, q(p.toRole), q(c.adminID)),
		fmt.Sprintf(`REASSIGN OWNED BY %s TO %s`, q(p.fromRole), q(p.toRole)),
		fmt.Sprintf(`REVOKE %s FROM %s`, q(p.fromRole), q(c.adminID)),
		fmt.Sprintf(`REVOKE %s FROM %s`, q(p.toRole), q(c.adminID)),
	}
	for _, s := range reassign {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			if _, rerr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT sqlmem_reassign`); rerr != nil {
				return "", rerr
			}
			return fmt.Sprintf("Postgres refused to move the objects of %s to %s (%v); a superuser must finish this scope", p.fromRole, p.toRole, pgShortErr(err)), nil
		}
	}
	// #nosec G201 -- runtime-derived hex names through q()
	for _, s := range []string{
		fmt.Sprintf(`REVOKE ALL ON SCHEMA %s FROM %s`, q(p.toSchema), q(p.fromRole)),
		fmt.Sprintf(`GRANT USAGE, CREATE ON SCHEMA %s TO %s`, q(p.toSchema), q(p.toRole)),
	} {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return "", err
		}
	}
	// Settings: copy the old role's (statement_timeout, work_mem ...), with the
	// search_path rewritten to the new schema.
	if err := c.copyRoleSettings(ctx, tx, p); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sqlmem_meta.scope_roles WHERE role_name = $1`, p.fromRole); err != nil {
		return "", err
	}
	_, err := tx.ExecContext(ctx, recordRoleSQL, p.toRole)
	return "", err
}

// pgShortErr is an error's message without anything that could carry a
// password (the statements here hold none; this is belt-and-braces).
func pgShortErr(err error) string {
	msg := err.Error()
	if i := strings.Index(msg, "PASSWORD"); i >= 0 {
		return msg[:i]
	}
	return msg
}

// password derives a scope role's password exactly as the server does.
func (c *namesCmd) password(role string) string {
	m := hmac.New(sha256.New, c.secret)
	m.Write([]byte(role))
	return hex.EncodeToString(m.Sum(nil))
}

// roleSettings reads a role's database-independent settings (name, value).
func roleSettings(ctx context.Context, tx *sql.Tx, role string) ([][2]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT unnest(s.setconfig) FROM pg_catalog.pg_db_role_setting s
		   JOIN pg_catalog.pg_roles r ON r.oid = s.setrole
		  WHERE r.rolname = $1 AND s.setdatabase = 0`, role)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var kv string
		if err := rows.Scan(&kv); err != nil {
			return nil, err
		}
		if name, value, ok := strings.Cut(kv, "="); ok {
			out = append(out, [2]string{name, value})
		}
	}
	return out, rows.Err()
}

// searchPathTo rebuilds a stored search_path value with the schema renamed,
// each element quoted. Elements are checked as plain identifiers.
func searchPathTo(value, fromSchema, toSchema string) (string, error) {
	var parts []string
	for _, el := range strings.Split(value, ",") {
		el = strings.Trim(strings.TrimSpace(el), `"`)
		if el == fromSchema {
			el = toSchema
		}
		if !pgSharedSchemaRe.MatchString(el) {
			return "", fmt.Errorf("sqlmem: unexpected search_path element %q", el)
		}
		parts = append(parts, q(el))
	}
	return strings.Join(parts, ", "), nil
}

// rewriteSearchPath points the renamed role's search_path at its renamed
// schema.
func (c *namesCmd) rewriteSearchPath(ctx context.Context, tx *sql.Tx, p planePair) error {
	settings, err := roleSettings(ctx, tx, p.toRole)
	if err != nil {
		return err
	}
	path := q(p.toSchema)
	for _, kv := range settings {
		if kv[0] == "search_path" {
			if path, err = searchPathTo(kv[1], p.fromSchema, p.toSchema); err != nil {
				return err
			}
		}
	}
	// #nosec G201 -- every element is a checked identifier through q()
	_, err = tx.ExecContext(ctx, fmt.Sprintf(`ALTER ROLE %s SET search_path TO %s`, q(p.toRole), path))
	return err
}

// copyRoleSettings gives the new role the old role's settings, search_path
// pointed at the moved schema.
func (c *namesCmd) copyRoleSettings(ctx context.Context, tx *sql.Tx, p planePair) error {
	settings, err := roleSettings(ctx, tx, p.fromRole)
	if err != nil {
		return err
	}
	path := q(p.toSchema)
	for _, kv := range settings {
		switch {
		case kv[0] == "search_path":
			if path, err = searchPathTo(kv[1], p.fromSchema, p.toSchema); err != nil {
				return err
			}
		case pgTableNameRe.MatchString(kv[0]) && plainSettingValue(kv[1]):
			// #nosec G201 -- the name is a checked identifier, the value a checked plain token through lit()
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER ROLE %s SET %s TO %s`, q(p.toRole), kv[0], lit(kv[1]))); err != nil {
				return err
			}
		}
	}
	// #nosec G201 -- every element is a checked identifier through q()
	_, err = tx.ExecContext(ctx, fmt.Sprintf(`ALTER ROLE %s SET search_path TO %s`, q(p.toRole), path))
	return err
}

// plainSettingValue accepts a setting value made of letters, digits and unit
// characters only (30000ms, 16MB, 1GB).
func plainSettingValue(v string) bool {
	if v == "" || len(v) > 32 {
		return false
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// findUnregistered reports schemas still under the old names that the
// registry does not name: their key is unknown (the hash is one-way), so they
// cannot move. Run scopes left by a server that stopped mid-run are among them.
func (c *namesCmd) findUnregistered(ctx context.Context) error {
	if c.from.version == c.to.version && c.op != "new-installation" {
		return nil
	}
	fp := c.from.prefixes()
	rows, err := c.admin.QueryContext(ctx,
		`SELECT n.nspname FROM pg_catalog.pg_namespace n
		  WHERE (left(n.nspname, length($1)) = $1 OR left(n.nspname, length($2)) = $2)
		    AND NOT EXISTS (SELECT 1 FROM sqlmem_meta.scope_registry r
		                     WHERE r.schema_name = n.nspname
		                        OR r.schema_name = $1 || substr(n.nspname, length($2) + 1))
		  ORDER BY 1`, fp.agentSchema, fp.docSchema)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return err
		}
		if pgNamesVersion(s) == c.from.version {
			c.report.Unregistered = append(c.report.Unregistered, s)
		}
	}
	return rows.Err()
}

// finish sets the names in force and clears the operation, under the meta lock.
func (c *namesCmd) finish(ctx context.Context) error {
	tx, err := c.admin.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, pgMetaLockSQL); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE sqlmem_meta.installation SET id = $1, names_version = $2, migration = '', next_id = ''`,
		c.to.installation, c.to.version); err != nil {
		return err
	}
	if c.to.version == 1 {
		// Every release reads the legacy names.
		if _, err := tx.ExecContext(ctx, `UPDATE sqlmem_meta.installation SET min_version = ''`); err != nil {
			return err
		}
	} else if err := recordMinVersion(ctx, tx, 2, c.version); err != nil {
		return err
	}
	return tx.Commit()
}

// finishSQL writes the script that moves one scope to the new installation's
// names as a superuser, for both planes: the same steps movePlane and newRole
// take. A new role gets no password here; the first server to provision it
// sets the derived one. Every name is runtime-derived hex or read from the
// catalog, quoted with q().
func (c *namesCmd) finishSQL(ctx context.Context, planes [2]planePair) (string, error) {
	var b strings.Builder
	var dbName string
	if err := c.admin.QueryRowContext(ctx, `SELECT current_database()`).Scan(&dbName); err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "-- Run as a superuser, connected to database %s. Then run `loomcycle sqlmem new-installation` again.\n", q(dbName))
	b.WriteString("BEGIN;\n")
	for i, p := range planes {
		var schemaOK, roleOK bool
		if err := c.admin.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1),
			        EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = $2)`, p.fromSchema, p.fromRole).Scan(&schemaOK, &roleOK); err != nil {
			return "", err
		}
		if !schemaOK {
			continue
		}
		fmt.Fprintf(&b, "ALTER SCHEMA %s RENAME TO %s;\n", q(p.fromSchema), q(p.toSchema))
		// Made as the admin role, so the admin holds it as it holds every scope
		// role it provisions (it sets the role's password at first use).
		fmt.Fprintf(&b, "SET ROLE %s;\n", q(c.adminID))
		fmt.Fprintf(&b, "CREATE ROLE %s LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION;\n", q(p.toRole))
		b.WriteString("RESET ROLE;\n")
		if roleOK {
			fmt.Fprintf(&b, "REASSIGN OWNED BY %s TO %s;\n", q(p.fromRole), q(p.toRole))
			fmt.Fprintf(&b, "REVOKE ALL ON SCHEMA %s FROM %s;\n", q(p.toSchema), q(p.fromRole))
		} else {
			alters, err := c.ownerAlters(ctx, p)
			if err != nil {
				return "", err
			}
			for _, a := range alters {
				b.WriteString(a + "\n")
			}
		}
		fmt.Fprintf(&b, "GRANT USAGE, CREATE ON SCHEMA %s TO %s;\n", q(p.toSchema), q(p.toRole))
		fmt.Fprintf(&b, "ALTER ROLE %s SET search_path TO %s;\n", q(p.toRole), q(p.toSchema))
		fmt.Fprintf(&b, "DELETE FROM sqlmem_meta.scope_roles WHERE role_name = %s;\n", lit(p.fromRole))
		fmt.Fprintf(&b, "INSERT INTO sqlmem_meta.scope_roles (role_name, role_oid) SELECT rolname, oid FROM pg_catalog.pg_roles WHERE rolname = %s ON CONFLICT (role_name) DO UPDATE SET role_oid = EXCLUDED.role_oid;\n", lit(p.toRole))
		if i == 0 {
			for _, t := range []string{"scope_registry", "scope_access", "scope_split"} {
				fmt.Fprintf(&b, "UPDATE sqlmem_meta.%s SET schema_name = %s WHERE schema_name = %s;\n", t, lit(p.toSchema), lit(p.fromSchema))
			}
		} else {
			fmt.Fprintf(&b, "DELETE FROM sqlmem_meta.scope_schema WHERE schema_name IN (%s, %s);\n", lit(p.fromSchema), lit(p.toSchema))
		}
	}
	b.WriteString("COMMIT;\n")
	return b.String(), nil
}

// ownerAlters lists ALTER ... OWNER TO statements for the objects in a scope
// schema whose old role does not exist on this cluster (so REASSIGN OWNED
// cannot name it). A sequence owned by a table column follows its table.
func (c *namesCmd) ownerAlters(ctx context.Context, p planePair) ([]string, error) {
	rows, err := c.admin.QueryContext(ctx, `
		SELECT CASE cl.relkind WHEN 'v' THEN 'VIEW' WHEN 'm' THEN 'MATERIALIZED VIEW'
		                       WHEN 'f' THEN 'FOREIGN TABLE' WHEN 'S' THEN 'SEQUENCE' ELSE 'TABLE' END,
		       cl.relname
		  FROM pg_catalog.pg_class cl JOIN pg_catalog.pg_namespace n ON n.oid = cl.relnamespace
		 WHERE n.nspname = $1 AND cl.relkind IN ('r','p','v','m','f','S')
		   AND NOT (cl.relkind = 'S' AND EXISTS (SELECT 1 FROM pg_catalog.pg_depend d
		             WHERE d.objid = cl.oid AND d.classid = 'pg_catalog.pg_class'::regclass AND d.deptype IN ('a','i')))
		UNION ALL
		SELECT 'TYPE', t.typname FROM pg_catalog.pg_type t JOIN pg_catalog.pg_namespace n ON n.oid = t.typnamespace
		 WHERE n.nspname = $1 AND t.typtype IN ('e','d','c') AND (t.typrelid = 0 OR
		       (SELECT relkind FROM pg_catalog.pg_class WHERE oid = t.typrelid) = 'c')
		ORDER BY 1, 2`, p.fromSchema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var kind, name string
		if err := rows.Scan(&kind, &name); err != nil {
			return nil, err
		}
		out = append(out, fmt.Sprintf("ALTER %s %s.%s OWNER TO %s;", kind, q(p.toSchema), q(name), q(p.toRole)))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	fns, err := c.admin.QueryContext(ctx, `
		SELECT p.proname, pg_catalog.pg_get_function_identity_arguments(p.oid)
		  FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
		 WHERE n.nspname = $1 ORDER BY 1, 2`, p.fromSchema)
	if err != nil {
		return nil, err
	}
	defer fns.Close()
	for fns.Next() {
		var name, args string
		if err := fns.Scan(&name, &args); err != nil {
			return nil, err
		}
		// An argument of a type in the scope's own schema names the schema.
		args = strings.ReplaceAll(args, p.fromSchema, p.toSchema)
		out = append(out, fmt.Sprintf("ALTER ROUTINE %s.%s(%s) OWNER TO %s;", q(p.toSchema), q(name), args, q(p.toRole)))
	}
	return out, fns.Err()
}
