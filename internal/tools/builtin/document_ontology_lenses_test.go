package builtin

import (
	"context"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
)

// RFC HU P4 — the Lenses section and a scheme's @lens as the ontology reader reads them.

// lensesOntologyMD declares a subspace lens excluding the topics scheme (stance), a raw
// lens that is locked (plain), and a lens with one anchor (thin, out of force). The
// traits scheme uses stance; topics uses stance too, which stance excludes; moods names
// thin, which is out of force; places names a lens that does not exist.
const lensesOntologyMD = "# Tenant Ontology\n\n" +
	"## Classes\n@section classes\n\n" +
	"### Document\n- `title` text\n\n" +
	"## Schemes\n@section schemes\n\n" +
	"### traits\n@lens stance\n\n#### honesty\n\n" +
	"### topics\n@lens stance\n\n#### budget\n\n" +
	"### moods\n@lens thin\n\n#### calm\n\n" +
	"### places\n@lens nowhere\n\n#### here\n\n" +
	"## Lenses\n@section lenses\n\n" +
	"### stance\n" +
	"Where a text stands between the two poles.\n" +
	"@kind subspace\n" +
	"@anchors The policy is good and should be kept.\n" +
	"@anchors The policy is harmful and should be dropped.\n" +
	"@excluding topics\n\n" +
	"### plain\n@kind raw\n@locked\n\n" +
	"### thin\n@kind subspace\n@anchors only one\n"

func newLensesFixture(t *testing.T) changeFixture {
	t.Helper()
	return newChangeFixture(t, lensesOntologyMD)
}

func lensOf(t *testing.T, lenses []memrank.OntologyLens, name string) memrank.OntologyLens {
	t.Helper()
	for _, l := range lenses {
		if l.Name == name {
			return l
		}
	}
	t.Fatalf("no lens %q (%d lenses)", name, len(lenses))
	return memrank.OntologyLens{}
}

func schemeIssues(t *testing.T, read OntologyRead, name string) string {
	t.Helper()
	for _, s := range read.Schemes {
		if s.Name == name {
			return strings.Join(s.Issues, "; ")
		}
	}
	t.Fatalf("no scheme %q in the read", name)
	return ""
}

// TestOntologyRead_LensesAreReadAndCheckedAgainstSchemes: the Lenses section is read,
// not taken out of force as an unknown kind; a malformed lens is out of force alone;
// each scheme's @lens is checked against the lenses in force.
func TestOntologyRead_LensesAreReadAndCheckedAgainstSchemes(t *testing.T) {
	read := newLensesFixture(t).read()
	if !hasSection(read.Sections, memrank.SectionLenses) {
		t.Fatalf("sections = %v, want lenses among them (issues %v)", read.Sections, read.Issues)
	}
	for _, iss := range read.Issues {
		if strings.Contains(iss, "unknown section kind") {
			t.Errorf("the Lenses section was read as an unknown kind: %s", iss)
		}
	}
	if l := lensOf(t, read.Lenses, "stance"); !l.InForce || l.ChunkID == "" || len(l.Anchors) != 2 || l.Excluding != "topics" {
		t.Errorf("stance = %+v", l)
	}
	if l := lensOf(t, read.Lenses, "plain"); !l.InForce || !l.Locked || l.Kind != memrank.LensKindRaw {
		t.Errorf("plain = %+v", l)
	}
	if l := lensOf(t, read.Lenses, "thin"); l.InForce {
		t.Errorf("thin is in force with one anchor")
	}
	for scheme, want := range map[string]string{
		"traits": "",
		"topics": "excludes this scheme itself",
		"moods":  "names a lens that is not in force",
		"places": "is not a lens of the Lenses section",
	} {
		got := schemeIssues(t, read, scheme)
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("scheme %s issues = %q, want %q", scheme, got, want)
		}
	}
	issues := strings.Join(ontologyIssues(read), "\n")
	if !strings.Contains(issues, `lens "thin": a subspace lens takes 2 to 64 @anchors`) {
		t.Errorf("the plan's issues do not name the lens: %v", issues)
	}
}

// TestOntologyRead_SchemeLensWithNoLensesSectionIsAnIssue: the scheme check runs even
// without the section, so a scheme naming a lens is told none exists.
func TestOntologyRead_SchemeLensWithNoLensesSectionIsAnIssue(t *testing.T) {
	md := lensesOntologyMD[:strings.Index(lensesOntologyMD, "## Lenses")]
	read := newChangeFixture(t, md).read()
	if read.Lenses != nil {
		t.Errorf("an ontology without a Lenses section reads %d lenses", len(read.Lenses))
	}
	if got := schemeIssues(t, read, "traits"); !strings.Contains(got, "is not a lens of the Lenses section") {
		t.Errorf("traits issues = %q", got)
	}
}

// TestOntologyRead_ChunkUnderALensTakesItOutOfForce: lenses do not nest; an anchor in a
// child chunk is not read, so the lens is out of force rather than built without it.
func TestOntologyRead_ChunkUnderALensTakesItOutOfForce(t *testing.T) {
	read := newChangeFixture(t, lensesOntologyMD+"\n#### more\n@anchors a third pole\n").read()
	l := lensOf(t, read.Lenses, "thin")
	if !strings.Contains(strings.Join(l.Issues, "; "), `the chunk "more" under it is not read`) {
		t.Errorf("thin issues %v", l.Issues)
	}
	if s := lensOf(t, read.Lenses, "stance"); !s.InForce {
		t.Errorf("stance is out of force: %v", s.Issues)
	}
}

// TestOntologyContentVersion_LensAnchorEditChangesIt: re-anchoring a lens moves the
// content version and the plan's signature of the entry.
func TestOntologyContentVersion_LensAnchorEditChangesIt(t *testing.T) {
	f := newLensesFixture(t)
	read := f.read()
	before := read.ContentVersion
	if before == "" {
		t.Fatal("no content version")
	}
	id := f.chunk("stance")
	e := planEntries(read)[id]
	if e.Kind != planKindLens {
		t.Fatalf("stance plan entry kind = %q, want %q", e.Kind, planKindLens)
	}
	sigBefore := entrySignature(read, e)
	body := strings.Replace(f.body(id), "should be dropped", "should be replaced", 1)
	if text := f.update(f.ctx, id, map[string]any{"body": body}); text != "" {
		t.Fatalf("edit stance: %s", text)
	}
	after := f.read()
	if after.ContentVersion == before {
		t.Errorf("the content version stayed %s after a lens's anchor changed", before)
	}
	if entrySignature(after, e) == sigBefore {
		t.Error("the plan signature of stance did not move with its anchors")
	}
	if l := lensOf(t, after.Lenses, "stance"); l.Anchors[1] != "The policy is harmful and should be replaced." {
		t.Errorf("stance anchors after the edit = %v", l.Anchors)
	}
}

// TestOntology_LockedLensCannotBeRetiredOrRenamed: @locked applies to a lens as to any
// entry.
func TestOntology_LockedLensCannotBeRetiredOrRenamed(t *testing.T) {
	f := newLensesFixture(t)
	id := f.chunk("plain")
	for name, ctx := range map[string]context.Context{"operator": f.ctx, "admin": adminCtx(f.ctx)} {
		wantLocked(t, name+" retire", f.setStatus(ctx, id, memrank.OntologyStatusRetired), `lens "plain" carries @locked`)
		wantLocked(t, name+" rename", f.update(ctx, id, map[string]any{"title": "flat"}), `lens "plain" carries @locked`)
	}
}

// TestOntology_RetiredLensFailsItsSchemes: a retired lens stays in the read, marked, and
// a scheme naming it is told so.
func TestOntology_RetiredLensFailsItsSchemes(t *testing.T) {
	f := newLensesFixture(t)
	if text := f.setStatus(f.ctx, f.chunk("stance"), memrank.OntologyStatusRetired); text != "" {
		t.Fatalf("retire stance: %s", text)
	}
	read := f.read()
	if l := lensOf(t, read.Lenses, "stance"); l.EntryStatus != memrank.OntologyStatusRetired {
		t.Errorf("stance entry status = %q, want retired", l.EntryStatus)
	}
	if got := schemeIssues(t, read, "traits"); !strings.Contains(got, "names a retired lens") {
		t.Errorf("traits issues = %q", got)
	}
}

// TestProposeEntity_ChangeOfALensIsRefused: an agent's change proposal cannot target a
// lens; an operator edits it directly.
func TestProposeEntity_ChangeOfALensIsRefused(t *testing.T) {
	f := newLensesFixture(t)
	f.refused(map[string]any{"change": "retire", "entry": f.chunk("stance")}, "is a lens")
	f.refused(map[string]any{"change": "edit", "entry": f.chunk("stance"), "meaning": "Plain."}, "is a lens")
}

// TestDescribeOntology_ListsLensesWithForce: describe_ontology lists each lens with its
// kind, anchors and force, and a scheme carries its @lens.
func TestDescribeOntology_ListsLensesWithForce(t *testing.T) {
	f := newLensesFixture(t)
	out := describeOntologyVia(t, f.d, f.ctx)
	if len(out.Lenses) != 3 {
		t.Fatalf("lenses = %d, want 3", len(out.Lenses))
	}
	if s := lensOf(t, out.Lenses, "stance"); !s.InForce || s.Kind != memrank.LensKindSubspace || len(s.Anchors) != 2 {
		t.Errorf("stance = %+v", s)
	}
	if l := lensOf(t, out.Lenses, "thin"); l.InForce || len(l.Issues) == 0 {
		t.Errorf("thin: in force %v, issues %v", l.InForce, l.Issues)
	}
	_, res := docExec(t, f.d, f.ctx, `{"op":"describe_ontology"}`)
	for _, key := range []string{`"lenses"`, `"anchors"`, `"excluding"`, `"lens":"stance"`} {
		if !strings.Contains(res.Text, key) {
			t.Errorf("the answer has no %s", key)
		}
	}
}

// TestKindSection_LensFilesUnderTheLensesSection: a rollback's add-back of a lens files
// it under the Lenses section, not the classes default.
func TestKindSection_LensFilesUnderTheLensesSection(t *testing.T) {
	if kindSection(planKindLens) != memrank.SectionLenses {
		t.Errorf("kindSection(lens) = %q, want %q", kindSection(planKindLens), memrank.SectionLenses)
	}
}
