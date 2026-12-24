package builtin

import (
	"encoding/json"
	"strings"
	"testing"
)

// The cap is on what the author sends. The snapshot of the prompt the runtime
// keeps beside it is not charged to them.
func TestAgentDefTool_APromptCountsOnceTowardTheDefinitionCap(t *testing.T) {
	prompt := func(c string, n int) string { return mustJSON(strings.Repeat(c, n)) }
	for name, c := range map[string]struct {
		calls  []string // the last one is judged, the others must pass
		refuse bool
	}{
		"a create": {calls: []string{
			`{"op":"create","name":"long","overlay":{"system_prompt":` + prompt("a", 100_000) + `}}`}},
		"a create over the cap": {refuse: true, calls: []string{
			`{"op":"create","name":"long","overlay":{"system_prompt":` + prompt("a", 129<<10) + `}}`}},
		"a base that is the prompt": {calls: []string{
			`{"op":"create","name":"long","overlay":{"system_prompt":` + prompt("a", 100_000) + `,"system_prompt_base":` + prompt("a", 100_000) + `}}`}},
		"a base of its own": {refuse: true, calls: []string{
			`{"op":"create","name":"long","overlay":{"system_prompt":` + prompt("a", 100_000) + `,"system_prompt_base":` + prompt("b", 100_000) + `}}`}},
		"a fork that rewrites the prompt": {calls: []string{
			`{"op":"create","name":"long","overlay":{"system_prompt":` + prompt("a", 100_000) + `},"promote":true}`,
			`{"op":"fork","name":"long","overlay":{"system_prompt":` + prompt("b", 110_000) + `}}`}},
		"a fork over the cap": {refuse: true, calls: []string{
			`{"op":"create","name":"long","overlay":{"system_prompt":` + prompt("a", 100_000) + `},"promote":true}`,
			`{"op":"fork","name":"long","overlay":{"system_prompt":` + prompt("b", 129<<10) + `}}`}},
		"a fork with a base of its own": {refuse: true, calls: []string{
			`{"op":"create","name":"long","overlay":{"system_prompt":` + prompt("a", 100_000) + `},"promote":true}`,
			`{"op":"fork","name":"long","overlay":{"system_prompt_base":` + prompt("b", 100_000) + `}}`}},
	} {
		t.Run(name, func(t *testing.T) {
			tool, ctx, cleanup := codeAgentFixture(t)
			defer cleanup()
			ctx = operatorPlane(ctx)
			for i, call := range c.calls {
				res, _ := tool.Execute(ctx, json.RawMessage(call))
				text := res.Text[:min(len(res.Text), 300)]
				switch last := i == len(c.calls)-1; {
				case !last || !c.refuse:
					if res.IsError {
						t.Fatalf("call %d refused: %s", i, text)
					}
				case !res.IsError || !strings.Contains(text, "exceeds max 131072"):
					t.Fatalf("want a refusal by the definition cap, got: %s", text)
				}
			}
		})
	}
}
