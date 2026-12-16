package builtin

// document_import_scheme_into_test.go — import_scheme with into (RFC GM P1.5 follow-up):
// a classification imported into a scheme in force whose concepts are kept in a scheme
// document is filed there as concept proposals, nested as the source nests; accepting
// the import proposal puts every concept in force at once.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// importOutline is a three-level outline.
const importOutline = "# Subjects\n- `A` Alpha\n  note: The first.\n  - `A1` Alpha one\n    - `A1a` Alpha one a\n- `B` Beta\n"

// importEnv is a schemeDocEnv with a second, adopted scheme "subjects" whose scheme
// document is empty.
type importEnv struct {
	schemeDocEnv
	subjectsDoc, subjectsRoot, subjectsEntry string
}

func newImportEnv(t *testing.T) importEnv {
	t.Helper()
	return newImportEnvOn(t, newSchemeDocEnv(t, ""))
}

func newImportEnvOn(t *testing.T, base schemeDocEnv) importEnv {
	t.Helper()
	e := importEnv{schemeDocEnv: base}
	out := e.mustDo(t, e.opCtx, `{"op":"create_document","scope":"tenant","title":"Subject concepts","path":"/kb/schemes/subjects"}`)
	e.subjectsDoc, e.subjectsRoot = out["document_id"].(string), out["root_chunk_id"].(string)
	e.subjectsEntry = e.addEntry(t, "subjects", "Subject headings.\n@origin adopted\n@document "+e.subjectsDoc+"\n")
	return e
}

// doImport runs import_scheme into the scheme named into with an outline, as the agent
// (in a run) or as the operator.
func (e importEnv) doImport(t *testing.T, into, outline string, asAgent bool) (map[string]any, tools.Result) {
	t.Helper()
	ctx := e.opCtx
	if asAgent {
		ctx = e.agentCtx
	}
	mj, _ := json.Marshal(outline)
	return e.do(t, ctx, `{"op":"import_scheme","scope":"tenant","into":"`+into+`","markdown":`+string(mj)+`}`)
}

func (e importEnv) mustImport(t *testing.T, into, outline string, asAgent bool) map[string]any {
	t.Helper()
	out, r := e.doImport(t, into, outline, asAgent)
	if r.IsError {
		t.Fatalf("import_scheme into %s: %s", into, r.Text)
	}
	return out
}

func num(v any) int {
	f, _ := v.(float64)
	return int(f)
}

// chunkTitled is the scheme document chunk of that title.
func (e importEnv) chunkTitled(t *testing.T, title string) chunkRow {
	t.Helper()
	res, err := e.d.query(e.opCtx, mustTenantKey(t, e.d, e.opCtx), `SELECT id FROM chunks WHERE document_id = ? AND title = ?`, e.subjectsDoc, title)
	if err != nil || len(res.Rows) != 1 {
		t.Fatalf("chunk %q in the scheme document: %v rows=%v", title, err, res)
	}
	return e.row(t, asStr(res.Rows[0][0]))
}

// TestImportSchemeInto_FilesProposalsNestedInTheSchemeDocument: a three-level outline
// imported into an empty scheme document is filed there — top concepts under one import
// proposal under the root, narrower ones under their proposed parents — and nothing is
// in force.
func TestImportSchemeInto_FilesProposalsNestedInTheSchemeDocument(t *testing.T) {
	e := newImportEnv(t)
	out := e.mustImport(t, "subjects", importOutline, true)
	if num(out["filed"]) != 4 || out["complete"] != true || num(out["concepts"]) != 4 {
		t.Fatalf("import answered %v; want 4 filed, complete", out)
	}
	container := out["import_chunk_id"].(string)
	c := e.row(t, container)
	if c.DocumentID != e.subjectsDoc || c.ParentID != e.subjectsRoot || c.Status != memrank.OntologyStatusProposed {
		t.Fatalf("the import proposal is %+v; want a proposal under the scheme document's root", c)
	}
	alpha, one, oneA, beta := e.chunkTitled(t, "Alpha"), e.chunkTitled(t, "Alpha one"), e.chunkTitled(t, "Alpha one a"), e.chunkTitled(t, "Beta")
	for _, w := range []struct {
		got    chunkRow
		parent string
	}{{alpha, container}, {beta, container}, {one, alpha.ID}, {oneA, one.ID}} {
		if w.got.ParentID != w.parent || w.got.Status != memrank.OntologyStatusProposed || w.got.DocumentID != e.subjectsDoc {
			t.Errorf("%s is under %s with status %q; want a proposal under %s", w.got.Title, w.got.ParentID, w.got.Status, w.parent)
		}
	}
	b, err := e.d.readBody(e.opCtx, mustScopeOf(t, e), mustTenantKey(t, e.d, e.opCtx), alpha.ID)
	var m conceptProposalMark
	if err != nil || !proposalMark(b.Fields, conceptProposalField, &m) || m.Notation != "A" || m.Import != container {
		t.Errorf("Alpha's mark = %+v (%v); want notation A of import %s", m, err, container)
	}
	read := e.tenantRead(t)
	if s := schemeOf(read, "subjects"); s == nil || len(s.Concepts) != 0 {
		t.Fatalf("the scheme reads as %+v; want it in force with no concept in force", s)
	}
	for _, id := range []string{alpha.ID, one.ID, oneA.ID, beta.ID} {
		if p := proposalOf(read, id); p == nil || p.Status != memrank.OntologyStatusProposed {
			t.Errorf("concept %s is not listed as a proposal: %+v", id, p)
		}
	}
}

// mustScopeOf is the tenant Memory scope.
func mustScopeOf(t *testing.T, e importEnv) store.MemoryScope {
	t.Helper()
	_, mscope, err := e.d.resolveScope(e.opCtx, "tenant")
	if err != nil {
		t.Fatal(err)
	}
	return mscope
}

// TestAcceptSchemeImport_PutsEveryConceptInForceAtOnce: one operator accept of the import
// proposal puts every concept in force under its tag, adopted and locked, and the
// proposal's plan counts them first.
func TestAcceptSchemeImport_PutsEveryConceptInForceAtOnce(t *testing.T) {
	assertImportAcceptedWhole(t, newImportEnv(t))
}

// TestAcceptSchemeImport_PutsEveryConceptInForceAtOnceOnPostgres: the same on the
// postgres tier, whose SQL (the import record, the IN-list status flip, the re-parent)
// differs in dialect.
func TestAcceptSchemeImport_PutsEveryConceptInForceAtOnceOnPostgres(t *testing.T) {
	d, base := pgDocumentOrSkip(t)
	assertImportAcceptedWhole(t, newImportEnvOn(t, newSchemeDocEnvOn(t, d, base, "")))
}

func assertImportAcceptedWhole(t *testing.T, e importEnv) {
	t.Helper()
	container := e.mustImport(t, "subjects", importOutline, true)["import_chunk_id"].(string)
	plan := e.planOf(t, connector.OntologyChange{Op: connector.OntologyPlanProposal, ID: container})
	if len(plan.Changes) != 1 || plan.Changes[0].Counts["concepts"].N != 4 || plan.Changes[0].Risk != connector.OntologyRiskNone {
		t.Fatalf("the plan of the import = %+v; want one add counting 4 concepts", plan.Changes)
	}
	if err := e.acceptAsRoute(t, container, true); err != nil {
		t.Fatalf("accept: %v", err)
	}
	read := e.tenantRead(t)
	s := schemeOf(read, "subjects")
	if s == nil || len(s.Concepts) != 4 {
		t.Fatalf("the scheme reads as %+v; want 4 concepts in force", s)
	}
	want := map[string]string{"Alpha": "subjects/alpha", "Alpha one": "subjects/alpha/alpha-one",
		"Alpha one a": "subjects/alpha/alpha-one/alpha-one-a", "Beta": "subjects/beta"}
	for name, tag := range want {
		c := conceptNamed(s, name)
		if c == nil || c.Tag != tag || c.EntryStatus != "" {
			t.Errorf("%s reads as %+v; want it in force as %s", name, c, tag)
			continue
		}
		g := e.mustDo(t, e.opCtx, `{"op":"get_chunk","scope":"tenant","id":"`+c.ChunkID+`"}`)
		if body, _ := g["body"].(string); !memrank.DeclaresLocked(body) {
			t.Errorf("%s of an adopted scheme is not locked: %q", name, body)
		}
	}
	if c := conceptNamed(s, "Alpha"); c == nil || c.Notation != "A" {
		t.Errorf("Alpha's notation was not written: %+v", c)
	}
	if _, ok, _ := e.d.getChunkRow(e.opCtx, mustTenantKey(t, e.d, e.opCtx), container); ok {
		t.Error("the import proposal is still there after the accept")
	}
	for _, p := range read.Proposals {
		if p.Status == memrank.OntologyStatusProposed {
			t.Errorf("a proposal is left open: %+v", p)
		}
	}
}

// TestImportSchemeInto_ReimportFilesNothingNewAndListsChanges: the same outline again
// finds every concept unchanged, or already proposed before the accept, and files
// nothing; a label given differently is listed as changed and not filed.
func TestImportSchemeInto_ReimportFilesNothingNewAndListsChanges(t *testing.T) {
	e := newImportEnv(t)
	container := e.mustImport(t, "subjects", importOutline, true)["import_chunk_id"].(string)
	again := e.mustImport(t, "subjects", importOutline, true)
	if num(again["filed"]) != 0 || num(again["already_proposed"]) != 4 || again["import_chunk_id"] != container {
		t.Errorf("a repeat before the accept answered %v; want nothing filed, 4 already proposed", again)
	}
	if err := e.acceptAsRoute(t, container, true); err != nil {
		t.Fatalf("accept: %v", err)
	}
	again = e.mustImport(t, "subjects", importOutline, true)
	if num(again["filed"]) != 0 || num(again["unchanged"]) != 4 || num(again["changed_count"]) != 0 || again["import_chunk_id"] != nil {
		t.Errorf("a re-import answered %v; want 4 unchanged and nothing filed", again)
	}
	changed := strings.Replace(importOutline, "`A` Alpha", "`A` ALPHA", 1)
	changed = strings.Replace(changed, "`B` Beta", "`B2` Beta", 1)
	again = e.mustImport(t, "subjects", changed, true)
	if num(again["filed"]) != 0 || num(again["unchanged"]) != 2 || num(again["changed_count"]) != 2 {
		t.Fatalf("a re-import with a changed label and notation answered %v; want 2 changed, nothing filed", again)
	}
	list, _ := json.Marshal(again["changed"])
	if !strings.Contains(string(list), `"source_name":"ALPHA"`) || !strings.Contains(string(list), `"source_notation":"B2"`) {
		t.Errorf("changed lists %s", list)
	}
	if n := len(e.tenantRead(t).Proposals); n != 0 {
		t.Errorf("the re-imports filed %d proposals", n)
	}
}

// TestImportSchemeInto_NewConceptUnderAConceptInForceJoinsTheImport: a new narrower
// concept of a concept in force is filed under that concept, and the import accepts it.
func TestImportSchemeInto_NewConceptUnderAConceptInForceJoinsTheImport(t *testing.T) {
	e := newImportEnv(t)
	first := e.mustImport(t, "subjects", importOutline, false)["import_chunk_id"].(string)
	if err := e.acceptAsRoute(t, first, true); err != nil {
		t.Fatalf("accept: %v", err)
	}
	out := e.mustImport(t, "subjects", importOutline+"  - `B1` Beta one\n", false)
	if num(out["filed"]) != 1 || num(out["unchanged"]) != 4 {
		t.Fatalf("the second edition answered %v", out)
	}
	if b1 := e.chunkTitled(t, "Beta one"); b1.ParentID != e.chunkTitled(t, "Beta").ID {
		t.Errorf("Beta one was filed under %s, not under Beta in force", b1.ParentID)
	}
	if err := e.acceptAsRoute(t, out["import_chunk_id"].(string), true); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if c := conceptNamed(schemeOf(e.tenantRead(t), "subjects"), "Beta one"); c == nil || c.Tag != "subjects/beta/beta-one" {
		t.Errorf("Beta one reads as %+v", c)
	}
}

// TestImportSchemeInto_RefusesASchemeItCannotImportInto: into must name a scheme in
// force kept in a scheme document; each refusal writes nothing.
func TestImportSchemeInto_RefusesASchemeItCannotImportInto(t *testing.T) {
	e := newImportEnv(t)
	e.addEntry(t, "topics", "Inline topics.")
	retiredDoc := e.mustDo(t, e.opCtx, `{"op":"create_document","scope":"tenant","title":"Old concepts"}`)["document_id"].(string)
	b, _ := json.Marshal("@document " + retiredDoc + "\n")
	e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+e.section+
		`","title":"old","status":"retired","body":`+string(b)+`}`)
	for _, c := range []struct{ into, want string }{
		{"topics", "keeps its concepts inline"},
		{"old", "is retired"},
		{"nowhere", "no scheme named"},
	} {
		_, r := e.doImport(t, c.into, importOutline, true)
		if !r.IsError || !strings.Contains(r.Text, c.want) {
			t.Errorf("into %s answered %q; want a refusal saying %q", c.into, r.Text, c.want)
		}
	}
	if n := len(e.tenantRead(t).Proposals); n != 0 {
		t.Errorf("a refused import filed %d proposals", n)
	}
}

// TestImportSchemeInto_PastTheCeilingFilesNothing: an import that would leave the scheme
// document past its ceiling is refused before anything is written.
func TestImportSchemeInto_PastTheCeilingFilesNothing(t *testing.T) {
	e := newImportEnv(t)
	e.d.schemeImportCeiling = 4 // the import files 4 concepts and its import proposal
	_, r := e.doImport(t, "subjects", importOutline, true)
	if !r.IsError || !strings.Contains(r.Text, "past the limit of 4") {
		t.Fatalf("an import past the ceiling answered %q", r.Text)
	}
	res, err := e.d.query(e.opCtx, mustTenantKey(t, e.d, e.opCtx), `SELECT count(*) FROM chunks WHERE document_id = ?`, e.subjectsDoc)
	if err != nil || asInt(res.Rows[0][0]) != 1 {
		t.Errorf("the scheme document holds %v rows after the refusal; want its root only (%v)", res.Rows, err)
	}
	e.d.schemeImportCeiling = 5
	if _, r := e.doImport(t, "subjects", importOutline, true); r.IsError {
		t.Errorf("an import that fits the ceiling was refused: %s", r.Text)
	}
}

// TestAcceptSchemeImport_RefusedInsideARun: accepting a whole import is an operator's
// action. From a run the accept is refused, and an agent cannot clear the import
// proposal's status itself.
func TestAcceptSchemeImport_RefusedInsideARun(t *testing.T) {
	e := newImportEnv(t)
	container := e.mustImport(t, "subjects", importOutline, true)["import_chunk_id"].(string)
	handled, _, err := e.d.AcceptSchemeProposal(e.agentCtx, "tenant", container, nil)
	if !handled || !errors.Is(err, ErrSchemeProposalInvalid) || !strings.Contains(err.Error(), "operator") {
		t.Fatalf("an accept from a run = handled %v, %v; want refused as an operator's action", handled, err)
	}
	_, r := e.do(t, e.agentCtx, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":"%s","status":"","revision":%d}`, container, e.revision(t, container)))
	if !r.IsError {
		t.Error("an agent cleared the import proposal's status")
	}
	if s := schemeOf(e.tenantRead(t), "subjects"); s == nil || len(s.Concepts) != 0 {
		t.Errorf("a concept is in force after the refused accepts: %+v", s)
	}
}

// failingBodySets fails every chunk-body write after the first ok ones while armed.
type failingBodySets struct {
	store.Store
	armed bool
	ok    int
}

func (f *failingBodySets) MemorySet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string, value json.RawMessage, ttl time.Duration) error {
	if f.armed && strings.HasPrefix(key, chunkBodyKeyPrefix) {
		if f.ok <= 0 {
			return errors.New("connection reset by peer")
		}
		f.ok--
	}
	return f.Store.MemorySet(ctx, tenantID, scope, scopeID, key, value, ttl)
}

// TestAcceptSchemeImport_FaultLeavesNothingInForceAndAcceptsAgain: a fault while the
// accept writes the concepts' bodies leaves every concept a proposal; accepting again
// puts all of them in force, each with its directives once.
func TestAcceptSchemeImport_FaultLeavesNothingInForceAndAcceptsAgain(t *testing.T) {
	e := newImportEnv(t)
	container := e.mustImport(t, "subjects", importOutline, true)["import_chunk_id"].(string)
	fs := &failingBodySets{Store: e.d.Store, armed: true, ok: 2}
	e.d.Store = fs
	if err := e.acceptAsRoute(t, container, true); err == nil {
		t.Fatal("the accept succeeded through a failing store")
	}
	if s := schemeOf(e.tenantRead(t), "subjects"); s == nil || len(s.Concepts) != 0 {
		t.Fatalf("a failed accept put concepts in force: %+v", s)
	}
	fs.armed = false
	if err := e.acceptAsRoute(t, container, true); err != nil {
		t.Fatalf("accepting again: %v", err)
	}
	s := schemeOf(e.tenantRead(t), "subjects")
	if s == nil || len(s.Concepts) != 4 {
		t.Fatalf("after accepting again the scheme reads as %+v; want 4 concepts", s)
	}
	c := conceptNamed(s, "Alpha")
	g := e.mustDo(t, e.opCtx, `{"op":"get_chunk","scope":"tenant","id":"`+c.ChunkID+`"}`)
	if body, _ := g["body"].(string); strings.Count(body, "@notation A") != 1 || strings.Contains(body, "> @") {
		t.Errorf("Alpha's body after a resumed accept:\n%s", body)
	}
}

// TestImportSchemeInto_LargeImportIsFiledInBatchesPastTheRowCap: an import of 2,500
// concepts into a scheme document whose reads are capped at 300 rows is filed over two
// calls, the second continuing the first, and accepted whole.
func TestImportSchemeInto_LargeImportIsFiledInBatchesPastTheRowCap(t *testing.T) {
	d, opCtx := cappedOntologyFixture(t, 300, "# Tenant Ontology\n\n## event\n")
	read, err := d.OntologyTermsFromTree(opCtx, "tenant", memrank.OntologyPath)
	if err != nil || read.DocumentID == "" {
		t.Fatalf("read: %v", err)
	}
	must := func(req string) map[string]any {
		t.Helper()
		out, r := docExec(t, d, opCtx, req)
		if r.IsError {
			t.Fatalf("%.120s: %s", req, r.Text)
		}
		return out
	}
	doc := must(`{"op":"create_document","scope":"tenant","title":"Big concepts"}`)["document_id"].(string)
	sec := must(`{"op":"create_chunk","scope":"tenant","document_id":"` + read.DocumentID + `","parent_id":"` + read.RootChunkID +
		`","title":"Schemes","body":"@section schemes"}`)["id"].(string)
	body, _ := json.Marshal("@origin adopted\n@document " + doc + "\n")
	must(`{"op":"create_chunk","scope":"tenant","document_id":"` + read.DocumentID + `","parent_id":"` + sec + `","title":"big","body":` + string(body) + `}`)

	var b strings.Builder
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&b, "- `%02d` Top %02d\n", i, i)
		for j := 0; j < 49; j++ {
			fmt.Fprintf(&b, "  - Item %02d-%02d\n", i, j)
		}
	}
	mj, _ := json.Marshal(b.String())
	req := `{"op":"import_scheme","scope":"tenant","into":"big","markdown":` + string(mj) + `}`
	first := must(req)
	if num(first["filed"]) != schemeImportBatchMax || first["complete"] != false || num(first["remaining"]) != 500 {
		t.Fatalf("the first call answered filed=%v complete=%v remaining=%v", first["filed"], first["complete"], first["remaining"])
	}
	second := must(req)
	if num(second["filed"]) != 500 || second["complete"] != true || num(second["already_proposed"]) != schemeImportBatchMax ||
		second["import_chunk_id"] != first["import_chunk_id"] {
		t.Fatalf("the second call answered filed=%v complete=%v already_proposed=%v import=%v", second["filed"],
			second["complete"], second["already_proposed"], second["import_chunk_id"])
	}
	handled, rep, err := d.AcceptSchemeProposal(opCtx, "tenant", first["import_chunk_id"].(string), nil)
	if !handled || err != nil || rep.Concepts != 2500 {
		t.Fatalf("accept: handled=%v %+v %v", handled, rep, err)
	}
	read, err = d.OntologyTermsFromTree(opCtx, "tenant", memrank.OntologyPath)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	s := schemeOf(read, "big")
	if s == nil || len(s.Concepts) != 2500 {
		t.Fatalf("the scheme reads as %+v concepts (out of force: %+v)", s != nil, read.SchemesOutOfForce)
	}
	if c := conceptNamed(s, "Item 49-48"); c == nil || c.Tag != "big/top-49/item-49-48" {
		t.Errorf("the last concept reads as %+v", c)
	}
}
