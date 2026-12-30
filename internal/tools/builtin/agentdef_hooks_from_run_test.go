package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const agentHooksRule = "an agent's hooks cannot be changed from inside a run"

// gatedAgent is an agent "x" whose hooked version is in service because a RUN
// promoted it, so the promote guard lets a run take the name.
type gatedAgent struct {
	tool            *AgentDef
	operator, inRun context.Context
	// older is a version without hooks, hooked the one in service.
	older, hooked string
}

func newGatedAgent(t *testing.T, overlay string) gatedAgent {
	t.Helper()
	team, base := localTeamFixture(t)
	g := gatedAgent{tool: team.Agents, operator: asOperator(base), inRun: tools.WithRunID(base, "r_author")}
	g.older = g.must(t, g.operator, `{"op":"create","name":"x","promote":false,"overlay":%s}`, bareLocalAgent)
	g.hooked = g.must(t, g.operator, `{"op":"create","name":"x","promote":false,"overlay":%s}`, overlay)
	g.must(t, g.inRun, `{"op":"promote","def_id":%q}`, g.hooked)
	return g
}

func (g gatedAgent) call(t *testing.T, ctx context.Context, format string, args ...any) tools.Result {
	t.Helper()
	res, err := g.tool.Execute(ctx, json.RawMessage(fmt.Sprintf(format, args...)))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// must returns the def_id of the answer, "" when it has none.
func (g gatedAgent) must(t *testing.T, ctx context.Context, format string, args ...any) string {
	t.Helper()
	res := g.call(t, ctx, format, args...)
	if res.IsError {
		t.Fatalf("refused: %s", res.Text)
	}
	id, _ := decodeResult(t, res.Text)["def_id"].(string)
	return id
}

// stillGated fails unless what a run of x gets now has hooks.
func (g gatedAgent) stillGated(t *testing.T) {
	t.Helper()
	def, ok, err := lookup.AgentChecked(g.inRun, g.tool.Store, g.tool.Cfg, "", "x")
	if err != nil {
		t.Fatal(err)
	}
	if !ok || noHooks(def.Hooks, def.ToolHooks) {
		t.Errorf("a run of x is no longer gated (found: %v)", ok)
	}
}

// Whatever a run writes, an agent in service keeps the hooks it has: by a
// version made anew, by one forked from or put back to an earlier version, and
// by none being left in service.
func agentHooksInService(t *testing.T) {
	ops := map[string]func(g gatedAgent) string{
		"create": func(gatedAgent) string {
			return `{"op":"create","name":"x","overlay":` + bareLocalAgent + `}`
		},
		"fork from a version without hooks": func(g gatedAgent) string {
			return `{"op":"fork","name":"x","promote":true,"parent_def_id":"` + g.older + `","overlay":{"system_prompt":"y"}}`
		},
		"promote a version without hooks": func(g gatedAgent) string {
			return `{"op":"promote","def_id":"` + g.older + `"}`
		},
		"retire the version": func(g gatedAgent) string {
			return `{"op":"retire","def_id":"` + g.hooked + `","retired":true}`
		},
		"retire the name": func(gatedAgent) string { return `{"op":"retire","name":"x"}` },
	}
	for form, overlay := range map[string]string{"agent hooks": gatedLocalAgent, "tool hooks": toolGatedLocalAgent} {
		for what, op := range ops {
			t.Run(form+"/"+what, func(t *testing.T) {
				g := newGatedAgent(t, overlay)
				wantRefused(t, g.call(t, g.inRun, "%s", op(g)), what, agentHooksRule)
				g.stillGated(t)
				g.must(t, g.operator, "%s", op(g))
			})
		}
	}

	t.Run("retire, then create", func(t *testing.T) {
		g := newGatedAgent(t, gatedLocalAgent)
		g.call(t, g.inRun, `{"op":"retire","def_id":%q,"retired":true}`, g.hooked)
		g.call(t, g.inRun, `{"op":"create","name":"x","overlay":%s}`, bareLocalAgent)
		g.stillGated(t)
		// An operator who retires it frees the name, for a run too.
		g.must(t, g.operator, `{"op":"retire","name":"x"}`)
		g.must(t, g.inRun, `{"op":"create","name":"x","overlay":%s}`, bareLocalAgent)
	})

	// The pointer on a retired version is no version in service.
	t.Run("promote a retired version", func(t *testing.T) {
		g := newGatedAgent(t, gatedLocalAgent)
		twin := g.must(t, g.inRun, `{"op":"fork","name":"x","overlay":{"system_prompt":"y"}}`)
		g.must(t, g.inRun, `{"op":"retire","def_id":%q,"retired":true}`, twin)
		wantRefused(t, g.call(t, g.inRun, `{"op":"promote","def_id":%q}`, twin), "promote of a retired version", agentHooksRule)
		g.stillGated(t)
		g.must(t, g.inRun, `{"op":"retire","def_id":%q,"retired":false}`, twin)
		g.must(t, g.inRun, `{"op":"promote","def_id":%q}`, twin)
		g.stillGated(t)
	})

	// A registration of the name runs before the stored version, which is back
	// when the registration ends. A promote or a create is refused for the
	// registration already; a retire is not.
	t.Run("under a registration", func(t *testing.T) {
		g := newGatedAgent(t, gatedLocalAgent)
		if _, err := g.tool.Store.DynamicAgentPut(g.operator, store.DynamicAgent{Name: "x", Definition: []byte(`{"tier":"middle"}`)}, time.Time{}); err != nil {
			t.Fatal(err)
		}
		const retire = `{"op":"retire","def_id":%q,"retired":true}`
		wantRefused(t, g.call(t, g.inRun, retire, g.hooked), "retire under a registration", agentHooksRule)
		g.must(t, g.operator, retire, g.hooked)
	})

	t.Run("the store cannot say", func(t *testing.T) {
		g := newGatedAgent(t, gatedLocalAgent)
		g.tool.Store = failingAgentReads{Store: g.tool.Store}
		wantRefused(t, g.call(t, g.inRun, `{"op":"create","name":"x","overlay":%s}`, bareLocalAgent), "create", "try again")
	})

	t.Run("what a run may still do", func(t *testing.T) {
		g := newGatedAgent(t, gatedLocalAgent)
		g.must(t, g.inRun, `{"op":"fork","name":"x","promote":true,"overlay":{"system_prompt":"y"}}`)
		g.must(t, g.inRun, `{"op":"retire","def_id":%q,"retired":true}`, g.hooked)
		g.stillGated(t)
		plain := g.must(t, g.inRun, `{"op":"create","name":"plain","overlay":%s}`, bareLocalAgent)
		g.must(t, g.inRun, `{"op":"fork","name":"plain","promote":true,"overlay":{"system_prompt":"y"}}`)
		g.must(t, g.inRun, `{"op":"promote","def_id":%q}`, plain)
		g.must(t, g.inRun, `{"op":"retire","name":"plain"}`)
	})
}
