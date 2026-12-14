package nodestats

import (
	"fmt"
	"math"
	"math/rand/v2"
	"testing"
)

func TestAdjustedRand_ScoresAgreementNotLabels(t *testing.T) {
	a := []string{"x", "x", "y", "y", "z", "z"}
	if v, ok := AdjustedRand(a, a); !ok || v != 1 {
		t.Errorf("identical: %v %v, want 1", v, ok)
	}
	relabelled := []string{"p", "p", "q", "q", "r", "r"}
	if v, ok := AdjustedRand(a, relabelled); !ok || v != 1 {
		t.Errorf("relabelled: %v %v, want 1", v, ok)
	}

	rng := rand.New(rand.NewPCG(1, 2))
	x, y := make([]string, 4000), make([]string, 4000)
	for i := range x {
		x[i] = fmt.Sprint(rng.IntN(5))
		y[i] = fmt.Sprint(rng.IntN(7))
	}
	if v, ok := AdjustedRand(x, y); !ok || math.Abs(v) > 0.01 {
		t.Errorf("independent: %v %v, want about 0", v, ok)
	}
}

// TestAdjustedRand_NoFigureBelowTwoItems — the index divides by the number of
// pairs, so one item gave NaN through adjustedRand.
func TestAdjustedRand_NoFigureBelowTwoItems(t *testing.T) {
	if v := adjustedRand([]int{0}, []int{0}); !math.IsNaN(v) && !math.IsInf(v, 0) {
		t.Fatalf("precondition: adjustedRand on one item = %v, expected no finite figure", v)
	}
	if _, ok := AdjustedRand([]string{"a"}, []string{"b"}); ok {
		t.Error("one item: ok, want no figure")
	}
	if _, ok := AdjustedRand(nil, nil); ok {
		t.Error("no item: ok, want no figure")
	}
	if _, ok := AdjustedRand([]string{"a", "b"}, []string{"a"}); ok {
		t.Error("different lengths: ok, want no figure")
	}
}
