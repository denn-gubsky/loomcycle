package http

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// Operator authority belongs to the CALLER of an operator plane (the HTTP,
// gRPC and MCP substrate surfaces), never to a model-driven run that call
// happens to start. A TeamDef op=run is such a call: its walk spawns members
// from the plane's ctx, so whatever the plane stamped and the spawn boundary
// did not replace reached every member and every run under it.

// The child of a ctx carrying every operator-plane marker carries none of them.
// The parent is built by the real HTTP operator plane (open mode, so the
// unauthenticated-operator marker is on it too).
func TestPrepareSubRun_ChildCarriesNoOperatorPlaneAuthority(t *testing.T) {
	h := newReviewHarness(t)
	parent := tools.WithRunID(substrateAdminCtx(authz.WithMode(context.Background(), authz.ModeCompat)), "r_walk")
	if tools.CallerTier(parent) != tools.TierOperatorPlane || !tools.IsUnauthenticatedOperator(parent) ||
		!tools.OperatorTokenDefPolicy(parent).Admin || len(tools.ScheduleDefPolicy(parent).Scopes) == 0 {
		t.Fatal("fixture: the operator plane no longer stamps what this test strips; re-derive the fixture")
	}
	prep, err := h.srv.prepareSubRunValues(parent, "writer", nameFromAgentTool, "", "go", "", false, func(providers.Event) {}, nil, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer prep.cleanup()
	child := prep.LoopCtx

	if tier := tools.CallerTier(child); tier != tools.TierRun {
		t.Errorf("child's caller tier = %s, want run", tier)
	}
	if tools.IsUnauthenticatedOperator(child) {
		t.Error("child is marked as the unauthenticated operator")
	}
	if p := tools.OperatorTokenDefPolicy(child); p.Admin {
		t.Error("child may mint operator tokens")
	}
	for name, scopes := range map[string][]string{
		"ScheduleDef":       tools.ScheduleDefPolicy(child).Scopes,
		"A2AServerCardDef":  tools.A2AServerCardDefPolicy(child).Scopes,
		"A2AAgentDef":       tools.A2AAgentDefPolicy(child).Scopes,
		"WebhookDef":        tools.WebhookDefPolicy(child).Scopes,
		"MemoryBackendDef":  tools.MemoryBackendDefPolicy(child).Scopes,
		"DocumentSourceDef": tools.DocumentSourceDefPolicy(child).Scopes,
	} {
		if len(scopes) != 0 {
			t.Errorf("child holds the operator plane's %s scopes %v; its own definition grants none", name, scopes)
		}
	}
}

// Every setter an operator plane calls is called again — or cleared — at the
// spawn boundary, so a grant added to an operator plane later cannot reach a
// run by being forgotten here. Read from the source rather than listed, so the
// test cannot drift from the planes it guards.
func TestPrepareSubRun_EveryOperatorPlaneSetterIsReplacedForTheChild(t *testing.T) {
	planes := map[string][]string{
		"substrate_admin.go":   {"substrateAdminCtx", "substrateAdminUserCtx"},
		"../mcp/context.go":    {"mcpPrincipalCtx", "operatorCtx", "grantOperatorPolicies"},
		"../grpc/substrate.go": {"substrateGRPCCtx", "substrateGRPCUserCtx"},
	}
	stamped := map[string]bool{}
	for file, fns := range planes {
		for _, fn := range fns {
			for name := range toolsSetterCalls(t, []string{file}, fn, true) {
				// A plane's RunPolicy writes are judged field by field, below:
				// the child's policy replaces its parent's, but Inherit carries
				// some fields across.
				if name == "WithRunPolicy" || name == "UpdateRunPolicy" {
					continue
				}
				stamped[name] = true
			}
		}
	}
	if len(stamped) < 6 {
		t.Fatalf("found only %d operator-plane setters (%v); the scan is not reading the planes", len(stamped), stamped)
	}
	pkgFiles, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var src []string
	for _, f := range pkgFiles {
		if !strings.HasSuffix(f, "_test.go") {
			src = append(src, f)
		}
	}
	replaced := toolsSetterCalls(t, src, "prepareSubRunValues", true)
	for name := range toolsSetterCalls(t, src, "stripOperatorPlane", false) {
		replaced[name] = true
	}
	var missing []string
	for name := range stamped {
		if !replaced[name] && !replaced["Without"+strings.TrimPrefix(name, "With")] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("an operator plane stamps %v, and the spawn boundary neither restamps nor clears it: "+
			"a run the plane starts hands it to every model-driven child", missing)
	}
}

// The RunPolicy fields an operator plane writes are ones a spawned child never
// takes from its parent. The child's policy replaces the parent's, but Inherit
// carries Hosts, Volumes, EphemeralWritable, Crypto, FanoutCap, Overrides,
// Compaction and Context across (inherit / narrow / merge): an operator grant
// on any of those would reach every member of a walk the plane starts. Read
// from the planes' own UpdateRunPolicy closures and RunPolicy literals, and
// judged by the rule table Inherit is checked against.
func TestPrepareSubRun_OperatorPlaneWritesNoPolicyFieldAChildInherits(t *testing.T) {
	planes := map[string][]string{
		"substrate_admin.go":   {"substrateAdminCtx", "substrateAdminUserCtx"},
		"../mcp/context.go":    {"mcpPrincipalCtx", "operatorCtx", "grantOperatorPolicies"},
		"../grpc/substrate.go": {"substrateGRPCCtx", "substrateGRPCUserCtx"},
	}
	written := map[string][]string{} // field -> planes
	for file, fns := range planes {
		for _, fn := range fns {
			for field := range runPolicyFieldsWritten(t, file, fn) {
				written[field] = append(written[field], fn)
			}
		}
	}
	if len(written) < 5 {
		t.Fatalf("found only %d RunPolicy fields written by the planes (%v); the scan is not reading them", len(written), written)
	}
	var carried []string
	for field, fns := range written {
		switch rule := tools.InheritRule(field); rule {
		case "own", "clear":
		case "":
			t.Errorf("a plane writes %q, which is not a RunPolicy field", field)
		default:
			carried = append(carried, fmt.Sprintf("%s (%s, by %s)", field, rule, strings.Join(fns, ", ")))
		}
	}
	sort.Strings(carried)
	if len(carried) > 0 {
		t.Errorf("an operator plane writes RunPolicy fields a spawned child takes from its parent: %v — "+
			"a walk the plane starts would hand them to every member", carried)
	}
}

// runPolicyFieldsWritten returns the RunPolicy fields fn sets: assignments to
// the parameter of a tools.UpdateRunPolicy closure, and the keys of a
// tools.RunPolicy literal. fn must exist in file.
func runPolicyFieldsWritten(t *testing.T, file, fn string) map[string]bool {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Name.Name != fn || fd.Body == nil {
			continue
		}
		out := map[string]bool{}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				sel, ok := n.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "UpdateRunPolicy" || len(n.Args) != 2 {
					return true
				}
				lit, ok := n.Args[1].(*ast.FuncLit)
				if !ok || len(lit.Type.Params.List) != 1 || len(lit.Type.Params.List[0].Names) != 1 {
					t.Fatalf("%s: an UpdateRunPolicy call this guard cannot read", fn)
				}
				param := lit.Type.Params.List[0].Names[0].Name
				ast.Inspect(lit.Body, func(m ast.Node) bool {
					as, ok := m.(*ast.AssignStmt)
					if !ok {
						return true
					}
					for _, lhs := range as.Lhs {
						// p.Field = ..., and p.Field.Sub = ... names Field.
						for {
							sel, ok := lhs.(*ast.SelectorExpr)
							if !ok {
								break
							}
							if id, ok := sel.X.(*ast.Ident); ok && id.Name == param {
								out[sel.Sel.Name] = true
								break
							}
							lhs = sel.X
						}
					}
					return true
				})
			case *ast.CompositeLit:
				if sel, ok := n.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "RunPolicy" {
					for _, e := range n.Elts {
						if kv, ok := e.(*ast.KeyValueExpr); ok {
							if id, ok := kv.Key.(*ast.Ident); ok {
								out[id.Name] = true
							}
						}
					}
				}
			}
			return true
		})
		return out
	}
	t.Fatalf("function %s not found in %s", fn, file)
	return nil
}

// toolsSetterCalls returns the tools.With*/Without* functions fn calls, looking
// for fn in files. A required fn that is not found fails the test, so renaming
// a plane cannot make the guard pass vacuously; an optional one (the spawn
// boundary's helper) only adds names, so its absence can only fail more.
func toolsSetterCalls(t *testing.T, files []string, fn string, required bool) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	for _, file := range files {
		f, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Name.Name != fn || fd.Body == nil {
				continue
			}
			out := map[string]bool{}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "tools" &&
					(strings.HasPrefix(sel.Sel.Name, "With") || sel.Sel.Name == "UpdateRunPolicy") {
					out[sel.Sel.Name] = true
				}
				return true
			})
			return out
		}
	}
	if required {
		t.Fatalf("function %s not found in %v", fn, files)
	}
	return map[string]bool{}
}

// agentDefCallerProvider is a member that calls AgentDef twice — a plain
// create, then one claiming schedule_def_scopes — and records both answers.
type agentDefCallerProvider struct {
	mu      sync.Mutex
	answers []string
}

func (p *agentDefCallerProvider) ID() string                  { return "stub" }
func (p *agentDefCallerProvider) Probe(context.Context) error { return nil }
func (p *agentDefCallerProvider) ListModels(context.Context) ([]string, error) {
	return []string{"stub-model"}, nil
}
func (p *agentDefCallerProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}

func (p *agentDefCallerProvider) Call(_ context.Context, req providers.Request) (<-chan providers.Event, error) {
	var results []string
	for _, m := range req.Messages {
		for _, c := range m.Content {
			if c.Type == "tool_result" {
				results = append(results, c.Text)
			}
		}
	}
	usage := &providers.Usage{InputTokens: 1, OutputTokens: 1}
	call := func(id, input string) []providers.Event {
		return []providers.Event{
			{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: id, Name: "AgentDef", Input: json.RawMessage(input)}},
			{Type: providers.EventDone, StopReason: "tool_use", Usage: usage},
		}
	}
	var evs []providers.Event
	switch len(results) {
	case 0:
		evs = call("ad1", `{"op":"create","name":"minted","overlay":{"system_prompt":"x"}}`)
	case 1:
		evs = call("ad2", `{"op":"create","name":"minted-sched","overlay":{"system_prompt":"x","schedule_def_scopes":["any"]}}`)
	default:
		p.mu.Lock()
		p.answers = append([]string(nil), results...)
		p.mu.Unlock()
		evs = []providers.Event{{Type: providers.EventText, Text: "done"}, {Type: providers.EventDone, StopReason: "end_turn", Usage: usage}}
	}
	ch := make(chan providers.Event, len(evs))
	for _, e := range evs {
		ch <- e
	}
	close(ch)
	return ch, nil
}

func (p *agentDefCallerProvider) wait(t *testing.T) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		got := p.answers
		p.mu.Unlock()
		if len(got) == 2 {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the member never finished its two AgentDef calls")
	return nil
}

const memberTeam = `{"entry":"a","states":[{"state":"a","handler":{"kind":"agent","agent":"member"}},` +
	`{"state":"done","handler":{"kind":"terminal"}}],"transitions":[{"from":"a","to":"done","on":"success"}]}`

// A tenant member's token starts a walk over POST /v1/_teamdef. The walk's
// member is an agent like any other: what it writes is not operator-authored,
// and it cannot grant a capability its own definition does not hold.
func TestTeamDefRun_HTTPWalkMemberIsNotTheOperator(t *testing.T) {
	h := newWalkHarness(t)
	prov := &agentDefCallerProvider{}
	h.srv.providers = &stubResolver{p: prov}
	cfg := h.srv.cfg()
	cfg.Agents["member"] = config.AgentDef{
		Model: "stub-model", SystemPrompt: "member",
		Tools: []string{"AgentDef"}, AgentDefScopes: []string{"any"},
	}
	h.srv.tools = append(h.srv.tools, &builtin.AgentDef{Cfg: cfg, Store: h.st})
	seedTenantTeam(t, h.st, "acme", "mteam", memberTeam)

	h.postTeamDef(alicePrincipal, `{"op":"run","name":"mteam","input":"go"}`)
	answers := prov.wait(t)

	row, err := h.st.AgentDefGetActive(context.Background(), "acme", "minted")
	if err != nil {
		t.Fatalf("the member's plain create did not land (%v); it answered %q", err, answers[0])
	}
	if row.OperatorAuthored {
		t.Error("a walk member's AgentDef is recorded as operator-authored")
	}
	if _, err := h.st.AgentDefGetActive(context.Background(), "acme", "minted-sched"); err == nil {
		t.Errorf("a walk member granted schedule_def_scopes [any] its own definition does not hold; it answered %q", answers[1])
	}
	if !strings.Contains(answers[1], "schedule_def_scopes") {
		t.Errorf("the refusal does not name the capability: %q", answers[1])
	}
}
