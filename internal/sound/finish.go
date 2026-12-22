// Package sound finishes a short generated sound (RFC IT §4.7). Engines leave
// silence at the ends and answer at very different levels, and an interface
// sound must start at once and be about as loud as the next one.
//
// It is plain arithmetic on the samples: no encoder and no other program.
package sound

import (
	"encoding/binary"
	"errors"
	"math"

	"github.com/denn-gubsky/loomcycle/internal/speech"
)

// The settings of Finish. They are to be judged by ear, on real sounds.
const (
	// Below quiet, as a part of the loudest sample (-40 dB), and in any case
	// below floor (-66 dB of full scale), a frame at an end is silence.
	quiet = 0.01
	floor = 0.0005
	// silent is the peak of a file with no sound in it (-60 dB).
	silent = 0.001
	// peakLevel is the common peak (about -2 dB), and maxGain the most a sound
	// is raised (12 dB), so that its noise is not raised with it.
	peakLevel = 0.8
	maxGain   = 4
	// What is kept around the sound, in seconds. The first and last of it are
	// faded, so that the cut makes no click.
	leadIn  = 0.003
	leadOut = 0.060
	// A sound still going within cutEnd of the end was cut off, and is faded
	// over cutFade, or a quarter of a shorter sound.
	cutEnd  = 0.010
	cutFade = 0.040
)

// ErrSilent is a file that holds no sound.
var ErrSilent = errors.New("the file is silent")

// Finish trims the silence before and after the sound, fades its ends and
// brings its loudest sample to one common level. pcm is as speech.ParseWAV
// gives it and is not changed.
func Finish(f speech.Format, pcm []byte) ([]byte, error) {
	size := f.BitsPerSample / 8
	frame := f.BlockAlign()
	frames := len(pcm) / frame
	loud := func(i int) float64 {
		most := 0.0
		for c := range f.Channels {
			most = math.Max(most, math.Abs(sample(pcm[i*frame+c*size:], size)))
		}
		return most
	}
	peak := 0.0
	for i := range frames {
		peak = math.Max(peak, loud(i))
	}
	if peak < silent {
		return nil, ErrSilent
	}
	least := math.Max(peak*quiet, floor)
	first, last := 0, frames-1
	for loud(first) < least {
		first++
	}
	for loud(last) < least {
		last--
	}
	count := func(seconds float64) int { return int(seconds * float64(f.SampleRate)) }
	start, end := max(0, first-count(leadIn)), min(frames, last+1+count(leadOut))
	fadeIn, fadeOut := first-start, end-last-1
	if frames-1-last <= count(cutEnd) {
		fadeOut = min(count(cutFade), (last-first)/4)
	}
	gain := math.Min(peakLevel/peak, maxGain)
	out := make([]byte, (end-start)*frame)
	for i := range end - start {
		k := gain
		if i < fadeIn {
			k *= float64(i) / float64(fadeIn)
		}
		if left := end - start - 1 - i; left < fadeOut {
			k *= float64(left) / float64(fadeOut)
		}
		for c := range f.Channels {
			at := c * size
			put(out[i*frame+at:], size, k*sample(pcm[(start+i)*frame+at:], size))
		}
	}
	return out, nil
}

// sample reads one sample, -1 to 1. 8-bit samples are unsigned.
func sample(b []byte, size int) float64 {
	switch size {
	case 1:
		return (float64(b[0]) - 128) / 128
	case 2:
		return float64(int16(binary.LittleEndian.Uint16(b))) / (1 << 15)
	case 3:
		return float64(int32(uint32(b[0])<<8|uint32(b[1])<<16|uint32(b[2])<<24)>>8) / (1 << 23)
	}
	return float64(int32(binary.LittleEndian.Uint32(b))) / (1 << 31)
}

// put writes one sample. v is within ±peakLevel, so nothing is clipped.
func put(b []byte, size int, v float64) {
	switch size {
	case 1:
		b[0] = byte(math.Round(v*128) + 128)
	case 2:
		binary.LittleEndian.PutUint16(b, uint16(int16(math.Round(v*(1<<15)))))
	case 3:
		n := uint32(int32(math.Round(v * (1 << 23))))
		b[0], b[1], b[2] = byte(n), byte(n>>8), byte(n>>16)
	default:
		binary.LittleEndian.PutUint32(b, uint32(int32(math.Round(v*(1<<31)))))
	}
}
