package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
)

const (
	mp4VideoCodecs = "H.264, HEVC or AV1 video"
	mp4AudioCodecs = "AAC or Opus audio"
)

// The boxes kept at each level of an MP4. Every other one is turned into a
// zero-filled free box: user data and metadata have many forms (udta, meta,
// XMP in a uuid box, a vendor's own), and an old copy may lie in a free box.
var (
	mp4Top  = []string{"ftyp", "moov", "mdat"}
	mp4Moov = []string{"mvhd", "trak", "iods"}
	mp4Trak = []string{"tkhd", "edts", "mdia", "tref"}
	mp4Mdia = []string{"mdhd", "hdlr", "minf"}
	mp4Minf = []string{"vmhd", "smhd", "dinf", "stbl"}
	mp4Stbl = []string{"stsd", "stts", "ctts", "cslg", "stsc", "stsz", "stz2", "stco", "co64", "stss", "stsh", "sdtp", "sgpd", "sbgp", "padb", "stdp", "subs", "saiz", "saio"}
)

var mp4Video = map[string]bool{"avc1": true, "avc3": true, "hvc1": true, "hev1": true, "av01": true}

// mp4File walks an MP4: its top-level boxes by their headers alone, and moov
// read whole (b, which starts at file offset base).
type mp4File struct {
	*clip
	b    []byte
	base int64
}

func walkMP4(s *clip) error {
	var moovAt, moovLen int64
	for off, n := int64(0), 0; off < s.size; n++ {
		if n == maxClipElements {
			return malformed("too many boxes")
		}
		h, err := s.read(off, min(16, s.size-off))
		if err != nil {
			return err
		}
		if len(h) < 8 {
			return malformed("box header past the end")
		}
		typ, hdr, size := string(h[4:8]), int64(8), uint64(binary.BigEndian.Uint32(h))
		switch size {
		case 0:
			size = uint64(s.size - off)
		case 1:
			if len(h) < 16 {
				return malformed("large box header past the end")
			}
			hdr, size = 16, binary.BigEndian.Uint64(h[8:])
		}
		if size < uint64(hdr) || size > uint64(s.size-off) {
			return malformed("a %q box of %d bytes past the end of the file", typ, size)
		}
		switch {
		case typ == "ftyp":
			if off != 0 {
				return malformed("a second ftyp box")
			}
			b, err := s.header(0, int64(size))
			if err != nil {
				return err
			}
			brands, ok := ftypBrands(b)
			if !ok {
				return malformed("the ftyp box")
			}
			switch brands[0] {
			case "avif", "avis", "heic", "heix", "mif1", "msf1":
				return fmt.Errorf("%w: a picture, not a video", ErrTypeRefused)
			case "qt  ":
				return fmt.Errorf("%w: a QuickTime file; make it an MP4 (ffmpeg -i in.mov -map 0:v -map 0:a? -c copy -movflags +faststart out.mp4)", ErrTypeRefused)
			}
		case typ == "moov":
			if moovLen != 0 {
				return malformed("a second moov box")
			}
			moovAt, moovLen = off, int64(size)
		case typ == "moof":
			return mp4Fragmented()
		case !slices.Contains(mp4Top, typ):
			if typ == "meta" || typ == "udta" {
				b, err := s.header(off, int64(size))
				if err != nil {
					return err
				}
				if err := itemsElsewhere(b); err != nil {
					return err
				}
			}
			s.freeBox(off, hdr, int64(size))
		}
		off += int64(size)
	}
	if moovLen == 0 {
		return malformed("no moov box")
	}
	b, err := s.header(moovAt, moovLen)
	if err != nil {
		return err
	}
	return (&mp4File{clip: s, b: b, base: moovAt}).moov()
}

func mp4Fragmented() error {
	return fmt.Errorf("%w: a fragmented MP4; make it a plain one (ffmpeg -i in.mp4 -c copy -movflags +faststart out.mp4)", ErrTypeRefused)
}

// freeBox turns the box of size bytes at off, whose header is hdr long, into
// a free box of zeros; a 64-bit size field stays as it is.
func (s *clip) freeBox(off, hdr, size int64) {
	s.overwrite(off+4, 4, []byte("free"))
	s.overwrite(off+hdr, size-hdr, nil)
}

// itemsElsewhere refuses a box about to be emptied that holds an item
// location table: its items' bytes may lie in mdat, where they would stay.
func itemsElsewhere(b []byte) error {
	if bytes.Contains(b, []byte("iloc")) {
		return malformed("metadata that lies outside its own box; remux it (ffmpeg -i in.mp4 -c copy out.mp4)")
	}
	return nil
}

// kids lists x's children that are kept and frees the rest.
func (f *mp4File) kids(x box, keep []string) ([]box, error) {
	all, err := children(f.b, x, 0)
	if err != nil {
		return nil, err
	}
	var out []box
	for _, k := range all {
		if k.typ == "mvex" {
			return nil, mp4Fragmented()
		}
		if slices.Contains(keep, k.typ) {
			out = append(out, k)
		} else {
			if err := itemsElsewhere(f.b[k.start:k.end]); err != nil {
				return nil, err
			}
			f.freeBox(f.base+int64(k.start), int64(k.payload-k.start), int64(k.end-k.start))
		}
	}
	return out, nil
}

// one is the only box of typ in bs: a second copy, which a reader could take
// instead of the one checked, is refused.
func one(bs []box, typ string) (box, error) {
	x, ok := findBox(bs, typ)
	if !ok {
		return x, malformed("no %s box", typ)
	}
	if countBoxes(bs, typ) > 1 {
		return x, malformed("a second %s box", typ)
	}
	return x, nil
}

func (f *mp4File) moov() error {
	top, err := boxes(f.b, 0, len(f.b))
	if err != nil {
		return err
	}
	kids, err := f.kids(top[0], mp4Moov)
	if err != nil {
		return err
	}
	mvhd, err := one(kids, "mvhd")
	if err != nil {
		return err
	}
	if err := f.times(mvhd, true); err != nil {
		return err
	}
	if countBoxes(kids, "trak") > maxClipTracks {
		return malformed("more than %d tracks", maxClipTracks)
	}
	for _, k := range kids {
		if k.typ == "trak" {
			if err := f.trak(k); err != nil {
				return err
			}
		}
	}
	f.info.MediaType = TypeMP4Audio
	if f.info.Video() {
		f.info.MediaType = TypeMP4
	}
	return nil
}

// times clears the creation and change times that open an mvhd, tkhd or mdhd
// box and, with scale, reads the time scale and duration that follow them.
func (f *mp4File) times(x box, scale bool) error {
	p := f.b[x.payload:x.end]
	w := 4 // version 0: 32-bit times
	if len(p) > 0 && p[0] == 1 {
		w = 8
	}
	if len(p) < 4+3*w+4 {
		return malformed("short %s box", x.typ)
	}
	f.overwrite(f.base+int64(x.payload)+4, int64(2*w), nil)
	if !scale {
		return nil
	}
	ts := uint64(binary.BigEndian.Uint32(p[4+2*w:]))
	d := uint64(binary.BigEndian.Uint32(p[8+2*w:]))
	unknown := d == 1<<32-1
	if w == 8 {
		d = binary.BigEndian.Uint64(p[8+2*w:])
		unknown = d == 1<<64-1
	}
	if unknown {
		return nil
	}
	return f.setDuration(d, ts)
}

func (f *mp4File) trak(x box) error {
	kids, err := f.kids(x, mp4Trak)
	if err != nil {
		return err
	}
	tkhd, err := one(kids, "tkhd")
	if err != nil {
		return err
	}
	if err := f.times(tkhd, false); err != nil {
		return err
	}
	mdia, err := one(kids, "mdia")
	if err != nil {
		return err
	}
	if kids, err = f.kids(mdia, mp4Mdia); err != nil {
		return err
	}
	hdlr, err := one(kids, "hdlr")
	if err != nil {
		return err
	}
	if hdlr.end-hdlr.payload < 20 {
		return malformed("short hdlr box")
	}
	kind := string(f.b[hdlr.payload+8 : hdlr.payload+12])
	if kind != "vide" && kind != "soun" {
		return dataTrack(fmt.Sprintf("%q", kind))
	}
	f.overwrite(f.base+int64(hdlr.payload)+20, int64(hdlr.end-hdlr.payload-20), nil) // the track's name
	mdhd, err := one(kids, "mdhd")
	if err != nil {
		return err
	}
	if err := f.times(mdhd, true); err != nil {
		return err
	}
	minf, err := one(kids, "minf")
	if err != nil {
		return err
	}
	if kids, err = f.kids(minf, mp4Minf); err != nil {
		return err
	}
	dinf, err := one(kids, "dinf")
	if err != nil {
		return err
	}
	if err := f.selfContained(dinf); err != nil {
		return err
	}
	stbl, err := one(kids, "stbl")
	if err != nil {
		return err
	}
	if kids, err = f.kids(stbl, mp4Stbl); err != nil {
		return err
	}
	stsd, err := one(kids, "stsd")
	if err != nil {
		return err
	}
	entries, err := children(f.b, stsd, 8) // version, flags, entry count
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return malformed("a track without a sample entry")
	}
	if kind == "vide" {
		if err := f.setVideo(entries[0].typ); err != nil {
			return err
		}
		if tkhd.end-tkhd.payload < 8 {
			return malformed("short tkhd box")
		}
	}
	for _, e := range entries {
		if kind == "vide" {
			err = f.videoEntry(e)
		} else {
			err = f.audioEntry(e)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// selfContained holds every data reference of a track to this file: flag 1.
func (f *mp4File) selfContained(dinf box) error {
	kids, err := children(f.b, dinf, 0)
	if err != nil {
		return err
	}
	dref, err := one(kids, "dref")
	if err != nil {
		return err
	}
	refs, err := children(f.b, dref, 8)
	if err != nil {
		return err
	}
	for _, r := range refs {
		if r.end-r.payload < 4 || f.b[r.payload+3]&1 == 0 {
			return fmt.Errorf("%w: its samples lie in another file", ErrTypeRefused)
		}
	}
	return nil
}

func (f *mp4File) videoEntry(e box) error {
	if !mp4Video[e.typ] {
		return codecRefused(e.typ, mp4VideoCodecs)
	}
	if e.end-e.payload < 78 {
		return malformed("short %s sample entry", e.typ)
	}
	p := f.b[e.payload:]
	f.info.Width = max(f.info.Width, int(binary.BigEndian.Uint16(p[24:])))
	f.info.Height = max(f.info.Height, int(binary.BigEndian.Uint16(p[26:])))
	return nil
}

func (f *mp4File) audioEntry(e box) error {
	const fixed = 28 // an AudioSampleEntry's own fields, version 0
	if e.typ != "mp4a" && e.typ != "Opus" {
		return codecRefused(e.typ, mp4AudioCodecs)
	}
	if e.end-e.payload < fixed {
		return malformed("short %s sample entry", e.typ)
	}
	if e.typ == "mp4a" {
		kids, err := children(f.b, e, fixed)
		if err != nil {
			return err
		}
		esds, err := one(kids, "esds")
		if err != nil {
			return err
		}
		if oti := esdsObjectType(f.b[esds.payload:esds.end]); oti != 0x40 && (oti < 0x66 || oti > 0x68) {
			return codecRefused(fmt.Sprintf("mp4a.%02x", oti), mp4AudioCodecs)
		}
	}
	f.info.AudioCodec = e.typ
	return nil
}

// esdsObjectType is the object type of an esds box's decoder configuration
// (0x40 is AAC), 0 when it cannot be read.
func esdsObjectType(p []byte) byte {
	r := &reader{b: p, end: len(p), ok: true}
	// A descriptor is a tag and a length of 7-bit groups.
	desc := func(tag uint64) {
		r.ok = r.n(1) == tag && r.ok
		for i := 0; i < 4 && r.n(1)&0x80 != 0; i++ {
		}
	}
	r.n(4) // version, flags
	desc(3)
	r.n(2) // ES_ID
	flags := r.n(1)
	if flags&0x80 != 0 {
		r.n(2)
	}
	if flags&0x40 != 0 {
		return 0 // the stream is at a URL
	}
	if flags&0x20 != 0 {
		r.n(2)
	}
	desc(4)
	oti := r.n(1)
	if !r.ok {
		return 0
	}
	return byte(oti)
}
