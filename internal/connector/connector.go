// Package connector defines the abstract operation surface that every
// wire transport (HTTP, gRPC, MCP, future CLI) translates into. The
// Connector interface is the single canonical contract; transport
// adapters become thin wire-translation layers over it.
//
// Implementations and consumers:
//
//   - internal/api/http.Server     IMPLEMENTS  Connector (canonical;
//     existing handlers compose into the interface)
//   - internal/api/mcp.Server      CONSUMES    Connector (each
//     tools/call handler dispatches to a Connector method)
//   - internal/api/grpc.Server     CONSUMES    Connector (each proto
//     handler dispatches to a Connector method)
//   - adapters/ts (TypeScript)     MIRRORS     the operation surface
//     in TypeScript over HTTP wire
//   - future adapters/python       MIRRORS     same in Python
//   - future internal/api/cli      CONSUMES    Connector (`loomcycle run`)
//
// The MCP / gRPC / CLI servers hold a connector.Connector field and
// never make HTTP round-trips; they call methods directly on the
// underlying HTTP server (which holds the business logic). Adding a
// new wire surface is mechanical: implement input/output translation
// for each Connector method, no business logic duplication.
//
// Evolution policy: the interface is ADDITIVE going forward through
// v0.8.x. Adding methods is safe; changing signatures is a semver
// break and requires a v0.9.x bump.
package connector

import (
	"context"
	"encoding/json"
	"github.com/denn-gubsky/loomcycle/internal/directory"
	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
)

// Connector is the operation surface every wire transport exposes.
// See package doc for the architectural rationale.
//
// v0.8.18 status: Pause/Resume/Snapshot impls are real and delegate
// to the pause Manager + snapshot package. Wire shapes are identical
// to v0.8.15 (where the same methods returned PREVIEW placeholders)
// — orchestrators built against the v0.8.15 contracts continue to
// work; only the response semantics flip from placeholder to
// authoritative data. See errors.go for the typed errors transports
// translate into protocol-specific status codes.
type Connector interface {
	// --- Run lifecycle ---

	// SpawnRun is the alternate front-end to POST /v1/runs. Blocks
	// until the run completes (or fails); use Notify-style streaming
	// at the transport layer for live progress (e.g., MCP
	// notifications/loomcycle/run_event). Returns the final result
	// (text, stop_reason, usage) along with the assigned IDs.
	SpawnRun(ctx context.Context, req SpawnRunRequest) (SpawnRunResult, error)

	// SpawnRunBatch is the RFC Y external fan-out: one call spawns N fresh
	// child runs server-side concurrent (bounded by the same per-user
	// admission gate as SpawnRun), joins them — or, with mode "detach",
	// returns once they have started — and returns the combined index-aligned
	// envelope. A per-child failure is captured in that child's result and
	// never fails the batch. Mirrors POST /v1/runs:batch and the in-loop Agent
	// op=parallel_spawn.
	SpawnRunBatch(ctx context.Context, req BatchSpawnRequest) (BatchSpawnResult, error)

	// CancelRun mirrors POST /v1/agents/{agent_id}/cancel. Cascades
	// to sub-agent runs spawned by this run. Idempotent.
	CancelRun(ctx context.Context, agentID, reason string) (CancelRunResult, error)

	// GetRun returns the latest status snapshot for a tracked
	// agent_id. Mirrors GET /v1/agents/{agent_id}.
	GetRun(ctx context.Context, agentID string) (Run, error)

	// GetRunByRunID is GetRun addressed by the run itself — mirrors GET
	// /v1/runs/{run_id}. An agent id can name many runs (every walk of a team
	// is filed under `team:<name>`), and GetRun answers only the latest.
	GetRunByRunID(ctx context.Context, runID string) (Run, error)

	// CompactRun summarizes a run's conversation to free context and continue
	// from the summary — mirrors POST /v1/runs/{run_id}/compact. Keyed by
	// run_id (transports holding an agent_id resolve it via GetRun first). A
	// live run must be parked; a mid-turn run is refused. Cross-tenant is an
	// opaque not-found.
	CompactRun(ctx context.Context, runID string) (CompactResult, error)

	// DeleteRunTree deletes a run and every descendant run, with what is
	// stored about them — mirrors DELETE /v1/runs/{run_id}/tree and DELETE
	// /v1/sessions/{session_id}?cascade=children. The usage ledger is kept.
	// It needs the runs:delete scope and read access to the root; a root the
	// caller cannot read, or that does not exist (any more), deletes nothing
	// and returns zero counts, so a repeated call is not an error. A tree
	// holding a live or paused run is refused whole.
	DeleteRunTree(ctx context.Context, req DeleteRunTreeRequest) (RunTreeDeletion, error)

	// --- Configured runs (created now, started later) ---
	//
	// The same operations as POST /v1/runs {start:false}, PATCH / DELETE
	// /v1/runs/{run_id} and POST /v1/runs/{run_id}/start. A configured run is
	// validated like a run but admitted only at start; it never stores a
	// secret. Errors carry an HTTPStatus() so each transport maps them to its
	// own codes. Cross-tenant runs are an opaque not-found.

	// CreateConfiguredRun stores req as a draft. Identity fields (tenant,
	// user, agent_id) are resolved as for SpawnRun; secrets and session_id are
	// refused.
	CreateConfiguredRun(ctx context.Context, req ConfiguredRunRequest) (ConfiguredRun, error)
	// UpdateConfiguredRun applies patch — a JSON object in the wire's
	// snake_case keys, where null removes a field — to a draft.
	UpdateConfiguredRun(ctx context.Context, runID string, patch json.RawMessage) (ConfiguredRun, error)
	// StartConfiguredRun starts a draft and blocks until it completes, like
	// SpawnRun. An admission refusal returns an error and leaves the draft.
	StartConfiguredRun(ctx context.Context, runID string, secrets RunSecrets) (SpawnRunResult, error)
	// ConfiguredRunInput resolves a draft into the RunInput that starts it,
	// for a transport that streams the run itself (gRPC): the caller hands it
	// to its own RunOnce.
	ConfiguredRunInput(ctx context.Context, runID string, secrets RunSecrets) (runner.RunInput, error)
	// DeleteConfiguredRun discards a draft and its session.
	DeleteConfiguredRun(ctx context.Context, runID string) error

	// DirectoryUsers lists the subjects with activity in one tenant, and
	// DirectoryInspect aggregates what one subject has across activity, chats,
	// memory, documents, budget and usage. Both are READ-ONLY and derived — a
	// "user" is a GROUP BY over runs.user_id, not a stored row, so there is no
	// create or update. Deleting a subject's footprint is ErasureExecute.
	//
	// tenant is authoritative and already resolved by the transport.
	DirectoryUsers(ctx context.Context, tenant string) ([]directory.UserRow, error)
	DirectoryInspect(ctx context.Context, tenant, subject string) (directory.Inspection, error)

	// DirectoryTenants enumerates tenants with derived counts. ADMIN ONLY at every
	// transport: the counts are unremarkable, but the LIST is cross-tenant
	// information a confined principal must not learn.
	DirectoryTenants(ctx context.Context) ([]directory.TenantRow, error)

	// ErasureReport enumerates what this deployment holds about one subject, in
	// three tiers separated by what they GUARANTEE — deletable / subject-keyed
	// but undeletable / not subject-keyed at all. Read-only.
	//
	// tenant is AUTHORITATIVE and must already be resolved from the caller's
	// principal by the transport; the shared service never guesses it, because a
	// subject id is only unique within one tenant.
	ErasureReport(ctx context.Context, tenant, subject string) (erasure.Report, error)

	// AppSignIns lists the live app sign-ins (OAuth refresh-token families)
	// of (tenant, subject): which apps the person is signed in to, never any
	// token material. EndAppSignIn ends one of them — the family and the
	// access tokens issued through it — and answers a *store.ErrNotFound for
	// a family that is not a live sign-in of that subject, whoever's it is.
	//
	// tenant and subject are AUTHORITATIVE, resolved by the transport: the
	// caller's own pair on the self-service surface, the named user in the
	// caller's tenant on the operator one. Each method asks the caller's
	// access control about that user itself (read or manage
	// principal:user:<subject>, unasked when the caller is the subject), so
	// every transport is held to the same question.
	AppSignIns(ctx context.Context, tenant, subject string) ([]AppSignIn, error)
	EndAppSignIn(ctx context.Context, tenant, subject, familyID string) error

	// ErasureExecute removes tiers 1 and 2 and reports what it could not reach.
	// The confirm guard and the residue-is-one-shot semantics live in the shared
	// service, so every transport inherits them rather than re-deriving them.
	ErasureExecute(ctx context.Context, req erasure.ExecuteRequest) (erasure.Result, error)

	// RetentionOverride lists, sets or clears the timed overrides of an
	// agent's no-trace mode (req.Op "list" | "set" | "clear"): for one agent
	// in one tenant, until a time at most 24 hours ahead, runs are stored
	// like any other so the agent can be debugged. It lifts a mode that came
	// from the agent's definition or the run request, never one a caller's
	// token requires.
	//
	// Operator-only on every transport: an admin for any tenant, a tenant
	// operator for its own. The check is made here as well as at each
	// transport's gate, and setting or clearing is audited here, so no
	// transport can reach the store around either. Errors wrap the
	// ErrRetentionOverride* sentinels. Reachable via
	// /v1/_retention/overrides, the gRPC RetentionOverride RPC and the MCP
	// retention_override tool.
	RetentionOverride(ctx context.Context, req RetentionOverrideRequest) (RetentionOverrideResult, error)

	// WalkGroup lists, sets or deletes a tenant's walk groups (req.Op "list" |
	// "set" | "delete"): how many team walks of one group run at once. Every
	// member lists its tenant's; writing is an admin's for any tenant and a
	// tenant operator's for its own, checked here as well as at each
	// transport's gate. A new number takes effect at once. Errors wrap the
	// ErrWalkGroup* sentinels. Reachable via /v1/_walk_groups, the gRPC
	// WalkGroup RPC and the MCP walk_group tool.
	WalkGroup(ctx context.Context, req WalkGroupRequest) (WalkGroupResult, error)

	// TenantTelemetry reads, sets, deletes or tests a tenant's own telemetry
	// export (req.Op "get" | "set" | "delete" | "test"): an OTLP endpoint of
	// the tenant's that receives the tenant's own traces, beside the
	// operator's export.
	//
	// Operator-only on every transport: an admin for any tenant (req.Tenant),
	// a tenant operator for its own. The check, the policy rules and the audit
	// of a write are made here as well as at each transport's gate. With the
	// operator's gate (LOOMCYCLE_TENANT_TELEMETRY) off every op is refused with
	// ErrTenantTelemetryDisabled. Errors wrap the ErrTenantTelemetry*
	// sentinels. Reachable via /v1/_telemetry, the gRPC TenantTelemetry RPC
	// and the MCP telemetry tool.
	TenantTelemetry(ctx context.Context, req TenantTelemetryRequest) (TenantTelemetryResult, error)

	// ModelConfig reads and changes which providers and models runs use, while
	// the service runs (RFC IU): the deployment's stored layer or one tenant's
	// over the operator's YAML. req.Op is one of the ModelConfigOp* values.
	//
	// Operator-only on every transport: an admin for the deployment and any
	// tenant, a tenant operator for its own within the operator's policy. The
	// check, the rules and the audit of a write are made here as well as at each
	// transport's gate. Errors wrap the ErrModelConfig* sentinels, or
	// modelconfig.ErrUnavailable. Reachable via /v1/_model_config.
	ModelConfig(ctx context.Context, req ModelConfigRequest) (ModelConfigResult, error)

	// MergeSubjects folds one tenant ontology subject (the duplicate) into
	// another (the survivor) in one transaction: the duplicate's facts move
	// under the survivor, its statements are re-pointed (each copied with the
	// survivor in its place and the original expired), and the duplicate
	// stays as a retired root recording where it went (fields.merged_into,
	// status merged). After the commit it announces `merged` on the scope's
	// memory/subjects channel, unless the caller's access-control rules hide
	// part of the scope from reading (then NotAnnounced says why).
	//
	// Operator-only on every transport: an admin (for any tenant, via
	// req.Tenant) or a tenant operator for its own, holding write on both
	// documents. The check is made here as well as at each transport's gate.
	// Errors wrap the ErrSubjectMerge* sentinels; SubjectMergeCode names
	// them. Reachable via POST /v1/_ontology/subjects/merge, the gRPC
	// MergeSubjects RPC and the MCP `ontology` tool (op merge_subjects).
	MergeSubjects(ctx context.Context, req MergeSubjectsRequest) (MergeSubjectsResult, error)

	// BindSubjectPrincipal binds a tenant ontology subject to the user it
	// stands for (the subject root's fields.principal), or clears the binding
	// when req.Principal is "". Erasing that user then finds the subject:
	// the erasure reports it, clears the binding and announces `erased`.
	//
	// One user per subject (a bound subject is refused until cleared) and one
	// subject per user in the tenant (refused, naming the subject that holds
	// it). A non-empty principal must be a registered user of the tenant: a
	// row in its users table, whatever its status.
	//
	// Operator-only on every transport, as MergeSubjects: an admin (any
	// tenant, via req.Tenant) or a tenant operator for its own, holding write
	// on the subject's document. Errors wrap the ErrSubjectBind* sentinels;
	// SubjectBindCode names them. Reachable via POST
	// /v1/_ontology/subjects/principal, the gRPC BindSubjectPrincipal RPC and
	// the MCP `ontology` tool (op bind_principal).
	BindSubjectPrincipal(ctx context.Context, req BindSubjectPrincipalRequest) (BindSubjectPrincipalResult, error)

	// PlanOntology reports what a set of changes to the tenant ontology
	// (retire, rename, move, edit, delete of an entry) would do to what rests
	// on it, before any is made (RFC GQ P1): per change a risk class and a
	// count of each kind of dependent across the tenant scope and every user
	// and agent scope of the tenant, plus the issues of the ontology as it
	// would read after them and a fingerprint of the ontology it was computed
	// against. It writes nothing.
	//
	// Operator-only on every transport, as MergeSubjects: the counts cover the
	// whole tenant, so a member never sees them. Sample ids come from the
	// tenant scope only. Errors wrap the ErrOntologyPlan* sentinels;
	// OntologyPlanCode names them. Reachable via POST /v1/_ontology/plan.
	PlanOntology(ctx context.Context, req PlanOntologyRequest) (PlanOntologyResult, error)

	// ListOntologyReleases, GetOntologyRelease and DiffOntologyReleases read
	// the tenant ontology's releases (RFC GQ P3): the copies taken on confirm
	// and on each applied change, the newest 50 kept. Diff compares two
	// releases, or one with the ontology in force, entry by entry. They write
	// nothing.
	//
	// Operator-only on every transport, as PlanOntology: a release keeps the
	// ontology's text after an edit or an erasure removed it, so a member
	// never reads one. Errors wrap the ErrOntologyRelease* sentinels;
	// OntologyReleaseCode names them. Reachable via GET
	// /v1/_ontology/releases, /v1/_ontology/releases/{seq} and
	// /v1/_ontology/releases/diff.
	ListOntologyReleases(ctx context.Context, req ListOntologyReleasesRequest) (ListOntologyReleasesResult, error)
	GetOntologyRelease(ctx context.Context, req GetOntologyReleaseRequest) (GetOntologyReleaseResult, error)
	DiffOntologyReleases(ctx context.Context, req DiffOntologyReleasesRequest) (DiffOntologyReleasesResult, error)

	// GetOntologyJob reads the tenant's ontology job (RFC GQ P5): the class
	// rename or concept re-tag carrying a change through stored rows — the
	// unfinished one, else the one updated last — and writes nothing.
	// ResumeOntologyJob gives the unfinished job one slice of work under the
	// ontology rename lease, as the next rename would. Operator-only on every
	// transport. Errors wrap the ErrOntologyJob* sentinels; OntologyJobCode
	// names them. Reachable via GET /v1/_ontology/job and POST
	// /v1/_ontology/job/resume.
	GetOntologyJob(ctx context.Context, req GetOntologyJobRequest) (OntologyJobResult, error)
	ResumeOntologyJob(ctx context.Context, req ResumeOntologyJobRequest) (OntologyJobResult, error)

	// RefitLensMap refits one lens's map of the tenant's documents now and
	// places the documents on it (RFC HU P6): the projection sweeper's pass for
	// that lens, with the fit forced. Operator-only on every transport. Errors
	// wrap the ErrLensMap* sentinels and ErrLensUnavailable; LensMapCode names
	// them. Reachable via POST /v1/_ontology/lenses/refit.
	RefitLensMap(ctx context.Context, req RefitLensMapRequest) (RefitLensMapResult, error)

	// ApplyOntologyRollback applies the plan of rolling the tenant ontology
	// back to a release (RFC GQ P5.7): it plans {op: release, seq} again,
	// refuses unless the request carries that plan's fingerprint, and makes
	// the writes through the ontology's own guards. Operator-only on every
	// transport. A rollback that did not complete is an
	// *OntologyRollbackRefusal; the plan's own refusals wrap the
	// ErrOntologyPlan* sentinels. Reachable via POST /v1/_ontology/rollback.
	ApplyOntologyRollback(ctx context.Context, req ApplyOntologyRollbackRequest) (ApplyOntologyRollbackResult, error)

	// MoveOntologyScheme moves a scheme's concepts into a scheme document, or
	// back into the ontology document, keeping every chunk id (RFC GM P1.5
	// PR7). It plans {op: move_scheme} again and refuses unless the request
	// carries that plan's fingerprint. Operator-only on every transport. A
	// refused move is an *OntologySchemeMoveRefusal; the plan's own refusals
	// wrap the ErrOntologyPlan* sentinels. Reachable via POST
	// /v1/_ontology/schemes/move.
	MoveOntologyScheme(ctx context.Context, req MoveOntologySchemeRequest) (MoveOntologySchemeResult, error)

	// OntologySchemeTree reads one level of a scheme of the tenant's confirmed
	// ontology as a document tree (RFC HU P1): the node's narrower concepts with
	// their member counts, and its own member documents, paged; or the scheme's
	// unplaced documents. Every count and row is over the documents the caller may
	// read. Open to members, as GET /v1/_ontology is. A refused read is an
	// *OntologySchemeTreeRefusal. Reachable via GET /v1/_ontology/schemes/tree.
	OntologySchemeTree(ctx context.Context, req OntologySchemeTreeRequest) (OntologySchemeTreeResult, error)

	// OntologyPlacements adds, removes and moves documents' placements under the
	// concepts of one scheme of the tenant's confirmed ontology, in bulk (RFC HU P3):
	// up to 500 changes, each made or refused on its own, with a dry run. An
	// operator's write: an admin or a tenant operator, off the run plane. A refused
	// call is an *OntologyPlacementsRefusal. Reachable via POST
	// /v1/_ontology/placements.
	OntologyPlacements(ctx context.Context, req OntologyPlacementsRequest) (OntologyPlacementsResult, error)

	// CreateOntologySchemeDocument gives an empty scheme of the tenant ontology
	// a scheme document (RFC GM P1.5, plan question 3): it creates an empty
	// tenant document and writes `@document <id>` into the scheme's entry
	// through the ontology's own guards (the plan gate, the lock, the
	// peer-binding refusal), deleting the document again when that write is
	// refused. Operator-only on every transport. A refused call is an
	// *OntologySchemeDocumentRefusal and left no document. Reachable via POST
	// /v1/_ontology/schemes/document.
	CreateOntologySchemeDocument(ctx context.Context, req CreateOntologySchemeDocumentRequest) (CreateOntologySchemeDocumentResult, error)

	// AcceptOntologyChange accepts an open change or retire proposal of the
	// tenant ontology (RFC GQ P4.2, its transports in P7.5): the change is
	// applied to the entry it names through the ontology's own guards,
	// refused unless the request carries a current plan's fingerprint when
	// the plan classes it destroys or stales. A scheme proposal (a whole
	// scheme, a concept carrying structured directives, an import) is
	// accepted with its concepts as HTTP's accept does (RFC HU P6), answering
	// SchemeAccepted. Operator-only on every transport. A proposal of another
	// kind (an add, a subject) is refused (AcceptNotAChange).
	// An accept that did not complete is an *OntologyAcceptRefusal; the
	// plan's own refusals wrap the ErrOntologyPlan* sentinels. Reachable via
	// POST /v1/_ontology/proposals (action accept).
	AcceptOntologyChange(ctx context.Context, req AcceptOntologyChangeRequest) (AcceptOntologyChangeResult, error)

	// ListReviewQueue lists a document scope's statements awaiting review
	// (status proposed unless the filter names another), narrowed by the queue
	// filters, or with req.Summarize their counts grouped by kind × method ×
	// the from-document's path prefix × judge verdict. Rows the caller may not
	// read are left out, never counted. Open to an admin, a tenant operator and
	// a non-isolated member; refused to an isolated user and to a token held to
	// the run plane. Reachable via GET /v1/_statements/review, the gRPC
	// ListReviewQueue RPC and the MCP `review` tool (op queue).
	ListReviewQueue(ctx context.Context, req ListReviewQueueRequest) (ListReviewQueueResult, error)

	// RuleStatements accepts or rejects proposed statements in bulk, by ids or
	// by a queue filter, at most 1000 per call. A dry run (the default) counts
	// and samples; the real call needs ExpectCount equal to the current match
	// count, rules each statement as accept_statement / reject_statement would,
	// records the ruling (ruled_by bulk:<ruling id>) and is audited. One failure
	// does not stop the rest. Action demote takes live asserted statements
	// back to proposed instead (RFC GM D17), an operator's alone, leaving a
	// statement a person wrote or an operator ruled on; it is not reverted.
	//
	// Who may rule: an admin or a tenant operator (holding write on each
	// statement's from-document), or a member holding the ACL `review` grant on
	// it. A statement the caller may not rule on is skipped and only counted.
	// Errors wrap the ErrStatementReview* sentinels; StatementReviewCode names
	// them. Reachable via POST /v1/_statements/rule, the gRPC RuleStatements
	// RPC and the MCP `review` tool (op rule).
	RuleStatements(ctx context.Context, req RuleStatementsRequest) (RuleStatementsResult, error)

	// RevertRuling returns each statement a bulk ruling ruled to the status it
	// had before, when nothing has changed it since (no new evidence, no
	// maintenance, no later ruling); a rejection's tombstone is lifted. Changed
	// statements are reported and left. Audited. Same authority as
	// RuleStatements, asked of each statement. Reachable via POST
	// /v1/_statements/revert, the gRPC RevertRuling RPC and the MCP `review`
	// tool (op revert).
	RevertRuling(ctx context.Context, req RevertRulingRequest) (RevertRulingResult, error)

	// ListRulings pages a document scope's bulk rulings and their reverts,
	// newest first (limit 20 by default, at most 100), so an undo can be found
	// after the ruling's own answer is gone. An operator sees every ruling of
	// the scope; a member only the ones it made. Each carries its action,
	// who ruled, the reason, the counts and what it selected — the filter, or
	// how many ids, never the ids. Same callers as ListReviewQueue. Reachable
	// via GET /v1/_statements/rulings, the gRPC ListRulings RPC and the MCP
	// `review` tool (op rulings).
	//
	// Every review call takes ScopeID with scope user: an admin, or a tenant
	// operator within its own tenant, may name another subject's user scope;
	// a member naming another, or a tenant operator naming another tenant,
	// is refused (forbidden).
	ListRulings(ctx context.Context, req ListRulingsRequest) (ListRulingsResult, error)

	// ApplyReviewPolicy runs the tenant's review policy (the ontology's Review
	// section, or the policy @auto_assert implies) over the proposals already
	// in the queue, narrowed by an optional queue filter. A dry run (the
	// default) counts what each rule would do and samples it; the real call
	// needs ExpectCount equal to the current match count, rules at most 1000
	// statements as RuleStatements would, as ONE ruling (each statement
	// recording ruled_by policy:<rule>@<ontology version>, undone together by
	// RevertRuling), marks those routed to the judge, and is audited.
	//
	// For an admin or a tenant operator only (holding write on each
	// statement's from-document); a member is refused even with the `review`
	// grant: applying the policy is the operator's act. Errors wrap the
	// ErrStatementReview* sentinels. Reachable via POST
	// /v1/_statements/apply_policy, the gRPC ApplyReviewPolicy RPC and the MCP
	// `review` tool (op apply_policy).
	ApplyReviewPolicy(ctx context.Context, req ApplyReviewPolicyRequest) (ApplyReviewPolicyResult, error)

	// ReplaySession copies a SOURCE session's transcript into a NEW session bound
	// to a (possibly different) target agent, so that agent continues from the
	// same context — mirrors POST /v1/sessions/{id}/replay. Provider-specific
	// reasoning is stripped so the carried history is safe to replay under a
	// different-provider target; `compress` collapses it to a summary + recent
	// tail. The new session is durable — continue it via the normal messages
	// endpoint and the seeded context replays automatically. A cross-tenant or
	// missing source is an opaque not-found.
	ReplaySession(ctx context.Context, req ReplaySessionRequest) (ReplaySessionResult, error)

	// ListRuns enumerates runs matching the filter. Mirrors
	// GET /v1/runs (with optional user_id / status filters).
	ListRuns(ctx context.Context, filter ListRunsFilter) ([]Run, error)

	// ListWalkRuns lists one team walk's runs — its own run and every member
	// it spawned, oldest first, a page at a time — mirroring GET
	// /v1/runs?walk_id=. cursor is "" or a previous page's NextCursor. A walk
	// the caller cannot read is the same not-found an unknown one is.
	ListWalkRuns(ctx context.Context, walkID string, limit int, cursor string) (WalkRuns, error)
	// ListChildRuns lists one run's direct children, of every status, oldest
	// first, a page at a time: the connector side of GET
	// /v1/runs?parent_run_id=. Not the run itself and not its grandchildren.
	// cursor is "" or a previous page's NextCursor. A parent the caller cannot
	// read is *store.ErrNotFound, as an unknown one is.
	ListChildRuns(ctx context.Context, parentRunID string, limit int, cursor string) (WalkRuns, error)
	// ListWalks lists team walks' own runs, newest first, a page at a time: the
	// connector side of GET /v1/walks. It returns the walks the caller may read
	// among those the filter matches; a page can be short, or empty, with a
	// NextCursor that goes on. A bad filter is ErrInvalidWalkFilter, a foreign
	// cursor store.ErrInvalidRunCursor.
	ListWalks(ctx context.Context, f WalkFilter) (WalkRuns, error)
	// ListWalkSteps reads what happened at each step of one team walk, in the
	// order the steps ended: the connector side of GET /v1/walks/{id}/steps.
	// limit 0 = the default; cursor is "" or a previous page's NextCursor. A
	// malformed argument is ErrInvalidWalkSteps, a walk the caller cannot read
	// *store.ErrNotFound, as an unknown one is, and a page of a colleague's walk
	// that cannot be recorded ErrAuditUnavailable.
	ListWalkSteps(ctx context.Context, walkID string, limit int, cursor string) (WalkSteps, error)

	// --- Agent management ---

	// RegisterAgent adds a dynamic agent that survives until its TTL
	// expires (or until UnregisterAgent is called). Returns the
	// effective AgentDescriptor — note tools may have been
	// stripped if Write/Edit/Workspace were requested without the
	// LOOMCYCLE_MCP_ALLOW_PRIVILEGED_TOOLS opt-in.
	RegisterAgent(ctx context.Context, req RegisterAgentRequest) (AgentDescriptor, error)

	// UnregisterAgent removes a dynamic agent immediately. Returns
	// nil if the agent didn't exist (idempotent). Cannot unregister
	// static agents declared in YAML — that returns an error.
	UnregisterAgent(ctx context.Context, name string) error

	// ListAgents returns all known agents — both static (from
	// cfg.Agents / discovery) and dynamic (TTL-active rows from
	// dynamic_agents). includeDynamic=false returns only static.
	ListAgents(ctx context.Context, includeDynamic bool) ([]AgentDescriptor, error)

	// --- Builtin tool invocations ---
	//
	// Each builtin's discriminated-op input shape stays the authority
	// for inner-op validation. The connector passes raw JSON through
	// to tool.Execute; the result Text is the model-facing payload
	// (typically JSON for builtin tools). Transport adapters wrap
	// (text, is_error) in their wire-shape (e.g. MCP's content+isError).
	//
	// Operator-level ctx is the responsibility of the TRANSPORT adapter
	// (MCP / gRPC / future CLI), NOT the connector. The connector is
	// intentionally policy-agnostic — the caller attaches the right
	// memory_scopes / channel ACL / evaluation / agent_def / history
	// policy on ctx BEFORE calling, otherwise the underlying tools
	// return default-deny refusals (every op fails).
	//
	// See internal/api/mcp/context.go (operatorCtx) for the MCP
	// transport's policy-enrichment helper. Future gRPC/CLI transports
	// that surface builtin tools directly will need their own
	// equivalent — the gRPC server today only exposes run-lifecycle
	// RPCs through Connector, so the issue doesn't arise there.

	Memory(ctx context.Context, input json.RawMessage) (ToolResult, error)
	Channel(ctx context.Context, input json.RawMessage) (ToolResult, error)
	AgentDef(ctx context.Context, input json.RawMessage) (ToolResult, error)
	SkillDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// TeamDef — RFC AP team-workflow substrate. Op-discriminated (create /
	// fork / get / list / promote / retire / verify). The definition is a
	// teamgraph state-machine (states + transitions), validated before any
	// write; an invalid graph is refused and persists nothing. TENANT-CONFINED
	// (ScopeTenant, like SkillDef): the tool stamps the caller's authoritative
	// tenant + opaque-404s cross-tenant. Reachable via POST /v1/_teamdef admin
	// endpoint + the LoomCycle MCP meta-tool `teamdef` (gRPC + adapter twins
	// deferred to a follow-up). All dispatch through this single method.
	TeamDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// HookDef — reusable hook definitions. Op-discriminated (create / fork /
	// get / list / promote / retire / verify / delete). Tenant-confined like
	// AgentDef: the tool stamps the caller's authoritative tenant and hides
	// another tenant's defs as not found. Reachable via POST /v1/_hookdef, the
	// MCP meta-tool `hookdef`, the gRPC HookDef RPC and the adapters — all
	// through this one method. Never an agent tool.
	HookDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	Evaluation(ctx context.Context, input json.RawMessage) (ToolResult, error)
	Context(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// Path — RFC AL Unix-like VFS over the dirents runtime-store table.
	// Op-discriminated (resolve / ls / stat / mkdir / mv / rm). Scope-aware
	// (agent / user / tenant) and tenant-isolated; gated purely by the
	// agent's tools (a dirent is a name, not an authority grant — no
	// separate scope policy). Reachable via POST /v1/_path, the gRPC Path RPC,
	// the LoomCycle MCP meta-tool `path`, and the TS/Python adapters'
	// client.path() — all dispatch through this single Connector method.
	Path(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// Document — RFC AK chunked-graph documents. Op-discriminated (13 ops:
	// document/chunk lifecycle, edges, query_chunks, type defs). Scope-aware
	// (agent / user / tenant) and tenant-isolated via the SQL Memory
	// scope key; gated by the agent's tools. Requires SQL Memory.
	// Reachable via POST /v1/_document, the gRPC Document RPC, the LoomCycle
	// MCP meta-tool `document`, and the TS/Python adapters' client.document()
	// — all dispatch through this single Connector method.
	Document(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// History — RFC BE browse/search/annotate past chats (a chat = a session).
	// Op-discriminated (list / get / search / rename / annotate / pin /
	// archive). Owner-scope-aware (self / user / tenant / global) with the
	// owner resolved server-side from the run identity; every by-id read folds a
	// cross-scope row to an opaque not-found and `global` is admin-only.
	// Reachable via POST /v1/_history, the LoomCycle MCP meta-tool `history`,
	// and (in a later PR) the gRPC RPC + TS/Python adapters — all dispatch
	// through this single Connector method.
	History(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// Identity — the read-only directory of the caller's tenant, the in-run
	// Identity tool's ops (profile / user / users / group / groups / can /
	// explain / held / whoami) for the principal on ctx. The tenant and the
	// grants come from the principal, never the input. What the LoomCycle MCP
	// meta-tool `identity` calls.
	Identity(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// Decision — ask one of the operator's decision models typed questions
	// (choice / noul / score) about a piece of state, from OUTSIDE a run. One
	// operation, no op field; input and output are the in-run `Decision`
	// tool's. It is the one path for a decision with no run behind it: the
	// caller is the principal on ctx, which decides whether the operator's
	// provider key may be spent, whose budget is checked before the call and
	// who the tokens are charged to after it. A caller at a hard budget gets a
	// *TokenLimitError and no call. Reachable via POST /v1/_decide, the gRPC
	// Decide RPC and the LoomCycle MCP meta-tool `decision`.
	Decision(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// DecisionModels lists the decision models and the default. ok is false on
	// a deployment that declares none.
	DecisionModels(ctx context.Context) (list DecisionModelList, ok bool)

	// Calc evaluates an expression for a caller outside any run, with the
	// in-run `Calc` tool's input (expr, vars, digits, seed), output and
	// refusals. It is a pure function: no tenant data is read or written.
	// Each call takes one unit from the calling principal's run rate, as
	// Crypto does; a refused rate is an error matching runner.ErrRateLimited.
	// Reachable via the LoomCycle MCP meta-tool `calc`.
	Calc(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// PutInboxFile keeps a file the caller sends in the inbox of a run it
	// owns (RFC HE F1): only the run's owner or an admin, only while the run
	// is live and in this process, under the client put cap and the tree's
	// inbox quota, with nothing partial kept. The kept file's record says
	// origin client and who put it; the put is audited (run_inbox_put)
	// without the file's name. A refusal is an *InboxPutError. Reachable via
	// PUT /v1/runs/{run_id}/inbox/{name} and the gRPC PutInboxFile RPC.
	PutInboxFile(ctx context.Context, req InboxPutRequest) (InboxPutResult, error)

	// DownloadRunInboxFile opens one file of the inbox of a run the caller
	// may read, as GET /v1/runs/{run_id}/inbox/{path...} serves it: the same
	// gate, the same not-found, the same type and origin. A refusal is a
	// *FileDownloadError. Reachable via that route and the gRPC
	// DownloadRunInboxFile RPC (RFC HS P4).
	DownloadRunInboxFile(ctx context.Context, req FileDownloadRequest) (*FileDownload, error)

	// DownloadVolumeFile opens one file of a named volume for its writer or
	// an operator (RFC HS S2), as GET /v1/volumes/{volume}/files/{path...}
	// serves it, and asks the caller's access rules read volume:<name> first
	// (the route's own gate asks that over HTTP). Every refusal of the file
	// is the one opaque not-found; the download is audited
	// (volume_file_downloaded) or refused. A refusal is a *FileDownloadError.
	// Reachable via that route and the gRPC DownloadVolumeFile RPC.
	DownloadVolumeFile(ctx context.Context, req FileDownloadRequest) (*FileDownload, error)

	// Workspace runs the in-run `Workspace` tool for a caller outside any
	// run, with its input and output (RFC GW D35). The workspaces belong to
	// the calling principal's token identity, its tenant and subject, not to
	// a run; they are released when the principal releases them, when idle
	// or old past the operator's bounds, or when the opening token ends. Off
	// unless the operator sets workspace.mcp.enabled; the principal needs a
	// tenant, a subject and runs:create, and each call takes one unit of its
	// run rate. Reachable via the LoomCycle MCP meta-tool `workspace`.
	Workspace(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// MCPServerDef — v0.9.x dynamic MCP server registration substrate.
	// Op-discriminated (create / fork / get / list / promote / retire
	// / rediscover / verify). Operator-admin-only: NOT auto-attached
	// to any agent's per-run dispatcher. Reachable via the
	// POST /v1/_mcpserverdef admin endpoint, the LoomCycle MCP
	// meta-tool `mcpserverdef`, the gRPC MCPServerDef RPC, and the
	// TS adapter's client.mcpServerDef() method — all four dispatch
	// through this single Connector method.
	MCPServerDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// ScheduleDef — v1.x dynamic scheduled-runs registration substrate.
	// Op-discriminated (create / fork / get / list / retire). Operator-
	// admin-only: NOT auto-attached to every agent's per-run dispatcher.
	// Reachable via POST /v1/_scheduledef admin endpoint, the LoomCycle
	// MCP meta-tool `scheduledef`, the gRPC ScheduleDef RPC, and the TS
	// adapter's client.scheduleDef() method — all four dispatch through
	// this single Connector method.
	ScheduleDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// A2AServerCardDef — v1.x RFC G dynamic A2A-server-card registration
	// substrate. Op-discriminated (create / fork / get / list / retire).
	// Operator-admin-only: NOT auto-attached to every agent's per-run
	// dispatcher. Reachable via POST /v1/_a2aservercarddef admin endpoint,
	// the LoomCycle MCP meta-tool `a2aservercarddef`, the gRPC
	// A2AServerCardDef RPC, and the TS adapter's client.a2aServerCardDef()
	// method — all four dispatch through this single Connector method.
	A2AServerCardDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// A2AAgentDef — v1.x RFC G dynamic A2A-agent registration substrate.
	// Op-discriminated (create / fork / get / list / retire). Same
	// operator-admin-only posture as A2AServerCardDef. Reachable via
	// POST /v1/_a2aagentdef admin endpoint, the LoomCycle MCP meta-tool
	// `a2aagentdef`, the gRPC A2AAgentDef RPC, and the TS adapter's
	// client.a2aAgentDef() method — all four dispatch through this single
	// Connector method.
	A2AAgentDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// WebhookDef — v1.x RFC H inbound-webhook registration substrate.
	// Op-discriminated (create / fork / get / list / retire). Same
	// operator-admin-only posture as A2AAgentDef. Reachable via
	// POST /v1/_webhookdef admin endpoint, the LoomCycle MCP meta-tool
	// `webhookdef`, the gRPC WebhookDef RPC, and the TS adapter's
	// client.webhookDef() method — all four dispatch through this single
	// Connector method.
	WebhookDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// MemoryBackendDef — RFC I MR-3a memory-backend registration
	// substrate. Op-discriminated (create / fork / get / list / retire).
	// Same operator-admin-only posture as WebhookDef. Reachable via
	// POST /v1/_memorybackenddef admin endpoint, the LoomCycle MCP
	// meta-tool `memorybackenddef`, the gRPC MemoryBackendDef RPC, and
	// the TS adapter's client.memoryBackendDef() method — all four
	// dispatch through this single Connector method.
	MemoryBackendDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// DocumentSourceDef — RFC CE remote-document-source registration
	// substrate. Op-discriminated (create / fork / get / list / retire).
	// Same operator-admin-only posture as MemoryBackendDef. Reachable via
	// POST /v1/_documentsourcedef, the LoomCycle MCP meta-tool
	// `documentsourcedef`, the gRPC DocumentSourceDef RPC, and the TS
	// adapter's client.documentSourceDef() method — all four dispatch
	// through this single Connector method. Consumed by the Document tool's
	// set_remote/sync (runtime-authored peer document sources).
	DocumentSourceDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// ClientDef — RFC FL P0b runtime app clients: the OAuth clients that sign
	// people in through this server's gates. One implementation behind POST
	// /v1/_clientdef, the MCP `clientdef` tool and the gRPC ClientDef RPC; it
	// reads the caller's principal from ctx (admin: any tenant; a tenant
	// operator: its own) and nothing else.
	ClientDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// OperatorTokenDef — RFC L OSS multi-tenant authorization. Mints,
	// rotates, retires, and inspects the bearer tokens that replace the
	// single LOOMCYCLE_AUTH_TOKEN shared secret, each bound to an
	// authoritative principal (tenant + subject + scopes). Op-discriminated
	// (create / rotate / retire / get / list). OPERATOR-ADMIN only.
	// Reachable via POST /v1/_operatortokendef, the gRPC OperatorTokenDef
	// RPC, the LoomCycle MCP meta-tool `operatortokendef`, and the TS
	// adapter's client.operatorTokenDef() — all dispatch through here.
	OperatorTokenDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// VolumeDef — RFC AH dynamic filesystem-volume substrate.
	// Op-discriminated (create / get / list / delete / purge — flat, NOT the
	// content-addressed retire/promote/fork of the families above, because a
	// volume points at mutable on-disk state). TENANT-CONFINED (ScopeTenant,
	// like AgentDef/SkillDef — not operator-admin-only): the tool stamps the
	// caller's authoritative tenant + opaque-404s cross-tenant. Reachable via
	// POST /v1/_volumedef admin endpoint, the gRPC VolumeDef RPC, the LoomCycle
	// MCP meta-tool `volumedef`, and the TS adapter's client.volumeDef() — all
	// dispatch through this single Connector method.
	VolumeDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// DesignSystemDef — RFC HM Amendment 4 §A4.9: a tenant's stored FluidUI
	// design systems, versioned like SkillDef (create / fork / get / list /
	// retire / promote, plus a read-only check). TENANT-CONFINED
	// (ScopeTenant): the tool stamps the caller's authoritative tenant and
	// reads another tenant's version as not found. Reachable via POST
	// /v1/_designsystemdef, the gRPC DesignSystemDef RPC, the MCP meta-tool
	// `designsystemdef` and the adapters.
	DesignSystemDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// FontDef — RFC HM Amendment 5 §A5.1: a tenant's own WOFF2 font families,
	// versioned like DesignSystemDef (create / fork / get / list / retire /
	// promote, plus face to read one stored face file). TENANT-CONFINED
	// (ScopeTenant) and NOT an in-run tool: no agent may upload a font (D25).
	// The tool stamps the caller's authoritative tenant and reads another
	// tenant's version or face hash as not found. Reachable via POST
	// /v1/_fontdef, the gRPC FontDef RPC, the MCP meta-tool `fontdef` and the
	// TS adapter.
	FontDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// EgressRouteDef — RFC GW P4: the egress routes a tenant writes for its
	// workspaces. Op-discriminated (create / get / list / delete), flat like
	// VolumeDef. TENANT-CONFINED (ScopeTenant) and NOT an in-run tool: no agent
	// may widen its own way out. Reachable via POST /v1/_egressroutedef, the
	// gRPC EgressRouteDef RPC, the MCP meta-tool `egressroutedef` and the
	// adapters — all dispatch through this single Connector method.
	EgressRouteDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// OutboundWebhookDef — RFC HX P1: the outbound webhooks a tenant's agents
	// may call through the Webhook tool, owned at tenant or user level.
	// Op-discriminated (create / fork / get / list / promote / retire /
	// delete). TENANT-CONFINED (ScopeTenant) and NOT an in-run tool: a
	// definition says where a stored credential is sent. Reachable via POST
	// /v1/_outboundwebhookdef, the gRPC OutboundWebhookDef RPC, the MCP
	// meta-tool `outboundwebhookdef` and the adapters.
	OutboundWebhookDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// CredentialDef — RFC AR secure per-tenant credential store. Op-discriminated
	// (create / get / list / delete). TENANT-CONFINED (ScopeTenant): the tool
	// stamps the caller's authoritative tenant, and for scope=user the caller's
	// OWN subject (per-user tokens). get/list return metadata only — never a
	// secret. Reachable via the MCP meta-tool `credentialdef` and in-band
	// (tools:[CredentialDef]); dispatches through this single method.
	CredentialDef(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// Crypto runs one Crypto-tool operation for an operator or service outside
	// any run (encrypt, decrypt, sign, verify, MAC, TOTP, hash, random), with
	// the same input, envelope and errors as the in-run tool. The caller's
	// principal decides everything: its tenant's keys and its own subject's
	// user keys, never an agent's; an admin may name another tenant with a
	// top-level "tenant". Each call takes one from the token's rate, not a
	// run's op budget. A refused rate is an error matching
	// runner.ErrRateLimited. Reachable via POST /v1/_crypto, the gRPC Crypto
	// RPC and the MCP meta-tool `crypto`.
	Crypto(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// File runs one File-tool operation on the inbox of a run the caller may
	// read, from outside any run (RFC FF D16). The input is the File tool's,
	// plus "run_id"; the ops are stat, ls, extract, import, keep, rm and clear
	// (download and upload need a run's host policy, so they are refused). The
	// run is read through the same tenant and owner gate as get_run, and
	// another tenant's run is not found. import builds the Document in the
	// caller's own scopes, keep copies into a dynamic volume of the caller's
	// tenant, and extract, rm and clear change the run's inbox, so only the
	// run's owner or an admin may make them. Reachable via the MCP meta-tool
	// `file`.
	File(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// --- Access-control management (RFC EZ §3) ---
	//
	// GroupDef, AclDef, AclBinding and Authz are the op-dispatched twins of
	// the HTTP routes /v1/_groups*, /v1/_acldef*, /v1/_aclbinding* and
	// /v1/_authz/*. The input is the route's JSON body plus "op" (one of
	// ACLManagementOps) and, for an admin, a "tenant" focus; the result
	// text is the route's JSON body. One implementation serves every
	// transport, and it holds every gate itself — tenant confinement,
	// operator-only management, the per-op list check, the list lock on
	// bindings, groups and memberships, audit and cache invalidation — so no transport can reach the
	// logic around them. A call made from inside a run is refused: this is
	// an operator plane, never an agent's tool.
	GroupDef(ctx context.Context, input json.RawMessage) (ToolResult, error)
	AclDef(ctx context.Context, input json.RawMessage) (ToolResult, error)
	AclBinding(ctx context.Context, input json.RawMessage) (ToolResult, error)
	Authz(ctx context.Context, input json.RawMessage) (ToolResult, error)

	// --- Pause/Resume/Snapshot (real in v0.8.18) ---
	//
	// Wire shapes finalised v0.8.15. Real implementations landed in
	// v0.8.18 behind the same signatures. Per the locked RFC at
	// doc-internal/rfcs/pause-resume-snapshot.md.
	//
	// Error semantics: typed errors from errors.go let transports
	// map to protocol-specific status codes:
	//   ErrPauseNotConfigured     — 503 / Unavailable
	//   ErrAlreadyPausing         — 409 / FailedPrecondition
	//   ErrNotPaused              — 409 / FailedPrecondition
	//   ErrSnapshotNotFound       — 404 / NotFound
	//   ErrSnapshotTooLarge       — 413 / ResourceExhausted
	//   ErrSnapshotInProgress     — 409 / Aborted
	//   ErrSnapshotVersionTooNew  — 422 / FailedPrecondition
	//   ErrSnapshotVersionUnknown — 422 / FailedPrecondition

	PauseRuntime(ctx context.Context, timeoutMS int) (PauseResult, error)
	ResumeRuntime(ctx context.Context) (ResumeResult, error)
	GetRuntimeState(ctx context.Context) (RuntimeState, error)

	CreateSnapshot(ctx context.Context, req CreateSnapshotRequest) (SnapshotDescriptor, error)
	ListSnapshots(ctx context.Context) ([]SnapshotDescriptor, error)

	// GetSnapshot returns the full JSON envelope for a snapshot id —
	// distinct from ExportSnapshot, which is operator-facing "where
	// did this land on the host" semantics with a FilePath/Checksum.
	// Added in v0.8.18 (additive); transports map to GET /v1/_snapshots/{id}.
	GetSnapshot(ctx context.Context, snapshotID string) (SnapshotEnvelope, error)

	ExportSnapshot(ctx context.Context, snapshotID string) (ExportSnapshotResult, error)
	RestoreSnapshot(ctx context.Context, req RestoreSnapshotRequest) (RestoreSnapshotResult, error)
	DeleteSnapshot(ctx context.Context, snapshotID string) error

	// --- Resolver (operator re-probe; issue #88) ---
	//
	// ResolveProbe triggers an immediate, synchronous re-probe of every
	// configured provider and returns the refreshed availability matrix
	// — the operator escape hatch when a transient outage stalls every
	// provider and the runtime would otherwise 503 until the next
	// periodic probe. Transports map to POST /v1/_resolve/probe.
	//
	// Error semantics:
	//   ErrResolverUnavailable     — 503 / Unavailable (no resolver wired)
	//   ErrResolveProbeUnavailable — 503 / Unavailable (no probe loop wired)
	ResolveProbe(ctx context.Context) (ResolverMatrix, error)

	// --- Interruption (v0.8.16) ---

	// InterruptionResolve writes a resolution to a pending interrupt
	// row + wakes any blocked Interruption.ask waiter via the bus.
	// The LoomCycle MCP server's `interruption_resolve` meta-tool
	// surfaces this on its 21st tool slot so external orchestrators
	// (Claude Code, custom dashboards) can act as the answerer.
	//
	// The req payload is `kind`-discriminated; v0.8.16 supports only
	// kind=question with {answer, resolved_by?}. Future kinds slot
	// in as additional discriminator branches in the server-side
	// validator (closed enum: see doc-internal/rfcs/interruption-tool.md
	// §8).
	//
	// Returns ErrInterruptAlreadyTerminal-equivalent on conflict
	// (409 from the HTTP layer maps to this); ErrNotFound on a
	// missing interrupt_id; nil on success.
	InterruptionResolve(ctx context.Context, req InterruptionResolveRequest) (InterruptionResolveResult, error)

	// --- v0.9.x n8n RFC Phase 0 ---
	//
	// Two methods that surface the new HTTP endpoints (GET /v1/_channels
	// and GET /v1/users/{user_id}/agents/stream) to MCP + gRPC. Both
	// pure read paths; no business-logic divergence between transports.
	//
	// ListChannels is synchronous request/response — the operator
	// listing of declared channels with aggregate stats.
	//
	// StreamUserRunStates is the streaming counterpart to the SSE
	// endpoint. Visitor-pattern shape (callback per event) rather than
	// channel-return so the interface stays sync-style for transports
	// that don't natively stream (CLI's tabular output, future REST
	// long-poll). Visitors that return ErrStopStreaming exit cleanly;
	// other errors propagate. ctx cancel ends the stream with nil.
	//
	// Typed errors:
	//   ErrRunStateStreamUnavailable — runStateBus not wired on the
	//                                  underlying server (operator
	//                                  embedding skipped SetRunStateBus).
	//                                  Transports: Unavailable.

	ListChannels(ctx context.Context) (ListChannelsResponse, error)
	StreamUserRunStates(ctx context.Context, req StreamUserRunStatesRequest, visit RunStateVisitor) error

	// StreamWalks streams the transitions of many team walks: those the caller
	// may read, by ListWalks' rule, narrowed by label and team. The caller's
	// authority comes from the principal on ctx. Ends like StreamUserRunStates.
	//
	// Typed errors:
	//   ErrRunStateStreamUnavailable — as for StreamUserRunStates.
	//   ErrInvalidWalkFilter         — before the first frame. Bad request.
	StreamWalks(ctx context.Context, req WalkStreamRequest, visit WalkStreamVisitor) error

	// --- RFC AI interactive sessions ---
	//
	// SteerRun pushes an operator steering message into a LIVE interactive run
	// (one parked at end_turn, or mid-turn — drained at the next iteration
	// boundary). `source` is the auth-boundary-resolved origin ("api"|"webui"),
	// stamped by the caller, NOT wire-trusted. Cross-replica routing is
	// inherited from the underlying steer registry (a local miss delegates to
	// the cluster coordinator) — no extra work here. Tenant-ownership is gated:
	// a cross-tenant run is folded into ErrRunNotInFlight (opaque).
	// Reachable via POST /v1/runs/{run_id}/input + the gRPC RunInput RPC.
	//
	// Typed errors:
	//   ErrSteeringUnavailable — no steer registry wired. Transports: Unavailable.
	//   ErrRunNotInFlight      — no live run for run_id (or cross-tenant). NotFound.
	//   ErrRunQueued           — the run has not started. FailedPrecondition / 409.
	//   ErrSteerQueueFull      — the run's buffer is full. ResourceExhausted.
	//
	// sg carries what the turn says about the suggested next message shown at
	// the park (RFC IS): the operator took it, or wants none at the next park.
	SteerRun(ctx context.Context, runID, text, source string, sg SteerSuggestion) (delivered bool, err error)

	// SteerRunContent is SteerRun for a turn given as content blocks
	// (trusted-text and untrusted-block, RFC HE owner ruling 2026-11-24): each
	// untrusted-block reaches the model fenced exactly as one in a run's
	// prompt, so a client can hand a live run what a person attached without
	// it reading as the person's instructions. The same gates and typed errors
	// as SteerRun, plus a *SteerContentError for a turn that is not one
	// (InvalidArgument / 400). An image block is refused: images go in a run's
	// prompt. Reachable via POST /v1/runs/{run_id}/input with `content` and
	// the gRPC RunInput RPC's `content`.
	SteerRunContent(ctx context.Context, runID string, content []loop.PromptContentBlock, source string, sg SteerSuggestion) (delivered bool, err error)

	// RetuneRun changes a LIVE run's per-run overrides WITHOUT delivering a turn
	// — the canonical half of POST /v1/runs/{run_id}/retune and the RetuneRun
	// RPC.
	//
	// It exists as its own method because SteerRun requires text: a retune could
	// otherwise only ride an operator turn, so changing a parked chat's model
	// meant writing a message into the transcript that nobody wanted to send.
	//
	// The overrides select WITHIN what the agent's definition allows and cannot
	// widen it; one it forbids is REFUSED here rather than stored and discovered
	// on the next turn, so a stored record is always one the run could adopt.
	//
	// Typed errors:
	//   ErrRunNotInFlight — no live run for run_id, or cross-tenant. NotFound.
	//     Deliberately the same answer for both: run_ids are returned to callers
	//     and shown in the UI, so the gate must not become an existence oracle.
	//   ErrRunQueued — the caller's run has not started. FailedPrecondition / 409.
	RetuneRun(ctx context.Context, runID string, ov RunOverrides) error

	// StreamRunEvents tails a single run's persisted events to a visitor,
	// replaying from fromSeq and live-tailing — the streaming counterpart to
	// GET /v1/runs/{run_id}/stream. The operator's own turns are replayed too
	// (RFC AI self-sufficient re-attach), so a cold client reconstructs the
	// whole conversation. Exits nil when the run is terminal and drained, or
	// when ctx fires (a client disconnect does NOT stop an interactive run; a
	// PARKED run is non-terminal so the tail stays open). Visitors that return
	// ErrStopStreaming exit cleanly; other visitor errors propagate.
	// Tenant-ownership gated (cross-tenant → ErrRunNotInFlight, opaque).
	// Reachable via GET /v1/runs/{run_id}/stream + the gRPC StreamRun RPC.
	// A ctx carrying WithStreamReauth has its caller checked again while the
	// stream is open; one that lost its credential or its access to the run
	// ends the stream as a disconnect does (nil).
	//
	// Typed errors:
	//   ErrSteeringUnavailable — no persistence backend wired. Transports: Unavailable.
	//   ErrRunNotInFlight      — unknown or cross-tenant run_id. NotFound.
	StreamRunEvents(ctx context.Context, runID string, fromSeq int64, visit RunEventVisitor) error

	// --- RFC BH turn-scoped run control ---

	// CancelTurn stops the CURRENT turn of a LIVE interactive run (its in-flight
	// model generation + the tool calls it started) and parks it at
	// awaiting_input, session + transcript intact — NOT whole-run cancel. The
	// transport-agnostic core of POST /v1/runs/{run_id}/cancel; the gRPC
	// CancelTurn RPC dispatches through it, so the tenant-ownership gate and the
	// cross-replica owner-routing (local token, else the run's replica_id via the
	// turn-cancel registry) live in one place. On success returns (true, true).
	//
	// Typed errors:
	//   ErrTurnCancelUnavailable — no turn-cancel registry wired. Unavailable / 503.
	//   ErrRunNotInFlight        — no live/reachable run, or cross-tenant. NotFound / 404.
	//   ErrRunQueued             — the run has not started. FailedPrecondition / 409.
	//   ErrTurnNotMidTurn        — the run holds no armed turn. FailedPrecondition / 409.
	//   ErrTurnNotInteractive    — the run is not interactive. FailedPrecondition / 409.
	CancelTurn(ctx context.Context, runID, reason string) (stopped, parked bool, err error)

	// ReviewRun delivers an operator's verdict on a run held for review:
	// decision "approve" completes it on the held answer; "reject" with feedback
	// sends the feedback as its next user turn (it revises and is held again);
	// "reject" without feedback ends it rejected. The transport-agnostic core
	// of POST /v1/runs/{run_id}/review. `source` is resolved by the caller at
	// its auth boundary. An operator act only — never offered to an agent as a
	// tool, so an agent cannot approve its own answer.
	//
	// Typed errors:
	//   ErrSteeringUnavailable   — no steer registry / store. Unavailable / 503.
	//   ErrRunNotInFlight        — unknown, finished or cross-tenant. NotFound / 404.
	//   ErrRunNotHeld            — live but not held. FailedPrecondition / 409.
	//   ErrReviewRoundMismatch   — held at another round than the verdict names. FailedPrecondition / 409.
	//   ErrInvalidReviewDecision — another decision, feedback on an approval, or a negative round. InvalidArgument / 400.
	//   ErrSteerQueueFull        — the run's input queue is full. ResourceExhausted / 429.
	//
	// round is the round of the answer being ruled on, as awaiting_review and
	// the run read's held_review report it; a verdict for any other round is
	// refused. 0 rules on whatever is held.
	ReviewRun(ctx context.Context, runID, decision, feedback string, round int, source string) (delivered bool, err error)

	// ResolveInterrupt resolves a pending interruption — either an answer
	// (disposition "" / "answer") or a decline (disposition "declined", which
	// carries no answer and skips option validation so the agent proceeds). The
	// transport-agnostic core of POST /v1/runs/{run_id}/interrupts/{id}/resolve;
	// the gRPC ResolveInterrupt RPC dispatches through it. `resolvedBy` is
	// resolved at the caller's auth boundary (HTTP cookie→webui else api; gRPC
	// api). Returns the terminal status ("resolved" | "declined").
	//
	// act is a typed answer to a team walk's pause, in place of answer; the zero
	// value is none (AnswerForInterrupt).
	//
	// Distinct from the MCP-facing InterruptionResolve (which keeps its own
	// shipped wording + "mcp" attribution default). Typed errors are returned
	// wrapped via WithMessage so each transport maps the sentinel while
	// rendering the verbatim message:
	//   ErrInterruptStoreUnavailable       — no persistence. Unavailable / 503.
	//   ErrInterruptUnsupportedKind        — kind != question. InvalidArgument / 422.
	//   ErrInterruptUnsupportedDisposition — bad disposition. InvalidArgument / 422.
	//   ErrInterruptDeclineWithAnswer      — decline + answer. InvalidArgument / 422.
	//   ErrInterruptInvalidAnswer          — missing / out-of-options answer. InvalidArgument / 422.
	//   ErrInterruptNotFound               — unknown / wrong-run / cross-tenant. NotFound / 404.
	//   ErrInterruptAlreadyTerminal        — already terminal. FailedPrecondition / 409.
	//   ErrInterruptExpired                — TTL elapsed. FailedPrecondition / 410.
	ResolveInterrupt(ctx context.Context, runID, interruptID, kind, answer, resolvedBy, disposition string, act InterruptAction) (status string, err error)

	// Channel CRUD (v0.9.x): admin + per-user publish / subscribe /
	// peek / ack on operator-declared channels. Bearer-authed at the
	// HTTP transport boundary; scope + scope_id select the cursor
	// namespace (global = admin surface; user = per-end-user surface
	// via the /v1/users/{user_id}/channels/* route family). Mirrors
	// the in-band Channel tool's four ops by calling the SAME store
	// helpers — wire-surface parity for the n8n integration's
	// drop-in agentic-OS use case.
	//
	// SubscribeChannel returns a synchronous batch (long-poll up to
	// WaitMS, single round-trip). For a server-pushed stream use
	// StreamUserRunStates or rebuild via repeated SubscribeChannel
	// calls.
	//
	// Typed errors:
	//   ErrChannelNotDeclared  — channel name not in operator yaml.
	//                            Transports: NotFound.
	//   ErrChannelScopeInvalid — scope is not one of global/user.
	//                            Transports: InvalidArgument.
	//   ErrChannelCursorRegression — ack cursor is older than committed.
	//                            Transports: FailedPrecondition.
	PublishChannel(ctx context.Context, req ChannelPublishRequest) (ChannelPublishResult, error)
	SubscribeChannel(ctx context.Context, req ChannelSubscribeRequest) (ChannelSubscribeResult, error)
	PeekChannel(ctx context.Context, req ChannelPeekRequest) (ChannelPeekResult, error)
	AckChannel(ctx context.Context, req ChannelAckRequest) (ChannelAckResult, error)

	// ListTeamChannels / PeekTeamChannel read a team's OWN channels, which
	// the methods above refuse: such a channel is stored under a reserved
	// name nothing outside the team may address. These address it by team
	// and by the name the team gave it, for the person who runs the team:
	// the list carries each channel's definition and counts, the peek its
	// messages, without advancing any cursor. Neither writes.
	//
	// The caller's tenant must hold the team. A user-scoped channel is read
	// at the caller's own user unless the request names another and the
	// caller may read any user's channel.
	//
	// Typed errors: ErrTeamNotFound (NotFound), ErrTeamChannelNotDeclared
	// (NotFound), ErrTeamChannelUserRequired (InvalidArgument).
	ListTeamChannels(ctx context.Context, req TeamChannelsRequest) (TeamChannelsResponse, error)
	PeekTeamChannel(ctx context.Context, req TeamChannelPeekRequest) (TeamChannelPeekResult, error)

	// ReleaseTeamChannel hands the oldest held messages on one of a team's
	// own channels to the team's readers: the operator's half of a hold
	// there, addressed like the two reads above and bound by the same tenant
	// and user rules. It is the only thing an outside caller may change
	// about a team's channel, and it adds nothing to it: every message it
	// delivers is one the team itself wrote and its own definition held.
	//
	// Not gated on the channel still declaring hold, as ReleaseChannel is
	// not: a channel switched back to delivering can still have messages held
	// from before.
	//
	// Typed errors: those of the reads, and ErrTeamChannelBadCount
	// (InvalidArgument).
	ReleaseTeamChannel(ctx context.Context, req TeamChannelReleaseRequest) (TeamChannelReleaseResult, error)

	// AwaitChannels / BroadcastChannels (RFC S client twins) are the
	// fan-in / fan-out counterparts of the in-band Channel.await /
	// Channel.broadcast ops, exposed to wire callers so an external
	// orchestrator can join independent producers / ping N workers over
	// the SAME bus + store agents use. Operator-authed; Scope + ScopeID
	// apply to every channel in the set. AwaitChannels long-polls up to
	// WaitMS and is non-committing; BroadcastChannels is atomic at the
	// ACL pre-flight (one undeclared channel refuses the whole op).
	//
	// Typed errors: ErrChannelNotDeclared (NotFound), ErrChannelScopeInvalid
	// (InvalidArgument). A timeout is NOT an error — AwaitChannels returns
	// TimedOut:true with partials.
	AwaitChannels(ctx context.Context, req ChannelAwaitRequest) (ChannelAwaitResult, error)
	BroadcastChannels(ctx context.Context, req ChannelBroadcastRequest) (ChannelBroadcastResult, error)

	// Channel admin CRUD (v0.11.5): the runtime-declared substrate.
	// yaml-declared channels are static (immutable from the API);
	// runtime channels persist in the substrate `channels` table and
	// support Create / Update / Delete via the same Connector surface.
	//
	// Typed errors:
	//   ErrChannelYamlImmutable — name matches a yaml-declared channel;
	//                             the runtime CRUD layer refuses the
	//                             mutation. Transports: Conflict (409).
	//   ErrChannelAlreadyExists — Create called with a name that already
	//                             exists in the runtime table.
	//                             Transports: Conflict (409).
	//   ErrChannelNotFound       — Update/Delete called on a name that is
	//                             neither yaml-declared nor in the
	//                             runtime table. Transports: NotFound.
	CreateChannel(ctx context.Context, req ChannelCreateRequest) (ChannelDescriptor, error)
	UpdateChannel(ctx context.Context, name string, req ChannelUpdateRequest) (ChannelDescriptor, error)
	DeleteChannel(ctx context.Context, name string) error

	// PurgeChannel clears all buffered messages on a channel without
	// removing its definition or subscriber cursors. UNLIKE Create/
	// Update/Delete it is allowed on yaml-declared channels too —
	// draining the queue is not a definition mutation, and "clear a
	// yaml channel that filled with test traffic" was the F20 pain that
	// otherwise needed a raw DB delete. Returns ErrChannelNotFound when
	// the name is neither yaml-declared nor in the runtime table.
	PurgeChannel(ctx context.Context, name string) (ChannelPurgeResult, error)

	// ReleaseChannel hands the oldest Count held messages on a `hold:`
	// channel to its subscribers — the operator half of the breakpoint the
	// in-band Channel op=release gives agents. Releasing on a channel with
	// nothing held reports zero rather than failing: "advance the queue" is
	// a reasonable request even when the queue is empty.
	//
	// Typed errors: ErrChannelNotDeclared (NotFound), ErrChannelScopeInvalid
	// (InvalidArgument).
	ReleaseChannel(ctx context.Context, req ChannelReleaseRequest) (ChannelReleaseResult, error)

	// --- Instance configuration ---

	// Config returns the instance-configuration report — what this deployment is
	// and what it can do — mirroring GET /v1/config at the CALLER's disclosure
	// level, resolved from the principal in ctx.
	//
	// It returns the marshalled JSON rather than a Go struct, deliberately. The
	// report is a heterogeneous config document whose `features` values change
	// SHAPE by disclosure level (nested objects for an authenticated caller,
	// plain booleans for a public one), which no single Go type expresses
	// honestly. Every consumer is a JSON transport, so passing the bytes through
	// means the two transports cannot serialize the same report differently —
	// the same anti-drift reason the capability probe itself is shared.
	//
	// The public level is unreachable here: it requires an unauthenticated HTTP
	// read under LOOMCYCLE_PUBLIC_CONFIG, and every connector transport
	// authenticates first.
	Config(ctx context.Context) ([]byte, error)
}

// RunStateVisitor is the visitor callback for StreamUserRunStates.
// Return ErrStopStreaming to end the stream cleanly; any other
// non-nil error aborts the stream and propagates out of
// StreamUserRunStates.
type RunStateVisitor func(evt RunStateEvent) error

// RunEventVisitor is the visitor callback for StreamRunEvents (RFC AI) — one
// providers.Event per persisted run frame. Return ErrStopStreaming to end the
// tail cleanly; any other non-nil error aborts it and propagates out of
// StreamRunEvents.
type RunEventVisitor func(ev providers.Event) error

// InterruptionResolveRequest is the input to Connector.InterruptionResolve.
// AppSignIn is one live app sign-in: a person signed in to an app through
// loomcycle's OAuth authorization server. It carries no token material.
type AppSignIn struct {
	FamilyID string `json:"family_id"`
	ClientID string `json:"client_id"`
	// ClientName is the app's label, or its id when the app is gone from
	// the config and the store.
	ClientName string `json:"client_name"`
	// Gate is the sign-in gate the person signed in through.
	Gate       string    `json:"gate"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at"`
	// ExpiresAt is when the sign-in ends unless the app refreshes it: the
	// earlier of its idle and absolute expiry.
	ExpiresAt time.Time `json:"expires_at"`
}

type InterruptionResolveRequest struct {
	RunID       string `json:"run_id"`
	InterruptID string `json:"interrupt_id"`
	Kind        string `json:"kind"`        // "question" in v0.8.16; future: "pause" / "wait_until" / "approval"
	Answer      string `json:"answer"`      // for kind=question
	ResolvedBy  string `json:"resolved_by"` // operator attribution; default "mcp" when surfaced via LoomCycle MCP
	// A typed answer to a team walk's pause, in place of Answer.
	InterruptAction
}

// InterruptionResolveResult is what the resolve op returns. The
// terminal status is always "resolved" on success; failure modes
// surface as Go errors (typed where useful).
type InterruptionResolveResult struct {
	InterruptID string `json:"interrupt_id"`
	Status      string `json:"status"`
	ResolvedAt  string `json:"resolved_at"` // RFC3339Nano
}
