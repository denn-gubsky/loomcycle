package builtin

import (
	"context"
	"math"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
)

// RFC HU P4 — the lens stage of a node statistics compute fits and stores each
// subspace lens's basis.

// lensBasisOntologyMD is the concept ontology with a Lenses section: stance, a
// subspace lens excluding the rank scheme (whose Law concept has law1 as member);
// plain, a raw lens; thin, out of force (one anchor); old, a lens the test retires.
// The anchor words are the 4-token fake embedder's, so "alpha" embeds as axis 0.
const lensBasisOntologyMD = conceptOntologyMD + "\n" +
	"## Lenses\n@section lenses\n\n" +
	"### stance\n@kind subspace\n@anchors alpha side\n@anchors gamma side\n@excluding rank\n\n" +
	"### plain\n@kind raw\n\n" +
	"### thin\n@kind subspace\n@anchors alpha only\n\n" +
	"### old\n@kind subspace\n@anchors alpha old\n@anchors beta old\n"

func newLensBasisCorpus(t *testing.T) (*Document, *statsCorpus) {
	t.Helper()
	d, base, _ := documentFixture(t)
	k := newStatsCorpusMD(t, d, base, lensBasisOntologyMD)
	// The corpus vectors are 4-dimensional; the anchors must embed alike, under the
	// model the vectors were stored as (fake/m1).
	d.Embedder = newFakeEmbedder("fake", "m1", "alpha", "beta", "gamma", "delta")
	return d, k
}

func (k *statsCorpus) lensChunk(t *testing.T, name string) string {
	t.Helper()
	read, ok := k.d.tenantOntologyRead(k.f.operator)
	if !ok {
		t.Fatal("ontology read failed")
	}
	for _, l := range read.Lenses {
		if l.Name == name {
			return l.ChunkID
		}
	}
	t.Fatalf("no lens %q", name)
	return ""
}

// lensVersions is lens's stored versions, ascending.
func lensVersions(t *testing.T, d *Document, ctx context.Context, lens string) []int {
	t.Helper()
	key, _, err := d.ontologyTenantKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res, err := d.query(ctx, key, `SELECT version FROM lens_basis WHERE lens = ? ORDER BY version`, lens)
	if err != nil {
		t.Fatal(err)
	}
	var out []int
	for _, r := range res.Rows {
		out = append(out, asInt(r[0]))
	}
	return out
}

func lensStatus(t *testing.T, rep NodeStatsReport, lens string) LensBasisStatus {
	t.Helper()
	if rep.Lenses == nil {
		t.Fatalf("no lens stage in the report")
	}
	for _, s := range rep.Lenses.Lenses {
		if s.Lens == lens {
			return s
		}
	}
	t.Fatalf("lens %q not in %+v", lens, rep.Lenses.Lenses)
	return LensBasisStatus{}
}

func TestLensBasis_SubspaceLensInForceGetsABasis(t *testing.T) {
	d, k := newLensBasisCorpus(t)
	rep := nodeStatsRun(t, d, k.f.operator, computeAll)
	if s := lensStatus(t, rep, "stance"); s.Status != "fitted" || s.Version != 1 || s.K != 2 || s.CorpusN != 8 {
		t.Errorf("stance = %+v, want fitted v1 with 2 directions over 8 documents", s)
	}
	b, v, ok, err := d.LensBasis(k.f.operator, "stance")
	if err != nil || !ok || v != 1 || b.Dimension() != 4 || len(b.Dirs) != 2 {
		t.Fatalf("LensBasis = dim %d k %d v%d ok %v err %v", b.Dimension(), len(b.Dirs), v, ok, err)
	}
	for _, name := range []string{"plain", "thin"} {
		if got := lensVersions(t, d, k.f.operator, name); len(got) != 0 {
			t.Errorf("%s has stored versions %v; a raw or out-of-force lens gets none", name, got)
		}
	}
}

func TestLensBasis_UnchangedLensIsNotRefitted(t *testing.T) {
	d, k := newLensBasisCorpus(t)
	nodeStatsRun(t, d, k.f.operator, computeAll)
	rep := nodeStatsRun(t, d, k.f.operator, computeAll)
	if s := lensStatus(t, rep, "stance"); s.Status != "fresh" || s.Version != 1 {
		t.Errorf("second compute: stance = %+v, want fresh v1", s)
	}
	if got := lensVersions(t, d, k.f.operator, "stance"); len(got) != 1 {
		t.Errorf("versions = %v, want only v1", got)
	}
}

// TestLensBasis_ChangedAnchorsRefitAndPruneOldVersions: each changed declaration
// writes the next version; the one before it is kept, anything older pruned.
func TestLensBasis_ChangedAnchorsRefitAndPruneOldVersions(t *testing.T) {
	d, k := newLensBasisCorpus(t)
	nodeStatsRun(t, d, k.f.operator, computeAll)
	id := k.lensChunk(t, "stance")
	for i, body := range []string{
		"@kind subspace\n@anchors alpha side\n@anchors beta side\n@excluding rank\n",
		"@kind subspace\n@anchors gamma side\n@anchors delta side\n@excluding rank\n",
	} {
		g := k.f.c.exec(map[string]any{"op": "get_chunk", "scope": "tenant", "id": id})
		k.f.c.exec(map[string]any{"op": "update_chunk", "scope": "tenant", "id": id, "body": body, "revision": g["revision"]})
		rep := nodeStatsRun(t, d, k.f.operator, computeAll)
		if s := lensStatus(t, rep, "stance"); s.Status != "fitted" || s.Version != i+2 || !strings.Contains(s.Reason, "declaration") {
			t.Errorf("after edit %d: stance = %+v, want fitted v%d for the declaration", i+1, s, i+2)
		}
	}
	if got := lensVersions(t, d, k.f.operator, "stance"); len(got) != 2 || got[0] != 2 || got[1] != 3 {
		t.Errorf("versions = %v, want [2 3] (current and previous; v1 pruned)", got)
	}
}

func TestLensBasis_RetiredLensGetsNone(t *testing.T) {
	d, k := newLensBasisCorpus(t)
	id := k.lensChunk(t, "old")
	g := k.f.c.exec(map[string]any{"op": "get_chunk", "scope": "tenant", "id": id})
	k.f.c.exec(map[string]any{"op": "update_chunk", "scope": "tenant", "id": id, "status": memrank.OntologyStatusRetired, "revision": g["revision"]})
	read, _ := d.tenantOntologyRead(k.f.operator)
	for _, l := range read.Lenses {
		if l.Name == "old" && l.EntryStatus != memrank.OntologyStatusRetired {
			t.Fatalf("precondition: old is %q, not retired", l.EntryStatus)
		}
	}
	nodeStatsRun(t, d, k.f.operator, computeAll)
	if got := lensVersions(t, d, k.f.operator, "old"); len(got) != 0 {
		t.Errorf("retired lens has versions %v, want none", got)
	}
	// Not vacuous: the same lens, live, does get one.
	d2, k2 := newLensBasisCorpus(t)
	nodeStatsRun(t, d2, k2.f.operator, computeAll)
	if got := lensVersions(t, d2, k2.f.operator, "old"); len(got) != 1 {
		t.Errorf("live old has versions %v, want [1]", got)
	}
}

// TestLensBasis_ExcludedSchemeCentroidMapsToZero: rank's only concept, Law, has
// law1 as its member, so its centred centroid is law1 − μ; a vector along it maps
// to ≈ 0 through stance.
func TestLensBasis_ExcludedSchemeCentroidMapsToZero(t *testing.T) {
	d, k := newLensBasisCorpus(t)
	nodeStatsRun(t, d, k.f.operator, computeAll)
	b, _, ok, err := d.LensBasis(k.f.operator, "stance")
	if err != nil || !ok {
		t.Fatalf("LensBasis: ok %v err %v", ok, err)
	}
	law := k.vecs[k.law1]
	along := make([]float32, 4)
	for j := range along {
		along[j] = b.Mean[j] + 3*(law[j]-b.Mean[j])
	}
	out, err := b.Apply(along)
	if err != nil {
		t.Fatal(err)
	}
	var n float64
	for _, x := range out {
		n += float64(x) * float64(x)
	}
	if math.Sqrt(n) > 1e-4 {
		t.Errorf("a vector along the excluded centroid maps to norm %g, want ≈ 0", math.Sqrt(n))
	}
	// Not vacuous: a vector along an anchor (axis 0) does not.
	axis := append([]float32(nil), b.Mean...)
	axis[0] += 1
	if out, _ := b.Apply(axis); math.Abs(float64(out[0]))+math.Abs(float64(out[2])) < 0.1 {
		t.Errorf("a vector along an anchor maps to %v, want clearly non-zero", out)
	}
}

func TestLensBasis_NoEmbedderSkipsWithoutError(t *testing.T) {
	d, k := newLensBasisCorpus(t)
	d.Embedder = nil
	rep := nodeStatsRun(t, d, k.f.operator, computeAll)
	if s := lensStatus(t, rep, "stance"); s.Status != "skipped" || s.Reason == "" {
		t.Errorf("stance = %+v, want skipped with a reason", s)
	}
	if got := lensVersions(t, d, k.f.operator, "stance"); len(got) != 0 {
		t.Errorf("versions = %v, want none", got)
	}
	if _, _, ok, err := d.LensBasis(k.f.operator, "stance"); ok || err != nil {
		t.Errorf("LensBasis without an embedder: ok %v err %v, want none", ok, err)
	}
}

// TestLensBasis_EmbedderFailureSkipsTheLensNotThePass: an embedder error skips the
// lens with its reason; the node statistics are still computed.
func TestLensBasis_EmbedderFailureSkipsTheLensNotThePass(t *testing.T) {
	d, k := newLensBasisCorpus(t)
	fe := newFakeEmbedder("fake", "m1", "alpha", "beta", "gamma", "delta")
	fe.failNext = true
	d.Embedder = fe
	rep := nodeStatsRun(t, d, k.f.operator, computeAll)
	if s := lensStatus(t, rep, "stance"); s.Status != "skipped" || !strings.Contains(s.Reason, "embedding the anchors") {
		t.Errorf("stance = %+v, want skipped for the embedder", s)
	}
	if rep.Computed == 0 {
		t.Errorf("node statistics computed %d, want the pass to go on", rep.Computed)
	}
}

func TestLensBasisRefit_CorpusDriftNeedsBothFloors(t *testing.T) {
	cur := &storedLensBasis{decl: "d", exclude: "e", corpusN: 1000}
	for _, c := range []struct {
		n    int
		want bool
	}{{1000, false}, {1060, false}, {1100, true}, {900, true}} {
		if got := lensRefitReason(cur, "d", "e", c.n) != ""; got != c.want {
			t.Errorf("corpus 1000 → %d: refit %v, want %v", c.n, got, c.want)
		}
	}
	small := &storedLensBasis{decl: "d", exclude: "e", corpusN: 8}
	if lensRefitReason(small, "d", "e", 20) != "" {
		t.Errorf("8 → 20 documents refits; under lensRefitMinChange it must not")
	}
	if lensRefitReason(cur, "d", "other", 1000) == "" {
		t.Errorf("a changed exclusion does not refit")
	}
}

// TestLensBasis_UndeclaredLensIsPruned: a lens deleted from the ontology loses its
// stored bases at the next full compute; a lens still declared (in force, or retired)
// keeps them.
func TestLensBasis_UndeclaredLensIsPruned(t *testing.T) {
	d, k := newLensBasisCorpus(t)
	nodeStatsRun(t, d, k.f.operator, computeAll)
	for _, name := range []string{"stance", "old"} {
		if got := lensVersions(t, d, k.f.operator, name); len(got) != 1 {
			t.Fatalf("precondition: %s versions = %v, want [1]", name, got)
		}
	}
	k.f.c.exec(map[string]any{"op": "delete_chunk", "scope": "tenant", "id": k.lensChunk(t, "old")})
	read, _ := d.tenantOntologyRead(k.f.operator)
	if lensDeclared(read, "old") {
		t.Fatal("precondition: old is still declared after its chunk was deleted")
	}
	rep := nodeStatsRun(t, d, k.f.operator, computeAll)
	if got := lensVersions(t, d, k.f.operator, "old"); len(got) != 0 {
		t.Errorf("undeclared old keeps versions %v, want none", got)
	}
	if got := lensVersions(t, d, k.f.operator, "stance"); len(got) != 1 {
		t.Errorf("declared stance versions = %v, want [1] kept", got)
	}
	if rep.Lenses == nil || len(rep.Lenses.Pruned) != 1 || rep.Lenses.Pruned[0] != "old" {
		t.Errorf("report pruned = %+v, want [old]", rep.Lenses)
	}
}
