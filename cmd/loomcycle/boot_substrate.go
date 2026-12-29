package main

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/codehook"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/webhookout"
)

// wireSubstrateTools hands the server the substrate def tools that are not
// agent-available (MCPServerDef, ScheduleDef, HookDef, the A2A defs,
// WebhookDef, MemoryBackendDef, DocumentSourceDef, EgressRouteDef) and the
// TeamDef tool.
func (b *boot) wireSubstrateTools() {
	cfg := b.cfg
	teamDefTool := b.teamDefTool
	interruptionTool := b.interruptionTool
	dynamicMCPRegistry := b.dynamicMCPRegistry
	mcpServerDefTool := b.mcpServerDefTool
	storeIface := b.storeIface
	credEngine := b.credEngine
	peerCreds := b.peerCreds
	srv := b.srv

	// v0.9.x — wire the MCPServerDef substrate tool. NOT in allTools
	// (operator-admin-only); reached via Connector.MCPServerDef + the
	// admin endpoint + the LoomCycle MCP meta-tool.
	srv.SetMCPServerDefTool(mcpServerDefTool)
	// A snapshot restore reloads the registry with boot's own function, so
	// the MCP server defs it restored go live without a restart.
	srv.SetMCPRegistryRefresh(func(ctx context.Context) (int, error) {
		return builtin.RehydrateMCPRegistry(ctx, storeIface, cfg.MCPServers, dynamicMCPRegistry, slog.Default())
	})
	// v1.x — wire the ScheduleDef substrate tool. Same operator-admin-
	// only posture; reached via Connector.ScheduleDef + the admin
	// endpoint + the future LoomCycle MCP meta-tool. Tool needs only
	// the store + cfg (no MCP-pool dependency) so this could move
	// earlier — kept next to MCPServerDef for substrate-wiring locality.
	srv.SetScheduleDefTool(&builtin.ScheduleDef{
		Store:               storeIface,
		Cfg:                 cfg,
		MaxDefinitionBytes:  builtin.AgentDefMaxDefinitionBytes,
		MaxDescriptionBytes: builtin.DefMaxDescriptionBytes,
		Credentials:         credEngine, // user_bearer: a stored credential the author holds
	})
	// RFC AP Phase 2 — wire the TeamDef substrate tool (team-workflow graphs).
	// Tenant-confined at the route (ScopeTenant), but the same dedicated-slot
	// wiring as ScheduleDef; reached via Connector.TeamDef + POST /v1/_teamdef +
	// the LoomCycle MCP meta-tool `teamdef`.
	// Same instance that's agent-available in allTools — SetTeamDefTool injects
	// Spawn + Admit (op=run) into it, and keeps the HTTP /v1/_teamdef + MCP
	// `teamdef` + Connector surfaces pointing at it.
	srv.SetTeamDefTool(teamDefTool)
	// RFC DK — code-js hook bodies. A body's only tool is the same
	// Interruption instance agents use, run under the hook's own grant.
	// The HookDef substrate compiles a code-js body when it is saved, with the
	// same runner that will run it.
	hookDefTool := &builtin.HookDef{
		Cfg:                 cfg, // the static agents, for the no-trace gate
		Credentials:         peerCreds,
		Store:               storeIface,
		MaxDescriptionBytes: builtin.DefMaxDescriptionBytes,
	}
	codeHookRunner := codehook.New(interruptionTool, b.pr.codeSlots)
	srv.SetCodeHookRunner(codeHookRunner)
	srv.SetCodeSlots(b.pr.codeSlots)
	hookDefTool.CompileCode = codeHookRunner.Compile
	srv.SetHookDefTool(hookDefTool)
	srv.SetHookCredentials(peerCreds)
	// A hook's webhook headers bind credentials the same way an MCP server's do:
	// resolved per call from the run's identity, the value never stored in the
	// definition that attaches the hook. Here, not beside credSubstitute: srv
	// does not exist until lchttp.New below that.
	srv.SetHookHeaderSubstitute(func(ctx context.Context, s, targetURL string) (string, []string, error) {
		return b.credSubstitute(ctx, s, targetURL)
	})
	// v1.x RFC G — wire the two A2A substrate tools. Same operator-admin-
	// only posture as ScheduleDef; reached via Connector + the admin
	// endpoints + the LoomCycle MCP meta-tools. Identical Store + Cfg +
	// byte-cap construction.
	srv.SetA2AServerCardDefTool(&builtin.A2AServerCardDef{
		Store:               storeIface,
		Cfg:                 cfg,
		MaxDefinitionBytes:  builtin.AgentDefMaxDefinitionBytes,
		MaxDescriptionBytes: builtin.DefMaxDescriptionBytes,
	})
	srv.SetA2AAgentDefTool(&builtin.A2AAgentDef{
		Store:               storeIface,
		Cfg:                 cfg,
		MaxDefinitionBytes:  builtin.AgentDefMaxDefinitionBytes,
		MaxDescriptionBytes: builtin.DefMaxDescriptionBytes,
	})
	// v1.x RFC H — wire the WebhookDef substrate tool. Same operator-
	// admin-only posture as the A2A substrate tools; reached via
	// Connector.WebhookDef + the admin endpoint + the LoomCycle MCP
	// meta-tool. Identical Store + Cfg + byte-cap construction.
	srv.SetWebhookDefTool(&builtin.WebhookDef{
		Store:               storeIface,
		Cfg:                 cfg,
		MaxDefinitionBytes:  builtin.AgentDefMaxDefinitionBytes,
		MaxDescriptionBytes: builtin.DefMaxDescriptionBytes,
		Credentials:         credEngine,
		UserTierKnown:       srv.UserTierKnown,
	})
	// RFC I MR-3a — wire the MemoryBackendDef substrate tool. Same
	// operator-admin-only posture as WebhookDef; reached via
	// Connector.MemoryBackendDef + the admin endpoint + the LoomCycle
	// MCP meta-tool. Identical Store + Cfg + byte-cap construction.
	// Nothing consumes the Def yet — the per-agent routing + factory
	// land in MR-3b.
	srv.SetMemoryBackendDefTool(&builtin.MemoryBackendDef{
		Store:               storeIface,
		Cfg:                 cfg,
		PeerCredentials:     peerCreds,
		MaxDefinitionBytes:  builtin.AgentDefMaxDefinitionBytes,
		MaxDescriptionBytes: builtin.DefMaxDescriptionBytes,
	})
	// RFC CE — wire the DocumentSourceDef substrate tool (runtime-authored peer
	// document sources). Same operator-admin-only posture as MemoryBackendDef;
	// reached via Connector.DocumentSourceDef + the admin endpoint + the
	// LoomCycle MCP meta-tool, and consumed by the Document tool's
	// set_remote/sync via lookup.DocumentSource.
	srv.SetDocumentSourceDefTool(&builtin.DocumentSourceDef{
		Store:               storeIface,
		Cfg:                 cfg,
		PeerCredentials:     peerCreds,
		MaxDefinitionBytes:  builtin.AgentDefMaxDefinitionBytes,
		MaxDescriptionBytes: builtin.DefMaxDescriptionBytes,
	})

	// RFC GW P4 — the egress routes a tenant writes. NOT in allTools: no
	// agent may write a route (RFC GW §6.3). Reached via
	// Connector.EgressRouteDef + POST /v1/_egressroutedef + the gRPC RPC + the
	// MCP meta-tool. Creation reads credential metadata only.
	srv.SetEgressRouteDefTool(&builtin.EgressRouteDef{
		Store:       storeIface,
		Cfg:         cfg,
		Credentials: credEngine,
	})

	// RFC HX P1 — the outbound webhooks a tenant's agents may call. NOT in
	// allTools: a definition says where a stored credential is sent, so no
	// agent may write one (D3). Authoring reads credential metadata only.
	outboundDef := &builtin.OutboundWebhookDef{Store: storeIface, Hosts: cfg.OutboundWebhooks.Hosts}
	if credEngine != nil {
		// Assigned only when set: a nil *Engine in the interface would not
		// be a nil interface, and the tool's "no credential store" refusal
		// would become a nil dereference.
		outboundDef.Credentials = credEngine
	}
	// op=test sends through the Webhook tool's own sender (built in
	// wireTools), so an operator's test is the request an agent's call makes.
	outboundDef.Sender = b.webhookTool.Sender
	b.outboundWebhookDefTool = outboundDef
	srv.SetOutboundWebhookDefTool(outboundDef)

	// RFC HM Amendment 5 §A5.1 — a tenant's own WOFF2 fonts. NOT in
	// allTools: a font is a parser input the core takes only from a tenant
	// operator (D25), so no agent's tools can name it.
	srv.SetFontDefTool(&builtin.FontDef{Store: storeIface})

	b.hookDefTool = hookDefTool
}

// wireAuth wires the audit sinks, the OperatorTokenDef tool and the auth
// knobs read from the environment (token cache, user-token TTL, default
// run rate, strict limits, expired-token retention).
func (b *boot) wireAuth() {
	cfg := b.cfg
	agentDefTool := b.agentDefTool
	credentialDefTool := b.credentialDefTool
	cryptoTool := b.cryptoTool
	storeIface := b.storeIface
	srv := b.srv
	agentDefTool.TenantConfig = srv.TenantConfig
	agentDefTool.AuthConfigured = srv.AuthConfigured
	credentialDefTool.AuthConfigured = srv.AuthConfigured
	credentialDefTool.AgentDefs = agentDefTool
	hookDefTool := b.hookDefTool

	// RFC L OSS multi-tenant authorization — wire the OperatorTokenDef
	// substrate tool (auth-token minting/rotation/retirement). Every recorder
	// shares the one audit sink openAudit built (the store-backed chain, the
	// JSONL file, or both); the token tool takes a NopSink when there is none.
	// The rotation grace defaults to 24h (override via
	// LOOMCYCLE_OPERATOR_TOKEN_ROTATION_GRACE_SECONDS).
	auditSink := b.auditSink
	var tokenAudit audit.Sink = audit.NopSink{}
	if auditSink != nil {
		tokenAudit = auditSink
		// RFC EP: every keyed Crypto op and every crypto-key change.
		cryptoTool.Audit = auditSink
		credentialDefTool.Audit = auditSink
		b.oauthMgr.SetAudit(auditSink)
		// RFC IK: every use of a credential one agent lent another.
		b.credEngine.SetAudit(auditSink)
		// RFC FB: every Git network operation.
		b.gitTool.Audit = auditSink
		recordWebhookOut := func(l webhookout.Line) {
			_ = auditSink.Record(audit.Event{
				Action: "webhook_out", TargetTenant: l.TenantID, TargetSubject: l.UserID,
				WebhookOutRunID: l.RunID, WebhookOutName: l.Webhook, WebhookOutLevel: l.Level,
				WebhookOutDefID: l.DefID, WebhookOutMode: l.Mode, WebhookOutDeliveryID: l.DeliveryID,
				WebhookOutAttempt: l.Attempt, WebhookOutHost: l.Host, WebhookOutStatus: l.Status,
				WebhookOutBytes: l.Bytes, WebhookOutDurationMS: l.DurationMS, WebhookOutRefused: l.Refused,
			}) // best effort, as for egress: a sink that fails does not fail the call
		}
		b.webhookTool.Audit = recordWebhookOut
		b.webhookOutAudit = recordWebhookOut
		b.outboundWebhookDefTool.Audit = recordWebhookOut
		b.workspaceTool.GitAudit = auditSink
		// RFC GW P8: every workspace share, unshare and use through a share.
		if b.workspaces != nil {
			b.workspaces.SetAudit(auditSink)
		}
	}
	// Subject erasure shares the same sink — but NOT the same posture: with no
	// audit sink, erasure REFUSES rather than proceeding unrecorded. It is the
	// one operation nothing can undo, so "we cannot say who did this" is a
	// reason not to do it. Wiring a NopSink would defeat that, so this passes
	// nil when nothing durable is written.
	if auditSink != nil {
		srv.SetEraseAudit(auditSink)
	} else {
		slog.Warn("audit: no audit sink — subject erasure is DISABLED " +
			"(it will not delete without a durable record of who asked; set LOOMCYCLE_AUDIT_STORE=1 or LOOMCYCLE_AUDIT_LOG_PATH)")
	}
	// Run-tree deletes are recorded to the same sink when there is one. With
	// none they still work and are logged: nil here, not the NopSink, so the
	// server knows nothing durable was written.
	if auditSink != nil {
		srv.SetRunDeleteAudit(auditSink)
		// Bulk statement rulings and their reverts (RFC FS): who ruled on
		// what, as a unit. Nil with no sink, as above.
		srv.SetStatementReviewAudit(auditSink)
		// An operator changing a no-trace agent's mode, its hooks, or a
		// HookDef it runs. Nil with no sink, as above: the process log line
		// is the record then.
		agentDefTool.Audit = auditSink
		hookDefTool.Audit = auditSink
		// A run's or an MCP session's lookup of another person or a group.
		b.identityTool.Audit = auditSink
		// Each move of documents between scopes (RFC FT).
		b.documentTool.Audit = auditSink
		// Each call a workspace program makes through its run that may
		// write (RFC IO).
		srv.SetAppAudit(auditSink)
	}
	graceSecs := cfg.Env.OperatorTokenRotationGraceSeconds
	warnReservedSubjects(context.Background(), storeIface, slog.Default())
	// A config principal whose tenant differs only by case from a minted token's
	// tenant would share its volume directory on a case-insensitive filesystem.
	// Config load already compared principals with each other; the token side
	// needs the store, so it is checked here, fatally, like a config error.
	if err := builtin.CheckPrincipalTenantsAgainstTokens(context.Background(), storeIface, cfg.PrincipalTenants()); err != nil {
		fatal("config: principals: checking their tenants against the operator tokens failed", "err", err)
	}
	// RFC ES D2: the effective token pepper — explicit, else derived from
	// LOOMCYCLE_SECRET_KEY, else none. One hasher for every mint and lookup.
	tokenHasher, err := cfg.Env.TokenHasher()
	if err != nil {
		fatal("auth: token pepper: deriving it failed", "err", err)
	}
	srv.SetTokenHasher(tokenHasher)
	switch tokenHasher.Source() {
	case auth.PepperExplicit:
		slog.Warn("auth: LOOMCYCLE_OPERATOR_TOKEN_PEPPER is legacy and will be removed. Set LOOMCYCLE_SECRET_KEY beside it: its tokens then move onto the pepper derived from that key at their next login, and the boot log counts the ones left.")
	case auth.PepperNone:
		if srv.AuthConfigured(context.Background()) {
			slog.Warn("auth: operator tokens are hashed with no pepper — anyone who can write the database can mint a working token. Set LOOMCYCLE_SECRET_KEY (a pepper is derived from it) or LOOMCYCLE_OPERATOR_TOKEN_PEPPER.")
		}
	case auth.PepperDerived:
		// Before serving: report the token rows on an older form (RFC ES
		// F3/C2). Boot changes none of them; an unpeppered hash never
		// authenticates until `loomcycle tokens rewrap` wraps it.
		rep, rerr := srv.ReportTokenHashes(context.Background())
		if rerr != nil {
			slog.Warn("auth: reading the token table to report older token hashes failed", "err", rerr)
			break
		}
		logTokenHashes(rep, tokenHasher.Fingerprint())
	}
	srv.SetOperatorTokenDefTool(&builtin.OperatorTokenDef{
		Store:                  storeIface,
		Hasher:                 tokenHasher,
		Audit:                  tokenAudit,
		Unrecorded:             srv.CountUnrecordedAudit,
		RotationGraceSeconds:   graceSecs,
		LegacyTokenSet:         srv.LegacyTokenSet,
		AdminPrincipalDeclared: srv.AdminPrincipalResolved,
		ConfigTenants:          cfg.PrincipalTenants(),
		PersonalWorkers:        srv.PersonalWorkersOn,
		MintNeedsAuditStream:   srv.AuditStreamMintGuard,
	})
	// RFC L Decision 11: per-replica auth-token resolution cache. Default
	// 30s TTL; LOOMCYCLE_AUTH_CACHE_TTL_SECONDS=0 disables it (direct
	// lookup per request — immediate revocation). A token mutation
	// flushes it locally + (in cluster mode) broadcasts a flush.
	srv.EnableTokenCache(time.Duration(cfg.Env.AuthCacheTTLSeconds) * time.Second)
	// RFC EY: groups + ACL rule lists. The resolver is always wired; the
	// mode decides what a decision means (compat by default: the scope
	// gates decide and an explicit deny is honoured on top).
	aclMode, err := authz.ParseMode(cfg.Env.ACLMode)
	if err != nil {
		fatal("authz: invalid access control mode", "err", err)
	}
	aclResolver := aclres.New(storeIface, aclMode, time.Duration(cfg.Env.ACLCacheTTLSeconds)*time.Second)
	srv.SetACLResolver(aclResolver)
	b.aclResolver, b.aclMode = aclResolver, aclMode
	srv.ReportUnenforceableACLs(context.Background())
	// RFC JF: the value of LOOMCYCLE_CODEJS_AUTHORING in effect, and the stored
	// code no operator is known to have written.
	srv.ReportStoredCode(context.Background())
	// A stored list named like a config-declared one applies nowhere (the
	// config list resolves first); name each so the operator can rename it.
	srv.ReportACLShadows(context.Background(), slog.Default())
	// The Identity tool compiles another person's set (can, explain) and
	// reads the config-declared groups through the same resolver.
	b.identityTool.ACL = aclResolver
	// RFC GM C8: the taxonomy's figures count only the documents every member of
	// the tenant may read, decided by the same rules (the sweeper's Document is
	// handed this one in startBackground).
	b.documentTool.Audience = aclResolver
	// RFC IC Q11: a sync asks the current rules of the subject its binding acts as.
	b.documentTool.SubjectACL = aclResolver.ResolveSubject
	// RFC IC P4: a sync a trigger starts carries its tenant's rollout mode.
	b.documentTool.ACLMode = srv.ACLModeFor
	// LOOMCYCLE_ACL_LIVE unset follows the mode: live for a tenant under enforce.
	live := "on under enforce"
	if cfg.Env.ACLLiveSet {
		live = strconv.FormatBool(cfg.Env.ACLLive)
	}
	slog.Info("authz: access control (LOOMCYCLE_ACL)", "mode", aclMode, "set_cache_ttl_seconds", cfg.Env.ACLCacheTTLSeconds, "live", live)
	// Delegated user-token mints and revocations, sign-ins, gate management
	// and ACL denials and edits are recorded to the same sink as
	// operator-token mutations. Not wired when there is none: the handler
	// treats a nil sink as "not recorded".
	if auditSink != nil {
		srv.SetTokenAudit(auditSink)
	}
	// A reload that raises the audit posture is refused unless the stream is
	// running: it opens only here, at boot.
	srv.SetAuditStreamRunning(b.auditStream != nil)
	// A cap on how long a delegated user token may live. Unset = no cap; with
	// a cap, a mint that asks for no lifetime gets the cap.
	if n := cfg.Env.UserTokenMaxTTLSeconds; n > 0 {
		srv.SetUserTokenMaxTTL(time.Duration(n) * time.Second)
		slog.Info("auth: user tokens have a maximum lifetime", "max_ttl_seconds", n)
	}
	// A default rate for run starts, for a caller whose token carries none.
	// Unset = no default. Operators (admin, tenant operator, the legacy token)
	// are never bound by the default.
	// Config load validated the pair.
	if cfg.Env.RunRatePerMinute > 0 {
		rate := auth.RateLimit{PerMinute: cfg.Env.RunRatePerMinute, Burst: cfg.Env.RunRateBurst}
		srv.SetDefaultRunRate(rate)
		slog.Info("auth: default run rate", "per_minute", rate.PerMinute, "burst", rate.EffectiveBurst())
	}
	// Strict token budgets: also check a hard budget before each model call
	// and each sub-agent start, so a run in flight stops when the budget is
	// gone. Unset keeps the check at run admission only; config load refuses
	// any other value.
	if cfg.Env.LimitsEnforceStrict {
		srv.SetStrictLimits(true)
		slog.Info("limits: strict enforcement (a hard budget stops runs in flight and refuses sub-agents)")
	}
}
