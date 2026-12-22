package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

// memClip is a clip in memory; writes counts what CheckClip wrote.
type memClip struct {
	b      []byte
	writes int
}

func (m *memClip) ReadAt(p []byte, off int64) (int, error) {
	return bytes.NewReader(m.b).ReadAt(p, off)
}

func (m *memClip) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(p)) > int64(len(m.b)) {
		return 0, errors.New("write out of range")
	}
	if len(p) > 0 {
		m.writes++
	}
	return copy(m.b[off:], p), nil
}

var clipLimits = ClipLimits{MaxVideoBytes: 1 << 20, MaxAudioBytes: 1 << 20}

func checkClip(b []byte) (ClipInfo, *memClip, error) {
	m := &memClip{b: bytes.Clone(b)}
	info, err := CheckClip(m, int64(len(b)), clipLimits)
	return info, m, err
}

func sample(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// clipSamples were made with ffmpeg: one second, 64x36, each tagged with
// SECRETPLACE, and where the container has a field for them a position and a
// creation time.
var clipSamples = map[string]ClipInfo{
	"h264-aac.mp4":       {MediaType: TypeMP4, Width: 64, Height: 36, VideoCodec: "avc1", AudioCodec: "mp4a"},
	"hevc-faststart.mp4": {MediaType: TypeMP4, Width: 64, Height: 36, VideoCodec: "hvc1"},
	"av1-opus.mp4":       {MediaType: TypeMP4, Width: 64, Height: 36, VideoCodec: "av01", AudioCodec: "Opus"},
	"aac.m4a":            {MediaType: TypeMP4Audio, AudioCodec: "mp4a"},
	"vp9-opus.webm":      {MediaType: TypeWebM, Width: 64, Height: 36, VideoCodec: "V_VP9", AudioCodec: "A_OPUS"},
	"vp8-vorbis.webm":    {MediaType: TypeWebM, Width: 64, Height: 36, VideoCodec: "V_VP8", AudioCodec: "A_VORBIS"},
	"tags.opus":          {MediaType: TypeOgg, AudioCodec: "opus"},
	"tags.mp3":           {MediaType: TypeMP3, AudioCodec: "mp3"},
	"list.wav":           {MediaType: TypeWAV, AudioCodec: "pcm"},
}

func TestCheckClip_ReadsAndStripsEveryContainer(t *testing.T) {
	// 2026-05-05T10:00:00Z in an MP4's seconds since 1904.
	created := binary.BigEndian.AppendUint32(nil, uint32(1777975200+2082844800))
	if b := sample(t, "h264-aac.mp4"); !bytes.Contains(b, created) {
		t.Fatal("the sample does not hold its creation time")
	}
	for name, want := range clipSamples {
		t.Run(name, func(t *testing.T) {
			b := sample(t, name)
			if !bytes.Contains(b, []byte("SECRETPLACE")) {
				t.Fatal("the sample holds no tag")
			}
			got, m, err := checkClip(b)
			if err != nil {
				t.Fatal(err)
			}
			if got.DurationMS < 990 || got.DurationMS > 1100 {
				t.Errorf("duration %d ms, want about 1000", got.DurationMS)
			}
			got.DurationMS = 0
			if got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}
			for _, left := range []string{"SECRETPLACE", "+50.4501", string(created)} {
				if bytes.Contains(m.b, []byte(left)) {
					t.Errorf("%q is still in the file", left)
				}
			}
			// What was stripped passes again and says the same.
			again, _, err := checkClip(m.b)
			if err != nil {
				t.Fatalf("the stripped file: %v", err)
			}
			if again.DurationMS = 0; again != want {
				t.Errorf("the stripped file reads %+v", again)
			}
		})
	}
}

// A player skips a tag but reports zeros in its place as damaged sound.
func TestCheckClip_MP3TagsStayEmptyTags(t *testing.T) {
	b := sample(t, "tags.mp3")
	ape := make([]byte, 96) // header, 32 bytes of items, footer
	copy(ape[32:], "SECRETPLACE")
	for _, at := range []int{0, 64} {
		copy(ape[at:], "APETAGEX")
		binary.LittleEndian.PutUint32(ape[at+8:], 2000)
		binary.LittleEndian.PutUint32(ape[at+12:], 64)
		binary.LittleEndian.PutUint32(ape[at+16:], 1)
	}
	ape[23], ape[64+23] = 0xA0, 0x80
	cut := len(b) - 128
	b = append(append(bytes.Clone(b[:cut]), ape...), b[cut:]...)
	_, m, err := checkClip(b)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(m.b, []byte("SECRETPLACE")) {
		t.Error("a tag's text is still in the file")
	}
	if !bytes.Equal(m.b[6:10], b[6:10]) || string(m.b[:3]) != "ID3" {
		t.Error("the ID3v2 tag changed its length")
	}
	for _, at := range []int{cut, cut + 64} {
		if h := m.b[at:]; string(h[:8]) != "APETAGEX" || h[12] != 64 || h[16] != 0 || h[23] != b[at+23] {
			t.Errorf("the APE tag at %d reads % x", at, h[:32])
		}
	}
	if string(m.b[len(m.b)-128:len(m.b)-125]) != "TAG" {
		t.Error("the ID3v1 tag is gone")
	}
}

func TestCheckClip_RefusesByWhatItIs(t *testing.T) {
	swap := func(name, from, to string) []byte {
		b := sample(t, name)
		if !bytes.Contains(b, []byte(from)) {
			t.Fatalf("%s holds no %q", name, from)
		}
		return bytes.Replace(b, []byte(from), []byte(to), 1)
	}
	mp4 := sample(t, "h264-aac.mp4")
	box := func(typ, body string) []byte {
		return append(binary.BigEndian.AppendUint32(nil, uint32(8+len(body))), typ+body...)
	}
	noLength := bytes.Clone(sample(t, "vp9-opus.webm"))
	i := bytes.Index(noLength, []byte{0x44, 0x89, 0x88})
	clear(noLength[i+3 : i+11])
	live := bytes.Clone(sample(t, "vp9-opus.webm"))
	i = bytes.Index(live, []byte{0x18, 0x53, 0x80, 0x67})
	copy(live[i+4:], "\x01\xFF\xFF\xFF\xFF\xFF\xFF\xFF")
	// The decoder configuration of an esds box: tag, length, object type.
	mp3In := bytes.Clone(mp4)
	i = bytes.Index(mp3In, []byte("\x04\x80\x80\x80")) + 5
	if mp3In[i] != 0x40 {
		t.Fatalf("object type %x where AAC was expected", mp3In[i])
	}
	mp3In[i] = 0x6B
	flac := append([]byte("fLaC"), make([]byte, 64)...)
	for name, c := range map[string]struct {
		b    []byte
		code error
	}{
		"empty":                    {nil, ErrTooLarge},
		"flac":                     {flac, ErrTypeRefused},
		"quicktime":                {swap("h264-aac.mp4", "ftypisom", "ftypqt  "), ErrTypeRefused},
		"picture":                  {sample(t, "seq.avif"), ErrTypeRefused},
		"codec in mp4":             {swap("h264-aac.mp4", "avc1\x00", "mp4v\x00"), ErrTypeRefused},
		"timed metadata track":     {swap("h264-aac.mp4", "soun", "meta"), ErrTypeRefused},
		"mp3 in mp4":               {mp3In, ErrTypeRefused},
		"samples in another file":  {swap("h264-aac.mp4", "url \x00\x00\x00\x01", "url \x00\x00\x00\x00"), ErrTypeRefused},
		"fragmented":               {append(bytes.Clone(mp4), box("moof", "")...), ErrTypeRefused},
		"second moov":              {append(bytes.Clone(mp4), box("moov", "")...), ErrMalformed},
		"items in mdat":            {append(bytes.Clone(mp4), box("meta", "\x00\x00\x00\x00\x00\x00\x00\x08iloc")...), ErrMalformed},
		"truncated mp4":            {mp4[:len(mp4)-40], ErrMalformed},
		"matroska":                 {swap("vp9-opus.webm", "\x42\x82\x84webm", "\x42\x82\x84mkv\x00"), ErrTypeRefused},
		"codec in webm":            {swap("vp9-opus.webm", "V_VP9", "V_XXX"), ErrTypeRefused},
		"webm without a length":    {noLength, ErrDuration},
		"live webm":                {live, ErrTypeRefused},
		"truncated webm":           {sample(t, "vp9-opus.webm")[:3000], ErrMalformed},
		"ogg of something else":    {swap("tags.opus", "OpusHead", "\x01vorbis\x00"), ErrTypeRefused},
		"bytes among mp3 frames":   {append(sample(t, "tags.mp3"), "GPS+50.4501"...), ErrMalformed},
		"compressed wav":           {swap("list.wav", "fmt \x10\x00\x00\x00\x01", "fmt \x10\x00\x00\x00\x55"), ErrTypeRefused},
		"wav lying about its rate": {swap("list.wav", "\x80\x3e\x00\x00", "\x01\x00\x00\x00"), ErrMalformed},
	} {
		t.Run(name, func(t *testing.T) {
			_, m, err := checkClip(c.b)
			if !errors.Is(err, c.code) {
				t.Fatalf("got %v, want %v", err, c.code)
			}
			if m.writes != 0 {
				t.Errorf("a refused file was written %d times", m.writes)
			}
		})
	}
}

func TestCheckClip_HoldsEachKindToItsOwnBound(t *testing.T) {
	for name, lim := range map[string]ClipLimits{
		"h264-aac.mp4": {MaxVideoBytes: 100, MaxAudioBytes: 1 << 20},
		"aac.m4a":      {MaxVideoBytes: 1 << 20, MaxAudioBytes: 100},
	} {
		b := sample(t, name)
		if _, err := CheckClip(&memClip{b: b}, int64(len(b)), lim); !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s over its own bound: %v", name, err)
		}
	}
	// The canvas: the sample entry says 64x36.
	b := bytes.Replace(sample(t, "h264-aac.mp4"), []byte{0, 64, 0, 36, 0, 72}, []byte{0x20, 1, 0, 36, 0, 72}, 1)
	if _, _, err := checkClip(b); !errors.Is(err, ErrDimensions) {
		t.Errorf("a canvas 8193 wide: %v", err)
	}
}

type failingClip struct{ memClip }

func (*failingClip) ReadAt([]byte, int64) (int, error) { return 0, io.ErrClosedPipe }

// A store that fails is not the file's fault.
func TestCheckClip_AStorageErrorIsNotARefusal(t *testing.T) {
	if _, err := CheckClip(&failingClip{}, 100, clipLimits); !errors.Is(err, io.ErrClosedPipe) || Code(err) != "" {
		t.Errorf("got %v (code %q)", err, Code(err))
	}
}

func TestCheckCaptions(t *testing.T) {
	for in, want := range map[string]error{
		"WEBVTT\n\n00:00.000 --> 00:01.000\nпривіт\n": nil,
		"\xEF\xBB\xBFWEBVTT - title\r\n":              nil,
		"WEBVTT":                                      nil,
		"WEBVTTX\n":                                   ErrTypeRefused,
		"1\n00:00:00,000 --> 00:00:01,000\nhi\n":      ErrTypeRefused,
		"":                                            ErrTypeRefused,
		"WEBVTT\n\xff":                                ErrMalformed,
		"WEBVTT\n" + strings.Repeat("a", MaxCaptions): ErrTooLarge,
	} {
		if err := CheckCaptions([]byte(in)); !errors.Is(err, want) {
			t.Errorf("%.30q: %v, want %v", in, err, want)
		}
	}
}

// A player drops a page whose checksum is wrong. ffmpeg's own first page
// proves the sum, and every page of a stripped file must keep it.
func TestCheckClip_OggPagesKeepTheirChecksums(t *testing.T) {
	_, m, err := checkClip(sample(t, "tags.opus"))
	if err != nil {
		t.Fatal(err)
	}
	s := &clip{f: m, size: int64(len(m.b))}
	pages := 0
	for off := int64(0); off < s.size; pages++ {
		p, err := s.oggPageAt(off)
		if err != nil {
			t.Fatal(err)
		}
		want := binary.LittleEndian.Uint32(p.b[22:])
		clear(p.b[22:26])
		if got := oggCRC(p.b); got != want {
			t.Errorf("page %d: checksum %08x, holds %08x", pages, got, want)
		}
		off += int64(len(p.b))
	}
	if pages < 3 {
		t.Errorf("%d pages", pages)
	}
}

func TestSetDuration_RoundsUp(t *testing.T) {
	var s clip
	if err := s.setDuration(48001, 48000); err != nil || s.info.DurationMS != 1001 {
		t.Errorf("%d ms %v, want 1001", s.info.DurationMS, err)
	}
}
