package config

import (
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/hooks"
)

// The load adds the default tools Skill and Context to an agent's own list.
func TestLoad_AddsTheDefaultTools(t *testing.T) {
	for _, c := range []struct {
		name, fields string
		want         []string
	}{
		{"both, after the agent's own", "tools: [Read]", []string{"Read", "Skill", "Context"}},
		// Calc is added when the tools are resolved, not here: the written list
		// is what a static agent is hashed and bootstrapped from.
		{"never Calc", "tools: [Read], skills: [-*]", []string{"Read", "Context"}},
		{"Context is there already", "tools: [Context, Read], skills: [-*]", []string{"Context", "Read"}},
		// The dispatcher matches case, so [context, Context] would confuse it.
		{"Context is there in another case", "tools: [Read, context], skills: [-*]", []string{"Read", "context"}},
		{"disable_context", "tools: [Read], skills: [-*], disable_context: true", []string{"Read"}},

		// RFC GY: a "-Name" entry removes a default tool, and stays as written.
		{"-Context", "tools: [Read, -Context], skills: [-*]", []string{"Read", "-Context"}},
		{"-Context in another case", "tools: [Read, -context], skills: [-*]", []string{"Read", "-context"}},
		{"-Context and disable_context", "tools: [Read, -Context], skills: [-*], disable_context: true", []string{"Read", "-Context"}},
		{"-Context alone grants nothing", "tools: [-Context], skills: [-*]", []string{"-Context"}},
		{"-Calc", "tools: [Read, -Calc], skills: [-*]", []string{"Read", "-Calc", "Context"}},

		// RFC BA: a skill's body is loaded on demand through the Skill tool, so
		// every agent that may use any skill gets it.
		{"Skill for an empty allowlist, which allows all", "tools: [-Context], skills: []", []string{"-Context", "Skill"}},
		{"Skill for an allowlist", "tools: [-Context], skills: [doc/*]", []string{"-Context", "Skill"}},
		{"Skill for a denylist", "tools: [-Context], skills: [-secret/*]", []string{"-Context", "Skill"}},
		{"no Skill when -** denies all", `tools: [-Context], skills: ["-**"]`, []string{"-Context"}},
		{"Skill is there already", "tools: [Skill, -Context]", []string{"Skill", "-Context"}},
		{"Skill is there in another case", "tools: [skill, -Context]", []string{"skill", "-Context"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := mustLoadYAML(t, yamlDefaults+"agents: { a: { model: claude-sonnet-4-6, "+c.fields+" } }\n").Agents["a"].Tools
			if !slices.Equal(got, c.want) {
				t.Errorf("tools = %v, want %v", got, c.want)
			}
		})
	}
}

func TestLoad_RefusesToRemoveAToolThatIsNotADefault(t *testing.T) {
	for entry, want := range map[string]string{
		"-Read":     "only a default tool",
		"-Skill":    "skills: [-*]",
		"-Context*": "only a default tool",
		"-":         "only a default tool",
	} {
		t.Run(entry, func(t *testing.T) {
			refuseYAML(t, yamlDefaults+"agents: { a: { model: claude-sonnet-4-6, tools: [Read, \""+entry+"\"] } }\n", want, "`"+entry+"`")
		})
	}
}

// Inline skills are a catalog the Skill tool loads from. The load bakes no
// body into the prompt of an agent that may use one.
func TestLoad_InlineSkillsStayOutOfThePrompt(t *testing.T) {
	cfg := mustLoadYAML(t, yamlDefaults+`agents:
  writer: { model: claude-sonnet-4-6, system_prompt: You write., tools: [Read], skills: [chunker] }
skills:
  chunker: { description: split prose, tools: [Read], body: CHUNK GUIDANCE }
`)
	if got := cfg.Skills["chunker"].Body; got != "CHUNK GUIDANCE" {
		t.Errorf("chunker's body = %q, want it in the catalog", got)
	}
	if got := cfg.Agents["writer"].SystemPrompt; got != "You write." {
		t.Errorf("SystemPrompt = %q, want the agent's own", got)
	}
	refuseYAML(t, "skills: { \"../escape\": { body: X } }\n", `skills: inline skill "../escape"`)
}

func TestSplitTools_SeparatesRemovalsFromGrants(t *testing.T) {
	grants, removed := SplitTools([]string{"*", "-Context", "mcp__x__*"})
	if !slices.Equal(grants, []string{"*", "mcp__x__*"}) || !slices.Equal(removed, []string{"Context"}) {
		t.Errorf("SplitTools = %v, %v", grants, removed)
	}
	if !ToolRemoved("Context", []string{"context"}) || ToolRemoved("Read", []string{"Context"}) {
		t.Error("ToolRemoved: want a case-insensitive name match")
	}
}

func TestWithRemovals_KeepsTheOthersRemovalOnce(t *testing.T) {
	if got := WithRemovals([]string{"Read"}, []string{"Read", "-Context"}); !slices.Equal(got, []string{"Read", "-Context"}) {
		t.Errorf("WithRemovals = %v", got)
	}
	if got := WithRemovals([]string{"Read", "-context"}, []string{"-Context"}); !slices.Equal(got, []string{"Read", "-context"}) {
		t.Errorf("WithRemovals duplicated a removal: %v", got)
	}
	in := []string{"Read"}
	if got := WithRemovals(in, []string{"Read", "Write"}); &got[0] != &in[0] {
		t.Error("WithRemovals copied a list it did not change")
	}
}

func TestEffectiveTools_AddsCalcUnlessRemovedOrGranted(t *testing.T) {
	for _, tc := range []struct {
		in, want []string
	}{
		{nil, []string{"Calc"}},
		{[]string{"Read", "Context"}, []string{"Read", "Context", "Calc"}},
		{[]string{"Read", "-Calc"}, []string{"Read", "-Calc"}},
		{[]string{"Read", "-calc"}, []string{"Read", "-calc"}},
		{[]string{"*", "-Calc"}, []string{"*", "-Calc"}},
		{[]string{"*"}, []string{"*"}},
		{[]string{"Calc", "Read"}, []string{"Calc", "Read"}},
		{[]string{"Ca*"}, []string{"Ca*"}},
	} {
		if got := EffectiveTools(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("EffectiveTools(%v) = %v; want %v", tc.in, got, tc.want)
		}
	}
	in := make([]string, 1, 4)
	in[0] = "Read"
	got := EffectiveTools(in)
	got[0] = "Changed"
	if in[0] != "Read" {
		t.Error("EffectiveTools wrote through the caller's backing array")
	}
	unchanged := []string{"Read", "-Calc"}
	if got := EffectiveTools(unchanged); &got[0] != &unchanged[0] {
		t.Error("EffectiveTools copied a list it did not change")
	}
}

// A tool hook on Calc names a tool the agent has, though its list does not.
func TestValidateAgentHooks_CalcHookAcceptedWithoutListingIt(t *testing.T) {
	hook := hooks.ToolHooks{"Calc": {hooks.PhasePre: {{Ref: "calc-audit"}}}}
	if err := ValidateAgentHooks(AgentDef{Tools: []string{"Read"}, ToolHooks: hook}); err != nil {
		t.Errorf("a Calc hook was refused on an agent that holds Calc by default: %v", err)
	}
	if err := ValidateAgentHooks(AgentDef{Tools: []string{"Read", "-Calc"}, ToolHooks: hook}); err == nil {
		t.Error("a Calc hook was accepted on an agent that removes Calc")
	}
}
