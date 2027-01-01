// Package retention runs the periodic RFC BM data-retention sweeper alongside
// the HTTP server. Without it, retired substrate def versions
// (agent/skill/team/hook/mcp_server/schedule/a2a_server_card/a2a_agent/
// webhook/memory_backend) accumulate forever — a self-evolving fleet forks and retires
// versions continuously, so the *_defs tables grow unbounded even though a
// retired-and-old version is only ever read for lineage history.
//
// The sweeper is store-agnostic: it lists purgeable versions per def-type via
// store.ListPurgeableRetiredDefVersions and deletes them via
// store.DeleteDefVersions. The store owns the SQL (the retired / non-active /
// keep-last-N exclusions + the hardcoded table allowlist).
//
// Unlike the RFC AV usage rollup (a lossless compaction), this DELETES data, so
// it is OPT-IN and defaults OFF: an "off" DefsMode is a no-op. When
// DefsMode=export+prune each version is written to ExportDir as JSON BEFORE it
// is deleted (export-then-delete: a failed export never deletes the row), so the
// retired history survives outside the database.
//
// RFC BM Phase 2 adds a second, independent family: aged CHAT sessions (a
// session whose runs are all terminal + old, plus its runs + events), gated by
// ChatsMode with the same off / prune / export+prune semantics and the same
// export-then-delete guarantee. Pinned sessions are always exempt. This subsumes
// the RFC AV Phase 2b2 aged-session archiver in internal/usage — cmd/loomcycle
// disables that one whenever this chats sub-sweep is active so a session is never
// deleted by two sweepers at once.
//
// The chats family runs on TWO cutoffs, split by the session's authoring agent:
// an agent declared `internal:` (the runtime's own maintenance plumbing) ages
// out at ChatsInternalMaxAge and is deleted outright, everything else at
// ChatsMaxAge with the export step intact. The split exists because a subsystem
// generates its own chats at a rate no user does — one consolidation pass spawns
// 13-18 extractor sessions, forever — and those transcripts are worth days, not
// months. Declaring no internal agent leaves the sweep exactly as it was.
package retention

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/auditchain"
	"github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// SQLMemory is the minimal internal/sqlmem.Manager surface the RFC BM Phase 3
// memory-reclamation sweep needs. Defined as an interface so tests can inject a
// fake and so a nil Manager (SQL Memory disabled) cleanly disables only the
// SQL-Memory facet of reclamation (base memory + dirents still reclaim).
// *sqlmem.Manager satisfies it.
// ChunkPruner prunes retired entity-tier content in ONE scope. Implemented by the
// Document tool, which owns the chunk cascade.
//
// An interface rather than a direct dependency so this package does not import the
// builtin tools — and, more usefully, so the cascade stays in exactly one place. A
// prune that reimplemented the delete here would drift from delete_chunk, and the
// drift would surface as orphaned edges or a body left in the Memory plane, which
// nothing reads and nothing reports.
//
// nil disables the family, so a deployment that wires no Document tool is unaffected.
type ChunkPruner interface {
	PruneRetiredChunks(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, cutoff int64, dryRun bool) (int, error)
	// PruneScopeChunks removes EVERY chunk in one scope, bodies included. The
	// whole-scope reclaim needs it because dropping a SQL-Memory scope destroys the
	// chunk ids that are the only route to the bodies in the k/v plane.
	PruneScopeChunks(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, dryRun bool) (int, error)
	// PruneEmptyDossiers removes subject documents with no facts and nothing
	// pointing at them. It returns HOW MANY and an opaque, JSON-marshalable record
	// of them.
	//
	// The record is `any` deliberately: this package writes it out and never reads
	// it, and typing it would mean importing the Document tool into the retention
	// subsystem — which is the dependency the local ChunkPruner and SQLMemory
	// interfaces exist to avoid.
	PruneEmptyDossiers(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, cutoff int64, dryRun bool) (int, any, error)
}

type SQLMemory interface {
	// ListScopes enumerates every DURABLE (agent/user) scope. Used to gate
	// export+drop on a scope that actually EXISTS (ExportScope would otherwise
	// provision an empty scope for an agent that never used SQL Memory).
	ListScopes(ctx context.Context) ([]sqlmem.ScopeKey, error)
	// ListTenantScopes is ListScopes for one tenant.
	ListTenantScopes(ctx context.Context, tenant string) ([]sqlmem.ScopeKey, error)
	// PlaneExists reports whether the scope has the plane Exec writes to. Exec
	// creates a missing one, so a pass asks here first.
	PlaneExists(ctx context.Context, key sqlmem.ScopeKey) (bool, error)
	// ExportScope returns a logical dump of one scope (export-then-delete).
	ExportScope(ctx context.Context, key sqlmem.ScopeKey) (*sqlmem.ScopeDump, error)
	// DropScope drops one durable scope. removed reports whether it existed.
	DropScope(ctx context.Context, key sqlmem.ScopeKey) (bool, error)
	// Exec runs one statement in a scope. Used by the archival span snapshot to
	// fill a fact's empty source_quote before its source session is deleted —
	// the one write this sweeper makes rather than a delete, and the reason it
	// is a write at all is that the alternative is losing the evidence.
	Exec(ctx context.Context, key sqlmem.ScopeKey, statement string, args []any, quotaOverride int) (*sqlmem.ExecResult, error)
}

// InternalChatsMaxAge is the age at which the server deletes the chats of the
// runtime's own maintenance agents. Three days: long enough to debug a
// consolidation pass, short enough that the runtime's bookkeeping does not
// outlive the conversations it was about.
const InternalChatsMaxAge = 3 * 24 * time.Hour

// DefaultMaxPassDuration is Config.MaxPassDuration when unset.
const DefaultMaxPassDuration = 10 * time.Minute

// Config carries the sweeper's tuning knobs. Zero/missing values fall back to
// the defaults documented per-field.
type Config struct {
	// Interval is how often the sweeper wakes up. Default 1h. The work is cheap
	// and idempotent, so the exact cadence isn't load-bearing.
	Interval time.Duration

	// DefsMode is one of "off" (default / ""), "prune" (delete purgeable retired
	// versions), or "export+prune" (write each to ExportDir as JSON, then
	// delete). Unknown → treated as off. Destructive modes are opt-in.
	DefsMode string

	// DefsMaxAge is the age cutoff: only versions created before Now()-DefsMaxAge
	// are eligible. Zero = no minimum age (every retired non-active version past
	// keep-last-N qualifies).
	DefsMaxAge time.Duration

	// DefsKeepLastN keeps the N most-recent qualifying (retired, old, non-active)
	// versions per (tenant, name) as lineage history; the rest are purged. 0
	// keeps none (purge every qualifying version). The operator-facing default
	// (5) is applied by the config layer — New only guards a negative value to 0,
	// so an explicit 0 stays meaningful.
	DefsKeepLastN int

	// ChatsMode is the RFC BM Phase 2 aged-chat archiver mode: "off"
	// (default / ""), "prune" (cascade-delete aged sessions + their runs +
	// events), or "export+prune" (write each session bundle to ExportDir as JSON,
	// then delete). Unknown → off. Independent of DefsMode — a deployment can
	// purge defs, chats, both, or neither. This subsumes the RFC AV Phase 2b2
	// usage-sweeper aged-session archiver (main.go disables that one when this is
	// on so the two never double-run). A PINNED session is always exempt (the
	// store's PrunableAgedSessions excludes it).
	ChatsMode string

	// ChatsMaxAge is the age cutoff for the chats archiver: only sessions whose
	// most-recent completed_at is before Now()-ChatsMaxAge are eligible. Zero = no
	// minimum age (every all-terminal, non-pinned session qualifies).
	ChatsMaxAge time.Duration
	// MaxPassDuration is how long one pass goes on deleting aged chats, batch
	// after batch, before the rest waits for the next pass. Default 10 minutes.
	MaxPassDuration time.Duration

	// ChatsInternalMaxAge is the SEPARATE, shorter age cutoff applied to chats
	// authored by an InternalAgents name. ZERO means INHERIT ChatsMaxAge (New
	// resolves it), NOT "delete immediately".
	//
	// Internal chats are DELETED OUTRIGHT, never exported, even under
	// export+prune: a consolidation pass produces ~15 of them and their only
	// value is short-term debugging, so archiving every one is volume for
	// content nobody reads twice. Pinning still exempts a chat from both arms —
	// that is the escape hatch for an internal chat an operator is still
	// reading.
	ChatsInternalMaxAge time.Duration

	// InternalAgents names the agents the operator declared `internal:` —
	// loomcycle's own maintenance plumbing, whose sessions are bookkeeping
	// rather than conversation. The chats sweep splits on this set: these names
	// age out at ChatsInternalMaxAge, everything else at ChatsMaxAge.
	//
	// EMPTY disables the split entirely (no internal arm, and an empty exclusion
	// on the normal arm is a no-op) — so a deployment that declares no internal
	// agent behaves exactly as it did before this existed.
	//
	// Resolved from STATIC config by the composition root
	// (config.InternalAgentNames), which is the same resolution the consolidator
	// and History use, and carries the same documented gap: an internal agent
	// authored purely at runtime carries the marker but is not in the static
	// set, so its chats age out on the normal schedule until the operator also
	// declares the name in a config layer.
	InternalAgents []string

	// MemContentMode is the RFC BL P4d class-aware memory-CONTENT mode: "off"
	// (default / ""), "prune", or "export+prune". Unknown → off. Independent of
	// every other family.
	//
	// Distinct from MemMode, and the distinction matters: MemMode reclaims a
	// fully-RETIRED AGENT's whole scope, whereas this prunes retired CONTENT inside
	// scopes that are very much alive. Supersede-not-delete is what makes it
	// necessary — a corrected fact is kept so that questions about an earlier moment
	// still have an answer, which means retired rows accumulate forever unless
	// something reaps them.
	//
	// `evidential` content is EXEMPT regardless of age. Derived material can be
	// re-derived; evidential material IS what everything else was derived from, so
	// ageing it out loses the source. Mirrors the pinned-session exemption.
	MemContentMode string

	// MemContentMaxAge is the age cutoff: content retired before
	// Now()-MemContentMaxAge is eligible. Zero = no minimum age, which for this
	// family means "prune everything already retired" — deliberately allowed, since
	// a deployment that never wants history is entitled to say so, but it is not the
	// default because the default is off.
	MemContentMaxAge time.Duration

	// ChunkPruner prunes retired entity-tier content, one scope at a time. nil
	// disables the mem_content family. Wired at the composition root from the
	// Document tool, which owns the chunk cascade.
	ChunkPruner ChunkPruner

	// EmptyDossierMode sweeps subject documents left with no facts and nothing
	// pointing at them: "off" (default / ""), "prune", or "export+prune". Unknown →
	// off. Independent of every other family.
	//
	// OFF BY DEFAULT, AND THAT IS THE DECISION RATHER THAN THE DEFAULT-FOR-SAFETY
	// HABIT. An empty dossier is information — it records that the entity was once
	// known — and it most often becomes empty as a SIDE EFFECT OF SOMEONE ELSE'S
	// ERASURE: user B erases their scope, and an entity user A could previously see
	// stops existing. Sweeping that automatically is a retention subsystem quietly
	// dropping what it holds, which is the posture this whole family argues against.
	// An operator who wants a clean entity directory can say so.
	EmptyDossierMode string

	// EmptyDossierMaxAge is the age cutoff, read against the document's updated_at:
	// only a dossier untouched for longer is eligible. Zero = no minimum age.
	//
	// It exists because "empty" is a state a dossier can pass THROUGH. A subject
	// whose first fact is mid-consolidation, or whose facts were just erased ahead
	// of a re-derivation, is momentarily empty and not abandoned; without an age
	// gate a sweep landing in that window deletes a record that was about to be
	// filled.
	EmptyDossierMaxAge time.Duration

	// MemMode is the RFC BM Phase 3 memory-reclamation mode: "off" (default / ""),
	// "prune" (reclaim a fully-retired agent's per-scope data), or "export+prune"
	// (dump each facet to ExportDir as JSON, then reclaim). Unknown → off.
	// Independent of DefsMode/ChatsMode. Reclaims THREE facets of a fully-retired
	// (LiveVersionCount==0) + old agent: its SQL-Memory scope (SQL tables +
	// document structure) and its dirents (Path names) — both tenant-qualified, so
	// dropped per (tenant, name) — plus its base-memory k/v (chunk bodies +
	// learned facts), which is keyed by the BARE agent name under scope=agent
	// (RFC BL partitioned it by tenant_id, so one name can span several tenant
	// partitions). Base memory is dropped only when the name is retired in EVERY
	// tenant (globally dead), then reclaimed across all of its tenant partitions —
	// the globally-dead gate is preserved so a live same-named agent in another
	// tenant is never affected.
	MemMode string

	// MemMaxAge is the age cutoff for reclamation: an agent whose latest def
	// version was updated before Now()-MemMaxAge is eligible. Zero = no minimum age
	// (every fully-retired agent qualifies). Uses AgentDefNameSummary.LastUpdated.
	MemMaxAge time.Duration

	// SQLMem is the SQL Memory manager (nil when SQL Memory is disabled). When nil
	// the mem sweep still reclaims base memory + dirents; only the SQL-Memory scope
	// drop is skipped. Interface-typed for testability.
	SQLMem SQLMemory

	// AuditMaxAge is how long the store-backed audit stream keeps its rows
	// (RFC FZ Part E, LOOMCYCLE_AUDIT_RETENTION_DAYS). Older rows are pruned
	// per tenant chain behind an anchor signed with AuditKeys, so what is
	// left still verifies; a chain that does not verify is not pruned (its
	// rows, and the break, stay). Zero, or nil AuditKeys, keeps every row.
	// Independent of every other family: it is its own knob, and deleting
	// audit rows never rides on a chats or defs setting.
	AuditMaxAge time.Duration
	AuditKeys   *auditchain.ChainKeys

	// ExportDir is the directory export+prune writes JSON into: def versions under
	// <ExportDir>/<day>/<def-type>/, chat sessions under <ExportDir>/chats/<day>/.
	// Required for export+prune (defs OR chats); if empty, the corresponding
	// export+prune purge is DISABLED (never delete something we were asked to
	// export but can't).
	ExportDir string

	// DryRun, when true, lists + (in export+prune) exports but NEVER deletes —
	// it only counts what WOULD be purged. Lets an operator preview impact.
	DryRun bool

	// Logger is the structured logger for sweep results. Defaults to
	// slog.Default().
	Logger *slog.Logger

	// AdvisoryLock is the singleton-sweeper gate. When set, each tick acquires
	// the lock before sweeping — only one replica per cluster runs the purge per
	// tick. Nil = single-replica mode. Interface-typed so this package stays free
	// of an internal/coord import.
	AdvisoryLock AdvisoryLocker

	// AdvisoryLockKey is the lock-key int64 (typically
	// coord.LockKeyRetentionSweeper). Only consulted when AdvisoryLock is non-nil.
	AdvisoryLockKey int64

	// Now is the clock sweepOnce reads to compute the age cutoff
	// (cutoff = Now() - DefsMaxAge). Nil defaults to time.Now. Injectable so
	// tests can pin the cutoff deterministically.
	Now func() time.Time
}

// AdvisoryLocker is the minimum surface the sweeper needs from
// internal/coord.AdvisoryLock. Defined here so internal/retention stays free of
// the internal/coord import. *coord.AdvisoryLock satisfies it implicitly.
type AdvisoryLocker interface {
	TryRun(ctx context.Context, lockKey int64, fn func(ctx context.Context) error) (bool, error)
}

const (
	defaultInterval = 1 * time.Hour
	purgeBatch      = 500     // versions purged per def-type per tick
	exportPageSize  = 500     // interrupts read at a time for a chat export
	chatsPruneBatch = 500     // aged chat sessions listed at a time
	memReclaimBatch = 500     // retired-agent reclamations per pass per tick
	memExportKeyCap = 1000000 // max base-memory keys exported per agent (safety cap)
	reportListCap   = 10000   // DryRunCounts saturates each count at this cap
)

// Result is one sweep's per-def-type + total purge count (deleted, or — under
// DryRun — would-be-deleted), plus the aged-chat-session count.
type Result struct {
	PerType map[string]int
	Total   int
	// Chats is the number of aged chat sessions deleted (or, under DryRun,
	// would-be-deleted) this sweep. Counted separately from the def totals above:
	// a session is not a def version.
	Chats int
	// ChatsInternal is the number of INTERNAL-agent chat sessions deleted (or,
	// under DryRun, would-be) this sweep. Counted apart from Chats so an operator
	// can see the runtime's own maintenance churn distinctly from real chat
	// retention — the two run on different cutoffs, and one number hiding ~15
	// extractor sessions per consolidation pass inside a chat count would make
	// both unreadable.
	ChatsInternal int
	// MemContent is the number of retired entity-tier chunks pruned (or, under
	// DryRun, that would be) this sweep. Counted apart from Mem because the two
	// measure different things: Mem counts whole scopes reclaimed from dead agents,
	// this counts rows removed from live ones.
	MemContent int
	// EmptyDossiers is the number of empty subject documents removed (or, under
	// DryRun, that would be) this sweep. Its own number for the same reason
	// MemContent has one: this removes a whole entity record from a LIVE scope,
	// where MemContent removes retired rows and Mem removes a dead agent's scope.
	// Folding it into either would hide the one family that deletes the last trace
	// of an entity.
	EmptyDossiers int
	// Audit is the number of audit rows pruned behind a signed anchor this
	// sweep. Counted under DryRun as zero: the prune is a single store
	// transaction with no listing step to report from.
	Audit int
	// AuditRefused is the number of audit chains left unpruned because they
	// do not verify.
	AuditRefused int
	// Mem is the number of retired-agent reclamation UNITS this sweep (or, under
	// DryRun, would-be). A unit is one (tenant, name) whose SQL-Memory scope
	// and/or dirents were dropped, PLUS one per name whose globally-dead base
	// memory was dropped — so a single agent that has both a tenant scope and
	// globally-dead base memory counts as two units. It is an activity gauge, not
	// an agent count.
	Mem int
}

// Sweeper periodically exports + purges retired-and-old substrate def versions.
// Construct via New, then call Run(ctx) on a goroutine that owns the lifecycle.
type Sweeper struct {
	store               store.Store
	interval            time.Duration
	defsMode            string
	defsMaxAge          time.Duration
	defsKeepLastN       int
	chatsMode           string
	chatsMaxAge         time.Duration
	chatsInternalMaxAge time.Duration
	chatsBatch          int
	maxPass             time.Duration
	internalAgents      []string
	memMode             string
	memMaxAge           time.Duration
	memContentMode      string
	memContentMaxAge    time.Duration
	emptyDossierMode    string
	emptyDossierMaxAge  time.Duration
	chunkPruner         ChunkPruner
	sqlMem              SQLMemory
	exportDir           string
	dryRun              bool
	logger              *slog.Logger
	lock                AdvisoryLocker
	lockKey             int64
	now                 func() time.Time
	auditMaxAge         time.Duration
	auditKeys           *auditchain.ChainKeys
}

// New constructs a Sweeper. A nil store means "no persistence" — Run is then a
// no-op.
func New(st store.Store, cfg Config) *Sweeper {
	if cfg.Interval <= 0 {
		cfg.Interval = defaultInterval
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MaxPassDuration <= 0 {
		cfg.MaxPassDuration = DefaultMaxPassDuration
	}
	mode := cfg.DefsMode
	if mode == "" {
		mode = "off"
	}
	chatsMode := cfg.ChatsMode
	if chatsMode == "" {
		chatsMode = "off"
	}
	memMode := cfg.MemMode
	if memMode == "" {
		memMode = "off"
	}
	// Resolve the internal-chat age ONCE, here, so the sweep and the read-only
	// report can't disagree about what 0 meant. 0 = inherit the global chat age
	// (an operator opting out of the split), never "delete immediately".
	chatsInternalMaxAge := cfg.ChatsInternalMaxAge
	if chatsInternalMaxAge == 0 {
		chatsInternalMaxAge = cfg.ChatsMaxAge
	}
	keep := cfg.DefsKeepLastN
	if keep < 0 {
		// Guard a negative value only. 0 is a valid explicit choice (purge all
		// retired non-active versions); the default of 5 lives in the config layer.
		keep = 0
	}
	return &Sweeper{
		store:               st,
		interval:            cfg.Interval,
		defsMode:            mode,
		defsMaxAge:          cfg.DefsMaxAge,
		defsKeepLastN:       keep,
		chatsMode:           chatsMode,
		chatsMaxAge:         cfg.ChatsMaxAge,
		chatsInternalMaxAge: chatsInternalMaxAge,
		chatsBatch:          chatsPruneBatch,
		maxPass:             cfg.MaxPassDuration,
		internalAgents:      cfg.InternalAgents,
		memMode:             memMode,
		memContentMode:      cfg.MemContentMode,
		memContentMaxAge:    cfg.MemContentMaxAge,
		emptyDossierMode:    cfg.EmptyDossierMode,
		emptyDossierMaxAge:  cfg.EmptyDossierMaxAge,
		chunkPruner:         cfg.ChunkPruner,
		memMaxAge:           cfg.MemMaxAge,
		sqlMem:              cfg.SQLMem,
		exportDir:           cfg.ExportDir,
		dryRun:              cfg.DryRun,
		logger:              cfg.Logger,
		lock:                cfg.AdvisoryLock,
		lockKey:             cfg.AdvisoryLockKey,
		now:                 cfg.Now,
		auditMaxAge:         cfg.AuditMaxAge,
		auditKeys:           cfg.AuditKeys,
	}
}

// auditPruneEnabled reports whether the audit family runs: an age and a key
// to sign the anchor with. Never under DryRun — the prune has no preview.
func (s *Sweeper) auditPruneEnabled() bool {
	return s.auditMaxAge > 0 && s.auditKeys != nil && !s.dryRun
}

// auditChainBudget bounds one chain's prune per tick. Each chain gets its
// own, so a long chain (the operator chain grows with every failed sign-in)
// cannot use up the time of the chains after it; a prune that runs out of
// time resumes from its anchor on the next tick.
const auditChainBudget = time.Minute

// sweepAuditOnce prunes every chain's rows older than the cutoff. A chain
// whose rows to prune (or anchor) do not verify is refused — pruning it
// would re-sign an anchor over tampered rows — logged at error and counted;
// a failure on one chain never stops the rest.
func (s *Sweeper) sweepAuditOnce(parent context.Context) (pruned, refused int, err error) {
	ctx, cancel := context.WithTimeout(parent, auditChainBudget)
	tenants, err := s.store.AuditTenants(ctx)
	cancel()
	if err != nil {
		return 0, 0, err
	}
	cutoff := s.now().Add(-s.auditMaxAge)
	for _, tenant := range tenants {
		if parent.Err() != nil {
			break
		}
		ctx, cancel := context.WithTimeout(parent, auditChainBudget)
		n, err := auditchain.Prune(ctx, s.store, *s.auditKeys, tenant, cutoff)
		cancel()
		pruned += n
		switch {
		case errors.Is(err, auditchain.ErrChainBroken):
			refused++
			s.logger.Error("retention: an audit chain does not verify; it is not pruned", "tenant", tenant, "err", err)
		case err != nil:
			s.logger.Warn("retention: audit prune failed", "tenant", tenant, "err", err)
		}
	}
	return pruned, refused, nil
}

// defsPurgeEnabled reports whether the destructive def purge should run:
// "prune" always, "export+prune" only with a configured ExportDir (never delete
// a version we were asked to export but can't). "off"/unknown → false.
func (s *Sweeper) defsPurgeEnabled() bool {
	switch s.defsMode {
	case "prune":
		return true
	case "export+prune":
		return s.exportDir != ""
	}
	return false
}

// chatsPruneEnabled mirrors defsPurgeEnabled for the aged-chat archiver:
// "prune" always, "export+prune" only with a configured ExportDir (never delete
// a session we were asked to export but can't). "off"/unknown → false.
func (s *Sweeper) chatsPruneEnabled() bool {
	switch s.chatsMode {
	case "prune":
		return true
	case "export+prune":
		return s.exportDir != ""
	}
	return false
}

// memReclaimEnabled mirrors defsPurgeEnabled for the RFC BM Phase 3
// memory-reclamation sweep: "prune" always, "export+prune" only with a
// configured ExportDir. "off"/unknown → false. Independent of SQLMem being set —
// base memory + dirents reclaim even with SQL Memory disabled.
// memContentEnabled reports whether the class-aware content prune runs. A nil
// pruner disables it regardless of mode: a deployment with no Document tool has no
// entity content to prune, and reporting "enabled" while doing nothing would be
// worse than reporting off.
func (s *Sweeper) memContentEnabled() bool {
	if s.chunkPruner == nil || s.sqlMem == nil {
		return false
	}
	switch s.memContentMode {
	case "prune":
		return true
	case "export+prune":
		// No export arm: the retired chunks a prune removes are reachable through
		// the document's own export_md until the moment they are deleted, so an
		// operator wanting a copy exports the document. The config load refuses
		// this mode for this family (it reads as "a copy is kept"); a Config
		// built directly still gets the prune it always got.
		return true
	}
	return false
}

// sweepMemContentOnce prunes retired entity-tier chunks across every durable scope.
//
// Walks scopes rather than agents: retired content lives in whatever scope wrote it,
// including tenant scopes shared by many agents, so an agent-keyed walk would miss
// exactly the shared graph the entity tier exists for.
func (s *Sweeper) sweepMemContentOnce(parent context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()

	scopes, err := s.sqlMem.ListScopes(ctx)
	if err != nil {
		return 0, err
	}
	cutoff := s.now().Add(-s.memContentMaxAge).UnixNano()

	total := 0
	for _, key := range scopes {
		// The memory scope for chunk BODIES follows the SQL scope name. A scope value
		// this maps no case for (today: `run`, which is ephemeral and dropped whole at
		// run end) is skipped rather than guessed at — pruning bodies out of the wrong
		// partition would delete another scope's text.
		mscope, ok := memScopeFor(key.Scope)
		if !ok {
			continue
		}
		n, perr := s.chunkPruner.PruneRetiredChunks(ctx, key, mscope, cutoff, s.dryRun)
		if perr != nil {
			// One bad scope must not abort the sweep: the others are independent, and a
			// scope whose prune failed is retried next interval.
			s.logger.Error("retention: mem_content: scope prune failed", "tenant", key.Tenant, "scope", key.Scope, "scope_id", key.ScopeID, "err", perr)
			continue
		}
		total += n
	}
	return total, nil
}

// emptyDossierEnabled reports whether the empty-dossier sweep runs. Same shape as
// memContentEnabled: a nil pruner or absent SQL Memory disables it, and
// export+prune without an export directory is off rather than a silent prune.
func (s *Sweeper) emptyDossierEnabled() bool {
	if s.chunkPruner == nil || s.sqlMem == nil {
		return false
	}
	switch s.emptyDossierMode {
	case "prune":
		return true
	case "export+prune":
		return s.exportDir != ""
	}
	return false
}

// sweepEmptyDossiersOnce removes subject documents left with no facts and nothing
// pointing at them, across every durable scope.
//
// Walks scopes, like the content prune and for the same reason: a dossier lives in
// whatever scope holds it, including a tenant scope shared by many agents, and an
// agent-keyed walk would miss exactly the shared entity graph this is about.
func (s *Sweeper) sweepEmptyDossiersOnce(parent context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()

	scopes, err := s.sqlMem.ListScopes(ctx)
	if err != nil {
		return 0, err
	}
	cutoff := s.now().Add(-s.emptyDossierMaxAge).UnixNano()

	total := 0
	for _, key := range scopes {
		mscope, ok := memScopeFor(key.Scope)
		if !ok {
			continue
		}
		// EXPORT FIRST, and from a DRY RUN of the same query — the record has to be on
		// disk before the rows go, and there is no second chance to read a document
		// that has been deleted. A failed export skips the scope rather than pruning
		// it: never delete what we were asked to preserve and could not.
		if s.emptyDossierMode == "export+prune" && !s.dryRun {
			n, record, perr := s.chunkPruner.PruneEmptyDossiers(ctx, key, mscope, cutoff, true)
			if perr != nil {
				s.logger.Warn("retention: empty_dossier: list", "tenant", key.Tenant, "scope", key.Scope, "scope_id", key.ScopeID, "err", perr)
				continue
			}
			if n > 0 {
				if werr := s.writeMemExport("empty-dossiers", key.Tenant, key.Scope+"__"+key.ScopeID, record); werr != nil {
					s.logger.Error("retention: empty_dossier: export failed, skipping", "tenant", key.Tenant, "scope", key.Scope, "scope_id", key.ScopeID, "err", werr)
					continue
				}
			}
		}
		n, _, perr := s.chunkPruner.PruneEmptyDossiers(ctx, key, mscope, cutoff, s.dryRun)
		if perr != nil {
			// One bad scope must not abort the sweep; it is retried next interval.
			s.logger.Error("retention: empty_dossier: scope prune failed", "tenant", key.Tenant, "scope", key.Scope, "scope_id", key.ScopeID, "err", perr)
			continue
		}
		total += n
	}
	return total, nil
}

// memScopeFor maps a SQL Memory scope name to the k/v Memory scope that holds its
// chunk bodies. Reports ok=false for a scope with no body partition.
func memScopeFor(sqlScope string) (store.MemoryScope, bool) {
	switch sqlScope {
	case "agent":
		return store.MemoryScopeAgent, true
	case "user":
		return store.MemoryScopeUser, true
	case "tenant":
		return store.MemoryScopeTenant, true
	}
	return "", false
}

func (s *Sweeper) memReclaimEnabled() bool {
	switch s.memMode {
	case "prune":
		return true
	case "export+prune":
		return s.exportDir != ""
	}
	return false
}

// Run drives the sweep loop until ctx is done. The first tick fires after
// Interval (not immediately) so a fresh process doesn't purge the moment it
// boots. Blocks — caller starts it on a goroutine.
func (s *Sweeper) Run(ctx context.Context) {
	if s.store == nil {
		return
	}
	s.logger.Info("retention: sweeper starting",
		"interval", s.interval, "defs_mode", s.defsMode, "defs_max_age", s.defsMaxAge, "keep_last_n", s.defsKeepLastN,
		"chats_mode", s.chatsMode, "chats_max_age", s.chatsMaxAge, "chats_internal_max_age", s.chatsInternalMaxAge,
		"internal_agents", len(s.internalAgents), "mem_mode", s.memMode, "mem_max_age", s.memMaxAge,
		"sqlmem", s.sqlMem != nil, "audit_max_age", s.auditMaxAge, "dry_run", s.dryRun)
	if s.defsMode == "export+prune" && s.exportDir == "" {
		s.logger.Warn("retention: defs purge DISABLED — mode=export+prune requires retention.export_dir")
	}
	if s.chatsMode == "export+prune" && s.exportDir == "" {
		s.logger.Warn("retention: chats purge DISABLED — mode=export+prune requires retention.export_dir")
	}
	if s.memMode == "export+prune" && s.exportDir == "" {
		s.logger.Warn("retention: mem reclaim DISABLED — mode=export+prune requires retention.export_dir")
	}
	t := time.NewTicker(s.interval)
	defer t.Stop()

	// Suppress the no-op log after the first tick until a non-zero sweep or every
	// Nth tick (roughly daily at the default 1h interval) — enough to confirm the
	// goroutine is alive without flooding the log.
	const noOpHeartbeatEvery = 24
	noOpStreak := 0

	for {
		select {
		case <-ctx.Done():
			s.logger.Info("retention: sweeper stopping (ctx done)")
			return
		case <-t.C:
			var (
				res Result
				err error
			)
			doWork := func(ctx context.Context) {
				res, err = s.sweepOnce(ctx)
			}
			if s.lock != nil {
				acquired, lockErr := s.lock.TryRun(ctx, s.lockKey, func(ctx context.Context) error {
					// Return nil so TryRun's err signals ONLY infra failures, kept
					// distinct from the per-sweep failure log below.
					doWork(ctx)
					return nil
				})
				if lockErr != nil {
					s.logger.Warn("retention: advisory lock infra error", "err", lockErr)
					continue
				}
				if !acquired {
					// Another replica is running this tick — silent.
					continue
				}
			} else {
				doWork(ctx)
			}
			if err != nil {
				s.logger.Error("retention: sweep failed", "err", err)
			} else if res.Total > 0 || res.Chats > 0 || res.ChatsInternal > 0 || res.Mem > 0 || res.Audit > 0 {
				msgPrefix := "retention: purged"
				if s.dryRun {
					msgPrefix = "retention: would purge"
				}
				if res.Total > 0 {
					s.logger.Info(msgPrefix+" retired def versions", "rows", res.Total, "def_types", len(res.PerType), "mode", s.defsMode)
				}
				if res.Chats > 0 {
					s.logger.Info(msgPrefix+" aged chat sessions", "sessions", res.Chats, "mode", s.chatsMode)
				}
				if res.ChatsInternal > 0 {
					// Reported apart from the chat count above: this is the runtime's
					// own maintenance churn on its own cutoff, and folding ~15
					// extractor sessions per consolidation pass into the chat number
					// would make both unreadable.
					s.logger.Info(msgPrefix+" internal chat sessions (delete-only)", "sessions", res.ChatsInternal, "max_age", s.chatsInternalMaxAge)
				}
				if res.Mem > 0 {
					s.logger.Info(msgPrefix+" retired-agent memory reclamation units", "units", res.Mem, "mode", s.memMode)
				}
				if res.Audit > 0 {
					s.logger.Info("retention: pruned audit rows behind a signed anchor", "rows", res.Audit, "max_age", s.auditMaxAge)
				}
				noOpStreak = 0
			} else {
				if noOpStreak == 0 || noOpStreak%noOpHeartbeatEvery == 0 {
					s.logger.Info("retention: sweep tick — 0 purgeable def versions / chat sessions / agent memory", "streak", noOpStreak)
				}
				noOpStreak++
			}
		}
	}
}

// sweepOnce runs one pass. The MEM reclaim runs FIRST, before the def-version
// purge: the mem sweep identifies a fully-retired agent via AgentDefListNames, so
// it must run while the agent's def rows still exist — otherwise a same-tick defs
// purge with keep_last_n=0 could remove the agent's last version and orphan its
// SQL-Memory scope + base memory + dirents (nothing left to key the reclaim off).
// Chats is independent of both. Exposed as a method so tests can drive it without
// a real Ticker. A no-op when all three are disabled. Each sub-sweep carries its
// own derived deadline and logs+skips its own failures so none blocks the others.
// Returns nil error even on a per-sub-sweep fault (all are logged); the error
// slot is reserved for a future fatal condition.
func (s *Sweeper) sweepOnce(parent context.Context) (Result, error) {
	res := Result{PerType: map[string]int{}}
	if s.memReclaimEnabled() {
		n, err := s.sweepMemOnce(parent)
		if err != nil {
			s.logger.Warn("retention: mem sweep failed", "err", err)
		}
		res.Mem += n
	}
	if s.memContentEnabled() {
		n, err := s.sweepMemContentOnce(parent)
		if err != nil {
			s.logger.Warn("retention: mem_content sweep", "err", err)
		}
		res.MemContent += n
	}
	if s.emptyDossierEnabled() {
		n, err := s.sweepEmptyDossiersOnce(parent)
		if err != nil {
			s.logger.Warn("retention: empty_dossier sweep", "err", err)
		}
		res.EmptyDossiers += n
	}
	if s.defsPurgeEnabled() {
		s.sweepDefsOnce(parent, &res)
	}
	if s.auditPruneEnabled() {
		n, refused, err := s.sweepAuditOnce(parent)
		if err != nil {
			s.logger.Warn("retention: audit sweep failed", "err", err)
		}
		res.Audit += n
		res.AuditRefused += refused
	}
	if s.chatsPruneEnabled() {
		n, internal, err := s.sweepChatsOnce(parent)
		if err != nil {
			s.logger.Warn("retention: chats sweep failed", "err", err)
		}
		res.Chats += n
		res.ChatsInternal += internal
	}
	return res, nil
}

// sweepDefsOnce purges one batch of retired-and-old def versions per def-type,
// accumulating into res. The batch shares one 2-minute deadline; per-type
// failures are logged and skipped so one bad type never blocks the others.
func (s *Sweeper) sweepDefsOnce(parent context.Context, res *Result) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	cutoff := s.now().Add(-s.defsMaxAge)
	for _, defType := range store.RetentionDefTypes {
		if ctx.Err() != nil {
			break
		}
		refs, err := s.store.ListPurgeableRetiredDefVersions(ctx, defType, cutoff, s.defsKeepLastN, purgeBatch)
		if err != nil {
			s.logger.Warn("retention: list def versions failed", "def_type", defType, "err", err)
			continue
		}
		if len(refs) == 0 {
			continue
		}
		ids := make([]string, 0, len(refs))
		for _, ref := range refs {
			if s.defsMode == "export+prune" {
				if err := s.exportDef(ref); err != nil {
					// Never delete a version we failed to export — retry next tick.
					s.logger.Error("retention: export def version failed, skipping delete", "def_type", defType, "def_id", ref.DefID, "err", err)
					continue
				}
			}
			ids = append(ids, ref.DefID)
		}
		if len(ids) == 0 {
			continue
		}
		if s.dryRun {
			// Preview only: count what WOULD be deleted, touch nothing.
			res.PerType[defType] += len(ids)
			res.Total += len(ids)
			continue
		}
		n, err := s.store.DeleteDefVersions(ctx, defType, ids)
		if err != nil {
			s.logger.Error("retention: delete def versions failed", "def_type", defType, "err", err)
			continue
		}
		res.PerType[defType] += n
		res.Total += n
	}
}

// sweepChatsOnce archives the aged chat sessions (RFC BM Phase 2) in
// TWO passes over the same query, split by the session's authoring agent:
//
//	internal — agents declared `internal:`, at the shorter chatsInternalMaxAge,
//	  DELETE-ONLY (never exported). These are the runtime's own maintenance
//	  chats: one consolidation pass spawns 13-18 extractor sessions, each a
//	  session whose transcript holds the chat it read, and they accumulate at a
//	  rate no user generates. They are worth keeping briefly (a bad pass is
//	  diagnosed by reading them) and worth nothing after that, so exporting ~15
//	  per pass would be volume for content nobody reads twice.
//
//	everything else — at the configured chatsMaxAge, export-then-delete under
//	  export+prune exactly as before.
//
// With no internal agents declared, the first pass is skipped and the second's
// exclusion set is empty (a no-op filter), so the sweep is what it always was.
//
// Both passes prune by SESSION, not by run — the continuation path replays the
// whole-session transcript, so pruning one aged run inside a still-continued
// session would corrupt it. Pinned sessions are excluded by the store in BOTH
// passes: pinning is the operator's escape hatch for a chat of either kind.
// This subsumes usage.archiveSessionsOnce (main.go disables that archiver when
// this sub-sweep is on so the two never double-run). Per-session failures are
// logged + skipped.
//
// The two passes take turns, a batch each, until neither has anything left or
// maxPass is up. One after the other, a backlog of internal chats could use the
// whole time of every pass and real chats would never be reached.
func (s *Sweeper) sweepChatsOnce(parent context.Context) (normal, internal int, err error) {
	ctx, cancel := context.WithTimeout(parent, s.maxPass)
	defer cancel()

	now := s.now()
	normalArm := &chatArm{cutoff: now.Add(-s.chatsMaxAge), match: store.SessionAgentsExcept, export: true}
	arms := []*chatArm{normalArm}
	internalArm := &chatArm{cutoff: now.Add(-s.chatsInternalMaxAge), match: store.SessionAgentsOnly}
	// Skipped entirely when no agent is declared internal — SessionAgentsOnly
	// over an empty set would select nothing anyway, but not asking is clearer
	// than asking for nothing.
	if len(s.internalAgents) > 0 {
		arms = []*chatArm{internalArm, normalArm}
	}

	var errs []error
	for len(arms) > 0 && ctx.Err() == nil {
		left := arms[:0]
		for _, arm := range arms {
			more, aerr := s.pruneSessionBatch(ctx, arm)
			if aerr != nil {
				// Ends this arm only: a fault in one must not stop the other
				// being retained on its own schedule.
				errs = append(errs, fmt.Errorf("list aged chats (%s agents): %w", arm.match, aerr))
				continue
			}
			if more {
				left = append(left, arm)
			}
		}
		arms = left
	}
	// The time running out is how a long backlog ends a pass, not a failure; a
	// shutdown is neither.
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		s.logger.Info("retention: chats sweep stopped at retention.max_pass_duration; the rest waits for the next pass",
			"max_pass_duration", s.maxPass, "sessions", normalArm.pruned, "internal_sessions", internalArm.pruned)
	}
	return normalArm.pruned, internalArm.pruned, errors.Join(errs...)
}

// chatArm is one of sweepChatsOnce's two passes and how far it has come.
//
// export gates the export-then-delete step: with export=false the batch is
// deleted outright whatever the mode says. That is not a shortcut — it is the
// internal arm's decision, and it lives here as a field so the export and
// no-export arms cannot drift apart in the delete path.
type chatArm struct {
	cutoff time.Time
	match  store.SessionAgentMatch
	export bool

	pruned int
	// left holds the sessions this pass listed and did not delete. The query
	// returns the oldest first, so they come back at the head of every list.
	left map[string]bool
}

// pruneSessionBatch lists the arm's next batch of aged, all-terminal,
// non-pinned sessions and cascade-deletes each (session + runs + events). more
// reports whether another batch is worth asking for: this one was full and
// something in it was deleted. A full batch where every session failed (an
// export directory out of space) ends the arm for this pass.
//
// Shares the caller's deadline: once it expires every remaining
// export/DeleteAgedSession would fail with the same ctx error, so the loop
// stops cleanly. The next tick resumes from where this one stopped (the list is
// re-queried).
func (s *Sweeper) pruneSessionBatch(ctx context.Context, arm *chatArm) (more bool, err error) {
	// Room for the ones left behind, or a batch of them would hide the rest.
	limit := s.chatsBatch + len(arm.left)
	sessions, err := s.store.PrunableAgedSessions(ctx, arm.cutoff, arm.match, s.internalAgents, limit)
	if err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		return false, err
	}
	before := arm.pruned
	for _, sid := range sessions {
		if ctx.Err() != nil {
			return false, nil
		}
		if arm.left[sid] {
			continue
		}
		if s.pruneSession(ctx, sid, arm) {
			arm.pruned++
			continue
		}
		if arm.left == nil {
			arm.left = map[string]bool{}
		}
		arm.left[sid] = true
	}
	// A dry run deletes nothing, so its next list would be this one again: it
	// previews one batch.
	return !s.dryRun && len(sessions) >= limit && arm.pruned > before, nil
}

// pruneSession exports (when the arm does) and deletes one session. It reports
// whether the session went, or under a dry run would have.
func (s *Sweeper) pruneSession(ctx context.Context, sid string, arm *chatArm) bool {
	doExport := arm.export && s.chatsMode == "export+prune"
	if doExport {
		// A no-trace chat is deleted at its age and never exported: the
		// file would hold only markers, but "not retained" means no copy
		// is made of it at all. A session that cannot be read is left for
		// the next tick — deleting it unexported could lose an ordinary
		// chat, and exporting it could copy a no-trace one.
		sess, err := s.store.GetSession(ctx, sid)
		if err != nil {
			s.logger.Warn("retention: read chat session failed, skipping", "session_id", sid, "err", err)
			return false
		}
		doExport = sess.Retention != retentionmode.None
	}
	if doExport {
		if err := s.exportSession(ctx, sid); err != nil {
			// Never delete a session we failed to export — retry next tick.
			s.logger.Error("retention: export chat session failed, skipping delete", "session_id", sid, "err", err)
			return false
		}
	}
	if s.dryRun {
		// Preview only: count what WOULD be deleted (export, if any, has run —
		// mirroring the defs dry-run), touch no rows.
		return true
	}
	// SNAPSHOT BEFORE ARCHIVE. A fact's reference to this session's turns is
	// about to dangle, so the span is copied onto the fact first. Ordered this
	// way deliberately: a crash here leaves a live source and a fact that can
	// be snapshotted again next tick, where the other order leaves a fact with
	// neither the reference nor the span.
	//
	// Never fatal to the delete. The session is aged out either way, and a
	// snapshot that could not run is a fact with coarser provenance — not a
	// reason to keep every aged chat forever.
	s.snapshotSpansBeforeArchive(ctx, sid)
	deleted, err := s.store.DeleteAgedSession(ctx, sid, arm.cutoff)
	if err != nil {
		s.logger.Error("retention: delete chat session failed", "session_id", sid, "err", err)
		return false
	}
	// Not deleted and no error: pinned or continued since it was listed.
	return deleted
}

// sweepMemOnce reclaims a fully-retired agent's accumulated per-scope data (RFC
// BM Phase 3). An agent whose every def version is retired (LiveVersionCount==0)
// and whose latest version is older than MemMaxAge is dead — but its data spans
// three stores with two different tenant-keying schemes, so reclamation runs in
// two passes:
//
//	Pass 1 (per tenant, name — tenant-safe): drop the agent's SQL-Memory scope
//	(SQL tables + document structure) and its dirents (Path names). Both are keyed
//	(tenant, "agent", name), so dropping tenant A's copy never touches tenant B's.
//
//	Pass 2 (per name, globally-dead only): drop the agent's base-memory k/v
//	(document chunk bodies + learned facts). Base memory keys on the BARE agent
//	name under scope=agent; RFC BL partitioned it by tenant_id, so one name can
//	span several tenant partitions. The globally-dead gate is preserved: base
//	memory is dropped ONLY when the name is retired in EVERY tenant, and
//	reclaimBaseMemory then fans out across all of that name's tenant partitions
//	(pre-BL this was one tenant-blind delete). A name live in any tenant keeps its
//	base memory in every partition.
//
// Own 2-minute deadline; per-agent failures are logged + skipped (retried next
// tick); a failed SQL-Memory scope drop aborts that agent's dirent drop so names
// are never orphaned from a still-present scope.
func (s *Sweeper) sweepMemOnce(parent context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()

	pass1, pass2, err := s.memEligible(ctx)
	if err != nil {
		return 0, err
	}

	reclaimed := 0
	// Pass 1 — tenant-qualified SQL-Memory scope + dirents.
	for i, t := range pass1 {
		if ctx.Err() != nil || i >= memReclaimBatch {
			break
		}
		if s.reclaimAgentScope(ctx, t.tenant, t.name, t.hasSQL) {
			reclaimed++
		}
	}
	// Pass 2 — globally-dead base memory (cross-tenant-shared).
	for i, name := range pass2 {
		if ctx.Err() != nil || i >= memReclaimBatch {
			break
		}
		if s.reclaimBaseMemory(ctx, name) {
			reclaimed++
		}
	}
	return reclaimed, nil
}

// memTarget is one pass-1 (tenant-qualified) reclamation candidate.
type memTarget struct {
	tenant string
	name   string
	hasSQL bool // an existing SQL-Memory scope to export+drop
}

// memEligible computes the two reclamation candidate sets shared by the sweep
// and the read-only report, so the eligibility logic can't drift between them.
// pass1 = every fully-retired (LiveVersionCount==0) + old (tenant, name) with its
// SQL-Memory-scope-exists flag. pass2 = every name that is retired in EVERY
// tenant (globally dead) + old AND actually holds base-memory k/v — the only
// names whose cross-tenant-shared base memory is safe to drop.
func (s *Sweeper) memEligible(ctx context.Context) (pass1 []memTarget, pass2 []string, err error) {
	summaries, err := s.store.AgentDefListNames(ctx)
	if err != nil {
		return nil, nil, err
	}

	// Existing SQL-Memory agent scopes, so we export+drop only a scope that
	// actually exists — ExportScope on an absent scope would provision an empty
	// one. Nil SQLMem (SQL Memory disabled) leaves the set empty → pass 1 does
	// dirents only.
	sqlScopes := map[[2]string]bool{}
	if s.sqlMem != nil {
		scopes, lerr := s.sqlMem.ListScopes(ctx)
		if lerr != nil {
			s.logger.Warn("retention: mem sweep — list sqlmem scopes failed", "err", lerr)
		}
		for _, k := range scopes {
			if k.Scope == string(store.MemoryScopeAgent) {
				sqlScopes[[2]string{k.Tenant, k.ScopeID}] = true
			}
		}
	}

	// Per-name aggregate for the globally-dead base-memory gate: a name is
	// globally dead iff EVERY (tenant, name) row is fully retired; newest is the
	// most-recent LastUpdated across all its tenant rows.
	type nameAgg struct {
		allDead bool
		newest  time.Time
	}
	byName := map[string]*nameAgg{}
	for _, sm := range summaries {
		agg := byName[sm.Name]
		if agg == nil {
			agg = &nameAgg{allDead: true}
			byName[sm.Name] = agg
		}
		if sm.LiveVersionCount > 0 {
			agg.allDead = false
		}
		if sm.LastUpdated.After(agg.newest) {
			agg.newest = sm.LastUpdated
		}
	}

	cutoff := s.now().Add(-s.memMaxAge)
	for _, sm := range summaries {
		if sm.LiveVersionCount != 0 || !sm.LastUpdated.Before(cutoff) {
			continue
		}
		pass1 = append(pass1, memTarget{
			tenant: sm.TenantID,
			name:   sm.Name,
			hasSQL: sqlScopes[[2]string{sm.TenantID, sm.Name}],
		})
	}
	// Pass 2 = every globally-dead + old name. We deliberately do NOT pre-filter
	// on "has base memory": the only listing available (MemoryListScopeIDs) is
	// capped at the 200 most-RECENTLY-updated scopes, and a retired agent's memory
	// is stale by definition — it would sort out of that window and be skipped
	// forever. reclaimBaseMemory instead calls MemoryDeleteScope directly (a
	// no-op returning 0 for a name with no memory), and the report probes each
	// name for existence, so neither depends on the 200-cap.
	for name, agg := range byName {
		if agg.allDead && agg.newest.Before(cutoff) {
			pass2 = append(pass2, name)
		}
	}
	return pass1, pass2, nil
}

// hasBaseMemory reports whether a name holds ANY base-memory k/v under ANY
// tenant partition (NOT MemoryListScopeIDs, which is capped at the 200
// most-recently-updated scopes and so would miss a stale retired agent). Used by
// the dry-run + report count so they match what the real sweep would drop.
//
// RFC BL tenant-partition adjustment: base memory gained a tenant_id, so a
// globally-dead name can hold rows under several tenants; a non-empty partition
// list means there is something to reclaim, so this now probes tenants rather
// than the "" partition alone.
func (s *Sweeper) hasBaseMemory(ctx context.Context, name string) bool {
	tenants, err := s.store.MemoryListTenantsForScope(ctx, store.MemoryScopeAgent, name)
	return err == nil && len(tenants) > 0
}

// reclaimAgentScope drops one fully-retired agent's TENANT-QUALIFIED per-scope
// data: its SQL-Memory scope (when hasSQL) and its dirents. Returns true if
// anything was reclaimed. export+prune exports each facet before dropping it
// (export-then-delete); a failed export or a failed SQL-Memory drop skips the
// rest for this agent so nothing is half-reclaimed. Under DryRun it neither
// exports nor deletes — it only reports whether there is something to reclaim
// (the read-only GET /v1/_retention report is the intended preview; SQL-Memory
// dumps are too heavy to write on a preview tick).
func (s *Sweeper) reclaimAgentScope(ctx context.Context, tenant, name string, hasSQL bool) bool {
	if s.dryRun {
		if hasSQL {
			return true
		}
		rows, err := s.store.DirentListUnder(ctx, tenant, string(store.MemoryScopeAgent), name, "/")
		return err == nil && len(rows) > 0
	}

	did := false
	if hasSQL && s.sqlMem != nil {
		key := sqlmem.ScopeKey{Tenant: tenant, Scope: string(store.MemoryScopeAgent), ScopeID: name}
		if s.memMode == "export+prune" {
			if err := s.exportSQLMemScope(ctx, tenant, name, key); err != nil {
				s.logger.Error("retention: export sqlmem scope failed, skipping agent", "tenant", tenant, "agent", name, "err", err)
				return false
			}
			// The scope dump carries the chunks and their sidecar; it does NOT carry the
			// bodies, which live in the k/v plane. Exported separately so export+prune
			// keeps meaning what it says for the half about to be deleted here.
			if err := s.exportChunkBodies(ctx, tenant, name); err != nil {
				s.logger.Error("retention: export chunk bodies failed, skipping agent", "tenant", tenant, "agent", name, "err", err)
				return false
			}
		}
		// THE BODIES GO BEFORE THE STRUCTURE, and the order is the point.
		//
		// Dropping the SQL-Memory scope removes the chunks — and with them the only
		// route from this scope to its `doc.chunk:<hex>` rows in the k/v plane. Those
		// rows were left behind whenever the base-memory pass did not also fire, which
		// is any agent retired in this tenant and still live in another: the
		// globally-dead gate that guards raw memory is not the gate that guards a
		// chunk body, and a body with no chunk is unreachable and unreapable.
		//
		// A failure here SKIPS the drop rather than proceeding: leaving both halves in
		// place is recoverable on the next sweep, whereas dropping the structure after
		// failing to remove the bodies is the exact leak this closes.
		if s.chunkPruner != nil {
			if _, err := s.chunkPruner.PruneScopeChunks(ctx, key, store.MemoryScopeAgent, false); err != nil {
				s.logger.Error("retention: prune chunk bodies failed, skipping agent", "tenant", tenant, "agent", name, "err", err)
				return false
			}
		}
		removed, err := s.sqlMem.DropScope(ctx, key)
		if err != nil {
			// Don't drop the dirents out from under a still-present scope.
			s.logger.Error("retention: drop sqlmem scope failed, skipping agent", "tenant", tenant, "agent", name, "err", err)
			return false
		}
		did = removed
	}

	// dirents (Path names). "/" is the scope root — its descendants are every
	// named entry in the scope.
	if s.memMode == "export+prune" {
		if err := s.exportDirents(ctx, tenant, name); err != nil {
			s.logger.Error("retention: export dirents failed, skipping dirent delete", "tenant", tenant, "agent", name, "err", err)
			return did
		}
	}
	n, err := s.store.DirentDeleteUnder(ctx, tenant, string(store.MemoryScopeAgent), name, "/")
	if err != nil {
		s.logger.Error("retention: delete dirents failed", "tenant", tenant, "agent", name, "err", err)
	} else if n > 0 {
		did = true
	}
	return did
}

// reclaimBaseMemory drops a globally-dead agent's base-memory k/v (every key
// under scope=agent, scope_id=name) across EVERY tenant partition. The caller
// MUST have verified the name is retired in every tenant.
//
// RFC BL tenant-partition adjustment: base memory gained a tenant_id, so a
// globally-dead name can hold rows under several tenants (and the legacy "").
// Pre-BL this was ONE tenant-blind delete of the bare name; post-partition a
// single MemoryDeleteScope(ctx, "", ...) would touch only the "" partition and
// strand every other tenant's rows. We now enumerate the partitions and reclaim
// each so the memory is still fully reclaimed for the dead agent — just
// tenant-correctly. export+prune dumps each partition before deleting it. Counts
// as ONE reclamation unit per name (an activity gauge) regardless of how many
// tenant partitions it spans. Under DryRun it reports would-reclaim without
// touching rows.
func (s *Sweeper) reclaimBaseMemory(ctx context.Context, name string) bool {
	tenants, err := s.store.MemoryListTenantsForScope(ctx, store.MemoryScopeAgent, name)
	if err != nil {
		s.logger.Warn("retention: list memory tenants failed", "agent", name, "err", err)
		return false
	}
	if len(tenants) == 0 {
		return false // no base memory under any tenant → nothing to reclaim
	}
	if s.dryRun {
		return true // >=1 partition holds memory → count one would-reclaim unit
	}
	did := false
	for _, tenant := range tenants {
		if s.memMode == "export+prune" {
			if err := s.exportBaseMemory(ctx, tenant, name); err != nil {
				s.logger.Error("retention: export agent memory failed, skipping", "agent", name, "tenant", tenant, "err", err)
				continue
			}
		}
		n, err := s.store.MemoryDeleteScope(ctx, tenant, store.MemoryScopeAgent, name)
		if err != nil {
			s.logger.Error("retention: delete agent memory failed", "agent", name, "tenant", tenant, "err", err)
			continue
		}
		if n > 0 {
			did = true
		}
	}
	return did
}

// exportSQLMemScope dumps one agent SQL-Memory scope to
// <ExportDir>/agents/<day>/sqlmem/<tenant>__<name>__<hash>.json before it is dropped.
func (s *Sweeper) exportSQLMemScope(ctx context.Context, tenant, name string, key sqlmem.ScopeKey) error {
	dump, err := s.sqlMem.ExportScope(ctx, key)
	if err != nil {
		return err
	}
	return s.writeMemExport("sqlmem", tenant, name, dump)
}

// exportChunkBodies dumps one agent scope's chunk BODY rows before they are
// deleted with their structure. Separate from exportBaseMemory, which runs in the
// globally-dead base-memory pass and covers the whole k/v partition: this pass is
// tenant-qualified and removes only the bodies, so it exports only the bodies.
//
// Truncation is an ERROR, never a partial export — the same rule exportBaseMemory
// applies, and for the same reason: never delete more than was exported.
func (s *Sweeper) exportChunkBodies(ctx context.Context, tenant, name string) error {
	entries, truncated, err := s.store.MemoryList(ctx, tenant, store.MemoryScopeAgent, name,
		memory.DocumentChunkKeyPrefix, memExportKeyCap)
	if err != nil {
		return err
	}
	if truncated {
		return fmt.Errorf("agent %q (tenant %q) chunk bodies exceed the %d-key export cap — refusing to delete more than exported", name, tenant, memExportKeyCap)
	}
	if len(entries) == 0 {
		return nil
	}
	return s.writeMemExport("chunk-bodies", tenant, name, entries)
}

// exportDirents dumps one agent scope's dirents (Path names) before they are
// deleted. A scope with no dirents writes nothing.
func (s *Sweeper) exportDirents(ctx context.Context, tenant, name string) error {
	rows, err := s.store.DirentListUnder(ctx, tenant, string(store.MemoryScopeAgent), name, "/")
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	return s.writeMemExport("dirents", tenant, name, rows)
}

// exportBaseMemory dumps one tenant partition of a globally-dead agent's
// base-memory k/v before it is deleted. Bucketed under agent-memory/ with the
// tenant as the export-file's leading segment (RFC BL: base memory is now
// tenant-partitioned, so a globally-dead name may span several tenants — each is
// exported to its own file). If the entry set is truncated at the cap, it
// returns an ERROR so the caller skips the delete — export-then-delete must
// never delete more than it exported. Such a partition (>memExportKeyCap keys)
// is retried each tick, staying put with a loud warning rather than losing the
// un-exported tail.
func (s *Sweeper) exportBaseMemory(ctx context.Context, tenant, name string) error {
	entries, truncated, err := s.store.MemoryList(ctx, tenant, store.MemoryScopeAgent, name, "", memExportKeyCap)
	if err != nil {
		return err
	}
	if truncated {
		return fmt.Errorf("agent memory %q (tenant %q) exceeds the %d-key export cap — refusing to delete more than exported", name, tenant, memExportKeyCap)
	}
	if len(entries) == 0 {
		return nil
	}
	return s.writeMemExport("agent-memory", tenant, name, entries)
}

// writeMemExport marshals one reclamation-export payload to
// <ExportDir>/agents/<day>/<kind>/<tenant>__<name>__<hash>.json (0600). Agent
// names may contain '/' (name grouping) and tenants are operator-controlled, so
// both are filesystem-sanitized to keep every export a single flat file. The
// export dir is operator config, never model input.
//
// The hash is of the real tenant and name. Without it "team/a" and "team_a" have
// one file, the second export overwrites the first, and both are then deleted.
// The readable part is cut where the whole would be too long for a file name;
// the hash still tells two such names apart.
func (s *Sweeper) writeMemExport(kind, tenant, name string, payload any) error {
	day := s.now().UTC().Format("2006-01-02")
	dir := filepath.Join(s.exportDir, "agents", day, kind)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(tenant + "\x00" + name))
	suffix := "__" + hex.EncodeToString(sum[:6]) + ".json"
	fname := cutUTF8(fsSafe(tenant)+"__"+fsSafe(name), maxFileName-len(suffix)) + suffix
	blob, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	// 0o600: an agent's memory/SQL data may hold sensitive material; operator-only.
	return os.WriteFile(filepath.Join(dir, fname), blob, 0o600)
}

// maxFileName is the longest file name, in bytes, the usual file systems take.
const maxFileName = 255

// cutUTF8 returns the longest prefix of s that is at most n bytes and does not
// end inside a character.
func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// fsSafe replaces path separators + control characters in an export filename
// component so a '/'-grouped agent name or an odd tenant can't escape the export
// subtree or create nested directories.
func fsSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' || r < 0x20 {
			return '_'
		}
		return r
	}, s)
}

// exportDef writes one retired def version to ExportDir as JSON, under a
// per-day/per-def-type subdir (bucketing by the version's created date keeps any
// single directory bounded). The export dir is operator config, never model
// input.
func (s *Sweeper) exportDef(ref store.RetiredDefRef) error {
	day := ref.CreatedAt
	if day.IsZero() {
		day = s.now()
	}
	dir := filepath.Join(s.exportDir, day.UTC().Format("2006-01-02"), ref.DefType)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	blob, err := json.MarshalIndent(ref, "", "  ")
	if err != nil {
		return err
	}
	// 0o600: a def body may hold sensitive prompt / config material; operator-only.
	return os.WriteFile(filepath.Join(dir, ref.DefID+".json"), blob, 0o600)
}

// exportedQueueRow is one memory_pending row in a chat export.
type exportedQueueRow struct {
	ID              string          `json:"id"`
	TenantID        string          `json:"tenant_id"`
	Scope           string          `json:"scope"`
	ScopeID         string          `json:"scope_id"`
	Payload         json.RawMessage `json:"payload"`
	Origin          string          `json:"origin,omitempty"`
	SourceSessionID string          `json:"source_session_id,omitempty"`
	SourceRunID     string          `json:"source_run_id,omitempty"`
	CreatedAt       time.Time       `json:"created_at"`
}

// exportSession writes one aged chat session (its runs + all events) to
// <ExportDir>/chats/<day>/<sid>.json, bucketed by the session's latest completed
// date so any single directory stays bounded. Lifted from usage.exportSession —
// the RFC BM chats sweeper subsumes the RFC AV aged-session archiver; the
// "chats/" segment keeps these bundles separate from the def-version exports
// under the same ExportDir. The export dir is operator config, never model input.
func (s *Sweeper) exportSession(ctx context.Context, sessionID string) error {
	runs, err := s.store.RunsForSession(ctx, sessionID)
	if err != nil {
		return err
	}
	events, err := s.store.GetTranscript(ctx, sessionID)
	if err != nil {
		return err
	}
	// Bucket by the session's latest completed_at (fall back to latest start,
	// then to now if a session somehow has no timestamps).
	var day time.Time
	for _, r := range runs {
		if !r.CompletedAt.IsZero() && r.CompletedAt.After(day) {
			day = r.CompletedAt
		}
	}
	if day.IsZero() {
		for _, r := range runs {
			if r.StartedAt.After(day) {
				day = r.StartedAt
			}
		}
	}
	if day.IsZero() {
		day = s.now()
	}
	dir := filepath.Join(s.exportDir, "chats", day.UTC().Format("2006-01-02"))
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	payload := struct {
		SessionID    string                `json:"session_id"`
		Runs         []store.Run           `json:"runs"`
		Events       []store.Event         `json:"events"`
		Interrupts   []store.InterruptRow  `json:"interrupts,omitempty"`
		Evaluations  []store.EvaluationRow `json:"evaluations,omitempty"`
		QueuedMemory []exportedQueueRow    `json:"queued_memory,omitempty"`
	}{SessionID: sessionID, Runs: runs, Events: events}
	// The delete that follows takes these too, so the copy holds every one of
	// them: no read here is capped, and one that fails keeps the chat.
	for _, r := range runs {
		var last store.InterruptRow
		for {
			page, err := s.store.InterruptPageByRun(ctx, r.ID, last, exportPageSize)
			if err != nil {
				return err
			}
			payload.Interrupts = append(payload.Interrupts, page...)
			if len(page) < exportPageSize {
				break
			}
			last = page[len(page)-1]
		}
		evaluations, err := s.store.EvaluationListForRun(ctx, r.ID, math.MaxInt32)
		if err != nil {
			return err
		}
		payload.Evaluations = append(payload.Evaluations, evaluations...)
	}
	queued, err := s.store.MemoryPendingOfAgedSession(ctx, sessionID)
	if err != nil {
		return err
	}
	for _, q := range queued {
		payload.QueuedMemory = append(payload.QueuedMemory, exportedQueueRow{
			ID: q.ID, TenantID: q.TenantID, Scope: string(q.Scope), ScopeID: q.ScopeID, Payload: q.Payload,
			Origin: q.Origin, SourceSessionID: q.SourceSessionID, SourceRunID: q.SourceRunID, CreatedAt: q.CreatedAt,
		})
	}
	blob, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	// 0o600: run transcripts may hold sensitive tool I/O; operator-only.
	return os.WriteFile(filepath.Join(dir, sessionID+".json"), blob, 0o600)
}

// DryRunCounts returns the count of currently-purgeable items per def-type PLUS
// an aged-chat-session count under the "chats" key, WITHOUT deleting anything —
// backing the read-only GET /v1/_retention report. It reports what the CONFIGURED
// age + keep-last-N (defs) / age (chats) would purge regardless of mode (so an
// operator can preview impact before enabling a destructive mode). Each count
// saturates at reportListCap.
func (s *Sweeper) DryRunCounts(ctx context.Context) (map[string]int, error) {
	out := map[string]int{}
	if s.store == nil {
		return out, nil
	}
	cutoff := s.now().Add(-s.defsMaxAge)
	for _, defType := range store.RetentionDefTypes {
		refs, err := s.store.ListPurgeableRetiredDefVersions(ctx, defType, cutoff, s.defsKeepLastN, reportListCap)
		if err != nil {
			return nil, err
		}
		out[defType] = len(refs)
	}
	// Aged-chat sessions preview — mode-independent, like the def counts. Keyed
	// "chats" (never a def-type name, so no collision). Pinned sessions are
	// excluded by the store.
	//
	// Split the same way the sweep splits, or the preview would lie about which
	// cutoff applies to what: "chats" counts everything EXCEPT the internal
	// agents at the configured age, "chats_internal" counts the internal agents
	// at their own shorter age. Both keys are always present, so the report shape
	// does not depend on whether any agent is declared internal.
	chatsCutoff := s.now().Add(-s.chatsMaxAge)
	sessions, err := s.store.PrunableAgedSessions(ctx, chatsCutoff, store.SessionAgentsExcept, s.internalAgents, reportListCap)
	if err != nil {
		return nil, err
	}
	out["chats"] = len(sessions)

	out["chats_internal"] = 0
	if len(s.internalAgents) > 0 {
		internalCutoff := s.now().Add(-s.chatsInternalMaxAge)
		internalSessions, ierr := s.store.PrunableAgedSessions(ctx, internalCutoff, store.SessionAgentsOnly, s.internalAgents, reportListCap)
		if ierr != nil {
			return nil, ierr
		}
		out["chats_internal"] = len(internalSessions)
	}

	// Retired-agent memory-reclamation preview — mode-independent, keyed "mem"
	// (never a def-type name). Counts the same reclamation units the sweep would
	// take: pass-1 (tenant, name) with an SQL-Memory scope OR dirents, plus every
	// globally-dead pass-2 name that holds base memory. Saturates at reportListCap.
	memCount, err := s.countReclaimableMem(ctx)
	if err != nil {
		return nil, err
	}
	out["mem"] = memCount
	return out, nil
}

// countReclaimableMem counts the reclamation units the mem sweep would take
// right now, WITHOUT touching anything (backs the GET /v1/_retention report). It
// reuses memEligible so the count can't drift from the sweep; a pass-1 candidate
// counts only when it has something to reclaim (an SQL-Memory scope OR dirents).
func (s *Sweeper) countReclaimableMem(ctx context.Context) (int, error) {
	pass1, pass2, err := s.memEligible(ctx)
	if err != nil {
		return 0, err
	}
	count := 0
	// Pass 2: count only names that actually hold base memory (probe, not the
	// 200-capped MemoryListScopeIDs).
	for _, name := range pass2 {
		if count >= reportListCap {
			break
		}
		if s.hasBaseMemory(ctx, name) {
			count++
		}
	}
	for _, t := range pass1 {
		if count >= reportListCap {
			break
		}
		if t.hasSQL {
			count++
			continue
		}
		rows, derr := s.store.DirentListUnder(ctx, t.tenant, string(store.MemoryScopeAgent), t.name, "/")
		if derr == nil && len(rows) > 0 {
			count++
		}
	}
	if count > reportListCap {
		count = reportListCap
	}
	return count, nil
}
