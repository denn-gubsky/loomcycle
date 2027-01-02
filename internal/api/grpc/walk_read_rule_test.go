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

// With the verb open, the gRPC reads show what was said, recorded, and refuse
// when the record cannot be made.
func TestGrpcWalkOpen_ARuleShowsWhatWasSaidAndRecordsIt(t *testing.T) {
	adapter, st := tenantTestServer(t)
	ctx := context.Background()
	walk := seedLabelledWalk(t, st, "acme", "alice", "dev", "p_81")
	run, err := st.GetRun(ctx, walk)
	if err != nil {
		t.Fatal(err)
	}
	later, err := st.CreateRun(ctx, run.SessionID, store.RunIdentity{AgentID: "a_later", UserID: "alice", TenantID: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []struct{ run, typ, text string }{
		{walk, "system_prompt", "MEMORY"}, {walk, "prompt_snapshot", "MEMORY"}, {walk, "text", "said"}, {later.ID, "text", "PRIVATE"},
	} {
		if err := st.AppendEvent(ctx, e.run, e.typ, []byte(`{"text":"`+e.text+`"}`)); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.FinishRun(ctx, walk, store.RunCompleted, "", store.Usage{Result: json.RawMessage(`{"final_text":"the answer"}`)}, ""); err != nil {
		t.Fatal(err)
	}
	as := func(verb string) context.Context {
		eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "acme", ID: "bob"}, Now: time.Now(),
			ACLs: map[string]authz.ACLVersion{"l": {Version: 1, ACL: authz.ACL{Name: "l", Rules: []authz.Rule{
				{Effect: authz.Allow, Actions: []string{verb}, Resources: []string{"walk:project/p_81"}}}}}},
			Bindings: []authz.Binding{{ACL: "l", SubjectKind: authz.SubjectTenant}}})
		if err != nil {
			t.Fatal(err)
		}
		return auth.WithPrincipal(ctx, auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeRunsRead}, Effective: eff})
	}
	transcript := &loomcyclepb.GetTranscriptRequest{SessionId: run.SessionID}

	if _, err := adapter.GetTranscript(as("open"), transcript); status.Code(err) != codes.Unavailable {
		t.Errorf("GetTranscript with no recorder: %v, want Unavailable", err)
	}
	if _, err := adapter.GetRun(as("open"), &loomcyclepb.GetRunRequest{RunId: walk}); status.Code(err) != codes.Unavailable {
		t.Errorf("GetRun with no recorder: %v, want Unavailable", err)
	}
	var reads []string
	adapter.walkOpened = func(_ context.Context, r store.Run, what string) error {
		reads = append(reads, what+" "+r.ID)
		return nil
	}
	tr, err := adapter.GetTranscript(as("open"), transcript)
	if err != nil || len(tr.GetEvents()) != 1 || !strings.Contains(string(tr.GetEvents()[0].GetPayload()), "said") {
		t.Errorf("GetTranscript = %v, %v; want the walk's own words alone", tr, err)
	}
	one, err := adapter.GetRun(as("open"), &loomcyclepb.GetRunRequest{RunId: walk})
	if err != nil || one.GetContent() != "" || !strings.Contains(string(one.GetResult()), "the answer") {
		t.Errorf("GetRun = %v, %v; want it whole", one, err)
	}
	list, err1 := adapter.ListWalks(as("open"), &loomcyclepb.ListWalksRequest{})
	runs, err2 := adapter.ListWalkRuns(as("open"), &loomcyclepb.ListWalkRunsRequest{WalkId: walk})
	if err1 != nil || err2 != nil || len(list.GetWalks()) != 1 || len(runs.GetAgents()) != 1 {
		t.Fatalf("listings = %v, %v, %v, %v", list, err1, runs, err2)
	}
	for _, a := range []*loomcyclepb.Agent{list.GetWalks()[0], runs.GetAgents()[0]} {
		if a.GetContent() != "withheld" || len(a.GetResult()) > 0 {
			t.Errorf("list row = %v, want it without content: the read is not recorded", a)
		}
	}
	if got := strings.Join(reads, ","); got != "transcript "+walk+",run "+walk {
		t.Errorf("recorded %q", got)
	}
	if _, err := adapter.GetTranscript(as("read"), transcript); status.Code(err) != codes.NotFound {
		t.Errorf("GetTranscript with read alone: %v, want NotFound", err)
	}
}
