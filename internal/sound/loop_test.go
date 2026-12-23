package sound

import (
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/speech"
)

const songRate = 11025

// song plays bars of four beats at 120 a minute: each letter is a bar with its
// own notes, the same wherever the letter stands, over a drum on every beat.
func song(bars string) []float32 { return songAt(bars, songRate/2) }

// songAt is song with beats of so many samples.
func songAt(bars string, beat int) []float32 {
	var x []float32
	for _, bar := range bars {
		r := rand.New(rand.NewPCG(uint64(bar), 1))
		for range 4 {
			f, g := 150+r.Float64()*900, 150+r.Float64()*900
			for i := range beat {
				t := float64(i) / songRate
				v := 0.3*math.Sin(2*math.Pi*f*t) + 0.2*math.Sin(2*math.Pi*g*t)
				v += 0.6 * math.Exp(-t*40) * math.Sin(2*math.Pi*70*t)
				x = append(x, float32(v*math.Exp(-t*3)))
			}
		}
	}
	return x
}

func TestFindLoop_FindsTheStretchThatRepeats(t *testing.T) {
	// Two bars of an intro, eight bars twice, and an end.
	l, why := FindLoop(song("xyabcdefghabcdefghpqrs"), songRate)
	if why != "" {
		t.Fatal(why)
	}
	if got := l.End - l.Start; math.Abs(got-16) > 0.002 {
		t.Errorf("the loop is %.4f s, want 16", got)
	}
	if l.Start < 3.9 || l.End > 36.1 || l.Match < 0.95 || l.Match > 1.0001 {
		t.Errorf("loop = %+v", l)
	}
}

func TestFindLoop_SaysWhyThereIsNone(t *testing.T) {
	for name, c := range map[string]struct{ bars, why string }{
		"short":          {"abcdabcd", "too short"},
		"nothing at all": {"", "too short"},
	} {
		if l, why := FindLoop(song(c.bars), songRate); !strings.Contains(why, c.why) || l != (Loop{}) {
			t.Errorf("%s: %+v, %q", name, l, why)
		}
	}
	noise := make([]float32, 40*songRate)
	if _, why := FindLoop(noise, songRate); why == "" {
		t.Error("silence has a loop")
	}
	r := rand.New(rand.NewPCG(1, 1))
	for i := range noise {
		noise[i] = r.Float32() - 0.5
	}
	if _, why := FindLoop(noise, songRate); !strings.Contains(why, "alike enough") {
		t.Errorf("noise: %q", why)
	}
}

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

func TestSamples_ReadsWAVAndMP3(t *testing.T) {
	f := speech.Format{SampleRate: 48000, Channels: 2, BitsPerSample: 16}
	pcm := make([]byte, 48000*4)
	for i := 0; i < len(pcm); i += 4 {
		put(pcm[i:], 2, 0.5) // the left channel alone
	}
	b, err := speech.WriteWAV(f, pcm)
	if err != nil {
		t.Fatal(err)
	}
	x, rate, err := Samples(b)
	if err != nil || rate != 24000 || len(x) != 24000 || math.Abs(float64(x[100])-0.25) > 1e-3 {
		t.Errorf("%d samples at %d, %v", len(x), rate, err)
	}
	if b, err = os.ReadFile("../fluid/media/testdata/tags.mp3"); err != nil {
		t.Fatal(err)
	}
	if x, rate, err = Samples(b); err != nil || len(x) == 0 || rate < 8000 {
		t.Errorf("mp3: %d samples at %d, %v", len(x), rate, err)
	}
	if _, _, err = Samples([]byte("<html>")); err == nil {
		t.Error("text was decoded")
	}
}

func FuzzSamples(f *testing.F) {
	b, err := os.ReadFile("../fluid/media/testdata/tags.mp3")
	if err != nil {
		f.Fatal(err)
	}
	f.Add(b)
	f.Fuzz(func(t *testing.T, b []byte) {
		if x, rate, err := Samples(b); err == nil && (rate < 8000 || rate > 48000 || len(x) > MaxHeard*rate) {
			t.Errorf("%d samples at %d", len(x), rate)
		}
	})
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

// The music is compared in steps of 20 ms; the end is placed to the sample.
func TestFindLoop_PlacesTheEndBetweenItsSteps(t *testing.T) {
	const beat = 5589 // 0.50694 s
	l, why := FindLoop(songAt("xyabcdefghabcdefghpqrs", beat), songRate)
	if got := (l.End - l.Start) * songRate; why != "" || math.Abs(got-32*beat) > 1.5 {
		t.Errorf("the loop is %.1f samples, want %d (%s)", got, 32*beat, why)
	}
}

func TestFindLoop_FindsALongStretch(t *testing.T) {
	l, why := FindLoop(song("xyabcdefghijklmnabcdefghijklmnpq"), songRate)
	if got := l.End - l.Start; why != "" || math.Abs(got-56.0*(songRate/2)/songRate) > 0.0002 {
		t.Errorf("the loop is %.3f s, want 28 (%s)", got, why)
	}
}

func TestSamples_ReadsSixMinutesAtMost(t *testing.T) {
	b, err := speech.WriteWAV(speech.Format{SampleRate: 8000, Channels: 1, BitsPerSample: 8}, make([]byte, 8000*400))
	if err != nil {
		t.Fatal(err)
	}
	if x, rate, err := Samples(b); err != nil || len(x) != 360*rate {
		t.Errorf("%d samples at %d, %v", len(x), rate, err)
	}
}

// A file is as long as its music.
func TestFindLoop_DoesNotCountSilenceAsLength(t *testing.T) {
	x := slices.Concat(song("abcdefg"), make([]float32, 20*songRate))
	if _, why := FindLoop(x, songRate); !strings.Contains(why, "too short") {
		t.Errorf("why = %q", why)
	}
}
