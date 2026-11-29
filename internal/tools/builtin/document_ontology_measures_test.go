package builtin

import (
	"context"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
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

// TestOntologyRead_ChunkUnderAMeasureIsNotRead: measures do not nest.
func TestOntologyRead_ChunkUnderAMeasureIsNotRead(t *testing.T) {
	f := newChangeFixture(t, measuresOntologyMD+"\n#### weights\n@factor two = 2\n")
	read := f.read()
	if len(read.Measures) != 3 {
		t.Fatalf("measures = %d, want 3", len(read.Measures))
	}
	if !strings.Contains(strings.Join(read.Issues, "\n"), `the chunk "weights" under the measure "tone-index" is not read`) {
		t.Errorf("issues = %v", read.Issues)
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
