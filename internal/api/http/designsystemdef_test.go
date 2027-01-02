package http

import (
	"bytes"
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
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// RFC HM Amendment 4 §A4.9: POST /v1/_designsystemdef, a tenant's stored
// design systems, for tenant operators only and confined to their tenant.

// designDefServer is a server with the DesignSystemDef tool and three
// tokens: tenant operators of acme and beta, and a plain member of acme.
func designDefServer(t *testing.T) *httptest.Server {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1}}
	cfg.Env.AuthToken = "test-token"
	cfg.Env.OperatorTokenPepper = testTokenPepper
	srv := New(cfg, &stubResolver{}, []tools.Tool{&builtin.DesignSystemDef{Store: st}}, concurrency.New(1, 1, time.Second), st)
	seedToken(t, st, "lct_acme_op", "acme", "acme-op", []string{auth.ScopeTenant}, time.Time{})
	seedToken(t, st, "lct_beta_op", "beta", "beta-op", []string{auth.ScopeTenant}, time.Time{})
	seedToken(t, st, "lct_acme_member", "acme", "acme-member", []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}, time.Time{})
	ts := httptest.NewServer(srv.Mux())
	t.Cleanup(ts.Close)
	return ts
}

func postDesignDef(t *testing.T, ts *httptest.Server, token string, in map[string]any) (int, map[string]any, string) {
	t.Helper()
	b, _ := json.Marshal(in)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/_designsystemdef", bytes.NewReader(b))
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

func wholeDesign(t *testing.T) map[string]any {
	t.Helper()
	raw, _ := fluid.BuiltinDesign("slate")
	var d map[string]any
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	delete(d, "name")
	d["label"] = "Brand"
	return d
}

func TestDesignSystemDefRoute_TenantOperatorWritesItsOwnDesigns(t *testing.T) {
	ts := designDefServer(t)
	code, out, raw := postDesignDef(t, ts, "lct_acme_op", map[string]any{"op": "create", "name": "brand", "design": wholeDesign(t)})
	if code != http.StatusOK || out["version"] != float64(1) || out["promoted"] != true {
		t.Fatalf("create: %d %s", code, raw)
	}
	id := out["def_id"]

	// Tenant beta's operator: the same def_id is not found, and the name is
	// free to be its own lineage.
	for _, in := range []map[string]any{
		{"op": "get", "def_id": id},
		{"op": "promote", "def_id": id},
		{"op": "retire", "def_id": id, "retired": true},
	} {
		_, _, raw := postDesignDef(t, ts, "lct_beta_op", in)
		if !strings.Contains(raw, "not found") {
			t.Errorf("beta %v: %s", in["op"], raw)
		}
	}
	if _, out, raw := postDesignDef(t, ts, "lct_beta_op", map[string]any{"op": "list"}); len(out["names"].([]any)) != 0 {
		t.Errorf("beta lists acme's designs: %s", raw)
	}
	if code, out, raw := postDesignDef(t, ts, "lct_beta_op", map[string]any{"op": "create", "name": "brand", "design": wholeDesign(t)}); code != http.StatusOK || out["version"] != float64(1) {
		t.Errorf("beta's own brand: %d %s", code, raw)
	}
	if _, out, raw := postDesignDef(t, ts, "lct_acme_op", map[string]any{"op": "list", "name": "brand"}); len(out["versions"].([]any)) != 1 {
		t.Errorf("acme's versions after beta's create: %s", raw)
	}
}

// A member is kept out of the route: the tenant's brand is its operators'.
func TestDesignSystemDefRoute_MemberIsRefused(t *testing.T) {
	ts := designDefServer(t)
	code, _, raw := postDesignDef(t, ts, "lct_acme_member", map[string]any{"op": "list"})
	if code != http.StatusForbidden {
		t.Fatalf("member: %d %s, want 403", code, raw)
	}
}
