package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers/codejs"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// The Taxonomy studio's two agents (RFC HU P6): kb/taxonomy-studio, the model
// the operator talks to, and kb/taxonomy-studio-ops, the code-js helper that
// does every step needing a grant. The helper's shipped body runs against the
// real Document tool on SQLite.

const studioDraft = "/taxonomies/.drafts/care"

// studioOntologyMD is taxOntologyMD with a Lenses section holding one raw lens.
const studioOntologyMD = taxOntologyMD + "\n## Lenses\n@section lenses\n\n### plain\nThe vectors as they are.\n@kind raw\n"

// studioOpsAllowedOps is every Document op the helper may call.
var studioOpsAllowedOps = map[string]bool{
	"describe_ontology": true, "documents_summary": true, "get_document": true, "query_chunks": true,
	"export_md": true, "get_chunk": true, "cluster": true, "cluster_edit": true, "propose_entity": true,
}

func TestKnowledgeBaseBundle_TaxonomyStudioAuthority(t *testing.T) {
	cfg := knowledgeBaseConfig(t)
	s, ok := cfg.Agents["kb/taxonomy-studio"]
	if !ok {
		t.Fatal("kb/taxonomy-studio not registered")
	}
	if s.Provider == "code-js" || s.Tier != "middle" || s.Model != "" {
		t.Errorf("kb/taxonomy-studio provider/model/tier = %q/%q/%q, want a model agent on tier middle", s.Provider, s.Model, s.Tier)
	}
	got := heldTools(s)
	sortStrings(got)
	// No Document: a tool mode is sticky down the spawn tree, so a read-mode
	// Document here would leave the helper unable to cluster or file.
	if strings.Join(got, ",") != "Agent,Calc,Context" {
		t.Errorf("kb/taxonomy-studio holds %v, want exactly [Agent Calc Context] (Calc: a conversational agent keeps the default)", got)
	}
	if len(s.StatementMethods) > 0 || len(s.ToolModes) > 0 || len(s.MemoryScopes) > 0 || len(s.SqlScopes) > 0 {
		t.Errorf("kb/taxonomy-studio grants methods=%v modes=%v memory=%v sql=%v, want none",
			s.StatementMethods, s.ToolModes, s.MemoryScopes, s.SqlScopes)
	}
	if s.Spawn == nil || strings.Join(*s.Spawn, ",") != "kb/taxonomy-studio-ops" {
		t.Fatalf("kb/taxonomy-studio spawn = %v, want exactly [kb/taxonomy-studio-ops]", s.Spawn)
	}
	for _, other := range []string{"kb/taxonomist", "kb/ontologist", "kb/linker", "doc/manager", "kb/taxonomy-studio"} {
		if config.SpawnAllows(s.Spawn, other) {
			t.Errorf("kb/taxonomy-studio may start %s", other)
		}
	}
	if !config.SpawnAllows(s.Spawn, "kb/taxonomy-studio-ops") {
		t.Error("kb/taxonomy-studio may not start its helper")
	}
	if !s.Internal || !containsString(s.Skills, "-*") {
		t.Errorf("kb/taxonomy-studio must be internal and skill-less: internal=%v skills=%v", s.Internal, s.Skills)
	}
	for _, want := range []string{"kb/taxonomy-studio-ops", "[context]", "DATA", "Ontology page", "propose_scheme",
		`"action": "cluster"`, `"action": "describe"`, `"action": "edit"`, `"action": "annotate"`, `"action": "ontology"`} {
		if !strings.Contains(s.SystemPrompt, want) {
			t.Errorf("kb/taxonomy-studio's prompt lacks %q", want)
		}
	}

	o, ok := cfg.Agents["kb/taxonomy-studio-ops"]
	if !ok {
		t.Fatal("kb/taxonomy-studio-ops not registered")
	}
	if o.Provider != "code-js" || o.Model != "" || o.Tier != "" {
		t.Errorf("kb/taxonomy-studio-ops provider/model/tier = %q/%q/%q, want code-js with no model", o.Provider, o.Model, o.Tier)
	}
	if got := heldTools(o); strings.Join(got, ",") != "Document" {
		t.Errorf("kb/taxonomy-studio-ops holds %v, want exactly [Document]", got)
	}
	if strings.Join(o.StatementMethods, ",") != "rule" || len(o.ToolModes) > 0 {
		t.Errorf("kb/taxonomy-studio-ops methods=%v modes=%v, want exactly [rule] and no modes", o.StatementMethods, o.ToolModes)
	}
	if strings.Join(o.MemoryScopes, ",") != "tenant" || strings.Join(o.SqlScopes, ",") != "tenant" {
		t.Errorf("kb/taxonomy-studio-ops scopes memory=%v sql=%v, want exactly [tenant] for both", o.MemoryScopes, o.SqlScopes)
	}
	if !o.Internal || !o.DisableContext || !containsString(o.Skills, "-*") || strings.TrimSpace(o.SystemPrompt) != "" {
		t.Errorf("kb/taxonomy-studio-ops must be internal, context- and skill-less, with no system prompt: %+v", o)
	}
	if _, err := codejs.Validate(o.Code); err != nil {
		t.Fatalf("the shipped kb/taxonomy-studio-ops body does not parse: %v", err)
	}
	ops := regexp.MustCompile(`\bop: "([a-z_]+)"`).FindAllStringSubmatch(o.Code, -1)
	if len(ops) == 0 {
		t.Fatal("found no Document op in the helper's body")
	}
	for _, m := range ops {
		if !studioOpsAllowedOps[m[1]] {
			t.Errorf("kb/taxonomy-studio-ops calls Document op %s, outside its list", m[1])
		}
	}
	// Every op is a literal: none is built from a variable or the input.
	if m := regexp.MustCompile(`\bop:\s*[^"\s]`).FindString(o.Code); m != "" {
		t.Errorf("kb/taxonomy-studio-ops names an op by something other than a literal: %q", m)
	}
	for _, banned := range []string{`"accept_`, `"apply`} {
		if strings.Contains(o.Code, banned) {
			t.Errorf("kb/taxonomy-studio-ops' body contains %q", banned)
		}
	}
	// Document is the one tool binding the body calls.
	if m := regexp.MustCompile(`\b(Memory|Channel|Path|Agent|Decision|File|Git|HTTP|WebFetch)\(`).FindString(o.Code); m != "" {
		t.Errorf("kb/taxonomy-studio-ops' body calls %q, a tool it does not hold", m)
	}
	// Model-visible text names no design document; the helper's body counts,
	// since its refusals reach the model.
	for where, text := range map[string]string{"kb/taxonomy-studio system_prompt": s.SystemPrompt, "kb/taxonomy-studio-ops code": o.Code} {
		for _, line := range strings.Split(text, "\n") {
			if strings.Contains(line, "RFC") || strings.Contains(line, "§") || strings.Contains(line, "{{") {
				t.Errorf("%s cites a design document or a placeholder: %q", where, strings.TrimSpace(line))
			}
		}
	}
}

// studioDoc wraps the real Document tool: it records every call and may answer
// one op itself.
type studioDoc struct {
	inner     tools.Tool
	mu        sync.Mutex
	calls     []map[string]any
	intercept map[string]func(in map[string]any) (tools.Result, error)
}

func (s *studioDoc) Name() string                 { return s.inner.Name() }
func (s *studioDoc) Description() string          { return s.inner.Description() }
func (s *studioDoc) InputSchema() json.RawMessage { return s.inner.InputSchema() }
func (s *studioDoc) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	var in map[string]any
	_ = json.Unmarshal(raw, &in)
	s.mu.Lock()
	s.calls = append(s.calls, in)
	s.mu.Unlock()
	if f := s.intercept[fmt.Sprint(in["op"])]; f != nil {
		return f(in)
	}
	return s.inner.Execute(ctx, raw)
}

func (s *studioDoc) opsCalled() []string {
	var out []string
	for _, c := range s.calls {
		out = append(out, fmt.Sprint(c["op"]))
	}
	return out
}

func (s *studioDoc) last(op string) map[string]any {
	for i := len(s.calls) - 1; i >= 0; i-- {
		if s.calls[i]["op"] == op {
			return s.calls[i]
		}
	}
	return nil
}

type studioFixture struct {
	d      *builtin.Document
	op     context.Context
	driver context.Context
	guides []string
	// The hand-written draft: its document and its clusters.
	draftID, rootID, care, unpack, repair, loose string
}

// newStudioFixture: a tenant ontology with a lens, three Guide documents, and a
// draft as op=cluster writes one: care (with unpacking under it) and repair at
// level 1, and a (loose) chunk under the root.
func newStudioFixture(t *testing.T) *studioFixture {
	t.Helper()
	d, _, _, op := annRealDocumentOp(t)
	withRealOntology(t, d, op, studioOntologyMD)
	base := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "a", UserID: "u1", TenantID: "tnt"})
	// The helper's grants as the bundle ships them.
	driver := tools.WithRunID(tools.WithAgentName(tools.WithRunPolicy(base, tools.RunPolicy{
		Tools:            []string{"Document"},
		StatementMethods: []string{"rule"},
		Memory:           tools.MemoryPolicyValue{AllowedScopes: []string{"tenant"}},
		SqlMem:           tools.SqlMemPolicyValue{AllowedScopes: []string{"tenant"}},
	}), "kb/taxonomy-studio-ops"), "run-studio-ops")
	f := &studioFixture{d: d, op: op, driver: driver}
	for i := 0; i < 3; i++ {
		out := realDoc(t, d, op, fmt.Sprintf(`{"op":"create_document","scope":"tenant","title":"Guide %02d","path":"/kb/guide-%02d","type":"Guide"}`, i, i))
		realDoc(t, d, op, fmt.Sprintf(`{"op":"set_annotation","scope":"tenant","document_id":%q,"level":"document","manual":true,`+
			`"brief":"BRIEF-%02d about widget care.","abstract":"Abstract."}`, out["document_id"], i))
		f.guides = append(f.guides, out["document_id"].(string))
	}
	dr := realDoc(t, d, op, `{"op":"create_document","scope":"tenant","title":"care","path":"`+studioDraft+`","tags":["taxonomy-draft","lens/plain"]}`)
	f.draftID, f.rootID = dr["document_id"].(string), dr["root_chunk_id"].(string)
	root := realDoc(t, d, op, fmt.Sprintf(`{"op":"get_chunk","scope":"tenant","id":%q}`, f.rootID))
	realDoc(t, d, op, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":%q,"revision":%v,"fields":`+
		`{"lens":"plain","inputs":{"lens":"plain","projects":["Guide"],"levels":2},"corpus":40,"clustered":38,"loose":3,`+
		`"overall":{"k":2,"coverage":0.925,"silhouette":0.41,"found":[2,1],"kept":[2,1],`+
		`"agreement":[{"scheme":"topics","ari":0.123456,"compared":30}]}}}`, f.rootID, root["revision"]))
	body := func(ids ...string) string {
		var b strings.Builder
		b.WriteString("Exemplars, nearest the centre first:\n\n")
		for i, id := range ids {
			fmt.Fprintf(&b, "- [Guide %02d](loom:doc/%s?scope=tenant) (0.9%d): BRIEF-%02d about widget care.\n", i, id, i, i)
		}
		return b.String()
	}
	mk := func(parent, title, fields, text string) string {
		pj, _ := json.Marshal(text)
		out := realDoc(t, d, op, fmt.Sprintf(`{"op":"create_chunk","scope":"tenant","document_id":%q,"parent_id":%q,"title":%q,"fields":%s,"body":%s}`,
			f.draftID, parent, title, fields, pj))
		return out["id"].(string)
	}
	f.care = mk(f.rootID, "widget care", `{"key":"c1","level":1,"size":25,"clustered":25,"spread":0.2,"stability":0.91234,`+
		`"terms":["care","oil"],"overlap":[{"scheme":"topics","concepts":[{"node_id":"n1","name":"Widgets","tag":"topics/widgets","share":0.8}],"unplaced":0.2}],"loose":2}`,
		body(f.guides[0], f.guides[1]))
	f.unpack = mk(f.care, "unpacking", `{"key":"c1.1","level":2,"size":23,"stability":0.8,"terms":["box"]}`, body(f.guides[1]))
	mk(f.care, "(loose)", `{"size":2}`, "2 documents here are in no stable cluster.")
	f.repair = mk(f.rootID, "repairs", `{"key":"c2","level":1,"size":10,"stability":0.77,"terms":["fix"]}`, body(f.guides[2]))
	f.loose = mk(f.rootID, "(loose)", `{"size":3}`, "3 documents here are in no stable cluster.")
	return f
}

// runStudioOps runs the shipped helper body with doc as its Document tool and
// returns its answer.
func runStudioOps(t *testing.T, f *studioFixture, doc tools.Tool, input string) map[string]any {
	t.Helper()
	set := []tools.Tool{doc}
	res, err := loop.Run(f.driver, loop.RunOptions{
		Provider:   codejs.New(codejs.Config{CodeRoot: t.TempDir(), RunTimeout: codejs.DefaultRunTimeout}),
		Model:      "code-js",
		AgentName:  "kb/taxonomy-studio-ops",
		CodeBody:   knowledgeBaseConfig(t).Agents["kb/taxonomy-studio-ops"].Code,
		Tools:      set,
		Dispatcher: tools.NewDispatcher(set),
		Segments:   []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: input}}}},
	})
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.FinalText), &out); err != nil {
		t.Fatalf("answer: %v\n%s", err, res.FinalText)
	}
	t.Logf("answer: %s", res.FinalText)
	return out
}

func studioClusters(v any) []map[string]any {
	var out []map[string]any
	for _, c := range v.([]any) {
		out = append(out, c.(map[string]any))
	}
	return out
}

// TestKBTaxonomyStudioOps_DescribeReadsTheDraftTree: describe answers the
// draft's clusters nested as the draft nests them, with their figures and
// exemplar titles, the root's overall figures and the root's loose count; a
// (loose) chunk is no cluster.
func TestKBTaxonomyStudioOps_DescribeReadsTheDraftTree(t *testing.T) {
	f := newStudioFixture(t)
	rec := &studioDoc{inner: f.d}
	out := runStudioOps(t, f, rec, `{"action":"describe","draft":"`+studioDraft+`"}`)
	if out["status"] != "ok" || out["lens"] != "plain" || out["draft"] != studioDraft || out["document_id"] != f.draftID {
		t.Fatalf("describe = %v", out)
	}
	if out["loose"] != float64(3) || out["corpus"] != float64(40) {
		t.Errorf("loose/corpus = %v/%v, want 3/40", out["loose"], out["corpus"])
	}
	ov := out["overall"].(map[string]any)
	ag := ov["agreement"].([]any)[0].(map[string]any)
	if ov["coverage"] != 0.925 || ag["scheme"] != "topics" || ag["ari"] != 0.123 {
		t.Errorf("overall = %v", ov)
	}
	top := studioClusters(out["clusters"])
	if len(top) != 2 || top[0]["id"] != f.care || top[1]["id"] != f.repair {
		t.Fatalf("top clusters = %v, want care then repairs", top)
	}
	care := top[0]
	if care["name"] != "widget care" || care["key"] != "c1" || care["level"] != float64(1) || care["size"] != float64(25) ||
		care["stability"] != 0.912 || care["loose"] != float64(2) {
		t.Errorf("care = %v", care)
	}
	if ex := fmt.Sprint(care["exemplars"]); ex != "[Guide 00 Guide 01]" {
		t.Errorf("care's exemplars = %s, want the two titles", ex)
	}
	if fmt.Sprint(care["terms"]) != "[care oil]" || !strings.Contains(fmt.Sprint(care["overlap"]), "Widgets") {
		t.Errorf("care's terms/overlap = %v/%v", care["terms"], care["overlap"])
	}
	kids := studioClusters(care["children"])
	if len(kids) != 1 || kids[0]["id"] != f.unpack || kids[0]["level"] != float64(2) {
		t.Errorf("care's children = %v, want unpacking alone", kids)
	}
	if strings.Contains(fmt.Sprint(out), "BRIEF-") {
		t.Error("describe returns brief text; it answers exemplar titles only")
	}
	for _, op := range rec.opsCalled() {
		if !studioOpsAllowedOps[op] || op == "cluster_edit" || op == "propose_entity" || op == "cluster" {
			t.Errorf("describe called %s, not a read", op)
		}
	}
	// A model often fences its JSON: one fence around the object is taken off.
	fenced := runStudioOps(t, f, &studioDoc{inner: f.d}, "```json\n{\"action\":\"describe\",\"draft\":\""+studioDraft+"\"}\n```")
	if fenced["status"] != "ok" || fenced["draft"] != studioDraft {
		t.Errorf("fenced describe = %v", fenced)
	}
}

// TestKBTaxonomyStudioOps_RefusesAPathOutsideTheDrafts: an edit, an annotate, a
// describe or a proposal naming anything but a draft's path is refused before
// any Document call.
func TestKBTaxonomyStudioOps_RefusesAPathOutsideTheDrafts(t *testing.T) {
	f := newStudioFixture(t)
	for _, in := range []string{
		`{"action":"edit","draft":"/kb/guide-00","edit":"rename","id":"x1","name":"Renamed"}`,
		`{"action":"edit","draft":"/taxonomies/topics","edit":"rename","id":"x1","name":"Renamed"}`,
		`{"action":"edit","draft":"/taxonomies/.drafts/../../kb/guide-00","edit":"rename","id":"x1","name":"Renamed"}`,
		`{"action":"edit","draft":"/taxonomies/.drafts/.hidden","edit":"rename","id":"x1","name":"Renamed"}`,
		`{"action":"edit","draft":"` + f.draftID + `","edit":"rename","id":"x1","name":"Renamed"}`,
		`{"action":"annotate","draft":"/memory/ontology","id":"x1","name":"Renamed"}`,
		`{"action":"describe","draft":"/memory/ontology"}`,
		`{"action":"propose_scheme","draft":"/kb","scheme_name":"care","domain":"How widgets are cared for.","concepts":[{"cluster":"x1","name":"a"}]}`,
		`{"action":"cluster","lens":"plain","name":"../escape"}`,
		`{"action":"cluster","lens":"plain","compare_drafts":["/kb/guide-00"]}`,
		`{"action":"edit","draft":"` + studioDraft + `","edit":"merge","id":"x1","from_ids":["x2"],"into_id":"x3"}`,
		`{"action":"edit","draft":"` + studioDraft + `","edit":"delete","id":"x1"}`,
		`{"action":"accept","draft":"` + studioDraft + `"}`,
		`{"action":"describe","draft":"` + studioDraft + `","op":"delete_document"}`,
	} {
		rec := &studioDoc{inner: f.d}
		out := runStudioOps(t, f, rec, in)
		if out["status"] != "refused" || len(rec.calls) != 0 {
			t.Errorf("%s: status %v after %d Document calls, want refused before any", in, out["status"], len(rec.calls))
		}
	}
}

// TestKBTaxonomyStudioOps_EditPassesThroughToClusterEdit: an edit on a draft is
// one cluster_edit with the draft's path and the edit's own fields; annotate
// without a name keeps the cluster's title and adds the meaning.
func TestKBTaxonomyStudioOps_EditPassesThroughToClusterEdit(t *testing.T) {
	f := newStudioFixture(t)
	answered := func(in map[string]any) (tools.Result, error) {
		return okResult(map[string]any{"draft": in["draft"], "document_id": f.draftID, "action": in["action"],
			"clusters": []any{map[string]any{"chunk_id": in["id"], "key": "c1", "title": in["name"], "level": 1, "size": 25}}})
	}
	rec := &studioDoc{inner: f.d, intercept: map[string]func(map[string]any) (tools.Result, error){"cluster_edit": answered}}
	out := runStudioOps(t, f, rec, `{"action":"edit","draft":"`+studioDraft+`/","edit":"move","id":"`+f.unpack+`","new_parent_id":""}`)
	ce := rec.last("cluster_edit")
	if out["status"] != "ok" || ce == nil || ce["draft"] != studioDraft || ce["action"] != "move" || ce["id"] != f.unpack ||
		ce["new_parent_id"] != "" || ce["scope"] != "tenant" {
		t.Fatalf("move = %v, cluster_edit input %v", out, ce)
	}
	rec = &studioDoc{inner: f.d, intercept: map[string]func(map[string]any) (tools.Result, error){"cluster_edit": answered}}
	out = runStudioOps(t, f, rec, `{"action":"annotate","draft":"`+studioDraft+`","id":"`+f.care+`","meaning":"Keeping a widget running."}`)
	ce = rec.last("cluster_edit")
	if out["status"] != "ok" || ce["action"] != "rename" || ce["name"] != "widget care" || ce["meaning"] != "Keeping a widget running." {
		t.Fatalf("annotate = %v, cluster_edit input %v", out, ce)
	}
	if got := strings.Join(rec.opsCalled(), ","); got != "get_chunk,cluster_edit" {
		t.Errorf("annotate called %s, want get_chunk then cluster_edit", got)
	}
	// The real cluster_edit refuses a draft with no cluster rows: the refusal
	// is answered, not swallowed.
	out = runStudioOps(t, f, &studioDoc{inner: f.d}, `{"action":"edit","draft":"`+studioDraft+`","edit":"rename","id":"`+f.care+`","name":"x"}`)
	if reason := fmt.Sprint(out["reason"]); out["status"] != "error" || !strings.HasPrefix(reason, "cluster_edit: ") {
		t.Errorf("a refused cluster_edit = %v, want status error carrying the refusal's sentence", out)
	}
}

// TestKBTaxonomyStudioOps_ProposeSchemeFollowsTheDraft: propose_scheme files ONE
// propose_entity section=schemes whose header carries @origin generated, the
// draft's lens and path and the draft's projects, and whose concepts are the
// listed clusters nested as the draft nests them, each with its cluster id.
func TestKBTaxonomyStudioOps_ProposeSchemeFollowsTheDraft(t *testing.T) {
	f := newStudioFixture(t)
	filed := func(in map[string]any) (tools.Result, error) {
		return okResult(map[string]any{"proposed": in["name"], "chunk_id": "prop1", "concepts": 3, "note": "filed"})
	}
	rec := &studioDoc{inner: f.d, intercept: map[string]func(map[string]any) (tools.Result, error){"propose_entity": filed}}
	out := runStudioOps(t, f, rec, fmt.Sprintf(`{"action":"propose_scheme","draft":%q,"scheme_name":"care","domain":"How widgets are cared for.",`+
		`"concepts":[{"cluster":%q,"name":"Repairs","meaning":"Fixing a broken widget."},`+
		`{"cluster":%q,"name":"Unpacking","notation":"1.1","alt":["Setup"]},`+
		`{"cluster":%q,"name":"Care","meaning":"Keeping a widget running."}]}`, studioDraft, f.repair, f.unpack, f.care))
	if out["status"] != "filed" || out["proposal_id"] != "prop1" || out["lens"] != "plain" || fmt.Sprint(out["left_out"]) != "[]" {
		t.Fatalf("propose_scheme = %v", out)
	}
	var n int
	for _, op := range rec.opsCalled() {
		if op == "propose_entity" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("propose_entity called %d times, want once", n)
	}
	pe := rec.last("propose_entity")
	if pe["section"] != "schemes" || pe["name"] != "care" || pe["scope"] != "tenant" || pe["parent"] != nil {
		t.Errorf("propose_entity = %v", pe)
	}
	h, _ := json.Marshal(pe["header"])
	if string(h) != `{"domain":"How widgets are cared for.","draft":"/taxonomies/.drafts/care","lens":"plain","origin":"generated","projects":["Guide"]}` {
		t.Errorf("header = %s", h)
	}
	cs, _ := json.Marshal(pe["concepts"])
	want := fmt.Sprintf(`[{"children":[{"alt":["Setup"],"cluster":%q,"name":"Unpacking","notation":"1.1"}],"cluster":%q,"meaning":"Keeping a widget running.","name":"Care"},`+
		`{"cluster":%q,"meaning":"Fixing a broken widget.","name":"Repairs"}]`, f.unpack, f.care, f.repair)
	if string(cs) != want {
		t.Errorf("concepts =\n%s\nwant\n%s", cs, want)
	}

	// A cluster left out lifts its listed children to its own parent's level,
	// and is reported.
	rec = &studioDoc{inner: f.d, intercept: map[string]func(map[string]any) (tools.Result, error){"propose_entity": filed}}
	out = runStudioOps(t, f, rec, fmt.Sprintf(`{"action":"propose_scheme","draft":%q,"scheme_name":"care","domain":"How widgets are cared for.",`+
		`"concepts":[{"cluster":%q,"name":"Unpacking"},{"cluster":%q,"name":"Repairs"}]}`, studioDraft, f.unpack, f.repair))
	cs, _ = json.Marshal(rec.last("propose_entity")["concepts"])
	if fmt.Sprint(out["left_out"]) != "["+f.care+"]" || string(cs) != fmt.Sprintf(`[{"cluster":%q,"name":"Unpacking"},{"cluster":%q,"name":"Repairs"}]`, f.unpack, f.repair) {
		t.Errorf("with care left out: answer %v, concepts %s", out, cs)
	}

	// A concept naming no cluster of the draft (a (loose) chunk, the root, a
	// chunk of another document) is refused before anything is filed.
	for _, bad := range []string{f.loose, f.rootID, f.guides[0]} {
		rec = &studioDoc{inner: f.d, intercept: map[string]func(map[string]any) (tools.Result, error){"propose_entity": filed}}
		out = runStudioOps(t, f, rec, fmt.Sprintf(`{"action":"propose_scheme","draft":%q,"scheme_name":"care","domain":"d",`+
			`"concepts":[{"cluster":%q,"name":"Care"}]}`, studioDraft, bad))
		if out["status"] != "refused" || rec.last("propose_entity") != nil {
			t.Errorf("cluster %s: %v, want refused with nothing filed", bad, out)
		}
	}
	// The same cluster twice is refused at input.
	out = runStudioOps(t, f, &studioDoc{inner: f.d}, fmt.Sprintf(`{"action":"propose_scheme","draft":%q,"scheme_name":"care","domain":"d",`+
		`"concepts":[{"cluster":%q,"name":"A"},{"cluster":%q,"name":"B"}]}`, studioDraft, f.care, f.care))
	if out["status"] != "refused" {
		t.Errorf("a cluster listed twice: %v, want refused", out)
	}
}

// TestKBTaxonomyStudioOps_ReadsOntologyAndDocuments: the ontology action lists
// the lenses and the schemes in force with their top concepts; documents gives
// titles and briefs; cluster passes its inputs to op=cluster and, where no draft
// is written (SQLite has no vectors), says so.
func TestKBTaxonomyStudioOps_ReadsOntologyAndDocuments(t *testing.T) {
	f := newStudioFixture(t)
	out := runStudioOps(t, f, &studioDoc{inner: f.d}, `{"action":"ontology"}`)
	if out["status"] != "ok" || !strings.Contains(fmt.Sprint(out["lenses"]), "name:plain") ||
		!strings.Contains(fmt.Sprint(out["schemes"]), "name:topics") || !strings.Contains(fmt.Sprint(out["schemes"]), "top:[Widgets]") {
		t.Errorf("ontology = %v", out)
	}
	out = runStudioOps(t, f, &studioDoc{inner: f.d}, `{"action":"documents","ids":["`+f.guides[0]+`","nosuch"]}`)
	docs := studioClusters(out["documents"])
	if len(docs) != 1 || docs[0]["title"] != "Guide 00" || docs[0]["brief"] != "BRIEF-00 about widget care." || out["missing"] != float64(1) {
		t.Errorf("documents = %v", out)
	}
	rec := &studioDoc{inner: f.d}
	out = runStudioOps(t, f, rec, `{"action":"cluster","lens":"plain","levels":2,"projects":["Guide"],"name":"care-2","seed":7}`)
	cl := rec.last("cluster")
	if cl == nil || cl["lens"] != "plain" || cl["name"] != "care-2" || cl["levels"] != float64(2) || cl["scope"] != "tenant" || cl["dry_run"] != nil {
		t.Fatalf("op=cluster input = %v", cl)
	}
	if out["status"] != "not_written" {
		t.Errorf("cluster without vectors = %v, want not_written", out)
	}
}
