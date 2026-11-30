package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
)

// kb/ontologist bootstrap mode (RFC GQ P6.7, D16): the shipped body against the real
// Document tool, with a fake kb/ontology-writer, on an ontology that declares only
// adopted seed classes and has no Relations section.

// ontSeedOnlyMD adopts two seed classes and declares nothing of the tenant's own.
const ontSeedOnlyMD = "# Tenant Ontology\n\n" +
	"## Classes\n@section classes\n\n### Document\n\n### person\nA human.\n"

const ontBriefMark = "ONT-BRIEF-MARK"

// newOntSeedFixture: a seed-only ontology, three types on 4 rows of 2 documents
// each (above the floor; 12 typed rows, below the few-typed-rows line), a kind on
// 4 statements, and three documents with a brief each.
func newOntSeedFixture(t *testing.T) *ontFixture {
	t.Helper()
	d, author, _, op := annRealDocumentOp(t)
	withRealOntology(t, d, author, ontSeedOnlyMD)
	f := &ontFixture{t: t, d: d, op: op}
	d1, d2, d3 := f.doc("Document"), f.doc("Document"), f.doc("Document")
	for _, typ := range []string{"publication", "bulletin", "circular"} {
		f.parts(d1, typ, 2)
		f.parts(d2, typ, 2)
	}
	people := f.parts(d1, "person", 2)
	others := f.parts(d2, "person", 2)
	for i := 0; i < 4; i++ {
		f.edge(people[i%2], others[i%2], "supervises", "proposed")
	}
	for i, id := range []string{d1, d2, d3} {
		realDoc(t, d, op, fmt.Sprintf(`{"op":"set_annotation","scope":"tenant","document_id":%q,"level":"document","manual":true,`+
			`"brief":"%s %d: how a widget is serviced.","abstract":"An abstract."}`, id, ontBriefMark, i))
	}
	return f
}

// ontBootstrapWriter: a class is a class; the briefs name, in order, Widget08 with
// no meaning in either run, Widget09 (which the second run puts under person, a
// disagreement), then Widget00..Widget07 under Document, then person (declared
// already, so dropped) and Widget10 (past the ten a reply may name).
func ontBootstrapWriter(n int, a ontAsk) (string, string) {
	switch a.kind {
	case "class":
		return "completed", `{"verdict":"class","parent":"","meaning":"A published piece of writing."}`
	case "classes_from_briefs":
		// The three signal classes are asked first, as n 1 to 6.
		second := n%2 == 0
		cs := []map[string]string{
			{"name": "Widget08", "parent": "Document", "meaning": ""},
			{"name": "Widget09", "parent": "Document", "meaning": "A kind of widget."},
		}
		if second {
			cs[1]["parent"] = "person"
		}
		for i := 0; i < 8; i++ {
			cs = append(cs, map[string]string{"name": fmt.Sprintf("Widget%02d", i), "parent": "Document", "meaning": "A kind of widget."})
		}
		cs = append(cs, map[string]string{"name": "person", "parent": "", "meaning": "m"},
			map[string]string{"name": "Widget10", "parent": "Document", "meaning": "m"})
		b, _ := json.Marshal(map[string]any{"classes": cs})
		return "completed", string(b)
	}
	return "completed", `{"verdict":"relation","parent":"","meaning":"m"}`
}

func runBootstrap(t *testing.T, f *ontFixture, w *ontWriter, runID string) ontRun {
	t.Helper()
	return runOntologistAs(t, f, knowledgeBaseConfig(t).Agents["kb/ontologist"].Code, ontShippedPolicy(t), `{"mode":"bootstrap"}`, w, runID)
}

func ontBootstrapClass(rep map[string]any, name string) map[string]any {
	b, _ := rep["bootstrap"].(map[string]any)
	cs, _ := b["classes"].([]any)
	for _, c := range cs {
		if m, _ := c.(map[string]any); m["name"] == name {
			return m
		}
	}
	return nil
}

// TestKBOntologist_BootstrapProposesFromSeedOnlyOntologyAndStops: on an ontology of
// adopted seed classes alone, the signal class is filed as propose files it, the kind
// is not asked about (no Relations section: an operator step), and, the typed rows
// being few, the writer is asked twice for classes from the briefs; what both runs
// name with the same parent and a meaning is filed until the pass holds ten, and the
// pass stops for review. The next run files what the first had no room for.
func TestKBOntologist_BootstrapProposesFromSeedOnlyOntologyAndStops(t *testing.T) {
	f := newOntSeedFixture(t)
	w := &ontWriter{reply: ontBootstrapWriter}
	r := runBootstrap(t, f, w, "run-bootstrap-1")
	rep := r.report
	if rep["status"] != "complete" || rep["mode"] != "bootstrap" || rep["filed"] != float64(10) || rep["next_pass"] != "review" {
		t.Fatalf("report = %v; want complete, 10 filed, next_pass review", rep)
	}
	// Each signal class twice, the briefs request twice; supervises never.
	if got := rep["model_calls"]; got != float64(8) {
		t.Errorf("model_calls = %v, want 8", got)
	}
	for _, name := range []string{"publication", "bulletin", "circular"} {
		if ontOutcome(rep, name) != "filed" {
			t.Errorf("%s outcome = %v, want filed", name, ontOutcome(rep, name))
		}
	}
	if ontOutcome(rep, "supervises") != "no_relations_section" || w.asked()["supervises"] != 0 {
		t.Errorf("supervises = %v (asked %d), want no_relations_section and never asked", ontCandidate(rep, "supervises"), w.asked()["supervises"])
	}
	b, _ := rep["bootstrap"].(map[string]any)
	steps, _ := rep["operator_steps"].([]any)
	if len(steps) != 1 || steps[0] != "declare_relations_section" {
		t.Errorf("operator_steps = %v, want [declare_relations_section]", rep["operator_steps"])
	}
	if b["typed_rows"] != float64(12) || b["briefs_read"] != float64(3) || b["outcome"] != "asked" {
		t.Errorf("bootstrap = %v, want typed_rows 12, 3 briefs read, asked", b)
	}
	for i := 0; i < 7; i++ {
		name := fmt.Sprintf("Widget%02d", i)
		if c := ontBootstrapClass(rep, name); c["outcome"] != "filed" || c["parent"] != "Document" {
			t.Errorf("%s = %v, want filed under Document", name, c)
		}
	}
	for name, want := range map[string]string{"Widget07": "cap", "Widget08": "no_meaning", "Widget09": "disagreed"} {
		if c := ontBootstrapClass(rep, name); c["outcome"] != want {
			t.Errorf("%s = %v, want %s", name, c, want)
		}
	}
	for _, name := range []string{"person", "Widget10"} {
		if c := ontBootstrapClass(rep, name); c != nil {
			t.Errorf("%s = %v, want it not read from the reply (declared; past ten)", name, c)
		}
	}
	marks := ontMarks(t, f)
	w0 := marks["Widget00"]
	if fb, _ := w0["filed_by"].(map[string]any); fb["agent"] != "kb/ontologist" || w0["meaning"] != "A kind of widget." || w0["signal"] != nil {
		t.Errorf("Widget00 mark = %v, want filed by kb/ontologist with the writer's meaning and no signal", w0)
	}
	for _, name := range []string{"Widget07", "Widget08", "Widget09"} {
		if _, ok := marks[name]; ok {
			t.Errorf("%s was filed", name)
		}
	}
	// The briefs reach the writer as data only, and the report carries none.
	for _, a := range w.asks {
		if a.kind == "classes_from_briefs" && !strings.Contains(a.untrusted, ontBriefMark) {
			t.Errorf("the briefs request carries no brief as data: %q", a.untrusted)
		}
	}
	for _, mark := range []string{ontBriefMark, ontTitleMark, ontBodyMark, "kind of widget"} {
		if strings.Contains(r.text, mark) {
			t.Errorf("the report carries %q", mark)
		}
	}
	if l, _ := rep["lease"].(map[string]any); l["released"] != true || !ontLeaseFree(t, f) {
		t.Errorf("lease = %v, want released", rep["lease"])
	}

	// The next run continues: what was filed is not filed again, Widget07 is.
	rep2 := runBootstrap(t, f, &ontWriter{reply: ontBootstrapWriter}, "run-bootstrap-2").report
	if rep2["status"] != "complete" || rep2["filed"] != float64(1) {
		t.Fatalf("second report = %v; want complete with 1 filed", rep2)
	}
	if c := ontBootstrapClass(rep2, "Widget07"); c["outcome"] != "filed" {
		t.Errorf("second pass Widget07 = %v, want filed", c)
	}
	if c := ontBootstrapClass(rep2, "Widget00"); c["outcome"] != "exists" {
		t.Errorf("second pass Widget00 = %v, want exists", c)
	}
}

// TestKBOntologist_BootstrapIsRefusedWhenTenantClassesExist: an ontology that declares
// classes of the tenant's own (Guide, Person, Team) is not bootstrapped: the pass
// refuses after reading it, asks no model, files nothing and frees the lease.
func TestKBOntologist_BootstrapIsRefusedWhenTenantClassesExist(t *testing.T) {
	f := newOntFixture(t)
	before := f.openProposals()
	w := &ontWriter{reply: ontBootstrapWriter}
	r := runBootstrap(t, f, w, "run-bootstrap")
	rep := r.report
	if rep["status"] != "refused" || !strings.Contains(fmt.Sprint(rep["reason"]), "run propose mode") || rep["tenant_classes"] != float64(3) {
		t.Errorf("report = %v; want refused for 3 tenant classes, pointing at propose mode", rep)
	}
	if len(w.asks) != 0 || rep["filed"] != float64(0) || f.openProposals() != before {
		t.Errorf("report = %v (%d asks); want no model call and nothing filed", rep, len(w.asks))
	}
	if l, _ := rep["lease"].(map[string]any); l["held"] != true || l["released"] != true || !ontLeaseFree(t, f) {
		t.Errorf("lease = %v, want held then released", rep["lease"])
	}
}

// TestKBOntologist_SeedClassesMatchTheRuntime: the body's seed class list is the
// runtime's base seed plus the Document root, so an adopted seed entry is told from a
// tenant class exactly as the runtime layers them.
func TestKBOntologist_SeedClassesMatchTheRuntime(t *testing.T) {
	code := knowledgeBaseConfig(t).Agents["kb/ontologist"].Code
	m := regexp.MustCompile(`seed_classes: \[([^\]]*)\]`).FindStringSubmatch(code)
	if m == nil {
		t.Fatal("no seed_classes in the kb/ontologist CONFIG")
	}
	var got []string
	for _, s := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(m[1], -1) {
		got = append(got, s[1])
	}
	want := []string{memrank.DocumentClassRoot}
	for _, term := range memrank.BaseSeedOntology() {
		want = append(want, term.Name)
	}
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("seed_classes = %v, want the runtime's %v", got, want)
	}
}

// TestKBOntologist_BootstrapWithoutOntologyDocumentAsksNoModel: with no ontology
// document propose_entity refuses every proposal, so the pass stops after reading
// the seed, names creating the document as the operator's step, asks no model and
// frees the lease.
func TestKBOntologist_BootstrapWithoutOntologyDocumentAsksNoModel(t *testing.T) {
	d, _, _, op := annRealDocumentOp(t)
	f := &ontFixture{t: t, d: d, op: op}
	w := &ontWriter{reply: ontBootstrapWriter}
	rep := runBootstrap(t, f, w, "run-bootstrap").report
	steps, _ := rep["operator_steps"].([]any)
	if rep["status"] != "no_ontology" || len(steps) != 1 || steps[0] != "create_ontology_document" {
		t.Errorf("report = %v; want no_ontology with the create_ontology_document step", rep)
	}
	if len(w.asks) != 0 || rep["filed"] != float64(0) {
		t.Errorf("report = %v (%d asks); want no model call and nothing filed", rep, len(w.asks))
	}
	if l, _ := rep["lease"].(map[string]any); l["held"] != true || l["released"] != true || !ontLeaseFree(t, f) {
		t.Errorf("lease = %v, want held then released", rep["lease"])
	}
}
