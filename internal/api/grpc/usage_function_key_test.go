package grpc

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The gRPC twins of the HTTP function-key report tests (RFC HZ).

const grpcFKAlpha = "app:project:alpha"

// seedFunctionKeyUsage records acme's alice and bob under two keys and none,
// and globex under alpha too; with old set, one more alpha row of bob's is
// archived.
func seedFunctionKeyUsage(t *testing.T, st store.Store, old bool) {
	t.Helper()
	ctx := context.Background()
	recent := time.Now().Add(-time.Hour)
	mk := func(tenant, user, key string, in int, ts time.Time) store.TokenUsageRow {
		return store.TokenUsageRow{RunID: "r-" + tenant + "-" + user, TenantID: tenant, UserID: user, Provider: "p", Model: "m",
			CredentialSource: "operator", InputTokens: in, Cost: float64(in), CostCurrency: "USD", TS: ts, FunctionKey: key}
	}
	rows := []store.TokenUsageRow{
		mk("acme", "alice", grpcFKAlpha, 1, recent),
		mk("acme", "bob", grpcFKAlpha, 10, recent),
		mk("acme", "bob", "app:project:beta", 100, recent),
		mk("acme", "alice", "", 1000, recent),
		mk("globex", "gus", grpcFKAlpha, 10000, recent),
	}
	if old {
		rows = append(rows, mk("acme", "bob", grpcFKAlpha, 20000, time.Now().Add(-40*24*time.Hour)))
	}
	for _, r := range rows {
		if err := st.RecordCallUsage(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if old {
		if _, err := st.RollupAndPruneUsage(ctx, time.Now().Add(-30*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
}

func grpcTokensByKey(rows []*loomcyclepb.UsageAggregate) map[string]int64 {
	out := map[string]int64{}
	for _, r := range rows {
		out[r.GetFunctionKey()] += r.GetInputTokens()
	}
	return out
}

func fkFilter(keys ...string) []*loomcyclepb.UsageFilter {
	return []*loomcyclepb.UsageFilter{{Dimension: "function_key", Values: keys}}
}

func TestGrpcUsageReport_GroupByFunctionKey(t *testing.T) {
	adapter, st := tenantTestServer(t)
	seedFunctionKeyUsage(t, st, false)
	resp, err := adapter.UsageReport(scopedCtx("acme", "ops", auth.ScopeTenant),
		&loomcyclepb.UsageReportRequest{GroupBy: []string{"function_key"}})
	if err != nil {
		t.Fatal(err)
	}
	got := grpcTokensByKey(resp.GetRows())
	if len(got) != 3 || got[grpcFKAlpha] != 11 || got["app:project:beta"] != 100 || got[""] != 1000 {
		t.Errorf("acme by function key = %v, want alpha 11, beta 100, \"\" 1000", got)
	}
}

func TestGrpcUsageReport_FilterByFunctionKey_ExactMatch(t *testing.T) {
	adapter, st := tenantTestServer(t)
	seedFunctionKeyUsage(t, st, false)
	op := scopedCtx("acme", "ops", auth.ScopeTenant)
	for name, c := range map[string]struct {
		keys []string
		want int64
	}{
		"exact":               {[]string{grpcFKAlpha}, 11},
		"prefix matches none": {[]string{"app:project"}, 0},
		"two keys are OR'd":   {[]string{grpcFKAlpha, "app:project:beta"}, 111},
		"a key with a comma":  {[]string{grpcFKAlpha + ",app:project:beta"}, 0},
	} {
		resp, err := adapter.UsageReport(op, &loomcyclepb.UsageReportRequest{GroupBy: []string{"model"}, Filters: fkFilter(c.keys...)})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var got int64
		for _, r := range resp.GetRows() {
			got += r.GetInputTokens()
		}
		if got != c.want {
			t.Errorf("%s: function_key=%v = %d tokens, want %d", name, c.keys, got, c.want)
		}
	}
}

func TestGrpcUsageReport_FunctionKeySpansDetailAndArchive(t *testing.T) {
	adapter, st := tenantTestServer(t)
	seedFunctionKeyUsage(t, st, true)
	resp, err := adapter.UsageReport(scopedCtx("acme", "ops", auth.ScopeTenant),
		&loomcyclepb.UsageReportRequest{GroupBy: []string{"function_key"}, Filters: fkFilter(grpcFKAlpha)})
	if err != nil {
		t.Fatal(err)
	}
	if got := grpcTokensByKey(resp.GetRows()); len(got) != 1 || got[grpcFKAlpha] != 20011 {
		t.Errorf("alpha across detail and archive = %v, want 20011", got)
	}
}

func TestGrpcUsageReport_MemberStillPinnedToOwnRows_WithFunctionKey(t *testing.T) {
	adapter, st := tenantTestServer(t)
	seedFunctionKeyUsage(t, st, false)
	member := scopedCtx("acme", "alice", auth.ScopeRunsRead)
	for _, req := range []*loomcyclepb.UsageReportRequest{
		{GroupBy: []string{"function_key"}, Filters: fkFilter(grpcFKAlpha)},
		{GroupBy: []string{"user", "function_key"}, Filters: append(fkFilter(grpcFKAlpha),
			&loomcyclepb.UsageFilter{Dimension: "user", Values: []string{"bob"}})},
	} {
		resp, err := adapter.UsageReport(member, req)
		if err != nil {
			t.Fatal(err)
		}
		if got := grpcTokensByKey(resp.GetRows()); got[grpcFKAlpha] != 1 {
			t.Errorf("member's alpha = %v, want alice's 1 only", got)
		}
		for _, r := range resp.GetRows() {
			if r.GetUserId() == "bob" {
				t.Errorf("a member read a colleague's row %+v", r)
			}
		}
	}
}

func TestGrpcUsageReport_FunctionKeyNeverCrossesTenants(t *testing.T) {
	adapter, st := tenantTestServer(t)
	seedFunctionKeyUsage(t, st, false)
	for _, req := range []*loomcyclepb.UsageReportRequest{
		{GroupBy: []string{"tenant", "function_key"}, Filters: fkFilter(grpcFKAlpha)},
		{GroupBy: []string{"tenant", "function_key"}, Filters: fkFilter(grpcFKAlpha), Tenant: "globex"},
	} {
		resp, err := adapter.UsageReport(scopedCtx("acme", "ops", auth.ScopeTenant), req)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range resp.GetRows() {
			if r.GetTenantId() != "acme" {
				t.Errorf("row %+v reaches beyond acme", r)
			}
		}
		if got := grpcTokensByKey(resp.GetRows()); got[grpcFKAlpha] != 11 {
			t.Errorf("acme under alpha = %v, want 11", got)
		}
	}
}

func TestGrpcUsageReport_FunctionKeyFilterTooLongRefused(t *testing.T) {
	adapter, _ := tenantTestServer(t)
	_, err := adapter.UsageReport(scopedCtx("acme", "ops", auth.ScopeTenant), &loomcyclepb.UsageReportRequest{
		Filters: fkFilter(strings.Repeat("k", store.UsageFunctionKeyMaxLen+1))})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "function_key") {
		t.Errorf("an over-long key = %v, want InvalidArgument naming function_key", err)
	}
}
