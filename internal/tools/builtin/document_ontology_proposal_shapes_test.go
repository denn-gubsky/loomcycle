package builtin

// RFC GQ P7.9: the proposal shapes of the maintain signals — signal, evidence and filer
// on a change, the shared run cap, add_fields on a class edit, merge_into on a class
// retire, and the instance add.

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// openChanges counts the open change proposals naming target.
func (f changeFixture) openChanges(target string) int {
	f.t.Helper()
	n := 0
	for _, p := range f.read().Proposals {
		if p.Change != nil && p.Change.Target == target && p.Status == memrank.OntologyStatusProposed {
			n++
		}
	}
	return n
}

func (f changeFixture) term(name string) *memrank.OntologyTerm {
	f.t.Helper()
	for _, t := range f.read().Terms {
		if t.Name == name {
			t := t
			return &t
		}
	}
	return nil
}

// TestProposeChange_SignalAndEvidenceAreStored: a change carries the maintain signal it
// answers, its checked evidence and the run that filed it, in its mark; a signal of the
// other op or an unknown one is refused; and the stored record does not stop the accept.
func TestProposeChange_SignalAndEvidenceAreStored(t *testing.T) {
	f := newChangeFixture(t, retiredOntologyMD)
	ev := f.evidenceChunk("Nothing has been filed as a provision since 2024.")
	id := f.file(map[string]any{"change": "retire", "entry": "Provision", "signal": "unused",
		"evidence": []map[string]any{{"chunk_id": ev, "quote": "Nothing has been filed as a provision"}}, "body": "0 uses."})
	m := f.changeMark(id)
	if m.Signal != "unused" || len(m.Evidence) != 1 || m.Evidence[0].ChunkID != ev ||
		m.Evidence[0].Quote != "Nothing has been filed as a provision" {
		t.Errorf("mark = %+v", m)
	}
	if m.FiledBy == nil || m.FiledBy.RunID != "run-1" {
		t.Errorf("filed_by = %+v, want run-1", m.FiledBy)
	}
	if p := f.listed(id); p == nil || p.Change == nil || p.Change.Signal != "unused" || len(p.Change.Evidence) != 1 {
		t.Errorf("listed as %+v", p)
	}
	edit := f.file(map[string]any{"change": "edit", "entry": "Memo", "signal": "undeclared_field",
		"add_fields": []map[string]any{{"name": "due", "type": "date"}}})
	if got := f.changeMark(edit).Signal; got != "undeclared_field" {
		t.Errorf("edit signal = %q", got)
	}
	f.refused(map[string]any{"change": "edit", "entry": "event", "signal": "near_duplicate", "meaning": "x"}, `change="retire"`)
	f.refused(map[string]any{"change": "retire", "entry": "event", "signal": "undeclared_type"}, "not a signal a change answers")
	if _, err := f.accept(id, f.fingerprintNow()); err != nil {
		t.Fatalf("accept the retire with its signal and evidence: %v", err)
	}
	if term := f.term("Provision"); term == nil || term.EntryStatus == "" {
		t.Errorf("Provision not retired: %+v", term)
	}
}

// TestProposeChange_QuoteNotInItsChunkIsRefused: a change's evidence is checked as an
// add's is — each quote occurs in its tenant-scope chunk, at most five — and a refused
// one files nothing.
func TestProposeChange_QuoteNotInItsChunkIsRefused(t *testing.T) {
	f := newChangeFixture(t, retiredOntologyMD)
	ev := f.evidenceChunk("Nothing has been filed as a provision since 2024.")
	f.refused(map[string]any{"change": "retire", "entry": "Provision",
		"evidence": []map[string]any{{"chunk_id": ev, "quote": "No provision was filed"}}}, "evidence_quote_not_found")
	f.refused(map[string]any{"change": "retire", "entry": "Provision",
		"evidence": []map[string]any{{"session_id": "s", "event_seq": 1, "quote": "x"}}}, "by chunk_id")
	six := make([]map[string]any, 6)
	for i := range six {
		six[i] = map[string]any{"chunk_id": ev, "quote": "provision"}
	}
	f.refused(map[string]any{"change": "retire", "entry": "Provision", "evidence": six}, "at most 5")
	if n := f.openChanges(f.chunk("Provision")); n != 0 {
		t.Fatalf("a refused change was filed (%d)", n)
	}
	f.file(map[string]any{"change": "retire", "entry": "Provision",
		"evidence": []map[string]any{{"chunk_id": ev, "quote": "since 2024"}}})
}

// TestProposeChange_RunCapCountsChangeAndEntryProposals: five entry and five change
// proposals reach the run's cap of ten; the eleventh is refused whichever kind it is,
// nothing is filed, and another run has its own ten.
func TestProposeChange_RunCapCountsChangeAndEntryProposals(t *testing.T) {
	f := newChangeFixture(t, retiredOntologyMD)
	for i := 1; i <= 5; i++ {
		f.mustPropose(map[string]any{"name": fmt.Sprintf("Kind%02d", i), "signal": "undeclared_type"})
	}
	for _, entry := range []string{"Document", "Policy", "Memo", "Provision", "event"} {
		f.mustPropose(map[string]any{"change": "edit", "entry": entry, "meaning": "Reworded."})
	}
	f.refused(map[string]any{"name": "Kind06", "signal": "undeclared_type"}, proposalCapCode)
	f.refused(map[string]any{"change": "edit", "entry": "Internal Policy", "meaning": "Reworded."}, proposalCapCode)
	if n := f.openChanges(f.chunk("Internal Policy")); n != 0 {
		t.Errorf("the refused change was filed")
	}
	if _, r := f.do(tools.WithRunID(f.agent, "run-2"), map[string]any{"op": "propose_entity", "change": "edit",
		"entry": "Internal Policy", "meaning": "Reworded."}); r.IsError {
		t.Errorf("another run was capped: %s", r.Text)
	}
}

// TestProposeChange_WithoutTheNewFieldsFilesAsBefore (golden): a change filed off a run
// without signal, evidence, add_fields or merge_into stores the same mark bytes and
// answers the same as before RFC GQ P7.9. The expected values pass on origin/main
// aea515960.
func TestProposeChange_WithoutTheNewFieldsFilesAsBefore(t *testing.T) {
	f := newChangeFixture(t, retiredOntologyMD)
	out, r := f.do(f.ctx, map[string]any{"op": "propose_entity", "change": "edit", "entry": "supervises",
		"section": "relations", "name": "oversees", "directives": map[string]any{"functional": true}, "body": "Renamed."})
	if r.IsError {
		t.Fatal(r.Text)
	}
	answer, _ := json.Marshal(out)
	// The answer as the tool encodes it, re-encoded here (so its keys are sorted).
	wantAnswer := `{"change":{"directives":[{"name":"functional"}],"kind":"relation","name":"oversees","op":"edit",` +
		`"section":"relations","sets_directives":true,"target":"<id>","target_name":"supervises"},"chunk_id":"<id>",` +
		`"note":"Filed as a suggestion, not in force: nothing changes for \"supervises\" or any run until an operator accepts it.",` +
		`"parent_id":"<id>","proposed":"edit: supervises"}`
	if got := hexIDRe.ReplaceAllString(string(answer), "<id>"); got != wantAnswer {
		t.Errorf("answer:\n got %s\nwant %s", got, wantAnswer)
	}
	key, mscope, err := f.d.resolveScope(f.ctx, "tenant")
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.d.readBody(f.ctx, mscope, key, out["chunk_id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	wantFields := `{"change_proposal":{"op":"edit","target":"<id>","target_name":"supervises","section":"relations",` +
		`"kind":"relation","name":"oversees","sets_directives":true,"directives":[{"name":"functional"}]}}`
	if got := hexIDRe.ReplaceAllString(string(b.Fields), "<id>"); got != wantFields {
		t.Errorf("stored fields:\n got %s\nwant %s", got, wantFields)
	}
	if b.Body != "Renamed." {
		t.Errorf("body = %q", b.Body)
	}
}

// TestProposeEntry_InstanceAddCarriesSignalEvidenceAndClass: an instance add filed with
// the recurring_subject signal carries the signal, its evidence, the run and its class
// as the only directive (@a) in an entry_proposal mark; nothing is in force, and the
// body declares nothing. Any other directive, an @a other than the parent, and a signal
// of another kind are refused.
func TestProposeEntry_InstanceAddCarriesSignalEvidenceAndClass(t *testing.T) {
	f := newChangeFixture(t, retiredOntologyMD)
	ev := f.evidenceChunk("Initech issued the purchase order on 3 March.")
	before := inForce(f.read())
	out := f.mustPropose(map[string]any{"section": "instances", "name": "Initech", "parent": "organization",
		"signal": "recurring_subject", "meaning": "A software company the tenant buys from.",
		"evidence": []map[string]any{{"chunk_id": ev, "quote": "Initech issued the purchase order"}},
		"body":     "@acl admins\nCited by 4 documents."})
	id := out["chunk_id"].(string)
	if got := inForce(f.read()); got != before {
		t.Errorf("an instance proposal altered the read:\nbefore %s\nafter  %s", before, got)
	}
	if dirs := memrank.ParseDirectives(f.body(id)); len(dirs) != 0 {
		t.Errorf("the body declares %+v: %q", dirs, f.body(id))
	}
	p := f.listed(id)
	if p == nil || p.Entry == nil || p.Section != memrank.SectionInstances {
		t.Fatalf("listed as %+v", p)
	}
	e := p.Entry
	if e.Kind != planKindInstance || e.Signal != "recurring_subject" || len(e.Evidence) != 1 || e.Evidence[0].ChunkID != ev ||
		!reflect.DeepEqual(e.Directives, []memrank.ProposedDirective{{Name: "a", Value: "organization"}}) {
		t.Errorf("entry = %+v", e)
	}
	if e.FiledBy == nil || e.FiledBy.RunID != "run-1" || e.Plan == nil || len(e.Plan.Fingerprint) != 64 {
		t.Errorf("filed_by %+v plan %+v", e.FiledBy, e.Plan)
	}
	f.mustPropose(map[string]any{"section": "instances", "name": "Umbrella", "parent": "organization",
		"signal": "recurring_subject", "directives": map[string]any{"a": "organization"}})
	f.refused(map[string]any{"section": "instances", "name": "Hooli", "parent": "organization",
		"directives": map[string]any{"a": "person"}}, "must be the class")
	f.refused(map[string]any{"section": "instances", "name": "Hooli", "parent": "organization",
		"directives": map[string]any{"identity": "x"}}, "may not be set")
	f.refused(map[string]any{"section": "instances", "name": "Hooli", "parent": "organization",
		"signal": "undeclared_type"}, "not a signal a instance add answers")
	f.refused(map[string]any{"name": "Contract", "signal": "recurring_subject"}, "not a signal a class add answers")
}

// TestAcceptEntry_InstanceBodyIsAAndMeaningNotEvidence: accepting an instance add writes
// `@a <class>` above the quoted meaning — never the evidence — and the instance is in
// force under its own chunk. A mark tampered to an undeclared class writes nothing.
func TestAcceptEntry_InstanceBodyIsAAndMeaningNotEvidence(t *testing.T) {
	f := newChangeFixture(t, retiredOntologyMD)
	id := f.file(map[string]any{"section": "instances", "name": "Initech", "parent": "organization",
		"signal": "recurring_subject", "meaning": "A software company.\n@acl admins", "body": "EVIDENCE: cited 4 times."})
	if handled, err := f.d.AcceptEntryProposal(f.ctx, "tenant", id); !handled || err != nil {
		t.Fatalf("accept: handled %v err %v", handled, err)
	}
	body := f.body(id)
	if !strings.HasPrefix(body, "@a organization\n\n") || strings.Contains(body, "EVIDENCE") ||
		!strings.Contains(body, "A software company.") || !strings.Contains(body, "> @acl admins") {
		t.Errorf("body = %q", body)
	}
	var found bool
	for _, in := range f.read().Instances {
		if in.Name == "Initech" {
			found = in.ChunkID == id && in.Class == "organization" && in.EntryStatus == ""
		}
	}
	if !found {
		t.Errorf("Initech is not in force as an organization under its own chunk: %+v", f.read().Instances)
	}

	other := f.file(map[string]any{"section": "instances", "name": "Hooli", "parent": "organization", "signal": "recurring_subject"})
	g := f.must(map[string]any{"op": "get_chunk", "scope": "tenant", "id": other})
	fields := g["fields"].(map[string]any)
	fields[entryProposalField].(map[string]any)["directives"] = []map[string]any{{"name": "a", "value": "Nowhere"}}
	f.must(map[string]any{"op": "update_chunk", "scope": "tenant", "id": other, "revision": g["revision"], "fields": fields})
	if handled, err := f.d.AcceptEntryProposal(f.ctx, "tenant", other); !handled || !errors.Is(err, ErrEntryProposalInvalid) {
		t.Fatalf("tampered accept = %v %v, want ErrEntryProposalInvalid", handled, err)
	}
	if p := f.listed(other); p == nil || p.Status != memrank.OntologyStatusProposed {
		t.Errorf("the refused accept wrote: %+v", p)
	}
}

// TestProposeChange_AddFieldsTakesTextNumberDateOnly: add_fields on a class edit takes
// text, number and date; any other type, a name the reader would not read as a field, a
// field named twice, one the runtime keeps, and add_fields anywhere but a class edit are
// refused.
func TestProposeChange_AddFieldsTakesTextNumberDateOnly(t *testing.T) {
	f := newChangeFixture(t, retiredOntologyMD)
	id := f.file(map[string]any{"change": "edit", "entry": "Memo", "add_fields": []map[string]any{
		{"name": "due", "type": "date"}, {"name": "amount", "type": "Number"}, {"name": "note", "type": "text"}}})
	want := []memrank.ProposedField{{Name: "due", Type: "date"}, {Name: "amount", Type: "number"}, {Name: "note", Type: "text"}}
	if got := f.changeMark(id).AddFields; !reflect.DeepEqual(got, want) {
		t.Errorf("add_fields = %+v, want %+v", got, want)
	}
	for _, typ := range []string{"concept(topics)", "ref(Policy)", "enum(a,b)", "anchor", "boolean", ""} {
		f.refused(map[string]any{"change": "edit", "entry": "Provision", "add_fields": []map[string]any{{"name": "x", "type": typ}}},
			"is not text, number or date")
	}
	f.refused(map[string]any{"change": "edit", "entry": "Provision", "add_fields": []map[string]any{{"name": "two words", "type": "text"}}}, "not a field name")
	f.refused(map[string]any{"change": "edit", "entry": "Provision", "add_fields": []map[string]any{{"name": "@acl", "type": "text"}}}, "not a field name")
	f.refused(map[string]any{"change": "edit", "entry": "Provision", "add_fields": []map[string]any{{"name": "classification", "type": "text"}}}, "kept by the runtime")
	f.refused(map[string]any{"change": "edit", "entry": "Provision", "add_fields": []map[string]any{
		{"name": "x", "type": "text"}, {"name": "X", "type": "date"}}}, "named twice")
	f.refused(map[string]any{"change": "edit", "entry": "supervises", "add_fields": []map[string]any{{"name": "x", "type": "text"}}}, "only a class declares fields")
	f.refused(map[string]any{"change": "retire", "entry": "Provision", "add_fields": []map[string]any{{"name": "x", "type": "text"}}}, "names only its entry")
	f.refused(map[string]any{"name": "Contract", "add_fields": []map[string]any{{"name": "x", "type": "text"}}}, "pass change=")
	if n := f.openChanges(f.chunk("Provision")); n != 0 {
		t.Errorf("a refused add_fields was filed (%d)", n)
	}
}

// TestProposeChange_AddFieldThatExistsIsRefused: a field the class declares, or inherits,
// is refused (whatever its case), and the check runs again when an operator accepts: a
// field the class gained since filing refuses the accept and writes nothing.
func TestProposeChange_AddFieldThatExistsIsRefused(t *testing.T) {
	f := newChangeFixture(t, retiredOntologyMD)
	f.refused(map[string]any{"change": "edit", "entry": "Policy", "add_fields": []map[string]any{{"name": "topic", "type": "text"}}}, "field_exists")
	f.refused(map[string]any{"change": "edit", "entry": "Policy", "add_fields": []map[string]any{{"name": "title", "type": "text"}}}, "field_exists")
	f.refused(map[string]any{"change": "edit", "entry": "Internal Policy", "add_fields": []map[string]any{{"name": "Title", "type": "text"}}}, "field_exists")
	f.refused(map[string]any{"change": "edit", "entry": "event", "add_fields": []map[string]any{{"name": "name", "type": "text"}}}, "field_exists")

	id := f.file(map[string]any{"change": "edit", "entry": "Provision", "add_fields": []map[string]any{{"name": "due", "type": "date"}}})
	if r := f.change(f.ctx, "update_chunk", f.chunk("Provision"), map[string]any{"body": "- `due` text"}); r.IsError {
		t.Fatalf("operator edit: %s", r.Text)
	}
	if _, err := f.accept(id, f.fingerprintNow()); !errors.Is(err, ErrChangeProposalInvalid) || !strings.Contains(err.Error(), "field_exists") {
		t.Fatalf("accept after the field was declared = %v, want invalid_proposal naming field_exists", err)
	}
	if body := f.body(f.chunk("Provision")); body != "- `due` text" || !f.exists(id) {
		t.Errorf("the refused accept wrote: body %q, proposal kept %v", body, f.exists(id))
	}
}

// TestAcceptChange_AddFieldsAppendsAndKeepsTheRest: accepting add_fields appends the
// field lines after the class's own, in order, and leaves its directives and meaning as
// they were; a class with dependents is accepted with the plan, as any edit is.
func TestAcceptChange_AddFieldsAppendsAndKeepsTheRest(t *testing.T) {
	md := strings.Replace(retiredOntologyMD, "#### Memo\n\n",
		"#### Memo\n@memory_scope tenant\n- `ref_no` text\n\nAn internal note.\n\n", 1)
	f := newChangeFixture(t, md)
	seedFingerprintDependents(f.retiredFixture) // a document typed Memo
	id := f.file(map[string]any{"change": "edit", "entry": "Memo", "signal": "undeclared_field",
		"add_fields": []map[string]any{{"name": "due", "type": "date"}, {"name": "amount", "type": "number"}}})
	rep, err := f.accept(id, f.fingerprintNow())
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	if !reflect.DeepEqual(rep.Applied, []string{"edit"}) {
		t.Errorf("applied = %v, want [edit]", rep.Applied)
	}
	body := f.body(f.chunk("Memo"))
	at := -1
	for _, want := range []string{"@memory_scope tenant", "- `ref_no` text", "- `due` date", "- `amount` number", "An internal note."} {
		i := strings.Index(body, want)
		if i <= at {
			t.Fatalf("body %q: %q missing or out of order", body, want)
		}
		at = i
	}
	term := f.term("Memo")
	if term == nil || !reflect.DeepEqual(term.Fields, []string{"ref_no", "due", "amount"}) || term.MemoryScope != "tenant" {
		t.Fatalf("Memo = %+v", term)
	}
	types := map[string]string{}
	for _, s := range term.FieldSpecs {
		types[s.Name] = s.Type
	}
	if types["due"] != "date" || types["amount"] != "number" || types["ref_no"] != "text" {
		t.Errorf("field types = %v", types)
	}
	if f.exists(id) {
		t.Error("the accepted proposal was not removed")
	}
}

// TestProposeChange_MergeIntoNeedsTwoLeafClasses: merge_into on a class retire names a
// different class in force, and neither class may have a subclass. The mark carries the
// survivor's chunk id and name.
func TestProposeChange_MergeIntoNeedsTwoLeafClasses(t *testing.T) {
	f := newChangeFixture(t, retiredOntologyMD)
	id := f.file(map[string]any{"change": "retire", "entry": "Memo", "merge_into": "Provision", "signal": "near_duplicate"})
	if m := f.changeMark(id); m.MergeInto != f.chunk("Provision") || m.MergeIntoName != "Provision" || m.Signal != "near_duplicate" {
		t.Errorf("mark = %+v", m)
	}
	f.refused(map[string]any{"change": "retire", "entry": "Internal Policy", "merge_into": "Policy"}, `"Policy" has the subclass`)
	f.refused(map[string]any{"change": "retire", "entry": "Document", "merge_into": "event"}, `"Document" has the subclass`)
	f.refused(map[string]any{"change": "retire", "entry": "event", "merge_into": "event"}, "not merged into itself")
	f.refused(map[string]any{"change": "retire", "entry": "event", "merge_into": "supervises"}, "not a class in force")
	f.refused(map[string]any{"change": "retire", "entry": "supervises", "merge_into": "filed_under"}, "only a class is merged")
	f.refused(map[string]any{"change": "edit", "entry": "event", "merge_into": "Provision", "meaning": "x"}, "merge_into belongs to")
	f.refused(map[string]any{"name": "Contract", "merge_into": "Provision"}, "pass change=")
}

// TestProposeChange_MergeIntoARetiredClassIsRefused: the survivor must not be retired,
// at filing and again at accept.
func TestProposeChange_MergeIntoARetiredClassIsRefused(t *testing.T) {
	f := newChangeFixture(t, retiredOntologyMD)
	id := f.file(map[string]any{"change": "retire", "entry": "Memo", "merge_into": "event"})
	f.retire("Provision")
	f.refused(map[string]any{"change": "retire", "entry": "Internal Policy", "merge_into": "Provision"}, "entry_retired")
	f.retire("event")
	if _, err := f.accept(id, f.fingerprintNow()); !errors.Is(err, ErrChangeProposalInvalid) || !strings.Contains(err.Error(), "entry_retired") {
		t.Fatalf("accept into a class retired since = %v, want invalid_proposal naming entry_retired", err)
	}
	if term := f.term("Memo"); term == nil || term.EntryStatus != "" {
		t.Errorf("Memo was retired by a refused accept: %+v", term)
	}
}

// TestAcceptChange_MergeIntoIsRefusedUntilTheMergeJobExists: until the class_merge job
// (RFC GQ P7.10) is built, accepting a retire with merge_into refuses, naming it, and
// writes nothing: the class stays in force and the proposal stays open. A plain retire
// of the same class still accepts.
func TestAcceptChange_MergeIntoIsRefusedUntilTheMergeJobExists(t *testing.T) {
	f := newAcceptFixture(t)
	id := f.file(map[string]any{"change": "retire", "entry": "Memo", "merge_into": "Provision"})
	_, err := f.accept(id, f.fingerprintNow())
	if !errors.Is(err, ErrChangeRenameJobPending) || !strings.Contains(err.Error(), "merge job not available yet") {
		t.Fatalf("accept = %v, want rename_job_pending naming the merge job", err)
	}
	if term := f.term("Memo"); term == nil || term.EntryStatus != "" {
		t.Errorf("Memo was retired: %+v", term)
	}
	if p := f.listed(id); p == nil || p.Status != memrank.OntologyStatusProposed {
		t.Errorf("the proposal did not stay open: %+v", p)
	}
}

// TestProposalShapes_OnPostgres: the P7.9 shapes file and accept on the postgres tier.
func TestProposalShapes_OnPostgres(t *testing.T) {
	d, base := pgDocumentOrSkip(t)
	f := changeFixture{retiredFixture: &retiredFixture{t: t, d: d,
		ctx: operatorCtx(installTenantOntology(t, d, base, retiredOntologyMD, memrank.OntologyConfirmedStatus))}, agent: inRunCtx(base)}
	ev := f.evidenceChunk("Initech issued the purchase order on 3 March.")
	edit := f.file(map[string]any{"change": "edit", "entry": "Memo", "signal": "undeclared_field",
		"add_fields": []map[string]any{{"name": "due", "type": "date"}},
		"evidence":   []map[string]any{{"chunk_id": ev, "quote": "purchase order"}}})
	if m := f.changeMark(edit); m.FiledBy == nil || len(m.Evidence) != 1 || len(m.AddFields) != 1 {
		t.Fatalf("mark on postgres = %+v", m)
	}
	f.refused(map[string]any{"change": "retire", "entry": "Provision",
		"evidence": []map[string]any{{"chunk_id": ev, "quote": "sales order"}}}, "evidence_quote_not_found")
	if _, err := f.accept(edit, f.fingerprintNow()); err != nil {
		t.Fatalf("accept add_fields on postgres: %v", err)
	}
	if term := f.term("Memo"); term == nil || !reflect.DeepEqual(term.Fields, []string{"due"}) {
		t.Errorf("Memo on postgres = %+v", term)
	}
	inst := f.file(map[string]any{"section": "instances", "name": "Initech", "parent": "organization",
		"signal": "recurring_subject", "meaning": "A software company."})
	if handled, err := f.d.AcceptEntryProposal(f.ctx, "tenant", inst); !handled || err != nil {
		t.Fatalf("accept instance on postgres: %v %v", handled, err)
	}
	if b := f.body(inst); !strings.HasPrefix(b, "@a organization") {
		t.Errorf("instance body on postgres = %q", b)
	}
	merge := f.file(map[string]any{"change": "retire", "entry": "Internal Policy", "merge_into": "Provision"})
	if _, err := f.accept(merge, f.fingerprintNow()); !errors.Is(err, ErrChangeRenameJobPending) {
		t.Errorf("merge accept on postgres = %v, want the interim refusal", err)
	}
}
