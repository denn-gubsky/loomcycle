package media

// The size a VP8 or VP9 key frame codes (RFC IR ruling R6). A WebM's track
// declares a size of its own, which nothing makes agree with its frames: one
// of 50 KB can declare a thumbnail and play at 16384x8640.
//
// Only the first frame of each block is read. A frame that is no key frame
// can also change the size, and a VP9 block can hold more than one frame;
// finding those takes a decoder, so a file made on purpose can still pass.
// What ordinary encoders write changes size at a key frame.

// codedHeader is how much of a frame its size is read from.
const codedHeader = 10

// codedSize is the size a frame codes, when it is a key frame.
type codedSize struct {
	key  bool
	w, h uint64
}

// vp8Size reads a VP8 frame's header (RFC 6386 §9.1).
func vp8Size(b []byte) (codedSize, error) {
	if len(b) == 0 || b[0]&1 != 0 { // a dropped frame, or an inter frame
		return codedSize{}, nil
	}
	if len(b) < 10 || b[3] != 0x9D || b[4] != 0x01 || b[5] != 0x2A {
		return codedSize{}, malformed("a VP8 key frame")
	}
	// 14 bits each; the two above are a scale the player may ignore.
	return codedSize{key: true, w: uint64(b[6]) | uint64(b[7]&0x3F)<<8, h: uint64(b[8]) | uint64(b[9]&0x3F)<<8}, nil
}

// vp9Size reads a VP9 frame's uncompressed header (VP9 bitstream §6.2).
func vp9Size(b []byte) (codedSize, error) {
	if len(b) == 0 {
		return codedSize{}, nil
	}
	r := bitReader{b: b}
	if r.bits(2) != 2 {
		return codedSize{}, malformed("a VP9 frame")
	}
	profile := r.bits(1) | r.bits(1)<<1
	if profile == 3 {
		r.bits(1)
	}
	if r.bits(1) == 1 || r.bits(1) == 1 { // shows an earlier frame, or an inter frame
		return codedSize{}, nil
	}
	r.bits(2) // show_frame, error_resilient_mode
	if r.bits(24) != 0x498342 {
		return codedSize{}, malformed("a VP9 key frame")
	}
	if profile >= 2 {
		r.bits(1) // bit depth
	}
	const srgb = 7
	switch odd := profile&1 == 1; {
	case r.bits(3) != srgb:
		r.bits(1) // color_range
		if odd {
			r.bits(3) // subsampling, reserved
		}
	case odd:
		r.bits(1)
	default:
		return codedSize{}, malformed("a VP9 key frame's colours")
	}
	w, h := r.bits(16)+1, r.bits(16)+1
	if r.short {
		return codedSize{}, malformed("a VP9 key frame")
	}
	return codedSize{key: true, w: w, h: h}, nil
}

// bitReader reads bits from the top of each byte; short once it ran out.
type bitReader struct {
	b     []byte
	at    int
	short bool
}

func (r *bitReader) bits(n int) uint64 {
	var v uint64
	for range n {
		v <<= 1
		if r.at/8 >= len(r.b) {
			r.short = true
			continue
		}
		v |= uint64(r.b[r.at/8]>>(7-r.at%8)) & 1
		r.at++
	}
	return v
}
