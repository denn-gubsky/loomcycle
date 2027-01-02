// Package postgres implements store.Store backed by Postgres 14+ via
// jackc/pgx/v5. SQLite remains the default backend for compact installs;
// Postgres is the production path that unblocks horizontal scaling and
// per-tenant fairness work in v1.0.
//
// The schema and behaviour intentionally mirror the SQLite adapter — both
// run against the shared internal/store/storetest contract suite in CI so
// they can't drift silently. Differences are at the type level only
// (TIMESTAMPTZ vs unix-nano INTEGER, BIGINT vs INTEGER, BYTEA vs BLOB,
// BIGSERIAL vs AUTOINCREMENT). Consumer-visible Store interface behaviour
// is identical.
package postgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// Config carries the operator-supplied connection settings. DSN is
// required. The pool sizing fields are optional; defaults match what a
// single-replica jobs-search-agent deployment hitting hundreds of
// concurrent agents needs.
type Config struct {
	// DSN is a Postgres connection string in libpq format.
	// Example: postgres://user:pass@host:5432/loomcycle?sslmode=require
	DSN string
	// DirectDSN reaches the same database without a pooler between. When it
	// is set and not DSN, migrations use it, and DirectPool holds connections
	// to it; DSN may then be a pooler in transaction mode.
	DirectDSN string
	// ReplicaID names this process among those that share the database: it has
	// its own row in usage_counters. "" when it is alone.
	ReplicaID string
	// MaxOpenConns caps the pool size. Default 32.
	MaxOpenConns int32
	// MinIdleConns is the floor of warm idle connections. Default 4.
	MinIdleConns int32
	// AutoMigrate, when true, runs MigrateUp() during Open(). When
	// false, Open() calls VerifySchemaCurrent() and refuses to start
	// if the embedded migration set is ahead of the database.
	AutoMigrate bool
	// PingTimeout caps the initial connection check. Default 5s. The
	// pool is otherwise lazy — connections open on first query.
	PingTimeout time.Duration
	// PgvectorEnabled opts in to v0.9.0 Vector Memory on this Store.
	// When true, Open() verifies pgvector is installed (the migration
	// set's 0017_memory_embeddings.up.sql does the CREATE EXTENSION;
	// Open() re-checks pg_extension after migrations run and refuses
	// to start if the extension is missing). When false, vector ops
	// refuse with ErrVectorUnsupported regardless of whether the
	// migration ran.
	//
	// Opting in is necessary but not sufficient: Open() also requires
	// the `memory_embeddings` table to exist before SupportsVectors()
	// reports true. See Open() and migration 0062 — a database that
	// installed pgvector after migrating past 0017 has the extension
	// but no table, and degrades to the refusal path rather than
	// failing to boot.
	//
	// The pgvector extension itself must be installable on the host
	// Postgres (`apt install postgresql-16-pgvector` or the
	// pgvector/pgvector docker image). Operators with a non-pgvector
	// Postgres set this to false and migration 0017 still applies
	// successfully because PostgreSQL ships `CREATE EXTENSION IF NOT
	// EXISTS vector` either way — only LOAD failures during search
	// would surface, and search refuses upfront in that case.
	PgvectorEnabled bool

	// FullText is how the word leg of a memory search reads text
	// (memory.fulltext). Applied at Open when ApplyFullText is set and
	// memory_embeddings exists; a change rebuilds the indexed column once.
	FullText FullTextConfig

	// ApplyFullText lets this Open rebuild the column to FullText. Only the
	// server boot sets it. Any other process (a CLI subcommand, run with the
	// server's config or none) only reads the setting the column carries:
	// applying its own would rebuild the column under the running servers.
	ApplyFullText bool
}

// Store is the Postgres implementation of store.Store.
type Store struct {
	pool *pgxpool.Pool

	// direct goes past the pooler that pool uses; nil when there is none.
	direct *pgxpool.Pool

	// replicaID is Config.ReplicaID.
	replicaID string

	// pgvectorEnabled means "vector ops are actually serviceable on this
	// database". Open() sets it only when ALL THREE hold:
	// Config.PgvectorEnabled, the `vector` extension is loaded, and the
	// `memory_embeddings` table exists. The table is a separate condition
	// because migration 0017 skips it when pgvector was absent at migrate
	// time and golang-migrate never re-applies it (see Open() and migration
	// 0062). SupportsVectors()/SupportsFullText() return this, and every
	// MemoryEmbed* op refuses with store.ErrVectorUnsupported when false.
	pgvectorEnabled bool

	// severalPrincipals: see store.CodeAuthorStore.SetCodeAuthoringRule.
	severalPrincipals atomic.Pointer[func(int, int) bool]

	// fts is the full-text setting the indexed column was built with, as
	// last read off the column, so the query side reads text the same way
	// (see ftsSetting). ftsRefreshing lets one search re-read it at a time.
	// ftsTTL overrides ftsRefreshInterval; only tests set it.
	fts           atomic.Pointer[ftsSnapshot]
	ftsRefreshing atomic.Bool
	ftsTTL        time.Duration

	// nowFn is this PROCESS's clock, as read by the channel write path
	// (the message id and published_at). It is a test seam: displacing it
	// simulates an application host whose clock leads or trails the
	// database's, which is the skew that used to make a just-published
	// message invisible — see ChannelPublish. Injecting the skew beats
	// waiting for the machine to drift into it, because real drift is
	// small and changes direction within the hour, which would leave the
	// regression tests probabilistic. Defaults to time.Now; only tests
	// replace it.
	nowFn func() time.Time

	// channelReadLockTimeout overrides the package's channelReadLockTimeout
	// (see channel_stream_lock.go); zero means the default. Only tests set it.
	channelReadLockTimeout time.Duration

	// activity: see sessionActivityExpr.
	activity storedActivity

	// closeOnce guards the Close() idempotency contract.
	closeOnce sync.Once
}

// now reads this process's clock. It is deliberately NOT the clock that
// decides message visibility — that is the server's NOW(), both stamped
// and filtered in SQL — so displacing this in a test must not change
// which messages a subscriber sees. That is the invariant the
// channel_clock_test.go cases assert.
func (s *Store) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

// DefaultMaxOpenConns is the pool size when Config.MaxOpenConns is unset.
const DefaultMaxOpenConns int32 = 32

// Open dials Postgres, applies migrations (or verifies schema currency
// when AutoMigrate is false), and returns a ready Store. Caller must
// defer Close().
func Open(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.DSN == "" {
		return nil, errors.New("postgres: DSN is required")
	}
	// The embedded migrations driver (golang-migrate/pgx5) registers
	// itself for URL-form DSNs only — pgx5://... — so a libpq
	// keyword=value DSN ("host=foo user=bar password=...") would
	// otherwise produce a confusing "unknown driver" error from deep
	// inside golang-migrate. Refuse upfront with a pointed message.
	if !strings.Contains(cfg.DSN, "://") {
		return nil, errors.New("postgres: DSN must be URL form (postgres://user:pass@host:port/db?...) — keyword=value DSNs are not supported by the embedded migrations driver")
	}
	if cfg.MaxOpenConns <= 0 {
		cfg.MaxOpenConns = DefaultMaxOpenConns
	}
	if cfg.MinIdleConns < 0 {
		cfg.MinIdleConns = 0
	}
	if cfg.MinIdleConns > cfg.MaxOpenConns {
		cfg.MinIdleConns = cfg.MaxOpenConns / 4
	}
	if cfg.PingTimeout <= 0 {
		cfg.PingTimeout = 5 * time.Second
	}

	poolCfg, err := pgxpool.ParseConfig(cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("parse DSN: %w", err)
	}
	poolCfg.MaxConns = cfg.MaxOpenConns
	poolCfg.MinConns = cfg.MinIdleConns
	// Burst-tolerant idle window. Connections older than this get
	// recycled even if idle, which avoids slow connection leaks under
	// long-running deployments.
	poolCfg.MaxConnIdleTime = 5 * time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("dial postgres: %w", err)
	}

	pingCtx, cancel := context.WithTimeout(ctx, cfg.PingTimeout)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}

	direct, err := openDirect(pingCtx, pool, cfg)
	if err != nil {
		pool.Close()
		return nil, err
	}
	if err := prepareSchema(cfg); err != nil {
		pool.Close()
		if direct != nil {
			direct.Close()
		}
		return nil, err
	}

	s := &Store{pool: pool, direct: direct, replicaID: cfg.ReplicaID, nowFn: time.Now}

	// v0.9.0 Vector Memory: when operator opted in via
	// LOOMCYCLE_PGVECTOR_ENABLED=1, verify the extension actually
	// loaded — migration 0017 will have done `CREATE EXTENSION IF
	// NOT EXISTS vector`, but pg_extension is the authoritative
	// runtime check. If the binary isn't installed in the Postgres
	// image, `CREATE EXTENSION` already failed during migration
	// (loud) so we'd never reach this — but the probe also catches
	// the rare case where the extension was dropped between boots.
	if cfg.PgvectorEnabled {
		var loaded bool
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		err := pool.QueryRow(probeCtx,
			`SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'vector')`,
		).Scan(&loaded)
		if err != nil {
			_ = s.Close()
			return nil, fmt.Errorf("postgres: probe pgvector: %w", err)
		}
		if !loaded {
			_ = s.Close()
			return nil, errors.New("postgres: LOOMCYCLE_PGVECTOR_ENABLED=1 but the `vector` extension is not loaded. Install pgvector on your Postgres (`apt install postgresql-<ver>-pgvector` or use the pgvector/pgvector docker image), then restart loomcycle")
		}
		// Extension loaded is NOT sufficient: migration 0017 wraps its
		// CREATE TABLE in an `IF has_vector` block, so a deployment that
		// installed pgvector AFTER it had already migrated past 0017 passes
		// the probe above (extension present) while lacking the table
		// itself. golang-migrate only applies migrations above its single
		// version pointer, so 0017 never re-runs — migration 0062 is the
		// repair path that creates the table on such a deployment.
		//
		// We must therefore gate on the TABLE, not the extension: with the
		// table missing, every vector op and the hybrid full-text leg would
		// otherwise hit a raw pgx "relation does not exist". Degrading
		// pgvectorEnabled to false routes them all through the typed
		// store.ErrVectorUnsupported refusal the design already handles
		// gracefully — this is what makes 0017's safety claim true.
		//
		// to_regclass (not information_schema.tables) so the probe honours
		// search_path: an unqualified information_schema scan matches the
		// table in ANY schema, which would report a false positive for a
		// deployment — or a test — running under its own search_path.
		var tableExists bool
		err = pool.QueryRow(probeCtx,
			`SELECT to_regclass('memory_embeddings') IS NOT NULL`,
		).Scan(&tableExists)
		if err != nil {
			_ = s.Close()
			return nil, fmt.Errorf("postgres: probe memory_embeddings table: %w", err)
		}
		if tableExists {
			s.pgvectorEnabled = true
			var marker string
			if cfg.ApplyFullText {
				marker, err = s.applyFullTextConfig(ctx, cfg.FullText)
			} else {
				marker, _, err = readFullTextMarker(ctx, pool)
			}
			if err != nil {
				_ = s.Close()
				return nil, fmt.Errorf("postgres: %w", err)
			}
			// The query side follows the column, which may have been built by
			// another process with another setting, not this process's config.
			fts, ok := parseFullTextMarker(marker)
			if !ok {
				slog.Warn("postgres: the full-text column carries a setting this build does not recognise; searching with this process's memory.fulltext until a boot rebuilds it", "column", marker)
				fts = cfg.FullText
			}
			s.fts.Store(&ftsSnapshot{cfg: fts, readAt: time.Now()})
		} else {
			// The one state that would otherwise be silent-but-degraded, so
			// say it loudly and actionably exactly once, at boot.
			slog.Warn("postgres: pgvector is installed but the `memory_embeddings` table is missing, so Vector Memory and hybrid (full-text) memory recall are DISABLED (memory ops refuse with ErrVectorUnsupported; plain key/value memory is unaffected). Migration 0017 skipped the table because pgvector was not yet installed when it ran, and golang-migrate never re-applies an already-applied migration. Fix: upgrade to a loomcycle build whose migration set includes 0062_memory_embeddings_repair and run `loomcycle migrate up` (or restart with LOOMCYCLE_PG_AUTOMIGRATE=1).")
		}
	}

	return s, nil
}

// CreateSession inserts a new session with a generated ID. userID may be
// empty; the column accepts NULL via the pointer cast below so empty
// stores as NULL (matters for the partial index on user_id IS NOT NULL).
//
// Wrapped in retryOnTransientConn because this is the very first
// store call POST /v1/runs makes — it's the most exposed to the
// launch-storm window where the pool tries to open connections
// faster than Postgres allows.
func (s *Store) CreateSession(ctx context.Context, tenantID, agent, userID string) (store.Session, error) {
	var sess store.Session
	err := retryOnTransientConn(ctx, func() (err error) {
		sess, err = createSession(ctx, s.pool, tenantID, agent, userID)
		return err
	})
	return sess, err
}

func createSession(ctx context.Context, ex sqlshared.PgxRunner, tenantID, agent, userID string) (store.Session, error) {
	id := newID("s_")
	now := time.Now().UTC()
	if _, err := ex.Exec(ctx,
		`INSERT INTO sessions (id, tenant_id, agent, user_id, created_at)
		 VALUES ($1, $2, $3, $4, $5)`,
		id, tenantID, agent, nullableText(userID), now,
	); err != nil {
		return store.Session{}, fmt.Errorf("create session: %w", err)
	}
	return store.Session{
		ID:        id,
		TenantID:  tenantID,
		Agent:     agent,
		UserID:    userID,
		CreatedAt: now,
	}, nil
}

// GetSession returns the row by ID or *store.ErrNotFound.
func (s *Store) GetSession(ctx context.Context, sessionID string) (store.Session, error) {
	var (
		out                        store.Session
		userID                     *string
		createdAt                  time.Time
		title, description, tags   *string
		summary                    *string
		pinned                     bool
		archivedNs, summaryUpdedNs *int64
	)
	row := s.pool.QueryRow(ctx,
		`SELECT id, tenant_id, agent, user_id, created_at,
		        title, description, tags, pinned, archived_at, summary, summary_updated_at, retention
		 FROM sessions WHERE id = $1`, sessionID,
	)
	if err := row.Scan(&out.ID, &out.TenantID, &out.Agent, &userID, &createdAt,
		&title, &description, &tags, &pinned, &archivedNs, &summary, &summaryUpdedNs, &out.Retention); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.Session{}, &store.ErrNotFound{Kind: "session", ID: sessionID}
		}
		return store.Session{}, fmt.Errorf("get session: %w", err)
	}
	if userID != nil {
		out.UserID = *userID
	}
	out.CreatedAt = createdAt
	if title != nil {
		out.Title = *title
	}
	if description != nil {
		out.Description = *description
	}
	if tags != nil {
		decoded, derr := store.DecodeTags(*tags)
		if derr != nil {
			return store.Session{}, fmt.Errorf("decode session tags: %w", derr)
		}
		out.Tags = decoded
	}
	out.Pinned = pinned
	if archivedNs != nil {
		out.ArchivedAt = time.Unix(0, *archivedNs)
	}
	if summary != nil {
		out.Summary = *summary
	}
	if summaryUpdedNs != nil {
		out.SummaryUpdatedAt = time.Unix(0, *summaryUpdedNs)
	}
	return out, nil
}

// CreateRun inserts a new run row in status="running". Validates the
// referenced session exists with a pre-check so we surface ErrNotFound
// instead of a foreign-key constraint violation.
func (s *Store) CreateRun(ctx context.Context, sessionID string, identity store.RunIdentity) (store.Run, error) {
	return s.createRun(ctx, s.pool, sessionID, identity, store.RunRunning, nil)
}

// createRun is CreateRun and CreateConfiguredRun: one INSERT, so a draft is
// never visible in any other status on its way in. ex is the pool, or the
// transaction a walk group decides in.
func (s *Store) createRun(ctx context.Context, ex sqlshared.PgxRunner, sessionID string, identity store.RunIdentity, status store.RunStatus, draft json.RawMessage) (store.Run, error) {
	// Pre-check: surfacing FK violation as ErrNotFound is a contract
	// requirement (the SQLite adapter does the same, and the storetest
	// suite asserts the wrapped error type). Wrapped in
	// retryOnTransientConn because POST /v1/runs hits this twice in
	// rapid succession (the session existence check + the INSERT),
	// both exposed to the launch-storm SQLSTATE 53300 window.
	var exists bool
	if err := retryOnTransientConn(ctx, func() error {
		return ex.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM sessions WHERE id = $1)`, sessionID).Scan(&exists)
	}); err != nil {
		return store.Run{}, fmt.Errorf("check session: %w", err)
	}
	if !exists {
		return store.Run{}, &store.ErrNotFound{Kind: "session", ID: sessionID}
	}

	id := identity.ID
	if id == "" {
		id = newID("r_")
	}
	now := time.Now().UTC()
	pcJSON, pcOK, pcErr := store.EncodeParentContext(identity.ParentContext)
	if pcErr != nil {
		return store.Run{}, fmt.Errorf("create run: encode parent_context: %w", pcErr)
	}
	var pcVal any
	if pcOK {
		pcVal = pcJSON
	}
	walkLabels, err := store.EncodeWalkLabels(identity.AgentID, identity.ParentContext)
	if err != nil {
		return store.Run{}, fmt.Errorf("create run: encode walk labels: %w", err)
	}
	if err := retryOnTransientConn(ctx, func() error {
		// A run with a retention mode records it on its session in the SAME
		// statement. The two must not be able to disagree: a session read
		// without its run in hand (a continuation, a replay) is refused on the
		// session's own mode, and a no-trace run whose session still read as
		// ordinary would be continued.
		_, err := ex.Exec(ctx,
			`WITH marked AS (
				UPDATE sessions SET retention = $23::text WHERE id = $2 AND $23::text <> ''
			)
			INSERT INTO runs (
				id, session_id, status, started_at,
				agent_id, parent_agent_id, parent_run_id, user_id, tenant_id, user_tier, agent_def_id, model, replica_id, parent_context, idempotency_key, interactive, operator_key_restricted, isolated, run_config, draft, walk_id, delivery_alt_key, retention, credentials_no_user_scope, user_slot, credential_lend, lend_eligible, walk_team, walk_labels
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19::jsonb, $20::jsonb, $21, $22, $23::text, $24, $25, $26, $27, $28, $29::jsonb)`,
			id, sessionID, string(status), now,
			nullableText(identity.AgentID),
			nullableText(identity.ParentAgentID),
			nullableText(identity.ParentRunID),
			nullableText(identity.UserID),
			nullableText(identity.TenantID),
			nullableText(identity.UserTier),
			nullableText(identity.AgentDefID),
			nullableText(identity.Model),
			nullableText(identity.ReplicaID),
			pcVal,
			nullableText(identity.IdempotencyKey),
			identity.Interactive,
			identity.OperatorKeyRestricted,
			identity.Isolated,
			nullableJSONArg(identity.RunConfig),
			nullableJSONArg(draft),
			nullableText(store.RunWalkID(identity.ParentContext)),
			nullableText(identity.DeliveryAltKey),
			identity.Retention,
			identity.CredentialsNoUserScope,
			identity.UserSlot,
			store.EncodeCredentialLend(identity.CredentialLend),
			identity.LendEligible,
			nullableText(store.WalkTeam(identity.AgentID)),
			nullableText(walkLabels),
		)
		return err
	}); err != nil {
		// RFC H Decision 10: a 23505 unique_violation on the
		// runs_idempotency_key partial index means an earlier run
		// already claimed this key — surface the typed sentinel so the
		// caller dedups. Scope to the idempotency case (key != "" AND
		// the violation names that constraint) so a future unique
		// constraint elsewhere on runs is never misreported.
		var pgErr *pgconn.PgError
		if identity.IdempotencyKey != "" &&
			errors.As(err, &pgErr) && pgErr.Code == "23505" &&
			pgErr.ConstraintName == "runs_idempotency_key" {
			return store.Run{}, store.ErrDuplicateIdempotencyKey
		}
		if identity.DeliveryAltKey != "" &&
			errors.As(err, &pgErr) && pgErr.Code == "23505" &&
			pgErr.ConstraintName == "runs_delivery_alt_key" {
			return store.Run{}, store.ErrDuplicateIdempotencyKey
		}
		return store.Run{}, fmt.Errorf("create run: %w", err)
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
		ReplicaID:              identity.ReplicaID,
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

// EventsEstimate reads the planner's row count, which vacuum and analyze keep.
// It is -1 for a table neither has seen yet.
func (s *Store) EventsEstimate(ctx context.Context) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx, `SELECT GREATEST(reltuples, 0)::bigint FROM pg_class WHERE oid = 'events'::regclass`).Scan(&n)
	return n, err
}

// AppendEvent inserts one event for a run, in one statement: it is the
// highest-volume write there is, on the path every event takes before a client
// sees it, so a second round trip is paid by every streamed answer.
//
// session_id is denormalised onto the event row because GetTranscript queries
// on (session_id, seq). It is copied from the run's row by the insert itself,
// and an insert that found no run to copy it from is ErrNotFound{Kind:"run"},
// as in the SQLite adapter.
func (s *Store) AppendEvent(ctx context.Context, runID string, eventType string, payload []byte) error {
	// The recording-emit path in internal/api/http/server.go logs a failure
	// and goes on, so an event given up here is missing from the transcript
	// for good: an answer lacks words, or a resumed run a tool's result.
	insert := `INSERT INTO events (session_id, run_id, ts, type, payload)
			 SELECT session_id, id, $2, $3, $4 FROM runs WHERE id = $1`
	// Rounded as the column keeps it, for landed to find the row by it.
	ts := time.Now().UTC().Truncate(time.Microsecond)
	args := []any{runID, ts, eventType, payload}
	fence, fenced := store.LeaseFenceFrom(ctx)
	if fenced {
		insert += ` AND EXISTS (SELECT 1 FROM cluster_leases WHERE name = $5 AND epoch = $6)`
		args = append(args, fence.Name, fence.Epoch)
	}
	var rows int64
	if err := waitOutOutage(ctx, outageWait, func() error {
		tag, err := s.pool.Exec(ctx, insert, args...)
		rows = tag.RowsAffected()
		return err
	}, func() (there bool, err error) {
		err = s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE run_id = $1 AND ts = $2 AND type = $3 AND payload = $4)`,
			runID, ts, eventType, payload).Scan(&there)
		if there {
			rows = 1
		}
		return there, err
	}); err != nil {
		return fmt.Errorf("append event: %w", err)
	}
	if rows == 0 {
		if fenced {
			var there bool
			if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE id = $1)`, runID).Scan(&there); err != nil {
				return fmt.Errorf("append event: %w", err)
			}
			if there {
				return fmt.Errorf("append event: %w", store.ErrLeaseLost)
			}
		}
		return &store.ErrNotFound{Kind: "run", ID: runID}
	}
	return nil
}

// FinishRun marks the run terminal, and no longer paused: an ended row is not
// resumable, and one left reading 'paused' would be found by every resume pass
// (RFC ES F1). Idempotent: the WHERE status='running'
// guard prevents a late-arriving completed/failed write from overwriting
// a terminal cancellation. Returns nil whether the row was actually
// updated or not (matches SQLite adapter contract), except for a write whose
// fence on ctx (store.WithLeaseFence) is out of date: that one is refused with
// ErrLeaseLost when the run has not ended.
func (s *Store) FinishRun(ctx context.Context, runID string, status store.RunStatus, stopReason string, usage store.Usage, errMsg string) error {
	completed := time.Now().UTC()
	// RFC AV: cost is NULL when unpriced (empty currency), distinct from a zero.
	var costArg interface{}
	if usage.CostCurrency != "" {
		costArg = usage.Cost
	}
	fence, fenced := store.LeaseFenceFrom(ctx)
	tag, err := s.pool.Exec(ctx,
		`UPDATE runs SET
			status = $2,
			completed_at = $3,
			stop_reason = $4,
			input_tokens = $5,
			output_tokens = $6,
			cache_creation_tokens = $7,
			cache_read_tokens = $8,
			model = $9,
			provider = $10,
			error = $11,
			cost = $12,
			cost_currency = $13,
			credential_source = $14,
			credential_scope_id = $15,
			result = $17::jsonb,
			cache_write_long_tokens = $19,
			draft = NULL, queued_input = NULL,
			pause_state = 'running'
		 WHERE id = $1 AND status IN ($16, $18)
		   AND ($20::bigint = 0 OR EXISTS (SELECT 1 FROM cluster_leases WHERE name = $21 AND epoch = $20))`,
		runID, string(status), completed, nullableText(stopReason),
		usage.InputTokens, usage.OutputTokens,
		usage.CacheCreationTokens, usage.CacheReadTokens,
		nullableText(usage.Model), nullableText(usage.Provider), nullableText(errMsg),
		costArg, nullableText(usage.CostCurrency),
		nullableText(usage.CredentialSource), nullableText(usage.CredentialScopeID),
		string(store.RunRunning),
		nullableJSONArg(usage.Result),
		string(store.RunQueued),
		usage.CacheWriteLongTokens,
		fence.Epoch, fence.Name, // 0 (the sequence starts at 1): unfenced
	)
	if err != nil {
		return fmt.Errorf("finish run: %w", err)
	}
	if fenced && tag.RowsAffected() == 0 {
		var open bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE id = $1 AND status IN ($2, $3))`,
			runID, string(store.RunRunning), string(store.RunQueued)).Scan(&open); err != nil {
			return fmt.Errorf("finish run: %w", err)
		}
		if open {
			return fmt.Errorf("finish run: %w", store.ErrLeaseLost)
		}
	}
	return nil
}

// RecordCallUsage appends one per-call usage row (RFC AV). Append-only; cost is
// NULL when unpriced (empty currency), distinct from a genuine zero.
func (s *Store) RecordCallUsage(ctx context.Context, row store.TokenUsageRow) error {
	purpose, audioSeconds, err := store.NormalizeUsageRow(row)
	if err != nil {
		return err
	}
	ts := row.TS
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	var costArg interface{}
	if row.CostCurrency != "" {
		costArg = row.Cost
	}
	// One statement, so a call is in the ledger and in its month's counter
	// (usage_counters.go) or in neither.
	_, err = s.pool.Exec(ctx,
		`WITH call AS (INSERT INTO token_usage (
			run_id, session_id, tenant_id, user_id, agent_id, parent_run_id,
			iteration, provider, model, credential_source, credential_scope_id,
			input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens,
			cost, cost_currency, ts,
			duration_ms, ttft_ms, load_ms, prefill_ms, decode_ms, queue_ms,
			purpose, audio_seconds, input_chars, tier, user_tier, function_key,
			cache_write_long_tokens, origin, pieces
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32,$33)
			RETURNING tenant_id, COALESCE(user_id,'') AS user_id,
				input_tokens + output_tokens + cache_creation_tokens + cache_read_tokens AS tokens)
		INSERT INTO usage_counters AS c (month, tenant_id, user_id, replica_id, tokens)
		SELECT $34, tenant_id, user_id, $35, tokens FROM call WHERE tokens > 0
		ON CONFLICT (month, tenant_id, user_id, replica_id)
		DO UPDATE SET tokens = c.tokens + EXCLUDED.tokens, updated_at = now()`,
		row.RunID, nullableText(row.SessionID), row.TenantID, nullableText(row.UserID),
		nullableText(row.AgentID), nullableText(row.ParentRunID),
		row.Iteration, row.Provider, row.Model, row.CredentialSource, row.CredentialScopeID,
		row.InputTokens, row.OutputTokens, row.CacheCreationTokens, row.CacheReadTokens,
		costArg, nullableText(row.CostCurrency), ts,
		nullableMs(row.DurationMs), nullableMs(row.TTFTMs), nullableMs(row.LoadMs),
		nullableMs(row.PrefillMs), nullableMs(row.DecodeMs), nullableMs(row.QueueMs),
		purpose, audioSeconds, row.InputChars, row.Tier, row.UserTier, row.FunctionKey,
		row.CacheWriteLongTokens, row.Origin, row.Pieces,
		usageMonth(ts), s.replicaID,
	)
	if err != nil {
		return fmt.Errorf("record call usage: %w", err)
	}
	return nil
}

// nullableMs stores an unmeasured (0) call-timing field as NULL.
func nullableMs(ms int64) any {
	if ms == 0 {
		return nil
	}
	return ms
}

// RecentCallTimings returns the latest timed per-call rows per (provider, model)
// since the cutoff, oldest first (RFC DT boot seed). See the interface doc.
func (s *Store) RecentCallTimings(ctx context.Context, since time.Time, perModel int) ([]store.TokenUsageRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT run_id, provider, model, input_tokens, output_tokens,
			cache_creation_tokens, cache_read_tokens, ts,
			duration_ms, ttft_ms, load_ms, prefill_ms, decode_ms, queue_ms
		 FROM (
			SELECT *, ROW_NUMBER() OVER (PARTITION BY provider, model ORDER BY ts DESC, id DESC) AS rn
			  FROM token_usage
			 WHERE duration_ms IS NOT NULL AND ts >= $1
		 ) t WHERE rn <= $2
		 ORDER BY ts ASC, id ASC`, since, perModel)
	if err != nil {
		return nil, fmt.Errorf("recent call timings: %w", err)
	}
	defer rows.Close()
	var out []store.TokenUsageRow
	for rows.Next() {
		var r store.TokenUsageRow
		var dur, ttft, load, prefill, decode, queue *int64
		if err := rows.Scan(&r.RunID, &r.Provider, &r.Model, &r.InputTokens, &r.OutputTokens,
			&r.CacheCreationTokens, &r.CacheReadTokens, &r.TS,
			&dur, &ttft, &load, &prefill, &decode, &queue); err != nil {
			return nil, fmt.Errorf("scan call timing: %w", err)
		}
		r.DurationMs, r.TTFTMs, r.LoadMs = derefMs(dur), derefMs(ttft), derefMs(load)
		r.PrefillMs, r.DecodeMs, r.QueueMs = derefMs(prefill), derefMs(decode), derefMs(queue)
		out = append(out, r)
	}
	return out, rows.Err()
}

func derefMs(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// TokenUsageForRun returns all per-call usage rows for a run, oldest first.
func (s *Store) TokenUsageForRun(ctx context.Context, runID string) ([]store.TokenUsageRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT run_id, session_id, tenant_id, user_id, agent_id, parent_run_id,
			iteration, provider, model, credential_source, credential_scope_id,
			input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens,
			cost, cost_currency, ts,
			duration_ms, ttft_ms, load_ms, prefill_ms, decode_ms, queue_ms,
			purpose, audio_seconds, input_chars, tier, user_tier, function_key,
			cache_write_long_tokens, origin, pieces
		 FROM token_usage WHERE run_id = $1 ORDER BY iteration ASC, id ASC`, runID)
	if err != nil {
		return nil, fmt.Errorf("token usage for run: %w", err)
	}
	defer rows.Close()
	var out []store.TokenUsageRow
	for rows.Next() {
		var r store.TokenUsageRow
		var sessionID, userID, agentID, parentRunID, costCurrency *string
		var cost *float64
		var dur, ttft, load, prefill, decode, queue *int64
		if err := rows.Scan(
			&r.RunID, &sessionID, &r.TenantID, &userID, &agentID, &parentRunID,
			&r.Iteration, &r.Provider, &r.Model, &r.CredentialSource, &r.CredentialScopeID,
			&r.InputTokens, &r.OutputTokens, &r.CacheCreationTokens, &r.CacheReadTokens,
			&cost, &costCurrency, &r.TS,
			&dur, &ttft, &load, &prefill, &decode, &queue,
			&r.Purpose, &r.AudioSeconds, &r.InputChars, &r.Tier, &r.UserTier, &r.FunctionKey,
			&r.CacheWriteLongTokens, &r.Origin, &r.Pieces,
		); err != nil {
			return nil, fmt.Errorf("scan token usage: %w", err)
		}
		r.DurationMs, r.TTFTMs, r.LoadMs = derefMs(dur), derefMs(ttft), derefMs(load)
		r.PrefillMs, r.DecodeMs, r.QueueMs = derefMs(prefill), derefMs(decode), derefMs(queue)
		if sessionID != nil {
			r.SessionID = *sessionID
		}
		if userID != nil {
			r.UserID = *userID
		}
		if agentID != nil {
			r.AgentID = *agentID
		}
		if parentRunID != nil {
			r.ParentRunID = *parentRunID
		}
		if cost != nil {
			r.Cost = *cost
		}
		if costCurrency != nil {
			r.CostCurrency = *costCurrency
		}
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
	err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(SUM(cost),0), COALESCE(MAX(cost_currency),''), COUNT(cost)
		 FROM token_usage WHERE run_id = $1`, runID).Scan(&cost, &currency, &priced)
	if err != nil {
		return 0, "", false, fmt.Errorf("run cost summary: %w", err)
	}
	return cost, currency, priced > 0, nil
}

// TokenLimitPut upserts one per-scope token budget (RFC AW). A nil soft/hard
// stores NULL for that tier (unset).
func (s *Store) TokenLimitPut(ctx context.Context, row store.TokenLimitRow) error {
	updatedAt := row.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	_, err := s.pool.Exec(ctx,
		`INSERT INTO token_limits (tenant_id, scope, scope_id, soft_limit, hard_limit, updated_at, updated_by)
		 VALUES ($1,$2,$3,$4,$5,$6,$7)
		 ON CONFLICT (tenant_id, scope, scope_id) DO UPDATE SET
		   soft_limit = EXCLUDED.soft_limit,
		   hard_limit = EXCLUDED.hard_limit,
		   updated_at = EXCLUDED.updated_at,
		   updated_by = EXCLUDED.updated_by`,
		row.TenantID, row.Scope, row.ScopeID, row.SoftLimit, row.HardLimit, updatedAt, row.UpdatedBy,
	)
	if err != nil {
		return fmt.Errorf("token limit put: %w", err)
	}
	return nil
}

// TokenLimitDelete removes a scope's budget (→ unlimited). No-op when absent.
func (s *Store) TokenLimitDelete(ctx context.Context, tenantID, scope, scopeID string) error {
	_, err := s.pool.Exec(ctx,
		`DELETE FROM token_limits WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3`,
		tenantID, scope, scopeID)
	if err != nil {
		return fmt.Errorf("token limit delete: %w", err)
	}
	return nil
}

// TokenLimitsAll returns every token-limit row (RFC AW) for the tracker cache.
func (s *Store) TokenLimitsAll(ctx context.Context) ([]store.TokenLimitRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT tenant_id, scope, scope_id, soft_limit, hard_limit, updated_at, updated_by
		 FROM token_limits`)
	if err != nil {
		return nil, fmt.Errorf("token limits all: %w", err)
	}
	defer rows.Close()
	var out []store.TokenLimitRow
	for rows.Next() {
		var r store.TokenLimitRow
		var soft, hard *int64
		if err := rows.Scan(&r.TenantID, &r.Scope, &r.ScopeID, &soft, &hard, &r.UpdatedAt, &r.UpdatedBy); err != nil {
			return nil, fmt.Errorf("scan token limit: %w", err)
		}
		r.SoftLimit = soft
		r.HardLimit = hard
		out = append(out, r)
	}
	return out, rows.Err()
}

// TokenLimitGet returns one scope's budget.
func (s *Store) TokenLimitGet(ctx context.Context, tenantID, scope, scopeID string) (store.TokenLimitRow, error) {
	r := store.TokenLimitRow{TenantID: tenantID, Scope: scope, ScopeID: scopeID}
	err := s.pool.QueryRow(ctx, `SELECT soft_limit, hard_limit, updated_at, updated_by FROM token_limits
		WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3`, tenantID, scope, scopeID).Scan(&r.SoftLimit, &r.HardLimit, &r.UpdatedAt, &r.UpdatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.TokenLimitRow{}, &store.ErrNotFound{Kind: "token_limit", ID: scope + ":" + scopeID}
	}
	if err != nil {
		return store.TokenLimitRow{}, fmt.Errorf("token limit get: %w", err)
	}
	return r, nil
}

// SnapshotRestoreTokenLimit inserts one budget row keeping its updated_at; a
// row already on (tenant_id, scope, scope_id) is left alone.
func (s *Store) SnapshotRestoreTokenLimit(ctx context.Context, row store.TokenLimitRow) (bool, error) {
	updatedAt := row.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO token_limits (tenant_id, scope, scope_id, soft_limit, hard_limit, updated_at, updated_by)
		 VALUES ($1,$2,$3,$4,$5,$6,$7)
		 ON CONFLICT (tenant_id, scope, scope_id) DO NOTHING`,
		row.TenantID, row.Scope, row.ScopeID, row.SoftLimit, row.HardLimit, updatedAt, row.UpdatedBy,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore token limit: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// UsageCarryRaise keeps max(stored, incoming) for one (tenant, user, month)
// and returns the growth. The placeholder insert guarantees a row exists for
// the FOR UPDATE read to lock, so the growth reported is exact under
// concurrent raises.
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
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("usage carry raise begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx,
		`INSERT INTO usage_carry (tenant_id, user_id, month, tokens, updated_at) VALUES ($1,$2,$3,0,$4)
		 ON CONFLICT (tenant_id, user_id, month) DO NOTHING`,
		row.TenantID, row.UserID, row.Month, updatedAt); err != nil {
		return 0, fmt.Errorf("usage carry raise: %w", err)
	}
	var stored int64
	if err := tx.QueryRow(ctx,
		`SELECT tokens FROM usage_carry WHERE tenant_id = $1 AND user_id = $2 AND month = $3 FOR UPDATE`,
		row.TenantID, row.UserID, row.Month).Scan(&stored); err != nil {
		return 0, fmt.Errorf("usage carry raise read: %w", err)
	}
	if row.Tokens <= stored {
		return 0, nil // a placeholder this call inserted rolls back with the tx
	}
	if _, err := tx.Exec(ctx,
		`UPDATE usage_carry SET tokens = $1, updated_at = $2 WHERE tenant_id = $3 AND user_id = $4 AND month = $5`,
		row.Tokens, updatedAt, row.TenantID, row.UserID, row.Month); err != nil {
		return 0, fmt.Errorf("usage carry raise write: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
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
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO usage_carry (tenant_id, user_id, month, tokens, estimated, updated_at) VALUES ($1,$2,$3,0,$4,$5)
		 ON CONFLICT (tenant_id, user_id, month) DO UPDATE SET estimated = usage_carry.estimated + EXCLUDED.estimated, updated_at = EXCLUDED.updated_at`,
		tenantID, userID, month, tokens, time.Now().UTC()); err != nil {
		return fmt.Errorf("usage estimate add: %w", err)
	}
	return nil
}

// UsageCarryForMonth returns every carry row for one UTC month start.
func (s *Store) UsageCarryForMonth(ctx context.Context, month time.Time) ([]store.UsageCarryRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT tenant_id, user_id, month, tokens, estimated, updated_at FROM usage_carry
		 WHERE month = $1 ORDER BY tenant_id, user_id`, month)
	if err != nil {
		return nil, fmt.Errorf("usage carry for month: %w", err)
	}
	defer rows.Close()
	var out []store.UsageCarryRow
	for rows.Next() {
		var r store.UsageCarryRow
		if err := rows.Scan(&r.TenantID, &r.UserID, &r.Month, &r.Tokens, &r.Estimated, &r.UpdatedAt); err != nil {
			return nil, fmt.Errorf("usage carry for month scan: %w", err)
		}
		r.Month = r.Month.UTC()
		r.UpdatedAt = r.UpdatedAt.UTC()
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
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("retention override put: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `DELETE FROM retention_overrides WHERE until <= $1`, now.UTC()); err != nil {
		return fmt.Errorf("retention override put: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO retention_overrides (tenant_id, agent, until, set_by, created_at) VALUES ($1,$2,$3,$4,$5)
		 ON CONFLICT (tenant_id, agent) DO UPDATE SET until = EXCLUDED.until, set_by = EXCLUDED.set_by, created_at = EXCLUDED.created_at`,
		row.TenantID, row.Agent, row.Until.UTC(), row.SetBy, created.UTC()); err != nil {
		return fmt.Errorf("retention override put: %w", err)
	}
	return tx.Commit(ctx)
}

// RetentionOverrideDelete ends the override for (tenant, agent).
func (s *Store) RetentionOverrideDelete(ctx context.Context, tenantID, agent string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM retention_overrides WHERE tenant_id = $1 AND agent = $2`, tenantID, agent)
	if err != nil {
		return false, fmt.Errorf("retention override delete: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// RetentionOverrideActive reports whether (tenant, agent) has a live override.
func (s *Store) RetentionOverrideActive(ctx context.Context, tenantID, agent string, now time.Time) (bool, error) {
	var n int
	err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM retention_overrides WHERE tenant_id = $1 AND agent = $2 AND until > $3`,
		tenantID, agent, now.UTC()).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("retention override active: %w", err)
	}
	return n > 0, nil
}

// RetentionOverridesActive lists every live override.
func (s *Store) RetentionOverridesActive(ctx context.Context, now time.Time) ([]store.RetentionOverrideRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT tenant_id, agent, until, set_by, created_at FROM retention_overrides
		 WHERE until > $1 ORDER BY tenant_id, agent`, now.UTC())
	if err != nil {
		return nil, fmt.Errorf("retention overrides active: %w", err)
	}
	defer rows.Close()
	var out []store.RetentionOverrideRow
	for rows.Next() {
		var r store.RetentionOverrideRow
		if err := rows.Scan(&r.TenantID, &r.Agent, &r.Until, &r.SetBy, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("retention overrides active scan: %w", err)
		}
		r.Until, r.CreatedAt = r.Until.UTC(), r.CreatedAt.UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

// UsageCarryCountSubject counts one subject's carry rows across every month.
func (s *Store) UsageCarryCountSubject(ctx context.Context, tenantID, userID string) (int, error) {
	var n int
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM usage_carry WHERE tenant_id = $1 AND user_id = $2`,
		tenantID, userID).Scan(&n); err != nil {
		return 0, fmt.Errorf("usage carry count: %w", err)
	}
	return n, nil
}

// UsageCarryDeleteSubject deletes one subject's carry rows across every month.
func (s *Store) UsageCarryDeleteSubject(ctx context.Context, tenantID, userID string) (int, error) {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM usage_carry WHERE tenant_id = $1 AND user_id = $2`, tenantID, userID)
	if err != nil {
		return 0, fmt.Errorf("usage carry delete: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// UsageReport aggregates recent per-call token_usage UNION the compact
// usage_archive rollup (RFC AV Phase 2b), so a pruned window still reports.
// The SQL is store.BuildUsageReportQuery's, shared with sqlite; ts and
// period_start are TIMESTAMPTZ, so times bind as time.Time.
func (s *Store) UsageReport(ctx context.Context, q store.UsageQuery) ([]store.UsageAggregate, error) {
	query, args, err := store.BuildUsageReportQuery(q, pgUsageDialect)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("usage report: %w", err)
	}
	defer rows.Close()
	var out []store.UsageAggregate
	for rows.Next() {
		var a store.UsageAggregate
		var period *time.Time
		if err := rows.Scan(
			&a.TenantID, &a.UserID, &a.Provider, &a.Model, &a.CredentialSource, &a.Purpose,
			&a.Tier, &a.UserTier, &a.AgentID, &a.Class, &a.FunctionKey,
			&a.InputTokens, &a.OutputTokens, &a.CacheCreationTokens, &a.CacheReadTokens, &a.CacheWriteLongTokens,
			&a.Cost, &a.CallCount, &a.UnpricedCalls, &a.AudioSeconds, &a.InputChars, &a.Pieces, &a.Currency, &period,
		); err != nil {
			return nil, fmt.Errorf("scan usage aggregate: %w", err)
		}
		if period != nil {
			a.Period = period.UTC()
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return store.FinishUsageReport(out, q), nil
}

// UsageCallTimings reads the latest timed calls per model for a speed summary;
// the SQL is store.BuildUsageTimingsQuery's, shared with sqlite.
func (s *Store) UsageCallTimings(ctx context.Context, q store.UsageQuery, perModel int) ([]store.TokenUsageRow, error) {
	query, args, err := store.BuildUsageTimingsQuery(q, pgUsageDialect, perModel)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("usage call timings: %w", err)
	}
	defer rows.Close()
	var out []store.TokenUsageRow
	for rows.Next() {
		var r store.TokenUsageRow
		if err := rows.Scan(&r.Provider, &r.Model, &r.OutputTokens, &r.DurationMs, &r.TTFTMs, &r.DecodeMs); err != nil {
			return nil, fmt.Errorf("scan call timing: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// pgUsageDialect is the Postgres half of the shared usage report SQL: bucket
// starts are date_trunc over the UTC wall clock, re-stamped as timestamptz
// (date_trunc's week is ISO, Monday-first). The bucket name is one of the
// validated UsageBucket constants, never caller text.
var pgUsageDialect = store.UsageSQLDialect{
	Placeholder: func(n int) string { return fmt.Sprintf("$%d", n) },
	TimeArg:     func(t time.Time) any { return t },
	Bucket: func(col string, b store.UsageBucket) string {
		return "(date_trunc('" + string(b) + "', " + col + " AT TIME ZONE 'UTC') AT TIME ZONE 'UTC')"
	},
	NoPeriod: "NULL::timestamptz",
}

// RollupAndPruneUsage implements store.Store. The day bucket is computed in UTC
// (date_trunc over ts AT TIME ZONE 'UTC', re-stamped back to timestamptz) so
// period_start is UTC midnight regardless of the session TZ — matching sqlite's
// UTC (ts/nanosPerDay) bucket.
func (s *Store) RollupAndPruneUsage(ctx context.Context, olderThan time.Time) (int, error) {
	pruned := 0
	for {
		var n int
		if err := s.pool.QueryRow(ctx, rollupUsageBatchSQL, olderThan, store.UsageRollupBatch).Scan(&n); err != nil {
			return pruned, fmt.Errorf("rollup usage: %w", err)
		}
		pruned += n
		// A short batch is the end of the backlog, or rows an overlapping
		// rollup took first; that rollup, or the next tick, does the rest.
		if n < store.UsageRollupBatch {
			return pruned, nil
		}
	}
}

// rollupUsageBatchSQL moves one batch, oldest first, and returns its size. One
// statement, so it is one transaction, and the archive is fed from what the
// DELETE returned, never from a second read of the ledger: a row that another
// rollup deleted first, or that was recorded meanwhile, cannot be counted twice
// or deleted uncounted. ARRAY(…) makes the LIMIT run once.
const rollupUsageBatchSQL = `
		WITH batch AS (
			DELETE FROM token_usage
			WHERE id = ANY(ARRAY(SELECT id FROM token_usage WHERE ts < $1 ORDER BY ts LIMIT $2))
			RETURNING *
		), archived AS (
		INSERT INTO usage_archive (period_start, tenant_id, user_id, provider, model, credential_source, purpose, tier, user_tier, function_key, origin,
			input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens, cache_write_long_tokens,
			cost, cost_currency, call_count, unpriced_calls, audio_seconds, input_chars, pieces)
		SELECT date_trunc('day', ts AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' AS period_start, tenant_id, COALESCE(user_id,''), provider, model, credential_source, purpose, tier, user_tier, function_key, origin,
			SUM(input_tokens), SUM(output_tokens), SUM(cache_creation_tokens), SUM(cache_read_tokens), SUM(cache_write_long_tokens),
			SUM(COALESCE(cost,0)), COALESCE(MAX(cost_currency),''),
			COUNT(*), SUM(CASE WHEN cost IS NULL THEN 1 ELSE 0 END), SUM(audio_seconds), SUM(input_chars), SUM(pieces)
		FROM batch
		GROUP BY date_trunc('day', ts AT TIME ZONE 'UTC') AT TIME ZONE 'UTC', tenant_id, COALESCE(user_id,''), provider, model, credential_source, purpose, tier, user_tier, function_key, origin
		ON CONFLICT (period_start, tenant_id, user_id, provider, model, credential_source, purpose, tier, user_tier, function_key, origin) DO UPDATE SET
			input_tokens          = usage_archive.input_tokens + excluded.input_tokens,
			output_tokens         = usage_archive.output_tokens + excluded.output_tokens,
			cache_creation_tokens = usage_archive.cache_creation_tokens + excluded.cache_creation_tokens,
			cache_read_tokens     = usage_archive.cache_read_tokens + excluded.cache_read_tokens,
			cache_write_long_tokens = usage_archive.cache_write_long_tokens + excluded.cache_write_long_tokens,
			cost                  = usage_archive.cost + excluded.cost,
			cost_currency         = CASE WHEN usage_archive.cost_currency = '' THEN excluded.cost_currency ELSE usage_archive.cost_currency END,
			call_count            = usage_archive.call_count + excluded.call_count,
			unpriced_calls        = usage_archive.unpriced_calls + excluded.unpriced_calls,
			audio_seconds         = usage_archive.audio_seconds + excluded.audio_seconds,
			input_chars           = usage_archive.input_chars + excluded.input_chars,
			pieces                = usage_archive.pieces + excluded.pieces
		)
		SELECT COUNT(*) FROM batch`

// PrunableAgedSessions lists sessions where EVERY run is terminal + old (RFC AV
// Phase 2b2). completed_at is TIMESTAMPTZ here. A session qualifies only when it
// has no run in a non-terminal state (running/paused/pausing, by status OR
// pause_state) and its most-recent completed_at is before olderThan — so an aged
// run inside a still-active session is never pruned out from under a
// continuation's whole-session transcript replay.
//
// A PINNED session (sessions.pinned) is never returned — pinning is the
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
		return nil, fmt.Errorf("list prunable sessions: unknown agent match %q", match)
	}
	if match == store.SessionAgentsOnly && len(agents) == 0 {
		// "Only these agents" with no agents selects nothing. Answered here rather
		// than as SQL: `IN ()` is a syntax error, and the alternative reading
		// (skip the clause → every session) is the destructive one.
		return nil, nil
	}
	// Placeholders in this file are numbered BY HAND, so the counter has to
	// advance by exactly the number of names the agent clause consumed or the
	// LIMIT below binds the wrong argument.
	nTerm := len(store.TerminalRunStatuses)
	args := append(store.TerminalRunStatusArgs(), olderThan)
	i := nTerm + 2
	agentCond := agentMatchCond(match, agents, &args, &i)
	args = append(args, limit)
	// The chat's last activity only narrows the search. What allows the delete
	// is read off the runs themselves.
	rows, err := s.pool.Query(ctx,
		`SELECT s.id FROM sessions s
		 CROSS JOIN LATERAL (
			SELECT MAX(completed_at) AS ended,
			       COUNT(*) FILTER (WHERE status NOT IN (`+pgPlaceholders(1, nTerm)+`)
			                           OR pause_state IN ('paused', 'pausing')) AS live
			FROM runs WHERE session_id = s.id) r
		 WHERE NOT s.pinned AND `+s.sessionActivityExpr(ctx)+` < $`+strconv.Itoa(nTerm+1)+`
		   AND r.live = 0 AND r.ended < $`+strconv.Itoa(nTerm+1)+agentCond+`
		 ORDER BY `+s.sessionActivityExpr(ctx)+` ASC
		 LIMIT $`+strconv.Itoa(i),
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("list prunable sessions: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan prunable session id: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// agentMatchCond builds PrunableAgedSessions' authoring-agent narrowing clause,
// appending each name to args and advancing the shared ordinal counter by
// exactly len(agents) — every query in this file numbers its placeholders by
// hand, so a counter that does not move leaves the LIMIT bound to an agent name.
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
func agentMatchCond(match store.SessionAgentMatch, agents []string, args *[]any, i *int) string {
	if match == store.SessionAgentsAny || len(agents) == 0 {
		return ""
	}
	ph := make([]string, len(agents))
	for k, n := range agents {
		ph[k] = fmt.Sprintf("$%d", *i)
		*i++
		*args = append(*args, n)
	}
	op := "IN"
	if match == store.SessionAgentsExcept {
		op = "NOT IN"
	}
	return ` AND s.agent ` + op + ` (` + strings.Join(ph, ", ") + `)`
}

// excludeAgentsCond builds a `col NOT IN ($n, …)` clause for a name set,
// appending each name to args and advancing the shared ordinal counter — every
// query in this file numbers its placeholders by hand, so the counter has to
// move by exactly len(names) or every later clause misnumbers.
//
// Returns "" for an empty set: SQL has no `NOT IN ()`, so the caller must skip
// the clause. Safe as a bare NOT IN because sessions.agent /
// session_embeddings.agent are both NOT NULL — a nullable column would make
// `agent NOT IN (…)` evaluate to NULL and silently drop every unnamed row.
func excludeAgentsCond(col string, names []string, args *[]any, i *int) string {
	if len(names) == 0 {
		return ""
	}
	ph := make([]string, len(names))
	for k, n := range names {
		ph[k] = fmt.Sprintf("$%d", *i)
		*i++
		*args = append(*args, n)
	}
	return col + " NOT IN (" + strings.Join(ph, ", ") + ")"
}

// ConsolidatableSessions lists all-terminal sessions past the composite
// consolidation watermark (RFC BL P2). completed_at is TIMESTAMPTZ here.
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
	var (
		conds = []string{"s.tenant_id = $1"}
		args  = []any{tenantID}
		i     = 2
	)
	if userID != "" {
		conds = append(conds, fmt.Sprintf("s.user_id = $%d", i))
		args = append(args, userID)
		i++
	}
	if agentName != "" {
		conds = append(conds, fmt.Sprintf("s.agent = $%d", i))
		args = append(args, agentName)
		i++
	}
	if c := excludeAgentsCond("s.agent", excludeAgents, &args, &i); c != "" {
		conds = append(conds, c)
	}
	terminal := pgPlaceholders(i, len(store.TerminalRunStatuses))
	args = append(args, store.TerminalRunStatusArgs()...)
	i += len(store.TerminalRunStatuses)

	// A zero watermark means "from the beginning" — drop the composite
	// predicate entirely rather than comparing against a zero timestamp.
	//
	// COLLATE "C" on the session_id tie-break (and on the ORDER BY below) is
	// load-bearing, not decoration. The cursor's second axis is a STRING
	// comparison, and Postgres resolves it under the database collation while
	// SQLite compares bytes — so `en_US.utf8` and BINARY disagree on the same
	// pair of ids, and the shared store contract stopped being a contract. "C"
	// is byte order, which is what SQLite already does, so both backends now
	// consume the same total order. The comparison and the ORDER BY must use the
	// SAME collation as each other too: a cursor whose "strictly after" test
	// disagrees with the order rows arrive in can skip a session or hand one
	// back twice.
	having := ""
	if !afterCompletedAt.IsZero() {
		having = fmt.Sprintf(` AND (MAX(r.completed_at) > $%d
		               OR (MAX(r.completed_at) = $%d AND r.session_id COLLATE "C" > $%d))`, i, i, i+1)
		args = append(args, afterCompletedAt, afterSessionID)
		i += 2
	}
	args = append(args, limit)

	rows, err := s.pool.Query(ctx,
		`SELECT r.session_id, MAX(r.completed_at), s.user_id, s.agent
		 FROM runs r JOIN sessions s ON s.id = r.session_id
		 WHERE `+strings.Join(conds, " AND ")+`
		 GROUP BY r.session_id, s.user_id, s.agent
		 HAVING SUM(CASE WHEN r.status NOT IN (`+terminal+`)
		                   OR r.pause_state IN ('paused', 'pausing')
		                 THEN 1 ELSE 0 END) = 0
		    AND MAX(r.completed_at) IS NOT NULL`+having+`
		 ORDER BY MAX(r.completed_at) ASC, r.session_id COLLATE "C" ASC
		 LIMIT $`+fmt.Sprint(i),
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("list consolidatable sessions: %w", err)
	}
	defer rows.Close()
	var out []store.ConsolidatableSession
	for rows.Next() {
		var (
			row       store.ConsolidatableSession
			completed time.Time
			userIDCol *string
		)
		if err := rows.Scan(&row.SessionID, &completed, &userIDCol, &row.AgentName); err != nil {
			return nil, fmt.Errorf("scan consolidatable session: %w", err)
		}
		row.MaxCompletedAt = completed.UTC()
		if userIDCol != nil {
			row.UserID = *userIDCol
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// SessionSettledAt reports a session's max(completed_at) plus its owning user id,
// tenant-confined (RFC BL P2 watermark authenticity). completed_at is TIMESTAMPTZ
// here; a session with no finished run yields a NULL max → the zero time.
func (s *Store) SessionSettledAt(ctx context.Context, tenantID, sessionID string) (time.Time, string, error) {
	var (
		userID    *string
		completed *time.Time
	)
	// LEFT JOIN so a session with zero runs still produces a row — the caller
	// must be able to tell "exists but unsettled" from "no such session".
	err := s.pool.QueryRow(ctx,
		`SELECT s.user_id, MAX(r.completed_at)
		 FROM sessions s LEFT JOIN runs r ON r.session_id = s.id
		 WHERE s.id = $1 AND s.tenant_id = $2
		 GROUP BY s.id, s.user_id`,
		sessionID, tenantID,
	).Scan(&userID, &completed)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, "", &store.ErrNotFound{Kind: "session", ID: sessionID}
	}
	if err != nil {
		return time.Time{}, "", fmt.Errorf("session settled at: %w", err)
	}
	owner := ""
	if userID != nil {
		owner = *userID
	}
	if completed == nil {
		return time.Time{}, owner, nil
	}
	return completed.UTC(), owner, nil
}

// RunsForSession returns every run in the session (any status), oldest first.
// SessionHasLiveRun implements store.Store. The running clause mirrors
// SweepStaleRuns, read the other way round.
func (s *Store) SessionHasLiveRun(ctx context.Context, sessionID, excludeRunID string, staleBefore time.Time) (bool, error) {
	var one int
	err := s.pool.QueryRow(ctx,
		`SELECT 1 FROM runs
		  WHERE session_id = $1 AND id <> $2
		    AND (
		      (status = $3 AND started_at >= $5)
		      OR (status = $4 AND (
		            COALESCE(pause_state, 'running') IN ('paused', 'pausing')
		            OR (last_heartbeat_at IS NOT NULL AND last_heartbeat_at >= $5)
		            OR (last_heartbeat_at IS NULL AND started_at >= $5)))
		    )
		  LIMIT 1`,
		sessionID, excludeRunID, string(store.RunQueued), string(store.RunRunning), staleBefore.UTC(),
	).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("session has live run: %w", err)
	}
	return true, nil
}

func (s *Store) RunsForSession(ctx context.Context, sessionID string) ([]store.Run, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT r.id, r.session_id, r.status, r.started_at, r.completed_at, r.stop_reason,
		        r.input_tokens, r.output_tokens, r.cache_creation_tokens, r.cache_read_tokens, r.cache_write_long_tokens,
		        r.model, r.provider, r.error,
		        r.agent_id, r.parent_agent_id, r.parent_run_id, r.user_id, r.last_heartbeat_at, r.user_tier,
		        r.agent_def_id, r.pause_state, r.replica_id, r.parent_context, r.idempotency_key, r.delivery_alt_key, r.tenant_id, r.interactive, r.operator_key_restricted, r.isolated, r.credentials_no_user_scope, r.credential_lend, r.lend_eligible, r.retention,
		        r.cost, r.cost_currency, r.credential_source, r.credential_scope_id, r.trace_id,
		        r.run_config::text, r.result::text,
		        s.agent
		 FROM runs r LEFT JOIN sessions s ON r.session_id = s.id
		 WHERE r.session_id = $1
		 ORDER BY r.started_at ASC`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("list runs for session: %w", err)
	}
	defer rows.Close()
	return scanRunRows(rows)
}

// ListSessions returns sessions matching the filter, rolled up with their runs'
// aggregates (RFC BE). Mirrors the SQLite adapter: the aggregation runs in a
// derived subquery so session-level filters narrow the GROUP BY and derived
// filters (status + last-activity window) apply to the aggregate; the count and
// page queries share the exact filtered set. See store.SessionSummary for the
// derived Status + LastActivity semantics.
//
// SUM(bigint) yields NUMERIC in Postgres, so the token/count aggregates are cast
// back to BIGINT (and cost to DOUBLE PRECISION) — otherwise pgx would surface a
// pgtype.Numeric that won't scan into int64/float64.
func (s *Store) ListSessions(ctx context.Context, f store.SessionFilter, limit, offset int) ([]store.SessionSummary, int64, error) {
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
		i     = 1
	)
	if f.TenantID != "" {
		conds = append(conds, fmt.Sprintf("s.tenant_id = $%d", i))
		args = append(args, f.TenantID)
		i++
	}
	if f.UserID != "" {
		conds = append(conds, fmt.Sprintf("s.user_id = $%d", i))
		args = append(args, f.UserID)
		i++
	}
	if f.AgentName != "" {
		conds = append(conds, fmt.Sprintf("s.agent = $%d", i))
		args = append(args, f.AgentName)
		i++
	}
	if c := excludeAgentsCond("s.agent", f.ExcludeAgents, &args, &i); c != "" {
		conds = append(conds, c)
	}
	if !f.IncludeArchived {
		conds = append(conds, "s.archived_at IS NULL")
	}
	if f.IncludePinned {
		conds = append(conds, "s.pinned")
	}
	if f.Tag != "" {
		// Substring match against the JSON-array text. The needle is the tag
		// JSON-encoded (store.EncodeTagMatch) so it matches the stored element
		// byte-for-byte even when the tag contains a quote/backslash (which
		// EncodeTags escapes); its surrounding quotes keep `"q3"` from matching
		// inside `"q3-plan"`; strpos (not LIKE) avoids interpreting `%`/`_`.
		needle, err := store.EncodeTagMatch(f.Tag)
		if err != nil {
			return nil, 0, fmt.Errorf("encode tag filter: %w", err)
		}
		conds = append(conds, fmt.Sprintf("strpos(s.tags, $%d) > 0", i))
		args = append(args, needle)
		i++
	}
	if f.TitleContains != "" {
		conds = append(conds, fmt.Sprintf("strpos(lower(s.title), lower($%d)) > 0", i))
		args = append(args, f.TitleContains)
		i++
	}
	// RFC DI D5: a draft lives in its own session, which is not a chat until
	// the draft starts — leave it out rather than list a "configured" chat.
	if !f.IncludeConfigured {
		conds = append(conds, "NOT EXISTS (SELECT 1 FROM runs rd WHERE rd.session_id = s.id AND rd.status = 'configured')")
	}
	activity := s.sessionActivityExpr(ctx)
	if f.Status != "" {
		conds = append(conds, fmt.Sprintf("%s = $%d", sessionStatusExpr("s.id"), i))
		args = append(args, string(f.Status))
		i++
	}
	if !f.From.IsZero() {
		conds = append(conds, fmt.Sprintf("%s >= $%d", activity, i))
		args = append(args, f.From)
		i++
	}
	if !f.To.IsZero() {
		conds = append(conds, fmt.Sprintf("%s <= $%d", activity, i))
		args = append(args, f.To)
		i++
	}
	if f.Cursor != "" {
		c, err := store.DecodeSessionCursor(f.Cursor)
		if err != nil {
			return nil, 0, err
		}
		conds = append(conds, fmt.Sprintf("(s.pinned, %s, s.id) < ($%d, $%d, $%d)", activity, i, i+1, i+2))
		args = append(args, c.Pinned, c.LastActivity, c.ID)
		i, offset = i+3, 0
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}

	var total int64
	if f.Counts() {
		if err := s.pool.QueryRow(ctx, "SELECT COUNT(*) FROM (SELECT 1 FROM sessions s"+where+f.CountLimitSQL()+") m", args...).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("count sessions: %w", err)
		}
	}

	// The runs are added up for the page's chats only.
	pageArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.pool.Query(ctx, `WITH page AS (
			SELECT s.id, s.tenant_id, s.agent, s.user_id, s.created_at,
			       s.title, s.description, s.tags, s.pinned, s.archived_at, s.summary,
			       `+activity+` AS last_activity
			FROM sessions s`+where+`
			ORDER BY s.pinned DESC, `+activity+` DESC, s.id DESC`+
		fmt.Sprintf(" LIMIT $%d OFFSET $%d", i, i+1)+`
		)
		SELECT p.id, p.tenant_id, p.agent, p.user_id, p.created_at,
		       p.title, p.description, p.tags, p.pinned, p.archived_at, p.summary,
		       r.run_count, r.in_tok, r.out_tok, r.cost, p.last_activity, `+sessionStatusExpr("p.id")+`
		FROM page p
		CROSS JOIN LATERAL (
			SELECT COUNT(*) AS run_count,
			       COALESCE(SUM(input_tokens), 0)::BIGINT AS in_tok,
			       COALESCE(SUM(output_tokens), 0)::BIGINT AS out_tok,
			       COALESCE(SUM(cost), 0)::DOUBLE PRECISION AS cost
			FROM runs WHERE session_id = p.id) r
		ORDER BY p.pinned DESC, p.last_activity DESC, p.id DESC`,
		pageArgs...,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("query sessions: %w", err)
	}
	defer rows.Close()

	out := make([]store.SessionSummary, 0, limit)
	for rows.Next() {
		var (
			ss                       store.SessionSummary
			userID                   *string
			title, description, tags *string
			summary                  *string
			pinned                   bool
			archivedNs               *int64
			runCount                 int64
			createdAt, lastActivity  time.Time
			statusStr                string
		)
		if err := rows.Scan(
			&ss.SessionID, &ss.TenantID, &ss.Agent, &userID, &createdAt,
			&title, &description, &tags, &pinned, &archivedNs, &summary,
			&runCount, &ss.InputTokens, &ss.OutputTokens, &ss.Cost, &lastActivity, &statusStr,
		); err != nil {
			return nil, 0, fmt.Errorf("scan session: %w", err)
		}
		ss.CreatedAt = createdAt
		ss.LastActivity = lastActivity
		ss.RunCount = int(runCount)
		if userID != nil {
			ss.UserID = *userID
		}
		if title != nil {
			ss.Title = *title
		}
		if description != nil {
			ss.Description = *description
		}
		if summary != nil {
			ss.Summary = *summary
		}
		if tags != nil {
			decoded, derr := store.DecodeTags(*tags)
			if derr != nil {
				return nil, 0, fmt.Errorf("decode session tags: %w", derr)
			}
			ss.Tags = decoded
		}
		ss.Pinned = pinned
		ss.Archived = archivedNs != nil
		if statusStr != "" {
			ss.Status = store.RunStatus(statusStr)
		}
		out = append(out, ss)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iter sessions: %w", err)
	}
	return out, total, nil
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
	i := 1
	if p.Title != nil {
		sets = append(sets, fmt.Sprintf("title = $%d", i))
		args = append(args, nullableText(*p.Title))
		i++
	}
	if p.Description != nil {
		sets = append(sets, fmt.Sprintf("description = $%d", i))
		args = append(args, nullableText(*p.Description))
		i++
	}
	if p.Summary != nil {
		// A summary write always stamps summary_updated_at (idempotent recap).
		sets = append(sets, fmt.Sprintf("summary = $%d", i))
		args = append(args, nullableText(*p.Summary))
		i++
		sets = append(sets, fmt.Sprintf("summary_updated_at = $%d", i))
		args = append(args, now)
		i++
	}
	if p.Tags != nil {
		encoded, err := store.EncodeTags(*p.Tags)
		if err != nil {
			return fmt.Errorf("encode session tags: %w", err)
		}
		sets = append(sets, fmt.Sprintf("tags = $%d", i))
		args = append(args, encoded)
		i++
	}
	if p.Pinned != nil {
		sets = append(sets, fmt.Sprintf("pinned = $%d", i))
		args = append(args, *p.Pinned)
		i++
	}
	if p.Archived != nil {
		if *p.Archived {
			sets = append(sets, fmt.Sprintf("archived_at = $%d", i))
			args = append(args, now)
			i++
		} else {
			sets = append(sets, "archived_at = NULL")
		}
	}
	if len(sets) == 0 {
		// Empty patch: still surface ErrNotFound for a missing session.
		_, err := s.GetSession(ctx, sessionID)
		return err
	}
	args = append(args, sessionID)
	tag, err := s.pool.Exec(ctx,
		fmt.Sprintf("UPDATE sessions SET %s WHERE id = $%d", strings.Join(sets, ", "), i), args...)
	if err != nil {
		return fmt.Errorf("set session meta: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return &store.ErrNotFound{Kind: "session", ID: sessionID}
	}
	return nil
}

// DeleteSessionCascade: see the store.Store interface for the contract.
func (s *Store) DeleteSessionCascade(ctx context.Context, sessionID string) error {
	_, err := s.deleteSession(ctx, sessionID, nil)
	return err
}

// DeleteAgedSession: see the store.Store interface for the contract.
func (s *Store) DeleteAgedSession(ctx context.Context, sessionID string, olderThan time.Time) (bool, error) {
	return s.deleteSession(ctx, sessionID, &olderThan)
}

// deleteSession deletes a session with its runs and what is stored about them.
// With agedBefore it is chat retention's delete: only a session still prunable
// at that cutoff goes, and false says it was not.
//
// The session row is locked first, as in DeleteRunSet and for its reason: no run
// can be added to the session between reading its runs and deleting it. Such a
// run would go by the foreign key's cascade, leaving its other rows behind.
func (s *Store) deleteSession(ctx context.Context, sessionID string, agedBefore *time.Time) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin delete-session tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM sessions WHERE id = $1 FOR UPDATE`, sessionID); err != nil {
		return false, fmt.Errorf("delete session: lock: %w", err)
	}
	aged := deleteAll
	if agedBefore != nil {
		aged = deleteAged
		// A statement of its own, after the lock: its snapshot then holds every
		// run and pin committed before the lock was granted. One row always: with
		// no run, or a pinned or missing session, it says no.
		nTerm := len(store.TerminalRunStatuses)
		args := append(store.TerminalRunStatusArgs(), *agedBefore, sessionID)
		id := "$" + strconv.Itoa(nTerm+2)
		var still bool
		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*) > 0
			    AND COALESCE(SUM(CASE WHEN status NOT IN (`+pgPlaceholders(1, nTerm)+`)
			                            OR pause_state IN ('paused', 'pausing')
			                          THEN 1 ELSE 0 END), 0) = 0
			    AND COALESCE(MAX(completed_at) < $`+strconv.Itoa(nTerm+1)+`, FALSE)
			   FROM runs WHERE session_id = `+id+`
			    AND EXISTS (SELECT 1 FROM sessions WHERE id = `+id+` AND NOT pinned)`, args...).Scan(&still); err != nil {
			return false, fmt.Errorf("delete aged session: check: %w", err)
		}
		if !still {
			return false, nil
		}
	}
	rows, err := tx.Query(ctx, `SELECT id FROM runs WHERE session_id = $1`, sessionID)
	if err != nil {
		return false, fmt.Errorf("delete session: list runs: %w", err)
	}
	runIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, fmt.Errorf("delete session: list runs: %w", err)
	}
	var counts store.RunSetDeletion
	if err := deleteRunRows(ctx, tx, aged, runIDs, &counts); err != nil {
		return false, fmt.Errorf("delete session: %w", err)
	}
	if err := deleteSessionRows(ctx, tx, aged, []string{sessionID}, &counts); err != nil {
		return false, fmt.Errorf("delete session: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("delete session: commit: %w", err)
	}
	return true, nil
}

// GetTranscript returns every event for the session, ordered by seq.
// Empty slice (not error) when the session has no events yet.
func (s *Store) GetTranscript(ctx context.Context, sessionID string) ([]store.Event, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT seq, session_id, run_id, ts, type, payload
		 FROM events WHERE session_id = $1 ORDER BY seq ASC`, sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("query transcript: %w", err)
	}
	defer rows.Close()

	out := []store.Event{}
	for rows.Next() {
		var (
			ev store.Event
			ts time.Time
		)
		if err := rows.Scan(&ev.Seq, &ev.SessionID, &ev.RunID, &ts, &ev.Type, &ev.Payload); err != nil {
			return nil, fmt.Errorf("scan event: %w", err)
		}
		ev.Timestamp = ts
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iter transcript: %w", err)
	}
	return out, nil
}

// TranscriptRows implements store.Store.
func (s *Store) TranscriptRows(ctx context.Context, sessionID string, q store.TranscriptQuery) ([]store.Event, error) {
	return sqlshared.TranscriptRows(ctx, s.shared(), sessionID, q)
}

// GetRunEventsSince returns a run's events with seq > afterSeq, ordered by seq
// ascending, capped at limit. Incremental run-scoped read for the interactive
// SSE tail. Index hint: events_by_run_seq (run_id, seq) from migration 0015.
func (s *Store) GetRunEventsSince(ctx context.Context, runID string, afterSeq int64, limit int) ([]store.Event, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.pool.Query(ctx,
		`SELECT seq, session_id, run_id, ts, type, payload
		 FROM events WHERE run_id = $1 AND seq > $2 ORDER BY seq ASC LIMIT $3`,
		runID, afterSeq, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("query run events: %w", err)
	}
	defer rows.Close()

	out := []store.Event{}
	for rows.Next() {
		var (
			ev store.Event
			ts time.Time
		)
		if err := rows.Scan(&ev.Seq, &ev.SessionID, &ev.RunID, &ts, &ev.Type, &ev.Payload); err != nil {
			return nil, fmt.Errorf("scan run event: %w", err)
		}
		ev.Timestamp = ts
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iter run events: %w", err)
	}
	return out, nil
}

// GetLastEventForRun returns the latest event by seq for the given
// run. Index hint: events_by_run_seq (added in migration 0015).
func (s *Store) GetLastEventForRun(ctx context.Context, runID string) (store.Event, error) {
	var (
		ev store.Event
		ts time.Time
	)
	err := s.pool.QueryRow(ctx,
		`SELECT seq, session_id, run_id, ts, type, payload
		 FROM events WHERE run_id = $1 ORDER BY seq DESC LIMIT 1`,
		runID,
	).Scan(&ev.Seq, &ev.SessionID, &ev.RunID, &ts, &ev.Type, &ev.Payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Event{}, &store.ErrNotFound{Kind: "event", ID: runID}
	}
	if err != nil {
		return store.Event{}, fmt.Errorf("get last event for run: %w", err)
	}
	ev.Timestamp = ts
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
	var (
		ev store.Event
		ts time.Time
	)
	err := s.pool.QueryRow(ctx,
		`SELECT seq, session_id, run_id, ts, type, payload
		 FROM events WHERE run_id = $1 AND seq < $2 AND type = ANY($3)
		 ORDER BY seq DESC LIMIT 1`,
		runID, beforeSeq, types,
	).Scan(&ev.Seq, &ev.SessionID, &ev.RunID, &ts, &ev.Type, &ev.Payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Event{}, &store.ErrNotFound{Kind: "event", ID: runID}
	}
	if err != nil {
		return store.Event{}, fmt.Errorf("get last event of types for run: %w", err)
	}
	ev.Timestamp = ts
	return ev, nil
}

// ListEvents serves the v0.8.21 /v1/_events audit endpoint. Same
// filter semantics as the SQLite adapter; uses $N placeholders and
// numeric args. Index hint: events_by_ts / events_by_type_ts (added
// in migration 0014).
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
		i     = 1
	)
	// Columns are qualified with the `events.` table name so the optional
	// sessions JOIN below stays unambiguous (valid with or without the JOIN).
	if filter.Type != "" {
		conds = append(conds, fmt.Sprintf("events.type = $%d", i))
		args = append(args, filter.Type)
		i++
	}
	if !filter.From.IsZero() {
		conds = append(conds, fmt.Sprintf("events.ts >= $%d", i))
		args = append(args, filter.From)
		i++
	}
	if !filter.To.IsZero() {
		conds = append(conds, fmt.Sprintf("events.ts <= $%d", i))
		args = append(args, filter.To)
		i++
	}
	// RFC AS: tenant-scope via the owning session. events has no tenant column,
	// but events.session_id is NOT NULL → sessions.tenant_id is the event's
	// tenant. Empty TenantID = no filter (all tenants — the admin view).
	from := "events"
	if filter.TenantID != "" || filter.UserID != "" {
		from = "events JOIN sessions ON sessions.id = events.session_id"
	}
	if filter.TenantID != "" {
		conds = append(conds, fmt.Sprintf("sessions.tenant_id = $%d", i))
		args = append(args, filter.TenantID)
		i++
	}
	if filter.UserID != "" {
		conds = append(conds, fmt.Sprintf("sessions.user_id = $%d", i))
		args = append(args, filter.UserID)
		i++
	}
	if filter.Cursor != "" {
		c, err := store.DecodeEventCursor(filter.Cursor)
		if err != nil {
			return nil, 0, err
		}
		conds = append(conds, fmt.Sprintf("(events.ts, events.seq) < ($%d, $%d)", i, i+1))
		args = append(args, c.Timestamp, c.Seq)
		i, offset = i+2, 0
	}
	where := ""
	if len(conds) > 0 {
		where = "WHERE " + strings.Join(conds, " AND ")
	}

	var total int64
	if filter.Counts() {
		if err := s.pool.QueryRow(ctx, "SELECT COUNT(*) FROM (SELECT 1 FROM "+from+" "+where+filter.CountLimitSQL()+") m", args...).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("count events: %w", err)
		}
	}

	args = append(args, limit, offset)
	rows, err := s.pool.Query(ctx,
		"SELECT events.seq, events.session_id, events.run_id, events.ts, events.type, events.payload FROM "+from+" "+where+
			fmt.Sprintf(" ORDER BY events.ts DESC, events.seq DESC LIMIT $%d OFFSET $%d", i, i+1),
		args...,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("query events: %w", err)
	}
	defer rows.Close()

	out := make([]store.Event, 0, limit)
	for rows.Next() {
		var (
			ev store.Event
			ts time.Time
		)
		if err := rows.Scan(&ev.Seq, &ev.SessionID, &ev.RunID, &ts, &ev.Type, &ev.Payload); err != nil {
			return nil, 0, fmt.Errorf("scan event: %w", err)
		}
		ev.Timestamp = ts
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iter events: %w", err)
	}
	return out, total, nil
}

// GetRunByAgentID returns the most recently started run with the given
// agent_id. Empty agentID short-circuits to ErrNotFound (callers don't
// have to pre-check, matching SQLite adapter behaviour).
func (s *Store) GetRunByAgentID(ctx context.Context, agentID string) (store.Run, error) {
	if agentID == "" {
		return store.Run{}, &store.ErrNotFound{Kind: "run", ID: agentID}
	}
	row := s.pool.QueryRow(ctx,
		`SELECT r.id, r.session_id, r.status, r.started_at, r.completed_at, r.stop_reason,
		        r.input_tokens, r.output_tokens, r.cache_creation_tokens, r.cache_read_tokens, r.cache_write_long_tokens,
		        r.model, r.provider, r.error,
		        r.agent_id, r.parent_agent_id, r.parent_run_id, r.user_id, r.last_heartbeat_at, r.user_tier,
		        r.agent_def_id, r.pause_state, r.replica_id, r.parent_context, r.idempotency_key, r.delivery_alt_key, r.tenant_id, r.interactive, r.operator_key_restricted, r.isolated, r.credentials_no_user_scope, r.credential_lend, r.lend_eligible, r.retention,
		        r.cost, r.cost_currency, r.credential_source, r.credential_scope_id, r.trace_id,
		        r.run_config::text, r.result::text,
		        s.agent
		 FROM runs r LEFT JOIN sessions s ON r.session_id = s.id
		 WHERE r.agent_id = $1 ORDER BY r.started_at DESC LIMIT 1`, agentID,
	)
	r, err := scanRun(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.Run{}, &store.ErrNotFound{Kind: "run", ID: agentID}
		}
		return store.Run{}, fmt.Errorf("get run by agent_id: %w", err)
	}
	return r, nil
}

// RunByIdempotencyKey returns the run created with the given RFC H
// Decision 10 idempotency key. An empty key short-circuits to
// (Run{}, false, nil); a key with no matching row returns the same. The
// runs_idempotency_key partial unique index guarantees at most one
// match.
func (s *Store) RunByIdempotencyKey(ctx context.Context, key string) (store.Run, bool, error) {
	if key == "" {
		return store.Run{}, false, nil
	}
	row := s.pool.QueryRow(ctx,
		`SELECT r.id, r.session_id, r.status, r.started_at, r.completed_at, r.stop_reason,
		        r.input_tokens, r.output_tokens, r.cache_creation_tokens, r.cache_read_tokens, r.cache_write_long_tokens,
		        r.model, r.provider, r.error,
		        r.agent_id, r.parent_agent_id, r.parent_run_id, r.user_id, r.last_heartbeat_at, r.user_tier,
		        r.agent_def_id, r.pause_state, r.replica_id, r.parent_context, r.idempotency_key, r.delivery_alt_key, r.tenant_id, r.interactive, r.operator_key_restricted, r.isolated, r.credentials_no_user_scope, r.credential_lend, r.lend_eligible, r.retention,
		        r.cost, r.cost_currency, r.credential_source, r.credential_scope_id, r.trace_id,
		        r.run_config::text, r.result::text,
		        s.agent
		 FROM runs r LEFT JOIN sessions s ON r.session_id = s.id
		 WHERE r.idempotency_key = $1 LIMIT 1`, key,
	)
	r, err := scanRun(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.Run{}, false, nil
		}
		return store.Run{}, false, fmt.Errorf("run by idempotency_key: %w", err)
	}
	return r, true, nil
}

// RunByDeliveryKeys returns the earliest-started run whose idempotency_key
// or delivery_alt_key is one of keys (see store.Store). Each column has a
// partial unique index the = ANY terms can use.
func (s *Store) RunByDeliveryKeys(ctx context.Context, keys []string) (store.Run, bool, error) {
	nonEmpty := make([]string, 0, len(keys))
	for _, k := range keys {
		if k != "" {
			nonEmpty = append(nonEmpty, k)
		}
	}
	if len(nonEmpty) == 0 {
		return store.Run{}, false, nil
	}
	row := s.pool.QueryRow(ctx,
		`SELECT r.id, r.session_id, r.status, r.started_at, r.completed_at, r.stop_reason,
		        r.input_tokens, r.output_tokens, r.cache_creation_tokens, r.cache_read_tokens, r.cache_write_long_tokens,
		        r.model, r.provider, r.error,
		        r.agent_id, r.parent_agent_id, r.parent_run_id, r.user_id, r.last_heartbeat_at, r.user_tier,
		        r.agent_def_id, r.pause_state, r.replica_id, r.parent_context, r.idempotency_key, r.delivery_alt_key, r.tenant_id, r.interactive, r.operator_key_restricted, r.isolated, r.credentials_no_user_scope, r.credential_lend, r.lend_eligible, r.retention,
		        r.cost, r.cost_currency, r.credential_source, r.credential_scope_id, r.trace_id,
		        r.run_config::text, r.result::text,
		        s.agent
		 FROM runs r LEFT JOIN sessions s ON r.session_id = s.id
		 WHERE r.idempotency_key = ANY($1) OR r.delivery_alt_key = ANY($1)
		 ORDER BY r.started_at ASC, r.id ASC LIMIT 1`, nonEmpty,
	)
	r, err := scanRun(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.Run{}, false, nil
		}
		return store.Run{}, false, fmt.Errorf("run by delivery keys: %w", err)
	}
	return r, true, nil
}

// GetRun returns one row by run_id (the primary key on runs).
func (s *Store) GetRun(ctx context.Context, runID string) (store.Run, error) {
	if runID == "" {
		return store.Run{}, &store.ErrNotFound{Kind: "run", ID: runID}
	}
	row := s.pool.QueryRow(ctx,
		`SELECT r.id, r.session_id, r.status, r.started_at, r.completed_at, r.stop_reason,
		        r.input_tokens, r.output_tokens, r.cache_creation_tokens, r.cache_read_tokens, r.cache_write_long_tokens,
		        r.model, r.provider, r.error,
		        r.agent_id, r.parent_agent_id, r.parent_run_id, r.user_id, r.last_heartbeat_at, r.user_tier,
		        r.agent_def_id, r.pause_state, r.replica_id, r.parent_context, r.idempotency_key, r.delivery_alt_key, r.tenant_id, r.interactive, r.operator_key_restricted, r.isolated, r.credentials_no_user_scope, r.credential_lend, r.lend_eligible, r.retention,
		        r.cost, r.cost_currency, r.credential_source, r.credential_scope_id, r.trace_id,
		        r.run_config::text, r.result::text,
		        s.agent
		 FROM runs r LEFT JOIN sessions s ON r.session_id = s.id
		 WHERE r.id = $1`, runID,
	)
	r, err := scanRun(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.Run{}, &store.ErrNotFound{Kind: "run", ID: runID}
		}
		return store.Run{}, fmt.Errorf("get run: %w", err)
	}
	return r, nil
}

// ListUsers returns one row per distinct user_id with summary stats.
// Drives the v0.7.3 Web UI user picker. Mirrors the SQLite shape so
// behaviour is identical across backends.
func (s *Store) ListUsers(ctx context.Context, tenantID string) ([]store.UserSummary, error) {
	// tenantID "" = all tenants; otherwise scope to the denormalised
	// runs.tenant_id (RFC L per-tenant workspace + super-admin focus).
	q := `
		SELECT
			user_id,
			COUNT(*) FILTER (WHERE status = 'running') AS running_count,
			COUNT(*) AS total_count,
			MAX(started_at) AS last_started_at
		FROM runs
		WHERE user_id IS NOT NULL AND user_id != ''`
	args := []any{}
	if tenantID != "" {
		q += ` AND tenant_id = $1`
		args = append(args, tenantID)
	}
	q += `
		GROUP BY user_id
		ORDER BY last_started_at DESC
		LIMIT 200`
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.UserSummary
	for rows.Next() {
		var u store.UserSummary
		if err := rows.Scan(&u.UserID, &u.RunningCount, &u.TotalCount, &u.LastStartedAt); err != nil {
			return nil, err
		}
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
	where := `r.user_id = $1`
	args := []any{userID}
	if tenantID != "" {
		args = append(args, tenantID)
		where += fmt.Sprintf(` AND r.tenant_id = $%d`, len(args))
	}
	if in := store.RunStatusFilter(statuses); len(in) > 0 {
		args = append(args, in)
		where += fmt.Sprintf(` AND r.status = ANY($%d)`, len(args))
	}
	if cursor != "" {
		before, beforeID, err := store.DecodeRunCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		args = append(args, before, beforeID)
		where += fmt.Sprintf(` AND (r.started_at, r.id) < ($%d, $%d)`, len(args)-1, len(args))
	}
	// One extra row says whether another page follows.
	args = append(args, limit+1)
	rows, err := s.pool.Query(ctx,
		`SELECT r.id, r.session_id, r.status, r.started_at, r.completed_at, r.stop_reason,
		        r.input_tokens, r.output_tokens, r.cache_creation_tokens, r.cache_read_tokens, r.cache_write_long_tokens,
		        r.model, r.provider, r.error,
		        r.agent_id, r.parent_agent_id, r.parent_run_id, r.user_id, r.last_heartbeat_at, r.user_tier,
		        r.agent_def_id, r.pause_state, r.replica_id, r.parent_context, r.idempotency_key, r.delivery_alt_key, r.tenant_id, r.interactive, r.operator_key_restricted, r.isolated, r.credentials_no_user_scope, r.credential_lend, r.lend_eligible, r.retention,
		        r.cost, r.cost_currency, r.credential_source, r.credential_scope_id, r.trace_id,
		        r.run_config::text, r.result::text,
		        s.agent
		 FROM runs r LEFT JOIN sessions s ON r.session_id = s.id
		 WHERE `+where+`
		 ORDER BY r.started_at DESC, r.id DESC LIMIT $`+fmt.Sprint(len(args)), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list runs by user: %w", err)
	}
	defer rows.Close()
	out, err := scanRunRows(rows)
	if err != nil {
		return nil, "", fmt.Errorf("list runs by user: %w", err)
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
			args = append(args, eq.value)
			where += fmt.Sprintf(` AND r.%s = $%d`, eq.column, len(args))
		}
	}
	if f.UserID != "" {
		args = append(args, f.UserID)
		who := fmt.Sprintf(`r.user_id = $%d`, len(args))
		for _, l := range f.OrLabels {
			switch {
			case l.Name == "":
				who += ` OR r.walk_labels IS NOT NULL`
			case l.Value == "":
				args = append(args, l.Name)
				who += fmt.Sprintf(` OR jsonb_exists(r.walk_labels, $%d)`, len(args))
			default:
				want, err := json.Marshal(map[string]string{l.Name: l.Value})
				if err != nil {
					return nil, "", err
				}
				args = append(args, string(want))
				who += fmt.Sprintf(` OR r.walk_labels @> $%d::jsonb`, len(args))
			}
		}
		where += ` AND (` + who + `)`
	}
	if len(f.Labels) > 0 {
		want, err := json.Marshal(f.Labels)
		if err != nil {
			return nil, "", err
		}
		args = append(args, string(want))
		where += fmt.Sprintf(` AND r.walk_labels @> $%d::jsonb`, len(args))
	}
	for _, eq := range []struct{ key, value string }{
		{"chunk_id", f.BoardChunkID}, {"scope", f.BoardScope},
	} {
		if eq.value != "" {
			args = append(args, eq.value)
			where += fmt.Sprintf(` AND r.run_config->'team'->'board'->>'%s' = $%d`, eq.key, len(args))
		}
	}
	if in := store.RunStatusFilter(f.Statuses); len(in) > 0 {
		args = append(args, in)
		where += fmt.Sprintf(` AND r.status = ANY($%d)`, len(args))
	}
	if cursor != "" {
		before, beforeID, err := store.DecodeRunCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		args = append(args, before, beforeID)
		where += fmt.Sprintf(` AND (r.started_at, r.id) < ($%d, $%d)`, len(args)-1, len(args))
	}
	// One extra row says whether another page follows.
	args = append(args, limit+1)
	rows, err := s.pool.Query(ctx,
		`SELECT r.id, r.session_id, r.status, r.started_at, r.completed_at, r.stop_reason,
		        r.input_tokens, r.output_tokens, r.cache_creation_tokens, r.cache_read_tokens, r.cache_write_long_tokens,
		        r.model, r.provider, r.error,
		        r.agent_id, r.parent_agent_id, r.parent_run_id, r.user_id, r.last_heartbeat_at, r.user_tier,
		        r.agent_def_id, r.pause_state, r.replica_id, r.parent_context, r.idempotency_key, r.delivery_alt_key, r.tenant_id, r.interactive, r.operator_key_restricted, r.isolated, r.credentials_no_user_scope, r.credential_lend, r.lend_eligible, r.retention,
		        r.cost, r.cost_currency, r.credential_source, r.credential_scope_id, r.trace_id,
		        r.run_config::text, r.result::text,
		        s.agent
		 FROM runs r LEFT JOIN sessions s ON r.session_id = s.id
		 WHERE `+where+`
		 ORDER BY r.started_at DESC, r.id DESC LIMIT $`+fmt.Sprint(len(args)), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list walks: %w", err)
	}
	defer rows.Close()
	out, err := scanRunRows(rows)
	if err != nil {
		return nil, "", fmt.Errorf("list walks: %w", err)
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
	rows, err := s.pool.Query(ctx,
		`SELECT r.id, r.session_id, r.status, r.started_at, r.completed_at, r.stop_reason,
		        r.input_tokens, r.output_tokens, r.cache_creation_tokens, r.cache_read_tokens, r.cache_write_long_tokens,
		        r.model, r.provider, r.error,
		        r.agent_id, r.parent_agent_id, r.parent_run_id, r.user_id, r.last_heartbeat_at, r.user_tier,
		        r.agent_def_id, r.pause_state, r.replica_id, r.parent_context, r.idempotency_key, r.delivery_alt_key, r.tenant_id, r.interactive, r.operator_key_restricted, r.isolated, r.credentials_no_user_scope, r.credential_lend, r.lend_eligible, r.retention,
		        r.cost, r.cost_currency, r.credential_source, r.credential_scope_id, r.trace_id,
		        r.run_config::text, r.result::text,
		        s.agent
		 FROM runs r LEFT JOIN sessions s ON r.session_id = s.id
		 WHERE (r.id = ANY($1) OR r.walk_id = ANY($1)) AND r.status = $2
		 ORDER BY r.started_at ASC, r.id ASC LIMIT $3`, walkIDs, string(store.RunRunning), limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("list running runs of walks: %w", err)
	}
	defer rows.Close()
	out, err := scanRunRows(rows)
	if err != nil {
		return nil, false, fmt.Errorf("list running runs of walks: %w", err)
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
	// Two index lookups OR-ed: the walk's own run by primary key, its members
	// by runs_by_walk.
	where := `(r.id = $1 OR r.walk_id = $1)`
	args := []any{walkID}
	if tenantID != "" {
		args = append(args, tenantID)
		where += fmt.Sprintf(` AND r.tenant_id = $%d`, len(args))
	}
	if cursor != "" {
		after, afterID, err := store.DecodeRunCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		args = append(args, after, afterID)
		where += fmt.Sprintf(` AND (r.started_at, r.id) > ($%d, $%d)`, len(args)-1, len(args))
	}
	// One extra row says whether another page follows.
	args = append(args, limit+1)
	rows, err := s.pool.Query(ctx,
		`SELECT r.id, r.session_id, r.status, r.started_at, r.completed_at, r.stop_reason,
		        r.input_tokens, r.output_tokens, r.cache_creation_tokens, r.cache_read_tokens, r.cache_write_long_tokens,
		        r.model, r.provider, r.error,
		        r.agent_id, r.parent_agent_id, r.parent_run_id, r.user_id, r.last_heartbeat_at, r.user_tier,
		        r.agent_def_id, r.pause_state, r.replica_id, r.parent_context, r.idempotency_key, r.delivery_alt_key, r.tenant_id, r.interactive, r.operator_key_restricted, r.isolated, r.credentials_no_user_scope, r.credential_lend, r.lend_eligible, r.retention,
		        r.cost, r.cost_currency, r.credential_source, r.credential_scope_id, r.trace_id,
		        r.run_config::text, r.result::text,
		        s.agent
		 FROM runs r LEFT JOIN sessions s ON r.session_id = s.id
		 WHERE `+where+`
		 ORDER BY r.started_at ASC, r.id ASC LIMIT $`+fmt.Sprint(len(args)), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list runs by walk: %w", err)
	}
	defer rows.Close()
	out, err := scanRunRows(rows)
	if err != nil {
		return nil, "", fmt.Errorf("list runs by walk: %w", err)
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
	where := `r.parent_run_id = $1`
	args := []any{parentRunID}
	if tenantID != "" {
		args = append(args, tenantID)
		where += fmt.Sprintf(` AND r.tenant_id = $%d`, len(args))
	}
	if cursor != "" {
		after, afterID, err := store.DecodeRunCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		args = append(args, after, afterID)
		where += fmt.Sprintf(` AND (r.started_at, r.id) > ($%d, $%d)`, len(args)-1, len(args))
	}
	// One extra row says whether another page follows.
	args = append(args, limit+1)
	rows, err := s.pool.Query(ctx,
		`SELECT r.id, r.session_id, r.status, r.started_at, r.completed_at, r.stop_reason,
		        r.input_tokens, r.output_tokens, r.cache_creation_tokens, r.cache_read_tokens, r.cache_write_long_tokens,
		        r.model, r.provider, r.error,
		        r.agent_id, r.parent_agent_id, r.parent_run_id, r.user_id, r.last_heartbeat_at, r.user_tier,
		        r.agent_def_id, r.pause_state, r.replica_id, r.parent_context, r.idempotency_key, r.delivery_alt_key, r.tenant_id, r.interactive, r.operator_key_restricted, r.isolated, r.credentials_no_user_scope, r.credential_lend, r.lend_eligible, r.retention,
		        r.cost, r.cost_currency, r.credential_source, r.credential_scope_id, r.trace_id,
		        r.run_config::text, r.result::text,
		        s.agent
		 FROM runs r LEFT JOIN sessions s ON r.session_id = s.id
		 WHERE `+where+`
		 ORDER BY r.started_at ASC, r.id ASC LIMIT $`+fmt.Sprint(len(args)), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list child runs: %w", err)
	}
	defer rows.Close()
	out, err := scanRunRows(rows)
	if err != nil {
		return nil, "", fmt.Errorf("list child runs: %w", err)
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[len(out)-1]
		next = store.EncodeRunCursor(last.StartedAt, last.ID)
	}
	return out, next, nil
}

// ListRunsByParentAgentID returns the direct children of the given
// parent. Recursion to grandchildren is the caller's responsibility —
// keeping the SQL flat keeps the indexes simple.
func (s *Store) ListRunsByParentAgentID(ctx context.Context, parentAgentID string) ([]store.Run, error) {
	if parentAgentID == "" {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT r.id, r.session_id, r.status, r.started_at, r.completed_at, r.stop_reason,
		        r.input_tokens, r.output_tokens, r.cache_creation_tokens, r.cache_read_tokens, r.cache_write_long_tokens,
		        r.model, r.provider, r.error,
		        r.agent_id, r.parent_agent_id, r.parent_run_id, r.user_id, r.last_heartbeat_at, r.user_tier,
		        r.agent_def_id, r.pause_state, r.replica_id, r.parent_context, r.idempotency_key, r.delivery_alt_key, r.tenant_id, r.interactive, r.operator_key_restricted, r.isolated, r.credentials_no_user_scope, r.credential_lend, r.lend_eligible, r.retention,
		        r.cost, r.cost_currency, r.credential_source, r.credential_scope_id, r.trace_id,
		        r.run_config::text, r.result::text,
		        s.agent
		 FROM runs r LEFT JOIN sessions s ON r.session_id = s.id
		 WHERE r.parent_agent_id = $1
		 ORDER BY r.started_at ASC`, parentAgentID,
	)
	if err != nil {
		return nil, fmt.Errorf("list runs by parent: %w", err)
	}
	defer rows.Close()
	return scanRunRows(rows)
}

// ListRunsByParentRunID returns the runs whose parent_run_id matches: a
// run's direct children, including a team walk's members, which name the
// walk as their parent run but its starter as their parent agent.
func (s *Store) ListRunsByParentRunID(ctx context.Context, parentRunID string) ([]store.Run, error) {
	if parentRunID == "" {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT r.id, r.session_id, r.status, r.started_at, r.completed_at, r.stop_reason,
		        r.input_tokens, r.output_tokens, r.cache_creation_tokens, r.cache_read_tokens, r.cache_write_long_tokens,
		        r.model, r.provider, r.error,
		        r.agent_id, r.parent_agent_id, r.parent_run_id, r.user_id, r.last_heartbeat_at, r.user_tier,
		        r.agent_def_id, r.pause_state, r.replica_id, r.parent_context, r.idempotency_key, r.delivery_alt_key, r.tenant_id, r.interactive, r.operator_key_restricted, r.isolated, r.credentials_no_user_scope, r.credential_lend, r.lend_eligible, r.retention,
		        r.cost, r.cost_currency, r.credential_source, r.credential_scope_id, r.trace_id,
		        r.run_config::text, r.result::text,
		        s.agent
		 FROM runs r LEFT JOIN sessions s ON r.session_id = s.id
		 WHERE r.parent_run_id = $1
		 ORDER BY r.started_at ASC`, parentRunID,
	)
	if err != nil {
		return nil, fmt.Errorf("list runs by parent run: %w", err)
	}
	defer rows.Close()
	return scanRunRows(rows)
}

// UpdateHeartbeat advances last_heartbeat_at on a running run. The
// status='running' guard prevents a late heartbeat from un-finalising a
// terminal run (which would corrupt the sweeper's stale-row detection).
func (s *Store) UpdateHeartbeat(ctx context.Context, runID string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE runs SET last_heartbeat_at = $2
		 WHERE id = $1 AND status = $3`,
		runID, time.Now().UTC(), string(store.RunRunning),
	)
	if err != nil {
		return fmt.Errorf("update heartbeat: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return store.ErrRunNotRunning
	}
	return nil
}

// sweepStaleRunsSQL spells the status as a literal, not a parameter: the
// partial index runs_running serves only a query whose text implies its WHERE.
const sweepStaleRunsSQL = `UPDATE runs SET
	status = $1,
	completed_at = $2,
	error = $3,
	stop_reason = $4
 WHERE status = 'running'
   -- F42 / RFC X Phase 2: a paused/pausing run is INTENTIONALLY parked
   -- (no heartbeat by design), not crashed — never sweep it stale. A
   -- snapshotted+restored paused run carries an old started_at + NULL
   -- heartbeat; without this guard the sweeper would kill it before
   -- resume re-dispatches it.
   AND COALESCE(pause_state, 'running') NOT IN ('paused', 'pausing')
   AND (
	 (last_heartbeat_at IS NOT NULL AND last_heartbeat_at < $5)
	 OR (last_heartbeat_at IS NULL AND started_at < $5)
   )`

// SweepStaleRuns implements store.Store. Runs whose last_heartbeat_at
// is older than cutoff (or whose started_at is older than cutoff and
// who never heartbeated) are flipped to status="failed" with
// error="heartbeat timeout". Single atomic UPDATE so concurrent
// sweepers — including a future multi-replica deployment — race
// correctly.
func (s *Store) SweepStaleRuns(ctx context.Context, cutoff time.Time) (int, error) {
	cutoffUTC := cutoff.UTC()
	completed := time.Now().UTC()
	tag, err := s.pool.Exec(ctx,
		sweepStaleRunsSQL,
		string(store.RunFailed), completed,
		"heartbeat timeout", "heartbeat_timeout",
		cutoffUTC,
	)
	if err != nil {
		return 0, fmt.Errorf("sweep stale runs: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// FailLostNoTraceRuns implements store.Store.
func (s *Store) FailLostNoTraceRuns(ctx context.Context, replicaID string, startedBefore time.Time) (int, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE runs SET
			status = $1,
			completed_at = $2,
			error = 'error class: not_resumable',
			stop_reason = 'not_resumable',
			idempotency_key = NULL
		 WHERE status = $3
		   AND retention = 'none'
		   AND started_at < $4
		   AND ($5 = '' OR replica_id = $5)`,
		string(store.RunFailed), time.Now().UTC(), string(store.RunRunning), startedBefore.UTC(), replicaID,
	)
	if err != nil {
		return 0, fmt.Errorf("fail lost no-trace runs: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// SetRunPauseState implements store.Store. Writes runs.pause_state.
// Refuses unknown state strings — the v0.8.17 PauseManager always uses
// the PauseState* constants but a forward-compat guard at this layer
// prevents a future caller bug from inserting garbage. Returns
// *ErrNotFound when no row matches.
//
// Idempotent — writing the current value is a no-op (UPDATE still
// affects 1 row but the value doesn't change). Does NOT clear
// pause_state for terminal runs; the column on terminal runs records
// what state they were in when the loop exited.
// SetRunModel implements store.Store.
func (s *Store) SetRunModel(ctx context.Context, runID, providerID, model string) error {
	if runID == "" {
		return fmt.Errorf("set run model: run_id required")
	}
	tag, err := s.pool.Exec(ctx, `UPDATE runs SET provider = $1, model = $2 WHERE id = $3`,
		nullableText(providerID), nullableText(model), runID)
	if err != nil {
		return fmt.Errorf("set run model: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return &store.ErrNotFound{Kind: "run", ID: runID}
	}
	return nil
}

// SetRunConfigCAS implements store.Store. IS NOT DISTINCT FROM so a record
// that was never written (NULL) matches a caller that read none.
func (s *Store) SetRunConfigCAS(ctx context.Context, runID string, prev, next json.RawMessage) (bool, error) {
	if runID == "" {
		return false, fmt.Errorf("set run config: run_id required")
	}
	tag, err := s.pool.Exec(ctx, `UPDATE runs SET run_config = $1::jsonb WHERE id = $2 AND run_config IS NOT DISTINCT FROM $3::jsonb`,
		nullableJSONArg(next), runID, nullableJSONArg(prev))
	if err != nil {
		return false, fmt.Errorf("set run config: %w", err)
	}
	if tag.RowsAffected() > 0 {
		return true, nil
	}
	var one int
	if err := s.pool.QueryRow(ctx, `SELECT 1 FROM runs WHERE id = $1`, runID).Scan(&one); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, &store.ErrNotFound{Kind: "run", ID: runID}
		}
		return false, fmt.Errorf("set run config: %w", err)
	}
	return false, nil
}

func (s *Store) SetRunPauseState(ctx context.Context, runID, state string) error {
	switch state {
	case store.PauseStateRunning, store.PauseStatePausing, store.PauseStatePaused:
	default:
		return fmt.Errorf("set run pause_state: unknown state %q", state)
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE runs SET pause_state = $1 WHERE id = $2`, state, runID)
	if err != nil {
		return fmt.Errorf("set run pause_state: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return &store.ErrNotFound{Kind: "run", ID: runID}
	}
	return nil
}

// ClaimPausedRun implements store.Store.
func (s *Store) ClaimPausedRun(ctx context.Context, runID string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE runs SET pause_state = $1 WHERE id = $2 AND pause_state = $3 AND status = 'running'`,
		store.PauseStateRunning, runID, store.PauseStatePaused)
	if err != nil {
		return false, fmt.Errorf("claim paused run: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// UnclaimPausedRun implements store.Store.
func (s *Store) UnclaimPausedRun(ctx context.Context, runID string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE runs SET pause_state = $1 WHERE id = $2 AND pause_state = $3 AND status = 'running'`,
		store.PauseStatePaused, runID, store.PauseStateRunning)
	if err != nil {
		return false, fmt.Errorf("unclaim paused run: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// TakeRunUserSlot implements store.Store. Two compare-and-sets, so each of a
// held and an unrecorded slot is reported to one caller only.
func (s *Store) TakeRunUserSlot(ctx context.Context, runID string) (store.RunUserSlot, error) {
	for _, step := range []struct {
		where string
		found store.RunUserSlot
	}{
		{`user_slot`, store.RunUserSlotHeld},
		{`user_slot IS NULL`, store.RunUserSlotUnrecorded},
	} {
		tag, err := s.pool.Exec(ctx, `UPDATE runs SET user_slot = FALSE WHERE id = $1 AND `+step.where, runID)
		if err != nil {
			return store.RunUserSlotNone, fmt.Errorf("take run user slot: %w", err)
		}
		if tag.RowsAffected() == 1 {
			return step.found, nil
		}
	}
	return store.RunUserSlotNone, nil
}

// MarkRunUserSlot implements store.Store.
func (s *Store) MarkRunUserSlot(ctx context.Context, runID string) error {
	if _, err := s.pool.Exec(ctx, `UPDATE runs SET user_slot = TRUE WHERE id = $1`, runID); err != nil {
		return fmt.Errorf("mark run user slot: %w", err)
	}
	return nil
}

// SetRunTraceID implements store.Store.
func (s *Store) SetRunTraceID(ctx context.Context, runID, traceID string) error {
	if _, err := s.pool.Exec(ctx, `UPDATE runs SET trace_id = $1 WHERE id = $2`, traceID, runID); err != nil {
		return fmt.Errorf("set run trace id: %w", err)
	}
	return nil
}

// FindLiveAgentRun implements store.Store.
func (s *Store) FindLiveAgentRun(ctx context.Context, tenantID, userID, agent string) (store.LiveAgentRun, bool, error) {
	var out store.LiveAgentRun
	var pause *string
	err := s.pool.QueryRow(ctx,
		`SELECT r.id, r.pause_state, COALESCE(r.last_heartbeat_at, r.started_at) AS active
		   FROM runs r JOIN sessions s ON r.session_id = s.id
		  WHERE r.user_id = $1 AND COALESCE(r.tenant_id, '') = $2 AND s.agent = $3
		    AND r.parent_run_id IS NULL AND r.status = 'running'
		  ORDER BY (COALESCE(r.pause_state, '') = $4) ASC, active DESC
		  LIMIT 1`,
		userID, tenantID, agent, store.PauseStatePaused,
	).Scan(&out.ID, &pause, &out.LastActiveAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.LiveAgentRun{}, false, nil
	}
	if err != nil {
		return store.LiveAgentRun{}, false, fmt.Errorf("find live agent run: %w", err)
	}
	if pause != nil {
		out.PauseState = *pause
	}
	return out, true, nil
}

// SetRunReplica implements store.Store.
func (s *Store) SetRunReplica(ctx context.Context, runID, replicaID string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE runs SET replica_id = $1 WHERE id = $2`, nullableText(replicaID), runID)
	if err != nil {
		return fmt.Errorf("set run replica_id: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return &store.ErrNotFound{Kind: "run", ID: runID}
	}
	return nil
}

// ListPausedRuns implements store.Store. Returns runs with
// pause_state = 'paused' (at-rest only, not 'pausing'), ordered by
// started_at ASC. Uses the partial index from 0012_runs_pause_state.
func (s *Store) ListPausedRuns(ctx context.Context) ([]store.Run, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT r.id, r.session_id, r.status, r.started_at, r.completed_at, r.stop_reason,
		        r.input_tokens, r.output_tokens, r.cache_creation_tokens, r.cache_read_tokens, r.cache_write_long_tokens,
		        r.model, r.provider, r.error,
		        r.agent_id, r.parent_agent_id, r.parent_run_id, r.user_id, r.last_heartbeat_at, r.user_tier,
		        r.agent_def_id, r.pause_state, r.replica_id, r.parent_context, r.idempotency_key, r.delivery_alt_key, r.tenant_id, r.interactive, r.operator_key_restricted, r.isolated, r.credentials_no_user_scope, r.credential_lend, r.lend_eligible, r.retention,
		        r.cost, r.cost_currency, r.credential_source, r.credential_scope_id, r.trace_id,
		        r.run_config::text, r.result::text,
		        s.agent
		 FROM runs r LEFT JOIN sessions s ON r.session_id = s.id
		 WHERE r.pause_state = $1 AND r.status = 'running'
		 ORDER BY r.started_at ASC`, store.PauseStatePaused)
	if err != nil {
		return nil, fmt.Errorf("list paused runs: %w", err)
	}
	defer rows.Close()
	return scanRunRows(rows)
}

// ---- v0.8.17 Pause/Resume/Snapshot — Snapshot storage (PR 2) ----

// SnapshotCreate inserts one snapshot row. Returns *store.ErrConflict
// on PK violation (id already exists).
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
	_, err := s.pool.Exec(ctx,
		`INSERT INTO snapshots(id, created_at, label, schema_version, byte_size, json_content)
		 VALUES ($1, $2, $3, $4, $5, $6::jsonb)`,
		row.ID, createdAt, label, row.SchemaVersion, row.ByteSize, string(row.JSONContent),
	)
	if err != nil {
		// pgx returns *pgconn.PgError with Code 23505 (unique_violation)
		// on PK conflict. Match by code so a future column constraint
		// addition can't be silently caught as a "conflict."
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return &store.ErrConflict{Kind: "snapshot", ID: row.ID}
		}
		return fmt.Errorf("snapshot create: %w", err)
	}
	return nil
}

// SnapshotGet returns the full snapshot row including the JSON payload.
func (s *Store) SnapshotGet(ctx context.Context, id string) (store.SnapshotRow, error) {
	if id == "" {
		return store.SnapshotRow{}, &store.ErrNotFound{Kind: "snapshot", ID: id}
	}
	var (
		row         store.SnapshotRow
		label       *string
		jsonContent []byte
	)
	err := s.pool.QueryRow(ctx,
		`SELECT id, created_at, label, schema_version, byte_size, json_content
		 FROM snapshots WHERE id = $1`, id,
	).Scan(&row.ID, &row.CreatedAt, &label, &row.SchemaVersion, &row.ByteSize, &jsonContent)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.SnapshotRow{}, &store.ErrNotFound{Kind: "snapshot", ID: id}
		}
		return store.SnapshotRow{}, fmt.Errorf("snapshot get: %w", err)
	}
	if label != nil {
		row.Label = *label
	}
	row.JSONContent = jsonContent
	return row, nil
}

// SnapshotList returns the metadata-only projections, optionally
// filtered by case-insensitive label substring and capped at limit.
func (s *Store) SnapshotList(ctx context.Context, labelContains string, limit int) ([]store.SnapshotListEntry, error) {
	var (
		rows pgx.Rows
		err  error
	)
	query := `SELECT id, created_at, label, schema_version, byte_size
	          FROM snapshots `
	args := []any{}
	if labelContains != "" {
		query += `WHERE COALESCE(label, '') ILIKE $1 `
		args = append(args, "%"+labelContains+"%")
	}
	query += `ORDER BY created_at DESC`
	if limit > 0 {
		query += fmt.Sprintf(" LIMIT $%d", len(args)+1)
		args = append(args, limit)
	}
	rows, err = s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("snapshot list: %w", err)
	}
	defer rows.Close()
	var out []store.SnapshotListEntry
	for rows.Next() {
		var (
			e     store.SnapshotListEntry
			label *string
		)
		if err := rows.Scan(&e.ID, &e.CreatedAt, &label, &e.SchemaVersion, &e.ByteSize); err != nil {
			return nil, fmt.Errorf("snapshot list scan: %w", err)
		}
		if label != nil {
			e.Label = *label
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotDelete removes one snapshot row. Idempotent — returns
// (false, nil) when nothing matched.
func (s *Store) SnapshotDelete(ctx context.Context, id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM snapshots WHERE id = $1`, id)
	if err != nil {
		return false, fmt.Errorf("snapshot delete: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ---- v0.8.17 Snapshot capture — bulk readers (PR 2.3a) ----

// SnapshotReadAgentDefs implements store.Store.
func (s *Store) SnapshotReadAgentDefs(ctx context.Context) ([]store.AgentDefRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT def_id, name, version, parent_def_id, definition::text, description,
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
			r           store.AgentDefRow
			parentDefID *string
			description *string
			createdBy   *string
			createdRun  *string
			definition  string
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version, &parentDefID,
			&definition, &description,
			&r.CreatedAt, &createdBy, &createdRun,
			&r.Retired, &r.BootstrappedFromStatic, &r.TenantID, &r.OperatorAuthored, &r.CodeAuthorClass,
		); err != nil {
			return nil, fmt.Errorf("scan agent_def: %w", err)
		}
		r.Definition = json.RawMessage(definition)
		if parentDefID != nil {
			r.ParentDefID = *parentDefID
		}
		if description != nil {
			r.Description = *description
		}
		if createdBy != nil {
			r.CreatedByAgentID = *createdBy
		}
		if createdRun != nil {
			r.CreatedByRunID = *createdRun
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SnapshotReadAgentDefActive implements store.Store.
func (s *Store) SnapshotReadAgentDefActive(ctx context.Context) ([]store.AgentDefActiveEntry, error) {
	rows, err := s.pool.Query(ctx,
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
			e        store.AgentDefActiveEntry
			promoter *string
			pSubject *string
			pClass   *string
		)
		if err := rows.Scan(&e.Name, &e.DefID, &e.PromotedAt, &promoter, &e.TenantID, &pSubject, &pClass); err != nil {
			return nil, fmt.Errorf("scan agent_def_active: %w", err)
		}
		if promoter != nil {
			e.PromotedByAgentID = *promoter
		}
		if e.Promoter, err = defPromoterFromColumns(pSubject, pClass); err != nil {
			return nil, fmt.Errorf("agent_def_active %q: %w", e.Name, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotReadSkillDefs implements store.Store. Mirror of
// SnapshotReadAgentDefs against skill_defs.
func (s *Store) SnapshotReadSkillDefs(ctx context.Context) ([]store.SkillDefRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT def_id, name, version, parent_def_id, definition::text, description,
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
			parentDefID *string
			description *string
			createdBy   *string
			createdRun  *string
			definition  string
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version, &parentDefID,
			&definition, &description,
			&r.CreatedAt, &createdBy, &createdRun,
			&r.Retired, &r.BootstrappedFromStatic, &r.TenantID,
		); err != nil {
			return nil, fmt.Errorf("scan skill_def: %w", err)
		}
		r.Definition = json.RawMessage(definition)
		if parentDefID != nil {
			r.ParentDefID = *parentDefID
		}
		if description != nil {
			r.Description = *description
		}
		if createdBy != nil {
			r.CreatedByAgentID = *createdBy
		}
		if createdRun != nil {
			r.CreatedByRunID = *createdRun
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SnapshotReadSkillDefActive implements store.Store.
func (s *Store) SnapshotReadSkillDefActive(ctx context.Context) ([]store.SkillDefActiveEntry, error) {
	rows, err := s.pool.Query(ctx,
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
			e        store.SkillDefActiveEntry
			promoter *string
			pSubject *string
			pClass   *string
		)
		if err := rows.Scan(&e.Name, &e.DefID, &e.PromotedAt, &promoter, &e.TenantID, &pSubject, &pClass); err != nil {
			return nil, fmt.Errorf("scan skill_def_active: %w", err)
		}
		if promoter != nil {
			e.PromotedByAgentID = *promoter
		}
		if e.Promoter, err = defPromoterFromColumns(pSubject, pClass); err != nil {
			return nil, fmt.Errorf("skill_def_active %q: %w", e.Name, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotReadTeamDefs implements store.Store. Mirror of
// SnapshotReadSkillDefs against teamdefs.
func (s *Store) SnapshotReadTeamDefs(ctx context.Context) ([]store.TeamDefRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT def_id, name, version, parent_def_id, definition::text, description,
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
			parentDefID *string
			description *string
			createdBy   *string
			createdRun  *string
			definition  string
			contentSHA  *string
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version, &parentDefID,
			&definition, &description,
			&r.CreatedAt, &createdBy, &createdRun,
			&r.Retired, &r.BootstrappedFromStatic, &r.TenantID, &contentSHA,
			&r.OperatorAuthored, &r.CodeAuthorClass,
		); err != nil {
			return nil, fmt.Errorf("scan team_def: %w", err)
		}
		r.Definition = json.RawMessage(definition)
		if contentSHA != nil {
			r.ContentSHA256 = *contentSHA
		}
		if parentDefID != nil {
			r.ParentDefID = *parentDefID
		}
		if description != nil {
			r.Description = *description
		}
		if createdBy != nil {
			r.CreatedByAgentID = *createdBy
		}
		if createdRun != nil {
			r.CreatedByRunID = *createdRun
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SnapshotReadTeamDefActive implements store.Store.
func (s *Store) SnapshotReadTeamDefActive(ctx context.Context) ([]store.TeamDefActiveEntry, error) {
	rows, err := s.pool.Query(ctx,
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
			promoter       *string
			opKey, isolate *bool
			aclOwner       *string
			class          *string
		)
		if err := rows.Scan(&e.Name, &e.DefID, &e.PromotedAt, &promoter, &e.TenantID, &opKey, &isolate, &aclOwner, &class); err != nil {
			return nil, fmt.Errorf("scan teamdef_active: %w", err)
		}
		if promoter != nil {
			e.PromotedByAgentID = *promoter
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
	rows, err := s.pool.Query(ctx,
		`SELECT def_id, name, version, parent_def_id, definition::text, description,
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
			parentDefID *string
			description *string
			createdBy   *string
			createdRun  *string
			definition  string
			contentSHA  *string
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version, &parentDefID,
			&definition, &description,
			&r.CreatedAt, &createdBy, &createdRun,
			&r.Retired, &r.TenantID, &contentSHA, &r.CodeAuthorClass,
		); err != nil {
			return nil, fmt.Errorf("scan hook_def: %w", err)
		}
		r.Definition = json.RawMessage(definition)
		if contentSHA != nil {
			r.ContentSHA256 = *contentSHA
		}
		if parentDefID != nil {
			r.ParentDefID = *parentDefID
		}
		if description != nil {
			r.Description = *description
		}
		if createdBy != nil {
			r.CreatedByAgentID = *createdBy
		}
		if createdRun != nil {
			r.CreatedByRunID = *createdRun
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SnapshotReadHookDefActive implements store.Store.
func (s *Store) SnapshotReadHookDefActive(ctx context.Context) ([]store.HookDefActiveEntry, error) {
	rows, err := s.pool.Query(ctx,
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
			e        store.HookDefActiveEntry
			promoter *string
			pSubject *string
			pClass   *string
		)
		if err := rows.Scan(&e.Name, &e.DefID, &e.PromotedAt, &promoter, &e.TenantID, &pSubject, &pClass); err != nil {
			return nil, fmt.Errorf("scan hook_def_active: %w", err)
		}
		if promoter != nil {
			e.PromotedByAgentID = *promoter
		}
		if e.Promoter, err = defPromoterFromColumns(pSubject, pClass); err != nil {
			return nil, fmt.Errorf("hook_def_active %q: %w", e.Name, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotReadMCPServerDefs — v0.9.x mirror.
func (s *Store) SnapshotReadMCPServerDefs(ctx context.Context) ([]store.MCPServerDefRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT def_id, name, version, parent_def_id, definition::text, description,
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
			parentDefID *string
			description *string
			createdBy   *string
			createdRun  *string
			definition  string
			contentHash *string
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version, &parentDefID,
			&definition, &description,
			&r.CreatedAt, &createdBy, &createdRun,
			&r.Retired, &r.BootstrappedFromStatic, &contentHash, &r.TenantID,
		); err != nil {
			return nil, fmt.Errorf("scan mcp_server_def: %w", err)
		}
		r.Definition = json.RawMessage(definition)
		if parentDefID != nil {
			r.ParentDefID = *parentDefID
		}
		if description != nil {
			r.Description = *description
		}
		if createdBy != nil {
			r.CreatedByAgentID = *createdBy
		}
		if createdRun != nil {
			r.CreatedByRunID = *createdRun
		}
		if contentHash != nil {
			r.ContentSHA256 = *contentHash
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SnapshotReadMCPServerDefActive — v0.9.x mirror.
func (s *Store) SnapshotReadMCPServerDefActive(ctx context.Context) ([]store.MCPServerDefActiveEntry, error) {
	rows, err := s.pool.Query(ctx,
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
			e        store.MCPServerDefActiveEntry
			promoter *string
			pSubject *string
			pClass   *string
		)
		if err := rows.Scan(&e.Name, &e.DefID, &e.PromotedAt, &promoter, &e.TenantID, &pSubject, &pClass); err != nil {
			return nil, fmt.Errorf("scan mcp_server_def_active: %w", err)
		}
		if promoter != nil {
			e.PromotedByAgentID = *promoter
		}
		if e.Promoter, err = defPromoterFromColumns(pSubject, pClass); err != nil {
			return nil, fmt.Errorf("mcp_server_def_active %q: %w", e.Name, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotReadMemory implements store.Store. Filters expired rows.
func (s *Store) SnapshotReadMemory(ctx context.Context, check ...func(store.MemorySnapshotEntry) error) ([]store.MemorySnapshotEntry, error) {
	now := time.Now().UTC()
	rows, err := s.pool.Query(ctx,
		// The three temporal columns are part of the row's content, so a
		// capture that omits them writes an archive that silently undates
		// every fact — and a restore from it cannot recover what was never
		// written. Losing them here is worse than a misreporting projection:
		// it is permanent.
		`SELECT COALESCE(tenant_id, ''), scope, scope_id, key, value::text, expires_at, created_at, updated_at,
		        observed_at, valid_at, invalid_at
		 FROM memory
		 WHERE expires_at IS NULL OR expires_at > $1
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
			expiresAt  *time.Time
			observedAt *time.Time
			validAt    *time.Time
			invalidAt  *time.Time
		)
		if err := rows.Scan(&e.TenantID, &scopeStr, &e.ScopeID, &e.Key, &value, &expiresAt, &e.CreatedAt, &e.UpdatedAt,
			&observedAt, &validAt, &invalidAt); err != nil {
			return nil, fmt.Errorf("scan memory: %w", err)
		}
		e.Scope = store.MemoryScope(scopeStr)
		e.Value = json.RawMessage(value)
		if expiresAt != nil {
			e.ExpiresAt = *expiresAt
		}
		// NULL leaves the field zero — undated. Never Unix(0, 0), which is 1970.
		if observedAt != nil {
			e.ObservedAt = *observedAt
		}
		if validAt != nil {
			e.ValidAt = *validAt
		}
		if invalidAt != nil {
			e.InvalidAt = *invalidAt
		}
		if err := store.CheckRow(e, check); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotReadChannelMessages implements store.Store. Filters expired
// rows.
func (s *Store) SnapshotReadChannelMessages(ctx context.Context, check ...func(store.ChannelMessage) error) ([]store.ChannelMessage, error) {
	now := time.Now().UTC()
	rows, err := s.pool.Query(ctx,
		`SELECT id, channel, tenant_id, scope, scope_id, payload::text, published_at, expires_at, visible_at, published_by_user_id,
		        origin, hook_tenant, requested_visible_at
		 FROM channel_messages
		 WHERE expires_at IS NULL OR expires_at > $1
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
			expiresAt   *time.Time
			visibleAt   *time.Time
			publishedBy *string
			hookTenant  *string
			requested   *time.Time
		)
		if err := rows.Scan(&m.ID, &m.Channel, &m.TenantID, &scopeStr, &m.ScopeID, &payload, &m.PublishedAt, &expiresAt, &visibleAt, &publishedBy,
			&m.Origin, &hookTenant, &requested); err != nil {
			return nil, fmt.Errorf("scan channel_message: %w", err)
		}
		if hookTenant != nil {
			m.HookTenant = *hookTenant
		}
		if requested != nil {
			m.RequestedVisibleAt = *requested
		}
		m.Scope = store.MemoryScope(scopeStr)
		m.Payload = json.RawMessage(payload)
		if expiresAt != nil {
			m.ExpiresAt = *expiresAt
		}
		if visibleAt != nil {
			m.VisibleAt = *visibleAt
		}
		if publishedBy != nil {
			m.PublishedByUserID = *publishedBy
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
	rows, err := s.pool.Query(ctx,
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
			c        store.ChannelCursorEntry
			scopeStr string
		)
		if err := rows.Scan(&c.Channel, &c.TenantID, &scopeStr, &c.ScopeID, &c.Subscriber, &c.Cursor, &c.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan channel_cursor: %w", err)
		}
		c.Scope = store.MemoryScope(scopeStr)
		out = append(out, c)
	}
	return out, rows.Err()
}

// SnapshotReadEvaluations implements store.Store. Ordered by
// created_at ASC so the envelope preserves submission order.
func (s *Store) SnapshotReadEvaluations(ctx context.Context, check ...func(store.EvaluationRow) error) ([]store.EvaluationRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT eval_id, run_id, def_id, score, dimensions::text, judgement::text, rationale,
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
			defID          *string
			dimensions     *string
			judgement      *string
			rationale      *string
			emitterAgentID *string
			emitterRunID   *string
		)
		if err := rows.Scan(
			&r.EvalID, &r.RunID, &defID, &r.Score,
			&dimensions, &judgement, &rationale,
			&r.EmitterRole, &emitterAgentID, &emitterRunID,
			&r.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan evaluation: %w", err)
		}
		if defID != nil {
			r.DefID = *defID
		}
		if dimensions != nil && *dimensions != "" {
			var dim map[string]float64
			if err := json.Unmarshal([]byte(*dimensions), &dim); err == nil {
				r.Dimensions = dim
			}
		}
		if judgement != nil && *judgement != "" {
			r.Judgement = json.RawMessage(*judgement)
		}
		if rationale != nil {
			r.Rationale = *rationale
		}
		if emitterAgentID != nil {
			r.EmitterAgentID = *emitterAgentID
		}
		if emitterRunID != nil {
			r.EmitterRunID = *emitterRunID
		}
		if err := store.CheckRow(r, check); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- v0.8.17 Snapshot restore — idempotent raw inserts (PR 3.2a) ----

// SnapshotRestoreSession implements store.Store.
func (s *Store) SnapshotRestoreSession(ctx context.Context, sess store.Session) (bool, error) {
	if sess.ID == "" {
		return false, fmt.Errorf("snapshot restore session: id required")
	}
	createdAt := sess.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	var userID any
	if sess.UserID != "" {
		userID = sess.UserID
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO sessions(id, tenant_id, agent, created_at, user_id) VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (id) DO NOTHING`,
		sess.ID, sess.TenantID, sess.Agent, createdAt, userID,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore session: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SnapshotRestoreRun implements store.Store.
func (s *Store) SnapshotRestoreRun(ctx context.Context, r store.Run) (bool, error) {
	if r.ID == "" || r.SessionID == "" {
		return false, fmt.Errorf("snapshot restore run: id and session_id required")
	}
	startedAt := r.StartedAt
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	}
	var completedAt, lastHbAt *time.Time
	if !r.CompletedAt.IsZero() {
		t := r.CompletedAt
		completedAt = &t
	}
	if !r.LastHeartbeatAt.IsZero() {
		t := r.LastHeartbeatAt
		lastHbAt = &t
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
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO runs(
			id, session_id, status, started_at, completed_at, stop_reason,
			input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens,
			model, provider, error,
			agent_id, parent_agent_id, parent_run_id, user_id, last_heartbeat_at,
			user_tier, agent_def_id, pause_state, parent_context, interactive, operator_key_restricted, isolated, run_config, walk_id, tenant_id,
			idempotency_key, delivery_alt_key, retention, replica_id, credentials_no_user_scope, credential_lend, lend_eligible,
			cache_write_long_tokens, walk_team, walk_labels
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26::jsonb, $27, $28, $29, $30, $31, $32, $33, $34, $35, $36, $37, $38::jsonb)
		 ON CONFLICT (id) DO NOTHING`,
		r.ID, r.SessionID, status, startedAt, completedAt, nullIfEmpty(r.StopReason),
		r.InputTokens, r.OutputTokens, r.CacheCreationTokens, r.CacheReadTokens,
		nullIfEmpty(r.Model), nullIfEmpty(r.Provider), nullIfEmpty(r.ErrorMsg),
		nullIfEmpty(r.AgentID), nullIfEmpty(r.ParentAgentID), nullIfEmpty(r.ParentRunID),
		nullIfEmpty(r.UserID), lastHbAt,
		nullIfEmpty(r.UserTier), nullIfEmpty(r.AgentDefID), pauseState, pcVal, r.Interactive, r.OperatorKeyRestricted, r.Isolated,
		nullableJSONArg(r.RunConfig), nullIfEmpty(store.RunWalkID(r.ParentContext)),
		nullIfEmpty(r.TenantID), nullIfEmpty(r.IdempotencyKey), nullIfEmpty(r.DeliveryAltKey), r.Retention,
		// The restore names the replica that will hold a restored queued
		// run's wait; a boot restarts only the queued rows stamped with its
		// own id. Every other restored row passes none and stays NULL.
		nullIfEmpty(r.ReplicaID),
		r.CredentialsNoUserScope,
		store.EncodeCredentialLend(r.CredentialLend),
		r.LendEligible,
		r.CacheWriteLongTokens,
		nullIfEmpty(store.WalkTeam(r.AgentID)), nullIfEmpty(walkLabels),
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore run: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SnapshotRestoreRunEvents implements store.Store. The BIGSERIAL default
// mints each seq, so the restored rows sort after everything already here, in
// slice order, and the sequence never falls behind them. Locking the run row
// serializes two concurrent restores of one snapshot on the "already has a
// transcript" read.
func (s *Store) SnapshotRestoreRunEvents(ctx context.Context, runID, sessionID string, events []store.Event) (int, error) {
	if runID == "" || sessionID == "" {
		return 0, fmt.Errorf("snapshot restore events: run_id and session_id required")
	}
	if len(events) == 0 {
		return 0, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("snapshot restore events: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, runID).Scan(&one); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, &store.ErrNotFound{Kind: "run", ID: runID}
		}
		return 0, fmt.Errorf("snapshot restore events: lock run: %w", err)
	}
	var existing bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM events WHERE run_id = $1)`, runID,
	).Scan(&existing); err != nil {
		return 0, fmt.Errorf("snapshot restore events: read existing: %w", err)
	}
	if existing {
		return 0, nil
	}
	for _, e := range events {
		ts := e.Timestamp
		if ts.IsZero() {
			ts = time.Now().UTC()
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO events(session_id, run_id, ts, type, payload) VALUES ($1, $2, $3, $4, $5)`,
			sessionID, runID, ts, e.Type, e.Payload,
		); err != nil {
			return 0, fmt.Errorf("snapshot restore events: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("snapshot restore events: commit: %w", err)
	}
	return len(events), nil
}

// SnapshotRestoreAgentDef implements store.Store.
func (s *Store) SnapshotRestoreAgentDef(ctx context.Context, r store.AgentDefRow) (bool, error) {
	if r.DefID == "" || r.Name == "" {
		return false, fmt.Errorf("snapshot restore agent_def: def_id and name required")
	}
	createdAt := r.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO agent_defs(
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, content_sha256, tenant_id,
			operator_authored, code_author_class
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		 ON CONFLICT (def_id) DO NOTHING`,
		r.DefID, r.Name, r.Version, nullIfEmpty(r.ParentDefID),
		string(r.Definition), nullIfEmpty(r.Description),
		createdAt, nullIfEmpty(r.CreatedByAgentID), nullIfEmpty(r.CreatedByRunID),
		r.Retired, r.BootstrappedFromStatic,
		nullIfEmpty(r.ContentSHA256), r.TenantID, r.OperatorAuthored, r.CodeAuthorClass,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore agent_def: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SnapshotRestoreAgentDefActive implements store.Store. ON CONFLICT
// (tenant_id, name) DO NOTHING — first restore writes the snapshot's
// promoted_at + def_id; subsequent restores leave the existing row
// alone so the (bool, error) return reads as "not inserted" and the
// caller's counter stays honest on a re-restore.
func (s *Store) SnapshotRestoreAgentDefActive(ctx context.Context, e store.AgentDefActiveEntry) (bool, error) {
	if e.Name == "" || e.DefID == "" {
		return false, fmt.Errorf("snapshot restore agent_def_active: name and def_id required")
	}
	promotedAt := e.PromotedAt
	if promotedAt.IsZero() {
		promotedAt = time.Now().UTC()
	}
	pSubject, pClass, err := sqlshared.DefPromoterArgs(e.Promoter)
	if err != nil {
		return false, fmt.Errorf("snapshot restore agent_def_active: %w", err)
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO agent_def_active(tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)
		 ON CONFLICT (tenant_id, name) DO NOTHING`,
		e.TenantID, e.Name, e.DefID, promotedAt, nullIfEmpty(e.PromotedByAgentID), pSubject, pClass,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore agent_def_active: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SnapshotRestoreSkillDef implements store.Store. Mirror of
// SnapshotRestoreAgentDef against skill_defs.
func (s *Store) SnapshotRestoreSkillDef(ctx context.Context, r store.SkillDefRow) (bool, error) {
	if r.DefID == "" || r.Name == "" {
		return false, fmt.Errorf("snapshot restore skill_def: def_id and name required")
	}
	createdAt := r.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO skill_defs(
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, content_sha256, tenant_id
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12, $13)
		 ON CONFLICT (def_id) DO NOTHING`,
		r.DefID, r.Name, r.Version, nullIfEmpty(r.ParentDefID),
		string(r.Definition), nullIfEmpty(r.Description),
		createdAt, nullIfEmpty(r.CreatedByAgentID), nullIfEmpty(r.CreatedByRunID),
		r.Retired, r.BootstrappedFromStatic,
		nullIfEmpty(r.ContentSHA256), r.TenantID,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore skill_def: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SnapshotRestoreSkillDefActive implements store.Store.
func (s *Store) SnapshotRestoreSkillDefActive(ctx context.Context, e store.SkillDefActiveEntry) (bool, error) {
	if e.Name == "" || e.DefID == "" {
		return false, fmt.Errorf("snapshot restore skill_def_active: name and def_id required")
	}
	promotedAt := e.PromotedAt
	if promotedAt.IsZero() {
		promotedAt = time.Now().UTC()
	}
	pSubject, pClass, err := sqlshared.DefPromoterArgs(e.Promoter)
	if err != nil {
		return false, fmt.Errorf("snapshot restore skill_def_active: %w", err)
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO skill_def_active(tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)
		 ON CONFLICT (tenant_id, name) DO NOTHING`,
		e.TenantID, e.Name, e.DefID, promotedAt, nullIfEmpty(e.PromotedByAgentID), pSubject, pClass,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore skill_def_active: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SnapshotRestoreTeamDef implements store.Store. Mirror of
// SnapshotRestoreSkillDef against teamdefs.
func (s *Store) SnapshotRestoreTeamDef(ctx context.Context, r store.TeamDefRow) (bool, error) {
	if r.DefID == "" || r.Name == "" {
		return false, fmt.Errorf("snapshot restore team_def: def_id and name required")
	}
	createdAt := r.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO teamdefs(
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, content_sha256, tenant_id,
			operator_authored, code_author_class
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		 ON CONFLICT (def_id) DO NOTHING`,
		r.DefID, r.Name, r.Version, nullIfEmpty(r.ParentDefID),
		string(r.Definition), nullIfEmpty(r.Description),
		createdAt, nullIfEmpty(r.CreatedByAgentID), nullIfEmpty(r.CreatedByRunID),
		r.Retired, r.BootstrappedFromStatic,
		nullIfEmpty(r.ContentSHA256), r.TenantID,
		r.OperatorAuthored, r.CodeAuthorClass,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore team_def: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SnapshotRestoreTeamDefActive implements store.Store.
func (s *Store) SnapshotRestoreTeamDefActive(ctx context.Context, e store.TeamDefActiveEntry) (bool, error) {
	if e.Name == "" || e.DefID == "" {
		return false, fmt.Errorf("snapshot restore teamdef_active: name and def_id required")
	}
	promotedAt := e.PromotedAt
	if promotedAt.IsZero() {
		promotedAt = time.Now().UTC()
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
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO teamdef_active(tenant_id, name, def_id, promoted_at, promoted_by_agent_id,
		                            promoter_operator_key_restricted, promoter_isolated, promoter_acl_owner,
		                            promoter_class)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		 ON CONFLICT (tenant_id, name) DO NOTHING`,
		e.TenantID, e.Name, e.DefID, promotedAt, nullIfEmpty(e.PromotedByAgentID), opKey, isolate, aclOwner, class,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore teamdef_active: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SnapshotRestoreHookDef implements store.Store. Mirror of
// SnapshotRestoreTeamDef against hook_defs; idempotent on def_id.
func (s *Store) SnapshotRestoreHookDef(ctx context.Context, r store.HookDefRow) (bool, error) {
	if r.DefID == "" || r.Name == "" {
		return false, fmt.Errorf("snapshot restore hook_def: def_id and name required")
	}
	createdAt := r.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO hook_defs(
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, content_sha256, tenant_id, code_author_class
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12, $13)
		 ON CONFLICT (def_id) DO NOTHING`,
		r.DefID, r.Name, r.Version, nullIfEmpty(r.ParentDefID),
		string(r.Definition), nullIfEmpty(r.Description),
		createdAt, nullIfEmpty(r.CreatedByAgentID), nullIfEmpty(r.CreatedByRunID),
		r.Retired, nullIfEmpty(r.ContentSHA256), r.TenantID, r.CodeAuthorClass,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore hook_def: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SnapshotRestoreHookDefActive implements store.Store.
func (s *Store) SnapshotRestoreHookDefActive(ctx context.Context, e store.HookDefActiveEntry) (bool, error) {
	if e.Name == "" || e.DefID == "" {
		return false, fmt.Errorf("snapshot restore hook_def_active: name and def_id required")
	}
	promotedAt := e.PromotedAt
	if promotedAt.IsZero() {
		promotedAt = time.Now().UTC()
	}
	pSubject, pClass, err := sqlshared.DefPromoterArgs(e.Promoter)
	if err != nil {
		return false, fmt.Errorf("snapshot restore hook_def_active: %w", err)
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO hook_def_active(tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)
		 ON CONFLICT (tenant_id, name) DO NOTHING`,
		e.TenantID, e.Name, e.DefID, promotedAt, nullIfEmpty(e.PromotedByAgentID), pSubject, pClass,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore hook_def_active: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SnapshotRestoreMCPServerDef — v0.9.x mirror.
func (s *Store) SnapshotRestoreMCPServerDef(ctx context.Context, r store.MCPServerDefRow) (bool, error) {
	if r.DefID == "" || r.Name == "" {
		return false, fmt.Errorf("snapshot restore mcp_server_def: def_id and name required")
	}
	createdAt := r.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO mcp_server_defs(
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, content_sha256, tenant_id
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12, $13)
		 ON CONFLICT (def_id) DO NOTHING`,
		r.DefID, r.Name, r.Version, nullIfEmpty(r.ParentDefID),
		string(r.Definition), nullIfEmpty(r.Description),
		createdAt, nullIfEmpty(r.CreatedByAgentID), nullIfEmpty(r.CreatedByRunID),
		r.Retired, r.BootstrappedFromStatic,
		nullIfEmpty(r.ContentSHA256), r.TenantID,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore mcp_server_def: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SnapshotRestoreMCPServerDefActive — v0.9.x mirror.
func (s *Store) SnapshotRestoreMCPServerDefActive(ctx context.Context, e store.MCPServerDefActiveEntry) (bool, error) {
	if e.Name == "" || e.DefID == "" {
		return false, fmt.Errorf("snapshot restore mcp_server_def_active: name and def_id required")
	}
	promotedAt := e.PromotedAt
	if promotedAt.IsZero() {
		promotedAt = time.Now().UTC()
	}
	pSubject, pClass, err := sqlshared.DefPromoterArgs(e.Promoter)
	if err != nil {
		return false, fmt.Errorf("snapshot restore mcp_server_def_active: %w", err)
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO mcp_server_def_active(tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)
		 ON CONFLICT (tenant_id, name) DO NOTHING`,
		e.TenantID, e.Name, e.DefID, promotedAt, nullIfEmpty(e.PromotedByAgentID), pSubject, pClass,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore mcp_server_def_active: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SnapshotRestoreMemory implements store.Store.
func (s *Store) SnapshotRestoreMemory(ctx context.Context, e store.MemorySnapshotEntry) (bool, error) {
	if e.Scope == "" || e.Key == "" {
		return false, fmt.Errorf("snapshot restore memory: scope and key required")
	}
	createdAt := e.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	updatedAt := e.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = createdAt
	}
	var expiresAt *time.Time
	if !e.ExpiresAt.IsZero() {
		t := e.ExpiresAt
		expiresAt = &t
	}
	// A zero instant restores as NULL, not as year 1: an undated row must come
	// back undated, and writing the zero time would date it to 0001-01-01.
	nilIfZero := func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}
		return &t
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO memory(tenant_id, scope, scope_id, key, value, expires_at, created_at, updated_at,
		                    observed_at, valid_at, invalid_at)
		 VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11)
		 ON CONFLICT (tenant_id, scope, scope_id, key) DO NOTHING`,
		e.TenantID, string(e.Scope), e.ScopeID, e.Key, string(e.Value),
		expiresAt, createdAt, updatedAt,
		nilIfZero(e.ObservedAt), nilIfZero(e.ValidAt), nilIfZero(e.InvalidAt),
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore memory: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SnapshotRestoreChannelMessage implements store.Store.
func (s *Store) SnapshotRestoreChannelMessage(ctx context.Context, m store.ChannelMessage) (bool, error) {
	if m.ID == "" || m.Channel == "" {
		return false, fmt.Errorf("snapshot restore channel_message: id and channel required")
	}
	publishedAt := m.PublishedAt
	if publishedAt.IsZero() {
		publishedAt = time.Now().UTC()
	}
	var expiresAt *time.Time
	if !m.ExpiresAt.IsZero() {
		t := m.ExpiresAt
		expiresAt = &t
	}
	visibleAt := m.VisibleAt
	if visibleAt.IsZero() {
		visibleAt = publishedAt
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO channel_messages(id, channel, scope, scope_id, payload, published_at, expires_at, visible_at, published_by_user_id, tenant_id,
		                              origin, hook_tenant, requested_visible_at)
		 VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12, $13)
		 ON CONFLICT (tenant_id, channel, scope, scope_id, id) DO NOTHING`,
		m.ID, m.Channel, string(m.Scope), m.ScopeID, string(m.Payload),
		publishedAt, expiresAt, visibleAt, nullIfEmpty(m.PublishedByUserID), m.TenantID,
		m.Origin, nullIfEmpty(m.HookTenant), timeOrNil(m.RequestedVisibleAt),
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore channel_message: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SnapshotRestoreChannelCursor implements store.Store. ON CONFLICT
// DO NOTHING — first restore writes the snapshot's cursor; subsequent
// restores leave an evolved live cursor alone so the (bool, error)
// return reads as "not inserted" on a re-restore.
func (s *Store) SnapshotRestoreChannelCursor(ctx context.Context, c store.ChannelCursorEntry) (bool, error) {
	if c.Channel == "" || c.Cursor == "" {
		return false, fmt.Errorf("snapshot restore channel_cursor: channel and cursor required")
	}
	updatedAt := c.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO channel_cursors(channel, scope, scope_id, cursor, updated_at, tenant_id, subscriber) VALUES ($1, $2, $3, $4, $5, $6, $7)
		 ON CONFLICT (tenant_id, channel, scope, scope_id, subscriber) DO NOTHING`,
		c.Channel, string(c.Scope), c.ScopeID, c.Cursor, updatedAt, c.TenantID, c.Subscriber,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore channel_cursor: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SnapshotRestoreEvaluation implements store.Store.
func (s *Store) SnapshotRestoreEvaluation(ctx context.Context, r store.EvaluationRow) (bool, error) {
	if r.EvalID == "" || r.RunID == "" {
		return false, fmt.Errorf("snapshot restore evaluation: eval_id and run_id required")
	}
	createdAt := r.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	var dimensions, judgement any
	if len(r.Dimensions) > 0 {
		b, err := json.Marshal(r.Dimensions)
		if err == nil {
			dimensions = string(b)
		}
	}
	if len(r.Judgement) > 0 {
		judgement = string(r.Judgement)
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO evaluations(
			eval_id, run_id, def_id, score, dimensions, judgement, rationale,
			emitter_role, emitter_agent_id, emitter_run_id, created_at
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6::jsonb, $7, $8, $9, $10, $11)
		 ON CONFLICT (eval_id) DO NOTHING`,
		r.EvalID, r.RunID, nullIfEmpty(r.DefID), r.Score,
		dimensions, judgement, nullIfEmpty(r.Rationale),
		r.EmitterRole, nullIfEmpty(r.EmitterAgentID), nullIfEmpty(r.EmitterRunID),
		createdAt,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore evaluation: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// nullIfEmpty converts an empty string to a *string nil so pgx writes
// SQL NULL into nullable text columns rather than "".
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ---- v0.8.x Process-resource metrics sampler ----

// MetricsWriteSample inserts one process_samples row.
func (s *Store) MetricsWriteSample(ctx context.Context, sample store.ProcessSample) error {
	var sysCPU, sysMemUsed, sysMemAvail any
	if sample.SystemCPUPctX100 != nil {
		sysCPU = *sample.SystemCPUPctX100
	}
	if sample.SystemMemUsedMB != nil {
		sysMemUsed = *sample.SystemMemUsedMB
	}
	if sample.SystemMemAvailableMB != nil {
		sysMemAvail = *sample.SystemMemAvailableMB
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO process_samples(
		sample_id, replica_id, sampled_at, active_runs, queued_runs,
		loomcycle_rss_bytes, loomcycle_heap_alloc_bytes, loomcycle_heap_inuse_bytes,
		loomcycle_num_goroutines, loomcycle_cpu_pct_x100,
		system_cpu_pct_x100, system_mem_used_mb, system_mem_available_mb
	) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
		sample.SampleID, nullIfEmpty(sample.ReplicaID), sample.SampledAt, sample.ActiveRuns, sample.QueuedRuns,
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
// sampled_at ASC then sample_id ASC. Pagination via the last
// sample_id seen.
func (s *Store) MetricsSampleWindow(ctx context.Context, since, until time.Time, limit int, cursor string) ([]store.ProcessSample, string, error) {
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	q := `SELECT sample_id, replica_id, sampled_at, active_runs, queued_runs,
	             loomcycle_rss_bytes, loomcycle_heap_alloc_bytes, loomcycle_heap_inuse_bytes,
	             loomcycle_num_goroutines, loomcycle_cpu_pct_x100,
	             system_cpu_pct_x100, system_mem_used_mb, system_mem_available_mb
	      FROM process_samples
	      WHERE sampled_at BETWEEN $1 AND $2`
	args := []any{since, until}
	if cursor != "" {
		q += ` AND sample_id > $3`
		args = append(args, cursor)
	}
	q += ` ORDER BY sampled_at ASC, sample_id ASC LIMIT $` + fmt.Sprint(len(args)+1)
	args = append(args, limit+1)
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, "", fmt.Errorf("metrics: query window: %w", err)
	}
	defer rows.Close()
	out := make([]store.ProcessSample, 0, limit)
	for rows.Next() {
		var (
			rec                          store.ProcessSample
			replicaID                    *string
			sysCPU, sysMemU, sysMemAvail *int
		)
		if err := rows.Scan(
			&rec.SampleID, &replicaID, &rec.SampledAt, &rec.ActiveRuns, &rec.QueuedRuns,
			&rec.LoomcycleRSSBytes, &rec.LoomcycleHeapAlloc, &rec.LoomcycleHeapInuse,
			&rec.LoomcycleGoroutines, &rec.LoomcycleCPUPctX100,
			&sysCPU, &sysMemU, &sysMemAvail,
		); err != nil {
			return nil, "", fmt.Errorf("metrics: scan sample: %w", err)
		}
		if replicaID != nil {
			rec.ReplicaID = *replicaID
		}
		rec.SystemCPUPctX100 = sysCPU
		rec.SystemMemUsedMB = sysMemU
		rec.SystemMemAvailableMB = sysMemAvail
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("metrics: iterate samples: %w", err)
	}
	nextCursor := ""
	if len(out) > limit {
		out = out[:limit]
		nextCursor = out[len(out)-1].SampleID
	}
	return out, nextCursor, nil
}

// MetricsRunSummary aggregates samples overlapping the run's window.
func (s *Store) MetricsRunSummary(ctx context.Context, runID string) (store.MetricsRunWindow, error) {
	var (
		startedAt   time.Time
		completedAt *time.Time
	)
	row := s.pool.QueryRow(ctx, `SELECT started_at, completed_at FROM runs WHERE id = $1`, runID)
	if err := row.Scan(&startedAt, &completedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.MetricsRunWindow{}, &store.ErrNotFound{Kind: "run", ID: runID}
		}
		return store.MetricsRunWindow{}, fmt.Errorf("metrics: read run %s: %w", runID, err)
	}
	upper := time.Now().UTC()
	if completedAt != nil {
		upper = *completedAt
	}
	var (
		sampleCount   int
		peakRSS       *int64
		meanRSS       *float64
		maxCPUPctX100 *int
	)
	row = s.pool.QueryRow(ctx, `SELECT
		COUNT(*),
		MAX(loomcycle_rss_bytes),
		AVG(loomcycle_rss_bytes),
		MAX(loomcycle_cpu_pct_x100)
	FROM process_samples
	WHERE sampled_at BETWEEN $1 AND $2`, startedAt, upper)
	if err := row.Scan(&sampleCount, &peakRSS, &meanRSS, &maxCPUPctX100); err != nil {
		return store.MetricsRunWindow{}, fmt.Errorf("metrics: aggregate run %s: %w", runID, err)
	}
	out := store.MetricsRunWindow{
		RunID:       runID,
		StartedAt:   startedAt,
		SampleCount: sampleCount,
	}
	if completedAt != nil {
		out.CompletedAt = *completedAt
	}
	if peakRSS != nil {
		out.PeakRSSBytes = *peakRSS
	}
	if meanRSS != nil {
		out.MeanRSSBytes = int64(*meanRSS)
	}
	if maxCPUPctX100 != nil {
		out.MaxCPUPctX100 = *maxCPUPctX100
	}
	return out, nil
}

// MetricsSweep deletes samples with sampled_at < cutoff.
func (s *Store) MetricsSweep(ctx context.Context, cutoff time.Time) (int, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM process_samples WHERE sampled_at < $1`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("metrics: sweep: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// --- a team's own webhooks, armed by running walks (migration 0092) ---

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
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("team webhook arm begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, r := range rows {
		if _, err := tx.Exec(ctx,
			`DELETE FROM team_webhook_arms WHERE tenant_id = $1 AND team = $2 AND expires_at <= $3`,
			r.TenantID, r.Team, r.ArmedAt.UTC()); err != nil {
			return fmt.Errorf("team webhook arm sweep: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO team_webhook_arms (tenant_id, team, name, walk_run_id, def_id, user_id, armed_at, expires_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			 ON CONFLICT (tenant_id, team, name, walk_run_id) DO UPDATE SET
			   def_id = EXCLUDED.def_id, user_id = EXCLUDED.user_id,
			   armed_at = EXCLUDED.armed_at, expires_at = EXCLUDED.expires_at`,
			r.TenantID, r.Team, r.Name, r.WalkRunID, r.DefID, r.UserID,
			r.ArmedAt.UTC(), r.ExpiresAt.UTC()); err != nil {
			return fmt.Errorf("team webhook arm: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("team webhook arm commit: %w", err)
	}
	return nil
}

// TeamWebhookArmDelete removes one walk's leases for a team.
func (s *Store) TeamWebhookArmDelete(ctx context.Context, tenantID, team, walkRunID string) error {
	if _, err := s.pool.Exec(ctx,
		`DELETE FROM team_webhook_arms WHERE tenant_id = $1 AND team = $2 AND walk_run_id = $3`,
		tenantID, team, walkRunID); err != nil {
		return fmt.Errorf("team webhook disarm: %w", err)
	}
	return nil
}

// TeamWebhookArmLive returns the earliest-armed live lease for one webhook.
func (s *Store) TeamWebhookArmLive(ctx context.Context, tenantID, team, name string, now time.Time) (store.TeamWebhookArm, bool, error) {
	r := store.TeamWebhookArm{TenantID: tenantID, Team: team, Name: name}
	err := s.pool.QueryRow(ctx,
		`SELECT a.walk_run_id, a.def_id, a.user_id, a.armed_at, a.expires_at
		 FROM team_webhook_arms a JOIN runs r ON r.id = a.walk_run_id
		 WHERE a.tenant_id = $1 AND a.team = $2 AND a.name = $3 AND a.expires_at > $4 AND r.status = 'running'
		 ORDER BY a.armed_at, a.walk_run_id LIMIT 1`,
		tenantID, team, name, now.UTC()).Scan(&r.WalkRunID, &r.DefID, &r.UserID, &r.ArmedAt, &r.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.TeamWebhookArm{}, false, nil
	}
	if err != nil {
		return store.TeamWebhookArm{}, false, fmt.Errorf("team webhook lookup: %w", err)
	}
	r.ArmedAt = r.ArmedAt.UTC()
	r.ExpiresAt = r.ExpiresAt.UTC()
	return r, true, nil
}

// --- durable webhook delivery dedup ---

// WebhookDeliveryClaim claims every key or none; see the store.Store contract.
func (s *Store) WebhookDeliveryClaim(ctx context.Context, keys []string, now, expiresAt time.Time) (bool, error) {
	if len(keys) == 0 {
		return false, fmt.Errorf("webhook delivery claim: no keys")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("webhook delivery claim begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, pgWebhookDeliverySweep, now.UTC(), now.Add(-store.WebhookUnregisteredClaimGrace).UTC()); err != nil {
		return false, fmt.Errorf("webhook delivery claim sweep: %w", err)
	}
	for _, k := range keys {
		// A racing claim of the same key blocks here on the unique index
		// until the first commits (then DO NOTHING) or rolls back.
		tag, err := tx.Exec(ctx,
			`INSERT INTO webhook_deliveries (delivery_key, expires_at) VALUES ($1, $2) ON CONFLICT (delivery_key) DO NOTHING`,
			k, expiresAt.UTC())
		if err != nil {
			return false, fmt.Errorf("webhook delivery claim: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return false, nil // held: the deferred rollback undoes this claim's other keys
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("webhook delivery claim commit: %w", err)
	}
	return true, nil
}

// pgWebhookDeliverySweep drops held keys past their expiry — except a dedup_key
// claim still within its grace with no run linked: its setup may link yet, and
// must find its claim (a definition's lifetime can be shorter than a setup).
// Args: now, now - grace.
const pgWebhookDeliverySweep = `DELETE FROM webhook_deliveries WHERE expires_at <= $1
	AND NOT (claim_id <> '' AND run_id = '' AND claimed_at > $2)`

// WebhookDeliveryClaimRun claims every key or none for a delivery that starts
// a run, under a new claim id, first taking over the keys of a run that ended
// failed and looking at claims whose run never linked; see the store.Store
// contract.
func (s *Store) WebhookDeliveryClaimRun(ctx context.Context, c store.WebhookRunClaim) (store.WebhookRunClaimResult, error) {
	if len(c.Keys) == 0 {
		return store.WebhookRunClaimResult{}, fmt.Errorf("webhook delivery claim: no keys")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return store.WebhookRunClaimResult{}, fmt.Errorf("webhook delivery claim begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	graceCutoff := c.Now.Add(-store.WebhookUnregisteredClaimGrace).UTC()
	if _, err := tx.Exec(ctx, pgWebhookDeliverySweep, c.Now.UTC(), graceCutoff); err != nil {
		return store.WebhookRunClaimResult{}, fmt.Errorf("webhook delivery claim sweep: %w", err)
	}
	statuses := make([]string, len(store.WebhookRetakeRunStatuses))
	for i, st := range store.WebhookRetakeRunStatuses {
		statuses[i] = string(st)
	}
	// Two claims racing to take over one failed run: the second's DELETE
	// waits on the first's row locks and then finds the rows gone, and its
	// insert below meets the first's committed key.
	const failedHolders = `SELECT d.run_id FROM webhook_deliveries d JOIN runs r ON r.id = d.run_id
			 WHERE d.delivery_key = ANY($1) AND d.run_id <> '' AND r.status = ANY($2)`
	// The failed run gives up its own keys too, so the run that retakes the
	// event can carry them.
	if _, err := tx.Exec(ctx,
		`UPDATE runs SET idempotency_key = NULL, delivery_alt_key = NULL WHERE id IN (`+failedHolders+`)`,
		c.Keys, statuses); err != nil {
		return store.WebhookRunClaimResult{}, fmt.Errorf("webhook delivery claim retake: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM webhook_deliveries WHERE run_id IN (`+failedHolders+`)`,
		c.Keys, statuses); err != nil {
		return store.WebhookRunClaimResult{}, fmt.Errorf("webhook delivery claim retake: %w", err)
	}
	if err := settleStaleWebhookClaimsPG(ctx, tx, c.Keys, statuses, graceCutoff); err != nil {
		return store.WebhookRunClaimResult{}, err
	}
	claimID := newID("wdc")
	for _, k := range c.Keys {
		tag, err := tx.Exec(ctx,
			`INSERT INTO webhook_deliveries (delivery_key, expires_at, claim_id, claimed_at, run_key, run_alt_key)
			 VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (delivery_key) DO NOTHING`,
			k, c.ExpiresAt.UTC(), claimID, c.Now.UTC(), c.RunKey, c.RunAltKey)
		if err != nil {
			return store.WebhookRunClaimResult{}, fmt.Errorf("webhook delivery claim: %w", err)
		}
		if tag.RowsAffected() == 0 {
			var holder string
			if err := tx.QueryRow(ctx, `SELECT run_id FROM webhook_deliveries WHERE delivery_key = $1`, k).Scan(&holder); err != nil {
				return store.WebhookRunClaimResult{}, fmt.Errorf("webhook delivery claim holder: %w", err)
			}
			// The deferred rollback undoes this claim's other keys, and
			// anything settled above: the next claim settles it again.
			return store.WebhookRunClaimResult{Holder: holder}, nil
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return store.WebhookRunClaimResult{}, fmt.Errorf("webhook delivery claim commit: %w", err)
	}
	return store.WebhookRunClaimResult{Claimed: true, ClaimID: claimID}, nil
}

// settleStaleWebhookClaimsPG handles, inside a claim's transaction, every
// claim holding one of keys that has no run linked and was made before
// graceCutoff: linked to the run carrying its run keys when one does
// (adopted), taken over when that run failed, dropped when none does.
//
// Every write is conditional on the claim having no run linked: under READ
// COMMITTED a write that waited on a concurrent link re-reads the row and
// skips it, so a link that commits first wins; one that waited on a
// concurrent takeover finds the rows gone, and its own insert then meets the
// winner's keys.
func settleStaleWebhookClaimsPG(ctx context.Context, tx pgx.Tx, keys, retake []string, graceCutoff time.Time) error {
	type stale struct{ id, runKey, runAltKey string }
	rows, err := tx.Query(ctx,
		`SELECT DISTINCT claim_id, run_key, run_alt_key FROM webhook_deliveries
		 WHERE delivery_key = ANY($1) AND claim_id <> '' AND run_id = '' AND claimed_at < $2`,
		keys, graceCutoff)
	if err != nil {
		return fmt.Errorf("webhook delivery claim stale: %w", err)
	}
	var found []stale
	for rows.Next() {
		var st stale
		if err := rows.Scan(&st.id, &st.runKey, &st.runAltKey); err != nil {
			rows.Close()
			return fmt.Errorf("webhook delivery claim stale: %w", err)
		}
		found = append(found, st)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("webhook delivery claim stale: %w", err)
	}
	for _, st := range found {
		var runKeys []string
		for _, k := range []string{st.runKey, st.runAltKey} {
			if k != "" {
				runKeys = append(runKeys, k)
			}
		}
		var runID, status string
		ok := false
		if len(runKeys) > 0 {
			err := tx.QueryRow(ctx,
				`SELECT id, status FROM runs WHERE idempotency_key = ANY($1) OR delivery_alt_key = ANY($1) LIMIT 1`,
				runKeys).Scan(&runID, &status)
			switch {
			case err == nil:
				ok = true
			case !errors.Is(err, pgx.ErrNoRows):
				return fmt.Errorf("webhook delivery claim run lookup: %w", err)
			}
		}
		failed := false
		for _, r := range retake {
			failed = failed || status == r
		}
		if ok && !failed {
			if _, err := tx.Exec(ctx,
				`UPDATE webhook_deliveries SET run_id = $1 WHERE claim_id = $2 AND run_id = ''`, runID, st.id); err != nil {
				return fmt.Errorf("webhook delivery claim adopt: %w", err)
			}
			continue
		}
		if ok {
			if _, err := tx.Exec(ctx,
				`UPDATE runs SET idempotency_key = NULL, delivery_alt_key = NULL WHERE id = $1`, runID); err != nil {
				return fmt.Errorf("webhook delivery claim retake: %w", err)
			}
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM webhook_deliveries WHERE claim_id = $1 AND run_id = ''`, st.id); err != nil {
			return fmt.Errorf("webhook delivery claim takeover: %w", err)
		}
	}
	return nil
}

// WebhookDeliveryHeldByLiveRun reads the live run holding key; see the
// store.Store contract.
func (s *Store) WebhookDeliveryHeldByLiveRun(ctx context.Context, key string, now time.Time) (string, bool, error) {
	statuses := make([]string, len(store.WebhookRetakeRunStatuses))
	for i, st := range store.WebhookRetakeRunStatuses {
		statuses[i] = string(st)
	}
	var runID string
	err := s.pool.QueryRow(ctx,
		`SELECT d.run_id FROM webhook_deliveries d JOIN runs r ON r.id = d.run_id
		 WHERE d.delivery_key = $1 AND d.expires_at > $2 AND d.run_id <> ''
		   AND NOT (r.status = ANY($3))`,
		key, now.UTC(), statuses).Scan(&runID)
	if errors.Is(err, pgx.ErrNoRows) {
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
	tag, err := s.pool.Exec(ctx,
		`UPDATE webhook_deliveries SET run_id = $1 WHERE claim_id = $2 AND (run_id = '' OR run_id = $1)`,
		runID, claimID)
	if err != nil {
		return false, fmt.Errorf("webhook delivery link run: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// WebhookDeliveryReleaseClaim drops the keys of a claim that started nothing.
func (s *Store) WebhookDeliveryReleaseClaim(ctx context.Context, claimID string) error {
	if claimID == "" {
		return nil
	}
	if _, err := s.pool.Exec(ctx,
		`DELETE FROM webhook_deliveries WHERE claim_id = $1 AND run_id = ''`, claimID); err != nil {
		return fmt.Errorf("webhook delivery release claim: %w", err)
	}
	return nil
}

// RunReleaseFailedDeliveryKeys clears the delivery keys of a failed run that
// carries one of keys; see the store.Store contract.
func (s *Store) RunReleaseFailedDeliveryKeys(ctx context.Context, keys []string) error {
	var ks []string
	for _, k := range keys {
		if k != "" {
			ks = append(ks, k)
		}
	}
	if len(ks) == 0 {
		return nil
	}
	statuses := make([]string, len(store.WebhookRetakeRunStatuses))
	for i, st := range store.WebhookRetakeRunStatuses {
		statuses[i] = string(st)
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE runs SET idempotency_key = NULL, delivery_alt_key = NULL
		 WHERE status = ANY($1) AND (idempotency_key = ANY($2) OR delivery_alt_key = ANY($2))`,
		statuses, ks); err != nil {
		return fmt.Errorf("release failed run delivery keys: %w", err)
	}
	return nil
}

// WebhookDeliveryRelease drops keys a claim took.
func (s *Store) WebhookDeliveryRelease(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM webhook_deliveries WHERE delivery_key = ANY($1)`, keys); err != nil {
		return fmt.Errorf("webhook delivery release: %w", err)
	}
	return nil
}

// WebhookCountsAdd adds each row's count to its stored total, all or none.
func (s *Store) WebhookCountsAdd(ctx context.Context, rows []store.WebhookCount) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("webhook counts add: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, r := range rows {
		if r.Count == 0 {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO webhook_delivery_counts (tenant_id, name, static, outcome, reason, count, last_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (tenant_id, name, static, outcome, reason) DO UPDATE SET
				count   = webhook_delivery_counts.count + EXCLUDED.count,
				last_at = GREATEST(webhook_delivery_counts.last_at, EXCLUDED.last_at)`,
			r.TenantID, r.Name, r.Static, r.Outcome, r.Reason, r.Count, r.LastAt); err != nil {
			return fmt.Errorf("webhook counts add: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("webhook counts add: %w", err)
	}
	return nil
}

// WebhookCounts returns one webhook definition's counters.
func (s *Store) WebhookCounts(ctx context.Context, tenantID, name string, static bool) ([]store.WebhookCount, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT outcome, reason, count, last_at FROM webhook_delivery_counts
		WHERE tenant_id = $1 AND name = $2 AND static = $3
		ORDER BY outcome, reason`, tenantID, name, static)
	if err != nil {
		return nil, fmt.Errorf("webhook counts: %w", err)
	}
	defer rows.Close()
	var out []store.WebhookCount
	for rows.Next() {
		c := store.WebhookCount{TenantID: tenantID, Name: name, Static: static}
		if err := rows.Scan(&c.Outcome, &c.Reason, &c.Count, &c.LastAt); err != nil {
			return nil, fmt.Errorf("webhook counts: %w", err)
		}
		c.LastAt = c.LastAt.UTC()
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
	// Postgres expires_at column defaults to 'epoch' for "no expiry".
	expiresAt := a.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = time.Unix(0, 0).UTC()
	}
	creator, class, err := sqlshared.DynamicAgentCreatorArgs(a.Creator, createdAt)
	if err != nil {
		return false, fmt.Errorf("dynamic_agents: %w", err)
	}
	// Over a row already there only when it is the one seen, or expired: one no
	// sweep has reached yet is not a registration.
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO dynamic_agents (tenant_id, name, definition, created_at, expires_at, description, creator_subject, creator_class)
		VALUES ($1, $2, $3::jsonb, $4, $5, $6, $7, $8)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
			definition      = EXCLUDED.definition,
			created_at      = EXCLUDED.created_at,
			expires_at      = EXCLUDED.expires_at,
			description     = EXCLUDED.description,
			creator_subject = EXCLUDED.creator_subject,
			creator_class   = EXCLUDED.creator_class
		WHERE (dynamic_agents.expires_at > 'epoch' AND dynamic_agents.expires_at <= $9) OR dynamic_agents.created_at = $10
	`, a.TenantID, a.Name, string(a.Definition), createdAt, expiresAt, a.Description, creator, class, time.Now(), seen)
	if err != nil {
		return false, fmt.Errorf("dynamic_agents: upsert: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

func (s *Store) DynamicAgentGet(ctx context.Context, tenantID, name string) (store.DynamicAgent, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT tenant_id, name, definition::text, created_at, expires_at, COALESCE(description, ''), creator_subject, creator_class
		FROM dynamic_agents
		WHERE tenant_id = $1 AND name = $2 AND (expires_at = 'epoch' OR expires_at > $3)
	`, tenantID, name, time.Now())

	var a store.DynamicAgent
	var defStr string
	var creator, class sql.NullString
	if err := row.Scan(&a.TenantID, &a.Name, &defStr, &a.CreatedAt, &a.ExpiresAt, &a.Description, &creator, &class); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.DynamicAgent{}, &store.ErrNotFound{Kind: "dynamic_agent", ID: name}
		}
		return store.DynamicAgent{}, fmt.Errorf("dynamic_agents: get: %w", err)
	}
	a.Definition = []byte(defStr)
	a.Creator = sqlshared.DynamicAgentCreator(creator, class, a.CreatedAt)
	// Normalise the "no expiry" marker back to zero-value Time so
	// callers (and the connector layer) see a consistent shape across
	// SQLite (0 unix-ns) and Postgres ('epoch').
	if a.ExpiresAt.Unix() == 0 {
		a.ExpiresAt = time.Time{}
	}
	return a, nil
}

func (s *Store) DynamicAgentList(ctx context.Context, tenantID string, all bool) ([]store.DynamicAgent, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT tenant_id, name, definition::text, created_at, expires_at, COALESCE(description, ''), creator_subject, creator_class
		FROM dynamic_agents
		WHERE (expires_at = 'epoch' OR expires_at > $1) AND ($2::boolean OR tenant_id IN ($3, ''))
		ORDER BY created_at DESC
		LIMIT 200
	`, time.Now(), all, tenantID)
	if err != nil {
		return nil, fmt.Errorf("dynamic_agents: list: %w", err)
	}
	defer rows.Close()

	out := []store.DynamicAgent{}
	for rows.Next() {
		var a store.DynamicAgent
		var defStr string
		var creator, class sql.NullString
		if err := rows.Scan(&a.TenantID, &a.Name, &defStr, &a.CreatedAt, &a.ExpiresAt, &a.Description, &creator, &class); err != nil {
			return nil, fmt.Errorf("dynamic_agents: list scan: %w", err)
		}
		a.Definition = []byte(defStr)
		a.Creator = sqlshared.DynamicAgentCreator(creator, class, a.CreatedAt)
		if a.ExpiresAt.Unix() == 0 {
			a.ExpiresAt = time.Time{}
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) DynamicAgentDelete(ctx context.Context, tenantID, name string, seen time.Time) (bool, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM dynamic_agents WHERE tenant_id = $1 AND name = $2 AND created_at = $3`, tenantID, name, seen)
	if err != nil {
		return false, fmt.Errorf("dynamic_agents: delete: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

func (s *Store) DynamicAgentSweep(ctx context.Context) (int, error) {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM dynamic_agents
		WHERE expires_at > 'epoch' AND expires_at < $1
	`, time.Now())
	if err != nil {
		return 0, fmt.Errorf("dynamic_agents: sweep: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// ---- Interruption (v0.8.16) ----------------------------------------

// nullableTimePtr returns a *time.Time pointing at t when non-zero,
// nil otherwise. Postgres expires_at / resolved_at are nullable
// TIMESTAMPTZ; pgx writes SQL NULL on nil pointers.
func nullableTimePtr(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// nullableStringArg returns the string when non-empty, nil otherwise
// (writes SQL NULL via pgx).
func nullableStringArg(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// nullableJSONArg returns the raw JSON as a string when non-empty,
// nil otherwise. Postgres column type is JSONB; pgx-side we send TEXT
// + cast via the ::jsonb in the INSERT/UPDATE query.
func nullableJSONArg(b json.RawMessage) any {
	if len(b) == 0 {
		return nil
	}
	return string(jsonbSafe(b))
}

// jsonbSafe replaces every \u0000 escape in a JSON document with \ufffd.
//
// JSONB cannot store U+0000 (SQLSTATE 22P05), while a run's answer, its state
// and a draft's prompt are model- or caller-produced text that can carry one.
// Refusing the write is the wrong trade: FinishRun failing leaves a finished
// run `running` with its answer lost, for one invisible character. U+FFFD,
// the Unicode replacement character, rather than stripping: the text keeps
// its shape and a reader can see that a character was replaced.
//
// Scanning escapes is enough without tracking string state: in valid JSON a
// backslash only occurs inside a string, and copying each escape pair whole
// keeps an escaped backslash followed by the text "u0000" untouched.
func jsonbSafe(b []byte) []byte {
	if !bytes.Contains(b, []byte(`\u0000`)) {
		return b
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' || i+1 == len(b) {
			out = append(out, b[i])
			continue
		}
		if b[i+1] == 'u' && i+6 <= len(b) && string(b[i+2:i+6]) == "0000" {
			out = append(out, `\ufffd`...)
			i += 5
			continue
		}
		out = append(out, b[i], b[i+1])
		i++
	}
	return out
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
	recommended, err := r.RecommendedJSON()
	if err != nil {
		return "", err
	}
	walkPause, err := r.WalkPauseJSON()
	if err != nil {
		return "", err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO interrupts (
			interrupt_id, run_id, kind, status,
			question, options, context_data, priority,
			answer, answer_meta,
			created_at, expires_at, resolved_at, resolved_by,
			user_id, agent_id, agent_name, allow_other, recommended, walk_pause
		) VALUES (
			$1, $2, $3, $4,
			$5, $6::jsonb, $7, $8,
			$9, $10::jsonb,
			$11, $12, NULL, $13,
			$14, $15, $16, $17, $18::jsonb, $19
		)
	`,
		r.InterruptID, r.RunID, r.Kind, r.Status,
		nullableStringArg(r.Question), nullableJSONArg(r.Options), nullableStringArg(r.ContextData), r.Priority,
		nullableStringArg(r.Answer), nullableJSONArg(r.AnswerMeta),
		createdAt, nullableTimePtr(r.ExpiresAt), nullableStringArg(r.ResolvedBy),
		nullableStringArg(r.UserID), nullableStringArg(r.AgentID), nullableStringArg(r.AgentName), r.AllowOther, nullableJSONArg(recommended), nullableStringArg(walkPause),
	)
	if err != nil {
		return "", fmt.Errorf("interrupts: create: %w", err)
	}
	return r.InterruptID, nil
}

func (s *Store) InterruptGet(ctx context.Context, interruptID string) (store.InterruptRow, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT interrupt_id, run_id, kind, status,
		       question, options::text, context_data, priority,
		       answer, answer_meta::text,
		       created_at, expires_at, resolved_at, resolved_by,
		       user_id, agent_id, agent_name, allow_other, recommended::text, walk_pause
		FROM interrupts
		WHERE interrupt_id = $1
	`, interruptID)
	r, err := s.scanInterruptRow(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.InterruptRow{}, &store.ErrNotFound{Kind: "interrupt", ID: interruptID}
	}
	if err != nil {
		return store.InterruptRow{}, fmt.Errorf("interrupts: get: %w", err)
	}
	return r, nil
}

// pgRowScanner abstracts pgx.Row / pgx.Rows for scanInterruptRow.
type pgRowScanner interface {
	Scan(dest ...any) error
}

func (s *Store) scanInterruptRow(row pgRowScanner) (store.InterruptRow, error) {
	var r store.InterruptRow
	var question, options, contextData, answer, answerMeta, resolvedBy, userID, agentID, agentName, recommended, walkPause *string
	var expiresAt, resolvedAt *time.Time
	if err := row.Scan(
		&r.InterruptID, &r.RunID, &r.Kind, &r.Status,
		&question, &options, &contextData, &r.Priority,
		&answer, &answerMeta,
		&r.CreatedAt, &expiresAt, &resolvedAt, &resolvedBy,
		&userID, &agentID, &agentName, &r.AllowOther, &recommended, &walkPause,
	); err != nil {
		return store.InterruptRow{}, err
	}
	if walkPause != nil {
		if err := r.SetWalkPauseJSON(*walkPause); err != nil {
			return store.InterruptRow{}, err
		}
	}
	if recommended != nil {
		if err := r.SetRecommendedJSON([]byte(*recommended)); err != nil {
			return store.InterruptRow{}, err
		}
	}
	if question != nil {
		r.Question = *question
	}
	if contextData != nil {
		r.ContextData = *contextData
	}
	if answer != nil {
		r.Answer = *answer
	}
	if resolvedBy != nil {
		r.ResolvedBy = *resolvedBy
	}
	if userID != nil {
		r.UserID = *userID
	}
	if agentID != nil {
		r.AgentID = *agentID
	}
	if agentName != nil {
		r.AgentName = *agentName
	}
	if options != nil && *options != "" {
		r.Options = json.RawMessage(*options)
	}
	if answerMeta != nil && *answerMeta != "" {
		r.AnswerMeta = json.RawMessage(*answerMeta)
	}
	if expiresAt != nil {
		r.ExpiresAt = *expiresAt
	}
	if resolvedAt != nil {
		r.ResolvedAt = *resolvedAt
	}
	return r, nil
}

func (s *Store) InterruptResolve(ctx context.Context, interruptID, answer, resolvedBy string, answerMeta json.RawMessage) error {
	now := time.Now()
	tag, err := s.pool.Exec(ctx, `
		UPDATE interrupts
		SET status      = $1,
		    answer      = $2,
		    answer_meta = $3::jsonb,
		    resolved_at = $4,
		    resolved_by = $5
		WHERE interrupt_id = $6
		  AND status = $7
		  AND (expires_at IS NULL OR expires_at > $8)
	`,
		store.InterruptStatusResolved,
		answer, nullableJSONArg(answerMeta),
		now, resolvedBy,
		interruptID, store.InterruptStatusPending, now,
	)
	if err != nil {
		return fmt.Errorf("interrupts: resolve: %w", err)
	}
	if tag.RowsAffected() == 0 {
		var existing string
		err := s.pool.QueryRow(ctx, `SELECT status FROM interrupts WHERE interrupt_id = $1`, interruptID).Scan(&existing)
		if errors.Is(err, pgx.ErrNoRows) {
			return &store.ErrNotFound{Kind: "interrupt", ID: interruptID}
		}
		if err != nil {
			return fmt.Errorf("interrupts: resolve probe: %w", err)
		}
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
	tag, err := s.pool.Exec(ctx, `
		UPDATE interrupts
		SET status      = $1,
		    resolved_at = $2,
		    resolved_by = $3
		WHERE interrupt_id = $4 AND status = $5
	`,
		status,
		time.Now(), resolvedBy,
		interruptID, store.InterruptStatusPending,
	)
	if err != nil {
		return fmt.Errorf("interrupts: finish: %w", err)
	}
	if tag.RowsAffected() == 0 {
		var existing string
		err := s.pool.QueryRow(ctx, `SELECT status FROM interrupts WHERE interrupt_id = $1`, interruptID).Scan(&existing)
		if errors.Is(err, pgx.ErrNoRows) {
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
	q := `
		SELECT i.interrupt_id, i.run_id, i.kind, i.status,
		       i.question, i.options::text, i.context_data, i.priority,
		       i.answer, i.answer_meta::text,
		       i.created_at, i.expires_at, i.resolved_at, i.resolved_by,
		       i.user_id, i.agent_id, i.agent_name, i.allow_other, i.recommended::text, i.walk_pause
		FROM interrupts i`
	args := []any{userID}
	if tenantID != "" {
		q += ` JOIN runs r ON r.id = i.run_id`
	}
	q += ` WHERE i.user_id = $1`
	if tenantID != "" {
		args = append(args, tenantID)
		q += fmt.Sprintf(` AND r.tenant_id = $%d`, len(args))
	}
	if statusFilter != "" {
		args = append(args, statusFilter)
		q += fmt.Sprintf(` AND i.status = $%d`, len(args))
	}
	q += ` ORDER BY i.created_at DESC LIMIT 200`

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("interrupts: list by user: %w", err)
	}
	defer rows.Close()

	out := []store.InterruptRow{}
	for rows.Next() {
		r, err := s.scanInterruptRow(rows)
		if err != nil {
			return nil, fmt.Errorf("interrupts: list by user scan: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) interruptList(ctx context.Context, col, val, statusFilter string) ([]store.InterruptRow, error) {
	if col != "run_id" && col != "user_id" {
		return nil, fmt.Errorf("interrupts: list: unknown filter column %q", col)
	}
	q := `
		SELECT interrupt_id, run_id, kind, status,
		       question, options::text, context_data, priority,
		       answer, answer_meta::text,
		       created_at, expires_at, resolved_at, resolved_by,
		       user_id, agent_id, agent_name, allow_other, recommended::text, walk_pause
		FROM interrupts
		WHERE ` + col + ` = $1`
	args := []any{val}
	if statusFilter != "" {
		q += ` AND status = $2`
		args = append(args, statusFilter)
	}
	q += ` ORDER BY created_at DESC LIMIT 200`

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("interrupts: list: %w", err)
	}
	defer rows.Close()

	out := []store.InterruptRow{}
	for rows.Next() {
		r, err := s.scanInterruptRow(rows)
		if err != nil {
			return nil, fmt.Errorf("interrupts: list scan: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) InterruptCountPendingByRun(ctx context.Context, runID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM interrupts WHERE run_id = $1 AND status = $2
	`, runID, store.InterruptStatusPending).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("interrupts: count pending: %w", err)
	}
	return n, nil
}

func (s *Store) InterruptSweepExpired(ctx context.Context) (int, error) {
	now := time.Now()
	tag, err := s.pool.Exec(ctx, `
		UPDATE interrupts
		SET status      = $1,
		    resolved_at = $2,
		    resolved_by = $3
		WHERE status = $4 AND expires_at IS NOT NULL AND expires_at < $5
	`,
		store.InterruptStatusTimedOut,
		now, store.InterruptResolvedByTimeout,
		store.InterruptStatusPending, now,
	)
	if err != nil {
		return 0, fmt.Errorf("interrupts: sweep: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// Ping implements store.HealthStore.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Close releases the connection pool. Idempotent.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		s.pool.Close()
		if s.direct != nil {
			s.direct.Close()
		}
	})
	return nil
}

// SchemaTables lists every base table in the schema this store's migrations
// target (current_schema(), the first existing schema on the search_path). It
// exists so a coverage guard (internal/snapshot) can derive the table set from
// the migrated schema itself rather than from a list kept by hand. Views are
// left out: they hold no rows of their own. Not part of the Store interface.
func (s *Store) SchemaTables(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT table_name FROM information_schema.tables
		  WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'
		  ORDER BY table_name`)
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

// Pool exposes the underlying pgxpool for the migrate subcommands and the
// future SQLite-to-Postgres data migration tool. Not part of the Store
// interface — this is package-internal access for the runtime layer.
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// MemorySet upserts a Memory row. The value column is JSONB; we cast
// the input bytes to ::jsonb in the query so the database validates
// the JSON shape (an invalid payload surfaces as a SQL error rather
// than a silently-stored bad row).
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
	now := time.Now().UTC()
	var expiresAt any
	if ttl > 0 {
		expiresAt = now.Add(ttl)
	}
	if store.KeepPrevious(ctx) {
		if err := s.inTx(ctx, func(tx pgx.Tx) error {
			if err := movePreviousPG(ctx, tx, tenantID, scope, scopeID, key, string(value), false); err != nil {
				return err
			}
			return memoryUpsertPG(ctx, tx, tenantID, scope, scopeID, key, value, expiresAt, now, prov, times)
		}); err != nil {
			return fmt.Errorf("memory set: %w", err)
		}
		return nil
	}
	if err := retryOnTransientConn(ctx, func() error {
		return memoryUpsertPG(ctx, s.pool, tenantID, scope, scopeID, key, value, expiresAt, now, prov, times)
	}); err != nil {
		return fmt.Errorf("memory set: %w", err)
	}
	return nil
}

// memoryUpsertPG is MemorySetTimed's one statement, on the pool or inside a
// transaction that first set the old value aside.
func memoryUpsertPG(ctx context.Context, ex pgExecer, tenantID string, scope store.MemoryScope, scopeID, key string, value json.RawMessage, expiresAt any, now time.Time, prov store.MemoryProvenance, times store.MemoryTimes) error {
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
		return t.UTC()
	}
	_, err := ex.Exec(ctx,
		`INSERT INTO memory (tenant_id, scope, scope_id, key, value, expires_at, created_at, updated_at,
		                     origin, class, source_session_id, source_run_id, observed_at, valid_at, invalid_at)
		 VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		 ON CONFLICT (tenant_id, scope, scope_id, key) DO UPDATE SET
		    value = EXCLUDED.value,
		    expires_at = EXCLUDED.expires_at,
		    updated_at = EXCLUDED.updated_at,
		    origin = EXCLUDED.origin,
		    class = EXCLUDED.class,
		    source_session_id = EXCLUDED.source_session_id,
		    source_run_id = EXCLUDED.source_run_id,
		    -- COALESCE, not EXCLUDED: a plain re-set of an already-dated row must
		    -- not silently erase its observed time. Re-dating is possible, but
		    -- only by passing a new one.
		    observed_at = COALESCE(EXCLUDED.observed_at, memory.observed_at),
		    valid_at    = COALESCE(EXCLUDED.valid_at, memory.valid_at),
		    invalid_at  = COALESCE(EXCLUDED.invalid_at, memory.invalid_at),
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
	var origin, class, srcSess, srcRun *string
	err := s.pool.QueryRow(ctx,
		`SELECT origin, class, source_session_id, source_run_id
		 FROM memory
		 WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 AND key = $4
		   AND superseded_at IS NULL
		   AND (expires_at IS NULL OR expires_at > now())`,
		tenantID, string(scope), scopeID, key,
	).Scan(&origin, &class, &srcSess, &srcRun)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.MemoryProvenance{}, &store.ErrNotFound{Kind: "memory", ID: key}
	}
	if err != nil {
		return store.MemoryProvenance{}, fmt.Errorf("memory provenance get: %w", err)
	}
	deref := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	return store.MemoryProvenance{
		Origin:          deref(origin),
		Class:           deref(class),
		SourceSessionID: deref(srcSess),
		SourceRunID:     deref(srcRun),
	}, nil
}

// MemoryGet returns one entry. Expired rows are surfaced as
// ErrNotFound (the WHERE clause filters them out so the caller never
// sees a stale value, even if the sweeper is behind).
func (s *Store) MemoryGet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string) (store.MemoryEntry, error) {
	var (
		valueText  []byte
		expiresAt  *time.Time
		createdAt  time.Time
		updatedAt  time.Time
		observedAt *time.Time
		validAt    *time.Time
		invalidAt  *time.Time
	)
	err := s.pool.QueryRow(ctx,
		// The three temporal columns are read here for the same reason
		// MemoryList reads them: MemoryEntry carries the fields, so a
		// projection that skips them hands back the ZERO instant, which is
		// indistinguishable from the honest "undated" state most rows are in.
		// sqlite's MemoryGet has always read them — this was a backend
		// divergence, not a deliberate omission.
		`SELECT value::text, expires_at, created_at, updated_at,
		        observed_at, valid_at, invalid_at
		 FROM memory
		 WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 AND key = $4
		   AND (expires_at IS NULL OR expires_at > NOW())
		   AND superseded_at IS NULL`,
		tenantID, string(scope), scopeID, key,
	).Scan(&valueText, &expiresAt, &createdAt, &updatedAt,
		&observedAt, &validAt, &invalidAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.MemoryEntry{}, &store.ErrNotFound{Kind: "memory", ID: key}
	}
	if err != nil {
		return store.MemoryEntry{}, fmt.Errorf("memory get: %w", err)
	}
	out := store.MemoryEntry{
		Key:       key,
		Value:     json.RawMessage(valueText),
		CreatedAt: createdAt,
		UpdatedAt: updatedAt,
	}
	if expiresAt != nil {
		out.ExpiresAt = *expiresAt
	}
	// A NULL column leaves the field at its zero value. Mapping NULL onto
	// Unix(0, 0) would stamp 1970 on every undated row.
	if observedAt != nil {
		out.ObservedAt = *observedAt
	}
	if validAt != nil {
		out.ValidAt = *validAt
	}
	if invalidAt != nil {
		out.InvalidAt = *invalidAt
	}
	return out, nil
}

// MemoryDelete removes a row. The boolean reports whether a row was
// actually present. Both branches are non-error.
func (s *Store) MemoryDelete(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string) (bool, error) {
	var deleted bool
	del := func(ex pgExecer) error {
		tag, err := ex.Exec(ctx,
			`DELETE FROM memory WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 AND key = $4`,
			tenantID, string(scope), scopeID, key,
		)
		deleted = err == nil && tag.RowsAffected() > 0
		return err
	}
	var err error
	if store.KeepPrevious(ctx) {
		err = s.inTx(ctx, func(tx pgx.Tx) error {
			if err := movePreviousPG(ctx, tx, tenantID, scope, scopeID, key, "", true); err != nil {
				return err
			}
			return del(tx)
		})
	} else {
		err = del(s.pool)
	}
	if err != nil {
		return false, fmt.Errorf("memory delete: %w", err)
	}
	return deleted, nil
}

// MemoryCountScope counts the rows MemoryDeleteScope would delete — see the interface.
func (s *Store) MemoryCountScope(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx,
		`SELECT (SELECT count(*) FROM memory WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3)
		      + (SELECT count(*) FROM memory_prev WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3)`,
		tenantID, string(scope), scopeID,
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
// ON DELETE CASCADE FK, mirroring single-key MemoryDelete.
func (s *Store) MemoryDeleteScope(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID string) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("memory delete scope begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx,
		`DELETE FROM memory WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3`,
		tenantID, string(scope), scopeID,
	)
	if err != nil {
		return 0, fmt.Errorf("memory delete scope: %w", err)
	}
	n := int(tag.RowsAffected())

	// RFC HW: the scope's previous values go with it (an erasure keeps no
	// restorable copy), and count as rows it removed.
	prevTag, err := tx.Exec(ctx,
		`DELETE FROM memory_prev WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3`,
		tenantID, string(scope), scopeID,
	)
	if err != nil {
		return 0, fmt.Errorf("memory delete scope previous: %w", err)
	}
	n += int(prevTag.RowsAffected())

	if _, err := tx.Exec(ctx,
		`DELETE FROM memory_pending WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3`,
		tenantID, string(scope), scopeID,
	); err != nil {
		return 0, fmt.Errorf("memory delete scope pending: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM memory_cursors WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3`,
		tenantID, string(scope), scopeID,
	); err != nil {
		return 0, fmt.Errorf("memory delete scope cursors: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("memory delete scope commit: %w", err)
	}
	return n, nil
}

const memoryListAfterSQL = `SELECT key, value::text, created_at, updated_at
	 FROM memory
	 WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 AND key LIKE $4 ESCAPE '\'
	   AND key COLLATE "C" > $5
	   AND (expires_at IS NULL OR expires_at > NOW())
	   AND superseded_at IS NULL
	 ORDER BY key COLLATE "C" ASC
	 LIMIT $6`

// MemoryListAfter pages live rows under a prefix by key — see the interface.
// COLLATE "C" is byte order, as on SQLite. The database's own collation is a
// language's: it compares punctuation last, so a cursor meant to stand after a
// whole group of keys could stand before it. The index memory_by_key_bytes
// (memoryKeyOrderJobs) has the same order.
func (s *Store) MemoryListAfter(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, keyPrefix, afterKey string, limit int) ([]store.MemoryEntry, error) {
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	rows, err := s.pool.Query(ctx,
		memoryListAfterSQL,
		tenantID, string(scope), scopeID, escapeLikePrefix(keyPrefix)+"%", afterKey, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("memory list after: %w", err)
	}
	defer rows.Close()
	out := []store.MemoryEntry{}
	for rows.Next() {
		var (
			e         store.MemoryEntry
			valueText []byte
		)
		if err := rows.Scan(&e.Key, &valueText, &e.CreatedAt, &e.UpdatedAt); err != nil {
			return nil, err
		}
		e.Value = json.RawMessage(valueText)
		out = append(out, e)
	}
	return out, rows.Err()
}

// MemoryList enumerates entries for a (scope, scopeID), filtered by
// prefix and capped at limit. The query fetches limit+1 rows so we
// can report truncated == true without a separate COUNT(*).
func (s *Store) MemoryList(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, prefix string, limit int) ([]store.MemoryEntry, bool, error) {
	if limit <= 0 {
		limit = 100
	}
	pattern := escapeLikePrefix(prefix) + "%"
	rows, err := s.pool.Query(ctx,
		// observed_at / valid_at / invalid_at are SELECTED here, and their absence
		// was a real defect rather than an omission with no consequence:
		// MemoryEntry carries the three fields, so a listing that did not read
		// them serialised the ZERO instant for every row — reporting "undated" for
		// rows that were correctly dated in the table. Zero is a MEANINGFUL value
		// on this column ("undated is the honest state for most rows"), so nothing
		// downstream could tell the difference between absent and unread. It cost
		// four wrong conclusions in one benchmarking session, including a written-up
		// finding that the extractor never filled the fields, when the rows in
		// Postgres carried real timestamps the whole time.
		`SELECT key, value::text, expires_at, created_at, updated_at,
		        observed_at, valid_at, invalid_at, access_count, last_accessed_at
		 FROM memory
		 WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 AND key LIKE $4 ESCAPE '\'
		   AND (expires_at IS NULL OR expires_at > NOW())
		   AND superseded_at IS NULL
		 ORDER BY key ASC
		 LIMIT $5`,
		tenantID, string(scope), scopeID, pattern, limit+1,
	)
	if err != nil {
		return nil, false, fmt.Errorf("memory list: %w", err)
	}
	defer rows.Close()
	var out []store.MemoryEntry
	for rows.Next() {
		var (
			key        string
			valueText  []byte
			expiresAt  *time.Time
			createdAt  time.Time
			updatedAt  time.Time
			observedAt *time.Time
			validAt    *time.Time
			invalidAt  *time.Time
			accessCnt  *int64
			lastAccess *time.Time
		)
		if err := rows.Scan(&key, &valueText, &expiresAt, &createdAt, &updatedAt,
			&observedAt, &validAt, &invalidAt, &accessCnt, &lastAccess); err != nil {
			return nil, false, fmt.Errorf("memory list scan: %w", err)
		}
		entry := store.MemoryEntry{
			Key:       key,
			Value:     json.RawMessage(valueText),
			CreatedAt: createdAt,
			UpdatedAt: updatedAt,
		}
		if expiresAt != nil {
			entry.ExpiresAt = *expiresAt
		}
		// Scanned as pointers because the columns are NULLABLE and NULL is the
		// undated case: a zero time.Time is what an undated row must present, so
		// leaving the field untouched is exactly right.
		if observedAt != nil {
			entry.ObservedAt = *observedAt
		}
		if validAt != nil {
			entry.ValidAt = *validAt
		}
		if invalidAt != nil {
			entry.InvalidAt = *invalidAt
		}
		if accessCnt != nil {
			entry.AccessCount = *accessCnt
		}
		if lastAccess != nil {
			entry.LastAccessedAt = *lastAccess
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("memory list iter: %w", err)
	}
	truncated := false
	if len(out) > limit {
		out = out[:limit]
		truncated = true
	}
	return out, truncated, nil
}

// MemoryIncrement is the atomic counter primitive. We do the parse +
// add in a single transaction. `SELECT ... FOR UPDATE` correctly
// serialises increments on an EXISTING row, but does NOT block when
// the row is absent (no row to lock) — two concurrent first-
// increments of the same key would both see ErrNoRows, both compute
// `delta`, and both INSERT. The unique constraint serialises the
// writes (one INSERT wins, the other falls into ON CONFLICT DO
// UPDATE), but EXCLUDED.value is the SECOND transaction's `delta`
// rather than `first_result + delta`, losing the first's contribution.
//
// Fix: take a transaction-scoped advisory lock keyed by the
// (scope, scope_id, key) hash before SELECT-ing. This serialises
// every increment on the same key — the FIRST winner does its
// SELECT (NoRows → INSERT delta), commits, releases the advisory
// lock; the SECOND now does its SELECT (sees value=delta → INSERT
// 2*delta via ON CONFLICT DO UPDATE). Different keys hash to
// different lock IDs and don't contend. Verified by a 100-goroutine
// regression test in storetest (all 100 increments must land).
func (s *Store) MemoryIncrement(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string, delta int64, ttl time.Duration) (int64, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, fmt.Errorf("memory incr begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		tenantID+":"+string(scope)+":"+scopeID+":"+key,
	); err != nil {
		return 0, fmt.Errorf("memory incr lock: %w", err)
	}

	var (
		valueText []byte
		expiresAt *time.Time
	)
	err = tx.QueryRow(ctx,
		`SELECT value::text, expires_at FROM memory
		 WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 AND key = $4`,
		tenantID, string(scope), scopeID, key,
	).Scan(&valueText, &expiresAt)

	now := time.Now().UTC()
	rowExists := !errors.Is(err, pgx.ErrNoRows)
	if rowExists && err != nil {
		return 0, fmt.Errorf("memory incr select: %w", err)
	}
	if rowExists && expiresAt != nil && now.After(*expiresAt) {
		// Treat expired as missing — increment from zero rather than
		// the stale value.
		rowExists = false
	}

	var current int64
	if rowExists {
		text := strings.TrimSpace(string(valueText))
		n, parseErr := strconv.ParseInt(text, 10, 64)
		if parseErr != nil {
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
		newExpires = now.Add(ttl)
	case rowExists && expiresAt != nil:
		newExpires = *expiresAt // preserve existing expiry
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO memory (tenant_id, scope, scope_id, key, value, expires_at, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8)
		 ON CONFLICT (tenant_id, scope, scope_id, key) DO UPDATE SET
		    value = EXCLUDED.value,
		    expires_at = EXCLUDED.expires_at,
		    updated_at = EXCLUDED.updated_at,
		    superseded_at = NULL`,
		tenantID, string(scope), scopeID, key, nextText, newExpires, now, now,
	); err != nil {
		return 0, fmt.Errorf("memory incr write: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("memory incr commit: %w", err)
	}
	return next, nil
}

// MemoryAtomicUpdate is the generic read-modify-write primitive that
// the v0.12.x reducer ops (Memory.merge / append_dedupe / bounded_list)
// build on top of. Mirrors MemoryIncrement's lock-tx-write pattern but
// hands the value-derivation step to the caller's reducer closure.
//
// Per-row advisory lock (hash of "scope:scope_id:key") so two
// concurrent callers on the same key serialize cleanly; callers on
// different keys run in parallel.
func (s *Store) MemoryAtomicUpdate(
	ctx context.Context,
	tenantID string,
	scope store.MemoryScope,
	scopeID, key string,
	ttl time.Duration,
	reducer func(existing json.RawMessage) (json.RawMessage, error),
) (json.RawMessage, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("memory atomic update begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		tenantID+":"+string(scope)+":"+scopeID+":"+key,
	); err != nil {
		return nil, fmt.Errorf("memory atomic update lock: %w", err)
	}

	var (
		valueText []byte
		expiresAt *time.Time
	)
	err = tx.QueryRow(ctx,
		`SELECT value::text, expires_at FROM memory
		 WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 AND key = $4`,
		tenantID, string(scope), scopeID, key,
	).Scan(&valueText, &expiresAt)

	now := time.Now().UTC()
	rowExists := !errors.Is(err, pgx.ErrNoRows)
	if rowExists && err != nil {
		return nil, fmt.Errorf("memory atomic update select: %w", err)
	}
	if rowExists && expiresAt != nil && now.After(*expiresAt) {
		// Treat expired as missing — pass empty bytes to the reducer
		// rather than the stale value.
		rowExists = false
	}

	var existing json.RawMessage
	if rowExists {
		existing = json.RawMessage(valueText)
	}
	next, err := reducer(existing)
	if err != nil {
		// Surface the reducer's error verbatim — the tool layer
		// wraps for the agent-visible message. The tx rollback
		// happens via the defer above.
		return nil, err
	}
	if !json.Valid(next) {
		return nil, fmt.Errorf("memory atomic update: reducer returned invalid JSON")
	}

	var newExpires any
	switch {
	case ttl > 0:
		newExpires = now.Add(ttl)
	case rowExists && expiresAt != nil:
		newExpires = *expiresAt
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO memory (tenant_id, scope, scope_id, key, value, expires_at, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8)
		 ON CONFLICT (tenant_id, scope, scope_id, key) DO UPDATE SET
		    value = EXCLUDED.value,
		    expires_at = EXCLUDED.expires_at,
		    updated_at = EXCLUDED.updated_at,
		    superseded_at = NULL`,
		tenantID, string(scope), scopeID, key, string(next), newExpires, now, now,
	); err != nil {
		return nil, fmt.Errorf("memory atomic update write: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("memory atomic update commit: %w", err)
	}
	return next, nil
}

// MemoryListScopeIDs returns distinct scope_ids under scope with
// summary stats. octet_length(value::text) is used for the bytes
// estimate — JSONB has no LENGTH() in the SQLite sense; the textual
// representation is what an operator cares about anyway. Capped at
// 200 rows ordered by updated_at DESC.
func (s *Store) MemoryListScopeIDs(ctx context.Context, tenantID string, scope store.MemoryScope) ([]store.MemoryScopeIDSummary, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT
			scope_id,
			COUNT(*)                                                          AS key_count,
			COALESCE(SUM(octet_length(key) + octet_length(value::text)), 0)   AS bytes,
			MAX(updated_at)                                                   AS updated_at
		FROM memory
		WHERE tenant_id = $1 AND scope = $2 AND (expires_at IS NULL OR expires_at > NOW())
		GROUP BY scope_id
		ORDER BY updated_at DESC
		LIMIT 200`,
		tenantID, string(scope),
	)
	if err != nil {
		return nil, fmt.Errorf("memory list scope ids: %w", err)
	}
	defer rows.Close()
	var out []store.MemoryScopeIDSummary
	for rows.Next() {
		var summary store.MemoryScopeIDSummary
		if err := rows.Scan(&summary.ScopeID, &summary.KeyCount, &summary.Bytes, &summary.UpdatedAt); err != nil {
			return nil, fmt.Errorf("memory list scope ids scan: %w", err)
		}
		out = append(out, summary)
	}
	return out, rows.Err()
}

// MemoryListBySourceSessions implements store.Store.
//
// The postgres twin uses = ANY($2) rather than an IN list built from the slice:
// one bind parameter instead of N, so a subject with hundreds of chats cannot blow
// the parameter limit on the one query an erasure report depends on.
func (s *Store) MemoryListBySourceSessions(ctx context.Context, tenantID string, sessionIDs []string, limit int) ([]store.MemoryProvenanceRow, error) {
	if len(sessionIDs) == 0 {
		return nil, nil // never everything — see the sqlite twin
	}
	if limit <= 0 || limit > memoryProvenanceMaxRows {
		limit = memoryProvenanceMaxRows
	}
	rows, err := s.pool.Query(ctx,
		`SELECT COALESCE(tenant_id, ''), scope, scope_id, key, COALESCE(source_session_id, '')
		   FROM memory
		  WHERE COALESCE(tenant_id, '') = $1
		    AND source_session_id = ANY($2)
		    AND (expires_at IS NULL OR expires_at > now())
		    AND superseded_at IS NULL
		  ORDER BY scope, scope_id, key
		  LIMIT $3`, tenantID, sessionIDs, limit)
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

// memoryProvenanceMaxRows bounds one provenance read — see the sqlite twin.
const memoryProvenanceMaxRows = 5000

// MemoryListTenantsForScope implements store.Store (RFC BL). DISTINCT over every
// row for (scope, scopeID) regardless of expiry — reclamation deletes expired
// rows too, so an all-expired partition must still be enumerated.
func (s *Store) MemoryListTenantsForScope(ctx context.Context, scope store.MemoryScope, scopeID string) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT COALESCE(tenant_id, '') FROM memory WHERE scope = $1 AND scope_id = $2`,
		string(scope), scopeID,
	)
	if err != nil {
		return nil, fmt.Errorf("memory list tenants for scope: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, fmt.Errorf("memory list tenants for scope scan: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// memoryOrphanQuerier lets the scan run either standalone or inside the
// repair's transaction, so the returned report describes the same snapshot the
// UPDATE acted on rather than a re-read a concurrent writer could shift.
type memoryOrphanQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// memoryOrphanScan is shared by MemoryOrphanScan and MemoryOrphanRepair.
func memoryOrphanScan(ctx context.Context, q memoryOrphanQuerier, targetTenant string) (store.MemoryOrphanReport, error) {
	var rep store.MemoryOrphanReport
	// scope='global' is shared by design (the help index lives there), so "" is
	// its correct home — count it separately and never treat it as an orphan.
	if err := q.QueryRow(ctx,
		`SELECT COUNT(*) FROM memory WHERE tenant_id = '' AND scope = 'global'`,
	).Scan(&rep.SkippedGlobal); err != nil {
		return rep, fmt.Errorf("memory orphan scan global: %w", err)
	}
	// A collision is an orphan whose (scope, scope_id, key) already exists at the
	// target — the PK, so it cannot be moved without clobbering a live row.
	rows, err := q.Query(ctx,
		`SELECT m.scope, m.scope_id, COUNT(*) AS n,
		        COUNT(t.key) AS c
		   FROM memory m
		   LEFT JOIN memory t
		     ON t.tenant_id = $1 AND t.scope = m.scope
		        AND t.scope_id = m.scope_id AND t.key = m.key
		  WHERE m.tenant_id = '' AND m.scope <> 'global'
		  GROUP BY m.scope, m.scope_id
		  ORDER BY n DESC, m.scope, m.scope_id`,
		targetTenant,
	)
	if err != nil {
		return rep, fmt.Errorf("memory orphan scan: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var g store.MemoryOrphanGroup
		var scope string
		if err := rows.Scan(&scope, &g.ScopeID, &g.Rows, &g.Collisions); err != nil {
			return rep, fmt.Errorf("memory orphan scan row: %w", err)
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
	return memoryOrphanScan(ctx, s.pool, targetTenant)
}

func (s *Store) MemoryOrphanRepair(ctx context.Context, targetTenant string, scopeIDs []string) (store.MemoryOrphanReport, error) {
	if targetTenant == "" {
		return store.MemoryOrphanReport{}, errors.New("memory orphan repair: target tenant may not be empty (that is the legacy partition itself)")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return store.MemoryOrphanReport{}, fmt.Errorf("begin memory orphan repair tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rep, err := memoryOrphanScan(ctx, tx, targetTenant)
	if err != nil {
		return store.MemoryOrphanReport{}, err
	}

	// $3 is applied only when a filter was requested, so one statement serves
	// both the narrowed and the move-everything case.
	filter := ""
	if len(scopeIDs) > 0 {
		filter = " AND scope_id = ANY($3)"
	}
	moveMemory := `UPDATE memory SET tenant_id = $1
		  WHERE tenant_id = '' AND scope <> 'global'` + filter + `
		    AND NOT EXISTS (
		      SELECT 1 FROM memory t
		       WHERE t.tenant_id = $2 AND t.scope = memory.scope
		         AND t.scope_id = memory.scope_id AND t.key = memory.key)`
	args := append([]any{targetTenant, targetTenant}, anyScopeIDs(scopeIDs)...)

	// memory_embeddings references memory by the full key, tenant_id included, with
	// no ON UPDATE action: re-stamping memory alone is refused for every orphan that
	// carries an embedding. Both tables move in ONE statement, so the foreign key is
	// checked at its end, when both sides carry the new tenant. The same NOT EXISTS
	// leaves a collision's embedding where its row stays. The table exists only where
	// pgvector loaded.
	var hasEmbeddings bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('memory_embeddings') IS NOT NULL`).Scan(&hasEmbeddings); err != nil {
		return store.MemoryOrphanReport{}, fmt.Errorf("memory orphan repair: probe memory_embeddings: %w", err)
	}
	var moved int64
	if hasEmbeddings {
		moveEmbeddings := `UPDATE memory_embeddings SET tenant_id = $1
		  WHERE tenant_id = '' AND scope <> 'global'` + filter + `
		    AND NOT EXISTS (
		      SELECT 1 FROM memory t
		       WHERE t.tenant_id = $2 AND t.scope = memory_embeddings.scope
		         AND t.scope_id = memory_embeddings.scope_id AND t.key = memory_embeddings.key)`
		if err := tx.QueryRow(ctx, `WITH m AS (`+moveMemory+` RETURNING 1), e AS (`+moveEmbeddings+` RETURNING 1)
			SELECT COUNT(*) FROM m`, args...).Scan(&moved); err != nil {
			return store.MemoryOrphanReport{}, fmt.Errorf("memory orphan repair: %w", err)
		}
	} else {
		tag, err := tx.Exec(ctx, moveMemory, args...)
		if err != nil {
			return store.MemoryOrphanReport{}, fmt.Errorf("memory orphan repair: %w", err)
		}
		moved = tag.RowsAffected()
	}
	if err := tx.Commit(ctx); err != nil {
		return store.MemoryOrphanReport{}, fmt.Errorf("commit memory orphan repair: %w", err)
	}
	rep.Applied, rep.Moved = true, int(moved)
	return rep, nil
}

func (s *Store) MemoryLegacyTenantStats(ctx context.Context) (int, []string, error) {
	var legacy int
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM memory WHERE tenant_id = '' AND scope <> 'global'`,
	).Scan(&legacy); err != nil {
		return 0, nil, fmt.Errorf("memory legacy tenant stats: %w", err)
	}
	// Capped: the boot message names a couple of tenants, and an operator with
	// hundreds does not need them all enumerated in a log line.
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT tenant_id FROM memory WHERE tenant_id <> '' ORDER BY tenant_id LIMIT 9`)
	if err != nil {
		return 0, nil, fmt.Errorf("memory legacy tenant stats tenants: %w", err)
	}
	defer rows.Close()
	var tenants []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return 0, nil, fmt.Errorf("memory legacy tenant stats scan: %w", err)
		}
		tenants = append(tenants, t)
	}
	return legacy, tenants, rows.Err()
}

// anyScopeIDs appends the scope_id filter argument only when one was requested,
// so the $3 placeholder exists exactly when the SQL references it.
func anyScopeIDs(scopeIDs []string) []any {
	if len(scopeIDs) == 0 {
		return nil
	}
	return []any{scopeIDs}
}

// MemoryScopeUsage sums the scope's live footprint in SQL, excluding a namespace.
// The live predicate mirrors MemoryList exactly (unexpired + not superseded) so
// the quota measures what a read would actually surface. `value` is jsonb here, so
// the byte length is taken from its text rendering to match the sqlite tier.
func (s *Store) MemoryScopeUsage(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID string, excludeKeyPrefixes ...string) (int, int, error) {
	// The exclusion is a CONDITIONAL clause, not a sentinel value: an empty prefix
	// must exclude NOTHING, and that is simply a different query. A NUL sentinel is
	// not even representable here — Postgres rejects it with "invalid byte sequence
	// for encoding UTF8: 0x00", which is how the first cut was caught — and any
	// printable one is a value a key could theoretically hold.
	where := ` WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3
		    AND (expires_at IS NULL OR expires_at > NOW())`
	args := []any{tenantID, string(scope), scopeID}
	for _, prefix := range excludeKeyPrefixes {
		if prefix == "" {
			continue
		}
		args = append(args, escapeLikePrefix(prefix)+"%")
		where += fmt.Sprintf(` AND key NOT LIKE $%d ESCAPE '\'`, len(args))
	}
	// RFC HW Q8: previous values are held data and count against the quota until
	// swept — their bytes only, since a previous value is not a key of its own.
	q := `SELECT (SELECT COUNT(*) FROM memory` + where + ` AND superseded_at IS NULL),
	             (SELECT COALESCE(SUM(LENGTH(key) + LENGTH(value::text)), 0) FROM memory` + where + ` AND superseded_at IS NULL)
	           + (SELECT COALESCE(SUM(LENGTH(key) + LENGTH(value::text)), 0) FROM memory_prev` + where + `)`
	var keys, bytes int64
	err := s.pool.QueryRow(ctx, q, args...).Scan(&keys, &bytes)
	if err != nil {
		return 0, 0, fmt.Errorf("memory scope usage: %w", err)
	}
	return int(keys), int(bytes), nil
}

// MemorySweep deletes every Memory row whose expires_at has passed.
// Single atomic DELETE so concurrent sweepers race correctly.
func (s *Store) MemorySweep(ctx context.Context) (int, error) {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM memory WHERE expires_at IS NOT NULL AND expires_at <= NOW()`,
	)
	if err != nil {
		return 0, fmt.Errorf("memory sweep: %w", err)
	}
	// A previous value ends with the key's own expiry (RFC HW §3.5).
	if _, err := s.pool.Exec(ctx, `DELETE FROM memory_prev WHERE expires_at IS NOT NULL AND expires_at <= NOW()`); err != nil {
		return 0, fmt.Errorf("memory sweep previous: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// ---- RFC BL P2: background memory consolidation substrate ----

// MemorySupersede soft-archives one base-memory row. The WHERE clause's
// `superseded_at IS NULL` makes it idempotent — a re-supersede does not
// re-stamp the timestamp — and a missing key is a clean 0-row no-op.
func (s *Store) MemorySupersede(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE memory SET superseded_at = $5
		 WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 AND key = $4
		   AND superseded_at IS NULL`,
		tenantID, string(scope), scopeID, key, time.Now().UTC(),
	)
	if err != nil {
		return fmt.Errorf("memory supersede: %w", err)
	}
	return nil
}

// MemoryPendingEnqueue appends one durable consolidation-queue row. ID is
// generated when empty; CreatedAt defaults to now(); an empty payload stores
// JSON null so the NOT NULL JSONB constraint holds.
func (s *Store) MemoryPendingEnqueue(ctx context.Context, row store.MemoryPendingRow) error {
	if row.ID == "" {
		row.ID = newID("mp_")
	}
	createdAt := row.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	payload := row.Payload
	if len(payload) == 0 {
		payload = json.RawMessage("null")
	}
	_, err := s.pool.Exec(ctx,
		`INSERT INTO memory_pending
		   (id, tenant_id, scope, scope_id, payload, origin, source_session_id, source_run_id, created_at)
		 VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9)`,
		row.ID, row.TenantID, string(row.Scope), row.ScopeID, string(payload),
		nullableString(row.Origin), nullableString(row.SourceSessionID), nullableString(row.SourceRunID), createdAt,
	)
	if err != nil {
		return fmt.Errorf("memory pending enqueue: %w", err)
	}
	return nil
}

// MemoryPendingDrain returns up to limit un-drained rows oldest-first. It does
// NOT mark them drained (ack is separate — at-least-once).
func (s *Store) MemoryPendingDrain(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID string, limit int) ([]store.MemoryPendingRow, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, tenant_id, scope, scope_id, payload::text, origin, source_session_id, source_run_id, created_at, drained_at
		 FROM memory_pending
		 WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 AND drained_at IS NULL
		 ORDER BY created_at ASC, id ASC
		 LIMIT $4`,
		tenantID, string(scope), scopeID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("memory pending drain: %w", err)
	}
	defer rows.Close()
	var out []store.MemoryPendingRow
	for rows.Next() {
		var (
			r           store.MemoryPendingRow
			scopeStr    string
			payloadText []byte
			origin      *string
			srcSession  *string
			srcRun      *string
			drainedAt   *time.Time
		)
		if err := rows.Scan(&r.ID, &r.TenantID, &scopeStr, &r.ScopeID, &payloadText, &origin, &srcSession, &srcRun, &r.CreatedAt, &drainedAt); err != nil {
			return nil, fmt.Errorf("memory pending drain scan: %w", err)
		}
		r.Scope = store.MemoryScope(scopeStr)
		r.Payload = json.RawMessage(payloadText)
		if origin != nil {
			r.Origin = *origin
		}
		if srcSession != nil {
			r.SourceSessionID = *srcSession
		}
		if srcRun != nil {
			r.SourceRunID = *srcRun
		}
		if drainedAt != nil {
			r.DrainedAt = *drainedAt
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memory pending drain iter: %w", err)
	}
	return out, nil
}

// MemoryPendingGet is a point lookup by id within (tenant, scope, scopeID).
// Those three ARE the authorization check — a foreign row is simply not found.
// Deliberately no drained_at filter: the caller resolving provenance has already
// drained the row it is asking about.
func (s *Store) MemoryPendingGet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, id string) (store.MemoryPendingRow, error) {
	var (
		r           store.MemoryPendingRow
		scopeStr    string
		payloadText []byte
		origin      *string
		srcSession  *string
		srcRun      *string
		drainedAt   *time.Time
	)
	err := s.pool.QueryRow(ctx,
		`SELECT id, tenant_id, scope, scope_id, payload::text, origin, source_session_id, source_run_id, created_at, drained_at
		 FROM memory_pending
		 WHERE id = $1 AND tenant_id = $2 AND scope = $3 AND scope_id = $4`,
		id, tenantID, string(scope), scopeID,
	).Scan(&r.ID, &r.TenantID, &scopeStr, &r.ScopeID, &payloadText, &origin, &srcSession, &srcRun, &r.CreatedAt, &drainedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.MemoryPendingRow{}, &store.ErrNotFound{Kind: "memory_pending", ID: id}
	}
	if err != nil {
		return store.MemoryPendingRow{}, fmt.Errorf("memory pending get: %w", err)
	}
	r.Scope = store.MemoryScope(scopeStr)
	r.Payload = json.RawMessage(payloadText)
	if origin != nil {
		r.Origin = *origin
	}
	if srcSession != nil {
		r.SourceSessionID = *srcSession
	}
	if srcRun != nil {
		r.SourceRunID = *srcRun
	}
	if drainedAt != nil {
		r.DrainedAt = *drainedAt
	}
	return r, nil
}

// MemoryPendingAck marks the given ids drained. `AND drained_at IS NULL` keeps
// it idempotent — an already-acked row is not re-stamped; an unknown id is
// silently skipped. An empty slice is a no-op.
func (s *Store) MemoryPendingAck(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx,
		`UPDATE memory_pending SET drained_at = $1
		 WHERE tenant_id = $2 AND scope = $3 AND scope_id = $4
		   AND id = ANY($5) AND drained_at IS NULL`,
		time.Now().UTC(), tenantID, string(scope), scopeID, ids,
	)
	if err != nil {
		return fmt.Errorf("memory pending ack: %w", err)
	}
	return nil
}

// MemoryPendingPruneDrained deletes up to limit rows acked before `before`.
// Undrained rows are never touched.
func (s *Store) MemoryPendingPruneDrained(ctx context.Context, before time.Time, limit int) (int, error) {
	if limit <= 0 {
		limit = 1000
	}
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM memory_pending WHERE id IN (
		   SELECT id FROM memory_pending
		    WHERE drained_at IS NOT NULL AND drained_at < $1
		    LIMIT $2)`,
		before.UTC(), limit,
	)
	if err != nil {
		return 0, fmt.Errorf("memory pending prune drained: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// MemoryPendingTargets returns the scope ids under (tenant, scope) with queued
// undrained work, the longest-waiting first.
func (s *Store) MemoryPendingTargets(ctx context.Context, tenantID string, scope store.MemoryScope, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx,
		`SELECT scope_id FROM memory_pending
		 WHERE tenant_id = $1 AND scope = $2 AND drained_at IS NULL
		 GROUP BY scope_id
		 ORDER BY MIN(created_at) ASC, scope_id ASC
		 LIMIT $3`,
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
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memory pending targets: %w", err)
	}
	return out, nil
}

// MemoryPendingTargetsAllTenants returns every (tenant, scope id) under scope
// with queued undrained work, the longest-waiting first.
func (s *Store) MemoryPendingTargetsAllTenants(ctx context.Context, scope store.MemoryScope, limit int) ([]store.MemoryPendingTarget, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx,
		`SELECT tenant_id, scope_id FROM memory_pending
		 WHERE scope = $1 AND drained_at IS NULL
		 GROUP BY tenant_id, scope_id
		 ORDER BY MIN(created_at) ASC, tenant_id ASC, scope_id ASC
		 LIMIT $2`,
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
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memory pending targets (all tenants): %w", err)
	}
	return out, nil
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
	rows, err := s.pool.Query(ctx,
		`SELECT id, tenant_id, scope, scope_id, payload::text, origin, source_session_id, source_run_id, created_at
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
			r           store.MemoryPendingRow
			scopeStr    string
			payloadText []byte
			origin      *string
			srcSession  *string
			srcRun      *string
		)
		if err := rows.Scan(&r.ID, &r.TenantID, &scopeStr, &r.ScopeID, &payloadText, &origin, &srcSession, &srcRun, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("read memory_pending: %w", err)
		}
		r.Scope = store.MemoryScope(scopeStr)
		r.Payload = json.RawMessage(payloadText)
		if origin != nil {
			r.Origin = *origin
		}
		if srcSession != nil {
			r.SourceSessionID = *srcSession
		}
		if srcRun != nil {
			r.SourceRunID = *srcRun
		}
		if err := store.CheckRow(r, check); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read memory_pending: %w", err)
	}
	return out, nil
}

// SnapshotRestoreMemoryPending inserts one queue row un-drained; a row already
// on the id stands, drained or not.
func (s *Store) SnapshotRestoreMemoryPending(ctx context.Context, row store.MemoryPendingRow) (bool, error) {
	if row.ID == "" {
		return false, fmt.Errorf("snapshot restore memory_pending: id required")
	}
	createdAt := row.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	payload := row.Payload
	if len(payload) == 0 {
		payload = json.RawMessage("null")
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO memory_pending
		   (id, tenant_id, scope, scope_id, payload, origin, source_session_id, source_run_id, created_at)
		 VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9)
		 ON CONFLICT (id) DO NOTHING`,
		row.ID, row.TenantID, string(row.Scope), row.ScopeID, string(payload),
		nullableString(row.Origin), nullableString(row.SourceSessionID), nullableString(row.SourceRunID), createdAt,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore memory_pending: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// MemoryCursorGet is a get-or-default: a target with no row returns a
// zero-watermark, unleased row rather than ErrNotFound.
func (s *Store) MemoryCursorGet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID string) (store.MemoryCursorRow, error) {
	out := store.MemoryCursorRow{TenantID: tenantID, Scope: scope, ScopeID: scopeID}
	var (
		completedAt *time.Time
		expiresAt   *time.Time
	)
	err := s.pool.QueryRow(ctx,
		`SELECT watermark_completed_at, watermark_session_id, leased_by, lease_expires_at, updated_at
		 FROM memory_cursors WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3`,
		tenantID, string(scope), scopeID,
	).Scan(&completedAt, &out.WatermarkSessionID, &out.LeasedBy, &expiresAt, &out.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return store.MemoryCursorRow{}, fmt.Errorf("memory cursor get: %w", err)
	}
	if completedAt != nil {
		out.WatermarkCompletedAt = *completedAt
	}
	if expiresAt != nil {
		out.LeaseExpiresAt = *expiresAt
	}
	return out, nil
}

// MemoryCursorLease atomically acquires the lease via a single conditional
// upsert: a fresh INSERT always wins; an existing row is updated only when the
// DO UPDATE WHERE holds (unleased, expired, or already owner). RowsAffected == 1
// ⇒ acquired. Two replicas racing the same target can never both acquire.
func (s *Store) MemoryCursorLease(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, owner string, now time.Time, ttl time.Duration) (store.MemoryCursorRow, bool, error) {
	expires := now.Add(ttl)
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO memory_cursors (tenant_id, scope, scope_id, leased_by, lease_expires_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 ON CONFLICT (tenant_id, scope, scope_id) DO UPDATE SET
		    leased_by = EXCLUDED.leased_by,
		    lease_expires_at = EXCLUDED.lease_expires_at,
		    updated_at = EXCLUDED.updated_at
		 WHERE memory_cursors.leased_by = ''
		    OR memory_cursors.lease_expires_at IS NULL
		    OR memory_cursors.lease_expires_at <= $6
		    OR memory_cursors.leased_by = $4`,
		tenantID, string(scope), scopeID, owner, expires, now,
	)
	if err != nil {
		return store.MemoryCursorRow{}, false, fmt.Errorf("memory cursor lease: %w", err)
	}
	acquired := tag.RowsAffected() > 0
	row, gerr := s.MemoryCursorGet(ctx, tenantID, scope, scopeID)
	if gerr != nil {
		return store.MemoryCursorRow{}, acquired, gerr
	}
	return row, acquired, nil
}

// MemoryCursorAdvance advances the composite watermark monotonically IFF owner
// holds a non-expired lease. The ownership predicate is the UPDATE's WHERE
// (RowsAffected == 0 ⇒ "not lease owner"); the monotonic guard lives in the SET
// CASE so a backward/equal advance while the lease is held is a clean no-op.
func (s *Store) MemoryCursorAdvance(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, owner string, completedAt time.Time, sessionID string) error {
	now := time.Now().UTC()
	tag, err := s.pool.Exec(ctx,
		`UPDATE memory_cursors SET
		    watermark_completed_at = CASE
		      WHEN watermark_completed_at IS NULL
		        OR $5 > watermark_completed_at
		        OR ($5 = watermark_completed_at AND $6 > watermark_session_id)
		      THEN $5 ELSE watermark_completed_at END,
		    watermark_session_id = CASE
		      WHEN watermark_completed_at IS NULL
		        OR $5 > watermark_completed_at
		        OR ($5 = watermark_completed_at AND $6 > watermark_session_id)
		      THEN $6 ELSE watermark_session_id END,
		    updated_at = $7
		 WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3
		   AND leased_by = $4 AND lease_expires_at > $7`,
		tenantID, string(scope), scopeID, owner, completedAt, sessionID, now,
	)
	if err != nil {
		return fmt.Errorf("memory cursor advance: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("memory cursor advance: not lease owner (owner=%q)", owner)
	}
	return nil
}

// MemoryCursorRelease clears the lease IFF held by owner. Idempotent no-op
// otherwise; the watermark is untouched.
func (s *Store) MemoryCursorRelease(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, owner string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE memory_cursors SET leased_by = '', lease_expires_at = NULL, updated_at = $4
		 WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 AND leased_by = $5`,
		tenantID, string(scope), scopeID, time.Now().UTC(), owner,
	)
	if err != nil {
		return fmt.Errorf("memory cursor release: %w", err)
	}
	return nil
}

// MemoryCursorReleaseByOwner is the Postgres mirror. See the interface doc.
func (s *Store) MemoryCursorReleaseByOwner(ctx context.Context, owner string) (int, error) {
	if owner == "" {
		return 0, nil
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE memory_cursors SET leased_by = '', lease_expires_at = NULL, updated_at = $1
		 WHERE leased_by = $2`,
		time.Now().UTC(), owner,
	)
	if err != nil {
		return 0, fmt.Errorf("memory cursor release by owner: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// ---- v0.8.4 Channel tool ----
//
// Postgres mirror of the SQLite implementation. Reads filter expired
// rows at the WHERE clause; the sweeper is best-effort cleanup, not a
// correctness anchor. payload is JSONB so future filter primitives
// can use @> / -> without a migration.

// ChannelPublish appends one message and (if maxMessages > 0) trims
// the channel down to maxMessages oldest-first inside the same txn.
// Returns the new id + the count of rows trimmed (lossy-on-overflow).
//
// v0.8.6: visible_at + published_by_user_id are honoured. Deferred
// publishes (VisibleAt > now) land in storage immediately but are
// hidden from reads until visible_at <= now; the tool layer schedules
// a Bus.Notify(channel) at visible_at so long-poll subscribers wake.
//
// visible_at is stamped by the SERVER clock for an immediate publish,
// because channelRead filters `visible_at <= NOW()` on that same clock.
// It used to be stamped here in Go, which straddled two unrelated
// clocks: where the application host's clock leads the database's — a
// few ms is routine with a containerised Postgres, and Docker Desktop
// re-drifts it within the hour — a just-published message sat in the
// database's future and was invisible to the publisher's own next read.
// Channel.await / Channel.broadcast ride that read path, so the messages
// went intermittently missing in production, not only under test.
//
// GREATEST does the clamp that the Go code used to: a caller-supplied
// visible_at in the future is a DEFERRED publish and is honoured as
// given (it is the caller's schedule, not a clock reading), while an
// unset or already-past value collapses to the server's clock. Doing it
// in SQL is what keeps the immediate case off the caller's clock — a
// Go-side comparison would need a client-clock `now` to compare against
// and would reintroduce the straddle it is meant to remove.
//
// The server clock is read with clock_timestamp() after the stream lock,
// not NOW(): see channel_stream_lock.go for why a stamp taken at the
// transaction's start could commit behind a reader's cursor.
func (s *Store) ChannelPublish(ctx context.Context, msg store.ChannelMessage, maxMessages int) (string, int, error) {
	now := s.now().UTC()
	msg.ID = store.MintChannelMessageID(now)
	msg.PublishedAt = now

	// nil => "no caller-supplied visible_at", so GREATEST/COALESCE below
	// falls through to NOW(). Deliberately NOT pre-clamped against the
	// process clock.
	var visibleAt any
	if !msg.VisibleAt.IsZero() {
		visibleAt = msg.VisibleAt.UTC()
	}

	var expiresAt any
	if !msg.ExpiresAt.IsZero() {
		expiresAt = msg.ExpiresAt.UTC()
	}
	var publishedByUserID any
	if msg.PublishedByUserID != "" {
		publishedByUserID = msg.PublishedByUserID
	}

	// Retry only the Begin call — once the tx is open the
	// connection is pinned and subsequent ops on it cannot fail
	// with SQLSTATE 53300 (the conn already exists). Mid-tx errors
	// (broken pipe, EOF) are NOT retryable here because INSERT may
	// have committed before the wire dropped.
	var tx pgx.Tx
	if err := retryOnTransientConn(ctx, func() error {
		var beginErr error
		tx, beginErr = s.pool.Begin(ctx)
		return beginErr
	}); err != nil {
		return "", 0, fmt.Errorf("channel publish begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockChannelStreamForWrite(ctx, tx, msg.TenantID, msg.Channel, msg.Scope, msg.ScopeID); err != nil {
		return "", 0, fmt.Errorf("channel publish lock: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO channel_messages (id, channel, scope, scope_id, payload, published_at, expires_at, visible_at, published_by_user_id, tenant_id,
		                               origin, hook_tenant, requested_visible_at)
		 VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, GREATEST(clock_timestamp(), COALESCE($8::timestamptz, clock_timestamp())), $9, $10, $11, $12, $13)`,
		msg.ID, msg.Channel, string(msg.Scope), msg.ScopeID, string(msg.Payload),
		now, expiresAt, visibleAt, publishedByUserID, msg.TenantID,
		msg.Origin, nullIfEmpty(msg.HookTenant), timeOrNil(msg.RequestedVisibleAt),
	); err != nil {
		return "", 0, fmt.Errorf("channel publish insert: %w", err)
	}

	dropped := 0
	if maxMessages > 0 {
		// The `id != $5` clause is the race guard: under READ
		// COMMITTED, two concurrent publishers to the same
		// (channel, scope, scope_id) can each see the other's
		// committed row inside their own trim subquery. Without the
		// guard, A's INSERT X + concurrent B's commit of Y > X means
		// A's trim picks Y as top-N (excluding X by lex order) and
		// A's DELETE removes its own just-inserted X. A then
		// commits and reports success to its caller, but X is gone.
		// With the guard, the just-inserted row is never in the
		// DELETE candidate set under any race.
		//
		// Trade-off: under sustained concurrent overflow, the table
		// may briefly exceed maxMessages by k (one extra row per
		// concurrent publisher whose trim races). The next trim
		// converges. This is the right safety property: no message
		// that was reported as published is ever silently lost.
		// v0.8.6: ORDER BY (visible_at, id) DESC to match the read
		// path's delivery order — see the sqlite adapter for the
		// full rationale. With pure id DESC, a deferred message
		// published earlier but with a future visible_at would sort
		// BEFORE a later immediate publish; the trim would silently
		// drop the deferred row before it became deliverable.
		tag, err := tx.Exec(ctx,
			`DELETE FROM channel_messages
			 WHERE tenant_id = $6 AND channel = $1 AND scope = $2 AND scope_id = $3
			   AND id != $5
			   AND id NOT IN (
			     SELECT id FROM channel_messages
			      WHERE tenant_id = $6 AND channel = $1 AND scope = $2 AND scope_id = $3
			      ORDER BY visible_at DESC, id DESC
			      LIMIT $4
			   )`,
			msg.Channel, string(msg.Scope), msg.ScopeID, maxMessages, msg.ID, msg.TenantID,
		)
		if err != nil {
			return "", 0, fmt.Errorf("channel publish trim: %w", err)
		}
		dropped = int(tag.RowsAffected())
	}
	commitStart := time.Now()
	if err := tx.Commit(ctx); err != nil {
		return "", 0, fmt.Errorf("channel publish commit: %w", err)
	}
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		// Debug-level only (the pool stats are not free on the publish
		// path). Bracket the commit so we can correlate publish-side commit
		// duration with subscriber-side notify_lag_ms (logged from
		// channel.go readWithRetry). If commit_us is large and
		// notify_lag_ms small, the race window is not "notify before
		// commit" — the subscriber genuinely raced a fresh snapshot
		// against an MVCC-visible row. Microseconds, not milliseconds,
		// because most commits land in the 200-800µs band at our
		// concurrency level.
		st := s.pool.Stat()
		slog.DebugContext(ctx, "channel publish", "channel", msg.Channel, "id", msg.ID, "commit_us", time.Since(commitStart).Microseconds(),
			"pool_total", st.TotalConns(), "pool_acquired", st.AcquiredConns(), "pool_idle", st.IdleConns())
	}
	return msg.ID, dropped, nil
}

// ChannelSubscribe reads up to `limit` messages newer than fromCursor.
// fromCursor == "" || "cur_0" → from the oldest non-expired row.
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

// ChannelPeek is identical to Subscribe at the storage layer — the
// difference is purely semantic (whether the tool layer commits the
// returned cursor on the next call).
func (s *Store) ChannelPeek(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID, fromCursor string, limit int) ([]store.ChannelMessage, error) {
	msgs, _, err := s.channelRead(ctx, sharedCursorKey(tenantID, channel, scope, scopeID), fromCursor, limit)
	return msgs, err
}

// ChannelRelease makes the `count` oldest held messages deliverable now.
//
// SELECT ... FOR UPDATE, then UPDATE, in one transaction: under READ COMMITTED
// two concurrent releases would otherwise pick the same rows and each report
// them as its own. FOR UPDATE makes the second wait, and when it proceeds the
// re-checked predicate no longer matches the rows the first took, so it moves
// on to the next held messages instead of double-releasing.
//
// The UPDATE re-states the held predicate for the same reason.
//
// The release instant is clock_timestamp() under the stream lock, not NOW():
// see channel_stream_lock.go.
func (s *Store) ChannelRelease(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID string, count int) ([]string, int, error) {
	if count <= 0 {
		count = 1
	}
	held := store.ChannelHeldVisibleAt()

	var tx pgx.Tx
	if err := retryOnTransientConn(ctx, func() error {
		var beginErr error
		tx, beginErr = s.pool.Begin(ctx)
		return beginErr
	}); err != nil {
		return nil, 0, fmt.Errorf("channel release begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockChannelStreamForWrite(ctx, tx, tenantID, channel, scope, scopeID); err != nil {
		return nil, 0, fmt.Errorf("channel release lock: %w", err)
	}

	rows, err := tx.Query(ctx,
		`SELECT id FROM channel_messages
		  WHERE tenant_id = $1 AND channel = $2 AND scope = $3 AND scope_id = $4
		    AND visible_at = $5
		    AND (expires_at IS NULL OR expires_at > NOW())
		  ORDER BY id ASC
		  LIMIT $6
		  FOR UPDATE`,
		tenantID, channel, string(scope), scopeID, held, count)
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
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	for _, id := range ids {
		if _, err := tx.Exec(ctx,
			`UPDATE channel_messages SET visible_at = clock_timestamp() WHERE id = $1 AND visible_at = $2`,
			id, held); err != nil {
			return nil, 0, fmt.Errorf("channel release update: %w", err)
		}
	}

	var stillHeld int
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM channel_messages
		  WHERE tenant_id = $1 AND channel = $2 AND scope = $3 AND scope_id = $4
		    AND visible_at = $5
		    AND (expires_at IS NULL OR expires_at > NOW())`,
		tenantID, channel, string(scope), scopeID, held).Scan(&stillHeld); err != nil {
		return nil, 0, fmt.Errorf("channel release remaining: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, 0, fmt.Errorf("channel release commit: %w", err)
	}
	return ids, stillHeld, nil
}

func (s *Store) ChannelStats(ctx context.Context) ([]store.ChannelStats, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT tenant_id, channel, COUNT(*),
		       MIN(visible_at) FILTER (WHERE visible_at < $1), MAX(visible_at) FILTER (WHERE visible_at < $1),
		       COUNT(*) FILTER (WHERE visible_at = $1), COUNT(*) FILTER (WHERE visible_at = $2)
		FROM channel_messages
		WHERE (expires_at IS NULL OR expires_at > NOW())
		GROUP BY tenant_id, channel
		ORDER BY tenant_id, channel`, store.ChannelHeldVisibleAt(), store.ChannelHookHeldVisibleAt())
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
			oldest, newest   *time.Time
			nHeld, nAwaiting int64
		)
		if err := rows.Scan(&tenantID, &name, &count, &oldest, &newest, &nHeld, &nAwaiting); err != nil {
			return nil, fmt.Errorf("channel stats scan: %w", err)
		}
		st := store.ChannelStats{Channel: name, TenantID: tenantID, MessageCount: count, Held: nHeld, AwaitingHooks: nAwaiting}
		if oldest != nil {
			st.OldestVisibleAt = oldest.UTC()
		}
		if newest != nil {
			st.NewestVisibleAt = newest.UTC()
		}
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("channel stats iterate: %w", err)
	}
	return out, nil
}

// BackfillAgentDefContentSHA256 — see store.Store doc.
func (s *Store) BackfillAgentDefContentSHA256(ctx context.Context, signFn func(name string, def []byte) (string, error)) (int, error) {
	return s.backfillContentSHA256(ctx, "agent_defs", signFn)
}

// BackfillAgentDefSystemPromptBase — see store.Store doc.
func (s *Store) BackfillAgentDefSystemPromptBase(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx, `SELECT def_id, definition FROM agent_defs`)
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
		if _, err := s.pool.Exec(ctx,
			`UPDATE agent_defs SET definition = $1 WHERE def_id = $2`,
			updated, p.DefID); err != nil {
			return n, fmt.Errorf("backfill system_prompt_base update %s: %w", p.DefID, err)
		}
		n++
	}
	return n, nil
}

// BackfillSkillDefContentSHA256 — mirror.
func (s *Store) BackfillSkillDefContentSHA256(ctx context.Context, signFn func(name string, def []byte) (string, error)) (int, error) {
	return s.backfillContentSHA256(ctx, "skill_defs", signFn)
}

func (s *Store) backfillContentSHA256(ctx context.Context, table string, signFn func(name string, def []byte) (string, error)) (int, error) {
	if table != "agent_defs" && table != "skill_defs" && table != "mcp_server_defs" {
		return 0, fmt.Errorf("backfill: unexpected table %q", table)
	}
	rows, err := s.pool.Query(ctx,
		`SELECT def_id, name, definition::text FROM `+table+` WHERE content_sha256 IS NULL OR content_sha256 = ''`)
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
		var defText string
		if err := rows.Scan(&p.DefID, &p.Name, &defText); err != nil {
			rows.Close()
			return 0, fmt.Errorf("backfill %s scan: %w", table, err)
		}
		p.Def = []byte(defText)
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
		if _, err := s.pool.Exec(ctx,
			`UPDATE `+table+` SET content_sha256 = $1 WHERE def_id = $2`,
			hash, p.DefID); err != nil {
			return n, fmt.Errorf("backfill %s update def_id=%s: %w", table, p.DefID, err)
		}
		n++
	}
	return n, nil
}

// channelRead is the shared read body. Filters expired + invisible
// rows at WHERE; orders by (visible_at, id) tuple so deferred
// messages don't get skipped by subscribers that already progressed
// past their publish-time id (v0.8.6).
//
// The visibility predicate reads the SERVER clock (NOW()), and so does
// the visible_at that ChannelPublish stamps for an immediate publish —
// deliberately one clock on both sides. Binding a process-side `now` here would
// work for a single replica but let two replicas with skewed clocks
// disagree about whether the same message is visible; the database is
// the one clock every replica already shares. See ChannelPublish for the
// write half.
//
// The read runs under the exclusive lock of each stream it reads, so it never
// returns a position past a writer still committing; see
// channel_stream_lock.go.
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
		if ownFromStart, err = ownLayerFromStart(ctx, s.pool, tenantID, channel, scope, scopeID, fromCursor, cursorMsgID); err != nil {
			return nil, "", fmt.Errorf("channel read cursor: %w", err)
		}
	}

	// queryChannelStreamsLocked retries transient connection-acquire errors
	// so a launch-storm subscriber doesn't read empty + wake the
	// readWithRetry bounded-retry path unnecessarily.
	var (
		rows pgx.Rows
		done func() error
	)
	if fromOldest {
		rows, done, err = s.queryChannelStreamsLocked(ctx, []string{own, shared}, channel, scope, scopeID,
			`SELECT id, payload::text, published_at, expires_at, visible_at, published_by_user_id, tenant_id, COALESCE(origin, '')
			 FROM channel_messages
			 WHERE tenant_id IN ($5, $6) AND channel = $1 AND scope = $2 AND scope_id = $3
			   AND visible_at <= NOW()
			   AND (expires_at IS NULL OR expires_at > NOW())
			 ORDER BY visible_at ASC, id ASC
			 LIMIT $4`,
			channel, string(scope), scopeID, limit, own, shared)
	} else {
		// With ownFromStart the cursor bounds the operator layer only
		// (own, $7, is then a tenant, never the operator's "").
		after := `(visible_at > $4 OR (visible_at = $4 AND id > $5))`
		if ownFromStart {
			after = `(tenant_id = $7 OR ` + after + `)`
		}
		rows, done, err = s.queryChannelStreamsLocked(ctx, []string{own, shared}, channel, scope, scopeID,
			`SELECT id, payload::text, published_at, expires_at, visible_at, published_by_user_id, tenant_id, COALESCE(origin, '')
			 FROM channel_messages
			 WHERE tenant_id IN ($7, $8) AND channel = $1 AND scope = $2 AND scope_id = $3
			   AND visible_at <= NOW()
			   AND (expires_at IS NULL OR expires_at > NOW())
			   AND `+after+`
			 ORDER BY visible_at ASC, id ASC
			 LIMIT $6`,
			channel, string(scope), scopeID,
			cursorVisibleAt.UTC(), cursorMsgID, limit, own, shared)
	}
	if err != nil {
		return nil, "", fmt.Errorf("channel read: %w", err)
	}
	defer func() { _ = done() }()
	defer rows.Close()

	var msgs []store.ChannelMessage
	var lastVisibleAt time.Time
	var lastID string
	for rows.Next() {
		var (
			id                string
			payloadText       []byte
			publishedAt       time.Time
			expiresAt         *time.Time
			visibleAt         time.Time
			publishedByUserID *string
			msgTenant         string
			msgOrigin         string
		)
		if err := rows.Scan(&id, &payloadText, &publishedAt, &expiresAt, &visibleAt, &publishedByUserID, &msgTenant, &msgOrigin); err != nil {
			return nil, "", fmt.Errorf("channel read scan: %w", err)
		}
		msg := store.ChannelMessage{
			ID:          id,
			Channel:     channel,
			TenantID:    msgTenant,
			Origin:      msgOrigin,
			Scope:       scope,
			ScopeID:     scopeID,
			Payload:     json.RawMessage(payloadText),
			PublishedAt: publishedAt,
			VisibleAt:   visibleAt,
		}
		if expiresAt != nil {
			msg.ExpiresAt = *expiresAt
		}
		if publishedByUserID != nil {
			msg.PublishedByUserID = *publishedByUserID
		}
		msgs = append(msgs, msg)
		lastVisibleAt = visibleAt
		lastID = id
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("channel read rows: %w", err)
	}
	rows.Close()
	if err := done(); err != nil {
		return nil, "", fmt.Errorf("channel read: %w", err)
	}
	var nextCursor string
	if lastID != "" {
		nextCursor = store.EncodeChannelCursor(lastVisibleAt, lastID)
	}
	return msgs, nextCursor, nil
}

// ChannelAck advances the per-subscriber committed cursor. Rejects
// cursor values older than the currently committed one (lexicographic
// order matches tuple order because the v0.8.6 cursor format encodes
// visible_at as a fixed-width hex prefix). Idempotent on re-ack.
func (s *Store) ChannelAck(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID, cursor string) error {
	return s.ChannelAckAs(ctx, sharedCursorKey(tenantID, channel, scope, scopeID), cursor)
}

// ChannelAckAs commits one subscriber's cursor; see ChannelAck.
func (s *Store) ChannelAckAs(ctx context.Context, key store.ChannelCursorKey, cursor string) error {
	if cursor == "" || cursor == "cur_0" {
		return nil
	}
	// Validate format — reject legacy `msg_<hex>` cursors and garbage
	// rather than silently storing them.
	if _, _, _, err := store.DecodeChannelCursor(cursor); err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("channel ack begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Against the subscriber's OWN cursor, not the operator-layer fallback: a
	// tenant that has never acked reads its own layer from the start (see
	// ownLayerFromStart), so its first ack can lie before the operator's
	// cursor without rewinding anything it holds.
	existing, _, err := cursorOf(ctx, tx, key.TenantID, key)
	if err != nil {
		return fmt.Errorf("channel ack lookup: %w", err)
	}
	if existing != "" && cursor < existing {
		return store.ErrChannelCursorRegression
	}
	if existing == cursor {
		return tx.Commit(ctx) // idempotent
	}

	// The check above reads what was committed then; another ack can commit a
	// later cursor before this upsert gets the row. The WHERE is evaluated on
	// the row as it is once locked, so the cursor only ever moves forward. An
	// upsert that changes nothing is not an error: both acks were in flight at
	// once, and the result is the same as this one landing first. COLLATE "C"
	// is the byte order the check above compares in.
	now := time.Now().UTC()
	if _, err := tx.Exec(ctx,
		`INSERT INTO channel_cursors (channel, scope, scope_id, cursor, updated_at, tenant_id, subscriber)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)
		 ON CONFLICT (tenant_id, channel, scope, scope_id, subscriber) DO UPDATE SET
		    cursor = EXCLUDED.cursor,
		    updated_at = EXCLUDED.updated_at
		 WHERE EXCLUDED.cursor COLLATE "C" > channel_cursors.cursor COLLATE "C"`,
		key.Channel, string(key.Scope), key.ScopeID, cursor, now, key.TenantID, key.Subscriber,
	); err != nil {
		return fmt.Errorf("channel ack upsert: %w", err)
	}
	if err := sqlshared.TeamWalkLimitAckedTx(ctx, sqlshared.PostgresTx(tx), key, cursor); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ChannelCommittedCursor returns the most recent ack'd cursor, or "".
func (s *Store) ChannelCommittedCursor(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID string) (string, error) {
	return s.ChannelCommittedCursorAs(ctx, sharedCursorKey(tenantID, channel, scope, scopeID))
}

// ChannelCommittedCursorAs is one subscriber's committed cursor.
func (s *Store) ChannelCommittedCursorAs(ctx context.Context, key store.ChannelCursorKey) (string, error) {
	cursor, err := committedCursor(ctx, s.pool, key)
	if err != nil {
		return "", fmt.Errorf("channel committed: %w", err)
	}
	return cursor, nil
}

// committedCursor is a subscriber's cursor: its own tenant's, or — for the
// shared subscriber on a global channel it has never acked since the split —
// the operator layer's, the cursor every tenant shared before. A named
// subscriber never had one there.
func committedCursor(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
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
	QueryRow(context.Context, string, ...any) pgx.Row
}, tenantID string, key store.ChannelCursorKey) (string, bool, error) {
	var cursor string
	err := q.QueryRow(ctx,
		`SELECT cursor FROM channel_cursors WHERE tenant_id = $4 AND channel = $1 AND scope = $2 AND scope_id = $3 AND subscriber = $5`,
		key.Channel, string(key.Scope), key.ScopeID, tenantID, key.Subscriber,
	).Scan(&cursor)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return cursor, err == nil, err
}

// ownLayerFromStart reports whether a read from fromCursor takes the reader's
// own layer from the start and applies the cursor to the operator layer only.
// See the sqlite twin for the reasoning; the two must agree.
func ownLayerFromStart(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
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
	err = q.QueryRow(ctx,
		`SELECT 1 FROM channel_messages WHERE tenant_id = $1 AND channel = $2 AND scope = $3 AND scope_id = $4 AND id = $5`,
		tenantID, channel, string(scope), scopeID, cursorMsgID,
	).Scan(&ownMsg)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	return false, err
}

// ChannelTailCursor is the cursor of the newest message a read would return
// now; see store.ChannelStore.
func (s *Store) ChannelTailCursor(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID string) (string, error) {
	own, shared := store.ChannelReadTenants(tenantID, scope)
	var (
		id        string
		visibleAt time.Time
	)
	// Under the read lock like channelRead: a tail taken past a writer still
	// committing would start a listener after a message it should get.
	rows, done, err := s.queryChannelStreamsLocked(ctx, []string{own, shared}, channel, scope, scopeID,
		`SELECT id, visible_at FROM channel_messages
		  WHERE tenant_id IN ($4, $5) AND channel = $1 AND scope = $2 AND scope_id = $3
		    AND visible_at <= NOW()
		    AND (expires_at IS NULL OR expires_at > NOW())
		  ORDER BY visible_at DESC, id DESC
		  LIMIT 1`,
		channel, string(scope), scopeID, own, shared,
	)
	if err != nil {
		return "", fmt.Errorf("channel tail cursor: %w", err)
	}
	found := rows.Next()
	if found {
		err = rows.Scan(&id, &visibleAt)
	}
	rows.Close()
	if err == nil {
		err = rows.Err()
	}
	if doneErr := done(); err == nil {
		err = doneErr
	}
	if err != nil {
		return "", fmt.Errorf("channel tail cursor: %w", err)
	}
	if !found {
		return "", nil
	}
	return store.EncodeChannelCursor(visibleAt, id), nil
}

// ChannelActiveScopeIDs lists the streams with a message newer than after;
// see store.ChannelStore.
func (s *Store) ChannelActiveScopeIDs(ctx context.Context, tenantID, channel string, scope store.MemoryScope, after time.Time, afterScopeID string, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT scope_id FROM channel_messages
		  WHERE tenant_id = $1 AND channel = $2 AND scope = $3
		    AND visible_at > $4 AND visible_at <= NOW()
		    AND (expires_at IS NULL OR expires_at > NOW())
		    AND scope_id > $5
		  ORDER BY scope_id
		  LIMIT $6`,
		tenantID, channel, string(scope), after.UTC(), afterScopeID, limit)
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
	tag, err := s.pool.Exec(ctx, `DELETE FROM channel_cursors WHERE subscriber = $1`, subscriber)
	if err != nil {
		return 0, fmt.Errorf("channel delete subscriber: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// ChannelSweepRunCursors — see store.Store doc. The run id is what follows
// the "run:" prefix of the subscriber.
func (s *Store) ChannelSweepRunCursors(ctx context.Context) (int, error) {
	// #nosec G202 -- the IN list is $n placeholders
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM channel_cursors c
		 WHERE c.subscriber LIKE 'run:%'
		   AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.id = substring(c.subscriber from 5)
		                   AND r.status NOT IN (`+pgPlaceholders(1, len(store.TerminalRunStatuses))+`))`,
		store.TerminalRunStatusArgs()...)
	if err != nil {
		return 0, fmt.Errorf("channel sweep run cursors: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// ChannelListCursorsForScope — see store.Store doc. v0.9.x introspection.
func (s *Store) ChannelListCursorsForScope(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID string) ([]store.ChannelCursorEntry, error) {
	fallback := tenantID
	if store.ChannelCursorFallback(tenantID, scope) {
		fallback = store.ChannelOperatorTenant
	}
	// The subscriber's own cursor sorts first (a tenant id sorts after the
	// operator's ""), so a channel it has acked since the split shows that.
	rows, err := s.pool.Query(ctx,
		`SELECT channel, scope, scope_id, cursor, updated_at
		 FROM channel_cursors
		 WHERE tenant_id IN ($3, $4) AND scope = $1 AND scope_id = $2 AND subscriber = ''
		 ORDER BY channel ASC, tenant_id DESC`,
		string(scope), scopeID, tenantID, fallback,
	)
	if err != nil {
		return nil, fmt.Errorf("list channel cursors: %w", err)
	}
	defer rows.Close()
	out := []store.ChannelCursorEntry{}
	for rows.Next() {
		var entry store.ChannelCursorEntry
		var scopeStr string
		if err := rows.Scan(&entry.Channel, &scopeStr, &entry.ScopeID, &entry.Cursor, &entry.UpdatedAt); err != nil {
			return nil, err
		}
		if n := len(out); n > 0 && out[n-1].Channel == entry.Channel {
			continue
		}
		entry.Scope = store.MemoryScope(scopeStr)
		entry.UpdatedAt = entry.UpdatedAt.UTC()
		out = append(out, entry)
	}
	return out, rows.Err()
}

// ChannelSweepExpired drops every expired channel_messages row.
func (s *Store) ChannelSweepExpired(ctx context.Context) (int, error) {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM channel_messages WHERE expires_at IS NOT NULL AND expires_at <= NOW()`,
	)
	if err != nil {
		return 0, fmt.Errorf("channel sweep: %w", err)
	}
	return int(tag.RowsAffected()), sqlshared.TeamWalkLimitPrune(ctx, s.shared())
}

// ---- v0.8.5 Self-Evolution Substrate ----
//
// Postgres mirror of the SQLite implementation. Version-allocation
// lock uses pg_advisory_xact_lock(hashtextextended('agent_def:' || name, 0))
// inside the tx so concurrent forks against the same name serialise
// without locking the whole table. The aggregation kernel
// (computeAggregate / statsOf) is shared with sqlite.

// AgentDefCreate allocates the next version for row.Name under a
// per-name advisory lock and inserts. Validates parent_def_id.
func (s *Store) AgentDefCreate(ctx context.Context, row store.AgentDefRow) (store.AgentDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.AgentDefRow{}, fmt.Errorf("agent_def: def_id + name required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return store.AgentDefRow{}, fmt.Errorf("agent_def create begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Per-(tenant, name) advisory lock — serialises version allocation
	// against concurrent forks of the SAME (tenant, name). Different
	// (tenant, name) tuples proceed in parallel. The hash is
	// deterministic so the same tuple always hashes to the same lock
	// key. RFC N: tenant is part of the version-allocation scope so two
	// tenants' v1 don't collide on the UNIQUE(tenant_id, name, version).
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"agent_def:"+row.TenantID+":"+row.Name,
	); err != nil {
		return store.AgentDefRow{}, fmt.Errorf("agent_def create lock: %w", err)
	}

	if row.ParentDefID != "" {
		var n int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM agent_defs WHERE def_id = $1`, row.ParentDefID).Scan(&n); err != nil {
			return store.AgentDefRow{}, fmt.Errorf("agent_def create parent check: %w", err)
		}
		if n == 0 {
			return store.AgentDefRow{}, store.ErrAgentDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := tx.QueryRow(ctx, `SELECT MAX(version) FROM agent_defs WHERE tenant_id = $1 AND name = $2`, row.TenantID, row.Name).Scan(&maxVer); err != nil {
		return store.AgentDefRow{}, fmt.Errorf("agent_def create max version: %w", err)
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now().UTC()

	if _, err := tx.Exec(ctx, `
		INSERT INTO agent_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, content_sha256, tenant_id,
			operator_authored, code_author_class
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
		row.DefID, row.Name, row.Version, nullableString(row.ParentDefID),
		string(row.Definition), nullableString(row.Description),
		row.CreatedAt,
		nullableString(row.CreatedByAgentID), nullableString(row.CreatedByRunID),
		row.Retired, row.BootstrappedFromStatic,
		nullableString(row.ContentSHA256), row.TenantID,
		row.OperatorAuthored, row.CodeAuthorClass,
	); err != nil {
		return store.AgentDefRow{}, fmt.Errorf("agent_def insert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return store.AgentDefRow{}, fmt.Errorf("agent_def commit: %w", err)
	}
	return row, nil
}

// AgentDefGet returns one row by def_id.
func (s *Store) AgentDefGet(ctx context.Context, defID string) (store.AgentDefRow, error) {
	row, err := s.scanAgentDef(s.pool.QueryRow(ctx, agentDefSelect+` WHERE def_id = $1`, defID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.AgentDefRow{}, &store.ErrNotFound{Kind: "agent_def", ID: defID}
	}
	return row, err
}

// AgentDefGetByNameVersion returns one row by (name, version).
func (s *Store) AgentDefGetByNameVersion(ctx context.Context, name string, version int) (store.AgentDefRow, error) {
	row, err := s.scanAgentDef(s.pool.QueryRow(ctx, agentDefSelect+` WHERE name = $1 AND version = $2`, name, version))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.AgentDefRow{}, &store.ErrNotFound{Kind: "agent_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

// AgentDefListByName returns rows for one name, version DESC.
func (s *Store) AgentDefListByName(ctx context.Context, name string) ([]store.AgentDefRow, error) {
	rows, err := s.pool.Query(ctx, agentDefSelect+` WHERE name = $1 ORDER BY version DESC`, name)
	if err != nil {
		return nil, fmt.Errorf("agent_def list by name: %w", err)
	}
	defer rows.Close()
	return s.scanAgentDefRows(rows)
}

// AgentDefListChildren returns immediate children.
func (s *Store) AgentDefListChildren(ctx context.Context, parentDefID string) ([]store.AgentDefRow, error) {
	rows, err := s.pool.Query(ctx, agentDefSelect+` WHERE parent_def_id = $1 ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, fmt.Errorf("agent_def list children: %w", err)
	}
	defer rows.Close()
	return s.scanAgentDefRows(rows)
}

// AgentDefListNames returns one summary per distinct name.
func (s *Store) AgentDefListNames(ctx context.Context) ([]store.AgentDefNameSummary, error) {
	// RFC N: names are per-tenant; group by tenant_id so a name owned by
	// N tenants yields N rows (one per tenant) rather than merging them.
	rows, err := s.pool.Query(ctx, `
		SELECT
			d.tenant_id,
			d.name,
			COUNT(*)                                  AS version_count,
			COUNT(*) FILTER (WHERE d.retired = FALSE) AS live_version_count,
			MAX(d.version)                            AS latest_version,
			MAX(d.created_at)                         AS last_updated,
			COALESCE(a.def_id, '')                    AS active_def_id,
			COALESCE(ad.retired, FALSE)               AS active_retired
		FROM agent_defs d
		LEFT JOIN agent_def_active a ON a.name = d.name AND a.tenant_id = d.tenant_id
		LEFT JOIN agent_defs ad      ON ad.def_id = a.def_id
		GROUP BY d.tenant_id, d.name, a.def_id, ad.retired
		ORDER BY d.tenant_id, d.name`)
	if err != nil {
		return nil, fmt.Errorf("agent_def list names: %w", err)
	}
	defer rows.Close()

	var out []store.AgentDefNameSummary
	for rows.Next() {
		var s store.AgentDefNameSummary
		if err := rows.Scan(&s.TenantID, &s.Name, &s.VersionCount, &s.LiveVersionCount, &s.LatestVersion, &s.LastUpdated, &s.ActiveDefID, &s.ActiveRetired); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ListPurgeableRetiredDefVersions — RFC BM retention. created_at is TIMESTAMPTZ
// here, so olderThan binds directly. The row_number() window can't live in a
// WHERE (SQL disallows window functions there), so it's computed in a subselect
// (over the retired+old+non-active set) and the outer query filters rn >
// keepLastN, which also lets LIMIT apply to the final result.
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
	// interpolate. Values (cutoff/keepLastN/limit) stay parameterized. The two
	// NOT EXISTS clauses exclude (a) the active version and (b) any version still
	// referenced as a parent_def_id — so we never purge a version whose descendant
	// survives. This keeps lineage intact AND avoids the parent_def_id FK violation
	// a single batched DELETE of a still-referenced parent would trigger; a retired
	// chain drains leaf-first over successive ticks.
	args := []any{olderThan, keepLastN, limit}
	pinned := ""
	if defType == "hook" {
		// A run records the HookDef versions it resolved in its run_config
		// (pinned_hooks.defs: lookup key → def_id) and, when resumed after a
		// pause, fires exactly those, failing closed on one that no longer
		// exists. So a version a still-live run pinned must outlive retention.
		// "Live" is the same non-terminal test PrunableAgedSessions uses. The
		// scan reads the runs table once per sweep, as that query does. Only an
		// object-shaped defs counts (jsonb_each_text errors on anything else,
		// which would fail the whole sweep) — the only shape resume can read.
		//
		// Only the live database is consulted: a snapshot taken earlier may
		// carry a paused run pinning a version purged since, and restoring it
		// fails that run closed on resume.
		nTerm := len(store.TerminalRunStatuses)
		pinned = `
			  AND NOT EXISTS (
				SELECT 1 FROM runs r, jsonb_each_text(
					CASE WHEN jsonb_typeof(r.run_config->'pinned_hooks'->'defs') = 'object'
					     THEN r.run_config->'pinned_hooks'->'defs' END) p
				WHERE (r.status NOT IN (` + pgPlaceholders(4, nTerm) + `)
				       OR r.pause_state IN ('paused', 'pausing'))
				  AND p.value = d.def_id)`
		args = append(args, store.TerminalRunStatusArgs()...)
	}
	q := fmt.Sprintf(`
		SELECT def_id, tenant_id, name, version, definition::text, created_at
		FROM (
			SELECT d.def_id, d.tenant_id, d.name, d.version, d.definition, d.created_at,
			       ROW_NUMBER() OVER (PARTITION BY d.tenant_id, d.name ORDER BY d.version DESC) AS rn
			FROM %s d
			WHERE d.retired = TRUE
			  AND d.created_at < $1
			  AND NOT EXISTS (SELECT 1 FROM %s a WHERE a.def_id = d.def_id)
			  AND NOT EXISTS (SELECT 1 FROM %s c WHERE c.parent_def_id = d.def_id)%s
		) sub
		WHERE sub.rn > $2
		ORDER BY sub.tenant_id, sub.name, sub.version DESC
		LIMIT $3`, defsTable, activeTable, defsTable, pinned)
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("retention list %s: %w", defType, err)
	}
	defer rows.Close()

	var out []store.RetiredDefRef
	for rows.Next() {
		ref := store.RetiredDefRef{DefType: defType}
		var definition string
		if err := rows.Scan(&ref.DefID, &ref.TenantID, &ref.Name, &ref.Version, &definition, &ref.CreatedAt); err != nil {
			return nil, err
		}
		ref.Definition = json.RawMessage(definition)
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
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = id
	}
	// defsTable is allowlisted; the ids are parameterized.
	q := fmt.Sprintf(`DELETE FROM %s WHERE def_id IN (%s)`, defsTable, strings.Join(placeholders, ", "))
	res, err := s.pool.Exec(ctx, q, args...)
	if err != nil {
		return 0, fmt.Errorf("retention delete %s: %w", defType, err)
	}
	return int(res.RowsAffected()), nil
}

// AgentDefSetActive UPSERTs the agent_def_active pointer for
// (tenantID, name). RFC N: validates the def belongs to BOTH the named
// agent AND the supplied tenant — a def can only be promoted within its
// own tenant, so a caller can't point another tenant's active pointer at
// a def it owns.
func (s *Store) AgentDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter store.DefPromoter, seen ...store.DefSeen) error {
	var (
		rowName   string
		rowTenant string
	)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("agent_def_active begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	err = tx.QueryRow(ctx, `SELECT name, tenant_id FROM agent_defs WHERE def_id = $1`, defID).Scan(&rowName, &rowTenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return &store.ErrNotFound{Kind: "agent_def", ID: defID}
	}
	if err != nil {
		return fmt.Errorf("agent_def_active check: %w", err)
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
	if err := lockDef(ctx, tx, store.DefKindAgent, tenantID, name, seen); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO agent_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
		    def_id               = EXCLUDED.def_id,
		    promoted_at          = EXCLUDED.promoted_at,
		    promoted_by_agent_id = EXCLUDED.promoted_by_agent_id,
		    promoter_subject     = EXCLUDED.promoter_subject,
		    promoter_class       = EXCLUDED.promoter_class`,
		tenantID, name, defID, time.Now().UTC(), nullableString(promotedByAgentID), promoterSubject, promoterClass,
	)
	if err != nil {
		return fmt.Errorf("agent_def_active upsert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("agent_def_active commit: %w", err)
	}
	return nil
}

// AgentDefGetActive returns the active row for (tenantID, name).
// *ErrNotFound when no pointer exists.
func (s *Store) AgentDefGetActive(ctx context.Context, tenantID, name string) (store.AgentDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass *string
	)
	err := s.pool.QueryRow(ctx, `SELECT def_id, promoter_subject, promoter_class FROM agent_def_active WHERE tenant_id = $1 AND name = $2`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.AgentDefRow{}, &store.ErrNotFound{Kind: "agent_def_active", ID: name}
	}
	if err != nil {
		return store.AgentDefRow{}, fmt.Errorf("agent_def_active lookup: %w", err)
	}
	promoter, err := defPromoterFromColumns(promoterSubject, promoterClass)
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

// AgentDefSetRetired flips the retired flag and, when retiring the
// currently-active def, clears its active pointer — all in one tx so a
// concurrent reader never sees a retired-but-active def. See the store
// interface doc for the full contract.
func (s *Store) AgentDefSetRetired(ctx context.Context, defID string, retired bool, seen ...store.DefSeen) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("agent_def set retired begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var name, tenant string
	err = tx.QueryRow(ctx, `SELECT name, tenant_id FROM agent_defs WHERE def_id = $1`, defID).Scan(&name, &tenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return &store.ErrNotFound{Kind: "agent_def", ID: defID}
	}
	if err != nil {
		return fmt.Errorf("agent_def set retired lookup: %w", err)
	}

	if err := lockDef(ctx, tx, store.DefKindAgent, tenant, name, seen); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_defs SET retired = $1 WHERE def_id = $2`, retired, defID); err != nil {
		return fmt.Errorf("agent_def set retired: %w", err)
	}
	if retired {
		// Clear the active pointer ONLY when it points at THIS def — the
		// `def_id = $3` guard leaves a non-active version's pointer alone.
		if _, err := tx.Exec(ctx,
			`DELETE FROM agent_def_active WHERE tenant_id = $1 AND name = $2 AND def_id = $3`,
			tenant, name, defID); err != nil {
			return fmt.Errorf("agent_def set retired clear active: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("agent_def set retired commit: %w", err)
	}
	return nil
}

// AgentDefSetActiveRetireOthers moves the active pointer and retires every
// other live version of (tenantID, name) in one transaction. See the store
// interface doc.
func (s *Store) AgentDefSetActiveRetireOthers(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter store.DefPromoter, refuseOperatorAuthored bool, seen ...store.DefSeen) ([]string, error) {
	promoterSubject, promoterClass, err := sqlshared.DefPromoterArgs(promoter)
	if err != nil {
		return nil, fmt.Errorf("agent_def_active: %w", err)
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("agent_def retire others begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var rowName, rowTenant string
	err = tx.QueryRow(ctx, `SELECT name, tenant_id FROM agent_defs WHERE def_id = $1`, defID).Scan(&rowName, &rowTenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &store.ErrNotFound{Kind: "agent_def", ID: defID}
	}
	if err != nil {
		return nil, fmt.Errorf("agent_def_active check: %w", err)
	}
	if rowName != name {
		return nil, fmt.Errorf("agent_def_active: def_id %q has name %q, refusing to promote under name %q", defID, rowName, name)
	}
	if rowTenant != tenantID {
		return nil, fmt.Errorf("agent_def_active: def_id %q belongs to tenant %q, refusing to promote under tenant %q", defID, rowTenant, tenantID)
	}
	if err := lockDef(ctx, tx, store.DefKindAgent, tenantID, name, seen); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO agent_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
		    def_id               = EXCLUDED.def_id,
		    promoted_at          = EXCLUDED.promoted_at,
		    promoted_by_agent_id = EXCLUDED.promoted_by_agent_id,
		    promoter_subject     = EXCLUDED.promoter_subject,
		    promoter_class       = EXCLUDED.promoter_class`,
		tenantID, name, defID, time.Now().UTC(), nullableString(promotedByAgentID), promoterSubject, promoterClass,
	); err != nil {
		return nil, fmt.Errorf("agent_def_active upsert: %w", err)
	}

	rows, err := tx.Query(ctx,
		`SELECT def_id, operator_authored FROM agent_defs
		  WHERE tenant_id = $1 AND name = $2 AND def_id <> $3 AND NOT retired
		  ORDER BY version`,
		tenantID, name, defID)
	if err != nil {
		return nil, fmt.Errorf("agent_def retire others list: %w", err)
	}
	var others []string
	for rows.Next() {
		var id string
		var opAuthored bool
		if err := rows.Scan(&id, &opAuthored); err != nil {
			rows.Close()
			return nil, fmt.Errorf("agent_def retire others scan: %w", err)
		}
		if opAuthored && refuseOperatorAuthored {
			rows.Close()
			return nil, fmt.Errorf("agent_def: version %q of %q is an operator's; an operator retires it", id, name)
		}
		others = append(others, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("agent_def retire others list: %w", err)
	}
	if len(others) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE agent_defs SET retired = TRUE WHERE def_id = ANY($1)`, others); err != nil {
			return nil, fmt.Errorf("agent_def retire others: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("agent_def retire others commit: %w", err)
	}
	return others, nil
}

// AgentDefRetireAllByName retires every live version of (tenantID, name) and
// clears the name's active pointer in one transaction. See the store
// interface doc.
func (s *Store) AgentDefRetireAllByName(ctx context.Context, tenantID, name string, refuseOperatorAuthored bool, seen ...store.DefSeen) ([]string, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("agent_def retire by name begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockDef(ctx, tx, store.DefKindAgent, tenantID, name, seen); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx,
		`SELECT def_id, operator_authored FROM agent_defs
		  WHERE tenant_id = $1 AND name = $2 AND NOT retired
		  ORDER BY version`,
		tenantID, name)
	if err != nil {
		return nil, fmt.Errorf("agent_def retire by name list: %w", err)
	}
	var live []string
	for rows.Next() {
		var id string
		var opAuthored bool
		if err := rows.Scan(&id, &opAuthored); err != nil {
			rows.Close()
			return nil, fmt.Errorf("agent_def retire by name scan: %w", err)
		}
		if opAuthored && refuseOperatorAuthored {
			rows.Close()
			return nil, fmt.Errorf("agent_def: version %q of %q is an operator's; an operator retires it", id, name)
		}
		live = append(live, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("agent_def retire by name list: %w", err)
	}
	if len(live) == 0 {
		return nil, &store.ErrNotFound{Kind: "agent_def", ID: name}
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_defs SET retired = TRUE WHERE def_id = ANY($1)`, live); err != nil {
		return nil, fmt.Errorf("agent_def retire by name: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM agent_def_active WHERE tenant_id = $1 AND name = $2`, tenantID, name); err != nil {
		return nil, fmt.Errorf("agent_def retire by name clear active: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("agent_def retire by name commit: %w", err)
	}
	return live, nil
}

const agentDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition::text,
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

func (s *Store) scanAgentDef(row pgx.Row) (store.AgentDefRow, error) {
	var (
		out        store.AgentDefRow
		definition string
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&out.CreatedAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&out.Retired, &out.BootstrappedFromStatic,
		&out.ContentSHA256,
		&out.TenantID,
		&out.OperatorAuthored, &out.CodeAuthorClass,
	)
	if err != nil {
		return store.AgentDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	return out, nil
}

func (s *Store) scanAgentDefRows(rows pgx.Rows) ([]store.AgentDefRow, error) {
	var out []store.AgentDefRow
	for rows.Next() {
		var (
			r          store.AgentDefRow
			definition string
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&r.CreatedAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&r.Retired, &r.BootstrappedFromStatic,
			&r.ContentSHA256,
			&r.TenantID,
			&r.OperatorAuthored, &r.CodeAuthorClass,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- v0.8.22 SkillDef substrate ----
//
// Direct mirror of the AgentDef methods above. Uses the same
// pg_advisory_xact_lock pattern for per-name version monotonicity
// (lock key derived from "skill_def:"+name so it never collides
// with the agent_def lock namespace).

func (s *Store) SkillDefCreate(ctx context.Context, row store.SkillDefRow) (store.SkillDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.SkillDefRow{}, fmt.Errorf("skill_def: def_id + name required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return store.SkillDefRow{}, fmt.Errorf("skill_def create begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Per-(tenant, name) advisory lock — RFC N: version allocation is
	// scoped per-tenant so two tenants' v1 don't collide on the
	// UNIQUE(tenant_id, name, version). See AgentDefCreate for the
	// rationale.
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"skill_def:"+row.TenantID+":"+row.Name,
	); err != nil {
		return store.SkillDefRow{}, fmt.Errorf("skill_def create lock: %w", err)
	}

	if row.ParentDefID != "" {
		var n int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM skill_defs WHERE def_id = $1`, row.ParentDefID).Scan(&n); err != nil {
			return store.SkillDefRow{}, fmt.Errorf("skill_def create parent check: %w", err)
		}
		if n == 0 {
			return store.SkillDefRow{}, store.ErrSkillDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := tx.QueryRow(ctx, `SELECT MAX(version) FROM skill_defs WHERE tenant_id = $1 AND name = $2`, row.TenantID, row.Name).Scan(&maxVer); err != nil {
		return store.SkillDefRow{}, fmt.Errorf("skill_def create max version: %w", err)
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now().UTC()

	if _, err := tx.Exec(ctx, `
		INSERT INTO skill_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, content_sha256, tenant_id
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12, $13)`,
		row.DefID, row.Name, row.Version, nullableString(row.ParentDefID),
		string(row.Definition), nullableString(row.Description),
		row.CreatedAt,
		nullableString(row.CreatedByAgentID), nullableString(row.CreatedByRunID),
		row.Retired, row.BootstrappedFromStatic,
		nullableString(row.ContentSHA256), row.TenantID,
	); err != nil {
		return store.SkillDefRow{}, fmt.Errorf("skill_def insert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return store.SkillDefRow{}, fmt.Errorf("skill_def commit: %w", err)
	}
	return row, nil
}

func (s *Store) SkillDefGet(ctx context.Context, defID string) (store.SkillDefRow, error) {
	row, err := s.scanSkillDef(s.pool.QueryRow(ctx, skillDefSelect+` WHERE def_id = $1`, defID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.SkillDefRow{}, &store.ErrNotFound{Kind: "skill_def", ID: defID}
	}
	return row, err
}

func (s *Store) SkillDefGetByNameVersion(ctx context.Context, name string, version int) (store.SkillDefRow, error) {
	row, err := s.scanSkillDef(s.pool.QueryRow(ctx, skillDefSelect+` WHERE name = $1 AND version = $2`, name, version))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.SkillDefRow{}, &store.ErrNotFound{Kind: "skill_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) SkillDefListByName(ctx context.Context, name string) ([]store.SkillDefRow, error) {
	rows, err := s.pool.Query(ctx, skillDefSelect+` WHERE name = $1 ORDER BY version DESC`, name)
	if err != nil {
		return nil, fmt.Errorf("skill_def list by name: %w", err)
	}
	defer rows.Close()
	return s.scanSkillDefRows(rows)
}

func (s *Store) SkillDefListChildren(ctx context.Context, parentDefID string) ([]store.SkillDefRow, error) {
	rows, err := s.pool.Query(ctx, skillDefSelect+` WHERE parent_def_id = $1 ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, fmt.Errorf("skill_def list children: %w", err)
	}
	defer rows.Close()
	return s.scanSkillDefRows(rows)
}

func (s *Store) SkillDefListNames(ctx context.Context) ([]store.SkillDefNameSummary, error) {
	// RFC N: names are per-tenant; group by tenant_id so a name owned by
	// N tenants yields N rows (one per tenant) rather than merging them.
	rows, err := s.pool.Query(ctx, `
		SELECT
			d.tenant_id,
			d.name,
			COUNT(*)                                  AS version_count,
			COUNT(*) FILTER (WHERE d.retired = FALSE) AS live_version_count,
			MAX(d.version)                            AS latest_version,
			MAX(d.created_at)                         AS last_updated,
			COALESCE(a.def_id, '')                    AS active_def_id,
			COALESCE(ad.retired, FALSE)               AS active_retired
		FROM skill_defs d
		LEFT JOIN skill_def_active a ON a.name = d.name AND a.tenant_id = d.tenant_id
		LEFT JOIN skill_defs ad      ON ad.def_id = a.def_id
		GROUP BY d.tenant_id, d.name, a.def_id, ad.retired
		ORDER BY d.tenant_id, d.name`)
	if err != nil {
		return nil, fmt.Errorf("skill_def list names: %w", err)
	}
	defer rows.Close()

	var out []store.SkillDefNameSummary
	for rows.Next() {
		var ns store.SkillDefNameSummary
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LiveVersionCount, &ns.LatestVersion, &ns.LastUpdated, &ns.ActiveDefID, &ns.ActiveRetired); err != nil {
			return nil, err
		}
		out = append(out, ns)
	}
	return out, rows.Err()
}

// SkillDefSetActive UPSERTs the skill_def_active pointer for
// (tenantID, name). RFC N: validates the def belongs to BOTH the named
// skill AND the supplied tenant — a def can only be promoted within its
// own tenant, so a caller can't point another tenant's active pointer at
// a def it owns.
func (s *Store) SkillDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter store.DefPromoter) error {
	var (
		rowName   string
		rowTenant string
	)
	err := s.pool.QueryRow(ctx, `SELECT name, tenant_id FROM skill_defs WHERE def_id = $1`, defID).Scan(&rowName, &rowTenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return &store.ErrNotFound{Kind: "skill_def", ID: defID}
	}
	if err != nil {
		return fmt.Errorf("skill_def_active check: %w", err)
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
	_, err = s.pool.Exec(ctx, `
		INSERT INTO skill_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
		    def_id               = EXCLUDED.def_id,
		    promoted_at          = EXCLUDED.promoted_at,
		    promoted_by_agent_id = EXCLUDED.promoted_by_agent_id,
		    promoter_subject     = EXCLUDED.promoter_subject,
		    promoter_class       = EXCLUDED.promoter_class`,
		tenantID, name, defID, time.Now().UTC(), nullableString(promotedByAgentID), promoterSubject, promoterClass,
	)
	if err != nil {
		return fmt.Errorf("skill_def_active upsert: %w", err)
	}
	return nil
}

// SkillDefGetActive returns the active row for (tenantID, name).
// *ErrNotFound when no pointer exists.
func (s *Store) SkillDefGetActive(ctx context.Context, tenantID, name string) (store.SkillDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass *string
	)
	err := s.pool.QueryRow(ctx, `SELECT def_id, promoter_subject, promoter_class FROM skill_def_active WHERE tenant_id = $1 AND name = $2`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.SkillDefRow{}, &store.ErrNotFound{Kind: "skill_def_active", ID: name}
	}
	if err != nil {
		return store.SkillDefRow{}, fmt.Errorf("skill_def_active lookup: %w", err)
	}
	promoter, err := defPromoterFromColumns(promoterSubject, promoterClass)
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
	tag, err := s.pool.Exec(ctx, `UPDATE skill_defs SET retired = $1 WHERE def_id = $2`, retired, defID)
	if err != nil {
		return fmt.Errorf("skill_def set retired: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return &store.ErrNotFound{Kind: "skill_def", ID: defID}
	}
	return nil
}

const skillDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition::text,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	COALESCE(content_sha256, ''),
	tenant_id
FROM skill_defs`

func (s *Store) scanSkillDef(row pgx.Row) (store.SkillDefRow, error) {
	var (
		out        store.SkillDefRow
		definition string
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&out.CreatedAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&out.Retired, &out.BootstrappedFromStatic,
		&out.ContentSHA256,
		&out.TenantID,
	)
	if err != nil {
		return store.SkillDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	return out, nil
}

func (s *Store) scanSkillDefRows(rows pgx.Rows) ([]store.SkillDefRow, error) {
	var out []store.SkillDefRow
	for rows.Next() {
		var (
			r          store.SkillDefRow
			definition string
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&r.CreatedAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&r.Retired, &r.BootstrappedFromStatic,
			&r.ContentSHA256,
			&r.TenantID,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- TeamDef substrate ----
//
// Direct mirror of the SkillDef methods above. Uses the same
// pg_advisory_xact_lock pattern for per-name version monotonicity
// (lock key derived from "team_def:"+name so it never collides
// with the agent_def / skill_def lock namespaces).

func (s *Store) TeamDefCreate(ctx context.Context, row store.TeamDefRow) (store.TeamDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.TeamDefRow{}, fmt.Errorf("team_def: def_id + name required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return store.TeamDefRow{}, fmt.Errorf("team_def create begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Per-(tenant, name) advisory lock — RFC N: version allocation is
	// scoped per-tenant so two tenants' v1 don't collide on the
	// UNIQUE(tenant_id, name, version). See AgentDefCreate for the
	// rationale.
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"team_def:"+row.TenantID+":"+row.Name,
	); err != nil {
		return store.TeamDefRow{}, fmt.Errorf("team_def create lock: %w", err)
	}

	if row.ParentDefID != "" {
		var n int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM teamdefs WHERE def_id = $1`, row.ParentDefID).Scan(&n); err != nil {
			return store.TeamDefRow{}, fmt.Errorf("team_def create parent check: %w", err)
		}
		if n == 0 {
			return store.TeamDefRow{}, store.ErrTeamDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := tx.QueryRow(ctx, `SELECT MAX(version) FROM teamdefs WHERE tenant_id = $1 AND name = $2`, row.TenantID, row.Name).Scan(&maxVer); err != nil {
		return store.TeamDefRow{}, fmt.Errorf("team_def create max version: %w", err)
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now().UTC()

	if _, err := tx.Exec(ctx, `
		INSERT INTO teamdefs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, content_sha256, tenant_id,
			operator_authored, code_author_class
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
		row.DefID, row.Name, row.Version, nullableString(row.ParentDefID),
		string(row.Definition), nullableString(row.Description),
		row.CreatedAt,
		nullableString(row.CreatedByAgentID), nullableString(row.CreatedByRunID),
		row.Retired, row.BootstrappedFromStatic,
		nullableString(row.ContentSHA256), row.TenantID,
		row.OperatorAuthored, row.CodeAuthorClass,
	); err != nil {
		return store.TeamDefRow{}, fmt.Errorf("team_def insert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return store.TeamDefRow{}, fmt.Errorf("team_def commit: %w", err)
	}
	return row, nil
}

func (s *Store) TeamDefGet(ctx context.Context, defID string) (store.TeamDefRow, error) {
	row, err := s.scanTeamDef(s.pool.QueryRow(ctx, teamDefSelect+` WHERE def_id = $1`, defID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.TeamDefRow{}, &store.ErrNotFound{Kind: "team_def", ID: defID}
	}
	return row, err
}

func (s *Store) TeamDefGetByNameVersion(ctx context.Context, name string, version int) (store.TeamDefRow, error) {
	row, err := s.scanTeamDef(s.pool.QueryRow(ctx, teamDefSelect+` WHERE name = $1 AND version = $2`, name, version))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.TeamDefRow{}, &store.ErrNotFound{Kind: "team_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) TeamDefListByName(ctx context.Context, name string) ([]store.TeamDefRow, error) {
	rows, err := s.pool.Query(ctx, teamDefSelect+` WHERE name = $1 ORDER BY version DESC`, name)
	if err != nil {
		return nil, fmt.Errorf("team_def list by name: %w", err)
	}
	defer rows.Close()
	return s.scanTeamDefRows(rows)
}

func (s *Store) TeamDefListChildren(ctx context.Context, parentDefID string) ([]store.TeamDefRow, error) {
	rows, err := s.pool.Query(ctx, teamDefSelect+` WHERE parent_def_id = $1 ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, fmt.Errorf("team_def list children: %w", err)
	}
	defer rows.Close()
	return s.scanTeamDefRows(rows)
}

func (s *Store) TeamDefListNames(ctx context.Context) ([]store.TeamDefNameSummary, error) {
	// RFC N: names are per-tenant; group by tenant_id so a name owned by
	// N tenants yields N rows (one per tenant) rather than merging them.
	rows, err := s.pool.Query(ctx, `
		SELECT
			d.tenant_id,
			d.name,
			COUNT(*)                                  AS version_count,
			COUNT(*) FILTER (WHERE d.retired = FALSE) AS live_version_count,
			MAX(d.version)                            AS latest_version,
			MAX(d.created_at)                         AS last_updated,
			COALESCE(a.def_id, '')                    AS active_def_id,
			COALESCE(ad.retired, FALSE)               AS active_retired,
			COALESCE(ad.bootstrapped_from_static, FALSE) AS active_from_config,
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
		return nil, fmt.Errorf("team_def list names: %w", err)
	}
	defer rows.Close()

	var out []store.TeamDefNameSummary
	for rows.Next() {
		var ns store.TeamDefNameSummary
		var opKey, isolate *bool
		var aclOwner, class *string
		var activeFromConfig bool
		var promotedAt *time.Time
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LiveVersionCount, &ns.LatestVersion, &ns.LastUpdated, &ns.ActiveDefID, &ns.ActiveRetired, &activeFromConfig, &opKey, &isolate, &aclOwner, &class, &promotedAt); err != nil {
			return nil, err
		}
		if activeFromConfig && ns.TenantID == "" {
			ns.ActiveSource = store.TeamDefSourceConfig
		}
		if promotedAt != nil {
			ns.ActivePromotedAt = *promotedAt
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
// own tenant, so a caller can't point another tenant's active pointer at
// a def it owns.
func (s *Store) TeamDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter store.TeamDefPromoter, seen ...store.DefSeen) error {
	var (
		rowName   string
		rowTenant string
	)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("teamdef_active begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	err = tx.QueryRow(ctx, `SELECT name, tenant_id FROM teamdefs WHERE def_id = $1`, defID).Scan(&rowName, &rowTenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return &store.ErrNotFound{Kind: "team_def", ID: defID}
	}
	if err != nil {
		return fmt.Errorf("teamdef_active check: %w", err)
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
	if err := lockDef(ctx, tx, store.DefKindTeam, tenantID, name, seen); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO teamdef_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id,
		                            promoter_operator_key_restricted, promoter_isolated, promoter_acl_owner,
		                            promoter_class)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
		    def_id                           = EXCLUDED.def_id,
		    promoted_at                      = EXCLUDED.promoted_at,
		    promoted_by_agent_id             = EXCLUDED.promoted_by_agent_id,
		    promoter_operator_key_restricted = EXCLUDED.promoter_operator_key_restricted,
		    promoter_isolated                = EXCLUDED.promoter_isolated,
		    promoter_acl_owner               = EXCLUDED.promoter_acl_owner,
		    promoter_class                   = EXCLUDED.promoter_class`,
		tenantID, name, defID, time.Now().UTC(), nullableString(promotedByAgentID),
		promoter.OperatorKeyRestricted, promoter.Isolated, aclOwner, class,
	)
	if err != nil {
		return fmt.Errorf("teamdef_active upsert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("teamdef_active commit: %w", err)
	}
	return nil
}

// teamDefPromoterColumns is the column pair for a captured promoter; nil (a
// pointer promoted before the capture existed) stays NULL in both.
func teamDefPromoterColumns(p *store.TeamDefPromoter) (opKey, isolated *bool) {
	if p == nil {
		return nil, nil
	}
	return &p.OperatorKeyRestricted, &p.Isolated
}

// teamDefPromoterFromColumns reads the capture back. Either bit NULL means
// not captured — never "unrestricted": the two are written together, so a
// half-written pair is not a state a promote produces. The owner column is
// read only for a captured promoter (sqlshared.SetTeamDefPromoterACLOwner),
// and so is the RFC HP class (sqlshared.SetTeamDefPromoterClass).
func teamDefPromoterFromColumns(opKey, isolated *bool, aclOwner, class *string) (*store.TeamDefPromoter, error) {
	if opKey == nil || isolated == nil {
		return nil, nil
	}
	p := &store.TeamDefPromoter{OperatorKeyRestricted: *opKey, Isolated: *isolated}
	owner := ""
	if aclOwner != nil {
		owner = *aclOwner
	}
	if err := sqlshared.SetTeamDefPromoterACLOwner(p, aclOwner != nil, owner); err != nil {
		return nil, err
	}
	cls := ""
	if class != nil {
		cls = *class
	}
	if err := sqlshared.SetTeamDefPromoterClass(p, class != nil, cls); err != nil {
		return nil, err
	}
	return p, nil
}

// defPromoterFromColumns reads an RFC HP promoter pair (NULL = *string nil)
// through sqlshared, so both stores decode the three states alike.
func defPromoterFromColumns(subject, class *string) (store.DefPromoter, error) {
	var subj, cls string
	if subject != nil {
		subj = *subject
	}
	if class != nil {
		cls = *class
	}
	return sqlshared.DefPromoterFromColumns(subject != nil, subj, class != nil, cls)
}

// TeamDefGetActive returns the active row for (tenantID, name).
// *ErrNotFound when no pointer exists.
func (s *Store) TeamDefGetActive(ctx context.Context, tenantID, name string) (store.TeamDefRow, error) {
	var (
		defID           string
		opKey, isolate  *bool
		aclOwner, class *string
	)
	err := s.pool.QueryRow(ctx,
		`SELECT def_id, promoter_operator_key_restricted, promoter_isolated, promoter_acl_owner, promoter_class
		 FROM teamdef_active WHERE tenant_id = $1 AND name = $2`, tenantID, name).Scan(&defID, &opKey, &isolate, &aclOwner, &class)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.TeamDefRow{}, &store.ErrNotFound{Kind: "teamdef_active", ID: name}
	}
	if err != nil {
		return store.TeamDefRow{}, fmt.Errorf("teamdef_active lookup: %w", err)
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
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("teamdef delete: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockDef(ctx, tx, store.DefKindTeam, tenantID, name, seen); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM teamdef_active WHERE tenant_id = $1 AND name = $2`, tenantID, name); err != nil {
		return false, fmt.Errorf("teamdef delete active: %w", err)
	}
	tag, err := tx.Exec(ctx, `DELETE FROM teamdefs WHERE tenant_id = $1 AND name = $2`, tenantID, name)
	if err != nil {
		return false, fmt.Errorf("teamdef delete rows: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM team_walk_limit_hits WHERE tenant_id = $1 AND team = $2`, tenantID, name); err != nil {
		return false, fmt.Errorf("teamdef delete walk limit counts: %w", err)
	}
	// The team's own channels go with it — only when this transaction removed
	// the team, so deleting a name that is not (or no longer) a team of this
	// tenant destroys nothing. Exactly "_team/<team>/<one segment>": a prefix
	// compare (substr, not LIKE, whose "_" is a wildcard) plus no further "/",
	// so no other team's channels can match. A name with a "/" is a team from
	// before the one-segment rule, which cannot declare channels; its prefix
	// would overlap the first segment's team, so it purges nothing.
	if tag.RowsAffected() > 0 && !strings.Contains(name, "/") {
		prefix := store.TeamChannelName(name, "")
		plen := utf8.RuneCountInString(prefix)
		for _, table := range []string{"channel_messages", "channel_cursors", "channel_hook_state"} {
			if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE tenant_id = $1 AND substr(channel, 1, $2) = $3 AND length(channel) > $2 AND position('/' in substr(channel, $2 + 1)) = 0`,
				tenantID, plen, prefix); err != nil {
				return false, fmt.Errorf("teamdef delete own channels (%s): %w", table, err)
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("teamdef delete: commit: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

func (s *Store) TeamDefSetRetired(ctx context.Context, defID string, retired bool, seen ...store.DefSeen) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("team_def set retired begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var name, tenant string
	err = tx.QueryRow(ctx, `SELECT name, tenant_id FROM teamdefs WHERE def_id = $1`, defID).Scan(&name, &tenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return &store.ErrNotFound{Kind: "team_def", ID: defID}
	}
	if err != nil {
		return fmt.Errorf("team_def set retired lookup: %w", err)
	}
	if err := lockDef(ctx, tx, store.DefKindTeam, tenant, name, seen); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE teamdefs SET retired = $1 WHERE def_id = $2`, retired, defID)
	if err != nil {
		return fmt.Errorf("team_def set retired: %w", err)
	}
	if tag.RowsAffected() == 0 { // deleted while this waited for the lock
		return &store.ErrNotFound{Kind: "team_def", ID: defID}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("team_def set retired commit: %w", err)
	}
	return nil
}

const teamDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition::text,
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

func (s *Store) scanTeamDef(row pgx.Row) (store.TeamDefRow, error) {
	var (
		out        store.TeamDefRow
		definition string
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&out.CreatedAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&out.Retired, &out.BootstrappedFromStatic,
		&out.ContentSHA256,
		&out.TenantID,
		&out.OperatorAuthored, &out.CodeAuthorClass,
	)
	if err != nil {
		return store.TeamDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	return out, nil
}

func (s *Store) scanTeamDefRows(rows pgx.Rows) ([]store.TeamDefRow, error) {
	var out []store.TeamDefRow
	for rows.Next() {
		var (
			r          store.TeamDefRow
			definition string
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&r.CreatedAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&r.Retired, &r.BootstrappedFromStatic,
			&r.ContentSHA256,
			&r.TenantID,
			&r.OperatorAuthored, &r.CodeAuthorClass,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- HookDef substrate ----
//
// Mirror of the TeamDef methods above minus ListChildren and the two
// authority columns. Same advisory-lock version allocation, keyed under a
// "hook_def:" namespace so it never collides with another plane's lock. One
// deliberate divergence: GetByNameVersion is tenant-scoped (TeamDef's is
// not). If you fix a bug here, check the TeamDef twin too.

func (s *Store) HookDefCreate(ctx context.Context, row store.HookDefRow) (store.HookDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.HookDefRow{}, fmt.Errorf("hook_def: def_id + name required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return store.HookDefRow{}, fmt.Errorf("hook_def create begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Per-(tenant, name) lock: versions are allocated per tenant, matching
	// the UNIQUE(tenant_id, name, version).
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"hook_def:"+row.TenantID+":"+row.Name,
	); err != nil {
		return store.HookDefRow{}, fmt.Errorf("hook_def create lock: %w", err)
	}

	if row.ParentDefID != "" {
		var n int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM hook_defs WHERE def_id = $1`, row.ParentDefID).Scan(&n); err != nil {
			return store.HookDefRow{}, fmt.Errorf("hook_def create parent check: %w", err)
		}
		if n == 0 {
			return store.HookDefRow{}, store.ErrHookDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := tx.QueryRow(ctx, `SELECT MAX(version) FROM hook_defs WHERE tenant_id = $1 AND name = $2`, row.TenantID, row.Name).Scan(&maxVer); err != nil {
		return store.HookDefRow{}, fmt.Errorf("hook_def create max version: %w", err)
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now().UTC()

	if _, err := tx.Exec(ctx, `
		INSERT INTO hook_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, content_sha256, tenant_id, code_author_class
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12, $13)`,
		row.DefID, row.Name, row.Version, nullableString(row.ParentDefID),
		string(row.Definition), nullableString(row.Description),
		row.CreatedAt,
		nullableString(row.CreatedByAgentID), nullableString(row.CreatedByRunID),
		row.Retired, nullableString(row.ContentSHA256), row.TenantID, row.CodeAuthorClass,
	); err != nil {
		return store.HookDefRow{}, fmt.Errorf("hook_def insert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return store.HookDefRow{}, fmt.Errorf("hook_def commit: %w", err)
	}
	return row, nil
}

func (s *Store) HookDefGet(ctx context.Context, defID string) (store.HookDefRow, error) {
	row, err := scanHookDef(s.pool.QueryRow(ctx, hookDefSelect+` WHERE def_id = $1`, defID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.HookDefRow{}, &store.ErrNotFound{Kind: "hook_def", ID: defID}
	}
	return row, err
}

func (s *Store) HookDefGetByNameVersion(ctx context.Context, tenantID, name string, version int) (store.HookDefRow, error) {
	row, err := scanHookDef(s.pool.QueryRow(ctx,
		hookDefSelect+` WHERE tenant_id = $1 AND name = $2 AND version = $3`, tenantID, name, version))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.HookDefRow{}, &store.ErrNotFound{Kind: "hook_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) HookDefListByName(ctx context.Context, name string) ([]store.HookDefRow, error) {
	rows, err := s.pool.Query(ctx, hookDefSelect+` WHERE name = $1 ORDER BY version DESC`, name)
	if err != nil {
		return nil, fmt.Errorf("hook_def list by name: %w", err)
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
	rows, err := s.pool.Query(ctx, `
		SELECT
			d.tenant_id,
			d.name,
			COUNT(*)                                  AS version_count,
			COUNT(*) FILTER (WHERE d.retired = FALSE) AS live_version_count,
			MAX(d.version)                            AS latest_version,
			MAX(d.created_at)                         AS last_updated,
			COALESCE(a.def_id, '')                    AS active_def_id,
			COALESCE(ad.retired, FALSE)               AS active_retired
		FROM hook_defs d
		LEFT JOIN hook_def_active a ON a.name = d.name AND a.tenant_id = d.tenant_id
		LEFT JOIN hook_defs ad      ON ad.def_id = a.def_id
		GROUP BY d.tenant_id, d.name, a.def_id, ad.retired
		ORDER BY d.tenant_id, d.name`)
	if err != nil {
		return nil, fmt.Errorf("hook_def list names: %w", err)
	}
	defer rows.Close()

	var out []store.HookDefNameSummary
	for rows.Next() {
		var ns store.HookDefNameSummary
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LiveVersionCount, &ns.LatestVersion, &ns.LastUpdated, &ns.ActiveDefID, &ns.ActiveRetired); err != nil {
			return nil, err
		}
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
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("hook_def_active begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	err = tx.QueryRow(ctx, `SELECT name, tenant_id FROM hook_defs WHERE def_id = $1`, defID).Scan(&rowName, &rowTenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return &store.ErrNotFound{Kind: "hook_def", ID: defID}
	}
	if err != nil {
		return fmt.Errorf("hook_def_active check: %w", err)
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
	if err := lockDef(ctx, tx, store.DefKindHook, tenantID, name, seen); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO hook_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
		    def_id               = EXCLUDED.def_id,
		    promoted_at          = EXCLUDED.promoted_at,
		    promoted_by_agent_id = EXCLUDED.promoted_by_agent_id,
		    promoter_subject     = EXCLUDED.promoter_subject,
		    promoter_class       = EXCLUDED.promoter_class`,
		tenantID, name, defID, time.Now().UTC(), nullableString(promotedByAgentID), promoterSubject, promoterClass,
	)
	if err != nil {
		return fmt.Errorf("hook_def_active upsert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("hook_def_active commit: %w", err)
	}
	return nil
}

// HookDefGetActive returns the active row for (tenantID, name).
// *ErrNotFound when no pointer exists.
func (s *Store) HookDefGetActive(ctx context.Context, tenantID, name string) (store.HookDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass *string
	)
	err := s.pool.QueryRow(ctx, `SELECT def_id, promoter_subject, promoter_class FROM hook_def_active WHERE tenant_id = $1 AND name = $2`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.HookDefRow{}, &store.ErrNotFound{Kind: "hook_def_active", ID: name}
	}
	if err != nil {
		return store.HookDefRow{}, fmt.Errorf("hook_def_active lookup: %w", err)
	}
	promoter, err := defPromoterFromColumns(promoterSubject, promoterClass)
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
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("hook_def set retired begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var name, tenant string
	err = tx.QueryRow(ctx, `SELECT name, tenant_id FROM hook_defs WHERE def_id = $1`, defID).Scan(&name, &tenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return &store.ErrNotFound{Kind: "hook_def", ID: defID}
	}
	if err != nil {
		return fmt.Errorf("hook_def set retired lookup: %w", err)
	}
	if err := lockDef(ctx, tx, store.DefKindHook, tenant, name, seen); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE hook_defs SET retired = $1 WHERE def_id = $2`, retired, defID)
	if err != nil {
		return fmt.Errorf("hook_def set retired: %w", err)
	}
	if tag.RowsAffected() == 0 { // deleted while this waited for the lock
		return &store.ErrNotFound{Kind: "hook_def", ID: defID}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("hook_def set retired commit: %w", err)
	}
	return nil
}

// HookDefDelete hard-deletes every version of (tenantID, name) and its active
// pointer in one transaction. The pointer goes first: it references a
// hook_defs row. Returns whether any version row was removed.
func (s *Store) HookDefDelete(ctx context.Context, tenantID, name string, seen ...store.DefSeen) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("hook_def delete: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockDef(ctx, tx, store.DefKindHook, tenantID, name, seen); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM hook_def_active WHERE tenant_id = $1 AND name = $2`, tenantID, name); err != nil {
		return false, fmt.Errorf("hook_def delete active: %w", err)
	}
	tag, err := tx.Exec(ctx, `DELETE FROM hook_defs WHERE tenant_id = $1 AND name = $2`, tenantID, name)
	if err != nil {
		return false, fmt.Errorf("hook_def delete rows: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("hook_def delete: commit: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

const hookDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition::text,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	COALESCE(content_sha256, ''),
	tenant_id, code_author_class
FROM hook_defs`

// scanHookDef reads one hookDefSelect row; pgx.Rows satisfies pgx.Row, so the
// single-row and list paths share it and cannot drift apart.
func scanHookDef(row pgx.Row) (store.HookDefRow, error) {
	var (
		out        store.HookDefRow
		definition string
	)
	if err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&out.CreatedAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&out.Retired,
		&out.ContentSHA256,
		&out.TenantID, &out.CodeAuthorClass,
	); err != nil {
		return store.HookDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	return out, nil
}

// ---- v0.9.x MCPServerDef substrate ----
//
// Direct mirror of the SkillDef methods above. Uses the same
// pg_advisory_xact_lock pattern for per-name version monotonicity
// (lock key derived from "mcp_server_def:"+name so it never collides
// with the agent_def / skill_def lock namespaces).

func (s *Store) MCPServerDefCreate(ctx context.Context, row store.MCPServerDefRow) (store.MCPServerDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.MCPServerDefRow{}, fmt.Errorf("mcp_server_def: def_id + name required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return store.MCPServerDefRow{}, fmt.Errorf("mcp_server_def create begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Per-(tenant, name) advisory lock — RFC N scopes version allocation
	// per tenant so two tenants' v1 don't collide on the
	// UNIQUE(tenant_id, name, version).
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"mcp_server_def:"+row.TenantID+":"+row.Name,
	); err != nil {
		return store.MCPServerDefRow{}, fmt.Errorf("mcp_server_def create lock: %w", err)
	}

	if row.ParentDefID != "" {
		var n int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM mcp_server_defs WHERE def_id = $1`, row.ParentDefID).Scan(&n); err != nil {
			return store.MCPServerDefRow{}, fmt.Errorf("mcp_server_def create parent check: %w", err)
		}
		if n == 0 {
			return store.MCPServerDefRow{}, store.ErrMCPServerDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := tx.QueryRow(ctx, `SELECT MAX(version) FROM mcp_server_defs WHERE tenant_id = $1 AND name = $2`, row.TenantID, row.Name).Scan(&maxVer); err != nil {
		return store.MCPServerDefRow{}, fmt.Errorf("mcp_server_def create max version: %w", err)
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now().UTC()

	if _, err := tx.Exec(ctx, `
		INSERT INTO mcp_server_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, content_sha256, tenant_id
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12, $13)`,
		row.DefID, row.Name, row.Version, nullableString(row.ParentDefID),
		string(row.Definition), nullableString(row.Description),
		row.CreatedAt,
		nullableString(row.CreatedByAgentID), nullableString(row.CreatedByRunID),
		row.Retired, row.BootstrappedFromStatic,
		nullableString(row.ContentSHA256), row.TenantID,
	); err != nil {
		return store.MCPServerDefRow{}, fmt.Errorf("mcp_server_def insert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return store.MCPServerDefRow{}, fmt.Errorf("mcp_server_def commit: %w", err)
	}
	return row, nil
}

func (s *Store) MCPServerDefGet(ctx context.Context, defID string) (store.MCPServerDefRow, error) {
	row, err := s.scanMCPServerDef(s.pool.QueryRow(ctx, mcpServerDefSelect+` WHERE def_id = $1`, defID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.MCPServerDefRow{}, &store.ErrNotFound{Kind: "mcp_server_def", ID: defID}
	}
	return row, err
}

func (s *Store) MCPServerDefGetByNameVersion(ctx context.Context, name string, version int) (store.MCPServerDefRow, error) {
	row, err := s.scanMCPServerDef(s.pool.QueryRow(ctx, mcpServerDefSelect+` WHERE name = $1 AND version = $2`, name, version))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.MCPServerDefRow{}, &store.ErrNotFound{Kind: "mcp_server_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) MCPServerDefListByName(ctx context.Context, name string) ([]store.MCPServerDefRow, error) {
	rows, err := s.pool.Query(ctx, mcpServerDefSelect+` WHERE name = $1 ORDER BY version DESC`, name)
	if err != nil {
		return nil, fmt.Errorf("mcp_server_def list by name: %w", err)
	}
	defer rows.Close()
	return s.scanMCPServerDefRows(rows)
}

func (s *Store) MCPServerDefListChildren(ctx context.Context, parentDefID string) ([]store.MCPServerDefRow, error) {
	rows, err := s.pool.Query(ctx, mcpServerDefSelect+` WHERE parent_def_id = $1 ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, fmt.Errorf("mcp_server_def list children: %w", err)
	}
	defer rows.Close()
	return s.scanMCPServerDefRows(rows)
}

func (s *Store) MCPServerDefListNames(ctx context.Context) ([]store.MCPServerDefNameSummary, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT
			d.tenant_id,
			d.name,
			COUNT(*)                                  AS version_count,
			COUNT(*) FILTER (WHERE d.retired = FALSE) AS live_version_count,
			MAX(d.version)                            AS latest_version,
			MAX(d.created_at)                         AS last_updated,
			COALESCE(a.def_id, '')                    AS active_def_id,
			COALESCE(ad.retired, FALSE)               AS active_retired
		FROM mcp_server_defs d
		LEFT JOIN mcp_server_def_active a ON a.name = d.name AND a.tenant_id = d.tenant_id
		LEFT JOIN mcp_server_defs ad      ON ad.def_id = a.def_id
		GROUP BY d.tenant_id, d.name, a.def_id, ad.retired
		ORDER BY d.tenant_id, d.name`)
	if err != nil {
		return nil, fmt.Errorf("mcp_server_def list names: %w", err)
	}
	defer rows.Close()

	var out []store.MCPServerDefNameSummary
	for rows.Next() {
		var ns store.MCPServerDefNameSummary
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LiveVersionCount, &ns.LatestVersion, &ns.LastUpdated, &ns.ActiveDefID, &ns.ActiveRetired); err != nil {
			return nil, err
		}
		out = append(out, ns)
	}
	return out, rows.Err()
}

// MCPServerDefSetActive UPSERTs the active pointer for (tenantID, name).
// RFC N: validates the def belongs to BOTH the named server AND the
// supplied tenant — a def can only be promoted within its own tenant, so
// a caller can't point another tenant's active pointer at a def it owns.
func (s *Store) MCPServerDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter store.DefPromoter) error {
	var (
		rowName   string
		rowTenant string
	)
	err := s.pool.QueryRow(ctx, `SELECT name, tenant_id FROM mcp_server_defs WHERE def_id = $1`, defID).Scan(&rowName, &rowTenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return &store.ErrNotFound{Kind: "mcp_server_def", ID: defID}
	}
	if err != nil {
		return fmt.Errorf("mcp_server_def_active check: %w", err)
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
	_, err = s.pool.Exec(ctx, `
		INSERT INTO mcp_server_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
		    def_id               = EXCLUDED.def_id,
		    promoted_at          = EXCLUDED.promoted_at,
		    promoted_by_agent_id = EXCLUDED.promoted_by_agent_id,
		    promoter_subject     = EXCLUDED.promoter_subject,
		    promoter_class       = EXCLUDED.promoter_class`,
		tenantID, name, defID, time.Now().UTC(), nullableString(promotedByAgentID), promoterSubject, promoterClass,
	)
	if err != nil {
		return fmt.Errorf("mcp_server_def_active upsert: %w", err)
	}
	return nil
}

// MCPServerDefGetActive returns the active row for (tenantID, name).
// *ErrNotFound when no pointer exists. RFC N: tenantID "" = the shared/
// operator/legacy tenant.
func (s *Store) MCPServerDefGetActive(ctx context.Context, tenantID, name string) (store.MCPServerDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass *string
	)
	err := s.pool.QueryRow(ctx, `SELECT def_id, promoter_subject, promoter_class FROM mcp_server_def_active WHERE tenant_id = $1 AND name = $2`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.MCPServerDefRow{}, &store.ErrNotFound{Kind: "mcp_server_def_active", ID: name}
	}
	if err != nil {
		return store.MCPServerDefRow{}, fmt.Errorf("mcp_server_def_active lookup: %w", err)
	}
	promoter, err := defPromoterFromColumns(promoterSubject, promoterClass)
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
	tag, err := s.pool.Exec(ctx, `UPDATE mcp_server_defs SET retired = $1 WHERE def_id = $2`, retired, defID)
	if err != nil {
		return fmt.Errorf("mcp_server_def set retired: %w", err)
	}
	if tag.RowsAffected() == 0 {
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
	definition::text,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	COALESCE(content_sha256, ''),
	tenant_id
FROM mcp_server_defs`

func (s *Store) scanMCPServerDef(row pgx.Row) (store.MCPServerDefRow, error) {
	var (
		out        store.MCPServerDefRow
		definition string
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&out.CreatedAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&out.Retired, &out.BootstrappedFromStatic,
		&out.ContentSHA256,
		&out.TenantID,
	)
	if err != nil {
		return store.MCPServerDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	return out, nil
}

func (s *Store) scanMCPServerDefRows(rows pgx.Rows) ([]store.MCPServerDefRow, error) {
	var out []store.MCPServerDefRow
	for rows.Next() {
		var (
			r          store.MCPServerDefRow
			definition string
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&r.CreatedAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&r.Retired, &r.BootstrappedFromStatic,
			&r.ContentSHA256,
			&r.TenantID,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- v1.x RFC E ScheduleDef substrate ----
//
// Mirror of MCPServerDef* without content_sha256 (deferred to a
// future RFC if signing becomes useful for schedules). Same per-
// name advisory lock + monotonic versioning + append-only +
// active-pointer overlay shape.

func (s *Store) ScheduleDefCreate(ctx context.Context, row store.ScheduleDefRow) (store.ScheduleDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.ScheduleDefRow{}, fmt.Errorf("schedule_def: def_id + name required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return store.ScheduleDefRow{}, fmt.Errorf("schedule_def create begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// RFC N: tenant is part of the version-allocation lock scope.
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"schedule_def:"+row.TenantID+":"+row.Name,
	); err != nil {
		return store.ScheduleDefRow{}, fmt.Errorf("schedule_def create lock: %w", err)
	}

	if row.ParentDefID != "" {
		var n int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM schedule_defs WHERE def_id = $1`, row.ParentDefID).Scan(&n); err != nil {
			return store.ScheduleDefRow{}, fmt.Errorf("schedule_def create parent check: %w", err)
		}
		if n == 0 {
			return store.ScheduleDefRow{}, store.ErrScheduleDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := tx.QueryRow(ctx, `SELECT MAX(version) FROM schedule_defs WHERE tenant_id = $1 AND name = $2`, row.TenantID, row.Name).Scan(&maxVer); err != nil {
		return store.ScheduleDefRow{}, fmt.Errorf("schedule_def create max version: %w", err)
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now().UTC()

	if _, err := tx.Exec(ctx, `
		INSERT INTO schedule_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, tenant_id
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12)`,
		row.DefID, row.Name, row.Version, nullableString(row.ParentDefID),
		string(row.Definition), nullableString(row.Description),
		row.CreatedAt,
		nullableString(row.CreatedByAgentID), nullableString(row.CreatedByRunID),
		row.Retired, row.BootstrappedFromStatic, row.TenantID,
	); err != nil {
		return store.ScheduleDefRow{}, fmt.Errorf("schedule_def insert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return store.ScheduleDefRow{}, fmt.Errorf("schedule_def commit: %w", err)
	}
	return row, nil
}

func (s *Store) ScheduleDefGet(ctx context.Context, defID string) (store.ScheduleDefRow, error) {
	row, err := s.scanScheduleDef(s.pool.QueryRow(ctx, scheduleDefSelect+` WHERE def_id = $1`, defID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ScheduleDefRow{}, &store.ErrNotFound{Kind: "schedule_def", ID: defID}
	}
	return row, err
}

// ScheduleDefGetMany reads the rows of defIDs in one query. An id with no
// row is left out.
func (s *Store) ScheduleDefGetMany(ctx context.Context, defIDs []string) ([]store.ScheduleDefRow, error) {
	if len(defIDs) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, scheduleDefSelect+` WHERE def_id = ANY($1)`, defIDs)
	if err != nil {
		return nil, fmt.Errorf("schedule_def get many: %w", err)
	}
	defer rows.Close()
	return s.scanScheduleDefRows(rows)
}

func (s *Store) ScheduleDefGetByNameVersion(ctx context.Context, name string, version int) (store.ScheduleDefRow, error) {
	row, err := s.scanScheduleDef(s.pool.QueryRow(ctx, scheduleDefSelect+` WHERE name = $1 AND version = $2`, name, version))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ScheduleDefRow{}, &store.ErrNotFound{Kind: "schedule_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) ScheduleDefListByName(ctx context.Context, name string) ([]store.ScheduleDefRow, error) {
	rows, err := s.pool.Query(ctx, scheduleDefSelect+` WHERE name = $1 ORDER BY version DESC`, name)
	if err != nil {
		return nil, fmt.Errorf("schedule_def list by name: %w", err)
	}
	defer rows.Close()
	return s.scanScheduleDefRows(rows)
}

func (s *Store) ScheduleDefListChildren(ctx context.Context, parentDefID string) ([]store.ScheduleDefRow, error) {
	rows, err := s.pool.Query(ctx, scheduleDefSelect+` WHERE parent_def_id = $1 ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, fmt.Errorf("schedule_def list children: %w", err)
	}
	defer rows.Close()
	return s.scanScheduleDefRows(rows)
}

func (s *Store) ScheduleDefListNames(ctx context.Context) ([]store.ScheduleDefNameSummary, error) {
	// RFC N: group by tenant_id so a name owned by N tenants yields N rows.
	rows, err := s.pool.Query(ctx, `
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
		return nil, fmt.Errorf("schedule_def list names: %w", err)
	}
	defer rows.Close()

	var out []store.ScheduleDefNameSummary
	for rows.Next() {
		var ns store.ScheduleDefNameSummary
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LatestVersion, &ns.LastUpdated, &ns.ActiveDefID); err != nil {
			return nil, err
		}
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
	err := s.pool.QueryRow(ctx, `SELECT name, tenant_id FROM schedule_defs WHERE def_id = $1`, defID).Scan(&rowName, &rowTenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return &store.ErrNotFound{Kind: "schedule_def", ID: defID}
	}
	if err != nil {
		return fmt.Errorf("schedule_def_active check: %w", err)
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
	_, err = s.pool.Exec(ctx, `
		INSERT INTO schedule_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
		    def_id               = EXCLUDED.def_id,
		    promoted_at          = EXCLUDED.promoted_at,
		    promoted_by_agent_id = EXCLUDED.promoted_by_agent_id,
		    promoter_subject     = EXCLUDED.promoter_subject,
		    promoter_class       = EXCLUDED.promoter_class`,
		tenantID, name, defID, time.Now().UTC(), nullableString(promotedByAgentID), promoterSubject, promoterClass,
	)
	if err != nil {
		return fmt.Errorf("schedule_def_active upsert: %w", err)
	}
	return nil
}

func (s *Store) ScheduleDefGetActive(ctx context.Context, tenantID, name string) (store.ScheduleDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass *string
	)
	err := s.pool.QueryRow(ctx, `SELECT def_id, promoter_subject, promoter_class FROM schedule_def_active WHERE tenant_id = $1 AND name = $2`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ScheduleDefRow{}, &store.ErrNotFound{Kind: "schedule_def_active", ID: name}
	}
	if err != nil {
		return store.ScheduleDefRow{}, fmt.Errorf("schedule_def_active lookup: %w", err)
	}
	promoter, err := defPromoterFromColumns(promoterSubject, promoterClass)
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
	tag, err := s.pool.Exec(ctx, `UPDATE schedule_defs SET retired = $1 WHERE def_id = $2`, retired, defID)
	if err != nil {
		return fmt.Errorf("schedule_def set retired: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return &store.ErrNotFound{Kind: "schedule_def", ID: defID}
	}
	return nil
}

const scheduleDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition::text,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	tenant_id
FROM schedule_defs`

func (s *Store) scanScheduleDef(row pgx.Row) (store.ScheduleDefRow, error) {
	var (
		out        store.ScheduleDefRow
		definition string
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&out.CreatedAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&out.Retired, &out.BootstrappedFromStatic,
		&out.TenantID,
	)
	if err != nil {
		return store.ScheduleDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	return out, nil
}

func (s *Store) scanScheduleDefRows(rows pgx.Rows) ([]store.ScheduleDefRow, error) {
	var out []store.ScheduleDefRow
	for rows.Next() {
		var (
			r          store.ScheduleDefRow
			definition string
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&r.CreatedAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&r.Retired, &r.BootstrappedFromStatic,
			&r.TenantID,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- v1.x RFC G A2AServerCardDef substrate ----
//
// Mirror of ScheduleDef* without the sweeper run_state table. Same
// per-name advisory lock + monotonic versioning + append-only +
// active-pointer overlay shape.

func (s *Store) A2AServerCardDefCreate(ctx context.Context, row store.A2AServerCardDefRow) (store.A2AServerCardDefRow, error) {
	if row.DefID == "" || row.Name == "" {
		return store.A2AServerCardDefRow{}, fmt.Errorf("a2a_server_card_def: def_id + name required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return store.A2AServerCardDefRow{}, fmt.Errorf("a2a_server_card_def create begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// RFC N: tenant is part of the version-allocation lock scope.
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"a2a_server_card_def:"+row.TenantID+":"+row.Name,
	); err != nil {
		return store.A2AServerCardDefRow{}, fmt.Errorf("a2a_server_card_def create lock: %w", err)
	}

	if row.ParentDefID != "" {
		var n int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM a2a_server_card_defs WHERE def_id = $1`, row.ParentDefID).Scan(&n); err != nil {
			return store.A2AServerCardDefRow{}, fmt.Errorf("a2a_server_card_def create parent check: %w", err)
		}
		if n == 0 {
			return store.A2AServerCardDefRow{}, store.ErrA2AServerCardDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := tx.QueryRow(ctx, `SELECT MAX(version) FROM a2a_server_card_defs WHERE tenant_id = $1 AND name = $2`, row.TenantID, row.Name).Scan(&maxVer); err != nil {
		return store.A2AServerCardDefRow{}, fmt.Errorf("a2a_server_card_def create max version: %w", err)
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now().UTC()

	if _, err := tx.Exec(ctx, `
		INSERT INTO a2a_server_card_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, tenant_id
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12)`,
		row.DefID, row.Name, row.Version, nullableString(row.ParentDefID),
		string(row.Definition), nullableString(row.Description),
		row.CreatedAt,
		nullableString(row.CreatedByAgentID), nullableString(row.CreatedByRunID),
		row.Retired, row.BootstrappedFromStatic, row.TenantID,
	); err != nil {
		return store.A2AServerCardDefRow{}, fmt.Errorf("a2a_server_card_def insert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return store.A2AServerCardDefRow{}, fmt.Errorf("a2a_server_card_def commit: %w", err)
	}
	return row, nil
}

func (s *Store) A2AServerCardDefGet(ctx context.Context, defID string) (store.A2AServerCardDefRow, error) {
	row, err := s.scanA2AServerCardDef(s.pool.QueryRow(ctx, a2aServerCardDefSelect+` WHERE def_id = $1`, defID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.A2AServerCardDefRow{}, &store.ErrNotFound{Kind: "a2a_server_card_def", ID: defID}
	}
	return row, err
}

func (s *Store) A2AServerCardDefGetByNameVersion(ctx context.Context, name string, version int) (store.A2AServerCardDefRow, error) {
	row, err := s.scanA2AServerCardDef(s.pool.QueryRow(ctx, a2aServerCardDefSelect+` WHERE name = $1 AND version = $2`, name, version))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.A2AServerCardDefRow{}, &store.ErrNotFound{Kind: "a2a_server_card_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) A2AServerCardDefListByName(ctx context.Context, name string) ([]store.A2AServerCardDefRow, error) {
	rows, err := s.pool.Query(ctx, a2aServerCardDefSelect+` WHERE name = $1 ORDER BY version DESC`, name)
	if err != nil {
		return nil, fmt.Errorf("a2a_server_card_def list by name: %w", err)
	}
	defer rows.Close()
	return s.scanA2AServerCardDefRows(rows)
}

func (s *Store) A2AServerCardDefListChildren(ctx context.Context, parentDefID string) ([]store.A2AServerCardDefRow, error) {
	rows, err := s.pool.Query(ctx, a2aServerCardDefSelect+` WHERE parent_def_id = $1 ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, fmt.Errorf("a2a_server_card_def list children: %w", err)
	}
	defer rows.Close()
	return s.scanA2AServerCardDefRows(rows)
}

func (s *Store) A2AServerCardDefListNames(ctx context.Context) ([]store.A2AServerCardDefNameSummary, error) {
	// RFC N: group by tenant_id so a name owned by N tenants yields N rows.
	rows, err := s.pool.Query(ctx, `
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
		return nil, fmt.Errorf("a2a_server_card_def list names: %w", err)
	}
	defer rows.Close()

	var out []store.A2AServerCardDefNameSummary
	for rows.Next() {
		var ns store.A2AServerCardDefNameSummary
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LatestVersion, &ns.LastUpdated, &ns.ActiveDefID); err != nil {
			return nil, err
		}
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
	err := s.pool.QueryRow(ctx, `SELECT name, tenant_id FROM a2a_server_card_defs WHERE def_id = $1`, defID).Scan(&rowName, &rowTenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return &store.ErrNotFound{Kind: "a2a_server_card_def", ID: defID}
	}
	if err != nil {
		return fmt.Errorf("a2a_server_card_def_active check: %w", err)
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
	_, err = s.pool.Exec(ctx, `
		INSERT INTO a2a_server_card_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
		    def_id               = EXCLUDED.def_id,
		    promoted_at          = EXCLUDED.promoted_at,
		    promoted_by_agent_id = EXCLUDED.promoted_by_agent_id,
		    promoter_subject     = EXCLUDED.promoter_subject,
		    promoter_class       = EXCLUDED.promoter_class`,
		tenantID, name, defID, time.Now().UTC(), nullableString(promotedByAgentID), promoterSubject, promoterClass,
	)
	if err != nil {
		return fmt.Errorf("a2a_server_card_def_active upsert: %w", err)
	}
	return nil
}

func (s *Store) A2AServerCardDefGetActive(ctx context.Context, tenantID, name string) (store.A2AServerCardDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass *string
	)
	err := s.pool.QueryRow(ctx, `SELECT def_id, promoter_subject, promoter_class FROM a2a_server_card_def_active WHERE tenant_id = $1 AND name = $2`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.A2AServerCardDefRow{}, &store.ErrNotFound{Kind: "a2a_server_card_def_active", ID: name}
	}
	if err != nil {
		return store.A2AServerCardDefRow{}, fmt.Errorf("a2a_server_card_def_active lookup: %w", err)
	}
	promoter, err := defPromoterFromColumns(promoterSubject, promoterClass)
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
	tag, err := s.pool.Exec(ctx, `UPDATE a2a_server_card_defs SET retired = $1 WHERE def_id = $2`, retired, defID)
	if err != nil {
		return fmt.Errorf("a2a_server_card_def set retired: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return &store.ErrNotFound{Kind: "a2a_server_card_def", ID: defID}
	}
	return nil
}

const a2aServerCardDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition::text,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	tenant_id
FROM a2a_server_card_defs`

func (s *Store) scanA2AServerCardDef(row pgx.Row) (store.A2AServerCardDefRow, error) {
	var (
		out        store.A2AServerCardDefRow
		definition string
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&out.CreatedAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&out.Retired, &out.BootstrappedFromStatic,
		&out.TenantID,
	)
	if err != nil {
		return store.A2AServerCardDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	return out, nil
}

func (s *Store) scanA2AServerCardDefRows(rows pgx.Rows) ([]store.A2AServerCardDefRow, error) {
	var out []store.A2AServerCardDefRow
	for rows.Next() {
		var (
			r          store.A2AServerCardDefRow
			definition string
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&r.CreatedAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&r.Retired, &r.BootstrappedFromStatic,
			&r.TenantID,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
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
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return store.A2AAgentDefRow{}, fmt.Errorf("a2a_agent_def create begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// RFC N: tenant is part of the version-allocation lock scope.
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"a2a_agent_def:"+row.TenantID+":"+row.Name,
	); err != nil {
		return store.A2AAgentDefRow{}, fmt.Errorf("a2a_agent_def create lock: %w", err)
	}

	if row.ParentDefID != "" {
		var n int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM a2a_agent_defs WHERE def_id = $1`, row.ParentDefID).Scan(&n); err != nil {
			return store.A2AAgentDefRow{}, fmt.Errorf("a2a_agent_def create parent check: %w", err)
		}
		if n == 0 {
			return store.A2AAgentDefRow{}, store.ErrA2AAgentDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := tx.QueryRow(ctx, `SELECT MAX(version) FROM a2a_agent_defs WHERE tenant_id = $1 AND name = $2`, row.TenantID, row.Name).Scan(&maxVer); err != nil {
		return store.A2AAgentDefRow{}, fmt.Errorf("a2a_agent_def create max version: %w", err)
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now().UTC()

	if _, err := tx.Exec(ctx, `
		INSERT INTO a2a_agent_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, tenant_id
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12)`,
		row.DefID, row.Name, row.Version, nullableString(row.ParentDefID),
		string(row.Definition), nullableString(row.Description),
		row.CreatedAt,
		nullableString(row.CreatedByAgentID), nullableString(row.CreatedByRunID),
		row.Retired, row.BootstrappedFromStatic, row.TenantID,
	); err != nil {
		return store.A2AAgentDefRow{}, fmt.Errorf("a2a_agent_def insert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return store.A2AAgentDefRow{}, fmt.Errorf("a2a_agent_def commit: %w", err)
	}
	return row, nil
}

func (s *Store) A2AAgentDefGet(ctx context.Context, defID string) (store.A2AAgentDefRow, error) {
	row, err := s.scanA2AAgentDef(s.pool.QueryRow(ctx, a2aAgentDefSelect+` WHERE def_id = $1`, defID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.A2AAgentDefRow{}, &store.ErrNotFound{Kind: "a2a_agent_def", ID: defID}
	}
	return row, err
}

func (s *Store) A2AAgentDefGetByNameVersion(ctx context.Context, name string, version int) (store.A2AAgentDefRow, error) {
	row, err := s.scanA2AAgentDef(s.pool.QueryRow(ctx, a2aAgentDefSelect+` WHERE name = $1 AND version = $2`, name, version))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.A2AAgentDefRow{}, &store.ErrNotFound{Kind: "a2a_agent_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) A2AAgentDefListByName(ctx context.Context, name string) ([]store.A2AAgentDefRow, error) {
	rows, err := s.pool.Query(ctx, a2aAgentDefSelect+` WHERE name = $1 ORDER BY version DESC`, name)
	if err != nil {
		return nil, fmt.Errorf("a2a_agent_def list by name: %w", err)
	}
	defer rows.Close()
	return s.scanA2AAgentDefRows(rows)
}

func (s *Store) A2AAgentDefListChildren(ctx context.Context, parentDefID string) ([]store.A2AAgentDefRow, error) {
	rows, err := s.pool.Query(ctx, a2aAgentDefSelect+` WHERE parent_def_id = $1 ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, fmt.Errorf("a2a_agent_def list children: %w", err)
	}
	defer rows.Close()
	return s.scanA2AAgentDefRows(rows)
}

func (s *Store) A2AAgentDefListNames(ctx context.Context) ([]store.A2AAgentDefNameSummary, error) {
	// RFC N: group by tenant_id so a name owned by N tenants yields N rows.
	rows, err := s.pool.Query(ctx, `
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
		return nil, fmt.Errorf("a2a_agent_def list names: %w", err)
	}
	defer rows.Close()

	var out []store.A2AAgentDefNameSummary
	for rows.Next() {
		var ns store.A2AAgentDefNameSummary
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LatestVersion, &ns.LastUpdated, &ns.ActiveDefID); err != nil {
			return nil, err
		}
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
	err := s.pool.QueryRow(ctx, `SELECT name, tenant_id FROM a2a_agent_defs WHERE def_id = $1`, defID).Scan(&rowName, &rowTenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return &store.ErrNotFound{Kind: "a2a_agent_def", ID: defID}
	}
	if err != nil {
		return fmt.Errorf("a2a_agent_def_active check: %w", err)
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
	_, err = s.pool.Exec(ctx, `
		INSERT INTO a2a_agent_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
		    def_id               = EXCLUDED.def_id,
		    promoted_at          = EXCLUDED.promoted_at,
		    promoted_by_agent_id = EXCLUDED.promoted_by_agent_id,
		    promoter_subject     = EXCLUDED.promoter_subject,
		    promoter_class       = EXCLUDED.promoter_class`,
		tenantID, name, defID, time.Now().UTC(), nullableString(promotedByAgentID), promoterSubject, promoterClass,
	)
	if err != nil {
		return fmt.Errorf("a2a_agent_def_active upsert: %w", err)
	}
	return nil
}

func (s *Store) A2AAgentDefGetActive(ctx context.Context, tenantID, name string) (store.A2AAgentDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass *string
	)
	err := s.pool.QueryRow(ctx, `SELECT def_id, promoter_subject, promoter_class FROM a2a_agent_def_active WHERE tenant_id = $1 AND name = $2`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.A2AAgentDefRow{}, &store.ErrNotFound{Kind: "a2a_agent_def_active", ID: name}
	}
	if err != nil {
		return store.A2AAgentDefRow{}, fmt.Errorf("a2a_agent_def_active lookup: %w", err)
	}
	promoter, err := defPromoterFromColumns(promoterSubject, promoterClass)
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
	tag, err := s.pool.Exec(ctx, `UPDATE a2a_agent_defs SET retired = $1 WHERE def_id = $2`, retired, defID)
	if err != nil {
		return fmt.Errorf("a2a_agent_def set retired: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return &store.ErrNotFound{Kind: "a2a_agent_def", ID: defID}
	}
	return nil
}

const a2aAgentDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition::text,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	tenant_id
FROM a2a_agent_defs`

func (s *Store) scanA2AAgentDef(row pgx.Row) (store.A2AAgentDefRow, error) {
	var (
		out        store.A2AAgentDefRow
		definition string
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&out.CreatedAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&out.Retired, &out.BootstrappedFromStatic,
		&out.TenantID,
	)
	if err != nil {
		return store.A2AAgentDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	return out, nil
}

func (s *Store) scanA2AAgentDefRows(rows pgx.Rows) ([]store.A2AAgentDefRow, error) {
	var out []store.A2AAgentDefRow
	for rows.Next() {
		var (
			r          store.A2AAgentDefRow
			definition string
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&r.CreatedAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&r.Retired, &r.BootstrappedFromStatic,
			&r.TenantID,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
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
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return store.WebhookDefRow{}, fmt.Errorf("webhook_def create begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// RFC N: tenant is part of the version-allocation lock scope.
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"webhook_def:"+row.TenantID+":"+row.Name,
	); err != nil {
		return store.WebhookDefRow{}, fmt.Errorf("webhook_def create lock: %w", err)
	}

	if row.ParentDefID != "" {
		var n int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM webhook_defs WHERE def_id = $1`, row.ParentDefID).Scan(&n); err != nil {
			return store.WebhookDefRow{}, fmt.Errorf("webhook_def create parent check: %w", err)
		}
		if n == 0 {
			return store.WebhookDefRow{}, store.ErrWebhookDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := tx.QueryRow(ctx, `SELECT MAX(version) FROM webhook_defs WHERE tenant_id = $1 AND name = $2`, row.TenantID, row.Name).Scan(&maxVer); err != nil {
		return store.WebhookDefRow{}, fmt.Errorf("webhook_def create max version: %w", err)
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now().UTC()

	if _, err := tx.Exec(ctx, `
		INSERT INTO webhook_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, tenant_id
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12)`,
		row.DefID, row.Name, row.Version, nullableString(row.ParentDefID),
		string(row.Definition), nullableString(row.Description),
		row.CreatedAt,
		nullableString(row.CreatedByAgentID), nullableString(row.CreatedByRunID),
		row.Retired, row.BootstrappedFromStatic, row.TenantID,
	); err != nil {
		return store.WebhookDefRow{}, fmt.Errorf("webhook_def insert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return store.WebhookDefRow{}, fmt.Errorf("webhook_def commit: %w", err)
	}
	return row, nil
}

func (s *Store) WebhookDefGet(ctx context.Context, defID string) (store.WebhookDefRow, error) {
	row, err := s.scanWebhookDef(s.pool.QueryRow(ctx, webhookDefSelect+` WHERE def_id = $1`, defID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.WebhookDefRow{}, &store.ErrNotFound{Kind: "webhook_def", ID: defID}
	}
	return row, err
}

func (s *Store) WebhookDefGetByNameVersion(ctx context.Context, name string, version int) (store.WebhookDefRow, error) {
	row, err := s.scanWebhookDef(s.pool.QueryRow(ctx, webhookDefSelect+` WHERE name = $1 AND version = $2`, name, version))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.WebhookDefRow{}, &store.ErrNotFound{Kind: "webhook_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) WebhookDefListByName(ctx context.Context, name string) ([]store.WebhookDefRow, error) {
	rows, err := s.pool.Query(ctx, webhookDefSelect+` WHERE name = $1 ORDER BY version DESC`, name)
	if err != nil {
		return nil, fmt.Errorf("webhook_def list by name: %w", err)
	}
	defer rows.Close()
	return s.scanWebhookDefRows(rows)
}

func (s *Store) WebhookDefListChildren(ctx context.Context, parentDefID string) ([]store.WebhookDefRow, error) {
	rows, err := s.pool.Query(ctx, webhookDefSelect+` WHERE parent_def_id = $1 ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, fmt.Errorf("webhook_def list children: %w", err)
	}
	defer rows.Close()
	return s.scanWebhookDefRows(rows)
}

func (s *Store) WebhookDefListNames(ctx context.Context) ([]store.WebhookDefNameSummary, error) {
	// RFC N: group by tenant_id so a name owned by N tenants yields N rows.
	rows, err := s.pool.Query(ctx, `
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
		return nil, fmt.Errorf("webhook_def list names: %w", err)
	}
	defer rows.Close()

	var out []store.WebhookDefNameSummary
	for rows.Next() {
		var ns store.WebhookDefNameSummary
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LatestVersion, &ns.LastUpdated, &ns.ActiveDefID); err != nil {
			return nil, err
		}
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
	err := s.pool.QueryRow(ctx, `SELECT name, tenant_id FROM webhook_defs WHERE def_id = $1`, defID).Scan(&rowName, &rowTenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return &store.ErrNotFound{Kind: "webhook_def", ID: defID}
	}
	if err != nil {
		return fmt.Errorf("webhook_def_active check: %w", err)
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
	_, err = s.pool.Exec(ctx, `
		INSERT INTO webhook_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
		    def_id               = EXCLUDED.def_id,
		    promoted_at          = EXCLUDED.promoted_at,
		    promoted_by_agent_id = EXCLUDED.promoted_by_agent_id,
		    promoter_subject     = EXCLUDED.promoter_subject,
		    promoter_class       = EXCLUDED.promoter_class`,
		tenantID, name, defID, time.Now().UTC(), nullableString(promotedByAgentID), promoterSubject, promoterClass,
	)
	if err != nil {
		return fmt.Errorf("webhook_def_active upsert: %w", err)
	}
	return nil
}

func (s *Store) WebhookDefGetActive(ctx context.Context, tenantID, name string) (store.WebhookDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass *string
	)
	err := s.pool.QueryRow(ctx, `SELECT def_id, promoter_subject, promoter_class FROM webhook_def_active WHERE tenant_id = $1 AND name = $2`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.WebhookDefRow{}, &store.ErrNotFound{Kind: "webhook_def_active", ID: name}
	}
	if err != nil {
		return store.WebhookDefRow{}, fmt.Errorf("webhook_def_active lookup: %w", err)
	}
	promoter, err := defPromoterFromColumns(promoterSubject, promoterClass)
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
	tag, err := s.pool.Exec(ctx, `UPDATE webhook_defs SET retired = $1 WHERE def_id = $2`, retired, defID)
	if err != nil {
		return fmt.Errorf("webhook_def set retired: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return &store.ErrNotFound{Kind: "webhook_def", ID: defID}
	}
	return nil
}

const webhookDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition::text,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	tenant_id
FROM webhook_defs`

func (s *Store) scanWebhookDef(row pgx.Row) (store.WebhookDefRow, error) {
	var (
		out        store.WebhookDefRow
		definition string
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&out.CreatedAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&out.Retired, &out.BootstrappedFromStatic,
		&out.TenantID,
	)
	if err != nil {
		return store.WebhookDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	return out, nil
}

func (s *Store) scanWebhookDefRows(rows pgx.Rows) ([]store.WebhookDefRow, error) {
	var out []store.WebhookDefRow
	for rows.Next() {
		var (
			r          store.WebhookDefRow
			definition string
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&r.CreatedAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&r.Retired, &r.BootstrappedFromStatic,
			&r.TenantID,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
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
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return store.MemoryBackendDefRow{}, fmt.Errorf("memory_backend_def create begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// RFC N: tenant is part of the version-allocation lock scope so two
	// tenants' v1 of the same name don't collide on UNIQUE(tenant_id, name,
	// version).
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"memory_backend_def:"+row.TenantID+":"+row.Name,
	); err != nil {
		return store.MemoryBackendDefRow{}, fmt.Errorf("memory_backend_def create lock: %w", err)
	}

	if row.ParentDefID != "" {
		var n int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM memory_backend_defs WHERE def_id = $1`, row.ParentDefID).Scan(&n); err != nil {
			return store.MemoryBackendDefRow{}, fmt.Errorf("memory_backend_def create parent check: %w", err)
		}
		if n == 0 {
			return store.MemoryBackendDefRow{}, store.ErrMemoryBackendDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := tx.QueryRow(ctx, `SELECT MAX(version) FROM memory_backend_defs WHERE tenant_id = $1 AND name = $2`, row.TenantID, row.Name).Scan(&maxVer); err != nil {
		return store.MemoryBackendDefRow{}, fmt.Errorf("memory_backend_def create max version: %w", err)
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now().UTC()

	if _, err := tx.Exec(ctx, `
		INSERT INTO memory_backend_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, tenant_id
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12)`,
		row.DefID, row.Name, row.Version, nullableString(row.ParentDefID),
		string(row.Definition), nullableString(row.Description),
		row.CreatedAt,
		nullableString(row.CreatedByAgentID), nullableString(row.CreatedByRunID),
		row.Retired, row.BootstrappedFromStatic, row.TenantID,
	); err != nil {
		return store.MemoryBackendDefRow{}, fmt.Errorf("memory_backend_def insert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return store.MemoryBackendDefRow{}, fmt.Errorf("memory_backend_def commit: %w", err)
	}
	return row, nil
}

func (s *Store) MemoryBackendDefGet(ctx context.Context, defID string) (store.MemoryBackendDefRow, error) {
	row, err := s.scanMemoryBackendDef(s.pool.QueryRow(ctx, memoryBackendDefSelect+` WHERE def_id = $1`, defID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.MemoryBackendDefRow{}, &store.ErrNotFound{Kind: "memory_backend_def", ID: defID}
	}
	return row, err
}

func (s *Store) MemoryBackendDefGetByNameVersion(ctx context.Context, name string, version int) (store.MemoryBackendDefRow, error) {
	row, err := s.scanMemoryBackendDef(s.pool.QueryRow(ctx, memoryBackendDefSelect+` WHERE name = $1 AND version = $2`, name, version))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.MemoryBackendDefRow{}, &store.ErrNotFound{Kind: "memory_backend_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) MemoryBackendDefListByName(ctx context.Context, name string) ([]store.MemoryBackendDefRow, error) {
	rows, err := s.pool.Query(ctx, memoryBackendDefSelect+` WHERE name = $1 ORDER BY version DESC`, name)
	if err != nil {
		return nil, fmt.Errorf("memory_backend_def list by name: %w", err)
	}
	defer rows.Close()
	return s.scanMemoryBackendDefRows(rows)
}

func (s *Store) MemoryBackendDefListChildren(ctx context.Context, parentDefID string) ([]store.MemoryBackendDefRow, error) {
	rows, err := s.pool.Query(ctx, memoryBackendDefSelect+` WHERE parent_def_id = $1 ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, fmt.Errorf("memory_backend_def list children: %w", err)
	}
	defer rows.Close()
	return s.scanMemoryBackendDefRows(rows)
}

func (s *Store) MemoryBackendDefListNames(ctx context.Context) ([]store.MemoryBackendDefNameSummary, error) {
	// RFC N: group by tenant_id so a name owned by N tenants yields N rows.
	rows, err := s.pool.Query(ctx, `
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
		return nil, fmt.Errorf("memory_backend_def list names: %w", err)
	}
	defer rows.Close()

	var out []store.MemoryBackendDefNameSummary
	for rows.Next() {
		var ns store.MemoryBackendDefNameSummary
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LatestVersion, &ns.LastUpdated, &ns.ActiveDefID); err != nil {
			return nil, err
		}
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
	err := s.pool.QueryRow(ctx, `SELECT name, tenant_id FROM memory_backend_defs WHERE def_id = $1`, defID).Scan(&rowName, &rowTenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return &store.ErrNotFound{Kind: "memory_backend_def", ID: defID}
	}
	if err != nil {
		return fmt.Errorf("memory_backend_def_active check: %w", err)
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
	_, err = s.pool.Exec(ctx, `
		INSERT INTO memory_backend_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
		    def_id               = EXCLUDED.def_id,
		    promoted_at          = EXCLUDED.promoted_at,
		    promoted_by_agent_id = EXCLUDED.promoted_by_agent_id,
		    promoter_subject     = EXCLUDED.promoter_subject,
		    promoter_class       = EXCLUDED.promoter_class`,
		tenantID, name, defID, time.Now().UTC(), nullableString(promotedByAgentID), promoterSubject, promoterClass,
	)
	if err != nil {
		return fmt.Errorf("memory_backend_def_active upsert: %w", err)
	}
	return nil
}

func (s *Store) MemoryBackendDefGetActive(ctx context.Context, tenantID, name string) (store.MemoryBackendDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass *string
	)
	err := s.pool.QueryRow(ctx, `SELECT def_id, promoter_subject, promoter_class FROM memory_backend_def_active WHERE tenant_id = $1 AND name = $2`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.MemoryBackendDefRow{}, &store.ErrNotFound{Kind: "memory_backend_def_active", ID: name}
	}
	if err != nil {
		return store.MemoryBackendDefRow{}, fmt.Errorf("memory_backend_def_active lookup: %w", err)
	}
	promoter, err := defPromoterFromColumns(promoterSubject, promoterClass)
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
	tag, err := s.pool.Exec(ctx, `UPDATE memory_backend_defs SET retired = $1 WHERE def_id = $2`, retired, defID)
	if err != nil {
		return fmt.Errorf("memory_backend_def set retired: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return &store.ErrNotFound{Kind: "memory_backend_def", ID: defID}
	}
	return nil
}

const memoryBackendDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition::text,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	tenant_id
FROM memory_backend_defs`

func (s *Store) scanMemoryBackendDef(row pgx.Row) (store.MemoryBackendDefRow, error) {
	var (
		out        store.MemoryBackendDefRow
		definition string
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&out.CreatedAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&out.Retired, &out.BootstrappedFromStatic,
		&out.TenantID,
	)
	if err != nil {
		return store.MemoryBackendDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	return out, nil
}

func (s *Store) scanMemoryBackendDefRows(rows pgx.Rows) ([]store.MemoryBackendDefRow, error) {
	var out []store.MemoryBackendDefRow
	for rows.Next() {
		var (
			r          store.MemoryBackendDefRow
			definition string
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&r.CreatedAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&r.Retired, &r.BootstrappedFromStatic,
			&r.TenantID,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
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
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return store.DocumentSourceDefRow{}, fmt.Errorf("document_source_def create begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// RFC N: tenant is part of the version-allocation lock scope so two
	// tenants' v1 of the same name don't collide on UNIQUE(tenant_id, name,
	// version).
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"document_source_def:"+row.TenantID+":"+row.Name,
	); err != nil {
		return store.DocumentSourceDefRow{}, fmt.Errorf("document_source_def create lock: %w", err)
	}

	if row.ParentDefID != "" {
		var n int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM document_source_defs WHERE def_id = $1`, row.ParentDefID).Scan(&n); err != nil {
			return store.DocumentSourceDefRow{}, fmt.Errorf("document_source_def create parent check: %w", err)
		}
		if n == 0 {
			return store.DocumentSourceDefRow{}, store.ErrDocumentSourceDefParentNotFound
		}
	}

	var maxVer sql.NullInt64
	if err := tx.QueryRow(ctx, `SELECT MAX(version) FROM document_source_defs WHERE tenant_id = $1 AND name = $2`, row.TenantID, row.Name).Scan(&maxVer); err != nil {
		return store.DocumentSourceDefRow{}, fmt.Errorf("document_source_def create max version: %w", err)
	}
	row.Version = 1
	if maxVer.Valid {
		row.Version = int(maxVer.Int64) + 1
	}
	row.CreatedAt = time.Now().UTC()

	if _, err := tx.Exec(ctx, `
		INSERT INTO document_source_defs (
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, tenant_id
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12)`,
		row.DefID, row.Name, row.Version, nullableString(row.ParentDefID),
		string(row.Definition), nullableString(row.Description),
		row.CreatedAt,
		nullableString(row.CreatedByAgentID), nullableString(row.CreatedByRunID),
		row.Retired, row.BootstrappedFromStatic, row.TenantID,
	); err != nil {
		return store.DocumentSourceDefRow{}, fmt.Errorf("document_source_def insert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return store.DocumentSourceDefRow{}, fmt.Errorf("document_source_def commit: %w", err)
	}
	return row, nil
}

func (s *Store) DocumentSourceDefGet(ctx context.Context, defID string) (store.DocumentSourceDefRow, error) {
	row, err := s.scanDocumentSourceDef(s.pool.QueryRow(ctx, documentSourceDefSelect+` WHERE def_id = $1`, defID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.DocumentSourceDefRow{}, &store.ErrNotFound{Kind: "document_source_def", ID: defID}
	}
	return row, err
}

func (s *Store) DocumentSourceDefGetByNameVersion(ctx context.Context, name string, version int) (store.DocumentSourceDefRow, error) {
	row, err := s.scanDocumentSourceDef(s.pool.QueryRow(ctx, documentSourceDefSelect+` WHERE name = $1 AND version = $2`, name, version))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.DocumentSourceDefRow{}, &store.ErrNotFound{Kind: "document_source_def", ID: fmt.Sprintf("%s@v%d", name, version)}
	}
	return row, err
}

func (s *Store) DocumentSourceDefListByName(ctx context.Context, name string) ([]store.DocumentSourceDefRow, error) {
	rows, err := s.pool.Query(ctx, documentSourceDefSelect+` WHERE name = $1 ORDER BY version DESC`, name)
	if err != nil {
		return nil, fmt.Errorf("document_source_def list by name: %w", err)
	}
	defer rows.Close()
	return s.scanDocumentSourceDefRows(rows)
}

func (s *Store) DocumentSourceDefListChildren(ctx context.Context, parentDefID string) ([]store.DocumentSourceDefRow, error) {
	rows, err := s.pool.Query(ctx, documentSourceDefSelect+` WHERE parent_def_id = $1 ORDER BY version DESC`, parentDefID)
	if err != nil {
		return nil, fmt.Errorf("document_source_def list children: %w", err)
	}
	defer rows.Close()
	return s.scanDocumentSourceDefRows(rows)
}

func (s *Store) DocumentSourceDefListNames(ctx context.Context) ([]store.DocumentSourceDefNameSummary, error) {
	// RFC N: group by tenant_id so a name owned by N tenants yields N rows.
	rows, err := s.pool.Query(ctx, `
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
		return nil, fmt.Errorf("document_source_def list names: %w", err)
	}
	defer rows.Close()

	var out []store.DocumentSourceDefNameSummary
	for rows.Next() {
		var ns store.DocumentSourceDefNameSummary
		if err := rows.Scan(&ns.TenantID, &ns.Name, &ns.VersionCount, &ns.LatestVersion, &ns.LastUpdated, &ns.ActiveDefID); err != nil {
			return nil, err
		}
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
	err := s.pool.QueryRow(ctx, `SELECT name, tenant_id FROM document_source_defs WHERE def_id = $1`, defID).Scan(&rowName, &rowTenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return &store.ErrNotFound{Kind: "document_source_def", ID: defID}
	}
	if err != nil {
		return fmt.Errorf("document_source_def_active check: %w", err)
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
	_, err = s.pool.Exec(ctx, `
		INSERT INTO document_source_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
		    def_id               = EXCLUDED.def_id,
		    promoted_at          = EXCLUDED.promoted_at,
		    promoted_by_agent_id = EXCLUDED.promoted_by_agent_id,
		    promoter_subject     = EXCLUDED.promoter_subject,
		    promoter_class       = EXCLUDED.promoter_class`,
		tenantID, name, defID, time.Now().UTC(), nullableString(promotedByAgentID), promoterSubject, promoterClass,
	)
	if err != nil {
		return fmt.Errorf("document_source_def_active upsert: %w", err)
	}
	return nil
}

func (s *Store) DocumentSourceDefGetActive(ctx context.Context, tenantID, name string) (store.DocumentSourceDefRow, error) {
	var (
		defID                          string
		promoterSubject, promoterClass *string
	)
	err := s.pool.QueryRow(ctx, `SELECT def_id, promoter_subject, promoter_class FROM document_source_def_active WHERE tenant_id = $1 AND name = $2`, tenantID, name).Scan(&defID, &promoterSubject, &promoterClass)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.DocumentSourceDefRow{}, &store.ErrNotFound{Kind: "document_source_def_active", ID: name}
	}
	if err != nil {
		return store.DocumentSourceDefRow{}, fmt.Errorf("document_source_def_active lookup: %w", err)
	}
	promoter, err := defPromoterFromColumns(promoterSubject, promoterClass)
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
	tag, err := s.pool.Exec(ctx, `UPDATE document_source_defs SET retired = $1 WHERE def_id = $2`, retired, defID)
	if err != nil {
		return fmt.Errorf("document_source_def set retired: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return &store.ErrNotFound{Kind: "document_source_def", ID: defID}
	}
	return nil
}

const documentSourceDefSelect = `SELECT
	def_id, name, version,
	COALESCE(parent_def_id, ''),
	definition::text,
	COALESCE(description, ''),
	created_at,
	COALESCE(created_by_agent_id, ''),
	COALESCE(created_by_run_id, ''),
	retired,
	bootstrapped_from_static,
	tenant_id
FROM document_source_defs`

func (s *Store) scanDocumentSourceDef(row pgx.Row) (store.DocumentSourceDefRow, error) {
	var (
		out        store.DocumentSourceDefRow
		definition string
	)
	err := row.Scan(
		&out.DefID, &out.Name, &out.Version,
		&out.ParentDefID,
		&definition,
		&out.Description,
		&out.CreatedAt,
		&out.CreatedByAgentID, &out.CreatedByRunID,
		&out.Retired, &out.BootstrappedFromStatic,
		&out.TenantID,
	)
	if err != nil {
		return store.DocumentSourceDefRow{}, err
	}
	out.Definition = json.RawMessage(definition)
	return out, nil
}

func (s *Store) scanDocumentSourceDefRows(rows pgx.Rows) ([]store.DocumentSourceDefRow, error) {
	var out []store.DocumentSourceDefRow
	for rows.Next() {
		var (
			r          store.DocumentSourceDefRow
			definition string
		)
		if err := rows.Scan(
			&r.DefID, &r.Name, &r.Version,
			&r.ParentDefID,
			&definition,
			&r.Description,
			&r.CreatedAt,
			&r.CreatedByAgentID, &r.CreatedByRunID,
			&r.Retired, &r.BootstrappedFromStatic,
			&r.TenantID,
		); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- v1.x RFC E ScheduleDef runtime (sweeper-side) ----

func (s *Store) ScheduleRunStateSeed(ctx context.Context, defID string, nextRunAt time.Time) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO schedule_run_state (def_id, next_run_at) VALUES ($1, $2)
		 ON CONFLICT (def_id) DO UPDATE SET next_run_at = EXCLUDED.next_run_at`,
		defID, nextRunAt,
	)
	if err != nil {
		return fmt.Errorf("schedule_run_state seed: %w", err)
	}
	return nil
}

// scheduleRunStateColumns is every schedule_run_state column, in the order
// scanScheduleRunState reads them.
const scheduleRunStateColumns = `def_id, last_run_at, last_run_id, last_status, last_error, next_run_at, paused_until, fire_count, slot_at, claimed_by, claimed_at, finished_at, catch_up_until, missed_slots`

// scanScheduleRunState reads one row selected as scheduleRunStateColumns.
func scanScheduleRunState(scan func(dest ...any) error) (store.ScheduleRunStateRow, error) {
	var (
		out                                  store.ScheduleRunStateRow
		lastRunAt, pausedUntil               *time.Time
		slotAt, claimedAt, finishedAt        *time.Time
		catchUpUntil                         *time.Time
		lastRunID, lastStatus, lastError, by *string
	)
	if err := scan(&out.DefID, &lastRunAt, &lastRunID, &lastStatus, &lastError, &out.NextRunAt, &pausedUntil, &out.FireCount,
		&slotAt, &by, &claimedAt, &finishedAt, &catchUpUntil, &out.MissedSlots); err != nil {
		return store.ScheduleRunStateRow{}, err
	}
	deref := func(t *time.Time) time.Time {
		if t == nil {
			return time.Time{}
		}
		return *t
	}
	str := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	out.LastRunAt = deref(lastRunAt)
	out.LastRunID = str(lastRunID)
	out.LastStatus = str(lastStatus)
	out.LastError = str(lastError)
	out.PausedUntil = deref(pausedUntil)
	out.SlotAt = deref(slotAt)
	out.ClaimedBy = str(by)
	out.ClaimedAt = deref(claimedAt)
	out.FinishedAt = deref(finishedAt)
	out.CatchUpUntil = deref(catchUpUntil)
	return out, nil
}

func (s *Store) ScheduleRunStateGet(ctx context.Context, defID string) (store.ScheduleRunStateRow, error) {
	out, err := scanScheduleRunState(s.pool.QueryRow(ctx,
		`SELECT `+scheduleRunStateColumns+` FROM schedule_run_state WHERE def_id = $1`, defID,
	).Scan)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ScheduleRunStateRow{}, &store.ErrNotFound{Kind: "schedule_run_state", ID: defID}
	}
	return out, err
}

func (s *Store) ScheduleRunStateClaim(ctx context.Context, in store.ScheduleSlotClaim) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE schedule_run_state SET
			next_run_at = $1, slot_at = $2, claimed_by = $3, claimed_at = $4,
			catch_up_until = $6,
			missed_slots = CASE WHEN $7 > 0 THEN $7 ELSE missed_slots END
		 WHERE def_id = $5 AND next_run_at = $2
		   AND (paused_until IS NULL OR paused_until <= $4)`,
		in.NextRunAt, in.Slot, nullIfEmpty(in.ClaimedBy), in.ClaimedAt, in.DefID,
		nullTime(in.CatchUpUntil), in.MissedSlots,
	)
	if err != nil {
		return false, fmt.Errorf("schedule_run_state claim: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

func (s *Store) ScheduleRunStateListDue(ctx context.Context, now time.Time) ([]store.ScheduleDueRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT srs.def_id, sd.name, sd.definition::text, srs.next_run_at,
		        sd.tenant_id, sd.bootstrapped_from_static, srs.catch_up_until, sd.created_at
		 FROM schedule_run_state srs
		 JOIN schedule_def_active sda ON sda.def_id = srs.def_id
		 JOIN schedule_defs sd ON sd.def_id = srs.def_id
		 WHERE srs.next_run_at <= $1
		   AND sd.retired = FALSE
		   AND (srs.paused_until IS NULL OR srs.paused_until <= $1)
		 ORDER BY srs.next_run_at ASC`,
		now,
	)
	if err != nil {
		return nil, fmt.Errorf("schedule_run_state list due: %w", err)
	}
	defer rows.Close()
	var out []store.ScheduleDueRow
	for rows.Next() {
		var (
			r            store.ScheduleDueRow
			definition   string
			catchUpUntil *time.Time
		)
		if err := rows.Scan(&r.DefID, &r.Name, &definition, &r.NextRunAt, &r.OwnerTenantID, &r.BootstrappedFromStatic, &catchUpUntil, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		if catchUpUntil != nil {
			r.CatchUpUntil = *catchUpUntil
		}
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
	tag, err := s.pool.Exec(ctx,
		`UPDATE schedule_run_state SET
			last_run_at = $1,
			last_run_id = $2,
			last_status = $3,
			last_error = $4,
			fire_count = fire_count + $5
		 WHERE def_id = $6`,
		in.LastRunAt, in.LastRunID, in.LastStatus, in.LastError,
		fireInc, in.DefID,
	)
	if err != nil {
		return fmt.Errorf("schedule_run_state record result: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return &store.ErrNotFound{Kind: "schedule_run_state", ID: in.DefID}
	}
	return nil
}

func (s *Store) ScheduleActiveRunStart(ctx context.Context, in store.ScheduleActiveRun) error {
	if in.DefID == "" || in.RunID == "" {
		return fmt.Errorf("schedule active run start: def_id and run_id required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("schedule active run start: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx,
		`INSERT INTO schedule_active_runs (run_id, def_id, slot_at, catch_up, started_at, claimed_by)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		in.RunID, in.DefID, in.SlotAt, in.CatchUp, in.StartedAt, nullIfEmpty(in.ClaimedBy),
	); err != nil {
		return fmt.Errorf("schedule active run start: insert: %w", err)
	}
	tag, err := tx.Exec(ctx,
		`UPDATE schedule_run_state SET
			last_status = 'running', last_run_id = $1, last_run_at = $2, last_error = NULL,
			fire_count = fire_count + 1
		 WHERE def_id = $3`,
		in.RunID, in.StartedAt, in.DefID,
	)
	if err != nil {
		return fmt.Errorf("schedule active run start: state: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return &store.ErrNotFound{Kind: "schedule_run_state", ID: in.DefID}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("schedule active run start: commit: %w", err)
	}
	return nil
}

func (s *Store) ScheduleActiveRunFinish(ctx context.Context, in store.ScheduleRunFinish) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("schedule active run finish: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `DELETE FROM schedule_active_runs WHERE run_id = $1`, in.RunID)
	if err != nil {
		return false, fmt.Errorf("schedule active run finish: delete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// Someone else finished it.
		return false, nil
	}
	// The def's state row may be gone (the def was deleted while its run
	// ran); the run is still finished.
	if _, err := tx.Exec(ctx,
		`UPDATE schedule_run_state SET
			last_status = $1, last_error = $2, last_run_id = $3, finished_at = $4
		 WHERE def_id = $5`,
		in.Status, nullIfEmpty(in.Error), in.RunID, in.FinishedAt, in.DefID,
	); err != nil {
		return false, fmt.Errorf("schedule active run finish: state: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("schedule active run finish: commit: %w", err)
	}
	return true, nil
}

// scheduleActiveRunColumns is every schedule_active_runs column, in the order
// scanScheduleActiveRun reads them.
const scheduleActiveRunColumns = `a.def_id, a.run_id, a.slot_at, a.catch_up, a.started_at, a.claimed_by`

func scanScheduleActiveRun(scan func(dest ...any) error, extra ...any) (store.ScheduleActiveRun, error) {
	var (
		out store.ScheduleActiveRun
		by  *string
	)
	dest := append([]any{&out.DefID, &out.RunID, &out.SlotAt, &out.CatchUp, &out.StartedAt, &by}, extra...)
	if err := scan(dest...); err != nil {
		return store.ScheduleActiveRun{}, err
	}
	if by != nil {
		out.ClaimedBy = *by
	}
	return out, nil
}

func (s *Store) ScheduleActiveRunsList(ctx context.Context, defID string) ([]store.ScheduleActiveRun, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+scheduleActiveRunColumns+` FROM schedule_active_runs a
		 WHERE a.def_id = $1 ORDER BY a.started_at ASC, a.run_id ASC`, defID)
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
	n := len(store.TerminalRunStatuses)
	args := append(store.TerminalRunStatusArgs(), limit)
	rows, err := s.pool.Query(ctx,
		`SELECT `+scheduleActiveRunColumns+`, r.id IS NOT NULL, COALESCE(r.status, ''), COALESCE(r.error, ''), COALESCE(r.agent_id, '')
		 FROM schedule_active_runs a LEFT JOIN runs r ON r.id = a.run_id
		 WHERE r.id IS NULL OR r.status IN (`+pgPlaceholders(1, n)+`)
		 ORDER BY a.started_at ASC, a.run_id ASC
		 LIMIT $`+strconv.Itoa(n+1), args...)
	if err != nil {
		return nil, fmt.Errorf("schedule active runs list ended: %w", err)
	}
	defer rows.Close()
	var out []store.ScheduleActiveRunEnded
	for rows.Next() {
		var (
			e      store.ScheduleActiveRunEnded
			status string
		)
		r, err := scanScheduleActiveRun(rows.Scan, &e.RunFound, &status, &e.RunError, &e.AgentID)
		if err != nil {
			return nil, fmt.Errorf("scan schedule_active_runs ended: %w", err)
		}
		e.ScheduleActiveRun = r
		e.RunStatus = store.RunStatus(status)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) ScheduleRunStatePause(ctx context.Context, defID string, until time.Time) error {
	var arg any = nil
	if !until.IsZero() {
		arg = until
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE schedule_run_state SET paused_until = $1 WHERE def_id = $2`,
		arg, defID,
	)
	if err != nil {
		return fmt.Errorf("schedule_run_state pause: %w", err)
	}
	if tag.RowsAffected() == 0 {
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
	_, err := s.pool.Exec(ctx,
		`INSERT INTO schedule_run_state (def_id, next_run_at, fire_count) VALUES ($1, $2, $3)
		 ON CONFLICT (def_id) DO UPDATE SET
		     next_run_at = EXCLUDED.next_run_at,
		     fire_count  = GREATEST(schedule_run_state.fire_count, EXCLUDED.fire_count)`,
		defID, nextRunAt, fireCount,
	)
	if err != nil {
		return fmt.Errorf("schedule_run_state seed with fire count: %w", err)
	}
	return nil
}

// ---- snapshot: schedule_defs, schedule_def_active, schedule_run_state ----

// SnapshotReadScheduleDefs returns every tenant's schedule defs in lineage
// order (tenant_id, name, version).
func (s *Store) SnapshotReadScheduleDefs(ctx context.Context) ([]store.ScheduleDefRow, error) {
	rows, err := s.pool.Query(ctx, scheduleDefSelect+` ORDER BY tenant_id ASC, name ASC, version ASC`)
	if err != nil {
		return nil, fmt.Errorf("snapshot read schedule_defs: %w", err)
	}
	defer rows.Close()
	return s.scanScheduleDefRows(rows)
}

// SnapshotReadScheduleDefActive returns every active pointer.
func (s *Store) SnapshotReadScheduleDefActive(ctx context.Context) ([]store.ScheduleDefActiveEntry, error) {
	rows, err := s.pool.Query(ctx,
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
			e        store.ScheduleDefActiveEntry
			promoter *string
			pSubject *string
			pClass   *string
		)
		if err := rows.Scan(&e.Name, &e.DefID, &e.PromotedAt, &promoter, &e.TenantID, &pSubject, &pClass); err != nil {
			return nil, fmt.Errorf("scan schedule_def_active: %w", err)
		}
		if promoter != nil {
			e.PromotedByAgentID = *promoter
		}
		if e.Promoter, err = defPromoterFromColumns(pSubject, pClass); err != nil {
			return nil, fmt.Errorf("schedule_def_active %q: %w", e.Name, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotReadScheduleRunState returns every run-state row.
func (s *Store) SnapshotReadScheduleRunState(ctx context.Context) ([]store.ScheduleRunStateRow, error) {
	rows, err := s.pool.Query(ctx,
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

// SnapshotRestoreScheduleDef inserts one def keeping every column. A row on
// def_id is left alone; a different live row on (tenant_id, name, version),
// such as the target's own yaml bootstrap, is a unique violation the restore
// turns into a warning.
func (s *Store) SnapshotRestoreScheduleDef(ctx context.Context, r store.ScheduleDefRow) (bool, error) {
	if r.DefID == "" || r.Name == "" {
		return false, fmt.Errorf("snapshot restore schedule_def: def_id and name required")
	}
	createdAt := r.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO schedule_defs(
			def_id, name, version, parent_def_id, definition, description,
			created_at, created_by_agent_id, created_by_run_id,
			retired, bootstrapped_from_static, tenant_id
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12)
		 ON CONFLICT (def_id) DO NOTHING`,
		r.DefID, r.Name, r.Version, nullIfEmpty(r.ParentDefID),
		string(r.Definition), nullIfEmpty(r.Description),
		createdAt, nullIfEmpty(r.CreatedByAgentID), nullIfEmpty(r.CreatedByRunID),
		r.Retired, r.BootstrappedFromStatic, r.TenantID,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore schedule_def: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SnapshotRestoreScheduleDefActive inserts one active pointer; a live pointer
// on (tenant_id, name) stands.
func (s *Store) SnapshotRestoreScheduleDefActive(ctx context.Context, e store.ScheduleDefActiveEntry) (bool, error) {
	if e.Name == "" || e.DefID == "" {
		return false, fmt.Errorf("snapshot restore schedule_def_active: name and def_id required")
	}
	promotedAt := e.PromotedAt
	if promotedAt.IsZero() {
		promotedAt = time.Now().UTC()
	}
	pSubject, pClass, err := sqlshared.DefPromoterArgs(e.Promoter)
	if err != nil {
		return false, fmt.Errorf("snapshot restore schedule_def_active: %w", err)
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO schedule_def_active(tenant_id, name, def_id, promoted_at, promoted_by_agent_id, promoter_subject, promoter_class) VALUES ($1, $2, $3, $4, $5, $6, $7)
		 ON CONFLICT (tenant_id, name) DO NOTHING`,
		e.TenantID, e.Name, e.DefID, promotedAt, nullIfEmpty(e.PromotedByAgentID), pSubject, pClass,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore schedule_def_active: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SnapshotReadScheduleActiveRuns returns every tracked scheduled run.
func (s *Store) SnapshotReadScheduleActiveRuns(ctx context.Context) ([]store.ScheduleActiveRun, error) {
	rows, err := s.pool.Query(ctx,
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
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO schedule_active_runs (run_id, def_id, slot_at, catch_up, started_at, claimed_by)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 ON CONFLICT (run_id) DO NOTHING`,
		r.RunID, r.DefID, r.SlotAt, r.CatchUp, r.StartedAt, nullIfEmpty(r.ClaimedBy),
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore schedule_active_runs: %w", err)
	}
	return tag.RowsAffected() > 0, nil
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
	ts := func(t time.Time) any {
		if t.IsZero() {
			return nil
		}
		return t
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO schedule_run_state(`+scheduleRunStateColumns+`)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		 ON CONFLICT (def_id) DO NOTHING`,
		r.DefID, ts(r.LastRunAt), nullIfEmpty(r.LastRunID), nullIfEmpty(r.LastStatus), nullIfEmpty(r.LastError),
		r.NextRunAt, ts(r.PausedUntil), r.FireCount,
		ts(r.SlotAt), nullIfEmpty(r.ClaimedBy), ts(r.ClaimedAt), ts(r.FinishedAt),
		ts(r.CatchUpUntil), r.MissedSlots,
	)
	if err != nil {
		return false, fmt.Errorf("snapshot restore schedule_run_state: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ---- Evaluation ----

func (s *Store) EvaluationSubmit(ctx context.Context, row store.EvaluationRow) (store.EvaluationRow, error) {
	if row.EvalID == "" || row.RunID == "" || row.EmitterRole == "" {
		return store.EvaluationRow{}, fmt.Errorf("evaluation: eval_id, run_id, emitter_role required")
	}
	row.CreatedAt = time.Now().UTC()
	var dimsJSON, judgementJSON any
	if len(row.Dimensions) > 0 {
		b, err := json.Marshal(row.Dimensions)
		if err != nil {
			return store.EvaluationRow{}, fmt.Errorf("evaluation: marshal dimensions: %w", err)
		}
		dimsJSON = string(b)
	}
	if len(row.Judgement) > 0 {
		judgementJSON = string(row.Judgement)
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO evaluations (
			eval_id, run_id, def_id, score, dimensions, judgement, rationale,
			emitter_role, emitter_agent_id, emitter_run_id, created_at
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6::jsonb, $7, $8, $9, $10, $11)`,
		row.EvalID, row.RunID, nullableString(row.DefID), row.Score,
		dimsJSON, judgementJSON, nullableString(row.Rationale),
		row.EmitterRole, nullableString(row.EmitterAgentID), nullableString(row.EmitterRunID),
		row.CreatedAt,
	); err != nil {
		return store.EvaluationRow{}, fmt.Errorf("evaluation submit: %w", err)
	}
	return row, nil
}

func (s *Store) EvaluationGet(ctx context.Context, evalID string) (store.EvaluationRow, error) {
	row, err := s.scanEvaluation(s.pool.QueryRow(ctx, evaluationSelect+` WHERE eval_id = $1`, evalID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.EvaluationRow{}, &store.ErrNotFound{Kind: "evaluation", ID: evalID}
	}
	return row, err
}

func (s *Store) EvaluationListForRun(ctx context.Context, runID string, limit int) ([]store.EvaluationRow, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, evaluationSelect+` WHERE run_id = $1 ORDER BY created_at DESC LIMIT $2`, runID, limit)
	if err != nil {
		return nil, fmt.Errorf("evaluation list for run: %w", err)
	}
	defer rows.Close()
	return s.scanEvaluationRows(rows)
}

func (s *Store) EvaluationListForDef(ctx context.Context, defID string, limit int, tenant store.EvaluationTenantFilter) ([]store.EvaluationRow, error) {
	if limit <= 0 {
		limit = 100
	}
	q := evaluationSelect + ` WHERE def_id = $1`
	args := []any{defID}
	if tenant.Confined {
		q += evaluationRunTenantClause("$2")
		args = append(args, tenant.TenantID)
	}
	args = append(args, limit)
	rows, err := s.pool.Query(ctx, q+fmt.Sprintf(` ORDER BY created_at DESC LIMIT $%d`, len(args)), args...)
	if err != nil {
		return nil, fmt.Errorf("evaluation list for def: %w", err)
	}
	defer rows.Close()
	return s.scanEvaluationRows(rows)
}

func (s *Store) EvaluationAggregate(ctx context.Context, defID string, opts store.AggregateOpts) (store.AggregateResult, error) {
	defIDs := []string{defID}
	if opts.IncludeLineage {
		ancestors, err := s.walkAncestors(ctx, defID)
		if err != nil {
			return store.AggregateResult{}, err
		}
		defIDs = append(defIDs, ancestors...)
	}
	if len(defIDs) > 1000 {
		defIDs = defIDs[:1000]
	}
	q := evaluationSelect + ` WHERE def_id = ANY($1)`
	args := []any{defIDs}
	if opts.Tenant.Confined {
		q += evaluationRunTenantClause("$2")
		args = append(args, opts.Tenant.TenantID)
	}
	rows, err := s.pool.Query(ctx, q+` ORDER BY created_at ASC`, args...)
	if err != nil {
		return store.AggregateResult{}, fmt.Errorf("evaluation aggregate: %w", err)
	}
	defer rows.Close()
	evals, err := s.scanEvaluationRows(rows)
	if err != nil {
		return store.AggregateResult{}, err
	}
	return computeAggregate(defID, evals, opts.IncludeLineage), nil
}

func (s *Store) walkAncestors(ctx context.Context, defID string) ([]string, error) {
	var ancestors []string
	seen := map[string]bool{defID: true}
	cur := defID
	for i := 0; i < 100; i++ {
		var parent sql.NullString
		err := s.pool.QueryRow(ctx, `SELECT parent_def_id FROM agent_defs WHERE def_id = $1`, cur).Scan(&parent)
		if errors.Is(err, pgx.ErrNoRows) || !parent.Valid || parent.String == "" {
			return ancestors, nil
		}
		if err != nil {
			return nil, err
		}
		if seen[parent.String] {
			return ancestors, nil
		}
		seen[parent.String] = true
		ancestors = append(ancestors, parent.String)
		cur = parent.String
	}
	return ancestors, nil
}

// evaluationRunTenantClause keeps an evaluation only when its run is in the
// tenant bound to param (see store.EvaluationTenantFilter). A pre-tenant run
// row has NULL tenant_id, which is the "" tenant.
func evaluationRunTenantClause(param string) string {
	return ` AND EXISTS (SELECT 1 FROM runs r WHERE r.id = evaluations.run_id AND COALESCE(r.tenant_id, '') = ` + param + `)`
}

const evaluationSelect = `SELECT
	eval_id, run_id,
	COALESCE(def_id, ''),
	score,
	COALESCE(dimensions::text, ''),
	COALESCE(judgement::text, ''),
	COALESCE(rationale, ''),
	emitter_role,
	COALESCE(emitter_agent_id, ''),
	COALESCE(emitter_run_id, ''),
	created_at
FROM evaluations`

func (s *Store) scanEvaluation(row pgx.Row) (store.EvaluationRow, error) {
	var (
		out                   store.EvaluationRow
		dimensions, judgement string
	)
	if err := row.Scan(
		&out.EvalID, &out.RunID, &out.DefID, &out.Score,
		&dimensions, &judgement, &out.Rationale,
		&out.EmitterRole, &out.EmitterAgentID, &out.EmitterRunID,
		&out.CreatedAt,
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
	return out, nil
}

func (s *Store) scanEvaluationRows(rows pgx.Rows) ([]store.EvaluationRow, error) {
	var out []store.EvaluationRow
	for rows.Next() {
		var (
			r                     store.EvaluationRow
			dimensions, judgement string
		)
		if err := rows.Scan(
			&r.EvalID, &r.RunID, &r.DefID, &r.Score,
			&dimensions, &judgement, &r.Rationale,
			&r.EmitterRole, &r.EmitterAgentID, &r.EmitterRunID,
			&r.CreatedAt,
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
		out = append(out, r)
	}
	return out, rows.Err()
}

// nullableString returns sql.NullString-equivalent for pgx Exec args.
// pgx accepts `nil` for NULL; empty strings stay as empty NOT NULL —
// but our columns are TEXT NULL so we pass nil to mean NULL.
func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// computeAggregate + statsOf are defined in the sqlite adapter and
// live in package store_sqlite. To avoid duplicating the aggregation
// kernel, we redeclare it here as well — the two packages don't
// share a parent except `store`, and putting the kernel in `store`
// would force `store` to know about ScoreStats math. Leaving these
// here for now; if a third backend lands we'll extract a helper
// package.
//
// (Below copies are intentionally identical to sqlite's bodies.)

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
	out.Score.Latest = evals[len(evals)-1].Score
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
// Mirrors the SQLite implementation in sqlite.go — duplicated
// intentionally; extract to a shared package if a third backend lands.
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
	out.Latest = vals[len(vals)-1]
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

// escapeLikePrefix neutralises the LIKE wildcards in `prefix` so an
// agent searching for "events_2026" doesn't get treated as
// "events" + any-char + "2026". Backslash is the ESCAPE clause.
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

// ---- helpers ----

// retryOnTransientConn retries fn when it returns a transient
// connection-establishment error (SQLSTATE 53300 "too many clients
// already" + plain "connection refused"). These errors fire BEFORE
// the query runs, so retry is safe — no risk of double-write.
//
// Three attempts with 50ms then 150ms backoff between them (the
// third attempt fires without an additional sleep — the
// attempt==maxAttempts-1 guard returns immediately on exhaustion)
// = 200ms total worst-case backoff. Empirically this absorbs the
// launch-storm transients seen in the v0.12.8 baseline x1000
// (2026-05-27) where 1000 circuits POST'd within ~5 seconds against
// postgres:16 with max_connections=100 + pool=128. Three attempts
// give the pool enough time to free a connection after the first
// wave's AppendEvents complete.
//
// Mid-query errors (EOF, broken pipe) are NOT retried — those can
// fire after the server has committed and a retry would
// double-write. The classifier is intentionally narrow.
//
// ctx-aware: a cancelled ctx short-circuits the backoff and returns
// ctx.Err() rather than the underlying transient error.
func retryOnTransientConn(ctx context.Context, fn func() error) error {
	const maxAttempts = 3
	backoff := 50 * time.Millisecond
	var err error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		err = fn()
		if err == nil {
			return nil
		}
		if !isTransientConnErr(err) || attempt == maxAttempts-1 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 3
	}
	return err
}

// isTransientConnErr matches the two cleanly-retryable
// connection-establishment shapes seen in v0.12.8 load testing.
// Intentionally narrow: anything mid-query is NOT classified
// transient — those errors might fire after a partial write.
func isTransientConnErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	// SQLSTATE 53300 — postgres max_connections exhausted at the
	// server side. The connection attempt was rejected without any
	// state change on the server. Safe to retry.
	if strings.Contains(msg, "SQLSTATE 53300") ||
		strings.Contains(msg, "too many clients already") {
		return true
	}
	// Connection refused — typically during pool warm-up or when
	// the server is restarting. Same shape: no state change yet.
	if strings.Contains(msg, "connection refused") {
		return true
	}
	return false
}

// rowScanner is the subset of pgx.Row + pgx.Rows we need for the shared
// scanRun() — both single-row QueryRow and multi-row Rows.Scan return a
// type that satisfies this.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanRun reads one run row from pgx into a store.Run, converting
// nullable columns through pointer-string scratch variables.
//
// Trailing column is `s.agent` from the LEFT JOIN onto sessions —
// surfaces the human-readable agent name (yaml-declared, e.g.
// "qa-agent") on every Run without a separate session lookup.
func scanRun(r rowScanner) (store.Run, error) {
	var (
		out store.Run

		started    time.Time
		completed  *time.Time
		stopReason *string
		model      *string
		provider   *string
		errMsg     *string

		agentID, parentAgentID, parentRunID, userID, userTier *string
		agentDefID                                            *string
		pauseState                                            *string
		replicaID                                             *string
		parentContext                                         *string
		idempotencyKey                                        *string
		deliveryAltKey                                        *string
		tenantID                                              *string
		lastHeartbeatAt                                       *time.Time
		sessAgent                                             *string

		cost                                              *float64
		costCurrency, credentialSource, credentialScopeID *string
		runConfig                                         *string
		result                                            *string

		interactive           bool
		operatorKeyRestricted bool
		isolated              bool
		noUserScope           bool
		credentialLend        string
		lendEligible          bool
		statusStr             string
	)
	if err := r.Scan(
		&out.ID, &out.SessionID, &statusStr, &started, &completed, &stopReason,
		&out.InputTokens, &out.OutputTokens, &out.CacheCreationTokens, &out.CacheReadTokens, &out.CacheWriteLongTokens,
		&model, &provider, &errMsg,
		&agentID, &parentAgentID, &parentRunID, &userID, &lastHeartbeatAt,
		&userTier,
		&agentDefID, &pauseState, &replicaID, &parentContext, &idempotencyKey, &deliveryAltKey, &tenantID,
		&interactive, &operatorKeyRestricted, &isolated, &noUserScope, &credentialLend, &lendEligible, &out.Retention,
		&cost, &costCurrency, &credentialSource, &credentialScopeID,
		&out.TraceID,
		&runConfig,
		&result,
		&sessAgent,
	); err != nil {
		return store.Run{}, err
	}
	out.Status = store.RunStatus(statusStr)
	out.StartedAt = started
	if completed != nil {
		out.CompletedAt = *completed
	}
	if stopReason != nil {
		out.StopReason = *stopReason
	}
	if model != nil {
		out.Model = *model
	}
	if provider != nil {
		out.Provider = *provider
	}
	if errMsg != nil {
		out.ErrorMsg = *errMsg
	}
	if agentID != nil {
		out.AgentID = *agentID
	}
	if parentAgentID != nil {
		out.ParentAgentID = *parentAgentID
	}
	if parentRunID != nil {
		out.ParentRunID = *parentRunID
	}
	if userID != nil {
		out.UserID = *userID
	}
	if lastHeartbeatAt != nil {
		out.LastHeartbeatAt = *lastHeartbeatAt
	}
	if userTier != nil {
		out.UserTier = *userTier
	}
	if agentDefID != nil {
		out.AgentDefID = *agentDefID
	}
	if pauseState != nil {
		out.PauseState = *pauseState
	}
	if replicaID != nil {
		out.ReplicaID = *replicaID
	}
	if parentContext != nil {
		pc, err := store.DecodeParentContext(*parentContext)
		if err != nil {
			return store.Run{}, fmt.Errorf("decode parent_context: %w", err)
		}
		out.ParentContext = pc
	}
	if idempotencyKey != nil {
		out.IdempotencyKey = *idempotencyKey
	}
	if deliveryAltKey != nil {
		out.DeliveryAltKey = *deliveryAltKey
	}
	if tenantID != nil {
		out.TenantID = *tenantID
	}
	out.Interactive = interactive
	out.OperatorKeyRestricted = operatorKeyRestricted
	out.Isolated = isolated
	out.CredentialsNoUserScope = noUserScope
	out.CredentialLend = store.DecodeCredentialLend(credentialLend)
	out.LendEligible = lendEligible
	if cost != nil {
		out.Cost = cost
	}
	if costCurrency != nil {
		out.CostCurrency = *costCurrency
	}
	if credentialSource != nil {
		out.CredentialSource = *credentialSource
	}
	if credentialScopeID != nil {
		out.CredentialScopeID = *credentialScopeID
	}
	if runConfig != nil {
		out.RunConfig = json.RawMessage(*runConfig)
	}
	if result != nil {
		out.Result = json.RawMessage(*result)
	}
	if sessAgent != nil {
		out.Agent = *sessAgent
	}
	return out, nil
}

func scanRunRows(rows pgx.Rows) ([]store.Run, error) {
	out := []store.Run{}
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, fmt.Errorf("scan run: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iter runs: %w", err)
	}
	return out, nil
}

// nullableText returns nil for an empty string so the column writes NULL
// instead of "". Matters for the partial indexes on `... IS NOT NULL` —
// empty-string rows would otherwise fall into the index and bloat it.
func nullableText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// newID generates a 16-byte hex ID with the given prefix. Same shape as
// the SQLite adapter's IDs so adapter-agnostic test fixtures look the
// same regardless of backend.
func newID(prefix string) string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing is unrecoverable — panic so tests
		// surface the issue instead of inserting predictable IDs.
		panic("crypto/rand: " + err.Error())
	}
	return prefix + hex.EncodeToString(b[:])
}

// InterruptDeleteAllByUser removes every interrupt raised for a user. See the
// Store interface for why this deletes rather than anonymizes; see the sqlite
// twin for why the tenant predicate is a subquery rather than a JOIN.
func (s *Store) InterruptDeleteAllByUser(ctx context.Context, userID, tenantID string) (int, error) {
	q := `DELETE FROM interrupts WHERE user_id = $1`
	args := []any{userID}
	if tenantID != "" {
		q += ` AND run_id IN (SELECT id FROM runs WHERE tenant_id = $2)`
		args = append(args, tenantID)
	}
	tag, err := s.pool.Exec(ctx, q, args...)
	if err != nil {
		return 0, fmt.Errorf("interrupts: delete by user: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// ListTenants enumerates tenants with derived activity counts. See the Store
// interface for why there is no tenants table and why this is admin-only; see the
// sqlite twin for the COUNT(DISTINCT …) shape.
func (s *Store) ListTenants(ctx context.Context) ([]store.TenantSummary, error) {
	// A run with no tenant (open mode, the shared tenant) stores NULL, so it is
	// folded into "".
	const q = `
		SELECT
			COALESCE(tenant_id, '') AS tenant,
			COUNT(DISTINCT CASE WHEN user_id IS NOT NULL AND user_id <> '' THEN user_id END) AS user_count,
			COUNT(CASE WHEN status = 'running' THEN 1 END) AS running_count,
			COUNT(*) AS total_count,
			MAX(started_at) AS last_started_at
		FROM runs
		GROUP BY COALESCE(tenant_id, '')
		ORDER BY last_started_at DESC NULLS LAST
		LIMIT 500`
	rows, err := s.pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("list tenants: %w", err)
	}
	defer rows.Close()
	out := []store.TenantSummary{}
	for rows.Next() {
		var t store.TenantSummary
		var last *time.Time
		if err := rows.Scan(&t.TenantID, &t.UserCount, &t.RunningCount, &t.TotalCount, &last); err != nil {
			return nil, fmt.Errorf("list tenants scan: %w", err)
		}
		if last != nil {
			t.LastStartedAt = *last
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// pgPlaceholders is "$start, $start+1, …" for n arguments.
func pgPlaceholders(start, n int) string {
	parts := make([]string, n)
	for k := range parts {
		parts[k] = "$" + strconv.Itoa(start+k)
	}
	return strings.Join(parts, ", ")
}

// nullTime is t, or NULL for the zero time.
func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// WithholdRunUserScope implements store.Store.
func (s *Store) WithholdRunUserScope(ctx context.Context, runID string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE runs SET credentials_no_user_scope = TRUE WHERE id = $1`, runID)
	if err != nil {
		return fmt.Errorf("withhold run user scope: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return &store.ErrNotFound{Kind: "run", ID: runID}
	}
	return nil
}
