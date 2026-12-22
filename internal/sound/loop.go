package sound

import (
	"cmp"
	"math"
	"math/cmplx"
	"slices"
)

// Finding a stretch of music that repeats (RFC IT §4.7): a music model writes a
// beginning and an end even when asked not to, so the middle is what can be
// played over and over.

const (
	loopFPS    = 50   // frames a second the music is compared in
	loopFFT    = 2048 // samples a frame looks at
	loopBands  = 48
	loopWindow = 2 * loopFPS  // how much must sound alike at both places
	loopEdge   = 2 * loopFPS  // left out at both ends: the intro and the fade
	loopLeast  = 12 * loopFPS // the shortest and the longest stretch
	loopMost   = 60 * loopFPS
	// loopMatch is the least likeness, of 1, that is offered.
	loopMatch = 0.7
	// loopTries is how many stretches are looked at, the likest first.
	loopTries = 40
	// offBeat is how far from a whole number of beats a stretch may be.
	offBeat = 0.15
	// clearBeat is how much of the music's changes must follow a beat for there
	// to be one.
	clearBeat = 0.05
	// hushed is the level, as a part of the loudest frame's (-34 dB), below
	// which the music is taken for silence. Two silences are perfectly alike.
	hushed = 0.02
)

// Loop is a stretch that can be repeated, in seconds. Match is how alike the
// music after its start and after its end is, at most 1.
type Loop struct {
	Start, End, Match float64
}

// FindLoop looks for a stretch of the music that ends as it begins. x is one
// channel at rate, 8000 to 48000. why says what is missing when there is none.
func FindLoop(x []float32, rate int) (l Loop, why string) {
	x, cut := heard(x, rate)
	bands, level := likeness(x, rate)
	if len(bands) < loopLeast+loopWindow+2*loopEdge {
		return Loop{}, "it is too short to hold a stretch of 12 seconds that repeats"
	}
	beat := beatOf(bands)
	frames := normal(bands, level)
	found := repeats(frames)
	if len(found) == 0 || found[0].match < loopMatch {
		return Loop{}, "no two places at least 12 seconds apart sound alike enough"
	}
	for _, f := range found[:min(len(found), loopTries)] {
		if f.match < loopMatch {
			break
		}
		start := float64(f.at) / loopFPS
		end := start + float64(f.lag)/loopFPS
		end += fit(x, rate, start, end)
		if n := (end - start) / beat; beat == 0 || math.Abs(n-math.Round(n)) <= offBeat {
			return Loop{Start: cut + start, End: cut + end, Match: f.match}, ""
		}
	}
	return Loop{}, "the stretches that sound alike are no whole number of beats"
}

// heard is x without the silence at its ends, and the seconds cut before it.
func heard(x []float32, rate int) ([]float32, float64) {
	step := rate / loopFPS
	level := make([]float64, len(x)/step)
	for i := range level {
		level[i] = loudness(x[i*step:][:step])
	}
	least := hushed * slices.Max(append(level, 0))
	first, last := 0, len(level)
	for first < last && level[first] <= least {
		first++
	}
	for last > first && level[last-1] <= least {
		last--
	}
	return x[first*step : last*step], float64(first*step) / float64(rate)
}

func loudness(x []float32) float64 {
	sum := 0.0
	for _, v := range x {
		sum += float64(v) * float64(v)
	}
	return math.Sqrt(sum / float64(len(x)))
}

// likeness is the strength of the sound in bands of frequency, frame by frame,
// and how loud each frame is.
func likeness(x []float32, rate int) (out [][]float64, level []float64) {
	var edges []int
	for i := range loopBands + 1 {
		e := int(3 * math.Pow(float64(loopFFT/2)/3, float64(i)/loopBands))
		if len(edges) == 0 || e > edges[len(edges)-1] {
			edges = append(edges, e)
		}
	}
	window := make([]float64, loopFFT)
	for i := range window {
		window[i] = 0.5 - 0.5*math.Cos(2*math.Pi*float64(i)/(loopFFT-1))
	}
	buf := make([]complex128, loopFFT)
	for i := 0; ; i++ {
		at := i * rate / loopFPS
		if at+loopFFT > len(x) {
			return out, level
		}
		level = append(level, loudness(x[at:][:loopFFT]))
		for j := range buf {
			buf[j] = complex(float64(x[at+j])*window[j], 0)
		}
		fft(buf)
		row := make([]float64, len(edges)-1)
		for b := range row {
			for _, c := range buf[edges[b]:edges[b+1]] {
				row[b] += cmplx.Abs(c)
			}
			row[b] = math.Log1p(row[b] / float64(edges[b+1]-edges[b]))
		}
		out = append(out, row)
	}
}

// fft transforms x in place. Its length is a power of two.
func fft(x []complex128) {
	n := len(x)
	for i, j := 1, 0; i < n; i++ {
		bit := n >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		if j ^= bit; i < j {
			x[i], x[j] = x[j], x[i]
		}
	}
	for size := 2; size <= n; size *= 2 {
		step := cmplx.Rect(1, -2*math.Pi/float64(size))
		w := complex(1, 0)
		for k := range size / 2 {
			for i := k; i < n; i += size {
				a, b := x[i], w*x[i+size/2]
				x[i], x[i+size/2] = a+b, a-b
			}
			w *= step
		}
	}
}

// normal is each frame's difference from the average one, at length 1, so
// that the product of two frames is how alike they are. A silent frame is like
// none.
func normal(bands [][]float64, level []float64) [][]float32 {
	least := hushed * slices.Max(level)
	mean := make([]float64, len(bands[0]))
	for _, f := range bands {
		for b, v := range f {
			mean[b] += v / float64(len(bands))
		}
	}
	out := make([][]float32, len(bands))
	for i, f := range bands {
		size := 1e-9
		for b, v := range f {
			size += (v - mean[b]) * (v - mean[b])
		}
		out[i] = make([]float32, len(f))
		if level[i] <= least {
			continue
		}
		for b, v := range f {
			out[i][b] = float32((v - mean[b]) / math.Sqrt(size))
		}
	}
	return out
}

type repeat struct {
	at, lag int
	match   float64
}

// repeats is, for each distance between two places, where they are most alike,
// the likest first.
func repeats(frames [][]float32) []repeat {
	var out []repeat
	last := len(frames) - loopWindow - loopEdge
	like := make([]float64, len(frames))
	for lag := loopLeast; lag <= loopMost && loopEdge+lag <= last; lag++ {
		best := repeat{lag: lag}
		sum := 0.0
		for i := loopEdge; i+lag < len(frames)-loopEdge; i++ {
			a, b := frames[i], frames[i+lag]
			b = b[:len(a)]
			var dot float32
			for k, v := range a {
				dot += v * b[k]
			}
			like[i] = float64(dot)
			sum += like[i]
			at := i - loopWindow + 1
			if at < loopEdge {
				continue
			}
			if m := sum / loopWindow; m > best.match {
				best.at, best.match = at, m
			}
			sum -= like[at]
		}
		out = append(out, best)
	}
	slices.SortStableFunc(out, func(a, b repeat) int { return cmp.Compare(b.match, a.match) })
	return out
}

// fit is how far to move end, in seconds, for the second after it to lie best
// on the second after start.
func fit(x []float32, rate int, start, end float64) float64 {
	a := x[int(start*float64(rate)):][:rate]
	mid, reach := int(end*float64(rate)), rate/25
	best, by := math.Inf(-1), 0
	for try := range 2*reach + 1 {
		// 0, 1, -1, 2, …: of places that fit as well, the nearest.
		off := (try + 1) / 2
		if try%2 == 0 {
			off = -off
		}
		if mid+off < 0 || mid+off+rate > len(x) {
			continue
		}
		b := x[mid+off:][:rate]
		var both, size float64
		for i := 0; i < rate; i += 2 {
			both += float64(a[i] * b[i])
			size += float64(b[i] * b[i])
		}
		if r := both / math.Sqrt(size+1e-9); r > best {
			best, by = r, off
		}
	}
	return float64(by) / float64(rate)
}

// beatOf is the seconds between two beats, 0 for music with none that is clear.
func beatOf(bands [][]float64) float64 {
	on := make([]float64, len(bands)-1)
	mean := 0.0
	for i := range on {
		for b, v := range bands[i+1] {
			on[i] += math.Max(0, v-bands[i][b])
		}
		mean += on[i] / float64(len(on))
	}
	for i := range on {
		on[i] -= mean
	}
	again := make([]float64, min(len(on), 34*50))
	for lag := range again {
		for i := range len(on) - lag {
			again[lag] += on[i] * on[i+lag]
		}
		again[lag] /= float64(len(on) - lag)
	}
	// A beat comes back after each of the next eight. A beat and a half, which
	// many rhythms stress as much, does so less.
	beat, most := 0.0, 0.0
	for b := 18.0; b <= 50; b += 0.125 { // 167 to 60 beats a minute
		sum := 0.0
		for n := 1.0; n <= 8; n++ {
			if at := int(math.Round(n * b)); at < len(again) {
				sum += again[at] / 8
			}
		}
		if sum > most {
			beat, most = b, sum
		}
	}
	if most <= 0 || most < clearBeat*again[0] {
		return 0
	}
	// Counted over more beats it is known more exactly.
	for n := 16; n <= 32; n *= 2 {
		near := int(math.Round(beat * float64(n)))
		if near+2 >= min(len(again), len(on)/2) {
			break
		}
		best := near - 2
		for at := near - 1; at <= near+2; at++ {
			if again[at] > again[best] {
				best = at
			}
		}
		beat = float64(best) / float64(n)
	}
	return beat / loopFPS
}
