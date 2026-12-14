package projection

// lens.go — the basis of an ontology lens (RFC HU P4).
//
// A subspace lens compares documents only along the directions its anchor texts
// span, each direction whitened to the corpus's spread along it:
//
//	L(v) = B · diag(1/σ) · Bᵀ · (v − μ)
//
// B holds the k orthonormal directions of the anchors' span (columns), μ is the
// corpus mean and σᵢ the corpus's standard deviation along direction i. L(v) has
// v's dimension, so whatever compares raw vectors (a centroid, a cosine) compares
// lensed ones unchanged. A raw lens is the identity and has no basis.
//
// @excluding: before whitening, the directions of the excluded scheme's concept
// centroids (each centred by μ) are removed from the anchors' span, so a lens on
// stance does not also sort by topic where the stance anchors happen to lean
// towards one.
//
// Deterministic, as Fit is: sequential sums in input order, no random draw.

import (
	"errors"
	"fmt"
	"math"
)

const (
	// lensDropAt is the share of a direction's length that must survive the
	// directions before it (the excluded ones, then the earlier anchors) for it to
	// be kept. Below it the remainder is rounding noise, and whitening would blow
	// that noise up to unit variance.
	lensDropAt = 1e-3
	// lensSigmaFloor is the least spread, as a share of the corpus's whole RMS
	// spread, a direction must have to be kept. A direction the corpus does not vary
	// along tells no two documents apart, and 1/σ would be unbounded: it is DROPPED,
	// not floored, so a lens never carries a direction that only amplifies noise.
	lensSigmaFloor = 1e-6
)

// ErrNoLensDirections is FitLens's refusal when no anchor direction survives the
// exclusion and the spread checks: such a lens would map every document to zero.
var ErrNoLensDirections = errors.New("projection: no lens direction survives")

// LensBasis is a fitted subspace lens.
type LensBasis struct {
	// Mean is the corpus mean μ.
	Mean []float32
	// Dirs are the k orthonormal directions, each of Mean's dimension.
	Dirs [][]float32
	// Scale is 1/σ per direction, parallel to Dirs.
	Scale []float32
}

// Dimension is the vector dimension the basis maps.
func (b LensBasis) Dimension() int { return len(b.Mean) }

// FitLens fits a lens: the anchors' span with exclude's directions removed, each
// direction whitened over corpus. anchors are the embedded anchor texts, in the
// order declared; corpus the documents μ and σ are measured over; exclude the
// vectors whose directions (centred by μ) are projected out, nil for none. Every
// vector must have one dimension.
func FitLens(anchors, corpus, exclude [][]float32) (LensBasis, error) {
	if len(anchors) == 0 {
		return LensBasis{}, errors.New("projection: a lens needs at least one anchor")
	}
	if len(corpus) < 2 {
		return LensBasis{}, fmt.Errorf("projection: a lens needs a corpus of at least 2 vectors, got %d", len(corpus))
	}
	d := len(corpus[0])
	if d == 0 {
		return LensBasis{}, errors.New("projection: zero-dimension vectors")
	}
	for _, set := range []struct {
		name string
		vs   [][]float32
	}{{"anchor", anchors}, {"corpus vector", corpus}, {"excluded vector", exclude}} {
		for i, v := range set.vs {
			if len(v) != d {
				return LensBasis{}, fmt.Errorf("projection: %s %d has dimension %d, want %d", set.name, i, len(v), d)
			}
		}
	}

	mean := make([]float64, d)
	for _, row := range corpus {
		for j, x := range row {
			mean[j] += float64(x)
		}
	}
	for j := range mean {
		mean[j] /= float64(len(corpus))
	}

	var excluded [][]float64
	for _, e := range exclude {
		v := make([]float64, d)
		for j, x := range e {
			v[j] = float64(x) - mean[j]
		}
		if keepResidual(v, excluded) {
			excluded = append(excluded, v)
		}
	}

	// The anchors themselves are not centred: their span is what the operator
	// declared. Only what the corpus varies along it is measured against μ.
	var dirs [][]float64
	for _, a := range anchors {
		v := make([]float64, d)
		for j, x := range a {
			v[j] = float64(x)
		}
		if keepResidual(v, excluded, dirs) {
			dirs = append(dirs, v)
		}
	}

	var total float64
	sumSq := make([]float64, len(dirs))
	for _, row := range corpus {
		for j, x := range row {
			c := float64(x) - mean[j]
			total += c * c
		}
		for i, u := range dirs {
			var s float64
			for j, x := range row {
				s += u[j] * (float64(x) - mean[j])
			}
			sumSq[i] += s * s
		}
	}
	rms := math.Sqrt(total / float64(len(corpus)))

	b := LensBasis{Mean: make([]float32, d)}
	for j, m := range mean {
		b.Mean[j] = float32(m)
	}
	for i, u := range dirs {
		sigma := math.Sqrt(sumSq[i] / float64(len(corpus)))
		if rms == 0 || sigma < lensSigmaFloor*rms {
			continue
		}
		dir := make([]float32, d)
		for j, x := range u {
			dir[j] = float32(x)
		}
		b.Dirs = append(b.Dirs, dir)
		b.Scale = append(b.Scale, float32(1/sigma))
	}
	if len(b.Dirs) == 0 {
		return LensBasis{}, ErrNoLensDirections
	}
	return b, nil
}

// keepResidual removes v's components along each of bases and, when enough of v
// survives (lensDropAt, against v's length before any of them), scales the rest to
// unit length and reports true.
func keepResidual(v []float64, bases ...[][]float64) bool {
	before := norm(v)
	if before == 0 {
		return false
	}
	for _, basis := range bases {
		deflate(v, basis)
	}
	after := norm(v)
	if after < lensDropAt*before {
		return false
	}
	for j := range v {
		v[j] /= after
	}
	return true
}

// Apply maps v through the lens: a vector of v's dimension, in the lens's span.
func (b LensBasis) Apply(v []float32) ([]float32, error) {
	d := b.Dimension()
	if len(v) != d {
		return nil, fmt.Errorf("projection: vector has dimension %d, the lens %d", len(v), d)
	}
	out := make([]float64, d)
	for i, u := range b.Dirs {
		var s float64
		for j, x := range v {
			s += float64(u[j]) * (float64(x) - float64(b.Mean[j]))
		}
		s *= float64(b.Scale[i])
		for j := range out {
			out[j] += s * float64(u[j])
		}
	}
	res := make([]float32, d)
	for j, x := range out {
		res[j] = float32(x)
	}
	return res, nil
}

// Encode is the basis as three blobs (float32 little-endian): the mean, the
// directions one after another, and the scales.
func (b LensBasis) Encode() (mean, dirs, scale []byte) {
	flat := make([]float32, 0, len(b.Dirs)*b.Dimension())
	for _, u := range b.Dirs {
		flat = append(flat, u...)
	}
	return EncodeFloat32s(b.Mean), EncodeFloat32s(flat), EncodeFloat32s(b.Scale)
}

// DecodeLensBasis reverses Encode for a basis of dimension d with k directions.
func DecodeLensBasis(d, k int, mean, dirs, scale []byte) (LensBasis, error) {
	if d <= 0 || k <= 0 {
		return LensBasis{}, fmt.Errorf("projection: lens basis of dimension %d with %d directions", d, k)
	}
	m, err := DecodeFloat32s(mean, d)
	if err != nil {
		return LensBasis{}, fmt.Errorf("lens mean: %w", err)
	}
	flat, err := DecodeFloat32s(dirs, k*d)
	if err != nil {
		return LensBasis{}, fmt.Errorf("lens directions: %w", err)
	}
	s, err := DecodeFloat32s(scale, k)
	if err != nil {
		return LensBasis{}, fmt.Errorf("lens scales: %w", err)
	}
	b := LensBasis{Mean: m, Scale: s, Dirs: make([][]float32, k)}
	for i := range b.Dirs {
		b.Dirs[i] = flat[i*d : (i+1)*d]
	}
	return b, nil
}
