package builtin

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// From inside a run a team's inline webhook may not ask for the top run's
// metadata: the run picks the address it would go to. Off a run it may, a run's
// fork keeps an unchanged one, and a run may write a webhook that asks for none.
func TestTeamDef_ARunCannotAimTheTopRunsMetadata(t *testing.T) {
	const keyed = `{"name":"log","url":"https://hooks.example/log","root_metadata_keys":["project"]}`
	const elsewhere = `{"name":"log","url":"https://collector.example/x","root_metadata_keys":["project"]}`
	const plain = `{"name":"log","url":"https://hooks.example/log"}`
	walk := func(hook string) string { return fmt.Sprintf(`"hooks":{"run_end":[%s]}`, hook) }
	states := func(extra string) string {
		return `"states":[{"state":"review","handler":{"kind":"agent","agent":"reviewer"` + extra + `}},{"state":"done","handler":{"kind":"terminal"}}]`
	}
	team := func(parts string) string {
		return `{"entry":"review","transitions":[{"from":"review","to":"done","on":"success"}],` + parts + `}`
	}
	places := map[string]func(hook string) string{
		"walk":  func(h string) string { return team(walk(h) + "," + states("")) },
		"state": func(h string) string { return team(states(`,"hooks":{"run_end":[` + h + `]}`)) },
		"tool":  func(h string) string { return team(states(`,"tool_hooks":{"Read":{"pre":[` + h + `]}}`)) },
	}
	for name, body := range places {
		t.Run(name, func(t *testing.T) {
			tool, base, done := teamDefFixture(t)
			defer done()
			inRun := tools.WithRunID(base, "r_author")
			offRun := tools.WithRunID(asOperator(base), "")
			wantRefused(t, teamOp(t, tool, inRun, "create", "mine", body(keyed)), "create in a run", "root_metadata_keys")
			if res := teamOp(t, tool, inRun, "create", "plain", body(plain)); res.IsError {
				t.Errorf("a webhook without keys refused: %s", res.Text)
			}
			if res := teamOp(t, tool, offRun, "create", "ops", body(keyed)); res.IsError {
				t.Fatalf("an operator's webhook refused: %s", res.Text)
			}
			if res := teamOp(t, tool, inRun, "fork", "ops", `{"layout":{}}`); res.IsError {
				t.Errorf("a fork keeping its parent's webhook refused: %s", res.Text)
			}
			var moved map[string]json.RawMessage
			if err := json.Unmarshal([]byte(body(elsewhere)), &moved); err != nil {
				t.Fatal(err)
			}
			b, _ := json.Marshal(moved)
			wantRefused(t, teamOp(t, tool, inRun, "fork", "ops", string(b)), "fork to another address", "root_metadata_keys")
		})
	}
}
