package media

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
)

// The EBML elements a WebM walk reads or keeps.
const (
	ebmlHeader    = 0x1A45DFA3
	ebmlDocType   = 0x4282
	ebmlVoid      = 0xEC
	webmSegment   = 0x18538067
	webmSeekHead  = 0x114D9B74
	webmInfo      = 0x1549A966
	webmTracks    = 0x1654AE6B
	webmCues      = 0x1C53BB6B
	webmCluster   = 0x1F43B675
	webmTimescale = 0x2AD7B1
	webmDuration  = 0x4489
	webmMuxingApp = 0x4D80
	webmWriteApp  = 0x5741
	webmTrack     = 0xAE
	webmTrackType = 0x83
	webmCodecID   = 0x86
	webmTrackName = 0x536E
	webmCodecName = 0x258688
	webmEncodings = 0x6D80
	webmVideo     = 0xE0
	webmWidth     = 0xB0
	webmHeight    = 0xBA
	ebmlCRC       = 0xBF
)

var (
	webmVideoCodecs = map[string]bool{"V_VP8": true, "V_VP9": true, "V_AV1": true}
	webmAudioCodecs = map[string]bool{"A_OPUS": true, "A_VORBIS": true}
)

// element is one EBML element, by file offsets.
type element struct {
	id                  uint32
	start, payload, end int64
}

// elementAt reads the element header at off, inside a parent ending at end.
// An unknown size (a live recording) is refused: such a file has no index and
// no length to hold an event's position to.
func (s *clip) elementAt(off, end int64) (element, error) {
	h, err := s.read(off, min(12, end-off))
	if err != nil {
		return element{}, err
	}
	idLen := bits.LeadingZeros8(h[0]) + 1
	if idLen > 4 || len(h) <= idLen {
		return element{}, malformed("an EBML id")
	}
	var id uint32
	for _, c := range h[:idLen] {
		id = id<<8 | uint32(c)
	}
	n := bits.LeadingZeros8(h[idLen]) + 1
	if n > 8 || len(h) < idLen+n {
		return element{}, malformed("an EBML size")
	}
	size := uint64(h[idLen]) & (0xFF >> n)
	for _, c := range h[idLen+1 : idLen+n] {
		size = size<<8 | uint64(c)
	}
	if size == 1<<(7*n)-1 {
		return element{}, fmt.Errorf("%w: a live recording without sizes; remux it (ffmpeg -i in.webm -c copy out.webm)", ErrTypeRefused)
	}
	e := element{id: id, start: off, payload: off + int64(idLen+n)}
	if size > uint64(end-e.payload) {
		return element{}, malformed("element %X of %d bytes past the end", id, size)
	}
	e.end = e.payload + int64(size)
	return e, nil
}

// elements calls fn for each child of the range.
func (s *clip) elements(from, to int64, fn func(element) error) error {
	for off, n := from, 0; off < to; n++ {
		if n == maxClipElements {
			return malformed("too many elements")
		}
		e, err := s.elementAt(off, to)
		if err != nil {
			return err
		}
		if err := fn(e); err != nil {
			return err
		}
		off = e.end
	}
	return nil
}

// void turns e into a Void element of the same length, zero-filled. The
// checksum of the element holding it no longer fits, so callers void that too.
func (s *clip) void(e element) {
	n := e.end - e.start
	if n >= 9 {
		head := make([]byte, 9)
		binary.BigEndian.PutUint64(head[1:], 1<<56|uint64(n-9))
		head[0] = ebmlVoid
		s.overwrite(e.start, n, head)
		return
	}
	s.overwrite(e.start, n, []byte{ebmlVoid, 0x80 | byte(n-2)})
}

func (s *clip) uintOf(e element) (uint64, error) {
	if e.end-e.payload > 8 {
		return 0, malformed("element %X: a number of %d bytes", e.id, e.end-e.payload)
	}
	b, err := s.read(e.payload, e.end-e.payload)
	var v uint64
	for _, c := range b {
		v = v<<8 | uint64(c)
	}
	return v, err
}

func (s *clip) stringOf(e element) (string, error) {
	if e.end-e.payload > 256 {
		return "", malformed("element %X: a string of %d bytes", e.id, e.end-e.payload)
	}
	b, err := s.read(e.payload, e.end-e.payload)
	str, _ := cString(b, 0, len(b)) // may be padded with NULs
	return str, err
}

// once refuses the second of an element a reader takes one of: which of the
// two it would believe is not ours to guess.
func once(seen map[uint32]bool, e element) error {
	if seen[e.id] {
		return malformed("a second element %X", e.id)
	}
	seen[e.id] = true
	return nil
}

func walkWebM(s *clip) error {
	head, err := s.elementAt(0, s.size)
	if err != nil {
		return err
	}
	docType := ""
	seen := map[uint32]bool{}
	if err := s.elements(head.payload, head.end, func(e element) error {
		if e.id != ebmlDocType {
			return nil
		}
		if err := once(seen, e); err != nil {
			return err
		}
		docType, err = s.stringOf(e)
		return err
	}); err != nil {
		return err
	}
	if docType != "webm" {
		return fmt.Errorf("%w: a %q file, not WebM", ErrTypeRefused, docType)
	}
	segments := 0
	if err := s.elements(head.end, s.size, func(e element) error {
		if e.id != webmSegment {
			s.void(e)
			return nil
		}
		if segments++; segments > 1 {
			return malformed("a second segment")
		}
		return s.webmSegment(e)
	}); err != nil {
		return err
	}
	s.info.MediaType = TypeWebMAudio
	if s.info.Video() {
		s.info.MediaType = TypeWebM
	}
	return nil
}

func (s *clip) webmSegment(seg element) error {
	seen := map[uint32]bool{}
	if err := s.elements(seg.payload, seg.end, func(e element) error {
		switch e.id {
		case webmSeekHead, webmCues, webmCluster:
			return nil
		case webmInfo:
			if err := once(seen, e); err != nil {
				return err
			}
			return s.webmInfo(e)
		case webmTracks:
			if err := once(seen, e); err != nil {
				return err
			}
			tracks := 0
			return s.elements(e.payload, e.end, func(t element) error {
				if t.id != webmTrack {
					s.void(t)
					return nil
				}
				if tracks++; tracks > maxClipTracks {
					return malformed("more than %d tracks", maxClipTracks)
				}
				return s.webmTrack(t)
			})
		default: // Tags, Attachments, Chapters, a checksum and anything unknown
			s.void(e)
			return nil
		}
	}); err != nil {
		return err
	}
	if !seen[webmInfo] || !seen[webmTracks] {
		return malformed("no Info or Tracks")
	}
	return nil
}

func (s *clip) webmInfo(info element) error {
	scale, length := uint64(1_000_000), 0.0
	seen := map[uint32]bool{}
	if err := s.elements(info.payload, info.end, func(e element) error {
		var err error
		switch e.id {
		case webmTimescale:
			if err = once(seen, e); err == nil {
				scale, err = s.uintOf(e)
			}
		case webmDuration:
			if err = once(seen, e); err != nil {
				return err
			}
			var b []byte
			b, err = s.read(e.payload, min(e.end-e.payload, 8))
			switch {
			case err != nil:
			case e.end-e.payload == 4:
				length = float64(math.Float32frombits(binary.BigEndian.Uint32(b)))
			case e.end-e.payload == 8:
				length = math.Float64frombits(binary.BigEndian.Uint64(b))
			default:
				err = malformed("a duration of %d bytes", e.end-e.payload)
			}
		case webmMuxingApp, webmWriteApp: // both required
		default:
			s.void(e)
		}
		return err
	}); err != nil {
		return err
	}
	ms := math.Ceil(length * float64(scale) / 1e6)
	if math.IsNaN(ms) || ms < 0 || ms > float64(maxClipDuration.Milliseconds()) {
		return fmt.Errorf("%w: not a length up to %s", ErrDuration, maxClipDuration)
	}
	s.info.DurationMS = int64(ms)
	return nil
}

func (s *clip) webmTrack(track element) error {
	var kind, w, h uint64
	codec := ""
	seen := map[uint32]bool{}
	if err := s.elements(track.payload, track.end, func(e element) error {
		var err error
		switch e.id {
		case webmTrackType:
			if err = once(seen, e); err == nil {
				kind, err = s.uintOf(e)
			}
		case webmCodecID:
			if err = once(seen, e); err == nil {
				codec, err = s.stringOf(e)
			}
		case webmEncodings:
			err = fmt.Errorf("%w: an encrypted or compressed track", ErrTypeRefused)
		case webmVideo:
			if err = once(seen, e); err != nil {
				return err
			}
			err = s.elements(e.payload, e.end, func(v element) error {
				var err error
				switch v.id {
				case webmWidth:
					if err = once(seen, v); err == nil {
						w, err = s.uintOf(v)
					}
				case webmHeight:
					if err = once(seen, v); err == nil {
						h, err = s.uintOf(v)
					}
				}
				return err
			})
		case webmTrackName, webmCodecName, ebmlCRC, ebmlVoid:
			s.void(e)
		}
		return err
	}); err != nil {
		return err
	}
	switch kind {
	case 1:
		if !webmVideoCodecs[codec] {
			return codecRefused(codec, "VP8, VP9 or AV1 video")
		}
		s.info.Width, s.info.Height = int(min(w, math.MaxInt32)), int(min(h, math.MaxInt32))
		return s.setVideo(codec)
	case 2:
		if !webmAudioCodecs[codec] {
			return codecRefused(codec, "Opus or Vorbis audio")
		}
		s.info.AudioCodec = codec
		return nil
	default:
		return dataTrack(fmt.Sprintf("type %d", kind))
	}
}
