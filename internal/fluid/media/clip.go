package media

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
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
	maxClipSide   = 8192
	maxClipPixels = 8192 * 4320
	// MaxClipDuration is the longest a clip may run.
	MaxClipDuration = 24 * time.Hour
	// maxClipTracks bounds a file's tracks (a video and its languages).
	maxClipTracks = 16
	// maxClipHeader bounds a header read into memory: an MP4's moov, which
	// for hours of video is a few MiB.
	maxClipHeader = 32 << 20
	// maxClipElements bounds the top-level boxes, elements or chunks walked.
	maxClipElements = 100_000
	// maxClipEdits bounds what is overwritten. A real file has a few tags,
	// but a WebM may carry data beside every frame.
	maxClipEdits = 1_000_000
	// MaxCaptions bounds a WebVTT file.
	MaxCaptions = 512 << 10
)

// ErrDuration refuses a clip whose length is missing or over the bound.
var ErrDuration = errors.New("media_duration")

// ClipLimits bound a clip's bytes by what it turns out to be. A zero bound
// refuses.
type ClipLimits struct {
	MaxVideoBytes, MaxAudioBytes int64
	// decodedWhole: the sound is decoded at once and not streamed, so its
	// length must be sure.
	decodedWhole bool
}

// ClipInfo is what CheckClip learned. Width and Height are 0 for audio, and
// so is VideoCodec empty; codecs are named as the container names them.
//
// Width and Height are the size the file asks to be shown at, turned
// upright, for laying out a page: what the container declares. The coded
// pictures of VP8 and VP9 are held to the same bound (coded.go); those of
// H.264, HEVC and AV1 can be larger than declared, which is left to the
// player's own limits. DurationMS is no less than the file's own sample or
// block times.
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
// its samples lie among the picture's. The aim is what cameras, phones and
// editors write. Data inside the coded pictures or sound (an H.264 SEI
// message) is not looked for: who hides something on purpose can as well
// draw it.
//
// f is written only once every check has passed. An error that wraps none of
// this package's refusals (Code is "") is f's own.
func CheckClip(f ClipFile, size int64, lim ClipLimits) (ClipInfo, error) {
	s, err := walkClip(f, size, lim)
	if err != nil {
		return ClipInfo{}, err
	}
	return s.info, nil
}

func walkClip(f ClipFile, size int64, lim ClipLimits) (*clip, error) {
	if size <= 0 || size > max(lim.MaxVideoBytes, lim.MaxAudioBytes) {
		return nil, fmt.Errorf("%w: %d bytes, at most %d", ErrTooLarge, size, max(lim.MaxVideoBytes, lim.MaxAudioBytes))
	}
	s := &clip{f: f, size: size, whole: lim.decodedWhole}
	head, err := s.read(0, min(size, 12))
	if err != nil {
		return nil, err
	}
	var walk func(*clip) error
	audioOnly := true
	switch at := func(off int, sig string) bool {
		return len(head) >= off+len(sig) && string(head[off:off+len(sig)]) == sig
	}; {
	case at(4, "ftyp"):
		walk, audioOnly = walkMP4, false
	case at(0, "\x1A\x45\xDF\xA3"):
		walk, audioOnly = walkWebM, false
	case at(0, "OggS"):
		walk = walkOgg
	case at(0, "RIFF") && at(8, "WAVE"):
		walk = walkWAV
	case at(0, "ID3"):
		walk = walkMP3
	default:
		if _, ok := mp3Frame(head); !ok {
			return nil, fmt.Errorf("%w: not an MP4, WebM, MP3, Ogg Opus or WAV file", ErrTypeRefused)
		}
		walk = walkMP3
	}
	if audioOnly && size > lim.MaxAudioBytes { // before the walk, whose work grows with it
		return nil, fmt.Errorf("%w: %d bytes, at most %d", ErrTooLarge, size, lim.MaxAudioBytes)
	}
	if err := walk(s); err != nil {
		return nil, err
	}
	if len(s.edits) >= maxClipEdits {
		return nil, malformed("too many tags")
	}
	bound := lim.MaxAudioBytes
	if s.info.Video() {
		bound = lim.MaxVideoBytes
	} else if s.info.AudioCodec == "" {
		return nil, malformed("no video or audio in it")
	}
	if size > bound {
		return nil, fmt.Errorf("%w: %d bytes, at most %d", ErrTooLarge, size, bound)
	}
	if s.info.DurationMS <= 0 {
		return nil, fmt.Errorf("%w: the file does not say how long it is; remux it (ffmpeg -i IN -c copy OUT)", ErrDuration)
	}
	if s.info.DurationMS > MaxClipDuration.Milliseconds() {
		return nil, fmt.Errorf("%w: longer than %s", ErrDuration, MaxClipDuration)
	}
	if err := s.applyEdits(); err != nil {
		return nil, err
	}
	return s, nil
}

// clip is one walk's state: the file, what was learned and the edits to make
// once everything passed.
type clip struct {
	f     ClipFile
	size  int64
	info  ClipInfo
	edits []edit
	// decodedMS is how long the sound plays once decoded whole, by its own
	// packets and not by what the file says of them; only an Ogg says so.
	decodedMS int64
	whole     bool // ClipLimits.decodedWhole
	// elems counts the EBML elements walked.
	elems int
	// window is the last read ahead, from windowAt.
	window   []byte
	windowAt int64
}

// edit overwrites n bytes at off with head and then zeros.
type edit struct {
	off, n int64
	head   []byte
}

func (s *clip) overwrite(off, n int64, head []byte) {
	if n > 0 && len(s.edits) < maxClipEdits { // CheckClip refuses at the bound
		s.edits = append(s.edits, edit{off: off, n: n, head: head})
	}
}

// editBlock is the piece of the file edits are written in: the size of a
// stored part, so a store rewrites each part at most once.
const editBlock = 1 << 20

// applyEdits writes every edit, a block of the file at a time.
func (s *clip) applyEdits() error {
	slices.SortFunc(s.edits, func(a, b edit) int { return cmp.Compare(a.off, b.off) })
	for i := 0; i < len(s.edits); {
		from := s.edits[i].off / editBlock * editBlock
		to := min(from+editBlock, s.size)
		block := make([]byte, to-from)
		if err := readFull(s.f, block, from); err != nil {
			return err
		}
		next := i
		for k := i; k < len(s.edits) && s.edits[k].off < to; k++ {
			e := s.edits[k]
			if e.off+e.n <= from { // written already, under a longer one
				if k == next {
					next++
				}
				continue
			}
			a, b := max(e.off, from), min(e.off+e.n, to)
			clear(block[a-from : b-from])
			if h := a - e.off; h < int64(len(e.head)) {
				copy(block[a-from:b-from], e.head[h:])
			}
			if e.off+e.n <= to {
				if k == next {
					next++
				}
				continue
			}
			// It goes on in the next block.
			s.edits[k] = edit{off: to, n: e.off + e.n - to, head: e.head[min(int64(len(e.head)), to-e.off):]}
		}
		if _, err := s.f.WriteAt(block, from); err != nil {
			return err
		}
		i = next
	}
	return nil
}

// readFull fills b from off; a file shorter than it was said to be is the
// storage's fault, never read as zeros.
func readFull(f io.ReaderAt, b []byte, off int64) error {
	if n, err := f.ReadAt(b, off); n < len(b) {
		if err == nil || errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return err
	}
	return nil
}

// The walks read headers of a few bytes one after another; clipWindow is
// what is read ahead for them, so that each is not a request to the store.
const clipWindow = 64 << 10

// read is the n bytes at off; a range past the end is malformed.
func (s *clip) read(off, n int64) ([]byte, error) {
	if off < 0 || n < 0 || off > s.size || n > s.size-off {
		return nil, malformed("the file ends early")
	}
	b := make([]byte, n)
	if n > clipWindow/16 {
		return b, readFull(s.f, b, off)
	}
	if off < s.windowAt || off+n > s.windowAt+int64(len(s.window)) {
		if s.window == nil {
			s.window = make([]byte, clipWindow)
		}
		s.window = s.window[:cap(s.window)][:min(clipWindow, s.size-off)]
		if err := readFull(s.f, s.window, off); err != nil {
			return nil, err
		}
		s.windowAt = off
	}
	copy(b, s.window[off-s.windowAt:])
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
	if secs > uint64(MaxClipDuration/time.Second) || scale > math.MaxUint32 {
		return fmt.Errorf("%w: longer than %s", ErrDuration, MaxClipDuration)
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

func dataTrack(kind, fix string) error {
	return fmt.Errorf("%w: it holds a track that is neither video nor audio (%s), which may record where it was filmed; keep only those: %s", ErrTypeRefused, kind, fix)
}

// The commands a refusal offers. Each writes a file CheckClip takes: chapters
// and a timecode would come back as tracks of their own.
const (
	fixMP4  = "ffmpeg -i IN -map '0:V?' -map '0:a?' -c copy -map_chapters -1 -map_metadata -1 -write_tmcd 0 -movflags +faststart OUT.mp4"
	fixWebM = "ffmpeg -i IN -map '0:V?' -map '0:a?' -c copy -map_chapters -1 -map_metadata -1 OUT.webm"
)

// canvas holds a declared picture size, coded or shown, to the bounds.
func canvas(w, h uint64) error {
	if w == 0 || h == 0 {
		return malformed("no dimensions")
	}
	if w > maxClipSide || h > maxClipSide || w*h > maxClipPixels {
		return fmt.Errorf("%w: %dx%d, at most %d a side and %d pixels", ErrDimensions, w, h, maxClipSide, maxClipPixels)
	}
	return nil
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
