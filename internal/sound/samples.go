package sound

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"

	mp3 "github.com/hajimehoshi/go-mp3"

	"github.com/denn-gubsky/loomcycle/internal/speech"
)

const (
	// maxHeard is how much of a file is decoded, in seconds.
	maxHeard = 360
	// enoughRate is the rate that is kept at least: above it the samples only
	// make the search longer.
	enoughRate = 22050
)

// Samples decodes an MP3 or a PCM WAV to one channel, at a rate of 8000 to
// 48000, for FindLoop. At most six minutes of it are read.
func Samples(b []byte) (x []float32, rate int, err error) {
	// The decoder is not ours and the bytes are an engine's. A panic in it must
	// not end the run: the file is kept with no loop.
	defer func() {
		if r := recover(); r != nil {
			x, rate, err = nil, 0, errors.New("the file could not be decoded")
		}
	}()
	var pcm io.Reader
	f, data, wavErr := speech.ParseWAV(b)
	if wavErr == nil {
		pcm = bytes.NewReader(data)
	} else {
		// Not a Seeker, or the decoder walks the whole file first.
		d, err := mp3.NewDecoder(bufio.NewReader(bytes.NewReader(b)))
		if err != nil {
			return nil, 0, fmt.Errorf("the file could not be decoded: %w", err)
		}
		f, pcm = speech.Format{SampleRate: d.SampleRate(), Channels: 2, BitsPerSample: 16}, d
	}
	if f.SampleRate < 8000 {
		return nil, 0, errors.New("its sample rate is too low")
	}
	step := max(1, f.SampleRate/enoughRate)
	size := f.BitsPerSample / 8
	block := make([]byte, step*f.BlockAlign())
	for len(x) < maxHeard*f.SampleRate/step {
		if _, err := io.ReadFull(pcm, block); err != nil {
			break // the end, or a broken frame: what came before it counts
		}
		sum := 0.0
		for at := 0; at < len(block); at += size {
			sum += sample(block[at:], size)
		}
		x = append(x, float32(sum/float64(step*f.Channels)))
	}
	return x, f.SampleRate / step, nil
}
