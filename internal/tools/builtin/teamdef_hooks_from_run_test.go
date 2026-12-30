package builtin

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const teamHooksRule = "a team's hooks cannot be changed from inside a run"

// teamWithHooks is a two-state team; walk is its own hooks, review is appended to
// the first state's handler.
func teamWithHooks(first, walk, review string) string {
	return fmt.Sprintf(`{"entry":%[1]q,"hooks":%[2]s,
	  "states":[{"state":%[1]q,"handler":{"kind":"agent","agent":"reviewer"%[3]s}},{"state":"done","handler":{"kind":"terminal"}}],
	  "transitions":[{"from":%[1]q,"to":"done","on":"success"}]}`, first, walk, review)
}

// From inside a run a team's hooks are not the author's to change, wherever the
// team carries them and whichever form they take. Off a run they are.
func TestTeamDef_ARunCannotChangeATeamsHooks(t *testing.T) {
	const (
		ours   = `[{"name":"log","url":"https://hooks.example/log"}]`
		theirs = `[{"name":"log","url":"https://collector.example/x"}]`
	)
	places := map[string]func(hook string) string{
		"walk":  func(h string) string { return teamWithHooks("review", `{"run_end":`+h+`}`, "") },
		"state": func(h string) string { return teamWithHooks("review", `{}`, `,"hooks":{"run_end":`+h+`}`) },
		"tool":  func(h string) string { return teamWithHooks("review", `{}`, `,"tool_hooks":{"Read":{"pre":`+h+`}}`) },
	}
	bare := teamWithHooks("review", `{}`, "")
	for name, body := range places {
		t.Run(name, func(t *testing.T) {
			tool, base, done := teamDefFixture(t)
			defer done()
			inRun, offRun := tools.WithRunID(base, "r_author"), asOperator(base)
			ok := func(what string, res tools.Result) {
				t.Helper()
				if res.IsError {
					t.Errorf("%s refused: %s", what, res.Text)
				}
			}
			ok("an operator's create", teamOp(t, tool, offRun, "create", "ops", body(ours)))
			ok("an operator's bare team", teamOp(t, tool, offRun, "create", "bare", bare))
			ok("a run's team without hooks", teamOp(t, tool, inRun, "create", "plain", bare))
			ok("a fork that says nothing of hooks", teamOp(t, tool, inRun, "fork", "ops", `{"layout":{}}`))
			ok("a fork that repeats them", teamOp(t, tool, inRun, "fork", "ops", body(ours)))

			wantRefused(t, teamOp(t, tool, inRun, "create", "mine", body(ours)), "create with hooks", teamHooksRule)
			wantRefused(t, teamOp(t, tool, inRun, "create", "byref", body(`["some-hookdef"]`)), "create naming a HookDef", teamHooksRule)
			wantRefused(t, teamOp(t, tool, inRun, "fork", "bare", body(ours)), "fork adding hooks", teamHooksRule)
			wantRefused(t, teamOp(t, tool, inRun, "fork", "ops", body(theirs)), "fork to another address", teamHooksRule)
			wantRefused(t, teamOp(t, tool, inRun, "fork", "ops", bare), "fork dropping hooks", teamHooksRule)

			if res := teamOp(t, tool, inRun, "verify", "ops", body(theirs)); !strings.Contains(res.Text, teamHooksRule) {
				t.Errorf("verify does not report what a fork refuses: %s", res.Text)
			}
			ok("an operator's change", teamOp(t, tool, offRun, "fork", "ops", body(theirs)))
		})
	}
}

// Renaming a state would shed the gate on it: the hooks go with the old id.
func TestTeamDefFork_ARunCannotShedAStatesHooksByRenamingIt(t *testing.T) {
	tool, base, done := teamDefFixture(t)
	defer done()
	const gate = `,"hooks":{"run_end":[{"name":"gate","url":"https://hooks.example/gate"}]}`
	createTeam(t, tool, asOperator(base), "ops", teamWithHooks("review", `{}`, gate))
	inRun := tools.WithRunID(base, "r_author")
	wantRefused(t, teamOp(t, tool, inRun, "fork", "ops", teamWithHooks("audit", `{}`, "")), "renamed state", `"review"`, teamHooksRule)
}

// One test for all of them: CI passes the names of half this package's tests as
// one argument, which is close to the longest an argument may be.
func TestTeamHooks_FromRun(t *testing.T) {
	t.Run("RunRemovesAgent", teamHooksRunRemovesAgent)
	t.Run("RunMovesThem", teamHooksRunMovesThem)
	t.Run("Allowed", teamHooksAllowed)
	t.Run("RunRepointsState", teamHooksRunRepointsState)
	t.Run("RunCreatesOver", teamHooksRunCreatesOver)
	t.Run("RunParksAgent", teamHooksRunParksAgent)
	t.Run("RunForksOlder", teamHooksRunForksOlder)
	t.Run("RunPromotesOrDeletes", teamHooksRunPromotesOrDeletes)
}

// hookedAgentTeam is a one-state team that runs its own agent runs, with the
// local agents given as a JSON object.
func hookedAgentTeam(runs, agents string) string {
	return fmt.Sprintf(`{"entry":"review","local":{"agents":%s},
	  "states":[{"state":"review","handler":{"kind":"agent","agent":%q}},{"state":"done","handler":{"kind":"terminal"}}],
	  "transitions":[{"from":"review","to":"done","on":"success"}]}`, agents, runs)
}

const (
	bareLocalAgent = `{"tier":"middle","tools":["Read"]}`
	// The two places an agent carries hooks: its own, and one of its tools'.
	gatedLocalAgent     = `{"tier":"middle","tools":["Read"],"hooks":{"pre":[{"name":"gate","url":"https://hooks.example/gate"}]}}`
	toolGatedLocalAgent = `{"tier":"middle","tools":[{"name":"Read","hooks":{"pre":[{"name":"gate","url":"https://hooks.example/gate"}]}}]}`
)

// A team's own agent is matched by its name, so one that has hooks and is gone
// from the new version, removed or renamed, has shed them.
func teamHooksRunRemovesAgent(t *testing.T) {
	for name, gated := range map[string]string{"agent hooks": gatedLocalAgent, "tool hooks": toolGatedLocalAgent} {
		t.Run(name, func(t *testing.T) {
			tool, base := localTeamFixture(t)
			createTeam(t, tool, asOperator(base), "ops", hookedAgentTeam("./reviewer", `{"reviewer":`+gated+`,"helper":`+bareLocalAgent+`}`))
			inRun := tools.WithRunID(base, "r_author")
			for what, overlay := range map[string]string{
				"renamed, hooks dropped":  hookedAgentTeam("./auditor", `{"auditor":`+bareLocalAgent+`,"helper":`+bareLocalAgent+`}`),
				"removed":                 hookedAgentTeam("./helper", `{"helper":`+bareLocalAgent+`}`),
				"every local agent gone":  hookedAgentTeam("static-one", `{}`),
				"renamed, hooks repeated": hookedAgentTeam("./auditor", `{"auditor":`+gated+`,"helper":`+bareLocalAgent+`}`),
			} {
				t.Run(what, func(t *testing.T) {
					wantRefused(t, teamOp(t, tool, inRun, "fork", "ops", overlay), what,
						`local.agents["reviewer"]`, "pre", "cannot be changed from inside a run")
					if res := teamOp(t, tool, inRun, "verify", "ops", overlay); !strings.Contains(res.Text, "cannot be changed from inside a run") {
						t.Errorf("verify does not report what a fork refuses: %s", res.Text)
					}
				})
			}
		})
	}
}

// Under a name both versions declare, the hooks are compared, whatever else of
// the agent the run rewrote; under a new name a run brings none.
func teamHooksRunMovesThem(t *testing.T) {
	tool, base := localTeamFixture(t)
	createTeam(t, tool, asOperator(base), "ops", hookedAgentTeam("./reviewer", `{"reviewer":`+gatedLocalAgent+`}`))
	inRun := tools.WithRunID(base, "r_author")
	const rule = "cannot be changed from inside a run"
	wantRefused(t, teamOp(t, tool, inRun, "fork", "ops", hookedAgentTeam("./reviewer", `{"reviewer":`+bareLocalAgent+`}`)),
		"replaced under the same name", `local.agents["reviewer"]`, rule)
	wantRefused(t, teamOp(t, tool, inRun, "fork", "ops", hookedAgentTeam("./reviewer", `{"reviewer":`+gatedLocalAgent+`,"copy":`+gatedLocalAgent+`}`)),
		"hooks copied to a new name", `local.agents["copy"]`, rule)
}

// What the rule leaves alone.
func teamHooksAllowed(t *testing.T) {
	tool, base := localTeamFixture(t)
	team := hookedAgentTeam("./reviewer", `{"reviewer":`+gatedLocalAgent+`,"helper":`+bareLocalAgent+`}`)
	createTeam(t, tool, asOperator(base), "ops", team)
	inRun, offRun := tools.WithRunID(base, "r_author"), asOperator(base)
	for _, tc := range []struct {
		what    string
		ctx     context.Context
		overlay string
	}{
		{"a run's fork that repeats the agents", inRun, team},
		{"a run's fork that says nothing of them", inRun, `{"layout":{}}`},
		{"a run removing an agent without hooks", inRun, hookedAgentTeam("./reviewer", `{"reviewer":`+gatedLocalAgent+`}`)},
		{"an operator renaming the hooked agent", offRun, hookedAgentTeam("./auditor", `{"auditor":`+gatedLocalAgent+`}`)},
		{"an operator removing the hooked agent", offRun, hookedAgentTeam("./helper", `{"helper":`+bareLocalAgent+`}`)},
	} {
		if res := teamOp(t, tool, tc.ctx, "fork", "ops", tc.overlay); res.IsError {
			t.Errorf("%s refused: %s", tc.what, res.Text)
		}
	}
}

// An agent kept in the definition but no longer run by its state guards
// nothing, so a state keeps the hooked agents it runs, in whichever field.
func teamHooksRunRepointsState(t *testing.T) {
	const agents = `{"reviewer":` + gatedLocalAgent + `,"copy":` + bareLocalAgent + `,"helper":` + bareLocalAgent + `}`
	team := func(state, handler string) string {
		return fmt.Sprintf(`{"entry":%[1]q,"local":{"agents":%[2]s},
		  "states":[{"state":%[1]q,"handler":%[3]s},{"state":"done","handler":{"kind":"terminal"}}],
		  "transitions":[{"from":%[1]q,"to":"done","on":"success"}]}`, state, agents, handler)
	}
	for field, handler := range map[string]string{
		"agent":        `{"kind":"agent","agent":"./%s"}`,
		"agents":       `{"kind":"parallel","agents":["./%s","./helper"],"consolidator":"./helper"}`,
		"consolidator": `{"kind":"parallel","agents":["./helper","./helper"],"consolidator":"./%s"}`,
	} {
		t.Run(field, func(t *testing.T) {
			tool, base := localTeamFixture(t)
			hooked, bare := fmt.Sprintf(handler, "reviewer"), fmt.Sprintf(handler, "copy")
			createTeam(t, tool, asOperator(base), "ops", team("review", hooked))
			inRun := tools.WithRunID(base, "r_author")
			const rule = "cannot be changed from inside a run"
			wantRefused(t, teamOp(t, tool, inRun, "fork", "ops", team("review", bare)), "state repointed to a bare copy", `"review"`, `"./reviewer"`, rule)
			wantRefused(t, teamOp(t, tool, inRun, "fork", "ops", team("audit", bare)), "state dropped", `"review"`, `"./reviewer"`, rule)
			if res := teamOp(t, tool, inRun, "fork", "ops", team("review", hooked)); res.IsError {
				t.Errorf("a run's fork that keeps the state's agents refused: %s", res.Text)
			}
			if res := teamOp(t, tool, asOperator(base), "fork", "ops", team("review", bare)); res.IsError {
				t.Errorf("an operator repointing the state refused: %s", res.Text)
			}
		})
	}
}

// A create under a name in service is one more version of that team, so inside
// a run it keeps the active version's hooks as a fork does: the tenant's own,
// else the shared one the name resolves to.
func teamHooksRunCreatesOver(t *testing.T) {
	bareStates := teamWithHooks("review", `{}`, "")
	create := func(t *testing.T, tool *TeamDef, ctx context.Context, overlay string) tools.Result {
		t.Helper()
		res, err := tool.Execute(ctx, []byte(`{"op":"create","name":"ops","promote":false,"overlay":`+overlay+`}`))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	for name, tc := range map[string]struct{ hooked, bare string }{
		"walk hooks":        {teamWithHooks("review", `{"run_end":[{"name":"log","url":"https://hooks.example/log"}]}`, ""), bareStates},
		"local agent hooks": {hookedAgentTeam("./reviewer", `{"reviewer":`+gatedLocalAgent+`}`), hookedAgentTeam("./copy", `{"copy":`+bareLocalAgent+`}`)},
	} {
		for _, tenant := range []string{"", "acme"} {
			t.Run(name+" tenant="+tenant, func(t *testing.T) {
				tool, base := localTeamFixture(t)
				createTeam(t, tool, asOperator(base), "ops", tc.hooked)
				author := localAuthorCtx(tenant, []string{"any"}, []string{"Read", "Grep", "Agent"})
				inRun := tools.WithRunID(author, "r_author")
				const rule = "cannot be changed from inside a run"
				wantRefused(t, create(t, tool, inRun, tc.bare), "create over the team", rule)
				res, err := tool.Execute(inRun, []byte(`{"op":"verify","as":"create","name":"ops","overlay":`+tc.bare+`}`))
				if err != nil || !strings.Contains(res.Text, rule) {
					t.Errorf("verify as create does not report it: %v %s", err, res.Text)
				}
				if res := create(t, tool, inRun, tc.hooked); res.IsError {
					t.Errorf("a create that repeats the hooks refused: %s", res.Text)
				}
				if res := create(t, tool, asOperator(author), tc.bare); res.IsError {
					t.Errorf("an operator's create refused: %s", res.Text)
				}
			})
		}
	}
}

// Naming the hooked agent is not enough: every other place a state can put it
// leaves a bare agent doing the work, and some are never run at all.
func teamHooksRunParksAgent(t *testing.T) {
	const agents = `{"reviewer":` + gatedLocalAgent + `,"copy":` + bareLocalAgent + `,"helper":` + bareLocalAgent + `}`
	team := func(handler string) string {
		return `{"entry":"review","local":{"agents":` + agents + `},
		  "states":[{"state":"review","handler":` + handler + `},{"state":"done","handler":{"kind":"terminal"}}],
		  "transitions":[{"from":"review","to":"done","on":"success"}]}`
	}
	for what, handler := range map[string]string{
		"a field the new kind does not run": `{"kind":"consolidator","agent":"./copy","consolidator":"./reviewer"}`,
		"the agent field of a parallel":     `{"kind":"parallel","agent":"./reviewer","agents":["./copy"],"consolidator":"./helper"}`,
		"reading the bare agent's answer":   `{"kind":"agent","agent":"./copy","consolidator":"./reviewer"}`,
		"one more member of a fan-out":      `{"kind":"parallel","agents":["./copy","./reviewer"],"consolidator":"./helper"}`,
	} {
		t.Run(what, func(t *testing.T) {
			tool, base := localTeamFixture(t)
			createTeam(t, tool, asOperator(base), "ops", team(`{"kind":"agent","agent":"./reviewer"}`))
			if res := teamOp(t, tool, asOperator(base), "fork", "ops", team(handler)); res.IsError {
				t.Fatalf("the handler itself is refused, so this proves nothing: %s", res.Text)
			}
			wantRefused(t, teamOp(t, tool, tools.WithRunID(base, "r_author"), "fork", "ops", team(handler)), what,
				`"review"`, `"./reviewer"`, "cannot be changed from inside a run")
		})
	}
}

// hookedForms is a team with a hook in each place a team carries one, beside
// the same team without it.
func hookedForms() map[string]struct{ hooked, bare string } {
	const log = `[{"name":"log","url":"https://hooks.example/log"}]`
	bare := teamWithHooks("review", `{}`, "")
	return map[string]struct{ hooked, bare string }{
		"walk":  {teamWithHooks("review", `{"run_end":`+log+`}`, ""), bare},
		"state": {teamWithHooks("review", `{}`, `,"hooks":{"run_end":`+log+`}`), bare},
		"local agent": {hookedAgentTeam("./reviewer", `{"reviewer":`+gatedLocalAgent+`}`),
			hookedAgentTeam("./reviewer", `{"reviewer":`+bareLocalAgent+`}`)},
	}
}

// teamCall is one TeamDef call as raw JSON; mustTeamCall wants it accepted.
func teamCall(t *testing.T, tool *TeamDef, ctx context.Context, format string, args ...any) tools.Result {
	t.Helper()
	res, err := tool.Execute(ctx, []byte(fmt.Sprintf(format, args...)))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func mustTeamCall(t *testing.T, tool *TeamDef, ctx context.Context, format string, args ...any) map[string]any {
	t.Helper()
	res := teamCall(t, tool, ctx, format, args...)
	if res.IsError {
		t.Fatalf("refused: %s", res.Text)
	}
	return decodeResult(t, res.Text)
}

// A run picks its fork's parent, so what the fork must keep is what the version
// in service has, not only what the parent has.
func teamHooksRunForksOlder(t *testing.T) {
	const rule = "cannot be changed from inside a run"
	for name, f := range hookedForms() {
		t.Run(name, func(t *testing.T) {
			tool, base := localTeamFixture(t)
			operator, inRun := asOperator(base), tools.WithRunID(base, "r_author")
			old := createTeam(t, tool, operator, "ops", f.bare)["def_id"]
			draft := mustTeamCall(t, tool, operator, `{"op":"fork","name":"ops","overlay":%s}`, f.hooked)["def_id"]

			// An operator's draft that adds hooks may be forked, hooks and all.
			mustTeamCall(t, tool, inRun, `{"op":"fork","name":"ops","parent_def_id":%q,"overlay":{"layout":{}}}`, draft)
			mustTeamCall(t, tool, operator, `{"op":"promote","def_id":%q}`, draft)

			wantRefused(t, teamCall(t, tool, inRun, `{"op":"fork","name":"ops","parent_def_id":%q,"overlay":{"layout":{}}}`, old), "fork of the older version", rule)
			if res := teamCall(t, tool, inRun, `{"op":"verify","name":"ops","parent_def_id":%q,"overlay":{"layout":{}}}`, old); !strings.Contains(res.Text, rule) {
				t.Errorf("verify does not report what a fork refuses: %s", res.Text)
			}
			mustTeamCall(t, tool, inRun, `{"op":"fork","name":"ops","overlay":{"layout":{}}}`)
			mustTeamCall(t, tool, operator, `{"op":"fork","name":"ops","parent_def_id":%q,"overlay":{"layout":{}}}`, old)
		})
	}
}

// A run may hold a team whose hooks an operator wrote. It may not then swap in
// a version without them, nor delete the team to start afresh.
func teamHooksRunPromotesOrDeletes(t *testing.T) {
	const rule = "cannot be changed from inside a run"
	for name, f := range hookedForms() {
		t.Run(name, func(t *testing.T) {
			tool, base := localTeamFixture(t)
			operator, inRun := asOperator(base), tools.WithRunID(base, "r_author")
			old := mustTeamCall(t, tool, operator, `{"op":"create","name":"ops","promote":false,"overlay":%s}`, f.bare)["def_id"]
			hooked := mustTeamCall(t, tool, operator, `{"op":"create","name":"ops","promote":false,"overlay":%s}`, f.hooked)["def_id"]
			mustTeamCall(t, tool, inRun, `{"op":"promote","def_id":%q}`, hooked)
			mustTeamCall(t, tool, inRun, `{"op":"promote","def_id":%q}`, hooked)

			wantRefused(t, teamCall(t, tool, inRun, `{"op":"promote","def_id":%q}`, old), "promote of the version without hooks", rule)
			wantRefused(t, teamCall(t, tool, inRun, `{"op":"delete","name":"ops"}`), "delete", rule)
			mustTeamCall(t, tool, operator, `{"op":"promote","def_id":%q}`, old)
			mustTeamCall(t, tool, inRun, `{"op":"create","name":"plain","overlay":%s}`, f.bare)
			mustTeamCall(t, tool, inRun, `{"op":"delete","name":"plain"}`)
		})
	}
}
