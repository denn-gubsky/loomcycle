package main

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluideffects"
	"github.com/denn-gubsky/loomcycle/internal/gitsource"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	memory "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/memory/backends/inprocess"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/redact"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	toolsa2a "github.com/denn-gubsky/loomcycle/internal/tools/a2a"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/useraddr"
	"github.com/denn-gubsky/loomcycle/internal/webhookout"
	"github.com/denn-gubsky/loomcycle/internal/wiring"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/egress"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
)

// wireMemory is boot phase 6, first part: hand the open store to the
// Memory, Channel and def tools, and build the default memory backend, its
// access-count flusher and the rerank model.
func (b *boot) wireMemory() {
	cfg := b.cfg
	pr := b.pr
	embedder := b.embedder
	memoryTool := b.memoryTool
	channelTool := b.channelTool
	agentDefTool := b.agentDefTool
	skillDefTool := b.skillDefTool
	teamDefTool := b.teamDefTool
	volumeDefTool := b.volumeDefTool
	storeIface := b.storeIface

	// Memory tool depends on the Store; wire the live backend in now
	// that the adapter is open. This keeps the per-agent registration
	// at boot (allTools assembled once) and the tool's nil-Store
	// fallback for operators running without a configured store.
	memoryTool.Store = storeIface
	// RFC I MR-2: this sets the operator-DEFAULT backend (the path taken
	// when an agent has no memory_backend, plus the unconditional fallback
	// for unresolved / not-yet-wired backends). Constructed here, post-store,
	// so both deps are concrete — the embedder was built above (nil when
	// unconfigured, which the backend handles by refusing vector ops exactly
	// as before). MR-3b routes PER-AGENT named backends per-call from
	// memory.go backend(ctx) via memoryTool.Cfg; this default assignment stays
	// and is what every unresolved / unknown-kind backend name degrades to.
	inProcBackend := inprocess.New(storeIface, embedder)
	// RFC BL hybrid retrieval (OQ #4): a per-replica batched access-count
	// flusher. Search records a +1 access for returned entries; the flusher
	// writes the accumulated deltas additively on a ticker + size trigger, so
	// the hot search path never blocks on the write. Stopped (with a final
	// flush) in the graceful-shutdown block below.
	accessFlusher := memory.NewAccessFlusher(storeIface, 0, 0) // 0,0 → package defaults
	accessFlusher.Start()
	inProcBackend.SetAccessFlusher(accessFlusher)
	memoryTool.Backend = inProcBackend
	// The search rerank's model (memory.reranker) — nil when none is declared, and
	// then an agent that enables memory_rerank reports not_configured. A declared
	// one that cannot be built fails boot, as the embedder does. Only a non-nil
	// model is handed on: a typed-nil in the interface fields would be called.
	rerankModel, rrErr := wiring.Reranker(cfg, pr.sched)
	if rrErr != nil {
		fatal("reranker: building it failed", "err", rrErr)
	}
	if rerankModel != nil {
		slog.Info("reranker: enabled", "provider", rerankModel.ProviderID(), "model", rerankModel.ModelID(), "kind", rerankModel.Kind())
		inProcBackend.SetRanker(rerankModel)
		memoryTool.Reranker = rerankModel
		// Which kinds of memory it may reorder. Validated at config load, so the parse
		// cannot fail here; unset is nil, which every reader takes as documents only.
		rerankSources, _ := memory.ParseSources(cfg.Memory.Reranker.Sources)
		inProcBackend.SetRerankSources(rerankSources)
		memoryTool.RerankSources = rerankSources
		slog.Info("reranker: reorders memory sources", "sources", cfg.Memory.Reranker.EffectiveSources())
	}
	channelTool.Store = storeIface
	// Wire the pool-stats accessor when the backend is Postgres so
	// the Channel tool's subscribe-race diagnostic log can correlate
	// retry fires with pool exhaustion. SQLite stores and test builds
	// leave it nil; the diagnostic log path then reports zeros for
	// the pool fields and the retry behavior is unchanged. The
	// PoolStatsFn capture lives inside execSubscribe at the case
	// <-waker: arm — see internal/tools/builtin/channel.go.
	if pg, ok := asPostgresStore(storeIface); ok && pg != nil {
		channelTool.PoolStatsFn = func() (total, acquired, idle int32) {
			st := pg.Pool().Stat()
			return st.TotalConns(), st.AcquiredConns(), st.IdleConns()
		}
	}
	agentDefTool.Store = storeIface
	skillDefTool.Store = storeIface
	teamDefTool.Store = storeIface
	volumeDefTool.Store = storeIface
	b.designSystemDefTool.Store = storeIface

	b.inProcBackend = inProcBackend
	b.accessFlusher = accessFlusher
	b.rerankModel = rerankModel
}

// wireCredentials builds the credential sealer and engine and every
// consumer of them: the KMS access, the GitHub App minter, git-source
// volumes, peer credentials, the $cred: header substitution, and the
// per-run provider-key resolution.
func (b *boot) wireCredentials() {
	cfg := b.cfg
	secrets := b.secrets
	memoryTool := b.memoryTool
	teamDefTool := b.teamDefTool
	volumeDefTool := b.volumeDefTool
	gitTool := b.gitTool
	credentialDefTool := b.credentialDefTool
	cryptoTool := b.cryptoTool
	documentTool := b.documentTool
	storeIface := b.storeIface

	// RFC ID part A: git.author mode user reads the person's display name
	// and verified addresses from the store. The Workspace tool holds the
	// same policy.
	gitTool.Author.Directory = storeIface
	// RFC IF Q3a: the shared tenant "" is labelled in the fallback address
	// by the stored deployment id's hash, the same on every replica. A store
	// that cannot give one stops the boot: a fixed label would collide with
	// every other single-tenant deployment on a shared forge.
	b.deploymentLabel = resolveDeploymentLabel(storeIface)
	gitTool.Author.Deployment = b.deploymentLabel
	b.contextTool.Deployment = b.deploymentLabel

	// RFC AR — build the credential Sealer (per-tenant AES-GCM under the master
	// KEK) + Engine now that the store exists. A malformed LOOMCYCLE_SECRET_KEY
	// is fatal (fail-closed); an empty key leaves the inline backend disabled.
	credSealer, credErr := credential.NewSealer(cfg.Env.SecretKey, cfg.Env.SecretKeyPrevious)
	if credErr != nil {
		fatal("credential: invalid LOOMCYCLE_SECRET_KEY", "err", credErr)
	}
	logSecretKeyRotation(cfg.Env.SecretKey, cfg.Env.SecretKeyPrevious)
	credEngine := credential.NewEngine(storeIface, credSealer,
		credential.WithCleartextPolicy(cfg.Env.CredentialCleartextPolicy()))
	credentialDefTool.Engine = credEngine
	// A credential a member wrote as an agent's holder is used only while
	// they hold it.
	credEngine.SetHoldsAgent(b.agentDefTool.HoldsAgent)
	// RFC ID part B: a credential placed for a user or an agent names one
	// that exists in the tenant, checked at the placement.
	credentialDefTool.Users = storeIface
	credentialDefTool.Agents = func(ctx context.Context, tenantID, name string) bool {
		_, ok := lookup.Agent(ctx, storeIface, cfg, tenantID, name)
		return ok
	}
	cryptoTool.Engine = credEngine
	// RFC EP P3 — crypto keys held in an external KMS. A Vault address is the
	// key author's, so it is dialled through the SSRF guard (and must be on
	// the operator's host allowlist); AWS and Google endpoints are fixed.
	kmsAccess := &builtin.KMSAccess{
		Cfg:       cfg,
		HTTP:      netguard.NewGuardedClient(30*time.Second, cfg.Env.HTTPPrivateHostAllowlist),
		AllowHTTP: cfg.Env.KMSVaultAllowHTTP,
	}
	credentialDefTool.KMS = kmsAccess
	// OAuth credentials (RFC GB): the connect, refresh and disconnect
	// requests go to the authorization server a tenant names, so through
	// the guard (no private or metadata address unless the operator vouched
	// for the host), and follow no redirect at all.
	b.oauthMgr = credential.NewOAuthManager(credEngine,
		credential.NewOAuthHTTPClient(cfg.Env.HTTPPrivateHostAllowlist), oauthHolder(cfg.Env.ReplicaID), nil)
	// RFC IM: the code flow's redirect URI is built from the public URL;
	// without one, a code-flow connect is refused.
	b.oauthMgr.SetPublicURL(cfg.Env.PublicURL)
	credentialDefTool.OAuth = b.oauthMgr
	cryptoTool.KMS = kmsAccess
	// A team's own webhook may name a stored secret of the author's tenant.
	teamDefTool.Credentials = credEngine
	// $ghapp:<name> — mint a short-lived GitHub App installation token from a
	// stored App config (the private key never leaves loomcycle; only the ~1h,
	// repo-scoped token is substituted). Resolves the App config through the same
	// scope-precedence credential lookup as $cred:.
	ghAppMinter := credential.NewGitHubAppMinter(
		// For the URL the minted token is about to be sent to: an App config
		// restricted by allowed_urls mints only for a covered one.
		func(ctx context.Context, tenantID, agentName, userID, name, targetURL string) (string, bool, error) {
			res, found, err := credEngine.ResolveFor(ctx, tenantID, agentName, userID, name, targetURL)
			if err != nil || !found {
				return "", found, err
			}
			return res.Value, true, nil
		},
		// The token request goes to the config's base_url, which a tenant
		// writes. Through the guard, it cannot be pointed at a private or
		// metadata address unless the operator vouched for that host
		// (LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST, e.g. a GitHub Enterprise
		// server on the internal network).
		netguard.NewGuardedClient(15*time.Second, cfg.Env.HTTPPrivateHostAllowlist))
	// b.srv is assigned later, at lchttp.New; the sink reads it at call time
	// so a resolved value can be registered in the server's redactor. It is
	// only CALLED during a run (long after srv exists), so the forward
	// reference is safe (mirrors credSubstitute's own late binding).
	// registerSecret masks a resolved credential value against a downstream echo:
	// a $cred: value or a tenant/user provider-key that a tool later prints would
	// otherwise land in the persisted transcript unredacted (RFC AV/AR). The
	// server-global redactor dedups by value, so re-registering is cheap; it
	// is bounded, and keeps a value while the run that resolved it is live, so
	// the sink names the tenant and the run (secretHolder).
	secrets.set(func() *redact.Redactor {
		if b.srv == nil {
			return nil
		}
		return b.srv.Redactor()
	})
	registerSecret := secrets.registerCredential
	// The Webhook tool's sender (RFC HX): every request dials through the
	// private-address guard, resolves its credentials for the exact URL, and
	// registers each resolved value so an echo is masked in the transcript.
	// The host list is read at each attempt, so a config reload applies.
	webhookSender := webhookout.New(credEngine, func() []string { return cfg.OutboundWebhooks.Hosts }, cfg.OutboundWebhooks.PrivateHostAllowlist)
	webhookSender.Register = registerSecret
	b.webhookTool.Store = storeIface
	b.webhookTool.Sender = webhookSender
	// One limiter for calls and queued sends, so a webhook's rate_limit is
	// one allowance per replica however it is used.
	webhookLimiter := &webhookout.Limiter{}
	b.webhookTool.Limiter = webhookLimiter
	b.webhookTool.MaxPending = func() int { return cfg.OutboundWebhooks.Resolved().MaxPendingPerTenant }
	// The outbox that makes queued sends. Every replica runs one: rows are
	// shared by lease, so no lock and no leader.
	b.webhookOutbox = webhookout.NewOutbox(webhookout.OutboxConfig{
		Store: storeIface, Sender: webhookSender, Limiter: webhookLimiter,
		Concurrency: cfg.OutboundWebhooks.Resolved().Concurrency,
		Retention:   time.Duration(cfg.OutboundWebhooks.Resolved().DeliveredRetentionDays) * 24 * time.Hour,
		Jitter:      func() float64 { return 0.8 + 0.4*rand.Float64() },
		Audit: func(l webhookout.Line) {
			if b.webhookOutAudit != nil {
				b.webhookOutAudit(l)
			}
		},
	})
	b.webhookTool.Kick = b.webhookOutbox.Kick
	b.webhookSender = webhookSender
	// A volume created from a git source (RFC EJ): off unless the operator
	// lists the hosts. The credential a clone names is resolved for the run,
	// and only when it is restricted to URLs covering the clone's.
	gitSource := gitSourceConfig(cfg.Env.GitSourceHosts, cfg.Env.HTTPPrivateHostAllowlist)
	if gitSource != nil {
		gitSource.Credential = builtin.GitCredentialResolver(credEngine, ghAppMinter.TokenForRepository, registerSecret)
		volumeDefTool.Git = gitSource
		// The text is matched by test/runtime/git-tool; keep it.
		hosts := strings.Join(gitSource.Hosts, ", ")
		slog.Info(fmt.Sprintf("git source: enabled for %s (max %d MiB fetched, %d MiB per object, %d at once)",
			hosts, gitSource.MaxBytes>>20, gitSource.MaxObjectBytes>>20, cap(gitSource.Slots)),
			"hosts", hosts, "max_mib", gitSource.MaxBytes>>20, "max_object_mib", gitSource.MaxObjectBytes>>20, "slots", cap(gitSource.Slots))
		// RFC FB: the Git tool's clone, fetch and pull share these hosts,
		// limits and slots; push has its own host list and a resolver whose
		// $ghapp: tokens may write.
		gitTool.Source = gitSource
		// RFC GW P11: a git workspace's open is a fetch, held to the same
		// hosts, bounds, slots and read resolver.
		b.workspaceTool.GitSource = gitSource
		gitTool.PushCredential = builtin.GitPushCredentialResolver(credEngine, ghAppMinter.TokenForRepositoryWrite, registerSecret)
		// A git workspace's push: the same push hosts and resolver.
		b.workspaceTool.GitPushHosts = gitTool.PushHosts
		b.workspaceTool.GitPushCredential = gitTool.PushCredential
		if len(gitTool.PushHosts) > 0 {
			pushHosts := strings.Join(gitTool.PushHosts, ", ")
			slog.Info(fmt.Sprintf("git: push enabled for %s (max %d MiB per push)", pushHosts, gitTool.PushMaxBytes>>20),
				"hosts", pushHosts, "max_push_mib", gitTool.PushMaxBytes>>20)
		}
	} else if len(gitTool.PushHosts) > 0 {
		slog.Warn("git: LOOMCYCLE_GIT_PUSH_HOSTS is set but LOOMCYCLE_GIT_SOURCE_HOSTS is not; the Git tool has no network, push included")
	}
	// go-git installs file, git, ssh and plain-http clients process-wide;
	// replace them with refusing ones now, before any repository is read.
	gitsource.InstallTransport()
	// A remote memory backend or document source may name its peer bearer as
	// api_key_env "$cred:<name>": a tenant-level credential resolved, through
	// this same engine, in the tenant the def was read in.
	peerCreds := builtin.NewPeerCredentials(credEngine, registerSecret)
	memoryTool.PeerCredentials = peerCreds
	b.agentDefTool.Credentials = peerCreds
	documentTool.PeerCredentials = peerCreds
	// Wire the $cred: header resolver the MCP http pool captured by reference
	// in buildMCP. Identity comes from the per-request ctx (tenant + user + agent), so
	// a pooled client binds each request's own user-scoped token.
	// $oauth:<name> (RFC GB): the manager substitutes a fresh access token,
	// refreshing it first when it is close to expiry; registerSecret masks it.
	b.credSubstitute = newCredSubstitute(credEngine, registerSecret, ghAppMinter, b.oauthMgr)
	// RFC AR: resolve a tenant/user credential by env-var NAME (ANTHROPIC_API_KEY,
	// BRAVE_API_KEY, …) for the run's identity, so a tenant's own key overrides
	// the operator host key (scope agent>user>tenant). Wired onto the Server
	// below; provider drivers + WebSearch consult it via the run ctx. Reused by
	// every transport since gRPC routes through the http Server. A miss (or a
	// store/KEK fault) falls back to the host key; an EXPIRED override fails
	// the call instead — see credentialBinding.
	credBinding := credentialBinding{engine: credEngine, register: registerSecret}
	credResolver := providers.CredentialResolver(credBinding.providerKey)
	// RFC AX Layer 1: a metadata-only keyability probe — does (tenant, agent,
	// user) have its OWN usable CredentialDef for env-var `name`? Reuses
	// Engine.Resolve's agent>user>tenant precedence but NEVER decrypts, so
	// building a restricted run's keyable-provider set costs at most three store
	// metadata reads and touches no plaintext. Wired onto the Server beside
	// credResolver; consulted in the server BEFORE the lock-free resolver.
	credKeyable := credBinding.keyable

	b.credSealer = credSealer
	b.credEngine = credEngine
	b.peerCreds = peerCreds
	b.credResolver = credResolver
	b.credKeyable = credKeyable
	b.credHolder = credBinding.holder
	b.ownKey = credBinding.ownProvider
}

// bindStoreToTools hands the store (and the shared memory backend and
// embedder) to the remaining tools.
func (b *boot) bindStoreToTools() {
	embedder := b.embedder
	skillTool := b.skillTool
	pathTool := b.pathTool
	documentTool := b.documentTool
	historyTool := b.historyTool
	evaluationTool := b.evaluationTool
	interruptionTool := b.interruptionTool
	contextTool := b.contextTool
	mcpServerDefTool := b.mcpServerDefTool
	storeIface := b.storeIface
	inProcBackend := b.inProcBackend

	pathTool.Store = storeIface
	// An operator's rename of a reserved tenant name records the tenant ontology's
	// document id first, so the rename cannot lose track of it (RFC FY Part C).
	pathTool.Identities = documentTool
	pathTool.Annotations = documentTool
	// ls with_counts and the listing filters read the documents' metadata (RFC HA).
	pathTool.Documents = documentTool
	// The read-only taxonomy mount /taxonomies of the tenant tree (RFC HU P2).
	pathTool.Taxonomies = documentTool
	documentTool.Store = storeIface
	// Document op=search runs the SAME backend instance as the Memory tool, so a
	// document search and a memory search over the same chunks rank them alike.
	documentTool.Backend = inProcBackend
	historyTool.Store = storeIface
	// RFC BE op=related — the SAME embedder the Memory tool uses; nil (no
	// embedder configured) makes op=related refuse cleanly, every other op works.
	historyTool.Embedder = embedder
	skillTool.Store = storeIface
	evaluationTool.Store = storeIface
	contextTool.Store = storeIface
	b.identityTool.Store = storeIface
	// RFC BL P1: the SAME embedder the Memory tool uses powers the help op's
	// `query` search mode; nil (no embedder configured) makes query degrade to
	// a substring scan over the in-memory help set.
	contextTool.Embedder = embedder
	interruptionTool.Store = storeIface
	mcpServerDefTool.Store = storeIface
	// A non-operator definition's $cred: references are checked against the
	// credential's URL restriction at create and fork (metadata only).
	mcpServerDefTool.Credentials = b.credEngine
	// RFC HE F4 / RFC HS S1: keep, copy and render with to record who wrote
	// a volume file; stat reports it.
	if storeIface != nil {
		b.fileTool.Provenance = storeIface
	}
	// RFC GW: the workspace bookkeeping needs the dispatcher (workspace.mode
	// not off) and the store; without either the tool refuses every op.
	if b.workspace != nil && storeIface != nil {
		ws := b.cfg.Workspace.Resolved()
		b.workspaces = lifecycle.New(b.workspace, storeIface, lifecycle.Limits{
			MaxPerRun: ws.MaxPerRun, MaxPerTenant: ws.MaxPerTenant, LostAfter: time.Duration(ws.LostAfterS) * time.Second,
			DiskQuotaBytes: ws.DiskQuotaMB << 20, CopyMaxFiles: ws.Copy.MaxFiles, CopyMaxBytes: ws.Copy.MaxBytes,
			CheckoutMaxDocuments: ws.Checkout.MaxDocuments, CheckoutMaxBytes: ws.Checkout.MaxBytes, MaxCheckpoints: ws.Checkpoint.MaxPerWorkspace,
			TemplateMaxBytes: ws.Template.MaxMB << 20, MaxTemplates: ws.Template.MaxPerTenant, MaxTemplatesPerUser: ws.Template.MaxPerUser,
			ConvertQuarantine: time.Duration(b.cfg.Conversion.Resolved().QuarantineTTLS) * time.Second,
		}, slog.Default())
		// RFC GW §5.5: template archives rest under the data directory.
		b.workspaces.SetTemplateDir(b.cfg.WorkspaceTemplateDir())
		b.workspaces.SetExpose(lifecycle.ExposeLimits{Enabled: ws.Expose.Enabled, MaxPerWorkspace: ws.Expose.MaxPerWorkspace,
			IdleTimeout: time.Duration(ws.Expose.IdleTimeoutS) * time.Second, MaxIdleTimeout: time.Duration(ws.Expose.MaxIdleTimeoutS) * time.Second,
			MaxLease: time.Duration(ws.Expose.MaxLeaseSeconds()) * time.Second})
		// RFC GW P12: durable workspaces, off unless the operator turns them on.
		b.workspaces.SetDurable(lifecycle.DurableLimits{Enabled: ws.Durable.Enabled, MaxPerUser: ws.Durable.MaxPerUser})
		// RFC GW P11: a git fork's branch is held to workspace.push.
		b.workspaces.SetGitPush(ws.Push)
		// A fetch may not take a mirror past workspace.git.mirror_max_mb.
		b.workspaces.SetGitMirrorMax(ws.Git.MirrorMaxMB << 20)
		// A run is told when one of its pages goes (RFC GW D24).
		// They append through the plain store, not the server's handle, so
		// the streams open on the run are woken here.
		// b.srv is assigned later, before anything can call these.
		wakeTails := func(runID string) {
			if b.srv != nil {
				b.srv.WakeRunTails(runID)
			}
		}
		surfaceClosed := builtin.SurfaceNotifier(storeIface)
		b.workspaces.SetSurfaceNotifier(func(ctx context.Context, runID string, c lifecycle.SurfaceClosed) {
			surfaceClosed(ctx, runID, c)
			wakeTails(runID)
		})
		// And when one of its workspaces is lost or ready again, page or not.
		workspaceState := builtin.WorkspaceStateNotifier(storeIface)
		b.workspaces.SetWorkspaceStateNotifier(func(ctx context.Context, runID string, c lifecycle.WorkspaceStateChange) {
			workspaceState(ctx, runID, c)
			wakeTails(runID)
		})
		b.workspaceTool.Manager = b.workspaces
		b.surfaceTool.Store = storeIface
		// RFC IR: the tenant's surface media store, where pinned files go.
		b.surfaceTool.Media = storeIface
		// A surface's channel feeds read with the run's channel authority
		// and wake the feed runner on the channel bus (RFC HR §3.4).
		b.surfaceTool.Channels = b.channelTool
		b.surfaceTool.Bus = b.channelBus
		b.wireWorkspaceEgress()
		// A workspace program posts its surface's data through the egress
		// address it reaches its routes at (RFC HR §3.6): the core answers
		// it from the store, only for a surface of the posting workspace.
		if ws.Surface.Enabled {
			b.workspace.SetSurfacePost(b.surfaceTool.ProgramPost)
		}
		// AgentDef create and fork warn on a workspace.egress name that
		// reaches no route, resolved as a request out would be (G43).
		b.agentDefTool.Routes = b.workspaces
		// File reaches workspaces by reference (RFC GW P2) through the same
		// bookkeeping, so the same pin and grant hold.
		b.fileTool.Workspaces = b.workspaces
		// Crypto's from and to take workspace references too (RFC GW P2
		// §3.4), under the same pin, grant and hooks.
		b.cryptoTool.Workspaces = b.workspaces
	}
}

// wireWorkspaceEgress gives the workspaces their way out (RFC GW §6.3, P4):
// one proxy for the runtime, the credentials resolved for each request's
// run, the dial guard with the operator's private-host allowlist, the
// limits of workspace.egress.limits, and the audit line through the
// bookkeeping's sink (set later, read at call time). The dispatcher answers
// each worker's Egress stream through the bookkeeping's gate.
func (b *boot) wireWorkspaceEgress() {
	eg := b.cfg.Workspace.Resolved().Egress
	opt := egress.Options{
		PrivateHostAllowlist: b.cfg.Env.HTTPPrivateHostAllowlist,
		Audit:                b.workspaces.RecordEgress,
		Limits:               egress.Limits{RatePerMinute: eg.Limits.RatePerMinute, MaxBytes: eg.Limits.MaxBytes},
	}
	// A nil *credential.Engine in the interface would not read as nil; leave
	// it unset instead, so a credentialed route is refused.
	if b.credEngine != nil {
		opt.Credentials = b.credEngine
	}
	// PyPI's file links go to the operator's file-host route whether a
	// workspace holds it or not, so its absence is refused by name (O34).
	// The same for the crates index's download host (RFC GW P11).
	operatorRoutes := lifecycle.OperatorRoutes(eg.Routes)
	opt.PyPIFilesRoute = egress.PyPIFilesRoute(operatorRoutes)
	opt.CratesDLRoute = egress.CratesDLRoute(operatorRoutes)
	proxy, err := egress.New(opt)
	if err != nil {
		fatal("workspace: cannot build the egress proxy", "err", err)
	}
	b.workspaces.SetEgress(proxy, lifecycle.OperatorRoutes(eg.Routes))
	b.workspaces.SetPrincipalEgress(b.cfg.Workspace.Resolved().MCP.Egress)
	if eg.TenantRoutes {
		// A tenant's routes are read at each request, from its own rows
		// only, and held again to tenant_hosts and port 443.
		b.workspaces.SetTenantRoutes(b.storeIface, eg.TenantHosts)
	}
	b.workspace.SetEgress(b.workspaces.Egress)
	// Git workspaces reach their forge through the core too (RFC GW §6.1,
	// P11): the same dial guard, and a request goes out only under a live
	// ticket of the git op that asked for it.
	gitProxy, err := egress.NewGitProxy(egress.GitOptions{PrivateHostAllowlist: b.cfg.Env.HTTPPrivateHostAllowlist})
	if err != nil {
		fatal("workspace: cannot build the git proxy", "err", err)
	}
	b.workspaces.SetGitProxy(gitProxy)
	b.workspace.SetGitEgress(b.workspaces.GitEgress)
	if n := len(eg.Routes); n > 0 {
		slog.Info("workspace: egress routes", "routes", n)
	}
}

// wireWorkspaceLink answers the workers' Link streams (RFC HL §3): a linked
// workspace's application publishes, reads and acks its declared channels
// through the channel writer and the bus every other writer uses, and its
// worker sends the runtime's notices (§4). Only with workspace.link on;
// otherwise the dispatcher refuses every call and no notice is published.
func (b *boot) wireWorkspaceLink() {
	if b.workspace == nil || b.workspaces == nil || !b.cfg.Workspace.Link.Enabled {
		return
	}
	h := workspacelink.NewHandler(b.storeIface, b.sysPublisher, b.channelBus, b.cfg.ChannelListen.Resolved().MaxWakesPerMinute)
	// A FluidUI surface's events are held to its tree (RFC HM §5). Only the
	// Surface tool stores a tree, so a workspace that shows none is checked
	// by its declaration alone, whatever workspace.surface says.
	h.Check = workspacelink.SurfaceCheck(b.storeIface)
	// A FluidUI surface's page publishes the person's events through the
	// same handler, within the same bounds (RFC HM Amendments 1, 2), and
	// its prepared reactions change the stored tree within the surface's
	// bounds, as the Surface tool's patches do (Amendment 3).
	if b.srv != nil {
		surface := b.cfg.Workspace.Surface
		b.srv.SetFluidIntake(h, b.storeIface, fluid.Limits{MaxNodes: surface.MaxNodes, MaxTreeBytes: surface.MaxTreeBytes})
		// An agent member's act takes the same intake as a person's
		// gesture (RFC IH §6.10).
		b.fluidEffects = fluideffects.NewHub()
		b.srv.SetFluidEffects(b.fluidEffects)
		if b.surfaceTool != nil {
			b.surfaceTool.Actor = b.srv
			b.surfaceTool.Effects = b.fluidEffects
		}
		// A map's tiles come through the operator's tile route, served from
		// the page's own origin (RFC HR §6); unset, no tile is served.
		if surface.Enabled {
			b.srv.SetFluidTiles(surface.MapTiles.Resolved())
		}
	}
	b.workspace.SetLink(func(ctx context.Context, row store.WorkspaceRow, c dispatch.LinkCall) dispatch.LinkAnswer {
		a := h.Serve(ctx, row, workspacelink.Call{Name: c.Call, Channel: c.Channel, Body: c.Body, Wait: c.Wait, Limit: c.Limit, Cursor: c.Cursor})
		return dispatch.LinkAnswer{Status: a.Status, Body: a.Body, RetryAfter: a.RetryAfter}
	})
	// A linked workspace marked lost tells its run on _runtime (RFC HL §4).
	b.workspaces.SetLostNotifier(h.NoticeLost)
	b.workspaces.SetReadyNotifier(h.NoticeReady)
}

// wireWorkspaceApp answers the workers' Api streams (RFC IO §4.1): a
// workspace program's call runs as the live run that holds its workspace,
// through that run's own dispatcher (the server's CallApp). Only with
// workspace.app on; otherwise the dispatcher refuses every call, no op gives
// a process the address, and nothing is bound. The switch and
// allow_host_engine are read per call from the config in force.
func (b *boot) wireWorkspaceApp() {
	if b.workspace == nil || b.workspaces == nil || b.srv == nil || !b.cfg.Workspace.App.Enabled {
		return
	}
	srv := b.srv
	// The boot checked it against the live stored tokens
	// (CheckWorkspaceAppHostEngine); a reload can turn it off, not on.
	srv.SetAppHostEngineAtBoot(b.cfg.Workspace.App.AllowHostEngine)
	b.workspace.SetApi(func(ctx context.Context, row store.WorkspaceRow, c dispatch.ApiCall) dispatch.ApiAnswer {
		a := srv.ServeAppAddress(ctx, row, c.Call, c.Body)
		return dispatch.ApiAnswer{Status: a.Status, Body: a.Body, RetryAfter: a.RetryAfter, WrongReplica: a.WrongReplica}
	}, srv.AppAllowsHostEngine)
	b.workspaces.SetApp(lifecycle.AppHooks{Gives: srv.GivesAppAddress, Offered: b.workspace.ApiOffered, End: srv.EndAppWorkspace})
}

// loadMCPRegistry loads the stored MCP server defs into the dynamic
// registry and audits their environment references.
func (b *boot) loadMCPRegistry() {
	cfg := b.cfg
	dynamicMCPRegistry := b.dynamicMCPRegistry
	mcpServerDefTool := b.mcpServerDefTool
	storeIface := b.storeIface

	// v0.9.x — load active mcp_server_defs rows into the in-process
	// registry so previous-deployment registrations survive a restart.
	// The pool's build callback consults this registry on first agent
	// call (after a tool-not-in-frozen-allTools fallthrough via the
	// existing v0.8.1 lazy resolver). Errors are logged + non-fatal —
	// a corrupted row blocks only its own server from being callable.
	// A snapshot restore runs the same function (SetMCPRegistryRefresh below).
	if _, err := builtin.RehydrateMCPRegistry(context.Background(), storeIface, cfg.MCPServers, dynamicMCPRegistry, slog.Default()); err != nil {
		slog.Error("mcp_server_defs: list active failed at boot (dynamic MCP servers will be empty until first registration)", "err", err)
	} else if size := dynamicMCPRegistry.Size(); size > 0 {
		slog.Info("mcp_server_defs: loaded active registrations into pool registry", "registrations", size)
	}
	// Read-only: name every stored version that reads the server environment
	// without being operator-authored. The pool refuses to dial those unless
	// LOOMCYCLE_MCP_REFUSE_UNATTRIBUTED_ENV=0; each line says which.
	if warns, err := mcpServerDefTool.OperatorEnvWarnings(context.Background()); err != nil {
		slog.Warn("mcp_server_defs: environment-reference audit failed (continuing)", "err", err)
	} else {
		// "mcp_server_defs: WARNING:" is quoted in the upgrade notes and the
		// dynamic-MCP help page as the line to look for; keep the text.
		for _, warn := range warns {
			slog.Warn(fmt.Sprintf("mcp_server_defs: WARNING: %s", warn))
		}
	}
	// Read-only: name every active server a tenant registered at runtime
	// whose host is localhost or a private IP the operator has not vouched
	// for. Those dial through the egress guard and are refused at each call.
	if warns, err := mcpServerDefTool.PrivateHostWarnings(context.Background()); err != nil {
		slog.Warn("mcp_server_defs: private-host audit failed (continuing)", "err", err)
	} else {
		for _, warn := range warns {
			slog.Warn(fmt.Sprintf("mcp_server_defs: WARNING: %s", warn))
		}
	}
}

// addA2ATools registers the outbound A2A peer tools when A2A is enabled.
func (b *boot) addA2ATools() {
	cfg := b.cfg
	storeIface := b.storeIface

	// v1.x RFC G — outbound A2A: register one synthetic
	// `a2a__<peer>__<skill>` tool per (operator-registered peer,
	// expected_skill) pair, mirroring the static MCP registration above.
	// They land in allTools and are filtered per-agent by `tools`
	// exactly like `mcp__<server>__<tool>` tools. Gated behind the same
	// condition as the server surface (a server card is named): with A2A
	// off, no outbound tools are registered. The per-call resolver is
	// lookup.A2AAgent (yaml > active substrate def) so a substrate fork of
	// a registered peer is picked up without a restart.
	if cfg.Env.A2AServerEnabled {
		a2aResolve := func(ctx context.Context, name string) (config.A2AAgent, bool) {
			// RFC N: resolve the peer under the run's tenant (own → static →
			// shared ""). At boot enumeration the ctx carries no identity, so
			// this is "" (the shared/operator set); per-call Execute re-runs
			// it with the live run identity.
			return lookup.A2AAgent(ctx, storeIface, cfg, tools.RunIdentity(ctx).TenantID, name)
		}
		a2aTools := toolsa2a.RegisterTools(context.Background(), cfg, storeIface, a2aResolve, nil, slog.Default(), toolsa2a.WithCredentialResolver(lateCredSubstitute(&b.credSubstitute)))
		if len(a2aTools) > 0 {
			b.allTools = append(b.allTools, a2aTools...)
			slog.Info("a2a: registered outbound peer tools", "tools", len(a2aTools))
		}
	}
}

// resolveDeploymentLabel reads (creating on the first boot) the deployment
// id and holds its label; fatal when the store cannot give one.
func resolveDeploymentLabel(s store.DeploymentStore) *useraddr.DeploymentLabel {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	id, err := s.DeploymentIDGetOrCreate(ctx)
	if err != nil {
		fatal("store: reading the deployment id failed", "err", err)
	}
	d := &useraddr.DeploymentLabel{}
	d.SetID(id)
	return d
}
