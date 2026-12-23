package media

import (
	"errors"
	"fmt"
	"io"
	"time"
)

// heldClip is a clip held whole.
type heldClip []byte

func (h heldClip) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= int64(len(h)) {
		return 0, io.EOF
	}
	n := copy(p, h[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (h heldClip) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(p)) > int64(len(h)) {
		return 0, errors.New("write past the end")
	}
	return copy(h[off:], p), nil
}

// CheckEffectSound checks b as a sound a surface plays as an effect (RFC IR §11),
// as CheckClip does, tags removed in place, and holds it to longest: the
// page decodes it whole, and a small file may hold hours. It takes MP3, Ogg
// Opus and WAV, which every browser decodes, and the length held is the one
// their own packets decode to, whatever the file says of them; a second is
// left for what an encoder adds at each end. An M4A is refused: one of its
// samples may hold many AAC frames, a few bytes each, which Chrome decodes
// and only a decoder could count.
func CheckEffectSound(b []byte, longest time.Duration) (ClipInfo, error) {
	s, err := walkClip(heldClip(b), int64(len(b)), ClipLimits{MaxVideoBytes: int64(len(b)), MaxAudioBytes: int64(len(b)), decodedWhole: true})
	if err != nil {
		return ClipInfo{}, err
	}
	info := s.info
	switch {
	case info.Video() || info.MediaType == TypeWebMAudio || info.MediaType == TypeMP4Audio:
		return ClipInfo{}, fmt.Errorf("%w: a sound is an MP3, Ogg Opus or WAV file", ErrTypeRefused)
	case info.DurationMS > longest.Milliseconds():
		return ClipInfo{}, fmt.Errorf("%w: %.1f s long, at most %s", ErrDuration, float64(info.DurationMS)/1000, longest)
	case s.decodedMS > longest.Milliseconds()+1000:
		return ClipInfo{}, fmt.Errorf("%w: it says %.1f s, but its sound is %.1f s long, at most %s", ErrDuration, float64(info.DurationMS)/1000, float64(s.decodedMS)/1000, longest)
	}
	return info, nil
}
