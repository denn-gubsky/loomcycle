package sqlmem

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// postgres.go — the postgres tier of SQL Memory: a SCHEMA per scope inside a
// SEPARATE aux database (LOOMCYCLE_SQLMEM_PG_DSN, distinct from the main-store
// DSN). Isolation is engine-enforced least privilege.
//
// THE ISOLATION MODEL (and why an earlier `SET LOCAL ROLE`-from-a-shared-admin
// design was abandoned). Each scope gets its OWN postgres LOGIN role and the
// runtime runs the agent's SQL on a DEDICATED connection authenticated AS that
// role — so the agent's `session_user` IS the scope role. That is the load-
// bearing property: a scope role is a member of NOTHING, so every postgres
// role-switch primitive (`SET ROLE`, a function's `SET role` attribute,
// `set_config('role',…)`, `RESET ROLE`) is checked against `session_user` (the
// scope role) and fails to reach any OTHER scope — there is no shared admin in
// the agent's session to pivot through. A prior design that connected as one
// shared admin and `SET LOCAL ROLE`d down to the scope role was BROKEN: `SET
// LOCAL ROLE` changes `current_user` but NOT `session_user`, and the admin had
// to be a `WITH SET` member of every scope role, so an agent could pivot into
// any scope via a `SET role` function clause. With session_user = scope role
// that whole class is gone.
//
// The scope role is a non-superuser LOGIN role (a derived password only this
// runtime can compute; the agent has no network path to the aux DB),
// NOCREATEDB/NOCREATEROLE/NOINHERIT, with USAGE only on its own schema (PUBLIC
// revoked). It therefore cannot reach another
// scope's schema, read host files, run programs, load extensions, or connect out
// (engine-denied). search_path + statement_timeout are baked onto the role.
// sql_query runs in a READ-ONLY transaction (the write backstop). The
// validate_postgres.go denies are defense-in-depth.
//
// TIMEOUT POSTURE: a non-superuser role CAN durably ALTER its own role-level
// settings (Postgres permits it), so the baked statement_timeout is NOT
// tamper-proof — an `ALTER ROLE <self> SET statement_timeout` is blocked by the
// validator ONLY (pgDangerousDDLRe). The AUTHORITATIVE per-statement bound is
// therefore the ctx deadline applied by withTimeout in query/exec, not the
// baked GUC; a baked-setting tamper (or a validator-regex drift) is at worst a
// timeout regression the ctx deadline still catches, never a confinement break
// (a search_path tamper is inert — cross-schema USAGE is still required).
//
// The operator-provisioned ADMIN role (CREATEROLE + CREATE on the aux DB) is
// used ONLY to provision/drop scopes and never to run agent SQL — so the
// admin's authority is never reachable from an agent statement. Per-scope role
// passwords are derived HMAC(aux-admin-password, role-name) so every replica
// computes the same value without coordination (multi-replica), and the agent
// has no network path to the aux DB regardless.

// pgAdminMaxConns bounds the admin pool (provisioning + drop only — not the hot
// path). DefaultMaxScopePools bounds how many per-scope connection pools stay open
// at once (Config.MaxScopePools); the least-recently-used idle one is closed on overflow (mirrors the
// sqlite handle LRU). Each is a separate database, so a busy runtime touches far
// fewer distinct scopes than the cap within any short window.
const (
	pgAdminMaxConns      = 4
	DefaultMaxScopePools = 32
	// DefaultMaxConnections and DefaultConnectionsPerScope bound the
	// connections themselves (Config.MaxConnections, Config.ConnectionsPerScope).
	DefaultMaxConnections      = 64
	DefaultConnectionsPerScope = 2
)

// scopeConn is one live per-scope connection pool (authenticated as the scope
// role) plus its LRU stamp, in-flight refcount, and the stdlib registration key
// to unregister on close.
type scopeConn struct {
	db      *sql.DB
	connStr string
	used    uint64
	inUse   int
	tenant  string // whose scope it is, for the tenant's share
	closing bool   // retired from the open set; the last releaseScope finalizes it
}

// postgresBackend implements `backend` over the aux database.
type postgresBackend struct {
	cfg     Config
	admin   *sql.DB         // admin pool — provisioning/drop ONLY, never agent SQL
	baseCfg *pgx.ConnConfig // parsed admin DSN; template for per-scope DSNs
	secret  []byte          // HMAC key for per-scope role passwords (= admin password)

	vectors bool // pgvector present in the aux DB (RFC AA Phase 3c — vector columns)
	// sharedSchemas are the operator's READ-ONLY shared schemas (RFC AA Phase 3g)
	// that EXIST + passed name validation — baked onto every scope role's
	// search_path. Empty when none configured / all skipped.
	sharedSchemas []string

	mu          sync.Mutex
	provisioned map[string]bool        // schema names provisioned in THIS process
	provLocks   map[string]*sync.Mutex // per-schema provisioning lock (parallelize distinct scopes)
	scopes      map[string]*scopeConn  // per-scope connection pools, keyed by role name
	clock       uint64
	// adopting holds a place for each move of document tables under way
	// (adoptTables).
	adopting chan struct{}
	// retired holds the pools off the map that still have a holder: their
	// connections count until the last one lets go.
	retired map[*scopeConn]struct{}
	// roomMade is closed, and replaced, whenever a connection may have come free.
	roomMade chan struct{}
	// connWait is how long an operation waits for a connection.
	connWait time.Duration

	// names derives scope names: the installation id and the names version,
	// read once at boot (RFC HY). namesStale is set by the heartbeat when the
	// database's names change under this server (ErrNamesChanged).
	names      pgNamer
	namesStale atomic.Bool
	// The live-server marker and its heartbeat (postgres_install.go).
	markerID, markerHost string
	hbStop, hbDone       chan struct{}

	tempLimitWarn sync.Once // setTempFileLimit's refusal is logged once
	// tempLimitMissing is set once the admin role was refused temp_file_limit
	// on a scope role (sticky): scopes then run with the server's own limit.
	tempLimitMissing atomic.Bool
	// sharedFnsOpen: scope roles may call the shared functions
	// (revokeSharedFns); read once at boot.
	sharedFnsOpen bool
}

// tempFileLimitWarning is what health reports while the grant is missing.
const tempFileLimitWarning = "sql memory: temp_file_limit is not set on scope roles (the admin role lacks GRANT SET ON PARAMETER temp_file_limit, Postgres 15+); one scope's spilled sorts can fill the database server's disk. Grant it to the SQL Memory admin role"

// warnings lists what an operator should fix; health and the Manager report it.
func (b *postgresBackend) warnings() []string {
	var out []string
	if b.tempLimitMissing.Load() {
		out = append(out, tempFileLimitWarning)
	}
	if b.sharedFnsOpen {
		out = append(out, sharedFnsWarning)
	}
	return out
}

// pgVectorExtSchema is the dedicated schema the operator installs pgvector into
// (CREATE EXTENSION vector SCHEMA sqlmem_ext). When present, the runtime bakes it
// onto each scope role's search_path + grants USAGE, so an agent can use the
// `vector` type + distance operators in its own tables without CREATE EXTENSION.
// The schema holds ONLY the extension's type/operators (no cross-scope data), so
// it is a safe shared-read surface.
const pgVectorExtSchema = "sqlmem_ext"

// NewPostgres constructs a Manager backed by the postgres tier. It opens the
// admin pool, verifies connectivity, and detects the server version. The DSN
// must point at a SEPARATE database from the main loomcycle store, reached by a
// non-superuser admin role with CREATE on that database and CREATEROLE, and it
// must use PASSWORD authentication (the password keys per-scope role
// credentials). See docs/SQL_MEMORY.md for the provisioning recipe.
func NewPostgres(ctx context.Context, cfg Config) (*Manager, error) {
	b, err := newPostgresBackend(ctx, cfg)
	if err != nil {
		return nil, err
	}
	// Open transactions keep their connections between statements, and their
	// holder may need another scope's meanwhile. With half the connections out
	// of their reach, that one always comes free.
	if most := max(1, b.cfg.MaxConnections/2); cfg.MaxOpenTxns <= 0 || cfg.MaxOpenTxns > most {
		// One tenant's share of them shrinks with them, or it would no longer
		// keep a tenant from taking them all.
		if cfg.MaxOpenTxns > most && cfg.MaxOpenTxnsPerTenant > 0 {
			cfg.MaxOpenTxnsPerTenant = max(1, cfg.MaxOpenTxnsPerTenant*most/cfg.MaxOpenTxns)
		}
		cfg.MaxOpenTxns = most
	}
	return newManager(dialectPostgres, cfg, b), nil
}

func newPostgresBackend(ctx context.Context, cfg Config) (*postgresBackend, error) {
	if strings.TrimSpace(cfg.PgDSN) == "" {
		return nil, fmt.Errorf("sqlmem: postgres tier requires a non-empty aux DSN (LOOMCYCLE_SQLMEM_PG_DSN)")
	}
	if cfg.MaxScopePools <= 0 {
		cfg.MaxScopePools = DefaultMaxScopePools
	}
	if cfg.MaxConnections <= 0 {
		cfg.MaxConnections = DefaultMaxConnections
	}
	if cfg.ConnectionsPerScope <= 0 {
		cfg.ConnectionsPerScope = DefaultConnectionsPerScope
	}
	baseCfg, err := pgx.ParseConfig(cfg.PgDSN)
	if err != nil {
		return nil, fmt.Errorf("sqlmem: parse aux DSN: %w", err)
	}
	if baseCfg.Password == "" {
		return nil, fmt.Errorf("sqlmem: postgres tier requires the aux DSN to use password authentication (the admin password keys per-scope role credentials)")
	}

	admin := stdlib.OpenDB(*baseCfg)
	admin.SetMaxOpenConns(pgAdminMaxConns)
	admin.SetMaxIdleConns(pgAdminMaxConns / 2)
	admin.SetConnMaxIdleTime(5 * time.Minute)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := admin.PingContext(pingCtx); err != nil {
		_ = admin.Close()
		return nil, fmt.Errorf("sqlmem: connect aux postgres: %w", err)
	}
	// Every scope role connects through PUBLIC CONNECT (no per-scope grant: see
	// runProvisionDDL). A shared Postgres may have revoked it; the admin still
	// connects as the owner, so say it now rather than at the first scope op.
	// Not fatal: a deployment may never use SQL Memory.
	if ok, err := pgPublicHasConnect(pingCtx, admin); err != nil {
		slog.Warn("sqlmem: could not check CONNECT on the aux database", "database", baseCfg.Database, "err", err)
	} else if !ok {
		slog.Error("sqlmem: PUBLIC lacks CONNECT on the aux database; every SQL Memory and Document op will fail with permission denied until the owner grants it",
			"database", baseCfg.Database, "remedy", connectGrantSQL(baseCfg.Database), "why", connectGrantWhy)
	}
	// Probe for pgvector: the operator-installed `vector` type living in the
	// dedicated sqlmem_ext schema enables Phase-3c vector columns. Both must be
	// present (a stray `vector` type elsewhere isn't reachable by scope roles).
	var vectors bool
	_ = admin.QueryRowContext(pingCtx,
		`SELECT EXISTS(
		   SELECT 1 FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
		    WHERE t.typname = 'vector' AND n.nspname = $1)`, pgVectorExtSchema).Scan(&vectors)
	// Provision the bookkeeping schema: the GC last-used table (Phase 3d) and the
	// snapshot scope-identity registry (Phase 3e). Both are cheap and unconditional
	// — the registry must exist whether or not GC is on, since snapshot capture is
	// opt-in and orthogonal to GC, and the hashed schema name alone can't recover a
	// scope's (tenant, scope, scope_id) for the dump.
	if err := ensureMetaTable(pingCtx, admin); err != nil {
		_ = admin.Close()
		return nil, fmt.Errorf("sqlmem: provision meta tables: %w", err)
	}
	// Register this server's live marker and read the names in force. A rename
	// command left half done stops the boot (RFC HY §4).
	inst, markerID, err := registerServer(pingCtx, admin, cfg.Version)
	if err != nil {
		_ = admin.Close()
		return nil, err
	}
	sharedFnsOpen, remedy, err := revokeSharedFns(pingCtx, admin)
	if err != nil {
		slog.Error("sqlmem: could not check or revoke the shared functions", "err", err)
	}
	if sharedFnsOpen {
		slog.Error(sharedFnsWarning, "database", baseCfg.Database, "remedy", remedy)
	}
	host, _ := os.Hostname()
	shared := validateSharedSchemas(pingCtx, admin, cfg.SharedSchemas)
	b := &postgresBackend{
		cfg:           cfg,
		admin:         admin,
		baseCfg:       baseCfg,
		secret:        []byte(baseCfg.Password),
		vectors:       vectors,
		sharedSchemas: shared,
		sharedFnsOpen: sharedFnsOpen,
		provisioned:   make(map[string]bool),
		provLocks:     make(map[string]*sync.Mutex),
		scopes:        make(map[string]*scopeConn),
		adopting:      make(chan struct{}, pgAdminMaxConns/2),
		retired:       make(map[*scopeConn]struct{}),
		roomMade:      make(chan struct{}),
		connWait:      pgConnWait,
		names:         pgNamer{installation: inst.id, version: inst.namesVersion},
		markerID:      markerID,
		markerHost:    host,
	}
	b.startHeartbeat()
	return b, nil
}

// pgSharedSchemaRe is the shape an operator-configured shared schema name must
// match before it is interpolated into search_path DDL (RFC AA Phase 3g). A
// plain lowercase identifier — postgres folds unquoted identifiers to lowercase,
// and the recipe creates lowercase schemas. Belt-and-braces over the
// operator-trusted config (a typo / injection attempt is rejected, not run).
var pgSharedSchemaRe = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// validateSharedSchemas filters the configured shared schemas down to the ones
// that pass name validation AND actually exist in the aux DB. An invalid or
// missing name is SKIPPED with a boot warning (never fatal — a misconfigured
// shared schema must not take the runtime down), mirroring the pgvector probe.
// The reserved sqlmem_* / information_schema / pg_* namespaces are refused so a
// shared schema can't shadow the runtime's own.
func validateSharedSchemas(ctx context.Context, admin *sql.DB, names []string) []string {
	var out []string
	for _, name := range names {
		if !pgSharedSchemaRe.MatchString(name) {
			slog.Warn("sqlmem: shared schema skipped — not a valid lowercase identifier", "schema", name)
			continue
		}
		if strings.HasPrefix(name, "sqlmem_") || strings.HasPrefix(name, "pg_") || name == "information_schema" || name == "public" {
			// `public` is refused too: on PG ≤14 it ships CREATE-to-PUBLIC by
			// default, so exposing it could turn the shared schema into a WRITABLE
			// cross-tenant surface — the opposite of read-only. Operators use a
			// dedicated schema (the recipe's `refdata`).
			slog.Warn("sqlmem: shared schema skipped — reserved namespace", "schema", name)
			continue
		}
		var exists bool
		if err := admin.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM information_schema.schemata WHERE schema_name = $1)`, name).Scan(&exists); err != nil || !exists {
			slog.Warn("sqlmem: shared schema skipped — not found in the aux DB (create + GRANT SELECT first; see docs/SQL_MEMORY.md)", "schema", name)
			continue
		}
		out = append(out, name)
		slog.Info("sqlmem: read-only shared schema exposed to all scopes (global, cross-tenant)", "schema", name)
	}
	return out
}

// vectorsEnabled reports whether the postgres tier can serve vector columns
// (pgvector installed in sqlmem_ext).
func (b *postgresBackend) vectorsEnabled() bool { return b.vectors }

// q double-quotes a postgres identifier. Scope identifiers are validated hex
// (pgNamer.names); the base DB name is operator-trusted; the escaping is
// belt-and-braces.
func q(ident string) string { return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"` }

// lit renders a single-quoted string literal (a role name in a DO block, or the
// derived password). Inputs are validated hex; escaping is belt-and-braces.
func lit(s string) string { return `'` + strings.ReplaceAll(s, `'`, `''`) + `'` }

// derivePassword computes the per-scope role password as
// HMAC-SHA256(admin-password, role-name). Deterministic across replicas (no
// coordination) and unknown without the admin password.
func (b *postgresBackend) derivePassword(role string) string {
	m := hmac.New(sha256.New, b.secret)
	m.Write([]byte(role))
	return hex.EncodeToString(m.Sum(nil))
}

// provLock returns the per-schema provisioning mutex (created on first use), so
// concurrent first-touches of the SAME scope serialize while DISTINCT scopes
// provision in parallel.
func (b *postgresBackend) provLock(schema string) *sync.Mutex {
	b.mu.Lock()
	defer b.mu.Unlock()
	l, ok := b.provLocks[schema]
	if !ok {
		l = &sync.Mutex{}
		b.provLocks[schema] = l
	}
	return l
}

// provision lazily creates the scope schema + its dedicated LOGIN role (USAGE on
// its own schema only; search_path + statement_timeout baked in; password set to
// the derived value so the runtime can authenticate as it). Idempotent and
// tolerant of the cross-replica race; cached per process. The DDL runs on the
// admin pool in autocommit (NOT inside a caller's transaction).
//
// key is the scope this (schema, role) was derived from — passed so a durable
// scope's identity can be recorded in scope_registry for snapshot capture (the
// hashed schema name is one-way). The registry write is part of the success
// criteria (not cached on failure → retried) so coverage self-heals; the run
// scope is never registered (it is not snapshotted).
func (b *postgresBackend) provision(ctx context.Context, schema, role string, key ScopeKey) error {
	if err := b.checkNames(); err != nil {
		return err
	}
	b.mu.Lock()
	done := b.provisioned[schema]
	b.mu.Unlock()
	if done {
		return nil
	}

	// Serialize provisioning of THIS schema only (distinct scopes parallelize).
	lk := b.provLock(schema)
	lk.Lock()
	defer lk.Unlock()
	b.mu.Lock()
	done = b.provisioned[schema]
	b.mu.Unlock()
	if done {
		return nil
	}

	// The doc plane needs its scope's agent plane: the registry, the GC
	// bookkeeping and snapshot listing all key on the agent schema, so a scope
	// that only ever held documents is listed and swept like any other.
	if key.isDoc() {
		agentKey := key.wholeScope()
		as, ar, err := b.names.names(agentKey)
		if err != nil {
			return err
		}
		if err := b.provision(ctx, as, ar, agentKey); err != nil {
			return err
		}
	}
	if err := b.refuseUnmigrated(ctx, schema, key); err != nil {
		return err // NOT cached → refused again until resolved
	}
	if err := b.runProvisionDDL(ctx, schema, role, key.isDoc()); err != nil {
		return err // NOT cached → the next op retries (self-heal)
	}
	if key.Scope != runScope && !key.isDoc() {
		if err := b.registerScope(ctx, schema, key); err != nil {
			return fmt.Errorf("sqlmem: register scope: %w", err) // NOT cached → retry
		}
	}
	b.mu.Lock()
	b.provisioned[schema] = true
	b.mu.Unlock()
	return nil
}

// runProvisionDDL executes the provisioning statements in one transaction
// that first claims the role (provisionTx), with a small bounded retry on
// transient serialization errors and on a CREATE ROLE that lost a race.
func (b *postgresBackend) runProvisionDDL(ctx context.Context, schema, role string, doc bool) error {
	pw := b.derivePassword(role)
	// search_path = the scope schema first, then sqlmem_ext (the pgvector type +
	// operators) when vectors are enabled — so unqualified table refs go to the
	// scope schema and the `vector` type/operators resolve. USAGE on sqlmem_ext is
	// granted to PUBLIC once by the operator (a per-scope GRANT would contend on
	// the shared schema ACL row, like the dropped per-scope GRANT CONNECT).
	searchPath := q(schema)
	if b.vectors {
		searchPath = q(schema) + ", " + q(pgVectorExtSchema)
	}
	// Append the operator's read-only shared schemas (RFC AA Phase 3g) AFTER the
	// scope schema (+ sqlmem_ext), so an unqualified ref hits the scope's own
	// table first (shadowing) and CREATE TABLE still lands in the scope schema
	// (the role has CREATE only there). Names are pre-validated in
	// validateSharedSchemas, so q() interpolation is safe.
	// The doc plane does not get them: they are reference data for agents, and the
	// Document tool's role reads nothing outside its own schema.
	if !doc {
		for _, sh := range b.sharedSchemas {
			searchPath += ", " + q(sh)
		}
	}
	stmts := []string{
		fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS %s`, q(schema)),
		// Keep the role password in sync with the current derivation (idempotent).
		fmt.Sprintf(`ALTER ROLE %s WITH PASSWORD %s`, q(role), lit(pw)),
		fmt.Sprintf(`ALTER ROLE %s SET search_path TO %s`, q(role), searchPath),
		fmt.Sprintf(`REVOKE ALL ON SCHEMA %s FROM PUBLIC`, q(schema)),
		fmt.Sprintf(`GRANT USAGE, CREATE ON SCHEMA %s TO %s`, q(schema), q(role)),
		// NOTE: no per-scope GRANT CONNECT — the scope role connects via the aux
		// DB's default PUBLIC CONNECT. Granting CONNECT per scope would update the
		// shared pg_database ACL row, and concurrent first-touches of DISTINCT
		// scopes would then collide ("tuple concurrently updated"). The aux DB is
		// dedicated; per-scope SCHEMA isolation (not DB CONNECT) is the boundary.
	}
	if b.cfg.StatementTimeoutMS > 0 {
		stmts = append(stmts, fmt.Sprintf(`ALTER ROLE %s SET statement_timeout TO '%dms'`, q(role), b.cfg.StatementTimeoutMS))
	}
	// What one of the agent's queries may use of the database server: work_mem
	// per sort or hash in memory (the agent cannot raise it: set_config is
	// refused, and SET and ALTER ROLE never reach the server), temp_file_limit
	// on disk for what spills past it.
	stmts = append(stmts, fmt.Sprintf(`ALTER ROLE %s SET work_mem TO '%s'`, q(role), pgScopeWorkMem))

	for attempt := 0; ; attempt++ {
		err := b.provisionTx(ctx, schema, role, pw, stmts)
		if err == nil {
			return nil
		}
		// A duplicate is a CREATE ROLE that lost the race to another
		// deployment: the retry finds the role and refuses it.
		if (isTransientRace(err) || isAlreadyExists(err)) && attempt < 2 {
			continue
		}
		return fmt.Errorf("sqlmem: provision scope: %w", err)
	}
}

// THE ROLE BELONGS TO WHOEVER CREATED IT. Scope role names are derived from
// the scope key alone and Postgres roles are cluster-wide, so a second
// deployment on the same cluster (its own database) derives the first one's
// role for the same scope: tenant "default" exists everywhere. Provisioning
// used to skip CREATE ROLE for an existing role and then set its password,
// settings and grants, which took the role over wherever the admin role was
// allowed to alter it (a superuser, an admin role both deployments share, any
// CREATEROLE role on Postgres 15 and older): the first deployment lost its
// connections and the second learned a password that opens the first one's
// schemas.
//
// Ownership is recorded in this database (sqlmem_meta.scope_roles), by name
// AND oid, so a record outlives neither the role nor a role of the same name
// made again by someone else. The record is the only signal that tells two
// deployments sharing one admin role apart: ADMIN OPTION on the role
// (pg_auth_members) does not, and a superuser holds every privilege. A role
// provisioned before the record existed is recognised by its grant on the
// schema of the same name in this database: only this database's schema owner
// gives one, and provisioning gives it only after the claim. A schema of that
// name without the grant (left by a provisioning another deployment's role
// refused) is no claim. Role names become per-deployment only with RFC HY
// (per-deployment names); until then a refused scope cannot be used here.
//
// A record is not enough when the role was taken over before the record
// existed: then BOTH deployments recorded it. Such a role owns objects in the
// other deployment's database: the tables its agent and its Document tool
// created there. That shows on the cluster as owner dependencies
// (pg_shdepend deptype 'o') with that database's dbid. A role this deployment
// made owns objects only here: provisioning creates and grants only in this
// database. So a claimed role that owns objects in another database is
// refused on both sides, and the operator decides (RFC HY rulings 4 and 6).
//
// Only owner dependencies count, because only they need a claim on the role:
// making the role own an object takes membership in it (SET ROLE, ALTER ...
// OWNER TO) or a superuser. Anyone who owns an object may GRANT on it to any
// role (deptype 'a') or name the role in a policy ('r'), so those rows would
// let an unrelated user of the cluster veto this deployment's own role. A
// grant to the role on a schema in another database (what another
// deployment's provisioning leaves before any table) and a session of the
// role there are reported, never refused on: the record decides.

// roleState is what the cluster says about a scope role (roleOwnership).
type roleState struct {
	exists bool
	// owned: this deployment claims the role (recorded under its current oid,
	// or granted a privilege on its schema in this database: a role from before
	// the record).
	owned bool
	// shared: the role owns objects in another database of the cluster. Only a
	// claimed role that is not shared is this deployment's to change.
	shared bool
	// sessionElsewhere and grantElsewhere are warnings only, as anyone may
	// cause them: a session of the role on another database, and a grant to it
	// on a schema in another database. Another deployment that provisioned the
	// role leaves such a grant, but its schema's name is not readable from this
	// database, so the grant alone cannot be told apart from an outsider's.
	sessionElsewhere bool
	grantElsewhere   bool
}

// roleOwnership reads the role's roleState; a role that does not exist reads
// as the zero value.
func roleOwnership(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, schema, role string) (roleState, error) {
	// pg_shdepend: refobjid is the role (refclassid pg_authid); dbid is the
	// database of the dependent object (0 for a shared object, which
	// provisioning never makes the role own). pg_stat_activity: datid and
	// usesysid are readable without pg_read_all_stats; datid is null for a
	// background process.
	st := roleState{exists: true}
	err := db.QueryRowContext(ctx,
		`WITH cur AS (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())
		 SELECT EXISTS (SELECT 1 FROM sqlmem_meta.scope_roles s
		                 WHERE s.role_name = r.rolname AND s.role_oid = r.oid)
		     OR EXISTS (SELECT 1 FROM pg_catalog.pg_namespace n, aclexplode(n.nspacl) a
		                 WHERE n.nspname = $2 AND a.grantee = r.oid),
		        EXISTS (SELECT 1 FROM pg_catalog.pg_shdepend d, cur
		                 WHERE d.refclassid = 'pg_catalog.pg_authid'::regclass AND d.refobjid = r.oid
		                   AND d.deptype = 'o' AND d.dbid <> 0 AND d.dbid <> cur.oid),
		        EXISTS (SELECT 1 FROM pg_catalog.pg_stat_activity a, cur
		                 WHERE a.usesysid = r.oid AND a.datid IS NOT NULL AND a.datid <> cur.oid),
		        EXISTS (SELECT 1 FROM pg_catalog.pg_shdepend d, cur
		                 WHERE d.refclassid = 'pg_catalog.pg_authid'::regclass AND d.refobjid = r.oid
		                   AND d.deptype = 'a' AND d.classid = 'pg_catalog.pg_namespace'::regclass
		                   AND d.dbid <> 0 AND d.dbid <> cur.oid)
		   FROM pg_catalog.pg_roles r WHERE r.rolname = $1`, role, schema).
		Scan(&st.owned, &st.shared, &st.sessionElsewhere, &st.grantElsewhere)
	if errors.Is(err, sql.ErrNoRows) {
		return roleState{}, nil
	}
	if err != nil {
		return roleState{}, err
	}
	return st, nil
}

// recordRoleSQL records the role, under its current oid, as this deployment's.
const recordRoleSQL = `INSERT INTO sqlmem_meta.scope_roles (role_name, role_oid)
	SELECT rolname, oid FROM pg_catalog.pg_roles WHERE rolname = $1
	ON CONFLICT (role_name) DO UPDATE SET role_oid = EXCLUDED.role_oid`

// roleLockSQL serialises the claim and drop of one role between the replicas
// of this deployment (they share this database; another deployment's do not,
// and need not).
const roleLockSQL = `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`

// provisionTx creates the scope role, or proves this deployment owns the one
// that exists, records it, and runs stmts (its schema, password, settings and
// grants), all in one transaction under the role's lock: nothing changes a role
// this deployment does not own (ErrScopeRoleNotOwned), and replicas
// provisioning one scope at once take turns rather than collide on the role's
// catalog rows.
func (b *postgresBackend) provisionTx(ctx context.Context, schema, role, pw string, stmts []string) error {
	tx, err := b.admin.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, roleLockSQL, role); err != nil {
		return err
	}
	st, err := roleOwnership(ctx, tx, schema, role)
	if err != nil {
		return err
	}
	if st.exists && !st.owned {
		slog.ErrorContext(ctx, "sqlmem: a scope role on this Postgres cluster was created by another deployment; the scope is refused and the role left unchanged",
			"role", role, "remedy", "give each deployment its own Postgres cluster")
		return ErrScopeRoleNotOwned
	}
	if st.shared {
		slog.ErrorContext(ctx, "sqlmem: a scope role this deployment recorded also owns objects in another database on this Postgres cluster; the scope is refused and the role left unchanged",
			"role", role, "remedy", "decide which deployment keeps the role; give each deployment its own Postgres cluster")
		return ErrScopeRoleNotOwned
	}
	if st.sessionElsewhere {
		slog.WarnContext(ctx, "sqlmem: a scope role has a session on another database on this Postgres cluster; this deployment's record decides, so the scope is served",
			"role", role)
	}
	if st.grantElsewhere {
		slog.WarnContext(ctx, "sqlmem: a scope role is granted a schema in another database on this Postgres cluster; another deployment may have provisioned it, but anyone may grant, so the scope is served",
			"role", role)
	}
	if !st.exists {
		// #nosec G201 -- role is runtime-derived hex checked by pgIdentRe and goes in through q(); the password is hex through lit(); DDL takes no bind parameters
		create := fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD %s NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION`, q(role), lit(pw))
		if _, err := tx.ExecContext(ctx, create); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, recordRoleSQL, role); err != nil {
		return err
	}
	for _, s := range stmts {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return err
		}
	}
	if err := b.setTempFileLimit(ctx, tx, role); err != nil {
		return err
	}
	return tx.Commit()
}

// pgScopeWorkMem and pgScopeTempFileLimit are the memory bounds baked onto
// every scope role. Postgres's own default work_mem is 4MB; 16MB keeps an
// agent's ordinary sorts in memory while a query of many sort and hash nodes
// stays in the tens of MiB. temp_file_limit caps the disk one session's
// spilled sorts may take.
const (
	pgScopeWorkMem       = "16MB"
	pgScopeTempFileLimit = "1GB"
)

// setTempFileLimit bakes temp_file_limit onto the scope role. It is a
// superuser setting: the documented admin (CREATEROLE, not superuser) may set
// it only when granted SET on it (Postgres 15+: GRANT SET ON PARAMETER
// temp_file_limit TO <admin>), so a refusal is logged once and the scope is
// provisioned without it rather than not at all: the role cannot raise the
// server's own temp_file_limit either way. It runs in the provisioning
// transaction, behind a savepoint so a refusal does not abort it; the error
// returned is only the savepoint's own.
func (b *postgresBackend) setTempFileLimit(ctx context.Context, tx *sql.Tx, role string) error {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT sqlmem_temp_file_limit`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER ROLE %s SET temp_file_limit TO '%s'`, q(role), pgScopeTempFileLimit))
	if err != nil {
		if _, rerr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT sqlmem_temp_file_limit`); rerr != nil {
			return rerr
		}
	}
	switch {
	case err == nil:
	case pgCodeIn(err, "42501" /*insufficient_privilege*/):
		b.tempLimitMissing.Store(true)
		b.tempLimitWarn.Do(func() {
			slog.ErrorContext(ctx, "sqlmem: the admin role may not set temp_file_limit on scope roles; grant it with GRANT SET ON PARAMETER temp_file_limit TO <admin role> (Postgres 15+)", "err", err)
		})
	default:
		slog.WarnContext(ctx, "sqlmem: set temp_file_limit on a scope role failed", "err", err)
	}
	return nil
}

// openScopeDB registers a per-scope pgx config (admin DSN with the user/password
// swapped to the scope role) and opens a small pool against it. Returns the
// stdlib registration key so close() can unregister it.
func (b *postgresBackend) openScopeDB(role string) (*sql.DB, string, error) {
	scfg := b.baseCfg.Copy()
	scfg.User = role
	scfg.Password = b.derivePassword(role)
	connStr := stdlib.RegisterConnConfig(scfg)
	db, err := sql.Open("pgx", connStr)
	if err != nil {
		stdlib.UnregisterConnConfig(connStr)
		return nil, "", fmt.Errorf("sqlmem: open scope conn: %w", err)
	}
	db.SetMaxOpenConns(b.cfg.ConnectionsPerScope)
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(5 * time.Minute)
	return db, connStr, nil
}

// pgConnWait is how long an operation waits for a connection when all of
// Config.MaxConnections are in use.
const pgConnWait = 5 * time.Second

// acquireScope returns the (cached or freshly opened) per-scope pool and pins it
// (inUse++) so it cannot be closed mid-op, for ONE connection at a time. Pair
// with releaseScope(sc) — the returned *scopeConn is the release IDENTITY
// (releasing by role would race a concurrent invalidate+reopen that replaced the
// map entry under the same key).
//
// It waits while every connection is in use (ErrConnectionsBusy after
// connWait). An operation that needs two scopes at once must take them in one
// acquireScopes: two that each held one and waited for the other's would wait
// for nothing.
func (b *postgresBackend) acquireScope(ctx context.Context, tenant, role string) (*scopeConn, error) {
	scs, err := b.acquireScopes(ctx, tenant, role)
	if err != nil {
		return nil, err
	}
	return scs[0], nil
}

// acquireScopes is acquireScope for several distinct roles of one tenant, all
// or none.
func (b *postgresBackend) acquireScopes(ctx context.Context, tenant string, roles ...string) ([]*scopeConn, error) {
	if err := b.checkNames(); err != nil {
		return nil, err
	}
	var timeout <-chan time.Time
	for {
		scs, wait, err := b.tryAcquireScopes(tenant, roles)
		if err != nil || scs != nil {
			return scs, err
		}
		if timeout == nil {
			t := time.NewTimer(b.connWait)
			defer t.Stop()
			timeout = t.C
		}
		select {
		case <-wait:
		case <-timeout:
			return nil, ErrConnectionsBusy
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// tryAcquireScopes pins the pools of roles if their connections fit, closing
// idle pools for room. Otherwise it returns a channel closed when to try again.
func (b *postgresBackend) tryAcquireScopes(tenant string, roles []string) ([]*scopeConn, <-chan struct{}, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	need, take := 0, len(roles)
	for _, role := range roles {
		if sc, ok := b.scopes[role]; ok {
			if sc.inUse >= b.cfg.ConnectionsPerScope {
				take-- // it waits inside the pool for one of the scope's own
			}
			need += b.connsOf(sc, 1) - b.connsOf(sc, 0)
		} else {
			need++
		}
	}
	// A tenant that uses none is let through whatever it asks for: two scopes at
	// once may be above the share of a very small cap.
	if used := b.tenantInUseLocked(tenant); take > 0 && used > 0 && used+take > b.tenantShare() {
		return nil, b.roomMade, nil
	}
	for need > 0 && b.connsLocked()+need > b.cfg.MaxConnections {
		if !b.evictIdleLocked(roles) && !b.closeSpareLocked(roles) {
			return nil, b.roomMade, nil
		}
	}
	scs := make([]*scopeConn, 0, len(roles))
	for _, role := range roles {
		b.clock++
		sc, ok := b.scopes[role]
		if !ok {
			db, connStr, err := b.openScopeDB(role)
			if err != nil {
				for _, sc := range scs {
					sc.inUse--
				}
				return nil, nil, err
			}
			sc = &scopeConn{db: db, connStr: connStr, tenant: tenant}
			b.scopes[role] = sc
		}
		sc.used = b.clock
		sc.inUse++
		scs = append(scs, sc)
	}
	for len(b.scopes) > b.cfg.MaxScopePools && b.evictIdleLocked(nil) {
	}
	return scs, nil, nil
}

// tenantShare is how many connections one tenant's operations may use at once:
// three quarters, so a tenant busy in many scopes cannot keep every other one
// waiting.
func (b *postgresBackend) tenantShare() int {
	return b.cfg.MaxConnections - b.cfg.MaxConnections/4
}

// tenantInUseLocked is how many connections the tenant's operations use now.
// Its idle ones are not counted: another tenant's operation closes them.
func (b *postgresBackend) tenantInUseLocked(tenant string) int {
	n := 0
	count := func(sc *scopeConn) {
		if sc.tenant == tenant {
			n += min(sc.inUse, b.cfg.ConnectionsPerScope)
		}
	}
	for _, sc := range b.scopes {
		count(sc)
	}
	for sc := range b.retired {
		count(sc)
	}
	return n
}

// connsOf is how many connections a pool counts for with more operations on it:
// those open, idle ones included, or one per operation where that is more (the
// operation has yet to open it), up to ConnectionsPerScope; past that,
// operations wait inside the pool. A pool counts for one at least.
func (b *postgresBackend) connsOf(sc *scopeConn, more int) int {
	return max(1, sc.db.Stats().OpenConnections, min(sc.inUse+more, b.cfg.ConnectionsPerScope))
}

// connsLocked is what all scope pools count for.
func (b *postgresBackend) connsLocked() int {
	n := 0
	for _, sc := range b.scopes {
		n += b.connsOf(sc, 0)
	}
	for sc := range b.retired {
		n += b.connsOf(sc, 0)
	}
	return n
}

// closeSpareLocked closes an idle connection of a pool that is in use, never
// one of keep, and reports whether there was one: a long transaction may hold
// the pool's other connection for a while.
func (b *postgresBackend) closeSpareLocked(keep []string) bool {
	for role, sc := range b.scopes {
		if before := b.connsOf(sc, 0); before > max(1, min(sc.inUse, b.cfg.ConnectionsPerScope)) && !slices.Contains(keep, role) {
			sc.db.SetMaxIdleConns(0)
			sc.db.SetMaxIdleConns(1)
			if b.connsOf(sc, 0) < before {
				return true
			}
		}
	}
	return false
}

// madeRoomLocked wakes the operations waiting for a connection.
func (b *postgresBackend) madeRoomLocked() {
	close(b.roomMade)
	b.roomMade = make(chan struct{})
}

// releaseScope drops one in-flight reference on the exact pool acquireScope
// returned. If that pool has been retired (closing) and this was the last
// holder, it is finalized here — so a retire never tears the pool out from
// under a live op.
func (b *postgresBackend) releaseScope(sc *scopeConn) {
	b.mu.Lock()
	if sc.inUse > 0 {
		sc.inUse--
	}
	finalize := sc.inUse == 0 && sc.closing
	if !finalize {
		b.madeRoomLocked()
	}
	b.mu.Unlock()
	if finalize {
		b.finalizeScope(sc)
		b.mu.Lock()
		delete(b.retired, sc)
		b.madeRoomLocked()
		b.mu.Unlock()
	}
}

// finalizeScope closes a retired (already off-map) pool and unregisters its
// config. Only ever called at inUse==0, so db.Close() returns promptly.
func (b *postgresBackend) finalizeScope(sc *scopeConn) {
	if err := sc.db.Close(); err != nil {
		slog.Warn("sqlmem: close scope pool failed", "err", err)
	}
	stdlib.UnregisterConnConfig(sc.connStr)
}

// evictIdleLocked closes the least-recently-used IDLE scope pool, never one of
// keep, and reports whether there was one. Caller holds b.mu.
func (b *postgresBackend) evictIdleLocked(keep []string) bool {
	var lru string
	var lruUsed uint64
	for role, sc := range b.scopes {
		if sc.inUse > 0 || slices.Contains(keep, role) {
			continue
		}
		if lru == "" || sc.used < lruUsed {
			lru, lruUsed = role, sc.used
		}
	}
	if lru == "" {
		return false
	}
	b.retireScopeLocked(lru)
	return true
}

// retireScopeLocked removes a scope pool from the open set: closed immediately
// if idle, else flagged so the last releaseScope finalizes it (a force-close
// would break a live holder's next physical connect after UnregisterConnConfig).
// Caller holds b.mu.
func (b *postgresBackend) retireScopeLocked(role string) {
	sc, ok := b.scopes[role]
	if !ok {
		return
	}
	delete(b.scopes, role)
	if sc.inUse == 0 {
		b.finalizeScope(sc)
		b.madeRoomLocked()
		return
	}
	sc.closing = true
	b.retired[sc] = struct{}{}
}

// invalidate forgets a scope's provisioned flag + provisioning lock and retires
// its pool, so the next op re-provisions + reconnects. Used to self-heal an auth
// failure (e.g. a role whose password drifted from the current derivation).
func (b *postgresBackend) invalidate(schema, role string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.provisioned, schema)
	delete(b.provLocks, schema)
	b.retireScopeLocked(role)
}

// pgDefaultMaxBodyLen is pgproto3's own ceiling on one backend message, put
// back on a connection once an agent's statement is done with it.
const pgDefaultMaxBodyLen = 0x3fffffff - 1

// pgMaxBodyHeadroom is what a message may hold past the value length limit: a
// row's column count and lengths, and the row's other, small columns.
const pgMaxBodyHeadroom = 1 << 20

// agentConn takes a scope pool connection for one agent operation. When
// limited, the connection's protocol reader refuses any backend message whose
// length header says it is over valueLengthLimit + pgMaxBodyHeadroom, before
// it reads the body: a DataRow of any size, from any statement (a rule's
// SELECT action behind a plain INSERT included), never reaches the heap. This
// is the hard bound on postgres; the statement checks and the query wrapper
// are earlier, clearer refusals. pgconn closes a connection whose read
// failed, and database/sql then discards it.
//
// On release the limit is put back (the same pool serves the runtime's own
// reads, snapshot dumps and the Document tool's image bytes, which are not held
// to it) and the session is reset (resetAgentConn). The caller has ended its
// transaction by then.
func (b *postgresBackend) agentConn(ctx context.Context, db *sql.DB, limited bool) (*sql.Conn, func(), error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !limited {
		return conn, func() { _ = conn.Close() }, nil
	}
	set := func(n int) error {
		return conn.Raw(func(dc any) error {
			c, ok := dc.(*stdlib.Conn)
			if !ok {
				return fmt.Errorf("sqlmem: unexpected postgres driver connection %T", dc)
			}
			c.Conn().PgConn().Frontend().SetMaxBodyLen(n)
			return nil
		})
	}
	if err := set(valueLengthLimit(b.cfg) + pgMaxBodyHeadroom); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, func() { resetAgentConn(conn) }, nil
}

// query runs a (already-validated, read-only) statement on the scope connection
// in a READ-ONLY transaction (the write backstop). No SET LOCAL ROLE: the
// connection's session_user IS the scope role.
func (b *postgresBackend) query(ctx context.Context, key ScopeKey, statement string, args []any, maxBytes int) (*QueryResult, error) {
	schema, role, err := b.names.names(key)
	if err != nil {
		return nil, err
	}
	if err := b.provision(ctx, schema, role, key); err != nil {
		return nil, err
	}
	return b.readScope(ctx, key.Tenant, schema, role, statement, args, maxBytes)
}

// queryExisting reads a schema this process may never have provisioned without
// provisioning it: the catalog says whether it is there, and the read runs as
// its role as it stands.
func (b *postgresBackend) queryExisting(ctx context.Context, key ScopeKey, statement string, args []any) (*QueryResult, error) {
	schema, role, err := b.names.names(key)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	done := b.provisioned[schema]
	b.mu.Unlock()
	if !done {
		var ok bool
		if err := b.admin.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, schema).Scan(&ok); err != nil {
			return nil, fmt.Errorf("sqlmem: scope exists: %w", err)
		}
		if !ok {
			return nil, ErrPlaneAbsent
		}
	}
	return b.readScope(ctx, key.Tenant, schema, role, statement, args, 0)
}

// readScope runs a read on a provisioned scope as its role.
func (b *postgresBackend) readScope(ctx context.Context, tenant, schema, role, statement string, args []any, maxBytes int) (*QueryResult, error) {
	sc, err := b.acquireScope(ctx, tenant, role)
	if err != nil {
		return nil, err
	}
	defer b.releaseScope(sc)

	qctx, cancel := withTimeout(b.cfg, ctx)
	defer cancel()

	// A capped read is an agent's statement (agentConn).
	conn, done, err := b.agentConn(qctx, sc.db, maxBytes > 0)
	if err != nil {
		return nil, b.healAuth(schema, role, err)
	}
	defer done()
	tx, err := conn.BeginTx(qctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, b.healAuth(schema, role, err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(qctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectRows(rows, b.cfg.MaxRows, maxBytes)
}

// exec runs a (already-validated, read-write) statement on the scope connection.
// The quota is checked first (the scope role can read its own schema's sizes).
func (b *postgresBackend) exec(ctx context.Context, key ScopeKey, statement string, args []any, quotaOverride int) (*ExecResult, error) {
	schema, role, err := b.names.names(key)
	if err != nil {
		return nil, err
	}
	if err := b.provision(ctx, schema, role, key); err != nil {
		return nil, err
	}
	sc, err := b.acquireScope(ctx, key.Tenant, role)
	if err != nil {
		return nil, err
	}
	defer b.releaseScope(sc)

	ectx, cancel := withTimeout(b.cfg, ctx)
	defer cancel()

	// A write to the agent plane is an agent's statement (agentConn); the
	// document plane's writes are the Document tool's own.
	conn, done, err := b.agentConn(ectx, sc.db, !key.isDoc())
	if err != nil {
		return nil, b.healAuth(schema, role, err)
	}
	defer done()
	tx, err := conn.BeginTx(ectx, nil)
	if err != nil {
		return nil, b.healAuth(schema, role, err)
	}
	defer func() { _ = tx.Rollback() }()

	if quota := effectiveQuota(b.cfg, quotaOverride); quota > 0 {
		size, err := b.scopeSizeBytes(ectx, tx, key)
		if err != nil {
			return nil, fmt.Errorf("sqlmem: quota check: %w", err)
		}
		if size >= int64(quota) {
			return nil, &QuotaError{Size: size, Quota: int64(quota)}
		}
	}

	r, err := tx.ExecContext(ectx, statement, args...)
	if err != nil {
		return nil, err
	}
	out := &ExecResult{}
	if n, err := r.RowsAffected(); err == nil {
		out.RowsAffected = n
	}
	// Postgres has no implicit last-insert id (use RETURNING); leave 0.
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// healAuth self-heals a wedged scope on an authentication failure (a role whose
// password drifted from the derivation, e.g. after a partial provision): it
// invalidates the cache so the next op re-provisions, and returns the error.
// A connect refused for want of CONNECT gets the operator's remedy attached.
func (b *postgresBackend) healAuth(schema, role string, err error) error {
	if isAuthError(err) {
		b.invalidate(schema, role)
	}
	return explainConnectDenied(b.baseCfg.Database, err)
}

// beginTx provisions the scope, pins a per-scope-pool connection (authenticated
// as the scope role) so it is not evicted while the txn is open, and opens a
// transaction on it. release drops the pin.
func (b *postgresBackend) beginTx(ctx context.Context, key ScopeKey) (*sql.Tx, func(), error) {
	schema, role, err := b.names.names(key)
	if err != nil {
		return nil, nil, err
	}
	if err := b.provision(ctx, schema, role, key); err != nil {
		return nil, nil, err
	}
	sc, err := b.acquireScope(ctx, key.Tenant, role)
	if err != nil {
		return nil, nil, err
	}
	// A transaction on the agent plane is an agent's (sql_begin), and holds
	// the protocol cap for its life (agentConn).
	conn, done, err := b.agentConn(ctx, sc.db, !key.isDoc())
	if err != nil {
		b.releaseScope(sc)
		return nil, nil, b.healAuth(schema, role, err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		done()
		b.releaseScope(sc)
		return nil, nil, b.healAuth(schema, role, err)
	}
	return tx, func() { done(); b.releaseScope(sc) }, nil
}

// txnSizeBytes measures the scope's size on the open transaction.
func (b *postgresBackend) txnSizeBytes(ctx context.Context, tx *sql.Tx, key ScopeKey) (int64, error) {
	return b.scopeSizeBytes(ctx, tx, key)
}

// scopeSizeBytes sums pg_total_relation_size over every table of the scope, on
// both planes: the quota is the scope's, wherever its tables live. The schema
// names are bound as values, not interpolated. Either plane's role can read the
// sizes (pg_class is public and the size functions check no privilege).
func (b *postgresBackend) scopeSizeBytes(ctx context.Context, tx *sql.Tx, key ScopeKey) (int64, error) {
	agentKey := key.wholeScope()
	agent, _, err := b.names.names(agentKey)
	if err != nil {
		return 0, err
	}
	doc, _, ok := pgDocPair(agent)
	if !ok {
		return 0, fmt.Errorf("sqlmem: derived identifier failed validation")
	}
	var size sql.NullInt64
	err = tx.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(pg_total_relation_size(c.oid)), 0)
		   FROM pg_class c
		   JOIN pg_namespace n ON n.oid = c.relnamespace
		  WHERE n.nspname IN ($1, $2) AND c.relkind IN ('r','m','p')`, agent, doc).Scan(&size)
	if err != nil {
		return 0, err
	}
	return size.Int64, nil
}

// dropRunScope removes an ephemeral run scope: close the scope pool, then (as
// admin) DROP SCHEMA … CASCADE and DROP ROLE. removed reflects the actual schema
// drop (3F000 undefined_schema => already gone). Run scopes are single-replica
// (the owning replica's run-completion path calls this), so the role has no
// other live sessions.
func (b *postgresBackend) dropRunScope(runID string) (removed bool, err error) {
	if strings.TrimSpace(runID) == "" {
		return false, fmt.Errorf("sqlmem: empty run id")
	}
	key := ScopeKey{Scope: runScope, ScopeID: runID}
	schema, role, err := b.names.names(key)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// A run scope made under the legacy names before the rename (left by a
	// server that stopped mid-run) is not renamed (RFC HY §3): dropped too.
	return b.dropBothNames(ctx, key, schema, role)
}

// dropScope removes one DURABLE (agent/user) scope: schema names are RE-DERIVED
// from the key via pgNamer.names, then dropScopePG retires the pool + DROP SCHEMA
// CASCADE + DROP ROLE + removes both GC meta rows. RFC BM retention reclaim path.
func (b *postgresBackend) dropScope(key ScopeKey) (removed bool, err error) {
	if key.Scope == runScope {
		return false, fmt.Errorf("sqlmem: dropScope is not for the run scope")
	}
	schema, role, err := b.names.names(key)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return b.dropBothNames(ctx, key, schema, role)
}

// dropBothNames drops the scope under the names in force and, on version 2,
// under its legacy names too: a scope the name migration skipped keeps its
// data there, and a drop by key (retention, erasure, run end) must reach it.
func (b *postgresBackend) dropBothNames(ctx context.Context, key ScopeKey, schema, role string) (bool, error) {
	removed, err := b.dropScopePG(ctx, schema, role)
	if err != nil || b.names.version != 2 {
		return removed, err
	}
	lschema, lrole, err := pgNamer{version: 1}.names(key)
	if err != nil {
		return removed, err
	}
	lremoved, err := b.dropScopePG(ctx, lschema, lrole)
	return removed || lremoved, err
}

// dropScopePG retires the scope's pool, drops its schema (CASCADE) + role, and
// removes its GC meta row. Shared by run-scope drop and the durable-scope GC
// sweeper. removed reflects the actual schema drop (3F000 => already gone).
func (b *postgresBackend) dropScopePG(ctx context.Context, schema, role string) (removed bool, err error) {
	// The doc plane goes first and with it: a scope is dropped whole.
	if ds, dr, ok := pgDocPair(schema); ok {
		// Before the schema: a drop that stops half way must not leave a stamp
		// that vouches for what is left.
		if err := b.unstampSchema(ctx, ds); err != nil {
			return false, err
		}
		docRemoved, err := b.dropSchemaRole(ctx, ds, dr)
		if err != nil {
			return false, err
		}
		removed = docRemoved
	}
	agentRemoved, err := b.dropSchemaRole(ctx, schema, role)
	if err != nil {
		return false, err
	}
	removed = removed || agentRemoved
	if b.cfg.ScopeTTLMS > 0 {
		// A late, deferred touch from a just-finished op could re-INSERT this row
		// after the DELETE (the touch fires after the op released its pin). That
		// is benign + self-healing: the next sweep finds the dangling row, the
		// DROP SCHEMA returns 3F000 (removed=false, not counted), and the row is
		// DELETEd then.
		_, _ = b.admin.ExecContext(ctx, `DELETE FROM sqlmem_meta.scope_access WHERE schema_name = $1`, schema)
	}
	// Drop the snapshot identity row (always present for a durable scope; a no-op
	// for the never-registered run scope). listScopes also guards against a
	// dangling row whose schema is already gone, so a missed delete here is inert.
	_, _ = b.admin.ExecContext(ctx, `DELETE FROM sqlmem_meta.scope_registry WHERE schema_name = $1`, schema)
	_, _ = b.admin.ExecContext(ctx, `DELETE FROM sqlmem_meta.scope_split WHERE schema_name = $1`, schema)
	return removed, nil
}

// dropSchemaRole retires one plane's pool, drops its schema (CASCADE) and its
// role. removed reflects the actual schema drop (3F000 => already gone).
func (b *postgresBackend) dropSchemaRole(ctx context.Context, schema, role string) (removed bool, err error) {
	// Retire this scope's pool so the role has no live sessions before DROP ROLE
	// (idle => closed now; an in-flight holder finalizes on release).
	b.mu.Lock()
	b.retireScopeLocked(role)
	delete(b.provisioned, schema)
	delete(b.provLocks, schema)
	b.mu.Unlock()

	// Ownership is read before the schema goes: for a role from before the
	// ownership record, its grant on this schema is the proof, so it is
	// recorded now and a failed DROP ROLE below leaves the record behind.
	st, err := roleOwnership(ctx, b.admin, schema, role)
	if err != nil {
		return false, fmt.Errorf("sqlmem: drop scope: role ownership: %w", err)
	}
	// A role owning objects in another database is not this deployment's to end.
	exists, owned := st.exists, st.owned && !st.shared
	if owned {
		if _, err := b.admin.ExecContext(ctx, recordRoleSQL, role); err != nil {
			return false, fmt.Errorf("sqlmem: drop scope: record role: %w", err)
		}
	}

	removed = true
	if _, err := b.admin.ExecContext(ctx, fmt.Sprintf(`DROP SCHEMA %s CASCADE`, q(schema))); err != nil {
		if isUndefinedSchema(err) {
			removed = false // already gone
		} else {
			return false, fmt.Errorf("sqlmem: drop scope schema: %w", err)
		}
	}
	switch {
	case !exists:
		// A record left by a role someone dropped by hand: its oid matches no
		// role, so it claims nothing, and is cleared.
		_, _ = b.admin.ExecContext(ctx, `DELETE FROM sqlmem_meta.scope_roles WHERE role_name = $1`, role)
	case !owned:
		// Another deployment's role: neither its sessions nor the role are ours
		// to end. Only this database's schema went.
		slog.WarnContext(ctx, "sqlmem: drop scope left a role another deployment on this Postgres cluster created", "role", role)
	default:
		if err := b.dropLargeObjects(ctx, role); err != nil {
			slog.Warn("sqlmem: drop scope left its large objects", "role", role, "err", err)
		}
		if err := b.dropOwnedRole(ctx, role); err != nil {
			slog.Warn("sqlmem: drop scope role failed (schema already dropped)", "err", err)
		}
	}
	return removed, nil
}

// dropOwnedRole ends the role's sessions on this database and drops the role
// with its ownership record, in one transaction: a DROP ROLE that fails keeps
// the record. Best-effort for the caller (the schema CASCADE already removed
// the data, and the role holds no per-scope DB grant).
func (b *postgresBackend) dropOwnedRole(ctx context.Context, role string) error {
	// Only this database's sessions: the role connects to no other one of ours.
	_, _ = b.admin.ExecContext(ctx,
		`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1 AND datname = current_database()`, role)
	tx, err := b.admin.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, roleLockSQL, role); err != nil {
		return err
	}
	// #nosec G201 -- role is runtime-derived hex checked by pgIdentRe and goes in through q(); DDL takes no bind parameters
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DROP ROLE IF EXISTS %s`, q(role))); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sqlmem_meta.scope_roles WHERE role_name = $1`, role); err != nil {
		return err
	}
	return tx.Commit()
}

// touchScope records a durable scope's last-use in the GC meta table.
func (b *postgresBackend) touchScope(key ScopeKey) error {
	schema, _, err := b.names.names(key.wholeScope())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = b.admin.ExecContext(ctx,
		`INSERT INTO sqlmem_meta.scope_access (schema_name, last_used) VALUES ($1, now())
		   ON CONFLICT (schema_name) DO UPDATE SET last_used = EXCLUDED.last_used`, schema)
	return err
}

// pgGCKeepExpr is a SQL expression, true for a scope GC keeps (F-8): the tenant
// scope, a scope with a document plane, a scope whose document tables still lie
// in its agent schema (from before the planes split), and a scope the registry
// does not name, whose kind cannot be shown. A scope is dropped whole, so
// dropping one with documents removed them. schemaCol is the agent schema's
// column, r the joined scope_registry row; the query binds the doc and agent
// schema prefixes as $2 and $3.
func pgGCKeepExpr(schemaCol string) string {
	return `(r.scope IS NULL OR r.scope = 'tenant'
	OR EXISTS (SELECT 1 FROM pg_catalog.pg_namespace kn WHERE kn.nspname = $2 || substr(` + schemaCol + `, length($3) + 1))
	OR EXISTS (SELECT 1 FROM pg_catalog.pg_tables kt WHERE kt.schemaname = ` + schemaCol + ` AND kt.tablename IN ('documents', 'chunks')))`
}

// sweepStale drops every durable scope whose meta last_used is before cutoff,
// except the scopes GC keeps (pgGCKeepExpr). The role is derived from the schema
// (sqlmem_s_<h> -> sqlmem_r_<h>) and both are re-validated against pgIdentRe
// before any DDL. Only names of the version in force are swept: a scope the
// name migration skipped keeps its legacy names and its data (RFC HY §3).
func (b *postgresBackend) sweepStale(cutoff time.Time) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	rows, err := b.admin.QueryContext(ctx,
		// #nosec G202 -- pgGCKeepExpr takes a column name written in this file, no input
		`SELECT a.schema_name, `+pgGCKeepExpr("a.schema_name")+`
		   FROM sqlmem_meta.scope_access a
		   LEFT JOIN sqlmem_meta.scope_registry r ON r.schema_name = a.schema_name
		  WHERE a.last_used < $1 AND left(a.schema_name, length($3)) = $3`, cutoff, b.names.prefixes().docSchema, b.names.prefixes().agentSchema)
	if err != nil {
		return 0, err
	}
	var schemas []string
	var kept int
	for rows.Next() {
		var s string
		var keep bool
		if rows.Scan(&s, &keep) != nil {
			continue
		}
		if keep {
			kept++
			continue
		}
		schemas = append(schemas, s)
	}
	rows.Close()
	logGCKept("ttl", kept)
	var dropped int
	for _, schema := range schemas {
		role, ok := pgAgentRole(schema)
		if !ok || !pgIdentRe.MatchString(schema) {
			continue // defensive — only our own hashed identifiers
		}
		// Skip a scope that is actively in use. beginTx pins the scope pool
		// (inUse>0) for the whole transaction, and auto-commit ops pin it for
		// their duration — so this excludes BOTH a durable scope with an open
		// explicit transaction (which dropScopePG would otherwise terminate) and
		// any in-flight op. The next sweep catches it once idle.
		if b.scopeBusy(schema, role) {
			continue
		}
		if _, err := b.dropScopePG(ctx, schema, role); err != nil {
			slog.Warn("sqlmem: GC drop scope failed", "schema", schema, "err", err)
			continue
		}
		dropped++
	}
	return dropped, nil
}

// sweepBudget drops the LARGEST idle durable scopes until the aggregate durable
// footprint is at or under budget (Phase 3f size-based GC). Size is
// pg_total_relation_size summed per scope schema (tables + indexes + toast),
// read as admin; durable scopes come from the scope_registry joined with live
// namespaces (a dropped schema doesn't join, so ghosts aren't counted). In-use
// scopes (inUse>0 — a live op or open txn pins the pool) are skipped; the run
// scope is never registered, so never counted.
func (b *postgresBackend) sweepBudget(budget int64) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// A scope's size is both planes'; the doc plane's schema is the agent one's
	// with the doc prefix (pgDocPair).
	// The scopes GC keeps (pgGCKeepExpr) are neither dropped nor counted: the
	// budget bounds what GC may drop, so a large document store cannot push
	// every SQL-only scope out.
	rows, err := b.admin.QueryContext(ctx,
		// #nosec G202 -- pgGCKeepExpr takes a column name written in this file, no input
		`SELECT r.schema_name, COALESCE(SUM(pg_total_relation_size(c.oid)), 0), `+pgGCKeepExpr("r.schema_name")+`
		   FROM sqlmem_meta.scope_registry r
		   JOIN pg_catalog.pg_namespace n
		     ON n.nspname IN (r.schema_name, $2 || substr(r.schema_name, length($3) + 1))
		   LEFT JOIN pg_catalog.pg_class c ON c.relnamespace = n.oid AND c.relkind IN ('r','m','p')
		  WHERE r.scope <> $1 AND left(r.schema_name, length($3)) = $3
		  GROUP BY r.schema_name, r.scope`, runScope, b.names.prefixes().docSchema, b.names.prefixes().agentSchema)
	if err != nil {
		return 0, err
	}
	type scopeSize struct {
		schema string
		size   int64
	}
	var scopes []scopeSize
	var total int64
	var kept int
	for rows.Next() {
		var s scopeSize
		var keep bool
		if err := rows.Scan(&s.schema, &s.size, &keep); err != nil {
			rows.Close()
			return 0, err
		}
		if keep {
			kept++
			continue
		}
		scopes = append(scopes, s)
		total += s.size
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	logGCKept("size", kept)
	if total <= budget {
		return 0, nil
	}
	sort.Slice(scopes, func(i, j int) bool { return scopes[i].size > scopes[j].size })
	var dropped int
	for _, s := range scopes {
		if total <= budget {
			break
		}
		role, ok := pgAgentRole(s.schema)
		if !ok || !pgIdentRe.MatchString(s.schema) {
			continue // defensive — only our own hashed identifiers
		}
		if b.scopeBusy(s.schema, role) {
			continue // pinned by a live op / open txn — skip, catch it next sweep
		}
		removed, err := b.dropScopePG(ctx, s.schema, role)
		if err != nil {
			slog.Warn("sqlmem: size GC drop scope failed", "schema", s.schema, "err", err)
			continue // real failure — the schema's bytes are still on disk
		}
		// On a nil error the schema is gone (whether we dropped it or a concurrent
		// drop already had — removed=false on 3F000), so its bytes left the budget;
		// only count it as OUR drop when we actually removed it (log accuracy).
		total -= s.size
		if removed {
			dropped++
		}
	}
	return dropped, nil
}

// scopeBusy reports whether either plane of a scope has a pinned pool (a live op
// or an open transaction), which a GC sweep must not drop out from under.
func (b *postgresBackend) scopeBusy(schema, role string) bool {
	roles := []string{role}
	if _, dr, ok := pgDocPair(schema); ok {
		roles = append(roles, dr)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range roles {
		if sc, ok := b.scopes[r]; ok && sc.inUse > 0 {
			return true
		}
	}
	return false
}

// registerScope records a durable scope's identity so a snapshot can enumerate
// it (the hashed schema name is one-way). Idempotent; safe under the cross-
// replica first-touch race (ON CONFLICT DO NOTHING).
func (b *postgresBackend) registerScope(ctx context.Context, schema string, key ScopeKey) error {
	_, err := b.admin.ExecContext(ctx,
		`INSERT INTO sqlmem_meta.scope_registry (schema_name, tenant, scope, scope_id)
		   VALUES ($1, $2, $3, $4) ON CONFLICT (schema_name) DO NOTHING`,
		schema, key.Tenant, key.Scope, key.ScopeID)
	return err
}

// close retires every scope pool (unregistering its config) and closes the
// admin pool. Assumes the runtime has quiesced (no in-flight ops); a pool still
// in use is flagged and finalized by its last releaseScope. Deleting the current
// key during the range is safe in Go.
func (b *postgresBackend) close() error {
	b.stopHeartbeat()
	b.mu.Lock()
	defer b.mu.Unlock()
	for role := range b.scopes {
		b.retireScopeLocked(role)
	}
	return b.admin.Close()
}

// isAlreadyExists reports a postgres duplicate-object error — tolerated during
// idempotent / cross-replica provisioning AND idempotent snapshot restore (a
// re-restore re-runs the schema DDL: 42P16 is "table already has a primary key"
// from re-adding the PK constraint; provisioning DDL never adds PKs, so widening
// the set is safe there).
func isAlreadyExists(err error) bool {
	return pgCodeIn(err,
		"42P06", /*dup schema*/
		"42710", /*dup object/role/constraint*/
		"42P07", /*dup table/index*/
		"42P16", /*multiple primary keys (re-add PK on restore)*/
		"23505", /*unique_violation*/
	)
}

// isTransientRace reports a transient serialization error worth retrying during
// concurrent cross-replica provisioning (deadlock / lock-not-available).
func isTransientRace(err error) bool {
	return pgCodeIn(err, "40P01" /*deadlock*/, "55P03" /*lock_not_available*/, "40001" /*serialization_failure*/)
}

// isAuthError reports an authentication / authorization failure (a scope role
// whose password drifted from the derivation).
func isAuthError(err error) bool {
	return pgCodeIn(err, "28P01" /*invalid_password*/, "28000" /*invalid_authorization*/)
}

// isUndefinedSchema reports the "schema does not exist" error.
func isUndefinedSchema(err error) bool { return pgCodeIn(err, "3F000") }

func pgCodeIn(err error, codes ...string) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	for _, c := range codes {
		if pgErr.Code == c {
			return true
		}
	}
	return false
}

// pgPublicHasConnect reports whether PUBLIC holds CONNECT on the database db is
// connected to. A NULL datacl means the default ACL, which grants it.
func pgPublicHasConnect(ctx context.Context, db *sql.DB) (bool, error) {
	var ok bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (
	   SELECT 1 FROM pg_database d, aclexplode(COALESCE(d.datacl, acldefault('d', d.datdba))) a
	    WHERE d.datname = current_database() AND a.grantee = 0 AND a.privilege_type = 'CONNECT')`).Scan(&ok)
	return ok, err
}

// connectGrantSQL is the operator's fix for a scope role refused CONNECT.
func connectGrantSQL(dbName string) string {
	return fmt.Sprintf("GRANT CONNECT ON DATABASE %s TO PUBLIC;", q(dbName))
}

// connectGrantWhy says why the runtime leaves that grant to the operator.
const connectGrantWhy = "each SQL Memory scope has its own login role, and all of them connect through PUBLIC CONNECT; " +
	"the runtime does not grant CONNECT per scope, because concurrent grants on the shared database ACL collide"

// explainConnectDenied adds the remedy to a scope role's "permission denied for
// database" (42501 at connect), keeping err wrapped. Any other error is
// returned unchanged. A 42501 counts when pgx reports it as a connect failure
// (any server locale) or when the message names the database.
func explainConnectDenied(dbName string, err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		return err
	}
	var connErr *pgconn.ConnectError
	if !errors.As(err, &connErr) && !strings.Contains(pgErr.Message, "permission denied for database") {
		return err
	}
	return fmt.Errorf("sqlmem: a scope role may not connect to the SQL Memory database %q; run `%s` as the database owner (%s): %w",
		dbName, connectGrantSQL(dbName), connectGrantWhy, err)
}
