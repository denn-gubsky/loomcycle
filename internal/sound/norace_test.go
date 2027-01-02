//go:build !race

// Not under the race detector: each is one goroutine working through a large
// input, which costs five to fifteen times as much there. CI runs them plain
// (scripts/ci/race-excluded-tests.sh).

package sound

import (
	"math"
	"slices"
	"strings"
	"testing"
)

// A stretch that sounds alike and is no whole number of beats would stumble.
func TestFindLoop_RefusesHalfABeat(t *testing.T) {
	x := song("xyabcdefghabcdefghpqrs")
	cut := (2 + 8) * 2 * songRate // the second time starts a third of a beat late
	late := append(append(append([]float32{}, x[:cut]...), make([]float32, songRate/6)...), x[cut:]...)
	if l, why := FindLoop(late, songRate); why == "" {
		n := (l.End - l.Start) / 0.5
		if math.Abs(n-math.Round(n)) > offBeat {
			t.Errorf("%.2f beats: %+v", n, l)
		}
	} else if !strings.Contains(why, "beats") {
		t.Error(why)
	}
}

// Silence is perfectly alike to silence, and no loop.
func TestFindLoop_LeavesSilenceOut(t *testing.T) {
	hush := make([]float32, 20*songRate)
	music := song("xyabcdefghabcdefghpqrs")
	want, _ := FindLoop(music, songRate)
	for name, c := range map[string]struct {
		x      []float32
		before float64
	}{
		"after":  {slices.Concat(music, hush), 0},
		"before": {slices.Concat(hush, music), 20},
		"inside": {slices.Concat(music, hush, song("tu")), 0},
	} {
		l, why := FindLoop(c.x, songRate)
		if why != "" || math.Abs(l.End-l.Start-16) > 0.002 || l.Start < c.before || l.End > c.before+36.1 {
			t.Errorf("%s: %+v, %q; without silence %+v", name, l, why, want)
		}
	}
}
