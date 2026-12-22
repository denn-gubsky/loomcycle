package media

import (
	"encoding/binary"
	"fmt"
	"maps"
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
	webmPrivate   = 0x63A2
	webmTrackNo   = 0xD7
	webmAlpha     = 0x53C0
	webmSimple    = 0xA3
	// How the picture is turned: a phone held upright, remuxed to WebM.
	webmProjection = 0x7670
	webmRoll       = 0x7675
	webmGroup      = 0xA0
	webmBlock      = 0xA1
	webmAdditions  = 0x75A1
	webmMore       = 0xA6
	webmAddID      = 0xEE
	webmAddition   = 0xA5
	webmEncodings  = 0x6D80
	webmVideo      = 0xE0
	webmWidth      = 0xB0
	webmHeight     = 0xBA
)

// ebmlSpec is what may stay of an element: its children, or for one without
// (kids nil) a value of at most max bytes, 0 meaning a number's 8.
type ebmlSpec struct {
	kids map[uint32]ebmlSpec
	max  int64
}

type ebmlKids = map[uint32]ebmlSpec

// numbers is a spec of number elements.
func numbers(ids ...uint32) ebmlKids {
	m := ebmlKids{}
	for _, id := range ids {
		m[id] = ebmlSpec{}
	}
	return m
}

func with(m ebmlKids, more ebmlKids) ebmlKids {
	maps.Copy(m, more)
	return m
}

// The elements that stay; every other one is made a Void.
var (
	ebmlHeaderKeep = with(numbers(0x4286, 0x42F7, 0x42F2, 0x42F3, 0x4287, 0x4285), ebmlKids{ebmlDocType: {}})
	webmSeekKeep   = ebmlKids{0x4DBB: {kids: numbers(0x53AB, 0x53AC)}}
	webmCuesKeep   = ebmlKids{0xBB: {kids: with(numbers(0xB3), ebmlKids{0xB7: {kids: numbers(0xF7, 0xF1, 0xF0, 0xB2, 0x5378)}})}}
	webmTrackKeep  = with(numbers(0xD7, 0x73C5, webmTrackType, 0xB9, 0x88, 0x55AA, 0x9C, 0x6DE7, 0x6DF8, 0x23E383, 0x234E7A, 0x55EE, 0x56AA, 0x56BB), ebmlKids{
		webmCodecID:   {max: 64},
		webmPrivate:   {max: 64 << 10},
		webmEncodings: {max: maxClipHeader}, // refused by webmTrack
		0x22B59C:      {max: 16},            // Language
		0x22B59D:      {max: 16},            // LanguageBCP47
		webmVideo: {kids: with(numbers(0x9A, 0x9D, 0x53B8, webmAlpha, webmWidth, webmHeight, 0x54AA, 0x54BB, 0x54CC, 0x54DD, 0x54B0, 0x54BA, 0x54B2, 0x54B3), ebmlKids{
			// Of a projection, its turn; not its private data.
			webmProjection: {kids: numbers(0x7671, 0x7673, 0x7674, webmRoll)},
			0x55B0: {kids: with(numbers(0x55B1, 0x55B2, 0x55B3, 0x55B4, 0x55B5, 0x55B6, 0x55B7, 0x55B8, 0x55B9, 0x55BA, 0x55BB, 0x55BC, 0x55BD), ebmlKids{
				0x55D0: {kids: numbers(0x55D1, 0x55D2, 0x55D3, 0x55D4, 0x55D5, 0x55D6, 0x55D7, 0x55D8, 0x55D9, 0x55DA)},
			})},
		})},
		0xE1: {kids: numbers(0xB5, 0x78B5, 0x9F, 0x6264)},
	})
)

// keep makes every element of [from, to) that spec does not name a Void, at
// every level.
func (s *clip) keep(from, to int64, spec ebmlKids) error {
	return s.elements(from, to, func(e element) error {
		k, ok := spec[e.id]
		switch {
		case !ok:
			s.void(e)
			return nil
		case k.kids != nil:
			return s.keep(e.payload, e.end, k.kids)
		case e.end-e.payload > max(k.max, 8):
			return malformed("element %X of %d bytes", e.id, e.end-e.payload)
		}
		return nil
	})
}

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
		return element{}, fmt.Errorf("%w: a live recording without sizes; remux it: %s", ErrTypeRefused, fixWebM)
	}
	e := element{id: id, start: off, payload: off + int64(idLen+n)}
	if size > uint64(end-e.payload) {
		return element{}, malformed("element %X of %d bytes past the end", id, size)
	}
	e.end = e.payload + int64(size)
	return e, nil
}

// maxWebMElements bounds the elements of one file: 24 hours of video at 60
// frames a second and sound at 50, twice over for block groups and the walks
// that read a track more than once.
const maxWebMElements = 20_000_000

// elements calls fn for each child of the range.
func (s *clip) elements(from, to int64, fn func(element) error) error {
	for off := from; off < to; {
		if s.elems++; s.elems > maxWebMElements {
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

func (s *clip) floatOf(e element) (float64, error) {
	b, err := s.read(e.payload, min(e.end-e.payload, 9))
	switch {
	case err != nil:
		return 0, err
	case len(b) == 0:
		return 0, nil
	case len(b) == 4:
		return float64(math.Float32frombits(binary.BigEndian.Uint32(b))), nil
	case len(b) == 8:
		return math.Float64frombits(binary.BigEndian.Uint64(b)), nil
	}
	return 0, malformed("element %X: a float of %d bytes", e.id, e.end-e.payload)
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
	if err := s.keep(head.payload, head.end, ebmlHeaderKeep); err != nil {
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
	w := &webmWalk{clip: s, tracks: map[uint64]*webmTrackInfo{}, scale: 1_000_000}
	if err := s.elements(seg.payload, seg.end, func(e element) error {
		switch e.id {
		case webmSeekHead:
			return s.keep(e.payload, e.end, webmSeekKeep)
		case webmCues:
			return s.keep(e.payload, e.end, webmCuesKeep)
		case webmCluster:
			if !seen[webmTracks] {
				return malformed("a cluster before the tracks")
			}
			return w.cluster(e)
		case webmInfo:
			if err := once(seen, e); err != nil {
				return err
			}
			return w.readInfo(e)
		case webmTracks:
			if err := once(seen, e); err != nil {
				return err
			}
			return s.elements(e.payload, e.end, func(t element) error {
				if t.id != webmTrack {
					s.void(t)
					return nil
				}
				if len(w.tracks) == maxClipTracks {
					return malformed("more than %d tracks", maxClipTracks)
				}
				return s.webmTrack(t, w.tracks)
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
	return w.setLength()
}

// webmTrackInfo is what a track's blocks are held to.
type webmTrackInfo struct {
	alpha bool // holds an alpha channel
	// coded reads the size a frame codes; nil for a track without one to
	// read (sound, AV1).
	coded func(frame []byte) (codedSize, error)
	keyed bool // a key frame was seen
}

// webmWalk is what a segment's parts tell one another: its tracks by number,
// the nanoseconds of a tick, the length it declares and the last block's
// time, in ticks.
type webmWalk struct {
	*clip
	tracks map[uint64]*webmTrackInfo
	scale  uint64
	length float64
	last   float64
}

// setLength takes the declared length, or the last block's time when that is
// later. A file that declares none is refused: it cannot be sought in.
func (s *webmWalk) setLength() error {
	for _, t := range s.tracks {
		if t.coded != nil && !t.keyed {
			return malformed("a video track without a key frame")
		}
	}
	if s.length == 0 {
		return nil
	}
	ms := math.Ceil(max(s.length, s.last) * float64(s.scale) / 1e6)
	if math.IsNaN(ms) || ms < 0 || ms > float64(MaxClipDuration.Milliseconds()) {
		return fmt.Errorf("%w: not a length up to %s", ErrDuration, MaxClipDuration)
	}
	s.info.DurationMS = int64(ms)
	return nil
}

func (s *webmWalk) readInfo(info element) error {
	seen := map[uint32]bool{}
	if err := s.elements(info.payload, info.end, func(e element) error {
		var err error
		switch e.id {
		case webmTimescale:
			if err = once(seen, e); err == nil {
				s.scale, err = s.uintOf(e)
			}
		case webmDuration:
			if err = once(seen, e); err != nil {
				return err
			}
			s.length, err = s.floatOf(e)
		case webmMuxingApp, webmWriteApp: // both required, so emptied
			s.overwrite(e.payload, e.end-e.payload, nil)
		default:
			s.void(e)
		}
		return err
	}); err != nil {
		return err
	}
	return nil
}

// cluster holds a cluster to its time and its blocks, each of a track that
// was checked.
func (s *webmWalk) cluster(cluster element) error {
	at := uint64(0)
	return s.elements(cluster.payload, cluster.end, func(e element) error {
		switch e.id {
		case 0xE7, 0xA7, 0xAB: // Timestamp, Position, PrevSize
			v, err := s.uintOf(e)
			if e.id == 0xE7 {
				at = v
			}
			return err
		case webmSimple:
			_, err := s.block(e, at)
			return err
		case webmGroup:
			return s.group(e, at)
		default:
			s.void(e)
			return nil
		}
	})
}

// block checks that a block is of a known track, notes its time (its own
// after its cluster's, at), holds its picture to the bounds and returns the
// track.
func (s *webmWalk) block(e element, at uint64) (*webmTrackInfo, error) {
	b, err := s.read(e.payload, min(e.end-e.payload, 4))
	if err != nil {
		return nil, err
	}
	if len(b) < 4 || b[0]&0x80 == 0 {
		return nil, malformed("a block without a track") // or of a number past 126
	}
	s.last = max(s.last, float64(at)+float64(int16(binary.BigEndian.Uint16(b[1:]))))
	t := s.tracks[uint64(b[0]&0x7F)]
	if t == nil {
		return nil, malformed("a block of track %d, which the file does not declare", b[0]&0x7F)
	}
	if t.coded != nil && b[3]&0x06 != 0 {
		return nil, malformed("several video frames laced in one block")
	}
	return t, s.frame(t, e.payload+4, e.end)
}

// frame holds the frame of t at [from, to), if it is a key frame, to the
// bounds of a picture: the decoder draws what the frame codes, whatever the
// track declares.
func (s *webmWalk) frame(t *webmTrackInfo, from, to int64) error {
	if t.coded == nil {
		return nil
	}
	b, err := s.read(from, min(to-from, codedHeader))
	if err != nil {
		return err
	}
	size, err := t.coded(b)
	if err != nil || !size.key {
		return err
	}
	t.keyed = true
	return canvas(size.w, size.h)
}

func (s *webmWalk) group(group element, at uint64) error {
	var track *webmTrackInfo
	blocks := 0
	var additions []element
	if err := s.elements(group.payload, group.end, func(e element) error {
		switch e.id {
		case webmBlock:
			var err error
			if blocks++; blocks > 1 {
				return malformed("a group of several blocks")
			}
			track, err = s.block(e, at)
			return err
		case 0x9B, 0xFB, 0x75A2: // BlockDuration, ReferenceBlock, DiscardPadding
			if e.end-e.payload > 8 {
				return malformed("element %X of %d bytes", e.id, e.end-e.payload)
			}
		case webmAdditions:
			if additions = append(additions, e); len(additions) > 1 {
				return malformed("a second element %X", e.id)
			}
		default:
			s.void(e)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, a := range additions {
		if track == nil || !track.alpha {
			s.void(a)
			continue
		}
		if err := s.elements(a.payload, a.end, func(m element) error {
			if m.id != webmMore {
				s.void(m)
				return nil
			}
			return s.webmAlphaOnly(m, track)
		}); err != nil {
			return err
		}
	}
	return nil
}

// webmAlphaOnly keeps a BlockMore that holds the alpha channel (id 1, also
// the default), a picture of its own, and voids any other.
func (s *webmWalk) webmAlphaOnly(more element, track *webmTrackInfo) error {
	id := uint64(1)
	var other, pictures []element
	if err := s.elements(more.payload, more.end, func(e element) error {
		var err error
		switch e.id {
		case webmAddID:
			id, err = s.uintOf(e)
		case webmAddition:
			if pictures = append(pictures, e); len(pictures) > 1 {
				return malformed("a second element %X", e.id)
			}
		default:
			if other = append(other, e); len(other) > 8 {
				return malformed("element %X", e.id)
			}
		}
		return err
	}); err != nil {
		return err
	}
	if id != 1 {
		s.void(more)
		return nil
	}
	for _, e := range other {
		s.void(e)
	}
	for _, e := range pictures {
		if err := s.frame(track, e.payload, e.end); err != nil {
			return err
		}
	}
	return nil
}

// vorbisComment empties the comment packet of a Vorbis track's CodecPrivate:
// three packets behind their count less one and the first two's lengths.
func (s *clip) vorbisComment(e element) error {
	b, err := s.read(e.payload, e.end-e.payload)
	if err != nil {
		return err
	}
	if len(b) == 0 || b[0] != 2 {
		return malformed("vorbis headers")
	}
	p := 1
	var n [2]int
	for i := range n {
		for {
			if p >= len(b) {
				return malformed("vorbis headers")
			}
			c := int(b[p])
			p++
			n[i] += c
			if c < 255 {
				break
			}
		}
	}
	from := p + n[0]
	if n[1] < 16 || from+n[1] > len(b) || string(b[from:from+7]) != "\x03vorbis" {
		return malformed("vorbis headers")
	}
	// No vendor, no comments, and the bit that ends the packet.
	s.overwrite(e.payload+int64(from), int64(n[1]), []byte("\x03vorbis\x00\x00\x00\x00\x00\x00\x00\x00\x01"))
	return nil
}

// webmTrack checks one track and notes its number in tracks.
func (s *clip) webmTrack(track element, tracks map[uint64]*webmTrackInfo) error {
	if err := s.keep(track.payload, track.end, webmTrackKeep); err != nil {
		return err
	}
	var kind, w, h, showW, showH, unit, number, alpha uint64
	var private element
	var roll float64
	codec := ""
	seen := map[uint32]bool{}
	if err := s.elements(track.payload, track.end, func(e element) error {
		var err error
		switch e.id {
		case webmTrackType:
			if err = once(seen, e); err == nil {
				kind, err = s.uintOf(e)
			}
		case webmTrackNo:
			if err = once(seen, e); err == nil {
				number, err = s.uintOf(e)
			}
		case webmPrivate:
			err = once(seen, e)
			private = e
		case webmCodecID:
			if err = once(seen, e); err == nil {
				codec, err = s.stringOf(e)
			}
		case webmEncodings:
			err = fmt.Errorf("%w: an encrypted or compressed track; if it is only compressed, remux it: %s", ErrTypeRefused, fixWebM)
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
				case 0x54B0, 0x54BA, 0x54B2: // DisplayWidth, DisplayHeight, DisplayUnit
					if err = once(seen, v); err != nil {
						return err
					}
					var n uint64
					n, err = s.uintOf(v)
					switch v.id {
					case 0x54B0:
						showW = n
					case 0x54BA:
						showH = n
					default:
						unit = n
					}
				case webmProjection:
					if err = once(seen, v); err != nil {
						return err
					}
					err = s.elements(v.payload, v.end, func(p element) error {
						if p.id != webmRoll {
							return nil
						}
						if err := once(seen, p); err != nil {
							return err
						}
						var err error
						roll, err = s.floatOf(p)
						return err
					})
				case webmAlpha:
					if err = once(seen, v); err == nil {
						alpha, err = s.uintOf(v)
					}
				}
				return err
			})
		}
		return err
	}); err != nil {
		return err
	}
	if _, dup := tracks[number]; dup || number == 0 {
		return malformed("track number %d", number)
	}
	info := &webmTrackInfo{alpha: kind == 1 && alpha == 1}
	if kind == 1 {
		info.coded = map[string]func([]byte) (codedSize, error){"V_VP8": vp8Size, "V_VP9": vp9Size}[codec]
	}
	tracks[number] = info
	switch kind {
	case 1:
		if !webmVideoCodecs[codec] {
			return codecRefused(codec, "VP8, VP9 or AV1 video")
		}
		if err := canvas(w, h); err != nil {
			return err
		}
		if unit == 0 && showW > 0 && showH > 0 { // in pixels
			if err := canvas(showW, showH); err != nil {
				return err
			}
			w, h = showW, showH
		}
		if math.Abs(roll) == 90 {
			w, h = h, w
		}
		s.info.Width, s.info.Height = int(w), int(h)
		return s.setVideo(codec)
	case 2:
		if !webmAudioCodecs[codec] {
			return codecRefused(codec, "Opus or Vorbis audio")
		}
		if s.info.AudioCodec == "" {
			s.info.AudioCodec = codec
		}
		if codec == "A_VORBIS" {
			return s.vorbisComment(private)
		}
		return nil
	default:
		return dataTrack(fmt.Sprintf("type %d", kind), fixWebM)
	}
}
