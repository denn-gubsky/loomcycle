package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/skillmatch"
	"github.com/denn-gubsky/loomcycle/internal/skills"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/policy"
)

// SkillTool is the dynamic-discovery counterpart to the static skill
// bundling in `internal/config`. The model invokes it with a skill
// name; the tool returns the skill body as a tool_result.
//
// When to prefer Approach B (this tool) over Approach A (config-load
// bundling):
//
//   - The agent has a long menu of candidate skills and uses only a
//     few per run (pay-as-you-go beats always-bundle).
//   - The skill set evolves at runtime — operators drop new skills
//     into LOOMCYCLE_SKILLS_ROOT without restarting loomcycle.
//   - You want the model to surface "I needed cv-voice-applier here"
//     in transcripts (the tool_call event names the skill explicitly).
//
// When to prefer Approach A:
//
//   - Every referenced skill is referenced unconditionally (the
//     current jobs-search-agent shape). Bundling rides the system-
//     prompt cache; the tool path re-bills the body per call when
//     the conversation prefix doesn't include it yet.
//
// Both approaches share the same `internal/skills` loader and the
// same intersection-check semantics — a skill's `allowed-tools` must
// be a subset of the bundling/calling agent's `tools`.
//
// Wire shape:
//
//	{
//	  "name": "voice-applier"   // a key under LOOMCYCLE_SKILLS_ROOT
//	}
//
// SECURITY: subset enforcement happens HERE, at tool-call time, against
// the agent's effective tools (which it reads from the run's policy,
// RunPolicy.Tools). A skill that demands a tool the
// current agent doesn't have is refused with an IsError tool_result —
// matching the config-load behaviour for static bundling.
type SkillTool struct {
	// Set is the loaded skill registry, populated from
	// LOOMCYCLE_SKILLS_ROOT at server boot. Shared with Approach A
	// (config-load bundling) so a skill change is visible to both
	// paths after a SIGHUP/restart.
	//
	// The calling agent's effective tools is NOT a field —
	// it varies per request and is read from ctx via RunPolicy.Tools.
	// The HTTP server attaches it before invoking the loop.
	Set *skills.Set

	// Store is the persistence backend used by the v0.8.22 SkillDef
	// substrate. When non-nil, Execute consults SkillDefGetActive
	// before falling back to the static Set — so a promoted
	// SkillDef row overrides the on-disk SKILL.md body for the same
	// name. Nil = pre-v0.8.22 behaviour (Set only).
	Store store.Store

	// TeamSkills, when set, returns the skills the calling agent's team
	// declares for itself — ok=true only when the caller is one of that
	// team's own agents, inside a walk of the team (or a resume or
	// continuation of one). Such an agent lists and loads a team skill its
	// `skills` grants by exactly "./<name>" (teamgraph.LocalSkillGranted),
	// under that same name; no other caller and no other spelling reaches
	// one. nil = no team skills on this server. Wired by the HTTP server,
	// which reads the team version the run's scope records.
	TeamSkills func(ctx context.Context) (skills map[string]teamgraph.LocalSkill, ok bool, err error)
}

const skillInputSchema = `{
  "type": "object",
  "properties": {
    "op": {"type": "string", "enum": ["invoke", "list", "unload"], "description": "invoke (default) loads a skill body by name; list enumerates the skills this agent may use and marks the loaded ones; unload takes a loaded skill's text out of your context."},
    "name": {"type": "string", "description": "op=invoke: the skill name to load (supports /-grouped names like doc/redactor). A skill your team declares for its own agents is named ./<name>, as op=list shows it. op=unload: the loaded skill to take out, by the name you loaded it with."},
    "pattern": {"type": "string", "description": "op=list: optional /-glob filter (e.g. doc/*, marketing/**)."},
    "when": {"type": "string", "enum": ["now"], "description": "op=unload only: \"now\" = before the next model call, even if that wastes the prompt cache."}
  },
  "additionalProperties": false
}`

const skillDescription = `Discover and load domain-specific instruction sets (skills) on demand. ` +
	`op=list enumerates the skills you may use (optionally filtered by a /-glob pattern) and marks the ones loaded now; ` +
	`op=invoke (the default when only a name is given) loads a named skill's body as the tool_result; ` +
	`op=unload replaces a loaded skill's text in your context with a one-line note once you no longer need its instructions. ` +
	`Skills you may access are governed by the agent's skills: allowlist; a skill's tools must be a subset of yours (refusals are surfaced as is_error). ` +
	`Full guide (on-demand model, skills: allowlist, /-grouping, authoring): call Context op=help topic=skills.`

type skillInput struct {
	Op      string `json:"op"`
	Name    string `json:"name"`
	Pattern string `json:"pattern"`
	When    string `json:"when"`
}

// Name implements tools.Tool.
func (s *SkillTool) Name() string { return "Skill" }

// UsageHint implements tools.HintedTool — surfaced by Context op=guide.
func (s *SkillTool) UsageHint() string {
	return "Load a skill by name to pull its guidance into context; you can only load skills your agent's skills allowlist permits."
}

// Description implements tools.Tool.
func (s *SkillTool) Description() string { return skillDescription }

// InputSchema implements tools.Tool.
func (s *SkillTool) InputSchema() json.RawMessage { return json.RawMessage(skillInputSchema) }

// Execute implements tools.Tool.
//
// Resolution order (v0.8.22):
//  1. SkillDefGetActive(name) — DB-promoted active definition wins
//     when the Store is wired. Body + tools come from the
//     DB row.
//  2. Set.Get(name) — fall back to the static filesystem-loaded
//     SKILL.md.
//
// Pre-v0.8.22 behaviour (no Store) collapses to step 2 only.
func (s *SkillTool) Execute(ctx context.Context, input json.RawMessage) (tools.Result, error) {
	var in skillInput
	if err := json.Unmarshal(input, &in); err != nil {
		return errValidation(fmt.Sprintf("invalid input JSON: %s", err), "Send the input as a JSON object matching the tool schema."), nil
	}
	op := strings.TrimSpace(in.Op)
	if op == "" {
		op = "invoke" // back-compat: {"name": ...} with no op invokes.
	}
	policy := tools.PolicyOf(ctx).Skill
	switch op {
	case "list":
		return s.execList(ctx, policy, strings.TrimSpace(in.Pattern))
	case "invoke":
		return s.execInvoke(ctx, policy, strings.TrimSpace(in.Name))
	case "unload":
		return s.execUnload(ctx, strings.TrimSpace(in.Name), in.When)
	default:
		return errValidation(fmt.Sprintf("Skill: unknown op %q (want \"invoke\", \"list\" or \"unload\")", op), ""), nil
	}
}

// execInvoke loads a named skill's body, gated by the agent's RFC BA `skills:`
// allowlist and the skill-tools ⊆ agent-tools invariant.
func (s *SkillTool) execInvoke(ctx context.Context, policy tools.SkillPolicyValue, name string) (tools.Result, error) {
	if name == "" {
		return errValidation("missing required field: name", "Pass `name`: a skill from op=list."), nil
	}
	if local, ok := teamgraph.LocalRef(name); ok {
		return s.execInvokeTeamSkill(ctx, policy, name, local)
	}
	// RFC BA: the agent's `skills:` allowlist gates WHICH skills it may load.
	if !skillmatch.Allowed(policy.Effective(), name) {
		return errPermission(fmt.Sprintf("skill %q is not permitted by this agent's `skills:` allowlist", name),
			"Use a skill from op=list, or ask an operator to add this one to the agent's skills."), nil
	}
	body, allowedTools, source, fail := s.resolveSkill(ctx, name)
	if fail != nil {
		return *fail, nil
	}
	// SECURITY: enforce skill.tools ⊆ agent.tools at tool-call time. Agent
	// tools are read from ctx so the SkillTool struct stays per-server. Prefer
	// the raw patterns (globs intact) over the resolved effective list so a
	// glob-scoped skill matches a glob-scoped agent (see skillToolsExceedingAgent).
	agentTools := tools.PolicyOf(ctx).Tools
	agentPatterns := tools.PolicyOf(ctx).ToolPatterns
	if widening := skillToolsExceedingAgent(allowedTools, agentTools, agentPatterns); len(widening) > 0 {
		return errPermission(fmt.Sprintf(
			"skill %q (%s) requires tools %v not granted by this agent's tools — skills cannot widen the agent's tool set",
			name, source, widening,
		), "Use another skill, or ask an operator to grant this agent those tools."), nil
	}
	return tools.Result{Text: body}, nil
}

// skillUnloadAnswer is op=unload's result.
type skillUnloadAnswer struct {
	Name     string `json:"name"`
	Unloaded bool   `json:"unloaded"`
	// Applied says when the text leaves: "next_call" or "deferred".
	Applied    string `json:"applied,omitempty"`
	FreedChars int    `json:"freed_chars,omitempty"`
	Note       string `json:"note"`
}

// execUnload takes a loaded skill's text out of the run's context (RFC JN).
// It needs no allowlist check: it reaches only what this run's own invoke
// calls returned, and a skill that never loaded has nothing to take.
func (s *SkillTool) execUnload(ctx context.Context, name, when string) (tools.Result, error) {
	if name == "" {
		return errValidation("missing required field: name", "Pass `name`: a skill op=list marks as loaded."), nil
	}
	if when != "" && when != contextEvictWhenNow {
		return errValidation(fmt.Sprintf("when %q is not a value of when", when), `Pass when:"now", or leave it out to let the runtime pick the moment.`), nil
	}
	if tools.IsOffRunPlane(ctx) || tools.RunID(ctx) == "" {
		return errBusiness("op=unload is available only inside an agent run", "Only an agent can unload a skill from its own context; there is none here."), nil
	}
	u := tools.SkillUnloaderOf(ctx)
	if u == nil {
		return errValidation("unload is not available for this run: it keeps no tool-result history a skill could be taken out of (context.mode stateful, a code-js agent)",
			"Continue without unloading."), nil
	}
	o := u.UnloadSkill(name, when == contextEvictWhenNow)
	out := skillUnloadAnswer{Name: name, Unloaded: o.Results > 0, Applied: o.Applied, FreedChars: o.Chars}
	switch {
	case o.Results > 0 && o.Applied == "deferred":
		out.Note = "Accepted. The text is replaced by a note at a later moment that does not waste the prompt cache; until then it is still in your context; pass when:\"now\" to take it out before your next call. Treat the skill's instructions as no longer applying from now."
	case o.Results > 0:
		out.Note = "Accepted. The text is replaced by a note before your next model call. Load the skill again with op=invoke if you need it."
	case o.Pending > 0:
		out.Note = "An unload of this skill is already accepted and waits for its moment. Pass when:\"now\" to take the text out before your next call."
	case o.TooSmall > 0:
		out.Note = "Left in context: the skill is shorter than the note that would replace it."
	default:
		out.Note = "Nothing to unload: no text of this skill is in your context. It was never loaded in this run, was unloaded already, or left with a compaction."
	}
	return okJSON(out)
}

// execInvokeTeamSkill loads a skill the caller's team declares for its own
// agents, named "./<local>". It is granted only by that exact entry in the
// agent's `skills` — the allowlist's patterns govern global skills and never
// reach one — and holds to skill.tools ⊆ agent.tools like any skill.
func (s *SkillTool) execInvokeTeamSkill(ctx context.Context, policy tools.SkillPolicyValue, name, local string) (tools.Result, error) {
	if !teamgraph.LocalSkillGranted(policy.Effective(), local) {
		return errPermission(fmt.Sprintf("skill %q is not granted to this agent: a team's own skill is granted by naming it exactly, as %q, in the skills of one of the team's own agents", name, name),
			"Use a skill from op=list."), nil
	}
	var (
		skills map[string]teamgraph.LocalSkill
		inTeam bool
		err    error
	)
	if s.TeamSkills != nil {
		skills, inTeam, err = s.TeamSkills(ctx)
	}
	if err != nil {
		return errFrom(fmt.Sprintf("skill %q: read the team's skills: %v", name, err), err), nil
	}
	if !inTeam {
		return errNotFound(fmt.Sprintf("skill %q names a team's own skill, which only that team's own agents can load, inside a walk of the team", name),
			"Use a skill from op=list."), nil
	}
	sk, ok := skills[local]
	if !ok {
		return errNotFound(fmt.Sprintf("unknown skill %q: this agent's team declares no skill of its own named %q", name, local),
			"Use a skill name from op=list."), nil
	}
	if widening := skillToolsExceedingAgent(sk.Tools, tools.PolicyOf(ctx).Tools, tools.PolicyOf(ctx).ToolPatterns); len(widening) > 0 {
		return errPermission(fmt.Sprintf(
			"skill %q (team) requires tools %v not granted by this agent's tools — skills cannot widen the agent's tool set",
			name, widening,
		), "Use another skill, or ask an operator to grant this agent those tools."), nil
	}
	return tools.Result{Text: sk.Body}, nil
}

// execList enumerates the skills this agent may use — the assembled catalog
// (static Set + inline skills + the caller's tenant substrate SkillDefs)
// filtered by the agent's `skills:` allowlist and an optional /-glob pattern.
func (s *SkillTool) execList(ctx context.Context, policy tools.SkillPolicyValue, pattern string) (tools.Result, error) {
	catalog := map[string]string{} // name → description
	if s.Set != nil {
		for _, n := range s.Set.Names() {
			desc := ""
			if sk, ok := s.Set.Get(n); ok {
				desc = sk.Description
			}
			catalog[n] = desc
		}
	}
	if s.Store != nil {
		if rows, err := s.Store.SkillDefListNames(ctx); err == nil {
			tid := tools.RunIdentity(ctx).TenantID
			for _, r := range rows {
				if r.TenantID != "" && r.TenantID != tid {
					continue // RFC N: only the caller's tenant + the shared "" base.
				}
				if !skillDefServable(r) {
					continue // invoke would not serve it (a static skill of the name is listed above)
				}
				if _, ok := catalog[r.Name]; !ok {
					catalog[r.Name] = ""
				}
			}
		}
	}
	type skillEntry struct {
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
		// Loaded: the skill's text is in the run's context now, LoadedChars of
		// it; UnloadPending while an accepted op=unload has not replaced it yet.
		Loaded        bool `json:"loaded,omitempty"`
		LoadedChars   int  `json:"loaded_chars,omitempty"`
		UnloadPending bool `json:"unload_pending,omitempty"`
	}
	out := make([]skillEntry, 0, len(catalog))
	for n, d := range catalog {
		if !skillmatch.Allowed(policy.Effective(), n) {
			continue
		}
		if pattern != "" && !skillmatch.Allowed([]string{pattern}, n) {
			continue
		}
		out = append(out, skillEntry{Name: n, Description: d})
	}
	// The team's own skills this agent is granted, under the name invoke
	// takes: "./<name>". Their grant is the exact entry, never the patterns
	// above, so they are listed apart from the catalog.
	if s.TeamSkills != nil {
		skills, _, err := s.TeamSkills(ctx) // nil unless the caller is a team's own agent
		if err != nil {
			return errFrom(fmt.Sprintf("Skill: read the team's skills: %v", err), err), nil
		}
		for local, sk := range skills {
			n := teamgraph.LocalRefPrefix + local
			if !teamgraph.LocalSkillGranted(policy.Effective(), local) {
				continue
			}
			if pattern != "" && !skillmatch.Allowed([]string{pattern}, n) {
				continue
			}
			out = append(out, skillEntry{Name: n, Description: sk.Description})
		}
	}
	if u := tools.SkillUnloaderOf(ctx); u != nil {
		loaded := map[string]tools.LoadedSkill{}
		for _, l := range u.LoadedSkills() {
			loaded[l.Name] = l
		}
		for i := range out {
			if l, ok := loaded[out[i].Name]; ok {
				out[i].Loaded, out[i].LoadedChars, out[i].UnloadPending = true, l.Chars, l.UnloadPending
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return okJSONCount(map[string]any{"skills": out}, len(out))
}

// skillDefServable reports whether invoke would serve a stored skill name:
// it has an active version (a version created with promote:false has none)
// and that version is not retired.
func skillDefServable(n store.SkillDefNameSummary) bool {
	return n.ActiveDefID != "" && !n.ActiveRetired
}

// skillFail boxes a classified failure for resolveSkill's return.
func skillFail(r tools.Result) *tools.Result { return &r }

// resolveSkill looks up a skill by name. Returns (body, tools,
// source, fail) where `source` is "skill_def" or "static" for the
// resolution branch — useful for operator diagnostics in widening
// refusals. fail is the classified tool result when the lookup fails
// (nil on success): its reasons differ in kind (a name that does not
// exist, no skills configured at all, a broken stored definition, a
// store error), and only here is the reason known.
func (s *SkillTool) resolveSkill(ctx context.Context, name string) (string, []string, string, *tools.Result) {
	// 1. DB-promoted active SkillDef wins when Store is wired: the run's own
	// tenant's, then the shared "" one — lookup.Skill's order, and the set
	// op=list offers. RFC N: the tenant is the authoritative run identity in
	// ctx; for the "" tenant the two passes are one.
	if s.Store != nil {
		tiers := []string{tools.RunIdentity(ctx).TenantID}
		if tiers[0] != "" {
			tiers = append(tiers, "")
		}
		for _, tier := range tiers {
			row, err := s.Store.SkillDefGetActive(ctx, tier, name)
			if err == nil && row.Retired {
				// A retired active version is out of service. The store keeps the
				// pointer (SkillDef fork forks from it), so it is refused here and
				// the name falls through to the next tier, as if never overridden.
				err = &store.ErrNotFound{Kind: "skill_def_active", ID: name}
			}
			if err == nil {
				var def skillDefOverlay
				if uerr := json.Unmarshal(row.Definition, &def); uerr != nil {
					return "", nil, "", skillFail(errBusiness(fmt.Sprintf("skill %q: corrupt active def %s: %v", name, row.DefID, uerr),
						"Ask an operator to repair or re-promote this skill; continue without it."))
				}
				if strings.TrimSpace(def.Body) == "" {
					// Shouldn't happen — SkillDef.create/fork reject empty
					// bodies — but defend against a hand-mucked DB row
					// rather than silently emitting an empty tool_result.
					return "", nil, "", skillFail(errBusiness(fmt.Sprintf("skill %q: active def %s has empty body", name, row.DefID),
						"Ask an operator to repair or re-promote this skill; continue without it."))
				}
				return def.Body, def.Tools, "skill_def", nil
			}
			var nf *store.ErrNotFound
			if !errors.As(err, &nf) {
				return "", nil, "", skillFail(errFrom(fmt.Sprintf("skill %q: lookup active def: %v", name, err), err))
			}
		}
		// Fall through to static lookup.
	}

	// 2. Static filesystem fallback.
	if s.Set == nil || len(s.Set.Names()) == 0 {
		// The static set is unset — common for registry-first operators
		// who deliberately unset LOOMCYCLE_SKILLS_ROOT to force every
		// skill through the substrate. The original error here pushed
		// operators toward the static path even when their actual
		// registry (the substrate) was healthy but missing this name.
		// Differentiate: substrate registered some skills (just not
		// this one) vs neither source configured at all.
		if s.Store != nil {
			all, lerr := s.Store.SkillDefListNames(ctx)
			// Only the names THIS run could load: its own tenant's and the
			// shared ones, the tiers resolveSkill reads. The listing spans
			// every tenant, and hinting from all of it disclosed other
			// tenants' skill names to anyone who asked for one that does not
			// exist.
			tenant := tools.RunIdentity(ctx).TenantID
			var names []store.SkillDefNameSummary
			seen := map[string]bool{}
			for _, n := range all {
				if (n.TenantID == tenant || n.TenantID == "") && skillDefServable(n) && !seen[n.Name] {
					seen[n.Name] = true
					names = append(names, n)
				}
			}
			if lerr == nil && len(names) > 0 {
				cap := 10
				if len(names) < cap {
					cap = len(names)
				}
				avail := make([]string, 0, cap)
				for _, n := range names[:cap] {
					avail = append(avail, n.Name)
				}
				more := ""
				if len(names) > cap {
					more = ", ..."
				}
				return "", nil, "", skillFail(errNotFound(fmt.Sprintf("unknown skill %q (substrate has: %s%s)", name, strings.Join(avail, ", "), more),
					"Use a skill name from op=list."))
			}
		}
		return "", nil, "", skillFail(errBusiness("Skill tool: no skills configured (push via POST /v1/_skilldef create, or set LOOMCYCLE_SKILLS_ROOT and populate <root>/<name>/SKILL.md for the static-MD path)",
			"No skills are available on this deployment; continue without one."))
	}
	sk, ok := s.Set.Get(name)
	if !ok {
		// Hint with the available names so the model can recover.
		names := s.Set.Names()
		hint := ""
		if len(names) > 0 {
			cap := 10
			if len(names) < cap {
				cap = len(names)
			}
			hint = " (available: " + strings.Join(names[:cap], ", ")
			if len(names) > cap {
				hint += ", ..."
			}
			hint += ")"
		}
		return "", nil, "", skillFail(errNotFound(fmt.Sprintf("unknown skill %q%s", name, hint), "Use a skill name from op=list."))
	}
	return sk.Body, sk.Tools, "static", nil
}

// skillToolsExceedingAgent returns the subset of skill tools the agent does
// NOT grant. skill.tools ⊆ agent.tools — a skill may never widen the agent.
//
// agentPatterns is the agent's RAW tool declaration (globs preserved, e.g.
// "mcp__sandbox__*"); agentTools is the run's EFFECTIVE list (that glob already
// RESOLVED to concrete pool tools like mcp__sandbox__open). When the raw
// patterns are attached we check against them with toolCoveredByRoot — the same
// root-covers logic SkillDef authorship uses — so a skill GLOB requirement
// matches the agent's declared glob (invoke-time and create-time agree). A
// concrete agent list can never cover a broader skill glob, which is why the
// resolved list alone gave a false "not granted" for a glob-scoped skill.
//
// Fallback (no raw patterns attached — legacy callers/tests): match the skill
// tool against the effective set via policy.Matches, preserving prior behavior.
//
// (RFC BA moved subset enforcement to Skill-invoke + SkillDef authorship;
// config-load no longer performs it — a pattern allowlist can't be resolved to
// a concrete skill set there.)
func skillToolsExceedingAgent(skillTools, agentTools, agentPatterns []string) []string {
	if len(skillTools) == 0 {
		return nil
	}
	var agentSet map[string]bool
	if len(agentPatterns) == 0 {
		agentSet = make(map[string]bool, len(agentTools))
		for _, t := range agentTools {
			agentSet[t] = true
		}
	}
	// A tool the agent's "-Name" entry removes is not the agent's, whatever
	// glob would cover it.
	grants, removed := config.SplitTools(agentPatterns)
	var widening []string
	for _, t := range skillTools {
		if len(agentPatterns) > 0 {
			if !toolCoveredByRoot(t, grants) || config.ToolRemoved(t, removed) {
				widening = append(widening, t)
			}
			continue
		}
		if !policy.Matches(t, agentSet) {
			widening = append(widening, t)
		}
	}
	return widening
}

var _ tools.Tool = (*SkillTool)(nil)
