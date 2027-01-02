package builtin

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/agents"
	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/providers/codejs"
	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// The size caps the server puts on runtime-authored agent definitions. Fixed
// rather than configurable: they bound what one write may store, and a
// deployment has no reason to differ.
const (
	// AgentDefMaxDefinitionBytes: far above any hand-written definition
	// (prompt included), small enough that a list of versions stays cheap.
	AgentDefMaxDefinitionBytes = 128 << 10
	// DefMaxDescriptionBytes: a description is a line or a paragraph shown in
	// listings. Shared by agent, team and hook definitions.
	DefMaxDescriptionBytes = 8 << 10
	// AgentDefMaxCodeBytes: an inline code-js body. Larger than the definition
	// cap on purpose: the bundled orchestrators run to about 140 KB.
	AgentDefMaxCodeBytes = 256 << 10
)

// AgentDef is the v0.8.5 built-in tool that lets agents author, fork,
// promote, retire, and inspect agent definitions at runtime. Static
// `<name>.md` files remain the operator-blessed root; this tool
// produces the DERIVED layer of agent-authored versions.
//
// Six operations dispatched off the `op` field:
//
//	create   — declare a brand-new agent name with a v1 definition.
//	           Refused if `name` matches a static cfg.Agents entry
//	           (operators expect their MDs to be ground truth).
//	fork     — make a new version from an existing parent (DB-resolved
//	           by def_id, or by-name from the active pointer). Default
//	           does NOT auto-promote — orchestrators promote
//	           explicitly after evaluation.
//	get      — fetch one row by def_id.
//	list     — list versions for a name, version DESC.
//	retire   — flip the retired flag on a def. Row stays visible in
//	           lineage; resolver skips retired when picking active.
//	promote  — set the active pointer for a name to a specific def_id.
//
// Tools enforcement: forks may NARROW but NEVER widen. The
// operator-blessed root (static cfg.Agents[name].Tools if it
// exists, else the v1 row's Tools) is the permanent capability
// ceiling. A fork that tries to add a tool not in the root is
// rejected with a typed error.
//
// Server-stamped fields: created_at, created_by_agent_id (from
// tools.RunIdentity), created_by_run_id (from ctx). The model
// NEVER supplies these.
type AgentDef struct {
	// Store is the persistence backend. Required.
	Store store.Store

	// Cfg is the loaded operator config. Used to resolve the
	// operator-blessed root (cfg.Agents[name]) for Tools
	// ceiling enforcement and to refuse `create` over a static name.
	Cfg *config.Config

	// TenantConfig is Cfg as a tenant's runs resolve models against it, with
	// the stored model configuration merged in (RFC IU). Nil: Cfg itself.
	TenantConfig func(ctx context.Context, tenant string) (*config.Config, error)

	// MaxDefinitionBytes caps the serialised definition JSON (the server
	// sets AgentDefMaxDefinitionBytes). 0 = no cap.
	MaxDefinitionBytes int

	// MaxDescriptionBytes caps the description field (the server sets
	// DefMaxDescriptionBytes). 0 = no cap.
	MaxDescriptionBytes int

	// MaxCodeBytes caps an inline code-js `code_body` overlay (RFC J).
	// A dedicated cap (vs the whole-definition MaxDefinitionBytes) gives
	// a clearer error and a tighter default for executable source.
	// 0 = no cap.
	MaxCodeBytes int

	// CompileCode checks that an inline code body compiles. The server sets one
	// that limits how many do so at once (codejs.ValidateSlot): a parse can take
	// a core for good. Nil (tests): codejs.Validate, with no such limit.
	CompileCode func(ctx context.Context, src string) error

	// CodeAuthors says who may store new code (RFC JF). Nil: only the
	// operator of the deployment.
	CodeAuthors CodeAuthorPolicy

	// AuthConfigured reports whether callers must authenticate. Only when it
	// says no does a run that names no caller count as an operator's for a
	// registered name. Nil reads as configured.
	AuthConfigured func(context.Context) bool

	// Audit records an operator taking an agent's no-trace mode or its
	// override lock off (the deployment audit sink). Nil = no audit sink: the process log line
	// is then the record.
	Audit audit.Sink

	// Routes says which route names a workspace.egress grant lists reach
	// nothing now (the workspace bookkeeping, G43). Nil while workspaces are
	// off: nothing is checked.
	Routes EgressRouteResolver

	// Credentials answers whether a credential an inline webhook's header
	// names may be sent to the webhook's url. Nil: not checked here; the call
	// is (hooks.Dispatcher).
	Credentials *PeerCredentials
}

// EgressRouteResolver answers, for a tenant, why each route name that
// reaches no route does not. *lifecycle.Manager satisfies it: the
// resolution a workspace's requests go through.
type EgressRouteResolver interface {
	UnresolvedRoutes(ctx context.Context, tenantID string, principal bool, names []string) (map[string]string, error)
}

// egressWarnings advises on the route names def's workspace.egress lists
// that reach no route for tenantID now (G43): never a refusal, since the
// operator or a tenant operator may add the route later, but said in the
// answer so the author need not wait for a run to find out.
func (a *AgentDef) egressWarnings(ctx context.Context, tenantID string, def mergedDef) []string {
	if a.Routes == nil || def.Workspace == nil || len(def.Workspace.Egress) == 0 {
		return nil
	}
	missing, err := a.Routes.UnresolvedRoutes(ctx, tenantID, false, def.Workspace.Egress)
	if err != nil {
		return []string{"workspace.egress could not be checked: " + err.Error()}
	}
	var out []string
	for _, name := range def.Workspace.Egress {
		if reason, ok := missing[name]; ok {
			out = append(out, fmt.Sprintf("workspace.egress names %q, which reaches nothing until the route exists: %s", name, reason))
		}
	}
	return out
}

// withWarnings adds warnings to an answer, when there are any.
func withWarnings(resp map[string]any, warnings []string) map[string]any {
	if len(warnings) > 0 {
		resp["warnings"] = warnings
	}
	return resp
}

const agentDefDescription = `Author, fork, promote, retire, and inspect agent definitions at runtime. ` +
	`Static <name>.md files remain the operator's immutable ground truth; this tool ` +
	`produces the DERIVED layer of agent-authored versions. Tools may be NARROWED ` +
	`on forks but never WIDENED — operator-blessed root is the permanent capability ceiling. ` +
	`Every other grant is held to what you hold yourself: memory_scopes, sql_scopes, history_scope, ` +
	`core_blocks, volumes, channels, interruption, evaluation_scopes, crypto_scopes, restore_scopes, release_scopes, git_remote, document_sync, workspace, webhooks, skills and the *_def_scopes must be within ` +
	`your own (a fork may also keep what the forked version has). An unset memory_scopes or sql_scopes takes the ` +
	`ordinary memory default; any other unset field is judged at its default (the operator's default volume, ` +
	`the user's history, the question interruption kind, every skill), so set it explicitly when yours is narrower. ` +
	`get and list also return shared definitions, marked "shared": true: you may read and fork them, but not retire or promote them. ` +
	`A run resolves an agent name by its ACTIVE POINTER, not by the newest version: create promotes by default (fork does not), ` +
	`creating content identical to the active version returns that version's def_id instead of a new one, and every earlier ` +
	`version stays live (readable by def_id, forkable, promotable) until retired. Pass retire_others: true on create or promote ` +
	`to retire every other live version of the name in your tenant in the same step. retire with name (instead of def_id) retires ` +
	`every live version of the name in your tenant in one step and clears its active pointer, so the name is free for a new create; ` +
	`it answers {name, retired: [def_ids], count} and is refused for a static agent. create and fork also answer "warnings" when workspace.egress names a route that does not exist (the definition is stored anyway). ` +
	`Operations: create, fork, get, list, retire, promote.`

const agentDefInputSchema = `{
  "type": "object",
  "properties": {
    "op":            {"type": "string", "enum": ["create","fork","get","list","retire","promote"], "description": "Operation to perform."},
    "name":          {"type": "string", "description": "Agent name (required for create/fork/list). retire: pass name INSTEAD of def_id to retire every live version of the name in your tenant at once and free the name."},
    "def_id":        {"type": "string", "description": "Existing def_id (required for get/promote; retire takes def_id or name, exactly one)."},
    "parent_def_id": {"type": "string", "description": "Fork parent (optional for fork — when absent, forks the active def of the name)."},
    "overlay": {
      "type": "object",
      "description": "Mutable subset of AgentDef for create/fork (snake_case keys). Common fields: provider, model, tier, effort, system_prompt, code_body, tools, skills, providers, models, max_tokens, max_iterations, max_concurrent_children, run_timeout_seconds, memory_scopes, memory_quota_bytes, memory_backend, retry_attempts, max_context_tokens (the INPUT window — on a local model it becomes that agent's own num_ctx; distinct from max_tokens, which caps OUTPUT), internal (marks the agent as maintenance plumbing and keeps its sessions out of the chat surfaces; ONE-WAY — a fork can set it true and cannot clear it). Routing is ONE choice: provider/model pin the agent to a model, tier lets the runtime pick one; in a fork, setting provider or model clears the parent's tier and setting tier clears its provider and model, and an overlay that sets both a pin and a tier is refused. Interactive / multi-agent config also round-trips and is content-identifying: channels ({publish:[...],subscribe:[...]}), evaluation_scopes ([...]), interruption ({enabled,kinds:[...],max_pending}). crypto_scopes ([agent|user|tenant|run]; unset = none) also round-trips but is authority, not content. Immutable / server-set fields (def_id, version, parent_def_id, created_*, bootstrapped_from_static) are silently ignored if supplied. Keys are read as written: a key the definition does not have, a key repeated and a key that matches a field only by ignoring case are refused.",
      "additionalProperties": true
    },
    "description":   {"type": "string", "description": "Free-text rationale for create/fork."},
    "promote":       {"type": "boolean", "description": "create defaults true, fork defaults false. When true, sets the active pointer for the name to the new def."},
    "retire_others": {"type": "boolean", "description": "create / promote: after setting the active pointer, retire every other live version of the name in your tenant, in the same transaction, so the name keeps exactly one live version. Refused with promote: false. The response lists the retired def_ids as retired_others."},
    "retired":       {"type": "boolean", "description": "retire with def_id: required — true to retire, false to un-retire. retire with name: optional, true only (un-retire is per def_id)."}
  },
  "required": ["op"]
}`

type agentDefInput struct {
	Op          string          `json:"op"`
	Name        string          `json:"name,omitempty"`
	DefID       string          `json:"def_id,omitempty"`
	ParentDefID string          `json:"parent_def_id,omitempty"`
	Overlay     json.RawMessage `json:"overlay,omitempty"`
	Description string          `json:"description,omitempty"`
	Promote     *bool           `json:"promote,omitempty"`
	Retired     *bool           `json:"retired,omitempty"`
	// RetireOthers — create / promote: after the active pointer moves,
	// retire every other live version of the name in the caller's tenant,
	// in the same transaction (RFC HO D6).
	RetireOthers bool `json:"retire_others,omitempty"`
	// ContentSHA256 — input for `op: verify`. Operator passes the
	// hash they computed locally (via `loomcycle hash agent`); the
	// tool compares against the active row's content_sha256 and
	// returns { matches, current_sha256, current_def_id, version }.
	ContentSHA256 string `json:"content_sha256,omitempty"`
}

// Name implements tools.Tool.
func (a *AgentDef) Name() string { return "AgentDef" }

// Description implements tools.Tool.
func (a *AgentDef) Description() string { return agentDefDescription }

// InputSchema implements tools.Tool.
func (a *AgentDef) InputSchema() json.RawMessage { return json.RawMessage(agentDefInputSchema) }

// Execute implements tools.Tool.
func (a *AgentDef) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	if a.Store == nil {
		return errResult("AgentDef tool: not configured (no Store backend)"), nil
	}
	if a.Cfg == nil {
		return errResult("AgentDef tool: not configured (no Config — operator-blessed root unavailable)"), nil
	}
	var in agentDefInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return errResult(fmt.Sprintf("invalid input JSON: %s", err)), nil
	}
	// RFC EZ §1.2: the op's own verb, asked of the agent definition it names.
	if res, refused := tools.AuthorizeDefOp(ctx, "agent", in.Op, defOpNames(ctx, in.Name, func(ctx context.Context, id string) (string, string, error) {
		row, err := a.Store.AgentDefGet(ctx, id)
		return row.Name, row.TenantID, err
	}, in.DefID, in.ParentDefID)...); refused {
		return res, nil
	}
	if in.RetireOthers {
		if err := checkRetireOthers(in); err != nil {
			return errResult(err.Error()), nil
		}
		// retire_others retires versions too, so it asks the retire verb of
		// the same definition the op names.
		if res, refused := tools.AuthorizeDefOp(ctx, "agent", "retire", defOpNames(ctx, in.Name, func(ctx context.Context, id string) (string, string, error) {
			row, err := a.Store.AgentDefGet(ctx, id)
			return row.Name, row.TenantID, err
		}, in.DefID)...); refused {
			return res, nil
		}
	}
	policy := tools.PolicyOf(ctx).AgentDef

	switch in.Op {
	case "create":
		return a.execCreate(ctx, policy, in)
	case "fork":
		return a.execFork(ctx, policy, in)
	case "get":
		return a.execGet(ctx, policy, in)
	case "list":
		return a.execList(ctx, policy, in)
	case "retire":
		return a.execRetire(ctx, policy, in)
	case "promote":
		return a.execPromote(ctx, policy, in)
	case "verify":
		return a.execVerify(ctx, policy, in)
	case "":
		return errResult("missing required field: op"), nil
	default:
		return errResult(fmt.Sprintf("unknown op %q (must be one of: create, fork, get, list, retire, promote, verify)", in.Op)), nil
	}
}

// ---- create ----

// defCallerIsAdmin reports whether the ctx principal holds substrate:admin —
// the super-admin who crosses tenant boundaries BY DESIGN (RFC L, mirroring
// sessionOwnershipOK / tenantVisible). The def-tool read guards consult it so
// the role-aware Web UI library (admin) can view EVERY tenant's def bodies
// (the get/list ops back the library + lineage panel), while a non-admin
// (tenant-scoped) caller — e.g. an agent calling AgentDef.list mid-run — still
// sees only its own tenant. Without this, an admin viewing the library got
// empty bodies for every def outside its own principal tenant (notably the
// shared "" tenant where bootstrapped/legacy defs live).
//
// Off-run only (RFC ES #15). A run started with an admin token carries that
// principal into its model's tool calls, and AgentDef, SkillDef, TeamDef,
// Evaluation and Context are agent tools: without this a prompt-injected run
// could read, retire, promote or fork any tenant's definitions. Inside a run
// an admin principal sees and acts on its own tenant only, like any caller.
func defCallerIsAdmin(ctx context.Context) bool {
	if tools.RunID(ctx) != "" {
		return false
	}
	p, ok := auth.PrincipalFromContext(ctx)
	return ok && auth.HasScope(p.Scopes, auth.ScopeAdmin)
}

// callerHasOperatorAuthority reports whether the caller may do what only the
// operator may: an off-run call by a substrate:admin principal, or an off-run
// call on a surface with no authentication at all (open-mode HTTP/gRPC, the
// stdio `loomcycle mcp`), which the transport marks with
// tools.WithUnauthenticatedOperator.
//
// Never inside a run (RFC ES #15). A run started with an admin bearer carries
// that principal into every tool call its model makes, but the model is not
// the operator, and a prompt-injected one would otherwise free a def's
// credentials, point a trigger at another tenant or sweep every tenant. The
// gate is here rather than at each caller so a new caller cannot forget it.
// It is not tools.IsOperatorPlane: that tier is on a tenant operator's
// off-run call too, which is not the deployment's operator.
//
// It is narrower than "no principal": a run, a sub-agent and a trigger-fired
// context carry no principal either — in open mode, or for a yaml schedule or
// webhook fed external input — and none of them is the operator. And a
// principal with no tenant is not the operator either: a config `principals:`
// entry may omit its tenant, and admin is still explicit (substrate:admin).
func callerHasOperatorAuthority(ctx context.Context) bool {
	if tools.RunID(ctx) != "" {
		return false
	}
	if defCallerIsAdmin(ctx) {
		return true
	}
	_, hasPrincipal := auth.PrincipalFromContext(ctx)
	return !hasPrincipal && tools.IsUnauthenticatedOperator(ctx)
}

// callerMayLiftNoTrace reports whether the caller may take an agent's
// no-trace mode off: an operator — a principal with substrate:tenant (or
// admin) not confined to the run plane, the same rule as the timed override
// (retentionOverrideOperator), or the operator of an unauthenticated
// deployment — calling from outside a run. A member could otherwise switch
// storage back on and read what its colleagues' runs of the agent say; an
// agent inside a run is never the operator, whoever started the run.
func callerMayLiftNoTrace(ctx context.Context) bool {
	if tools.RunID(ctx) != "" {
		return false
	}
	p, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return tools.IsUnauthenticatedOperator(ctx)
	}
	return auth.HasScope(p.Scopes, auth.ScopeTenant) && !p.Restrictions.RunPlaneOnly()
}

// noTraceLineage reads whether name, in tenant, is a no-trace agent — its
// active version says so, or its newest does (a retire clears the active
// pointer, and the newest is what a member's next version follows) — and the
// definition whose hooks the agent runs with now: the active version's, or
// the newest's when none is active. current is nil for a new name.
//
// When the tenant has no active version of its own, its runs resolve the
// shared ("") tier's (lookup.Agent), so that lineage counts as well — the rule
// overrideLockedLineage applies to the override lock. A tenant's first
// version of the name would otherwise replace a shared no-trace agent without
// the mode. current is then the tenant's own newest, else the shared one's.
func noTraceLineage(ctx context.Context, st store.Store, tenant, name string) (noTrace bool, current json.RawMessage, err error) {
	noTrace, hasActive, current, err := noTraceIn(ctx, st, tenant, name)
	if err != nil || hasActive || tenant == "" {
		return noTrace, current, err
	}
	sharedNoTrace, _, sharedCurrent, err := noTraceIn(ctx, st, "", name)
	if err != nil {
		return false, nil, err
	}
	if current == nil {
		current = sharedCurrent
	}
	return noTrace || sharedNoTrace, current, nil
}

// noTraceIn is noTraceLineage for one tenant's rows, and whether that tenant
// has an active version.
func noTraceIn(ctx context.Context, st store.Store, tenant, name string) (noTrace, hasActive bool, current json.RawMessage, err error) {
	var nf *store.ErrNotFound
	active, err := st.AgentDefGetActive(ctx, tenant, name)
	switch {
	case err == nil:
		hasActive = true
		current = active.Definition
		noTrace = defIsNoTrace(active.Definition)
	case !errors.As(err, &nf):
		return false, false, nil, err
	}
	rows, err := st.AgentDefListByName(ctx, name) // newest first
	if err != nil {
		return false, false, nil, err
	}
	for _, r := range rows {
		if r.TenantID != tenant {
			continue
		}
		if current == nil {
			current = r.Definition
		}
		noTrace = noTrace || defIsNoTrace(r.Definition)
		break
	}
	return noTrace, hasActive, current, nil
}

// defIsNoTrace reports whether a stored agent definition says retention:
// none. A definition that does not parse cannot be shown to be ordinary.
func defIsNoTrace(def json.RawMessage) bool {
	var d struct {
		Retention string `json:"retention"`
	}
	return json.Unmarshal(def, &d) != nil || d.Retention == retentionmode.None
}

// admitNoTraceChange refuses a version of a no-trace agent that would take
// its mode off, or add or change its hooks — a hook is sent what a run says,
// so it would store elsewhere what the agent promised to store nowhere —
// unless the caller is an operator. An operator's change is recorded, and
// refused when the record cannot be written. def is the version being
// created, forked or promoted.
func (a *AgentDef) admitNoTraceChange(ctx context.Context, op, tenant, name string, def mergedDef) error {
	noTrace, current, err := noTraceLineage(ctx, a.Store, tenant, name)
	if err != nil {
		return fmt.Errorf("%s: reading the retention mode of %q: %w", op, name, err)
	}
	if !noTrace {
		return nil
	}
	actions, err := noTraceLiftActions(ctx, op, name, def, current)
	if err != nil {
		return err
	}
	return a.recordNoTraceLift(ctx, op, tenant, name, actions)
}

// noTraceLiftActions is what def changes on a no-trace agent whose current
// definition is current — the actions admitNoTraceChange records — or the
// refusal when the caller may not make those changes.
func noTraceLiftActions(ctx context.Context, op, name string, def mergedDef, current json.RawMessage) ([]string, error) {
	var actions []string
	if def.Retention != retentionmode.None {
		actions = append(actions, "retention_none_removed")
	}
	if !sameHooks(def, current) {
		actions = append(actions, "retention_none_hooks_changed")
	}
	if len(actions) > 0 && !callerMayLiftNoTrace(ctx) {
		return nil, fmt.Errorf("%s: %q is a no-trace agent (retention: none), and only an operator may take that off or add or change its hooks; keep \"retention\": \"none\" and its hooks as they are in this version", op, name)
	}
	return actions, nil
}

// recordNoTraceLift records an operator's change to a no-trace agent, and
// refuses it when the record cannot be written.
func (a *AgentDef) recordNoTraceLift(ctx context.Context, op, tenant, name string, actions []string) error {
	subject := ""
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		subject = p.Subject
	}
	for _, action := range actions {
		if a.Audit != nil {
			if err := a.Audit.Record(audit.Event{
				Action: action, TargetTenant: tenant, TargetName: name,
				ActorTenant: tenant, ActorSubject: subject,
			}); err != nil {
				return fmt.Errorf("%s: no-trace agent %q was not changed: its audit record could not be written: %w", op, name, err)
			}
		}
		slog.WarnContext(ctx, "agentdef: change on a no-trace agent",
			"op", op, "subject", subject, "agent_name", name, "target_tenant", tenant, "action", action)
	}
	return nil
}

// defRowReadable reports whether the caller may READ a definition owned by
// rowTenant — get / list, and a TeamDef's run or render by def_id: its own
// tenant's, the shared ("") tier, or any tenant's for an off-run admin. The
// shared tier is what lookup already resolves for every tenant's runs and what
// fork accepts as a parent, so reading it shows nothing a run could not use.
// Writing it (retire, promote) stays the owner's: those guards compare the
// tenant strictly.
func defRowReadable(ctx context.Context, rowTenant string) bool {
	return rowTenant == "" || rowTenant == tools.RunIdentity(ctx).TenantID || defCallerIsAdmin(ctx)
}

// markSharedTier adds "shared": true to a get / list row of the shared ("")
// tier, and leaves every other row as it was (RFC ES C3). defRowReadable puts
// both tiers in one answer and each tier numbers its own versions, so without
// the mark a caller cannot tell the shared "version 1" it may only read and
// fork from its own "version 1" it may retire and promote. A caller whose own
// tenant is "" (open mode, the stdio MCP server, a run a yaml schedule or
// webhook fired) owns that tier, so nothing is marked for it.
func markSharedTier(ctx context.Context, row map[string]any, rowTenant string) map[string]any {
	if rowTenant == "" && tools.RunIdentity(ctx).TenantID != "" {
		row["shared"] = true
	}
	return row
}

// forkParentVisible reports whether a caller in callerTenant may fork a
// parent_def_id owned by rowTenant: its own tenant's, the shared ("") base, or
// any tenant's for a substrate:admin. A def_id is a global handle, so a fork
// must refuse anything else exactly as it refuses a def_id that does not
// exist, and before comparing names: the name-mismatch refusal quotes the
// parent's name.
func forkParentVisible(ctx context.Context, rowTenant, callerTenant string) bool {
	return rowTenant == "" || rowTenant == callerTenant || defCallerIsAdmin(ctx)
}

// operatorKeyRestrictedFromCtx computes the RFC AX operator-key restriction for
// whoever is AUTHORING a trigger def through ctx, adapting the deployment gate
// from cfg for tools.AuthorOperatorKeyRestricted (the run's own bit OR the live
// principal's — see there for why the principal alone failed open on a resumed
// run). It is SERVER authority — a run-triggering def (Schedule / Webhook)
// captures it so the scheduler/webhook executor can stamp the fired run without
// a token on ctx (anti-bypass: a restricted author can't launder an
// unrestricted run through a trigger). The model must NOT be able to set this
// via the overlay, so write sites stamp it unconditionally after applying the
// overlay.
func operatorKeyRestrictedFromCtx(ctx context.Context, cfg *config.Config) bool {
	return tools.AuthorOperatorKeyRestricted(ctx, cfg != nil && cfg.Env.OperatorKeyRestriction)
}

// gateNewDef runs every gate a NEW agent definition passes before it may be
// stored, and returns the definition as it will be stored (merged, normalized)
// with its encoding. op prefixes the refusals ("create").
//
// It is ONE function because two things author a new agent: AgentDef create,
// and a team that declares its own agents (TeamDef create/fork, which holds
// each local agent to exactly this, under the name "<team>/<name>"). A gate
// written into one caller instead of here is a gate the other does not have,
// so a new one belongs HERE; TestAgentDefCreate_GatesLiveInGateNewDef fails
// when execCreate grows a refusal of its own.
//
// The gates, in order: the name grammar; the caller's agent_def_scopes
// (default-deny); no static agent of that name; the overlay's own rules
// (named-scope patterns, tool_choice, output_format, memory_rerank, decision,
// one routing mode); hooks; the tools ceiling (the caller's own tools); the
// capability ceiling (every other authority field, against the caller's own
// policies — checkCapabilityCeiling); who may store code (admitCode); inline
// code; the definition size cap.
//
// code is the write admitCode judges, less the code itself, which only the
// merged definition has: an agent and a team's own agent differ in what "the
// code in force" is. The class it answers is returned last.
//
// parentDef is the stored definition this one replaces, nil when there is
// none. It only feeds the hooks gate, which lets a caller inside a run keep
// the hooks a definition already had but not change them.
func (a *AgentDef) gateNewDef(ctx context.Context, policy tools.AgentDefPolicyValue, op, name string, overlay, parentDef json.RawMessage, code codeWrite) (mergedDef, []byte, string, error) {
	if err := agents.ValidateName(name); err != nil {
		return mergedDef{}, nil, "", fmt.Errorf("%s: %v", op, err)
	}
	if err := a.checkScopeForName(policy, name, ""); err != nil {
		return mergedDef{}, nil, "", err
	}
	// Static-name-replace refusal — operator-blessed MD is ground truth.
	// Anyone wanting to evolve a static agent must fork, not create.
	if _, ok := a.Cfg.Agents[name]; ok {
		return mergedDef{}, nil, "", fmt.Errorf("%s: name %q matches a static cfg.Agents entry — use `fork` to derive a new version", op, name)
	}

	def, err := a.buildDefinition(ctx, name, "", overlay)
	if err != nil {
		return mergedDef{}, nil, "", fmt.Errorf("%s: %s", op, err)
	}
	if err := a.checkHooks(ctx, name, def, parentDef); err != nil {
		return mergedDef{}, nil, "", fmt.Errorf("%s: %s", op, err)
	}
	// A team's own agent is in service only in its team, which holds its hooks
	// itself (teamHooksHeld).
	if code.agent == "" {
		if err := a.hooksHeldInService(ctx, op, tools.RunIdentity(ctx).TenantID, name, &def); err != nil {
			return mergedDef{}, nil, "", err
		}
	}
	// Tools ceiling: the caller's own effective tools is the ceiling for any
	// new agent it mints. Without this check an agent with narrow tools could
	// author one with overlay.tools = [the entire universe] and then spawn the
	// resulting agent — a capability-escalation path. Mirror of the subset
	// check in `fork`.
	//
	// PolicyOf(ctx).Tools returns nil in test contexts; we refuse a non-empty
	// Tools overlay when the ceiling is unknown rather than silently allowing
	// widening.
	callerTools := tools.PolicyOf(ctx).Tools
	if len(def.Tools) > 0 {
		if callerTools == nil {
			return mergedDef{}, nil, "", fmt.Errorf("%s: caller's effective tools not on ctx (runtime misconfiguration); refuse rather than risk silent widening", op)
		}
		if err := assertToolsSubset(toolGrants(def.Tools), callerTools); err != nil {
			return mergedDef{}, nil, "", fmt.Errorf("%s: %s", op, err)
		}
	}
	// The same ceiling for every other capability field, judged against the
	// caller alone: a new definition has no lineage, and a team's local agent
	// is authored afresh by whoever writes the team version.
	if err := a.checkCapabilityCeiling(ctx, name, def, nil); err != nil {
		return mergedDef{}, nil, "", fmt.Errorf("%s: %s", op, err)
	}
	code.code = def.Code
	verdict, err := admitCode(ctx, a.CodeAuthors, code)
	if err != nil {
		return mergedDef{}, nil, "", err
	}
	if err := a.validateInlineCode(ctx, op, def, verdict.mayAuthor); err != nil {
		return mergedDef{}, nil, "", err
	}
	def.normalize()
	defJSON, err := json.Marshal(def)
	if err != nil {
		return mergedDef{}, nil, "", fmt.Errorf("%s: marshal: %s", op, err)
	}
	if n, err := definitionSizeForCap(def, defJSON); err != nil {
		return mergedDef{}, nil, "", fmt.Errorf("%s: measure: %s", op, err)
	} else if a.MaxDefinitionBytes > 0 && n > a.MaxDefinitionBytes {
		return mergedDef{}, nil, "", fmt.Errorf("%s: definition (%d bytes, excluding code_body) exceeds max %d", op, n, a.MaxDefinitionBytes)
	}
	return def, defJSON, verdict.author, nil
}

func (a *AgentDef) execCreate(ctx context.Context, policy tools.AgentDefPolicyValue, in agentDefInput) (tools.Result, error) {
	if in.Name == "" {
		return errResult("create: missing required field: name"), nil
	}
	seen, err := defSeen(ctx, a.Store, store.DefKindAgent, tools.RunIdentity(ctx).TenantID, in.Name)
	if err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	// Here and not in gateNewDef, which also judges a team's own agents: those
	// a fork of the team inherits are stored bodies, and the ones it sends were
	// judged with the team's overlay (teamgraph.KeyIssues).
	if err := checkAgentOverlayKeys(in.Overlay); err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	def, defJSON, codeAuthor, err := a.gateNewDef(ctx, policy, "create", in.Name, in.Overlay, nil,
		a.agentCodeWrite("create", tools.RunIdentity(ctx).TenantID, in.Name, ""))
	if err != nil {
		return codeRefusal(ctx, err), nil
	}
	if a.MaxDescriptionBytes > 0 && len(in.Description) > a.MaxDescriptionBytes {
		return errResult(fmt.Sprintf("create: description (%d bytes) exceeds max %d", len(in.Description), a.MaxDescriptionBytes)), nil
	}

	ident := tools.RunIdentity(ctx)
	// Not one of gateNewDef's: a team's own agent passes that under this very
	// name, and would refuse itself here.
	if err := TeamLocalAgentCollision(ctx, a.Store, ident.TenantID, in.Name); err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	// RFC N: the tenant comes from the authoritative run identity in ctx
	// (the AgentDef tool always runs inside a run whose RunIdentity
	// carries the principal-derived tenant), never from tool input. ""
	// = shared/legacy tenant. Used for the dedup probe, the row stamp,
	// and the promote — all scoped to the agent's own tenant.
	tenantID := ident.TenantID

	contentSHA := signFromMergedDef(in.Name, def)
	// Idempotent create: if the active def already carries this exact content,
	// return it as a no-op instead of minting a byte-identical new version. A
	// consumer that blindly re-registers on every restart (the TS client's
	// ensureCodeAgent flow) no longer spams the lineage. Mirror of
	// MCPServerDef.execCreate; compared only against the ACTIVE row, so
	// re-creating content that matches a non-active version still mints +
	// promotes (re-activation is a real state change).
	//
	// The hash alone is NOT sufficient to dedup on: it deliberately excludes the
	// capability/authority gates (volumes, the *_def_scopes grants, skills, …),
	// so a create changing only those hashes identically. Returning the active
	// row there would silently leave a filesystem trust boundary or an authoring
	// grant where it was, while telling the caller the create succeeded. So the
	// gates are compared explicitly on top of the hash.
	//
	// Nor when the operator saves code somebody else stored: that save is how
	// the operator vouches for it (RFC JF 5.2), and a no-op would leave the
	// report listing it.
	if active, gerr := a.Store.AgentDefGetActive(ctx, tenantID, in.Name); gerr == nil && active.ContentSHA256 == contentSHA &&
		unhashedCapabilityFieldsMatch(active.Definition, def) &&
		(codeAuthor != store.CodeAuthorAdmin || active.CodeAuthorClass == store.CodeAuthorAdmin) {
		resp := rowResponse(active, true)
		resp["deduplicated"] = true
		if in.RetireOthers {
			if err := a.memberPromoteGuard(ctx, "create", tenantID, in.Name); err != nil {
				return errResult(err.Error()), nil
			}
			retired, err := a.setActive(ctx, tenantID, in.Name, active.DefID, ident.AgentID, true, seen)
			if err != nil {
				return defWriteFailed("create: promote", err), nil
			}
			resp["retired_others"] = retired
		}
		return okJSON(withWarnings(resp, a.egressWarnings(ctx, tenantID, def)))
	}
	// "Create the agent anew" is how its no-trace mode comes off, and only
	// an operator may do that.
	if err := a.admitNoTraceChange(ctx, "create", tenantID, in.Name, def); err != nil {
		return errResult(err.Error()), nil
	}
	if err := a.admitToolModesChange(ctx, "create", tenantID, in.Name, def); err != nil {
		return errResult(err.Error()), nil
	}
	if err := a.admitOverrideLockChange(ctx, "create", tenantID, in.Name, def); err != nil {
		return errResult(err.Error()), nil
	}

	row := store.AgentDefRow{
		DefID:            mintDefID(),
		Name:             in.Name,
		Definition:       defJSON,
		Description:      in.Description,
		CreatedByAgentID: ident.AgentID,
		ContentSHA256:    contentSHA,
		TenantID:         tenantID,
		// Authority comes from the CTX, never from the def or the identity a
		// run supplies: CreatedByAgentID is whatever the caller says it is, so
		// deriving authorship from it would let a def grant itself the
		// authority this gates by naming an operator-looking agent.
		OperatorAuthored: tools.IsOperatorPlane(ctx),
		CodeAuthorClass:  codeAuthor,
		// CreatedByRunID stays empty here — there's no run_id on
		// RunIdentityValue today; carried via the run ctx separately.
	}
	if in.Promote == nil || *in.Promote {
		if err := a.memberPromoteGuard(ctx, "create", tenantID, in.Name); err != nil {
			return errResult(err.Error()), nil
		}
	}
	created, err := a.Store.AgentDefCreate(ctx, row)
	if err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	promote := true
	if in.Promote != nil {
		promote = *in.Promote
	}
	var retired []string
	if promote {
		if retired, err = a.setActive(ctx, tenantID, in.Name, created.DefID, ident.AgentID, in.RetireOthers, seen); err != nil {
			return newVersionNotActive("create", created.DefID, err), nil
		}
	}
	resp := rowResponse(created, promote)
	if in.RetireOthers {
		resp["retired_others"] = retired
	}
	return okJSON(withWarnings(resp, a.egressWarnings(ctx, tenantID, def)))
}

// ---- fork ----

func (a *AgentDef) execFork(ctx context.Context, policy tools.AgentDefPolicyValue, in agentDefInput) (tools.Result, error) {
	if in.Name == "" {
		return errResult("fork: missing required field: name"), nil
	}
	if err := agents.ValidateName(in.Name); err != nil {
		return errResult(fmt.Sprintf("fork: %v", err)), nil
	}

	// Resolve the parent. Paths, in order:
	//   1. parent_def_id supplied → pin
	//   2. parent_def_id empty + OWN-tenant active pointer → use it
	//   3. else + a SHARED ("") active pointer (when tenantID != "") →
	//      fork the shared base into the caller's tenant. Mirrors the
	//      run-time lookup.Agent precedence (own-tenant → static → shared
	//      "") and fixes the admin-`list`-sees-it-but-`fork`-can't gap for
	//      registries seeded under the legacy "" tenant.
	//   4. neither → name must have a static MD; bootstrap v1 snapshot.
	// RFC N: fork resolves the parent within the agent's own tenant first
	// (then the shared "" base), but the new version is ALWAYS stamped under
	// the caller's own tenant (from the authoritative run identity, never
	// tool input).
	ident := tools.RunIdentity(ctx)
	tenantID := ident.TenantID

	seen, err := defSeen(ctx, a.Store, store.DefKindAgent, tenantID, in.Name)
	if err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}
	if err := a.admitOverlayCode(ctx, policy, "fork", tenantID, in.Name, in.Overlay); err != nil {
		return codeRefusal(ctx, err), nil
	}
	if err := checkAgentOverlayKeys(in.Overlay); err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}

	parentDefID := in.ParentDefID
	var parent store.AgentDefRow
	if parentDefID != "" {
		row, err := a.Store.AgentDefGet(ctx, parentDefID)
		if err != nil {
			var nf *store.ErrNotFound
			if errors.As(err, &nf) {
				return errResult(fmt.Sprintf("fork: parent_def_id %q not found", parentDefID)), nil
			}
			return errResult(fmt.Sprintf("fork: %s", err)), nil
		}
		// A def_id is a global handle. A caller may fork the SHARED ("")
		// base — the common ground every tenant builds on (e.g. migrate a
		// pre-RFC-N / bootstrapped def to code-js) — or its OWN tenant's def;
		// the fork lands under the caller's tenant. Refuse only forking
		// ANOTHER specific tenant's private def (which would copy that
		// tenant's body across the boundary), unless the caller is a
		// substrate:admin (crosses tenants by design, RFC L). Without the ""
		// allowance, a legacy/default or tenant principal could not fork the
		// shared base at all.
		if !forkParentVisible(ctx, row.TenantID, tenantID) {
			return errResult(fmt.Sprintf("fork: parent_def_id %q not found", parentDefID)), nil
		}
		if row.Name != in.Name {
			return errResult(fmt.Sprintf("fork: parent_def_id %q has name %q, refusing to fork under name %q", parentDefID, row.Name, in.Name)), nil
		}
		parent = row
	} else {
		// Try the active pointer in the caller's OWN tenant first.
		row, err := a.Store.AgentDefGetActive(ctx, tenantID, in.Name)
		if err == nil {
			parent = row
			parentDefID = row.DefID
		} else {
			var nf *store.ErrNotFound
			if !errors.As(err, &nf) {
				return errResult(fmt.Sprintf("fork: %s", err)), nil
			}
			// No own-tenant active pointer. Before bootstrapping, fall back
			// to the SHARED ("") base — the same precedence the run-time
			// resolver walks (lookup.Agent: own-tenant dynamic → static →
			// shared "" dynamic). Without this, a per-tenant principal whose
			// registry was seeded under the legacy "" tenant could SEE a name
			// via the cross-tenant admin `list` yet be unable to fork it:
			// `list` reports "deployed", fork reports "no parent". Forking the
			// shared base lands the new version under the CALLER's tenant
			// (the row stamp below sets TenantID = tenantID), mirroring the
			// explicit-parent_def_id branch above which already permits
			// forking the "" base across the boundary. Skip when tenantID is
			// already "" — that lookup is identical to the one we just did.
			if tenantID != "" {
				if shared, serr := a.Store.AgentDefGetActive(ctx, "", in.Name); serr == nil {
					parent = shared
					parentDefID = shared.DefID
				} else if !errors.As(serr, &nf) {
					return errResult(fmt.Sprintf("fork: %s", serr)), nil
				}
			}
			// Still no parent (own-tenant AND shared "" both missed) →
			// bootstrap from static MD, else refuse.
			if parentDefID == "" {
				static, ok := a.Cfg.Agents[in.Name]
				if !ok {
					return errResult(fmt.Sprintf("fork: no parent — name %q has neither a DB version (own tenant or shared \"\") nor a static cfg.Agents entry", in.Name)), nil
				}
				bootstrap, berr := a.bootstrapStatic(ctx, in.Name, static)
				if berr != nil {
					// A concurrent first-fork may have already bootstrapped
					// v1 between our AgentDefGetActive check and our own
					// bootstrap insert. The store's per-name lock guarantees
					// monotonic versions but our caller has no way to know
					// "another goroutine just won v1." Re-read the active
					// pointer once before propagating the error — if it's
					// now set, use that as our parent instead of failing.
					if row2, gerr := a.Store.AgentDefGetActive(ctx, tenantID, in.Name); gerr == nil {
						parent = row2
						parentDefID = row2.DefID
					} else {
						return errResult(fmt.Sprintf("fork: bootstrap static: %s", berr)), nil
					}
				} else {
					parent = bootstrap
					parentDefID = bootstrap.DefID
				}
			}
		}
	}

	if err := a.checkScopeForName(policy, in.Name, parentDefID); err != nil {
		return errResult(err.Error()), nil
	}
	// A fork can be how a name comes to resolve in this tenant: of a retired
	// lineage whose pointer was cleared, or the first tenant-owned version of
	// a shared one. Held to what create is.
	if err := TeamLocalAgentCollision(ctx, a.Store, tenantID, in.Name); err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}

	def, err := a.buildDefinition(ctx, in.Name, string(parent.Definition), in.Overlay)
	if err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}
	if err := a.checkHooks(ctx, in.Name, def, parent.Definition); err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}
	if err := a.hooksHeldInService(ctx, "fork", tenantID, in.Name, &def); err != nil {
		return errResult(err.Error()), nil
	}
	// The merged code, which a fork of an old version brings back without
	// naming it in the overlay.
	verdict, err := admitCode(ctx, a.CodeAuthors, a.agentCodeWrite("fork", tenantID, in.Name, def.Code))
	if err != nil {
		return codeRefusal(ctx, err), nil
	}
	codeAuthor := verdict.author
	// Before the ceilings: a body nothing could run is refused for that,
	// whoever would hold it.
	if err := a.validateInlineCode(ctx, "fork", def, verdict.mayAuthor); err != nil {
		return errResult(err.Error()), nil
	}
	// Tools ceiling enforcement — fork may narrow, never widen.
	root, err := a.resolveToolsRoot(ctx, in.Name, parent)
	if err != nil {
		return errResult(fmt.Sprintf("fork: resolve root: %s", err)), nil
	}
	// A removal narrows, so only the grants are held to the root; and the
	// root's own removals stay, whatever tools this fork restates.
	if err := assertToolsSubset(toolGrants(def.Tools), root); err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}
	def.Tools = config.WithRemovals(def.Tools, root)
	// The capability fields: within what the forker holds, or what the version
	// it forks already held — so a fork that only rewrites the prompt keeps the
	// lineage's grants, and none can add one its author lacks. The parent, not
	// the lineage root, because the parent is itself operator-authored or
	// passed this gate, so no version holds more than an operator or one of
	// its authors did.
	base := decodeBase(parent.Definition)
	// Except when the fork changes the code that runs. The forked version's
	// grants were given to its code; new code under them would be the forker's
	// code holding authority the forker lacks (an in-run author with only
	// AgentDef rights replacing a bundled KB agent's body and keeping its
	// tenant Document reach). Such a fork is judged as a create is: every
	// grant, the tools included, against the forker's own.
	if a.forkChangesCode(ctx, def, *base) {
		base = nil
		if err := forkerToolsCeiling(ctx, def); err != nil {
			return errResult(fmt.Sprintf("fork: %s", err)), nil
		}
	}
	if err := a.checkCapabilityCeiling(ctx, in.Name, def, base); err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}

	def.normalize()
	defJSON, err := json.Marshal(def)
	if err != nil {
		return errResult(fmt.Sprintf("fork: marshal: %s", err)), nil
	}
	if n, err := definitionSizeForCap(def, defJSON); err != nil {
		return errResult(fmt.Sprintf("fork: measure: %s", err)), nil
	} else if a.MaxDefinitionBytes > 0 && n > a.MaxDefinitionBytes {
		return errResult(fmt.Sprintf("fork: definition (%d bytes, excluding code_body) exceeds max %d", n, a.MaxDefinitionBytes)), nil
	}
	if a.MaxDescriptionBytes > 0 && len(in.Description) > a.MaxDescriptionBytes {
		return errResult(fmt.Sprintf("fork: description (%d bytes) exceeds max %d", len(in.Description), a.MaxDescriptionBytes)), nil
	}
	// A fork keeps its parent's mode, so this catches a fork of a version
	// from before the agent was made no-trace.
	if err := a.admitNoTraceChange(ctx, "fork", tenantID, in.Name, def); err != nil {
		return errResult(err.Error()), nil
	}
	if err := a.admitToolModesChange(ctx, "fork", tenantID, in.Name, def); err != nil {
		return errResult(err.Error()), nil
	}
	if err := a.admitOverrideLockChange(ctx, "fork", tenantID, in.Name, def); err != nil {
		return errResult(err.Error()), nil
	}

	row := store.AgentDefRow{
		DefID:            mintDefID(),
		Name:             in.Name,
		ParentDefID:      parentDefID,
		Definition:       defJSON,
		Description:      in.Description,
		CreatedByAgentID: ident.AgentID,
		ContentSHA256:    signFromMergedDef(in.Name, def),
		TenantID:         tenantID,
		// The FORKER's authority, never the parent's. A fork may change the
		// body, so inheriting the parent's flag would let an agent launder an
		// operator-authored def into an agent-authored one that still carries
		// operator authority.
		OperatorAuthored: tools.IsOperatorPlane(ctx),
		CodeAuthorClass:  codeAuthor,
	}
	if in.Promote != nil && *in.Promote {
		if err := a.memberPromoteGuard(ctx, "fork", tenantID, in.Name); err != nil {
			return errResult(err.Error()), nil
		}
	}
	created, err := a.Store.AgentDefCreate(ctx, row)
	if err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}
	promote := false
	if in.Promote != nil {
		promote = *in.Promote
	}
	if promote {
		if err := a.Store.AgentDefSetActive(ctx, tenantID, in.Name, created.DefID, ident.AgentID, tools.AuthorDefPromoter(ctx), seen); err != nil {
			return newVersionNotActive("fork", created.DefID, err), nil
		}
	}
	resp := rowResponse(created, promote)
	if dropped := removedFromParent(parent.Definition); len(dropped) > 0 {
		resp["removed"] = dropped
		resp["note"] = "the forked version names " + strings.Join(dropped, ", ") + ", which " + config.RemovedIn + " removed; the new version does not carry it (see " + config.MigrationGuide + ")"
	}
	return okJSON(withWarnings(resp, a.egressWarnings(ctx, tenantID, def)))
}

// removedFromParent names what v1.172.0 removed that a forked version's
// definition still holds (RFC GW P15 Q1), in table order: what the fork
// stripped.
func removedFromParent(parentJSON json.RawMessage) []string {
	var base mergedDef
	_ = json.Unmarshal(parentJSON, &base)
	_, tools := config.WithoutRemovedTools(base.Tools)
	fields := config.RemovedFieldsInJSON(parentJSON)
	var out []string
	for _, r := range config.Removals() {
		if slices.Contains(tools, r.Name) || slices.Contains(fields, r.Name) {
			out = append(out, r.Name)
		}
	}
	return out
}

// ---- get / list ----

func (a *AgentDef) execGet(ctx context.Context, policy tools.AgentDefPolicyValue, in agentDefInput) (tools.Result, error) {
	if in.DefID == "" {
		return errResult("get: missing required field: def_id"), nil
	}
	row, err := a.Store.AgentDefGet(ctx, in.DefID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return errResult(fmt.Sprintf("get: def_id %q not found", in.DefID)), nil
		}
		return errResult(fmt.Sprintf("get: %s", err)), nil
	}
	// RFC N: def_id is a global handle but a def is owned by exactly one
	// tenant. checkScopeForName is tenant-blind, so guard here: a caller
	// in tenant T cannot read another tenant's def. Return the SAME opaque
	// not-found a missing def returns — never leak existence/body of a
	// cross-tenant row.
	if !defRowReadable(ctx, row.TenantID) {
		return errResult(fmt.Sprintf("get: def_id %q not found", in.DefID)), nil
	}
	if err := a.checkScopeForName(policy, row.Name, row.DefID); err != nil {
		return errResult(err.Error()), nil
	}
	return okJSON(markSharedTier(ctx, rowResponse(row, false), row.TenantID))
}

func (a *AgentDef) execList(ctx context.Context, policy tools.AgentDefPolicyValue, in agentDefInput) (tools.Result, error) {
	if in.Name == "" {
		return errResult("list: missing required field: name"), nil
	}
	if err := a.checkScopeForName(policy, in.Name, ""); err != nil {
		return errResult(err.Error()), nil
	}
	rows, err := a.Store.AgentDefListByName(ctx, in.Name)
	if err != nil {
		return errResult(fmt.Sprintf("list: %s", err)), nil
	}
	// RFC N: AgentDefListByName returns rows across ALL tenants for a
	// name (names are per-tenant now). Filter to what the caller may read:
	// its own tenant's versions and the shared tier's (defRowReadable).
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		if !defRowReadable(ctx, r.TenantID) {
			continue
		}
		out = append(out, markSharedTier(ctx, rowResponseMap(r), r.TenantID))
	}
	return okJSONCount(map[string]any{"name": in.Name, "versions": out}, len(out))
}

// ---- retire / promote ----

func (a *AgentDef) execRetire(ctx context.Context, policy tools.AgentDefPolicyValue, in agentDefInput) (tools.Result, error) {
	if (in.DefID == "") == (in.Name == "") {
		return errResult("retire: pass exactly one of def_id (one version) or name (every live version of the name)"), nil
	}
	if in.Name != "" {
		return a.execRetireByName(ctx, policy, in)
	}
	if in.Retired == nil {
		return errResult("retire: missing required field: retired (true|false)"), nil
	}
	row, err := a.Store.AgentDefGet(ctx, in.DefID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return errResult(fmt.Sprintf("retire: def_id %q not found", in.DefID)), nil
		}
		return errResult(fmt.Sprintf("retire: %s", err)), nil
	}
	// RFC N: refuse cross-tenant retire. AgentDefSetRetired is a global
	// by-def_id mutation; without this guard a caller in tenant T could
	// retire another tenant's def. Opaque not-found — don't leak existence.
	if !defCallerIsAdmin(ctx) && row.TenantID != tools.RunIdentity(ctx).TenantID {
		return errResult(fmt.Sprintf("retire: def_id %q not found", in.DefID)), nil
	}
	if err := a.checkScopeForName(policy, row.Name, row.DefID); err != nil {
		return errResult(err.Error()), nil
	}
	seen, err := defSeen(ctx, a.Store, store.DefKindAgent, row.TenantID, row.Name)
	if err != nil {
		return errResult(fmt.Sprintf("retire: %s", err)), nil
	}
	// Un-retiring can make the name resolve again, after a team took it for
	// one of its own agents while it did not.
	if !*in.Retired {
		if err := TeamLocalAgentCollision(ctx, a.Store, row.TenantID, row.Name); err != nil {
			return errResult(fmt.Sprintf("retire: %s", err)), nil
		}
		if err := a.admitStoredAgentCode(ctx, "retire", row); err != nil {
			return codeRefusal(ctx, err), nil
		}
	}
	// Retiring the active version clears the pointer, after which a create
	// makes a new one active: a member may not retire (or restore) an
	// operator's version (RFC FY Part B).
	if row.OperatorAuthored && !tools.IsOperatorPlane(ctx) && tools.IsOffRunPlane(ctx) {
		return errResult(fmt.Sprintf("retire: version %q of %q is an operator's; an operator retires it", row.DefID, row.Name)), nil
	}
	if *in.Retired {
		if err := a.guardRetireOfActive(ctx, row); err != nil {
			return errResult(err.Error()), nil
		}
	}
	if err := a.hooksHeldOnRetire(ctx, row, *in.Retired); err != nil {
		return errResult(err.Error()), nil
	}
	if err := a.Store.AgentDefSetRetired(ctx, in.DefID, *in.Retired, seen); err != nil {
		return defWriteFailed("retire", err), nil
	}
	return okJSON(map[string]any{"def_id": in.DefID, "retired": *in.Retired})
}

// execRetireByName retires every live version of in.Name in the caller's
// tenant and clears the name's active pointer, in one store transaction, so
// the name is free for a fresh create. It is held to what retiring each
// version by def_id is held to: the scope gate, the tenant (the run
// identity's, never input — an admin retires in the tenant it acts in), the
// member promote guard on the active version, and the rule that a member's
// off-run call may not retire an operator's version (asked inside the store's
// transaction, so a refusal writes nothing).
//
// A static agent (the operator's config) is refused: it is not in the store,
// it keeps resolving whatever is retired here, and create stays refused over
// its name, so retiring "the agent" would neither stop it nor free the name.
// Its derived versions can still be retired one by one by def_id.
func (a *AgentDef) execRetireByName(ctx context.Context, policy tools.AgentDefPolicyValue, in agentDefInput) (tools.Result, error) {
	if in.Retired != nil && !*in.Retired {
		return errResult("retire: retired: false is taken only with def_id — un-retire one version at a time"), nil
	}
	if err := a.checkScopeForName(policy, in.Name, ""); err != nil {
		return errResult(err.Error()), nil
	}
	if a.staticAgent(in.Name) {
		return errResult(fmt.Sprintf("retire: %q is a static agent from the operator's config and cannot be retired; retire a derived version by def_id", in.Name)), nil
	}
	tenantID := tools.RunIdentity(ctx).TenantID
	seen, err := defSeen(ctx, a.Store, store.DefKindAgent, tenantID, in.Name)
	if err != nil {
		return errResult(fmt.Sprintf("retire: %s", err)), nil
	}
	if active, err := a.Store.AgentDefGetActive(ctx, tenantID, in.Name); err == nil {
		if err := a.guardRetireOfActive(ctx, active); err != nil {
			return errResult(err.Error()), nil
		}
		if err := a.hooksHeldOnRetire(ctx, active, true); err != nil {
			return errResult(err.Error()), nil
		}
	} else if !isNotFound(err) {
		return errResult(fmt.Sprintf("retire: %s", err)), nil
	}
	refuseOperatorAuthored := !tools.IsOperatorPlane(ctx) && tools.IsOffRunPlane(ctx)
	retired, err := a.Store.AgentDefRetireAllByName(ctx, tenantID, in.Name, refuseOperatorAuthored, seen)
	if err != nil {
		if isNotFound(err) {
			return errResult(fmt.Sprintf("retire: agent %q has no live version in your tenant", in.Name)), nil
		}
		return defWriteFailed("retire", err), nil
	}
	return okJSON(map[string]any{"name": in.Name, "retired": retired, "count": len(retired)})
}

func (a *AgentDef) execPromote(ctx context.Context, policy tools.AgentDefPolicyValue, in agentDefInput) (tools.Result, error) {
	if in.DefID == "" {
		return errResult("promote: missing required field: def_id"), nil
	}
	row, err := a.Store.AgentDefGet(ctx, in.DefID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return errResult(fmt.Sprintf("promote: def_id %q not found", in.DefID)), nil
		}
		return errResult(fmt.Sprintf("promote: %s", err)), nil
	}
	// Another tenant's def reads as not found, and before the scope check,
	// whose refusal quotes the def's name. The store's own tenant refusal
	// below would quote the owning tenant.
	if !defCallerIsAdmin(ctx) && row.TenantID != tools.RunIdentity(ctx).TenantID {
		return errResult(fmt.Sprintf("promote: def_id %q not found", in.DefID)), nil
	}
	if err := a.checkScopeForName(policy, row.Name, row.DefID); err != nil {
		return errResult(err.Error()), nil
	}
	ident := tools.RunIdentity(ctx)
	seen, err := defSeen(ctx, a.Store, store.DefKindAgent, ident.TenantID, row.Name)
	if err != nil {
		return errResult(fmt.Sprintf("promote: %s", err)), nil
	}
	// Promoting is what makes a name resolve (a retired lineage's pointer is
	// cleared), so it is held to what create is.
	if err := TeamLocalAgentCollision(ctx, a.Store, ident.TenantID, row.Name); err != nil {
		return errResult(fmt.Sprintf("promote: %s", err)), nil
	}
	var target mergedDef
	if err := json.Unmarshal(row.Definition, &target); err != nil {
		return errResult(fmt.Sprintf("promote: parse definition: %s", err)), nil
	}
	if err := a.admitStoredAgentCode(ctx, "promote", row); err != nil {
		return codeRefusal(ctx, err), nil
	}
	if err := a.admitNoTraceChange(ctx, "promote", ident.TenantID, row.Name, target); err != nil {
		return errResult(err.Error()), nil
	}
	if err := a.admitToolModesChange(ctx, "promote", ident.TenantID, row.Name, target); err != nil {
		return errResult(err.Error()), nil
	}
	if err := a.admitOverrideLockChange(ctx, "promote", ident.TenantID, row.Name, target); err != nil {
		return errResult(err.Error()), nil
	}
	if err := a.memberPromoteGuard(ctx, "promote", ident.TenantID, row.Name); err != nil {
		return errResult(err.Error()), nil
	}
	if err := a.hooksHeldByRow(ctx, "promote", ident.TenantID, row, row.Retired); err != nil {
		return errResult(err.Error()), nil
	}
	// RFC N: promote within the agent's own tenant. AgentDefSetActive
	// refuses when ident.TenantID ≠ row.TenantID, so a caller in tenant T
	// cannot point at (or clobber) another tenant's active pointer — even
	// though def_id is a global handle.
	retired, err := a.setActive(ctx, ident.TenantID, row.Name, row.DefID, ident.AgentID, in.RetireOthers, seen)
	if err != nil {
		return defWriteFailed("promote", err), nil
	}
	resp := map[string]any{"def_id": row.DefID, "name": row.Name, "promoted": true}
	if in.RetireOthers {
		resp["retired_others"] = retired
	}
	return okJSON(resp)
}

// checkRetireOthers refuses retire_others where it cannot mean what it says:
// on an op that moves no pointer, and with promote:false, which would retire
// every runnable version and leave the name with none (RFC HO D6).
func checkRetireOthers(in agentDefInput) error {
	switch in.Op {
	case "create":
		if in.Promote != nil && !*in.Promote {
			return fmt.Errorf("create: retire_others needs the new version promoted; it cannot be used with promote: false")
		}
	case "promote":
	default:
		return fmt.Errorf("%s: retire_others is taken only by create and promote", in.Op)
	}
	return nil
}

// setActive moves the active pointer of (tenantID, name) to defID and, with
// retireOthers, retires every other live version of the name in that tenant
// in the same transaction. It returns the def_ids it retired.
//
// The retirement is held to the retire op's rule that a member's off-run call
// may not retire an operator's version (RFC FY Part B): the store refuses the
// whole call, pointer included, when one would be.
//
// Each caller asks memberPromoteGuard before it writes a version, so a refusal
// writes nothing; the guard is asked again here so that no path to the pointer
// can skip it (RFC HP §3). seen is what the caller took (defSeen) before the
// first of its guards.
func (a *AgentDef) setActive(ctx context.Context, tenantID, name, defID, agentID string, retireOthers bool, seen store.DefSeen) ([]string, error) {
	if err := a.memberPromoteGuard(ctx, "promote", tenantID, name); err != nil {
		return nil, err
	}
	if !retireOthers {
		return nil, a.Store.AgentDefSetActive(ctx, tenantID, name, defID, agentID, tools.AuthorDefPromoter(ctx), seen)
	}
	refuseOperatorAuthored := !tools.IsOperatorPlane(ctx) && tools.IsOffRunPlane(ctx)
	retired, err := a.Store.AgentDefSetActiveRetireOthers(ctx, tenantID, name, defID, agentID, tools.AuthorDefPromoter(ctx), refuseOperatorAuthored, seen)
	if retired == nil && err == nil {
		retired = []string{}
	}
	return retired, err
}

// execVerify answers "is the supplied content_sha256 the hash of the
// currently-active agent definition with this name?" Operators with
// Docker-bundled agents compute the hash of their local source via
// `loomcycle hash agent <path>` and pass it here; matches=false +
// the returned current_sha256 + current_def_id tells them they should
// re-push via `AgentDef set`. matches=true is the no-op signal.
//
// Returns matches=false + empty current_sha256 + empty current_def_id
// when the name doesn't exist at all. Doesn't fall back to the static
// cfg.Agents row — the question is specifically "what's IN THE DB?"
// since that's what loomcycle actually loads from.
func (a *AgentDef) execVerify(ctx context.Context, policy tools.AgentDefPolicyValue, in agentDefInput) (tools.Result, error) {
	if in.Name == "" {
		return errResult("verify: missing required field: name"), nil
	}
	if err := a.checkScopeForName(policy, in.Name, ""); err != nil {
		return errResult(err.Error()), nil
	}
	// RFC N: verify against the agent's own tenant active pointer.
	row, err := a.Store.AgentDefGetActive(ctx, tools.RunIdentity(ctx).TenantID, in.Name)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			// Name not promoted → no deployed version → never matches.
			return okJSON(map[string]any{
				"matches":        false,
				"current_sha256": "",
				"current_def_id": "",
				"version":        0,
				"name":           in.Name,
				"deployed":       false,
			})
		}
		return errResult(fmt.Sprintf("verify: %s", err)), nil
	}
	return okJSON(map[string]any{
		"matches":        in.ContentSHA256 != "" && in.ContentSHA256 == row.ContentSHA256,
		"current_sha256": row.ContentSHA256,
		"current_def_id": row.DefID,
		"version":        row.Version,
		"name":           row.Name,
		"deployed":       true,
	})
}

// ---- helpers ----

// checkScopeForName enforces the agent's agent_def_scopes against a
// proposed (name, def_id) target. Default-deny when policy.Scopes
// is empty. A stored "descendants" grant authorises nothing
// (descendantsRefusal).
func (a *AgentDef) checkScopeForName(policy tools.AgentDefPolicyValue, name, _ string) error {
	if len(policy.Scopes) == 0 {
		return fmt.Errorf("AgentDef tool: agent has no agent_def_scopes (default-deny); add `agent_def_scopes: [...]` to the agent yaml")
	}
	for _, sc := range policy.Scopes {
		switch sc {
		case "any":
			return nil
		case "self":
			if name == policy.SelfName {
				return nil
			}
		default:
			if pat, ok := strings.CutPrefix(sc, "named:"); ok {
				if matchNamedScope(pat, name) {
					return nil
				}
			}
		}
	}
	if err := descendantsRefusal("AgentDef", "agent_def_scopes", policy.Scopes); err != nil {
		return err
	}
	return fmt.Errorf("AgentDef tool: name %q not in this agent's agent_def_scopes (%v)", name, policy.Scopes)
}

// matchNamedScope matches a `named:<pattern>` grant against an agent name.
//
// Agent names are a SEGMENTED path grammar (agents.ValidateName splits on "/"
// and validates each segment), so a grant should be able to speak in segments
// too. Exact match still works; the two wildcards are path-style, familiar from
// gitignore:
//
//	named:sdlc          → sdlc                        (exact, unchanged)
//	named:sdlc/*        → sdlc/review                 but NOT sdlc/review/sec
//	named:sdlc/**       → sdlc/review AND sdlc/review/sec
//	named:sdlc/review/* → sdlc/review/sec only
//
// WHY IT EXISTS. A team-scoped meta-agent authors clones under a `<team>/`
// prefix, and those names do not exist when the grant is written — with exact
// match only, the convention is useless for authority and an operator must
// either enumerate names that do not exist yet or fall back to `any`.
//
// WHY WIDENING THE GATE IS SAFE. A glob only ever expands what an OPERATOR
// explicitly wrote in a def, so it grants nothing an operator could not grant by
// enumeration — it removes the requirement to enumerate the unknowable. And
// ValidateName REFUSES `*` and `?` in a name, so a pattern can never be confused
// for a literal name and no existing name can accidentally match as a glob.
// That property is what makes this a safe addition rather than a new surface.
//
// `*` matches exactly ONE segment, so an operator can grant one level without
// granting the subtree — which a flat prefix match cannot express, and which is
// the whole reason for having two wildcards.
func matchNamedScope(pattern, name string) bool {
	if pattern == name {
		return true
	}
	if !strings.Contains(pattern, "*") {
		return false // exact-only pattern, already compared
	}
	pseg := strings.Split(pattern, "/")
	nseg := strings.Split(name, "/")
	for i, p := range pseg {
		if p == "**" {
			// Matches all REMAINING segments — but at least one, so `sdlc/**`
			// grants the subtree without granting `sdlc` itself. A grant on the
			// parent is `named:sdlc`, and conflating the two would hand out an
			// agent the operator did not name.
			return i < len(nseg) && i == len(pseg)-1
		}
		if i >= len(nseg) {
			return false
		}
		if p != "*" && p != nseg[i] {
			return false
		}
	}
	// Every pattern segment matched; the name must not have more left over, or
	// `sdlc/*` would match `sdlc/review/sec` and silently grant the subtree.
	return len(nseg) == len(pseg)
}

// buildDefinition takes the base definition (parent's JSON for fork;
// the static cfg.Agents entry for create; empty for create-of-new-
// name), applies the overlay, and returns the merged AgentDef.
//
// Immutable + server-set fields (def_id, version, parent_def_id,
// created_*, bootstrapped_from_static) are SILENTLY DROPPED from the
// overlay — the model can supply them; we ignore. The tool layer
// stamps them server-side.
//
// Returns a config.AgentDef shape but as a generic JSON-decodable
// map so the store layer doesn't need the config import.
func (a *AgentDef) buildDefinition(ctx context.Context, name, parentJSON string, overlay json.RawMessage) (mergedDef, error) {
	base := mergedDef{}
	if parentJSON != "" {
		if err := json.Unmarshal([]byte(parentJSON), &base); err != nil {
			return mergedDef{}, fmt.Errorf("parse parent definition: %w", err)
		}
	} else if static, ok := a.Cfg.Agents[name]; ok {
		// Create-with-static-name path is REFUSED in execCreate; this
		// branch handles fork's bootstrap-from-static when there's no
		// parent JSON yet but a static entry exists.
		base = staticToMergedDef(static)
	}
	// What v1.172.0 removed and the forked version still names is stripped
	// (RFC GW P15 Q1): a fork that only inherits it is not refused, and the
	// new version does not carry it on. execFork says what went.
	base.Tools, _ = config.WithoutRemovedTools(base.Tools)

	modesSent := false
	if len(overlay) > 0 {
		ov, err := decodeAgentOverlay(overlay)
		if err != nil {
			return mergedDef{}, err
		}
		// The closed set of {{help:<topic>}} placeholders static agents are
		// held to: a prompt being AUTHORED names only a topic this binary
		// embeds, so an unknown or malformed one is refused rather than stored
		// to render nothing. Here and not in decodeAgentOverlay, which also
		// reads stored team-local bodies on every resolve and restore: a topic
		// a later binary dropped must leave those runnable (the placeholder
		// renders nothing), not refuse them. Both prompt fields, since a run
		// renders whichever it is served.
		for _, f := range [...]struct{ name, text string }{{"system_prompt", ov.SystemPrompt}, {"system_prompt_base", ov.SystemPromptBase}} {
			if err := config.ValidateHelpPlaceholders(f.text); err != nil {
				return mergedDef{}, fmt.Errorf("AgentDef tool: %s: %w", f.name, err)
			}
		}
		modesSent = ov.ToolModes != nil
		// Authoring only, like the help placeholders above: a stored body is
		// read through decodeAgentOverlay on every resolve, and there a
		// removal that names no default tool only fails to remove anything.
		if err := config.ValidateToolRemovals(ov.Tools); err != nil {
			return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
		}
		// Authoring only, like the removals above: a stored definition naming
		// a removed item runs without it (InertToolGrants), while a new
		// request naming one is refused with the line to change (RFC GW P15
		// Q1).
		if err := config.RefuseRemovedAuthoring(ov.Tools, overlay); err != nil {
			return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
		}
		// Authoring only: a stored definition carrying it still loads and is
		// denied by it (descendantsRefusal), so forking it keeps working once
		// the value is replaced.
		if err := refuseDescendantsGrant(ov); err != nil {
			return mergedDef{}, err
		}
		// Judged here, not in decodeAgentOverlay, because it needs the operator's
		// list. Only what this overlay sets is judged: a parent's block naming a
		// model the operator has since dropped must not block an unrelated fork
		// (the tool drops such a name at call time).
		if err := a.Cfg.CheckAgentDecision(ov.Decision); err != nil {
			return mergedDef{}, err
		}
		// Lower-only against the operator's caps: judged here for the same
		// reason, and on the overlay alone — a parent's block the operator has
		// since undercut does not block an unrelated fork, and the run takes
		// the minimum anyway.
		if err := a.Cfg.CheckAgentTranscription(ov.Transcription); err != nil {
			return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
		}
		// The speech cap is lower-only the same way, judged on the overlay
		// alone for the same reason.
		if err := a.Cfg.CheckAgentSpeech(ov.Speech); err != nil {
			return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
		}
		// The media block only narrows, judged on the overlay alone likewise.
		if err := a.Cfg.CheckAgentMedia(ov.Media); err != nil {
			return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
		}
		// A fork can add the override lock and cannot remove it, as it cannot
		// widen its parent's tools: otherwise forking a locked agent would be
		// the way to run it with other settings. The lock comes off where it
		// was put on — the operator's config for a static agent, an operator's
		// create for one defined at runtime. This sees only the parent; the
		// rest of the lineage (an older parent, a promote, a create of the
		// name) is admitOverrideLockChange's.
		// The operator's config counts as well as the parent version: a
		// version forked before the config locked the agent is open on paper,
		// and lookup serves it locked regardless.
		lockedBase := base.AllowOverrides != nil && !*base.AllowOverrides
		if static, ok := a.Cfg.Agents[name]; ok && static.AllowOverrides != nil && !*static.AllowOverrides {
			lockedBase = true
		}
		// The retention mode works the same way: a fork may make an agent
		// no-trace and may not undo it. "default" on an agent that is "none"
		// is the attempt; saying nothing keeps the parent's.
		noTraceBase := base.Retention == retentionmode.None
		if static, ok := a.Cfg.Agents[name]; ok && static.Retention == retentionmode.None {
			noTraceBase = true
		}
		if noTraceBase && ov.Retention == "default" {
			return mergedDef{}, fmt.Errorf("AgentDef tool: a fork cannot set retention to %q on %q, whose runs are no-trace (retention: none); change it in the server config, or have an operator create the agent anew", ov.Retention, name)
		}
		if ov.Retention == "default" {
			ov.Retention = ""
		}
		if lockedBase && ov.AllowOverrides != nil && *ov.AllowOverrides {
			return mergedDef{}, fmt.Errorf("AgentDef tool: a fork cannot set allow_overrides to true on %q, whose definition locks its per-run settings (allow_overrides: false); remove the lock in the server config, or have an operator create the agent anew", name)
		}
		modesBefore := base.ToolModes
		if static, ok := a.Cfg.Agents[name]; ok && len(static.ToolModes) > 0 {
			modesBefore = unionToolModes(modesBefore, static.ToolModes)
		}
		base.applyOverlay(ov)
		if err := forkToolModes(name, base, modesBefore); err != nil {
			return mergedDef{}, err
		}
		// A fork that turns on queue-aware routing over a parent that pins a
		// model: the overlay alone is fine, the result is not.
		if err := config.ValidateAgentRouting(base.Routing, base.Provider, base.Model); err != nil {
			return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
		}
	}
	// On the merged result: a fork may move a code-js agent to a model while
	// its parent's statement_methods ride along unsent.
	if err := config.ValidateStatementMethods(base.Provider, base.StatementMethods); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	// On the merged result: an app grant names only tools and scopes this
	// version holds, a fork's inherited grant included (RFC IO §5).
	cfg := a.Cfg
	if cfg == nil {
		cfg = &config.Config{}
	}
	if err := cfg.CheckAgentWorkspaceApp(base.Workspace, base.Tools, base.MemoryScopes, base.SqlScopes); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	// On the merged result too: a mode this overlay sent names a tool the
	// merged tools grant. A mode it did not send is the parent's, kept even
	// when this fork drops the tool: the mode is one-way (forkToolModes), and
	// pruning it would let a later fork that puts the tool back hold it whole.
	validateModes := config.ValidateToolModeNames
	if modesSent {
		validateModes = func(m map[string]string) error { return config.ValidateToolModes(m, base.Tools) }
	}
	if err := validateModes(base.ToolModes); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	return base, nil
}

// decodeAgentOverlay reads a create/fork overlay and applies the rules that
// judge the overlay alone. It is the one decoder of that shape: AgentDef
// create and fork read through it, and so does a team-local agent's body,
// both when it is authored and each time it is resolved.
func decodeAgentOverlay(overlay json.RawMessage) (mergedDef, error) {
	lifted, err := hooks.LiftToolEntries(overlay)
	if err != nil {
		return mergedDef{}, fmt.Errorf("parse overlay: %w", err)
	}
	var ov mergedDef
	if err := json.Unmarshal(lifted, &ov); err != nil {
		return mergedDef{}, fmt.Errorf("parse overlay: %w", err)
	}
	if err := validateOverlayNamedScopes(ov.AgentDefScopes); err != nil {
		return mergedDef{}, err
	}
	// The closed set operator yaml is held to: an unknown key scope is refused
	// here rather than stored to grant nothing at run time.
	if err := config.ValidateCryptoScopes(ov.CryptoScopes); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	if err := config.ValidateRestoreScopes(ov.RestoreScopes); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	if err := config.ValidateReleaseScopes(ov.ReleaseScopes); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	// The tool names and the mode alone; that each tool is granted is judged
	// on the merged definition (buildDefinition), whose tools a fork may keep.
	if err := config.ValidateToolModeNames(ov.ToolModes); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	if err := config.ValidateGitRemote(ov.GitRemote); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	if err := config.ValidateDocumentSync(ov.DocumentSync); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	if err := config.ValidateSpawn(ov.Spawn); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	if err := config.ValidateAgentWorkspace(ov.Workspace); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	if err := config.ValidateAgentWebhooks(ov.Webhooks); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	// Left as written ("none" or "default") so a fork can tell "say nothing"
	// from "ask for the default"; buildDefinition turns it into the stored
	// form.
	if _, err := retentionmode.Parse(ov.Retention); err != nil {
		return mergedDef{}, err
	}
	if err := config.ValidateEphemeralVolumes(ov.EphemeralVolumes); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	// The same rule operator yaml is held to: a def whose tool_choice
	// could never let a run finish is refused at authoring time.
	if err := ov.ToolChoice.Validate(); err != nil {
		return mergedDef{}, err
	}
	if err := ov.OutputFormat.Validate(); err != nil {
		return mergedDef{}, err
	}
	if err := ov.MemoryRerank.Validate(); err != nil {
		return mergedDef{}, err
	}
	if err := ov.Decision.Validate(); err != nil {
		return mergedDef{}, err
	}
	if err := ov.Transcription.Validate(); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	if err := ov.Speech.Validate(); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	if err := ov.Media.Validate(); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	if err := ov.Telemetry.Validate(); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	if err := ov.PromptCache.Validate(); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	if err := ov.Suggestions.Validate(); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	if err := ov.HistoryPreload.Validate(); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	// The same bounds operator yaml is held to (validateAgents). Only the
	// overlay is judged, so a fork that leaves context alone still passes
	// over a parent stored before this check existed.
	if err := ov.Context.Validate(); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	// Only the overlay is judged: on a fork, applyOverlay lets a pin
	// replace the parent's tier and a tier replace the parent's pin, so
	// the one ambiguous request is naming both at once.
	if err := config.ValidateRoutingMode(ov.Provider, ov.Model, ov.Tier); err != nil {
		return mergedDef{}, err
	}
	if err := config.ValidateAgentRouting(ov.Routing, ov.Provider, ov.Model); err != nil {
		return mergedDef{}, fmt.Errorf("AgentDef tool: %w", err)
	}
	return ov, nil
}

// validateOverlayNamedScopes applies the operator-yaml rule for
// `named:<pattern>` grants to the SUBSTRATE write path, where one agent
// authors another's def.
//
// The two planes have to agree. Operator yaml refuses a bare `named:**` (it
// grants every name at that depth) and a pattern the matcher can never match;
// without the same check here, an operator who learned the rule from a boot
// error finds the runtime path quietly keeping a different one.
//
// It checks only what the CALLER supplied, never what a parent def already
// carried: refusing on an inherited value would brick forking a def that
// predates this rule, and this validates authoring, not history. Scope strings
// that are not `named:` are left alone — widening validation to the whole
// closed set would start refusing typos that today round-trip harmlessly as
// default-deny, which is a separate decision from this one.
func validateOverlayNamedScopes(scopes []string) error {
	for _, sc := range scopes {
		pat, ok := strings.CutPrefix(sc, "named:")
		if !ok {
			continue
		}
		if err := config.ValidateNamedScopePattern(pat); err != nil {
			return fmt.Errorf("agent_def_scopes: %w", err)
		}
	}
	return nil
}

// resolveToolsRoot returns the operator-blessed Tools
// ceiling for a name + parent chain. For names with a static MD,
// that's cfg.Agents[name].Tools — the operator's permanent
// authority. For names that exist only in DB (created via `create`),
// it's the v1 row's Tools (the root of the DB-only lineage).
func (a *AgentDef) resolveToolsRoot(ctx context.Context, name string, parent store.AgentDefRow) ([]string, error) {
	if static, ok := a.Cfg.Agents[name]; ok {
		return static.Tools, nil
	}
	// Walk parent chain to the v1 row. Hard cap at 100 hops as a
	// defense against cyclic / corrupt lineage. If we exhaust the cap
	// without reaching the root (ParentDefID still non-empty), refuse
	// rather than treat the mid-chain row as the ceiling — using a
	// non-root row would silently weaken the Tools security
	// invariant for sufficiently deep or cyclic chains.
	cur := parent
	const maxHops = 100
	reachedRoot := false
	for i := 0; i < maxHops; i++ {
		if cur.ParentDefID == "" {
			reachedRoot = true
			break
		}
		next, err := a.Store.AgentDefGet(ctx, cur.ParentDefID)
		if err != nil {
			return nil, err
		}
		cur = next
	}
	if !reachedRoot {
		return nil, fmt.Errorf("lineage depth exceeds %d hops — possible cycle or corrupt chain for name %q (last def_id walked: %q)", maxHops, name, cur.DefID)
	}
	var rootDef mergedDef
	if err := json.Unmarshal(cur.Definition, &rootDef); err != nil {
		return nil, fmt.Errorf("parse root definition: %w", err)
	}
	return rootDef.Tools, nil
}

// assertToolsSubset returns nil iff every tool in `proposed`
// also appears in `root`. Empty proposed = empty subset = OK (narrowing
// to zero tools is allowed). Empty root = no permitted tools — proposed
// must also be empty.
//
// Wildcard: a root containing "*" accepts any proposed list. Used by
// the substrate-admin HTTP context (substrateAdminCtx) where the
// operator's bearer-auth is the security boundary, not a per-agent
// tools ceiling. Lineage roots (the v1 row's actual tool
// list) never contain "*" — they're real tool names persisted by an
// earlier `create`, so the fork narrowing check at lines 305 / 328
// is unaffected.
func assertToolsSubset(proposed, root []string) error {
	for _, t := range root {
		if t == "*" {
			return nil
		}
	}
	for _, t := range proposed {
		// A resolution-time default tool (Calc) is held by every agent unless
		// its tools remove it, so it is within any ceiling though the ceiling's
		// stored list never names it; a removal the root carries still holds
		// over a fork (execFork's WithRemovals).
		if config.IsResolvedDefaultTool(t) {
			continue
		}
		if !toolCoveredByRoot(t, root) {
			return fmt.Errorf("Tools cannot widen — %q is not in the operator-blessed root %v", t, root)
		}
	}
	return nil
}

// toolGrants is the grants of a tools list, its "-Name" removals left out: a
// removal only narrows, so no tools ceiling has to cover it.
func toolGrants(list []string) []string {
	grants, _ := config.SplitTools(list)
	return grants
}

// toolCoveredByRoot reports whether a single proposed tool entry is within the
// ceiling `root`. It understands the trailing-`*` prefix glob the exposure layer
// (internal/tools/policy) already honors, so a ceiling that grants a whole MCP
// server via `mcp__<server>__*` covers that server's concrete tools AND the same
// (or a narrower) wildcard:
//
//	root entry      covers proposed
//	------------    ---------------------------------------------------
//	*               anything (handled by assertToolsSubset's short-circuit)
//	mcp__slack__*   mcp__slack__send · mcp__slack__* · mcp__slack__x* (prefix)
//	mcp__slack__x   mcp__slack__x only (exact)
//
// A proposed wildcard is covered ONLY when a root entry's prefix is itself a
// prefix of the proposed string — so a broader proposed wildcard (`mcp__*`) is
// NOT covered by a narrower root wildcard (`mcp__slack__*`), and an exact root
// entry never covers a broader proposed wildcard. Both would be widening.
func toolCoveredByRoot(proposed string, root []string) bool {
	for _, r := range root {
		if r == proposed {
			return true // exact match (also covers wildcard == identical wildcard)
		}
		if strings.HasSuffix(r, "*") && strings.HasPrefix(proposed, r[:len(r)-1]) {
			return true // root prefix-glob covers a concrete tool or a narrower wildcard
		}
	}
	return false
}

// bootstrapStatic snapshots the cfg.Agents[name] static MD into a v1
// DB row with bootstrapped_from_static=TRUE. Called by fork when no
// parent exists yet but the name has a static entry. The snapshot is
// the immortal lineage root.
func (a *AgentDef) bootstrapStatic(ctx context.Context, name string, static config.AgentDef) (store.AgentDefRow, error) {
	def := staticToMergedDef(static)
	def.normalize()
	defJSON, err := json.Marshal(def)
	if err != nil {
		return store.AgentDefRow{}, fmt.Errorf("marshal: %w", err)
	}
	ident := tools.RunIdentity(ctx)
	row := store.AgentDefRow{
		DefID:                  mintDefID(),
		Name:                   name,
		Definition:             defJSON,
		Description:            "bootstrapped from static cfg.Agents",
		CreatedByAgentID:       ident.AgentID,
		BootstrappedFromStatic: true,
		ContentSHA256:          signFromMergedDef(name, def),
		// TRUE regardless of who triggered the bootstrap. The body is the
		// operator's own cfg.Agents yaml — an agent forking a static name
		// merely causes the lineage root to be materialised; it did not write
		// it. (The FORK that follows is stamped from its own caller, so an
		// agent still cannot inherit this by forking.)
		OperatorAuthored: true,
		CodeAuthorClass:  bootstrapCodeAuthor(def),
		// RFC N: the bootstrapped lineage root lives in the forking
		// caller's tenant (static cfg.Agents is the shared base; the
		// fork that triggers bootstrap is per-tenant). "" = shared.
		TenantID: ident.TenantID,
	}
	created, err := a.Store.AgentDefCreate(ctx, row)
	if err != nil {
		return store.AgentDefRow{}, err
	}
	return created, nil
}

// mergedDef is the JSON shape stored in agent_defs.definition. It
// mirrors the mutable subset of config.AgentDef — keeps the DB
// layer config-agnostic.
type mergedDef struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// Code is the inline code-js orchestrator source (RFC J). Mirrors
	// config.AgentDef.Code; persisted in agent_defs.definition so a code
	// agent ingests through the substrate with no host filesystem bind.
	// "" = the provider falls back to agent_code/<name>/index.js.
	Code      string `json:"code_body,omitempty"`
	Tier      string `json:"tier,omitempty"`
	Effort    string `json:"effort,omitempty"`
	MaxTokens int    `json:"max_tokens,omitempty"`
	// MaxContextTokens: per-agent context WINDOW (RFC CJ; distinct from MaxTokens,
	// the output cap). Content-identifying, plain int (0 = unset).
	MaxContextTokens int `json:"max_context_tokens,omitempty"`
	// Sampling: per-agent LLM sampling params. Round-trips as the `sampling`
	// object; applyOverlay merges it PER FIELD (a fork that sets only
	// temperature keeps the parent's top_p). Content-identifying (hashed).
	Sampling *config.Sampling `json:"sampling,omitempty"`
	// MemoryRerank: the opt-in listwise search rerank. applyOverlay merges it PER
	// FIELD (a fork that changes only candidates keeps the parent's switch).
	// Content-identifying (hashed). Kept in sync with lookup.SubstrateAgentDef.
	MemoryRerank *config.MemoryRerank `json:"memory_rerank,omitempty"`
	// MemoryUnits: false ignores Document derived search units. An overlay that sets
	// it wins; one that omits it keeps the parent's. Content-identifying.
	MemoryUnits *bool `json:"memory_units,omitempty"`
	// Decision narrows the operator's decision models for this agent. An overlay
	// that sets it REPLACES it whole (its default must be one of its models, so a
	// per-field merge could pair one layer's default with another's list).
	// Content-identifying (hashed). Kept in sync with lookup.SubstrateAgentDef.
	Decision *config.AgentDecision `json:"decision,omitempty"`
	// Routing (RFC EI P4): queue-aware provider/model choice at run start.
	// Content-identifying; an overlay REPLACES it whole. Kept in sync with
	// lookup.SubstrateAgentDef.
	Routing *config.AgentRouting `json:"routing,omitempty"`
	// ToolChoice (RFC DI): whether and which tool the model must call.
	// Content-identifying; an overlay REPLACES it whole (its fields constrain
	// each other, so a per-field merge could mix two layers' intent).
	ToolChoice *config.ToolChoice `json:"tool_choice,omitempty"`
	// OutputFormat (RFC DI): the JSON schema the answer must follow.
	// Content-identifying; an overlay REPLACES it whole.
	OutputFormat *config.OutputFormat `json:"output_format,omitempty"`
	// Compaction: per-agent context-compaction settings. Same PER-FIELD overlay +
	// content-identifying treatment as Sampling.
	Compaction *config.Compaction `json:"compaction,omitempty"`
	// Transcription: the per-agent OCR / speech-to-text block. Same PER-FIELD
	// overlay + content-identifying treatment as Compaction; its caps may only
	// lower the operator's (judged at create/fork by CheckAgentTranscription).
	Transcription *config.AgentTranscription `json:"transcription,omitempty"`
	// Speech: the per-agent text-to-speech block. Same PER-FIELD overlay +
	// content-identifying treatment as Transcription; its cap may only lower
	// the operator's (judged at create/fork by CheckAgentSpeech).
	Speech *config.AgentSpeech `json:"speech,omitempty"`
	// Media narrows the operator's media profiles and caps for this agent. An
	// overlay that sets it REPLACES it whole, as Decision's does: its defaults
	// must be among its profiles. Content-identifying.
	Media *config.AgentMedia `json:"media,omitempty"`
	// Telemetry: the per-agent `telemetry:` block (RFC GG P3). Same PER-FIELD
	// overlay + content-identifying treatment as Speech; its one value,
	// content_capture: never, only takes capture away, so a fork may add it
	// and no overlay can remove it.
	Telemetry *config.AgentTelemetry `json:"telemetry,omitempty"`
	// HistoryPreload: the per-agent `history_preload:` block (RFC HE F3).
	// PER-FIELD overlay + content-identifying, like Telemetry — except that an
	// empty block is set, not absent: `{}` turns the preload on.
	HistoryPreload *config.HistoryPreload `json:"history_preload,omitempty"`
	// PromptCache: the per-agent `prompt_cache:` block (RFC IL §3.5). PER-FIELD
	// overlay like Sampling, but NOT content-identifying (RFC IL Q7: it changes
	// cost, not output), so it is in unhashedCapabilityTags. Kept in sync with
	// lookup.SubstrateAgentDef.
	PromptCache *config.PromptCache `json:"prompt_cache,omitempty"`
	// Suggestions: the per-agent `suggestions:` block (RFC IS §4.1). PER-FIELD
	// overlay like Sampling, and like PromptCache NOT content-identifying (it
	// adds a call after a turn, it does not change the turn), so it is in
	// unhashedCapabilityTags. Kept in sync with lookup.SubstrateAgentDef.
	Suggestions *config.Suggestions `json:"suggestions,omitempty"`
	// Context: per-agent layered-context / retention block (RFC CR). Same
	// PER-FIELD overlay + content-identifying treatment as Compaction; also
	// inherited down the spawn tree.
	Context *config.Context `json:"context,omitempty"`
	// MaxIterations caps the loop at N provider calls before
	// terminating with stop_reason="max_iterations". 0 = use the
	// loop default (16). Set higher for discovery-style forks
	// whose workflow is intrinsically iterative — same knob the
	// yaml frontmatter exposes via PR #168's `max_iterations` field.
	MaxIterations int `json:"max_iterations,omitempty"`
	// UnboundedIterations lifts the MaxIterations soft-cap for an LLM agent
	// (interactive / terminal runs; the 1<<20 backstop still applies).
	// Mirrors config.AgentDef.UnboundedIterations.
	UnboundedIterations bool `json:"unbounded_iterations,omitempty"`
	// MaxConcurrentChildren caps how many sub-agents this agent may
	// spawn in parallel via Agent.parallel_spawn (v0.11.8+). Zero =
	// use the runtime default (DefaultMaxConcurrentChildren = 4).
	// Sequential Agent.spawn calls are unaffected; the cap only
	// applies to a single parallel_spawn op's `spawns` array.
	MaxConcurrentChildren int `json:"max_concurrent_children,omitempty"`
	// RunTimeoutSeconds is the per-agent code-js wall-clock budget (RFC J),
	// overriding the global default. 0 = global. See config.AgentDef.
	RunTimeoutSeconds int    `json:"run_timeout_seconds,omitempty"`
	SystemPrompt      string `json:"system_prompt,omitempty"`
	// SystemPromptBase is the pre-skill-bake snapshot of SystemPrompt.
	// Persisted alongside SystemPrompt so the v0.8.22 SkillDef per-run
	// resolver (`resolveSkillBodiesForRun` in api/http/server.go) can
	// rebuild the effective prompt from this base + each skill body
	// when DB-active SkillDef rows shadow the static body.
	//
	// For statically-yaml-defined agents, `resolveSkills` sets this at
	// config-load. For agents persisted via `AgentDef.create` /
	// `AgentDef.fork`, `normalize()` below copies SystemPrompt into it
	// when not explicitly supplied. The read-side
	// `lookup.NormalizeAgentDef` is defense-in-depth for legacy rows
	// that pre-date this field. See PR #186 for the production bug.
	SystemPromptBase string                            `json:"system_prompt_base,omitempty"`
	Tools            []string                          `json:"tools,omitempty"`
	Skills           []string                          `json:"skills,omitempty"`
	Providers        []string                          `json:"providers,omitempty"`
	SearchProviders  []string                          `json:"search_providers,omitempty"`
	Models           map[string][]config.TierCandidate `json:"models,omitempty"`
	MemoryScopes     []string                          `json:"memory_scopes,omitempty"`
	MemoryQuotaBytes int                               `json:"memory_quota_bytes,omitempty"`
	// SqlScopes / SqlQuotaBytes / HistoryScope / Volumes are capability gates
	// that were missing from this overlay entirely, so any fork of an agent
	// using them was born DEFAULT-DENY and `bootstrapped_from_static` dropped
	// them too — the same class as the F40 *_def_scopes gap. Threaded exactly
	// like MemoryScopes / MemoryQuotaBytes; kept in sync with
	// lookup.SubstrateAgentDef (the drift test pins it), and a capability drift
	// test now pins that no future gate on config.AgentDef falls out again.
	//
	// SqlScopes / SqlQuotaBytes / HistoryScope are content-identifying (direct
	// siblings of the already-hashed MemoryScopes / MemoryQuotaBytes). Volumes
	// is NOT, for BYTE-STABILITY: static agents declaring `volumes:` already
	// exist and AgentContent is built from static yaml too, so hashing it would
	// re-hash every one of them and invalidate recorded verify-or-fork hashes
	// with no migration path — the same reason the F40 *_def_scopes gates are
	// excluded. See the rationale on agents.AgentContent, and
	// unhashedCapabilityTags below for the dedup collision that exclusion opens.
	SqlScopes     []string `json:"sql_scopes,omitempty"`
	SqlQuotaBytes int      `json:"sql_quota_bytes,omitempty"`
	HistoryScope  []string `json:"history_scope,omitempty"`
	Volumes       []string `json:"volumes,omitempty"`
	// MemoryBackend mirrors config.AgentDef.MemoryBackend — the named
	// memory backend this agent routes through. "" = operator default.
	// RFC I MR-3b.
	MemoryBackend string `json:"memory_backend,omitempty"`
	// CoreBlocks / InheritCoreBlocks / MemoryInjectMaxTokens / MemoryProtocol
	// mirror config.AgentDef (RFC BL P1 core memory blocks). Content-identifying
	// (hashed via signFromMergedDef → agents.AgentContent). Kept in sync with
	// lookup.SubstrateAgentDef — the drift test pins parity.
	CoreBlocks            []config.CoreBlock `json:"core_blocks,omitempty"`
	InheritCoreBlocks     bool               `json:"inherit_core_blocks,omitempty"`
	MemoryInjectMaxTokens int                `json:"memory_inject_max_tokens,omitempty"`
	InjectToolGuide       bool               `json:"inject_tool_guide,omitempty"` // auto tool-guide/capabilities injection; content-identifying
	Internal              bool               `json:"internal,omitempty"`          // maintenance plumbing; content-identifying
	MemoryProtocol        bool               `json:"memory_protocol,omitempty"`
	MemoryConsolidation   bool               `json:"memory_consolidation,omitempty"` // RFC BL P2 grant; content-identifying
	RecallIncludeTurns    bool               `json:"recall_include_turns,omitempty"` // RFC DF grant; content-identifying
	RecallAttachTraces    bool               `json:"recall_attach_traces,omitempty"` // question-anchored grant; content-identifying
	MemoryIndexMaxBytes   int                `json:"memory_index_max_bytes,omitempty"`
	MemoryRoots           string             `json:"memory_roots,omitempty"`
	Description           string             `json:"description,omitempty"`
	// RetryAttempts mirrors config.AgentDef.RetryAttempts — same-
	// provider retry budget override. *int so the substrate-write
	// path can persist an explicit 0 ("force no retries") as
	// distinct from "field not set" (use the tier default).
	// Without the pointer, AgentDef.create/fork on a high-stakes
	// agent would silently strip the static yaml's "force 0".
	RetryAttempts *int `json:"retry_attempts,omitempty"`
	// Channels / EvaluationScopes / Interruption mirror config.AgentDef so an
	// agent authored over MCP/HTTP (agentdef create/fork) can be a COMPLETE
	// interactive/multi-agent agent, not just tool-bearing (F14). Kept in sync
	// with lookup.SubstrateAgentDef (the drift test pins it).
	Channels         config.AgentChannelACL      `json:"channels,omitempty"`
	EvaluationScopes []string                    `json:"evaluation_scopes,omitempty"`
	Interruption     config.AgentInterruptionACL `json:"interruption,omitempty"`
	// CryptoScopes is the Crypto tool's key-scope grant
	// (config.AgentDef.CryptoScopes). Authority, not content: excluded from
	// content_sha256 like the *_def_scopes gates below, held to the author's
	// own grant by ceilCrypto, and a fork that does not send it keeps its
	// parent's.
	CryptoScopes []string `json:"crypto_scopes,omitempty"`
	// RestoreScopes is the Document restore grant (config.AgentDef.RestoreScopes,
	// RFC HW). Authority, not content: excluded from content_sha256, held to the
	// author's own grant by ceilRestore, and a fork that does not send it keeps
	// its parent's.
	RestoreScopes []string `json:"restore_scopes,omitempty"`
	// ReleaseScopes is the Document release grant (config.AgentDef.ReleaseScopes,
	// RFC IB). Authority, not content: excluded from content_sha256, held to the
	// author's own grant by ceilRelease, and a fork that does not send it keeps
	// its parent's.
	ReleaseScopes []string `json:"release_scopes,omitempty"`
	// ToolModes narrows a granted tool to its read operations
	// (config.AgentDef.ToolModes, RFC GL). Authority, not content: excluded
	// from content_sha256 like crypto_scopes, so every existing row's hash is
	// unchanged. Sent, it replaces the parent's map; a fork that does not send
	// it keeps its parent's. A fork may add a read mode and may not remove one
	// (forkToolModes), as with retention: none and the allow_overrides lock.
	ToolModes map[string]string `json:"tool_modes,omitempty"`
	// GitRemote is the Git tool's network grant (config.AgentDef.GitRemote,
	// RFC FB). Absent and [] both mean none, so a plain omitempty list is
	// enough. Authority, not content: excluded from content_sha256, held to
	// the author's own grant by ceilGitRemote, and a fork that does not send
	// it keeps its parent's.
	GitRemote []string `json:"git_remote,omitempty"`
	// DocumentSync is the Document sync grant (config.AgentDef.DocumentSync,
	// RFC IC). Absent and [] both mean none. Authority, not content: excluded
	// from content_sha256, held to the author's own grant by ceilDocumentSync,
	// and a fork that does not send it keeps its parent's.
	DocumentSync []string `json:"document_sync,omitempty"`
	// Workspace is the workspace grant (config.AgentDef.Workspace, RFC GW).
	// nil grants nothing. Authority, not content: excluded from
	// content_sha256, held to the author's own grant by ceilWorkspace, and a
	// fork that does not send it keeps its parent's.
	Workspace *config.AgentWorkspace `json:"workspace,omitempty"`
	// Webhooks names the outbound webhooks the agent's Webhook tool may call
	// (config.AgentDef.Webhooks, RFC HX D7). Absent and [] both mean none.
	// Authority, not content: excluded from content_sha256, held to the
	// author's own grant by ceilWebhooks, and a fork that does not send it
	// keeps its parent's.
	Webhooks []string `json:"webhooks,omitempty"`
	// StatementMethods is which methods a code-js agent may stamp on the
	// relations it writes (config.AgentDef.StatementMethods). Absent and []
	// both mean none. Authority, not content: excluded from content_sha256,
	// held by ceilStatementMethods, and a fork that does not send it keeps
	// its parent's.
	StatementMethods []string `json:"statement_methods,omitempty"`
	// Spawn is which agents the Agent tool may start
	// (config.AgentDef.Spawn, RFC HV). A pointer, because unset (any child)
	// and [] (none) differ; SpawnList writes a nil list as []. Authority, not
	// content: excluded from content_sha256, and a fork that does not send it
	// keeps its parent's.
	Spawn *config.SpawnList `json:"spawn,omitempty"`
	// The *_def_scopes capability gates (F40) — the substrate-def slice of the
	// F14 closure. Without these a runtime-authored meta-agent (one that
	// forks/promotes/schedules other agents) comes back default-deny and can't
	// author anything. NOT part of content_sha256 (the *Scopes ACLs are
	// deliberately excluded from agents.AgentContent — authority, not content).
	// (The SkillDef def-scope gate was removed in RFC BA — skill authoring is
	// governed by the unified `skills:` pattern allowlist, not a def-scope gate.)
	AgentDefScopes         []string `json:"agent_def_scopes,omitempty"`
	ScheduleDefScopes      []string `json:"schedule_def_scopes,omitempty"`
	A2AServerCardDefScopes []string `json:"a2a_server_card_def_scopes,omitempty"`
	A2AAgentDefScopes      []string `json:"a2a_agent_def_scopes,omitempty"`
	// VolumeDefScopes is the RFC AH Phase 2a slice of the F40 closure —
	// without it a runtime-authored ensemble launcher that provisions
	// dynamic volumes comes back default-deny on reload. Same exclusion
	// from content_sha256 (authority, not content).
	VolumeDefScopes []string `json:"volume_def_scopes,omitempty"`
	// DesignDefScopes (RFC HM Amendment 4 §A4.9): which stored design systems
	// of its tenant the agent may write. Authority, not content: excluded from
	// content_sha256 like the gates above.
	DesignDefScopes []string `json:"design_def_scopes,omitempty"`
	// AllowOverrides: false locks the agent's per-run overrides for every
	// caller (config.AgentDef.AllowOverrides). Authority, not content, so it
	// is excluded from content_sha256 like the gates above. A fork that does
	// not send it keeps its parent's.
	AllowOverrides *bool `json:"allow_overrides,omitempty"`
	// EphemeralVolumes: "ro" makes the run's ephemeral volumes read-only for
	// the agent and its children (config.AgentDef.EphemeralVolumes).
	// Authority, not content, so it is excluded from content_sha256. A fork
	// that does not send it keeps its parent's, and none can clear it: the
	// only value is "ro".
	EphemeralVolumes string `json:"ephemeral_volumes,omitempty"`
	// Retention: "none" makes the agent's runs no-trace
	// (config.AgentDef.Retention). Authority, not content: excluded from
	// content_sha256. A fork that does not send it keeps its parent's, and
	// cannot loosen it.
	Retention string `json:"retention,omitempty"`
	// Hooks / ToolHooks: the agent's hooks (see config.AgentDef). Content — part
	// of content_sha256 — and carried through fork like any other field.
	Hooks     hooks.EventHooks `json:"hooks,omitempty"`
	ToolHooks hooks.ToolHooks  `json:"tool_hooks,omitempty"`
}

func (d *mergedDef) applyOverlay(ov mergedDef) {
	// Routing is ONE choice — a provider/model pin or a tier — so setting one
	// mode clears the parent's other. Without this a fork could never leave a
	// tier: the pin was added beside it, the tier still won at resolution, and
	// its cascade kept falling back to providers the author meant to leave.
	// `providers` / `models` are not cleared: as in yaml they are not a
	// routing mode — they shape the tier's cascade and bound what a per-run
	// override may name — so a later fork back to a tier finds them where the
	// author left them.
	if ov.Provider != "" || ov.Model != "" {
		d.Tier = ""
		// Queue-aware routing chooses among a tier's candidates; a pin has
		// one. The overlay's own routing block, if any, is applied below.
		d.Routing = nil
	}
	if ov.Tier != "" {
		d.Provider, d.Model = "", ""
	}
	if ov.Provider != "" {
		d.Provider = ov.Provider
	}
	if ov.Model != "" {
		d.Model = ov.Model
	}
	if ov.Code != "" {
		d.Code = ov.Code
	}
	if ov.Tier != "" {
		d.Tier = ov.Tier
	}
	if ov.Effort != "" {
		d.Effort = ov.Effort
	}
	// Sampling merges PER FIELD: a fork that sets only temperature keeps the
	// parent's top_p (MergeSampling overlays non-nil fields onto the base).
	if !ov.Sampling.IsZero() {
		d.Sampling = config.MergeSampling(d.Sampling, ov.Sampling)
	}
	// Routing is replaced WHOLE when the overlay sets it.
	if ov.Routing != nil {
		d.Routing = ov.Routing.Clone()
	}
	// ToolChoice is replaced WHOLE when the overlay sets it (MergeToolChoice).
	if ov.ToolChoice != nil {
		d.ToolChoice = config.MergeToolChoice(d.ToolChoice, ov.ToolChoice)
	}
	if ov.OutputFormat != nil {
		d.OutputFormat = config.MergeOutputFormat(d.OutputFormat, ov.OutputFormat)
	}
	// Compaction merges PER FIELD, same as Sampling.
	if !ov.Compaction.IsZero() {
		d.Compaction = config.MergeCompaction(d.Compaction, ov.Compaction)
	}
	// Transcription merges PER FIELD, same as Compaction.
	if !ov.Transcription.IsZero() {
		d.Transcription = config.MergeAgentTranscription(d.Transcription, ov.Transcription)
	}
	// Speech merges PER FIELD, same as Transcription.
	if !ov.Speech.IsZero() {
		d.Speech = config.MergeAgentSpeech(d.Speech, ov.Speech)
	}
	if !ov.Media.IsZero() {
		d.Media = ov.Media.Clone()
	}
	// Telemetry merges PER FIELD, same as Speech.
	if !ov.Telemetry.IsZero() {
		d.Telemetry = config.MergeAgentTelemetry(d.Telemetry, ov.Telemetry)
	}
	if ov.HistoryPreload != nil {
		d.HistoryPreload = config.MergeHistoryPreload(d.HistoryPreload, ov.HistoryPreload)
	}
	// PromptCache merges PER FIELD, same as Sampling.
	if !ov.PromptCache.IsZero() {
		d.PromptCache = config.MergePromptCache(d.PromptCache, ov.PromptCache)
	}
	// Suggestions merges PER FIELD, same as Sampling.
	if !ov.Suggestions.IsZero() {
		d.Suggestions = config.MergeSuggestions(d.Suggestions, ov.Suggestions)
	}
	// Context merges PER FIELD, same as Compaction.
	if !ov.Context.IsZero() {
		d.Context = config.MergeContext(d.Context, ov.Context)
	}
	if ov.MaxTokens != 0 {
		d.MaxTokens = ov.MaxTokens
	}
	if ov.MaxContextTokens != 0 {
		d.MaxContextTokens = ov.MaxContextTokens
	}
	if ov.MaxIterations != 0 {
		d.MaxIterations = ov.MaxIterations
	}
	// Bool overlay: a fork can ENABLE unbounded iterations; omitting the
	// field inherits the parent's value (a fork can't flip it back to false —
	// author a new def for that, same limitation as other bool overlays).
	if ov.UnboundedIterations {
		d.UnboundedIterations = true
	}
	if ov.MaxConcurrentChildren != 0 {
		d.MaxConcurrentChildren = ov.MaxConcurrentChildren
	}
	if ov.RunTimeoutSeconds != 0 {
		d.RunTimeoutSeconds = ov.RunTimeoutSeconds
	}
	if ov.SystemPrompt != "" {
		d.SystemPrompt = ov.SystemPrompt
		// The base belongs to the prompt it was taken from. Kept, a fork
		// would store its parent's old prompt; normalize() fills it again.
		d.SystemPromptBase = ""
	}
	if ov.SystemPromptBase != "" {
		d.SystemPromptBase = ov.SystemPromptBase
	}
	if ov.Tools != nil {
		d.Tools = ov.Tools
	}
	if ov.Skills != nil {
		d.Skills = ov.Skills
	}
	if ov.Providers != nil {
		d.Providers = ov.Providers
	}
	if ov.SearchProviders != nil {
		d.SearchProviders = ov.SearchProviders
	}
	if ov.Models != nil {
		d.Models = ov.Models
	}
	if ov.MemoryScopes != nil {
		d.MemoryScopes = ov.MemoryScopes
	}
	if ov.MemoryQuotaBytes != 0 {
		d.MemoryQuotaBytes = ov.MemoryQuotaBytes
	}
	// Capability gates: slice-set-if-supplied / int-set-if-nonzero, the same
	// idiom as MemoryScopes / MemoryQuotaBytes. Overlays build up; they don't
	// blank (author a fresh def to revoke).
	if ov.SqlScopes != nil {
		d.SqlScopes = ov.SqlScopes
	}
	if ov.SqlQuotaBytes != 0 {
		d.SqlQuotaBytes = ov.SqlQuotaBytes
	}
	if ov.HistoryScope != nil {
		d.HistoryScope = ov.HistoryScope
	}
	if ov.Volumes != nil {
		d.Volumes = ov.Volumes
	}
	if ov.MemoryBackend != "" {
		d.MemoryBackend = ov.MemoryBackend
	}
	// RFC BL P1: core-blocks overlay. A non-nil slice replaces (like Tools);
	// the bools build up (a fork can enable, not blank — same idiom as
	// UnboundedIterations); the int overlays when non-zero.
	if ov.CoreBlocks != nil {
		d.CoreBlocks = ov.CoreBlocks
	}
	if ov.InheritCoreBlocks {
		d.InheritCoreBlocks = true
	}
	if ov.MemoryInjectMaxTokens != 0 {
		d.MemoryInjectMaxTokens = ov.MemoryInjectMaxTokens
	}
	if ov.InjectToolGuide {
		d.InjectToolGuide = true
	}
	if ov.Internal {
		d.Internal = true
	}
	if ov.MemoryProtocol {
		d.MemoryProtocol = true
	}
	if ov.MemoryConsolidation {
		d.MemoryConsolidation = true
	}
	if ov.RecallAttachTraces {
		d.RecallAttachTraces = true
	}
	if !ov.MemoryRerank.IsZero() {
		d.MemoryRerank = config.MergeMemoryRerank(d.MemoryRerank, ov.MemoryRerank)
	}
	if ov.MemoryUnits != nil {
		v := *ov.MemoryUnits
		d.MemoryUnits = &v
	}
	if !ov.Decision.IsZero() {
		d.Decision = ov.Decision.Clone()
	}
	if ov.RecallIncludeTurns {
		d.RecallIncludeTurns = true
	}
	if ov.MemoryIndexMaxBytes != 0 {
		d.MemoryIndexMaxBytes = ov.MemoryIndexMaxBytes
	}
	if ov.MemoryRoots != "" {
		d.MemoryRoots = ov.MemoryRoots
	}
	if ov.Description != "" {
		d.Description = ov.Description
	}
	if ov.RetryAttempts != nil {
		d.RetryAttempts = ov.RetryAttempts
	}
	// Channel ACL: a non-nil publish, subscribe or listen list signals "set".
	if ov.Channels.Publish != nil || ov.Channels.Subscribe != nil || ov.Channels.Listen != nil {
		d.Channels = ov.Channels
	}
	if ov.EvaluationScopes != nil {
		d.EvaluationScopes = ov.EvaluationScopes
	}
	if ov.CryptoScopes != nil {
		d.CryptoScopes = ov.CryptoScopes
	}
	if ov.RestoreScopes != nil {
		d.RestoreScopes = ov.RestoreScopes
	}
	if ov.ReleaseScopes != nil {
		d.ReleaseScopes = ov.ReleaseScopes
	}
	if ov.ToolModes != nil {
		d.ToolModes = ov.ToolModes
	}
	if ov.GitRemote != nil {
		d.GitRemote = ov.GitRemote
	}
	if ov.DocumentSync != nil {
		d.DocumentSync = ov.DocumentSync
	}
	if ov.Workspace != nil {
		d.Workspace = ov.Workspace.Clone()
	}
	if ov.Webhooks != nil {
		d.Webhooks = ov.Webhooks
	}
	if ov.StatementMethods != nil {
		d.StatementMethods = ov.StatementMethods
	}
	if ov.Spawn != nil {
		d.Spawn = config.CloneSpawn(ov.Spawn)
	}
	// Interruption: any non-zero field signals the operator set the block
	// (Enabled true, or kinds/max_pending supplied). A fork that wants to
	// DISABLE an inherited interruption block is an edge the create path
	// doesn't need — overlays build up, they don't blank.
	if ov.Interruption.Enabled || len(ov.Interruption.Kinds) > 0 || ov.Interruption.MaxPending != 0 {
		d.Interruption = ov.Interruption
	}
	// *_def_scopes capability gates (F40): slice-set-if-supplied, same idiom as
	// EvaluationScopes — overlays build up, they don't blank.
	if ov.AgentDefScopes != nil {
		d.AgentDefScopes = ov.AgentDefScopes
	}
	if ov.ScheduleDefScopes != nil {
		d.ScheduleDefScopes = ov.ScheduleDefScopes
	}
	if ov.A2AServerCardDefScopes != nil {
		d.A2AServerCardDefScopes = ov.A2AServerCardDefScopes
	}
	if ov.A2AAgentDefScopes != nil {
		d.A2AAgentDefScopes = ov.A2AAgentDefScopes
	}
	if ov.VolumeDefScopes != nil {
		d.VolumeDefScopes = ov.VolumeDefScopes
	}
	if ov.DesignDefScopes != nil {
		d.DesignDefScopes = ov.DesignDefScopes
	}
	if ov.AllowOverrides != nil {
		v := *ov.AllowOverrides
		d.AllowOverrides = &v
	}
	if ov.EphemeralVolumes != "" {
		d.EphemeralVolumes = ov.EphemeralVolumes
	}
	if ov.Retention != "" {
		d.Retention = ov.Retention
	}
	if ov.Hooks != nil {
		d.Hooks = ov.Hooks
	}
	if ov.ToolHooks != nil {
		d.ToolHooks = ov.ToolHooks
	}
}

// normalize fills derived fields that the static config-load path
// applies via `resolveSkills` but the substrate write path would
// otherwise skip. Called at every write site (execCreate / execFork /
// bootstrapStatic) right before json.Marshal so persisted rows match
// what `cfg.Agents[name]` would have looked like after boot
// normalization for the same content.
//
// Today the only field this fills is SystemPromptBase — see the field
// doc on the struct. Future static-path normalizers added to
// resolveSkills should grow a sibling assignment here.
//
// The read-side `lookup.NormalizeAgentDef` does the same work
// defensively for legacy rows that pre-date this method; together,
// the read + write normalizers form belt-and-suspenders against the
// drift PR #186 fixed.
func (d *mergedDef) normalize() {
	if d.SystemPromptBase == "" {
		d.SystemPromptBase = d.SystemPrompt
	}
}

// unhashedCapabilityTags are the mergedDef fields that agents.AgentContent
// deliberately EXCLUDES from content_sha256 — authority and operational knobs
// kept out of the hash for byte-stability (see the rationale there).
//
// That exclusion opens a dedup collision: `create` returns the ACTIVE row
// unchanged when content_sha256 matches, so a create that changes ONLY these
// fields would hand the caller back the OLD definition — silently leaving a
// filesystem trust boundary (`volumes`) or an authoring grant where it was.
// The dedup probe therefore compares these fields explicitly on top of the
// hash. A drift test pins this list to exactly (mergedDef ∖ AgentContent), so
// a future unhashed field cannot silently reopen the collision.
var unhashedCapabilityTags = []string{
	"allow_overrides",
	"crypto_scopes",
	"ephemeral_volumes",
	"git_remote",    // RFC FB: the Git tool's network grant is authority, not content
	"prompt_cache",  // RFC IL Q7: what the provider caches changes cost, not output
	"suggestions",   // RFC IS: a suggestion call after a turn changes cost, not output
	"document_sync", // RFC IC: the Document sync grant is authority, not content
	"restore_scopes",
	"release_scopes", // RFC IB: the document release grant is authority, not content
	"retention",
	"a2a_agent_def_scopes",
	"a2a_server_card_def_scopes",
	"agent_def_scopes",
	"design_def_scopes", // RFC HM A4 §A4.9: the stored-design write grant is authority, not content
	"retry_attempts",
	"run_timeout_seconds",
	"schedule_def_scopes",
	"skills",            // the skills: pattern allowlist is authority, not content
	"spawn",             // RFC HV: which agents the Agent tool may start is authority, not content
	"statement_methods", // which relation methods a code-js agent may stamp: authority, not content
	"system_prompt_base",
	"tool_modes", // RFC GL: a read-only tool grant is authority, not content
	"volume_def_scopes",
	"volumes",
	"webhooks",  // RFC HX D7: the outbound webhook grant is authority, not content
	"workspace", // RFC GW: the workspace grant is authority, not content
}

// unhashedCapabilityFieldsMatch reports whether two definitions agree on every
// field the content hash ignores. `stored` is the persisted definition JSON of
// the active row; `incoming` is the normalized mergedDef about to be written.
//
// Both sides are compared through their JSON encoding, which is what makes the
// nil-vs-empty case correct for free: these fields are `omitempty` slices, so
// an absent slice and an explicit `[]` both encode to "key missing" and
// compare equal. Each present value is compared as decoded JSON, not as bytes:
// Postgres stores the definition as jsonb, which hands it back re-spaced and
// with object keys re-ordered, so a byte comparison never matched there and
// every idempotent create minted a new identical version. Comparison is
// order-SENSITIVE for slices,
// matching the hashed path (agents.TestSign_OrderPreservedInArrays pins that
// reordering `tools` changes the hash, so reordering an authority list should
// count as a change here too).
//
// A stored definition that will not parse returns false: mint a new version
// rather than dedup against a row whose capabilities cannot be verified.
func unhashedCapabilityFieldsMatch(stored json.RawMessage, incoming mergedDef) bool {
	var storedFields map[string]json.RawMessage
	if err := json.Unmarshal(stored, &storedFields); err != nil {
		return false
	}
	incomingJSON, err := json.Marshal(incoming)
	if err != nil {
		return false
	}
	var incomingFields map[string]json.RawMessage
	if err := json.Unmarshal(incomingJSON, &incomingFields); err != nil {
		return false
	}
	for _, tag := range unhashedCapabilityTags {
		if !sameJSONValue(storedFields[tag], incomingFields[tag]) {
			return false
		}
	}
	// A stored row that still holds a removed field (shell_credentials, RFC
	// GW P15) is not the clean definition being written: mint a new version
	// rather than hand back the old row, whose runs carry a removed notice.
	for _, r := range config.Removals() {
		if _, held := storedFields[r.Name]; held && r.Kind == config.RemovedKindField {
			return false
		}
	}
	return true
}

// sameJSONValue reports whether two JSON values are equal regardless of
// whitespace and object key order. A nil side is a field the object did not
// hold: it equals only another absent field, never a present JSON null. A
// value that will not parse equals nothing.
func sameJSONValue(a, b json.RawMessage) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ca, err := canonicalJSONValue(a)
	if err != nil {
		return false
	}
	cb, err := canonicalJSONValue(b)
	if err != nil {
		return false
	}
	return bytes.Equal(ca, cb)
}

// canonicalJSONValue re-encodes one JSON value with sorted object keys and no
// insignificant whitespace. UseNumber keeps each number's literal text, so no
// value is rounded through float64 on the way.
func canonicalJSONValue(raw json.RawMessage) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("trailing data after JSON value")
	}
	return json.Marshal(v)
}

func staticToMergedDef(s config.AgentDef) mergedDef {
	return mergedDef{
		Provider:              s.Provider,
		Model:                 s.Model,
		Code:                  s.Code,
		Tier:                  s.Tier,
		Effort:                s.Effort,
		Sampling:              s.Sampling.Clone(),
		Routing:               s.Routing.Clone(),
		ToolChoice:            s.ToolChoice.Clone(),
		OutputFormat:          s.OutputFormat.Clone(),
		Compaction:            s.Compaction.Clone(),
		Transcription:         s.Transcription.Clone(),
		Speech:                s.Speech.Clone(),
		Media:                 s.Media.Clone(),
		Telemetry:             s.Telemetry.Clone(),
		HistoryPreload:        s.HistoryPreload.Clone(),
		PromptCache:           s.PromptCache.Clone(),
		Suggestions:           s.Suggestions.Clone(),
		Context:               s.Context.Clone(),
		MaxTokens:             s.MaxTokens,
		MaxContextTokens:      s.MaxContextTokens,
		MaxIterations:         s.MaxIterations,
		UnboundedIterations:   s.UnboundedIterations,
		MaxConcurrentChildren: s.MaxConcurrentChildren,
		RunTimeoutSeconds:     s.RunTimeoutSeconds,
		SystemPrompt:          s.SystemPrompt,
		SystemPromptBase:      s.SystemPromptBase,
		Tools:                 s.Tools,
		Skills:                s.Skills,
		Providers:             s.Providers,
		SearchProviders:       s.SearchProviders,
		Models:                s.Models,
		MemoryScopes:          s.MemoryScopes,
		MemoryQuotaBytes:      s.MemoryQuotaBytes,
		// Capability gates: a static agent bootstrapped into the substrate keeps
		// them, so a fork of it inherits them instead of coming back default-deny.
		SqlScopes:     s.SqlScopes,
		SqlQuotaBytes: s.SqlQuotaBytes,
		HistoryScope:  s.HistoryScope,
		Volumes:       s.Volumes,
		MemoryBackend: s.MemoryBackend,
		// RFC BL P1: a static agent bootstrapped into the substrate keeps its
		// core-block config so a fork of it inherits + hashes identically.
		CoreBlocks:            s.CoreBlocks,
		InheritCoreBlocks:     s.InheritCoreBlocks,
		MemoryInjectMaxTokens: s.MemoryInjectMaxTokens,
		InjectToolGuide:       s.InjectToolGuide,
		Internal:              s.Internal,
		MemoryProtocol:        s.MemoryProtocol,
		MemoryConsolidation:   s.MemoryConsolidation,
		RecallIncludeTurns:    s.RecallIncludeTurns,
		RecallAttachTraces:    s.RecallAttachTraces,
		MemoryRerank:          config.MergeMemoryRerank(nil, s.MemoryRerank),
		MemoryUnits:           boolPtrCopy(s.MemoryUnits),
		Decision:              s.Decision.Clone(),
		MemoryIndexMaxBytes:   s.MemoryIndexMaxBytes,
		MemoryRoots:           s.MemoryRoots,
		RetryAttempts:         s.RetryAttempts,
		// F14: a static agent bootstrapped into the substrate keeps its
		// interactive/multi-agent config (and so its content hash matches a
		// hand-authored fork of the same shape). Same config types, direct copy.
		Channels:         s.Channels,
		EvaluationScopes: s.EvaluationScopes,
		Interruption:     s.Interruption,
		CryptoScopes:     s.CryptoScopes,
		RestoreScopes:    s.RestoreScopes,
		ReleaseScopes:    s.ReleaseScopes,
		// RFC GL: a fork of a static read-only agent stays read-only; without
		// this copy it came back holding Document and Path whole.
		ToolModes: s.ToolModes,
		// RFC FB: a fork of a static agent keeps its Git network grant; it is
		// authority the operator gave, not something the fork asks for.
		GitRemote: s.GitRemote,
		// RFC IC: and its Document sync grant, for the same reason.
		DocumentSync: s.DocumentSync,
		// RFC GW: a fork of a static agent keeps its workspace grant, as it
		// keeps its Git network grant.
		Workspace: s.Workspace.Clone(),
		// RFC HX: a fork of a static agent keeps the outbound webhooks the
		// operator granted it, as it keeps its workspace grant.
		Webhooks: s.Webhooks,
		// A fork of a static code-js agent keeps the methods the operator let
		// it stamp.
		StatementMethods: s.StatementMethods,
		// RFC HV: a fork of a static agent keeps the children it may start.
		Spawn: config.CloneSpawn(s.Spawn),
		// F40: a static meta-agent bootstrapped into the substrate keeps its
		// capability gates, so a fork of it inherits them.
		AgentDefScopes:         s.AgentDefScopes,
		ScheduleDefScopes:      s.ScheduleDefScopes,
		A2AServerCardDefScopes: s.A2AServerCardDefScopes,
		A2AAgentDefScopes:      s.A2AAgentDefScopes,
		VolumeDefScopes:        s.VolumeDefScopes,
		DesignDefScopes:        s.DesignDefScopes,
		AllowOverrides:         boolPtrCopy(s.AllowOverrides),
		EphemeralVolumes:       s.EphemeralVolumes,
		Retention:              s.Retention,
		Hooks:                  s.Hooks,
		ToolHooks:              s.ToolHooks,
	}
}

// rowResponse + rowResponseMap shape the tool's reply envelope. Both
// use the same fields so consumers can parse with one shape.
func rowResponse(row store.AgentDefRow, promoted bool) map[string]any {
	m := rowResponseMap(row)
	m["promoted"] = promoted
	return m
}

func rowResponseMap(row store.AgentDefRow) map[string]any {
	return map[string]any{
		"def_id":                   row.DefID,
		"name":                     row.Name,
		"version":                  row.Version,
		"parent_def_id":            row.ParentDefID,
		"description":              row.Description,
		"created_at":               row.CreatedAt.UTC().Format("2006-01-02T15:04:05.000000000Z"),
		"created_by_agent_id":      row.CreatedByAgentID,
		"retired":                  row.Retired,
		"bootstrapped_from_static": row.BootstrappedFromStatic,
		"content_sha256":           row.ContentSHA256,
		// v0.9.x Library v2: include the persisted definition body so
		// the UI's inline-content view + side panel can render it
		// without a second round-trip. json.RawMessage embeds verbatim;
		// nil renders as `null` which the renderer treats as empty.
		"definition": row.Definition,
	}
}

// signFromMergedDef computes the v0.9.x content_sha256 for a row
// whose Definition shape is the substrate's mergedDef. Maps the
// content-bearing subset onto agents.AgentContent (same name +
// every mutable field) and delegates to agents.Sign. The mapping
// is explicit (vs marshal+unmarshal) so future field additions on
// mergedDef get caught at compile time when they're added here.
func signFromMergedDef(name string, def mergedDef) string {
	// Convert config.TierCandidate map to agents.TierCandidate map so
	// the agents package stays free of any config import.
	var models map[string][]agents.TierCandidate
	if len(def.Models) > 0 {
		models = make(map[string][]agents.TierCandidate, len(def.Models))
		for k, v := range def.Models {
			out := make([]agents.TierCandidate, 0, len(v))
			for _, tc := range v {
				out = append(out, agents.TierCandidate{Provider: tc.Provider, Model: tc.Model})
			}
			models[k] = out
		}
	}
	// RFC BL P1: convert config.CoreBlock → agents.CoreBlock (config-free agents
	// pkg). nil/empty stays nil so a no-core-blocks agent hashes as pre-feature.
	var coreBlocks []agents.CoreBlock
	if len(def.CoreBlocks) > 0 {
		coreBlocks = make([]agents.CoreBlock, 0, len(def.CoreBlocks))
		for _, b := range def.CoreBlocks {
			coreBlocks = append(coreBlocks, agents.CoreBlock{
				Label: b.Label, Scope: b.Scope, LimitBytes: b.LimitBytes, ReadOnly: b.ReadOnly,
			})
		}
	}
	c := agents.AgentContent{
		Name:                  name,
		Description:           def.Description,
		Provider:              def.Provider,
		Model:                 def.Model,
		CodeBody:              def.Code,
		Tier:                  def.Tier,
		Effort:                def.Effort,
		MaxTokens:             def.MaxTokens,
		MaxContextTokens:      def.MaxContextTokens,
		MaxIterations:         def.MaxIterations,
		UnboundedIterations:   def.UnboundedIterations,
		MaxConcurrentChildren: def.MaxConcurrentChildren,
		Tools:                 def.Tools,
		Hooks:                 def.Hooks,
		ToolHooks:             def.ToolHooks,
		// RFC BL P1 core memory blocks — content-identifying.
		CoreBlocks:            coreBlocks,
		InheritCoreBlocks:     def.InheritCoreBlocks,
		MemoryInjectMaxTokens: def.MemoryInjectMaxTokens,
		InjectToolGuide:       def.InjectToolGuide,
		Internal:              def.Internal,
		MemoryProtocol:        def.MemoryProtocol,
		MemoryConsolidation:   def.MemoryConsolidation,
		RecallIncludeTurns:    def.RecallIncludeTurns,
		RecallAttachTraces:    def.RecallAttachTraces,
		MemoryIndexMaxBytes:   def.MemoryIndexMaxBytes,
		MemoryRoots:           def.MemoryRoots,
		// RFC BA: skills: is the agent's pattern-allowlist ACL (authority, not
		// content) — excluded from content_sha256 like the *_def_scopes gates.
		SystemPrompt:     def.SystemPrompt,
		Providers:        def.Providers,
		SearchProviders:  def.SearchProviders,
		Models:           models,
		MemoryScopes:     def.MemoryScopes,
		MemoryQuotaBytes: def.MemoryQuotaBytes,
		MemoryBackend:    def.MemoryBackend,
		EvaluationScopes: def.EvaluationScopes,
		// Content-identifying siblings of MemoryScopes / MemoryQuotaBytes: a fork
		// that changes ONLY its SQL or History reach must mint a new version
		// rather than dedup as identical content. omitempty on the AgentContent
		// side keeps an agent that sets none of them byte-stable. (Volumes is
		// deliberately NOT here — see the mergedDef field comment.)
		SqlScopes:     def.SqlScopes,
		SqlQuotaBytes: def.SqlQuotaBytes,
		HistoryScope:  def.HistoryScope,
	}
	// F14: include the interactive/multi-agent ACLs in the hash so a fork
	// that changes ONLY channels/interruption/evaluation_scopes mints a new
	// version instead of being deduped as identical content. Mirror
	// config→agents (the agents package stays config-free); nil when empty
	// so a no-ACL agent hashes exactly as pre-F14 (normalize() also
	// collapses defensively).
	if len(def.Channels.Publish) > 0 || len(def.Channels.Subscribe) > 0 || len(def.Channels.Listen) > 0 {
		c.Channels = &agents.AgentChannelACL{Publish: def.Channels.Publish, Subscribe: def.Channels.Subscribe, Listen: def.Channels.Listen}
	}
	if def.Interruption.Enabled || len(def.Interruption.Kinds) > 0 || def.Interruption.MaxPending != 0 {
		c.Interruption = &agents.AgentInterruptionACL{Enabled: def.Interruption.Enabled, Kinds: def.Interruption.Kinds, MaxPending: def.Interruption.MaxPending}
	}
	// Sampling is content-identifying: a fork that only changes temperature
	// must mint a new content_sha256. Map config→agents (config-free agents pkg);
	// nil/empty omits so a no-sampling agent hashes exactly as pre-feature.
	if s := def.Sampling; !s.IsZero() {
		c.Sampling = &agents.Sampling{
			Temperature:      s.Temperature,
			TopP:             s.TopP,
			TopK:             s.TopK,
			FrequencyPenalty: s.FrequencyPenalty,
			PresencePenalty:  s.PresencePenalty,
			Seed:             s.Seed,
			Stop:             s.Stop,
		}
	}
	// MemoryUnits is content-identifying for the same reason.
	c.MemoryUnits = boolPtrCopy(def.MemoryUnits)
	// MemoryRerank is content-identifying: it changes what every search returns.
	if mr := def.MemoryRerank; !mr.IsZero() {
		c.MemoryRerank = &agents.MemoryRerank{Enabled: mr.Enabled, Candidates: mr.Candidates, MaxChars: mr.MaxChars}
	}
	// Decision is content-identifying: it decides which model answers.
	if dc := def.Decision; !dc.IsZero() {
		c.Decision = &agents.Decision{Default: dc.Default, Models: dc.Models}
	}
	// Routing is content-identifying, same as Sampling.
	if r := def.Routing; !r.IsZero() {
		c.Routing = &agents.Routing{QueueAware: r.QueueAware, SwitchAfterMS: r.SwitchAfterMS}
	}
	// ToolChoice is content-identifying, same as Sampling.
	if tc := def.ToolChoice; !tc.IsZero() {
		c.ToolChoice = &agents.ToolChoice{Mode: tc.Mode, Name: tc.Name, Until: tc.Until}
	}
	if of := def.OutputFormat; !of.IsZero() {
		// The effective type, so `type` omitted and `type: json_schema` — the
		// same format — hash the same.
		c.OutputFormat = &agents.OutputFormat{Type: of.EffectiveType(), Name: of.Name, Schema: of.Schema}
	}
	// Compaction is content-identifying, same as Sampling.
	if cp := def.Compaction; !cp.IsZero() {
		c.Compaction = &agents.Compaction{
			Enabled:          cp.Enabled,
			TargetPercentage: cp.TargetPercentage,
			KeepLastN:        cp.KeepLastN,
			KeepFirst:        cp.KeepFirst,
			AutoCompactAtPct: cp.AutoCompactAtPct,
			Model:            cp.Model,
			MemoryFlush:      cp.MemoryFlush,
		}
	}
	// Transcription is content-identifying, same as Compaction.
	if tr := def.Transcription; !tr.IsZero() {
		c.Transcription = &agents.Transcription{
			OCR:              tr.OCR,
			OCRModel:         tr.OCRModel,
			STT:              tr.STT,
			MaxPagesPerRun:   tr.MaxPagesPerRun,
			MaxMinutesPerRun: tr.MaxMinutesPerRun,
		}
	}
	// Speech is content-identifying, same as Transcription.
	if sp := def.Speech; !sp.IsZero() {
		c.Speech = &agents.Speech{MaxCharsPerRun: sp.MaxCharsPerRun}
		if sp.Enabled != nil {
			v := *sp.Enabled
			c.Speech.Enabled = &v
		}
	}
	// Media is content-identifying: it decides what the agent's runs may make
	// and spend.
	if m := def.Media; !m.IsZero() {
		c.Media = &agents.Media{Profiles: m.Profiles, Defaults: m.Defaults, MaxPicturesPerRun: m.MaxPicturesPerRun, MaxAudioSecondsPerRun: m.MaxAudioSecondsPerRun, MaxCostPerRun: m.MaxCostPerRun}
	}
	// Telemetry is content-identifying, same as Speech (RFC GG P3).
	if tl := def.Telemetry; !tl.IsZero() {
		c.Telemetry = &agents.Telemetry{ContentCapture: tl.ContentCapture}
	}
	// HistoryPreload is content-identifying (RFC HE F3); present means on.
	if hp := def.HistoryPreload; hp != nil {
		c.HistoryPreload = &agents.HistoryPreload{Sessions: hp.Sessions, Within: hp.Within,
			Include: hp.Include, TailTurns: hp.TailTurns, MaxTokens: hp.MaxTokens}
	}
	// Context is content-identifying, same as Compaction (RFC CR).
	if cx := def.Context; !cx.IsZero() {
		c.Context = &agents.Context{
			Mode:            cx.Mode,
			KeepLastN:       cx.KeepLastN,
			Reasoning:       cx.Reasoning,
			RecapMaxChars:   cx.RecapMaxChars,
			Model:           cx.Model,
			AutoRecapAtPct:  cx.AutoRecapAtPct,
			StateSchema:     cx.StateSchema,
			OnInvalidPatch:  cx.OnInvalidPatch,
			MaxPatchRetries: cx.MaxPatchRetries,
			// Both change what a run does (recall injection, banking evicted
			// spans to memory), so a create that flips only one of them is new
			// content, not a duplicate of the active row.
			Recall:          cx.Recall,
			HarvestToMemory: cx.HarvestToMemory,
		}
		if cx.Evict != nil {
			ev := &agents.ContextEvict{Apply: cx.Evict.Apply, Duplicates: cx.Evict.Duplicates,
				DuplicatesChanged: cx.Evict.DuplicatesChanged, DuplicatesTools: cx.Evict.DuplicatesTools}
			if r := cx.Evict.ToolResults; r != nil {
				ev.ToolResults = &agents.ContextEvictToolResults{OlderThanCalls: r.OlderThanCalls,
					MinChars: r.MinChars, KeepLast: r.KeepLast, ExcludeTools: r.ExcludeTools}
			}
			c.Context.Evict = ev
		}
	}
	return agents.Sign(c)
}

// validateInlineCode gates + validates an inline code-js body (RFC J)
// on create/fork. No-op when the def carries no Code. When it does:
//
//   - PROVIDER: refuse a body where the config declares no code-js
//     provider to run it.
//   - SIZE: enforce MaxCodeBytes (a tighter, clearer cap than the
//     whole-definition MaxDefinitionBytes).
//   - PARSE: compile via CompileCode (codejs.Validate) so a syntax error
//     is rejected at authorship — mirrors boot validateCodeAgents,
//     using the provider's exact compile flags (single source of truth).
//     Only when compile: a caller who may not author passed admitCode with the
//     code in force, which compiled when it was stored, and the parser is not
//     started for them.
//
// definitionSizeForCap measures the definition JSON that MaxDefinitionBytes
// governs: everything except the inline code body, which has its own dedicated
// and deliberately larger cap (MaxCodeBytes, checked in validateInlineCode).
//
// Counting the body in both made the dedicated cap unreachable: the defaults are
// 128 KiB for the whole definition and 256 KiB for code, so any body between the
// two passed the cap written for it and was then refused by the smaller one. The
// shipped memory/consolidator (~139 KB of code-js) sits in that dead zone, which
// made it impossible to fork the agent to flip a single capability grant — the
// error blamed the definition size for a body the overlay never touched.
//
// A system_prompt_base equal to the prompt is the copy normalize() makes, so
// it counts once: counted twice, a prompt of half the cap was refused. This
// reads the definition as it will be stored, never the overlay again: two
// readings of one overlay can differ (letter case, repeated keys), and what
// only the other one sees would be stored uncounted.
func definitionSizeForCap(def mergedDef, defJSON []byte) (int, error) {
	copied := def.SystemPromptBase != "" && def.SystemPromptBase == def.SystemPrompt
	if def.Code == "" && !copied {
		return len(defJSON), nil
	}
	bare := def
	bare.Code = ""
	if copied {
		bare.SystemPromptBase = ""
	}
	b, err := json.Marshal(bare)
	if err != nil {
		return 0, err
	}
	return len(b), nil
}

func (a *AgentDef) validateInlineCode(ctx context.Context, op string, def mergedDef, compile bool) error {
	if def.Code == "" {
		return nil
	}
	// Nothing could run it: the provider that executes a code body is
	// registered only when the config declares it. This is a check on
	// authoring; a definition already stored is loaded without it.
	if _, ok := a.Cfg.Providers[config.CodeJSProvider]; !ok {
		return fmt.Errorf("%s: a code_body cannot run here (no code-js provider is configured)", op)
	}
	if a.MaxCodeBytes > 0 && len(def.Code) > a.MaxCodeBytes {
		return fmt.Errorf("%s: code_body (%d bytes) exceeds max %d", op, len(def.Code), a.MaxCodeBytes)
	}
	if !compile {
		return nil
	}
	check := a.CompileCode
	if check == nil {
		check = func(_ context.Context, src string) error { _, err := codejs.Validate(src); return err }
	}
	if err := check(ctx, def.Code); err != nil {
		return fmt.Errorf("%s: code_body does not compile: %s", op, err)
	}
	return nil
}

// mintDefID returns a fresh opaque ID for a new row. 16 hex chars
// = 64 bits entropy — matches the existing newID pattern in
// internal/store/sqlite/sqlite.go. Format: "def_<hex>".
func mintDefID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "def_" + hex.EncodeToString(b[:])
}

// checkHooks refuses, when the definition is saved, hooks a run could not fire:
// a malformed entry, a tool's hooks on a tool the agent does not have, a HookDef
// that does not exist, or one attached under an event it does not answer. A run
// resolving them would refuse to start; saying so here is where it can be fixed.
//
// From inside a run the hooks are not the caller's to change at all: an agent
// must not write the gates that bind agents (the HookDef tool refuses a run
// for the same reason). A create carries none, and a fork keeps its parent's
// exactly — neither adding a webhook that could carry a tool's output or a
// credential off-host, nor dropping a gate an operator attached. The version in
// service holds its hooks as well, whatever parent is (hooksHeldInService).
func (a *AgentDef) checkHooks(ctx context.Context, name string, def mergedDef, parent json.RawMessage) error {
	if tools.RunID(ctx) != "" && !sameHooks(def, parent) {
		return errors.New(agentHooksFromRun)
	}
	if len(def.Hooks) == 0 && len(def.ToolHooks) == 0 {
		return nil
	}
	if err := config.ValidateAgentHooks(config.AgentDef{Tools: def.Tools, Hooks: def.Hooks, ToolHooks: def.ToolHooks}); err != nil {
		return err
	}
	src := hooks.Source{Owner: "agent:" + name, Tenant: tools.RunIdentity(ctx).TenantID}
	if err := hooks.Resolve(ctx, src, def.Hooks, def.ToolHooks, HookDefLookup(a.Store), hooks.Permits{}, hooks.NewSet()); err != nil {
		return err
	}
	if tools.RunID(ctx) != "" {
		// The parent's hooks, unchanged (above): a run cannot repair them, and
		// each call is held to the rule.
		return nil
	}
	return toolHookCredentialRefusal(ctx, a.Credentials, src.Tenant, def.Hooks, def.ToolHooks)
}

// sameHooks reports whether def carries exactly the hooks of parent (a stored
// definition; nil for none). "None" has one meaning however it is spelled.
func sameHooks(def mergedDef, parent json.RawMessage) bool {
	var p struct {
		Hooks     hooks.EventHooks `json:"hooks"`
		ToolHooks hooks.ToolHooks  `json:"tool_hooks"`
	}
	if len(parent) > 0 {
		if err := json.Unmarshal(parent, &p); err != nil {
			return false
		}
	}
	return sameHookSets(def.Hooks, def.ToolHooks, p.Hooks, p.ToolHooks)
}

// sameHookSets compares two sets of hooks by content; an absent map and an
// empty one are the same.
func sameHookSets(aHooks hooks.EventHooks, aTools hooks.ToolHooks, bHooks hooks.EventHooks, bTools hooks.ToolHooks) bool {
	canon := func(v any) string {
		b, _ := json.Marshal(v)
		if s := string(b); s != "null" && s != "{}" {
			return s
		}
		return ""
	}
	return canon(aHooks) == canon(bHooks) && canon(aTools) == canon(bTools)
}

// boolPtrCopy copies an optional bool so a merged def never aliases its source.
func boolPtrCopy(b *bool) *bool {
	if b == nil {
		return nil
	}
	v := *b
	return &v
}

// ValidateAgentDefBody re-runs, over a stored agent def body, the authoring
// checks that depend on the body alone: it decodes as an agent definition, and
// its hooks are well formed — known events, tool hooks only on the agent's own
// tools, inline webhooks with an http(s) url and headers a call may send. A
// snapshot restore calls it (injected by the restore call sites) before
// writing a body.
//
// Deliberately not part of it: the checks that depend on WHO writes (the
// caller's tools ceiling, its scope grants, hooks unchangeable from inside a
// run) — a restore is an operator action with no authoring caller — and the
// overlay-only checks, which by design never judge what a stored def already
// carries. The HookDef references are not resolved either: hook defs restore
// after agent defs, and a run resolving the def still refuses a missing one.
func ValidateAgentDefBody(body json.RawMessage) error {
	var def mergedDef
	if err := json.Unmarshal(body, &def); err != nil {
		return fmt.Errorf("definition does not decode as an agent def: %w", err)
	}
	return config.ValidateAgentHooks(config.AgentDef{Tools: def.Tools, Hooks: def.Hooks, ToolHooks: def.ToolHooks})
}
