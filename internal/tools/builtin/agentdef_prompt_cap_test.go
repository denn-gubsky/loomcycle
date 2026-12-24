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
		"a fork that leaves the prompt alone": {calls: []string{
			`{"op":"create","name":"long","overlay":{"system_prompt":` + prompt("a", 100_000) + `},"promote":true}`,
			`{"op":"fork","name":"long","overlay":{"max_tokens":1000}}`}},
		// A tool entry with hooks makes the decoder write the overlay again
		// with its keys sorted, so which of the two keys wins changes.
		"a base under two spellings": {refuse: true, calls: []string{
			`{"op":"create","name":"long","overlay":{"system_prompt":"p","tools":[{"name":"Read","hooks":{}}],"system_prompt_base":` + prompt("b", 200_000) + `,"SYSTEM_PROMPT_BASE":""}}`}},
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

// A fork that rewrites the prompt keeps no copy of its parent's, so what `get`
// returns can be created again elsewhere.
func TestAgentDefTool_AForksPromptBaseFollowsItsPrompt(t *testing.T) {
	tool, ctx, cleanup := codeAgentFixture(t)
	defer cleanup()
	ctx = operatorPlane(ctx)
	do := func(call string) map[string]json.RawMessage {
		t.Helper()
		res, _ := tool.Execute(ctx, json.RawMessage(call))
		if res.IsError {
			t.Fatalf("refused: %s", res.Text[:min(len(res.Text), 300)])
		}
		var out map[string]json.RawMessage
		if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	do(`{"op":"create","name":"long","overlay":{"system_prompt":` + mustJSON(strings.Repeat("a", 100_000)) + `},"promote":true}`)
	next := strings.Repeat("b", 110_000)
	fork := do(`{"op":"fork","name":"long","overlay":{"system_prompt":` + mustJSON(next) + `}}`)
	got := do(`{"op":"get","def_id":` + string(fork["def_id"]) + `}`)
	var def struct {
		Base string `json:"system_prompt_base"`
	}
	if err := json.Unmarshal(got["definition"], &def); err != nil {
		t.Fatal(err)
	}
	if def.Base != next {
		t.Fatalf("the fork's base is %d bytes starting %.5q, want its own prompt", len(def.Base), def.Base)
	}
	do(`{"op":"create","name":"copy","overlay":` + string(got["definition"]) + `}`)
}
