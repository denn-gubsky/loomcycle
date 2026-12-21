package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"strings"
)

// walkPNG walks b's chunks, counts an APNG's frames and returns b without
// its eXIf chunk and its metadata text chunks: XMP, and ImageMagick's "Raw
// profile type" chunks that carry Exif, XMP and IPTC. Chunks are dropped
// whole, so every kept chunk keeps its CRC; an eXIf whose Orientation is
// not 1 is replaced by one holding Orientation alone. Bytes after IEND are
// dropped.
//
// An APNG declares its frames in acTL and gives each one an fcTL; a browser
// plays the fcTL frames, so acTL alone is not trusted: the two must agree,
// and the walk stops at the fcTL past the bound.
func walkPNG(b []byte, lim Limits) (int, []byte, error) {
	out := make([]byte, 0, len(b))
	out = append(out, b[:8]...)
	frames, controls, animated := 1, 0, false
	for p := 8; ; {
		if len(b)-p < 12 {
			return 0, nil, malformed("png: chunk past the end")
		}
		n := uint64(binary.BigEndian.Uint32(b[p:]))
		if n > uint64(len(b)-p-12) {
			return 0, nil, malformed("png: chunk length %d past the end", n)
		}
		typ := string(b[p+4 : p+8])
		data := b[p+8 : p+8+int(n)]
		end := p + 12 + int(n)
		keep := true
		switch typ {
		case "acTL":
			if n < 8 {
				return 0, nil, malformed("png: short acTL")
			}
			n := uint64(binary.BigEndian.Uint32(data))
			if n == 0 {
				return 0, nil, malformed("png: acTL with no frames")
			}
			if n > uint64(lim.MaxFrames) {
				return 0, nil, fmt.Errorf("%w: %d frames, at most %d", ErrFrames, n, lim.MaxFrames)
			}
			frames, animated = int(n), true
		case "fcTL":
			controls++
			if controls > lim.MaxFrames {
				return 0, nil, fmt.Errorf("%w: more than %d frames", ErrFrames, lim.MaxFrames)
			}
		case "eXIf":
			keep = false
			if o := exifOrientation(data); o != 0 {
				out = append(out, pngChunk("eXIf", orientationTIFF(o))...)
			}
		case "tEXt", "zTXt", "iTXt":
			keep = !metadataKeyword(data)
		}
		if keep {
			out = append(out, b[p:end]...)
		}
		p = end
		if typ == "IEND" {
			if animated && controls != frames {
				return 0, nil, malformed("png: acTL declares %d frames, %d fcTL found", frames, controls)
			}
			return frames, out, nil
		}
	}
}

// metadataKeyword reports whether a PNG text chunk's keyword names
// metadata: XMP, or an ImageMagick raw profile (exif, xmp, iptc, APP1...).
func metadataKeyword(data []byte) bool {
	if bytes.HasPrefix(data, []byte("XML:com.adobe.xmp\x00")) {
		return true
	}
	const raw = "raw profile type "
	return len(data) >= len(raw) && strings.EqualFold(string(data[:len(raw)]), raw)
}

// pngChunk is one PNG chunk with its CRC.
func pngChunk(typ string, data []byte) []byte {
	out := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
	out = append(out, typ...)
	out = append(out, data...)
	crc := crc32.NewIEEE()
	crc.Write([]byte(typ))
	crc.Write(data)
	return binary.BigEndian.AppendUint32(out, crc.Sum32())
}

// jpegDropped are the segments stripJPEG drops, by marker and opening:
// Exif, XMP and XMP's extensions (APP1), MPF, which indexes the secondary
// images glued after the picture (APP2), and Photoshop's IRB (APP13), which
// carries IPTC and copies of Exif and XMP.
var jpegDropped = []struct {
	marker byte
	prefix string
}{
	{0xE1, "Exif\x00"},
	{0xE1, "http://ns.adobe.com/xap/1.0/\x00"},
	{0xE1, "http://ns.adobe.com/xmp/extension/\x00"},
	{0xE2, "MPF\x00"},
	{0xED, "Photoshop 3.0\x00"},
}

func jpegDropsSegment(m byte, data []byte) bool {
	for _, d := range jpegDropped {
		if d.marker == m && bytes.HasPrefix(data, []byte(d.prefix)) {
			return true
		}
	}
	return false
}

// stripJPEG returns b without the segments jpegDropped names, wherever they
// are (between scans too), and without anything after the first EOI: a
// motion photo's video, an MPF secondary image or a glued JPEG each carry
// their own metadata. Every other segment and all entropy-coded data are
// kept as they are. When the dropped Exif held an Orientation other than 1,
// an Exif of Orientation alone goes back right after SOI, or after the
// JFIF APP0 when that is the first segment, so JFIF stays first.
func stripJPEG(b []byte) ([]byte, error) {
	out := make([]byte, 0, len(b))
	out = append(out, 0xFF, 0xD8)
	p, insertAt, orientation, first := 2, 2, 0, true
	for {
		if p >= len(b) || b[p] != 0xFF {
			return nil, malformed("jpeg: no marker at %d", p)
		}
		for p < len(b) && b[p] == 0xFF { // fill bytes before a marker
			p++
		}
		if p >= len(b) {
			return nil, malformed("jpeg: ends in fill bytes")
		}
		m := b[p]
		p++
		if m == 0xD9 { // EOI: the picture ends; whatever follows is dropped
			out = append(out, 0xFF, 0xD9)
			break
		}
		if m >= 0xD0 && m <= 0xD7 || m == 0x01 { // markers without a length
			out = append(out, 0xFF, m)
			continue
		}
		if len(b)-p < 2 {
			return nil, malformed("jpeg: segment length past the end")
		}
		n := int(binary.BigEndian.Uint16(b[p:]))
		if n < 2 || n > len(b)-p {
			return nil, malformed("jpeg: segment length %d", n)
		}
		seg := b[p : p+n]
		p += n
		if jpegDropsSegment(m, seg[2:]) {
			if m == 0xE1 && bytes.HasPrefix(seg[2:], []byte("Exif\x00")) {
				if o := exifOrientation(seg[2:]); o != 0 {
					orientation = o
				}
			}
			first = false
			continue
		}
		out = append(out, 0xFF, m)
		out = append(out, seg...)
		if first && m == 0xE0 && bytes.HasPrefix(seg[2:], []byte("JFIF\x00")) {
			insertAt = len(out)
		}
		first = false
		if m == 0xDA { // start of scan: entropy-coded data up to the next marker
			q, err := jpegScanEnd(b, p)
			if err != nil {
				return nil, err
			}
			out = append(out, b[p:q]...)
			p = q
		}
	}
	if orientation == 0 {
		return out, nil
	}
	exif := []byte{0xFF, 0xE1}
	data := append([]byte("Exif\x00\x00"), orientationTIFF(orientation)...)
	exif = binary.BigEndian.AppendUint16(exif, uint16(len(data)+2))
	exif = append(exif, data...)
	return append(append(append([]byte{}, out[:insertAt]...), exif...), out[insertAt:]...), nil
}

// jpegScanEnd is the offset of the marker that ends the entropy-coded data
// at p: an FF followed by neither a stuffed 00, a restart marker (D0-D7,
// part of the scan) nor another FF (a fill byte).
func jpegScanEnd(b []byte, p int) (int, error) {
	for q := p; q+1 < len(b); q++ {
		if b[q] != 0xFF {
			continue
		}
		c := b[q+1]
		if c == 0x00 || c == 0xFF || c >= 0xD0 && c <= 0xD7 {
			continue
		}
		return q, nil
	}
	return 0, malformed("jpeg: scan without an end")
}

// walkGIF walks b's blocks, counts its frames (image descriptors) and returns
// b without its XMP application extension. It refuses a frame larger than
// the dimension bounds and stops at the frame past the bound, so a file of
// many tiny frames is refused without walking it all. Bytes after the
// trailer are dropped.
func walkGIF(b []byte, lim Limits) (int, []byte, error) {
	const lsd = 13 // header and logical screen descriptor
	if len(b) < lsd {
		return 0, nil, malformed("gif: short header")
	}
	p := lsd
	if b[10]&0x80 != 0 {
		p += 3 << ((b[10] & 7) + 1)
	}
	if p > len(b) {
		return 0, nil, malformed("gif: color table past the end")
	}
	out := make([]byte, 0, len(b))
	out = append(out, b[:p]...)
	frames := 0
	for {
		if p >= len(b) {
			return 0, nil, malformed("gif: no trailer")
		}
		start := p
		switch b[p] {
		case 0x3B: // trailer
			if frames == 0 {
				return 0, nil, malformed("gif: no picture")
			}
			return frames, append(out, 0x3B), nil
		case 0x2C: // image descriptor
			if len(b)-p < 11 {
				return 0, nil, malformed("gif: short image descriptor")
			}
			w := int(binary.LittleEndian.Uint16(b[p+5:]))
			h := int(binary.LittleEndian.Uint16(b[p+7:]))
			flags := b[p+9]
			p += 10
			if flags&0x80 != 0 {
				p += 3 << ((flags & 7) + 1)
			}
			p++ // LZW minimum code size
			var err error
			if p, err = skipGIFSubBlocks(b, p); err != nil {
				return 0, nil, err
			}
			frames++
			if frames > lim.MaxFrames {
				return 0, nil, fmt.Errorf("%w: more than %d frames", ErrFrames, lim.MaxFrames)
			}
			if w > lim.MaxWidth || h > lim.MaxHeight || int64(w)*int64(h) > lim.MaxPixels {
				return 0, nil, fmt.Errorf("%w: a %dx%d frame", ErrDimensions, w, h)
			}
			out = append(out, b[start:p]...)
		case 0x21: // extension
			if len(b)-p < 2 {
				return 0, nil, malformed("gif: short extension")
			}
			p += 2
			// XMP rides in an application extension whose raw packet ends
			// in a "magic trailer" that reads as sub-blocks, so the plain
			// sub-block walk passes over it.
			xmp := b[start+1] == 0xFF && len(b)-p >= 12 && b[p] == 11 && string(b[p+1:p+12]) == "XMP DataXMP"
			var err error
			if p, err = skipGIFSubBlocks(b, p); err != nil {
				return 0, nil, err
			}
			if !xmp {
				out = append(out, b[start:p]...)
			}
		default:
			return 0, nil, malformed("gif: unknown block 0x%02x", b[p])
		}
	}
}

// skipGIFSubBlocks returns the offset past the sub-blocks at p and their
// zero-length terminator.
func skipGIFSubBlocks(b []byte, p int) (int, error) {
	for {
		if p >= len(b) {
			return 0, malformed("gif: sub-blocks past the end")
		}
		n := int(b[p])
		p++
		if n == 0 {
			return p, nil
		}
		if n > len(b)-p {
			return 0, malformed("gif: sub-block past the end")
		}
		p += n
	}
}

// VP8X flag bits that announce metadata chunks.
const (
	vp8xXMP  = 1 << 2
	vp8xExif = 1 << 3
)

// walkWebP walks b's RIFF chunks, counts an animation's frames (ANMF) and
// returns b without its EXIF and XMP chunks, the VP8X flags announcing them
// cleared and the RIFF size fixed; an EXIF whose Orientation is not 1 is
// replaced by one holding Orientation alone, its flag kept. Bytes after the
// RIFF chunk are dropped.
//
// Not handled: EXIF or XMP inside an ANMF frame's payload, or after a second
// VP8X. Neither is in the container spec and no browser reads them.
func walkWebP(b []byte) (int, []byte, error) {
	riff := uint64(binary.LittleEndian.Uint32(b[4:]))
	if riff < 4 || riff > uint64(len(b)-8) {
		return 0, nil, malformed("webp: RIFF size %d", riff)
	}
	end := 8 + int(riff)
	out := make([]byte, 0, end)
	out = append(out, b[:12]...)
	frames, flagsAt, keptExif := 0, -1, false
	for p := 12; p < end; {
		if end-p < 8 {
			return 0, nil, malformed("webp: chunk header past the end")
		}
		fcc := string(b[p : p+4])
		n := uint64(binary.LittleEndian.Uint32(b[p+4:]))
		if n > uint64(end-p-8) {
			return 0, nil, malformed("webp: %q chunk past the end", fcc)
		}
		next := p + 8 + int(n)
		if n%2 == 1 && next < end { // chunks are padded to an even size
			next++
		}
		keep := true
		switch fcc {
		case "EXIF":
			keep = false
			if o := exifOrientation(b[p+8 : p+8+int(n)]); o != 0 && !keptExif {
				out = append(out, "EXIF"...)
				out = binary.LittleEndian.AppendUint32(out, uint32(len(orientationTIFF(o))))
				out = append(out, orientationTIFF(o)...) // 26 bytes: no padding
				keptExif = true
			}
		case "XMP ":
			keep = false
		case "ANMF":
			frames++
		case "VP8X":
			if n < 1 {
				return 0, nil, malformed("webp: empty VP8X")
			}
			flagsAt = len(out) + 8
		}
		if keep {
			out = append(out, b[p:next]...)
		}
		p = next
	}
	if flagsAt >= 0 {
		out[flagsAt] &^= vp8xXMP
		if !keptExif {
			out[flagsAt] &^= vp8xExif
		}
	}
	binary.LittleEndian.PutUint32(out[4:], uint32(len(out)-8))
	if frames == 0 {
		frames = 1
	}
	return frames, out, nil
}
