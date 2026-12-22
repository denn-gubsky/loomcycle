package media

import (
	"errors"
	"fmt"
	"io"
	"math"
	"time"
	"unicode/utf8"
)

// Media types CheckClip reports.
const (
	TypeMP4       = "video/mp4"
	TypeWebM      = "video/webm"
	TypeMP4Audio  = "audio/mp4"
	TypeWebMAudio = "audio/webm"
	TypeMP3       = "audio/mpeg"
	TypeOgg       = "audio/ogg"
	TypeWAV       = "audio/wav"
	TypeVTT       = "text/vtt"
)

// The fixed bounds of a clip: a canvas up to 8K either way up, and a day.
const (
	maxClipSide     = 8192
	maxClipPixels   = 8192 * 4320
	maxClipDuration = 24 * time.Hour
	// maxClipTracks bounds a file's tracks (a video and its languages).
	maxClipTracks = 16
	// maxClipHeader bounds a header read into memory: an MP4's moov, which
	// for hours of video is a few MiB.
	maxClipHeader = 32 << 20
	// maxClipElements bounds the top-level boxes, elements or chunks walked.
	maxClipElements = 100_000
	// MaxCaptions bounds a WebVTT file.
	MaxCaptions = 512 << 10
)

// ErrDuration refuses a clip whose length is missing or over the bound.
var ErrDuration = errors.New("media_duration")

// ClipLimits bound a clip's bytes by what it turns out to be. A zero bound
// refuses.
type ClipLimits struct {
	MaxVideoBytes, MaxAudioBytes int64
}

// ClipInfo is what CheckClip learned. Width and Height are 0 for audio, and
// so is VideoCodec empty; codecs are named as the container names them.
type ClipInfo struct {
	MediaType              string
	Width, Height          int
	DurationMS             int64
	VideoCodec, AudioCodec string
}

// Video reports whether the clip holds a picture track.
func (i ClipInfo) Video() bool { return i.VideoCodec != "" }

// ClipFile is the copy CheckClip reads and edits: never the source itself.
type ClipFile interface {
	io.ReaderAt
	io.WriterAt
}

// CheckClip checks f, size bytes long, as a video or audio file and removes
// its metadata in place (RFC IR rulings Q4 and R3). The type, codecs, canvas
// and length come from its own headers. It takes MP4 (H.264, HEVC or AV1; AAC
// or Opus), WebM (VP8, VP9 or AV1; Opus or Vorbis), MP3, Ogg Opus and WAV;
// anything else is refused.
//
// What it removes is the container's: titles, authors, dates, places, cover
// art, chapters and attachments, overwritten at the same length so every
// offset in the file stays right. A track that is neither video nor audio is
// refused rather than hidden, since cameras record their position as one and
// its samples lie among the picture's. Data an encoder put inside the
// coded pictures or sound (an H.264 SEI message) is not looked for.
//
// f is written only once every check has passed. An error that wraps none of
// this package's refusals (Code is "") is f's own.
func CheckClip(f ClipFile, size int64, lim ClipLimits) (ClipInfo, error) {
	if size <= 0 || size > max(lim.MaxVideoBytes, lim.MaxAudioBytes) {
		return ClipInfo{}, fmt.Errorf("%w: %d bytes, at most %d", ErrTooLarge, size, max(lim.MaxVideoBytes, lim.MaxAudioBytes))
	}
	s := &clip{f: f, size: size}
	head, err := s.read(0, min(size, 12))
	if err != nil {
		return ClipInfo{}, err
	}
	var walk func(*clip) error
	switch at := func(off int, sig string) bool {
		return len(head) >= off+len(sig) && string(head[off:off+len(sig)]) == sig
	}; {
	case at(4, "ftyp"):
		walk = walkMP4
	case at(0, "\x1A\x45\xDF\xA3"):
		walk = walkWebM
	case at(0, "OggS"):
		walk = walkOgg
	case at(0, "RIFF") && at(8, "WAVE"):
		walk = walkWAV
	case at(0, "ID3"):
		walk = walkMP3
	default:
		if _, ok := mp3Frame(head); !ok {
			return ClipInfo{}, fmt.Errorf("%w: not an MP4, WebM, MP3, Ogg Opus or WAV file", ErrTypeRefused)
		}
		walk = walkMP3
	}
	if err := walk(s); err != nil {
		return ClipInfo{}, err
	}
	bound := lim.MaxAudioBytes
	if s.info.Video() {
		bound = lim.MaxVideoBytes
		w, h := s.info.Width, s.info.Height
		if w <= 0 || h <= 0 {
			return ClipInfo{}, malformed("no dimensions")
		}
		if w > maxClipSide || h > maxClipSide || w*h > maxClipPixels {
			return ClipInfo{}, fmt.Errorf("%w: %dx%d, at most %d a side and %d pixels", ErrDimensions, w, h, maxClipSide, maxClipPixels)
		}
	} else if s.info.AudioCodec == "" {
		return ClipInfo{}, malformed("no video or audio in it")
	}
	if size > bound {
		return ClipInfo{}, fmt.Errorf("%w: %d bytes, at most %d", ErrTooLarge, size, bound)
	}
	if s.info.DurationMS <= 0 {
		return ClipInfo{}, fmt.Errorf("%w: the file does not say how long it is; remux it (ffmpeg -i in -c copy out)", ErrDuration)
	}
	if s.info.DurationMS > maxClipDuration.Milliseconds() {
		return ClipInfo{}, fmt.Errorf("%w: longer than %s", ErrDuration, maxClipDuration)
	}
	if err := s.applyEdits(); err != nil {
		return ClipInfo{}, err
	}
	return s.info, nil
}

// clip is one walk's state: the file, what was learned and the edits to make
// once everything passed.
type clip struct {
	f     ClipFile
	size  int64
	info  ClipInfo
	edits []edit
}

// edit overwrites n bytes at off with head and then zeros.
type edit struct {
	off, n int64
	head   []byte
}

func (s *clip) overwrite(off, n int64, head []byte) {
	if n > 0 {
		s.edits = append(s.edits, edit{off: off, n: n, head: head})
	}
}

func (s *clip) applyEdits() error {
	zeros := make([]byte, 64<<10)
	for _, e := range s.edits {
		if _, err := s.f.WriteAt(e.head, e.off); err != nil && len(e.head) > 0 {
			return err
		}
		for off, end := e.off+int64(len(e.head)), e.off+e.n; off < end; {
			n := min(end-off, int64(len(zeros)))
			if _, err := s.f.WriteAt(zeros[:n], off); err != nil {
				return err
			}
			off += n
		}
	}
	return nil
}

// read is the n bytes at off; a range past the end is malformed.
func (s *clip) read(off, n int64) ([]byte, error) {
	if off < 0 || n < 0 || off > s.size || n > s.size-off {
		return nil, malformed("the file ends early")
	}
	b := make([]byte, n)
	if _, err := s.f.ReadAt(b, off); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return b, nil
}

// header is read for a part of the file kept in memory whole.
func (s *clip) header(off, n int64) ([]byte, error) {
	if n > maxClipHeader {
		return nil, malformed("a header of %d bytes", n)
	}
	return s.read(off, n)
}

// setDuration keeps the longest length seen, ticks of 1/scale of a second.
func (s *clip) setDuration(ticks, scale uint64) error {
	if ticks == 0 {
		return nil
	}
	if scale == 0 {
		return malformed("a time scale of 0")
	}
	secs := ticks / scale
	if secs > uint64(maxClipDuration/time.Second) || scale > math.MaxUint32 {
		return fmt.Errorf("%w: longer than %s", ErrDuration, maxClipDuration)
	}
	// Rounded up, so the last moment of the file is never past its length.
	ms := secs*1000 + (ticks%scale*1000+scale-1)/scale
	s.info.DurationMS = max(s.info.DurationMS, int64(ms))
	return nil
}

func (s *clip) setVideo(codec string) error {
	if s.info.VideoCodec != "" {
		return fmt.Errorf("%w: more than one video track", ErrTypeRefused)
	}
	s.info.VideoCodec = codec
	return nil
}

func codecRefused(codec, allowed string) error {
	return fmt.Errorf("%w: codec %q; use %s", ErrTypeRefused, codec, allowed)
}

func dataTrack(kind string) error {
	return fmt.Errorf("%w: it holds a track that is neither video nor audio (%s), which may record where it was filmed; keep only those (ffmpeg -i in -map 0:v? -map 0:a? -c copy out)", ErrTypeRefused, kind)
}

// CheckCaptions checks b as a WebVTT file: at most MaxCaptions bytes of
// UTF-8 opening with the WEBVTT line.
func CheckCaptions(b []byte) error {
	if len(b) > MaxCaptions {
		return fmt.Errorf("%w: captions of %d bytes, at most %d", ErrTooLarge, len(b), MaxCaptions)
	}
	if len(b) >= 3 && string(b[:3]) == "\xEF\xBB\xBF" {
		b = b[3:]
	}
	const sig = "WEBVTT"
	if len(b) < len(sig) || string(b[:len(sig)]) != sig ||
		len(b) > len(sig) && b[len(sig)] != ' ' && b[len(sig)] != '\t' && b[len(sig)] != '\n' && b[len(sig)] != '\r' {
		return fmt.Errorf("%w: not a WebVTT file (it starts with the line WEBVTT)", ErrTypeRefused)
	}
	if !utf8.Valid(b) {
		return malformed("captions that are not UTF-8")
	}
	return nil
}
