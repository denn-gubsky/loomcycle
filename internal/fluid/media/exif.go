package media

import (
	"bytes"
	"encoding/binary"
)

// Stripping a photo's Exif drops its Orientation tag with its location, and
// a browser draws a picture by that tag (image-orientation: from-image), so
// a portrait photo from a phone would show on its side. The tag alone says
// nothing about the photo's owner: the strip writes it back, in an Exif of
// that one entry, when it was other than 1 (as stored).

// exifOrientation is the Orientation (0x0112) of the TIFF at b, which may
// open with the "Exif\0\0" header, or 0 when it has none, it is 1, or the
// TIFF cannot be read: only 2 to 8 need writing back.
func exifOrientation(b []byte) int {
	b = bytes.TrimPrefix(b, []byte("Exif\x00\x00"))
	if len(b) < 8 {
		return 0
	}
	var bo binary.ByteOrder
	switch string(b[:4]) {
	case "MM\x00*":
		bo = binary.BigEndian
	case "II*\x00":
		bo = binary.LittleEndian
	default:
		return 0
	}
	ifd := uint64(bo.Uint32(b[4:]))
	if ifd > uint64(len(b)-2) {
		return 0
	}
	n := uint64(bo.Uint16(b[ifd:]))
	if n > (uint64(len(b))-ifd-2)/12 {
		return 0
	}
	for i := uint64(0); i < n; i++ {
		e := b[ifd+2+12*i:]
		if bo.Uint16(e) != 0x0112 || bo.Uint16(e[2:]) != 3 || bo.Uint32(e[4:]) != 1 {
			continue
		}
		if o := int(bo.Uint16(e[8:])); o >= 2 && o <= 8 {
			return o
		}
		return 0
	}
	return 0
}

// orientationTIFF is a big-endian TIFF whose IFD0 holds Orientation o and
// nothing else.
func orientationTIFF(o int) []byte {
	out := []byte("MM\x00*\x00\x00\x00\x08") // header, IFD0 at 8
	out = append(out, 0, 1)                  // one entry
	out = append(out, 0x01, 0x12, 0, 3, 0, 0, 0, 1, 0, byte(o), 0, 0)
	return append(out, 0, 0, 0, 0) // no next IFD
}
