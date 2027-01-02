package builtin

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A definition is stored as it was sent, or not at all. Go's decoder drops a
// key no field takes, matches one by ignoring its case and lets the last of
// two win, so a misspelt setting was stored as a definition without it, and
// nothing said so. Each kind has a row with a misspelt key inside an object
// (SkillDef holds none: a repeated key) and a key in the wrong case.
func TestDefOverlay_IsReadAsWrittenOrRefused(t *testing.T) {
	const nested, wrongCase = "nested key", "wrong case"
	rows := map[string][]badOverlay{
		"AgentDef": {
			{nested, `{"system_prompt":"p","sampling":{"temprature":0}}`, `sampling: unknown key "temprature" — did you mean "temperature"`},
			{wrongCase, `{"system_prompt":"p","Max_Tokens":5}`, `Write "max_tokens"`},
			// These two blocks have decoders of their own.
			{"wrong case in workspace", `{"system_prompt":"p","workspace":{"Ops":["open"]}}`, `Write "ops"`},
			{"hook entry", `{"system_prompt":"p","hooks":{"pre":[{"name":"n","URL":"https://h.example/x"}]}}`, `Write "url"`},
		},
		"SkillDef": {
			{"repeated key", `{"body":"b","tools":["Read"],"tools":["Write"]}`, `"tools" is written twice`},
			{wrongCase, `{"Body":"b"}`, `Write "body"`},
		},
		"TeamDef": {
			{nested, strings.Replace(validTeamGraph, `"kind": "agent"`, `"kind": "agent", "hoks": {}`, 1), `unknown key "hoks"`},
			{wrongCase, strings.Replace(validTeamGraph, `"entry"`, `"Entry"`, 1), `Write "entry"`},
		},
		"ScheduleDef": {
			{nested, `{"agent":"worker","schedule":"0 9 * * 1","on_complete":[{"kind":"memory.set","chanel":"x"}]}`, `on_complete[0]: unknown key "chanel"`},
			{wrongCase, `{"agent":"worker","Schedule":"0 9 * * 1"}`, `Write "schedule"`},
			{"a version's description", `{"agent":"worker","schedule":"0 9 * * 1","description":"d"}`, `beside the overlay`},
		},
		"WebhookDef": {
			{nested, `{"delivery":"spawn","agent":"a","auth":{"signing_secret_env":"LOOMCYCLE_S","token":"x"}}`, `auth: unknown key "token"`},
			{wrongCase, `{"delivery":"spawn","Agent":"a","auth":{"signing_secret_env":"LOOMCYCLE_S"}}`, `Write "agent"`},
			{"repeated key", `{"delivery":"spawn","agent":"a","agent":"b","auth":{"signing_secret_env":"LOOMCYCLE_S"}}`, `"agent" is written twice`},
		},
		"MCPServerDef": {
			{nested, `{"transport":"http","url":"https://n8n.example.com/mcp","discovered_tools":[{"nam":"x"}]}`, `discovered_tools[0]: unknown key "nam"`},
			{wrongCase, `{"transport":"http","URL":"https://n8n.example.com/mcp"}`, `Write "url"`},
		},
		"DocumentSourceDef": {
			{nested, `{"config":{"base_url":"https://a.example.com","api_key":"LOOMCYCLE_K"}}`, `config: unknown key "api_key"`},
			{wrongCase, `{"Config":{"base_url":"https://a.example.com"}}`, `Write "config"`},
		},
		"MemoryBackendDef": {
			{nested, `{"kind":"inprocess","tenancy_strategy":{"knd":"x"}}`, `tenancy_strategy: unknown key "knd"`},
			{wrongCase, `{"Kind":"inprocess"}`, `Write "kind"`},
		},
		"A2AAgentDef": {
			{nested, `{"agent_card_url":"https://peer.example/card.json","auth":{"shceme":"bearer"}}`, `auth: unknown key "shceme"`},
			{wrongCase, `{"Agent_Card_URL":"https://peer.example/card.json"}`, `Write "agent_card_url"`},
		},
		"A2AServerCardDef": {
			{nested, `{"exposed_agents":[{"agent_name":"writer","skil_id":"x"}]}`, `exposed_agents[0]: unknown key "skil_id"`},
			{wrongCase, `{"Exposed_Agents":[{"agent_name":"writer"}]}`, `Write "exposed_agents"`},
		},
		"HookDef": {
			{nested, `{"event":"pre","body":{"kind":"http","url":"https://h.example/x","urll":"x"}}`, `body: unknown key "urll"`},
			{wrongCase, `{"Event":"pre","body":{"kind":"http","url":"https://h.example/x"}}`, `Write "event"`},
		},
	}
	// These refuse a key the server sets, and always did; the others ignore it.
	refusesRowKeys := map[string]bool{"TeamDef": true, "WebhookDef": true, "HookDef": true}

	kinds := append(forkKinds(), forkKind{"HookDef", func(t *testing.T) (tools.Tool, context.Context, func()) {
		tool, _ := hookDefFixture(t)
		return tool, hookTenantCtx("acme"), func() {}
	}, httpHookOverlay, `{"fail_mode":"open"}`})
	for _, k := range kinds {
		t.Run(k.kind, func(t *testing.T) {
			if rows[k.kind] == nil {
				t.Fatalf("%s has no row here: add one with a misspelt nested key and a key in the wrong case", k.kind)
			}
			tool, ctx, done := k.fixture(t)
			defer done()
			with := func(keys, overlay string) string {
				return `{` + keys + `,` + strings.TrimPrefix(strings.TrimSpace(overlay), "{")
			}
			wantCreatesRefused(t, tool, ctx, append(rows[k.kind],
				badOverlay{"unknown key", with(`"zz_unknown":1`, k.create), `unknown key "zz_unknown"`}))

			create := k.create
			if !refusesRowKeys[k.kind] {
				create = with(`"def_id":"d","version":9,"parent_def_id":"p","created_at":"x","bootstrapped_from_static":true`, create)
			}
			mustDef(t, tool, ctx, createInput("kept", create))
			wantRefused(t, execDef(t, tool, ctx, `{"op":"fork","name":"kept","overlay":`+with(`"zz_unknown":1`, k.fork)+`}`), "fork", `unknown key "zz_unknown"`)
		})
	}
}
