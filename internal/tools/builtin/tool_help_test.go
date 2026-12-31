package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/help"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// builtinToolCensus is one zero value of every tool in this package. It is a
// list, but not one that can go stale: TestBuiltinToolCensus_IsComplete fails
// when a type in this package grows an InputSchema method without an entry here.
func builtinToolCensus() []tools.Tool {
	return []tools.Tool{
		&A2AAgentDef{}, &A2AServerCardDef{}, &AgentDef{}, &AgentTool{}, &Calc{},
		&Channel{}, &Context{}, &CredentialDef{}, &Crypto{}, &Decision{}, &DesignSystemDef{}, &Document{}, &DocumentSourceDef{}, &Edit{}, &EgressRouteDef{}, &FontDef{},
		&Evaluation{}, &File{}, &Git{}, &Glob{}, &Grep{}, &HTTP{}, &History{}, &HookDef{}, &Identity{}, &Interruption{}, &MCPServerDef{}, &Media{},
		&Memory{}, &MemoryBackendDef{}, &NotebookEdit{}, &OperatorTokenDef{}, &OutboundWebhookDef{}, &Path{}, &Read{},
		&Recall{}, &ScheduleDef{}, &SkillDef{}, &SkillTool{}, &TeamDef{}, &VolumeDef{},
		&Surface{}, &WebFetch{}, &WebSearch{}, &Webhook{}, &WebhookDef{}, &Workspace{}, &Write{},
	}
}

func TestBuiltinToolCensus_IsComplete(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	declared := map[string]bool{}
	for _, pkg := range pkgs {
		for _, f := range pkg.Files {
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Recv == nil || fn.Name.Name != "InputSchema" {
					continue
				}
				typ := fn.Recv.List[0].Type
				if star, ok := typ.(*ast.StarExpr); ok {
					typ = star.X
				}
				if id, ok := typ.(*ast.Ident); ok {
					declared[id.Name] = true
				}
			}
		}
	}
	for _, tl := range builtinToolCensus() {
		delete(declared, strings.TrimPrefix(fmt.Sprintf("%T", tl), "*builtin."))
	}
	// Not a tool of its own: the Context tool as a run without the evict grant
	// is shown it, with a subset of Context's schema. Its articles are checked
	// through &Context{}, and a second "Context" would shadow that entry.
	delete(declared, "contextWithoutEvict")
	for typ := range declared {
		t.Errorf("tool type %s is not in builtinToolCensus; add it so its help articles are checked", typ)
	}
}

func censusByName(t *testing.T) map[string]tools.Tool {
	t.Helper()
	m := map[string]tools.Tool{}
	for _, tl := range builtinToolCensus() {
		m[tl.Name()] = tl
	}
	return m
}

func bundledHelp(t *testing.T) *help.Set {
	t.Helper()
	set, err := help.LoadSet("")
	if err != nil {
		t.Fatalf("LoadSet: %v", err)
	}
	return set
}

// A tool that has an article has one for every operation its schema offers, and
// no article for an operation it no longer has. The operations come from the
// tool's live InputSchema, the same place the model reads them.
func TestToolHelpArticles_CoverEveryOperation(t *testing.T) {
	set := bundledHelp(t)
	byName := censusByName(t)
	for name, tl := range byName {
		ops := tools.SchemaEnum(tl.InputSchema(), "op")
		// Section articles are not operations and are left out of OpsOf; they
		// belong only on a tool with no op to document. Checked before the
		// tool-article gate, so a section filed without its tool article is
		// still refused.
		for _, p := range set.SectionsOnOpTool(name, ops) {
			t.Errorf("%s: %s", name, p)
		}
		if _, ok := set.ToolArticle(name); !ok {
			continue
		}
		for _, op := range ops {
			if !set.Has(name + "/" + op) {
				t.Errorf("%s has an article but no article for op %q (add tools/%s/%s.md)", name, op, name, op)
			}
		}
		offered := map[string]bool{}
		for _, op := range ops {
			offered[op] = true
		}
		for _, a := range set.OpsOf(name) {
			if !offered[a.Op] {
				t.Errorf("%s: article %s documents an op the tool does not offer", name, a.Name)
			}
		}
	}
	// Every article under tools/ belongs to a real tool: a misspelt directory
	// would otherwise be an article no pointer ever reaches.
	for _, topic := range set.All() {
		if topic.Tool != "" && byName[topic.Tool] == nil {
			t.Errorf("article %s is filed under tools/%s, which is not a builtin tool", topic.Name, topic.Tool)
		}
	}
}

// Every call example in the bundled corpus is one the tool would accept: it
// names a real tool and validates against that tool's live input schema. An
// example the tool rejects teaches the mistake it was written to prevent.
func TestToolHelpExamples_ValidateAgainstTheToolSchema(t *testing.T) {
	set := bundledHelp(t)
	byName := censusByName(t)
	n := 0
	for _, topic := range set.All() {
		exs, err := topic.Examples()
		if err != nil {
			t.Errorf("%v", err)
			continue
		}
		for _, ex := range exs {
			n++
			tl := byName[ex.Tool]
			if tl == nil {
				t.Errorf("%s line %d: example calls %q, which is not a builtin tool", topic.Name, ex.Line, ex.Tool)
				continue
			}
			var schema map[string]any
			if err := json.Unmarshal(tl.InputSchema(), &schema); err != nil {
				t.Fatalf("%s schema: %v", ex.Tool, err)
			}
			var input any
			if err := json.Unmarshal(ex.Input, &input); err != nil {
				t.Errorf("%s line %d: %v", topic.Name, ex.Line, err)
				continue
			}
			for _, p := range validateSchema(schema, input, "") {
				t.Errorf("%s line %d (%s): %s", topic.Name, ex.Line, ex.Tool, p)
			}
		}
	}
	if n == 0 {
		t.Fatal("no examples found in the bundled corpus; the check is asserting nothing")
	}
}

// Every call example in the bundled corpus passes the dispatcher's argument
// check — no unknown argument, and none belonging to a sibling operation. The
// check reads which arguments an op takes from its article's Arguments section,
// so an example using an argument its own article forgot to list would be an
// example the runtime refuses. Run through the real dispatcher, not a copy of
// its rule.
func TestToolHelpExamples_PassTheArgumentCheck(t *testing.T) {
	set := bundledHelp(t)
	ts := builtinToolCensus()
	for i, tl := range ts {
		if _, ok := tl.(*Context); ok {
			ts[i] = &Context{Help: set}
		}
	}
	d := tools.NewDispatcher(ts)
	n := 0
	for _, topic := range set.All() {
		exs, err := topic.Examples()
		if err != nil {
			continue // reported by TestToolHelpExamples_ValidateAgainstTheToolSchema
		}
		for _, ex := range exs {
			n++
			if msg, refused := d.ArgumentRefusal(ex.Tool, ex.Input); refused {
				t.Errorf("%s line %d: the dispatcher refuses this example: %s", topic.Name, ex.Line, msg)
			}
		}
	}
	if n == 0 {
		t.Fatal("no examples found in the bundled corpus; the check is asserting nothing")
	}
}

// The cross-operation calls measured on local models are refused by the real
// dispatcher over the real corpus, each naming the op the argument belongs to.
// All three used to run with the argument dropped: create_chunk put the chunk
// under the wrong parent, query_documents returned every document.
func TestArgumentCheck_RefusesTheMeasuredCrossOperationCalls(t *testing.T) {
	set := bundledHelp(t)
	d := tools.NewDispatcher([]tools.Tool{&Document{}, &Memory{}, &Context{Help: set}})
	for _, c := range []struct {
		tool, input string
		want        []string
	}{
		{"Document", `{"op":"create_chunk","document_id":"d1","title":"Flights","parent":"c1"}`,
			[]string{`argument "parent" is not one create_chunk takes — pass it as "parent_id"`, `Did you mean "parent_id"`}},
		{"Document", `{"op":"query_documents","scope":"user","query":"trip"}`,
			[]string{`argument "query" is not one query_documents takes`, "use op=search"}},
		// The calls agents made reading a tenant knowledge base: the id family.
		{"Document", `{"op":"get_chunk","scope":"tenant","chunk_id":"d2ded2aa526495552519be0360327a76"}`,
			[]string{`pass it as "id"`}},
		{"Document", `{"op":"backlinks","scope":"tenant","seed_ids":["16830f3509fd8c9bd892dd383227eb50"],"kind":"prepared_for"}`,
			[]string{`pass it as "id"`}},
		{"Document", `{"op":"get_edges","scope":"tenant","id":"16830f3509fd8c9bd892dd383227eb50","kind":"prepared_for"}`,
			[]string{`pass it as "document_id"`}},
		{"Memory", `{"op":"get","scope":"user","key":"k","query":"editor"}`,
			[]string{`argument "query" is not one get takes`}},
	} {
		msg, refused := d.ArgumentRefusal(c.tool, json.RawMessage(c.input))
		if !refused {
			t.Errorf("%s %s was not refused", c.tool, c.input)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(msg, w) {
				t.Errorf("%s %s: refusal lacks %q:\n%s", c.tool, c.input, w, msg)
			}
		}
	}
	// The same calls, with only the op's own arguments, pass.
	for _, ok := range []string{
		`{"op":"create_chunk","document_id":"d1","title":"Flights","parent_id":"c1"}`,
		`{"op":"query_documents","scope":"user","type":"trip"}`,
	} {
		if msg, refused := d.ArgumentRefusal("Document", json.RawMessage(ok)); refused {
			t.Errorf("a correct call was refused: %s\n%s", ok, msg)
		}
	}
}

// The other side of the sibling check: an argument the op's handler reads, and
// its article describes, passes. Each of these was refused because the article
// named it in prose but not as an Arguments bullet, while a sibling's bullet
// claimed it — related's kind filter for related_to, and the aliases
// propose_entity, propose_subject and set_path accept in place of the canonical
// name.
func TestArgumentCheck_AcceptsArgumentsTheOpReads(t *testing.T) {
	set := bundledHelp(t)
	d := tools.NewDispatcher([]tools.Tool{&Document{}, &Context{Help: set}})
	for _, call := range []string{
		`{"op":"related","related_to":"c1","kinds":["cites","defines"]}`,
		`{"op":"related","related_to":"c1","kind":"implements"}`,
		`{"op":"propose_entity","title":"vehicle"}`,
		`{"op":"propose_subject","title":"Dave Kim","natural_key":"person:dave-kim"}`,
		`{"op":"set_path","document_id":"d1","path":"/docs/plan"}`,
		// The three paged statement listings each take after: one listing it as
		// its own bullet must not make it the others' stray.
		`{"op":"get_edges","document_id":"d1","after":"cur"}`,
		`{"op":"backlinks","id":"c1","after":"cur"}`,
		`{"op":"list_statements","after":"cur"}`,
	} {
		if msg, refused := d.ArgumentRefusal("Document", json.RawMessage(call)); refused {
			t.Errorf("a call the op handles was refused: %s\n%s", call, msg)
		}
	}
}

// Surface op=snapshot takes data and design with a trial tree. The article once
// named them only inside the tree bullet, so the sibling-argument check read
// them as open's and design's and refused every trial tree drawn with sample
// data or a design system before the tool ran.
func TestArgumentCheck_SurfaceSnapshotTakesTreeDataAndDesign(t *testing.T) {
	set := bundledHelp(t)
	d := tools.NewDispatcher([]tools.Tool{&Surface{}, &Context{Help: set}})
	call := `{"op":"snapshot","workspace":"w1","tree":{"type":"page"},"data":{"n":1},"design":{"system":"s1"},"store":{"document":{"scope":"tenant","chunk_id":"c1"}}}`
	if msg, refused := d.ArgumentRefusal("Surface", json.RawMessage(call)); refused {
		t.Errorf("a trial-tree snapshot with data and design was refused:\n%s", msg)
	}
}

// Every argument an operation article lists is one the tool's schema declares.
// The dispatcher refuses a call using another op's argument based on these
// lists, so a misspelt or stale name here would make the documentation lie
// about what the op takes.
func TestToolHelpArticles_ListOnlySchemaArguments(t *testing.T) {
	set := bundledHelp(t)
	byName := censusByName(t)
	checked := 0
	for _, topic := range set.All() {
		if topic.Tool == "" || topic.Op == "" {
			continue
		}
		args, ok := topic.Arguments()
		if !ok {
			t.Errorf("%s has no ## Arguments section (write \"None besides `op`.\" for an op that takes none)", topic.Name)
			continue
		}
		props := schemaPropertyNames(t, byName[topic.Tool])
		for _, a := range args {
			checked++
			if !props[a] {
				t.Errorf("%s lists argument %q, which %s's schema does not declare", topic.Name, a, topic.Tool)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no documented arguments found; the check is asserting nothing")
	}
}

func schemaPropertyNames(t *testing.T, tl tools.Tool) map[string]bool {
	t.Helper()
	var s struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(tl.InputSchema(), &s); err != nil {
		t.Fatalf("%s schema: %v", tl.Name(), err)
	}
	out := map[string]bool{}
	for k := range s.Properties {
		out[k] = true
	}
	return out
}

// Every tool whose input has a fixed set of scope values reports its grants, so
// its description and Context op=self can tell the model which it may use.
// Derived from the schema: a new scoped tool cannot ship without the report.
func TestScopedTools_EveryScopeEnumReportsGrants(t *testing.T) {
	for _, tl := range builtinToolCensus() {
		if len(tools.SchemaEnum(tl.InputSchema(), "scope")) == 0 {
			continue
		}
		if _, ok := tl.(tools.ScopedTool); !ok {
			t.Errorf("%s has a scope enum but does not implement tools.ScopedTool", tl.Name())
		}
	}
}

// The grant report IS the enforcement: a scope the report refuses is refused by
// a real call with the same reason, and a scope it grants gets past the check.
func TestScopeGrants_AgreeWithTheToolsOwnRefusal(t *testing.T) {
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "helper")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{TenantID: "t1", UserID: "u1"})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"user"}} })

	m := &Memory{}
	fields := m.ScopeGrants(ctx)
	if len(fields) != 2 || fields[1].Applies == "" {
		t.Fatalf("Memory reports %d scope fields, want the k/v and the sql_* field: %+v", len(fields), fields)
	}
	for _, g := range fields[0].Grants {
		_, _, err := m.resolveScope(ctx, g.Scope)
		if g.Granted != (err == nil) {
			t.Errorf("Memory scope %s: report granted=%v, call err=%v", g.Scope, g.Granted, err)
		}
		if err != nil && g.Reason != err.Error() {
			t.Errorf("Memory scope %s: reason %q, call says %q", g.Scope, g.Reason, err.Error())
		}
	}
	if got := grantedScopes(fields[0]); got != "user" {
		t.Errorf("Memory granted = %s, want user", got)
	}
	if got := grantedScopes(fields[1]); got != "" {
		t.Errorf("Memory sql granted = %s, want none (no sql_scopes)", got)
	}
	// Document's tenant scope needs BOTH grants; with only memory_scopes it is
	// refused, and the reason names the missing one.
	ctx2 := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"user", "tenant"}}
	})
	for _, g := range (&Document{}).ScopeGrants(ctx2)[0].Grants {
		if g.Scope == "tenant" && (g.Granted || !strings.Contains(g.Reason, "sql_scopes: [tenant]")) {
			t.Errorf("Document tenant with only memory_scopes: %+v, want refused naming sql_scopes", g)
		}
	}
}

func grantedScopes(f tools.ScopeField) string {
	var s []string
	for _, g := range f.Grants {
		if g.Granted {
			s = append(s, g.Scope)
		}
	}
	return strings.Join(s, ",")
}

// validateSchema checks v against the subset of JSON Schema the builtin tool
// schemas use: type, enum, properties, required, additionalProperties:false,
// items, minimum and maximum. Keywords outside that subset are ignored, which
// errs toward accepting an example rather than inventing a rule.
func validateSchema(s map[string]any, v any, at string) []string {
	var probs []string
	where := at
	if where == "" {
		where = "input"
	}
	if typ, ok := s["type"]; ok && !typeMatches(typ, v) {
		return []string{fmt.Sprintf("%s: want type %v, got %T", where, typ, v)}
	}
	if enum, ok := s["enum"].([]any); ok {
		found := false
		for _, e := range enum {
			if fmt.Sprint(e) == fmt.Sprint(v) {
				found = true
			}
		}
		if !found {
			probs = append(probs, fmt.Sprintf("%s: %v is not one of %v", where, v, enum))
		}
	}
	if n, ok := v.(float64); ok {
		if min, ok := s["minimum"].(float64); ok && n < min {
			probs = append(probs, fmt.Sprintf("%s: %v is below the minimum %v", where, n, min))
		}
		if max, ok := s["maximum"].(float64); ok && n > max {
			probs = append(probs, fmt.Sprintf("%s: %v is above the maximum %v", where, n, max))
		}
	}
	if obj, ok := v.(map[string]any); ok {
		props, _ := s["properties"].(map[string]any)
		if req, ok := s["required"].([]any); ok {
			for _, r := range req {
				if _, present := obj[r.(string)]; !present {
					probs = append(probs, fmt.Sprintf("%s: missing required %q", where, r))
				}
			}
		}
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			sub, known := props[k].(map[string]any)
			if !known {
				if ap, ok := s["additionalProperties"].(bool); ok && !ap {
					probs = append(probs, fmt.Sprintf("%s: unknown field %q", where, k))
				} else if props != nil {
					// Tools decode into a struct and silently drop what they do
					// not know. An example carrying a field the schema never
					// mentions is teaching an argument that does nothing.
					probs = append(probs, fmt.Sprintf("%s: field %q is not in the schema", where, k))
				}
				continue
			}
			probs = append(probs, validateSchema(sub, obj[k], strings.TrimPrefix(at+"."+k, "."))...)
		}
	}
	if arr, ok := v.([]any); ok {
		if items, ok := s["items"].(map[string]any); ok {
			for i, e := range arr {
				probs = append(probs, validateSchema(items, e, fmt.Sprintf("%s[%d]", where, i))...)
			}
		}
	}
	return probs
}

func typeMatches(typ any, v any) bool {
	switch t := typ.(type) {
	case []any:
		for _, x := range t {
			if typeMatches(x, v) {
				return true
			}
		}
		return false
	case string:
		switch t {
		case "object":
			_, ok := v.(map[string]any)
			return ok
		case "array":
			_, ok := v.([]any)
			return ok
		case "string":
			_, ok := v.(string)
			return ok
		case "boolean":
			_, ok := v.(bool)
			return ok
		case "number":
			_, ok := v.(float64)
			return ok
		case "integer":
			n, ok := v.(float64)
			return ok && n == float64(int64(n))
		case "null":
			return v == nil
		}
	}
	return true
}

// The validator is the part of this file most likely to assert nothing, so each
// rule it applies is shown to fail once.
func TestValidateSchema_EachRuleRejects(t *testing.T) {
	schema := map[string]any{}
	_ = json.Unmarshal([]byte(pathInputSchema), &schema)
	for _, c := range []struct{ in, want string }{
		{`{"path": "/a"}`, `missing required "op"`},
		{`{"op": "list"}`, `is not one of`},
		{`{"op": "ls", "scope": "global"}`, `is not one of`},
		{`{"op": "ls", "limit": 0}`, `below the minimum`},
		{`{"op": "ls", "recursive": "yes"}`, `want type boolean`},
		{`{"op": "ls", "dir": "/a"}`, `not in the schema`},
	} {
		var v any
		_ = json.Unmarshal([]byte(c.in), &v)
		probs := validateSchema(schema, v, "")
		if !strings.Contains(strings.Join(probs, "; "), c.want) {
			t.Errorf("%s: problems %q, want one containing %q", c.in, probs, c.want)
		}
	}
	var ok any
	_ = json.Unmarshal([]byte(`{"op": "ls", "path": "/", "recursive": true, "limit": 10}`), &ok)
	if probs := validateSchema(schema, ok, ""); len(probs) != 0 {
		t.Errorf("valid input rejected: %q", probs)
	}
}

// A builtin tool's schema is one object. Anthropic and Gemini reject a
// top-level oneOf/anyOf/allOf and flatten it, and the flattening keeps only one
// branch's discriminator: Agent's seven ops reached those models as `spawn`
// alone. Schema-reading surfaces (Context op=guide, the help checks) cannot see
// the operations inside a combinator either.
func TestBuiltinSchemas_HaveNoTopLevelCombinator(t *testing.T) {
	for _, tl := range builtinToolCensus() {
		var s map[string]json.RawMessage
		if err := json.Unmarshal(tl.InputSchema(), &s); err != nil {
			t.Fatalf("%s schema: %v", tl.Name(), err)
		}
		for _, k := range []string{"oneOf", "anyOf", "allOf"} {
			if _, ok := s[k]; ok {
				t.Errorf("%s schema has a top-level %s; write it as one object with an op enum", tl.Name(), k)
			}
		}
	}
}

// The digest an agent reads to learn its tools lists every Agent operation.
func TestContextGuide_ListsEveryAgentOperation(t *testing.T) {
	c := &Context{Tools: []tools.Tool{&AgentTool{}}}
	ctx := tools.WithRunPolicy(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunPolicy{Tools: []string{"Agent"}})
	res, _ := c.Execute(ctx, json.RawMessage(`{"op":"guide"}`))
	var out struct {
		Tools []struct {
			Name string   `json:"name"`
			Ops  []string `json:"ops"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil || len(out.Tools) != 1 {
		t.Fatalf("guide: %s", res.Text)
	}
	if got := strings.Join(out.Tools[0].Ops, ","); got != "spawn,parallel_spawn,open,send,poll,cancel,close" {
		t.Errorf("guide lists Agent ops %q", got)
	}
}
