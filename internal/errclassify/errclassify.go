// Package errclassify turns the runtime's typed errors into the coarse
// category a caller needs to decide what to do next.
//
// WHY IT LIVES HERE AND NOT IN internal/tools: the sentinels it matches on are
// spread across runner, resolve, store, providers and concurrency, and
// internal/runner already reaches internal/tools transitively (runner → loop →
// tools). A classifier inside internal/tools therefore could not see half of
// what it needs to classify. This package sits above all of them instead, and
// nothing imports it back.
//
// WHY A SWITCH AND NOT A REGISTRY: a registry (each package registering its own
// sentinels from init) would invert the imports neatly, but it is a
// package-level mutable global — which this repo does not allow — and it makes
// the set of classified errors invisible to a reader and unenumerable to a
// test. An explicit switch is greppable, and the drift test below it can prove
// the switch and the HTTP status map agree.
package errclassify

import (
	"context"
	"errors"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/resolve"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// backpressureBackoff mirrors the `Retry-After: 5` the HTTP surface already
// emits for the same conditions. The point of carrying a hint at all is that
// the two surfaces say ONE thing about how long to wait — if this drifts from
// internal/api/http, one of them is lying to a caller.
const backpressureBackoff = 5 * time.Second

// pausedBackoff is the hint for a quiesced runtime. A pause always ends, so it
// is transient rather than a refusal — but it is deliberate, and an agent that
// retries it every 200ms defeats the quiesce the pause exists to create. Longer
// than backpressureBackoff for that reason: backpressure clears when a slot
// frees, a pause clears when a human is done.
const pausedBackoff = 15 * time.Second

// CategoryOf classifies err. The second return is false when err is not one of
// the conditions this runtime knows how to categorise — callers must treat that
// as "leave it unclassified", NOT as a fallback bucket. Inventing a category for
// an error nobody has reasoned about is how an agent ends up retrying something
// that can never succeed.
//
// Order matters: context cancellation is checked before anything else, because
// a cancelled ctx can be wrapped underneath a domain error and the caller's
// tear-down should never be reported as a retryable outage.
func CategoryOf(err error) (tools.ErrorInfo, bool) {
	info, ok := byStreamError(err)
	if !ok {
		info, ok = categoryOf(err)
	}
	if ok && info.Retryable {
		// A refusal that names its own wait beats the class's default: the
		// rate limiter knows when this caller's bucket refills, while the
		// rate_limited class has no default to give. Only on a retryable
		// class — a wait on a refusal that never clears is a false promise.
		var rd retryDelayer
		if errors.As(err, &rd) && rd.RetryDelay() > 0 {
			info.RetryAfter = ptr(rd.RetryDelay())
		}
	}
	return info, ok
}

// retryDelayer is a refusal that names how long to wait before retrying: the
// wait the HTTP surface sends as Retry-After.
type retryDelayer interface{ RetryDelay() time.Duration }

// codedRefusal is a typed refusal that names its own machine code, the `code`
// its HTTP body carries. The HTTP package's configured-run refusal is one; the
// other transports see it only through this interface (the HTTPStatus()
// pattern), because the type is unexported.
type codedRefusal interface{ ErrorCode() string }

// RefusalCode returns the code a typed refusal names, or "". gRPC sends it as
// ErrorInfo.reason; CategoryOf classifies by it.
func RefusalCode(err error) string {
	var cr codedRefusal
	if errors.As(err, &cr) {
		return cr.ErrorCode()
	}
	return ""
}

// byRefusalCode classifies a coded refusal by its code.
//
// WHY BY CODE: these refusals mostly wrap no sentinel, so the switch in
// categoryOf cannot see them, and their HTTP status is too coarse to classify
// by — 429 is both configured_run_cap, which only the caller's own action
// clears, and rate_limited, which waiting does. A transport that classified
// by status called the cap retryable, which turns it into a retry loop that
// never ends.
//
// A code that names an existing sentinel's condition reuses that sentinel's
// classification, so the two spellings of one refusal cannot disagree. A code
// absent here (internal) stays unclassified, as an unknown error does.
func byRefusalCode(code string) (tools.ErrorInfo, bool) {
	switch code {
	case "":
		return tools.ErrorInfo{}, false
	case "rate_limited":
		return categoryOf(runner.ErrRateLimited)
	case "run_queued":
		info := transient(
			"The run was accepted and has not started yet: it waits for a run slot or is being set up. Nothing was applied. Call again once get_run reports it running.",
			nil,
		)
		info.Code = code
		return info, true
	case "agent_not_allowed":
		return categoryOf(runner.ErrAgentNotAllowed)
	case "override_not_allowed":
		return categoryOf(runner.ErrOverrideNotAllowed)
	case "agent_spawn_refused":
		return permission(
			"This agent's definition does not allow it to start that agent (its spawn list). Retrying will not help; start an agent the list allows, or do the work in this agent.",
		), true
	case "retention_none_unsupported":
		return categoryOf(runner.ErrRetentionUnsupported)
	case "run_not_configured":
		return categoryOf(runner.ErrRunNotConfigured)
	case "configured_run_cap":
		return business(
			"This user already holds as many configured runs as allowed. Retrying will not help; start or discard one of them first.",
		), true
	case "agent_id_in_use":
		return business(
			"That agent_id is already held by a configured or running run. Retrying will not help; choose another agent_id, or omit it and one is generated.",
		), true
	case "no_store":
		return business(
			"This deployment has no persistence, so it cannot hold configured runs. Retrying will not help; start the run at once instead, or ask an operator to configure a store.",
		), true
	case "unknown_run":
		return validation(
			"No configured run with that run_id is visible to you. Check the run_id, or create a configured run first.",
		), true
	case "invalid_draft", "invalid_run_id", "invalid_secrets", "empty_patch":
		return validation(
			"The request is malformed. Correct the named field and call again.",
		), true
	}
	return tools.ErrorInfo{}, false
}

// sqlMemCategoryOf is categoryOf for SQL Memory's own refusals.
func sqlMemCategoryOf(err error) (tools.ErrorInfo, bool) {
	switch {
	// A deployment fault, not the caller's: another deployment on the same
	// Postgres cluster created this scope's role first, and nothing the caller
	// sends or waits for changes that.
	case errors.Is(err, sqlmem.ErrScopeRoleNotOwned):
		return business(
			"This scope's SQL Memory database role belongs to another deployment on the same Postgres cluster, so its SQL Memory and documents cannot be used here. Retrying will not help; an operator must give this deployment its own Postgres cluster.",
		), true

	// Deployment faults too: a scope the name migration skipped, and a server
	// that kept running through a rename. Only an operator can resolve either.
	case errors.Is(err, sqlmem.ErrScopeNotMigrated):
		return business(
			"This scope's SQL Memory was not moved to this deployment's new database names, so it cannot be used until an operator resolves it. Retrying will not help.",
		), true
	case errors.Is(err, sqlmem.ErrVersionTooOld):
		return business(
			"This server's loomcycle version is older than the one its SQL Memory database requires, so SQL Memory is unavailable. Retrying will not help; an operator must run a newer version.",
		), true
	case errors.Is(err, sqlmem.ErrNamesChanged):
		return business(
			"This server's SQL Memory names changed while it was running, so SQL Memory is unavailable until an operator restarts the server. Retrying will not help.",
		), true

	case errors.Is(err, sqlmem.ErrConnectionsBusy):
		return tools.ErrorInfo{
			Category:    tools.CategoryTransient,
			Retryable:   true,
			Description: "Every SQL Memory connection of this server is in use. Nothing ran; retry in a few seconds.",
		}, true
	}
	return tools.ErrorInfo{}, false
}

// byStreamError classifies a model call whose response stream broke.
func byStreamError(err error) (tools.ErrorInfo, bool) {
	var se *providers.StreamError
	if errors.As(err, &se) {
		if info := se.Info(); info != nil {
			return *info, true
		}
	}
	return tools.ErrorInfo{}, false
}

// categoryOf is CategoryOf before a refusal's own wait is applied.
func categoryOf(err error) (tools.ErrorInfo, bool) {
	if err == nil {
		return tools.ErrorInfo{}, false
	}

	// Caller went away. Not retryable, not the tool's fault, and deliberately
	// NOT classified: there is no caller left to hand a category to, and
	// labelling it would put a misleading error in the transcript.
	if errors.Is(err, context.Canceled) {
		return tools.ErrorInfo{}, false
	}

	// A refusal that names its code is classified by it first: the code is
	// the refusal's own statement of what it is, and it may wrap a sentinel
	// whose class is less specific (or none at all).
	if info, ok := byRefusalCode(RefusalCode(err)); ok {
		return info, true
	}

	if info, ok := sqlMemCategoryOf(err); ok {
		return info, true
	}
	switch {

	// Before the transient cases: it usually wraps a deadline, whose advice
	// is to send the call again, and this one may already have been billed.
	case errors.Is(err, providers.ErrGenerationUnknown):
		return business(
			"The engine did not answer in time, or its answer was lost, so the file may have been made and billed without reaching this run. Do not repeat the call unless paying for it twice is acceptable.",
		), true

	// --- transient: valid request, try again ---

	// Ahead of whatever cause it wraps, and of ErrCredentialUnusable, which
	// wraps it on the provider-key path.
	case errors.Is(err, credential.ErrHolderUnknown):
		return transient(
			"Who holds the agent could not be read right now, so a credential a member stored for it was left alone, and nothing is used in its place. The request is valid and should succeed once the holder can be read.",
			nil,
		), true

	case errors.Is(err, resolve.ErrTierUnavailable),
		errors.Is(err, resolve.ErrPinUnavailable):
		return transient(
			"No provider in the requested tier is available right now. The request is valid and should succeed once a provider recovers.",
			nil,
		), true

	case errors.Is(err, runner.ErrRateLimited):
		return transient(
			"Runs are being started too often for this caller. The request is valid; wait the time the response names and retry.",
			nil,
		), true

	case errors.Is(err, runner.ErrBackpressure),
		errors.Is(err, runner.ErrPerUserQuotaExhausted),
		errors.Is(err, runner.ErrTenantQuotaExhausted),
		isProviderConcurrency(err):
		return transient(
			"The runtime is at a concurrency limit. The request is valid and should succeed on retry.",
			ptr(backpressureBackoff),
		), true

	case errors.Is(err, runner.ErrReplicaIDClash):
		// Before ErrRuntimePaused, which it wraps: no resume lifts it.
		return transient(
			"This replica is not admitting new runs: another process claimed its replica id, and it waits for an operator to restart it with a unique one. Another replica of the deployment may take the run.",
			ptr(pausedBackoff),
		), true

	case errors.Is(err, runner.ErrRuntimePaused):
		return transient(
			"The runtime is paused and is not admitting new runs. This is temporary — an operator resume will clear it. Wait before retrying rather than polling.",
			ptr(pausedBackoff),
		), true

	case errors.Is(err, runner.ErrACLUnavailable):
		return transient(
			"The access-control rules that bind this run could not be read right now, so it was not started without them. The request is valid and should succeed once they can be read.",
			nil,
		), true

	case errors.Is(err, store.ErrVolumeUnavailable):
		return transient(
			"A filesystem volume this agent binds could not be read, so the run was not started on another one. The request is valid and should succeed once it can be read.",
			nil,
		), true

	case errors.Is(err, modelconfig.ErrUnavailable):
		return transient(
			"The tenant's model configuration could not be read, so the run was not started: which models the tenant chose is not known. The request is valid and should succeed once it can be read.",
			nil,
		), true

	case errors.Is(err, store.ErrChannelBusy):
		return transient(
			"A write on this channel is still committing, so the read could not run yet. Nothing was read and no cursor moved; read again.",
			nil,
		), true

	case errors.Is(err, store.ErrDynamicAgentBusy):
		return transient(
			"Other calls are registering or unregistering an agent under this name, so nothing was changed. Call again.",
			nil,
		), true

	case errors.Is(err, store.ErrDefChanged):
		return transient(
			"Somebody else changed this definition while the call was being made, so the call changed nothing that runs. Read the definition as it is now and call again if the change is still wanted.",
			nil,
		), true

	case errors.Is(err, context.DeadlineExceeded):
		return transient(
			"The operation exceeded its time budget before completing. Retrying may succeed, particularly with a smaller request.",
			nil,
		), true

	// --- business: well-formed, refused by a rule ---

	case errors.Is(err, store.ErrVolumeCorrupt):
		return business("A filesystem volume this agent binds is damaged in the store, so the run was not started. Retrying does not help: an operator has to repair the volume."), true

	// 429 on HTTP, alongside genuine backpressure — but a budget does not
	// refill by waiting, so telling an agent to retry it is telling it to
	// burn iterations against a wall. This is the clearest case where the
	// category cannot be read off the HTTP status.
	case errors.Is(err, runner.ErrTokenLimitExceeded):
		return business(
			"The token budget for this scope is exhausted for the current period. Retrying will not help; the budget must be raised or the period must roll over.",
		), true

	case errors.Is(err, resolve.ErrTierAgentNotAvailable):
		return business(
			"This agent is not available for the caller's user_tier. Retrying will not help; use an agent the tier permits, or ask an operator to widen it.",
		), true

	case errors.Is(err, store.ErrVectorUnsupported),
		errors.Is(err, store.ErrEmbedderNotConfigured),
		errors.Is(err, store.ErrCapabilityUnsupported):
		return business(
			"This deployment is not configured for that capability. Retrying will not help — use a different approach, or ask an operator to enable it.",
		), true

	case errors.Is(err, store.ErrDimensionMismatch):
		return business(
			"Stored embeddings were written with a different embedding model than the one configured now. Retrying will not help; the stored rows must be re-embedded.",
		), true

	case errors.Is(err, store.ErrMemoryQuotaExceeded),
		errors.Is(err, store.ErrMemoryValueTooLarge):
		return business(
			"The write exceeds a configured storage limit. Retrying the same write will fail; store less, or ask an operator to raise the limit.",
		), true

	// Not permission: nobody lacks authority. The value itself is past its
	// expires_at, and waiting only moves further past it.
	case errors.Is(err, credential.ErrExpired):
		return business(
			"A stored credential this needs has passed its expiry and is no longer sent. Retrying will not help; the credential must be rotated by creating it again with the same name.",
		), true

	case errors.Is(err, credential.ErrFormerHolder):
		return business(
			"A stored credential this needs was written by a member who no longer holds the agent, and nothing is used in its place. Retrying will not help; the agent's holder must store it again in a run, or an operator must delete it (CredentialDef delete with scope_id, outside a run) or store it again in a run.",
		), true

	// A stored credential the server cannot open (no LOOMCYCLE_SECRET_KEY, a
	// key rotated without _PREVIOUS, a corrupt seal). Ahead of the generic
	// ErrCredentialUnusable, which wraps it on the provider-key path.
	case errors.Is(err, credential.ErrUnopenable):
		return business(
			"A stored credential this needs exists but this server cannot decrypt it, and nothing is used in its place. Retrying will not help; an operator must restore the credential key, or the credential must be created again.",
		), true

	case errors.Is(err, providers.ErrOwnProviderKey):
		return business(
			"The tenant's own model provider has no key it can be called with: the credential its configuration names is missing from the tenant's credentials, or is restricted to another address. Retrying will not help; store the key under that name, or change the provider's configuration.",
		), true

	// After ErrExpired and ErrUnopenable, which it also wraps when they are
	// the cause: what is left is a key the run holds that is restricted by
	// allowed_urls, so it cannot be a provider key. The operator's key is not
	// used in its place.
	case errors.Is(err, providers.ErrCredentialUnusable):
		return business(
			"The run's own stored credential for this provider key cannot be used here (it is restricted to specific URLs), and the operator's key is not used in its place. Retrying will not help; store the key without allowed_urls, or remove it to use the operator's key.",
		), true

	// The provider authenticates with the server's AWS credentials (RFC EM)
	// and none could be obtained. Nothing the caller sends changes that.
	case errors.Is(err, providers.ErrAuthUnavailable):
		return business(
			"The model provider authenticates with this server's AWS credentials, and none could be obtained. Retrying will not help; an operator must configure AWS credentials for this server.",
		), true

	// --- permission: caller lacks authority it could be granted ---

	// NOTE: nothing here is about another tenant's rows. A cross-tenant miss
	// folds to an opaque not-found by design, and must stay that way — a
	// permission category on such a read would confirm the row exists.
	case errors.Is(err, resolve.ErrOperatorKeyRestricted),
		errors.Is(err, providers.ErrOperatorKeyForbidden):
		return tools.ErrorInfo{
			Category:    tools.CategoryPermission,
			Retryable:   false,
			Description: "This principal may not use the operator's provider API keys. Retrying will not help — supply the tenant's own provider credential, or ask an operator for the scope that permits it.",
		}, true

	case errors.Is(err, resolve.ErrModelNotPermitted):
		return tools.ErrorInfo{
			Category:    tools.CategoryPermission,
			Retryable:   false,
			Description: "The access-control rules of the user who started this run allow none of this agent's models. Retrying will not help — ask an operator for a rule that allows one.",
		}, true

	case errors.Is(err, runner.ErrAgentNotAllowed):
		return tools.ErrorInfo{
			Category:    tools.CategoryPermission,
			Retryable:   false,
			Description: "This token is limited to certain agents and this is not one of them. Retrying will not help — use a token that is allowed to start this agent.",
		}, true

	case errors.Is(err, runner.ErrRetentionUnsupported):
		return business(
			"This run stores none of its content, and what was asked for needs it stored. Retrying will not help; do it from a run that is not no-trace, or do without it.",
		), true

	case errors.Is(err, runner.ErrOverrideNotAllowed):
		return tools.ErrorInfo{
			Category:    tools.CategoryPermission,
			Retryable:   false,
			Description: "That setting may not be changed for this run: the caller's token or the agent's definition locks it. Retrying will not help — send the request without it, and the run uses its agent's own setting.",
		}, true

	// --- validation: caller can fix this alone ---

	case errors.Is(err, runner.ErrUnknownAgent),
		errors.Is(err, resolve.ErrUnknownAgent):
		return validation(
			"No agent exists with that name. List the available agents and call again with one of them.",
		), true

	case errors.Is(err, runner.ErrUnknownProvider):
		return validation(
			"No provider is configured under that name. Call again naming a configured provider, or omit the pin and let the tier resolve one.",
		), true

	case errors.Is(err, runner.ErrInvalidArgument),
		errors.Is(err, resolve.ErrInvalidArgument):
		return validation(
			"The request is malformed. Correct the named field and call again.",
		), true

	case errors.Is(err, runner.ErrSessionNotFound):
		return validation(
			"No session exists with that id. Start a fresh run instead of continuing this one.",
		), true

	case errors.Is(err, runner.ErrRunNotConfigured):
		return tools.ErrorInfo{
			Category:    tools.CategoryBusiness,
			Retryable:   false,
			Description: "The configured run has already started or been discarded, so it cannot be started again. Read it with get_run.",
		}, true

	case errors.Is(err, runner.ErrDraftChanged):
		return tools.ErrorInfo{
			Category:    tools.CategoryBusiness,
			Retryable:   true,
			Description: "The configured run was edited while this start waited, so nothing was started. Start it again to run the edited version.",
		}, true

	case errors.Is(err, runner.ErrSessionRequired):
		return validation(
			"That action is session-bound and this deployment has no store wired for it. Call it without a session, or use a deployment with persistence.",
		), true
	}

	return tools.ErrorInfo{}, false
}

// isProviderConcurrency reports whether err is a capped provider's typed
// refusal of a request that holds no run slot. It is a struct pointer rather
// than a sentinel.
func isProviderConcurrency(err error) bool {
	var pce *concurrency.ErrProviderConcurrencyExhausted
	return errors.As(err, &pce)
}

func transient(desc string, after *time.Duration) tools.ErrorInfo {
	return tools.ErrorInfo{
		Category:    tools.CategoryTransient,
		Retryable:   true,
		Description: desc,
		RetryAfter:  after,
	}
}

func business(desc string) tools.ErrorInfo {
	return tools.ErrorInfo{
		Category:    tools.CategoryBusiness,
		Retryable:   false,
		Description: desc,
	}
}

func permission(desc string) tools.ErrorInfo {
	return tools.ErrorInfo{
		Category:    tools.CategoryPermission,
		Retryable:   false,
		Description: desc,
	}
}

func validation(desc string) tools.ErrorInfo {
	return tools.ErrorInfo{
		Category:    tools.CategoryValidation,
		Retryable:   false,
		Description: desc,
	}
}

func ptr(d time.Duration) *time.Duration { return &d }
