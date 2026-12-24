package sound

import (
	"errors"
	"math"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/speech"
)

const rate = 8000

func format(bits, channels int) speech.Format {
	return speech.Format{SampleRate: rate, Channels: channels, BitsPerSample: bits}
}

// clip is silence, a tone of the level, and silence, in milliseconds. A second
// channel holds the tone at half the level.
func clip(f speech.Format, before, tone, after int, level float64) []byte {
	n := func(ms int) int { return ms * rate / 1000 }
	size := f.BitsPerSample / 8
	var out []byte
	for i := range n(before + tone + after) {
		v := 0.0
		if i >= n(before) && i < n(before+tone) {
			v = level * math.Cos(float64(i-n(before))*math.Pi/8)
		}
		for c := range f.Channels {
			b := make([]byte, size)
			put(b, size, v/float64(c+1))
			out = append(out, b...)
		}
	}
	return out
}

func levels(f speech.Format, pcm []byte) (out []float64) {
	for i := 0; i < len(pcm); i += f.BlockAlign() {
		out = append(out, sample(pcm[i:], f.BitsPerSample/8))
	}
	return out
}

func peak(list []float64) (most float64) {
	for _, v := range list {
		most = math.Max(most, math.Abs(v))
	}
	return most
}

func TestFinish_TrimsAndLevels(t *testing.T) {
	for _, bits := range []int{8, 16, 24, 32} {
		for _, channels := range []int{1, 2} {
			f := format(bits, channels)
			src := clip(f, 500, 200, 300, 0.4)
			keep := string(src)
			out, err := Finish(f, src)
			if err != nil {
				t.Fatal(err)
			}
			if string(src) != keep {
				t.Errorf("%d bits: the input was changed", bits)
			}
			got := levels(f, out)
			// 3 ms, the 200 ms of tone, 60 ms.
			if n := len(got); n < 2100 || n > 2106 {
				t.Errorf("%d bits, %d channels: %d frames", bits, channels, n)
			}
			if p := peak(got); math.Abs(p-peakLevel) > 0.01 {
				t.Errorf("%d bits, %d channels: peak %.3f", bits, channels, p)
			}
			if channels == 2 {
				if r := sample(out[24*f.BlockAlign()+bits/8:], bits/8) / got[24]; math.Abs(r-0.5) > 0.02 {
					t.Errorf("%d bits: the channels' balance is %.2f", bits, r)
				}
			}
			if math.Abs(got[0]) > 0.01 || math.Abs(got[len(got)-1]) > 0.01 {
				t.Errorf("%d bits: it starts at %.3f and ends at %.3f", bits, got[0], got[len(got)-1])
			}
		}
	}
}

func TestFinish_RaisesAQuietSoundOnlySoFar(t *testing.T) {
	f := format(16, 1)
	for level, want := range map[float64]float64{0.05: 0.2, 0.2: 0.8, 1: 0.8} {
		out, err := Finish(f, clip(f, 0, 100, 100, level))
		if err != nil {
			t.Fatal(err)
		}
		if p := peak(levels(f, out)); math.Abs(p-want) > 0.01 {
			t.Errorf("%.2f became %.3f, want %.2f", level, p, want)
		}
	}
}

// A sound that is still going at the end is faded, whole otherwise.
func TestFinish_FadesASoundCutOff(t *testing.T) {
	f := format(16, 1)
	out, err := Finish(f, clip(f, 0, 500, 0, 0.8))
	if err != nil {
		t.Fatal(err)
	}
	got := levels(f, out)
	if len(got) != 4000 {
		t.Errorf("%d frames, want all 4000", len(got))
	}
	if p := peak(got[len(got)-16:]); p > 0.06 {
		t.Errorf("the last 2 ms peak at %.3f", p)
	}
	if p := peak(got[:len(got)-330]); math.Abs(p-0.8) > 0.01 {
		t.Errorf("before the fade it peaks at %.3f", p)
	}
	// One that ends by itself keeps its level to its end.
	if out, err = Finish(f, clip(f, 0, 500, 500, 0.8)); err != nil {
		t.Fatal(err)
	}
	if p := peak(levels(f, out)[3984:4000]); math.Abs(p-0.8) > 0.01 {
		t.Errorf("a sound that ended was faded to %.3f", p)
	}
}

func TestFinish_RefusesSilence(t *testing.T) {
	f := format(16, 1)
	for name, pcm := range map[string][]byte{"none": nil, "zeros": clip(f, 100, 0, 0, 0), "noise": clip(f, 0, 100, 0, 0.0005)} {
		if _, err := Finish(f, pcm); !errors.Is(err, ErrSilent) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestFinish_KeepsAClickOfOneFrame(t *testing.T) {
	f := format(16, 1)
	src := clip(f, 1000, 0, 0, 0)
	put(src[1000:], 2, 0.5)
	out, err := Finish(f, src)
	if err != nil {
		t.Fatal(err)
	}
	if p := peak(levels(f, out)); math.Abs(p-0.8) > 0.01 {
		t.Errorf("peak %.3f", p)
	}
}

func TestFinish_KeepsAShortSoundAtTheVeryEnd(t *testing.T) {
	f := format(16, 1)
	src := clip(f, 1000, 0, 0, 0)
	put(src[len(src)-2:], 2, 0.5)
	for name, pcm := range map[string][]byte{"one frame": src, "a tap": clip(f, 500, 20, 0, 0.5)} {
		out, err := Finish(f, pcm)
		if err != nil {
			t.Fatal(err)
		}
		got := levels(f, out)
		if p := peak(got[:max(1, len(got)-40)]); name == "a tap" && math.Abs(p-0.8) > 0.01 || math.Abs(peak(got)-0.8) > 0.01 {
			t.Errorf("%s: peak %.3f, before its last 5 ms %.3f", name, peak(got), p)
		}
	}
}

// Noise too quiet to be the sound, kept around it, comes in and goes out.
func TestFinish_FadesWhatIsKeptAroundTheSound(t *testing.T) {
	f := format(16, 1)
	src := clip(f, 500, 100, 500, 0.8)
	for i := 0; i < len(src); i += 2 {
		if v := sample(src[i:], 2); v == 0 {
			put(src[i:], 2, 0.007)
		}
	}
	out, err := Finish(f, src)
	if err != nil {
		t.Fatal(err)
	}
	got := levels(f, out)
	if got[0] != 0 || got[1] > 0.001 || got[len(got)-1] != 0 || got[len(got)-24] > 0.001 {
		t.Errorf("starts %.4f %.4f, ends %.4f %.4f", got[0], got[1], got[len(got)-24], got[len(got)-1])
	}
}
