package hooks

import (
	"bytes"
	"context"
	"encoding/base64"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// A header credential with no allowed_urls is not sent, whoever wrote the
// hook: the callback is not called, the hook's fail_mode decides, and one
// warning names the hook and the credential. Through the real engine, for a
// $cred: and for the App config behind a $ghapp:.
func TestWebhook_AnUnrestrictedHeaderCredentialIsNotSent(t *testing.T) {
	var logged bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	var calls atomic.Int64
	callback := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(callback.Close)
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sealer, err := credential.NewSealer(base64.StdEncoding.EncodeToString(make([]byte, 32)), "")
	if err != nil {
		t.Fatal(err)
	}
	engine := credential.NewEngine(st, sealer)
	put := func(name string, list *[]string) {
		t.Helper()
		if _, err := engine.PutInline(context.Background(), credential.Identity{Scope: "tenant", Name: name}, "the-value", nil, list, nil); err != nil {
			t.Fatal(err)
		}
	}
	minter := credential.NewGitHubAppMinter(func(ctx context.Context, tenantID, agent, user, name, target string) (string, bool, error) {
		res, found, err := engine.ResolveFor(ctx, tenantID, agent, user, name, target)
		return res.Value, found, err
	}, nil)
	d := NewDispatcher(nil, callback.Client())
	d.SetHeaderSubstitute(func(ctx context.Context, s, targetURL string) (string, []string, error) {
		if credential.HasGHAppRef(s) {
			return minter.Substitute(ctx, "", "", "", s, targetURL, nil)
		}
		return engine.Substitute(ctx, "", "", "", s, targetURL, nil)
	})
	run := func(h Hook) PreOutcome {
		t.Helper()
		// As the operator's own yaml hook: no author is exempt.
		h.OperatorConfig, h.Owner, h.Phase, h.CallbackURL = true, "agent:w", PhasePre, callback.URL
		s := NewSet()
		mustRegister(t, s, &h)
		return d.RunPre(WithSet(context.Background(), s), Identity{Agent: "w"}, preCall())
	}
	header := func(v string) map[string]string { return map[string]string{"Authorization": v} }

	put("open", nil)
	for _, ref := range []string{"$cred:open", "$ghapp:open"} {
		out := run(Hook{Name: "closed", FailMode: FailClosed, Headers: header(ref)})
		if out.Deny == nil {
			t.Errorf("%s: a closed hook did not deny", ref)
		}
		if len(out.Decisions) != 1 || out.Decisions[0].Reason != "a header credential's allowed_urls do not cover the hook's url" {
			t.Errorf("%s: decisions = %+v", ref, out.Decisions)
		}
		if out := run(Hook{Name: "open", FailMode: FailOpen, Headers: header(ref)}); out.Deny != nil {
			t.Errorf("%s: an open hook denied: %+v", ref, out.Deny)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("the callback was called %d time(s)", n)
	}
	const warning = "hook not called"
	if n := strings.Count(logged.String(), warning); n != 2 {
		t.Errorf("%d warnings, want one for each of the two hooks:\n%s", n, &logged)
	}
	for _, line := range strings.Split(logged.String(), "\n") {
		if strings.Contains(line, warning) && !(strings.Contains(line, "agent:w/") && strings.Contains(line, `\"open\"`)) {
			t.Errorf("a warning does not name the hook and the credential: %s", line)
		}
	}
	if strings.Contains(logged.String(), "the-value") {
		t.Error("the credential's value was logged")
	}

	// Storing it again with a list that covers the callback is the repair.
	put("open", &[]string{callback.URL})
	if out := run(Hook{Name: "closed", FailMode: FailClosed, Headers: header("$cred:open")}); out.Deny != nil || calls.Load() != 1 {
		t.Errorf("after the repair: deny = %+v, calls = %d", out.Deny, calls.Load())
	}

	// A signing secret is not sent, so it needs no list.
	put("sign", nil)
	if out := run(Hook{Name: "signed", FailMode: FailClosed, SigningSecret: "$cred:sign"}); out.Deny != nil {
		t.Errorf("a signing secret with no allowed_urls was refused: %+v", out.Deny)
	}
}

// Every definition a hook is written in reaches a webhook only through
// Dispatcher.headers. This holds that shape: the resolver has two callers, the
// sent headers and the signing secret, and every struct that carries hooks is
// listed with where a header credential in it is checked at authoring.
func TestHeaderCredentials_EveryPathIsHeldToTheRule(t *testing.T) {
	carriers := map[string]string{
		// Written by an author.
		"internal/tools/builtin/agentdef.go:mergedDef":     "AgentDef.checkHooks",
		"internal/teamgraph/graph.go:Definition":           "TeamDef.hookCredentialIssues",
		"internal/teamgraph/graph.go:Handler":              "TeamDef.hookCredentialIssues",
		"internal/connector/types.go:ChannelCreateRequest": "Server.writeChannelHooks",
		"internal/connector/types.go:ChannelUpdateRequest": "Server.writeChannelHooks",
		"internal/config/config.go:AgentDef":               "yaml: only when called",
		"internal/config/config.go:Channel":                "yaml: only when called",
		"internal/api/http/server.go:runRequest":           "a run's own hooks may name no credential",
		"internal/api/http/server.go:messagesRequest":      "a run's own hooks may name no credential",
		"internal/connector/types.go:SpawnRunRequest":      "a run's own hooks may name no credential",
		// Carry what was checked above.
		"internal/runner/runner.go:RunInput":            "",
		"internal/channelhooks/worker.go:Def":           "",
		"internal/connector/types.go:ChannelDescriptor": "",
		"internal/teamrun/spawn.go:WalkHooks":           "",
		"internal/teamgraph/sign.go:teamContent":        "",
		"internal/agents/sign.go:AgentContent":          "",
		"internal/lookup/agent.go:SubstrateAgentDef":    "",
	}
	root := filepath.Join("..", "..")
	found := map[string]bool{}
	callers := map[string]int{}
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			for _, decl := range file.Decls {
				switch decl := decl.(type) {
				case *ast.GenDecl:
					for _, spec := range decl.Specs {
						ts, ok := spec.(*ast.TypeSpec)
						if !ok {
							continue
						}
						if s, ok := ts.Type.(*ast.StructType); ok && carriesHooks(s) {
							found[rel+":"+ts.Name.Name] = true
						}
					}
				case *ast.FuncDecl:
					ast.Inspect(decl, func(n ast.Node) bool {
						if c, ok := n.(*ast.CallExpr); ok {
							if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "headerSub" {
								callers[decl.Name.Name]++
							}
						}
						return true
					})
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if !maps.Equal(callers, map[string]int{"headers": 1, "signer": 1}) {
		t.Errorf("the credential resolver is called from %v; a header must be resolved in Dispatcher.headers", callers)
	}
	for _, c := range slices.Sorted(maps.Keys(found)) {
		if _, ok := carriers[c]; !ok {
			t.Errorf("%s carries hooks and is not listed: check its header credentials when it is written, then add it", c)
		}
	}
	for _, c := range slices.Sorted(maps.Keys(carriers)) {
		if !found[c] {
			t.Errorf("%s is listed and carries no hooks", c)
		}
	}
}

func carriesHooks(s *ast.StructType) bool {
	for _, f := range s.Fields.List {
		typ := f.Type
		if star, ok := typ.(*ast.StarExpr); ok {
			typ = star.X
		}
		if sel, ok := typ.(*ast.SelectorExpr); ok && (sel.Sel.Name == "EventHooks" || sel.Sel.Name == "ToolHooks") {
			return true
		}
	}
	return false
}
