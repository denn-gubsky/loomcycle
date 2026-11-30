package builtin

// document_ontology_scheme_page_test.go — RFC GM P1.5 PR6 (condition 9): an answer
// carries at most 500 concepts of a scheme, and the rest are paged.

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
)

// bigSchemeMarkdown is a scheme document of n concepts in groups of ten: a top concept
// and nine narrower ones under it, so read order (preorder) differs from a flat list.
func bigSchemeMarkdown(title string, n int) string {
	var b strings.Builder
	b.WriteString("# " + title + "\n\n")
	for i := 0; i < n; i++ {
		if i%10 == 0 {
			fmt.Fprintf(&b, "## g%04d\n", i/10)
		} else {
			fmt.Fprintf(&b, "### g%04d-%d\n", i/10, i%10)
		}
	}
	return b.String()
}

// addBigScheme imports a scheme document of n concepts and names it from a new scheme
// entry called name.
func (e schemeDocEnv) addBigScheme(t *testing.T, name string, n int) string {
	t.Helper()
	mj, _ := json.Marshal(bigSchemeMarkdown(name+" concepts", n))
	out := e.mustDo(t, e.opCtx, `{"op":"import_md","scope":"tenant","markdown":`+string(mj)+`}`)
	doc := out["document_id"].(string)
	e.addEntry(t, name, "@document "+doc+"\n")
	return doc
}

func (e schemeDocEnv) confirm(t *testing.T) {
	t.Helper()
	e.mustDo(t, e.opCtx, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":"%s","status":"confirmed","revision":%d}`,
		e.ontRoot, e.revision(t, e.ontRoot)))
}

type describedSchemeWire struct {
	Name          string                    `json:"name"`
	Concepts      []memrank.OntologyConcept `json:"concepts"`
	ConceptsTotal int                       `json:"concepts_total"`
	ConceptsNext  string                    `json:"concepts_next"`
}

func (e schemeDocEnv) describeSchemes(t *testing.T) map[string]describedSchemeWire {
	t.Helper()
	_, r := e.do(t, e.opCtx, `{"op":"describe_ontology","scope":"tenant"}`)
	if r.IsError {
		t.Fatalf("describe_ontology: %s", r.Text)
	}
	var out struct {
		Schemes []describedSchemeWire `json:"schemes"`
	}
	if err := json.Unmarshal([]byte(r.Text), &out); err != nil {
		t.Fatal(err)
	}
	m := map[string]describedSchemeWire{}
	for _, s := range out.Schemes {
		m[s.Name] = s
	}
	return m
}

// assertCutAt500 checks one scheme as an answer carries it against the full read.
func assertCutAt500(t *testing.T, what string, got describedSchemeWire, full []memrank.OntologyConcept) {
	t.Helper()
	if len(full) <= memrank.SchemeWireConcepts {
		if len(got.Concepts) != len(full) || got.ConceptsTotal != 0 || got.ConceptsNext != "" {
			t.Errorf("%s: a scheme of %d concepts came back with %d, total %d, next %q; want it whole",
				what, len(full), len(got.Concepts), got.ConceptsTotal, got.ConceptsNext)
		}
		return
	}
	if len(got.Concepts) != memrank.SchemeWireConcepts || got.ConceptsTotal != len(full) ||
		got.ConceptsNext != full[memrank.SchemeWireConcepts-1].ChunkID {
		t.Fatalf("%s: %d concepts, total %d, next %q; want 500, total %d, next %q",
			what, len(got.Concepts), got.ConceptsTotal, got.ConceptsNext, len(full), full[memrank.SchemeWireConcepts-1].ChunkID)
	}
	for i, c := range got.Concepts {
		if c.ChunkID != full[i].ChunkID {
			t.Fatalf("%s: concept %d is %s, want %s (read order)", what, i, c.Name, full[i].Name)
		}
	}
}

// TestDescribeOntology_SchemeOver500ConceptsIsCutWithTotalAndNext: describe_ontology
// carries the first 500 concepts of a scheme of 600, in read order, with the total and
// the cursor to page on from; a scheme of exactly 500 is unchanged.
func TestDescribeOntology_SchemeOver500ConceptsIsCutWithTotalAndNext(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	e.addBigScheme(t, "big", 600)
	e.addBigScheme(t, "fits", 500)
	e.confirm(t)
	read := e.tenantRead(t)

	got := e.describeSchemes(t)
	assertCutAt500(t, "big", got["big"], schemeOf(read, "big").Concepts)
	assertCutAt500(t, "fits", got["fits"], schemeOf(read, "fits").Concepts)
}

// TestCutSchemesForWire_LeavesTheReadWhole: the cut is a copy. The read it is cut from
// is the cached one the gates use.
func TestCutSchemesForWire_LeavesTheReadWhole(t *testing.T) {
	concepts := make([]memrank.OntologyConcept, 600)
	for i := range concepts {
		concepts[i] = memrank.OntologyConcept{Name: fmt.Sprint(i), ChunkID: fmt.Sprintf("c%03d", i)}
	}
	in := []memrank.OntologyScheme{{Name: "big", Concepts: concepts}, {Name: "small", Concepts: concepts[:3]}}
	out := memrank.CutSchemesForWire(in)
	if len(in[0].Concepts) != 600 || in[0].ConceptsTotal != 0 || in[0].ConceptsNext != "" {
		t.Errorf("the cut changed its input: %d concepts, total %d", len(in[0].Concepts), in[0].ConceptsTotal)
	}
	if len(out[0].Concepts) != 500 || out[0].ConceptsTotal != 600 || out[0].ConceptsNext != "c499" {
		t.Errorf("cut = %d concepts, total %d, next %q; want 500, 600, c499", len(out[0].Concepts), out[0].ConceptsTotal, out[0].ConceptsNext)
	}
	if len(out[1].Concepts) != 3 || out[1].ConceptsTotal != 0 {
		t.Errorf("a small scheme was cut: %+v", out[1])
	}
	if _ = append(out[0].Concepts, memrank.OntologyConcept{Name: "x"}); concepts[500].Name != "500" {
		t.Error("an append on the cut wrote into the read")
	}
}

type schemePageWire struct {
	Scheme         string                    `json:"scheme"`
	DocumentID     string                    `json:"document_id"`
	ContentVersion string                    `json:"content_version"`
	Total          int                       `json:"total"`
	Concepts       []memrank.OntologyConcept `json:"concepts"`
	Next           *string                   `json:"next"`
}

func (e schemeDocEnv) describePage(t *testing.T, args string) (schemePageWire, string, bool) {
	t.Helper()
	_, r := e.do(t, e.opCtx, `{"op":"describe_ontology","scope":"tenant"`+args+`}`)
	if r.IsError {
		return schemePageWire{}, r.Text, true
	}
	var p schemePageWire
	if err := json.Unmarshal([]byte(r.Text), &p); err != nil {
		t.Fatal(err)
	}
	return p, r.Text, false
}

// TestDescribeOntology_SchemePagesEveryConceptOnceInReadOrder: paging a scheme of 1,200
// concepts with describe_ontology scheme/after returns every concept once, in the
// read's order, and the last page names no next.
func TestDescribeOntology_SchemePagesEveryConceptOnceInReadOrder(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	doc := e.addBigScheme(t, "big", 1200)
	e.confirm(t)
	full := schemeOf(e.tenantRead(t), "big").Concepts
	if len(full) != 1200 {
		t.Fatalf("the read holds %d concepts, want 1200", len(full))
	}
	var got []memrank.OntologyConcept
	after := ""
	for pages := 0; ; pages++ {
		if pages > 3 {
			t.Fatal("more than three pages of 500 for 1,200 concepts")
		}
		args := `,"scheme":"big"`
		if after != "" {
			args += `,"after":"` + after + `"`
		}
		p, text, isErr := e.describePage(t, args)
		if isErr {
			t.Fatalf("page %d: %s", pages, text)
		}
		if p.Scheme != "big" || p.DocumentID != doc || p.Total != 1200 || p.ContentVersion == "" {
			t.Fatalf("page %d header = %+v; want scheme big, document %s, total 1200, a content version", pages, p, doc)
		}
		got = append(got, p.Concepts...)
		if p.Next == nil {
			break
		}
		after = *p.Next
	}
	if len(got) != len(full) {
		t.Fatalf("paged %d concepts, want %d", len(got), len(full))
	}
	for i := range full {
		if got[i].ChunkID != full[i].ChunkID {
			t.Fatalf("concept %d is %s, want %s: pages lost, repeated or reordered a concept", i, got[i].Name, full[i].Name)
		}
	}
}

// TestDescribeOntology_SchemePageRefusals: an unknown scheme, a cursor naming no concept
// of the scheme, a limit out of range, and counts asked of a page are each refused with
// what to do instead.
func TestDescribeOntology_SchemePageRefusals(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	e.addBigScheme(t, "big", 30)
	e.confirm(t)
	for _, c := range []struct{ args, want string }{
		{`,"scheme":"nope"`, `no scheme "nope" is in force`},
		{`,"scheme":"big","after":"` + e.concept + `"`, "names no concept of scheme"},
		{`,"scheme":"big","limit":501`, "limit must be 1 to 500"},
		{`,"scheme":"big","limit":-1`, "limit must be 1 to 500"},
		{`,"scheme":"big","with_counts":true`, "do not apply to a page"},
	} {
		if _, text, isErr := e.describePage(t, c.args); !isErr || !strings.Contains(text, c.want) {
			t.Errorf("describe_ontology%s = %v %s; want refused with %q", c.args, isErr, text, c.want)
		}
	}
	if p, text, isErr := e.describePage(t, `,"scheme":"big","limit":7`); isErr || len(p.Concepts) != 7 || p.Next == nil {
		t.Errorf("limit 7 = %v %s; want 7 concepts and a next", isErr, text)
	}
}

// TestDescribeOntology_DraftSchemeIsNotPaged: describe_ontology describes what is in
// force, and a draft puts no scheme in force, so a draft's scheme is not paged either.
func TestDescribeOntology_DraftSchemeIsNotPaged(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	e.addBigScheme(t, "big", 30)
	if _, text, isErr := e.describePage(t, `,"scheme":"big"`); !isErr || !strings.Contains(text, "is in force") {
		t.Errorf("a draft's scheme paged: %s", text)
	}
	if p, err := SchemeConceptsPage(e.tenantRead(t), false, "big", "", 500); err != nil || p.Total != 30 {
		t.Errorf("the operator page of a draft's scheme = %+v %v; want its 30 concepts", p, err)
	}
}

// TestOntologyGates_SeeEveryConceptOfASchemeOver500: cutting answers leaves the cached
// read whole, so a gate still finds concept 551 of a scheme of 600 after describe_ontology
// and the wire cut have run.
func TestOntologyGates_SeeEveryConceptOfASchemeOver500(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	doc := e.addBigScheme(t, "big", 600)
	e.confirm(t)
	read := e.tenantRead(t)
	memrank.CutSchemesForWire(read.Schemes)
	e.describeSchemes(t)

	read = e.tenantRead(t) // the cached read, as the gates get it
	big := schemeOf(read, "big")
	if len(big.Concepts) != 600 {
		t.Fatalf("after the answers were cut the read holds %d concepts, want 600", len(big.Concepts))
	}
	c := big.Concepts[551]
	plan := e.planOf(t, connector.OntologyChange{Op: connector.OntologyPlanMove, Entry: c.ChunkID, Parent: e.docRoot(t, doc)})
	if len(plan.Changes) != 1 {
		t.Errorf("the plan of moving %s holds %d changes, want 1", c.Name, len(plan.Changes))
	}
}

// docRoot is a document's root chunk id.
func (e schemeDocEnv) docRoot(t *testing.T, doc string) string {
	t.Helper()
	return e.mustDo(t, e.opCtx, `{"op":"get_document","scope":"tenant","id":"`+doc+`"}`)["root_chunk_id"].(string)
}
