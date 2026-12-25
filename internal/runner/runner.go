// Package runner is the wire-agnostic seam between the HTTP+SSE
// surface (internal/api/http) and the gRPC surface
// (internal/api/grpc). Both wires translate their request shape into
// runner.RunInput and pass two callbacks (OnRegistered, OnEvent) into
// a Runner implementation. The actual loop driver lives on
// internal/api/http.Server (which satisfies Runner); main.go hands
// the same instance to both wire surfaces so a cancel issued via
// gRPC reaches a run started via HTTP and vice versa.
//
// This package owns:
//
//   - RunInput / RunCallbacks — the shared request and observation types.
//   - Sentinel errors — wire-agnostic error vocabulary that each
//     surface maps to its own status codes (HTTP 4xx/5xx vs gRPC codes).
//   - SessionLockMap — refcounted + GC-able per-session continuation
//     lock map. Lives here (not in internal/api/http) because both
//     wire surfaces target the same session_id, so a single lock map
//     coordinates concurrent continuations across wires.
//
// The actual Run method lives on the type satisfying the Runner
// interface — currently *internal/api/http.Server. Keeping the
// implementation in the http package avoids moving 500+ LOC of
// helpers (openOrCreateSessionAndRun, makeRecordingEmit,
// makeHeartbeat, finishRun*, replayTranscript) for what is, at the
// abstraction layer, just exposing a public method.
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Runner is the contract both wire surfaces depend on. internal/api/http
// satisfies it; internal/api/grpc holds a Runner reference and calls
// it from its Run / Continue stream handlers.
type Runner interface {
	// RunOnce drives one full agent run end-to-end. Returns nil on
	// successful completion (which may include the loop terminating
	// with status=failed; the wire surface decides whether the
	// stream conveys that). Returns one of the ErrFoo sentinels on a
	// setup-time failure; loop-internal errors are wrapped as
	// ErrInternal.
	//
	// The function blocks until the loop terminates. Caller's ctx
	// cancellation cascades into the loop ctx — except for a
	// RunInput.Detached run, which the caller's ctx ending leaves
	// running: RunOnce then returns nil and stops calling cb.
	RunOnce(ctx context.Context, in RunInput, cb RunCallbacks) error
}

// The values of RunInput.Admission (wire field `admission`).
const (
	// AdmissionWait queues a run that cannot start at once. The default.
	AdmissionWait = "wait"
	// AdmissionReject refuses it instead: ErrPerUserQuotaExhausted over the
	// user's cap, ErrBackpressure when no run slot is free.
	AdmissionReject = "reject"
)

// ValidAdmission reports whether v is an accepted `admission` value ("" is
// the default, wait).
func ValidAdmission(v string) bool {
	return v == "" || v == AdmissionWait || v == AdmissionReject
}

// HistoryPreloadOff is the one value of RunInput.HistoryPreload (wire field
// `history_preload`): this run starts without the agent's history preload.
const HistoryPreloadOff = "off"

// ValidHistoryPreload reports whether v is an accepted `history_preload`
// value ("" keeps the agent's).
func ValidHistoryPreload(v string) bool {
	return v == "" || v == HistoryPreloadOff
}

// Sentinel errors exported for wire-layer error-code mapping.
var (
	// ErrUnknownAgent — agent name not in the operator yaml.
	// Wire: HTTP 400 / gRPC InvalidArgument.
	ErrUnknownAgent = errors.New("unknown agent")
	// ErrAgentNotAllowed refuses a top-level run of an agent the caller's
	// token is not limited to (its restrictions list other agents). It is a
	// policy refusal, answered whether or not the agent exists.
	ErrAgentNotAllowed = errors.New("agent not allowed for this token")
	// ErrOverrideNotAllowed refuses a run request, or a retune, that sets a
	// per-run override that is locked: by the caller's token, or by the
	// agent's own definition (allow_overrides: false). Refused and never
	// dropped: a dropped override would hide a client that asked for it.
	ErrOverrideNotAllowed = errors.New("override not allowed")
	// ErrRetentionUnsupported refuses something a no-trace run cannot do,
	// because doing it would need the run's content stored: an interactive
	// run, a review hold, continuing or replaying its session, a walk.
	ErrRetentionUnsupported = errors.New("retention_none_unsupported")
	// ErrInvalidArgument — caller-supplied field failed validation.
	// Wire: HTTP 400 / gRPC InvalidArgument.
	ErrInvalidArgument = errors.New("invalid argument")
	// ErrUnknownProvider — agent's resolved provider isn't configured.
	// Wire: HTTP 400 / gRPC InvalidArgument.
	ErrUnknownProvider = errors.New("unknown provider")
	// ErrSessionRequired — caller asked for a session-bound action
	// but Store wasn't configured.
	// Wire: HTTP 400 / gRPC FailedPrecondition.
	ErrSessionRequired = errors.New("session-bound action requires store")
	// ErrSessionNotFound — caller-supplied session_id has no row.
	// Wire: HTTP 404 / gRPC NotFound.
	ErrSessionNotFound = errors.New("session not found")
	// ErrSessionBusy — another request is in flight on the same
	// session_id.
	// Wire: HTTP 409 / gRPC FailedPrecondition.
	ErrSessionBusy = errors.New("session busy")
	// ErrAgentIDInUse — caller-supplied agent_id is already mapped
	// to an active run.
	// Wire: HTTP 409 / gRPC AlreadyExists.
	ErrAgentIDInUse = errors.New("agent_id in use")
	// ErrBackpressure — concurrency semaphore rejected the run (global
	// queue full or timeout). Wire: HTTP 429 / gRPC ResourceExhausted.
	ErrBackpressure = errors.New("backpressure")
	// ErrPerUserQuotaExhausted — per-tenant fairness cap reached. The
	// run is otherwise valid but the user has hit their personal
	// active+queued ceiling. Distinct from ErrBackpressure because the
	// appropriate retry strategy differs — backpressure is operator-
	// wide load, per-user quota is "you specifically need to wait."
	// Wire: HTTP 429 + Retry-After: 5 / gRPC ResourceExhausted.
	// (v0.10.1)
	ErrPerUserQuotaExhausted = errors.New("per_user_quota_exhausted")
	// ErrRateLimited refuses a run start from a caller that is starting runs
	// faster than its rate allows. Unlike the concurrency refusals above it
	// is about how OFTEN, not how many at once; the answer says how long to
	// wait.
	ErrRateLimited = errors.New("rate_limited")

	// ErrRuntimePaused — a runtime-wide pause (POST /v1/_pause) is in
	// effect, so new runs are not admitted (RFC X / F41). The runtime is
	// quiescing for a snapshot; retry after resume. Wire: HTTP 503 / gRPC
	// Unavailable.
	ErrRuntimePaused = errors.New("runtime paused")
	// ErrReplicaIDClash — another process claimed this replica's
	// LOOMCYCLE_REPLICA_ID (coord.ErrReplicaTakenOver), so this process admits
	// no new run until it is restarted with a unique id; its runs in flight
	// finish. It wraps ErrRuntimePaused, so every surface refuses it as it
	// refuses a paused runtime (HTTP 503 / gRPC Unavailable / a fire that
	// does not count), but an operator resume does not clear it.
	ErrReplicaIDClash = fmt.Errorf("%w: another process claimed this replica's LOOMCYCLE_REPLICA_ID; this process admits no new runs until it is restarted with a unique id", ErrRuntimePaused)
	// ErrTokenLimitExceeded — a per-scope token budget's HARD ceiling is at/over
	// its month-to-date cap, so the run is refused at admission (RFC AW). The
	// operator/tenant/user has spent its monthly token budget; retry next month
	// or raise the limit. Wire: HTTP 429 / gRPC ResourceExhausted.
	ErrTokenLimitExceeded = errors.New("token_limit_exceeded")
	// ErrACLUnavailable — a run a trigger fired under its definition's owner
	// (RFC EZ §1.5) could not have that owner's access-control set compiled
	// (a store fault). It is refused rather than run without the set; nothing
	// is wrong with the request, so a retry may succeed. Wire: HTTP 503.
	ErrACLUnavailable = errors.New("acl_unavailable")
	// ErrInternal — unexpected error from store / loop / providers.
	// Wire: HTTP 500 / gRPC Internal.
	ErrInternal = errors.New("internal error")
	// ErrStreamingUnsupported — wire surface couldn't open a
	// streaming response (rare; HTTP-side ResponseWriter doesn't
	// implement Flusher). gRPC always supports streaming, so this
	// surfaces only on HTTP.
	// Wire: HTTP 500 / gRPC Internal.
	ErrStreamingUnsupported = errors.New("streaming unsupported")

	// ErrRunNotConfigured: a start of a configured run (RFC DI D5) found the
	// run no longer a draft — it has started already, or was discarded.
	ErrRunNotConfigured = errors.New("run is not configured")

	// ErrDraftChanged: a start of a configured run found its draft edited
	// after the start read it (while it waited for admission). Nothing ran;
	// the draft keeps the edit, and starting it again runs the edited draft.
	ErrDraftChanged = errors.New("the draft was edited while this start waited")
)

// ActsAsUser names the trigger that starts a run as its user, for the audit
// record of the run.
type ActsAsUser struct {
	// Trigger is "webhook:<name>".
	Trigger string
	// DefID is the definition's version; "" for operator yaml.
	DefID string
}

// RunInput is the unified input shape both wire surfaces translate
// into. Field semantics match POST /v1/runs (when SessionID is
// empty) and POST /v1/sessions/{id}/messages (when SessionID is
// non-empty). The continuation path ignores Agent and TenantID —
// they're derived from the existing session row.
type RunInput struct {
	// Retention is the run's retention mode: "" (stored as usual) or
	// retentionmode.None (content is delivered and stored nowhere). No wire
	// decoder sets it in this version.
	Retention string

	// Agent is the registered agent name. Required for fresh runs;
	// ignored for continuations (the session's stored agent is the
	// source of truth).
	Agent string

	// SessionID — empty starts a fresh session+run; non-empty
	// continues an existing session, replays its transcript, and
	// creates a new run inside it.
	SessionID string

	// TenantID is recorded on a fresh session. Ignored for continuations.
	TenantID string

	// Segments is the call's input prompt content. The caller does
	// NOT need to prepend the agent's system_prompt — the runner
	// does that internally.
	Segments []loop.PromptSegment

	// Tools narrows the agent's tool surface for this call.
	// Empty = use the agent's full configured allowlist.
	Tools []string

	// AllowedHosts narrows HTTP / WebFetch / WebSearch host policy.
	// Three states:
	//   nil          → no narrowing
	//   &[]string{}  → deny-all
	//   &[]string{"foo.com"} → intersection with operator's static list
	AllowedHosts *[]string

	// WebSearchFilter is "drop" or "keep". Ignored when AllowedHosts is nil.
	WebSearchFilter string

	// UserID binds the run to a user. Optional for fresh runs;
	// ignored for continuations (inherited from the session).
	UserID string

	// AgentID is the caller-supplied tracking handle. Optional;
	// the runner generates one when empty and emits it via
	// OnRegistered.
	AgentID string

	// UserTier is the v0.8.2 user-facing-tier policy name. Empty
	// falls through to the tenant's "default" user tier when there is one.
	// See internal/api/http/server.go resolveAgent for the overlay
	// semantics and docs/PLAN.md → v0.8.2 for the full design.
	UserTier string

	// UserBearer is the v0.8.x per-run MCP bearer token. When non-
	// empty the HTTP MCP transport substitutes it at outbound
	// request-build time wherever the operator's YAML header
	// contains ${run.user_bearer}. Empty is backwards-compat:
	// headers without ${run.*} tokens are unaffected; headers with
	// ${run.user_bearer:-X} use fallback X; headers with bare
	// ${run.user_bearer} drop the header and emit a WARN.
	UserBearer string

	// UserCredentials is the v1.x RFC F named-credentials map —
	// per-tool/per-MCP-server bearers keyed by operator-chosen name.
	// Substituted into MCP HTTP header values containing
	// ${run.credentials.<name>} at outbound request-build time.
	// Sub-agents inherit identically via ctx.
	//
	// Back-compat: when UserBearer is non-empty but
	// UserCredentials["default"] is empty, WithRunIdentity promotes
	// UserBearer into the map as the "default" key, so the legacy
	// ${run.user_bearer} substitution and ${run.credentials.default}
	// both resolve to the same value. v0.8.x callers see no change.
	//
	// Validation: keys [a-zA-Z0-9_-]{1,64}; values arbitrary strings.
	// Enforced at wire entry points (HTTP, gRPC, MCP); this struct
	// trusts its caller. Empty map is valid (= run uses no per-tool
	// auth). Never persisted; never logged; not emitted in OTEL spans.
	UserCredentials map[string]string

	// ParentContext is opaque caller-tracking lineage the runtime
	// carries but never interprets: it is set once on the root run,
	// inherited UNCHANGED by every descendant sub-agent (the Agent
	// tool copies it parent→child, same as UserCredentials), persisted
	// on each run row, and echoed back on the per-agent report surfaces
	// (RunStateEvent, the agent status object, the SSE "agent" frame).
	// It lets an external consumer link a child sub-agent's usage back
	// to the user-initiated request that spawned the whole tree.
	//
	// Unlike UserBearer/UserCredentials it is NOT a secret — it is safe
	// to persist, log, and emit. Nil = no tracking context (today's
	// behavior; full back-compat). The canonical type lives in the
	// store package (next to RunIdentity) so every layer — runner,
	// tools, connector, store — can reference it without an import
	// cycle (store imports no internal packages).
	ParentContext *store.ParentContext

	// IdempotencyKey is the optional RFC H Decision 10 "Layer 2"
	// durable dedup key. Empty (the default) for interactive runs. Set
	// by the webhook spawn path to a delivery key scoped to the resolved
	// webhook def (the unique index is database-wide); threaded into
	// RunIdentity so CreateRun persists it to runs.idempotency_key. When
	// a second run carries a key already claimed, CreateRun returns
	// store.ErrDuplicateIdempotencyKey and RunOnce aborts BEFORE the
	// agent loop, so the run never double-executes.
	IdempotencyKey string

	// ClientIdempotencyKey is the CALLER's idempotency_key, as sent. RunOnce
	// scopes it to the run's tenant and user and stores that in
	// IdempotencyKey, so a caller's key can never equal a webhook's or a
	// schedule's. A fresh run only. When a run already holds the key, RunOnce
	// starts nothing and returns a *DuplicateRunError naming it.
	ClientIdempotencyKey string

	// MaxWallSeconds is the run's own lifetime limit (0 = none): past it the
	// run is cancelled with stop reason "wall_limit". Waits count; time the
	// runtime is paused does not. Any provider, and the one time bound a
	// detached run can carry.
	MaxWallSeconds int

	// Admission is what the run does when it cannot start at once (RFC EI
	// P3): "" or AdmissionWait queues it (status "queued") until a slot frees;
	// AdmissionReject refuses it at once, as before the queue existed.
	Admission string

	// DeliveryAltKey is an optional second durable dedup key, persisted to
	// runs.delivery_alt_key with the same duplicate-refusal semantics as
	// IdempotencyKey. Set by the webhook spawn path when a delivery has two
	// identities. Empty for every other run.
	DeliveryAltKey string

	// Metadata is the optional NON-SECRET structured blob a trigger
	// (WebHook/Schedule def, or a first-party /v1/runs caller) passes to
	// the agent — repo name, review policy, preferred skills, etc. It is
	// TRUSTED (operator/def-authored or first-party): delivered to a code-js
	// agent as input.metadata, and to an LLM agent as a trusted-text prompt
	// segment. Not a secret (safe to log) — credentials stay on
	// UserCredentials, substituted only at the MCP transport.
	//
	// PER-CALL, not session state: like the agent's system prompt (re-derived
	// from the AgentDef on every call), Metadata is NOT replayed on a
	// continuation. The run's record keeps a copy for whoever reads the run
	// (runConfigRecord.Metadata); nothing takes it back from there. A
	// /v1/sessions/{id}/messages continuation that needs the same metadata
	// must re-supply it (same as it re-supplies the prompt). This keeps the
	// channel a per-invocation input rather than sticky session state.
	Metadata map[string]any

	// PayloadMetadata is the optional NON-SECRET structured blob projected
	// from an EXTERNAL trigger body (the webhook receiver maps
	// `payload_mapping` `run_metadata.*` targets here). It is UNTRUSTED —
	// attacker-influenceable — so it is fenced: delivered to a code-js agent
	// as input.payload_metadata, and to an LLM agent inside an
	// <run_metadata> untrusted block. Server-populated only; never a wire
	// field on /v1/runs (a first-party caller's data is trusted → Metadata).
	PayloadMetadata map[string]any

	// RunTimeoutSeconds is an optional per-run wall-clock budget override for
	// a code-js agent (the ad-hoc /v1/runs knob). 0 ⇒ inherit the agent's
	// run_timeout_seconds, else the global default. The server resolves
	// per-run > per-agent and passes the winner to loop.RunOptions; only the
	// code-js provider consumes it (LLM runs are bounded by MaxIterations +
	// provider HTTP timeouts, not this budget; MaxWallSeconds bounds any run).
	RunTimeoutSeconds int

	// Interactive starts a PERSISTENT run that parks waiting for operator
	// steering at end_turn instead of terminating (the interactive terminal
	// session mode). Requires steering to be wired + the operator to drive
	// the run via POST /v1/runs/{run_id}/input; pair with an
	// unbounded_iterations agent for a true always-on terminal. Cancel ends it.
	Interactive bool
	// WakeOnChildEnd (RFC IA) lets the interactive run, parked for its
	// operator, take a turn by itself when a background child it started
	// with notify ends. Ignored on a run that is not interactive.
	WakeOnChildEnd bool

	// Review holds the run for an operator's verdict each time its model
	// finishes (POST /v1/runs/{run_id}/review), instead of completing.
	Review bool
	// ReviewTTLSeconds ends a held answer that gets no verdict within it as
	// rejected. 0 = no deadline.
	ReviewTTLSeconds int

	// Hooks / ToolHooks are hooks the run adds to its agent's own (run events and
	// all-tool events; each tool's pre / post hooks). Added only: nothing here
	// removes a hook the agent's definition carries.
	Hooks     hooks.EventHooks
	ToolHooks hooks.ToolHooks

	// Interruption is the run's own answer to whether the agent may ASK a human
	// a question. It narrows the definition's policy and never grants the
	// Interruption tool (see interruptionPolicyForRun). nil = inherit it.
	//
	// It is overridable because an interruption touches no data and no host — it
	// blocks and waits for a person — so the exposure is liveness, which
	// RunTimeoutSeconds and the interruption's own timeout bound.
	Interruption *config.AgentInterruptionACL

	// HistoryPreload is the run's answer to the agent's history_preload block
	// (RFC HE F3): "" keeps it, HistoryPreloadOff switches it off for this
	// run. Narrow-only — no value turns it on — but a lockable override like
	// Interruption: a token or agent that allows no overrides runs the
	// definition as written. Read only at a new session's first run.
	HistoryPreload string

	// Sampling is an optional per-RUN LLM sampling-param override (temperature,
	// top_p, …). Merged PER FIELD over the agent's own Sampling (per-run field
	// wins, an unset field inherits the agent's). nil = inherit the agent's
	// sampling entirely. The server resolves the merge and passes the winner to
	// loop.RunOptions.
	Sampling *config.Sampling

	// ToolChoice is an optional per-RUN tool_choice (RFC DI). REPLACES the
	// agent's whole; validated by the server before the run starts.
	ToolChoice *config.ToolChoice

	// OutputFormat is an optional per-RUN answer schema (RFC DI). REPLACES
	// the agent's whole; validated by the server before the run starts.
	OutputFormat *config.OutputFormat

	// Routing is an optional per-RUN `routing:` block: how the agent's tier
	// candidates are walked when the run starts (queue_aware,
	// switch_after_ms). REPLACES the agent's whole; validated by the server
	// against the run's effective definition. Trusted callers only, like the
	// model / provider / tier fields below.
	Routing *config.AgentRouting

	// Compaction is an optional per-RUN context-compaction override, merged PER
	// FIELD over the agent's own Compaction. nil = inherit the agent's entirely.
	Compaction *config.Compaction

	// PromptCache is an optional per-RUN prompt-cache choice (RFC IL), merged
	// PER FIELD over the agent's own block. nil = inherit the agent's entirely.
	// Validated by the server before the run starts.
	PromptCache *config.PromptCache

	// Suggestions is an optional per-RUN `suggestions:` choice (RFC IS),
	// merged per field over the agent's block. A run may turn them on only
	// for an agent that has the block. Validated by the server.
	Suggestions *config.Suggestions

	// Context is an optional per-RUN layered-context / retention override (RFC CR),
	// merged PER FIELD over the agent's own Context. nil = inherit the agent's
	// entirely.
	Context *config.Context

	// MaxContextTokens is an optional per-RUN context-WINDOW override (RFC CJ).
	// > 0 wins over the agent's own max_context_tokens; 0 inherits it. The server
	// resolves the merge (config.MergeMaxContextTokens) and passes the winner to
	// loop.RunOptions.
	MaxContextTokens int

	// OperatorKeyRestricted is the RFC AX negative permission bit for the
	// NON-principal trigger paths (scheduler / webhook / A2A), which have no
	// auth.Principal on ctx. Those paths capture the creating principal's grant
	// on the trigger def and pass it here so RunOnce can stamp the run without a
	// live token. false = allowed (fail-open); the principal-on-ctx paths ignore
	// this field and compute restriction from the live principal instead.
	// Model / Provider / Tier / Effort are the per-run ROUTING override (RFC DC
	// P1). Set only by TRUSTED first-party callers: the HTTP /v1/runs handler and
	// its gRPC/MCP twins. The webhook, A2A and schedule paths leave them empty —
	// an untrusted payload may not choose the model, exactly as it may not choose
	// user_tier (#623). Safety here is a property of (parameter x caller).
	Model    string
	Provider string
	Tier     string
	Effort   string

	// MaxTokens / MaxIterations / UnboundedIterations / MaxConcurrentChildren are
	// the per-run RESOURCE override (RFC DC P2). Trusted callers only, exactly as
	// the routing fields above. MaxConcurrentChildren may only LOWER the agent's
	// fan-out ceiling; the other three may raise.
	MaxTokens             int
	MaxIterations         int
	UnboundedIterations   *bool
	MaxConcurrentChildren int

	// The per-run TUNING override (RFC DC §4's tuning row). Trusted callers
	// only, like the routing and resource fields above.
	RetryAttempts         *int
	MemoryInjectMaxTokens *int
	MemoryIndexMaxBytes   *int
	InjectToolGuide       *bool

	OperatorKeyRestricted bool

	// CredentialsNoUserScope: a $cred: reference this run resolves — in an
	// MCP server's headers, its credentials, an A2A peer's bearer — is looked
	// up for its agent and tenant only, never in its user's own scope. Set by
	// a trigger whose definition's author was not shown able to act as the
	// run's user: a webhook (its user can come from the delivery), a schedule
	// written for someone else. Stored with a queued run's request, so a
	// restart keeps it; inherited by sub-agents.
	CredentialsNoUserScope bool
	// LendEligible: this run is a trigger's with no person behind it (a
	// webhook, or a schedule whose author could not act as its user), so a
	// parent in its tree may lend a child its credentials (RFC IK). Set only
	// where the trigger sets CredentialsNoUserScope for that reason.
	LendEligible bool

	// ActsAsUser, set by a trigger an admin let act as its deliveries' users (a
	// webhook's act_as_user), makes UserID more than a label: RunOnce looks the
	// user up, refuses the run unless it is active, holds the run to that
	// user's current access-control set as well as ACLOwner's, and confines it
	// as an isolated user's. Ignored when a principal is on ctx.
	ActsAsUser *ActsAsUser

	// Isolated is the RFC BX P2b confinement bit for the NON-principal trigger
	// paths (scheduler / webhook / A2A). Those paths capture the creating
	// principal's substrate:user status on the trigger def and pass it here so
	// RunOnce stamps the run confined without a live token (anti-bypass: an
	// isolated member cannot launder an unconfined run through a trigger). false =
	// unconfined (fail-open); the principal-on-ctx paths ignore this and derive
	// isolation from the live principal instead.
	Isolated bool

	// ACLOwner is whose access-control set (RFC EY) binds a run a trigger
	// fires with no principal on ctx (RFC EZ §1.5): the trigger definition's
	// owner as the definition records it, or an A2A peer's credential. RunOnce
	// compiles its CURRENT set, narrows the run by it as a live caller's
	// narrows a live run, and asks `run agent:` for it. A set that cannot be
	// compiled refuses the run (ErrACLUnavailable). nil — a yaml trigger, a
	// definition written before the field or with no set in force — runs as
	// before, bound by the captured Isolated / OperatorKeyRestricted bits
	// alone. Ignored when a principal is on ctx: the live caller's set binds.
	ACLOwner *authz.SubjectRef

	// ConfiguredRunID starts an existing DRAFT (RFC DI D5) instead of creating a
	// run: RunOnce runs its usual validation and admission, then moves that row
	// configured → running in one guarded store transition and runs the loop in
	// the draft's own session. The caller fills the rest of RunInput from the
	// draft and the draft's row: TenantID / UserID / AgentID are the row's (the
	// identity fixed at create, NOT re-derived from whoever starts it), and
	// Isolated / OperatorKeyRestricted are the bits captured at create, OR-ed
	// with the starter's so a start never loosens the creator's confinement.
	// SessionID must be empty.
	ConfiguredRunID string
	// ConfiguredDraft is the draft the rest of RunInput was built from. The
	// start moves the row only while the stored draft is still this one, so an
	// edit that lands while the start waits for admission is refused rather
	// than silently dropped (ErrDraftChanged). Empty skips that check.
	ConfiguredDraft json.RawMessage

	// QueuedRunID, when set, starts the run a restart found queued (RFC EI P3)
	// instead of a new one: the boot rebuilds RunInput from the request stored
	// when the run queued and from its row, and RunOnce queues it again under
	// that row — no second row, and the idempotency key it already holds. Its
	// identity, isolation and operator-key bits are the row's. Set by the boot
	// only; never from a request.
	QueuedRunID string

	// Detached runs the loop so that it outlives this call, as POST /v1/runs
	// does for an interactive or review run: the caller's ctx ending (a
	// client leaving) neither cancels it nor tears it down — only the cancel
	// registry stops it — and RunOnce returns once the run finishes or the
	// caller's ctx ends, whichever is first. Events reach cb only while the
	// caller is there; a later reader re-attaches through the run's stored
	// events (GET /v1/runs/{run_id}/stream). Set for a started draft that is
	// interactive or held for review.
	Detached bool

	// RateAdmitted: the caller has already counted this start against its
	// principal's run rate, so RunOnce does not count it again. The HTTP
	// routes count a start before they read its body, so that a caller over
	// its rate costs nothing to refuse.
	RateAdmitted bool

	// SessionLockAcrossReplicas takes a continuation's session lock in every
	// replica (the cluster's advisory lock, as well as this process's), lets
	// the cluster half go while the run waits for a slot — a queue of
	// continuations would otherwise hold a pool connection each — and takes it
	// back when the run is admitted, reading the session's history again
	// since another replica may have taken a turn meanwhile. Set by every
	// transport that continues a session (the HTTP routes, gRPC Continue);
	// without a cluster lock configured it changes nothing.
	SessionLockAcrossReplicas bool

	// HoldUntilEnd keeps a Detached run's caller waiting for the run's end
	// even after the caller has left: RunOnce returns only when the run ends,
	// so what it holds for the run — the session lock, the run slot — is held
	// for the run's whole life. A session continuation held for review uses
	// it: its session must take no other turn until the verdict, and the
	// held run keeps the slot it runs in.
	HoldUntilEnd bool
}

// RunCallbacks is how the wire surfaces observe the run.
//
// OnRegistered fires exactly once after the cancel-registry entry
// is in place but before the loop starts. Both the SSE
// "session"/"agent" frames and the gRPC equivalent are emitted from
// here. A run that has to wait for a run slot (RFC EI P3) is registered
// when it starts to wait, in status queued; its `queued` and `admitted`
// events follow through OnEvent.
//
// OnQueued, when set, fires just before OnRegistered for a run that is
// registered queued, so a caller that answers with a handle at
// registration can report the run as queued rather than running.
//
// OnEvent fires once per provider event, post-store-write. Wire
// surfaces forward to their stream/socket. Returning quickly is
// expected — the loop blocks on this callback synchronously.
//
// Every callback may be nil; the runner tolerates that for any
// fire-and-forget surface that doesn't need them.
type RunCallbacks struct {
	OnRegistered func(agentID, runID, sessionID, parentAgentID string)
	OnQueued     func()
	OnEvent      func(providers.Event)
	// Admit, when set, is asked once after OnRegistered and before the loop
	// starts (for a run that queued, when it leaves the queue): a non-nil
	// error stops the run before its first model call. The run is failed with
	// the error's text as its reason, and RunOnce returns an error wrapping
	// it. A webhook delivery's run uses it to refuse to start once another
	// delivery of its event has taken its claim over.
	Admit func(runID string) error
	// OnRunError, when set, is called with the error the loop ended with, for
	// a run that is not detached, before the run is recorded finished. The
	// error is not recorded; an SSE caller sends it as its stream's last frame.
	OnRunError func(error)
}

// DuplicateRunError is what RunOnce returns when RunInput.ClientIdempotencyKey
// is already held by a run: nothing was started, and the fields name the run
// that holds the key. errors.Is(err, store.ErrDuplicateIdempotencyKey) holds.
type DuplicateRunError struct {
	RunID, AgentID, SessionID string
}

func (e *DuplicateRunError) Error() string {
	return "idempotency_key is already held by run " + e.RunID
}

func (e *DuplicateRunError) Is(target error) bool {
	return target == store.ErrDuplicateIdempotencyKey
}
