package grpc

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// substrateMock is a Connector that records the tool call an RPC made and
// answers it with result and err. It overrides the method of every RPC that
// takes a SubstrateRequest; the rest come from mockConnector.
type substrateMock struct {
	mockConnector

	result connector.ToolResult
	err    error

	tool  string // the connector method called last; "" when none was
	input json.RawMessage
	ctx   context.Context
}

func (m *substrateMock) call(ctx context.Context, tool string, in json.RawMessage) (connector.ToolResult, error) {
	m.tool, m.input, m.ctx = tool, in, ctx
	return m.result, m.err
}

func (m *substrateMock) AgentDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "AgentDef", in)
}

func (m *substrateMock) SkillDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "SkillDef", in)
}

func (m *substrateMock) MCPServerDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "MCPServerDef", in)
}

func (m *substrateMock) ScheduleDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "ScheduleDef", in)
}

func (m *substrateMock) A2AServerCardDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "A2AServerCardDef", in)
}

func (m *substrateMock) A2AAgentDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "A2AAgentDef", in)
}

func (m *substrateMock) WebhookDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "WebhookDef", in)
}

func (m *substrateMock) MemoryBackendDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "MemoryBackendDef", in)
}

func (m *substrateMock) DocumentSourceDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "DocumentSourceDef", in)
}

func (m *substrateMock) ClientDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "ClientDef", in)
}

func (m *substrateMock) OperatorTokenDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "OperatorTokenDef", in)
}

func (m *substrateMock) GroupDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "GroupDef", in)
}

func (m *substrateMock) AclDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "AclDef", in)
}

func (m *substrateMock) AclBinding(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "AclBinding", in)
}

func (m *substrateMock) Authz(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "Authz", in)
}

func (m *substrateMock) VolumeDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "VolumeDef", in)
}

func (m *substrateMock) EgressRouteDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "EgressRouteDef", in)
}

func (m *substrateMock) DesignSystemDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "DesignSystemDef", in)
}

func (m *substrateMock) FontDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "FontDef", in)
}

func (m *substrateMock) OutboundWebhookDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "OutboundWebhookDef", in)
}

func (m *substrateMock) HookDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "HookDef", in)
}

func (m *substrateMock) TeamDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "TeamDef", in)
}

func (m *substrateMock) Path(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "Path", in)
}

func (m *substrateMock) Document(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "Document", in)
}

func (m *substrateMock) Evaluation(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "Evaluation", in)
}

func (m *substrateMock) CredentialDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "CredentialDef", in)
}

func (m *substrateMock) Crypto(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "Crypto", in)
}

func (m *substrateMock) History(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "History", in)
}

func (m *substrateMock) Memory(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	return m.call(ctx, "Memory", in)
}

// substrateRPCs are the client's calls that take a SubstrateRequest, by name:
// read from the client, so an RPC added later is tested without being listed.
func substrateRPCs(client loomcyclepb.LoomcycleClient) map[string]func(string) (*loomcyclepb.SubstrateResponse, error) {
	rpcs := map[string]func(string) (*loomcyclepb.SubstrateResponse, error){}
	v := reflect.ValueOf(client)
	for i := range v.NumMethod() {
		call, ok := v.Method(i).Interface().(func(context.Context, *loomcyclepb.SubstrateRequest, ...googlegrpc.CallOption) (*loomcyclepb.SubstrateResponse, error))
		if !ok {
			continue
		}
		rpcs[v.Type().Method(i).Name] = func(in string) (*loomcyclepb.SubstrateResponse, error) {
			return call(context.Background(), &loomcyclepb.SubstrateRequest{InputJson: []byte(in)})
		}
	}
	return rpcs
}

// Every substrate RPC is a pass-through: its own tool gets the caller's bytes,
// and the caller gets the tool's. The bytes, not an equal document: a field
// this transport does not know (Memory's observed-time `when`, Crypto's
// operator-only `tenant`) must reach the tool, which is what lets the
// gRPC-only Python adapter use a new field with no code of its own.
//
// A tool's refusal is an answer with is_error and its error_info, not a status
// error; a failed call is Internal; input that is missing or not JSON is
// refused before the tool.
func TestGrpcSubstrate_EveryRPCPassesItsToolThrough(t *testing.T) {
	const in = `{"op":"list",  "scope":"user","tenant":"acme","when":{"from":"2023-10-01T00:00:00Z","slack":"3d","missing":"prefer"}}`
	mc := &substrateMock{}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()
	rpcs := substrateRPCs(client)
	if len(rpcs) < 29 {
		t.Fatalf("found %d substrate RPCs on the client, want at least 29", len(rpcs))
	}
	for name, call := range rpcs {
		t.Run(name, func(t *testing.T) {
			const answer = `{"rows":[],  "time_filter":{"mode":"prefer","untimed":3}}`
			mc.result, mc.tool = connector.ToolResult{Text: answer}, ""
			resp, err := call(in)
			if err != nil {
				t.Fatal(err)
			}
			if mc.tool != name || string(mc.input) != in {
				t.Errorf("reached tool %q with %s; want %s with the caller's bytes", mc.tool, mc.input, name)
			}
			if resp.GetIsError() || string(resp.GetOutputJson()) != answer {
				t.Errorf("answer = %s (is_error %v), want the tool's bytes", resp.GetOutputJson(), resp.GetIsError())
			}

			mc.result = connector.ToolResult{Text: "refused: empty body", IsError: true,
				ErrorInfo: &tools.ErrorInfo{Category: tools.CategoryValidation, Description: "check the body"}}
			resp, err = call(in)
			if err != nil {
				t.Fatalf("a tool's refusal became a status error: %v", err)
			}
			if !resp.GetIsError() || !strings.Contains(string(resp.GetOutputJson()), "refused: empty body") || resp.GetErrorInfo().GetDescription() != "check the body" {
				t.Errorf("refusal = %+v, want is_error, its text and its error_info", resp)
			}

			mc.err = errors.New("the store is down")
			if _, err := call(in); status.Code(err) != codes.Internal {
				t.Errorf("a failed call: %v, want Internal", err)
			}
			mc.err = nil

			for what, bad := range map[string]string{"no input": "", "not JSON": "not json"} {
				mc.tool = ""
				if _, err := call(bad); status.Code(err) != codes.InvalidArgument || mc.tool != "" {
					t.Errorf("%s: %v, reached tool %q; want InvalidArgument before the tool", what, err, mc.tool)
				}
			}
		})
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
	st, err := teststore.Open(t, ":memory:")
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
	st, err := teststore.Open(t, ":memory:")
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
	st, err := teststore.Open(t, ":memory:")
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
	st, err := teststore.Open(t, ":memory:")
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
	mc := &substrateMock{result: connector.ToolResult{Text: `{"stored":true}`}}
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
	if !strings.Contains(string(mc.input), `"scope":"user"`) {
		t.Errorf("isolated omitted scope not pinned to user before the tool: %s", mc.input)
	}

	// Isolated + scope=tenant → refused (is_error), connector NOT called.
	mc2 := &substrateMock{result: connector.ToolResult{Text: `{"stored":true}`}}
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
	if len(mc2.input) != 0 {
		t.Errorf("isolated scope=tenant reached the tool: %s", mc2.input)
	}

	// Tenant principal + scope=tenant → unconstrained (passthrough).
	mc3 := &substrateMock{result: connector.ToolResult{Text: `{"stored":true}`}}
	srv3 := &Server{connector: mc3}
	tenant := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "acme", Subject: "op", Scopes: []string{auth.ScopeTenant}})
	if _, err := srv3.CredentialDef(tenant, &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"create","name":"shared","scope":"tenant","value":"x"}`),
	}); err != nil {
		t.Fatalf("tenant CredentialDef: %v", err)
	}
	if !strings.Contains(string(mc3.input), `"scope":"tenant"`) {
		t.Errorf("tenant principal's scope=tenant was altered: %s", mc3.input)
	}
}

// The OutboundWebhookDef RPC reaches the tool off-run, as EgressRouteDef's
// does: the tool refuses any call with a run on ctx (RFC HX D3). A definition
// created over gRPC is the version the tenant then lists.
func TestGrpcOutboundWebhookDef_CreatesAndListsOffRun(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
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
	mc := &substrateMock{result: connector.ToolResult{Text: `{"stored":true}`}}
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
	if err := json.Unmarshal(mc.input, &got); err != nil {
		t.Fatal(err)
	}
	c := got.OAuth.Client
	if got.Scope != "user" || c.Registration != "static" || c.ClientID != "cid.apps.example" || c.ClientSecret != "csecret-xyz" ||
		c.Flow != "code" || got.OAuth.AuthorizeParams["access_type"] != "offline" || got.OAuth.AuthorizeParams["prompt"] != "consent" {
		t.Errorf("the tool got %s", mc.input)
	}

	mc2 := &substrateMock{result: connector.ToolResult{Text: `{"flow":"code"}`}}
	srv2 := &Server{connector: mc2}
	if _, err := srv2.CredentialDef(isolated, &loomcyclepb.SubstrateRequest{
		InputJson: []byte(`{"op":"oauth_connect_start","name":"gdocs","flow":"code"}`),
	}); err != nil {
		t.Fatalf("CredentialDef connect start: %v", err)
	}
	p, ok := auth.PrincipalFromContext(mc2.ctx)
	if !ok || p.TenantID != "acme" || p.Subject != "alice" {
		t.Errorf("connect start ctx principal = %+v (%t), want acme/alice", p, ok)
	}
	if !strings.Contains(string(mc2.input), `"flow":"code"`) {
		t.Errorf("flow dropped: %s", mc2.input)
	}
}
