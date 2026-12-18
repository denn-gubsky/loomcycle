package grpc

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// substrateMock is a programmable Connector stub purpose-built
// for the substrate RPC tests. Embeds mockConnector so the
// unrelated methods come for free; overrides AgentDef + SkillDef
// to stage inputs/outputs.
type substrateMock struct {
	mockConnector

	gotAgentDefInput       json.RawMessage
	gotSkillDefInput       json.RawMessage
	gotScheduleDefInput    json.RawMessage
	gotVolumeDefInput      json.RawMessage
	gotEgressRouteDefInput json.RawMessage
	gotTeamDefInput        json.RawMessage
	gotHookDefInput        json.RawMessage
	gotPathInput           json.RawMessage
	gotDocumentInput       json.RawMessage
	gotHistoryInput        json.RawMessage
	gotMemoryInput         json.RawMessage
	gotCredentialDefInput  json.RawMessage
	gotCredentialDefCtx    context.Context
	gotCryptoInput         json.RawMessage

	agentDefResult       connector.ToolResult
	skillDefResult       connector.ToolResult
	scheduleDefResult    connector.ToolResult
	volumeDefResult      connector.ToolResult
	egressRouteDefResult connector.ToolResult
	teamDefResult        connector.ToolResult
	hookDefResult        connector.ToolResult
	pathResult           connector.ToolResult
	documentResult       connector.ToolResult
	historyResult        connector.ToolResult
	memoryResult         connector.ToolResult
	credentialDefResult  connector.ToolResult
	cryptoResult         connector.ToolResult

	agentDefErr       error
	skillDefErr       error
	scheduleDefErr    error
	volumeDefErr      error
	egressRouteDefErr error
	teamDefErr        error
	pathErr           error
	documentErr       error
	historyErr        error
	memoryErr         error
	credentialDefErr  error
	cryptoErr         error
}

func (m *substrateMock) CredentialDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	m.gotCredentialDefInput = in
	m.gotCredentialDefCtx = ctx
	return m.credentialDefResult, m.credentialDefErr
}

func (m *substrateMock) Crypto(_ context.Context, in json.RawMessage) (connector.ToolResult, error) {
	m.gotCryptoInput = in
	return m.cryptoResult, m.cryptoErr
}

func (m *substrateMock) Path(_ context.Context, in json.RawMessage) (connector.ToolResult, error) {
	m.gotPathInput = in
	return m.pathResult, m.pathErr
}

func (m *substrateMock) Document(_ context.Context, in json.RawMessage) (connector.ToolResult, error) {
	m.gotDocumentInput = in
	return m.documentResult, m.documentErr
}

func (m *substrateMock) History(_ context.Context, in json.RawMessage) (connector.ToolResult, error) {
	m.gotHistoryInput = in
	return m.historyResult, m.historyErr
}

func (m *substrateMock) Memory(_ context.Context, in json.RawMessage) (connector.ToolResult, error) {
	m.gotMemoryInput = in
	return m.memoryResult, m.memoryErr
}

func (m *substrateMock) AgentDef(_ context.Context, in json.RawMessage) (connector.ToolResult, error) {
	m.gotAgentDefInput = in
	return m.agentDefResult, m.agentDefErr
}

func (m *substrateMock) SkillDef(_ context.Context, in json.RawMessage) (connector.ToolResult, error) {
	m.gotSkillDefInput = in
	return m.skillDefResult, m.skillDefErr
}

func (m *substrateMock) ScheduleDef(_ context.Context, in json.RawMessage) (connector.ToolResult, error) {
	m.gotScheduleDefInput = in
	return m.scheduleDefResult, m.scheduleDefErr
}

func (m *substrateMock) VolumeDef(_ context.Context, in json.RawMessage) (connector.ToolResult, error) {
	m.gotVolumeDefInput = in
	return m.volumeDefResult, m.volumeDefErr
}

func (m *substrateMock) EgressRouteDef(_ context.Context, in json.RawMessage) (connector.ToolResult, error) {
	m.gotEgressRouteDefInput = in
	return m.egressRouteDefResult, m.egressRouteDefErr
}

func (m *substrateMock) OutboundWebhookDef(context.Context, json.RawMessage) (connector.ToolResult, error) {
	return connector.ToolResult{}, nil
}

func (m *substrateMock) TeamDef(_ context.Context, in json.RawMessage) (connector.ToolResult, error) {
	m.gotTeamDefInput = in
	return m.teamDefResult, m.teamDefErr
}

func (m *substrateMock) HookDef(_ context.Context, in json.RawMessage) (connector.ToolResult, error) {
	m.gotHookDefInput = in
	return m.hookDefResult, nil
}

func TestGrpcAgentDef_HappyPath(t *testing.T) {
	mc := &substrateMock{
		agentDefResult: connector.ToolResult{
			Text:    `{"def_id":"def_abc","name":"reviewer","version":1}`,
			IsError: false,
		},
	}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.AgentDef(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"create","name":"reviewer","overlay":{"system_prompt":"hi"}}`),
	})
	if err != nil {
		t.Fatalf("AgentDef: %v", err)
	}
	if resp.GetIsError() {
		t.Errorf("is_error = true, want false")
	}
	if string(mc.gotAgentDefInput) == "" {
		t.Errorf("connector wasn't called with the input")
	}
	if string(resp.GetOutputJson()) != `{"def_id":"def_abc","name":"reviewer","version":1}` {
		t.Errorf("output_json = %s", resp.GetOutputJson())
	}
}

func TestGrpcMemory_HappyPath(t *testing.T) {
	mc := &substrateMock{
		memoryResult: connector.ToolResult{
			Text:    `{"scope":"user","key":"tone","value":"concise"}`,
			IsError: false,
		},
	}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.Memory(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"get","scope":"user","key":"tone"}`),
	})
	if err != nil {
		t.Fatalf("Memory: %v", err)
	}
	if resp.GetIsError() {
		t.Errorf("is_error = true, want false")
	}
	if string(mc.gotMemoryInput) != `{"op":"get","scope":"user","key":"tone"}` {
		t.Errorf("connector Memory input = %s", mc.gotMemoryInput)
	}
	if string(resp.GetOutputJson()) != `{"scope":"user","key":"tone","value":"concise"}` {
		t.Errorf("output_json = %s", resp.GetOutputJson())
	}
}

func TestGrpcSkillDef_HappyPath(t *testing.T) {
	mc := &substrateMock{
		skillDefResult: connector.ToolResult{
			Text:    `{"def_id":"sdf_abc","name":"voice-applier","version":1}`,
			IsError: false,
		},
	}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.SkillDef(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"create","name":"voice-applier","overlay":{"body":"VOICE"}}`),
	})
	if err != nil {
		t.Fatalf("SkillDef: %v", err)
	}
	if resp.GetIsError() {
		t.Errorf("is_error = true, want false")
	}
	if string(resp.GetOutputJson()) != `{"def_id":"sdf_abc","name":"voice-applier","version":1}` {
		t.Errorf("output_json = %s", resp.GetOutputJson())
	}
}

func TestGrpcScheduleDef_HappyPath(t *testing.T) {
	mc := &substrateMock{
		scheduleDefResult: connector.ToolResult{
			Text:    `{"def_id":"sd_abc","name":"job-search-alice","version":1,"promoted":true}`,
			IsError: false,
		},
	}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.ScheduleDef(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"create","name":"job-search-alice","overlay":{"agent":"researcher","schedule":"0 6 * * *","user_id":"alice"}}`),
	})
	if err != nil {
		t.Fatalf("ScheduleDef: %v", err)
	}
	if resp.GetIsError() {
		t.Errorf("is_error = true, want false")
	}
	if string(mc.gotScheduleDefInput) == "" {
		t.Errorf("connector wasn't called with the input")
	}
	if string(resp.GetOutputJson()) != `{"def_id":"sd_abc","name":"job-search-alice","version":1,"promoted":true}` {
		t.Errorf("output_json = %s", resp.GetOutputJson())
	}
}

func TestGrpcVolumeDef_HappyPath(t *testing.T) {
	mc := &substrateMock{
		volumeDefResult: connector.ToolResult{
			Text:    `{"name":"repo-a","path":"/pool/_shared/repo-a","mode":"rw"}`,
			IsError: false,
		},
	}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.VolumeDef(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"create","name":"repo-a","mode":"rw"}`),
	})
	if err != nil {
		t.Fatalf("VolumeDef: %v", err)
	}
	if resp.GetIsError() {
		t.Errorf("is_error = true, want false")
	}
	if string(mc.gotVolumeDefInput) == "" {
		t.Errorf("connector wasn't called with the input")
	}
	if string(resp.GetOutputJson()) != `{"name":"repo-a","path":"/pool/_shared/repo-a","mode":"rw"}` {
		t.Errorf("output_json = %s", resp.GetOutputJson())
	}
}

func TestGrpcTeamDef_HappyPath(t *testing.T) {
	mc := &substrateMock{
		teamDefResult: connector.ToolResult{
			Text:    `{"def_id":"team_abc","name":"triage","version":1}`,
			IsError: false,
		},
	}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.TeamDef(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"create","name":"triage","overlay":{"entry":"start","states":[],"transitions":[]}}`),
	})
	if err != nil {
		t.Fatalf("TeamDef: %v", err)
	}
	if resp.GetIsError() {
		t.Errorf("is_error = true, want false")
	}
	if string(mc.gotTeamDefInput) == "" {
		t.Errorf("connector wasn't called with the input")
	}
	if string(resp.GetOutputJson()) != `{"def_id":"team_abc","name":"triage","version":1}` {
		t.Errorf("output_json = %s", resp.GetOutputJson())
	}
}

// A HookDef is authored like an AgentDef; an unmapped RPC would fall back to
// substrate:admin and lock tenants out of the gRPC twin of POST /v1/_hookdef.
func TestGrpcHookDef_IsGatedLikeAgentDef(t *testing.T) {
	got, ok := grpcConsumerScopes["HookDef"]
	if !ok || got != grpcConsumerScopes["AgentDef"] {
		t.Fatalf("HookDef scope = %q (mapped %v), want AgentDef's %q", got, ok, grpcConsumerScopes["AgentDef"])
	}
}

func TestGrpcHookDef_ReachesTheConnectorAndCarriesARefusal(t *testing.T) {
	mc := &substrateMock{
		hookDefResult: connector.ToolResult{Text: `create: event is required`, IsError: true},
	}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	in := `{"op":"create","name":"gate","overlay":{"body":{"kind":"http","url":"https://h.example"}}}`
	resp, err := client.HookDef(context.Background(), &loomcyclepb.SubstrateRequest{InputJson: []byte(in)})
	if err != nil {
		t.Fatalf("HookDef: %v", err)
	}
	if string(mc.gotHookDefInput) != in {
		t.Errorf("connector got %s; want the request's input", mc.gotHookDefInput)
	}
	if !resp.GetIsError() {
		t.Errorf("is_error = false; a tool refusal must reach the caller as is_error")
	}
}

// TestSubstrateGRPCUserCtx_ResolvesPrincipalSubject mirrors the HTTP
// substrateAdminUserCtx test: the user-aware ctx used by the Path/Document
// RPCs stamps user_id from the principal's Subject, with a synthetic fallback.
func TestSubstrateGRPCUserCtx_ResolvesPrincipalSubject(t *testing.T) {
	withP := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{
		Subject:  "alice",
		TenantID: "acme",
	})
	id := tools.RunIdentity(substrateGRPCUserCtx(withP))
	if id.UserID != "alice" {
		t.Errorf("UserID = %q, want alice (the principal subject)", id.UserID)
	}
	if id.TenantID != "acme" {
		t.Errorf("TenantID = %q, want acme", id.TenantID)
	}

	idNoP := tools.RunIdentity(substrateGRPCUserCtx(context.Background()))
	if idNoP.UserID != grpcSubstrateAdminUserID {
		t.Errorf("no-principal UserID = %q, want synthetic %q", idNoP.UserID, grpcSubstrateAdminUserID)
	}
}

// TestSubstrateGRPCCtx_HistoryScopesAdminGatesGlobal pins the RFC BE security
// seam on the gRPC transport: the operator-trust ctx grants the History tool
// its own scopes (self/user/tenant) always but the cross-tenant `global` scope
// ONLY for an admin principal — mirroring the HTTP substrateAdminUserCtx grant.
// A tenant operator reaching the History RPC is confined to its own tenant even
// though the route gate (ScopeTenant) admits the call.
//
// It also guards the vocabulary bug this PR fixed: History matches its scope
// selector EXACTLY (no "any" wildcard), so the earlier def-family "any" grant
// would have refused EVERY op — this test fails on that grant because "self"
// is then absent.
func TestSubstrateGRPCCtx_HistoryScopesAdminGatesGlobal(t *testing.T) {
	has := func(scopes []string, want string) bool {
		for _, s := range scopes {
			if s == want {
				return true
			}
		}
		return false
	}

	// Non-admin tenant operator: own scopes granted, global withheld.
	tenantCtx := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{
		Subject:  "alice",
		TenantID: "acme",
		Scopes:   []string{auth.ScopeTenant},
	})
	got := tools.PolicyOf(substrateGRPCCtx(tenantCtx)).History.Scopes
	for _, want := range []string{"self", "user", "tenant"} {
		if !has(got, want) {
			t.Errorf("tenant operator: scope %q not granted (got %v)", want, got)
		}
	}
	if has(got, "global") {
		t.Errorf("tenant operator MUST NOT get the cross-tenant global scope (got %v)", got)
	}
	if has(got, "any") {
		t.Errorf("history scopes must use the {self,user,tenant,global} vocabulary, not the def-family \"any\" (got %v)", got)
	}

	// Admin principal: global additionally granted.
	adminCtx := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{
		Subject:  "root",
		TenantID: "acme",
		Scopes:   []string{auth.ScopeAdmin},
	})
	gotAdmin := tools.PolicyOf(substrateGRPCCtx(adminCtx)).History.Scopes
	if !has(gotAdmin, "global") {
		t.Errorf("admin principal must get the global scope (got %v)", gotAdmin)
	}
}

func TestGrpcPath_HappyPath(t *testing.T) {
	mc := &substrateMock{
		pathResult: connector.ToolResult{
			Text:    `{"kind":"document","resource_ref":{"document_id":"d1"}}`,
			IsError: false,
		},
	}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.Path(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"resolve","path":"/docs/launch","scope":"user"}`),
	})
	if err != nil {
		t.Fatalf("Path: %v", err)
	}
	if resp.GetIsError() {
		t.Errorf("is_error = true, want false")
	}
	if string(mc.gotPathInput) == "" {
		t.Errorf("connector wasn't called with the input")
	}
	if string(resp.GetOutputJson()) != `{"kind":"document","resource_ref":{"document_id":"d1"}}` {
		t.Errorf("output_json = %s", resp.GetOutputJson())
	}
}

func TestGrpcDocument_HappyPath(t *testing.T) {
	mc := &substrateMock{
		documentResult: connector.ToolResult{
			Text:    `{"document_id":"d1","root_chunk_id":"c0"}`,
			IsError: false,
		},
	}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.Document(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"create_document","scope":"user","title":"Launch"}`),
	})
	if err != nil {
		t.Fatalf("Document: %v", err)
	}
	if resp.GetIsError() {
		t.Errorf("is_error = true, want false")
	}
	if string(mc.gotDocumentInput) == "" {
		t.Errorf("connector wasn't called with the input")
	}
	if string(resp.GetOutputJson()) != `{"document_id":"d1","root_chunk_id":"c0"}` {
		t.Errorf("output_json = %s", resp.GetOutputJson())
	}
}

func TestGrpcHistory_HappyPath(t *testing.T) {
	mc := &substrateMock{
		historyResult: connector.ToolResult{
			Text:    `{"scope":"tenant","chats":[],"total":0}`,
			IsError: false,
		},
	}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.History(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"list","scope":"tenant"}`),
	})
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if resp.GetIsError() {
		t.Errorf("is_error = true, want false")
	}
	if string(mc.gotHistoryInput) == "" {
		t.Errorf("connector wasn't called with the input")
	}
	if string(resp.GetOutputJson()) != `{"scope":"tenant","chats":[],"total":0}` {
		t.Errorf("output_json = %s", resp.GetOutputJson())
	}
}

func TestGrpcSubstrate_PropagatesToolRefusal(t *testing.T) {
	mc := &substrateMock{
		skillDefResult: connector.ToolResult{
			Text:    "skill 'foo' refused: empty body",
			IsError: true,
		},
	}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.SkillDef(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"create","name":"foo","overlay":{"body":""}}`),
	})
	if err != nil {
		t.Fatalf("SkillDef: %v", err)
	}
	if !resp.GetIsError() {
		t.Errorf("is_error = false, want true for tool refusal")
	}
	if string(resp.GetOutputJson()) == "" {
		t.Error("expected error text in output_json")
	}
}

func TestGrpcSubstrate_RejectsEmptyInput(t *testing.T) {
	client, cleanup := startTestServerWithConnector(t, &substrateMock{})
	defer cleanup()

	_, err := client.SkillDef(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: nil,
	})
	if err == nil {
		t.Fatal("expected InvalidArgument; got nil")
	}
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("status code = %v, want InvalidArgument", status.Code(err))
	}
}

func TestGrpcSubstrate_RejectsMalformedJSON(t *testing.T) {
	client, cleanup := startTestServerWithConnector(t, &substrateMock{})
	defer cleanup()

	_, err := client.AgentDef(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`not json`),
	})
	if err == nil {
		t.Fatal("expected InvalidArgument; got nil")
	}
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("status code = %v, want InvalidArgument", status.Code(err))
	}
}

// realToolConnector is a tiny Connector that dispatches SkillDef
// to a real in-process *builtin.SkillDef tool. Used by the ctx-
// synthesis regression test below — substrateMock bypasses the
// in-process policy gate, which is exactly what we DON'T want to
// test here. This mock makes the policy gate fire if-and-only-if
// the gRPC handler forgets to stamp the operator-trust ctx.
type realToolConnector struct {
	mockConnector

	skillTool    *builtin.SkillDef
	scheduleTool *builtin.ScheduleDef
	volumeTool   *builtin.VolumeDef
	egressTool   *builtin.EgressRouteDef
	outboundTool *builtin.OutboundWebhookDef
}

func (c *realToolConnector) SkillDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	res, err := c.skillTool.Execute(ctx, in)
	return connector.ToolResult{Text: res.Text, IsError: res.IsError}, err
}

func (c *realToolConnector) ScheduleDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	res, err := c.scheduleTool.Execute(ctx, in)
	return connector.ToolResult{Text: res.Text, IsError: res.IsError}, err
}

func (c *realToolConnector) VolumeDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	res, err := c.volumeTool.Execute(ctx, in)
	return connector.ToolResult{Text: res.Text, IsError: res.IsError}, err
}

func (c *realToolConnector) EgressRouteDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	res, err := c.egressTool.Execute(ctx, in)
	return connector.ToolResult{Text: res.Text, IsError: res.IsError}, err
}

func (c *realToolConnector) OutboundWebhookDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	res, err := c.outboundTool.Execute(ctx, in)
	return connector.ToolResult{Text: res.Text, IsError: res.IsError}, err
}

// TestGrpcSubstrate_OperatorCtxLetsRealToolThrough is the
// regression test for the CRITICAL bug surfaced by code review:
// without operator-trust ctx synthesis in the gRPC handler, every
// substrate call from gRPC hits the in-process tool's default-deny
// scope gate and returns is_error=true. This test wires a real
// SkillDef tool (not the substrateMock) and asserts a `list` op
// succeeds — proving the ctx synthesis actually delivers the
// "any" scope.
func TestGrpcSubstrate_OperatorCtxLetsRealToolThrough(t *testing.T) {
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	skillTool := &builtin.SkillDef{Store: st}
	mc := &realToolConnector{skillTool: skillTool}

	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	// `list` on an unknown name returns an empty version slice on
	// the happy path (no rows). Anything else means either the
	// scope gate refused (is_error=true) or the dispatcher mis-
	// routed.
	resp, err := client.SkillDef(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"list","name":"unknown-skill"}`),
	})
	if err != nil {
		t.Fatalf("SkillDef: %v", err)
	}
	if resp.GetIsError() {
		t.Errorf("is_error = true with output_json = %s — gRPC ctx synthesis didn't grant scope=[any]", resp.GetOutputJson())
	}
}

// TestGrpcSubstrate_ScheduleDefCtxSynthesis is the same regression
// for ScheduleDef as the SkillDef test above. If the gRPC handler
// forgets to stamp WithScheduleDefPolicy (added in this PR), the
// in-process tool's default-deny scope gate refuses the call and
// returns is_error=true.
func TestGrpcSubstrate_ScheduleDefCtxSynthesis(t *testing.T) {
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	scheduleTool := &builtin.ScheduleDef{
		Store: st,
		Cfg:   &config.Config{},
	}
	mc := &realToolConnector{scheduleTool: scheduleTool}

	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.ScheduleDef(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"list","name":"unknown-schedule"}`),
	})
	if err != nil {
		t.Fatalf("ScheduleDef: %v", err)
	}
	if resp.GetIsError() {
		t.Errorf("is_error = true with output_json = %s — gRPC ctx synthesis didn't grant ScheduleDef scope=[any]", resp.GetOutputJson())
	}
}

// TestGrpcSubstrate_VolumeDefCtxSynthesis is the ctx-synthesis regression for
// VolumeDef. Unlike the SkillDef/ScheduleDef tests above (which use `list`),
// this MUST use `create`: the VolumeDef policy gates create/delete/purge ONLY
// — get/list are ungated reads — so a list op would pass even if
// substrateGRPCCtx forgot the VolumeDef grant. A real builtin.VolumeDef tool
// is wired so the in-process scope gate fires if-and-only-if the gRPC handler
// fails to stamp the "any" volume_def policy.
func TestGrpcSubstrate_VolumeDefCtxSynthesis(t *testing.T) {
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	cfg := &config.Config{Volumes: map[string]config.Volume{
		"pool": {Path: root, Mode: "rw", DynamicRoot: true},
	}}
	volumeTool := &builtin.VolumeDef{Store: st, Cfg: cfg, MaxNameLen: 64}
	mc := &realToolConnector{volumeTool: volumeTool}

	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	// `create` is capability-gated. is_error=true means substrateGRPCCtx
	// didn't grant scope=[any] (the tool default-denied the create).
	resp, err := client.VolumeDef(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"create","name":"repo-a","mode":"rw"}`),
	})
	if err != nil {
		t.Fatalf("VolumeDef: %v", err)
	}
	if resp.GetIsError() {
		t.Errorf("is_error = true with output_json = %s — gRPC ctx synthesis didn't grant VolumeDef scope=[any]", resp.GetOutputJson())
	}
}

// The EgressRouteDef RPC reaches the tool off-run: the tool refuses any call
// with a run on ctx (no agent may write a route), so a gRPC ctx that looked
// like a run's would make the RPC useless. A route created over gRPC lists.
func TestGrpcEgressRouteDef_CreatesAndListsOffRun(t *testing.T) {
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{}
	cfg.Workspace.Egress.TenantRoutes = true
	mc := &realToolConnector{egressTool: &builtin.EgressRouteDef{Store: st, Cfg: cfg}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.EgressRouteDef(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"create","name":"crm","url":"https://api.crm.example/v2/","methods":["GET","POST"]}`),
	})
	if err != nil || resp.GetIsError() {
		t.Fatalf("create: err=%v output=%s", err, resp.GetOutputJson())
	}
	resp, err = client.EgressRouteDef(context.Background(), &loomcyclepb.SubstrateRequest{InputJson: []byte(`{"op":"list"}`)})
	if err != nil || resp.GetIsError() || !strings.Contains(string(resp.GetOutputJson()), `"writes":true`) {
		t.Fatalf("list: err=%v output=%s; want crm with writes true", err, resp.GetOutputJson())
	}
}

// TestSubstrateGRPCCtx_StampsIsolatedBit is the RFC BX P2b defense-in-depth
// guard for the gRPC substrate path: both substrateGRPCCtx and
// substrateGRPCUserCtx must stamp RunIdentity.Isolated server-side from the
// principal's scopes, so ConfineIsolatedScope would still confine an isolated
// (substrate:user-topped) principal if these RPCs are ever reached by one. Only
// substrate:user WITHOUT tenant/admin is isolated; tenant, admin, and the
// no-principal path are unconfined. Reverting either `Isolated:` stamp must
// break the isolated case.
func TestSubstrateGRPCCtx_StampsIsolatedBit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		scopes []string
		want   bool
	}{
		{"isolated member", []string{auth.ScopeUser, auth.ScopeRunsCreate, auth.ScopeRunsRead}, true},
		{"tenant operator", []string{auth.ScopeTenant}, false},
		{"admin", []string{auth.ScopeAdmin}, false},
		{"user+tenant", []string{auth.ScopeUser, auth.ScopeTenant}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := auth.Principal{TenantID: "acme", Subject: "alice", Scopes: tc.scopes}
			base := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), p)
			if got := tools.RunIdentity(substrateGRPCCtx(base)).Isolated; got != tc.want {
				t.Errorf("substrateGRPCCtx: RunIdentity.Isolated = %v, want %v", got, tc.want)
			}
			// substrateGRPCUserCtx re-stamps RunIdentity with the principal's
			// subject — it must carry the isolation bit forward too.
			if got := tools.RunIdentity(substrateGRPCUserCtx(base)).Isolated; got != tc.want {
				t.Errorf("substrateGRPCUserCtx: RunIdentity.Isolated = %v, want %v", got, tc.want)
			}
		})
	}
	// No-principal path is never isolated (operator-trust).
	if tools.RunIdentity(substrateGRPCCtx(context.Background())).Isolated {
		t.Error("substrateGRPCCtx (no principal) must never be isolated")
	}
}

// The observed-time predicate reaches the Memory tool over gRPC UNCHANGED.
//
// There is no proto change for it and there should not be: the Memory RPC carries
// an opaque input_json straight to the same builtin dispatch HTTP and MCP use, so a
// typed `when` message would be a third hand-maintained copy of a predicate that
// decides which rows get DROPPED — the exact shape this subsystem has already
// shipped two drift bugs from.
//
// What that design DOES need is proof the bytes are not filtered, reshaped, or
// re-encoded on the way through, because "it is a pass-through" is an assumption
// until something asserts it. This is that assertion, and it is what lets the
// Python adapter (gRPC-only) inherit the feature with no code of its own.
func TestGrpcMemory_ObservedTimePredicatePassesThroughVerbatim(t *testing.T) {
	mc := &substrateMock{
		memoryResult: connector.ToolResult{
			Text: `{"memories":[],"time_filter":{"mode":"prefer","slack_seconds":259200,` +
				`"in_window":0,"out_of_window":0,"untimed":3}}`,
		},
	}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	in := `{"op":"recall","scope":"user","query":"which city","when":` +
		`{"from":"2023-10-01T00:00:00Z","to":"2023-10-04T00:00:00Z","slack":"3d","missing":"prefer"}}`
	resp, err := client.Memory(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(in),
	})
	if err != nil {
		t.Fatalf("Memory: %v", err)
	}
	if string(mc.gotMemoryInput) != in {
		t.Errorf("the tool received\n  %s\nwant it byte-identical to what the caller sent:\n  %s",
			mc.gotMemoryInput, in)
	}
	// And the report survives the return trip, which is the half a caller acts on:
	// in_window 0 with untimed 3 means an UNDATED corpus, not an absent answer.
	var out struct {
		TimeFilter *struct {
			Mode    string `json:"mode"`
			Untimed int    `json:"untimed"`
		} `json:"time_filter"`
	}
	if err := json.Unmarshal(resp.GetOutputJson(), &out); err != nil {
		t.Fatalf("output_json is not JSON: %v", err)
	}
	if out.TimeFilter == nil || out.TimeFilter.Mode != "prefer" || out.TimeFilter.Untimed != 3 {
		t.Errorf("time_filter did not survive the response: %s", resp.GetOutputJson())
	}
}

// A write dating a row travels the same way.
func TestGrpcMemory_ObservedAtOnSetPassesThroughVerbatim(t *testing.T) {
	mc := &substrateMock{memoryResult: connector.ToolResult{Text: `{"ok":true}`}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	in := `{"op":"set","scope":"user","key":"turn-1","value":"we spoke","observed_at":"2023-10-04T14:00:00Z"}`
	if _, err := client.Memory(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(in),
	}); err != nil {
		t.Fatalf("Memory: %v", err)
	}
	if string(mc.gotMemoryInput) != in {
		t.Errorf("observed_at did not reach the tool intact:\n  got  %s\n  want %s", mc.gotMemoryInput, in)
	}
}

// TestGrpcCredentialDef_ScopeGate: the RFC AR credential RPC is ScopeTenant, but
// RFC CN admits an isolated substrate:user caller via the self-service carve-out
// (and only for THIS RPC). A plain (non-isolated) member reaches it on the
// member path, as it reaches POST /v1/_credentialdef (RFC EZ Q1).
func TestGrpcCredentialDef_ScopeGate(t *testing.T) {
	if got := requiredScopeForRPC(grpcMethodPrefix + "CredentialDef"); got != auth.ScopeTenant {
		t.Errorf("CredentialDef scope = %q, want substrate:tenant", got)
	}
	cred := grpcMethodPrefix + "CredentialDef"

	tenant := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "acme", Subject: "op", Scopes: []string{auth.ScopeTenant}})
	if err := enforceScope(tenant, cred); err != nil {
		t.Errorf("tenant on CredentialDef: %v, want nil", err)
	}

	isolated := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeUser}})
	if err := enforceScope(isolated, cred); err != nil {
		t.Errorf("isolated user on CredentialDef: %v, want nil (RFC CN self-service)", err)
	}
	// The carve-out is credential-specific: an isolated user is still denied
	// another tenant-confined RPC.
	if err := enforceScope(isolated, grpcMethodPrefix+"AgentDef"); status.Code(err) != codes.PermissionDenied {
		t.Errorf("isolated on AgentDef: code = %v, want PermissionDenied (carve-out is CredentialDef-only)", status.Code(err))
	}

	member := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}})
	if err := enforceScope(member, cred); err != nil {
		t.Errorf("member on CredentialDef: %v, want admitted (the member path, as on HTTP)", err)
	}
}

// TestGrpcCredentialDef_IsolatedConfinedToUserScope: the handler confines an
// isolated caller to scope=user (omitted→user; tenant refused before the tool),
// and leaves a tenant principal untouched — mirroring the HTTP + MCP surfaces via
// the shared credential.ConstrainToUserScope.
func TestGrpcCredentialDef_IsolatedConfinedToUserScope(t *testing.T) {
	isolated := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeUser}})

	// Isolated + omitted scope → tool receives scope=user.
	mc := &substrateMock{credentialDefResult: connector.ToolResult{Text: `{"stored":true}`}}
	srv := &Server{connector: mc}
	resp, err := srv.CredentialDef(isolated, &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"create","name":"tg","value":"x"}`),
	})
	if err != nil {
		t.Fatalf("CredentialDef: %v", err)
	}
	if resp.GetIsError() {
		t.Errorf("isolated omitted: is_error true, want false")
	}
	if !strings.Contains(string(mc.gotCredentialDefInput), `"scope":"user"`) {
		t.Errorf("isolated omitted scope not pinned to user before the tool: %s", mc.gotCredentialDefInput)
	}

	// Isolated + scope=tenant → refused (is_error), connector NOT called.
	mc2 := &substrateMock{credentialDefResult: connector.ToolResult{Text: `{"stored":true}`}}
	srv2 := &Server{connector: mc2}
	resp2, err := srv2.CredentialDef(isolated, &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"create","name":"t","scope":"tenant","value":"x"}`),
	})
	if err != nil {
		t.Fatalf("CredentialDef tenant: %v", err)
	}
	if !resp2.GetIsError() {
		t.Errorf("isolated scope=tenant: want is_error=true")
	}
	if len(mc2.gotCredentialDefInput) != 0 {
		t.Errorf("isolated scope=tenant reached the tool: %s", mc2.gotCredentialDefInput)
	}

	// Tenant principal + scope=tenant → unconstrained (passthrough).
	mc3 := &substrateMock{credentialDefResult: connector.ToolResult{Text: `{"stored":true}`}}
	srv3 := &Server{connector: mc3}
	tenant := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "acme", Subject: "op", Scopes: []string{auth.ScopeTenant}})
	if _, err := srv3.CredentialDef(tenant, &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"create","name":"shared","scope":"tenant","value":"x"}`),
	}); err != nil {
		t.Fatalf("tenant CredentialDef: %v", err)
	}
	if !strings.Contains(string(mc3.gotCredentialDefInput), `"scope":"tenant"`) {
		t.Errorf("tenant principal's scope=tenant was altered: %s", mc3.gotCredentialDefInput)
	}
}

// The OutboundWebhookDef RPC reaches the tool off-run, as EgressRouteDef's
// does: the tool refuses any call with a run on ctx (RFC HX D3). A definition
// created over gRPC is the version the tenant then lists.
func TestGrpcOutboundWebhookDef_CreatesAndListsOffRun(t *testing.T) {
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mc := &realToolConnector{outboundTool: &builtin.OutboundWebhookDef{Store: st}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	resp, err := client.OutboundWebhookDef(context.Background(), &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"create","name":"crm-alerts","definition":{"url":"https://crm.example.com/hooks/in"}}`),
	})
	if err != nil || resp.GetIsError() {
		t.Fatalf("create: err=%v output=%s", err, resp.GetOutputJson())
	}
	resp, err = client.OutboundWebhookDef(context.Background(), &loomcyclepb.SubstrateRequest{InputJson: []byte(`{"op":"list"}`)})
	if err != nil || resp.GetIsError() {
		t.Fatalf("list: err=%v output=%s", err, resp.GetOutputJson())
	}
	if !strings.Contains(string(resp.GetOutputJson()), `"crm-alerts"`) {
		t.Fatalf("the created webhook is not listed: %s", resp.GetOutputJson())
	}
}

// TestGrpcCredentialDef_OAuthStaticClientReachesTheToolWhole: the RFC IM
// static-client fields (client_id, the write-only client_secret, flow,
// authorize_params) reach the tool intact through an isolated caller's
// scope rewrite, and oauth_connect_start keeps the caller's principal on
// ctx, which the code flow records as its starter (the callback is then
// accepted only from that principal's Web UI session).
func TestGrpcCredentialDef_OAuthStaticClientReachesTheToolWhole(t *testing.T) {
	isolated := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeUser}})
	in := `{"op":"create","name":"gdocs","usage":"oauth","oauth":{"resource":"https://docsmcp.example/mcp","issuer":"https://accounts.example",` +
		`"client":{"registration":"static","client_id":"cid.apps.example","client_secret":"csecret-xyz","flow":"code"},` +
		`"authorize_params":{"access_type":"offline","prompt":"consent"}}}`
	mc := &substrateMock{credentialDefResult: connector.ToolResult{Text: `{"stored":true}`}}
	srv := &Server{connector: mc}
	if _, err := srv.CredentialDef(isolated, &loomcyclepb.SubstrateRequest{InputJson: []byte(in)}); err != nil {
		t.Fatalf("CredentialDef create: %v", err)
	}
	var got struct {
		Scope string `json:"scope"`
		OAuth struct {
			Client struct {
				Registration string `json:"registration"`
				ClientID     string `json:"client_id"`
				ClientSecret string `json:"client_secret"`
				Flow         string `json:"flow"`
			} `json:"client"`
			AuthorizeParams map[string]string `json:"authorize_params"`
		} `json:"oauth"`
	}
	if err := json.Unmarshal(mc.gotCredentialDefInput, &got); err != nil {
		t.Fatal(err)
	}
	c := got.OAuth.Client
	if got.Scope != "user" || c.Registration != "static" || c.ClientID != "cid.apps.example" || c.ClientSecret != "csecret-xyz" ||
		c.Flow != "code" || got.OAuth.AuthorizeParams["access_type"] != "offline" || got.OAuth.AuthorizeParams["prompt"] != "consent" {
		t.Errorf("the tool got %s", mc.gotCredentialDefInput)
	}

	mc2 := &substrateMock{credentialDefResult: connector.ToolResult{Text: `{"flow":"code"}`}}
	srv2 := &Server{connector: mc2}
	if _, err := srv2.CredentialDef(isolated, &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"oauth_connect_start","name":"gdocs","flow":"code"}`),
	}); err != nil {
		t.Fatalf("CredentialDef connect start: %v", err)
	}
	p, ok := auth.PrincipalFromContext(mc2.gotCredentialDefCtx)
	if !ok || p.TenantID != "acme" || p.Subject != "alice" {
		t.Errorf("connect start ctx principal = %+v (%t), want acme/alice", p, ok)
	}
	if !strings.Contains(string(mc2.gotCredentialDefInput), `"flow":"code"`) {
		t.Errorf("flow dropped: %s", mc2.gotCredentialDefInput)
	}
}
