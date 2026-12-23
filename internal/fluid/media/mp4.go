package media

import (
	"cmp"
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
	mp4Dinf = []string{"dref"}
	// What a decoder needs beside a sample entry's own fields.
	mp4VideoExt = []string{"avcC", "hvcC", "av1C", "dvcC", "dvvC", "dvwC", "colr", "pasp", "clap", "btrt", "mdcv", "clli", "fiel"}
	mp4AudioExt = []string{"esds", "dOps", "btrt", "chnl", "srat"}
	mp4Minf     = []string{"vmhd", "smhd", "dinf", "stbl"}
	mp4Stbl     = []string{"stsd", "stts", "ctts", "cslg", "stsc", "stsz", "stco", "co64", "stss", "stsh", "sdtp", "sgpd", "sbgp", "padb", "stdp"}
)

var mp4Video = map[string]bool{"avc1": true, "avc3": true, "hvc1": true, "hev1": true, "av01": true}

// mp4File walks an MP4: its top-level boxes by their headers alone, and moov
// read whole (b, which starts at file offset base).
type mp4File struct {
	*clip
	b    []byte
	base int64
	// mdats are the payloads of the mdat boxes and used what the tracks'
	// tables name of them, by file offsets.
	mdats, used []span
	movieScale  uint64
	count       uint64 // the samples of the track walked last
}

type span struct{ from, to int64 }

func walkMP4(s *clip) error {
	var moovAt, moovLen int64
	var mdats []span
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
				return fmt.Errorf("%w: a QuickTime file; make it an MP4: %s", ErrTypeRefused, fixMP4)
			}
		case typ == "moov":
			if moovLen != 0 {
				return malformed("a second moov box")
			}
			moovAt, moovLen = off, int64(size)
		case typ == "mdat":
			mdats = append(mdats, span{off + hdr, off + int64(size)})
		case typ == "moof":
			return mp4Fragmented()
		case !slices.Contains(mp4Top, typ):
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
	f := &mp4File{clip: s, b: b, base: moovAt, mdats: mdats}
	if err := f.moov(); err != nil {
		return err
	}
	return f.blankUnused()
}

// blankUnused zeroes what no track names in the mdat boxes. A recorder that
// writes a file in fragments and joins them at the end leaves its earlier
// headers there, titles and all; an item of a meta box may lie there too.
func (f *mp4File) blankUnused() error {
	slices.SortFunc(f.used, func(a, b span) int { return cmp.Compare(a.from, b.from) })
	i := 0
	for _, m := range f.mdats {
		at := m.from
		for ; i < len(f.used) && f.used[i].from < m.to; i++ {
			u := f.used[i]
			if u.from < m.from || u.to > m.to {
				return malformed("samples outside the mdat box")
			}
			f.overwrite(at, u.from-at, nil)
			at = max(at, u.to)
		}
		f.overwrite(at, m.to-at, nil)
	}
	if i < len(f.used) {
		return malformed("samples outside the mdat box")
	}
	return nil
}

// maxMP4Chunks bounds the chunks of all tracks. A muxer may start one at
// every audio frame, for each track: some 400,000 an hour for a video in
// two languages.
const maxMP4Chunks = 1 << 22

// table is x's entry count, held to entries of size bytes that follow head.
func (f *mp4File) table(x box, head, size int) (int, error) {
	n := x.end - x.payload
	if n < head {
		return 0, malformed("short %s box", x.typ)
	}
	count := uint64(binary.BigEndian.Uint32(f.b[x.payload+head-4:]))
	if count > uint64((n-head)/size) {
		return 0, malformed("%s declares %d entries", x.typ, count)
	}
	return int(count), nil
}

// samples notes where a track's samples lie and holds the clip's length to
// the sum of their times.
func (f *mp4File) samples(stbl []box, scale uint64) error {
	u32 := func(p int) uint64 { return uint64(binary.BigEndian.Uint32(f.b[p:])) }
	stts, err := one(stbl, "stts")
	if err != nil {
		return err
	}
	n, err := f.table(stts, 8, 8)
	if err != nil {
		return err
	}
	var ticks uint64
	for i := range n {
		p := stts.payload + 8 + i*8
		t := u32(p) * u32(p+4) // of two 32-bit numbers
		if ticks += t; ticks < t {
			return malformed("stts overflows")
		}
	}
	if err := f.setDuration(ticks, scale); err != nil {
		return err
	}

	stsz, err := one(stbl, "stsz")
	if err != nil {
		return err
	}
	if stsz.end-stsz.payload < 12 {
		return malformed("short stsz box")
	}
	same, left := u32(stsz.payload+4), u32(stsz.payload+8)
	f.count = left
	if same == 0 {
		if _, err := f.table(stsz, 12, 4); err != nil {
			return err
		}
	}
	stsc, err := one(stbl, "stsc")
	if err != nil {
		return err
	}
	runs, err := f.table(stsc, 8, 12)
	if err != nil {
		return err
	}
	width := 4
	stco, ok := findBox(stbl, "stco")
	if co64, large := findBox(stbl, "co64"); large {
		if ok {
			return malformed("both stco and co64")
		}
		stco, width = co64, 8
	} else if !ok {
		return malformed("no stco box")
	}
	if countBoxes(stbl, stco.typ) > 1 {
		return malformed("a second %s box", stco.typ)
	}
	chunks, err := f.table(stco, 8, width)
	if err != nil {
		return err
	}
	if len(f.used)+chunks > maxMP4Chunks {
		return malformed("too many chunks")
	}
	sample, run := 0, -1
	for c := range chunks {
		for run+1 < runs && u32(stsc.payload+8+(run+1)*12) <= uint64(c+1) {
			run++
		}
		if run < 0 {
			return malformed("stsc does not begin with the first chunk")
		}
		k := min(u32(stsc.payload+8+run*12+4), left)
		left -= k
		size := k * same // of two 32-bit numbers
		if same == 0 {
			for range k {
				size += u32(stsz.payload + 12 + sample*4)
				sample++
			}
		}
		at := u32(stco.payload + 8 + c*width)
		if width == 8 {
			at = binary.BigEndian.Uint64(f.b[stco.payload+8+c*width:])
		}
		if at > uint64(f.size) || size > uint64(f.size)-at {
			return malformed("a chunk past the end of the file")
		}
		if size > 0 {
			f.used = append(f.used, span{int64(at), int64(at + size)})
		}
	}
	if left > 0 {
		return malformed("%d samples in no chunk", left)
	}
	return nil
}

func mp4Fragmented() error {
	return fmt.Errorf("%w: a fragmented MP4; make it a plain one: %s", ErrTypeRefused, fixMP4)
}

// freeBox turns the box of size bytes at off, whose header is hdr long, into
// a free box of zeros; a 64-bit size field stays as it is.
func (s *clip) freeBox(off, hdr, size int64) {
	s.overwrite(off+4, 4, []byte("free"))
	s.overwrite(off+hdr, size-hdr, nil)
}

// kids lists x's children that are kept and frees the rest.
func (f *mp4File) kids(x box, keep []string) ([]box, error) {
	return f.kidsAfter(x, 0, keep)
}

// kidsAfter is kids for a box whose children follow fields of n bytes.
func (f *mp4File) kidsAfter(x box, n int, keep []string) ([]box, error) {
	all, err := children(f.b, x, n)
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
	if f.movieScale, err = f.times(mvhd, true); err != nil {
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
// box and, with scale, reads the time scale, which it returns, and the
// duration that follow them.
func (f *mp4File) times(x box, scale bool) (uint64, error) {
	p := f.b[x.payload:x.end]
	w := 4 // version 0: 32-bit times
	if len(p) > 0 && p[0] == 1 {
		w = 8
	}
	if len(p) < 4+3*w+4 {
		return 0, malformed("short %s box", x.typ)
	}
	f.overwrite(f.base+int64(x.payload)+4, int64(2*w), nil)
	if !scale {
		return 0, nil
	}
	ts := uint64(binary.BigEndian.Uint32(p[4+2*w:]))
	d := uint64(binary.BigEndian.Uint32(p[8+2*w:]))
	unknown := d == 1<<32-1
	if w == 8 {
		d = binary.BigEndian.Uint64(p[8+2*w:])
		unknown = d == 1<<64-1
	}
	if unknown {
		return ts, nil
	}
	return ts, f.setDuration(d, ts)
}

func (f *mp4File) trak(x box) error {
	kids, err := f.kids(x, mp4Trak)
	if err != nil {
		return err
	}
	edts, _ := findBox(kids, "edts")
	if countBoxes(kids, "edts") > 1 {
		return malformed("a second edts box")
	}
	tkhd, err := one(kids, "tkhd")
	if err != nil {
		return err
	}
	if _, err := f.times(tkhd, false); err != nil {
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
		return dataTrack(fmt.Sprintf("%q", kind), fixMP4)
	}
	f.overwrite(f.base+int64(hdlr.payload)+12, int64(hdlr.end-hdlr.payload-12), nil) // reserved, and the track's name
	mdhd, err := one(kids, "mdhd")
	if err != nil {
		return err
	}
	scale, err := f.times(mdhd, true)
	if err != nil {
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
	if err := f.samples(kids, scale); err != nil {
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
	}
	for _, e := range entries {
		if e.typ != entries[0].typ {
			return fmt.Errorf("%w: a track of several codecs (%q, %q)", ErrTypeRefused, entries[0].typ, e.typ)
		}
		if kind == "vide" {
			err = f.videoEntry(e)
		} else {
			err = f.audioEntry(e)
		}
		if err != nil {
			return err
		}
	}
	if kind == "vide" {
		return f.shown(tkhd)
	}
	return f.soundDecodes(entries, edts)
}

// soundDecodes notes how long a sound track plays decoded whole: its count of
// samples at the rate its decoder is set to, or what its edits ask for when
// that is longer. One it cannot tell is as long as a clip may be.
func (f *mp4File) soundDecodes(entries []box, edts box) error {
	ms := MaxClipDuration.Milliseconds()
	if len(entries) == 1 && entries[0].typ == "mp4a" {
		kids, err := children(f.b, entries[0], 28)
		if err != nil {
			return err
		}
		esds, err := one(kids, "esds")
		if err != nil {
			return err
		}
		if rate := aacRate(f.b[esds.payload:esds.end]); rate > 0 {
			ms = int64(min(f.count*1024*1000/rate, uint64(ms)))
		}
	}
	if edts.typ != "" {
		edits, err := f.playsFor(edts)
		if err != nil {
			return err
		}
		ms = max(ms, edits)
	}
	f.decodedMS = max(f.decodedMS, ms)
	return nil
}

// playsFor is how long a track's edit list plays, in milliseconds. A list may
// play one part of the track many times.
func (f *mp4File) playsFor(edts box) (int64, error) {
	kids, err := children(f.b, edts, 0)
	if err != nil {
		return 0, err
	}
	if countBoxes(kids, "elst") == 0 {
		return 0, nil
	}
	elst, err := one(kids, "elst")
	if err != nil {
		return 0, err
	}
	width := 4
	if elst.end > elst.payload && f.b[elst.payload] == 1 {
		width = 8
	}
	n, err := f.table(elst, 8, 2*width+4)
	if err != nil {
		return 0, err
	}
	longest := MaxClipDuration.Milliseconds()
	var ticks uint64
	for i := range n {
		p := elst.payload + 8 + i*(2*width+4)
		d := uint64(binary.BigEndian.Uint32(f.b[p:]))
		if width == 8 {
			d = binary.BigEndian.Uint64(f.b[p:])
		}
		// One without a length plays to the end of the track.
		if ticks += d; ticks < d || d == 0 && n > 1 {
			return longest, nil
		}
	}
	if f.movieScale == 0 || ticks/f.movieScale >= uint64(longest/1000) {
		return longest, nil
	}
	return int64(ticks * 1000 / f.movieScale), nil
}

// shown sets the size a video track asks to be shown at: its header's, which
// counts pixels that are not square, turned as the header's matrix turns it.
// A phone held upright writes a wide picture and a quarter turn.
func (f *mp4File) shown(tkhd box) error {
	at := 40 // of the matrix, version 0: 32-bit times
	if f.b[tkhd.payload] == 1 {
		at = 52
	}
	p := f.b[tkhd.payload:tkhd.end]
	if len(p) < at+44 {
		return malformed("short tkhd box")
	}
	u32 := func(i int) uint32 { return binary.BigEndian.Uint32(p[at+i:]) }
	w, h := (uint64(u32(36))+1<<15)>>16, (uint64(u32(40))+1<<15)>>16 // 16.16, rounded
	if w == 0 || h == 0 {
		w, h = uint64(f.info.Width), uint64(f.info.Height)
	}
	if u32(0) == 0 && u32(16) == 0 && u32(4) != 0 && u32(12) != 0 {
		w, h = h, w
	}
	if err := canvas(w, h); err != nil {
		return err
	}
	f.info.Width, f.info.Height = int(w), int(h)
	return nil
}

// selfContained holds every data reference of a track to this file: flag 1.
func (f *mp4File) selfContained(dinf box) error {
	kids, err := f.kids(dinf, mp4Dinf)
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
		f.overwrite(f.base+int64(r.payload)+4, int64(r.end-r.payload-4), nil) // a location, unused
	}
	return nil
}

func (f *mp4File) videoEntry(e box) error {
	if !mp4Video[e.typ] {
		return codecRefused(e.typ, mp4VideoCodecs)
	}
	const fixed = 78 // a VisualSampleEntry's own fields
	if e.end-e.payload < fixed {
		return malformed("short %s sample entry", e.typ)
	}
	f.overwrite(f.base+int64(e.payload)+42, 32, nil) // compressorname
	if _, err := f.kidsAfter(e, fixed, mp4VideoExt); err != nil {
		return err
	}
	p := f.b[e.payload:]
	w, h := binary.BigEndian.Uint16(p[24:]), binary.BigEndian.Uint16(p[26:])
	f.info.Width, f.info.Height = int(w), int(h)
	return canvas(uint64(w), uint64(h))
}

func (f *mp4File) audioEntry(e box) error {
	const fixed = 28 // an AudioSampleEntry's own fields, version 0
	if e.typ != "mp4a" && e.typ != "Opus" {
		return codecRefused(e.typ, mp4AudioCodecs)
	}
	if e.end-e.payload < fixed {
		return malformed("short %s sample entry", e.typ)
	}
	kids, err := f.kidsAfter(e, fixed, mp4AudioExt)
	if err != nil {
		return err
	}
	if e.typ == "mp4a" {
		esds, err := one(kids, "esds")
		if err != nil {
			return err
		}
		if oti := esdsObjectType(f.b[esds.payload:esds.end]); oti != 0x40 && (oti < 0x66 || oti > 0x68) {
			return codecRefused(fmt.Sprintf("mp4a.%02x", oti), mp4AudioCodecs)
		}
	}
	if f.info.AudioCodec == "" {
		f.info.AudioCodec = e.typ
	}
	return nil
}

// esdsObjectType is the object type of an esds box's decoder configuration
// (0x40 is AAC), 0 when it cannot be read.
func esdsObjectType(p []byte) byte {
	oti, _ := esdsConfig(p)
	return oti
}

// esdsConfig is that object type and, when there is one, the decoder's own
// configuration that follows it.
func esdsConfig(p []byte) (byte, []byte) {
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
		return 0, nil // the stream is at a URL
	}
	if flags&0x20 != 0 {
		r.n(2)
	}
	desc(4)
	oti := r.n(1)
	if !r.ok {
		return 0, nil
	}
	r.n(4) // stream type, buffer size
	r.n(8) // bit rates
	desc(5)
	if !r.ok {
		return byte(oti), nil
	}
	return byte(oti), p[r.p:]
}

// aacRate is the rate, in samples a second, at which an esds box's AAC-LC or
// HE-AAC frames of 1024 samples are coded; 0 for any other AAC, and when it
// cannot be read. The bits HE-AAC adds double both the rate and the frame.
func aacRate(p []byte) uint64 {
	_, c := esdsConfig(p)
	if len(c) < 2 {
		return 0
	}
	switch c[0] >> 3 {
	case 2, 5, 29:
	default:
		return 0
	}
	rates := [...]uint64{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}
	i := int(c[0]&7)<<1 | int(c[1]>>7)
	if i >= len(rates) {
		return 0
	}
	return rates[i]
}
