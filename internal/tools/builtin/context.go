package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/help"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/throughput"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/policy"
	"github.com/denn-gubsky/loomcycle/internal/useraddr"
)

// Context is the v0.8.7 built-in tool that lets an agent introspect
// its own runtime — what tools it has, what its identity / lineage
// looks like, what evaluations exist for its definition, what channels
// it can reach. Read-only; no mutations, no side effects beyond reads.
//
// Discriminated `op` field (same shape as Memory / Channel) lets
// agents narrow the output instead of paying for a kitchen-sink dump
// on every call.
//
// Ten ops:
//
//	self        — identity bundle (agent name, run/agent ids, user, tenant,
//	              tier, resolved provider + model + sampling; the `principal`
//	              credential block — subject/tenant/scopes/token id, never the
//	              bearer; and the `server` it's connected to — listen_addr + url)
//	tools       — post-filter tool catalog
//	doc         — detailed schema/docstring for one tool by name
//	permissions — gates that apply to the caller (tool ACL, host policy, scopes)
//	agents / lineage / evaluations / channels / help / time
//	wait        — block this call for up to ms (RFC II, context_wait.go); the
//	              one op that takes time rather than reading
//	can / reach — "may I?" and "what may I?" against the run's own access
//	              rules (context_identity.go); self's `identity` block reports
//	              the user row, groups and applied lists behind them
//
// (A former `history` op was removed — superseded by the standalone History
// tool, which adds owner scopes + listing/search/annotation; see its docs.)
//
// All op results are deterministic and side-effect-free. Calling
// Context never modifies anything in storage or in-process state.
//
// scope_id is NOT relevant here — Context reads from ctx, not from
// per-scope buckets. No model-supplied identifiers route to storage
// reads, so there's no cross-user-leak surface.
type Context struct {
	// Tools is the FULL post-filter tool list available to THIS run.
	// The HTTP server constructs this per-run via filterTools+narrowing
	// and passes it through; Context just reports it. Required.
	Tools []tools.Tool

	// Cfg is the operator config. Used by the `agents` op to enumerate
	// declared agents and surface metadata (name, description, tier,
	// allowed-tools shape). nil = `agents` op refuses with a clear
	// "not configured" error.
	Cfg *config.Config

	// CodeAuthors answers who may store new code; op=self reports it to an
	// agent that can write a definition holding code. The server sets it.
	CodeAuthors CodeAuthorPolicy

	// Store is the persistence backend, used by the substrate-coupled
	// ops (`agents` for active-def lookup, `lineage` for parent/child
	// walks, `evaluations` for aggregate). nil = those ops refuse with
	// a clear "not configured" error; the storage-agnostic ops (self /
	// tools / doc / permissions) still work.
	Store store.Store

	// Deployment holds the shared tenant's label in the git commit
	// author's fallback address (RFC IF Q3a), the holder the Git tool
	// reads, so git_author names the address a commit uses.
	Deployment *useraddr.DeploymentLabel

	// Help is the loaded topic registry — bundled defaults overlaid
	// with operator-supplied topics from LOOMCYCLE_HELP_ROOT. nil =
	// the `help` op refuses with "not configured" (e.g. a test
	// fixture that didn't wire it).
	Help *help.Set

	// Embedder powers the `help` op's `query` search mode (RFC BL P1) — the
	// SAME embedder the Memory tool uses. When nil (or the store has no vector
	// support), help query degrades to a substring scan over the in-memory
	// Help set, so query still works. Late-bound in main.go alongside Store.
	Embedder providers.Embedder

	// SqlMem is the constructed SQL-Memory manager, used by `capabilities` to
	// report whether SQL Memory and Documents actually work. The CONSTRUCTED
	// manager, not the config flag: the flag says the operator asked for it,
	// the pointer says they got it. nil = unavailable (the same guard the
	// Document tool applies). Late-bound in main.go alongside Store.
	SqlMem *sqlmem.Manager

	// Build identifies the running binary, reported by `self`. Threaded from
	// main() rather than re-resolved here so `op=self` and `--version` can
	// never disagree: main owns the ldflags → runtime/debug → "unknown"
	// precedence, and this is a plain copy of its result. Zero value = a
	// fixture that didn't wire it; `self` then omits the block.
	Build BuildInfo

	// Throughput is the per-(provider, model) speed estimate, reported by
	// `self` for the model this run is on. Late-bound in main.go once the
	// server exists; nil (timeout scaling off, or a fixture) = `self` omits it.
	Throughput *throughput.Estimator

	// WaitCapMs is the longest one op=wait blocks, from
	// LOOMCYCLE_CONTEXT_WAIT_CAP_MS (RFC II); a longer ms is clamped to it.
	// 0 turns op=wait off, so a fixture that does not set it has no wait.
	WaitCapMs int
}

// BuildInfo is the non-secret identity of the running loomcycle binary.
type BuildInfo struct {
	Version string
	Commit  string
	Time    string
}

// The first sentence is all the injected tool inventory shows, and the "Do NOT
// use" sentence is its only continuation line. Measured on local models, an
// opening of "Runtime introspection." told an agent nothing it could act on, so
// it never called the tool that holds its tools' call formats and its scopes.
// Keep the first sentence under the inventory's 120-byte cap.
//
// Built from pieces because a run without the context.evict grant is sent the
// plain variant (contextWithoutEvict).
const contextDescription = contextDescOps + `, context_items, evict` + contextDescBody +
	`op=context_items lists the largest tool results in your context and op=evict {handles} takes them out. ` +
	`Every op except compact and evict (which shrink this run's own context)` + contextDescTail

const contextDescriptionPlain = contextDescOps + contextDescBody +
	`Every op except compact (which distils this run's own context)` + contextDescTail

const contextDescOps = `Runtime and self introspection, with call instructions for all your tools (op=help) and your scopes (op=permissions). ` +
	`Before a tool's first call, op=help with topic=<Tool> (or <Tool>/<op>) returns its exact arguments and an example; op=self says who you are. ` +
	`Do NOT use it to browse or read past chats — that is History. ` +
	`Also answers "what tools do I have? what other agents exist? what's my def's lineage and evaluation history? ` +
	`what runtime concepts and recipes does loomcycle document? what time is it / how long have I been running?". ` +
	`Operations: self, tools, guide, doc, permissions, agents, lineage, evaluations, channels, help, time, compact, state, capabilities, can, reach, wait`

const contextDescBody = `. ` +
	`op=can answers "may I do this?" (an action on a resource) from your access rules before you try it, and op=reach lists what of one type your rules allow and deny. ` +
	`op=guide is a compact "how to call your tools" digest — per tool the op enum + required args + a usage hint — the fast way to avoid tool-call mistakes. ` +
	`Use op=capabilities to find out what this deployment actually supports (vector/full-text memory, SQL memory, ` +
	`documents, bash, sandbox, scheduler, webhooks, search providers, consolidation) BEFORE calling something that ` +
	`would only refuse. ` +
	`op=wait {ms, reason?} blocks this one call for up to ms (capped by the operator) when you are waiting on something outside loomcycle, such as CI, instead of checking again and again; ` +
	`it ends early on a runtime pause or when input for this run arrives, answers {waited_ms, ended_by: time|pause|steer, now}, and your run keeps its concurrency slot while it waits. `

const contextDescTail = ` is read-only: no storage writes, no network calls. ` +
	`Useful for self-evolving agents that build their own task plans and want to inspect ` +
	`their environment before deciding what to do. ` +
	`Tip: start with op=help (no topic) to see the topic index, then op=help with topic=<name> ` +
	`for narrative guidance on cross-cutting patterns like scopes, sub-agents, experimentation. ` +
	`Or op=help with query=<text> to search topic sections directly, then fetch the winning topic.`

const contextInputSchema = contextSchemaOps + `,"context_items","evict"` + contextSchemaBody +
	`wait: what you are waiting for, kept in the result. evict: why these results are no longer needed, kept to about 200 characters."},
    "handles":         {"type": "array", "minItems": 1, "maxItems": 50, "items": {"type": "string"}, "description": "evict only (required): handles from op=context_items."},
    "when":            {"type": "string", "enum": ["now"], "description": "evict only: \"now\" = before the next model call, even if that wastes the prompt cache."},
    "limit":           {"type": "integer", "minimum": 1, "maximum": 100, "description": "context_items only: how many to list (default 20)."}` + contextSchemaTail

const contextInputSchemaPlain = contextSchemaOps + contextSchemaBody +
	`wait only: what you are waiting for, kept in the result."}` + contextSchemaTail

const contextSchemaOps = `{
  "type": "object",
  "properties": {
    "op":              {"type": "string", "enum": ["self","tools","guide","doc","permissions","agents","lineage","evaluations","channels","help","time","compact","state","capabilities","can","reach","wait"`

const contextSchemaBody = `], "description": "Which introspection op to run."},
    "name":            {"type": "string", "description": "doc only: the tool name to fetch detailed docs for."},
    "prefix":          {"type": "string", "description": "agents / channels: optional name prefix filter."},
    "def_id":          {"type": "string", "description": "lineage / evaluations: the agent_defs row id to inspect. Use Context.agents to discover def_ids first."},
    "depth":           {"type": "integer", "description": "lineage only: max depth to walk in each direction (default 10, cap 100)."},
    "include_lineage": {"type": "boolean", "description": "evaluations only: include ancestors' evaluations in the aggregate (default false)."},
    "topic":           {"type": "string", "description": "help only: the topic name to fetch detailed content for. A tool's article is named after the tool (Path); one of its operations is <Tool>/<op> (Path/ls), with call examples. Omitted = return the topic index (name + description for each available topic)."},
    "query":           {"type": "string", "description": "help only: hybrid search across help topic SECTIONS; returns the top matches as {topic_slug, heading, snippet, score}. Then fetch a match's full content with topic=<topic_slug>. When set, topic is ignored."},
    "action":          {"type": "string", "description": "can / reach: the action to ask about, a verb of the resource type (run, read, write, invoke, use, ...)."},
    "resource":        {"type": "object", "description": "can only: the resource to ask about. type is a resource type (agent, tool, volume, memory, document, ...); id is its name in that type's shape (agent chat/support, memory tenant, document tenant:/kb/x). Omit id to ask about the type as a whole.", "properties": {"type": {"type": "string"}, "id": {"type": "string"}}, "required": ["type"], "additionalProperties": false},
    "queries":         {"type": "array", "maxItems": 32, "description": "can only: up to 32 questions at once, each {action, resource}, instead of action + resource.", "items": {"type": "object", "properties": {"action": {"type": "string"}, "resource": {"type": "object", "properties": {"type": {"type": "string"}, "id": {"type": "string"}}, "required": ["type"], "additionalProperties": false}}, "required": ["action", "resource"], "additionalProperties": false}},
    "type":            {"type": "string", "description": "reach only: the resource type to list your allow and deny patterns for (agent, tool, volume, ...)."},
    "ms":              {"type": "integer", "minimum": 1, "description": "wait only (required): milliseconds to wait. Above the operator's cap it is clamped to the cap, reported as clamped_to_ms."},
    "reason":          {"type": "string", "maxLength": 200, "description": "`

const contextSchemaTail = `
  },
  "required": ["op"],
  "additionalProperties": false
}`

type contextInput struct {
	Op             string `json:"op"`
	Name           string `json:"name,omitempty"`
	Prefix         string `json:"prefix,omitempty"`
	DefID          string `json:"def_id,omitempty"`
	Depth          int    `json:"depth,omitempty"`
	IncludeLineage bool   `json:"include_lineage,omitempty"`
	Topic          string `json:"topic,omitempty"`
	Query          string `json:"query,omitempty"`
	// can / reach. None of these names a subject or a tenant: both ops answer
	// for the run's own identity only.
	Action   string       `json:"action,omitempty"`
	Resource *canResource `json:"resource,omitempty"`
	Queries  []canQuery   `json:"queries,omitempty"`
	Type     string       `json:"type,omitempty"`
	// wait. A pointer, so a missing ms is told from ms=0.
	MS     *int64 `json:"ms,omitempty"`
	Reason string `json:"reason,omitempty"`
	// context_items / evict. Limit is a pointer, so limit=0 is refused rather
	// than read as the default.
	Limit   *int     `json:"limit,omitempty"`
	Handles []string `json:"handles,omitempty"`
	When    string   `json:"when,omitempty"`
}

// Name implements tools.Tool.
func (c *Context) Name() string { return "Context" }

// Description implements tools.Tool.
func (c *Context) Description() string { return contextDescription }

// InputSchema implements tools.Tool.
func (c *Context) InputSchema() json.RawMessage { return json.RawMessage(contextInputSchema) }

// Execute implements tools.Tool. Dispatch off `op`; everything is
// read-only so there's no scope resolution / quota / cursor path.
func (c *Context) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	var in contextInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return errValidation(fmt.Sprintf("invalid input JSON: %s", err), "Send the input as a JSON object matching the tool schema."), nil
	}
	switch in.Op {
	case "self":
		return c.execSelf(ctx)
	case "tools":
		return c.execTools(ctx)
	case "guide":
		return c.execGuide(ctx)
	case "doc":
		return c.execDoc(ctx, in)
	case "permissions":
		return c.execPermissions(ctx)
	case "agents":
		return c.execAgents(ctx, in)
	case "lineage":
		return c.execLineage(ctx, in)
	case "evaluations":
		return c.execEvaluations(ctx, in)
	case "channels":
		return c.execChannels(ctx, in)
	case "help":
		return c.execHelp(ctx, in)
	case "time":
		return c.execTime(ctx)
	case "compact":
		return c.execCompact(ctx)
	case "state":
		return c.execState(ctx)
	case "capabilities":
		return c.execCapabilities(ctx)
	case "can":
		return c.execCan(ctx, in)
	case "reach":
		return c.execReach(ctx, in)
	case "wait":
		return c.execWait(ctx, in)
	case "context_items":
		return c.execContextItems(ctx, in)
	case "evict":
		return c.execEvict(ctx, in)
	case "":
		return errValidation("missing required field: op", "Pass `op`: for example op=self, op=tools or op=help."), nil
	default:
		return errValidation(fmt.Sprintf("unknown op %q (must be one of: self, tools, guide, doc, permissions, agents, lineage, evaluations, channels, help, time, compact, state, capabilities, can, reach, wait, context_items, evict)", in.Op), ""), nil
	}
}

// ---- state ----

// execState returns the CURRENT structured execution state Σ of an L2 stateful
// run (RFC CR `context.mode: stateful`). A stateful agent doesn't call tools
// directly — it names an action — so this is reachable when it names `Context`
// (op=state) as its action, to read back what it has recorded so far. Returns an
// empty state (not an error) on a stateful run that hasn't recorded anything yet,
// and an error on a non-stateful run where there is no Σ.
func (c *Context) execState(ctx context.Context) (tools.Result, error) {
	h := tools.ExecutionState(ctx)
	if h == nil {
		return errBusiness("structured execution state is not available (this run is not in context.mode=stateful)", "Only a stateful run has a structured state; continue from the conversation instead."), nil
	}
	state := h.Sigma
	if state == nil {
		state = map[string]any{}
	}
	return okJSON(map[string]any{"state": state})
}

// ---- compact ----

// execCompact lets an agent proactively compact its OWN context (self-
// compaction — useful for a long autonomous run that's filling its window). It
// sets the loop's compact-request flag; the loop summarizes + replaces the
// conversation at its NEXT iteration boundary (never mid-tool-cycle), honoring
// the agent's keep_last_n / keep_first / target_percentage. Returns immediately
// — the compaction isn't visible until the next turn.
func (c *Context) execCompact(ctx context.Context) (tools.Result, error) {
	flag := tools.CompactRequest(ctx)
	if flag == nil {
		return errBusiness("context compaction is not available for this run", "Continue without compacting."), nil
	}
	flag.Store(true)
	return okJSON(map[string]any{"compaction": "scheduled", "applies_at": "the next step"})
}

// ---- self ----

func (c *Context) execSelf(ctx context.Context) (tools.Result, error) {
	ident := tools.RunIdentity(ctx)
	out := map[string]any{
		"agent_name": tools.AgentName(ctx),
		"agent_id":   ident.AgentID,
		"user_id":    ident.UserID,
		// tenant_id is the RFC L data-isolation boundary this run acts within
		// (paired with user_id). Non-secret; always stamped on the run identity
		// ("" / "default" for the single-tenant/legacy case). Surfaced so an
		// agent — especially one over the MCP transport — can tell which tenant
		// it's operating as.
		"tenant_id":    ident.TenantID,
		"user_tier":    ident.UserTier,
		"agent_def_id": ident.AgentDefID,
		// run_id is the store row id (r_<hex>). Surfacing it lets
		// agents pass their own run_id through to siblings via
		// Channel messages — the canonical way an Evaluator agent
		// gets the Editor's run_id for `Evaluation.submit run_id=…`.
		"run_id": tools.RunID(ctx),
		// provider/model are the CURRENTLY-resolved driver + model the
		// agent is running on (tier/effort + fallback). Non-secret — the
		// agent is allowed to know what it is. Empty when the run was
		// started outside the loop's stamping path (e.g. some tests).
		"provider": tools.ResolvedProvider(ctx),
		"model":    tools.ResolvedModel(ctx),
		// operator_authored says whether a PERSON wrote this agent's
		// definition — the operator's yaml, or an off-run call under an
		// operator token — rather than an agent writing it at runtime.
		//
		// Worth answering on its own: "who wrote me" is a question a
		// self-evolving agent, and an operator auditing one, both ask. It is
		// also the bit that decides which prompt-expansion families this
		// agent's definition may use, so an agent seeing an expansion refused
		// can tell WHY rather than guessing.
		"operator_authored": tools.PolicyOf(ctx).OperatorAuthored,
	}
	// scopes: for each scoped tool this run holds, which values of its `scope`
	// argument this run may use, and for the rest the refusal a call would get.
	// Answered by each tool's own check, so it agrees with the tools by
	// construction. agent_name, user_id and tenant_id above are what those
	// scopes resolve to.
	c.reportGrants(ctx, out)
	// sampling: the resolved LLM sampling params (temperature, top_p, …) in
	// effect for this run (per-run > per-agent). Non-secret — the agent is
	// allowed to know how it's being sampled (a self-evolving agent reads this
	// to reason about its own exploration vs. exploitation). Omitted when no
	// sampling is configured (the model sees provider defaults).
	if s := tools.ResolvedSampling(ctx); !s.IsZero() {
		out["sampling"] = s
	}
	// tool_choice / output_format: the forced tool and the answer schema this
	// run's NEXT model call carries, with how much of the choice is left and
	// what holds the answer to the schema on the current model. Both can change
	// mid-run (an operator can replace them, a first_call is spent by a call),
	// so they are read from what the loop last published. Omitted when unset.
	if shape := tools.AnswerShapeNow(ctx); shape != nil {
		if shape.ToolChoice != nil {
			out["tool_choice"] = shape.ToolChoice
		}
		if shape.OutputFormat != nil {
			out["output_format"] = shape.OutputFormat
		}
	}
	// iterations_*: how many loop iterations (model turns) this run has used,
	// counting the one that called op=self, and how many are left before it
	// ends with max_iterations — the budget an agent plans a long task
	// against. An iteration-unbounded run reports iterations_unbounded and no
	// remainder: its cap is a runaway backstop, not a plan. Omitted outside a
	// loop iteration.
	if ib, ok := tools.IterationBudget(ctx); ok {
		out["iterations_used"] = ib.Used
		out["iterations_unbounded"] = ib.Unbounded
		if !ib.Unbounded {
			out["iterations_remaining"] = max(ib.Max-ib.Used, 0)
		}
	}
	// run_budget: a run bounded by a time budget (a code-js run) reports it in
	// milliseconds — the budget, the active time used against it, the time
	// spent waiting (which never counts) and what is left — so an orchestrator
	// can plan its remaining work; and beside it the lifetime limit, which
	// waits DO count against, with the run's lifetime so far. Omitted for every
	// other run, and before the provider has published the budget.
	if clk := providers.RunClockFromContext(ctx); clk != nil {
		if b := clk.Budget(); b > 0 {
			st := clk.State()
			rb := map[string]any{
				"budget_ms":    b.Milliseconds(),
				"used_ms":      st.Active.Milliseconds(),
				"waited_ms":    st.Waited.Milliseconds(),
				"remaining_ms": max(b-st.Active, 0).Milliseconds(),
			}
			if wl := clk.WallLimit(); wl > 0 {
				rb["wall_limit_ms"] = wl.Milliseconds()
				rb["wall_elapsed_ms"] = st.Wall.Milliseconds()
			}
			out["run_budget"] = rb
		} else if wl := clk.WallLimit(); wl > 0 {
			// A run bounded only by its own lifetime limit (max_wall_seconds
			// on a model-driven run): no budget to report, but the limit and
			// how much of it is gone are what the run can plan around.
			out["run_budget"] = map[string]any{
				"wall_limit_ms":   wl.Milliseconds(),
				"wall_elapsed_ms": clk.State().Wall.Milliseconds(),
			}
		}
	}
	// max_context_tokens: the CONFIGURED per-agent context-WINDOW cap in effect
	// (RFC CJ; per-run > per-agent). Reported even before the first turn (unlike
	// the effective `context.max_tokens` below, which is only known post-turn).
	// Omitted when unset (0) — the run defers to the provider/driver default.
	if mct := tools.MaxContextTokens(ctx); mct > 0 {
		out["max_context_tokens"] = mct
	}
	// timeouts: how fast the model this run is on actually is, measured against
	// a reference machine — slowdown 4 means about four times slower — and the
	// multiplier a timeout scaled to it would get. In "measure" mode the
	// multiplier is reported only: no timeout uses it. Omitted when the estimate
	// is off or the run has no resolved model.
	if p, m := tools.ResolvedProvider(ctx), tools.ResolvedModel(ctx); c.Throughput != nil && p != "" && m != "" {
		st := c.Throughput.Stat(p, m)
		tm := map[string]any{
			"mode":           c.Throughput.Mode(),
			"multiplier":     st.Multiplier,
			"max_multiplier": st.MaxMultiplier,
			"source":         st.Source,
			"samples":        st.Samples,
		}
		if st.Slowdown > 0 {
			tm["slowdown"] = st.Slowdown
		}
		if st.DecodeTPS > 0 {
			tm["decode_tps"] = st.DecodeTPS
		}
		out["timeouts"] = tm
	}
	// compaction: the resolved context-compaction settings in effect for this run
	// (inherited from the parent + per-run/per-spawn overrides). An agent can read
	// this to decide whether to self-compact (Context op=compact). Omitted when
	// no compaction is configured.
	if cp := tools.PolicyOf(ctx).Compaction; !cp.IsZero() {
		out["compaction"] = cp
	}
	reportContextPolicy(ctx, out)
	// context: how full the window is as of the last completed turn (used =
	// input + cache tokens; max = the model's window, 0/absent when unknown e.g.
	// Ollama). Paired with `compaction` above, this is what an agent needs to
	// make a conscious self-compact decision (e.g. "used_pct >= autocompact_at_pct
	// → call Context op=compact now"). Omitted before the first turn completes.
	if u := tools.ContextUsage(ctx); u.Used > 0 {
		usage := map[string]any{"used_tokens": u.Used}
		if u.Max > 0 {
			usage["max_tokens"] = u.Max
			usage["used_pct"] = u.Used * 100 / u.Max
		}
		out["context"] = usage
	}
	// context_distill_declined: the last time distillation was TRIED for this
	// run and did nothing, with the reason and the fix.
	//
	// It is reported beside `context` above deliberately, because the footprint
	// alone misleads. An agent reading "used_pct: 99" does the sensible thing
	// and calls op=compact — and when distillation is declining for a
	// structural reason (keep_last_n pins the whole conversation, the
	// summarizer returns nothing) that call reaches the SAME decline, silently.
	// It can then repeat that forever and never learn why.
	//
	// With this the agent can stop trying and report the condition instead,
	// which is the only useful move left to it. Omitted when distillation has
	// not declined on this run.
	if d := tools.LastDistill(ctx); d.Reason != "" {
		decl := map[string]any{"mode": d.Mode, "reason": d.Reason}
		if d.Message != "" {
			decl["message"] = d.Message
		}
		out["context_distill_declined"] = decl
	}
	// volumes: the filesystem volumes (RFC AH) the file/exec tools enforce for
	// this run. Each entry names the volume + mode (ro/rw) + whether it's the
	// default for an omitted `volume` arg. Paths passed to Read/Write/Edit/
	// Glob/Grep resolve RELATIVE to a volume's root (~ is
	// not expanded). Surfaced so a bound agent knows precisely which volumes
	// it may touch and which verb each allows, instead of guessing host paths.
	//
	// No entry carries the volume's host directory (owner ruling): the agent
	// addresses files by volume name and relative path, so the directory
	// gives it nothing it needs and puts where the server keeps its files
	// into the model's context and the run's transcript.
	//
	// Active volume policy → report the binding list (an active-but-empty
	// policy reports an empty bindings list = confined to no volume).
	// Inactive (no policy) → the agent has NO filesystem access (RFC AH
	// Phase 3 sandbox-by-default; the legacy jail is gone), reported so the
	// model knows file/exec tools will refuse rather than guessing host paths.
	if vp := tools.PolicyOf(ctx).Volumes; vp.Active {
		vols := make([]map[string]any, 0, len(vp.Bindings))
		for _, b := range vp.Bindings {
			mode := "rw"
			if b.ReadOnly {
				mode = "ro"
			}
			vols = append(vols, map[string]any{
				"name":    b.Name,
				"mode":    mode,
				"default": b.Default,
			})
		}
		out["volumes"] = map[string]any{
			"bindings":        vols,
			"path_convention": "Pass paths RELATIVE to a volume root (e.g. \"src/main.go\"); ~ is not expanded. Set the \"volume\" tool argument to target a non-default volume; omit it to use the one marked default.",
		}
	} else {
		out["filesystem"] = "none — no volume bound; Read/Write/Edit/Glob/Grep refuse. Bind a volume via the agent's `volumes:` list (operator declares the universe in the top-level `volumes:` config)."
	}
	// RFC EY: the access-control set the run's tree runs under — the
	// originating principal's groups, the rollout mode, and what this hop's
	// definition lost to it — so an agent plans around its ceiling rather
	// than discovering it mid-task.
	if rp := tools.PolicyOf(ctx); rp.ACL != nil || len(rp.ACLRemovedTools) > 0 {
		acl := map[string]any{"mode": string(authz.ModeFrom(ctx))}
		if rp.ACL != nil {
			acl["version"] = rp.ACL.Version
			acl["groups"] = rp.ACL.Subject.Groups
			if m := rp.ACL.Missing(); len(m) > 0 {
				acl["missing_acls"] = m
			}
		}
		if len(rp.ACLRemovedTools) > 0 {
			acl["removed_tools"] = rp.ACLRemovedTools
		}
		out["acl"] = acl
	}
	// The run's ephemeral volumes are not bindings: any agent of the run
	// reaches one by naming it in the `volume` argument, whatever its own
	// `volumes:` list says. Reported apart from the bindings so an agent that
	// was told "no volume bound" above still learns what it can read, and
	// with the mode it will actually get.
	if eph := tools.EphemeralVolumes(ctx); eph != nil {
		// The set is this process's; a run of the tree on another replica
		// may have made more since this run started, or made one read-only.
		// Best-effort: a failed read leaves the list as the set has it.
		var recs []tools.EphemeralRecord
		if read := tools.EphemeralRecordsFrom(ctx); read != nil {
			if r, err := read(ctx); err == nil {
				recs = r
			}
		}
		recordedRO := map[string]bool{}
		for _, r := range recs {
			recordedRO[r.Name] = r.ReadOnly
		}
		names := eph.Names()
		list := make([]map[string]any, 0, len(names))
		for _, name := range names {
			ref, ok := eph.Get(name)
			if !ok {
				continue
			}
			mode := "rw"
			// Read-only in the record wins, as it does for a write
			// (confirmEphemeralWritable); the mode only ever narrows.
			if ref.ReadOnly || recordedRO[name] || !tools.PolicyOf(ctx).EphemeralWritable {
				mode = "ro"
			}
			list = append(list, map[string]any{"name": name, "mode": mode})
		}
		for _, r := range recs {
			if eph.Has(r.Name) {
				continue
			}
			mode := "rw"
			if r.ReadOnly || !tools.PolicyOf(ctx).EphemeralWritable {
				mode = "ro"
			}
			entry := map[string]any{"name": r.Name, "mode": mode}
			if r.Elsewhere {
				entry["note"] = "created on another server; its files are not on this one"
			}
			list = append(list, entry)
		}
		if len(list) > 0 {
			out["ephemeral_volumes"] = map[string]any{
				"volumes": list,
				"note":    "Scratch volumes of this run, shared by every agent in it and deleted when the run ends. Name one in a tool's \"volume\" argument to use it; it is never the default.",
			}
		}
	}
	// network: the host allowlist the HTTP/WebFetch/WebSearch tools enforce for
	// this run, so an agent knows which hosts it may reach instead of probing
	// blind. A per-run caller list (allowed_hosts on POST /v1/runs) wins; else
	// the operator's static allowlist is the floor. allowed_hosts is suffix-
	// matched; an empty list means no web egress (deny-all). Omitted only when
	// there's no policy to report (no caller list and Cfg is nil).
	hp := tools.PolicyOf(ctx).Hosts
	if hp.HasList {
		out["network"] = map[string]any{
			"allowed_hosts": nonNilStrings(hp.AllowedHosts),
			"source":        "caller",
		}
	} else if c.Cfg != nil {
		out["network"] = map[string]any{
			"allowed_hosts": nonNilStrings(c.Cfg.Env.HTTPHostAllowlist),
			"source":        "operator_default",
		}
	}
	reportShellUse(out, tools.PolicyOf(ctx))
	reportReachGrants(out, tools.PolicyOf(ctx))
	// The statement grants this run holds, so an agent can tell before writing
	// whether a rule: stamp is accepted, whether its tenant link_chunks is
	// asserted (link) and whether it may remember. A run holding none is not
	// told about grants it does not have.
	if sm := tools.PolicyOf(ctx).StatementMethods; len(sm) > 0 {
		out["statement_methods"] = sm
	}
	// credentials_lent: what this run's parent agent lent it at its start (RFC
	// IK), so a child can tell which names resolve from its parent's scope.
	// Names only, never a value; absent when nothing was lent.
	if l := ident.CredentialLend; l != nil {
		out["credentials_lent"] = map[string]any{"by_agent": l.Parent, "names": nonNilStrings(l.Names)}
	}
	// principal: the resolved auth identity (RFC L) — WHO this run acts as and
	// what its credential may do. Non-secret: subject + tenant + scopes + the
	// token DEF id and the 6-char log-correlation suffix; NEVER the bearer
	// itself. Present when the run carries an authenticated principal (every MCP
	// / authed-HTTP path — the case where an agent needs to identify its own
	// credentials); omitted in open mode (no auth configured), where the flat
	// tenant_id / user_id above are still the identity.
	// WHO THE OWNER IS, by their own declaration. An agent that records facts about a
	// person has to be able to tell a fact about the OWNER of this memory from a fact about
	// somebody else in the same conversation — and it cannot, from a transcript alone.
	//
	// This was measured going wrong: an extraction prompt told the model that "a fact about
	// THEM takes the subject `user`" without ever saying who THEM was, so on a two-speaker
	// corpus it picked the more prominent speaker. The owner's facts were then filed as a
	// third party's and the other speaker's as the owner's — the self-guard exactly
	// inverted, which is worse than having no rule.
	//
	// The names come from the user's own profile document, so nothing here is inferred: an
	// undeclared profile reports NOTHING rather than a guess, and a caller that gets nothing
	// must not claim to know who the owner is.
	if names := c.selfNames(ctx, ident); len(names) > 0 {
		out["self_names"] = names
	}
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		principal := map[string]any{
			"tenant_id":    p.TenantID,
			"subject":      p.Subject,
			"scopes":       nonNilStrings(p.Scopes),
			"is_admin":     auth.HasScope(p.Scopes, auth.ScopeAdmin),
			"legacy":       p.Legacy,
			"token_def_id": p.TokenDefID,
			"token_suffix": p.TokenSuffix,
			// RFC EY §8: frozen (scopes are the token's own) or inherit
			// (its user's current access_mode, re-read on every request).
			"authority": p.AuthorityMode(),
		}
		if !p.Restrictions.IsZero() {
			principal["restrictions"] = p.Restrictions
		}
		// The token may be an admin's, but inside a run its admin reach is
		// not the agent's (defCallerIsAdmin, callerHasOperatorAuthority): say
		// so, or a meta-agent plans cross-tenant work it will be refused.
		if principal["is_admin"] == true && tools.RunID(ctx) != "" {
			principal["admin_in_run"] = false
		}
		out["principal"] = principal
	}
	// identity: the person this run acts for, as the deployment knows them —
	// their user row, their groups and the access lists that apply — read by
	// the run's own identity only (context_identity.go). The flat `principal`
	// block above stays as it was for its existing readers.
	c.reportPerson(ctx, ident, out)
	// loomcycle: which BUILD is running. An agent (or an MCP client deciding
	// whether a feature exists) otherwise has no way to ask, and "unknown"
	// values are themselves the useful signal that the binary was built outside
	// a VCS-aware context. Non-secret — a version string identifies software,
	// not the deployment — so it goes to every caller.
	if b := c.Build; b.Version != "" || b.Commit != "" || b.Time != "" {
		lc := map[string]any{}
		if b.Version != "" {
			lc["version"] = b.Version
		}
		if b.Commit != "" {
			lc["commit"] = b.Commit
		}
		if b.Time != "" {
			lc["build_time"] = b.Time
		}
		out["loomcycle"] = lc
	}
	// server: which loomcycle instance this run is on, so an agent (especially an
	// MCP client) can identify the server it's connected to. listen_addr is the
	// bind address; url is the operator's advertised public base URL
	// (LOOMCYCLE_PUBLIC_URL, falling back to the A2A advertise URL) when set.
	if c.Cfg != nil {
		server := map[string]any{}
		if c.Cfg.Env.ListenAddr != "" {
			server["listen_addr"] = c.Cfg.Env.ListenAddr
		}
		if u := c.Cfg.Env.PublicURL; u != "" {
			server["url"] = u
		} else if u := c.Cfg.Env.A2APublicBaseURL; u != "" {
			server["url"] = u
		}
		if len(server) > 0 {
			out["server"] = server
		}
	}
	return okJSON(out)
}

// nonNilStrings normalises a nil slice to an empty one so the JSON encodes as
// [] (an explicit "no hosts" / deny-all signal) rather than null.
func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// ---- time ----

// execTime gives the agent a clock (RFC S / F34). Without it an agent
// can't compute a deadline, bucket a periodic cycle, or build a
// `deliver_at` for Channel.publish's deferred-visibility timer — it
// would have to shell out to Bash `date`.
//
// now_rfc3339 uses RFC3339Nano (UTC) to match the format Channel emits
// for published_at / visible_at, so an agent can compare a message
// timestamp against "now" without reformatting. run_started_at /
// elapsed_ms come from providers.RunMeta.StartedAt — the wall-clock
// anchor the loop stamps once per run (the same anchor code-js uses) —
// and are OMITTED when RunMeta is absent or unstamped rather than
// fabricated from a zero epoch.
//
// Determinism (code-js / replay): execTime reads time.Now() on first
// execution only. Code-js runs replay tool RESULTS from the transcript
// rather than re-invoking tools, so a recorded op=time result is
// reproduced verbatim on replay — there's no need to special-case a
// pinned clock here. Context stays side_effect_class "pure" (reading a
// clock mutates nothing).
func (c *Context) execTime(ctx context.Context) (tools.Result, error) {
	now := time.Now().UTC()
	out := map[string]any{
		"now_rfc3339": now.Format(time.RFC3339Nano),
		"unix_ms":     now.UnixMilli(),
	}
	if meta, ok := providers.RunMetaFromContext(ctx); ok && !meta.StartedAt.IsZero() {
		started := meta.StartedAt.UTC()
		out["run_started_at"] = started.Format(time.RFC3339Nano)
		out["elapsed_ms"] = now.Sub(started).Milliseconds()
	}
	return okJSON(out)
}

// ---- tools ----

func (c *Context) execTools(ctx context.Context) (tools.Result, error) {
	// The agent's effective tool name list is attached to ctx by the server at
	// run start (RunPolicy.Tools). c.Tools is the runtime-wide CATALOG, so
	// this filter is what keeps an agent's introspection to its own grant.
	allowSet, ok := agentToolSet(ctx)
	if !ok {
		return okJSONCount(map[string]any{"tools": []any{}, "count": 0}, 0)
	}

	type toolSummary struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		// SideEffectClass is a hint to the model about what calling
		// the tool can do. Closed set (v0.8.7):
		//
		//	"pure"        — no side effects (Read, WebFetch, WebSearch,
		//	                Memory.get/list, Channel.peek, AgentDef.get/list,
		//	                Evaluation.get/aggregate, Context.*)
		//	"state"       — mutates loomcycle-managed state (Memory.set/incr/
		//	                delete, Channel.publish/subscribe/ack,
		//	                AgentDef.create/fork/promote/retire,
		//	                Evaluation.submit)
		//	"network"     — outbound HTTP/HTTPS (HTTP, WebFetch, WebSearch)
		//	"filesystem"  — reads/writes the runtime's filesystem (Read,
		//	                Write, Edit)
		//	"privileged"  — executes arbitrary code (Agent, Workspace)
		//	"unknown"     — MCP-served tool; class isn't introspectable
		//	                without operator metadata. Defaults here.
		//
		// One tool may legitimately be in multiple classes — the field
		// is a single string by design (the model wants a quick filter,
		// not a fine-grained taxonomy). When in doubt, pick the
		// strongest class.
		SideEffectClass string `json:"side_effect_class"`
	}
	out := make([]toolSummary, 0, len(c.Tools))
	for _, t := range c.Tools {
		name := t.Name()
		if !policy.Matches(name, allowSet) {
			continue
		}
		out = append(out, toolSummary{
			Name:            name,
			Description:     contextToolFor(ctx, t).Description(),
			SideEffectClass: sideEffectClassFor(name),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return okJSONCount(map[string]any{"tools": out, "count": len(out)}, len(out))
}

// agentToolSet returns the caller's effective tool allowlist as a rule set, and
// whether the runtime attached one at all.
//
// WHY ok=false MEANS DISCLOSE NOTHING. c.Tools is the runtime-wide catalog, so
// every introspection op here is a disclosure decision, and "the list is
// missing" is a runtime misconfiguration — not a licence to enumerate every
// tool in the deployment. Inferring "unrestricted" from "unset" is the same
// mistake a no-op-on-empty policy setter makes, and it fails in the one
// direction a disclosure filter must not. AgentDef's create takes the same line
// on the same ctx value: refuse rather than risk silent widening.
//
// The rules are matched with policy.Matches — the SAME matcher the exposure
// layer and the substrate's tool-ceiling checks use — so "*" means unrestricted
// and "mcp__slack__*" covers that server's tools here exactly as it does there.
// Reading this list with a plain map lookup, as this file once did, made "*"
// mean a tool literally named "*" and hid every tool from the operator surfaces
// that pass it.
func agentToolSet(ctx context.Context) (map[string]bool, bool) {
	allowed := tools.PolicyOf(ctx).Tools
	if allowed == nil {
		return nil, false
	}
	set := make(map[string]bool, len(allowed))
	for _, n := range allowed {
		set[n] = true
	}
	return set, true
}

// sideEffectClassFor maps the closed-set classifier to a tool name.
// MCP tools (prefixed `mcp__`) fall through to "unknown" — the class
// depends on the server's contract and we don't have operator metadata
// to introspect. Built-ins are listed by canonical name.
func sideEffectClassFor(name string) string {
	switch name {
	// Pure reads (no state mutation, no network beyond reading a URL).
	case "Read":
		return "filesystem"
	case "WebFetch", "WebSearch", "HTTP", "Webhook":
		return "network"
	// State mutations.
	case "Write", "Edit":
		return "filesystem"
	case "Agent", "Workspace", "Surface":
		return "privileged"
	case "Memory", "Channel", "AgentDef", "Evaluation":
		// These have op-discriminated surfaces; some ops are pure
		// (get/list/peek) and some are state (set/publish/create).
		// Without per-op classification we conservatively pick "state"
		// — operators reading the catalog see "this might mutate."
		return "state"
	case "Context", "Skill", "Calc":
		return "pure"
	}
	if strings.HasPrefix(name, "mcp__") {
		return "unknown"
	}
	return "unknown"
}

// ---- doc ----

func (c *Context) execDoc(ctx context.Context, in contextInput) (tools.Result, error) {
	if in.Name == "" {
		return errValidation("doc: missing required field: name", "Pass `name`: a tool from op=tools."), nil
	}
	allowSet, ok := agentToolSet(ctx)
	if !ok {
		return errBusiness("doc: caller's effective tools not on ctx (runtime misconfiguration); "+
			"refuse rather than describe a tool the caller may not hold",
			"Rely on the tool descriptions you already have; op=doc cannot answer on this run."), nil
	}
	for _, t := range c.Tools {
		if t.Name() != in.Name {
			continue
		}
		if !policy.Matches(in.Name, allowSet) {
			// Tool exists in the runtime catalog but isn't in THIS
			// run's effective list. Refuse with a clear message
			// rather than leaking the docs of a tool the agent
			// can't actually call.
			return errPermission(fmt.Sprintf("doc: tool %q is not in this agent's tools", in.Name), "Describe only a tool from op=tools; ask an operator to grant this one if you need it."), nil
		}
		t = contextToolFor(ctx, t)
		schema := t.InputSchema()
		out := map[string]any{
			"name":              t.Name(),
			"description":       t.Description(),
			"input_schema":      json.RawMessage(schema),
			"side_effect_class": sideEffectClassFor(t.Name()),
		}
		// The description and schema are what the model already has. What it
		// came to op=doc for is how to CALL the tool, which is the article.
		if art, ok := c.Help.ToolArticle(t.Name()); ok {
			out["help"] = art.Content
			var ops []string
			for _, o := range c.Help.OpsOf(t.Name()) {
				ops = append(ops, o.Name)
			}
			if len(ops) > 0 {
				out["operation_topics"] = ops
				out["hint"] = fmt.Sprintf("Read one operation, with examples, via op=help topic=<name>, e.g. topic=%s.", ops[0])
			}
			// A tool with no op splits its help into sections instead.
			var secs []string
			for _, s := range c.Help.SectionsOf(t.Name()) {
				secs = append(secs, s.Name)
			}
			if len(secs) > 0 {
				out["section_topics"] = secs
				out["hint"] = fmt.Sprintf("Read one section, with examples, via op=help topic=<name>, e.g. topic=%s.", secs[0])
			}
		}
		return okJSON(out)
	}
	return errNotFound(fmt.Sprintf("doc: tool %q not found (use op=tools to list available)", in.Name), ""), nil
}

// ---- permissions ----

func (c *Context) execPermissions(ctx context.Context) (tools.Result, error) {
	// Surface the per-run policy bundles that gate the agent's
	// behaviour. The model can compare its intended actions to these
	// gates before attempting them (avoids "tool refused" surprises).
	hostPol := tools.PolicyOf(ctx).Hosts
	memPol := tools.PolicyOf(ctx).Memory
	chPol := tools.PolicyOf(ctx).Channel
	adPol := tools.PolicyOf(ctx).AgentDef
	sdPol := tools.PolicyOf(ctx).Skill
	evPol := tools.PolicyOf(ctx).Evaluation

	out := map[string]any{
		"tools": tools.PolicyOf(ctx).Tools,
		"host_policy": map[string]any{
			"has_list":          hostPol.HasList,
			"allowed_hosts":     hostPol.AllowedHosts,
			"web_search_filter": hostPol.WebSearchFilter,
		},
		"memory": map[string]any{
			"allowed_scopes": memPol.AllowedScopes,
			"quota_bytes":    memPol.QuotaBytes,
			// The sql_* ops and Document's tenant scope check this grant, not
			// allowed_scopes; without it the model sees half its memory policy.
			"sql_scopes": tools.PolicyOf(ctx).SqlMem.AllowedScopes,
			// The scopes above this run may read but not write: the access rules
			// of the user who started it deny the write.
			"read_only_scopes":     memPol.ReadOnlyScopes,
			"sql_read_only_scopes": tools.PolicyOf(ctx).SqlMem.ReadOnlyScopes,
		},
		"history_scopes": tools.PolicyOf(ctx).History.Scopes,
		"channels": map[string]any{
			"publish":   chPol.Publish,
			"subscribe": chPol.Subscribe,
			"listen":    chPol.Listen,
		},
		"agent_def_scopes":  adPol.Scopes,
		"skills":            sdPol.Effective(),
		"evaluation_scopes": evPol.Scopes,
		// The key scopes the Crypto tool's key-backed ops may use; empty
		// means keyless ops only.
		"crypto_scopes": tools.PolicyOf(ctx).Crypto.Scopes,
		// The Document scopes a restore_document may run in (RFC HW); empty
		// means none from this run.
		"restore_scopes": tools.PolicyOf(ctx).Restore.Scopes,
		// The Document scopes a take_release or delete_release may run in (RFC
		// IB); empty means none from this run.
		"release_scopes": tools.PolicyOf(ctx).Release.Scopes,
		// Tools held in a narrower mode (tool_modes): {Document: read} means
		// only Document's read ops run, {Memory: no_delete} that every Memory
		// op but its deletes runs. Absent: every tool whole.
		"tool_modes": tools.PolicyOf(ctx).ToolModes,
		// Which agents the Agent tool may start (RFC HV): the definition's
		// spawn list, or "unbounded" when it sets none.
		"spawn": spawnReach(tools.PolicyOf(ctx).Spawn),
	}
	return okJSON(out)
}

// spawnReach is how Context op=permissions reports a spawn list: the list
// itself ([] for none), or "unbounded" when the definition sets none.
func spawnReach(l *config.SpawnList) any {
	if l == nil {
		return "unbounded"
	}
	return []string(append(config.SpawnList{}, *l...))
}

// ---- agents ----

func (c *Context) execAgents(ctx context.Context, in contextInput) (tools.Result, error) {
	if c.Cfg == nil {
		return errBusiness("agents: not configured (no Cfg)", "This deployment cannot list agents; do not retry."), nil
	}
	type agentSummary struct {
		Name string `json:"name"`
		// config.AgentDef has no Description field today — the
		// MD-frontmatter description lives on agents.Agent (loader) and
		// doesn't get propagated into cfg.Agents. Omitted from this op
		// pending a follow-up that threads it through (low priority;
		// agents already know their own description from their prompt).
		Tier        string `json:"tier,omitempty"`
		Model       string `json:"model,omitempty"`
		Provider    string `json:"provider,omitempty"`
		ActiveDefID string `json:"active_def_id,omitempty"`
		Tools       int    `json:"tools_count"`
		// Error surfaces a per-name lookup failure (e.g. DB connection
		// drop while resolving ActiveDefID). Empty when the lookup
		// succeeded or the name has no DB row (the NotFound case
		// silently omits ActiveDefID rather than reporting an error —
		// not-yet-forked is the common "no active def" state).
		Error string `json:"error,omitempty"`
	}
	names := make([]string, 0, len(c.Cfg.Agents))
	for n := range c.Cfg.Agents {
		if in.Prefix != "" && !strings.HasPrefix(n, in.Prefix) {
			continue
		}
		names = append(names, n)
	}
	sort.Strings(names)

	out := make([]agentSummary, 0, len(names))
	for _, name := range names {
		def := c.Cfg.Agents[name]
		s := agentSummary{
			Name:     name,
			Tier:     def.Tier,
			Model:    def.Model,
			Provider: def.Provider,
			// The effective tools a run resolves (with Calc unless removed); a
			// "-Name" removal is no tool held.
			Tools: len(toolGrants(config.EffectiveTools(def.Tools))),
		}
		// Active def_id from the v0.8.5 substrate. Best-effort — if
		// Store is nil or no active row, we omit the field. Non-
		// NotFound errors are unusual but possible (e.g. DB connection
		// drop mid-call); surface them as a per-name `error` key + log
		// so operators see the partial failure without losing the rest
		// of the catalog. PR 2 review fix.
		if c.Store != nil {
			// RFC N: read the active pointer within the agent's own tenant
			// (from the authoritative run identity in ctx; "" = shared).
			row, err := c.Store.AgentDefGetActive(ctx, tools.RunIdentity(ctx).TenantID, name)
			if err == nil {
				s.ActiveDefID = row.DefID
			} else {
				var nf *store.ErrNotFound
				if !errors.As(err, &nf) {
					s.Error = err.Error()
					slog.WarnContext(ctx, "context agents: AgentDefGetActive failed", "agent_name", name, "err", err)
				}
			}
		}
		out = append(out, s)
	}
	return okJSONCount(map[string]any{"agents": out, "count": len(out)}, len(out))
}

// ---- lineage ----

// defVisible reports whether this run may see an agent def. A def_id is a
// global handle, so a read by id must re-apply the tenant boundary: the
// caller's own tenant and the shared "" base (the same set fork accepts as a
// parent), or every tenant for a substrate:admin. A def the caller may not see
// must read exactly like one that does not exist — a different answer would
// tell a guessed id's existence across the boundary.
func defVisible(ctx context.Context, row store.AgentDefRow) bool {
	return row.TenantID == "" || row.TenantID == tools.RunIdentity(ctx).TenantID || defCallerIsAdmin(ctx)
}

func (c *Context) execLineage(ctx context.Context, in contextInput) (tools.Result, error) {
	if c.Store == nil {
		return errBusiness("lineage: not configured (no Store backend)", "This deployment has no definition store; do not retry."), nil
	}
	if in.DefID == "" {
		return errValidation("lineage: missing required field: def_id (use Context.agents to discover def_ids)", ""), nil
	}
	depth := in.Depth
	if depth <= 0 {
		depth = 10
	}
	if depth > 100 {
		depth = 100
	}

	root, err := c.Store.AgentDefGet(ctx, in.DefID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return errNotFound(fmt.Sprintf("lineage: def_id %q not found", in.DefID), "Find def_ids with op=agents."), nil
		}
		return errFrom(fmt.Sprintf("lineage: %s", err), err), nil
	}
	if !defVisible(ctx, root) {
		return errNotFound(fmt.Sprintf("lineage: def_id %q not found", in.DefID), "Find def_ids with op=agents."), nil
	}

	type defSummary struct {
		DefID       string `json:"def_id"`
		Name        string `json:"name"`
		Version     int    `json:"version"`
		ParentDefID string `json:"parent_def_id,omitempty"`
		Retired     bool   `json:"retired"`
		Description string `json:"description,omitempty"`
	}
	toSummary := func(row store.AgentDefRow) defSummary {
		return defSummary{
			DefID:       row.DefID,
			Name:        row.Name,
			Version:     row.Version,
			ParentDefID: row.ParentDefID,
			Retired:     row.Retired,
			Description: row.Description,
		}
	}

	// Walk ancestors via parent_def_id chain.
	ancestors := make([]defSummary, 0, depth)
	cur := root
	for i := 0; i < depth && cur.ParentDefID != ""; i++ {
		parent, err := c.Store.AgentDefGet(ctx, cur.ParentDefID)
		if err != nil {
			var nf *store.ErrNotFound
			if errors.As(err, &nf) {
				break // chain ended at a row that's been deleted
			}
			return errFrom(fmt.Sprintf("lineage: walk ancestors: %s", err), err), nil
		}
		if !defVisible(ctx, parent) {
			break // the chain continues outside this run's tenants
		}
		ancestors = append(ancestors, toSummary(parent))
		cur = parent
	}

	// Walk descendants breadth-first via AgentDefListChildren. Cap
	// the TOTAL node count (not just depth) so a high-fan-out lineage
	// doesn't produce a multi-megabyte JSON blob — depth alone could
	// still blow up under heavy fork branching (PR 2 review fix).
	// On overflow we stop the BFS, set truncated=true, and return
	// whatever was collected so far.
	const maxDescendants = 500
	var descendants []defSummary
	truncated := false
	frontier := []store.AgentDefRow{root}
	for d := 1; d <= depth && len(frontier) > 0 && !truncated; d++ {
		var next []store.AgentDefRow
		for _, r := range frontier {
			children, err := c.Store.AgentDefListChildren(ctx, r.DefID)
			if err != nil {
				return errFrom(fmt.Sprintf("lineage: walk descendants: %s", err), err), nil
			}
			for _, ch := range children {
				// A shared "" def is forked by every tenant; its children in
				// other tenants are not this run's to see, nor their subtrees.
				if !defVisible(ctx, ch) {
					continue
				}
				if len(descendants) >= maxDescendants {
					truncated = true
					break
				}
				descendants = append(descendants, toSummary(ch))
				next = append(next, ch)
			}
			if truncated {
				break
			}
		}
		frontier = next
	}

	return okJSON(map[string]any{
		"root":        toSummary(root),
		"ancestors":   ancestors,
		"descendants": descendants,
		"depth":       depth,
		"truncated":   truncated,
	})
}

// ---- evaluations ----

func (c *Context) execEvaluations(ctx context.Context, in contextInput) (tools.Result, error) {
	if c.Store == nil {
		return errBusiness("evaluations: not configured (no Store backend)", "This deployment has no evaluation store; do not retry."), nil
	}
	if in.DefID == "" {
		return errValidation("evaluations: missing required field: def_id (use Context.agents to discover def_ids)", ""), nil
	}
	// The aggregate answers for any id, known or not, so resolve the def first:
	// an unknown id and another tenant's id must both be refused, identically.
	def, err := c.Store.AgentDefGet(ctx, in.DefID)
	if err != nil {
		var nf *store.ErrNotFound
		if !errors.As(err, &nf) {
			return errFrom(fmt.Sprintf("evaluations: %s", err), err), nil
		}
	}
	// Every user's runs score a def, so its aggregate is cross-user by nature:
	// an isolated member's run, confined to its own user, is refused it the
	// same way.
	if err != nil || !defVisible(ctx, def) || tools.RunIdentity(ctx).Isolated {
		return errNotFound(fmt.Sprintf("evaluations: def_id %q not found", in.DefID), "Find def_ids with op=agents."), nil
	}
	// Seeing a shared def is not seeing every tenant's scores of it.
	agg, err := c.Store.EvaluationAggregate(ctx, in.DefID, store.AggregateOpts{
		IncludeLineage: in.IncludeLineage,
		Tenant:         evalTenantFilter(ctx),
	})
	if err != nil {
		return errFrom(fmt.Sprintf("evaluations: %s", err), err), nil
	}
	return okJSON(agg)
}

// ---- channels ----

func (c *Context) execChannels(ctx context.Context, in contextInput) (tools.Result, error) {
	pol := tools.PolicyOf(ctx).Channel
	type channelSummary struct {
		Name        string `json:"name"`
		Scope       string `json:"scope,omitempty"`
		Semantic    string `json:"semantic,omitempty"`
		DefaultTTL  int    `json:"default_ttl,omitempty"`
		MaxMessages int    `json:"max_messages,omitempty"`
		Publisher   string `json:"publisher,omitempty"`
		Hold        bool   `json:"hold,omitempty"`
		Publish     bool   `json:"publish"`
		Subscribe   bool   `json:"subscribe"`
		// Listen is set only where the agent may listen (RFC HL), so the
		// listing of an agent without channels.listen reads as it did.
		Listen bool `json:"listen,omitempty"`
	}
	// Union of operator-declared channels + the caller's publish /
	// subscribe lists. Operator may declare channels the agent has no
	// ACL on — surfaced so the agent sees what exists even when it
	// can't write/read (good for "what bus does the operator run?"
	// discovery).
	allNames := make(map[string]bool, len(pol.Channels))
	for n := range pol.Channels {
		allNames[n] = true
	}
	// publish/subscribe lists may contain wildcards (e.g. `findings/*`);
	// those don't expand into the result set here — we surface the
	// declared channels only. The bools below reflect whether the
	// exact name appears in either list.
	publishSet := stringSet(pol.Publish)
	subscribeSet := stringSet(pol.Subscribe)
	listenSet := stringSet(pol.Listen)

	out := make([]channelSummary, 0, len(allNames))
	for name := range allNames {
		if in.Prefix != "" && !strings.HasPrefix(name, in.Prefix) {
			continue
		}
		def := pol.Channels[name]
		out = append(out, channelSummary{
			Name:        name,
			Scope:       def.Scope,
			Semantic:    def.Semantic,
			DefaultTTL:  def.DefaultTTL,
			MaxMessages: def.MaxMessages,
			Publisher:   def.Publisher,
			Hold:        def.Hold,
			Publish:     publishSet[name],
			Subscribe:   subscribeSet[name],
			Listen:      listenSet[name],
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return okJSON(map[string]any{
		"channels":            out,
		"count":               len(out),
		"publish_wildcards":   filterWildcards(pol.Publish),
		"subscribe_wildcards": filterWildcards(pol.Subscribe),
		"listen_wildcards":    filterWildcards(pol.Listen),
	})
}

func stringSet(xs []string) map[string]bool {
	out := make(map[string]bool, len(xs))
	for _, x := range xs {
		out[x] = true
	}
	return out
}

// filterWildcards returns only the entries that look like wildcards
// (anchored prefix patterns ending in `/*`). The non-wildcard entries
// are already surfaced via the per-channel publish/subscribe bools.
func filterWildcards(xs []string) []string {
	var out []string
	for _, x := range xs {
		if strings.HasSuffix(x, "/*") {
			out = append(out, x)
		}
	}
	return out
}

// ---- help ----

func (c *Context) execHelp(ctx context.Context, in contextInput) (tools.Result, error) {
	if c.Help == nil {
		return errBusiness("help: not configured (no Help registry; operator misconfiguration)", "No help is available on this deployment; use op=doc for a tool's description."), nil
	}
	// Query mode (RFC BL P1): hybrid section search over the help index. Takes
	// precedence over topic — an agent that knows what it's looking for but not
	// which topic searches first, then fetches the winning topic by slug.
	if q := strings.TrimSpace(in.Query); q != "" {
		res, err := help.QueryIndex(ctx, c.Help, c.Store, c.Embedder, q, 0)
		if err != nil {
			return errFrom(fmt.Sprintf("help query: %s", err), err), nil
		}
		return okJSON(map[string]any{
			"query":   q,
			"mode":    res.Mode, // "hybrid" (indexed) | "substring" (degraded)
			"results": res.Results,
			"count":   len(res.Results),
			"hint":    "Call help with topic=<topic_slug> to read a matching topic's full content.",
		})
	}
	if in.Topic == "" {
		// Index mode: return all topics' name + description +
		// source. Body is intentionally OMITTED so the index stays
		// compact — agents call back with topic=<name> for content.
		type idxEntry struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Source      string `json:"source"`
		}
		// Operation articles are left out: there are hundreds, and each is
		// listed by its tool article, which is in the index.
		names := c.Help.IndexNames()
		out := make([]idxEntry, 0, len(names))
		for _, n := range names {
			t, _ := c.Help.Get(n)
			out = append(out, idxEntry{
				Name:        t.Name,
				Description: t.Description,
				Source:      t.Source,
			})
		}
		return okJSON(map[string]any{
			"topics": out,
			"count":  len(out),
			"hint":   "Call help with topic=<name> to read a topic's full content. A tool's article lists its operations; read one as topic=<Tool>/<op>.",
		})
	}
	t, ok := c.Help.Get(in.Topic)
	if !ok {
		// Surface what exists in the error so the model can self-correct
		// without a second round-trip: the tool's operations when it asked for
		// one that has no article, else the index.
		if tool, _, isOp := strings.Cut(opSpelling.Replace(strings.TrimSpace(in.Topic)), "/"); isOp {
			if art, ok := c.Help.Get(tool); ok && art.Tool != "" {
				var ops []string
				for _, o := range c.Help.OpsOf(art.Tool) {
					ops = append(ops, o.Name)
				}
				for _, s := range c.Help.SectionsOf(art.Tool) {
					ops = append(ops, s.Name)
				}
				return errNotFound(fmt.Sprintf("help: topic %q not found; %s documents: %s", in.Topic, art.Tool, strings.Join(ops, ", ")), ""), nil
			}
		}
		return errNotFound(fmt.Sprintf("help: topic %q not found (available: %s)", in.Topic, strings.Join(c.Help.IndexNames(), ", ")), ""), nil
	}
	resp := map[string]any{
		"name":        t.Name,
		"description": t.Description,
		"content":     t.Content,
		"source":      t.Source,
	}
	// A tool article is an index of its operations, or of its sections for a
	// tool with no op; the lists come from what is loaded, so they cannot name an
	// article that does not exist.
	if t.Tool != "" && !t.IsOpArticle() && !t.IsSectionArticle() {
		type opEntry struct {
			Topic       string `json:"topic"`
			Description string `json:"description"`
		}
		var ops, secs []opEntry
		for _, o := range c.Help.OpsOf(t.Tool) {
			ops = append(ops, opEntry{Topic: o.Name, Description: o.Description})
		}
		if len(ops) > 0 {
			resp["operations"] = ops
		}
		for _, s := range c.Help.SectionsOf(t.Tool) {
			secs = append(secs, opEntry{Topic: s.Name, Description: s.Description})
		}
		if len(secs) > 0 {
			resp["sections"] = secs
		}
	}
	return okJSON(resp)
}

// opSpelling folds the ways a model writes an operation topic (Memory.recall,
// "Memory recall") onto the canonical Memory/recall.
var opSpelling = strings.NewReplacer(".", "/", " ", "/")

var _ tools.Tool = (*Context)(nil)

// HasHelpTopic implements tools.HelpIndex: an exact-name lookup, because the
// pointer a tool's description carries must resolve exactly as written.
func (c *Context) HasHelpTopic(name string) bool { return c.Help.Has(name) }

// HelpArguments implements tools.OpArgumentIndex: the arguments an operation
// article documents, and whether it has an Arguments section at all.
func (c *Context) HelpArguments(topic string) ([]string, bool) {
	if !c.Help.Has(topic) {
		return nil, false
	}
	t, _ := c.Help.Get(topic)
	return t.Arguments()
}

// HelpContent implements tools.HelpContentIndex: the text Context op=help
// returns for exactly this topic, so a hint and a help call read the same.
func (c *Context) HelpContent(topic string) (string, bool) {
	if !c.Help.Has(topic) {
		return "", false
	}
	t, _ := c.Help.Get(topic)
	return t.Content, true
}

// HelpTopicTool implements tools.HelpContentIndex: the tool a help call's
// topic documents, resolved the way op=help resolves it (spellings such as
// Memory.recall, and aliases), so a read counts however it was asked for.
func (c *Context) HelpTopicTool(topic string) string {
	if c.Help == nil {
		return ""
	}
	t, ok := c.Help.Get(topic)
	if !ok {
		t, ok = c.Help.Get(opSpelling.Replace(strings.TrimSpace(topic)))
	}
	if !ok {
		return ""
	}
	return t.Tool
}

// HelpExample implements tools.HelpIndex: the first call example in topic,
// compacted to one line. Only examples for the topic's own tool count — an
// article may show a neighbouring tool's call in passing.
func (c *Context) HelpExample(topic string) (string, bool) {
	if !c.Help.Has(topic) {
		return "", false
	}
	t, _ := c.Help.Get(topic)
	exs, err := t.Examples()
	if err != nil {
		return "", false
	}
	for _, ex := range exs {
		if t.Tool != "" && ex.Tool != t.Tool {
			continue
		}
		var buf bytes.Buffer
		if json.Compact(&buf, ex.Input) != nil {
			continue
		}
		return buf.String(), true
	}
	return "", false
}

// reportGrants adds what this run's scoped tools and definition tools let it do.
func (c *Context) reportGrants(ctx context.Context, out map[string]any) {
	if sc := c.scopeReport(ctx); len(sc) > 0 {
		out["scopes"] = sc
	}
	if ca := c.codeAuthoring(ctx); ca != nil {
		out["code_authoring"] = ca
	}
}

// codeAuthoring tells an agent holding AgentDef or TeamDef whether it may store
// new code (code_body), so it does not write a body only to have the save
// refused. nil for an agent that holds neither.
func (c *Context) codeAuthoring(ctx context.Context) map[string]any {
	allowSet, limited := agentToolSet(ctx)
	holds := func(name string) bool {
		return (!limited || policy.Matches(name, allowSet)) &&
			slices.ContainsFunc(c.Tools, func(t tools.Tool) bool { return t.Name() == name })
	}
	if !holds("AgentDef") && !holds("TeamDef") {
		return nil
	}
	may, _, err := MayAuthorCode(ctx, c.CodeAuthors)
	switch {
	case err != nil:
		return map[string]any{"allowed": false, "reason": "who may store code (code_body) could not be checked; a save with new code is refused until it can"}
	case !may:
		return map[string]any{"allowed": false, "reason": "a run may not store new or changed code (code_body) on this deployment; leave the code as it is, or ask the operator"}
	}
	return map[string]any{"allowed": true}
}

// scopeFieldReport is one tools.ScopeField as op=self shows it: the granted
// values as a list a model can read at a glance, the refused ones with the
// reason a call would be given.
type scopeFieldReport struct {
	Applies string            `json:"applies,omitempty"`
	Granted []string          `json:"granted"`
	Refused map[string]string `json:"refused,omitempty"`
}

// scopeReport is the per-tool scope grants of this run's scoped tools, keyed by
// tool name. Filtered by the run's effective tools exactly as op=tools is: an
// agent learns nothing about tools it does not hold.
func (c *Context) scopeReport(ctx context.Context) map[string][]scopeFieldReport {
	allowSet, ok := agentToolSet(ctx)
	out := map[string][]scopeFieldReport{}
	for _, t := range c.Tools {
		st, scoped := t.(tools.ScopedTool)
		if !scoped || (ok && !policy.Matches(t.Name(), allowSet)) {
			continue
		}
		var fields []scopeFieldReport
		for _, f := range st.ScopeGrants(ctx) {
			r := scopeFieldReport{Applies: f.Applies, Granted: []string{}}
			for _, g := range f.Grants {
				if g.Granted {
					r.Granted = append(r.Granted, g.Scope)
					continue
				}
				if r.Refused == nil {
					r.Refused = map[string]string{}
				}
				r.Refused[g.Scope] = g.Reason
			}
			fields = append(fields, r)
		}
		out[t.Name()] = fields
	}
	return out
}

// selfNames reads the names the end-user declared for themselves in their user-root
// Document's Identity section.
//
// ONE PARSER, deliberately: memory.ParseSelfNames owns the rule that a declaration must be a
// bullet at column 0, which is what stops the shipped template's own indented example from
// naming every unedited profile after it. A second copy of that rule in another language is
// a second chance to get it wrong.
//
// Best-effort and read-only. No store, no SQL Memory, no user on the run, no document, or an
// unedited one all yield nothing — and nothing is the honest answer, since the alternative is
// asserting an owner nobody declared.
func (c *Context) selfNames(ctx context.Context, ident tools.RunIdentityValue) []string {
	if c.Store == nil || c.SqlMem == nil || ident.UserID == "" {
		return nil
	}
	d := &Document{Store: c.Store, SqlMem: c.SqlMem}
	req, err := json.Marshal(map[string]any{
		"op": "export_md", "scope": "user", "path": memrank.UserRootPath,
		"include_metadata": false,
	})
	if err != nil {
		return nil
	}
	res, execErr := d.Execute(ctx, req)
	if execErr != nil || res.IsError {
		return nil
	}
	var out struct {
		Markdown string `json:"markdown"`
	}
	if json.Unmarshal([]byte(res.Text), &out) != nil {
		return nil
	}
	return memrank.ParseSelfNames(out.Markdown)
}

// reportPerson adds identity and git_author to op=self. git_author is who
// this run's commits would name as author (RFC IF Q5), under git.author mode
// user and for a run that would commit as its user (GitAuthor.identity's
// conditions); absent when it would commit as the operator. Not secret:
// every such commit shows it.
func (c *Context) reportPerson(ctx context.Context, ident tools.RunIdentityValue, out map[string]any) {
	if id := c.identityReport(ctx); id != nil {
		out["identity"] = id
	}
	if ga := c.gitAuthorReport(ctx, ident); ga != nil {
		out["git_author"] = ga
	}
}

// gitAuthorReport is the author a commit by this run would name, nil when
// it would name the operator or the agent.
func (c *Context) gitAuthorReport(ctx context.Context, ident tools.RunIdentityValue) *useraddr.Author {
	if c.Cfg == nil {
		return nil
	}
	conf := c.Cfg.Git.Author.Resolved()
	if !commitsAsUser(conf, ident) {
		return nil
	}
	var dir useraddr.Directory
	if c.Store != nil {
		dir = c.Store
	}
	a := GitAuthorPolicy(conf, c.Deployment).Author(ctx, dir, ident.TenantID, ident.UserID)
	return &a
}

// reportReachGrants adds to op=self the grants that reach beyond the runtime:
// the Git network operations the run may perform (RFC FB), what it may do
// with workspaces (RFC GW) and the outbound webhooks it may call (RFC HX),
// so an agent can tell a refused call from a broken remote, worker or
// endpoint. Always present: an empty git_remote is the answer "local
// repository work only", workspace ops [] with open false is "no workspace
// access", and webhooks [] is "no outbound webhook". Webhooks are names only:
// the Webhook tool's list op describes each one the run may call.
func reportReachGrants(out map[string]any, p tools.RunPolicy) {
	out["git_remote"] = p.GitRemote.Ops()
	// The directions Document set_remote, sync, diff_remote and unbind may act in (RFC
	// IC); empty means none from this run.
	out["document_sync"] = p.DocumentSync.Directions()
	out["workspace"] = p.Workspace.Report()
	out["webhooks"] = nonNilStrings(p.Webhooks.Names)
}

// reportContextPolicy adds how op=self's run manages its history: the resolved
// `context` block, and the evictions it has made.
func reportContextPolicy(ctx context.Context, out map[string]any) {
	// context_policy: the resolved layered-context / retention settings in effect
	// for this run (RFC CR) — mode (append|recap) + its knobs, inherited down the
	// spawn tree. DISTINCT from op=self's `context`, which reports how full the window
	// is: this reports HOW the history is distilled. In recap mode an agent's older
	// reasoning is folded into a running recap; op=compact triggers a recap rather
	// than a compaction. Omitted when no context block is configured (append).
	if cx := tools.PolicyOf(ctx).Context; !cx.IsZero() {
		out["context_policy"] = cx
	}
	// eviction: what op=evict has taken out so far and what is left to take.
	// Present only where op=evict would work, so its absence says it would not.
	if ev := tools.ContextEvictorOf(ctx); ev != nil {
		out["eviction"] = ev.Stats()
	}
	// loaded_skills: the skills whose text is in the context now, with its
	// size. Absent when none is loaded.
	if u := tools.SkillUnloaderOf(ctx); u != nil {
		if loaded := u.LoadedSkills(); len(loaded) > 0 {
			out["loaded_skills"] = loaded
		}
	}
}
