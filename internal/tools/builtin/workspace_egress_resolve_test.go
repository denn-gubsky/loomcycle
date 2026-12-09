package builtin

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// G43: a workspace.egress name that is no route is told at open and at a
// route feed's declaration, through the resolution a request out meets
// (lifecycle.Manager.UnresolvedRoutes), not only later as a feed's status.

// refusalDetail is a refused call's detail.
func refusalDetail(t *testing.T, res tools.Result) string {
	t.Helper()
	if !res.IsError {
		t.Fatalf("answered %s, want a refusal", res.Text)
	}
	_, detail := refusalParts(res)
	return detail
}

// operatorRoutes sets the fixture's operator routes to its defaults plus
// extra.
func (f *wsFixture) operatorRoutes(extra map[string]config.EgressRoute) {
	routes := maps.Clone(wsFixtureRoutes)
	maps.Copy(routes, extra)
	f.tool.Manager.SetEgress(nil, lifecycle.OperatorRoutes(routes))
}

// tenantRouteRow writes a tenant's route straight to the store, as
// EgressRouteDef create would after its checks.
func (f *wsFixture) tenantRouteRow(t *testing.T, tenant, name string) {
	t.Helper()
	if _, err := f.st.EgressRouteDefCreate(context.Background(), store.EgressRouteDefRow{
		TenantID: tenant, Name: name, URL: "https://" + name + ".example/", Methods: []string{"GET"},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceEgress_OpenRefusesANamedRouteThatIsNoRoute(t *testing.T) {
	f := newWSFixture(t, lifecycle.Limits{})
	ctx := f.runCtx(t, "alice", "", polEgress(wsFull, "pypi", "weather-api"))
	res := f.call(t, ctx, `{"op":"open","name":"w","egress":["pypi","weather-api"]}`)
	if c := refusalClass(res); c != "no_route" {
		t.Fatalf("a granted name that is no route: class %q (%s), want no_route", c, res.Text)
	}
	detail := refusalDetail(t, res)
	for _, want := range []string{`no route named "weather-api" exists`, "workspace.egress.routes", "workspace.egress.tenant_routes"} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail %q does not say %q", detail, want)
		}
	}
	if strings.Contains(detail, `"pypi"`) {
		t.Errorf("detail %q names a route that resolves", detail)
	}
	if rows, _ := f.st.WorkspaceListByOwnerRun(context.Background(), "acme", tools.RunID(ctx)); len(rows) != 0 {
		t.Fatalf("a refused open left %d rows", len(rows))
	}
	f.mustOK(t, ctx, `{"op":"open","name":"w","egress":["pypi"]}`)
	if got := f.rowEgress(t, ctx, "w"); !reflect.DeepEqual(got, []string{"pypi"}) {
		t.Errorf("open with a route that resolves recorded %v", got)
	}
}

func TestWorkspaceEgress_OpenWithoutEgressKeepsTheRoutesThatResolveAndWarnsOfTheRest(t *testing.T) {
	f := newWSFixture(t, lifecycle.Limits{})
	ctx := f.runCtx(t, "alice", "", polEgress(wsFull, "pypi", "weather-api", "npm"))
	res := f.mustOK(t, ctx, `{"op":"open","name":"w"}`)
	if got := f.rowEgress(t, ctx, "w"); !reflect.DeepEqual(got, []string{"pypi", "npm"}) {
		t.Errorf("open with no egress recorded %v, want the grant's routes that resolve", got)
	}
	var out struct {
		Egress   []string `json:"egress"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], `no route named "weather-api" exists`) {
		t.Errorf("warnings = %q, want one naming weather-api", out.Warnings)
	}
	// A grant whose routes all resolve says nothing.
	all := f.runCtx(t, "alice", "", polEgress(wsFull, "pypi"))
	if res := f.mustOK(t, all, `{"op":"open","name":"w"}`); strings.Contains(res.Text, "warnings") {
		t.Errorf("an open whose routes all resolve answered %s", res.Text)
	}
}

// Once the operator adds the route, or a tenant creates it with tenant
// routes on, the same call succeeds unchanged. Another tenant's route of
// that name reads exactly as no route at all: no oracle across tenants.
func TestWorkspaceEgress_ARouteAddedLaterIsAcceptedUnchanged(t *testing.T) {
	f := newWSFixture(t, lifecycle.Limits{})
	f.tool.Manager.SetTenantRoutes(f.st, nil)
	f.tenantRouteRow(t, "other", "weather-api")
	ctx := f.runCtx(t, "alice", "", polEgress(wsFull, "weather-api", "nobody-api", "maps-api"))
	const call = `{"op":"open","name":"w","egress":["weather-api"]}`

	theirs := refusalDetail(t, f.call(t, ctx, call))
	nobody := refusalDetail(t, f.call(t, ctx, `{"op":"open","name":"w","egress":["nobody-api"]}`))
	if !strings.Contains(theirs, "this tenant has no route of that name") {
		t.Errorf("tenant routes on: detail %q", theirs)
	}
	if strings.ReplaceAll(theirs, "weather-api", "X") != strings.ReplaceAll(nobody, "nobody-api", "X") {
		t.Errorf("another tenant's route reads unlike no route:\n%q\n%q", theirs, nobody)
	}

	f.tenantRouteRow(t, "acme", "weather-api")
	f.mustOK(t, ctx, call)
	if got := f.rowEgress(t, ctx, "w"); !reflect.DeepEqual(got, []string{"weather-api"}) {
		t.Errorf("after the tenant created it: recorded %v", got)
	}

	const mapsCall = `{"op":"open","name":"m","egress":["maps-api"]}`
	if c := refusalClass(f.call(t, ctx, mapsCall)); c != "no_route" {
		t.Fatalf("before the operator adds it: class %q", c)
	}
	f.operatorRoutes(map[string]config.EgressRoute{"maps-api": {URL: "https://maps.example/"}})
	f.mustOK(t, ctx, mapsCall)
}

// A route feed on a name its workspace holds but that reaches no route is
// refused at declaration, on op=feeds and on op=open, with the reason every
// fetch would fail with; a name the workspace does not hold is refused as
// before.
func TestSurface_RouteFeedOnANameThatIsNoRouteIsRefusedAtDeclaration(t *testing.T) {
	f, _ := feedFixture(t)
	ctx := f.feedCtx(t, "alice")
	pol := tools.PolicyOf(ctx)
	pol.Workspace.Egress = []string{"weather", "crm"}
	ctx = tools.WithRunPolicy(ctx, pol)
	f.mustOK(t, ctx, `{"op":"open","name":"board","egress":["weather"]}`)
	f.mustOK(t, ctx, `{"op":"open","name":"board2","egress":["weather"]}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":`+statTree+`}`)
	// The operator takes the route away after the workspaces opened.
	f.tool.Manager.SetEgress(nil, lifecycle.OperatorRoutes(map[string]config.EgressRoute{"crm": {URL: "https://crm.example/"}}))

	const feed = `{"kyiv": {"route": "weather", "every_s": 60, "pick": "/t", "into": "/t"}}`
	res := f.surfaceCall(t, ctx, `{"op":"feeds","workspace":"board","feeds":`+feed+`}`)
	if c := refusalClass(res); c != "no_route" {
		t.Fatalf("feeds on a name that is no route: class %q (%s)", c, res.Text)
	}
	if d := refusalDetail(t, res); !strings.Contains(d, `no route named "weather" exists`) || !strings.Contains(d, "kyiv") {
		t.Errorf("detail %q", d)
	}
	if _, ok := f.storedFeeds(t, ctx, "board"); ok {
		t.Fatal("a refused feed set was stored")
	}

	res = f.surfaceCall(t, ctx, `{"op":"open","workspace":"board2","tree":`+statTree+`,"feeds":`+feed+`}`)
	if c := refusalClass(res); c != "no_route" {
		t.Fatalf("open with a feed on a name that is no route: class %q (%s)", c, res.Text)
	}

	// Not held by the workspace: refused as before, naming the workspace.
	res = f.surfaceCall(t, ctx, `{"op":"feeds","workspace":"board","feeds":{"a": {"route": "crm", "every_s": 60, "pick": "/x", "into": "/x"}}}`)
	if d := refusalDetail(t, res); !strings.Contains(d, `workspace "board" holds no route "crm"`) {
		t.Errorf("a route the workspace does not hold: detail %q", d)
	}
}
