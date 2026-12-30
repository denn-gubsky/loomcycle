package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// teamdef_hooks_from_run.go — a team's hooks are not a run's to change.
//
// A webhook is sent what the members say and do, at an address its author
// picks, and a gate may be what binds those members. So AgentDef's rule
// (checkHooks) holds for a team too, as one sentence:
//
//	When the version of a team in service, or the one a fork starts from, has
//	hooks, a run may write only a version identical to it in everything but
//	colors and layout; and a run adds hooks to no team.
//
// The whole definition is compared, not a list of the edits that lose a hook.
// A hook is lost by removing it, but as well by running another agent in its
// state, by leading the walk past that state, or by a cap or a timeout that
// ends it first. Prompts are compared too: an agent's answer picks the edge a
// walk takes and is what the next state reads, so its prompt is control flow.
//
// No run may set a hook, whoever started it, so no run is exempt.

const teamHooksFromRun = "a team's hooks cannot be changed from inside a run; an operator attaches them through the operator surfaces"

// hooksFromRunIssues is the rule for a definition a run is writing. parent is
// the version it forks, nil for a create; inService is what a run of the name
// gets now, nil when the name has none.
func (t *TeamDef) hooksFromRunIssues(ctx context.Context, def teamgraph.Definition, parent, inService *teamgraph.Definition) []teamIssue {
	if tools.RunID(ctx) == "" {
		return nil
	}
	if held := t.teamHooksHeld(ctx, &def, parent, inService); held != nil {
		return []teamIssue{*held}
	}
	// What is left is a version of a team without hooks, or an unchanged one.
	was := parent
	if was == nil {
		was = inService
	}
	if where := graphHooks(def); where != "" && (was == nil || teamDifference(*was, def) != "") {
		return []teamIssue{refused(teamIssueGraphInvalid, "hooks",
			fmt.Sprintf("team definition: %s has hooks: %s", where, teamHooksFromRun))}
	}
	return nil
}

// teamHooksHeld refuses a write, from inside a run, that would put next in the
// place of any of the versions in was that has hooks and differs from it. next
// is nil for a write that leaves no version at all (delete). Every write path
// asks this one function: create, fork and verify through hooksFromRunIssues,
// promote and delete through teamHooksHeldInService.
func (t *TeamDef) teamHooksHeld(ctx context.Context, next *teamgraph.Definition, was ...*teamgraph.Definition) *teamIssue {
	for _, base := range was {
		if base == nil {
			continue
		}
		differs, path := "leaves none of it", ""
		if next != nil {
			if path = teamDifference(*base, *next); path == "" {
				continue
			}
			differs = "differs at " + path
		}
		where, err := t.teamHooks(ctx, *base)
		if err != nil {
			issue := refused(teamIssueUncheckable, path, fmt.Sprintf("team definition: %v; try again", err))
			return &issue
		}
		if where == "" {
			continue
		}
		issue := refused(teamIssueGraphInvalid, path, fmt.Sprintf(
			"team definition: %s has hooks, so a run may change only the team's colors and layout, and this %s: %s",
			where, differs, teamHooksFromRun))
		return &issue
	}
	return nil
}

// teamHooksHeldInService is teamHooksHeld for an op that changes what is in
// service of team and writes no definition: promote, whose version is next, and
// delete, which has none.
func (t *TeamDef) teamHooksHeldInService(ctx context.Context, op, team string, next *teamgraph.Definition) error {
	inService, err := t.teamInServiceForRun(ctx, team)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	if held := t.teamHooksHeld(ctx, next, inService); held != nil {
		return fmt.Errorf("%s: %s", op, held.Detail)
	}
	return nil
}

// teamInServiceForRun is the version a run of team gets now, for a caller
// inside a run: the tenant's active one, else the shared one. nil outside a
// run, when the name has neither, and for a version that does not parse, which
// cannot run and so has no hook in force.
func (t *TeamDef) teamInServiceForRun(ctx context.Context, team string) (*teamgraph.Definition, error) {
	if tools.RunID(ctx) == "" {
		return nil, nil
	}
	active, err := ActiveTeam(ctx, t.Store, tools.RunIdentity(ctx).TenantID, team)
	if isNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read the version of team %q in service, whose hooks a run must keep: %w; try again", team, err)
	}
	def, err := teamgraph.Parse(active.Definition)
	if err != nil {
		return nil, nil
	}
	return &def, nil
}

// teamHooks names the first thing in def that has hooks, "" when nothing does:
// the walk, a state, one of the team's own agents, or an agent defined outside
// the team that a state runs. That one is looked up as a walk of the caller's
// tenant would (AgentChecked); one that does not exist has none, and one that
// cannot be read is an error.
func (t *TeamDef) teamHooks(ctx context.Context, def teamgraph.Definition) (string, error) {
	if where := graphHooks(def); where != "" {
		return where, nil
	}
	for _, name := range def.LocalAgentNames() {
		body, _ := def.LocalAgent(name)
		// A body that does not decode cannot be shown to have none.
		if agent, err := localAgentMergedDef(body); err != nil || !noHooks(agent.Hooks, agent.ToolHooks) {
			return fmt.Sprintf("the team's agent %q", teamgraph.LocalRefPrefix+name), nil
		}
	}
	var cfg *config.Config
	if t.Agents != nil {
		cfg = t.Agents.Cfg
	}
	tenantID := tools.RunIdentity(ctx).TenantID
	for _, ref := range teamgraph.AgentRefs(def) {
		if _, local := teamgraph.LocalRef(ref.Agent); local {
			continue
		}
		agent, ok, err := lookup.AgentChecked(ctx, t.Store, cfg, tenantID, ref.Agent)
		if err != nil {
			return "", fmt.Errorf("could not tell whether agent %q, which state %q runs, has hooks: %w", ref.Agent, ref.State, err)
		}
		if ok && !noHooks(agent.Hooks, agent.ToolHooks) {
			return fmt.Sprintf("agent %q, which state %q runs,", ref.Agent, ref.State), nil
		}
	}
	return "", nil
}

// graphHooks names the first place the team itself attaches hooks: the walk or
// a state.
func graphHooks(def teamgraph.Definition) string {
	if !noHooks(def.Hooks, nil) {
		return "the walk"
	}
	for _, st := range def.States {
		if !noHooks(st.Handler.Hooks, st.Handler.ToolHooks) {
			return fmt.Sprintf("state %q", st.ID)
		}
	}
	return ""
}

func noHooks(e hooks.EventHooks, t hooks.ToolHooks) bool { return sameHookSets(e, t, nil, nil) }

// teamDifference is the JSON path of the first element in which two definitions
// differ, colors and layout aside; "" when they are the same.
func teamDifference(a, b teamgraph.Definition) string {
	return jsonDifference("", comparableTeam(a), comparableTeam(b))
}

func comparableTeam(def teamgraph.Definition) any {
	def.Colors, def.Layout = nil, nil
	var out any
	raw, err := json.Marshal(def)
	if err == nil {
		// As written: two integers above 2^53 can be the same float64.
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		err = dec.Decode(&out)
	}
	if err != nil {
		// It was parsed from JSON, so this does not happen; if it did, an
		// error is equal to nothing.
		return err
	}
	return out
}

func jsonDifference(path string, a, b any) string {
	if reflect.DeepEqual(a, b) {
		return ""
	}
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok {
			return path
		}
		keys := make([]string, 0, len(av))
		for k := range av {
			keys = append(keys, k)
		}
		for k := range bv {
			if _, both := av[k]; !both {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			x, inA := av[k]
			y, inB := bv[k]
			at := teamgraph.PathKey(path, k)
			if inA != inB {
				return at
			}
			if d := jsonDifference(at, x, y); d != "" {
				return d
			}
		}
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return path
		}
		for i := range av {
			if d := jsonDifference(fmt.Sprintf("%s[%d]", path, i), av[i], bv[i]); d != "" {
				return d
			}
		}
	}
	return path
}
