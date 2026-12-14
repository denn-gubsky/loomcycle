package projection

import (
	"errors"
	"math"
	"reflect"
	"testing"
)

// lensCorpus is syntheticSet's points (spread 5, 3, 1 along three directions) with
// the anchors taken along the first two directions.
func lensCorpus(t *testing.T) (corpus, anchors [][]float32, dirs [3][]float64) {
	t.Helper()
	corpus, dirs = syntheticSet(400, 12, 7)
	for k := range 2 {
		a := make([]float32, 12)
		for j := range a {
			a[j] = float32(3 * dirs[k][j])
		}
		anchors = append(anchors, a)
	}
	return corpus, anchors, dirs
}

func toF32(a []float64) []float32 {
	out := make([]float32, len(a))
	for i, x := range a {
		out[i] = float32(x)
	}
	return out
}

// residualOff is |v − Σ (v·u) u| over b's directions: how far v is from b's span.
func residualOff(b LensBasis, v []float32) float64 {
	r := toF64(v)
	var span [][]float64
	for _, u := range b.Dirs {
		span = append(span, toF64(u))
	}
	deflate(r, span)
	return norm(r)
}

func TestFitLens_ApplyLiesInTheAnchorSpan(t *testing.T) {
	corpus, anchors, dirs := lensCorpus(t)
	b, err := FitLens(anchors, corpus, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Dirs) != 2 || b.Dimension() != 12 {
		t.Fatalf("k = %d, dimension %d; want 2 directions of 12", len(b.Dirs), b.Dimension())
	}
	for i, v := range corpus[:20] {
		out, err := b.Apply(v)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != len(v) {
			t.Fatalf("Apply changed the dimension: %d → %d", len(v), len(out))
		}
		if r := residualOff(b, out); r > 1e-4 {
			t.Errorf("vector %d: lensed vector is %g off the lens span", i, r)
		}
		// The third direction (spread 1) is not an anchor: the lens must not see it.
		var s float64
		for j, x := range out {
			s += float64(x) * dirs[2][j]
		}
		if math.Abs(s) > 1e-3 {
			t.Errorf("vector %d: component %g along the direction no anchor spans", i, s)
		}
	}
}

func TestFitLens_WhitensToUnitVarianceOnTheCorpus(t *testing.T) {
	corpus, anchors, _ := lensCorpus(t)
	b, err := FitLens(anchors, corpus, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, u := range b.Dirs {
		var sum, sumSq float64
		for _, v := range corpus {
			out, _ := b.Apply(v)
			var c float64
			for j, x := range out {
				c += float64(x) * float64(u[j])
			}
			sum += c
			sumSq += c * c
		}
		n := float64(len(corpus))
		mean := sum / n
		if variance := sumSq/n - mean*mean; math.Abs(variance-1) > 1e-3 || math.Abs(mean) > 1e-3 {
			t.Errorf("direction %d: corpus mean %g variance %g, want 0 and 1", i, mean, variance)
		}
	}
}

func TestFitLens_ExcludedDirectionIsRemoved(t *testing.T) {
	corpus, anchors, dirs := lensCorpus(t)
	b0, _ := FitLens(anchors, corpus, nil)
	// A "centroid" lying at μ + 4·dir0: its centred direction is dir0.
	centroid := make([]float32, 12)
	for j := range centroid {
		centroid[j] = b0.Mean[j] + float32(4*dirs[0][j])
	}
	b, err := FitLens(anchors, corpus, [][]float32{centroid})
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Dirs) != 1 {
		t.Fatalf("k = %d, want 1 (dir0 excluded)", len(b.Dirs))
	}
	along := make([]float32, 12)
	for j := range along {
		along[j] = b.Mean[j] + float32(7*dirs[0][j])
	}
	out, _ := b.Apply(along)
	if n := norm(toF64(out)); n > 1e-3 {
		t.Errorf("a vector along the excluded direction maps to norm %g, want ≈ 0", n)
	}
	// Not vacuous: without the exclusion the same vector maps far from zero.
	out0, _ := b0.Apply(along)
	if n := norm(toF64(out0)); n < 1 {
		t.Errorf("without exclusion the vector maps to norm %g, want clearly non-zero", n)
	}
}

func TestFitLens_RefusesWhenNoDirectionSurvives(t *testing.T) {
	corpus, anchors, dirs := lensCorpus(t)
	b0, _ := FitLens(anchors, corpus, nil)
	var excl [][]float32
	for k := range 2 {
		c := make([]float32, 12)
		for j := range c {
			c[j] = b0.Mean[j] + float32(2*dirs[k][j])
		}
		excl = append(excl, c)
	}
	if _, err := FitLens(anchors, corpus, excl); !errors.Is(err, ErrNoLensDirections) {
		t.Errorf("both anchor directions excluded: err = %v, want ErrNoLensDirections", err)
	}
	// A corpus with no spread along the anchors: every direction is dropped, never
	// whitened by 1/0.
	flat := [][]float32{make([]float32, 12), make([]float32, 12)}
	if _, err := FitLens(anchors, flat, nil); !errors.Is(err, ErrNoLensDirections) {
		t.Errorf("corpus without spread: err = %v, want ErrNoLensDirections", err)
	}
}

func TestFitLens_ParallelAnchorsGiveOneDirection(t *testing.T) {
	corpus, anchors, _ := lensCorpus(t)
	twice := append([][]float32{}, anchors[0], anchors[0])
	b, err := FitLens(twice, corpus, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Dirs) != 1 {
		t.Errorf("two parallel anchors gave %d directions, want 1", len(b.Dirs))
	}
}

func TestFitLens_DimensionMismatchErrors(t *testing.T) {
	corpus, anchors, _ := lensCorpus(t)
	if _, err := FitLens([][]float32{make([]float32, 5)}, corpus, nil); err == nil {
		t.Error("anchor of another dimension: no error")
	}
	if _, err := FitLens(anchors, corpus, [][]float32{make([]float32, 3)}); err == nil {
		t.Error("excluded vector of another dimension: no error")
	}
	if _, err := FitLens(anchors, corpus[:1], nil); err == nil {
		t.Error("one-vector corpus: no error")
	}
	b, _ := FitLens(anchors, corpus, nil)
	if _, err := b.Apply(make([]float32, 11)); err == nil {
		t.Error("Apply of another dimension: no error")
	}
}

func TestFitLens_IsDeterministicAndRoundTrips(t *testing.T) {
	corpus, anchors, _ := lensCorpus(t)
	a, _ := FitLens(anchors, corpus, nil)
	b, _ := FitLens(anchors, corpus, nil)
	if !reflect.DeepEqual(a, b) {
		t.Fatal("two fits of the same input differ")
	}
	m, dirs, scale := a.Encode()
	got, err := DecodeLensBasis(a.Dimension(), len(a.Dirs), m, dirs, scale)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, a) {
		t.Errorf("decode(encode(b)) != b")
	}
	if _, err := DecodeLensBasis(a.Dimension(), len(a.Dirs)+1, m, dirs, scale); err == nil {
		t.Error("decoding with the wrong k: no error")
	}
}
