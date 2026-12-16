package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// TestMCPServerDefRoute_AMemberCannotRetireTheOperatorsActiveServer: over POST
// /v1/_mcpserverdef, a member token retiring the tenant operator's ACTIVE MCP
// server — which would take its tools from every agent in the tenant — is
// refused, and the version stays live; the operator retires it.
func TestMCPServerDefRoute_AMemberCannotRetireTheOperatorsActiveServer(t *testing.T) {
	cfg := makeBaseConfig()
	cfg.Env.HTTPHostAllowlist = []string{"n8n.example.com"}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "mcp-retire.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(cfg, &stubResolver{}, []tools.Tool{}, concurrency.New(4, 4, 100*time.Millisecond), st)
	srv.SetMCPServerDefTool(&builtin.MCPServerDef{Store: st, Cfg: cfg, Registry: loommcp.NewDynamicRegistry(), MaxDefinitionBytes: 131072, MaxDescriptionBytes: 8192})

	post := func(p auth.Principal, body string) (int, string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/v1/_mcpserverdef", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r = r.WithContext(auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), p))
		rr := httptest.NewRecorder()
		srv.handleSubstrateMCPServerDef(rr, r)
		return rr.Code, rr.Body.String()
	}
	memberScopes, err := auth.GrantableUserScopes("tenant")
	if err != nil {
		t.Fatal(err)
	}
	ops := auth.Principal{TenantID: "acme", Subject: "ops", Scopes: []string{auth.ScopeTenant}}
	member := auth.Principal{TenantID: "acme", Subject: "dev", Scopes: memberScopes}

	code, body := post(ops, `{"op":"create","name":"n8n","promote":true,"overlay":{"transport":"http","url":"https://n8n.example.com/mcp"}}`)
	if code != http.StatusOK {
		t.Fatalf("operator create = %d %s", code, body)
	}
	active, err := st.MCPServerDefGetActive(context.Background(), "acme", "n8n")
	if err != nil {
		t.Fatal(err)
	}
	retire := `{"op":"retire","def_id":"` + active.DefID + `","retired":true}`

	code, body = post(member, retire)
	if code == http.StatusOK || !strings.Contains(body, "held by an operator") {
		t.Errorf("member retire of the operator's active server = %d %s, want a holder refusal", code, body)
	}
	if row, err := st.MCPServerDefGet(context.Background(), active.DefID); err != nil || row.Retired {
		t.Errorf("after the member's retire: retired=%v err=%v, want still live", row.Retired, err)
	}
	if code, body := post(ops, retire); code != http.StatusOK {
		t.Errorf("operator retire = %d %s", code, body)
	}
}
