package grpc

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// An app_call frame carries every field of the program's call record, as the
// SSE stream does (RFC IO §4.6); any other frame carries none.
func TestEventToProto_AppCallCarriesTheCallRecord(t *testing.T) {
	in := providers.AppCallInfo{WorkspaceID: "ws_1", Workspace: "game", Binding: 7, Seq: 3,
		Tool: "Memory", Op: "sql_exec", Outcome: "refused", Code: "app_op_not_granted", DurationMs: 12,
		RequestBytes: 40, ResultBytes: 90, Input: `{"op":"sql_exec"}`, Result: `{"code":"app_op_not_granted"}`,
		Unrecorded: []providers.AppCallCount{{Tool: "Path", Op: "ls", Outcome: "ok", Count: 40}}}
	ev := eventToProto(providers.Event{Type: providers.EventAppCall, AppCall: &in})
	a := ev.GetAppCall()
	if ev.GetType() != "app_call" || a == nil {
		t.Fatalf("app_call frame = %+v", ev)
	}
	if a.GetWorkspaceId() != "ws_1" || a.GetWorkspace() != "game" || a.GetBinding() != 7 || a.GetSeq() != 3 ||
		a.GetTool() != "Memory" || a.GetOp() != "sql_exec" || a.GetOutcome() != "refused" || a.GetCode() != "app_op_not_granted" ||
		a.GetDurationMs() != 12 || a.GetRequestBytes() != 40 || a.GetResultBytes() != 90 ||
		a.GetInput() != in.Input || a.GetResult() != in.Result || len(a.GetUnrecorded()) != 1 {
		t.Fatalf("app_call = %+v, want every field of %+v", a, in)
	}
	if c := a.GetUnrecorded()[0]; c.GetTool() != "Path" || c.GetOp() != "ls" || c.GetOutcome() != "ok" || c.GetCount() != 40 {
		t.Errorf("unrecorded count = %+v", c)
	}
	if eventToProto(providers.Event{Type: providers.EventText, Text: "hi"}).GetAppCall() != nil {
		t.Error("a text frame carries an app call")
	}
}
