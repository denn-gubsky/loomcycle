package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
)

// AVIF is an ISO-BMFF (HEIF) file: a tree of boxes. The walk reads only the
// boxes it needs: ftyp for the brand, meta's ispe properties for the
// dimensions, meta's iinf and iloc to find the Exif and XMP items, and for an
// image sequence (brand avis) the sample tables under moov for the frames.

// box is one ISO-BMFF box: its four-character type, the offset of its
// payload and the offset past its end.
type box struct {
	typ                 string
	start, payload, end int
}

// maxBoxes bounds one list of boxes: far more than a picture's items or a
// video's tables, few enough that a file of empty ones costs no memory.
const maxBoxes = 1 << 16

// boxes lists the boxes in b[from:to].
func boxes(b []byte, from, to int) ([]box, error) {
	var out []box
	for p := from; p < to; {
		if len(out) == maxBoxes {
			return nil, malformed("too many boxes")
		}
		if to-p < 8 {
			if len(bytes.Trim(b[p:to], "\x00")) == 0 {
				break // a QuickTime writer ends a list with four zeros
			}
			return nil, malformed("box header past the end")
		}
		size := uint64(binary.BigEndian.Uint32(b[p:]))
		hdr := 8
		switch size {
		case 1:
			if to-p < 16 {
				return nil, malformed("large box header past the end")
			}
			size = binary.BigEndian.Uint64(b[p+8:])
			hdr = 16
		case 0:
			size = uint64(to - p)
		}
		if size < uint64(hdr) || size > uint64(to-p) {
			return nil, malformed("box size %d", size)
		}
		out = append(out, box{typ: string(b[p+4 : p+8]), start: p, payload: p + hdr, end: p + int(size)})
		p += int(size)
	}
	return out, nil
}

func findBox(bs []box, typ string) (box, bool) {
	for _, x := range bs {
		if x.typ == typ {
			return x, true
		}
	}
	return box{}, false
}

// children lists the boxes inside x, skipping fullBox bytes of version and
// flags first.
func children(b []byte, x box, fullBox int) ([]box, error) {
	if x.end-x.payload < fullBox {
		return nil, malformed("short %q box", x.typ)
	}
	return boxes(b, x.payload+fullBox, x.end)
}

// isAVIF reports whether b opens with an ftyp box whose major or a
// compatible brand is avif (a picture) or avis (an image sequence).
func isAVIF(b []byte) bool {
	brands, ok := ftypBrands(b)
	if !ok {
		return false
	}
	for _, br := range brands {
		if br == "avif" || br == "avis" {
			return true
		}
	}
	return false
}

func ftypBrands(b []byte) ([]string, bool) {
	if len(b) < 16 || string(b[4:8]) != "ftyp" {
		return nil, false
	}
	size := int(binary.BigEndian.Uint32(b))
	if size < 16 || size > len(b) || size%4 != 0 {
		return nil, false
	}
	brands := []string{string(b[8:12])}
	for p := 16; p < size; p += 4 {
		brands = append(brands, string(b[p:p+4]))
	}
	return brands, true
}

type avifInfo struct {
	width, height, frames int
}

// walkAVIF reads b's dimensions and frames, holds them to lim, and returns a
// copy of b with the payload of every Exif item and XMP item (a mime item of
// type application/rdf+xml) overwritten with zeros in place. Nothing moves,
// so every offset in the file stays right; a reader finds the items still
// declared, holding nothing.
//
// The dimensions are the largest width and the largest height of any ispe
// property in the file (the primary item's for a plain picture, the whole
// canvas for a grid) and, for an image sequence, of every track's header
// and AV1 sample entry. Taking the largest of each errs toward refusing,
// never toward passing a canvas larger than the bound. Every number is
// compared as read, before it is narrowed to an int.
func walkAVIF(b []byte, lim Limits) (avifInfo, []byte, error) {
	top, err := boxes(b, 0, len(b))
	if err != nil {
		return avifInfo{}, nil, err
	}
	meta, ok := findBox(top, "meta")
	if !ok {
		return avifInfo{}, nil, malformed("avif: no meta box")
	}
	if metas := countBoxes(top, "meta"); metas > 1 {
		// Only the first meta is the picture's, the one whose Exif and XMP
		// items are zeroed; another could locate its own in mdat.
		return avifInfo{}, nil, malformed("avif: more than one top-level meta box")
	}
	metaKids, err := children(b, meta, 4)
	if err != nil {
		return avifInfo{}, nil, err
	}
	w, h, err := avifDimensions(b, metaKids)
	if err != nil {
		return avifInfo{}, nil, err
	}
	frames := uint64(1)
	if moov, ok := findBox(top, "moov"); ok {
		tw, th, n, err := avifSequence(b, moov)
		if err != nil {
			return avifInfo{}, nil, err
		}
		w, h, frames = max(w, tw), max(h, th), n
	} else if string(b[8:12]) == "avis" {
		// A sequence's frames are only in its tracks: one without them
		// cannot be held to the frame bound.
		return avifInfo{}, nil, malformed("avif: image sequence without a moov box")
	}
	if w > uint64(lim.MaxWidth) || h > uint64(lim.MaxHeight) || w*h > uint64(lim.MaxPixels) {
		return avifInfo{}, nil, fmt.Errorf("%w: %dx%d, at most %dx%d and %d pixels", ErrDimensions,
			w, h, lim.MaxWidth, lim.MaxHeight, lim.MaxPixels)
	}
	if frames > uint64(lim.MaxFrames) {
		return avifInfo{}, nil, fmt.Errorf("%w: %d frames, at most %d", ErrFrames, frames, lim.MaxFrames)
	}
	if frames == 0 {
		return avifInfo{}, nil, malformed("avif: a sequence of no frames")
	}
	ids, err := avifMetadataItems(b, metaKids)
	if err != nil {
		return avifInfo{}, nil, err
	}
	out := bytes.Clone(b)
	if err := emptyUserData(out, top); err != nil {
		return avifInfo{}, nil, err
	}
	if len(ids) > 0 {
		if err := zeroAVIFItems(out, metaKids, ids); err != nil {
			return avifInfo{}, nil, err
		}
	}
	return avifInfo{width: int(w), height: int(h), frames: int(frames)}, out, nil
}

// Not checked: a grid item's own output size (in its grid payload), which a
// browser allocates; an AVIF writer gives the grid item an ispe of that size,
// which is read here, but nothing forces the two to agree.
func avifDimensions(b []byte, metaKids []box) (uint64, uint64, error) {
	iprp, ok := findBox(metaKids, "iprp")
	if !ok {
		return 0, 0, malformed("avif: no iprp box")
	}
	iprpKids, err := children(b, iprp, 0)
	if err != nil {
		return 0, 0, err
	}
	ipco, ok := findBox(iprpKids, "ipco")
	if !ok {
		return 0, 0, malformed("avif: no ipco box")
	}
	props, err := children(b, ipco, 0)
	if err != nil {
		return 0, 0, err
	}
	var w, h uint64
	for _, x := range props {
		if x.typ != "ispe" {
			continue
		}
		if x.end-x.payload < 12 {
			return 0, 0, malformed("avif: short ispe")
		}
		w = max(w, uint64(binary.BigEndian.Uint32(b[x.payload+4:])))
		h = max(h, uint64(binary.BigEndian.Uint32(b[x.payload+8:])))
	}
	if w == 0 || h == 0 {
		return 0, 0, malformed("avif: no ispe property")
	}
	return w, h, nil
}

// avifSequence reads an image sequence's tracks: the largest width and
// height of their headers (tkhd, 16.16 fixed point) and AV1 sample entries,
// and the frames of the AV1 tracks.
//
// A player counts a track's frames from its time-to-sample table (stts)
// as much as from its sample sizes (stsz or stz2), so each AV1 track must
// carry both and they must agree: a file that showed the bound one count
// and a player another would pass the bound and play past it. A moov with
// no AV1 track is refused: its frames would go unbounded.
func avifSequence(b []byte, moov box) (w, h, frames uint64, err error) {
	traks, err := children(b, moov, 0)
	if err != nil {
		return 0, 0, 0, err
	}
	counted := false
	for _, trak := range traks {
		if trak.typ != "trak" {
			continue
		}
		kids, err := children(b, trak, 0)
		if err != nil {
			return 0, 0, 0, err
		}
		if tkhd, ok := findBox(kids, "tkhd"); ok {
			at := 76 // version 0: 32-bit times
			if tkhd.end-tkhd.payload > 0 && b[tkhd.payload] == 1 {
				at = 88
			}
			if tkhd.end-tkhd.payload < at+8 {
				return 0, 0, 0, malformed("avif: short tkhd")
			}
			w = max(w, uint64(binary.BigEndian.Uint32(b[tkhd.payload+at:])>>16))
			h = max(h, uint64(binary.BigEndian.Uint32(b[tkhd.payload+at+4:])>>16))
		}
		x, ok := trak, true
		for _, typ := range []string{"mdia", "minf", "stbl"} {
			kids, err := children(b, x, 0)
			if err != nil {
				return 0, 0, 0, err
			}
			if x, ok = findBox(kids, typ); !ok {
				break
			}
		}
		if !ok {
			continue
		}
		t, err := avifTrackTables(b, x)
		if err != nil {
			return 0, 0, 0, err
		}
		w, h = max(w, t.w), max(h, t.h)
		if !t.av1 {
			continue
		}
		if !t.haveSizes || !t.haveTimes {
			return 0, 0, 0, malformed("avif: an AV1 track without both stsz/stz2 and stts")
		}
		if t.sizes != t.times {
			return 0, 0, 0, malformed("avif: a track of %d sample sizes and %d sample times", t.sizes, t.times)
		}
		frames = max(frames, t.sizes)
		counted = true
	}
	if !counted {
		return 0, 0, 0, malformed("avif: image sequence without an AV1 track")
	}
	return w, h, frames, nil
}

// avifTrack is what one track's sample table says.
type avifTrack struct {
	w, h                 uint64
	av1                  bool
	sizes, times         uint64
	haveSizes, haveTimes bool
}

// avifTrackTables reads stbl: its AV1 sample entries' sizes, its sample
// count (stsz or stz2) and the sum of its time-to-sample runs (stts). A
// second table of one kind is refused, so the two counts cannot be read
// from different copies.
func avifTrackTables(b []byte, stbl box) (avifTrack, error) {
	var t avifTrack
	tables, err := children(b, stbl, 0)
	if err != nil {
		return t, err
	}
	for _, x := range tables {
		switch x.typ {
		case "stsz", "stz2": // both carry the count at the same offset
			if t.haveSizes {
				return t, malformed("avif: a second sample size table")
			}
			if x.end-x.payload < 12 {
				return t, malformed("avif: short %s", x.typ)
			}
			t.sizes, t.haveSizes = uint64(binary.BigEndian.Uint32(b[x.payload+8:])), true
		case "stts":
			if t.haveTimes {
				return t, malformed("avif: a second stts")
			}
			if x.end-x.payload < 8 {
				return t, malformed("avif: short stts")
			}
			n := uint64(binary.BigEndian.Uint32(b[x.payload+4:]))
			if n > uint64((x.end-x.payload-8)/8) {
				return t, malformed("avif: stts declares %d entries", n)
			}
			for i := uint64(0); i < n; i++ {
				t.times += uint64(binary.BigEndian.Uint32(b[x.payload+8+int(i)*8:]))
			}
			t.haveTimes = true
		case "stsd":
			entries, err := children(b, x, 8) // version, flags, entry count
			if err != nil {
				return t, err
			}
			for _, e := range entries {
				if e.typ != "av01" {
					continue
				}
				if e.end-e.payload < 28 {
					return t, malformed("avif: short av01 sample entry")
				}
				t.av1 = true
				t.w = max(t.w, uint64(binary.BigEndian.Uint16(b[e.payload+24:])))
				t.h = max(t.h, uint64(binary.BigEndian.Uint16(b[e.payload+26:])))
			}
		}
	}
	return t, nil
}

// userDataContainers are the moov boxes emptyUserData walks into: the
// track structure, where udta and meta can sit.
var userDataContainers = map[string]bool{
	"moov": true, "trak": true, "mdia": true, "minf": true, "stbl": true, "edts": true, "dinf": true, "mvex": true,
}

// emptyUserData turns every udta box (top level, or anywhere in moov's
// track structure) and every meta box inside moov into a zero-filled free
// box of the same size: a sequence's user data and a track's metadata can
// hold where it was filmed (©xyz). Sizes do not change, so every offset in
// the file stays right. The top-level meta, the picture's own, is not
// touched: its Exif and XMP items are zeroed by zeroAVIFItems.
func emptyUserData(out []byte, top []box) error {
	for _, x := range top {
		switch {
		case x.typ == "udta":
			emptyBox(out, x)
		case x.typ == "moov":
			if err := emptyUserDataIn(out, x, 0); err != nil {
				return err
			}
		}
	}
	return nil
}

// maxUserDataDepth bounds how deep emptyUserDataIn follows the track
// structure. The deepest real path, moov/trak/mdia/minf/stbl, is five
// boxes; a hostile file could nest containers until the recursion
// exhausts the stack, which in Go is fatal rather than a panic.
const maxUserDataDepth = 8

func emptyUserDataIn(out []byte, parent box, depth int) error {
	if depth >= maxUserDataDepth {
		return malformed("avif: track structure nested too deep")
	}
	kids, err := children(out, parent, 0)
	if err != nil {
		return err
	}
	for _, x := range kids {
		switch {
		case x.typ == "udta":
			emptyBox(out, x)
		case x.typ == "meta":
			// A track's meta that declares items could locate an Exif or
			// XMP item in mdat, which emptying the box would leave there.
			if items, err := metaDeclaresItems(out, x); err != nil {
				return err
			} else if items {
				return malformed("avif: a track meta box declares items")
			}
			emptyBox(out, x)
		case userDataContainers[x.typ]:
			if err := emptyUserDataIn(out, x, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// metaDeclaresItems reports whether meta box x holds an iinf or iloc.
func metaDeclaresItems(b []byte, x box) (bool, error) {
	kids, err := children(b, x, 4)
	if err != nil {
		return false, err
	}
	_, inf := findBox(kids, "iinf")
	_, loc := findBox(kids, "iloc")
	return inf || loc, nil
}

func countBoxes(bs []box, typ string) int {
	n := 0
	for _, x := range bs {
		if x.typ == typ {
			n++
		}
	}
	return n
}

func emptyBox(out []byte, x box) {
	copy(out[x.start+4:], "free") // a 64-bit size field stays as it is
	clear(out[x.payload:x.end])
}

// avifMetadataItems is the ids of the Exif and XMP items iinf declares.
func avifMetadataItems(b []byte, metaKids []box) (map[uint32]bool, error) {
	iinf, ok := findBox(metaKids, "iinf")
	if !ok {
		return nil, nil
	}
	if iinf.end-iinf.payload < 6 {
		return nil, malformed("avif: short iinf")
	}
	first := iinf.payload + 4 + 2 // version 0: a 16-bit entry count
	if b[iinf.payload] != 0 {
		first += 2
	}
	if first > iinf.end {
		return nil, malformed("avif: short iinf")
	}
	entries, err := boxes(b, first, iinf.end)
	if err != nil {
		return nil, err
	}
	ids := map[uint32]bool{}
	for _, e := range entries {
		if e.typ != "infe" || e.end-e.payload < 1 {
			continue
		}
		v := b[e.payload]
		p := e.payload + 4
		if v < 2 {
			// Versions 0 and 1 declare no item type, only a content type
			// after the name: an XMP item says application/rdf+xml there.
			if e.end-p < 4 {
				return nil, malformed("avif: short infe")
			}
			id := uint32(binary.BigEndian.Uint16(b[p:]))
			_, q := cString(b, p+4, e.end) // item_name
			if ct, _ := cString(b, q, e.end); ct == "application/rdf+xml" {
				ids[id] = true
			}
			continue
		}
		var id uint32
		if v == 2 {
			if e.end-p < 2 {
				return nil, malformed("avif: short infe")
			}
			id = uint32(binary.BigEndian.Uint16(b[p:]))
			p += 2
		} else {
			if e.end-p < 4 {
				return nil, malformed("avif: short infe")
			}
			id = binary.BigEndian.Uint32(b[p:])
			p += 4
		}
		p += 2 // item_protection_index
		if e.end-p < 4 {
			return nil, malformed("avif: short infe")
		}
		typ := string(b[p : p+4])
		p += 4
		switch typ {
		case "Exif":
			ids[id] = true
		case "mime":
			_, p = cString(b, p, e.end) // item_name
			ct, _ := cString(b, p, e.end)
			if ct == "application/rdf+xml" {
				ids[id] = true
			}
		}
	}
	return ids, nil
}

// cString reads the NUL-terminated string at b[p:end] and returns it and
// the offset past its NUL (end when there is none).
func cString(b []byte, p, end int) (string, int) {
	if p >= end {
		return "", end
	}
	i := bytes.IndexByte(b[p:end], 0)
	if i < 0 {
		return string(b[p:end]), end
	}
	return string(b[p : p+i]), p + i + 1
}

// The iloc walk's own bounds, beyond what its bytes hold: far more items and
// extents than a picture (even a large grid) has, few enough that a hostile
// table costs nothing to refuse.
const (
	maxIlocItems   = 4096
	maxIlocExtents = 16384
)

// zeroAVIFItems overwrites the extents iloc gives for ids with zeros.
//
// Every count is held to the bytes left to hold it before it drives a loop,
// and the field sizes to the spec's 0, 4 or 8 bytes with a nonzero length
// size, so no entry reads zero bytes: a small table cannot declare more
// work than its own size.
//
// Each metadata item must be located exactly once, with at least one
// extent, and no item may be listed twice: otherwise a reader could take
// its payload from an entry the walk did not zero.
func zeroAVIFItems(out []byte, metaKids []box, ids map[uint32]bool) error {
	iloc, ok := findBox(metaKids, "iloc")
	if !ok {
		return malformed("avif: metadata items without iloc")
	}
	idat, hasIdat := findBox(metaKids, "idat")
	r := &reader{b: out, p: iloc.payload, end: iloc.end, ok: true}
	version := r.n(1)
	r.n(3) // flags
	sizes := r.n(2)
	offSize, lenSize := int(sizes>>12&0xF), int(sizes>>8&0xF)
	baseSize, idxSize := int(sizes>>4&0xF), int(sizes&0xF)
	if version == 0 {
		idxSize = 0 // reserved in version 0
	}
	for _, sz := range []int{offSize, lenSize, baseSize, idxSize} {
		if sz != 0 && sz != 4 && sz != 8 {
			return malformed("avif: iloc field size %d", sz)
		}
	}
	if lenSize == 0 {
		return malformed("avif: iloc without extent lengths")
	}
	idSize := 2
	if version == 2 {
		idSize = 4
	}
	count := r.n(idSize)
	minItem := idSize + 2 + baseSize + 2 // id, data_reference_index, base, extent_count
	if version != 0 {
		minItem += 2 // construction_method
	}
	if !r.ok || count > maxIlocItems || count > uint64((r.end-r.p)/minItem) {
		return malformed("avif: iloc declares %d items", count)
	}
	minExtent := idxSize + offSize + lenSize
	seen, extentsSeen := map[uint64]bool{}, uint64(0)
	for i := uint64(0); i < count && r.ok; i++ {
		id := r.n(idSize)
		if seen[id] {
			return malformed("avif: iloc lists item %d twice", id)
		}
		seen[id] = true
		method := uint64(0)
		if version != 0 {
			method = r.n(2) & 0xF
		}
		r.n(2) // data_reference_index
		base := r.n(baseSize)
		extents := r.n(2)
		extentsSeen += extents
		if extentsSeen > maxIlocExtents || extents > uint64((r.end-r.p)/minExtent) {
			return malformed("avif: iloc declares %d extents", extents)
		}
		if ids[uint32(id)] && extents == 0 {
			return malformed("avif: metadata item %d without extents", id)
		}
		for j := uint64(0); j < extents && r.ok; j++ {
			r.n(idxSize)
			ext, n := r.n(offSize), r.n(lenSize)
			if !ids[uint32(id)] || !r.ok {
				continue
			}
			if ext > math.MaxUint64-base {
				return malformed("avif: metadata item offset overflows")
			}
			off := base + ext
			var from, to uint64
			switch method {
			case 0: // an offset into the file
				from, to = 0, uint64(len(out))
			case 1: // an offset into idat
				if !hasIdat {
					return malformed("avif: item in idat without idat")
				}
				from, to = uint64(idat.payload), uint64(idat.end)
			default:
				return malformed("avif: metadata item built from other items")
			}
			// A length of 0 means "to the end", which in a file would
			// reach the picture itself: refused rather than guessed.
			if n == 0 || off > to-from || n > to-from-off {
				return malformed("avif: metadata item extent out of range")
			}
			clear(out[from+off : from+off+n])
		}
	}
	if !r.ok {
		return malformed("avif: short iloc")
	}
	for id := range ids {
		if !seen[uint64(id)] {
			return malformed("avif: metadata item %d not located", id)
		}
	}
	return nil
}

// reader reads big-endian numbers of 0 to 8 bytes; once one runs past end
// (or is wider than 8 bytes) it reads zeros and ok stays false.
type reader struct {
	b      []byte
	p, end int
	ok     bool
}

func (r *reader) n(size int) uint64 {
	if !r.ok || size > 8 || size > r.end-r.p {
		r.ok = false
		return 0
	}
	var v uint64
	for _, c := range r.b[r.p : r.p+size] {
		v = v<<8 | uint64(c)
	}
	r.p += size
	return v
}
