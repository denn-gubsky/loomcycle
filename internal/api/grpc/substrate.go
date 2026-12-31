package grpc

import (
	"context"
	"encoding/json"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/api/memberpath"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// Operator-trust constants for gRPC substrate dispatches.
// Without these, the inbound gRPC ctx carries no policy and the
// in-process tools default-deny every call. Same pattern as the
// HTTP substrate_admin.go's substrateAdminCtx and the MCP
// operatorCtx — distinct synthetic identifiers so audit logs
// distinguish gRPC-admin from HTTP-admin from MCP-direct.
const (
	grpcSubstrateAdminAgentID   = "a_grpc-admin"
	grpcSubstrateAdminUserID    = tools.OffRunOperatorGRPC
	grpcSubstrateAdminAgentName = tools.OffRunOperatorGRPC
)

// substrateGRPCCtx stamps the operator-trust ctx for gRPC
// substrate admin dispatches. Mirror of HTTP substrateAdminCtx
// and MCP operatorCtx — without this every gRPC AgentDef /
// SkillDef call hits the in-process tool's default-deny scope
// gate and returns is_error=true with the "no scopes" refusal.
//
// Grants all six policies (Memory + Channel + AgentDef + SkillDef
// + Evaluation + History) even though only AgentDef + SkillDef
// have RPCs today. dispatchSubstrateRPC is a shared helper; a
// future RPC reusing it would silently default-deny without these
// grants. Keep symmetric with operatorCtx / substrateAdminCtx.
func substrateGRPCCtx(ctx context.Context) context.Context {
	// RFC N tenant invariant: tenant from the authoritative principal the
	// gRPC interceptor stamped on ctx, NEVER the wire. Mirrors HTTP
	// substrateAdminCtx — without carrying TenantID the def-tools stamp
	// every gRPC-admin-registered def into the shared "" tenant. Zero
	// value "" when no principal → shared tenant (correct single-tenant).
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		// No principal: open mode, or the legacy shared-secret fallback when no
		// principal resolver is wired — either way the operator (mirrors the
		// HTTP substrateAdminCtx).
		ctx = tools.WithUnauthenticatedOperator(ctx)
	}
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{
		UserID:   grpcSubstrateAdminUserID,
		AgentID:  grpcSubstrateAdminAgentID,
		TenantID: principal.TenantID,
		// RFC BX P2b defense-in-depth: stamp the isolation bit server-side from the
		// principal so ConfineIsolatedScope still refuses tenant/global data scopes
		// if an isolated (substrate:user-topped) principal ever reaches this gRPC
		// substrate path. The substrate RPCs gate on substrate:tenant, which a
		// substrate:user token cannot satisfy, so this is unreachable today; the
		// stamp keeps the invariant true if that gate is ever widened.
		Isolated: auth.IsIsolated(principal, ok),
	})
	ctx = tools.WithAgentName(ctx, grpcSubstrateAdminAgentName)
	// RFC FY Part B: who is calling, as on the HTTP plane — a member the gRPC
	// member path admits gets the grants below and is still not the operator.
	ctx = tools.WithCallerTier(ctx, tools.TierForPrincipal(principal, ok, principal.TenantID))
	ctx = tools.WithScheduleDefPolicy(ctx, tools.ScheduleDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: grpcSubstrateAdminAgentName,
	})
	ctx = tools.WithA2AServerCardDefPolicy(ctx, tools.A2AServerCardDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: grpcSubstrateAdminAgentName,
	})
	ctx = tools.WithA2AAgentDefPolicy(ctx, tools.A2AAgentDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: grpcSubstrateAdminAgentName,
	})
	// WebhookDef: same operator-trust posture; "any" scope lets the
	// gRPC-admin call create/fork/retire any webhook name
	// (RFC H WH-3 / mirrors A2AAgentDef).
	ctx = tools.WithWebhookDefPolicy(ctx, tools.WebhookDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: grpcSubstrateAdminAgentName,
	})
	// MemoryBackendDef: same operator-trust posture; "any" scope lets the
	// gRPC-admin call create/fork/retire any backend name
	// (RFC I MR-3a / mirrors WebhookDef).
	ctx = tools.WithMemoryBackendDefPolicy(ctx, tools.MemoryBackendDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: grpcSubstrateAdminAgentName,
	})
	// DocumentSourceDef: same operator-trust posture; "any" scope lets the
	// gRPC-admin call create/fork/retire any document-source name (RFC CE).
	ctx = tools.WithDocumentSourceDefPolicy(ctx, tools.DocumentSourceDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: grpcSubstrateAdminAgentName,
	})
	// OperatorTokenDef: decided by who is calling — everything for an admin,
	// a tenant operator's own scrape tokens, nothing for anyone else the
	// per-RPC gate let through.
	ctx = tools.WithOperatorTokenDefPolicy(ctx, tools.OperatorTokenDefPolicyFor(principal, ok))
	// History tool (RFC BE): own-scope access (self/user/tenant) always; the
	// cross-tenant `global` scope only for an admin principal — mirrors the HTTP
	// substrateAdminUserCtx grant + the in-loop historyGlobalAllowed gate. The
	// History tool's scope vocabulary is {self,user,tenant,global} matched
	// EXACTLY (containsScope has no wildcard), so the def-family "any" token
	// means nothing to it — granting "any" would refuse EVERY op. A tenant
	// operator reaching the History RPC is thus confined to its own tenant even
	// though the route gate (ScopeTenant) admits it.
	// RFC BY: cap a delegated USER (member — neither tenant operator nor admin)
	// to its OWN chats [self, user]; tenant adds `tenant`; admin adds `global`.
	// Mirror of the HTTP substrateAdminCtx derivation so the History tool
	// confines a member identically on either transport, keeping the invariant
	// true if the gRPC History RPC gate is ever opened to member-read.
	histScopes := []string{"self", "user"}
	switch {
	case auth.HasScope(principal.Scopes, auth.ScopeAdmin):
		histScopes = []string{"self", "user", "tenant", "global"}
	case auth.HasScope(principal.Scopes, auth.ScopeTenant):
		histScopes = []string{"self", "user", "tenant"}
	}
	ctx = tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) {
		// tools-ceiling wildcard ceiling (F11): operator-trust path → mirror HTTP
		// substrateAdminCtx + MCP operatorCtx so a gRPC `agentdef`/`skilldef`
		// create with a tool-bearing tools overlay validates instead of
		// refusing "caller's effective tools not on ctx". Per-run contexts
		// keep the agent's actual list, so the in-loop escalation guard is unchanged.
		p.Tools = []string{"*"}
		// RFC BL P2: the operator substrate plane also gets the consolidation grant
		// (own-scope, tenant-confined), consistent with the open memory scope here.
		// It does NOT get the origin=consolidator provenance stamp — that requires an
		// actual run and this plane has no run id (see builtin.provenanceForSet).
		p.Memory = tools.MemoryPolicyValue{
			AllowedScopes: []string{"agent", "user", "global"},
			Consolidation: true,
		}
		// Channel: unrestricted, said with the discriminator rather than a "*" in
		// the allowlist. The matcher supports an exact name and a trailing "/*"
		// prefix only, so the old []string{"*"} matched NO channel and this plane
		// silently held no channel authority at all.
		p.Channel = tools.ChannelPolicyValue{
			AllPublish:   true,
			AllSubscribe: true,
		}
		p.AgentDef = tools.AgentDefPolicyValue{
			Scopes:   []string{"any"},
			SelfName: grpcSubstrateAdminAgentName,
		}
		p.Skill = tools.SkillPolicyValue{Granted: true} // RFC BA: nil patterns = allow all skills
		// VolumeDef: same operator-trust posture; "any" scope lets the
		// gRPC-admin call create/delete/purge any volume name. The tool still
		// stamps the authoritative tenant (RunIdentity above) + opaque-404s
		// cross-tenant (RFC AH / mirrors MemoryBackendDef).
		p.VolumeDef = tools.VolumeDefPolicyValue{
			Scopes: []string{"any"},
		}
		// Evaluation: the grant every off-run transport shares (HTTP, MCP), from the
		// token — not every op for every principal.
		p.Evaluation = tools.OffRunEvaluationPolicy(principal, ok)
		p.History = tools.HistoryPolicyValue{Scopes: histScopes}
	})
	return ctx
}

// substrateGRPCUserCtx is substrateGRPCCtx with the user_id resolved to the
// authenticated principal's Subject (not the synthetic grpc-admin id), so an
// off-run scope:"user" Path/Document op operates on the SAME user-scope data
// the principal's agent runs use (runs derive user_id from principal.Subject).
// Mirror of the HTTP substrateAdminUserCtx. Tenant + the synthetic agent
// identity are unchanged; no principal / empty subject → synthetic fallback.
func substrateGRPCUserCtx(ctx context.Context) context.Context {
	base := substrateGRPCCtx(ctx)
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || principal.Subject == "" {
		return base
	}
	return tools.WithRunIdentity(base, tools.RunIdentityValue{
		UserID:   principal.Subject,
		AgentID:  grpcSubstrateAdminAgentID,
		TenantID: principal.TenantID,
		// RFC BX P2b defense-in-depth: carry the isolation bit (see substrateGRPCCtx).
		Isolated: auth.IsIsolated(principal, ok),
	})
}

// substrateGRPCDataCtx is substrateGRPCUserCtx for the data RPCs (Path,
// Document, Memory) with the synthetic agent name kept for the operator plane
// only (RFC FY Part A). Every caller of these RPCs gets the same synthetic
// name, so its agent scope is the operator's off-run scope; a member, which
// cannot name an agent here, gets none, and the tools refuse it scope=agent.
func substrateGRPCDataCtx(ctx context.Context) context.Context {
	out := substrateGRPCUserCtx(ctx)
	if p, ok := auth.PrincipalFromContext(ctx); !memberpath.OperatorPlane(p, ok) {
		out = tools.WithAgentName(out, "")
	}
	return out
}

// memberAgentScopeRefusal refuses, NotFound, a member's Path, Document or
// Memory call that touches an agent scope (defaultScope when the input names
// none): it has no off-run agent scope on this transport, which names no
// agent. nil for the operator plane and for every other call.
func memberAgentScopeRefusal(ctx context.Context, req *loomcyclepb.SubstrateRequest, defaultScope string) error {
	if p, ok := auth.PrincipalFromContext(ctx); memberpath.OperatorPlane(p, ok) || !memberpath.NamesAgentScope(req.GetInputJson(), defaultScope) {
		return nil
	}
	return status.Error(codes.NotFound, "not found")
}

// v0.8.22 substrate admin RPCs. Mirror of the
// /v1/_agentdef + /v1/_skilldef HTTP endpoints — different
// transport, identical semantics. Both dispatch through the
// Connector (same path the MCP `agentdef` / `skilldef`
// meta-tools take).
//
// Each handler is intentionally trivial: validate the input
// is well-formed JSON, forward to the Connector method, wrap
// the typed result back into the proto response shape.
// Tool-level refusals come back as is_error=true on the
// response; transport-level errors come back as gRPC status
// codes.

// AgentDef serves the AgentDef gRPC RPC.
func (s *Server) AgentDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPC(ctx, "AgentDef", req, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		res, err := s.connector.AgentDef(ctx, in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// SkillDef serves the SkillDef gRPC RPC.
func (s *Server) SkillDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPC(ctx, "SkillDef", req, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		res, err := s.connector.SkillDef(ctx, in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// MCPServerDef serves the v0.9.x MCPServerDef gRPC RPC — dynamic MCP
// server registration substrate. Mirror of AgentDef + SkillDef RPC
// shape; the body is op-discriminated input_json the Connector method
// dispatches.
func (s *Server) MCPServerDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPC(ctx, "MCPServerDef", req, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		res, err := s.connector.MCPServerDef(ctx, in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// ScheduleDef serves the v1.x RFC E ScheduleDef gRPC RPC —
// scheduled-runs substrate. Same shape as the other three substrate
// RPCs; op-discriminated input_json (create / fork / get / list /
// retire) routes via the Connector to the in-process tool. An op that can
// start a run also needs runs:create, as on POST /v1/_scheduledef.
func (s *Server) ScheduleDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	if op, need := builtin.TriggerDefMissingScope(ctx, req.GetInputJson()); need != "" {
		return nil, status.Errorf(codes.PermissionDenied, "insufficient scope: ScheduleDef op=%s requires %s", op, need)
	}
	return s.dispatchSubstrateRPC(ctx, "ScheduleDef", req, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		res, err := s.connector.ScheduleDef(ctx, in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// A2AServerCardDef serves the v1.x RFC G A2AServerCardDef gRPC RPC —
// A2A-server-card substrate. Same shape as the other substrate RPCs;
// op-discriminated input_json routes via the Connector to the in-process
// tool.
func (s *Server) A2AServerCardDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPC(ctx, "A2AServerCardDef", req, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		res, err := s.connector.A2AServerCardDef(ctx, in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// A2AAgentDef serves the v1.x RFC G A2AAgentDef gRPC RPC — A2A-agent
// substrate. Same shape as the other substrate RPCs.
func (s *Server) A2AAgentDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPC(ctx, "A2AAgentDef", req, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		res, err := s.connector.A2AAgentDef(ctx, in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// WebhookDef serves the v1.x RFC H WebhookDef gRPC RPC — inbound-webhook
// substrate. Same shape as the other substrate RPCs.
// (RFC H WH-3 / mirrors A2AAgentDef.) An op that can start a run also needs
// runs:create, as on POST /v1/_webhookdef.
func (s *Server) WebhookDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	if op, need := builtin.TriggerDefMissingScope(ctx, req.GetInputJson()); need != "" {
		return nil, status.Errorf(codes.PermissionDenied, "insufficient scope: WebhookDef op=%s requires %s", op, need)
	}
	return s.dispatchSubstrateRPC(ctx, "WebhookDef", req, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		res, err := s.connector.WebhookDef(ctx, in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// MemoryBackendDef serves the RFC I MR-3a MemoryBackendDef gRPC RPC —
// memory-backend substrate. Same shape as the other substrate RPCs.
// (RFC I MR-3a / mirrors WebhookDef.)
func (s *Server) MemoryBackendDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPC(ctx, "MemoryBackendDef", req, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		res, err := s.connector.MemoryBackendDef(ctx, in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// DocumentSourceDef serves the RFC CE DocumentSourceDef gRPC RPC —
// remote-document-source substrate. Same shape as the other substrate RPCs.
func (s *Server) DocumentSourceDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPC(ctx, "DocumentSourceDef", req, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		res, err := s.connector.DocumentSourceDef(ctx, in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// ClientDef serves the RFC FL ClientDef RPC — the apps that sign people in
// through this server's gates. The implementation takes the caller's
// authority from the principal on ctx alone, so nothing is stamped.
func (s *Server) ClientDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPCCtx(ctx, "ClientDef", req, func(ctx context.Context) context.Context { return ctx }, s.connector.ClientDef)
}

// OperatorTokenDef serves the RFC L OperatorTokenDef gRPC RPC — auth
// token minting/rotation/retirement. Same shape as the other substrate
// RPCs; operator-admin-only.
func (s *Server) OperatorTokenDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPC(ctx, "OperatorTokenDef", req, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		res, err := s.connector.OperatorTokenDef(ctx, in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// The access-control management RPCs (RFC EZ §3): op-dispatched JSON, like
// OperatorTokenDef, through the one implementation the HTTP routes call. The
// ctx is passed as the interceptor left it — the authenticated principal and
// the access-control mode — and stamps none of the operator-plane tool
// policies substrateGRPCCtx grants: the implementation authorizes from the
// principal alone, so there is nothing here a run could inherit.

// GroupDef serves the GroupDef RPC (mirrors /v1/_groups*).
func (s *Server) GroupDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPCCtx(ctx, "GroupDef", req, aclPlaneCtx, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return s.connector.GroupDef(ctx, in)
	})
}

// AclDef serves the AclDef RPC (mirrors /v1/_acldef and /v1/_acldef/names).
func (s *Server) AclDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPCCtx(ctx, "AclDef", req, aclPlaneCtx, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return s.connector.AclDef(ctx, in)
	})
}

// AclBinding serves the AclBinding RPC (mirrors /v1/_aclbinding*).
func (s *Server) AclBinding(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPCCtx(ctx, "AclBinding", req, aclPlaneCtx, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return s.connector.AclBinding(ctx, in)
	})
}

// Authz serves the Authz RPC (mirrors /v1/_authz/*).
func (s *Server) Authz(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPCCtx(ctx, "Authz", req, aclPlaneCtx, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return s.connector.Authz(ctx, in)
	})
}

// aclPlaneCtx leaves ctx as the interceptor built it.
func aclPlaneCtx(ctx context.Context) context.Context { return ctx }

// VolumeDef serves the RFC AH VolumeDef gRPC RPC — dynamic filesystem-volume
// substrate. Same shape as the other substrate RPCs; op-discriminated
// input_json (create / get / list / delete / purge) routes via the Connector
// to the in-process tool. TENANT-CONFINED (the scope gate maps it to
// ScopeTenant, not ScopeAdmin); tenant authority + opaque-404 are enforced in
// the tool.
func (s *Server) VolumeDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPC(ctx, "VolumeDef", req, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		res, err := s.connector.VolumeDef(ctx, in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// EgressRouteDef serves the RFC GW P4 EgressRouteDef gRPC RPC — the egress
// routes a tenant writes. Same shape as the other substrate RPCs;
// tenant-confined (ScopeTenant) with tenant authority enforced in the tool.
func (s *Server) EgressRouteDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPC(ctx, "EgressRouteDef", req, s.connector.EgressRouteDef)
}

// DesignSystemDef serves the RFC HM Amendment 4 §A4.9 DesignSystemDef gRPC
// RPC — a tenant's stored design systems. Same shape as the other substrate
// RPCs; tenant-confined (ScopeTenant) with tenant authority enforced in the
// tool.
func (s *Server) DesignSystemDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPC(ctx, "DesignSystemDef", req, s.connector.DesignSystemDef)
}

// FontDef serves the RFC HM Amendment 5 §A5.1 FontDef gRPC RPC — a tenant's
// own WOFF2 fonts. Same shape as the other substrate RPCs; tenant-confined
// (ScopeTenant) with tenant authority enforced in the tool. A face travels
// base64 in input_json, within the server's 4 MiB message bound.
func (s *Server) FontDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPC(ctx, "FontDef", req, s.connector.FontDef)
}

// OutboundWebhookDef serves the RFC HX P1 OutboundWebhookDef gRPC RPC: a
// tenant's outbound webhook definitions. Same shape as the other substrate
// RPCs; tenant-confined (ScopeTenant) with tenant authority enforced in the
// tool.
func (s *Server) OutboundWebhookDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPC(ctx, "OutboundWebhookDef", req, s.connector.OutboundWebhookDef)
}

// HookDef serves the HookDef gRPC RPC — reusable hook definitions. Same shape
// as the other substrate RPCs; tenant-confined like AgentDef.
func (s *Server) HookDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPC(ctx, "HookDef", req, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		res, err := s.connector.HookDef(ctx, in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// TeamDef serves the RFC AP TeamDef gRPC RPC — team-workflow substrate. Same
// shape as the other substrate RPCs; op-discriminated input_json (create / fork
// / get / list / retire / delete / promote / verify / render_diagram / run)
// routes via the Connector to the in-process tool. TENANT-CONFINED (the scope
// gate maps it to ScopeTenant, like AgentDef/SkillDef); the tool has no
// per-agent scope policy of its own (authoring is gated at the transport +
// tenant). `run` walks the team's graph, spawning each state's agent under the
// wired executor's admission — same connector path the HTTP POST /v1/_teamdef
// endpoint takes. It uses the USER-aware substrateGRPCUserCtx because the walk's
// run and its member runs are filed under RunIdentity.UserID: under the
// synthetic grpc-admin id the walk ran as nobody (see the HTTP handler).
//
// A member reaches this RPC on the member path whatever its token holds, as it
// reaches POST /v1/_teamdef: authoring a team is a member's to do. Starting,
// polling and cancelling a walk are run operations, so they also need the run
// scope, judged on the caller before the tool by the check the HTTP route and
// the MCP tool use (builtin.TeamDefMissingScope): nothing is admitted and no
// run row is opened on a refusal.
func (s *Server) TeamDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	if op, need := builtin.TeamDefMissingScope(ctx, req.GetInputJson()); need != "" {
		return nil, status.Errorf(codes.PermissionDenied, "insufficient scope: TeamDef op=%s requires %s", op, need)
	}
	return s.dispatchSubstrateRPCCtx(ctx, "TeamDef", req, substrateGRPCUserCtx, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		res, err := s.connector.TeamDef(ctx, in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// Path serves the RFC AL Path-VFS gRPC RPC. Op-discriminated input_json
// (resolve / get / ls / stat / mkdir / mv / rm) routes via the Connector to
// the in-process tool. TENANT-CONFINED (ScopeTenant): substrateGRPCCtx stamps
// the operator-trust identity + the caller's authoritative tenant; the tool
// resolves scope from that, never the wire.
func (s *Server) Path(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	// User-aware ctx: an off-run scope:"user" op keys on the principal's
	// Subject (= the run user_id), so it interoperates with the principal's
	// agent runs. See substrateGRPCUserCtx.
	if err := memberAgentScopeRefusal(ctx, req, "agent"); err != nil {
		return nil, err
	}
	return s.dispatchSubstrateRPCCtx(ctx, "Path", req, substrateGRPCDataCtx, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		res, err := s.connector.Path(ctx, in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// Document serves the RFC AK Document gRPC RPC. Same shape + tenant-confined
// posture as Path; requires SQL Memory enabled on the runtime.
func (s *Server) Document(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	if err := memberAgentScopeRefusal(ctx, req, "user"); err != nil {
		return nil, err
	}
	return s.dispatchSubstrateRPCCtx(ctx, "Document", req, substrateGRPCDataCtx, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		// An app surface like POST /v1/_document: color_scheme stays in the
		// default answer here (builtin.WithDocumentColorSchemes).
		res, err := s.connector.Document(builtin.WithDocumentColorSchemes(ctx), in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// Evaluation serves the Evaluation RPC: the Evaluation tool outside a run.
// Mirrors POST /v1/_evaluation. The grant is tools.OffRunEvaluationPolicy
// (stamped by substrateGRPCCtx); the user ctx carries the principal's own
// subject and isolated bit, which the tool reads to hold an isolated user to
// its own runs.
func (s *Server) Evaluation(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPCCtx(ctx, "Evaluation", req, substrateGRPCUserCtx, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return s.connector.Evaluation(ctx, in)
	})
}

// CredentialDef serves the RFC AR credential-store gRPC RPC (RFC CN P4). Mirrors
// POST /v1/_credentialdef: op-discriminated input_json (create/get/list/delete),
// tenant/user/agent scope resolved from the operator-trust ctx (substrateGRPCUserCtx
// keys a scope:"user" op on the principal's own Subject), never the wire; get/list
// are metadata-only. RFC CN: an ISOLATED substrate:user caller (admitted by the
// enforceScope self-service carve-out) is confined to scope=user on its own subject
// via the shared credential.ConstrainToUserScope — the same rule the HTTP + MCP
// surfaces apply. Members / tenant operators / admin are unconstrained.
func (s *Server) CredentialDef(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	p, ok := auth.PrincipalFromContext(ctx)
	isolated := auth.IsIsolated(p, ok)
	return s.dispatchSubstrateRPCCtx(ctx, "CredentialDef", req, substrateGRPCUserCtx, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		if isolated {
			out, refused := credential.ConstrainToUserScope(in)
			if refused {
				// is_error: a tool-level refusal (the SubstrateResponse convention),
				// mirroring the MCP tool-error + the HTTP 403 credential_scope_forbidden.
				return connector.ToolResult{
					Text:    `"an isolated user token may only manage scope=user credentials (its own); scope=tenant and scope=agent require substrate:tenant"`,
					IsError: true,
					// The caller's own grant is what is missing, and says nothing
					// about whether any row exists: permission, not an oracle.
					ErrorInfo: &tools.ErrorInfo{
						Category:    tools.CategoryPermission,
						Description: "Manage your own credentials with scope=user, or use a token with substrate:tenant.",
					},
				}, nil
			}
			in = out
		}
		res, err := s.connector.CredentialDef(ctx, in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// Crypto serves the Crypto gRPC RPC (RFC EP): the Crypto tool outside a run.
// Mirrors POST /v1/_crypto through the one connector seam (Connector.Crypto),
// which takes the keys from the principal on ctx: the tenant's, and the
// caller's own user keys, never an agent's and never from the wire. An admin
// may name another tenant with a top-level "tenant" in input_json; anyone else
// doing so gets a tool refusal (is_error). Each call takes one from the
// token's run rate; a spent rate comes back as ResourceExhausted with the
// limiter's RetryInfo (dispatchSubstrateRPCCtx maps runner.ErrRateLimited).
func (s *Server) Crypto(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPCCtx(ctx, "Crypto", req, substrateGRPCUserCtx, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		return s.connector.Crypto(ctx, in)
	})
}

// History serves the RFC BE History gRPC RPC — browse/search/annotate past
// chats (a chat = a session). Mirrors POST /v1/_history. Op-discriminated
// input_json (list / get / search / rename / annotate / pin / archive / recap
// / resume). USER-SCOPE-AWARE like Path/Document, so it uses substrateGRPCUserCtx
// (mirroring the HTTP handler's substrateAdminUserCtx): a scope:"user" op keys
// on the principal's Subject (= the run user_id), scope:"tenant" on the
// caller's authoritative tenant. TENANT-CONFINED (the scope gate maps it to
// ScopeTenant); the cross-tenant scope:"global" is admin-gated inside the tool
// via the HistoryPolicy substrateGRPCCtx grants (own scopes always, global only
// for an admin principal) — the owner is NEVER read from the wire.
func (s *Server) History(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPCCtx(ctx, "History", req, substrateGRPCUserCtx, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		res, err := s.connector.History(ctx, in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// Memory serves the Memory gRPC RPC (RFC CD Part D — Python/gRPC memory
// parity; the TS adapter reaches memory over HTTP). Op-discriminated input_json
// (get/set/delete/list/incr/merge/append_dedupe/bounded_list/search/restore + the
// memory-layer add/recall) routes via the Connector to the in-process Memory
// tool — the SAME connector.Memory path the MCP `memory` tool takes. USER-
// SCOPE-AWARE like Path/Document/History (substrateGRPCUserCtx): a scope:"user"
// op keys on the principal's own Subject, scope:"tenant" on its authoritative
// tenant, NEVER the wire. TENANT-CONFINED; the substrateGRPCCtx MemoryPolicy
// grant confines scopes and leaves SQL ops (no sql_scopes grant) to refuse.
func (s *Server) Memory(ctx context.Context, req *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
	if err := memberAgentScopeRefusal(ctx, req, ""); err != nil {
		return nil, err
	}
	return s.dispatchSubstrateRPCCtx(ctx, "Memory", req, substrateGRPCDataCtx, func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
		res, err := s.connector.Memory(ctx, in)
		if err != nil {
			return connector.ToolResult{}, err
		}
		return res, nil
	})
}

// dispatchSubstrateRPC is the shared body of the substrate-def handlers. The
// def-tools scope on tenant (not user), so they use the plain operator-trust
// substrateGRPCCtx.
func (s *Server) dispatchSubstrateRPC(
	ctx context.Context,
	toolName string,
	req *loomcyclepb.SubstrateRequest,
	callerFn func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error),
) (*loomcyclepb.SubstrateResponse, error) {
	return s.dispatchSubstrateRPCCtx(ctx, toolName, req, substrateGRPCCtx, callerFn)
}

// dispatchSubstrateRPCCtx is the generalized body: ctxFn builds the
// operator-trust ctx (substrateGRPCCtx for the tenant-scoped def-tools;
// substrateGRPCUserCtx for the user-scope-aware Path/Document tools).
func (s *Server) dispatchSubstrateRPCCtx(
	ctx context.Context,
	toolName string,
	req *loomcyclepb.SubstrateRequest,
	ctxFn func(context.Context) context.Context,
	callerFn func(ctx context.Context, in json.RawMessage) (connector.ToolResult, error),
) (*loomcyclepb.SubstrateResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unavailable, "connector not wired")
	}
	in := req.GetInputJson()
	if len(in) == 0 {
		return nil, status.Errorf(codes.InvalidArgument, "%s: empty input_json", toolName)
	}
	if !json.Valid(in) {
		return nil, status.Errorf(codes.InvalidArgument, "%s: input_json is not valid JSON", toolName)
	}
	// Stamp the operator-trust ctx so the in-process tool's
	// default-deny scope policy lets the call through. Without
	// this, every substrate call from gRPC returns is_error=true
	// with the "no scopes" refusal — invisible under mock-based
	// tests, broken in production.
	ctx = ctxFn(ctx)
	res, err := callerFn(ctx, json.RawMessage(in))
	if err != nil {
		if errors.Is(err, runner.ErrRateLimited) {
			// A refusal, not a fault: the token's rate is spent (Crypto takes one
			// per call). The code, reason and RetryInfo run admission gives, as
			// Decide does, so a caller waits the limiter's own delay instead of
			// reading it as a server error.
			return nil, mapRunnerErr(err)
		}
		return nil, status.Errorf(codes.Internal, "%s: %v", toolName, err)
	}
	if code, ok := tools.ACLRefusalCode(res.Text, res.ErrorInfo); res.IsError && ok && code == tools.CodeAuthoringRestricted {
		// Who may store code is the deployment's rule, not the tool's answer
		// (RFC JF 4.7): a status, with the code HTTP puts in its body.
		return nil, codeAuthoringStatus(res.ErrorInfo.Description)
	}
	resp := &loomcyclepb.SubstrateResponse{
		OutputJson: []byte(res.Text),
		IsError:    res.IsError,
	}
	// The failure's structure, which the connector result used to drop here.
	if res.IsError {
		resp.ErrorInfo = errorInfoToProto(offRunErrorInfo(res.ErrorInfo))
	}
	return resp, nil
}
