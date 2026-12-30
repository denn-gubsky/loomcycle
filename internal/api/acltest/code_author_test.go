package acltest

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	lchttp "github.com/denn-gubsky/loomcycle/internal/api/http"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

const codeBody = "function run(input) { return { final: 'ok' }; }"

// newCodeEnv is newEnv with the three tools that store code, on a deployment
// several people use (the legacy token and acme's), with authoring set to
// setting.
func newCodeEnv(t *testing.T, mode authz.Mode, setting string) *env {
	t.Helper()
	e := newEnvWith(t, mode, func(cfg *config.Config, st store.Store) ([]tools.Tool, func(*lchttp.Server)) {
		cfg.Env.CodeJSAuthoring = setting
		cfg.Providers = map[string]config.ProviderConfig{config.CodeJSProvider: {}}
		agents := &builtin.AgentDef{Store: st, Cfg: cfg, MaxDefinitionBytes: 131072, MaxDescriptionBytes: 8192, MaxCodeBytes: 262144}
		return []tools.Tool{agents}, func(s *lchttp.Server) {
			s.SetTeamDefTool(&builtin.TeamDef{Store: st, Agents: agents, MaxDefinitionBytes: 1 << 20, MaxDescriptionBytes: 8192})
			s.SetHookDefTool(&builtin.HookDef{Store: st, Cfg: cfg, MaxDescriptionBytes: 8192,
				CompileCode: func(context.Context, string) error { return nil }})
		}
	})
	e.setup()
	return e
}

// codeCreate is a create of name holding code, per family that can.
func codeCreate(t *testing.T, family, name string) call {
	t.Helper()
	agent := map[string]any{"provider": "code-js", "code_body": codeBody}
	overlay := map[string]any{
		"agentdef": agent,
		"hookdef":  map[string]any{"event": "pre", "body": map[string]any{"kind": "code-js", "code": codeBody}},
		"teamdef": map[string]any{
			"entry": "work", "local": map[string]any{"agents": map[string]any{"worker": agent}},
			"states": []any{
				map[string]any{"state": "work", "handler": map[string]any{"kind": "agent", "agent": "./worker"}},
				map[string]any{"state": "done", "handler": map[string]any{"kind": "terminal"}},
			},
			"transitions": []any{map[string]any{"from": "work", "to": "done", "on": "success"}},
		},
	}[family]
	raw, err := json.Marshal(map[string]any{"op": "create", "name": name, "overlay": overlay})
	if err != nil {
		t.Fatal(err)
	}
	rpc := map[string]func(loomcyclepb.LoomcycleClient) rpcFn{
		"agentdef": func(c loomcyclepb.LoomcycleClient) rpcFn { return c.AgentDef },
		"teamdef":  func(c loomcyclepb.LoomcycleClient) rpcFn { return c.TeamDef },
		"hookdef":  func(c loomcyclepb.LoomcycleClient) rpcFn { return c.HookDef },
	}[family]
	return call{family: family, input: string(raw), method: http.MethodPost, path: "/v1/_" + family, body: string(raw), grpc: rpc}
}

// New code of a tenant operator, and of a member, is refused alike on every
// transport, in each one's own way of saying so, and admitted once the operator
// opened it to them. A run's own call is TestCodeAuthors_ARunIsRefusedByItsTools
// in internal/api/http.
func TestCodeAuthoring_OneAnswerOnEveryTransport(t *testing.T) {
	const refused = "code_authoring_restricted"
	for _, mode := range []authz.Mode{authz.ModeCompat, authz.ModeEnforce} {
		closed := newCodeEnv(t, mode, "")
		for _, who := range []struct{ name, bearer, setting string }{
			{"tenant operator", operator, "tenant"},
			{"member", member, "member"},
		} {
			open := newCodeEnv(t, mode, who.setting)
			for _, family := range []string{"agentdef", "teamdef", "hookdef"} {
				t.Run(string(mode)+"/"+who.name+"/"+family, func(t *testing.T) {
					c := codeCreate(t, family, "coded")
					resp, raw := closed.do(c.method, c.path, who.bearer, c.body, nil)
					if resp.StatusCode != http.StatusForbidden || codeOf(raw) != refused {
						t.Errorf("http: %d %s", resp.StatusCode, raw)
					}
					ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+who.bearer)
					_, err := c.grpc(closed.grpc)(ctx, &loomcyclepb.SubstrateRequest{InputJson: []byte(c.input)})
					if st := status.Convert(err); st.Code() != codes.PermissionDenied || reasonOf(st) != refused {
						t.Errorf("grpc: %v (reason %q)", err, reasonOf(st))
					}
					if got := closed.viaMCP(who.bearer, c); got.allowed || got.code != refused {
						t.Errorf("mcp: allowed=%v %s", got.allowed, got.raw)
					}
					for transport, do := range map[string]func(string, call) outcome{"http": open.viaHTTP, "grpc": open.viaGRPC, "mcp": open.viaMCP} {
						if got := do(who.bearer, codeCreate(t, family, "coded-"+transport)); !got.allowed {
							t.Errorf("%s with the setting on %s: %s", transport, who.setting, got.raw)
						}
					}
				})
			}
		}
		for _, family := range []string{"agentdef", "teamdef", "hookdef"} {
			for transport, do := range map[string]func(string, call) outcome{"http": closed.viaHTTP, "grpc": closed.viaGRPC, "mcp": closed.viaMCP} {
				if got := do(legacy, codeCreate(t, family, "ops-"+transport)); !got.allowed {
					t.Errorf("%s/%s over %s: the deployment's operator was refused: %s", mode, family, transport, got.raw)
				}
			}
		}
	}
}

func reasonOf(st *status.Status) string {
	for _, d := range st.Details() {
		if ei, ok := d.(*errdetails.ErrorInfo); ok {
			return ei.GetReason()
		}
	}
	return ""
}

// What a UI reads before it opens an editor, and what the operator reads: a
// tenant's operator learns whether its save would pass and nothing of the
// deployment.
func TestCodeAuthoring_WhoIsToldWhat(t *testing.T) {
	e := newCodeEnv(t, authz.ModeCompat, "")
	may := func(bearer string) any {
		_, raw := e.do(http.MethodGet, "/v1/_me", bearer, "", nil)
		m, _ := decoded(raw).(map[string]any)
		caps, _ := m["capabilities"].(map[string]any)
		return caps["code_authoring"]
	}
	if got := may(operator); got != false {
		t.Errorf("a tenant operator's capability = %v, want false", got)
	}
	if got := may(legacy); got != true {
		t.Errorf("the deployment operator's capability = %v, want true", got)
	}
	if resp, raw := e.do(http.MethodGet, "/v1/_code_authoring", operator, "", nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a tenant operator read the deployment's report: %d %s", resp.StatusCode, raw)
	}
	resp, raw := e.do(http.MethodGet, "/v1/_code_authoring", legacy, "", nil)
	if m, _ := decoded(raw).(map[string]any); resp.StatusCode != http.StatusOK || m["value"] != "admin" || m["explicit"] != false || m["principals"] != float64(5) {
		t.Errorf("the operator's report: %d %s", resp.StatusCode, raw)
	} else if reason, _ := m["reason"].(string); !strings.Contains(reason, "closed; set the value explicitly to reopen") {
		t.Errorf("the operator is not told how to reopen it: %q", reason)
	}
	_, raw = e.do(http.MethodPost, "/v1/_authz/explain", operator,
		`{"action":{"name":"author"},"resource":{"type":"def","id":"agent/coded"}}`, nil)
	if !strings.Contains(string(raw), "code_authoring_restricted") {
		t.Errorf("explain does not name the gate: %s", raw)
	}
}
