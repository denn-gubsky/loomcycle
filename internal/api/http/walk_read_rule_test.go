package http

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func walkRead(effect authz.Effect, resources ...string) authz.Rule {
	return authz.Rule{Effect: effect, Actions: []string{"read"}, Resources: resources}
}

// seedWalk writes a cancelled walk of user's with one member, both
// holding text in every field that carries any.
func seedWalk(t *testing.T, st store.Store, tenant, user string, labels map[string]string) (walkID, memberID string) {
	t.Helper()
	ctx := context.Background()
	mk := func(agent string, pc *store.ParentContext, parent string) string {
		sess, err := st.CreateSession(ctx, tenant, agent, user)
		if err != nil {
			t.Fatal(err)
		}
		r, err := st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: agent, UserID: user, TenantID: tenant, ParentRunID: parent,
			ParentContext: pc, RunConfig: json.RawMessage(`{"input":"SECRET spec"}`)})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.FinishRun(ctx, r.ID, store.RunCancelled, "secret_typed_reason", store.Usage{InputTokens: 7,
			Result: json.RawMessage(`{"final_text":"SECRET answer","terminal":"done"}`)}, "SECRET error"); err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	walkID = mk("team:dev", &store.ParentContext{Labels: labels}, "")
	return walkID, mk("a_"+walkID, &store.ParentContext{Labels: labels, WalkID: walkID, State: "qa"}, walkID)
}

// An operator's rule on a label shows a colleague the walks that carry it, and
// the runs in them, as rows without their content, in every rollout mode and on
// HTTP and the connector (MCP) alike.
func TestWalkRead_ARuleShowsAColleaguesWalkWithoutItsContent(t *testing.T) {
	srv, mux := runReadServer(t)
	walk, member1 := seedWalk(t, srv.store, "acme", "alice", map[string]string{"project": "p_81"})
	seedWalk(t, srv.store, "acme", "alice", map[string]string{"project": "p_9"})
	seedWalk(t, srv.store, "acme", "alice", nil)
	eff := memberBaselineSet(t, "acme", "bob", walkRead(authz.Allow, "walk:project/p_81"))

	get := func(ctx context.Context, path string) (int, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, newLocalRequest(http.MethodGet, path, nil).WithContext(ctx))
		return rec.Code, rec.Body.String()
	}
	for _, mode := range []authz.Mode{authz.ModeCompat, authz.ModeShadow, authz.ModeEnforce} {
		bob := authz.WithMode(auth.WithPrincipal(context.Background(), member("acme", "bob", eff)), mode)
		code, page, body := listWalksAs(t, mux, bob, nil)
		if code != http.StatusOK || !slices.Equal(walkIDs(page), []string{walk}) || page.NextCursor != "" {
			t.Fatalf("%s: GET /v1/walks = %d %s, want alice's p_81 walk alone", mode, code, body)
		}
		if w := page.Walks[0]; w.Content != "withheld" || w.Status != store.RunCancelled || w.UserID != "alice" || w.Terminal != "done" || w.StopReason != "cancelled" || w.ParentContext.Labels["project"] != "p_81" {
			t.Errorf("%s: row = %+v, want its status, starter, end state and labels, marked withheld", mode, w)
		}
		for _, path := range []string{"/v1/walks", "/v1/runs/" + walk, "/v1/runs/" + member1, "/v1/runs?walk_id=" + walk, "/v1/agents/a_" + walk} {
			code, body := get(bob, path)
			if code != http.StatusOK || strings.Contains(strings.ToUpper(body), "SECRET") || !strings.Contains(body, `"content":"withheld"`) {
				t.Errorf("%s: GET %s = %d %s, want the row without its content", mode, path, code, body)
			}
		}
		if code, body := get(bob, "/v1/runs?walk_id="+walk); strings.Count(body, `"withheld"`) != 2 {
			t.Errorf("%s: the walk's runs = %d %s, want both rows withheld", mode, code, body)
		}

		list, err1 := srv.ListWalks(bob, connector.WalkFilter{})
		runs, err2 := srv.ListWalkRuns(bob, walk, 0, "")
		byRun, err3 := srv.GetRunByRunID(bob, walk)
		byAgent, err4 := srv.GetRun(bob, "a_"+walk)
		for _, err := range []error{err1, err2, err3, err4} {
			if err != nil {
				t.Fatalf("%s: connector: %v", mode, err)
			}
		}
		rows := append(append(list.Runs, runs.Runs...), byRun, byAgent)
		b, _ := json.Marshal(rows)
		if len(rows) != 5 || strings.Contains(strings.ToUpper(string(b)), "SECRET") || strings.Count(string(b), `"withheld"`) != 5 {
			t.Errorf("%s: connector rows = %s, want 5 without content", mode, b)
		}
	}

	// The starter and an operator read all of it, and no row says otherwise.
	for who, ctx := range map[string]context.Context{
		"alice":    auth.WithPrincipal(context.Background(), member("acme", "alice", memberBaselineSet(t, "acme", "alice", walkRead(authz.Allow, "walk:*")))),
		"operator": principalCtx("acme", "op", auth.ScopeTenant),
	} {
		if code, body := get(ctx, "/v1/runs/"+walk); code != http.StatusOK || !strings.Contains(body, "SECRET answer") || strings.Contains(body, `"content"`) {
			t.Errorf("%s: GET /v1/runs/{walk} = %d %s, want it whole", who, code, body)
		}
	}
}

func TestWalkRead_WhoIsNotShownAColleaguesWalk(t *testing.T) {
	srv, mux := runReadServer(t)
	walk, _ := seedWalk(t, srv.store, "acme", "alice", map[string]string{"project": "p_81", "area": "legal"})
	plain, _ := seedWalk(t, srv.store, "acme", "alice", nil)
	foreign, _ := seedWalk(t, srv.store, "evil", "alice", map[string]string{"project": "p_81"})
	// An ordinary run whose parent_context says labels: no walk, so no row.
	sess, err := srv.store.CreateSession(context.Background(), "acme", "writer", "alice")
	if err != nil {
		t.Fatal(err)
	}
	chat, err := srv.store.CreateRun(context.Background(), sess.ID, store.RunIdentity{AgentID: "a_chat", UserID: "alice", TenantID: "acme",
		ParentContext: &store.ParentContext{Labels: map[string]string{"project": "p_81"}}})
	if err != nil {
		t.Fatal(err)
	}

	set := func(rules ...authz.Rule) *authz.Effective { return memberBaselineSet(t, "acme", "bob", rules...) }
	isolated := member("acme", "bob", set(walkRead(authz.Allow, "walk:*")))
	isolated.Scopes = []string{auth.ScopeUser}
	limited := member("acme", "bob", set(walkRead(authz.Allow, "walk:*")))
	limited.Restrictions = auth.Restrictions{Agents: []string{"writer"}}
	notMine := false
	conditional := walkRead(authz.Allow, "walk:project/p_81")
	conditional.When = &authz.Condition{OwnerIsSelf: &notMine}

	for _, tc := range []struct {
		name string
		p    auth.Principal
		want bool
	}{
		{"no_rule", member("acme", "bob", set()), false},
		{"no_rules_could_be_read", member("acme", "bob", nil), false},
		{"another_value", member("acme", "bob", set(walkRead(authz.Allow, "walk:project/p_9"))), false},
		{"another_label", member("acme", "bob", set(walkRead(authz.Allow, "walk:plan/p_81"))), false},
		{"denied_by_a_second_label", member("acme", "bob", set(walkRead(authz.Allow, "walk:project/*"), walkRead(authz.Deny, "walk:area/legal"))), false},
		{"isolated", isolated, false},
		{"token_limited_to_other_agents", limited, false},
		{"another_tenant", member("other", "bob", memberBaselineSet(t, "other", "bob", walkRead(authz.Allow, "walk:*"))), false},
		{"every_walk", member("acme", "bob", set(walkRead(authz.Allow, "walk:*"))), true},
		{"every_value", member("acme", "bob", set(walkRead(authz.Allow, "walk:project/*"))), true},
		{"part_of_a_value", member("acme", "bob", set(walkRead(authz.Allow, "walk:project/p_8*"))), true},
		{"a_rule_with_a_condition", member("acme", "bob", set(conditional)), true},
	} {
		ctx := auth.WithPrincipal(context.Background(), tc.p)
		want, code := []string{}, http.StatusNotFound
		if tc.want {
			want, code = []string{walk}, http.StatusOK
		}
		if _, page, body := listWalksAs(t, mux, ctx, nil); !slices.Equal(walkIDs(page), want) {
			t.Errorf("%s: listed %v, want %v (%s)", tc.name, walkIDs(page), want, body)
		}
		if got, _ := getRun(t, mux, ctx, walk); got != code {
			t.Errorf("%s: GET the walk = %d, want %d", tc.name, got, code)
		}
		for what, id := range map[string]string{"a walk with no label": plain, "another tenant's walk": foreign, "an ordinary run": chat.ID} {
			if got, _ := getRun(t, mux, ctx, id); got != http.StatusNotFound {
				t.Errorf("%s: GET %s = %d, want 404", tc.name, what, got)
			}
		}
	}
}

// Reading the row opens nothing else: what was said stays closed, and nobody
// acts on the walk or a run in it.
func TestWalkRead_OpensNoContentAndNoAction(t *testing.T) {
	srv, mux := runReadServer(t)
	walk, inner := seedWalk(t, srv.store, "acme", "alice", map[string]string{"project": "p_81"})
	bob := auth.WithPrincipal(context.Background(), member("acme", "bob", memberBaselineSet(t, "acme", "bob", walkRead(authz.Allow, "walk:*"))))
	for _, id := range []string{walk, inner} {
		run, err := srv.store.GetRun(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct{ method, path, body string }{
			{"GET", "/v1/sessions/" + run.SessionID + "/transcript", ""},
			{"GET", "/v1/runs/" + id + "/stream", ""},
			{"GET", "/v1/runs/" + id + "/config", ""},
			{"GET", "/v1/runs/" + id + "/prompt", ""},
			{"GET", "/v1/runs?parent_run_id=" + id, ""},
			{"POST", "/v1/runs/" + id + "/input", `{"text":"hi"}`},
			{"POST", "/v1/runs/" + id + "/review", `{"decision":"approve"}`},
			{"POST", "/v1/runs/" + id + "/compact", `{}`},
			{"POST", "/v1/runs/" + id + "/cancel", `{}`},
			{"PATCH", "/v1/runs/" + id + "/config", `{"max_iterations":3}`},
			{"POST", "/v1/agents/" + run.AgentID + "/cancel", `{}`},
		} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, newLocalRequest(c.method, c.path, strings.NewReader(c.body)).WithContext(bob))
			if rec.Code < 400 || rec.Code == http.StatusInternalServerError || strings.Contains(rec.Body.String(), "SECRET") {
				t.Errorf("%s %s = %d %s, want it refused", c.method, c.path, rec.Code, rec.Body)
			}
		}
	}
}

// A page of the listing is filled from walks the caller may see, in order, and
// the cursor reaches the rest.
func TestWalkRead_TheListingPagesOverOwnAndColleaguesWalks(t *testing.T) {
	srv, mux := runReadServer(t)
	var want []string
	for i := range 6 {
		user, project := "alice", "p_81"
		if i%3 == 0 {
			user, project = "bob", "p_9" // his own, which no rule names
		}
		id, _ := seedWalk(t, srv.store, "acme", user, map[string]string{"project": project})
		want = append(want, id)
		seedWalk(t, srv.store, "acme", "alice", map[string]string{"project": "p_9"})
	}
	bob := auth.WithPrincipal(context.Background(), member("acme", "bob", memberBaselineSet(t, "acme", "bob", walkRead(authz.Allow, "walk:project/p_81"))))
	var got []string
	for cursor, pages := "", 0; ; pages++ {
		_, page, body := listWalksAs(t, mux, bob, url.Values{"limit": {"2"}, "cursor": {cursor}})
		for _, w := range page.Walks {
			got = append(got, w.RunID)
		}
		if cursor = page.NextCursor; cursor == "" {
			break
		}
		if pages > 10 {
			t.Fatalf("the listing does not end: %s", body)
		}
	}
	slices.Reverse(want)
	if !slices.Equal(got, want) {
		t.Errorf("listed %v, want %v", got, want)
	}
}

// walkRowReaders are the functions that show a colleague's labelled walk as a
// row without its content (RFC JQ). Every other function that asks who owns a
// run or a session keeps the ownership rule: a colleague's walk is not found.
var walkRowReaders = map[string]bool{
	"http.listWalks": true, "http.handleListWalks": true, "http.ListWalks": true,
	"http.walkRuns": true, "http.handleListRuns": true, "http.ListWalkRuns": true,
	"http.handleGetRun": true, "http.handleGetAgent": true, "http.GetRun": true, "http.GetRunByRunID": true,
	"http.walkSteps": true,
	"http.view":      true, // the stream of walks (walkStream)
	"grpc.GetRun":    true, "grpc.GetAgent": true, "grpc.ListWalkRuns": true, "grpc.ListWalks": true,
}

// walkOpeners are those that also serve what was said in such a run, to a
// caller whose rule has the verb open. Each records the read.
var walkOpeners = map[string]bool{
	"http.handleTranscript": true, "http.handleRunStream": true, "http.StreamRunEvents": true, "http.recheckRunAccess": true,
	"grpc.GetTranscript": true,
}

// TestWalkRead_EveryRunReaderSaysHowItTreatsAColleaguesWalk holds the list
// above to the code in both directions, and keeps the two rules apart: a
// function that asks walkaccess decides by it alone.
func TestWalkRead_EveryRunReaderSaysHowItTreatsAColleaguesWalk(t *testing.T) {
	asks := map[string]map[string]bool{}
	for _, dir := range []string{".", "../grpc", "../mcp", "../../a2a"} {
		fset := token.NewFileSet()
		pkgs, err := parser.ParseDir(fset, dir, func(fi fs.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
		if err != nil {
			t.Fatal(err)
		}
		for name, pkg := range pkgs {
			for _, f := range pkg.Files {
				for _, d := range f.Decls {
					fn, ok := d.(*ast.FuncDecl)
					if !ok {
						continue
					}
					ast.Inspect(fn, func(n ast.Node) bool {
						call, ok := n.(*ast.CallExpr)
						if !ok {
							return true
						}
						gate := ""
						switch x := call.Fun.(type) {
						case *ast.Ident:
							gate = x.Name
						case *ast.SelectorExpr:
							gate = x.Sel.Name
							if id, ok := x.X.(*ast.Ident); ok && id.Name == "walkaccess" && (gate == "Of" || gate == "SessionRuns") {
								gate = "walkaccess." + gate
							}
						}
						switch gate {
						case "walkaccess.Of", "walkaccess.SessionRuns", "runOwnershipOK", "sessionOwnershipOK", "OwnedRowVisible":
							key := name + "." + fn.Name.Name
							if asks[key] == nil {
								asks[key] = map[string]bool{}
							}
							asks[key][gate] = true
						}
						return true
					})
				}
			}
		}
	}
	if len(asks) < 30 {
		t.Fatalf("only %d functions ask who owns a run; the census no longer reads the code", len(asks))
	}
	for fn, gates := range asks {
		switch {
		case (gates["walkaccess.Of"] || gates["walkaccess.SessionRuns"]) && !walkRowReaders[fn] && !walkOpeners[fn]:
			t.Errorf("%s shows a colleague's walk and is in neither walkRowReaders nor walkOpeners", fn)
		case gates["walkaccess.Of"] && len(gates) > 1:
			t.Errorf("%s asks %v: decide by walkaccess alone", fn, fmt.Sprint(gates))
		}
	}
	for fn := range walkOpeners {
		if !asks[fn]["walkaccess.Of"] && !asks[fn]["walkaccess.SessionRuns"] {
			t.Errorf("%s is in walkOpeners and does not ask walkaccess", fn)
		}
	}
	for fn := range walkRowReaders {
		if !asks[fn]["walkaccess.Of"] {
			t.Errorf("%s is in walkRowReaders and does not ask walkaccess.Of", fn)
		}
	}
}
