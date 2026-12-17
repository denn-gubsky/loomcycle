package builtin

import (
	"errors"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// RFC HU follow-up — refitting a lens's map on demand (Document.RefitLensMap, the
// operator's POST /v1/_ontology/lenses/refit), on the lens map fixture
// (document_lens_map_test.go).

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
