package http

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A member reads only its own usage: whatever it groups by or filters on,
// no row of a colleague comes back, on the report and on the speed figures.
// Its tenant operator still sees everyone (review 2026-11-29 B-2, ruling R9).
func TestUsageReport_AMemberSeesOnlyItsOwnRows(t *testing.T) {
	now := time.Now().UTC()
	ts, srv := usageReportServer(t, []store.TokenUsageRow{
		{RunID: "r1", TenantID: "acme", UserID: "alice", AgentID: "helper", Provider: "p", Model: "alice-model",
			CredentialSource: "operator", InputTokens: 1, DurationMs: 100, TS: now.Add(-time.Minute)},
		{RunID: "r2", TenantID: "acme", UserID: "bob", AgentID: "secret-agent", Provider: "p", Model: "bob-model",
			CredentialSource: "operator", InputTokens: 7, DurationMs: 100, TS: now.Add(-time.Minute)},
	})
	seedToken(t, srv.store, "tok-alice", "acme", "alice", []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}, time.Time{})
	for _, path := range []string{
		"/v1/_usage?group_by=user,agent",
		"/v1/_usage?group_by=user&user=bob",
		"/v1/_usage?group_by=model",
	} {
		code, rep := decodeUsage(t, ts, "tok-alice", path)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d", path, code)
		}
		for _, r := range rep.Rows {
			if r.UserID == "bob" || r.InputTokens > 1 || r.Model == "bob-model" {
				t.Errorf("%s: a member read a colleague's row %+v", path, r)
			}
		}
	}
	code, body := bearerCall(t, ts, "tok-alice", "GET", "/v1/_usage/speed?user=bob", "")
	if code != http.StatusOK || strings.Contains(body, "bob-model") {
		t.Errorf("speed as a member = %d %s, want alice's figures only", code, body)
	}
	code, rep := decodeUsage(t, ts, "tok-acme-op", "/v1/_usage?group_by=user")
	if code != http.StatusOK || len(rep.Rows) != 2 {
		t.Errorf("the tenant operator's report = %d %+v, want both users", code, rep.Rows)
	}
}
