package http

import (
	"bytes"
	"encoding/base64"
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
	"github.com/denn-gubsky/loomcycle/internal/fluid/shell"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// RFC HM Amendment 5 §A5.1: POST /v1/_fontdef, a tenant's own WOFF2 fonts,
// for tenant operators only and confined to their tenant.

// fontDefServer is a server with the FontDef tool in its dedicated slot and
// three tokens: tenant operators of acme and beta, and a member of acme.
func fontDefServer(t *testing.T) *httptest.Server {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1}}
	cfg.Env.AuthToken = "test-token"
	cfg.Env.OperatorTokenPepper = testTokenPepper
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), st)
	srv.SetFontDefTool(&builtin.FontDef{Store: st})
	seedToken(t, st, "lct_acme_op", "acme", "acme-op", []string{auth.ScopeTenant}, time.Time{})
	seedToken(t, st, "lct_beta_op", "beta", "beta-op", []string{auth.ScopeTenant}, time.Time{})
	seedToken(t, st, "lct_acme_member", "acme", "acme-member", []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}, time.Time{})
	ts := httptest.NewServer(srv.Mux())
	t.Cleanup(ts.Close)
	return ts
}

func postFontDef(t *testing.T, ts *httptest.Server, token string, in map[string]any) (int, map[string]any, string) {
	t.Helper()
	b, _ := json.Marshal(in)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/_fontdef", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out, string(raw)
}

func bundledInterB64(t *testing.T) string {
	t.Helper()
	for _, n := range shell.FontNames() {
		if strings.HasPrefix(n, "inter.") {
			b, _, _ := shell.Font(n)
			return base64.StdEncoding.EncodeToString(b)
		}
	}
	t.Fatal("no bundled Inter")
	return ""
}

func TestFontDefRoute_TenantOperatorUploadsItsOwnFonts(t *testing.T) {
	ts := fontDefServer(t)
	post := func(token string, in map[string]any) (int, map[string]any, string) {
		t.Helper()
		return postFontDef(t, ts, token, in)
	}
	face := bundledInterB64(t)
	code, out, raw := post("lct_acme_op", map[string]any{"op": "create", "name": "acme-sans", "family": "Acme Sans", "license": "OFL-1.1",
		"faces": []map[string]any{{"weight": 400, "style": "normal", "data": face}}})
	if code != http.StatusOK || out["version"] != float64(1) || out["created_by"] != "acme-op" {
		t.Fatalf("create: %d %.300s", code, raw)
	}
	sha := out["definition"].(map[string]any)["faces"].([]any)[0].(map[string]any)["sha256"]
	if _, out, raw := post("lct_acme_op", map[string]any{"op": "face", "sha256": sha}); out["data"] != face {
		t.Errorf("acme's face read back: %.200s", raw)
	}
	for _, in := range []map[string]any{
		{"op": "get", "def_id": out["def_id"]},
		{"op": "get", "name": "acme-sans"},
		{"op": "face", "sha256": sha},
	} {
		if _, _, raw := post("lct_beta_op", in); !strings.Contains(raw, "not found") {
			t.Errorf("beta %v: %.200s", in["op"], raw)
		}
	}
	if _, out, raw := post("lct_beta_op", map[string]any{"op": "list"}); len(out["names"].([]any)) != 0 || out["used_bytes"] != float64(0) {
		t.Errorf("beta lists acme's fonts: %s", raw)
	}
}

// A member is kept out of the route (D25).
func TestFontDefRoute_MemberIsRefused(t *testing.T) {
	ts := fontDefServer(t)
	code, _, raw := postFontDef(t, ts, "lct_acme_member", map[string]any{"op": "list"})
	if code != http.StatusForbidden {
		t.Fatalf("member: %d %s, want 403", code, raw)
	}
}
