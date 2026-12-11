package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// lookupSpawn renders a resolved agent's spawn list: "unset", or the entries
// joined by commas ("" for []).
func lookupSpawn(t *testing.T, tool *AgentDef, name string) string {
	t.Helper()
	def, ok := lookup.Agent(context.Background(), tool.Store, tool.Cfg, "", name)
	if !ok {
		t.Fatalf("%s not found", name)
	}
	if def.Spawn == nil {
		return "unset"
	}
	return "[" + strings.Join(*def.Spawn, ",") + "]"
}

// RFC HV: spawn authored over the substrate survives persist and resolve with
// its three states apart (unset is any child, [] is none), a create changing
// only it mints a new version (it is not part of the content hash), and a fork
// that does not send it keeps its parent's.
func TestAgentDefTool_SpawnRoundTripKeepsUnsetAndEmptyApart(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctx = operatorPlane(ctx)

	for _, tc := range []struct{ name, field, want string }{
		{"orch-unset", ``, "unset"},
		{"orch-none", `,"spawn":[]`, "[]"},
		{"orch-some", `,"spawn":["worker/*","-worker/admin"]`, "[worker/*,-worker/admin]"},
	} {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"`+tc.name+`","promote":true,"overlay":{
			"system_prompt":"orchestrate","tools":["Agent"]`+tc.field+`}}`))
		if res.IsError {
			t.Fatalf("create %s: %s", tc.name, res.Text)
		}
		if got := lookupSpawn(t, tool, tc.name); got != tc.want {
			t.Errorf("%s: spawn = %s, want %s", tc.name, got, tc.want)
		}
	}

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"orch-unset","promote":true,"overlay":{
		"system_prompt":"orchestrate","tools":["Agent"],"spawn":[]}}`))
	if res.IsError {
		t.Fatalf("re-create changing only spawn: %s", res.Text)
	}
	if got := lookupSpawn(t, tool, "orch-unset"); got != "[]" {
		t.Errorf("a create changing only spawn deduplicated: spawn = %s, want []", got)
	}

	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"orch-none","promote":true,"overlay":{"system_prompt":"orchestrate again"}}`))
	if res.IsError {
		t.Fatalf("fork: %s", res.Text)
	}
	if got := lookupSpawn(t, tool, "orch-none"); got != "[]" {
		t.Errorf("after a fork that did not send it: spawn = %s, want []", got)
	}
}

func TestAgentDefTool_RefusesAMalformedSpawnEntry(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctx = operatorPlane(ctx)
	for _, entry := range []string{`""`, `"-"`, `"chat//x"`, `"./local"`, `"a b"`} {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"bad","overlay":{"system_prompt":"x","tools":["Agent"],"spawn":[`+entry+`]}}`))
		if !res.IsError || !strings.Contains(res.Text, "spawn[0]") {
			t.Errorf("spawn [%s]: created or refused without naming the entry: %s", entry, res.Text)
		}
	}
}

func TestContextPermissions_ReportsTheSpawnList(t *testing.T) {
	c := &Context{}
	for _, tc := range []struct {
		list *config.SpawnList
		want string
	}{
		{nil, `"unbounded"`},
		{&config.SpawnList{}, `[]`},
		{&config.SpawnList{"chat/*"}, `["chat/*"]`},
	} {
		ctx := tools.WithRunPolicy(context.Background(), tools.RunPolicy{Spawn: tc.list})
		res, err := c.execPermissions(ctx)
		if err != nil || res.IsError {
			t.Fatalf("permissions: %v %s", err, res.Text)
		}
		var out map[string]json.RawMessage
		if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
			t.Fatal(err)
		}
		if got := string(out["spawn"]); got != tc.want {
			t.Errorf("spawn = %s, want %s", got, tc.want)
		}
	}
}
