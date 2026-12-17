package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
)

// RFC HU P6 PR5 — the lens's map of the documents, on the P4/P5 lens fixture
// (document_node_stats_lens_test.go, document_cluster_test.go): four memos and four
// letters under /form that differ by SUBJECT in raw space and by FORM in the shape
// lens, plus the raw lens plain.

// newLensMapCorpus is the cluster fixture with the 3D map on; fitted fits the shape
// lens's basis first.
func newLensMapCorpus(t *testing.T, fitted bool, mod func(*config.ProjectionConfig)) (*Document, *lensStatsCorpus) {
	t.Helper()
	d, k := newClusterCorpus(t, fitted)
	d.Cfg = projectionOn(mod)
	return d, k
}

// runLensMaps runs one sweeper pass over the tenant scope's lens maps.
func runLensMaps(t *testing.T, d *Document, ctx context.Context) LensMapReport {
	t.Helper()
	key, _, err := d.ontologyTenantKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rep, ran, err := d.LensMapsScopeKey(ctx, key)
	if err != nil || !ran {
		t.Fatalf("lens map pass: ran %v, %v", ran, err)
	}
	return rep
}

func (r LensMapReport) lens(t *testing.T, name string) LensMapStatus {
	t.Helper()
	for _, l := range r.Lenses {
		if l.Lens == name {
			return l
		}
	}
	t.Fatalf("lens %q not in %+v", name, r.Lenses)
	return LensMapStatus{}
}

// lensSnap is a graph_snapshot answer with its projection block decoded.
type lensSnap struct {
	text    string
	block   map[string]any
	ids     []string       // chunk ids, page order
	rootOf  map[string]int // document id → its root chunk's index
	xyz     []float64
	missing map[int]bool
}

func snapLens(t *testing.T, d *Document, ctx context.Context, extra string) lensSnap {
	t.Helper()
	_, res := docExec(t, d, ctx, `{"op":"graph_snapshot","scope":"tenant","include":["documents","chunks","projection"]`+extra+`}`)
	if res.IsError {
		t.Fatalf("graph_snapshot%s: %s", extra, res.Text)
	}
	var out struct {
		Documents struct {
			IDs   []string `json:"ids"`
			Roots []string `json:"root_chunk_ids"`
		} `json:"documents"`
		Chunks struct {
			IDs []string `json:"ids"`
		} `json:"chunks"`
		Projection map[string]any `json:"projection"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatal(err)
	}
	s := lensSnap{text: res.Text, block: out.Projection, ids: out.Chunks.IDs, rootOf: map[string]int{}, missing: map[int]bool{}}
	at := map[string]int{}
	for i, id := range s.ids {
		at[id] = i
	}
	for i, doc := range out.Documents.IDs {
		s.rootOf[doc] = at[out.Documents.Roots[i]]
	}
	for _, v := range out.Projection["xyz"].([]any) {
		s.xyz = append(s.xyz, v.(float64))
	}
	for _, v := range out.Projection["missing"].([]any) {
		s.missing[int(v.(float64))] = true
	}
	return s
}

// place is document doc's triple on the map; ok false when it is missing.
func (s lensSnap) place(t *testing.T, doc string) ([3]float64, bool) {
	t.Helper()
	i, ok := s.rootOf[doc]
	if !ok {
		t.Fatalf("document %s is not on the page", doc)
	}
	if s.missing[i] {
		return [3]float64{}, false
	}
	return [3]float64{s.xyz[3*i], s.xyz[3*i+1], s.xyz[3*i+2]}, true
}

// separation is the mean distance between a memo and a letter over the mean
// distance between two documents of one form.
func (k *lensStatsCorpus) separation(t *testing.T, s lensSnap) (between, within float64) {
	t.Helper()
	pts := func(docs []string) [][3]float64 {
		var out [][3]float64
		for _, doc := range docs {
			p, ok := s.place(t, doc)
			if !ok {
				t.Fatalf("document %s has no place on the %v map", doc, s.block["lens"])
			}
			out = append(out, p)
		}
		return out
	}
	memos, letters := pts(k.memos), pts(k.letters)
	dist := func(a, b [3]float64) float64 {
		return math.Sqrt((a[0]-b[0])*(a[0]-b[0]) + (a[1]-b[1])*(a[1]-b[1]) + (a[2]-b[2])*(a[2]-b[2]))
	}
	var nb, nw int
	for _, m := range memos {
		for _, l := range letters {
			between += dist(m, l)
			nb++
		}
	}
	for _, g := range [][][3]float64{memos, letters} {
		for i := range g {
			for j := i + 1; j < len(g); j++ {
				within += dist(g[i], g[j])
				nw++
			}
		}
	}
	return between / float64(nb), within / float64(nw)
}

// TestLensMap_FormLensSeparatesTheFormsTheRawMapMixes: on the raw lens's map memos
// and letters are mixed (a letter sits as near a memo of its subject as the memos
// sit to each other); on the shape lens's map the two forms are apart and each form
// is together.
func TestLensMap_FormLensSeparatesTheFormsTheRawMapMixes(t *testing.T) {
	d, k := newLensMapCorpus(t, true, nil)
	rep := runLensMaps(t, d, k.f.operator)
	for _, name := range []string{"shape", "plain"} {
		if s := rep.lens(t, name); s.Status != "fitted" || s.Version != 1 || s.Placed == 0 {
			t.Fatalf("%s = %+v, want fitted v1 with documents placed", name, s)
		}
	}
	rawB, rawW := k.separation(t, snapLens(t, d, k.f.operator, `,"lens":"plain"`))
	lensB, lensW := k.separation(t, snapLens(t, d, k.f.operator, `,"lens":"shape"`))
	t.Logf("raw: between %.4f within %.4f; shape: between %.4f within %.4f", rawB, rawW, lensB, lensW)
	if rawB > 1.5*rawW {
		t.Errorf("raw map: between %.4f within %.4f; the fixture means the forms mixed", rawB, rawW)
	}
	if lensB <= 3*lensW || lensB == 0 {
		t.Errorf("shape map: between %.4f within %.4f; want the forms apart", lensB, lensW)
	}
}

// TestLensMap_RootChunksGetTriplesAndTheRestAreMissing: each corpus document's
// triple sits at its root chunk's index; every other chunk, and the root of a
// document outside the corpus (the ontology), is missing at 0,0,0. The block names
// the lens and the versions.
func TestLensMap_RootChunksGetTriplesAndTheRestAreMissing(t *testing.T) {
	d, k := newLensMapCorpus(t, true, nil)
	runLensMaps(t, d, k.f.operator)
	s := snapLens(t, d, k.f.operator, `,"lens":"shape"`)
	if s.block["lens"] != "shape" || s.block["lens_version"] != float64(1) || s.block["basis_version"] != float64(1) ||
		s.block["method"] != "pca" || s.block["model"] != "fake/m1" {
		t.Fatalf("block = %v, want shape v1 map v1 pca fake/m1", s.block)
	}
	if len(s.xyz) != 3*len(s.ids) {
		t.Fatalf("xyz has %d values for %d chunks", len(s.xyz), len(s.ids))
	}
	roots := map[int]bool{}
	for doc := range k.docs {
		if _, ok := s.place(t, doc); !ok {
			t.Errorf("corpus document %s is missing", doc)
		}
		roots[s.rootOf[doc]] = true
	}
	nonRoot := 0
	for i := range s.ids {
		if roots[i] {
			continue
		}
		if !s.missing[i] || s.xyz[3*i] != 0 || s.xyz[3*i+1] != 0 || s.xyz[3*i+2] != 0 {
			t.Errorf("chunk %d (%s) is no corpus root but is placed at %v", i, s.ids[i], s.xyz[3*i:3*i+3])
		}
		nonRoot++
	}
	if nonRoot == 0 {
		t.Fatal("precondition: the page has no chunk other than the corpus roots")
	}
	read, _ := d.tenantOntologyRead(k.f.operator)
	if i, ok := s.rootOf[read.DocumentID]; ok && !s.missing[i] {
		t.Errorf("the ontology document's root is placed")
	}
}

// TestLensMap_WithoutLensTheProjectionIsUnchanged: the chunk map's answer is the
// same bytes before and after the lens maps are fitted, and names no lens.
func TestLensMap_WithoutLensTheProjectionIsUnchanged(t *testing.T) {
	d, k := newLensMapCorpus(t, true, nil)
	before := snapLens(t, d, k.f.operator, "")
	runLensMaps(t, d, k.f.operator)
	after := snapLens(t, d, k.f.operator, "")
	if before.text != after.text {
		t.Errorf("the answer without lens changed after the lens maps were fitted:\nbefore %s\nafter  %s", before.text, after.text)
	}
	for _, key := range []string{"lens", "lens_version", "note"} {
		if _, ok := after.block[key]; ok {
			t.Errorf("the chunk map's block carries %s: %v", key, after.block)
		}
	}
}

// TestLensMap_UnusableLensFailsClosed: an undeclared lens, a subspace lens with no
// basis, lens outside the tenant scope and lens without the projection section are
// each refused; none answers the raw map.
func TestLensMap_UnusableLensFailsClosed(t *testing.T) {
	d, k := newLensMapCorpus(t, false, nil)
	runLensMaps(t, d, k.f.operator)
	for lens, want := range map[string]string{"nosuch": "lens_unavailable: nosuch (", "shape": "lens_unavailable: shape ("} {
		_, res := docExec(t, d, k.f.operator, `{"op":"graph_snapshot","scope":"tenant","include":["documents","chunks","projection"],"lens":"`+lens+`"}`)
		if !res.IsError || !strings.Contains(res.Text, want) || strings.Contains(res.Text, `"xyz"`) {
			t.Errorf("lens %s = %s, want refused %q", lens, res.Text, want)
		}
	}
	_, res := docExec(t, d, k.f.operator, `{"op":"graph_snapshot","scope":"user","include":["documents","chunks","projection"],"lens":"plain"}`)
	if !res.IsError || !strings.Contains(res.Text, "tenant scope only") {
		t.Errorf("a user-scope lens = %s, want refused", res.Text)
	}
	_, res = docExec(t, d, k.f.operator, `{"op":"graph_snapshot","scope":"tenant","lens":"plain"}`)
	if !res.IsError || !strings.Contains(res.Text, "needs projection in include") {
		t.Errorf("lens without projection = %s, want refused", res.Text)
	}
}

// TestLensMap_HiddenDocumentGetsNoCoordinates: a reader denied a document does not
// see it at all; a document some member may not read is no member of the corpus, so
// even an operator sees its root missing — at once, before the next pass removes its
// row.
func TestLensMap_HiddenDocumentGetsNoCoordinates(t *testing.T) {
	d, k := newLensMapCorpus(t, true, nil)
	runLensMaps(t, d, k.f.operator)
	hidden := k.memos[0]

	s := snapLens(t, d, denying(t, k.f.reader, "/form/memo0"), `,"lens":"shape"`)
	if _, ok := s.rootOf[hidden]; ok || strings.Contains(s.text, hidden) {
		t.Errorf("a reader denied %s sees it on the page", hidden)
	}

	restrictForSome(t, d, "/form/memo0")
	s = snapLens(t, d, k.f.operator, `,"lens":"shape"`)
	if _, ok := s.place(t, hidden); ok {
		t.Errorf("a document some member may not read is placed")
	}
	if _, ok := s.place(t, k.memos[1]); !ok {
		t.Errorf("an unrestricted memo lost its place")
	}
	if st := runLensMaps(t, d, k.f.operator).lens(t, "shape"); st.Removed != 1 {
		t.Errorf("shape after the restriction = %+v, want its row removed", st)
	}
}

// TestLensMap_RefitsWhenTheLensBasisVersionChanges: a new version of the lens's
// basis refits its map, which the block then reports; a pass with nothing new keeps
// the map.
func TestLensMap_RefitsWhenTheLensBasisVersionChanges(t *testing.T) {
	d, k := newLensMapCorpus(t, true, nil)
	runLensMaps(t, d, k.f.operator)
	if st := runLensMaps(t, d, k.f.operator).lens(t, "shape"); st.Status != "placed" || st.Version != 1 || st.Placed != 0 {
		t.Fatalf("a second pass = %+v, want the map kept with nothing placed", st)
	}
	key, _, err := d.ontologyTenantKey(k.f.operator)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.exec(k.f.operator, key, `INSERT INTO lens_basis (lens, model, version, decl_sha256, exclude_sha256, dimension, k,
		mean, dirs, scale, corpus_n, created_at) SELECT lens, model, 2, decl_sha256, exclude_sha256, dimension, k, mean, dirs, scale,
		corpus_n, created_at FROM lens_basis WHERE lens = 'shape' AND version = 1`); err != nil {
		t.Fatal(err)
	}
	st := runLensMaps(t, d, k.f.operator).lens(t, "shape")
	if st.Status != "fitted" || st.Version != 2 || st.LensVersion != 2 || !strings.Contains(st.Reason, "v1 to v2") {
		t.Fatalf("after the lens refit = %+v, want the map refitted as v2 in lens v2", st)
	}
	s := snapLens(t, d, k.f.operator, `,"lens":"shape"`)
	if s.block["basis_version"] != float64(2) || s.block["lens_version"] != float64(2) {
		t.Errorf("block = %v, want map v2 in lens v2", s.block)
	}
	if _, ok := s.place(t, k.letters[0]); !ok {
		t.Errorf("a letter is missing from the refitted map")
	}
}

// TestLensMap_NeverFittedLensAnswersAnEmptyMapWithANote: before any pass a usable
// lens answers no place, every chunk missing, and a note; not an error.
func TestLensMap_NeverFittedLensAnswersAnEmptyMapWithANote(t *testing.T) {
	d, k := newLensMapCorpus(t, true, nil)
	s := snapLens(t, d, k.f.operator, `,"lens":"shape"`)
	if len(s.xyz) != 0 || len(s.missing) != len(s.ids) || s.block["basis_version"] != float64(0) {
		t.Errorf("block = %v, want an empty map with every chunk missing", s.block)
	}
	if note, _ := s.block["note"].(string); note == "" || s.block["lens"] != "shape" || s.block["lens_version"] != float64(1) {
		t.Errorf("block = %v, want the lens, its version and a note", s.block)
	}
}

// TestLensMap_WithoutVectorsAnswersAnEmptyMapWithANote: a store that keeps no
// vectors (SQLite, no embedder) answers the empty map and says why, for a declared
// raw lens and the built-in one; an undeclared lens is still refused.
func TestLensMap_WithoutVectorsAnswersAnEmptyMapWithANote(t *testing.T) {
	d, base, _ := documentFixture(t)
	op := installTenantOntology(t, d, base, clusterLensesMD, memrank.OntologyConfirmedStatus)
	d.Cfg = projectionOn(nil)
	if _, res := docExec(t, d, op, `{"op":"create_document","scope":"tenant","title":"One","path":"/one"}`); res.IsError {
		t.Fatal(res.Text)
	}
	for _, lens := range []string{"plain", "raw"} {
		s := snapLens(t, d, op, `,"lens":"`+lens+`"`)
		if note, _ := s.block["note"].(string); note == "" || len(s.xyz) != 0 || len(s.missing) != len(s.ids) || len(s.ids) == 0 {
			t.Errorf("lens %s without vectors = %v, want an empty map with a note", lens, s.block)
		}
	}
	_, res := docExec(t, d, op, `{"op":"graph_snapshot","scope":"tenant","include":["documents","chunks","projection"],"lens":"nosuch"}`)
	if !res.IsError || !strings.Contains(res.Text, "lens_unavailable: nosuch") {
		t.Errorf("an undeclared lens without vectors = %s, want refused", res.Text)
	}
}

// TestLensMap_UMAPPlacesEveryDocumentAndANewOneAmongThem: with method umap the map
// places every corpus document; a document added after the fit is placed among them
// by the next pass, which keeps the map.
func TestLensMap_UMAPPlacesEveryDocumentAndANewOneAmongThem(t *testing.T) {
	d, k := newLensMapCorpus(t, true, func(c *config.ProjectionConfig) { c.Method = config.ProjectionMethodUMAP })
	if st := runLensMaps(t, d, k.f.operator).lens(t, "shape"); st.Status != "fitted" {
		t.Fatalf("shape = %+v, want fitted", st)
	}
	extra := k.addDoc(t, "/form/memo9", "memo text", []float32{0.5, 0.1, 0.5, 0}, k.memo)
	st := runLensMaps(t, d, k.f.operator).lens(t, "shape")
	if st.Status != "placed" || st.Version != 1 || st.Placed != 1 {
		t.Fatalf("after a new document = %+v, want it placed on map v1", st)
	}
	s := snapLens(t, d, k.f.operator, `,"lens":"shape"`)
	if s.block["method"] != "umap" {
		t.Errorf("method = %v, want umap", s.block["method"])
	}
	for doc := range k.docs {
		if _, ok := s.place(t, doc); !ok {
			t.Errorf("document %s (new: %v) is missing", doc, doc == extra)
		}
	}
}

// TestLensMap_RoundTripsOnBothTiers: on both SQL Memory tiers a map is fitted (its
// basis BLOB or BYTEA), saved and served.
func TestLensMap_RoundTripsOnBothTiers(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		k := newLensStatsCorpusOn(t, d, ctx, clusterLensesMD, false)
		nodeStatsRun(t, d, k.f.operator, computeAll)
		d.Cfg = projectionOn(nil)
		if st := runLensMaps(t, d, k.f.operator).lens(t, "shape"); st.Status != "fitted" {
			t.Fatalf("shape = %+v, want fitted", st)
		}
		if st := runLensMaps(t, d, k.f.operator).lens(t, "shape"); st.Status != "placed" || st.Placed != 0 {
			t.Fatalf("a second pass = %+v, want the stored map read back and kept", st)
		}
		s := snapLens(t, d, k.f.operator, `,"lens":"shape"`)
		for _, doc := range append(append([]string{}, k.memos...), k.letters...) {
			if _, ok := s.place(t, doc); !ok {
				t.Errorf("%s: document %s is missing", fmt.Sprint(s.block["model"]), doc)
			}
		}
	})
}

// TestLensMap_RefitOnDemandFitsTheNextVersion: the operator's refit fits a new map
// version even when the sweeper would keep the current one, and places the corpus
// on it; the next sweeper pass keeps that map.
func TestLensMap_RefitOnDemandFitsTheNextVersion(t *testing.T) {
	d, k := newLensMapCorpus(t, true, nil)
	runLensMaps(t, d, k.f.operator)
	rep := runLensMaps(t, d, k.f.operator)
	if st := rep.lens(t, "shape"); st.Status != "placed" || st.Version != 1 || rep.Corpus < 8 {
		t.Fatalf("precondition: a second pass = %+v over %d documents, want the map kept", st, rep.Corpus)
	}
	res, err := d.RefitLensMap(k.f.operator, "shape")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "fitted" || res.Version != 2 || res.LensVersion != 1 || res.Documents != rep.Corpus || res.Placed != rep.Corpus || res.Model != "fake/m1" {
		t.Errorf("refit = %+v, want map v2 in lens v1 with the %d documents placed", res, rep.Corpus)
	}
	if st := runLensMaps(t, d, k.f.operator).lens(t, "shape"); st.Status != "placed" || st.Version != 2 || st.Placed != 0 {
		t.Errorf("the pass after the refit = %+v, want map v2 kept with nothing to place", st)
	}
	s := snapLens(t, d, k.f.operator, `,"lens":"shape"`)
	if s.block["basis_version"] != float64(2) {
		t.Errorf("block = %v, want map v2", s.block)
	}
	// The built-in raw lens refits too, with no map before it.
	if res, err := d.RefitLensMap(k.f.operator, lensMapRaw); err != nil || res.Status != "fitted" || res.LensVersion != 0 {
		t.Errorf("raw refit = %+v %v, want fitted in raw space", res, err)
	}
}

// TestLensMap_RefitRefusesAnUnusableLens: no lens, an undeclared one and a subspace
// lens with no basis are refused, and nothing is written.
func TestLensMap_RefitRefusesAnUnusableLens(t *testing.T) {
	d, k := newLensMapCorpus(t, false, nil)
	for lens, want := range map[string]error{"": connector.ErrLensMapLensRequired, "nosuch": connector.ErrLensUnavailable, "shape": connector.ErrLensUnavailable} {
		_, err := d.RefitLensMap(k.f.operator, lens)
		if !errors.Is(err, want) {
			t.Errorf("refit %q = %v, want %v", lens, err, want)
		}
	}
	key, _, err := d.ontologyTenantKey(k.f.operator)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := d.query(k.f.operator, key, `SELECT count(*) FROM lens_projection_basis`); err != nil || asInt(res.Rows[0][0]) != 0 {
		t.Errorf("a refused refit wrote a map: %v %v", res, err)
	}
}

// TestLensMap_RefitWithTheMapOffIsSkippedWithANote: with memory.projection off a
// refit of a usable lens answers skipped and says why.
func TestLensMap_RefitWithTheMapOffIsSkippedWithANote(t *testing.T) {
	d, k := newLensMapCorpus(t, true, func(c *config.ProjectionConfig) { c.Enabled = false })
	res, err := d.RefitLensMap(k.f.operator, "shape")
	if err != nil || res.Status != "skipped" || !strings.Contains(res.Note, "off") {
		t.Errorf("refit with the map off = %+v %v, want skipped with a note", res, err)
	}
}
