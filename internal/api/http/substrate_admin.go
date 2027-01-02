package http

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/api/memberpath"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// v0.8.22 substrate admin endpoints. Two handlers (AgentDef +
// SkillDef) accept the same op-discriminated JSON body the in-
// process tools accept, dispatch through the Connector with an
// operator-trust ctx, and return the tool's output as JSON.
//
// Same connector path as the MCP `agentdef` / `skilldef`
// meta-tools — different transport, identical semantics. This
// gives external HTTP callers (the TypeScript adapter, curl) a
// wire to drive substrate ops without an in-band agent run.
//
// Operator-trust posture: bearer-authed callers are the operator
// (same trust as the MCP launcher in `loomcycle mcp ...`). We
// synthesise a permissive policy with scope=[any] so the in-
// process tool's default-deny scope gate doesn't refuse the call.

const (
	// substrateAdminAgentID is the synthetic agent_id stamped on
	// the ctx for substrate admin dispatches. Distinct from the
	// MCP operator agent_id so audit queries can tell HTTP-admin
	// activity apart from MCP-direct activity.
	substrateAdminAgentID = "a_http-admin"
	// substrateAdminUserID is the corresponding user_id. Same
	// rationale as above.
	substrateAdminUserID = tools.OffRunOperatorHTTP
	// substrateAdminAgentName is the synthetic agent name.
	substrateAdminAgentName = tools.OffRunOperatorHTTP
)

// handleSubstrateAgentDef serves POST /v1/_agentdef.
func (s *Server) handleSubstrateAgentDef(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrate(w, r, "AgentDef", s.AgentDef)
}

// handleSubstrateSkillDef serves POST /v1/_skilldef.
func (s *Server) handleSubstrateSkillDef(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrate(w, r, "SkillDef", s.SkillDef)
}

// handleSubstrateTeamDef serves POST /v1/_teamdef.
// RFC AP Phase 2 team-workflow substrate. Bearer-authed; tenant-confined
// (ScopeTenant in the route table) — same dispatch shape as the
// AgentDef + SkillDef admin endpoints, but with the USER-aware ctx
// (substrateAdminUserCtx): op=run files the walk's run — and every member run
// it spawns — under RunIdentity.UserID, so under the synthetic http-admin id a
// walk ran as a user nobody is. Its run-state events went to http-admin's bus
// (the caller's own stream saw nothing), and its members read and wrote
// http-admin's user-scope memory and documents and spent its budget. The def
// ops key on tenant + the synthetic agent id, which this ctx leaves unchanged.
//
// The route admits a tenant member whatever scopes its token holds, because
// authoring a team is a member's to do. Starting, reading and stopping a walk
// are run operations, so those ops additionally need the scope the run routes
// need — or a token granted only runs:read could start a team's agents here
// while POST /v1/runs refuses it. Judged on the request's principal, before
// the tool: nothing is admitted and no run row is opened on a refusal.
func (s *Server) handleSubstrateTeamDef(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrateCtxGuarded(w, r, "TeamDef", s.TeamDef, substrateAdminUserCtx, opScopeGuard("TeamDef", builtin.TeamDefMissingScope))
}

// opScopeGuard is the guard of a definition route some of whose ops need a
// scope beyond what admitted the caller: missing names the op and the scope
// the request's principal lacks for it.
func opScopeGuard(toolName string, missing func(context.Context, json.RawMessage) (op, scope string)) func(context.Context, []byte) ([]byte, *guardError) {
	return func(ctx context.Context, body []byte) ([]byte, *guardError) {
		op, need := missing(ctx, body)
		if need == "" {
			return body, nil
		}
		return nil, &guardError{
			msg:   "insufficient scope: " + toolName + " op=" + op + " requires " + need,
			scope: need,
		}
	}
}

// handleSubstrateHookDef serves POST /v1/_hookdef — reusable hook definitions.
// Bearer-authed; tenant-confined at the route like AgentDef.
func (s *Server) handleSubstrateHookDef(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrate(w, r, "HookDef", s.HookDef)
}

// handleSubstrateMCPServerDef serves POST /v1/_mcpserverdef.
// v0.9.x dynamic MCP server registration. Bearer-authed; same
// dispatch shape as the AgentDef + SkillDef admin endpoints.
func (s *Server) handleSubstrateMCPServerDef(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrate(w, r, "MCPServerDef", s.MCPServerDef)
}

// handleSubstrateScheduleDef serves POST /v1/_scheduledef.
// v1.x scheduled-runs substrate. Bearer-authed; same dispatch
// shape as the AgentDef + SkillDef + MCPServerDef endpoints. An op that can
// start a run also needs runs:create (builtin.TriggerDefMissingScope).
func (s *Server) handleSubstrateScheduleDef(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrateCtxGuarded(w, r, "ScheduleDef", s.ScheduleDef, substrateAdminCtx, opScopeGuard("ScheduleDef", builtin.TriggerDefMissingScope))
}

// handleSubstrateA2AServerCardDef serves POST /v1/_a2aservercarddef.
// v1.x RFC G A2A-server-card substrate. Bearer-authed; same dispatch
// shape as the other substrate endpoints.
func (s *Server) handleSubstrateA2AServerCardDef(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrate(w, r, "A2AServerCardDef", s.A2AServerCardDef)
}

// handleSubstrateA2AAgentDef serves POST /v1/_a2aagentdef.
// v1.x RFC G A2A-agent substrate. Bearer-authed; same dispatch shape
// as the other substrate endpoints.
func (s *Server) handleSubstrateA2AAgentDef(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrate(w, r, "A2AAgentDef", s.A2AAgentDef)
}

// handleSubstrateWebhookDef serves POST /v1/_webhookdef.
// v1.x RFC H Input Webhooks substrate. Bearer-authed; same dispatch
// shape as the other substrate endpoints. An op that can start a run also
// needs runs:create, as on /v1/_scheduledef.
func (s *Server) handleSubstrateWebhookDef(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrateCtxGuarded(w, r, "WebhookDef", s.WebhookDef, substrateAdminCtx, opScopeGuard("WebhookDef", builtin.TriggerDefMissingScope))
}

// handleSubstrateMemoryBackendDef serves POST /v1/_memorybackenddef.
// RFC I MR-3a MemoryBackendDef substrate. Bearer-authed; same dispatch
// shape as the other substrate endpoints.
func (s *Server) handleSubstrateMemoryBackendDef(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrate(w, r, "MemoryBackendDef", s.MemoryBackendDef)
}

// handleSubstrateDocumentSourceDef serves POST /v1/_documentsourcedef.
// RFC CE DocumentSourceDef substrate. Bearer-authed; same dispatch shape as
// the other substrate endpoints.
func (s *Server) handleSubstrateDocumentSourceDef(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrate(w, r, "DocumentSourceDef", s.DocumentSourceDef)
}

// handleSubstrateVolumeDef serves POST /v1/_volumedef.
// RFC AH Phase 2a dynamic-volume substrate. Bearer-authed; same dispatch
// shape as the other substrate endpoints. The capability gate is the
// agent's volume_def_scopes — substrateAdminCtx grants ["any"] so the
// HTTP-admin caller (operator trust) isn't default-denied.
func (s *Server) handleSubstrateVolumeDef(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrate(w, r, "VolumeDef", s.VolumeDef)
}

// handleSubstrateEgressRouteDef serves POST /v1/_egressroutedef (RFC GW P4):
// a tenant operator's egress routes. Same dispatch shape as the other
// substrate endpoints; the tool takes the tenant from the operator-trust ctx.
func (s *Server) handleSubstrateEgressRouteDef(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrate(w, r, "EgressRouteDef", s.EgressRouteDef)
}

// handleSubstrateDesignSystemDef serves POST /v1/_designsystemdef (RFC HM
// Amendment 4 §A4.9): a tenant's stored design systems. Same dispatch shape
// as the other substrate endpoints; the tool takes the tenant from ctx.
func (s *Server) handleSubstrateDesignSystemDef(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrate(w, r, "DesignSystemDef", s.DesignSystemDef)
}

// handleSubstrateFontDef serves POST /v1/_fontdef (RFC HM Amendment 5 §A5.1):
// a tenant's own WOFF2 fonts. Same dispatch shape (and body cap) as the other
// substrate endpoints; faces travel base64 in the JSON body.
func (s *Server) handleSubstrateFontDef(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrate(w, r, "FontDef", s.FontDef)
}

// handleSubstrateOutboundWebhookDef serves POST /v1/_outboundwebhookdef (RFC
// HX P1): a tenant's outbound webhook definitions. Same dispatch shape as the
// other substrate endpoints; the tool takes the tenant from the
// operator-trust ctx.
func (s *Server) handleSubstrateOutboundWebhookDef(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrate(w, r, "OutboundWebhookDef", s.OutboundWebhookDef)
}

// handleSubstratePath serves POST /v1/_path.
// RFC AL Path VFS. Bearer-authed; no per-tool scope policy (gated by
// tools; substrateAdminUserCtx grants the ["*"] tool ceiling). Uses
// the USER-aware ctx so an off-run user-scoped op operates on the SAME
// user-scope tree an agent run for this principal uses (see
// substrateAdminUserCtx).
func (s *Server) handleSubstratePath(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrateCtxGuarded(w, r, "Path", s.Path, s.substrateBrowseCtxFn(r), s.browseGuard(r, "agent", builtin.PathCallReadsOnly))
}

// handleSubstrateDocument serves POST /v1/_document.
// RFC AK chunked-graph documents. Bearer-authed; requires SQL Memory. Uses the
// USER-aware ctx so off-run user-scoped documents interoperate with the
// principal's agent runs (see substrateAdminUserCtx).
//
// The Web UI explorer and universe render each document's color_scheme from
// this route without asking for it, so it stays in the default answer here (an
// in-run or MCP call leaves it out; see builtin.WithDocumentColorSchemes).
func (s *Server) handleSubstrateDocument(w http.ResponseWriter, r *http.Request) {
	browse := s.substrateBrowseCtxFn(r)
	ctxFn := func(ctx context.Context) context.Context {
		return builtin.WithDocumentColorSchemes(browse(ctx))
	}
	s.dispatchSubstrateCtxGuarded(w, r, "Document", s.Document, ctxFn, s.browseGuard(r, "user", builtin.DocumentCallReadsOnly))
}

// handleSubstrateDocumentAsset serves GET /v1/_document/asset/{chunk_id} — the
// raw bytes of an image chunk's stored asset (RFC BO). The existing /v1/_document
// is a POST JSON passthrough, unsuitable for binary, so this is a dedicated GET.
// SECURITY: bearer-authed (same middleware + scope gate as /v1/_document); the
// scope/tenant/subject are resolved from the principal (substrateBrowseCtxFn),
// NEVER the wire — a caller can only read an asset in a scope it may see, and any
// miss (no asset / wrong scope / read fault) returns an OPAQUE 404 so chunk ids
// can't be probed across scopes. Content-Type is the STORED whitelisted media
// type (never sniffed) + nosniff, so a stored value can't be coerced into HTML.
func (s *Server) handleSubstrateDocumentAsset(w http.ResponseWriter, r *http.Request) {
	chunkID := strings.TrimSpace(r.PathValue("chunk_id"))
	if chunkID == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "missing chunk id")
		return
	}
	if s.store == nil || s.sqlMem == nil {
		http.NotFound(w, r) // no doc store configured → nothing to serve (opaque)
		return
	}
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	q := r.URL.Query()
	b, ok := s.browseSubjectFor(r.Context(), "document", q.Get("scope_id"), q.Get("tenant"), false, cmp.Or(scope, "user"))
	if !ok {
		http.NotFound(w, r) // the same opaque answer as a missing asset
		return
	}
	ctx := b.apply(r.Context())
	doc := &builtin.Document{Store: s.store, SqlMem: s.sqlMem}
	mediaType, data, ok, err := doc.ReadImageAsset(ctx, scope, chunkID)
	if err != nil || !ok || !builtin.ValidImageMediaType(mediaType) {
		http.NotFound(w, r) // opaque — never distinguish missing/forbidden/error
		return
	}
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// An SVG opened on its own is a document of this origin; it is stored
	// rebuilt, and this keeps any that was not from running or loading.
	w.Header().Set("Content-Security-Policy", fluidPicturePolicy)
	w.Header().Set("Content-Disposition", "inline")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.WriteHeader(http.StatusOK)
	// #nosec G705 -- the stored media type must pass ValidImageMediaType (png/jpeg/gif/webp/svg) and is sent with nosniff under a sandbox policy, so the bytes are never read as HTML and run nothing
	_, _ = w.Write(data)
}

// handleSubstrateHistory serves POST /v1/_history.
// RFC BE History tool (browse/search/annotate past chats). Bearer-authed;
// tenant-confined (ScopeTenant in the route table; admin satisfies).
// Uses the USER-aware ctx (substrateAdminUserCtx) so a scope:"user" op keys on
// the principal's OWN subject — the same user-scope id an agent run for this
// principal uses — and a scope:"tenant" op stamps the principal's authoritative
// tenant. The owner is resolved from the operator-trust ctx, NEVER the wire; the
// admin-gated history policy (see substrateAdminCtx) refuses scope:"global" for a
// non-admin tenant operator even though the route gate admits the request.
func (s *Server) handleSubstrateHistory(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrateCtx(w, r, "History", s.History, substrateAdminUserCtx)
}

// handleSubstrateEvaluation serves POST /v1/_evaluation: the Evaluation tool
// (submit / get / list_for_run / list_for_def / aggregate) outside a run.
//
// What the caller may do is tools.OffRunEvaluationPolicy, stamped by
// substrateAdminCtx — the same grant gRPC and MCP use. The tool confines every
// op to the caller's tenant, and an isolated user further to its own runs; for
// that the ctx carries the principal's own subject and its isolated bit, which
// substrateAdminUserCtx alone does not stamp.
func (s *Server) handleSubstrateEvaluation(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrateCtx(w, r, "Evaluation", s.Evaluation, substrateEvaluationCtx)
}

// substrateEvaluationCtx is substrateAdminUserCtx plus the isolated bit, which
// the Evaluation tool reads to hold an isolated user to its own runs.
func substrateEvaluationCtx(ctx context.Context) context.Context {
	base := substrateAdminUserCtx(ctx)
	p, ok := auth.PrincipalFromContext(ctx)
	if !auth.IsIsolated(p, ok) {
		return base
	}
	id := tools.RunIdentity(base)
	id.Isolated = true
	return tools.WithRunIdentity(base, id)
}

// handleSubstrateCredentialDef serves POST /v1/_credentialdef.
// RFC AR secure per-tenant credential store. Bearer-authed; tenant-confined
// (ScopeTenant in the route table). Uses the USER-aware ctx
// (substrateAdminUserCtx) so a scope:"user" op keys on the principal's OWN
// subject — the same user-scope id an agent run for this principal uses
// (auth.applyPrincipal derives user_id from principal.Subject) — and a
// scope:"tenant" op stamps the principal's authoritative tenant. Identity comes
// from the operator-trust ctx, NEVER the wire (the tool reads RunIdentity, not
// the request body). It uses substrateAdminUserCtx (not substrateBrowseCtxFn) on
// purpose: credentials are confined to the caller's OWN subject — there is no
// cross-subject ?scope_id= browse for secrets. SECURITY: the create op carries a
// plaintext `value`; this handler adds NO logging of the body or value (the tool
// masks the value from the transcript and never echoes it in get/list output).
func (s *Server) handleSubstrateCredentialDef(w http.ResponseWriter, r *http.Request) {
	// RFC CN — user credential self-service. An ISOLATED substrate:user caller
	// (admitted by credentialSelfServiceAccessible) may only manage scope=user
	// credentials keyed on its OWN subject: its omitted scope defaults to user and
	// an explicit scope=tenant/agent is refused. Members / tenant operators / admin
	// are unconstrained (their tenant-plane authority is unchanged). The scope_id is
	// still derived from identity by the tool's resolveScope — this guard only bounds
	// which scopes an isolated caller may REQUEST.
	p, ok := auth.PrincipalFromContext(r.Context())
	isolated := auth.IsIsolated(p, ok)
	guard := func(_ context.Context, body []byte) ([]byte, *guardError) {
		if !isolated {
			return body, nil
		}
		return constrainToUserScope(body)
	}
	s.dispatchSubstrateCtxGuarded(w, r, "CredentialDef", s.CredentialDef, substrateAdminUserCtx, guard)
}

// guardError is a pre-dispatch refusal produced by a dispatchSubstrateCtxGuarded
// guard — an authorization decision taken once the validated body is in hand,
// written as a canonical JSON error at the guard's chosen status.
type guardError struct {
	status int
	code   string
	msg    string
	// scope, when set, is the scope the caller lacks, and the refusal is the
	// route gate's own: a 403 insufficient_scope naming it (status and code
	// are not read).
	scope string
}

// constrainToUserScope enforces the RFC CN isolated-user rule on a CredentialDef
// input via the transport-neutral credential.ConstrainToUserScope (shared with the
// MCP dispatch so the rule cannot drift): the effective scope must be user, an
// omitted scope defaults to user, and scope=tenant/agent is refused 403.
func constrainToUserScope(body []byte) ([]byte, *guardError) {
	out, refused := credential.ConstrainToUserScope(body)
	if refused {
		return nil, &guardError{
			status: http.StatusForbidden,
			code:   "credential_scope_forbidden",
			msg:    "an isolated user token may only manage scope=user credentials (its own); scope=tenant and scope=agent require substrate:tenant",
		}
	}
	return out, nil
}

// dispatchSubstrate is the shared body of the substrate-def handlers.
// connectorFn is the Connector method (already a method value bound to the
// Server). toolName is the label used in error envelopes. The def-tools scope
// on tenant (not user), so they use the plain operator-trust substrateAdminCtx.
func (s *Server) dispatchSubstrate(
	w http.ResponseWriter, r *http.Request, toolName string,
	connectorFn func(ctx context.Context, input json.RawMessage) (connector.ToolResult, error),
) {
	s.dispatchSubstrateCtx(w, r, toolName, connectorFn, substrateAdminCtx)
}

// dispatchSubstrateCtx is the generalized body: ctxFn builds the operator-trust
// ctx (substrateAdminCtx for the tenant-scoped def-tools; substrateAdminUserCtx
// for the user-scope-aware Path/Document tools).
func (s *Server) dispatchSubstrateCtx(
	w http.ResponseWriter, r *http.Request, toolName string,
	connectorFn func(ctx context.Context, input json.RawMessage) (connector.ToolResult, error),
	ctxFn func(context.Context) context.Context,
) {
	s.dispatchSubstrateCtxGuarded(w, r, toolName, connectorFn, ctxFn, nil)
}

// isClipAsset reports whether body is a Document set_asset of a video or a
// sound, the one call that may be larger than maxDocumentBytes.
func isClipAsset(body []byte) bool {
	var in struct {
		Op        string `json:"op"`
		MediaType string `json:"media_type"`
	}
	return json.Unmarshal(body, &in) == nil && in.Op == "set_asset" &&
		(strings.HasPrefix(in.MediaType, "video/") || strings.HasPrefix(in.MediaType, "audio/"))
}

// dispatchSubstrateCtxGuarded is dispatchSubstrateCtx with an optional guard that
// runs after the body is read + JSON-validated and after ctxFn builds the
// operator-trust ctx, but BEFORE the tool. A guard makes a body-aware
// authorization decision (RFC CN: confine an isolated user to scope=user): it may
// return a rewritten body to forward, or a *guardError to refuse with a canonical
// JSON error. A nil guard is the plain dispatch.
func (s *Server) dispatchSubstrateCtxGuarded(
	w http.ResponseWriter, r *http.Request, toolName string,
	connectorFn func(ctx context.Context, input json.RawMessage) (connector.ToolResult, error),
	ctxFn func(context.Context) context.Context,
	guard func(context.Context, []byte) ([]byte, *guardError),
) {
	// Operator-authed substrate ops; the cap (default 8 MiB, RFC BO) admits a
	// set_asset base64 image payload + a large import_md document — the historical
	// 1 MiB forced large docs to be split.
	limit := int64(maxDocumentBytes)
	if toolName == "Document" {
		limit = maxClipAssetBody
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err == nil && len(body) > maxDocumentBytes && !isClipAsset(body) {
		err = &http.MaxBytesError{Limit: maxDocumentBytes}
	}
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "read body: "+err.Error())
		return
	}
	if len(body) == 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "empty body — expected substrate tool input JSON")
		return
	}
	// Validate the body is JSON before we forward it. Catches the
	// "operator sent XML" class of errors here rather than letting
	// the in-process tool barf with a confusing message.
	if !json.Valid(body) {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "body is not valid JSON")
		return
	}

	ctx := ctxFn(r.Context())
	if guard != nil {
		newBody, gerr := guard(ctx, body)
		if gerr != nil {
			if gerr.scope != "" {
				writeScopeError(w, gerr.scope, gerr.msg)
				return
			}
			writeJSONError(w, gerr.status, gerr.code, gerr.msg)
			return
		}
		body = newBody
	}
	result, err := connectorFn(ctx, body)
	if err != nil {
		if errors.Is(err, runner.ErrRateLimited) {
			writeRateLimited(w, err)
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	// A definition op the caller's ACL refused (RFC EZ §1.2) is answered
	// as the route gate answers one: 403 acl_denied, or 503 acl_unavailable,
	// the body verbatim — not a tool failure.
	if code, ok := tools.ACLRefusalCode(result.Text, result.ErrorInfo); result.IsError && ok {
		status := http.StatusForbidden
		if code == "acl_unavailable" {
			status = http.StatusServiceUnavailable
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(result.Text))
		return
	}

	// A destructive change to the tenant ontology without a current plan's
	// fingerprint (RFC GQ P2.4) is a conflict with the ontology's state: 409, with
	// the refusal's code and the current fingerprint as fields of the body.
	if code, ok := builtin.OntologyPlanRefusalCode(result.Text, result.ErrorInfo); result.IsError && ok {
		env := map[string]any{}
		_ = json.Unmarshal([]byte(result.Text), &env)
		env["code"], env["tool"] = code, toolName
		addErrorInfo(env, result.Text, result.ErrorInfo)
		writeJSON(w, http.StatusConflict, env)
		return
	}

	// A start its walk group refused (RFC JR): the group's state, not a tool
	// failure. 429 for no room now, as a refused run start is.
	if code := builtin.WalkRefusalCode(result.Text); result.IsError && code != "" {
		env := map[string]any{}
		_ = json.Unmarshal([]byte(result.Text), &env)
		env["tool"] = toolName
		addErrorInfo(env, result.Text, result.ErrorInfo)
		status := http.StatusTooManyRequests
		if code == builtin.WalkGroupNotFoundCode {
			status = http.StatusConflict
		}
		writeJSON(w, status, env)
		return
	}

	// A change refused because its audit record could not be written is
	// the store being unavailable, not the caller's mistake. The tool's own
	// text goes out: only it knows what was done all the same (a revoked grant).
	if text, ok := strings.CutPrefix(result.Text, tools.AuditUnavailablePrefix); result.IsError && ok {
		writeJSONError(w, http.StatusServiceUnavailable, "audit_unavailable", strings.TrimSpace(text)+"; retry, or check the audit store")
		return
	}

	// Mirror the in-process tool's IsError convention onto HTTP.
	// The tool's Text payload is JSON when it succeeded, plain
	// error text when it failed. We pass through verbatim — the
	// caller parses based on the status code.
	if result.IsError {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		// Wrap the error text in a canonical envelope so the
		// caller can branch on `error` without parsing the
		// human-readable message.
		env := map[string]any{
			"code":  "tool_refused",
			"error": result.Text,
			"tool":  toolName,
		}
		addErrorInfo(env, result.Text, result.ErrorInfo)
		_ = json.NewEncoder(w).Encode(env)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	// result.Text is the tool's JSON output (e.g. the row body
	// from a create/fork, or the error envelope from a refused
	// scope check). Pass through verbatim.
	_, _ = w.Write([]byte(result.Text))
}

// addErrorInfo adds a failed tool result's structure to an error body, under
// the same keys MCP puts in structuredContent, so every surface says one thing
// about it. Each key only when there is something true to say.
func addErrorInfo(env map[string]any, text string, info *tools.ErrorInfo) {
	if info == nil {
		return
	}
	if info.Category != "" {
		env["errorCategory"] = string(info.Category)
		env["isRetryable"] = info.Retryable
		if d := info.RetryAfter; info.Retryable && d != nil && *d > 0 {
			env["retryAfterSeconds"] = int((*d + time.Second - 1) / time.Second)
		}
	}
	if info.Description != "" && info.Description != text {
		env["description"] = info.Description
	}
	if info.CallFormat != nil {
		env["correctCallFormat"] = tools.OffRunCallFormat(info.CallFormat)
	}
}

// substrateAdminCtx stamps the operator-trust ctx for HTTP
// substrate admin dispatches. Mirror of the MCP operatorCtx —
// same six policy grants, distinct synthetic identifiers so
// audit logs distinguish HTTP-admin from MCP-direct.
//
// Why all six policies even though the only handlers today are
// AgentDef + SkillDef: dispatchSubstrate is already generalized
// (it accepts any connectorFn). A future endpoint like
// POST /v1/_memory or POST /v1/_evaluation reusing this helper
// would silently default-deny without these grants. Keep them
// symmetric with operatorCtx so the helper stays safe to extend.
func substrateAdminCtx(ctx context.Context) context.Context {
	// RFC N tenant invariant: the tenant comes from the authoritative
	// principal the auth middleware stamped on ctx, NEVER the wire. The
	// def-tools read tools.RunIdentity(ctx).TenantID to stamp the row's
	// tenant_id; without carrying it here every admin-registered def
	// lands in the shared "" tenant regardless of the caller. "" with no
	// principal (open mode) or for a declared admin principal without a tenant;
	// the legacy LOOMCYCLE_AUTH_TOKEN is tenant config.LegacyTenant.
	principal, hasPrincipal := auth.PrincipalFromContext(ctx)
	if !hasPrincipal {
		// Open mode: the auth middleware stamps no principal only when no
		// bearer is configured at all, so whoever is calling is the operator.
		ctx = tools.WithUnauthenticatedOperator(ctx)
	}
	// RFC FY Part B: who is calling, stamped here at the single root of every
	// substrate admin dispatch so no route can forget it. The grants below are the
	// same for every principal; the tier is what tells the operator from a member
	// RFC CB admitted to these routes. A ctx value rather than the synthetic agent
	// id below, because that id is caller-supplied on POST /v1/runs.
	ctx = tools.WithCallerTier(ctx, tools.TierForPrincipal(principal, hasPrincipal, principal.TenantID))
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{
		UserID:   substrateAdminUserID,
		AgentID:  substrateAdminAgentID,
		TenantID: principal.TenantID,
	})
	ctx = tools.WithAgentName(ctx, substrateAdminAgentName)
	// ScheduleDef: same operator-trust posture; "any" scope lets the
	// HTTP-admin call create/fork/retire any schedule name regardless
	// of the orchestrator-agent naming used by in-loop callers.
	ctx = tools.WithScheduleDefPolicy(ctx, tools.ScheduleDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: substrateAdminAgentName,
	})
	// A2AServerCardDef + A2AAgentDef: same operator-trust posture; "any"
	// scope lets the HTTP-admin call create/fork/retire any def name.
	ctx = tools.WithA2AServerCardDefPolicy(ctx, tools.A2AServerCardDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: substrateAdminAgentName,
	})
	ctx = tools.WithA2AAgentDefPolicy(ctx, tools.A2AAgentDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: substrateAdminAgentName,
	})
	// WebhookDef: same operator-trust posture; "any" scope lets the
	// HTTP-admin call create/fork/retire any webhook name (RFC H WH-2).
	ctx = tools.WithWebhookDefPolicy(ctx, tools.WebhookDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: substrateAdminAgentName,
	})
	// MemoryBackendDef: same operator-trust posture; "any" scope lets the
	// HTTP-admin call create/fork/retire any backend name (RFC I MR-3a).
	ctx = tools.WithMemoryBackendDefPolicy(ctx, tools.MemoryBackendDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: substrateAdminAgentName,
	})
	// DocumentSourceDef: same operator-trust posture; "any" scope lets the
	// HTTP-admin call create/fork/retire any document-source name (RFC CE).
	ctx = tools.WithDocumentSourceDefPolicy(ctx, tools.DocumentSourceDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: substrateAdminAgentName,
	})
	// History tool (RFC BE / RFC BY): scope by principal authority.
	//   - a delegated USER (a member — neither tenant operator nor admin) sees
	//     ONLY its own chats: [self, user]. This is the cap that makes
	//     /v1/_history safe to open to the RFC BY member-read gate — the owner
	//     subject/tenant is stamped from the principal (never the wire), so
	//     [self, user] is exactly the caller's own history.
	//   - a tenant operator adds `tenant` (its own tenant's chats).
	//   - admin adds cross-tenant `global` (mirrors the in-loop
	//     historyGlobalAllowed gate). Legacy holds ScopeAdmin, so it lands here.
	histScopes := []string{"self", "user"}
	switch {
	case auth.HasScope(principal.Scopes, auth.ScopeAdmin):
		histScopes = []string{"self", "user", "tenant", "global"}
	case auth.HasScope(principal.Scopes, auth.ScopeTenant):
		histScopes = []string{"self", "user", "tenant"}
	}
	ctx = tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) {
		// tools-ceiling wildcard: substrate admin = operator trust. Without
		// this, AgentDef.create / SkillDef.create with a non-empty
		// tools overlay refuse with "caller's effective
		// tools not on ctx (runtime misconfiguration)" because
		// the create-time ceiling check (assertToolsSubset against
		// callerTools) treats a nil callerTools as "unknown ceiling →
		// refuse". For operator-trust paths the operator is the security
		// boundary (bearer-authed /v1/_*), so attach a wildcard ceiling
		// the subset check recognises. Regular per-run contexts continue
		// to set RunPolicy.Tools to the agent's actual tools list,
		// so the capability-escalation guard for in-loop AgentDef calls
		// is unchanged.
		p.Tools = []string{"*"}
		// Memory: full scope access. QuotaBytes=0 falls back to the
		// global default (LOOMCYCLE_MEMORY_MAX_SCOPE_BYTES).
		// RFC BL P2: the operator substrate-admin plane also gets the consolidation
		// grant (own-scope, tenant-confined), consistent with the open scope here.
		// It does NOT get the origin=consolidator provenance stamp — that requires an
		// actual run and this plane has no run id (see builtin.provenanceForSet).
		// `tenant` joins the list to match the MCP operator plane, which got it when
		// tenant scope shipped while this plane was missed. Not a widening: `global` is
		// already here and is strictly broader, and the tenant itself comes from the
		// principal (dispatchSubstrate's RunIdentity), never the wire. Without it the
		// Web UI could SEE a tenant document in the Path tree and not open it — which is
		// how the omission surfaced.
		p.Memory = tools.MemoryPolicyValue{
			AllowedScopes: []string{"agent", "user", "tenant", "global"},
			Consolidation: true,
		}
		// SQL Memory: same omission, one layer down. A tenant Document needs BOTH grants
		// (structure in SQL Memory, chunk bodies in Memory), so stamping only the memory
		// half above would still refuse. `global` is deliberately absent — SQL Memory has
		// no global tier, and listing a scope the engine cannot create would turn a clear
		// refusal into a confusing provisioning error.
		p.SqlMem = tools.SqlMemPolicyValue{
			AllowedScopes: []string{"agent", "user", "tenant"},
		}
		// Channel: unrestricted, said with the discriminator rather than a "*" in
		// the allowlist. The matcher supports an exact name and a trailing "/*"
		// prefix only, so the old []string{"*"} matched NO channel and this plane
		// silently held no channel authority at all.
		p.Channel = tools.ChannelPolicyValue{
			AllPublish:   true,
			AllSubscribe: true,
		}
		// AgentDef + SkillDef: "any" scope (operator-blessed admin).
		p.AgentDef = tools.AgentDefPolicyValue{
			Scopes:   []string{"any"},
			SelfName: substrateAdminAgentName,
		}
		p.Skill = tools.SkillPolicyValue{Granted: true} // RFC BA: nil patterns = allow all skills
		// VolumeDef (RFC AH Phase 2a): "any" scope so the HTTP-admin caller can
		// create/delete/purge any dynamic volume name (operator trust).
		p.VolumeDef = tools.VolumeDefPolicyValue{
			Scopes: []string{"any"},
		}
		// Evaluation: the grant every off-run transport shares. It used to be every
		// op for every principal here, which an isolated user would have reached the
		// moment a route dispatched to the tool.
		p.Evaluation = tools.OffRunEvaluationPolicy(principal, hasPrincipal)
		p.History = tools.HistoryPolicyValue{Scopes: histScopes}
	})
	// OperatorTokenDef: decided by who is calling (RFC L) — everything for an
	// admin or open mode, a tenant operator's own scrape tokens, nothing for
	// anyone else this shared substrate ctx serves.
	ctx = tools.WithOperatorTokenDefPolicy(ctx, tools.OperatorTokenDefPolicyFor(principal, hasPrincipal))
	return ctx
}

// substrateAdminUserCtx is substrateAdminCtx with the user_id resolved to the
// authenticated principal's Subject (not the synthetic http-admin id). It's
// used by the scope-aware Path + Document endpoints so an off-run
// `scope:"user"` op operates on the SAME user-scope tree/documents an agent run
// for this principal uses — runs derive their user_id from principal.Subject
// (auth.applyPrincipal), so without this, externally-created user-scope data
// would be invisible to the user's agents (and differ between the HTTP/gRPC
// clients). Tenant + the synthetic agent identity are unchanged (agent-scope
// stays operator-private out-of-band). Open mode / no principal / empty subject
// → falls back to the synthetic id (single-user behaviour preserved).
func substrateAdminUserCtx(ctx context.Context) context.Context {
	base := substrateAdminCtx(ctx)
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || principal.Subject == "" {
		return base
	}
	return tools.WithRunIdentity(base, tools.RunIdentityValue{
		UserID:   principal.Subject,
		AgentID:  substrateAdminAgentID,
		TenantID: principal.TenantID,
	})
}

// substrateBrowseCtxFn returns the scope ctx builder for the off-run Path +
// Document BROWSE endpoints (RFC AS): substrateAdminUserCtx with the subject
// (?scope_id=) and tenant (?tenant=) the request names, resolved by
// browseSubjectFor (RFC FY Part A) — an operator may name any subject of its
// tenant (an admin any tenant too); a member only what its rules let it
// browse. scope_id overrides BOTH the user-scope id (RunIdentity.UserID) and
// the agent-scope id (agent name), each only where the caller may browse it,
// so it selects the right tree whichever `scope` the request asks for. With
// neither param set the behaviour is byte-identical to substrateAdminUserCtx.
//
// The scope a body-carrying request touches is not known here, so a refusal
// cannot be written here either: a request the caller may not make gets its
// own ctx, and the route's browseGuard refuses it before the tool runs.
func (s *Server) substrateBrowseCtxFn(r *http.Request) func(context.Context) context.Context {
	reqScopeID := r.URL.Query().Get("scope_id")
	reqTenant := r.URL.Query().Get("tenant")
	return func(ctx context.Context) context.Context {
		b, ok := s.browseSubjectFor(ctx, "document", reqScopeID, reqTenant, false)
		if !ok {
			p, has := auth.PrincipalFromContext(ctx)
			b = browseSubject{own: true, isolated: auth.IsIsolated(p, has), memberPlane: true}
		}
		return b.apply(ctx)
	}
}

// browseGuard refuses, before the tool runs, a Path or Document request whose
// ?scope_id= names a subject the caller may not browse on a scope its body
// touches — `scope` (defaultScope when absent) and copy/move's `to_scope` — or
// that a member sends to change another subject's scope: readsOnly is the
// tool's own read-only classification of the call.
func (s *Server) browseGuard(r *http.Request, defaultScope string, readsOnly func(json.RawMessage) bool) func(context.Context, []byte) ([]byte, *guardError) {
	reqScopeID := r.URL.Query().Get("scope_id")
	reqTenant := r.URL.Query().Get("tenant")
	return func(_ context.Context, body []byte) ([]byte, *guardError) {
		var in struct {
			Scope   string `json:"scope"`
			ToScope string `json:"to_scope"`
		}
		// The body was validated as JSON; a shape this cannot read leaves the
		// default scope, and the ctx still holds only what the caller may browse.
		_ = json.Unmarshal(body, &in)
		// A member has no off-run agent tree, so Path's agent default would
		// only ever answer it not-found: say what to pass instead.
		if p, ok := auth.PrincipalFromContext(r.Context()); in.Scope == "" && defaultScope == "agent" && !memberpath.OperatorPlane(p, ok) {
			return nil, &guardError{status: http.StatusBadRequest, code: "scope_required",
				msg: "pass scope user (your own tree) or tenant; scope agent needs scope_id naming an agent you may run"}
		}
		scopes := []string{in.Scope}
		if in.Scope == "" {
			scopes[0] = defaultScope
		}
		if in.ToScope != "" {
			scopes = append(scopes, in.ToScope)
		}
		if _, ok := s.browseSubjectFor(r.Context(), "document", reqScopeID, reqTenant, !readsOnly(body), scopes...); !ok {
			return nil, &guardError{status: http.StatusNotFound, code: "not_found", msg: "not found"}
		}
		return body, nil
	}
}

// browseCtx is the browse ctx for a handler that knows the one scope it acts
// on (a query parameter), writes saying whether this request may change it:
// false after writing the opaque not-found.
func (s *Server) browseCtx(w http.ResponseWriter, r *http.Request, scope string, writes bool) (context.Context, bool) {
	q := r.URL.Query()
	b, ok := s.browseSubjectFor(r.Context(), "document", q.Get("scope_id"), q.Get("tenant"), writes, scope)
	if !ok {
		writeBrowseNotFound(w)
		return nil, false
	}
	return b.apply(r.Context()), true
}

// handleSubstrateOperatorTokenDef serves POST /v1/_operatortokendef.
// RFC L OSS multi-tenant authorization. Bearer-authed operator admin.
func (s *Server) handleSubstrateOperatorTokenDef(w http.ResponseWriter, r *http.Request) {
	s.dispatchSubstrate(w, r, "OperatorTokenDef", s.OperatorTokenDef)
}
