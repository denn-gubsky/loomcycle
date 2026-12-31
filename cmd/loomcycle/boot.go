package main

import (
	"context"
	"net/http"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	a2aapi "github.com/denn-gubsky/loomcycle/internal/api/a2a"
	lchttp "github.com/denn-gubsky/loomcycle/internal/api/http"
	webhookapi "github.com/denn-gubsky/loomcycle/internal/api/webhook"
	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auditchain"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/conversion/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/fluideffects"
	"github.com/denn-gubsky/loomcycle/internal/help"
	"github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/memory/backends/inprocess"
	"github.com/denn-gubsky/loomcycle/internal/memory/reranker"
	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/pause"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/redact"
	"github.com/denn-gubsky/loomcycle/internal/resolve"
	"github.com/denn-gubsky/loomcycle/internal/runstate"
	"github.com/denn-gubsky/loomcycle/internal/search"
	"github.com/denn-gubsky/loomcycle/internal/skills"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tenanttelemetry"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp"
	"github.com/denn-gubsky/loomcycle/internal/useraddr"
	"github.com/denn-gubsky/loomcycle/internal/webhookout"
	wsdispatch "github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"

	googlegrpc "google.golang.org/grpc"
)

// boot carries what the server's boot phases hand to one another. main runs
// the phases in order; each reads what an earlier one left here and adds its
// own. A dependency built late but needed by something built earlier (a
// closure that runs only once the process serves) is read from here at call
// time, never copied, so it sees the value assigned after it was built.
type boot struct {
	// From the command line.
	mcpMode     bool
	cfgPaths    []string
	presetFlags []string

	cfg          *config.Config
	otelShutdown func(context.Context) error
	// logRedactor masks secrets in log lines (setupLogging);
	// otelHeaderSecrets are the collector header values read from
	// LOOMCYCLE_OTEL_EXPORTER_OTLP_HEADERS_FILE, registered with it at
	// initTelemetry and with the server's at-rest redactor once it exists.
	logRedactor       *redact.Redactor
	otelHeaderSecrets []string

	// initTelemetry / wireTenantTelemetry: a tenant's own trace export. All
	// nil while LOOMCYCLE_TENANT_TELEMETRY is off.
	tenantTelemetryCfg tenanttelemetry.Config
	tenantRouter       *lcotel.TenantRouter
	tenantTelemetry    *tenanttelemetry.Manager

	// buildProviders
	secrets *secretSink
	pr      *providerResolver
	sem     *concurrency.Semaphore

	// buildTools. allTools is the agent-available catalog; later phases
	// (MCP, A2A, the decision models) append to it until the server is built.
	allTools               []tools.Tool
	staticHosts            []string
	searchRegistry         *search.Registry
	searchResolver         *search.Resolver
	searchHostKeys         map[string]string
	skillSet               *skills.Set
	helpSet                *help.Set
	embedder               providers.Embedder
	skillTool              *builtin.SkillTool
	memoryTool             *builtin.Memory
	channelBus             *channels.Bus
	channelScheduler       *channels.Scheduler
	channelTool            *builtin.Channel
	agentDefTool           *builtin.AgentDef
	skillDefTool           *builtin.SkillDef
	teamDefTool            *builtin.TeamDef
	volumeDefTool          *builtin.VolumeDef
	gitTool                *builtin.Git
	credentialDefTool      *builtin.CredentialDef
	cryptoTool             *builtin.Crypto
	calcTool               *builtin.Calc
	webhookTool            *builtin.Webhook
	outboundWebhookDefTool *builtin.OutboundWebhookDef
	// webhookOutbox delivers queued sends (RFC HX P3); started with the
	// background workers. webhookOutAudit is the audit sink's recorder for
	// outbound webhook attempts, nil when there is no sink; the outbox reads
	// it at each attempt because the sink is wired after the outbox is built.
	// webhookSender is the sender they share, which the channel feed checks
	// each delivery with before queuing it (RFC HX P4).
	webhookOutbox   *webhookout.Outbox
	webhookOutAudit func(webhookout.Line)
	webhookSender   *webhookout.Sender
	pathTool        *builtin.Path
	documentTool    *builtin.Document
	fileTool        *builtin.File

	// designSystemDefTool is RFC HM Amendment 4 §A4.9's stored designs.
	designSystemDefTool *builtin.DesignSystemDef

	// conversion is the conversion worker pool (RFC GO); nil in mode
	// inprocess, where none is started.
	conversion *dispatch.Dispatcher
	// workspace is the workspace worker dispatcher (RFC GW); nil while
	// workspace.mode is off. workerSrv is the worker endpoint's server both
	// dispatchers register on; nil when neither runs.
	workspace *wsdispatch.Dispatcher
	workerSrv *googlegrpc.Server
	// workspaceTool is the Workspace tool; workspaces is its bookkeeping
	// (RFC GW), nil while workspace.mode is off or there is no store.
	workspaceTool *builtin.Workspace
	// surfaceTool is the Surface tool (RFC HM): FluidUI surfaces over the
	// Workspace tool's workspaces and their channels.
	surfaceTool *builtin.Surface
	// fluidEffects carries one-off effects to surfaces' open pages (RFC IR
	// §11); nil while workspace.link is off.
	fluidEffects     *fluideffects.Hub
	workspaces       *lifecycle.Manager
	historyTool      *builtin.History
	evaluationTool   *builtin.Evaluation
	interruptionTool *builtin.Interruption
	contextTool      *builtin.Context
	identityTool     *builtin.Identity
	// toolStepHook is told the name of each buildTools step as it starts. A
	// test seam only, nil in production: the order pin
	// (TestBuildTools_StepsRunInCatalogOrder) records through it.
	toolStepHook func(step string)

	// buildMCP
	dynamicMCPRegistry *mcp.DynamicRegistry
	mcpPool            *mcp.Pool
	// mcpFeedTools finds and calls the MCP tools of FluidUI mcp feeds (RFC
	// HR §3.5), for the Surface tool's check and the feed runner's calls.
	mcpFeedTools *mcp.FeedTools
	// aclResolver and aclMode are the access-control resolver and the
	// deployment's mode (wireAuth): the feed runner reads an mcp feed's
	// caller's rules again before each call (RFC HR §3.5).
	aclResolver      *aclres.Resolver
	aclMode          authz.Mode
	mcpServerDefTool *builtin.MCPServerDef
	skippedStaticMCP map[string]bool
	mcpLazyResolver  *mcp.LazyResolver
	// credSubstitute resolves $cred:<name> tokens in an http MCP server's
	// headers against the tenant credential store, per request from the run
	// identity (RFC AR). The MCP pool's build callback is handed a pointer to
	// it, and the static servers are dialed before the credential engine
	// exists, so their clients read it at each request (lateCredSubstitute),
	// never at build. Assigned once the credential engine exists.
	credSubstitute func(ctx context.Context, s, targetURL string) (string, []string, error)
	// oauthMgr connects, refreshes and disconnects OAuth credentials (RFC
	// GB); its pollers run under bgCtx, its outcomes go to auditSink.
	oauthMgr *credential.OAuthManager

	// openAndMigrateStore
	storeIface store.Store

	// wireMemory, wireCredentials
	inProcBackend *inprocess.Backend
	accessFlusher *memory.AccessFlusher
	rerankModel   reranker.Reranker
	credSealer    *credential.Sealer
	credEngine    *credential.Engine
	peerCreds     *builtin.PeerCredentials
	credResolver  providers.CredentialResolver
	credKeyable   func(ctx context.Context, tenantID, agentName, userID, name string) bool
	ownKey        func(tenant, name, baseURL string) providers.KeySource
	credHolder    func(ctx context.Context, tenantID, agentName, userID, name string) (scope, scopeID string, ok bool)

	// deploymentLabel is the shared tenant's label in the git commit
	// author's fallback address (RFC IF Q3a), resolved from the store in
	// wireCredentials and shared by the Git and Workspace tools, the
	// Context tool and the HTTP server.
	deploymentLabel *useraddr.DeploymentLabel
	// srv is the HTTP server every transport routes through. It is nil until
	// buildServer; closures built before then (registerSecret) read it here
	// at call time.
	srv *lchttp.Server
	// bootAuthConfigured is the open-mode decision made right after srv is
	// built (RFC ES #8); startBackground repeats the warning while it is false.
	bootAuthConfigured bool

	// openAudit: the audit sink every recorder shares — the store-backed
	// chain, the JSONL file, or both. Nil when neither is on: recorders
	// treat a nil sink as "nothing durable is written".
	auditSink audit.Sink
	// auditStream is the store-backed audit stream openAudit opened, or nil.
	auditStream *auditchain.StoreSink
	// auditRetentionKeys verify a chain and sign the anchor the retention
	// sweeper leaves when it prunes it; nil when LOOMCYCLE_AUDIT_RETENTION_DAYS
	// keeps every row.
	auditRetentionKeys *auditchain.ChainKeys

	// The rest of the server build.
	hookDefTool     *builtin.HookDef
	sqlMemMgr       *sqlmem.Manager // nil when SQL Memory is off
	sysPublisher    *channels.StorePublisher
	runStateBus     *runstate.Bus
	heartbeatSpecs  []channels.HeartbeatSpec
	heartbeatRunner *channels.HeartbeatRunner // nil when no heartbeat channel is declared
	resolver        *resolve.Resolver
	a2aServer       *a2aapi.Server       // nil when A2A is off
	webhookReceiver *webhookapi.Receiver // nil when webhooks are off
	httpServer      *http.Server

	// Background work. bgCtx is the context every background goroutine runs
	// under; the shutdown cancels it first. countFlusherDone closes when the
	// webhook delivery-count flusher has returned.
	bgCtx             context.Context
	bgCancel          context.CancelFunc
	countFlusherDone  chan struct{}
	advisoryLock      *coord.AdvisoryLock // nil in single-replica mode
	jobLock           jobLocker           // nil in single-replica mode; for work that runs for minutes
	pauseMgrRef       *pause.Manager
	sessionGCInterval time.Duration
	sessionGCMaxIdle  time.Duration

	// startListeners
	grpcSrv       *googlegrpc.Server // nil unless LOOMCYCLE_GRPC_ADDR is set
	metricsServer *http.Server       // nil unless LOOMCYCLE_METRICS_LISTEN is set

	// cleanups replace the defers main once held; see runCleanups.
	cleanups []func()
}

// addCleanup registers f to run when main returns.
func (b *boot) addCleanup(f func()) { b.cleanups = append(b.cleanups, f) }

// runCleanups runs the registered cleanups last first, as the defers they
// replace ran. Each is deferred, not called in a loop, so one that panics
// does not keep the others from running — again as with defers.
func (b *boot) runCleanups() {
	for _, f := range b.cleanups {
		defer f()
	}
}
