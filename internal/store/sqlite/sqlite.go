// Package sqlite implements store.Store backed by SQLite.
//
// Two build modes:
//
//   - Default (no build tag): modernc.org/sqlite — pure Go, no CGO.
//     Single static binary. Vector Memory refuses with
//     ErrVectorUnsupported (see internal/store/sqlite/memory_embeddings.go).
//   - `-tags=sqlite_vec`: github.com/mattn/go-sqlite3 — CGO,
//     loads the sqlite-vec extension at Open() time so Vector
//     Memory works. Requires LOOMCYCLE_SQLITE_VEC_PATH pointing
//     at the extension shared library (e.g. /usr/local/lib/vec0).
//     Operator chooses the trade: portable static binary vs
//     vector-capable CGO binary.
//
// Driver name + DSN are picked by driver_default.go (default tag)
// vs driver_vec.go (`-tags=sqlite_vec`). The rest of this file is
// driver-agnostic.
//
// Single-file database; WAL journal mode for concurrent readers
// during a write.
package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// Store is the SQLite implementation of store.Store.
type Store struct {
	db *sql.DB

	// closeOnce guards the Close() idempotency contract.
	closeOnce sync.Once

	// writeGate admits one write transaction (beginWrite) of this process at a
	// time; see write_txn.go.
	writeGate chan struct{}

	// channelOrder keeps channel delivery order equal to commit order; see
	// channel_order.go.
	channelOrder sync.RWMutex

	// severalPrincipals: see store.CodeAuthorStore.SetCodeAuthoringRule.
	severalPrincipals atomic.Pointer[func(int, int) bool]
}

// Open opens (or creates) a SQLite database at path and applies the schema.
// path may be an OS path or ":memory:" for an ephemeral test DB.
// The driver name + DSN format are picked by openDB() — see
// driver_default.go (pure-Go modernc) or driver_vec.go (CGO mattn +
// sqlite-vec extension loading), depending on build tag.
func Open(path string) (*Store, error) {
	s, _, err := openUnmigrated(path, "")
	if err != nil {
		return nil, err
	}
	if err := s.migrate(context.Background()); err != nil {
		_ = s.db.Close()
		return nil, err
	}
	return s, nil
}

// openUnmigrated opens the database at path and leaves its schema as it is. The
// string is the DSN, which names the same database to another connection.
func openUnmigrated(path, pragmas string) (*Store, string, error) {
	db, dsn, err := openDB(path, pragmas)
	if err != nil {
		return nil, "", fmt.Errorf("open sqlite: %w", err)
	}
	// SQLite is single-writer. Cap the connection pool to avoid
	// SQLITE_BUSY storms; one writer + a few readers is plenty for v0.3.
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	if path != ":memory:" { // that database is gone with its last connection
		db.SetConnMaxIdleTime(5 * time.Minute)
	}

	return &Store{db: db, writeGate: make(chan struct{}, 1)}, dsn, nil
}

// migrate creates the schema if needed. Idempotent. v0.3 schema is fixed; if
// we add columns post-1.0 we'll add a versioned migration table.
//
// The two phases below are separated because:
//   - Phase 1 (CREATE) is unconditionally idempotent (IF NOT EXISTS).
//   - Phase 2 (ALTER ADD COLUMN) is NOT idempotent in SQLite — re-running
//     the same ADD on an existing column returns "duplicate column name".
//     We swallow exactly that error so a second startup is a no-op without
//     introducing a versioned migrations table for v0.4.
//
// The statements come from the section registry (schemaSections, schema*.go)
// and run in this order, which every boot replays against an existing DB:
//  1. the tables pass, every section in registry order;
//  2. the column adds — after every table exists;
//  3. the runs backfills, the tenant dirent and document re-homes, then the
//     key rebuilds — after the ALTERs (every current column exists to copy)
//     and before the indexes (which then land on the rebuilt tables);
//  4. the indexes pass — after the column adds, since these indexes may name
//     an added column;
//  5. the data fixups — after the column adds and indexes.
func (s *Store) migrate(ctx context.Context) error {
	plan := migrationPlan()
	stmts := plan.tables
	for _, q := range stmts {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}

	for _, q := range plan.columns {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			// SQLite returns errors of the form "duplicate column name: X"
			// when the column already exists. Match on substring rather
			// than introspecting the schema with PRAGMA table_info — the
			// substring check is well-defined for modernc/sqlite and
			// cheaper.
			if strings.Contains(err.Error(), "duplicate column name") {
				continue
			}
			return fmt.Errorf("migrate add column: %w", err)
		}
	}

	// One-time backfill of runs.tenant_id from the parent session for
	// rows created before the column existed. Idempotent: only touches
	// NULL/empty rows, so it's a cheap no-op on every boot after the
	// first. (RFC L / Web-UI multi-tenant authz.)
	if _, err := s.db.ExecContext(ctx, `
		UPDATE runs SET tenant_id = (
			SELECT s.tenant_id FROM sessions s WHERE s.id = runs.session_id
		) WHERE tenant_id IS NULL OR tenant_id = ''`); err != nil {
		return fmt.Errorf("migrate backfill runs.tenant_id: %w", err)
	}

	// Backfill runs.walk_id for members written before the column existed.
	// Idempotent like the tenant_id backfill: a row whose parent_context names
	// no walk never matches the LIKE, and one that does is filled on the first
	// pass. json_valid skips a value that is not JSON — json_extract would fail
	// the whole statement on it — leaving that row NULL.
	if _, err := s.db.ExecContext(ctx, `
		UPDATE runs SET walk_id = NULLIF(json_extract(parent_context, '$.walk_id'), '')
		 WHERE walk_id IS NULL AND parent_context LIKE '%"walk_id"%' AND json_valid(parent_context)`); err != nil {
		return fmt.Errorf("migrate backfill runs.walk_id: %w", err)
	}

	// Mark team walks' own runs written before the column existed. A caller's
	// agent id cannot hold a colon, so the prefix names a walk's run only.
	// Idempotent. Mirrors postgres 0188.
	if _, err := s.db.ExecContext(ctx, `
		UPDATE runs SET walk_team = substr(agent_id, 6)
		 WHERE walk_team IS NULL AND agent_id LIKE 'team:_%'`); err != nil {
		return fmt.Errorf("migrate backfill runs.walk_team: %w", err)
	}

	// Mark a deployment whose admin operator tokens predate the mark, whatever
	// state they are in. Idempotent. Mirrors postgres 0201.
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO admin_token_used (singleton, first_used_at)
		SELECT 1, MIN(created_at) FROM operator_token_defs
		 WHERE allowed_scopes LIKE '%"substrate:admin"%'
		HAVING COUNT(*) > 0
		ON CONFLICT (singleton) DO NOTHING`); err != nil {
		return fmt.Errorf("migrate backfill admin_token_used: %w", err)
	}

	// Re-home tenant-scope dirents onto the dirent plane's own scope-id convention.
	// Mirrors postgres migration 0064.
	//
	// The Document tool wrote a dirent using its SQL-Memory scope key, and SQL
	// Memory requires a non-empty scope id (it becomes half of a schema name and a
	// database login role), so tenant scope carried the tenant there. The dirent
	// plane does the opposite — scope_id is empty for tenant, tenant_id carries the
	// identity — which is what the Path tool resolves. A tenant document was
	// therefore named at a coordinate nothing else reads: invisible in the Path tree
	// and the browser, with no error on either side.
	//
	// OR IGNORE leaves a row whose destination is already occupied where it is: the
	// '' row is the reachable one, so the stale row is a harmless duplicate, and
	// picking which resource_ref survives is not a decision a migration should make
	// silently. Idempotent — after the first pass only those collisions remain, and
	// they are skipped again. Path-created rows already use '' and never match.
	if _, err := s.db.ExecContext(ctx, `
		UPDATE OR IGNORE dirents SET scope_id = ''
		 WHERE scope = 'tenant' AND scope_id <> ''`); err != nil {
		return fmt.Errorf("migrate re-home tenant dirents: %w", err)
	}

	// The same split one plane over: tenant document rows (chunk bodies, derived
	// units) keyed by the SQL Memory scope id, where a tenant-scope Memory read
	// never looks. Mirrors postgres migration 0115; the boot sweep runs it again
	// and logs what it did, so the report is not repeated here.
	if _, err := s.MigrateTenantDocumentRows(ctx); err != nil {
		return fmt.Errorf("migrate tenant document rows: %w", err)
	}

	// After the ALTERs (every current column exists to copy) and before
	// addIndexes (whose indexes then land on the rebuilt tables).
	if err := s.rebuildTenantBlindKeys(ctx, stmts); err != nil {
		return fmt.Errorf("migrate rebuild tenant keys: %w", err)
	}
	if err := s.rebuildWidenedKeys(ctx, stmts); err != nil {
		return fmt.Errorf("migrate rebuild widened keys: %w", err)
	}

	for _, q := range plan.indexes {
		// Note the asymmetry vs addColumns above: indexes use
		// `CREATE INDEX IF NOT EXISTS` which is unconditionally
		// idempotent, so we don't need to swallow "duplicate"
		// errors. If you ADD a non-IF-NOT-EXISTS statement here for
		// some reason, do NOT copy the column-loop's substring guard —
		// you'd silently suppress real schema errors. Keep the
		// idempotent shape consistent across all index DDL.
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("migrate add index: %w", err)
		}
	}

	for _, q := range plan.fixups {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("migrate data fixup: %w", err)
		}
	}
	return nil
}

// CreateSession inserts a new session with a generated ID and returns it.
// userID may be empty (e.g. legacy callers); the column accepts NULL via the
// pointer-conversion below so empty doesn't shadow as "" on read.
func (s *Store) CreateSession(ctx context.Context, tenantID, agent, userID string) (store.Session, error) {
	return createSession(ctx, s.db, tenantID, agent, userID)
}

func createSession(ctx context.Context, ex execer, tenantID, agent, userID string) (store.Session, error) {
	id := newID("s_")
	now := time.Now()
	_, err := ex.ExecContext(ctx,
		`INSERT INTO sessions(id, tenant_id, agent, created_at, user_id) VALUES (?, ?, ?, ?, ?)`,
		id, tenantID, agent, now.UnixNano(), nilIfEmpty(userID),
	)
	if err != nil {
		return store.Session{}, err
	}
	return store.Session{ID: id, TenantID: tenantID, Agent: agent, CreatedAt: now, UserID: userID}, nil
}

// insertRunMarkingSession inserts a run row and, for a run with a retention
// mode, records that mode on its session in the same transaction. The two
// must not be able to disagree: a session read without its run in hand (a
// continuation, a replay) is refused on the session's own mode, and a
// no-trace run whose session still read as ordinary would be continued.
func (s *Store) insertRunMarkingSession(ctx context.Context, conn *sql.Conn, sessionID, retention, query string, args ...any) error {
	const mark = `UPDATE sessions SET retention = ? WHERE id = ?`
	if conn != nil {
		if _, err := conn.ExecContext(ctx, query, args...); err != nil || retention == "" {
			return err
		}
		_, err := conn.ExecContext(ctx, mark, retention, sessionID)
		return err
	}
	if retention == "" {
		_, err := s.db.ExecContext(ctx, query, args...)
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, mark, retention, sessionID); err != nil {
		return err
	}
	return tx.Commit()
}

// GetSession returns session metadata or *store.ErrNotFound.
func (s *Store) GetSession(ctx context.Context, sessionID string) (store.Session, error) {
	var sess store.Session
	var createdNs int64
	var userID, title, description, tags, summary sql.NullString
	var pinned, archivedNs, summaryUpdNs sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT id, tenant_id, agent, created_at, user_id,
		        title, description, tags, pinned, archived_at, summary, summary_updated_at, retention
		 FROM sessions WHERE id = ?`, sessionID,
	).Scan(&sess.ID, &sess.TenantID, &sess.Agent, &createdNs, &userID,
		&title, &description, &tags, &pinned, &archivedNs, &summary, &summaryUpdNs, &sess.Retention)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Session{}, &store.ErrNotFound{Kind: "session", ID: sessionID}
	}
	if err != nil {
		return store.Session{}, err
	}
	sess.CreatedAt = time.Unix(0, createdNs)
	if userID.Valid {
		sess.UserID = userID.String
	}
	if title.Valid {
		sess.Title = title.String
	}
	if description.Valid {
		sess.Description = description.String
	}
	if tags.Valid {
		decoded, derr := store.DecodeTags(tags.String)
		if derr != nil {
			return store.Session{}, fmt.Errorf("decode session tags: %w", derr)
		}
		sess.Tags = decoded
	}
	sess.Pinned = pinned.Valid && pinned.Int64 != 0
	if archivedNs.Valid {
		sess.ArchivedAt = time.Unix(0, archivedNs.Int64)
	}
	if summary.Valid {
		sess.Summary = summary.String
	}
	if summaryUpdNs.Valid {
		sess.SummaryUpdatedAt = time.Unix(0, summaryUpdNs.Int64)
	}
	return sess, nil
}

// CreateRun starts a new run inside an existing session. The caller may
// supply identity fields (agent_id, parent linkage, denormalised user_id)
// for v0.4+ tracking; an empty RunIdentity behaves as v0.3 did.
func (s *Store) CreateRun(ctx context.Context, sessionID string, identity store.RunIdentity) (store.Run, error) {
	return s.createRun(ctx, nil, sessionID, identity, store.RunRunning, nil)
}

// createRun is CreateRun and CreateConfiguredRun: one INSERT, so a draft is
// never visible in any other status on its way in. conn, when not nil, is the
// transaction a walk group decides in: every statement goes through it, since
// another connection would wait for its write lock.
func (s *Store) createRun(ctx context.Context, conn *sql.Conn, sessionID string, identity store.RunIdentity, status store.RunStatus, draft json.RawMessage) (store.Run, error) {
	// Verify the session exists so a missing ID surfaces as ErrNotFound,
	// not a foreign-key error.
	if conn == nil {
		if _, err := s.GetSession(ctx, sessionID); err != nil {
			return store.Run{}, err
		}
	}
	id := identity.ID
	if id == "" {
		id = newID("r_")
	}
	now := time.Now()
	pcJSON, pcOK, pcErr := store.EncodeParentContext(identity.ParentContext)
	if pcErr != nil {
		return store.Run{}, fmt.Errorf("encode parent_context: %w", pcErr)
	}
	var pcVal any
	if pcOK {
		pcVal = pcJSON
	}
	walkLabels, err := store.EncodeWalkLabels(identity.AgentID, identity.ParentContext)
	if err != nil {
		return store.Run{}, fmt.Errorf("encode walk labels: %w", err)
	}
	err = s.insertRunMarkingSession(ctx, conn, sessionID, identity.Retention,
		`INSERT INTO runs(id, session_id, status, started_at, agent_id, parent_agent_id, parent_run_id, user_id, tenant_id, user_tier, agent_def_id, model, parent_context, idempotency_key, interactive, operator_key_restricted, isolated, run_config, draft, walk_id, delivery_alt_key, retention, credentials_no_user_scope, credential_lend, lend_eligible, user_slot, walk_team, walk_labels)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, sessionID, string(status), now.UnixNano(),
		nilIfEmpty(identity.AgentID),
		nilIfEmpty(identity.ParentAgentID),
		nilIfEmpty(identity.ParentRunID),
		nilIfEmpty(identity.UserID),
		nilIfEmpty(identity.TenantID),
		nilIfEmpty(identity.UserTier),
		nilIfEmpty(identity.AgentDefID),
		nilIfEmpty(identity.Model),
		pcVal,
		nilIfEmpty(identity.IdempotencyKey),
		boolToInt(identity.Interactive),
		boolToInt(identity.OperatorKeyRestricted),
		boolToInt(identity.Isolated),
		nilIfEmptyRaw(identity.RunConfig),
		nilIfEmptyRaw(draft),
		nilIfEmpty(store.RunWalkID(identity.ParentContext)),
		nilIfEmpty(identity.DeliveryAltKey),
		identity.Retention,
		boolToInt(identity.CredentialsNoUserScope),
		store.EncodeCredentialLend(identity.CredentialLend),
		boolToInt(identity.LendEligible),
		boolToInt(identity.UserSlot),
		nilIfEmpty(store.WalkTeam(identity.AgentID)),
		nilIfEmpty(walkLabels),
	)
	if err != nil {
		// RFC H Decision 10: a collision on the runs_idempotency_key
		// partial unique index means an earlier run already claimed this
		// key — surface the typed sentinel so the caller dedups instead
		// of failing. Scope the classification to the idempotency case
		// (key != "" AND the violation names that index) so a future
		// UNIQUE constraint elsewhere on runs is never misreported.
		if identity.IdempotencyKey != "" &&
			strings.Contains(err.Error(), "UNIQUE constraint failed") &&
			strings.Contains(err.Error(), "runs.idempotency_key") {
			return store.Run{}, store.ErrDuplicateIdempotencyKey
		}
		if identity.DeliveryAltKey != "" &&
			strings.Contains(err.Error(), "UNIQUE constraint failed") &&
			strings.Contains(err.Error(), "runs.delivery_alt_key") {
			return store.Run{}, store.ErrDuplicateIdempotencyKey
		}
		return store.Run{}, err
	}
	return store.Run{
		ID:                     id,
		SessionID:              sessionID,
		Status:                 status,
		StartedAt:              now,
		AgentID:                identity.AgentID,
		ParentAgentID:          identity.ParentAgentID,
		ParentRunID:            identity.ParentRunID,
		UserID:                 identity.UserID,
		TenantID:               identity.TenantID,
		UserTier:               identity.UserTier,
		AgentDefID:             identity.AgentDefID,
		Model:                  identity.Model,
		ParentContext:          identity.ParentContext.Clone(),
		IdempotencyKey:         identity.IdempotencyKey,
		DeliveryAltKey:         identity.DeliveryAltKey,
		Interactive:            identity.Interactive,
		OperatorKeyRestricted:  identity.OperatorKeyRestricted,
		Isolated:               identity.Isolated,
		CredentialsNoUserScope: identity.CredentialsNoUserScope,
		Retention:              identity.Retention,
		CredentialLend:         identity.CredentialLend.Clone(),
		LendEligible:           identity.LendEligible,
		RunConfig:              identity.RunConfig,
	}, nil
}

// EventsEstimate is the span of the sequence, so rows deleted from its middle
// still count. Both ends come from the primary key.
func (s *Store) EventsEstimate(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT MAX(seq) FROM events) - (SELECT MIN(seq) FROM events) + 1, 0)`).Scan(&n)
	return n, err
}

// AppendEvent persists one event, in one statement. The insert copies
// session_id from the run's row rather than threading it through callers; one
// that found no run to copy it from is ErrNotFound{Kind:"run"}.
func (s *Store) AppendEvent(ctx context.Context, runID string, eventType string, payload []byte) error {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO events(session_id, run_id, ts, type, payload)
		 SELECT session_id, id, ?, ?, ? FROM runs WHERE id = ?`,
		time.Now().UnixNano(), eventType, payload, runID,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return &store.ErrNotFound{Kind: "run", ID: runID}
	}
	return nil
}

// FinishRun marks a run terminal. Idempotent — if the run is already
// finished, the row's status is unchanged. (We use status='running' as a
// guard so a slow-to-finish goroutine can't overwrite a cancellation.)
func (s *Store) FinishRun(ctx context.Context, runID string, status store.RunStatus, stopReason string, usage store.Usage, errMsg string) error {
	now := time.Now().UnixNano()
	// RFC AV: cost is stored NULL when the run was not priced (empty currency),
	// distinct from a genuine zero cost (which carries a currency).
	var costArg interface{}
	if usage.CostCurrency != "" {
		costArg = usage.Cost
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE runs SET
			status                = ?,
			completed_at          = ?,
			stop_reason           = ?,
			input_tokens          = ?,
			output_tokens         = ?,
			cache_creation_tokens = ?,
			cache_read_tokens     = ?,
			cache_write_long_tokens = ?,
			model                 = ?,
			provider              = ?,
			error                 = ?,
			cost                  = ?,
			cost_currency         = ?,
			credential_source     = ?,
			credential_scope_id   = ?,
			result                = ?,
			draft                 = NULL, queued_input = NULL,
			pause_state           = 'running'
		WHERE id = ? AND status IN (?, ?)`,
		string(status), now, stopReason,
		usage.InputTokens, usage.OutputTokens,
		usage.CacheCreationTokens, usage.CacheReadTokens, usage.CacheWriteLongTokens,
		usage.Model, nilIfEmpty(usage.Provider), errMsg,
		costArg, nilIfEmpty(usage.CostCurrency),
		nilIfEmpty(usage.CredentialSource), nilIfEmpty(usage.CredentialScopeID),
		nilIfEmptyRaw(usage.Result),
		runID, string(store.RunRunning), string(store.RunQueued),
	)
	return err
}

// RecordCallUsage appends one per-call usage row (RFC AV). Append-only insert;
// cost is stored NULL when unpriced (empty currency), distinct from zero.
func (s *Store) RecordCallUsage(ctx context.Context, row store.TokenUsageRow) error {
	purpose, audioSeconds, err := store.NormalizeUsageRow(row)
	if err != nil {
		return err
	}
	ts := row.TS
	if ts.IsZero() {
		ts = time.Now()
	}
	var costArg interface{}
	if row.CostCurrency != "" {
		costArg = row.Cost
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO token_usage (
			run_id, session_id, tenant_id, user_id, agent_id, parent_run_id,
			iteration, provider, model, credential_source, credential_scope_id,
			input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens,
			cost, cost_currency, ts,
			duration_ms, ttft_ms, load_ms, prefill_ms, decode_ms, queue_ms,
			purpose, audio_seconds, input_chars, tier, user_tier, function_key,
			cache_write_long_tokens, origin, pieces
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		row.RunID, nilIfEmpty(row.SessionID), row.TenantID, nilIfEmpty(row.UserID),
		nilIfEmpty(row.AgentID), nilIfEmpty(row.ParentRunID),
		row.Iteration, row.Provider, row.Model, row.CredentialSource, row.CredentialScopeID,
		row.InputTokens, row.OutputTokens, row.CacheCreationTokens, row.CacheReadTokens,
		costArg, nilIfEmpty(row.CostCurrency), ts.UnixNano(),
		nilIfZeroMs(row.DurationMs), nilIfZeroMs(row.TTFTMs), nilIfZeroMs(row.LoadMs),
		nilIfZeroMs(row.PrefillMs), nilIfZeroMs(row.DecodeMs), nilIfZeroMs(row.QueueMs),
		purpose, audioSeconds, row.InputChars, row.Tier, row.UserTier, row.FunctionKey,
		row.CacheWriteLongTokens, row.Origin, row.Pieces,
	)
	return err
}

// nilIfZeroMs stores an unmeasured (0) call-timing field as NULL.
func nilIfZeroMs(ms int64) any {
	if ms == 0 {
		return nil
	}
	return ms
}

// RecentCallTimings returns the latest timed per-call rows per (provider, model)
// since the cutoff, oldest first (RFC DT boot seed). See the interface doc.
func (s *Store) RecentCallTimings(ctx context.Context, since time.Time, perModel int) ([]store.TokenUsageRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT run_id, provider, model, input_tokens, output_tokens,
			cache_creation_tokens, cache_read_tokens, ts,
			duration_ms, ttft_ms, load_ms, prefill_ms, decode_ms, queue_ms
		 FROM (
			SELECT *, ROW_NUMBER() OVER (PARTITION BY provider, model ORDER BY ts DESC, id DESC) AS rn
			  FROM token_usage
			 WHERE duration_ms IS NOT NULL AND ts >= ?
		 ) WHERE rn <= ?
		 ORDER BY ts ASC, id ASC`,
		since.UnixNano(), perModel,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.TokenUsageRow
	for rows.Next() {
		var r store.TokenUsageRow
		var tsNano int64
		var dur, ttft, load, prefill, decode, queue sql.NullInt64
		if err := rows.Scan(&r.RunID, &r.Provider, &r.Model, &r.InputTokens, &r.OutputTokens,
			&r.CacheCreationTokens, &r.CacheReadTokens, &tsNano,
			&dur, &ttft, &load, &prefill, &decode, &queue); err != nil {
			return nil, err
		}
		r.TS = time.Unix(0, tsNano)
		r.DurationMs, r.TTFTMs, r.LoadMs = dur.Int64, ttft.Int64, load.Int64
		r.PrefillMs, r.DecodeMs, r.QueueMs = prefill.Int64, decode.Int64, queue.Int64
		out = append(out, r)
	}
	return out, rows.Err()
}

// TokenUsageForRun returns all per-call usage rows for a run, oldest first.
func (s *Store) TokenUsageForRun(ctx context.Context, runID string) ([]store.TokenUsageRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT run_id, session_id, tenant_id, user_id, agent_id, parent_run_id,
			iteration, provider, model, credential_source, credential_scope_id,
			input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens,
			cost, cost_currency, ts,
			duration_ms, ttft_ms, load_ms, prefill_ms, decode_ms, queue_ms,
			purpose, audio_seconds, input_chars, tier, user_tier, function_key,
			cache_write_long_tokens, origin, pieces
		 FROM token_usage WHERE run_id = ? ORDER BY iteration ASC, id ASC`,
		runID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.TokenUsageRow
	for rows.Next() {
		var r store.TokenUsageRow
		var sessionID, userID, agentID, parentRunID, costCurrency sql.NullString
		var cost sql.NullFloat64
		var tsNano int64
		var dur, ttft, load, prefill, decode, queue sql.NullInt64
		if err := rows.Scan(
			&r.RunID, &sessionID, &r.TenantID, &userID, &agentID, &parentRunID,
			&r.Iteration, &r.Provider, &r.Model, &r.CredentialSource, &r.CredentialScopeID,
			&r.InputTokens, &r.OutputTokens, &r.CacheCreationTokens, &r.CacheReadTokens,
			&cost, &costCurrency, &tsNano,
			&dur, &ttft, &load, &prefill, &decode, &queue,
			&r.Purpose, &r.AudioSeconds, &r.InputChars, &r.Tier, &r.UserTier, &r.FunctionKey,
			&r.CacheWriteLongTokens, &r.Origin, &r.Pieces,
		); err != nil {
			return nil, err
		}
		r.DurationMs, r.TTFTMs, r.LoadMs = dur.Int64, ttft.Int64, load.Int64
		r.PrefillMs, r.DecodeMs, r.QueueMs = prefill.Int64, decode.Int64, queue.Int64
		r.SessionID = sessionID.String
		r.UserID = userID.String
		r.AgentID = agentID.String
		r.ParentRunID = parentRunID.String
		r.Cost = cost.Float64
		r.CostCurrency = costCurrency.String
		r.TS = time.Unix(0, tsNano)
		out = append(out, r)
	}
	return out, rows.Err()
}

// RunCostSummary sums a run's per-call token_usage ledger (RFC AV). COUNT(cost)
// counts non-NULL costs (unpriced rows store NULL cost), so priced>0 ⇒ at least
// one call was priced; MAX(cost_currency) ignores NULLs so it returns the currency
// among the priced rows (or ” when none priced ⇒ unpriced run). This makes
// runs.cost == Σ(ledger) by construction (see the interface doc).
func (s *Store) RunCostSummary(ctx context.Context, runID string) (float64, string, bool, error) {
	// An empty id names no run. Rows with an empty run_id are calls made
	// outside any run; summing them here would hand their cost to whichever
	// caller passed an id it never had.
	if runID == "" {
		return 0, "", false, nil
	}
	var cost float64
	var currency string
	var priced int64
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(cost),0), COALESCE(MAX(cost_currency),''), COUNT(cost)
		 FROM token_usage WHERE run_id = ?`, runID).Scan(&cost, &currency, &priced)
	if err != nil {
		return 0, "", false, err
	}
	return cost, currency, priced > 0, nil
}

// TokenLimitPut upserts one per-scope token budget (RFC AW). A nil soft/hard
// stores NULL for that tier. updated_at is stored as unix-nano.
func (s *Store) TokenLimitPut(ctx context.Context, row store.TokenLimitRow) error {
	updatedAt := row.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO token_limits (tenant_id, scope, scope_id, soft_limit, hard_limit, updated_at, updated_by)
		 VALUES (?,?,?,?,?,?,?)
		 ON CONFLICT (tenant_id, scope, scope_id) DO UPDATE SET
		   soft_limit = excluded.soft_limit,
		   hard_limit = excluded.hard_limit,
		   updated_at = excluded.updated_at,
		   updated_by = excluded.updated_by`,
		row.TenantID, row.Scope, row.ScopeID,
		nullableInt64(row.SoftLimit), nullableInt64(row.HardLimit),
		updatedAt.UnixNano(), row.UpdatedBy,
	)
	return err
}

// TokenLimitDelete removes a scope's budget (→ unlimited). No-op when absent.
func (s *Store) TokenLimitDelete(ctx context.Context, tenantID, scope, scopeID string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM token_limits WHERE tenant_id = ? AND scope = ? AND scope_id = ?`,
		tenantID, scope, scopeID)
	return err
}

// TokenLimitGet returns one scope's budget.
func (s *Store) TokenLimitGet(ctx context.Context, tenantID, scope, scopeID string) (store.TokenLimitRow, error) {
	r := store.TokenLimitRow{TenantID: tenantID, Scope: scope, ScopeID: scopeID}
	var soft, hard sql.NullInt64
	var updatedNano int64
	err := s.db.QueryRowContext(ctx, `SELECT soft_limit, hard_limit, updated_at, updated_by FROM token_limits
		WHERE tenant_id = ? AND scope = ? AND scope_id = ?`, tenantID, scope, scopeID).Scan(&soft, &hard, &updatedNano, &r.UpdatedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return store.TokenLimitRow{}, &store.ErrNotFound{Kind: "token_limit", ID: scope + ":" + scopeID}
	}
	if err != nil {
		return store.TokenLimitRow{}, fmt.Errorf("token limit get: %w", err)
	}
	if soft.Valid {
		v := soft.Int64
		r.SoftLimit = &v
	}
	if hard.Valid {
		v := hard.Int64
		r.HardLimit = &v
	}
	r.UpdatedAt = time.Unix(0, updatedNano)
	return r, nil
}

// TokenLimitsAll returns every token-limit row (RFC AW) for the tracker cache.
func (s *Store) TokenLimitsAll(ctx context.Context) ([]store.TokenLimitRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT tenant_id, scope, scope_id, soft_limit, hard_limit, updated_at, updated_by
		 FROM token_limits`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.TokenLimitRow
	for rows.Next() {
		var r store.TokenLimitRow
		var soft, hard sql.NullInt64
		var updatedNano int64
		if err := rows.Scan(&r.TenantID, &r.Scope, &r.ScopeID, &soft, &hard, &updatedNano, &r.UpdatedBy); err != nil {
			return nil, err
		}
		if soft.Valid {
			v := soft.Int64
			r.SoftLimit = &v
		}
		if hard.Valid {
			v := hard.Int64
			r.HardLimit = &v
		}
		r.UpdatedAt = time.Unix(0, updatedNano)
		out = append(out, r)
	}
	return out, rows.Err()
}

// SnapshotRestoreTokenLimit inserts one budget row keeping its updated_at; a
// row already on (tenant_id, scope, scope_id) is left alone.
func (s *Store) SnapshotRestoreTokenLimit(ctx context.Context, row store.TokenLimitRow) (bool, error) {
	updatedAt := row.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO token_limits (tenant_id, scope, scope_id, soft_limit, hard_limit, updated_at, updated_by)
		 VALUES (?,?,?,?,?,?,?)`,
		row.TenantID, row.Scope, row.ScopeID,
		nullableInt64(row.SoftLimit), nullableInt64(row.HardLimit),
		updatedAt.UnixNano(), row.UpdatedBy,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore token limit: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("snapshot restore token limit: %w", err)
	}
	return n > 0, nil
}

// UsageCarryRaise keeps max(stored, incoming) for one (tenant, user, month)
// and returns the growth. The placeholder insert takes the write lock before
// the read, so the growth reported is exact under concurrent raises.
func (s *Store) UsageCarryRaise(ctx context.Context, row store.UsageCarryRow) (int64, error) {
	if row.Tokens < 0 {
		return 0, fmt.Errorf("usage carry raise: negative tokens %d", row.Tokens)
	}
	if row.Tokens == 0 {
		return 0, nil
	}
	if row.Month.IsZero() {
		return 0, fmt.Errorf("usage carry raise: month is required")
	}
	updatedAt := row.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("usage carry raise begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	month := row.Month.UnixNano()
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO usage_carry (tenant_id, user_id, month, tokens, updated_at) VALUES (?,?,?,0,?)`,
		row.TenantID, row.UserID, month, updatedAt.UnixNano()); err != nil {
		return 0, fmt.Errorf("usage carry raise: %w", err)
	}
	var stored int64
	if err := tx.QueryRowContext(ctx,
		`SELECT tokens FROM usage_carry WHERE tenant_id = ? AND user_id = ? AND month = ?`,
		row.TenantID, row.UserID, month).Scan(&stored); err != nil {
		return 0, fmt.Errorf("usage carry raise read: %w", err)
	}
	if row.Tokens <= stored {
		return 0, nil // a placeholder this call inserted rolls back with the tx
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE usage_carry SET tokens = ?, updated_at = ? WHERE tenant_id = ? AND user_id = ? AND month = ?`,
		row.Tokens, updatedAt.UnixNano(), row.TenantID, row.UserID, month); err != nil {
		return 0, fmt.Errorf("usage carry raise write: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("usage carry raise commit: %w", err)
	}
	return row.Tokens - stored, nil
}

// UsageEstimateAdd adds to the estimated usage of one (tenant, user, month).
func (s *Store) UsageEstimateAdd(ctx context.Context, tenantID, userID string, month time.Time, tokens int64) error {
	if tokens < 0 {
		return fmt.Errorf("usage estimate add: negative tokens %d", tokens)
	}
	if tokens == 0 {
		return nil
	}
	if month.IsZero() {
		return fmt.Errorf("usage estimate add: month is required")
	}
	now := time.Now().UTC().UnixNano()
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO usage_carry (tenant_id, user_id, month, tokens, estimated, updated_at) VALUES (?,?,?,0,?,?)
		 ON CONFLICT (tenant_id, user_id, month) DO UPDATE SET estimated = estimated + excluded.estimated, updated_at = excluded.updated_at`,
		tenantID, userID, month.UnixNano(), tokens, now); err != nil {
		return fmt.Errorf("usage estimate add: %w", err)
	}
	return nil
}

// UsageCarryForMonth returns every carry row for one UTC month start.
func (s *Store) UsageCarryForMonth(ctx context.Context, month time.Time) ([]store.UsageCarryRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT tenant_id, user_id, month, tokens, estimated, updated_at FROM usage_carry
		 WHERE month = ? ORDER BY tenant_id, user_id`, month.UnixNano())
	if err != nil {
		return nil, fmt.Errorf("usage carry for month: %w", err)
	}
	defer rows.Close()
	var out []store.UsageCarryRow
	for rows.Next() {
		var r store.UsageCarryRow
		var monthNano, updatedNano int64
		if err := rows.Scan(&r.TenantID, &r.UserID, &monthNano, &r.Tokens, &r.Estimated, &updatedNano); err != nil {
			return nil, fmt.Errorf("usage carry for month scan: %w", err)
		}
		r.Month = time.Unix(0, monthNano).UTC()
		r.UpdatedAt = time.Unix(0, updatedNano).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

// RetentionOverridePut sets the override for (tenant, agent) and removes
// expired rows.
func (s *Store) RetentionOverridePut(ctx context.Context, row store.RetentionOverrideRow, now time.Time) error {
	if row.Agent == "" || row.Until.IsZero() {
		return fmt.Errorf("retention override: agent and until are required")
	}
	created := row.CreatedAt
	if created.IsZero() {
		created = now
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("retention override put: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM retention_overrides WHERE until <= ?`, now.UnixNano()); err != nil {
		return fmt.Errorf("retention override put: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO retention_overrides (tenant_id, agent, until, set_by, created_at) VALUES (?,?,?,?,?)
		 ON CONFLICT (tenant_id, agent) DO UPDATE SET until = excluded.until, set_by = excluded.set_by, created_at = excluded.created_at`,
		row.TenantID, row.Agent, row.Until.UnixNano(), row.SetBy, created.UnixNano()); err != nil {
		return fmt.Errorf("retention override put: %w", err)
	}
	return tx.Commit()
}

// RetentionOverrideDelete ends the override for (tenant, agent).
func (s *Store) RetentionOverrideDelete(ctx context.Context, tenantID, agent string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM retention_overrides WHERE tenant_id = ? AND agent = ?`, tenantID, agent)
	if err != nil {
		return false, fmt.Errorf("retention override delete: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// RetentionOverrideActive reports whether (tenant, agent) has a live override.
func (s *Store) RetentionOverrideActive(ctx context.Context, tenantID, agent string, now time.Time) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM retention_overrides WHERE tenant_id = ? AND agent = ? AND until > ?`,
		tenantID, agent, now.UnixNano()).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("retention override active: %w", err)
	}
	return n > 0, nil
}

// RetentionOverridesActive lists every live override.
func (s *Store) RetentionOverridesActive(ctx context.Context, now time.Time) ([]store.RetentionOverrideRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT tenant_id, agent, until, set_by, created_at FROM retention_overrides
		 WHERE until > ? ORDER BY tenant_id, agent`, now.UnixNano())
	if err != nil {
		return nil, fmt.Errorf("retention overrides active: %w", err)
	}
	defer rows.Close()
	var out []store.RetentionOverrideRow
	for rows.Next() {
		var r store.RetentionOverrideRow
		var until, created int64
		if err := rows.Scan(&r.TenantID, &r.Agent, &until, &r.SetBy, &created); err != nil {
			return nil, fmt.Errorf("retention overrides active scan: %w", err)
		}
		r.Until, r.CreatedAt = time.Unix(0, until).UTC(), time.Unix(0, created).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

// UsageCarryCountSubject counts one subject's carry rows across every month.
func (s *Store) UsageCarryCountSubject(ctx context.Context, tenantID, userID string) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM usage_carry WHERE tenant_id = ? AND user_id = ?`,
		tenantID, userID).Scan(&n); err != nil {
		return 0, fmt.Errorf("usage carry count: %w", err)
	}
	return n, nil
}

// UsageCarryDeleteSubject deletes one subject's carry rows across every month.
func (s *Store) UsageCarryDeleteSubject(ctx context.Context, tenantID, userID string) (int, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM usage_carry WHERE tenant_id = ? AND user_id = ?`, tenantID, userID)
	if err != nil {
		return 0, fmt.Errorf("usage carry delete: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("usage carry delete: %w", err)
	}
	return int(n), nil
}

// nanosPerDay is the day bucket for the usage rollup's period_start (ts is
// stored as unix-nano in sqlite).
const nanosPerDay = int64(86400) * int64(1e9)

// UsageReport aggregates recent per-call token_usage UNION the compact
// usage_archive rollup (RFC AV Phase 2b), so a window that has been pruned to
// the archive still reports. The SQL is store.BuildUsageReportQuery's, shared
// with Postgres; ts and period_start are unix nanoseconds, so times bind as
// nanoseconds.
func (s *Store) UsageReport(ctx context.Context, q store.UsageQuery) ([]store.UsageAggregate, error) {
	query, args, err := store.BuildUsageReportQuery(q, sqliteUsageDialect)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.UsageAggregate
	for rows.Next() {
		var a store.UsageAggregate
		var period int64
		if err := rows.Scan(
			&a.TenantID, &a.UserID, &a.Provider, &a.Model, &a.CredentialSource, &a.Purpose,
			&a.Tier, &a.UserTier, &a.AgentID, &a.Class, &a.FunctionKey,
			&a.InputTokens, &a.OutputTokens, &a.CacheCreationTokens, &a.CacheReadTokens, &a.CacheWriteLongTokens,
			&a.Cost, &a.CallCount, &a.UnpricedCalls, &a.AudioSeconds, &a.InputChars, &a.Pieces, &a.Currency, &period,
		); err != nil {
			return nil, err
		}
		if q.Bucket != store.UsageBucketNone {
			a.Period = time.Unix(0, period).UTC()
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return store.FinishUsageReport(out, q), nil
}

// UsageCallTimings reads the latest timed calls per model for a speed summary;
// the SQL is store.BuildUsageTimingsQuery's, shared with Postgres.
func (s *Store) UsageCallTimings(ctx context.Context, q store.UsageQuery, perModel int) ([]store.TokenUsageRow, error) {
	query, args, err := store.BuildUsageTimingsQuery(q, sqliteUsageDialect, perModel)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.TokenUsageRow
	for rows.Next() {
		var r store.TokenUsageRow
		if err := rows.Scan(&r.Provider, &r.Model, &r.OutputTokens, &r.DurationMs, &r.TTFTMs, &r.DecodeMs); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// sqliteUsageDialect is the sqlite half of the shared usage report SQL. Times
// are unix nanoseconds, so a bucket start is integer arithmetic: hours and days
// divide evenly from the epoch; weeks are offset by four days, since 1970-01-01
// was a Thursday and an ISO week starts on Monday; months go through strftime.
var sqliteUsageDialect = store.UsageSQLDialect{
	Placeholder: func(int) string { return "?" },
	TimeArg:     func(t time.Time) any { return t.UnixNano() },
	Bucket: func(col string, b store.UsageBucket) string {
		const hour, day = int64(time.Hour), int64(24 * time.Hour)
		switch b {
		case store.UsageBucketHour:
			return fmt.Sprintf("((%s / %d) * %d)", col, hour, hour)
		case store.UsageBucketDay:
			return fmt.Sprintf("((%s / %d) * %d)", col, day, day)
		case store.UsageBucketWeek:
			week, monday := 7*day, 4*day
			return fmt.Sprintf("(((%s - %d) / %d) * %d + %d)", col, monday, week, week, monday)
		}
		// month
		return fmt.Sprintf("(CAST(strftime('%%s', strftime('%%Y-%%m-01', %s / 1000000000, 'unixepoch')) AS INTEGER) * 1000000000)", col)
	},
	NoPeriod: "0",
}

// RollupAndPruneUsage implements store.Store. Each batch is its own write
// transaction, so other writers get the lock in between.
func (s *Store) RollupAndPruneUsage(ctx context.Context, olderThan time.Time) (int, error) {
	pruned := 0
	for {
		n, err := s.rollupUsageBatch(ctx, olderThan.UnixNano())
		if err != nil {
			return pruned, err
		}
		pruned += n
		if n < store.UsageRollupBatch {
			return pruned, nil
		}
	}
}

// rollupUsageBatch moves one batch, oldest first, and returns its size. The
// INSERT and the DELETE name the batch with the same subquery and must get the
// same rows from it: its order is total (id breaks ties), and beginWrite holds
// the write lock from before the first read, so the ledger cannot change
// between the two.
func (s *Store) rollupUsageBatch(ctx context.Context, cutoff int64) (int, error) {
	const batch = `SELECT id FROM token_usage WHERE ts < ? ORDER BY ts, id LIMIT ?`
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO usage_archive (period_start, tenant_id, user_id, provider, model, credential_source, purpose, tier, user_tier, function_key, origin,
			input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens, cache_write_long_tokens,
			cost, cost_currency, call_count, unpriced_calls, audio_seconds, input_chars, pieces)
		SELECT (ts/?)*? AS period_start, tenant_id, COALESCE(user_id,''), provider, model, credential_source, purpose, tier, user_tier, function_key, origin,
			SUM(input_tokens), SUM(output_tokens), SUM(cache_creation_tokens), SUM(cache_read_tokens), SUM(cache_write_long_tokens),
			SUM(COALESCE(cost,0)), COALESCE(MAX(cost_currency),''),
			COUNT(*), SUM(CASE WHEN cost IS NULL THEN 1 ELSE 0 END), SUM(audio_seconds), SUM(input_chars), SUM(pieces)
		FROM token_usage WHERE id IN (`+batch+`)
		GROUP BY period_start, tenant_id, COALESCE(user_id,''), provider, model, credential_source, purpose, tier, user_tier, function_key, origin
		ON CONFLICT(period_start, tenant_id, user_id, provider, model, credential_source, purpose, tier, user_tier, function_key, origin) DO UPDATE SET
			input_tokens          = input_tokens + excluded.input_tokens,
			output_tokens         = output_tokens + excluded.output_tokens,
			cache_creation_tokens = cache_creation_tokens + excluded.cache_creation_tokens,
			cache_read_tokens     = cache_read_tokens + excluded.cache_read_tokens,
			cache_write_long_tokens = cache_write_long_tokens + excluded.cache_write_long_tokens,
			cost                  = cost + excluded.cost,
			cost_currency         = CASE WHEN usage_archive.cost_currency = '' THEN excluded.cost_currency ELSE usage_archive.cost_currency END,
			call_count            = call_count + excluded.call_count,
			unpriced_calls        = unpriced_calls + excluded.unpriced_calls,
			audio_seconds         = audio_seconds + excluded.audio_seconds,
			input_chars           = input_chars + excluded.input_chars,
			pieces                = pieces + excluded.pieces`,
		nanosPerDay, nanosPerDay, cutoff, store.UsageRollupBatch,
	); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM token_usage WHERE id IN (`+batch+`)`, cutoff, store.UsageRollupBatch)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int(n), nil
}

// PrunableAgedSessions lists sessions where EVERY run is terminal + old (RFC AV
// Phase 2b2). completed_at is unix-nano here. A session qualifies only when it
// has no run in a non-terminal state (running/paused/pausing, by status OR
// pause_state) and its most-recent completed_at is before olderThan — so an
// aged run inside a still-active session is never pruned out from under a
// continuation's whole-session transcript replay.
//
// A PINNED session (sessions.pinned = 1) is never returned — pinning is the
// operator's explicit "keep this" and must exempt the chat from ALL automated
// retention paths (RFC BM Phase 2 chats sweeper + the legacy RFC AV archiver,
// both of which consume this list).
//
// match + agents narrow by the session's authoring agent (see
// store.SessionAgentMatch). The agent lives on sessions, not runs, so the
// predicate is a subquery against sessions — the same shape as the pinned
// exemption above it — rather than a join that would have to survive the
// GROUP BY.
func (s *Store) PrunableAgedSessions(ctx context.Context, olderThan time.Time, match store.SessionAgentMatch, agents []string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 500
	}
	switch match {
	case store.SessionAgentsAny, store.SessionAgentsOnly, store.SessionAgentsExcept:
	default:
		// Fail closed. An unrecognised mode falling through to "no clause" would
		// silently widen a caller that asked to narrow, and this list feeds a
		// cascade delete.
		return nil, fmt.Errorf("prunable aged sessions: unknown agent match %q", match)
	}
	if match == store.SessionAgentsOnly && len(agents) == 0 {
		// "Only these agents" with no agents selects nothing. Answered here rather
		// than as SQL: `IN ()` is a syntax error, and the alternative reading
		// (skip the clause → every session) is the destructive one.
		return nil, nil
	}
	cutoff := olderThan.UnixNano()
	args := append([]any{cutoff}, store.TerminalRunStatusArgs()...)
	args = append(args, cutoff)
	agentCond := agentMatchCond(match, agents, &args)
	args = append(args, limit)
	// The chat's last activity only narrows the search. What allows the delete
	// is read off the runs themselves.
	// #nosec G202 -- placeholders and agentMatchCond's constant "?" fragments only; values are bound
	rows, err := s.db.QueryContext(ctx,
		`SELECT s.id FROM sessions s
		 WHERE s.pinned = 0 AND s.last_activity_at < ?
		   AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.session_id = s.id
		                   AND (r.status NOT IN (`+sqlitePlaceholders(len(store.TerminalRunStatuses))+`)
		                        OR r.pause_state IN ('paused', 'pausing')))
		   AND (SELECT MAX(r.completed_at) FROM runs r WHERE r.session_id = s.id) < ?`+agentCond+`
		 ORDER BY s.last_activity_at ASC
		 LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// agentMatchCond builds PrunableAgedSessions' authoring-agent narrowing clause,
// appending each name to args in the order its placeholder appears in the query
// (this file numbers nothing — sqlite binds `?` positionally — so the append
// order IS the contract).
//
// Returns "" when there is nothing to narrow: SessionAgentsAny, or
// SessionAgentsExcept over an empty set (SQL has no `NOT IN ()`). The
// Only-over-an-empty-set case never reaches here — the caller answers it with an
// empty result, because skipping the clause there would widen a delete to every
// session rather than to none.
//
// The agent lives on `sessions`, not on `runs`, so this is a subquery against
// sessions rather than a join: PrunableAgedSessions groups runs by session_id,
// and a joined column would have to be carried through the GROUP BY. Same shape
// as the pinned exemption it sits beside. sessions.agent is NOT NULL, so the
// inner `agent IN (…)` can't go three-valued and quietly drop rows.
func agentMatchCond(match store.SessionAgentMatch, agents []string, args *[]any) string {
	if match == store.SessionAgentsAny || len(agents) == 0 {
		return ""
	}
	ph := make([]string, len(agents))
	for i, n := range agents {
		ph[i] = "?"
		*args = append(*args, n)
	}
	op := "IN"
	if match == store.SessionAgentsExcept {
		op = "NOT IN"
	}
	return ` AND s.agent ` + op + ` (` + strings.Join(ph, ", ") + `)`
}

// excludeAgentsCond builds a `col NOT IN (?, …)` clause for a name set,
// appending each name to args. It returns "" for an empty set: SQL has no
// `NOT IN ()`, so the caller must skip the clause rather than emit an empty one.
//
// Safe as a bare NOT IN because sessions.agent / session_embeddings.agent are
// both NOT NULL — a nullable column would make `agent NOT IN (…)` evaluate to
// NULL and silently drop every unnamed row.
func excludeAgentsCond(col string, names []string, args *[]any) string {
	if len(names) == 0 {
		return ""
	}
	ph := make([]string, len(names))
	for i, n := range names {
		ph[i] = "?"
		*args = append(*args, n)
	}
	return col + " NOT IN (" + strings.Join(ph, ", ") + ")"
}

// ConsolidatableSessions lists all-terminal sessions past the composite
// consolidation watermark (RFC BL P2). completed_at is unix-nano here, so the
// watermark comparison happens in integer space.
//
// The terminal predicate is PrunableAgedSessions' — a session with any
// running/paused/pausing run is excluded, so a live chat is never consolidated
// mid-conversation. Unlike that query there is NO pinned exclusion (pinning
// exempts a chat from deletion, not from being read) and no age cutoff (the
// watermark IS the cutoff).
func (s *Store) ConsolidatableSessions(ctx context.Context, tenantID, userID, agentName string, excludeAgents []string, afterCompletedAt time.Time, afterSessionID string, limit int) ([]store.ConsolidatableSession, error) {
	if limit <= 0 {
		limit = 200
	}
	conds := []string{"s.tenant_id = ?"}
	args := []any{tenantID}
	if userID != "" {
		conds = append(conds, "s.user_id = ?")
		args = append(args, userID)
	}
	if agentName != "" {
		conds = append(conds, "s.agent = ?")
		args = append(args, agentName)
	}
	if c := excludeAgentsCond("s.agent", excludeAgents, &args); c != "" {
		conds = append(conds, c)
	}
	args = append(args, store.TerminalRunStatusArgs()...)

	// A zero watermark means "from the beginning" — drop the composite
	// predicate entirely rather than relying on a zero time's (negative)
	// UnixNano sorting below every real row.
	having := ""
	if !afterCompletedAt.IsZero() {
		having = ` AND (MAX(r.completed_at) > ?
		               OR (MAX(r.completed_at) = ? AND r.session_id > ?))`
		args = append(args, afterCompletedAt.UnixNano(), afterCompletedAt.UnixNano(), afterSessionID)
	}
	args = append(args, limit)

	// #nosec G202 -- placeholders and agentMatchCond's constant "?" fragments only; values are bound
	rows, err := s.db.QueryContext(ctx,
		`SELECT r.session_id, MAX(r.completed_at), s.user_id, s.agent
		 FROM runs r JOIN sessions s ON s.id = r.session_id
		 WHERE `+strings.Join(conds, " AND ")+`
		 GROUP BY r.session_id, s.user_id, s.agent
		 HAVING SUM(CASE WHEN r.status NOT IN (`+sqlitePlaceholders(len(store.TerminalRunStatuses))+`)
		                   OR r.pause_state IN ('paused', 'pausing')
		                 THEN 1 ELSE 0 END) = 0
		    AND MAX(r.completed_at) IS NOT NULL`+having+`
		 ORDER BY MAX(r.completed_at) ASC, r.session_id ASC
		 LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.ConsolidatableSession
	for rows.Next() {
		var (
			row       store.ConsolidatableSession
			completed int64
			userIDCol sql.NullString
		)
		if err := rows.Scan(&row.SessionID, &completed, &userIDCol, &row.AgentName); err != nil {
			return nil, err
		}
		row.MaxCompletedAt = time.Unix(0, completed).UTC()
		row.UserID = userIDCol.String
		out = append(out, row)
	}
	return out, rows.Err()
}

// SessionSettledAt reports a session's max(completed_at) plus its owning user id,
// tenant-confined (RFC BL P2 watermark authenticity). completed_at is unix-nano
// here; a session with no finished run yields a NULL max → the zero time.
func (s *Store) SessionSettledAt(ctx context.Context, tenantID, sessionID string) (time.Time, string, error) {
	var (
		userID    sql.NullString
		completed sql.NullInt64
	)
	// LEFT JOIN so a session with zero runs still produces a row — the caller
	// must be able to tell "exists but unsettled" from "no such session".
	err := s.db.QueryRowContext(ctx,
		`SELECT s.user_id, MAX(r.completed_at)
		 FROM sessions s LEFT JOIN runs r ON r.session_id = s.id
		 WHERE s.id = ? AND s.tenant_id = ?
		 GROUP BY s.id, s.user_id`,
		sessionID, tenantID,
	).Scan(&userID, &completed)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, "", &store.ErrNotFound{Kind: "session", ID: sessionID}
	}
	if err != nil {
		return time.Time{}, "", err
	}
	if !completed.Valid {
		return time.Time{}, userID.String, nil
	}
	return time.Unix(0, completed.Int64).UTC(), userID.String, nil
}

// RunsForSession returns every run in the session (any status), oldest first.
// SessionHasLiveRun implements store.Store. The running clause mirrors
// SweepStaleRuns, read the other way round.
func (s *Store) SessionHasLiveRun(ctx context.Context, sessionID, excludeRunID string, staleBefore time.Time) (bool, error) {
	cutoffNs := staleBefore.UnixNano()
	var one int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM runs
		  WHERE session_id = ? AND id <> ?
		    AND (
		      (status = ? AND started_at >= ?)
		      OR (status = ? AND (
		            COALESCE(pause_state, 'running') IN ('paused', 'pausing')
		            OR (last_heartbeat_at IS NOT NULL AND last_heartbeat_at >= ?)
		            OR (last_heartbeat_at IS NULL AND started_at >= ?)))
		    )
		  LIMIT 1`,
		sessionID, excludeRunID,
		string(store.RunQueued), cutoffNs,
		string(store.RunRunning), cutoffNs, cutoffNs,
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) RunsForSession(ctx context.Context, sessionID string) ([]store.Run, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runColumns+` FROM `+runFromTable+` WHERE r.session_id = ? ORDER BY r.started_at ASC`,
		sessionID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListSessions returns sessions matching the filter, rolled up with their runs'
// aggregates (RFC BE). The aggregation runs in a derived subquery so the
// session-level filters (tenant/user/agent/tag/title/pinned/archived) narrow the
// GROUP BY, and the derived filters (status + the last-activity time window)
// apply to the aggregate — the count and page queries share the exact filtered
// set. See store.SessionSummary for the derived Status + LastActivity semantics.
func (s *Store) ListSessions(ctx context.Context, f store.SessionFilter, limit, offset int) ([]store.SessionSummary, int64, error) {
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, store.MaxListLimit+1)
	if offset < 0 {
		offset = 0
	}

	var conds []string
	var args []any
	if f.TenantID != "" {
		conds = append(conds, "s.tenant_id = ?")
		args = append(args, f.TenantID)
	}
	if f.UserID != "" {
		conds = append(conds, "s.user_id = ?")
		args = append(args, f.UserID)
	}
	if f.AgentName != "" {
		conds = append(conds, "s.agent = ?")
		args = append(args, f.AgentName)
	}
	if c := excludeAgentsCond("s.agent", f.ExcludeAgents, &args); c != "" {
		conds = append(conds, c)
	}
	if !f.IncludeArchived {
		conds = append(conds, "s.archived_at IS NULL")
	}
	if f.IncludePinned {
		conds = append(conds, "s.pinned = 1")
	}
	if f.Tag != "" {
		// Substring match against the JSON-array text. The needle is the tag
		// JSON-encoded (store.EncodeTagMatch) so it matches the stored element
		// byte-for-byte even when the tag contains a quote/backslash (which
		// EncodeTags escapes); its surrounding quotes keep `"q3"` from matching
		// inside `"q3-plan"`; INSTR (not LIKE) avoids interpreting `%`/`_`.
		needle, err := store.EncodeTagMatch(f.Tag)
		if err != nil {
			return nil, 0, fmt.Errorf("encode tag filter: %w", err)
		}
		conds = append(conds, "INSTR(s.tags, ?) > 0")
		args = append(args, needle)
	}
	if f.TitleContains != "" {
		conds = append(conds, "INSTR(LOWER(s.title), LOWER(?)) > 0")
		args = append(args, f.TitleContains)
	}
	// RFC DI D5: a draft lives in its own session, which is not a chat until
	// the draft starts — leave it out rather than list a "configured" chat.
	if !f.IncludeConfigured {
		conds = append(conds, "NOT EXISTS (SELECT 1 FROM runs rd WHERE rd.session_id = s.id AND rd.status = 'configured')")
	}
	if f.Status != "" {
		conds = append(conds, sessionStatusExpr("s.id")+" = ?")
		args = append(args, string(f.Status))
	}
	if !f.From.IsZero() {
		conds = append(conds, "s.last_activity_at >= ?")
		args = append(args, f.From.UnixNano())
	}
	if !f.To.IsZero() {
		conds = append(conds, "s.last_activity_at <= ?")
		args = append(args, f.To.UnixNano())
	}
	if f.Cursor != "" {
		c, err := store.DecodeSessionCursor(f.Cursor)
		if err != nil {
			return nil, 0, err
		}
		conds = append(conds, "(s.pinned, s.last_activity_at, s.id) < (?, ?, ?)")
		args = append(args, boolToInt(c.Pinned), c.LastActivity.UnixNano(), c.ID)
		offset = 0
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}

	var total int64
	if f.Counts() {
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM (SELECT 1 FROM sessions s"+where+f.CountLimitSQL()+")", args...).Scan(&total); err != nil {
			return nil, 0, err
		}
	}

	// The runs are added up for the page's chats only.
	pageArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.db.QueryContext(ctx, `WITH page AS (
			SELECT s.id, s.tenant_id, s.agent, s.user_id, s.created_at,
			       s.title, s.description, s.tags, s.pinned, s.archived_at, s.summary, s.last_activity_at
			FROM sessions s`+where+`
			ORDER BY s.pinned DESC, s.last_activity_at DESC, s.id DESC LIMIT ? OFFSET ?
		)
		SELECT p.id, p.tenant_id, p.agent, p.user_id, p.created_at,
		       p.title, p.description, p.tags, p.pinned, p.archived_at, p.summary,
		       COUNT(r.id), COALESCE(SUM(r.input_tokens), 0), COALESCE(SUM(r.output_tokens), 0), COALESCE(SUM(r.cost), 0),
		       p.last_activity_at, `+sessionStatusExpr("p.id")+`
		FROM page p LEFT JOIN runs r ON r.session_id = p.id
		GROUP BY p.id
		ORDER BY p.pinned DESC, p.last_activity_at DESC, p.id DESC`,
		pageArgs...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	out := make([]store.SessionSummary, 0, limit)
	for rows.Next() {
		var ss store.SessionSummary
		var userID, title, description, tags, summary sql.NullString
		var createdNs, lastActNs int64
		var archivedNs sql.NullInt64
		var pinnedInt int64
		var statusStr string
		if err := rows.Scan(
			&ss.SessionID, &ss.TenantID, &ss.Agent, &userID, &createdNs,
			&title, &description, &tags, &pinnedInt, &archivedNs, &summary,
			&ss.RunCount, &ss.InputTokens, &ss.OutputTokens, &ss.Cost, &lastActNs, &statusStr,
		); err != nil {
			return nil, 0, err
		}
		ss.CreatedAt = time.Unix(0, createdNs)
		ss.LastActivity = time.Unix(0, lastActNs)
		if userID.Valid {
			ss.UserID = userID.String
		}
		if title.Valid {
			ss.Title = title.String
		}
		if description.Valid {
			ss.Description = description.String
		}
		if summary.Valid {
			ss.Summary = summary.String
		}
		if tags.Valid {
			decoded, derr := store.DecodeTags(tags.String)
			if derr != nil {
				return nil, 0, fmt.Errorf("decode session tags: %w", derr)
			}
			ss.Tags = decoded
		}
		ss.Pinned = pinnedInt != 0
		ss.Archived = archivedNs.Valid
		if statusStr != "" {
			ss.Status = store.RunStatus(statusStr)
		}
		out = append(out, ss)
	}
	return out, total, rows.Err()
}

// SubjectSessionIDs implements store.Store.
func (s *Store) SubjectSessionIDs(ctx context.Context, tenantID, userID, after string, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id FROM sessions WHERE tenant_id = ? AND user_id = ? AND id > ? ORDER BY id LIMIT ?`, tenantID, userID, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// sessionStatusExpr is the SQL for a chat's status: running while any of its
// runs is, else the latest run's, "" without runs.
func sessionStatusExpr(id string) string {
	return `(CASE WHEN EXISTS (SELECT 1 FROM runs r1 WHERE r1.session_id = ` + id + ` AND r1.status = 'running') THEN 'running'
		ELSE COALESCE((SELECT r2.status FROM runs r2 WHERE r2.session_id = ` + id + ` ORDER BY r2.started_at DESC LIMIT 1), '') END)`
}

// SetSessionMeta writes only the non-nil fields of the patch onto the session
// row (RFC BE). Returns *store.ErrNotFound when the session does not exist.
func (s *Store) SetSessionMeta(ctx context.Context, sessionID string, p store.SessionMetaPatch) error {
	now := time.Now().UnixNano()
	var sets []string
	var args []any
	if p.Title != nil {
		sets = append(sets, "title = ?")
		args = append(args, nilIfEmpty(*p.Title))
	}
	if p.Description != nil {
		sets = append(sets, "description = ?")
		args = append(args, nilIfEmpty(*p.Description))
	}
	if p.Summary != nil {
		// A summary write always stamps summary_updated_at (idempotent recap).
		sets = append(sets, "summary = ?", "summary_updated_at = ?")
		args = append(args, nilIfEmpty(*p.Summary), now)
	}
	if p.Tags != nil {
		encoded, err := store.EncodeTags(*p.Tags)
		if err != nil {
			return fmt.Errorf("encode session tags: %w", err)
		}
		sets = append(sets, "tags = ?")
		args = append(args, encoded)
	}
	if p.Pinned != nil {
		pv := int64(0)
		if *p.Pinned {
			pv = 1
		}
		sets = append(sets, "pinned = ?")
		args = append(args, pv)
	}
	if p.Archived != nil {
		if *p.Archived {
			sets = append(sets, "archived_at = ?")
			args = append(args, now)
		} else {
			sets = append(sets, "archived_at = NULL")
		}
	}
	if len(sets) == 0 {
		// Empty patch: still surface ErrNotFound for a missing session so the
		// caller sees consistent semantics.
		_, err := s.GetSession(ctx, sessionID)
		return err
	}
	args = append(args, sessionID)
	// #nosec G202 -- sets holds constant "col = ?" fragments; values are bound
	res, err := s.db.ExecContext(ctx,
		"UPDATE sessions SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return &store.ErrNotFound{Kind: "session", ID: sessionID}
	}
	return nil
}

// GetTranscript returns all events for a session, ordered by seq ascending.
func (s *Store) GetTranscript(ctx context.Context, sessionID string) ([]store.Event, error) {
	if _, err := s.GetSession(ctx, sessionID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT seq, run_id, ts, type, payload FROM events WHERE session_id = ? ORDER BY seq ASC`,
		sessionID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []store.Event
	for rows.Next() {
		var ev store.Event
		var ts int64
		if err := rows.Scan(&ev.Seq, &ev.RunID, &ts, &ev.Type, &ev.Payload); err != nil {
			return nil, err
		}
		ev.SessionID = sessionID
		ev.Timestamp = time.Unix(0, ts)
		out = append(out, ev)
	}
	return out, rows.Err()
}

// TranscriptRows implements store.Store.
func (s *Store) TranscriptRows(ctx context.Context, sessionID string, q store.TranscriptQuery) ([]store.Event, error) {
	return sqlshared.TranscriptRows(ctx, s.shared(), sessionID, q)
}

// GetRunEventsSince returns a run's events with seq > afterSeq, ordered by seq
// ascending, capped at limit. Incremental run-scoped read for the interactive
// SSE tail — indexed on events.run_id like GetLastEventForRun.
func (s *Store) GetRunEventsSince(ctx context.Context, runID string, afterSeq int64, limit int) ([]store.Event, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT seq, session_id, run_id, ts, type, payload
		 FROM events WHERE run_id = ? AND seq > ? ORDER BY seq ASC LIMIT ?`,
		runID, afterSeq, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []store.Event
	for rows.Next() {
		var ev store.Event
		var ts int64
		if err := rows.Scan(&ev.Seq, &ev.SessionID, &ev.RunID, &ts, &ev.Type, &ev.Payload); err != nil {
			return nil, err
		}
		ev.Timestamp = time.Unix(0, ts)
		out = append(out, ev)
	}
	return out, rows.Err()
}

// GetLastEventForRun returns the latest event by seq for the given
// run. Indexed by events.run_id under the existing schema; the
// composite (session_id, seq) index doesn't cover this query, but
// SQLite's automatic indexing on the run_id column is sufficient
// for the typical N<20 running-agents case.
func (s *Store) GetLastEventForRun(ctx context.Context, runID string) (store.Event, error) {
	var (
		ev store.Event
		ts int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT seq, session_id, run_id, ts, type, payload
		 FROM events WHERE run_id = ? ORDER BY seq DESC LIMIT 1`,
		runID,
	).Scan(&ev.Seq, &ev.SessionID, &ev.RunID, &ts, &ev.Type, &ev.Payload)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Event{}, &store.ErrNotFound{Kind: "event", ID: runID}
	}
	if err != nil {
		return store.Event{}, err
	}
	ev.Timestamp = time.Unix(0, ts)
	return ev, nil
}

// GetLastEventOfTypes is GetLastEventForRun restricted to the given types.
func (s *Store) GetLastEventOfTypes(ctx context.Context, runID string, types []string) (store.Event, error) {
	return s.GetLastEventOfTypesBefore(ctx, runID, types, math.MaxInt64)
}

// GetLastEventOfTypesBefore is GetLastEventOfTypes over events with seq < beforeSeq.
func (s *Store) GetLastEventOfTypesBefore(ctx context.Context, runID string, types []string, beforeSeq int64) (store.Event, error) {
	if len(types) == 0 {
		return store.Event{}, &store.ErrNotFound{Kind: "event", ID: runID}
	}
	args := make([]any, 0, len(types)+2)
	args = append(args, runID, beforeSeq)
	for _, t := range types {
		args = append(args, t)
	}
	var (
		ev store.Event
		ts int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT seq, session_id, run_id, ts, type, payload
		 FROM events WHERE run_id = ? AND seq < ? AND type IN (`+sqlitePlaceholders(len(types))+`)
		 ORDER BY seq DESC LIMIT 1`,
		args...,
	).Scan(&ev.Seq, &ev.SessionID, &ev.RunID, &ts, &ev.Type, &ev.Payload)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Event{}, &store.ErrNotFound{Kind: "event", ID: runID}
	}
	if err != nil {
		return store.Event{}, err
	}
	ev.Timestamp = time.Unix(0, ts)
	return ev, nil
}

// ListEvents serves the v0.8.21 audit view's cross-session query.
// Filter clauses are conditionally appended so unset dimensions don't
// constrain the index lookup. Total is computed via a sibling COUNT(*)
// over the same WHERE clause so pagination UIs can show "page N of M"
// without a separate API call.
func (s *Store) ListEvents(ctx context.Context, filter store.EventFilter, limit, offset int) ([]store.Event, int64, error) {
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, store.MaxListLimit+1)
	if offset < 0 {
		offset = 0
	}

	var (
		conds []string
		args  []any
	)
	// Columns are qualified with the `events.` table name so the optional
	// sessions JOIN below stays unambiguous (valid with or without the JOIN).
	if filter.Type != "" {
		conds = append(conds, "events.type = ?")
		args = append(args, filter.Type)
	}
	if !filter.From.IsZero() {
		conds = append(conds, "events.ts >= ?")
		args = append(args, filter.From.UnixNano())
	}
	if !filter.To.IsZero() {
		conds = append(conds, "events.ts <= ?")
		args = append(args, filter.To.UnixNano())
	}
	// RFC AS: tenant-scope via the owning session. events has no tenant column,
	// but events.session_id is NOT NULL → sessions.tenant_id is the event's
	// tenant. Empty TenantID = no filter (all tenants — the admin view).
	from := "events"
	if filter.TenantID != "" || filter.UserID != "" {
		from = "events JOIN sessions ON sessions.id = events.session_id"
	}
	if filter.TenantID != "" {
		conds = append(conds, "sessions.tenant_id = ?")
		args = append(args, filter.TenantID)
	}
	if filter.UserID != "" {
		conds = append(conds, "sessions.user_id = ?")
		args = append(args, filter.UserID)
	}
	if filter.Cursor != "" {
		c, err := store.DecodeEventCursor(filter.Cursor)
		if err != nil {
			return nil, 0, err
		}
		conds = append(conds, "(events.ts, events.seq) < (?, ?)")
		args = append(args, c.Timestamp.UnixNano(), c.Seq)
		offset = 0
	}
	where := ""
	if len(conds) > 0 {
		where = "WHERE " + strings.Join(conds, " AND ")
	}

	var total int64
	if filter.Counts() {
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM (SELECT 1 FROM "+from+" "+where+filter.CountLimitSQL()+")", args...).Scan(&total); err != nil {
			return nil, 0, err
		}
	}

	args = append(args, limit, offset)
	rows, err := s.db.QueryContext(ctx,
		"SELECT events.seq, events.session_id, events.run_id, events.ts, events.type, events.payload FROM "+from+" "+where+
			" ORDER BY events.ts DESC, events.seq DESC LIMIT ? OFFSET ?",
		args...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	out := make([]store.Event, 0, limit)
	for rows.Next() {
		var ev store.Event
		var ts int64
		if err := rows.Scan(&ev.Seq, &ev.SessionID, &ev.RunID, &ts, &ev.Type, &ev.Payload); err != nil {
			return nil, 0, err
		}
		ev.Timestamp = time.Unix(0, ts)
		out = append(out, ev)
	}
	return out, total, rows.Err()
}

// scanRun decodes one row from a runs SELECT into a store.Run. The
// SELECT column list MUST match the order in runColumns below.
//
// The trailing `agent` column comes from a LEFT JOIN onto sessions
// — sessions.agent is the YAML-declared agent name. NULL when the
// session row is missing (the JOIN drops the agent name silently
// rather than failing the read; the rest of the run row is still
// useful).
func scanRun(scanner interface{ Scan(...any) error }) (store.Run, error) {
	var r store.Run
	var startedNs, completedNs sql.NullInt64
	var lastHbNs sql.NullInt64
	var stopReason, model, provider, errMsg sql.NullString
	var agentID, parentAgentID, parentRunID, userID, userTier sql.NullString
	var agentDefID sql.NullString
	var pauseState sql.NullString
	var parentContext sql.NullString
	var idempotencyKey, deliveryAltKey sql.NullString
	var tenantID sql.NullString
	var interactive sql.NullInt64
	var operatorKeyRestricted sql.NullInt64
	var isolated sql.NullInt64
	var noUserScope sql.NullInt64
	var credentialLend sql.NullString
	var lendEligible sql.NullInt64
	var cost sql.NullFloat64
	var costCurrency, credentialSource, credentialScopeID sql.NullString
	var runConfig sql.NullString
	var result sql.NullString
	var sessAgent sql.NullString
	var status string
	if err := scanner.Scan(
		&r.ID, &r.SessionID, &status, &startedNs, &completedNs,
		&stopReason,
		&r.InputTokens, &r.OutputTokens, &r.CacheCreationTokens, &r.CacheReadTokens, &r.CacheWriteLongTokens,
		&model, &provider, &errMsg,
		&agentID, &parentAgentID, &parentRunID, &userID, &lastHbNs,
		&userTier,
		&agentDefID, &pauseState, &parentContext, &idempotencyKey, &deliveryAltKey, &tenantID,
		&interactive, &operatorKeyRestricted, &isolated, &noUserScope, &credentialLend, &lendEligible, &r.Retention,
		&cost, &costCurrency, &credentialSource, &credentialScopeID,
		&r.TraceID,
		&runConfig,
		&result,
		&sessAgent,
	); err != nil {
		return store.Run{}, err
	}
	r.Status = store.RunStatus(status)
	if startedNs.Valid {
		r.StartedAt = time.Unix(0, startedNs.Int64)
	}
	if completedNs.Valid {
		r.CompletedAt = time.Unix(0, completedNs.Int64)
	}
	if lastHbNs.Valid {
		r.LastHeartbeatAt = time.Unix(0, lastHbNs.Int64)
	}
	if stopReason.Valid {
		r.StopReason = stopReason.String
	}
	if model.Valid {
		r.Model = model.String
	}
	if provider.Valid {
		r.Provider = provider.String
	}
	if errMsg.Valid {
		r.ErrorMsg = errMsg.String
	}
	if agentID.Valid {
		r.AgentID = agentID.String
	}
	if parentAgentID.Valid {
		r.ParentAgentID = parentAgentID.String
	}
	if parentRunID.Valid {
		r.ParentRunID = parentRunID.String
	}
	if userID.Valid {
		r.UserID = userID.String
	}
	if userTier.Valid {
		r.UserTier = userTier.String
	}
	if agentDefID.Valid {
		r.AgentDefID = agentDefID.String
	}
	if pauseState.Valid {
		r.PauseState = pauseState.String
	}
	if parentContext.Valid {
		pc, err := store.DecodeParentContext(parentContext.String)
		if err != nil {
			return store.Run{}, fmt.Errorf("decode parent_context: %w", err)
		}
		r.ParentContext = pc
	}
	if idempotencyKey.Valid {
		r.IdempotencyKey = idempotencyKey.String
	}
	if deliveryAltKey.Valid {
		r.DeliveryAltKey = deliveryAltKey.String
	}
	if tenantID.Valid {
		r.TenantID = tenantID.String
	}
	r.Interactive = interactive.Valid && interactive.Int64 != 0
	r.OperatorKeyRestricted = operatorKeyRestricted.Valid && operatorKeyRestricted.Int64 != 0
	r.Isolated = isolated.Valid && isolated.Int64 != 0
	r.CredentialsNoUserScope = noUserScope.Valid && noUserScope.Int64 != 0
	r.CredentialLend = store.DecodeCredentialLend(credentialLend.String)
	r.LendEligible = lendEligible.Valid && lendEligible.Int64 != 0
	if cost.Valid {
		v := cost.Float64
		r.Cost = &v
	}
	if costCurrency.Valid {
		r.CostCurrency = costCurrency.String
	}
	if credentialSource.Valid {
		r.CredentialSource = credentialSource.String
	}
	if credentialScopeID.Valid {
		r.CredentialScopeID = credentialScopeID.String
	}
	// RFC DD: NULL on legacy rows and on runs that overrode nothing; resume
	// treats a nil record exactly as it did before the column existed.
	if runConfig.Valid && runConfig.String != "" {
		r.RunConfig = json.RawMessage(runConfig.String)
	}
	if result.Valid && result.String != "" {
		r.Result = json.RawMessage(result.String)
	}
	if sessAgent.Valid {
		r.Agent = sessAgent.String
	}
	return r, nil
}

// runColumns is the canonical SELECT column list paired with scanRun.
// Centralised so a future column addition is a one-line change.
//
// The `r.` / `s.` qualifiers + the trailing JOIN clause are required
// because of the sessions.agent column (denormalised onto Run.Agent
// at read time so callers don't have to fetch the session row
// separately). All callers MUST use `runFromTable` to reference the
// table (with its alias) so the qualifiers resolve.
const runColumns = `r.id, r.session_id, r.status, r.started_at, r.completed_at,
		r.stop_reason,
		r.input_tokens, r.output_tokens, r.cache_creation_tokens, r.cache_read_tokens, r.cache_write_long_tokens,
		r.model, r.provider, r.error,
		r.agent_id, r.parent_agent_id, r.parent_run_id, r.user_id, r.last_heartbeat_at,
		r.user_tier,
		r.agent_def_id, r.pause_state, r.parent_context, r.idempotency_key, r.delivery_alt_key, r.tenant_id,
		r.interactive, r.operator_key_restricted, r.isolated, r.credentials_no_user_scope, r.credential_lend, r.lend_eligible, r.retention,
		r.cost, r.cost_currency, r.credential_source, r.credential_scope_id,
		r.trace_id,
		r.run_config,
		r.result,
		s.agent`

// runFromTable is the canonical FROM clause paired with runColumns.
// Provides the `r` and `s` aliases that the column list references.
const runFromTable = `runs r LEFT JOIN sessions s ON r.session_id = s.id`

// GetRunByAgentID returns the most recently started run carrying the
// given agent_id, or *store.ErrNotFound. Multiple historical runs may
// share an agent_id (a caller reused it after the first terminated);
// we surface the latest, which is the one any cancel/status caller
// would mean.
func (s *Store) GetRunByAgentID(ctx context.Context, agentID string) (store.Run, error) {
	if agentID == "" {
		return store.Run{}, &store.ErrNotFound{Kind: "run", ID: agentID}
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+runColumns+` FROM `+runFromTable+` WHERE r.agent_id = ? ORDER BY r.started_at DESC LIMIT 1`,
		agentID,
	)
	r, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Run{}, &store.ErrNotFound{Kind: "run", ID: agentID}
	}
	return r, err
}

// RunByIdempotencyKey returns the run created with the given RFC H
// Decision 10 idempotency key. An empty key short-circuits to
// (Run{}, false, nil); a key with no matching row returns the same.
// The runs_idempotency_key partial unique index guarantees at most one
// match.
func (s *Store) RunByIdempotencyKey(ctx context.Context, key string) (store.Run, bool, error) {
	if key == "" {
		return store.Run{}, false, nil
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+runColumns+` FROM `+runFromTable+` WHERE r.idempotency_key = ? LIMIT 1`,
		key,
	)
	r, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Run{}, false, nil
	}
	if err != nil {
		return store.Run{}, false, fmt.Errorf("run by idempotency_key: %w", err)
	}
	return r, true, nil
}

// RunByDeliveryKeys returns the earliest-started run whose idempotency_key
// or delivery_alt_key is one of keys (see store.Store). Each column has a
// partial unique index the IN terms can use.
func (s *Store) RunByDeliveryKeys(ctx context.Context, keys []string) (store.Run, bool, error) {
	args := make([]any, 0, len(keys))
	for _, k := range keys {
		if k != "" {
			args = append(args, k)
		}
	}
	if len(args) == 0 {
		return store.Run{}, false, nil
	}
	in := "(" + strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + ")"
	// #nosec G202 -- runColumns/runFromTable are constants and in is a "?" placeholder list
	row := s.db.QueryRowContext(ctx,
		`SELECT `+runColumns+` FROM `+runFromTable+`
		 WHERE r.idempotency_key IN `+in+` OR r.delivery_alt_key IN `+in+`
		 ORDER BY r.started_at ASC, r.id ASC LIMIT 1`,
		append(args, args...)...,
	)
	r, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Run{}, false, nil
	}
	if err != nil {
		return store.Run{}, false, fmt.Errorf("run by delivery keys: %w", err)
	}
	return r, true, nil
}

// GetRun returns one row by run_id (the primary key on runs).
func (s *Store) GetRun(ctx context.Context, runID string) (store.Run, error) {
	if runID == "" {
		return store.Run{}, &store.ErrNotFound{Kind: "run", ID: runID}
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+runColumns+` FROM `+runFromTable+` WHERE r.id = ?`,
		runID,
	)
	r, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Run{}, &store.ErrNotFound{Kind: "run", ID: runID}
	}
	if err != nil {
		// Match postgres adapter's wrapping shape — without this, raw
		// database/sql errors leak through to the tool layer with no
		// "get run" context, and the two adapters diverge in their
		// error message format.
		return store.Run{}, fmt.Errorf("get run: %w", err)
	}
	return r, nil
}

// ListUsers returns one row per distinct user_id with summary stats.
// Drives the v0.7.3 Web UI user picker.
//
// SQLite COUNT(CASE WHEN ...) is the conventional shape for grouped
// counts by category; both backends produce identical row sets.
func (s *Store) ListUsers(ctx context.Context, tenantID string) ([]store.UserSummary, error) {
	// tenantID "" = all tenants; otherwise scope to the denormalised
	// runs.tenant_id (RFC L per-tenant workspace + super-admin focus).
	q := `
		SELECT
			user_id,
			COUNT(CASE WHEN status = 'running' THEN 1 END) AS running_count,
			COUNT(*) AS total_count,
			MAX(started_at) AS last_started_at
		FROM runs
		WHERE user_id IS NOT NULL AND user_id != ''`
	args := []any{}
	if tenantID != "" {
		q += ` AND tenant_id = ?`
		args = append(args, tenantID)
	}
	q += `
		GROUP BY user_id
		ORDER BY last_started_at DESC
		LIMIT 200`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.UserSummary
	for rows.Next() {
		var u store.UserSummary
		var lastNanos int64
		if err := rows.Scan(&u.UserID, &u.RunningCount, &u.TotalCount, &lastNanos); err != nil {
			return nil, err
		}
		u.LastStartedAt = time.Unix(0, lastNanos).UTC()
		out = append(out, u)
	}
	return out, rows.Err()
}

// ListActiveRunsByUser returns the first page of ListRunsByUser: up to 100
// runs for userID, newest first. See store.Store.
func (s *Store) ListActiveRunsByUser(ctx context.Context, tenantID, userID string, statuses ...store.RunStatus) ([]store.Run, error) {
	runs, _, err := s.ListRunsByUser(ctx, tenantID, userID, statuses, 100, "")
	return runs, err
}

// ListRunsByUser returns userID's runs in (started_at, id) DESC order, one
// keyset page at a time. See store.Store.
func (s *Store) ListRunsByUser(ctx context.Context, tenantID, userID string, statuses []store.RunStatus, limit int, cursor string) ([]store.Run, string, error) {
	if userID == "" {
		return nil, "", nil
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	where := `r.user_id = ?`
	args := []any{userID}
	if tenantID != "" {
		where += ` AND r.tenant_id = ?`
		args = append(args, tenantID)
	}
	if in := store.RunStatusFilter(statuses); len(in) > 0 {
		where += ` AND r.status IN (?` + strings.Repeat(`, ?`, len(in)-1) + `)`
		for _, st := range in {
			args = append(args, st)
		}
	}
	if cursor != "" {
		before, beforeID, err := store.DecodeRunCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		where += ` AND (r.started_at, r.id) < (?, ?)`
		args = append(args, before.UnixNano(), beforeID)
	}
	// One extra row says whether another page follows.
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runColumns+` FROM `+runFromTable+` WHERE `+where+` ORDER BY r.started_at DESC, r.id DESC LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, "", fmt.Errorf("list runs by user: %w", err)
	}
	defer rows.Close()
	var out []store.Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[len(out)-1]
		next = store.EncodeRunCursor(last.StartedAt, last.ID)
	}
	return out, next, nil
}

// ListWalks returns team walks' own runs in (started_at, id) DESC order, one
// keyset page at a time. See store.Store.
func (s *Store) ListWalks(ctx context.Context, f store.WalkFilter, limit int, cursor string) ([]store.Run, string, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	where := `r.walk_team IS NOT NULL`
	var args []any
	for _, eq := range []struct{ column, value string }{
		{"tenant_id", f.TenantID}, {"walk_team", f.Team},
	} {
		if eq.value != "" {
			where += ` AND r.` + eq.column + ` = ?`
			args = append(args, eq.value)
		}
	}
	if f.UserID != "" {
		who := `r.user_id = ?`
		args = append(args, f.UserID)
		for _, l := range f.OrLabels {
			switch {
			case l.Name == "":
				who += ` OR r.walk_labels IS NOT NULL`
			case l.Value == "":
				who += ` OR json_type(r.walk_labels, ?) IS NOT NULL`
				args = append(args, `$."`+l.Name+`"`)
			default:
				who += ` OR json_extract(r.walk_labels, ?) = ?`
				args = append(args, `$."`+l.Name+`"`, l.Value)
			}
		}
		where += ` AND (` + who + `)`
	}
	// A label name may hold a dot, so its key is quoted in the path. The name
	// is checked where the filter enters and is a bound value here.
	for _, name := range slices.Sorted(maps.Keys(f.Labels)) {
		where += ` AND json_extract(r.walk_labels, ?) = ?`
		args = append(args, `$."`+name+`"`, f.Labels[name])
	}
	for _, eq := range []struct{ key, value string }{
		{"chunk_id", f.BoardChunkID}, {"scope", f.BoardScope},
	} {
		if eq.value != "" {
			// CASE, so json_extract never sees a record that is not JSON.
			where += ` AND CASE WHEN json_valid(r.run_config) THEN json_extract(r.run_config, '$.team.board.` + eq.key + `') END = ?`
			args = append(args, eq.value)
		}
	}
	if in := store.RunStatusFilter(f.Statuses); len(in) > 0 {
		where += ` AND r.status IN (?` + strings.Repeat(`, ?`, len(in)-1) + `)`
		for _, st := range in {
			args = append(args, st)
		}
	}
	if cursor != "" {
		before, beforeID, err := store.DecodeRunCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		where += ` AND (r.started_at, r.id) < (?, ?)`
		args = append(args, before.UnixNano(), beforeID)
	}
	// One extra row says whether another page follows.
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runColumns+` FROM `+runFromTable+` WHERE `+where+` ORDER BY r.started_at DESC, r.id DESC LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, "", fmt.Errorf("list walks: %w", err)
	}
	defer rows.Close()
	var out []store.Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[len(out)-1]
		next = store.EncodeRunCursor(last.StartedAt, last.ID)
	}
	return out, next, nil
}

// ListRunningRunsOfWalks: see store.Store.
func (s *Store) ListRunningRunsOfWalks(ctx context.Context, walkIDs []string, limit int) ([]store.Run, bool, error) {
	if len(walkIDs) == 0 {
		return nil, false, nil
	}
	ids, err := json.Marshal(walkIDs)
	if err != nil {
		return nil, false, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runColumns+` FROM `+runFromTable+`
		 WHERE (r.id IN (SELECT value FROM json_each(?)) OR r.walk_id IN (SELECT value FROM json_each(?)))
		   AND r.status = ?
		 ORDER BY r.started_at ASC, r.id ASC LIMIT ?`,
		string(ids), string(ids), string(store.RunRunning), limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("list running runs of walks: %w", err)
	}
	defer rows.Close()
	var out []store.Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, false, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// ListRunsByWalk returns a walk's own run and its members in (started_at, id)
// order, one keyset page at a time. See store.Store.
func (s *Store) ListRunsByWalk(ctx context.Context, tenantID, walkID string, limit int, cursor string) ([]store.Run, string, error) {
	if walkID == "" {
		return nil, "", nil
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	where := `(r.id = ? OR r.walk_id = ?)`
	args := []any{walkID, walkID}
	if tenantID != "" {
		where += ` AND r.tenant_id = ?`
		args = append(args, tenantID)
	}
	if cursor != "" {
		after, afterID, err := store.DecodeRunCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		where += ` AND (r.started_at, r.id) > (?, ?)`
		args = append(args, after.UnixNano(), afterID)
	}
	// One extra row says whether another page follows.
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runColumns+` FROM `+runFromTable+` WHERE `+where+` ORDER BY r.started_at ASC, r.id ASC LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, "", fmt.Errorf("list runs by walk: %w", err)
	}
	defer rows.Close()
	var out []store.Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[len(out)-1]
		next = store.EncodeRunCursor(last.StartedAt, last.ID)
	}
	return out, next, nil
}

// ListChildRuns returns a run's direct children in (started_at, id) order, one
// keyset page at a time. See store.Store.
func (s *Store) ListChildRuns(ctx context.Context, tenantID, parentRunID string, limit int, cursor string) ([]store.Run, string, error) {
	if parentRunID == "" {
		return nil, "", nil
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	where := `r.parent_run_id = ?`
	args := []any{parentRunID}
	if tenantID != "" {
		where += ` AND r.tenant_id = ?`
		args = append(args, tenantID)
	}
	if cursor != "" {
		after, afterID, err := store.DecodeRunCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		where += ` AND (r.started_at, r.id) > (?, ?)`
		args = append(args, after.UnixNano(), afterID)
	}
	// One extra row says whether another page follows.
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runColumns+` FROM `+runFromTable+` WHERE `+where+` ORDER BY r.started_at ASC, r.id ASC LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, "", fmt.Errorf("list child runs: %w", err)
	}
	defer rows.Close()
	var out []store.Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[len(out)-1]
		next = store.EncodeRunCursor(last.StartedAt, last.ID)
	}
	return out, next, nil
}

// ListRunsByParentAgentID returns the runs whose parent_agent_id
// matches. Drives cascade-cancel discovery (every direct child of a
// parent agent_id). Recursion (grandchildren) is the caller's job —
// keeps this query simple and lets the cancel handler walk the tree
// however it wants.
func (s *Store) ListRunsByParentAgentID(ctx context.Context, parentAgentID string) ([]store.Run, error) {
	if parentAgentID == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runColumns+` FROM `+runFromTable+` WHERE r.parent_agent_id = ? ORDER BY r.started_at ASC`,
		parentAgentID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListRunsByParentRunID returns the runs whose parent_run_id matches: a
// run's direct children, including a team walk's members, which name the
// walk as their parent run but its starter as their parent agent.
func (s *Store) ListRunsByParentRunID(ctx context.Context, parentRunID string) ([]store.Run, error) {
	if parentRunID == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runColumns+` FROM `+runFromTable+` WHERE r.parent_run_id = ? ORDER BY r.started_at ASC`,
		parentRunID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpdateHeartbeat sets last_heartbeat_at to the current time.
// store.ErrRunNotRunning for runs that aren't currently running (the WHERE guard prevents a slow
// hb update from un-finishing a terminal run that just got cancelled).
func (s *Store) UpdateHeartbeat(ctx context.Context, runID string) error {
	if runID == "" {
		return nil
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE runs SET last_heartbeat_at = ? WHERE id = ? AND status = ?`,
		time.Now().UnixNano(), runID, string(store.RunRunning),
	)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return store.ErrRunNotRunning
}

// sweepStaleRunsSQL spells the status as a literal, not a parameter: the
// partial index runs_running serves only a query whose text implies its WHERE.
const sweepStaleRunsSQL = `UPDATE runs SET
	status = ?,
	completed_at = ?,
	error = ?,
	stop_reason = ?
 WHERE status = 'running'
   -- F42 / RFC X Phase 2: a paused/pausing run is INTENTIONALLY parked
   -- (no heartbeat by design), not crashed — never sweep it stale. A
   -- snapshotted+restored paused run carries an old started_at + NULL
   -- heartbeat; without this guard the sweeper would kill it before
   -- resume re-dispatches it.
   AND COALESCE(pause_state, 'running') NOT IN ('paused', 'pausing')
   AND (
	 (last_heartbeat_at IS NOT NULL AND last_heartbeat_at < ?)
	 OR (last_heartbeat_at IS NULL AND started_at < ?)
   )`

// SweepStaleRuns implements store.Store. Runs whose last_heartbeat_at
// is older than cutoff (or whose started_at is older than cutoff and
// who never heartbeated) are flipped to status="failed" with
// error="heartbeat timeout". Single atomic UPDATE so concurrent
// sweepers race correctly.
func (s *Store) SweepStaleRuns(ctx context.Context, cutoff time.Time) (int, error) {
	cutoffNs := cutoff.UnixNano()
	completedNs := time.Now().UnixNano()
	res, err := s.db.ExecContext(ctx,
		sweepStaleRunsSQL,
		string(store.RunFailed), completedNs,
		"heartbeat timeout", "heartbeat_timeout",
		cutoffNs, cutoffNs,
	)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		// Some drivers don't report RowsAffected; this isn't fatal —
		// the UPDATE landed, we just don't know the count. Return 0.
		return 0, nil
	}
	return int(n), nil
}

// SetRunPauseState implements store.Store. Validates the state at the
// boundary (refuses anything outside the PauseState* constants) and
// writes runs.pause_state. Returns *ErrNotFound when no row matches.
// SetRunModel implements store.Store.
func (s *Store) SetRunModel(ctx context.Context, runID, providerID, model string) error {
	if runID == "" {
		return fmt.Errorf("set run model: run_id required")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE runs SET provider = ?, model = ? WHERE id = ?`,
		nilIfEmpty(providerID), nilIfEmpty(model), runID)
	if err != nil {
		return fmt.Errorf("set run model: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return &store.ErrNotFound{Kind: "run", ID: runID}
	}
	return nil
}

// SetRunConfigCAS implements store.Store. A NULL column and an empty prev
// both read as "": a record that was never written matches a caller that read
// none.
func (s *Store) SetRunConfigCAS(ctx context.Context, runID string, prev, next json.RawMessage) (bool, error) {
	if runID == "" {
		return false, fmt.Errorf("set run config: run_id required")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE runs SET run_config = ? WHERE id = ? AND COALESCE(run_config, '') = ?`,
		nilIfEmptyRaw(next), runID, string(prev))
	if err != nil {
		return false, fmt.Errorf("set run config: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return true, nil
	}
	var one int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM runs WHERE id = ?`, runID).Scan(&one); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, &store.ErrNotFound{Kind: "run", ID: runID}
		}
		return false, fmt.Errorf("set run config: %w", err)
	}
	return false, nil
}

// FailLostNoTraceRuns implements store.Store. SQLite is one process, with no
// replica_id on runs: every such run is this process's, so replicaID is unused.
func (s *Store) FailLostNoTraceRuns(ctx context.Context, _ string, startedBefore time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE runs SET
			status = ?,
			completed_at = ?,
			error = 'error class: not_resumable',
			stop_reason = 'not_resumable',
			idempotency_key = NULL
		 WHERE status = ?
		   AND retention = 'none'
		   AND started_at < ?`,
		string(store.RunFailed), time.Now().UnixNano(), string(store.RunRunning), startedBefore.UnixNano(),
	)
	if err != nil {
		return 0, fmt.Errorf("fail lost no-trace runs: %w", err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// SetRunReplica implements store.Store. SQLite's runs table has no replica_id
// column: a single-file store is a single-replica deployment, so there is
// nothing to route to and nothing to record.
func (s *Store) SetRunReplica(context.Context, string, string) error { return nil }

func (s *Store) SetRunPauseState(ctx context.Context, runID, state string) error {
	switch state {
	case store.PauseStateRunning, store.PauseStatePausing, store.PauseStatePaused:
	default:
		return fmt.Errorf("set run pause_state: unknown state %q", state)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE runs SET pause_state = ? WHERE id = ?`, state, runID)
	if err != nil {
		return fmt.Errorf("set run pause_state: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		// Driver doesn't report RowsAffected — assume the UPDATE landed
		// (the alternative is double-write on retry which is worse).
		return nil
	}
	if n == 0 {
		return &store.ErrNotFound{Kind: "run", ID: runID}
	}
	return nil
}

// ClaimPausedRun implements store.Store.
func (s *Store) ClaimPausedRun(ctx context.Context, runID string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE runs SET pause_state = ? WHERE id = ? AND pause_state = ? AND status = 'running'`,
		store.PauseStateRunning, runID, store.PauseStatePaused)
	if err != nil {
		return false, fmt.Errorf("claim paused run: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claim paused run: %w", err)
	}
	return n == 1, nil
}

// UnclaimPausedRun implements store.Store.
func (s *Store) UnclaimPausedRun(ctx context.Context, runID string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE runs SET pause_state = ? WHERE id = ? AND pause_state = ? AND status = 'running'`,
		store.PauseStatePaused, runID, store.PauseStateRunning)
	if err != nil {
		return false, fmt.Errorf("unclaim paused run: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("unclaim paused run: %w", err)
	}
	return n == 1, nil
}

// TakeRunUserSlot implements store.Store. Two compare-and-sets, so each of a
// held and an unrecorded slot is reported to one caller only.
func (s *Store) TakeRunUserSlot(ctx context.Context, runID string) (store.RunUserSlot, error) {
	for _, step := range []struct {
		where string
		found store.RunUserSlot
	}{
		{`user_slot = 1`, store.RunUserSlotHeld},
		{`user_slot IS NULL`, store.RunUserSlotUnrecorded},
	} {
		// #nosec G202 -- step.where is one of the two constant predicates in the loop above
		res, err := s.db.ExecContext(ctx, `UPDATE runs SET user_slot = 0 WHERE id = ? AND `+step.where, runID)
		if err != nil {
			return store.RunUserSlotNone, fmt.Errorf("take run user slot: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return store.RunUserSlotNone, fmt.Errorf("take run user slot: %w", err)
		}
		if n == 1 {
			return step.found, nil
		}
	}
	return store.RunUserSlotNone, nil
}

// MarkRunUserSlot implements store.Store.
func (s *Store) MarkRunUserSlot(ctx context.Context, runID string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE runs SET user_slot = 1 WHERE id = ?`, runID); err != nil {
		return fmt.Errorf("mark run user slot: %w", err)
	}
	return nil
}

// SetRunTraceID implements store.Store.
func (s *Store) SetRunTraceID(ctx context.Context, runID, traceID string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE runs SET trace_id = ? WHERE id = ?`, traceID, runID); err != nil {
		return fmt.Errorf("set run trace id: %w", err)
	}
	return nil
}

// FindLiveAgentRun implements store.Store.
func (s *Store) FindLiveAgentRun(ctx context.Context, tenantID, userID, agent string) (store.LiveAgentRun, bool, error) {
	var out store.LiveAgentRun
	var pause sql.NullString
	var active int64
	err := s.db.QueryRowContext(ctx,
		`SELECT r.id, r.pause_state, COALESCE(r.last_heartbeat_at, r.started_at) AS active
		   FROM runs r JOIN sessions s ON r.session_id = s.id
		  WHERE r.user_id = ? AND COALESCE(r.tenant_id, '') = ? AND s.agent = ?
		    AND r.parent_run_id IS NULL AND r.status = 'running'
		  ORDER BY (COALESCE(r.pause_state, '') = ?) ASC, active DESC
		  LIMIT 1`,
		userID, tenantID, agent, store.PauseStatePaused,
	).Scan(&out.ID, &pause, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return store.LiveAgentRun{}, false, nil
	}
	if err != nil {
		return store.LiveAgentRun{}, false, fmt.Errorf("find live agent run: %w", err)
	}
	out.PauseState = pause.String
	out.LastActiveAt = time.Unix(0, active)
	return out, true, nil
}

// ListPausedRuns implements store.Store. Returns runs at pause_state =
// 'paused' (NOT 'pausing' — the column distinguishes in-flight pause
// transitions from at-rest paused state). Ordered by started_at ASC
// so resume processes oldest pauses first.
func (s *Store) ListPausedRuns(ctx context.Context) ([]store.Run, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runColumns+` FROM `+runFromTable+`
		 WHERE r.pause_state = ? AND r.status = 'running'
		 ORDER BY r.started_at ASC`,
		store.PauseStatePaused,
	)
	if err != nil {
		return nil, fmt.Errorf("list paused runs: %w", err)
	}
	defer rows.Close()
	var out []store.Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- v0.8.17 Pause/Resume/Snapshot — Snapshot storage (PR 2) ----

// SnapshotCreate inserts one row. Returns *store.ErrConflict when the
// id collides with an existing row (caller's id allocation is the
// source of truth; UUID-shaped IDs make this rare in practice).
func (s *Store) SnapshotCreate(ctx context.Context, row store.SnapshotRow) error {
	if row.ID == "" {
		return fmt.Errorf("snapshot create: id required")
	}
	if len(row.JSONContent) == 0 {
		return fmt.Errorf("snapshot create: json_content required")
	}
	createdAt := row.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	var label any
	if row.Label != "" {
		label = row.Label
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO snapshots(id, created_at, label, schema_version, byte_size, json_content)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		row.ID, createdAt.UnixNano(), label, row.SchemaVersion, row.ByteSize, string(row.JSONContent),
	)
	if err != nil {
		// SQLite's UNIQUE-constraint-violation surfaces as a string;
		// match defensively rather than depending on driver-specific
		// error types. The PK violation is the only conflict path
		// snapshots can take (no other UNIQUE constraints exist).
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return &store.ErrConflict{Kind: "snapshot", ID: row.ID}
		}
		return fmt.Errorf("snapshot create: %w", err)
	}
	return nil
}

// SnapshotGet returns the full snapshot row including the JSON
// payload. Returns *store.ErrNotFound when no row matches.
func (s *Store) SnapshotGet(ctx context.Context, id string) (store.SnapshotRow, error) {
	if id == "" {
		return store.SnapshotRow{}, &store.ErrNotFound{Kind: "snapshot", ID: id}
	}
	var (
		row         store.SnapshotRow
		createdNs   int64
		label       sql.NullString
		jsonContent string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT id, created_at, label, schema_version, byte_size, json_content
		 FROM snapshots WHERE id = ?`, id,
	).Scan(&row.ID, &createdNs, &label, &row.SchemaVersion, &row.ByteSize, &jsonContent)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.SnapshotRow{}, &store.ErrNotFound{Kind: "snapshot", ID: id}
		}
		return store.SnapshotRow{}, fmt.Errorf("snapshot get: %w", err)
	}
	row.CreatedAt = time.Unix(0, createdNs)
	if label.Valid {
		row.Label = label.String
	}
	row.JSONContent = []byte(jsonContent)
	return row, nil
}

// SnapshotList returns metadata projections (no JSON payload),
// optionally filtered by case-insensitive label substring and capped
// at limit (0 = no cap; recommend bounding at the handler layer).
func (s *Store) SnapshotList(ctx context.Context, labelContains string, limit int) ([]store.SnapshotListEntry, error) {
	var (
		rows *sql.Rows
		err  error
	)
	query := `SELECT id, created_at, label, schema_version, byte_size
	          FROM snapshots `
	args := []any{}
	if labelContains != "" {
		// LOWER + LIKE for case-insensitive substring match. The
		// %...% wildcards on both sides — operators search for
		// label fragments without needing to know exact case.
		query += `WHERE LOWER(COALESCE(label, '')) LIKE LOWER(?) `
		args = append(args, "%"+labelContains+"%")
	}
	query += `ORDER BY created_at DESC`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err = s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("snapshot list: %w", err)
	}
	defer rows.Close()
	var out []store.SnapshotListEntry
	for rows.Next() {
		var (
			e         store.SnapshotListEntry
			createdNs int64
			label     sql.NullString
		)
		if err := rows.Scan(&e.ID, &createdNs, &label, &e.SchemaVersion, &e.ByteSize); err != nil {
			return nil, fmt.Errorf("snapshot list scan: %w", err)
		}
		e.CreatedAt = time.Unix(0, createdNs)
		if label.Valid {
			e.Label = label.String
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotDelete removes one row by id. Returns true when a row was
// removed; false when nothing matched (idempotent — the operator
// scripting `loomcycle snapshot delete` repeatedly never errors).
func (s *Store) SnapshotDelete(ctx context.Context, id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM snapshots WHERE id = ?`, id)
	if err != nil {
		return false, fmt.Errorf("snapshot delete: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		// Driver doesn't report; assume delete landed (the operator
		// retry will idempotently see 0 rows on the next call).
		return true, nil
	}
	return n > 0, nil
}

// ---- v0.8.17 Snapshot capture — bulk readers (PR 2.3a) ----

// SnapshotReadAgentDefs implements store.Store.
func (s *Store) SnapshotReadAgentDefs(ctx context.Context) ([]store.AgentDefRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT def_id, name, version, parent_def_id, definition, description,
		        created_at, created_by_agent_id, created_by_run_id,
		        retired, bootstrapped_from_static, tenant_id, operator_authored, code_author_class
		 FROM agent_defs
		 ORDER BY tenant_id ASC, name ASC, version ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("snapshot read agent_defs: %w", err)
	}
	defer rows.Close()
	var out []store.AgentDefRow
	for rows.Next() {
		var (
			r            store.AgentDefRow
			createdNs    int64
			parentDefID  sql.NullString
			description  sql.NullString
			createdBy    sql.NullString
			createdRun   sql.NullString
			definition   string
			retiredInt   int
			bootstrap    int
			operatorAuth int
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version, &parentDefID,
			&definition, &description,
			&createdNs, &createdBy, &createdRun,
			&retiredInt, &bootstrap, &r.TenantID, &operatorAuth, &r.CodeAuthorClass,
		); err != nil {
			return nil, fmt.Errorf("scan agent_def: %w", err)
		}
		r.Definition = json.RawMessage(definition)
		r.CreatedAt = time.Unix(0, createdNs)
		if parentDefID.Valid {
			r.ParentDefID = parentDefID.String
		}
		if description.Valid {
			r.Description = description.String
		}
		if createdBy.Valid {
			r.CreatedByAgentID = createdBy.String
		}
		if createdRun.Valid {
			r.CreatedByRunID = createdRun.String
		}
		r.Retired = retiredInt != 0
		r.OperatorAuthored = operatorAuth != 0
		r.BootstrappedFromStatic = bootstrap != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// SnapshotReadAgentDefActive implements store.Store.
func (s *Store) SnapshotReadAgentDefActive(ctx context.Context) ([]store.AgentDefActiveEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name, def_id, promoted_at, promoted_by_agent_id, tenant_id,
		        promoter_subject, promoter_class
		 FROM agent_def_active
		 ORDER BY tenant_id ASC, name ASC`)
	if err != nil {
		return nil, fmt.Errorf("snapshot read agent_def_active: %w", err)
	}
	defer rows.Close()
	var out []store.AgentDefActiveEntry
	for rows.Next() {
		var (
			e          store.AgentDefActiveEntry
			promotedNs int64
			promoter   sql.NullString
			pSubject   sql.NullString
			pClass     sql.NullString
		)
		if err := rows.Scan(&e.Name, &e.DefID, &promotedNs, &promoter, &e.TenantID, &pSubject, &pClass); err != nil {
			return nil, fmt.Errorf("scan agent_def_active: %w", err)
		}
		e.PromotedAt = time.Unix(0, promotedNs)
		if promoter.Valid {
			e.PromotedByAgentID = promoter.String
		}
		if e.Promoter, err = sqlshared.DefPromoterFromColumns(pSubject.Valid, pSubject.String, pClass.Valid, pClass.String); err != nil {
			return nil, fmt.Errorf("agent_def_active %q: %w", e.Name, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotReadSkillDefs implements store.Store. Mirror of
// SnapshotReadAgentDefs against the skill_defs table.
func (s *Store) SnapshotReadSkillDefs(ctx context.Context) ([]store.SkillDefRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT def_id, name, version, parent_def_id, definition, description,
		        created_at, created_by_agent_id, created_by_run_id,
		        retired, bootstrapped_from_static, tenant_id
		 FROM skill_defs
		 ORDER BY tenant_id ASC, name ASC, version ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("snapshot read skill_defs: %w", err)
	}
	defer rows.Close()
	var out []store.SkillDefRow
	for rows.Next() {
		var (
			r           store.SkillDefRow
			createdNs   int64
			parentDefID sql.NullString
			description sql.NullString
			createdBy   sql.NullString
			createdRun  sql.NullString
			definition  string
			retiredInt  int
			bootstrap   int
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version, &parentDefID,
			&definition, &description,
			&createdNs, &createdBy, &createdRun,
			&retiredInt, &bootstrap, &r.TenantID,
		); err != nil {
			return nil, fmt.Errorf("scan skill_def: %w", err)
		}
		r.Definition = json.RawMessage(definition)
		r.CreatedAt = time.Unix(0, createdNs)
		if parentDefID.Valid {
			r.ParentDefID = parentDefID.String
		}
		if description.Valid {
			r.Description = description.String
		}
		if createdBy.Valid {
			r.CreatedByAgentID = createdBy.String
		}
		if createdRun.Valid {
			r.CreatedByRunID = createdRun.String
		}
		r.Retired = retiredInt != 0
		r.BootstrappedFromStatic = bootstrap != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// SnapshotReadSkillDefActive implements store.Store.
func (s *Store) SnapshotReadSkillDefActive(ctx context.Context) ([]store.SkillDefActiveEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name, def_id, promoted_at, promoted_by_agent_id, tenant_id,
		        promoter_subject, promoter_class
		 FROM skill_def_active
		 ORDER BY tenant_id ASC, name ASC`)
	if err != nil {
		return nil, fmt.Errorf("snapshot read skill_def_active: %w", err)
	}
	defer rows.Close()
	var out []store.SkillDefActiveEntry
	for rows.Next() {
		var (
			e          store.SkillDefActiveEntry
			promotedNs int64
			promoter   sql.NullString
			pSubject   sql.NullString
			pClass     sql.NullString
		)
		if err := rows.Scan(&e.Name, &e.DefID, &promotedNs, &promoter, &e.TenantID, &pSubject, &pClass); err != nil {
			return nil, fmt.Errorf("scan skill_def_active: %w", err)
		}
		e.PromotedAt = time.Unix(0, promotedNs)
		if promoter.Valid {
			e.PromotedByAgentID = promoter.String
		}
		if e.Promoter, err = sqlshared.DefPromoterFromColumns(pSubject.Valid, pSubject.String, pClass.Valid, pClass.String); err != nil {
			return nil, fmt.Errorf("skill_def_active %q: %w", e.Name, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotReadTeamDefs implements store.Store. Mirror of
// SnapshotReadSkillDefs against the teamdefs table.
func (s *Store) SnapshotReadTeamDefs(ctx context.Context) ([]store.TeamDefRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT def_id, name, version, parent_def_id, definition, description,
		        created_at, created_by_agent_id, created_by_run_id,
		        retired, bootstrapped_from_static, tenant_id, content_sha256,
		        operator_authored, code_author_class
		 FROM teamdefs
		 ORDER BY tenant_id ASC, name ASC, version ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("snapshot read teamdefs: %w", err)
	}
	defer rows.Close()
	var out []store.TeamDefRow
	for rows.Next() {
		var (
			r           store.TeamDefRow
			createdNs   int64
			parentDefID sql.NullString
			description sql.NullString
			createdBy   sql.NullString
			createdRun  sql.NullString
			definition  string
			retiredInt  int
			bootstrap   int
			contentSHA  sql.NullString
			operatorAut int
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version, &parentDefID,
			&definition, &description,
			&createdNs, &createdBy, &createdRun,
			&retiredInt, &bootstrap, &r.TenantID, &contentSHA,
			&operatorAut, &r.CodeAuthorClass,
		); err != nil {
			return nil, fmt.Errorf("scan team_def: %w", err)
		}
		if contentSHA.Valid {
			r.ContentSHA256 = contentSHA.String
		}
		r.OperatorAuthored = operatorAut != 0
		r.Definition = json.RawMessage(definition)
		r.CreatedAt = time.Unix(0, createdNs)
		if parentDefID.Valid {
			r.ParentDefID = parentDefID.String
		}
		if description.Valid {
			r.Description = description.String
		}
		if createdBy.Valid {
			r.CreatedByAgentID = createdBy.String
		}
		if createdRun.Valid {
			r.CreatedByRunID = createdRun.String
		}
		r.Retired = retiredInt != 0
		r.BootstrappedFromStatic = bootstrap != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// SnapshotReadTeamDefActive implements store.Store.
func (s *Store) SnapshotReadTeamDefActive(ctx context.Context) ([]store.TeamDefActiveEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name, def_id, promoted_at, promoted_by_agent_id, tenant_id,
		        promoter_operator_key_restricted, promoter_isolated, promoter_acl_owner, promoter_class
		 FROM teamdef_active
		 ORDER BY tenant_id ASC, name ASC`)
	if err != nil {
		return nil, fmt.Errorf("snapshot read teamdef_active: %w", err)
	}
	defer rows.Close()
	var out []store.TeamDefActiveEntry
	for rows.Next() {
		var (
			e              store.TeamDefActiveEntry
			promotedNs     int64
			promoter       sql.NullString
			opKey, isolate sql.NullBool
			aclOwner       sql.NullString
			class          sql.NullString
		)
		if err := rows.Scan(&e.Name, &e.DefID, &promotedNs, &promoter, &e.TenantID, &opKey, &isolate, &aclOwner, &class); err != nil {
			return nil, fmt.Errorf("scan teamdef_active: %w", err)
		}
		e.PromotedAt = time.Unix(0, promotedNs)
		if promoter.Valid {
			e.PromotedByAgentID = promoter.String
		}
		if e.Promoter, err = teamDefPromoterFromColumns(opKey, isolate, aclOwner, class); err != nil {
			return nil, fmt.Errorf("team %q: %w", e.Name, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotReadHookDefs implements store.Store. Mirror of
// SnapshotReadTeamDefs against hook_defs.
func (s *Store) SnapshotReadHookDefs(ctx context.Context) ([]store.HookDefRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT def_id, name, version, parent_def_id, definition, description,
		        created_at, created_by_agent_id, created_by_run_id,
		        retired, tenant_id, content_sha256, code_author_class
		 FROM hook_defs
		 ORDER BY tenant_id ASC, name ASC, version ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("snapshot read hook_defs: %w", err)
	}
	defer rows.Close()
	var out []store.HookDefRow
	for rows.Next() {
		var (
			r           store.HookDefRow
			createdNs   int64
			parentDefID sql.NullString
			description sql.NullString
			createdBy   sql.NullString
			createdRun  sql.NullString
			definition  string
			retiredInt  int
			contentSHA  sql.NullString
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version, &parentDefID,
			&definition, &description,
			&createdNs, &createdBy, &createdRun,
			&retiredInt, &r.TenantID, &contentSHA, &r.CodeAuthorClass,
		); err != nil {
			return nil, fmt.Errorf("scan hook_def: %w", err)
		}
		r.Definition = json.RawMessage(definition)
		r.CreatedAt = time.Unix(0, createdNs)
		r.ParentDefID = parentDefID.String
		r.Description = description.String
		r.CreatedByAgentID = createdBy.String
		r.CreatedByRunID = createdRun.String
		r.ContentSHA256 = contentSHA.String
		r.Retired = retiredInt != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// SnapshotReadHookDefActive implements store.Store.
func (s *Store) SnapshotReadHookDefActive(ctx context.Context) ([]store.HookDefActiveEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name, def_id, promoted_at, promoted_by_agent_id, tenant_id,
		        promoter_subject, promoter_class
		 FROM hook_def_active
		 ORDER BY tenant_id ASC, name ASC`)
	if err != nil {
		return nil, fmt.Errorf("snapshot read hook_def_active: %w", err)
	}
	defer rows.Close()
	var out []store.HookDefActiveEntry
	for rows.Next() {
		var (
			e          store.HookDefActiveEntry
			promotedNs int64
			promoter   sql.NullString
			pSubject   sql.NullString
			pClass     sql.NullString
		)
		if err := rows.Scan(&e.Name, &e.DefID, &promotedNs, &promoter, &e.TenantID, &pSubject, &pClass); err != nil {
			return nil, fmt.Errorf("scan hook_def_active: %w", err)
		}
		e.PromotedAt = time.Unix(0, promotedNs)
		e.PromotedByAgentID = promoter.String
		if e.Promoter, err = sqlshared.DefPromoterFromColumns(pSubject.Valid, pSubject.String, pClass.Valid, pClass.String); err != nil {
			return nil, fmt.Errorf("hook_def_active %q: %w", e.Name, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotReadMCPServerDefs — v0.9.x mirror.
func (s *Store) SnapshotReadMCPServerDefs(ctx context.Context) ([]store.MCPServerDefRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT def_id, name, version, parent_def_id, definition, description,
		        created_at, created_by_agent_id, created_by_run_id,
		        retired, bootstrapped_from_static, content_sha256, tenant_id
		 FROM mcp_server_defs
		 ORDER BY tenant_id ASC, name ASC, version ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("snapshot read mcp_server_defs: %w", err)
	}
	defer rows.Close()
	var out []store.MCPServerDefRow
	for rows.Next() {
		var (
			r           store.MCPServerDefRow
			createdNs   int64
			parentDefID sql.NullString
			description sql.NullString
			createdBy   sql.NullString
			createdRun  sql.NullString
			definition  string
			retiredInt  int
			bootstrap   int
			contentHash sql.NullString
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version, &parentDefID,
			&definition, &description,
			&createdNs, &createdBy, &createdRun,
			&retiredInt, &bootstrap, &contentHash, &r.TenantID,
		); err != nil {
			return nil, fmt.Errorf("scan mcp_server_def: %w", err)
		}
		r.Definition = json.RawMessage(definition)
		r.CreatedAt = time.Unix(0, createdNs)
		if parentDefID.Valid {
			r.ParentDefID = parentDefID.String
		}
		if description.Valid {
			r.Description = description.String
		}
		if createdBy.Valid {
			r.CreatedByAgentID = createdBy.String
		}
		if createdRun.Valid {
			r.CreatedByRunID = createdRun.String
		}
		r.Retired = retiredInt != 0
		r.BootstrappedFromStatic = bootstrap != 0
		if contentHash.Valid {
			r.ContentSHA256 = contentHash.String
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SnapshotReadMCPServerDefActive — v0.9.x mirror.
func (s *Store) SnapshotReadMCPServerDefActive(ctx context.Context) ([]store.MCPServerDefActiveEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name, def_id, promoted_at, promoted_by_agent_id, tenant_id,
		        promoter_subject, promoter_class
		 FROM mcp_server_def_active
		 ORDER BY tenant_id ASC, name ASC`)
	if err != nil {
		return nil, fmt.Errorf("snapshot read mcp_server_def_active: %w", err)
	}
	defer rows.Close()
	var out []store.MCPServerDefActiveEntry
	for rows.Next() {
		var (
			e          store.MCPServerDefActiveEntry
			promotedNs int64
			promoter   sql.NullString
			pSubject   sql.NullString
			pClass     sql.NullString
		)
		if err := rows.Scan(&e.Name, &e.DefID, &promotedNs, &promoter, &e.TenantID, &pSubject, &pClass); err != nil {
			return nil, fmt.Errorf("scan mcp_server_def_active: %w", err)
		}
		e.PromotedAt = time.Unix(0, promotedNs)
		if promoter.Valid {
			e.PromotedByAgentID = promoter.String
		}
		if e.Promoter, err = sqlshared.DefPromoterFromColumns(pSubject.Valid, pSubject.String, pClass.Valid, pClass.String); err != nil {
			return nil, fmt.Errorf("mcp_server_def_active %q: %w", e.Name, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotReadMemory implements store.Store. Filters expired rows
// (consistent with MemoryGet's behaviour at the same layer).
func (s *Store) SnapshotReadMemory(ctx context.Context, check ...func(store.MemorySnapshotEntry) error) ([]store.MemorySnapshotEntry, error) {
	now := time.Now().UnixNano()
	rows, err := s.db.QueryContext(ctx,
		// See the Postgres sibling: omitting the temporal columns here writes
		// an archive that has permanently undated every fact.
		`SELECT COALESCE(tenant_id, ''), scope, scope_id, key, value, expires_at, created_at, updated_at,
		        observed_at, valid_at, invalid_at
		 FROM memory
		 WHERE expires_at IS NULL OR expires_at > ?
		 ORDER BY scope ASC, scope_id ASC, key ASC`, now)
	if err != nil {
		return nil, fmt.Errorf("snapshot read memory: %w", err)
	}
	defer rows.Close()
	var out []store.MemorySnapshotEntry
	for rows.Next() {
		var (
			e          store.MemorySnapshotEntry
			scopeStr   string
			value      string
			expiresNs  sql.NullInt64
			createdNs  int64
			updatedNs  int64
			observedNs sql.NullInt64
			validNs    sql.NullInt64
			invalidNs  sql.NullInt64
		)
		if err := rows.Scan(
			&e.TenantID, &scopeStr, &e.ScopeID, &e.Key, &value,
			&expiresNs, &createdNs, &updatedNs,
			&observedNs, &validNs, &invalidNs,
		); err != nil {
			return nil, fmt.Errorf("scan memory: %w", err)
		}
		e.Scope = store.MemoryScope(scopeStr)
		e.Value = json.RawMessage(value)
		if expiresNs.Valid {
			e.ExpiresAt = time.Unix(0, expiresNs.Int64)
		}
		e.CreatedAt = time.Unix(0, createdNs)
		e.UpdatedAt = time.Unix(0, updatedNs)
		// NULL leaves the field zero — undated. Never time.Unix(0, 0) = 1970.
		if observedNs.Valid {
			e.ObservedAt = time.Unix(0, observedNs.Int64)
		}
		if validNs.Valid {
			e.ValidAt = time.Unix(0, validNs.Int64)
		}
		if invalidNs.Valid {
			e.InvalidAt = time.Unix(0, invalidNs.Int64)
		}
		if err := store.CheckRow(e, check); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotReadChannelMessages implements store.Store. Filters expired
// rows. Ordered by natural delivery sequence so restore replays
// messages in their original order.
func (s *Store) SnapshotReadChannelMessages(ctx context.Context, check ...func(store.ChannelMessage) error) ([]store.ChannelMessage, error) {
	now := time.Now().UnixNano()
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, channel, tenant_id, scope, scope_id, payload, published_at, expires_at, visible_at, published_by_user_id,
		        origin, hook_tenant, requested_visible_at
		 FROM channel_messages
		 WHERE expires_at IS NULL OR expires_at > ?
		 ORDER BY tenant_id ASC, channel ASC, scope ASC, scope_id ASC, visible_at ASC, id ASC`, now)
	if err != nil {
		return nil, fmt.Errorf("snapshot read channel_messages: %w", err)
	}
	defer rows.Close()
	var out []store.ChannelMessage
	for rows.Next() {
		var (
			m           store.ChannelMessage
			scopeStr    string
			payload     string
			publishedNs int64
			expiresNs   sql.NullInt64
			visibleNs   sql.NullInt64
			publishedBy sql.NullString
			hookTenant  sql.NullString
			requestedNs sql.NullInt64
		)
		if err := rows.Scan(
			&m.ID, &m.Channel, &m.TenantID, &scopeStr, &m.ScopeID, &payload,
			&publishedNs, &expiresNs, &visibleNs, &publishedBy,
			&m.Origin, &hookTenant, &requestedNs,
		); err != nil {
			return nil, fmt.Errorf("scan channel_message: %w", err)
		}
		m.HookTenant = hookTenant.String
		if requestedNs.Valid {
			m.RequestedVisibleAt = time.Unix(0, requestedNs.Int64)
		}
		m.Scope = store.MemoryScope(scopeStr)
		m.Payload = json.RawMessage(payload)
		m.PublishedAt = time.Unix(0, publishedNs)
		if expiresNs.Valid {
			m.ExpiresAt = time.Unix(0, expiresNs.Int64)
		}
		if visibleNs.Valid {
			m.VisibleAt = time.Unix(0, visibleNs.Int64)
		}
		if publishedBy.Valid {
			m.PublishedByUserID = publishedBy.String
		}
		if err := store.CheckRow(m, check); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SnapshotReadChannelCursors implements store.Store.
func (s *Store) SnapshotReadChannelCursors(ctx context.Context) ([]store.ChannelCursorEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT channel, tenant_id, scope, scope_id, subscriber, cursor, updated_at
		 FROM channel_cursors
		 ORDER BY tenant_id ASC, channel ASC, scope ASC, scope_id ASC, subscriber ASC`)
	if err != nil {
		return nil, fmt.Errorf("snapshot read channel_cursors: %w", err)
	}
	defer rows.Close()
	var out []store.ChannelCursorEntry
	for rows.Next() {
		var (
			c         store.ChannelCursorEntry
			scopeStr  string
			updatedNs int64
		)
		if err := rows.Scan(&c.Channel, &c.TenantID, &scopeStr, &c.ScopeID, &c.Subscriber, &c.Cursor, &updatedNs); err != nil {
			return nil, fmt.Errorf("scan channel_cursor: %w", err)
		}
		c.Scope = store.MemoryScope(scopeStr)
		c.UpdatedAt = time.Unix(0, updatedNs)
		out = append(out, c)
	}
	return out, rows.Err()
}

// SnapshotReadEvaluations implements store.Store. Ordered by
// created_at ASC so the envelope's evaluations section preserves
// submission order; post-restore aggregates see the same time series.
func (s *Store) SnapshotReadEvaluations(ctx context.Context, check ...func(store.EvaluationRow) error) ([]store.EvaluationRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT eval_id, run_id, def_id, score, dimensions, judgement, rationale,
		        emitter_role, emitter_agent_id, emitter_run_id, created_at
		 FROM evaluations
		 ORDER BY created_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("snapshot read evaluations: %w", err)
	}
	defer rows.Close()
	var out []store.EvaluationRow
	for rows.Next() {
		var (
			r              store.EvaluationRow
			defID          sql.NullString
			dimensions     sql.NullString
			judgement      sql.NullString
			rationale      sql.NullString
			emitterAgentID sql.NullString
			emitterRunID   sql.NullString
			createdNs      int64
		)
		if err := rows.Scan(
			&r.EvalID, &r.RunID, &defID, &r.Score,
			&dimensions, &judgement, &rationale,
			&r.EmitterRole, &emitterAgentID, &emitterRunID,
			&createdNs,
		); err != nil {
			return nil, fmt.Errorf("scan evaluation: %w", err)
		}
		if defID.Valid {
			r.DefID = defID.String
		}
		if dimensions.Valid && dimensions.String != "" {
			var dim map[string]float64
			if err := json.Unmarshal([]byte(dimensions.String), &dim); err == nil {
				r.Dimensions = dim
			}
		}
		if judgement.Valid && judgement.String != "" {
			r.Judgement = json.RawMessage(judgement.String)
		}
		if rationale.Valid {
			r.Rationale = rationale.String
		}
		if emitterAgentID.Valid {
			r.EmitterAgentID = emitterAgentID.String
		}
		if emitterRunID.Valid {
			r.EmitterRunID = emitterRunID.String
		}
		r.CreatedAt = time.Unix(0, createdNs)
		if err := store.CheckRow(r, check); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- v0.8.17 Snapshot restore — idempotent raw inserts (PR 3.2a) ----

// SnapshotRestoreSession implements store.Store. Preserves caller-
// supplied ID + CreatedAt. INSERT OR IGNORE → idempotent.
func (s *Store) SnapshotRestoreSession(ctx context.Context, sess store.Session) (bool, error) {
	if sess.ID == "" {
		return false, fmt.Errorf("snapshot restore session: id required")
	}
	createdNs := sess.CreatedAt.UnixNano()
	if sess.CreatedAt.IsZero() {
		createdNs = time.Now().UnixNano()
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO sessions(id, tenant_id, agent, created_at, user_id) VALUES (?, ?, ?, ?, ?)`,
		sess.ID, sess.TenantID, sess.Agent, createdNs, nilIfEmpty(sess.UserID),
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore session: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotRestoreRun implements store.Store. Preserves every field
// including PauseState. INSERT OR IGNORE → idempotent.
func (s *Store) SnapshotRestoreRun(ctx context.Context, r store.Run) (bool, error) {
	if r.ID == "" || r.SessionID == "" {
		return false, fmt.Errorf("snapshot restore run: id and session_id required")
	}
	startedNs := r.StartedAt.UnixNano()
	if r.StartedAt.IsZero() {
		startedNs = time.Now().UnixNano()
	}
	var completedNs any
	if !r.CompletedAt.IsZero() {
		completedNs = r.CompletedAt.UnixNano()
	}
	var lastHbNs any
	if !r.LastHeartbeatAt.IsZero() {
		lastHbNs = r.LastHeartbeatAt.UnixNano()
	}
	status := string(r.Status)
	if status == "" {
		status = string(store.RunRunning)
	}
	pauseState := r.PauseState
	if pauseState == "" {
		pauseState = store.PauseStateRunning
	}
	pcJSON, pcOK, pcErr := store.EncodeParentContext(r.ParentContext)
	if pcErr != nil {
		return false, fmt.Errorf("snapshot restore run: encode parent_context: %w", pcErr)
	}
	var pcVal any
	if pcOK {
		pcVal = pcJSON
	}
	walkLabels, err := store.EncodeWalkLabels(r.AgentID, r.ParentContext)
	if err != nil {
		return false, fmt.Errorf("snapshot restore run: encode walk labels: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO runs(
			id, session_id, status, started_at, completed_at, stop_reason,
			input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens,
			model, provider, error,
			agent_id, parent_agent_id, parent_run_id, user_id, last_heartbeat_at,
			user_tier, agent_def_id, pause_state, parent_context, interactive, operator_key_restricted, isolated,
			run_config, walk_id, tenant_id, idempotency_key, delivery_alt_key, retention, credentials_no_user_scope, credential_lend, lend_eligible,
			cache_write_long_tokens, walk_team, walk_labels
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.SessionID, status, startedNs, completedNs, nilIfEmpty(r.StopReason),
		r.InputTokens, r.OutputTokens, r.CacheCreationTokens, r.CacheReadTokens,
		nilIfEmpty(r.Model), nilIfEmpty(r.Provider), nilIfEmpty(r.ErrorMsg),
		nilIfEmpty(r.AgentID), nilIfEmpty(r.ParentAgentID), nilIfEmpty(r.ParentRunID),
		nilIfEmpty(r.UserID), lastHbNs,
		nilIfEmpty(r.UserTier), nilIfEmpty(r.AgentDefID), pauseState, pcVal,
		boolToInt(r.Interactive), boolToInt(r.OperatorKeyRestricted), boolToInt(r.Isolated),
		nilIfEmptyRaw(r.RunConfig), nilIfEmpty(store.RunWalkID(r.ParentContext)),
		nilIfEmpty(r.TenantID), nilIfEmpty(r.IdempotencyKey), nilIfEmpty(r.DeliveryAltKey), r.Retention,
		boolToInt(r.CredentialsNoUserScope),
		store.EncodeCredentialLend(r.CredentialLend),
		boolToInt(r.LendEligible),
		r.CacheWriteLongTokens,
		nilIfEmpty(store.WalkTeam(r.AgentID)), nilIfEmpty(walkLabels),
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore run: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotRestoreRunEvents implements store.Store. AUTOINCREMENT mints each
// seq, so the restored rows sort after everything already here, in slice
// order. BEGIN IMMEDIATE (on a pinned connection, as MemoryIncrement does)
// takes the write lock before the "already has a transcript" read, so two
// concurrent restores of one snapshot cannot both find the run empty.
func (s *Store) SnapshotRestoreRunEvents(ctx context.Context, runID, sessionID string, events []store.Event) (int, error) {
	if runID == "" || sessionID == "" {
		return 0, fmt.Errorf("snapshot restore events: run_id and session_id required")
	}
	if len(events) == 0 {
		return 0, nil
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return 0, fmt.Errorf("snapshot restore events: begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()
	var existing int
	if err := conn.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM events WHERE run_id = ?)`, runID,
	).Scan(&existing); err != nil {
		return 0, fmt.Errorf("snapshot restore events: read existing: %w", err)
	}
	if existing != 0 {
		return 0, nil
	}
	for _, e := range events {
		tsNs := e.Timestamp.UnixNano()
		if e.Timestamp.IsZero() {
			tsNs = time.Now().UnixNano()
		}
		if _, err := conn.ExecContext(ctx,
			`INSERT INTO events(session_id, run_id, ts, type, payload) VALUES (?, ?, ?, ?, ?)`,
			sessionID, runID, tsNs, e.Type, e.Payload,
		); err != nil {
			return 0, fmt.Errorf("snapshot restore events: %w", err)
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return 0, fmt.Errorf("snapshot restore events: commit: %w", err)
	}
	committed = true
	return len(events), nil
}

// SnapshotRestoreAgentDef implements store.Store. Preserves DefID +
// Version + parent linkage. Idempotent on def_id only: a DIFFERENT def on a
// live (tenant_id, name, version) is an error, as it is on postgres. INSERT OR
// IGNORE would swallow that collision too, and the restore would read it as
// "already here" with no warning. The skill, team, hook and MCP server def
// restores below follow the same rule.
func (s *Store) SnapshotRestoreAgentDef(ctx context.Context, r store.AgentDefRow) (bool, error) {
	if r.DefID == "" || r.Name == "" {
		return false, fmt.Errorf("snapshot restore agent_def: def_id and name required")
	}
	createdNs := r.CreatedAt.UnixNano()
	if r.CreatedAt.IsZero() {
		createdNs = time.Now().UnixNano()
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO agent_defs(
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, content_sha256, tenant_id,
			operator_authored, code_author_class
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(def_id) DO NOTHING`,
		r.DefID, r.Name, r.Version, nilIfEmpty(r.ParentDefID),
		string(r.Definition), nilIfEmpty(r.Description),
		createdNs, nilIfEmpty(r.CreatedByAgentID), nilIfEmpty(r.CreatedByRunID),
		boolToInt(r.Retired), boolToInt(r.BootstrappedFromStatic),
		nilIfEmpty(r.ContentSHA256), r.TenantID,
		boolToInt(r.OperatorAuthored), r.CodeAuthorClass,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore agent_def: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotRestoreAgentDefActive implements store.Store. INSERT OR
// IGNORE on the (tenant_id, name) PK — first restore writes the
// snapshot's promoted_at + def_id; subsequent restores leave the
// existing row alone so the (bool, error) return reads as "not
// inserted" and the caller's counter stays honest.
func (s *Store) SnapshotRestoreAgentDefActive(ctx context.Context, e store.AgentDefActiveEntry) (bool, error) {
	if e.Name == "" || e.DefID == "" {
		return false, fmt.Errorf("snapshot restore agent_def_active: name and def_id required")
	}
	promotedNs := e.PromotedAt.UnixNano()
	if e.PromotedAt.IsZero() {
		promotedNs = time.Now().UnixNano()
	}
	pSubject, pClass, err := sqlshared.DefPromoterArgs(e.Promoter)
	if err != nil {
		return false, fmt.Errorf("snapshot restore agent_def_active: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO agent_def_active(tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.TenantID, e.Name, e.DefID, promotedNs, nilIfEmpty(e.PromotedByAgentID), pSubject, pClass,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore agent_def_active: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotRestoreSkillDef implements store.Store. Mirror of
// SnapshotRestoreAgentDef against skill_defs.
func (s *Store) SnapshotRestoreSkillDef(ctx context.Context, r store.SkillDefRow) (bool, error) {
	if r.DefID == "" || r.Name == "" {
		return false, fmt.Errorf("snapshot restore skill_def: def_id and name required")
	}
	createdNs := r.CreatedAt.UnixNano()
	if r.CreatedAt.IsZero() {
		createdNs = time.Now().UnixNano()
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO skill_defs(
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, content_sha256, tenant_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(def_id) DO NOTHING`,
		r.DefID, r.Name, r.Version, nilIfEmpty(r.ParentDefID),
		string(r.Definition), nilIfEmpty(r.Description),
		createdNs, nilIfEmpty(r.CreatedByAgentID), nilIfEmpty(r.CreatedByRunID),
		boolToInt(r.Retired), boolToInt(r.BootstrappedFromStatic),
		nilIfEmpty(r.ContentSHA256), r.TenantID,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore skill_def: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotRestoreSkillDefActive implements store.Store. Mirror of
// SnapshotRestoreAgentDefActive against skill_def_active.
func (s *Store) SnapshotRestoreSkillDefActive(ctx context.Context, e store.SkillDefActiveEntry) (bool, error) {
	if e.Name == "" || e.DefID == "" {
		return false, fmt.Errorf("snapshot restore skill_def_active: name and def_id required")
	}
	promotedNs := e.PromotedAt.UnixNano()
	if e.PromotedAt.IsZero() {
		promotedNs = time.Now().UnixNano()
	}
	pSubject, pClass, err := sqlshared.DefPromoterArgs(e.Promoter)
	if err != nil {
		return false, fmt.Errorf("snapshot restore skill_def_active: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO skill_def_active(tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.TenantID, e.Name, e.DefID, promotedNs, nilIfEmpty(e.PromotedByAgentID), pSubject, pClass,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore skill_def_active: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotRestoreTeamDef implements store.Store. Mirror of
// SnapshotRestoreSkillDef against teamdefs.
func (s *Store) SnapshotRestoreTeamDef(ctx context.Context, r store.TeamDefRow) (bool, error) {
	if r.DefID == "" || r.Name == "" {
		return false, fmt.Errorf("snapshot restore team_def: def_id and name required")
	}
	createdNs := r.CreatedAt.UnixNano()
	if r.CreatedAt.IsZero() {
		createdNs = time.Now().UnixNano()
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO teamdefs(
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, content_sha256, tenant_id,
			operator_authored, code_author_class
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(def_id) DO NOTHING`,
		r.DefID, r.Name, r.Version, nilIfEmpty(r.ParentDefID),
		string(r.Definition), nilIfEmpty(r.Description),
		createdNs, nilIfEmpty(r.CreatedByAgentID), nilIfEmpty(r.CreatedByRunID),
		boolToInt(r.Retired), boolToInt(r.BootstrappedFromStatic),
		nilIfEmpty(r.ContentSHA256), r.TenantID,
		boolToInt(r.OperatorAuthored), r.CodeAuthorClass,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore team_def: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotRestoreTeamDefActive implements store.Store. Mirror of
// SnapshotRestoreSkillDefActive against teamdef_active.
func (s *Store) SnapshotRestoreTeamDefActive(ctx context.Context, e store.TeamDefActiveEntry) (bool, error) {
	if e.Name == "" || e.DefID == "" {
		return false, fmt.Errorf("snapshot restore teamdef_active: name and def_id required")
	}
	promotedNs := e.PromotedAt.UnixNano()
	if e.PromotedAt.IsZero() {
		promotedNs = time.Now().UnixNano()
	}
	opKey, isolate := teamDefPromoterColumns(e.Promoter)
	aclOwner, err := sqlshared.TeamDefPromoterACLOwnerRestoreArg(e.Promoter)
	if err != nil {
		return false, fmt.Errorf("snapshot restore teamdef_active: %w", err)
	}
	class, err := sqlshared.TeamDefPromoterClassArg(e.Promoter)
	if err != nil {
		return false, fmt.Errorf("snapshot restore teamdef_active: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO teamdef_active(tenant_id, name, def_id, promoted_at, promoted_by_agent_id,
		                                      promoter_operator_key_restricted, promoter_isolated, promoter_acl_owner,
		                                      promoter_class)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.TenantID, e.Name, e.DefID, promotedNs, nilIfEmpty(e.PromotedByAgentID), opKey, isolate, aclOwner, class,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore teamdef_active: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotRestoreHookDef implements store.Store. Mirror of
// SnapshotRestoreTeamDef against hook_defs; idempotent on def_id.
func (s *Store) SnapshotRestoreHookDef(ctx context.Context, r store.HookDefRow) (bool, error) {
	if r.DefID == "" || r.Name == "" {
		return false, fmt.Errorf("snapshot restore hook_def: def_id and name required")
	}
	createdNs := r.CreatedAt.UnixNano()
	if r.CreatedAt.IsZero() {
		createdNs = time.Now().UnixNano()
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO hook_defs(
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, content_sha256, tenant_id, code_author_class
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(def_id) DO NOTHING`,
		r.DefID, r.Name, r.Version, nilIfEmpty(r.ParentDefID),
		string(r.Definition), nilIfEmpty(r.Description),
		createdNs, nilIfEmpty(r.CreatedByAgentID), nilIfEmpty(r.CreatedByRunID),
		boolToInt(r.Retired), nilIfEmpty(r.ContentSHA256), r.TenantID, r.CodeAuthorClass,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore hook_def: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotRestoreHookDefActive implements store.Store. Mirror of
// SnapshotRestoreTeamDefActive against hook_def_active.
func (s *Store) SnapshotRestoreHookDefActive(ctx context.Context, e store.HookDefActiveEntry) (bool, error) {
	if e.Name == "" || e.DefID == "" {
		return false, fmt.Errorf("snapshot restore hook_def_active: name and def_id required")
	}
	promotedNs := e.PromotedAt.UnixNano()
	if e.PromotedAt.IsZero() {
		promotedNs = time.Now().UnixNano()
	}
	pSubject, pClass, err := sqlshared.DefPromoterArgs(e.Promoter)
	if err != nil {
		return false, fmt.Errorf("snapshot restore hook_def_active: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO hook_def_active(tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.TenantID, e.Name, e.DefID, promotedNs, nilIfEmpty(e.PromotedByAgentID), pSubject, pClass,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore hook_def_active: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotRestoreMCPServerDef — v0.9.x mirror.
func (s *Store) SnapshotRestoreMCPServerDef(ctx context.Context, r store.MCPServerDefRow) (bool, error) {
	if r.DefID == "" || r.Name == "" {
		return false, fmt.Errorf("snapshot restore mcp_server_def: def_id and name required")
	}
	createdNs := r.CreatedAt.UnixNano()
	if r.CreatedAt.IsZero() {
		createdNs = time.Now().UnixNano()
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO mcp_server_defs(
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, content_sha256, tenant_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(def_id) DO NOTHING`,
		r.DefID, r.Name, r.Version, nilIfEmpty(r.ParentDefID),
		string(r.Definition), nilIfEmpty(r.Description),
		createdNs, nilIfEmpty(r.CreatedByAgentID), nilIfEmpty(r.CreatedByRunID),
		boolToInt(r.Retired), boolToInt(r.BootstrappedFromStatic),
		nilIfEmpty(r.ContentSHA256), r.TenantID,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore mcp_server_def: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotRestoreMCPServerDefActive — v0.9.x mirror.
func (s *Store) SnapshotRestoreMCPServerDefActive(ctx context.Context, e store.MCPServerDefActiveEntry) (bool, error) {
	if e.Name == "" || e.DefID == "" {
		return false, fmt.Errorf("snapshot restore mcp_server_def_active: name and def_id required")
	}
	promotedNs := e.PromotedAt.UnixNano()
	if e.PromotedAt.IsZero() {
		promotedNs = time.Now().UnixNano()
	}
	pSubject, pClass, err := sqlshared.DefPromoterArgs(e.Promoter)
	if err != nil {
		return false, fmt.Errorf("snapshot restore mcp_server_def_active: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO mcp_server_def_active(tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.TenantID, e.Name, e.DefID, promotedNs, nilIfEmpty(e.PromotedByAgentID), pSubject, pClass,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore mcp_server_def_active: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotRestoreMemory implements store.Store. Preserves CreatedAt /
// UpdatedAt / ExpiresAt / Value and the bi-temporal ObservedAt / ValidAt /
// InvalidAt. INSERT OR IGNORE on (scope, scope_id, key) PK → idempotent.
func (s *Store) SnapshotRestoreMemory(ctx context.Context, e store.MemorySnapshotEntry) (bool, error) {
	if e.Scope == "" || e.Key == "" {
		return false, fmt.Errorf("snapshot restore memory: scope and key required")
	}
	createdNs := e.CreatedAt.UnixNano()
	if e.CreatedAt.IsZero() {
		createdNs = time.Now().UnixNano()
	}
	updatedNs := e.UpdatedAt.UnixNano()
	if e.UpdatedAt.IsZero() {
		updatedNs = createdNs
	}
	var expiresNs any
	if !e.ExpiresAt.IsZero() {
		expiresNs = e.ExpiresAt.UnixNano()
	}
	// A zero instant restores as NULL, not as 1970: an undated row must come
	// back undated. `any` left nil binds SQL NULL.
	nsOrNil := func(t time.Time) any {
		if t.IsZero() {
			return nil
		}
		return t.UnixNano()
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO memory(tenant_id, scope, scope_id, key, value, expires_at, created_at, updated_at,
		                              observed_at, valid_at, invalid_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.TenantID, string(e.Scope), e.ScopeID, e.Key, string(e.Value), expiresNs, createdNs, updatedNs,
		nsOrNil(e.ObservedAt), nsOrNil(e.ValidAt), nsOrNil(e.InvalidAt),
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore memory: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotRestoreChannelMessage implements store.Store. INSERT OR
// IGNORE on id PK → idempotent.
func (s *Store) SnapshotRestoreChannelMessage(ctx context.Context, m store.ChannelMessage) (bool, error) {
	if m.ID == "" || m.Channel == "" {
		return false, fmt.Errorf("snapshot restore channel_message: id and channel required")
	}
	publishedNs := m.PublishedAt.UnixNano()
	if m.PublishedAt.IsZero() {
		publishedNs = time.Now().UnixNano()
	}
	var expiresNs any
	if !m.ExpiresAt.IsZero() {
		expiresNs = m.ExpiresAt.UnixNano()
	}
	visibleNs := int64(0)
	if !m.VisibleAt.IsZero() {
		visibleNs = m.VisibleAt.UnixNano()
	} else {
		visibleNs = publishedNs
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO channel_messages(id, channel, scope, scope_id, payload, published_at, expires_at, visible_at, published_by_user_id, tenant_id, origin, hook_tenant, requested_visible_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.Channel, string(m.Scope), m.ScopeID, string(m.Payload),
		publishedNs, expiresNs, visibleNs, nilIfEmpty(m.PublishedByUserID), m.TenantID,
		m.Origin, hookTenantArg(m), requestedVisibleArg(m),
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore channel_message: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotRestoreChannelCursor implements store.Store. INSERT OR
// IGNORE on (tenant_id, channel, scope, scope_id, subscriber) — first restore writes the
// snapshot's cursor; subsequent restores leave an evolved live cursor
// alone so the (bool, error) return reads as "not inserted."
func (s *Store) SnapshotRestoreChannelCursor(ctx context.Context, c store.ChannelCursorEntry) (bool, error) {
	if c.Channel == "" || c.Cursor == "" {
		return false, fmt.Errorf("snapshot restore channel_cursor: channel and cursor required")
	}
	updatedNs := c.UpdatedAt.UnixNano()
	if c.UpdatedAt.IsZero() {
		updatedNs = time.Now().UnixNano()
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO channel_cursors(channel, scope, scope_id, cursor, updated_at, tenant_id, subscriber) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		c.Channel, string(c.Scope), c.ScopeID, c.Cursor, updatedNs, c.TenantID, c.Subscriber,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore channel_cursor: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotRestoreEvaluation implements store.Store. INSERT OR IGNORE
// on eval_id PK → idempotent.
func (s *Store) SnapshotRestoreEvaluation(ctx context.Context, r store.EvaluationRow) (bool, error) {
	if r.EvalID == "" || r.RunID == "" {
		return false, fmt.Errorf("snapshot restore evaluation: eval_id and run_id required")
	}
	createdNs := r.CreatedAt.UnixNano()
	if r.CreatedAt.IsZero() {
		createdNs = time.Now().UnixNano()
	}
	var dimensions, judgement sql.NullString
	if len(r.Dimensions) > 0 {
		b, err := json.Marshal(r.Dimensions)
		if err == nil {
			dimensions = sql.NullString{String: string(b), Valid: true}
		}
	}
	if len(r.Judgement) > 0 {
		judgement = sql.NullString{String: string(r.Judgement), Valid: true}
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO evaluations(
			eval_id, run_id, def_id, score, dimensions, judgement, rationale,
			emitter_role, emitter_agent_id, emitter_run_id, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.EvalID, r.RunID, nilIfEmpty(r.DefID), r.Score,
		dimensions, judgement, nilIfEmpty(r.Rationale),
		r.EmitterRole, nilIfEmpty(r.EmitterAgentID), nilIfEmpty(r.EmitterRunID),
		createdNs,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore evaluation: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// MemorySet upserts a Memory row. ttl > 0 sets expires_at = now+ttl;
// ttl <= 0 clears the column to NULL (no expiry).
//
// Stored as JSON text in a TEXT column — SQLite has no native JSON
// type beyond what JSON1 functions consume; the tool layer is the
// source of truth for shape validation. (We also use the textual
// representation for the JSON-number parse in MemoryIncrement.)
func (s *Store) MemorySet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string, value json.RawMessage, ttl time.Duration) error {
	return s.MemorySetTimed(ctx, tenantID, scope, scopeID, key, value, ttl, store.MemoryProvenance{}, store.MemoryTimes{})
}

// MemorySetProvenance is MemorySet plus the RFC BL provenance columns. The
// provenance is written wholesale on every upsert (a re-derived fact carries
// its CURRENT source), and superseded_at is cleared exactly as MemorySet does
// so a consolidation write REVIVES a soft-archived row.
func (s *Store) MemorySetProvenance(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string, value json.RawMessage, ttl time.Duration, prov store.MemoryProvenance) error {
	return s.MemorySetTimed(ctx, tenantID, scope, scopeID, key, value, ttl, prov, store.MemoryTimes{})
}

// MemorySetObserved is the one write path; the two above delegate to it. Folding
// them together is what keeps the ON CONFLICT clause a single statement — three
// near-identical upserts drifting apart is how a column ends up written on one
// path and not another.
//
// A ZERO observedAt writes NULL. That is not the same as "now": an undated row is
// undated, and defaulting it to write time would fabricate an observed time for
// every row anyone ever set, which is precisely the wrong data to filter on.
func (s *Store) MemorySetTimed(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string, value json.RawMessage, ttl time.Duration, prov store.MemoryProvenance, times store.MemoryTimes) error {
	now := time.Now().UnixNano()
	var expiresAt any
	if ttl > 0 {
		expiresAt = time.Now().Add(ttl).UnixNano()
	}
	if store.KeepPrevious(ctx) {
		return s.inImmediateTxn(ctx, func(conn *sql.Conn) error {
			if err := movePrevious(ctx, conn, tenantID, scope, scopeID, key, string(value), false); err != nil {
				return err
			}
			return memoryUpsert(ctx, conn, tenantID, scope, scopeID, key, value, expiresAt, now, prov, times)
		})
	}
	return memoryUpsert(ctx, s.db, tenantID, scope, scopeID, key, value, expiresAt, now, prov, times)
}

// memoryUpsert is MemorySetTimed's one statement, on the pool or inside a
// transaction that first set the old value aside.
func memoryUpsert(ctx context.Context, ex execer, tenantID string, scope store.MemoryScope, scopeID, key string, value json.RawMessage, expiresAt any, now int64, prov store.MemoryProvenance, times store.MemoryTimes) error {
	// nullify keeps an unset provenance field NULL rather than '' so a
	// "written with no class" row is distinguishable from a legacy row.
	nullify := func(v string) any {
		if v == "" {
			return nil
		}
		return v
	}
	ts := func(t time.Time) any {
		if t.IsZero() {
			return nil
		}
		return t.UnixNano()
	}
	_, err := ex.ExecContext(ctx,
		`INSERT INTO memory(tenant_id, scope, scope_id, key, value, expires_at, created_at, updated_at,
		                    origin, class, source_session_id, source_run_id, observed_at, valid_at, invalid_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(tenant_id, scope, scope_id, key) DO UPDATE SET
		    value = excluded.value,
		    expires_at = excluded.expires_at,
		    updated_at = excluded.updated_at,
		    origin = excluded.origin,
		    class = excluded.class,
		    source_session_id = excluded.source_session_id,
		    source_run_id = excluded.source_run_id,
		    -- COALESCE, not excluded: a plain re-set of an already-dated row must not
		    -- silently erase its observed time. Re-dating is possible, but only by
		    -- passing a new one.
		    observed_at = COALESCE(excluded.observed_at, memory.observed_at),
		    valid_at    = COALESCE(excluded.valid_at, memory.valid_at),
		    invalid_at  = COALESCE(excluded.invalid_at, memory.invalid_at),
		    superseded_at = NULL`,
		tenantID, string(scope), scopeID, key, string(value), expiresAt, now, now,
		nullify(prov.Origin), nullify(prov.Class), nullify(prov.SourceSessionID), nullify(prov.SourceRunID),
		ts(times.ObservedAt), ts(times.ValidAt), ts(times.InvalidAt),
	)
	return err
}

// MemoryProvenanceGet reads one row's provenance, applying MemoryGet's
// visibility rules (superseded and expired rows read as ErrNotFound).
func (s *Store) MemoryProvenanceGet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string) (store.MemoryProvenance, error) {
	var (
		origin, class, srcSess, srcRun sql.NullString
		expiresAt                      sql.NullInt64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT origin, class, source_session_id, source_run_id, expires_at
		 FROM memory WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND key = ?
		   AND superseded_at IS NULL`,
		tenantID, string(scope), scopeID, key,
	).Scan(&origin, &class, &srcSess, &srcRun, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return store.MemoryProvenance{}, &store.ErrNotFound{Kind: "memory", ID: key}
	}
	if err != nil {
		return store.MemoryProvenance{}, err
	}
	if expiresAt.Valid && time.Now().UnixNano() > expiresAt.Int64 {
		return store.MemoryProvenance{}, &store.ErrNotFound{Kind: "memory", ID: key}
	}
	return store.MemoryProvenance{
		Origin:          origin.String,
		Class:           class.String,
		SourceSessionID: srcSess.String,
		SourceRunID:     srcRun.String,
	}, nil
}

// MemoryGet returns the entry or *ErrNotFound. Expired rows are
// surfaced as ErrNotFound regardless of whether the sweeper has
// reaped them yet.
func (s *Store) MemoryGet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string) (store.MemoryEntry, error) {
	var (
		valueText  string
		expiresAt  sql.NullInt64
		createdAt  int64
		updatedAt  int64
		observedAt sql.NullInt64
		validAt    sql.NullInt64
		invalidAt  sql.NullInt64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT value, expires_at, created_at, updated_at, observed_at, valid_at, invalid_at
		 FROM memory WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND key = ?
		   AND superseded_at IS NULL`,
		tenantID, string(scope), scopeID, key,
	).Scan(&valueText, &expiresAt, &createdAt, &updatedAt, &observedAt, &validAt, &invalidAt)
	if errors.Is(err, sql.ErrNoRows) {
		return store.MemoryEntry{}, &store.ErrNotFound{Kind: "memory", ID: key}
	}
	if err != nil {
		return store.MemoryEntry{}, err
	}
	if expiresAt.Valid && time.Now().UnixNano() > expiresAt.Int64 {
		return store.MemoryEntry{}, &store.ErrNotFound{Kind: "memory", ID: key}
	}
	out := store.MemoryEntry{
		Key:       key,
		Value:     json.RawMessage(valueText),
		CreatedAt: time.Unix(0, createdAt),
		UpdatedAt: time.Unix(0, updatedAt),
	}
	if observedAt.Valid {
		out.ObservedAt = time.Unix(0, observedAt.Int64)
	}
	if validAt.Valid {
		out.ValidAt = time.Unix(0, validAt.Int64)
	}
	if invalidAt.Valid {
		out.InvalidAt = time.Unix(0, invalidAt.Int64)
	}
	if expiresAt.Valid {
		out.ExpiresAt = time.Unix(0, expiresAt.Int64)
	}
	return out, nil
}

// MemoryDelete removes a row. Returns whether a row was actually
// deleted; both outcomes are non-error.
func (s *Store) MemoryDelete(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string) (bool, error) {
	if store.KeepPrevious(ctx) {
		var deleted bool
		err := s.inImmediateTxn(ctx, func(conn *sql.Conn) error {
			if err := movePrevious(ctx, conn, tenantID, scope, scopeID, key, "", true); err != nil {
				return err
			}
			var err error
			deleted, err = memoryDeleteRow(ctx, conn, tenantID, scope, scopeID, key)
			return err
		})
		return deleted, err
	}
	return memoryDeleteRow(ctx, s.db, tenantID, scope, scopeID, key)
}

func memoryDeleteRow(ctx context.Context, ex execer, tenantID string, scope store.MemoryScope, scopeID, key string) (bool, error) {
	res, err := ex.ExecContext(ctx,
		`DELETE FROM memory WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND key = ?`,
		tenantID, string(scope), scopeID, key,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, nil
	}
	return n > 0, nil
}

// MemoryCountScope counts the rows MemoryDeleteScope would delete — see the interface.
func (s *Store) MemoryCountScope(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT (SELECT count(*) FROM memory WHERE tenant_id = ? AND scope = ? AND scope_id = ?)
		      + (SELECT count(*) FROM memory_prev WHERE tenant_id = ? AND scope = ? AND scope_id = ?)`,
		tenantID, string(scope), scopeID, tenantID, string(scope), scopeID,
	).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("memory count scope: %w", err)
	}
	return n, nil
}

// MemoryDeleteScope removes every entry under (tenantID, scope, scopeID) (RFC
// BM retention) and returns the memory-table row count. It also clears the
// scope's consolidation state — memory_pending (the queue) and memory_cursors
// (the watermark/lease) — which are NOT FK-linked to memory (no cascade), so a
// memory-only delete would orphan them. All three deletes run in one
// transaction so a reclaim is atomic. memory_embeddings rows cascade via their
// ON DELETE CASCADE FK (Postgres-only; SQLite has no such table).
func (s *Store) MemoryDeleteScope(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID string) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`DELETE FROM memory WHERE tenant_id = ? AND scope = ? AND scope_id = ?`,
		tenantID, string(scope), scopeID,
	)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	// RFC HW: the scope's previous values go with it (an erasure keeps no
	// restorable copy), and count as rows it removed.
	prev, err := tx.ExecContext(ctx,
		`DELETE FROM memory_prev WHERE tenant_id = ? AND scope = ? AND scope_id = ?`,
		tenantID, string(scope), scopeID,
	)
	if err != nil {
		return 0, err
	}
	if p, err := prev.RowsAffected(); err == nil {
		n += p
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM memory_pending WHERE tenant_id = ? AND scope = ? AND scope_id = ?`,
		tenantID, string(scope), scopeID,
	); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM memory_cursors WHERE tenant_id = ? AND scope = ? AND scope_id = ?`,
		tenantID, string(scope), scopeID,
	); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int(n), nil
}

// MemoryListAfter pages live rows under a prefix by key — see the interface.
func (s *Store) MemoryListAfter(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, keyPrefix, afterKey string, limit int) ([]store.MemoryEntry, error) {
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT key, value, created_at, updated_at
		 FROM memory
		 WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND key LIKE ? ESCAPE '\'
		   AND key > ?
		   AND (expires_at IS NULL OR expires_at > ?)
		   AND superseded_at IS NULL
		 ORDER BY key ASC
		 LIMIT ?`,
		tenantID, string(scope), scopeID, escapeLikePrefix(keyPrefix)+"%", afterKey, time.Now().UnixNano(), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("memory list after: %w", err)
	}
	defer rows.Close()
	out := []store.MemoryEntry{}
	for rows.Next() {
		var (
			key       string
			valueText string
			createdAt int64
			updatedAt int64
		)
		if err := rows.Scan(&key, &valueText, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		out = append(out, store.MemoryEntry{Key: key, Value: json.RawMessage(valueText),
			CreatedAt: time.Unix(0, createdAt), UpdatedAt: time.Unix(0, updatedAt)})
	}
	return out, rows.Err()
}

// MemoryList enumerates entries for a (scope, scopeID), filtered by
// prefix and capped at limit rows. Expired rows are filtered in the
// WHERE clause so callers never see them. truncated == true when the
// underlying query found at least limit+1 rows.
func (s *Store) MemoryList(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, prefix string, limit int) ([]store.MemoryEntry, bool, error) {
	if limit <= 0 {
		limit = 100
	}
	nowNs := time.Now().UnixNano()
	// Fetch limit+1 to detect truncation without a separate COUNT(*).
	rows, err := s.db.QueryContext(ctx,
		// observed_at / valid_at / invalid_at are SELECTED here — see the note on
		// the postgres twin. Omitting them made a listing report the ZERO instant
		// for correctly-dated rows, and zero is a meaningful value on this column
		// ("undated"), so absent and unread were indistinguishable downstream.
		`SELECT key, value, expires_at, created_at, updated_at,
		        observed_at, valid_at, invalid_at, access_count, last_accessed_at
		 FROM memory
		 WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND key LIKE ? ESCAPE '\'
		   AND (expires_at IS NULL OR expires_at > ?)
		   AND superseded_at IS NULL
		 ORDER BY key ASC
		 LIMIT ?`,
		tenantID, string(scope), scopeID, escapeLikePrefix(prefix)+"%", nowNs, limit+1,
	)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var out []store.MemoryEntry
	for rows.Next() {
		var (
			key        string
			valueText  string
			expiresAt  sql.NullInt64
			createdAt  int64
			updatedAt  int64
			observedAt sql.NullInt64
			validAt    sql.NullInt64
			invalidAt  sql.NullInt64
			accessCnt  sql.NullInt64
			lastAccess sql.NullInt64
		)
		if err := rows.Scan(&key, &valueText, &expiresAt, &createdAt, &updatedAt,
			&observedAt, &validAt, &invalidAt, &accessCnt, &lastAccess); err != nil {
			return nil, false, err
		}
		entry := store.MemoryEntry{
			Key:       key,
			Value:     json.RawMessage(valueText),
			CreatedAt: time.Unix(0, createdAt),
			UpdatedAt: time.Unix(0, updatedAt),
		}
		if expiresAt.Valid {
			entry.ExpiresAt = time.Unix(0, expiresAt.Int64)
		}
		// NULL is the undated case, and a zero time.Time is what undated must
		// present — so an invalid Null* leaves the field alone rather than
		// writing time.Unix(0,0), which is 1970 and would be a WRONG date.
		if observedAt.Valid {
			entry.ObservedAt = time.Unix(0, observedAt.Int64)
		}
		if validAt.Valid {
			entry.ValidAt = time.Unix(0, validAt.Int64)
		}
		if invalidAt.Valid {
			entry.InvalidAt = time.Unix(0, invalidAt.Int64)
		}
		entry.AccessCount = accessCnt.Int64
		if lastAccess.Valid {
			entry.LastAccessedAt = time.Unix(0, lastAccess.Int64)
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := false
	if len(out) > limit {
		out = out[:limit]
		truncated = true
	}
	return out, truncated, nil
}

// MemoryIncrement is the atomic counter primitive. SQLite has no
// native compare-and-set on JSON values, so we wrap the read +
// arithmetic + write in an IMMEDIATE transaction (a write lock at
// the BEGIN). Concurrent increments serialise on the lock; the
// loop is contention-free in the absence of writes.
//
// modernc/sqlite's database/sql driver does NOT translate
// `sql.LevelSerializable` to `BEGIN IMMEDIATE` — it only honors
// `_txlock=immediate` in the DSN (which would affect every
// transaction, including read paths where DEFERRED is preferred).
// We therefore pin a connection from the pool and issue
// `BEGIN IMMEDIATE` / `COMMIT` raw, scoping the lock-on-BEGIN
// behaviour to this one operation. Verified by a 100-goroutine
// regression test in storetest (counter must hit exactly 100).
func (s *Store) MemoryIncrement(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string, delta int64, ttl time.Duration) (int64, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	var (
		valueText sql.NullString
		expiresAt sql.NullInt64
	)
	err = conn.QueryRowContext(ctx,
		`SELECT value, expires_at FROM memory WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND key = ?`,
		tenantID, string(scope), scopeID, key,
	).Scan(&valueText, &expiresAt)
	now := time.Now()
	nowNs := now.UnixNano()

	var current int64
	rowExists := !errors.Is(err, sql.ErrNoRows)
	if rowExists && err != nil {
		return 0, err
	}
	// Treat expired rows as missing — increment from zero rather than
	// the stale value.
	if rowExists && expiresAt.Valid && nowNs > expiresAt.Int64 {
		rowExists = false
	}
	if rowExists {
		text := strings.TrimSpace(valueText.String)
		n, parseErr := strconv.ParseInt(text, 10, 64)
		if parseErr != nil {
			// Fall back to JSON parse: covers floats expressed as
			// integers ("3.0") which strconv rejects but JSON allows.
			var f float64
			if jsonErr := json.Unmarshal([]byte(text), &f); jsonErr != nil {
				return 0, store.ErrMemoryWrongType
			}
			if f != float64(int64(f)) {
				return 0, store.ErrMemoryWrongType
			}
			n = int64(f)
		}
		current = n
	}
	next := current + delta
	nextText := strconv.FormatInt(next, 10)

	var newExpires any
	switch {
	case ttl > 0:
		newExpires = now.Add(ttl).UnixNano()
	case rowExists && expiresAt.Valid:
		newExpires = expiresAt.Int64 // preserve existing expiry
	}

	_, err = conn.ExecContext(ctx,
		`INSERT INTO memory(tenant_id, scope, scope_id, key, value, expires_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(tenant_id, scope, scope_id, key) DO UPDATE SET
		    value = excluded.value,
		    expires_at = excluded.expires_at,
		    updated_at = excluded.updated_at,
		    superseded_at = NULL`,
		tenantID, string(scope), scopeID, key, nextText, newExpires, nowNs, nowNs,
	)
	if err != nil {
		return 0, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return 0, err
	}
	committed = true
	return next, nil
}

// MemoryAtomicUpdate is the generic read-modify-write primitive the
// v0.12.x reducer ops (Memory.merge / append_dedupe / bounded_list)
// build on. Mirrors MemoryIncrement's BEGIN IMMEDIATE locking, but
// hands the value-derivation step to the caller's reducer closure.
//
// SQLite serialises writes anyway (single-writer / WAL), so BEGIN
// IMMEDIATE is the cleanest correctness fence: any concurrent
// MemoryAtomicUpdate on the same DB will queue at the transaction
// boundary regardless of which key it targets. Coarser than
// Postgres's per-key advisory lock, but appropriate for SQLite's
// concurrency model.
func (s *Store) MemoryAtomicUpdate(
	ctx context.Context,
	tenantID string,
	scope store.MemoryScope,
	scopeID, key string,
	ttl time.Duration,
	reducer func(existing json.RawMessage) (json.RawMessage, error),
) (json.RawMessage, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	var (
		valueText sql.NullString
		expiresAt sql.NullInt64
	)
	err = conn.QueryRowContext(ctx,
		`SELECT value, expires_at FROM memory WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND key = ?`,
		tenantID, string(scope), scopeID, key,
	).Scan(&valueText, &expiresAt)
	now := time.Now()
	nowNs := now.UnixNano()

	rowExists := !errors.Is(err, sql.ErrNoRows)
	if rowExists && err != nil {
		return nil, err
	}
	if rowExists && expiresAt.Valid && nowNs > expiresAt.Int64 {
		// Treat expired rows as missing — reducer sees empty input.
		rowExists = false
	}

	var existing json.RawMessage
	if rowExists {
		existing = json.RawMessage(valueText.String)
	}
	next, err := reducer(existing)
	if err != nil {
		// Tool layer wraps for the agent-visible message.
		return nil, err
	}
	if !json.Valid(next) {
		return nil, fmt.Errorf("memory atomic update: reducer returned invalid JSON")
	}

	var newExpires any
	switch {
	case ttl > 0:
		newExpires = now.Add(ttl).UnixNano()
	case rowExists && expiresAt.Valid:
		newExpires = expiresAt.Int64
	}

	_, err = conn.ExecContext(ctx,
		`INSERT INTO memory(tenant_id, scope, scope_id, key, value, expires_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(tenant_id, scope, scope_id, key) DO UPDATE SET
		    value = excluded.value,
		    expires_at = excluded.expires_at,
		    updated_at = excluded.updated_at,
		    superseded_at = NULL`,
		tenantID, string(scope), scopeID, key, string(next), newExpires, nowNs, nowNs,
	)
	if err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, err
	}
	committed = true
	return next, nil
}

// MemoryListScopeIDs returns distinct scope_ids under scope with
// summary stats. Excludes expired rows so operators see live state
// only. Capped at 200 rows ordered by updated_at DESC.
func (s *Store) MemoryListScopeIDs(ctx context.Context, tenantID string, scope store.MemoryScope) ([]store.MemoryScopeIDSummary, error) {
	nowNs := time.Now().UnixNano()
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			scope_id,
			COUNT(*)                                              AS key_count,
			COALESCE(SUM(LENGTH(key) + LENGTH(value)), 0)          AS bytes,
			MAX(updated_at)                                        AS updated_at
		FROM memory
		WHERE tenant_id = ? AND scope = ? AND (expires_at IS NULL OR expires_at > ?)
		GROUP BY scope_id
		ORDER BY updated_at DESC
		LIMIT 200`,
		tenantID, string(scope), nowNs,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.MemoryScopeIDSummary
	for rows.Next() {
		var (
			summary   store.MemoryScopeIDSummary
			updatedNs int64
		)
		if err := rows.Scan(&summary.ScopeID, &summary.KeyCount, &summary.Bytes, &updatedNs); err != nil {
			return nil, err
		}
		summary.UpdatedAt = time.Unix(0, updatedNs).UTC()
		out = append(out, summary)
	}
	return out, rows.Err()
}

// MemoryListTenantsForScope implements store.Store (RFC BL). DISTINCT over every
// row for (scope, scopeID) regardless of expiry — reclamation deletes expired
// rows too, so an all-expired partition must still be enumerated.
func (s *Store) MemoryListTenantsForScope(ctx context.Context, scope store.MemoryScope, scopeID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT COALESCE(tenant_id, '') FROM memory WHERE scope = ? AND scope_id = ?`,
		string(scope), scopeID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// MemoryListBySourceSessions implements store.Store.
func (s *Store) MemoryListBySourceSessions(ctx context.Context, tenantID string, sessionIDs []string, limit int) ([]store.MemoryProvenanceRow, error) {
	if len(sessionIDs) == 0 {
		// An empty request returns nothing, never everything: the caller is an
		// erasure report, and a permissive default would attribute the whole store to
		// a subject who happens to have no chats.
		//
		// BOTH DIALECTS ALREADY DO THIS, and removing the guard passes every test —
		// sqlite accepts `IN ()` as false, postgres matches nothing against an empty
		// array. It stays because that agreement is a coincidence of two dialects
		// rather than a guarantee: `IN ()` is a SQLite extension that standard SQL
		// rejects outright, so the safe answer here would be a syntax error on a
		// third tier, or on a driver that tightened. Making it explicit costs one
		// branch and removes the need for anyone to know that.
		return nil, nil
	}
	if limit <= 0 || limit > memoryProvenanceMaxRows {
		limit = memoryProvenanceMaxRows
	}
	marks := make([]string, len(sessionIDs))
	args := []any{tenantID}
	for i, id := range sessionIDs {
		marks[i] = "?"
		args = append(args, id)
	}
	args = append(args, limit)
	// Live rows only: an expired or superseded row is invisible to every read, so
	// reporting it would overstate what is actually held.
	// #nosec G202 -- marks is a "?" placeholder list; the session ids are bound
	rows, err := s.db.QueryContext(ctx,
		`SELECT COALESCE(tenant_id, ''), scope, scope_id, key, COALESCE(source_session_id, '')
		   FROM memory
		  WHERE COALESCE(tenant_id, '') = ?
		    AND source_session_id IN (`+strings.Join(marks, ",")+`)
		    AND (expires_at IS NULL OR expires_at > strftime('%s','now'))
		    AND superseded_at IS NULL
		  ORDER BY scope, scope_id, key
		  LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.MemoryProvenanceRow
	for rows.Next() {
		var r store.MemoryProvenanceRow
		var scope string
		if err := rows.Scan(&r.TenantID, &scope, &r.ScopeID, &r.Key, &r.SourceSessionID); err != nil {
			return nil, err
		}
		r.Scope = store.MemoryScope(scope)
		out = append(out, r)
	}
	return out, rows.Err()
}

// memoryProvenanceMaxRows bounds one provenance read. An erasure report wants a
// COUNT and a sample far more than it wants every row, and an unbounded scan over a
// busy tenant is a foot-gun on the one code path an operator reaches for under
// time pressure.
const memoryProvenanceMaxRows = 5000

// memoryOrphanQuerier lets the scan run either standalone or inside the
// repair's transaction, so the returned report describes the same snapshot the
// UPDATE acted on rather than a re-read that a concurrent writer could shift.
type memoryOrphanQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// memoryOrphanScan is shared by MemoryOrphanScan and MemoryOrphanRepair.
func memoryOrphanScan(ctx context.Context, q memoryOrphanQuerier, targetTenant string) (store.MemoryOrphanReport, error) {
	var rep store.MemoryOrphanReport
	// scope='global' is shared by design (the help index lives there), so "" is
	// its correct home — count it separately and never treat it as an orphan.
	if err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM memory WHERE tenant_id = '' AND scope = 'global'`,
	).Scan(&rep.SkippedGlobal); err != nil {
		return rep, err
	}
	// A collision is an orphan whose (scope, scope_id, key) already exists at the
	// target — the PK, so it cannot be moved without clobbering a live row.
	rows, err := q.QueryContext(ctx,
		`SELECT m.scope, m.scope_id, COUNT(*) AS n,
		        SUM(CASE WHEN t.key IS NOT NULL THEN 1 ELSE 0 END) AS c
		   FROM memory m
		   LEFT JOIN memory t
		     ON t.tenant_id = ? AND t.scope = m.scope
		        AND t.scope_id = m.scope_id AND t.key = m.key
		  WHERE m.tenant_id = '' AND m.scope <> 'global'
		  GROUP BY m.scope, m.scope_id
		  ORDER BY n DESC, m.scope, m.scope_id`,
		targetTenant,
	)
	if err != nil {
		return rep, err
	}
	defer rows.Close()
	for rows.Next() {
		var g store.MemoryOrphanGroup
		var scope string
		if err := rows.Scan(&scope, &g.ScopeID, &g.Rows, &g.Collisions); err != nil {
			return rep, err
		}
		g.Scope = store.MemoryScope(scope)
		rep.Orphaned += g.Rows
		rep.Collisions += g.Collisions
		rep.Groups = append(rep.Groups, g)
	}
	return rep, rows.Err()
}

func (s *Store) MemoryOrphanScan(ctx context.Context, targetTenant string) (store.MemoryOrphanReport, error) {
	if targetTenant == "" {
		return store.MemoryOrphanReport{}, errors.New("memory orphan scan: target tenant may not be empty (that is the legacy partition itself)")
	}
	return memoryOrphanScan(ctx, s.db, targetTenant)
}

func (s *Store) MemoryOrphanRepair(ctx context.Context, targetTenant string, scopeIDs []string) (store.MemoryOrphanReport, error) {
	if targetTenant == "" {
		return store.MemoryOrphanReport{}, errors.New("memory orphan repair: target tenant may not be empty (that is the legacy partition itself)")
	}
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return store.MemoryOrphanReport{}, err
	}
	defer func() { _ = tx.Rollback() }()

	rep, err := memoryOrphanScan(ctx, tx, targetTenant)
	if err != nil {
		return store.MemoryOrphanReport{}, err
	}

	args := []any{targetTenant}
	filter := ""
	if len(scopeIDs) > 0 {
		filter = " AND scope_id IN (" + placeholders(len(scopeIDs)) + ")"
		for _, id := range scopeIDs {
			args = append(args, id)
		}
	}
	args = append(args, targetTenant)
	res, err := tx.ExecContext(ctx,
		`UPDATE memory SET tenant_id = ?
		  WHERE tenant_id = '' AND scope <> 'global'`+filter+`
		    AND NOT EXISTS (
		      SELECT 1 FROM memory t
		       WHERE t.tenant_id = ? AND t.scope = memory.scope
		         AND t.scope_id = memory.scope_id AND t.key = memory.key)`,
		args...,
	)
	if err != nil {
		return store.MemoryOrphanReport{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return store.MemoryOrphanReport{}, err
	}
	if err := tx.Commit(); err != nil {
		return store.MemoryOrphanReport{}, err
	}
	rep.Applied, rep.Moved = true, int(n)
	return rep, nil
}

func (s *Store) MemoryLegacyTenantStats(ctx context.Context) (int, []string, error) {
	var legacy int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM memory WHERE tenant_id = '' AND scope <> 'global'`,
	).Scan(&legacy); err != nil {
		return 0, nil, err
	}
	// Capped: the boot message names a couple of tenants, and an operator with
	// hundreds does not need them all enumerated in a log line.
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT tenant_id FROM memory WHERE tenant_id <> '' ORDER BY tenant_id LIMIT 9`)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var tenants []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return 0, nil, err
		}
		tenants = append(tenants, t)
	}
	return legacy, tenants, rows.Err()
}

// placeholders returns "?, ?, ?" for n — the sqlite tier writes `?` natively.
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// MemoryScopeUsage sums the scope's live footprint in SQL, excluding a namespace.
// The live predicate mirrors MemoryList exactly (unexpired + not superseded) so
// the quota measures what a read would actually surface.
func (s *Store) MemoryScopeUsage(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID string, excludeKeyPrefixes ...string) (int, int, error) {
	// The exclusion is a CONDITIONAL clause, not a sentinel value. An earlier cut
	// used an impossible-string sentinel to keep the query shape fixed; Postgres
	// rejected it outright ("invalid byte sequence for encoding UTF8: 0x00"), and
	// any PRINTABLE sentinel is a value a key could theoretically hold. An empty
	// prefix must exclude NOTHING, and that is simply a different query.
	where := ` WHERE tenant_id = ? AND scope = ? AND scope_id = ?
		    AND (expires_at IS NULL OR expires_at > ?)`
	args := []any{tenantID, string(scope), scopeID, time.Now().UnixNano()}
	for _, prefix := range excludeKeyPrefixes {
		if prefix == "" {
			continue
		}
		where += ` AND key NOT LIKE ? ESCAPE '\'`
		args = append(args, escapeLikePrefix(prefix)+"%")
	}
	// RFC HW Q8: previous values are held data and count against the quota until
	// swept — their bytes only, since a previous value is not a key of its own.
	q := `SELECT (SELECT COUNT(*) FROM memory` + where + ` AND superseded_at IS NULL),
	             (SELECT COALESCE(SUM(LENGTH(key) + LENGTH(value)), 0) FROM memory` + where + ` AND superseded_at IS NULL)
	           + (SELECT COALESCE(SUM(LENGTH(key) + LENGTH(value)), 0) FROM memory_prev` + where + `)`
	all := append(append(append([]any{}, args...), args...), args...)
	var keys, bytes sql.NullInt64
	if err := s.db.QueryRowContext(ctx, q, all...).Scan(&keys, &bytes); err != nil {
		return 0, 0, err
	}
	return int(keys.Int64), int(bytes.Int64), nil
}

// MemoryFullTextSearch is the RFC BL keyword-retrieval leg. SQLite ships no
// tsvector index (the vectors themselves are Postgres-only), so per the
// documented degrade posture this returns (nil, nil) rather than erroring —
// the in-process backend then falls back to pure-vector fusion. We do NOT add
// full-text infra to SQLite.
func (s *Store) MemoryFullTextSearch(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID string, filter store.MemorySearchFilter, queryText string, topK int) ([]store.MemorySearchEntry, error) {
	return nil, nil
}

// SupportsFullText reports false for SQLite regardless of build tag — it ships
// no tsvector index (RFC BL adds full-text only on Postgres+pgvector), so the
// in-process backend takes the cheap pure-vector path rather than paying for a
// keyword round-trip that would always return (nil, nil).
func (s *Store) SupportsFullText() bool {
	return false
}

// MemoryBumpAccessBatch applies access-count deltas additively (RFC BL
// hybrid retrieval, OQ #4). See the Store interface for the semantics.
// SQLite's memory table carries access_count/last_accessed_at (PR1), so this
// is a real update even though SQLite has no vector search: it's wired
// unconditionally and simply never receives bumps when search is unavailable.
// One transaction per flush; each per-row UPDATE reads-then-adds, so
// sequential flushes sum. SQLite serialises writers, so a bump for a row that
// was concurrently deleted is a clean 0-row no-op.
func (s *Store) MemoryBumpAccessBatch(ctx context.Context, bumps []store.MemoryAccessBump) error {
	if len(bumps) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("MemoryBumpAccessBatch begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, b := range bumps {
		ts := b.LastAccess.UnixNano()
		// MAX(COALESCE(last_accessed_at, ts), ts): a NULL last_accessed_at
		// collapses to ts, otherwise take the later of the two.
		if _, err := tx.ExecContext(ctx,
			`UPDATE memory
			    SET access_count = access_count + ?,
			        last_accessed_at = MAX(COALESCE(last_accessed_at, ?), ?)
			  WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND key = ?`,
			b.CountDelta, ts, ts, b.TenantID, string(b.Scope), b.ScopeID, b.Key,
		); err != nil {
			return fmt.Errorf("MemoryBumpAccessBatch update: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("MemoryBumpAccessBatch commit: %w", err)
	}
	return nil
}

// MemorySweep deletes every Memory row whose expires_at has passed.
func (s *Store) MemorySweep(ctx context.Context) (int, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM memory WHERE expires_at IS NOT NULL AND expires_at <= ?`,
		time.Now().UnixNano(),
	)
	if err != nil {
		return 0, err
	}
	// A previous value ends with the key's own expiry (RFC HW §3.5).
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM memory_prev WHERE expires_at IS NOT NULL AND expires_at <= ?`, time.Now().UnixNano()); err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, nil
	}
	return int(n), nil
}

// ---- RFC BL P2: background memory consolidation substrate ----
//
// Timestamps are unix-nano INTEGER (like expires_at / last_accessed_at) and
// nullable timestamps use sql.NullInt64. payload is TEXT-encoded JSON. The
// lease + watermark ops that need a read-decide-write take a pinned connection
// with `BEGIN IMMEDIATE` (a write lock at BEGIN) so the CAS is atomic — same
// pattern MemoryIncrement uses; modernc/sqlite does not map an isolation level
// to BEGIN IMMEDIATE, so we issue it raw.

// MemorySupersede soft-archives one base-memory row. `superseded_at IS NULL`
// makes it idempotent; a missing key is a clean 0-row no-op.
func (s *Store) MemorySupersede(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE memory SET superseded_at = ?
		 WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND key = ?
		   AND superseded_at IS NULL`,
		time.Now().UnixNano(), tenantID, string(scope), scopeID, key,
	)
	return err
}

// MemoryPendingEnqueue appends one durable consolidation-queue row. ID is
// generated when empty; CreatedAt defaults to now(); an empty payload stores
// JSON null.
func (s *Store) MemoryPendingEnqueue(ctx context.Context, row store.MemoryPendingRow) error {
	if row.ID == "" {
		row.ID = newID("mp_")
	}
	createdAt := row.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	payload := row.Payload
	if len(payload) == 0 {
		payload = json.RawMessage("null")
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO memory_pending
		   (id, tenant_id, scope, scope_id, payload, origin, source_session_id, source_run_id, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.ID, row.TenantID, string(row.Scope), row.ScopeID, string(payload),
		row.Origin, row.SourceSessionID, row.SourceRunID, createdAt.UnixNano(),
	)
	return err
}

// MemoryPendingDrain returns up to limit un-drained rows oldest-first without
// marking them drained (ack is separate — at-least-once).
func (s *Store) MemoryPendingDrain(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID string, limit int) ([]store.MemoryPendingRow, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tenant_id, scope, scope_id, payload, origin, source_session_id, source_run_id, created_at, drained_at
		 FROM memory_pending
		 WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND drained_at IS NULL
		 ORDER BY created_at ASC, id ASC
		 LIMIT ?`,
		tenantID, string(scope), scopeID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.MemoryPendingRow
	for rows.Next() {
		var (
			r          store.MemoryPendingRow
			scopeStr   string
			payload    string
			origin     sql.NullString
			srcSession sql.NullString
			srcRun     sql.NullString
			createdNs  int64
			drainedNs  sql.NullInt64
		)
		if err := rows.Scan(&r.ID, &r.TenantID, &scopeStr, &r.ScopeID, &payload, &origin, &srcSession, &srcRun, &createdNs, &drainedNs); err != nil {
			return nil, err
		}
		r.Scope = store.MemoryScope(scopeStr)
		r.Payload = json.RawMessage(payload)
		r.Origin = origin.String
		r.SourceSessionID = srcSession.String
		r.SourceRunID = srcRun.String
		r.CreatedAt = time.Unix(0, createdNs)
		if drainedNs.Valid {
			r.DrainedAt = time.Unix(0, drainedNs.Int64)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// MemoryPendingGet is a point lookup by id within (tenant, scope, scopeID).
// Those three ARE the authorization check — a foreign row is simply not found.
// Deliberately no drained_at filter: the caller resolving provenance has already
// drained the row it is asking about.
func (s *Store) MemoryPendingGet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, id string) (store.MemoryPendingRow, error) {
	var (
		r          store.MemoryPendingRow
		scopeStr   string
		payload    string
		origin     sql.NullString
		srcSession sql.NullString
		srcRun     sql.NullString
		createdNs  int64
		drainedNs  sql.NullInt64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT id, tenant_id, scope, scope_id, payload, origin, source_session_id, source_run_id, created_at, drained_at
		 FROM memory_pending
		 WHERE id = ? AND tenant_id = ? AND scope = ? AND scope_id = ?`,
		id, tenantID, string(scope), scopeID,
	).Scan(&r.ID, &r.TenantID, &scopeStr, &r.ScopeID, &payload, &origin, &srcSession, &srcRun, &createdNs, &drainedNs)
	if errors.Is(err, sql.ErrNoRows) {
		return store.MemoryPendingRow{}, &store.ErrNotFound{Kind: "memory_pending", ID: id}
	}
	if err != nil {
		return store.MemoryPendingRow{}, err
	}
	r.Scope = store.MemoryScope(scopeStr)
	r.Payload = json.RawMessage(payload)
	r.Origin = origin.String
	r.SourceSessionID = srcSession.String
	r.SourceRunID = srcRun.String
	r.CreatedAt = time.Unix(0, createdNs)
	if drainedNs.Valid {
		r.DrainedAt = time.Unix(0, drainedNs.Int64)
	}
	return r, nil
}

// MemoryPendingAck marks the given ids drained. `drained_at IS NULL` keeps it
// idempotent; an unknown id is skipped; an empty slice is a no-op.
func (s *Store) MemoryPendingAck(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders := make([]string, len(ids))
	args := []any{time.Now().UnixNano(), tenantID, string(scope), scopeID}
	for i, id := range ids {
		placeholders[i] = "?"
		args = append(args, id)
	}
	// #nosec G202 -- placeholders is a "?" list; the ids are bound
	_, err := s.db.ExecContext(ctx,
		`UPDATE memory_pending SET drained_at = ?
		 WHERE tenant_id = ? AND scope = ? AND scope_id = ?
		   AND drained_at IS NULL AND id IN (`+strings.Join(placeholders, ",")+`)`,
		args...,
	)
	return err
}

// MemoryPendingPruneDrained deletes up to limit rows acked before `before`.
// Undrained rows are never touched.
func (s *Store) MemoryPendingPruneDrained(ctx context.Context, before time.Time, limit int) (int, error) {
	if limit <= 0 {
		limit = 1000
	}
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM memory_pending WHERE rowid IN (
		   SELECT rowid FROM memory_pending
		    WHERE drained_at IS NOT NULL AND drained_at < ?
		    LIMIT ?)`,
		before.UnixNano(), limit,
	)
	if err != nil {
		return 0, fmt.Errorf("memory pending prune drained: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("memory pending prune drained: %w", err)
	}
	return int(n), nil
}

// MemoryPendingTargets returns the scope ids under (tenant, scope) with queued
// undrained work, the longest-waiting first.
func (s *Store) MemoryPendingTargets(ctx context.Context, tenantID string, scope store.MemoryScope, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT scope_id FROM memory_pending
		 WHERE tenant_id = ? AND scope = ? AND drained_at IS NULL
		 GROUP BY scope_id
		 ORDER BY MIN(created_at) ASC, scope_id ASC
		 LIMIT ?`,
		tenantID, string(scope), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("memory pending targets: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("memory pending targets: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// MemoryPendingTargetsAllTenants returns every (tenant, scope id) under scope
// with queued undrained work, the longest-waiting first.
func (s *Store) MemoryPendingTargetsAllTenants(ctx context.Context, scope store.MemoryScope, limit int) ([]store.MemoryPendingTarget, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT tenant_id, scope_id FROM memory_pending
		 WHERE scope = ? AND drained_at IS NULL
		 GROUP BY tenant_id, scope_id
		 ORDER BY MIN(created_at) ASC, tenant_id ASC, scope_id ASC
		 LIMIT ?`,
		string(scope), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("memory pending targets (all tenants): %w", err)
	}
	defer rows.Close()
	var out []store.MemoryPendingTarget
	for rows.Next() {
		var tgt store.MemoryPendingTarget
		if err := rows.Scan(&tgt.TenantID, &tgt.ScopeID); err != nil {
			return nil, fmt.Errorf("memory pending targets (all tenants): %w", err)
		}
		out = append(out, tgt)
	}
	return out, rows.Err()
}

// SnapshotReadMemoryPending returns every un-drained queue row, every tenant's
// and target's, each target's rows in drain order.
func (s *Store) SnapshotReadMemoryPending(ctx context.Context, check ...func(store.MemoryPendingRow) error) ([]store.MemoryPendingRow, error) {
	return s.readMemoryPending(ctx, check, `drained_at IS NULL`)
}

// readMemoryPending reads the queue rows a fixed WHERE selects, in one stable
// order. where is never caller text.
func (s *Store) readMemoryPending(ctx context.Context, check []func(store.MemoryPendingRow) error, where string, args ...any) ([]store.MemoryPendingRow, error) {
	// #nosec G202 -- where is a constant of this package or sqlshared; values are bound
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tenant_id, scope, scope_id, payload, origin, source_session_id, source_run_id, created_at
		 FROM memory_pending
		 WHERE `+where+`
		 ORDER BY tenant_id, scope, scope_id, created_at, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("read memory_pending: %w", err)
	}
	defer rows.Close()
	var out []store.MemoryPendingRow
	for rows.Next() {
		var (
			r          store.MemoryPendingRow
			scopeStr   string
			payload    string
			origin     sql.NullString
			srcSession sql.NullString
			srcRun     sql.NullString
			createdNs  int64
		)
		if err := rows.Scan(&r.ID, &r.TenantID, &scopeStr, &r.ScopeID, &payload, &origin, &srcSession, &srcRun, &createdNs); err != nil {
			return nil, fmt.Errorf("read memory_pending: %w", err)
		}
		r.Scope = store.MemoryScope(scopeStr)
		r.Payload = json.RawMessage(payload)
		r.Origin = origin.String
		r.SourceSessionID = srcSession.String
		r.SourceRunID = srcRun.String
		r.CreatedAt = time.Unix(0, createdNs)
		if err := store.CheckRow(r, check); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SnapshotRestoreMemoryPending inserts one queue row un-drained; a row already
// on the id stands, drained or not. The conflict target is the key, not INSERT
// OR IGNORE, which would also swallow a NOT NULL failure as "already here".
func (s *Store) SnapshotRestoreMemoryPending(ctx context.Context, row store.MemoryPendingRow) (bool, error) {
	if row.ID == "" {
		return false, fmt.Errorf("snapshot restore memory_pending: id required")
	}
	createdAt := row.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	payload := row.Payload
	if len(payload) == 0 {
		payload = json.RawMessage("null")
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO memory_pending
		   (id, tenant_id, scope, scope_id, payload, origin, source_session_id, source_run_id, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO NOTHING`,
		row.ID, row.TenantID, string(row.Scope), row.ScopeID, string(payload),
		row.Origin, row.SourceSessionID, row.SourceRunID, createdAt.UnixNano(),
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore memory_pending: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("snapshot restore memory_pending: %w", err)
	}
	return n > 0, nil
}

// MemoryCursorGet is a get-or-default: a target with no row returns a
// zero-watermark, unleased row rather than ErrNotFound.
func (s *Store) MemoryCursorGet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID string) (store.MemoryCursorRow, error) {
	out := store.MemoryCursorRow{TenantID: tenantID, Scope: scope, ScopeID: scopeID}
	var (
		wmComp    sql.NullInt64
		leaseExp  sql.NullInt64
		updatedNs int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT watermark_completed_at, watermark_session_id, leased_by, lease_expires_at, updated_at
		 FROM memory_cursors WHERE tenant_id = ? AND scope = ? AND scope_id = ?`,
		tenantID, string(scope), scopeID,
	).Scan(&wmComp, &out.WatermarkSessionID, &out.LeasedBy, &leaseExp, &updatedNs)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return store.MemoryCursorRow{}, err
	}
	if wmComp.Valid {
		out.WatermarkCompletedAt = time.Unix(0, wmComp.Int64)
	}
	if leaseExp.Valid {
		out.LeaseExpiresAt = time.Unix(0, leaseExp.Int64)
	}
	out.UpdatedAt = time.Unix(0, updatedNs)
	return out, nil
}

// MemoryCursorLease acquires (or re-acquires) the lease inside a BEGIN
// IMMEDIATE transaction so the read-decide-write CAS is atomic against a
// racing replica. Acquires iff unleased, expired, or already owner.
func (s *Store) MemoryCursorLease(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, owner string, now time.Time, ttl time.Duration) (store.MemoryCursorRow, bool, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return store.MemoryCursorRow{}, false, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return store.MemoryCursorRow{}, false, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	nowNs := now.UnixNano()
	expNs := now.Add(ttl).UnixNano()
	var (
		leasedBy string
		leaseExp sql.NullInt64
	)
	err = conn.QueryRowContext(ctx,
		`SELECT leased_by, lease_expires_at FROM memory_cursors
		 WHERE tenant_id = ? AND scope = ? AND scope_id = ?`,
		tenantID, string(scope), scopeID,
	).Scan(&leasedBy, &leaseExp)
	exists := !errors.Is(err, sql.ErrNoRows)
	if exists && err != nil {
		return store.MemoryCursorRow{}, false, err
	}
	canAcquire := !exists || leasedBy == "" || !leaseExp.Valid || leaseExp.Int64 <= nowNs || leasedBy == owner
	acquired := false
	if canAcquire {
		if exists {
			if _, err := conn.ExecContext(ctx,
				`UPDATE memory_cursors SET leased_by = ?, lease_expires_at = ?, updated_at = ?
				 WHERE tenant_id = ? AND scope = ? AND scope_id = ?`,
				owner, expNs, nowNs, tenantID, string(scope), scopeID,
			); err != nil {
				return store.MemoryCursorRow{}, false, err
			}
		} else {
			if _, err := conn.ExecContext(ctx,
				`INSERT INTO memory_cursors (tenant_id, scope, scope_id, leased_by, lease_expires_at, updated_at)
				 VALUES (?, ?, ?, ?, ?, ?)`,
				tenantID, string(scope), scopeID, owner, expNs, nowNs,
			); err != nil {
				return store.MemoryCursorRow{}, false, err
			}
		}
		acquired = true
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return store.MemoryCursorRow{}, false, err
	}
	committed = true

	row, gerr := s.MemoryCursorGet(ctx, tenantID, scope, scopeID)
	if gerr != nil {
		return store.MemoryCursorRow{}, acquired, gerr
	}
	return row, acquired, nil
}

// MemoryCursorAdvance advances the composite watermark monotonically IFF owner
// holds a non-expired lease. Uses a BEGIN IMMEDIATE transaction: the ownership
// check errors with "not lease owner"; a backward/equal advance is a no-op.
func (s *Store) MemoryCursorAdvance(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, owner string, completedAt time.Time, sessionID string) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	nowNs := time.Now().UnixNano()
	var (
		leasedBy string
		leaseExp sql.NullInt64
		wmComp   sql.NullInt64
		wmSess   string
	)
	err = conn.QueryRowContext(ctx,
		`SELECT leased_by, lease_expires_at, watermark_completed_at, watermark_session_id
		 FROM memory_cursors WHERE tenant_id = ? AND scope = ? AND scope_id = ?`,
		tenantID, string(scope), scopeID,
	).Scan(&leasedBy, &leaseExp, &wmComp, &wmSess)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("memory cursor advance: not lease owner (owner=%q, no lease)", owner)
	}
	if err != nil {
		return err
	}
	if leasedBy != owner || !leaseExp.Valid || leaseExp.Int64 <= nowNs {
		return fmt.Errorf("memory cursor advance: not lease owner (owner=%q)", owner)
	}
	completedNs := completedAt.UnixNano()
	monotonic := !wmComp.Valid || completedNs > wmComp.Int64 ||
		(completedNs == wmComp.Int64 && sessionID > wmSess)
	if monotonic {
		if _, err := conn.ExecContext(ctx,
			`UPDATE memory_cursors SET watermark_completed_at = ?, watermark_session_id = ?, updated_at = ?
			 WHERE tenant_id = ? AND scope = ? AND scope_id = ?`,
			completedNs, sessionID, nowNs, tenantID, string(scope), scopeID,
		); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

// MemoryCursorRelease clears the lease IFF held by owner. Idempotent no-op
// otherwise; the watermark is untouched.
func (s *Store) MemoryCursorRelease(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, owner string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE memory_cursors SET leased_by = '', lease_expires_at = NULL, updated_at = ?
		 WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND leased_by = ?`,
		time.Now().UnixNano(), tenantID, string(scope), scopeID, owner,
	)
	return err
}

// MemoryCursorReleaseByOwner frees every lease this owner holds. See the
// interface doc for why it takes no tenant: a run id is globally unique, so
// matching on it alone cannot reach another run's lease.
func (s *Store) MemoryCursorReleaseByOwner(ctx context.Context, owner string) (int, error) {
	// An empty owner would match every unleased row (leased_by = '') and
	// "release" them all, which is a no-op in effect but a lie in the count —
	// and it would mask a caller that lost track of its run id.
	if owner == "" {
		return 0, nil
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE memory_cursors SET leased_by = '', lease_expires_at = NULL, updated_at = ?
		 WHERE leased_by = ?`,
		time.Now().UnixNano(), owner,
	)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// ---- v0.8.4 Channel tool ----
//
// All five methods are single-table operations against
// channel_messages / channel_cursors. Per-(channel, scope, scope_id)
// reads use the composite primary key directly — no extra index
// needed. The expires_at filter happens at read time AND in the
// sweeper; readers never see expired rows even if the sweeper has
// lagged.

// ChannelPublish appends one message and trims the channel down to
// maxMessages inside the same txn (oldest rows go first). maxMessages
// <= 0 disables the trim. Returns the assigned id and the trim count.
//
// v0.8.6: visible_at + published_by_user_id are honoured. Deferred
// publishes (VisibleAt > now) land in storage immediately but are
// hidden from reads until visible_at <= now; the tool layer's
// scheduler schedules a Bus.Notify(channel) at visible_at so
// long-poll subscribers wake on time.
func (s *Store) ChannelPublish(ctx context.Context, msg store.ChannelMessage, maxMessages int) (string, int, error) {
	s.channelOrder.RLock()
	defer s.channelOrder.RUnlock()
	now := time.Now()
	msg.ID = store.MintChannelMessageID(now)
	msg.PublishedAt = now
	if msg.VisibleAt.IsZero() || msg.VisibleAt.Before(now) {
		msg.VisibleAt = now
	}

	var expiresAt any
	if !msg.ExpiresAt.IsZero() {
		expiresAt = msg.ExpiresAt.UnixNano()
	}
	var publishedByUserID any
	if msg.PublishedByUserID != "" {
		publishedByUserID = msg.PublishedByUserID
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO channel_messages(id, channel, scope, scope_id, payload, published_at, expires_at, visible_at, published_by_user_id, tenant_id, origin, hook_tenant, requested_visible_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		msg.ID, msg.Channel, string(msg.Scope), msg.ScopeID, string(msg.Payload),
		now.UnixNano(), expiresAt, msg.VisibleAt.UnixNano(), publishedByUserID, msg.TenantID,
		msg.Origin, hookTenantArg(msg), requestedVisibleArg(msg),
	); err != nil {
		return "", 0, err
	}

	dropped := 0
	if maxMessages > 0 {
		// Trim by deleting the oldest rows beyond maxMessages. We
		// ORDER BY id (= publish time) so the trim is deterministic.
		// The subquery selects the surviving "keep" set; everything
		// older is dropped. This is the lossy-on-overflow shape from
		// the v0.8.4 RFC — publisher never blocks.
		//
		// The `id != ?` clause protects against the Postgres
		// READ-COMMITTED race where two concurrent publishers to the
		// same (channel, scope, scope_id) can each see the other's
		// committed row inside their own trim subquery. Without this
		// guard, A's INSERT X + concurrent B's commit of Y > X means
		// A's trim subquery picks Y as top-N (excluding X by lex
		// order) and A's DELETE removes its own just-inserted X.
		// A then commits and reports success to its caller, but X
		// is gone. With the guard, the just-inserted row is never
		// in the DELETE candidate set under any race.
		//
		// SQLite is single-writer (WAL) so the race doesn't occur,
		// but the guard adds no cost and keeps the two backends'
		// SQL identical.
		//
		// v0.8.6: the trim subquery orders by (visible_at, id) DESC
		// to match the read path's delivery order. With pure id DESC
		// (= publish-time order) a deferred message published earlier
		// but with future visible_at would sort BEFORE a later
		// immediate publish — the trim would drop the deferred row
		// silently, even though it represents pending work the
		// subscriber will eventually want to see.
		res, err := tx.ExecContext(ctx,
			`DELETE FROM channel_messages
			 WHERE tenant_id = ? AND channel = ? AND scope = ? AND scope_id = ?
			   AND id != ?
			   AND id NOT IN (
			     SELECT id FROM channel_messages
			      WHERE tenant_id = ? AND channel = ? AND scope = ? AND scope_id = ?
			      ORDER BY visible_at DESC, id DESC
			      LIMIT ?
			   )`,
			msg.TenantID, msg.Channel, string(msg.Scope), msg.ScopeID, msg.ID,
			msg.TenantID, msg.Channel, string(msg.Scope), msg.ScopeID,
			maxMessages,
		)
		if err != nil {
			return "", 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			dropped = int(n)
		}
	}
	commitStart := time.Now()
	if err := tx.Commit(); err != nil {
		return "", 0, err
	}
	// Debug-level parity with the postgres backend's diagnostic — see
	// internal/store/postgres/postgres.go for the hypothesis background.
	// SQLite is single-writer (WAL) so the commit-visibility race shouldn't
	// apply, but logging here lets us A/B the same load against both
	// backends and confirm the race is Postgres-specific.
	slog.Debug("channel publish", "channel", msg.Channel, "id", msg.ID, "commit_us", time.Since(commitStart).Microseconds())
	return msg.ID, dropped, nil
}

// ChannelSubscribe reads up to `limit` messages newer than fromCursor.
// fromCursor == "" || "cur_0" → from the oldest non-expired row.
// Returns the batch + the id of the LAST message as nextCursor.
func (s *Store) ChannelSubscribe(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID, fromCursor string, limit int) ([]store.ChannelMessage, string, error) {
	return s.channelRead(ctx, sharedCursorKey(tenantID, channel, scope, scopeID), fromCursor, limit)
}

// ChannelReadAs reads as one subscriber (RFC HL §1.1); see store.ChannelStore.
func (s *Store) ChannelReadAs(ctx context.Context, key store.ChannelCursorKey, fromCursor string, limit int) ([]store.ChannelMessage, string, error) {
	return s.channelRead(ctx, key, fromCursor, limit)
}

// sharedCursorKey is the shared subscriber's key: the cursor every reader of
// (channel, scope, scope_id) in tenantID uses.
func sharedCursorKey(tenantID, channel string, scope store.MemoryScope, scopeID string) store.ChannelCursorKey {
	return store.ChannelCursorKey{TenantID: tenantID, Channel: channel, Scope: scope, ScopeID: scopeID, Subscriber: store.ChannelSharedSubscriber}
}

// ChannelPeek is identical to ChannelSubscribe (non-consuming — the
// cursor table is never touched on either path). The semantic
// difference lives entirely in the tool layer: Subscribe optionally
// commits the returned cursor on the next call, Peek never does.
func (s *Store) ChannelPeek(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID, fromCursor string, limit int) ([]store.ChannelMessage, error) {
	msgs, _, err := s.channelRead(ctx, sharedCursorKey(tenantID, channel, scope, scopeID), fromCursor, limit)
	return msgs, err
}

// ChannelRelease makes the `count` oldest held messages deliverable now.
//
// BEGIN IMMEDIATE, not a deferred transaction: this reads the held set and
// then writes it, and a deferred txn takes the write lock only at the UPDATE
// — two concurrent releases would both read the same ids and the second's
// upgrade could fail busy. Same pattern, and the same reason, as
// MemoryIncrement.
//
// The UPDATE re-states the held predicate so a row another releaser already
// took can never be released twice, whatever the isolation level does.
func (s *Store) ChannelRelease(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID string, count int) ([]string, int, error) {
	if count <= 0 {
		count = 1
	}
	s.channelOrder.RLock()
	defer s.channelOrder.RUnlock()
	now := time.Now()
	nowNs := now.UnixNano()
	heldNs := store.ChannelHeldVisibleAt().UnixNano()

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return nil, 0, fmt.Errorf("channel release begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	rows, err := conn.QueryContext(ctx,
		`SELECT id FROM channel_messages
		  WHERE tenant_id = ? AND channel = ? AND scope = ? AND scope_id = ?
		    AND visible_at = ?
		    AND (expires_at IS NULL OR expires_at > ?)
		  ORDER BY id ASC
		  LIMIT ?`,
		tenantID, channel, string(scope), scopeID, heldNs, nowNs, count)
	if err != nil {
		return nil, 0, fmt.Errorf("channel release select: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, err
	}
	rows.Close()

	for _, id := range ids {
		if _, err := conn.ExecContext(ctx,
			`UPDATE channel_messages SET visible_at = ? WHERE id = ? AND visible_at = ?`,
			nowNs, id, heldNs); err != nil {
			return nil, 0, fmt.Errorf("channel release update: %w", err)
		}
	}

	var stillHeld int
	if err := conn.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM channel_messages
		  WHERE tenant_id = ? AND channel = ? AND scope = ? AND scope_id = ?
		    AND visible_at = ?
		    AND (expires_at IS NULL OR expires_at > ?)`,
		tenantID, channel, string(scope), scopeID, heldNs, nowNs).Scan(&stillHeld); err != nil {
		return nil, 0, fmt.Errorf("channel release remaining: %w", err)
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, 0, fmt.Errorf("channel release commit: %w", err)
	}
	committed = true
	return ids, stillHeld, nil
}

func (s *Store) ChannelStats(ctx context.Context) ([]store.ChannelStats, error) {
	now := time.Now().UnixNano()
	held, hook := store.ChannelHeldVisibleAt().UnixNano(), store.ChannelHookHeldVisibleAt().UnixNano()
	rows, err := s.db.QueryContext(ctx, `
		SELECT tenant_id, channel, COUNT(*),
		       MIN(CASE WHEN visible_at < ? THEN visible_at END), MAX(CASE WHEN visible_at < ? THEN visible_at END),
		       SUM(CASE WHEN visible_at = ? THEN 1 ELSE 0 END), SUM(CASE WHEN visible_at = ? THEN 1 ELSE 0 END)
		FROM channel_messages
		WHERE (expires_at IS NULL OR expires_at > ?)
		GROUP BY tenant_id, channel
		ORDER BY tenant_id, channel`, held, held, held, hook, now)
	if err != nil {
		return nil, fmt.Errorf("channel stats query: %w", err)
	}
	defer rows.Close()

	var out []store.ChannelStats
	for rows.Next() {
		var (
			tenantID         string
			name             string
			count            int64
			oldestNS, newest sql.NullInt64
			nHeld, nAwaiting int64
		)
		if err := rows.Scan(&tenantID, &name, &count, &oldestNS, &newest, &nHeld, &nAwaiting); err != nil {
			return nil, fmt.Errorf("channel stats scan: %w", err)
		}
		st := store.ChannelStats{Channel: name, TenantID: tenantID, MessageCount: count, Held: nHeld, AwaitingHooks: nAwaiting}
		if oldestNS.Valid {
			st.OldestVisibleAt = time.Unix(0, oldestNS.Int64).UTC()
		}
		if newest.Valid {
			st.NewestVisibleAt = time.Unix(0, newest.Int64).UTC()
		}
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("channel stats iterate: %w", err)
	}
	return out, nil
}

// BackfillAgentDefSystemPromptBase walks rows missing the
// system_prompt_base JSON field + copies system_prompt into it. See
// store.Store doc for the rationale (PR #186 follow-up).
func (s *Store) BackfillAgentDefSystemPromptBase(ctx context.Context) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT def_id, definition FROM agent_defs`)
	if err != nil {
		return 0, fmt.Errorf("backfill system_prompt_base read: %w", err)
	}
	type pending struct {
		DefID string
		Def   []byte
	}
	var todo []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.DefID, &p.Def); err != nil {
			rows.Close()
			return 0, fmt.Errorf("backfill system_prompt_base scan: %w", err)
		}
		todo = append(todo, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("backfill system_prompt_base iterate: %w", err)
	}

	n := 0
	for _, p := range todo {
		updated, ok, err := store.BackfillSystemPromptBase(p.Def)
		if err != nil {
			// Hand-edited row with broken JSON — log + skip rather than
			// abort the whole backfill. The read-side normalizer in
			// internal/lookup will still fill SystemPromptBase at runtime,
			// but this log line is the operator's only signal that a row
			// was left untouched.
			slog.Warn("agent_defs: backfill system_prompt_base: JSON parse failed, skipping", "def_id", p.DefID, "err", err)
			continue
		}
		if !ok {
			continue
		}
		if _, err := s.db.ExecContext(ctx,
			`UPDATE agent_defs SET definition = ? WHERE def_id = ?`,
			updated, p.DefID); err != nil {
			return n, fmt.Errorf("backfill system_prompt_base update %s: %w", p.DefID, err)
		}
		n++
	}
	return n, nil
}

// BackfillAgentDefContentSHA256 walks NULL/empty rows + populates the
// column via the injected signFn. See store.Store doc for invariants.
func (s *Store) BackfillAgentDefContentSHA256(ctx context.Context, signFn func(name string, def []byte) (string, error)) (int, error) {
	return s.backfillContentSHA256(ctx, "agent_defs", signFn)
}

// BackfillSkillDefContentSHA256 — mirror against skill_defs.
func (s *Store) BackfillSkillDefContentSHA256(ctx context.Context, signFn func(name string, def []byte) (string, error)) (int, error) {
	return s.backfillContentSHA256(ctx, "skill_defs", signFn)
}

func (s *Store) backfillContentSHA256(ctx context.Context, table string, signFn func(name string, def []byte) (string, error)) (int, error) {
	if table != "agent_defs" && table != "skill_defs" && table != "mcp_server_defs" {
		return 0, fmt.Errorf("backfill: unexpected table %q", table)
	}
	// Table name is whitelisted above, so safe to interpolate; we
	// avoid prepared-statement reuse on the read because the column
	// list is identical for both tables.
	// #nosec G202 -- table is checked against the three def tables above
	rows, err := s.db.QueryContext(ctx,
		`SELECT def_id, name, definition FROM `+table+` WHERE content_sha256 IS NULL OR content_sha256 = ''`)
	if err != nil {
		return 0, fmt.Errorf("backfill %s read: %w", table, err)
	}
	type pending struct {
		DefID string
		Name  string
		Def   []byte
	}
	var todo []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.DefID, &p.Name, &p.Def); err != nil {
			rows.Close()
			return 0, fmt.Errorf("backfill %s scan: %w", table, err)
		}
		todo = append(todo, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("backfill %s iterate: %w", table, err)
	}

	n := 0
	for _, p := range todo {
		hash, err := signFn(p.Name, p.Def)
		if err != nil {
			return n, fmt.Errorf("backfill %s sign def_id=%s: %w", table, p.DefID, err)
		}
		// #nosec G202 -- table is checked against the three def tables above; values are bound
		if _, err := s.db.ExecContext(ctx,
			`UPDATE `+table+` SET content_sha256 = ? WHERE def_id = ?`,
			hash, p.DefID); err != nil {
			return n, fmt.Errorf("backfill %s update def_id=%s: %w", table, p.DefID, err)
		}
		n++
	}
	return n, nil
}

// channelRead is the shared read body for Subscribe + Peek. expired-
// at-read-time filter applies on both paths.
//
// v0.8.6: cursor is a (visible_at, msg_id) tuple. Delivery order =
// visible_at first, then msg_id within the same visible_at. The
// `visible_at <= now` filter hides deferred publishes until their
// delivery time. nextCursor encodes the LAST row's (visible_at, id)
// so subscribers can pick up exactly where they left off, including
// deferred messages that become visible later than other messages
// published in between.
func (s *Store) channelRead(ctx context.Context, key store.ChannelCursorKey, fromCursor string, limit int) ([]store.ChannelMessage, string, error) {
	tenantID, channel, scope, scopeID := key.TenantID, key.Channel, key.Scope, key.ScopeID
	own, shared := store.ChannelReadTenants(tenantID, scope)
	if limit <= 0 {
		limit = 10
	}
	cursorVisibleAt, cursorMsgID, fromOldest, err := store.DecodeChannelCursor(fromCursor)
	if err != nil {
		return nil, "", err
	}

	// Only the shared subscriber can hold the operator layer's cursor as a
	// fallback; a named one's cursor is always its own (store.ChannelReadAs).
	ownFromStart := false
	if !fromOldest && key.Subscriber == store.ChannelSharedSubscriber {
		if ownFromStart, err = ownLayerFromStart(ctx, s.db, tenantID, channel, scope, scopeID, fromCursor, cursorMsgID); err != nil {
			return nil, "", err
		}
	}

	now := s.channelReadBound()
	var (
		rows  *sql.Rows
		qErr  error
		query string
	)
	if fromOldest {
		query = `SELECT id, payload, published_at, expires_at, visible_at, published_by_user_id, tenant_id, COALESCE(origin, '')
			 FROM channel_messages
			 WHERE tenant_id IN (?, ?) AND channel = ? AND scope = ? AND scope_id = ?
			   AND visible_at <= ?
			   AND (expires_at IS NULL OR expires_at > ?)
			 ORDER BY visible_at ASC, id ASC
			 LIMIT ?`
		rows, qErr = s.db.QueryContext(ctx, query,
			own, shared, channel, string(scope), scopeID, now, now, limit)
	} else {
		// Strictly-greater-than tuple comparison: (visible_at, id) > (cv, cid).
		// With ownFromStart the cursor bounds the operator layer only (own is
		// then a tenant, never the operator's "").
		after := `(visible_at > ? OR (visible_at = ? AND id > ?))`
		args := []any{own, shared, channel, string(scope), scopeID, now, now}
		if ownFromStart {
			after = `(tenant_id = ? OR ` + after + `)`
			args = append(args, own)
		}
		args = append(args, cursorVisibleAt.UnixNano(), cursorVisibleAt.UnixNano(), cursorMsgID, limit)
		query = `SELECT id, payload, published_at, expires_at, visible_at, published_by_user_id, tenant_id, COALESCE(origin, '')
			 FROM channel_messages
			 WHERE tenant_id IN (?, ?) AND channel = ? AND scope = ? AND scope_id = ?
			   AND visible_at <= ?
			   AND (expires_at IS NULL OR expires_at > ?)
			   AND ` + after + `
			 ORDER BY visible_at ASC, id ASC
			 LIMIT ?`
		rows, qErr = s.db.QueryContext(ctx, query, args...)
	}
	if qErr != nil {
		return nil, "", qErr
	}
	defer rows.Close()

	var msgs []store.ChannelMessage
	var lastVisibleAt time.Time
	var lastID string
	for rows.Next() {
		var (
			id                string
			payload           string
			publishedAt       int64
			expiresAt         sql.NullInt64
			visibleAt         int64
			publishedByUserID sql.NullString
			msgTenant         string
			msgOrigin         string
		)
		if err := rows.Scan(&id, &payload, &publishedAt, &expiresAt, &visibleAt, &publishedByUserID, &msgTenant, &msgOrigin); err != nil {
			return nil, "", err
		}
		msg := store.ChannelMessage{
			ID:          id,
			Channel:     channel,
			TenantID:    msgTenant,
			Origin:      msgOrigin,
			Scope:       scope,
			ScopeID:     scopeID,
			Payload:     json.RawMessage(payload),
			PublishedAt: time.Unix(0, publishedAt),
			VisibleAt:   time.Unix(0, visibleAt),
		}
		if expiresAt.Valid {
			msg.ExpiresAt = time.Unix(0, expiresAt.Int64)
		}
		if publishedByUserID.Valid {
			msg.PublishedByUserID = publishedByUserID.String
		}
		msgs = append(msgs, msg)
		lastVisibleAt = msg.VisibleAt
		lastID = id
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	var nextCursor string
	if lastID != "" {
		nextCursor = store.EncodeChannelCursor(lastVisibleAt, lastID)
	}
	return msgs, nextCursor, nil
}

// ChannelAck commits cursor to the per-subscriber row. Rejects cursor
// values older than the currently committed one (lexicographic order
// matches tuple order because the v0.8.6 cursor format encodes
// visible_at as a fixed-width hex prefix). Idempotent re-ack of the
// SAME cursor is a no-op.
func (s *Store) ChannelAck(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID, cursor string) error {
	return s.ChannelAckAs(ctx, sharedCursorKey(tenantID, channel, scope, scopeID), cursor)
}

// ChannelAckAs commits one subscriber's cursor; see ChannelAck.
func (s *Store) ChannelAckAs(ctx context.Context, key store.ChannelCursorKey, cursor string) error {
	if cursor == "" || cursor == "cur_0" {
		return nil // nothing to commit
	}
	// Validate format — reject legacy `msg_<hex>` cursors and garbage
	// rather than silently storing them.
	if _, _, _, err := store.DecodeChannelCursor(cursor); err != nil {
		return err
	}
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Against the subscriber's OWN cursor, not the operator-layer fallback: a
	// tenant that has never acked reads its own layer from the start (see
	// ownLayerFromStart), so its first ack can lie before the operator's
	// cursor without rewinding anything it holds.
	existing, _, err := cursorOf(ctx, tx, key.TenantID, key)
	if err != nil {
		return err
	}
	if existing != "" && cursor < existing {
		return store.ErrChannelCursorRegression
	}
	if existing == cursor {
		return tx.Commit() // idempotent
	}

	now := time.Now().UnixNano()
	// ON CONFLICT targets uniq_channel_cursors_subscriber (added in
	// addIndexes; the same columns as the PK) — see the memory upsert
	// precedent. The WHERE only restates the check above, which BEGIN
	// IMMEDIATE already makes safe from another writer; the postgres twin,
	// whose transactions do overlap, depends on it.
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO channel_cursors(channel, scope, scope_id, cursor, updated_at, tenant_id, subscriber)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(tenant_id, channel, scope, scope_id, subscriber) DO UPDATE SET
		    cursor = excluded.cursor,
		    updated_at = excluded.updated_at
		 WHERE excluded.cursor > channel_cursors.cursor`,
		key.Channel, string(key.Scope), key.ScopeID, cursor, now, key.TenantID, key.Subscriber,
	); err != nil {
		return err
	}
	if err := sqlshared.TeamWalkLimitAckedTx(ctx, sqlshared.SQLiteConn(tx.conn), key, cursor); err != nil {
		return err
	}
	return tx.Commit()
}

// ChannelCommittedCursor returns the last cursor ack'd for a
// subscriber, or empty string when none.
func (s *Store) ChannelCommittedCursor(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID string) (string, error) {
	return committedCursor(ctx, s.db, sharedCursorKey(tenantID, channel, scope, scopeID))
}

// ChannelCommittedCursorAs is one subscriber's committed cursor.
func (s *Store) ChannelCommittedCursorAs(ctx context.Context, key store.ChannelCursorKey) (string, error) {
	return committedCursor(ctx, s.db, key)
}

// committedCursor is a subscriber's cursor: its own tenant's, or — for the
// shared subscriber on a global channel it has never acked since the split —
// the operator layer's, the cursor every tenant shared before. A named
// subscriber never had one there.
func committedCursor(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, key store.ChannelCursorKey) (string, error) {
	tenants := []string{key.TenantID}
	if key.Subscriber == store.ChannelSharedSubscriber && store.ChannelCursorFallback(key.TenantID, key.Scope) {
		tenants = append(tenants, store.ChannelOperatorTenant)
	}
	for _, t := range tenants {
		cursor, ok, err := cursorOf(ctx, q, t, key)
		if err != nil || ok {
			return cursor, err
		}
	}
	return "", nil
}

// cursorOf is key's subscriber's own committed cursor in tenantID (the key's
// tenant, or the operator layer for the fallback), with no fallback; ok is
// false when it has none.
func cursorOf(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, tenantID string, key store.ChannelCursorKey) (string, bool, error) {
	var cursor string
	err := q.QueryRowContext(ctx,
		`SELECT cursor FROM channel_cursors WHERE tenant_id = ? AND channel = ? AND scope = ? AND scope_id = ? AND subscriber = ?`,
		tenantID, key.Channel, string(key.Scope), key.ScopeID, key.Subscriber,
	).Scan(&cursor)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return cursor, err == nil, err
}

// ownLayerFromStart reports whether a read from fromCursor takes the reader's
// own layer from the start and applies the cursor to the operator layer only.
//
// A tenant that has never acked a global channel resumes from the operator
// layer's cursor (committedCursor's fallback). That position says nothing about
// the tenant's own layer, which the operator's subscribers never read: bounding
// both layers by it skipped, for good, everything the tenant itself published
// before it. The store cannot see where a cursor came from, so it takes one at
// or before the operator's cursor as that fallback — unless the cursor names
// one of the tenant's own messages, which it can only have got by reading its
// own layer. The residual cost is a tenant paging explicitly from an operator
// message before the operator's cursor seeing its own messages again: a
// repeat, never a loss.
func ownLayerFromStart(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, tenantID, channel string, scope store.MemoryScope, scopeID, fromCursor, cursorMsgID string) (bool, error) {
	if !store.ChannelCursorFallback(tenantID, scope) {
		return false, nil
	}
	shared := sharedCursorKey(tenantID, channel, scope, scopeID)
	if _, has, err := cursorOf(ctx, q, tenantID, shared); err != nil || has {
		return false, err
	}
	opCursor, has, err := cursorOf(ctx, q, store.ChannelOperatorTenant, shared)
	if err != nil || !has || fromCursor > opCursor {
		return false, err
	}
	var ownMsg int
	err = q.QueryRowContext(ctx,
		`SELECT 1 FROM channel_messages WHERE tenant_id = ? AND channel = ? AND scope = ? AND scope_id = ? AND id = ?`,
		tenantID, channel, string(scope), scopeID, cursorMsgID,
	).Scan(&ownMsg)
	if err == sql.ErrNoRows {
		return true, nil
	}
	return false, err
}

// ChannelTailCursor is the cursor of the newest message a read would return
// now; see store.ChannelStore.
func (s *Store) ChannelTailCursor(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID string) (string, error) {
	own, shared := store.ChannelReadTenants(tenantID, scope)
	now := s.channelReadBound()
	var (
		id        string
		visibleAt int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT id, visible_at FROM channel_messages
		  WHERE tenant_id IN (?, ?) AND channel = ? AND scope = ? AND scope_id = ?
		    AND visible_at <= ?
		    AND (expires_at IS NULL OR expires_at > ?)
		  ORDER BY visible_at DESC, id DESC
		  LIMIT 1`,
		own, shared, channel, string(scope), scopeID, now, now,
	).Scan(&id, &visibleAt)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return store.EncodeChannelCursor(time.Unix(0, visibleAt), id), nil
}

// ChannelActiveScopeIDs lists the streams with a message newer than after;
// see store.ChannelStore.
func (s *Store) ChannelActiveScopeIDs(ctx context.Context, tenantID, channel string, scope store.MemoryScope, after time.Time, afterScopeID string, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	now := time.Now().UnixNano()
	rows, err := s.db.QueryContext(ctx,
		// INDEXED BY: with ORDER BY scope_id the planner otherwise picks
		// channel_messages_by_visible (scope_id before visible_at), which
		// reads every message of the channel instead of the new ones.
		`SELECT DISTINCT scope_id FROM channel_messages INDEXED BY channel_messages_by_scope_visible
		  WHERE tenant_id = ? AND channel = ? AND scope = ?
		    AND visible_at > ? AND visible_at <= ?
		    AND (expires_at IS NULL OR expires_at > ?)
		    AND scope_id > ?
		  ORDER BY scope_id
		  LIMIT ?`,
		tenantID, channel, string(scope), after.UnixNano(), now, now, afterScopeID, limit)
	if err != nil {
		return nil, fmt.Errorf("channel active scope ids: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ChannelDeleteSubscriber removes a named subscriber's cursors.
func (s *Store) ChannelDeleteSubscriber(ctx context.Context, subscriber string) (int, error) {
	if subscriber == store.ChannelSharedSubscriber {
		return 0, store.ErrChannelSharedSubscriber
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM channel_cursors WHERE subscriber = ?`, subscriber)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// ChannelSweepRunCursors — see store.Store doc. The run id is what follows
// the "run:" prefix of the subscriber.
func (s *Store) ChannelSweepRunCursors(ctx context.Context) (int, error) {
	// #nosec G202 -- the IN list is "?" placeholders
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM channel_cursors
		 WHERE subscriber LIKE 'run:%'
		   AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.id = substr(channel_cursors.subscriber, 5)
		                   AND r.status NOT IN (`+sqlitePlaceholders(len(store.TerminalRunStatuses))+`))`,
		store.TerminalRunStatusArgs()...)
	if err != nil {
		return 0, fmt.Errorf("channel sweep run cursors: %w", err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// ChannelListCursorsForScope — see store.Store doc. v0.9.x
// introspection. Ordered by channel ASC for deterministic UI render.
func (s *Store) ChannelListCursorsForScope(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID string) ([]store.ChannelCursorEntry, error) {
	fallback := tenantID
	if store.ChannelCursorFallback(tenantID, scope) {
		fallback = store.ChannelOperatorTenant
	}
	// The subscriber's own cursor sorts first (a tenant id sorts after the
	// operator's ""), so a channel it has acked since the split shows that.
	rows, err := s.db.QueryContext(ctx,
		`SELECT channel, scope, scope_id, cursor, updated_at
		 FROM channel_cursors
		 WHERE tenant_id IN (?, ?) AND scope = ? AND scope_id = ? AND subscriber = ''
		 ORDER BY channel ASC, tenant_id DESC`,
		tenantID, fallback, string(scope), scopeID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.ChannelCursorEntry{}
	for rows.Next() {
		var entry store.ChannelCursorEntry
		var scopeStr string
		var updatedNanos int64
		if err := rows.Scan(&entry.Channel, &scopeStr, &entry.ScopeID, &entry.Cursor, &updatedNanos); err != nil {
			return nil, err
		}
		if n := len(out); n > 0 && out[n-1].Channel == entry.Channel {
			continue
		}
		entry.Scope = store.MemoryScope(scopeStr)
		entry.UpdatedAt = time.Unix(0, updatedNanos).UTC()
		out = append(out, entry)
	}
	return out, rows.Err()
}

// ChannelSweepExpired deletes every expired row. Mirror of MemorySweep.
func (s *Store) ChannelSweepExpired(ctx context.Context) (int, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM channel_messages WHERE expires_at IS NOT NULL AND expires_at <= ?`,
		time.Now().UnixNano(),
	)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, nil
	}
	return int(n), sqlshared.TeamWalkLimitPrune(ctx, s.shared())
}

// ---- v0.8.5 Self-Evolution Substrate ----
//
// AgentDef methods. Append-only. Version is allocated under a
// per-name lock (BEGIN IMMEDIATE in sqlite — coarse but correct for
// single-writer WAL, mirrors MemoryIncrement's pattern).

// AgentDefCreate allocates the next version for row.Name under a
// per-name lock and inserts. The caller supplies row.DefID (UUID/
// ULID-ish opaque string). Validates parent_def_id when set.
//
// SQLite concurrency: uses the same BEGIN IMMEDIATE + pinned-conn
// pattern as MemoryIncrement — pinning the connection scopes the
// write lock to this one transaction, and IMMEDIATE means concurrent
// writers see SQLITE_BUSY at BEGIN time (database/sql retries) rather
// than upgrade-deadlocking mid-tx. Without this, two concurrent
// AgentDefCreate calls against the same (tenant, name) both start a
// DEFERRED tx, both SELECT MAX(version) (returning the same value),
// then both try to INSERT with the same version — one succeeds, one
// fails on the UNIQUE(tenant_id, name, version) constraint. RFC N:
// version allocation is scoped per-tenant.
func (s *Store) AgentDefCreate(ctx context.Context, row store.AgentDefRow) (store.AgentDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.AgentDefRow{}, fmt.Errorf("agent_def: def_id + name required")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return store.AgentDefRow{}, err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return store.AgentDefRow{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if row.ParentDefID != "" {
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_defs WHERE def_id = ?`, row.ParentDefID).Scan(&n); err != nil {
			return store.AgentDefRow{}, err
		}
		if n == 0 {
			return store.AgentDefRow{}, store.ErrAgentDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := conn.QueryRowContext(ctx,
		`SELECT MAX(version) FROM agent_defs WHERE tenant_id = ? AND name = ?`, row.TenantID, row.Name,
	).Scan(&maxVer); err != nil {
		return store.AgentDefRow{}, err
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now()

	if _, err := conn.ExecContext(ctx,
		`INSERT INTO agent_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, content_sha256, tenant_id,
			operator_authored, code_author_class
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.DefID, row.Name, row.Version, nilIfEmpty(row.ParentDefID),
		string(row.Definition), nilIfEmpty(row.Description),
		row.CreatedAt.UnixNano(),
		nilIfEmpty(row.CreatedByAgentID), nilIfEmpty(row.CreatedByRunID),
		boolToInt(row.Retired), boolToInt(row.BootstrappedFromStatic),
		nilIfEmpty(row.ContentSHA256), row.TenantID,
		boolToInt(row.OperatorAuthored), row.CodeAuthorClass,
	); err != nil {
		return store.AgentDefRow{}, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return store.AgentDefRow{}, err
	}
	committed = true
	return row, nil
}

// AgentDefGet returns one row by def_id.
func (s *Store) AgentDefGet(ctx context.Context, defID string) (store.AgentDefRow, error) {
	row, err := s.scanAgentDef(s.db.QueryRowContext(ctx, agentDefSelect+` WHERE def_id = ?`, defID))
	if err == sql.ErrNoRows {
		return store.AgentDefRow{}, &store.ErrNotFound{Kind: "agent_def", ID: defID}
	}
	return row, err
}

// AgentDefGetByNameVersion returns one row by (name, version).
func (s *Store) AgentDefGetByNameVersion(ctx context.Context, name string, version int) (store.AgentDefRow, error) {
	row, err := s.scanAgentDef(s.db.QueryRowContext(ctx, agentDefSelect+` WHERE name = ? AND version = ?`, name, version))
	if err == sql.ErrNoRows {
		return store.AgentDefRow{}, &store.ErrNotFound{Kind: "agent_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

// AgentDefListByName returns rows for one name, version DESC.
func (s *Store) AgentDefListByName(ctx context.Context, name string) ([]store.AgentDefRow, error) {
	rows, err := s.db.QueryContext(ctx, agentDefSelect+` WHERE name = ? ORDER BY version DESC`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanAgentDefRows(rows)
}

// AgentDefListChildren returns immediate children (parent_def_id == arg).
func (s *Store) AgentDefListChildren(ctx context.Context, parentDefID string) ([]store.AgentDefRow, error) {
	rows, err := s.db.QueryContext(ctx, agentDefSelect+` WHERE parent_def_id = ? ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanAgentDefRows(rows)
}

// AgentDefListNames returns one summary row per distinct (tenant, name).
// Joins agent_def_active to surface the active def_id when one exists.
// RFC N: names are per-tenant, so the grouping includes tenant_id — a
// name owned by N tenants yields N rows.
func (s *Store) AgentDefListNames(ctx context.Context) ([]store.AgentDefNameSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			d.tenant_id,
			d.name,
			COUNT(*)                              AS version_count,
			COUNT(*) FILTER (WHERE d.retired = 0) AS live_version_count,
			MAX(d.version)                        AS latest_version,
			MAX(d.created_at)                     AS last_updated,
			COALESCE(a.def_id, '')                AS active_def_id,
			COALESCE(ad.retired, 0)               AS active_retired
		FROM agent_defs d
		LEFT JOIN agent_def_active a ON a.name = d.name AND a.tenant_id = d.tenant_id
		LEFT JOIN agent_defs ad      ON ad.def_id = a.def_id
		GROUP BY d.tenant_id, d.name, a.def_id, ad.retired
		ORDER BY d.tenant_id, d.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []store.AgentDefNameSummary
	for rows.Next() {
		var s store.AgentDefNameSummary
		var updatedAt int64
		var activeRetired int
		if err := rows.Scan(&s.TenantID, &s.Name, &s.VersionCount, &s.LiveVersionCount, &s.LatestVersion, &updatedAt, &s.ActiveDefID, &activeRetired); err != nil {
			return nil, err
		}
		s.LastUpdated = time.Unix(0, updatedAt)
		s.ActiveRetired = activeRetired != 0
		out = append(out, s)
	}
	return out, rows.Err()
}

// ListPurgeableRetiredDefVersions — RFC BM retention. created_at is an INTEGER
// unix-nano column here, so olderThan binds as .UnixNano(). SQLite (>=3.25)
// supports the row_number() window; as in Postgres it's computed in a subselect
// (SQL disallows window functions in WHERE) so the outer query can filter
// rn > keepLastN and apply LIMIT.
func (s *Store) ListPurgeableRetiredDefVersions(ctx context.Context, defType string, olderThan time.Time, keepLastN, limit int) ([]store.RetiredDefRef, error) {
	defsTable, activeTable, ok := store.RetentionDefTables(defType)
	if !ok {
		return nil, fmt.Errorf("retention: unknown def type %q", defType)
	}
	if keepLastN < 0 {
		keepLastN = 0
	}
	if limit <= 0 {
		limit = 500
	}
	// defsTable/activeTable are allowlisted names (never caller input) — safe to
	// interpolate. Values stay parameterized. The two NOT EXISTS clauses exclude
	// (a) the active version and (b) any version still referenced as a
	// parent_def_id — so we never purge a version whose descendant survives. This
	// keeps lineage intact AND avoids the postgres parent_def_id FK violation that
	// a single batched DELETE of a still-referenced parent would trigger; a
	// retired chain drains leaf-first over successive ticks.
	args := []any{olderThan.UnixNano()}
	pinned := ""
	if defType == "hook" {
		// A run records the HookDef versions it resolved in its run_config
		// (pinned_hooks.defs: lookup key → def_id) and, when resumed after a
		// pause, fires exactly those, failing closed on one that no longer
		// exists. So a version a still-live run pinned must outlive retention.
		// "Live" is the same non-terminal test PrunableAgedSessions uses. The
		// scan reads the runs table once per sweep, as that query does.
		// json_valid/json_type guard the table function: a malformed or
		// odd-shaped record (not one resume could read either) must not fail
		// the whole sweep, and counts as pinning nothing.
		//
		// Only the live database is consulted: a snapshot taken earlier may
		// carry a paused run pinning a version purged since, and restoring it
		// fails that run closed on resume.
		pinned = `
			  AND NOT EXISTS (
				SELECT 1 FROM runs r, json_each(
					CASE WHEN json_valid(r.run_config) THEN
						CASE WHEN json_type(r.run_config, '$.pinned_hooks.defs') = 'object' THEN r.run_config END
					END, '$.pinned_hooks.defs') p
				WHERE (r.status NOT IN (` + sqlitePlaceholders(len(store.TerminalRunStatuses)) + `)
				       OR r.pause_state IN ('paused', 'pausing'))
				  AND p.value = d.def_id)`
		args = append(args, store.TerminalRunStatusArgs()...)
	}
	args = append(args, keepLastN, limit)
	// #nosec G201 -- defsTable/activeTable are allowlisted table names and pinned a constant fragment; every value is a bound argument
	q := fmt.Sprintf(`
		SELECT def_id, tenant_id, name, version, definition, created_at
		FROM (
			SELECT d.def_id, d.tenant_id, d.name, d.version, d.definition, d.created_at,
			       ROW_NUMBER() OVER (PARTITION BY d.tenant_id, d.name ORDER BY d.version DESC) AS rn
			FROM %s d
			WHERE d.retired = 1
			  AND d.created_at < ?
			  AND NOT EXISTS (SELECT 1 FROM %s a WHERE a.def_id = d.def_id)
			  AND NOT EXISTS (SELECT 1 FROM %s c WHERE c.parent_def_id = d.def_id)%s
		) sub
		WHERE sub.rn > ?
		ORDER BY sub.tenant_id, sub.name, sub.version DESC
		LIMIT ?`, defsTable, activeTable, defsTable, pinned)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("retention list %s: %w", defType, err)
	}
	defer rows.Close()

	var out []store.RetiredDefRef
	for rows.Next() {
		ref := store.RetiredDefRef{DefType: defType}
		var definition string
		var createdAt int64
		if err := rows.Scan(&ref.DefID, &ref.TenantID, &ref.Name, &ref.Version, &definition, &createdAt); err != nil {
			return nil, err
		}
		ref.Definition = json.RawMessage(definition)
		ref.CreatedAt = time.Unix(0, createdAt)
		out = append(out, ref)
	}
	return out, rows.Err()
}

// DeleteDefVersions — RFC BM retention hard-delete. See the store interface.
func (s *Store) DeleteDefVersions(ctx context.Context, defType string, defIDs []string) (int, error) {
	defsTable, _, ok := store.RetentionDefTables(defType)
	if !ok {
		return 0, fmt.Errorf("retention: unknown def type %q", defType)
	}
	if len(defIDs) == 0 {
		return 0, nil
	}
	placeholders := make([]string, len(defIDs))
	args := make([]any, len(defIDs))
	for i, id := range defIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	// defsTable is allowlisted; the ids are parameterized.
	// #nosec G201 -- defsTable is an allowlisted table name and the IN list is "?" placeholders; the ids are bound
	q := fmt.Sprintf(`DELETE FROM %s WHERE def_id IN (%s)`, defsTable, strings.Join(placeholders, ", "))
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, fmt.Errorf("retention delete %s: %w", defType, err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// AgentDefSetActive UPSERTs the agent_def_active pointer for
// (tenantID, name). RFC N: validates the def belongs to BOTH the named
// agent AND the supplied tenant — a def can only be promoted within its
// own tenant.
func (s *Store) AgentDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter store.DefPromoter, seen ...store.DefSeen) error {
	// Validate def_id exists + matches (name, tenant) (defence-in-depth;
	// the FK isn't enforced without foreign_keys PRAGMA).
	var (
		rowName   string
		rowTenant string
	)
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	err = tx.QueryRowContext(ctx, `SELECT name, tenant_id FROM agent_defs WHERE def_id = ?`, defID).Scan(&rowName, &rowTenant)
	if err == sql.ErrNoRows {
		return &store.ErrNotFound{Kind: "agent_def", ID: defID}
	}
	if err != nil {
		return err
	}
	if rowName != name {
		return fmt.Errorf("agent_def_active: def_id %q has name %q, refusing to promote under name %q", defID, rowName, name)
	}
	if rowTenant != tenantID {
		return fmt.Errorf("agent_def_active: def_id %q belongs to tenant %q, refusing to promote under tenant %q", defID, rowTenant, tenantID)
	}
	promoterSubject, promoterClass, err := sqlshared.DefPromoterArgs(promoter)
	if err != nil {
		return fmt.Errorf("agent_def_active: %w", err)
	}
	if err := checkDefSeen(ctx, tx, store.DefKindAgent, tenantID, name, seen); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO agent_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(tenant_id, name) DO UPDATE SET
		    def_id               = excluded.def_id,
		    promoted_at          = excluded.promoted_at,
		    promoted_by_agent_id = excluded.promoted_by_agent_id,
		    promoter_subject     = excluded.promoter_subject,
		    promoter_class       = excluded.promoter_class`,
		tenantID, name, defID, time.Now().UnixNano(), nilIfEmpty(promotedByAgentID), promoterSubject, promoterClass,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// AgentDefGetActive returns the active row for (tenantID, name).
// *ErrNotFound when no pointer exists — caller falls through to
// cfg.Agents.
func (s *Store) AgentDefGetActive(ctx context.Context, tenantID, name string) (store.AgentDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass sql.NullString
	)
	err := s.db.QueryRowContext(ctx, `SELECT def_id, promoter_subject, promoter_class FROM agent_def_active WHERE tenant_id = ? AND name = ?`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if err == sql.ErrNoRows {
		return store.AgentDefRow{}, &store.ErrNotFound{Kind: "agent_def_active", ID: name}
	}
	if err != nil {
		return store.AgentDefRow{}, err
	}
	promoter, err := sqlshared.DefPromoterFromColumns(promoterSubject.Valid, promoterSubject.String, promoterClass.Valid, promoterClass.String)
	if err != nil {
		return store.AgentDefRow{}, fmt.Errorf("agent_def_active %q: %w", name, err)
	}
	row, err := s.AgentDefGet(ctx, defID)
	if err != nil {
		return row, err
	}
	row.ActivePromoter = &promoter
	return row, nil
}

// AgentDefSetRetired flips the `retired` flag on one row. The row
// stays visible in lineage queries.
func (s *Store) AgentDefSetRetired(ctx context.Context, defID string, retired bool, seen ...store.DefSeen) error {
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var name, tenant string
	err = tx.QueryRowContext(ctx, `SELECT name, tenant_id FROM agent_defs WHERE def_id = ?`, defID).Scan(&name, &tenant)
	if err == sql.ErrNoRows {
		return &store.ErrNotFound{Kind: "agent_def", ID: defID}
	}
	if err != nil {
		return err
	}
	if err := checkDefSeen(ctx, tx, store.DefKindAgent, tenant, name, seen); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE agent_defs SET retired = ? WHERE def_id = ?`,
		boolToInt(retired), defID,
	); err != nil {
		return err
	}
	if retired {
		// Clear the active pointer ONLY when it points at THIS def — the
		// `def_id = ?` guard leaves a non-active version's pointer alone, so
		// the name becomes reclaimable and runs stop resolving a retired def.
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM agent_def_active WHERE tenant_id = ? AND name = ? AND def_id = ?`,
			tenant, name, defID,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AgentDefSetActiveRetireOthers moves the active pointer and retires every
// other live version of (tenantID, name) in one transaction. See the store
// interface doc.
func (s *Store) AgentDefSetActiveRetireOthers(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter store.DefPromoter, refuseOperatorAuthored bool, seen ...store.DefSeen) ([]string, error) {
	promoterSubject, promoterClass, err := sqlshared.DefPromoterArgs(promoter)
	if err != nil {
		return nil, fmt.Errorf("agent_def_active: %w", err)
	}
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var rowName, rowTenant string
	err = tx.QueryRowContext(ctx, `SELECT name, tenant_id FROM agent_defs WHERE def_id = ?`, defID).Scan(&rowName, &rowTenant)
	if err == sql.ErrNoRows {
		return nil, &store.ErrNotFound{Kind: "agent_def", ID: defID}
	}
	if err != nil {
		return nil, err
	}
	if rowName != name {
		return nil, fmt.Errorf("agent_def_active: def_id %q has name %q, refusing to promote under name %q", defID, rowName, name)
	}
	if rowTenant != tenantID {
		return nil, fmt.Errorf("agent_def_active: def_id %q belongs to tenant %q, refusing to promote under tenant %q", defID, rowTenant, tenantID)
	}
	if err := checkDefSeen(ctx, tx, store.DefKindAgent, tenantID, name, seen); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO agent_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(tenant_id, name) DO UPDATE SET
		    def_id               = excluded.def_id,
		    promoted_at          = excluded.promoted_at,
		    promoted_by_agent_id = excluded.promoted_by_agent_id,
		    promoter_subject     = excluded.promoter_subject,
		    promoter_class       = excluded.promoter_class`,
		tenantID, name, defID, time.Now().UnixNano(), nilIfEmpty(promotedByAgentID), promoterSubject, promoterClass,
	); err != nil {
		return nil, err
	}

	rows, err := tx.QueryContext(ctx,
		`SELECT def_id, operator_authored FROM agent_defs
		  WHERE tenant_id = ? AND name = ? AND def_id <> ? AND retired = 0
		  ORDER BY version`,
		tenantID, name, defID)
	if err != nil {
		return nil, err
	}
	var others []string
	for rows.Next() {
		var id string
		var opAuthored int
		if err := rows.Scan(&id, &opAuthored); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if opAuthored != 0 && refuseOperatorAuthored {
			_ = rows.Close()
			return nil, fmt.Errorf("agent_def: version %q of %q is an operator's; an operator retires it", id, name)
		}
		others = append(others, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range others {
		if _, err := tx.ExecContext(ctx, `UPDATE agent_defs SET retired = 1 WHERE def_id = ?`, id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return others, nil
}

// AgentDefRetireAllByName retires every live version of (tenantID, name) and
// clears the name's active pointer in one transaction. See the store
// interface doc.
func (s *Store) AgentDefRetireAllByName(ctx context.Context, tenantID, name string, refuseOperatorAuthored bool, seen ...store.DefSeen) ([]string, error) {
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := checkDefSeen(ctx, tx, store.DefKindAgent, tenantID, name, seen); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT def_id, operator_authored FROM agent_defs
		  WHERE tenant_id = ? AND name = ? AND retired = 0
		  ORDER BY version`,
		tenantID, name)
	if err != nil {
		return nil, err
	}
	var live []string
	for rows.Next() {
		var id string
		var opAuthored int
		if err := rows.Scan(&id, &opAuthored); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if opAuthored != 0 && refuseOperatorAuthored {
			_ = rows.Close()
			return nil, fmt.Errorf("agent_def: version %q of %q is an operator's; an operator retires it", id, name)
		}
		live = append(live, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(live) == 0 {
		return nil, &store.ErrNotFound{Kind: "agent_def", ID: name}
	}
	for _, id := range live {
		if _, err := tx.ExecContext(ctx, `UPDATE agent_defs SET retired = 1 WHERE def_id = ?`, id); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM agent_def_active WHERE tenant_id = ? AND name = ?`, tenantID, name); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return live, nil
}

// agentDefSelect is the column list shared by every read. Kept in
// one place so column additions need only a single touch-point.
const agentDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	COALESCE(content_sha256, ''),
	tenant_id,
	operator_authored, code_author_class
FROM agent_defs`

func (s *Store) scanAgentDef(row *sql.Row) (store.AgentDefRow, error) {
	var (
		out              store.AgentDefRow
		definition       string
		createdAt        int64
		retired          int
		bootstrap        int
		operatorAuthored int
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&createdAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&retired, &bootstrap,
		&out.ContentSHA256,
		&out.TenantID,
		&operatorAuthored, &out.CodeAuthorClass,
	)
	if err != nil {
		return store.AgentDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	out.CreatedAt = time.Unix(0, createdAt)
	out.Retired = retired != 0
	out.BootstrappedFromStatic = bootstrap != 0
	out.OperatorAuthored = operatorAuthored != 0
	return out, nil
}

func (s *Store) scanAgentDefRows(rows *sql.Rows) ([]store.AgentDefRow, error) {
	var out []store.AgentDefRow
	for rows.Next() {
		var (
			r                store.AgentDefRow
			definition       string
			createdAt        int64
			retired          int
			bootstrap        int
			operatorAuthored int
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&createdAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&retired, &bootstrap,
			&r.ContentSHA256,
			&r.TenantID,
			&operatorAuthored, &r.CodeAuthorClass,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		r.CreatedAt = time.Unix(0, createdAt)
		r.Retired = retired != 0
		r.BootstrappedFromStatic = bootstrap != 0
		r.OperatorAuthored = operatorAuthored != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- v0.8.22 SkillDef substrate ----
//
// Direct mirror of the AgentDef methods above. Same per-name lock
// for version monotonicity, same scan/select helpers, same error
// surfaces. The only divergence is the table name and the typed
// error (ErrSkillDefParentNotFound instead of ErrAgentDefParentNotFound).
// If you fix a bug in one of these methods, fix it in the AgentDef
// twin as well.

func (s *Store) SkillDefCreate(ctx context.Context, row store.SkillDefRow) (store.SkillDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.SkillDefRow{}, fmt.Errorf("skill_def: def_id + name required")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return store.SkillDefRow{}, err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return store.SkillDefRow{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if row.ParentDefID != "" {
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM skill_defs WHERE def_id = ?`, row.ParentDefID).Scan(&n); err != nil {
			return store.SkillDefRow{}, err
		}
		if n == 0 {
			return store.SkillDefRow{}, store.ErrSkillDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := conn.QueryRowContext(ctx,
		`SELECT MAX(version) FROM skill_defs WHERE tenant_id = ? AND name = ?`, row.TenantID, row.Name,
	).Scan(&maxVer); err != nil {
		return store.SkillDefRow{}, err
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now()

	if _, err := conn.ExecContext(ctx,
		`INSERT INTO skill_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, content_sha256, tenant_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.DefID, row.Name, row.Version, nilIfEmpty(row.ParentDefID),
		string(row.Definition), nilIfEmpty(row.Description),
		row.CreatedAt.UnixNano(),
		nilIfEmpty(row.CreatedByAgentID), nilIfEmpty(row.CreatedByRunID),
		boolToInt(row.Retired), boolToInt(row.BootstrappedFromStatic),
		nilIfEmpty(row.ContentSHA256), row.TenantID,
	); err != nil {
		return store.SkillDefRow{}, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return store.SkillDefRow{}, err
	}
	committed = true
	return row, nil
}

func (s *Store) SkillDefGet(ctx context.Context, defID string) (store.SkillDefRow, error) {
	row, err := s.scanSkillDef(s.db.QueryRowContext(ctx, skillDefSelect+` WHERE def_id = ?`, defID))
	if err == sql.ErrNoRows {
		return store.SkillDefRow{}, &store.ErrNotFound{Kind: "skill_def", ID: defID}
	}
	return row, err
}

func (s *Store) SkillDefGetByNameVersion(ctx context.Context, name string, version int) (store.SkillDefRow, error) {
	row, err := s.scanSkillDef(s.db.QueryRowContext(ctx, skillDefSelect+` WHERE name = ? AND version = ?`, name, version))
	if err == sql.ErrNoRows {
		return store.SkillDefRow{}, &store.ErrNotFound{Kind: "skill_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) SkillDefListByName(ctx context.Context, name string) ([]store.SkillDefRow, error) {
	rows, err := s.db.QueryContext(ctx, skillDefSelect+` WHERE name = ? ORDER BY version DESC`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanSkillDefRows(rows)
}

func (s *Store) SkillDefListChildren(ctx context.Context, parentDefID string) ([]store.SkillDefRow, error) {
	rows, err := s.db.QueryContext(ctx, skillDefSelect+` WHERE parent_def_id = ? ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanSkillDefRows(rows)
}

func (s *Store) SkillDefListNames(ctx context.Context) ([]store.SkillDefNameSummary, error) {
	// RFC N: names are per-tenant; group by tenant_id so a name owned by
	// N tenants yields N rows (one per tenant) rather than merging them.
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			d.tenant_id,
			d.name,
			COUNT(*)                              AS version_count,
			COUNT(*) FILTER (WHERE d.retired = 0) AS live_version_count,
			MAX(d.version)                        AS latest_version,
			MAX(d.created_at)                     AS last_updated,
			COALESCE(a.def_id, '')                AS active_def_id,
			COALESCE(ad.retired, 0)               AS active_retired
		FROM skill_defs d
		LEFT JOIN skill_def_active a ON a.name = d.name AND a.tenant_id = d.tenant_id
		LEFT JOIN skill_defs ad      ON ad.def_id = a.def_id
		GROUP BY d.tenant_id, d.name, a.def_id, ad.retired
		ORDER BY d.tenant_id, d.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []store.SkillDefNameSummary
	for rows.Next() {
		var ns store.SkillDefNameSummary
		var updatedAt int64
		var activeRetired int
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LiveVersionCount, &ns.LatestVersion, &updatedAt, &ns.ActiveDefID, &activeRetired); err != nil {
			return nil, err
		}
		ns.LastUpdated = time.Unix(0, updatedAt)
		ns.ActiveRetired = activeRetired != 0
		out = append(out, ns)
	}
	return out, rows.Err()
}

// SkillDefSetActive UPSERTs the skill_def_active pointer for
// (tenantID, name). RFC N: validates the def belongs to BOTH the named
// skill AND the supplied tenant — a def can only be promoted within its
// own tenant.
func (s *Store) SkillDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter store.DefPromoter) error {
	var (
		rowName   string
		rowTenant string
	)
	err := s.db.QueryRowContext(ctx, `SELECT name, tenant_id FROM skill_defs WHERE def_id = ?`, defID).Scan(&rowName, &rowTenant)
	if err == sql.ErrNoRows {
		return &store.ErrNotFound{Kind: "skill_def", ID: defID}
	}
	if err != nil {
		return err
	}
	if rowName != name {
		return fmt.Errorf("skill_def_active: def_id %q has name %q, refusing to promote under name %q", defID, rowName, name)
	}
	if rowTenant != tenantID {
		return fmt.Errorf("skill_def_active: def_id %q belongs to tenant %q, refusing to promote under tenant %q", defID, rowTenant, tenantID)
	}
	promoterSubject, promoterClass, err := sqlshared.DefPromoterArgs(promoter)
	if err != nil {
		return fmt.Errorf("skill_def_active: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO skill_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(tenant_id, name) DO UPDATE SET
		    def_id               = excluded.def_id,
		    promoted_at          = excluded.promoted_at,
		    promoted_by_agent_id = excluded.promoted_by_agent_id,
		    promoter_subject     = excluded.promoter_subject,
		    promoter_class       = excluded.promoter_class`,
		tenantID, name, defID, time.Now().UnixNano(), nilIfEmpty(promotedByAgentID), promoterSubject, promoterClass,
	)
	return err
}

func (s *Store) SkillDefGetActive(ctx context.Context, tenantID, name string) (store.SkillDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass sql.NullString
	)
	err := s.db.QueryRowContext(ctx, `SELECT def_id, promoter_subject, promoter_class FROM skill_def_active WHERE tenant_id = ? AND name = ?`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if err == sql.ErrNoRows {
		return store.SkillDefRow{}, &store.ErrNotFound{Kind: "skill_def_active", ID: name}
	}
	if err != nil {
		return store.SkillDefRow{}, err
	}
	promoter, err := sqlshared.DefPromoterFromColumns(promoterSubject.Valid, promoterSubject.String, promoterClass.Valid, promoterClass.String)
	if err != nil {
		return store.SkillDefRow{}, fmt.Errorf("skill_def_active %q: %w", name, err)
	}
	row, err := s.SkillDefGet(ctx, defID)
	if err != nil {
		return row, err
	}
	row.ActivePromoter = &promoter
	return row, nil
}

func (s *Store) SkillDefSetRetired(ctx context.Context, defID string, retired bool) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE skill_defs SET retired = ? WHERE def_id = ?`,
		boolToInt(retired), defID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return &store.ErrNotFound{Kind: "skill_def", ID: defID}
	}
	return nil
}

const skillDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	COALESCE(content_sha256, ''),
	tenant_id
FROM skill_defs`

func (s *Store) scanSkillDef(row *sql.Row) (store.SkillDefRow, error) {
	var (
		out        store.SkillDefRow
		definition string
		createdAt  int64
		retired    int
		bootstrap  int
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&createdAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&retired, &bootstrap,
		&out.ContentSHA256,
		&out.TenantID,
	)
	if err != nil {
		return store.SkillDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	out.CreatedAt = time.Unix(0, createdAt)
	out.Retired = retired != 0
	out.BootstrappedFromStatic = bootstrap != 0
	return out, nil
}

func (s *Store) scanSkillDefRows(rows *sql.Rows) ([]store.SkillDefRow, error) {
	var out []store.SkillDefRow
	for rows.Next() {
		var (
			r          store.SkillDefRow
			definition string
			createdAt  int64
			retired    int
			bootstrap  int
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&createdAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&retired, &bootstrap,
			&r.ContentSHA256,
			&r.TenantID,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		r.CreatedAt = time.Unix(0, createdAt)
		r.Retired = retired != 0
		r.BootstrappedFromStatic = bootstrap != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- TeamDef substrate ----
//
// Direct mirror of the SkillDef methods above. Same per-name lock
// for version monotonicity, same scan/select helpers, same error
// surfaces. The only divergence is the table name and the typed
// error (ErrTeamDefParentNotFound instead of ErrSkillDefParentNotFound).
// If you fix a bug in one of these methods, fix it in the SkillDef
// twin as well.

func (s *Store) TeamDefCreate(ctx context.Context, row store.TeamDefRow) (store.TeamDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.TeamDefRow{}, fmt.Errorf("team_def: def_id + name required")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return store.TeamDefRow{}, err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return store.TeamDefRow{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if row.ParentDefID != "" {
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM teamdefs WHERE def_id = ?`, row.ParentDefID).Scan(&n); err != nil {
			return store.TeamDefRow{}, err
		}
		if n == 0 {
			return store.TeamDefRow{}, store.ErrTeamDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := conn.QueryRowContext(ctx,
		`SELECT MAX(version) FROM teamdefs WHERE tenant_id = ? AND name = ?`, row.TenantID, row.Name,
	).Scan(&maxVer); err != nil {
		return store.TeamDefRow{}, err
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now()

	if _, err := conn.ExecContext(ctx,
		`INSERT INTO teamdefs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, content_sha256, tenant_id,
			operator_authored, code_author_class
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.DefID, row.Name, row.Version, nilIfEmpty(row.ParentDefID),
		string(row.Definition), nilIfEmpty(row.Description),
		row.CreatedAt.UnixNano(),
		nilIfEmpty(row.CreatedByAgentID), nilIfEmpty(row.CreatedByRunID),
		boolToInt(row.Retired), boolToInt(row.BootstrappedFromStatic),
		nilIfEmpty(row.ContentSHA256), row.TenantID,
		boolToInt(row.OperatorAuthored), row.CodeAuthorClass,
	); err != nil {
		return store.TeamDefRow{}, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return store.TeamDefRow{}, err
	}
	committed = true
	return row, nil
}

func (s *Store) TeamDefGet(ctx context.Context, defID string) (store.TeamDefRow, error) {
	row, err := s.scanTeamDef(s.db.QueryRowContext(ctx, teamDefSelect+` WHERE def_id = ?`, defID))
	if err == sql.ErrNoRows {
		return store.TeamDefRow{}, &store.ErrNotFound{Kind: "team_def", ID: defID}
	}
	return row, err
}

func (s *Store) TeamDefGetByNameVersion(ctx context.Context, name string, version int) (store.TeamDefRow, error) {
	row, err := s.scanTeamDef(s.db.QueryRowContext(ctx, teamDefSelect+` WHERE name = ? AND version = ?`, name, version))
	if err == sql.ErrNoRows {
		return store.TeamDefRow{}, &store.ErrNotFound{Kind: "team_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) TeamDefListByName(ctx context.Context, name string) ([]store.TeamDefRow, error) {
	rows, err := s.db.QueryContext(ctx, teamDefSelect+` WHERE name = ? ORDER BY version DESC`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanTeamDefRows(rows)
}

func (s *Store) TeamDefListChildren(ctx context.Context, parentDefID string) ([]store.TeamDefRow, error) {
	rows, err := s.db.QueryContext(ctx, teamDefSelect+` WHERE parent_def_id = ? ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanTeamDefRows(rows)
}

func (s *Store) TeamDefListNames(ctx context.Context) ([]store.TeamDefNameSummary, error) {
	// RFC N: names are per-tenant; group by tenant_id so a name owned by
	// N tenants yields N rows (one per tenant) rather than merging them.
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			d.tenant_id,
			d.name,
			COUNT(*)                              AS version_count,
			COUNT(*) FILTER (WHERE d.retired = 0) AS live_version_count,
			MAX(d.version)                        AS latest_version,
			MAX(d.created_at)                     AS last_updated,
			COALESCE(a.def_id, '')                AS active_def_id,
			COALESCE(ad.retired, 0)               AS active_retired,
			COALESCE(ad.bootstrapped_from_static, 0) AS active_from_config,
			a.promoter_operator_key_restricted,
			a.promoter_isolated,
			a.promoter_acl_owner,
			a.promoter_class,
			a.promoted_at
		FROM teamdefs d
		LEFT JOIN teamdef_active a ON a.name = d.name AND a.tenant_id = d.tenant_id
		LEFT JOIN teamdefs ad      ON ad.def_id = a.def_id
		GROUP BY d.tenant_id, d.name, a.def_id, ad.retired, ad.bootstrapped_from_static, a.promoter_operator_key_restricted, a.promoter_isolated, a.promoter_acl_owner, a.promoter_class, a.promoted_at
		ORDER BY d.tenant_id, d.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []store.TeamDefNameSummary
	for rows.Next() {
		var ns store.TeamDefNameSummary
		var updatedAt int64
		var activeRetired, activeFromConfig int
		var opKey, isolate sql.NullBool
		var aclOwner, class sql.NullString
		var promotedAt sql.NullInt64
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LiveVersionCount, &ns.LatestVersion, &updatedAt, &ns.ActiveDefID, &activeRetired, &activeFromConfig, &opKey, &isolate, &aclOwner, &class, &promotedAt); err != nil {
			return nil, err
		}
		ns.LastUpdated = time.Unix(0, updatedAt)
		if promotedAt.Valid {
			ns.ActivePromotedAt = time.Unix(0, promotedAt.Int64)
		}
		ns.ActiveRetired = activeRetired != 0
		if activeFromConfig != 0 && ns.TenantID == "" {
			ns.ActiveSource = store.TeamDefSourceConfig
		}
		var err error
		if ns.ActivePromoter, err = teamDefPromoterFromColumns(opKey, isolate, aclOwner, class); err != nil {
			return nil, fmt.Errorf("team %q: %w", ns.Name, err)
		}
		out = append(out, ns)
	}
	return out, rows.Err()
}

// TeamDefSetActive UPSERTs the teamdef_active pointer for
// (tenantID, name). RFC N: validates the def belongs to BOTH the named
// team AND the supplied tenant — a def can only be promoted within its
// own tenant.
func (s *Store) TeamDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter store.TeamDefPromoter, seen ...store.DefSeen) error {
	var (
		rowName   string
		rowTenant string
	)
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	err = tx.QueryRowContext(ctx, `SELECT name, tenant_id FROM teamdefs WHERE def_id = ?`, defID).Scan(&rowName, &rowTenant)
	if err == sql.ErrNoRows {
		return &store.ErrNotFound{Kind: "team_def", ID: defID}
	}
	if err != nil {
		return err
	}
	if rowName != name {
		return fmt.Errorf("teamdef_active: def_id %q has name %q, refusing to promote under name %q", defID, rowName, name)
	}
	if rowTenant != tenantID {
		return fmt.Errorf("teamdef_active: def_id %q belongs to tenant %q, refusing to promote under tenant %q", defID, rowTenant, tenantID)
	}
	aclOwner, err := sqlshared.TeamDefPromoterACLOwnerArg(promoter.ACLOwner)
	if err != nil {
		return err
	}
	class, err := sqlshared.TeamDefPromoterClassArg(&store.TeamDefPromoter{ACLOwner: promoter.ACLOwner, Class: promoter.Class})
	if err != nil {
		return fmt.Errorf("teamdef_active: %w", err)
	}
	if err := checkDefSeen(ctx, tx, store.DefKindTeam, tenantID, name, seen); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO teamdef_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id,
		                            promoter_operator_key_restricted, promoter_isolated, promoter_acl_owner,
		                            promoter_class)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(tenant_id, name) DO UPDATE SET
		    def_id                           = excluded.def_id,
		    promoted_at                      = excluded.promoted_at,
		    promoted_by_agent_id             = excluded.promoted_by_agent_id,
		    promoter_operator_key_restricted = excluded.promoter_operator_key_restricted,
		    promoter_isolated                = excluded.promoter_isolated,
		    promoter_acl_owner               = excluded.promoter_acl_owner,
		    promoter_class                   = excluded.promoter_class`,
		tenantID, name, defID, time.Now().UnixNano(), nilIfEmpty(promotedByAgentID),
		promoter.OperatorKeyRestricted, promoter.Isolated, aclOwner, class,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// teamDefPromoterColumns is the column pair for a captured promoter; nil (a
// pointer promoted before the capture existed) stays NULL in both.
func teamDefPromoterColumns(p *store.TeamDefPromoter) (opKey, isolated any) {
	if p == nil {
		return nil, nil
	}
	return p.OperatorKeyRestricted, p.Isolated
}

// teamDefPromoterFromColumns reads the capture back. Either bit NULL means
// not captured — never "unrestricted": the two are written together, so a
// half-written pair is not a state a promote produces. The owner column is
// read only for a captured promoter (sqlshared.SetTeamDefPromoterACLOwner),
// and so is the RFC HP class (sqlshared.SetTeamDefPromoterClass).
func teamDefPromoterFromColumns(opKey, isolated sql.NullBool, aclOwner, class sql.NullString) (*store.TeamDefPromoter, error) {
	if !opKey.Valid || !isolated.Valid {
		return nil, nil
	}
	p := &store.TeamDefPromoter{OperatorKeyRestricted: opKey.Bool, Isolated: isolated.Bool}
	if err := sqlshared.SetTeamDefPromoterACLOwner(p, aclOwner.Valid, aclOwner.String); err != nil {
		return nil, err
	}
	if err := sqlshared.SetTeamDefPromoterClass(p, class.Valid, class.String); err != nil {
		return nil, err
	}
	return p, nil
}

func (s *Store) TeamDefGetActive(ctx context.Context, tenantID, name string) (store.TeamDefRow, error) {
	var (
		defID           string
		opKey, isolate  sql.NullBool
		aclOwner, class sql.NullString
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT def_id, promoter_operator_key_restricted, promoter_isolated, promoter_acl_owner, promoter_class
		 FROM teamdef_active WHERE tenant_id = ? AND name = ?`, tenantID, name).Scan(&defID, &opKey, &isolate, &aclOwner, &class)
	if err == sql.ErrNoRows {
		return store.TeamDefRow{}, &store.ErrNotFound{Kind: "teamdef_active", ID: name}
	}
	if err != nil {
		return store.TeamDefRow{}, err
	}
	promoter, err := teamDefPromoterFromColumns(opKey, isolate, aclOwner, class)
	if err != nil {
		return store.TeamDefRow{}, fmt.Errorf("team %q: %w", name, err)
	}
	row, err := s.TeamDefGet(ctx, defID)
	if err != nil {
		return row, err
	}
	row.ActivePromoter = promoter
	return row, nil
}

// TeamDefDelete hard-deletes every version of (tenantID, name) and its active
// pointer in one transaction (mirrors DynamicAgentDelete). Returns whether any
// version row was removed.
func (s *Store) TeamDefDelete(ctx context.Context, tenantID, name string, seen ...store.DefSeen) (bool, error) {
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return false, fmt.Errorf("teamdef delete: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkDefSeen(ctx, tx, store.DefKindTeam, tenantID, name, seen); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM teamdef_active WHERE tenant_id = ? AND name = ?`, tenantID, name); err != nil {
		return false, fmt.Errorf("teamdef delete active: %w", err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM teamdefs WHERE tenant_id = ? AND name = ?`, tenantID, name)
	if err != nil {
		return false, fmt.Errorf("teamdef delete rows: %w", err)
	}
	n, _ := res.RowsAffected()
	if _, err := tx.ExecContext(ctx, `DELETE FROM team_walk_limit_hits WHERE tenant_id = ? AND team = ?`, tenantID, name); err != nil {
		return false, fmt.Errorf("teamdef delete walk limit counts: %w", err)
	}
	// The team's own channels go with it — only when this transaction removed
	// the team, so deleting a name that is not (or no longer) a team of this
	// tenant destroys nothing. Exactly "_team/<team>/<one segment>": a prefix
	// compare (substr, not LIKE, whose "_" is a wildcard) plus no further "/",
	// so no other team's channels can match. A name with a "/" is a team from
	// before the one-segment rule, which cannot declare channels; its prefix
	// would overlap the first segment's team, so it purges nothing.
	if n > 0 && !strings.Contains(name, "/") {
		prefix := store.TeamChannelName(name, "")
		plen := utf8.RuneCountInString(prefix)
		for _, table := range []string{"channel_messages", "channel_cursors", "channel_hook_state"} {
			// #nosec G202 -- table ranges over the three constant names in the loop header; values are bound
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE tenant_id = ? AND substr(channel, 1, ?) = ? AND length(channel) > ? AND instr(substr(channel, ? + 1), '/') = 0`,
				tenantID, plen, prefix, plen, plen); err != nil {
				return false, fmt.Errorf("teamdef delete own channels (%s): %w", table, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("teamdef delete: commit: %w", err)
	}
	return n > 0, nil
}

func (s *Store) TeamDefSetRetired(ctx context.Context, defID string, retired bool, seen ...store.DefSeen) error {
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var name, tenant string
	err = tx.QueryRowContext(ctx, `SELECT name, tenant_id FROM teamdefs WHERE def_id = ?`, defID).Scan(&name, &tenant)
	if err == sql.ErrNoRows {
		return &store.ErrNotFound{Kind: "team_def", ID: defID}
	}
	if err != nil {
		return err
	}
	if err := checkDefSeen(ctx, tx, store.DefKindTeam, tenant, name, seen); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE teamdefs SET retired = ? WHERE def_id = ?`,
		boolToInt(retired), defID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

const teamDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	COALESCE(content_sha256, ''),
	tenant_id,
	operator_authored, code_author_class
FROM teamdefs`

func (s *Store) scanTeamDef(row *sql.Row) (store.TeamDefRow, error) {
	var (
		out              store.TeamDefRow
		definition       string
		createdAt        int64
		retired          int
		bootstrap        int
		operatorAuthored int
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&createdAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&retired, &bootstrap,
		&out.ContentSHA256,
		&out.TenantID,
		&operatorAuthored, &out.CodeAuthorClass,
	)
	if err != nil {
		return store.TeamDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	out.CreatedAt = time.Unix(0, createdAt)
	out.Retired = retired != 0
	out.BootstrappedFromStatic = bootstrap != 0
	out.OperatorAuthored = operatorAuthored != 0
	return out, nil
}

func (s *Store) scanTeamDefRows(rows *sql.Rows) ([]store.TeamDefRow, error) {
	var out []store.TeamDefRow
	for rows.Next() {
		var (
			r                store.TeamDefRow
			definition       string
			createdAt        int64
			retired          int
			bootstrap        int
			operatorAuthored int
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&createdAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&retired, &bootstrap,
			&r.ContentSHA256,
			&r.TenantID,
			&operatorAuthored, &r.CodeAuthorClass,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		r.CreatedAt = time.Unix(0, createdAt)
		r.Retired = retired != 0
		r.BootstrappedFromStatic = bootstrap != 0
		r.OperatorAuthored = operatorAuthored != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- HookDef substrate ----
//
// Mirror of the TeamDef methods above minus ListChildren and the two
// authority columns. One deliberate divergence: GetByNameVersion is
// tenant-scoped (TeamDef's is not), so a (name, version) pair can only
// ever resolve inside the caller's tenant. If you fix a bug here, check
// the TeamDef twin too.

func (s *Store) HookDefCreate(ctx context.Context, row store.HookDefRow) (store.HookDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.HookDefRow{}, fmt.Errorf("hook_def: def_id + name required")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return store.HookDefRow{}, err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return store.HookDefRow{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if row.ParentDefID != "" {
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM hook_defs WHERE def_id = ?`, row.ParentDefID).Scan(&n); err != nil {
			return store.HookDefRow{}, err
		}
		if n == 0 {
			return store.HookDefRow{}, store.ErrHookDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := conn.QueryRowContext(ctx,
		`SELECT MAX(version) FROM hook_defs WHERE tenant_id = ? AND name = ?`, row.TenantID, row.Name,
	).Scan(&maxVer); err != nil {
		return store.HookDefRow{}, err
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now()

	if _, err := conn.ExecContext(ctx,
		`INSERT INTO hook_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, content_sha256, tenant_id, code_author_class
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.DefID, row.Name, row.Version, nilIfEmpty(row.ParentDefID),
		string(row.Definition), nilIfEmpty(row.Description),
		row.CreatedAt.UnixNano(),
		nilIfEmpty(row.CreatedByAgentID), nilIfEmpty(row.CreatedByRunID),
		boolToInt(row.Retired), nilIfEmpty(row.ContentSHA256), row.TenantID, row.CodeAuthorClass,
	); err != nil {
		return store.HookDefRow{}, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return store.HookDefRow{}, err
	}
	committed = true
	return row, nil
}

func (s *Store) HookDefGet(ctx context.Context, defID string) (store.HookDefRow, error) {
	row, err := scanHookDef(s.db.QueryRowContext(ctx, hookDefSelect+` WHERE def_id = ?`, defID))
	if err == sql.ErrNoRows {
		return store.HookDefRow{}, &store.ErrNotFound{Kind: "hook_def", ID: defID}
	}
	return row, err
}

func (s *Store) HookDefGetByNameVersion(ctx context.Context, tenantID, name string, version int) (store.HookDefRow, error) {
	row, err := scanHookDef(s.db.QueryRowContext(ctx,
		hookDefSelect+` WHERE tenant_id = ? AND name = ? AND version = ?`, tenantID, name, version))
	if err == sql.ErrNoRows {
		return store.HookDefRow{}, &store.ErrNotFound{Kind: "hook_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) HookDefListByName(ctx context.Context, name string) ([]store.HookDefRow, error) {
	rows, err := s.db.QueryContext(ctx, hookDefSelect+` WHERE name = ? ORDER BY version DESC`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.HookDefRow
	for rows.Next() {
		r, err := scanHookDef(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) HookDefListNames(ctx context.Context) ([]store.HookDefNameSummary, error) {
	// Grouped by tenant_id so a name owned by N tenants yields N rows.
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			d.tenant_id,
			d.name,
			COUNT(*)                              AS version_count,
			COUNT(*) FILTER (WHERE d.retired = 0) AS live_version_count,
			MAX(d.version)                        AS latest_version,
			MAX(d.created_at)                     AS last_updated,
			COALESCE(a.def_id, '')                AS active_def_id,
			COALESCE(ad.retired, 0)               AS active_retired
		FROM hook_defs d
		LEFT JOIN hook_def_active a ON a.name = d.name AND a.tenant_id = d.tenant_id
		LEFT JOIN hook_defs ad      ON ad.def_id = a.def_id
		GROUP BY d.tenant_id, d.name, a.def_id, ad.retired
		ORDER BY d.tenant_id, d.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []store.HookDefNameSummary
	for rows.Next() {
		var ns store.HookDefNameSummary
		var updatedAt int64
		var activeRetired int
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LiveVersionCount, &ns.LatestVersion, &updatedAt, &ns.ActiveDefID, &activeRetired); err != nil {
			return nil, err
		}
		ns.LastUpdated = time.Unix(0, updatedAt)
		ns.ActiveRetired = activeRetired != 0
		out = append(out, ns)
	}
	return out, rows.Err()
}

// HookDefSetActive UPSERTs the hook_def_active pointer for (tenantID, name),
// refusing a def whose name or tenant differs — a def can only be promoted
// within its own tenant.
func (s *Store) HookDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter store.DefPromoter, seen ...store.DefSeen) error {
	var (
		rowName   string
		rowTenant string
	)
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	err = tx.QueryRowContext(ctx, `SELECT name, tenant_id FROM hook_defs WHERE def_id = ?`, defID).Scan(&rowName, &rowTenant)
	if err == sql.ErrNoRows {
		return &store.ErrNotFound{Kind: "hook_def", ID: defID}
	}
	if err != nil {
		return err
	}
	if rowName != name {
		return fmt.Errorf("hook_def_active: def_id %q has name %q, refusing to promote under name %q", defID, rowName, name)
	}
	if rowTenant != tenantID {
		return fmt.Errorf("hook_def_active: def_id %q belongs to tenant %q, refusing to promote under tenant %q", defID, rowTenant, tenantID)
	}
	promoterSubject, promoterClass, err := sqlshared.DefPromoterArgs(promoter)
	if err != nil {
		return fmt.Errorf("hook_def_active: %w", err)
	}
	if err := checkDefSeen(ctx, tx, store.DefKindHook, tenantID, name, seen); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO hook_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(tenant_id, name) DO UPDATE SET
		    def_id               = excluded.def_id,
		    promoted_at          = excluded.promoted_at,
		    promoted_by_agent_id = excluded.promoted_by_agent_id,
		    promoter_subject     = excluded.promoter_subject,
		    promoter_class       = excluded.promoter_class`,
		tenantID, name, defID, time.Now().UnixNano(), nilIfEmpty(promotedByAgentID), promoterSubject, promoterClass,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) HookDefGetActive(ctx context.Context, tenantID, name string) (store.HookDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass sql.NullString
	)
	err := s.db.QueryRowContext(ctx, `SELECT def_id, promoter_subject, promoter_class FROM hook_def_active WHERE tenant_id = ? AND name = ?`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if err == sql.ErrNoRows {
		return store.HookDefRow{}, &store.ErrNotFound{Kind: "hook_def_active", ID: name}
	}
	if err != nil {
		return store.HookDefRow{}, err
	}
	promoter, err := sqlshared.DefPromoterFromColumns(promoterSubject.Valid, promoterSubject.String, promoterClass.Valid, promoterClass.String)
	if err != nil {
		return store.HookDefRow{}, fmt.Errorf("hook_def_active %q: %w", name, err)
	}
	row, err := s.HookDefGet(ctx, defID)
	if err != nil {
		return row, err
	}
	row.ActivePromoter = &promoter
	return row, nil
}

func (s *Store) HookDefSetRetired(ctx context.Context, defID string, retired bool, seen ...store.DefSeen) error {
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var name, tenant string
	err = tx.QueryRowContext(ctx, `SELECT name, tenant_id FROM hook_defs WHERE def_id = ?`, defID).Scan(&name, &tenant)
	if err == sql.ErrNoRows {
		return &store.ErrNotFound{Kind: "hook_def", ID: defID}
	}
	if err != nil {
		return err
	}
	if err := checkDefSeen(ctx, tx, store.DefKindHook, tenant, name, seen); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE hook_defs SET retired = ? WHERE def_id = ?`,
		boolToInt(retired), defID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// HookDefDelete hard-deletes every version of (tenantID, name) and its active
// pointer in one transaction. The pointer goes first: it references a
// hook_defs row. Returns whether any version row was removed.
func (s *Store) HookDefDelete(ctx context.Context, tenantID, name string, seen ...store.DefSeen) (bool, error) {
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return false, fmt.Errorf("hook_def delete: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkDefSeen(ctx, tx, store.DefKindHook, tenantID, name, seen); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM hook_def_active WHERE tenant_id = ? AND name = ?`, tenantID, name); err != nil {
		return false, fmt.Errorf("hook_def delete active: %w", err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM hook_defs WHERE tenant_id = ? AND name = ?`, tenantID, name)
	if err != nil {
		return false, fmt.Errorf("hook_def delete rows: %w", err)
	}
	n, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("hook_def delete: commit: %w", err)
	}
	return n > 0, nil
}

const hookDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	COALESCE(content_sha256, ''),
	tenant_id, code_author_class
FROM hook_defs`

// scanHookDef reads one hookDefSelect row from either *sql.Row or *sql.Rows,
// so the single-row and list paths cannot drift apart.
func scanHookDef(sc interface{ Scan(...any) error }) (store.HookDefRow, error) {
	var (
		out        store.HookDefRow
		definition string
		createdAt  int64
		retired    int
	)
	if err := sc.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&createdAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&retired,
		&out.ContentSHA256,
		&out.TenantID, &out.CodeAuthorClass,
	); err != nil {
		return store.HookDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	out.CreatedAt = time.Unix(0, createdAt)
	out.Retired = retired != 0
	return out, nil
}

// ---- v0.9.x MCPServerDef substrate ----
//
// Direct mirror of the SkillDef methods above. Same per-name lock
// for version monotonicity, same scan/select helpers, same error
// surfaces. The only divergence is the table name and the typed
// error (ErrMCPServerDefParentNotFound instead of ErrSkillDefParentNotFound).

func (s *Store) MCPServerDefCreate(ctx context.Context, row store.MCPServerDefRow) (store.MCPServerDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.MCPServerDefRow{}, fmt.Errorf("mcp_server_def: def_id + name required")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return store.MCPServerDefRow{}, err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return store.MCPServerDefRow{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if row.ParentDefID != "" {
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM mcp_server_defs WHERE def_id = ?`, row.ParentDefID).Scan(&n); err != nil {
			return store.MCPServerDefRow{}, err
		}
		if n == 0 {
			return store.MCPServerDefRow{}, store.ErrMCPServerDefParentNotFound
		}
	}

	// RFC N: version allocation is scoped per (tenant, name) so two
	// tenants' v1 don't collide on UNIQUE(tenant_id, name, version).
	var maxVer sql.NullInt64
	if err := conn.QueryRowContext(ctx,
		`SELECT MAX(version) FROM mcp_server_defs WHERE tenant_id = ? AND name = ?`, row.TenantID, row.Name,
	).Scan(&maxVer); err != nil {
		return store.MCPServerDefRow{}, err
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now()

	if _, err := conn.ExecContext(ctx,
		`INSERT INTO mcp_server_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, content_sha256, tenant_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.DefID, row.Name, row.Version, nilIfEmpty(row.ParentDefID),
		string(row.Definition), nilIfEmpty(row.Description),
		row.CreatedAt.UnixNano(),
		nilIfEmpty(row.CreatedByAgentID), nilIfEmpty(row.CreatedByRunID),
		boolToInt(row.Retired), boolToInt(row.BootstrappedFromStatic),
		nilIfEmpty(row.ContentSHA256), row.TenantID,
	); err != nil {
		return store.MCPServerDefRow{}, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return store.MCPServerDefRow{}, err
	}
	committed = true
	return row, nil
}

func (s *Store) MCPServerDefGet(ctx context.Context, defID string) (store.MCPServerDefRow, error) {
	row, err := s.scanMCPServerDef(s.db.QueryRowContext(ctx, mcpServerDefSelect+` WHERE def_id = ?`, defID))
	if err == sql.ErrNoRows {
		return store.MCPServerDefRow{}, &store.ErrNotFound{Kind: "mcp_server_def", ID: defID}
	}
	return row, err
}

func (s *Store) MCPServerDefGetByNameVersion(ctx context.Context, name string, version int) (store.MCPServerDefRow, error) {
	row, err := s.scanMCPServerDef(s.db.QueryRowContext(ctx, mcpServerDefSelect+` WHERE name = ? AND version = ?`, name, version))
	if err == sql.ErrNoRows {
		return store.MCPServerDefRow{}, &store.ErrNotFound{Kind: "mcp_server_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) MCPServerDefListByName(ctx context.Context, name string) ([]store.MCPServerDefRow, error) {
	rows, err := s.db.QueryContext(ctx, mcpServerDefSelect+` WHERE name = ? ORDER BY version DESC`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanMCPServerDefRows(rows)
}

func (s *Store) MCPServerDefListChildren(ctx context.Context, parentDefID string) ([]store.MCPServerDefRow, error) {
	rows, err := s.db.QueryContext(ctx, mcpServerDefSelect+` WHERE parent_def_id = ? ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanMCPServerDefRows(rows)
}

func (s *Store) MCPServerDefListNames(ctx context.Context) ([]store.MCPServerDefNameSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			d.tenant_id,
			d.name,
			COUNT(*)                              AS version_count,
			COUNT(*) FILTER (WHERE d.retired = 0) AS live_version_count,
			MAX(d.version)                        AS latest_version,
			MAX(d.created_at)                     AS last_updated,
			COALESCE(a.def_id, '')                AS active_def_id,
			COALESCE(ad.retired, 0)               AS active_retired
		FROM mcp_server_defs d
		LEFT JOIN mcp_server_def_active a ON a.name = d.name AND a.tenant_id = d.tenant_id
		LEFT JOIN mcp_server_defs ad      ON ad.def_id = a.def_id
		GROUP BY d.tenant_id, d.name, a.def_id, ad.retired
		ORDER BY d.tenant_id, d.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []store.MCPServerDefNameSummary
	for rows.Next() {
		var ns store.MCPServerDefNameSummary
		var updatedAt int64
		var activeRetired int
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LiveVersionCount, &ns.LatestVersion, &updatedAt, &ns.ActiveDefID, &activeRetired); err != nil {
			return nil, err
		}
		ns.LastUpdated = time.Unix(0, updatedAt)
		ns.ActiveRetired = activeRetired != 0
		out = append(out, ns)
	}
	return out, rows.Err()
}

// MCPServerDefSetActive UPSERTs the active pointer for (tenantID, name).
// RFC N: validates the def belongs to BOTH the named server AND the
// supplied tenant — a def can only be promoted within its own tenant.
func (s *Store) MCPServerDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter store.DefPromoter) error {
	var (
		rowName   string
		rowTenant string
	)
	err := s.db.QueryRowContext(ctx, `SELECT name, tenant_id FROM mcp_server_defs WHERE def_id = ?`, defID).Scan(&rowName, &rowTenant)
	if err == sql.ErrNoRows {
		return &store.ErrNotFound{Kind: "mcp_server_def", ID: defID}
	}
	if err != nil {
		return err
	}
	if rowName != name {
		return fmt.Errorf("mcp_server_def_active: def_id %q has name %q, refusing to promote under name %q", defID, rowName, name)
	}
	if rowTenant != tenantID {
		return fmt.Errorf("mcp_server_def_active: def_id %q belongs to tenant %q, refusing to promote under tenant %q", defID, rowTenant, tenantID)
	}
	promoterSubject, promoterClass, err := sqlshared.DefPromoterArgs(promoter)
	if err != nil {
		return fmt.Errorf("mcp_server_def_active: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO mcp_server_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(tenant_id, name) DO UPDATE SET
		    def_id               = excluded.def_id,
		    promoted_at          = excluded.promoted_at,
		    promoted_by_agent_id = excluded.promoted_by_agent_id,
		    promoter_subject     = excluded.promoter_subject,
		    promoter_class       = excluded.promoter_class`,
		tenantID, name, defID, time.Now().UnixNano(), nilIfEmpty(promotedByAgentID), promoterSubject, promoterClass,
	)
	return err
}

// MCPServerDefGetActive returns the active row for (tenantID, name).
// *ErrNotFound when no pointer exists. RFC N: tenantID "" = the shared/
// operator/legacy tenant.
func (s *Store) MCPServerDefGetActive(ctx context.Context, tenantID, name string) (store.MCPServerDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass sql.NullString
	)
	err := s.db.QueryRowContext(ctx, `SELECT def_id, promoter_subject, promoter_class FROM mcp_server_def_active WHERE tenant_id = ? AND name = ?`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if err == sql.ErrNoRows {
		return store.MCPServerDefRow{}, &store.ErrNotFound{Kind: "mcp_server_def_active", ID: name}
	}
	if err != nil {
		return store.MCPServerDefRow{}, err
	}
	promoter, err := sqlshared.DefPromoterFromColumns(promoterSubject.Valid, promoterSubject.String, promoterClass.Valid, promoterClass.String)
	if err != nil {
		return store.MCPServerDefRow{}, fmt.Errorf("mcp_server_def_active %q: %w", name, err)
	}
	row, err := s.MCPServerDefGet(ctx, defID)
	if err != nil {
		return row, err
	}
	row.ActivePromoter = &promoter
	return row, nil
}

func (s *Store) MCPServerDefSetRetired(ctx context.Context, defID string, retired bool) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE mcp_server_defs SET retired = ? WHERE def_id = ?`,
		boolToInt(retired), defID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return &store.ErrNotFound{Kind: "mcp_server_def", ID: defID}
	}
	return nil
}

// BackfillMCPServerDefContentSHA256 — see store.Store doc.
func (s *Store) BackfillMCPServerDefContentSHA256(ctx context.Context, signFn func(name string, def []byte) (string, error)) (int, error) {
	return s.backfillContentSHA256(ctx, "mcp_server_defs", signFn)
}

const mcpServerDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	COALESCE(content_sha256, ''),
	tenant_id
FROM mcp_server_defs`

func (s *Store) scanMCPServerDef(row *sql.Row) (store.MCPServerDefRow, error) {
	var (
		out        store.MCPServerDefRow
		definition string
		createdAt  int64
		retired    int
		bootstrap  int
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&createdAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&retired, &bootstrap,
		&out.ContentSHA256,
		&out.TenantID,
	)
	if err != nil {
		return store.MCPServerDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	out.CreatedAt = time.Unix(0, createdAt)
	out.Retired = retired != 0
	out.BootstrappedFromStatic = bootstrap != 0
	return out, nil
}

func (s *Store) scanMCPServerDefRows(rows *sql.Rows) ([]store.MCPServerDefRow, error) {
	var out []store.MCPServerDefRow
	for rows.Next() {
		var (
			r          store.MCPServerDefRow
			definition string
			createdAt  int64
			retired    int
			bootstrap  int
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&createdAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&retired, &bootstrap,
			&r.ContentSHA256,
			&r.TenantID,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		r.CreatedAt = time.Unix(0, createdAt)
		r.Retired = retired != 0
		r.BootstrappedFromStatic = bootstrap != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- v1.x RFC E ScheduleDef substrate ----
//
// Mirror of MCPServerDef* without content_sha256.

func (s *Store) ScheduleDefCreate(ctx context.Context, row store.ScheduleDefRow) (store.ScheduleDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.ScheduleDefRow{}, fmt.Errorf("schedule_def: def_id + name required")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return store.ScheduleDefRow{}, err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return store.ScheduleDefRow{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if row.ParentDefID != "" {
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM schedule_defs WHERE def_id = ?`, row.ParentDefID).Scan(&n); err != nil {
			return store.ScheduleDefRow{}, err
		}
		if n == 0 {
			return store.ScheduleDefRow{}, store.ErrScheduleDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := conn.QueryRowContext(ctx,
		`SELECT MAX(version) FROM schedule_defs WHERE tenant_id = ? AND name = ?`, row.TenantID, row.Name,
	).Scan(&maxVer); err != nil {
		return store.ScheduleDefRow{}, err
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now()

	if _, err := conn.ExecContext(ctx,
		`INSERT INTO schedule_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, tenant_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.DefID, row.Name, row.Version, nilIfEmpty(row.ParentDefID),
		string(row.Definition), nilIfEmpty(row.Description),
		row.CreatedAt.UnixNano(),
		nilIfEmpty(row.CreatedByAgentID), nilIfEmpty(row.CreatedByRunID),
		boolToInt(row.Retired), boolToInt(row.BootstrappedFromStatic), row.TenantID,
	); err != nil {
		return store.ScheduleDefRow{}, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return store.ScheduleDefRow{}, err
	}
	committed = true
	return row, nil
}

func (s *Store) ScheduleDefGet(ctx context.Context, defID string) (store.ScheduleDefRow, error) {
	row, err := s.scanScheduleDef(s.db.QueryRowContext(ctx, scheduleDefSelect+` WHERE def_id = ?`, defID))
	if err == sql.ErrNoRows {
		return store.ScheduleDefRow{}, &store.ErrNotFound{Kind: "schedule_def", ID: defID}
	}
	return row, err
}

// inListBatch bounds the ids one IN (...) list binds, well under SQLite's
// host-parameter limit.
const inListBatch = 500

// ScheduleDefGetMany reads the rows of defIDs in batches of inListBatch. An
// id with no row is left out.
func (s *Store) ScheduleDefGetMany(ctx context.Context, defIDs []string) ([]store.ScheduleDefRow, error) {
	var out []store.ScheduleDefRow
	for start := 0; start < len(defIDs); start += inListBatch {
		batch := defIDs[start:min(start+inListBatch, len(defIDs))]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		// #nosec G202 -- the IN list is "?" placeholders; the ids are bound
		rows, err := s.db.QueryContext(ctx, scheduleDefSelect+` WHERE def_id IN (`+placeholders(len(batch))+`)`, args...)
		if err != nil {
			return nil, err
		}
		got, err := s.scanScheduleDefRows(rows)
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
		out = append(out, got...)
	}
	return out, nil
}

func (s *Store) ScheduleDefGetByNameVersion(ctx context.Context, name string, version int) (store.ScheduleDefRow, error) {
	row, err := s.scanScheduleDef(s.db.QueryRowContext(ctx, scheduleDefSelect+` WHERE name = ? AND version = ?`, name, version))
	if err == sql.ErrNoRows {
		return store.ScheduleDefRow{}, &store.ErrNotFound{Kind: "schedule_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) ScheduleDefListByName(ctx context.Context, name string) ([]store.ScheduleDefRow, error) {
	rows, err := s.db.QueryContext(ctx, scheduleDefSelect+` WHERE name = ? ORDER BY version DESC`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanScheduleDefRows(rows)
}

func (s *Store) ScheduleDefListChildren(ctx context.Context, parentDefID string) ([]store.ScheduleDefRow, error) {
	rows, err := s.db.QueryContext(ctx, scheduleDefSelect+` WHERE parent_def_id = ? ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanScheduleDefRows(rows)
}

func (s *Store) ScheduleDefListNames(ctx context.Context) ([]store.ScheduleDefNameSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			d.tenant_id,
			d.name,
			COUNT(*)                  AS version_count,
			MAX(d.version)            AS latest_version,
			MAX(d.created_at)         AS last_updated,
			COALESCE(a.def_id, '')    AS active_def_id
		FROM schedule_defs d
		LEFT JOIN schedule_def_active a ON a.name = d.name AND a.tenant_id = d.tenant_id
		GROUP BY d.tenant_id, d.name, a.def_id
		ORDER BY d.tenant_id, d.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []store.ScheduleDefNameSummary
	for rows.Next() {
		var ns store.ScheduleDefNameSummary
		var updatedAt int64
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LatestVersion, &updatedAt, &ns.ActiveDefID); err != nil {
			return nil, err
		}
		ns.LastUpdated = time.Unix(0, updatedAt)
		out = append(out, ns)
	}
	return out, rows.Err()
}

// ScheduleDefSetActive UPSERTs the schedule_def_active pointer for
// (tenantID, name). RFC N: validates the def belongs to BOTH the named
// schedule AND the supplied tenant.
func (s *Store) ScheduleDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter store.DefPromoter) error {
	var (
		rowName   string
		rowTenant string
	)
	err := s.db.QueryRowContext(ctx, `SELECT name, tenant_id FROM schedule_defs WHERE def_id = ?`, defID).Scan(&rowName, &rowTenant)
	if err == sql.ErrNoRows {
		return &store.ErrNotFound{Kind: "schedule_def", ID: defID}
	}
	if err != nil {
		return err
	}
	if rowName != name {
		return fmt.Errorf("schedule_def_active: def_id %q has name %q, refusing to promote under name %q", defID, rowName, name)
	}
	if rowTenant != tenantID {
		return fmt.Errorf("schedule_def_active: def_id %q belongs to tenant %q, refusing to promote under tenant %q", defID, rowTenant, tenantID)
	}
	promoterSubject, promoterClass, err := sqlshared.DefPromoterArgs(promoter)
	if err != nil {
		return fmt.Errorf("schedule_def_active: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO schedule_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(tenant_id, name) DO UPDATE SET
		    def_id               = excluded.def_id,
		    promoted_at          = excluded.promoted_at,
		    promoted_by_agent_id = excluded.promoted_by_agent_id,
		    promoter_subject     = excluded.promoter_subject,
		    promoter_class       = excluded.promoter_class`,
		tenantID, name, defID, time.Now().UnixNano(), nilIfEmpty(promotedByAgentID), promoterSubject, promoterClass,
	)
	return err
}

func (s *Store) ScheduleDefGetActive(ctx context.Context, tenantID, name string) (store.ScheduleDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass sql.NullString
	)
	err := s.db.QueryRowContext(ctx, `SELECT def_id, promoter_subject, promoter_class FROM schedule_def_active WHERE tenant_id = ? AND name = ?`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if err == sql.ErrNoRows {
		return store.ScheduleDefRow{}, &store.ErrNotFound{Kind: "schedule_def_active", ID: name}
	}
	if err != nil {
		return store.ScheduleDefRow{}, err
	}
	promoter, err := sqlshared.DefPromoterFromColumns(promoterSubject.Valid, promoterSubject.String, promoterClass.Valid, promoterClass.String)
	if err != nil {
		return store.ScheduleDefRow{}, fmt.Errorf("schedule_def_active %q: %w", name, err)
	}
	row, err := s.ScheduleDefGet(ctx, defID)
	if err != nil {
		return row, err
	}
	row.ActivePromoter = &promoter
	return row, nil
}

func (s *Store) ScheduleDefSetRetired(ctx context.Context, defID string, retired bool) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE schedule_defs SET retired = ? WHERE def_id = ?`,
		boolToInt(retired), defID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return &store.ErrNotFound{Kind: "schedule_def", ID: defID}
	}
	return nil
}

const scheduleDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	tenant_id
FROM schedule_defs`

func (s *Store) scanScheduleDef(row *sql.Row) (store.ScheduleDefRow, error) {
	var (
		out        store.ScheduleDefRow
		definition string
		createdAt  int64
		retired    int
		bootstrap  int
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&createdAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&retired, &bootstrap,
		&out.TenantID,
	)
	if err != nil {
		return store.ScheduleDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	out.CreatedAt = time.Unix(0, createdAt)
	out.Retired = retired != 0
	out.BootstrappedFromStatic = bootstrap != 0
	return out, nil
}

func (s *Store) scanScheduleDefRows(rows *sql.Rows) ([]store.ScheduleDefRow, error) {
	var out []store.ScheduleDefRow
	for rows.Next() {
		var (
			r          store.ScheduleDefRow
			definition string
			createdAt  int64
			retired    int
			bootstrap  int
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&createdAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&retired, &bootstrap,
			&r.TenantID,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		r.CreatedAt = time.Unix(0, createdAt)
		r.Retired = retired != 0
		r.BootstrappedFromStatic = bootstrap != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- v1.x RFC G A2AServerCardDef substrate ----
//
// Mirror of ScheduleDef* without the sweeper run_state table.

func (s *Store) A2AServerCardDefCreate(ctx context.Context, row store.A2AServerCardDefRow) (store.A2AServerCardDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.A2AServerCardDefRow{}, fmt.Errorf("a2a_server_card_def: def_id + name required")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return store.A2AServerCardDefRow{}, err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return store.A2AServerCardDefRow{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if row.ParentDefID != "" {
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM a2a_server_card_defs WHERE def_id = ?`, row.ParentDefID).Scan(&n); err != nil {
			return store.A2AServerCardDefRow{}, err
		}
		if n == 0 {
			return store.A2AServerCardDefRow{}, store.ErrA2AServerCardDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := conn.QueryRowContext(ctx,
		`SELECT MAX(version) FROM a2a_server_card_defs WHERE tenant_id = ? AND name = ?`, row.TenantID, row.Name,
	).Scan(&maxVer); err != nil {
		return store.A2AServerCardDefRow{}, err
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now()

	if _, err := conn.ExecContext(ctx,
		`INSERT INTO a2a_server_card_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, tenant_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.DefID, row.Name, row.Version, nilIfEmpty(row.ParentDefID),
		string(row.Definition), nilIfEmpty(row.Description),
		row.CreatedAt.UnixNano(),
		nilIfEmpty(row.CreatedByAgentID), nilIfEmpty(row.CreatedByRunID),
		boolToInt(row.Retired), boolToInt(row.BootstrappedFromStatic), row.TenantID,
	); err != nil {
		return store.A2AServerCardDefRow{}, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return store.A2AServerCardDefRow{}, err
	}
	committed = true
	return row, nil
}

func (s *Store) A2AServerCardDefGet(ctx context.Context, defID string) (store.A2AServerCardDefRow, error) {
	row, err := s.scanA2AServerCardDef(s.db.QueryRowContext(ctx, a2aServerCardDefSelect+` WHERE def_id = ?`, defID))
	if err == sql.ErrNoRows {
		return store.A2AServerCardDefRow{}, &store.ErrNotFound{Kind: "a2a_server_card_def", ID: defID}
	}
	return row, err
}

func (s *Store) A2AServerCardDefGetByNameVersion(ctx context.Context, name string, version int) (store.A2AServerCardDefRow, error) {
	row, err := s.scanA2AServerCardDef(s.db.QueryRowContext(ctx, a2aServerCardDefSelect+` WHERE name = ? AND version = ?`, name, version))
	if err == sql.ErrNoRows {
		return store.A2AServerCardDefRow{}, &store.ErrNotFound{Kind: "a2a_server_card_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) A2AServerCardDefListByName(ctx context.Context, name string) ([]store.A2AServerCardDefRow, error) {
	rows, err := s.db.QueryContext(ctx, a2aServerCardDefSelect+` WHERE name = ? ORDER BY version DESC`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanA2AServerCardDefRows(rows)
}

func (s *Store) A2AServerCardDefListChildren(ctx context.Context, parentDefID string) ([]store.A2AServerCardDefRow, error) {
	rows, err := s.db.QueryContext(ctx, a2aServerCardDefSelect+` WHERE parent_def_id = ? ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanA2AServerCardDefRows(rows)
}

func (s *Store) A2AServerCardDefListNames(ctx context.Context) ([]store.A2AServerCardDefNameSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			d.tenant_id,
			d.name,
			COUNT(*)                  AS version_count,
			MAX(d.version)            AS latest_version,
			MAX(d.created_at)         AS last_updated,
			COALESCE(a.def_id, '')    AS active_def_id
		FROM a2a_server_card_defs d
		LEFT JOIN a2a_server_card_def_active a ON a.name = d.name AND a.tenant_id = d.tenant_id
		GROUP BY d.tenant_id, d.name, a.def_id
		ORDER BY d.tenant_id, d.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []store.A2AServerCardDefNameSummary
	for rows.Next() {
		var ns store.A2AServerCardDefNameSummary
		var updatedAt int64
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LatestVersion, &updatedAt, &ns.ActiveDefID); err != nil {
			return nil, err
		}
		ns.LastUpdated = time.Unix(0, updatedAt)
		out = append(out, ns)
	}
	return out, rows.Err()
}

// A2AServerCardDefSetActive UPSERTs the a2a_server_card_def_active pointer
// for (tenantID, name). RFC N: validates the def belongs to BOTH the named
// card AND the supplied tenant.
func (s *Store) A2AServerCardDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter store.DefPromoter) error {
	var (
		rowName   string
		rowTenant string
	)
	err := s.db.QueryRowContext(ctx, `SELECT name, tenant_id FROM a2a_server_card_defs WHERE def_id = ?`, defID).Scan(&rowName, &rowTenant)
	if err == sql.ErrNoRows {
		return &store.ErrNotFound{Kind: "a2a_server_card_def", ID: defID}
	}
	if err != nil {
		return err
	}
	if rowName != name {
		return fmt.Errorf("a2a_server_card_def_active: def_id %q has name %q, refusing to promote under name %q", defID, rowName, name)
	}
	if rowTenant != tenantID {
		return fmt.Errorf("a2a_server_card_def_active: def_id %q belongs to tenant %q, refusing to promote under tenant %q", defID, rowTenant, tenantID)
	}
	promoterSubject, promoterClass, err := sqlshared.DefPromoterArgs(promoter)
	if err != nil {
		return fmt.Errorf("a2a_server_card_def_active: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO a2a_server_card_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(tenant_id, name) DO UPDATE SET
		    def_id               = excluded.def_id,
		    promoted_at          = excluded.promoted_at,
		    promoted_by_agent_id = excluded.promoted_by_agent_id,
		    promoter_subject     = excluded.promoter_subject,
		    promoter_class       = excluded.promoter_class`,
		tenantID, name, defID, time.Now().UnixNano(), nilIfEmpty(promotedByAgentID), promoterSubject, promoterClass,
	)
	return err
}

func (s *Store) A2AServerCardDefGetActive(ctx context.Context, tenantID, name string) (store.A2AServerCardDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass sql.NullString
	)
	err := s.db.QueryRowContext(ctx, `SELECT def_id, promoter_subject, promoter_class FROM a2a_server_card_def_active WHERE tenant_id = ? AND name = ?`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if err == sql.ErrNoRows {
		return store.A2AServerCardDefRow{}, &store.ErrNotFound{Kind: "a2a_server_card_def_active", ID: name}
	}
	if err != nil {
		return store.A2AServerCardDefRow{}, err
	}
	promoter, err := sqlshared.DefPromoterFromColumns(promoterSubject.Valid, promoterSubject.String, promoterClass.Valid, promoterClass.String)
	if err != nil {
		return store.A2AServerCardDefRow{}, fmt.Errorf("a2a_server_card_def_active %q: %w", name, err)
	}
	row, err := s.A2AServerCardDefGet(ctx, defID)
	if err != nil {
		return row, err
	}
	row.ActivePromoter = &promoter
	return row, nil
}

func (s *Store) A2AServerCardDefSetRetired(ctx context.Context, defID string, retired bool) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE a2a_server_card_defs SET retired = ? WHERE def_id = ?`,
		boolToInt(retired), defID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return &store.ErrNotFound{Kind: "a2a_server_card_def", ID: defID}
	}
	return nil
}

const a2aServerCardDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	tenant_id
FROM a2a_server_card_defs`

func (s *Store) scanA2AServerCardDef(row *sql.Row) (store.A2AServerCardDefRow, error) {
	var (
		out        store.A2AServerCardDefRow
		definition string
		createdAt  int64
		retired    int
		bootstrap  int
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&createdAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&retired, &bootstrap,
		&out.TenantID,
	)
	if err != nil {
		return store.A2AServerCardDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	out.CreatedAt = time.Unix(0, createdAt)
	out.Retired = retired != 0
	out.BootstrappedFromStatic = bootstrap != 0
	return out, nil
}

func (s *Store) scanA2AServerCardDefRows(rows *sql.Rows) ([]store.A2AServerCardDefRow, error) {
	var out []store.A2AServerCardDefRow
	for rows.Next() {
		var (
			r          store.A2AServerCardDefRow
			definition string
			createdAt  int64
			retired    int
			bootstrap  int
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&createdAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&retired, &bootstrap,
			&r.TenantID,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		r.CreatedAt = time.Unix(0, createdAt)
		r.Retired = retired != 0
		r.BootstrappedFromStatic = bootstrap != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- v1.x RFC G A2AAgentDef substrate ----
//
// Mirror of ScheduleDef* without the sweeper run_state table.

func (s *Store) A2AAgentDefCreate(ctx context.Context, row store.A2AAgentDefRow) (store.A2AAgentDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.A2AAgentDefRow{}, fmt.Errorf("a2a_agent_def: def_id + name required")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return store.A2AAgentDefRow{}, err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return store.A2AAgentDefRow{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if row.ParentDefID != "" {
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM a2a_agent_defs WHERE def_id = ?`, row.ParentDefID).Scan(&n); err != nil {
			return store.A2AAgentDefRow{}, err
		}
		if n == 0 {
			return store.A2AAgentDefRow{}, store.ErrA2AAgentDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := conn.QueryRowContext(ctx,
		`SELECT MAX(version) FROM a2a_agent_defs WHERE tenant_id = ? AND name = ?`, row.TenantID, row.Name,
	).Scan(&maxVer); err != nil {
		return store.A2AAgentDefRow{}, err
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now()

	if _, err := conn.ExecContext(ctx,
		`INSERT INTO a2a_agent_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, tenant_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.DefID, row.Name, row.Version, nilIfEmpty(row.ParentDefID),
		string(row.Definition), nilIfEmpty(row.Description),
		row.CreatedAt.UnixNano(),
		nilIfEmpty(row.CreatedByAgentID), nilIfEmpty(row.CreatedByRunID),
		boolToInt(row.Retired), boolToInt(row.BootstrappedFromStatic), row.TenantID,
	); err != nil {
		return store.A2AAgentDefRow{}, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return store.A2AAgentDefRow{}, err
	}
	committed = true
	return row, nil
}

func (s *Store) A2AAgentDefGet(ctx context.Context, defID string) (store.A2AAgentDefRow, error) {
	row, err := s.scanA2AAgentDef(s.db.QueryRowContext(ctx, a2aAgentDefSelect+` WHERE def_id = ?`, defID))
	if err == sql.ErrNoRows {
		return store.A2AAgentDefRow{}, &store.ErrNotFound{Kind: "a2a_agent_def", ID: defID}
	}
	return row, err
}

func (s *Store) A2AAgentDefGetByNameVersion(ctx context.Context, name string, version int) (store.A2AAgentDefRow, error) {
	row, err := s.scanA2AAgentDef(s.db.QueryRowContext(ctx, a2aAgentDefSelect+` WHERE name = ? AND version = ?`, name, version))
	if err == sql.ErrNoRows {
		return store.A2AAgentDefRow{}, &store.ErrNotFound{Kind: "a2a_agent_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) A2AAgentDefListByName(ctx context.Context, name string) ([]store.A2AAgentDefRow, error) {
	rows, err := s.db.QueryContext(ctx, a2aAgentDefSelect+` WHERE name = ? ORDER BY version DESC`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanA2AAgentDefRows(rows)
}

func (s *Store) A2AAgentDefListChildren(ctx context.Context, parentDefID string) ([]store.A2AAgentDefRow, error) {
	rows, err := s.db.QueryContext(ctx, a2aAgentDefSelect+` WHERE parent_def_id = ? ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanA2AAgentDefRows(rows)
}

func (s *Store) A2AAgentDefListNames(ctx context.Context) ([]store.A2AAgentDefNameSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			d.tenant_id,
			d.name,
			COUNT(*)                  AS version_count,
			MAX(d.version)            AS latest_version,
			MAX(d.created_at)         AS last_updated,
			COALESCE(a.def_id, '')    AS active_def_id
		FROM a2a_agent_defs d
		LEFT JOIN a2a_agent_def_active a ON a.name = d.name AND a.tenant_id = d.tenant_id
		GROUP BY d.tenant_id, d.name, a.def_id
		ORDER BY d.tenant_id, d.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []store.A2AAgentDefNameSummary
	for rows.Next() {
		var ns store.A2AAgentDefNameSummary
		var updatedAt int64
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LatestVersion, &updatedAt, &ns.ActiveDefID); err != nil {
			return nil, err
		}
		ns.LastUpdated = time.Unix(0, updatedAt)
		out = append(out, ns)
	}
	return out, rows.Err()
}

// A2AAgentDefSetActive UPSERTs the a2a_agent_def_active pointer for
// (tenantID, name). RFC N: validates the def belongs to BOTH the named
// peer AND the supplied tenant.
func (s *Store) A2AAgentDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter store.DefPromoter) error {
	var (
		rowName   string
		rowTenant string
	)
	err := s.db.QueryRowContext(ctx, `SELECT name, tenant_id FROM a2a_agent_defs WHERE def_id = ?`, defID).Scan(&rowName, &rowTenant)
	if err == sql.ErrNoRows {
		return &store.ErrNotFound{Kind: "a2a_agent_def", ID: defID}
	}
	if err != nil {
		return err
	}
	if rowName != name {
		return fmt.Errorf("a2a_agent_def_active: def_id %q has name %q, refusing to promote under name %q", defID, rowName, name)
	}
	if rowTenant != tenantID {
		return fmt.Errorf("a2a_agent_def_active: def_id %q belongs to tenant %q, refusing to promote under tenant %q", defID, rowTenant, tenantID)
	}
	promoterSubject, promoterClass, err := sqlshared.DefPromoterArgs(promoter)
	if err != nil {
		return fmt.Errorf("a2a_agent_def_active: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO a2a_agent_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(tenant_id, name) DO UPDATE SET
		    def_id               = excluded.def_id,
		    promoted_at          = excluded.promoted_at,
		    promoted_by_agent_id = excluded.promoted_by_agent_id,
		    promoter_subject     = excluded.promoter_subject,
		    promoter_class       = excluded.promoter_class`,
		tenantID, name, defID, time.Now().UnixNano(), nilIfEmpty(promotedByAgentID), promoterSubject, promoterClass,
	)
	return err
}

func (s *Store) A2AAgentDefGetActive(ctx context.Context, tenantID, name string) (store.A2AAgentDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass sql.NullString
	)
	err := s.db.QueryRowContext(ctx, `SELECT def_id, promoter_subject, promoter_class FROM a2a_agent_def_active WHERE tenant_id = ? AND name = ?`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if err == sql.ErrNoRows {
		return store.A2AAgentDefRow{}, &store.ErrNotFound{Kind: "a2a_agent_def_active", ID: name}
	}
	if err != nil {
		return store.A2AAgentDefRow{}, err
	}
	promoter, err := sqlshared.DefPromoterFromColumns(promoterSubject.Valid, promoterSubject.String, promoterClass.Valid, promoterClass.String)
	if err != nil {
		return store.A2AAgentDefRow{}, fmt.Errorf("a2a_agent_def_active %q: %w", name, err)
	}
	row, err := s.A2AAgentDefGet(ctx, defID)
	if err != nil {
		return row, err
	}
	row.ActivePromoter = &promoter
	return row, nil
}

func (s *Store) A2AAgentDefSetRetired(ctx context.Context, defID string, retired bool) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE a2a_agent_defs SET retired = ? WHERE def_id = ?`,
		boolToInt(retired), defID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return &store.ErrNotFound{Kind: "a2a_agent_def", ID: defID}
	}
	return nil
}

const a2aAgentDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	tenant_id
FROM a2a_agent_defs`

func (s *Store) scanA2AAgentDef(row *sql.Row) (store.A2AAgentDefRow, error) {
	var (
		out        store.A2AAgentDefRow
		definition string
		createdAt  int64
		retired    int
		bootstrap  int
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&createdAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&retired, &bootstrap,
		&out.TenantID,
	)
	if err != nil {
		return store.A2AAgentDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	out.CreatedAt = time.Unix(0, createdAt)
	out.Retired = retired != 0
	out.BootstrappedFromStatic = bootstrap != 0
	return out, nil
}

func (s *Store) scanA2AAgentDefRows(rows *sql.Rows) ([]store.A2AAgentDefRow, error) {
	var out []store.A2AAgentDefRow
	for rows.Next() {
		var (
			r          store.A2AAgentDefRow
			definition string
			createdAt  int64
			retired    int
			bootstrap  int
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&createdAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&retired, &bootstrap,
			&r.TenantID,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		r.CreatedAt = time.Unix(0, createdAt)
		r.Retired = retired != 0
		r.BootstrappedFromStatic = bootstrap != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- v1.x RFC H WebhookDef substrate ----
//
// Mirror of A2AAgentDef* without the sweeper run_state table.

func (s *Store) WebhookDefCreate(ctx context.Context, row store.WebhookDefRow) (store.WebhookDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.WebhookDefRow{}, fmt.Errorf("webhook_def: def_id + name required")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return store.WebhookDefRow{}, err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return store.WebhookDefRow{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if row.ParentDefID != "" {
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM webhook_defs WHERE def_id = ?`, row.ParentDefID).Scan(&n); err != nil {
			return store.WebhookDefRow{}, err
		}
		if n == 0 {
			return store.WebhookDefRow{}, store.ErrWebhookDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := conn.QueryRowContext(ctx,
		`SELECT MAX(version) FROM webhook_defs WHERE tenant_id = ? AND name = ?`, row.TenantID, row.Name,
	).Scan(&maxVer); err != nil {
		return store.WebhookDefRow{}, err
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now()

	if _, err := conn.ExecContext(ctx,
		`INSERT INTO webhook_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, tenant_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.DefID, row.Name, row.Version, nilIfEmpty(row.ParentDefID),
		string(row.Definition), nilIfEmpty(row.Description),
		row.CreatedAt.UnixNano(),
		nilIfEmpty(row.CreatedByAgentID), nilIfEmpty(row.CreatedByRunID),
		boolToInt(row.Retired), boolToInt(row.BootstrappedFromStatic), row.TenantID,
	); err != nil {
		return store.WebhookDefRow{}, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return store.WebhookDefRow{}, err
	}
	committed = true
	return row, nil
}

func (s *Store) WebhookDefGet(ctx context.Context, defID string) (store.WebhookDefRow, error) {
	row, err := s.scanWebhookDef(s.db.QueryRowContext(ctx, webhookDefSelect+` WHERE def_id = ?`, defID))
	if err == sql.ErrNoRows {
		return store.WebhookDefRow{}, &store.ErrNotFound{Kind: "webhook_def", ID: defID}
	}
	return row, err
}

func (s *Store) WebhookDefGetByNameVersion(ctx context.Context, name string, version int) (store.WebhookDefRow, error) {
	row, err := s.scanWebhookDef(s.db.QueryRowContext(ctx, webhookDefSelect+` WHERE name = ? AND version = ?`, name, version))
	if err == sql.ErrNoRows {
		return store.WebhookDefRow{}, &store.ErrNotFound{Kind: "webhook_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) WebhookDefListByName(ctx context.Context, name string) ([]store.WebhookDefRow, error) {
	rows, err := s.db.QueryContext(ctx, webhookDefSelect+` WHERE name = ? ORDER BY version DESC`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanWebhookDefRows(rows)
}

func (s *Store) WebhookDefListChildren(ctx context.Context, parentDefID string) ([]store.WebhookDefRow, error) {
	rows, err := s.db.QueryContext(ctx, webhookDefSelect+` WHERE parent_def_id = ? ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanWebhookDefRows(rows)
}

func (s *Store) WebhookDefListNames(ctx context.Context) ([]store.WebhookDefNameSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			d.tenant_id,
			d.name,
			COUNT(*)                  AS version_count,
			MAX(d.version)            AS latest_version,
			MAX(d.created_at)         AS last_updated,
			COALESCE(a.def_id, '')    AS active_def_id
		FROM webhook_defs d
		LEFT JOIN webhook_def_active a ON a.name = d.name AND a.tenant_id = d.tenant_id
		GROUP BY d.tenant_id, d.name, a.def_id
		ORDER BY d.tenant_id, d.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []store.WebhookDefNameSummary
	for rows.Next() {
		var ns store.WebhookDefNameSummary
		var updatedAt int64
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LatestVersion, &updatedAt, &ns.ActiveDefID); err != nil {
			return nil, err
		}
		ns.LastUpdated = time.Unix(0, updatedAt)
		out = append(out, ns)
	}
	return out, rows.Err()
}

// WebhookDefSetActive UPSERTs the webhook_def_active pointer for
// (tenantID, name). RFC N: validates the def belongs to BOTH the named
// webhook AND the supplied tenant.
func (s *Store) WebhookDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter store.DefPromoter) error {
	var (
		rowName   string
		rowTenant string
	)
	err := s.db.QueryRowContext(ctx, `SELECT name, tenant_id FROM webhook_defs WHERE def_id = ?`, defID).Scan(&rowName, &rowTenant)
	if err == sql.ErrNoRows {
		return &store.ErrNotFound{Kind: "webhook_def", ID: defID}
	}
	if err != nil {
		return err
	}
	if rowName != name {
		return fmt.Errorf("webhook_def_active: def_id %q has name %q, refusing to promote under name %q", defID, rowName, name)
	}
	if rowTenant != tenantID {
		return fmt.Errorf("webhook_def_active: def_id %q belongs to tenant %q, refusing to promote under tenant %q", defID, rowTenant, tenantID)
	}
	promoterSubject, promoterClass, err := sqlshared.DefPromoterArgs(promoter)
	if err != nil {
		return fmt.Errorf("webhook_def_active: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO webhook_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(tenant_id, name) DO UPDATE SET
		    def_id               = excluded.def_id,
		    promoted_at          = excluded.promoted_at,
		    promoted_by_agent_id = excluded.promoted_by_agent_id,
		    promoter_subject     = excluded.promoter_subject,
		    promoter_class       = excluded.promoter_class`,
		tenantID, name, defID, time.Now().UnixNano(), nilIfEmpty(promotedByAgentID), promoterSubject, promoterClass,
	)
	return err
}

func (s *Store) WebhookDefGetActive(ctx context.Context, tenantID, name string) (store.WebhookDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass sql.NullString
	)
	err := s.db.QueryRowContext(ctx, `SELECT def_id, promoter_subject, promoter_class FROM webhook_def_active WHERE tenant_id = ? AND name = ?`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if err == sql.ErrNoRows {
		return store.WebhookDefRow{}, &store.ErrNotFound{Kind: "webhook_def_active", ID: name}
	}
	if err != nil {
		return store.WebhookDefRow{}, err
	}
	promoter, err := sqlshared.DefPromoterFromColumns(promoterSubject.Valid, promoterSubject.String, promoterClass.Valid, promoterClass.String)
	if err != nil {
		return store.WebhookDefRow{}, fmt.Errorf("webhook_def_active %q: %w", name, err)
	}
	row, err := s.WebhookDefGet(ctx, defID)
	if err != nil {
		return row, err
	}
	row.ActivePromoter = &promoter
	return row, nil
}

func (s *Store) WebhookDefSetRetired(ctx context.Context, defID string, retired bool) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE webhook_defs SET retired = ? WHERE def_id = ?`,
		boolToInt(retired), defID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return &store.ErrNotFound{Kind: "webhook_def", ID: defID}
	}
	return nil
}

const webhookDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	tenant_id
FROM webhook_defs`

func (s *Store) scanWebhookDef(row *sql.Row) (store.WebhookDefRow, error) {
	var (
		out        store.WebhookDefRow
		definition string
		createdAt  int64
		retired    int
		bootstrap  int
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&createdAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&retired, &bootstrap,
		&out.TenantID,
	)
	if err != nil {
		return store.WebhookDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	out.CreatedAt = time.Unix(0, createdAt)
	out.Retired = retired != 0
	out.BootstrappedFromStatic = bootstrap != 0
	return out, nil
}

func (s *Store) scanWebhookDefRows(rows *sql.Rows) ([]store.WebhookDefRow, error) {
	var out []store.WebhookDefRow
	for rows.Next() {
		var (
			r          store.WebhookDefRow
			definition string
			createdAt  int64
			retired    int
			bootstrap  int
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&createdAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&retired, &bootstrap,
			&r.TenantID,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		r.CreatedAt = time.Unix(0, createdAt)
		r.Retired = retired != 0
		r.BootstrappedFromStatic = bootstrap != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- RFC I MR-3a MemoryBackendDef substrate ----
//
// Faithful mirror of WebhookDef* (which itself mirrors A2AAgentDef*
// without the sweeper run_state table).

func (s *Store) MemoryBackendDefCreate(ctx context.Context, row store.MemoryBackendDefRow) (store.MemoryBackendDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.MemoryBackendDefRow{}, fmt.Errorf("memory_backend_def: def_id + name required")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return store.MemoryBackendDefRow{}, err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return store.MemoryBackendDefRow{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if row.ParentDefID != "" {
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_backend_defs WHERE def_id = ?`, row.ParentDefID).Scan(&n); err != nil {
			return store.MemoryBackendDefRow{}, err
		}
		if n == 0 {
			return store.MemoryBackendDefRow{}, store.ErrMemoryBackendDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := conn.QueryRowContext(ctx,
		`SELECT MAX(version) FROM memory_backend_defs WHERE tenant_id = ? AND name = ?`, row.TenantID, row.Name,
	).Scan(&maxVer); err != nil {
		return store.MemoryBackendDefRow{}, err
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now()

	if _, err := conn.ExecContext(ctx,
		`INSERT INTO memory_backend_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, tenant_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.DefID, row.Name, row.Version, nilIfEmpty(row.ParentDefID),
		string(row.Definition), nilIfEmpty(row.Description),
		row.CreatedAt.UnixNano(),
		nilIfEmpty(row.CreatedByAgentID), nilIfEmpty(row.CreatedByRunID),
		boolToInt(row.Retired), boolToInt(row.BootstrappedFromStatic), row.TenantID,
	); err != nil {
		return store.MemoryBackendDefRow{}, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return store.MemoryBackendDefRow{}, err
	}
	committed = true
	return row, nil
}

func (s *Store) MemoryBackendDefGet(ctx context.Context, defID string) (store.MemoryBackendDefRow, error) {
	row, err := s.scanMemoryBackendDef(s.db.QueryRowContext(ctx, memoryBackendDefSelect+` WHERE def_id = ?`, defID))
	if err == sql.ErrNoRows {
		return store.MemoryBackendDefRow{}, &store.ErrNotFound{Kind: "memory_backend_def", ID: defID}
	}
	return row, err
}

func (s *Store) MemoryBackendDefGetByNameVersion(ctx context.Context, name string, version int) (store.MemoryBackendDefRow, error) {
	row, err := s.scanMemoryBackendDef(s.db.QueryRowContext(ctx, memoryBackendDefSelect+` WHERE name = ? AND version = ?`, name, version))
	if err == sql.ErrNoRows {
		return store.MemoryBackendDefRow{}, &store.ErrNotFound{Kind: "memory_backend_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) MemoryBackendDefListByName(ctx context.Context, name string) ([]store.MemoryBackendDefRow, error) {
	rows, err := s.db.QueryContext(ctx, memoryBackendDefSelect+` WHERE name = ? ORDER BY version DESC`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanMemoryBackendDefRows(rows)
}

func (s *Store) MemoryBackendDefListChildren(ctx context.Context, parentDefID string) ([]store.MemoryBackendDefRow, error) {
	rows, err := s.db.QueryContext(ctx, memoryBackendDefSelect+` WHERE parent_def_id = ? ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanMemoryBackendDefRows(rows)
}

func (s *Store) MemoryBackendDefListNames(ctx context.Context) ([]store.MemoryBackendDefNameSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			d.tenant_id,
			d.name,
			COUNT(*)                  AS version_count,
			MAX(d.version)            AS latest_version,
			MAX(d.created_at)         AS last_updated,
			COALESCE(a.def_id, '')    AS active_def_id
		FROM memory_backend_defs d
		LEFT JOIN memory_backend_def_active a ON a.name = d.name AND a.tenant_id = d.tenant_id
		GROUP BY d.tenant_id, d.name, a.def_id
		ORDER BY d.tenant_id, d.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []store.MemoryBackendDefNameSummary
	for rows.Next() {
		var ns store.MemoryBackendDefNameSummary
		var updatedAt int64
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LatestVersion, &updatedAt, &ns.ActiveDefID); err != nil {
			return nil, err
		}
		ns.LastUpdated = time.Unix(0, updatedAt)
		out = append(out, ns)
	}
	return out, rows.Err()
}

// MemoryBackendDefSetActive UPSERTs the memory_backend_def_active pointer
// for (tenantID, name). RFC N: validates the def belongs to BOTH the named
// backend AND the supplied tenant — a def can only be promoted within its
// own tenant.
func (s *Store) MemoryBackendDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter store.DefPromoter) error {
	var (
		rowName   string
		rowTenant string
	)
	err := s.db.QueryRowContext(ctx, `SELECT name, tenant_id FROM memory_backend_defs WHERE def_id = ?`, defID).Scan(&rowName, &rowTenant)
	if err == sql.ErrNoRows {
		return &store.ErrNotFound{Kind: "memory_backend_def", ID: defID}
	}
	if err != nil {
		return err
	}
	if rowName != name {
		return fmt.Errorf("memory_backend_def_active: def_id %q has name %q, refusing to promote under name %q", defID, rowName, name)
	}
	if rowTenant != tenantID {
		return fmt.Errorf("memory_backend_def_active: def_id %q belongs to tenant %q, refusing to promote under tenant %q", defID, rowTenant, tenantID)
	}
	promoterSubject, promoterClass, err := sqlshared.DefPromoterArgs(promoter)
	if err != nil {
		return fmt.Errorf("memory_backend_def_active: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO memory_backend_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(tenant_id, name) DO UPDATE SET
		    def_id               = excluded.def_id,
		    promoted_at          = excluded.promoted_at,
		    promoted_by_agent_id = excluded.promoted_by_agent_id,
		    promoter_subject     = excluded.promoter_subject,
		    promoter_class       = excluded.promoter_class`,
		tenantID, name, defID, time.Now().UnixNano(), nilIfEmpty(promotedByAgentID), promoterSubject, promoterClass,
	)
	return err
}

func (s *Store) MemoryBackendDefGetActive(ctx context.Context, tenantID, name string) (store.MemoryBackendDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass sql.NullString
	)
	err := s.db.QueryRowContext(ctx, `SELECT def_id, promoter_subject, promoter_class FROM memory_backend_def_active WHERE tenant_id = ? AND name = ?`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if err == sql.ErrNoRows {
		return store.MemoryBackendDefRow{}, &store.ErrNotFound{Kind: "memory_backend_def_active", ID: name}
	}
	if err != nil {
		return store.MemoryBackendDefRow{}, err
	}
	promoter, err := sqlshared.DefPromoterFromColumns(promoterSubject.Valid, promoterSubject.String, promoterClass.Valid, promoterClass.String)
	if err != nil {
		return store.MemoryBackendDefRow{}, fmt.Errorf("memory_backend_def_active %q: %w", name, err)
	}
	row, err := s.MemoryBackendDefGet(ctx, defID)
	if err != nil {
		return row, err
	}
	row.ActivePromoter = &promoter
	return row, nil
}

func (s *Store) MemoryBackendDefSetRetired(ctx context.Context, defID string, retired bool) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE memory_backend_defs SET retired = ? WHERE def_id = ?`,
		boolToInt(retired), defID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return &store.ErrNotFound{Kind: "memory_backend_def", ID: defID}
	}
	return nil
}

const memoryBackendDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	tenant_id
FROM memory_backend_defs`

func (s *Store) scanMemoryBackendDef(row *sql.Row) (store.MemoryBackendDefRow, error) {
	var (
		out        store.MemoryBackendDefRow
		definition string
		createdAt  int64
		retired    int
		bootstrap  int
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&createdAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&retired, &bootstrap,
		&out.TenantID,
	)
	if err != nil {
		return store.MemoryBackendDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	out.CreatedAt = time.Unix(0, createdAt)
	out.Retired = retired != 0
	out.BootstrappedFromStatic = bootstrap != 0
	return out, nil
}

func (s *Store) scanMemoryBackendDefRows(rows *sql.Rows) ([]store.MemoryBackendDefRow, error) {
	var out []store.MemoryBackendDefRow
	for rows.Next() {
		var (
			r          store.MemoryBackendDefRow
			definition string
			createdAt  int64
			retired    int
			bootstrap  int
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&createdAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&retired, &bootstrap,
			&r.TenantID,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		r.CreatedAt = time.Unix(0, createdAt)
		r.Retired = retired != 0
		r.BootstrappedFromStatic = bootstrap != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- DocumentSourceDef substrate ----
//
// Faithful structural mirror of MemoryBackendDef* (which itself mirrors
// WebhookDef* without the sweeper run_state table).

func (s *Store) DocumentSourceDefCreate(ctx context.Context, row store.DocumentSourceDefRow) (store.DocumentSourceDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.DocumentSourceDefRow{}, fmt.Errorf("document_source_def: def_id + name required")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return store.DocumentSourceDefRow{}, err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return store.DocumentSourceDefRow{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if row.ParentDefID != "" {
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM document_source_defs WHERE def_id = ?`, row.ParentDefID).Scan(&n); err != nil {
			return store.DocumentSourceDefRow{}, err
		}
		if n == 0 {
			return store.DocumentSourceDefRow{}, store.ErrDocumentSourceDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := conn.QueryRowContext(ctx,
		`SELECT MAX(version) FROM document_source_defs WHERE tenant_id = ? AND name = ?`, row.TenantID, row.Name,
	).Scan(&maxVer); err != nil {
		return store.DocumentSourceDefRow{}, err
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now()

	if _, err := conn.ExecContext(ctx,
		`INSERT INTO document_source_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, tenant_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.DefID, row.Name, row.Version, nilIfEmpty(row.ParentDefID),
		string(row.Definition), nilIfEmpty(row.Description),
		row.CreatedAt.UnixNano(),
		nilIfEmpty(row.CreatedByAgentID), nilIfEmpty(row.CreatedByRunID),
		boolToInt(row.Retired), boolToInt(row.BootstrappedFromStatic), row.TenantID,
	); err != nil {
		return store.DocumentSourceDefRow{}, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return store.DocumentSourceDefRow{}, err
	}
	committed = true
	return row, nil
}

func (s *Store) DocumentSourceDefGet(ctx context.Context, defID string) (store.DocumentSourceDefRow, error) {
	row, err := s.scanDocumentSourceDef(s.db.QueryRowContext(ctx, documentSourceDefSelect+` WHERE def_id = ?`, defID))
	if err == sql.ErrNoRows {
		return store.DocumentSourceDefRow{}, &store.ErrNotFound{Kind: "document_source_def", ID: defID}
	}
	return row, err
}

func (s *Store) DocumentSourceDefGetByNameVersion(ctx context.Context, name string, version int) (store.DocumentSourceDefRow, error) {
	row, err := s.scanDocumentSourceDef(s.db.QueryRowContext(ctx, documentSourceDefSelect+` WHERE name = ? AND version = ?`, name, version))
	if err == sql.ErrNoRows {
		return store.DocumentSourceDefRow{}, &store.ErrNotFound{Kind: "document_source_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) DocumentSourceDefListByName(ctx context.Context, name string) ([]store.DocumentSourceDefRow, error) {
	rows, err := s.db.QueryContext(ctx, documentSourceDefSelect+` WHERE name = ? ORDER BY version DESC`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanDocumentSourceDefRows(rows)
}

func (s *Store) DocumentSourceDefListChildren(ctx context.Context, parentDefID string) ([]store.DocumentSourceDefRow, error) {
	rows, err := s.db.QueryContext(ctx, documentSourceDefSelect+` WHERE parent_def_id = ? ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanDocumentSourceDefRows(rows)
}

func (s *Store) DocumentSourceDefListNames(ctx context.Context) ([]store.DocumentSourceDefNameSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			d.tenant_id,
			d.name,
			COUNT(*)                  AS version_count,
			MAX(d.version)            AS latest_version,
			MAX(d.created_at)         AS last_updated,
			COALESCE(a.def_id, '')    AS active_def_id
		FROM document_source_defs d
		LEFT JOIN document_source_def_active a ON a.name = d.name AND a.tenant_id = d.tenant_id
		GROUP BY d.tenant_id, d.name, a.def_id
		ORDER BY d.tenant_id, d.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []store.DocumentSourceDefNameSummary
	for rows.Next() {
		var ns store.DocumentSourceDefNameSummary
		var updatedAt int64
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LatestVersion, &updatedAt, &ns.ActiveDefID); err != nil {
			return nil, err
		}
		ns.LastUpdated = time.Unix(0, updatedAt)
		out = append(out, ns)
	}
	return out, rows.Err()
}

// DocumentSourceDefSetActive UPSERTs the document_source_def_active pointer
// for (tenantID, name). RFC N: validates the def belongs to BOTH the named
// source AND the supplied tenant — a def can only be promoted within its
// own tenant.
func (s *Store) DocumentSourceDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter store.DefPromoter) error {
	var (
		rowName   string
		rowTenant string
	)
	err := s.db.QueryRowContext(ctx, `SELECT name, tenant_id FROM document_source_defs WHERE def_id = ?`, defID).Scan(&rowName, &rowTenant)
	if err == sql.ErrNoRows {
		return &store.ErrNotFound{Kind: "document_source_def", ID: defID}
	}
	if err != nil {
		return err
	}
	if rowName != name {
		return fmt.Errorf("document_source_def_active: def_id %q has name %q, refusing to promote under name %q", defID, rowName, name)
	}
	if rowTenant != tenantID {
		return fmt.Errorf("document_source_def_active: def_id %q belongs to tenant %q, refusing to promote under tenant %q", defID, rowTenant, tenantID)
	}
	promoterSubject, promoterClass, err := sqlshared.DefPromoterArgs(promoter)
	if err != nil {
		return fmt.Errorf("document_source_def_active: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO document_source_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(tenant_id, name) DO UPDATE SET
		    def_id               = excluded.def_id,
		    promoted_at          = excluded.promoted_at,
		    promoted_by_agent_id = excluded.promoted_by_agent_id,
		    promoter_subject     = excluded.promoter_subject,
		    promoter_class       = excluded.promoter_class`,
		tenantID, name, defID, time.Now().UnixNano(), nilIfEmpty(promotedByAgentID), promoterSubject, promoterClass,
	)
	return err
}

func (s *Store) DocumentSourceDefGetActive(ctx context.Context, tenantID, name string) (store.DocumentSourceDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass sql.NullString
	)
	err := s.db.QueryRowContext(ctx, `SELECT def_id, promoter_subject, promoter_class FROM document_source_def_active WHERE tenant_id = ? AND name = ?`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if err == sql.ErrNoRows {
		return store.DocumentSourceDefRow{}, &store.ErrNotFound{Kind: "document_source_def_active", ID: name}
	}
	if err != nil {
		return store.DocumentSourceDefRow{}, err
	}
	promoter, err := sqlshared.DefPromoterFromColumns(promoterSubject.Valid, promoterSubject.String, promoterClass.Valid, promoterClass.String)
	if err != nil {
		return store.DocumentSourceDefRow{}, fmt.Errorf("document_source_def_active %q: %w", name, err)
	}
	row, err := s.DocumentSourceDefGet(ctx, defID)
	if err != nil {
		return row, err
	}
	row.ActivePromoter = &promoter
	return row, nil
}

func (s *Store) DocumentSourceDefSetRetired(ctx context.Context, defID string, retired bool) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE document_source_defs SET retired = ? WHERE def_id = ?`,
		boolToInt(retired), defID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return &store.ErrNotFound{Kind: "document_source_def", ID: defID}
	}
	return nil
}

const documentSourceDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	tenant_id
FROM document_source_defs`

func (s *Store) scanDocumentSourceDef(row *sql.Row) (store.DocumentSourceDefRow, error) {
	var (
		out        store.DocumentSourceDefRow
		definition string
		createdAt  int64
		retired    int
		bootstrap  int
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&createdAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&retired, &bootstrap,
		&out.TenantID,
	)
	if err != nil {
		return store.DocumentSourceDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	out.CreatedAt = time.Unix(0, createdAt)
	out.Retired = retired != 0
	out.BootstrappedFromStatic = bootstrap != 0
	return out, nil
}

func (s *Store) scanDocumentSourceDefRows(rows *sql.Rows) ([]store.DocumentSourceDefRow, error) {
	var out []store.DocumentSourceDefRow
	for rows.Next() {
		var (
			r          store.DocumentSourceDefRow
			definition string
			createdAt  int64
			retired    int
			bootstrap  int
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&createdAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&retired, &bootstrap,
			&r.TenantID,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		r.CreatedAt = time.Unix(0, createdAt)
		r.Retired = retired != 0
		r.BootstrappedFromStatic = bootstrap != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- v1.x RFC E ScheduleDef runtime (sweeper-side) ----

func (s *Store) ScheduleRunStateSeed(ctx context.Context, defID string, nextRunAt time.Time) error {
	// INSERT OR IGNORE keeps existing last_* fields when the row is
	// already present (re-promote of the same def doesn't reset its
	// completion history). Caller updates next_run_at separately if
	// needed via Pause/Resume + RecordResult.
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO schedule_run_state (def_id, next_run_at) VALUES (?, ?)
		 ON CONFLICT(def_id) DO UPDATE SET next_run_at = excluded.next_run_at`,
		defID, nextRunAt.UnixNano(),
	)
	return err
}

// scheduleRunStateColumns is every schedule_run_state column, in the order
// scanScheduleRunState reads them.
const scheduleRunStateColumns = `def_id, last_run_at, last_run_id, last_status, last_error, next_run_at, paused_until, fire_count, slot_at, claimed_by, claimed_at, finished_at, catch_up_until, missed_slots`

// scanScheduleRunState reads one row selected as scheduleRunStateColumns.
func scanScheduleRunState(scan func(dest ...any) error) (store.ScheduleRunStateRow, error) {
	var (
		out                    store.ScheduleRunStateRow
		lastRunAt, pausedUntil sql.NullInt64
		slotAt, claimedAt      sql.NullInt64
		finishedAt             sql.NullInt64
		catchUpUntil           sql.NullInt64
		lastRunID, lastStatus  sql.NullString
		lastError, claimedBy   sql.NullString
		nextRunAt              int64
	)
	if err := scan(&out.DefID, &lastRunAt, &lastRunID, &lastStatus, &lastError, &nextRunAt, &pausedUntil, &out.FireCount,
		&slotAt, &claimedBy, &claimedAt, &finishedAt, &catchUpUntil, &out.MissedSlots); err != nil {
		return store.ScheduleRunStateRow{}, err
	}
	nsTime := func(v sql.NullInt64) time.Time {
		if !v.Valid {
			return time.Time{}
		}
		return time.Unix(0, v.Int64)
	}
	out.LastRunAt = nsTime(lastRunAt)
	out.LastRunID = lastRunID.String
	out.LastStatus = lastStatus.String
	out.LastError = lastError.String
	out.NextRunAt = time.Unix(0, nextRunAt)
	out.PausedUntil = nsTime(pausedUntil)
	out.SlotAt = nsTime(slotAt)
	out.ClaimedBy = claimedBy.String
	out.ClaimedAt = nsTime(claimedAt)
	out.FinishedAt = nsTime(finishedAt)
	out.CatchUpUntil = nsTime(catchUpUntil)
	return out, nil
}

func (s *Store) ScheduleRunStateGet(ctx context.Context, defID string) (store.ScheduleRunStateRow, error) {
	out, err := scanScheduleRunState(s.db.QueryRowContext(ctx,
		`SELECT `+scheduleRunStateColumns+` FROM schedule_run_state WHERE def_id = ?`, defID,
	).Scan)
	if err == sql.ErrNoRows {
		return store.ScheduleRunStateRow{}, &store.ErrNotFound{Kind: "schedule_run_state", ID: defID}
	}
	return out, err
}

func (s *Store) ScheduleRunStateClaim(ctx context.Context, in store.ScheduleSlotClaim) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE schedule_run_state SET
			next_run_at = ?, slot_at = ?, claimed_by = ?, claimed_at = ?,
			catch_up_until = ?,
			missed_slots = CASE WHEN ? > 0 THEN ? ELSE missed_slots END
		 WHERE def_id = ? AND next_run_at = ?
		   AND (paused_until IS NULL OR paused_until <= ?)`,
		in.NextRunAt.UnixNano(), in.Slot.UnixNano(), nilIfEmpty(in.ClaimedBy), in.ClaimedAt.UnixNano(),
		nsOrNil(in.CatchUpUntil), in.MissedSlots, in.MissedSlots,
		in.DefID, in.Slot.UnixNano(), in.ClaimedAt.UnixNano(),
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) ScheduleRunStateListDue(ctx context.Context, now time.Time) ([]store.ScheduleDueRow, error) {
	// JOIN: state ⨝ active ⨝ defs. The active-pointer JOIN drops any
	// state row whose def is no longer the active version (the sweeper
	// shouldn't fire stale forks). The retired = 0 filter drops
	// retired-via-flag rows; CASCADE on DELETE handles delete-retired.
	// The paused_until filter drops paused-until-future rows.
	rows, err := s.db.QueryContext(ctx,
		`SELECT srs.def_id, sd.name, sd.definition, srs.next_run_at,
		        sd.tenant_id, sd.bootstrapped_from_static, srs.catch_up_until, sd.created_at
		 FROM schedule_run_state srs
		 JOIN schedule_def_active sda ON sda.def_id = srs.def_id
		 JOIN schedule_defs sd ON sd.def_id = srs.def_id
		 WHERE srs.next_run_at <= ?
		   AND sd.retired = 0
		   AND (srs.paused_until IS NULL OR srs.paused_until <= ?)
		 ORDER BY srs.next_run_at ASC`,
		now.UnixNano(), now.UnixNano(),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.ScheduleDueRow
	for rows.Next() {
		var (
			r            store.ScheduleDueRow
			definition   string
			nextRunAt    int64
			bootstrapped int
			catchUpUntil sql.NullInt64
			createdAt    int64
		)
		if err := rows.Scan(&r.DefID, &r.Name, &definition, &nextRunAt, &r.OwnerTenantID, &bootstrapped, &catchUpUntil, &createdAt); err != nil {
			return nil, err
		}
		if catchUpUntil.Valid {
			r.CatchUpUntil = time.Unix(0, catchUpUntil.Int64)
		}
		r.Definition = json.RawMessage(definition)
		r.NextRunAt = time.Unix(0, nextRunAt)
		r.CreatedAt = time.Unix(0, createdAt)
		r.BootstrappedFromStatic = bootstrapped != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) ScheduleRunStateRecordResult(ctx context.Context, in store.ScheduleRunResult) error {
	// fire_count += 1 only on a real fire (CountAsFire); the disabled-skip
	// advance passes false so a disabled schedule keeps its max_fires budget.
	fireInc := 0
	if in.CountAsFire {
		fireInc = 1
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE schedule_run_state SET
			last_run_at = ?,
			last_run_id = ?,
			last_status = ?,
			last_error = ?,
			fire_count = fire_count + ?
		 WHERE def_id = ?`,
		in.LastRunAt.UnixNano(), in.LastRunID, in.LastStatus, in.LastError,
		fireInc, in.DefID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return &store.ErrNotFound{Kind: "schedule_run_state", ID: in.DefID}
	}
	return nil
}

func (s *Store) ScheduleActiveRunStart(ctx context.Context, in store.ScheduleActiveRun) error {
	if in.DefID == "" || in.RunID == "" {
		return fmt.Errorf("schedule active run start: def_id and run_id required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schedule_active_runs (run_id, def_id, slot_at, catch_up, started_at, claimed_by)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		in.RunID, in.DefID, in.SlotAt.UnixNano(), boolToInt(in.CatchUp), in.StartedAt.UnixNano(), nilIfEmpty(in.ClaimedBy),
	); err != nil {
		return fmt.Errorf("schedule active run start: insert: %w", err)
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE schedule_run_state SET
			last_status = 'running', last_run_id = ?, last_run_at = ?, last_error = NULL,
			fire_count = fire_count + 1
		 WHERE def_id = ?`,
		in.RunID, in.StartedAt.UnixNano(), in.DefID,
	)
	if err != nil {
		return fmt.Errorf("schedule active run start: state: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return &store.ErrNotFound{Kind: "schedule_run_state", ID: in.DefID}
	}
	return tx.Commit()
}

func (s *Store) ScheduleActiveRunFinish(ctx context.Context, in store.ScheduleRunFinish) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM schedule_active_runs WHERE run_id = ?`, in.RunID)
	if err != nil {
		return false, fmt.Errorf("schedule active run finish: delete: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// Someone else finished it.
		return false, nil
	}
	// The def's state row may be gone (the def was deleted while its run
	// ran); the run is still finished.
	if _, err := tx.ExecContext(ctx,
		`UPDATE schedule_run_state SET
			last_status = ?, last_error = ?, last_run_id = ?, finished_at = ?
		 WHERE def_id = ?`,
		in.Status, nilIfEmpty(in.Error), in.RunID, in.FinishedAt.UnixNano(), in.DefID,
	); err != nil {
		return false, fmt.Errorf("schedule active run finish: state: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// scheduleActiveRunColumns is every schedule_active_runs column, in the order
// scanScheduleActiveRun reads them.
const scheduleActiveRunColumns = `a.def_id, a.run_id, a.slot_at, a.catch_up, a.started_at, a.claimed_by`

func scanScheduleActiveRun(scan func(dest ...any) error, extra ...any) (store.ScheduleActiveRun, error) {
	var (
		out             store.ScheduleActiveRun
		slotAt, started int64
		catchUp         int
		by              sql.NullString
	)
	dest := append([]any{&out.DefID, &out.RunID, &slotAt, &catchUp, &started, &by}, extra...)
	if err := scan(dest...); err != nil {
		return store.ScheduleActiveRun{}, err
	}
	out.SlotAt = time.Unix(0, slotAt)
	out.CatchUp = catchUp != 0
	out.StartedAt = time.Unix(0, started)
	out.ClaimedBy = by.String
	return out, nil
}

func (s *Store) ScheduleActiveRunsList(ctx context.Context, defID string) ([]store.ScheduleActiveRun, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+scheduleActiveRunColumns+` FROM schedule_active_runs a
		 WHERE a.def_id = ? ORDER BY a.started_at ASC, a.run_id ASC`, defID)
	if err != nil {
		return nil, fmt.Errorf("schedule active runs list: %w", err)
	}
	defer rows.Close()
	var out []store.ScheduleActiveRun
	for rows.Next() {
		r, err := scanScheduleActiveRun(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("scan schedule_active_runs: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) ScheduleActiveRunsListEnded(ctx context.Context, limit int) ([]store.ScheduleActiveRunEnded, error) {
	if limit <= 0 {
		limit = 100
	}
	args := append(store.TerminalRunStatusArgs(), limit)
	// #nosec G202 -- scheduleActiveRunColumns is a constant column list and the IN list is "?" placeholders
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+scheduleActiveRunColumns+`, r.id IS NOT NULL, COALESCE(r.status, ''), COALESCE(r.error, ''), COALESCE(r.agent_id, '')
		 FROM schedule_active_runs a LEFT JOIN runs r ON r.id = a.run_id
		 WHERE r.id IS NULL OR r.status IN (`+sqlitePlaceholders(len(store.TerminalRunStatuses))+`)
		 ORDER BY a.started_at ASC, a.run_id ASC
		 LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("schedule active runs list ended: %w", err)
	}
	defer rows.Close()
	var out []store.ScheduleActiveRunEnded
	for rows.Next() {
		var (
			e      store.ScheduleActiveRunEnded
			found  int
			status string
		)
		r, err := scanScheduleActiveRun(rows.Scan, &found, &status, &e.RunError, &e.AgentID)
		if err != nil {
			return nil, fmt.Errorf("scan schedule_active_runs ended: %w", err)
		}
		e.ScheduleActiveRun = r
		e.RunFound = found != 0
		e.RunStatus = store.RunStatus(status)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) ScheduleRunStatePause(ctx context.Context, defID string, until time.Time) error {
	var arg any = nil
	if !until.IsZero() {
		arg = until.UnixNano()
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE schedule_run_state SET paused_until = ? WHERE def_id = ?`,
		arg, defID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return &store.ErrNotFound{Kind: "schedule_run_state", ID: defID}
	}
	return nil
}

// ScheduleRunStateSeedWithFireCount seeds a def's run state with a fire
// count already spent. See the interface for why it exists.
func (s *Store) ScheduleRunStateSeedWithFireCount(ctx context.Context, defID string, nextRunAt time.Time, fireCount int) error {
	if fireCount < 0 {
		return fmt.Errorf("schedule_run_state seed: negative fire_count %d", fireCount)
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO schedule_run_state (def_id, next_run_at, fire_count) VALUES (?, ?, ?)
		 ON CONFLICT(def_id) DO UPDATE SET
		     next_run_at = excluded.next_run_at,
		     fire_count  = MAX(schedule_run_state.fire_count, excluded.fire_count)`,
		defID, nextRunAt.UnixNano(), fireCount,
	)
	return err
}

// ---- snapshot: schedule_defs, schedule_def_active, schedule_run_state ----

// SnapshotReadScheduleDefs returns every tenant's schedule defs in lineage
// order (tenant_id, name, version).
func (s *Store) SnapshotReadScheduleDefs(ctx context.Context) ([]store.ScheduleDefRow, error) {
	rows, err := s.db.QueryContext(ctx, scheduleDefSelect+` ORDER BY tenant_id ASC, name ASC, version ASC`)
	if err != nil {
		return nil, fmt.Errorf("snapshot read schedule_defs: %w", err)
	}
	defer rows.Close()
	return s.scanScheduleDefRows(rows)
}

// SnapshotReadScheduleDefActive returns every active pointer.
func (s *Store) SnapshotReadScheduleDefActive(ctx context.Context) ([]store.ScheduleDefActiveEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name, def_id, promoted_at, promoted_by_agent_id, tenant_id,
		        promoter_subject, promoter_class
		 FROM schedule_def_active
		 ORDER BY tenant_id ASC, name ASC`)
	if err != nil {
		return nil, fmt.Errorf("snapshot read schedule_def_active: %w", err)
	}
	defer rows.Close()
	var out []store.ScheduleDefActiveEntry
	for rows.Next() {
		var (
			e          store.ScheduleDefActiveEntry
			promotedNs int64
			promoter   sql.NullString
			pSubject   sql.NullString
			pClass     sql.NullString
		)
		if err := rows.Scan(&e.Name, &e.DefID, &promotedNs, &promoter, &e.TenantID, &pSubject, &pClass); err != nil {
			return nil, fmt.Errorf("scan schedule_def_active: %w", err)
		}
		e.PromotedAt = time.Unix(0, promotedNs)
		e.PromotedByAgentID = promoter.String
		if e.Promoter, err = sqlshared.DefPromoterFromColumns(pSubject.Valid, pSubject.String, pClass.Valid, pClass.String); err != nil {
			return nil, fmt.Errorf("schedule_def_active %q: %w", e.Name, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotReadScheduleRunState returns every run-state row.
func (s *Store) SnapshotReadScheduleRunState(ctx context.Context) ([]store.ScheduleRunStateRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+scheduleRunStateColumns+` FROM schedule_run_state ORDER BY def_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("snapshot read schedule_run_state: %w", err)
	}
	defer rows.Close()
	var out []store.ScheduleRunStateRow
	for rows.Next() {
		r, err := scanScheduleRunState(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("scan schedule_run_state: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SnapshotRestoreScheduleDef inserts one def keeping every column. The
// conflict target is def_id ONLY — unlike the INSERT OR IGNORE the older def
// sections use — so a different live row on (tenant_id, name, version), such
// as the target's own yaml bootstrap, surfaces as an error the restore turns
// into a warning instead of disappearing into "already here".
func (s *Store) SnapshotRestoreScheduleDef(ctx context.Context, r store.ScheduleDefRow) (bool, error) {
	if r.DefID == "" || r.Name == "" {
		return false, fmt.Errorf("snapshot restore schedule_def: def_id and name required")
	}
	createdNs := r.CreatedAt.UnixNano()
	if r.CreatedAt.IsZero() {
		createdNs = time.Now().UnixNano()
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO schedule_defs(
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, tenant_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(def_id) DO NOTHING`,
		r.DefID, r.Name, r.Version, nilIfEmpty(r.ParentDefID),
		string(r.Definition), nilIfEmpty(r.Description),
		createdNs, nilIfEmpty(r.CreatedByAgentID), nilIfEmpty(r.CreatedByRunID),
		boolToInt(r.Retired), boolToInt(r.BootstrappedFromStatic), r.TenantID,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore schedule_def: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotRestoreScheduleDefActive inserts one active pointer; a live pointer
// on (tenant_id, name) stands.
func (s *Store) SnapshotRestoreScheduleDefActive(ctx context.Context, e store.ScheduleDefActiveEntry) (bool, error) {
	if e.Name == "" || e.DefID == "" {
		return false, fmt.Errorf("snapshot restore schedule_def_active: name and def_id required")
	}
	promotedNs := e.PromotedAt.UnixNano()
	if e.PromotedAt.IsZero() {
		promotedNs = time.Now().UnixNano()
	}
	pSubject, pClass, err := sqlshared.DefPromoterArgs(e.Promoter)
	if err != nil {
		return false, fmt.Errorf("snapshot restore schedule_def_active: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO schedule_def_active(tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class) VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(tenant_id, name) DO NOTHING`,
		e.TenantID, e.Name, e.DefID, promotedNs, nilIfEmpty(e.PromotedByAgentID), pSubject, pClass,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore schedule_def_active: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotReadScheduleActiveRuns returns every tracked scheduled run.
func (s *Store) SnapshotReadScheduleActiveRuns(ctx context.Context) ([]store.ScheduleActiveRun, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+scheduleActiveRunColumns+` FROM schedule_active_runs a ORDER BY a.def_id ASC, a.started_at ASC, a.run_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("snapshot read schedule_active_runs: %w", err)
	}
	defer rows.Close()
	var out []store.ScheduleActiveRun
	for rows.Next() {
		r, err := scanScheduleActiveRun(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("scan schedule_active_runs: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SnapshotRestoreScheduleActiveRun inserts one tracked run; a live row on
// run_id stands.
func (s *Store) SnapshotRestoreScheduleActiveRun(ctx context.Context, r store.ScheduleActiveRun) (bool, error) {
	if r.DefID == "" || r.RunID == "" {
		return false, fmt.Errorf("snapshot restore schedule_active_runs: def_id and run_id required")
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO schedule_active_runs (run_id, def_id, slot_at, catch_up, started_at, claimed_by)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(run_id) DO NOTHING`,
		r.RunID, r.DefID, r.SlotAt.UnixNano(), boolToInt(r.CatchUp), r.StartedAt.UnixNano(), nilIfEmpty(r.ClaimedBy),
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore schedule_active_runs: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SnapshotRestoreScheduleRunState inserts one run-state row, every column; a
// live row on def_id stands.
func (s *Store) SnapshotRestoreScheduleRunState(ctx context.Context, r store.ScheduleRunStateRow) (bool, error) {
	if r.DefID == "" {
		return false, fmt.Errorf("snapshot restore schedule_run_state: def_id required")
	}
	if r.FireCount < 0 {
		return false, fmt.Errorf("snapshot restore schedule_run_state: negative fire_count %d", r.FireCount)
	}
	ns := func(t time.Time) any {
		if t.IsZero() {
			return nil
		}
		return t.UnixNano()
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO schedule_run_state(`+scheduleRunStateColumns+`)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(def_id) DO NOTHING`,
		r.DefID, ns(r.LastRunAt), nilIfEmpty(r.LastRunID), nilIfEmpty(r.LastStatus), nilIfEmpty(r.LastError),
		r.NextRunAt.UnixNano(), ns(r.PausedUntil), r.FireCount,
		ns(r.SlotAt), nilIfEmpty(r.ClaimedBy), ns(r.ClaimedAt), ns(r.FinishedAt),
		ns(r.CatchUpUntil), r.MissedSlots,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore schedule_run_state: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ---- Evaluation (pure-insert, no concurrency lock) ----

// EvaluationSubmit inserts one evaluation row. CreatedAt set by store.
func (s *Store) EvaluationSubmit(ctx context.Context, row store.EvaluationRow) (store.EvaluationRow, error) {
	if row.EvalID == "" || row.RunID == "" || row.EmitterRole == "" {
		return store.EvaluationRow{}, fmt.Errorf("evaluation: eval_id, run_id, emitter_role required")
	}
	row.CreatedAt = time.Now()
	var dimsJSON, judgementJSON sql.NullString
	if len(row.Dimensions) > 0 {
		b, err := json.Marshal(row.Dimensions)
		if err != nil {
			return store.EvaluationRow{}, fmt.Errorf("evaluation: marshal dimensions: %w", err)
		}
		dimsJSON = sql.NullString{String: string(b), Valid: true}
	}
	if len(row.Judgement) > 0 {
		judgementJSON = sql.NullString{String: string(row.Judgement), Valid: true}
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO evaluations (
			eval_id, run_id, def_id, score, dimensions, judgement, rationale,
			emitter_role, emitter_agent_id, emitter_run_id, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.EvalID, row.RunID, nilIfEmpty(row.DefID), row.Score,
		dimsJSON, judgementJSON, nilIfEmpty(row.Rationale),
		row.EmitterRole, nilIfEmpty(row.EmitterAgentID), nilIfEmpty(row.EmitterRunID),
		row.CreatedAt.UnixNano(),
	)
	if err != nil {
		return store.EvaluationRow{}, err
	}
	return row, nil
}

// EvaluationGet returns one row by eval_id.
func (s *Store) EvaluationGet(ctx context.Context, evalID string) (store.EvaluationRow, error) {
	row, err := s.scanEvaluation(s.db.QueryRowContext(ctx, evaluationSelect+` WHERE eval_id = ?`, evalID))
	if err == sql.ErrNoRows {
		return store.EvaluationRow{}, &store.ErrNotFound{Kind: "evaluation", ID: evalID}
	}
	return row, err
}

// EvaluationListForRun returns evals targeting one run.
func (s *Store) EvaluationListForRun(ctx context.Context, runID string, limit int) ([]store.EvaluationRow, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, evaluationSelect+` WHERE run_id = ? ORDER BY created_at DESC LIMIT ?`, runID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanEvaluationRows(rows)
}

// EvaluationListForDef returns evals targeting one def.
func (s *Store) EvaluationListForDef(ctx context.Context, defID string, limit int, tenant store.EvaluationTenantFilter) ([]store.EvaluationRow, error) {
	if limit <= 0 {
		limit = 100
	}
	q := evaluationSelect + ` WHERE def_id = ?`
	args := []any{defID}
	if tenant.Confined {
		q += evaluationRunTenantClause
		args = append(args, tenant.TenantID)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY created_at DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanEvaluationRows(rows)
}

// EvaluationAggregate computes the score+dimension+by-role aggregates
// for a def_id. When opts.IncludeLineage is true, walks parent_def_id
// chain depth-first and includes ancestors.
func (s *Store) EvaluationAggregate(ctx context.Context, defID string, opts store.AggregateOpts) (store.AggregateResult, error) {
	defIDs := []string{defID}
	if opts.IncludeLineage {
		ancestors, err := s.walkAncestors(ctx, defID)
		if err != nil {
			return store.AggregateResult{}, err
		}
		defIDs = append(defIDs, ancestors...)
	}

	// Build the IN list. Limit defensively at 1000 ancestors so a
	// pathological lineage can't blow query parser limits — the
	// aggregator caller is responsible for not building megacycles.
	if len(defIDs) > 1000 {
		defIDs = defIDs[:1000]
	}
	placeholders := make([]string, len(defIDs))
	args := make([]any, len(defIDs))
	for i, id := range defIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	q := evaluationSelect + ` WHERE def_id IN (` + strings.Join(placeholders, ",") + `)`
	if opts.Tenant.Confined {
		q += evaluationRunTenantClause
		args = append(args, opts.Tenant.TenantID)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY created_at ASC`, args...)
	if err != nil {
		return store.AggregateResult{}, err
	}
	defer rows.Close()
	evals, err := s.scanEvaluationRows(rows)
	if err != nil {
		return store.AggregateResult{}, err
	}
	return computeAggregate(defID, evals, opts.IncludeLineage), nil
}

// walkAncestors returns the parent_def_id chain for defID (NOT
// including defID itself). Depth-first, bounded at 100 hops to
// protect against the (impossible-by-construction-but-let's-be-safe)
// case of a cycle. Empty when defID has no parent.
func (s *Store) walkAncestors(ctx context.Context, defID string) ([]string, error) {
	var ancestors []string
	seen := map[string]bool{defID: true}
	cur := defID
	for i := 0; i < 100; i++ {
		var parent sql.NullString
		err := s.db.QueryRowContext(ctx, `SELECT parent_def_id FROM agent_defs WHERE def_id = ?`, cur).Scan(&parent)
		if err == sql.ErrNoRows || !parent.Valid || parent.String == "" {
			return ancestors, nil
		}
		if err != nil {
			return nil, err
		}
		if seen[parent.String] {
			return ancestors, nil // cycle guard
		}
		seen[parent.String] = true
		ancestors = append(ancestors, parent.String)
		cur = parent.String
	}
	return ancestors, nil
}

// evaluationRunTenantClause keeps an evaluation only when its run is in the
// tenant bound to the trailing parameter (see store.EvaluationTenantFilter).
// A pre-tenant run row has NULL tenant_id, which is the "" tenant.
const evaluationRunTenantClause = ` AND EXISTS (SELECT 1 FROM runs r WHERE r.id = evaluations.run_id AND COALESCE(r.tenant_id, '') = ?)`

const evaluationSelect = `SELECT
	eval_id, run_id,
	COALESCE(def_id, ''),
	score,
	COALESCE(dimensions, ''),
	COALESCE(judgement, ''),
	COALESCE(rationale, ''),
	emitter_role,
	COALESCE(emitter_agent_id, ''),
	COALESCE(emitter_run_id, ''),
	created_at
FROM evaluations`

func (s *Store) scanEvaluation(row *sql.Row) (store.EvaluationRow, error) {
	var (
		out                   store.EvaluationRow
		dimensions, judgement string
		createdAt             int64
	)
	if err := row.Scan(
		&out.EvalID, &out.RunID, &out.DefID, &out.Score,
		&dimensions, &judgement, &out.Rationale,
		&out.EmitterRole, &out.EmitterAgentID, &out.EmitterRunID,
		&createdAt,
	); err != nil {
		return store.EvaluationRow{}, err
	}
	if dimensions != "" {
		if err := json.Unmarshal([]byte(dimensions), &out.Dimensions); err != nil {
			// Malformed dimensions JSON (e.g. a hand-edited row) — log + leave
			// Dimensions nil rather than silently dropping the parse error.
			slog.Warn("evaluations: dimensions JSON parse failed, skipping", "eval_id", out.EvalID, "err", err)
		}
	}
	if judgement != "" {
		out.Judgement = json.RawMessage(judgement)
	}
	out.CreatedAt = time.Unix(0, createdAt)
	return out, nil
}

func (s *Store) scanEvaluationRows(rows *sql.Rows) ([]store.EvaluationRow, error) {
	var out []store.EvaluationRow
	for rows.Next() {
		var (
			r                     store.EvaluationRow
			dimensions, judgement string
			createdAt             int64
		)
		if err := rows.Scan(
			&r.EvalID, &r.RunID, &r.DefID, &r.Score,
			&dimensions, &judgement, &r.Rationale,
			&r.EmitterRole, &r.EmitterAgentID, &r.EmitterRunID,
			&createdAt,
		); err != nil {
			return nil, err
		}
		if dimensions != "" {
			if err := json.Unmarshal([]byte(dimensions), &r.Dimensions); err != nil {
				slog.Warn("evaluations: dimensions JSON parse failed, skipping", "eval_id", r.EvalID, "err", err)
			}
		}
		if judgement != "" {
			r.Judgement = json.RawMessage(judgement)
		}
		r.CreatedAt = time.Unix(0, createdAt)
		out = append(out, r)
	}
	return out, rows.Err()
}

// computeAggregate is the pure-Go aggregation kernel — shared by
// sqlite + postgres adapters. Given a flat list of evaluations,
// produce summary stats. Empty input → zero-valued AggregateResult
// with Count=0 (well-defined "no evaluations yet").
func computeAggregate(defID string, evals []store.EvaluationRow, lineageIncluded bool) store.AggregateResult {
	out := store.AggregateResult{
		DefID:           defID,
		Count:           len(evals),
		LineageIncluded: lineageIncluded,
	}
	if len(evals) == 0 {
		return out
	}

	scores := make([]float64, len(evals))
	dimAcc := map[string][]float64{}
	roleAcc := map[string][]float64{}
	for i, e := range evals {
		scores[i] = e.Score
		for k, v := range e.Dimensions {
			dimAcc[k] = append(dimAcc[k], v)
		}
		roleAcc[e.EmitterRole] = append(roleAcc[e.EmitterRole], e.Score)
	}
	out.Score = statsOf(scores)
	out.Score.Latest = evals[len(evals)-1].Score // evals is ASC by created_at

	if len(dimAcc) > 0 {
		out.Dimensions = make(map[string]store.ScoreStats, len(dimAcc))
		for k, v := range dimAcc {
			out.Dimensions[k] = statsOf(v)
		}
	}
	if len(roleAcc) > 0 {
		out.ByEmitterRole = make(map[string]store.ScoreStats, len(roleAcc))
		for k, v := range roleAcc {
			out.ByEmitterRole[k] = statsOf(v)
		}
	}
	return out
}

// statsOf computes Mean/Median/Min/Max/Count for a non-empty slice.
// Latest is set here as vals[len-1]: callers MUST append in
// created_at ASC order so the last element is the newest. For the
// top-level Score axis the caller currently overwrites Latest after
// returning (the input slice for that axis is built differently); for
// the Dimensions and ByEmitterRole axes the value set here stands.
func statsOf(vals []float64) store.ScoreStats {
	if len(vals) == 0 {
		return store.ScoreStats{}
	}
	out := store.ScoreStats{Count: len(vals), Min: vals[0], Max: vals[0]}
	sum := 0.0
	for _, v := range vals {
		sum += v
		if v < out.Min {
			out.Min = v
		}
		if v > out.Max {
			out.Max = v
		}
	}
	out.Mean = sum / float64(len(vals))
	out.Latest = vals[len(vals)-1] // overwritten by caller for the top-level Score; ok for dim/role

	// Median — sort a copy to avoid mutating caller's slice.
	sorted := make([]float64, len(vals))
	copy(sorted, vals)
	sort.Float64s(sorted)
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		out.Median = sorted[mid]
	} else {
		out.Median = (sorted[mid-1] + sorted[mid]) / 2
	}
	return out
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// escapeLikePrefix escapes the LIKE wildcards in `prefix` so an agent
// passing "events_2026" doesn't get treated as "events" + any-char +
// "2026". The ESCAPE clause in the LIKE statement uses backslash.
func escapeLikePrefix(prefix string) string {
	if prefix == "" {
		return ""
	}
	r := strings.NewReplacer(
		`\`, `\\`,
		`%`, `\%`,
		`_`, `\_`,
	)
	return r.Replace(prefix)
}

// nilIfEmpty returns nil when s is empty so the SQL driver writes NULL
// rather than an empty string. Callers should prefer NULL for "no
// value" so that COUNT(column) and IS NULL queries behave correctly.
func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// nilIfEmptyRaw is nilIfEmpty for a JSON record: NULL rather than an empty
// string for an absent one, so "no record" and "a record that says nothing"
// stay distinguishable on read.
func nilIfEmptyRaw(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}

// nullableInt64 returns nil when p is nil so the SQL driver writes NULL — for
// a genuinely-unset tier, distinct from a zero limit (RFC AW token budgets).
func nullableInt64(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// ---- v0.8.x Process-resource metrics sampler ----

// MetricsWriteSample inserts one process_samples row. Nullable
// system_* fields are stored as NULL when their pointer is nil.
func (s *Store) MetricsWriteSample(ctx context.Context, sample store.ProcessSample) error {
	var (
		sysCPU, sysMemUsed, sysMemAvail sql.NullInt64
	)
	if sample.SystemCPUPctX100 != nil {
		sysCPU = sql.NullInt64{Valid: true, Int64: int64(*sample.SystemCPUPctX100)}
	}
	if sample.SystemMemUsedMB != nil {
		sysMemUsed = sql.NullInt64{Valid: true, Int64: int64(*sample.SystemMemUsedMB)}
	}
	if sample.SystemMemAvailableMB != nil {
		sysMemAvail = sql.NullInt64{Valid: true, Int64: int64(*sample.SystemMemAvailableMB)}
	}
	var replicaID sql.NullString
	if sample.ReplicaID != "" {
		replicaID = sql.NullString{Valid: true, String: sample.ReplicaID}
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO process_samples(
		sample_id, replica_id, sampled_at, active_runs, queued_runs,
		loomcycle_rss_bytes, loomcycle_heap_alloc_bytes, loomcycle_heap_inuse_bytes,
		loomcycle_num_goroutines, loomcycle_cpu_pct_x100,
		system_cpu_pct_x100, system_mem_used_mb, system_mem_available_mb
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		sample.SampleID, replicaID, sample.SampledAt.UnixNano(), sample.ActiveRuns, sample.QueuedRuns,
		sample.LoomcycleRSSBytes, sample.LoomcycleHeapAlloc, sample.LoomcycleHeapInuse,
		sample.LoomcycleGoroutines, sample.LoomcycleCPUPctX100,
		sysCPU, sysMemUsed, sysMemAvail,
	)
	if err != nil {
		return fmt.Errorf("metrics: write sample: %w", err)
	}
	return nil
}

// MetricsSampleWindow returns samples in [since, until] ordered by
// sampled_at ASC then sample_id ASC. Cursor is the sample_id of the
// last row from the previous page (empty = from start). limit ≤ 0
// → 200, capped at 1000.
func (s *Store) MetricsSampleWindow(ctx context.Context, since, until time.Time, limit int, cursor string) ([]store.ProcessSample, string, error) {
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	// Use sampled_at as the primary order key; sample_id as
	// tie-breaker. Cursor is just the last seen sample_id since
	// MintSampleID encodes sampled_at in its prefix — strictly
	// monotonic per ns.
	args := []any{since.UnixNano(), until.UnixNano()}
	q := `SELECT sample_id, replica_id, sampled_at, active_runs, queued_runs,
	             loomcycle_rss_bytes, loomcycle_heap_alloc_bytes, loomcycle_heap_inuse_bytes,
	             loomcycle_num_goroutines, loomcycle_cpu_pct_x100,
	             system_cpu_pct_x100, system_mem_used_mb, system_mem_available_mb
	      FROM process_samples
	      WHERE sampled_at BETWEEN ? AND ?`
	if cursor != "" {
		q += ` AND sample_id > ?`
		args = append(args, cursor)
	}
	q += ` ORDER BY sampled_at ASC, sample_id ASC LIMIT ?`
	args = append(args, limit+1) // fetch one extra to detect next page
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", fmt.Errorf("metrics: query window: %w", err)
	}
	defer rows.Close()
	out := make([]store.ProcessSample, 0, limit)
	for rows.Next() {
		var (
			rec                          store.ProcessSample
			replicaID                    sql.NullString
			sampledAtNs                  int64
			sysCPU, sysMemU, sysMemAvail sql.NullInt64
		)
		if err := rows.Scan(
			&rec.SampleID, &replicaID, &sampledAtNs, &rec.ActiveRuns, &rec.QueuedRuns,
			&rec.LoomcycleRSSBytes, &rec.LoomcycleHeapAlloc, &rec.LoomcycleHeapInuse,
			&rec.LoomcycleGoroutines, &rec.LoomcycleCPUPctX100,
			&sysCPU, &sysMemU, &sysMemAvail,
		); err != nil {
			return nil, "", fmt.Errorf("metrics: scan sample: %w", err)
		}
		if replicaID.Valid {
			rec.ReplicaID = replicaID.String
		}
		rec.SampledAt = time.Unix(0, sampledAtNs).UTC()
		if sysCPU.Valid {
			v := int(sysCPU.Int64)
			rec.SystemCPUPctX100 = &v
		}
		if sysMemU.Valid {
			v := int(sysMemU.Int64)
			rec.SystemMemUsedMB = &v
		}
		if sysMemAvail.Valid {
			v := int(sysMemAvail.Int64)
			rec.SystemMemAvailableMB = &v
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("metrics: iterate samples: %w", err)
	}
	nextCursor := ""
	if len(out) > limit {
		// We fetched limit+1; the (limit+1)-th row is the marker
		// for "more available." Truncate and return its predecessor
		// as the cursor.
		out = out[:limit]
		nextCursor = out[len(out)-1].SampleID
	}
	return out, nextCursor, nil
}

// MetricsRunSummary aggregates process_samples whose sampled_at
// overlaps the run's [started_at, COALESCE(completed_at, now)]
// window. Returns *ErrNotFound when the run row doesn't exist.
func (s *Store) MetricsRunSummary(ctx context.Context, runID string) (store.MetricsRunWindow, error) {
	var (
		startedAtNs   int64
		completedAtNs sql.NullInt64
	)
	row := s.db.QueryRowContext(ctx, `SELECT started_at, completed_at FROM runs WHERE id = ?`, runID)
	if err := row.Scan(&startedAtNs, &completedAtNs); err != nil {
		if err == sql.ErrNoRows {
			return store.MetricsRunWindow{}, &store.ErrNotFound{Kind: "run", ID: runID}
		}
		return store.MetricsRunWindow{}, fmt.Errorf("metrics: read run %s: %w", runID, err)
	}
	upper := time.Now().UnixNano()
	if completedAtNs.Valid {
		upper = completedAtNs.Int64
	}
	var (
		sampleCount   int
		peakRSS       sql.NullInt64
		meanRSS       sql.NullFloat64
		maxCPUPctX100 sql.NullInt64
	)
	row = s.db.QueryRowContext(ctx, `SELECT
		COUNT(*),
		MAX(loomcycle_rss_bytes),
		AVG(loomcycle_rss_bytes),
		MAX(loomcycle_cpu_pct_x100)
	FROM process_samples
	WHERE sampled_at BETWEEN ? AND ?`, startedAtNs, upper)
	if err := row.Scan(&sampleCount, &peakRSS, &meanRSS, &maxCPUPctX100); err != nil {
		return store.MetricsRunWindow{}, fmt.Errorf("metrics: aggregate run %s: %w", runID, err)
	}
	out := store.MetricsRunWindow{
		RunID:       runID,
		StartedAt:   time.Unix(0, startedAtNs).UTC(),
		SampleCount: sampleCount,
	}
	if completedAtNs.Valid {
		out.CompletedAt = time.Unix(0, completedAtNs.Int64).UTC()
	}
	if peakRSS.Valid {
		out.PeakRSSBytes = peakRSS.Int64
	}
	if meanRSS.Valid {
		out.MeanRSSBytes = int64(meanRSS.Float64)
	}
	if maxCPUPctX100.Valid {
		out.MaxCPUPctX100 = int(maxCPUPctX100.Int64)
	}
	return out, nil
}

// MetricsSweep deletes samples with sampled_at < cutoff. Returns
// the count deleted.
func (s *Store) MetricsSweep(ctx context.Context, cutoff time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM process_samples WHERE sampled_at < ?`, cutoff.UnixNano())
	if err != nil {
		return 0, fmt.Errorf("metrics: sweep: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// --- a team's own webhooks, armed by running walks ---

// TeamWebhookArmPut upserts each lease and drops the lapsed ones of each team
// named; see the store.Store contract.
func (s *Store) TeamWebhookArmPut(ctx context.Context, rows []store.TeamWebhookArm) error {
	if len(rows) == 0 {
		return nil
	}
	for _, r := range rows {
		if r.Team == "" || r.Name == "" || r.WalkRunID == "" || r.DefID == "" || r.ArmedAt.IsZero() || r.ExpiresAt.IsZero() {
			return fmt.Errorf("team webhook arm: team, name, walk_run_id, def_id, armed_at and expires_at are required")
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("team webhook arm begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM team_webhook_arms WHERE tenant_id = ? AND team = ? AND expires_at <= ?`,
			r.TenantID, r.Team, r.ArmedAt.UnixNano()); err != nil {
			return fmt.Errorf("team webhook arm sweep: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO team_webhook_arms (tenant_id, team, name, walk_run_id, def_id, user_id, armed_at, expires_at)
			 VALUES (?,?,?,?,?,?,?,?)
			 ON CONFLICT(tenant_id, team, name, walk_run_id) DO UPDATE SET
			   def_id = excluded.def_id, user_id = excluded.user_id,
			   armed_at = excluded.armed_at, expires_at = excluded.expires_at`,
			r.TenantID, r.Team, r.Name, r.WalkRunID, r.DefID, r.UserID,
			r.ArmedAt.UnixNano(), r.ExpiresAt.UnixNano()); err != nil {
			return fmt.Errorf("team webhook arm: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("team webhook arm commit: %w", err)
	}
	return nil
}

// TeamWebhookArmDelete removes one walk's leases for a team.
func (s *Store) TeamWebhookArmDelete(ctx context.Context, tenantID, team, walkRunID string) error {
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM team_webhook_arms WHERE tenant_id = ? AND team = ? AND walk_run_id = ?`,
		tenantID, team, walkRunID); err != nil {
		return fmt.Errorf("team webhook disarm: %w", err)
	}
	return nil
}

// TeamWebhookArmLive returns the earliest-armed live lease for one webhook.
func (s *Store) TeamWebhookArmLive(ctx context.Context, tenantID, team, name string, now time.Time) (store.TeamWebhookArm, bool, error) {
	r := store.TeamWebhookArm{TenantID: tenantID, Team: team, Name: name}
	var armed, expires int64
	err := s.db.QueryRowContext(ctx,
		`SELECT a.walk_run_id, a.def_id, a.user_id, a.armed_at, a.expires_at
		 FROM team_webhook_arms a JOIN runs r ON r.id = a.walk_run_id
		 WHERE a.tenant_id = ? AND a.team = ? AND a.name = ? AND a.expires_at > ? AND r.status = 'running'
		 ORDER BY a.armed_at, a.walk_run_id LIMIT 1`,
		tenantID, team, name, now.UnixNano()).Scan(&r.WalkRunID, &r.DefID, &r.UserID, &armed, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return store.TeamWebhookArm{}, false, nil
	}
	if err != nil {
		return store.TeamWebhookArm{}, false, fmt.Errorf("team webhook lookup: %w", err)
	}
	r.ArmedAt = time.Unix(0, armed).UTC()
	r.ExpiresAt = time.Unix(0, expires).UTC()
	return r, true, nil
}

// --- durable webhook delivery dedup ---

// WebhookDeliveryClaim claims every key or none; see the store.Store contract.
func (s *Store) WebhookDeliveryClaim(ctx context.Context, keys []string, now, expiresAt time.Time) (bool, error) {
	if len(keys) == 0 {
		return false, fmt.Errorf("webhook delivery claim: no keys")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("webhook delivery claim begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, sqliteWebhookDeliverySweep, now.UnixNano(), now.Add(-store.WebhookUnregisteredClaimGrace).UnixNano()); err != nil {
		return false, fmt.Errorf("webhook delivery claim sweep: %w", err)
	}
	for _, k := range keys {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO webhook_deliveries (delivery_key, expires_at) VALUES (?, ?) ON CONFLICT(delivery_key) DO NOTHING`,
			k, expiresAt.UnixNano())
		if err != nil {
			return false, fmt.Errorf("webhook delivery claim: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return false, fmt.Errorf("webhook delivery claim: %w", err)
		} else if n == 0 {
			return false, nil // held: the deferred rollback undoes this claim's other keys
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("webhook delivery claim commit: %w", err)
	}
	return true, nil
}

// sqliteWebhookDeliverySweep drops held keys past their expiry — except a
// dedup_key claim still within its grace with no run linked: its setup may
// link yet, and must find its claim (a definition's lifetime can be shorter
// than a setup). Args: now, now - grace.
const sqliteWebhookDeliverySweep = `DELETE FROM webhook_deliveries WHERE expires_at <= ?
	AND NOT (claim_id <> '' AND run_id = '' AND claimed_at > ?)`

// WebhookDeliveryClaimRun claims every key or none for a delivery that starts
// a run, under a new claim id, first taking over the keys of a run that ended
// failed and looking at claims whose run never linked; see the store.Store
// contract.
func (s *Store) WebhookDeliveryClaimRun(ctx context.Context, c store.WebhookRunClaim) (store.WebhookRunClaimResult, error) {
	if len(c.Keys) == 0 {
		return store.WebhookRunClaimResult{}, fmt.Errorf("webhook delivery claim: no keys")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.WebhookRunClaimResult{}, fmt.Errorf("webhook delivery claim begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	graceCutoff := c.Now.Add(-store.WebhookUnregisteredClaimGrace).UnixNano()
	if _, err := tx.ExecContext(ctx, sqliteWebhookDeliverySweep, c.Now.UnixNano(), graceCutoff); err != nil {
		return store.WebhookRunClaimResult{}, fmt.Errorf("webhook delivery claim sweep: %w", err)
	}
	keyArgs := make([]any, len(c.Keys))
	for i, k := range c.Keys {
		keyArgs[i] = k
	}
	retake := make([]any, len(store.WebhookRetakeRunStatuses))
	for i, st := range store.WebhookRetakeRunStatuses {
		retake[i] = string(st)
	}
	args := append(append([]any{}, keyArgs...), retake...)
	failedHolders := `SELECT d.run_id FROM webhook_deliveries d JOIN runs r ON r.id = d.run_id
			 WHERE d.delivery_key IN (` + sqlitePlaceholders(len(c.Keys)) + `)
			   AND d.run_id <> ''
			   AND r.status IN (` + sqlitePlaceholders(len(retake)) + `)`
	// The failed run gives up its own keys too, so the run that retakes the
	// event can carry them.
	// #nosec G202 -- failedHolders is a "?" placeholder list; the run ids are bound
	if _, err := tx.ExecContext(ctx,
		`UPDATE runs SET idempotency_key = NULL, delivery_alt_key = NULL WHERE id IN (`+failedHolders+`)`, args...); err != nil {
		return store.WebhookRunClaimResult{}, fmt.Errorf("webhook delivery claim retake: %w", err)
	}
	// #nosec G202 -- failedHolders is a "?" placeholder list; the run ids are bound
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM webhook_deliveries WHERE run_id IN (`+failedHolders+`)`, args...); err != nil {
		return store.WebhookRunClaimResult{}, fmt.Errorf("webhook delivery claim retake: %w", err)
	}
	if err := s.settleStaleWebhookClaims(ctx, tx, keyArgs, retake, graceCutoff); err != nil {
		return store.WebhookRunClaimResult{}, err
	}
	claimID := newID("wdc")
	for _, k := range c.Keys {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO webhook_deliveries (delivery_key, expires_at, claim_id, claimed_at, run_key, run_alt_key)
			 VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(delivery_key) DO NOTHING`,
			k, c.ExpiresAt.UnixNano(), claimID, c.Now.UnixNano(), c.RunKey, c.RunAltKey)
		if err != nil {
			return store.WebhookRunClaimResult{}, fmt.Errorf("webhook delivery claim: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return store.WebhookRunClaimResult{}, fmt.Errorf("webhook delivery claim: %w", err)
		} else if n == 0 {
			var holder string
			if err := tx.QueryRowContext(ctx, `SELECT run_id FROM webhook_deliveries WHERE delivery_key = ?`, k).Scan(&holder); err != nil {
				return store.WebhookRunClaimResult{}, fmt.Errorf("webhook delivery claim holder: %w", err)
			}
			// The deferred rollback undoes this claim's other keys, and
			// anything settled above: the next claim settles it again.
			return store.WebhookRunClaimResult{Holder: holder}, nil
		}
	}
	if err := tx.Commit(); err != nil {
		return store.WebhookRunClaimResult{}, fmt.Errorf("webhook delivery claim commit: %w", err)
	}
	return store.WebhookRunClaimResult{Claimed: true, ClaimID: claimID}, nil
}

// settleStaleWebhookClaims handles, inside a claim's transaction, every claim
// holding one of its keys that has no run linked and was made before
// graceCutoff: linked to the run carrying its run keys when one does
// (adopted), taken over when that run failed, dropped when none does. Each
// write is conditional on the claim still having no run linked, so a link
// that lands first wins.
func (s *Store) settleStaleWebhookClaims(ctx context.Context, tx *sql.Tx, keyArgs, retake []any, graceCutoff int64) error {
	type stale struct{ id, runKey, runAltKey string }
	// #nosec G202 -- sqlitePlaceholders emits "?" placeholders only; the keys are bound
	rows, err := tx.QueryContext(ctx,
		`SELECT DISTINCT claim_id, run_key, run_alt_key FROM webhook_deliveries
		 WHERE delivery_key IN (`+sqlitePlaceholders(len(keyArgs))+`)
		   AND claim_id <> '' AND run_id = '' AND claimed_at < ?`,
		append(append([]any{}, keyArgs...), graceCutoff)...)
	if err != nil {
		return fmt.Errorf("webhook delivery claim stale: %w", err)
	}
	var found []stale
	for rows.Next() {
		var st stale
		if err := rows.Scan(&st.id, &st.runKey, &st.runAltKey); err != nil {
			_ = rows.Close()
			return fmt.Errorf("webhook delivery claim stale: %w", err)
		}
		found = append(found, st)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("webhook delivery claim stale: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("webhook delivery claim stale: %w", err)
	}
	for _, st := range found {
		runID, status, ok, err := sqliteRunCarryingKeys(ctx, tx, st.runKey, st.runAltKey)
		if err != nil {
			return err
		}
		if ok && !runStatusIn(status, retake) {
			if _, err := tx.ExecContext(ctx,
				`UPDATE webhook_deliveries SET run_id = ? WHERE claim_id = ? AND run_id = ''`, runID, st.id); err != nil {
				return fmt.Errorf("webhook delivery claim adopt: %w", err)
			}
			continue
		}
		if ok {
			if _, err := tx.ExecContext(ctx,
				`UPDATE runs SET idempotency_key = NULL, delivery_alt_key = NULL WHERE id = ?`, runID); err != nil {
				return fmt.Errorf("webhook delivery claim retake: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM webhook_deliveries WHERE claim_id = ? AND run_id = ''`, st.id); err != nil {
			return fmt.Errorf("webhook delivery claim takeover: %w", err)
		}
	}
	return nil
}

// sqliteRunCarryingKeys finds the run whose idempotency_key or
// delivery_alt_key is runKey or runAltKey (each unique across runs).
func sqliteRunCarryingKeys(ctx context.Context, tx *sql.Tx, runKey, runAltKey string) (string, string, bool, error) {
	var keys []any
	for _, k := range []string{runKey, runAltKey} {
		if k != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return "", "", false, nil
	}
	ph := sqlitePlaceholders(len(keys))
	var id, status string
	err := tx.QueryRowContext(ctx,
		`SELECT id, status FROM runs WHERE idempotency_key IN (`+ph+`) OR delivery_alt_key IN (`+ph+`) LIMIT 1`,
		append(append([]any{}, keys...), keys...)...).Scan(&id, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("webhook delivery claim run lookup: %w", err)
	}
	return id, status, true, nil
}

// runStatusIn reports whether status is one of statuses (strings).
func runStatusIn(status string, statuses []any) bool {
	for _, s := range statuses {
		if s == status {
			return true
		}
	}
	return false
}

// WebhookDeliveryHeldByLiveRun reads the live run holding key; see the
// store.Store contract.
func (s *Store) WebhookDeliveryHeldByLiveRun(ctx context.Context, key string, now time.Time) (string, bool, error) {
	args := []any{key, now.UnixNano()}
	for _, st := range store.WebhookRetakeRunStatuses {
		args = append(args, string(st))
	}
	var runID string
	err := s.db.QueryRowContext(ctx,
		`SELECT d.run_id FROM webhook_deliveries d JOIN runs r ON r.id = d.run_id
		 WHERE d.delivery_key = ? AND d.expires_at > ? AND d.run_id <> ''
		   AND r.status NOT IN (`+sqlitePlaceholders(len(store.WebhookRetakeRunStatuses))+`)`,
		args...).Scan(&runID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("webhook delivery holder: %w", err)
	}
	return runID, true, nil
}

// WebhookDeliveryLinkRun links a claim's run while the claim is current; see
// the store.Store contract.
func (s *Store) WebhookDeliveryLinkRun(ctx context.Context, claimID, runID string) (bool, error) {
	if claimID == "" || runID == "" {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE webhook_deliveries SET run_id = ? WHERE claim_id = ? AND (run_id = '' OR run_id = ?)`,
		runID, claimID, runID)
	if err != nil {
		return false, fmt.Errorf("webhook delivery link run: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("webhook delivery link run: %w", err)
	}
	return n > 0, nil
}

// WebhookDeliveryReleaseClaim drops the keys of a claim that started nothing.
func (s *Store) WebhookDeliveryReleaseClaim(ctx context.Context, claimID string) error {
	if claimID == "" {
		return nil
	}
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM webhook_deliveries WHERE claim_id = ? AND run_id = ''`, claimID); err != nil {
		return fmt.Errorf("webhook delivery release claim: %w", err)
	}
	return nil
}

// RunReleaseFailedDeliveryKeys clears the delivery keys of a failed run that
// carries one of keys; see the store.Store contract.
func (s *Store) RunReleaseFailedDeliveryKeys(ctx context.Context, keys []string) error {
	var ks []any
	for _, k := range keys {
		if k != "" {
			ks = append(ks, k)
		}
	}
	if len(ks) == 0 {
		return nil
	}
	retake := make([]any, len(store.WebhookRetakeRunStatuses))
	for i, st := range store.WebhookRetakeRunStatuses {
		retake[i] = string(st)
	}
	ph := sqlitePlaceholders(len(ks))
	args := append(append(append([]any{}, retake...), ks...), ks...)
	// #nosec G202 -- sqlitePlaceholders emits "?" placeholders only; values are bound
	if _, err := s.db.ExecContext(ctx,
		`UPDATE runs SET idempotency_key = NULL, delivery_alt_key = NULL
		 WHERE status IN (`+sqlitePlaceholders(len(retake))+`)
		   AND (idempotency_key IN (`+ph+`) OR delivery_alt_key IN (`+ph+`))`, args...); err != nil {
		return fmt.Errorf("release failed run delivery keys: %w", err)
	}
	return nil
}

// WebhookDeliveryRelease drops keys a claim took.
func (s *Store) WebhookDeliveryRelease(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = k
	}
	// #nosec G202 -- sqlitePlaceholders emits "?" placeholders only; the keys are bound
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM webhook_deliveries WHERE delivery_key IN (`+sqlitePlaceholders(len(keys))+`)`, args...); err != nil {
		return fmt.Errorf("webhook delivery release: %w", err)
	}
	return nil
}

// WebhookCountsAdd adds each row's count to its stored total, all or none.
func (s *Store) WebhookCountsAdd(ctx context.Context, rows []store.WebhookCount) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("webhook counts add: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, r := range rows {
		if r.Count == 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO webhook_delivery_counts (tenant_id, name, static, outcome, reason, count, last_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(tenant_id, name, static, outcome, reason) DO UPDATE SET
				count   = count + excluded.count,
				last_at = MAX(last_at, excluded.last_at)`,
			r.TenantID, r.Name, boolToInt(r.Static), r.Outcome, r.Reason, r.Count, r.LastAt.UnixNano()); err != nil {
			return fmt.Errorf("webhook counts add: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("webhook counts add: %w", err)
	}
	return nil
}

// WebhookCounts returns one webhook definition's counters.
func (s *Store) WebhookCounts(ctx context.Context, tenantID, name string, static bool) ([]store.WebhookCount, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT outcome, reason, count, last_at FROM webhook_delivery_counts
		WHERE tenant_id = ? AND name = ? AND static = ?
		ORDER BY outcome, reason`, tenantID, name, boolToInt(static))
	if err != nil {
		return nil, fmt.Errorf("webhook counts: %w", err)
	}
	defer rows.Close()
	var out []store.WebhookCount
	for rows.Next() {
		c := store.WebhookCount{TenantID: tenantID, Name: name, Static: static}
		var last int64
		if err := rows.Scan(&c.Outcome, &c.Reason, &c.Count, &last); err != nil {
			return nil, fmt.Errorf("webhook counts: %w", err)
		}
		c.LastAt = time.Unix(0, last).UTC()
		out = append(out, c)
	}
	return out, rows.Err()
}

// --- v0.8.15 dynamic_agents (LoomCycle MCP runtime registration) ---

func (s *Store) DynamicAgentPut(ctx context.Context, a store.DynamicAgent, seen time.Time) (bool, error) {
	if a.Name == "" {
		return false, fmt.Errorf("dynamic_agents: name required")
	}
	if len(a.Definition) == 0 {
		return false, fmt.Errorf("dynamic_agents: definition required")
	}
	createdAt := a.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	var expiresAtNS int64
	if !a.ExpiresAt.IsZero() {
		expiresAtNS = a.ExpiresAt.UnixNano()
	}
	var seenNS int64
	if !seen.IsZero() {
		seenNS = seen.UnixNano()
	}
	creator, class, err := sqlshared.DynamicAgentCreatorArgs(a.Creator, createdAt)
	if err != nil {
		return false, fmt.Errorf("dynamic_agents: %w", err)
	}
	// Over a row already there only when it is the one seen, or expired: one no
	// sweep has reached yet is not a registration.
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO dynamic_agents (tenant_id, name, definition, created_at, expires_at, description, creator_subject, creator_class)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(tenant_id, name) DO UPDATE SET
			definition      = excluded.definition,
			created_at      = excluded.created_at,
			expires_at      = excluded.expires_at,
			description     = excluded.description,
			creator_subject = excluded.creator_subject,
			creator_class   = excluded.creator_class
		WHERE (dynamic_agents.expires_at > 0 AND dynamic_agents.expires_at <= ?) OR dynamic_agents.created_at = ?
	`, a.TenantID, a.Name, a.Definition, createdAt.UnixNano(), expiresAtNS, a.Description, creator, class, time.Now().UnixNano(), seenNS)
	if err != nil {
		return false, fmt.Errorf("dynamic_agents: upsert: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *Store) DynamicAgentGet(ctx context.Context, tenantID, name string) (store.DynamicAgent, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT tenant_id, name, definition, created_at, expires_at, COALESCE(description, ''), creator_subject, creator_class
		FROM dynamic_agents
		WHERE tenant_id = ? AND name = ? AND (expires_at = 0 OR expires_at > ?)
	`, tenantID, name, time.Now().UnixNano())

	var a store.DynamicAgent
	var createdAtNS, expiresAtNS int64
	var creator, class sql.NullString
	if err := row.Scan(&a.TenantID, &a.Name, &a.Definition, &createdAtNS, &expiresAtNS, &a.Description, &creator, &class); err != nil {
		if err == sql.ErrNoRows {
			return store.DynamicAgent{}, &store.ErrNotFound{Kind: "dynamic_agent", ID: name}
		}
		return store.DynamicAgent{}, fmt.Errorf("dynamic_agents: get: %w", err)
	}
	a.CreatedAt = time.Unix(0, createdAtNS)
	a.Creator = sqlshared.DynamicAgentCreator(creator, class, a.CreatedAt)
	if expiresAtNS > 0 {
		a.ExpiresAt = time.Unix(0, expiresAtNS)
	}
	return a, nil
}

func (s *Store) DynamicAgentList(ctx context.Context, tenantID string, all bool) ([]store.DynamicAgent, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT tenant_id, name, definition, created_at, expires_at, COALESCE(description, ''), creator_subject, creator_class
		FROM dynamic_agents
		WHERE (expires_at = 0 OR expires_at > ?) AND (? OR tenant_id IN (?, ''))
		ORDER BY created_at DESC
		LIMIT 200
	`, time.Now().UnixNano(), all, tenantID)
	if err != nil {
		return nil, fmt.Errorf("dynamic_agents: list: %w", err)
	}
	defer rows.Close()

	out := []store.DynamicAgent{}
	for rows.Next() {
		var a store.DynamicAgent
		var createdAtNS, expiresAtNS int64
		var creator, class sql.NullString
		if err := rows.Scan(&a.TenantID, &a.Name, &a.Definition, &createdAtNS, &expiresAtNS, &a.Description, &creator, &class); err != nil {
			return nil, fmt.Errorf("dynamic_agents: list scan: %w", err)
		}
		a.CreatedAt = time.Unix(0, createdAtNS)
		a.Creator = sqlshared.DynamicAgentCreator(creator, class, a.CreatedAt)
		if expiresAtNS > 0 {
			a.ExpiresAt = time.Unix(0, expiresAtNS)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) DynamicAgentDelete(ctx context.Context, tenantID, name string, seen time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM dynamic_agents WHERE tenant_id = ? AND name = ? AND created_at = ?`, tenantID, name, seen.UnixNano())
	if err != nil {
		return false, fmt.Errorf("dynamic_agents: delete: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *Store) DynamicAgentSweep(ctx context.Context) (int, error) {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM dynamic_agents
		WHERE expires_at > 0 AND expires_at < ?
	`, time.Now().UnixNano())
	if err != nil {
		return 0, fmt.Errorf("dynamic_agents: sweep: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ---- Interruption (v0.8.16) ----------------------------------------

// nanosOrNull returns NULL when t is zero, unix-nanos otherwise. The
// zero-time → NULL contract is documented on InterruptRow.ExpiresAt.
func nanosOrNull(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixNano()
}

// nullableNanos scans an INTEGER-or-NULL column into a time. NULL
// becomes time.Time{} (zero value).
func nullableNanos(ns sql.NullInt64) time.Time {
	if !ns.Valid || ns.Int64 == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns.Int64)
}

// nullableString scans a TEXT-or-NULL column into a string. NULL
// becomes "" — matches how the upper layer treats absent values.
func nullableString(ns sql.NullString) string {
	if !ns.Valid {
		return ""
	}
	return ns.String
}

// nullableRawJSON scans a TEXT-or-NULL column holding JSON. NULL
// returns nil, not the JSON null literal; callers distinguish via
// `len(...) == 0`.
func nullableRawJSON(ns sql.NullString) json.RawMessage {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	return json.RawMessage(ns.String)
}

func (s *Store) InterruptCreate(ctx context.Context, r store.InterruptRow) (string, error) {
	if r.InterruptID == "" {
		return "", fmt.Errorf("interrupts: interrupt_id required")
	}
	if r.RunID == "" {
		return "", fmt.Errorf("interrupts: run_id required")
	}
	if r.Kind == "" {
		r.Kind = store.InterruptKindQuestion
	}
	if r.Status == "" {
		r.Status = store.InterruptStatusPending
	}
	if r.Priority == "" {
		r.Priority = store.InterruptPriorityNormal
	}
	createdAt := r.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	// Question/options/context_data are NULLed when empty so the
	// column distinguishes "not set" from "empty string". Same
	// pattern as channel_messages payload.
	var question, contextData, answer, resolvedBy any
	if r.Question != "" {
		question = r.Question
	}
	if r.ContextData != "" {
		contextData = r.ContextData
	}
	if r.Answer != "" {
		answer = r.Answer
	}
	if r.ResolvedBy != "" {
		resolvedBy = r.ResolvedBy
	}
	var options, answerMeta any
	if len(r.Options) > 0 {
		options = string(r.Options)
	}
	if len(r.AnswerMeta) > 0 {
		answerMeta = string(r.AnswerMeta)
	}
	var userID, agentID, agentName any
	if r.UserID != "" {
		userID = r.UserID
	}
	if r.AgentID != "" {
		agentID = r.AgentID
	}
	if r.AgentName != "" {
		agentName = r.AgentName
	}
	var recommended any
	recJSON, err := r.RecommendedJSON()
	if err != nil {
		return "", err
	}
	if len(recJSON) > 0 {
		recommended = string(recJSON)
	}
	var walkPause any
	pauseJSON, err := r.WalkPauseJSON()
	if err != nil {
		return "", err
	}
	if pauseJSON != "" {
		walkPause = pauseJSON
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO interrupts (
			interrupt_id, run_id, kind, status,
			question, options, context_data, priority,
			answer, answer_meta,
			created_at, expires_at, resolved_at, resolved_by,
			user_id, agent_id, agent_name, allow_other, recommended, walk_pause
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?, ?, ?, ?, ?)
	`,
		r.InterruptID, r.RunID, r.Kind, r.Status,
		question, options, contextData, r.Priority,
		answer, answerMeta,
		createdAt.UnixNano(), nanosOrNull(r.ExpiresAt), resolvedBy,
		userID, agentID, agentName, r.AllowOther, recommended, walkPause,
	)
	if err != nil {
		return "", fmt.Errorf("interrupts: create: %w", err)
	}
	return r.InterruptID, nil
}

func (s *Store) InterruptGet(ctx context.Context, interruptID string) (store.InterruptRow, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT interrupt_id, run_id, kind, status,
		       question, options, context_data, priority,
		       answer, answer_meta,
		       created_at, expires_at, resolved_at, resolved_by,
		       user_id, agent_id, agent_name, allow_other, recommended, walk_pause
		FROM interrupts
		WHERE interrupt_id = ?
	`, interruptID)
	r, err := scanInterruptRow(row)
	if err == sql.ErrNoRows {
		return store.InterruptRow{}, &store.ErrNotFound{Kind: "interrupt", ID: interruptID}
	}
	if err != nil {
		return store.InterruptRow{}, fmt.Errorf("interrupts: get: %w", err)
	}
	return r, nil
}

// rowScanner abstracts *sql.Row / *sql.Rows so scanInterruptRow works
// for both Get (single row) and List (loop). Same trick used by other
// adapter helpers.
type rowScanner interface {
	Scan(dest ...any) error
}

func scanInterruptRow(row rowScanner) (store.InterruptRow, error) {
	var r store.InterruptRow
	var question, contextData, answer, resolvedBy, userID, agentID, agentName sql.NullString
	var options, answerMeta, recommended, walkPause sql.NullString
	var createdAtNS int64
	var expiresAtNS, resolvedAtNS sql.NullInt64
	if err := row.Scan(
		&r.InterruptID, &r.RunID, &r.Kind, &r.Status,
		&question, &options, &contextData, &r.Priority,
		&answer, &answerMeta,
		&createdAtNS, &expiresAtNS, &resolvedAtNS, &resolvedBy,
		&userID, &agentID, &agentName, &r.AllowOther, &recommended, &walkPause,
	); err != nil {
		return store.InterruptRow{}, err
	}
	if err := r.SetRecommendedJSON(nullableRawJSON(recommended)); err != nil {
		return store.InterruptRow{}, err
	}
	if err := r.SetWalkPauseJSON(walkPause.String); err != nil {
		return store.InterruptRow{}, err
	}
	r.Question = nullableString(question)
	r.ContextData = nullableString(contextData)
	r.Answer = nullableString(answer)
	r.ResolvedBy = nullableString(resolvedBy)
	r.UserID = nullableString(userID)
	r.AgentID = nullableString(agentID)
	r.AgentName = nullableString(agentName)
	r.Options = nullableRawJSON(options)
	r.AnswerMeta = nullableRawJSON(answerMeta)
	r.CreatedAt = time.Unix(0, createdAtNS)
	r.ExpiresAt = nullableNanos(expiresAtNS)
	r.ResolvedAt = nullableNanos(resolvedAtNS)
	return r, nil
}

func (s *Store) InterruptResolve(ctx context.Context, interruptID, answer, resolvedBy string, answerMeta json.RawMessage) error {
	var meta any
	if len(answerMeta) > 0 {
		meta = string(answerMeta)
	}
	// Gated by status='pending' so the resolve loses cleanly when
	// another resolver / sweeper has already finalised the row.
	// RowsAffected==0 distinguishes "row missing" (still 0 affected)
	// from "row already terminal" (also 0 affected) — we resolve the
	// ambiguity with a follow-up SELECT.
	now := time.Now()
	res, err := s.db.ExecContext(ctx, `
		UPDATE interrupts
		SET status      = ?,
		    answer      = ?,
		    answer_meta = ?,
		    resolved_at = ?,
		    resolved_by = ?
		WHERE interrupt_id = ?
		  AND status = ?
		  AND (expires_at IS NULL OR expires_at > ?)
	`,
		store.InterruptStatusResolved,
		answer, meta,
		now.UnixNano(), resolvedBy,
		interruptID, store.InterruptStatusPending, now.UnixNano(),
	)
	if err != nil {
		return fmt.Errorf("interrupts: resolve: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		// Disambiguate three failure modes:
		//   - missing row → ErrNotFound
		//   - already-terminal row → ErrInterruptAlreadyTerminal
		//   - still-pending row whose expires_at < now → also
		//     ErrInterruptAlreadyTerminal (the row is on track to
		//     timed_out via the sweeper; treat the same as "already
		//     terminal" from the caller's POV).
		var existing string
		var expiresAtNS sql.NullInt64
		err := s.db.QueryRowContext(ctx, `SELECT status, expires_at FROM interrupts WHERE interrupt_id = ?`, interruptID).Scan(&existing, &expiresAtNS)
		if err == sql.ErrNoRows {
			return &store.ErrNotFound{Kind: "interrupt", ID: interruptID}
		}
		if err != nil {
			return fmt.Errorf("interrupts: resolve probe: %w", err)
		}
		_ = existing
		_ = expiresAtNS
		return store.ErrInterruptAlreadyTerminal
	}
	return nil
}

func (s *Store) InterruptFinish(ctx context.Context, interruptID, status, resolvedBy string) error {
	switch status {
	case store.InterruptStatusTimedOut, store.InterruptStatusCancelled, store.InterruptStatusDeclined:
		// ok
	default:
		return fmt.Errorf("interrupts: finish: invalid terminal status %q", status)
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE interrupts
		SET status      = ?,
		    resolved_at = ?,
		    resolved_by = ?
		WHERE interrupt_id = ? AND status = ?
	`,
		status,
		time.Now().UnixNano(), resolvedBy,
		interruptID, store.InterruptStatusPending,
	)
	if err != nil {
		return fmt.Errorf("interrupts: finish: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		var existing string
		err := s.db.QueryRowContext(ctx, `SELECT status FROM interrupts WHERE interrupt_id = ?`, interruptID).Scan(&existing)
		if err == sql.ErrNoRows {
			return &store.ErrNotFound{Kind: "interrupt", ID: interruptID}
		}
		if err != nil {
			return fmt.Errorf("interrupts: finish probe: %w", err)
		}
		return store.ErrInterruptAlreadyTerminal
	}
	return nil
}

func (s *Store) InterruptListByRun(ctx context.Context, runID, statusFilter string) ([]store.InterruptRow, error) {
	return s.interruptList(ctx, "run_id", runID, statusFilter)
}

func (s *Store) InterruptListByUser(ctx context.Context, userID, tenantID, statusFilter string) ([]store.InterruptRow, error) {
	// Whole-tenant isolation (RFC L/N): when tenantID is set, JOIN runs and
	// filter the OWNING run's tenant so a caller can't read another tenant's
	// interrupts by guessing a user_id. "" = all tenants (super-admin / open).
	// Columns are aliased with i. for the JOIN; scanInterruptRow reads by
	// position so the SELECT list order is unchanged.
	q := `
		SELECT i.interrupt_id, i.run_id, i.kind, i.status,
		       i.question, i.options, i.context_data, i.priority,
		       i.answer, i.answer_meta,
		       i.created_at, i.expires_at, i.resolved_at, i.resolved_by,
		       i.user_id, i.agent_id, i.agent_name, i.allow_other, i.recommended, i.walk_pause
		FROM interrupts i`
	args := []any{userID}
	if tenantID != "" {
		q += ` JOIN runs r ON r.id = i.run_id`
	}
	q += ` WHERE i.user_id = ?`
	if tenantID != "" {
		q += ` AND r.tenant_id = ?`
		args = append(args, tenantID)
	}
	if statusFilter != "" {
		q += ` AND i.status = ?`
		args = append(args, statusFilter)
	}
	q += ` ORDER BY i.created_at DESC LIMIT 200`

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("interrupts: list by user: %w", err)
	}
	defer rows.Close()

	out := []store.InterruptRow{}
	for rows.Next() {
		r, err := scanInterruptRow(rows)
		if err != nil {
			return nil, fmt.Errorf("interrupts: list by user scan: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// interruptList is the shared SELECT body for ListByRun / ListByUser.
// `col` is the indexed filter column; we never embed user input here,
// so a static switch keeps the query parameter-binding safe.
func (s *Store) interruptList(ctx context.Context, col, val, statusFilter string) ([]store.InterruptRow, error) {
	if col != "run_id" && col != "user_id" {
		return nil, fmt.Errorf("interrupts: list: unknown filter column %q", col)
	}
	// #nosec G202 -- col is checked against run_id/user_id above; values are bound
	q := `
		SELECT interrupt_id, run_id, kind, status,
		       question, options, context_data, priority,
		       answer, answer_meta,
		       created_at, expires_at, resolved_at, resolved_by,
		       user_id, agent_id, agent_name, allow_other, recommended, walk_pause
		FROM interrupts
		WHERE ` + col + ` = ?`
	args := []any{val}
	if statusFilter != "" {
		q += ` AND status = ?`
		args = append(args, statusFilter)
	}
	q += ` ORDER BY created_at DESC LIMIT 200`

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("interrupts: list: %w", err)
	}
	defer rows.Close()

	out := []store.InterruptRow{}
	for rows.Next() {
		r, err := scanInterruptRow(rows)
		if err != nil {
			return nil, fmt.Errorf("interrupts: list scan: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) InterruptCountPendingByRun(ctx context.Context, runID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM interrupts WHERE run_id = ? AND status = ?
	`, runID, store.InterruptStatusPending).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("interrupts: count pending: %w", err)
	}
	return n, nil
}

func (s *Store) InterruptSweepExpired(ctx context.Context) (int, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE interrupts
		SET status      = ?,
		    resolved_at = ?,
		    resolved_by = ?
		WHERE status = ? AND expires_at IS NOT NULL AND expires_at < ?
	`,
		store.InterruptStatusTimedOut,
		time.Now().UnixNano(), store.InterruptResolvedByTimeout,
		store.InterruptStatusPending, time.Now().UnixNano(),
	)
	if err != nil {
		return 0, fmt.Errorf("interrupts: sweep: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// SchemaTables lists every table in this database's schema, read from
// sqlite_master. It exists so a coverage guard (internal/snapshot) can derive
// the table set from the migrated schema itself rather than from a list kept
// by hand, which would drift the first time a table is added. SQLite's own
// bookkeeping tables (sqlite_sequence, sqlite_stat*) are not part of the
// schema and are left out. Not part of the Store interface.
func (s *Store) SchemaTables(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("schema tables: %w", err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("schema tables: scan: %w", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("schema tables: %w", err)
	}
	return names, nil
}

// Ping implements store.HealthStore. A query, not the driver's own ping, which
// need not touch the database file.
func (s *Store) Ping(ctx context.Context) error {
	var one int
	return s.db.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master LIMIT 1`).Scan(&one)
}

// Close closes the underlying *sql.DB. Idempotent.
func (s *Store) Close() error {
	var err error
	s.closeOnce.Do(func() { err = s.db.Close() })
	return err
}

// newID generates a short opaque ID with a prefix. 16 hex chars = 64 bits of
// entropy — plenty for v0.3 single-tenant scale; can swap for ULID/UUID later.
func newID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// InterruptDeleteAllByUser removes every interrupt raised for a user. See the
// Store interface for why this deletes rather than anonymizes.
func (s *Store) InterruptDeleteAllByUser(ctx context.Context, userID, tenantID string) (int, error) {
	// Subquery rather than a JOIN: sqlite and postgres spell DELETE...JOIN
	// differently, and `run_id IN (SELECT …)` is the form both accept unchanged —
	// worth more here than a marginally better plan, because a delete that
	// diverges between backends is a compliance answer that depends on which
	// database the operator happens to run.
	//
	// The tenant predicate mirrors InterruptListByUser's JOIN exactly, so what the
	// erasure REPORT counts and what this DELETES can never disagree. Both skip an
	// interrupt whose owning run row is gone; that is a residue, but a CONSISTENT
	// one, which is the property that matters.
	q := `DELETE FROM interrupts WHERE user_id = ?`
	args := []any{userID}
	if tenantID != "" {
		q += ` AND run_id IN (SELECT id FROM runs WHERE tenant_id = ?)`
		args = append(args, tenantID)
	}
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, fmt.Errorf("interrupts: delete by user: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("interrupts: delete by user rows: %w", err)
	}
	return int(n), nil
}

// ListTenants enumerates tenants with derived activity counts. See the Store
// interface for why there is no tenants table and why this is admin-only.
func (s *Store) ListTenants(ctx context.Context) ([]store.TenantSummary, error) {
	// COUNT(DISTINCT user_id) for the user tally: a tenant's user count is how many
	// distinct subjects ran there, not how many rows exist. A run with no tenant
	// (open mode, the shared tenant) stores NULL, so it is folded into "".
	const q = `
		SELECT
			COALESCE(tenant_id, '') AS tenant,
			COUNT(DISTINCT CASE WHEN user_id IS NOT NULL AND user_id != '' THEN user_id END) AS user_count,
			COUNT(CASE WHEN status = 'running' THEN 1 END) AS running_count,
			COUNT(*) AS total_count,
			MAX(started_at) AS last_started_at
		FROM runs
		GROUP BY COALESCE(tenant_id, '')
		ORDER BY last_started_at DESC
		LIMIT 500`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("list tenants: %w", err)
	}
	defer rows.Close()
	out := []store.TenantSummary{}
	for rows.Next() {
		var t store.TenantSummary
		// started_at is stored as unix NANOS on this tier, so MAX() comes back as an
		// int64 — scanning it as a time fails. Same shape as ListUsers.
		var lastNanos int64
		if err := rows.Scan(&t.TenantID, &t.UserCount, &t.RunningCount, &t.TotalCount, &lastNanos); err != nil {
			return nil, fmt.Errorf("list tenants scan: %w", err)
		}
		if lastNanos != 0 {
			t.LastStartedAt = time.Unix(0, lastNanos).UTC()
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// sqlitePlaceholders is "?, ?, …" for n arguments.
func sqlitePlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

// nsOrNil is t in unix nanoseconds, or NULL for the zero time.
func nsOrNil(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixNano()
}

// WithholdRunUserScope implements store.Store.
func (s *Store) WithholdRunUserScope(ctx context.Context, runID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE runs SET credentials_no_user_scope = 1 WHERE id = ?`, runID)
	if err != nil {
		return fmt.Errorf("withhold run user scope: %w", err)
	}
	// SQLite counts a matched row as affected even when the value is
	// unchanged, so a second call on a run already withheld still reads 1.
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return &store.ErrNotFound{Kind: "run", ID: runID}
	}
	return nil
}
