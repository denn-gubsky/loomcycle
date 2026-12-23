package http

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A tenant operator reads its own tenant's media store whichever tenant it
// names, an admin any, and a member none.
func TestUsageMedia_IsConfinedToTheTenantAndItsOperator(t *testing.T) {
	ts, srv := usageReportServer(t, nil)
	seedToken(t, srv.store, "tok-alice", "acme", "alice", []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}, time.Time{})
	cfg := srv.cfg()
	cfg.Workspace.Surface.Media.Enabled = true
	cfg.Workspace.Surface.Media.MaxTenantMB = 3
	for tenant, size := range map[string]int{"acme": 100, "globex": 7} {
		data := make([]byte, size)
		sum := sha256.Sum256(data)
		if _, err := srv.store.SurfaceMediaPut(context.Background(), store.SurfaceMedia{TenantID: tenant, SHA256: hex.EncodeToString(sum[:]),
			MediaType: "image/png", Size: int64(size), Data: data}, 1000); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		bearer, query string
		want          usageMediaResponse
	}{
		{"tok-acme-op", "", usageMediaResponse{"acme", true, 100, 3 << 20}},
		{"tok-acme-op", "?tenant=globex", usageMediaResponse{"acme", true, 100, 3 << 20}},
		{"legacy-admin", "?tenant=globex", usageMediaResponse{"globex", true, 7, 3 << 20}},
		{"legacy-admin", "", usageMediaResponse{"", true, 0, 3 << 20}},
	} {
		code, body := bearerCall(t, ts, c.bearer, "GET", "/v1/_usage/media"+c.query, "")
		var got usageMediaResponse
		if err := json.Unmarshal([]byte(body), &got); code != http.StatusOK || err != nil || got != c.want {
			t.Errorf("%s %q: %d %s, want %+v", c.bearer, c.query, code, body, c.want)
		}
	}
	if code, body := bearerCall(t, ts, "tok-alice", "GET", "/v1/_usage/media", ""); code != http.StatusForbidden {
		t.Errorf("a member reads the tenant's media store: %d %s", code, body)
	}
}
