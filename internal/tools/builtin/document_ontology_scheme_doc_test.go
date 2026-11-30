package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// schemeDocEnv is a tenant ontology whose Schemes section has an entry naming a scheme
// document with @document (RFC GM P1.5), and a second document nothing names.
type schemeDocEnv struct {
	d                 *Document
	opCtx, agentCtx   context.Context
	base              context.Context
	ontology, ontRoot string
	section           string // the Schemes section header
	schemeDoc         string // named by the scheme entry
	schemeRoot        string
	concept           string // a chunk of the scheme document
	other             string // a tenant document nothing names
}

func (e schemeDocEnv) do(t *testing.T, ctx context.Context, req string) (map[string]any, tools.Result) {
	t.Helper()
	return docExec(t, e.d, ctx, req)
}

func (e schemeDocEnv) mustDo(t *testing.T, ctx context.Context, req string) map[string]any {
	t.Helper()
	out, r := e.do(t, ctx, req)
	if r.IsError {
		t.Fatalf("%s: %s", req, r.Text)
	}
	return out
}

// newSchemeDocEnv builds the ontology and its scheme document. entryStatus is the
// scheme entry's status ("" = in force).
func newSchemeDocEnv(t *testing.T, entryStatus string) schemeDocEnv {
	t.Helper()
	d, base, _ := documentFixture(t)
	return newSchemeDocEnvOn(t, d, base, entryStatus)
}

// newSchemeDocEnvOn is newSchemeDocEnv on a Document already built (the postgres
// tier's, from pgDocumentOrSkip).
func newSchemeDocEnvOn(t *testing.T, d *Document, base context.Context, entryStatus string) schemeDocEnv {
	t.Helper()
	d, opCtx, base := ontologyAgentFixtureOn(t, d, base)
	e := schemeDocEnv{d: d, opCtx: opCtx, base: base, agentCtx: tools.WithRunID(base, "r_agent")}
	read, err := d.OntologyTermsFromTree(opCtx, "tenant", memrank.OntologyPath)
	if err != nil || read.DocumentID == "" {
		t.Fatalf("fixture ontology: %v %+v", err, read)
	}
	e.ontology, e.ontRoot = read.DocumentID, read.RootChunkID

	out := e.mustDo(t, opCtx, `{"op":"create_document","scope":"tenant","title":"File plan concepts","path":"/kb/schemes/file-plan"}`)
	e.schemeDoc, e.schemeRoot = out["document_id"].(string), out["root_chunk_id"].(string)
	out = e.mustDo(t, opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.schemeDoc+`","parent_id":"`+e.schemeRoot+
		`","title":"Compliance","body":"Compliance records."}`)
	e.concept = out["id"].(string)
	out = e.mustDo(t, opCtx, `{"op":"create_document","scope":"tenant","title":"Team notes","path":"/kb/notes"}`)
	e.other = out["document_id"].(string)

	out = e.mustDo(t, opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+e.ontRoot+
		`","title":"Schemes","body":"@section schemes"}`)
	e.section = out["id"].(string)
	body, _ := json.Marshal("A large adopted file plan.\n@origin adopted\n@document " + e.schemeDoc + "\n")
	status := ""
	if entryStatus != "" {
		status = `,"status":"` + entryStatus + `"`
	}
	e.mustDo(t, opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+e.section+
		`","title":"file-plan","body":`+string(body)+status+`}`)
	return e
}

func (e schemeDocEnv) revision(t *testing.T, id string) int {
	t.Helper()
	g := e.mustDo(t, e.opCtx, `{"op":"get_chunk","scope":"tenant","id":"`+id+`"}`)
	return int(g["revision"].(float64))
}

// TestOntologyGuard_SchemeDocumentRefusesAgentWrite: a referenced scheme document is
// under the ontology's write guard (RFC FO 3.4a condition 1). An agent with full
// tenant Document authority can no more edit it than the main document.
func TestOntologyGuard_SchemeDocumentRefusesAgentWrite(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	md, _ := json.Marshal("## Smuggled\n")
	for _, c := range []struct{ name, req string }{
		{"create a live concept", `{"op":"create_chunk","scope":"tenant","document_id":"` + e.schemeDoc + `","parent_id":"` + e.schemeRoot + `","title":"Live","body":""}`},
		{"edit a concept", fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":"%s","body":"changed","revision":%d}`, e.concept, e.revision(t, e.concept))},
		{"delete a concept", `{"op":"delete_chunk","scope":"tenant","id":"` + e.concept + `"}`},
		{"import over it", `{"op":"import_md","scope":"tenant","document_id":"` + e.schemeDoc + `","markdown":` + string(md) + `}`},
		{"delete the document", `{"op":"delete_document","scope":"tenant","id":"` + e.schemeDoc + `"}`},
		{"tag it", `{"op":"add_tags","scope":"tenant","document_id":"` + e.schemeDoc + `","tags":["x"]}`},
	} {
		_, r := e.do(t, e.agentCtx, c.req)
		if !r.IsError || !(strings.Contains(r.Text, "may not modify the ontology") || strings.Contains(r.Text, "may only add a PROPOSED")) {
			t.Errorf("an agent was allowed to %s in the scheme document: %s", c.name, r.Text)
		}
	}
	if g := e.mustDo(t, e.opCtx, `{"op":"get_chunk","scope":"tenant","id":"`+e.concept+`"}`); g["body"] == "changed" {
		t.Error("a refused edit landed")
	}
	// The guard is still scoped: a document nothing names stays writable.
	if _, r := e.do(t, e.agentCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.other+`","title":"note","body":"x"}`); r.IsError {
		t.Errorf("an agent lost a write to an ordinary tenant document: %s", r.Text)
	}
}

// TestOntologyGuard_SchemeDocumentAcceptsProposedChunk: as on the main document, the
// one write an agent may make in a scheme document is a proposal.
func TestOntologyGuard_SchemeDocumentAcceptsProposedChunk(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	out, r := e.do(t, e.agentCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.schemeDoc+`","parent_id":"`+e.concept+
		`","title":"Regulatory reporting","body":"Seen in 4 documents.","status":"proposed"}`)
	if r.IsError {
		t.Fatalf("a proposed concept in the scheme document was refused: %s", r.Text)
	}
	if id, _ := out["id"].(string); id == "" {
		t.Fatalf("no chunk id: %v", out)
	}
	// The same chunk without the proposed status is refused.
	if _, r := e.do(t, e.agentCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.schemeDoc+`","parent_id":"`+e.concept+
		`","title":"Decided","body":""}`); !r.IsError {
		t.Error("a live concept was accepted beside the proposal")
	}
}

// TestOntologyGuard_SchemeDocSetFaultRefusesWrite: when the ontology's bodies cannot be
// read, which documents are the ontology's is unknown, and the write is refused rather
// than read as "no scheme documents".
func TestOntologyGuard_SchemeDocSetFaultRefusesWrite(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	fs := &faultyBodyStore{Store: e.d.Store}
	e.d.Store = fs
	fs.armed = true
	// A proposal: allowed when the set can be read (the test above), so a refusal here
	// can only come from the fault.
	_, r := e.do(t, e.agentCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.schemeDoc+`","parent_id":"`+e.schemeRoot+
		`","title":"Filed while faulted","body":"","status":"proposed"}`)
	if !r.IsError || !strings.Contains(r.Text, "could not determine") {
		t.Fatalf("a write was let through while the ontology could not be read: %s", r.Text)
	}
	fs.armed = false
	if _, r := e.do(t, e.agentCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.schemeDoc+`","parent_id":"`+e.schemeRoot+
		`","title":"Filed after","body":"","status":"proposed"}`); r.IsError {
		t.Errorf("a failed read was memoized: %s", r.Text)
	}
}

// TestOntologyScheme_ProposedEntryReferenceGuardsNothing: only an entry in force is
// followed. An agent may file a proposed scheme entry, so if a proposal's @document
// were followed, any agent could put any tenant document out of everyone's reach.
func TestOntologyScheme_ProposedEntryReferenceGuardsNothing(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	// The agent files a proposal naming the other document, by a raw create_chunk.
	body, _ := json.Marshal("@document " + e.other + "\n")
	if _, r := e.do(t, e.agentCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+e.section+
		`","title":"hijack","body":`+string(body)+`,"status":"proposed"}`); r.IsError {
		t.Fatalf("filing the proposal: %s", r.Text)
	}
	if _, r := e.do(t, e.agentCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.other+`","title":"still mine","body":"x"}`); r.IsError {
		t.Errorf("a proposal's @document guarded the document: %s", r.Text)
	}

	// An entry filed proposed by the operator is not followed either.
	p := newSchemeDocEnv(t, memrank.OntologyStatusProposed)
	if _, r := p.do(t, p.agentCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+p.schemeDoc+`","title":"live","body":"x"}`); r.IsError {
		t.Errorf("a proposed scheme entry guarded its document: %s", r.Text)
	}
}

// TestOntologyDocSet_FollowsOnlyAValidReference: a reference is followed only to a
// document of the same tenant scope that is not the main ontology, holds no reserved
// name, is not a subject document and no earlier scheme names.
func TestOntologyDocSet_FollowsOnlyAValidReference(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	key := mustTenantKey(t, e.d, e.opCtx)
	reserved := e.mustDo(t, e.opCtx, `{"op":"create_document","scope":"tenant","title":"Entities","path":"`+memrank.EntitiesPath+`"}`)["document_id"].(string)
	subject := e.mustDo(t, e.opCtx, `{"op":"create_document","scope":"tenant","title":"Ada","type":"person","subject":"Ada","natural_key":"person:ada"}`)["document_id"].(string)
	userDoc := e.mustDo(t, e.opCtx, `{"op":"create_document","scope":"user","title":"Mine"}`)["document_id"].(string)
	for i, ref := range []string{e.ontology, "0123456789abcdef0123456789abcdef", reserved, subject, userDoc, e.schemeDoc} {
		body, _ := json.Marshal("@document " + ref + "\n")
		e.mustDo(t, e.opCtx, fmt.Sprintf(`{"op":"create_chunk","scope":"tenant","document_id":"%s","parent_id":"%s","title":"s%d","body":%s}`,
			e.ontology, e.section, i, body))
	}
	docs, err := e.d.ontologyDocSet(e.opCtx, key)
	if err != nil {
		t.Fatalf("ontologyDocSet: %v", err)
	}
	if docs.main != e.ontology || len(docs.schemes) != 1 || !docs.isScheme(e.schemeDoc) {
		t.Fatalf("set = %+v; want the main document and %s only", docs, e.schemeDoc)
	}
	// The first entry naming it keeps it; the later s5 does not take it over.
	entry := e.d.chunkIDForEntity(e.opCtx, key, e.ontology, "file-plan")
	if docs.schemes[e.schemeDoc] != entry {
		t.Errorf("scheme document owned by %s, want the first entry %s", docs.schemes[e.schemeDoc], entry)
	}
	if got := docs.ids(); len(got) != 2 || got[0] != e.ontology {
		t.Errorf("ids() = %v", got)
	}
}

// TestNeutraliseDirectives_QuotesDocumentDirective: an agent's evidence never carries
// a live @document into the ontology. A proposal accepted as written would otherwise
// point a scheme at a document of the agent's choosing.
func TestNeutraliseDirectives_QuotesDocumentDirective(t *testing.T) {
	body := neutraliseDirectives("Seen often.\n@document 0123456789abcdef0123456789abcdef\n  @document abc\n")
	if s := memrank.ParseSchemeBody("x", body); s.Document != "" {
		t.Errorf("a @document survived neutralising: %q in\n%s", s.Document, body)
	}
	if !strings.Contains(body, "> @document 0123456789abcdef0123456789abcdef") {
		t.Errorf("the directive was not quoted:\n%s", body)
	}
}
