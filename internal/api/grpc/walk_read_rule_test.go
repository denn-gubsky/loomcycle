package grpc

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The gRPC reads show a colleague's walk as the HTTP ones do: by a rule on its
// label, without its content, and not at all without the rule.
func TestGrpcWalkRead_ARuleShowsAColleaguesWalkWithoutItsContent(t *testing.T) {
	adapter, st := tenantTestServer(t)
	walk := seedLabelledWalk(t, st, "acme", "alice", "dev", "p_81")
	other := seedLabelledWalk(t, st, "acme", "alice", "dev", "p_9")
	if err := st.FinishRun(context.Background(), walk, store.RunCancelled, "secret_typed_reason",
		store.Usage{Result: json.RawMessage(`{"final_text":"SECRET answer","terminal":"done"}`)}, "SECRET error"); err != nil {
		t.Fatal(err)
	}
	as := func(rules ...authz.Rule) context.Context {
		eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "acme", ID: "bob"}, Now: time.Now(),
			ACLs:     map[string]authz.ACLVersion{"l": {ACL: authz.ACL{Name: "l", Rules: rules}, Version: 1}},
			Bindings: []authz.Binding{{ACL: "l", SubjectKind: authz.SubjectTenant}}})
		if err != nil {
			t.Fatal(err)
		}
		return auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "acme", Subject: "bob",
			Scopes: []string{auth.ScopeRunsRead}, Effective: eff})
	}
	granted := as(authz.Rule{Effect: authz.Allow, Actions: []string{"read"}, Resources: []string{"walk:project/p_81"}})
	unrelated := as(authz.Rule{Effect: authz.Allow, Actions: []string{"run"}, Resources: []string{"agent:*"}})

	list, err := adapter.ListWalks(granted, &loomcyclepb.ListWalksRequest{})
	if err != nil || len(list.GetWalks()) != 1 {
		t.Fatalf("ListWalks = %v, %v; want the p_81 walk alone", list, err)
	}
	runs, err := adapter.ListWalkRuns(granted, &loomcyclepb.ListWalkRunsRequest{WalkId: walk})
	if err != nil || len(runs.GetAgents()) != 1 {
		t.Fatalf("ListWalkRuns = %v, %v; want the walk's own row", runs, err)
	}
	one, err := adapter.GetRun(granted, &loomcyclepb.GetRunRequest{RunId: walk})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []*loomcyclepb.Agent{list.GetWalks()[0], runs.GetAgents()[0], one} {
		if a.GetRunId() != walk || a.GetStatus() != "cancelled" || a.GetContent() != "withheld" || strings.Contains(strings.ToUpper(a.String()), "SECRET") || len(a.GetResult()) > 0 {
			t.Errorf("row = %v, want the walk without its content", a)
		}
	}
	for name, err := range map[string]error{
		"another project's walk": func() error { _, e := adapter.GetRun(granted, &loomcyclepb.GetRunRequest{RunId: other}); return e }(),
		"no rule":                func() error { _, e := adapter.GetRun(unrelated, &loomcyclepb.GetRunRequest{RunId: walk}); return e }(),
		"no rule, its runs": func() error {
			_, e := adapter.ListWalkRuns(unrelated, &loomcyclepb.ListWalkRunsRequest{WalkId: walk})
			return e
		}(),
	} {
		if status.Code(err) != codes.NotFound {
			t.Errorf("%s: %v, want NotFound", name, err)
		}
	}
	if list, err := adapter.ListWalks(unrelated, &loomcyclepb.ListWalksRequest{}); err != nil || len(list.GetWalks()) != 0 {
		t.Errorf("ListWalks with no rule = %v, %v; want none", list, err)
	}
}
