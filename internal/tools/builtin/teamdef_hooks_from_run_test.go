package builtin

import (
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
