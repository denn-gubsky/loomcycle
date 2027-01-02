package config

import (
	"reflect"
	"testing"
)

// A {{memory:<variant>}} placeholder naming a variant outside the closed set
// fails load (RFC BL P1): a typo caught early, not a silent empty render at run
// time. So does a core block whose scope is unknown, or whose label is not one
// segment: it becomes the Memory key core/<label>.
func TestCoreBlocks_RefusesWhatCannotRenderOrBeKeyed(t *testing.T) {
	refuseEach(t, yamlDefaults+"agents:\n  bad:\n    model: claude-sonnet-4-6\n    tools: [Memory]\n    memory_scopes: [agent, user]\n", []refusal{
		{"unknown variant", "    system_prompt: \"You are helpful. {{memory:core_block}} done.\"\n", says{`agent "bad"`, "core_block"}},
		{"unknown scope", "    core_blocks: [{ label: notes, scope: session }]\n", says{`agent "bad": core_blocks[0]: scope "session" invalid`}},
		{"label of two segments", "    core_blocks: [{ label: a/b, scope: user }]\n", says{`core_blocks[0]: label "a/b" must be a single segment`}},
	})
}

// A recognised variant, an escaped placeholder and every core-block field load,
// and reach the AgentDef as written.
func TestCoreBlocks_LoadsAsWritten(t *testing.T) {
	def := mustLoadYAML(t, yamlDefaults+`agents:
  ok:
    model: claude-sonnet-4-6
    tools: [Memory]
    memory_scopes: [agent, user]
    system_prompt: "Helpful. {{memory:core_blocks}} and {{ memory : user_info }} and \\{{memory:literal}}"
    inherit_core_blocks: true
    memory_inject_max_tokens: 512
    memory_protocol: true
    memory_consolidation: true
    core_blocks:
      - { label: human, scope: user, read_only: true }
      - { label: notes, scope: agent, limit_bytes: 2048 }
`).Agents["ok"]
	want := []CoreBlock{{Label: "human", Scope: "user", ReadOnly: true}, {Label: "notes", Scope: "agent", LimitBytes: 2048}}
	if !reflect.DeepEqual(def.CoreBlocks, want) {
		t.Errorf("core_blocks = %+v, want %+v", def.CoreBlocks, want)
	}
	if !def.InheritCoreBlocks || def.MemoryInjectMaxTokens != 512 || !def.MemoryProtocol || !def.MemoryConsolidation {
		t.Errorf("the memory fields did not load as written: %+v", def)
	}
}

// The consolidation grant (RFC BL P2) OR-s in: an override enables it, and one
// that leaves it unset never disables a base grant, as memory_protocol does.
func TestMergeAgentDef_MemoryConsolidationOrsIn(t *testing.T) {
	on := AgentDef{MemoryConsolidation: true}
	if !mergeAgentDef(AgentDef{}, on).MemoryConsolidation || !mergeAgentDef(on, AgentDef{}).MemoryConsolidation {
		t.Error("memory_consolidation set on either side did not reach the merged def")
	}
}
