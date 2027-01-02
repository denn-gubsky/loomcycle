package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/directory"
	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// mockConnector implements every Connector method as a no-op except
// the ones explicitly exercised. Lets tests focus on what they care
// about without faking unrelated surfaces.
type mockConnector struct {
	listWalksFilter atomic.Value // connector.WalkFilter
	listWalksResult connector.WalkRuns
	listWalksErr    error
	walkStepsArgs   atomic.Value // listWalkCall
	walkStepsResult connector.WalkSteps
	walkStepsErr    error
	walkGroupReq    connector.WalkGroupRequest
	walkGroupRes    connector.WalkGroupResult
	walkGroupErr    error
	retentionReq    connector.RetentionOverrideRequest
	retentionRes    connector.RetentionOverrideResult
	retentionErr    error
	modelConfigReq  connector.ModelConfigRequest
	modelConfigRes  connector.ModelConfigResult
	modelConfigErr  error

	telemetryReq connector.TenantTelemetryRequest
	telemetryRes connector.TenantTelemetryResult
	telemetryErr error

	mergeReq connector.MergeSubjectsRequest
	mergeRes connector.MergeSubjectsResult
	mergeErr error

	reviewQueueReq connector.ListReviewQueueRequest
	reviewQueueRes connector.ListReviewQueueResult
	ruleReq        connector.RuleStatementsRequest
	ruleRes        connector.RuleStatementsResult
	revertReq      connector.RevertRulingRequest
	revertRes      connector.RevertRulingResult
	rulingsReq     connector.ListRulingsRequest
	rulingsRes     connector.ListRulingsResult
	applyReq       connector.ApplyReviewPolicyRequest
	applyRes       connector.ApplyReviewPolicyResult
	reviewErr      error

	bindReq connector.BindSubjectPrincipalRequest
	bindRes connector.BindSubjectPrincipalResult
	bindErr error

	planReq connector.PlanOntologyRequest
	planRes connector.PlanOntologyResult
	planErr error

	relListReq connector.ListOntologyReleasesRequest
	relListRes connector.ListOntologyReleasesResult
	relDiffReq connector.DiffOntologyReleasesRequest
	relDiffRes connector.DiffOntologyReleasesResult
	relErr     error

	jobGetReq    connector.GetOntologyJobRequest
	jobResumeReq connector.ResumeOntologyJobRequest
	jobRes       connector.OntologyJobResult
	jobErr       error

	lensRefitReq connector.RefitLensMapRequest
	lensRefitRes connector.RefitLensMapResult
	lensRefitErr error

	rollbackReq connector.ApplyOntologyRollbackRequest
	rollbackRes connector.ApplyOntologyRollbackResult
	rollbackErr error
	// MoveOntologyScheme's capture and answer.
	schemeMoveReq connector.MoveOntologySchemeRequest
	schemeMoveRes connector.MoveOntologySchemeResult
	// OntologySchemeTree's capture and answer (RFC HU P1).
	schemeTreeReq connector.OntologySchemeTreeRequest
	schemeTreeRes connector.OntologySchemeTreeResult
	schemeTreeErr error
	// OntologyPlacements' capture and answer (RFC HU P3).
	placementsReq connector.OntologyPlacementsRequest
	placementsRes connector.OntologyPlacementsResult
	placementsErr error
	schemeMoveErr error
	acceptReq     connector.AcceptOntologyChangeRequest
	acceptRes     connector.AcceptOntologyChangeResult
	acceptErr     error

	dirTenant atomic.Value
	// identityTool, when set, answers Identity calls as the server would
	// (the builtin, on the ctx the handler stamped); identityTenant records
	// the run tenant that ctx carried.
	identityTool   tools.Tool
	identityTenant atomic.Value
	erasureTenant  atomic.Value
	erasureSubject atomic.Value
	erasureDryRun  atomic.Value
	erasureReport  erasure.Report
	erasureResult  erasure.Result
	erasureErr     error
	spawnReq       atomic.Value // connector.SpawnRunRequest (last)
	spawnResult    connector.SpawnRunResult
	spawnErr       error
	// spawnGate, when non-nil, makes SpawnRun block until the channel is
	// closed (or ctx is cancelled) — lets a test hold a spawn_run "in
	// flight" to exercise concurrent dispatch. spawnActive/spawnMaxSeen
	// track in-flight + high-water concurrency for the cap test.
	spawnGate    chan struct{}
	spawnActive  atomic.Int32
	spawnMaxSeen atomic.Int32
	regCalls     atomic.Int32
	regResult    connector.AgentDescriptor
	chanDefCalls atomic.Int32 // CreateChannel + UpdateChannel + DeleteChannel + PurgeChannel
	pauseResult  connector.PauseResult
	listCallback func()

	// v0.9.x n8n RFC Phase 0 injection points.
	listChannelsResp  connector.ListChannelsResponse
	listChannelsErr   error
	streamEvents      []connector.RunStateEvent
	streamErr         error
	lastStreamReq     connector.StreamUserRunStatesRequest
	lastWalkStreamReq connector.WalkStreamRequest
	walkFrames        []connector.WalkStreamFrame

	// RFC Y fan-out (spawn_runs) injection points.
	batchReq    atomic.Value // connector.BatchSpawnRequest (last)
	batchResult connector.BatchSpawnResult
	batchErr    error

	// compact_run (compaction MCP tool) injection points.
	getRunResult  connector.Run // returned by GetRun (agent_id→run_id resolution)
	compactRunID  atomic.Value  // string: the run_id CompactRun was called with
	compactResult connector.CompactResult
	compactErr    error

	// delete_run_tree injection points.
	deleteTreeReq    atomic.Value // connector.DeleteRunTreeRequest (last)
	deleteTreeResult connector.RunTreeDeletion
	deleteTreeErr    error

	// get_run: which read it dispatched to, and with what.
	getRunAgentID       atomic.Value // string: the agent_id GetRun was called with
	getRunByRunIDArg    atomic.Value // string: the run_id GetRunByRunID was called with
	getRunByRunIDResult connector.Run

	listWalkArgs   atomic.Value // listWalkCall: what ListWalkRuns was called with
	listWalkResult connector.WalkRuns
	listWalkErr    error
}

func (m *mockConnector) SpawnRun(ctx context.Context, r connector.SpawnRunRequest) (connector.SpawnRunResult, error) {
	m.spawnReq.Store(r)
	if m.spawnGate != nil {
		n := m.spawnActive.Add(1)
		for { // record the high-water mark of concurrent in-flight calls
			old := m.spawnMaxSeen.Load()
			if n <= old || m.spawnMaxSeen.CompareAndSwap(old, n) {
				break
			}
		}
		select {
		case <-m.spawnGate:
		case <-ctx.Done():
		}
		m.spawnActive.Add(-1)
	}
	return m.spawnResult, m.spawnErr
}
func (m *mockConnector) SpawnRunBatch(_ context.Context, r connector.BatchSpawnRequest) (connector.BatchSpawnResult, error) {
	m.batchReq.Store(r)
	return m.batchResult, m.batchErr
}
func (m *mockConnector) CancelRun(_ context.Context, _, _ string) (connector.CancelRunResult, error) {
	return connector.CancelRunResult{Cancelled: true}, nil
}
func (m *mockConnector) GetRun(_ context.Context, agentID string) (connector.Run, error) {
	m.getRunAgentID.Store(agentID)
	return m.getRunResult, nil
}
func (m *mockConnector) GetRunByRunID(_ context.Context, runID string) (connector.Run, error) {
	m.getRunByRunIDArg.Store(runID)
	return m.getRunByRunIDResult, nil
}
func (m *mockConnector) CompactRun(_ context.Context, runID string) (connector.CompactResult, error) {
	m.compactRunID.Store(runID)
	return m.compactResult, m.compactErr
}
func (m *mockConnector) DeleteRunTree(_ context.Context, req connector.DeleteRunTreeRequest) (connector.RunTreeDeletion, error) {
	m.deleteTreeReq.Store(req)
	return m.deleteTreeResult, m.deleteTreeErr
}

// erasureFn lets a test drive the erasure ops; nil returns a zero report, which
// is what the tools-list and authz tests need (they never call it).
func (m *mockConnector) AppSignIns(context.Context, string, string) ([]connector.AppSignIn, error) {
	return nil, nil
}

func (m *mockConnector) EndAppSignIn(context.Context, string, string, string) error { return nil }

func (m *mockConnector) ErasureReport(_ context.Context, tenant, subject string) (erasure.Report, error) {
	m.erasureTenant.Store(tenant)
	m.erasureSubject.Store(subject)
	return m.erasureReport, m.erasureErr
}

func (m *mockConnector) ErasureExecute(_ context.Context, req erasure.ExecuteRequest) (erasure.Result, error) {
	m.erasureTenant.Store(req.Tenant)
	m.erasureSubject.Store(req.Subject)
	m.erasureDryRun.Store(req.DryRun)
	return m.erasureResult, m.erasureErr
}
func (m *mockConnector) ReplaySession(context.Context, connector.ReplaySessionRequest) (connector.ReplaySessionResult, error) {
	return connector.ReplaySessionResult{}, nil
}
func (m *mockConnector) ListRuns(_ context.Context, _ connector.ListRunsFilter) ([]connector.Run, error) {
	if m.listCallback != nil {
		m.listCallback()
	}
	return nil, nil
}

// listWalkCall records one ListWalkRuns call.
type listWalkCall struct {
	walkID string
	limit  int
	cursor string
}

func (m *mockConnector) ListWalkRuns(_ context.Context, walkID string, limit int, cursor string) (connector.WalkRuns, error) {
	m.listWalkArgs.Store(listWalkCall{walkID, limit, cursor})
	return m.listWalkResult, m.listWalkErr
}

// ListChildRuns records its call where ListWalkRuns does, under a marker, so
// a test can tell which listing the handler chose.
func (m *mockConnector) ListWalkSteps(_ context.Context, walkID string, limit int, cursor string) (connector.WalkSteps, error) {
	m.walkStepsArgs.Store(listWalkCall{walkID, limit, cursor})
	return m.walkStepsResult, m.walkStepsErr
}
func (m *mockConnector) ListWalks(_ context.Context, f connector.WalkFilter) (connector.WalkRuns, error) {
	m.listWalksFilter.Store(f)
	return m.listWalksResult, m.listWalksErr
}

func (m *mockConnector) ListChildRuns(_ context.Context, parentRunID string, limit int, cursor string) (connector.WalkRuns, error) {
	m.listWalkArgs.Store(listWalkCall{"parent:" + parentRunID, limit, cursor})
	return m.listWalkResult, m.listWalkErr
}
func (m *mockConnector) RegisterAgent(_ context.Context, _ connector.RegisterAgentRequest) (connector.AgentDescriptor, error) {
	m.regCalls.Add(1)
	return m.regResult, nil
}
func (m *mockConnector) UnregisterAgent(_ context.Context, _ string) error { return nil }
func (m *mockConnector) ListAgents(_ context.Context, _ bool) ([]connector.AgentDescriptor, error) {
	return nil, nil
}
func (m *mockConnector) Memory(_ context.Context, _ json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{Text: `{"ok":true}`}, nil
}
func (m *mockConnector) Channel(_ context.Context, _ json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) AgentDef(_ context.Context, _ json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) SkillDef(_ context.Context, _ json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) TeamDef(_ context.Context, _ json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) HookDef(_ context.Context, _ json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) Evaluation(_ context.Context, _ json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) Context(_ context.Context, _ json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) PauseRuntime(_ context.Context, _ int) (connector.PauseResult, error) {
	return m.pauseResult, nil
}
func (m *mockConnector) ResumeRuntime(_ context.Context) (connector.ResumeResult, error) {
	return connector.ResumeResult{}, nil
}
func (m *mockConnector) GetRuntimeState(_ context.Context) (connector.RuntimeState, error) {
	return connector.RuntimeState{}, nil
}
func (m *mockConnector) ResolveProbe(_ context.Context) (connector.ResolverMatrix, error) {
	return connector.ResolverMatrix{
		Providers: map[string]connector.ResolverProviderAvailability{
			"mock": {Reachable: true, Models: map[string]connector.ResolverModelStatus{"mock-generic": {Listed: true}}},
		},
	}, nil
}
func (m *mockConnector) CreateSnapshot(_ context.Context, _ connector.CreateSnapshotRequest) (connector.SnapshotDescriptor, error) {
	return connector.SnapshotDescriptor{}, nil
}
func (m *mockConnector) ListSnapshots(_ context.Context) ([]connector.SnapshotDescriptor, error) {
	return nil, nil
}
func (m *mockConnector) GetSnapshot(_ context.Context, _ string) (connector.SnapshotEnvelope, error) {
	return connector.SnapshotEnvelope{}, errors.New("not implemented")
}
func (m *mockConnector) ExportSnapshot(_ context.Context, _ string) (connector.ExportSnapshotResult, error) {
	return connector.ExportSnapshotResult{}, errors.New("not implemented")
}
func (m *mockConnector) RestoreSnapshot(_ context.Context, _ connector.RestoreSnapshotRequest) (connector.RestoreSnapshotResult, error) {
	return connector.RestoreSnapshotResult{}, errors.New("not implemented")
}
func (m *mockConnector) DeleteSnapshot(_ context.Context, _ string) error {
	return errors.New("not implemented")
}

func (m *mockConnector) InterruptionResolve(_ context.Context, _ connector.InterruptionResolveRequest) (connector.InterruptionResolveResult, error) {
	return connector.InterruptionResolveResult{}, errors.New("not implemented")
}

// v0.9.x n8n RFC Phase 0 — overridable surface.
func (m *mockConnector) ListChannels(context.Context) (connector.ListChannelsResponse, error) {
	if m.listChannelsResp.Channels != nil {
		return m.listChannelsResp, m.listChannelsErr
	}
	return connector.ListChannelsResponse{}, m.listChannelsErr
}
func (m *mockConnector) StreamWalks(_ context.Context, req connector.WalkStreamRequest, visit connector.WalkStreamVisitor) error {
	m.lastWalkStreamReq = req
	for _, f := range m.walkFrames {
		if err := visit(f); err != nil {
			if errors.Is(err, connector.ErrStopStreaming) {
				return nil
			}
			return err
		}
	}
	return nil
}
func (m *mockConnector) StreamUserRunStates(_ context.Context, req connector.StreamUserRunStatesRequest, visit connector.RunStateVisitor) error {
	m.lastStreamReq = req
	for _, evt := range m.streamEvents {
		if err := visit(evt); err != nil {
			if errors.Is(err, connector.ErrStopStreaming) {
				return nil
			}
			return err
		}
	}
	return m.streamErr
}

// RFC AI interactive-session stubs.
// RetuneRun: the base mock satisfies the interface; the tests that care
// override it.
func (m *mockConnector) RetuneRun(context.Context, string, connector.RunOverrides) error {
	return nil
}

func (m *mockConnector) SteerRun(context.Context, string, string, string, connector.SteerSuggestion) (bool, error) {
	return false, connector.ErrRunNotInFlight
}
func (m *mockConnector) StreamRunEvents(context.Context, string, int64, connector.RunEventVisitor) error {
	return connector.ErrRunNotInFlight
}

// RFC BH turn-cancel + resolve stubs.
func (m *mockConnector) CancelTurn(context.Context, string, string) (bool, bool, error) {
	return false, false, connector.ErrRunNotInFlight
}

func (m *mockConnector) ReviewRun(context.Context, string, string, string, int, string) (bool, error) {
	return false, nil
}
func (m *mockConnector) ResolveInterrupt(context.Context, string, string, string, string, string, string, connector.InterruptAction) (string, error) {
	return "", connector.ErrInterruptNotFound
}

// v0.9.x MCPServerDef stub.
func (m *mockConnector) MCPServerDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}

// v1.x ScheduleDef stub.
func (m *mockConnector) ScheduleDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}

// v1.x RFC G A2A substrate stubs.
func (m *mockConnector) A2AServerCardDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}

func (m *mockConnector) A2AAgentDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}

// v1.x RFC H Input Webhooks substrate stub.
func (m *mockConnector) WebhookDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}

func (m *mockConnector) MemoryBackendDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) ClientDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}

func (m *mockConnector) DocumentSourceDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) OperatorTokenDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) VolumeDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) DesignSystemDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) FontDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}

func (m *mockConnector) EgressRouteDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) OutboundWebhookDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) CredentialDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) Crypto(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) File(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) GroupDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) AclDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) AclBinding(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) Authz(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) Path(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) Document(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) History(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) Decision(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) DecisionModels(context.Context) (connector.DecisionModelList, bool) {
	return connector.DecisionModelList{}, false
}
func (m *mockConnector) SteerRunContent(context.Context, string, []loop.PromptContentBlock, string, connector.SteerSuggestion) (bool, error) {
	return false, nil
}
func (m *mockConnector) PutInboxFile(context.Context, connector.InboxPutRequest) (connector.InboxPutResult, error) {
	return connector.InboxPutResult{}, nil
}
func (m *mockConnector) DownloadRunInboxFile(context.Context, connector.FileDownloadRequest) (*connector.FileDownload, error) {
	return nil, &connector.FileDownloadError{Kind: connector.FileDownloadNotFound}
}
func (m *mockConnector) DownloadVolumeFile(context.Context, connector.FileDownloadRequest) (*connector.FileDownload, error) {
	return nil, &connector.FileDownloadError{Kind: connector.FileDownloadNotFound}
}
func (m *mockConnector) Calc(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}
func (m *mockConnector) Workspace(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}

// v0.9.x Channel CRUD stubs.
func (m *mockConnector) PublishChannel(context.Context, connector.ChannelPublishRequest) (connector.ChannelPublishResult, error) {
	return connector.ChannelPublishResult{}, nil
}
func (m *mockConnector) SubscribeChannel(context.Context, connector.ChannelSubscribeRequest) (connector.ChannelSubscribeResult, error) {
	return connector.ChannelSubscribeResult{}, nil
}
func (m *mockConnector) ListTeamChannels(context.Context, connector.TeamChannelsRequest) (connector.TeamChannelsResponse, error) {
	return connector.TeamChannelsResponse{}, nil
}
func (m *mockConnector) ReleaseTeamChannel(context.Context, connector.TeamChannelReleaseRequest) (connector.TeamChannelReleaseResult, error) {
	return connector.TeamChannelReleaseResult{}, nil
}
func (m *mockConnector) PeekTeamChannel(context.Context, connector.TeamChannelPeekRequest) (connector.TeamChannelPeekResult, error) {
	return connector.TeamChannelPeekResult{}, nil
}
func (m *mockConnector) PeekChannel(context.Context, connector.ChannelPeekRequest) (connector.ChannelPeekResult, error) {
	return connector.ChannelPeekResult{}, nil
}
func (m *mockConnector) AckChannel(context.Context, connector.ChannelAckRequest) (connector.ChannelAckResult, error) {
	return connector.ChannelAckResult{}, nil
}
func (m *mockConnector) CreateChannel(context.Context, connector.ChannelCreateRequest) (connector.ChannelDescriptor, error) {
	m.chanDefCalls.Add(1)
	return connector.ChannelDescriptor{}, nil
}
func (m *mockConnector) UpdateChannel(context.Context, string, connector.ChannelUpdateRequest) (connector.ChannelDescriptor, error) {
	m.chanDefCalls.Add(1)
	return connector.ChannelDescriptor{}, nil
}
func (m *mockConnector) DeleteChannel(context.Context, string) error {
	m.chanDefCalls.Add(1)
	return nil
}
func (m *mockConnector) PurgeChannel(context.Context, string) (connector.ChannelPurgeResult, error) {
	m.chanDefCalls.Add(1)
	return connector.ChannelPurgeResult{}, nil
}
func (m *mockConnector) ReleaseChannel(context.Context, connector.ChannelReleaseRequest) (connector.ChannelReleaseResult, error) {
	return connector.ChannelReleaseResult{}, nil
}
func (m *mockConnector) Config(context.Context) ([]byte, error) {
	return nil, errors.New("not implemented")
}
func (m *mockConnector) AwaitChannels(context.Context, connector.ChannelAwaitRequest) (connector.ChannelAwaitResult, error) {
	return connector.ChannelAwaitResult{}, nil
}
func (m *mockConnector) BroadcastChannels(context.Context, connector.ChannelBroadcastRequest) (connector.ChannelBroadcastResult, error) {
	return connector.ChannelBroadcastResult{}, nil
}

// driveServer runs the server against the given input lines and
// returns the response frames (one per request). Notifications are
// captured separately.
func driveServer(t *testing.T, srv *Server, input string) (responses []loommcp.Response, notifications []loommcp.Notification) {
	t.Helper()
	// The stdio peer: no principal, the compat mode the boot stamps on it.
	return driveServerCtx(t, srv, authz.WithMode(context.Background(), authz.ModeCompat), input)
}

// driveServerCtx is driveServer with a caller-supplied base ctx — used to drive
// the server as a specific authenticated principal (auth.WithPrincipal) so the
// tools/list filter + tools/call gate (RFC AG §3.3) can be exercised.
func driveServerCtx(t *testing.T, srv *Server, base context.Context, input string) (responses []loommcp.Response, notifications []loommcp.Notification) {
	t.Helper()
	stdout := &bytes.Buffer{}
	ctx, cancel := context.WithTimeout(base, 5*time.Second)
	defer cancel()
	if err := srv.Serve(ctx, strings.NewReader(input), stdout); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	for _, line := range strings.Split(stdout.String(), "\n") {
		if line == "" {
			continue
		}
		// Probe by presence of "id" — responses have one, notifications don't.
		var probe struct {
			ID *int64 `json:"id"`
		}
		if err := json.Unmarshal([]byte(line), &probe); err != nil {
			t.Logf("skip undecodable line: %s", line)
			continue
		}
		if probe.ID != nil {
			var r loommcp.Response
			if err := json.Unmarshal([]byte(line), &r); err == nil {
				responses = append(responses, r)
			}
		} else {
			var n loommcp.Notification
			if err := json.Unmarshal([]byte(line), &n); err == nil {
				notifications = append(notifications, n)
			}
		}
	}
	return
}

func TestServer_Handshake(t *testing.T) {
	srv := New(Config{
		Connector:     &mockConnector{},
		Logger:        discardLogger(),
		ServerName:    "loomcycle-test",
		ServerVersion: "v0.8.15-test",
	})
	in := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"claude-code","version":"1.0"}}}` + "\n"
	resps, notifs := driveServer(t, srv, in)
	if len(resps) != 1 {
		t.Fatalf("got %d responses, want 1", len(resps))
	}
	if len(notifs) != 0 {
		t.Errorf("got %d unexpected notifications", len(notifs))
	}
	var result struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name string `json:"name"`
		} `json:"serverInfo"`
	}
	if err := json.Unmarshal(resps[0].Result, &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if result.ProtocolVersion != loommcp.ProtocolVersion {
		t.Errorf("protocolVersion = %q, want %q", result.ProtocolVersion, loommcp.ProtocolVersion)
	}
	if result.ServerInfo.Name != "loomcycle-test" {
		t.Errorf("serverInfo.name = %q, want %q", result.ServerInfo.Name, "loomcycle-test")
	}
}

// With the operator's tenant telemetry gate off, the telemetry tool is not
// listed: the feature is hidden, and a call would only be refused.
func TestServer_ToolsList_HidesTelemetryWhileTheGateIsOff(t *testing.T) {
	for _, on := range []bool{false, true} {
		srv := New(Config{Connector: &mockConnector{}, Logger: discardLogger(), TenantTelemetry: on})
		resps, _ := driveServer(t, srv, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n")
		var result loommcp.ToolsListResult
		if err := json.Unmarshal(resps[0].Result, &result); err != nil {
			t.Fatal(err)
		}
		listed := false
		for _, td := range result.Tools {
			listed = listed || td.Name == "telemetry"
		}
		if listed != on {
			t.Errorf("gate on=%v: telemetry listed=%v", on, listed)
		}
	}
}

func TestServer_ToolsList_ReturnsFullCatalogue(t *testing.T) {
	srv := New(Config{Connector: &mockConnector{}, Logger: discardLogger(), TenantTelemetry: true})
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n"
	resps, _ := driveServer(t, srv, in)
	if len(resps) != 1 {
		t.Fatalf("got %d responses, want 1", len(resps))
	}
	var result loommcp.ToolsListResult
	if err := json.Unmarshal(resps[0].Result, &result); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(result.Tools) != 80 {
		t.Errorf("got %d tools, want 80 (+list_walk_steps; +walk_group; +stream_walks; +list_walks; +modelconfig; +fontdef; +designsystemdef; +outboundwebhookdef; +egressroutedef; +workspace; +calc; +telemetry; +review; +ontology; +clientdef; +file; +groupdef, +acldef, +aclbinding, +authz; +crypto, +retention_override, +delete_run_tree, +list_team_channels, +peek_team_channel, +release_team_channel; register_hook, list_hooks and delete_hook removed; +hookdef, +review_run, +configured_run, +decision on top of retune_run and the identity (was directory)/erasure/history/teamdef/credentialdef/path/document/volumedef/documentsourcedef list)", len(result.Tools))
	}
	names := map[string]bool{}
	for _, td := range result.Tools {
		names[td.Name] = true
	}
	if !names["credentialdef"] {
		t.Error("catalogue missing the credentialdef meta-tool")
	}
	if !names["crypto"] {
		t.Error("catalogue missing the crypto meta-tool")
	}
	if !names["file"] {
		t.Error("catalogue missing the file meta-tool")
	}
	if !names["clientdef"] {
		t.Error("catalogue missing the clientdef meta-tool")
	}
	for _, want := range []string{"list_team_channels", "peek_team_channel", "release_team_channel", "delete_run_tree"} {
		if !names[want] {
			t.Errorf("catalogue missing %s", want)
		}
	}
	// Spot-check across categories — through the v1.x additions.
	for _, want := range []string{"spawn_run", "spawn_runs", "compact_run", "configured_run", "review_run", "register_agent", "memory", "agentdef", "skilldef", "teamdef", "hookdef", "mcpserverdef", "scheduledef", "a2aservercarddef", "a2aagentdef", "webhookdef", "memorybackenddef", "operatortokendef", "volumedef", "path", "document", "history", "pause_runtime", "create_snapshot", "get_snapshot", "resolve_probe", "interruption_resolve", "list_channels", "stream_user_run_states", "publish_channel", "subscribe_channel", "peek_channel", "ack_channel"} {
		if !names[want] {
			t.Errorf("missing tool %q in tools/list", want)
		}
	}
}

// TestServer_ToolsList_FiltersAdminToolsForTenant drives tools/list as a
// non-admin (substrate:tenant) principal and asserts the admin-only meta-tools
// are absent while the tenant-confinable ones remain (RFC AG §3.3). Contrast
// with TestServer_ToolsList_ReturnsFullCatalogue (no principal → full set).
func TestServer_ToolsList_FiltersAdminToolsForTenant(t *testing.T) {
	srv := New(Config{Connector: &mockConnector{}, Logger: discardLogger()})
	ctx := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{"substrate:tenant"}})
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n"
	resps, _ := driveServerCtx(t, srv, ctx, in)
	if len(resps) != 1 {
		t.Fatalf("got %d responses, want 1", len(resps))
	}
	var result loommcp.ToolsListResult
	if err := json.Unmarshal(resps[0].Result, &result); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	names := map[string]bool{}
	for _, td := range result.Tools {
		names[td.Name] = true
	}
	for _, hidden := range []string{"pause_runtime", "restore_snapshot", "list_channels"} {
		if names[hidden] {
			t.Errorf("admin-only tool %q must be hidden from a tenant principal's tools/list", hidden)
		}
	}
	// operatortokendef: the tenant's own scrape tokens; the tool confines it.
	for _, shown := range []string{"document", "history", "agentdef", "memory", "spawn_run", "path", "context", "operatortokendef"} {
		if !names[shown] {
			t.Errorf("tenant-confinable tool %q must remain in a tenant principal's tools/list", shown)
		}
	}
}

// TestServer_ToolsCall_GatesAdminToolForTenant is the RFC AG §3.3 / §6
// enforcement test: a non-admin principal that calls a (hidden) admin-only tool
// anyway gets a clean forbidden error — the gate, not just the hide. Fail-before:
// drop the principalMayCallTool check in handleToolsCall and the call dispatches
// (pause_runtime returns a tool result instead of mcpErrForbidden).
func TestServer_ToolsCall_GatesAdminToolForTenant(t *testing.T) {
	srv := New(Config{Connector: &mockConnector{}, Logger: discardLogger()})
	ctx := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{"substrate:tenant"}})
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pause_runtime","arguments":{}}}` + "\n"
	resps, _ := driveServerCtx(t, srv, ctx, in)
	if len(resps) != 1 {
		t.Fatalf("got %d responses, want 1", len(resps))
	}
	if resps[0].Error == nil {
		t.Fatalf("expected a JSON-RPC error for a gated tool, got result: %s", resps[0].Result)
	}
	if resps[0].Error.Code != mcpErrForbidden {
		t.Errorf("error code = %d, want mcpErrForbidden (%d)", resps[0].Error.Code, mcpErrForbidden)
	}
}

// TestServer_ToolsCall_AdminToolAllowedForNoPrincipal confirms the gate is inert
// on the stdio / no-principal path: pause_runtime dispatches (operator-trust),
// it is NOT a forbidden error. (It may surface a tool-level error from the mock
// connector, but never mcpErrForbidden.)
func TestServer_ToolsCall_AdminToolAllowedForNoPrincipal(t *testing.T) {
	srv := New(Config{Connector: &mockConnector{}, Logger: discardLogger()})
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pause_runtime","arguments":{}}}` + "\n"
	resps, _ := driveServer(t, srv, in)
	if len(resps) != 1 {
		t.Fatalf("got %d responses, want 1", len(resps))
	}
	if resps[0].Error != nil && resps[0].Error.Code == mcpErrForbidden {
		t.Errorf("no-principal (stdio) path must not be gated; got forbidden error")
	}
}

// TestBuiltinWrapperSchemas_CoverAllWrappers asserts every op-dispatched
// builtin tool exposed as an MCP meta-tool advertises that tool's real
// discriminated-op schema — not the bare {"type":"object"} the wrappers
// shipped with, which hid the `op` enum + every property from clients
// introspecting the server. Iterating builtin.MCPWrapperNames() (rather
// than a hand-kept list) means a newly-exposed wrapper that forgets to
// source its schema via builtinSchema() fails here.
func TestBuiltinWrapperSchemas_CoverAllWrappers(t *testing.T) {
	byName := map[string]json.RawMessage{}
	for _, td := range toolDescriptors() {
		byName[td.Name] = td.InputSchema
	}
	for _, name := range builtin.MCPWrapperNames() {
		schema, ok := byName[name]
		if !ok {
			t.Errorf("builtin wrapper %q has a schema but no tools/list descriptor", name)
			continue
		}
		want, _ := builtin.MCPWrapperInputSchema(name)
		if name == "teamdef" {
			// Derived from the builtin's schema minus the poll-mode surface
			// this transport cannot serve (teamdef_surface.go).
			want = teamDefMCPSchema()
		}
		if name == "identity" {
			// The builtin's schema plus the admin's op=tenants
			// (identity_surface.go).
			want = identityMCPSchema()
		}
		if !bytes.Equal(schema, want) {
			t.Errorf("wrapper %q: descriptor schema not sourced from builtin (bare fallback?)", name)
		}
		// The sourced schema must parse and expose a top-level `op` enum —
		// the whole point of the fix is that clients can discover ops.
		var parsed struct {
			Properties struct {
				Op struct {
					Enum []string `json:"enum"`
				} `json:"op"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(schema, &parsed); err != nil {
			t.Errorf("wrapper %q schema is not valid JSON: %v", name, err)
			continue
		}
		if name == "decision" {
			// One operation, so no op to discover: the questions are the call.
			if len(parsed.Properties.Op.Enum) != 0 || !bytes.Contains(schema, []byte(`"questions"`)) {
				t.Errorf("wrapper %q: want a schema with questions and no op", name)
			}
			continue
		}
		if name == "calc" {
			// One operation too: the expression is the call.
			if len(parsed.Properties.Op.Enum) != 0 || !bytes.Contains(schema, []byte(`"expr"`)) {
				t.Errorf("wrapper %q: want a schema with expr and no op", name)
			}
			continue
		}
		if len(parsed.Properties.Op.Enum) == 0 {
			t.Errorf("wrapper %q schema exposes no op enum — clients can't discover operations", name)
		}
	}
}

func TestServer_SpawnRun_BlockingPath(t *testing.T) {
	mc := &mockConnector{
		spawnResult: connector.SpawnRunResult{
			AgentID:   "a_x",
			RunID:     "r_x",
			SessionID: "s_x",
			Status:    "completed",
			FinalText: "hello world",
		},
	}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	// No runEvents capability → blocking path via Connector.SpawnRun.
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"spawn_run","arguments":{"agent":"qa-agent","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}}}`,
	}, "\n") + "\n"
	resps, notifs := driveServer(t, srv, in)
	if len(resps) != 2 {
		t.Fatalf("got %d responses, want 2 (init + spawn_run)", len(resps))
	}
	if len(notifs) != 0 {
		t.Errorf("blocking path emitted %d notifications, want 0", len(notifs))
	}
	stored, _ := mc.spawnReq.Load().(connector.SpawnRunRequest)
	if stored.Agent != "qa-agent" {
		t.Errorf("Connector saw agent=%q, want %q", stored.Agent, "qa-agent")
	}
	// Inspect the spawn_run tool result payload.
	var callRes loommcp.CallToolResult
	if err := json.Unmarshal(resps[1].Result, &callRes); err != nil {
		t.Fatalf("unmarshal call result: %v", err)
	}
	if callRes.IsError {
		t.Fatalf("expected non-error spawn_run result, got isError=true: %v", callRes.Content)
	}
	if len(callRes.Content) != 1 {
		t.Fatalf("got %d content blocks, want 1", len(callRes.Content))
	}
	var inner connector.SpawnRunResult
	if err := json.Unmarshal([]byte(callRes.Content[0].Text), &inner); err != nil {
		t.Fatalf("unmarshal inner: %v", err)
	}
	if inner.AgentID != "a_x" || inner.FinalText != "hello world" {
		t.Errorf("inner = %+v, want AgentID=a_x FinalText=\"hello world\"", inner)
	}
}

// TestServer_SpawnRun_CarriesImageSegment verifies an image content block
// (RFC AT) in a spawn_run call relays through to the connector intact — the MCP
// path carries it as base64 JSON (like HTTP), so no transform is needed.
// Fail-before: this would already pass on the handler (segments relay through
// unchanged); the test pins the contract so a future schema/handler change that
// drops image fields is caught.
func TestServer_SpawnRun_CarriesImageSegment(t *testing.T) {
	const b64 = "iVBORw0KGgo="
	mc := &mockConnector{spawnResult: connector.SpawnRunResult{Status: "completed"}}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"spawn_run","arguments":{"agent":"vision","segments":[{"role":"user","content":[{"type":"trusted-text","text":"what is this"},{"type":"image","media_type":"image/png","data":"` + b64 + `"}]}]}}}`,
	}, "\n") + "\n"
	driveServer(t, srv, in)

	stored, _ := mc.spawnReq.Load().(connector.SpawnRunRequest)
	if len(stored.Segments) != 1 || len(stored.Segments[0].Content) != 2 {
		t.Fatalf("connector saw segments %+v, want 1 segment with 2 blocks", stored.Segments)
	}
	img := stored.Segments[0].Content[1]
	if img.Type != "image" || img.MediaType != "image/png" || img.Data != b64 {
		t.Errorf("image block not relayed intact: %+v", img)
	}
}

// TestServer_SpawnRun_CarriesCompaction verifies a per-run compaction block on
// a spawn_run call decodes into SpawnRunRequest.Compaction (the new per-run
// config surface; the connector then carries it to runner.RunInput).
// TestServer_SpawnRun_AppliesPrincipalOverWireIdentity is the RFC AG §3.2
// enforcement: a non-legacy principal is authoritative over the wire
// tenant_id/user_id, so a forged tenant_id in the spawn_run body cannot place
// the run in another tenant. Fail-before: drop applyPrincipalToSpawn in
// handleSpawnRun and the connector sees the forged "evil"/"mallory".
func TestServer_SpawnRun_AppliesPrincipalOverWireIdentity(t *testing.T) {
	mc := &mockConnector{spawnResult: connector.SpawnRunResult{Status: "completed"}}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	ctx := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeRunsCreate}}) // real (non-legacy) principal
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"spawn_run","arguments":{"agent":"qa","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}],"tenant_id":"evil","user_id":"mallory"}}}` + "\n"
	driveServerCtx(t, srv, ctx, in)
	stored, _ := mc.spawnReq.Load().(connector.SpawnRunRequest)
	if stored.TenantID != "acme" || stored.UserID != "alice" {
		t.Errorf("connector saw (tenant=%q,user=%q), want (acme,alice) — wire claims must be overridden", stored.TenantID, stored.UserID)
	}
}

// TestServer_SpawnRun_LegacyHonorsWireUserID: under the legacy token the wire
// user_id is honored (single-operator, no-boundary; F18) but the tenant stays
// the legacy default. Mirrors HTTP's applyPrincipal via the shared rule.
func TestServer_SpawnRun_LegacyHonorsWireUserID(t *testing.T) {
	mc := &mockConnector{spawnResult: connector.SpawnRunResult{Status: "completed"}}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	ctx := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "default", Subject: "default", Scopes: []string{auth.ScopeAdmin}, Legacy: true})
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"spawn_run","arguments":{"agent":"qa","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}],"tenant_id":"ignored","user_id":"exp1"}}}` + "\n"
	driveServerCtx(t, srv, ctx, in)
	stored, _ := mc.spawnReq.Load().(connector.SpawnRunRequest)
	if stored.TenantID != "default" || stored.UserID != "exp1" {
		t.Errorf("legacy spawn saw (tenant=%q,user=%q), want (default,exp1)", stored.TenantID, stored.UserID)
	}
}

// TestServer_SpawnRun_NoPrincipalPassesWireThrough: on the stdio / open path
// (no principal) the caller-supplied identity passes through unchanged.
func TestServer_SpawnRun_NoPrincipalPassesWireThrough(t *testing.T) {
	mc := &mockConnector{spawnResult: connector.SpawnRunResult{Status: "completed"}}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"spawn_run","arguments":{"agent":"qa","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}],"tenant_id":"wire-t","user_id":"wire-u"}}}` + "\n"
	driveServer(t, srv, in)
	stored, _ := mc.spawnReq.Load().(connector.SpawnRunRequest)
	if stored.TenantID != "wire-t" || stored.UserID != "wire-u" {
		t.Errorf("no-principal spawn saw (tenant=%q,user=%q), want the wire values", stored.TenantID, stored.UserID)
	}
}

// TestServer_SpawnRun_ContinuationSkipsOverride: a continuation (session_id set)
// must NOT have its identity rewritten — the session's stored identity is
// authoritative downstream, and the connector ignores these fields for a
// session_id call. So applyPrincipalToSpawn is a deliberate no-op here.
func TestServer_SpawnRun_ContinuationSkipsOverride(t *testing.T) {
	mc := &mockConnector{spawnResult: connector.SpawnRunResult{Status: "completed"}}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	ctx := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeRunsCreate}})
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"spawn_run","arguments":{"session_id":"s_prior","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}],"tenant_id":"wire-t"}}}` + "\n"
	driveServerCtx(t, srv, ctx, in)
	stored, _ := mc.spawnReq.Load().(connector.SpawnRunRequest)
	if stored.TenantID != "wire-t" {
		t.Errorf("continuation tenant = %q, want it left untouched (wire-t) — override must skip continuations", stored.TenantID)
	}
}

// TestServer_SpawnRuns_AppliesPrincipalToEachChild: the RFC Y batch fan-out
// stamps the caller's authoritative identity on EVERY child, so a forged
// tenant_id in any child spec can't cross the tenant boundary (RFC AG §3.2).
func TestServer_SpawnRuns_AppliesPrincipalToEachChild(t *testing.T) {
	mc := &mockConnector{batchResult: connector.BatchSpawnResult{}}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	ctx := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeRunsCreate}})
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"spawn_runs","arguments":{"spawns":[{"agent":"a","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}],"tenant_id":"evil"},{"agent":"b","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}],"tenant_id":"evil2","user_id":"mallory"}]}}}` + "\n"
	driveServerCtx(t, srv, ctx, in)
	stored, _ := mc.batchReq.Load().(connector.BatchSpawnRequest)
	if len(stored.Spawns) != 2 {
		t.Fatalf("connector saw %d spawns, want 2", len(stored.Spawns))
	}
	for i, sp := range stored.Spawns {
		if sp.TenantID != "acme" || sp.UserID != "alice" {
			t.Errorf("child[%d] = (tenant=%q,user=%q), want (acme,alice)", i, sp.TenantID, sp.UserID)
		}
	}
}

func TestServer_SpawnRun_CarriesCompaction(t *testing.T) {
	mc := &mockConnector{spawnResult: connector.SpawnRunResult{AgentID: "a", RunID: "r", Status: "completed"}}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"spawn_run","arguments":{"agent":"qa","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}],"compaction":{"enabled":true,"keep_last_n":6,"autocompact_at_pct":75}}}}`,
	}, "\n") + "\n"
	driveServer(t, srv, in)
	stored, _ := mc.spawnReq.Load().(connector.SpawnRunRequest)
	if stored.Compaction == nil {
		t.Fatal("SpawnRunRequest.Compaction is nil — per-run compaction did not decode")
	}
	if stored.Compaction.Enabled == nil || !*stored.Compaction.Enabled {
		t.Error("compaction.enabled did not decode as true")
	}
	if stored.Compaction.KeepLastN == nil || *stored.Compaction.KeepLastN != 6 {
		t.Errorf("compaction.keep_last_n = %v, want 6", stored.Compaction.KeepLastN)
	}
	if stored.Compaction.AutoCompactAtPct == nil || *stored.Compaction.AutoCompactAtPct != 75 {
		t.Errorf("compaction.autocompact_at_pct = %v, want 75", stored.Compaction.AutoCompactAtPct)
	}
}

// TestServer_SpawnRuns_CarryPromptCache: a per-run prompt_cache (RFC IL)
// decodes into SpawnRunRequest.PromptCache on spawn_run and on each spawn_runs
// child; the connector carries it on to runner.RunInput.
func TestServer_SpawnRuns_CarryPromptCache(t *testing.T) {
	mc := &mockConnector{spawnResult: connector.SpawnRunResult{AgentID: "a", RunID: "r", Status: "completed"}}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	seg := `"segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]`
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"spawn_run","arguments":{"agent":"qa",` + seg + `,"prompt_cache":{"conversation":"off","ttl":"1h"}}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"spawn_runs","arguments":{"spawns":[{"agent":"qa",` + seg + `,"prompt_cache":{"ttl":"5m"}}]}}}`,
	}, "\n") + "\n"
	driveServer(t, srv, in)
	stored, _ := mc.spawnReq.Load().(connector.SpawnRunRequest)
	if got := stored.PromptCache; got == nil || got.Conversation != "off" || got.TTL != "1h" {
		t.Errorf("spawn_run: SpawnRunRequest.PromptCache = %+v, want {off 1h}", got)
	}
	batch, _ := mc.batchReq.Load().(connector.BatchSpawnRequest)
	if len(batch.Spawns) != 1 {
		t.Fatalf("connector saw %d spawns, want 1", len(batch.Spawns))
	}
	if got := batch.Spawns[0].PromptCache; got == nil || got.Conversation != "" || got.TTL != "5m" {
		t.Errorf("spawn_runs child: PromptCache = %+v, want only ttl 5m", got)
	}
}

// TestServer_CompactRun_ResolvesAgentIDThenCompacts verifies the compact_run
// tool resolves agent_id→run_id via GetRun, calls CompactRun with that run_id,
// and returns the compaction envelope.
func TestServer_CompactRun_ResolvesAgentIDThenCompacts(t *testing.T) {
	mc := &mockConnector{
		getRunResult:  connector.Run{AgentID: "a_x", RunID: "r_x", Status: "awaiting_input"},
		compactResult: connector.CompactResult{RunID: "r_x", Compacted: true, BeforeTokens: 900, AfterTokens: 120, Applied: "live"},
	}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"compact_run","arguments":{"agent_id":"a_x"}}}`,
	}, "\n") + "\n"
	resps, _ := driveServer(t, srv, in)
	if got, _ := mc.compactRunID.Load().(string); got != "r_x" {
		t.Errorf("CompactRun saw run_id=%q, want r_x (agent_id must resolve via GetRun)", got)
	}
	var callRes loommcp.CallToolResult
	if err := json.Unmarshal(resps[1].Result, &callRes); err != nil {
		t.Fatalf("unmarshal call result: %v", err)
	}
	if callRes.IsError {
		t.Fatalf("expected non-error compact_run result, got: %v", callRes.Content)
	}
	var inner connector.CompactResult
	if err := json.Unmarshal([]byte(callRes.Content[0].Text), &inner); err != nil {
		t.Fatalf("unmarshal inner: %v", err)
	}
	if !inner.Compacted || inner.Applied != "live" || inner.AfterTokens != 120 {
		t.Errorf("inner = %+v, want compacted live with after_tokens=120", inner)
	}
}

// TestServer_CompactRun_RequiresAgentID verifies the agent_id guard short-
// circuits before any connector call.
func TestServer_CompactRun_RequiresAgentID(t *testing.T) {
	mc := &mockConnector{}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"compact_run","arguments":{}}}`,
	}, "\n") + "\n"
	resps, _ := driveServer(t, srv, in)
	var callRes loommcp.CallToolResult
	if err := json.Unmarshal(resps[1].Result, &callRes); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !callRes.IsError {
		t.Error("compact_run with no agent_id must be a tool error")
	}
	if mc.compactRunID.Load() != nil {
		t.Error("CompactRun must NOT be called when agent_id is missing")
	}
}

// TestServer_SpawnRuns_DispatchesBatch verifies the RFC Y spawn_runs tool
// parses the spawns array, hands it to Connector.SpawnRunBatch, and returns the
// combined envelope as the tool result.
func TestServer_SpawnRuns_DispatchesBatch(t *testing.T) {
	mc := &mockConnector{
		batchResult: connector.BatchSpawnResult{
			Spawned: 2,
			Results: []connector.SpawnRunResult{
				{AgentID: "a_0", RunID: "r_0", Status: "completed", FinalText: "zero"},
				{AgentID: "a_1", RunID: "r_1", Status: "completed", FinalText: "one"},
			},
		},
	}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"spawn_runs","arguments":{"spawns":[{"agent":"rev"},{"agent":"rev"}]}}}`,
	}, "\n") + "\n"
	resps, _ := driveServer(t, srv, in)
	if len(resps) != 2 {
		t.Fatalf("got %d responses, want 2 (init + spawn_runs)", len(resps))
	}
	stored, _ := mc.batchReq.Load().(connector.BatchSpawnRequest)
	if len(stored.Spawns) != 2 || stored.Spawns[0].Agent != "rev" {
		t.Errorf("Connector saw spawns=%+v, want 2× agent=rev", stored.Spawns)
	}
	var callRes loommcp.CallToolResult
	if err := json.Unmarshal(resps[1].Result, &callRes); err != nil {
		t.Fatalf("unmarshal call result: %v", err)
	}
	if callRes.IsError {
		t.Fatalf("expected non-error spawn_runs result, got: %v", callRes.Content)
	}
	var inner connector.BatchSpawnResult
	if err := json.Unmarshal([]byte(callRes.Content[0].Text), &inner); err != nil {
		t.Fatalf("unmarshal inner: %v", err)
	}
	if inner.Spawned != 2 || len(inner.Results) != 2 || inner.Results[1].RunID != "r_1" {
		t.Errorf("inner = %+v, want 2 results with r_1 at index 1", inner)
	}
}

// A client that validates arguments against the advertised schema could not
// send mode "detach" while the enum listed only "join"; and the handler must
// carry the mode to the connector, which is what starts the runs and returns.
func TestServer_SpawnRuns_DetachIsAdvertisedAndReachesTheConnector(t *testing.T) {
	var mode struct {
		Enum []string `json:"enum"`
	}
	if err := json.Unmarshal(topLevelProperties(t, schemaObject(t, toolInputSchema(t, "spawn_runs")))["mode"], &mode); err != nil {
		t.Fatalf("spawn_runs.mode schema: %v", err)
	}
	if !slices.Contains(mode.Enum, "detach") || !slices.Contains(mode.Enum, "join") {
		t.Errorf("spawn_runs.mode enum = %v, want join and detach", mode.Enum)
	}

	mc := &mockConnector{batchResult: connector.BatchSpawnResult{
		Spawned: 1,
		Results: []connector.SpawnRunResult{{AgentID: "a_0", RunID: "r_0", Status: "running"}},
	}}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"spawn_runs","arguments":{"mode":"detach","spawns":[{"agent":"rev"}]}}}`,
	}, "\n") + "\n"
	resps, _ := driveServer(t, srv, in)
	if len(resps) != 2 {
		t.Fatalf("got %d responses, want 2 (init + spawn_runs)", len(resps))
	}
	if stored, _ := mc.batchReq.Load().(connector.BatchSpawnRequest); stored.Mode != "detach" {
		t.Errorf("connector saw mode %q, want detach", stored.Mode)
	}
}

// TestServer_SpawnRuns_RejectsChildMissingAgent verifies per-child validation:
// a spawn with no agent is a tool error, never reaches the connector.
func TestServer_SpawnRuns_RejectsChildMissingAgent(t *testing.T) {
	mc := &mockConnector{}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"spawn_runs","arguments":{"spawns":[{"agent":""}]}}}`,
	}, "\n") + "\n"
	resps, _ := driveServer(t, srv, in)
	var callRes loommcp.CallToolResult
	if err := json.Unmarshal(resps[1].Result, &callRes); err != nil {
		t.Fatalf("unmarshal call result: %v", err)
	}
	if !callRes.IsError {
		t.Error("spawn_runs with an empty agent must be a tool error")
	}
	if mc.batchReq.Load() != nil {
		t.Error("connector.SpawnRunBatch must NOT be called when a child fails validation")
	}
}

// TestServer_ResolveProbe_DispatchesThroughConnector verifies the
// resolve_probe meta-tool dispatches to Connector.ResolveProbe and
// returns the matrix as the tool result payload (issue #88).
func TestServer_ResolveProbe_DispatchesThroughConnector(t *testing.T) {
	srv := New(Config{Connector: &mockConnector{}, Logger: discardLogger()})
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"resolve_probe","arguments":{}}}`,
	}, "\n") + "\n"
	resps, _ := driveServer(t, srv, in)
	if len(resps) != 2 {
		t.Fatalf("got %d responses, want 2 (init + resolve_probe)", len(resps))
	}
	var callRes loommcp.CallToolResult
	if err := json.Unmarshal(resps[1].Result, &callRes); err != nil {
		t.Fatalf("unmarshal call result: %v", err)
	}
	if callRes.IsError {
		t.Fatalf("expected non-error resolve_probe result, got isError=true: %v", callRes.Content)
	}
	var matrix connector.ResolverMatrix
	if err := json.Unmarshal([]byte(callRes.Content[0].Text), &matrix); err != nil {
		t.Fatalf("unmarshal matrix: %v", err)
	}
	mock, ok := matrix.Providers["mock"]
	if !ok || !mock.Reachable || !mock.Models["mock-generic"].Listed {
		t.Errorf("matrix did not carry the mock provider through: %+v", matrix.Providers)
	}
}

// fakeRunner implements runner.Runner: on RunOnce, fires
// OnRegistered then a scripted event sequence on OnEvent.
type fakeRunner struct {
	agentID, runID, sessionID string
	events                    []providers.Event
	// lastInput is what spawnRunStreaming actually built. It was discarded
	// (`_ runner.RunInput`), which left that function's thirty-field hand-copy
	// covered by nothing: a field added to connector.SpawnRunRequest and to the
	// tool schema but missed in that literal is dropped for every streaming
	// caller, with every test still green.
	lastInput runner.RunInput
	// lastTrigger is the run trigger on the ctx RunOnce was handed.
	lastTrigger string
}

func (f *fakeRunner) RunOnce(ctx context.Context, in runner.RunInput, cb runner.RunCallbacks) error {
	f.lastInput = in
	f.lastTrigger = lcotel.RunTriggerFromContext(ctx)
	if cb.OnRegistered != nil {
		cb.OnRegistered(f.agentID, f.runID, f.sessionID, "")
	}
	for _, ev := range f.events {
		if cb.OnEvent != nil {
			cb.OnEvent(ev)
		}
	}
	return nil
}

func TestServer_SpawnRun_StreamingPath(t *testing.T) {
	usage := &providers.Usage{InputTokens: 10, OutputTokens: 4, Model: "stub"}
	fr := &fakeRunner{
		agentID:   "a_s",
		runID:     "r_s",
		sessionID: "s_s",
		events: []providers.Event{
			{Type: providers.EventStarted},
			{Type: providers.EventText, Text: "hi "},
			{Type: providers.EventText, Text: "there"},
			{Type: providers.EventUsage, Usage: usage},
			{Type: providers.EventDone, StopReason: "end_turn"},
		},
	}
	mc := &mockConnector{}
	srv := New(Config{Connector: mc, Runner: fr, Logger: discardLogger()})

	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{"loomcycle":{"runEvents":true}},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"spawn_run","arguments":{"agent":"qa-agent","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}}}`,
	}, "\n") + "\n"
	resps, notifs := driveServer(t, srv, in)
	if len(resps) != 2 {
		t.Fatalf("got %d responses, want 2", len(resps))
	}
	// 5 events → 5 notifications.
	if len(notifs) != 5 {
		t.Errorf("got %d notifications, want 5 (one per fake event)", len(notifs))
	}
	for _, n := range notifs {
		if n.Method != "notifications/loomcycle/run_event" {
			t.Errorf("notification method = %q, want %q", n.Method, "notifications/loomcycle/run_event")
		}
	}
	// Final result should have FinalText accumulated from the two
	// text events and the usage attached.
	var callRes loommcp.CallToolResult
	if err := json.Unmarshal(resps[1].Result, &callRes); err != nil {
		t.Fatalf("unmarshal call result: %v", err)
	}
	var inner connector.SpawnRunResult
	if err := json.Unmarshal([]byte(callRes.Content[0].Text), &inner); err != nil {
		t.Fatalf("unmarshal inner: %v", err)
	}
	if inner.FinalText != "hi there" {
		t.Errorf("FinalText = %q, want %q", inner.FinalText, "hi there")
	}
	if inner.AgentID != "a_s" {
		t.Errorf("AgentID = %q, want %q", inner.AgentID, "a_s")
	}
	if inner.Status != "completed" {
		t.Errorf("Status = %q, want %q", inner.Status, "completed")
	}
	// The run is counted as one an MCP client started.
	if fr.lastTrigger != lcotel.TriggerMCP {
		t.Errorf("run trigger = %q, want %q", fr.lastTrigger, lcotel.TriggerMCP)
	}
}

// TestServer_SpawnRun_NotificationsArriveBeforeResponse pins the
// wire-ordering invariant: every notifications/loomcycle/run_event
// for a streaming spawn_run lands on stdout BEFORE the final
// tools/call response. Without this guarantee, MCP orchestrators
// rendering live agent output would see the run complete and only
// then receive the event stream — useless for live progress UIs.
//
// Distinct from TestServer_SpawnRun_StreamingPath above (which only
// counts notifications). This test re-runs the same fixture but
// captures stdout in order to assert positional invariants.
func TestServer_SpawnRun_NotificationsArriveBeforeResponse(t *testing.T) {
	fr := &fakeRunner{
		agentID:   "a_o",
		runID:     "r_o",
		sessionID: "s_o",
		events: []providers.Event{
			{Type: providers.EventStarted},
			{Type: providers.EventText, Text: "hello"},
			{Type: providers.EventDone, StopReason: "end_turn"},
		},
	}
	mc := &mockConnector{}
	srv := New(Config{Connector: mc, Runner: fr, Logger: discardLogger()})

	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{"loomcycle":{"runEvents":true}},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"spawn_run","arguments":{"agent":"qa-agent","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}}}`,
	}, "\n") + "\n"

	stdout := &bytes.Buffer{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Serve(ctx, strings.NewReader(in), stdout); err != nil {
		t.Fatalf("Serve: %v", err)
	}

	// Walk stdout lines in order. Track:
	//   - index of the spawn_run response (id=2)
	//   - indexes of all run_event notifications
	lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
	var spawnRespIdx int = -1
	var notifIdxs []int
	for i, line := range lines {
		var probe struct {
			ID     *int64 `json:"id"`
			Method string `json:"method"`
		}
		if err := json.Unmarshal([]byte(line), &probe); err != nil {
			t.Fatalf("undecodable line %d: %s", i, line)
		}
		if probe.ID != nil && *probe.ID == 2 {
			spawnRespIdx = i
		}
		if probe.ID == nil && probe.Method == "notifications/loomcycle/run_event" {
			notifIdxs = append(notifIdxs, i)
		}
	}
	if spawnRespIdx < 0 {
		t.Fatalf("spawn_run response (id=2) not found in stdout:\n%s", stdout.String())
	}
	if len(notifIdxs) == 0 {
		t.Fatal("no run_event notifications observed")
	}
	for _, ni := range notifIdxs {
		if ni >= spawnRespIdx {
			t.Errorf("notification at line %d came at-or-after spawn response at line %d; ordering invariant broken",
				ni, spawnRespIdx)
		}
	}
}

func TestServer_RegisterAgent_DispatchesThroughConnector(t *testing.T) {
	mc := &mockConnector{
		regResult: connector.AgentDescriptor{Name: "x", Source: "dynamic"},
	}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"register_agent","arguments":{"name":"x","system_prompt":"p","tools":["Memory"]}}}` + "\n"
	resps, _ := driveServer(t, srv, in)
	if len(resps) != 1 {
		t.Fatalf("got %d responses, want 1", len(resps))
	}
	if mc.regCalls.Load() != 1 {
		t.Errorf("Connector.RegisterAgent called %d times, want 1", mc.regCalls.Load())
	}
}

// F20: the channeldef meta-tool dispatches create/update/delete to the
// Connector's channel-admin methods (the MCP twin of REST /v1/_channels).
func TestServer_ChannelDef_DispatchesThroughConnector(t *testing.T) {
	for _, tc := range []struct {
		op   string
		args string
	}{
		{"create", `{"op":"create","name":"runtime-ch","scope":"global","semantic":"queue"}`},
		{"update", `{"op":"update","name":"runtime-ch","max_messages":100}`},
		{"delete", `{"op":"delete","name":"runtime-ch"}`},
		{"purge", `{"op":"purge","name":"runtime-ch"}`},
	} {
		t.Run(tc.op, func(t *testing.T) {
			mc := &mockConnector{}
			srv := New(Config{Connector: mc, Logger: discardLogger()})
			in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"channeldef","arguments":` + tc.args + `}}` + "\n"
			resps, _ := driveServer(t, srv, in)
			if len(resps) != 1 {
				t.Fatalf("got %d responses, want 1", len(resps))
			}
			if resps[0].Error != nil {
				t.Fatalf("unexpected JSON-RPC error: %+v", resps[0].Error)
			}
			if mc.chanDefCalls.Load() != 1 {
				t.Errorf("%s: Connector channel-admin called %d times, want 1", tc.op, mc.chanDefCalls.Load())
			}
		})
	}
}

// A channeldef op with no name is refused before reaching the Connector.
func TestServer_ChannelDef_RequiresName(t *testing.T) {
	mc := &mockConnector{}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"channeldef","arguments":{"op":"create"}}}` + "\n"
	resps, _ := driveServer(t, srv, in)
	if len(resps) != 1 {
		t.Fatalf("got %d responses, want 1", len(resps))
	}
	if mc.chanDefCalls.Load() != 0 {
		t.Errorf("Connector called %d times on a name-less request, want 0", mc.chanDefCalls.Load())
	}
}

func TestServer_UnknownTool_Returns32601(t *testing.T) {
	srv := New(Config{Connector: &mockConnector{}, Logger: discardLogger()})
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nonexistent","arguments":{}}}` + "\n"
	resps, _ := driveServer(t, srv, in)
	if len(resps) != 1 {
		t.Fatalf("got %d responses, want 1", len(resps))
	}
	if resps[0].Error == nil {
		t.Fatal("expected error response")
	}
	if resps[0].Error.Code != -32601 {
		t.Errorf("error code = %d, want -32601", resps[0].Error.Code)
	}
}

// TestServer_PauseRuntime_DispatchesToConnector — v0.8.18: pause_runtime
// returns the real Connector result. mockConnector.pauseResult is
// what the test plumbs through; the wire shape carries Status,
// DurationMs, ForceCancelledCount, PausedRunsCount — no FeatureStatus
// in the real path.
func TestServer_PauseRuntime_DispatchesToConnector(t *testing.T) {
	mc := &mockConnector{
		pauseResult: connector.PauseResult{
			Status:              "paused",
			DurationMS:          12,
			ForceCancelledCount: 0, // always 0: pause cancels no tool call
			PausedRunsCount:     2,
		},
	}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pause_runtime","arguments":{"timeout_ms":5000}}}` + "\n"
	resps, _ := driveServer(t, srv, in)
	if len(resps) != 1 {
		t.Fatalf("got %d responses, want 1", len(resps))
	}
	var callRes loommcp.CallToolResult
	if err := json.Unmarshal(resps[0].Result, &callRes); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if callRes.IsError {
		t.Errorf("pause_runtime should NOT be a tool error on the happy path")
	}
	var inner connector.PauseResult
	if err := json.Unmarshal([]byte(callRes.Content[0].Text), &inner); err != nil {
		t.Fatalf("unmarshal inner: %v", err)
	}
	if inner.Status != "paused" {
		t.Errorf("status = %q, want paused", inner.Status)
	}
	if inner.PausedRunsCount != 2 {
		t.Errorf("paused_runs_count = %d, want 2", inner.PausedRunsCount)
	}
	if inner.FeatureStatus != "" {
		t.Errorf("feature_status = %q, want empty (v0.8.18 real impls drop the marker)", inner.FeatureStatus)
	}
}

// TestServer_SequentialDispatch_AllResponsesPresent pins the property
// that 5 back-to-back requests on a single stdio connection each
// receive a response with the correct id. Frame dispatch is sequential
// (see Server.Serve doc); this test doesn't exercise concurrent goroutine
// safety — that's an explicit v0.9.x non-goal. If the dispatch loop is
// ever made concurrent (per-request goroutines), this test would still
// pass but the writeMu would become load-bearing; in that future,
// extend the test to assert no torn frames on stdout.
func TestServer_SequentialDispatch_AllResponsesPresent(t *testing.T) {
	var listCalls atomic.Int32
	mc := &mockConnector{}
	mc.listCallback = func() {
		listCalls.Add(1)
		time.Sleep(5 * time.Millisecond)
	}
	srv := New(Config{Connector: mc, Logger: discardLogger()})

	var sb strings.Builder
	for i := 1; i <= 5; i++ {
		sb.WriteString(`{"jsonrpc":"2.0","id":`)
		sb.WriteString(string(rune('0' + i)))
		sb.WriteString(`,"method":"tools/call","params":{"name":"list_runs","arguments":{"user_id":"u_a"}}}` + "\n")
	}
	resps, _ := driveServer(t, srv, sb.String())
	if len(resps) != 5 {
		t.Fatalf("got %d responses, want 5", len(resps))
	}
	seen := map[int64]bool{}
	for _, r := range resps {
		seen[r.ID] = true
	}
	for i := int64(1); i <= 5; i++ {
		if !seen[i] {
			t.Errorf("missing response id=%d", i)
		}
	}
	if listCalls.Load() != 5 {
		t.Errorf("Connector.ListRuns called %d times, want 5", listCalls.Load())
	}
}

func TestServer_ListChannels_DispatchesToConnector(t *testing.T) {
	mc := &mockConnector{
		listChannelsResp: connector.ListChannelsResponse{
			Channels: []connector.ChannelDescriptor{
				{Name: "alpha", MessageCount: 5},
				// A document's change feed is never shown to an agent.
				{Name: "documents/0101a323877fa6c3c57ab25245bac110/chunks", MessageCount: 3, Source: connector.ChannelSourceDocument},
				// Nor a workspace's own channel: its run's and its application's.
				{Name: "_ws/ws_1/done", MessageCount: 1, Source: connector.ChannelSourceWorkspace},
				{Name: "beta", MessageCount: 0},
			},
		},
	}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_channels","arguments":{}}}` + "\n"
	resps, _ := driveServer(t, srv, in)
	if len(resps) != 1 {
		t.Fatalf("got %d responses, want 1", len(resps))
	}
	var callRes loommcp.CallToolResult
	if err := json.Unmarshal(resps[0].Result, &callRes); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var inner connector.ListChannelsResponse
	if err := json.Unmarshal([]byte(callRes.Content[0].Text), &inner); err != nil {
		t.Fatalf("unmarshal inner: %v", err)
	}
	if len(inner.Channels) != 2 || inner.Channels[0].Name != "alpha" || inner.Channels[1].Name != "beta" {
		t.Errorf("inner = %+v", inner)
	}
}

func TestServer_StreamUserRunStates_BlockingPath_CollectsEvents(t *testing.T) {
	mc := &mockConnector{
		streamEvents: []connector.RunStateEvent{
			{RunID: "r1", UserID: "user-a", Status: "running"},
			{RunID: "r2", UserID: "user-a", Status: "completed"},
		},
	}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"stream_user_run_states","arguments":{"user_id":"user-a","max_events":2,"timeout_ms":500}}}` + "\n"
	resps, _ := driveServer(t, srv, in)
	if len(resps) != 1 {
		t.Fatalf("got %d responses", len(resps))
	}
	var callRes loommcp.CallToolResult
	if err := json.Unmarshal(resps[0].Result, &callRes); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var inner struct {
		Events []connector.RunStateEvent `json:"events"`
		Count  int                       `json:"count"`
	}
	if err := json.Unmarshal([]byte(callRes.Content[0].Text), &inner); err != nil {
		t.Fatalf("unmarshal inner: %v", err)
	}
	if inner.Count != 2 || len(inner.Events) != 2 || inner.Events[0].RunID != "r1" {
		t.Errorf("inner = %+v", inner)
	}
	if mc.lastStreamReq.UserID != "user-a" {
		t.Errorf("connector got wrong req: %+v", mc.lastStreamReq)
	}
}

func TestServer_StreamUserRunStates_StreamingPath_EmitsNotifications(t *testing.T) {
	mc := &mockConnector{
		streamEvents: []connector.RunStateEvent{
			{RunID: "r1", UserID: "user-a", Status: "completed"},
			{RunID: "r2", UserID: "user-a", Status: "completed"},
		},
	}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	// First initialize with runEvents=true so the streaming path engages.
	in := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{"loomcycle":{"runEvents":true}},"clientInfo":{"name":"t","version":"v"}}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"stream_user_run_states","arguments":{"user_id":"user-a","max_events":2,"timeout_ms":500}}}` + "\n"
	resps, notifs := driveServer(t, srv, in)
	if len(resps) != 2 {
		t.Fatalf("got %d responses, want 2 (initialize + tools/call)", len(resps))
	}
	// Expect two notifications (one per event), each with method run_state.
	got := 0
	for _, n := range notifs {
		if n.Method == "notifications/loomcycle/run_state" {
			got++
		}
	}
	if got != 2 {
		t.Errorf("got %d run_state notifications, want 2 (all %d notifs: %+v)", got, len(notifs), notifs)
	}
}

func TestServer_StreamUserRunStates_RequiresUserID(t *testing.T) {
	srv := New(Config{Connector: &mockConnector{}, Logger: discardLogger()})
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"stream_user_run_states","arguments":{}}}` + "\n"
	resps, _ := driveServer(t, srv, in)
	if len(resps) != 1 {
		t.Fatalf("got %d responses", len(resps))
	}
	var callRes loommcp.CallToolResult
	if err := json.Unmarshal(resps[0].Result, &callRes); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !callRes.IsError {
		t.Error("expected IsError=true on missing user_id")
	}
}

// helper to satisfy io.Reader vs strings.NewReader type contract in
// case Go's stdlib evolves; kept as a guard.
var _ io.Reader = strings.NewReader("")
var _ sync.Locker = (*sync.Mutex)(nil)

// --- RFC O: concurrent stdio dispatch ---------------------------------
//
// liveServer drives a Server over real pipes so a test can write frames
// over time and read responses as they arrive (driveServer is batch —
// it can't observe the non-blocking property). Responses/notifications
// are demuxed onto channels; waitResp blocks for a specific JSON-RPC id.

type liveServer struct {
	t      *testing.T
	stdinW *io.PipeWriter
	cancel context.CancelFunc
	done   chan error

	mu    sync.Mutex
	got   map[int64]loommcp.Response // id → response, as they arrive
	notes []loommcp.Notification
	cond  *sync.Cond
}

func newLiveServer(t *testing.T, srv *Server) *liveServer {
	t.Helper()
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	ls := &liveServer{t: t, stdinW: stdinW, cancel: cancel, done: make(chan error, 1), got: map[int64]loommcp.Response{}}
	ls.cond = sync.NewCond(&ls.mu)

	go func() {
		err := srv.Serve(ctx, stdinR, stdoutW)
		_ = stdoutW.Close() // unblock the reader goroutine
		ls.done <- err
	}()
	go func() {
		sc := bufio.NewScanner(stdoutR)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := sc.Bytes()
			var probe struct {
				ID *int64 `json:"id"`
			}
			if json.Unmarshal(line, &probe) != nil {
				continue
			}
			ls.mu.Lock()
			if probe.ID != nil {
				var r loommcp.Response
				if json.Unmarshal(line, &r) == nil {
					ls.got[*probe.ID] = r
				}
			} else {
				var n loommcp.Notification
				if json.Unmarshal(line, &n) == nil {
					ls.notes = append(ls.notes, n)
				}
			}
			ls.cond.Broadcast()
			ls.mu.Unlock()
		}
	}()
	return ls
}

func (ls *liveServer) send(frame string) {
	if _, err := io.WriteString(ls.stdinW, frame+"\n"); err != nil {
		ls.t.Fatalf("send frame: %v", err)
	}
}

// waitResp blocks until the response for id arrives or timeout elapses.
func (ls *liveServer) waitResp(id int64, timeout time.Duration) loommcp.Response {
	ls.t.Helper()
	deadline := make(chan struct{})
	timer := time.AfterFunc(timeout, func() {
		ls.mu.Lock()
		close(deadline)
		ls.cond.Broadcast()
		ls.mu.Unlock()
	})
	defer timer.Stop()
	ls.mu.Lock()
	for {
		if r, ok := ls.got[id]; ok {
			ls.mu.Unlock()
			return r
		}
		select {
		case <-deadline:
			// Unlock before Fatalf: Fatalf runs runtime.Goexit, and we
			// must not leave ls.mu held while the stdout-reader goroutine
			// is trying to acquire it.
			ls.mu.Unlock()
			ls.t.Fatalf("timed out after %s waiting for response id=%d", timeout, id)
			return loommcp.Response{} // unreachable; Fatalf exits the goroutine
		default:
		}
		ls.cond.Wait()
	}
}

// hasResp reports whether a response for id has arrived yet (non-blocking).
func (ls *liveServer) hasResp(id int64) bool {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	_, ok := ls.got[id]
	return ok
}

func (ls *liveServer) close() {
	_ = ls.stdinW.Close()
	ls.cancel()
}

func toolCallFrame(id int64, name, args string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, name, args)
}

// handshake runs initialize + initialized and waits for the init response.
func (ls *liveServer) handshake() {
	ls.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	ls.waitResp(1, 2*time.Second)
	ls.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
}

// TestServer_LongCallDoesNotBlockSubsequent is the RFC O regression test:
// a blocked spawn_run must NOT delay a subsequent cheap list_runs. On the
// pre-RFC-O serial loop the list_runs response never arrives until the
// spawn_run completes, so waitResp(id=3) times out and the test fails.
func TestServer_LongCallDoesNotBlockSubsequent(t *testing.T) {
	gate := make(chan struct{})
	mc := &mockConnector{spawnGate: gate}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	ls := newLiveServer(t, srv)
	defer ls.close()

	ls.handshake()
	ls.send(toolCallFrame(2, "spawn_run", `{"agent":"x","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`)) // blocks on gate
	ls.send(toolCallFrame(3, "list_runs", `{"user_id":"u"}`))                                                                            // cheap; must not be HOL-blocked

	// id=3 must arrive while id=2 is still blocked.
	ls.waitResp(3, 2*time.Second)
	if ls.hasResp(2) {
		t.Fatal("spawn_run (id=2) responded before the gate was released — test setup broken")
	}

	close(gate) // release spawn_run
	ls.waitResp(2, 2*time.Second)
}

// TestServer_CancelRunBypassesCapDuringSaturation proves the selective
// cap: with the cap fully occupied by a blocked spawn_run, a control
// call (cancel_run) is NOT bounded and still runs.
func TestServer_CancelRunBypassesCapDuringSaturation(t *testing.T) {
	gate := make(chan struct{})
	mc := &mockConnector{spawnGate: gate}
	srv := New(Config{Connector: mc, Logger: discardLogger(), MaxConcurrentCalls: 1})
	ls := newLiveServer(t, srv)
	defer ls.close()

	ls.handshake()
	ls.send(toolCallFrame(2, "spawn_run", `{"agent":"x","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`)) // fills the only slot
	ls.send(toolCallFrame(3, "cancel_run", `{"agent_id":"a"}`))                                                                          // not bounded → must run

	ls.waitResp(3, 2*time.Second) // cancel_run responds despite the saturated cap
	if ls.hasResp(2) {
		t.Fatal("spawn_run responded before gate release")
	}
	close(gate)
	ls.waitResp(2, 2*time.Second)
}

// TestServer_LongCallsRespectConcurrencyCap proves the cap bounds the
// number of long-running tools executing at once: with cap=2 and three
// blocked spawn_runs outstanding, only two reach the connector.
func TestServer_LongCallsRespectConcurrencyCap(t *testing.T) {
	gate := make(chan struct{})
	mc := &mockConnector{spawnGate: gate}
	srv := New(Config{Connector: mc, Logger: discardLogger(), MaxConcurrentCalls: 2})
	ls := newLiveServer(t, srv)
	defer ls.close()

	ls.handshake()
	ls.send(toolCallFrame(2, "spawn_run", `{"agent":"x","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`))
	ls.send(toolCallFrame(3, "spawn_run", `{"agent":"x","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`))
	ls.send(toolCallFrame(4, "spawn_run", `{"agent":"x","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`))

	// Wait for two to enter the connector; the third must stay parked on
	// the semaphore (never enters SpawnRun).
	deadline := time.After(2 * time.Second)
	for mc.spawnActive.Load() < 2 {
		select {
		case <-deadline:
			t.Fatalf("only %d spawn_runs entered the connector; want 2", mc.spawnActive.Load())
		case <-time.After(5 * time.Millisecond):
		}
	}
	// Give the third a chance to (wrongly) slip through, then assert it didn't.
	time.Sleep(100 * time.Millisecond)
	if got := mc.spawnMaxSeen.Load(); got != 2 {
		t.Fatalf("max concurrent spawn_run = %d; cap=2 should bound it to 2", got)
	}

	close(gate) // release all; the third now proceeds
	ls.waitResp(2, 2*time.Second)
	ls.waitResp(3, 2*time.Second)
	ls.waitResp(4, 2*time.Second)
}

// TestServer_QueuedCallErrorsOnShutdown locks the shutdown branch: a
// bounded call still waiting for a concurrency slot when global shutdown
// fires gets an explicit -32603 (not a silent drop the client would
// wait out). An unbuffered sem makes the slot unacquirable, so the call
// deterministically parks until the context is cancelled.
func TestServer_QueuedCallErrorsOnShutdown(t *testing.T) {
	mc := &mockConnector{}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	srv.sem = make(chan struct{}) // unbuffered: a bounded call can never acquire → parks until shutdown
	ls := newLiveServer(t, srv)
	defer ls.close()

	ls.handshake()
	ls.send(toolCallFrame(2, "spawn_run", `{"agent":"x","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`)) // bounded → parks on the sem
	time.Sleep(50 * time.Millisecond)                                                                                                    // let the read loop dispatch the goroutine
	ls.cancel()                                                                                                                          // simulate global shutdown (bgCtx / SIGTERM)

	r := ls.waitResp(2, 2*time.Second)
	if r.Error == nil || r.Error.Code != -32603 {
		t.Fatalf("queued call on shutdown: want -32603 error, got %+v", r)
	}
}

// --- RFC P: spawn_run transport timeout ------------------------------

func decodeSpawnResult(t *testing.T, r loommcp.Response) connector.SpawnRunResult {
	t.Helper()
	var call loommcp.CallToolResult
	if err := json.Unmarshal(r.Result, &call); err != nil {
		t.Fatalf("unmarshal call result: %v", err)
	}
	if len(call.Content) == 0 {
		t.Fatalf("no content blocks in spawn_run result: %+v", call)
	}
	var sr connector.SpawnRunResult
	if err := json.Unmarshal([]byte(call.Content[0].Text), &sr); err != nil {
		t.Fatalf("unmarshal spawn result: %v", err)
	}
	return sr
}

func TestEffectiveSpawnTimeoutMS(t *testing.T) {
	cases := []struct{ op, caller, want int }{
		{0, 0, 0},       // both unset → no cap
		{0, 100, 100},   // caller only
		{200, 0, 200},   // operator only
		{200, 100, 100}, // caller narrows below the cap
		{100, 200, 100}, // caller can't exceed the operator cap
		{100, 100, 100}, // equal
	}
	for _, c := range cases {
		if got := effectiveSpawnTimeoutMS(c.op, c.caller); got != c.want {
			t.Errorf("effectiveSpawnTimeoutMS(op=%d, caller=%d) = %d; want %d", c.op, c.caller, got, c.want)
		}
	}
}

// TestServer_SpawnRunTimesOut: a per-call timeout_ms bounds a spawn_run
// whose run never finishes (gate never closed). Without the RFC P
// timeout the gated call would block forever and waitResp would fatal —
// so this is also the fail-before regression.
func TestServer_SpawnRunTimesOut(t *testing.T) {
	mc := &mockConnector{spawnGate: make(chan struct{})} // never closed
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	ls := newLiveServer(t, srv)
	defer ls.close()

	ls.handshake()
	ls.send(toolCallFrame(2, "spawn_run", `{"agent":"x","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}],"timeout_ms":120}`))
	got := decodeSpawnResult(t, ls.waitResp(2, 3*time.Second))
	if got.Status != "timeout" {
		t.Fatalf("spawn_run status = %q; want \"timeout\"", got.Status)
	}
}

// TestServer_SpawnRunOperatorTimeout: the operator default
// (Config.SpawnRunTimeoutMS) bounds a call that supplies no timeout_ms.
func TestServer_SpawnRunOperatorTimeout(t *testing.T) {
	mc := &mockConnector{spawnGate: make(chan struct{})} // never closed
	srv := New(Config{Connector: mc, Logger: discardLogger(), SpawnRunTimeoutMS: 120})
	ls := newLiveServer(t, srv)
	defer ls.close()

	ls.handshake()
	ls.send(toolCallFrame(2, "spawn_run", `{"agent":"x","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`)) // no per-call timeout_ms
	got := decodeSpawnResult(t, ls.waitResp(2, 3*time.Second))
	if got.Status != "timeout" {
		t.Fatalf("spawn_run status = %q; want \"timeout\" (operator default)", got.Status)
	}
}

// TestServer_SpawnRunNoTimeoutByDefault: with neither knob set, a
// completing run returns its normal status (the default imposes no
// transport cap).
func TestServer_SpawnRunNoTimeoutByDefault(t *testing.T) {
	mc := &mockConnector{spawnResult: connector.SpawnRunResult{Status: "completed", FinalText: "ok"}}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	ls := newLiveServer(t, srv)
	defer ls.close()

	ls.handshake()
	ls.send(toolCallFrame(2, "spawn_run", `{"agent":"x","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`))
	got := decodeSpawnResult(t, ls.waitResp(2, 3*time.Second))
	if got.Status != "completed" {
		t.Fatalf("spawn_run status = %q; want \"completed\" (no timeout by default)", got.Status)
	}
}

func (m *mockConnector) DirectoryUsers(_ context.Context, tenant string) ([]directory.UserRow, error) {
	m.dirTenant.Store(tenant)
	return nil, nil
}

func (m *mockConnector) DirectoryInspect(_ context.Context, tenant, _ string) (directory.Inspection, error) {
	m.dirTenant.Store(tenant)
	return directory.Inspection{}, nil
}

func (m *mockConnector) DirectoryTenants(context.Context) ([]directory.TenantRow, error) {
	return nil, nil
}

func (m *mockConnector) Identity(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	m.identityTenant.Store(tools.RunIdentity(ctx).TenantID)
	if m.identityTool == nil {
		return connector.ToolResult{Text: "{}"}, nil
	}
	res, err := m.identityTool.Execute(ctx, in)
	return connector.ToolResult{Text: res.Text, IsError: res.IsError, Count: res.Count, ErrorInfo: res.Error}, err
}

// Configured-run operations (RFC DI D5) — not exercised by this fake.
func (m *mockConnector) CreateConfiguredRun(context.Context, connector.ConfiguredRunRequest) (connector.ConfiguredRun, error) {
	return connector.ConfiguredRun{}, nil
}
func (m *mockConnector) UpdateConfiguredRun(context.Context, string, json.RawMessage) (connector.ConfiguredRun, error) {
	return connector.ConfiguredRun{}, nil
}
func (m *mockConnector) StartConfiguredRun(context.Context, string, connector.RunSecrets) (connector.SpawnRunResult, error) {
	return connector.SpawnRunResult{}, nil
}
func (m *mockConnector) ConfiguredRunInput(context.Context, string, connector.RunSecrets) (runner.RunInput, error) {
	return runner.RunInput{}, nil
}
func (m *mockConnector) DeleteConfiguredRun(context.Context, string) error { return nil }

// TestServer_AReadOnlyMemberCannotStartARun drives the real list and call
// paths: a member token granted only runs:read is not offered spawn_run, and a
// call to it anyway is refused naming the scope it lacks, before the connector
// is reached.
func TestServer_AReadOnlyMemberCannotStartARun(t *testing.T) {
	conn := &mockConnector{}
	srv := New(Config{Connector: conn, Logger: discardLogger()})
	ctx := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeRunsRead}})

	resps, _ := driveServerCtx(t, srv, ctx, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n")
	if len(resps) != 1 {
		t.Fatalf("got %d responses, want 1", len(resps))
	}
	var list loommcp.ToolsListResult
	if err := json.Unmarshal(resps[0].Result, &list); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	names := map[string]bool{}
	for _, td := range list.Tools {
		names[td.Name] = true
	}
	for _, hidden := range []string{"spawn_run", "spawn_runs", "cancel_run", "publish_channel"} {
		if names[hidden] {
			t.Errorf("%q must not be offered to a runs:read member", hidden)
		}
	}
	for _, shown := range []string{"get_run", "list_runs", "document"} {
		if !names[shown] {
			t.Errorf("%q must stay offered to a runs:read member", shown)
		}
	}

	in := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"spawn_run","arguments":{"agent":"a","prompt":"go"}}}` + "\n"
	resps, _ = driveServerCtx(t, srv, ctx, in)
	if len(resps) != 1 {
		t.Fatalf("got %d responses, want 1", len(resps))
	}
	if resps[0].Error == nil || resps[0].Error.Code != mcpErrForbidden {
		t.Fatalf("spawn_run on a runs:read member = %+v / %s, want mcpErrForbidden", resps[0].Error, resps[0].Result)
	}
	if !strings.Contains(resps[0].Error.Message, auth.ScopeRunsCreate) {
		t.Errorf("refusal %q must name the scope the token lacks", resps[0].Error.Message)
	}
}

// ModelConfig records the request and answers with the configured result
// (connector.Connector).
func (m *mockConnector) ModelConfig(_ context.Context, req connector.ModelConfigRequest) (connector.ModelConfigResult, error) {
	m.modelConfigReq = req
	return m.modelConfigRes, m.modelConfigErr
}

// TenantTelemetry records the request and answers with the configured
// result (connector.Connector).
func (m *mockConnector) TenantTelemetry(_ context.Context, req connector.TenantTelemetryRequest) (connector.TenantTelemetryResult, error) {
	m.telemetryReq = req
	return m.telemetryRes, m.telemetryErr
}

// WalkGroup records the request and answers with the configured result
// (connector.Connector).
func (m *mockConnector) WalkGroup(_ context.Context, req connector.WalkGroupRequest) (connector.WalkGroupResult, error) {
	m.walkGroupReq = req
	return m.walkGroupRes, m.walkGroupErr
}

// RetentionOverride records the request and answers with the configured
// result (connector.Connector).
func (m *mockConnector) RetentionOverride(_ context.Context, req connector.RetentionOverrideRequest) (connector.RetentionOverrideResult, error) {
	m.retentionReq = req
	return m.retentionRes, m.retentionErr
}

// telemetry hands its arguments to the connector as they are: the rules, the
// tenant and the audit all live there. get is the default op, and only set
// carries a policy.
func TestTelemetryTool_HandsItsArgumentsToTheConnector(t *testing.T) {
	mc := &mockConnector{telemetryRes: connector.TenantTelemetryResult{Tenant: "acme"}}
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	call := func(args string) *loommcp.CallToolResult {
		t.Helper()
		in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"telemetry","arguments":` + args + `}}` + "\n"
		resps, _ := driveServer(t, srv, in)
		var res loommcp.CallToolResult
		if err := json.Unmarshal(resps[0].Result, &res); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return &res
	}
	if res := call(`{}`); res.IsError || mc.telemetryReq.Op != "get" || mc.telemetryReq.Policy != nil {
		t.Errorf("default op: is_error=%v, connector got %+v", res.IsError, mc.telemetryReq)
	}
	call(`{"op":"set","tenant":"globex","endpoint":"https://otel.example","protocol":"grpc","headers_credential":"otel","signals":["traces"],"sampler_ratio":0,"content_capture":"off"}`)
	got := mc.telemetryReq
	if got.Op != "set" || got.Tenant != "globex" || got.Policy == nil || got.Policy.Endpoint != "https://otel.example" || got.Policy.Protocol != "grpc" ||
		got.Policy.HeadersCredential != "otel" || got.Policy.SamplerRatio == nil || *got.Policy.SamplerRatio != 0 || got.Policy.ContentCapture != "off" {
		t.Errorf("set: connector got %+v (policy %+v)", got, got.Policy)
	}
	if call(`{"op":"test"}`); mc.telemetryReq.Op != "test" || mc.telemetryReq.Policy != nil {
		t.Errorf("test: connector got %+v", mc.telemetryReq)
	}
	mc.telemetryErr = connector.WithMessage(connector.ErrTenantTelemetryDisabled, "tenant telemetry export is not enabled on this deployment")
	if res := call(`{"op":"get"}`); !res.IsError {
		t.Error("a connector refusal came back as a result")
	}
}

// retention_override hands its arguments to the connector as they are: the
// rules, the tenant and the audit all live there. list is the default op, and
// an until that is not a time is refused before the call.
func TestRetentionOverrideTool_DelegatesToTheConnector(t *testing.T) {
	mc := &mockConnector{retentionRes: connector.RetentionOverrideResult{Overrides: []connector.RetentionOverride{
		{Tenant: "acme", Agent: "judge", Until: "2026-10-12T18:00:00Z", SetBy: "ops"},
	}}}
	env := &handlerEnv{connector: mc}
	call := func(args string) *loommcp.CallToolResult {
		t.Helper()
		res, err := handleRetentionOverride(context.Background(), env, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	res := call(`{}`)
	if res.IsError || mc.retentionReq.Op != "list" {
		t.Errorf("default op: is_error=%v, connector got %+v", res.IsError, mc.retentionReq)
	}
	if text := res.Content[0].Text; !strings.Contains(text, `"agent":"judge"`) {
		t.Errorf("result = %s", text)
	}

	call(`{"op":"set","agent":"judge","until":"2026-10-12T18:00:00Z","tenant":"globex"}`)
	want := time.Date(2026, 10, 12, 18, 0, 0, 0, time.UTC)
	if got := mc.retentionReq; got.Op != "set" || got.Agent != "judge" || got.Tenant != "globex" || !got.Until.Equal(want) {
		t.Errorf("set: connector got %+v", got)
	}
	call(`{"op":"clear","agent":"judge"}`)
	if got := mc.retentionReq; got.Op != "clear" || got.Agent != "judge" || !got.Until.IsZero() {
		t.Errorf("clear: connector got %+v", got)
	}

	mc.retentionReq = connector.RetentionOverrideRequest{}
	if res := call(`{"op":"set","agent":"judge","until":"tomorrow"}`); !res.IsError || mc.retentionReq.Op != "" {
		t.Errorf("a bad until reached the connector: is_error=%v req=%+v", res.IsError, mc.retentionReq)
	}
	mc.retentionErr = connector.WithMessage(connector.ErrRetentionOverrideForbidden, "retention overrides are for an admin or a tenant operator")
	if res := call(`{"op":"list"}`); !res.IsError || !strings.Contains(res.Content[0].Text, "tenant operator") {
		t.Errorf("a refusal was not surfaced: %+v", res)
	}
}

// Who may call it on this transport: an admin and a tenant operator. A
// member, an isolated user and a token limited to certain agents may not, and
// do not see it listed.
func TestRetentionOverrideTool_IsOperatorOnly(t *testing.T) {
	as := func(scopes []string, r auth.Restrictions) context.Context {
		return auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "s", Scopes: scopes, Restrictions: r})
	}
	for what, tc := range map[string]struct {
		ctx  context.Context
		want bool
	}{
		"an admin":           {as([]string{auth.ScopeAdmin}, auth.Restrictions{}), true},
		"a tenant operator":  {as([]string{auth.ScopeTenant}, auth.Restrictions{}), true},
		"a member":           {as([]string{auth.ScopeRunsCreate, auth.ScopeRunsRead}, auth.Restrictions{}), false},
		"an isolated user":   {as([]string{auth.ScopeUser}, auth.Restrictions{}), false},
		"a restricted token": {as([]string{auth.ScopeTenant}, auth.Restrictions{Agents: []string{"judge"}}), false},
	} {
		if got := principalMayCallTool(tc.ctx, "retention_override"); got != tc.want {
			t.Errorf("%s may call retention_override = %v, want %v", what, got, tc.want)
		}
	}
}

// discardLogger is the silent sink tests inject where they don't assert
// on log output.
func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// syncBuffer is a mutex-guarded log sink: the proxy and server log from
// per-request goroutines while the test reads.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// captureLogger returns a text-format logger writing every level to w.
func captureLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// logLine returns the single captured line containing msg, failing the test
// when no line or more than one line matches.
func logLine(t *testing.T, logs, msg string) string {
	t.Helper()
	var hits []string
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, msg) {
			hits = append(hits, line)
		}
	}
	if len(hits) != 1 {
		t.Fatalf("want exactly one log line containing %q, got %d; logs:\n%s", msg, len(hits), logs)
	}
	return hits[0]
}

// MergeSubjects records the request and answers with the configured result
// (connector.Connector).
func (m *mockConnector) MergeSubjects(_ context.Context, req connector.MergeSubjectsRequest) (connector.MergeSubjectsResult, error) {
	m.mergeReq = req
	return m.mergeRes, m.mergeErr
}

// BindSubjectPrincipal records the request and answers with the configured
// result (connector.Connector).
func (m *mockConnector) BindSubjectPrincipal(_ context.Context, req connector.BindSubjectPrincipalRequest) (connector.BindSubjectPrincipalResult, error) {
	m.bindReq = req
	return m.bindRes, m.bindErr
}

// PlanOntology records the request and answers with the configured result
// (connector.Connector).
func (m *mockConnector) PlanOntology(_ context.Context, req connector.PlanOntologyRequest) (connector.PlanOntologyResult, error) {
	m.planReq = req
	return m.planRes, m.planErr
}

// ListOntologyReleases and DiffOntologyReleases record the request and answer
// with the configured result; GetOntologyRelease answers empty, since only HTTP
// reaches it (connector.Connector).
func (m *mockConnector) ListOntologyReleases(_ context.Context, req connector.ListOntologyReleasesRequest) (connector.ListOntologyReleasesResult, error) {
	m.relListReq = req
	return m.relListRes, m.relErr
}

func (m *mockConnector) GetOntologyRelease(context.Context, connector.GetOntologyReleaseRequest) (connector.GetOntologyReleaseResult, error) {
	return connector.GetOntologyReleaseResult{}, nil
}

func (m *mockConnector) DiffOntologyReleases(_ context.Context, req connector.DiffOntologyReleasesRequest) (connector.DiffOntologyReleasesResult, error) {
	m.relDiffReq = req
	return m.relDiffRes, m.relErr
}

// GetOntologyJob and ResumeOntologyJob record the request and answer with the
// configured result.
func (m *mockConnector) GetOntologyJob(_ context.Context, req connector.GetOntologyJobRequest) (connector.OntologyJobResult, error) {
	m.jobGetReq = req
	return m.jobRes, m.jobErr
}

func (m *mockConnector) ResumeOntologyJob(_ context.Context, req connector.ResumeOntologyJobRequest) (connector.OntologyJobResult, error) {
	m.jobResumeReq = req
	return m.jobRes, m.jobErr
}

// RefitLensMap records the request and answers with the configured result.
func (m *mockConnector) RefitLensMap(_ context.Context, req connector.RefitLensMapRequest) (connector.RefitLensMapResult, error) {
	m.lensRefitReq = req
	return m.lensRefitRes, m.lensRefitErr
}

// ApplyOntologyRollback records the request and answers with the configured result.
func (m *mockConnector) ApplyOntologyRollback(_ context.Context, req connector.ApplyOntologyRollbackRequest) (connector.ApplyOntologyRollbackResult, error) {
	m.rollbackReq = req
	return m.rollbackRes, m.rollbackErr
}

// MoveOntologyScheme records the request and answers with the configured result.
func (m *mockConnector) MoveOntologyScheme(_ context.Context, req connector.MoveOntologySchemeRequest) (connector.MoveOntologySchemeResult, error) {
	m.schemeMoveReq = req
	return m.schemeMoveRes, m.schemeMoveErr
}

// OntologySchemeTree records the request and answers with the configured result.
func (m *mockConnector) OntologySchemeTree(_ context.Context, req connector.OntologySchemeTreeRequest) (connector.OntologySchemeTreeResult, error) {
	m.schemeTreeReq = req
	return m.schemeTreeRes, m.schemeTreeErr
}

// OntologyPlacements records the request and answers with the configured result.
func (m *mockConnector) OntologyPlacements(_ context.Context, req connector.OntologyPlacementsRequest) (connector.OntologyPlacementsResult, error) {
	m.placementsReq = req
	return m.placementsRes, m.placementsErr
}

// CreateOntologySchemeDocument has no MCP twin; the mock answers nothing.
func (m *mockConnector) CreateOntologySchemeDocument(context.Context, connector.CreateOntologySchemeDocumentRequest) (connector.CreateOntologySchemeDocumentResult, error) {
	return connector.CreateOntologySchemeDocumentResult{}, nil
}

// AcceptOntologyChange records the request and answers with the configured result.
func (m *mockConnector) AcceptOntologyChange(_ context.Context, req connector.AcceptOntologyChangeRequest) (connector.AcceptOntologyChangeResult, error) {
	m.acceptReq = req
	return m.acceptRes, m.acceptErr
}

// ListReviewQueue, RuleStatements and RevertRuling record the request and answer
// with the configured result (connector.Connector).
func (m *mockConnector) ListReviewQueue(_ context.Context, req connector.ListReviewQueueRequest) (connector.ListReviewQueueResult, error) {
	m.reviewQueueReq = req
	return m.reviewQueueRes, m.reviewErr
}

func (m *mockConnector) RuleStatements(_ context.Context, req connector.RuleStatementsRequest) (connector.RuleStatementsResult, error) {
	m.ruleReq = req
	return m.ruleRes, m.reviewErr
}

func (m *mockConnector) RevertRuling(_ context.Context, req connector.RevertRulingRequest) (connector.RevertRulingResult, error) {
	m.revertReq = req
	return m.revertRes, m.reviewErr
}

func (m *mockConnector) ListRulings(_ context.Context, req connector.ListRulingsRequest) (connector.ListRulingsResult, error) {
	m.rulingsReq = req
	return m.rulingsRes, m.reviewErr
}

func (m *mockConnector) ApplyReviewPolicy(_ context.Context, req connector.ApplyReviewPolicyRequest) (connector.ApplyReviewPolicyResult, error) {
	m.applyReq = req
	return m.applyRes, m.reviewErr
}

// RFC GW P15 Q1: register_agent naming what v1.172.0 removed is refused before
// it reaches the connector. The request type has no removed field, so a
// shell_credentials key would otherwise decode to nothing and be dropped.
func TestServer_RegisterAgent_NamingARemovedItemIsRefused(t *testing.T) {
	for _, args := range []string{
		`{"name":"x","system_prompt":"p","tools":["Bash"]}`,
		`{"name":"x","system_prompt":"p","tools":["Read"],"shell_credentials":["cred-91c2"]}`,
	} {
		mc := &mockConnector{regResult: connector.AgentDescriptor{Name: "x", Source: "dynamic"}}
		srv := New(Config{Connector: mc, Logger: discardLogger()})
		in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"register_agent","arguments":` + args + `}}` + "\n"
		resps, _ := driveServer(t, srv, in)
		if len(resps) != 1 {
			t.Fatalf("got %d responses, want 1", len(resps))
		}
		if mc.regCalls.Load() != 0 {
			t.Errorf("%s reached the connector", args)
		}
		raw, _ := json.Marshal(resps[0])
		if !strings.Contains(string(raw), "removed in "+config.RemovedIn) || strings.Contains(string(raw), "cred-91c2") {
			t.Errorf("%s: response %s, want the removal named and no credential", args, raw)
		}
	}
}
