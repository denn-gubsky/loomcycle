package builtin

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/retentionmode"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// evaluationFixture builds an Evaluation tool over in-memory SQLite +
// a pre-created run owned by AgentID="a_target" with parent
// AgentID="a_parent". Tests override the policy on ctx per-case.
func evaluationFixture(t *testing.T) (*Evaluation, store.Store, string, func()) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	sess, err := s.CreateSession(ctx, "t1", "researcher", "u1")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{
		AgentID:       "a_target",
		ParentAgentID: "a_parent",
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	tool := &Evaluation{
		Store:             s,
		MaxJudgementBytes: 32768,
		MaxRationaleBytes: 8192,
	}
	return tool, s, run.ID, func() { _ = s.Close() }
}

// ctxWithEmitter assembles a tool context carrying the emitter's
// AgentID + an EvaluationPolicy scope list.
func ctxWithEmitter(agentID string, scopes ...string) context.Context {
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: agentID})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Evaluation = tools.EvaluationPolicyValue{Scopes: scopes} })
	return ctx
}

// The role is derived from who submits, never taken from the call, and each
// role has the scope that permits it. External submissions have no dedicated
// one.
func TestEvaluationTool_SubmitDerivesTheEmittersRole(t *testing.T) {
	tool, _, runID, cleanup := evaluationFixture(t)
	defer cleanup()
	for _, tc := range []struct{ emitter, scope, role string }{
		{"a_target", "submit_self", "self"},
		{"a_parent", "submit_descendants", "parent"},
		{"", "submit_any", "external"},
		{"a_random", "submit_any", "unrelated"},
	} {
		t.Run(tc.role, func(t *testing.T) {
			call := `{"op":"submit","run_id":"` + runID + `","score":0.75}`
			out := mustDef(t, tool, ctxWithEmitter(tc.emitter, tc.scope), call)
			if out["emitter_role"] != tc.role || out["score"] != 0.75 {
				t.Errorf("answer = %v, want role %s and score 0.75", out, tc.role)
			}
			// Without that scope, and with no scope at all, it is refused.
			wantRefused(t, execDef(t, tool, ctxWithEmitter(tc.emitter, "read_any"), call), "with read_any only", "default-deny")
			wantRefused(t, execDef(t, tool, ctxWithEmitter(tc.emitter), call), "with no scope", "default-deny")
		})
	}
}

func TestEvaluationTool_Refusals(t *testing.T) {
	tool, _, runID, cleanup := evaluationFixture(t)
	defer cleanup()
	tool.MaxJudgementBytes, tool.MaxRationaleBytes = 64, 64
	wantCallsRefused(t, tool, ctxWithEmitter("a_target", "submit_any", "read_any"), []refusedCall{
		{"no op", `{}`, "missing required field: op"},
		{"an unknown op", `{"op":"frob"}`, `unknown op "frob"`},
		{"submit without a run_id", `{"op":"submit","score":0.5}`, "missing required field: run_id"},
		{"submit without a score", `{"op":"submit","run_id":"` + runID + `"}`, "missing required field: score"},
		{"submit for a run there is not", `{"op":"submit","run_id":"r_nope","score":0.5}`, `run_id "r_nope" not found`},
		{"aggregate without a def_id", `{"op":"aggregate"}`, "missing required field: def_id"},
		{"a judgement over its limit", `{"op":"submit","run_id":"` + runID + `","score":0.5,"judgement":{"long":"` + strings.Repeat("x", 200) + `"}}`, "judgement (211 bytes) exceeds max 64"},
		// The limits per field apply after json.Unmarshal: without a limit on
		// the raw input (both limits and 4096 bytes) a 50 MB judgement would
		// take 50 MB of heap before it is refused.
		{"input over the limit as a whole", `{"op":"submit","run_id":"x","score":0.5,"rationale":"` + strings.Repeat("z", 8000) + `"}`, "exceeds max 4224"},
	})
	wantCallsRefused(t, &Evaluation{}, ctxWithEmitter("a_target", "submit_self"), []refusedCall{
		{"no store", `{"op":"submit","run_id":"r1","score":0.5}`, "not configured"},
	})
}

func TestEvaluationTool_ReadingNeedsReadAny(t *testing.T) {
	tool, _, runID, cleanup := evaluationFixture(t)
	defer cleanup()
	writer, reader := ctxWithEmitter("a_target", "submit_self"), ctxWithEmitter("a_target", "read_any")
	var evalID string
	for _, score := range []string{"0.4", "0.6"} {
		evalID = mustDef(t, tool, writer, `{"op":"submit","run_id":"`+runID+`","score":`+score+`}`)["eval_id"].(string)
	}
	get, list := `{"op":"get","eval_id":"`+evalID+`"}`, `{"op":"list_for_run","run_id":"`+runID+`"}`

	wantRefused(t, execDef(t, tool, writer, get), get, "read_any")
	wantRefused(t, execDef(t, tool, writer, list), list, "read_any")
	if got := mustDef(t, tool, reader, get); got["eval_id"] != evalID || got["score"] != 0.6 {
		t.Errorf("get = %v, want %s with score 0.6", got, evalID)
	}
	if rows := mustDef(t, tool, reader, list)["evaluations"].([]any); len(rows) != 2 {
		t.Errorf("list_for_run = %d rows, want 2", len(rows))
	}
}

// A judgement describes what a run said and outlives it. A no-trace run may
// have nothing stored about it.
func TestEvaluationTool_ANoTraceRunCannotBeEvaluated(t *testing.T) {
	tool, s, runID, cleanup := evaluationFixture(t)
	defer cleanup()
	ctx := ctxWithEmitter("a_target", "submit_self")
	sess, err := s.CreateSession(context.Background(), "", "researcher", "u1")
	if err != nil {
		t.Fatal(err)
	}
	quiet, err := s.CreateRun(context.Background(), sess.ID, store.RunIdentity{AgentID: "a_target", Retention: retentionmode.None})
	if err != nil {
		t.Fatal(err)
	}
	res := execDef(t, tool, ctx, `{"op":"submit","run_id":"`+quiet.ID+`","score":0.5,"rationale":"a secret rationale"}`)
	wantRefused(t, res, "submit for a no-trace run", "no-trace")
	if rows, err := s.EvaluationListForRun(context.Background(), quiet.ID, 10); err != nil || len(rows) != 0 {
		t.Errorf("a refused evaluation wrote %d row(s) (err %v)", len(rows), err)
	}
	mustDef(t, tool, ctx, `{"op":"submit","run_id":"`+runID+`","score":0.5}`) // an ordinary run
}
