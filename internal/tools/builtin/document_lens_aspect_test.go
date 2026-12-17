package builtin

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
)

// RFC HU P7 PR1 — an aspect lens is declared and read, but nothing writes its briefs
// yet: every consumer refuses it lens_unavailable, never comparing raw instead.

const aspectQuestion = "Which need of its reader does this document serve?"

// aspectLensMD is the lens fixture with the form scheme in the purpose lens, an aspect
// lens, beside the shape subspace lens and the plain raw lens.
const aspectLensMD = conceptOntologyMD + "\n### form\n@lens purpose\n\n#### memo\n\n#### letter\n\n" +
	lensStatsLenses + "\n### plain\n@kind raw\n\n### purpose\n@kind aspect\n@question " + aspectQuestion + "\n"

const noAspectBriefs = "no aspect briefs yet"

// TestAspectLens_IsInForceAndUsableAsASchemesLens: the reader keeps the aspect lens in
// force with its question, and the form scheme's @lens purpose is no issue.
func TestAspectLens_IsInForceAndUsableAsASchemesLens(t *testing.T) {
	d, k := newLensStatsCorpus(t, aspectLensMD, false)
	read, ok := d.tenantOntologyRead(k.f.operator)
	if !ok {
		t.Fatal("ontology read failed")
	}
	if l := lensOf(t, read.Lenses, "purpose"); !l.InForce || l.Kind != memrank.LensKindAspect || l.Question != aspectQuestion {
		t.Fatalf("purpose = %+v, want an aspect lens in force with its question", l)
	}
	if iss := schemeIssues(t, read, "form"); iss != "" {
		t.Errorf("form's issues = %q, want none", iss)
	}
}

// TestAspectLens_NodeStatsAndClusterAnswerLensUnavailable: a scheme in an aspect lens
// is left uncomputed with lens_unavailable, op=cluster in it is refused, and the full
// pass fits no basis for it.
func TestAspectLens_NodeStatsAndClusterAnswerLensUnavailable(t *testing.T) {
	d, k := newLensStatsCorpus(t, aspectLensMD, false)
	rep := nodeStatsRun(t, d, k.f.operator, computeAll)
	for _, id := range []string{k.memo, k.letter} {
		n := rep.node(t, nodeKindConcept, id)
		if n.Computed || !strings.HasPrefix(n.Reason, lensUnavailablePrefix+"purpose") || !strings.Contains(n.Reason, noAspectBriefs) {
			t.Errorf("%s = %+v, want not computed, reason %spurpose (%s)", n.Name, n, lensUnavailablePrefix, noAspectBriefs)
		}
	}
	if rep.Lenses != nil {
		for _, s := range rep.Lenses.Lenses {
			if s.Lens == "purpose" {
				t.Errorf("the lens stage reported purpose %+v; an aspect lens has no basis to fit", s)
			}
		}
	}
	if got := lensVersions(t, d, k.f.operator, "purpose"); len(got) != 0 {
		t.Errorf("purpose has stored basis versions %v, want none", got)
	}
	_, res := docExec(t, d, k.f.operator, "{"+clusterForm+`,"lens":"purpose"}`)
	if !res.IsError || !strings.Contains(res.Text, "lens_unavailable: purpose") || !strings.Contains(res.Text, noAspectBriefs) {
		t.Fatalf("cluster in an aspect lens = %s, want lens_unavailable (%s)", res.Text, noAspectBriefs)
	}
	if got := drafts(t, d, k.f.operator); len(got) != 0 {
		t.Errorf("a refused call wrote drafts %v", got)
	}
	// Not vacuous: the raw lens clusters the same corpus.
	if out := clusterCall(t, d, k.f.operator, `"lens":"plain","dry_run":true`); out.Lens != "plain" {
		t.Errorf("cluster in plain = %+v", out)
	}
}

// TestAspectLens_LensMapPassSkipsItQuietly: the sweeper's pass keeps no map of an
// aspect lens and does not fail on it; a map asked for in it is refused.
func TestAspectLens_LensMapPassSkipsItQuietly(t *testing.T) {
	d, k := newLensStatsCorpus(t, aspectLensMD, false)
	d.Cfg = projectionOn(nil)
	rep := runLensMaps(t, d, k.f.operator)
	for _, l := range rep.Lenses {
		if l.Lens == "purpose" {
			t.Errorf("the lens map pass reported purpose %+v; it keeps no map of an aspect lens", l)
		}
	}
	if s := rep.lens(t, "plain"); s.Status == "skipped" {
		t.Errorf("plain = %+v, want mapped", s)
	}
	_, res := docExec(t, d, k.f.operator, `{"op":"graph_snapshot","scope":"tenant","include":["documents","chunks","projection"],"lens":"purpose"}`)
	if !res.IsError || !strings.Contains(res.Text, "lens_unavailable: purpose (") || strings.Contains(res.Text, `"xyz"`) {
		t.Errorf("map in an aspect lens = %s, want refused", res.Text)
	}
}

// TestLensDeclHash_QuestionChangeRefits: the question is part of what an aspect lens's
// vectors rest on, so a new question is a new declaration; a lens with no question
// hashes as it did before questions existed, so no stored basis refits.
func TestLensDeclHash_QuestionChangeRefits(t *testing.T) {
	a := memrank.OntologyLens{Name: "purpose", Kind: memrank.LensKindAspect, Question: aspectQuestion}
	b := a
	b.Question = "What does this document help its reader decide?"
	if lensDeclHash(a) == lensDeclHash(b) {
		t.Errorf("a changed question left the declaration hash unchanged")
	}
	s := memrank.OntologyLens{Name: "stance", Kind: memrank.LensKindSubspace, Anchors: []string{"x", "y"}, Excluding: "Topics"}
	h := sha256.New()
	fmt.Fprintf(h, "%s\nkind %s\nexcluding %s\n", lensBasisHashVersion, s.Kind, "topics")
	for _, an := range s.Anchors {
		fmt.Fprintf(h, "anchor %q\n", an)
	}
	if got, want := lensDeclHash(s), hex.EncodeToString(h.Sum(nil)); got != want {
		t.Errorf("a subspace lens's hash moved: %s, want %s", got, want)
	}
}
