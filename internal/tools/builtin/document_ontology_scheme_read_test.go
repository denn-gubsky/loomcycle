package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// schemeOf is the scheme of that name in the read, nil when the read has none.
func schemeOf(read OntologyRead, name string) *memrank.OntologyScheme {
	for i := range read.Schemes {
		if read.Schemes[i].Name == name {
			return &read.Schemes[i]
		}
	}
	return nil
}

func outOfForceScheme(read OntologyRead, name string) *memrank.OntologyScheme {
	for i := range read.SchemesOutOfForce {
		if read.SchemesOutOfForce[i].Name == name {
			return &read.SchemesOutOfForce[i]
		}
	}
	return nil
}

func conceptNamed(s *memrank.OntologyScheme, name string) *memrank.OntologyConcept {
	if s == nil {
		return nil
	}
	for i := range s.Concepts {
		if s.Concepts[i].Name == name {
			return &s.Concepts[i]
		}
	}
	return nil
}

func (e schemeDocEnv) tenantRead(t *testing.T) OntologyRead {
	t.Helper()
	read, ok := e.d.tenantOntologyRead(e.opCtx)
	if !ok || read.DocumentID == "" {
		t.Fatalf("tenantOntologyRead: ok=%v %+v", ok, read)
	}
	return read
}

// addEntry files an in-force scheme entry in the ontology's Schemes section.
func (e schemeDocEnv) addEntry(t *testing.T, title, body string) string {
	t.Helper()
	b, _ := json.Marshal(body)
	return e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+e.section+
		`","title":"`+title+`","body":`+string(b)+`}`)["id"].(string)
}

// addConcept files an in-force chunk under parent in the scheme document.
func (e schemeDocEnv) addConcept(t *testing.T, parent, title, body string) string {
	t.Helper()
	b, _ := json.Marshal(body)
	return e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.schemeDoc+`","parent_id":"`+parent+
		`","title":"`+title+`","body":`+string(b)+`}`)["id"].(string)
}

func (e schemeDocEnv) setBody(t *testing.T, id, body string) {
	t.Helper()
	b, _ := json.Marshal(body)
	e.mustDo(t, e.opCtx, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":"%s","body":%s,"revision":%d}`, id, b, e.revision(t, id)))
}

// TestOntologyRead_SchemeDocumentConceptsAreRead: the concepts of a scheme whose entry
// names a scheme document are read from that document (RFC FO 3.4a conditions 3 and
// 4), with the same tags they would have inline.
func TestOntologyRead_SchemeDocumentConceptsAreRead(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	narrower := e.addConcept(t, e.concept, "Audit trails", "Audit records.\n@notation C.1")
	read := e.tenantRead(t)
	s := schemeOf(read, "file-plan")
	if s == nil {
		t.Fatalf("the scheme is not in the read: %+v / out of force %+v", read.Schemes, read.SchemesOutOfForce)
	}
	c := conceptNamed(s, "Compliance")
	if c == nil || c.ChunkID != e.concept || c.Tag != "file-plan/compliance" || c.Meaning != "Compliance records." {
		t.Fatalf("the scheme document's top concept was not read as written: %+v", s.Concepts)
	}
	n := conceptNamed(s, "Audit trails")
	if n == nil || n.ChunkID != narrower || n.Parent != "Compliance" || n.Tag != "file-plan/compliance/audit-trails" || n.Notation != "C.1" {
		t.Fatalf("the narrower concept was not read under its broader one: %+v", s.Concepts)
	}
	if read.partial || read.ContentVersion == "" {
		t.Errorf("a complete read is partial (%v) or has no content version (%q)", read.partial, read.ContentVersion)
	}
}

// TestOntologyRead_SchemeDocumentEditInvalidatesTheCachedRead: an edit inside the
// scheme document is an edit of the ontology. The cached read is not served after it,
// and the content version (RFC GQ P3) moves.
func TestOntologyRead_SchemeDocumentEditInvalidatesTheCachedRead(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	before := e.tenantRead(t)
	e.setBody(t, e.concept, "Compliance records.\n@notation C")
	after := e.tenantRead(t)
	if c := conceptNamed(schemeOf(after, "file-plan"), "Compliance"); c == nil || c.Notation != "C" {
		t.Fatalf("the read after an edit in the scheme document does not carry it: %+v", schemeOf(after, "file-plan"))
	}
	if before.ContentVersion == "" || before.ContentVersion == after.ContentVersion {
		t.Errorf("content version %q before and %q after an edit in the scheme document; want two different values",
			before.ContentVersion, after.ContentVersion)
	}
	// A new concept is an edit too: a count change, not only a revision.
	e.addConcept(t, e.schemeRoot, "Finance", "")
	if conceptNamed(schemeOf(e.tenantRead(t), "file-plan"), "Finance") == nil {
		t.Error("a concept added to the scheme document is not in the next read")
	}
}

// TestOntologyRead_MissingSchemeDocumentIsOutOfForceAndComplete: a referenced document
// that does not exist puts its scheme out of force, with an issue, and the read is
// complete (cacheable): the next read would give the same answer (owner ruling 2).
func TestOntologyRead_MissingSchemeDocumentIsOutOfForceAndComplete(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	e.addEntry(t, "lost", "@document 0123456789abcdef0123456789abcdef\n")
	read := e.tenantRead(t)
	if schemeOf(read, "lost") != nil {
		t.Fatalf("a scheme whose document does not exist is in force: %+v", read.Schemes)
	}
	s := outOfForceScheme(read, "lost")
	if s == nil || !strings.Contains(strings.Join(s.Issues, "; "), "does not exist") {
		t.Fatalf("the scheme is not listed out of force with the reason: %+v", read.SchemesOutOfForce)
	}
	if !strings.Contains(strings.Join(read.Issues, "; "), `"lost"`) {
		t.Errorf("no document-level issue names the scheme: %v", read.Issues)
	}
	if read.partial || read.ContentVersion == "" {
		t.Errorf("a missing document made the read partial (%v) or versionless (%q); it must stay cacheable", read.partial, read.ContentVersion)
	}
	if schemeOf(read, "file-plan") == nil {
		t.Error("the other scheme went out of force with it")
	}
}

// TestOntologyRead_InvalidSchemeDocumentReferenceIsOutOfForce: a reference the guard
// does not follow (the main document itself, a document an earlier scheme names) is not
// read either, so the read never shows concepts nobody guards.
func TestOntologyRead_InvalidSchemeDocumentReferenceIsOutOfForce(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	e.addEntry(t, "itself", "@document "+e.ontology+"\n")
	e.addEntry(t, "twice", "@document "+e.schemeDoc+"\n")
	read := e.tenantRead(t)
	for _, name := range []string{"itself", "twice"} {
		if schemeOf(read, name) != nil || outOfForceScheme(read, name) == nil {
			t.Errorf("scheme %q: in force %v, out of force %v; want out of force", name, schemeOf(read, name) != nil, outOfForceScheme(read, name) != nil)
		}
	}
	if conceptNamed(schemeOf(read, "file-plan"), "Compliance") == nil {
		t.Error("the first scheme naming the document lost it")
	}
}

// TestOntologyRead_SchemeDocumentFaultDropsTheSchemeAndIsPartial: a transient fault
// reading the scheme document drops the scheme and marks the read partial, so it is not
// cached and carries no content version.
func TestOntologyRead_SchemeDocumentFaultDropsTheSchemeAndIsPartial(t *testing.T) {
	bodies := map[string]string{"sec": "@section schemes", "ent": "@document doc2\n"}
	src := ontologySource{docID: "doc1", rootID: "root",
		rows: []ontologyChunk{
			{id: "root"},
			{id: "sec", parentID: "root", title: "Schemes"},
			{id: "ent", parentID: "sec", title: "topics"},
		},
		body: func(id string) (chunkBody, error) { return chunkBody{Body: bodies[id]}, nil },
		schemeDoc: func(string) (schemeDocRead, error) {
			return schemeDocRead{}, errors.New("connection reset by peer")
		},
	}
	read, _ := parseOntology(src, nil)
	if schemeOf(read, "topics") != nil {
		t.Errorf("a scheme whose document could not be read is in force: %+v", read.Schemes)
	}
	if !read.partial || read.ContentVersion != "" {
		t.Errorf("partial = %v, content version %q; want a partial read with no version", read.partial, read.ContentVersion)
	}
	if outOfForceScheme(read, "topics") == nil {
		t.Errorf("the dropped scheme is not listed out of force: %+v", read.SchemesOutOfForce)
	}

	// A source that cannot follow a scheme document (a release, until releases copy
	// them) puts the scheme out of force, and that is not a fault.
	src.schemeDoc = nil
	read, _ = parseOntology(src, nil)
	if schemeOf(read, "topics") != nil || outOfForceScheme(read, "topics") == nil || read.partial {
		t.Errorf("without a scheme document reader: in force %v, out of force %+v, partial %v; want out of force, complete",
			schemeOf(read, "topics") != nil, read.SchemesOutOfForce, read.partial)
	}
}

// faultyChunkBodyStore fails the body reads of the chunks in fail.
type faultyChunkBodyStore struct {
	store.Store
	fail map[string]bool
}

func (f *faultyChunkBodyStore) MemoryGet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string) (store.MemoryEntry, error) {
	if f.fail[strings.TrimPrefix(key, chunkBodyKeyPrefix)] {
		return store.MemoryEntry{}, errors.New("connection reset by peer")
	}
	return f.Store.MemoryGet(ctx, tenantID, scope, scopeID, key)
}

// TestOntologyRead_SchemeDocumentBodyFaultIsNotCached: a body of the scheme document
// that cannot be read makes the tenant read partial, and the partial read is not kept:
// the next read, once the store answers, is complete.
func TestOntologyRead_SchemeDocumentBodyFaultIsNotCached(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	fs := &faultyChunkBodyStore{Store: e.d.Store, fail: map[string]bool{e.concept: true}}
	e.d.Store = fs
	if read := e.tenantRead(t); !read.partial || read.ContentVersion != "" {
		t.Fatalf("a scheme document body fault left the read complete: partial=%v version=%q", read.partial, read.ContentVersion)
	}
	fs.fail = nil
	read := e.tenantRead(t)
	if c := conceptNamed(schemeOf(read, "file-plan"), "Compliance"); read.partial || c == nil || c.Meaning != "Compliance records." {
		t.Errorf("the partial read was cached: partial=%v concept=%+v", read.partial, c)
	}
}

// TestOntologyRead_SchemeDocumentHoldsConceptsOnly: the scheme document's root is not
// an entry, so a directive written on it does nothing; a section or a scheme header
// written on a concept inside it is reported, not read.
func TestOntologyRead_SchemeDocumentHoldsConceptsOnly(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	e.setBody(t, e.schemeRoot, "@ordered\n@render\n@section schemes\n")
	sec := e.addConcept(t, e.schemeRoot, "Nested section", "@section schemes")
	ref := e.addConcept(t, e.schemeRoot, "Nested reference", "@document "+e.other)
	hdr := e.addConcept(t, e.schemeRoot, "Nested header", "@origin adopted")
	read := e.tenantRead(t)
	s := schemeOf(read, "file-plan")
	if s == nil {
		t.Fatalf("the scheme is not in the read: %+v", read.SchemesOutOfForce)
	}
	if s.Ordered || s.Render {
		t.Errorf("a directive on the scheme document's root was read: ordered=%v render=%v", s.Ordered, s.Render)
	}
	for _, c := range s.Concepts {
		if c.Name == "Nested section" || c.Name == "Nested reference" || c.Name == "Nested header" {
			if len(c.Issues) == 0 {
				t.Errorf("concept %q (%s) carries a scheme-level directive and no issue", c.Name, c.ChunkID)
			}
		}
	}
	if conceptNamed(s, "Nested section") == nil || conceptNamed(s, "Nested reference") == nil || conceptNamed(s, "Nested header") == nil {
		t.Errorf("the concepts were not read: %v %v %v in %+v", sec, ref, hdr, s.Concepts)
	}
	// The other document is not followed from inside a scheme document.
	if _, r := e.do(t, e.agentCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.other+`","title":"still mine","body":"x"}`); r.IsError {
		t.Errorf("a @document inside the scheme document guarded another document: %s", r.Text)
	}
}

// TestOntologyRead_RenderOnDocumentSchemeIsIgnored: a scheme whose concepts are in a
// scheme document is never listed in the prompt; @render on its entry is reported
// (owner ruling 6).
func TestOntologyRead_RenderOnDocumentSchemeIsIgnored(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	entry := e.d.chunkIDForEntity(e.opCtx, mustTenantKey(t, e.d, e.opCtx), e.ontology, "file-plan")
	e.setBody(t, entry, "A large adopted file plan.\n@render\n@document "+e.schemeDoc+"\n")
	s := schemeOf(e.tenantRead(t), "file-plan")
	if s == nil || s.Render || !strings.Contains(strings.Join(s.Issues, "; "), "@render") {
		t.Fatalf("@render on a document scheme: %+v", s)
	}
	if conceptNamed(s, "Compliance") == nil {
		t.Errorf("the ignored @render took the concepts with it: %+v", s.Concepts)
	}
}

// TestOntologyRead_InlineConceptsUnderDocumentEntryAreNotRead: an entry naming a
// scheme document has its concepts there; a chunk written under the entry itself is
// reported and not read.
func TestOntologyRead_InlineConceptsUnderDocumentEntryAreNotRead(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	entry := e.d.chunkIDForEntity(e.opCtx, mustTenantKey(t, e.d, e.opCtx), e.ontology, "file-plan")
	e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+entry+
		`","title":"Inline","body":"written under the entry"}`)
	s := schemeOf(e.tenantRead(t), "file-plan")
	if s == nil {
		t.Fatal("the scheme is not in the read")
	}
	if conceptNamed(s, "Inline") != nil {
		t.Errorf("an inline concept under a @document entry was read: %+v", s.Concepts)
	}
	if conceptNamed(s, "Compliance") == nil {
		t.Errorf("the scheme document's concepts were not read: %+v", s.Concepts)
	}
	if !strings.Contains(strings.Join(s.Issues, "; "), "not read") {
		t.Errorf("no issue reports the inline chunk: %v", s.Issues)
	}
}

// TestOntologyRead_SchemeDocumentIsPagedPastRowCap: a scheme document larger than one
// query's row cap is read whole, page by page.
func TestOntologyRead_SchemeDocumentIsPagedPastRowCap(t *testing.T) {
	d, opCtx := cappedOntologyFixture(t, 20, "# Tenant Ontology\n\n## event\n")
	var b strings.Builder
	b.WriteString("# Big plan\n\n")
	for i := 0; i < 45; i++ {
		fmt.Fprintf(&b, "## concept%02d\n", i)
	}
	mj, _ := json.Marshal(b.String())
	out, r := docExec(t, d, opCtx, `{"op":"import_md","scope":"tenant","markdown":`+string(mj)+`}`)
	if r.IsError {
		t.Fatalf("import_md: %s", r.Text)
	}
	schemeDoc := out["document_id"].(string)
	read, err := d.OntologyTermsFromTree(opCtx, "tenant", memrank.OntologyPath)
	if err != nil || read.DocumentID == "" {
		t.Fatalf("read: %v", err)
	}
	sec, r := docExec(t, d, opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+read.DocumentID+`","parent_id":"`+read.RootChunkID+
		`","title":"Schemes","body":"@section schemes"}`)
	if r.IsError {
		t.Fatalf("section: %s", r.Text)
	}
	body, _ := json.Marshal("@document " + schemeDoc + "\n")
	if _, r = docExec(t, d, opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+read.DocumentID+`","parent_id":"`+sec["id"].(string)+
		`","title":"big","body":`+string(body)+`}`); r.IsError {
		t.Fatalf("entry: %s", r.Text)
	}
	read, err = d.OntologyTermsFromTree(opCtx, "tenant", memrank.OntologyPath)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	s := schemeOf(read, "big")
	if s == nil || len(s.Concepts) != 45 {
		n := -1
		if s != nil {
			n = len(s.Concepts)
		}
		t.Fatalf("read %d of the scheme document's 45 concepts (out of force: %+v)", n, read.SchemesOutOfForce)
	}
	if read.partial {
		t.Error("a paged read is partial")
	}
}

// TestDescribeOntology_ListsSchemesOutOfForce: describe_ontology names a scheme whose
// scheme document could not be followed, with the reason, beside the schemes in force.
func TestDescribeOntology_ListsSchemesOutOfForce(t *testing.T) {
	read := OntologyRead{DocumentID: "doc1", Confirmed: true, SchemesOutOfForce: []memrank.OntologyScheme{
		{Name: "lost", ChunkID: "ent", Document: "doc2", Issues: []string{"@document doc2 names a document that does not exist"}},
	}}
	b, err := json.Marshal(describeOntologyRead(read))
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Schemes           []json.RawMessage `json:"schemes"`
		SchemesOutOfForce []struct {
			Name     string   `json:"name"`
			Document string   `json:"document"`
			Issues   []string `json:"issues"`
		} `json:"schemes_out_of_force"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Schemes) != 0 || len(out.SchemesOutOfForce) != 1 || out.SchemesOutOfForce[0].Name != "lost" ||
		out.SchemesOutOfForce[0].Document != "doc2" || len(out.SchemesOutOfForce[0].Issues) != 1 {
		t.Errorf("describe_ontology answered %s; want the scheme listed under schemes_out_of_force only", b)
	}
}

// TestPagedChunkRows_ReadsEveryRowAndStopsPastTheCeiling: pages smaller than the
// document read it whole, each row once; past the ceiling nothing is returned, so a
// scheme document is never read in part.
func TestPagedChunkRows_ReadsEveryRowAndStopsPastTheCeiling(t *testing.T) {
	d, opCtx := cappedOntologyFixture(t, 4, "# Tenant Ontology\n\n## event\n")
	var b strings.Builder
	b.WriteString("# Plan\n\n")
	for i := 0; i < 12; i++ {
		fmt.Fprintf(&b, "## c%02d\n", i)
	}
	mj, _ := json.Marshal(b.String())
	out, r := docExec(t, d, opCtx, `{"op":"import_md","scope":"tenant","markdown":`+string(mj)+`}`)
	if r.IsError {
		t.Fatalf("import_md: %s", r.Text)
	}
	doc := out["document_id"].(string)
	key := mustTenantKey(t, d, opCtx)
	rows, over, err := d.pagedChunkRows(opCtx, key, doc, 5, 100)
	if err != nil || over {
		t.Fatalf("pagedChunkRows: over=%v err=%v", over, err)
	}
	seen := map[string]bool{}
	for _, c := range rows {
		seen[c.id] = true
	}
	if len(rows) != 13 || len(seen) != 13 {
		t.Errorf("read %d rows (%d distinct); want the root and 12 concepts, once each", len(rows), len(seen))
	}
	if rows, over, err = d.pagedChunkRows(opCtx, key, doc, 5, 10); err != nil || !over || rows != nil {
		t.Errorf("past the ceiling: over=%v rows=%d err=%v; want over and no rows", over, len(rows), err)
	}
}
