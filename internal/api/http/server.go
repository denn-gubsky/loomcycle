// Package http serves the HTTP+SSE API.
//
// One endpoint matters at v0.1: POST /v1/runs streams agent events as SSE.
// /healthz is the unauthenticated liveness probe, /readyz the readiness one.
package http

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/api/reqmetrics"
	"github.com/denn-gubsky/loomcycle/internal/attempts"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"log/slog"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/authwatch"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/awaited"
	"github.com/denn-gubsky/loomcycle/internal/breakpoints"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/channelhooks"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/clienttools"
	"github.com/denn-gubsky/loomcycle/internal/codeauthor"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/contextplugin"
	"github.com/denn-gubsky/loomcycle/internal/convert"
	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/errclassify"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluideffects"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/limits"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/metrics"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/pause"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/codeslots"
	"github.com/denn-gubsky/loomcycle/internal/recall"
	"github.com/denn-gubsky/loomcycle/internal/redact"
	"github.com/denn-gubsky/loomcycle/internal/resolve"
	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/runstate"
	"github.com/denn-gubsky/loomcycle/internal/search"
	"github.com/denn-gubsky/loomcycle/internal/skillmatch"
	"github.com/denn-gubsky/loomcycle/internal/skills"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/teamspec"
	"github.com/denn-gubsky/loomcycle/internal/tenanttelemetry"
	"github.com/denn-gubsky/loomcycle/internal/throughput"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
	"github.com/denn-gubsky/loomcycle/internal/tools/policy"
	"github.com/denn-gubsky/loomcycle/internal/transcribe/vision"
	"github.com/denn-gubsky/loomcycle/internal/turncancel"
	"github.com/denn-gubsky/loomcycle/internal/useraddr"
	"github.com/denn-gubsky/loomcycle/internal/webui"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"

	"github.com/denn-gubsky/loomcycle/internal/dynvol"
	"github.com/denn-gubsky/loomcycle/internal/walkaccess"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/singleflight"
)

// ProviderResolver returns a Provider by ID. The cmd/loomcycle main constructs one
// per provider on startup and passes the lookup in. Keeping this an interface
// keeps the api package free of concrete Anthropic/OpenAI/Ollama wiring.
type ProviderResolver interface {
	Get(id string) (providers.Provider, error)
}

// Server holds dependencies and serves HTTP requests.
type Server struct {
	// appRuns is the live-run registry a workspace program's call runs
	// through (RFC IO, apprun.go); every loop is lent to it by runLoop.
	appRuns *appRuns
	// appHostEngine is workspace.app.allow_host_engine as the boot checked
	// it against the live stored tokens (SetAppHostEngineAtBoot); a reload
	// does not change it.
	appHostEngine atomic.Bool
	// guard is AuthGuard's, built on first use.
	guard     *authguard.Guard
	guardOnce sync.Once
	// authWatchDetector is authWatch's, built on first use.
	authWatchDetector *authwatch.Detector
	authWatchMailer   *authwatch.Mailer
	authWatchOnce     sync.Once
	// surfaceRunner starts a run a parked surface's event asks for (RFC IH
	// P4b); nil is RunOnce. Tests stand in for it.
	surfaceRunner func(context.Context, runner.RunInput, runner.RunCallbacks) error
	// cfgHolder holds the current *Config behind an atomic pointer (RFC CK): every
	// read goes through the s.cfg() accessor, so a runtime reload (POST
	// /v1/_config/reload) can swap the whole config in one atomic Store and every
	// live-read field (user_tiers, static agents, request flags) picks it up on the
	// next read. It also serves as the reload diff baseline — the "last applied"
	// config is whatever the holder currently holds.
	cfgHolder *config.Holder
	providers ProviderResolver
	tools     []tools.Tool
	sem       *concurrency.Semaphore
	// subRuns is where sub-agents take a slot of their own while
	// concurrency.max_concurrent_sub_runs is set (withSubRunSlot).
	subRuns *concurrency.Semaphore

	// imageReencoder re-encodes an image a vision model refused (describe_images).
	// One per server, so its single decode slot bounds the process: concurrent
	// describe requests queue for it rather than each decoding up to the bound.
	// Behind the conversion seam (RFC GO), so a worker pool can take it over.
	imageReencoder vision.ImageReencoder
	// converter, when set, runs the media conversion and encoding of the
	// /v1/audio routes and OCR's image re-encoding on the worker pool; nil
	// runs them in this process.
	converter convert.Client

	// --- RFC CK runtime config reload (POST /v1/_config/reload) ---
	// reloadLoad re-loads the layered config the same way boot did (config.LoadLayers,
	// which validates); reloaders are the per-subsystem in-place rebuilders, each
	// owning the config sections it applies. reloadableSet is the union of every
	// reloader's sections + the free holder-live sections (the applied/restart
	// classifier). All injected by cmd/loomcycle via SetConfigReloader; reloadLoad
	// nil on a Server built without it (tests / embedded) → the endpoint 503s.
	// retentionAtBoot is what the retention and usage sweepers were started
	// with (SetRetentionRunning); nil when this server started none.
	retentionAtBoot atomic.Pointer[RetentionRunning]
	// surfaceMediaAtBoot is what the Surface tool was started with
	// (SetSurfaceMediaRunning); nil when nothing told.
	surfaceMediaAtBoot atomic.Pointer[SurfaceMediaRunning]

	// reloadMu serializes concurrent reloads.
	reloadLoad    func() (*config.Config, error)
	reloaders     []SectionReloader
	reloadableSet map[string]bool
	reloadMu      sync.Mutex
	// callSched is the scheduler behind every capped provider's call lanes
	// (providers.<id>.max_concurrent / lanes). The server never acquires from
	// it: the registry hands out providers already wrapped in their lane
	// (internal/lanegate), so each model call takes its own slot. It is held
	// here to report it (/v1/_concurrency/stats, the Prometheus gauges) and to
	// reload it. nil ⇒ nothing is capped; its methods are nil-safe. Wired at
	// boot via SetCallScheduler.
	callSched *concurrency.CallScheduler

	// uiBundle is the verified Web UI bundle served at /ui (nil = the embedded
	// UI) and uiStatus what /healthz reports about it. Set once at boot by
	// SetWebUIBundle, before Mux() and before serving; read-only after.
	uiBundle *webui.Bundle
	uiStatus webui.Status
	// oidcSealer seals the OpenID Connect id_token signing keys (RFC ID part
	// C); nil or disabled leaves OpenID Connect off. Wired via
	// SetOIDCKeySealer.
	oidcSealer *credential.Sealer
	// deploymentLabel holds the shared tenant's label in the git commit
	// author's fallback address (RFC IF Q3a), the holder the Git tool reads.
	// nil (a server built without boot) labels it "". Wired via
	// SetDeploymentLabel.
	deploymentLabel *useraddr.DeploymentLabel
	// queueSealer seals a queued run's per-run secrets so a restart can start
	// it again (queued_runs.go). nil or disabled ⇒ such a run stores none and
	// is failed at the restart. Wired at boot via SetQueueSealer.
	queueSealer *credential.Sealer
	store       store.Store // optional; nil means "don't persist"
	// eraseAudit records subject erasures. Unlike every other audit consumer, a nil or
	// failing sink here REFUSES the operation rather than proceeding unrecorded — see
	// SetEraseAudit.
	eraseAudit audit.Sink
	// runDeleteAudit records run-tree deletes (SetRunDeleteAudit); nil = logged
	// only. Unlike eraseAudit, a nil sink does not refuse the operation.
	runDeleteAudit audit.Sink
	// tokenAudit records delegated user-token mints and revocations
	// (SetTokenAudit); nil = not recorded.
	tokenAudit audit.Sink
	// auditStream is whether boot opened the store-backed audit stream; a
	// reload whose posture requires it is refused without it (it opens only
	// at boot).
	auditStream bool
	// mintPostureMu holds the audit-stream posture check and the token
	// insert together on a server without the stream (AuditStreamMintGuard),
	// so concurrent mints of different names cannot all count the same
	// principals and all pass.
	mintPostureMu sync.Mutex
	// auditUnrecorded counts, per action, the access-reducing changes made
	// although their audit record could not be written ahead
	// (loomcycle_audit_unrecorded_total); guarded by auditUnrecordedMu.
	auditUnrecordedMu sync.Mutex
	auditUnrecorded   map[string]int64
	// aclResolutionFailures counts the requests whose ACL set could not be
	// read (enrichPrincipal), for loomcycle_acl_resolution_failures_total.
	aclResolutionFailures atomic.Int64
	// toolPanics counts the tool calls recovered from a panic, on every
	// dispatcher this server builds, for loomcycle_tool_panics_total.
	toolPanics *tools.PanicCounter
	// deprecatedUse counts the runs given what a future release removes
	// (RFC GW §9, P14) and logs the first per tenant and agent.
	deprecatedUse *deprecatedUse
	// reviewAudit records bulk statement rulings and their reverts
	// (SetStatementReviewAudit); nil = logged only.
	reviewAudit audit.Sink
	// pwGates holds the configured password gates (RFC FA P2,
	// SetPasswordGates); empty = no password gate.
	pwGates passwordGatesHolder
	// oidcGates caches the OIDC gates (RFC FA P1) built from the config;
	// oidcHTTP is their client for provider calls (nil: a 10s default).
	oidcGates oidcGateCache
	// oauthGates caches the OAuth gates (RFC FA P5); they share oidcHTTP.
	oauthGates oauthGateCache
	oidcHTTP   *http.Client
	// edgeGates are the kind: header and kind: awsiam gates (RFC FA P3).
	edgeGates edgeGatesHolder
	// stsCalls bounds a blocked source's concurrent AWS IAM checks.
	stsCalls inFlight
	// checks holds the places of the throttled checks in progress on this
	// replica (authgate_places.go).
	checks checkPlaces
	// bodyReadTimeout is how long the body of a request authMiddleware has not
	// admitted, or what is left of one after its handler returned, may take to
	// arrive (bodyDeadline, anonymousPost); zero is bodydeadline.Default.
	bodyReadTimeout time.Duration
	// userTokenMaxTTL caps a delegated user token's lifetime
	// (SetUserTokenMaxTTL); zero = no cap.
	userTokenMaxTTL time.Duration
	// runRate bounds how often each caller may start runs (run_rate.go);
	// defaultRunRate is what a token with no rate of its own gets
	// (SetDefaultRunRate; zero = none).
	runRate        *runRateLimiter
	defaultRunRate auth.RateLimit
	// strictLimits also checks a hard token budget before each model call
	// and each sub-agent start (strict_limits.go).
	strictLimits bool

	// sqlMem is the RFC AA SQL Memory manager (per-scope sqlite databases
	// backing the Memory tool's sql_query/sql_exec). Nil when the subsystem
	// is disabled. Wired from main.go via SetSqlMem; the server uses it ONLY
	// to drop a run-scope SQL database when the top-level run completes
	// (mirroring the ephemeral-volume purge).
	sqlMem *sqlmem.Manager

	// userRootProvisionSF collapses a concurrent burst of first-references to the
	// memory-tier user-root Document (per tenant+user) onto a single flight, so
	// the exists-check + import_md create in ensureUserRootDoc runs exactly once
	// rather than each goroutine minting a duplicate, orphaned doc (RFC BL P1).
	// singleflight evicts each key when its flight returns, so — unlike the former
	// persistent per-principal memo — the dedup table cannot grow without bound
	// over the process lifetime. Cross-replica dedup is handled separately by the
	// sessionLockPG advisory lock in provisionUserRootDoc.
	userRootProvisionSF singleflight.Group

	// secretsStatusLast spaces the database counts GET /v1/_secrets/status
	// makes and answers the requests in between.
	secretsStatusLast secretsStatusCache

	// redactor masks secret-shaped substrings in tool I/O before it is
	// persisted to events.payload (F32). Built in New() from the secret-
	// classified env when cfg.Env.RedactSecrets; nil (a no-op) when disabled
	// via LOOMCYCLE_REDACT_SECRETS=0. Read-only after construction; the nil /
	// no-op cases are handled by *redact.Redactor's nil-safe methods.
	redactor *redact.Redactor

	// contextPlugins is the runtime-wide context-transform chain (RFC Z / F43),
	// built once from cfg.ContextPlugins at construction and shared read-only
	// across every run (the plugins are stateless/concurrent-safe). Passed into
	// each loop.RunOptions; the loop applies it on a COPY of the outbound
	// request and skips it for the code-js provider. nil = no chain.
	contextPlugins []contextplugin.Plugin

	// cancelReg holds the in-memory map of agent_id → cancelFn so the
	// cancel API can tear down a still-running loop from a different
	// HTTP request. Always non-nil after New(); empty on startup. See
	// internal/cancel/registry.go for the trust model.
	cancelReg *cancel.Registry
	// steerReg maps a live run_id → its operator steering queue (PR 2 /
	// interactive terminal). nil disables steering (POST /v1/runs/{id}/input
	// → 404). Set at boot via SetSteerRegistry.
	steerReg *steer.Registry

	// turnCancelReg maps a live run_id → its currently-armed per-turn cancel
	// token (RFC BH). Firing it stops the CURRENT turn of an interactive run and
	// parks it at awaiting_input (vs the whole-run cancel registry, which
	// terminates). Always non-nil after New(); armed only for interactive runs.
	turnCancelReg *turncancel.Registry

	// walks maps a live team walk's run_id → the cancel func of the ctx it
	// walks under, so POST /v1/runs/{run_id}/cancel can stop it. Zero value
	// works (test fixtures build a Server without a constructor).
	walks walkCancels
	// walkQueue starts walks that wait in their walk group (RFC JR).
	walkQueue walkQueue

	// runTrees defers a run tree's ephemeral purge past its top-level run
	// while a detached walk started inside it still runs.
	runTrees runTreeHolds
	// treeSets is the one ephemeral volume set each run tree shares, looked
	// up by the tree's root so a resumed run joins it (see treeVolumeSets).
	treeSets treeVolumeSets
	// walkHeartbeatEvery overrides how often a live walk's run is heartbeated;
	// zero means the loop's own interval. Tests set it.
	walkHeartbeatEvery time.Duration
	// runEndings tells a heartbeat that finds its run's row ended whether this
	// process ended it (writeRunEnd). Zero value works.
	runEndings runEndings
	// runEndRetryFirst and runEndRetryFor override the first delay and the
	// whole time writeRunEnd keeps trying; 0 → the defaults. A test seam.
	runEndRetryFirst, runEndRetryFor time.Duration
	// unheldRunGrace overrides defaultUnheldRunGrace; 0 = the default. Tests
	// shorten it.
	unheldRunGrace time.Duration
	// childRecheckFirst overrides the first wait between reads of a restored
	// background child's run row (resume_background.go); zero means the
	// default. Tests set it.
	childRecheckFirst time.Duration
	// childAwaitBackstop overrides fanoutChildAwaitTimeout, how long a resumed
	// fan-out parent waits for one child; zero means the default. Tests
	// shorten it.
	childAwaitBackstop time.Duration
	// walkClock is the time a walk's own schedules run on, and its own
	// webhooks' leases; nil is the wall clock. Tests set it.
	walkClock walkClock
	// walkTimers counts the team schedules armed on this replica, live, so a
	// test can tell that a disarm stopped them all.
	walkTimers atomic.Int64
	// teamHooks is the set of a team's own webhooks the walks running on
	// this replica have armed; see teamlocalwebhooks.go.
	teamHooks teamWebhooks

	// breakpointReg maps a live run_id → the armed breakpoint set of the team
	// walk running under it, so an operator can arm a Starter state while the
	// walk is already going. Always non-nil (a debugger that silently is not
	// there is worse than one that refuses), and entries live only as long as
	// the walk.
	breakpointReg *breakpoints.Registry
	// reviewMembers maps a live walk's run_id → its members that review arming
	// can hold, so disarming review through the breakpoint set releases the
	// held ones now rather than at their next hold heartbeat. Zero value works.
	reviewMembers walkReviewMembers

	// teamDefs keeps the parsed form of recently used team versions, for
	// resolving a team's own agents (see teamVersion).
	teamDefs teamDefCache

	// advisoryLock, when set, gates the team-subscription sweep so exactly one
	// replica drives a given promoted team at a time. nil = single-process
	// (or no Postgres): the sweep drives every team itself, which is correct
	// for one replica and is why a single-node deployment needs no coordinator
	// to run its workflows.
	advisoryLock jobLock

	// subBackoff holds off a subscribed team whose walk just failed, so a
	// poison message cannot drive the same failure every tick.
	subBackoff subscriptionBackoff
	// subDrives is which subscribed teams this replica is walking, and how
	// many at once.
	subDrives subscriptionDrives
	// subUncaptured remembers which subscribed teams it has already warned
	// about running fully confined for lack of a promoter capture.
	subUncaptured warnOnce
	// pinTierWarned remembers which stored definitions it has already warned
	// about carrying both a pin and a tier, so a busy agent logs it once.
	pinTierWarned warnOnce

	// residentReg maps a resident interactive sub-agent's run_id → its live
	// handle (RFC BK). In-process (P1 single-replica). Non-nil after New();
	// drives Agent op=open/send/close + the idle sweeper + parent-teardown reap.
	residentReg *residentRegistry

	// awaitedScanCap bounds how many running runs one ?awaited_state= listing
	// reads; 0 = awaited.ScanCap. Only tests set it, to reach the cap without
	// writing a thousand runs.
	awaitedScanCap int

	// liveChildren counts each run's live children across every Agent op
	// (LOOMCYCLE_MAX_LIVE_CHILDREN_PER_RUN). Shared with the Agent tool, which
	// admits spawn children; resident children are admitted at open.
	liveChildren *tools.LiveChildren

	// detached counts the goroutines that outlive the call that started
	// them: each detached run (interactive, held for review, or re-dispatched
	// by a resume) and a restore's stored-rule report.
	// Nothing in the process waits on them — a shutdown pauses runs, it does
	// not end them — so WaitDetached is how a caller that owns the store (a
	// test about to close its database) knows they no longer touch it.
	detached sync.WaitGroup

	// historyRecapSlots bounds the end-of-run recaps of RFC HE F3 running at
	// once (recapSessionAfterRun); historyRecapsInFlight holds the session
	// ids being recapped so one chat is never summarised twice at once.
	historyRecapSlots     chan struct{}
	historyRecapsInFlight sync.Map

	// sessionLocks tracks per-session mutexes used by continuation
	// requests (handleMessages, or handleRuns with a non-empty
	// SessionID). A concurrent request to the same session fast-fails
	// with 409 (HTTP) / FailedPrecondition (gRPC).
	//
	// Lives in internal/runner so the gRPC wire surface — which
	// targets the same session_id space — coordinates against the
	// same lock map. main.go shares one instance between both
	// surfaces. See runner.SessionLockMap for the GC lifecycle.
	sessionLocks *runner.SessionLockMap

	// resolver picks (provider, model, effort) for tier-using agents
	// against an availability matrix. Optional — when nil, the
	// Server falls back to cfg.ResolveAgentModel (the explicit-pin
	// path) for every agent, preserving v0.6.x behaviour. cmd/
	// loomcycle/main.go calls SetResolver after construction so
	// tests that don't exercise tier resolution can omit the
	// dependency. See internal/resolve and the matrix RFC at
	// doc-internal/rfcs/model-resolution-matrix.md.
	resolver *resolve.Resolver
	// keyProbes holds the providers with a confirming key probe in flight
	// (provider id → struct{}): a burst of runs refused the same key probes
	// that provider once.
	keyProbes sync.Map

	// credResolver resolves a tenant/user credential by its env-var NAME (RFC
	// AR): a run whose tenant/user stored e.g. ANTHROPIC_API_KEY / BRAVE_API_KEY
	// overrides the operator's host key for that run. Stamped onto each run's
	// loopCtx so provider drivers + WebSearch honor it; nil = never override
	// (open-mode / no KEK). cmd/loomcycle/main.go calls SetCredentialResolver
	// after construction. Reads run identity from the ctx it's given.
	credResolver providers.CredentialResolver

	// audioQ are the audio routes' engine queues (audio_queue.go).
	audioQ audioQueues
	// stt is the speech-to-text the transcription route runs: the File tool's
	// own engine and ledger, built once at boot. nil when transcription.stt is
	// off. cmd/loomcycle sets it with SetSTT before the server serves.
	stt *builtin.FileSTT

	// credKeyable is the RFC AX Layer-1 metadata-only keyability probe: does
	// (tenant, agent, user) have its OWN CredentialDef for env-var name? It backs
	// the credential-aware routing filter built for a restricted run in
	// resolveAgentDef. Wired via SetCredKeyable (mirrors credResolver); nil ⇒ no
	// provider is tenant-keyable (so a restricted run refuses unless it routes to
	// a keyless provider). Called in the SERVER before Resolve — the lock-free
	// resolver never does credential-store I/O.
	credKeyable func(ctx context.Context, tenantID, agentName, userID, name string) bool
	// own holds the drivers of tenants' own providers (own_providers.go).
	own ownProviders
	// media are the lanes of media models that a stored layer chose.
	media mediaLanes
	// credHolder names whose key a run sends for a key name (key_owner.go).
	credHolder func(ctx context.Context, tenantID, agentName, userID, name string) (scope, scopeID string, ok bool)

	// credToCompare: does tenantID hold the tenant-level credential name,
	// whatever its allowed_urls — the snapshot scan's check for a webhook's
	// stored verification secret, which is only compared. Metadata only.
	// Wired via SetCredToCompare; nil leaves those references unchecked.
	credToCompare func(ctx context.Context, tenantID, name string) bool
	// credLends: the names of the credentials a parent agent lends a child
	// at its start (RFC IK). Nil ⇒ nothing is lent.
	credLends func(ctx context.Context, tenantID, parent, child string) ([]string, error)
	// oauthCredState: the state of the OAuth credential an $oauth: reference
	// resolves to (snapshot restore scan). nil: not checked.
	oauthCredState func(ctx context.Context, tenantID, agentName, userID, name string) (string, bool)
	// oauthCredCallback completes an OAuth credential's code flow (RFC IM);
	// nil: the callback route refuses.
	oauthCredCallback oauthCredentialCallbacker

	// searchRegistry / searchResolver / searchHostKeys back the RFC BB search
	// routing view (GET /v1/_routing → "search" block). searchHostKeys maps a
	// provider id → its operator host key value (non-empty = the operator can
	// key it); "" for a keyless provider. All nil when no search providers are
	// configured. Wired via SetSearchRouting (main.go), mirroring the other
	// optional deps; the WebSearch tool holds its own copies for the run path.
	searchRegistry *search.Registry
	searchResolver *search.Resolver
	searchHostKeys map[string]string

	// clientTools is the RFC BC per-principal registry of live client-tool
	// WebSocket connections (nil = the /v1/client-tools endpoint is disabled).
	// The handler registers connections here; the run dispatch fallback +
	// candidateTools advertising read it, keyed by (tenant, subject). Wired via
	// SetClientTools (main.go).
	clientTools *clienttools.Registry

	// limits is the RFC AW per-scope token-budget tracker: month-to-date
	// counters + cached soft/hard ceilings, checked at admission and
	// incremented from recordCallUsage. Always non-nil after New() (a nil store
	// yields a no-op tracker); its methods are nil-safe. Seeded from the ledger
	// at boot via SeedLimits (main.go).
	limits *limits.Tracker

	// throughput is the RFC DT per-(provider, model) speed estimate, fed from
	// every timed call recordCallUsage sees (the summaries and Document jobs
	// included, through the call observers). nil when timeout_scaling.mode is
	// off; its methods are nil-safe. Seeded from the ledger at boot via
	// SeedThroughput (main.go). Reported only — no timeout reads it.
	throughput *throughput.Estimator

	// hookDispatcher fires a run's hooks — the Set withRunHooks resolved from
	// the run's AgentDef and put on the run's ctx. Non-nil after New(). A run
	// with no hooks costs nothing on the hot path (Match returns nil).
	hookDispatcher *hooks.Dispatcher
	// hookPermits is the operator's host-widen permit list, frozen at boot.
	hookPermits hooks.Permits
	// runHookSets keeps each live run's resolved Set by run id, for the hooks
	// fired outside the loop (manual compaction, run_end).
	runHookSets sync.Map

	// userScopeLatches holds each live run's tools.RunIdentityValue
	// UserScopeWithheld by run id (see userScopeLatch).
	userScopeLatches sync.Map
	// orphanEnds holds the id of each run cancelOrphanedRun is ending, so two
	// cancellers of one row do not both report its end.
	orphanEnds sync.Map
	// ownerRemovedCancels holds the id of each run this process cancelled
	// because its owner was removed (run id → when), so a removal that finds
	// such a run still running while its loop unwinds does not count it as a
	// run it could not end. Pruned as removals read it (ownerRemovedCancelTTL).
	ownerRemovedCancels sync.Map
	// codeHooks runs code-js hook bodies; nil unless code hooks are enabled,
	// in which case registering one is refused.
	codeHooks hooks.CodeRunner

	// codeSlots limits the code-js bodies that run at once; read by /metrics
	// only. Nil without the boot wiring (tests).
	codeSlots *codeslots.Set

	// sessionLockPG is the v0.12.5 Phase 6 cluster-mode session lock.
	// When set, trySessionLock takes it as well as sessionLocks
	// — providing cluster-wide per-session_id 409 ErrSessionBusy.
	// Single-replica deployments leave this nil and the in-process
	// SessionLockMap above stays the source of truth.
	sessionLockPG clusterLocker
	// sessionRuns: the runs of each session this replica is running, so a
	// continuation can tell a session busy with a run being cancelled from
	// one busy with a live turn (takeSession).
	sessionRuns sessionRunSet
	// startingRuns: the runs (run id → session id) whose callers have the id
	// while the run cannot be steered yet (run_queued.go).
	startingRuns sync.Map
	// resumeRetries holds the runs a refused resume is being tried again for
	// (retryResume), so each has one retry at a time.
	resumeRetries sync.Map
	// lifeCtx ends when the process stops serving (SetLifetime); work the
	// server starts on its own, with no request behind it, stops with it.
	lifeCtx context.Context

	// mcpFallback is the optional Dispatcher fallback for lazy MCP
	// server registration. When set, an agent's call to a tool name
	// that's not in the per-run dispatcher's static map (typically
	// because the MCP server failed handshake at boot and was
	// "skipped" by main.go) gets a chance to recover via this fallback
	// before the dispatcher returns the standard "tool not found"
	// error. Wired in cmd/loomcycle/main.go via SetMCPFallback after
	// the MCP pool is built; nil-safe for tests + unit harnesses
	// that don't exercise MCP at all. See internal/tools/mcp/lazy.go.
	mcpFallback tools.FallbackFunc

	// mcpRegistryRefresh reloads the active MCP server defs from the store
	// into the in-process registry the MCP pool dials through, returning how
	// many entries it made live. The post-restore refresh calls it so restored
	// defs go live without a restart. Wired from main.go (the same function
	// boot runs); nil in harnesses without an MCP pool.
	mcpRegistryRefresh func(ctx context.Context) (int, error)

	// dynamicTools, when set, returns the substrate-registered tools
	// (dynamic MCP servers' discovered tools + A2A peer skills) that were
	// NOT in the boot-time s.tools set. Folded into the per-run candidate
	// set BEFORE the tools filter, so a tool registered post-boot
	// is both ADVERTISED in the run's catalog and dispatchable — symmetric
	// with boot-registered tools, no restart needed. nil-safe (tests +
	// deployments without the substrate); wired in main.go.
	//
	// RFC N FIX 2-mcp: the tenant is an EXPLICIT argument, not ctx-derived.
	// candidateTools runs at the run-creation ENTRY sites BEFORE
	// WithRunIdentity is stamped on ctx, so for non-HTTP-principal spawn
	// surfaces (A2A/scheduler/webhook/MCP spawn_run/gRPC-legacy) the ctx
	// tenant is "" and the enumerator would advertise the wrong tenant's
	// MCP tool set. The caller passes the run's authoritative tenant.
	//
	// F33: wantServers is the set of dynamic MCP servers the run references
	// (from its tools). The enumerator advertises cached tools for all
	// servers, but only handshakes a referenced server whose cache is empty.
	// It returns the servers whose handshake failed beside the tools (RFC IJ).
	dynamicTools DynamicToolEnumerator

	// systemPublisher backs the v0.8.6 POST /v1/_channels/_system/...
	// admin endpoint. Nil = endpoint refuses every request with a
	// "system publisher not wired" 503. Set via SetSystemPublisher.
	systemPublisher channels.SystemPublisher
	// channelHookStats reads the channel-hook worker's counters for
	// /metrics; nil when the worker does not run.
	channelHookStats func() channelhooks.Stats
	// cryptoStats reads the Crypto tool's op counters ("<op>|<outcome>" →
	// count) for /metrics; nil when not wired.
	cryptoStats func() map[string]uint64
	// calcStats reads the Calc tool's refusal counters (error code → count)
	// for /metrics; nil when not wired.
	calcStats func() map[string]uint64
	// extractionStats reads the File tool's extraction budget (the slots,
	// those in flight and the calls waiting) for /metrics; nil when not wired.
	extractionStats func() (limit, inFlight, waiting int)
	// conversionStats reads the conversion worker pool (RFC GO) for
	// /metrics; nil in conversion mode inprocess, where there is none.
	conversionStats func() convert.PoolStats
	// workspaceStats reads the workspace worker dispatcher (RFC GW) for
	// /metrics; nil while workspace.mode is off.
	workspaceStats func() workspace.Stats
	// workspaces releases a run's workspaces when it ends (RFC GW); nil
	// while workspace.mode is off.
	workspaces workspaceReleaser
	// linkApps answers whether a parked run's linked application runs (RFC
	// HL B16); nil while workspace.mode is off, and no run is held then.
	linkApps workspaceLinkApps
	// exposures serves /v1/workspaces/exposures/… (RFC GW §5.3); nil while
	// workspace.mode is off, and the route then answers 404.
	exposures *exposureHandler
	// fluidLink publishes a FluidUI surface's events for the person (RFC
	// HM Amendment 1); nil while the link is off.
	fluidLink *workspacelink.Handler
	// fluidTrees applies a surface's prepared reactions to its stored tree,
	// within fluidLimits (RFC HM Amendment 3); nil skips every reaction.
	fluidTrees  fluidTreeWriter
	fluidLimits fluid.Limits
	// fluidEffects carries one-off effects to surfaces' open pages.
	fluidEffects *fluideffects.Hub
	// fluidLotties keeps the last live Lottie files checked (RFC IR §4.9).
	fluidLotties lottieCache
	// fluidTiles serves the tiles of surfaces' maps (RFC HR §6); nil while
	// workspace.surface.map_tiles is unset.
	fluidTiles *fluidTiles
	// frameCreds keeps a page frame capability's resolved credential for
	// at most 30 s (RFC HI §1).
	frameCreds exposureFrameCache

	// metricsSampler is the v0.8.x process-resource sampler.
	// Nil = the /v1/_metrics/* endpoints return 503. Set via
	// SetMetricsSampler from main.go after the sampler is
	// constructed.
	metricsSampler *metrics.Sampler

	// extraMux is the optional v1.x RFC G hook for registering
	// additional routes (the A2A binding mounts) on the shared mux.
	// Set via SetExtraMux; nil when the A2A surface is disabled.
	extraMux func(mux *http.ServeMux, adminAuth func(http.Handler) http.Handler)

	// webhookMux is the optional v1.x RFC H hook for registering the
	// inbound-webhook receiver route. Set via SetWebhookMux; nil when
	// the server has no store. Unlike extraMux it is NOT
	// handed the admin-auth wrapper: the receiver authenticates each
	// request against the resolved WebhookDef's own secret (HMAC /
	// bearer), so wrapping it in the global LOOMCYCLE_AUTH_TOKEN bearer
	// would defeat the per-webhook secret model. The hook receives a
	// MuxRegistrar (an adapter that applies recovery middleware) rather
	// than the bare mux, so a panicking webhook handler still becomes a
	// 500 instead of crashing the process. It ALSO receives the admin-auth
	// wrapper (recovery + bearer) so the WH-5b triage endpoints
	// (recent-deliveries / test) can sit behind LOOMCYCLE_AUTH_TOKEN while
	// the receiver POST stays unauthed.
	webhookMux func(reg MuxRegistrar, adminAuth func(http.Handler) http.Handler)

	// mcpPoolInspector returns the cached tools/list result for a
	// named MCP server as already-marshaled JSON. The "already JSON"
	// wire keeps this package free of internal/tools/mcp imports.
	// Returns nil when the Pool has no cached entry (init pending or
	// failed; server unknown). Used by the v0.9.x unified library
	// endpoints to surface static MCP servers' discovered_tools
	// alongside the substrate-side discovered_tools field. Wired in
	// cmd/loomcycle/main.go via SetMCPPoolInspector.
	mcpPoolInspector MCPPoolInspector

	// skillSet is the static skills.Set loaded at boot from
	// LOOMCYCLE_SKILLS_ROOT. Used by resolveSkillBodiesForRun (v0.8.22)
	// to fall back to the static body when a skill name has no
	// DB-active SkillDef row. Nil when LOOMCYCLE_SKILLS_ROOT is unset
	// or when the server is constructed without a SetSkillSet call —
	// the per-run resolver tolerates nil and emits no override in
	// that case.
	skillSet *skills.Set

	// snapshotCreating is held by the one snapshot create this replica runs,
	// until its row is stored: a create holds the whole envelope in memory.
	snapshotCreating sync.Mutex

	// pauseMgr is the v0.8.17 runtime pause/resume coordinator.
	// Nil = the /v1/_pause, /v1/_resume, /v1/_state endpoints return
	// 503. Set via SetPauseManager from main.go after the manager is
	// constructed (same wiring shape as metricsSampler).
	pauseMgr *pause.Manager

	// replicaIDClash: another process claimed this replica's id, so no new
	// run is admitted (pausedRunErr). Set by the coord heartbeat, never
	// cleared: an operator resume is for a pause, not for a clash.
	replicaIDClash atomic.Bool

	// ready is what GET /readyz answers from (SetServing).
	ready readiness

	// interruptionBus is the v0.8.16 in-process notification bus used
	// by the resolve handler to wake the blocked Interruption tool.
	// Same instance as the Channel tool's Bus — re-using one Bus per
	// process keeps wake-up paths uniform. Nil = resolve handler
	// still writes the row (the bus.Wait timer will fire once the
	// row's expires_at passes) but in-process wakeup is skipped. Set
	// via SetInterruptionBus from main.go.
	interruptionBus *channels.Bus

	// channelBus is the in-process notification bus the Channel tool
	// uses for long-poll wake-up. v0.9.x SubscribeChannel
	// (Connector + HTTP) consults the SAME instance so wire callers
	// wake on the same Notify() the in-band tool would have woken on.
	// Nil = subscribe falls back to polling (poll-read once + return,
	// no wait). Set via SetChannelBus from main.go.
	channelBus *channels.Bus

	// runStateBus is the v0.9.x n8n RFC Phase 0 in-process pub/sub
	// for run state transitions. Powers GET /v1/users/{user_id}/
	// agents/stream (SSE). Every finishRun* call site + the run-
	// creation moment publish here; the SSE handler subscribes.
	// Nil = the /agents/stream endpoint returns 503. Set via
	// SetRunStateBus from main.go.
	runStateBus *runstate.Bus

	// mcpServerDefTool is the v0.9.x MCPServerDef substrate tool.
	// NOT in s.tools (no per-agent dispatcher attachment — operator-
	// admin-only). Reached via Connector.MCPServerDef + the admin
	// endpoint + LoomCycle MCP meta-tool. Nil = the surface returns
	// "not configured" errors. Set via SetMCPServerDefTool.
	mcpServerDefTool tools.Tool

	// scheduleDefTool is the v1.x ScheduleDef substrate tool. Same
	// operator-admin-only posture as mcpServerDefTool — NOT in
	// s.tools, reached via Connector.ScheduleDef + the admin endpoint
	// + future LoomCycle MCP meta-tool. Nil = the surface returns
	// "not configured" errors. Set via SetScheduleDefTool.
	scheduleDefTool tools.Tool

	// teamDefTool is the RFC AP TeamDef substrate tool (team-workflow
	// graphs). Tenant-confined (ScopeTenant at the route), but structurally
	// the same dedicated-slot wiring as scheduleDefTool — NOT in s.tools (not
	// a per-agent dispatcher tool), reached via Connector.TeamDef + the
	// POST /v1/_teamdef admin endpoint + the LoomCycle MCP meta-tool `teamdef`.
	// Nil = the surface returns "not configured" errors. Set via SetTeamDefTool.
	teamDefTool tools.Tool

	// configTeamsLast is what this replica's boot reconcile of the yaml's
	// teams did (RFC GS), nil when this replica did not run it — in a cluster
	// one replica does. GET /v1/_config/teams adds its refusal reasons to the
	// status it reads from the store.
	configTeamsLast atomic.Pointer[configTeamsRun]

	// hookDefTool is the HookDef substrate tool (reusable hook definitions).
	// Dedicated slot, NOT in s.tools — no agent may author a hook. Reached via
	// Connector.HookDef + POST /v1/_hookdef + the MCP meta-tool `hookdef` + the
	// gRPC HookDef RPC. Nil = those surfaces return "not configured". Set via
	// SetHookDefTool.
	hookDefTool tools.Tool

	// hookCredentials answers whether a credential an inline webhook of a
	// channel names may be sent to the webhook's url. Nil: not checked when
	// the channel is written, only when the hook is called.
	hookCredentials *builtin.PeerCredentials

	// egressRouteDefTool is the EgressRouteDef tool (RFC GW P4, a tenant's
	// egress routes). Dedicated slot, NOT in s.tools — no agent may write a
	// route. Reached via Connector.EgressRouteDef + POST /v1/_egressroutedef +
	// the MCP meta-tool `egressroutedef` + the gRPC EgressRouteDef RPC. Nil =
	// those surfaces return "not configured". Set via SetEgressRouteDefTool.
	egressRouteDefTool tools.Tool

	// outboundWebhookDefTool is the OutboundWebhookDef tool (RFC HX P1, the
	// outbound webhooks a tenant's agents may call). Dedicated slot, NOT in
	// s.tools: no agent may write where a credential is sent. Nil = its
	// surfaces return "not configured". Set via SetOutboundWebhookDefTool.
	outboundWebhookDefTool tools.Tool

	// fontDefTool is the FontDef tool (RFC HM Amendment 5 §A5.1, a tenant's
	// own WOFF2 fonts). Dedicated slot, NOT in s.tools: a font is a parser
	// input the core takes only from a tenant operator (D25). Nil = its
	// surfaces return "not configured". Set via SetFontDefTool.
	fontDefTool tools.Tool

	// a2aServerCardDefTool + a2aAgentDefTool are the v1.x RFC G A2A
	// substrate tools. Same operator-admin-only posture as
	// scheduleDefTool — NOT in s.tools, reached via Connector +
	// the admin endpoints + LoomCycle MCP meta-tools. Nil = the
	// surface returns "not configured" errors. Set via
	// SetA2AServerCardDefTool / SetA2AAgentDefTool.
	a2aServerCardDefTool tools.Tool
	a2aAgentDefTool      tools.Tool

	// webhookDefTool is the v1.x RFC H WebhookDef substrate tool. Same
	// operator-admin-only posture as a2aAgentDefTool — NOT in s.tools,
	// reached via Connector.WebhookDef + the admin endpoint + the
	// LoomCycle MCP meta-tool. Nil = the surface returns "not
	// configured" errors. Set via SetWebhookDefTool.
	webhookDefTool tools.Tool

	// memoryBackendDefTool is the RFC I MR-3a MemoryBackendDef substrate
	// tool. Same operator-admin-only posture as webhookDefTool — NOT in
	// s.tools, reached via Connector.MemoryBackendDef + the admin
	// endpoint + the LoomCycle MCP meta-tool. Nil = the surface returns
	// "not configured" errors. Set via SetMemoryBackendDefTool.
	memoryBackendDefTool tools.Tool

	// documentSourceDefTool is the RFC CE DocumentSourceDef substrate tool
	// (runtime-authored peer document sources). Kept in a dedicated slot (NOT
	// in s.tools), reached via Connector.DocumentSourceDef + the admin
	// endpoint + the LoomCycle MCP meta-tool. Nil = the surface returns "not
	// configured" errors. Set via SetDocumentSourceDefTool.
	documentSourceDefTool tools.Tool

	// operatorTokenDefTool is the RFC L OperatorTokenDef substrate tool
	// (auth-token minting/rotation/retirement). Operator-admin-only — NOT
	// in s.tools; reached via Connector.OperatorTokenDef + the admin
	// endpoint + the gRPC RPC + the MCP meta-tool. Nil = the surface
	// returns "not configured". Set via SetOperatorTokenDefTool.
	operatorTokenDefTool tools.Tool

	// v0.12.0 multi-replica HA. backplane + replicaStore are nil in
	// single-replica deployments (LOOMCYCLE_REPLICA_ID unset); /healthz
	// then returns the same response shape as v0.11.x. When set,
	// /healthz includes a cluster view (replica_id + replicas[]).
	// Phase 1 wires these but the backplane has no live subscribers
	// outside the package's own tests — Phase 2+ build the consumers.
	//
	// replicaStore is typed as the local replicaLister interface (not
	// *coord.ReplicaStore) so the healthz test can stub the listing
	// without standing up a Postgres fixture. *coord.ReplicaStore
	// satisfies it structurally.
	backplane    coord.Backplane
	replicaStore replicaLister
	replicaID    string

	// tenantTelemetry is a tenant's own trace export (tenant_telemetry.go);
	// nil while the operator's gate is off, which leaves /v1/_telemetry
	// answering feature_disabled.
	tenantTelemetry *tenanttelemetry.Manager

	// modelConfig holds the model configuration changed while the service runs
	// (RFC IU). Nil only without a store.
	modelConfig *modelconfig.Manager

	// aclResolver is the RFC EY groups + compiled-set resolver; nil leaves
	// every gate on the scope answer alone.
	aclResolver *aclres.Resolver
	// documentFeeds counts each principal's open GET /v1/_document/feed
	// streams (RFC FV, capped at documentFeedMaxStreams).
	documentFeeds documentFeedStreams
	// tokenCache is the RFC L per-replica auth-token resolution cache.
	// Nil = disabled (direct lookup per request). Wired via
	// EnableTokenCache from main.go with LOOMCYCLE_AUTH_CACHE_TTL_SECONDS.
	tokenCache *tokenCache
	// codeAuthors answers who may store new code (RFC JF). Set by New.
	codeAuthors *codeauthor.Policy
	// tenantPolicyCache memoises each tenant's effective gate policy for the
	// per-request check (RFC FA P5); usable at its zero value.
	tenantPolicyCache tenantPolicyCache
	// authSeen is set once this process has seen authentication configured,
	// and never cleared: from then on losing the last admin token refuses
	// unauthenticated requests instead of opening the server
	// (authConfiguredErr).
	// authLostLoggedAt (unix nanos) rate-limits the error saying so.
	authSeen         atomic.Bool
	authLostLoggedAt atomic.Int64
	// legacyCookieWarnedAt and plainSessionWarnedAt (unix nanos) rate-limit
	// the Web UI session warnings (ui_session.go): a browser still on the
	// legacy bearer cookie, and sessions issued over plain HTTP.
	legacyCookieWarnedAt atomic.Int64
	plainSessionWarnedAt atomic.Int64
	// unlistedProxyWarnedAt (unix nanos) rate-limits warnUnlistedProxy.
	unlistedProxyWarnedAt atomic.Int64
	// wrappedTokens reports whether a token row may be on the wrapped form
	// (RFC ES F3/C2, token_rewrap.go): set by the boot scan, true when it
	// found a wrapped row or an untagged one the rewrap command may wrap, so
	// the lookup skips that form when none can exist.
	wrappedTokens atomic.Bool
	// tokenHasher is the token hasher fixed at boot (SetTokenHasher); nil →
	// built from the config per use.
	tokenHasher *auth.TokenHasher

	// mcpHTTPHandler is the v0.8.15.3 HTTP MCP transport (alternate
	// front-end to the stdio MCP server). Typed as http.Handler — NOT
	// *lcmcp.HTTPHandler — so this package does NOT import
	// internal/api/mcp. The coupling direction is one-way:
	// internal/api/mcp CONSUMES connector.Connector (implemented by
	// *Server here); internal/api/http stays unaware of MCP internals.
	// Nil = POST /v1/_mcp returns 503. Set via SetMCPHTTPHandler from
	// main.go after the handler is constructed.
	mcpHTTPHandler http.Handler

	// embedder is the v0.9.0 Vector Memory embedder. Same instance
	// the Memory tool holds. Nil = the /v1/_memory/reembed +
	// /v1/_memory/embed_stats endpoints return 503. Set via
	// SetEmbedder from main.go after the embedder is constructed.
	// Same wiring shape as the other late-bound deps above.
	embedder providers.Embedder
	// unitGenerator writes Document derived search units for
	// POST /v1/_document/derive_units (memory.unit_generator). nil = dry runs only.
	unitGenerator memrank.UnitGenerator

	// Build identifiers surfaced via /healthz so the Web UI topbar
	// can display the running binary's version instead of a stale
	// hard-coded string. Set via SetBuildInfo from cmd/loomcycle/main.go
	// after the buildVersion / buildCommit / buildTime vars have been
	// resolved (ldflags overrides → runtime/debug VCS stamp → "unknown").
	// Empty values render as "unknown" on /healthz.
	buildVersion string
	buildCommit  string
	buildTime    string
	// startedAt records process start so /healthz can report uptime
	// in seconds. Set in New().
	startedAt time.Time

	// runPhaseHook is told the name of each RunOnce phase, of each resume
	// phase ("resume." names) and of each sub-run start step ("subrun."
	// names), as it starts. A test seam only, nil in production: the order
	// pins (TestRunOnce_PhasesRunInTheirSecurityOrder,
	// TestResume_PhasesRunInTheirSecurityOrder,
	// TestPrepareSubRun_StepsRunInTheirSecurityOrder) record through it.
	runPhaseHook func(phase string)
	// volumeFileDecidedHook runs after a volume file download has decided to
	// serve and before it serves. A test seam only, nil in production:
	// TestVolumeFile_AWriterIsServedTheBytesItWasAllowed rewrites the file
	// there.
	volumeFileDecidedHook func()
}

// runPhase reports that a RunOnce or resume phase, or a sub-run start step,
// starts (runPhaseHook).
func (s *Server) runPhase(name string) {
	if s.runPhaseHook != nil {
		s.runPhaseHook(name)
	}
}

// New constructs a Server. If st is non-nil, every run is recorded as a
// session+run+events tuple in the store; pass nil to keep v0.2 behaviour.
//
// The Agent built-in tool is registered automatically here (not in
// cmd/loomcycle/main.go) because its SubAgentRunner closes over the
// Server's own runSubAgent method — we'd otherwise have a chicken-and-
// egg between tool list and Server. Per-agent allow-list still gates
// access (an agent without "Agent" in `tools` won't see it).
//
// The cancel registry is also constructed here. It's always present
// (empty if no run has started) so handler code can call its methods
// unconditionally without nil-checking.
// defaultMaxRequestBytes is the run-ingest body cap used when the operator
// hasn't set one (and the fallback for tests that build a bare config). 16 MiB
// fits inline base64 image content (RFC AT); LOOMCYCLE_MAX_REQUEST_BYTES tunes
// the configured value.
const defaultMaxRequestBytes = 16 << 20

// maxRequestBytes returns the configured run-ingest body cap, falling back to
// defaultMaxRequestBytes when unset (<=0) so a bare-config Server never caps at
// zero bytes (which MaxBytesReader would treat as "reject every body").
func (s *Server) maxRequestBytes() int64 {
	if n := s.cfg().Env.MaxRequestBytes; n > 0 {
		return n
	}
	return defaultMaxRequestBytes
}

// maxDocumentBytes bounds a POST /v1/_document body (set_asset base64 image
// payloads + large import_md docs). RFC BO. The Document tool caps the decoded
// image at the same 8 MiB, so the base64 body (1.33x) is the binding bound on
// an upload.
const maxDocumentBytes = 8 << 20

// maxClipAssetBody is the bound of a Document set_asset that carries a video
// or a sound (RFC IR ruling R4): the clip in base64, and room for the rest.
const maxClipAssetBody = (builtin.MaxClipAssetBytes+2)/3*4 + 64<<10

func New(cfg *config.Config, pr ProviderResolver, builtinTools []tools.Tool, sem *concurrency.Semaphore, st store.Store) *Server {
	s := &Server{
		// Always present: an operator hitting Debug on a run must get either an
		// arming or a clear refusal, never a silent no-op.
		breakpointReg: breakpoints.NewRegistry(),
		cfgHolder:     config.NewHolder(cfg),
		providers:     pr,
		tools:         builtinTools,
		sem:           sem,
		subRuns:       concurrency.NewSubRuns(cfg.Concurrency.MaxConcurrentSubRuns),
		store:         wrapStore(st),
		cancelReg:     cancel.NewRegistry(),
		turnCancelReg: turncancel.NewRegistry(),
		sessionLocks:  runner.NewSessionLockMap(),

		historyRecapSlots: make(chan struct{}, maxConcurrentHistoryRecaps),

		imageReencoder: &convert.InProcess{Images: vision.NewReencoder()},

		// The permit list is frozen at construction — the only way to change
		// the trust boundary is a restart with new yaml.
		hookPermits:    hooks.NewPermits(cfg.Hooks.PermitHostWiden.Owners),
		hookDispatcher: hooks.NewDispatcherWithPrivateHosts(nil, nil, cfg.Hooks.PrivateHostAllowlist),
		startedAt:      time.Now(),
		toolPanics:     tools.NewPanicCounter(),
		deprecatedUse:  newDeprecatedUse(slog.Default()),
	}
	s.hookDispatcher.SetRootMetadata(s.hookRootMetadata)
	// RFC BH: the turn-cancel registry builds its cancel cause via loop.TurnCancelCause
	// (the loop recognizes it to PARK the run instead of terminating). Injected here
	// so the leaf turncancel package stays free of internal/loop; wired at
	// construction so single-process AND cluster paths both fire the correct cause.
	s.turnCancelReg.SetCauseFor(loop.TurnCancelCause)
	// A team walk holds no turn token, so a cancel another replica routes here
	// for a walk running here reaches it through this.
	s.turnCancelReg.SetUnarmedStopper(s.stopLocalWalk)
	// RFC AW: per-scope token-budget tracker. limits.New(nil) is a no-op tracker
	// (Check always allows, Add no-ops), so a store-less server keeps today's
	// unlimited behavior. Seeded from the ledger at boot via SeedLimits.
	s.limits = limits.New(st)
	if st != nil {
		s.modelConfig = modelconfig.NewManager(st, s.cfg)
	}
	s.runRate = newRunRateLimiter(nil)
	// RFC DT: the throughput estimate (nil when timeout_scaling.mode is off).
	s.throughput = throughput.New(cfg, s.isLocalProvider, s.concreteModel)
	s.throughput.SetKnown(s.operatorsProvider)
	// F32: build the secret redactor from the process env (secret-classified
	// names only). Default-ON; LOOMCYCLE_REDACT_SECRETS=0 leaves s.redactor nil
	// (its methods are nil-safe, so makeRecordingEmit just skips redaction).
	if cfg.Env.RedactSecrets {
		s.redactor = newAtRestRedactor(os.Environ())
		// A value a run still in flight registered is never evicted from the
		// bounded runtime set: the cancel registry is the census of live runs.
		s.redactor.SetLiveness(s.liveRunIDs)
	}
	// RFC Z: build the runtime-wide context-transform chain once. The redact
	// plugin masks the same operator env-secret values + the Tier-B heuristic
	// patterns from the OUTBOUND request (vs F32's persisted-transcript path).
	// config.validate already rejected unknown names at load; a Build error
	// here is defensive — log it loudly rather than silently drop a transform.
	if cp, err := contextplugin.Build(cfg.ContextPlugins, secretEnvValues(os.Environ())); err != nil {
		slog.Error("context_plugins: build failed (chain disabled)", "err", err)
	} else {
		s.contextPlugins = cp
	}
	s.residentReg = newResidentRegistry() // RFC BK: resident interactive sub-agents
	s.codeAuthors = s.newCodeAuthors()
	for _, t := range builtinTools {
		s.giveCodeAuthors(t)
	}
	s.appRuns = newAppRuns(s.appEnabled, s.appMaxRequest, s.appDefGrant)
	s.appRuns.surfaceShared, s.appRuns.allowShared = s.appSurfaceShared, s.appAllowShared
	// Read through s at each call, never bound to the tracker built now.
	s.appRuns.limitCheck = func(tenantID, userID string) limits.Decision { return s.limits.Check(tenantID, userID) }
	s.appRuns.llm = s.appLlmChat
	// nil-safe: no redactor masks nothing.
	s.appRuns.redactJSON, s.appRuns.redact = s.redactor.ToolInput, s.redactor.String
	s.liveChildren = tools.NewLiveChildren(s.maxLiveChildren)
	s.tools = append(s.tools, &builtin.AgentTool{
		// Run drops the run_id (the common sequential/spawn path); RunDetailed
		// keeps it for the parallel_spawn ledger (RFC X Phase 3). Both drive
		// the same runSubAgent.
		Run: func(ctx context.Context, name, prompt, defID string) (string, error) {
			out, _, _, err := s.runAgentToolChild(ctx, name, prompt, defID)
			return out, err
		},
		// A closure rather than a bare method value: runSubAgent gained a
		// systemExtra param that only a TEAM STATE supplies, and the Agent tool's
		// SubAgentRunnerDetailed deliberately has no way to set it — a spawning
		// agent must not be able to prepend text to its child's system prompt.
		RunDetailed: func(ctx context.Context, name, prompt, defID string) (string, map[string]any, string, error) {
			return s.runAgentToolChild(ctx, name, prompt, defID)
		},
		// RFC BK resident sub-agents: open/send/poll/cancel/close drive a
		// persistent interactive child (the interactive fork of runSubAgent).
		OpenChild:    s.openResidentChild,
		SendChild:    s.sendResidentChild,
		PollChild:    s.pollResidentChild,
		CancelChild:  s.cancelResidentChildTurn,
		CloseChild:   s.closeResidentChild,
		LiveChildren: s.liveChildren,
		HoldRunTree:  s.holdRunTree,
		// LOOMCYCLE_MAX_AGENT_DEPTH, read on each call as the live-children
		// limit is.
		MaxDepth: s.maxAgentDepth,
		// v0.11.8 — per-agent max_concurrent_children cap for
		// Agent.parallel_spawn. Walks the same resolver chain as
		// sub-run dispatch (yaml > dynamic_agents > AgentDef
		// substrate) so substrate-edited overrides apply on the
		// next call without restart. Returns 0 = no override; the
		// tool falls back to DefaultMaxConcurrentChildren.
		CapLookup: func(ctx context.Context, callingAgent string) int {
			// RFC DC P2: a RUN's own cap wins, and it can only ever be NARROWER
			// than the definition's — applyResourceOverride refuses to raise it.
			// The lookup below resolves by agent NAME, which a per-run value has
			// no path through, so it rides ctx instead.
			if n := tools.PolicyOf(ctx).FanoutCap; n > 0 {
				return n
			}
			// RFC N: resolve within the calling run's tenant (carried via
			// ctx RunIdentity for in-loop callers).
			def, ok := s.lookupAgent(ctx, tenantFromCtx(ctx), callingAgent)
			if !ok {
				return 0
			}
			return def.MaxConcurrentChildren
		},
		// A team's own agent is reported under the name it runs as.
		ResolveName: s.agentRunName,
		// A child's timeout_ms stops while the runtime is paused.
		PauseSignal: s,
	})
	// F45: `Context op=tools` introspects the runtime-wide catalog via the
	// Context tool's Tools field. main.go can only set that to the PRE-server
	// list (builtinTools) — the AgentTool appended just above isn't in that
	// snapshot, so `Context op=tools` silently omitted Agent. The server owns
	// its tool set, so wire the catalog here, at serve time, AFTER the last
	// New()-time append: re-point any Context tool to the COMPLETE s.tools.
	for _, t := range s.tools {
		if ct, ok := t.(*builtin.Context); ok {
			ct.Tools = s.tools
			// RFC DT: `self` reports the run's model speed from this estimate.
			ct.Throughput = s.throughput
		}
		// A team's own agents list and load their team's skills through the
		// team version their run's scope records — the read their agents
		// resolve through.
		if sk, ok := t.(*builtin.SkillTool); ok && sk.TeamSkills == nil {
			sk.TeamSkills = s.teamSkillsForCaller
		}
		// The planes that call the Channel tool with no per-run catalog on the
		// policy (the MCP `channel` tool) resolve channels through the same
		// merged set a run's policy is built from, in the caller's tenant.
		if ch, ok := t.(*builtin.Channel); ok && ch.Catalog == nil {
			ch.Catalog = func(ctx context.Context) map[string]tools.ChannelDef {
				return s.mergedChannelDefs(ctx, true)
			}
		}
	}
	return s
}

// SetBuildInfo records the binary's identification triple. Called from
// cmd/loomcycle/main.go after the buildVersion/buildCommit/buildTime
// vars are resolved. The values flow through /healthz so the Web UI
// can render a real version label instead of a hard-coded string that
// drifts every release.
func (s *Server) SetBuildInfo(version, commit, builtAt string) {
	s.buildVersion = version
	s.buildCommit = commit
	s.buildTime = builtAt
}

// SetMCPFallback installs the optional MCP lazy-resolution fallback.
// Pass mcp.NewLazyResolver(...).Resolve here. Nil disables the
// fallback (per-run dispatchers behave exactly as before — unknown
// tool names return "tool not found" without any handshake retry).
//
// Mirrors the SetResolver pattern: tests that don't need lazy MCP
// recovery can omit this call entirely. Production wires it from
// cmd/loomcycle/main.go after the MCP pool is built.
func (s *Server) SetMCPFallback(fn tools.FallbackFunc) {
	s.mcpFallback = fn
}

// SetMCPRegistryRefresh installs the reload the post-restore refresh runs over
// the MCP server registry. Nil leaves restored MCP server defs dormant until
// the next boot, as they were before the refresh existed.
func (s *Server) SetMCPRegistryRefresh(fn func(ctx context.Context) (int, error)) {
	s.mcpRegistryRefresh = fn
}

// DynamicToolEnumerator lists a tenant's post-boot tools for a run that names
// wantServers, and the MCP servers of those whose tools it could not list.
type DynamicToolEnumerator func(ctx context.Context, tenantID string, wantServers map[string]bool) ([]tools.Tool, []tools.MCPDiscoveryFailure)

// SetDynamicToolEnumerator installs the optional post-boot tool advertiser.
// fn returns the substrate-registered tools (dynamic MCP + A2A) currently
// available for the passed tenant; the run-creation path folds them into the
// candidate set before the tools filter, so post-boot registrations
// are advertised to the model without a restart. Nil-safe; wired in main.go
// after the registries + pool are built.
//
// RFC N FIX 2-mcp: fn takes the run's authoritative tenant EXPLICITLY rather
// than deriving it from ctx — see candidateTools.
//
// F33: fn also takes wantServers — the set of dynamic MCP server names this run
// references via its tools. The enumerator advertises every server's
// CACHED tools regardless, but only HANDSHAKES a referenced server whose cache
// is empty, so a dynamic-MCP-only agent sees its tools at run start (not just on
// a first call that, with nothing advertised, the model never makes).
func (s *Server) SetDynamicToolEnumerator(fn DynamicToolEnumerator) {
	s.dynamicTools = fn
}

// candidateTools returns the boot-time tool set plus any post-boot
// substrate-registered tools, so the per-run tools filter (and thus
// the advertised catalog) sees dynamically-registered tools. The boot set is
// the floor; a dynamic tool that duplicates a boot-set name collapses in
// filterTools's by-name map (last writer wins; both wrap the same upstream).
//
// RFC N FIX 2-mcp: tenantID is the run's authoritative tenant, passed
// EXPLICITLY by the caller. The entry sites call this BEFORE WithRunIdentity
// is stamped on ctx, so a ctx-derived tenant would be "" for non-HTTP-principal
// spawn surfaces — and the run would advertise the wrong tenant's MCP tools.
//
// F33: agentAllowed is the agent's declared tools. We derive the set of
// dynamic MCP servers it references (referencedDynamicMCPServers) and hand it to
// the enumerator so a referenced server with no cached tools is handshaked and
// advertised at run start. A referenced server whose handshake failed is
// returned for the run to report (emitMCPDiscoveryFailures).
func (s *Server) candidateTools(ctx context.Context, tenantID string, agentAllowed []string) ([]tools.Tool, []tools.MCPDiscoveryFailure) {
	var dyn []tools.Tool
	var failed []tools.MCPDiscoveryFailure
	if s.dynamicTools != nil {
		dyn, failed = s.dynamicTools(ctx, tenantID, referencedDynamicMCPServers(agentAllowed))
	}
	// RFC BC: advertise the connected principal's client-tools so the model sees
	// them (filterTools then narrows to the agent's `client:*` grant). Delegating
	// tools.Tools — Dispatcher.Execute calls their Execute directly, which routes
	// to the live WebSocket. Empty when nothing is connected.
	ct := clienttools.Candidates(s.clientTools, s.clientToolKey(ctx, tenantID), clientToolTimeout)
	if len(dyn) == 0 && len(ct) == 0 {
		return s.tools, unlistedServers(failed, nil)
	}
	out := make([]tools.Tool, 0, len(s.tools)+len(dyn)+len(ct))
	out = append(out, s.tools...)
	out = append(out, dyn...)
	out = append(out, ct...)
	return out, unlistedServers(failed, dyn)
}

// unlistedServers drops a failure whose server's tools are in listed all the
// same: a tenant's own server that shadows a yaml one is looked at once under
// each, and either look that lists it is enough. One server is reported once.
func unlistedServers(failed []tools.MCPDiscoveryFailure, listed []tools.Tool) []tools.MCPDiscoveryFailure {
	var out []tools.MCPDiscoveryFailure
	for _, f := range failed {
		prefix := strings.TrimSuffix(f.Tool, "*")
		if slices.ContainsFunc(listed, func(t tools.Tool) bool { return strings.HasPrefix(t.Name(), prefix) }) ||
			slices.ContainsFunc(out, func(o tools.MCPDiscoveryFailure) bool { return o.Tool == f.Tool }) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// clientToolKey resolves the (tenant, subject) a run's client-tools are filed
// under (RFC BC). Prefers RunIdentity when stamped (sub-agent / in-loop paths),
// else the request principal (top-level run-start, before RunIdentity is set) —
// both resolve to the same authoritative pair.
func (s *Server) clientToolKey(ctx context.Context, tenantID string) clienttools.PrincipalKey {
	if rid := tools.RunIdentity(ctx); rid.UserID != "" {
		return clienttools.PrincipalKey{Tenant: rid.TenantID, Subject: rid.UserID}
	}
	subject := ""
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		subject = p.Subject
	}
	return clienttools.PrincipalKey{Tenant: tenantID, Subject: subject}
}

// referencedDynamicMCPServers extracts the set of MCP server names an agent's
// tools patterns reference, for the F33 run-start handshake. A pattern
// of the shape `mcp__<server>__<tool>` or the wildcard `mcp__<server>__*`
// contributes <server>; any other pattern (a native tool, a bare `*`, an
// `a2a__…` peer) contributes nothing — those don't gate on dynamic MCP
// discovery. The names are the SANITISED server segment as it appears in the
// advertised tool name, so they line up with the enumerator's comparison.
func referencedDynamicMCPServers(patterns []string) map[string]bool {
	var out map[string]bool
	for _, p := range patterns {
		rest, ok := strings.CutPrefix(p, "mcp__")
		if !ok {
			continue
		}
		// server is everything up to the first "__" separating it from the tool.
		server, _, ok := strings.Cut(rest, "__")
		if !ok || server == "" {
			continue
		}
		if out == nil {
			out = make(map[string]bool)
		}
		out[server] = true
	}
	return out
}

// MCPPoolInspector returns the cached tools/list result for an MCP
// server name as already-JSON-marshaled bytes ([{name, description,
// input_schema}, …]) or nil when the Pool has no cached entry. The
// "already JSON" wire keeps this package free of internal/tools/mcp
// imports — the http layer doesn't need ToolDescriptor's Go shape,
// only the marshaled output for embedding into the library response.
type MCPPoolInspector func(name string) json.RawMessage

// SetMCPPoolInspector wires the live Pool's PeekTools accessor so the
// v0.9.x /v1/_library/mcp-servers endpoint can enumerate static
// servers' tool lists. Nil leaves the inspector unset — static MCP
// entries in the library response will omit `discovered_tools`.
func (s *Server) SetMCPPoolInspector(fn MCPPoolInspector) {
	s.mcpPoolInspector = fn
}

// SetMetricsSampler installs the v0.8.x metrics sampler so the
// /v1/_metrics/* endpoints have a backing object. Nil is the
// default — endpoints return 503 until this is called.
func (s *Server) SetMetricsSampler(m *metrics.Sampler) {
	s.metricsSampler = m
}

// SetSkillSet installs the static skills.Set so v0.8.22 SkillDef
// per-run resolution can fall back to the static body when a skill
// name has no DB-active SkillDef row. Nil is fine — the per-run
// resolver tolerates nil (no override).
func (s *Server) SetSkillSet(set *skills.Set) {
	s.skillSet = set
}

// SetLifetime gives the server the context that ends when the process stops
// serving. Until it is called that is context.Background().
func (s *Server) SetLifetime(ctx context.Context) { s.lifeCtx = ctx }

// lifetime is the server's lifetime context (SetLifetime).
func (s *Server) lifetime() context.Context {
	if s.lifeCtx == nil {
		return context.Background()
	}
	return s.lifeCtx
}

// SetPauseManager installs the v0.8.17 pause/resume coordinator so the
// /v1/_pause, /v1/_resume, /v1/_state endpoints have a backing manager.
// Nil is the default — endpoints return 503 until this is called.
// Same wiring shape as SetMetricsSampler.
//
// It also has the manager record each pause on every run live when it
// begins, not only on the runs that park for it (Manager.SetRunPauseRecorder).
func (s *Server) SetPauseManager(m *pause.Manager) {
	s.pauseMgr = m
	if m != nil && s.store != nil {
		m.SetRunPauseRecorder(func(ctx context.Context, runID string, since, until time.Time) error {
			return recordRunPause(ctx, s.store, runID, since, until)
		})
	}
	// RFC ES F1: a shutdown stops the current turn of an interactive (or
	// resident) run that has not parked in time, so it parks waiting for its
	// next message instead of being left inside its model call for the
	// stale-run sweeper. Only an armed turn: a run with none has no turn to
	// stop, and CancelLocal's unarmed fallback is for team walks.
	if m != nil && s.turnCancelReg != nil {
		reg := s.turnCancelReg
		m.SetShutdownTurnCanceller(func(runID string) {
			if reg.IsArmed(runID) && s.stopParksRun(runID) {
				reg.CancelLocal(runID, shutdownTurnCancelReason)
			}
		})
	}
}

// stopParksRun is turnMayBeStopped for a run known by its id. A run that
// cannot be read is one: every armed run but a member's is.
func (s *Server) stopParksRun(runID string) bool {
	if s.store == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	run, err := s.store.GetRun(ctx, runID)
	return err != nil || turnMayBeStopped(run)
}

// shutdownTurnCancelReason is the reason a turn stopped by the shutdown
// carries on its turn_cancelled event.
const shutdownTurnCancelReason = "the runtime is shutting down"

// replicaLister is the minimum read surface of *coord.ReplicaStore
// the server needs: the healthz cluster view lists the replicas, and the
// paused-run resume asks whether a run's owning replica is still alive.
// Declared here (not in coord) so tests can stub it without importing the
// live Postgres-backed type.
type replicaLister interface {
	ListReplicas(ctx context.Context) ([]coord.Replica, error)
	coord.ReplicaLiveness
}

// SetCoord installs the v0.12.0 multi-replica HA bus + replicas table
// reader. When called with non-nil arguments, /healthz starts including
// `replica_id` + `replicas[]` fields in its response. When unset (the
// default), /healthz returns the same response shape as v0.11.x and no
// cluster-mode code paths run. Phase 1 wires this; Phases 2-6 build
// publishers/subscribers on top of the backplane.
func (s *Server) SetCoord(bp coord.Backplane, rs replicaLister, replicaID string) {
	s.backplane = bp
	s.replicaStore = rs
	s.replicaID = replicaID
}

// PauseManager returns the wired pause manager (or nil). Read-only
// accessor for components outside this package (e.g. main.go's
// graceful shutdown path, MCP handlers that bridge into the same
// state). Don't expose mutation through this — use SetPauseManager.
func (s *Server) PauseManager() *pause.Manager {
	return s.pauseMgr
}

// SetEmbedder installs the v0.9.0 Vector Memory embedder so the
// /v1/_memory/reembed + /v1/_memory/embed_stats endpoints have a
// backing object. Nil is the default — those endpoints return 503
// until this is called. Same wiring shape as SetMetricsSampler.
func (s *Server) SetEmbedder(e providers.Embedder) {
	s.embedder = e
}

// SetMCPHTTPHandler installs the v0.8.15.3 HTTP MCP transport handler
// so the POST /v1/_mcp endpoint has a backing dispatcher. Nil is the
// default — the endpoint returns 503 until this is called.
//
// Typed as http.Handler (the standard library interface) rather than
// *lcmcp.HTTPHandler so this package gains no import of
// internal/api/mcp. main.go wires the concrete handler; this package
// never sees its type.
func (s *Server) SetMCPHTTPHandler(h http.Handler) {
	s.mcpHTTPHandler = h
}

// SetSystemPublisher installs the v0.8.6 system-channels publisher.
// Without this call, POST /v1/_channels/_system/{name}/publish
// refuses every request with 503. Wired from cmd/loomcycle/main.go
// after the Store is open + the Bus/Scheduler are constructed.
func (s *Server) SetSystemPublisher(p channels.SystemPublisher) {
	s.systemPublisher = p
}

// SetChannelHookStats wires the channel-hook worker's counters into /metrics.
// Boot wiring only.
func (s *Server) SetChannelHookStats(f func() channelhooks.Stats) { s.channelHookStats = f }

// SetCryptoStats wires the Crypto tool's op counters into /metrics. Boot
// wiring only.
func (s *Server) SetCryptoStats(f func() map[string]uint64) { s.cryptoStats = f }

// SetCalcStats wires the Calc tool's refusal counters into /metrics.
func (s *Server) SetCalcStats(f func() map[string]uint64) { s.calcStats = f }

// SetExtractionStats wires the File tool's extraction budget into /metrics.
// Boot wiring only.
func (s *Server) SetExtractionStats(f func() (limit, inFlight, waiting int)) { s.extractionStats = f }

// SetConversionStats wires the conversion worker pool into /metrics (RFC GO
// §5.10).
func (s *Server) SetConversionStats(f func() convert.PoolStats) { s.conversionStats = f }

// SetWorkspaceStats wires the workspace worker dispatcher into /metrics (RFC
// GW). Boot wiring only.
func (s *Server) SetWorkspaceStats(f func() workspace.Stats) { s.workspaceStats = f }

// workspaceReleaser is what the run end and a spawn need of the workspace bookkeeping
// (internal/workspace/lifecycle.Manager).
type workspaceReleaser interface {
	ReleaseRun(ctx context.Context, runID string) error
	// Share makes a spawn's workspace shares with its child (RFC GW P8).
	Share(ctx context.Context, o lifecycle.Owner, name string, p lifecycle.Peer, access string, connect bool) (store.WorkspaceRow, error)
	// ForkForChild makes a spawn's workspace forks for its child (RFC GW P6).
	ForkForChild(ctx context.Context, parent lifecycle.Owner, f lifecycle.ChildFork) (store.WorkspaceRow, error)
	// EraseDurable removes a user's durable workspaces: their erasure
	// (RFC GW P12 ruling Q2).
	EraseDurable(ctx context.Context, tenantID, userID string) (int, error)
}

// SetWorkspaceExposures serves the workspaces' exposed ports (RFC GW §5.3)
// with workspace.expose's bounds (resolved), and each shared surface
// member's bound on open requests (workspace.surface.sharing.
// max_connections_per_member; 0 is its default). Boot wiring only.
func (s *Server) SetWorkspaceExposures(x workspaceExposures, c config.WorkspaceExposeConfig, memberConns int) {
	s.exposures = newExposureHandler(x, exposeRouteLimits{MaxConnections: c.MaxConnections, MemberConnections: memberConns,
		RequestsPerSecond: c.RequestsPerSecond, BytesPerSecond: c.BytesPerSecond, MaxMessageBytes: c.MaxMessageBytes,
		SocketIdle: time.Duration(c.IdleTimeoutS) * time.Second, SocketLifetime: time.Duration(c.SocketLifetimeS) * time.Second})
	// A page's socket re-checks its credential as the document feed does.
	s.exposures.reauth = s.reauthenticateExposureSocket
	s.exposures.expiry = s.exposureSocketExpiry
	// A frame's capability (RFC HI §1): the route checks its life.
	s.exposures.frame = s.exposureFrameAdmission
	// A FluidUI surface is served by the core (RFC HM Amendments 1, 2). The
	// link's handler is set later in boot (SetFluidIntake), so it is read
	// at each request, never captured here.
	s.exposures.fluid = s.fluidSurface
}

// exposureFrameAdmission verifies a frame request's capability for the
// route's check of its life against the page's lease.
func (s *Server) exposureFrameAdmission(frameCap, id string) (frameAdmission, bool) {
	c, reason := s.verifiedExposureFrame(frameCap, id)
	if reason != "" {
		return frameAdmission{}, false
	}
	return frameAdmission{claims: c, maxLease: s.exposeMaxLease}, true
}

// handleWorkspaceExposure serves the route, or 404 with no bookkeeping.
func (s *Server) handleWorkspaceExposure(w http.ResponseWriter, r *http.Request) {
	if s.exposures == nil {
		setExposureHeaders(w.Header())
		exposureNotFound(w)
		return
	}
	s.exposures.ServeHTTP(w, r)
}

// SetWorkspaces gives the server the workspace bookkeeping, so a run's
// workspaces are released when it ends (RFC GW). Boot wiring only.
func (s *Server) SetWorkspaces(w workspaceReleaser) { s.workspaces = w }

// SetConverter sends this server's own conversions (the /v1/audio routes'
// media conversion and encoding, OCR and describe-images re-encoding) to the
// worker pool (RFC GO P2). Called once at boot, before FileOCR.
func (s *Server) SetConverter(c convert.Client) {
	s.converter = c
	if c != nil {
		s.imageReencoder = c
	}
}

// SetInterruptionBus wires the v0.8.16 in-process notification bus
// used by the Interruption-resolve HTTP handler to wake the blocked
// tool. Same Bus instance the Channel tool uses.
// SetSteerRegistry wires the operator-steering registry (PR 2). nil leaves
// steering disabled. Called once at boot.
func (s *Server) SetSteerRegistry(r *steer.Registry) {
	s.steerReg = r
}

func (s *Server) SetInterruptionBus(b *channels.Bus) {
	s.interruptionBus = b
}

// SetChannelBus wires the v0.9.x in-process notification bus used by
// SubscribeChannel (Connector + HTTP) to wake long-poll subscribers
// on publish. Same instance as the in-band Channel tool's Bus —
// reusing one bus per process keeps wake-up paths uniform and ensures
// agent publishes wake wire-side subscribers and vice versa.
func (s *Server) SetChannelBus(b *channels.Bus) {
	s.channelBus = b
}

// SetRunStateBus wires the v0.9.x run-state pub/sub bus that backs
// GET /v1/users/{user_id}/agents/stream. Without this call the SSE
// endpoint refuses with 503. Constructed once per process in main.go.
func (s *Server) SetRunStateBus(b *runstate.Bus) {
	s.runStateBus = b
}

// RunStateBus exposes the wired run-state bus for v0.12.3 Phase 4
// main.go wiring of the cluster-mode backplane fanout. Returns nil
// when the bus hasn't been set.
func (s *Server) RunStateBus() *runstate.Bus {
	return s.runStateBus
}

// Backplane exposes the wired v0.12.0 coord.Backplane for Phase 4's
// pause manager wiring (which runs AFTER SetCoord so it can't see
// the bp variable scoped to the cluster init block). Returns nil
// when coord wasn't wired (single-replica mode).
func (s *Server) Backplane() coord.Backplane {
	return s.backplane
}

// ChannelBus exposes the wired channel bus for the same Phase 4
// reason as RunStateBus. Returns nil when unwired.
func (s *Server) ChannelBus() *channels.Bus {
	return s.channelBus
}

// SetMCPServerDefTool wires the v0.9.x MCPServerDef substrate tool.
// Without this call, Connector.MCPServerDef + POST /v1/_mcpserverdef
// + the LoomCycle MCP meta-tool all refuse with "not configured".
// Set from main.go once the tool + dynamic registry + pool are built.
func (s *Server) SetMCPServerDefTool(t tools.Tool) {
	s.mcpServerDefTool = t
}

// SetScheduleDefTool wires the v1.x ScheduleDef substrate tool.
// Without this call, Connector.ScheduleDef + POST /v1/_scheduledef
// + the future LoomCycle MCP meta-tool all refuse with "not
// configured". Set from main.go once the tool is built. The tool
// only needs the store + cfg, so it can be constructed earlier
// than the MCP-dependent MCPServerDef tool.
func (s *Server) SetScheduleDefTool(t tools.Tool) {
	s.scheduleDefTool = t
}

// SetHookDefTool wires the HookDef substrate tool. Without this call,
// Connector.HookDef + POST /v1/_hookdef + the gRPC RPC + the MCP meta-tool all
// refuse with "not configured".
func (s *Server) SetHookDefTool(t tools.Tool) {
	s.giveCodeAuthors(t)
	s.hookDefTool = t
}

// SetHookCredentials gives channel create and update the credential store
// their inline webhooks' headers are checked against. Call during boot wiring.
func (s *Server) SetHookCredentials(c *builtin.PeerCredentials) { s.hookCredentials = c }

// SetEgressRouteDefTool wires the EgressRouteDef tool. Without this call,
// Connector.EgressRouteDef + POST /v1/_egressroutedef + the gRPC RPC + the MCP
// meta-tool all refuse with "not configured".
func (s *Server) SetEgressRouteDefTool(t tools.Tool) {
	s.egressRouteDefTool = t
}

// SetOutboundWebhookDefTool wires the OutboundWebhookDef tool. Without this
// call, Connector.OutboundWebhookDef + POST /v1/_outboundwebhookdef + the gRPC
// RPC + the MCP meta-tool all refuse with "not configured".
func (s *Server) SetOutboundWebhookDefTool(t tools.Tool) {
	s.outboundWebhookDefTool = t
}

// SetFontDefTool wires the FontDef tool. Without this call, Connector.FontDef
// + POST /v1/_fontdef + the gRPC RPC + the MCP meta-tool all refuse with "not
// configured".
func (s *Server) SetFontDefTool(t tools.Tool) {
	s.fontDefTool = t
}

// SetTeamDefTool wires the RFC AP TeamDef substrate tool. Without this call,
// Connector.TeamDef + POST /v1/_teamdef + the LoomCycle MCP meta-tool all refuse
// with "not configured". The tool only needs the store + byte caps, so it can be
// constructed alongside ScheduleDef in main.go.
// SetAdvisoryLock wires the cluster singleton coordinator used by the
// team-subscription sweep. Mirrors the scheduler's SetFanoutCoordination:
// optional, and absent means single-process.
func (s *Server) SetAdvisoryLock(l jobLock) { s.advisoryLock = l }

// jobLock runs work on one replica at a time: *coord.AdvisoryLock, or
// *coord.Leases, which pins no connection meanwhile.
type jobLock interface {
	TryRun(ctx context.Context, lockKey int64, fn func(ctx context.Context) error) (bool, error)
}

func (s *Server) SetTeamDefTool(t tools.Tool) {
	s.giveCodeAuthors(t)
	// Wire execution into the tool: op=run walks a team's graph, spawning each
	// state's agent via the same runSubAgent path the Agent tool uses — it
	// inherits the caller's tenant/identity + operator-key restriction from ctx
	// RunIdentity and registers with the cancel registry. main.go constructs the
	// tool with only the store + byte caps; the runner lives on the server, so
	// inject it here (mirrors the AgentTool.Run closure above).
	//
	if td, ok := t.(*builtin.TeamDef); ok {
		if td.Spawn == nil {
			td.Spawn = func(ctx context.Context, name string, p teamrun.Prompt, defID string) (teamrun.SpawnResult, error) {
				// p.System is the STATE's role, appended to the agent's own system
				// prompt rather than replacing it (see runSubAgent's systemExtra).
				// This is what makes a fan-out of N roles one AgentDef and N states.
				//
				// Team members thread results as strings today; a stateful member's
				// Σ hand-off is a separate follow-on (teamrun is string-only
				// end-to-end). Drop state here — the Agent-tool fan-out carries it.
				// The child run id makes the member addressable (RFC DI); it is
				// returned on failure too, since a failed member is the one worth
				// opening.
				return s.runTeamMember(ctx, name, p, defID)
			}
		}
		if td.Admit == nil {
			td.Admit = s.admitTeamRun
		}
		if td.ExistingWalk == nil {
			td.ExistingWalk = s.existingTeamWalk
		}
		if td.PauseSignal == nil {
			td.PauseSignal = s // a state's timeout_ms stops while the runtime is paused
		}
		if td.OperatorKeyGate == nil {
			td.OperatorKeyGate = func() bool { return s.cfg().Env.OperatorKeyRestriction }
		}
		if td.Channels == nil {
			td.Channels = func(ctx context.Context, d teamgraph.Definition) teamrun.ChannelIO {
				// Returning a TYPED nil through an interface would be a non-nil
				// interface holding nil — the classic Go trap, and here it would
				// turn "no store" into a nil-pointer panic inside the walk.
				if io := s.newTeamChannelIO(ctx, d); io != nil {
					return io
				}
				return nil
			}
		}
		if td.Documents == nil {
			td.Documents = teamDocumentReader{srv: s}
		}
		if td.WalkRun == nil {
			// A team walk becomes a real run, so every run-scoped surface —
			// breakpoints, the Interruption ask a pause is answered through,
			// cancel — has a handle to reach it by. Without it, op=run over the
			// substrate route had no run id and no Interruption policy, and an
			// armed breakpoint aborted the walk instead of pausing it.
			td.WalkRun = s.openTeamWalkRun
		}
		if td.WalkQueue == nil {
			td.WalkQueue = s
		}
		if td.RecordDecision == nil {
			td.RecordDecision = s.recordWalkDecision
		}
		if td.RecordProgress == nil {
			td.RecordProgress = s.recordWalkProgress
		}
		if td.RecordStep == nil {
			td.RecordStep = s.recordWalkStep
		}
		if td.AskHuman != nil {
			// A walk's pause asks a person without a model, so nothing recorded
			// it: wrapped, its run reads and streams as waiting on the ask.
			td.AskHuman = s.walkAwareAsk(td.AskHuman)
		}
		if td.ArmWalkTriggers == nil {
			// A team's own schedules tick only while a walk of the team runs:
			// armed when op=run starts the walk, disarmed when it ends.
			td.ArmWalkTriggers = s.armWalkTriggers
		}
		if td.LiveBreakpoints == nil {
			// Ad-hoc Run → Debug: the walk reads its arming from a set this
			// server can still write to, so a state can be armed after the run
			// started. Without this the run argument is the only way in, and
			// the case an operator is actually in — watching a wave go wrong —
			// has nothing to write to.
			td.LiveBreakpoints = s.openTeamBreakpoints
		}
		if td.ChannelCatalog == nil {
			// The same merged set the per-agent channel policy is built from, so
			// "declared" means one thing everywhere. Read through the server
			// rather than the ctx policy, which makes the preflight behave
			// identically on every transport — including the def-authoring
			// planes that carry no channel catalog on the policy at all.
			td.ChannelCatalog = func(ctx context.Context) map[string]tools.ChannelDef {
				return s.mergedChannelDefs(ctx, true)
			}
		}
		if td.AgentExists == nil {
			// The same lookup op=run resolves a member through, so verify cannot
			// call a team runnable that run would refuse.
			//
			// Outside any team scope, even when the verify comes from an agent
			// running inside one: verify is about the definition it was given,
			// whose own agents it checks against that definition itself.
			td.AgentExists = func(ctx context.Context, name string) bool {
				_, ok := s.lookupAgent(store.WithTeamScope(ctx, store.TeamScope{}), tenantFromCtx(ctx), name)
				return ok
			}
		}
		if td.MaxWave == 0 {
			// The same ceiling the external fan-out surface uses. One number for
			// "how many runs may one call start", so an operator who tunes it
			// tunes both rather than discovering a second one later.
			td.MaxWave = connector.MaxBatchSpawns
		}
		if td.LiveChildren == nil {
			// A walk run in poll mode is one of its caller's children, counted
			// against the same per-run limit as the Agent tool's.
			td.LiveChildren = s.liveChildren
		}
		if td.WaveContext == nil {
			td.WaveContext = func(ctx context.Context, walkID, waveID string, index int) context.Context {
				return store.WithWaveTask(ctx, store.WaveTask{WalkID: walkID, WaveID: waveID, Index: index})
			}
		}
		if td.WalkContext == nil {
			td.WalkContext = func(ctx context.Context, walkID, state string, visit int) context.Context {
				return store.WithWalkTask(ctx, store.WalkTask{WalkID: walkID, State: state, Visit: visit})
			}
		}
	}
	s.teamDefTool = t
}

// admitTeamRun gates a `TeamDef op=run` once, before the walk. op=run is a
// run-trigger reachable over HTTP /v1/_teamdef + the MCP teamdef meta-tool that
// does NOT pass through RunOnce, so without this a direct call would spawn a
// team's agents with none of RunOnce's admission. It enforces, and returns a ctx
// the walk (and thus every spawned sub-run) runs under:
//   - the agent-depth bound (op=run bypasses AgentTool.Execute's guard, so the
//     walk counts as one nesting level — its agents + any nested op=run are
//     bounded like sub-agents);
//   - the RFC AW token-budget hard ceiling (refuse before spawning anything);
//   - the RFC AX operator-key restriction and the isolation bit (the caller's
//     principal and the calling run's own bits, most restrictive wins),
//     stamped on the RunIdentity + provider ctx so restricted callers can't fall
//     back to the operator's keys through the spawned agents.
func (s *Server) admitTeamRun(ctx context.Context) (context.Context, error) {
	// A walk starts many agents under one name; an allowlist of agent names
	// cannot describe it.
	if err := s.refuseAgentlessCall(ctx, "a team walk", ""); err != nil {
		return nil, err
	}
	// A walk records its input and each decision it takes. A no-trace run
	// that started one would be storing its content through it.
	if tools.RunIdentity(ctx).Retention == retentionmode.None {
		return nil, &noTraceRefusal{Status: 403, Msg: "a no-trace run cannot start a team walk: a walk records its input and its decisions"}
	}
	// The same for a caller whose token makes its runs no-trace: the walk
	// would store what the token says is never stored.
	if p, ok := auth.PrincipalFromContext(ctx); ok && p.Restrictions.Retention == retentionmode.None {
		return nil, &noTraceRefusal{Status: 403, Msg: "this token's runs are no-trace, so it cannot start a team walk: a walk records its input and its decisions"}
	}
	// A walk started directly is a run start. One started by an agent's own
	// tool is not counted (admitPrincipalRate skips a call from inside a run).
	// Nor is the turn of one that waited: it was counted, and its depth held to
	// the bound, when it was accepted.
	turn := builtin.IsWalkTurn(ctx)
	if !turn {
		if err := s.admitPrincipalRate(ctx); err != nil {
			return nil, err
		}
		if limit := s.maxAgentDepth(); builtin.AgentDepth(ctx) >= limit {
			return nil, fmt.Errorf("team run exceeds max agent depth %d (nested too deep)", limit)
		}
	}
	id := tools.RunIdentity(ctx)
	if dec := s.limits.Check(id.TenantID, id.UserID); !dec.Allowed {
		return nil, fmt.Errorf("%w: %s", runner.ErrTokenLimitExceeded, dec.Refusal.Message)
	}
	// A walk acts as its user, and its members start through the sub-run
	// path, which never meets a run's start: a deleted, disabled or erased
	// user starts no walk.
	if err := s.refuseRemovedOwner(ctx, id.TenantID, id.UserID); err != nil {
		var refusal *ownerRemovedRefusal
		if turn && errors.As(err, &refusal) && refusal.reason == reasonOwnerUnchecked {
			return nil, fmt.Errorf("%w: %w", builtin.ErrWalkNotYet, err)
		}
		return nil, err
	}
	// The more restrictive of the caller's principal and the run it walks from
	// (op=run is also an agent tool): a run's bits outlive a looser principal on
	// its ctx — a draft started by another user keeps its creator's — so the
	// principal must not win over them, or the walk's agents escape the run.
	restricted := tools.AuthorOperatorKeyRestricted(ctx, s.cfg().Env.OperatorKeyRestriction) ||
		s.tenantDeniesOperatorKey(ctx, id.TenantID)
	id.OperatorKeyRestricted = restricted
	id.Isolated = tools.AuthorIsolated(ctx)
	ctx = tools.WithRunIdentity(ctx, id)
	ctx = providers.WithOperatorKeyAllowed(ctx, !restricted)
	if !turn {
		ctx = builtin.IncrementAgentDepth(ctx)
	}
	return ctx, nil
}

// SetA2AServerCardDefTool wires the v1.x RFC G A2AServerCardDef substrate
// tool. Without this call, Connector.A2AServerCardDef +
// POST /v1/_a2aservercarddef + the LoomCycle MCP meta-tool all refuse with
// "not configured". The tool only needs the store + cfg, so it can be
// constructed alongside ScheduleDef in main.go.
func (s *Server) SetA2AServerCardDefTool(t tools.Tool) {
	s.a2aServerCardDefTool = t
}

// SetA2AAgentDefTool wires the v1.x RFC G A2AAgentDef substrate tool.
// Without this call, Connector.A2AAgentDef + POST /v1/_a2aagentdef + the
// LoomCycle MCP meta-tool all refuse with "not configured".
func (s *Server) SetA2AAgentDefTool(t tools.Tool) {
	s.a2aAgentDefTool = t
}

// SetWebhookDefTool wires the v1.x RFC H WebhookDef substrate tool.
// Without this call, Connector.WebhookDef + POST /v1/_webhookdef + the
// LoomCycle MCP meta-tool all refuse with "not configured". The tool
// only needs the store + cfg, so it can be constructed alongside the
// A2A substrate tools in main.go.
func (s *Server) SetWebhookDefTool(t tools.Tool) {
	s.webhookDefTool = t
}

// SetMemoryBackendDefTool wires the RFC I MR-3a MemoryBackendDef
// substrate tool. Without this call, Connector.MemoryBackendDef + POST
// /v1/_memorybackenddef + the LoomCycle MCP meta-tool all refuse with
// "not configured". The tool only needs the store + cfg, so it can be
// constructed alongside the other substrate tools in main.go.
func (s *Server) SetMemoryBackendDefTool(t tools.Tool) {
	s.memoryBackendDefTool = t
}

// SetDocumentSourceDefTool wires the RFC CE DocumentSourceDef substrate tool.
// Without this call, Connector.DocumentSourceDef + POST /v1/_documentsourcedef
// + the LoomCycle MCP meta-tool all refuse with "not configured". The tool only
// needs the store + cfg, so it is constructed alongside the other substrate
// tools in main.go.
func (s *Server) SetDocumentSourceDefTool(t tools.Tool) {
	s.documentSourceDefTool = t
}

// SetOperatorTokenDefTool wires the RFC L OperatorTokenDef substrate
// tool. Without this call, Connector.OperatorTokenDef + POST
// /v1/_operatortokendef + the gRPC RPC + the MCP meta-tool all refuse
// with "not configured".
func (s *Server) SetOperatorTokenDefTool(t tools.Tool) {
	s.operatorTokenDefTool = t
}

// SetEraseAudit wires the sink subject erasure records to.
//
// NIL IS NOT "no audit" HERE — it is "erasure is unavailable". Every other consumer of
// this sink treats recording as best-effort observability, which is right for them;
// erasure is the one operation nothing can undo, so a deployment that cannot write the
// record does not get to perform the deletion. handleErasureExecute enforces that.
func (s *Server) SetEraseAudit(sink audit.Sink) {
	s.eraseAudit = sink
}

// SetSqlMem wires the RFC AA SQL Memory manager so the server can drop a
// run-scope SQL database when the top-level run completes. Nil leaves the
// run-scope drop a no-op (the subsystem is disabled).
func (s *Server) SetSqlMem(m *sqlmem.Manager) {
	s.sqlMem = m
}

// Redactor returns the server's secret redactor (nil when redaction is
// disabled). Exposed so the Memory tool's SQL audit reuses the SAME redactor
// the server built from the secret-classified env — one source of truth for
// what counts as a secret. The returned *Redactor's methods are nil-safe.
func (s *Server) Redactor() *redact.Redactor { return s.redactor }

// newDispatcher centralises Dispatcher construction so the three call
// sites (a fresh run, a resumed one, a sub-run) all pick up the
// fallback automatically. With s.mcpFallback nil this is identical
// to tools.NewDispatcher(allowedTools).
//
// toolModes is the run's definition's tool_modes (RFC GL). A parameter, not a
// setter each site may forget: every run's dispatcher is built here, so every
// call the run makes (the model's, a code-js agent's, a hook's, a tool's
// through the run's dispatcher) is held to the modes.
func (s *Server) newDispatcher(allowedTools []tools.Tool, toolModes map[string]string) *tools.Dispatcher {
	var d *tools.Dispatcher
	if s.mcpFallback == nil {
		d = tools.NewDispatcher(allowedTools)
	} else {
		d = tools.NewDispatcherWithFallback(allowedTools, s.mcpFallback)
	}
	// A Go error a tool returns reaches the model classified — the same
	// category, retryability and next step the transports give it.
	d.SetErrorClassifier(errclassify.CategoryOf)
	d.SetPanicCounter(s.toolPanics)
	// A tool's picture over the edge is scaled by the server's re-encoder,
	// in a conversion worker when there are any (RFC GW §5.8).
	d.SetImageReencoder(s.imageReencoder)
	// Every caller builds a RUN's dispatcher, whose history of help reads and
	// hints is what gates a help hint on a failed call.
	d.EnableHelpHints()
	d.SetToolModes(toolModes)
	return d
}

// SessionLocks exposes the per-session lock map so the gRPC server
// (which shares the same Server instance via the runner.Runner
// interface) can use the same coordination point. Both wires
// targeting the same session_id must serialize on the same lock.
func (s *Server) SessionLocks() *runner.SessionLockMap { return s.sessionLocks }

// SetResolver wires the model-resolution matrix into the Server. Call
// from cmd/loomcycle/main.go after constructing both. Optional: when
// no resolver is set, every agent uses the explicit-pin path
// (cfg.ResolveAgentModel) — back-compat with v0.6.x.
func (s *Server) SetResolver(r *resolve.Resolver) { s.resolver = r }

// cfg returns the current config snapshot (RFC CK). Every s.cfg().X read goes
// through here so a runtime reload's atomic Store is picked up on the next read.
// nil-safe for a bare &Server{} (tests that never call New / SetConfigHolder).
func (s *Server) cfg() *config.Config {
	if s.cfgHolder == nil {
		return nil
	}
	return s.cfgHolder.Load()
}

// SetCallScheduler hands the server the scheduler the provider registry gates
// its calls with — the SAME instance, or the stats would describe lanes no
// call goes through and a reload would reconfigure them. Call from
// cmd/loomcycle/main.go before serving. Optional: nil means nothing is capped.
func (s *Server) SetCallScheduler(cs *concurrency.CallScheduler) { s.callSched = cs }

// SetWebUIBundle hands the server the Web UI to serve at /ui and the status
// /healthz reports for it — webui.LoadConfigured's result. A nil bundle serves
// the embedded UI. Call from cmd/loomcycle before Mux(); the bundle is fixed
// for the life of the process.
func (s *Server) SetWebUIBundle(b *webui.Bundle, st webui.Status) {
	s.uiBundle = b
	s.uiStatus = st
}

// SetCredentialResolver wires the RFC AR credential resolver (env-var-name →
// tenant/user credential value, scope agent>user>tenant). The Server stamps it
// onto each run's ctx so provider drivers + WebSearch prefer a tenant-supplied
// key over the operator host key. Nil ⇒ overrides disabled.
func (s *Server) SetCredentialResolver(r providers.CredentialResolver) { s.credResolver = r }

// SetSTT hands the server the speech-to-text the File tool runs (FileSTT), so
// POST /v1/audio/transcriptions uses the same engine and ledger. nil leaves
// the route answering transcription_not_configured.
func (s *Server) SetSTT(stt *builtin.FileSTT) { s.stt = stt }

// SetCredKeyable wires the RFC AX Layer-1 keyability probe (metadata-only:
// does (tenant, agent, user) have its OWN CredentialDef for env-var name?). The
// Server uses it to build a restricted run's credential-aware routing filter
// before resolution. Nil ⇒ no provider is tenant-keyable.
func (s *Server) SetCredKeyable(fn func(ctx context.Context, tenantID, agentName, userID, name string) bool) {
	s.credKeyable = fn
}

// SetOAuthCredentialState wires the snapshot scan's check for an $oauth:
// reference: the state of the OAuth credential it resolves to.
func (s *Server) SetOAuthCredentialState(fn func(ctx context.Context, tenantID, agentName, userID, name string) (string, bool)) {
	s.oauthCredState = fn
}

// SetCredToCompare wires the snapshot scan's check for a credential that is
// only ever compared (a webhook's stored verification secret).
func (s *Server) SetCredToCompare(fn func(ctx context.Context, tenantID, name string) bool) {
	s.credToCompare = fn
}

// SetSearchRouting wires the RFC BB search catalog for the routing view (main.go
// calls it after construction). hostKeys maps a provider id → its operator host
// key value; a keyless provider (searxng) has no entry. All-nil = no search
// providers configured (the "search" routing block is then omitted).
// SetClientTools wires the RFC BC client-tool registry (main.go calls it after
// construction). Nil = the /v1/client-tools endpoint refuses + no client-tools
// are advertised/dispatched.
func (s *Server) SetClientTools(reg *clienttools.Registry) { s.clientTools = reg }

func (s *Server) SetSearchRouting(reg *search.Registry, res *search.Resolver, hostKeys map[string]string) {
	s.searchRegistry = reg
	s.searchResolver = res
	s.searchHostKeys = hostKeys
}

// markStalledFn returns a closure suitable for loop.RunOptions.MarkStalled.
// The loop invokes the closure with the LIVE (provider, model) for the
// current iteration — which is meaningful when v0.8.2 fallback switched
// providers mid-run. The stall is recorded under whose key the run called
// with (keys), so it holds back only the runs that use the same key.
//
// Returns nil when no resolver is wired (back-compat path) — RunOptions
// treats nil as "stall feedback disabled".
//
// PRE-2026-05-27 BUG: the closure used to ignore the loop's args and
// pin to the construction-time (provider, model). When fallback ran
// mid-run, MarkStalled poisoned the WRONG matrix entry — the original
// provider got blamed for the post-switch provider's failure. Fixed
// alongside the markRateLimitedFn addition (PR for #235 follow-up).
func (s *Server) markStalledFn(keys *runKeys) func(p, m, reason string) {
	if s.resolver == nil {
		return nil
	}
	return func(p, m, reason string) {
		s.resolver.MarkStalledFor(s.usedKeyOwner(keys, p), p, m, reason)
	}
}

// markRateLimitedFn returns a closure suitable for
// loop.RunOptions.MarkRateLimited. Sibling to markStalledFn but for
// the transient-429 case: the loop calls this — instead of
// markStalledFn — when the surfaced error is a rate-limit response
// that exhausted the driver's internal retry budget.
//
// Uses the LIVE (provider, model) from the loop's call. Critical for
// the fallback case: the post-fallback provider is the one that
// actually rate-limited, and that's the entry that should get the
// cooldown — NOT the pre-fallback original provider.
//
// tier is the run's user_tier name. When the operator yaml sets
// `user_tiers.<tier>.rate_limit_cooldown_ms` > 0, the closure
// substitutes that value for the loop's `retryAfter` ONLY when the
// loop passed 0 (the common "use default" case). A non-zero
// retryAfter from the loop (future work threading the real
// Retry-After header up from the driver) takes precedence — operators
// trust provider-supplied hints over their own static knob.
//
// Returns nil when no resolver is wired — RunOptions treats nil as
// "rate-limit feedback disabled".
func (s *Server) markRateLimitedFn(tier string, keys *runKeys) func(p, m string, retryAfter time.Duration) {
	if s.resolver == nil {
		return nil
	}
	ctx, tenant := context.Background(), "" // no keys of its own: the operator's configuration
	if keys != nil {
		ctx, tenant = keys.ctx, keys.tenantID
	}
	operatorCooldown := s.rateLimitCooldownForTier(ctx, tenant, tier)
	return func(p, m string, retryAfter time.Duration) {
		if retryAfter <= 0 && operatorCooldown > 0 {
			retryAfter = operatorCooldown
		}
		s.resolver.MarkRateLimitedFor(s.usedKeyOwner(keys, p), p, m, retryAfter)
	}
}

// operatorKeyRefusalFn returns a closure for
// loop.RunOptions.ReportOperatorKeyRefusal: the loop calls it when a call sent
// with the operator's own key was refused in a way that names the key. Every
// model on the provider shares that key, so if the key really is dead the
// provider is unusable for every run — but one refusal can still be about the
// one request, and shared reachability must never flip on one run's say-so.
//
// So it only starts the provider's own probe — the request-independent check
// the periodic loop runs with the operator's key — in the background, at most
// one per provider at a time, and takes the provider out of routing
// (SetKeyRefused, which leaves it to the runs with a key of their own) only if
// that probe is refused the key too. A probe that succeeds changes nothing;
// one that fails for another reason (network) is left to the periodic probe.
// The periodic probe brings the provider back once the key works.
//
// Returns nil when no resolver or provider registry is wired.
func (s *Server) operatorKeyRefusalFn() func(p, reason string) {
	if s.resolver == nil || s.providers == nil {
		return nil
	}
	return func(p, _ string) {
		if _, busy := s.keyProbes.LoadOrStore(p, struct{}{}); busy {
			return
		}
		safego.Go(context.Background(), "provider.key_probe", func() {
			defer s.keyProbes.Delete(p) // a probe that panicked frees its place too
			prov, err := s.providers.Get(p)
			if err != nil {
				return
			}
			// Detached from the run, which is ending with its own error.
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if perr := prov.Probe(ctx); perr != nil && providers.IsKeyRefusal(perr) {
				s.resolver.SetKeyRefused(p, "operator key refused: "+perr.Error())
			}
		})
	}
}

// clearStallFn returns a closure suitable for loop.RunOptions.ClearStall.
// Companion to markStalledFn: the loop calls it on a SUCCESSFUL
// iteration with the live (provider, model). After fallback the
// healthy provider is the one we want to credit — same fix as
// markStalledFn for the same reason.
func (s *Server) clearStallFn(keys *runKeys) func(p, m string) {
	if s.resolver == nil {
		return nil
	}
	return func(p, m string) {
		// Every successful iteration comes here: with nothing to clear, do
		// not read a credential to find out whose it would have been.
		if s.resolver.HasFeedback(p) {
			s.resolver.ClearStallFor(s.usedKeyOwner(keys, p), p, m)
		}
	}
}

// resolveErrorToStatus maps a resolver error to the appropriate HTTP
// status code. Tier / pin unavailability returns 503 so caller-side
// retry-with-backoff hits the right path. Anything else (typo on
// agent name, missing pin/tier, validation failure) is 400.
func resolveErrorToStatus(err error) int {
	switch {
	case errors.Is(err, resolve.ErrTierUnavailable),
		errors.Is(err, resolve.ErrPinUnavailable),
		errors.Is(err, store.ErrVolumeUnavailable),
		errors.Is(err, modelconfig.ErrUnavailable):
		return http.StatusServiceUnavailable
	case errors.Is(err, store.ErrVolumeCorrupt):
		// The stored row is at fault, not the request.
		return http.StatusInternalServerError
	case errors.Is(err, runner.ErrAgentNotAllowed), errors.Is(err, runner.ErrOverrideNotAllowed):
		return http.StatusForbidden
	case errors.Is(err, resolve.ErrOperatorKeyRestricted),
		errors.Is(err, resolve.ErrTierAgentNotAvailable):
		// RFC AX §5: the operator-key restriction is a POLICY refusal (the
		// principal may not spend the operator's key). ErrTierAgentNotAvailable
		// is the sibling tier-policy refusal ("agent not available for this
		// user_tier") — its docstring always said 403 but it silently fell to
		// the 400 default here; folded in so both policy refusals return 403.
		return http.StatusForbidden
	case errors.Is(err, resolve.ErrUnknownAgent),
		errors.Is(err, runner.ErrUnknownAgent):
		return http.StatusBadRequest
	default:
		// ErrInvalidArgument and unknown errors. 400 is the safer
		// default than 500 — most resolver errors are operator-
		// config issues that deserve to surface as bad-request.
		return http.StatusBadRequest
	}
}

// operatorKeyRestrictedMsg is the operator-facing refusal (RFC AX §5) shared by
// every surface that denies a restricted principal the operator's provider key.
// It names the two ways out — bring your own key or hold the scope — without
// leaking any config detail.
const operatorKeyRestrictedMsg = "this principal may not use the operator's provider API keys; bring your own provider key (RFC AR CredentialDef) or grant the providers:operator-key scope"

// writeResolveError surfaces a resolver error to the HTTP client. The RFC AX
// operator-key refusal gets a typed JSON body (code operator_key_restricted) so
// adapters can branch on it — mirroring the token_limit_exceeded shape — and so
// do the volume faults, whose status alone does not say that a retry helps. Every
// other resolver error keeps the historical plain-text http.Error surface.
func writeResolveError(w http.ResponseWriter, err error) {
	// The two token-restriction refusals carry a typed body wherever they
	// surface, so a client branches on the code and not on which route it
	// happened to call.
	if errors.Is(err, runner.ErrRateLimited) {
		writeRateLimited(w, err)
		return
	}
	if errors.Is(err, runner.ErrOverrideNotAllowed) {
		writeOverrideNotAllowed(w, err)
		return
	}
	if errors.Is(err, runner.ErrAgentNotAllowed) {
		writeAgentNotAllowed(w, err)
		return
	}
	if errors.Is(err, resolve.ErrOperatorKeyRestricted) {
		writeJSONError(w, http.StatusForbidden, "operator_key_restricted", operatorKeyRestrictedMsg)
		return
	}
	if code := volumeFaultCode(err); code != "" {
		writeJSONError(w, resolveErrorToStatus(err), code, err.Error())
		return
	}
	http.Error(w, err.Error(), resolveErrorToStatus(err))
}

// volumeFaultCode is the code a run refused for a volume that could not be read,
// or whose row is corrupt, answers with; "" for any other error.
func volumeFaultCode(err error) string {
	for _, class := range []error{store.ErrVolumeUnavailable, store.ErrVolumeCorrupt} {
		if errors.Is(err, class) {
			return class.Error()
		}
	}
	return ""
}

// writeQuotaError maps a concurrency semaphore error to HTTP 429. Two
// distinct shapes share the status code but distinguish via the JSON
// body's `code` field so adapter consumers can branch retry strategies:
//
//   - `code: "per_user_quota_exhausted"` + `Retry-After: 5` header.
//     The user has hit their personal cap; they specifically need to
//     wait. Body carries `user_id` + `cap` so the adapter can surface
//     it in error messages or rate-limit telemetry.
//   - `code: "per_tenant_quota_exhausted"` + `Retry-After: 5`. The tenant has
//     its cap of runs working. Body carries `cap`.
//   - `code: "backpressure"`. The global queue is full (or timed out).
//     Operator-wide load signal; back off with longer jitter.
//   - `code: "provider_concurrency_exhausted"` + `Retry-After: 5`. A request
//     that holds no run slot (the LLM gateway) found that provider's queue at
//     its bound. Body carries `provider` + `cap`; another tier can be tried
//     at once.
//
// Anything else falls through to 500 with the raw error string —
// shouldn't happen with the current AcquireForUser implementation but
// the safe-default keeps a panic from surfacing as an opaque 200.
func writeQuotaError(w http.ResponseWriter, err error) {
	var pue *concurrency.ErrPerUserQuotaExhausted
	if errors.As(err, &pue) {
		w.Header().Set("Retry-After", "5")
		writeJSONErrorBody(w, http.StatusTooManyRequests, struct {
			Code          string `json:"code"`
			Error         string `json:"error"`
			UserID        string `json:"user_id"`
			Cap           int    `json:"cap"`
			QueueCapacity int    `json:"queue_capacity,omitempty"`
			QueuedNow     int    `json:"queued_now,omitempty"`
		}{"per_user_quota_exhausted", pue.Error(), pue.UserID, pue.Cap, pue.QueueCapacity, pue.QueuedNow})
		return
	}
	var te *concurrency.ErrTenantQuotaExhausted
	if errors.As(err, &te) {
		w.Header().Set("Retry-After", "5")
		writeJSONErrorBody(w, http.StatusTooManyRequests, struct {
			Code          string `json:"code"`
			Error         string `json:"error"`
			Cap           int    `json:"cap"`
			QueueCapacity int    `json:"queue_capacity,omitempty"`
			QueuedNow     int    `json:"queued_now,omitempty"`
		}{te.Code(), te.Error(), te.Cap, te.QueueCapacity, te.QueuedNow})
		return
	}
	var pce *concurrency.ErrProviderConcurrencyExhausted
	if errors.As(err, &pce) {
		// One provider's queue is at its bound, not the whole runtime: a distinct
		// code with the provider named, so an adapter can try another tier at
		// once instead of backing off operator-wide.
		w.Header().Set("Retry-After", "5")
		writeJSONErrorBody(w, http.StatusTooManyRequests, struct {
			Code     string `json:"code"`
			Error    string `json:"error"`
			Provider string `json:"provider"`
			Cap      int    `json:"cap"`
		}{"provider_concurrency_exhausted", pce.Error(), pce.Provider, pce.Cap})
		return
	}
	if concurrency.IsBackpressure(err) {
		// RFC GK D6: a full queue says how big it is, so the caller can size
		// its next batch instead of guessing. Absent on a refusal that is not
		// about a queue (admission "reject").
		capacity, queuedNow, _ := concurrency.QueueBound(err)
		writeJSONErrorBody(w, http.StatusTooManyRequests, struct {
			Code          string `json:"code"`
			Error         string `json:"error"`
			QueueCapacity int    `json:"queue_capacity,omitempty"`
			QueuedNow     int    `json:"queued_now,omitempty"`
		}{"backpressure", err.Error(), capacity, queuedNow})
		return
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

// resolveAgent returns (provider, model, effort) for the named agent.
// Picks between two paths:
//
//   - Explicit pin (agent has Provider+Model): use cfg.ResolveAgentModel
//     directly. The resolver, when present, still gates the result via
//     the availability matrix so a stalled pinned model surfaces
//     ErrPinUnavailable instead of leaking the driver's 5xx.
//
//   - Tier (agent has Tier set): delegate to the resolver. Returns
//     ErrTierUnavailable if no candidate in the requested tier
//     resolves. The HTTP handler translates this to 503; gRPC to
//     codes.Unavailable.
//
// Returning runner.ErrInvalidArgument / runner.ErrUnknownAgent for
// pre-resolution errors keeps the wire-error vocabulary stable.
//
// userTier is the v0.8.2 user-facing-tier name from the request body.
// Empty falls through to the tenant's "default" user tier when there
// is one; otherwise the resolver operates without an
// overlay (v0.7.x behaviour). Unknown names are rejected upstream
// before this is called.
func (s *Server) resolveAgent(ctx context.Context, tenantID, userID, agentName, userTier string, restricted bool, routing *routingOverride) (providerID, model, effort string, err error) {
	// RFC N: resolve at the RUN's authoritative tenant (threaded by the
	// caller — effectiveTenantID / req.TenantID / sess.TenantID), NOT a
	// ctx-derived or empty tenant. This is the provider/model resolution +
	// existence gate; resolving at "" here made tenant-scoped DYNAMIC agents
	// unrunnable via /v1/runs ("unknown agent") even though the entry def
	// lookup (lookupAgent at the run sites) was already tenant-correct.
	// "" = shared/default tenant.
	def, ok := s.lookupAgent(ctx, tenantID, agentName)
	if !ok {
		return "", "", "", fmt.Errorf("%w: %s", runner.ErrUnknownAgent, agentName)
	}
	// RFC DC P1: resolve against the RUN's routing, not the definition's, when
	// the caller chose one. nil is every caller that has no run to speak for.
	def, oerr := s.applyRoutingOverride(ctx, tenantID, def, routing)
	if oerr != nil {
		return "", "", "", oerr
	}
	return s.resolveAgentDef(ctx, def, tenantID, userID, agentName, userTier, restricted)
}

// ResolveAgentProvider reports the provider id a run of this agent would
// resolve to right now — the same resolution RunOnce performs, so the answer
// cannot drift from what actually runs. Satisfies scheduler.ProviderResolver.
//
// The consolidation fan-out (RFC BL P2) needs exactly one bit of this: whether
// the target is a LOCAL runtime, which must not be dispatched in parallel. It is
// a read-only projection of resolveAgent — the RFC AX operator-key restriction
// is passed false because this is not admitting a run, only asking where one
// would land; the real admission still applies its own gate.
//
// KNOWN GAP (deferred, not a correctness bug): restricted=false here while the
// actual fire passes the def's restriction bit. With
// LOOMCYCLE_OPERATOR_KEY_RESTRICTION on and a restricted def, this probe can
// therefore answer with a cloud provider that the children will not be allowed to
// use — they re-resolve under the restriction and may land on a local runtime
// instead, at which point the batch has already been judged safe to run in
// parallel and hits the local box N-wide. Threading the def's restriction bit
// through would fix it; until then LOOMCYCLE_MAX_CONSOLIDATION_CONCURRENCY is the
// operator's throttle. See dispatchSerially.
func (s *Server) ResolveAgentProvider(ctx context.Context, tenantID, userID, agentName, userTier string) (string, error) {
	// No run here — this asks where a run WOULD land, so there is no override
	// to speak for. See the KNOWN GAP note above for the sibling shortcut.
	providerID, _, _, err := s.resolveAgent(withReportOnlyResolution(ctx), tenantID, userID, agentName, userTier, false, nil)
	return providerID, err
}

// lookupAgent delegates to internal/lookup.Agent — the canonical
// agent-name resolver consolidating the static / dynamic_agents /
// substrate lookup chain + the normalizer chain. See the lookup
// package doc for the rationale + the "future substrate" contract.
//
// Centralizing the lookup at the package boundary is the antidote
// to the v0.8.15 regression where each entry point had its own
// inline lookup, AND the v0.9.x lookups that silently skipped the
// boot-time normalizer chain (PRs #184 + #186). Every code path
// that needs an agent name → def goes through here.
func (s *Server) lookupAgent(ctx context.Context, tenantID, name string) (config.AgentDef, bool) {
	// RFC N: tenant is an EXPLICIT argument, not ctx-derived. At the
	// run-creation entry sites the authoritative tenant is already
	// computed as effectiveTenantID (via applyPrincipal / the session)
	// BEFORE WithRunIdentity is stamped on ctx — so for non-HTTP-principal
	// spawn surfaces (A2A, scheduler, webhook, MCP spawn_run, gRPC-legacy)
	// tenantFromCtx(ctx) would return the WRONG tenant ("" or the caller's,
	// not the run's) and the entry agent would resolve at the wrong tenant
	// while memory + sub-agents use effectiveTenantID. Callers that already
	// run with RunIdentity on ctx (sub-agents, the Context-tool path, boot)
	// pass tenantFromCtx(ctx) explicitly to preserve today's behavior.
	// "" = shared/default/legacy tenant.
	//
	// A team scope on ctx is honoured (resolveAgentName): inside one, the
	// name may be one of that team's own agents. A caller acting on a run or
	// a session from outside it puts that run's recorded scope on ctx first
	// (runTeamScopeCtx / sessionTeamScopeCtx).
	//
	// `name` here is always one a run or session already carries, or one a
	// caller outside every team supplied — never a state's or the Agent
	// tool's, which resolve through resolveAgentName with their own source.
	def, _, err := s.resolveAgentName(ctx, tenantID, name, nameOfRun)
	return def, err == nil
}

// resolveAgentDef mirrors resolveAgent but takes a caller-supplied
// AgentDef instead of looking it up in cfg.Agents. Used by the
// v0.8.5 sub-agent path when an overlay has already produced an
// effective def whose Provider/Model/Tier/Effort differ from the
// static yaml. Without this, a forked sub-agent runs against the
// static model — silently defeating the whole point of def_id
// pinning.
func (s *Server) resolveAgentDef(ctx context.Context, def config.AgentDef, tenantID, userID, agentName, userTier string, restricted bool) (providerID, model, effort string, err error) {
	keys := &runKeys{ctx: ctx, tenantID: tenantID, agentName: agentName, userID: userID}
	models, err := s.tenantModels(ctx, tenantID)
	if err != nil {
		return "", "", "", err
	}
	if err := brokenRoute(models, def, userTier); err != nil {
		return "", "", "", fmt.Errorf("agent %q: %w", agentName, err)
	}
	hasPin := def.Provider != "" || def.Model != ""
	hasTier := routesByTier(def)
	if hasPin && def.Tier != "" {
		// Yaml validation and AgentDef create/fork refuse a pin beside a
		// tier, but a row stored before they did can still carry both. The
		// pin wins: it is the more specific and the cheaper intent, and the
		// tier's cascade would fall back to providers the pin meant to avoid.
		if s.pinTierWarned.first(tenantID + "\x00" + agentName + "\x00" + def.DefID) {
			slog.Warn(fmt.Sprintf("agent %q (def_id %q): definition sets both a provider/model pin and tier %q; resolving to the pin — fork it with only one to silence this",
				agentName, def.DefID, def.Tier), "agent", agentName, "def_id", def.DefID, "tier", def.Tier)
		}
	}

	// Tier path: agent declares a tier and no pin, resolver does the work.
	if hasTier {
		if s.resolver == nil {
			// Tier requested but no resolver wired (test fixture or
			// degraded-startup edge case before SetResolver was
			// called). Fail explicitly rather than silently picking
			// some default.
			return "", "", "", fmt.Errorf("%w: agent %q uses tier %q but resolver is not configured",
				runner.ErrInvalidArgument, agentName, def.Tier)
		}
		// A def authored at run time is not seen by config load, so its own tier
		// candidates are checked here: an alias tagged as a decision or embedder
		// model would otherwise be sent to a chat endpoint.
		for tier, cands := range def.Models {
			for i, cand := range cands {
				if kerr := models.Config.CheckModelKind(cand.Model, config.ModelKindChat); kerr != nil {
					return "", "", "", fmt.Errorf("%w: agent %q: models.%s[%d]: %v", runner.ErrInvalidArgument, agentName, tier, i, kerr)
				}
			}
		}
		req := s.tierRequest(models, def, agentName, userTier)
		// RFC AX Layer 1: a restricted run resolves only to providers the tenant
		// can key itself. Build the filter HERE (credential-store I/O in the
		// server, not the lock-free resolver), then hand it to Resolve. An
		// UNRESTRICTED run leaves KeyableProviders nil — zero overhead, unchanged
		// path (gate-off ⇒ byte-identical). The pin path below never filters (a
		// pinned agent bypasses routing; the driver backstop guards it).
		if restricted {
			req.KeyableProviders = s.keyableProvidersFor(ctx, req, tenantID, agentName, userID)
		}
		req.KeyOwners = s.keyOwners(keys, req)
		// RFC EI P4: only where a run starts (see queue_routing.go).
		if def.Routing != nil && def.Routing.QueueAware && isRunStart(ctx) {
			req.QueueWait = s.estimatedQueueWait
			req.SwitchAfter = def.Routing.SwitchAfter()
			if carriesImage(ctx) {
				req.Eligible = func(provider, _ string) bool { return s.acceptsImages(models, tenantID, provider) }
			}
		}
		// RFC FY Part E: the caller's rules on the tier and its models.
		dec, rerr := s.resolveInference(ctx, req)
		if rerr != nil {
			return "", "", "", rerr
		}
		if len(dec.PassedOver) > 0 {
			slog.Info(fmt.Sprintf("queue-aware routing: agent %q runs on %s/%s, passing over %s (switch_after %s)",
				agentName, dec.Provider, dec.Model, strings.Join(dec.PassedOver, ", "), req.SwitchAfter),
				"agent", agentName, "provider", dec.Provider, "model", dec.Model, "passed_over", dec.PassedOver, "switch_after", req.SwitchAfter)
		}
		return dec.Provider, dec.Model, dec.Effort, nil
	}

	// Pin path (or fallback to defaults): use the v0.6.x logic against
	// the caller-supplied def, NOT the static cfg.Agents entry.
	if !hasPin && models.Config.Defaults.Model == "" {
		return "", "", "", fmt.Errorf("%w: agent %q has no pin, no tier, and no defaults", runner.ErrInvalidArgument, agentName)
	}
	var pattern string
	providerID, model, pattern, err = models.Config.ResolveAgentDefModel(agentName, def)
	if err != nil {
		return "", "", "", fmt.Errorf("%w: %v", runner.ErrInvalidArgument, err)
	}
	// RFC BG: a pinned agent naming a model_pattern alias has no concrete model
	// yet — config surfaced the glob (config can't see the live catalog). Resolve
	// it once here, at admission, through the resolver's pin path so Decision.Model
	// carries the concrete id everything downstream records. A pattern that
	// matches nothing available fails with ErrPinUnavailable (a pin has no
	// fallthrough). Concrete pins (pattern == "") take the unchanged path.
	if pattern != "" {
		if s.resolver == nil {
			return "", "", "", fmt.Errorf("%w: agent %q pins model_pattern %q but resolver is not configured",
				runner.ErrInvalidArgument, agentName, pattern)
		}
		dec, rerr := s.resolveInference(ctx, resolve.AgentRequest{
			Name:            agentName,
			PinProvider:     providerID,
			PinModelPattern: pattern,
			Effort:          def.Effort,
			KeyOwners:       s.keyOwnersOf(keys, providerID),
		})
		if rerr != nil {
			return "", "", "", rerr
		}
		return dec.Provider, dec.Model, dec.Effort, nil
	}
	if err := s.askPinnedModelUse(ctx, model); err != nil {
		return "", "", "", err
	}
	// A resolution that only reports shows the pin as it is written.
	if !reportOnlyResolution(ctx) {
		if err := s.checkOwnKey(keys, providerID); err != nil {
			return "", "", "", err
		}
	}
	// Effort still flows through on the pin path — an explicit-pin
	// agent can declare effort and the driver will translate it
	// where supported. Empty when not declared.
	return providerID, model, def.Effort, nil
}

// askPinnedModelUse asks `use model:<model>` of a pinned agent's model: a pin
// has no other candidate to fall to, so a deny refuses the run.
func (s *Server) askPinnedModelUse(ctx context.Context, model string) error {
	if eff, ask := modelUseACL(ctx); ask {
		return s.aclAdmitUse(ctx, eff, "model", model)
	}
	return nil
}

// modelUseACL is the set a resolution asks `use tier:` and `use model:` of
// (RFC FY Part E), and whether to ask at all. Every resolution that leads to
// a model call asks — a run's start, a sub-run's, a provider fallback's, a
// resume, a compaction or recap, the gateway, OCR — judged by the caller's
// set: the run policy's inside a run, else the principal's, else a recorded
// caller's. A resolution that only reports (the library, a run's effective
// configuration, a scheduler's placement probe) is marked report-only by its
// caller and asks nothing; TestModelUse_EveryResolutionIsClassified holds
// every caller to one of the two. No set (open mode, a background pass with no
// caller): nothing to ask.
func modelUseACL(ctx context.Context) (*authz.Effective, bool) {
	if reportOnlyResolution(ctx) {
		return nil, false
	}
	eff := tools.CallerACL(ctx)
	if eff == nil {
		if rc, ok := recordedCallerFrom(ctx); ok {
			eff = rc.eff
		}
	}
	return eff, eff != nil
}

type ctxKeyReportOnly struct{}

// withReportOnlyResolution marks ctx for a resolution that only reports where
// a run would land and starts no model call: it asks no use question.
func withReportOnlyResolution(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxKeyReportOnly{}, true)
}

func reportOnlyResolution(ctx context.Context) bool {
	v, _ := ctx.Value(ctxKeyReportOnly{}).(bool)
	return v
}

// resolveInference resolves req for a model call: it asks the caller's `use
// tier:` of a tier request, passes over each model the caller may not use
// (resolve.AgentRequest.Permitted), refuses when none is left, and asks `use
// model:` of a pin's resolved model, which has no other candidate. Every
// direct resolver call that leads to inference goes through it.
func (s *Server) resolveInference(ctx context.Context, req resolve.AgentRequest) (resolve.Decision, error) {
	eff, ask := modelUseACL(ctx)
	if ask {
		if req.Tier != "" && req.PinProvider == "" {
			if err := s.aclAdmitUse(ctx, eff, "tier", req.Tier); err != nil {
				return resolve.Decision{}, err
			}
		}
		req.Permitted = func(_, model string) bool {
			return tools.ACLFilterAllows(ctx, eff, "use", authz.Resource{Type: "model", Name: model})
		}
	}
	dec, err := s.resolver.Resolve(req)
	if errors.Is(err, resolve.ErrModelNotPermitted) {
		// Asked of the tier's models one by one; the refusal names the
		// question for the whole type, which is what was refused.
		return resolve.Decision{}, s.aclAdmitUse(ctx, eff, "model", authz.AnyInstance)
	}
	if err != nil {
		return resolve.Decision{}, err
	}
	if ask && req.PinProvider != "" {
		if err := s.aclAdmitUse(ctx, eff, "model", dec.Model); err != nil {
			return resolve.Decision{}, err
		}
	}
	return dec, nil
}

// routesByTier reports whether def resolves through its tier's cascade. A
// provider/model pin wins over a tier, so a stored definition carrying both
// (see resolveAgentDef) routes by its pin. Every path that asks "is this agent
// tiered?" uses this, so none of them disagrees with where the run went.
func routesByTier(def config.AgentDef) bool {
	return def.Tier != "" && def.Provider == "" && def.Model == ""
}

// usageModelTier is the model tier a run of def is recorded under on the usage
// ledger: the tier it routes by, pinned when it names its provider or model
// (a pin wins over a tier, as in resolveAgentDef), "" when it does neither.
func usageModelTier(def config.AgentDef) string {
	switch {
	case routesByTier(def):
		return def.Tier
	case def.Provider != "" || def.Model != "":
		return store.UsageTierPinned
	}
	return ""
}

// imageInputKey marks the ctx of a run-start resolution whose run carries an
// image.
type imageInputKey struct{}

// runStartCtx marks ctx as resolving a run that is about to start
// (withRunStart) and, when the run's new input or the session history it
// continues carries an image, as one that needs a provider able to take it.
// The history counts because the loop replays it into every turn, and checks
// it against the provider's vision capability before the first call.
func runStartCtx(ctx context.Context, segs []loop.PromptSegment, prior []providers.Message) context.Context {
	ctx = withRunStart(ctx)
	for _, seg := range segs {
		for _, c := range seg.Content {
			if c.Type == "image" {
				return context.WithValue(ctx, imageInputKey{}, true)
			}
		}
	}
	for _, m := range prior {
		for _, c := range m.Content {
			if c.Type == "image" {
				return context.WithValue(ctx, imageInputKey{}, true)
			}
		}
	}
	return ctx
}

func carriesImage(ctx context.Context) bool {
	v, _ := ctx.Value(imageInputKey{}).(bool)
	return v
}

// acceptsImages reports whether provider can take image input, by the same
// capability the loop's pre-call vision gate checks. Queue-aware routing must
// not pass a run with an image over from a busy provider that can take it to
// one that cannot: there it would only have waited, here the gate fails it.
// The per-model refinements some drivers make inside Call (a legacy text-only
// model behind a vision-capable provider) are not visible from here; such a
// call still fails loudly in the driver.
func (s *Server) acceptsImages(models *modelconfig.Effective, tenant, provider string) bool {
	p, err := s.providerIn(models, tenant, provider)
	return err == nil && p.Capabilities().SupportsVision
}

// resolveAfterQueue resolves a queue-aware run again once it has waited for
// its run slot, and reports whether that gave it a provider. Its provider was
// chosen from the lane estimates when it arrived; after a wait in the run
// queue they can be quite different, and the run makes no move of its own
// before its second call. Called only for a run that queued, before anything
// of its start is recorded: the queued row's model is rewritten when the run
// starts, and the queued and admitted events name no provider. A run that is
// not queue-aware keeps its intake choice, and so does one whose new
// resolution fails — that choice was valid a moment ago, and the loop's
// fallback handles a provider that has gone since.
func (s *Server) resolveAfterQueue(ctx context.Context, def config.AgentDef, tenantID, userID, agentName, userTier string, restricted bool) (providerID string, provider providers.Provider, model, effort string, ok bool) {
	if def.Routing == nil || !def.Routing.QueueAware || !routesByTier(def) {
		return "", nil, "", "", false
	}
	providerID, model, effort, err := s.resolveAgentDef(ctx, def, tenantID, userID, agentName, userTier, restricted)
	if err != nil {
		slog.Warn("queue-aware routing: resolving again after its wait in the run queue failed, keeping its first choice", "agent", agentName, "err", err)
		return "", nil, "", "", false
	}
	provider, err = s.providerFor(ctx, tenantID, providerID)
	if err != nil {
		return "", nil, "", "", false
	}
	return providerID, provider, model, effort, true
}

// keyableProvidersFor builds the RFC AX Layer-1 credential-aware routing filter
// for a restricted run: the set of provider IDs the run's tenant/user can key
// itself. It walks req's config cascade (resolver.Cascade — req carries NO
// filter yet, so this sees every candidate) and, per unique provider, keeps it
// when it needs no operator key (KeyEnvName "" — ollama-local/code-js/mock) OR
// the tenant/user has an own CredentialDef for its key env-var (credKeyable, a
// metadata-only check). Returns a non-nil map even when empty — Resolve reads
// non-nil as "restricted", so an empty set yields ErrOperatorKeyRestricted
// rather than an availability outage. All credential-store I/O happens here, in
// the server, keeping internal/resolve lock-free + credential-agnostic.
func (s *Server) keyableProvidersFor(ctx context.Context, req resolve.AgentRequest, tenantID, agentName, userID string) map[string]bool {
	set := map[string]bool{}
	seen := map[string]bool{}
	for _, c := range s.resolver.Cascade(req) {
		if seen[c.Provider] {
			continue
		}
		seen[c.Provider] = true
		env := ""
		if p, perr := s.providerFor(ctx, tenantID, c.Provider); perr == nil {
			if kp, ok := providers.As[providers.KeyedProvider](p); ok {
				env = kp.KeyEnvName()
			}
		}
		if env == "" || (s.credKeyable != nil && s.credKeyable(ctx, tenantID, agentName, userID, env)) {
			set[c.Provider] = true
		}
	}
	return set
}

// userTierOverlay builds the resolver's UserTierOverlay from the user tier
// name of models. Returns nil when:
//   - the operator has no user_tiers block configured (v0.7-era
//     deploys, unaffected by v0.8.2),
//   - the name is empty AND there's no "default" entry,
//   - the name doesn't resolve (handled upstream by HTTP-side
//     validation; returning nil here is a safety belt).
//
// When the operator HAS configured user_tiers, an empty name falls
// through to "default" — preserves v0.7.x clients that don't yet send
// user_tier in the request body.
func userTierOverlay(models *modelconfig.Effective, name string) *resolve.UserTierOverlay {
	if len(models.Config.UserTiers) == 0 {
		return nil
	}
	if name == "" {
		name = "default"
	}
	ut, ok := models.Config.UserTiers[name]
	if !ok {
		return nil
	}
	listOrder := make(map[string]bool, len(ut.Tiers))
	for tier := range ut.Tiers {
		listOrder[tier] = models.UserTierListOrder(name, tier)
	}
	return &resolve.UserTierOverlay{
		Name:                name,
		ProviderPriority:    ut.ProviderPriority,
		AnyProvider:         models.UserTierAnyProvider(name),
		Tiers:               convertConfigCandidates(ut.Tiers, models.Config.Models),
		ListOrder:           listOrder,
		FallbackOnError:     ut.FallbackOnError,
		MaxFallbackAttempts: ut.MaxFallbackAttempts,
		RetryAttempts:       ut.RetryAttempts,
		RateLimitCooldownMs: clampRateLimitCooldownMs(ut.RateLimitCooldownMs),
	}
}

// clampRateLimitCooldownMs enforces the operator-doc-promised
// [1_000, 600_000] bounds on the per-tier cooldown. 0 (unset)
// passes through so the resolver picks its default. The clamp
// happens here rather than at config-load so the bounds are a
// single source of truth (the docstring on UserTier.RateLimitCooldownMs
// names the same range).
func clampRateLimitCooldownMs(ms int) int {
	if ms <= 0 {
		return 0
	}
	const (
		minMs = 1_000   // 1 s — anything lower defeats the cooldown's purpose
		maxMs = 600_000 // 10 min — beyond this the periodic probe clears the matrix first
	)
	if ms < minMs {
		return minMs
	}
	if ms > maxMs {
		return maxMs
	}
	return ms
}

// retryAttemptsForTier returns the same-provider retry budget the
// loop should use for runs carrying this user_tier. Sourced from
// the user_tier yaml (UserTier.RetryAttempts); falls through to 0
// when no overlay exists or the field was omitted.
func (s *Server) retryAttemptsForTier(ctx context.Context, tenant, name string) int {
	models, err := s.tenantModels(ctx, tenant)
	if err != nil {
		return 0
	}
	overlay := userTierOverlay(models, name)
	if overlay == nil {
		return 0
	}
	return overlay.RetryAttempts
}

// rateLimitCooldownForTier returns the operator-tunable cooldown
// duration the resolver should apply on MarkRateLimited for runs
// carrying this user_tier. Zero (the default) means "use the
// resolver's hardcoded default" — the closure passes 0 through to
// resolver.MarkRateLimited, which substitutes its own default
// (30 s) when retryAfter <= 0.
//
// Reads the user tier directly (not via userTierOverlay) — this is called
// once per RunOptions construction and we only need a single int
// field; rebuilding the full overlay (with candidate conversion)
// would be wasted work per run.
func (s *Server) rateLimitCooldownForTier(ctx context.Context, tenant, name string) time.Duration {
	if name == "" {
		return 0
	}
	models, err := s.tenantModels(ctx, tenant)
	if err != nil {
		return 0
	}
	ut, ok := models.Config.UserTiers[name]
	if !ok {
		return 0
	}
	ms := clampRateLimitCooldownMs(ut.RateLimitCooldownMs)
	if ms <= 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}

// retryAttemptsForAgent resolves the same-provider retry budget for
// a specific (agent, user_tier) pair. Per-agent override (when set)
// wins; otherwise falls through to the user_tier value; 0 if neither.
//
// The agent override uses *int so "unset" (use tier) is
// distinguishable from "0" (explicitly disable retries even under a
// generous tier — high-stakes side-effectful agents force this
// regardless of operator tier policy).
func (s *Server) retryAttemptsForAgent(ctx context.Context, tenant string, agentDef config.AgentDef, tier string) int {
	if agentDef.RetryAttempts != nil {
		return *agentDef.RetryAttempts
	}
	return s.retryAttemptsForTier(ctx, tenant, tier)
}

// substratePoliciesForAgent returns the v0.8.5 AgentDef +
// Evaluation policies for one agent. Mirrors channelPolicyForAgent's
// shape. selfName is the resolved agent name as seen by the ctx
// chain (== tools.AgentName at attach time); stamped onto the
// AgentDef policy so the tool's "self" scope check is robust to
// any future ctx-stack mutations.
func (s *Server) substratePoliciesForAgent(agentDef config.AgentDef, selfName string) (tools.AgentDefPolicyValue, tools.EvaluationPolicyValue) {
	return tools.AgentDefPolicyValue{
			Scopes:   agentDef.AgentDefScopes,
			SelfName: selfName,
		},
		tools.EvaluationPolicyValue{
			Scopes: tools.EffectiveEvaluationScopes(agentDef.EvaluationScopes),
		}
}

// cryptoPolicyForAgent is the Crypto grant of a run with no parent: its agent's
// own crypto_scopes, resolved (no default — unset grants no key scope).
func cryptoPolicyForAgent(def config.AgentDef) tools.CryptoPolicyValue {
	return tools.CryptoPolicyValue{Scopes: tools.EffectiveCryptoScopes(def.CryptoScopes)}
}

// restorePolicyForAgent is the restore grant of a run with no parent: its
// agent's own restore_scopes, resolved (no default — unset grants no restore).
func restorePolicyForAgent(def config.AgentDef) tools.RestorePolicyValue {
	return tools.RestorePolicyValue{Scopes: tools.EffectiveRestoreScopes(def.RestoreScopes)}
}

// releasePolicyForAgent is the document release grant of a run with no
// parent: its agent's own release_scopes, resolved (no default — unset grants
// neither take_release nor delete_release).
func releasePolicyForAgent(def config.AgentDef) tools.ReleasePolicyValue {
	return tools.ReleasePolicyValue{Scopes: tools.EffectiveReleaseScopes(def.ReleaseScopes)}
}

// documentSyncPolicyForAgent is the Document sync grant of a run with no
// parent: its agent's own document_sync (no default — unset grants none).
func documentSyncPolicyForAgent(def config.AgentDef) tools.DocumentSyncPolicyValue {
	return tools.DocumentSyncFor(def.DocumentSync)
}

// subAgentCryptoPolicy is a spawned child's Crypto grant: its own definition's
// scopes narrowed to those its parent's run holds. Never wider than either.
func subAgentCryptoPolicy(parent tools.CryptoPolicyValue, def config.AgentDef) tools.CryptoPolicyValue {
	return tools.CryptoPolicyValue{Scopes: tools.NarrowCryptoScopes(parent.Scopes, def.CryptoScopes)}
}

// skillPolicyForAgent returns the RFC BA skill-access policy for one agent —
// its `skills:` pattern allowlist, which governs listing, use (Skill invoke),
// and authoring (SkillDef create/fork). Empty patterns = allow all (the RFC BA
// default); `-*` = deny all.
func (s *Server) skillPolicyForAgent(agentDef config.AgentDef) tools.SkillPolicyValue {
	return tools.SkillPolicyValue{Patterns: agentDef.Skills, Granted: true}
}

// volumeDefPolicyForAgent returns the RFC AH Phase 2a VolumeDef policy
// for one agent. Default-deny: empty VolumeDefScopes → no create/delete/
// purge ops.
func (s *Server) volumeDefPolicyForAgent(agentDef config.AgentDef) tools.VolumeDefPolicyValue {
	return tools.VolumeDefPolicyValue{Scopes: agentDef.VolumeDefScopes}
}

// designDefPolicyForAgent is the agent's DesignSystemDef write grant (RFC HM
// Amendment 4 §A4.9). Default-deny: empty DesignDefScopes → no writes.
func (s *Server) designDefPolicyForAgent(agentDef config.AgentDef) tools.DesignDefPolicyValue {
	return tools.DesignDefPolicyValue{Scopes: agentDef.DesignDefScopes}
}

// runPromptProvenance captures the per-run metadata that fed into
// the resolved system prompt. Used as the payload sidecar on the
// v0.9.x `system_prompt` event so an operator inspecting the run
// can see WHICH AgentDef row + WHICH SkillDef rows produced the
// instructions the agent received — not just the merged text.
//
// SkillDefIDs maps the agent's declared skill names to the def_id
// of the DB-active SkillDef row that supplied the skill body for
// this specific run. Skills falling back to the static SKILL.md
// body (no DB-active row) are NOT in this map — only DB overrides.
// Empty map (or absent field on the wire) = pure static prompt.
type runPromptProvenance struct {
	SkillDefIDs map[string]string `json:"skill_def_ids,omitempty"`
}

// resolveSkillBodiesForRun rebuilds agentDef.SystemPrompt for a
// single run with v0.8.22 SkillDef per-run resolution. For each
// skill named in agentDef.Skills, the active SkillDef row's body
// (when present) overrides the static SKILL.md body baked at
// config-load.
//
// Fast path: if NO skill name has a DB-active row, the unmodified
// agentDef is returned (the config-load baked SystemPrompt is
// already correct). Slow path: rebuild from SystemPromptBase +
// per-skill (DB-or-static) bodies.
//
// Returns agentDef unchanged on any error (logged) — the run
// continues with the static baked prompt rather than fail. The
// agent loop is unchanged; only SystemPrompt may differ.
//
// Second return value is the per-run provenance (skillName → active
// SkillDef def_id) for callers emitting the v0.9.x `system_prompt`
// transcript event. Empty when no DB-active rows were used.
func (s *Server) resolveSkillBodiesForRun(_ context.Context, _ string, agentDef config.AgentDef) (config.AgentDef, runPromptProvenance) {
	// RFC BA: skills are on-demand (loaded via the Skill tool), no longer
	// baked into the prompt. This function no longer resolves/bakes bodies; it
	// injects only the ephemeral (per-run, never persisted) "skills available"
	// note when `skills:` is a WHITELIST (names specific permitted patterns).
	// For the absent/empty (all) or blacklist cases no note is added — the
	// Skill tool is in the agent's tool list, so the model discovers via
	// Skill(op=list). The provenance return is retained for the system_prompt
	// transcript event but is always empty now (no substrate body baking).
	var prov runPromptProvenance
	if !skillmatch.HasPositive(agentDef.Skills) {
		return agentDef, prov
	}
	allow := make([]string, 0, len(agentDef.Skills))
	for _, e := range agentDef.Skills {
		t := strings.TrimSpace(e)
		if t == "" || strings.HasPrefix(t, "-") {
			continue
		}
		allow = append(allow, strings.TrimPrefix(t, "+"))
	}
	note := "Skills available on demand (matching: " + strings.Join(allow, ", ") +
		"). Use the `Skill` tool: `{\"op\":\"list\"}` to discover them (optional `pattern`), `{\"name\":\"<skill>\"}` to load one into context. " +
		"For how skills work, call `Context` `{\"op\":\"help\",\"topic\":\"skills\"}`."
	rebuilt := agentDef
	if rebuilt.SystemPrompt != "" {
		rebuilt.SystemPrompt += "\n\n---\n\n"
	}
	rebuilt.SystemPrompt += note
	return rebuilt, prov
}

// emitSystemPromptEvent persists the resolved system prompt + its
// provenance as a `system_prompt` transcript event so an operator
// inspecting the run can see what instructions the agent received —
// not just the model's subsequent output. Mirror of the existing
// `user_input` emission (which captures the caller's segments).
// Emitted ONCE per run, right after the user_input event so the two
// "what the agent saw" cards sort naturally at the top of the
// transcript.
//
// No-op when the store isn't configured, runID is empty, or the
// agent has no system prompt. Store errors are logged + swallowed
// (same posture as user_input); never blocks the run.
func (s *Server) emitSystemPromptEvent(
	ctx context.Context,
	runID string,
	systemPrompt string,
	agentDefID string,
	prov runPromptProvenance,
) {
	if s.store == nil || runID == "" || systemPrompt == "" {
		return
	}
	payload := map[string]any{"system_prompt": systemPrompt}
	if agentDefID != "" {
		payload["agent_def_id"] = agentDefID
	}
	if len(prov.SkillDefIDs) > 0 {
		payload["skill_def_ids"] = prov.SkillDefIDs
	}
	b, err := json.Marshal(payload)
	if err != nil {
		slog.Error("store: marshal system_prompt event failed", "run_id", runID, "err", err)
		return
	}
	if err := s.store.AppendEvent(ctx, runID, "system_prompt", b); err != nil {
		slog.Error("store: AppendEvent(system_prompt) failed", "run_id", runID, "err", err)
	}
}

// historyPolicyForAgent resolves the RFC BE History-tool scope policy for one
// agent, from ctx + the agent's history_scope yaml. Default-deny (empty Scopes).
//
// Two normalizations happen here, NOT in the tool: (1) the legacy "any" value is
// mapped to "global"; (2) the cross-tenant "global" scope is STRIPPED unless the
// run's principal is admin. Both keep the tool a pure policy.Scopes consumer.
//
// The admin gate FAILS CLOSED: an absent principal (open dev mode, or a resumed
// run re-dispatched at boot with no request ctx) is treated as non-admin and
// loses `global`. That loses nothing operationally — with no tenant boundary,
// scope:tenant already spans everything — while ensuring a resumed tenant run
// can never silently regain cross-tenant reach.
func (s *Server) historyPolicyForAgent(ctx context.Context, agentDef config.AgentDef) tools.HistoryPolicyValue {
	// The default (an absent gate resolves to the caller's own chats) is applied
	// BEFORE normalisation, so a defaulted scope is subject to the same
	// legacy-alias mapping and admin stripping as a declared one.
	declared := tools.EffectiveHistoryScopes(ctx, agentDef.HistoryScope)
	return tools.HistoryPolicyValue{Scopes: normalizeHistoryScopes(declared, historyGlobalAllowed(ctx))}
}

// historyGlobalAllowed reports whether the ctx principal may resolve the
// cross-tenant `global` History scope. Admin-equivalent (which the legacy
// single-operator principal carries) only; no principal ⇒ false (fail closed).
func historyGlobalAllowed(ctx context.Context) bool {
	p, ok := auth.PrincipalFromContext(ctx)
	return ok && auth.HasScope(p.Scopes, auth.ScopeAdmin)
}

// normalizeHistoryScopes maps the legacy "any" alias to "global", drops "global"
// when the caller is not admin, and de-duplicates. Order is preserved for the
// (unlikely) case an operator relies on it in an error message.
func normalizeHistoryScopes(raw []string, adminAllowsGlobal bool) []string {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, sc := range raw {
		if sc == "any" {
			sc = "global"
		}
		if sc == "global" && !adminAllowsGlobal {
			continue
		}
		if seen[sc] {
			continue
		}
		seen[sc] = true
		out = append(out, sc)
	}
	return out
}

// interruptionToolName is the built-in Interruption tool's Name(). Listing it
// in an agent's `tools` allowlist is what enables the interruption policy.
const interruptionToolName = "Interruption"

// interruptionPolicyForAgent maps the agent's yaml into the runtime policy the
// Interruption tool reads via ctx. The tool is ENABLED by its PRESENCE in the
// agent's `tools` allowlist — that default-deny grant IS the opt-in, so a
// separate `interruption.enabled` flag is not required (an agent that listed
// the tool but omitted the flag used to refuse every op — needless friction
// that caused live errors). `kinds` / `max_pending` remain optional policy; an
// explicit `interruption.enabled: true` still enables it even without the tool
// listed. policy.Apply reuses filterTools' matcher so wildcard/pattern grants
// (e.g. tools: ["*"]) are honored and can't drift.
func (s *Server) interruptionPolicyForAgent(agentDef config.AgentDef) tools.InterruptionPolicyValue {
	enabled := agentDef.Interruption.Enabled ||
		len(policy.Apply([]string{interruptionToolName}, agentDef.Tools, nil)) > 0
	return tools.InterruptionPolicyValue{
		Enabled:    enabled,
		Kinds:      agentDef.Interruption.Kinds,
		MaxPending: agentDef.Interruption.MaxPending,
	}
}

// volumePolicyForAgent resolves the agent's declared `volumes` binding
// (RFC AH Phase 1) against the operator's top-level `volumes:` config
// into the run-scoped VolumePolicy the file/exec tools read via ctx.
//
//   - An agent that declares NO volumes is implicitly bound to [default]
//     — a single synthesized binding from the `default` config volume.
//     When no `default` volume exists (no `volumes:` config), the policy is
//     INACTIVE so every file/exec tool refuses — sandbox-by-default, RFC AH
//     Phase 3 (the legacy jail is gone; declare a `default` volume to grant
//     disk access).
//   - An agent that declares volumes is confined to EXACTLY those (it
//     does NOT implicitly also get `default`). Each binding's Default
//     flag carries through from the config volume's `default: true`, so
//     an omitted `volume` arg resolves to that one (or the sole binding).
//
// Config-load validation rejects an agent that names a volume not in
// cfg.Volumes, and every static volume path is an existing directory resolved
// absolute. A bound name NOT in cfg.Volumes therefore comes from a definition
// written at run time, and is resolved as a dynamic VolumeDef (RFC AH Phase
// 2a) via lookup.VolumeDef within the run's authoritative tenant (from ctx's
// RunIdentity). No static and no dynamic row drops the binding (the agent is
// not confined to a volume that does not exist). A row that cannot be read is
// an error, and the run must not start: see store.ErrVolumeUnavailable.
func (s *Server) volumePolicyForAgent(ctx context.Context, agentDef config.AgentDef) (tools.VolumePolicyValue, error) {
	if len(agentDef.Volumes) == 0 {
		def, ok := s.cfg().Volumes["default"]
		if !ok {
			// No explicit `default` volume → inactive policy. RFC AH Phase 3:
			// the legacy jail is gone, so an inactive policy means DENY — every
			// file/exec tool refuses (sandbox-by-default). Declare a `default`
			// volume to grant the old single-jail behaviour.
			return tools.VolumePolicyValue{}, nil
		}
		return tools.VolumePolicyValue{Active: true, Bindings: []tools.VolumeBinding{{
			Name: "default", Root: def.Path, ReadOnly: def.ReadOnly(), Default: true,
			Fence: builtin.StaticVolumeFence(s.cfg(), def.Path),
		}}}, nil
	}
	tenantID := tools.RunIdentity(ctx).TenantID
	bindings := make([]tools.VolumeBinding, 0, len(agentDef.Volumes))
	for _, name := range agentDef.Volumes {
		if v, ok := s.cfg().Volumes[name]; ok {
			bindings = append(bindings, tools.VolumeBinding{
				Name: name, Root: v.Path, ReadOnly: v.ReadOnly(), Default: v.Default,
				Fence: builtin.StaticVolumeFence(s.cfg(), v.Path),
			})
			continue
		}
		// Not a static volume → resolve a dynamic VolumeDef. lookup.VolumeDef
		// puts static FIRST (the line above already covered it), then
		// tenant-dynamic, then shared-dynamic. Default flag stays false — a
		// dynamic volume is never the implicit default (the agent picks it by
		// name, or designates a static `default: true` as its default).
		if s.store != nil {
			spec, ok, err := lookup.VolumeDef(ctx, s.cfg(), s.store, tenantID, name)
			if err != nil {
				return tools.VolumePolicyValue{}, err
			}
			if ok {
				bindings = append(bindings, tools.VolumeBinding{
					Name: name, Root: spec.Path, ReadOnly: spec.Mode == "ro", Default: false,
				})
			}
		}
		// A name that is neither static nor dynamic is dropped defensively.
	}
	return tools.VolumePolicyValue{Active: true, Bindings: bindings}, nil
}

// childVolumePolicy resolves a sub-agent's volume policy from the parent's
// run policy + the child's AgentDef (RFC AH §4). Three cases:
//
//   - Parent NOT confined by volumes (inactive — legacy/no `default`): the
//     child is resolved as if top-level (its own declared volumes, or the
//     operator `default`, or the inactive legacy fallback). There is no
//     parent volume scope to narrow against, and the child's volumes come
//     from its own operator-authored AgentDef, not from the parent.
//   - Unbound child of a confined parent: INHERIT the parent's policy
//     verbatim — the helper works within the parent's scope, exactly as a
//     sub-agent inherits the parent's host allowlist.
//   - Bound child of a confined parent: NARROW — child-declared ∩ parent
//     (narrow-only; a child can never reach a volume the parent lacks).
func (s *Server) childVolumePolicy(ctx context.Context, parentVol tools.VolumePolicyValue, def config.AgentDef) (tools.VolumePolicyValue, error) {
	own, err := s.volumePolicyForAgent(ctx, def)
	if err != nil {
		return tools.VolumePolicyValue{}, err
	}
	return tools.ChildVolumes(parentVol, own, len(def.Volumes) > 0), nil
}

// applyAgentDefOverlay overlays the v0.8.5 agent_defs.definition JSON
// onto a static cfg.Agents entry, producing the effective AgentDef
// for one sub-run. Mirrors the mutable-subset list maintained by the
// AgentDef tool's `mergedDef`: provider, model, tier, effort,
// max_tokens, max_iterations, system_prompt, tools, skills,
// providers, models, memory_scopes, memory_quota_bytes. Substrate policy fields
// (agent_def_scopes, evaluation_scopes) are NOT overlaid — they stay
// with the static yaml so the operator's substrate-capability gate
// can't be widened by a fork. Tools narrowing is enforced at
// AgentDef.create/fork time (the tool refuses widening); here we
// simply trust the persisted row.
//
// Malformed JSON returns the base unchanged — the AgentDef tool's
// schema ensures rows are well-formed, so this is defensive only.
// pinnedSubAgentDef is the effective definition of a sub-run pinned to one
// stored version. The overlay REPLACES tools with the stored list, and a stored
// list never carries the Context default (that is applied when a definition is
// resolved, not written), so a pinned sub-run used to lose Context even when
// its base had it. The base's disable_context survives the overlay, so an
// opt-out still holds, and so do the base's "-Name" removals in tools.
func pinnedSubAgentDef(base config.AgentDef, definition json.RawMessage) config.AgentDef {
	def := applyAgentDefOverlay(base, definition)
	def.Tools = config.WithRemovals(def.Tools, base.Tools)
	config.AddContextToolDefault(&def)
	return def
}

func applyAgentDefOverlay(base config.AgentDef, definition json.RawMessage) config.AgentDef {
	if len(definition) == 0 {
		return base
	}
	// Decode into a partial AgentDef-shaped struct. Using
	// config.AgentDef directly would pull substrate policy fields
	// into the merge by accident; an inline anonymous struct keeps
	// the overlay surface explicit.
	var ov struct {
		Provider            string                            `json:"provider,omitempty"`
		Model               string                            `json:"model,omitempty"`
		Tier                string                            `json:"tier,omitempty"`
		Effort              string                            `json:"effort,omitempty"`
		MaxTokens           int                               `json:"max_tokens,omitempty"`
		MaxIterations       int                               `json:"max_iterations,omitempty"`
		UnboundedIterations bool                              `json:"unbounded_iterations,omitempty"`
		SystemPrompt        string                            `json:"system_prompt,omitempty"`
		Tools               []string                          `json:"tools,omitempty"`
		Skills              []string                          `json:"skills,omitempty"`
		Providers           []string                          `json:"providers,omitempty"`
		Models              map[string][]config.TierCandidate `json:"models,omitempty"`
		MemoryScopes        []string                          `json:"memory_scopes,omitempty"`
		MemoryQuotaBytes    int                               `json:"memory_quota_bytes,omitempty"`
		MemoryBackend       string                            `json:"memory_backend,omitempty"`
		// *int because 0 is a meaningful explicit value ("force no
		// retries"); non-pointer would collapse "not in overlay" and
		// "explicitly disable" into the same case and silently strip
		// the static yaml's high-stakes intent on a substrate sub-run.
		RetryAttempts *int `json:"retry_attempts,omitempty"`
		// The version's own override lock. Without it a spawn that pins a
		// locked version would run it open, and the lock would hold only
		// for the version that happens to be active. It can only ADD the
		// lock: like every other policy field, a pinned version never
		// loosens what the base says.
		AllowOverrides *bool `json:"allow_overrides,omitempty"`
		// The version's retention mode, add-only for the same reason.
		Retention string `json:"retention,omitempty"`
		// The version's read-only setting for ephemeral volumes, add-only
		// for the same reason: a spawn that pins a read-only version must
		// not run it with write access because the active version has none.
		EphemeralVolumes string `json:"ephemeral_volumes,omitempty"`
	}
	if err := json.Unmarshal(definition, &ov); err != nil {
		slog.Warn("agent_def overlay: malformed definition JSON, falling back to static", "err", err)
		return base
	}
	out := base
	// Pin XOR Tier, the same rule AgentDef create/fork and resolveAgentDef
	// keep: a row that pins (provider OR model) clears the base's tier, and a
	// row that only names a tier clears the base's whole pin — a provider left
	// behind would read as a pin and win over the tier. A row stored before
	// create/fork refused both can still carry both; the pin wins, matching
	// resolveAgentDef.
	switch {
	case ov.Provider != "" || ov.Model != "":
		if ov.Provider != "" {
			out.Provider = ov.Provider
		}
		if ov.Model != "" {
			out.Model = ov.Model
		}
		out.Tier = ""
	case ov.Tier != "":
		out.Tier = ov.Tier
		out.Provider, out.Model = "", ""
	}
	if ov.Effort != "" {
		out.Effort = ov.Effort
	}
	if ov.MaxTokens != 0 {
		out.MaxTokens = ov.MaxTokens
	}
	if ov.MaxIterations != 0 {
		out.MaxIterations = ov.MaxIterations
	}
	if ov.UnboundedIterations {
		out.UnboundedIterations = true
	}
	if ov.SystemPrompt != "" {
		out.SystemPrompt = ov.SystemPrompt
	}
	if ov.Tools != nil {
		out.Tools = ov.Tools
	}
	if ov.Skills != nil {
		out.Skills = ov.Skills
	}
	if ov.Providers != nil {
		out.Providers = ov.Providers
	}
	if ov.Models != nil {
		out.Models = ov.Models
	}
	if ov.MemoryScopes != nil {
		out.MemoryScopes = ov.MemoryScopes
	}
	if ov.MemoryQuotaBytes != 0 {
		out.MemoryQuotaBytes = ov.MemoryQuotaBytes
	}
	if ov.MemoryBackend != "" {
		out.MemoryBackend = ov.MemoryBackend
	}
	if ov.RetryAttempts != nil {
		// Pointer-set means the substrate row carries an explicit
		// override (including 0). Nil leaves the static yaml's
		// RetryAttempts in place — including the static yaml's own
		// "force 0" for high-stakes agents.
		out.RetryAttempts = ov.RetryAttempts
	}
	if ov.AllowOverrides != nil && !*ov.AllowOverrides {
		locked := false
		out.AllowOverrides = &locked
	}
	if ov.Retention == retentionmode.None {
		out.Retention = retentionmode.None
	}
	if ov.EphemeralVolumes == config.EphemeralVolumesReadOnly {
		out.EphemeralVolumes = config.EphemeralVolumesReadOnly
	}
	return out
}

// mergedChannelDefs returns the operator-declared channel defs by name —
// static yaml (cfg.Channels) first, then runtime-substrate rows from the
// store (yaml wins on a name collision, matching ListChannels' precedence).
// includeRuntime gates the store query: callers needing only the static set
// pass false to skip the read.
//
// F29: a channel declared at runtime (POST /v1/_channels, persisted in the
// `channels` table) must be usable for pub/sub exactly like a yaml channel,
// so the runtime store is merged in here.
//
// Single source of truth for a channel's declared scope: both
// channelPolicyForAgent (the per-agent Channel tool policy) and
// ResolveChannelScope (the scheduler on_complete publish path, F37) build on
// it so static + runtime channels resolve identically everywhere.
//
// The runtime rows are the ctx principal's tenant's; mergedChannelDefsFor
// names the tenant explicitly, for callers whose ctx carries no identity.
func (s *Server) mergedChannelDefs(ctx context.Context, includeRuntime bool) map[string]tools.ChannelDef {
	return s.mergedChannelDefsFor(ctx, tenantFromCtx(ctx), includeRuntime)
}

// mergedChannelDefsFor is mergedChannelDefs with the runtime rows taken from
// tenantID's own channels.
func (s *Server) mergedChannelDefsFor(ctx context.Context, tenantID string, includeRuntime bool) map[string]tools.ChannelDef {
	channels := make(map[string]tools.ChannelDef, len(s.cfg().Channels))
	for name, ch := range s.cfg().Channels {
		channels[name] = tools.ChannelDef{
			Name:        name,
			Scope:       ch.Scope,
			DefaultTTL:  ch.DefaultTTL,
			MaxMessages: ch.MaxMessages,
			Semantic:    ch.Semantic,
			Publisher:   ch.Publisher, // v0.8.6: agent publish refusal when "system"
			Hold:        ch.Hold,      // RFC CY: store-without-delivering breakpoint
			Hooked:      ch.HasHooks(),
		}
	}
	if includeRuntime && s.store != nil {
		if rows, err := s.store.ChannelsList(ctx); err == nil {
			// runtime channels are per-tenant; yaml channels stay
			// operator-global. Skip runtime rows owned by another tenant so an
			// agent only resolves the channels its own tenant declared.
			for _, r := range rows {
				if r.TenantID != tenantID {
					continue
				}
				if _, exists := channels[r.Name]; exists {
					continue // yaml takes precedence on a name collision
				}
				channels[r.Name] = tools.ChannelDef{
					Name:        r.Name,
					Scope:       r.Scope,
					DefaultTTL:  r.DefaultTTL,
					MaxMessages: r.MaxMessages,
					Semantic:    r.Semantic,
					Publisher:   r.Publisher,
					Hold:        r.Hold,
					Hooked:      !store.NoChannelHooks(r.Hooks),
				}
			}
		}
	}
	return channels
}

// channelPolicyForAgent builds the v0.8.4 Channel-tool policy from the agent
// yaml + the top-level `channels:` block AND the runtime channel store.
// Returns the run policy's Channel field. The Channels map is a
// copy of every declared channel — the tool layer needs the per-channel
// scope/TTL/max_messages even for channels NOT in this agent's allowlist
// (e.g. to phrase a useful refusal message). The runtime store read is
// skipped when the agent has no channel allowlist at all (it can't touch a
// channel either way), so the common no-channels run pays nothing.
func (s *Server) channelPolicyForAgent(ctx context.Context, agentDef config.AgentDef) tools.ChannelPolicyValue {
	includeRuntime := len(agentDef.Channels.Publish) > 0 || len(agentDef.Channels.Subscribe) > 0 || len(agentDef.Channels.Listen) > 0
	return s.withTeamLocalChannels(ctx, agentDef, tools.ChannelPolicyValue{
		Publish:   agentDef.Channels.Publish,
		Subscribe: agentDef.Channels.Subscribe,
		Listen:    agentDef.Channels.Listen,
		Channels:  s.mergedChannelDefs(ctx, includeRuntime),
	})
}

// ResolveChannelScope returns the DECLARED channel def by name, consulting
// static yaml + runtime substrate (the same merge the Channel tool uses).
// ok=false when the channel is declared nowhere.
//
// Injected into the scheduler so a scheduler publish lands at the channel's
// DECLARED scope — a hook publishing to a scope:global channel writes under
// global, not under the run's user scope where a global reader (admin peek,
// Channel.await/subscribe resolving global) can't see it (F37 / RFC T) — and
// so it honours the channel's declared default_ttl / max_messages, which a
// cadence writer needs and previously never received. main.go adapts the def
// to the scheduler's own DeclaredChannel — the two packages share a wiring
// point, not a type.
//
// tenantID is the tenant whose runtime channels are consulted, passed
// explicitly: the scheduler and the team walks resolve on a ctx that carries
// no identity, where the ctx's tenant is the shared one — and a tenant's own
// runtime channel was then "not declared".
func (s *Server) ResolveChannelScope(ctx context.Context, tenantID, channel string) (tools.ChannelDef, bool) {
	def, ok := s.mergedChannelDefsFor(ctx, tenantID, true)[channel]
	return def, ok
}

// ChannelWriteDef resolves what the channel writer needs from a channel's
// definition, in the tenant the message is written in. Wired as the writer's
// DefResolver, so every write — the Channel tool, the scheduler, webhooks,
// heartbeats, interrupts, the admin endpoints — honours the definition
// through this one lookup, fresh on each write (a hold set mid-run applies to
// the run's next publish).
//
// A POINT lookup, not the mergedChannelDefs scan ResolveChannelScope uses: it
// runs on every write. Static yaml wins over a runtime row, matching the merge
// order everywhere else. A channel declared nowhere is written as-is (a
// document's change feed, an undeclared `_system/*` channel). A store fault is
// an error, and the write is refused: a definition that cannot be read must
// not be written past.
//
// tenantID is never read from ctx, which on the webhook relay and a schedule
// tick carries no identity.
func (s *Server) ChannelWriteDef(ctx context.Context, tenantID, channel string) (channels.WriteDef, error) {
	if def, ok := s.cfg().Channels[channel]; ok {
		// An operator's channel: its hooks are the operator's, whoever writes.
		return channels.WriteDef{Hold: def.Hold, Hooked: def.HasHooks(), HookTenant: ""}, nil
	}
	// A workspace's own channel (RFC HL §2, plan B2) has no definition of
	// its own: its bounds are the declaration's, checked before the write,
	// and it carries no hold and no hooks. A name under the prefix that is
	// not one is refused, as for a team's. An "@" name is an agent's
	// reference, resolved to the stored name before anything is written.
	if strings.HasPrefix(channel, wsspec.RefPrefix) {
		return channels.WriteDef{}, fmt.Errorf("channel %q is a workspace reference, not a stored channel name", channel)
	}
	if strings.HasPrefix(channel, wsspec.ChannelPrefix) {
		if _, _, ok := wsspec.Split(channel); !ok {
			return channels.WriteDef{}, fmt.Errorf("channel %q is under the reserved %q prefix and names no workspace's channel", channel, wsspec.ChannelPrefix)
		}
		return channels.WriteDef{}, nil
	}
	if s.store == nil {
		return channels.WriteDef{}, nil
	}
	// The reserved prefix holds only team channels: a name under it that is
	// not one is refused, not written as an undeclared channel.
	if teamspec.IsChannelName(channel) {
		team, local, ok := store.SplitTeamChannelName(channel)
		if !ok {
			return channels.WriteDef{}, fmt.Errorf("channel %q is under the reserved %q prefix and names no team's channel", channel, teamspec.ChannelPrefix)
		}
		return s.teamChannelWriteDef(ctx, tenantID, team, local)
	}
	row, err := s.store.ChannelGet(ctx, tenantID, channel)
	switch {
	case err == nil:
		// A runtime channel's hooks are its owner's.
		return channels.WriteDef{Hold: row.Hold, Hooked: !store.NoChannelHooks(row.Hooks), HookTenant: row.TenantID}, nil
	case isNotFound(err):
		return channels.WriteDef{}, nil
	default:
		return channels.WriteDef{}, err
	}
}

// ChannelHookDef resolves a channel's definition for the channel-hook worker,
// in the tenant whose definition carries the hooks (the message's hook
// tenant): the operator's yaml first, then that tenant's runtime row. Read
// when a message is decided, so a hook added or removed since it was written
// applies, and so does a hold.
func (s *Server) ChannelHookDef(ctx context.Context, tenant, channel string) (channelhooks.Def, bool, error) {
	if def, ok := s.cfg().Channels[channel]; ok {
		return channelhooks.Def{Hold: def.Hold, Hooks: def.Hooks, Static: true}, true, nil
	}
	if s.store == nil {
		return channelhooks.Def{}, false, nil
	}
	row, err := s.store.ChannelGet(ctx, tenant, channel)
	switch {
	case err == nil:
		def := channelhooks.Def{Hold: row.Hold}
		if !store.NoChannelHooks(row.Hooks) {
			// Not guessed past: a stored value that does not decode is a
			// fault, and the worker retries rather than deliver.
			if err := json.Unmarshal(row.Hooks, &def.Hooks); err != nil {
				return channelhooks.Def{}, false, fmt.Errorf("channel %q: stored hooks: %w", channel, err)
			}
		}
		return def, true, nil
	case isNotFound(err):
		return channelhooks.Def{}, false, nil
	default:
		return channelhooks.Def{}, false, err
	}
}

// StaticChannels returns the operator's config channels as they are now, a
// reload included: what the channel-webhook feed reads each pass.
func (s *Server) StaticChannels() map[string]config.Channel {
	if c := s.cfg(); c != nil {
		return c.Channels
	}
	return nil
}

// fallbackForRun builds the v0.8.2 PR-2 runtime-fallback policy +
// re-resolve closure for one run. Returns zero/nil when the
// operator has no user_tiers configured OR the resolved tier has
// fallback_on_error=false (free-tier cost-cap semantics).
//
// The closure captures agentName + userTier so the loop can call
// it on a retryable error mid-run. It walks the same path as the
// initial resolveAgent: mark the failed (provider, model) stalled
// in the matrix, ask the resolver for the next candidate, look up
// the corresponding driver.
//
// On no-more-candidates the closure returns an error — the loop
// then surfaces the ORIGINAL provider error to the caller (the
// fallback path is terminal for this run).
//
// A fallback moves no concurrency slot: a run holds none between calls, and
// its next call takes one in the lane of whichever provider it is made to.
func (s *Server) fallbackForRun(ctx context.Context, tenantID, userID, agentName, userTier string, restricted bool, routing *routingOverride) (loop.FallbackPolicy, func(ctx context.Context, failedProvider, failedModel string, cause error) (providers.Provider, string, string, error)) {
	models, err := s.tenantModels(ctx, tenantID)
	if err != nil {
		return loop.FallbackPolicy{}, nil
	}
	overlay := userTierOverlay(models, userTier)
	if overlay == nil || !overlay.FallbackOnError {
		return loop.FallbackPolicy{}, nil
	}
	policy := loop.FallbackPolicy{
		Enabled:         true,
		MaxAttempts:     overlay.MaxFallbackAttempts, // 0 = loop uses its own default (3)
		UserTierName:    overlay.Name,
		PinAfterSuccess: s.cfg().Env.FallbackPinAfterSuccess,
	}
	reResolve := func(ctx context.Context, failedProvider, failedModel string, cause error) (providers.Provider, string, string, error) {
		// Mark the failed pair stalled BEFORE re-resolving so the
		// resolver's matrix walks past it. SetReachable=false on
		// the model only, not the whole provider — other models on
		// the same provider may still be valid.
		//
		// Only for a model fault (providers.StallsModel): the matrix is shared
		// by every run. The loop cascades only retryable and retired-model
		// errors today, so a permanent request error never gets here; the
		// check keeps this site from drifting from the loop's. A 429 or a cut
		// stream is retryable and does get here: it cools the pair for the
		// tier's rate-limit window, as the loop's own feedback does, instead
		// of stalling it until the next probe.
		if s.resolver != nil {
			keys := &runKeys{ctx: ctx, tenantID: tenantID, agentName: agentName, userID: userID}
			switch {
			case providers.CoolsModel(cause):
				s.markRateLimitedFn(overlay.Name, keys)(failedProvider, failedModel, 0)
			case providers.StallsModel(cause):
				s.markStalledFn(keys)(failedProvider, failedModel, cause.Error())
			}
		}
		// Re-resolve with the same agent + user_tier at the run's tenant
		// (RFC N — captured tenantID, not a ctx-derived/empty tenant). The
		// resolver's stall flag we just set excludes the failed pair; the
		// next non-stalled candidate in the user_tier's priority is what
		// we get back. RFC AX: carry the SAME restriction so a restricted run
		// can't fall back to a provider it can't key.
		// RFC DC P1: re-resolve against the run's OWN routing. Without this a
		// fallback re-derives from the definition and silently drops the
		// caller's override — the same silent divergence RFC DD existed to
		// close, arriving here through a different door.
		newProviderID, newModel, newEffort, err := s.resolveAgent(ctx, tenantID, userID, agentName, userTier, restricted, routing)
		if err != nil {
			return nil, "", "", err
		}
		if err := s.refuseFallbackToCode(ctx, tenantID, failedProvider, newProviderID); err != nil {
			return nil, "", "", err
		}
		newProvider, err := s.providerFor(ctx, tenantID, newProviderID)
		if err != nil {
			return nil, "", "", err
		}
		return newProvider, newModel, newEffort, nil
	}
	return policy, reResolve
}

// convertConfigCandidates translates the config-package representation
// of per-agent tier candidates into the resolver-package representation.
// Keeping the resolver package free of internal/config imports avoids
// circularity (resolver is consumed by the HTTP server, which already
// depends on config).
func convertConfigCandidates(in map[string][]config.TierCandidate, models map[string]config.ModelRef) map[string][]resolve.Candidate {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]resolve.Candidate, len(in))
	for tier, cands := range in {
		conv := make([]resolve.Candidate, 0, len(cands))
		for _, c := range cands {
			// Expand model aliases (top-level models:) the same way the
			// pin path does — so model: <alias> works in a tier candidate
			// too, not only as a pin. The resolver matches literal model
			// strings, so expansion must happen here at the boundary. RFC BG:
			// a pattern alias surfaces a glob (pat) the resolver turns into a
			// concrete model against the live catalog.
			prov, mdl, pat := config.ExpandModelAlias(models, c.Provider, c.Model)
			conv = append(conv, resolve.Candidate{Provider: prov, Model: mdl, ModelPattern: pat})
		}
		out[tier] = conv
	}
	return out
}

// recallIndexForRun builds the run-scoped recall index (RFC CT) for a fresh run,
// or nil to leave recall off. It is built only when the merged context policy sets
// recall AND an embedder is configured: without an embedder the index cannot key
// or query anything, so it degrades to a no-op rather than a half-wired feature.
// nil flows into loop.RunOptions.RecallIndex, whose harvest/stamp are nil-safe, so
// the default path stays byte-identical. Deliberately NOT called on the resume
// path (a resumed run replays past distillations without harvesting).
func (s *Server) recallIndexForRun(cx *config.Context) *recall.Index {
	if !s.recallActive(cx) {
		return nil
	}
	return recall.NewIndex(s.embedder, 0)
}

// recallActive reports whether recall-augmented distillation is active for a run:
// the agent opted into context.recall AND an embedder is configured (without one
// both the run-scoped index and the Recall tool's persistent fallback are inert).
func (s *Server) recallActive(cx *config.Context) bool {
	return cx != nil && cx.Recall != nil && *cx.Recall && s.embedder != nil
}

// grantRecallTool ensures the Recall builtin is in a run's toolset when the agent
// enabled context.recall — so enabling recall "just works" without ALSO having to
// list Recall in tools: (an empty tools: grants NO tools, and even a populated one
// easily omits it). No-op when recall is inactive or Recall is already granted.
//
// This intentionally widens the per-agent tools allowlist, but not the trust
// boundary: Recall is read-only over the run's OWN evicted spans and the agent's
// OWN memory scope, so granting it on the operator's explicit context.recall opt-in
// exposes no data the agent could not already reach.
func (s *Server) grantRecallTool(allowed []tools.Tool, cx *config.Context) []tools.Tool {
	if !s.recallActive(cx) {
		return allowed
	}
	for _, t := range allowed {
		if t.Name() == "Recall" {
			return allowed
		}
	}
	for _, t := range s.tools {
		if t.Name() == "Recall" {
			return append(allowed, t)
		}
	}
	return allowed
}

// RunOnce is the one start of a top-level run, for every transport: the HTTP
// routes POST /v1/runs and POST /v1/sessions/{id}/messages (run_start.go),
// gRPC Run / Continue, the MCP spawn tools, runs:batch, a started draft, the
// triggers and a restarted queued run all translate their request into a
// runner.RunInput and call here.
//
// The function blocks until the loop terminates (a Detached run: until it
// ends or its caller leaves). Sentinel errors (runner.ErrFoo) come back so
// each wire surface can map to its own status codes (HTTP 4xx/5xx vs gRPC
// codes).
//
// RunOnce drives the phases of a run start (run_admission.go) in this order:
//
//	rate > validate > identity > session > owner > conditions > agent >
//	replay > provider > pause > budget > agent_id > run context > slot >
//	budget at start > re-resolve after queue > tools > prompt > run config >
//	volumes > rows > wiring > emit > loop ctx > options > launch
//
// Several positions are rules, not taste, and
// TestRunOnce_PhasesRunInTheirSecurityOrder pins them:
//   - the caller's rate is counted before anything else, so every start a
//     transport asks for costs its caller one, whatever happens next;
//   - the condition facts are stamped (conditions) before the first access
//     question that reads them (agent);
//   - budget admission comes before the slot, so a run over its ceiling is
//     refused rather than queued, and again at start, because a run that
//     queued may have crossed its ceiling while it waited;
//   - the caller's ACL removes the tools it may not invoke (tools) before the
//     system prompt is built from the toolset (prompt), so the prompt and its
//     memory injection see the narrowed toolset;
//   - the caller's host list only narrows the operator's floor, never widens
//     it (tools), and the run record keeps that narrowed list (run config);
//   - the volumes are read (volumes) before the run is written (rows), so one
//     that cannot be read refuses the run with nothing to undo.
//
// A phase's cleanups run when RunOnce returns, not when the phase does
// (deferToEnd); an error from a phase ends RunOnce with that error.
func (s *Server) RunOnce(ctx context.Context, in runner.RunInput, cb runner.RunCallbacks) error {
	a := &runAdmission{s: s, ctx: ctx, in: in, cb: cb}
	// What a phase defers runs here, when RunOnce returns (deferToEnd).
	defer a.runDeferred()

	if err := a.admitRate(); err != nil {
		return err
	}
	if err := a.validate(); err != nil {
		return err
	}
	if err := a.resolveIdentity(); err != nil {
		return err
	}
	if err := a.resolveSession(); err != nil {
		return err
	}
	if err := a.stampOwner(); err != nil {
		return err
	}
	a.stampConditions()
	if err := a.resolveAgent(); err != nil {
		return err
	}
	if err := a.replaySession(); err != nil {
		return err
	}
	if err := a.resolveProvider(); err != nil {
		return err
	}
	if err := a.checkPause(); err != nil {
		return err
	}
	if err := a.admitBudget(); err != nil {
		return err
	}
	a.assignAgentID()
	a.buildRunContext()
	if err := a.takeSlot(); err != nil {
		return err
	}
	if err := a.admitBudgetAtStart(); err != nil {
		return err
	}
	a.reresolveAfterQueue()
	a.narrowTools()
	a.buildPrompt()
	a.mergeRunConfig()
	if err := a.resolveVolumes(); err != nil {
		return err
	}
	if err := a.createRows(); err != nil {
		return err
	}
	if err := a.wireRun(); err != nil {
		return err
	}
	a.buildEmit()
	a.buildLoopCtx()
	a.buildOptions()
	return a.launch()
}

// Compile-time guard: *Server must satisfy runner.Runner so the
// gRPC wire surface (which depends on the interface) can be wired
// without a separate adapter type.
var _ runner.Runner = (*Server)(nil)

// CancelRegistry exposes the in-memory registry so a parallel API
// surface (the gRPC server in internal/api/grpc) can answer cancel /
// status queries against the same state. Both surfaces are
// constructed in cmd/loomcycle/main.go from the same dependencies;
// they share the registry rather than maintaining parallel ones,
// which would let a cancel issued via gRPC silently miss runs that
// originated on the HTTP path (or vice versa).
func (s *Server) CancelRegistry() *cancel.Registry { return s.cancelReg }

// SteerRegistry exposes the operator-steering registry so main.go can wire the
// cross-replica SteerCoordinator (SetClusterSteerer + the subscriber
// goroutines). nil when steering isn't enabled.
func (s *Server) SteerRegistry() *steer.Registry { return s.steerReg }

// TurnCancelRegistry exposes the per-turn cancel registry so main.go can wire the
// cross-replica TurnCancelCoordinator (SetClusterCanceller + the subscriber
// goroutines, RFC BH P3a). Always non-nil (constructed in NewServer).
func (s *Server) TurnCancelRegistry() *turncancel.Registry { return s.turnCancelReg }

// trySessionLock try-locks session id for a continuation. Returns
// (hold, true) on success and (nil, false) if another caller already
// holds it — in which case the caller should respond 409 / session_busy.
// id must be non-empty; an empty id is a programmer error and panics.
//
// Callers MUST validate the session exists in the store before calling
// this — sessionLocks entries are GC'd only when both refcount=0 AND
// idle ≥ maxIdle, but unknown-ID entries would still hang around for
// at least one GC cycle and leak slowly. The DoS guard remains a
// caller obligation.
func (s *Server) trySessionLock(id string) (*sessionHold, bool) {
	if id == "" {
		panic("trySessionLock: empty session id")
	}
	local, ok := s.sessionLocks.TryLock(id)
	if !ok {
		return nil, false
	}
	h := &sessionHold{cluster: s.sessionLockPG, id: id, local: local, fence: &sessionFence{}}
	if !h.reacquire(context.Background()) {
		local()
		return nil, false
	}
	return h, true
}

// sessionHold is a continuation's lock on its session. It is the in-process
// lock, held for as long as the request lasts, and in cluster mode also the
// cluster's, so that concurrent continuations on the same session across
// replicas get the same 409. That is a lease, or an advisory lock, which pins a pool
// connection, so a continuation lets it go while it waits in the run queue
// and takes it back once it has its slot: a queue of continuations, each
// pinning a connection, could drain the pool that the running runs need to
// record their events and finish, and the queue waits for exactly their
// slots. The in-process lock still keeps the session from every other request
// on this replica while it waits.
//
// A nil hold is a run on no existing session, and every method is a no-op on
// it. A hold is used by one goroutine at a time: the request that took it,
// or — once a detached run has taken over its teardown — that run's.
type sessionHold struct {
	cluster clusterLocker // nil in single-replica mode
	id      string
	local   func()
	remote  func() // the cluster lock's release; nil while it is not held
	// fence is what the run's writes carry while the cluster lock is a lease
	// (fenceRun). Unlike the rest of the hold it is read by other goroutines.
	fence   *sessionFence
	unfence func()
	// onRelease, when set, runs once the session is let go.
	onRelease func()
}

// reacquire takes the cluster lock, if it is not held. It reports false when
// another replica holds the session, or ctx ended first. The lock outlives ctx.
func (h *sessionHold) reacquire(ctx context.Context) bool {
	if h == nil || h.cluster == nil || h.remote != nil {
		return true
	}
	if leases, ok := h.cluster.(leaseLocker); ok {
		lease, ok := leases.TakeLease(ctx, h.id, h.fence.leaseLost)
		if !ok {
			return false
		}
		h.fence.set(lease)
		h.remote = lease.Release
		return true
	}
	release, ok := h.cluster.TryLock(ctx, h.id)
	if !ok {
		return false
	}
	h.remote = release
	return true
}

// releaseCluster lets the cluster lock go and keeps the in-process one.
func (h *sessionHold) releaseCluster() {
	if h == nil || h.remote == nil {
		return
	}
	h.remote()
	h.remote = nil
	// The run waits or is parked: it stopped at a turn's end, and its row keeps
	// the session. It writes without a fence even if the lease was lost.
	h.fence.set(nil)
}

// release lets the session go.
func (h *sessionHold) release() {
	if h == nil {
		return
	}
	if h.remote != nil {
		h.remote() // and keeps a lost lease's fence: the run's end may be tried again
		h.remote = nil
	}
	if h.unfence != nil {
		h.unfence()
	}
	h.local()
	if h.onRelease != nil {
		h.onRelease()
	}
}

// SetHookRegistry installs the v0.12.5 Phase 6 DB-backed hook
// registry. Called from main.go inside the cluster-mode init block.
// Replaces both the in-process hooks.Registry AND the Dispatcher's
// reference to it so the loop sees the new registry on the next
// tool dispatch.
//
// Invariant: call during boot wiring, BEFORE the server starts serving.
// hookRegistry / hookDispatcher are read unlocked on the request path, so
// safety relies on the happens-before edge from this call to the request
// goroutines ListenAndServe later spawns. It is NOT safe to call concurrently
// with request handling (a hot-reload path would need a guard added here).

// SetHookHeaderSubstitute lets a webhook hook's headers name credentials
// ($cred:<name>), resolved for the run at call time. Call during boot wiring.
func (s *Server) SetHookHeaderSubstitute(f hooks.HeaderSubstitute) {
	s.hookDispatcher.SetHeaderSubstitute(f)
}

// SetCodeHookRunner enables code-js hook bodies. Call during boot wiring,
// before the server serves requests.
func (s *Server) SetCodeHookRunner(r hooks.CodeRunner) {
	s.codeHooks = r
	s.hookDispatcher.SetCodeRunner(r)
}

// SetCodeSlots gives /metrics the limits on code-js bodies to report on. Call
// during boot wiring.
func (s *Server) SetCodeSlots(slots *codeslots.Set) { s.codeSlots = slots }

// SetPgSessionLocker installs the v0.12.5 Phase 6 cluster-wide
// session lock. When non-nil, trySessionLock takes it as well as the
// in-process SessionLockMap (see sessionHold).
//
// Invariant: call during boot wiring, BEFORE the server starts serving —
// sessionLockPG is read unlocked in trySessionLock on the request path. Same
// set-before-Serve contract as SetHookRegistry; not safe to call concurrently
// with request handling.
func (s *Server) SetPgSessionLocker(l *runner.PgSessionLocker) {
	// A nil pointer stored in the interface field would read as non-nil
	// and send every lock to it.
	if l == nil {
		s.sessionLockPG = nil
		return
	}
	s.sessionLockPG = l
}

// clusterLocker is the cluster-wide try-lock behind sessionLockPG:
// runner.PgSessionLocker in production, a fake in tests.
type clusterLocker interface {
	TryLock(ctx context.Context, id string) (release func(), ok bool)
}

// lockedSessionCount returns the number of entries in sessionLocks.
// Test-only: used to assert (a) the DoS fix (unknown IDs must not grow
// the table) and (b) the GC reclaims idle entries.
func (s *Server) lockedSessionCount() int {
	return s.sessionLocks.Size()
}

// RunSessionLockGC periodically prunes session-lock entries whose
// refcount is zero AND whose lastAccessed is older than maxIdle. Run
// it on a goroutine that owns the lifecycle (typically alongside the
// HTTP / gRPC servers in cmd/loomcycle/main.go).
//
// interval and maxIdle are operator-configurable; the recommended
// ratio is maxIdle ≥ 2 × interval so a session that's just woken up
// after a quiet period doesn't get its lock yanked mid-acquisition.
func (s *Server) RunSessionLockGC(ctx context.Context, interval, maxIdle time.Duration) {
	if interval <= 0 || maxIdle <= 0 {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = s.sessionLocks.GC(maxIdle)
		}
	}
}

// Mux returns the http.Handler ready to be served.
//
// /v1 routes are wrapped with recovery middleware so a panic in the agent
// loop, a tool, or a provider driver returns a 500 to the caller instead
// of taking down the process. /healthz stays bare — it should never panic
// and a panic there is a programmer error worth crashing on.
func (s *Server) Mux() http.Handler {
	// The header gates' filter runs before every route (RFC FA P3): it
	// strips smuggled aliases of a gate's identity header before any
	// handler can read one. The open-mode guard runs before it: with no
	// credential, a request a web page sent is refused before anything else
	// reads it (openmode_guard.go). The body deadline is around all of it, so
	// no answer, a 404 included, waits for ever on a body (bodyDeadline).
	routes := s.routes()
	// Counted outside everything, so a guard's own refusal counts too.
	return reqmetrics.HTTP(s.bodyDeadline(s.securityHeaders(s.openModeGuard(routes, s.edgeHeaderFilter(routes)))))
}

// routes is the route table Mux serves.
// tenantTelemetryRoutes registers a tenant's own trace export
// (tenant_telemetry.go): an admin for any tenant, a tenant operator for its
// own, never a member; 404 feature_disabled unless the operator turned it on.
// Here, beside routes (whose last act is to call it), so the route censuses
// that read this file see them.
// The test route asks manage: it sends a span with the tenant's header
// credential, a use of the policy as a write is.
func (s *Server) tenantTelemetryRoutes(mux *http.ServeMux) *http.ServeMux {
	mux.Handle("GET /v1/_telemetry", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleTenantTelemetryGet))))
	mux.Handle("PUT /v1/_telemetry", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleTenantTelemetryPut))))
	mux.Handle("DELETE /v1/_telemetry", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleTenantTelemetryDelete))))
	mux.Handle("POST /v1/_telemetry:test", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleTenantTelemetryTest))))
	return mux
}

// sharedLimitRoutes registers the limits a tenant's callers share: the token
// budgets (RFC AW) and the walk groups (RFC JR). The handlers confine a
// substrate:tenant caller to its own tenant and answer 403 to an
// operator-global or cross-tenant write. Here, beside routes, so the route
// censuses that read this file see them.
func (s *Server) sharedLimitRoutes(mux *http.ServeMux) {
	mux.Handle("GET /v1/_limits", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleLimitsList))))
	mux.Handle("PUT /v1/_limits", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleLimitPut))))
	mux.Handle("DELETE /v1/_limits", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleLimitDelete))))
	mux.Handle("GET /v1/_walk_groups", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleWalkGroupsList))))
	mux.Handle("PUT /v1/_walk_groups", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleWalkGroupPut))))
	mux.Handle("DELETE /v1/_walk_groups", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleWalkGroupDelete))))
}

// modelConfigRoutes registers the model configuration changed while the service
// runs (model_config.go): an admin for the deployment and any tenant, a tenant
// operator for its own, never a member. Here, beside routes (whose last act is
// to call it), so the route censuses that read this file see them.
// The test and the model list ask manage: each spends a key on a call out.
func (s *Server) modelConfigRoutes(mux *http.ServeMux) *http.ServeMux {
	mux.Handle("GET /v1/_model_config", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleModelConfigGet))))
	mux.Handle("PATCH /v1/_model_config", recoveryMiddleware(s.authMiddleware(s.modelConfigWithBody(connector.ModelConfigOpUpdate))))
	mux.Handle("DELETE /v1/_model_config", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleModelConfigDelete))))
	mux.Handle("GET /v1/_model_config/revisions", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleModelConfigRevisions))))
	mux.Handle("POST /v1/_model_config:restore", recoveryMiddleware(s.authMiddleware(s.modelConfigWithBody(connector.ModelConfigOpRestore))))
	mux.Handle("POST /v1/_model_config:test", recoveryMiddleware(s.authMiddleware(s.modelConfigWithBody(connector.ModelConfigOpTest))))
	mux.Handle("GET /v1/_model_config/providers/{id}/models", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleModelConfigProviderModels))))
	mux.Handle("PUT /v1/_model_config/policy", recoveryMiddleware(s.authMiddleware(s.modelConfigWithBody(connector.ModelConfigOpSetPolicy))))
	return mux
}

// sqlMemRoutes registers RFC HN's SQL Memory routes: off any run, as the
// signed-in person — one read, one write, a one-call transaction and the
// scope's schema (sqlmem_routes.go).
func (s *Server) sqlMemRoutes(mux *http.ServeMux) *http.ServeMux {
	mux.Handle("POST /v1/_memory/sql/{scope}/query", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSQLQuery))))
	mux.Handle("POST /v1/_memory/sql/{scope}/exec", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSQLExec))))
	mux.Handle("POST /v1/_memory/sql/{scope}/batch", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSQLBatch))))
	mux.Handle("GET /v1/_memory/sql/{scope}/schema", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSQLSchema))))
	return mux
}

// fileRoutes registers the file routes: the File twin's ops and one inbox
// file's bytes (file_routes.go), and one file of a named volume after its
// run ended (RFC HS S2, volume_files.go). GET also answers HEAD.
func (s *Server) fileRoutes(mux *http.ServeMux) *http.ServeMux {
	mux.Handle("POST /v1/runs/{run_id}/file", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRunFile))))
	mux.Handle("GET /v1/runs/{run_id}/inbox/{path...}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRunInboxFile))))
	mux.Handle("GET /v1/volumes/{volume}/files/{path...}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleVolumeFile))))
	return mux
}

// exposureRoutes registers RFC GW §5.3's exposure route: a workspace's
// exposed port, every method, to the workspace's own user (the handler
// decides who). Here, beside routes, so the route censuses that read this
// file see it.
func (s *Server) exposureRoutes(mux *http.ServeMux) *http.ServeMux {
	// The page's headers go on before the middleware, so its refusals carry
	// them too (RFC HI §1: no referrer on every answer of the route).
	mux.Handle("/v1/workspaces/exposures/{id}/{path...}", recoveryMiddleware(exposureHeadersFirst(s.authMiddleware(http.HandlerFunc(s.handleWorkspaceExposure)))))
	// A one-time ticket for a page's socket, for a browser in strict sign-in
	// mode (P9 plan D-P9-42 as ruled 2026-11-25). Gated as the page is.
	mux.Handle("POST /v1/workspaces/exposure-tickets/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleExposureTicket))))
	// A page's state, and the caller's live pages (RFC HI §4). The id with
	// no slash after it: the page itself is always under {id}/.
	mux.Handle("GET /v1/workspaces/exposures/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleExposureState))))
	mux.Handle("GET /v1/workspaces/exposures", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleExposureList))))
	// A client's lease on a page (RFC HI §2). Beside the ticket, not under
	// exposures/{id}/: there it would shadow the page's own /lease path.
	mux.Handle("POST /v1/workspaces/exposure-leases/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleExposureLease))))
	mux.Handle("DELETE /v1/workspaces/exposure-leases/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleExposureLeaseRelease))))
	// A page's frame capability (RFC HI §1). Beside the ticket, not under
	// exposures/{id}/, for the reason the lease is.
	mux.Handle("POST /v1/workspaces/exposure-frames/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleExposureFrame))))
	// A surface's members (RFC IH §6.2). Beside the frame, not under
	// exposures/{id}/, for the reason the lease is.
	mux.Handle("GET /v1/workspaces/exposure-members/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleExposureMembers))))
	mux.Handle("PUT /v1/workspaces/exposure-members/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleExposureMembersPut))))
	mux.Handle("DELETE /v1/workspaces/exposure-members/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleExposureMembersDelete))))
	// A page's close, and a persistent surface's on_event or persistence,
	// by its owner without a run (RFC IH §6.13.5, §6.13.7). The id with no
	// slash after it, as the state read: the page is under {id}/.
	mux.Handle("DELETE /v1/workspaces/exposures/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleExposureClose))))
	mux.Handle("PATCH /v1/workspaces/exposures/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleExposurePatch))))
	// RFC HM Amendment 3: a FluidUI custom component's host document. The
	// same static page for every surface, holding nothing of any of them,
	// and served without a credential on purpose: a component's frame must
	// load from an address that carries none (workspace_fluid_component.go).
	mux.Handle("GET /v1/fluid/component-host", recoveryMiddleware(http.HandlerFunc(handleFluidComponentHost)))
	return mux
}

// egressRouteDefRoutes registers RFC GW P4's EgressRouteDef: the egress routes
// a tenant writes for its workspaces. Tenant operators only (ScopeTenant in the
// route table, carved out of the member path); the tool stamps the caller's
// tenant. Here, beside routes, so the route censuses that read this file see it.
func (s *Server) egressRouteDefRoutes(mux *http.ServeMux) *http.ServeMux {
	mux.Handle("POST /v1/_egressroutedef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateEgressRouteDef))))
	// RFC HX P1: outbound webhook definitions, on the same terms (tenant
	// operators only, carved out of the member path).
	mux.Handle("POST /v1/_outboundwebhookdef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateOutboundWebhookDef))))
	return mux
}

// designSystemDefRoutes registers RFC HM Amendment 4 §A4.9's DesignSystemDef:
// a tenant's stored FluidUI design systems. Tenant operators only (ScopeTenant
// in the route table, carved out of the member path); the tool stamps the
// caller's tenant and admits the operator's own writes on the operator plane.
func (s *Server) designSystemDefRoutes(mux *http.ServeMux) *http.ServeMux {
	mux.Handle("POST /v1/_designsystemdef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateDesignSystemDef))))
	return mux
}

// fontDefRoutes registers RFC HM Amendment 5 §A5.1's FontDef: a tenant's own
// WOFF2 fonts. Tenant operators only (ScopeTenant in the route table, carved
// out of the member path); the tool stamps the caller's tenant and refuses a
// run and a principal without substrate:tenant itself too.
func (s *Server) fontDefRoutes(mux *http.ServeMux) *http.ServeMux {
	mux.Handle("POST /v1/_fontdef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateFontDef))))
	return mux
}

// ontologyPlanRoutes registers RFC GQ P1's plan: what changes to the ontology would
// do, before any is made. It writes nothing, but its counts cover every scope of the
// tenant: gated (the route table, authz.HTTPRoute) and carved out of the member path as the subject
// merge is; the connector checks the caller again.
func (s *Server) ontologyPlanRoutes(mux *http.ServeMux) *http.ServeMux {
	mux.Handle("POST /v1/_ontology/plan", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologyPlan))))
	// RFC GQ P3.4: the releases taken on confirm and apply, read only. Gated and
	// carved out of the member path as the plan is; the connector checks again.
	mux.Handle("GET /v1/_ontology/releases", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologyReleases))))
	mux.Handle("GET /v1/_ontology/releases/diff", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologyReleaseDiff))))
	mux.Handle("GET /v1/_ontology/releases/{seq}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologyRelease))))
	// RFC GQ P5.7: apply a plan of rolling back to a release. A write of the tenant's
	// vocabulary: gated as the accept is and carved out of the member path; the handler
	// checks the caller again.
	mux.Handle("POST /v1/_ontology/rollback", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologyRollback))))
	// RFC GQ P5.6: the class-rename or re-tag job's status, and a slice of it on the
	// operator's word. Gated and carved out of the member path as the plan is; the
	// connector checks again.
	mux.Handle("GET /v1/_ontology/job", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologyJob))))
	mux.Handle("POST /v1/_ontology/job/resume", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologyJobResume))))
	mux.Handle("POST /v1/_ontology/lenses/refit", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologyLensRefit))))
	// RFC GM P1.5: one page of a scheme's concepts, past the cut GET /v1/_ontology makes
	// at 500. A read of what GET /v1/_ontology reads, gated with it and, unlike the
	// routes above, open to the member path as it is.
	mux.Handle("GET /v1/_ontology/schemes/concepts", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologySchemeConcepts))))
	// RFC HU P1: one level of a scheme as a document tree. A read of what the caller may
	// read, gated with GET /v1/_ontology and open to the member path as it is.
	mux.Handle("GET /v1/_ontology/schemes/tree", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologySchemeTree))))
	mux.Handle("POST /v1/_ontology/schemes/document", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologySchemeDocument))))
	// RFC GM P1.5 PR7: move a scheme's concepts into a scheme document or back. A write
	// of the tenant's vocabulary: gated as the rollback is and carved out of the member
	// path; the connector checks the caller again.
	mux.Handle("POST /v1/_ontology/schemes/move", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologySchemeMove))))
	// RFC HU P3: add, remove and move documents' placements under a scheme's concepts in
	// bulk. The operator's ruling on the tenant's documents: gated as a write and carved
	// out of the member path; the connector checks the caller again.
	mux.Handle("POST /v1/_ontology/placements", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologyPlacements))))
	return mux
}

// userRoutes registers the routes on one user of the roster and on the
// guests among them.
func (s *Server) userRoutes(mux *http.ServeMux) {
	// RFC IP P1: guests, the users of another tenant admitted to this one
	// (guests.go). 404 unless auth.guests.sources names a tenant.
	mux.Handle("GET /v1/_users/guests", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListGuests))))
	mux.Handle("POST /v1/_users/guests", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAdmitGuest))))
	mux.Handle("PATCH /v1/_users/guests/{subject}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleUpdateGuest))))
	mux.Handle("DELETE /v1/_users/guests/{subject}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRemoveGuest))))
	// RFC IV P1: invitations for an identity gate (gate_invitations.go).
	mux.Handle("GET /v1/_users/invitations", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListGateInvitations))))
	mux.Handle("POST /v1/_users/invitations", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleCreateGateInvitation))))
	mux.Handle("DELETE /v1/_users/invitations/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleEndGateInvitation))))
	mux.Handle("PATCH /v1/_users/{subject}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleUpdateUser))))
	// RFC FA P1: the approval queue (pending → active). ScopeTenant via the
	// /v1/_users/ prefix; auth:manage for floor users (authManageRoute).
	mux.Handle("POST /v1/_users/{subject}/approve", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleApproveUser))))
	// RFC FA P1 / D14: a user's sign-in identities and explicit linking
	// (authgate_link.go). Self-service (userSelfServiceRoute); the handlers
	// confine a non-operator to its own subject.
	mux.Handle("GET /v1/_users/{subject}/identities", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListUserIdentities))))
	mux.Handle("POST /v1/_users/{subject}/identities", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleLinkUserIdentity))))
	mux.Handle("DELETE /v1/_users/{subject}/identities/{gate}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleUnlinkUserIdentity))))
	mux.Handle("DELETE /v1/_users/{subject}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDeleteUser))))
}

func (s *Server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	mux.Handle("POST /v1/runs", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRuns))))
	// RFC Y external fan-out: one call spawns N runs concurrently (mode "join").
	// Literal sibling of /v1/runs — distinct from /v1/runs/{run_id}/* (no slash
	// after "runs"), so it cannot collide with the per-run routes.
	mux.Handle("POST /v1/runs:batch", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRunsBatch))))
	mux.Handle("GET /v1/sessions/{id}/transcript", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleTranscript))))
	mux.Handle("POST /v1/sessions/{id}/messages", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMessages))))
	// RFC BJ Phase 4 — replay a session's transcript into a new session under a
	// (possibly different) target agent. {id} is the SOURCE session.
	mux.Handle("POST /v1/sessions/{id}/replay", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleReplay))))
	// v0.4 tracking + cancel API.
	mux.Handle("GET /v1/agents/{agent_id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleGetAgent))))
	mux.Handle("POST /v1/agents/{agent_id}/cancel", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleCancelAgent))))
	mux.Handle("GET /v1/users/{user_id}/agents", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListUserAgents))))
	// v0.9.x n8n RFC Phase 0: SSE stream of run state transitions
	// scoped to one user_id. Filters via ?status=...&agent=...
	// Bearer-authed. Returns 503 when the runStateBus isn't wired
	// (operator-constructed Server without SetRunStateBus).
	mux.Handle("GET /v1/users/{user_id}/agents/stream", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleStreamUserAgents))))
	// v0.7.x resolver introspection — operator-only debug surface.
	mux.Handle("GET /v1/_resolver", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleResolverSnapshot))))
	// RFC JE: what still needs LOOMCYCLE_SECRET_KEY_PREVIOUS, counts only.
	mux.Handle("GET /v1/_secrets/status", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSecretsStatus))))
	// Routing view: per user_tier × tier, the resolved provider/model cascade
	// (top → fallbacks). Tenant-readable (config cascade only); admin also gets
	// live availability + the active-providers header. Scope-gated in
	// the route table (authz.HTTPRoute).
	mux.Handle("GET /v1/_routing", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRouting))))
	// The tenant ontology's operator surface: GET reports the gate + the effective
	// (base ⊕ tenant) types, POST flips draft↔confirmed. Tenant-scoped — a tenant
	// operator confirms its OWN tenant's ontology; the GET provisions the document
	// on first reference so it can be authored before any run needs it. Authoring
	// itself stays in the Path/Document browser. Scope-gated in the route table (authz.HTTPRoute).
	mux.Handle("GET /v1/_tenants", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListTenants))))
	mux.Handle("GET /v1/_users/{subject}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleInspectUser))))
	mux.Handle("GET /v1/_erasure", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleErasureReport))))
	mux.Handle("POST /v1/_erasure", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleErasureExecute))))
	mux.Handle("GET /v1/_ontology", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntology))))
	mux.Handle("POST /v1/_ontology", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologySetStatus))))
	// RFC CA phase 1: resolve a proposal, and adopt a standard type into the document.
	// Both are operator actions on the caller's own ontology, gated with the pair above.
	mux.Handle("POST /v1/_ontology/proposals", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologyProposal))))
	mux.Handle("POST /v1/_ontology/adopt", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologyAdopt))))
	// RFC FR P2: fold one subject into another. An operator decision on the
	// caller's own tenant, gated with the routes above and carved out of the
	// member path; the connector checks the caller again for gRPC and MCP.
	mux.Handle("POST /v1/_ontology/subjects/merge", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologySubjectMerge))))
	// RFC FR P4: bind a subject to the user it stands for, or clear it. Gated and
	// carved out as the merge is; the connector checks the caller again.
	mux.Handle("POST /v1/_ontology/subjects/principal", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOntologySubjectPrincipal))))
	// RFC FS P0: the statement review queue, bulk rulings and their undo.
	// ScopeTenant and open to the member path; the connector decides who may
	// rule on each statement (an operator, or a member holding `review`).
	mux.Handle("GET /v1/_statements/review", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleStatementReviewQueue))))
	mux.Handle("POST /v1/_statements/rule", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleStatementRule))))
	mux.Handle("POST /v1/_statements/revert", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleStatementRevert))))
	mux.Handle("GET /v1/_statements/rulings", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleStatementRulings))))
	// RFC FS P2: the review policy applied over the queue. The same gate; the
	// connector admits only an operator.
	mux.Handle("POST /v1/_statements/apply_policy", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleStatementApplyPolicy))))
	// RFC FS P4: the judge's agreement report. The same gate; the handler
	// admits only an operator.
	mux.Handle("GET /v1/_statements/agreement", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleStatementAgreement))))
	// RFC BK P3: resident interactive sub-agent visibility + operator control.
	// GET lists (tenant-scoped); POST close/cancel act on one (tenant-gated).
	// Per-replica (the resident registry is in-process). Scope-gated in
	// the route table (authz.HTTPRoute) (ScopeTenant).
	mux.Handle("GET /v1/_resident", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListResident))))
	mux.Handle("POST /v1/_resident/{run_id}/close", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleResidentClose))))
	mux.Handle("POST /v1/_resident/{run_id}/cancel", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleResidentCancel))))
	// Operator-triggered immediate re-probe (issue #88) — unsticks the
	// availability matrix after a transient outage without a restart,
	// instead of waiting up to a full probe interval for the next tick.
	mux.Handle("POST /v1/_resolve/probe", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleResolveProbe))))
	// RFC CK — runtime config reload. Re-loads the layered YAML and applies the
	// reloadable sections (providers/models/tiers/provider_priority) in place;
	// ?dry_run=1 returns the section diff. Admin-gated by the /v1/_ prefix.
	mux.Handle("POST /v1/_config/reload", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleConfigReload))))
	mux.Handle("GET /v1/_config/teams", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleConfigTeams))))
	// v0.12.x live provider introspection. Complements /v1/_resolver
	// (cached matrix) by doing a fresh ListModels round-trip — useful
	// after adding a model to the upstream console without waiting
	// 15 min for the next periodic probe.
	mux.Handle("GET /v1/_providers/{id}/models", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleProviderModels))))
	// Configured model aliases (the top-level `models:` map). Tenant-readable
	// so a UI can offer aliases in a model picker and store the alias on an
	// agent/fork (which then tracks the operator's local override) instead of a
	// concrete model. Non-secret global config; scope-gated to substrate:tenant
	// in the route table (authz.HTTPRoute).
	mux.Handle("GET /v1/_models", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListModels))))
	// RFC BY: the user-facing runnable-agent catalog. Member-read gated
	// (runs:read in the route table), so a delegated user
	// token discovers the agents it may run without knowing names out of band;
	// the handler tiers the result by the caller's access mode (bundled always,
	// tenant only for a non-isolated caller, own reserved).
	mux.Handle("GET /v1/_runnable-agents", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRunnableAgents))))
	// v0.7.3+ user picker — admin-style endpoint surfacing distinct
	// user_ids that have runs in the store. Bearer-authed; drives
	// the Web UI's run-list user dropdown.
	mux.Handle("GET /v1/_users", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListUsers))))
	// RFC EY P4: user groups, ACL rule lists, bindings, and the AuthZEN-shaped
	// evaluate / explain / simulate questions. Tenant-confined by the handlers
	// (adminFocusedTenant); operator-only for members (memberpath.CarvedOut).
	mux.Handle("GET /v1/_groups", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListGroups))))
	mux.Handle("POST /v1/_groups", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleUpsertGroup))))
	mux.Handle("GET /v1/_groups/{name}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleGetGroup))))
	mux.Handle("GET /v1/_groups/{name}/effective", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleGroupEffective))))
	mux.Handle("DELETE /v1/_groups/{name}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDeleteGroup))))
	mux.Handle("POST /v1/_groups/{name}/members", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAddGroupMember))))
	mux.Handle("DELETE /v1/_groups/{name}/members/{kind}/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRemoveGroupMember))))
	mux.Handle("POST /v1/_acldef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAclDef))))
	mux.Handle("GET /v1/_acldef/names", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListAclDefNames))))
	mux.Handle("GET /v1/_aclbinding", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListBindings))))
	mux.Handle("POST /v1/_aclbinding", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleCreateBinding))))
	mux.Handle("DELETE /v1/_aclbinding/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRetireBinding))))
	mux.Handle("POST /v1/_authz/evaluation", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthzEvaluation))))
	mux.Handle("POST /v1/_authz/evaluations", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthzEvaluations))))
	mux.Handle("POST /v1/_authz/explain", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthzExplain))))
	mux.Handle("POST /v1/_authz/simulate", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthzSimulate))))
	// RFC BX P2a — the tenant-owned first-class users table. Create /
	// update / delete are tenant-operator actions (substrate:tenant, admin
	// also satisfies); the handlers derive the authoritative tenant from the
	// principal (never the wire) and 404 cross-tenant. Scope-gated in
	// the route table (authz.HTTPRoute) (POST here; PATCH/DELETE via the /v1/_users/ prefix).
	mux.Handle("POST /v1/_users", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleCreateUser))))
	s.userRoutes(mux)
	// RFC BX P2c — delegated per-user token minting. A substrate:tenant operator
	// mints / lists / revokes bearer tokens for its OWN users (bounded
	// delegation): the tenant is forced from the principal, scopes are derived
	// from the user's access_mode, and list/revoke are confined to member tokens.
	// All three are ScopeTenant via the /v1/_users/ prefix case in
	// the route table (authz.HTTPRoute) (a substrate:user member is auto-denied). The more
	// specific token patterns win over GET/PATCH/DELETE /v1/_users/{subject}.
	mux.Handle("POST /v1/_users/{subject}/tokens", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMintUserToken))))
	mux.Handle("GET /v1/_users/{subject}/tokens", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListUserTokens))))
	mux.Handle("DELETE /v1/_users/{subject}/tokens/{def_id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRevokeUserToken))))
	// A user's app sign-ins (OAuth refresh-token families): which apps the
	// person is signed in to, and ending one (app_signins.go). ScopeTenant
	// via the /v1/_users/ prefix, carved out of the member path; the ACL asks
	// read or manage principal:user:<subject>. The person's own twins under
	// /v1/_me answer any signed-in principal for its own sign-ins only.
	mux.Handle("GET /v1/_users/{subject}/app-sign-ins", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListUserAppSignIns))))
	mux.Handle("DELETE /v1/_users/{subject}/app-sign-ins/{family_id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleEndUserAppSignIn))))
	mux.Handle("GET /v1/_me/tenants", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMyTenants))))
	mux.Handle("POST /v1/_me/tenant", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSwitchTenant))))
	mux.Handle("GET /v1/_me/app-sign-ins", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListMyAppSignIns))))
	mux.Handle("DELETE /v1/_me/app-sign-ins/{family_id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleEndMyAppSignIn))))
	// RFC FA P2 — the password gate's management API: invitations, reset
	// links, password removal, login renames and the logins of a user. None
	// accepts a password. A tenant operator manages its own tenant, an admin
	// any, and an auth:manage credential any (authManageRoute admits it here
	// and on the /v1/_users CRUD only). Scope-gated in the route table (authz.HTTPRoute).
	mux.Handle("POST /v1/_authgate/{gate}/invites", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthgateCreateInvite))))
	mux.Handle("GET /v1/_authgate/{gate}/invites", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthgateListInvites))))
	mux.Handle("DELETE /v1/_authgate/{gate}/invites/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthgateRevokeInvite))))
	mux.Handle("POST /v1/_authgate/{gate}/resets", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthgateCreateReset))))
	mux.Handle("DELETE /v1/_authgate/{gate}/credentials/{subject}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthgateDeleteCredentials))))
	mux.Handle("PATCH /v1/_authgate/{gate}/logins/{subject}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthgateRenameLogin))))
	mux.Handle("GET /v1/_authgate/{gate}/identities", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthgateListIdentities))))
	mux.Handle("GET /v1/_authgate/{gate}/tenant-status", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthgateTenantStatus))))
	// RFC HT P2: manager_groups memberships (authgate_manager_groups.go).
	mux.Handle("GET /v1/_authgate/{gate}/users/{subject}/groups", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthgateUserGroupsList))))
	mux.Handle("PUT /v1/_authgate/{gate}/users/{subject}/groups/{group}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthgateUserGroupAdd))))
	mux.Handle("DELETE /v1/_authgate/{gate}/users/{subject}/groups/{group}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthgateUserGroupRemove))))
	// RFC FA P6: inbound SCIM 2.0 (scim.go) through the kind: scim gate.
	// Reserved to a scim:provision token (scopeGate), which acts in its own
	// token's tenant only.
	mux.Handle("GET /scim/v2/ServiceProviderConfig", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSCIMServiceProviderConfig))))
	mux.Handle("GET /scim/v2/ResourceTypes", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSCIMResourceTypes))))
	mux.Handle("GET /scim/v2/ResourceTypes/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSCIMResourceTypes))))
	mux.Handle("GET /scim/v2/Schemas", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSCIMSchemas))))
	mux.Handle("GET /scim/v2/Schemas/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSCIMSchemas))))
	mux.Handle("GET /scim/v2/Users", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSCIMListUsers))))
	mux.Handle("POST /scim/v2/Users", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSCIMCreateUser))))
	mux.Handle("GET /scim/v2/Users/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSCIMGetUser))))
	mux.Handle("PUT /scim/v2/Users/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSCIMReplaceUser))))
	mux.Handle("PATCH /scim/v2/Users/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSCIMPatchUser))))
	mux.Handle("DELETE /scim/v2/Users/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSCIMDeleteUser))))
	mux.Handle("GET /scim/v2/Groups", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSCIMListGroups))))
	mux.Handle("POST /scim/v2/Groups", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSCIMCreateGroup))))
	mux.Handle("GET /scim/v2/Groups/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSCIMGetGroup))))
	mux.Handle("PUT /scim/v2/Groups/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSCIMReplaceGroup))))
	mux.Handle("PATCH /scim/v2/Groups/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSCIMPatchGroup))))
	mux.Handle("DELETE /scim/v2/Groups/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSCIMDeleteGroup))))
	// v0.8.6 system channels admin endpoint. Bearer-authed publish to
	// _system/* channels. Used by external monitoring (push alerts in
	// via webhook), ops dashboards (operator-issued alarms), and
	// manual debugging (operator publishes from CLI/curl).
	//
	// {name...} is the multi-segment wildcard (Go's http.ServeMux
	// requires `...` only at the END of the pattern). Handler
	// validates the `_system/` prefix and rejects anything else with
	// 403, so non-system-channel admin publishes are not enabled
	// here. Future verbs (GET to peek, etc.) can use the same path
	// with different methods.
	mux.Handle("POST /v1/_channels/{name...}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSystemChannelPublish))))
	// v0.9.x Channel CRUD — admin (scope=global) + per-user (scope=user)
	// surfaces. Bearer-authed. The trailing /publish|/subscribe|/peek|
	// /ack segment makes these patterns strictly more specific than the
	// system-publish route above so Go 1.22+ mux picks them when both
	// would match. {name} is single-segment; channel names containing
	// slashes (e.g. `findings/alpha`) must URL-encode the slash.
	mux.Handle("POST /v1/_channels/{name}/publish", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAdminChannelPublish))))
	mux.Handle("POST /v1/_channels/{name}/subscribe", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAdminChannelSubscribe))))
	s.channelPeekRoutes(mux)
	mux.Handle("POST /v1/_channels/{name}/ack", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAdminChannelAck))))
	mux.Handle("POST /v1/_channels/{name}/purge", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleChannelPurge))))
	// RFC CY: release held messages on a `hold:` channel. Allowed on yaml
	// channels for the same reason purge is — it moves messages, it does not
	// mutate the definition.
	mux.Handle("POST /v1/_channels/{name}/release", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleChannelRelease))))
	// RFC S client twins — multi-channel fan-in / fan-out. The reserved
	// `_await` / `_broadcast` literals are strictly more specific than the
	// `{name...}` system-publish catch-all, so Go 1.22+ mux routes them here.
	mux.Handle("POST /v1/_channels/_await", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAdminChannelAwait))))
	mux.Handle("POST /v1/_channels/_broadcast", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAdminChannelBroadcast))))
	mux.Handle("POST /v1/users/{user_id}/channels/{name}/publish", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleUserChannelPublish))))
	mux.Handle("POST /v1/users/{user_id}/channels/{name}/subscribe", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleUserChannelSubscribe))))
	mux.Handle("GET /v1/users/{user_id}/channels/{name}/peek", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleUserChannelPeek))))
	mux.Handle("POST /v1/users/{user_id}/channels/{name}/ack", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleUserChannelAck))))
	// v0.9.x n8n RFC Phase 0: list declared channels + aggregate
	// stats (count, oldest/newest visible_at). Used by n8n's
	// credential-picker for the channel-name dropdown; also useful
	// for operator dashboards. Bearer-authed.
	mux.Handle("GET /v1/_channels", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListChannels))))
	// v0.11.5 channel CRUD on the runtime substrate. yaml-declared
	// channels refuse mutations with 409 channel_yaml_immutable. POST
	// /v1/_channels has no name path segment so it doesn't collide
	// with the multi-segment system-publish route above; PATCH +
	// DELETE differ by method from the existing POST /v1/_channels/{name...}.
	mux.Handle("POST /v1/_channels", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleCreateChannel))))
	mux.Handle("PATCH /v1/_channels/{name}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleUpdateChannel))))
	mux.Handle("DELETE /v1/_channels/{name}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDeleteChannel))))
	// v0.8.x process-resource metrics sampler endpoints. All
	// bearer-authed. Return 503 when metricsSampler is nil
	// (metrics.enabled not true).
	mux.Handle("GET /v1/_metrics/samples", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMetricsSamples))))
	mux.Handle("GET /v1/_metrics/runs/{run_id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMetricsRunSummary))))
	mux.Handle("GET /v1/_metrics/summary", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMetricsSummary))))
	// v1.x Prometheus text-format scrape endpoint. Live-read of runtime
	// + concurrency state — no DB hop, no instrumentation surface.
	// Bearer-authed identically to /v1/_metrics/*. See
	// rfcs/observability-profiles.md Decisions 1 + 3.
	mux.Handle("GET /metrics", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMetricsProm))))
	// v0.10.1 — per-tenant fairness inspection. Bearer-authed snapshot
	// of the global semaphore + per-user counts. Sister of the
	// /v1/_metrics/* family; same auth posture.
	mux.Handle("GET /v1/_concurrency/stats", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleConcurrencyStats))))
	// v0.8.21 audit view — paginated cross-session event log with
	// optional type + date-range filter. Drives the Web UI's
	// /ui/audit page. Bearer-authed admin surface.
	mux.Handle("GET /v1/_events", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListEvents))))
	s.authGuardRoutes(mux)
	// RFC FZ Part E — the store-backed audit chain as JSONL. Not the run event
	// log above. ScopeTenant (the route table, authz.HTTPRoute), carved out of the member path.
	mux.Handle("GET /v1/_audit", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuditExport))))
	mux.Handle("GET /v1/_usage", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleUsageReport))))
	mux.Handle("GET /v1/_usage/speed", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleUsageSpeed))))
	mux.Handle("GET /v1/_usage/media", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleUsageMedia))))
	// RFC BM — the data-retention view. Tenant-readable config; the cross-tenant
	// purgeable counts + export dir are admin-only (stripped in the handler).
	// Scope-gated to substrate:tenant in the route table (authz.HTTPRoute).
	mux.Handle("GET /v1/_retention", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRetentionReport))))
	// Timed overrides of an agent's no-trace mode (retention_override.go). An
	// admin for any tenant, a tenant operator for its own; never a member.
	mux.Handle("GET /v1/_retention/overrides", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRetentionOverridesList))))
	mux.Handle("PUT /v1/_retention/overrides", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRetentionOverridePut))))
	mux.Handle("DELETE /v1/_retention/overrides", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRetentionOverrideDelete))))
	// Instance configuration + the live provider/model/search cascade — the
	// out-of-band twin of `Context op=capabilities`, sharing one probe
	// (internal/capabilities) so the two cannot disagree. Any authenticated
	// principal by default (the route table's GET default); readable with NO
	// bearer only under LOOMCYCLE_PUBLIC_CONFIG, which renders a narrowed public
	// view. A presented-but-invalid bearer still 401s rather than downgrading.
	mux.Handle("GET /v1/config", recoveryMiddleware(s.publicOrAuthMiddleware(http.HandlerFunc(s.handleConfig))))
	// Repair memory rows stranded at the legacy "" tenant by the RFC BL tenant
	// axis. substrate:admin via the /v1/_* default the route table keeps — it
	// rewrites rows across every scope in one statement. dry_run defaults true,
	// so a bare POST reports rather than writes. Reachable from the Maintenance page
	// because the deployments most likely to be affected have no shell.
	mux.Handle("POST /v1/_memory/repair-tenant", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMemoryOrphanRepair))))
	s.sharedLimitRoutes(mux)
	// v0.8.22 substrate admin endpoints. Bearer-authed; accept the
	// same op-discriminated JSON body as the in-process tool +
	// dispatch through the Connector with operator-trust ctx.
	// Mirrors the MCP `agentdef` / `skilldef` meta-tool dispatch —
	// same connector path, different wire surface.
	mux.Handle("POST /v1/_agentdef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateAgentDef))))
	mux.Handle("POST /v1/_skilldef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateSkillDef))))
	// RFC AP Phase 2 TeamDef substrate. Bearer-authed; tenant-confined
	// (ScopeTenant in the route table) — the tool stamps the caller's
	// authoritative tenant + opaque-404s cross-tenant reads. Same dispatch shape
	// as the other substrate admin endpoints.
	mux.Handle("POST /v1/_teamdef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateTeamDef))))
	// HookDef substrate — reusable hook definitions. Tenant-confined like
	// AgentDef (its row in the route table).
	mux.Handle("POST /v1/_hookdef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateHookDef))))
	// v0.9.x dynamic MCP server registration. Bearer-authed; operator-
	// admin-only (no per-agent surface). Same dispatch shape as the
	// other two substrate admin endpoints.
	mux.Handle("POST /v1/_mcpserverdef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateMCPServerDef))))
	// RFC AH Phase 2a dynamic-volume substrate. Bearer-authed; tenant-
	// confined (ScopeTenant in the route table) — the tool stamps
	// the caller's authoritative tenant + opaque-404s cross-tenant reads.
	mux.Handle("POST /v1/_volumedef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateVolumeDef))))
	// RFC AL Path VFS + RFC AK Document — the two scope-aware primitives lifted
	// to the wire (Plan 3 / RFC AK Phase 2). Bearer-authed; tenant-confined
	// (ScopeTenant in the route table) — the tools resolve scope from
	// the operator-trust ctx + stamp the caller's authoritative tenant, never
	// the wire. Same dispatch shape as the other substrate admin endpoints.
	mux.Handle("POST /v1/_path", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstratePath))))
	mux.Handle("POST /v1/_document", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateDocument))))
	s.documentFileRoutes(mux)
	// RFC BE History tool — browse/search/annotate past chats. Tenant-confined
	// (ScopeTenant in the route table); the tool's own scope fold +
	// admin-gated `global` keep a tenant operator inside its own tenant.
	mux.Handle("POST /v1/_history", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateHistory))))
	mux.Handle("POST /v1/_evaluation", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateEvaluation))))
	// RFC AR secure credential store (the Web UI tenant credentials page's
	// ingress). Bearer-authed; tenant-confined (ScopeTenant via
	// the route table) — the tool derives scope_id from the operator-trust
	// ctx (the caller's authoritative tenant/subject), NEVER the wire. Uses the
	// USER-aware ctx so a scope:"user" op keys on the principal's own subject, the
	// same user-scope id an agent run for this principal uses. Same dispatch shape
	// as the Path/Document endpoints.
	mux.Handle("POST /v1/_credentialdef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateCredentialDef))))
	// RFC EP P1b — the Crypto tool's operations outside a run. substrate:tenant,
	// closed to members; keys and tenant come from the principal (s.Crypto).
	mux.Handle("POST /v1/_crypto", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateCrypto))))
	// RFC GY P4a — Calc outside a run (any token off the run plane; s.Calc).
	mux.Handle("POST /v1/_calc", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleCalc))))
	// RFC AH Phase 4 (Web UI) — two ADDITIVE read-only views of the volume
	// universe. Tenant-confined (ScopeTenant in the route table):
	// statics are shown to all (the shared bind floor), dynamic + ephemeral
	// rows are filtered to the caller's authoritative tenant. No new runtime
	// primitive — CRUD stays on POST /v1/_volumedef.
	mux.Handle("GET /v1/_volumes", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListVolumes))))
	mux.Handle("GET /v1/_volumes/ephemeral", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListEphemeralVolumes))))
	// v1.x scheduled-runs substrate. Same operator-admin-only dispatch
	// shape; the tool is reachable only via this endpoint + the MCP
	// meta-tool + the future gRPC RPC (no per-agent dispatcher slot).
	mux.Handle("POST /v1/_scheduledef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateScheduleDef))))
	// v1.x RFC G A2A substrate. Same operator-admin-only dispatch shape
	// as the other substrate admin endpoints; the tools are reachable
	// only via these endpoints + the MCP meta-tools + the gRPC RPCs (no
	// per-agent dispatcher slot).
	mux.Handle("POST /v1/_a2aservercarddef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateA2AServerCardDef))))
	mux.Handle("POST /v1/_a2aagentdef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateA2AAgentDef))))
	// v1.x RFC H Input Webhooks substrate. Same operator-admin-only
	// dispatch shape as the other substrate admin endpoints.
	mux.Handle("POST /v1/_webhookdef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateWebhookDef))))
	// RFC I MR-3a MemoryBackendDef substrate. Same operator-admin-only
	// dispatch shape as the other substrate admin endpoints.
	mux.Handle("POST /v1/_memorybackenddef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateMemoryBackendDef))))
	// RFC CE DocumentSourceDef substrate. Same operator-admin-only dispatch
	// shape as the other substrate admin endpoints.
	mux.Handle("POST /v1/_documentsourcedef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateDocumentSourceDef))))
	// RFC FL P0b — runtime-registered app clients (ClientDef): an admin for
	// any tenant, a tenant operator for its own (the handler confines it).
	mux.Handle("POST /v1/_clientdef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateClientDef))))
	mux.Handle("GET /v1/_clientdef/names", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListClientDefNames))))
	// RFC L OSS multi-tenant authorization — OperatorTokenDef admin.
	mux.Handle("POST /v1/_operatortokendef", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSubstrateOperatorTokenDef))))
	// Whoami — the Web UI's role source (any authenticated principal).
	mux.Handle("GET /v1/_me", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleWhoami))))
	// v0.11.0 LLM Gateway — direct provider routing without the agent
	// loop. Bearer-authed admin scope. Both stream:true (SSE) and
	// stream:false (single-shot JSON) selected by the request body.
	// See internal/api/http/llm_gateway.go for the dispatch shape.
	mux.Handle("POST /v1/_llm/chat", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleLLMChat))))
	// v0.11.3 OpenAI Chat Completions compatibility shim. Same
	// bearer-authed admin scope as /v1/_llm/chat; translates the
	// OpenAI wire shape onto loomcycle's native llmChatRequest and
	// shares the prepareGatewayDispatch path (security policy,
	// per-user quota, audit logging all in one place). The path lacks
	// the underscore prefix because OpenAI SDKs hardcode
	// /v1/chat/completions — the whole point is consumers change
	// only the base URL.
	mux.Handle("POST /v1/chat/completions", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleOpenAICompatChat))))
	// v0.11.4 OpenAI Embeddings compatibility shim. Same bearer-
	// authed admin scope as /v1/chat/completions; thin translator
	// over the single configured providers.Embedder (the same
	// instance Memory tool uses internally for embed:true). No
	// resolver path, no streaming — embeddings are synchronous and
	// loomcycle has one configured embedder per instance per the
	// v0.9.0 RFC. See internal/api/http/embeddings_compat.go.
	mux.Handle("POST /v1/embeddings", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleEmbeddings))))
	// v0.9.x Introspection — bearer-authed read-only enumeration of
	// declared names per substrate. The companion to the op-dispatched
	// substrate write endpoints; drives the Web UI's /ui/library tab.
	mux.Handle("GET /v1/_agentdef/names", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListAgentDefNames))))
	// Which per-run overrides a run of one agent may set (RFC EO §5.5). Four
	// segments to names' three, so the two never match the same path — not
	// even for an agent called "names".
	mux.Handle("GET /v1/_agentdef/{name}/overridable", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAgentOverridable))))
	mux.Handle("GET /v1/_skilldef/names", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListSkillDefNames))))
	mux.Handle("GET /v1/_teamdef/names", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListTeamDefNames))))
	// A team's own channels, for the person who runs the team: its channels
	// with their counts, and a peek that moves no cursor. Read-only.
	mux.Handle("GET /v1/_teamdef/{team}/channels", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleTeamChannels))))
	mux.Handle("GET /v1/_teamdef/{team}/channels/{name}/peek", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleTeamChannelPeek))))
	// The operator's half of a hold on a team's own channel.
	mux.Handle("POST /v1/_teamdef/{team}/channels/{name}/release", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleTeamChannelRelease))))
	mux.Handle("GET /v1/_hookdef/names", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListHookDefNames))))
	mux.Handle("GET /v1/_mcpserverdef/names", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListMCPServerDefNames))))
	mux.Handle("GET /v1/_scheduledef/names", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListScheduleDefNames))))
	mux.Handle("GET /v1/_a2aservercarddef/names", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListA2AServerCardDefNames))))
	mux.Handle("GET /v1/_a2aagentdef/names", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListA2AAgentDefNames))))
	mux.Handle("GET /v1/_webhookdef/names", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListWebhookDefNames))))
	mux.Handle("GET /v1/_memorybackenddef/names", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListMemoryBackendDefNames))))
	mux.Handle("GET /v1/_documentsourcedef/names", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListDocumentSourceDefNames))))
	mux.Handle("GET /v1/_operatortokendef/names", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListOperatorTokenDefNames))))
	// RFC AQ — read-only embedded preset/bundle + env-template introspection
	// (the `loomcycle presets` / `env-template` CLI, web-reachable for the
	// Presets page). Admin-gated via the route table.
	mux.Handle("GET /v1/_presets", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListPresets))))
	mux.Handle("GET /v1/_presets/{name}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleShowPreset))))
	mux.Handle("GET /v1/_env_template", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleEnvTemplate))))
	// v0.9.x Library v2 — unified enumeration that merges static cfg
	// + substrate views into one envelope per entry. The names/* sister
	// endpoints above stay as-is for backwards compat with external
	// adapter consumers; these new endpoints back the /ui/library v2
	// tab which shows STATIC + DYNAMIC entries with source chips.
	mux.Handle("GET /v1/_library/agents", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListLibraryAgents))))
	mux.Handle("GET /v1/_library/skills", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListLibrarySkills))))
	mux.Handle("GET /v1/_library/mcp-servers", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListLibraryMcpServers))))
	// v1.x RFC E /ui/schedules — list (merged static + substrate),
	// per-def runtime state view, + admin mutations (run-now / pause
	// / resume). The ScheduleDef CRUD itself lives on the existing
	// POST /v1/_scheduledef endpoint; this surface just exposes the
	// list + state queries the UI needs.
	mux.Handle("GET /v1/_schedules/list-all", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListSchedules))))
	mux.Handle("GET /v1/_schedules/{def_id}/state", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleGetScheduleState))))
	mux.Handle("POST /v1/_schedules/{def_id}/run-now", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleScheduleRunNow))))
	mux.Handle("POST /v1/_schedules/{def_id}/pause", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSchedulePause))))
	mux.Handle("POST /v1/_schedules/{def_id}/resume", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleScheduleResume))))
	// v0.9.x Introspection — channels an agent has cursored on
	// (scope=agent, scope_id={agent_name}). Drives the Web UI's
	// per-agent "channels this agent is subscribed to" sub-tab.
	mux.Handle("GET /v1/agents/{agent_name}/channels", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAgentChannels))))
	// v0.8.15.3 HTTP MCP transport — Streamable HTTP endpoint that
	// dispatches the same 20 MCP tools as the stdio MCP server.
	// POST is the JSON-RPC frame transport; DELETE terminates a
	// session by Mcp-Session-Id. Returns 503 when no HTTP MCP
	// handler is wired (operator didn't construct one in main.go).
	// A decision model asked with no run behind it, and the models it may name.
	mux.Handle("POST /v1/_decide", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDecide))))
	mux.Handle("GET /v1/_decide/models", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDecideModels))))
	// RFC FK P3: read-aloud and transcription outside a run, on the operator's
	// speech engines, and what a client needs to draw the controls.
	mux.Handle("POST /v1/audio/speech", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAudioSpeech))))
	mux.Handle("POST /v1/audio/transcriptions", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAudioTranscriptions))))
	mux.Handle("GET /v1/_speech", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSpeechInfo))))
	mux.Handle("POST /v1/_mcp", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMCPHTTP))))
	mux.Handle("DELETE /v1/_mcp", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMCPHTTP))))
	// v0.8.0 Memory admin — read-only browsing of stored Memory rows.
	// Drives the Web UI's Memory page. Bearer-authed; same admin
	// posture as /v1/_users / /v1/_resolver.
	mux.Handle("GET /v1/_memory/scopes", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListMemoryScopes))))
	mux.Handle("GET /v1/_memory/scopes/{scope}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListMemoryScopeIDs))))
	mux.Handle("GET /v1/_memory/scopes/{scope}/{scope_id}/keys", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListMemoryEntries))))
	// {key...} catches multi-segment keys — Memory keys frequently use
	// `/`-prefixed paths (e.g. `events/2026-05-09T10:00`) and a
	// single-segment {key} would 404 on those.
	mux.Handle("GET /v1/_memory/scopes/{scope}/{scope_id}/keys/{key...}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleGetMemoryEntry))))
	// v0.11.5: idempotent memory-entry upsert + delete. Mirrors the
	// in-band Memory tool's set/delete ops at the wire boundary for
	// n8n integration-test fixtures + Web UI CRUD. {key...} uses the
	// multi-segment wildcard because key strings can contain slashes
	// (e.g. "company/policy/v1") same as the GET path above.
	mux.Handle("PUT /v1/_memory/scopes/{scope}/{scope_id}/keys/{key...}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handlePutMemoryEntry))))
	mux.Handle("DELETE /v1/_memory/scopes/{scope}/{scope_id}/keys/{key...}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDeleteMemoryEntry))))
	mux.Handle("POST /v1/_memory/scopes/{scope}/{scope_id}/restore/{key...}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRestoreMemoryEntry))))
	// v0.9.0 Vector Memory admin — per-scope embedding stats +
	// operator-driven re-embedding for model migrations. Bearer-
	// authed; refuse with 503 when the backend has no vector
	// support OR no embedder is configured.
	mux.Handle("GET /v1/_memory/embed_stats", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMemoryEmbedStats))))
	mux.Handle("POST /v1/_memory/reembed", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMemoryReembed))))
	// RFC BV phase 1 — off-run unified semantic search over a scope's k/v entries
	// AND document-chunk bodies. Admin-only via the /v1/_* catch-all (a later
	// phase re-gates the /v1/_memory/* family to the tenant axis).
	mux.Handle("POST /v1/_memory/search", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMemorySearch))))
	// RFC CD Part C — the memory/document change-data-capture SSE feed
	// (substrate:tenant, member-carved-out; only populated when
	// LOOMCYCLE_MEMORY_CHANGES_ENABLED).
	mux.Handle("GET /v1/_memory/changes", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMemoryChanges))))
	mux.Handle("GET /v1/_document/changes", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDocumentChanges))))
	// RFC FV — the reader's document feed: member-accessible, gated and scoped
	// like POST /v1/_document, only changes to documents the caller can list.
	mux.Handle("GET /v1/_document/feed", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDocumentFeed))))
	mux.Handle("POST /v1/_memory/backfill_embeddings", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMemoryBackfillEmbeddings))))
	mux.Handle("POST /v1/_memory/backfill_traces", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMemoryBackfillTraces))))
	// RFC BU phase 4b — generate vision descriptions for image chunks that have
	// none, then re-embed so they become searchable. Left on the /v1/_* catch-all
	// (substrate:admin) DELIBERATELY, like backfill_embeddings above: both spend the
	// operator's model budget per row, so triggering one is an operator decision even
	// though the data belongs to a tenant.
	// Purge the embeddings of rows that carry no indexable text (markdown scaffolding
	// embedded before the write path rejected it). Admin, like its sibling sweeps —
	// and unlike them it DELETES, so its dry_run default is load-bearing.
	mux.Handle("POST /v1/_memory/purge_stale_embeddings", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMemoryPurgeStaleEmbeddings))))
	mux.Handle("POST /v1/_memory/collapse_facts", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMemoryCollapseFacts))))
	mux.Handle("POST /v1/_memory/home_facts", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleMemoryHomeFacts))))
	mux.Handle("POST /v1/_document/describe_images", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDescribeImages))))
	mux.Handle("POST /v1/_document/reindex", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDocumentReindex))))
	// RFC FQ P2: run the document projection pass over one scope now. Operator-admin
	// like the re-index (the /v1/_* catch-all): it rewrites a tenant's map.
	mux.Handle("POST /v1/_document/project", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDocumentProject))))
	mux.Handle("POST /v1/_document/derive_units", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDeriveUnits))))
	// v0.8.17 Snapshot capture (PR 2). Bearer-authed; same posture
	// as /v1/_resolver. The full runtime-state JSON envelope; see
	// internal/snapshot/snapshot.go for the wire shape.
	mux.Handle("POST /v1/_snapshots", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleCreateSnapshot))))
	mux.Handle("GET /v1/_snapshots", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListSnapshots))))
	mux.Handle("GET /v1/_snapshots/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleGetSnapshot))))
	mux.Handle("DELETE /v1/_snapshots/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDeleteSnapshot))))
	// v0.8.17 PR 3: restore + export. /restore consumes the
	// envelope (looked up by {id} or supplied inline); /export
	// returns the canonical JSON with a Content-Disposition header
	// for `curl -O`.
	mux.Handle("POST /v1/_snapshots/{id}/restore", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRestoreSnapshot))))
	mux.Handle("GET /v1/_snapshots/{id}/export", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleExportSnapshot))))
	// v0.8.17 PR 4: pause / resume / state. Each returns 503 until
	// main.go calls SetPauseManager. Operators drive the runtime-wide
	// quiesce + snapshot cycle via these three; the CLI subcommands
	// (loomcycle pause / resume / state) wrap them for ergonomics.
	mux.Handle("POST /v1/_pause", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handlePauseRuntime))))
	mux.Handle("POST /v1/_resume", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleResumeRuntime))))
	mux.Handle("GET /v1/_state", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRuntimeState))))
	// v0.8.16 Interruption tool. resolve is the human-side answer
	// submit; the two list endpoints drive the Web UI (run-scoped
	// audit + user-scoped inbox).
	mux.Handle("POST /v1/runs/{run_id}/interrupts/{interrupt_id}/resolve", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleResolveInterrupt))))
	mux.Handle("GET /v1/runs/{run_id}/interrupts", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListRunInterrupts))))
	mux.Handle("GET /v1/users/{user_id}/interrupts", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListUserInterrupts))))
	// PR 2 / interactive terminal: inject an operator "steering" instruction
	// into an in-flight run (appended to the live conversation mid-turn).
	mux.Handle("POST /v1/runs/{run_id}/input", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRunInput))))
	mux.Handle("POST /v1/runs/{run_id}/review", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRunReview))))
	// Change a run's settings WITHOUT sending it a turn. The retune also rides
	// /input, and stays there; this exists because `text` is required there, so
	// retuning a parked chat otherwise means writing a message nobody wanted to send.
	mux.Handle("POST /v1/runs/{run_id}/retune", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRetuneRun))))
	// Read back what a run holds. Its sibling above is the write; without this
	// the overrides were write-only — settable and never readable.
	mux.Handle("GET /v1/runs/{run_id}/config", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleGetRunConfig))))
	// RFC DI: the prompt the run's first model call received.
	mux.Handle("GET /v1/runs/{run_id}/prompt", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleGetRunPrompt))))
	// The assembled answer: every overridable field, the value this run will
	// actually use, and WHICH layer decided it. Its sibling above reports only
	// what the run itself overrode.
	mux.Handle("GET /v1/runs/{run_id}/effective-config", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleEffectiveConfig))))
	mux.Handle("GET /v1/runs/{run_id}/breakpoints", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleGetRunBreakpoints))))
	mux.Handle("PUT /v1/runs/{run_id}/breakpoints", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handlePutRunBreakpoints))))
	mux.Handle("POST /v1/runs/{run_id}/cancel", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleCancelTurn))))
	mux.Handle("POST /v1/runs/{run_id}/compact", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleCompactRun))))
	// Re-attach to a running (or finished) run's event stream — the operator
	// leaves the interactive /run terminal and returns to the same live run.
	mux.Handle("GET /v1/runs/{run_id}/stream", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRunStream))))
	// Read one run by its run id — GET /v1/agents/{agent_id}'s shape. The
	// agent route cannot address a team walk (`team:<name>`) nor tell one walk
	// of a team from another.
	mux.Handle("GET /v1/runs/{run_id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleGetRun))))
	// Team walks, newest first; their live changes; one walk's steps; and, by
	// GET /v1/runs?walk_id=, its runs.
	mux.Handle("GET /v1/walks/stream", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleStreamWalks))))
	mux.Handle("GET /v1/walks", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListWalks))))
	mux.Handle("GET /v1/walks/{walk_id}/steps", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleWalkSteps))))
	mux.Handle("GET /v1/runs", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListRuns))))
	// RFC DI D5: configured (created, not started) runs.
	mux.Handle("PATCH /v1/runs/{run_id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handlePatchConfiguredRun))))
	mux.Handle("DELETE /v1/runs/{run_id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDeleteConfiguredRun))))
	mux.Handle("POST /v1/runs/{run_id}/start", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleStartConfiguredRun))))
	// Delete one run tree: a run (or every run of a session) with its
	// descendants and what is stored about them. Distinct from the draft
	// discard above, which is DELETE on the run itself.
	mux.Handle("DELETE /v1/runs/{run_id}/tree", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDeleteRunTree))))
	mux.Handle("DELETE /v1/sessions/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDeleteSession))))
	// RFC BC: the client-tool host WebSocket. auth runs on the initial GET before
	// the upgrade (authMiddleware wraps a plain handler), so the principal is on
	// ctx by the time handleClientTools upgrades.
	mux.Handle("GET /v1/client-tools", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleClientTools))))
	// RFC GJ: a one-time ticket for that socket, for a browser client that
	// cannot send its credential on the upgrade (strict mode reads no bearer
	// subprotocol). Gated exactly as the socket is.
	mux.Handle("POST /v1/client-tools/ticket", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleClientToolsTicket))))
	// v0.7.3 Web UI — embedded React SPA. The shell and its assets are
	// public; the SPA pulls protected data from /v1/*, which goes through
	// authMiddleware. Standard SPA-on-API split.
	uiHandler := webui.Handler("/ui", s.loginConfig, webui.WithBundle(s.uiBundle))
	mux.Handle("GET /ui", recoveryMiddleware(uiHandler))
	mux.Handle("GET /ui/", recoveryMiddleware(uiHandler))
	// POST /ui/session — the token gate's login (RFC FA): validates the
	// Authorization bearer and starts a Web UI session. Unauthenticated (it
	// ESTABLISHES the session); the handler enforces the same-origin
	// login-CSRF guard.
	mux.Handle("POST /ui/session", s.anonymousPost(s.handleUILogin))
	// POST /v1/_auth/logout — ends the session server-side. Outside
	// authMiddleware so an expired session can still log out; the handler's
	// CSRF check (custom header + same origin) keeps other sites from it.
	mux.Handle("POST /v1/_auth/logout", s.anonymousPost(s.handleAuthLogout))
	// RFC FA P5 — device login (RFC 8628). The CLI's two posts are
	// unauthenticated (the person's approval is the credential) and
	// throttled per source; info/approve need a Web UI session, through
	// authMiddleware (whose CSRF check covers the cookie-authenticated write).
	mux.Handle("POST /v1/_auth/device", s.anonymousPost(s.handleDeviceAuthorize))
	mux.Handle("POST /v1/_auth/device/token", s.signIn(s.handleDeviceToken))
	mux.Handle("POST /v1/_auth/device/info", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDeviceInfo))))
	mux.Handle("POST /v1/_auth/device/approve", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDeviceApprove))))
	// RFC FA P5 — per-tenant gate policies (admin; ScopeAdmin in scopeGate).
	mux.Handle("GET /v1/_auth/tenant-policies", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListTenantPolicies))))
	mux.Handle("PUT /v1/_auth/tenant-policies/{tenant}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handlePutTenantPolicy))))
	mux.Handle("DELETE /v1/_auth/tenant-policies/{tenant}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleDeleteTenantPolicy))))
	// RFC FA P5 — the presented bearer retires itself (`loomcycle logout`).
	mux.Handle("POST /v1/_auth/token/revoke", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleSelfRevokeToken))))
	// RFC FA P2 — the password gate's person-facing endpoints. The login,
	// invite and reset posts are unauthenticated (they ESTABLISH a session):
	// each takes its code in the body (never the URL), is same-origin with
	// the X-Loomcycle-UI header, and is throttled per source, code and
	// account. The self-service routes need a password-gate session, through
	// authMiddleware (whose CSRF check covers cookie-authenticated writes).
	mux.Handle("POST /v1/_auth/complete/{gate}", s.signIn(s.handleAuthComplete))
	// RFC FA P1: redirect logins (OIDC, and external gates with a
	// callback_url). Unauthenticated: the start is throttled per source and
	// the callback needs this browser's login cookie plus a single-use state
	// (authgate_oidc.go, authgate_external.go).
	mux.Handle("GET /v1/_auth/login/{gate}", recoveryMiddleware(http.HandlerFunc(s.handleRedirectLogin)))
	mux.Handle("GET /v1/_auth/complete/{gate}", s.signIn(s.handleRedirectComplete))
	// RFC FA P4 — external gates' non-browser routes, and P3's AWS IAM
	// machine login on assert. No bearer: the gate's own credential (a
	// signature under its pinned key, a signed GetCallerIdentity) is the
	// authentication.
	mux.Handle("POST /v1/_auth/assert", s.signIn(s.handleAuthAssert))
	mux.Handle("POST /v1/_auth/revoke", s.signIn(s.handleAuthRevoke))
	mux.Handle("POST /v1/_auth/sync", s.signIn(s.handleAuthSync))
	mux.Handle("GET /v1/_authgate", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAuthgateList))))
	mux.Handle("POST /v1/_auth/invite/info", s.signIn(s.handleInviteInfo))
	mux.Handle("POST /v1/_auth/invite", s.signIn(s.handleRedeemInvite))
	mux.Handle("POST /v1/_auth/reset/info", s.signIn(s.handleResetInfo))
	mux.Handle("POST /v1/_auth/reset", s.signIn(s.handleCompleteReset))
	mux.Handle("GET /v1/_auth/account", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAccountInfo))))
	mux.Handle("POST /v1/_auth/password", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleChangePassword))))
	mux.Handle("POST /v1/_auth/totp/begin", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleTOTPBegin))))
	mux.Handle("POST /v1/_auth/totp/confirm", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleTOTPConfirm))))
	mux.Handle("DELETE /v1/_auth/totp", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleTOTPRemove))))
	// RFC FA P6 passkeys (authgate_passkey.go). The sign-in start runs before
	// any principal exists (same-origin, throttled); the rest serve only the
	// person's own Web UI session.
	mux.Handle("POST /v1/_auth/passkey/{gate}/begin", s.anonymousPost(s.handlePasskeyLoginBegin))
	mux.Handle("GET /v1/_auth/passkeys", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleListPasskeys))))
	mux.Handle("POST /v1/_auth/passkeys/register/begin", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handlePasskeyRegisterBegin))))
	mux.Handle("POST /v1/_auth/passkeys/register/finish", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handlePasskeyRegisterFinish))))
	mux.Handle("PATCH /v1/_auth/passkeys/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRenamePasskey))))
	mux.Handle("DELETE /v1/_auth/passkeys/{id}", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleRemovePasskey))))
	// RFC FL — loomcycle as an OAuth 2.0 authorization server for its own apps.
	// No bearer on any of them: authorize signs the person in through the
	// login page and the session cookie; token and revoke are authenticated by
	// the code (with its PKCE verifier) or the refresh token itself; the
	// metadata is public. Each is throttled per client and source.
	mux.Handle("GET /v1/_oauth/authorize", recoveryMiddleware(http.HandlerFunc(s.handleOAuthAuthorize)))
	mux.Handle("POST /v1/_oauth/token", s.signIn(s.handleOAuthToken))
	mux.Handle("OPTIONS /v1/_oauth/token", recoveryMiddleware(http.HandlerFunc(s.handleOAuthPreflight)))
	mux.Handle("POST /v1/_oauth/revoke", s.signIn(s.handleOAuthRevoke))
	mux.Handle("OPTIONS /v1/_oauth/revoke", recoveryMiddleware(http.HandlerFunc(s.handleOAuthPreflight)))
	s.oauthPublicRoutes(mux)
	// OpenAPI contract (RFC CD Part A) — served UNAUTHENTICATED, like /ui:
	// the machine-readable contract is non-secret and must be discoverable
	// for codegen, while the data behind it still goes through authMiddleware.
	// recoveryMiddleware only, no authMiddleware.
	mux.Handle("GET /v1/openapi.yaml", recoveryMiddleware(http.HandlerFunc(s.handleOpenAPIYAML)))
	mux.Handle("GET /v1/openapi.json", recoveryMiddleware(http.HandlerFunc(s.handleOpenAPIJSON)))
	// /v1/docs — the self-contained Swagger UI console (also unauthenticated;
	// its "Try it out" calls carry a bearer the operator pastes in).
	mux.Handle("GET /v1/docs", recoveryMiddleware(http.HandlerFunc(s.handleOpenAPIDocs)))
	mux.Handle("GET /v1/docs/{file}", recoveryMiddleware(http.HandlerFunc(s.handleOpenAPIDocs)))
	// v1.x RFC G A2A — additive routes (well-known AgentCard + REST /
	// JSON-RPC binding mounts) registered by an external hook so the
	// A2A package stays decoupled from this one. The hook also receives
	// the recovery+auth middleware chain so it can gate its admin-only
	// surfaces (e.g. the extended card) with the same posture as /v1/_*.
	// Nil when the A2A surface is disabled (the default).
	if s.extraMux != nil {
		s.extraMux(mux, func(next http.Handler) http.Handler {
			return recoveryMiddleware(s.authMiddleware(next))
		})
	}
	// v1.x RFC H inbound-webhook receiver. Mounted WITHOUT the bearer
	// authMiddleware — the receiver does its own per-WebhookDef auth.
	// Wrapped in recoveryMiddleware only, so a panic in a handler still
	// becomes a 500 rather than tearing down the process. Nil when the
	// receiver is disabled (the default).
	if s.webhookMux != nil {
		s.webhookMux(&webhookMuxAdapter{mux: mux}, func(next http.Handler) http.Handler {
			return recoveryMiddleware(s.authMiddleware(next))
		})
	}
	return s.fileRoutes(s.sqlMemRoutes(s.exposureRoutes(s.inboxPutRoutes(s.ontologyPlanRoutes(s.modelConfigRoutes(s.tenantTelemetryRoutes(s.egressRouteDefRoutes(s.designSystemDefRoutes(s.fontDefRoutes(s.codeAuthorRoutes(mux)))))))))))
}

// MuxRegistrar is the minimal mux surface the webhook receiver's Mount
// needs. Declared here (not as a concrete *http.ServeMux) so the recovery
// wrapper can be interposed transparently.
type MuxRegistrar interface {
	Handle(pattern string, handler http.Handler)
}

// webhookMuxAdapter wraps each webhook handler in recoveryMiddleware
// (recovery only — no auth; the receiver authenticates per-WebhookDef).
type webhookMuxAdapter struct{ mux *http.ServeMux }

func (a *webhookMuxAdapter) Handle(pattern string, h http.Handler) {
	a.mux.Handle(pattern, recoveryMiddleware(h))
}

// SetWebhookMux installs the v1.x RFC H webhook-receiver mount hook,
// called at the end of Mux(). Nil-safe. The hook receives a MuxRegistrar
// that applies recovery middleware (for the unauthed receiver POST, which
// does its own per-WebhookDef auth) AND an admin-auth wrapper (recovery +
// bearer) for the WH-5b triage endpoints, which ARE operator-only.
func (s *Server) SetWebhookMux(fn func(reg MuxRegistrar, adminAuth func(http.Handler) http.Handler)) {
	s.webhookMux = fn
}

// SetExtraMux installs a hook called at the end of Mux() to register
// additional routes on the shared mux. The hook receives the mux and an
// admin-auth middleware wrapper (recovery + bearer authMiddleware) for
// gating admin-only routes. Used by the A2A server surface; nil-safe.
func (s *Server) SetExtraMux(fn func(mux *http.ServeMux, adminAuth func(http.Handler) http.Handler)) {
	s.extraMux = fn
}

// recoveryMiddleware turns a panicking handler into a 500. If headers have
// already been sent (the SSE path opens the stream before running anything
// that could panic), we can't write a status — we log and let the connection
// terminate.
func recoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				// A frame capability in the path is never logged (RFC HI §1).
				slog.Error("panic recovered in HTTP handler", "method", r.Method, "path", redactExposureFrame(r.URL.Path), "panic", rec)
				// Best-effort 500. If headers are already sent (SSE has
				// started writing) the WriteHeader call is a no-op and the
				// client sees the connection close, which is the cleanest
				// signal we can give at that point.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte(`{"error":"internal server error"}`))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// --- handlers ---

// healthzResponse mirrors the gRPC HealthResponse shape so adapters
// switching between the two transports decode the same JSON keys.
//
// uptime_seconds is computed at request time (not cached) so a long-
// running process surfaces its real uptime, not the moment New() ran.
//
// v0.8.21 also adds `metrics_enabled` so the Web UI's Activity
// Monitor can render its "metrics are off, set
// metrics.enabled: true" empty state without first probing
// /v1/_metrics and getting a 503. metricsSampler is constructed in
// main.go only when cfg.Env.MetricsEnabled is true, so its nil-ness
// is the single source of truth — no separate field on Server.
type healthzResponse struct {
	OK             bool   `json:"ok"`
	Version        string `json:"version,omitempty"`
	Commit         string `json:"commit,omitempty"`
	Built          string `json:"built,omitempty"`
	UptimeSeconds  int64  `json:"uptime_seconds,omitempty"`
	MetricsEnabled bool   `json:"metrics_enabled"`
	// v0.12.0 multi-replica cluster view. Populated only when
	// LOOMCYCLE_REPLICA_ID is set (SetCoord wires the backing
	// store). The omitempty rule keeps single-replica /healthz
	// responses byte-identical to v0.11.x.
	ReplicaID string          `json:"replica_id,omitempty"`
	Replicas  []coord.Replica `json:"replicas,omitempty"`
	// UIAPILevel is the API level the Web UI must be built for (webui.APILevel).
	// A deployer checks it before pointing LOOMCYCLE_WEBUI_DIR at a bundle.
	UIAPILevel int `json:"ui_api_level"`
	// UIBundle says which Web UI is served — the embedded one or a bundle from
	// LOOMCYCLE_WEBUI_DIR — and, after a refused bundle, the reason code.
	// Never a filesystem path: this route is unauthenticated.
	UIBundle webui.Status `json:"ui_bundle"`
	// Warnings are conditions an operator should fix (SQL Memory's missing
	// temp_file_limit grant on Postgres). Static text, never a secret or a
	// path: this route is unauthenticated. Absent when there are none.
	Warnings []string `json:"warnings,omitempty"`
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	// Compute uptime relative to startedAt. The fallback to time.Time{}
	// case is for *Server values constructed via struct literal in
	// tests — uptime would otherwise be ~negative-epoch.
	var uptime int64
	if !s.startedAt.IsZero() {
		uptime = int64(time.Since(s.startedAt).Seconds())
	}
	resp := healthzResponse{
		OK:             true,
		Version:        s.buildVersion,
		Commit:         s.buildCommit,
		Built:          s.buildTime,
		UptimeSeconds:  uptime,
		MetricsEnabled: s.metricsSampler != nil,
		UIAPILevel:     webui.APILevel,
		UIBundle:       s.uiStatus,
	}
	if s.sqlMem != nil {
		resp.Warnings = s.sqlMem.Warnings()
	}
	if resp.UIBundle.Source == "" {
		// SetWebUIBundle never called (tests, or a server built without the
		// boot path): the embedded UI is what Mux serves.
		resp.UIBundle.Source = webui.SourceEmbedded
	}
	// v0.12.0 cluster view. replica_id is the in-memory identity of
	// THIS replica and is always populated when coord is wired —
	// monitoring/LB systems that key off it must not see intermittent
	// identity loss when Postgres hiccups (review finding #4). Only
	// the replicas[] list depends on a successful ListReplicas; on
	// error we log + omit it but still return ok:true. Liveness probe
	// semantics trump cluster-view completeness.
	if s.replicaStore != nil {
		resp.ReplicaID = s.replicaID
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		replicas, err := s.replicaStore.ListReplicas(ctx)
		if err != nil {
			slog.Warn("healthz: list replicas failed", "err", err)
		} else {
			resp.Replicas = replicas
		}
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// systemChannelPublishRequest is the body shape for the v0.8.6
// admin endpoint. payload is required; deliver_at is optional
// (RFC3339; in-past treated as immediate, same as the Channel tool).
type systemChannelPublishRequest struct {
	Payload   json.RawMessage `json:"payload"`
	DeliverAt string          `json:"deliver_at,omitempty"`
}

// handleSystemChannelPublish accepts bearer-authed publishes to
// `_system/*` channels. Use cases per the system-channels RFC:
//
//   - External monitoring → push alerts via webhook
//   - Ops dashboards → operator-issued alarms
//   - Manual debugging (curl) → operator-triggered publishes
//
// The endpoint enforces:
//   - Channel name MUST start with `_system/` (prefix is the wire
//     contract; without this guard the admin endpoint would also
//     be a bypass for regular agent channels' ACLs).
//   - Channel MUST be declared in operator yaml (no auto-creation).
//   - Bearer auth via the existing middleware (already enforced
//     before this handler runs).
//
// published_by_user_id is the caller (externalPublisher): its subject,
// _admin for the legacy token, _operator in open mode.
// handleMCPHTTP routes POST/DELETE /v1/_mcp requests through the
// installed HTTP MCP transport handler. Returns 503 with a JSON-RPC
// error envelope when no handler is wired — distinct from the
// transport-level "session not found or expired" 404 which only
// happens once the handler is dispatching real requests.
//
// All the protocol logic (session management, SSE vs JSON, frame
// dispatch through (*lcmcp.Server).handleFrame) lives in
// internal/api/mcp/http_transport.go. This function is a thin guard
// + delegate so internal/api/http stays free of MCP-internal types.
func (s *Server) handleMCPHTTP(w http.ResponseWriter, r *http.Request) {
	if s.mcpHTTPHandler == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":0,"error":{"code":-32603,"message":"HTTP MCP transport not enabled"}}`))
		return
	}
	s.mcpHTTPHandler.ServeHTTP(w, r)
}

func (s *Server) handleSystemChannelPublish(w http.ResponseWriter, r *http.Request) {
	if s.systemPublisher == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "system_publisher_unwired", "system publisher not wired (operator misconfiguration)")
		return
	}

	name := r.PathValue("name")
	if name == "" {
		writeJSONError(w, http.StatusBadRequest, "missing_name", "missing channel name")
		return
	}
	// Validate `_system/` prefix — the admin endpoint is only for
	// system channels (operator-authored, bearer-authed). Agent
	// channels are published via the Channel tool, not here.
	if !strings.HasPrefix(name, "_system/") || strings.Contains(name, "..") {
		writeJSONError(w, http.StatusForbidden, "non_system_channel", fmt.Sprintf("admin publish is only valid for `_system/*` channels; got %q", name))
		return
	}
	fullName := name

	def, ok := s.cfg().Channels[fullName]
	if !ok {
		writeJSONError(w, http.StatusNotFound, "channel_not_declared", fmt.Sprintf("channel %q not declared in operator yaml", fullName))
		return
	}

	var body systemChannelPublishRequest
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_body", fmt.Sprintf("invalid request body: %s", err))
		return
	}
	// `len(body.Payload) == 0` catches the missing-key case, but a
	// caller sending `{"payload": null}` produces a 4-byte literal
	// `[]byte("null")` — len > 0, json.Valid returns true — which
	// would silently store a null payload. Explicitly reject the
	// JSON-null literal so the contract "payload required" holds.
	if len(body.Payload) == 0 || string(body.Payload) == "null" {
		writeJSONError(w, http.StatusBadRequest, "missing_payload", "missing required field: payload")
		return
	}
	if !json.Valid(body.Payload) {
		writeJSONError(w, http.StatusBadRequest, "invalid_payload", "payload is not valid JSON")
		return
	}
	if frameCap := builtin.ChannelMaxValueBytes; len(body.Payload) > frameCap {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", fmt.Sprintf("payload (%d bytes) exceeds max %d", len(body.Payload), frameCap))
		return
	}

	var deliverAt time.Time
	if body.DeliverAt != "" {
		parsed, err := time.Parse(time.RFC3339, body.DeliverAt)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_deliver_at", fmt.Sprintf("invalid deliver_at %q: %s", body.DeliverAt, err))
			return
		}
		deliverAt = parsed
	}

	// Resolve scope_id from the channel's declared scope. System
	// channels typically use scope=global (one shared cursor) but
	// scope=user is valid for per-user system notifications. agent
	// scope is rejected — agents aren't the audience for system
	// channels and the scope wouldn't be meaningfully resolvable
	// from an admin context anyway.
	var scope store.MemoryScope
	var scopeID string
	switch def.Scope {
	case "global":
		scope, scopeID = store.MemoryScopeGlobal, ""
	case "user":
		writeJSONError(w, http.StatusNotImplemented, "scope_user_unsupported", "scope=user system channel admin publish is not yet supported (use the agent-tool publish path or scope=global)")
		return
	case "agent":
		writeJSONError(w, http.StatusBadRequest, "scope_agent_invalid", "scope=agent is not valid for system channels (use global or user)")
		return
	default:
		writeJSONError(w, http.StatusInternalServerError, "scope_unknown", fmt.Sprintf("channel %q has unknown scope %q", fullName, def.Scope))
		return
	}

	// Recorded under the caller who published (H-N2).
	publishedBy := externalPublisher(r.Context())

	// RFC N: the owning tenant is derived from the authenticated principal,
	// never from the request body.
	tenantID := s.channelWriterTenant(r.Context(), scope, fullName)
	msg, err := s.systemPublisher.Publish(r.Context(), fullName, tenantID, scope, scopeID,
		body.Payload, deliverAt, publishedBy, def.MaxMessages, def.DefaultTTL)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "publish_failed", fmt.Sprintf("publish failed: %s", err))
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	resp := map[string]any{
		"msg_id":     msg.ID,
		"channel":    fullName,
		"created_at": msg.PublishedAt.UTC().Format(time.RFC3339Nano),
	}
	if !msg.VisibleAt.IsZero() && !msg.VisibleAt.Equal(msg.PublishedAt) {
		resp["visible_at"] = msg.VisibleAt.UTC().Format(time.RFC3339Nano)
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// runRequest is the JSON body shape for POST /v1/runs.
type runRequest struct {
	// Retention: "none" makes this a no-trace run — its content is delivered
	// on this connection and stored nowhere. "default" or absent leaves it to
	// the agent and the caller's token. See no_trace.go.
	Retention string `json:"retention,omitempty"`

	Agent string `json:"agent"`
	// Start false creates the run as a configured DRAFT (RFC DI D5) instead of
	// starting it: validated now, admitted and run by POST
	// /v1/runs/{run_id}/start. Absent or true starts it, as always.
	Start *bool `json:"start,omitempty"`
	// Segments is the explicit, typed input form (role + content blocks).
	Segments []loop.PromptSegment `json:"segments"`
	// Prompt is convenience sugar (F47): a bare top-level user prompt. When
	// set and Segments is empty, it expands to a single trusted-text user
	// segment. Segments wins when both are present. It exists because callers
	// naturally send {"prompt":"..."}; without the field Go silently dropped
	// it, leaving an empty messages array (Anthropic 400; DeepSeek silent).
	Prompt string   `json:"prompt,omitempty"`
	Tools  []string `json:"tools,omitempty"`
	// AllowedHosts narrows the HTTP/WebFetch/WebSearch host allowlist
	// for THIS run only. nil/omitted = no narrowing (operator's static
	// list applies). Empty array `[]` = deny all (every network call
	// refuses). Non-empty = intersection with the operator list (caller
	// can shrink, never widen). The pointer-to-slice shape lets us
	// distinguish nil from empty in JSON.
	AllowedHosts *[]string `json:"allowed_hosts,omitempty"`
	// WebSearchFilter selects what happens to Brave search results
	// whose URL host isn't in the intersected AllowedHosts list:
	//   - "drop" (default when AllowedHosts is non-nil) omits non-
	//     matching results entirely; the model only sees URLs it can
	//     follow up on with WebFetch.
	//   - "keep" returns Brave's full result set; the caller filters
	//     downstream. Useful when the caller wants visibility into
	//     what Brave found before narrowing.
	// Ignored when AllowedHosts is nil.
	WebSearchFilter string `json:"web_search_filter,omitempty"`
	// SessionID is optional. When set, the run CONTINUES that session, as
	// POST /v1/sessions/{id}/messages does: its transcript is replayed, and the
	// run is the session's agent's (a request naming another agent is
	// refused) under the session's identity. When empty, a fresh session is
	// created. The session ID is announced as the first SSE event so the
	// caller can address subsequent calls to it.
	SessionID string `json:"session_id,omitempty"`
	TenantID  string `json:"tenant_id,omitempty"`
	// UserID binds the run to a user (v0.4+). Optional. Charset:
	// [A-Za-z0-9_-]{1,128}. Empty leaves the run unbound (legacy v0.3
	// behaviour). Sub-agent runs spawned from this run inherit it.
	UserID string `json:"user_id,omitempty"`
	// AgentID is a caller-supplied tracking handle (v0.4+). Optional;
	// when omitted, loomcycle generates one and announces it in the
	// `event: agent` SSE frame. Charset: [A-Za-z0-9_-]{1,128}. Distinct
	// from SessionID — agent_id addresses a single run for status/cancel,
	// session_id addresses the conversation thread for transcript
	// continuation.
	AgentID string `json:"agent_id,omitempty"`
	// UserTier names the user-facing-tier policy the resolver should
	// overlay for this run (v0.8.2+). When set, MUST exist in
	// the tenant's user tiers (unknown → 400). When omitted, the resolver
	// uses its "default" user tier if there is one, otherwise falls through to the v0.7-era library + per-
	// agent overrides. See docs/PLAN.md → v0.8.2 for the full
	// resolver overlay precedence chain.
	UserTier string `json:"user_tier,omitempty"`
	// UserBearer is the v0.8.x per-run MCP bearer token. Substituted
	// into MCP HTTP header values containing ${run.user_bearer} at
	// outbound request-build time. Charset:
	// [A-Za-z0-9._\-+/=]{16,512} when present → 400 otherwise. Empty
	// is backwards compat (static-bearer setups unaffected). Sub-
	// agents inherit identically. Never persisted; never logged in
	// full.
	UserBearer string `json:"user_bearer,omitempty"`
	// UserCredentials is the v1.x RFC F named-credentials map —
	// per-tool/per-MCP-server bearers keyed by operator-chosen name.
	// Substituted into MCP HTTP header values containing
	// ${run.credentials.<name>} at outbound request-build time.
	// Keys validated as [a-zA-Z0-9_-]{1,64}; values arbitrary
	// strings; empty map is valid (no per-tool auth needed).
	// Empty + UserBearer set → at WithRunIdentity time the default
	// key is auto-populated from UserBearer for back-compat with
	// v0.8.x single-bearer flows. Never persisted; never logged.
	// See `Context.help per-run-credentials` for the operator-facing
	// reference; rfcs/per-run-credentials.md for the design lock.
	UserCredentials map[string]string `json:"user_credentials,omitempty"`
	// ParentContext is opaque caller-tracking lineage (v0.12.x). The
	// runtime carries it verbatim, inherits it onto every sub-agent the
	// Agent tool spawns, persists it on each run row, and echoes it on
	// the per-agent report surfaces (agents stream, agent status, SSE
	// "agent" frame) — so an external consumer can attribute a child
	// sub-agent's usage back to the user-initiated request. Field
	// lengths bounded at wire entry; an all-empty struct is treated as
	// absent. Not a secret (safe to persist/log/emit). Omitted = no
	// tracking context (back-compat).
	ParentContext *store.ParentContext `json:"parent_context,omitempty"`
	// IdempotencyKey makes starting this run safe to retry
	// ([A-Za-z0-9:._-]{1,200}). A second request with the same key, from the
	// same tenant and user, starts nothing: the response is the existing
	// run's stream, its `agent` frame marked "deduplicated": true. A fresh
	// run that starts at once only — not with session_id, not with
	// start:false.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	// MaxWallSeconds bounds how long the run may LIVE, in seconds (0 = no
	// bound; at most 30 days). Past it the run is cancelled, with what it
	// started, and ends cancelled with stop_reason "wall_limit". Waits count,
	// an interactive run's time parked for input included; time the runtime
	// is paused does not. For any agent, model-driven or code-js.
	MaxWallSeconds int `json:"max_wall_seconds,omitempty"`

	// Admission (RFC EI P3): "wait" (the default) queues a run that cannot
	// start at once — status queued, a `queued` event on the stream — until a
	// run slot frees; "reject" answers 429 instead, as before runs could queue.
	Admission string `json:"admission,omitempty"`
	// Metadata is the optional NON-SECRET structured blob passed to the
	// agent (repo name, review policy, preferred skills, …) — symmetric with
	// the WebHook/Schedule trigger paths. A first-party /v1/runs caller is
	// bearer-authed, so this is TRUSTED: delivered to a code-js agent as
	// input.metadata, and to an LLM agent as a trusted-text prompt segment.
	// Not a secret (safe to log); credentials use user_credentials. Per-call,
	// not session state — a continuation must re-send it (see RunInput.Metadata).
	Metadata map[string]any `json:"metadata,omitempty"`
	// RunTimeoutSeconds is an optional ad-hoc per-run wall-clock budget for a
	// code-js agent, overriding the agent's run_timeout_seconds and the global
	// providers.code-js.options.run_timeout_seconds (precedence: per-run >
	// per-agent > global). 0 = inherit. Ignored by LLM agents.
	RunTimeoutSeconds int `json:"run_timeout_seconds,omitempty"`
	// Interactive starts a PERSISTENT run that parks for operator steering at
	// end_turn instead of terminating (interactive terminal). Drive it via
	// POST /v1/runs/{run_id}/input; pair with an unbounded_iterations agent
	// for a true always-on terminal. Cancel ends it.
	Interactive bool `json:"interactive,omitempty"`
	// WakeOnChildEnd (RFC IA): while the interactive run is parked for its
	// operator, a background child it started with notify that ends starts a
	// turn of its own, with the children note as its first event. Ignored on
	// a run that is not interactive.
	WakeOnChildEnd bool `json:"wake_on_child_end,omitempty"`
	// Review holds the run for an operator's verdict when its model finishes,
	// instead of completing: approve, or reject with feedback it revises from,
	// via POST /v1/runs/{run_id}/review.
	Review bool `json:"review,omitempty"`
	// ReviewTTLSeconds ends a held answer that gets no verdict within this many
	// seconds as rejected ("review_expired"). Each hold gets the full window.
	// 0 = no deadline: a hold waits for a person.
	ReviewTTLSeconds int `json:"review_ttl_seconds,omitempty"`
	// Hooks / ToolHooks are hooks this run adds to its agent's own: run events
	// and all-tool events, and each tool's pre / post hooks. Entries are HookDef
	// names or inline webhooks. Added only — never removing one the agent carries.
	Hooks     hooks.EventHooks `json:"hooks,omitempty"`
	ToolHooks hooks.ToolHooks  `json:"tool_hooks,omitempty"`

	// Sampling is an optional per-RUN LLM sampling override (temperature,
	// top_p, …) — merged PER FIELD over the agent's own sampling (this wins;
	// unset fields inherit the agent's). nil = inherit the agent's entirely.
	Sampling *config.Sampling `json:"sampling,omitempty"`

	// ToolChoice is an optional per-RUN tool_choice (RFC DI): whether and which
	// tool the model must call, and for how many calls. REPLACES the agent's
	// whole (its fields constrain each other). Validated at intake.
	ToolChoice *config.ToolChoice `json:"tool_choice,omitempty"`

	// OutputFormat is an optional per-RUN answer schema (RFC DI), REPLACING the
	// agent's whole. Validated at intake.
	OutputFormat *config.OutputFormat `json:"output_format,omitempty"`

	// Routing is an optional per-RUN `routing:` block: how the agent's tier
	// candidates are walked when this run starts (queue_aware,
	// switch_after_ms). REPLACES the agent's whole — `{}` turns queue-aware
	// routing off for this run. It chooses only among the candidates the
	// definition declares, so it reaches nothing new; queue_aware on an agent,
	// or a run, pinned to a provider or model is refused.
	Routing *config.AgentRouting `json:"routing,omitempty"`

	// Compaction is an optional per-RUN context-compaction override — merged PER
	// FIELD over the agent's own compaction block (this wins; unset fields
	// inherit). nil = inherit the agent's entirely.
	Compaction *config.Compaction `json:"compaction,omitempty"`

	// Context is an optional per-RUN layered-context / retention override (RFC CR)
	// — merged PER FIELD over the agent's own `context:` block (this wins; unset
	// fields inherit). nil = inherit the agent's entirely.
	Context *config.Context `json:"context,omitempty"`

	// MaxContextTokens is an optional per-RUN context-WINDOW override (RFC CJ) —
	// wins over the agent's own max_context_tokens when > 0, else inherits it
	// (and 0 there falls through to the provider/driver default). Distinct from
	// max_tokens (the output cap). Primarily for local (Ollama) inference.
	MaxContextTokens int `json:"max_context_tokens,omitempty"`

	// PromptCache is an optional per-RUN prompt-cache choice (RFC IL) — merged
	// PER FIELD over the agent's own `prompt_cache:` block (this wins; an empty
	// field inherits). nil = inherit the agent's entirely. Validated at intake.
	PromptCache *config.PromptCache `json:"prompt_cache,omitempty"`

	// Suggestions is an optional per-RUN `suggestions:` choice (RFC IS),
	// merged per field over the agent's block. A run may turn suggestions
	// off; it may turn them on only for an agent that has the block (Q2).
	Suggestions *config.Suggestions `json:"suggestions,omitempty"`

	// Model / Provider / Tier / Effort are the per-run ROUTING override (RFC DC
	// P1): this run's own answer to which model serves it, instead of the
	// definition's. Flat like the sibling per-run overrides above rather than
	// nested, because that is the vocabulary this endpoint already has.
	//
	// Bounded by the definition, never widening it: the operator declares which
	// providers and models an agent may reach and these select within that set,
	// so WHICH VENDOR sees the conversation stays an operator decision. Naming
	// a model PINS (the tier is dropped); naming only a provider narrows the
	// cascade and keeps it. Persisted with the run, so it survives a pause.
	//
	// Deliberately absent from the untrusted trigger surfaces — a webhook, A2A
	// or schedule payload cannot pick the model, mirroring user_tier (#623).
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
	Tier     string `json:"tier,omitempty"`
	Effort   string `json:"effort,omitempty"`

	// The per-run RESOURCE override (RFC DC P2). max_tokens, max_iterations and
	// unbounded_iterations may be RAISED — both are bounded in practice by the
	// per-scope token budget. max_concurrent_children may only be LOWERED: it is
	// the only bound on sub-agent fan-out that exists anywhere, because a child
	// takes no admission slot and is not budget-checked at spawn. (A provider's
	// max_concurrent counts a child's model calls, but that bounds calls in
	// flight, not how many children exist.)
	//
	// unbounded_iterations is a pointer so a caller can turn it OFF as well as
	// on; a plain bool could only raise the cap.
	MaxTokens             int   `json:"max_tokens,omitempty"`
	MaxIterations         int   `json:"max_iterations,omitempty"`
	UnboundedIterations   *bool `json:"unbounded_iterations,omitempty"`
	MaxConcurrentChildren int   `json:"max_concurrent_children,omitempty"`

	// The per-run TUNING override (RFC DC §4's tuning row): how hard the
	// runtime retries a stumbling provider, how much memory it injects, and
	// whether it injects the generated tool guide. None of these changes what
	// the agent may REACH, which is why they are free in either direction.
	//
	// Pointers because each has a meaningful zero — 0 retries, inject nothing,
	// omit the guide — so a plain value could raise them but never turn them
	// off, and turning one off for a single run is the commonest reason to
	// reach for these.
	RetryAttempts         *int  `json:"retry_attempts,omitempty"`
	MemoryInjectMaxTokens *int  `json:"memory_inject_max_tokens,omitempty"`
	MemoryIndexMaxBytes   *int  `json:"memory_index_max_bytes,omitempty"`
	InjectToolGuide       *bool `json:"inject_tool_guide,omitempty"`

	// Interruption is this run's own interruption policy: whether the agent may
	// ask a person, which kinds, how many at once. It NARROWS the definition's
	// and never grants the Interruption tool to an agent that does not hold it
	// (there it is inert and reported once as capability_inert). The tool stays
	// usable only while the block says enabled:true; kinds intersect with the
	// definition's; max_pending takes the smaller. nil = the definition's.
	Interruption *config.AgentInterruptionACL `json:"interruption,omitempty"`

	// HistoryPreload "off" starts this new session without the agent's
	// history_preload block (RFC HE F3) — the bridges' `/new clean`. The only
	// value: a run may switch the preload off, never on. Ignored on a
	// continuation, which is never preloaded.
	HistoryPreload string `json:"history_preload,omitempty"`
}

// pickRunTimeout resolves the effective code-js wall-clock budget override:
// per-run (the request field) wins over per-agent (AgentDef), else 0 (the
// provider's global default). A code-js orchestrator that blocks in
// Agent.parallel_spawn awaiting LLM children needs a longer envelope than the
// CPU-oriented global default; this lets a single run or a single agent raise
// it without bumping the global for every code agent.
func pickRunTimeout(perRun, perAgent int) int {
	if perRun > 0 {
		return perRun
	}
	return perAgent
}

// injectMetadataSegments inserts the run's NON-SECRET metadata into the prompt
// segments for an LLM agent: the trusted `metadata` as a system-role
// trusted-text block, and the untrusted `payloadMetadata` (external-trigger
// projection) as a user-role untrusted-block fenced under kind "run_metadata".
// Both go AFTER a leading system segment (the agent's system prompt stays
// first) and before the user content.
//
// No-op when metadataViaInput is true — the provider receives metadata
// structurally via RunMeta → input.metadata / input.payload_metadata (a
// user-role block here would also shadow the latest-user-text it reads as
// input.prompt), and when both maps are empty. metadataViaInput is the
// provider's Capabilities flag (set by code-js), not a hardcoded id, so a
// future structured-input provider is handled without a special case.
func injectMetadataSegments(segs []loop.PromptSegment, metadataViaInput bool, metadata, payloadMetadata map[string]any) []loop.PromptSegment {
	if metadataViaInput {
		return segs
	}
	var inject []loop.PromptSegment
	if len(metadata) > 0 {
		if b, err := json.MarshalIndent(metadata, "", "  "); err == nil {
			inject = append(inject, loop.PromptSegment{
				Role: "system",
				Content: []loop.PromptContentBlock{{
					Type: "trusted-text",
					Text: "Run metadata (operator-authored, trusted):\n" + string(b),
				}},
			})
		}
	}
	if len(payloadMetadata) > 0 {
		if b, err := json.MarshalIndent(payloadMetadata, "", "  "); err == nil {
			inject = append(inject, loop.PromptSegment{
				Role: "user",
				Content: []loop.PromptContentBlock{{
					Type: "untrusted-block", Kind: "run_metadata", Text: string(b),
				}},
			})
		}
	}
	if len(inject) == 0 {
		return segs
	}
	idx := 0
	if len(segs) > 0 && segs[0].Role == "system" {
		idx = 1
	}
	out := make([]loop.PromptSegment, 0, len(segs)+len(inject))
	out = append(out, segs[:idx]...)
	out = append(out, inject...)
	out = append(out, segs[idx:]...)
	return out
}

func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// First, before the body is read: a caller over its rate costs nothing.
	if err := s.admitPrincipalRate(r.Context()); err != nil {
		writeRateLimited(w, err)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	// Cap the body so a malicious caller can't exhaust memory by streaming a
	// huge body (ReadHeaderTimeout doesn't cover the body). Default 16 MiB to
	// fit inline base64 image content (RFC AT); LOOMCYCLE_MAX_REQUEST_BYTES.
	r.Body = http.MaxBytesReader(w, r.Body, s.maxRequestBytes())
	var req runRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, fmt.Sprintf("request body exceeds the %d-byte limit", maxErr.Limit), http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	// F47: expand a top-level `prompt` string into a single trusted-text user
	// segment when no explicit `segments` were given. The explicit form wins
	// when both are present.
	if len(req.Segments) == 0 && req.Prompt != "" {
		req.Segments = []loop.PromptSegment{{
			Role:    "user",
			Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: req.Prompt}},
		}}
	}
	// The request's own shape, with this route's 400 bodies. Everything that
	// needs the agent, the session or a slot is RunOnce's.
	if msg, ok := s.runsShapeError(r.Context(), req, principalSubject(r.Context())); !ok {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	// A runtime-only block kind from a caller is demoted here as well as in
	// RunOnce: a draft (below) stores its segments as they are now.
	req.Segments = loop.DemoteRuntimeKinds(req.Segments)
	// RFC DI D5: start:false stores the run as a draft — validated, not
	// admitted; which provider serves it, and every slot and budget check, is
	// decided at its start.
	if req.Start != nil && !*req.Start {
		s.createConfiguredRun(w, r, req)
		return
	}
	in, err := requestRunInput(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// session_id continues the session (RFC ET P1 decision A18, owner
	// 2026-10-21): the session's history is replayed and it runs the session's
	// agent and identity. A request naming another agent is refused by RunOnce
	// (sessionAgentMismatch), as on every transport.
	in.RateAdmitted = true
	// A continued session is held in every replica (as gRPC Continue holds it).
	in.SessionLockAcrossReplicas = true
	// An interactive run parks for its operator, and a run held for review
	// waits for a verdict: either can take far longer than the caller keeps
	// its connection, so neither stops when the caller leaves.
	in.Detached = req.Interactive || req.Review

	// A detached run is forwarded live while its caller stays (RFC ET P1
	// decision D1, owner 2026-10-21); a caller that comes back re-attaches
	// through GET /v1/runs/{run_id}/stream, which replays the stored events.
	rs := &runStartStream{s: s, w: w, r: r, parent: connector.StripRuntimeParentContext(req.ParentContext)}
	rs.run(in, func(err error) { s.writeRunStartError(w, r, err, false) })
}

// runsShapeError checks what a POST /v1/runs request can be refused for on its
// own, before anything is looked up, in the order and words the route has
// always used.
func (s *Server) runsShapeError(ctx context.Context, req runRequest, own string) (string, bool) {
	if err := req.ToolChoice.Validate(); err != nil {
		return err.Error(), false
	}
	if err := req.OutputFormat.Validate(); err != nil {
		return err.Error(), false
	}
	if err := req.PromptCache.Validate(); err != nil {
		return err.Error(), false
	}
	if err := req.Suggestions.Validate(); err != nil {
		return err.Error(), false
	}
	if req.Agent == "" {
		return `agent is required`, false
	}
	// F47: refuse a run with no input rather than dispatching an empty
	// messages array to the provider (Anthropic 400s; DeepSeek silently
	// accepts) — a clear 400 here beats a confusing provider-side error.
	if len(req.Segments) == 0 {
		return `no input: provide "segments" (or a top-level "prompt" string)`, false
	}
	// A misspelled block type would otherwise be read as trusted text.
	if err := loop.ValidateSegmentTypes(req.Segments); err != nil {
		return err.Error(), false
	}
	if _, err := retentionmode.Parse(req.Retention); err != nil {
		return err.Error(), false
	}
	if msg, ok := connector.ValidateMaxWallSeconds(req.MaxWallSeconds); !ok {
		return msg, false
	}
	// user_id / agent_id are used as URL path segments and registry keys.
	if req.UserID != "" && !connector.UserIDAllowed(own, req.UserID) {
		return connector.UserIDRule, false
	}
	if req.AgentID != "" && !validIdent(req.AgentID) {
		return `agent_id must match [A-Za-z0-9_-]{1,128}`, false
	}
	if msg, ok := s.runIdentityShapeError(ctx, wireTenant(ctx, req.TenantID), req.UserTier, req.UserBearer, req.UserCredentials, req.ParentContext); !ok {
		return msg, false
	}
	if req.IdempotencyKey != "" {
		if msg, ok := connector.ValidateIdempotencyKey(req.IdempotencyKey); !ok {
			return msg, false
		}
		if req.SessionID != "" || (req.Start != nil && !*req.Start) || s.store == nil {
			return "idempotency_key applies to a fresh run that starts at once, on a runtime with a store", false
		}
	}
	if req.SessionID != "" && s.store == nil {
		return "session_id requires persistence (Store not configured)", false
	}
	if !runner.ValidAdmission(req.Admission) {
		return fmt.Sprintf("admission must be %q or %q", runner.AdmissionWait, runner.AdmissionReject), false
	}
	if !runner.ValidHistoryPreload(req.HistoryPreload) {
		return fmt.Sprintf("history_preload must be %q or absent", runner.HistoryPreloadOff), false
	}
	return "", true
}

// messagesRequest is the JSON body for POST /v1/sessions/{id}/messages. It
// only accepts new segments — agent / model / tools come from the session's
// existing config (looked up by session.Agent → cfg.Agents).
type messagesRequest struct {
	Segments []loop.PromptSegment `json:"segments"`
	Tools    []string             `json:"tools,omitempty"`
	// AllowedHosts and WebSearchFilter mirror runRequest — see there
	// for the full semantics. Per-call: continuations re-supply the
	// list each time rather than inheriting from the seed call. This
	// keeps "what hosts can this run reach?" answerable from the
	// request alone, no session state to chase.
	AllowedHosts    *[]string `json:"allowed_hosts,omitempty"`
	WebSearchFilter string    `json:"web_search_filter,omitempty"`
	// AgentID is a fresh tracking handle for the new run created by
	// this continuation (v0.4+). Same charset rules as runRequest.
	// UserID is NOT accepted here — continuation runs inherit the
	// session's user_id (set at original creation); allowing a
	// different user_id mid-session would be confusing.
	AgentID string `json:"agent_id,omitempty"`
	// UserTier is the v0.8.2 user-facing-tier policy name for THIS
	// continuation. Unlike UserID (session-bound), user_tier is
	// per-request so a user upgrading mid-session sees the new tier
	// applied immediately. Empty falls through to
	// the tenant's "default" user tier when there is one.
	UserTier string `json:"user_tier,omitempty"`
	// UserBearer follows runRequest semantics. Per-request (not
	// session-bound) so different continuations in the same session
	// may carry different end-user tokens — natural for a future
	// flow where each continuation gets a fresh short-lived bearer.
	UserBearer string `json:"user_bearer,omitempty"`
	// UserCredentials follows runRequest semantics — same wire shape,
	// same validation, same back-compat sugar (legacy UserBearer
	// promoted to UserCredentials["default"] at WithRunIdentity time).
	UserCredentials map[string]string `json:"user_credentials,omitempty"`
	// ParentContext follows runRequest semantics — a continuation can
	// (re)set the opaque tracking lineage for the new run it creates.
	// Sub-agents spawned from this continuation inherit it identically.
	ParentContext *store.ParentContext `json:"parent_context,omitempty"`
	// Metadata mirrors runRequest.Metadata for the continuation path —
	// optional trusted non-secret blob for the new run this message spawns.
	// It is NOT inherited from the original run (metadata is a per-call input,
	// not session state — see RunInput.Metadata): to carry the original run's
	// metadata into the continuation, re-send it here.
	Metadata map[string]any `json:"metadata,omitempty"`
	// RunTimeoutSeconds mirrors runRequest.RunTimeoutSeconds for the
	// continuation's new run (per-run > per-agent > global). 0 = inherit.
	RunTimeoutSeconds int `json:"run_timeout_seconds,omitempty"`
	// Interactive makes this continuation a PERSISTENT run that parks for
	// operator steering at end_turn (interactive terminal). Same semantics as
	// runRequest.Interactive.
	Interactive bool `json:"interactive,omitempty"`
	// WakeOnChildEnd: same semantics as runRequest.WakeOnChildEnd.
	WakeOnChildEnd bool `json:"wake_on_child_end,omitempty"`
	// Review: same semantics as runRequest.Review.
	Review bool `json:"review,omitempty"`
	// ReviewTTLSeconds ends a held answer that gets no verdict within this many
	// seconds as rejected ("review_expired"). Each hold gets the full window.
	// 0 = no deadline: a hold waits for a person.
	ReviewTTLSeconds int `json:"review_ttl_seconds,omitempty"`
	// Hooks / ToolHooks are hooks this run adds to its agent's own: run events
	// and all-tool events, and each tool's pre / post hooks. Entries are HookDef
	// names or inline webhooks. Added only — never removing one the agent carries.
	Hooks     hooks.EventHooks `json:"hooks,omitempty"`
	ToolHooks hooks.ToolHooks  `json:"tool_hooks,omitempty"`

	// Sampling: per-RUN LLM sampling override for this continuation turn,
	// merged per field over the agent's. Same semantics as runRequest.Sampling.
	Sampling *config.Sampling `json:"sampling,omitempty"`

	// ToolChoice: per-RUN tool_choice for this continuation. Same semantics as
	// runRequest.ToolChoice.
	ToolChoice *config.ToolChoice `json:"tool_choice,omitempty"`

	// OutputFormat: per-RUN answer schema for this continuation. Same semantics
	// as runRequest.OutputFormat.
	OutputFormat *config.OutputFormat `json:"output_format,omitempty"`

	// Routing: per-RUN `routing:` block for this continuation. Same semantics
	// as runRequest.Routing.
	Routing *config.AgentRouting `json:"routing,omitempty"`

	// Compaction: per-RUN context-compaction override for this continuation,
	// merged per field over the agent's. Same semantics as runRequest.Compaction.
	Compaction *config.Compaction `json:"compaction,omitempty"`

	// Context: per-RUN layered-context override for this continuation, merged per
	// field over the agent's. Same semantics as runRequest.Context (RFC CR).
	Context *config.Context `json:"context,omitempty"`

	// MaxContextTokens: per-RUN context-WINDOW override for this continuation
	// turn (RFC CJ). Same semantics as runRequest.MaxContextTokens.
	MaxContextTokens int `json:"max_context_tokens,omitempty"`

	// PromptCache: per-RUN prompt-cache choice for this continuation, merged
	// per field over the agent's. Same semantics as runRequest.PromptCache.
	PromptCache *config.PromptCache `json:"prompt_cache,omitempty"`

	// Suggestions: per-RUN suggestions choice for this continuation. Same
	// semantics as runRequest.Suggestions.
	Suggestions *config.Suggestions `json:"suggestions,omitempty"`

	// Model / Provider / Tier / Effort are the per-run ROUTING override (RFC DC
	// P1): this run's own answer to which model serves it, instead of the
	// definition's. Flat like the sibling per-run overrides above rather than
	// nested, because that is the vocabulary this endpoint already has.
	//
	// Bounded by the definition, never widening it: the operator declares which
	// providers and models an agent may reach and these select within that set,
	// so WHICH VENDOR sees the conversation stays an operator decision. Naming
	// a model PINS (the tier is dropped); naming only a provider narrows the
	// cascade and keeps it. Persisted with the run, so it survives a pause.
	//
	// Deliberately absent from the untrusted trigger surfaces — a webhook, A2A
	// or schedule payload cannot pick the model, mirroring user_tier (#623).
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
	Tier     string `json:"tier,omitempty"`
	Effort   string `json:"effort,omitempty"`

	// The per-run RESOURCE override (RFC DC P2). max_tokens, max_iterations and
	// unbounded_iterations may be RAISED — both are bounded in practice by the
	// per-scope token budget. max_concurrent_children may only be LOWERED: it is
	// the only bound on sub-agent fan-out that exists anywhere, because a child
	// takes no admission slot and is not budget-checked at spawn. (A provider's
	// max_concurrent counts a child's model calls, but that bounds calls in
	// flight, not how many children exist.)
	//
	// unbounded_iterations is a pointer so a caller can turn it OFF as well as
	// on; a plain bool could only raise the cap.
	MaxTokens             int   `json:"max_tokens,omitempty"`
	MaxIterations         int   `json:"max_iterations,omitempty"`
	UnboundedIterations   *bool `json:"unbounded_iterations,omitempty"`
	MaxConcurrentChildren int   `json:"max_concurrent_children,omitempty"`

	// The per-run TUNING override (RFC DC §4's tuning row): how hard the
	// runtime retries a stumbling provider, how much memory it injects, and
	// whether it injects the generated tool guide. None of these changes what
	// the agent may REACH, which is why they are free in either direction.
	//
	// Pointers because each has a meaningful zero — 0 retries, inject nothing,
	// omit the guide — so a plain value could raise them but never turn them
	// off, and turning one off for a single run is the commonest reason to
	// reach for these.
	RetryAttempts         *int  `json:"retry_attempts,omitempty"`
	MemoryInjectMaxTokens *int  `json:"memory_inject_max_tokens,omitempty"`
	MemoryIndexMaxBytes   *int  `json:"memory_index_max_bytes,omitempty"`
	InjectToolGuide       *bool `json:"inject_tool_guide,omitempty"`

	// Interruption is this run's own interruption policy: whether the agent may
	// ask a person, which kinds, how many at once. It NARROWS the definition's
	// and never grants the Interruption tool to an agent that does not hold it
	// (there it is inert and reported once as capability_inert). The tool stays
	// usable only while the block says enabled:true; kinds intersect with the
	// definition's; max_pending takes the smaller. nil = the definition's.
	Interruption *config.AgentInterruptionACL `json:"interruption,omitempty"`
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		http.Error(w, "session continuation requires persistence (Store not configured)", http.StatusNotFound)
		return
	}
	// A continuation is a run start, and is counted as one — before its body
	// is read, so a caller over its rate costs nothing to refuse.
	if err := s.admitPrincipalRate(r.Context()); err != nil {
		writeRateLimited(w, err)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	// Default 16 MiB to fit inline base64 image content on a continuation turn
	// (RFC AT); LOOMCYCLE_MAX_REQUEST_BYTES. MaxBytesReader still hard-stops.
	r.Body = http.MaxBytesReader(w, r.Body, s.maxRequestBytes())

	id := r.PathValue("id")
	if id == "" {
		http.Error(w, "session id is required", http.StatusBadRequest)
		return
	}

	var body messagesRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, fmt.Sprintf("request body exceeds the %d-byte limit", maxErr.Limit), http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	// The request's own shape, with this route's 400 bodies. Everything that
	// needs the session, the agent or a slot is RunOnce's.
	if msg, ok := s.messagesShapeError(r.Context(), id, body); !ok {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	in, err := messagesRunInput(id, store.Session{}, body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	in.RateAdmitted = true
	in.SessionLockAcrossReplicas = true
	// An interactive continuation parks for its operator, and one held for
	// review waits for a verdict: either can take far longer than a client
	// keeps its stream, so neither stops when the client leaves (RFC ET P1
	// decision D4, owner 2026-10-21), and a client re-attaches through
	// GET /v1/runs/{run_id}/stream. Each holds its session and its run slot
	// until it ends (RunOnce hands both to the detached run).
	in.Detached = body.Interactive || body.Review

	rs := &runStartStream{s: s, w: w, r: r, parent: connector.StripRuntimeParentContext(body.ParentContext)}
	rs.run(in, func(err error) { s.writeRunStartError(w, r, err, true) })
}

// messagesShapeError checks what a continuation request can be refused for
// on its own, before anything is looked up.
func (s *Server) messagesShapeError(ctx context.Context, sessionID string, body messagesRequest) (string, bool) {
	if err := body.ToolChoice.Validate(); err != nil {
		return err.Error(), false
	}
	if err := body.OutputFormat.Validate(); err != nil {
		return err.Error(), false
	}
	if err := body.PromptCache.Validate(); err != nil {
		return err.Error(), false
	}
	if err := body.Suggestions.Validate(); err != nil {
		return err.Error(), false
	}
	if err := loop.ValidateSegmentTypes(body.Segments); err != nil {
		return err.Error(), false
	}
	if msg, ok := s.runIdentityShapeError(ctx, s.continuedTenant(ctx, sessionID, body.UserTier), body.UserTier, body.UserBearer, body.UserCredentials, body.ParentContext); !ok {
		return msg, false
	}
	if body.AgentID != "" && !validIdent(body.AgentID) {
		return `agent_id must match [A-Za-z0-9_-]{1,128}`, false
	}
	return "", true
}

// runIdentityShapeError checks the fields both run-start routes take for who
// the run acts as: its user tier, its per-run bearer and credentials, and the
// caller's tracking context.
func (s *Server) runIdentityShapeError(ctx context.Context, tenant, userTier, bearer string, creds map[string]string, pc *store.ParentContext) (string, bool) {
	if !s.UserTierKnown(ctx, tenant, userTier) {
		return fmt.Sprintf("unknown user_tier %q", userTier), false
	}
	if bearer != "" && !validUserBearer(bearer) {
		return `user_bearer must match [A-Za-z0-9._\-+/=]{16,512}`, false
	}
	if msg, ok := connector.ValidateUserCredentialsMap(creds); !ok {
		return msg, false
	}
	if msg, ok := validateParentContext(pc); !ok {
		return msg, false
	}
	return "", true
}

// replayTranscript walks the persisted events of a session and reconstructs
// the conversation history as []providers.Message, ready to feed into
// loop.Run via PriorMessages.
//
// The structure of a run in the event log:
//   - user_input        — segments the caller posted (one per run start)
//   - text              — assistant text deltas
//   - tool_call         — assistant requested a tool
//   - tool_result       — loop reports tool output (next user turn)
//   - usage / done      — loop bookkeeping; ignored for replay
//
// Each run boundary (new user_input event) marks the end of the previous
// assistant/user-tool-result turn pair.
func replayTranscript(events []store.Event) []providers.Message {
	messages, _ := replayTranscriptEvictions(events)
	return messages
}

// replayTranscriptEvictions is replayTranscript for a caller that runs the
// loop on the result: it also returns the evictions asked for and not yet
// applied, for RunOptions.Evictions.
func replayTranscriptEvictions(events []store.Event) ([]providers.Message, loop.EvictionCarry) {
	var pendingEvicts loop.PendingEvictions
	var messages []providers.Message
	var asstText strings.Builder
	var asstTools []providers.ContentBlock
	var pendingToolResults []providers.ContentBlock
	// asstThinking is the reasoning the turn being rebuilt streamed, and
	// asstWriter which model wrote it: nil when the transcript does not say
	// (an older run), or when the stored text is not what the model wrote. A
	// turn is given its reasoning only with a writer, because a provider may
	// refuse another model's, or its own with a byte changed.
	var asstThinking strings.Builder
	var asstWriter *providers.TurnReasoningInfo
	resetReasoning := func() {
		asstThinking.Reset()
		asstWriter = nil
	}

	flushAssistant := func() {
		defer resetReasoning()
		if asstText.Len() == 0 && len(asstTools) == 0 {
			return
		}
		var content []providers.ContentBlock
		if asstText.Len() > 0 {
			// The model's own reply, as live: dialogue, so a resumed run's
			// harvest banks it exactly as the run that wrote it would have.
			content = append(content, providers.DialogueText(asstText.String()))
		}
		content = append(content, asstTools...)
		turn := providers.Message{Role: "assistant", Content: content}
		if w := asstWriter; w != nil {
			turn.Reasoning, turn.ReasoningSignature = asstThinking.String(), w.Signature
			turn.ReasoningFrom = w.Provider + "/" + w.Model
		}
		messages = append(messages, turn)
		asstText.Reset()
		asstTools = nil
	}
	flushPendingTools := func() {
		if len(pendingToolResults) == 0 {
			return
		}
		messages = append(messages, providers.Message{Role: "user", Content: pendingToolResults})
		pendingToolResults = nil
	}

	// A turn whose call broke was asked for again: the live run kept nothing
	// of the first attempt, so neither does the rebuild.
	for _, ev := range attempts.Kept(events) {
		switch ev.Type {
		case "user_input":
			// New user turn: flush any in-progress assistant + tool_result accumulation.
			flushAssistant()
			flushPendingTools()
			var segs []loop.PromptSegment
			if err := json.Unmarshal(ev.Payload, &segs); err != nil {
				continue
			}
			var userBlocks []providers.ContentBlock
			for _, seg := range segs {
				if seg.Role != "user" {
					continue
				}
				for _, c := range seg.Content {
					userBlocks = append(userBlocks, loop.FlattenContent(c))
				}
			}
			if len(userBlocks) > 0 {
				messages = append(messages, providers.Message{Role: "user", Content: userBlocks})
			}
		case rowChannelInput:
			// RFC HL §1: a delivery the run took, a user turn of its own,
			// rebuilt fenced exactly as the live run appended it.
			flushAssistant()
			flushPendingTools()
			var row channelInputRow
			if err := json.Unmarshal(ev.Payload, &row); err != nil || len(row.Messages) == 0 {
				continue
			}
			messages = append(messages, providers.Message{Role: "user", Content: loop.ChannelTurnContent(row.batch())})
		case "text":
			// New assistant turn starting → close any prior user(tool_result)
			// turn that's still pending. We can't use "usage" as the boundary
			// because the loop emits usage BEFORE tool_result within an
			// iteration (see loop.go:163 vs loop.go:178), so usage-as-flush
			// would close the user turn before the tool_results land in it.
			flushPendingTools()
			var pe providers.Event
			if err := json.Unmarshal(ev.Payload, &pe); err == nil {
				asstText.WriteString(pe.Text)
			}
		case string(providers.EventThinking):
			var pe providers.Event
			if err := json.Unmarshal(ev.Payload, &pe); err == nil {
				asstThinking.WriteString(pe.Text)
			}
		case string(providers.EventTurnReasoning):
			var pe providers.Event
			if err := json.Unmarshal(ev.Payload, &pe); err == nil {
				if w := pe.TurnReasoning; w != nil && !w.Masked && w.Bytes == asstThinking.Len() {
					asstWriter = w
				}
			}
		case "tool_call":
			// Same reasoning as "text": this is a new assistant turn signal.
			flushPendingTools()
			var pe providers.Event
			if err := json.Unmarshal(ev.Payload, &pe); err == nil && pe.ToolUse != nil {
				// An id used again names another result from here on; a
				// pending eviction meant the earlier one.
				pendingEvicts = pendingEvicts.Without([]string{pe.ToolUse.ID})
				asstTools = append(asstTools, providers.ContentBlock{
					Type:      "tool_use",
					ToolUseID: pe.ToolUse.ID,
					ToolName:  pe.ToolUse.Name,
					ToolInput: pe.ToolUse.Input,
				})
			}
		case "tool_result":
			// The assistant turn that emitted tool_use is now complete; flush it.
			flushAssistant()
			var pe providers.Event
			if err := json.Unmarshal(ev.Payload, &pe); err == nil && pe.ToolUse != nil {
				pendingToolResults = append(pendingToolResults, providers.ContentBlock{
					Type:        "tool_result",
					ToolUseID:   pe.ToolUse.ID,
					Text:        pe.Text,
					IsError:     pe.IsError,
					Images:      storedToolImages(ev.Payload),
					NotCaptured: storedNotCaptured(ev.Payload),
					Untrusted:   storedUntrusted(ev.Payload),
				})
			}
			// Don't flush pendingToolResults yet — multiple tools at the
			// same boundary belong to one user message, and the next text
			// or tool_call event will close this user turn.
		case "done":
			// End-of-run boundary — used both mid-conversation (the
			// per-iteration assistant turn closes here) and at the
			// very end (final iteration with purely textual output,
			// no tool_results to carry over).
			flushAssistant()
			flushPendingTools()
		case string(providers.EventError):
			// The run failed while its model was streaming. The text it had
			// shown stays, but a tool call it streamed never ran, and a call
			// with no result makes the session's next request a 400. An error
			// that does not end the run comes between turns, when no call is open.
			asstTools = nil
		case "context_compaction":
			// Interactive context compaction: everything before this marker
			// collapses to the summary. RESET all accumulated state and seed the
			// same user+assistant summary pair the live loop swapped in, so a
			// rebuild (crash recovery / resume / /sessions/messages) reconstructs
			// the compacted conversation, not the full history. Any events AFTER
			// the marker (turns since the compaction) replay normally on top.
			flushAssistant()
			flushPendingTools()
			var pe providers.Event
			if err := json.Unmarshal(ev.Payload, &pe); err == nil && pe.ContextCompaction != nil {
				cc := pe.ContextCompaction
				// Keep the same last-N of the accumulated history the live loop
				// kept, and pin the first message when keep_first — the marker
				// records both, so the rebuild is byte-identical to what the loop
				// produced (counts align: system prompt is excluded from both).
				keepN := cc.KeepN
				if keepN < 0 {
					keepN = 0
				}
				if keepN > len(messages) {
					keepN = len(messages)
				}
				tail := append([]providers.Message(nil), messages[len(messages)-keepN:]...)
				pinned := ""
				if cc.KeepFirst && len(messages) > 0 {
					for _, c := range messages[0].Content {
						if c.Type == "text" {
							pinned += c.Text
						}
					}
				}
				// EndOnUserTurn reads the history being replaced, as the live
				// loop did, so the rebuild ends on the same turn.
				messages = loop.EndOnUserTurn(loop.CompactionMessages(pinned, cc.Summary, tail), messages)
				pendingEvicts = pendingEvicts.In(messages)
			}
			asstText.Reset()
			asstTools = nil
			pendingToolResults = nil
		case "context_recap":
			// L1 reasoning-recap (RFC CR): the span before the kept tail collapses
			// to a running recap. RESET accumulated state and seed the same
			// task + recap + kept-tail form the live loop swapped in, so a rebuild
			// reconstructs the recapped fed history, not the full transcript. Events
			// AFTER the marker replay normally on top. The full transcript is
			// retained (non-destructive audit).
			flushAssistant()
			flushPendingTools()
			var pe providers.Event
			if err := json.Unmarshal(ev.Payload, &pe); err == nil && pe.ContextRecap != nil {
				cr := pe.ContextRecap
				keepN := cr.KeepN
				if keepN < 0 {
					keepN = 0
				}
				if keepN > len(messages) {
					keepN = len(messages)
				}
				tail := append([]providers.Message(nil), messages[len(messages)-keepN:]...)
				pinned := ""
				if cr.KeepFirst && len(messages) > 0 {
					for _, c := range messages[0].Content {
						if c.Type == "text" {
							pinned += c.Text
						}
					}
				}
				messages = loop.EndOnUserTurn(loop.RecapMessages(pinned, cr.Recap, tail), messages)
				pendingEvicts = pendingEvicts.In(messages)
			}
			asstText.Reset()
			asstTools = nil
			pendingToolResults = nil
		case string(providers.EventContextEvict):
			var pe providers.Event
			if err := json.Unmarshal(ev.Payload, &pe); err != nil || pe.ContextEvict == nil {
				continue
			}
			switch ce := *pe.ContextEvict; ce.Phase {
			case providers.ContextEvictRequested:
				pendingEvicts = pendingEvicts.Add(ce)
			case providers.ContextEvictApplied:
				// Written at an iteration boundary, so the round's results are
				// a turn of the history by now.
				flushPendingTools()
				messages = loop.ReplayEviction(messages, ce)
				pendingEvicts = pendingEvicts.Without(ce.ToolUseIDs)
			}
		case string(providers.EventChildrenNote):
			// The runtime's note about background children reached the model
			// as a user turn (loop.appendChildrenNote), and this row is the only
			// record of it. Without it a resumed run lost every note: its
			// conversation skipped from the answer before a note to the answer
			// after it, and a run paused between a wake note and its next call
			// looked idle instead of owing that call.
			var pe providers.Event
			if err := json.Unmarshal(ev.Payload, &pe); err != nil || pe.ChildrenNote == nil || pe.ChildrenNote.Text == "" {
				continue
			}
			flushAssistant()
			flushPendingTools()
			messages = append(messages, providers.Message{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: pe.ChildrenNote.Text}}})
		case rowWorkspaceNote:
			// The runtime's note about the run's workspaces lost or ready
			// again, a user turn of its own as the live run appended it.
			note := workspaceNoteOf(ev.Payload)
			if note == "" {
				continue
			}
			flushAssistant()
			flushPendingTools()
			messages = append(messages, loop.WorkspaceNoteTurn(note))
		case string(providers.EventHookDecision):
			// Two hook decisions put text into the conversation, and each one's
			// event is the only record of it: an agent_stop block sent the model
			// back with a user turn, and agent_start context was added to the
			// prompt's last user turn.
			var pe providers.Event
			if err := json.Unmarshal(ev.Payload, &pe); err != nil || pe.HookDecision == nil {
				continue
			}
			hd := pe.HookDecision
			switch {
			case hd.Phase == string(hooks.PhaseAgentStop) && hd.Decision == "block":
				flushAssistant()
				flushPendingTools()
				messages = append(messages, providers.Message{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: hd.Reason}}})
			case hd.Phase == string(hooks.PhaseAgentStart) && hd.Decision == "context":
				block := providers.ContentBlock{Type: "text", Text: hd.AdditionalContext}
				if n := len(messages); n > 0 && messages[n-1].Role == "user" {
					messages[n-1].Content = append(messages[n-1].Content, block)
				} else {
					messages = append(messages, providers.Message{Role: "user", Content: []providers.ContentBlock{block}})
				}
			}
		}
	}
	flushAssistant()
	flushPendingTools()
	return messages, evictionCarryOf(pendingEvicts.In(messages), events)
}

// evictionCarryOf is what a run rebuilt from events carries on of its pending
// evictions.
func evictionCarryOf(pending loop.PendingEvictions, events []store.Event) loop.EvictionCarry {
	carry := loop.EvictionCarry{Pending: pending}
	if len(pending) > 0 {
		carry.LastCall = lastModelCall(events)
	}
	return carry
}

// lastModelCall reads the last model call of a transcript from its usage rows.
func lastModelCall(events []store.Event) loop.LastModelCall {
	var last loop.LastModelCall
	for _, ev := range events {
		if ev.Type != string(providers.EventUsage) {
			continue
		}
		var pe providers.Event
		if err := json.Unmarshal(ev.Payload, &pe); err == nil && pe.Usage != nil {
			last = last.Then(ev.Timestamp, pe.Usage.Provider, pe.Usage.Model, pe.Usage.CacheReadTokens)
		}
	}
	return last
}

// transcriptResponse is the JSON shape of GET /v1/sessions/{id}/transcript.
type transcriptResponse struct {
	Session store.Session     `json:"session"`
	Events  []transcriptEvent `json:"events"`
}

// transcriptEvent is one event row, with payload re-decoded into a typed
// providers.Event so the caller doesn't have to round-trip through
// json.RawMessage. ts is unix-nanos so it round-trips losslessly.
//
// v0.9.x: for event types whose payload doesn't map cleanly onto
// providers.Event (user_input carries []loop.PromptSegment;
// system_prompt carries {system_prompt, agent_def_id, skill_def_ids}),
// the raw JSON is surfaced via the Payload sidecar so adapters /
// Web UI parse it without inflating providers.Event with
// transcript-only fields. Empty for the streaming event types.
type transcriptEvent struct {
	Seq     int64           `json:"seq"`
	RunID   string          `json:"run_id"`
	TsNs    int64           `json:"ts_ns"`
	Type    string          `json:"type"`
	Event   providers.Event `json:"event"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

func (s *Server) handleTranscript(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		http.Error(w, "transcript persistence is not configured", http.StatusNotFound)
		return
	}
	id := r.PathValue("id")
	if id == "" {
		http.Error(w, "session id is required", http.StatusBadRequest)
		return
	}
	// RFC L: the transcript exposes the session's full history — gate it on the
	// same tenant ownership as continuation. The accessor folds a cross-tenant
	// session into the same opaque *store.ErrNotFound a missing one returns.
	sess, err := s.tenantStore(r.Context()).GetSession(r.Context(), id)
	// A session that is not the caller's may hold runs of a walk a rule opens:
	// their part of the conversation is served, and nothing else of it.
	opened, may, serr := []store.Run(nil), map[string]bool(nil), error(nil)
	if isNotFound(err) {
		if opened, may, serr = walkaccess.SessionRuns(r.Context(), s.store, id); serr != nil {
			http.Error(w, serr.Error(), http.StatusInternalServerError)
			return
		}
		if len(opened) > 0 {
			sess, err = s.store.GetSession(r.Context(), id)
		}
	}
	if err == nil && !s.allowlistReachesSession(r.Context(), sess) {
		// A token limited to certain agents reads only sessions in the trees
		// it could have started; another agent's is the same opaque not-found.
		err = &store.ErrNotFound{Kind: "session", ID: id}
	}
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	transcript, err := s.store.GetTranscript(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(opened) > 0 {
		for _, run := range opened {
			if s.RecordWalkOpened(r.Context(), run, "transcript") != nil {
				writeWalkOpenUnrecorded(w)
				return
			}
		}
		transcript = walkaccess.Events(transcript, may)
		// What its starter wrote about the chat is theirs, not the walk's.
		sess = store.Session{ID: sess.ID, TenantID: sess.TenantID, Agent: sess.Agent, CreatedAt: sess.CreatedAt, UserID: sess.UserID}
	}

	resp := transcriptResponse{Session: sess, Events: make([]transcriptEvent, 0, len(transcript))}
	for _, ev := range transcript {
		te := transcriptEvent{
			Seq:   ev.Seq,
			RunID: ev.RunID,
			TsNs:  ev.Timestamp.UnixNano(),
			Type:  ev.Type,
		}
		// v0.9.x: payload-only event types (no fields on providers.Event)
		// — surface the raw JSON via the Payload sidecar so the Web UI
		// and adapter consumers can parse it directly. The Event field
		// stays minimal (just the Type) for these.
		switch ev.Type {
		case "user_input", "system_prompt", rowChannelListen, rowChannelUnlisten, rowChannelInput, rowWorkspaceNote:
			te.Event = providers.Event{Type: providers.EventType(ev.Type)}
			te.Payload = append(json.RawMessage(nil), ev.Payload...)
		default:
			// Decode payload back to a typed Event. If it fails (corrupt
			// row), surface a minimal record so the rest of the
			// transcript still ships.
			if err := json.Unmarshal(ev.Payload, &te.Event); err != nil {
				te.Event = providers.Event{Type: providers.EventType(ev.Type)}
			}
		}
		resp.Events = append(resp.Events, te)
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Warn("transcript: encode failed", "err", err)
	}
}

// openOrCreateSessionAndRun resolves the session (creating one if the caller
// didn't pass an ID), then creates a run inside it. Returns ("", "", nil) when
// no store is configured — the caller treats both empty IDs as "skip persistence".
//
// userID is forwarded into the new session row (empty when the caller didn't
// supply one). identity carries the v0.4 tracking fields for the new run; for
// continuation requests on an existing session, the run inherits the session's
// user_id automatically via the denormalised UserID on RunIdentity (caller is
// responsible for setting that when continuing — typically copied from
// GetSession).
func (s *Server) openOrCreateSessionAndRun(ctx context.Context, requestedSessionID, agent, tenantID, userID string, identity store.RunIdentity) (string, string, error) {
	if s.store == nil {
		return "", "", nil
	}
	return s.openOrCreateSessionWith(ctx, requestedSessionID, agent, tenantID, userID, identity, s.store.CreateRun)
}

// openOrCreateSessionAndQueuedRun is openOrCreateSessionAndRun for a run that
// has to wait for its slot: the run row is created in status queued (RFC EI
// P3). StartQueuedRun later makes it running.
func (s *Server) openOrCreateSessionAndQueuedRun(ctx context.Context, requestedSessionID, agent, tenantID, userID string, identity store.RunIdentity) (string, string, error) {
	if s.store == nil {
		return "", "", nil
	}
	return s.openOrCreateSessionWith(ctx, requestedSessionID, agent, tenantID, userID, identity, s.store.CreateQueuedRun)
}

func (s *Server) openOrCreateSessionWith(ctx context.Context, requestedSessionID, agent, tenantID, userID string, identity store.RunIdentity,
	createRun func(context.Context, string, store.RunIdentity) (store.Run, error)) (string, string, error) {
	var sess store.Session
	var err error
	if requestedSessionID != "" {
		sess, err = s.store.GetSession(ctx, requestedSessionID)
		if err != nil {
			return "", "", err
		}
		// RFC L: continuing an existing session via POST /v1/runs runs under
		// that session's stored identity — enforce cross-principal ownership
		// (opaque not-found on mismatch).
		if !sessionOwnershipOK(ctx, sess) {
			return "", "", &store.ErrNotFound{Kind: "session", ID: requestedSessionID}
		}
		// A no-trace run opens its own session, and nothing joins one.
		// Checked here as well as at the intakes, because this is where
		// every run row of every path is created.
		if identity.Retention == retentionmode.None || sess.Retention == retentionmode.None {
			return "", "", errNoTraceSession
		}
	} else {
		sess, err = s.store.CreateSession(ctx, tenantID, agent, userID)
		if err != nil {
			return "", "", err
		}
	}
	// Denormalise session.UserID onto the new run if the caller didn't
	// supply one (cv-rewriter etc. always have one path; continuation
	// inherits via the session lookup).
	if identity.UserID == "" {
		identity.UserID = sess.UserID
	}
	run, err := createRun(ctx, sess.ID, identity)
	if err != nil {
		return "", "", err
	}
	return sess.ID, run.ID, nil
}

// makeRecordingEmit returns an OnEvent callback that records each event into
// the store before forwarding to the SSE stream. Persistence failures are
// logged but never block the stream — the caller has already received the
// event and should not be punished for our IO problems.
//
// Concurrency: returns a closure with a private mutex so the (AppendEvent,
// fwd) pair is atomic per event. Without the mutex, two concurrent emit
// callers (e.g., parallel tool goroutines from v0.7.0 ToolParallelism)
// could interleave their AppendEvent + fwd pairs so the store's event
// order disagrees with the SSE wire order. v0.7.x's pattern was "only the
// loop goroutine calls emit," but v0.8.4's Channel-tool typed-audit-events
// (EventChannelPublish / EventChannelDelivery) emit directly from inside
// tool.Execute() — which runs in a tool goroutine, not the loop. The
// mutex makes that safe for any concurrent caller.
// armTurnCancel returns a loop.RunOptions.ArmTurnCancel closure that registers
// the run's per-turn cancel token in turnCancelReg (RFC BH). The loop invokes it
// at each turn start with that turn's CancelCauseFunc; the returned disarm clears
// the token at the turn boundary. POST /v1/runs/{id}/cancel fires the armed token
// to stop the current turn and park the run.
func (s *Server) armTurnCancel(runID string) func(context.CancelCauseFunc) func() {
	return func(tc context.CancelCauseFunc) func() {
		return s.turnCancelReg.Arm(runID, tc)
	}
}

// armTurnCancelIf returns armTurnCancel(runID) for an interactive run, nil
// otherwise — a non-interactive run stays unarmable so a turn-cancel on it 409s
// (stopping its only turn would terminate it; use whole-run cancel instead).
func (s *Server) armTurnCancelIf(interactive bool, runID string) func(context.CancelCauseFunc) func() {
	if !interactive {
		return nil
	}
	return s.armTurnCancel(runID)
}

// makeSteer wires a run's operator steering queue (PR 2 / interactive
// terminal). It registers the run in the steer registry and returns the
// loop's SteerQueue, the OnSteer callback, the loop's CloseSteerIfEmpty, and a
// deregister func (defer it so even a panic cleans up). OnSteer persists each
// drained instruction as a "user_input" transcript event (so a continuation
// replay rebuilds the conversation) and emits the live EventSteer via the
// run's emit. CloseSteerIfEmpty lets a finishing run refuse a message sent
// after its last read of the queue, so POST /v1/runs/{id}/input answers 404
// instead of acknowledging a message nobody will read. Returns
// (nil, nil, nil, noop) when steering isn't wired (registry nil / no run_id)
// so callers pass nil into RunOptions and the loop's steering path stays off.
func (s *Server) makeSteer(ctx context.Context, runID, agentID, sessionID, userID string, emit func(providers.Event)) (<-chan steer.Message, func(steer.Message), func() bool, func()) {
	return s.makeSteerEntry(ctx, steer.Entry{RunID: runID, AgentID: agentID, SessionID: sessionID, UserID: userID}, emit)
}

// makeSteerEntry is makeSteer for a registry entry the caller shapes (a
// verdict-only one, for a child the Agent tool started).
//
// A verdict-only entry gets no close func: it takes nothing an operator types,
// so nothing sent to it can be lost at its finish, and a verdict that arrives
// late keeps the answer it always had.
func (s *Server) makeSteerEntry(ctx context.Context, entry steer.Entry, emit func(providers.Event)) (<-chan steer.Message, func(steer.Message), func() bool, func()) {
	runID, sessionID, userID := entry.RunID, entry.SessionID, entry.UserID
	if s.steerReg == nil || runID == "" {
		// Nothing can send this run a turn; its identity may still have taken
		// a latch (userScopeLatch), which goes when the run does.
		return nil, nil, nil, func() { s.releaseUserScopeLatch(runID) }
	}
	q, deregQueue := s.steerReg.Register(entry)
	latch := s.userScopeLatch(runID)
	dereg := func() { deregQueue(); s.releaseUserScopeLatch(runID) }
	onSteer := func(m steer.Message) {
		// Before the turn is acted on: its sender may not have been the run's user.
		s.adoptWithheldUserScope(ctx, runID, latch)
		// A steer IS a user turn — a person typing mid-run — so it goes through the
		// same writer as the other four, which is what puts it in the trace index too.
		// It was nearly missed: a grep for the append found three sites and this was
		// the fourth, which is the shape of writer-census bug this project has shipped
		// before.
		s.persistUserInput(ctx, runID, sessionID, tenantFromCtx(ctx), userID, []loop.PromptSegment{{
			Role:    "user",
			Content: steerPersistedContent(m),
		}})
		emit(providers.Event{Type: providers.EventSteer, UserInput: &providers.UserInputEventInfo{
			Text: m.Text, Source: m.Source, SeenAt: time.Now().UTC().Format(time.RFC3339Nano),
		}})
	}
	var closeIfEmpty func() bool
	if !entry.VerdictsOnly {
		closeIfEmpty = func() bool { return s.steerReg.CloseIfEmpty(runID) }
	}
	return q, onSteer, closeIfEmpty, dereg
}

// steerPersistedContent is the stored form of an operator turn: its blocks
// when it was given as blocks, so a replay fences an untrusted-block again
// rather than reading the fenced text back as the person's words.
func steerPersistedContent(m steer.Message) []loop.PromptContentBlock {
	if len(m.Content) == 0 {
		return []loop.PromptContentBlock{{Type: "trusted-text", Text: m.Text}}
	}
	out := make([]loop.PromptContentBlock, 0, len(m.Content))
	for _, b := range m.Content {
		out = append(out, loop.PromptContentBlock{Type: b.Type, Kind: b.Kind, Text: b.Text})
	}
	return out
}

// meta is the run's run-state identity: the emit sees every event that starts
// or ends a wait, so it is where the run-state stream is told of one (see
// holdAfter).
//
// rid + sessionID are passed EXPLICITLY (not read from ctx) because this
// closure is built BEFORE tools.WithRunIdentity is stamped on the loop ctx —
// reading tools.RunIdentity(ctx) here returned the zero value, so every
// directly-invoked run's token_usage rows were attributed to tenant/user/
// agent "" (and a sub-agent's rows got the parent's identity). recordCallUsage
// uses these captured values so attribution matches the run's true identity.
func (s *Server) makeRecordingEmit(ctx context.Context, runID string, rid tools.RunIdentityValue, sessionID string, meta runStateMeta, fwd func(providers.Event)) func(providers.Event) {
	if s.store == nil || runID == "" {
		// Even on the store-less path, multiple concurrent callers
		// could write to fwd in parallel. fwd itself (stream.send)
		// is already mutex-protected for the SSE path, so the bare
		// fwd is safe. A store-only record has nowhere to go without a
		// store, and it must not leak onto the live stream instead.
		return func(ev providers.Event) {
			if ev.Type == providers.EventPromptSnapshot || ev.Type == providers.EventTurnReasoning {
				return
			}
			fwd(ev)
		}
	}
	var mu sync.Mutex
	var usageCallIdx int // RFC AV: per-call ledger row index within this run
	var hold runHold     // the wait the run-state stream was last told of; guarded by mu
	// The agent the run's ledger rows are counted under, for the opt-in agent
	// label of the token metrics: the ledger row names only the agent id.
	usageCtx := lcotel.WithAgentName(ctx, meta.Agent)
	// RFC AW: emit a budget `limit` event at most ONCE per (scope, severity)
	// this run, so neither the soft-at-admission events nor repeated in-flight
	// crossings spam the transcript. emitLimitLocked persists (a "limit" row)
	// + forwards it; the caller must hold mu. Shared by BOTH the incoming
	// EventLimit path (soft-at-admission, routed here) and the recordCallUsage
	// in-flight crossings below, so the dedup set covers both.
	seenLimit := map[string]bool{}
	emitLimitLocked := func(info providers.LimitInfo) {
		// The scope id is in the key so each of a run's workspace bindings
		// warns once (RFC IO §5.1); a tenant's or user's id is one per run.
		key := info.Scope + "|" + info.ScopeID + "|" + info.Severity
		if seenLimit[key] {
			return
		}
		seenLimit[key] = true
		lev := providers.Event{Type: providers.EventLimit, Limit: &info}
		if payload, err := json.Marshal(lev); err == nil {
			if err := s.store.AppendEvent(ctx, runID, string(providers.EventLimit), payload); err != nil {
				slog.Error("store: AppendEvent failed", "run_id", runID, "type", "limit", "err", err)
			}
		}
		fwd(lev)
	}
	thinking := thinkingMask{r: s.redactor} // guarded by mu
	storeThinking := func(text string) {
		if text == "" {
			return
		}
		payload, err := json.Marshal(providers.Event{Type: providers.EventThinking, Text: text})
		if err == nil {
			err = s.appendStreamed(ctx, runID, providers.EventThinking, payload)
		}
		if err != nil {
			slog.Error("store: AppendEvent failed", "run_id", runID, "type", providers.EventThinking, "err", err)
		}
	}
	return func(ev providers.Event) {
		// Track parked (awaiting_input) state for the compaction boundary gate
		// (handleCompactRun's IsParked check). The run is parked when it emits
		// awaiting_input and resumes work on the next steer/text/tool_call. No-op
		// for non-interactive runs (they never emit awaiting_input) and for
		// run_ids not in the steer registry. SetParked takes its own lock.
		if s.steerReg != nil {
			switch ev.Type {
			case providers.EventAwaitingInput, providers.EventAwaitingReview:
				// A held run is at the same clean boundary as one waiting for
				// input, so it may be compacted while it waits.
				s.steerReg.SetParked(runID, true)
				s.steerReg.SetSuggestion(runID, nil) // a new park: the last one's is stale
			case providers.EventSteer, providers.EventText, providers.EventToolCall:
				s.steerReg.SetParked(runID, false)
				s.steerReg.SetSuggestion(runID, nil)
			case providers.EventPromptSuggestion:
				if ps := ev.PromptSuggestion; ps != nil {
					s.steerReg.SetSuggestion(runID, &steer.Suggestion{Text: ps.Text, SinceTurn: ps.SinceTurn})
					// Never stored, so no write wakes a tailing stream for it.
					s.WakeRunTails(runID)
				}
			}
		}
		mu.Lock()
		defer mu.Unlock()
		// Deferred so the transition is published after the event is persisted
		// and forwarded — a subscriber that reacts by reading the run finds it
		// in the state announced — and still under mu, so a wait's start and
		// end reach the stream in the order the run went through them.
		next := holdAfter(hold, ev)
		if !next.sameAnnouncement(hold) {
			defer s.publishHold(meta, next)
		}
		hold = next // kept on a repeat too: the same wait may be a new tool call
		// A model may quote in its reasoning a secret it was shown, so the
		// stored copy is masked as a tool's result is (F32).
		if s.redactor.Enabled() {
			if ev.Type == providers.EventThinking {
				storeThinking(thinking.add(ev.Text))
				fwd(ev)
				return
			}
			if attempts.EndsThinking(ev.Type) {
				storeThinking(thinking.flush())
			}
		}
		if ev.Type == providers.EventTurnReasoning {
			if masked := thinking.takeChanged(); masked && ev.TurnReasoning != nil {
				tr := *ev.TurnReasoning
				tr.Masked, tr.Signature = true, ""
				ev.TurnReasoning = &tr
			}
			if payload, err := json.Marshal(ev); err == nil {
				if err := s.store.AppendEvent(ctx, runID, string(ev.Type), payload); err != nil {
					slog.Error("store: AppendEvent failed", "run_id", runID, "type", ev.Type, "err", err)
				}
			}
			return
		}
		if ev.DiscardsAttempt() {
			thinking.takeChanged() // it was the voided attempt's
		}
		// EventSteer (operator steering, PR 2) is forwarded LIVE only — the
		// runner's OnSteer persists the operator instruction as a separate
		// "user_input" transcript row (the shape replayTranscript rebuilds the
		// conversation from). Persisting the steer Event too would double-write
		// and feed replayTranscript an Event where it expects []PromptSegment.
		if ev.Type == providers.EventSteer {
			fwd(ev)
			return
		}
		// RFC IS D6: a suggestion is live only — never persisted, so never in
		// a snapshot or a replay. A store-tailing stream (an interactive
		// run's, a re-attach) reads it from the steer registry instead.
		if ev.Type == providers.EventPromptSuggestion {
			fwd(ev)
			return
		}
		// RFC X Phase 3: the spawn ledger (spawn_child_started / spawn_child_result)
		// is a STORE-side durability mechanism for reconstructing a parked fan-out
		// parent on resume — the mirror image of EventSteer above. It must NOT reach
		// live SSE/gRPC consumers: it's not a client-facing event, and eventToProto
		// carries no SpawnChild payload (a gRPC client would get a typed-but-empty
		// frame). Persist, don't forward.
		// RFC DI: the prompt snapshot is the same kind of store-side record — the
		// read behind GET /v1/runs/{id}/prompt, not a stream event. Its text
		// passes through the redactor like every other persisted surface.
		if ev.Type == providers.EventPromptSnapshot {
			if ev.PromptSnapshot != nil && s.redactor.Enabled() {
				snap := redactPromptSnapshot(s.redactor, *ev.PromptSnapshot)
				ev.PromptSnapshot = &snap
			}
			if payload, err := json.Marshal(ev); err == nil {
				if err := s.store.AppendEvent(ctx, runID, string(ev.Type), payload); err != nil {
					slog.Error("store: AppendEvent failed", "run_id", runID, "type", ev.Type, "err", err)
				}
			}
			return
		}
		if ev.Type == providers.EventSpawnChildStarted || ev.Type == providers.EventSpawnChildResult || ev.Type == providers.EventSpawnChildRead {
			// A poll-mode child's result row holds what the parent is handed —
			// the copy a tool_result row would hold — so it is masked as that
			// row is. The live table keeps its own copy.
			if sc := ev.SpawnChild; sc != nil && sc.Mode == "poll" && ev.Type == providers.EventSpawnChildResult && s.redactor.Enabled() {
				masked := *sc
				masked.Output, masked.Error = s.redactor.String(sc.Output), s.redactor.String(sc.Error)
				masked.State, masked.Detail = redactJSONMap(s.redactor, sc.State), redactJSONMap(s.redactor, sc.Detail)
				ev.SpawnChild = &masked
			}
			payload, err := json.Marshal(ev)
			if err == nil {
				if err := s.store.AppendEvent(ctx, runID, string(ev.Type), payload); err != nil {
					slog.Error("store: AppendEvent failed", "run_id", runID, "type", ev.Type, "err", err)
				}
			}
			return
		}
		if v := ev.ReviewVerdict; v != nil {
			ev.ReviewVerdict = s.recordVerdict(ctx, runID, *v)
		}
		// RFC AW: a budget `limit` event (soft-at-admission emitted at the run
		// site via this same callback) routes through the dedup + persist +
		// forward helper, so it lands once as a "limit" transcript row.
		if ev.Type == providers.EventLimit && ev.Limit != nil {
			emitLimitLocked(*ev.Limit)
			return
		}
		// RFC AV: append one per-call usage row (which key paid + priced cost).
		// Additive side-effect — the event still persists + forwards through the
		// general path below (it is also stored as a "usage" event, unchanged).
		// RFC AW: recordCallUsage also increments the budget counters and returns
		// any tier this call crossed (in-flight crossing) → emitted after the
		// usage event itself is persisted+forwarded, below.
		var crossings []providers.LimitInfo
		if ev.Type == providers.EventUsage && ev.Usage != nil {
			crossings = s.recordCallUsage(usageCtx, runID, rid, sessionID, usageCallIdx, ev.Usage, runCallPurpose(rid))
			usageCallIdx++
		}
		// F32: redact secrets out of the PERSISTED copy only — the tool_call
		// input and tool_result text are the surfaces where a token inlined on a
		// Bash cmdline / echoed by a tool would otherwise hit the events BLOB
		// (and, downstream, snapshots + the /v1/_events audit API). fwd() below
		// still forwards the ORIGINAL event: the live SSE caller is the trust
		// boundary that already holds the secret, so we don't mangle its stream.
		toStore := ev
		if ev.Type == providers.EventToolCall || ev.Type == providers.EventToolResult {
			if ev.ToolUse != nil {
				tu := *ev.ToolUse // copy so we don't mutate the event fwd() sends
				if s.redactor.Enabled() {
					tu.Input = s.redactor.ToolInput(tu.Input)
				}
				// ALWAYS mask a CredentialDef create's plaintext `value` field,
				// independent of the general redactor toggle: it's a known
				// secret-bearing arg, and the tool-call event is persisted BEFORE
				// the tool runs (so post-hoc value-registration is too late — a
				// deterministic field mask is the timing-safe fix). RFC AR.
				tu.Input = maskCredentialCreateValue(tu.Name, tu.Input)
				toStore.ToolUse = &tu
			}
			if s.redactor.Enabled() {
				toStore.Text = s.redactor.String(ev.Text)
			}
		}
		// ⚠️ THE SAME CONTENT, ONE HOP LATER. A stateful run copies what its tools
		// returned into Σ, and persists the whole Σ, the step's patch and its
		// reasoning on EVERY step — so masking only tool_call / tool_result left
		// the secret in the events BLOB, snapshots and /v1/_events anyway. A
		// resumed run then recovers a Σ with the value masked, which is what a
		// replayed tool_result already carries today.
		if ev.Type == providers.EventContextState && ev.ContextState != nil && s.redactor.Enabled() {
			cs := *ev.ContextState // copy so the live event keeps the original
			cs.Reasoning = s.redactor.String(cs.Reasoning)
			cs.State = redactJSONMap(s.redactor, cs.State)
			cs.Patch = redactJSONMap(s.redactor, cs.Patch)
			toStore.ContextState = &cs
		}
		// The agent's own words for why it evicts a result, which may quote
		// the secret it found there.
		if ev.Type == providers.EventContextEvict && ev.ContextEvict != nil && s.redactor.Enabled() {
			ce := *ev.ContextEvict // copy so the live event keeps the original
			ce.Reason = s.redactor.String(ce.Reason)
			toStore.ContextEvict = &ce
		}
		payload, err := json.Marshal(toStore)
		// A result that hands this run a no-trace sub-agent's answer is
		// stored as a no-trace run's own event is: a marker. The model has it
		// already, and the live stream gets it below.
		if err == nil && ev.ContentNotRetained {
			payload = eventMarker(string(ev.Type), payload)
		} else if err == nil && ev.ContentNotCaptured {
			// Stored as it is, with the mark beside it: a run rebuilt from
			// its transcript (replayTranscript) must not capture it either.
			payload = withNotCapturedMark(payload)
		}
		// A tool's pictures are kept beside the event (never on the live
		// wire), so a rebuilt conversation sends the model the same ones. A
		// no-trace run's marker above keeps nothing, pictures included.
		if err == nil && !ev.ContentNotRetained && len(ev.ToolImages) > 0 {
			payload = withToolImages(payload, ev.ToolImages)
		}
		// Stored or fetched content keeps its label beside the raw text, so
		// a rebuilt conversation fences it for the model as the live run did.
		if err == nil && !ev.ContentNotRetained && ev.UntrustedResult != "" {
			payload = withUntrustedMark(payload, ev.UntrustedResult)
		}
		if err == nil {
			// A streamed delta may be stored a moment after it is forwarded,
			// joined with the next ones; everything else is stored first.
			if err := s.appendStreamed(ctx, runID, ev.Type, payload); err != nil {
				slog.Error("store: AppendEvent failed", "run_id", runID, "type", ev.Type, "err", err)
			}
		}
		fwd(ev)
		// RFC AW: emit any in-flight budget crossing AFTER the usage event it
		// rode in on is persisted+forwarded, still under mu so the transcript
		// order is stable. Dedup'd once-per-(scope,severity) per run.
		for _, info := range crossings {
			emitLimitLocked(info)
		}
	}
}

// appendStreamed stores one event of a run's stream. Text and thinking deltas
// go through the store handle's joining path when it has one.
func (s *Server) appendStreamed(ctx context.Context, runID string, typ providers.EventType, payload []byte) error {
	if typ == providers.EventText || typ == providers.EventThinking {
		if f, ok := s.store.(*traceFilterStore); ok {
			return f.AppendDelta(ctx, runID, string(typ), payload)
		}
	}
	return s.store.AppendEvent(ctx, runID, string(typ), payload)
}

// FlushEventDeltas stores the streamed text still waiting to be joined, of
// every run. Called at shutdown, before the store closes: a run left
// mid-answer is read back by the next boot.
func (s *Server) FlushEventDeltas(ctx context.Context) {
	if f, ok := s.store.(*traceFilterStore); ok {
		f.deltas.EndAll(ctx)
	}
}

// redactJSONMap masks secrets anywhere in a JSON object by redacting its
// serialised form. A map the redactor leaves unchanged is returned as-is. One
// that no longer parses after masking is DROPPED rather than persisted: losing
// a marker costs a resume that state, and falls back to the previous marker,
// while keeping the original would store the secret this exists to remove.
func redactJSONMap(r *redact.Redactor, m map[string]any) map[string]any {
	if len(m) == 0 {
		return m
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	masked := r.Bytes(b)
	if bytes.Equal(masked, b) {
		return m
	}
	var out map[string]any
	if err := json.Unmarshal(masked, &out); err != nil {
		return nil
	}
	return out
}

// recordCallUsage appends one per-call token_usage row (RFC AV): who paid
// (credential source from the driver-stamped Usage), what served it
// (provider/model), the token buckets, and the priced cost. Identity (rid) +
// sessionID are passed EXPLICITLY by the caller (never read from ctx / the
// wire) — makeRecordingEmit is constructed before WithRunIdentity stamps the
// loop ctx, so reading it here would attribute every row to "". A store error
// is logged, not fatal — usage telemetry must never fail a run.
//
// RFC AW: also increments the in-memory token-budget counters for the run's
// (tenant, user) by this call's total tokens and RETURNS the tiers this call
// newly crossed, so makeRecordingEmit can emit a `limit` event. Nil tracker /
// zero tokens → nil.
//
// purpose is what the call was for (a store.UsagePurpose* value). The row
// carries the run's user tier whatever the purpose, and its model tier only
// for the calls that resolve through the agent's routing — the run's own
// turns and gateway calls; a rerank or a summary is served by a model the
// tier did not choose.
func (s *Server) recordCallUsage(ctx context.Context, runID string, rid tools.RunIdentityValue, sessionID string, iteration int, u *providers.Usage, purpose string) []providers.LimitInfo {
	if u == nil {
		return nil
	}
	// RFC DT: every recorded call is also a throughput sample (store or not).
	s.observeCall(runID, u)
	if s.store == nil {
		// No ledger, but a workspace program's budget still counts the
		// call, as appendUsageRow would have charged its row.
		if m := appMeterOf(ctx); m != nil {
			cost, currency := s.priceCall(ctx, rid.TenantID, u.Provider, u.Model, u)
			m.spendRow(store.TokenUsageRow{Purpose: purpose, InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
				CacheCreationTokens: u.CacheCreationTokens, CacheReadTokens: u.CacheReadTokens, Cost: cost, CostCurrency: currency})
		}
		return nil
	}
	source := u.CredentialSource
	if source == "" {
		source = "operator" // no override fired → operator host key paid
	}
	// Attribute a sub-agent's call to its spawn-tree root so a fan-out's cost
	// rolls up to the originating request; empty for a top-level run.
	parentRunID := ""
	if rid.RootRunID != "" && rid.RootRunID != runID {
		parentRunID = rid.RootRunID
	}
	cost, currency := s.priceCall(ctx, rid.TenantID, u.Provider, u.Model, u)
	row := store.TokenUsageRow{
		RunID:               runID,
		SessionID:           sessionID,
		TenantID:            rid.TenantID,
		UserID:              rid.UserID,
		AgentID:             rid.AgentID,
		ParentRunID:         parentRunID,
		Iteration:           iteration,
		Provider:            u.Provider,
		Model:               u.Model,
		CredentialSource:    source,
		CredentialScopeID:   u.CredentialScopeID,
		InputTokens:         u.InputTokens,
		OutputTokens:        u.OutputTokens,
		CacheCreationTokens: u.CacheCreationTokens,
		CacheReadTokens:     u.CacheReadTokens,
		Cost:                cost,
		CostCurrency:        currency,
		TS:                  time.Now(),
		Purpose:             purpose,
		UserTier:            rid.UserTier,
		FunctionKey:         usageFunctionKey(runID, rid),

		// RFC IL: the long-TTL part of the cache writes, priced higher.
		CacheWriteLongTokens: u.CacheCreationLong,

		Origin: usageOrigin(ctx),
	}
	switch purpose {
	case store.UsagePurposeChat, store.UsagePurposeConsolidation, store.UsagePurposeGateway:
		row.Tier = rid.ModelTier
	}
	if tm := u.Timing; tm != nil {
		row.DurationMs, row.TTFTMs, row.LoadMs = tm.DurationMs, tm.TTFTMs, tm.LoadMs
		row.PrefillMs, row.DecodeMs, row.QueueMs = tm.PrefillMs, tm.DecodeMs, tm.QueueMs
	}
	crossed, _ := s.appendUsageRow(ctx, row)
	return crossed
}

// usageFunctionKey is the function key a ledger row charged to runID carries
// (RFC HZ): the caller's parent_context.function_key on that run, which a
// sub-agent inherits from its parent. A call charged to no run (a gateway
// call, an operator route's document job, a summary made for a chat with no
// run) carries none, whatever identity its ctx holds.
func usageFunctionKey(runID string, rid tools.RunIdentityValue) string {
	if runID == "" || rid.ParentContext == nil {
		return ""
	}
	return rid.ParentContext.FunctionKey
}

// appendUsageRow writes one ledger row and counts its tokens against the
// month-to-date budgets of the row's tenant and user, returning the tiers the
// row newly crossed. The budgets are counted even when the write fails: usage
// telemetry must never fail a run, and an unrecorded call still spent tokens.
// The write error is logged and returned for callers that report it.
func (s *Server) appendUsageRow(ctx context.Context, row store.TokenUsageRow) ([]providers.LimitInfo, error) {
	err := s.store.RecordCallUsage(ctx, row)
	if err != nil {
		slog.Error("store: RecordCallUsage failed", "run_id", row.RunID, "iteration", row.Iteration, "err", err)
	} else {
		// The token metrics count what the ledger holds and nothing else, so
		// a dashboard and a usage report agree; a row the store refused is in
		// neither.
		recordUsageMetric(ctx, row)
	}
	// RFC AW: increment the month-to-date budget counters + report any tier this
	// call newly crossed (in-flight crossing). Nil-safe (no-op tracker → nil).
	total := int64(row.InputTokens + row.OutputTokens + row.CacheCreationTokens + row.CacheReadTokens)
	// RFC IO §5.1: a row written under a workspace program's call is also
	// spent from its binding's model budget, written to the ledger or not.
	if m := appMeterOf(ctx); m != nil {
		m.spendRow(row)
	}
	return s.limits.Add(row.TenantID, row.UserID, total), err
}

// recordUsageMetric counts one ledger row in the token and cost metrics.
func recordUsageMetric(ctx context.Context, row store.TokenUsageRow) {
	u := lcotel.UsageRecord{
		Tenant: row.TenantID, Provider: row.Provider, Model: row.Model, Key: row.CredentialSource,
		Input: int64(row.InputTokens), Output: int64(row.OutputTokens),
		CacheRead: int64(row.CacheReadTokens), CacheWrite: int64(row.CacheCreationTokens),
		CostUSD: row.Cost, CostKnown: row.CostCurrency == "USD",
	}
	switch row.Purpose {
	case store.UsagePurposeChat, store.UsagePurposeConsolidation, store.UsagePurposeGateway:
		u.Chat = true
	}
	lcotel.RecordUsage(ctx, u)
}

// SeedLimits loads the RFC AW token-budget counters + ceilings from the store at
// boot. Non-fatal: a seeding error leaves the counters empty (fail-open — a
// budgeting fault must not block the runtime). Called from main.go once the
// store is ready.
func (s *Server) SeedLimits(ctx context.Context) error {
	return s.limits.Seed(ctx)
}

// LimitsTracker exposes the RFC AW token-budget tracker so the gRPC TokenLimit
// RPC can share the identical live month-to-date counters + cache reload the
// HTTP /v1/_limits handler uses (never a parallel counter). Always non-nil
// (http.New builds one via limits.New(st)).
func (s *Server) LimitsTracker() *limits.Tracker {
	return s.limits
}

// writeTokenLimitError writes the RFC AW hard-limit admission refusal as HTTP
// 429 with a structured body naming the tripped scope, so an adapter can branch
// on `code:"token_limit_exceeded"` and surface used/limit. The refusal names
// only the CALLER's own tripped scope (not a cross-tenant oracle).
func writeTokenLimitError(w http.ResponseWriter, info *providers.LimitInfo) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	body := map[string]any{
		"code":     "token_limit_exceeded",
		"error":    info.Message,
		"scope":    info.Scope,
		"scope_id": info.ScopeID,
		"used":     info.Used,
		"limit":    info.Limit,
		"window":   info.Window,
		"message":  info.Message,
	}
	_ = json.NewEncoder(w).Encode(body)
}

// runSummarySource returns the credential source to record on the run summary,
// mirroring the per-call rule (RFC AV): an empty source on a run that actually
// served an iteration (Provider set) means the operator host key paid → report
// "operator", consistent with the ledger rows. A run that never completed an
// iteration (no Provider) leaves it empty (NULL — no key paid).
func runSummarySource(u providers.Usage) string {
	if u.CredentialSource == "" && u.Provider != "" {
		return "operator"
	}
	return u.CredentialSource
}

// priceCall computes a call's money cost (RFC AV, O1: loomcycle owns pricing). A
// provider/gateway-reported cost wins when present; otherwise the table of whoever
// paid prices it (callPricing). An empty returned currency means UNPRICED (model
// absent from the table) — the store persists a NULL cost, distinct from a
// genuine zero (e.g. code-js / mock, which carry a currency).
func (s *Server) priceCall(ctx context.Context, tenant, provider, model string, u *providers.Usage) (float64, string) {
	if u.ProviderReportedCost > 0 {
		cur := u.ProviderCostCurrency
		if cur == "" {
			cur = "USD"
		}
		return u.ProviderReportedCost, cur
	}
	for _, pricing := range s.callPricing(ctx, tenant, u.CredentialSource) {
		if cost, currency, ok := pricing.Cost(provider, model, config.TokenCounts{
			Input: u.InputTokens, Output: u.OutputTokens,
			CacheWrite: u.CacheCreationTokens, CacheWriteLong: u.CacheCreationLong,
			CacheRead: u.CacheReadTokens,
		}); ok {
			return cost, currency
		}
	}
	return 0, "" // unpriced → NULL cost
}

// maskCredentialCreateValue blanks the plaintext `value` field of a CredentialDef
// create tool-call before it is persisted (RFC AR), so an agent that creates a
// credential in-band never leaves the secret in the events BLOB / snapshots /
// audit. Applied UNCONDITIONALLY (not gated on the general redactor toggle): the
// tool-call event is stored before the tool runs, so a deterministic field mask
// — not post-hoc value registration — is the timing-safe fix. Non-credential
// tools pass through unchanged; get/list/delete carry no secret; a credential
// input that won't parse is blanked defensively.
//
// The same mask covers every secret-bearing input field of the credential and
// crypto tools (RFC EP): CredentialDef's key-transfer passphrase and blob, and
// the plaintext the Crypto tool encrypts.
func maskCredentialCreateValue(toolName string, input json.RawMessage) json.RawMessage {
	var fields []string
	switch toolName {
	case "CredentialDef", "credentialdef":
		fields = []string{"value", "passphrase", "blob"}
	case "Crypto", "crypto":
		fields = []string{builtin.CryptoPlaintextField, builtin.CryptoPasswordField}
	default:
		return input
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(input, &m); err != nil {
		return json.RawMessage(`{"_redacted":"credential input"}`)
	}
	// encoding/json matches a field name case-insensitively (Unicode simple
	// folding), so the tool takes "Value" or "OAuth" as well: every key that
	// folds to a secret field is masked, not only the exact spelling.
	masked := false
	for k := range m {
		for _, f := range fields {
			if strings.EqualFold(k, f) {
				m[k] = json.RawMessage(`"[redacted]"`)
				masked = true
			}
		}
		// RFC IM: a static OAuth client's secret rides inside the oauth
		// object (oauth.client.client_secret).
		if strings.EqualFold(k, "oauth") && (toolName == "CredentialDef" || toolName == "credentialdef") {
			if mo := maskOAuthClientSecret(m[k]); string(mo) != string(m[k]) {
				m[k], masked = mo, true
			}
		}
	}
	if !masked {
		return input
	}
	out, err := json.Marshal(m)
	if err != nil {
		return json.RawMessage(`{"_redacted":"credential input"}`)
	}
	return out
}

// maskOAuthClientSecret blanks oauth.client.client_secret in a CredentialDef
// input's oauth object, under any spelling encoding/json folds to those
// names. An object that does not parse is replaced whole.
func maskOAuthClientSecret(raw json.RawMessage) json.RawMessage {
	redacted := json.RawMessage(`{"_redacted":"oauth input"}`)
	if string(raw) == "null" {
		return raw
	}
	var o map[string]json.RawMessage
	if err := json.Unmarshal(raw, &o); err != nil {
		return redacted
	}
	changed := false
	for k, c := range o {
		if !strings.EqualFold(k, "client") || string(c) == "null" {
			continue
		}
		var cm map[string]json.RawMessage
		if err := json.Unmarshal(c, &cm); err != nil {
			return redacted
		}
		hit := false
		for ck := range cm {
			if strings.EqualFold(ck, "client_secret") {
				cm[ck], hit = json.RawMessage(`"[redacted]"`), true
			}
		}
		if !hit {
			continue
		}
		nc, err := json.Marshal(cm)
		if err != nil {
			return redacted
		}
		o[k], changed = nc, true
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(o)
	if err != nil {
		return redacted
	}
	return out
}

// newAtRestRedactor builds the redactor for what the server PERSISTS. It adds
// the signed-URL tier to what the outbound redact context plugin masks: a
// pre-signed URL a tool returns must stay usable for the run that holds it,
// so it is masked only in the stored copy.
func newAtRestRedactor(environ []string) *redact.Redactor {
	return redact.New(secretEnvValues(environ), true).WithSignedURLParams()
}

// liveRunIDs answers, from one snapshot, whether a run id or agent id names
// something in flight on this replica: a run in the cancel registry, or a team
// walk, which is live in the walk table while its members come and go.
func (s *Server) liveRunIDs() func(string) bool {
	live := map[string]bool{}
	for _, e := range s.cancelReg.ListAll() {
		live[e.AgentID], live[e.RunID] = true, true
	}
	for _, id := range s.walks.runIDs() {
		live[id] = true
	}
	delete(live, "")
	return func(id string) bool { return live[id] }
}

// recordRunTraceID stores the trace the run span on ctx records into, so the
// run can be followed to it. Nothing is written when tracing is off or the
// trace unsampled. A failed write costs the link, never the run.
func (s *Server) recordRunTraceID(ctx context.Context, runID string) {
	tid := lcotel.SampledTraceID(ctx)
	if tid == "" || s.store == nil {
		return
	}
	if err := s.store.SetRunTraceID(ctx, runID, tid); err != nil {
		slog.WarnContext(ctx, "otel: recording the run's trace id failed", "run_id", runID, "err", err)
	}
}

// secretEnvValues extracts the VALUES of secret-classified env vars (by name)
// from an environ slice ("NAME=value" entries), for the F32 redactor's exact-
// match tier. Empty values are skipped (nothing to mask).
func secretEnvValues(environ []string) map[string]string {
	return config.SecretEnvValues(environ)
}

// runSubAgent is the SubAgentRunner closure injected into the Agent
// built-in tool. It resolves the named agent through lookup.Agent
// (cfg.Agents → dynamic_agents → agent_def_active), builds a fresh
// session+run for the sub-execution, drives loop.Run with the
// sub-agent's full declared tool set, and returns the FinalText.
//
// Trust model: the sub-agent's `tools` is the SOLE authority on
// its tool surface. Parent and child are both operator-vetted YAML
// definitions; neither widens nor narrows the other. The Agent tool's
// availability to the parent is the gate (a parent without "Agent" in
// its tools cannot call this in the first place).
//
// Sub-runs are persisted as their OWN sessions for replayability. The
// parent's transcript records only the tool_call (with input) and
// tool_result (with the sub's final text); the sub's intermediate
// events are reachable via GET /v1/sessions/{sub-session-id}/transcript.
//
// Concurrency: sub-runs DO NOT acquire a fresh semaphore slot. They run
// inside the parent's slot — the entire run tree counts as one against
// MAX_CONCURRENT_RUNS. This avoids deadlocks at low concurrency caps
// and matches the cost model (a parent's compute budget already covers
// the work it delegates).
//
// Errors propagate as Go errors back to the Agent tool, which surfaces
// them as IsError tool_results to the parent's model rather than
// tearing down the parent run.
// runSubAgent runs a named sub-agent to completion. The second return is the
// child's run row id (RFC X Phase 3) — "" when the run was never created (an
// early resolution/provider error), otherwise the sub-run's id even on failure
// so the parent's spawn ledger can re-find it. (Wired to AgentTool.Run.)
// systemExtra is an EXTRA system segment appended after the agent's own system
// prompt (empty for every caller but a team state — see teamgraph.Handler.
// SystemPrompt). It never replaces the agent's prompt, so an agent's identity
// cannot be overridden by whoever spawns it.
func (s *Server) runSubAgent(ctx context.Context, name string, systemExtra string, prompt string, defID string) (string, map[string]any, string, error) {
	// callerOperatorAuthored false: an ordinary Agent-tool spawn has no caller
	// TEMPLATE — systemExtra is empty — so there is nothing for the widened
	// families to appear in, and false is the safe value for a seam with no
	// author to name.
	return s.runSubAgentWithValues(ctx, name, systemExtra, prompt, defID, nil, nil, false, false)
}

// runAgentToolChild is runSubAgent for a child the Agent tool spawns, inside
// the parent's subagent_start and subagent_stop hooks. They fire in the
// parent's run and decide on its behalf: subagent_start may refuse the child
// (the parent's call gets the reason) or add to its prompt; subagent_stop may
// refuse the result (the parent gets the reason as an error, and can try
// again) or add to it. Sending the child back to revise is agent_stop's, on
// the child's own run.
func (s *Server) runAgentToolChild(ctx context.Context, name, prompt, defID string) (string, map[string]any, string, error) {
	prompt, err := s.subagentStart(ctx, name, prompt)
	if err != nil {
		return "", nil, "", err
	}
	hold := &childHold{name: name, parentEmit: tools.EventEmitter(ctx)}
	out, state, runID, err := s.runSubRun(ctx, name, "", prompt, defID, nil, nil, false, false, hold)
	status := string(store.RunCompleted)
	var cut *builtin.ChildCutError
	switch {
	case errors.As(err, &cut):
		status = string(store.RunCancelled)
	case err != nil:
		status = string(store.RunFailed)
	}
	out, err = s.subagentStop(ctx, name, runID, status, out, err)
	if err != nil {
		return "", nil, runID, err
	}
	return out, state, runID, nil
}

// subagentStart runs the parent's subagent_start hooks for a child it is about
// to start, and returns the child's prompt with what they add, or their
// refusal.
func (s *Server) subagentStart(ctx context.Context, name, prompt string) (string, error) {
	d := s.hookDispatcher
	if d == nil {
		return prompt, nil
	}
	ident := loop.HookIdentity(ctx, tools.AgentName(ctx), loop.IterationOf(ctx))
	start := d.RunGate(ctx, ident, hooks.PhaseSubagentStart, hooks.LifecycleInfo{Subagent: name})
	loop.EmitHookDecisions(tools.EventEmitter(ctx), providers.ToolUse{}, start.Decisions)
	if start.Denied {
		return "", fmt.Errorf("sub-agent %q was not started: %s", name, start.Reason)
	}
	for _, extra := range start.AdditionalContext {
		prompt += "\n\n" + extra
	}
	return prompt, nil
}

// subagentStop runs the parent's subagent_stop hooks on what a child hands
// back — its output, or its error — and returns what reaches the parent. A
// refusal replaces both with the hook's reason.
func (s *Server) subagentStop(ctx context.Context, name, runID, status, out string, runErr error) (string, error) {
	d := s.hookDispatcher
	if d == nil {
		return out, runErr
	}
	ident := loop.HookIdentity(ctx, tools.AgentName(ctx), loop.IterationOf(ctx))
	info := hooks.LifecycleInfo{Subagent: name, SubagentRunID: runID, Status: status, FinalText: out}
	if runErr != nil {
		info.Error = runErr.Error()
	}
	stop := d.RunGate(ctx, ident, hooks.PhaseSubagentStop, info)
	loop.EmitHookDecisions(tools.EventEmitter(ctx), providers.ToolUse{}, stop.Decisions)
	if stop.Denied {
		return "", fmt.Errorf("the result of sub-agent %q was refused: %s", name, stop.Reason)
	}
	if runErr == nil {
		for _, extra := range stop.AdditionalContext {
			out += "\n\n" + extra
		}
	}
	return out, runErr
}

// values resolves ${var.*} / ${now.*} / ${team.*} in the caller's segments, in
// the SAME pass as the {{...}} families. Non-nil only for a team state — see
// teamrun.Prompt.Values for why the map travels instead of finished text.
func (s *Server) runSubAgentWithValues(ctx context.Context, name, systemExtra, prompt, defID string, values, dataSlots map[string]string, systemAuthored, inputAuthored bool) (string, map[string]any, string, error) {
	return s.runSubRun(ctx, name, systemExtra, prompt, defID, values, dataSlots, systemAuthored, inputAuthored, nil)
}

// runSubRun is runSubAgentWithValues, and for a child the Agent tool starts
// (hold non-nil) also what lets an agent_stop hook's hold be ruled on: a
// queue that takes a verdict and nothing else — the parent drives the child,
// so no operator steers or retunes it — and the child's hold reported on the
// parent's stream (childHold). Without the queue such a hold could only end
// the child rejected.
func (s *Server) runSubRun(ctx context.Context, name, systemExtra, prompt, defID string, values, dataSlots map[string]string, systemAuthored, inputAuthored bool, hold *childHold) (string, map[string]any, string, error) {
	observe := func(providers.Event) {}
	if hold != nil {
		observe = hold.observe
	}
	prep, err := s.prepareSubRunValues(ctx, name, nameFromAgentTool, systemExtra, prompt, defID, false, observe, values, dataSlots, systemAuthored, inputAuthored)
	if err != nil {
		return "", nil, "", err
	}
	defer prep.cleanup()
	s.publishRunState(prep.Meta, "running", "", "")
	// The spawn's workspace shares and forks (RFC GW P8, P6) are made now:
	// the child's run exists, and its first turn has not begun. One that
	// cannot be made fails the child before that turn.
	if err := s.spawnWorkspaces(ctx, prep.LoopCtx, prep.RunID, prep.AgentID); err != nil {
		s.finishRunWithCancel(ctx, prep.SteerCtx, prep.RunID, loop.RunResult{}, err, prep.Meta)
		return "", nil, prep.RunID, err
	}
	if hold != nil {
		hold.runID = prep.RunID
		// Verdict-only: makeSteerEntry gives it no close func.
		q, onSteer, _, dereg := s.makeSteerEntry(prep.SteerCtx, steer.Entry{
			RunID: prep.RunID, AgentID: prep.AgentID, SessionID: prep.SessionID, UserID: prep.UserID, VerdictsOnly: true,
		}, prep.Emit)
		defer dereg()
		prep.Opts.SteerQueue, prep.Opts.OnSteer = q, onSteer
		// The spawn's timeout_ms clock stops while the child is held for a
		// verdict; the Agent tool puts it on ctx (nil when unbounded).
		prep.Opts.OnReviewHold = teamrun.HoldObserver(ctx)
	}
	// Nor does that clock run while the child waits for its sub-run slot.
	concurrency.RunSlotFrom(prep.LoopCtx).OnQueue(teamrun.ClockObserver(ctx))
	// The tools that start children say that they wait; this covers one that
	// does not, which would otherwise keep the slot its child needs.
	defer concurrency.LendWhileWaiting(ctx)()
	res, runErr := s.runLoop(prep.LoopCtx, prep.Opts)
	s.finishRunWithCancel(ctx, prep.SteerCtx, prep.RunID, res, runErr, prep.Meta)
	if hold != nil {
		hold.released(terminalStatusOf(prep.SteerCtx, res, runErr))
	}
	// A spawn that asked for its child's outcome gets it here, whatever the
	// end: everything in it is in hand now and gone once this returns.
	if sink := tools.ChildOutcomeSink(ctx); sink != nil {
		*sink = tools.ChildOutcome{
			AgentID: prep.AgentID, RunID: prep.RunID, SessionID: prep.SessionID,
			Status:     string(terminalStatusOf(prep.SteerCtx, res, runErr)),
			StopReason: res.StopReason,
			FinalText:  res.FinalText, Structured: res.Structured, State: res.State,
			Usage: res.Usage,
		}
	}
	if runErr != nil {
		// Wrap with session/run IDs so a developer reading parent logs
		// can locate the sub's transcript directly. The parent agent's
		// model sees the unwrapped error message. agent_id is the v0.4
		// addressable handle, so include it too — the easiest hint for
		// "GET /v1/agents/<this>" debugging.
		return "", nil, prep.RunID, fmt.Errorf("sub-agent %q failed (agent=%s session=%s run=%s): %w",
			name, prep.AgentID, prep.SessionID, prep.RunID, runErr)
	}
	if loop.EndsRejected(res.StopReason) {
		// Ended without an error, but its answer was never accepted (a hook
		// held it and nothing could rule on it here, or nobody ruled in time).
		// Handing it back as output would pass on exactly what was refused.
		return "", nil, prep.RunID, fmt.Errorf("the answer of sub-agent %q was rejected (%s; agent=%s session=%s run=%s)",
			name, res.StopReason, prep.AgentID, prep.SessionID, prep.RunID)
	}
	// Surface the sub agent_id to the parent agent's transcript by
	// prefixing the tool_result text. Parent caller's model sees this
	// and can echo it to the UI. Cheap; unblocks future "cancel only
	// the sub" UX. res.State is the sub-agent's final structured Σ (RFC CR
	// L2 stateful runs; nil otherwise) — the parent receives it as the
	// structured hand-off instead of re-parsing prose (RFC CR D5).
	out := formatSubAgentOutput(prep.AgentID, prep.RunID, res.FinalText)
	if res.StopReason == loop.StopReasonMaxIterations {
		// Recorded completed — the run ended without a fault — but it did not
		// get to finish: its parent is told so, with its last answer beside
		// the error, rather than handed that answer as a result. The output
		// is returned too, for the parent's subagent_stop hooks to read.
		return out, res.State, prep.RunID, &builtin.ChildCappedError{
			Name: name, Limit: iterationLimitOf(prep.Opts), RunID: prep.RunID, Output: out, State: res.State,
		}
	}
	if builtin.UnfinishedStop(res.StopReason) {
		// Recorded completed, but the provider cut its answer at the model's
		// output limit, or stopped it (a refusal, a full context window, a
		// content filter): an empty or half answer handed back as a result
		// read as a success. Its parent is told it was cancelled, with what
		// it wrote beside the error.
		return out, res.State, prep.RunID, &builtin.ChildCutError{Name: name, RunID: prep.RunID, StopReason: res.StopReason, Output: out, State: res.State}
	}
	return out, res.State, prep.RunID, nil
}

// iterationLimitOf is the iteration limit a run's options give it, or 0 for
// a run with none (unbounded iterations; only a runaway backstop applies).
func iterationLimitOf(opts loop.RunOptions) int {
	return iterationLimit(opts.MaxIterations,
		opts.UnboundedIterations || (opts.Provider != nil && opts.Provider.Capabilities().UnboundedIterations),
		opts.Interactive && opts.SteerQueue != nil)
}

// iterationLimit is the limit a run with this max_iterations has: none (0)
// when it is unbounded, or when it is an interactive run that parks for input
// and has no explicit limit — the loop lifts the default for it (a resident
// child) — and the default when a one-shot run names none.
func iterationLimit(maxIterations int, unbounded, parksForInput bool) int {
	switch {
	case unbounded, maxIterations == 0 && parksForInput:
		return 0
	case maxIterations == 0:
		return loop.DefaultMaxIterations
	}
	return maxIterations
}

// startIterationLimit is the limit a run of def starts with, for its record
// (runConfigRecord.IterationLimit): what iterationLimitOf reads off the
// options the same definition, provider and mode build.
func (s *Server) startIterationLimit(def config.AgentDef, provider providers.Provider, interactive bool) int {
	return iterationLimit(def.MaxIterations,
		def.UnboundedIterations || (provider != nil && provider.Capabilities().UnboundedIterations),
		interactive && s.steerReg != nil)
}

// recordedIterationLimit is the limit a run's row records, or 0 when it
// records none.
func recordedIterationLimit(run store.Run) int {
	rec, _ := decodeRunConfig(run.RunConfig)
	return rec.IterationLimit
}

// childHold reports a child's review hold on its parent's stream: "held" at
// each awaiting_review the child emits, and "released" with how it ended once
// it has. A parent waiting in its Agent call on a child that waits on a
// person otherwise looks merely slow — the pending state a person can act on
// (by ruling on the child) was invisible.
type childHold struct {
	name       string
	runID      string // set once the child's run exists, before it runs
	parentEmit func(providers.Event)
	mu         sync.Mutex
	held       bool
}

func (h *childHold) observe(ev providers.Event) {
	if ev.Type != providers.EventAwaitingReview || ev.AwaitingReview == nil || h.parentEmit == nil {
		return
	}
	h.mu.Lock()
	h.held = true
	h.mu.Unlock()
	h.parentEmit(providers.Event{Type: providers.EventSubagentHold, SubagentHold: &providers.SubagentHoldEventInfo{
		Subagent: h.name, SubagentRunID: h.runID, State: providers.SubagentHoldHeld,
		HeldBy: ev.AwaitingReview.HeldBy, Round: ev.AwaitingReview.Round, ExpiresAt: ev.AwaitingReview.ExpiresAt,
	}})
}

// released closes a hold the parent was told of; a child never held reports
// nothing.
func (h *childHold) released(status store.RunStatus) {
	h.mu.Lock()
	held := h.held
	h.mu.Unlock()
	if !held || h.parentEmit == nil {
		return
	}
	h.parentEmit(providers.Event{Type: providers.EventSubagentHold, SubagentHold: &providers.SubagentHoldEventInfo{
		Subagent: h.name, SubagentRunID: h.runID, State: providers.SubagentHoldReleased, Status: string(status),
	}})
}

// runTeamMember runs one team member: runSubAgentWithValues, plus what a
// member needs that an ordinary sub-agent does not (RFC DJ).
//
//   - A steer queue, so the run is REACHABLE while it runs: an operator can
//     steer it, and a verdict can reach it when it is held for review. A
//     sub-agent spawned by the Agent tool has neither, deliberately — its
//     parent agent is the one driving it.
//   - The walk's review arming for this member (teamrun.ReviewArming), read
//     live when the member finishes an answer, so a walk armed mid-wave holds
//     the members that have not finished yet.
//   - Its terminal status, by the same rule its row is written with, so the
//     walk can tell a rejected member from a failed one.
//   - A member that stopped at its iteration limit is an error to the walk,
//     with its answer kept (SpawnResult.Capped); its row stays completed.
//   - A member whose answer was cut at the output limit (max_tokens) is a
//     cancelled member to the walk (builtin.ChildCutError); its row stays
//     completed.
func (s *Server) runTeamMember(ctx context.Context, name string, p teamrun.Prompt, defID string) (teamrun.SpawnResult, error) {
	// A hand-off the state marked untrusted takes the channel a spawn's
	// `untrusted` text takes, with the same bound. Set for none too, so nothing
	// an outer spawn left on ctx can reach this member.
	var untrusted []tools.UntrustedInput
	if n := len(p.Untrusted); n > builtin.MaxSpawnUntrustedBytes {
		return teamrun.SpawnResult{}, fmt.Errorf("sub-agent %q not started: the input handed to its state is %d bytes, over the %d-byte limit for untrusted input (thread_as: untrusted)",
			name, n, builtin.MaxSpawnUntrustedBytes)
	} else if n > 0 {
		untrusted = []tools.UntrustedInput{{Kind: "untrusted", Text: p.Untrusted}}
	}
	ctx = tools.WithSpawnUntrusted(ctx, untrusted)
	// `name` is the team definition's own: "./x" for one of the team's agents,
	// anything else a global agent — never shadowed by a local of that name.
	prep, err := s.prepareSubRunValues(ctx, name, nameFromDefinition, p.System, p.Input, defID, false, func(providers.Event) {}, p.Values, p.DataSlots, p.SystemAuthored, p.InputAuthored)
	if err != nil {
		return teamrun.SpawnResult{}, err
	}
	defer prep.cleanup()
	steerQ, onSteer, closeSteer, deregSteer := s.makeSteer(prep.SteerCtx, prep.RunID, prep.AgentID, prep.SessionID, prep.UserID, prep.Emit)
	defer deregSteer()
	// After its steer entry: whoever watches the walk may take hold of the
	// member as soon as it is announced.
	s.publishRunState(prep.Meta, "running", "", "")
	prep.Opts.SteerQueue, prep.Opts.OnSteer, prep.Opts.CloseSteerIfEmpty = steerQ, onSteer, closeSteer
	if armed := teamrun.ReviewArming(ctx); armed != nil {
		prep.Opts.ReviewNow = s.recordReviewArming(prep.RunID, armed, teamrun.ReviewTTL(ctx))
		// ctx still carries the walk's run id here — the key its breakpoint set
		// is registered under — not the member's own.
		defer s.reviewMembers.add(tools.RunID(ctx), prep.RunID, prep.Opts.ReviewNow)()
	}
	// Read at each hold's start rather than once here: the walk's deadline can
	// change while this member runs, and applies from its next hold.
	prep.Opts.ReviewTTLNow = func() time.Duration { return teamrun.ReviewTTL(ctx) }
	// The state's timeout_ms clock stops while this member is held for a
	// verdict, so a person reviewing it is never raced by the walk.
	prep.Opts.OnReviewHold = teamrun.HoldObserver(ctx)
	// A person may take hold of a member while it works: a retune with
	// interactive parks it at the end of its turn, or now with a turn cancel,
	// until they release it. Its walk waits, with its clock stopped.
	prep.Opts.InteractiveNow = s.interactiveNowFn(prep.RunID, false)
	prep.Opts.IdleTimeoutNow = s.parkTTLNowFn(prep.RunID)
	prep.Opts.OnInputPark = prep.Opts.OnReviewHold
	prep.Opts.ArmTurnCancel = s.armTurnCancel(prep.RunID)
	prep.Opts.AnswerAwaited = true
	concurrency.RunSlotFrom(prep.LoopCtx).OnQueue(teamrun.ClockObserver(ctx))
	defer concurrency.LendWhileWaiting(ctx)() // as in runSubRun
	res, runErr := s.runLoop(prep.LoopCtx, prep.Opts)
	s.finishRunWithCancel(ctx, prep.SteerCtx, prep.RunID, res, runErr, prep.Meta)
	out := teamrun.SpawnResult{RunID: prep.RunID, Status: string(terminalStatusOf(prep.SteerCtx, res, runErr)),
		// The member's own cancel: one that reached it from the walk, or from
		// the state's timeout, has ended ctx too.
		CancelRequested: ctx.Err() == nil && cancel.WasRequested(context.Cause(prep.SteerCtx))}
	if runErr != nil {
		return out, fmt.Errorf("sub-agent %q failed (agent=%s session=%s run=%s): %w",
			name, prep.AgentID, prep.SessionID, prep.RunID, runErr)
	}
	// The answer as the member wrote it, WITHOUT the Agent tool's
	// "[sub-agent agent_id=…]" line. That line tells a parent model which of
	// its tool results came from which child; a walk has no such reader — its
	// envelope entries and sink messages name the member by agent and run id —
	// and the line would otherwise ride into the next state's prompt and into
	// the walk's own result.
	out.Output = res.FinalText
	out.FinalText, out.Structured = res.FinalText, res.Structured
	if res.StopReason == loop.StopReasonMaxIterations {
		// Recorded completed, but it did not get to finish: the walk counts it
		// as it counts a failed member, with an error naming the limit, and
		// keeps its answer where an entry carries one.
		out.Capped = true
		return out, &builtin.ChildCappedError{Name: name, Limit: iterationLimitOf(prep.Opts), RunID: prep.RunID}
	}
	if builtin.UnfinishedStop(res.StopReason) {
		// Recorded completed, but the provider cut its answer at the output
		// limit. The walk treats it as it treats a member cancelled mid-run
		// — an error, status cancelled — rather than threading a cut answer
		// into the next state. The answer stays on the result.
		out.Status = string(store.RunCancelled)
		return out, &builtin.ChildCutError{Name: name, RunID: prep.RunID, StopReason: res.StopReason, Output: res.FinalText}
	}
	return out, nil
}

// recordReviewArming wraps a member's live review arming so the run's own
// record follows it. The arming lives on the walk, not on the run, and a member
// restored after a restart has no walk to ask: with nothing in its record a
// restored hold read as never armed and was approved with no verdict. The TTL
// is recorded beside it so the restored hold keeps its deadline.
//
// Written only when the answer changes, and never for a member that was never
// armed, whose record stays as it was. A failed write is retried on the next
// read rather than failing the run: the record matters only across a restart.
func (s *Server) recordReviewArming(runID string, armed func(context.Context) bool, ttl time.Duration) func(context.Context) bool {
	var (
		mu       sync.Mutex
		recorded *bool
	)
	return func(ctx context.Context) bool {
		v := armed(ctx)
		mu.Lock()
		defer mu.Unlock()
		if (recorded == nil && !v) || (recorded != nil && *recorded == v) {
			return v
		}
		if s.writeReviewRecord(ctx, runID, v, ttl) {
			recorded = &v
		}
		return v
	}
}

// writeReviewRecord sets the run record's review arming and deadline, keeping
// everything else in it.
func (s *Server) writeReviewRecord(ctx context.Context, runID string, armed bool, ttl time.Duration) bool {
	if s.store == nil || runID == "" {
		return false
	}
	_, err := s.updateRunConfig(ctx, runID, func(rec *runConfigRecord, unreadable bool) error {
		if unreadable {
			return errRunConfigUnreadable // overwriting it would lose what it holds
		}
		rec.Review = &armed
		if ttl > 0 {
			rec.ReviewTTLSeconds = int(math.Ceil(ttl.Seconds()))
		}
		return nil
	})
	switch {
	case errors.Is(err, errRunConfigUnreadable):
		return false
	case err != nil:
		slog.Warn("review: could not record the run's arming", "run_id", runID, "err", err)
		return false
	}
	return true
}

// subRunPrep bundles a fully-prepared sub-run ready to enter loop.Run. The
// synchronous path (runSubAgent) and the resident interactive path (RFC BK)
// share this setup so tenant/tool-ceiling/credential/policy wiring has ONE
// source of truth. cleanup() releases the span / pause gate / cancel-registry
// entry / run-cancel func in the SAME order runSubAgent's defers did (LIFO of
// their original registration).
type subRunPrep struct {
	AgentID   string
	SessionID string
	RunID     string
	UserID    string
	TenantID  string
	LoopCtx   context.Context         // pass to loop.Run
	SteerCtx  context.Context         // subRunCtx (the WithCancelCause base); for finishRunWithCancel + makeSteer + cancel wiring
	CancelFn  context.CancelCauseFunc // cancels the sub-run (used by RFC BK close)
	Meta      runStateMeta
	Emit      func(providers.Event) // the recording emit (also set as Opts.OnEvent)
	Opts      loop.RunOptions       // fully built; interactive fields (SteerQueue/OnSteer/Interactive/ArmTurnCancel) left ZERO for the caller to set
	cleanup   func()
}

// composeCallerText resolves a caller's segments and THEN fills their data
// slots. THE ORDER IS THE SECURITY PROPERTY, which is why it is one named
// function rather than two adjacent lines somebody could swap.
//
// Expansion resolves {{...}} under the RUNTIME's authority, ungated by the
// spawned agent's tools or scopes. A data slot's content is attacker-
// influenceable — a Starter's source message is written by whoever can reach
// the channel. Filling slots BEFORE expansion would therefore let a publisher
// synthesise a placeholder and have the runtime execute it: an ungated read
// primitive handed to anyone who can publish. Filling them AFTER makes the
// payload data that happens to contain braces.
//
// The same holds for a team state's hand-off, which is another agent's output.
//
// Both arguments are empty for every spawn outside a team walk, so an ordinary
// assembly is byte-identical to before data slots existed.
func (s *Server) composeCallerText(ctx context.Context, mi memInject, values, dataSlots map[string]string, system, user string, systemAuthored, inputAuthored bool) (string, string) {
	system, user = s.expandCallerSegments(ctx, mi, values, system, user, systemAuthored, inputAuthored)
	return applyDataSlots(system, systemDataSlots(dataSlots)), applyDataSlots(user, dataSlots)
}

// systemDataSlots is the slots the SYSTEM segment may be filled from: all of
// them except a team state's hand-off, which is another agent's output and
// belongs in the user segment only.
//
// Validation refuses the marker in a `system_prompt`, but that reads the text
// as written. This holds for what validation cannot see — a definition stored
// before the refusal existed, or a marker that arrives inside a document the
// system prompt inlines — where the marker stays as literal text instead.
func systemDataSlots(slots map[string]string) map[string]string {
	if _, ok := slots[teamrun.ThreadedOutputSlot]; !ok {
		return slots
	}
	out := make(map[string]string, len(slots))
	for marker, content := range slots {
		if marker != teamrun.ThreadedOutputSlot {
			out[marker] = content
		}
	}
	return out
}

// applyDataSlots substitutes literal slot markers with their content, once,
// with no rescanning of what it wrote — plain replacement, deliberately not a
// regex and deliberately not the expander.
//
// It runs AFTER placeholder expansion, which is the whole point: see the call
// site. Order is not significant between slots because each marker is a fixed
// literal that no other slot's content can produce a second copy of — the
// markers are reserved, and an operator writing one into a prompt of a state
// that fills no slots simply gets it back unchanged.
func applyDataSlots(text string, slots map[string]string) string {
	if text == "" || len(slots) == 0 {
		return text
	}
	for marker, content := range slots {
		text = strings.ReplaceAll(text, marker, content)
	}
	return text
}

// composeSubRunSegments builds a sub-run's input segments: the agent's own
// system_prompt (with cache_control), then an optional caller-supplied system
// segment, then the prompt as the first user message. Mirrors the shape of
// /v1/runs.
//
// systemExtra APPENDS rather than replaces. A team state uses it to say what
// this node's agent is doing HERE while the AgentDef keeps saying what it IS,
// which is what lets one AgentDef serve N differently-roled states without a
// clone per role — and it means a spawning caller can never override the
// identity of the agent it spawns.
//
// The extra segment is deliberately NOT Cacheable. The agent's base prompt
// above keeps its cache_control, so N states sharing an agent still hit ONE
// cached prefix; marking this varying segment cacheable would move the cache
// breakpoint past per-node text and defeat that. The prompt-cache saving is the
// second half of the argument for not cloning an agent per role, so it is a
// property worth pinning rather than a detail.
//
// Both system segments are trusted-text: each is operator-authored, the
// AgentDef's prompt and the team definition's alike. Interpolating untrusted
// content INTO either is a separate concern handled where that content enters,
// not here.
//
// Pure, so the segment shape is unit-testable without a server.
func composeSubRunSegments(agentSystemPrompt, systemExtra, prompt string) []loop.PromptSegment {
	var segs []loop.PromptSegment
	if agentSystemPrompt != "" {
		segs = append(segs, loop.PromptSegment{
			Role: "system",
			Content: []loop.PromptContentBlock{{
				Type:      "trusted-text",
				Text:      agentSystemPrompt,
				Cacheable: true,
			}},
		})
	}
	if systemExtra != "" {
		segs = append(segs, loop.PromptSegment{
			Role: "system",
			Content: []loop.PromptContentBlock{{
				Type: "trusted-text",
				Text: systemExtra,
			}},
		})
	}
	return append(segs, loop.PromptSegment{
		Role: "user",
		Content: []loop.PromptContentBlock{{
			Type: "trusted-text",
			Text: prompt,
		}},
	})
}

// withUntrustedBlocks appends a spawn's untrusted inputs to the sub-run's user
// segment as untrusted-block content, in order, after the prompt. The loop
// fences each one (loop.FlattenContent) on the first call and again on every
// replay, because the segments are what the run's first user_input event
// stores.
func withUntrustedBlocks(segs []loop.PromptSegment, in []tools.UntrustedInput) []loop.PromptSegment {
	if len(in) == 0 || len(segs) == 0 {
		return segs
	}
	user := &segs[len(segs)-1] // composeSubRunSegments ends with the user segment
	// A team state may hand over untrusted text with no prompt of its own. The
	// empty block would say nothing, and some providers refuse one.
	if len(user.Content) == 1 && user.Content[0].Text == "" {
		user.Content = nil
	}
	for _, u := range in {
		user.Content = append(user.Content, loop.PromptContentBlock{Type: "untrusted-block", Kind: u.Kind, Text: u.Text})
	}
	return segs
}

// prepareSubRun does all sub-run setup shared by the synchronous spawn path and
// the resident interactive path. fwd is the recording emit's forward sink (the
// sync path passes a no-op; the interactive path passes a turn-capturer).
// interactive=true marks the child a resident interactive run (its retention
// admission, its spawn record and its iteration limit differ) — everything else
// is identical.
func (s *Server) prepareSubRun(ctx context.Context, name, systemExtra, prompt, defID string, interactive bool, fwd func(providers.Event)) (*subRunPrep, error) {
	return s.prepareSubRunValues(ctx, name, nameFromAgentTool, systemExtra, prompt, defID, interactive, fwd, nil, nil, false, false)
}

// stripOperatorPlane takes an operator plane's own authority off the ctx a
// child run is built from. The HTTP, gRPC and MCP substrate surfaces stamp it
// for their CALLER's off-run call; when that call starts runs — a TeamDef
// op=run walk spawns its members from the plane's ctx — each run is a model
// acting, and must not inherit the operator's markers: an AgentDef it wrote was
// recorded operator-authored, it could create schedules, webhooks and A2A defs
// under "any", grant those scopes onward, and, in open mode, held operator
// authority outright.
//
// No run path grants any of these def policies from an agent's definition, so
// the zero value is what every other run holds. What a run does hold (AgentDef,
// Memory, Channel and the rest) is restamped from the child's own definition in
// prepareSubRunValues; TestPrepareSubRun_EveryOperatorPlaneSetterIsReplacedForTheChild
// holds the two lists together.
func stripOperatorPlane(ctx context.Context) context.Context {
	ctx = tools.WithCallerTier(ctx, tools.TierRun)
	ctx = tools.WithoutUnauthenticatedOperator(ctx)
	ctx = tools.WithScheduleDefPolicy(ctx, tools.ScheduleDefPolicyValue{})
	ctx = tools.WithA2AServerCardDefPolicy(ctx, tools.A2AServerCardDefPolicyValue{})
	ctx = tools.WithA2AAgentDefPolicy(ctx, tools.A2AAgentDefPolicyValue{})
	ctx = tools.WithWebhookDefPolicy(ctx, tools.WebhookDefPolicyValue{})
	ctx = tools.WithMemoryBackendDefPolicy(ctx, tools.MemoryBackendDefPolicyValue{})
	ctx = tools.WithDocumentSourceDefPolicy(ctx, tools.DocumentSourceDefPolicyValue{})
	ctx = tools.WithOperatorTokenDefPolicy(ctx, tools.OperatorTokenDefPolicyValue{})
	return ctx
}

// prepareSubRunValues is prepareSubRun with a team state's prompt values. src
// is who wrote `name` — a state of a team definition, or a model through the
// Agent tool — which decides how it may resolve inside a team.
//
// prepareSubRunValues drives the steps of a sub-run start (subrun_values.go)
// in this order:
//
//	strip > resolve > budget > admit > overrides > policy > model >
//	identity > rows > run ctx > prompt > hosts > persist > child ctx > options
//
// Several positions are rules, not taste, and
// TestPrepareSubRun_StepsRunInTheirSecurityOrder pins them:
//   - the operator plane's own authority is stripped first (strip), so nothing
//     after it, the child's prompt assembly included, runs with the authority
//     of an operator plane that started the tree;
//   - a tree over its hard budget (budget), a no-trace or override refusal
//     (admit) and a spawn the originating caller's ACL refuses (policy) all
//     come before the run row is written (rows), so a refused spawn leaves
//     nothing behind;
//   - the parent's overrides settle the child's definition (overrides) before
//     its policy is decided from it (policy) and before its model is resolved
//     (model), so a model the child inherits is the one it runs on;
//   - the child's policy comes from Inherit over the parent's (policy): its
//     host list is the parent's and only narrows, never widens, the operator's
//     floor, and the run record keeps that list (filled in at policy,
//     written at rows);
//   - the spawning run's walk, wave, board, outcome and hook-granted host
//     stamps are cleared from the child's execution ctx (run ctx) before the
//     child's own ctx is built on it (child ctx);
//   - the parent's ACL removes tools from the child's set (prompt) before the
//     memory injection and the system prompt read it, and the host narrowing
//     (hosts) runs on that narrowed set and builds the child's dispatcher
//     from its result, so the dispatcher never holds an un-narrowed tool;
//   - the child's identity carries the parent's tenant, user, user tier,
//     operator-key restriction, isolation and credential scope unchanged
//     (identity, and the run identity on its ctx at child ctx): a child never
//     resolves a credential more widely than its parent;
//   - the child's policy, decided again with its own tools and core blocks,
//     REPLACES the parent's on its ctx (child ctx): whatever the parent held
//     reaches the child only where Inherit says it does.
//
// The guarded defers (prepOK) stay here: a step's cleanup must outlive the
// step, and the caller owns the teardown once prepOK flips (prep.cleanup).
func (s *Server) prepareSubRunValues(ctx context.Context, name string, src nameSource, systemExtra, prompt, defID string, interactive bool, fwd func(providers.Event), values, dataSlots map[string]string, systemAuthored, inputAuthored bool) (*subRunPrep, error) {
	s.runPhase("subrun.strip")
	// First, so nothing below — the child's prompt assembly included — runs
	// with the authority of an operator plane that started this tree.
	ctx = stripOperatorPlane(ctx)
	tenant := tenantFromCtx(ctx)
	def, name, err := s.resolveSubRunAgent(ctx, tenant, name, src, defID)
	if err != nil {
		return nil, err
	}

	// Read parent's identity from ctx to inherit user_id, tenant, user_tier, and
	// the RFC AX operator-key restriction, and to pin parent_agent_id on the
	// sub-run. tools.RunIdentity returns zero value if the parent didn't set it —
	// sub-agents spawned from callers that didn't supply user_id naturally
	// inherit empty. v0.8.2: reading user_tier from ctx keeps the same tier
	// policy + fallback posture applied to the whole sub-run tree.
	ctx, parentIdentity := s.parentForChild(ctx)
	parentTier := parentIdentity.UserTier
	s.runPhase("subrun.budget")
	// Strict budgets: a tree whose (tenant, user) is over a hard budget starts
	// no more sub-agents. The parent gets it as the spawn's error and decides
	// what to do; before anything is resolved or written for the child.
	if err := s.strictBudgetCheck(parentIdentity.TenantID, parentIdentity.UserID); err != nil {
		return nil, fmt.Errorf("sub-agent %q: %w", name, err)
	}
	// No child for a deleted, disabled or erased user (registerSubRunCancel
	// checks again once it is registered).
	if err := s.refuseRemovedOwner(ctx, parentIdentity.TenantID, parentIdentity.UserID); err != nil {
		return nil, fmt.Errorf("sub-agent %q: %w", name, err)
	}

	// A sub-agent takes no provider slot here. Every model call it makes takes
	// one in its provider's call lane, like its parent's: a fan-out parent and
	// its same-provider children are all counted against max_concurrent, and a
	// parent awaiting a child holds nothing the child could queue behind. The
	// whole run tree still takes ONE global slot (the parent's) — sub-runs
	// never touch s.sem, only s.subRuns while that is capped (withSubRunSlot).
	//
	// prepOK guards the acquired-resource cleanups below. On any early-error
	// return prepOK is still false, so each guarded defer fires (no leaked
	// span / registry entry / cancel func). On success prepOK flips true right
	// before the return, so NONE of the guarded defers fire: the caller owns
	// teardown via prep.cleanup().
	prepOK := false

	// Generate a fresh agent_id for the sub-run. Always generated;
	// callers can't override (the sub is loomcycle-controlled).
	subAgentID := newAgentID()

	// What the parent's run holds, and what this spawn asked for (its
	// compaction override, its ledger index): the child's policy is decided
	// from it by Inherit, below.
	parentPolicy := tools.PolicyOf(ctx)
	subRetention, err := s.admitSubRun(ctx, tenant, name, src, def, interactive, parentPolicy)
	if err != nil {
		return nil, err
	}
	subRunCfg := subRunConfigOf(ctx, def)
	s.runPhase("subrun.overrides")
	// RFC DC P5 / D9: a child inherits the parent's overrides only when it is
	// the SAME DEFINITION. Across definitions the parent's model may not even be
	// one this agent is allowed — and a cheap summariser child silently
	// inheriting a frontier model is a cost decision nobody made.
	//
	// Identity is the substrate def_id, falling back to the agent NAME for
	// static (yaml) agents, which have no def row.
	def, subRunCfg = s.inheritOverridesForChild(ctx, def, subRunCfg, defID, name)
	ctx, childGrant, childPolicy, err := s.decideSubRunPolicy(ctx, name, def, interactive, parentPolicy, subRunCfg)
	if err != nil {
		return nil, err
	}
	recordInheritedPolicy(ctx, &subRunCfg, parentPolicy.CeilingFor(childGrant.Own), childPolicy)
	s.runPhase("subrun.model")
	// Route through resolveAgentDef so an overlay's Model/Tier/Provider/
	// Effort actually take effect — resolved AFTER the inheritance above, so a
	// model, tier or routing block the child inherits is the one it runs on. resolveAgent re-reads cfg.Agents and
	// would silently discard the fork's values. RFC AX: a child INHERITS the
	// parent's operator-key restriction — it can't escape by spawning, so
	// credential-aware routing applies to the sub-run too.
	providerID, model, effort, err := s.resolveAgentDef(withRunStart(ctx), def, parentIdentity.TenantID, parentIdentity.UserID, name, parentTier, parentIdentity.OperatorKeyRestricted)
	if err != nil {
		return nil, fmt.Errorf("resolve sub-agent %q model: %w", name, err)
	}
	provider, err := s.subRunProvider(ctx, parentIdentity.TenantID, providerID, name, def, interactive, &subRunCfg)
	if err != nil {
		return nil, err
	}
	// RFC IK: what the parent lends the child, decided now from the parent's
	// own spawn: list and credentials, and fixed for the child's life.
	credLend, err := s.childCredentialLend(ctx, parentIdentity, parentPolicy, src, name)
	if err != nil {
		return nil, err
	}
	s.runPhase("subrun.identity")

	// Sub-run gets its OWN session, under the PARENT's tenant (RFC L). The
	// session row's tenant_id must match the run's (subIdentity.TenantID below) —
	// they're created together in openOrCreateSessionAndRun — or the tenant-gated
	// reads (transcript / continuation via s.tenantStore) 404 the sub-agent
	// session for its own tenant operator while the run is still visible.
	subIdentity := store.RunIdentity{
		AgentID:       subAgentID,
		ParentAgentID: parentIdentity.AgentID,
		ReplicaID:     s.replicaID,
		ParentRunID:   tools.RunID(ctx),
		// ctx is still the PARENT's here (the child's id replaces it on subCtx
		// below), so ParentRunID is the spawning run. It is the only
		// unambiguous edge of the run tree: an agent id is reused by every run
		// of that agent. Cancel still cascades through parent_agent_id.
		UserID:     parentIdentity.UserID,
		TenantID:   parentIdentity.TenantID, // RFC L: sub-runs inherit the parent's authoritative tenant
		UserTier:   parentIdentity.UserTier, // v0.8.2: same user_tier across the sub-run tree
		AgentDefID: defID,                   // v0.8.5: pin defID on the sub-run for evaluation denormalisation
		Model:      model,                   // resolved model — written at create so the UI sees it during the run
		// v0.12.x: the root's opaque tracking lineage flows UNCHANGED to
		// every descendant (Clone so child + parent don't alias). This is
		// the propagation seam — remove it and child run rows lose their
		// link back to the user-initiated request.
		ParentContext: parentIdentity.ParentContext.Clone(),
		// RFC AX: a child INHERITS the parent's operator-key restriction — it
		// cannot escape by spawning. Persisted so a resumed sub-run keeps it.
		OperatorKeyRestricted: parentIdentity.OperatorKeyRestricted,
		// RFC BX P2b: a child INHERITS the parent's isolation confinement — it
		// cannot escape by spawning. Persisted so a resumed sub-run keeps it.
		Isolated: parentIdentity.Isolated,
		// Inherited (subRID below); persisted so a resumed sub-run keeps it.
		CredentialsNoUserScope: parentIdentity.NoUserScope(),
		// RFC IK: persisted so resume and snapshot restore keep it.
		CredentialLend: credLend,
		// Copied from the parent's own flag, never from NoUserScope().
		LendEligible: parentIdentity.LendEligible,
		// A child of a no-trace run is no-trace, whatever its own agent says:
		// the parent's content reaches it as its prompt.
		Retention: subRetention,
		RunConfig: subRunCfg.marshal(),
		// A poll-mode child was handed to its parent under this id before
		// its run existed; "" (every other sub-run) lets the store mint one.
		ID: tools.ChildRunID(ctx),
	}
	stampSubRunLineage(ctx, &subIdentity)
	s.runPhase("subrun.rows")
	subSessionID, subRunID, err := s.openOrCreateSessionAndRun(ctx, "", name, parentIdentity.TenantID, parentIdentity.UserID, subIdentity)
	if err != nil {
		return nil, fmt.Errorf("create sub-session for %q: %w", name, err)
	}
	s.recordSpawnChildStarted(ctx, parentPolicy, subRunID, name)
	s.runPhase("subrun.run_ctx")
	// Register the sub-run in the cancel registry so a parent-cancel
	// can cascade through. Sub uses parent's runCtx (passed in via
	// ctx) — a parent ctx-cancel already tears down the sub-loop, but
	// the registry entry lets the cascade walk in Cancel() find this
	// sub explicitly (belt-and-braces against grandchild races).
	subRunCtx, subCancelFn := context.WithCancelCause(ctx)
	subRunCtx = clearSpawnerStamps(subRunCtx, subIdentity)
	defer func() {
		if !prepOK {
			subCancelFn(nil)
		}
	}()
	releaseCancel := s.registerSubRunCancel(subAgentID, subRunID, subSessionID, parentIdentity, subCancelFn)
	defer func() {
		if !prepOK {
			releaseCancel()
		}
	}()
	subRunCtx, subRunSpan := s.startSubRunSpan(subRunCtx, def, name, subRunID, subAgentID, subSessionID, parentIdentity, subIdentity.Retention == retentionmode.None)
	defer func() {
		if !prepOK {
			subRunSpan.End()
		}
	}()

	subMeta := subRunStateMeta(ctx, subRunID, subAgentID, name, parentIdentity, subRunSpan, subIdentity)
	sp := s.buildSubRunPrompt(ctx, def, name, parentIdentity, parentPolicy, values, dataSlots, systemExtra, prompt, systemAuthored, inputAuthored)
	def, promptProv, subTools, subACLRemoved, coreBlocks, segs := sp.def, sp.promptProv, sp.tools, sp.aclRemoved, sp.coreBlocks, sp.segs
	subTools, subDispatcher := s.narrowSubRunHosts(subTools, childPolicy, childPolicy.ToolModes)

	s.persistSubRunInput(ctx, subRunID, segs, def, defID, promptProv)

	// The sub-run's own identity — hoisted so its recording emit attributes
	// usage to the SUB (tenant/user/agent/session), not the parent, and
	// WithRunIdentity below stamps the identical value onto subCtx.
	subLatch := s.userScopeLatch(subRunID)
	defer func() {
		if !prepOK {
			s.releaseUserScopeLatch(subRunID)
		}
	}()
	subRID := subRunIdentityValue(parentIdentity, def, subAgentID, subSessionID, defID, store.RunWalkID(subIdentity.ParentContext), subLatch, subRetention)
	subRID.CredentialLend = credLend
	subEmit := s.startSubRunEmit(ctx, subRunID, subRID, subSessionID, subMeta, fwd, sp.mcpFailed)

	// Sub-run gets ITS OWN agent tools attached to ctx — the parent's
	// tool list does not leak to the child (and vice versa). This
	// matches the trust model: each agent's tools is its own
	// authority for any subset checks done inside its run.
	//
	// The sub's run identity is also threaded through ctx so a
	// recursive Agent tool call from this sub picks up the right
	// parent_agent_id (= subAgentID).
	subCtx := tools.WithRunIdentity(subRunCtx, subRID)
	// The parent's slot is not the child's to lend: it has its own, or none.
	subCtx, releaseCancel = s.withSubRunSlot(subCtx, subIdentity, releaseCancel)
	subCtx = tools.WithAgentName(subCtx, name)
	subCtx, childPolicy = s.stampChildRunCtx(subCtx, childGrant, parentPolicy, subTools, subACLRemoved, coreBlocks, subRunID, subEmit, def, name, subDispatcher)

	subHeartbeat := s.makeHeartbeat(subRunID)

	// Cooperative pause quiesce (RFC X / F41): a sub-agent parks at its own
	// boundary while paused (so a fan-out tree quiesces). NOT admission-gated —
	// it's a child of an already-admitted run, not new top-level work.
	subGate, deregSubGate := s.newPauseGate(subRunID, subRetention == retentionmode.None)
	defer func() {
		if !prepOK {
			deregSubGate()
		}
	}()
	// RFC X Phase 3: expose the gate so a NESTED fan-out parent (a sub-agent
	// that itself parallel_spawns) can park mid-tool-call too.
	subCtx = tools.WithPauseGate(subCtx, subGate)

	s.runPhase("subrun.options")
	// nil routing: inheritance is RFC DC P5. A child resolves from its own
	// definition today, which is what it did before this phase.
	// The run's tenant, not the principal's, which an admin's may differ from.
	fbPolicy, fbReResolve := s.fallbackForRun(ctx, parentIdentity.TenantID, parentIdentity.UserID, name, parentTier, parentIdentity.OperatorKeyRestricted, nil)
	// Its own record of the keys it calls with, not its parent's.
	loopCtx := s.withRunCredentials(subCtx)
	subKeys := &runKeys{ctx: loopCtx, tenantID: subIdentity.TenantID, agentName: name, userID: subIdentity.UserID}
	opts := loop.RunOptions{
		Provider:            provider,
		Model:               model,
		PriceCall:           s.priceCallFor(ctx, parentIdentity.TenantID),
		Tools:               builtin.ContextToolForRun(subTools, childPolicy.Context),
		Dispatcher:          subDispatcher,
		Segments:            segs,
		OnEvent:             subEmit,
		OnHeartbeat:         subHeartbeat,
		PauseGate:           subGate,
		BudgetGate:          s.budgetGate(subIdentity.TenantID, subIdentity.UserID),
		ChargeEstimate:      s.estimateCharger(ctx, subRunID, subRID),
		MaxTokens:           def.MaxTokens,        // 0 → driver default
		MaxContextTokens:    def.MaxContextTokens, // RFC CJ; 0 → provider/driver default
		MaxIterations:       def.MaxIterations,    // 0 → loop default (16)
		UnboundedIterations: def.UnboundedIterations,
		Effort:              effort,
		MarkStalled:         s.markStalledFn(subKeys),
		ObserveCall:         s.callObserver(subRunID),
		MarkRateLimited:     s.markRateLimitedFn(parentTier, subKeys),
		ClearStall:          s.clearStallFn(subKeys),
		AgentName:           name,
		CodeBody:            def.Code, // inline code-js body (RFC J); "" → FS fallback
		// A code-js sub-agent's wall-clock budget is its OWN per-agent
		// run_timeout_seconds — a spawn has no ad-hoc per-run knob, so
		// per-agent is the sole source (== pickRunTimeout(0, def...)). Without
		// this, the 4th run-creation site falls back to the global default,
		// dropping the budget for the fan-out orchestrator case the per-agent
		// override exists to serve.
		RunTimeoutSeconds: def.RunTimeoutSeconds,
		// Sub-agents use their OWN def's sampling (no per-spawn override yet —
		// a breeder varies temperature by FORKING a def, then spawning it).
		Sampling:               def.Sampling,
		ToolChoice:             def.ToolChoice,
		OutputFormat:           def.OutputFormat,
		Compaction:             childPolicy.Compaction,
		PromptCache:            childPolicy.PromptCache, // RFC IL: inherited like compaction
		Context:                childPolicy.Context,     // RFC CR: inherited layered-context policy
		ContextPlugins:         s.contextPlugins,        // RFC Z runtime-wide chain (sub-agents included; code-js exempt in the loop)
		UserTier:               parentTier,
		FallbackPolicy:         fbPolicy,
		ReResolve:              fbReResolve,
		MoveForQueue:           s.queueMoveFn(def, subRunCfg.Routing, subRunID, parentIdentity.TenantID, parentIdentity.UserID, name, parentTier, parentIdentity.OperatorKeyRestricted),
		Hooks:                  s.hookDispatcher,
		MaxSameProviderRetries: s.retryAttemptsForAgent(ctx, parentIdentity.TenantID, def, parentTier),
		// A sub-agent's workspaces are its own run's: it is told of them.
		WorkspaceNote: s.workspaceNoteFor(subRunID),
	}
	// A refusal of the operator's own key: the provider leaves routing if its probe agrees.
	opts.ReportOperatorKeyRefusal = s.operatorKeyRefusalFn()

	cleanup := s.subRunCleanup(subRunID, releaseCancel, deregSubGate, subRunSpan, subCancelFn)

	prepOK = true
	return &subRunPrep{
		AgentID:   subAgentID,
		SessionID: subSessionID,
		RunID:     subRunID,
		UserID:    parentIdentity.UserID,
		TenantID:  parentIdentity.TenantID,
		LoopCtx:   loopCtx,
		SteerCtx:  subRunCtx,
		CancelFn:  subCancelFn,
		Meta:      subMeta,
		Emit:      subEmit,
		Opts:      opts,
		cleanup:   cleanup,
	}, nil
}

// agentResponse is the JSON shape returned by GET /v1/agents/{id} and
// each entry in GET /v1/users/{user_id}/agents. Mirrors store.Run plus
// a flag distinguishing live (still in the cancel registry) from
// terminated.
//
// The response intentionally avoids exposing internal fields like
// loomcycle's session_id when the caller didn't already know it; we
// include it because the same caller almost always has the session_id
// from the original SSE stream and surfacing it here keeps things
// debug-friendly.
type agentResponse struct {
	AgentID   string `json:"agent_id"`
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
	// Agent is the YAML-declared agent name (e.g. "qa-agent",
	// "company-researcher"). Surfaced from the parent session via
	// SQL JOIN so consumers don't have to fetch the session row
	// separately. Empty when the session row is missing (manual
	// pruning / very-old data).
	Agent         string `json:"agent,omitempty"`
	UserID        string `json:"user_id,omitempty"`
	ParentAgentID string `json:"parent_agent_id,omitempty"`
	ParentRunID   string `json:"parent_run_id,omitempty"` // the run that spawned this one; empty for a top-level run
	// RootRunID is the run at the top of this one's spawn tree, the run itself
	// when it is top-level. Single-run reads only; absent when the tree's rows
	// are gone and the root cannot be told.
	RootRunID   string          `json:"root_run_id,omitempty"`
	Status      store.RunStatus `json:"status"`
	StartedAt   time.Time       `json:"started_at"`
	CompletedAt *time.Time      `json:"completed_at,omitempty"`
	StopReason  string          `json:"stop_reason,omitempty"`
	// Retention is "none" for a no-trace run: its transcript holds markers
	// and its result reads "content not retained". Absent otherwise.
	Retention string `json:"retention,omitempty"`
	// TraceID is the OpenTelemetry trace the run was recorded in; absent when
	// tracing was off or the trace unsampled.
	TraceID         string             `json:"trace_id,omitempty"`
	Error           string             `json:"error,omitempty"`
	Usage           agentResponseUsage `json:"usage"`
	LastHeartbeatAt *time.Time         `json:"last_heartbeat_at,omitempty"`
	Live            bool               `json:"live"`
	// Interactive marks a persistent interactive run (started with
	// interactive:true; parks at end_turn for operator steering). Surfaced
	// from runs.interactive so the Web UI can tag interactive runs and list
	// re-attachable interactive sessions. Omitted for ordinary runs.
	Interactive bool `json:"interactive,omitempty"`
	// v0.8.21 awaited-state surface — what the running agent is
	// currently blocked on. Empty for non-running rows AND for
	// running rows where the agent is making progress (no
	// unresolved Channel.subscribe / Interruption.ask). Two-field
	// shape avoids encoding a parser into the wire:
	//   AwaitedState = "" | "channel" | "interrupted" | "review" | "input" | "children"
	//   AwaitedOn    = channel name (when state=channel),
	//                  interruption kind (when state=interrupted),
	//                  the agent_stop hook holding a review (state=review) or
	//                  the background child run ids (state=children)
	AwaitedState string `json:"awaited_state,omitempty"`
	AwaitedOn    string `json:"awaited_on,omitempty"`
	// HeldReview is the answer a run held for review (awaited_state "review")
	// waits for a verdict on. Single-run read only, like Result, which a held
	// run does not have yet: its answer is not accepted.
	HeldReview *connector.HeldReview `json:"held_review,omitempty"`
	// TeamProgress is, on a team walk's run, the state it is in and how much of
	// its loop limits it has used. Single-run read only.
	TeamProgress *providers.TeamProgressInfo `json:"team_progress,omitempty"`
	// Team and Terminal are a walk's team and the end state it reached. Set by
	// the listing of walks.
	Team     string `json:"team,omitempty"`
	Terminal string `json:"terminal,omitempty"`
	// NeedsPerson is, on a team walk's run, which runs in the walk wait for a
	// person now. Set by the single-run reads and the listing of walks, and
	// only while somebody is needed.
	NeedsPerson *awaited.PersonNeeded `json:"needs_person,omitempty"`
	// QueuePosition / QueueReason: where a QUEUED run stands now (RFC EI
	// P3) — 1 is the next to start — and why it waits: "user_cap" (its user
	// has its cap of runs active; the position then counts only that user's
	// waiting runs) or "global_cap" (every run slot is taken). Only on the
	// single-run read, and only from the replica holding the run's wait.
	QueuePosition int    `json:"queue_position,omitempty"`
	QueueReason   string `json:"queue_reason,omitempty"`
	// v0.12.x cluster-mode surface — which replica owns the run's live
	// cancel handle. Empty (and omitted from JSON) in single-replica
	// deployments so the UI stays uncluttered for the common case.
	ReplicaID string `json:"replica_id,omitempty"`
	// Result is the run's answer (RFC DI): {final_text, state}. Only on the
	// SINGLE-run read (GET /v1/agents/{agent_id}); list responses omit it,
	// since a final text per row would make a runs list as large as every
	// transcript's last turn. The one exception is a walk's OWN row in its
	// walk listing (GET /v1/runs?walk_id=): one row, and the walk's outcome.
	Result json.RawMessage `json:"result,omitempty"`
	// Spec is the run's own configuration record (RFC DI): the overrides it
	// ran with after merging over its definition — the persisted run_config.
	// Single-run read only, like Result. GET /v1/runs/{id}/config serves the
	// same record while the run is in flight; this is how it stays readable
	// once the run has ended.
	Spec json.RawMessage `json:"spec,omitempty"`
	// Draft is a CONFIGURED run's request as it will start (RFC DI D5) — what
	// PATCH /v1/runs/{run_id} edits. Single-run read only, and only while the
	// run is configured; it never holds a secret.
	Draft json.RawMessage `json:"draft,omitempty"`
	// Content is "withheld" on a run another person started, shown because a
	// rule grants reading its walk (RFC JQ): its result, spec, draft, error
	// text and held answer are left out. Absent otherwise.
	Content string `json:"content,omitempty"`
	// v0.12.x parent_context — the opaque caller-tracking lineage this
	// run carries (inherited from its root for sub-agents). Echoed here
	// alongside Usage so a consumer can attribute a child sub-agent's
	// cost to the user-initiated request in a single fetch. Omitted when
	// the run carried no context.
	ParentContext *store.ParentContext `json:"parent_context,omitempty"`
	// RFC BK P3 — resident interactive sub-agent visibility. Resident is true
	// when this run is a LIVE resident child (open via Agent op=open, in this
	// replica's registry); ResidentState is its current state ("running" |
	// "awaiting_input" | "completed" | "failed"). Both omitted for ordinary runs
	// so the Activity view can badge resident children + show their live state.
	Resident      bool   `json:"resident,omitempty"`
	ResidentState string `json:"resident_state,omitempty"`
}

type agentResponseUsage struct {
	InputTokens         int    `json:"input_tokens"`
	OutputTokens        int    `json:"output_tokens"`
	CacheCreationTokens int    `json:"cache_creation_tokens,omitempty"`
	CacheReadTokens     int    `json:"cache_read_tokens,omitempty"`
	Model               string `json:"model,omitempty"`
	// Provider is the provider id that actually served the final
	// successful iteration of the run (e.g. "anthropic", "deepseek").
	// Distinct from Model so post-run analysis can tell
	// primary-provider runs from runtime-fallback routed runs (the
	// v0.8.2 tryProviderFallback path mutates opts.Provider in place
	// when a 429 / 5xx triggers a switch). Empty for pre-migration
	// rows and for runs that never reached a provider call.
	Provider string `json:"provider,omitempty"`

	// CacheWriteLongTokens is the long-TTL part of CacheCreationTokens
	// (RFC IL): Anthropic's 1h writes, priced at cache_write_long.
	CacheWriteLongTokens int `json:"cache_write_long_tokens,omitempty"`
}

// withhold leaves out what was said in the run, a typed cancel reason too.
func (a *agentResponse) withhold() {
	a.Result, a.Spec, a.Draft, a.HeldReview, a.Error = nil, nil, nil, nil, ""
	a.StopReason = store.WithheldStopReason(a.Status, a.StopReason)
	a.Content = walkaccess.Withheld
}

// runToAgentResponse converts a store.Run into the API response shape.
// `live` indicates whether the cancel registry still has an entry —
// distinguishes "running and cancellable" from "running per the row but
// the registry doesn't know about it" (which can happen after a process
// restart). The HTTP layer surfaces this flag so the UI can decide
// whether to offer a Cancel button.
func runToAgentResponse(r store.Run, live bool) agentResponse {
	resp := agentResponse{
		AgentID:       r.AgentID,
		RunID:         r.ID,
		SessionID:     r.SessionID,
		Agent:         r.Agent,
		UserID:        r.UserID,
		ParentAgentID: r.ParentAgentID,
		ParentRunID:   r.ParentRunID,
		Status:        r.Status,
		StartedAt:     r.StartedAt,
		StopReason:    r.StopReason,
		Retention:     r.Retention,
		TraceID:       r.TraceID,
		Error:         r.ErrorMsg,
		Usage: agentResponseUsage{
			InputTokens:         r.InputTokens,
			OutputTokens:        r.OutputTokens,
			CacheCreationTokens: r.CacheCreationTokens,
			CacheReadTokens:     r.CacheReadTokens,
			Model:               r.Model,
			Provider:            r.Provider,

			CacheWriteLongTokens: r.CacheWriteLongTokens,
		},
		Live:          live,
		Interactive:   r.Interactive,
		ReplicaID:     r.ReplicaID,
		ParentContext: r.ParentContext, // v0.12.x: echo tracking lineage alongside usage
	}
	if !r.CompletedAt.IsZero() {
		t := r.CompletedAt
		resp.CompletedAt = &t
	}
	if !r.LastHeartbeatAt.IsZero() {
		t := r.LastHeartbeatAt
		resp.LastHeartbeatAt = &t
	}
	return resp
}

// handleGetAgent serves GET /v1/agents/{agent_id}. Returns the most
// recent run carrying the agent_id, with its current status. 404 when
// neither the registry nor the store knows the id.
func (s *Server) handleGetAgent(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agent_id")
	if !validIdent(agentID) {
		http.Error(w, `agent_id must match [A-Za-z0-9_-]{1,128}`, http.StatusBadRequest)
		return
	}
	if s.store == nil {
		// Without persistence we can only answer "live in registry" —
		// no historical runs to query. ONE Get call so a concurrent
		// Deregister between a check and a read doesn't return a
		// half-populated entry.
		entry, ok := s.cancelReg.Get(agentID)
		// Without a store no run tree can be walked: a token limited to
		// certain agents is refused (allowlistReachesRun fails closed).
		if !ok || !s.allowlistReachesRun(r.Context(), entry.RunID) {
			writeJSONError(w, http.StatusNotFound, "unknown_agent_id",
				fmt.Sprintf("no live run for %q (no store configured)", agentID))
			return
		}
		writeJSON(w, http.StatusOK, agentResponse{
			AgentID:   agentID,
			RunID:     entry.RunID,
			SessionID: entry.SessionID,
			UserID:    entry.UserID,
			Status:    store.RunRunning,
			StartedAt: entry.StartedAt,
			Live:      true,
			// The registry only holds local entries, so a hit here is
			// always owned by the responding replica. Empty in
			// single-replica mode (omitted from JSON via omitempty).
			ReplicaID: s.replicaID,
		})
		return
	}
	// Multi-tenant authz: the accessor folds a cross-tenant run into the same
	// *store.ErrNotFound a missing run returns, so the not-found branch below
	// covers both — a cross-tenant probe gets the identical opaque 404 (no
	// existence oracle). Super-admin / legacy / open mode see all.
	run, err := s.tenantStore(r.Context()).GetRunByAgentID(r.Context(), agentID)
	view := walkaccess.Of(r.Context(), run)
	if err == nil && (view == walkaccess.Hidden || !s.allowlistReachesRow(r.Context(), run)) {
		// The row carries another user's prompt, result and draft: a
		// member gets the same opaque 404 a missing run does, and so
		// does a token limited to agents whose trees the run is outside.
		err = &store.ErrNotFound{Kind: "run", ID: agentID}
	}
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			writeJSONError(w, http.StatusNotFound, "unknown_agent_id",
				fmt.Sprintf("no run found for agent_id %q", agentID))
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, live := s.cancelReg.Get(agentID)
	resp := s.singleRunResponse(r.Context(), run, live)
	switch view {
	case walkaccess.Row:
		resp.withhold()
	case walkaccess.Open:
		if s.RecordWalkOpened(r.Context(), run, "run") != nil {
			writeWalkOpenUnrecorded(w)
			return
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleGetRun serves GET /v1/runs/{run_id}: the same read as GET
// /v1/agents/{agent_id}, addressed by the run itself. An agent id can name
// many runs — every walk of a team is filed under `team:<name>`, and the agent
// route resolves to the latest — so a caller holding a run id needs this to
// read THAT run.
func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("run_id")
	if !validIdent(runID) {
		http.Error(w, `run_id must match [A-Za-z0-9_-]{1,128}`, http.StatusBadRequest)
		return
	}
	notFound := func() {
		// runID passed validIdent, so it needs no quoting inside the message.
		writeJSONError(w, http.StatusNotFound, "unknown_run_id", "no run found for run_id "+runID)
	}
	if s.store == nil {
		// The cancel registry is keyed by agent id, so without a store there
		// is nothing a run id can be looked up in.
		notFound()
		return
	}
	// Same gates as the agent read: tenantStore folds another tenant's run
	// into ErrNotFound, and a member reading another user's run
	// gets that same opaque 404 — run ids are not secret.
	run, err := s.tenantStore(r.Context()).GetRun(r.Context(), runID)
	view := walkaccess.Of(r.Context(), run)
	if err == nil && (view == walkaccess.Hidden || !s.allowlistReachesRow(r.Context(), run)) {
		err = &store.ErrNotFound{Kind: "run", ID: runID}
	}
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			notFound()
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	resp := s.singleRunResponse(r.Context(), run, s.RunLive(run.AgentID, run.ID))
	switch view {
	case walkaccess.Row:
		resp.withhold()
	case walkaccess.Open:
		if s.RecordWalkOpened(r.Context(), run, "run") != nil {
			writeWalkOpenUnrecorded(w)
			return
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// RunLive reports whether THIS run is in flight on this replica. Keyed on the
// run, not the agent id: an agent id's registry entry belongs to whichever of
// its runs is live, and a team walk is not in the cancel registry at all —
// its live handle is the walk table. The gRPC run read shares it.
func (s *Server) RunLive(agentID, runID string) bool {
	if e, ok := s.cancelReg.Get(agentID); ok && e.RunID == runID {
		return true
	}
	_, ok := s.walks.get(runID)
	return ok
}

// singleRunResponse builds the single-run read for a run the caller has
// already been cleared to see. Shared by every route that reads ONE run, so
// they cannot drift in what they report: the awaited state of a running run,
// the answer, the spec, and a configured run's draft — the fields a listing
// leaves out.
func (s *Server) singleRunResponse(ctx context.Context, run store.Run, live bool) agentResponse {
	resp := runToAgentResponse(run, live)
	if resp.Status == store.RunRunning {
		single := []agentResponse{resp}
		fillAwaitedStateForRunning(ctx, s.store, single)
		resp = single[0]
	}
	resp.RootRunID = store.ServedRootRunID(ctx, s.store.GetRun, run)
	resp.HeldReview = s.HeldReview(ctx, run)
	resp.TeamProgress = s.TeamProgress(ctx, run)
	resp.NeedsPerson = awaited.PersonNeededBy(ctx, s.store, run)[run.ID]
	resp.Result = run.Result
	resp.Spec = connector.ServedRunSpec(run.RunConfig)
	if run.Status == store.RunConfigured {
		if d, err := s.store.GetRunDraft(ctx, run.ID); err == nil {
			resp.Draft = d
		}
	}
	if run.Status == store.RunQueued {
		if pos, ok := s.walkQueuePosition(ctx, run); ok {
			resp.QueuePosition, resp.QueueReason = pos, connector.QueueReasonWalkLimit
		} else if q, ok := s.queuePositionOf(run.AgentID); ok {
			resp.QueuePosition, resp.QueueReason = q.Position, q.Reason
		}
	}
	return resp
}

// cancelRequest is the (optional) JSON body for POST /v1/agents/{id}/cancel.
type cancelRequest struct {
	Reason string `json:"reason,omitempty"`
}

// cancelResponse is the JSON shape returned by the cancel endpoint.
type cancelResponse struct {
	Cancelled bool     `json:"cancelled"`
	AgentID   string   `json:"agent_id"`
	Cascaded  []string `json:"cascaded,omitempty"`
	Status    string   `json:"status,omitempty"` // present on idempotent re-cancel of a terminated run
	Reason    string   `json:"reason,omitempty"`
}

// handleCancelAgent serves POST /v1/agents/{agent_id}/cancel. Cancels
// the in-flight run (and cascading children); idempotent — a second
// cancel of a terminated run returns 200 with the prior status rather
// than 404.
func (s *Server) handleCancelAgent(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agent_id")
	if !validIdent(agentID) {
		http.Error(w, `agent_id must match [A-Za-z0-9_-]{1,128}`, http.StatusBadRequest)
		return
	}

	var body cancelRequest
	if r.ContentLength > 0 {
		// Best-effort decode — empty body is fine.
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&body)
	}

	// Tenant ownership gate (RFC L/N): a cancel keyed only by agent_id must not
	// reach another tenant's run — ids are not secret and in cluster mode the
	// cancel BROADCASTS to every replica. tenantStore folds a cross-tenant or
	// missing run into an opaque 404 (mirrors the steer + compact
	// run-mutations, which were migrated onto the accessor; cancel was the gap).
	// admin / legacy / open see all tenants → unchanged.
	// The tenant fold alone admits a member to another user's run in
	// its tenant, so the ownership rule every other run mutation applies folds
	// that run into the same 404 — else the 200-vs-404 is also an oracle for
	// another user's agent ids and how their runs ended.
	// A cancel always goes ahead; the reason typed with it is content. It is
	// dropped — before it is broadcast to the other replicas, recorded or
	// echoed back — for a caller whose token makes its words no-trace, and
	// for a no-trace run.
	reason := body.Reason
	if principalIsNoTrace(r.Context()) {
		reason = ""
	}
	if s.store != nil {
		run, err := s.tenantStore(r.Context()).GetRunByAgentID(r.Context(), agentID)
		if err == nil && (!runOwnershipOK(r.Context(), run) || !s.allowlistReachesRun(r.Context(), run.ID)) {
			err = &store.ErrNotFound{Kind: "run", ID: agentID}
		}
		if err == nil && run.Retention == retentionmode.None {
			reason = ""
		}
		if err != nil {
			var nf *store.ErrNotFound
			if errors.As(err, &nf) {
				writeJSONError(w, http.StatusNotFound, "unknown_agent_id",
					fmt.Sprintf("no run found for agent_id %q", agentID))
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	res, ok := s.cancelReg.Cancel(agentID, reason)
	if ok {
		// v0.12.2: Cancel may now return ok=true with res.Cancelled=false
		// when the cluster canceller found the run but couldn't cancel
		// it (owner_replica_unreachable, already-terminal). A run whose
		// owner is recorded dead comes back cancelled, ended by
		// FinishRunOwnerGone (reason owner_dead_cancelled). Surface
		// res.Cancelled directly instead of hardcoding true.
		writeJSON(w, http.StatusOK, cancelResponse{
			Cancelled: res.Cancelled,
			AgentID:   agentID,
			Cascaded:  res.Cascaded,
			Reason:    res.Reason,
		})
		return
	}

	// Not in registry — either already terminated, or never existed.
	// Distinguish via the store: a row exists → terminated (idempotent
	// 200); no row → 404.
	if s.store == nil {
		writeJSONError(w, http.StatusNotFound, "unknown_agent_id",
			fmt.Sprintf("no live or terminated run for %q (no store configured)", agentID))
		return
	}
	run, err := s.store.GetRunByAgentID(r.Context(), agentID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			writeJSONError(w, http.StatusNotFound, "unknown_agent_id",
				fmt.Sprintf("no run found for agent_id %q", agentID))
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Still running on its row with no live loop behind it (left by a crash,
	// or by a replica that is gone): this cancel ends the row.
	if s.finishUnheldRun(r.Context(), run, reason) {
		writeJSON(w, http.StatusOK, cancelResponse{Cancelled: true, AgentID: agentID, Reason: reason})
		return
	}
	// Idempotent: surface the existing terminal status. cancelled=false
	// signals "this call did not initiate the cancel" but is still 200.
	writeJSON(w, http.StatusOK, cancelResponse{
		Cancelled: false,
		AgentID:   agentID,
		Status:    string(run.Status),
	})
}

// userAgentsListMax bounds one GET /v1/users/{user_id}/agents answer.
const userAgentsListMax = 100

// handleListUserAgents serves GET /v1/users/{user_id}/agents?status=running.
// Returns at most 100 runs ordered by started_at DESC. See
// parseUserAgentsFilter for the filters.
func (s *Server) handleListUserAgents(w http.ResponseWriter, r *http.Request) {
	userID := r.PathValue("user_id")
	if !connector.ValidUserID(userID) {
		http.Error(w, connector.UserIDRule, http.StatusBadRequest)
		return
	}
	if s.store == nil {
		http.Error(w, "list-by-user requires persistence (Store not configured)", http.StatusNotFound)
		return
	}
	statuses, awaitedStates, code, msg := parseUserAgentsFilter(r.URL.Query())
	if code != "" {
		writeJSONError(w, http.StatusBadRequest, code, msg)
		return
	}
	// A member (isolated or not) sees only its OWN runs — another user_id
	// yields an empty list (no cross-user enumeration), matching the
	// session-plane confinement. A tenant operator keeps the tenant view.
	if s.otherUsersRuns(r.Context(), userID) {
		writeJSON(w, http.StatusOK, map[string]any{"agents": []agentResponse{}})
		return
	}
	// Multi-tenant authz: a tenant principal sees only runs in its own
	// tenant (requesting another tenant's user_id yields an empty list);
	// super-admin sees all, or focuses one tenant via ?tenant= (the UI's
	// tenant switcher). allTenants=true → no tenant filter. The tenant goes
	// into the query so it applies before the store's row bound.
	scopeTenant, allTenants := s.principalTenantScope(r.Context(), r.URL.Query().Get("tenant"))
	queryTenant := scopeTenant
	if allTenants {
		queryTenant = ""
	}
	// Still needed: the store reads tenant "" as "all tenants", so a
	// non-admin principal whose tenant is "" (a config-declared principal
	// may omit it) gets every tenant's rows back and must be narrowed here.
	// A token limited to certain agents sees only the runs in trees it could
	// have started; the rest are left out, not refused (tree.ReachesKnown is
	// true for every other caller, without a read).
	tree := s.runTree(r.Context())
	visible := func(run store.Run) bool {
		return (allTenants || run.TenantID == scopeTenant) && tree.ReachesKnown(runLink(run))
	}
	var (
		out       []agentResponse
		truncated bool
	)
	if len(awaitedStates) > 0 {
		held, cut, err := awaited.RunningInStates(r.Context(), s.store, queryTenant, userID, awaitedStates, visible, s.awaitedScanCap, userAgentsListMax)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		out = make([]agentResponse, 0, len(held))
		for _, h := range held {
			_, live := s.cancelReg.Get(h.Run.AgentID)
			a := runToAgentResponse(h.Run, live)
			a.AwaitedState, a.AwaitedOn = h.State, h.On
			out = append(out, a)
		}
		truncated = cut
	} else {
		var (
			runs []store.Run
			err  error
		)
		if tree.Restricted() {
			// The allowlist is a filter the query cannot express, so the
			// first page alone could be every other agent's runs: read on
			// until the page is full, as the awaited_state scan does.
			runs, truncated, err = store.CollectRunsByUser(r.Context(), s.store, queryTenant, userID, statuses, visible, s.awaitedScanCap, userAgentsListMax)
		} else {
			runs, err = s.store.ListActiveRunsByUser(r.Context(), queryTenant, userID, statuses...)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		out = make([]agentResponse, 0, len(runs))
		for _, run := range runs {
			if !visible(run) {
				continue
			}
			_, live := s.cancelReg.Get(run.AgentID)
			out = append(out, runToAgentResponse(run, live))
		}
		fillAwaitedStateForRunning(r.Context(), s.store, out)
	}
	s.fillResidentState(out) // RFC BK P3: badge resident children + their live state
	resp := map[string]any{"agents": out}
	// Only when it is true: a listing that read every matching run looks
	// exactly as it always has.
	//
	// Only when visible could drop nothing the query matched: never for a
	// token limited to certain agents, nor for a scoped caller whose tenant is
	// "" (the store reads that as every tenant and visible narrows it). The
	// scan reads every matching row, so otherwise `truncated` would say that
	// rows the caller may not see exist (a listing with nothing visible would
	// read differently from a user with no runs). The cost is that such a
	// caller whose own runs lie past the scan bound is not told so — the safe
	// side of the trade. A member's listing of another user never gets here
	// (otherUsersRuns above).
	if truncated && !tree.Restricted() && (allTenants || scopeTenant != "") {
		resp["truncated"] = true
	}
	writeJSON(w, http.StatusOK, resp)
}

// fillResidentState enriches agent rows that are LIVE resident children (RFC BK
// P3) with resident=true + their current state, so the Activity view can badge
// them. Per-replica (the registry is in-process); a row whose run isn't resident
// here is left unchanged.
func (s *Server) fillResidentState(rows []agentResponse) {
	if s.residentReg == nil {
		return
	}
	for i := range rows {
		if info, ok := s.residentReg.get(rows[i].RunID); ok {
			rows[i].Resident = true
			rows[i].ResidentState = info.snapshotInfo().State
		}
	}
}

// ---- Interruption (v0.8.16) ---------------------------------------

// resolveInterruptRequest is the JSON body for the resolve endpoint.
// kind-discriminated: v0.8.16 supports only kind="question"; future
// kinds (pause/wait_until/approval) parse different fields.
//
// Disposition (RFC BH P2) is optional: "" / "answer" take the existing
// answer path (Answer validated against declared options); "declined"
// resolves the interrupt WITHOUT an answer (skips option validation) so
// the agent PROCEEDS rather than being answered.
type resolveInterruptRequest struct {
	Kind        string `json:"kind"`
	Answer      string `json:"answer"`
	ResolvedBy  string `json:"resolved_by,omitempty"`
	Disposition string `json:"disposition,omitempty"`
	// A typed answer to a team walk's pause, in place of Answer.
	connector.InterruptAction
}

// Resolve dispositions (RFC BH P2). The "declined" disposition maps to
// the store.InterruptStatusDeclined terminal status.
const (
	dispositionAnswer   = "answer"
	dispositionDeclined = "declined"
)

// handleResolveInterrupt accepts a human's answer to a pending
// interruption + wakes the blocked tool. The path captures
// {run_id, interrupt_id}; the body carries the kind-discriminated
// payload. 422 on invalid answer, 409 on already-terminal, 410 on
// expired-but-not-yet-swept.
func (s *Server) handleResolveInterrupt(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		http.Error(w, "interrupts require persistence (Store not configured)", http.StatusServiceUnavailable)
		return
	}
	runID := r.PathValue("run_id")
	interruptID := r.PathValue("interrupt_id")
	if !validIdent(runID) || !validIdent(interruptID) {
		http.Error(w, "run_id / interrupt_id must match [A-Za-z0-9_-]{1,128}", http.StatusBadRequest)
		return
	}

	var req resolveInterruptRequest
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid JSON body: %v", err), http.StatusBadRequest)
		return
	}
	// Resolve the authoritative attribution at the HTTP auth boundary (cookie
	// session → webui; bearer-only API → api), then dispatch through the shared
	// connector core (kind/disposition/answer validation + tenant gate + persist
	// + wake + system-publish). The core returns typed connector sentinels
	// (wrapped with the verbatim message) that map back to the byte-identical
	// status codes + bodies this handler shipped pre-P3b.
	resolvedBy := req.ResolvedBy
	if resolvedBy == "" {
		if hasSessionCookie(r) {
			resolvedBy = store.InterruptResolvedByWebUI
		} else {
			resolvedBy = store.InterruptResolvedByAPI
		}
	}

	// The store==nil 503 is handled above (byte-identical), so the core's
	// ErrInterruptStoreUnavailable is unreachable here — it exists for the gRPC
	// twin, which has no such early guard.
	st, err := s.ResolveInterrupt(r.Context(), runID, interruptID, req.Kind, req.Answer, resolvedBy, req.Disposition, req.InterruptAction)
	switch {
	case errors.Is(err, connector.ErrInterruptUnsupportedKind),
		errors.Is(err, connector.ErrInterruptUnsupportedDisposition),
		errors.Is(err, connector.ErrInterruptDeclineWithAnswer),
		errors.Is(err, connector.ErrInterruptInvalidAnswer):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	case errors.Is(err, connector.ErrInterruptNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	case errors.Is(err, connector.ErrInterruptAlreadyTerminal):
		http.Error(w, err.Error(), http.StatusConflict)
		return
	case errors.Is(err, connector.ErrInterruptExpired):
		http.Error(w, err.Error(), http.StatusGone)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"interrupt_id": interruptID,
		"status":       st,
		"resolved_at":  time.Now().UTC().Format(time.RFC3339Nano),
	})
}

// runInputRequest is the JSON body for POST /v1/runs/{run_id}/input.
type runInputRequest struct {
	Text string `json:"text"`

	// Content is the turn given as content blocks instead of text (RFC HE,
	// owner ruling 2026-11-24): trusted-text and untrusted-block, each
	// untrusted-block fenced as one in a run's prompt is. Exclusive with Text.
	Content []loop.PromptContentBlock `json:"content,omitempty"`

	// Overrides retunes the run (RFC DC P3). Merged into the run's stored
	// configuration and adopted on the turn this request starts, so an operator
	// can change the model on a chat that has been sitting parked.
	//
	// MERGED, not replaced: changing the model must not silently drop the
	// temperature set at run start. Validated against the agent's current
	// definition before it is stored, so a refusal lands here rather than
	// surfacing as a surprise next turn.
	//
	// Authorisation is deliberately unchanged: this endpoint is already
	// tenant-gated and scope-gated at runs:create, and a caller who may not
	// steer a run may not retune it.
	Overrides *runOverridesWire `json:"overrides,omitempty"`

	// SuggestionUsed says this turn took the suggestion shown at the park
	// (RFC IS), which resets the run's count of unused ones. SkipSuggestion
	// asks the next park to make no suggestion call. The client's word about
	// its own UI: neither changes what the run may do.
	SuggestionUsed bool `json:"suggestion_used,omitempty"`
	SkipSuggestion bool `json:"skip_suggestion,omitempty"`
}

// handleRunInput serves POST /v1/runs/{run_id}/input — inject an operator
// "steering" instruction into an in-flight run (PR 2 / interactive terminal).
// The text is appended to the running conversation as a user turn at the top
// of the loop's next iteration. 404 if no run is live for run_id (start a new
// turn via POST /v1/sessions/{id}/messages instead); 409 run_queued if the run
// has not started yet (send it again once it has); 429 if the run's input
// buffer is full; 422 on empty text. Cross-tenant steers get an opaque 404.
func (s *Server) handleRunInput(w http.ResponseWriter, r *http.Request) {
	if s.steerReg == nil {
		http.Error(w, "steering is not enabled on this server", http.StatusServiceUnavailable)
		return
	}
	runID := r.PathValue("run_id")
	if !validIdent(runID) {
		http.Error(w, "run_id must match [A-Za-z0-9_-]{1,128}", http.StatusBadRequest)
		return
	}
	var req runInputRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid JSON body: %v", err), http.StatusBadRequest)
		return
	}
	text := strings.TrimSpace(req.Text)
	switch {
	case len(req.Content) > 0 && text != "":
		http.Error(w, "send text or content, not both", http.StatusUnprocessableEntity)
		return
	case len(req.Content) == 0 && text == "":
		http.Error(w, "text is required", http.StatusUnprocessableEntity)
		return
	}

	// RFC DC P3: apply the retune BEFORE delivering the text. The loop re-reads
	// the run's configuration when the operator's turn arrives, so the record
	// has to be in the store by the time the message wakes it — the other order
	// would apply the change one turn late, which is exactly the silent
	// off-by-one an operator would read as "it ignored me".
	//
	// The tenant gate lives in SteerRun below and folds a cross-tenant run into
	// an opaque 404, so the read here is gated the same way: a run the caller
	// may not steer produces the same 404 it always did, before any retune.
	if !req.Overrides.isZero() {
		run, rerr := s.runForSteer(r.Context(), runID)
		if errors.Is(rerr, connector.ErrRunQueued) {
			writeRunQueued(w)
			return
		}
		if rerr != nil {
			http.Error(w, "no in-flight run for that run_id", http.StatusNotFound)
			return
		}
		if _, oerr := s.retuneRun(r.Context(), run, req.Overrides); oerr != nil {
			writeResolveError(w, oerr)
			return
		}
	}

	// Resolve the authoritative source at the HTTP auth boundary (cookie →
	// webui, else api), then dispatch through the shared connector method
	// (tenant-ownership gate + steerReg.Push, incl. cross-replica routing).
	// The tenant gate folds a cross-tenant steer into an opaque ErrRunNotInFlight
	// 404 — run_ids are not secrets (returned to callers + shown in the UI), so
	// the gate must not become an existence oracle.
	source := store.InterruptResolvedByAPI
	if hasSessionCookie(r) {
		source = store.InterruptResolvedByWebUI
	}
	var delivered bool
	var err error
	if len(req.Content) > 0 {
		delivered, err = s.SteerRunContent(r.Context(), runID, req.Content, source, connector.SteerSuggestion{Used: req.SuggestionUsed, Skip: req.SkipSuggestion})
	} else {
		delivered, err = s.SteerRun(r.Context(), runID, text, source, connector.SteerSuggestion{Used: req.SuggestionUsed, Skip: req.SkipSuggestion})
	}
	switch {
	case errors.Is(err, connector.ErrSteerContentInvalid):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	case errors.Is(err, runner.ErrRetentionUnsupported):
		writeNoTraceRefusal(w, err)
		return
	case errors.Is(err, runner.ErrRateLimited):
		writeRateLimited(w, err)
		return
	case errors.Is(err, connector.ErrSteerQueueFull):
		w.Header().Set("Retry-After", "1")
		http.Error(w, "run input queue full; retry shortly", http.StatusTooManyRequests)
		return
	case errors.Is(err, connector.ErrRunQueued):
		writeRunQueued(w)
		return
	case errors.Is(err, connector.ErrRunNotInFlight):
		// Also the answer to a message that just missed a run ending (an
		// interactive run's idle timeout closes its queue first): the run is
		// gone, its session is not.
		http.Error(w, "no in-flight run for that run_id; to go on, continue its session with POST /v1/sessions/{session_id}/messages", http.StatusNotFound)
		return
	case errors.Is(err, connector.ErrSteeringUnavailable):
		http.Error(w, "steering is not enabled on this server", http.StatusServiceUnavailable)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"run_id": runID, "delivered": delivered})
}

// cancelTurnRequest is the (optional) JSON body for POST /v1/runs/{run_id}/cancel.
type cancelTurnRequest struct {
	Reason string `json:"reason"`
}

// handleCancelTurn serves POST /v1/runs/{run_id}/cancel (RFC BH) — stop the
// CURRENT turn of an interactive run (its in-flight model generation + the tool
// calls it started) and park it at awaiting_input, session + transcript intact.
// This is NOT whole-run cancel (POST /v1/agents/{id}/cancel), which terminates
// the run. 409 when the run isn't mid-turn (already parked / terminal) or isn't
// interactive, or hasn't started (run_queued); a cross-tenant / unknown run folds into an opaque 404 — run_ids
// are not secrets (returned to callers + shown in the UI), so the gate must not
// become an existence oracle. Idempotent: a second call once the run has parked
// → 409 not_mid_turn.
//
// Two paths (RFC BH P3a — cross-replica):
//   - The run is live on THIS replica (steer registry hit): the P1 local flow —
//     session-ownership gate + IsArmed + fire the local token.
//   - The run is NOT live here (steer registry miss): gate ownership via the
//     SHARED store (works cluster-wide, unlike the per-replica steer registry)
//     and route the cancel to the owning replica by runs.replica_id via the
//     turn-cancel registry's cluster fallback. Single-process (no coordinator
//     wired) folds this back to the P1 "no in-flight run" 404, byte-identical.
func (s *Server) handleCancelTurn(w http.ResponseWriter, r *http.Request) {
	if s.turnCancelReg == nil || s.steerReg == nil {
		http.Error(w, "turn-cancel is not enabled on this server", http.StatusServiceUnavailable)
		return
	}
	runID := r.PathValue("run_id")
	if !validIdent(runID) {
		http.Error(w, "run_id must match [A-Za-z0-9_-]{1,128}", http.StatusBadRequest)
		return
	}
	// The body is optional — an absent/empty body is a reason-less cancel — so a
	// decode error (incl. EOF) is not fatal; the reason is a non-secret annotation.
	var req cancelTurnRequest
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req)

	// Dispatch through the shared connector core (session-ownership gate + local
	// token / cross-replica owner-routing). The typed connector sentinels map
	// back to the byte-identical status codes + bodies this handler shipped
	// pre-P3b (the 409s carry a machine `code` via writeJSONError).
	stopped, parked, err := s.CancelTurn(r.Context(), runID, req.Reason)
	var refusal *connector.ACLRefusal
	switch {
	case errors.As(err, &refusal):
		// A walk's cancel the caller's ACL refused: the route gate's answer.
		status := http.StatusForbidden
		if refusal.Code == "acl_unavailable" {
			status = http.StatusServiceUnavailable
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(refusal.Body))
		return
	case errors.Is(err, connector.ErrRunQueued):
		writeRunQueued(w)
		return
	case errors.Is(err, connector.ErrTurnNotInteractive):
		writeJSONError(w, http.StatusConflict, "not_interactive", "turn-cancel applies only to interactive runs; use POST /v1/agents/{id}/cancel to stop this run")
		return
	case errors.Is(err, connector.ErrTurnNotMidTurn):
		writeJSONError(w, http.StatusConflict, "not_mid_turn", "run is not mid-turn (already parked or terminal)")
		return
	case errors.Is(err, connector.ErrRunNotInFlight):
		http.Error(w, "no in-flight run for that run_id", http.StatusNotFound)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"run_id": runID, "stopped": stopped, "parked": parked})
}

// minCompactMessages: a conversation shorter than this isn't worth a model call.
const minCompactMessages = 4

// compactResponse is the JSON body of POST /v1/runs/{run_id}/compact — an alias
// for the canonical connector.CompactResult so the HTTP wire and the connector
// surface (the MCP compact_run tool, gRPC) share exactly one shape.
type compactResponse = connector.CompactResult

// compactErr carries the HTTP status + machine code + retry hint a CompactRun
// failure should surface, so the operation can be shared between the HTTP
// handler (which maps these onto the response) and the connector tools (MCP /
// gRPC), which surface only the message as a tool error. A zero status is
// treated as 500.
type compactErr struct {
	status     int
	code       string // non-empty → writeJSONError(status, code, msg); else plain http.Error
	msg        string
	retryAfter int // seconds; >0 → set Retry-After (queue-full back-pressure)
	cause      error
}

func (e *compactErr) Unwrap() error { return e.cause }

func (e *compactErr) Error() string { return e.msg }

// HTTPStatus exposes the carried status so a non-HTTP transport (the gRPC
// CompactRun handler) maps this error to the matching code by asserting the
// interface{ HTTPStatus() int } — without importing this unexported type.
func (e *compactErr) HTTPStatus() int { return e.status }

// handleCompactRun serves POST /v1/runs/{run_id}/compact — summarize the run's
// conversation to free context and continue from the summary (interactive
// context compaction). Gated to a safe boundary: a live run must be PARKED
// (awaiting_input); mid-turn returns 409. Computes the summary with one model
// call (the run's resolved provider/model), then either pushes a compact
// control to the live loop (it swaps its in-memory history + emits the persisted
// marker) or, for a terminal run with no live loop, persists the marker directly
// so the next continuation rebuilds compacted. Cross-tenant gets an opaque 404.
func (s *Server) handleCompactRun(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("run_id")
	if !validIdent(runID) {
		http.Error(w, "run_id must match [A-Za-z0-9_-]{1,128}", http.StatusBadRequest)
		return
	}
	// Preserve the webui-vs-api source attribution on the HTTP path (a cookie'd
	// /run terminal vs a programmatic caller); the connector CompactRun uses API.
	res, err := s.compactRunWithSource(r.Context(), runID, compactSource(r))
	if err != nil {
		var ce *compactErr
		if errors.As(err, &ce) {
			status := ce.status
			if status == 0 {
				status = http.StatusInternalServerError
			}
			if ce.retryAfter > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(ce.retryAfter))
			}
			if ce.code != "" {
				writeJSONError(w, status, ce.code, ce.msg)
			} else {
				http.Error(w, ce.msg, status)
			}
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// CompactRun is the connector-surface compaction op (the MCP compact_run tool,
// gRPC, future CLI) — the same operation as POST /v1/runs/{run_id}/compact,
// attributed to the API source. A run-state mutation, so transports gate it on
// runs:create. Run lookup, tenant-ownership, the parked-boundary gate, and both
// apply paths (live steer push vs terminal marker) are shared with the HTTP
// handler via compactRunWithSource.
func (s *Server) CompactRun(ctx context.Context, runID string) (connector.CompactResult, error) {
	return s.compactRunWithSource(ctx, runID, store.InterruptResolvedByAPI)
}

// summarizeHoldingSlot makes a manual compaction's summary call. A parked run
// has lent its slot, and the summary computes for it: the slot is taken back for
// the call, so summaries stay under the global cap.
func (s *Server) summarizeHoldingSlot(ctx context.Context, runID string, summarize func() (string, error)) (string, error) {
	letGo, err := s.holdSlotOf(ctx, runID)
	if err != nil {
		return "", &compactErr{status: http.StatusTooManyRequests, code: "no_run_slot",
			msg: "no run slot came free for the summary; retry shortly", retryAfter: 5}
	}
	defer letGo() // also when a driver panics: a lost hold keeps the slot for the run's life
	summary, err := summarize()
	if err != nil {
		return "", &compactErr{status: http.StatusBadGateway, msg: "summarize: " + err.Error()}
	}
	return summary, nil
}

// compactSummaryCtx is the context a manual compaction's summary call runs
// under: the run's credentials, identity and cost attribution.
//
// RFC AX: compaction summarizes via a provider.Call made OUTSIDE the run loop,
// so the summary ctx must carry the same credential context a run's loopCtx does
// (mirrors resume.go). Without WithOperatorKeyAllowed the driver backstop is
// inert (fail-open) and a restricted run's summary would spend the operator's
// key — Layer-1 routing above skips PINNED agents, so this Layer-2 stamp is the
// guarantee; and without the resolver/identity a restricted tenant's OWN key
// would be ignored (mis-attributed + wrongly refused).
func (s *Server) compactSummaryCtx(ctx context.Context, run store.Run) context.Context {
	summCtx := s.withRunCredentials(ctx)
	summCtx = providers.WithOperatorKeyAllowed(summCtx, !run.OperatorKeyRestricted)
	// A key the summary resolves comes from no wider a scope than the run's
	// own calls: a trigger's run may not take its user's own, nor may a
	// compaction someone other than its user asked for.
	summCtx = tools.WithRunIdentity(summCtx, tools.RunIdentityValue{TenantID: run.TenantID, UserID: run.UserID,
		CredentialsNoUserScope: run.CredentialsNoUserScope || actingForAnother(ctx, run.TenantID, run.UserID),
		Retention:              summaryRetention(ctx, run.Retention),
		// RFC IK: a key lent to the run is the one its summary uses too.
		CredentialLend: run.CredentialLend,
		LendEligible:   run.LendEligible,
		// The summary is charged to the run, so its ledger row carries the
		// run's function key like the run's own turns (RFC HZ).
		ParentContext: run.ParentContext})
	summCtx = tools.WithAgentName(summCtx, run.Agent)
	summCtx = providers.WithCallObserver(summCtx, s.callObserver(run.ID))
	return summCtx
}

// compactRunWithSource is the shared compaction core. It returns a *compactErr
// on every failure path (carrying the status/code the HTTP handler maps) and a
// CompactResult on success — including the Compacted:false "noop" outcome for a
// conversation too short to summarize. `source` attributes the steer-push (api
// vs webui) for audit.
func (s *Server) compactRunWithSource(ctx context.Context, runID, source string) (connector.CompactResult, error) {
	if s.store == nil {
		return connector.CompactResult{}, &compactErr{status: http.StatusServiceUnavailable, msg: "compaction requires persistence"}
	}
	// Tenant-ownership via the tenant-scoped accessor: a cross-tenant (or
	// missing) run both fold into the same opaque 404 (run_ids aren't secrets,
	// so the gate must not become an existence oracle). Shared by the HTTP
	// handler and the gRPC/MCP CompactRun — both carry the principal in ctx.
	// A member may compact only its own runs: the op makes a billed
	// model call over the session's transcript and rewrites what the run's next
	// turn sees, so another user's run gets the same 404 as a missing one.
	run, err := s.tenantStore(ctx).GetRun(ctx, runID)
	if err != nil || !runOwnershipOK(ctx, run) || !s.allowlistReachesRun(ctx, runID) {
		return connector.CompactResult{}, &compactErr{status: http.StatusNotFound, msg: "no run for that run_id"}
	}

	if run.Retention == retentionmode.None {
		return connector.CompactResult{}, &compactErr{status: http.StatusConflict, code: "retention_none_unsupported",
			msg: "the run is a no-trace run: there is no stored conversation to compact"}
	}
	// RFC DI D5: a draft has no conversation to compact until it starts.
	if run.Status == store.RunConfigured {
		return connector.CompactResult{}, &compactErr{status: http.StatusConflict, code: "run_not_configured",
			msg: "the run is configured but not started; there is nothing to compact yet"}
	}
	terminal := isTerminalRunStatus(run.Status)
	// A queued run, or one still being set up: its history is read as it
	// starts, so a compaction now would bill a summary the run may not see.
	// The cause tells gRPC and MCP which refusal this is.
	if _, starting := s.startingRuns.Load(runID); !terminal && (starting || queuedForSteer(run)) {
		return connector.CompactResult{}, &compactErr{status: http.StatusConflict, code: connector.RunQueuedCode,
			msg: connector.ErrRunQueued.Error(), cause: connector.ErrRunQueued}
	}
	live := s.steerReg != nil && func() bool { _, ok := s.steerReg.Get(runID); return ok }()
	// A child the Agent tool started takes a verdict and nothing else while it
	// runs. Its queue refuses the compact push below, and that refusal reads as
	// "raced to terminal": the summary was billed and written as a marker its
	// next replay applies — a compaction of a child its parent drives. Its own
	// entry decides where it is registered; elsewhere the row does, as the
	// remote steer gate reads it.
	verdictsOnly := takesOnlyVerdicts(run)
	if s.steerReg != nil {
		if entry, ok := s.steerReg.Get(runID); ok {
			verdictsOnly = entry.VerdictsOnly
		}
	}
	if !terminal && verdictsOnly {
		return connector.CompactResult{}, &compactErr{status: http.StatusConflict, code: "run_takes_only_verdicts",
			msg: "a sub-agent its parent drives takes only a review verdict; it cannot be compacted while it runs"}
	}
	// Boundary gate (user-chosen: safe boundary only). A LOCAL live run must be
	// parked; refuse mid-turn so compaction applies at the boundary the agent is
	// already at rather than being deferred into the current turn.
	if live && !terminal && !s.steerReg.IsParked(runID) {
		return connector.CompactResult{}, &compactErr{status: http.StatusConflict, code: "run_busy",
			msg: "the agent is mid-turn; compact when it's parked waiting for your input"}
	}

	// Rebuild the conversation from the SESSION's transcript — which is what the
	// loop actually holds.
	//
	// ⚠️ THIS USED TO FILTER TO ONE run_id, and the filter was wrong in both
	// directions. It fetched the session transcript and then discarded most of
	// it, so a continuation chat presented 2-3 messages and answered "nothing to
	// compact" at 92% of its window. Worse, when the split DID succeed, keepN
	// was computed from that run-scoped slice and applied by applyCompactSummary
	// against the loop's SESSION-scoped history: a summary of a span the model
	// never held, stapled to a tail sliced from a different list.
	//
	// RecapSession, twenty lines down, has always read the session unfiltered.
	// Byte-identical for a single-run session, which is most autonomous runs.
	events, terr := s.store.GetTranscript(ctx, run.SessionID)
	if terr != nil {
		return connector.CompactResult{}, &compactErr{status: http.StatusInternalServerError, msg: "read transcript: " + terr.Error()}
	}
	msgs := replayTranscript(events)
	before := estimateMessageTokens(msgs)
	if len(msgs) < minCompactMessages {
		return connector.CompactResult{RunID: runID, Compacted: false, BeforeTokens: before, AfterTokens: before,
			// Stays "noop" — the value this case has always returned. The two
			// NEW verdicts below are additive; renaming this one would break
			// every consumer already matching it, to say something the reason
			// field now says anyway.
			Applied:  "noop",
			Messages: len(msgs),
			Reason: fmt.Sprintf("the session holds %d message(s); compaction needs at least %d",
				len(msgs), minCompactMessages)}, nil
	}

	// Resolve provider/model + summarize (one model call) — same chain resume
	// uses; no per-run secrets needed (the operator's provider key serves it).
	agentDef, ok := s.lookupAgent(runTeamScopeCtx(ctx, run), run.TenantID, run.Agent)
	if !ok {
		return connector.CompactResult{}, &compactErr{status: http.StatusConflict, code: "agent_gone", msg: "the run's agent no longer exists"}
	}
	// RFC AX: a restricted run's compaction summary call must also route only to
	// tenant-keyable providers (never the operator's key).
	run.OperatorKeyRestricted = run.OperatorKeyRestricted || s.tenantDeniesOperatorKey(ctx, run.TenantID)
	providerID, model, _, rerr := s.resolveAgentDef(ctx, agentDef, run.TenantID, run.UserID, run.Agent, run.UserTier, run.OperatorKeyRestricted)
	if rerr != nil {
		return connector.CompactResult{}, &compactErr{status: http.StatusInternalServerError, msg: "resolve provider/model: " + rerr.Error()}
	}
	provider, perr := s.providerFor(ctx, run.TenantID, providerID)
	if perr != nil {
		return connector.CompactResult{}, &compactErr{status: http.StatusServiceUnavailable, msg: "provider unavailable: " + perr.Error()}
	}
	// ⚠️ A STATEFUL RUN HAS NO HISTORY TO COMPACT — its state object is rebuilt
	// every step and bounded by eviction. This used to proceed: summarise the
	// replayed transcript (a model call), bank the span to memory, push the
	// summary to the loop, and answer {compacted: true} — after which the
	// stateful loop dropped the push. Refused before any of that is spent. The
	// run's own recorded context wins over the definition's, as on resume.
	runCx := agentDef.Context
	if rc, ok := decodeRunConfig(run.RunConfig); ok && rc.Context != nil {
		runCx = rc.Context
	}
	if loop.StatefulMode(runCx, provider.Capabilities().Local, run.Interactive) {
		return connector.CompactResult{}, &compactErr{status: http.StatusConflict, code: "stateful_run",
			msg: "a stateful run has no conversation history to compact; its state is bounded by eviction " +
				"(declare x-retention: scratch or derived on state_schema properties that are safe to drop)"}
	}

	// Resolve the run's compaction keep-N / keep-first / target / summary-model
	// (agent-def settings; defaults applied) so a manual compact keeps recent
	// turns + pins the task exactly like auto-compaction does.
	keepLastN, keepFirst, targetPct := config.CompactionDefaultKeepLastN, config.CompactionDefaultKeepFirst, config.CompactionDefaultTargetPct
	summaryModel := model
	if c := agentDef.Compaction; c != nil {
		if c.KeepLastN != nil {
			keepLastN = *c.KeepLastN
		}
		if c.KeepFirst != nil {
			keepFirst = *c.KeepFirst
		}
		if c.TargetPercentage != nil {
			targetPct = *c.TargetPercentage
		}
		if c.Model != nil && *c.Model != "" {
			summaryModel = *c.Model
		}
	}
	// The compaction model is a model call of its own (RFC FY Part E).
	if summaryModel != model {
		if err := s.askPinnedModelUse(ctx, summaryModel); err != nil {
			return connector.CompactResult{}, err
		}
	}
	// CompactionSplit (shared with the loop) picks what to summarize vs keep.
	firstIdx, cut, splitOK := loop.CompactionSplit(msgs, keepLastN, keepFirst)
	if !splitOK {
		// "nothing to compact" is what this used to say, and it is what a caller
		// at 92% of the window read as "you are fine". The two numbers here ARE
		// the diagnosis, and the action follows from them.
		return connector.CompactResult{RunID: runID, Compacted: false, BeforeTokens: before, AfterTokens: before,
			Applied: "noop_keep_spans_all", Messages: len(msgs), KeepLastN: keepLastN,
			Reason: fmt.Sprintf("keep_last_n %d pins all %d message(s) of this session, leaving nothing to summarize — lower compaction.keep_last_n",
				keepLastN, len(msgs))}, nil
	}
	// pre_compact hooks may refuse the compaction — before the summary spends a
	// model call. Refused as a 409 naming the hook, so the caller knows why.
	hookIdent := s.storedRunHookIdentity(ctx, run)
	hookCtx := s.withHookRun(ctx, hookIdent)
	if s.hookDispatcher != nil {
		gate := s.hookDispatcher.RunGate(hookCtx, hookIdent, hooks.PhasePreCompact,
			hooks.LifecycleInfo{Trigger: "manual", ContextTokens: before})
		// Recorded on the run like the loop's own compaction records them. This
		// path has no loop emitter to hand them to — a terminal run has no loop,
		// and a live one is parked — so they go straight onto the transcript.
		// Before the refusal, so a refused compaction leaves its reason behind;
		// detached from the request, so a caller hanging up does not lose it.
		loop.EmitHookDecisions(func(ev providers.Event) {
			payload, merr := json.Marshal(ev)
			if merr != nil {
				return
			}
			if aerr := s.store.AppendEvent(context.WithoutCancel(ctx), runID, string(ev.Type), payload); aerr != nil {
				slog.Warn("compact: hook decision not recorded", "run_id", runID, "err", aerr)
			}
		}, providers.ToolUse{}, gate.Decisions)
		if gate.Denied {
			return connector.CompactResult{}, &compactErr{status: http.StatusConflict, code: "denied_by_hook",
				msg: "the compaction was refused: " + gate.Reason}
		}
	}
	summCtx := s.compactSummaryCtx(ctx, run)
	summary, serr := s.summarizeHoldingSlot(ctx, runID, func() (string, error) {
		return loop.Summarize(summCtx, provider, summaryModel, msgs[firstIdx:cut], targetPct)
	})
	if serr != nil {
		return connector.CompactResult{}, serr
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return connector.CompactResult{}, &compactErr{status: http.StatusBadGateway, msg: "summarization produced no text"}
	}
	// Names the skills whose text this compaction removes (RFC JN). Added
	// here so the live push and the stored marker carry the same summary.
	summary = loop.WithSkillsNote(summary, msgs, cut)
	keepN := len(msgs) - cut
	pinned := ""
	if firstIdx > 0 {
		for _, c := range msgs[0].Content {
			if c.Type == "text" {
				pinned += c.Text
			}
		}
	}
	after := estimateMessageTokens(loop.CompactionMessages(pinned, summary, msgs[cut:]))

	// ⚠️ REFUSE A COMPACTION THAT IS NOT SMALLER — the third site the refusal
	// was specified for, and the one the evidence actually came from: the
	// observed session's MANUAL compact went 14230 -> 14334 and was applied.
	// Both numbers were already computed here and never compared.
	//
	// Placed after `after :=` and BEFORE the push below, while the 200 is still
	// ours to write. Not in applyCompactSummary: by then the server has already
	// answered {compacted: true}, so a refusal there makes the transcript
	// disagree with the API response.
	//
	// `after >= before` exactly, not a margin — a 10% rule would have refused
	// the first GOOD compaction of that same session (36%).
	if after >= before {
		return connector.CompactResult{RunID: runID, Compacted: false, BeforeTokens: before, AfterTokens: after,
			Applied: "noop_not_smaller", Messages: len(msgs), KeepLastN: keepLastN,
			Reason: fmt.Sprintf("the summary is not smaller than what it replaces (%d -> %d tokens), so it was refused rather than applied",
				before, after)}, nil
	}

	// RFC BL P3: bank the span this compaction discards, for the manual path
	// (POST /v1/runs/{id}/compact + Context op=compact).
	//
	// Banked HERE rather than in the loop because this path summarizes outside
	// the loop and pushes the finished summary; the loop's applyCompactSummary
	// only swaps history and never calls maybeAutoCompact, so this cannot
	// double-bank. It covers the terminal case too, which never reaches the
	// loop at all. Best-effort: a compact must not fail because a queue write
	// did.
	//
	// ⚠️ BELOW the refusal, deliberately. It used to sit above the measurement,
	// so a compaction that was about to be rejected had already handed its span
	// to the consolidator — banking content that stays live in the history.
	if bank := s.bankCompactedSpanFn(agentDef, config.HarvestToMemoryEnabled(agentDef.Context), run.TenantID, run.UserID, run.Agent, runID, run.SessionID); bank != nil {
		if _, berr := bank(summCtx, msgs[firstIdx:cut]); berr != nil {
			slog.Warn("compact: memory_flush did not bank", "run_id", runID, "err", berr)
		}
	}

	// Apply. Live (local or cross-replica, routed by steerReg.Push): push the
	// compact control (summary + keep-N/keep-first) — the loop swaps its history
	// + emits the persisted marker. Terminal: no loop, so persist the marker here
	// for the next continuation.
	applied := "marker"
	if !terminal && s.steerReg != nil {
		_, pushErr := s.steerReg.Push(ctx, runID, steer.Message{
			Kind: steer.KindCompact, Text: summary, KeepN: keepN, KeepFirst: firstIdx > 0,
			Source: source, EnqueuedAt: time.Now(),
		})
		switch {
		case errors.Is(pushErr, steer.ErrQueueFull):
			return connector.CompactResult{}, &compactErr{status: http.StatusTooManyRequests, msg: "run input queue full; retry shortly", retryAfter: 1}
		case errors.Is(pushErr, steer.ErrRunNotFound):
			// Raced to terminal between GetRun and Push → fall through to marker.
		case pushErr != nil:
			return connector.CompactResult{}, &compactErr{status: http.StatusInternalServerError, msg: pushErr.Error()}
		default:
			applied = "live"
		}
	}
	if applied == "marker" {
		payload, merr := json.Marshal(providers.Event{
			Type: providers.EventContextCompaction,
			ContextCompaction: &providers.ContextCompactionEventInfo{
				Summary: summary, KeepN: keepN, KeepFirst: firstIdx > 0,
				BeforeTokens: before, AfterTokens: after, Trigger: "manual",
			},
		})
		if merr == nil {
			if aerr := s.store.AppendEvent(ctx, runID, string(providers.EventContextCompaction), payload); aerr != nil {
				return connector.CompactResult{}, &compactErr{status: http.StatusInternalServerError, msg: "persist compaction marker: " + aerr.Error()}
			}
		}
	}
	if s.hookDispatcher != nil {
		s.hookDispatcher.Observe(hookCtx, hookIdent, hooks.PhasePostCompact,
			hooks.LifecycleInfo{Trigger: "manual", BeforeTokens: before, AfterTokens: after})
	}
	return connector.CompactResult{RunID: runID, Compacted: true, BeforeTokens: before, AfterTokens: after, Applied: applied}, nil
}

// RecapSession produces a fresh SHORT summary of a whole chat (session) for the
// History tool's op=recap. It shares compactRunWithSource's summarize plumbing
// but not its prompt: a chat spans EVERY run, so it replays the full session
// transcript (like resume) rather than a single run's, it does NOT mutate the
// loop or persist a compaction marker — the History tool stores the returned
// text to sessions.summary — and it asks loop.Recap for the two-sentence gist
// that belongs beside a title in a chat list, not the long durable-context
// summary a compaction produces for an assistant to resume from. The tool has
// ALREADY enforced the scope fold on sessionID before calling this, so the
// lookup here trusts it.
//
// Wired onto History.Recap in main.go. Returns a clean error on every failure
// path (surfaced by the tool as an errResult) — never a panic.
func (s *Server) RecapSession(ctx context.Context, sessionID string) (string, error) {
	if s.store == nil {
		return "", errors.New("recap requires persistence")
	}
	sess, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		return "", errors.New("no chat for that session_id")
	}
	if sess.Retention == retentionmode.None {
		return "", errNoTraceSession
	}
	events, err := s.store.GetTranscript(ctx, sessionID)
	if err != nil {
		return "", fmt.Errorf("read transcript: %w", err)
	}
	msgs := replayTranscript(events)
	if len(msgs) == 0 {
		return "", errors.New("chat has no transcript to recap yet")
	}

	agentDef, ok := s.lookupAgent(s.sessionTeamScopeCtx(ctx, sessionID), sess.TenantID, sess.Agent)
	if !ok {
		return "", errors.New("the chat's agent no longer exists")
	}

	// RFC AX: carry the chat's operator-key restriction + user tier from its most
	// recent run (RunsForSession is oldest-first) so the summary call routes only
	// to tenant-keyable providers for a restricted tenant and against the right
	// tier overlay. No run yet ⇒ unrestricted, default tier — but a chat with no
	// run has no transcript, so we already returned above.
	restricted := false
	noUserScope := false
	userTier := ""
	// RFC IK: what the latest run was lent, so a lent name resolves for the
	// recap as for that run (as resume and compaction carry it).
	var credLend *runident.CredentialLend
	lendEligible := false
	userID := sess.UserID
	if runs, rerr := s.store.RunsForSession(ctx, sessionID); rerr == nil && len(runs) > 0 {
		last := runs[len(runs)-1]
		restricted = last.OperatorKeyRestricted
		noUserScope = last.CredentialsNoUserScope
		credLend = last.CredentialLend
		lendEligible = last.LendEligible
		userTier = last.UserTier
		if userID == "" {
			userID = last.UserID
		}
	}

	restricted = restricted || s.tenantDeniesOperatorKey(ctx, sess.TenantID)
	providerID, model, _, err := s.resolveAgentDef(ctx, agentDef, sess.TenantID, userID, sess.Agent, userTier, restricted)
	if err != nil {
		return "", fmt.Errorf("resolve provider/model: %w", err)
	}
	provider, err := s.providerFor(ctx, sess.TenantID, providerID)
	if err != nil {
		return "", fmt.Errorf("provider unavailable: %w", err)
	}

	// Prefer the agent's cheaper compaction model when configured — a recap is a
	// summarization call like compaction's, so the same cheap model suits it. Its
	// target_percentage is deliberately NOT read: that sizes a compaction summary
	// against the context window, while a recap is bounded by loop.RecapMaxChars.
	summaryModel := model
	if c := agentDef.Compaction; c != nil {
		if c.Model != nil && *c.Model != "" {
			summaryModel = *c.Model
		}
	}
	if summaryModel != model {
		if err := s.askPinnedModelUse(ctx, summaryModel); err != nil {
			return "", err
		}
	}

	// Same credential context a run's loopCtx / the compaction path carries: the
	// WithOperatorKeyAllowed stamp makes the Layer-2 driver backstop enforce RFC
	// AX for a restricted chat, and the resolver+identity route a restricted
	// tenant's OWN key correctly (mirrors compactRunWithSource / resume.go).
	summCtx := s.withRunCredentials(ctx)
	summCtx = providers.WithOperatorKeyAllowed(summCtx, !restricted)
	summCtx = tools.WithRunIdentity(summCtx, tools.RunIdentityValue{TenantID: sess.TenantID, UserID: userID,
		CredentialsNoUserScope: noUserScope || actingForAnother(ctx, sess.TenantID, sess.UserID),
		Retention:              summaryRetention(ctx, sess.Retention),
		CredentialLend:         credLend,
		LendEligible:           lendEligible})
	summCtx = tools.WithAgentName(summCtx, sess.Agent)
	summCtx = providers.WithCallObserver(summCtx, s.callObserver(""))
	summary, err := loop.Recap(summCtx, provider, summaryModel, msgs)
	if err != nil {
		return "", fmt.Errorf("summarize: %w", err)
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return "", errors.New("summarization produced no text")
	}
	return summary, nil
}

// compactSource mirrors handleRunInput's api-vs-webui source resolution.
func compactSource(r *http.Request) string {
	if hasSessionCookie(r) {
		return store.InterruptResolvedByWebUI
	}
	return store.InterruptResolvedByAPI
}

// estimateMessageTokens is a cheap chars/4 heuristic (no tokenizer) over message
// text + tool I/O — enough for the operator-facing "context compacted (N→M)"
// readout, not for billing.
func estimateMessageTokens(msgs []providers.Message) int {
	chars := 0
	for _, m := range msgs {
		for _, c := range m.Content {
			chars += len(c.Text) + len(c.ToolInput)
		}
	}
	return chars / 4
}

// handleListRunInterrupts serves GET /v1/runs/{run_id}/interrupts.
// Capped at 200 rows by the store; ordering is created_at DESC.
func (s *Server) handleListRunInterrupts(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		http.Error(w, "interrupts require persistence", http.StatusServiceUnavailable)
		return
	}
	runID := r.PathValue("run_id")
	if !validIdent(runID) {
		http.Error(w, "run_id must match [A-Za-z0-9_-]{1,128}", http.StatusBadRequest)
		return
	}
	statusFilter := r.URL.Query().Get("status")
	if statusFilter == "all" {
		statusFilter = ""
	}
	// Tenant-ownership via the accessor: it gates on the OWNING run's tenant
	// (interrupts have no tenant column — they inherit the run's). A
	// cross-tenant or unknown run folds into *store.ErrNotFound, which we map
	// to an empty list — indistinguishable from a real run with zero
	// interrupts, so the listing can't be a cross-tenant existence oracle.
	// A member lists only its own runs' questions, and another
	// user's run reads as one with none.
	if owns, err := s.callerOwnsRun(r.Context(), runID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	} else if !owns {
		writeJSON(w, http.StatusOK, map[string]any{"interrupts": []store.InterruptRow{}, "total": 0})
		return
	}
	rows, err := s.tenantStore(r.Context()).InterruptListByRun(r.Context(), runID, statusFilter)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			writeJSON(w, http.StatusOK, map[string]any{"interrupts": []store.InterruptRow{}, "total": 0})
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"interrupts": rows, "total": len(rows)})
}

// handleListUserInterrupts serves GET /v1/users/{user_id}/interrupts.
// Drives the Web UI inbox view. Same status filter as the run-scoped
// variant; defaults to pending (most useful view for "what do I need
// to answer?").
func (s *Server) handleListUserInterrupts(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		http.Error(w, "interrupts require persistence", http.StatusServiceUnavailable)
		return
	}
	userID := r.PathValue("user_id")
	if !connector.ValidUserID(userID) {
		http.Error(w, connector.UserIDRule, http.StatusBadRequest)
		return
	}
	statusFilter := r.URL.Query().Get("status")
	if statusFilter == "" {
		statusFilter = store.InterruptStatusPending
	}
	if statusFilter == "all" {
		statusFilter = ""
	}
	// Tenant-scope the inbox: a tenant principal sees only interrupts on its
	// own tenant's runs (the accessor passes the principal's tenant down to the
	// store JOIN); super-admin / legacy / open mode see all. Without this a
	// token could read another tenant's pending questions by guessing a
	// user_id (user_ids are not secret). Mirrors handleListUsers' scoping.
	// A member's inbox (isolated or not) is its own; another user's reads as
	// empty.
	if s.otherUsersRuns(r.Context(), userID) {
		writeJSON(w, http.StatusOK, map[string]any{"interrupts": []store.InterruptRow{}, "total": 0})
		return
	}
	rows, err := s.tenantStore(r.Context()).InterruptListByUser(r.Context(), userID, statusFilter)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// A token limited to certain agents sees only the questions of runs in
	// trees it could have started. The store's row bound applies first, so a
	// user with that many pending questions from other agents can show such a
	// token fewer of its own than exist: the inbox has no cursor to page with,
	// and a short inbox is the safe side of that trade.
	if tree := s.runTree(r.Context()); tree.Restricted() {
		kept := rows[:0]
		for _, row := range rows {
			if tree.Reaches(row.RunID) {
				kept = append(kept, row)
			}
		}
		rows = kept
	}
	writeJSON(w, http.StatusOK, map[string]any{"interrupts": rows, "total": len(rows)})
}

// hasSessionCookie reports whether a Web UI cookie (a session, or the legacy
// bearer cookie) authenticated the request — drives the resolved_by
// attribution.
func hasSessionCookie(r *http.Request) bool {
	_, ok := uiAuthFrom(r.Context())
	return ok
}

// writeJSON is a small helper for the new endpoints that avoids
// repeating the Content-Type + WriteHeader + Encode dance.
func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Warn("writeJSON encode failed", "err", err)
	}
}

// runStateMeta is the per-run identity bundle the finishRun* helpers
// need to publish a meaningful event on the runstate.Bus. Every call
// site (handleRuns / handleMessages / runSubAgent / connector
// spawn_run + their collision-fail / register-fail subpaths) has the
// fields in scope at the moment they call finishRun*; assembling the
// struct is one line at each site.
//
// Zero-valued meta is safe (every finishRun* helper nil-guards on
// s.runStateBus and publishes the event verbatim — the SSE handler's
// filter shape tolerates empty agent / user_id).
type runStateMeta struct {
	RunID         string
	AgentID       string
	Agent         string
	UserID        string
	TenantID      string // run's authoritative tenant — gates the user-agents stream
	ParentAgentID string
	// ParentRunID is the run that spawned this one; empty for a top-level run.
	// Reported to run_end hooks.
	ParentRunID string
	// IsTopLevel marks a TOP-LEVEL run (handleRuns / handleMessages / resume)
	// vs a sub-agent run (RFC AH Phase 2b). finishRun purges the run tree's
	// ephemeral volumes ONLY for a top-level run — a sub-agent completing must
	// NOT tear down the tree its siblings + parent still use. Defaults false
	// (a zero meta from an early-failure path never purges).
	IsTopLevel bool
	// RootRunID is the top-level run id at the root of this spawn tree, used
	// by finishRun to derive the ephemeral subtree to purge (RFC AH Phase 2b).
	// Set to the run's own id at every top-level site.
	RootRunID string
	// SessionID is the run's session, and RecapSessionOnEnd asks finishRun to
	// recap it in the background once the run has ended (RFC HE F3, D2a): set
	// for a top-level run of an agent with history_preload. A zero meta never
	// recaps.
	SessionID         string
	RecapSessionOnEnd bool
	// NeverStarted marks a walk that ended while it waited in its group.
	NeverStarted bool
	// ParentContext is the run's opaque tracking lineage, echoed on the
	// published RunStateEvent (v0.12.x).
	ParentContext *store.ParentContext
	// otelSpan is the top-level loomcycle.run span the four run-creation
	// sites open before kicking off the loop. finishRun* attaches final
	// attributes (usage totals, stop_reason, error status) to it via
	// lcotel.SetRunDone right before End() — End() itself is deferred at
	// the open site. nil-safe (zero meta from tests + early-failure
	// paths produces nil; SetRunDone is a no-op then).
	otelSpan trace.Span
}

// publishRunState fans out one event to the v0.9.x runstate.Bus.
// No-op when the bus isn't wired (tests / minimal embeddings).
func (s *Server) publishRunState(m runStateMeta, status, stopReason, errMsg string) {
	if s.runStateBus == nil {
		return
	}
	// The bus fans out to every replica (a Postgres NOTIFY in a cluster) and
	// to every stream watching the tenant. A no-trace run's text does not
	// ride it, whichever path is publishing.
	if s.runIsNoTrace(context.Background(), m.RunID) {
		stopReason, errMsg = store.SafeStopReason(stopReason), safeErrorText(errMsg)
	}
	evt := m.runStateEvent(status)
	evt.StopReason, evt.Error = stopReason, errMsg
	s.runStateBus.Publish(evt)
}

// runStateEvent is the run's identity on a transition to status. Shared by the
// lifecycle publish and the hold publish so the two cannot disagree about who
// a run is — a hold event missing the tenant would be dropped by a tenant's
// stream, and one missing parent_context by a walk's.
func (m runStateMeta) runStateEvent(status string) runstate.RunStateEvent {
	return runstate.RunStateEvent{
		RunID:         m.RunID,
		AgentID:       m.AgentID,
		Agent:         m.Agent,
		UserID:        m.UserID,
		TenantID:      m.TenantID,
		ParentAgentID: m.ParentAgentID,
		ParentRunID:   m.ParentRunID,
		Status:        status,
		ParentContext: m.ParentContext,
	}
}

// makeHeartbeat returns a callback the loop fires at each iteration.
// It updates runs.last_heartbeat_at via a fire-and-forget background
// context (the loop's ctx may be cancelled mid-write; the heartbeat
// shouldn't gate on it).
//
// nil store or runID makes this a no-op so v0.2 callers stay
// hands-off.
//
// The per-call timeout is sized for pool-saturation tolerance, not for
// heartbeat freshness. At the launch crest of the v0.12.9 x5000 load
// test (15 K agent runs, ~140 concurrent), 10 heartbeat UPDATEs timed
// out within a 1-second window because the pgxpool was briefly burst-
// saturated by concurrent Memory.set / Channel.publish / AppendEvent
// calls. The pool acquire blocked past the prior 1-second deadline,
// the inherited ctx fired, and the heartbeat logged "context deadline
// exceeded". The runs themselves were unaffected (heartbeats are
// advisory; the sweeper is the authority on stale-run detection), but
// the operator-visible noise + the theoretical risk of the sweeper
// misfiring on a slightly older last_heartbeat_at warranted a fix.
//
// 5 seconds is chosen because:
//   - Heartbeats fire once per loop iteration (~100-200ms cadence
//     with a mock provider; ~1-3s with a real provider). A 5s budget
//     means at most 1-2 missed beats under sustained pool saturation
//     before the next iteration arrives — and "1-2 missed beats" is
//     well within the sweeper's stale-detection window (60s+ by
//     default per `heartbeat.SweeperConfig`).
//   - The substrate-level retryOnTransientConn helper added in PR
//     #246 doesn't apply here because the error is ctx.DeadlineExceeded,
//     not SQLSTATE 53300. The fix is to give the heartbeat enough
//     budget to ride out the pool's natural acquire jitter.
func (s *Server) makeHeartbeat(runID string) func() {
	if s.store == nil || runID == "" {
		return nil
	}
	endedHere := s.runEndings.watch(runID)
	return func() {
		bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		switch err := s.store.UpdateHeartbeat(bg, runID); {
		case errors.Is(err, store.ErrRunNotRunning):
			if !endedHere.Load() {
				s.stopRunEndedElsewhere(bg, runID)
			}
		case err != nil:
			// Log only — never fail the run on a heartbeat hiccup.
			slog.Warn("store: UpdateHeartbeat failed", "run_id", runID, "err", err)
		}
	}
}

// finishRunWithCancel is the cause-aware version of finishRun. It
// inspects context.Cause(runCtx) to discriminate API-cancel
// (cancel.ErrCancelledByAPI sentinel attached) from client-disconnect
// (plain ctx.Canceled, no cause) and other errors. API-cancel writes
// status=cancelled with the reason; everything else falls through to
// finishRun's existing failed/completed logic.
//
// runCtx is the per-run ctx derived from the HTTP request ctx via
// context.WithCancelCause. ctx (the first arg) is the outer ctx used
// only by finishRun for its store write — passing both keeps the
// background-write fallback in finishRun reusable for both code paths.
func (s *Server) finishRunWithCancel(ctx context.Context, runCtx context.Context, runID string, res loop.RunResult, runErr error, meta runStateMeta) {
	// RFC HE F3: deferred FIRST so it runs LAST, after the terminal write
	// below, and starts the recap in the background — the run's completion
	// never waits on a summarisation call. Every ending counts (completed,
	// failed, cancelled, an idle end): each is a run end of the chat.
	if meta.IsTopLevel && meta.RecapSessionOnEnd {
		defer s.recapSessionAfterRun(runCtx, meta.SessionID)
	}
	// RFC AH Phase 2b: tear down this run tree's ephemeral volumes at
	// terminal — but ONLY for a TOP-LEVEL run (a sub-agent completing must
	// not purge the tree its parent + siblings still use). Deferred so it
	// fires after either terminal-write branch below. Re-derives the subtree;
	// best-effort (the sweeper backstops a fault).
	if meta.IsTopLevel {
		defer s.purgeEphemeralVolumesForRun(meta.RootRunID)
	}
	// Free any consolidation lease this run still holds. The pass releases its
	// own lease in a `finally`, which covers every path the JS can take — but not
	// the run being KILLED out from under it. A pass stopped by its wall-clock
	// budget, a cancel, or a crash therefore left the target leased until the TTL
	// elapsed, and every pass that fired in between refused to start with "target
	// busy". Measured on a benchmark deployment: one pass wedged on a sub-agent
	// call that never returned, was killed at its 25-minute budget, and its lease
	// then blocked ten further passes over the remaining five minutes.
	//
	// NOT gated on IsTopLevel, unlike the volume purge above: a lease belongs to
	// whichever run acquired it, and nothing stops a consolidator from running as
	// a sub-agent. Keyed on this run's own id for the same reason.
	//
	// Best-effort and deferred: it must fire on every terminal branch below, and a
	// fault here must never fail the run — the TTL is still the backstop it always
	// was. A run holding no lease frees 0 rows, which is the ordinary case.
	defer s.releaseConsolidationLease(runID)
	// RFC GW: release the workspaces THIS run opened. A workspace is pinned
	// to the run that opened it, not to the tree, so like the lease above it
	// is keyed on the run's own id and not gated on IsTopLevel: a sub-agent,
	// a team member, a resident, a scheduled or a resumed run each ends
	// here. A run parked for input or paused is still inside its loop and
	// does not reach this; one whose paused park ends on shutdown does, and
	// ReleaseRun keeps a paused run's workspaces for its resume.
	defer s.releaseWorkspacesForRun(runID)
	// RFC BK: close any resident interactive sub-agents this run opened — the
	// backstop for a parent that completes/errors without closing them itself. A
	// parent CANCEL already cascades to them (they register with ParentAgentID);
	// this defer covers the NORMAL-completion path the cascade misses. Fires on
	// every terminal branch below; a no-op when the run opened none.
	defer s.closeResidentChildrenOf(meta.AgentID)
	if cause := context.Cause(runCtx); errors.Is(cause, cancel.ErrCancelledByAPI) {
		// API-cancel terminal write. Reason text comes from the
		// optional wrapper; falls back to the sentinel string.
		reason := cancel.ReasonFromCause(cause)
		if reason == "" {
			reason = "cancelled by api"
		}
		s.finishRunCancelled(ctx, runID, res, reason, meta)
		return
	}
	// A batch child its join's deadline cut off (SpawnRunBatch). Checked by
	// cause, ahead of the caller branch below, which would name it by its
	// ctx error ("caller deadline exceeded") instead.
	if errors.Is(context.Cause(runCtx), errBatchJoinTimedOut) {
		s.finishRunCancelled(ctx, runID, res, errBatchJoinTimedOut.Error(), meta)
		return
	}
	// A run whose context was cancelled WITHOUT an API-cancel cause ended
	// because the caller went away — most commonly a CLIENT DISCONNECT on a
	// non-interactive run (its runCtx derives from the request ctx, so a
	// dropped connection cancels it), or an upstream/parent cascade. Record it
	// as a clean `cancelled`, not `failed: "context canceled"`: the run didn't
	// fail, the caller left. This is the difference between a status poll
	// seeing a tidy `cancelled` vs a half-written `failed` row (the symptom
	// JobEmber hit — its disconnected batch runs showed up as provider-ish
	// failures). finishRunCancelled writes the terminal row under a fresh
	// background ctx, so it persists even though runCtx is cancelled.
	//
	// A deadline on runCtx is the caller's too (a gRPC deadline, an MCP
	// spawn_run transport timeout, a consolidation pass's budget): the run
	// has no time limit of its own on its ctx — its max_wall_seconds ends it
	// through the API-cancel branch above. So it is a cancel, not a failure.
	if runCtx.Err() != nil && (errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded)) {
		reason := "client disconnected"
		switch {
		case errors.Is(runCtx.Err(), context.DeadlineExceeded):
			reason = "caller deadline exceeded"
		case !meta.IsTopLevel:
			reason = "parent run cancelled"
		}
		s.finishRunCancelled(ctx, runID, res, reason, meta)
		return
	}
	s.finishRun(ctx, runID, res, runErr, meta)
}

// terminalStatusOf is the status a run ends with. ONE rule, read by the terminal
// write (finishRunWithCancel / finishRun) and by anything that reports a run's
// outcome without reading its row back — a team member's SpawnResult — so the
// two cannot disagree.
//
// runCtx is the run's own context: its cancellation (an API cancel, or the
// caller going away) makes the run cancelled rather than failed. finishRun
// passes nil, because finishRunWithCancel has already taken those branches.
func terminalStatusOf(runCtx context.Context, res loop.RunResult, runErr error) store.RunStatus {
	if runCtx != nil {
		if errors.Is(context.Cause(runCtx), cancel.ErrCancelledByAPI) {
			return store.RunCancelled
		}
		if runCtx.Err() != nil && (errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded)) {
			return store.RunCancelled
		}
	}
	switch {
	case runErr != nil:
		return store.RunFailed
	case loop.EndsRejected(res.StopReason):
		// A reviewer turned the answer down with nothing to revise from, or
		// nobody ruled on it in time. Not a failure — the run did its work —
		// and not a completion either: the answer is one nobody accepted.
		return store.RunRejected
	}
	return store.RunCompleted
}

// finishRunFailedReason marks a run terminal with status=failed and
// the supplied error string, no usage. Used by the BLOCKING-fix paths
// where we created a run row but bailed before the loop ran (e.g.
// agent_id collision in the registry). Without this, those rows
// orphan at status=running and pollute ListActiveRunsByUser.
//
// Mirrors finishRun's structure: fresh background ctx with 5s timeout
// so the write isn't lost when the request ctx is already torn down.
func (s *Server) finishRunFailedReason(runID, reason string, meta runStateMeta) {
	// What is stored and traced of a no-trace run's failure is its class. The
	// run_end hooks get the reason itself, as for any run.
	stored := reason
	if s.runIsNoTrace(context.Background(), runID) {
		stored = safeErrorText(reason)
	}
	// v0.10.0 OTEL: stamp final attrs on the run span even when we
	// can't write to the store (s.store == nil path). Span.End() is
	// deferred at the open site, so failing to record here means the
	// span closes without stop_reason — survivable, but skipping the
	// store guard here gives operators consistent telemetry.
	lcotel.SetRunDone(meta.otelSpan, lcotel.RunDoneAttrs{
		StopReason: "failed",
		Err:        errors.New(stored),
	})
	if s.store == nil || runID == "" {
		return
	}
	// No result (RFC DI): the loop never ran, so there is no answer — the
	// reason is the run's error, and it already has a column.
	s.writeRunEnd(runEnd{runID: runID, status: store.RunFailed, errMsg: stored})
	s.publishRunState(meta, "failed", "", stored)
	s.observeRunEnd(meta, store.RunFailed, "", reason, "")
	// RFC AH Phase 2b: a top-level run that fails (incl. mid-flight panic in
	// the background-goroutine paths) must still purge its ephemeral subtree.
	// A no-op for the pre-loop collision/register-fail bails (no volumes were
	// created yet → the subtree doesn't exist).
	if meta.IsTopLevel {
		s.purgeEphemeralVolumesForRun(meta.RootRunID)
	}
}

// finishRunCancelled writes the terminal cancelled status with the
// supplied reason. Mirrors finishRun's structure (background ctx with
// 5s timeout) so the store write isn't lost when runCtx is cancelled.
//
// Note: the ctx parameter is intentionally ignored — the function
// always uses a fresh background ctx because at the call site BOTH
// the request ctx and the runCtx are typically already cancelled.
// The parameter is kept for signature parity with finishRun so the
// two are interchangeable at the call site (finishRunWithCancel
// dispatches to one or the other), but it's a no-op input. If you
// add real ctx propagation here, audit every caller.
func (s *Server) finishRunCancelled(_ context.Context, runID string, res loop.RunResult, reason string, meta runStateMeta) {
	// v0.10.0 OTEL: final attrs on the run span.
	lcotel.SetRunDone(meta.otelSpan, lcotel.RunDoneAttrs{
		InputTokens:     res.Usage.InputTokens,
		OutputTokens:    res.Usage.OutputTokens,
		CacheReadTokens: res.Usage.CacheReadTokens,
		StopReason:      "cancelled",
		Cancelled:       true,
	})
	if s.store == nil || runID == "" {
		return
	}
	usage := store.Usage{
		InputTokens:         res.Usage.InputTokens,
		OutputTokens:        res.Usage.OutputTokens,
		CacheCreationTokens: res.Usage.CacheCreationTokens,
		CacheReadTokens:     res.Usage.CacheReadTokens,
		Model:               res.Usage.Model,
		Provider:            res.Usage.Provider,

		// RFC IL: the long-TTL part of the cache writes, priced higher.
		CacheWriteLongTokens: res.Usage.CacheCreationLong,

		// RFC AV: carry the credential-source summary on cancel too, so a
		// partially-completed cancelled run still attributes its spend. Cost is set
		// below from the ledger (the calls that completed before cancel).
		CredentialSource:  runSummarySource(res.Usage),
		CredentialScopeID: res.Usage.CredentialScopeID,
		// RFC DI: a cancelled run keeps the text it had produced before the
		// cancel — often exactly what an operator stopped it to read.
		Result: runResultJSON(s.redactor, res),
	}
	// runs.cost = Σ(the run's per-call ledger) — the calls that completed before the
	// cancel. Authoritative over pricing cumulative tokens at the final model (which
	// disagrees on a mid-run fallback).
	s.writeRunEnd(runEnd{runID: runID, status: store.RunCancelled, stopReason: reason, usage: usage, costed: true})
	s.publishRunState(meta, "cancelled", reason, "")
	s.observeRunEnd(meta, store.RunCancelled, reason, "", res.FinalText)
}

// releaseWorkspacesForRun removes the workspaces runID opened: from the
// worker's disk and the store, or, with the worker away, marked releasing
// for its next attach. Best-effort: a fault is logged and left to the
// sweeper, never a failure of the run.
func (s *Server) releaseWorkspacesForRun(runID string) {
	if s.workspaces == nil || runID == "" {
		return
	}
	// Its own deadline: the run's context is already over here.
	bg, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.workspaces.ReleaseRun(bg, runID); err != nil {
		slog.Warn("workspace release at run end failed; the sweeper retries", "run_id", runID, "err", err)
	}
}

// releaseConsolidationLease frees the memory-cursor lease owned by runID, if it
// holds one. See the call site in finishRunWithCancel for why this exists.
//
// Logged only when it actually freed something: a line per run would be noise on
// a deployment where no run consolidates, while a freed lease is worth knowing
// about because it means a pass did not finish on its own terms.
func (s *Server) releaseConsolidationLease(runID string) {
	if s.store == nil || runID == "" {
		return
	}
	// Its own short deadline: the run's context is already cancelled by the time
	// a killed run reaches here, so inheriting it would guarantee the release is
	// skipped in exactly the case it exists for.
	bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	n, err := s.store.MemoryCursorReleaseByOwner(bg, runID)
	if err != nil {
		slog.Warn("consolidation lease release failed", "run_id", runID, "err", err)
		return
	}
	if n > 0 {
		slog.Info("consolidation lease released on run end — the pass did not release it itself", "run_id", runID, "targets", n)
	}
}

// purgeEphemeralVolumesForRun tears down a TOP-LEVEL run tree's ephemeral
// volumes at completion (RFC AH Phase 2b): a FENCED os.RemoveAll of
// <dynamic_root>/_ephemeral/<root_run_id>/ + the ephemeral_volume_defs rows.
// Best-effort + logged — a purge fault must never fail the run (the sweeper
// backstops it). No-op when no dynamic_root is configured (no ephemeral
// volumes could exist) or rootRunID is empty.
//
// Gated to top-level runs by the caller (meta.IsTopLevel): a sub-agent
// completing must NOT purge the tree its parent + siblings still use. A
// detached walk can outlive the top-level run, so while one holds the tree
// the purge is left to the last walk's end (runTreeHolds).
func (s *Server) purgeEphemeralVolumesForRun(rootRunID string) {
	if rootRunID == "" || s.runTrees.deferPurge(rootRunID) {
		return
	}
	s.treeSets.drop(rootRunID)
	// RFC AA SQL Memory: roll back any explicit transactions this run tree left
	// open (Phase 3a) — releasing their pinned scope connections — BEFORE
	// dropping the run-scope database (an open txn on the run scope would hold a
	// connection the drop needs). Then drop the run-scope SQL database for this
	// top-level run. Independent of dynamic volumes (a deployment may run SQL
	// Memory without any dynamic_root), so it happens BEFORE the volume
	// early-return. Best-effort + logged — a fault must never fail the run.
	if s.sqlMem != nil {
		s.sqlMem.RollbackRunTxns(rootRunID)
		if _, err := s.sqlMem.DropRunScope(rootRunID); err != nil {
			slog.Warn("sqlmem run-scope drop failed", "run_id", rootRunID, "err", err)
		}
	}
	if s.store == nil {
		return
	}
	dynRoot, ok := builtin.DynamicVolumeRoot(s.cfg())
	if !ok {
		return // no dynamic root → no ephemeral volumes possible
	}
	// FENCED RemoveAll of the per-run ephemeral subtree (re-derived; never a
	// stored path). removed=false when it was already gone (nothing to do).
	if _, err := builtin.PurgeEphemeralRunTree(dynRoot, rootRunID, "ephemeral inline purge"); err != nil {
		slog.Warn("ephemeral inline purge failed", "run_id", rootRunID, "err", err)
	}
	bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := s.store.EphemeralVolumeDeleteByRun(bg, rootRunID); err != nil {
		slog.Warn("ephemeral inline purge: delete rows failed", "run_id", rootRunID, "err", err)
	}
	s.forgetInboxProvenance(bg, rootRunID)
}

// inboxService is the deployment's side of the run inbox (RFC FF): where it
// may be made, what records it, and its caps.
func (s *Server) inboxService() inbox.Service {
	svc := inbox.Service{}
	if s.store != nil {
		svc.Store = s.store
	}
	cfg := s.cfg()
	if cfg == nil {
		return svc
	}
	svc.DynamicRoot, _ = builtin.DynamicVolumeRoot(cfg)
	svc.MaxFileBytes = cfg.Env.FileMaxBytes
	svc.MaxTreeBytes = cfg.Env.FileInboxMaxBytes
	for name := range cfg.Volumes {
		svc.StaticVolumeNames = append(svc.StaticVolumeNames, name)
	}
	return svc
}

// withEphemeralRecord attaches what a run reads of its tree's recorded
// ephemeral volumes: the mode check a write makes, and the records a lookup of
// a name the in-memory set lacks falls back to. Both read the rows every
// replica reads, which is how a run sees what a run of its tree on another
// replica did after it started.
func (s *Server) withEphemeralRecord(ctx context.Context, rootRunID string) context.Context {
	ctx = tools.WithEphemeralModeCheck(ctx, s.ephemeralModeCheck(rootRunID))
	return tools.WithEphemeralRecords(ctx, s.ephemeralRecords(rootRunID))
}

// ephemeralRecords reads the tree's recorded ephemeral volumes and places
// each on this replica's disk. The path is derived from this replica's
// dynamic root and the name, never taken from the row: a row is data any
// replica wrote. A volume whose directory is not here (a link, a path
// outside the root, or simply absent) is reported Elsewhere.
func (s *Server) ephemeralRecords(rootRunID string) tools.EphemeralRecords {
	if s.store == nil || rootRunID == "" {
		return nil
	}
	return func(ctx context.Context) ([]tools.EphemeralRecord, error) {
		rows, err := s.store.EphemeralVolumeListByRun(ctx, rootRunID)
		if err != nil {
			return nil, err
		}
		dynRoot, haveRoot := builtin.DynamicVolumeRoot(s.cfg())
		out := make([]tools.EphemeralRecord, 0, len(rows))
		for _, r := range rows {
			if dynvol.ValidName(r.Name) != nil {
				continue
			}
			var body struct {
				Mode string `json:"mode"`
			}
			if err := json.Unmarshal(r.Definition, &body); err != nil {
				continue
			}
			rec := tools.EphemeralRecord{Name: r.Name, ReadOnly: body.Mode == "ro", Elsewhere: true}
			if haveRoot {
				path := dynvol.DerivedEphemeralPath(dynRoot, rootRunID, r.Name)
				if r.Name == inbox.Name {
					// A chat's inbox is its session's, not the tree's (RFC
					// HE F2); the tree's live state says which.
					path = inbox.Path(dynRoot, rootRunID, s.treeSets.sessionOf(rootRunID))
				}
				if dynvol.AssertInsideRoot(dynRoot, path) == nil {
					if fi, err := os.Lstat(path); err == nil && fi.IsDir() {
						rec.Root, rec.Elsewhere = path, false
					}
				}
			}
			out = append(out, rec)
		}
		return out, nil
	}
}

// ephemeralModeCheck returns the check a write to one of the tree's ephemeral
// volumes makes against the stored rows (tools.WithEphemeralModeCheck). The
// rows are what every replica reads, so this is how a volume made read-only
// by a run of the tree on another replica is read-only here.
func (s *Server) ephemeralModeCheck(rootRunID string) tools.EphemeralModeCheck {
	if s.store == nil || rootRunID == "" {
		return nil
	}
	return func(ctx context.Context, name string) (bool, error) {
		rows, err := s.store.EphemeralVolumeListByRun(ctx, rootRunID)
		if err != nil {
			return false, err
		}
		for _, r := range rows {
			if r.Name != name {
				continue
			}
			var body struct {
				Mode string `json:"mode"`
			}
			if err := json.Unmarshal(r.Definition, &body); err != nil {
				return false, fmt.Errorf("its record is unreadable: %w", err)
			}
			return body.Mode == "ro", nil
		}
		return false, errors.New("it is no longer recorded for this run")
	}
}

// rehydrateEphemeralVolumes builds a run-scoped EphemeralVolumeSet from the
// ephemeral_volume_defs rows a run created before it was paused/snapshotted
// (RFC AH Phase 2b). Used by the resume path so a resumed paused run keeps
// in-memory resolution of its own ephemeral volumes (the rows + on-disk dirs
// survive because the sweeper skips paused runs). Best-effort: a store fault
// or a malformed row body is logged + skipped, returning whatever resolved
// (an empty set in the worst case — the agent can re-create).
func (s *Server) rehydrateEphemeralVolumes(ctx context.Context, rootRunID string) *tools.EphemeralVolumeSet {
	set := tools.NewEphemeralVolumeSet()
	s.loadEphemeralVolumes(ctx, rootRunID, set)
	return set
}

// loadEphemeralVolumes adds the tree's stored ephemeral volumes to set. It
// only ever adds a volume or makes one read-only: a volume the set already
// holds as read-only stays so whatever the row says, so loading into a set
// other runs are using cannot hand back write access.
func (s *Server) loadEphemeralVolumes(ctx context.Context, rootRunID string, set *tools.EphemeralVolumeSet) *tools.EphemeralVolumeSet {
	read := s.ephemeralRecords(rootRunID)
	if read == nil {
		return set
	}
	recs, err := read(ctx)
	if err != nil {
		slog.Warn("ephemeral rehydrate failed", "run_id", rootRunID, "err", err)
		return set
	}
	for _, r := range recs {
		// A volume whose files are not on this replica stays out of the set:
		// a lookup of its name then finds it in the record and says where
		// it is, instead of resolving to a directory that is not here.
		if r.Elsewhere {
			continue
		}
		// Add keeps an entry read-only, so a row read before another run's
		// set_mode cannot hand write access back.
		set.Add(r.Name, tools.EphemeralVolumeRef{Root: r.Root, ReadOnly: r.ReadOnly})
	}
	return set
}

// finishRun marks the run terminal in the store. status is derived from
// runErr: nil → completed, non-nil → failed. ctx may already be cancelled
// (the client disconnected); the write runs on its own context, and is tried
// again in the background when it fails (writeRunEnd).
func (s *Server) finishRun(_ context.Context, runID string, res loop.RunResult, runErr error, meta runStateMeta) {
	// A no-trace run's error reaches the span, the row and the run-state bus
	// as its class and nothing else. Reduced here, where the error is still
	// in hand to classify. The run_end hooks get what they always got: a hook
	// is the operator's own endpoint, and what it is sent is the operator's
	// choice, not something the runtime stores.
	spanErr := runErr
	if runErr != nil && s.runIsNoTrace(context.Background(), runID) {
		spanErr = errors.New(noTraceErrorText(runErr))
	}
	// v0.10.0 OTEL: final attrs on the run span. Runs through this
	// path on both completion + non-cancel failure. runErr maps to
	// Error span status; the rest are scalar attribute writes.
	lcotel.SetRunDone(meta.otelSpan, lcotel.RunDoneAttrs{
		InputTokens:     res.Usage.InputTokens,
		OutputTokens:    res.Usage.OutputTokens,
		CacheReadTokens: res.Usage.CacheReadTokens,
		StopReason:      res.StopReason,
		Err:             spanErr,
		// The stored status, so a rejected run is not counted a completion.
		Status: string(terminalStatusOf(nil, res, runErr)),
	})
	if s.store == nil || runID == "" {
		return
	}
	bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// The assistant half of the trace index, if the operator asked for it. Here
	// because a turn boundary only exists once the run is done — assistant text is
	// persisted one row per streamed delta. No-op when the flag is off, which is the
	// default, so an ordinary completion does no extra work.
	s.indexAssistantTurns(bg, runID, meta)
	status := terminalStatusOf(nil, res, runErr)
	errMsg := ""
	if runErr != nil {
		errMsg = spanErr.Error()
	}
	hookErr := ""
	if runErr != nil {
		hookErr = runErr.Error()
	}
	usage := store.Usage{
		InputTokens:         res.Usage.InputTokens,
		OutputTokens:        res.Usage.OutputTokens,
		CacheCreationTokens: res.Usage.CacheCreationTokens,
		CacheReadTokens:     res.Usage.CacheReadTokens,
		Model:               res.Usage.Model,
		Provider:            res.Usage.Provider,

		// RFC IL: the long-TTL part of the cache writes, priced higher.
		CacheWriteLongTokens: res.Usage.CacheCreationLong,

		// RFC AV: per-run credential-source summary is the last iteration's key;
		// the exact per-call split lives in token_usage. Cost is set below from the
		// ledger (not priced here) so runs.cost == Σ(ledger).
		CredentialSource:  runSummarySource(res.Usage),
		CredentialScopeID: res.Usage.CredentialScopeID,
		// RFC DI: the answer, written with the terminal status. A failed run
		// keeps whatever text it had produced before the failure.
		Result: runResultJSON(s.redactor, res),
	}
	// runs.cost is the SUM of the run's per-call ledger costs (authoritative) — NOT
	// the final model × cumulative tokens, which disagrees with the ledger on a
	// mid-run fallback. All EventUsage rows are written synchronously (via
	// makeRecordingEmit) before finishRun runs, so the ledger is complete here.
	s.writeRunEnd(runEnd{runID: runID, status: status, stopReason: res.StopReason, usage: usage, errMsg: errMsg, costed: true})
	s.publishRunState(meta, string(status), res.StopReason, errMsg)
	s.observeRunEnd(meta, status, res.StopReason, hookErr, res.FinalText)
}

// observeRunEnd reports a run's end to its run_end hooks, off the finishing
// path: observe only, so nothing waits for them. After the terminal row is
// written, so a hook that reads the run back sees it finished.
func (s *Server) observeRunEnd(meta runStateMeta, status store.RunStatus, stopReason, errMsg, finalText string) {
	if s.hookDispatcher == nil || meta.RunID == "" {
		return
	}
	ident := hooks.Identity{
		Agent: meta.Agent, UserID: meta.UserID, AgentID: meta.AgentID, Tenant: meta.TenantID,
		RunID: meta.RunID, ParentRunID: meta.ParentRunID,
	}
	// The run is over: its hooks fire this once more and are then forgotten.
	defer s.runHookSets.Delete(meta.RunID)
	ctx := s.withHookRun(context.Background(), ident)
	var walk *hooks.WalkInfo
	if s.store != nil && s.hookDispatcher.Matches(ctx, ident, hooks.PhaseRunEnd) {
		// Not meta.RootRunID: most metas carry none, and a resumed run's may
		// be its own id for want of the real one.
		if run, err := s.store.GetRun(ctx, meta.RunID); err == nil {
			ident.RootRunID = store.ServedRootRunID(ctx, s.store.GetRun, run)
			if walk = walkInfoOf(run); walk != nil {
				walk.Started = !meta.NeverStarted
			}
		}
	}
	s.hookDispatcher.Observe(ctx, ident, hooks.PhaseRunEnd,
		hooks.LifecycleInfo{Status: string(status), StopReason: stopReason, Error: errMsg, FinalText: finalText, Walk: walk})
}

// withHookRun puts the run a hook fires for on its context, for a hook fired
// outside the run's own loop (a manual compaction, the run's end). A code body's
// Interruption call is recorded on that run, and refuses without one.
func (s *Server) withHookRun(ctx context.Context, ident hooks.Identity) context.Context {
	ctx = hooks.WithSet(ctx, s.runHookSet(ident.RunID))
	rid := tools.RunIdentityValue{UserID: ident.UserID, AgentID: ident.AgentID, TenantID: ident.Tenant}
	// A hook's code body can call tools as the run. For a no-trace run they
	// have to know it is one, here as inside its loop: a question asked from
	// a run_end hook would be stored like any other.
	if s.runIsNoTrace(ctx, ident.RunID) {
		rid.Retention = retentionmode.None
	}
	// So do its webhook headers' $cred: references, which resolve no more
	// widely than the run's own: a trigger's run may not take its user's own
	// credential. The row is the only record of that here; a row that cannot
	// be read withholds the user's scope rather than grant it.
	if ident.UserID != "" {
		rid.CredentialsNoUserScope = true
		if s.store != nil {
			if run, err := s.store.GetRun(ctx, ident.RunID); err == nil {
				rid.CredentialsNoUserScope = run.CredentialsNoUserScope
				// RFC IK: a lent name resolves for the hook as for the run.
				rid.CredentialLend = run.CredentialLend
				rid.LendEligible = run.LendEligible
			}
		}
	}
	ctx = tools.WithRunIdentity(ctx, rid)
	ctx = tools.WithRunID(ctx, ident.RunID)
	return tools.WithAgentName(ctx, ident.Agent)
}

// authMiddleware moved to auth_principal.go (RFC L): it now resolves the
// bearer to an auth.Principal (tenant + subject + scopes), stamps it into
// ctx, and enforces the route's required scope. The legacy
// LOOMCYCLE_AUTH_TOKEN keeps working via the principal-resolution
// fallback until an admin-scoped OperatorTokenDef exists.

// validIdent reports whether s is a valid agent_id, run_id or other runtime
// id (a user id is connector.ValidUserID, which also takes gate subjects). Charset
// matches the spec: [A-Za-z0-9_-] with length 1..128. Used to refuse
// malformed input at the HTTP boundary so SQL queries and registry
// keys stay sane (no embedded slashes that could confuse URL routing,
// no whitespace that could land in a stop_reason field).
func validIdent(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '_', r == '-':
			continue
		default:
			return false
		}
	}
	return true
}

// validateParentContext delegates to connector.ValidateParentContext so
// every wire surface (HTTP, MCP, gRPC) bounds the opaque tracking fields
// identically — one source of truth, mirroring ValidateUserCredentialsMap.
func validateParentContext(pc *store.ParentContext) (string, bool) {
	return connector.ValidateParentContext(pc)
}

// validUserBearer reports whether s is a valid per-run MCP bearer
// token. Charset: [A-Za-z0-9._\-+/=], length 16..512. Matches §5.1 of
// per-run-mcp-bearer-plan: covers JWT shape (base64url + dots + maybe
// padding) and opaque tokens. Empty is rejected here — callers that
// want no bearer omit the field entirely (handled by an empty-check
// before invoking this validator).
func validUserBearer(s string) bool {
	if len(s) < 16 || len(s) > 512 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '.', r == '_', r == '-', r == '+', r == '/', r == '=':
			continue
		default:
			return false
		}
	}
	return true
}

// newAgentID produces a fresh agent_id when the caller didn't supply
// one (or when sub-agents need their own). Same shape as session/run
// IDs: short prefix + 16 hex chars (8 random bytes = 64 bits of entropy).
func newAgentID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "a_" + hex.EncodeToString(b[:])
}

// toolNames returns the names of a slice of tools — used to populate
// the per-run RunPolicy.Tools value for tools that need a runtime
// view of "what this agent can use" (e.g. the Skill tool's subset
// check on each call).
func toolNames(ts []tools.Tool) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.Name())
	}
	return out
}

// filterTools applies the agent + caller allowlists to the registered builtins.
// Glob suffixes ("mcp__brave-search__*") work via internal/tools/policy. The
// agent's "-Name" removals are applied after the match, so a glob that covers
// a removed default tool does not grant it.
//
// It is also where a resolution-time default tool (Calc) joins the agent's
// list (config.EffectiveTools): every run's toolset (fresh, resumed, sub-run,
// pinned version, team-local, registered) is built here, and no stored or
// hashed tools list carries it. A caller's tools list still narrows it away.
func filterTools(all []tools.Tool, agentAllowed, callerAllowed []string) []tools.Tool {
	grants, removed := config.SplitTools(config.EffectiveTools(agentAllowed))
	if len(grants) == 0 {
		return nil
	}
	available := make([]string, 0, len(all))
	byName := make(map[string]tools.Tool, len(all))
	for _, t := range all {
		available = append(available, t.Name())
		byName[t.Name()] = t
	}
	allowed := policy.Apply(available, grants, callerAllowed)
	out := make([]tools.Tool, 0, len(allowed))
	for _, name := range allowed {
		if config.ToolRemoved(name, removed) {
			continue
		}
		if t, ok := byName[name]; ok {
			out = append(out, t)
		}
	}
	return out
}

// emitInertCapabilityWarnings reports every tool this agent holds and cannot
// use, once, at run start.
//
// It rides the run's own event channel rather than being appended to the
// transcript directly, so it reaches a live SSE or gRPC consumer AND is
// persisted — the same path the budget warnings take, for the same reason: a
// condition an operator needs at the moment the run begins is no use only in a
// transcript they have to go and fetch.
//
// Once per RUN, not per call. The condition is a property of the definition
// rather than of any invocation, and repeating it each time the model reached
// for the tool would bury it under itself.
func emitInertCapabilityWarnings(def config.AgentDef, emit func(providers.Event)) {
	for _, g := range config.InertToolGrants(def) {
		emit(providers.Event{
			Type: providers.EventCapabilityInert,
			Text: g.Message,
			CapabilityInert: &providers.CapabilityInertInfo{
				Tool: g.Tool, Gate: g.Gate, Message: g.Message,
			},
		})
	}
}
