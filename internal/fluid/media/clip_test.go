package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"math/bits"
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
	"h264-aac.mp4": {MediaType: TypeMP4, Width: 64, Height: 36, VideoCodec: "avc1", AudioCodec: "mp4a"},
	// Written in fragments and joined: its first moov lies in the mdat.
	"hybrid.mp4": {MediaType: TypeMP4, Width: 64, Height: 36, VideoCodec: "avc1", AudioCodec: "mp4a"},
	// Filmed upright: a quarter turn in the track's matrix.
	"rotated.mp4":        {MediaType: TypeMP4, Width: 36, Height: 64, VideoCodec: "avc1", AudioCodec: "mp4a"},
	"hevc-faststart.mp4": {MediaType: TypeMP4, Width: 64, Height: 36, VideoCodec: "hvc1"},
	"av1-opus.mp4":       {MediaType: TypeMP4, Width: 64, Height: 36, VideoCodec: "av01", AudioCodec: "Opus"},
	"aac.m4a":            {MediaType: TypeMP4Audio, AudioCodec: "mp4a"},
	"vp9-opus.webm":      {MediaType: TypeWebM, Width: 64, Height: 36, VideoCodec: "V_VP9", AudioCodec: "A_OPUS"},
	"rotated.webm":       {MediaType: TypeWebM, Width: 36, Height: 64, VideoCodec: "V_VP9", AudioCodec: "A_OPUS"},
	"vp8-vorbis.webm":    {MediaType: TypeWebM, Width: 64, Height: 36, VideoCodec: "V_VP8", AudioCodec: "A_VORBIS"},
	"tags.opus":          {MediaType: TypeOgg, AudioCodec: "opus"},
	"tags.mp3":           {MediaType: TypeMP3, AudioCodec: "mp3"},
	"list.wav":           {MediaType: TypeWAV, AudioCodec: "pcm"},
}

// coded is where a sample's coded data lies, to the end or up to the index.
func coded(t *testing.T, name string, b []byte) (from, to int) {
	t.Helper()
	at := func(sig string) int {
		i := bytes.Index(b, []byte(sig))
		if i < 0 {
			t.Fatalf("no % x in %s", sig, name)
		}
		return i
	}
	switch {
	case name == "hybrid.mp4": // its fragments' headers lie between its samples
		from = bytes.Index(b, []byte("mdat")) + 4
		from += bytes.Index(b[from:], []byte("mdat")) + 4
		return from, from + 1000
	case strings.HasSuffix(name, ".mp4"), strings.HasSuffix(name, ".m4a"):
		from = at("mdat") + 4
		return from, from - 8 + int(binary.BigEndian.Uint32(b[from-8:]))
	case strings.HasSuffix(name, ".webm"):
		return at(cluster), bytes.LastIndex(b, []byte("\x1C\x53\xBB\x6B")) // the first is the SeekHead's
	case name == "tags.mp3":
		return at("\xFF\xFB"), len(b) - 128
	case name == "tags.opus":
		return bytes.LastIndex(b, []byte("OggS")), len(b)
	default:
		return at("data") + 8, len(b)
	}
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
			if got.DurationMS < 990 || got.DurationMS > 1200 {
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
			if from, to := coded(t, name, b); !bytes.Equal(m.b[from:to], b[from:to]) {
				t.Error("the coded pictures or sound changed")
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
		"truncated mp4":            {mp4[:len(mp4)-40], ErrMalformed},
		"matroska":                 {swap("vp9-opus.webm", "\x42\x82\x84webm", "\x42\x82\x84mkv\x00"), ErrTypeRefused},
		"codec in webm":            {swap("vp9-opus.webm", "V_VP9", "V_XXX"), ErrTypeRefused},
		"webm without a length":    {noLength, ErrDuration},
		"subtitles in webm":        {bytes.Replace(bytes.Replace(sample(t, "vp9-opus.webm"), []byte("\x83\x81\x02"), []byte("\x83\x81\x11"), 1), []byte("A_OPUS"), []byte("S_TEXT"), 1), ErrTypeRefused},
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
	b := sample(t, "aac.m4a")
	if _, err := CheckClip(&memClip{b: b}, int64(len(b))+100, clipLimits); !errors.Is(err, io.ErrUnexpectedEOF) || Code(err) != "" {
		t.Errorf("a file shorter than said: %v (code %q)", err, Code(err))
	}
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

// el is an EBML element of a one or two byte length.
func el(id string, body ...byte) []byte {
	return append(append([]byte(id), 0x40|byte(len(body)>>8), byte(len(body))), body...)
}

// inside inserts add at the end of the element of id that opens at the
// first find of id in b, and makes its size, and the segment's, fit.
func inside(t *testing.T, b []byte, id string, add []byte) []byte {
	t.Helper()
	// sizeAt reads the size at p and how many bytes it takes.
	sizeAt := func(p int) (n int, size uint64) {
		n = bits.LeadingZeros8(b[p]) + 1
		size = uint64(b[p]) & (0xFF >> n)
		for _, c := range b[p+1 : p+n] {
			size = size<<8 | uint64(c)
		}
		return n, size
	}
	seg, at := bytes.Index(b, []byte("\x18\x53\x80\x67")), bytes.Index(b, []byte(id))
	if seg < 0 || at < 0 {
		t.Fatalf("no element % x", id)
	}
	n, size := sizeAt(at + len(id))
	end := at + len(id) + n + int(size)
	out := append(append(bytes.Clone(b[:end]), add...), b[end:]...)
	for _, p := range []int{seg + 4, at + len(id)} {
		n, size := sizeAt(p)
		v := size + uint64(len(add)) | 1<<(7*n)
		if v >= 1<<(7*n+1) {
			t.Fatalf("% x: the size no longer fits", id)
		}
		for i := n - 1; i >= 0; i-- {
			out[p+i], v = byte(v), v>>8
		}
	}
	return out
}

const cluster = "\x1F\x43\xB6\x75"

func TestCheckClip_WebMKeepsOnlyWhatPlaysIt(t *testing.T) {
	secret := []byte("SECRETHERE")
	webm := sample(t, "vp9-opus.webm")
	block := el("\xA1", 0x81, 0, 0, 0, 0x84) // an inter frame
	for name, b := range map[string][]byte{
		"unknown in a cluster": inside(t, webm, cluster, el("\x7E\x7B", secret...)),
		"void in a cluster":    inside(t, webm, cluster, el("\xEC", secret...)),
		"block additions":      inside(t, webm, cluster, el("\xA0", append(bytes.Clone(block), el("\x75\xA1", el("\xA6", el("\xA5", secret...)...)...)...)...)),
		"unknown in a track":   bytes.Replace(webm, []byte("\x53\x6E\x8BSECRETPLACE"), append([]byte("\x7E\x7B\x8B"), "SECRETHERE!"...), 1),
		"writing app":          bytes.Replace(webm, []byte("Lavf63.16."), secret, 1),
	} {
		if !bytes.Contains(b, secret) {
			t.Fatalf("%s: the secret is not in the file", name)
		}
		_, m, err := checkClip(b)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		} else if bytes.Contains(m.b, secret) {
			t.Errorf("%s is still in the file", name)
		}
	}
	if _, _, err := checkClip(inside(t, webm, cluster, el("\xA3", 0x89, 0, 0, 0, 1))); !errors.Is(err, ErrMalformed) {
		t.Errorf("a block of an undeclared track: %v", err)
	}
	v := sample(t, "vp8-vorbis.webm")
	i := bytes.Index(v, []byte("\x03vorbis"))
	copy(v[i+11:], secret[:4]) // the vendor's name
	_, m, err := checkClip(v)
	if err != nil {
		t.Fatal(err)
	}
	if string(m.b[i:i+16]) != "\x03vorbis\x00\x00\x00\x00\x00\x00\x00\x00\x01" {
		t.Errorf("the vorbis comment reads %q", m.b[i:i+16])
	}
}

func TestCheckClip_MP4SampleEntryKeepsOnlyWhatDecodes(t *testing.T) {
	b := sample(t, "h264-aac.mp4")
	// The encoder's name in the sample entry, and a box beside avcC.
	if i := bytes.Index(b, []byte("Lavc63")); i < 0 {
		t.Fatal("the sample entry names no encoder")
	}
	if !bytes.Contains(b, []byte("pasp")) {
		t.Fatal("no box to rename")
	}
	b = bytes.Replace(b, []byte("pasp"), []byte("gps0"), 1)
	_, m, err := checkClip(b)
	if err != nil {
		t.Fatal(err)
	}
	for _, left := range []string{"Lavc63", "gps0"} {
		if bytes.Contains(m.b[:bytes.Index(m.b, []byte("mdat"))], []byte(left)) || bytes.Contains(m.b[bytes.Index(m.b, []byte("moov")):], []byte(left)) {
			t.Errorf("%q is still in the sample entry", left)
		}
	}
}

func TestCheckClip_RefusesAChainedOggStream(t *testing.T) {
	b := sample(t, "tags.opus")
	if _, _, err := checkClip(append(bytes.Clone(b), b...)); !errors.Is(err, ErrTypeRefused) {
		t.Errorf("a second stream of the same number: %v", err)
	}
}

// The length is what plays, whatever the headers say.
func TestCheckClip_ALengthDeclaredShortIsNotBelieved(t *testing.T) {
	mp4 := sample(t, "h264-aac.mp4")
	for _, typ := range []string{"mvhd", "mdhd"} {
		for off := 0; ; {
			i := bytes.Index(mp4[off:], []byte(typ))
			if i < 0 {
				break
			}
			off += i + 4
			binary.BigEndian.PutUint32(mp4[off+16:], 1)
		}
	}
	webm := sample(t, "vp9-opus.webm")
	i := bytes.Index(webm, []byte{0x44, 0x89, 0x88})
	binary.BigEndian.PutUint64(webm[i+3:], math.Float64bits(5))
	for name, b := range map[string][]byte{"mp4": mp4, "webm": webm} {
		if info, _, err := checkClip(b); err != nil || info.DurationMS < 850 {
			t.Errorf("%s: %d ms %v, want about a second", name, info.DurationMS, err)
		}
	}
	wav := sample(t, "list.wav") // 8000 a second of 2 bytes, said to be of 3000
	i = bytes.Index(wav, []byte("fmt "))
	binary.LittleEndian.PutUint32(wav[i+16:], 8000*3000)
	binary.LittleEndian.PutUint16(wav[i+20:], 3000)
	if _, _, err := checkClip(wav); !errors.Is(err, ErrMalformed) {
		t.Errorf("wav: %v", err)
	}
}

// A last frame cut short would by its length reach into the tag after it.
func TestCheckClip_MP3TagsAfterACutFrame(t *testing.T) {
	b := sample(t, "tags.mp3")
	tag := bytes.Clone(b[len(b)-128:])
	apeFooter := make([]byte, 32) // a tag without a header, as mp3gain writes
	copy(apeFooter, "APETAGEX")
	binary.LittleEndian.PutUint32(apeFooter[8:], 1000)
	binary.LittleEndian.PutUint32(apeFooter[12:], 32+11)
	binary.LittleEndian.PutUint32(apeFooter[16:], 1)
	for name, tail := range map[string][]byte{
		"id3v1":         tag,
		"extended":      append(append([]byte("TAG+SECRETPLACE"), make([]byte, 212)...), tag...),
		"ape":           append([]byte("SECRETPLACE"), apeFooter...),
		"ape and id3v1": append(append([]byte("SECRETPLACE"), apeFooter...), tag...),
	} {
		for _, cut := range []int{0, 1, 60} {
			_, m, err := checkClip(append(bytes.Clone(b[:len(b)-128-cut]), tail...))
			if err != nil {
				t.Errorf("%s after a frame cut by %d: %v", name, cut, err)
			} else if bytes.Contains(m.b, []byte("SECRETPLACE")) {
				t.Errorf("%s after a frame cut by %d is still in the file", name, cut)
			}
		}
	}
}

// Which of two codecs a player meets first is not for the headers to hide.
func TestCheckClip_RefusesATrackOfSeveralCodecs(t *testing.T) {
	b := sample(t, "h264-aac.mp4")
	i := bytes.Index(b, []byte("stsd")) - 4
	n := int(binary.BigEndian.Uint32(b[i:]))
	entry := bytes.Clone(b[i+16 : i+n])
	copy(entry[4:], "hvc1")
	b = append(append(bytes.Clone(b[:i+n]), entry...), b[i+n:]...)
	for _, typ := range []string{"moov", "trak", "mdia", "minf", "stbl", "stsd"} {
		p := bytes.Index(b, []byte(typ)) - 4
		binary.BigEndian.PutUint32(b[p:], binary.BigEndian.Uint32(b[p:])+uint32(len(entry)))
	}
	if _, _, err := checkClip(b); !errors.Is(err, ErrTypeRefused) || !strings.Contains(err.Error(), "several codecs") {
		t.Errorf("got %v", err)
	}
}

func TestCheckClip_MP4SamplesLieInItsMdat(t *testing.T) {
	b := sample(t, "h264-aac.mp4")
	i := bytes.Index(b, []byte("stco"))
	binary.BigEndian.PutUint32(b[i+12:], 0)
	if _, _, err := checkClip(b); !errors.Is(err, ErrMalformed) {
		t.Errorf("a chunk over the ftyp box: %v", err)
	}
}

// Edits of every length, over the blocks they are written in.
func TestApplyEdits_WritesAcrossBlocks(t *testing.T) {
	src := bytes.Repeat([]byte{0xAA}, 3*editBlock+100)
	want := bytes.Clone(src)
	m := &memClip{b: bytes.Clone(src)}
	s := &clip{f: m, size: int64(len(src))}
	for _, e := range []struct {
		off, n int64
		head   string
	}{
		{editBlock - 3, 10, "headed"},
		{editBlock + 100, editBlock, ""}, // over a block's edge, with another inside it
		{editBlock + 150, 5, ""},
		{5, 4, "abcd"},
		{20, 7, ""},
		{2*editBlock + 200, editBlock + 50 - 200, "x"},
		{int64(len(src)) - 1, 1, "z"},
	} {
		s.overwrite(e.off, e.n, []byte(e.head))
		clear(want[e.off : e.off+e.n])
		copy(want[e.off:], e.head)
	}
	if err := s.applyEdits(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(m.b, want) {
		t.Error("the file differs from the edits made one by one")
	}
	if m.writes != 4 {
		t.Errorf("%d writes for 4 blocks", m.writes)
	}
}

// manyElements is b with one more cluster, of more unknown elements than may
// be overwritten.
func manyElements(b []byte) []byte {
	add := bytes.Repeat([]byte("\x7E\x7B\x40\x00"), maxClipEdits+1)
	p := bytes.Index(b, []byte("\x18\x53\x80\x67")) + 4
	out := append(bytes.Clone(b), cluster...)
	out = binary.BigEndian.AppendUint64(out, 1<<56|uint64(len(add)))
	out = append(out, add...)
	binary.BigEndian.PutUint64(out[p:], binary.BigEndian.Uint64(out[p:])+uint64(len(add)+12))
	return out
}

func TestCheckClip_BoundsItsOwnWork(t *testing.T) {
	mp4 := sample(t, "h264-aac.mp4")
	for name, b := range map[string][]byte{
		"empty id3 tags":   append(bytes.Repeat([]byte("ID3\x03\x00\x00\x00\x00\x00\x00"), maxMP3Tags+1), sample(t, "tags.mp3")...),
		"top level boxes":  append(bytes.Clone(mp4), bytes.Repeat([]byte("\x00\x00\x00\x08junk"), maxClipElements)...),
		"unknown elements": manyElements(sample(t, "vp9-opus.webm")),
		"boxes in moov":    append(append(bytes.Clone(mp4[:bytes.Index(mp4, []byte("ftyp"))+28]), binary.BigEndian.AppendUint32(nil, 8*(maxBoxes+2))...), append([]byte("moov"), bytes.Repeat([]byte("\x00\x00\x00\x08junk"), maxBoxes+1)...)...),
	} {
		m := &memClip{b: b}
		if _, err := CheckClip(m, int64(len(b)), ClipLimits{MaxVideoBytes: 1 << 30, MaxAudioBytes: 1 << 30}); !errors.Is(err, ErrMalformed) || !strings.Contains(err.Error(), "too many") || m.writes != 0 {
			t.Errorf("%s: %v, %d writes", name, err, m.writes)
		}
	}
	mp3 := sample(t, "tags.mp3")
	if _, err := CheckClip(&memClip{b: mp3}, int64(len(mp3)), ClipLimits{MaxVideoBytes: 1 << 20, MaxAudioBytes: 100}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a sound over its bound: %v", err)
	}
}

// A muxer starts a chunk at every audio frame: hours of video have more of
// them than a small table would hold.
func TestBlankUnused_TakesHoursOfChunks(t *testing.T) {
	const chunks = 1_500_000 // two tracks for four hours, at 48 kHz and 60 fps
	b := make([]byte, 8+chunks*4)
	binary.BigEndian.PutUint32(b[4:], chunks)
	for i := range chunks {
		binary.BigEndian.PutUint32(b[8+i*4:], uint32(1000+i*2))
	}
	at := len(b)
	b = append(b, "\x00\x00\x00\x00\x00\x00\x00\x01\x00\x16\xE3\x60\x00\x00\x00\x01"...) // stts: 1.5M of 1
	stsz := len(b)
	b = append(b, "\x00\x00\x00\x00\x00\x00\x00\x02\x00\x16\xE3\x60"...) // stsz: 1.5M of 2 bytes
	stsc := len(b)
	b = append(b, "\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x01\x00\x00\x00\x01\x00\x00\x00\x01"...)
	f := &mp4File{clip: &clip{size: 1 << 30}, b: b, mdats: []span{{1000, 1000 + 2*chunks}}}
	if err := f.samples([]box{
		{typ: "stco", payload: 0, end: at}, {typ: "stts", payload: at, end: stsz},
		{typ: "stsz", payload: stsz, end: stsc}, {typ: "stsc", payload: stsc, end: len(b)},
	}, 100); err != nil {
		t.Fatal(err)
	}
	if err := f.blankUnused(); err != nil || len(f.edits) != 0 {
		t.Errorf("%d edits, %v", len(f.edits), err)
	}
}

func TestBoxes_AListMayEndInZeros(t *testing.T) {
	b := []byte("\x00\x00\x00\x08free\x00\x00\x00\x00")
	if got, err := boxes(b, 0, len(b)); err != nil || len(got) != 1 {
		t.Errorf("%v %v", got, err)
	}
	b[11] = 1
	if _, err := boxes(b, 0, len(b)); !errors.Is(err, ErrMalformed) {
		t.Errorf("trailing bytes: %v", err)
	}
}

// The longest codec name must reach webmTrack, whose refusal says what to do.
func TestWebMTrackKeep_TakesTheLongestCodecName(t *testing.T) {
	b := el("\x86", []byte("D_WEBVTT/DESCRIPTIONS")...)
	s := &clip{f: &memClip{b: b}, size: int64(len(b))}
	if err := s.keep(0, s.size, webmTrackKeep); err != nil || len(s.edits) != 0 {
		t.Errorf("%d edits, %v", len(s.edits), err)
	}
}
