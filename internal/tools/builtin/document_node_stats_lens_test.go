package builtin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// RFC HU P4 — node statistics in the scheme's lens.
//
// The form scheme's documents differ by SUBJECT along axes 0 and 2 (large) and by
// FORM along axes 1 and 3 (small): a memo leans on axis 1, a letter on axis 3. Raw,
// subject dominates and memo and letter have nearly the same centroid; the shape
// lens (anchors on axes 1 and 3, the fake embedder's beta and delta) compares only
// form, and separates them.

const lensStatsSchemes = "\n### form\n@lens shape\n\n#### memo\n\n#### letter\n\n"

const lensStatsLenses = "## Lenses\n@section lenses\n\n" +
	"### shape\n@kind subspace\n@anchors beta form\n@anchors delta form\n"

// lensStatsOntologyMD has the form scheme in the shape lens; lensStatsRawMD the same
// scheme with no @lens.
const (
	lensStatsOntologyMD = conceptOntologyMD + lensStatsSchemes + lensStatsLenses
	lensStatsRawMD      = conceptOntologyMD + "\n### form\n\n#### memo\n\n#### letter\n\n" + lensStatsLenses
)

type lensStatsCorpus struct {
	*statsCorpus
	memo, letter string // concept ids
	memos        []string
	letters      []string
}

// newLensStatsCorpus is the stats corpus plus four memos and four letters; with
// stray, a fifth document placed under memo whose FORM is a letter's.
func newLensStatsCorpus(t *testing.T, md string, stray bool) (*Document, *lensStatsCorpus) {
	t.Helper()
	d, base, _ := documentFixture(t)
	return d, newLensStatsCorpusOn(t, d, base, md, stray)
}

// newLensStatsCorpusOn is newLensStatsCorpus over the Document d (either SQL Memory
// tier).
func newLensStatsCorpusOn(t *testing.T, d *Document, base context.Context, md string, stray bool) *lensStatsCorpus {
	t.Helper()
	k := &lensStatsCorpus{statsCorpus: newStatsCorpusMD(t, d, base, md)}
	d.Embedder = newFakeEmbedder("fake", "m1", "alpha", "beta", "gamma", "delta")
	k.memo, k.letter = k.f.concepts["form/memo"], k.f.concepts["form/letter"]
	if k.memo == "" || k.letter == "" {
		t.Fatalf("concepts = %v", k.f.concepts)
	}
	subjects := [][2]float32{{1, 0}, {0, 1}, {1, 0.1}, {0.1, 1}}
	for i, s := range subjects {
		k.memos = append(k.memos, k.addDoc(t, fmt.Sprintf("/form/memo%d", i), "memo text",
			[]float32{s[0], 0.1, s[1], 0}, k.memo))
		k.letters = append(k.letters, k.addDoc(t, fmt.Sprintf("/form/letter%d", i), "letter text",
			[]float32{s[0], 0, s[1], 0.1}, k.letter))
	}
	if stray {
		k.memos = append(k.memos, k.addDoc(t, "/form/stray", "stray text", []float32{1, 0, 0.05, 0.1}, k.memo))
	}
	return k
}

func (k *lensStatsCorpus) addDoc(t *testing.T, path, brief string, vec []float32, concept string) string {
	t.Helper()
	out := k.f.c.exec(map[string]any{"op": "create_document", "scope": "tenant", "title": "Doc " + path, "path": path})
	doc := out["document_id"].(string)
	k.docs[doc] = out["root_chunk_id"].(string)
	k.f.link("link_chunks", k.f.chunk("tenant", doc), concept, "subject")
	k.annotate(t, doc, brief, vec)
	return doc
}

// siblingScore is the stored similarity of node id's centroid to its one sibling's.
func siblingScore(t *testing.T, rows map[string]storedNodeStats, id string) float64 {
	t.Helper()
	r, ok := rows[nodeStatsKey(nodeKindConcept, id)]
	if !ok || len(r.siblings) != 1 {
		t.Fatalf("node %s: row %v, siblings %+v; want one sibling", id, ok, r.siblings)
	}
	return r.siblings[0].Score
}

// TestNodeStatsLens_FormLensSeparatesConceptsThatDifferOnlyByForm: in the shape
// lens memo and letter are far apart; raw (no @lens) they are nearly one centroid.
func TestNodeStatsLens_FormLensSeparatesConceptsThatDifferOnlyByForm(t *testing.T) {
	d, k := newLensStatsCorpus(t, lensStatsOntologyMD, false)
	rep := nodeStatsRun(t, d, k.f.operator, computeAll)
	if s := lensStatus(t, rep, "shape"); s.Status != "fitted" || s.Version != 1 {
		t.Fatalf("shape = %+v, want fitted v1", s)
	}
	n := rep.node(t, nodeKindConcept, k.memo)
	if !n.Computed || n.Lens != "shape" || n.LensVersion != 1 {
		t.Errorf("memo = %+v, want computed in shape v1", n)
	}
	rows := storedRows(t, d, k.f.operator)
	lensed := siblingScore(t, rows, k.memo)
	if r := rows[nodeStatsKey(nodeKindConcept, k.memo)]; r.lens != "shape" || r.lensVersion != 1 {
		t.Errorf("stored memo lens = %q v%d, want shape v1", r.lens, r.lensVersion)
	}

	dr, kr := newLensStatsCorpus(t, lensStatsRawMD, false)
	nodeStatsRun(t, dr, kr.f.operator, computeAll)
	rawRows := storedRows(t, dr, kr.f.operator)
	raw := siblingScore(t, rawRows, kr.memo)
	if r := rawRows[nodeStatsKey(nodeKindConcept, kr.memo)]; r.lens != "" || r.lensVersion != 0 {
		t.Errorf("raw memo stored lens = %q v%d, want none", r.lens, r.lensVersion)
	}
	if raw < 0.95 {
		t.Errorf("raw memo~letter similarity = %.3f; the fixture means them nearly alike", raw)
	}
	if lensed > 0 {
		t.Errorf("memo~letter in the shape lens = %.3f (raw %.3f); want them apart (below 0)", lensed, raw)
	}
}

// legacyNodeHash is nodeHash as it was before lenses (node_stats/3), for a pin
// that a raw node's hash did not move.
func legacyNodeHash(p *nodeStatsPlan, n statNode) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\n%s\n%s\nmodel %s\n", nodeStatsHashVersion, n.Kind, n.def, p.model)
	for _, id := range n.members {
		fmt.Fprintf(h, "%s\n", p.memberLine(id))
	}
	for _, id := range n.members {
		if _, ok := p.vecs[id]; ok {
			fmt.Fprintf(h, "vector %s\n", id)
		}
	}
	return unrestrictedFamily + hex.EncodeToString(h.Sum(nil))
}

// TestNodeStatsLens_RawNodesKeepTheirHashesAndRows: every class and every concept
// of a scheme with no lens is stored with the pre-lens hash and no lens; only the
// lensed scheme's concepts hash a lens line. Adding @lens to one scheme leaves the
// other nodes fresh, their rows untouched.
func TestNodeStatsLens_RawNodesKeepTheirHashesAndRows(t *testing.T) {
	d, k := newLensStatsCorpus(t, lensStatsRawMD, false)
	nodeStatsRun(t, d, k.f.operator, computeAll)
	before := storedRows(t, d, k.f.operator)
	key, _, err := d.ontologyTenantKey(k.f.operator)
	if err != nil {
		t.Fatal(err)
	}
	read, _ := d.tenantOntologyRead(k.f.operator)
	p, err := d.buildNodeStatsPlan(k.f.operator, key, read, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range p.nodes {
		r := before[nodeStatsKey(n.Kind, n.ID)]
		if want := legacyNodeHash(p, n); r.inputs != want || r.lens != "" {
			t.Errorf("%s %s: inputs %s lens %q, want the pre-lens hash %s and no lens", n.Kind, n.Name, r.inputs, r.lens, want)
		}
	}

	// Now give form its lens: only form's concepts are recomputed.
	setSchemeBody(t, k.statsCorpus, "form", "@lens shape\n")
	rep := nodeStatsRun(t, d, k.f.operator, computeAll)
	after := storedRows(t, d, k.f.operator)
	for _, n := range rep.Nodes {
		inForm := n.NodeID == k.memo || n.NodeID == k.letter
		if n.Computed != inForm {
			t.Errorf("%s %s: computed %v, want %v (only the lensed scheme moves)", n.Kind, n.Name, n.Computed, inForm)
		}
		if !inForm && !rowsEqual(before[nodeStatsKey(n.Kind, n.NodeID)], after[nodeStatsKey(n.Kind, n.NodeID)]) {
			t.Errorf("%s %s: row changed though its scheme has no lens", n.Kind, n.Name)
		}
	}
	if n := rep.node(t, nodeKindConcept, k.memo); !strings.HasPrefix(n.Reason, lensChangedPrefix) {
		t.Errorf("memo reason = %q, want %s…", n.Reason, lensChangedPrefix)
	}
}

func rowsEqual(a, b storedNodeStats) bool {
	ja, _ := json.Marshal([]any{a.members, a.withVector, a.spread, a.embedModel, a.exemplars, a.siblings, a.terms, a.inputs, a.memberSHA, a.computedAt, a.lens, a.lensVersion})
	jb, _ := json.Marshal([]any{b.members, b.withVector, b.spread, b.embedModel, b.exemplars, b.siblings, b.terms, b.inputs, b.memberSHA, b.computedAt, b.lens, b.lensVersion})
	return string(ja) == string(jb)
}

// setSchemeBody replaces the body of scheme's entry.
func setSchemeBody(t *testing.T, k *statsCorpus, scheme, body string) {
	t.Helper()
	read, _ := k.d.tenantOntologyRead(k.f.operator)
	for _, s := range read.Schemes {
		if s.Name == scheme {
			// A directive edit of a scheme something rests on needs its plan's
			// fingerprint: the refusal names it.
			g := k.f.c.exec(map[string]any{"op": "get_chunk", "scope": "tenant", "id": s.ChunkID})
			in := map[string]any{"op": "update_chunk", "scope": "tenant", "id": s.ChunkID, "body": body, "revision": g["revision"]}
			raw, _ := json.Marshal(in)
			_, res := docExec(t, k.d, k.f.operator, string(raw))
			var refusal struct {
				Fingerprint string `json:"fingerprint"`
			}
			if res.IsError && json.Unmarshal([]byte(res.Text), &refusal) == nil && refusal.Fingerprint != "" {
				in["plan_fingerprint"] = refusal.Fingerprint
				k.f.c.exec(in)
			} else if res.IsError {
				t.Fatalf("update_chunk: %s", res.Text)
			}
			return
		}
	}
	t.Fatalf("no scheme %q", scheme)
}

// TestNodeStatsLens_NoBasisLeavesTheSchemeUncomputed: a pass narrowed to form
// before any full one finds no basis for shape: form's nodes are reported
// lens_unavailable and nothing is stored — no raw figures under the lens's name.
func TestNodeStatsLens_NoBasisLeavesTheSchemeUncomputed(t *testing.T) {
	d, k := newLensStatsCorpus(t, lensStatsOntologyMD, false)
	rep := nodeStatsRun(t, d, k.f.operator, `{"op":"node_stats","mode":"compute","scheme":"form"}`)
	for _, id := range []string{k.memo, k.letter} {
		n := rep.node(t, nodeKindConcept, id)
		if n.Computed || n.Status != "missing" || !strings.HasPrefix(n.Reason, lensUnavailablePrefix+"shape") {
			t.Errorf("%s = %+v, want missing, not computed, reason %sshape", n.Name, n, lensUnavailablePrefix)
		}
	}
	if rep.Computed != 0 {
		t.Errorf("computed %d, want 0", rep.Computed)
	}
	if rows := storedRows(t, d, k.f.operator); len(rows) != 0 {
		t.Errorf("stored %d rows, want none", len(rows))
	}
	var mis NodeMisfitsReport
	_, res := docExec(t, d, k.f.operator, `{"op":"node_stats","mode":"misfits","scheme":"form"}`)
	if err := json.Unmarshal([]byte(res.Text), &mis); err != nil {
		t.Fatalf("decode: %v\n%s", err, res.Text)
	}
	if len(mis.Issues) != 1 || !strings.Contains(mis.Issues[0], lensUnavailablePrefix+"shape") || mis.Count != 0 {
		t.Errorf("misfits = count %d issues %v, want form left out with a lens_unavailable issue", mis.Count, mis.Issues)
	}
	// Not vacuous: the full pass fits the basis and then computes them.
	rep = nodeStatsRun(t, d, k.f.operator, computeAll)
	if n := rep.node(t, nodeKindConcept, k.memo); !n.Computed || n.Lens != "shape" {
		t.Errorf("after a full pass memo = %+v, want computed in shape", n)
	}
}

// TestNodeStatsLens_NewBasisVersionStalesTheScheme: a new basis version of shape
// marks form's nodes stale (lens_changed) and leaves the rest fresh.
func TestNodeStatsLens_NewBasisVersionStalesTheScheme(t *testing.T) {
	d, k := newLensStatsCorpus(t, lensStatsOntologyMD, false)
	nodeStatsRun(t, d, k.f.operator, computeAll)
	key, _, err := d.ontologyTenantKey(k.f.operator)
	if err != nil {
		t.Fatal(err)
	}
	cur, err := d.loadLensBasis(k.f.operator, key, "shape", d.projectionModel())
	if err != nil || cur == nil {
		t.Fatalf("basis: %v %v", cur, err)
	}
	next := *cur
	next.version = cur.version + 1
	if ok, err := d.saveLensBasis(k.f.operator, key, "shape", d.projectionModel(), next); !ok || err != nil {
		t.Fatalf("save v2: %v %v", ok, err)
	}
	rep := nodeStatsRun(t, d, k.f.operator, `{"op":"node_stats"}`)
	for _, n := range rep.Nodes {
		inForm := n.NodeID == k.memo || n.NodeID == k.letter
		switch {
		case inForm && (n.Status != "stale" || !strings.HasPrefix(n.Reason, lensChangedPrefix) || !strings.Contains(n.Reason, "shape v2")):
			t.Errorf("%s = %+v, want stale for lens_changed to shape v2", n.Name, n)
		case !inForm && n.Status != "fresh":
			t.Errorf("%s %s = %s (%s), want fresh", n.Kind, n.Name, n.Status, n.Reason)
		}
	}
	rep = nodeStatsRun(t, d, k.f.operator, computeAll)
	if n := rep.node(t, nodeKindConcept, k.memo); !n.Computed || n.LensVersion != 2 {
		t.Errorf("recomputed memo = %+v, want computed in shape v2", n)
	}
	desc := describeStats(t, d, k.f.operator)
	if st, _ := conceptStats(desc, k.memo); st == nil || st.Lens != "shape" || st.LensVersion != 2 {
		t.Errorf("describe with_stats memo = %+v, want lens shape v2", st)
	}
}

// TestNodeStatsLens_MisfitsCompareInTheLens: the stray memo has a letter's form and
// a memo's subject; in the shape lens it is nearer letter by a wide margin.
func TestNodeStatsLens_MisfitsCompareInTheLens(t *testing.T) {
	d, k := newLensStatsCorpus(t, lensStatsOntologyMD, true)
	nodeStatsRun(t, d, k.f.operator, computeAll)
	var mis NodeMisfitsReport
	_, res := docExec(t, d, k.f.operator, `{"op":"node_stats","mode":"misfits","scheme":"form"}`)
	if err := json.Unmarshal([]byte(res.Text), &mis); err != nil {
		t.Fatalf("decode: %v\n%s", err, res.Text)
	}
	stray := k.memos[len(k.memos)-1]
	found := false
	for _, m := range mis.Misfits {
		if m.DocumentID == stray && m.NearestNodeID == k.letter {
			found = true
		}
	}
	if !found || len(mis.Issues) != 0 {
		t.Errorf("misfits = %+v issues %v, want the stray memo nearer letter", mis.Misfits, mis.Issues)
	}
}

// TestNodeStatsLens_ConceptCandidatesCompareInTheLens: the stray document's
// centroid candidates rank letter first in the lens, and both form concepts carry
// a centroid score (the stored centroid is in the current lens and version).
func TestNodeStatsLens_ConceptCandidatesCompareInTheLens(t *testing.T) {
	d, k := newLensStatsCorpus(t, lensStatsOntologyMD, true)
	nodeStatsRun(t, d, k.f.operator, computeAll)
	key, _, err := d.ontologyTenantKey(k.f.operator)
	if err != nil {
		t.Fatal(err)
	}
	read, _ := d.tenantOntologyRead(k.f.operator)
	stray := k.memos[len(k.memos)-1]
	cands, err := d.conceptCandidates(k.f.operator, key, read, k.docs[stray])
	if err != nil {
		t.Fatal(err)
	}
	score := map[string]float64{}
	for _, c := range cands {
		if c.Centroid != nil {
			score[c.ChunkID] = *c.Centroid
		}
	}
	m, okM := score[k.memo]
	l, okL := score[k.letter]
	if !okM || !okL || l <= m+0.5 {
		t.Errorf("centroid scores memo %.3f (%v) letter %.3f (%v); want letter far ahead in the lens", m, okM, l, okL)
	}
}

// TestNodeStatsLens_PlanCountsTheLensSchemesNodeStats: a lens's schemes' node
// statistics rest on it — retiring or deleting it stales them (never orphans).
func TestNodeStatsLens_PlanCountsTheLensSchemesNodeStats(t *testing.T) {
	d, k := newLensStatsCorpus(t, lensStatsOntologyMD, false)
	nodeStatsRun(t, d, k.f.operator, computeAll)
	lens := k.lensChunk(t, "shape")
	for _, op := range []string{connector.OntologyPlanRetire, connector.OntologyPlanDelete} {
		res, err := d.PlanOntology(k.f.operator, []connector.OntologyChange{{Op: op, Entry: lens}})
		if err != nil || len(res.Changes) != 1 {
			t.Fatalf("%s: %v %+v", op, err, res)
		}
		got := planCount(t, res.Changes[0], "node_stats")
		if got.N != 2 || got.Effect != connector.OntologyEffectStale || len(got.Sample) != 2 {
			t.Errorf("%s shape: node_stats = %+v, want memo and letter, stale", op, got)
		}
	}
}

// TestNodeStatsLens_PlanCountsTheLensSchemesShiftPoints: a lens's schemes' shift
// points are computed in it, so a change of the lens stales them as it does their
// node statistics; their count and share points read no vector and are not counted.
func TestNodeStatsLens_PlanCountsTheLensSchemesShiftPoints(t *testing.T) {
	d, k := newLensStatsCorpus(t, lensStatsOntologyMD, false)
	nodeStatsRun(t, d, k.f.operator, computeAll)
	key, _, err := d.ontologyTenantKey(k.f.operator)
	if err != nil {
		t.Fatal(err)
	}
	// Two shift points of memo and one of letter, as the series stage writes them
	// once a period and an earlier one each have enough members.
	for i, node := range []string{k.memo, k.memo, k.letter} {
		if err := d.exec(k.f.operator, key, `INSERT INTO measure_points (measure, node_id, subject_id, period_start, period,
			value_sum, members, groups, sources, basis, fallback_share, inputs_sha256, members_sha256, computed_at)
			VALUES (?, ?, '', ?, 'month', 0.5, 3, 0, 0, 0, 0, 'in', 'mem', ?)`, measureShift, node, int64(i+1), int64(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := d.planCount(k.f.operator, key, `SELECT count(*) FROM measure_points WHERE measure <> ? AND node_id IN (?, ?)`,
		measureShift, k.memo, k.letter); err != nil || n == 0 {
		t.Fatalf("precondition: %d count/share points of memo and letter (%v); the test needs some not to count", n, err)
	}
	lens := k.lensChunk(t, "shape")
	for _, op := range []string{connector.OntologyPlanRetire, connector.OntologyPlanDelete} {
		res, err := d.PlanOntology(k.f.operator, []connector.OntologyChange{{Op: op, Entry: lens}})
		if err != nil || len(res.Changes) != 1 {
			t.Fatalf("%s: %v %+v", op, err, res)
		}
		got := planCount(t, res.Changes[0], "measure_points")
		if got.N != 3 || got.Effect != connector.OntologyEffectStale || len(got.Sample) != 2 {
			t.Errorf("%s shape: measure_points = %+v, want 3 shift points of memo and letter, stale", op, got)
		}
	}
}
