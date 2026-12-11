package builtin

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// tool_modes no_delete (WP-5 part A, F-6): Document and Memory classify which of
// their calls delete; the tools hold the mode themselves for an in-process call;
// and the AgentDef rules that keep a read mode keep no_delete too.

func noDeleteMode(ctx context.Context, tool string) context.Context {
	return tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.ToolModes = map[string]string{tool: config.ToolModeNoDelete}
	})
}

func TestToolModes_CallDeletesJudgesTheArguments(t *testing.T) {
	d, m := &Document{}, &Memory{}
	for _, tc := range []struct {
		tool    tools.DeleteClassifier
		in      string
		deletes bool
	}{
		{d, `{"op":"delete_document","id":"d1"}`, true},
		{d, `{"op":"delete_chunk","id":"c1"}`, true},
		{d, `{"op":"move_documents","dangling":"drop"}`, true},
		{d, `{"op":"move_documents","dangling":"refuse"}`, false},
		{d, `{"op":"move_documents"}`, false},
		{d, `{"op":"update_chunk","id":"c1","body":"x"}`, false},
		{d, `{"op":"import_md","markdown":"# x"}`, false},
		{d, `{"op":"search","query":"x"}`, false},
		{d, `{"op":"no_such_op"}`, true}, // unclassified: not shown to keep data
		{m, `{"op":"delete","key":"k"}`, true},
		{m, `{"op":"set","key":"k","value":1}`, false},
		{m, `{"op":"get","key":"k"}`, false},
		{m, `{"op":"sql_exec","statement":"INSERT INTO t VALUES (1)"}`, false},
		{m, `{"op":"sql_exec","statement":"CREATE TABLE t (x INTEGER)"}`, false},
		{m, `{"op":"sql_exec","statement":"DROP TABLE t"}`, true},
		{m, `{"op":"sql_exec","statement":"  /* c */ drop table t"}`, true},
		{m, `{"op":"sql_exec","statement":"ALTER TABLE t DROP COLUMN x"}`, true},
		{m, `{"op":"sql_exec","statement":"TRUNCATE t"}`, true},
		{m, `{"op":"sql_query","statement":"SELECT 1"}`, false},
		{m, `{"op":"no_such_op"}`, true},
	} {
		op, deletes, err := tc.tool.CallDeletes([]byte(tc.in))
		if err != nil {
			t.Errorf("%s: decode: %v", tc.in, err)
			continue
		}
		if deletes != tc.deletes || op == "" {
			t.Errorf("CallDeletes(%s) = (%q, %v), want deletes %v", tc.in, op, deletes, tc.deletes)
		}
	}
}

// Every op the delete tables name is one the tool offers, so a stale entry is
// caught.
func TestToolModes_DeleteTablesNameOnlyOfferedOps(t *testing.T) {
	for name, c := range map[string]struct {
		tool  tools.Tool
		table map[string]bool
	}{
		"Document": {&Document{}, documentDeleteOps},
		"Memory":   {&Memory{}, memoryDeleteOps},
	} {
		ops := schemaOps(t, c.tool)
		for op := range c.table {
			found := false
			for _, o := range ops {
				found = found || o == op
			}
			if !found {
				t.Errorf("%s delete table names %q, which the tool's schema does not offer", name, op)
			}
		}
	}
}

// Called in-process on a no_delete run's ctx (File, Crypto, a resolved
// reference), Document still refuses a delete, and still writes.
func TestToolModes_DocumentRefusesADeleteCalledDirectlyInNoDeleteMode(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	nctx := noDeleteMode(ctx, "Document")
	out, res := docExec(t, d, nctx, `{"op":"create_document","scope":"user","title":"x"}`)
	if res.IsError {
		t.Fatalf("create_document in no_delete mode: %s", res.Text)
	}
	id, _ := out["id"].(string)
	if id == "" {
		id, _ = out["document_id"].(string)
	}
	if _, res := docExec(t, d, nctx, `{"op":"delete_document","scope":"user","id":"`+id+`"}`); !res.IsError || !strings.Contains(res.Text, "no_delete mode") {
		t.Fatalf("delete_document in no_delete mode = %q, want refused", res.Text)
	}
	if n := documentCount(t, d, nctx); n != 1 {
		t.Fatalf("the store holds %d documents after a refused delete, want 1", n)
	}
}

// An author holding Document in no_delete mode cannot mint an agent holding it
// whole, and may mint one holding it in no_delete or read mode.
func TestAgentDefTool_ANoDeleteAuthorCannotCreateADeleter(t *testing.T) {
	tool, ctx := ceilingFixture(t)
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Tools = []string{"Read", "Document"}
		rp.ToolModes = map[string]string{"Document": config.ToolModeNoDelete}
	})
	text, isErr := execModeDef(t, tool, ctx, `{"op":"create","name":"sdlc/deleter","overlay":{"system_prompt":"w","tier":"middle","tools":["Document"],"volumes":[]}}`)
	if !isErr || !strings.Contains(text, "tool_modes") || !strings.Contains(text, "no_delete") {
		t.Fatalf("create = %q (error %v), want refused by the tool_modes ceiling", text, isErr)
	}
	for _, mode := range []string{"no_delete", "read"} {
		if text, isErr := execModeDef(t, tool, ctx, `{"op":"create","name":"sdlc/keeper-`+strings.ReplaceAll(mode, "_", "-")+`","overlay":{"system_prompt":"r","tier":"middle","tools":["Document"],"volumes":[],"tool_modes":{"Document":"`+mode+`"}}}`); isErr {
			t.Fatalf("create with Document %s refused: %s", mode, text)
		}
	}
}

// A fork may tighten no_delete to read and may not drop it.
func TestAgentDefTool_ForkCannotRemoveANoDeleteMode(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctx = operatorPlane(ctx)
	if text, isErr := execModeDef(t, tool, ctx, `{"op":"create","name":"keeper","overlay":{"system_prompt":"x","tools":["Document","Memory"],"tool_modes":{"Document":"no_delete","Memory":"no_delete"}}}`); isErr {
		t.Fatalf("create: %s", text)
	}
	for _, overlay := range []string{`{"tool_modes":{}}`, `{"tool_modes":{"Document":"no_delete"}}`} {
		text, isErr := execModeDef(t, tool, ctx, `{"op":"fork","name":"keeper","overlay":`+overlay+`}`)
		if !isErr || !strings.Contains(text, "cannot remove") {
			t.Errorf("fork %s = %q (error %v), want refused", overlay, text, isErr)
		}
	}
	if text, isErr := execModeDef(t, tool, ctx, `{"op":"fork","name":"keeper","promote":true,"overlay":{"tool_modes":{"Document":"read","Memory":"no_delete"}}}`); isErr {
		t.Fatalf("fork tightening Document to read: %s", text)
	}
	def, _ := lookup.Agent(context.Background(), tool.Store, tool.Cfg, "", "keeper")
	if def.ToolModes["Document"] != config.ToolModeRead || def.ToolModes["Memory"] != config.ToolModeNoDelete {
		t.Errorf("tool_modes = %v, want Document read and Memory no_delete", def.ToolModes)
	}
}

// The operator's no_delete on a static agent (the chat bundle's) holds over a
// tenant's own version of it forked before the mode was added.
func TestAgentDefTool_StaticNoDeleteModeHoldsOverATenantsOlderVersion(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	static := tool.Cfg.Agents["researcher"]
	static.Tools = append(static.Tools, "Document")
	tool.Cfg.Agents["researcher"] = static
	ctx = operatorPlane(tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test", TenantID: "t1"}))
	if text, isErr := execModeDef(t, tool, ctx, `{"op":"fork","name":"researcher","promote":true,"overlay":{"system_prompt":"tenant's"}}`); isErr {
		t.Fatalf("fork: %s", text)
	}
	static.ToolModes = map[string]string{"Document": config.ToolModeNoDelete}
	tool.Cfg.Agents["researcher"] = static
	def, ok := lookup.Agent(context.Background(), tool.Store, tool.Cfg, "t1", "researcher")
	if !ok || def.SystemPrompt != "tenant's" {
		t.Fatalf("resolved %v %q, want the tenant's version", ok, def.SystemPrompt)
	}
	if def.ToolModes["Document"] != config.ToolModeNoDelete {
		t.Fatalf("tenant's version tool_modes = %v, want the operator's Document no_delete", def.ToolModes)
	}
}
