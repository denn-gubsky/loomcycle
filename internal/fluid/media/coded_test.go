package media

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"testing"
)

// The openings of key frames libvpx wrote, one of each VP9 profile.
var keyFrames = []struct {
	name, frame string
	size        func([]byte) (codedSize, error)
	w, h        uint64
}{
	{"vp8", "7017009d012a40002400", vp8Size, 64, 36},
	{"vp9 profile 0", "824983420003f0023610", vp9Size, 64, 36},
	{"vp9 profile 1", "a2498342000082004ac0", vp9Size, 66, 38},
	{"vp9 profile 1, rgb", "a2498342e00410025608", vp9Size, 66, 38},
	{"vp9 profile 2", "92498342000208012b03", vp9Size, 66, 38},
	{"vp9 profile 3", "b124c1a10000208012b0", vp9Size, 66, 38},
}

func TestCodedSize_ReadsAKeyFrame(t *testing.T) {
	for _, c := range keyFrames {
		b, err := hex.DecodeString(c.frame)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := c.size(b); err != nil || got != (codedSize{key: true, w: c.w, h: c.h}) {
			t.Errorf("%s: %+v %v, want %dx%d", c.name, got, err, c.w, c.h)
		}
		for n := range 9 { // profile 0 says its size in nine bytes
			if got, err := c.size(b[:n]); got.key || n > 5 && !errors.Is(err, ErrMalformed) {
				t.Errorf("%s cut to %d bytes: %+v %v", c.name, n, got, err)
			}
		}
	}
	for name, c := range map[string]struct {
		size  func([]byte) (codedSize, error)
		frame []byte
	}{"vp8 inter": {vp8Size, []byte{0x71}}, "vp9 inter": {vp9Size, []byte{0x84}}, "vp9 repeat": {vp9Size, []byte{0x88}}, "vp8 dropped": {vp8Size, nil}, "vp9 dropped": {vp9Size, nil}} {
		if got, err := c.size(c.frame); err != nil || got.key {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
}

// The size a key frame codes is held to the bound the declared one is, in
// any block of the file and in its alpha channel; and a track must have one.
func TestCheckClip_HoldsAWebMToTheSizeItCodes(t *testing.T) {
	vp9, vp8 := sample(t, "vp9-opus.webm"), sample(t, "vp8-vorbis.webm")
	// 16384x8640, over the bound: profile 0, four bits of colours, 16 each.
	size := uint64(16383)<<16 | 8639
	big9 := append([]byte{0x82, 0x49, 0x83, 0x42}, binary.BigEndian.AppendUint64(nil, size<<28)[:5]...)
	if got, err := vp9Size(append(big9, 0)); err != nil || got.w != 16384 || got.h != 8640 {
		t.Fatalf("the test's frame codes %+v %v", got, err)
	}
	big8 := []byte{0x70, 0x17, 0x00, 0x9D, 0x01, 0x2A, 0xFF, 0x3F, 0x24, 0x00}
	simple := func(frame []byte) []byte { return el("\xA3", append([]byte{0x81, 0, 0, 0x80}, frame...)...) }
	first := func(b []byte, sync string, frame []byte) []byte {
		i := bytes.Index(b, []byte(sync))
		out := bytes.Clone(b)
		copy(out[i-bytes.Index(frame, []byte(sync)):], frame)
		return out
	}
	// The track's colours give way to an alpha channel.
	alpha := bytes.Replace(vp9, []byte("\x55\xB0\x88\x55\xB1\x81\x00\x55\xB9\x81\x02"), []byte("\x53\xC0\x81\x01\xEC\x85\x00\x00\x00\x00\x00"), 1)
	additions := el("\xA0", append(el("\xA1", 0x81, 0, 0, 0, 0x84), el("\x75\xA1", el("\xA6", el("\xA5", big9...)...)...)...)...)
	for name, c := range map[string]struct {
		b    []byte
		want error
	}{
		"vp9, its first frame":    {first(vp9, "\x49\x83\x42", big9), ErrDimensions},
		"vp8, its first frame":    {first(vp8, "\x9D\x01\x2A", big8), ErrDimensions},
		"vp9, a later frame":      {inside(t, vp9, cluster, simple(big9)), ErrDimensions},
		"vp8, a later frame":      {inside(t, vp8, cluster, simple(big8)), ErrDimensions},
		"laced frames":            {inside(t, vp9, cluster, el("\xA3", 0x81, 0, 0, 0x02, 0x84)), ErrMalformed},
		"an alpha channel's":      {inside(t, alpha, cluster, additions), ErrDimensions},
		"no key frame":            {first(vp9, "\x49\x83\x42", []byte{0x86, 0x49, 0x83, 0x42}), ErrMalformed},
		"not a frame of the kind": {inside(t, vp9, cluster, simple([]byte{0x01})), ErrMalformed},
	} {
		if _, m, err := checkClip(c.b); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		} else if m.writes != 0 {
			t.Errorf("%s: a refused file was written", name)
		}
	}
}
