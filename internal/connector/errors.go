package connector

import (
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Typed errors returned by the Connector's Pause/Snapshot methods.
// Wire transports translate these into protocol-specific error codes:
//
//	HTTP    — 503 / 409 / 404 / 413 / 422 status + JSON error body
//	gRPC    — codes.Unavailable / FailedPrecondition / NotFound /
//	          ResourceExhausted / FailedPrecondition
//	MCP     — tool_result with IsError=true + a descriptive Text
//	Python  — typed subclasses of LoomcycleError in adapters/python/
//
// Implementations (currently only internal/api/http) return these
// sentinels (or wrap them) so transport layers can use errors.Is /
// errors.As to map cleanly. Returning a plain fmt.Errorf("...") is
// always allowed for paths that don't have a typed-error equivalent;
// transports fall back to a generic 500 / Internal / "unknown error".
var (
	// ErrPauseNotConfigured is returned when a Pause/Resume/State or
	// Snapshot method is called on a Server that wasn't wired with a
	// pause Manager (e.g. main.go didn't call SetPauseManager because
	// the store backend is missing). Transports map this to
	// "feature unavailable on this deployment".
	ErrPauseNotConfigured = errors.New("connector: pause manager not configured on this server")

	// ErrAlreadyPausing is returned by PauseRuntime when the runtime
	// is already in StatePausing or StatePaused. Idempotent for the
	// caller (a scripted "pause if not paused" loop using
	// `set -e + ||true` keeps working), but a typed error so
	// transports can distinguish "no-op" from "happy path".
	ErrAlreadyPausing = errors.New("connector: runtime is already pausing or paused")

	// ErrNotPaused is returned by ResumeRuntime when the runtime is
	// in StateRunning. Symmetric with ErrAlreadyPausing.
	ErrNotPaused = errors.New("connector: runtime is not paused")

	// ErrSnapshotNotFound is returned by GetSnapshot / ExportSnapshot /
	// RestoreSnapshot / DeleteSnapshot when no snapshot exists with
	// the supplied id. Transports map to 404 / NotFound.
	ErrSnapshotNotFound = errors.New("connector: snapshot not found")

	// ErrSnapshotTooLarge is returned by CreateSnapshot when the
	// serialised envelope exceeds the size cap (the request's
	// max_bytes; 512 MiB when that is 0).
	ErrSnapshotTooLarge = errors.New("connector: snapshot exceeds size cap")

	// ErrSnapshotInProgress is returned by CreateSnapshot while the same
	// replica is creating another snapshot. Transports map to 409 / Aborted;
	// the caller tries again once that one is done.
	ErrSnapshotInProgress = errors.New("connector: this replica is already creating a snapshot; try again when it is done")

	// ErrSnapshotVersionTooNew is returned by RestoreSnapshot when a
	// section's declared version is newer than the reader supports.
	// Operators upgrade loomcycle before restoring.
	ErrSnapshotVersionTooNew = errors.New("connector: snapshot section version newer than reader supports")

	// ErrSnapshotVersionUnknown is returned by RestoreSnapshot when a
	// section's declared version isn't in the migration registry at
	// all (corrupted snapshot or pre-history version).
	ErrSnapshotVersionUnknown = errors.New("connector: snapshot section version unknown")

	// ErrRunStateStreamUnavailable is returned by StreamUserRunStates
	// when the underlying server has no runstate.Bus wired (operator
	// embedding skipped SetRunStateBus). Transports map to
	// Unavailable / HTTP 503.
	ErrRunStateStreamUnavailable = errors.New("connector: run-state stream not configured on this server")

	// ErrResolverUnavailable is returned by ResolveProbe when the
	// Server has no resolver wired (degraded startup, or the v0.6.x
	// explicit-pin path that doesn't populate a matrix). Transports
	// map to Unavailable / HTTP 503 (code "resolver_unavailable").
	ErrResolverUnavailable = errors.New("connector: resolver not configured on this server")

	// ErrResolveProbeUnavailable is returned by ResolveProbe when a
	// resolver exists but no probe loop is wired (e.g. a degraded
	// startup). ForceProbe would be a silent no-op, so the
	// method fails rather than return a matrix it never refreshed.
	// Transports map to Unavailable / HTTP 503 (code "probe_unavailable").
	ErrResolveProbeUnavailable = errors.New("connector: no probe loop wired; cannot trigger an immediate re-probe")

	// ErrStopStreaming is the visitor-side sentinel a RunStateVisitor
	// returns to end the stream cleanly. StreamUserRunStates returns
	// nil (not this sentinel) when the visitor returns it; the
	// sentinel is the visitor's way of saying "I have what I need."
	ErrStopStreaming = errors.New("connector: stop streaming")

	// ErrChannelNotDeclared is returned by the Channel CRUD methods
	// when the requested channel name isn't in the operator's yaml
	// `channels:` block. Transports map to NotFound / HTTP 404.
	ErrChannelNotDeclared = errors.New("connector: channel not declared in operator yaml")

	// ErrTeamNotFound is returned by the team-channel methods when the
	// caller's tenant holds no team of that name. A team in another tenant
	// reads the same: its existence is not the caller's to learn. Transports
	// map to NotFound / HTTP 404.
	ErrTeamNotFound = errors.New("connector: no such team")

	// ErrTeamChannelNotDeclared is returned when the team exists and no
	// stored version of it declares a channel of that name. It is also what
	// a caller gets for another user's keyspace of a user-scoped channel it
	// may not read. Transports map to NotFound / HTTP 404.
	ErrTeamChannelNotDeclared = errors.New("connector: the team declares no such channel")

	// ErrTeamChannelUserRequired is returned for a user-scoped channel of a
	// team when the request names no user and the caller is not one.
	// Transports map to InvalidArgument / HTTP 400.
	ErrTeamChannelUserRequired = errors.New("connector: a user-scoped channel needs a user_id")

	// ErrTeamChannelBadCount is returned by ReleaseTeamChannel for a count
	// below zero or over the release cap. Transports map to InvalidArgument
	// / HTTP 400.
	ErrTeamChannelBadCount = errors.New("connector: release count out of range")

	// ErrChannelScopeInvalid is returned when the scope field on a
	// Channel CRUD request is not one of "global" / "user". Transports
	// map to InvalidArgument / HTTP 400.
	ErrChannelScopeInvalid = errors.New("connector: channel scope must be 'global' or 'user'")

	// ErrChannelCursorRegression is returned by AckChannel when the
	// caller-supplied cursor is older than the currently-committed
	// cursor. Mirrors store.ErrChannelCursorRegression at the connector
	// boundary so transports can surface it without importing
	// internal/store. Transports map to FailedPrecondition / HTTP 409.
	ErrChannelCursorRegression = errors.New("connector: channel ack cursor is older than committed")

	// ErrChannelCursorInvalid is wrapped by the error of any channel read or
	// ack given a malformed cursor. It is the store's own value, so an error
	// passed through with %w needs no translation. Transports map to
	// InvalidArgument / HTTP 400.
	ErrChannelCursorInvalid error = store.ErrChannelCursorInvalid

	// ErrAuditUnavailable answers a read that is served only when it can be
	// recorded, and could not be: what was said in a run somebody else started,
	// under an `open walk:` rule. Transports map to Unavailable / HTTP 503.
	ErrAuditUnavailable = errors.New("the audit log could not record this read of another person's run; try again")

	// ErrSystemPublisherUnwired is returned by PublishChannel when the
	// underlying server has no SystemPublisher wired (operator
	// embedding skipped SetSystemPublisher). Transports map to
	// Unavailable / HTTP 503. Mirror of the existing
	// ErrRunStateStreamUnavailable pattern.
	ErrSystemPublisherUnwired = errors.New("connector: system publisher not configured on this server")

	// ErrChannelYamlImmutable is returned by the channel CRUD admin
	// methods when the requested channel name matches a yaml-declared
	// channel. yaml is the floor: edit the loomcycle.yaml and restart
	// rather than mutating from the runtime API. Transports map to
	// Conflict / HTTP 409.
	ErrChannelYamlImmutable = errors.New("connector: channel is declared in operator yaml; edit yaml + restart to change")

	// ErrChannelAlreadyExists is returned by CreateChannel when a
	// runtime-substrate channel with the same name already exists.
	// Transports map to Conflict / HTTP 409.
	ErrChannelAlreadyExists = errors.New("connector: channel already exists in runtime substrate")

	// ErrChannelNotFound is returned by UpdateChannel / DeleteChannel
	// when the requested name is neither yaml-declared nor in the
	// runtime substrate. Transports map to NotFound / HTTP 404.
	ErrChannelNotFound = errors.New("connector: channel not found")

	// ErrChannelHooksInvalid is a channel's hooks that cannot be attached:
	// a malformed entry, an event other than channel_publish, or a HookDef
	// that does not exist (in the channel's tenant or the shared one) or
	// answers another event. Transports map to InvalidArgument / HTTP 400.
	ErrChannelHooksInvalid = errors.New("connector: invalid channel hooks")

	// --- RFC AI interactive sessions ---

	// ErrSteeringUnavailable is returned by SteerRun when the server has no
	// steer registry wired (a test harness, or steering disabled).
	// StreamRunEvents returns it when no persistence backend is wired.
	// Transports map to Unavailable / HTTP 503.
	ErrSteeringUnavailable = errors.New("connector: steering not configured on this server")

	// ErrRunNotInFlight is returned by SteerRun when no live (registered) run
	// holds run_id, AND by StreamRunEvents when the run_id is unknown or
	// cross-tenant. Opaque on purpose — run_ids are not secret, so the gate
	// must not become an existence oracle. Transports map to NotFound / 404.
	ErrRunNotInFlight = errors.New("connector: no in-flight run for run_id")

	// ErrRunQueued is returned by SteerRun, RetuneRun, CancelTurn and
	// CompactRun for a run that was accepted and has not started: it waits for
	// a run slot, or has one and is being set up. Nothing was stored or
	// delivered, and the same call can succeed once the run has started. Only
	// a caller that may reach the run gets it; any other still gets
	// ErrRunNotInFlight. Transports map to FailedPrecondition / HTTP 409 with
	// the code RunQueuedCode.
	ErrRunQueued error = runQueuedError{}

	// ErrSteerQueueFull is returned by SteerRun when the run's steer buffer is
	// full (back-pressure against a stuck run). Transports map to
	// ResourceExhausted / HTTP 429.
	ErrSteerQueueFull = errors.New("connector: run input queue full")

	// ErrSteerContentInvalid is a steered turn given as content blocks that
	// is not one: no block, an unknown or image type, an empty text, or text
	// beside content. Transports: InvalidArgument / 400.
	ErrSteerContentInvalid = errors.New("connector: invalid run input content")

	// --- RFC BH turn-cancel (stop the current turn, keep the session) ---

	// ErrTurnCancelUnavailable is returned by CancelTurn when the server has no
	// turn-cancel / steer registry wired. Transports map to Unavailable / 503.
	ErrTurnCancelUnavailable = errors.New("connector: turn-cancel not configured on this server")

	// ErrTurnNotMidTurn is returned by CancelTurn when the run holds no armed
	// per-turn token (already parked / terminal, or the turn just ended). The
	// HTTP surface renders this as 409 {code:"not_mid_turn"}; gRPC maps it to
	// FailedPrecondition.
	ErrTurnNotMidTurn = errors.New("connector: run is not mid-turn")

	// ErrTurnNotInteractive is returned by CancelTurn for a non-interactive run
	// (stopping its only turn would terminate it — use whole-run cancel). HTTP
	// renders 409 {code:"not_interactive"}; gRPC maps to FailedPrecondition.
	ErrTurnNotInteractive = errors.New("connector: turn-cancel applies only to interactive runs")

	// ErrRunNotHeld is returned by ReviewRun for a run that is live but not
	// held for review (still working, or waiting for input). HTTP 409
	// {code:"not_held"}; gRPC FailedPrecondition.
	ErrRunNotHeld = errors.New("connector: run is not held for review")

	// ErrReviewRoundMismatch is returned by ReviewRun, as a
	// *ReviewRoundError, for a verdict that names a round other than the one
	// the run is held at: the answer it rules on has been revised since. HTTP
	// 409 {code:"round_mismatch", round}; gRPC FailedPrecondition.
	ErrReviewRoundMismatch = errors.New("connector: the verdict is for another round")

	// ErrInvalidReviewDecision is returned (wrapped with the reason) by
	// ReviewRun for a verdict it cannot act on: a decision other than approve
	// or reject, or feedback on an approval. HTTP 400; gRPC InvalidArgument.
	ErrInvalidReviewDecision = errors.New("connector: invalid review verdict")

	// --- RFC BH interruption resolve / decline ---
	//
	// ResolveInterrupt returns these wrapped via WithMessage so each transport
	// classifies with errors.Is while rendering the exact caller-facing text
	// verbatim (the HTTP surface's byte-identical bodies). These back the new
	// gRPC ResolveInterrupt RPC + are distinct from the MCP InterruptionResolve
	// method, which keeps its own shipped wording.

	// ErrInterruptStoreUnavailable — no persistence backend wired. HTTP 503 /
	// gRPC Unavailable.
	ErrInterruptStoreUnavailable = errors.New("connector: interrupts require persistence")

	// ErrInterruptUnsupportedKind — kind is not the supported "question". HTTP
	// 422 / gRPC InvalidArgument.
	ErrInterruptUnsupportedKind = errors.New("connector: unsupported interrupt kind")

	// ErrInterruptUnsupportedDisposition — disposition is not "" / "answer" /
	// "declined". HTTP 422 / gRPC InvalidArgument.
	ErrInterruptUnsupportedDisposition = errors.New("connector: unsupported disposition")

	// ErrInterruptDeclineWithAnswer — a decline must carry no answer. HTTP 422 /
	// gRPC InvalidArgument.
	ErrInterruptDeclineWithAnswer = errors.New("connector: declined disposition must not carry an answer")

	// ErrInterruptInvalidAnswer — the answer is missing (free-text) or not one
	// of the declared options. HTTP 422 / gRPC InvalidArgument.
	ErrInterruptInvalidAnswer = errors.New("connector: invalid answer")

	// ErrInterruptNotFound — unknown interrupt, wrong run, or cross-tenant
	// (opaque, no existence oracle). HTTP 404 / gRPC NotFound.
	ErrInterruptNotFound = errors.New("connector: interrupt not found")

	// ErrInterruptAlreadyTerminal — the interrupt is already resolved / declined
	// / timed out / cancelled. HTTP 409 / gRPC FailedPrecondition.
	ErrInterruptAlreadyTerminal = errors.New("connector: interrupt already terminal")

	// ErrInterruptExpired — the interrupt's TTL elapsed before resolution. HTTP
	// 410 / gRPC FailedPrecondition.
	ErrInterruptExpired = errors.New("connector: interrupt expired")
)

// The timed override of an agent's no-trace mode (Connector.RetentionOverride).
// Each is returned wrapped WithMessage, so a transport classifies on the
// sentinel and shows the caller the exact text.
var (
	// ErrRetentionOverrideInvalid — a malformed request: an unknown op, a bad
	// agent name, an until that is missing, past or more than 24 hours ahead.
	ErrRetentionOverrideInvalid = errors.New("connector: invalid retention override request")
	// ErrRetentionOverrideForbidden — the caller is not an operator: only an
	// admin or a tenant operator may set, clear or list overrides.
	ErrRetentionOverrideForbidden = errors.New("connector: retention overrides are operator-only")
	// ErrRetentionOverrideAuditUnavailable — the override was NOT set because
	// its audit record could not be written.
	ErrRetentionOverrideAuditUnavailable = errors.New("connector: retention override audit record could not be written")
	// ErrRetentionOverrideStoreUnavailable — no store is configured.
	ErrRetentionOverrideStoreUnavailable = errors.New("connector: retention overrides require persistence")
)

// A tenant's walk groups (Connector.WalkGroup). Each is returned wrapped
// WithMessage, as the retention override's are.
var (
	// ErrWalkGroupInvalid — a malformed request: an unknown op, a name or a
	// number out of bounds.
	ErrWalkGroupInvalid = errors.New("connector: invalid walk group request")
	// ErrWalkGroupForbidden — the caller may not write groups, or not that
	// tenant's.
	ErrWalkGroupForbidden = errors.New("connector: walk group write refused")
	// ErrWalkGroupNotFound — no group of that name to delete.
	ErrWalkGroupNotFound = errors.New("connector: walk group not found")
	// ErrWalkGroupInUse — walks of the group run or wait.
	ErrWalkGroupInUse = errors.New("connector: walk group in use")
	// ErrWalkGroupStoreUnavailable — no store is configured.
	ErrWalkGroupStoreUnavailable = errors.New("connector: walk groups require persistence")
)

// A tenant's own telemetry export (Connector.TenantTelemetry). Each is
// returned wrapped WithMessage, as the retention override's are.
var (
	// ErrTenantTelemetryDisabled — the operator has not turned tenant export
	// on. HTTP 404 feature_disabled / gRPC Unimplemented.
	ErrTenantTelemetryDisabled = errors.New("connector: tenant telemetry export is not enabled on this deployment")
	// ErrTenantTelemetryInvalid — an unknown op or a policy the rules refuse.
	ErrTenantTelemetryInvalid = errors.New("connector: invalid tenant telemetry request")
	// ErrTenantTelemetryForbidden — the caller is not an operator, or names a
	// tenant other than its own.
	ErrTenantTelemetryForbidden = errors.New("connector: tenant telemetry is operator-only")
	// ErrTenantTelemetryAuditUnavailable — the policy was NOT set because its
	// audit record could not be written.
	ErrTenantTelemetryAuditUnavailable = errors.New("connector: tenant telemetry audit record could not be written")
	// ErrTenantTelemetryRateLimited — a test asked for too soon after the
	// tenant's last one. HTTP 429 rate_limited / gRPC ResourceExhausted.
	ErrTenantTelemetryRateLimited = errors.New("connector: tenant telemetry test rate limited")
)

// codedError pairs a classification sentinel (matched via errors.Is) with the
// exact caller-facing message a transport renders verbatim. It lets the shared
// connector core preserve each transport's byte-identical wording (the HTTP
// error bodies) while every transport still maps the error to its own status
// code by matching the sentinel. (RFC BH P3b.)
type codedError struct {
	sentinel error
	msg      string
}

func (e *codedError) Error() string { return e.msg }
func (e *codedError) Unwrap() error { return e.sentinel }

// WithMessage wraps sentinel with an exact caller-facing message.
// errors.Is(WithMessage(s, m), s) is true and the wrapper's Error() is m —
// so a transport classifies on the sentinel yet surfaces the verbatim text.
func WithMessage(sentinel error, msg string) error {
	return &codedError{sentinel: sentinel, msg: msg}
}

// TokenLimitError is a call refused before it was made because its caller is
// at or over a hard token budget. It is runner.ErrTokenLimitExceeded, the
// refusal run admission gives, carrying the tripped scope so a transport can
// render the same body (HTTP 429 with used/limit; gRPC ResourceExhausted).
type TokenLimitError struct {
	Info providers.LimitInfo
}

func (e *TokenLimitError) Error() string {
	return runner.ErrTokenLimitExceeded.Error() + ": " + e.Info.Message
}

func (e *TokenLimitError) Unwrap() error { return runner.ErrTokenLimitExceeded }

// TeamChannelError is a team-channel refusal with words of its own: Error is
// the message a caller reads, and errors.Is finds the kind
// (ErrTeamChannelNotDeclared, ErrTeamChannelUserRequired) a transport maps.
// The kinds' own texts are for a refusal that has nothing more to say.
type TeamChannelError struct {
	Kind error
	Msg  string
}

func (e *TeamChannelError) Error() string { return e.Msg }
func (e *TeamChannelError) Unwrap() error { return e.Kind }

// ACLRefusal is an access-control refusal of an operation that asks an
// instance question of its own — a walk's cancel asks `cancel team:<name>`
// (RFC EZ §1.2). Code is acl_denied or acl_unavailable; Body is the refusal
// as the HTTP gate writes it, so every transport carries one shape: HTTP
// answers 403 / 503 with Body, gRPC PermissionDenied / Unavailable with
// Error, MCP a tool error whose text is Body.
type ACLRefusal struct {
	Code string
	Body string
	Msg  string
}

func (e *ACLRefusal) Error() string { return e.Code + ": " + e.Msg }

// Merging two ontology subjects (Connector.MergeSubjects). Each is returned
// wrapped WithMessage, so a transport classifies on the sentinel and shows the
// caller the exact text; SubjectMergeCode names the sentinel for the wire.
var (
	// ErrSubjectMergeInvalid — duplicate or survivor is missing.
	ErrSubjectMergeInvalid = errors.New("connector: invalid subject merge request")
	// ErrSubjectMergeForbidden — the caller is not an operator, or its
	// access-control rules do not let it write one of the two documents.
	ErrSubjectMergeForbidden = errors.New("connector: subject merge not permitted")
	// ErrSubjectMergeNotInScope — a reference names no document or natural
	// key in the merge's scope. A subject of another scope is one: a merge
	// never crosses scopes.
	ErrSubjectMergeNotInScope = errors.New("connector: no such subject in the merge's scope")
	// ErrSubjectMergeSame — both references name the same subject.
	ErrSubjectMergeSame = errors.New("connector: a subject cannot be merged into itself")
	// ErrSubjectMergeNotSubject — a reference names a document whose root is
	// not a subject (it carries no entity natural key).
	ErrSubjectMergeNotSubject = errors.New("connector: not a subject")
	// ErrSubjectMergeAlreadyMerged — the duplicate or the survivor was itself
	// merged away already.
	ErrSubjectMergeAlreadyMerged = errors.New("connector: subject already merged")
	// ErrSubjectMergeConflict — one of the subjects or statements changed while
	// the merge ran; nothing was merged, and a retry decides again.
	ErrSubjectMergeConflict = errors.New("connector: a subject changed during the merge")
	// ErrSubjectMergeUnavailable — this deployment has no SQL Memory.
	ErrSubjectMergeUnavailable = errors.New("connector: subject merges need SQL Memory")
	// ErrSubjectMergePrincipalConflict — the duplicate and the survivor are
	// bound to different users (fields.principal). A merge moves the
	// duplicate's binding to the survivor, and a subject names one person, so
	// one of the two bindings must be cleared first.
	ErrSubjectMergePrincipalConflict = errors.New("connector: the subjects are bound to different users")
)

// SubjectMergeCode is the stable wire code for a merge refusal: the HTTP
// error code, the gRPC ErrorInfo reason and the MCP result's code. "" for an
// error that is none of the sentinels (an internal failure).
func SubjectMergeCode(err error) string {
	for _, c := range []struct {
		sentinel error
		code     string
	}{
		{ErrSubjectMergeInvalid, "invalid_request"},
		{ErrSubjectMergeForbidden, "forbidden"},
		{ErrSubjectMergeNotInScope, "subject_not_in_scope"},
		{ErrSubjectMergeSame, "same_subject"},
		{ErrSubjectMergeNotSubject, "not_a_subject"},
		{ErrSubjectMergeAlreadyMerged, "already_merged"},
		{ErrSubjectMergeConflict, "merge_conflict"},
		{ErrSubjectMergeUnavailable, "unavailable"},
		{ErrSubjectMergePrincipalConflict, "principal_conflict"},
	} {
		if errors.Is(err, c.sentinel) {
			return c.code
		}
	}
	return ""
}

// Binding a subject to a user (Connector.BindSubjectPrincipal). Returned
// wrapped WithMessage, as the merge's are; SubjectBindCode names them.
var (
	// ErrSubjectBindInvalid — the subject is missing.
	ErrSubjectBindInvalid = errors.New("connector: invalid subject binding request")
	// ErrSubjectBindForbidden — the caller is not an operator, or its
	// access-control rules do not let it write the subject's document.
	ErrSubjectBindForbidden = errors.New("connector: subject binding not permitted")
	// ErrSubjectBindNotFound — the reference names no document, root chunk or
	// natural key in the tenant scope.
	ErrSubjectBindNotFound = errors.New("connector: no such subject")
	// ErrSubjectBindNotSubject — the reference names a document or chunk that
	// is not a subject (a document whose root carries a natural key).
	ErrSubjectBindNotSubject = errors.New("connector: not a subject")
	// ErrSubjectBindConflict — the subject is bound to another user (clear it
	// first), or the user is bound to another subject, which the message names.
	ErrSubjectBindConflict = errors.New("connector: the binding conflicts with another")
	// ErrSubjectBindPrincipalNotFound — the principal is not a registered user
	// of the tenant.
	ErrSubjectBindPrincipalNotFound = errors.New("connector: no such user in the tenant")
	// ErrSubjectBindUnavailable — this deployment has no SQL Memory, or
	// another binding in the scope is being written (retry).
	ErrSubjectBindUnavailable = errors.New("connector: subject binding unavailable")
)

// SubjectBindCode is the stable wire code for a binding refusal: the HTTP
// error code, the gRPC ErrorInfo reason and the MCP result's code. "" for an
// error that is none of the sentinels (an internal failure).
func SubjectBindCode(err error) string {
	for _, c := range []struct {
		sentinel error
		code     string
	}{
		{ErrSubjectBindInvalid, "invalid_request"},
		{ErrSubjectBindForbidden, "forbidden"},
		{ErrSubjectBindNotFound, "subject_not_found"},
		{ErrSubjectBindNotSubject, "not_a_subject"},
		{ErrSubjectBindConflict, "binding_conflict"},
		{ErrSubjectBindPrincipalNotFound, "principal_not_found"},
		{ErrSubjectBindUnavailable, "unavailable"},
	} {
		if errors.Is(err, c.sentinel) {
			return c.code
		}
	}
	return ""
}

// Planning ontology changes (Connector.PlanOntology). Returned wrapped
// WithMessage; OntologyPlanCode names them.
var (
	// ErrOntologyPlanInvalid — a malformed request: no changes, too many, an
	// unknown op, a missing name or parent.
	ErrOntologyPlanInvalid = errors.New("connector: invalid ontology plan request")
	// ErrOntologyPlanForbidden — the caller is not an admin or a tenant
	// operator.
	ErrOntologyPlanForbidden = errors.New("connector: ontology plan not permitted")
	// ErrOntologyPlanNotFound — the tenant has no ontology, or a change names
	// no in-force entry of it (a section, the root and a proposal are not
	// entries), or a move names a parent outside the entry's section.
	ErrOntologyPlanNotFound = errors.New("connector: no such ontology entry")
	// ErrOntologyPlanUnavailable — this deployment has no SQL Memory.
	ErrOntologyPlanUnavailable = errors.New("connector: ontology plans need SQL Memory")
)

// OntologyPlanCode is the stable wire code for a plan refusal. "" for an error
// that is none of the sentinels (an internal failure).
func OntologyPlanCode(err error) string {
	for _, c := range []struct {
		sentinel error
		code     string
	}{
		{ErrOntologyPlanInvalid, "invalid_request"},
		{ErrOntologyPlanForbidden, "forbidden"},
		{ErrOntologyPlanNotFound, "entry_not_found"},
		{ErrOntologyPlanUnavailable, "unavailable"},
	} {
		if errors.Is(err, c.sentinel) {
			return c.code
		}
	}
	return ""
}

// Reading ontology releases (Connector.ListOntologyReleases,
// GetOntologyRelease, DiffOntologyReleases). Returned wrapped WithMessage;
// OntologyReleaseCode names them.
var (
	// ErrOntologyReleaseInvalid — a malformed request: a sequence number that
	// is not a positive integer, a diff without its from side.
	ErrOntologyReleaseInvalid = errors.New("connector: invalid ontology release request")
	// ErrOntologyReleaseForbidden — the caller is not an admin or a tenant
	// operator: a release keeps the ontology's text after it was edited or
	// erased, so it is read by the operator only.
	ErrOntologyReleaseForbidden = errors.New("connector: ontology releases not permitted")
	// ErrOntologyReleaseNotFound — no complete release has that sequence
	// number, or (diff to current) the tenant has no ontology document.
	ErrOntologyReleaseNotFound = errors.New("connector: no such ontology release")
	// ErrOntologyReleaseUnavailable — this deployment has no SQL Memory.
	ErrOntologyReleaseUnavailable = errors.New("connector: ontology releases need SQL Memory")
)

// OntologyReleaseCode is the stable wire code for a release-read refusal. ""
// for an error that is none of the sentinels (an internal failure).
func OntologyReleaseCode(err error) string {
	for _, c := range []struct {
		sentinel error
		code     string
	}{
		{ErrOntologyReleaseInvalid, "invalid_request"},
		{ErrOntologyReleaseForbidden, "forbidden"},
		{ErrOntologyReleaseNotFound, "release_not_found"},
		{ErrOntologyReleaseUnavailable, "unavailable"},
	} {
		if errors.Is(err, c.sentinel) {
			return c.code
		}
	}
	return ""
}

// Reading and resuming the tenant's ontology job (Connector.GetOntologyJob,
// ResumeOntologyJob). Returned wrapped WithMessage; OntologyJobCode names them.
var (
	// ErrOntologyJobForbidden — the caller is not an admin or a tenant operator:
	// the job rewrites stored rows in every scope of the tenant, the operator's to
	// drive.
	ErrOntologyJobForbidden = errors.New("connector: ontology jobs not permitted")
	// ErrOntologyJobNotFound — a resume found no unfinished job, or not the one
	// its id named.
	ErrOntologyJobNotFound = errors.New("connector: no such unfinished ontology job")
	// ErrOntologyJobBusy — another call holds the ontology rename lease (a rename
	// is being checked or written, or the job is being given a slice).
	ErrOntologyJobBusy = errors.New("connector: the ontology job is busy")
	// ErrOntologyJobUnavailable — this deployment has no SQL Memory.
	ErrOntologyJobUnavailable = errors.New("connector: ontology jobs need SQL Memory")
	// ErrOntologyJobIDRequired — a resume named no job. It must: a resume aimed at a
	// job that has since finished would otherwise carry on a newer one.
	ErrOntologyJobIDRequired = errors.New("connector: a resume needs the job's id")
)

// OntologyJobCode is the stable wire code for a job refusal. "" for an error that
// is none of the sentinels (an internal failure).
func OntologyJobCode(err error) string {
	for _, c := range []struct {
		sentinel error
		code     string
	}{
		{ErrOntologyJobForbidden, "forbidden"},
		{ErrOntologyJobNotFound, "job_not_found"},
		{ErrOntologyJobBusy, "job_busy"},
		{ErrOntologyJobUnavailable, "unavailable"},
		{ErrOntologyJobIDRequired, "invalid_request"},
	} {
		if errors.Is(err, c.sentinel) {
			return c.code
		}
	}
	return ""
}

// Refitting a lens's document map (Connector.RefitLensMap). Returned wrapped
// WithMessage; LensMapCode names them.
var (
	// ErrLensMapForbidden — the caller is not an admin or a tenant operator: a
	// refit rewrites the tenant's map, the operator's to ask for.
	ErrLensMapForbidden = errors.New("connector: lens map refits not permitted")
	// ErrLensMapUnavailable — this deployment has no SQL Memory, or the tenant
	// ontology could not be read completely (retry).
	ErrLensMapUnavailable = errors.New("connector: lens maps are unavailable")
	// ErrLensMapLensRequired — the request named no lens.
	ErrLensMapLensRequired = errors.New("connector: a refit needs the lens's name")
	// ErrLensUnavailable — the lens cannot be used: no lens of the name is declared,
	// it is retired or out of force, its kind is not one a map is kept in, a
	// subspace lens has no fitted basis yet, or the ontology is not confirmed.
	ErrLensUnavailable = errors.New("connector: the lens is unavailable")
)

// LensMapCode is the stable wire code for a lens map refusal. "" for an error that
// is none of the sentinels (an internal failure).
func LensMapCode(err error) string {
	for _, c := range []struct {
		sentinel error
		code     string
	}{
		{ErrLensMapForbidden, "forbidden"},
		{ErrLensMapUnavailable, "unavailable"},
		{ErrLensMapLensRequired, "invalid_request"},
		{ErrLensUnavailable, "lens_unavailable"},
	} {
		if errors.Is(err, c.sentinel) {
			return c.code
		}
	}
	return ""
}

// A rollback that did not complete (Connector.ApplyOntologyRollback,
// OntologyRollbackRefusal.Code). The plan's own refusals — a release that does
// not exist, a caller that may not plan, no SQL Memory — are the ErrOntologyPlan*
// sentinels instead.
const (
	// RollbackPlanRequired / RollbackPlanStale — no fingerprint, or not the
	// ontology's current one; the refusal carries the current one. Nothing was
	// written.
	RollbackPlanRequired = "plan_required"
	RollbackPlanStale    = "plan_stale"
	// RollbackRenameJobPending — a class rename of the rollback the rename job
	// cannot carry now, or that would collide stored keys. Nothing was written.
	RollbackRenameJobPending = "rename_job_pending"
	// RollbackEntryLocked — an entry the rollback would change is locked.
	RollbackEntryLocked = "entry_locked"
	// RollbackInvalid — a write of the rollback was refused before anything was
	// written (HTTP 422).
	RollbackInvalid = "invalid_request"
	// RollbackPartiallyApplied — some writes were made, then one was refused or
	// the ontology changed under the rollback; the refusal lists those made.
	RollbackPartiallyApplied = "partially_applied"
)

// OntologyRollbackRefusal is a rollback that did not complete, with what every
// transport answers about it beside the code: Fingerprint (plan_required,
// plan_stale) and Applied (partially_applied).
type OntologyRollbackRefusal struct {
	Code        string
	Message     string
	Fingerprint string
	Applied     []OntologyRollbackStep
}

// A scheme move that was refused (Connector.MoveOntologyScheme,
// OntologySchemeMoveRefusal.Code). Nothing was written for any of them. The
// plan's own refusals — no such scheme, a caller that may not plan, no SQL
// Memory — are the ErrOntologyPlan* sentinels instead.
const (
	// SchemeMovePlanRequired / SchemeMovePlanStale — no fingerprint, or not the
	// ontology's current one; the refusal carries the current plan.
	SchemeMovePlanRequired = "plan_required"
	SchemeMovePlanStale    = "plan_stale"
	// SchemeMoveInvalid — the request's shape (HTTP 422).
	SchemeMoveInvalid = "invalid_request"
	// SchemeMoveRefused — the scheme or the target cannot be moved as asked: a
	// retired scheme, a direction the scheme is already in, a target that is not
	// empty or may not be a scheme document, an open change proposal of the
	// scheme, chunks under the entry the read does not read, or a main document
	// the move would take past the SQL row cap. The message says which.
	SchemeMoveRefused = "scheme_move_refused"
)

// OntologySchemeMoveRefusal is a scheme move that wrote nothing: Code, the
// message, and for plan_required and plan_stale the current plan (its
// Fingerprint is what the caller sends back).
type OntologySchemeMoveRefusal struct {
	Code    string
	Message string
	Plan    *PlanOntologyResult
}

func (e *OntologySchemeMoveRefusal) Error() string { return e.Message }

// The codes a refused scheme document carries
// (Connector.CreateOntologySchemeDocument, OntologySchemeDocumentRefusal.Code):
// HTTP's codes for POST /v1/_ontology/schemes/document. Every other code —
// scheme_retired, scheme_has_document, scheme_not_empty, plan_required,
// plan_stale, entry_locked, entry_write_refused — is the state of the scheme
// or the ontology (HTTP 409). Nothing is left behind by any of them.
const (
	// SchemeDocInvalid — the request's shape (HTTP 400).
	SchemeDocInvalid = "invalid_body"
	// SchemeDocForbidden — a caller off the operator plane (HTTP 403).
	SchemeDocForbidden = "forbidden"
	// SchemeDocNotFound — no in-force scheme of that name (HTTP 404).
	SchemeDocNotFound = "scheme_not_found"
	// SchemeDocCreateRefused — the document's title or path was refused (HTTP 422).
	SchemeDocCreateRefused = "document_refused"
	// SchemeDocUnavailable — no SQL Memory, or the ontology could not be read
	// completely (HTTP 503).
	SchemeDocUnavailable = "ontology_unavailable"
	// SchemeDocPlanRequired / SchemeDocPlanStale — the entry write needs a
	// plan's fingerprint, or the one given is not current; Fingerprint is the
	// current one.
	SchemeDocPlanRequired = "plan_required"
	SchemeDocPlanStale    = "plan_stale"
)

// OntologySchemeDocumentRefusal is a scheme document that was not made: Code,
// the message, and for plan_required and plan_stale the ontology's current
// Fingerprint, to send back.
type OntologySchemeDocumentRefusal struct {
	Code        string
	Message     string
	Fingerprint string
}

func (e *OntologySchemeDocumentRefusal) Error() string { return e.Code + ": " + e.Message }

func (e *OntologyRollbackRefusal) Error() string { return e.Message }

// A change accept that did not complete (Connector.AcceptOntologyChange,
// OntologyAcceptRefusal.Code): HTTP's codes for POST /v1/_ontology/proposals. The
// plan's own refusals — a caller that may not accept, no SQL Memory, no chunk id
// — are the ErrOntologyPlan* sentinels instead.
const (
	// AcceptNotAProposal — no proposal with that chunk id in the tenant's
	// ontology (HTTP 404). "Not a proposal here" and "does not exist" are one
	// answer.
	AcceptNotAProposal = "not_a_proposal"
	// AcceptNotPending — the proposal is no longer open (rejected).
	AcceptNotPending = "not_pending"
	// AcceptNotAChange — an open proposal that is neither a change or retire
	// proposal nor a scheme proposal (an add, a subject): accepted only
	// through POST /v1/_ontology/proposals, whose answer is the ontology's
	// whole state.
	AcceptNotAChange = "not_a_change_proposal"
	// AcceptPlanRequired / AcceptPlanStale — no fingerprint, or not the
	// ontology's current one; the refusal carries the current one.
	AcceptPlanRequired = "plan_required"
	AcceptPlanStale    = "plan_stale"
	// AcceptInvalid — the stored proposal fails its checks (HTTP 422).
	AcceptInvalid = "invalid_proposal"
	// AcceptEntryLocked, AcceptRenameJobPending, AcceptTargetChanged — refused
	// with nothing written (HTTP 409).
	AcceptEntryLocked      = "entry_locked"
	AcceptRenameJobPending = "rename_job_pending"
	AcceptTargetChanged    = "target_changed"
	// AcceptPartiallyApplied — the update was written and a later write was
	// not; the refusal lists what was applied.
	AcceptPartiallyApplied = "partially_applied"
)

// OntologyAcceptRefusal is a change accept that did not complete, with what every
// transport answers about it beside the code: Fingerprint (plan_required,
// plan_stale) and Applied (partially_applied).
type OntologyAcceptRefusal struct {
	Code        string
	Message     string
	Fingerprint string
	Applied     []string
}

func (e *OntologyAcceptRefusal) Error() string { return e.Message }

// Reviewing statements in bulk (Connector.ListReviewQueue, RuleStatements,
// RevertRuling). Each is returned wrapped WithMessage; StatementReviewCode
// names the sentinel for the wire.
var (
	// ErrStatementReviewInvalid — a malformed request: an unknown action, a
	// reject without a reason, max over 1000, neither ids nor a filter, a real
	// call without expect_count, or a filter the queue refuses.
	ErrStatementReviewInvalid = errors.New("connector: invalid statement review request")
	// ErrStatementReviewForbidden — the caller may not review here: an
	// isolated user, a token held to the run plane, or a member holding the
	// `review` grant nowhere.
	ErrStatementReviewForbidden = errors.New("connector: statement review not permitted")
	// ErrStatementReviewQueueChanged — expect_count is not the current match
	// count: the queue changed since the dry run, and nothing was ruled.
	ErrStatementReviewQueueChanged = errors.New("connector: the review queue changed")
	// ErrStatementReviewRulingNotFound — no bulk ruling of that id in the scope.
	ErrStatementReviewRulingNotFound = errors.New("connector: no such ruling")
	// ErrStatementReviewUnavailable — this deployment has no SQL Memory.
	ErrStatementReviewUnavailable = errors.New("connector: statement review needs SQL Memory")
)

// StatementReviewCode is the stable wire code for a review refusal: the HTTP
// error code, the gRPC ErrorInfo reason and the MCP result's code. "" for an
// error that is none of the sentinels (an internal failure).
func StatementReviewCode(err error) string {
	for _, c := range []struct {
		sentinel error
		code     string
	}{
		{ErrStatementReviewInvalid, "invalid_request"},
		{ErrStatementReviewForbidden, "forbidden"},
		{ErrStatementReviewQueueChanged, "queue_changed"},
		{ErrStatementReviewRulingNotFound, "ruling_not_found"},
		{ErrStatementReviewUnavailable, "unavailable"},
	} {
		if errors.Is(err, c.sentinel) {
			return c.code
		}
	}
	return ""
}

// The codes a refused scheme tree carries (Connector.OntologySchemeTree,
// OntologySchemeTreeRefusal.Code): HTTP's codes for GET /v1/_ontology/schemes/tree.
const (
	// SchemeTreeInvalidLimit — a limit out of 1..500 (HTTP 400).
	SchemeTreeInvalidLimit = "invalid_limit"
	// SchemeTreeForbidden — a caller that may not read the ontology document or holds no
	// tenant scope (HTTP 403).
	SchemeTreeForbidden = "forbidden"
	// SchemeTreeSchemeNotFound — no scheme of that name in a confirmed ontology (HTTP 404).
	SchemeTreeSchemeNotFound = "scheme_not_found"
	// SchemeTreeNodeNotFound — node names no concept of the scheme (HTTP 404).
	SchemeTreeNodeNotFound = "node_not_found"
	// SchemeTreeUnavailable — no SQL Memory, or an ontology that could not be read
	// completely; retry (HTTP 503).
	SchemeTreeUnavailable = "ontology_unavailable"
)

// OntologySchemeTreeRefusal is a scheme tree that could not be read: Code and why.
type OntologySchemeTreeRefusal struct {
	Code    string
	Message string
}

func (e *OntologySchemeTreeRefusal) Error() string { return e.Message }

// The codes a refused placements call carries (Connector.OntologyPlacements,
// OntologyPlacementsRefusal.Code): HTTP's codes for POST /v1/_ontology/placements. A
// change the call could not make is not a refusal: it is that change's outcome.
const (
	// PlacementsInvalid — no scheme, no changes, or more than 500 (HTTP 400).
	PlacementsInvalid = "invalid_request"
	// PlacementsForbidden — a caller that is not an operator off the run plane (nor a
	// run granted statement_methods: rule), that may not read the ontology document,
	// or holds no tenant scope (HTTP 403).
	PlacementsForbidden = "forbidden"
	// PlacementsSchemeNotFound — no scheme of that name in a confirmed ontology (HTTP 404).
	PlacementsSchemeNotFound = "scheme_not_found"
	// PlacementsUnavailable — no SQL Memory, or an ontology that could not be read
	// completely; retry (HTTP 503).
	PlacementsUnavailable = "ontology_unavailable"
)

// OntologyPlacementsRefusal is a placements call refused as a whole: Code and why.
type OntologyPlacementsRefusal struct {
	Code    string
	Message string
}

func (e *OntologyPlacementsRefusal) Error() string { return e.Message }

// The model configuration changed while the service runs (Connector.
// ModelConfig, RFC IU). Each is returned wrapped WithMessage. A configuration
// this server cannot know is modelconfig.ErrUnavailable, as a run's refusal is.
var (
	// ErrModelConfigNoStore — no store is configured, so there is nowhere to
	// keep a change. HTTP 503 / gRPC FailedPrecondition.
	ErrModelConfigNoStore = errors.New("connector: model configuration requires persistence")
	// ErrModelConfigInvalid — an unknown op, or a request that names nothing
	// that can be changed. A document the rules refuse is a
	// *ModelConfigInvalidError, which is this one too.
	ErrModelConfigInvalid = errors.New("connector: invalid model configuration request")
	// ErrModelConfigForbidden — the caller may not make this change: a tenant
	// other than its own, the deployment's layer, the policy, or its own layer
	// where the operator turned self_service off.
	ErrModelConfigForbidden = errors.New("connector: model configuration change not allowed")
	// ErrModelConfigNotFound — the revision to read or restore is not kept.
	ErrModelConfigNotFound = errors.New("connector: model configuration revision not found")
	// ErrModelConfigConflict — base_revision is not the current revision. HTTP
	// 409 / gRPC Aborted.
	ErrModelConfigConflict = errors.New("connector: the model configuration changed since it was read")
	// ErrModelConfigAuditUnavailable — nothing was changed because the audit
	// record could not be written.
	ErrModelConfigAuditUnavailable = errors.New("connector: model configuration audit record could not be written")
	// ErrModelConfigRateLimited — a test or a model list asked for too soon
	// after the last one. HTTP 429 / gRPC ResourceExhausted.
	ErrModelConfigRateLimited = errors.New("connector: model configuration call rate limited")
	// ErrModelConfigProvider — the provider could not be asked for its models.
	// HTTP 502 / gRPC Unavailable.
	ErrModelConfigProvider = errors.New("connector: the provider could not be reached")
	// ErrModelConfigFailed — anything else. Its cause is logged and not told: a
	// store's error can name hosts and accounts. HTTP 500 / gRPC Internal.
	ErrModelConfigFailed = errors.New("connector: the model configuration request failed")
)

// ModelConfigErrorCode is the code a model-configuration refusal has on every
// transport, "" for an error that is none of them.
func ModelConfigErrorCode(err error) string {
	var invalid *ModelConfigInvalidError
	if errors.As(err, &invalid) {
		return "invalid_model_config"
	}
	for _, c := range []struct {
		err  error
		code string
	}{
		{ErrModelConfigInvalid, "bad_request"},
		{ErrModelConfigForbidden, "forbidden"},
		{ErrModelConfigNotFound, "not_found"},
		{ErrModelConfigConflict, "revision_conflict"},
		{ErrModelConfigRateLimited, "rate_limited"},
		{ErrModelConfigProvider, "provider_unavailable"},
		{ErrModelConfigNoStore, "no_store"},
		{ErrModelConfigAuditUnavailable, "audit_unavailable"},
		{modelconfig.ErrUnavailable, "model_config_unavailable"},
		{ErrModelConfigFailed, "internal"},
	} {
		if errors.Is(err, c.err) {
			return c.code
		}
	}
	return ""
}

// ModelConfigInvalidError is a change refused whole, with every entry that
// cannot work.
type ModelConfigInvalidError struct {
	Message  string
	Problems []ModelConfigIssue
}

func (e *ModelConfigInvalidError) Error() string { return e.Message }

func (e *ModelConfigInvalidError) Unwrap() error { return ErrModelConfigInvalid }

// ReviewRoundError is ErrReviewRoundMismatch with the round the run is held at,
// so a caller can read that answer and rule on it.
type ReviewRoundError struct {
	Held  int // the round the run is held at now
	Given int // the round the verdict named
}

func (e *ReviewRoundError) Error() string {
	return fmt.Sprintf("the run is held at round %d and the verdict is for round %d: the answer has been revised since", e.Held, e.Given)
}

func (e *ReviewRoundError) Unwrap() error { return ErrReviewRoundMismatch }

// RunQueuedCode is the machine code of ErrRunQueued on every transport.
const RunQueuedCode = "run_queued"

type runQueuedError struct{}

func (runQueuedError) Error() string {
	return "the run has not started yet: it is queued or starting; try again once it has started"
}

// ErrorCode is read by errclassify, and through it by gRPC and MCP.
func (runQueuedError) ErrorCode() string { return RunQueuedCode }
