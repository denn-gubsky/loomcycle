package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// storeFeedFixture is rowsFixture with documents, a surface, and a chunk of
// alice's holding body.
func storeFeedFixture(t *testing.T) (f *fluidFixture, ctx context.Context, exec func(string), chunk string) {
	t.Helper()
	f, ctx, exec = rowsFixture(t)
	f.surface.Channels = &Channel{Store: f.st}
	d := &Document{Store: f.st, SqlMem: f.surface.Memory.SqlMem, Bus: nil}
	f.surface.Docs = d
	ctx = tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) {
		p.Tools = append(p.Tools, "Document")
		p.Memory.AllowedScopes = []string{"user"}
	})
	doc, res := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"Notes"}`)
	if res.IsError {
		t.Fatal(res.Text)
	}
	out, res := docExec(t, d, ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"title":"n","body":"first"}`, doc["document_id"]))
	if res.IsError {
		t.Fatal(res.Text)
	}
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"shop","tree":`+statTree+`}`)
	return f, ctx, exec, out["id"].(string)
}

func storeFeeds(chunk string) string {
	return `{"op":"feeds","workspace":"shop","feeds":{
	  "note":{"document":{"scope":"user","chunk_id":"` + chunk + `"},"every_s":10,"pick":"/body","into":"/note"},
	  "orders":{"sql":{"scope":"user","query":"SELECT id FROM orders ORDER BY id"},"every_s":10,"pick":"/rows","into":"/orders"}}}`
}

func TestSurfaceStoreFeed_LaterReadsAreTheDeclaringRunsOwn(t *testing.T) {
	f, ctx, exec, chunk := storeFeedFixture(t)
	f.surfaceOK(t, ctx, storeFeeds(chunk))
	s, _ := f.storedFeeds(t, ctx, "shop")
	_, exp := f.storedTree(t, ctx, "shop")
	exec(`DELETE FROM orders WHERE id < 3`)

	later := authz.WithMode(context.Background(), authz.ModeCompat)
	var note struct{ Body string }
	b, err := f.surface.ReadFeed(later, exp, s.Feeds["note"], nil)
	if err != nil || json.Unmarshal(b, &note) != nil || note.Body != "first" {
		t.Errorf("the chunk: %s, %v", b, err)
	}
	b, err = f.surface.ReadFeed(later, exp, s.Feeds["orders"], nil)
	if err != nil || string(b) != `{"more":false,"rows":[{"id":3}]}` {
		t.Errorf("the query: %s, %v", b, err)
	}

	// Another person's surface reads that person's store, not alice's.
	other := exp
	other.UserID = "bob"
	for name, feed := range s.Feeds {
		b, err := f.surface.ReadFeed(later, other, feed, nil)
		if err == nil || strings.Contains(err.Error(), chunk) || strings.Contains(err.Error(), "orders") {
			t.Errorf("%s as bob: %s, %v", name, b, err)
		}
	}
	// A rule bound since that denies documents, or the scope's tables, stops
	// the read.
	eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "acme", ID: "alice"},
		Bindings: []authz.Binding{{ACL: "a", SubjectKind: authz.SubjectTenant}},
		ACLs: map[string]authz.ACLVersion{"a": {ACL: authz.ACL{Name: "a", Rules: []authz.Rule{
			{Effect: authz.Deny, Actions: []string{"read"}, Resources: []string{"document:*", "sqlmem:user"}}}}}}, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	for name, feed := range s.Feeds {
		if b, err := f.surface.ReadFeed(later, exp, feed, eff); err == nil {
			t.Errorf("%s under a deny: %s", name, b)
		}
	}
}

func TestSurfaceStoreFeed_DeclaringReadsAsTheRun(t *testing.T) {
	f, ctx, _, chunk := storeFeedFixture(t)
	hooked := tools.WithHookPreCheck(ctx, func(_ context.Context, tool string, _ json.RawMessage) (tools.Result, bool) {
		return tools.Result{Text: "no " + tool, IsError: true}, false
	})
	bare := tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) { p.Tools = []string{"Surface"} })
	one := func(feed string) string {
		return `{"op":"feeds","workspace":"shop","feeds":{"a":{` + feed + `,"every_s":10,"pick":"/x","into":"/x"}}}`
	}
	doc := `"document":{"scope":"user","chunk_id":"` + chunk + `"}`
	sql := func(q string) string { return `"sql":{"scope":"user","query":"` + q + `"}` }
	for _, c := range []struct {
		name, in, want string
		ctx            context.Context
	}{
		{"no Document tool", one(doc), "needs the Document tool", bare},
		{"no Memory tool", one(sql("SELECT 1 AS a")), "needs the Memory tool", bare},
		{"a Document hook", one(doc), "no Document", hooked},
		{"a Memory hook", one(sql("SELECT 1 AS a")), "no Memory", hooked},
		{"no such chunk", one(strings.Replace(doc, chunk, "nope", 1)), "no such chunk", ctx},
		{"a scope the run lacks", one(strings.Replace(doc, "user", "tenant", 1)), "tenant", ctx},
		{"a write", one(sql("DELETE FROM orders")), "read-only", ctx},
		{"two columns of one name", one(sql("SELECT 1 AS a, 2 AS A")), "name them apart", ctx},
	} {
		res := f.surfaceCall(t, c.ctx, c.in)
		if !res.IsError || !strings.Contains(res.Text, c.want) || !strings.Contains(res.Text, "feed a") {
			t.Errorf("%s: %q, want a refusal naming %q", c.name, res.Text, c.want)
		}
		if _, stored := f.storedFeeds(t, ctx, "shop"); stored {
			t.Fatalf("%s: a refused feed was stored", c.name)
		}
	}
}

// An agent-scope feed reads the declaring agent's own store, an isolated
// caller's never the tenant's, and under enforce nothing is read without a
// rule that lets it.
func TestSurfaceStoreFeed_KeepsTheAgentTheIsolationAndTheMode(t *testing.T) {
	f, ctx, _, _ := storeFeedFixture(t)
	ctx = tools.WithAgentName(tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) {
		p.SqlMem.AllowedScopes = []string{"agent", "tenant"}
	}), "board")
	for _, scope := range []string{"agent", "tenant"} {
		for _, stmt := range []string{`CREATE TABLE notes (n TEXT)`, `INSERT INTO notes VALUES ('` + scope + `')`} {
			in, _ := json.Marshal(map[string]string{"op": "sql_exec", "scope": scope, "statement": stmt})
			if res, err := f.surface.Memory.Execute(ctx, in); err != nil || res.IsError {
				t.Fatalf("%s: %v %s", stmt, err, res.Text)
			}
		}
	}
	feed := func(scope string) string {
		return `"` + scope + `":{"sql":{"scope":"` + scope + `","query":"SELECT n FROM notes"},"every_s":10,"pick":"/rows","into":"/` + scope + `"}`
	}
	f.surfaceOK(t, ctx, `{"op":"feeds","workspace":"shop","feeds":{`+feed("agent")+`,`+feed("tenant")+`}}`)
	s, _ := f.storedFeeds(t, ctx, "shop")
	_, exp := f.storedTree(t, ctx, "shop")
	compat := authz.WithMode(context.Background(), authz.ModeCompat)
	for scope, sf := range s.Feeds {
		if b, err := f.surface.ReadFeed(compat, exp, sf, nil); err != nil || !strings.Contains(string(b), `"n":"`+scope+`"`) {
			t.Errorf("%s: %s, %v", scope, b, err)
		}
		if b, err := f.surface.ReadFeed(authz.WithMode(context.Background(), authz.ModeEnforce), exp, sf, nil); err == nil {
			t.Errorf("%s under enforce with no rules: %s", scope, b)
		}
	}
	sink := &recordingSink{}
	f.surface.Memory.SqlAudit = sink
	if _, err := f.surface.ReadFeed(authz.WithTransport(compat, "http"), exp, s.Feeds["agent"], nil); err != nil || len(sink.evs) != 1 || sink.evs[0].SqlTransport != "feed" {
		t.Errorf("a feed's query is audited as %+v (%v), want transport feed", sink.evs, err)
	}
	other := s.Feeds["agent"]
	other.Source.Agent = "clerk"
	if b, err := f.surface.ReadFeed(compat, exp, other, nil); err == nil {
		t.Errorf("another agent's feed read board's notes: %s", b)
	}
	isolated := s.Feeds["tenant"]
	isolated.Source.Isolated = true
	if b, err := f.surface.ReadFeed(compat, exp, isolated, nil); err == nil {
		t.Errorf("an isolated caller's feed read the tenant's notes: %s", b)
	}

	// What the declaring run was is kept, its isolation included.
	ident := tools.RunIdentity(ctx)
	ident.Isolated = true
	run := authz.WithRunFacts(authz.WithTransport(tools.WithRunIdentity(ctx, ident), "mcp"), authz.RunFacts{Agent: "board", Depth: 2})
	src, res, ok := f.surface.prepareStoreFeed(run, "a", s.Feeds["agent"].Feed)
	if !ok {
		t.Fatal(res.Text)
	}
	if o := src.Origin; !src.Isolated || src.Agent != "board" || src.Tool != "Memory" || o == nil || o.Transport != "mcp" || o.Depth != 2 {
		t.Errorf("source = %+v, origin %+v", src, src.Origin)
	}
}
