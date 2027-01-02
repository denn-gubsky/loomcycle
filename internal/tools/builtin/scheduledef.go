package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/robfig/cron/v3"
)

// ScheduleDef is the v1.x RFC E built-in tool that lets agents
// author, fork, retire, and inspect schedule definitions at runtime.
// Yaml `scheduled_runs.<name>:` entries remain the operator-blessed
// root; this tool produces the DERIVED layer of orchestrator-authored
// per-user forks.
//
// Five operations dispatched off the `op` field:
//
//	create  — declare a brand-new schedule name with a v1 definition.
//	          Refused if `name` matches a static cfg.ScheduledRuns
//	          entry (operators expect their yaml to be ground truth;
//	          use `fork` to derive a new version).
//	fork    — make a new version from an existing parent (by def_id,
//	          or by-name from the active pointer / yaml template).
//	          The JobEmber-primary op. Auto-promotes by default per
//	          RFC E's worked example (fork-with-new-credentials chain
//	          where v2 should immediately replace v1 as active).
//	get     — fetch one row by def_id.
//	list    — list versions for a name (version DESC). Drives
//	          JobEmber's "enumerate all forks of job-search-template"
//	          query.
//	retire  — flip the retired flag. Lineage stays visible; sweeper
//	          skips retired rows.
//
// No `promote` op (vs AgentDef): schedules' fork-auto-promote model
// makes a separate promote step unnecessary. No `verify` op: no
// content_sha256 surface in v1.x.
//
// No Tools ceiling enforcement (vs AgentDef): schedules don't
// expose tools to agents, they spawn runs. The capability check is
// `schedule_def_scopes` (default-deny) — operators grant orchestrator
// agents the scopes they need.
//
// Server-stamped fields: created_at, created_by_agent_id (from
// tools.RunIdentity). The model NEVER supplies these.
type ScheduleDef struct {
	// Store is the persistence backend. Required.
	Store store.Store

	// Cfg is the loaded operator config. Used to resolve the
	// operator-blessed root (cfg.ScheduledRuns[name]) for the
	// static-name-replace refusal and the bootstrap-from-yaml path.
	Cfg *config.Config

	// MaxDefinitionBytes caps the serialised definition JSON.
	// 0 = no cap.
	MaxDefinitionBytes int

	// MaxDescriptionBytes caps the description field.
	// 0 = no cap.
	MaxDescriptionBytes int

	// Credentials is the stored-credential engine: a user_bearer "$cred:"
	// reference must name a credential the author holds. nil refuses one.
	Credentials *credential.Engine
}

const scheduleDefDescription = `Author, fork, retire, and inspect schedule definitions at runtime. ` +
	`Static scheduled_runs.<name>: yaml entries remain the operator's immutable ground truth; this tool ` +
	`produces the DERIVED layer of orchestrator-authored per-user forks. ` +
	`Operations: create, fork, get, list, retire, add_hook, remove_hook. ` +
	`get also returns run_state: next_run_at, how the last run went (last_status — running while one is in flight, ` +
	`skipped_overlap when a slot found one still going), active_runs (every run it started and has not finished, with ` +
	`its slot and whether it is a catch-up run) and missed_slots (how many slots the last outage dropped). ` +
	`The definition's tenant_id is the tenant its fired runs execute in: it defaults to your own tenant, ` +
	`and only an admin, outside a run, may set it to another tenant (a fork or hook edit that would keep another tenant's is refused too). ` +
	`A definition carrying capture_disabled was restored from a snapshot without its literal user_credentials: ` +
	`it stays disabled until a fork, or a create on the same name, re-supplies EVERY key listed there and sets ` +
	`enabled: true. A key counts as a non-blank user_credentials value, or a user_credentials_from_env variable ` +
	`that is on LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST and set (the scheduler skips any other). Either keeps the fire ` +
	`count already spent. While keys are missing, the create/fork result lists them in ` +
	`disabled_until_credentials_supplied, and unusable_credentials says why a key you named did not count. ` +
	triggerDefReadDescription

const scheduleDefInputSchema = `{
  "type": "object",
  "properties": {
    "op":            {"type": "string", "enum": ["create","fork","get","list","retire","add_hook","remove_hook"], "description": "Operation to perform."},
    "name":          {"type": "string", "description": "Schedule name (required for create/fork/list)."},
    "def_id":        {"type": "string", "description": "Existing def_id (required for get/retire; required for add_hook/remove_hook to identify the parent version to fork from)."},
    "parent_def_id": {"type": "string", "description": "Fork parent (optional for fork — when absent, forks the active def of the name, or bootstraps from a yaml template)."},
    "overlay": {
      "type": "object",
      "description": "Mutable subset of ScheduledRun for create/fork (delivery, channel, team, vars, input, agent, prompt, schedule/user_tier_schedules, timezone, enabled, catch_up_max, max_fires, concurrency_policy, user_id, user_tier, user_credentials, user_credentials_from_env, user_bearer, on_complete, metadata, tenant_id). delivery is run (default — invoke the agent), channel (publish a cadence tick to the named channel and start NO run; forbids agent/prompt/on_complete/credentials, and carries metadata as the message payload) or team (start a detached walk of the team named in team, as TeamDef op=run mode=detach does: vars is name → literal text for variables the team declares, input is the walk's optional input; forbids agent/channel/prompt/on_complete/credentials/metadata, e.g. {\"schedule\":\"0 6 * * 1\",\"delivery\":\"team\",\"team\":\"weekly-report\",\"vars\":{\"repo\":\"loomcycle\"}}). The team is looked up in the schedule's tenant when the tick fires: a missing or retired team, a variable it does not declare, or a value it refuses starts no walk, is recorded as the schedule's last error, and does not count toward max_fires. team, vars and input are refused on the other deliveries. max_fires N>0 auto-retires the def after its Nth fire (1 = one-shot; 0 = unbounded). catch_up_max N (0–1000) runs the newest N slots missed during an outage, in slot order, each carrying its slot as metadata slot_at; 0 (default) collapses them into one fire. concurrency_policy is what a slot does while the schedule's previous run or walk is still going: forbid (default — skip the slot, recorded as skipped_overlap and not counted toward max_fires), allow (start another alongside it) or replace (cancel the running one, then start); refused on delivery channel. tenant_id (where fired runs execute) may name only your own tenant unless you are an admin; omit it to use yours. user_bearer sets the fired run's bearer (what ${run.user_bearer} in an MCP server's headers becomes) and takes only a stored credential written \"$cred:<name>\": it is resolved for each MCP request, for that server's URL, as a tenant-level credential of the run's tenant (never user_id's or an agent's), so a credential restricted by allowed_urls works. It must exist at tenant level in your tenant when written, and is refused on delivery channel or team. A fork keeps the parent's user_bearer unless it names one; \"user_bearer\": \"\" removes it. Immutable / server-set fields are silently ignored if supplied. Keys are read as written: a key the definition does not have, a key repeated and a key that matches a field only by ignoring case are refused.",
      "additionalProperties": true
    },
    "description":   {"type": "string", "description": "Free-text rationale for create/fork."},
    "promote":       {"type": "boolean", "description": "create + fork both default true (schedules' fork-versioning model expects new versions to replace old). Pass false to leave the existing active pointer in place."},
    "retired":       {"type": "boolean", "description": "Required for retire — set true to retire, false to un-retire."},
    "hook": {
      "type": "object",
      "description": "Required for add_hook — the hook body. {kind: 'channel.publish'|'mcp.call'|'memory.set', + kind-specific fields (channel|server+tool|scope+key) + payload/args}. A channel.publish hook may set include_result: true to add the run's final output to the message as result (parsed when the whole output is one JSON value, else text; at most 64 KiB, past that cut with result_truncated: true); refused on the other kinds.",
      "additionalProperties": true
    },
    "hook_index":    {"type": "integer", "description": "Required for remove_hook — 0-indexed position in the parent's on_complete list."}
  },
  "required": ["op"]
}`

type scheduleDefInput struct {
	Op          string          `json:"op"`
	Name        string          `json:"name,omitempty"`
	DefID       string          `json:"def_id,omitempty"`
	ParentDefID string          `json:"parent_def_id,omitempty"`
	Overlay     json.RawMessage `json:"overlay,omitempty"`
	Description string          `json:"description,omitempty"`
	Promote     *bool           `json:"promote,omitempty"`
	Retired     *bool           `json:"retired,omitempty"`
	// add_hook / remove_hook fields (v1.x).
	Hook      *mergedScheduleHook `json:"hook,omitempty"`
	HookIndex *int                `json:"hook_index,omitempty"`
}

// Name implements tools.Tool.
func (s *ScheduleDef) Name() string { return "ScheduleDef" }

// Description implements tools.Tool.
func (s *ScheduleDef) Description() string { return scheduleDefDescription }

// InputSchema implements tools.Tool.
func (s *ScheduleDef) InputSchema() json.RawMessage { return json.RawMessage(scheduleDefInputSchema) }

// Execute implements tools.Tool.
func (s *ScheduleDef) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	if s.Store == nil {
		return errResult("ScheduleDef tool: not configured (no Store backend)"), nil
	}
	if s.Cfg == nil {
		return errResult("ScheduleDef tool: not configured (no Config — operator-blessed root unavailable)"), nil
	}
	var in scheduleDefInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return errResult(fmt.Sprintf("invalid input JSON: %s", err)), nil
	}
	// RFC EZ §1.2: the op's own verb, asked of the schedule definition it names.
	if res, refused := tools.AuthorizeDefOp(ctx, "schedule", in.Op, defOpNames(ctx, in.Name, func(ctx context.Context, id string) (string, string, error) {
		row, err := s.Store.ScheduleDefGet(ctx, id)
		return row.Name, row.TenantID, err
	}, in.DefID, in.ParentDefID)...); refused {
		return res, nil
	}
	policy := tools.ScheduleDefPolicy(ctx)

	// Every op that writes a version: a hook edit is a fork too.
	switch in.Op {
	case "create", "fork", "add_hook", "remove_hook":
		if res, refused := refuseNoTraceTriggerAuthor(ctx, "schedule", in.Op); refused {
			return res, nil
		}
	}
	switch in.Op {
	case "create":
		return s.execCreate(ctx, policy, in)
	case "fork":
		return s.execFork(ctx, policy, in)
	case "get":
		return s.execGet(ctx, policy, in)
	case "list":
		return s.execList(ctx, policy, in)
	case "retire":
		return s.execRetire(ctx, policy, in)
	case "add_hook":
		return s.execAddHook(ctx, policy, in)
	case "remove_hook":
		return s.execRemoveHook(ctx, policy, in)
	case "":
		return errResult("missing required field: op"), nil
	default:
		return errResult(fmt.Sprintf("unknown op %q (must be one of: create, fork, get, list, retire, add_hook, remove_hook)", in.Op)), nil
	}
}

// ---- create ----

func (s *ScheduleDef) execCreate(ctx context.Context, policy tools.ScheduleDefPolicyValue, in scheduleDefInput) (tools.Result, error) {
	if in.Name == "" {
		return errResult("create: missing required field: name"), nil
	}
	if err := s.checkScopeForName(policy, in.Name); err != nil {
		return errResult(err.Error()), nil
	}
	if _, ok := s.Cfg.ScheduledRuns[in.Name]; ok {
		return errResult(fmt.Sprintf("create: name %q matches a static cfg.ScheduledRuns entry — use `fork` to derive a new version", in.Name)), nil
	}
	// Before any version is written, so a refused promote leaves none behind.
	promote := in.Promote == nil || *in.Promote
	if promote {
		if err := memberPromoteGuard(ctx, s.Store, defFamilySchedule, s.staticSchedule, "create", tools.RunIdentity(ctx).TenantID, in.Name); err != nil {
			return errResult(err.Error()), nil
		}
	}

	def, err := s.buildDefinition(in.Name, "", in.Overlay)
	if err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	// F38: default the run-execution tenant (def body `tenant_id`) to the
	// authoritative owning/principal tenant. The scheduler fire path sees
	// ONLY the def body — not the row's owning tenant — so left empty the
	// fired run resolves agents/skills/MCP at the shared "" tenant and can't
	// find the creator's substrate agents (`unknown agent`). Defaulting it to
	// the creator's tenant resolves them where they live; an explicit overlay
	// tenant_id wins only when it names the creator's own tenant, or the
	// creator is an admin (the documented owning-vs-execution split).
	ident := tools.RunIdentity(ctx)
	if def.TenantID == "" {
		def.TenantID = ident.TenantID
	}
	if res, refused := refuseForeignExecTenant(ctx, "create", def.TenantID); refused {
		return res, nil
	}
	if res, refused := refuseRunAsAnotherUser(ctx, "create", &def.UserID, true); refused {
		return res, nil
	}
	// RFC AX: capture the author's operator-key restriction (server
	// authority — unconditional so the overlay can't set it) so the scheduler
	// stamps the fired run with the creator's grant.
	def.OperatorKeyRestricted = operatorKeyRestrictedFromCtx(ctx, s.Cfg)
	// RFC BX P2b: capture the author's isolation status (server
	// authority) so the scheduler stamps the fired run confined.
	def.Isolated = tools.AuthorIsolated(ctx)
	// RFC EZ §1.5: whose rules bind each fire — this author's, as a fork's
	// other captured bits are the forker's.
	def.ACLOwner = tools.AuthorACLOwner(ctx)
	def.UserScopeCredentials = authorMayActAs(ctx, def.UserID)
	stampOperatorLayer(ctx, &def, ident.TenantID)
	if res, refused := refuseNonOperatorLayerFanout("create", def); refused {
		return res, nil
	}
	// A create on a name whose current def was restored without its literal
	// credentials writes a new version of it: the marker carries over unless
	// this create supplies every stripped key, and the fire count carries
	// over either way — otherwise create would be a way around fork's rules.
	pred, marked, err := s.markedPredecessor(ctx, ident.TenantID, in.Name)
	if err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	fireCount := 0
	var resupply credentialResupply
	if marked {
		def.CaptureDisabled = &mergedScheduleCaptureDisabled{StrippedCredentials: pred.stripped}
		if resupply, err = resolveCaptureDisabled(&def, in.Overlay, scheduleEnvGate(s.Cfg)); err != nil {
			return errResult(fmt.Sprintf("create: %s", err)), nil
		}
		if fireCount, err = s.parentFireCount(ctx, pred.defID); err != nil {
			return errResult(fmt.Sprintf("create: read the superseded def's fire count: %s", err)), nil
		}
	}
	if err := validateScheduleDef(def); err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	if err := scheduleEnvGate(s.Cfg).checkNames(def.UserCredentialsFromEnv, nil, in.Overlay, resupply.Missing); err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	if r := triggerSyncWriteRefusal(ctx, "ScheduleDef", def.Delivery, def.DocumentSync, def.UserID); r != nil {
		return *r, nil
	}
	if err := checkUserBearerAuthority(ctx, s.Credentials, def.UserBearer); err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	defJSON, err := json.Marshal(def)
	if err != nil {
		return errResult(fmt.Sprintf("create: marshal: %s", err)), nil
	}
	if s.MaxDefinitionBytes > 0 && len(defJSON) > s.MaxDefinitionBytes {
		return errResult(fmt.Sprintf("create: definition (%d bytes) exceeds max %d", len(defJSON), s.MaxDefinitionBytes)), nil
	}
	if s.MaxDescriptionBytes > 0 && len(in.Description) > s.MaxDescriptionBytes {
		return errResult(fmt.Sprintf("create: description (%d bytes) exceeds max %d", len(in.Description), s.MaxDescriptionBytes)), nil
	}

	// RFC N: stamp the row under the caller's authoritative owning tenant
	// (ident resolved above for the body default-stamp).
	tenantID := ident.TenantID
	row := store.ScheduleDefRow{
		DefID:            mintDefID(),
		Name:             in.Name,
		Definition:       defJSON,
		Description:      in.Description,
		CreatedByAgentID: ident.AgentID,
		TenantID:         tenantID,
	}
	created, err := s.Store.ScheduleDefCreate(ctx, row)
	if err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	if promote {
		if err := s.Store.ScheduleDefSetActive(ctx, tenantID, in.Name, created.DefID, ident.AgentID, tools.AuthorDefPromoter(ctx)); err != nil {
			return errResult(fmt.Sprintf("create: promote: %s", err)), nil
		}
	}
	if marked {
		// Seeded even when not promoted, as fork does: a later seed keeps an
		// existing row's count, so writing it now stops any path from
		// starting this def at zero.
		if err := s.Store.ScheduleRunStateSeedWithFireCount(ctx, created.DefID, computeInitialNextRunAt(def, time.Now()), fireCount); err != nil {
			return errResult(fmt.Sprintf("create: created def %s but could not carry the superseded def's fire count: %s", created.DefID, err)), nil
		}
	} else if promote {
		// Seed schedule_run_state so the sweeper's due-query JOIN
		// returns this def. Without this, ScheduleRunStateListDue
		// returns nothing for the def and the sweeper never fires
		// it — the def_id exists, the active pointer exists, but
		// the state row is missing.
		_ = s.Store.ScheduleRunStateSeed(ctx, created.DefID, computeInitialNextRunAt(def, time.Now()))
	}
	resp, _ := s.rowResponse(s.reader(ctx), created)
	resp["promoted"] = promote
	resupply.annotate(resp)
	return okJSON(resp)
}

// markedPredecessorRef names the def a create on an existing name supersedes,
// when that def carries a capture_disabled marker.
type markedPredecessorRef struct {
	defID    string
	stripped []string
}

// markedPredecessor finds the def a create on (tenantID, name) supersedes —
// the tenant's active version, else its latest — and reports whether it
// carries a capture_disabled marker. Only the caller's own tenant's lineage
// counts: that is the lineage the create extends.
func (s *ScheduleDef) markedPredecessor(ctx context.Context, tenantID, name string) (markedPredecessorRef, bool, error) {
	var body json.RawMessage
	var defID string
	row, err := s.Store.ScheduleDefGetActive(ctx, tenantID, name)
	switch {
	case err == nil:
		body, defID = row.Definition, row.DefID
	case isNotFound(err):
		rows, lerr := s.Store.ScheduleDefListByName(ctx, name)
		if lerr != nil {
			return markedPredecessorRef{}, false, lerr
		}
		best := -1
		for i, r := range rows {
			if r.TenantID == tenantID && (best < 0 || r.Version > rows[best].Version) {
				best = i
			}
		}
		if best < 0 {
			return markedPredecessorRef{}, false, nil
		}
		body, defID = rows[best].Definition, rows[best].DefID
	default:
		return markedPredecessorRef{}, false, err
	}
	stripped, marked := captureDisabledKeys(body)
	return markedPredecessorRef{defID: defID, stripped: stripped}, marked, nil
}

// captureDisabledKeys reads a stored schedule or webhook body's
// capture_disabled marker: its keys, and whether the marker is there at all.
func captureDisabledKeys(body json.RawMessage) ([]string, bool) {
	var probe struct {
		CaptureDisabled *struct {
			StrippedCredentials []string `json:"stripped_credentials"`
		} `json:"capture_disabled"`
	}
	if json.Unmarshal(body, &probe) != nil || probe.CaptureDisabled == nil {
		return nil, false
	}
	return probe.CaptureDisabled.StrippedCredentials, true
}

// ---- fork ----

func (s *ScheduleDef) execFork(ctx context.Context, policy tools.ScheduleDefPolicyValue, in scheduleDefInput) (tools.Result, error) {
	if in.Name == "" {
		return errResult("fork: missing required field: name"), nil
	}
	// Before the parent is resolved: resolving it can bootstrap one.
	if err := s.checkScopeForName(policy, in.Name); err != nil {
		return errResult(err.Error()), nil
	}
	// Before any version is written, so a refused promote leaves none behind.
	promote := in.Promote == nil || *in.Promote
	if promote {
		if err := memberPromoteGuard(ctx, s.Store, defFamilySchedule, s.staticSchedule, "fork", tools.RunIdentity(ctx).TenantID, in.Name); err != nil {
			return errResult(err.Error()), nil
		}
	}

	// RFC N: fork resolves the parent within the caller's own tenant first
	// (then the shared "" base); the new version is ALWAYS stamped under the
	// caller's own tenant.
	ident := tools.RunIdentity(ctx)
	tenantID := ident.TenantID

	// Resolve the parent. Paths (mirror AgentDef):
	//   1. parent_def_id supplied → pin (refuse another tenant's private def)
	//   2. parent_def_id empty + own-tenant active pointer → use it
	//   3. else shared "" active pointer (for non-"" tenants) → use it
	//   4. neither → name must have a yaml template; bootstrap v1
	parentDefID := in.ParentDefID
	var parent store.ScheduleDefRow
	if parentDefID != "" {
		row, err := s.Store.ScheduleDefGet(ctx, parentDefID)
		if err != nil {
			var nf *store.ErrNotFound
			if errors.As(err, &nf) {
				return errResult(fmt.Sprintf("fork: parent_def_id %q not found", parentDefID)), nil
			}
			return errResult(fmt.Sprintf("fork: %s", err)), nil
		}
		// Allow forking the shared "" base or the caller's own def; refuse
		// another tenant's private def unless substrate:admin.
		if !forkParentVisible(ctx, row.TenantID, tenantID) {
			return errResult(fmt.Sprintf("fork: parent_def_id %q not found", parentDefID)), nil
		}
		if row.Name != in.Name {
			return errResult(fmt.Sprintf("fork: parent_def_id %q has name %q, refusing to fork under name %q", parentDefID, row.Name, in.Name)), nil
		}
		parent = row
	} else {
		row, err := s.Store.ScheduleDefGetActive(ctx, tenantID, in.Name)
		if err == nil {
			parent = row
			parentDefID = row.DefID
		} else {
			var nf *store.ErrNotFound
			if !errors.As(err, &nf) {
				return errResult(fmt.Sprintf("fork: %s", err)), nil
			}
			// No own-tenant active pointer. Fall back to the SHARED ("") base
			// (same precedence lookup.Schedule walks); the fork still lands
			// under the caller's tenant. Skip when tenantID is already "".
			if tenantID != "" {
				if shared, serr := s.Store.ScheduleDefGetActive(ctx, "", in.Name); serr == nil {
					parent = shared
					parentDefID = shared.DefID
				} else if !errors.As(serr, &nf) {
					return errResult(fmt.Sprintf("fork: %s", serr)), nil
				}
			}
			// Still no parent → bootstrap from yaml, else refuse.
			if parentDefID == "" {
				static, ok := s.Cfg.ScheduledRuns[in.Name]
				if !ok {
					return errResult(fmt.Sprintf("fork: no parent — name %q has neither a DB version (own tenant or shared \"\") nor a static cfg.ScheduledRuns entry", in.Name)), nil
				}
				bootstrap, berr := s.bootstrapStatic(ctx, in.Name, static)
				if berr != nil {
					// Concurrent first-fork may have already bootstrapped v1;
					// re-read own-tenant active pointer before propagating.
					if row2, gerr := s.Store.ScheduleDefGetActive(ctx, tenantID, in.Name); gerr == nil {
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

	reader := s.reader(ctx)
	parentBody, dropped, err := reader.inheritedBody(scheduleTriggerRow(parent))
	if err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}
	def, err := s.buildDefinition(in.Name, string(parentBody), in.Overlay)
	if err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}
	// F38: default the run-execution tenant to the fork-owner's tenant (same
	// rationale as create). A fork inherits the parent body's tenant_id; when
	// that's empty (e.g. a legacy or pre-fix parent) default it so the fired
	// run resolves the fork-owner's substrate agents instead of failing at the
	// shared "" tenant. An overlay tenant_id, or an inherited one, must name
	// the fork-owner's own tenant unless the fork-owner is an admin.
	if def.TenantID == "" {
		def.TenantID = ident.TenantID
	}
	if res, refused := refuseForeignExecTenant(ctx, "fork", def.TenantID); refused {
		return res, nil
	}
	if res, refused := refuseRunAsAnotherUser(ctx, "fork", &def.UserID, true); refused {
		return res, nil
	}
	// RFC AX: re-capture the forker's operator-key restriction (server
	// authority) — a fork is a new version, its authority is the forker's grant.
	def.OperatorKeyRestricted = operatorKeyRestrictedFromCtx(ctx, s.Cfg)
	// RFC BX P2b: capture the author's isolation status (server
	// authority) so the scheduler stamps the fired run confined.
	def.Isolated = tools.AuthorIsolated(ctx)
	// RFC EZ §1.5: whose rules bind each fire — this author's, as a fork's
	// other captured bits are the forker's.
	def.ACLOwner = tools.AuthorACLOwner(ctx)
	def.UserScopeCredentials = authorMayActAs(ctx, def.UserID)
	stampOperatorLayer(ctx, &def, tenantID)
	if res, refused := refuseNonOperatorLayerFanout("fork", def); refused {
		return res, nil
	}
	// A parent restored without its literal credentials carries a marker;
	// this fork clears it only by re-supplying every stripped key, and
	// inherits the parent's fire count either way.
	parentMarked := def.CaptureDisabled != nil
	def.markDropped(dropped)
	resupply, err := resolveCaptureDisabled(&def, in.Overlay, scheduleEnvGate(s.Cfg))
	if err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}
	fireCount := 0
	if parentMarked {
		if fireCount, err = s.parentFireCount(ctx, parentDefID); err != nil {
			return errResult(fmt.Sprintf("fork: read the parent's fire count: %s", err)), nil
		}
	}
	if err := validateScheduleDef(def); err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}
	if err := scheduleEnvGate(s.Cfg).checkNames(def.UserCredentialsFromEnv, parentBody, in.Overlay, resupply.Missing); err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}
	if r := triggerSyncWriteRefusal(ctx, "ScheduleDef", def.Delivery, def.DocumentSync, def.UserID); r != nil {
		return *r, nil
	}
	if err := checkUserBearerAuthority(ctx, s.Credentials, def.UserBearer); err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}
	// required_credentials check — the template's manifest must be
	// satisfied by the merged credentials map. Forks without all
	// required keys are loud-refused per the RFC E sharp edge.
	if err := assertRequiredCredentials(def); err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}

	defJSON, err := json.Marshal(def)
	if err != nil {
		return errResult(fmt.Sprintf("fork: marshal: %s", err)), nil
	}
	if s.MaxDefinitionBytes > 0 && len(defJSON) > s.MaxDefinitionBytes {
		return errResult(fmt.Sprintf("fork: definition (%d bytes) exceeds max %d", len(defJSON), s.MaxDefinitionBytes)), nil
	}
	if s.MaxDescriptionBytes > 0 && len(in.Description) > s.MaxDescriptionBytes {
		return errResult(fmt.Sprintf("fork: description (%d bytes) exceeds max %d", len(in.Description), s.MaxDescriptionBytes)), nil
	}

	row := store.ScheduleDefRow{
		DefID:            mintDefID(),
		Name:             in.Name,
		ParentDefID:      parentDefID,
		Definition:       defJSON,
		Description:      in.Description,
		CreatedByAgentID: ident.AgentID,
		TenantID:         tenantID,
	}
	created, err := s.Store.ScheduleDefCreate(ctx, row)
	if err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}
	// Schedules' fork-auto-promote default: each new fork version
	// REPLACES the prior active version. Pass promote:false to leave
	// the existing pointer in place (rare; the model use-case is
	// "stage a fork, evaluate, decide whether to swap").
	if promote {
		if err := s.Store.ScheduleDefSetActive(ctx, tenantID, in.Name, created.DefID, ident.AgentID, tools.AuthorDefPromoter(ctx)); err != nil {
			return errResult(fmt.Sprintf("fork: promote: %s", err)), nil
		}
	}
	if parentMarked {
		// Seeded even when not promoted: a later seed of this def (a run-now,
		// say) keeps an existing row's count, so writing it now is what stops
		// any later path from starting this def at zero.
		if err := s.Store.ScheduleRunStateSeedWithFireCount(ctx, created.DefID, computeInitialNextRunAt(def, time.Now()), fireCount); err != nil {
			return errResult(fmt.Sprintf("fork: created def %s but could not carry its parent's fire count: %s", created.DefID, err)), nil
		}
	} else if promote {
		// Seed schedule_run_state — see commentary in execCreate.
		_ = s.Store.ScheduleRunStateSeed(ctx, created.DefID, computeInitialNextRunAt(def, time.Now()))
	}
	resp, _ := s.rowResponse(reader, created)
	resp["promoted"] = promote
	resupply.annotate(resp)
	return okJSON(resp)
}

// ---- get / list ----

func (s *ScheduleDef) execGet(ctx context.Context, policy tools.ScheduleDefPolicyValue, in scheduleDefInput) (tools.Result, error) {
	if in.DefID == "" {
		return errResult("get: missing required field: def_id"), nil
	}
	row, err := s.Store.ScheduleDefGet(ctx, in.DefID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return errResult(fmt.Sprintf("get: def_id %q not found", in.DefID)), nil
		}
		return errResult(fmt.Sprintf("get: %s", err)), nil
	}
	// RFC N: refuse cross-tenant reads with the same opaque not-found a
	// missing def returns.
	if !defCallerIsAdmin(ctx) && row.TenantID != tools.RunIdentity(ctx).TenantID {
		return errResult(fmt.Sprintf("get: def_id %q not found", in.DefID)), nil
	}
	if err := s.checkScopeForName(policy, row.Name); err != nil {
		return errResult(err.Error()), nil
	}
	out, whole := s.rowResponse(s.reader(ctx), row)
	out["promoted"] = false
	if whole {
		// The run state names runs and quotes their errors, and the owner is
		// a person: both go with the body.
		if rs := s.runStateResponse(ctx, row.DefID); rs != nil {
			out["run_state"] = rs
		}
		s.addOwners(ctx, []store.ScheduleDefRow{row}, []map[string]any{out})
	}
	return okJSON(out)
}

// runStateResponse is a def's run-time state for `get`: when it fires next,
// how its last run went, what it is running now (active_runs) and what an
// outage dropped (missed_slots). Nil when the def has no state row (never
// promoted). Telemetry only — no credential lives in either table.
func (s *ScheduleDef) runStateResponse(ctx context.Context, defID string) map[string]any {
	st, err := s.Store.ScheduleRunStateGet(ctx, defID)
	if err != nil {
		return nil
	}
	out := map[string]any{
		"next_run_at":  st.NextRunAt.UTC(),
		"fire_count":   st.FireCount,
		"missed_slots": st.MissedSlots,
	}
	// An unset instant or string is left out rather than sent as year 1 or
	// "": a reader takes catch_up_until's presence to mean a backlog drains.
	for k, t := range map[string]time.Time{
		"last_run_at": st.LastRunAt, "paused_until": st.PausedUntil, "slot_at": st.SlotAt,
		"claimed_at": st.ClaimedAt, "finished_at": st.FinishedAt, "catch_up_until": st.CatchUpUntil,
	} {
		if !t.IsZero() {
			out[k] = t.UTC()
		}
	}
	for k, v := range map[string]string{
		"last_run_id": st.LastRunID, "last_status": st.LastStatus, "last_error": st.LastError, "claimed_by": st.ClaimedBy,
	} {
		if v != "" {
			out[k] = v
		}
	}
	active, err := s.Store.ScheduleActiveRunsList(ctx, defID)
	if err != nil {
		active = nil
	}
	if active == nil {
		active = []store.ScheduleActiveRun{}
	}
	out["active_runs"] = active
	return out
}

func (s *ScheduleDef) execList(ctx context.Context, policy tools.ScheduleDefPolicyValue, in scheduleDefInput) (tools.Result, error) {
	if in.Name == "" {
		return errResult("list: missing required field: name"), nil
	}
	if err := s.checkScopeForName(policy, in.Name); err != nil {
		return errResult(err.Error()), nil
	}
	rows, err := s.Store.ScheduleDefListByName(ctx, in.Name)
	if err != nil {
		return errResult(fmt.Sprintf("list: %s", err)), nil
	}
	// RFC N: filter to the caller's own tenant (names are per-tenant now);
	// a substrate:admin sees all.
	tenantID := tools.RunIdentity(ctx).TenantID
	out := make([]map[string]any, 0, len(rows))
	// The rows answered whole, and their answers: what addOwners works on.
	whole, wholeOut := make([]store.ScheduleDefRow, 0, len(rows)), make([]map[string]any, 0, len(rows))
	reader := s.reader(ctx)
	for _, r := range rows {
		if !defCallerIsAdmin(ctx) && r.TenantID != tenantID {
			continue
		}
		m, ok := s.rowResponse(reader, r)
		out = append(out, m)
		if ok {
			whole, wholeOut = append(whole, r), append(wholeOut, m)
		}
	}
	s.addOwners(ctx, whole, wholeOut)
	return okJSONCount(map[string]any{"name": in.Name, "versions": out}, len(out))
}

// addOwners sets each response's acl_owner — the recorded owner, with
// token_retired when the token that wrote it no longer authenticates (RFC HO
// D7). resps[i] answers rows[i]. Read-only: firing is unchanged, a schedule
// outlives its author's token. A failed token lookup only drops
// token_retired.
func (s *ScheduleDef) addOwners(ctx context.Context, rows []store.ScheduleDefRow, resps []map[string]any) {
	owners, err := ScheduleOwners(ctx, s.Store, rows, defCallerIsAdmin(ctx), time.Now())
	if err != nil {
		slog.WarnContext(ctx, "scheduledef: owner token lookup failed", "err", err)
	}
	for i, r := range rows {
		if o, ok := owners[r.DefID]; ok {
			resps[i]["acl_owner"] = o
		}
	}
}

// ---- retire ----

func (s *ScheduleDef) execRetire(ctx context.Context, policy tools.ScheduleDefPolicyValue, in scheduleDefInput) (tools.Result, error) {
	if in.DefID == "" {
		return errResult("retire: missing required field: def_id"), nil
	}
	if in.Retired == nil {
		return errResult("retire: missing required field: retired (true|false)"), nil
	}
	row, err := s.Store.ScheduleDefGet(ctx, in.DefID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return errResult(fmt.Sprintf("retire: def_id %q not found", in.DefID)), nil
		}
		return errResult(fmt.Sprintf("retire: %s", err)), nil
	}
	// RFC N: refuse cross-tenant retire (global by-def_id mutation).
	if !defCallerIsAdmin(ctx) && row.TenantID != tools.RunIdentity(ctx).TenantID {
		return errResult(fmt.Sprintf("retire: def_id %q not found", in.DefID)), nil
	}
	if err := s.checkScopeForName(policy, row.Name); err != nil {
		return errResult(err.Error()), nil
	}
	if err := guardRetireOfActiveDef(ctx, s.Store, defFamilySchedule, s.staticSchedule, row.DefID, row.TenantID, row.Name); err != nil {
		return errResult(err.Error()), nil
	}
	if err := s.Store.ScheduleDefSetRetired(ctx, in.DefID, *in.Retired); err != nil {
		return errResult(fmt.Sprintf("retire: %s", err)), nil
	}
	return okJSON(map[string]any{"def_id": in.DefID, "retired": *in.Retired})
}

// ---- add_hook / remove_hook ----
//
// Both ops are syntactic sugar over fork: fetch the parent definition,
// mutate its on_complete list, persist as a NEW VERSION with full
// lineage + auto-promote. Operators could already do this manually via
// `op: fork` with a full on_complete overlay, but that requires fetch
// → JSON-merge → fork dance from the caller. These ops collapse the
// pattern into one round-trip and use a per-hook input shape so the
// model doesn't have to reconstruct the entire list every time.
//
// Validation invariants preserved (same as fork):
//   - validateScheduleDef on the merged def
//   - required_credentials manifest still enforced
//   - MaxDefinitionBytes still enforced
//   - default-deny scope still enforced (checkScopeForName)
//
// Versioning: each add/remove creates a new fork version (parent_def_id
// linked to the existing active def). The substrate's monotonic
// version counter advances. Lineage is preserved across hook edits.

func (s *ScheduleDef) execAddHook(ctx context.Context, policy tools.ScheduleDefPolicyValue, in scheduleDefInput) (tools.Result, error) {
	if in.DefID == "" {
		return errResult("add_hook: missing required field: def_id (target parent version)"), nil
	}
	if in.Hook == nil {
		return errResult("add_hook: missing required field: hook"), nil
	}
	parent, mergedDef, err := s.loadParentForHookOp(ctx, policy, "add_hook", in.DefID)
	if err != nil {
		return errResult(err.Error()), nil
	}
	// Append the new hook then re-validate. Validation refuses unknown
	// kinds + missing kind-specific fields (channel|server+tool|scope+key)
	// — the existing validateScheduleDef walks every hook in the slice,
	// so the appended one gets checked along with any pre-existing ones.
	mergedDef.OnComplete = append(mergedDef.OnComplete, *in.Hook)
	return s.persistForkFromHookEdit(ctx, parent, mergedDef, "add_hook")
}

func (s *ScheduleDef) execRemoveHook(ctx context.Context, policy tools.ScheduleDefPolicyValue, in scheduleDefInput) (tools.Result, error) {
	if in.DefID == "" {
		return errResult("remove_hook: missing required field: def_id (target parent version)"), nil
	}
	if in.HookIndex == nil {
		return errResult("remove_hook: missing required field: hook_index"), nil
	}
	idx := *in.HookIndex
	parent, mergedDef, err := s.loadParentForHookOp(ctx, policy, "remove_hook", in.DefID)
	if err != nil {
		return errResult(err.Error()), nil
	}
	if idx < 0 || idx >= len(mergedDef.OnComplete) {
		return errResult(fmt.Sprintf("remove_hook: hook_index %d out of range [0..%d)", idx, len(mergedDef.OnComplete))), nil
	}
	// Slice out the indexed hook. Preserves order of the survivors —
	// callers may rely on index stability for subsequent removes.
	mergedDef.OnComplete = append(mergedDef.OnComplete[:idx], mergedDef.OnComplete[idx+1:]...)
	return s.persistForkFromHookEdit(ctx, parent, mergedDef, "remove_hook")
}

// loadParentForHookOp resolves the parent def + decodes its definition
// into mergedScheduleDef. Returns a typed error string for the caller
// to wrap. Checks scope on the parent's name (so an agent with
// `named:weekly-digest` can't edit hooks on `daily-digest`).
func (s *ScheduleDef) loadParentForHookOp(ctx context.Context, policy tools.ScheduleDefPolicyValue, opLabel, defID string) (store.ScheduleDefRow, mergedScheduleDef, error) {
	parent, err := s.Store.ScheduleDefGet(ctx, defID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return store.ScheduleDefRow{}, mergedScheduleDef{}, fmt.Errorf("%s: def_id %q not found", opLabel, defID)
		}
		return store.ScheduleDefRow{}, mergedScheduleDef{}, fmt.Errorf("%s: %s", opLabel, err)
	}
	// RFC N: a hook edit may only target the caller's own tenant's def.
	// Opaque not-found — don't leak another tenant's def existence.
	if !defCallerIsAdmin(ctx) && parent.TenantID != tools.RunIdentity(ctx).TenantID {
		return store.ScheduleDefRow{}, mergedScheduleDef{}, fmt.Errorf("%s: def_id %q not found", opLabel, defID)
	}
	if err := s.checkScopeForName(policy, parent.Name); err != nil {
		return store.ScheduleDefRow{}, mergedScheduleDef{}, err
	}
	var def mergedScheduleDef
	if err := json.Unmarshal(parent.Definition, &def); err != nil {
		return store.ScheduleDefRow{}, mergedScheduleDef{}, fmt.Errorf("%s: decode parent definition: %s", opLabel, err)
	}
	return parent, def, nil
}

// keptOwnerStands refuses a hook edit that would carry over an owner whose
// account was deleted since the parent was written (or that of anyone the
// owner is held to). A fire asks about the owner as of its version's creation
// (runner.TriggerAuthorCheck), so the new version would read as written by
// whoever holds the subject now, and a user created again under it would
// revive the deleted account's schedule.
func (s *ScheduleDef) keptOwnerStands(ctx context.Context, owner *authz.SubjectRef, written time.Time) error {
	if owner == nil {
		return nil
	}
	for _, ref := range append([]authz.SubjectRef{*owner}, owner.HeldTo...) {
		at, marked, err := s.Store.UserLastDeletedAt(ctx, ref.TenantID, ref.Subject)
		if err != nil {
			return fmt.Errorf("the account of the schedule's owner could not be read: %w", err)
		}
		if marked && !at.Before(written) {
			return errors.New("the schedule's owner (or an account it is held to) was deleted after this version was written, and a hook edit by a caller with no subject would keep that owner; fork the schedule to take it over")
		}
	}
	return nil
}

// persistForkFromHookEdit serialises the mutated def, runs the same
// validation chain fork uses, persists as a new version, and
// auto-promotes. Returns the row response with promoted=true.
func (s *ScheduleDef) persistForkFromHookEdit(ctx context.Context, parent store.ScheduleDefRow, def mergedScheduleDef, opLabel string) (tools.Result, error) {
	// A hook edit always makes its version the active one, so it is a promote.
	if err := memberPromoteGuard(ctx, s.Store, defFamilySchedule, s.staticSchedule, opLabel, parent.TenantID, parent.Name); err != nil {
		return errResult(err.Error()), nil
	}
	// A hook edit re-mints the parent's body as a new version; a non-admin
	// must not re-mint (or add hooks to) one whose runs execute elsewhere.
	if res, refused := refuseForeignExecTenant(ctx, opLabel, def.TenantID); refused {
		return res, nil
	}
	if res, refused := refuseRunAsAnotherUser(ctx, opLabel, &def.UserID, false); refused {
		return res, nil
	}
	// The new version fires under the bits it carries. It keeps the parent's
	// and adds the editor's — the most restrictive wins — so a confined editor
	// cannot mint a version that fires unconfined, and an unconfined one does
	// not widen a confined author's schedule by editing a hook.
	def.OperatorKeyRestricted = def.OperatorKeyRestricted || operatorKeyRestrictedFromCtx(ctx, s.Cfg)
	def.Isolated = def.Isolated || tools.AuthorIsolated(ctx)
	// The new version is bound to whoever wrote it, as a fork is: keeping the
	// parent author's rules would let a narrower editor make the trigger fire
	// with authority the editor does not hold. An editor no set binds (open
	// mode) leaves the recorded owner in place — dropping it would unnarrow
	// the trigger.
	if ed := tools.AuthorACLOwner(ctx); ed != nil {
		def.ACLOwner = ed
	} else if err := s.keptOwnerStands(ctx, def.ACLOwner, parent.CreatedAt); err != nil {
		return errResult(fmt.Sprintf("%s: %s", opLabel, err)), nil
	}
	def.UserScopeCredentials = def.UserScopeCredentials && authorMayActAs(ctx, def.UserID)
	stampOperatorLayer(ctx, &def, parent.TenantID)
	if err := validateScheduleDef(def); err != nil {
		return errResult(fmt.Sprintf("%s: %s", opLabel, err)), nil
	}
	if r := triggerSyncWriteRefusal(ctx, "ScheduleDef", def.Delivery, def.DocumentSync, def.UserID); r != nil {
		return *r, nil
	}
	// A hook edit supplies no credentials, so a marker on the parent carries
	// over unchanged (it is in the decoded body) — and so must the parent's
	// fire count, or a hook edit would be a way to reset a max_fires budget.
	parentMarked := def.CaptureDisabled != nil
	// Nor may the editor carry over a literal another member wrote, on the
	// rule a fork follows.
	reader := s.reader(ctx)
	_, dropped, err := reader.inheritedBody(scheduleTriggerRow(parent))
	if err != nil {
		return errResult(fmt.Sprintf("%s: %s", opLabel, err)), nil
	}
	var resupply credentialResupply
	if len(dropped) > 0 {
		for _, k := range dropped {
			delete(def.UserCredentials, k)
		}
		def.markDropped(dropped)
		if resupply, err = resolveCaptureDisabled(&def, nil, scheduleEnvGate(s.Cfg)); err != nil {
			return errResult(fmt.Sprintf("%s: %s", opLabel, err)), nil
		}
	}
	if err := assertRequiredCredentials(def); err != nil {
		return errResult(fmt.Sprintf("%s: %s", opLabel, err)), nil
	}
	fireCount := 0
	if parentMarked {
		if fireCount, err = s.parentFireCount(ctx, parent.DefID); err != nil {
			return errResult(fmt.Sprintf("%s: read the parent's fire count: %s", opLabel, err)), nil
		}
	}
	defJSON, err := json.Marshal(def)
	if err != nil {
		return errResult(fmt.Sprintf("%s: marshal: %s", opLabel, err)), nil
	}
	if s.MaxDefinitionBytes > 0 && len(defJSON) > s.MaxDefinitionBytes {
		return errResult(fmt.Sprintf("%s: definition (%d bytes) exceeds max %d", opLabel, len(defJSON), s.MaxDefinitionBytes)), nil
	}
	ident := tools.RunIdentity(ctx)
	row := store.ScheduleDefRow{
		DefID:            mintDefID(),
		Name:             parent.Name,
		ParentDefID:      parent.DefID,
		Definition:       defJSON,
		Description:      fmt.Sprintf("%s edit (parent v%d)", opLabel, parent.Version),
		CreatedByAgentID: ident.AgentID,
		// RFC N: the hook-edit version stays in the parent's tenant
		// (loadParentForHookOp already refused a cross-tenant parent).
		TenantID: parent.TenantID,
	}
	created, err := s.Store.ScheduleDefCreate(ctx, row)
	if err != nil {
		return errResult(fmt.Sprintf("%s: %s", opLabel, err)), nil
	}
	// Hook edits always auto-promote — there's no "stage and review"
	// use case for a hook addition the way there might be for a major
	// definition rewrite. Operators wanting the staged pattern can
	// use the regular `fork` op with explicit promote:false.
	if err := s.Store.ScheduleDefSetActive(ctx, parent.TenantID, parent.Name, created.DefID, ident.AgentID, tools.AuthorDefPromoter(ctx)); err != nil {
		return errResult(fmt.Sprintf("%s: promote: %s", opLabel, err)), nil
	}
	if parentMarked {
		if err := s.Store.ScheduleRunStateSeedWithFireCount(ctx, created.DefID, computeInitialNextRunAt(def, time.Now()), fireCount); err != nil {
			return errResult(fmt.Sprintf("%s: created def %s but could not carry its parent's fire count: %s", opLabel, created.DefID, err)), nil
		}
	} else {
		_ = s.Store.ScheduleRunStateSeed(ctx, created.DefID, computeInitialNextRunAt(def, time.Now()))
	}
	resp, _ := s.rowResponse(reader, created)
	resp["promoted"] = true
	resupply.annotate(resp)
	return okJSON(resp)
}

// ---- helpers ----

// authorMayActAs reports whether the caller may have a schedule resolve $cred:
// in userID's own scope: an operator (admin, or open-mode / stdio), or the
// user themselves — the one who could have stored that user's credentials.
//
// The user themselves is the authenticated principal's subject when there is
// one: off a run the run identity names no user (the substrate routes stamp a
// synthetic one), and in a run it can name someone else (a draft another user
// created). With no principal — open mode, a run a trigger fired — it is the
// run's user. A run that may not use its own user's scope (a webhook's, whose
// user can come from the delivery) never passes that scope on: a schedule it
// wrote would otherwise launder its restriction away.
func authorMayActAs(ctx context.Context, userID string) bool {
	ri := tools.RunIdentity(ctx)
	if userID == "" || ri.NoUserScope() {
		return false
	}
	if callerHasOperatorAuthority(ctx) {
		return true
	}
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		return p.Subject == userID
	}
	return ri.UserID == userID
}

// stampOperatorLayer sets def.OperatorLayer from who is writing it — server
// authority, applied after the overlay on every write path. It is true only for
// a version that executes in the operator layer (no tenant), is stored there
// (owningTenant ""), and is written by a caller with operator authority. A hook
// edit re-derives it from the EDITOR, not the parent: the editor is the one
// adding hooks that would fire in every tenant, and an admin's edit is the
// "re-save as an admin" that restores a runtime def's reach.
func stampOperatorLayer(ctx context.Context, def *mergedScheduleDef, owningTenant string) {
	def.OperatorLayer = def.TenantID == "" && owningTenant == "" && callerHasOperatorAuthority(ctx)
}

// refuseNonOperatorLayerFanout refuses a create or fork of a consolidation
// fan-out def that would execute in the operator layer without operator
// authority. Such a def would never sweep (the scheduler confines a fan-out
// without the operator_layer bit to tenant ""), so storing it would only hand
// the author a schedule that silently does less than it says. Call after
// stampOperatorLayer.
func refuseNonOperatorLayerFanout(op string, def mergedScheduleDef) (tools.Result, bool) {
	if def.TenantID != "" || def.OperatorLayer || !config.IsConsolidationFanout(def.Metadata) {
		return tools.Result{}, false
	}
	return errValidation(
		fmt.Sprintf("%s: a memory consolidation fan-out with no tenant sweeps every tenant's users, so only an admin can author one", op),
		"ask an admin to author it; a fan-out authored in a tenant consolidates only that tenant's users"), true
}

// staticSchedule reports a static yaml scheduled_runs entry of name, which a member's
// promote may not take over in any tenant (RFC HP D4).
func (s *ScheduleDef) staticSchedule(name string) bool {
	if s.Cfg == nil {
		return false
	}
	_, ok := s.Cfg.ScheduledRuns[name]
	return ok
}

func (s *ScheduleDef) checkScopeForName(policy tools.ScheduleDefPolicyValue, name string) error {
	if len(policy.Scopes) == 0 {
		return fmt.Errorf("ScheduleDef tool: agent has no schedule_def_scopes (default-deny); add `schedule_def_scopes: [...]` to the agent yaml")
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
			if strings.HasPrefix(sc, "named:") {
				if strings.TrimPrefix(sc, "named:") == name {
					return nil
				}
			}
		}
	}
	if err := descendantsRefusal("ScheduleDef", "schedule_def_scopes", policy.Scopes); err != nil {
		return err
	}
	return fmt.Errorf("ScheduleDef tool: name %q not in this agent's schedule_def_scopes (%v)", name, policy.Scopes)
}

func (s *ScheduleDef) buildDefinition(name, parentJSON string, overlay json.RawMessage) (mergedScheduleDef, error) {
	base := mergedScheduleDef{}
	if parentJSON != "" {
		if err := json.Unmarshal([]byte(parentJSON), &base); err != nil {
			return mergedScheduleDef{}, fmt.Errorf("parse parent definition: %w", err)
		}
	} else if static, ok := s.Cfg.ScheduledRuns[name]; ok {
		// Create-with-static-name path is REFUSED in execCreate; this
		// branch handles fork's bootstrap-from-static when no parent
		// JSON yet but a static entry exists.
		base = staticToMergedScheduleDef(static)
	}

	if len(overlay) > 0 {
		if err := checkOverlayKeys(overlay, reflect.TypeOf(mergedScheduleDef{}), defRowKeys); err != nil {
			return mergedScheduleDef{}, err
		}
		var ov mergedScheduleDef
		if err := json.Unmarshal(overlay, &ov); err != nil {
			return mergedScheduleDef{}, fmt.Errorf("parse overlay: %w", err)
		}
		if err := settleMaskedCredentials(base.UserCredentials, ov.UserCredentials); err != nil {
			return mergedScheduleDef{}, err
		}
		base.applyOverlay(ov)
		if overlayClearsUserBearer(overlay, ov.UserBearer) {
			base.UserBearer = ""
		}
	}
	return base, nil
}

// bootstrapStatic writes the yaml entry as the lineage's first version, for a
// fork that finds no parent. It does not make the version active: the yaml
// already answers for the name, and moving the pointer would put the forking
// caller down as the holder of the operator's definition.
func (s *ScheduleDef) bootstrapStatic(ctx context.Context, name string, static config.ScheduledRun) (store.ScheduleDefRow, error) {
	def := staticToMergedScheduleDef(static)
	defJSON, err := json.Marshal(def)
	if err != nil {
		return store.ScheduleDefRow{}, fmt.Errorf("marshal: %w", err)
	}
	ident := tools.RunIdentity(ctx)
	row := store.ScheduleDefRow{
		DefID:                  mintDefID(),
		Name:                   name,
		Definition:             defJSON,
		Description:            "bootstrapped from static cfg.ScheduledRuns",
		CreatedByAgentID:       ident.AgentID,
		BootstrappedFromStatic: true,
		// RFC N: bootstrap lands in the caller's tenant ("" for the boot
		// scheduler-bootstrap identity → the shared base).
		TenantID: ident.TenantID,
	}
	created, err := s.Store.ScheduleDefCreate(ctx, row)
	if err != nil {
		return store.ScheduleDefRow{}, err
	}
	return created, nil
}

// materializeStatic is bootstrapStatic for the boot and the config reload,
// which also put the version in service: the sweeper fires only an active
// version with a run state. It asks the guard and records the promoter as
// every promote does (BootstrapStaticSchedules puts it on the operator plane).
func (s *ScheduleDef) materializeStatic(ctx context.Context, name string, static config.ScheduledRun) error {
	ident := tools.RunIdentity(ctx)
	if err := memberPromoteGuard(ctx, s.Store, defFamilySchedule, s.staticSchedule, "bootstrap", ident.TenantID, name); err != nil {
		return err
	}
	created, err := s.bootstrapStatic(ctx, name, static)
	if err != nil {
		return err
	}
	if err := s.Store.ScheduleDefSetActive(ctx, ident.TenantID, name, created.DefID, ident.AgentID, tools.AuthorDefPromoter(ctx)); err != nil {
		return fmt.Errorf("promote bootstrap: %w", err)
	}
	// Seed schedule_run_state — see commentary in execCreate.
	_ = s.Store.ScheduleRunStateSeed(ctx, created.DefID, computeInitialNextRunAt(staticToMergedScheduleDef(static), time.Now()))
	return nil
}

// BootstrapStaticSchedules materializes every static cfg.ScheduledRuns entry
// that lacks an active substrate version into the substrate (create v1 +
// promote + seed schedule_run_state). This is what lets a yaml-declared
// `scheduled_runs:` entry fire AUTONOMOUSLY — symmetric with a dynamically-
// created ScheduleDef, which already seeds run_state on promoted create. The
// sweeper's due-query is substrate-only (the schedule_run_state ⨝ active ⨝
// defs JOIN), so without this a yaml-only schedule has no run_state row and
// silently never fires until something forks/run-now's it.
//
// Idempotent + fork-respecting + RECONCILING. A name that already has an
// active version is compared against the yaml:
//
//   - identical content → left completely untouched (so restarts don't re-seed
//     or reset next_run_at; this is the overwhelmingly common case).
//   - changed content, lineage `bootstrapped_from_static` → a new version is
//     materialized from the yaml and promoted, and the change is logged. The
//     yaml is the operator's declaration; it must not be permanently shadowed
//     by whatever happened to be materialized first.
//   - changed content, lineage runtime-authored/forked → NOT clobbered. The
//     persisted def wins and a warning names the drift, so the operator can
//     see config and reality disagree instead of guessing.
//
// The reconcile exists because the sweeper's due-query is substrate-only: an
// operator who set `enabled: true` in yaml and restarted kept a disabled
// schedule (`last_status: skipped_disabled`, `fire_count: 0`) with nothing
// anywhere saying why. Silently ignoring operator config is not acceptable;
// re-materializing is, because a bootstrapped def has no runtime authorship to
// lose — it IS the yaml, just a stale copy of it.
//
// Comparison is on CONTENT, both sides canonicalized through mergedScheduleDef
// (see canonicalScheduleDefJSON), not on the stored bytes: that way a struct
// change in a new loomcycle version re-versions at most once, and field-order
// or omitempty churn never counts as an operator edit.
//
// Intended to run ONCE at boot, before the sweeper starts. Returns the count of
// definitions materialized this call (newly seeded + reconciled). nil
// Store/Cfg → no-op.
//
// NOTE (intentional scope): removing a yaml entry still does not retire its
// substrate row — a schedule an operator deleted from yaml keeps firing until
// retired explicitly. That deletion half is deferred deliberately: auto-retiring
// on absence would make a mistyped preset stack silently disable production
// schedules.
func (s *ScheduleDef) BootstrapStaticSchedules(ctx context.Context) (int, error) {
	if s.Store == nil || s.Cfg == nil {
		return 0, nil
	}
	// The operator's configuration, written by the server: with no caller tier
	// the promoter would be recorded as a run, whose name a later run may take.
	ctx = tools.WithCallerTier(ctx, tools.TierOperatorPlane)
	names := make([]string, 0, len(s.Cfg.ScheduledRuns))
	for name := range s.Cfg.ScheduledRuns {
		names = append(names, name)
	}
	sort.Strings(names) // deterministic order for logs + tests
	// RFC N: boot bootstrap operates on the caller's tenant — the
	// scheduler-bootstrap identity carries "" (the shared base every tenant
	// inherits). materializeStatic writes the same tenant.
	tenantID := tools.RunIdentity(ctx).TenantID
	seeded := 0
	for _, name := range names {
		static := s.Cfg.ScheduledRuns[name]
		active, err := s.Store.ScheduleDefGetActive(ctx, tenantID, name)
		if err == nil {
			// Already materialized — reconcile it against the yaml rather than
			// letting the first-materialized copy shadow the operator's config.
			changed, rerr := s.reconcileStaticSchedule(ctx, name, static, active)
			if rerr != nil {
				return seeded, fmt.Errorf("bootstrap %q: reconcile: %w", name, rerr)
			}
			if changed {
				seeded++
			}
			continue
		}
		var nf *store.ErrNotFound
		if !errors.As(err, &nf) {
			return seeded, fmt.Errorf("bootstrap %q: get active: %w", name, err)
		}
		if berr := s.materializeStatic(ctx, name, static); berr != nil {
			return seeded, fmt.Errorf("bootstrap %q: %w", name, berr)
		}
		seeded++
	}
	return seeded, nil
}

// reconcileStaticSchedule brings an already-materialized schedule back in line
// with its yaml. Returns whether a new version was promoted. See
// BootstrapStaticSchedules for the policy; this is the mechanism.
func (s *ScheduleDef) reconcileStaticSchedule(ctx context.Context, name string, static config.ScheduledRun, active store.ScheduleDefRow) (bool, error) {
	want := staticToMergedScheduleDef(static)
	wantJSON, err := canonicalScheduleDefJSON(want)
	if err != nil {
		return false, fmt.Errorf("marshal yaml def: %w", err)
	}
	var cur mergedScheduleDef
	if err := json.Unmarshal(active.Definition, &cur); err != nil {
		// A definition this method can't parse is one it must not try to
		// repair — re-materializing would discard content we can't even read.
		slog.WarnContext(ctx, "scheduler: schedule's active definition is unparseable; leaving it alone", "schedule", name, "err", err)
		return false, nil
	}
	curJSON, err := canonicalScheduleDefJSON(cur)
	if err != nil {
		return false, fmt.Errorf("marshal active def: %w", err)
	}
	if bytes.Equal(wantJSON, curJSON) {
		return false, nil // the common case: nothing to do, don't touch next_run_at
	}

	// Preserve the runtime-authored layer. A def someone forked or authored at
	// runtime represents a deliberate override; the yaml must not clobber it.
	// But it must not shadow the operator SILENTLY either — that is the whole
	// bug — so name the drift and say how to give the yaml back.
	if !active.BootstrappedFromStatic {
		slog.WarnContext(ctx, "scheduler: schedule yaml differs from the active definition, but that definition was authored or forked at runtime — the persisted def WINS. Retire it (ScheduleDef op=retire) to let the yaml re-materialize.",
			append([]any{"schedule", name}, scheduleEnabledDriftAttrs(want, cur)...)...)
		return false, nil
	}

	if err := s.materializeStatic(ctx, name, static); err != nil {
		return false, err
	}
	slog.InfoContext(ctx, "scheduler: schedule yaml changed since it was materialized — promoted a new version from the yaml",
		append([]any{"schedule", name}, scheduleEnabledDriftAttrs(want, cur)...)...)
	return true, nil
}

// scheduleEnabledDriftAttrs returns the log attrs `yaml_enabled=true
// active_enabled=false` when the two disagree on `enabled`, else nil. Called
// only on the drift paths. `enabled` gets this treatment specifically because it is the
// field whose drift is invisible from the outside — a disabled schedule looks
// exactly like a schedule that simply has not fired yet.
func scheduleEnabledDriftAttrs(want, cur mergedScheduleDef) []any {
	if want.Enabled == nil || cur.Enabled == nil || *want.Enabled == *cur.Enabled {
		return nil
	}
	return []any{"yaml_enabled", *want.Enabled, "active_enabled", *cur.Enabled}
}

// canonicalScheduleDefJSON renders a mergedScheduleDef through the CURRENT
// struct shape, so the comparison is on content rather than on stored bytes.
// Re-marshalling the persisted definition this way means an added/removed field
// in a new loomcycle version cannot masquerade as an operator edit forever — at
// worst it re-versions once, with the correct content.
func canonicalScheduleDefJSON(def mergedScheduleDef) ([]byte, error) {
	return json.Marshal(def)
}

// validateScheduleDef performs the substrate-side cron + on_complete
// computeInitialNextRunAt picks the cron from the def + computes the
// first fire moment strictly after `now`. Returns now+1h on resolve
// failure (matching the sweeper's same fallback in scheduler.fireOne)
// so a malformed def that somehow passes validation still parks
// instead of either crashing or re-firing every tick.
//
// This MUST be called after every ScheduleDefSetActive in the tool's
// create / fork / bootstrap paths — without seeding schedule_run_state,
// the sweeper's three-way JOIN query returns no rows for the def and
// nothing fires, regardless of `enabled` or cron syntax.
func computeInitialNextRunAt(def mergedScheduleDef, now time.Time) time.Time {
	fallback := now.Add(1 * time.Hour)
	expr := def.Schedule
	if expr == "" {
		// user_tier_schedules path: pick by def.UserTier if set; if
		// no tier supplied (which is itself a fork-time bug), park.
		if def.UserTier == "" || len(def.UserTierSchedules) == 0 {
			return fallback
		}
		var ok bool
		expr, ok = def.UserTierSchedules[def.UserTier]
		if !ok {
			return fallback
		}
	}
	parsed, err := cron.ParseStandard(expr)
	if err != nil {
		return fallback
	}
	loc := time.UTC
	if def.Timezone != "" {
		if l, err := time.LoadLocation(def.Timezone); err == nil {
			loc = l
		}
	}
	return parsed.Next(now.In(loc))
}

// validation that complements the boot-time config validator. Catches
// runtime-supplied overlays that would otherwise produce broken
// schedule rows the sweeper can't fire.
func validateScheduleDef(def mergedScheduleDef) error {
	if err := config.CheckTriggerUserBearer(def.UserBearer); err != nil {
		return err
	}
	// RFC CY delivery target. Same rule as the yaml validator
	// (config.validateScheduleDelivery): the run-shaped fields are REFUSED on
	// a channel tick rather than ignored, because a prompt that is never sent
	// or an on_complete that never fires is a setting the author believes they
	// made.
	switch def.Delivery {
	case "", "run":
		if def.Agent == "" {
			return fmt.Errorf("agent: required")
		}
		if def.Channel != "" {
			return fmt.Errorf("delivery=run forbids channel (set delivery: channel to publish instead of running)")
		}
		if def.hasTeamFields() {
			return fmt.Errorf("delivery=run forbids team, vars and input (set delivery: team to start a team walk instead of running)")
		}
	case "sync":
		if err := config.CheckTriggerDocumentSync(def.DocumentSync); err != nil {
			return err
		}
		if field := config.ScheduleSyncDeliveryForbids(def.Agent, def.Channel, len(def.Prompt) > 0, len(def.OnComplete) > 0,
			len(def.RequiredCredentials) > 0 || len(def.UserCredentials) > 0 || len(def.UserCredentialsFromEnv) > 0 || def.UserBearer != "",
			len(def.Metadata) > 0, def.hasTeamFields()); field != "" {
			return fmt.Errorf("delivery=sync forbids %s", field)
		}
	case "team":
		if err := config.CheckScheduleTeamDelivery(def.Team, def.Vars); err != nil {
			return err
		}
		// The same refusals a channel tick makes, for the same reason: each
		// of these configures an agent run, and a team tick starts a walk.
		if def.Agent != "" {
			return fmt.Errorf("delivery=team forbids agent (the walk runs the team's own members)")
		}
		if def.Channel != "" {
			return fmt.Errorf("delivery=team forbids channel (set delivery: channel to publish instead)")
		}
		if len(def.Prompt) > 0 {
			return fmt.Errorf("delivery=team forbids prompt (nothing reads it — the walk starts with input, and its prompts read vars)")
		}
		if len(def.OnComplete) > 0 {
			return fmt.Errorf("delivery=team forbids on_complete (a team schedule dispatches no hooks — put what follows the walk in the team's own hooks)")
		}
		if len(def.RequiredCredentials) > 0 || len(def.UserCredentials) > 0 || len(def.UserCredentialsFromEnv) > 0 || def.UserBearer != "" {
			return fmt.Errorf("delivery=team forbids credentials (they are handed to one agent run, and a walk's members resolve their own)")
		}
		if len(def.Metadata) > 0 {
			return fmt.Errorf("delivery=team forbids metadata (nothing reads it — pass values to the walk in vars)")
		}
	case "channel":
		if def.Channel == "" {
			return fmt.Errorf("delivery=channel requires channel")
		}
		if err := config.CheckChannelTarget(def.Channel); err != nil {
			return err
		}
		if def.hasTeamFields() {
			return fmt.Errorf("delivery=channel forbids team, vars and input (set delivery: team to start a team walk instead of publishing)")
		}
		if def.Agent != "" {
			return fmt.Errorf("delivery=channel forbids agent (a channel tick starts no run)")
		}
		if len(def.Prompt) > 0 {
			return fmt.Errorf("delivery=channel forbids prompt (nothing reads it — put the tick's content in metadata)")
		}
		if len(def.OnComplete) > 0 {
			return fmt.Errorf("delivery=channel forbids on_complete (there is no run to complete — the publish IS the delivery)")
		}
		if len(def.RequiredCredentials) > 0 || len(def.UserCredentials) > 0 || len(def.UserCredentialsFromEnv) > 0 || def.UserBearer != "" {
			return fmt.Errorf("delivery=channel forbids credentials (they exist to authorize a run, and no run fires)")
		}
	default:
		return fmt.Errorf("unknown delivery %q (want run, channel, team or sync)", def.Delivery)
	}
	if def.Delivery != "sync" && def.DocumentSync != nil {
		return fmt.Errorf("document_sync is read only by delivery: sync")
	}
	if def.Schedule != "" && len(def.UserTierSchedules) > 0 {
		return fmt.Errorf("cannot set both schedule and user_tier_schedules (pick one)")
	}
	if def.Schedule != "" {
		if _, err := cron.ParseStandard(def.Schedule); err != nil {
			return fmt.Errorf("invalid cron expression %q: %w", def.Schedule, err)
		}
	}
	for tier, cronExpr := range def.UserTierSchedules {
		if _, err := cron.ParseStandard(cronExpr); err != nil {
			return fmt.Errorf("user_tier_schedules.%s: invalid cron %q: %w", tier, cronExpr, err)
		}
	}
	if def.CatchUpMax < 0 || def.CatchUpMax > config.MaxScheduleCatchUp {
		return fmt.Errorf("catch_up_max must be between 0 and %d", config.MaxScheduleCatchUp)
	}
	if err := config.CheckScheduleConcurrencyPolicy(def.ConcurrencyPolicy, def.Delivery); err != nil {
		return err
	}
	for i, h := range def.OnComplete {
		switch h.Kind {
		case "channel.publish":
			if h.Channel == "" {
				return fmt.Errorf("on_complete[%d]: channel required for channel.publish", i)
			}
			if err := config.CheckChannelTarget(h.Channel); err != nil {
				return fmt.Errorf("on_complete[%d]: %w", i, err)
			}
		case "mcp.call":
			if h.Server == "" || h.Tool == "" {
				return fmt.Errorf("on_complete[%d]: server + tool required for mcp.call", i)
			}
		case "memory.set":
			if h.Scope == "" || h.Key == "" {
				return fmt.Errorf("on_complete[%d]: scope + key required for memory.set", i)
			}
		default:
			return fmt.Errorf("on_complete[%d]: unknown kind %q", i, h.Kind)
		}
		if err := config.CheckHookIncludeResult(h.Kind, h.IncludeResult); err != nil {
			return fmt.Errorf("on_complete[%d]: %w", i, err)
		}
	}
	return nil
}

// assertRequiredCredentials checks the def's required_credentials
// manifest against the credentials map present in the merged def.
// Fork-time enforcement: a fork against a template that declares
// required_credentials: [jobs, slack] but supplies user_credentials:
// {jobs: ...} only is refused. RFC E sharp edge: loud-fail at fork
// time, not silent ingestion-time failure when the sweeper fires.
func assertRequiredCredentials(def mergedScheduleDef) error {
	if len(def.RequiredCredentials) == 0 {
		return nil
	}
	for _, key := range def.RequiredCredentials {
		v, ok := def.UserCredentials[key]
		if !ok || v == "" {
			return fmt.Errorf("required credential %q missing from user_credentials (template required: %v)", key, def.RequiredCredentials)
		}
	}
	return nil
}

// resolveCaptureDisabled applies a fork's overlay to the capture_disabled
// marker the def inherited from its parent. A key counts as re-supplied when
// the OVERLAY gives it a value the fire path will use (see
// credentialsStillMissing) — not when the parent happens to hold an env source
// for it already, since the parent's literal was what it was authored to fire
// with. Every key re-supplied: the marker is dropped and the overlay's
// `enabled` stands. Otherwise the marker keeps the keys still missing and the
// def stays disabled whatever the overlay says. The result's Marked reports
// whether the parent was marked — which is what makes the fork inherit the
// parent's fire count.
func resolveCaptureDisabled(def *mergedScheduleDef, overlay json.RawMessage, gate credentialEnvGate) (credentialResupply, error) {
	if def.CaptureDisabled == nil {
		return credentialResupply{}, nil
	}
	r, err := credentialsStillMissing(def.CaptureDisabled.StrippedCredentials, overlay, gate)
	if err != nil {
		return r, err
	}
	if len(r.Missing) == 0 {
		def.CaptureDisabled = nil
		return r, nil
	}
	def.CaptureDisabled = &mergedScheduleCaptureDisabled{StrippedCredentials: r.Missing}
	off := false
	def.Enabled = &off
	return r, nil
}

// credentialEnvGate is what a trigger's fire path will actually read through
// user_credentials_from_env: a name on its allowlist whose variable is set.
// The fire path skips any other name with only a log line, so counting one as
// a re-supply would re-enable a def that then fires without the credential —
// and, for a schedule, spends its max_fires on those fires.
type credentialEnvGate struct {
	allowlist map[string]bool
	// verifies names the variables yaml webhooks verify deliveries with, which
	// allowlist leaves out whatever the operator listed.
	verifies map[string]bool
	// knobs names the operator setting(s) that allowlist a name, for the
	// reason a re-supply did not count.
	knobs string
}

func (g credentialEnvGate) resolves(envName string) bool {
	return g.allowlist[envName] && !config.IsInfraSecretEnv(envName) && os.Getenv(envName) != ""
}

// checkNames refuses, at create and fork, a user_credentials_from_env variable
// the fire path would skip, so the author is told now and not by a log line.
// merged is the map the new version stores.
//
//   - One of loomcycle's own secrets, or a variable a yaml webhook verifies
//     deliveries with, is refused wherever it comes from, the parent included:
//     a fork drops it with an empty value. The refusal says which, since the
//     operator may well have listed the name; it speaks of that name alone.
//   - A variable the overlay names must be on the operator's list. One carried
//     over from the parent is kept and skipped when the def fires: refusing it
//     would also refuse a fork that only disables a def stored earlier. An
//     overlay that repeats the parent's name for a key carries it over too: the
//     Web UI's form sends the whole map back. parentBody is the parent's
//     definition, nil on a create.
//
// unsupplied lists the keys a capture_disabled marker still waits for. Their
// def stays disabled and the answer already says why (unusable_credentials).
func (g credentialEnvGate) checkNames(merged map[string]string, parentBody, overlay json.RawMessage, unsupplied []string) error {
	for _, k := range slices.Sorted(maps.Keys(merged)) {
		if config.IsInfraSecretEnv(merged[k]) {
			return fmt.Errorf("user_credentials_from_env[%q]: %s is one of loomcycle's own secrets and is never handed to a run: send an empty value for this key to drop it", k, merged[k])
		}
		if g.verifies[merged[k]] {
			return fmt.Errorf("user_credentials_from_env[%q]: %s verifies webhook deliveries and is never handed to a run: send an empty value for this key to drop it, and store the value as a credential named in user_credentials as \"$cred:<name>\"", k, merged[k])
		}
	}
	var parent, ov struct {
		UserCredentialsFromEnv map[string]string `json:"user_credentials_from_env"`
	}
	if len(parentBody) > 0 {
		if err := json.Unmarshal(parentBody, &parent); err != nil {
			return fmt.Errorf("parse parent definition: %w", err)
		}
	}
	if len(overlay) > 0 {
		if err := json.Unmarshal(overlay, &ov); err != nil {
			return fmt.Errorf("parse overlay: %w", err)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(ov.UserCredentialsFromEnv)) {
		envName := ov.UserCredentialsFromEnv[k]
		if envName == "" || envName == parent.UserCredentialsFromEnv[k] || g.allowlist[envName] || slices.Contains(unsupplied, k) {
			continue
		}
		return fmt.Errorf("user_credentials_from_env[%q]: env var %s is not in %s: an operator must list it before a runtime definition may use it", k, envName, g.knobs)
	}
	return nil
}

// scheduleEnvGate mirrors the scheduler's fire path, which main wires with
// the same SchedulerCredentialEnvAllowlist.
func scheduleEnvGate(cfg *config.Config) credentialEnvGate {
	return credentialEnvGate{
		allowlist: cfg.SchedulerCredentialEnvAllowlist(),
		verifies:  cfg.WebhookVerificationEnvs(),
		knobs:     "LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST",
	}
}

// credentialResupply is how an overlay fared against a capture_disabled
// marker.
type credentialResupply struct {
	// Marked: the def carried a marker before the overlay.
	Marked bool
	// Missing: the stripped keys still not re-supplied, in listed order.
	Missing []string
	// Unusable: one "key: reason" line per Missing key the overlay DID name,
	// with a value the fire path will not use.
	Unusable []string
}

// annotate adds the still-missing keys, and why a named one did not count, to
// a create/fork result. Both tools use the same result keys.
func (r credentialResupply) annotate(resp map[string]any) {
	if len(r.Missing) > 0 {
		resp["disabled_until_credentials_supplied"] = r.Missing
	}
	if len(r.Unusable) > 0 {
		resp["unusable_credentials"] = r.Unusable
	}
}

// credentialsStillMissing returns the stripped credential keys a fork's
// overlay does NOT re-supply, in their listed order. Only the overlay counts,
// and only a value the fire path will use: a user_credentials value that is
// not blank, or a user_credentials_from_env name the gate resolves. A key the
// overlay named with an unusable value gets a reason. The reason names the
// env variable, never its value, and deliberately does not say which of "not
// allowlisted" or "unset" applies. The ScheduleDef and WebhookDef forks share
// it, so a marker clears on the same rule for both.
func credentialsStillMissing(stripped []string, overlay json.RawMessage, gate credentialEnvGate) (credentialResupply, error) {
	r := credentialResupply{Marked: true}
	var ov struct {
		UserCredentials        map[string]string `json:"user_credentials"`
		UserCredentialsFromEnv map[string]string `json:"user_credentials_from_env"`
	}
	if len(overlay) > 0 {
		if err := json.Unmarshal(overlay, &ov); err != nil {
			return r, fmt.Errorf("parse overlay: %w", err)
		}
	}
	for _, k := range stripped {
		literal, hasLiteral := ov.UserCredentials[k]
		envName := ov.UserCredentialsFromEnv[k]
		if (strings.TrimSpace(literal) != "" && literal != literalCredentialMask) || (envName != "" && gate.resolves(envName)) {
			continue
		}
		r.Missing = append(r.Missing, k)
		switch {
		case envName != "":
			r.Unusable = append(r.Unusable, fmt.Sprintf("%s: env var %s is not in %s, or is unset", k, envName, gate.knobs))
		case hasLiteral:
			r.Unusable = append(r.Unusable, fmt.Sprintf("%s: the user_credentials value is blank", k))
		}
	}
	return r, nil
}

// parentFireCount reads the fire count a new version of a marked def must
// start from. A parent with no run state has never fired: 0.
func (s *ScheduleDef) parentFireCount(ctx context.Context, parentDefID string) (int, error) {
	st, err := s.Store.ScheduleRunStateGet(ctx, parentDefID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return 0, nil
		}
		return 0, err
	}
	return st.FireCount, nil
}

// ---- response shape ----

func (s *ScheduleDef) reader(ctx context.Context) *triggerDefReader {
	return newTriggerDefReader(ctx, s.Store, defFamilySchedule, s.staticSchedule, func(id string) (triggerDefRow, error) {
		row, err := s.Store.ScheduleDefGet(ctx, id)
		return scheduleTriggerRow(row), err
	})
}

func scheduleTriggerRow(row store.ScheduleDefRow) triggerDefRow {
	return triggerDefRow{DefID: row.DefID, Name: row.Name, TenantID: row.TenantID, ParentDefID: row.ParentDefID,
		Definition: row.Definition, BootstrappedFromStatic: row.BootstrappedFromStatic}
}

// rowResponse is a row as v's caller may read it, and whether the body is in
// it. Every answer that carries a row goes through it.
func (s *ScheduleDef) rowResponse(v *triggerDefReader, row store.ScheduleDefRow) (map[string]any, bool) {
	m := map[string]any{
		"def_id":                   row.DefID,
		"name":                     row.Name,
		"version":                  row.Version,
		"parent_def_id":            row.ParentDefID,
		"description":              row.Description,
		"created_at":               row.CreatedAt.UTC().Format("2006-01-02T15:04:05.000000000Z"),
		"created_by_agent_id":      row.CreatedByAgentID,
		"retired":                  row.Retired,
		"bootstrapped_from_static": row.BootstrappedFromStatic,
	}
	whole := v.shape(m, scheduleTriggerRow(row))
	return m, whole
}

// ---- mergedScheduleDef: the JSON-tagged persistence shape ----
//
// Same conceptual fields as config.ScheduledRun but with JSON tags
// (snake_case) for the substrate-write path. The lookup.SubstrateScheduleDef
// adapter mirrors this exactly for read-side round-trip; a drift
// test pins parity.
//
// One additional field beyond config.ScheduledRun: UserCredentials.
// Forks need a place to store the per-fork credentials map (the
// counterpart to RFC F's RunInput.UserCredentials at the wire). The
// scheduler reads this when building RunInput from the schedule row.
type mergedScheduleDef struct {
	// Delivery / Channel are the RFC CY tick target: "" / "run" invokes the
	// agent, "channel" publishes to Channel and starts no run.
	Delivery            string                    `json:"delivery,omitempty"`
	Channel             string                    `json:"channel,omitempty"`
	Agent               string                    `json:"agent,omitempty"`
	Prompt              []mergedSchedulePromptSeg `json:"prompt,omitempty"`
	Schedule            string                    `json:"schedule,omitempty"`
	UserTierSchedules   map[string]string         `json:"user_tier_schedules,omitempty"`
	RequiredCredentials []string                  `json:"required_credentials,omitempty"`
	Timezone            string                    `json:"timezone,omitempty"`
	// Enabled is *bool (not bool) because the overlay-merge path
	// distinguishes "overlay omits the field" (leave parent's value
	// alone) from "overlay sets enabled:false explicitly" (disable
	// the fork). With a plain bool, the JSON zero value (false)
	// silently clobbered the parent's enabled:true on any partial
	// overlay — fix landed alongside TestScheduleDefTool_Fork
	// PreservesEnabledWhenOverlayOmits.
	Enabled    *bool `json:"enabled,omitempty"`
	CatchUpMax int   `json:"catch_up_max,omitempty"`
	// MaxFires is the lifetime fire-count cap (RFC S / F36). *int (not int,
	// like Enabled is *bool) so a fork overlay can DISTINGUISH "field
	// omitted → inherit the parent's cap" from "explicitly {max_fires:0} →
	// reset to unbounded". nil = unbounded; non-nil 0 = explicitly
	// unbounded; N > 0 auto-retires the def after its Nth fire. The
	// read-side mirrors (SubstrateScheduleDef / scheduler.scheduleDef) keep
	// plain int — nil and 0 are both "unbounded" once stored, so they need
	// no such distinction.
	MaxFires *int   `json:"max_fires,omitempty"`
	UserID   string `json:"user_id,omitempty"`
	// ConcurrencyPolicy is forbid | allow | replace; "" = forbid (RFC DZ).
	// omitempty keeps every def written before it byte-identical.
	ConcurrencyPolicy string `json:"concurrency_policy,omitempty"`
	// UserTier is the fork-time tier pick for templates with
	// user_tier_schedules. The scheduler's ResolveCron uses it to
	// select which cron expression to fire from the per-tier map.
	// Empty when the def has an explicit `schedule:` (no tier-pick
	// needed). The primary RFC E use case (JobEmber per-user fork
	// at high/middle/low tier) requires this field to round-trip
	// through the substrate — without it the sweeper can't resolve
	// which cron to use and parks the def with "tier missing" errors.
	UserTier               string            `json:"user_tier,omitempty"`
	UserCredentials        map[string]string `json:"user_credentials,omitempty"`
	UserCredentialsFromEnv map[string]string `json:"user_credentials_from_env,omitempty"`
	// UserBearer is the fired run's bearer, a "$cred:<name>" reference
	// resolved for each MCP request (config.CheckTriggerUserBearer).
	UserBearer string               `json:"user_bearer,omitempty"`
	OnComplete []mergedScheduleHook `json:"on_complete,omitempty"`
	// Metadata is NON-SECRET structured metadata passed to the agent as
	// TRUSTED (def-authored) via RunInput.Metadata. Per-fork (e.g. a repo
	// per fork) falls out of the overlay. Not for secrets (UserCredentials*).
	Metadata map[string]any `json:"metadata,omitempty"`
	// TenantID is the tenant the fired run EXECUTES as (RFC N follow-up).
	// Flows to RunInput.TenantID. Per-fork tenant falls out of the overlay.
	TenantID string `json:"tenant_id,omitempty"`
	// OperatorKeyRestricted is the RFC AX negative permission bit CAPTURED from
	// the authoring principal at create/fork (server authority, NOT overlay-set).
	// The scheduler copies it into RunInput so a fired run keeps its creator's
	// restriction (anti-bypass). NOT part of any content hash (schedules have no
	// content_sha256); omitempty keeps gate-off def bodies byte-identical.
	OperatorKeyRestricted bool `json:"operator_key_restricted,omitempty"`
	// Isolated is the RFC BX P2b confinement bit CAPTURED from the authoring
	// principal at create/fork (server authority, NOT overlay-set). The scheduler
	// copies it into RunInput so a fired run keeps its creator's confinement
	// (anti-bypass). NOT part of any content hash; omitempty keeps pre-P2b def
	// bodies byte-identical. Drift-tested against scheduler.scheduleDef /
	// SubstrateScheduleDef.
	Isolated bool `json:"isolated,omitempty"`
	// ACLOwner is whose access-control set (RFC EY) binds each fire (RFC EZ
	// §1.5): the author's, captured at create/fork (server authority — applyOverlay
	// never copies it, so an overlay can neither set nor clear it). The fire
	// compiles that subject's CURRENT set and narrows the run by it. Absent on a
	// yaml-bootstrapped def and on one written with no set in force: those fire
	// on Isolated / OperatorKeyRestricted alone, as before. Drift-tested against
	// scheduler.scheduleDef / SubstrateScheduleDef.
	ACLOwner *authz.SubjectRef `json:"acl_owner,omitempty"`
	// UserScopeCredentials is captured at create/fork (server authority, never
	// overlay-set): the author is an operator, or user_id is the author's own.
	// Only then does a fired run resolve $cred: in user_id's own scope — else
	// whoever writes a schedule for bob would send bob's personal credentials.
	// A hook edit keeps it only when its editor qualifies too. Omitted (false)
	// on every def written before it existed: those resolve without the user's
	// scope until re-saved.
	UserScopeCredentials bool `json:"user_scope_credentials,omitempty"`
	// CaptureDisabled is the marker a snapshot restore writes on a def whose
	// literal user_credentials values were stripped from the snapshot (they
	// never travel). Server authority: only restore sets it, and applyOverlay
	// never copies it, so an overlay can neither set nor clear it. A fork of
	// a marked def inherits its fire_count, and the marker clears only when
	// the fork re-supplies EVERY listed key — until then the def stays
	// disabled, so no trigger fires without the credentials it was authored
	// with, and re-enabling never hands a max_fires budget back.
	CaptureDisabled *mergedScheduleCaptureDisabled `json:"capture_disabled,omitempty"`
	// Team / Vars / Input are the delivery=team target: the team whose walk a
	// tick starts (detached), the walk's variable values as LITERALS, and its
	// optional input. Whether the team exists and declares these names is
	// checked when the tick fires, in the def's own tenant.
	Team  string            `json:"team,omitempty"`
	Vars  map[string]string `json:"vars,omitempty"`
	Input string            `json:"input,omitempty"`
	// DocumentSync is the delivery=sync target (RFC IC P4): the bound
	// document or folder a tick syncs, acting as the def's author.
	DocumentSync *config.TriggerDocumentSync `json:"document_sync,omitempty"`
	// OperatorLayer records that this version was written with no tenant by a
	// caller holding operator authority (callerHasOperatorAuthority). A
	// consolidation fan-out with no tenant sweeps EVERY tenant, running its
	// agent and prompt as each discovered user, so tenant "" alone cannot be
	// the test: a tenant-less config principal, or an agent in a run that
	// executes in "", can write such a def too. Server authority: create, fork
	// and the hook edits stamp it unconditionally after the overlay, and
	// applyOverlay never copies it, so an overlay can neither set nor clear it.
	// omitempty keeps every other def body byte-identical.
	OperatorLayer bool `json:"operator_layer,omitempty"`
}

// hasTeamFields reports whether the def sets any field only a team delivery
// reads.
func (d mergedScheduleDef) hasTeamFields() bool {
	return d.Team != "" || len(d.Vars) > 0 || d.Input != ""
}

// markDropped lists credential keys this version did not take over from its
// parent on the capture_disabled marker. Only a run takes credentials; a def
// with another delivery lost nothing.
func (d *mergedScheduleDef) markDropped(dropped []string) {
	if len(dropped) == 0 || (d.Delivery != "" && d.Delivery != "run") {
		return
	}
	var listed []string
	if d.CaptureDisabled != nil {
		listed = d.CaptureDisabled.StrippedCredentials
	}
	d.CaptureDisabled = &mergedScheduleCaptureDisabled{StrippedCredentials: withDropped(listed, dropped)}
}

// mergedScheduleCaptureDisabled lists the credential keys a snapshot stripped,
// or a fork may not carry over, and no version has supplied since.
type mergedScheduleCaptureDisabled struct {
	StrippedCredentials []string `json:"stripped_credentials,omitempty"`
}

// mergedSchedulePromptSeg mirrors config.ScheduledRunSegment with JSON tags.
type mergedSchedulePromptSeg struct {
	Role    string                           `json:"role,omitempty"`
	Content []mergedSchedulePromptSegContent `json:"content,omitempty"`
}

// mergedSchedulePromptSegContent mirrors config.ScheduledRunSegmentContent.
type mergedSchedulePromptSegContent struct {
	Type string `json:"type,omitempty"`
	Text string `json:"text,omitempty"`
	Kind string `json:"kind,omitempty"`
}

// mergedScheduleHook mirrors config.ScheduledRunHook.
type mergedScheduleHook struct {
	Kind    string                 `json:"kind,omitempty"`
	Channel string                 `json:"channel,omitempty"`
	Server  string                 `json:"server,omitempty"`
	Tool    string                 `json:"tool,omitempty"`
	Scope   string                 `json:"scope,omitempty"`
	Key     string                 `json:"key,omitempty"`
	Args    map[string]interface{} `json:"args,omitempty"`
	Payload map[string]interface{} `json:"payload,omitempty"`
	// IncludeResult: channel.publish adds the run's answer (RFC HR D17).
	IncludeResult bool `json:"include_result,omitempty"`
}

func (d *mergedScheduleDef) applyOverlay(ov mergedScheduleDef) {
	if ov.Agent != "" {
		d.Agent = ov.Agent
	}
	if ov.Prompt != nil {
		d.Prompt = ov.Prompt
	}
	if ov.Schedule != "" {
		d.Schedule = ov.Schedule
		// Mutual-exclusion: explicit schedule clears tier schedules.
		d.UserTierSchedules = nil
	}
	if ov.UserTierSchedules != nil {
		d.UserTierSchedules = ov.UserTierSchedules
		d.Schedule = ""
	}
	if ov.RequiredCredentials != nil {
		d.RequiredCredentials = ov.RequiredCredentials
	}
	if ov.Timezone != "" {
		d.Timezone = ov.Timezone
	}
	if ov.Enabled != nil {
		d.Enabled = ov.Enabled
	}
	if ov.CatchUpMax != 0 {
		d.CatchUpMax = ov.CatchUpMax
	}
	if ov.ConcurrencyPolicy != "" {
		d.ConcurrencyPolicy = ov.ConcurrencyPolicy
	}
	if ov.MaxFires != nil {
		// Non-nil (incl. an explicit 0) overrides; nil = overlay omitted
		// the field → inherit the parent's cap. This is what lets a fork
		// LIFT a cap with {max_fires:0}, per the tool's documented contract.
		d.MaxFires = ov.MaxFires
	}
	if ov.UserID != "" {
		d.UserID = ov.UserID
	}
	if ov.UserTier != "" {
		d.UserTier = ov.UserTier
	}
	// Credentials maps: partial-merge so fork-with-{slack: "<new>"}
	// preserves the parent's {jobs, telegram}. Matches RFC E's
	// worked-example step 6 ("substrate MERGES with the parent fork's
	// credential map").
	if len(ov.UserCredentials) > 0 {
		if d.UserCredentials == nil {
			d.UserCredentials = make(map[string]string, len(ov.UserCredentials))
		}
		for k, v := range ov.UserCredentials {
			d.UserCredentials[k] = v
		}
	}
	if ov.UserBearer != "" {
		d.UserBearer = ov.UserBearer
	}
	if len(ov.UserCredentialsFromEnv) > 0 {
		if d.UserCredentialsFromEnv == nil {
			d.UserCredentialsFromEnv = make(map[string]string, len(ov.UserCredentialsFromEnv))
		}
		for k, v := range ov.UserCredentialsFromEnv {
			d.UserCredentialsFromEnv[k] = v
		}
	}
	if ov.OnComplete != nil {
		d.OnComplete = ov.OnComplete
	}
	if ov.Metadata != nil {
		d.Metadata = ov.Metadata
	}
	if ov.TenantID != "" {
		d.TenantID = ov.TenantID
	}
	if ov.Delivery != "" {
		d.Delivery = ov.Delivery
		// A fork that moves the def off delivery=sync drops its target, which
		// no other delivery reads (an overlay cannot send a null).
		if ov.Delivery != "sync" {
			d.DocumentSync = nil
		}
	}
	if ov.Channel != "" {
		d.Channel = ov.Channel
	}
	if ov.Team != "" {
		d.Team = ov.Team
	}
	// Replaced wholesale, not merged key by key: the set of variables a tick
	// supplies is one statement, and a fork that names fewer means fewer.
	if ov.Vars != nil {
		d.Vars = ov.Vars
	}
	if ov.Input != "" {
		d.Input = ov.Input
	}
	// Replaced wholesale: the target is one statement.
	if ov.DocumentSync != nil {
		d.DocumentSync = ov.DocumentSync
	}
}

func staticToMergedScheduleDef(sr config.ScheduledRun) mergedScheduleDef {
	enabled := sr.Enabled
	out := mergedScheduleDef{
		Delivery:               sr.Delivery,
		Channel:                sr.Channel,
		Team:                   sr.Team,
		Vars:                   sr.Vars,
		Input:                  sr.Input,
		DocumentSync:           sr.DocumentSync,
		Agent:                  sr.Agent,
		Schedule:               sr.Schedule,
		UserTierSchedules:      sr.UserTierSchedules,
		RequiredCredentials:    sr.RequiredCredentials,
		Timezone:               sr.Timezone,
		Enabled:                &enabled,
		CatchUpMax:             sr.CatchUpMax,
		ConcurrencyPolicy:      sr.ConcurrencyPolicy,
		UserID:                 sr.UserID,
		UserCredentialsFromEnv: sr.UserCredentialsFromEnv,
		UserBearer:             sr.UserBearer,
		Metadata:               sr.Metadata,
		TenantID:               sr.TenantID,
	}
	// MaxFires is *int on the write side; carry the yaml value as a pointer
	// only when set (0 = unbounded → leave nil so the Definition JSON omits it).
	if sr.MaxFires != 0 {
		mf := sr.MaxFires
		out.MaxFires = &mf
	}
	if len(sr.Prompt) > 0 {
		out.Prompt = make([]mergedSchedulePromptSeg, len(sr.Prompt))
		for i, seg := range sr.Prompt {
			out.Prompt[i].Role = seg.Role
			if len(seg.Content) > 0 {
				out.Prompt[i].Content = make([]mergedSchedulePromptSegContent, len(seg.Content))
				for j, c := range seg.Content {
					out.Prompt[i].Content[j] = mergedSchedulePromptSegContent{Type: c.Type, Text: c.Text, Kind: c.Kind}
				}
			}
		}
	}
	if len(sr.OnComplete) > 0 {
		out.OnComplete = make([]mergedScheduleHook, len(sr.OnComplete))
		for i, h := range sr.OnComplete {
			out.OnComplete[i] = mergedScheduleHook{
				Kind: h.Kind, Channel: h.Channel,
				Server: h.Server, Tool: h.Tool,
				Scope: h.Scope, Key: h.Key,
				Args: h.Args, Payload: h.Payload,
				IncludeResult: h.IncludeResult,
			}
		}
	}
	return out
}
