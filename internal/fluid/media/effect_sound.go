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

// CheckSound checks b as a sound a surface plays as an effect (RFC IR §11),
// as CheckClip does, tags removed in place, and holds it to longest: the
// page decodes it whole, and a small file may hold hours. It takes MP3, Ogg
// Opus, WAV and AAC in MP4, which every browser decodes.
func CheckSound(b []byte, longest time.Duration) (ClipInfo, error) {
	info, err := CheckClip(heldClip(b), int64(len(b)), ClipLimits{MaxVideoBytes: int64(len(b)), MaxAudioBytes: int64(len(b))})
	switch {
	case err != nil:
		return ClipInfo{}, err
	case info.Video() || info.MediaType == TypeWebMAudio || info.MediaType == TypeMP4Audio && info.AudioCodec != "mp4a":
		return ClipInfo{}, fmt.Errorf("%w: a sound is an MP3, Ogg Opus, WAV or M4A (AAC) file", ErrTypeRefused)
	case info.DurationMS > longest.Milliseconds():
		return ClipInfo{}, fmt.Errorf("%w: %.1f s long, at most %s", ErrDuration, float64(info.DurationMS)/1000, longest)
	}
	return info, nil
}
