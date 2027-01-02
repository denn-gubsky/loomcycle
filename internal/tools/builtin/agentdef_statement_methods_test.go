package builtin

import (
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A model-driven definition may not hold the grant, from any author: at
// create, and at a fork that moves a code-js agent onto a model while its
// grant rides along unsent.
func TestAgentDefTool_RefusesStatementMethodsOnAModelAgent(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctx = operatorPlane(ctx)

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"writer","overlay":{
		"model":"claude-haiku-4-5","system_prompt":"w","statement_methods":["rule"]}}`))
	wantRefused(t, res, "a model agent with statement_methods", "statement_methods", "code-js")

	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"linker","promote":true,"overlay":{
		"provider":"code-js","system_prompt":"links","statement_methods":["rule"]}}`))
	if res.IsError {
		t.Fatalf("create code-js: %s", res.Text)
	}
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"linker","overlay":{"provider":"anthropic","model":"claude-haiku-4-5"}}`))
	wantRefused(t, res, "a fork moving the grant onto a model", "statement_methods", "code-js")

	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"linker2","overlay":{
		"provider":"code-js","system_prompt":"links","statement_methods":["linker"]}}`))
	wantRefused(t, res, "an unknown method", "statement_methods[0]", `"linker"`)
}

// Unlike the other list grants (TestAgentDefCreate_ListGrantCeiling), a fork
// may only narrow the methods its version held, even by an author who holds
// more.
func TestAgentDefFork_StatementMethodsAreNeverWidened(t *testing.T) {
	tool, ctx := ceilingFixture(t)
	both := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.StatementMethods = []string{"rule", "extractor"} })
	if res := agentDefOp(t, tool, both, "create", "sdlc/r1", `{"provider":"code-js","history_scope":["user"],"statement_methods":["rule"]}`); res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	if res := agentDefOp(t, tool, both, "fork", "sdlc/r1", `{"statement_methods":[]}`); res.IsError {
		t.Fatalf("fork narrowing to none: %s", res.Text)
	}
	wantRefused(t, agentDefOp(t, tool, both, "fork", "sdlc/r1", `{"statement_methods":["rule","extractor"]}`),
		"fork widening to a method the author holds", "statement_methods:", `"extractor"`)
}

// TestAgentDefCreate_OntologyGrantCeiling — ontology (RFC GQ P6.2) is held like every
// statement method: an in-run author may grant it only when its own run holds it, and
// no author may put it on a model-driven definition.
func TestAgentDefCreate_OntologyGrantCeiling(t *testing.T) {
	tool, ctx := ceilingFixture(t) // in-run author holding no statement methods

	annotator := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.StatementMethods = []string{"annotate", "rule"} })
	wantRefused(t, agentDefOp(t, tool, annotator, "create", "sdlc/o0", `{"provider":"code-js","history_scope":["user"],"statement_methods":["ontology"]}`),
		"ontology by an author that does not hold it", "statement_methods:", `"ontology"`)

	ontologist := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.StatementMethods = []string{"ontology"} })
	if res := agentDefOp(t, tool, ontologist, "create", "sdlc/o1", `{"provider":"code-js","history_scope":["user"],"statement_methods":["ontology"]}`); res.IsError {
		t.Fatalf("ontology within the author's own grant refused: %s", res.Text)
	}
	wantRefused(t, agentDefOp(t, tool, ontologist, "create", "sdlc/o2", `{"model":"claude-haiku-4-5","history_scope":["user"],"statement_methods":["ontology"]}`),
		"ontology on a model agent", "statement_methods", "code-js")
}
