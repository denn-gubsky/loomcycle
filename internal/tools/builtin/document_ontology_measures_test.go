package builtin

import (
	"context"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC GM P8.1 — the Measures section as the ontology reader reads it.

// measuresOntologyMD declares what the plan's worked example names, the example itself
// (standing), a measure whose class does not exist (rumours), and a measure that is
// locked (tone-index).
const measuresOntologyMD = "# Tenant Ontology\n\n" +
	"## Classes\n@section classes\n\n" +
	"### Document\n- `title` text\n\n" +
	"### Claim\nA claim the press makes.\n- `published` date\n- `confidence` number\n\n" +
	"### Person\n\n" +
	"### Outlet\n- `reliability` number\n\n" +
	"### Party\n\n" +
	"### Story\n\n" +
	"## Relations\n@section relations\n\n" +
	"### subject\n@qualifiers polarity, strength\n\n" +
	"### published_by\n@domain Claim\n@range Outlet\n\n" +
	"### aligned_with\n@domain Outlet\n@range Party\n@qualifiers towards\n\n" +
	"### story\n@domain Claim\n@range Story\n\n" +
	"## Schemes\n@section schemes\n\n" +
	"### traits\n\n#### honesty\n\n" +
	"## Measures\n@section measures\n\n" +
	"### standing\n" +
	"How the press presents a person on each trait, per day.\n" +
	"@taxonomy traits\n@members Claim\n@subject about Person\n@period day by published\n" +
	"@factor polarity = placement.polarity\n@factor strength = placement.strength\n" +
	"@factor confidence = member.confidence\n@factor reliability = path published_by.reliability\n" +
	"@factor alignment = edge published_by/aligned_with.towards\n" +
	"@distinct_by story max\n@rollup yes\n@decay 30d\n@scale -100 100 per 10\n@acl analysts\n\n" +
	"### rumours\n" +
	"@taxonomy traits\n@members Rumour\n@period week by published\n@factor one = 1\n@acl analysts\n\n" +
	"### tone-index\n" +
	"@taxonomy traits\n@members Claim\n@period month by published\n@factor one = 1\n@acl analysts\n@locked\n"

func newMeasuresFixture(t *testing.T) changeFixture {
	t.Helper()
	return newChangeFixture(t, measuresOntologyMD)
}

func measureOf(t *testing.T, read OntologyRead, name string) memrank.OntologyMeasure {
	t.Helper()
	for _, m := range read.Measures {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("no measure %q in the read (%d measures; issues %v)", name, len(read.Measures), read.Issues)
	return memrank.OntologyMeasure{}
}

// TestOntologyRead_MeasureFailingItsChecksIsOutOfForceAlone: the Measures section is
// read, not taken out of force as an unknown kind; the worked example is in force; a
// measure naming a class that does not exist is out of force with an issue; and the
// rest of the ontology stays in force.
func TestOntologyRead_MeasureFailingItsChecksIsOutOfForceAlone(t *testing.T) {
	f := newMeasuresFixture(t)
	read := f.read()
	if !hasSection(read.Sections, memrank.SectionMeasures) {
		t.Fatalf("sections = %v, want measures among them (issues %v)", read.Sections, read.Issues)
	}
	for _, iss := range read.Issues {
		if strings.Contains(iss, "unknown section kind") {
			t.Errorf("the Measures section was read as an unknown kind: %s", iss)
		}
	}
	if m := measureOf(t, read, "standing"); !m.InForce || m.ChunkID == "" {
		t.Errorf("standing: in force %v, chunk %q, issues %v", m.InForce, m.ChunkID, m.Issues)
	}
	r := measureOf(t, read, "rumours")
	if r.InForce || !strings.Contains(strings.Join(r.Issues, "; "), "Rumour is not a declared class") {
		t.Errorf("rumours: in force %v, issues %v", r.InForce, r.Issues)
	}
	if _, ok := termByName(read, "Claim"); !ok || len(read.Relations) != 4 || len(read.Schemes) != 1 {
		t.Errorf("the rest of the ontology is not in force: Claim %v, %d relations, %d schemes", ok, len(read.Relations), len(read.Schemes))
	}
	issues := ontologyIssues(read)
	if !strings.Contains(strings.Join(issues, "\n"), `measure "rumours": @members Rumour`) {
		t.Errorf("the plan's issues do not name the measure: %v", issues)
	}
}

// TestOntologyRead_NoMeasuresSectionReadsNoMeasures: without the section nothing is a
// measure — not the root, whose parent is the empty id a missing section names.
func TestOntologyRead_NoMeasuresSectionReadsNoMeasures(t *testing.T) {
	read := newRetiredFixture(t).read()
	if read.Measures != nil {
		t.Errorf("an ontology without a Measures section reads %d measures: %+v", len(read.Measures), read.Measures)
	}
}

// TestOntologyRead_ChunkUnderAMeasureTakesItOutOfForce: measures do not nest; a factor
// written in a child chunk is not read, so the measure it was meant for is out of force
// rather than computed without it.
func TestOntologyRead_ChunkUnderAMeasureTakesItOutOfForce(t *testing.T) {
	f := newChangeFixture(t, measuresOntologyMD+"\n#### weights\n@factor two = 2\n")
	read := f.read()
	if len(read.Measures) != 3 {
		t.Fatalf("measures = %d, want 3", len(read.Measures))
	}
	m := measureOf(t, read, "tone-index")
	if m.InForce || !strings.Contains(strings.Join(m.Issues, "; "), `the chunk "weights" under it is not read`) {
		t.Errorf("tone-index: in force %v, issues %v", m.InForce, m.Issues)
	}
	if s := measureOf(t, read, "standing"); !s.InForce {
		t.Errorf("standing is out of force: %v", s.Issues)
	}
}

// TestOntologyContentVersion_MeasureEditChangesIt (RFC FO review §6: a definition
// changes the content version): re-weighting a measure moves the version.
func TestOntologyContentVersion_MeasureEditChangesIt(t *testing.T) {
	f := newMeasuresFixture(t)
	before := f.read().ContentVersion
	if before == "" {
		t.Fatal("no content version")
	}
	id := f.chunk("standing")
	body := strings.Replace(f.body(id), "@decay 30d", "@decay 7d", 1)
	if text := f.update(f.ctx, id, map[string]any{"body": body}); text != "" {
		t.Fatalf("edit standing: %s", text)
	}
	after := f.read()
	if after.ContentVersion == before {
		t.Errorf("the content version stayed %s after a measure's @decay changed", before)
	}
	if m := measureOf(t, after, "standing"); m.DecayDays != 7 {
		t.Errorf("standing decay = %d after the edit", m.DecayDays)
	}
}

// TestOntology_RetiredMeasureIsKeptAndMarked: the operator retires a measure (nothing
// rests on it, so no plan is asked for); it stays in the read, marked, and the content
// version moves.
func TestOntology_RetiredMeasureIsKeptAndMarked(t *testing.T) {
	f := newMeasuresFixture(t)
	before := f.read().ContentVersion
	if text := f.setStatus(f.ctx, f.chunk("standing"), memrank.OntologyStatusRetired); text != "" {
		t.Fatalf("retire standing: %s", text)
	}
	read := f.read()
	if m := measureOf(t, read, "standing"); m.EntryStatus != memrank.OntologyStatusRetired {
		t.Errorf("standing entry status = %q, want retired", m.EntryStatus)
	}
	if read.ContentVersion == before {
		t.Error("retiring a measure did not move the content version")
	}
}

// TestOntology_LockedMeasureCannotBeRetiredOrRenamed: @locked applies to a measure as to
// any entry, for the operator and an admin alike.
func TestOntology_LockedMeasureCannotBeRetiredOrRenamed(t *testing.T) {
	f := newMeasuresFixture(t)
	id := f.chunk("tone-index")
	for name, ctx := range map[string]context.Context{"operator": f.ctx, "admin": adminCtx(f.ctx)} {
		wantLocked(t, name+" retire", f.setStatus(ctx, id, memrank.OntologyStatusRetired), `measure "tone-index" carries @locked`)
		wantLocked(t, name+" rename", f.update(ctx, id, map[string]any{"title": "tone"}), `measure "tone-index" carries @locked`)
		wantLocked(t, name+" delete", f.deleteChunk(ctx, id), `measure "tone-index" carries @locked`)
	}
	if st := f.status(id); st != "" {
		t.Errorf("status = %q after the refused retire", st)
	}
}

// TestProposeEntity_ChangeOfAMeasureIsRefused: an agent's change proposal cannot target a
// measure; an operator edits it directly.
func TestProposeEntity_ChangeOfAMeasureIsRefused(t *testing.T) {
	f := newMeasuresFixture(t)
	f.refused(map[string]any{"change": "retire", "entry": f.chunk("standing")}, "is a measure")
	f.refused(map[string]any{"change": "edit", "entry": f.chunk("standing"), "meaning": "Plain."}, "is a measure")
}

func describedMeasure(t *testing.T, out ontologyDescription, name string) memrank.OntologyMeasure {
	t.Helper()
	for _, m := range out.Measures {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("describe_ontology lists no measure %q (%d measures)", name, len(out.Measures))
	return memrank.OntologyMeasure{}
}

func addGroup(t *testing.T, f changeFixture, name string) {
	t.Helper()
	if _, err := f.d.Store.GroupPut(f.ctx, store.GroupRow{TenantID: "tnt", Name: name}); err != nil {
		t.Fatal(err)
	}
}

// TestDescribeOntology_ListsMeasuresWithPartsAndForce: each measure is listed with its
// description, its parts, whether it is in force and its issues.
func TestDescribeOntology_ListsMeasuresWithPartsAndForce(t *testing.T) {
	f := newMeasuresFixture(t)
	addGroup(t, f, "analysts")
	out := describeOntologyVia(t, f.d, f.ctx)
	if len(out.Measures) != 3 {
		t.Fatalf("measures = %d, want 3", len(out.Measures))
	}
	s := describedMeasure(t, out, "standing")
	if !s.InForce || s.Meaning != "How the press presents a person on each trait, per day." || s.Taxonomy != "traits" ||
		s.Members != "Claim" || len(s.Factors) != 5 || s.DecayDays != 30 || s.Scale == nil || s.ACL != "analysts" {
		t.Errorf("standing = %+v", s)
	}
	if r := describedMeasure(t, out, "rumours"); r.InForce || len(r.Issues) == 0 {
		t.Errorf("rumours: in force %v, issues %v", r.InForce, r.Issues)
	}
	if ti := describedMeasure(t, out, "tone-index"); !ti.Locked || !ti.InForce {
		t.Errorf("tone-index: locked %v, in force %v (%v)", ti.Locked, ti.InForce, ti.Issues)
	}
	_, res := docExec(t, f.d, f.ctx, `{"op":"describe_ontology"}`)
	for _, key := range []string{`"measures"`, `"in_force"`, `"factors"`, `"decay_days"`} {
		if !strings.Contains(res.Text, key) {
			t.Errorf("the answer has no %s", key)
		}
	}
}

// TestDescribeOntology_MeasureNamingNoGroupOfTheTenantIsOutOfForce: @acl names a group
// the tenant lacks; creating the group puts the measure in force with no edit.
func TestDescribeOntology_MeasureNamingNoGroupOfTheTenantIsOutOfForce(t *testing.T) {
	f := newMeasuresFixture(t)
	s := describedMeasure(t, describeOntologyVia(t, f.d, f.ctx), "standing")
	if s.InForce || !strings.Contains(strings.Join(s.Issues, "; "), `@acl "analysts" is not a group of this tenant`) {
		t.Fatalf("standing without the group: in force %v, issues %v", s.InForce, s.Issues)
	}
	if !measureOf(t, f.read(), "standing").InForce {
		t.Fatal("the group check leaked into the shared read")
	}
	addGroup(t, f, "analysts")
	if s := describedMeasure(t, describeOntologyVia(t, f.d, f.ctx), "standing"); !s.InForce {
		t.Errorf("standing with the group: issues %v", s.Issues)
	}
}

// TestDescribeOntology_ADraftDescribesNoMeasures: a draft governs nothing.
func TestDescribeOntology_ADraftDescribesNoMeasures(t *testing.T) {
	d, base, _ := documentFixture(t)
	ctx := operatorCtx(installTenantOntology(t, d, base, measuresOntologyMD, memrank.OntologyDraftStatus))
	if out := describeOntologyVia(t, d, ctx); len(out.Measures) != 0 {
		t.Errorf("a draft describes %d measures", len(out.Measures))
	}
}
