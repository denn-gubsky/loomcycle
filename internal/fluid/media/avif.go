package media

import (
	"bytes"
	"encoding/binary"
	"math"
)

// AVIF is an ISO-BMFF (HEIF) file: a tree of boxes. The walk reads only the
// boxes it needs: ftyp for the brand, meta's ispe properties for the
// dimensions, meta's iinf and iloc to find the Exif and XMP items, and for an
// image sequence (brand avis) the sample tables under moov for the frames.

// box is one ISO-BMFF box: its four-character type, the offset of its
// payload and the offset past its end.
type box struct {
	typ          string
	payload, end int
}

// boxes lists the boxes in b[from:to].
func boxes(b []byte, from, to int) ([]box, error) {
	var out []box
	for p := from; p < to; {
		if to-p < 8 {
			return nil, malformed("avif: box header past the end")
		}
		size := uint64(binary.BigEndian.Uint32(b[p:]))
		hdr := 8
		switch size {
		case 1:
			if to-p < 16 {
				return nil, malformed("avif: large box header past the end")
			}
			size = binary.BigEndian.Uint64(b[p+8:])
			hdr = 16
		case 0:
			size = uint64(to - p)
		}
		if size < uint64(hdr) || size > uint64(to-p) {
			return nil, malformed("avif: box size %d", size)
		}
		out = append(out, box{typ: string(b[p+4 : p+8]), payload: p + hdr, end: p + int(size)})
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
		return nil, malformed("avif: short %q box", x.typ)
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

// walkAVIF reads b's dimensions and frames and returns a copy of b with the
// payload of every Exif item and XMP item (a mime item of type
// application/rdf+xml) overwritten with zeros in place. Nothing moves, so
// every offset in the file stays right; a reader finds the items still
// declared, holding nothing.
//
// The dimensions are the largest width and the largest height of any ispe
// property in the file: the primary item's for a plain picture, the whole
// canvas for a grid. Taking the largest of each errs toward refusing, never
// toward passing a canvas larger than the bound.
func walkAVIF(b []byte) (avifInfo, []byte, error) {
	top, err := boxes(b, 0, len(b))
	if err != nil {
		return avifInfo{}, nil, err
	}
	meta, ok := findBox(top, "meta")
	if !ok {
		return avifInfo{}, nil, malformed("avif: no meta box")
	}
	metaKids, err := children(b, meta, 4)
	if err != nil {
		return avifInfo{}, nil, err
	}
	info := avifInfo{frames: 1}
	if info.width, info.height, err = avifDimensions(b, metaKids); err != nil {
		return avifInfo{}, nil, err
	}
	if moov, ok := findBox(top, "moov"); ok {
		if info.frames, err = avifSequenceFrames(b, moov); err != nil {
			return avifInfo{}, nil, err
		}
	}
	ids, err := avifMetadataItems(b, metaKids)
	if err != nil {
		return avifInfo{}, nil, err
	}
	out := bytes.Clone(b)
	if len(ids) == 0 {
		return info, out, nil
	}
	if err := zeroAVIFItems(out, metaKids, ids); err != nil {
		return avifInfo{}, nil, err
	}
	return info, out, nil
}

func avifDimensions(b []byte, metaKids []box) (int, int, error) {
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
		pw := uint64(binary.BigEndian.Uint32(b[x.payload+4:]))
		ph := uint64(binary.BigEndian.Uint32(b[x.payload+8:]))
		w, h = max(w, pw), max(h, ph)
	}
	if w == 0 || h == 0 {
		return 0, 0, malformed("avif: no ispe property")
	}
	// Far beyond any bound, still within int on every platform: the caller
	// refuses it as too large rather than reading a wrapped number.
	return int(min(w, 1<<30)), int(min(h, 1<<30)), nil
}

// avifSequenceFrames is the largest sample count of moov's tracks, 0 when
// no track has a sample table the walk reads.
func avifSequenceFrames(b []byte, moov box) (int, error) {
	traks, err := children(b, moov, 0)
	if err != nil {
		return 0, err
	}
	frames := uint64(0)
	for _, trak := range traks {
		if trak.typ != "trak" {
			continue
		}
		x, ok := trak, true
		for _, typ := range []string{"mdia", "minf", "stbl", "stsz"} {
			kids, err := children(b, x, 0)
			if err != nil {
				return 0, err
			}
			if x, ok = findBox(kids, typ); !ok {
				break
			}
		}
		if !ok {
			continue
		}
		if x.end-x.payload < 12 {
			return 0, malformed("avif: short stsz")
		}
		frames = max(frames, uint64(binary.BigEndian.Uint32(b[x.payload+8:])))
	}
	return int(min(frames, 1<<30)), nil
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
		if v < 2 { // versions 0 and 1 declare no item type
			continue
		}
		p := e.payload + 4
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

// zeroAVIFItems overwrites the extents iloc gives for ids with zeros.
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
		idxSize = 0
	}
	count := r.n(2)
	if version == 2 {
		count = r.n(4)
	}
	for i := uint64(0); i < count && r.ok; i++ {
		id := r.n(2)
		if version == 2 {
			id = r.n(4)
		}
		method := uint64(0)
		if version != 0 {
			method = r.n(2) & 0xF
		}
		r.n(2) // data_reference_index
		base := r.n(baseSize)
		extents := r.n(2)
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
