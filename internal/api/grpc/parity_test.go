package grpc

import (
	"context"
	"encoding/json"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/directory"
	"github.com/denn-gubsky/loomcycle/internal/erasure"
)

// parityMock embeds the zero-returning mockConnector and overrides the two
// run-lifecycle methods under test so a test can record the inbound request +
// inject a result. The RPC round-trip is synchronous, so the recorded fields
// are written (server goroutine) before the client call returns (test reads).
type parityMock struct {
	mockConnector
	lastBatch     connector.BatchSpawnRequest
	batchResult   connector.BatchSpawnResult
	batchErr      error
	lastCompactID string
	compactResult connector.CompactResult
	compactErr    error

	// RFC BJ replay capture/inject.
	lastReplayReq connector.ReplaySessionRequest
	replayResult  connector.ReplaySessionResult
	replayErr     error

	// RFC BH turn-cancel + resolve capture/inject.
	lastCancelTurnID string
	lastCancelReason string
	cancelStopped    bool
	cancelParked     bool
	cancelErr        error
	lastResolve      resolveCall
	resolveStatus    string
	resolveErr       error

	// RFC DJ review capture/inject.
	lastReview      reviewCall
	reviewDelivered bool
	reviewErr       error
}

// resolveCall records the args the gRPC ResolveInterrupt handler forwarded.
type resolveCall struct {
	runID, interruptID, kind, answer, resolvedBy, disposition string
	act                                                       connector.InterruptAction
}

func (m *parityMock) SpawnRunBatch(_ context.Context, req connector.BatchSpawnRequest) (connector.BatchSpawnResult, error) {
	m.lastBatch = req
	return m.batchResult, m.batchErr
}

func (m *parityMock) CompactRun(_ context.Context, runID string) (connector.CompactResult, error) {
	m.lastCompactID = runID
	return m.compactResult, m.compactErr
}

func (m *parityMock) ReplaySession(_ context.Context, req connector.ReplaySessionRequest) (connector.ReplaySessionResult, error) {
	m.lastReplayReq = req
	return m.replayResult, m.replayErr
}

func (m *parityMock) CancelTurn(_ context.Context, runID, reason string) (bool, bool, error) {
	m.lastCancelTurnID = runID
	m.lastCancelReason = reason
	return m.cancelStopped, m.cancelParked, m.cancelErr
}

func (m *parityMock) ReviewRun(_ context.Context, runID, decision, feedback string, round int, source string) (bool, error) {
	m.lastReview = reviewCall{runID, decision, feedback, round, source}
	return m.reviewDelivered, m.reviewErr
}

// reviewCall records the args the gRPC ReviewRun handler forwarded.
type reviewCall struct {
	runID, decision, feedback string
	round                     int
	source                    string
}

func (m *parityMock) ResolveInterrupt(_ context.Context, runID, interruptID, kind, answer, resolvedBy, disposition string, act connector.InterruptAction) (string, error) {
	m.lastResolve = resolveCall{runID, interruptID, kind, answer, resolvedBy, disposition, act}
	return m.resolveStatus, m.resolveErr
}

// statusErr is a connector error that carries an HTTP status, like the http
// package's compactErr — so compactErrToStatus maps it to the matching code.
type statusErr struct {
	code int
	msg  string
}

func (e statusErr) Error() string   { return e.msg }
func (e statusErr) HTTPStatus() int { return e.code }

func TestSamplingFromProto_PreservesPresence(t *testing.T) {
	if samplingFromProto(nil) != nil {
		t.Fatal("nil proto must map to nil config")
	}
	// temperature explicitly 0.0 (deterministic, NOT unset); top_k set; others unset.
	got := samplingFromProto(&loomcyclepb.Sampling{
		Temperature: proto.Float64(0),
		TopK:        proto.Int32(40),
		Stop:        []string{"END"},
	})
	if got == nil || got.Temperature == nil || *got.Temperature != 0 {
		t.Errorf("temperature 0.0 lost presence: %+v", got)
	}
	if got.TopK == nil || *got.TopK != 40 {
		t.Errorf("top_k = %v, want 40", got.TopK)
	}
	if got.TopP != nil {
		t.Errorf("top_p should stay unset (nil), got %v", *got.TopP)
	}
	if len(got.Stop) != 1 || got.Stop[0] != "END" {
		t.Errorf("stop = %v, want [END]", got.Stop)
	}
}

func TestCompactionFromProto_PreservesPresence(t *testing.T) {
	if compactionFromProto(nil) != nil {
		t.Fatal("nil proto must map to nil config")
	}
	got := compactionFromProto(&loomcyclepb.Compaction{
		Enabled:          proto.Bool(false), // explicit off, not unset
		KeepLastN:        proto.Int32(6),
		AutocompactAtPct: proto.Int32(75),
	})
	if got == nil || got.Enabled == nil || *got.Enabled {
		t.Errorf("enabled=false lost presence: %+v", got)
	}
	if got.KeepLastN == nil || *got.KeepLastN != 6 {
		t.Errorf("keep_last_n = %v, want 6", got.KeepLastN)
	}
	if got.AutoCompactAtPct == nil || *got.AutoCompactAtPct != 75 {
		t.Errorf("autocompact_at_pct = %v, want 75", got.AutoCompactAtPct)
	}
	if got.TargetPercentage != nil {
		t.Errorf("target_percentage should stay unset, got %v", *got.TargetPercentage)
	}
}

// TestRunInputFromProto_MapsMaxContextTokens: the shared Run/Continue mapper
// carries the RFC CJ per-run context-window override int through to
// runner.RunInput (0 stays 0 = inherit the agent def). Regression for phase 2.
func TestRunInputFromProto_MapsMaxContextTokens(t *testing.T) {
	got := runInputFromProto(runInputProtoArgs{Agent: "a", MaxContextTokens: 32768})
	if got.MaxContextTokens != 32768 {
		t.Errorf("MaxContextTokens = %d, want 32768", got.MaxContextTokens)
	}
	if zero := runInputFromProto(runInputProtoArgs{Agent: "a"}); zero.MaxContextTokens != 0 {
		t.Errorf("unset MaxContextTokens = %d, want 0 (inherit agent def)", zero.MaxContextTokens)
	}
}

func TestSpawnRunBatch_DispatchesAndMaps(t *testing.T) {
	mc := &parityMock{batchResult: connector.BatchSpawnResult{
		Spawned: 2,
		Results: []connector.SpawnRunResult{
			{AgentID: "a0", RunID: "r0", Status: "completed", FinalText: "zero"},
			{AgentID: "a1", RunID: "r1", Status: "failed", Error: "boom"},
		},
	}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.SpawnRunBatch(context.Background(), &loomcyclepb.BatchSpawnRequest{
		Mode: "join",
		Spawns: []*loomcyclepb.RunRequest{
			{Agent: "rev", Compaction: &loomcyclepb.Compaction{Enabled: proto.Bool(true), KeepLastN: proto.Int32(8)}, MaxContextTokens: 65536},
			{Agent: "rev", Sampling: &loomcyclepb.Sampling{Temperature: proto.Float64(0.2)}},
		},
	})
	if err != nil {
		t.Fatalf("SpawnRunBatch: %v", err)
	}
	// Request mapped to the connector.
	if len(mc.lastBatch.Spawns) != 2 || mc.lastBatch.Mode != "join" {
		t.Fatalf("connector saw %+v", mc.lastBatch)
	}
	if c := mc.lastBatch.Spawns[0].Compaction; c == nil || c.Enabled == nil || !*c.Enabled || c.KeepLastN == nil || *c.KeepLastN != 8 {
		t.Errorf("spawn[0] compaction not mapped: %+v", mc.lastBatch.Spawns[0].Compaction)
	}
	if mc.lastBatch.Spawns[0].MaxContextTokens != 65536 { // RFC CJ per-run context-window override
		t.Errorf("spawn[0] max_context_tokens = %d, want 65536", mc.lastBatch.Spawns[0].MaxContextTokens)
	}
	if s := mc.lastBatch.Spawns[1].Sampling; s == nil || s.Temperature == nil || *s.Temperature != 0.2 {
		t.Errorf("spawn[1] sampling not mapped: %+v", mc.lastBatch.Spawns[1].Sampling)
	}
	// Result mapped back to proto (index-aligned; per-child error in-envelope).
	if resp.GetSpawned() != 2 || len(resp.GetResults()) != 2 {
		t.Fatalf("resp = %+v", resp)
	}
	if resp.GetResults()[0].GetRunId() != "r0" || resp.GetResults()[1].GetError() != "boom" {
		t.Errorf("results not mapped: %+v", resp.GetResults())
	}
}

func TestSpawnRunBatch_MalformedIsInvalidArgument(t *testing.T) {
	// The connector returns a plain error for a malformed batch (over-cap /
	// unsupported mode); the handler maps any such error to InvalidArgument.
	mc := &parityMock{batchErr: errOverCap{}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	_, err := client.SpawnRunBatch(context.Background(), &loomcyclepb.BatchSpawnRequest{
		Spawns:    []*loomcyclepb.RunRequest{{Agent: "x"}},
		Mode:      "detach",
		TimeoutMs: 500,
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("code = %s, want InvalidArgument", status.Code(err))
	}
}

type errOverCap struct{}

func (errOverCap) Error() string {
	return "spawn_runs: timeout_ms cannot be combined with mode \"detach\""
}

// A detached batch reaches the connector as one, and its started children come
// back with status running and the run id a caller reads them by with GetRun.
func TestSpawnRunBatch_DetachDispatchesAndMapsRunningHandles(t *testing.T) {
	mc := &parityMock{batchResult: connector.BatchSpawnResult{
		Spawned: 2,
		Results: []connector.SpawnRunResult{
			{AgentID: "a0", RunID: "r0", SessionID: "s0", Status: "running"},
			{Status: "failed", Error: "unknown agent"},
		},
	}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.SpawnRunBatch(context.Background(), &loomcyclepb.BatchSpawnRequest{
		Mode:   "detach",
		Spawns: []*loomcyclepb.RunRequest{{Agent: "rev"}, {Agent: "nope"}},
	})
	if err != nil {
		t.Fatalf("SpawnRunBatch(detach): %v", err)
	}
	if mc.lastBatch.Mode != "detach" {
		t.Errorf("connector saw mode %q, want detach", mc.lastBatch.Mode)
	}
	r := resp.GetResults()
	if len(r) != 2 || r[0].GetStatus() != "running" || r[0].GetRunId() != "r0" || r[0].GetSessionId() != "s0" {
		t.Errorf("results = %+v, want a running handle at index 0", r)
	}
	if len(r) == 2 && (r[1].GetStatus() != "failed" || r[1].GetError() == "") {
		t.Errorf("results[1] = %+v, want the refusal in its slot", r[1])
	}
}

func TestCompactRun_DispatchesAndMaps(t *testing.T) {
	mc := &parityMock{compactResult: connector.CompactResult{
		RunID: "r_x", Compacted: true, BeforeTokens: 900, AfterTokens: 120, Applied: "live",
	}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.CompactRun(context.Background(), &loomcyclepb.CompactRunRequest{RunId: "r_x"})
	if err != nil {
		t.Fatalf("CompactRun: %v", err)
	}
	if mc.lastCompactID != "r_x" {
		t.Errorf("connector saw run_id=%q, want r_x", mc.lastCompactID)
	}
	if !resp.GetCompacted() || resp.GetApplied() != "live" || resp.GetAfterTokens() != 120 {
		t.Errorf("resp = %+v, want compacted live after=120", resp)
	}
}

func TestCompactRun_MidTurnIsFailedPrecondition(t *testing.T) {
	// A 409-status connector error (mid-turn run_busy) maps to FailedPrecondition.
	mc := &parityMock{compactErr: statusErr{code: 409, msg: "the agent is mid-turn"}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	_, err := client.CompactRun(context.Background(), &loomcyclepb.CompactRunRequest{RunId: "r_x"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("code = %s, want FailedPrecondition", status.Code(err))
	}
}

func TestReplaySession_DispatchesAndMaps(t *testing.T) {
	mc := &parityMock{replayResult: connector.ReplaySessionResult{
		NewSessionID: "s_new", SeedRunID: "r_seed", EventsCopied: 12, Compacted: true,
	}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.ReplaySession(context.Background(), &loomcyclepb.ReplaySessionRequest{
		SessionId: "s_src", Agent: "chat/dst", Compress: true,
	})
	if err != nil {
		t.Fatalf("ReplaySession: %v", err)
	}
	if mc.lastReplayReq.SourceSessionID != "s_src" || mc.lastReplayReq.Agent != "chat/dst" || !mc.lastReplayReq.Compress {
		t.Errorf("connector saw %+v, want {s_src chat/dst compress}", mc.lastReplayReq)
	}
	if resp.GetNewSessionId() != "s_new" || resp.GetEventsCopied() != 12 || !resp.GetCompacted() {
		t.Errorf("resp = %+v, want new=s_new copied=12 compacted", resp)
	}
}

func TestReplaySession_NotFoundMapsToNotFound(t *testing.T) {
	// A 404-status connector error (missing/cross-tenant source) maps to NotFound.
	mc := &parityMock{replayErr: statusErr{code: 404, msg: "no session for that id"}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	_, err := client.ReplaySession(context.Background(), &loomcyclepb.ReplaySessionRequest{SessionId: "s_x", Agent: "chat/dst"})
	if status.Code(err) != codes.NotFound {
		t.Errorf("code = %s, want NotFound", status.Code(err))
	}
}

// RFC BH P3b — CancelTurn RPC dispatch + error→code mapping.

func TestCancelTurn_DispatchesAndMaps(t *testing.T) {
	mc := &parityMock{cancelStopped: true, cancelParked: true}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.CancelTurn(context.Background(), &loomcyclepb.CancelTurnRequest{RunId: "run-1", Reason: "too slow"})
	if err != nil {
		t.Fatalf("CancelTurn: %v", err)
	}
	if mc.lastCancelTurnID != "run-1" || mc.lastCancelReason != "too slow" {
		t.Errorf("connector saw run_id=%q reason=%q, want run-1/too slow", mc.lastCancelTurnID, mc.lastCancelReason)
	}
	if !resp.GetStopped() || !resp.GetParked() || resp.GetRunId() != "run-1" {
		t.Errorf("resp = %+v, want {run-1, stopped, parked}", resp)
	}
}

func TestCancelTurn_NotMidTurnIsFailedPrecondition(t *testing.T) {
	mc := &parityMock{cancelErr: connector.ErrTurnNotMidTurn}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	_, err := client.CancelTurn(context.Background(), &loomcyclepb.CancelTurnRequest{RunId: "run-1"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("code = %s, want FailedPrecondition", status.Code(err))
	}
}

func TestCancelTurn_NotInteractiveIsFailedPrecondition(t *testing.T) {
	mc := &parityMock{cancelErr: connector.ErrTurnNotInteractive}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	_, err := client.CancelTurn(context.Background(), &loomcyclepb.CancelTurnRequest{RunId: "run-1"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("code = %s, want FailedPrecondition", status.Code(err))
	}
}

func TestCancelTurn_UnknownRunIsNotFound(t *testing.T) {
	// Opaque: an unknown / cross-tenant run folds into ErrRunNotInFlight → NotFound.
	mc := &parityMock{cancelErr: connector.ErrRunNotInFlight}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	_, err := client.CancelTurn(context.Background(), &loomcyclepb.CancelTurnRequest{RunId: "ghost"})
	if status.Code(err) != codes.NotFound {
		t.Errorf("code = %s, want NotFound", status.Code(err))
	}
}

func TestCancelTurn_BadRunIDIsInvalidArgument(t *testing.T) {
	mc := &parityMock{}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	_, err := client.CancelTurn(context.Background(), &loomcyclepb.CancelTurnRequest{RunId: "bad id!"})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("code = %s, want InvalidArgument", status.Code(err))
	}
	if mc.lastCancelTurnID != "" {
		t.Error("connector was called despite an invalid run_id")
	}
}

// RFC BH P3b — ResolveInterrupt RPC dispatch + error→code mapping.

func TestResolveInterrupt_AnswerDispatchesAndMaps(t *testing.T) {
	mc := &parityMock{resolveStatus: "resolved"}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.ResolveInterrupt(context.Background(), &loomcyclepb.ResolveInterruptRequest{
		RunId: "run-1", InterruptId: "intr-1", Answer: "Yes",
	})
	if err != nil {
		t.Fatalf("ResolveInterrupt: %v", err)
	}
	// resolved_by defaults to "api" over gRPC (no cookie).
	if mc.lastResolve.runID != "run-1" || mc.lastResolve.interruptID != "intr-1" ||
		mc.lastResolve.answer != "Yes" || mc.lastResolve.resolvedBy != "api" {
		t.Errorf("connector saw %+v, want run-1/intr-1/answer=Yes/resolved_by=api", mc.lastResolve)
	}
	if resp.GetStatus() != "resolved" || resp.GetInterruptId() != "intr-1" {
		t.Errorf("resp = %+v, want {intr-1, resolved}", resp)
	}
}

func TestResolveInterrupt_ATypedAnswerReachesTheConnector(t *testing.T) {
	mc := &parityMock{resolveStatus: "resolved"}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()
	if _, err := client.ResolveInterrupt(context.Background(), &loomcyclepb.ResolveInterruptRequest{
		RunId: "run-1", InterruptId: "intr-1", Action: "release", Count: 2, State: "s",
	}); err != nil {
		t.Fatal(err)
	}
	if want := (connector.InterruptAction{Action: "release", Count: 2, State: "s"}); mc.lastResolve.act != want {
		t.Errorf("connector saw %+v, want %+v", mc.lastResolve.act, want)
	}
}

func TestResolveInterrupt_DeclineThreadsDisposition(t *testing.T) {
	mc := &parityMock{resolveStatus: "declined"}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.ResolveInterrupt(context.Background(), &loomcyclepb.ResolveInterruptRequest{
		RunId: "run-1", InterruptId: "intr-1", Disposition: "declined",
	})
	if err != nil {
		t.Fatalf("ResolveInterrupt: %v", err)
	}
	if mc.lastResolve.disposition != "declined" || mc.lastResolve.answer != "" {
		t.Errorf("connector saw disposition=%q answer=%q, want declined/empty", mc.lastResolve.disposition, mc.lastResolve.answer)
	}
	if resp.GetStatus() != "declined" {
		t.Errorf("status = %q, want declined", resp.GetStatus())
	}
}

func TestResolveInterrupt_BadAnswerIsInvalidArgument(t *testing.T) {
	// A wrapped ErrInterruptInvalidAnswer (WithMessage) must still classify via
	// errors.Is at the gRPC boundary → InvalidArgument.
	mc := &parityMock{resolveErr: connector.WithMessage(connector.ErrInterruptInvalidAnswer, `answer "Maybe" is not one of the declared options: [Yes No]`)}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	_, err := client.ResolveInterrupt(context.Background(), &loomcyclepb.ResolveInterruptRequest{
		RunId: "run-1", InterruptId: "intr-1", Answer: "Maybe",
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("code = %s, want InvalidArgument", status.Code(err))
	}
}

func TestResolveInterrupt_UnknownIsNotFound(t *testing.T) {
	mc := &parityMock{resolveErr: connector.WithMessage(connector.ErrInterruptNotFound, "interrupt not found")}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	_, err := client.ResolveInterrupt(context.Background(), &loomcyclepb.ResolveInterruptRequest{
		RunId: "run-1", InterruptId: "ghost",
	})
	if status.Code(err) != codes.NotFound {
		t.Errorf("code = %s, want NotFound", status.Code(err))
	}
}

func TestResolveInterrupt_AlreadyTerminalIsFailedPrecondition(t *testing.T) {
	mc := &parityMock{resolveErr: connector.WithMessage(connector.ErrInterruptAlreadyTerminal, "interrupt already resolved")}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	_, err := client.ResolveInterrupt(context.Background(), &loomcyclepb.ResolveInterruptRequest{
		RunId: "run-1", InterruptId: "intr-1", Answer: "Yes",
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("code = %s, want FailedPrecondition", status.Code(err))
	}
}

func TestResolveInterrupt_BadIDIsInvalidArgument(t *testing.T) {
	mc := &parityMock{}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	_, err := client.ResolveInterrupt(context.Background(), &loomcyclepb.ResolveInterruptRequest{
		RunId: "run-1", InterruptId: "bad id!",
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("code = %s, want InvalidArgument", status.Code(err))
	}
	if mc.lastResolve.runID != "" {
		t.Error("connector was called despite an invalid interrupt_id")
	}
}

func (m *parityMock) AppSignIns(context.Context, string, string) ([]connector.AppSignIn, error) {
	return nil, nil
}

func (m *parityMock) EndAppSignIn(context.Context, string, string, string) error { return nil }

func (m *parityMock) ErasureReport(context.Context, string, string) (erasure.Report, error) {
	return erasure.Report{}, nil
}

func (m *parityMock) ErasureExecute(context.Context, erasure.ExecuteRequest) (erasure.Result, error) {
	return erasure.Result{}, nil
}

func (m *parityMock) DirectoryUsers(context.Context, string) ([]directory.UserRow, error) {
	return nil, nil
}

func (m *parityMock) DirectoryInspect(context.Context, string, string) (directory.Inspection, error) {
	return directory.Inspection{}, nil
}

func (m *parityMock) DirectoryTenants(context.Context) ([]directory.TenantRow, error) {
	return nil, nil
}

// RFC DI: the wire ToolChoice maps field for field, and an unset one stays nil
// so the run inherits the agent's rather than getting an empty choice.
func TestToolChoiceFromProto_MapsAndLeavesUnsetNil(t *testing.T) {
	got := runInputFromProto(runInputProtoArgs{Agent: "a",
		ToolChoice: toolChoiceFromProto(&loomcyclepb.ToolChoice{Mode: "tool", Name: "WebSearch", Until: "until_called"})})
	if got.ToolChoice == nil || got.ToolChoice.Mode != "tool" || got.ToolChoice.Name != "WebSearch" || got.ToolChoice.Until != "until_called" {
		t.Errorf("ToolChoice = %+v, want tool/WebSearch/until_called", got.ToolChoice)
	}
	if toolChoiceFromProto(nil) != nil {
		t.Error("an unset wire ToolChoice must map to nil (inherit the agent's)")
	}
	if got := spawnRequestFromProto(&loomcyclepb.RunRequest{Agent: "a", ToolChoice: &loomcyclepb.ToolChoice{Mode: "required"}}); got.ToolChoice == nil || got.ToolChoice.Mode != "required" {
		t.Errorf("spawnRequestFromProto dropped tool_choice: %+v", got.ToolChoice)
	}
}

// RFC DI: the wire OutputFormat maps with its schema decoded from JSON bytes;
// unset stays nil (inherit the agent's), and a schema that is not a JSON
// object arrives EMPTY so RunOnce refuses it like any invalid format.
func TestOutputFormatFromProto_MapsDecodesAndLeavesUnsetNil(t *testing.T) {
	got := runInputFromProto(runInputProtoArgs{Agent: "a", OutputFormat: outputFormatFromProto(&loomcyclepb.OutputFormat{
		Type: "json_schema", Name: "verdict", Schema: []byte(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`)})})
	if got.OutputFormat == nil || got.OutputFormat.Name != "verdict" || got.OutputFormat.Schema["type"] != "object" {
		t.Errorf("OutputFormat = %+v, want json_schema/verdict with the decoded schema", got.OutputFormat)
	}
	if err := got.OutputFormat.Validate(); err != nil {
		t.Errorf("a well-formed wire format fails validation: %v", err)
	}
	if outputFormatFromProto(nil) != nil {
		t.Error("an unset wire OutputFormat must map to nil (inherit the agent's)")
	}
	bad := outputFormatFromProto(&loomcyclepb.OutputFormat{Type: "json_schema", Schema: []byte(`[1]`)})
	if bad == nil || bad.Validate() == nil {
		t.Errorf("a non-object schema must reach validation and be refused: %+v", bad)
	}
	if got := spawnRequestFromProto(&loomcyclepb.RunRequest{Agent: "a", OutputFormat: &loomcyclepb.OutputFormat{Type: "json_schema", Schema: []byte(`{"type":"object"}`)}}); got.OutputFormat == nil {
		t.Error("spawnRequestFromProto dropped output_format")
	}
}

// Configured-run operations (RFC DI D5) — not exercised by this fake.
func (m *parityMock) CreateConfiguredRun(context.Context, connector.ConfiguredRunRequest) (connector.ConfiguredRun, error) {
	return connector.ConfiguredRun{}, nil
}
func (m *parityMock) UpdateConfiguredRun(context.Context, string, json.RawMessage) (connector.ConfiguredRun, error) {
	return connector.ConfiguredRun{}, nil
}
func (m *parityMock) StartConfiguredRun(context.Context, string, connector.RunSecrets) (connector.SpawnRunResult, error) {
	return connector.SpawnRunResult{}, nil
}
func (m *parityMock) ConfiguredRunInput(context.Context, string, connector.RunSecrets) (runner.RunInput, error) {
	return runner.RunInput{}, nil
}
func (m *parityMock) DeleteConfiguredRun(context.Context, string) error { return nil }

func (m *parityMock) ModelConfig(context.Context, connector.ModelConfigRequest) (connector.ModelConfigResult, error) {
	return connector.ModelConfigResult{}, nil
}

func (m *parityMock) TenantTelemetry(context.Context, connector.TenantTelemetryRequest) (connector.TenantTelemetryResult, error) {
	return connector.TenantTelemetryResult{}, nil
}

func (m *parityMock) RetentionOverride(context.Context, connector.RetentionOverrideRequest) (connector.RetentionOverrideResult, error) {
	return connector.RetentionOverrideResult{}, nil
}

func (m *parityMock) MergeSubjects(context.Context, connector.MergeSubjectsRequest) (connector.MergeSubjectsResult, error) {
	return connector.MergeSubjectsResult{}, nil
}

func (m *parityMock) BindSubjectPrincipal(context.Context, connector.BindSubjectPrincipalRequest) (connector.BindSubjectPrincipalResult, error) {
	return connector.BindSubjectPrincipalResult{}, nil
}

func (m *parityMock) PlanOntology(context.Context, connector.PlanOntologyRequest) (connector.PlanOntologyResult, error) {
	return connector.PlanOntologyResult{}, nil
}

func (m *parityMock) ListOntologyReleases(context.Context, connector.ListOntologyReleasesRequest) (connector.ListOntologyReleasesResult, error) {
	return connector.ListOntologyReleasesResult{}, nil
}

func (m *parityMock) GetOntologyRelease(context.Context, connector.GetOntologyReleaseRequest) (connector.GetOntologyReleaseResult, error) {
	return connector.GetOntologyReleaseResult{}, nil
}

func (m *parityMock) DiffOntologyReleases(context.Context, connector.DiffOntologyReleasesRequest) (connector.DiffOntologyReleasesResult, error) {
	return connector.DiffOntologyReleasesResult{}, nil
}

func (m *parityMock) GetOntologyJob(context.Context, connector.GetOntologyJobRequest) (connector.OntologyJobResult, error) {
	return connector.OntologyJobResult{}, nil
}

func (m *parityMock) ResumeOntologyJob(context.Context, connector.ResumeOntologyJobRequest) (connector.OntologyJobResult, error) {
	return connector.OntologyJobResult{}, nil
}

func (m *parityMock) RefitLensMap(context.Context, connector.RefitLensMapRequest) (connector.RefitLensMapResult, error) {
	return connector.RefitLensMapResult{}, nil
}

func (m *parityMock) ApplyOntologyRollback(context.Context, connector.ApplyOntologyRollbackRequest) (connector.ApplyOntologyRollbackResult, error) {
	return connector.ApplyOntologyRollbackResult{}, nil
}

func (m *parityMock) AcceptOntologyChange(context.Context, connector.AcceptOntologyChangeRequest) (connector.AcceptOntologyChangeResult, error) {
	return connector.AcceptOntologyChangeResult{}, nil
}

func (m *parityMock) ListReviewQueue(context.Context, connector.ListReviewQueueRequest) (connector.ListReviewQueueResult, error) {
	return connector.ListReviewQueueResult{}, nil
}

func (m *parityMock) RuleStatements(context.Context, connector.RuleStatementsRequest) (connector.RuleStatementsResult, error) {
	return connector.RuleStatementsResult{}, nil
}

func (m *parityMock) RevertRuling(context.Context, connector.RevertRulingRequest) (connector.RevertRulingResult, error) {
	return connector.RevertRulingResult{}, nil
}

func (m *parityMock) ListRulings(context.Context, connector.ListRulingsRequest) (connector.ListRulingsResult, error) {
	return connector.ListRulingsResult{}, nil
}

func (m *parityMock) ApplyReviewPolicy(context.Context, connector.ApplyReviewPolicyRequest) (connector.ApplyReviewPolicyResult, error) {
	return connector.ApplyReviewPolicyResult{}, nil
}
