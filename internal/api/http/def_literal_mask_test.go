package http

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// Over the real routes: a literal header of an MCP server or hook definition
// is answered to neither a member nor the operator who wrote it.
func TestLiteralDefRoutes_NobodyReadsALiteralHeader(t *testing.T) {
	const literal = "dummy-literal-value-1"
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1}}
	cfg.Env.AuthToken = "test-token"
	cfg.Env.OperatorTokenPepper = testTokenPepper
	cfg.Env.HTTPHostAllowlist = []string{"peer.example"}
	srv := New(cfg, &stubResolver{}, []tools.Tool{}, concurrency.New(1, 1, time.Second), st)
	srv.SetMCPServerDefTool(&builtin.MCPServerDef{Store: st, Cfg: cfg, Registry: loommcp.NewDynamicRegistry()})
	srv.SetHookDefTool(&builtin.HookDef{Store: st, Cfg: cfg})
	seedToken(t, st, "lct_op", "acme", "ops", []string{auth.ScopeTenant}, time.Time{})
	seedToken(t, st, "lct_dev", "acme", "dev", []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}, time.Time{})
	ts := httptest.NewServer(srv.Mux())
	t.Cleanup(ts.Close)

	post := func(route, token, body string) string {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/"+route, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s = %d %s", route, body, resp.StatusCode, raw)
		}
		if strings.Contains(string(raw), literal) {
			t.Errorf("%s answers the literal to %s: %s", route, body, raw)
		}
		return string(raw)
	}
	for route, overlay := range map[string]string{
		"_mcpserverdef": `{"transport":"http","url":"https://peer.example/mcp","headers":{"Authorization":"Bearer ` + literal + `"}}`,
		"_hookdef":      `{"event":"pre","body":{"kind":"http","url":"https://peer.example/hook","headers":{"Authorization":"Bearer ` + literal + `"}}}`,
	} {
		var row struct {
			DefID string `json:"def_id"`
		}
		made := post(route, "lct_op", `{"op":"create","name":"peer","overlay":`+overlay+`}`)
		if err := json.Unmarshal([]byte(made), &row); err != nil || row.DefID == "" {
			t.Fatalf("create: %v %s", err, made)
		}
		for _, token := range []string{"lct_op", "lct_dev"} {
			for _, in := range []string{`{"op":"get","def_id":"` + row.DefID + `"}`, `{"op":"list","name":"peer"}`} {
				if raw := post(route, token, in); !strings.Contains(raw, "literal value hidden by loomcycle") {
					t.Errorf("%s shows no mask for %s: %s", route, in, raw)
				}
			}
		}
	}
}
