package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"testing"
	"time"
)

func TestCheckSound_TakesShortSoundsEveryBrowserDecodes(t *testing.T) {
	for name, want := range map[string]error{
		"tags.mp3": nil, "tags.opus": nil, "list.wav": nil, "aac.m4a": nil,
		"h264-aac.mp4": ErrTypeRefused, "vp9-opus.webm": ErrTypeRefused, "plain.webp": ErrTypeRefused,
	} {
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		info, err := CheckSound(b, 10*time.Second)
		if !errors.Is(err, want) || want == nil && info.DurationMS <= 0 {
			t.Errorf("%s: %+v, %v; want %v", name, info, err, want)
		}
		if want != nil {
			continue
		}
		if _, err := CheckSound(b, time.Duration(info.DurationMS-1)*time.Millisecond); !errors.Is(err, ErrDuration) {
			t.Errorf("%s: a sound past the longest gave %v", name, err)
		}
	}
}

// A page decodes a sound whole, so what the file says of its length does not
// count: the packets in it do.
func TestCheckSound_CountsTheLengthFromTheSound(t *testing.T) {
	page := func(seq uint32, flags byte, granule uint64, packets ...[]byte) []byte {
		b := append([]byte("OggS"), 0, flags)
		b = binary.LittleEndian.AppendUint64(b, granule)
		b = binary.LittleEndian.AppendUint32(b, 7)
		b = binary.LittleEndian.AppendUint32(b, seq)
		b = append(b, 0, 0, 0, 0, byte(len(packets)))
		for _, p := range packets {
			b = append(b, byte(len(p)))
		}
		for _, p := range packets {
			b = append(b, p...)
		}
		binary.LittleEndian.PutUint32(b[22:], oggCRC(b))
		return b
	}
	// Every page says that the sound is one second long.
	opus := func(packets int, packet ...byte) []byte {
		b := page(0, oggFirst, 0, []byte("OpusHead\x01\x01\x00\x00\x80\xbb\x00\x00\x00\x00\x00"))
		b = append(b, page(1, 0, 0, append([]byte("OpusTags"), make([]byte, 8)...))...)
		list := make([][]byte, packets)
		for i := range list {
			list[i] = packet
		}
		return append(b, page(2, oggLast, 48000, list...)...)
	}
	m4a, err := os.ReadFile("testdata/aac.m4a")
	if err != nil {
		t.Fatal(err)
	}
	at := func(b []byte, typ string) int {
		i := bytes.Index(b, []byte(typ))
		if i < 0 {
			t.Fatalf("the file has no %s", typ)
		}
		return i + 4
	}
	// The decoder's configuration, 5 bits of type and 4 of rate, follows a
	// descriptor's tag and its length in four bytes.
	slow := bytes.Clone(m4a)
	config := at(slow, "esds")
	config += bytes.Index(slow[config:], []byte{5, 0x80, 0x80, 0x80}) + 5
	slow[config], slow[config+1] = slow[config]&^7|6, slow[config+1]&0x7f // 7350 a second
	edited := bytes.Clone(m4a)
	binary.BigEndian.PutUint32(edited[at(edited, "elst")+8:], 1<<20)
	other := bytes.Clone(m4a)
	other[config] = other[config]&7 | 1<<3 // AAC Main

	for name, c := range map[string]struct {
		b    []byte
		want error
	}{
		"50 packets of 20 ms":            {opus(50, 0x98), nil},
		"255 packets of 120 ms":          {opus(255, 0x19), ErrDuration},
		"packets of many frames":         {opus(255, 0x1b, 6), ErrDuration},
		"packets of nothing":             {opus(255), ErrDuration},
		"an M4A":                         {bytes.Clone(m4a), nil},
		"an M4A that decodes slower":     {slow, ErrDuration},
		"an M4A that plays itself again": {edited, ErrDuration},
		"an M4A of an AAC not counted":   {other, ErrDuration},
	} {
		if info, err := CheckSound(c.b, 2*time.Second); !errors.Is(err, c.want) {
			t.Errorf("%s: %+v, %v; want %v", name, info, err, c.want)
		}
	}
}

func TestOpusPacketSamples(t *testing.T) {
	for _, c := range []struct {
		packet []byte
		want   uint64
	}{
		{[]byte{0 << 3}, 480}, {[]byte{3 << 3}, 2880}, {[]byte{11<<3 | 1}, 5760}, {[]byte{12 << 3}, 480}, {[]byte{15 << 3}, 960},
		{[]byte{16 << 3}, 120}, {[]byte{31<<3 | 2}, 1920}, {[]byte{19<<3 | 3, 0x80 | 5}, 4800}, {[]byte{3}, 5760}, {nil, 5760},
	} {
		if got := opusPacketSamples(c.packet); got != c.want {
			t.Errorf("% x: %d samples, want %d", c.packet, got, c.want)
		}
	}
}
