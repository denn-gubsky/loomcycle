package lifecycle

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/workspace/egress"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
)

// G43: a name a workspace holds that is no route at all is refused saying
// so — no operator route, tenant routes off or none of that name — not as a
// route the workspace's grant leaves out, which keeps its own line.

func TestFeedFetch_ANameThatIsNoRouteSaysNoRouteExistsNotThatTheWorkspaceLacksIt(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	up := newCountingUpstream(t)
	f.m.SetEgress(testProxy(t, f.m, nil, egress.Limits{}), OperatorRoutes(map[string]config.EgressRoute{
		"weather": {URL: up.URL + "/wx/"},
		"secret":  {URL: up.URL + "/secret/"},
	}))
	o := f.run(t, "alice")
	row, err := f.m.Open(context.Background(), o, OpenRequest{Name: "board", Toolchains: []string{"python"}, Egress: []string{"weather", "weather-api"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	line := feedLine(t, mustFail(f.m.FeedFetch(ctx, row.TenantID, row.ID, "weather-api", "v1")))
	if !strings.Contains(line, `no route named "weather-api" exists`) || !strings.Contains(line, "tenant routes are off") ||
		strings.Contains(line, "this workspace holds") {
		t.Fatalf("tenant routes off: line %q", line)
	}
	// Left out by the workspace's grant: the line it always had.
	if line := feedLine(t, mustFail(f.m.FeedFetch(ctx, row.TenantID, row.ID, "secret", "v1"))); !strings.Contains(line, `route "secret" is not one this workspace holds`) {
		t.Fatalf("a route the workspace does not hold: %q", line)
	}

	// Tenant routes on: another tenant's route of the name reads as none.
	f.m.SetTenantRoutes(f.st, nil)
	tenantRoute(t, f, "other", "weather-api", up.URL+"/other/", "")
	line = feedLine(t, mustFail(f.m.FeedFetch(ctx, row.TenantID, row.ID, "weather-api", "v1")))
	if !strings.Contains(line, `no route named "weather-api" exists`) || !strings.Contains(line, "this tenant has no route of that name") {
		t.Fatalf("tenant routes on: line %q", line)
	}
	if n := up.hits.Load(); n != 0 {
		t.Fatalf("the upstream was reached %d times", n)
	}
}

// UnresolvedRoutes answers what Egress meets: an operator route and the
// tenant's own route resolve, another tenant's does not, and its reason is
// the one a request through it is refused with.
func TestUnresolvedRoutes_AgreesWithWhatARequestMeets(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	up := newCountingUpstream(t)
	tenantEgress(t, f, up, nil, map[string]config.EgressRoute{"weather": {URL: up.URL + "/wx/"}}, nil)
	o := f.run(t, "alice")
	tenantRoute(t, f, o.TenantID, "crm", up.URL+"/crm/", "")
	tenantRoute(t, f, "other", "theirs", up.URL+"/theirs/", "")
	names := []string{"weather", "crm", "theirs"}
	missing, err := f.m.UnresolvedRoutes(context.Background(), o.TenantID, false, names)
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 1 || missing["theirs"] == "" {
		t.Fatalf("missing = %v, want only theirs", missing)
	}
	row, err := f.m.Open(context.Background(), o, OpenRequest{Name: "w", Toolchains: []string{"python"}, Egress: names})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := send(t, f.m, row, "theirs"); refusalReason(err) != missing["theirs"] {
		t.Fatalf("request refused %q, want %q", refusalReason(err), missing["theirs"])
	}
	for _, name := range []string{"weather", "crm"} {
		if _, _, err := send(t, f.m, row, name); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
