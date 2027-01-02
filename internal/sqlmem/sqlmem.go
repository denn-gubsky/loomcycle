// Package sqlmem implements RFC AA SQL Memory: a runtime-hosted, per-scope
// SQL database that AUTHORIZED agents run arbitrary SQL against, isolated
// from the main loomcycle store.
//
// The security model is NOT injection defence (agents are authorized to run
// SQL) — it is preventing an agent from ESCAPING its per-scope database
// (reading/writing arbitrary host files, running arbitrary code, or reaching
// another scope's data) and from exhausting resources.
//
// Two tiers behind one Manager facade (it FOLLOWS the main store's backend):
//
//   - sqlite (sqlite.go) — one .db file per scope under a root directory (and a
//     .doc.db for the Document tool's tables, sqlite_planes.go), an
//     LRU of open handles, file isolation as the backstop. The DEFAULT sqlite
//     driver loomcycle links — modernc.org/sqlite (pure-Go) — exposes NO
//     sqlite3_set_authorizer, so the PRIMARY, driver-agnostic defence is the
//     Go-layer parsed statement validator (validate.go) plus per-scope files.
//   - postgres (postgres.go) — a schema per scope in a SEPARATE aux database,
//     reached through a per-scope low-privilege NOLOGIN role (USAGE only on its
//     own schema) that the runtime SET LOCAL ROLEs into per statement. Here the
//     PRIMARY defence is engine-enforced least privilege; the validator is
//     defense-in-depth.
//
// The Manager validates every statement BEFORE it reaches a driver, then
// delegates the DB work to the configured backend.
package sqlmem

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config configures the SQL Memory Manager. All bounds default to "off"
// when zero EXCEPT the ones with sensible runtime defaults the caller is
// expected to supply (see cmd/loomcycle wiring); the Manager itself treats
// a zero StatementTimeoutMS / MaxRows / QuotaBytes as "no bound".
type Config struct {
	// Version is this binary's version (its release tag, e.g. 1.183.0 or
	// v1.183.0). Postgres tier only: it keeps a database at names version 2
	// from being served by an older release (RFC HY). Anything that is not a
	// plain X.Y.Z (a dev build, "unknown", "") is never refused and never
	// recorded.
	Version string
	// Root is the parent directory under which every per-scope .db file
	// lives (<DataDir>/sqlmem by convention). Required for the sqlite tier.
	Root string
	// NoFlush leaves writing the sqlite files to disk to the operating system:
	// a power cut can then lose or corrupt them. For tests only, whose files
	// live as long as the test; no operator setting reaches it.
	NoFlush bool
	// SchemaTemplates gives a new sqlite scope its schema as a file copy. For
	// tests only, like NoFlush; see schema_templates.go.
	SchemaTemplates *SchemaTemplates
	// PgDSN is the SEPARATE aux-database DSN for the postgres tier (distinct
	// from the main store DSN). Required by NewPostgres; ignored by New.
	PgDSN string
	// MaxScopePools bounds the per-scope connection pools the postgres tier
	// keeps open: past it the idle one unused
	// longest is closed. A pool in use is never closed, so more scopes busy at
	// once than this open more. 0 = DefaultMaxScopePools.
	MaxScopePools int
	// MaxConnections bounds the connections of all scope pools together, idle
	// ones included (postgres tier). At the bound the idle pool unused longest
	// is closed; with none idle, an operation waits a few seconds and then
	// fails with ErrConnectionsBusy. 0 = DefaultMaxConnections.
	MaxConnections int
	// ConnectionsPerScope bounds one scope's connections (postgres tier). 0 =
	// DefaultConnectionsPerScope.
	ConnectionsPerScope int
	// QuotaBytes caps a single scope's on-disk size. 0 = no quota. Checked
	// BEFORE a write; an approximate bound that can overshoot by at most one
	// statement (see each backend's exec).
	QuotaBytes int
	// StatementTimeoutMS bounds a single Query/Exec. 0 = no timeout.
	StatementTimeoutMS int
	// MaxRows caps the rows a Query returns; the remainder is drained and
	// Truncated is set. 0 = no cap.
	MaxRows int
	// MaxResultBytes caps the size of a result an AGENT gets back
	// (QueryCapped / QueryTxnCapped): rows stop before the one that would cross
	// it and Truncated is set, as for MaxRows. A first row over it on its own is
	// refused. Zero or negative takes DefaultMaxResultBytes: unlike the other
	// bounds there is no "off", because the agent-facing read is the one place
	// an unset field must not mean unbounded. See collectRows for how a row is
	// measured.
	MaxResultBytes int
	// TxnTimeoutMS bounds how long an explicit transaction (sql_begin) may stay
	// open before the reaper rolls it back. 0 = no reaper (txns end only on
	// commit/rollback/run-end).
	TxnTimeoutMS int
	// MaxOpenTxns caps concurrent open explicit transactions process-wide (each
	// pins a scope connection). 0 = unbounded. On the postgres tier at most half
	// of MaxConnections, whatever is set.
	MaxOpenTxns int
	// MaxOpenTxnsPerTenant caps how many of those one tenant may hold at once,
	// so a single tenant cannot pin every slot (each for up to TxnTimeoutMS)
	// and lock every other tenant out of sql_begin. 0 = a quarter of
	// MaxOpenTxns (at least 1); a value at or above MaxOpenTxns leaves only the
	// global cap. Ignored when MaxOpenTxns is 0 (unbounded). The default tenant
	// (ScopeTenant("")) is exempt: it is held to MaxOpenTxns alone.
	MaxOpenTxnsPerTenant int
	// MaxBatchStatements caps the statements of one Batch (RFC HN). 0 =
	// DefaultMaxBatchStatements.
	MaxBatchStatements int
	// MaxTxnDepth caps the SAVEPOINT nesting depth of one explicit transaction
	// (Phase 3b): a nested sql_begin past this errors, bounding the in-memory
	// savepoint stack. 0 = unbounded.
	MaxTxnDepth int
	// ScopeTTLMS turns on durable-scope GC: a durable (agent/user) scope idle
	// longer than this is dropped by the sweeper. 0 = GC OFF (the default — GC
	// discards data, so it is opt-in). Run scopes are never GC'd (dropped at
	// run-end).
	ScopeTTLMS int
	// GCIntervalMS is how often the GC sweeper runs. 0 → a sensible default
	// (one hour). Meaningful when ScopeTTLMS > 0 or TotalMaxBytes > 0.
	GCIntervalMS int
	// TotalMaxBytes turns on size-based GC (Phase 3f): when the aggregate on-disk
	// size of all durable scopes exceeds this, the sweeper evicts the largest idle
	// scopes until back under budget. 0 = OFF. Complements ScopeTTLMS.
	TotalMaxBytes int64
	// SharedSchemas lists operator-curated READ-ONLY shared schemas (Phase 3g,
	// postgres tier only): each is baked onto every scope role's search_path so
	// agents can SELECT the operator's reference tables. Read-only is engine-
	// enforced (the operator grants SELECT only). Invalid/missing names are
	// dropped at construction with a warning. Ignored by the sqlite tier.
	SharedSchemas []string
}

// backend is the per-tier DB engine the Manager delegates to AFTER the
// statement has passed the security validator. Implemented by sqliteBackend
// (sqlite.go) and postgresBackend (postgres.go).
type backend interface {
	query(ctx context.Context, key ScopeKey, statement string, args []any, maxBytes int) (*QueryResult, error)
	// queryExisting is query for a plane that already exists, and only then: it
	// never creates the plane (sqlite: its file; postgres: its schema, role and
	// grants) and returns ErrPlaneAbsent when there is none (Manager.QueryExisting).
	queryExisting(ctx context.Context, key ScopeKey, statement string, args []any) (*QueryResult, error)
	exec(ctx context.Context, key ScopeKey, statement string, args []any, quotaOverride int) (*ExecResult, error)
	dropRunScope(runID string) (removed bool, err error)
	// dropScope drops one DURABLE (agent/user) scope: retire its pool, drop its
	// schema+role (postgres) / .db file (sqlite), remove its GC meta. Mirrors the
	// per-scope drop the GC sweeper does, exposed for RFC BM retention (reclaim a
	// fully-retired agent's SQL-Memory scope). removed reflects an actual drop
	// (false when the scope was already gone). MUST NOT be called for the run
	// scope — use dropRunScope.
	dropScope(key ScopeKey) (removed bool, err error)
	// beginTx pins the scope connection (so it is not evicted while the txn is
	// open) and opens a transaction on it. release drops the pin; the caller
	// MUST call it after Commit/Rollback. The *sql.Tx is backend-agnostic, so
	// the Manager runs validated statements on it directly.
	beginTx(ctx context.Context, key ScopeKey) (tx *sql.Tx, release func(), err error)
	// txnSizeBytes returns the scope's current on-disk size measured ON the open
	// transaction (sqlite: page_count*page_size; postgres: pg_total_relation_size
	// over the scope schema) — for the per-write quota check inside a txn.
	txnSizeBytes(ctx context.Context, tx *sql.Tx, key ScopeKey) (int64, error)
	// vectorsEnabled reports whether the tier can serve vector columns (Phase 3c
	// — postgres with pgvector installed; sqlite is always false for now).
	vectorsEnabled() bool
	// touchScope records that a DURABLE scope was just used (sqlite: the .db
	// mtime; postgres: the meta table), so the GC sweeper can find idle ones.
	touchScope(key ScopeKey) error
	// sweepStale drops every DURABLE (agent/user) scope last used before cutoff
	// and returns how many were dropped. Never touches the run scope.
	sweepStale(cutoff time.Time) (dropped int, err error)
	// sweepBudget drops the LARGEST idle DURABLE scopes until the aggregate
	// durable footprint is at or under budget (Phase 3f size-based GC). Skips
	// in-use scopes (inUse>0) and the run scope; returns how many were dropped.
	sweepBudget(budget int64) (dropped int, err error)
	// listScopes enumerates every DURABLE scope for snapshot capture (RFC AA
	// Phase 3e); exportScope/restorePlanes move one scope's logical dump in/out.
	// tenant, when not empty, limits the listing to that tenant's scopes.
	listScopes(ctx context.Context, tenant string) ([]ScopeKey, error)
	// scopeExists reports whether one DURABLE scope is provisioned, without
	// provisioning it (every other entry point creates the scope on first use).
	scopeExists(ctx context.Context, key ScopeKey) (bool, error)
	// planeInUse reports, without asking the database, that the plane exists: this
	// process provisioned it and has not dropped it. false means "look".
	planeInUse(key ScopeKey) bool
	// refuseMissing refuses to read as empty a plane that does not exist under the
	// name this server derives, but would not be created as an empty one either: its
	// data is under an older name, or the names changed under this server.
	refuseMissing(ctx context.Context, key ScopeKey) error
	exportScope(ctx context.Context, key ScopeKey) (*ScopeDump, error)
	// restorePlanes loads a dump's agent part and document part (either may be
	// nil) and records the split with the latter. Nothing is committed until both
	// are loaded; an error after the first commit is a *RestorePartialError.
	restorePlanes(ctx context.Context, key ScopeKey, agent, doc *ScopeDump) error
	// tableStates compares each dumped table with the plane's live one of the
	// same name, index-aligned. It never creates the plane: one that does not
	// exist, or does not count yet, has no tables.
	tableStates(ctx context.Context, key ScopeKey, tables []TableDump) ([]tableState, error)
	// isSplit reports whether the scope has its doc plane (see markSplit).
	isSplit(ctx context.Context, key ScopeKey) (bool, error)
	// schemaStamped reports whether the scope's doc plane, as it stands, was
	// provisioned at stamp; stampSchema records that it was (EnsureStamped).
	// sqlite keeps no stamp: it answers false and records nothing.
	schemaStamped(ctx context.Context, key ScopeKey, stamp string) (bool, error)
	stampSchema(ctx context.Context, key ScopeKey, stamp string) error
	// agentTables returns which of the named tables the scope's agent plane
	// holds; adoptTables moves those into the doc plane (see AdoptAgentTables).
	agentTables(ctx context.Context, key ScopeKey, tables []string) ([]string, error)
	adoptTables(ctx context.Context, key ScopeKey, tables []string) error
	// markSplit records that the scope has its doc plane, after which nothing on
	// the agent plane is copied across (adoptTables).
	markSplit(ctx context.Context, key ScopeKey) error
	close() error
}

// Manager is the public SQL Memory facade. It owns the statement validator
// (the choke point every SQL op passes through) and delegates the DB work to
// the configured backend. Safe for concurrent use (the backends are).
//
// The Manager is deliberately SEPARATE from the main loomcycle store: an
// agent's arbitrary SQL can only ever reach its own scope, never the
// runtime's operational database.
//
// A Manager addresses one PLANE of each scope. The one the constructors return
// is the agent plane, where an agent's own SQL runs; DocPlane returns the view
// the Document tool's tables live on. Both share everything below the plane:
// the backend, the transaction registry, the memos and the GC state.
type Manager struct {
	*managerCore
	plane scopePlane
	doc   *Manager // the doc-plane view; itself on the doc plane
}

// managerCore is the state a Manager's plane views share.
type managerCore struct {
	dialect    dialect
	cfg        Config
	backend    backend
	txns       *txnRegistry
	reaperStop chan struct{}
	reaperDone chan struct{} // closed by the reaper goroutine on exit (nil if none)

	// Schema-provisioning memo — see EnsureOnce. Keyed on the scope triple, and
	// lives on the MANAGER rather than on a caller because the callers are many
	// short-lived structs sharing one Manager pointer.
	ensuredMu sync.Mutex
	ensured   map[string]struct{}
	// ensuring holds one lock per memo id, so one scope's provisioning runs once
	// at a time (see EnsureOnce). Guarded by ensuredMu; as unbounded as ensured.
	ensuring map[string]*sync.Mutex
	// distrusted holds the memo ids whose schema stamp ForgetEnsured overruled,
	// until their next full provisioning (EnsureStamped). Under ensuredMu.
	distrusted map[string]struct{}

	// Derived-value memo — see Memo. Same reason to live here as the schema memo.
	memoMu sync.Mutex
	memo   map[string]memoEntry

	// Durable-scope GC (Phase 3d). touch debounce + the sweeper goroutine.
	touchMu   sync.Mutex
	lastTouch map[string]time.Time
	gcStop    chan struct{}
	gcDone    chan struct{} // closed by the GC sweeper on exit (nil if none)

	closeOnce sync.Once
	closeErr  error
}

// scopePlane names which part of a scope a key addresses.
//
// WHY TWO PLANES. An agent granted SQL Memory runs arbitrary SQL in its scope,
// and the Document tool keeps its tables in the same scope. On one schema and one
// role, that SQL could read chunks past the Document tool's access rules and mark
// its own proposed statement asserted, which only an operator may do. The Memory
// tool refuses statements that name a document table (memory_sql_doc_guard.go),
// but on postgres a statement check depends on the engine offering no other route
// to dynamic SQL. So the document tables live on their own plane: on postgres a
// second schema and login role per scope, neither of which can use the other's
// schema; on sqlite a second file per scope (<scope>.doc.db), which no connection
// of the agent plane ever opens, so neither a table name nor a page-level vtab
// (sqlite_dbpage) reaches it (sqlite_planes.go).
type scopePlane string

const (
	// planeUnset takes the plane of the Manager the key is used with.
	planeUnset scopePlane = ""
	// planeAgent is the agent's own tables; what the constructors' Manager uses.
	planeAgent scopePlane = "agent"
	// planeDoc is the Document tool's tables.
	planeDoc scopePlane = "doc"
)

// ScopeKey identifies one scope database. Tenant/Scope/ScopeID are all
// resolved server-side (never model-supplied raw) but are sanitized /
// name-hashed defensively by each backend before they touch the filesystem
// (sqlite) or become a postgres identifier (postgres).
type ScopeKey struct {
	Tenant string
	// Scope is "agent" | "user" | "tenant" | "run".
	//
	// Nothing in this package validates the value — pgNamer.names hashes the
	// triple, the sqlite backend joins root/<tenant>/<scope>/<id>.db, and
	// scope_registry records it verbatim — so a new scope needs no plumbing here.
	// The list is documentation, not enforcement; the closed set that matters is
	// the per-agent grant in config (validMemoryScopes / validSqlScopes).
	Scope string
	// ScopeID must be NON-EMPTY for every durable scope, including `tenant`, where
	// it repeats the tenant. pgNamer.names rejects an empty component because the
	// value becomes half of a schema + LOGIN role name. Note the k/v Memory plane
	// uses an EMPTY scope_id for its tenant scope for the opposite reason — its
	// tenant_id column already carries the identity.
	ScopeID string

	// plane is set by the Manager a key is used with (see scopePlane), never by a
	// caller: a key built from the three fields above means "this scope", and the
	// Manager it reaches decides which plane. AgentPlane is the one override.
	plane scopePlane
}

// AgentPlane addresses the key to the agent plane even through a doc-plane view.
// It exists for one job: bringing a scope's pre-split document tables up to date
// where they are, before the doc plane takes them over (Document's provisioning).
func (k ScopeKey) AgentPlane() ScopeKey {
	k.plane = planeAgent
	return k
}

// onPlane is the key as the backend sees it: the Manager's plane unless the key
// was explicitly sent elsewhere.
func (m *Manager) onPlane(k ScopeKey) ScopeKey {
	if k.plane == planeUnset {
		k.plane = m.plane
	}
	return k
}

// isDoc reports whether the key addresses the Document tool's plane.
func (k ScopeKey) isDoc() bool { return k.plane == planeDoc }

// wholeScope is the key for operations on the scope as a whole (drop, GC
// bookkeeping, snapshot listing), which always cover both planes.
func (k ScopeKey) wholeScope() ScopeKey {
	k.plane = planeAgent
	return k
}

// DocPlane returns the view of this Manager that addresses the Document tool's
// tables. Cheap: it is built once with the Manager.
// A nil Manager (SQL Memory off) has a nil view.
func (m *Manager) DocPlane() *Manager {
	if m == nil {
		return nil
	}
	return m.doc
}

// runScope is the scope name for ephemeral run databases. It is NOT keyed by
// tenant (run ids are globally unique) and is the only scope DropRunScope can
// target.
const runScope = "run"

// QueryResult is the shape returned by Query.
type QueryResult struct {
	Columns []string
	// ColumnTypes is each column's database type name as the driver reports
	// it, upper-case (postgres: INT8, NUMERIC, TIMESTAMPTZ, JSONB, BYTEA, ...;
	// sqlite: the declared type, "" for an expression). Index-aligned with
	// Columns. It lets a transport map values by type (RFC HN §3.7); the agent
	// result does not show it.
	ColumnTypes []string
	Rows        [][]any
	Truncated   bool // true when MaxRows was hit and more rows existed
}

// ExecResult is the shape returned by Exec. LastInsertID is sqlite-only
// (postgres has no implicit last-insert id; use RETURNING in the statement).
type ExecResult struct {
	RowsAffected int64
	LastInsertID int64
}

// New constructs a Manager backed by the sqlite tier. The postgres tier is
// selected via the ctx-taking constructor wired in cmd/loomcycle (see
// postgres.go); this signature stays sqlite-only for the file-backed default.
func New(cfg Config) (*Manager, error) {
	b, err := newSQLiteBackend(cfg)
	if err != nil {
		return nil, err
	}
	return newManager(dialectSQLite, cfg, b), nil
}

// Warnings lists conditions an operator should fix, for health: today, the
// Postgres tier's missing temp_file_limit grant. Nil when there are none.
func (m *Manager) Warnings() []string {
	if w, ok := m.backend.(interface{ warnings() []string }); ok {
		return w.warnings()
	}
	return nil
}

// newManager wires the facade + the explicit-transaction registry and starts
// the abandoned-txn reaper. Shared by New (sqlite) and NewPostgres.
func newManager(d dialect, cfg Config, b backend) *Manager {
	if cfg.MaxResultBytes <= 0 {
		cfg.MaxResultBytes = DefaultMaxResultBytes
	}
	if cfg.MaxOpenTxnsPerTenant <= 0 && cfg.MaxOpenTxns > 0 {
		cfg.MaxOpenTxnsPerTenant = max(1, cfg.MaxOpenTxns/4)
	}
	core := &managerCore{dialect: d, cfg: cfg, backend: b, txns: newTxnRegistry(),
		lastTouch: make(map[string]time.Time), ensured: make(map[string]struct{})}
	m := &Manager{managerCore: core, plane: planeAgent}
	m.doc = &Manager{managerCore: core, plane: planeDoc}
	m.doc.doc = m.doc
	m.startReaper()
	m.startGC()
	return m
}

// Rebind converts `?` positional placeholders to the active dialect's form:
// `$1, $2, …` for postgres (which the pgx backend requires — it does NOT
// accept `?`), and unchanged for sqlite. This lets a tool author write ONE
// portable statement with `?`. It is a purely positional replacement and does
// NOT skip a `?` inside a string literal — call it only on statements you
// construct yourself (with bound values), never on raw model/user SQL.
// scopeKeySep is the byte that joins a ScopeKey's components into the canonical
// strings three subsystems derive identity from: the postgres schema/role names
// (pgNamer.names), the GC debounce key (touchKey), and the transaction-registry
// key (txn.go). A component containing it makes those joins ambiguous.
const scopeKeySep = '\x1f'

// validate rejects a ScopeKey whose components would produce an ambiguous
// canonical form.
//
// THE TWO TIERS DISAGREED ABOUT THIS, which is what makes it worth enforcing
// rather than documenting. The sqlite tier's sanitize() replaces unsafe
// characters AND appends a hash of the original, so two distinct scope ids can
// never land on one file. The postgres tier hashes a separator-joined triple and
// only ASSERTED, in a comment, that components are separator-free — so
// ("a\x1fb","c","d"), ("a","b\x1fc","d") and ("a","b","c\x1fd") all derived the
// SAME schema and the SAME LOGIN role. Three scopes, one database.
//
// It is not reachable across a security boundary today, and only by luck: the
// tenant is always principal-derived and comes FIRST, so a caller who controls
// only the trailing scope_id (the erasure surface passes ?subject= straight
// through) cannot forge another tenant's prefix. That safety is an accident of
// field order, not a design, and a fourth component or a reordering would spend
// it silently.
// ScopeTenant maps a runtime tenant id onto the tenant SQL Memory keys by.
//
// THIS IS THE ONLY CORRECT WAY to build a ScopeKey.Tenant from a runtime tenant,
// and it lives here because it exists for THIS package's constraint: pgNamer.names
// rejects an empty tenant (it has to — the empty string would derive a schema and
// a LOGIN role shared by every single-tenant deployment), while the k/v Memory
// plane and the Path tree key on the RAW tenant and leave the default one "".
// Three planes, three keyings — see the tenant-keying seam.
//
// It was implemented FOUR TIMES across three packages (builtin, directory,
// erasure), each with a comment naming a different one as the source of truth and
// nothing asserting they agreed. They did agree, byte for byte, which is the only
// reason this was a latent risk rather than a live bug. The failure mode if one
// drifts is documented at the erasure call site and is not cosmetic: a DropScope
// built from a raw "" tenant matches nothing, so a single-tenant deployment's
// subject erasure leaves the subject's ENTIRE SQL Memory database — documents,
// entity graph — in place while REPORTING SUCCESS.
func ScopeTenant(tenant string) string {
	if tenant != "" {
		return tenant
	}
	return defaultTenantKey
}

// defaultTenantKey is what an empty runtime tenant becomes in a SQL Memory scope
// key. Named rather than inlined so the three call sites cannot disagree by
// typo, and so a change here is a change everywhere.
const defaultTenantKey = "default"

// memoID is the provisioning memo's key. Callers validate() first — the separator
// is what makes this unambiguous, and a component carrying it would alias scopes.
func (k ScopeKey) memoID() string {
	id := k.Tenant + string(scopeKeySep) + k.Scope + string(scopeKeySep) + k.ScopeID
	if k.isDoc() {
		id += string(scopeKeySep) + string(planeDoc)
	}
	return id
}

// EnsureOnce runs fn the first time a scope is seen and skips it thereafter.
//
// WHY THIS EXISTS. A consumer that provisions its own tables had no way to say
// "already done", so it re-asserted the whole schema on every call. Measured on the
// Document tool: 16 CREATE … IF NOT EXISTS statements, an asset DDL and 9 migration
// probes ran ahead of every op, and on the sqlite tier that was 322µs of a 453µs
// get_chunk — 71% of the call doing nothing. On postgres each of those is a network
// round trip against one statement of real work.
//
// It memoises SUCCESS only: a failed fn is not recorded, so a transient provisioning
// error is retried rather than cached as done.
//
// ⚠️ PROCESS-LIFETIME, so it is a claim about this process and not about the
// database. A schema dropped underneath a running server — an operator reset, a GC
// sweep of a durable scope — leaves the memo asserting tables that are gone, and the
// next statement fails with "no schema has been selected to create in". That is what
// ForgetEnsured is for, and why the consumer must call it on that error rather than
// treat the memo as permanent.
func (m *Manager) EnsureOnce(key ScopeKey, fn func() error) error {
	// VALIDATED, because the memo id is the three components joined by the reserved
	// separator: a component carrying that byte could make two distinct scopes derive
	// the SAME id, and one scope's provisioning would then mark the other as done.
	// Same argument the storage-name derivations make, which is why the entry-point
	// test insists on it here too.
	if err := key.validate(); err != nil {
		return err
	}
	id := m.onPlane(key).memoID()
	m.ensuredMu.Lock()
	_, done := m.ensured[id]
	m.ensuredMu.Unlock()
	if done {
		return nil
	}
	// fn runs OUTSIDE the process-wide lock: it issues DDL, and holding that across
	// it would serialise every scope's first call behind the slowest one. It runs
	// under the SCOPE's lock instead. Two callers racing on one scope used to both
	// run it, which CREATE … IF NOT EXISTS absorbs, but not a move of an old scope's
	// document tables (AdoptAgentTables): the second caller would bring those tables
	// up to date in the agent plane while the first was dropping them. The second
	// now waits, and finds the work done.
	lk := m.ensureLock(id)
	lk.Lock()
	defer lk.Unlock()
	m.ensuredMu.Lock()
	_, done = m.ensured[id]
	m.ensuredMu.Unlock()
	if done {
		return nil
	}
	if err := fn(); err != nil {
		return err
	}
	m.ensuredMu.Lock()
	m.ensured[id] = struct{}{}
	m.ensuredMu.Unlock()
	return nil
}

// EnsureStamped is EnsureOnce for a consumer whose schema has a version: when an
// earlier process, or another replica, provisioned the scope at this same stamp,
// fn is skipped (RFC JM §2).
//
// EnsureOnce forgets everything at a restart, so after every deploy each active
// scope repeated its whole DDL and every migration probe, on every replica, one
// network round trip each. The stamp is one row in the admin's bookkeeping, so an
// agent's SQL can neither read nor forge it. Only postgres keeps one; on sqlite
// the statements are local and fn always runs.
//
// ⚠️ The stamp must change whenever fn would do something different, or a scope
// stamped before the change never gets it.
//
// ForgetEnsured makes the next call run fn whatever the stamp says: its callers
// have seen the scope disagree with what was recorded.
func (m *Manager) EnsureStamped(ctx context.Context, key ScopeKey, stamp string, fn func() error) error {
	if err := key.validate(); err != nil {
		return err
	}
	id := m.onPlane(key).memoID()
	return m.EnsureOnce(key, func() error {
		m.ensuredMu.Lock()
		_, distrusted := m.distrusted[id]
		m.ensuredMu.Unlock()
		if !distrusted {
			ok, err := m.backend.schemaStamped(ctx, key.wholeScope(), stamp)
			if err != nil {
				// The stamp only saves work: without it the work is done.
				slog.WarnContext(ctx, "sqlmem: could not read a scope's schema stamp; provisioning it in full", "err", err)
			}
			if ok {
				return nil
			}
		}
		if err := fn(); err != nil {
			return err
		}
		if err := m.backend.stampSchema(ctx, key.wholeScope(), stamp); err != nil {
			slog.WarnContext(ctx, "sqlmem: could not record a scope's schema stamp; the next process provisions it in full", "err", err)
		}
		m.ensuredMu.Lock()
		delete(m.distrusted, id)
		m.ensuredMu.Unlock()
		return nil
	})
}

// ensureLock returns the per-scope provisioning lock for a memo id.
func (m *Manager) ensureLock(id string) *sync.Mutex {
	m.ensuredMu.Lock()
	defer m.ensuredMu.Unlock()
	if m.ensuring == nil {
		m.ensuring = make(map[string]*sync.Mutex)
	}
	lk, ok := m.ensuring[id]
	if !ok {
		lk = &sync.Mutex{}
		m.ensuring[id] = lk
	}
	return lk
}

// memoEntry is one Memo value and the fingerprint it was built at.
type memoEntry struct {
	fingerprint string
	value       any
}

// maxMemoEntries bounds the derived-value memo. Entries are one per (scope, name), so
// the bound is only reached by a deployment with that many tenants; past it the memo
// starts over rather than growing, which costs a rebuild, never a wrong answer.
const maxMemoEntries = 4096

// Memo returns a value derived from a scope's data, rebuilding it only when the
// caller's fingerprint of that data has changed.
//
// WHY A FINGERPRINT AND NOT A TTL. The caller computes the fingerprint with one cheap
// query on every call (a count, a max timestamp), so a stale value is never served: any
// write that changes the data changes the fingerprint, on this replica or another. What
// the memo saves is the expensive part — reading and parsing everything the value is
// derived from — not the check. A TTL would save the check too and serve stale data for
// its duration, which for config that gates writes is the wrong trade.
//
// build runs OUTSIDE the lock, like EnsureOnce's fn; two callers racing on a cold entry
// both build, and the later store wins with an equally valid value. A build error is
// returned and nothing is stored. Callers must treat the returned value as read-only:
// it is shared by every caller with the same fingerprint.
func (m *Manager) Memo(key ScopeKey, name, fingerprint string, build func() (any, error)) (any, error) {
	if err := key.validate(); err != nil {
		return nil, err
	}
	id := m.onPlane(key).memoID() + string(scopeKeySep) + name
	m.memoMu.Lock()
	if e, ok := m.memo[id]; ok && e.fingerprint == fingerprint {
		m.memoMu.Unlock()
		return e.value, nil
	}
	m.memoMu.Unlock()
	v, err := build()
	if err != nil {
		return nil, err
	}
	m.memoMu.Lock()
	if m.memo == nil || len(m.memo) >= maxMemoEntries {
		m.memo = make(map[string]memoEntry)
	}
	m.memo[id] = memoEntry{fingerprint: fingerprint, value: v}
	m.memoMu.Unlock()
	return v, nil
}

// ForgetEnsured drops a scope's memo, on both planes, so the next EnsureOnce
// provisions again, and the next EnsureStamped does so whatever its stamp says.
func (m *Manager) ForgetEnsured(key ScopeKey) {
	// An invalid key can never have been recorded (EnsureOnce refuses it), so there
	// is nothing to forget and no reason to derive an id that could alias a real one.
	if key.validate() != nil {
		return
	}
	// Both planes: what was provisioned is the scope, and a caller forgetting it
	// through either view means the whole of it.
	agent, doc := key.wholeScope(), key
	doc.plane = planeDoc
	m.ensuredMu.Lock()
	delete(m.ensured, agent.memoID())
	delete(m.ensured, doc.memoID())
	if m.distrusted == nil {
		m.distrusted = make(map[string]struct{})
	}
	m.distrusted[agent.memoID()] = struct{}{}
	m.distrusted[doc.memoID()] = struct{}{}
	m.ensuredMu.Unlock()
}

func (k ScopeKey) validate() error {
	for _, part := range []struct{ name, val string }{
		{"tenant", k.Tenant}, {"scope", k.Scope}, {"scope_id", k.ScopeID},
	} {
		if strings.ContainsRune(part.val, scopeKeySep) {
			return fmt.Errorf("sqlmem: %s contains the reserved separator (0x1f)", part.name)
		}
	}
	return nil
}

func (m *Manager) Rebind(sql string) string {
	if m.dialect != dialectPostgres {
		return sql
	}
	var b strings.Builder
	b.Grow(len(sql) + 8)
	n := 0
	for i := 0; i < len(sql); i++ {
		if sql[i] == '?' {
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			continue
		}
		b.WriteByte(sql[i])
	}
	return b.String()
}

// Query runs a read-only statement against the scope database. The statement
// is validated by the Go-layer security floor FIRST (read-only dialect);
// only then does it reach the backend. A *ErrStatement or a driver error is
// returned as a plain error — the caller surfaces it as is_error.
//
// Query applies MaxRows but NOT MaxResultBytes: it is for statements the
// runtime writes itself, whose pages are bounded by their own LIMIT and some of
// which legitimately read one large value (an image chunk's bytes, up to the
// operator's asset cap). A statement whose result goes back to an agent uses
// QueryCapped.
func (m *Manager) Query(ctx context.Context, key ScopeKey, statement string, args []any) (*QueryResult, error) {
	if err := validateStatementForDialect(statement, true, m.dialect); err != nil {
		return nil, err
	}
	if err := key.validate(); err != nil {
		return nil, err
	}
	key, _, err := m.StandIn(ctx, key)
	if err != nil {
		return nil, err
	}
	defer m.touch(key)
	return m.backend.query(ctx, m.onPlane(key), statement, args, 0)
}

// ErrPlaneAbsent is QueryExisting's answer for a plane that has not been
// provisioned: there is nothing to read, and the read did not create it.
var ErrPlaneAbsent = errors.New("sqlmem: the scope plane does not exist")

// QueryExisting is Query for a reader that must leave the scope as it found it:
// it never provisions the plane and never records the read as a use of the scope.
//
// Query does both. On postgres its first read of a scope per process runs the
// provisioning DDL (CREATE SCHEMA, ALTER ROLE ... PASSWORD / SET, GRANT and the
// registry row), and with scope GC on it stamps the scope's last use (sqlite: the
// files' mtime; postgres: sqlmem_meta.scope_access), which keeps a dormant scope
// from ever being reclaimed. A reader that walks every scope of a tenant to
// report on it (the ontology change plan, RFC GQ P1) must do neither. A plane
// that was never provisioned is ErrPlaneAbsent; one whose role cannot
// authenticate is an error, not a reason to repair it.
func (m *Manager) QueryExisting(ctx context.Context, key ScopeKey, statement string, args []any) (*QueryResult, error) {
	if err := validateStatementForDialect(statement, true, m.dialect); err != nil {
		return nil, err
	}
	if err := key.validate(); err != nil {
		return nil, err
	}
	if key.Scope == runScope || key.Scope == "" || strings.TrimSpace(key.ScopeID) == "" {
		return nil, fmt.Errorf("sqlmem: QueryExisting is for durable scopes")
	}
	return m.backend.queryExisting(ctx, m.onPlane(key), statement, args)
}

// QueryCapped is Query with the result also bounded by MaxResultBytes. It is
// the read for a statement an agent wrote (Memory sql_query, Document
// query_chunks sql): without it, one SELECT of a few wide rows could make the
// runtime hold and serialise gigabytes, up to MaxRows times the engine's value
// limit.
//
// It repeats Query's checks rather than sharing a helper so that each entry
// point taking a ScopeKey visibly validates it (TestScopeKey_EveryEntryPointValidates).
func (m *Manager) QueryCapped(ctx context.Context, key ScopeKey, statement string, args []any) (*QueryResult, error) {
	if err := m.lexAgentStatement(statement); err != nil {
		return nil, err
	}
	if err := validateStatementForDialect(statement, true, m.dialect); err != nil {
		return nil, err
	}
	if err := validateWidths(statement, m.dialect, valueLengthLimit(m.cfg)); err != nil {
		return nil, err
	}
	if err := key.validate(); err != nil {
		return nil, err
	}
	defer m.touch(key)
	if m.dialect == dialectPostgres {
		if err := pgCheckWrappable(statement); err != nil {
			return nil, err
		}
		limit := valueLengthLimit(m.cfg)
		res, err := m.backend.query(ctx, m.onPlane(key), wrapValueLimit(statement, limit), args, m.cfg.MaxResultBytes)
		return res, cappedErr(err, limit)
	}
	return m.backend.query(ctx, m.onPlane(key), statement, args, m.cfg.MaxResultBytes)
}

// Exec runs a DDL/DML statement against the scope database. The statement is
// validated by the Go-layer floor FIRST (read-write dialect), then the backend
// enforces the quota + timeout.
func (m *Manager) Exec(ctx context.Context, key ScopeKey, statement string, args []any, quotaOverride int) (*ExecResult, error) {
	if !m.onPlane(key).isDoc() {
		if err := m.lexAgentStatement(statement); err != nil {
			return nil, err
		}
	}
	if err := validateStatementForDialect(statement, false, m.dialect); err != nil {
		return nil, err
	}
	if err := key.validate(); err != nil {
		return nil, err
	}
	// A write to the agent plane is an agent's statement (sql_exec).
	if !m.onPlane(key).isDoc() {
		if err := validateAgentWrite(statement, m.dialect, valueLengthLimit(m.cfg)); err != nil {
			return nil, err
		}
	}
	if err := m.refuseAbsent(ctx, key); err != nil {
		return nil, err
	}
	defer m.touch(key)
	res, err := m.backend.exec(ctx, m.onPlane(key), statement, args, quotaOverride)
	if m.dialect == dialectPostgres && !m.onPlane(key).isDoc() {
		return res, cappedErr(err, valueLengthLimit(m.cfg))
	}
	return res, valueLimitErr(err, valueLengthLimit(m.cfg))
}

// ScopeExists reports whether a DURABLE scope has been provisioned (sqlite: its
// .db file; postgres: its schema). Unlike Query it never creates the scope, so
// a caller can ask "is there anything here?" without leaving an empty database
// (and, on postgres, a login role) behind for every key it asks about. The key
// is the logical one Query takes — ListScopes is no substitute on sqlite, whose
// path component is the SANITIZED id.
func (m *Manager) ScopeExists(ctx context.Context, key ScopeKey) (bool, error) {
	if key.Scope == runScope {
		return false, fmt.Errorf("sqlmem: ScopeExists is for durable scopes")
	}
	if key.Scope == "" || strings.TrimSpace(key.ScopeID) == "" {
		return false, fmt.Errorf("sqlmem: ScopeExists requires a non-empty scope and scope_id")
	}
	if err := key.validate(); err != nil {
		return false, err
	}
	return m.backend.scopeExists(ctx, key.wholeScope())
}

// PlaneExists reports whether this Manager's PLANE of a durable scope has been
// provisioned. ScopeExists answers for the scope as a whole; the document plane is
// a schema and login role of its own on postgres and a file of its own on sqlite,
// so a reader that must not provision it asks here first (RFC FY P2: the
// ontology's boot pass and resolver). On sqlite the document plane counts once
// the scope's tables have moved into its file (sqlite_planes.go).
func (m *Manager) PlaneExists(ctx context.Context, key ScopeKey) (bool, error) {
	if key.Scope == runScope {
		return false, fmt.Errorf("sqlmem: PlaneExists is for durable scopes")
	}
	if key.Scope == "" || strings.TrimSpace(key.ScopeID) == "" {
		return false, fmt.Errorf("sqlmem: PlaneExists requires a non-empty scope and scope_id")
	}
	if err := key.validate(); err != nil {
		return false, err
	}
	return m.backend.scopeExists(ctx, m.onPlane(key))
}

// DropRunScope removes the ephemeral run scope (sqlite: the .db file behind a
// path fence; postgres: the scope schema + role). removed reports whether the
// scope existed.
func (m *Manager) DropRunScope(runID string) (removed bool, err error) {
	return m.backend.dropRunScope(runID)
}

// DropScope removes one DURABLE (agent/user) scope (sqlite: the .db file behind
// a path fence; postgres: the scope schema + role + GC meta). removed reports
// whether the scope existed. Rejects the run scope (use DropRunScope) and an
// empty ScopeID. Used by the RFC BM retention sweeper to reclaim a fully-retired
// agent's SQL-Memory scope (its SQL tables + document-structure rows). Idempotent
// — a never-provisioned scope returns removed=false, nil.
func (m *Manager) DropScope(ctx context.Context, key ScopeKey) (removed bool, err error) {
	if key.Scope == runScope {
		return false, fmt.Errorf("sqlmem: DropScope is for durable scopes; use DropRunScope for the run scope")
	}
	if key.Scope == "" || strings.TrimSpace(key.ScopeID) == "" {
		return false, fmt.Errorf("sqlmem: DropScope requires a non-empty scope and scope_id")
	}
	if err := key.validate(); err != nil {
		return false, err
	}
	return m.backend.dropScope(key.wholeScope())
}

// AgentPlaneTables returns which of the named tables a scope's agent plane still
// holds: the Document tables a scope created before the planes split (on sqlite,
// in the scope's agent file). It never creates the agent plane.
func (m *Manager) AgentPlaneTables(ctx context.Context, key ScopeKey, tables []string) ([]string, error) {
	if err := key.validate(); err != nil {
		return nil, err
	}
	return m.backend.agentTables(ctx, key.wholeScope(), tables)
}

// AdoptAgentTables moves the named tables' rows from the scope's agent plane
// into the same tables on the doc plane, which the caller has already created,
// and drops them from the agent plane. Rows are read as the agent's role and
// written as the doc role, cast to the doc table's own column types, so nothing
// the agent defined runs with the doc role's rights. A doc table that already
// holds rows keeps them and the agent copy is discarded, with a warning; that is
// the case only for a scope restored from an older snapshot over live data.
// Triggers, rules and policies on the agent tables are logged and dropped with
// them. On sqlite the rows are copied from the agent file into the document file
// in one transaction, with the split mark, by a connection of the runtime's own;
// an unmarked document file's rows are replaced, not kept, and once the scope is
// split, leftovers in the agent file that are not exact duplicates are moved to a
// quarantine file beside the scope, never into the document file
// (sqlite_planes.go).
func (m *Manager) AdoptAgentTables(ctx context.Context, key ScopeKey, tables []string) error {
	if err := key.validate(); err != nil {
		return err
	}
	return m.backend.adoptTables(ctx, key.wholeScope(), tables)
}

// VectorsEnabled reports whether this Manager's tier can serve vector columns
// (Phase 3c). True only on the postgres tier with pgvector installed in the
// sqlmem_ext schema.
func (m *Manager) VectorsEnabled() bool { return m.backend.vectorsEnabled() }

// Close stops the reaper, rolls back every still-open transaction (releasing
// their scope pins), and releases the backend (sqlite: every open scope handle;
// postgres: the aux connection pool).
//
// Either plane's view closes the shared Manager; a second Close is a no-op.
func (m *Manager) Close() error {
	m.closeOnce.Do(func() {
		m.stopReaper()
		m.stopGC()
		m.txns.rollbackAll()
		m.closeErr = m.backend.close()
	})
	return m.closeErr
}

// rowQueryer is satisfied by both *sql.DB and *sql.Tx, so the per-scope size
// check (the quota) can run either on the scope handle (auto-commit exec) or on
// an open transaction (ExecTxn).
type rowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// collectRows scans up to maxRows rows from a *sql.Rows into a QueryResult,
// normalizing []byte columns to string so the JSON encoder emits text rather
// than base64 (both sqlite-under-modernc and postgres-under-pgx hand TEXT
// columns back as []byte). When maxRows is hit, Truncated is set and the
// caller's deferred rows.Close drains the rest. Shared by both backends.
//
// maxBytes (0 = none) bounds the result the same way: rows are measured with
// cellBytes, and the row that would take the total past maxBytes is dropped and
// Truncated set, so a result never exceeds it. A FIRST row over maxBytes on its
// own is refused with an *ErrStatement instead — returning it would break the
// bound, and returning nothing marked truncated would read as an empty table.
//
// The driver still reads that one row into memory before it can be measured:
// neither engine can bound a value before handing it over, and the size of a
// computed value is not known until it is. One row is bounded by the engine's
// own value limit (SQLite SQLITE_MAX_LENGTH, 1e9 bytes by default; PostgreSQL
// 1 GB per field) and by the statement timeout; what this cap removes is
// holding, encoding and returning maxRows of them.
func collectRows(rows *sql.Rows, maxRows, maxBytes int) (*QueryResult, error) {
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	res := &QueryResult{Columns: cols, Rows: make([][]any, 0)}
	if cts, err := rows.ColumnTypes(); err == nil && len(cts) == len(cols) {
		res.ColumnTypes = make([]string, len(cts))
		for i, ct := range cts {
			res.ColumnTypes[i] = strings.ToUpper(ct.DatabaseTypeName())
		}
	}
	total := 0
	for rows.Next() {
		if maxRows > 0 && len(res.Rows) >= maxRows {
			res.Truncated = true
			break
		}
		scan := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range scan {
			ptrs[i] = &scan[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		if maxBytes > 0 {
			size := 0
			for _, v := range scan {
				size += cellBytes(v)
			}
			if total+size > maxBytes {
				if len(res.Rows) == 0 {
					return nil, refuse("the first row of the result is %d bytes, over the %d-byte result limit; "+
						"select less of it (substr, length) or fewer columns", size, maxBytes)
				}
				res.Truncated = true
				break
			}
			total += size
		}
		for i, v := range scan {
			if b, ok := v.([]byte); ok {
				scan[i] = string(b)
			}
		}
		res.Rows = append(res.Rows, scan)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return res, nil
}

// DefaultMaxResultBytes is the result budget of an agent's query when
// Config.MaxResultBytes is not set.
const DefaultMaxResultBytes = 8 << 20

// lexAgentStatement reads an agent's postgres statement with the lexer every
// postgres check shares (pgTokens, via pgCheckWrappable) before any other
// check runs, refusing what it cannot read the way postgres does. Sqlite has
// its engine limit and needs no such reading.
func (m *Manager) lexAgentStatement(statement string) error {
	if m.dialect != dialectPostgres {
		return nil
	}
	return pgCheckWrappable(statement)
}

// validateAgentWrite is the width check for an agent's write, and on postgres
// the refusal of any write that could make the server send rows (pgCheckExec).
func validateAgentWrite(statement string, d dialect, limit int) error {
	if err := validateWidths(statement, d, limit); err != nil {
		return err
	}
	if d == dialectPostgres {
		return pgCheckExec(statement)
	}
	return nil
}

// maxEngineValueLength is sqlite's compiled-in ceiling on a value's length
// (SQLITE_MAX_LENGTH); sqlite3_limit takes no more.
const maxEngineValueLength = 1_000_000_000

// valueLengthLimit is the longest value an agent's own statement may build:
// twice the result budget, so a value the result cap would refuse anyway is
// never built, with room for one that a statement only measures or cuts
// (length(x), substr(x, ...)).
func valueLengthLimit(cfg Config) int {
	r := cfg.MaxResultBytes
	if r <= 0 {
		r = DefaultMaxResultBytes
	}
	if r > maxEngineValueLength/2 {
		return maxEngineValueLength
	}
	return 2 * r
}

// resultCellOverhead is what every cell of a result costs on top of its text or
// bytes: about the in-memory interface value it is held in, and more than the
// JSON punctuation it is written with. It keeps a result of millions of NULL or
// numeric cells (a wide SELECT of many rows) inside the byte budget too.
const resultCellOverhead = 16

// cellBytes is one cell's cost against MaxResultBytes: its length for a string
// or []byte, plus resultCellOverhead for every cell. Numbers, booleans, times
// and NULL cost the overhead alone.
func cellBytes(v any) int {
	switch x := v.(type) {
	case string:
		return resultCellOverhead + len(x)
	case []byte:
		return resultCellOverhead + len(x)
	}
	return resultCellOverhead
}

// effectiveQuota returns the quota to enforce for a call: the per-call
// override when > 0, else the Manager default.
func effectiveQuota(cfg Config, override int) int {
	if override > 0 {
		return override
	}
	return cfg.QuotaBytes
}

// withTimeout derives a context bounded by StatementTimeoutMS. A zero timeout
// returns the parent ctx with a no-op cancel. (The postgres backend ALSO sets
// SET LOCAL statement_timeout; this ctx deadline is the shared backstop.)
func withTimeout(cfg Config, ctx context.Context) (context.Context, context.CancelFunc) {
	if cfg.StatementTimeoutMS <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, time.Duration(cfg.StatementTimeoutMS)*time.Millisecond)
}
