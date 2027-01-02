package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/api/memberpath"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/errclassify"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// applyPrincipalToSpawn makes the authenticated principal authoritative over a
// FRESH run's wire tenant_id/user_id (RFC AG §3.2 — the MCP analogue of HTTP's
// applyPrincipal). Without it a tenant could spawn a run in another tenant by
// putting tenant_id in the JSON body. The rule is the shared
// auth.ResolveWireIdentity (one source of truth across HTTP + MCP).
//
// Continuations (session_id set) are skipped: the session's identity is
// authoritative and the connector ignores these fields for a session_id call —
// the cross-tenant-continuation guard is a separate concern (sessionOwnership),
// out of scope for this wire-identity override.
func applyPrincipalToSpawn(ctx context.Context, req *connector.SpawnRunRequest) {
	if req.SessionID != "" {
		return
	}
	p, ok := auth.PrincipalFromContext(ctx)
	req.TenantID, req.UserID = auth.ResolveWireIdentity(p, ok, req.TenantID, req.UserID)
}

// toolHandler is the uniform signature every dispatch entry follows.
// Returns the MCP CallToolResult directly (not raw JSON) so the server
// can marshal it once.
type toolHandler func(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error)

var handlersByName = map[string]toolHandler{
	// Run lifecycle
	"spawn_run":      handleSpawnRun,
	"spawn_runs":     handleSpawnRuns, // RFC Y external fan-out
	"cancel_run":     handleCancelRun,
	"get_run":        handleGetRun,
	"compact_run":    handleCompactRun,
	"configured_run": handleConfiguredRun,
	"retune_run":     handleRetuneRun,
	"review_run":     handleReviewRun,
	"identity":       handleIdentity,
	"erasure":        handleErasure,
	// The timed override of an agent's no-trace mode (retention_override.go).
	"retention_override": handleRetentionOverride,
	// How many team walks of a group run at once (walk_group.go).
	"walk_group": handleWalkGroup,
	// A tenant's own trace export (telemetry.go).
	"telemetry": handleTelemetry,
	// The model configuration (modelconfig.go).
	"modelconfig": handleModelConfig,
	// Operator actions on the tenant ontology: merge_subjects, bind_principal,
	// plan, rollback, releases, release_diff, job, resume_job, refit_lens_map
	// (ontology.go).
	"ontology": handleOntology,
	// The statement review queue, bulk rulings and their undo (review.go).
	"review":          handleReview,
	"list_runs":       handleListRuns,
	"list_walks":      handleListWalks,
	"list_walk_steps": handleListWalkSteps,
	"stream_walks":    handleStreamWalks,
	// Removes a run tree and what is stored about it (delete_run_tree.go).
	"delete_run_tree": handleDeleteRunTree,

	// Agent management
	"register_agent":   handleRegisterAgent,
	"unregister_agent": handleUnregisterAgent,
	"list_agents":      handleListAgents,

	// Channel admin CRUD (F20) — the MCP twin of REST /v1/_channels.
	"channeldef": handleChannelDef,

	// Builtin wrappers
	"memory": wrapDataBuiltin("memory", "", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.Memory(ctx, in)
	}),
	"channel": wrapBuiltin("channel", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.Channel(ctx, in)
	}),
	"agentdef": wrapBuiltin("agentdef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.AgentDef(ctx, in)
	}),
	"skilldef": wrapBuiltin("skilldef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.SkillDef(ctx, in)
	}),
	// RFC AP Phase 2 team-workflow substrate. Tenant-confined (the tool stamps
	// the row's tenant from ctx + opaque-404s cross-tenant reads); mirror of
	// skilldef.
	"teamdef": handleTeamDef,
	// Reusable hook definitions. Tenant-confined like agentdef; never an agent
	// tool, so this meta-tool and the other operator surfaces are the only
	// writers.
	"hookdef": wrapBuiltin("hookdef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.HookDef(ctx, in)
	}),
	// v0.9.x dynamic MCP server registration. Operator-admin-only;
	// the LoomCycle MCP server is bearer-authed so external
	// orchestrators (Claude Code, n8n via the MCP Client Tool) can
	// register MCP servers at runtime through this meta-tool.
	"mcpserverdef": wrapBuiltin("mcpserverdef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.MCPServerDef(ctx, in)
	}),
	// v1.x RFC E scheduled-runs substrate. Same operator-admin-only
	// posture; lets external orchestrators (e.g. JobEmber's user-
	// signup pipeline) author per-user forks of yaml templates over
	// MCP without going through the HTTP admin endpoint.
	"scheduledef": wrapBuiltin("scheduledef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.ScheduleDef(ctx, in)
	}),
	// v1.x RFC G A2A substrate. Same operator-admin-only posture as
	// scheduledef; lets external orchestrators author A2A server cards
	// and agents over MCP without the HTTP admin endpoint.
	"a2aservercarddef": wrapBuiltin("a2aservercarddef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.A2AServerCardDef(ctx, in)
	}),
	"a2aagentdef": wrapBuiltin("a2aagentdef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.A2AAgentDef(ctx, in)
	}),
	// v1.x RFC H inbound-webhook substrate. Same operator-admin-only
	// posture as a2aagentdef; lets external orchestrators author + fork
	// inbound webhook definitions over MCP without the HTTP admin
	// endpoint. (RFC H WH-3 / mirrors a2aagentdef.)
	"webhookdef": wrapBuiltin("webhookdef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.WebhookDef(ctx, in)
	}),
	// memorybackenddef: same operator-admin-only posture as webhookdef;
	// lets external orchestrators author + fork memory backend
	// definitions over MCP without the HTTP admin endpoint.
	// (RFC I MR-3a / mirrors webhookdef.)
	"memorybackenddef": wrapBuiltin("memorybackenddef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.MemoryBackendDef(ctx, in)
	}),
	// documentsourcedef: RFC CE remote-document-source substrate. Same
	// operator-admin-only posture as memorybackenddef; author + fork peer
	// document sources over MCP that the Document tool's set_remote/sync consume.
	"documentsourcedef": wrapBuiltin("documentsourcedef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.DocumentSourceDef(ctx, in)
	}),
	// operatortokendef: RFC L OSS multi-tenant authorization. Mint /
	// rotate / retire / inspect operator auth tokens. MCP stdio is
	// single-operator by construction, so operatorCtx grants admin.
	"operatortokendef": wrapBuiltin("operatortokendef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.OperatorTokenDef(ctx, in)
	}),
	// volumedef: RFC AH dynamic filesystem-volume substrate. Tenant-confined
	// (NOT operator-admin-only): the tenant is authoritative from ctx
	// (operatorCtx → RunIdentity), never the wire, and paths are runtime-
	// derived inside the operator-blessed dynamic_root — callers never control
	// the host path. ops: create/get/list/delete/purge.
	"volumedef": wrapBuiltin("volumedef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.VolumeDef(ctx, in)
	}),
	// egressroutedef: RFC GW P4 — the egress routes a tenant writes for its
	// workspaces. Tenant from ctx (operatorCtx → RunIdentity), never the wire;
	// substrate:tenant by name. ops: create/get/list/delete.
	"egressroutedef": wrapBuiltin("egressroutedef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.EgressRouteDef(ctx, in)
	}),
	// designsystemdef: RFC HM Amendment 4 — a tenant's stored design systems.
	// Tenant from ctx (RunIdentity), never the wire; substrate:tenant by name.
	"designsystemdef": wrapBuiltin("designsystemdef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.DesignSystemDef(ctx, in)
	}),
	// fontdef: RFC HM Amendment 5 — a tenant's own WOFF2 fonts. Tenant from
	// ctx (RunIdentity), never the wire; substrate:tenant by name.
	"fontdef": wrapBuiltin("fontdef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.FontDef(ctx, in)
	}),
	// outboundwebhookdef: RFC HX P1 — a tenant's outbound webhook
	// definitions. Tenant from ctx (operatorCtx → RunIdentity), never the
	// wire; substrate:tenant by name.
	"outboundwebhookdef": wrapBuiltin("outboundwebhookdef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.OutboundWebhookDef(ctx, in)
	}),
	// RFC AR — secure per-tenant credential store. Tenant/user identity from the
	// principal ctx (RFC AG mcpPrincipalCtx), never the wire; get/list metadata
	// only. ops: create/get/list/delete. RFC CN confines an isolated substrate:user
	// session to scope=user — see handleCredentialDef.
	"credentialdef": handleCredentialDef,
	// RFC EP P1b — the Crypto tool outside a run, with the caller's tenant
	// keys and own user keys (never an agent's). Identity from the principal
	// ctx, never the wire; see handleCrypto.
	"crypto": handleCrypto,
	// The File tool on a run's inbox, from outside the run (file.go). The
	// connector reads the run through get_run's gate and takes the caller's
	// scopes and tenant volumes from the principal, never the wire.
	"file": wrapBuiltin("file", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.File(ctx, in)
	}),
	// RFC EZ — access-control management: groups, lists, bindings and the
	// authz questions, through the implementation the HTTP routes share
	// (acl_tools.go). ctx is passed as authenticated; nothing is stamped.
	"groupdef": wrapACL("groupdef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.GroupDef(ctx, in)
	}),
	"acldef": wrapACL("acldef", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.AclDef(ctx, in)
	}),
	"aclbinding": wrapACL("aclbinding", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.AclBinding(ctx, in)
	}),
	"authz": wrapACL("authz", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.Authz(ctx, in)
	}),
	// The apps that sign people in through this server's gates (OAuth
	// clients). Like the access-control tools, the implementation takes the
	// caller's authority from the authenticated principal, so ctx is passed
	// as is (clientdef_tool.go).
	clientDefToolName: wrapACL(clientDefToolName, func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.ClientDef(ctx, in)
	}),
	"evaluation": wrapBuiltin("evaluation", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.Evaluation(ctx, in)
	}),
	"context": wrapBuiltin("context", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.Context(ctx, in)
	}),
	// RFC AL Path VFS + RFC AK Document — scope-aware, tenant-isolated tools.
	// The tenant is authoritative from ctx (operatorCtx → RunIdentity), never
	// the wire; scope (agent/user[/tenant]) is resolved server-side.
	"path": wrapDataBuiltin("path", "agent", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.Path(ctx, in)
	}),
	"document": wrapDataBuiltin("document", "user", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.Document(ctx, in)
	}),
	"history": wrapBuiltin("history", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.History(ctx, in)
	}),
	// The Decision tool, asked with no run behind it. The connector's Decision
	// is the one run-less path: it takes the caller from the principal on ctx
	// (not from the identity mcpPrincipalCtx stamps), and from it decides whose
	// provider key may be spent, checks the budget and charges the tokens.
	"decision": wrapBuiltin("decision", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return c.Decision(ctx, in)
	}),
	// The Calc tool outside a run; the connector charges each call to the
	// token's run rate (calc.go).
	"calc": handleCalc,
	// workspace: the Workspace tool outside a run, owned by the session's
	// token identity (RFC GW D35; workspace.go).
	"workspace": handleWorkspace,

	// Pause/Resume (v0.8.17 primitives; exposed via Connector in v0.8.18)
	"pause_runtime":     handlePauseRuntime,
	"resume_runtime":    handleResumeRuntime,
	"get_runtime_state": handleGetRuntimeState,

	// Resolver re-probe (issue #88)
	"resolve_probe": handleResolveProbe,

	// Snapshot (v0.8.17 primitives; exposed via Connector in v0.8.18)
	"create_snapshot":  handleCreateSnapshot,
	"list_snapshots":   handleListSnapshots,
	"get_snapshot":     handleGetSnapshot,
	"export_snapshot":  handleExportSnapshot,
	"restore_snapshot": handleRestoreSnapshot,
	"delete_snapshot":  handleDeleteSnapshot,

	// Interruption (v0.8.16)
	"interruption_resolve": handleInterruptionResolve,

	// v0.9.x n8n RFC Phase 0: channel listing + run-state streaming.
	"list_channels":          handleListChannels,
	"stream_user_run_states": handleStreamUserRunStates,

	// v0.9.x Channel CRUD — admin + per-user publish / subscribe /
	// peek / ack. Bearer-authed at the MCP server boundary; scope +
	// scope_id in the args select the cursor namespace. Same wire
	// semantics as the HTTP routes (single-round-trip long-poll for
	// subscribe; non-destructive peek; monotonic-cursor ack).
	"publish_channel":   handlePublishChannel,
	"subscribe_channel": handleSubscribeChannel,
	"peek_channel":      handlePeekChannel,
	// A team's own channels, for the person who runs the team.
	"list_team_channels":   handleListTeamChannels,
	"peek_team_channel":    handlePeekTeamChannel,
	"release_team_channel": handleReleaseTeamChannel,
	"ack_channel":          handleAckChannel,
}

func toolHandlerByName(name string) (toolHandler, bool) {
	h, ok := handlersByName[name]
	return h, ok
}

// --- Run lifecycle handlers ---

// handleSpawnRun has two code paths:
//
//  1. Streaming (session opted into runEvents AND a Runner is wired):
//     drive runner.RunOnce directly with an OnEvent that emits
//     notifications/loomcycle/run_event for each provider event.
//     Capture the final text + usage + IDs in a closure for the
//     tool/call result.
//
//  2. Blocking (no opt-in, or no Runner): call Connector.SpawnRun
//     and return its result. No streaming.
//
// Both paths produce the same final tool/call response shape — the
// adapter on the orchestrator side can branch on the response if it
// cares about which path was taken.
func handleSpawnRun(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("spawn_run: no connector wired")
	}
	var req connector.SpawnRunRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return toolErr("invalid spawn_run arguments: " + err.Error()), nil
	}
	if req.Agent == "" && req.SessionID == "" {
		return toolErr("spawn_run: either agent or session_id must be supplied"), nil
	}
	// A FRESH run with no segments reaches the model as a null user turn: it gets
	// the system prompt and nothing to act on, then answers whatever that implies.
	// The run COMPLETES, so nothing surfaces as an error — the emptiness is only
	// visible by reading the thinking trace, and a tool-less extractor answering
	// "[]" to an absent transcript looks exactly like a model that found nothing.
	// That cost an afternoon of misattributed debugging.
	//
	// HTTP already refuses this (F47, handleRuns) rather than dispatching an empty
	// messages array; MCP did not, so the same caller error was a 400 on one
	// transport and a silently-empty run on the other. This is that parity.
	//
	// A CONTINUATION may legitimately omit segments — the schema says so, and
	// "resume with nothing new to add" is a real call — so the guard is scoped to
	// a fresh run.
	if req.SessionID == "" && len(req.Segments) == 0 {
		return toolErr(`spawn_run: segments is required for a fresh run — a run with no user turn sends the model an empty prompt. Pass segments: [{"role":"user","content":[{"type":"trusted-text","text":"..."}]}]`), nil
	}
	// Refused here as a tool error. Left to the run path it comes back as a
	// result with status "failed", which reads as a run that was tried.
	if err := loop.ValidateSegmentTypes(req.Segments); err != nil {
		return toolErr("spawn_run: " + err.Error()), nil
	}
	if errMsg, ok := connector.ValidateUserCredentialsMap(req.UserCredentials); !ok {
		return toolErr("spawn_run: " + errMsg), nil
	}
	if errMsg, ok := connector.ValidateParentContext(req.ParentContext); !ok {
		return toolErr("spawn_run: " + errMsg), nil
	}
	if errMsg, ok := connector.ValidateIdempotencyKey(req.IdempotencyKey); !ok {
		return toolErr("spawn_run: " + errMsg), nil
	}
	// Drop the runtime-owned fields and normalise an all-empty struct to nil so
	// the echo surfaces omit it, matching the HTTP handlers (handleRuns /
	// handleMessages).
	req.ParentContext = connector.StripRuntimeParentContext(req.ParentContext)

	// RFC AG §3.2: the authenticated principal is authoritative over the wire
	// tenant_id/user_id (a tenant can't forge another tenant's id in the body).
	applyPrincipalToSpawn(ctx, &req)

	// RFC P — transport timeout. A per-call timeout_ms (caller, narrowing)
	// over the operator default bounds how long this spawn_run CALL blocks
	// the MCP transport; on expiry we cancel the run (it honors ctx) and
	// return a status:"timeout" result rather than hanging. Distinct from
	// a code-js run's run_timeout_seconds budget (a model-driven run has no
	// time limit of its own). 0 = disabled.
	var callerTimeoutMS struct {
		TimeoutMS int `json:"timeout_ms"`
	}
	_ = json.Unmarshal(args, &callerTimeoutMS) // best-effort; absent → 0
	effectiveTimeoutMS := effectiveSpawnTimeoutMS(env.spawnRunTimeoutMS, callerTimeoutMS.TimeoutMS)

	runCtx := ctx
	if effectiveTimeoutMS > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, time.Duration(effectiveTimeoutMS)*time.Millisecond)
		defer cancel()
	}

	useStreaming := env.session != nil && env.session.RunEventsEnabled() && env.runner != nil
	var result connector.SpawnRunResult
	var err error
	if useStreaming {
		result, err = spawnRunStreaming(runCtx, env, req)
	} else {
		result, err = env.connector.SpawnRun(runCtx, req)
	}
	// Check the transport deadline BEFORE err: a deadline-cancelled run
	// surfaces as a ctx error on either path, but we want a structured
	// timeout result, not a -32603. DeadlineExceeded is specific to our
	// WithTimeout — a parent-ctx cancel (shutdown / cancel_run) yields
	// Canceled instead, which falls through to the normal error/result.
	if effectiveTimeoutMS > 0 && errors.Is(runCtx.Err(), context.DeadlineExceeded) && result.Deduplicated {
		// The wait on a run this call did not start ran out. That run is not
		// this call's to cancel: it is reported as it is, still running.
		return toolResultForRun(result), nil
	}
	if effectiveTimeoutMS > 0 && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		result.Status = "timeout"
		if result.Error == "" {
			result.Error = fmt.Sprintf("spawn_run exceeded the %dms MCP transport timeout; the run was cancelled", effectiveTimeoutMS)
		}
		// Hand-labelled: the transport deadline is constructed here, so there
		// is no typed error for the classifier to match on.
		if result.ErrorInfo == nil {
			result.ErrorInfo = &tools.ErrorInfo{
				Category:    tools.CategoryTransient,
				Retryable:   true,
				Description: "The run exceeded this MCP connection's transport timeout and was cancelled. Retrying may succeed; a shorter task or a longer timeout will help.",
			}
		}
		return toolResultForRun(result), nil
	}
	if err != nil {
		return toolErrFrom("spawn_run", err), nil
	}
	return toolResultForRun(result), nil
}

// handleSpawnRuns is the RFC Y external fan-out tool: validate each child spec
// (mirroring handleSpawnRun's per-request validation), then hand the whole batch
// to the connector, which fans out concurrently under the admission gate and
// joins. Per-child run failures come back inside the envelope; this returns a
// tool error only for a malformed batch (bad child spec / over-cap / mode).
func handleSpawnRuns(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("spawn_runs: no connector wired")
	}
	var req connector.BatchSpawnRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return toolErr("invalid spawn_runs arguments: " + err.Error()), nil
	}
	if len(req.Spawns) == 0 {
		return toolErr("spawn_runs: at least one spawn is required"), nil
	}
	for i := range req.Spawns {
		sp := &req.Spawns[i]
		if sp.Agent == "" {
			return toolErr(fmt.Sprintf("spawn_runs: spawns[%d].agent is required (batch children are fresh runs)", i)), nil
		}
		if errMsg, ok := connector.ValidateUserCredentialsMap(sp.UserCredentials); !ok {
			return toolErr(fmt.Sprintf("spawn_runs: spawns[%d]: %s", i, errMsg)), nil
		}
		if errMsg, ok := connector.ValidateParentContext(sp.ParentContext); !ok {
			return toolErr(fmt.Sprintf("spawn_runs: spawns[%d]: %s", i, errMsg)), nil
		}
		// Drop the runtime-owned fields and normalise an all-empty struct to
		// nil so the echo omits it (matches handleSpawnRun / the HTTP handlers).
		sp.ParentContext = connector.StripRuntimeParentContext(sp.ParentContext)
		// RFC AG §3.2: stamp the caller's authoritative identity on every child
		// (batch children are fresh runs — Agent required above, no session_id),
		// so a forged tenant_id in any child spec can't cross the tenant boundary.
		applyPrincipalToSpawn(ctx, sp)
	}
	stopProgress := startJoinProgress(ctx, env, &req)
	res, err := env.connector.SpawnRunBatch(ctx, req)
	stopProgress()
	if err != nil {
		// Malformed batch (over-cap / unsupported mode) — a tool error.
		return toolErrFrom("spawn_runs", err), nil
	}
	return toolResultJSON(res), nil
}

// effectiveSpawnTimeoutMS resolves the spawn_run transport timeout: a
// caller's per-call timeout_ms narrows the operator default (it may
// shorten the cap but not extend it). 0 on both → no transport cap (the
// call blocks until the run finishes; only a code-js run has a
// run_timeout_seconds budget, a model-driven run has none). This bounds how long the spawn_run CALL blocks the MCP
// transport — it is not the run's wall-clock budget.
func effectiveSpawnTimeoutMS(operatorMS, callerMS int) int {
	switch {
	case operatorMS > 0 && callerMS > 0:
		if callerMS < operatorMS {
			return callerMS // caller narrows
		}
		return operatorMS // caller can't exceed the operator cap
	case callerMS > 0:
		return callerMS
	default:
		return operatorMS
	}
}

// spawnRunStreaming drives the runner directly and emits per-event
// notifications. The final connector.SpawnRunResult is assembled
// from the captured callback state — identical shape to
// Connector.SpawnRun, so the tool/call response matches across both
// code paths.
func spawnRunStreaming(ctx context.Context, env *handlerEnv, req connector.SpawnRunRequest) (connector.SpawnRunResult, error) {
	// The same mapping the blocking connector spawn uses, so a field the
	// streaming branch forgets cannot exist: a hand copy here once dropped
	// admission and interruption for every streaming caller.
	in := connector.SpawnRequestToRunInput(req)

	var (
		regAgentID, regRunID, regSessionID string
		finalText                          loop.AnswerText
		runUsage                           connector.RunUsage
		finalStopReason                    string
		limitCrossings                     []providers.LimitInfo
	)
	cb := runner.RunCallbacks{
		OnRegistered: func(agentID, runID, sessionID, _ string) {
			regAgentID, regRunID, regSessionID = agentID, runID, sessionID
		},
		OnEvent: func(ev providers.Event) {
			// Emit the notification BEFORE accumulating state — keeps
			// the wire order matching event timestamps.
			env.notify("notifications/loomcycle/run_event", runEventPayload{
				RunID:   regRunID,
				AgentID: regAgentID,
				Event:   ev,
			})
			finalText.Observe(ev)
			runUsage.Observe(ev)
			switch ev.Type {
			case providers.EventLimit:
				// RFC AW — surface the token-budget crossing in the spawn_run
				// tool result (not only on the streamed run_event notification
				// emitted above), so a non-streaming MCP caller sees the banner.
				if ev.Limit != nil {
					limitCrossings = append(limitCrossings, *ev.Limit)
				}
			case providers.EventDone:
				finalStopReason = ev.StopReason
			}
		},
	}

	runErr := env.runner.RunOnce(ctx, in, cb)
	if errors.Is(runErr, store.ErrDuplicateIdempotencyKey) {
		// The key was already held, so nothing started and there is nothing
		// to stream. The connector joins the run that holds it.
		return env.connector.SpawnRun(ctx, req)
	}

	result := connector.SpawnRunResult{
		AgentID:       regAgentID,
		RunID:         regRunID,
		SessionID:     regSessionID,
		Status:        string(store.RunCompleted),
		StopReason:    finalStopReason,
		FinalText:     finalText.String(),
		Usage:         runUsage.Usage(),
		Limits:        limitCrossings,    // RFC AW: budget crossings observed during the run
		ParentContext: req.ParentContext, // v0.12.x: echo the lineage back to the caller
	}
	if loop.EndsRejected(finalStopReason) {
		result.Status = string(store.RunRejected)
	}
	switch {
	case runErr != nil && errors.Is(runErr, context.Canceled):
		result.Status = "cancelled"
		result.Error = runErr.Error()
	case runErr != nil:
		result.Status = "failed"
		result.Error = runErr.Error()
		// Second classification point. The streaming spawn path is a
		// SEPARATE writer from connector.SpawnRun and flattens the typed
		// error the same way, so classifying only in the connector would
		// leave every RunEventsEnabled session unclassified.
		if info, ok := errclassify.CategoryOf(runErr); ok {
			result.ErrorInfo = &info
		}
		result.NoteQueueBound(runErr)
	}
	// The run's own record has the last word on how it ended, as on the
	// connector's blocking path: a run ended from outside — cancel_run, or
	// its max_wall_seconds — returns no error and emits no event saying so,
	// and would be reported here as completed.
	if regAgentID != "" && env.connector != nil {
		if run, err := env.connector.GetRun(context.WithoutCancel(ctx), regAgentID); err == nil && run.RunID == regRunID {
			result.UserID = run.UserID
			if store.IsTerminalRunStatus(store.RunStatus(run.Status)) && run.Status != result.Status {
				result.Status = run.Status
				if run.StopReason != "" {
					result.StopReason = run.StopReason
				}
				if result.Error == "" {
					result.Error = run.Error
				}
			}
		}
	}
	return result, nil
}

func handleCancelRun(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var p struct {
		AgentID string `json:"agent_id"`
		Reason  string `json:"reason"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return toolErr("invalid cancel_run arguments: " + err.Error()), nil
	}
	res, err := env.connector.CancelRun(ctx, p.AgentID, p.Reason)
	var refusal *connector.ACLRefusal
	if errors.As(err, &refusal) {
		// A walk's cancel the caller's ACL refused: the refusal body, as a
		// definition op's refusal is carried.
		return toolErr(refusal.Body), nil
	}
	if err != nil {
		return toolErrFrom("cancel_run", err), nil
	}
	return toolResultJSON(res), nil
}

// handleGetRun reads one run by run_id or by agent_id — exactly one. An agent
// id can name many runs (every walk of a team is filed under `team:<name>`)
// and resolves to the latest; a run id names one.
func handleGetRun(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var p struct {
		RunID   string `json:"run_id"`
		AgentID string `json:"agent_id"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return toolErr("invalid get_run arguments: " + err.Error()), nil
	}
	if (p.RunID == "") == (p.AgentID == "") {
		return toolErrValidation("get_run: pass exactly one of run_id or agent_id",
			"Send run_id to read one specific run, or agent_id for that agent's latest run — not both, not neither."), nil
	}
	var (
		res connector.Run
		err error
	)
	if p.RunID != "" {
		res, err = env.connector.GetRunByRunID(ctx, p.RunID)
	} else {
		res, err = env.connector.GetRun(ctx, p.AgentID)
	}
	if err != nil {
		return toolErrFrom("get_run", err), nil
	}
	return toolResultJSON(res), nil
}

// handleCompactRun resolves the caller's agent_id to its run_id (via GetRun,
// like cancel_run/get_run's agent-keyed convention) and compacts that run. The
// operation itself (parked-boundary gate, summarize, live-push vs marker) lives
// in Connector.CompactRun, shared with POST /v1/runs/{run_id}/compact.
func handleCompactRun(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var p struct {
		AgentID string `json:"agent_id"`
		Reason  string `json:"reason"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return toolErr("invalid compact_run arguments: " + err.Error()), nil
	}
	if p.AgentID == "" {
		return toolErr("compact_run: agent_id is required"), nil
	}
	run, err := env.connector.GetRun(ctx, p.AgentID)
	if err != nil {
		return toolErrFrom("compact_run", err), nil
	}
	if run.RunID == "" {
		return toolErr("compact_run: no run_id for agent_id " + p.AgentID), nil
	}
	res, err := env.connector.CompactRun(ctx, run.RunID)
	if err != nil {
		// Includes the parked-boundary "run_busy" rejection — surfaced as a tool
		// error so the orchestrator can retry when the run parks.
		return toolErrFrom("compact_run", err), nil
	}
	return toolResultJSON(res), nil
}

// handleListRuns lists one user's runs, one team walk's, or one run's direct
// children — exactly one of user_id / walk_id / parent_run_id. The walk and
// parent listings page with a cursor and take no status filter; the user
// listing has no cursor. An argument that belongs to another form is refused
// rather than silently ignored.
func handleListRuns(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var p struct {
		connector.ListRunsFilter
		WalkID      string `json:"walk_id"`
		ParentRunID string `json:"parent_run_id"`
		Cursor      string `json:"cursor"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return toolErr("invalid list_runs arguments: " + err.Error()), nil
	}
	given := 0
	for _, v := range []string{p.UserID, p.WalkID, p.ParentRunID} {
		if v != "" {
			given++
		}
	}
	if given != 1 {
		return toolErrValidation("list_runs: pass exactly one of user_id, walk_id or parent_run_id",
			"Send user_id to list one user's runs, walk_id (a team walk's run_id) to list that walk's runs, or parent_run_id to list one run's direct children — one of them, not several, not none."), nil
	}
	if p.WalkID != "" || p.ParentRunID != "" {
		if p.Status != "" {
			return toolErrValidation("list_runs: status filters a user_id listing only",
				"Drop status: a walk_id or parent_run_id listing returns runs of every status; read each row's status."), nil
		}
		var (
			res connector.WalkRuns
			err error
		)
		if p.WalkID != "" {
			res, err = env.connector.ListWalkRuns(ctx, p.WalkID, p.Limit, p.Cursor)
		} else {
			res, err = env.connector.ListChildRuns(ctx, p.ParentRunID, p.Limit, p.Cursor)
		}
		if errors.Is(err, store.ErrInvalidRunCursor) {
			return toolErrValidation("list_runs: "+err.Error(),
				"Pass the next_cursor from the previous page unchanged, or omit cursor to start from the first page."), nil
		}
		if err != nil {
			return toolErrFrom("list_runs", err), nil
		}
		return toolResultJSON(res), nil
	}
	if p.Cursor != "" {
		return toolErrValidation("list_runs: cursor pages a walk_id or parent_run_id listing only",
			"Drop cursor: a user_id listing is one bounded list, newest first."), nil
	}
	res, err := env.connector.ListRuns(ctx, p.ListRunsFilter)
	if err != nil {
		return toolErrFrom("list_runs", err), nil
	}
	return toolResultJSON(struct {
		Runs []connector.Run `json:"runs"`
	}{Runs: res}), nil
}

func handleListWalkSteps(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var p struct {
		WalkID string `json:"walk_id"`
		Limit  int    `json:"limit"`
		Cursor string `json:"cursor"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return toolErr("invalid list_walk_steps arguments: " + err.Error()), nil
	}
	res, err := env.connector.ListWalkSteps(ctx, p.WalkID, p.Limit, p.Cursor)
	switch {
	case errors.Is(err, connector.ErrInvalidWalkSteps):
		return toolErrValidation("list_walk_steps: "+err.Error(),
			"Send walk_id, the run_id of the walk itself (list_walks finds it), a limit of 1 to 200, and the previous page's next_cursor unchanged as cursor, or none for the first page."), nil
	case err != nil:
		return toolErrFrom("list_walk_steps", err), nil
	}
	return toolResultJSON(res), nil
}

func handleListWalks(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var f connector.WalkFilter
	if len(args) > 0 {
		if err := json.Unmarshal(args, &f); err != nil {
			return toolErr("invalid list_walks arguments: " + err.Error()), nil
		}
	}
	res, err := env.connector.ListWalks(ctx, f)
	switch {
	case errors.Is(err, connector.ErrInvalidWalkFilter):
		return toolErrValidation("list_walks: "+err.Error(),
			"Send labels as {name: value} exactly as the walk was started with, statuses from queued, running, completed, failed, cancelled, board_scope (agent, user or tenant) only together with board_chunk_id, and a limit of 1 to 100."), nil
	case errors.Is(err, store.ErrInvalidRunCursor):
		return toolErrValidation("list_walks: "+err.Error(),
			"Pass the next_cursor from the previous page unchanged, or omit cursor to start from the first page."), nil
	case err != nil:
		return toolErrFrom("list_walks", err), nil
	}
	if res.Runs == nil {
		res.Runs = []connector.Run{}
	}
	return toolResultJSON(struct {
		Walks      []connector.Run `json:"walks"`
		NextCursor string          `json:"next_cursor"`
	}{res.Runs, res.NextCursor}), nil
}

// --- Agent management handlers ---

func handleRegisterAgent(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var req connector.RegisterAgentRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return toolErr("invalid register_agent arguments: " + err.Error()), nil
	}
	// The request type has no removed field, so a removed one (RFC GW P15)
	// would decode to nothing: ask the raw arguments, and refuse it.
	if err := config.RefuseRemovedAuthoring(req.Tools, args); err != nil {
		return toolErrFrom("register_agent", err), nil
	}
	res, err := env.connector.RegisterAgent(ctx, req)
	if err != nil {
		return toolErrFrom("register_agent", err), nil
	}
	return toolResultJSON(res), nil
}

// handleChannelDef is the MCP twin of the REST /v1/_channels admin surface
// (F20): channel create/update/delete/purge over MCP, so an MCP orchestrator no
// longer has to drop to raw REST (or a DB delete) to manage the runtime channel
// substrate. Dispatches the op to the existing Connector channel-admin methods.
// create/update/delete refuse yaml-declared channels (the Connector returns
// channel_yaml_immutable, surfaced as a tool error); purge is the exception —
// it clears buffered messages on ANY channel (yaml included) without touching
// the definition, the op that previously needed a raw channel_messages delete.
func handleChannelDef(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("channeldef: no connector wired")
	}
	var disc struct {
		Op   string `json:"op"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(args, &disc); err != nil {
		return toolErr("invalid channeldef arguments: " + err.Error()), nil
	}
	if disc.Name == "" {
		return toolErr("channeldef: name is required"), nil
	}
	switch disc.Op {
	case "create":
		var req connector.ChannelCreateRequest
		if err := json.Unmarshal(args, &req); err != nil {
			return toolErr("invalid channeldef create arguments: " + err.Error()), nil
		}
		res, err := env.connector.CreateChannel(ctx, req)
		if err != nil {
			return toolErr("channeldef create: " + err.Error()), nil
		}
		return toolResultJSON(res), nil
	case "update":
		var req connector.ChannelUpdateRequest
		if err := json.Unmarshal(args, &req); err != nil {
			return toolErr("invalid channeldef update arguments: " + err.Error()), nil
		}
		res, err := env.connector.UpdateChannel(ctx, disc.Name, req)
		if err != nil {
			return toolErr("channeldef update: " + err.Error()), nil
		}
		return toolResultJSON(res), nil
	case "delete":
		if err := env.connector.DeleteChannel(ctx, disc.Name); err != nil {
			return toolErr("channeldef delete: " + err.Error()), nil
		}
		return toolResultJSON(map[string]any{"name": disc.Name, "deleted": true}), nil
	case "purge":
		res, err := env.connector.PurgeChannel(ctx, disc.Name)
		if err != nil {
			return toolErr("channeldef purge: " + err.Error()), nil
		}
		return toolResultJSON(res), nil
	case "":
		return toolErr("channeldef: missing required field: op"), nil
	default:
		return toolErr(fmt.Sprintf("channeldef: unknown op %q (want create, update, delete, purge)", disc.Op)), nil
	}
}

func handleUnregisterAgent(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var p struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return toolErr("invalid unregister_agent arguments: " + err.Error()), nil
	}
	if err := env.connector.UnregisterAgent(ctx, p.Name); err != nil {
		return toolErrFrom("unregister_agent", err), nil
	}
	return toolResultJSON(map[string]any{"unregistered": true, "name": p.Name}), nil
}

func handleListAgents(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var p struct {
		IncludeDynamic *bool `json:"include_dynamic"`
	}
	_ = json.Unmarshal(args, &p) // best-effort; defaults to true below
	includeDyn := true
	if p.IncludeDynamic != nil {
		includeDyn = *p.IncludeDynamic
	}
	agents, err := env.connector.ListAgents(ctx, includeDyn)
	if err != nil {
		return toolErrFrom("list_agents", err), nil
	}
	return toolResultJSON(struct {
		Agents []connector.AgentDescriptor `json:"agents"`
	}{Agents: agents}), nil
}

// --- Builtin wrappers (memory/channel/agentdef/evaluation/context) ---

// wrapBuiltin returns a handler that dispatches to one Connector
// builtin method. The connector returns ToolResult{Text, IsError};
// we map that 1:1 to the MCP tool/call response (content[].text +
// isError).
//
// CRITICAL: enrich ctx with mcpPrincipalCtx() BEFORE calling the Connector.
// The underlying tools (Memory/Channel/AgentDef/Evaluation/Context)
// gate every op on per-agent policy values from ctx. Without enrichment,
// MCP-direct callers see "no scope configured" errors on every call —
// the policies are missing from a bare bgCtx. mcpPrincipalCtx keys identity
// (UserID/TenantID) off the authenticated principal so user-scoped tools
// align with the off-run HTTP path; see internal/api/mcp/context.go.
// handleCredentialDef dispatches the RFC AR credential store over MCP. RFC CN: an
// ISOLATED substrate:user session (admitted to /v1/_mcp only for self-service, and
// gated by userSelfServiceTools to this tool alone) is confined to scope=user on
// its OWN subject, mirroring the HTTP handler via the shared
// credential.ConstrainToUserScope so the rule cannot drift between transports.
// Members / tenant operators / admin are unconstrained. The tenant/user/agent
// identity is stamped from the principal ctx (mcpPrincipalCtx), never the wire.
func handleCredentialDef(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("credentialdef: no connector wired")
	}
	if p, ok := auth.PrincipalFromContext(ctx); auth.IsIsolated(p, ok) {
		out, refused := credential.ConstrainToUserScope(args)
		if refused {
			return toolErr("credentialdef: an isolated user token may only manage scope=user credentials (its own); scope=tenant and scope=agent require substrate:tenant"), nil
		}
		args = out
	}
	res, err := env.connector.CredentialDef(mcpPrincipalCtx(ctx), args)
	if err != nil {
		return toolErrFrom("credentialdef", err), nil
	}
	return toolResultFromConnector(res), nil
}

func wrapBuiltin(toolName string, call func(connector.Connector, context.Context, json.RawMessage) (connector.ToolResult, error)) toolHandler {
	return func(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
		if env.connector == nil {
			return nil, fmt.Errorf("%s: no connector wired", toolName)
		}
		res, err := call(env.connector, mcpPrincipalCtx(ctx), args)
		if err != nil {
			// Classified when the error is typed, like every other MCP failure.
			return toolErrFrom(toolName, err), nil
		}
		return toolResultFromConnector(res), nil
	}
}

// wrapDataBuiltin is wrapBuiltin for the data tools (memory, path, document)
// with the synthetic agent name kept for the operator plane only (RFC FY
// Part A). mcpPrincipalCtx stamps one name for every principal, so its agent
// scope is the operator's off-run scope: a member, which cannot name an agent
// here, gets no agent name, and its call touching an agent scope (defaultScope
// when the input names none) is refused before the tool runs.
func wrapDataBuiltin(toolName, defaultScope string, call func(connector.Connector, context.Context, json.RawMessage) (connector.ToolResult, error)) toolHandler {
	inner := wrapBuiltin(toolName, func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		if p, ok := auth.PrincipalFromContext(ctx); !memberpath.OperatorPlane(p, ok) {
			ctx = tools.WithAgentName(ctx, "")
		}
		return call(c, ctx, in)
	})
	return func(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
		if p, ok := auth.PrincipalFromContext(ctx); !memberpath.OperatorPlane(p, ok) && memberpath.NamesAgentScope(args, defaultScope) {
			return toolErrValidation(toolName+": not found",
				"An agent's scope is reached from a run of that agent: pass scope user or tenant."), nil
		}
		return inner(ctx, env, args)
	}
}

// --- Pause/Resume/Snapshot handlers (PREVIEW mocks in v0.8.15) ---

func handlePauseRuntime(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var p struct {
		TimeoutMS int `json:"timeout_ms"`
	}
	_ = json.Unmarshal(args, &p)
	res, err := env.connector.PauseRuntime(ctx, p.TimeoutMS)
	if err != nil {
		return toolErrFrom("pause_runtime", err), nil
	}
	return toolResultJSON(res), nil
}

func handleResumeRuntime(ctx context.Context, env *handlerEnv, _ json.RawMessage) (*loommcp.CallToolResult, error) {
	res, err := env.connector.ResumeRuntime(ctx)
	if err != nil {
		return toolErrFrom("resume_runtime", err), nil
	}
	return toolResultJSON(res), nil
}

func handleGetRuntimeState(ctx context.Context, env *handlerEnv, _ json.RawMessage) (*loommcp.CallToolResult, error) {
	res, err := env.connector.GetRuntimeState(ctx)
	if err != nil {
		return toolErrFrom("get_runtime_state", err), nil
	}
	return toolResultJSON(res), nil
}

func handleResolveProbe(ctx context.Context, env *handlerEnv, _ json.RawMessage) (*loommcp.CallToolResult, error) {
	res, err := env.connector.ResolveProbe(ctx)
	if err != nil {
		return toolErrFrom("resolve_probe", err), nil
	}
	return toolResultJSON(res), nil
}

func handleCreateSnapshot(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var req connector.CreateSnapshotRequest
	_ = json.Unmarshal(args, &req)
	res, err := env.connector.CreateSnapshot(ctx, req)
	if err != nil {
		return toolErrFrom("create_snapshot", err), nil
	}
	return toolResultJSON(res), nil
}

func handleListSnapshots(ctx context.Context, env *handlerEnv, _ json.RawMessage) (*loommcp.CallToolResult, error) {
	res, err := env.connector.ListSnapshots(ctx)
	if err != nil {
		return toolErrFrom("list_snapshots", err), nil
	}
	return toolResultJSON(struct {
		Snapshots []connector.SnapshotDescriptor `json:"snapshots"`
	}{Snapshots: res}), nil
}

func handleGetSnapshot(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var p struct {
		SnapshotID string `json:"snapshot_id"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return toolErr("invalid get_snapshot arguments: " + err.Error()), nil
	}
	res, err := env.connector.GetSnapshot(ctx, p.SnapshotID)
	if err != nil {
		return toolErrFrom("get_snapshot", err), nil
	}
	return toolResultJSON(res), nil
}

func handleExportSnapshot(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var p struct {
		SnapshotID string `json:"snapshot_id"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return toolErr("invalid export_snapshot arguments: " + err.Error()), nil
	}
	res, err := env.connector.ExportSnapshot(ctx, p.SnapshotID)
	if err != nil {
		return toolErrFrom("export_snapshot", err), nil
	}
	return toolResultJSON(res), nil
}

func handleRestoreSnapshot(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var req connector.RestoreSnapshotRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return toolErr("invalid restore_snapshot arguments: " + err.Error()), nil
	}
	res, err := env.connector.RestoreSnapshot(ctx, req)
	if err != nil {
		return toolErrFrom("restore_snapshot", err), nil
	}
	return toolResultJSON(res), nil
}

func handleDeleteSnapshot(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var p struct {
		SnapshotID string `json:"snapshot_id"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return toolErr("invalid delete_snapshot arguments: " + err.Error()), nil
	}
	if err := env.connector.DeleteSnapshot(ctx, p.SnapshotID); err != nil {
		return toolErrFrom("delete_snapshot", err), nil
	}
	return toolResultJSON(map[string]any{"deleted": true, "snapshot_id": p.SnapshotID}), nil
}

// --- Helpers ---

// runEventPayload is the wire shape for notifications/loomcycle/run_event.
type runEventPayload struct {
	RunID   string          `json:"run_id"`
	AgentID string          `json:"agent_id"`
	Event   providers.Event `json:"event"`
}

// toolResultJSON marshals v as JSON and wraps it in a non-error MCP
// CallToolResult with a single text content block.
func toolResultJSON(v any) *loommcp.CallToolResult {
	raw, err := json.Marshal(v)
	if err != nil {
		// Internal failure — surface as tool error rather than panic.
		return toolErr("marshal result: " + err.Error())
	}
	return &loommcp.CallToolResult{
		Content: []loommcp.ContentBlock{{Type: "text", Text: string(raw)}},
	}
}

// toolErr returns an MCP tool/call response with isError=true and a
// single text content block carrying the error message. Distinct from
// the JSON-RPC -32603 error path: tool errors are a normal tool
// outcome the orchestrator surfaces to the user; -32603 is an
// internal-server-error path.
func toolErr(msg string) *loommcp.CallToolResult {
	return &loommcp.CallToolResult{
		Content: []loommcp.ContentBlock{{Type: "text", Text: msg}},
		IsError: true,
	}
}

// toolErrFrom is toolErr for a failure that still carries a TYPED error. The
// human-readable text is unchanged; the machine-readable half is added when the
// runtime knows what kind of failure this is. An unclassified error produces
// byte-identical JSON to toolErr, which is what keeps this additive.
func toolErrFrom(prefix string, err error) *loommcp.CallToolResult {
	res := toolErr(prefix + ": " + err.Error())
	if info, ok := errclassify.CategoryOf(err); ok {
		res.StructuredContent = loommcp.StructuredErrorJSON(info)
	}
	return res
}

// toolErrValidation is for a refusal the handler decides ITSELF — a missing
// field, a bad enum, an over-cap batch. There is no typed error to classify
// because the handler is the thing that knows: the caller sent something
// malformed and can fix it alone, which is exactly `validation`.
//
// `msg` stays the operator-facing text. `fix` is the next step handed to the
// agent, and should name what to change rather than restate what broke —
// a description that repeats the message costs tokens and carries no decision.
func toolErrValidation(msg, fix string) *loommcp.CallToolResult {
	res := toolErr(msg)
	res.StructuredContent = loommcp.StructuredErrorJSON(tools.ErrorInfo{
		Category:    tools.CategoryValidation,
		Retryable:   false,
		Description: fix,
	})
	return res
}

// runFailed reports whether a spawn result is a FAILED tool call.
//
// A cancelled run is deliberately not a failure: the caller asked for it, and
// reporting their own request back as an error would have an agent
// "recovering" from something it did on purpose. This mirrors the classifier,
// which leaves context.Canceled unclassified for the same reason.
func runFailed(r connector.SpawnRunResult) bool {
	switch r.Status {
	case "failed", "timeout":
		return true
	case "cancelled":
		return false
	}
	return r.Error != ""
}

// toolResultForRun is the ONE place a spawn result becomes a tool result.
//
// isError is DERIVED here rather than set by each writer. A census of the
// failure paths found seven writers — the connector's own failure and
// cancellation branches, its event-only error path, its batch-child fallback,
// the streaming spawner's two branches and the transport-timeout path — and
// only one of them had been taught to classify. Deriving at the single render
// point means a writer cannot forget, and a new one inherits it.
//
// Before this, a run that failed came back success-shaped: isError unset, with
// the failure buried in an `error` string inside the JSON payload. A caller had
// to parse the payload to learn the call had failed at all.
func toolResultForRun(r connector.SpawnRunResult) *loommcp.CallToolResult {
	res := toolResultJSON(r)
	if !runFailed(r) {
		return res
	}
	res.IsError = true
	if r.ErrorInfo != nil {
		res.StructuredContent = loommcp.StructuredErrorJSON(*r.ErrorInfo)
	}
	return res
}

// --- Interruption (v0.8.16) ---

// handleInterruptionResolve is the 21st LoomCycle MCP meta-tool. Lets
// an external orchestrator (Claude Code etc.) resolve a pending
// interrupt without speaking HTTP to loomcycle directly. Wraps
// connector.InterruptionResolve.
func handleInterruptionResolve(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("interruption_resolve: no connector wired")
	}
	var req connector.InterruptionResolveRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return toolErr("invalid interruption_resolve arguments: " + err.Error()), nil
	}
	if req.RunID == "" || req.InterruptID == "" {
		return toolErr("interruption_resolve: run_id and interrupt_id are required"), nil
	}
	res, err := env.connector.InterruptionResolve(ctx, req)
	if err != nil {
		return toolErrFrom("interruption_resolve", err), nil
	}
	return toolResultJSON(res), nil
}

// handleListChannels — v0.9.x n8n RFC Phase 0. Dispatches through
// Connector.ListChannels and returns the result as a JSON tool result.
func handleListChannels(ctx context.Context, env *handlerEnv, _ json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("list_channels: no connector wired")
	}
	resp, err := env.connector.ListChannels(ctx)
	if err != nil {
		return toolErrFrom("list_channels", err), nil
	}
	// A document's change feed is no channel an agent publishes to or awaits,
	// and there is one per document ever edited.
	resp.Channels = connector.WithoutDocumentFeeds(resp.Channels)
	// A workspace's own channel is its opening run's and its application's.
	resp.Channels = connector.WithoutWorkspaceChannels(resp.Channels)
	return toolResultJSON(resp), nil
}

// streamUserRunStatesArgs is the input to the stream_user_run_states
// meta-tool. Mirrors connector.StreamUserRunStatesRequest plus two
// extra fields that bound the blocking-aggregate code path (the
// streaming code path uses ctx done instead).
type streamUserRunStatesArgs struct {
	UserID   string   `json:"user_id"`
	Statuses []string `json:"statuses,omitempty"`
	Agent    string   `json:"agent,omitempty"`
	WalkID   string   `json:"walk_id,omitempty"`
	// ParentRunID: only this run's direct children.
	ParentRunID string `json:"parent_run_id,omitempty"`
	// Labels: only the runs of walks that carry every one of these.
	Labels    map[string]string `json:"labels,omitempty"`
	MaxEvents int               `json:"max_events,omitempty"`
	TimeoutMS int               `json:"timeout_ms,omitempty"`
}

// handleStreamUserRunStates has two code paths analogous to spawn_run:
//
//  1. Streaming (session opted into runEvents): each matching event
//     gets emitted as notifications/loomcycle/run_state; the tool
//     call returns when ctx fires or MaxEvents hit, with the count
//     of forwarded events.
//
//  2. Blocking (no opt-in): collects matching events into a slice
//     until MaxEvents or TimeoutMS, then returns the slice as the
//     tool result.
//
// Either way the final response is { "events": [...], "count": N }
// so adapters can branch on whether they want streaming or polled
// behaviour by setting the capability flag.
func handleStreamUserRunStates(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("stream_user_run_states: no connector wired")
	}
	var a streamUserRunStatesArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return toolErr("invalid stream_user_run_states arguments: " + err.Error()), nil
	}
	if a.UserID == "" {
		return toolErr("stream_user_run_states: user_id is required"), nil
	}
	// A user id is unique only within its tenant, so the stream is confined to
	// the session principal's tenant exactly as the HTTP and gRPC streams are —
	// otherwise a tenant session naming a user id receives that id's run
	// transitions from every tenant. Open mode, the legacy operator and an admin
	// stay unscoped. A member (isolated or not) may watch only its own user; any
	// other id gets the same opaque answer HTTP gives (404, no cross-user oracle).
	p, ok := auth.PrincipalFromContext(ctx)
	if auth.OwnRowsOnly(p, ok) && a.UserID != p.Subject {
		return toolErr("stream_user_run_states: no such user"), nil
	}
	req := connector.StreamUserRunStatesRequest{
		UserID:   a.UserID,
		Statuses: a.Statuses,
		Agent:    a.Agent,
		WalkID:   a.WalkID,
		// One run's direct children; with walk_id an event must pass both.
		ParentRunID: a.ParentRunID,
		Labels:      a.Labels,
	}
	if ok && !p.Legacy && !auth.HasScope(p.Scopes, auth.ScopeAdmin) {
		req.TenantID, req.TenantScoped = p.TenantID, true
	}
	if a.MaxEvents <= 0 {
		a.MaxEvents = 16
	}
	if a.TimeoutMS <= 0 {
		a.TimeoutMS = 30000
	}

	useStreaming := env.session != nil && env.session.RunEventsEnabled()
	collected := make([]connector.RunStateEvent, 0, a.MaxEvents)
	var count int

	streamCtx, cancel := context.WithTimeout(ctx, time.Duration(a.TimeoutMS)*time.Millisecond)
	defer cancel()

	visit := func(evt connector.RunStateEvent) error {
		count++
		if useStreaming {
			env.notify("notifications/loomcycle/run_state", evt)
		} else {
			collected = append(collected, evt)
		}
		if count >= a.MaxEvents {
			return connector.ErrStopStreaming
		}
		return nil
	}

	err := env.connector.StreamUserRunStates(streamCtx, req, visit)
	if errors.Is(err, connector.ErrInvalidWalkFilter) {
		return toolErrValidation("stream_user_run_states: "+err.Error(), walkLabelsHint), nil
	}
	if err != nil {
		return toolErrFrom("stream_user_run_states", err), nil
	}
	return toolResultJSON(struct {
		Events []connector.RunStateEvent `json:"events"`
		Count  int                       `json:"count"`
	}{Events: collected, Count: count}), nil
}

const walkLabelsHint = "Send labels as {name: value}, exactly as the walk was started with."

// One stream_walks call holds a concurrency slot, and its events in memory,
// for no longer and no more than this. A longer wait is another call.
const (
	streamWalksMaxEvents    = 1000
	streamWalksMaxTimeoutMS = 5 * 60 * 1000
)

// handleStreamWalks collects the transitions of many walks for a bounded time,
// or forwards them as notifications to a session that opted into runEvents, as
// handleStreamUserRunStates does. gap says that events were lost.
func handleStreamWalks(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("stream_walks: no connector wired")
	}
	var a struct {
		connector.WalkStreamRequest
		MaxEvents int `json:"max_events,omitempty"`
		TimeoutMS int `json:"timeout_ms,omitempty"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return toolErr("invalid stream_walks arguments: " + err.Error()), nil
		}
	}
	if a.MaxEvents <= 0 {
		a.MaxEvents = 16
	}
	if a.TimeoutMS <= 0 {
		a.TimeoutMS = 30000
	}
	a.MaxEvents = min(a.MaxEvents, streamWalksMaxEvents)
	a.TimeoutMS = min(a.TimeoutMS, streamWalksMaxTimeoutMS)
	streamCtx, cancel := context.WithTimeout(ctx, time.Duration(a.TimeoutMS)*time.Millisecond)
	defer cancel()
	useStreaming := env.session != nil && env.session.RunEventsEnabled()
	out := struct {
		Events []connector.RunStateEvent `json:"events"`
		Count  int                       `json:"count"`
		Gap    bool                      `json:"gap,omitempty"`
	}{Events: []connector.RunStateEvent{}}
	err := env.connector.StreamWalks(streamCtx, a.WalkStreamRequest, func(f connector.WalkStreamFrame) error {
		if f.Lost > 0 {
			out.Gap = true
			if useStreaming {
				env.notify("notifications/loomcycle/stream_gap", map[string]int64{"lost": f.Lost})
			}
		}
		if f.Event == nil {
			return nil
		}
		out.Count++
		if useStreaming {
			env.notify("notifications/loomcycle/run_state", f.Event)
		} else {
			out.Events = append(out.Events, *f.Event)
		}
		if out.Count >= a.MaxEvents {
			return connector.ErrStopStreaming
		}
		return nil
	})
	if errors.Is(err, connector.ErrInvalidWalkFilter) {
		return toolErrValidation("stream_walks: "+err.Error(), walkLabelsHint), nil
	}
	if err != nil {
		return toolErrFrom("stream_walks", err), nil
	}
	return toolResultJSON(out), nil
}

// --- v0.9.x Channel CRUD handlers ---
//
// Each takes the Connector request shape verbatim — scope + scope_id
// + channel + op-specific fields. No URL-path-derived scope_id like
// the HTTP per-user route family; MCP callers supply both scope and
// scope_id directly. The MCP server is bearer-authed (LoomCycle MCP
// server's stdio transport runs inside the operator's trust boundary)
// so the cross-channel + cross-user reach is equivalent to the
// admin HTTP routes.

func handlePublishChannel(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("publish_channel: no connector wired")
	}
	var req connector.ChannelPublishRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return toolErr("invalid publish_channel arguments: " + err.Error()), nil
	}
	res, err := env.connector.PublishChannel(ctx, req)
	if err != nil {
		return toolErrFrom("publish_channel", err), nil
	}
	return toolResultJSON(res), nil
}

func handleSubscribeChannel(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("subscribe_channel: no connector wired")
	}
	var req connector.ChannelSubscribeRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return toolErr("invalid subscribe_channel arguments: " + err.Error()), nil
	}
	res, err := env.connector.SubscribeChannel(ctx, req)
	if err != nil {
		return toolErrFrom("subscribe_channel", err), nil
	}
	return toolResultJSON(res), nil
}

func handlePeekChannel(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("peek_channel: no connector wired")
	}
	var req connector.ChannelPeekRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return toolErr("invalid peek_channel arguments: " + err.Error()), nil
	}
	res, err := env.connector.PeekChannel(ctx, req)
	if err != nil {
		return toolErrFrom("peek_channel", err), nil
	}
	return toolResultJSON(res), nil
}

// handleListTeamChannels lists a team's own channels with their definitions
// and counts. The connector resolves the team in the caller's tenant.
func handleListTeamChannels(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("list_team_channels: no connector wired")
	}
	var req connector.TeamChannelsRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return toolErr("invalid list_team_channels arguments: " + err.Error()), nil
	}
	res, err := env.connector.ListTeamChannels(ctx, req)
	if err != nil {
		return toolErrFrom("list_team_channels", err), nil
	}
	return toolResultJSON(res), nil
}

// handlePeekTeamChannel reads one of a team's own channels without advancing
// any cursor.
func handlePeekTeamChannel(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("peek_team_channel: no connector wired")
	}
	var req connector.TeamChannelPeekRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return toolErr("invalid peek_team_channel arguments: " + err.Error()), nil
	}
	res, err := env.connector.PeekTeamChannel(ctx, req)
	if err != nil {
		return toolErrFrom("peek_team_channel", err), nil
	}
	return toolResultJSON(res), nil
}

// handleReleaseTeamChannel delivers held messages on one of a team's own
// channels to the team's readers.
func handleReleaseTeamChannel(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("release_team_channel: no connector wired")
	}
	var req connector.TeamChannelReleaseRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return toolErr("invalid release_team_channel arguments: " + err.Error()), nil
	}
	res, err := env.connector.ReleaseTeamChannel(ctx, req)
	if err != nil {
		return toolErrFrom("release_team_channel", err), nil
	}
	return toolResultJSON(res), nil
}

func handleAckChannel(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("ack_channel: no connector wired")
	}
	var req connector.ChannelAckRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return toolErr("invalid ack_channel arguments: " + err.Error()), nil
	}
	res, err := env.connector.AckChannel(ctx, req)
	if err != nil {
		return toolErrFrom("ack_channel", err), nil
	}
	return toolResultJSON(res), nil
}

// handleErasure serves the `erasure` tool: op=report (read-only) and op=execute
// (removes tiers 1+2), both delegating to the shared connector so this transport
// cannot drift from HTTP or gRPC.
//
// THE TENANT COMES FROM THE PRINCIPAL, NEVER THE WIRE. A subject id is only
// unique within one tenant, so accepting a tenant argument here would let any
// session enumerate — or erase — a subject in someone else's tenant. There is
// deliberately no tenant field in the arguments schema.
//
// Open mode (no principal) resolves to the shared "" tenant, matching every
// other tenant-confined tool.
func handleErasure(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var p struct {
		Op      string `json:"op"`
		Subject string `json:"subject"`
		DryRun  *bool  `json:"dry_run"`
		Confirm string `json:"confirm"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return toolErr("invalid erasure arguments: " + err.Error()), nil
	}
	if p.Subject == "" {
		return toolErr("erasure: subject is required"), nil
	}
	var tenant string
	if pr, ok := auth.PrincipalFromContext(ctx); ok {
		tenant = pr.TenantID
	}

	switch p.Op {
	case "", "report":
		rep, err := env.connector.ErasureReport(ctx, tenant, p.Subject)
		if err != nil {
			return toolErr("erasure report: " + err.Error()), nil
		}
		return toolResultJSON(rep), nil
	case "execute":
		// Defaulted here for the same reason HTTP defaults it: an omitted field
		// must mean DO NOTHING. A model that emits {"op":"execute","subject":…}
		// and forgets dry_run gets a dry run, not a deletion.
		dryRun := true
		if p.DryRun != nil {
			dryRun = *p.DryRun
		}
		res, err := env.connector.ErasureExecute(ctx, erasure.ExecuteRequest{
			Tenant: tenant, Subject: p.Subject, DryRun: dryRun, Confirm: p.Confirm,
		})
		if err != nil {
			return toolErr("erasure execute: " + err.Error()), nil
		}
		return toolResultJSON(res), nil
	default:
		return toolErr(`erasure: unknown op "` + p.Op + `" (must be one of: report, execute)`), nil
	}
}

// handleIdentity serves the `identity` tool: the in-run Identity tool, for
// the principal on ctx, so an MCP client gets the answers a run would — plus
// op=tenants, which only this surface offers.
//
// It replaced the `directory` tool: directory op=users is identity op=users
// (active_only for the activity listing) and op=inspect is op=held, which
// needs the grant to manage principals.
//
// THE TENANT COMES FROM THE PRINCIPAL, NEVER THE WIRE — mcpPrincipalCtx
// stamps it and the tool reads nothing else; a subject id is only unique
// within one tenant.
//
// op=tenants is ADMIN-ONLY and refused here rather than filtered: the counts are
// unremarkable, but the LIST is cross-tenant information. Returning an empty list
// to a tenant principal would be a lie; returning a filtered one would still
// confirm its own tenant's existence in a shape the caller can't distinguish.
func handleIdentity(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var p struct {
		Op string `json:"op"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return toolErr("invalid identity arguments: " + err.Error()), nil
	}
	if p.Op != "tenants" {
		return identityBuiltin(ctx, env, args)
	}
	isAdmin := true // open mode: no principal, nothing to withhold
	if pr, ok := auth.PrincipalFromContext(ctx); ok {
		isAdmin = auth.HasScope(pr.Scopes, auth.ScopeAdmin)
	}
	if !isAdmin {
		return toolErr("identity: op=tenants requires an operator-admin token — " +
			"the list of tenants is itself cross-tenant information"), nil
	}
	rows, err := env.connector.DirectoryTenants(ctx)
	if err != nil {
		return toolErr("identity tenants: " + err.Error()), nil
	}
	return toolResultJSON(map[string]any{
		"tenants": rows,
		"notes": []string{
			"derived from runs, so a tenant that has never started a run does not " +
				"appear — an empty list means no ACTIVITY, not no tenants.",
		},
	}), nil
}

// identityBuiltin is every identity op but tenants: the Identity tool.
var identityBuiltin = wrapBuiltin("identity", func(c connector.Connector, ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return c.Identity(ctx, in)
})

// toolResultFromConnector renders a builtin's result onto the MCP wire.
//
// resultCount is emitted whenever the tool counted, INCLUDING zero. Zero is the
// whole point: it is what lets a caller tell "the query ran and matched
// nothing" from "the query did not run", without reading the prose. A tool that
// does not count emits no key at all, which is a different statement from
// counting zero and must stay distinguishable from it.
func toolResultFromConnector(res connector.ToolResult) *loommcp.CallToolResult {
	out := &loommcp.CallToolResult{
		Content: []loommcp.ContentBlock{{Type: "text", Text: res.Text}},
		IsError: res.IsError,
	}
	// A count alongside a failure would describe a result set that does not
	// exist; the error payload is the meaningful half there.
	if res.Count != nil && !res.IsError {
		if raw, err := json.Marshal(map[string]int{"resultCount": *res.Count}); err == nil {
			out.StructuredContent = raw
		}
	}
	if res.IsError && res.ErrorInfo != nil {
		info := *res.ErrorInfo
		info.CallFormat = mcpCallFormat(info.CallFormat)
		out.StructuredContent = loommcp.StructuredErrorJSON(info)
	}
	return out
}

// mcpCallFormat names the tools in a call format the way an MCP client knows
// them. Over MCP the builtins are the lowercased meta-tools (`document`,
// `context`), so a format naming `Document` would send the client to a tool it
// does not have. A copy: the dispatcher's value is never written through.
func mcpCallFormat(cf *tools.CallFormat) *tools.CallFormat {
	if cf == nil {
		return nil
	}
	out := *cf
	out.Tool = strings.ToLower(cf.Tool)
	if cf.Reference != nil {
		ref := *cf.Reference
		ref.Tool = strings.ToLower(ref.Tool)
		out.Reference = &ref
	}
	return &out
}

// handleRetuneRun changes a RUNNING agent's settings without sending it a turn —
// the MCP twin of POST /v1/runs/{run_id}/retune and the RetuneRun RPC, and the
// fifth and last surface the retune reaches.
//
// It answers with the run's MERGED configuration rather than an acknowledgement,
// because a caller cannot recompute it: naming a model clears the provider and
// naming a tier clears the model, so echoing the request back would show
// something the run does not hold.
func handleRetuneRun(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("retune_run: no connector wired")
	}
	var p struct {
		AgentID string `json:"agent_id"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return toolErr("invalid retune_run arguments: " + err.Error()), nil
	}
	if p.AgentID == "" {
		return toolErr("retune_run: agent_id is required"), nil
	}
	var ov connector.RunOverrides
	if err := json.Unmarshal(args, &ov); err != nil {
		return toolErr("invalid retune_run overrides: " + err.Error()), nil
	}
	if ov.IsZero() {
		// Not an absorbed no-op: an empty set means the field names were
		// misspelled, and reporting success for a call that changed nothing is
		// how that mistake stays invisible.
		return toolErr("retune_run: at least one override is required (model, provider, tier, effort, max_tokens, max_iterations, unbounded_iterations, max_concurrent_children, retry_attempts, memory_inject_max_tokens, memory_index_max_bytes, inject_tool_guide, interactive, interruption, review, tool_choice, output_format, routing)"), nil
	}
	run, err := env.connector.GetRun(ctx, p.AgentID)
	if err != nil {
		return toolErrFrom("retune_run", err), nil
	}
	if run.RunID == "" {
		return toolErr("retune_run: no run_id for agent_id " + p.AgentID), nil
	}
	if err := env.connector.RetuneRun(ctx, run.RunID, ov); err != nil {
		return toolErrFrom("retune_run", err), nil
	}
	return toolResultJSON(map[string]any{"run_id": run.RunID, "retuned": true}), nil
}

// handleReviewRun delivers an operator's verdict on a held run — the MCP twin of
// POST /v1/runs/{run_id}/review and the ReviewRun RPC. The run is addressed by
// agent_id, like every other run tool here, and resolved to its run_id.
//
// An MCP client of this server is an operator, not one of loomcycle's own
// agents: the verdict is never offered to an agent as a built-in tool.
func handleReviewRun(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("review_run: no connector wired")
	}
	var p struct {
		AgentID  string `json:"agent_id"`
		Decision string `json:"decision"`
		Feedback string `json:"feedback"`
		Round    int    `json:"round"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return toolErrValidation("invalid review_run arguments: "+err.Error(), "Send agent_id, decision and optionally feedback."), nil
	}
	if p.AgentID == "" {
		return toolErrValidation("review_run: agent_id is required", "Pass the agent_id spawn_run returned."), nil
	}
	run, err := env.connector.GetRun(ctx, p.AgentID)
	if err != nil {
		return toolErrFrom("review_run", err), nil
	}
	if run.RunID == "" {
		return toolErr("review_run: no run_id for agent_id " + p.AgentID), nil
	}
	delivered, err := env.connector.ReviewRun(ctx, run.RunID, p.Decision, p.Feedback, p.Round, store.InterruptResolvedByAPI)
	switch {
	case errors.Is(err, connector.ErrInvalidReviewDecision):
		return toolErrValidation("review_run: "+strings.TrimPrefix(err.Error(), "connector: "),
			`Use decision "approve" with no feedback, or "reject" with or without it; round, if sent, is the held_review.round get_run returned.`), nil
	case errors.Is(err, connector.ErrReviewRoundMismatch):
		res := toolErr("review_run: " + err.Error())
		res.StructuredContent = loommcp.StructuredErrorJSON(tools.ErrorInfo{
			Category:    tools.CategoryBusiness,
			Description: "Read the revised answer with get_run (held_review) and rule on that one.",
		})
		return res, nil
	case errors.Is(err, connector.ErrRunNotHeld):
		res := toolErr("review_run: the run is not held for review")
		res.StructuredContent = loommcp.StructuredErrorJSON(tools.ErrorInfo{
			Category:    tools.CategoryBusiness,
			Description: "The run is still working or waiting for input. A verdict applies only once it is held (its awaiting_review event); check get_run and try again then.",
		})
		return res, nil
	case errors.Is(err, connector.ErrSteerQueueFull):
		res := toolErr("review_run: the run's input queue is full")
		res.StructuredContent = loommcp.StructuredErrorJSON(tools.ErrorInfo{
			Category: tools.CategoryTransient, Retryable: true,
			Description: "Retry shortly.",
		})
		return res, nil
	case err != nil:
		return toolErrFrom("review_run", err), nil
	}
	return toolResultJSON(map[string]any{"run_id": run.RunID, "decision": p.Decision, "delivered": delivered}), nil
}

// handleConfiguredRun is the configured_run tool: a run created now and started
// later. Every rule — validation, the draft cap, agent_id reservation, the
// identity kept at start, secrets never stored — lives in the connector,
// shared with the HTTP routes and the gRPC RPCs; this maps its arguments.
// Its refusals are classified by errclassify from the code each one names,
// the classification gRPC reads too — so the two cannot disagree about which
// refusal clears by waiting (rate_limited) and which needs the caller to act
// (configured_run_cap).
func handleConfiguredRun(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	if env.connector == nil {
		return nil, fmt.Errorf("configured_run: no connector wired")
	}
	var p struct {
		Op    string          `json:"op"`
		RunID string          `json:"run_id"`
		Patch json.RawMessage `json:"patch"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return toolErrValidation("invalid configured_run arguments: "+err.Error(), "Send op and the fields that op takes."), nil
	}
	needRun := func() *loommcp.CallToolResult {
		if p.RunID == "" {
			return toolErrValidation("configured_run: op="+p.Op+" needs run_id", "Pass the run_id that op=create returned.")
		}
		return nil
	}
	switch p.Op {
	case "create":
		var req connector.ConfiguredRunRequest
		if err := json.Unmarshal(args, &req); err != nil {
			return toolErrValidation("invalid configured_run create arguments: "+err.Error(), "Pass agent and segments as spawn_run takes them."), nil
		}
		res, err := env.connector.CreateConfiguredRun(ctx, req)
		if err != nil {
			return toolErrFrom("configured_run create", err), nil
		}
		return toolResultJSON(res), nil
	case "update":
		if r := needRun(); r != nil {
			return r, nil
		}
		if len(p.Patch) == 0 {
			return toolErrValidation("configured_run: op=update needs patch", "Pass patch: an object of the fields to replace."), nil
		}
		res, err := env.connector.UpdateConfiguredRun(ctx, p.RunID, p.Patch)
		if err != nil {
			return toolErrFrom("configured_run update", err), nil
		}
		return toolResultJSON(res), nil
	case "start":
		if r := needRun(); r != nil {
			return r, nil
		}
		var secrets connector.RunSecrets
		_ = json.Unmarshal(args, &secrets)
		res, err := env.connector.StartConfiguredRun(ctx, p.RunID, secrets)
		if err != nil {
			return toolErrFrom("configured_run start", err), nil
		}
		// The same render point spawn_run uses, so a run that failed is an
		// error-shaped tool result here too.
		return toolResultForRun(res), nil
	case "delete":
		if r := needRun(); r != nil {
			return r, nil
		}
		if err := env.connector.DeleteConfiguredRun(ctx, p.RunID); err != nil {
			return toolErrFrom("configured_run delete", err), nil
		}
		return toolResultJSON(map[string]any{"run_id": p.RunID, "deleted": true}), nil
	case "":
		return toolErrValidation("configured_run: op is required", "Pass op: create, update, start or delete."), nil
	default:
		return toolErrValidation("configured_run: unknown op "+strconv.Quote(p.Op), "Use op create, update, start or delete."), nil
	}
}
