package builtin

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/agents"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
)

// overlayField is one field of an AgentDef overlay. What every field owes is
// in TestAgentDef_EveryOverlayFieldIsStoredInheritedAndCompared; a new field
// is a row here.
type overlayField struct {
	field string // its key in an overlay
	value string // set by a create
	// What a fork of that sends, and what the fork then holds. Most fields
	// are replaced whole, so an empty merged is the sent value.
	fork, merged string
	with         string // other keys the value needs to be valid
}

var overlayFields = []overlayField{
	{field: "provider", value: `"anthropic"`, fork: `"openai"`, with: `"model":"m"`},
	{field: "model", value: `"a"`, fork: `"b"`, with: `"provider":"anthropic"`},
	{field: "tier", value: `"middle"`, fork: `"low"`},
	{field: "effort", value: `"high"`, fork: `"low"`},
	{field: "max_tokens", value: `100`, fork: `200`},
	{field: "max_context_tokens", value: `1000`, fork: `2000`},
	// Merged per field: a fork naming one keeps the parent's others.
	{field: "sampling", value: `{"temperature":0.2,"top_p":0.9,"seed":7}`, fork: `{"temperature":0.9}`, merged: `{"temperature":0.9,"top_p":0.9,"seed":7}`},
	{field: "compaction", value: `{"memory_flush":true}`, fork: `{"keep_last_n":3}`, merged: `{"memory_flush":true,"keep_last_n":3}`},
	{field: "context", value: `{"mode":"recap"}`, fork: `{"keep_last_n":3}`, merged: `{"mode":"recap","keep_last_n":3}`},
	{field: "prompt_cache", value: `{"ttl":"1h"}`, fork: `{"conversation":"off"}`, merged: `{"conversation":"off","ttl":"1h"}`},
	{field: "suggestions", value: `{"enabled":true}`, fork: `{"max_words":6}`, merged: `{"enabled":true,"max_words":6}`},
	// An explicit false is not "unset".
	{field: "speech", value: `{"enabled":true,"max_chars_per_run":4000}`, fork: `{"enabled":false}`, merged: `{"enabled":false,"max_chars_per_run":4000}`},
	{field: "transcription", value: `{"ocr":"auto","max_pages_per_run":40}`, fork: `{"stt":"off"}`, merged: `{"ocr":"auto","stt":"off","max_pages_per_run":40}`},
	{field: "telemetry", value: `{"content_capture":"never"}`},
	{field: "memory_rerank", value: `{"enabled":true}`},
	{field: "history_preload", value: `{"sessions":2,"within":"720h"}`},
	{field: "memory_units", value: `true`, fork: `false`},
	// Replaced whole: a mode from one version beside a tool name from another
	// is a choice nobody made.
	{field: "tool_choice", value: `{"mode":"tool","name":"WebSearch","until":"until_called"}`, fork: `{"mode":"required"}`},
	{field: "output_format", value: `{"type":"json_schema","name":"verdict","schema":{"type":"object"}}`, fork: `{"type":"json_schema","schema":{"type":"object"}}`},
	{field: "routing", value: `{"queue_aware":true,"switch_after_ms":15000}`, fork: `{"queue_aware":true,"switch_after_ms":5000}`, with: `"tier":"middle"`},
	{field: "max_iterations", value: `42`, fork: `64`},
	{field: "unbounded_iterations", value: `true`},
	{field: "max_concurrent_children", value: `2`, fork: `3`},
	{field: "run_timeout_seconds", value: `30`, fork: `60`},
	{field: "system_prompt", value: `"a"`, fork: `"b"`},
	// Context is every agent's, added when the definition resolves.
	{field: "tools", value: `["Read","Write","Context"]`, fork: `["Read","Context"]`},
	{field: "skills", value: `["doc/a"]`, fork: `["doc/b"]`},
	{field: "providers", value: `["anthropic"]`, fork: `["openai"]`, with: `"tier":"middle"`},
	{field: "search_providers", value: `["brave","google"]`, fork: `["brave"]`},
	{field: "models", value: `{"middle":[{"provider":"anthropic","model":"m"}]}`, with: `"tier":"middle"`},
	{field: "memory_quota_bytes", value: `10`, fork: `20`},
	{field: "memory_backend", value: `"kb"`, fork: `"kb2"`},
	{field: "core_blocks", value: `[{"label":"brief","scope":"user"}]`, fork: `[{"label":"notes","scope":"agent"}]`},
	{field: "inherit_core_blocks", value: `true`},
	{field: "memory_inject_max_tokens", value: `10`, fork: `20`},
	{field: "inject_tool_guide", value: `true`},
	{field: "memory_protocol", value: `true`},
	{field: "memory_index_max_bytes", value: `10`, fork: `20`},
	{field: "memory_roots", value: `"/a"`, fork: `"/b"`},
	{field: "retry_attempts", value: `0`, fork: `2`},

	// Grants. One dropped on the way to the store or back leaves the agent
	// default-deny, with no error: it happened to the *_def_scopes (F40), and
	// again to history_scope, sql_scopes and volumes (v1.34.0).
	{field: "memory_scopes", value: `["user"]`, fork: `["agent"]`},
	{field: "memory_consolidation", value: `true`},
	{field: "recall_include_turns", value: `true`},
	{field: "recall_attach_traces", value: `true`},
	{field: "sql_scopes", value: `["user"]`, fork: `["agent"]`},
	{field: "sql_quota_bytes", value: `4096`, fork: `8192`},
	{field: "history_scope", value: `["user"]`, fork: `["self"]`},
	// A create changing only the volumes once came back deduplicated, with the
	// old bindings: a filesystem boundary that silently did not move.
	{field: "volumes", value: `["a"]`, fork: `["b"]`},
	{field: "channels", value: `{"publish":["findings"],"subscribe":["tasks"]}`, fork: `{"publish":["findings"]}`},
	{field: "evaluation_scopes", value: `["submit_self","read_any"]`, fork: `["submit_self"]`},
	{field: "interruption", value: `{"enabled":true,"kinds":["question"],"max_pending":3}`, fork: `{"enabled":true,"kinds":["approval"]}`},
	{field: "git_remote", value: `["fetch","push"]`, fork: `["fetch"]`},
	{field: "webhooks", value: `["deploy","notify"]`, fork: `["notify"]`},
	{field: "statement_methods", value: `["rule","extractor"]`, fork: `["rule"]`, with: `"provider":"code-js"`},
	{field: "workspace", value: `{"ops":["read","write","exec"],"open":true,"engine":"container"}`, fork: `{"ops":["read"]}`},
	// Unset is any child, [] is none: the empty list is a value.
	{field: "spawn", value: `["worker/*","-worker/admin"]`, fork: `[]`},
	{field: "agent_def_scopes", value: `["named:foo"]`, fork: `["any"]`},
	{field: "schedule_def_scopes", value: `["any"]`, fork: `["named:x"]`},
	{field: "a2a_server_card_def_scopes", value: `["any"]`, fork: `["named:x"]`},
	{field: "a2a_agent_def_scopes", value: `["any"]`, fork: `["named:x"]`},
	{field: "volume_def_scopes", value: `["named:vol"]`, fork: `["any"]`},
	{field: "design_def_scopes", value: `["named:acme"]`, fork: `["any"]`},
}

// overlayFieldsTestedApart are the fields whose rules the table cannot state.
var overlayFieldsTestedApart = map[string]string{
	"code_body":          "its hash, author and grants rules: agentdef_fork_code_test.go",
	"system_prompt_base": "written by the server, never by an overlay",
	"description":        "kept on the row, not in the resolved definition",
	"decision":           "needs a decision model and the operator's list: agentdef_decision_test.go",
	"media":              "needs the operator's profiles: agentdef_media_test.go",
	"internal":           "the operator's alone: agentdef_internal_test.go",
	"tool_modes":         "a fork may add one and not drop one: agentdef_toolmodes_test.go",
	"allow_overrides":    "a lock a version cannot lift: agentdef_allow_overrides_test.go",
	"ephemeral_volumes":  "a fork cannot clear it: agentdef_ephemeral_volumes_test.go",
	"retention":          "a fork cannot loosen it: agentdef_allow_overrides_test.go",
	"hooks":              "agentdef_hooks_test.go",
	"tool_hooks":         "agentdef_hooks_test.go",
	"crypto_scopes":      "with their ceilings: the scope-grant tests",
	"restore_scopes":     "with their ceilings: the scope-grant tests",
	"release_scopes":     "with their ceilings: the scope-grant tests",
	"document_sync":      "with their ceilings: the scope-grant tests",
}

// A field set by a create is what a run of the agent resolves. A create that
// changes only that field is a new version: one that came back deduplicated
// answered success with the old definition. A fork keeps what it does not
// send, from a stored parent and from a yaml one.
func TestAgentDef_EveryOverlayFieldIsStoredInheritedAndCompared(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctx = operatorPlane(ctx)

	goName := map[string]string{}
	for i, typ := 0, reflect.TypeOf(mergedDef{}); i < typ.NumField(); i++ {
		for tag := range jsonTagsOfFields(reflect.StructOf([]reflect.StructField{typ.Field(i)})) {
			goName[tag] = typ.Field(i).Name
		}
	}
	covered := map[string]bool{}
	hashed := jsonTagsOfFields(reflect.TypeOf(agents.AgentContent{}))

	for _, f := range overlayFields {
		covered[f.field] = true
		t.Run(f.field, func(t *testing.T) {
			if _, apart := overlayFieldsTestedApart[f.field]; apart {
				t.Error("also listed as tested apart")
			}
			overlay := func(value string) string {
				if value == "" {
					return `{` + f.with + `}`
				}
				if f.with == "" {
					return `{"` + f.field + `":` + value + `}`
				}
				return `{` + f.with + `,"` + f.field + `":` + value + `}`
			}
			holds := func(after string, def config.AgentDef, want string) {
				t.Helper()
				got, err := json.Marshal(reflect.ValueOf(def).FieldByName(goName[f.field]).Interface())
				if err != nil {
					t.Fatal(err)
				}
				if !sameJSON(t, string(got), want) {
					t.Errorf("after %s: %s = %s, want %s", after, f.field, got, want)
				}
			}
			resolved := func() config.AgentDef {
				t.Helper()
				def, ok := lookup.Agent(context.Background(), tool.Store, tool.Cfg, "", "x-"+f.field)
				if !ok {
					t.Fatal("does not resolve")
				}
				return def
			}

			without := mustDef(t, tool, ctx, createInput("x-"+f.field, overlay("")))
			with := mustDef(t, tool, ctx, createInput("x-"+f.field, overlay(f.value)))
			if with["deduplicated"] == true || with["def_id"] == without["def_id"] {
				t.Errorf("a create changing only %s came back as the version before it", f.field)
			}
			// The same create again is answered with the version there is, or a
			// caller re-registering its agents would add one each time.
			if again := mustDef(t, tool, ctx, createInput("x-"+f.field, overlay(f.value))); again["deduplicated"] != true || again["def_id"] != with["def_id"] {
				t.Errorf("an identical create made %v, want %v deduplicated", again["def_id"], with["def_id"])
			}
			if moved := with["content_sha256"] != without["content_sha256"]; moved != hashed[f.field] {
				t.Errorf("the content hash moved: %v, want %v", moved, hashed[f.field])
			}
			holds("create", resolved(), f.value)

			mustDef(t, tool, ctx, `{"op":"fork","name":"x-`+f.field+`","promote":true,"overlay":{}}`)
			holds("a fork that does not send it", resolved(), f.value)
			if f.fork != "" {
				want := f.merged
				if want == "" {
					want = f.fork
				}
				mustDef(t, tool, ctx, `{"op":"fork","name":"x-`+f.field+`","promote":true,"overlay":{"`+f.field+`":`+f.fork+`}}`)
				holds("a fork that sends it", resolved(), want)
			}

			var static config.AgentDef
			var body map[string]json.RawMessage
			if err := json.Unmarshal([]byte(overlay(f.value)), &body); err != nil {
				t.Fatal(err)
			}
			for tag, raw := range body {
				if err := json.Unmarshal(raw, reflect.ValueOf(&static).Elem().FieldByName(goName[tag]).Addr().Interface()); err != nil {
					t.Fatal(err)
				}
			}
			tool.Cfg.Agents["y-"+f.field] = static
			// The stored row: for the shared tenant, lookup answers from the
			// yaml entry itself.
			holds("a fork of a yaml agent", storedRouting(t, tool, ctx, `{"op":"fork","name":"y-`+f.field+`","overlay":{}}`), f.value)
		})
	}
	for tag := range goName {
		if _, apart := overlayFieldsTestedApart[tag]; !apart && !covered[tag] {
			t.Errorf("overlay field %q has no row in overlayFields", tag)
		}
	}
}

func sameJSON(t *testing.T, a, b string) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal([]byte(a), &x); err != nil {
		t.Fatalf("%s: %v", a, err)
	}
	if err := json.Unmarshal([]byte(b), &y); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	return reflect.DeepEqual(x, y)
}

// The write path refuses what the yaml loader refuses, from the operator too,
// and names the field.
func TestAgentDef_AnInvalidFieldValueIsRefused(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	wantCreatesRefused(t, tool, operatorPlane(ctx), []badOverlay{
		{"prompt_cache", `{"prompt_cache":{"ttl":"12h"}}`, "prompt_cache.ttl"},
		{"suggestions", `{"suggestions":{"max_words":40}}`, "suggestions.max_words"},
		{"speech", `{"speech":{"max_chars_per_run":-1}}`, "speech.max_chars_per_run"},
		{"transcription", `{"transcription":{"ocr":"sometimes"}}`, "transcription.ocr"},
		{"telemetry always", `{"telemetry":{"content_capture":"always"}}`, "telemetry.content_capture"},
		{"telemetry off", `{"telemetry":{"content_capture":"off"}}`, "telemetry.content_capture"},
		{"a tool choice no run could finish under", `{"tool_choice":{"mode":"required","until":"always"}}`, "never give a final answer"},
		{"an output schema that is no object", `{"output_format":{"type":"json_schema","schema":{"type":"string"}}}`, "root"},
		{"git push without fetch", `{"git_remote":["push"]}`, "push needs fetch"},
		{"unknown git operation", `{"git_remote":["clone"]}`, "git_remote[0]"},
		{"webhook pattern", `{"webhooks":["deploy-*"]}`, "webhooks[0]"},
		{"every webhook", `{"webhooks":["*"]}`, "webhooks[0]"},
		{"webhook listed twice", `{"webhooks":["deploy","deploy"]}`, "listed twice"},
		{"unknown workspace operation", `{"workspace":{"ops":["run"]}}`, "workspace.ops[0]"},
		{"unknown workspace engine", `{"workspace":{"ops":["read"],"engine":"vm"}}`, "workspace.engine"},
		{"unknown workspace key", `{"workspace":{"ops":["read"],"listen":true}}`, "listen"},
		{"empty spawn entry", `{"spawn":[""]}`, "spawn[0]"},
		{"spawn denying nothing", `{"spawn":["-"]}`, "spawn[0]"},
		{"spawn with an empty segment", `{"spawn":["chat//x"]}`, "spawn[0]"},
		{"spawn of a team-local name", `{"spawn":["./local"]}`, "spawn[0]"},
		{"spawn with a space", `{"spawn":["a b"]}`, "spawn[0]"},
	})
}

// Starting a lineage from a yaml agent copies its blocks: an overlay merged
// into a shared one would change the operator's config for every later run.
func TestStaticToMergedDef_SharesNoBlockWithTheConfig(t *testing.T) {
	var static config.AgentDef
	fillPointers(reflect.ValueOf(&static).Elem())
	stored := reflect.ValueOf(staticToMergedDef(static))
	for i := 0; i < stored.NumField(); i++ {
		name := stored.Type().Field(i).Name
		in := reflect.ValueOf(static).FieldByName(name)
		if !in.IsValid() || name == "RetryAttempts" { // replaced by an overlay, never written through
			continue
		}
		if p := sharedPointer(stored.Field(i), in, name); p != "" {
			t.Errorf("%s is the operator's own", p)
		}
	}
}

// fillPointers points every pointer reachable from v at a new zero value.
func fillPointers(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillPointers(v.Elem())
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Field(i).CanSet() {
				fillPointers(v.Field(i))
			}
		}
	}
}

// sharedPointer names the first pointer a and b have in common.
func sharedPointer(a, b reflect.Value, path string) string {
	switch a.Kind() {
	case reflect.Pointer:
		if a.IsNil() || b.IsNil() {
			return ""
		}
		if a.Pointer() == b.Pointer() {
			return path
		}
		return sharedPointer(a.Elem(), b.Elem(), path)
	case reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			if p := sharedPointer(a.Field(i), b.Field(i), path+"."+a.Type().Field(i).Name); p != "" {
				return p
			}
		}
	}
	return ""
}
