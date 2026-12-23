package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"strings"
	"testing"
)

// The secrets a fixture's metadata carries; no stripped output may hold them.
const (
	gpsSecret = "GPSFAKE-48.8584N-2.2945E"
	xmpSecret = "XMPFAKE-SECRET"
)

var lim = PictureLimits(8 << 20)

func picture(w, h int) *image.RGBA {
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range m.Pix {
		m.Pix[i] = byte(i * 7)
	}
	return m
}

func encodePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, picture(w, h)); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func encodeJPEG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, picture(8, 6), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// insertAfterIHDR puts chunks right after b's IHDR (8 + 25 bytes in).
func insertAfterIHDR(b []byte, chunks ...[]byte) []byte {
	out := append([]byte{}, b[:33]...)
	for _, c := range chunks {
		out = append(out, c...)
	}
	return append(out, b[33:]...)
}

// jpegAPP1 is an APP1 segment holding data.
func jpegAPP1(data []byte) []byte {
	out := []byte{0xFF, 0xE1}
	out = binary.BigEndian.AppendUint16(out, uint16(len(data)+2))
	return append(out, data...)
}

func mustDecode(t *testing.T, b []byte) image.Image {
	t.Helper()
	m, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("stripped output does not decode: %v", err)
	}
	return m
}

func assertNoSecrets(t *testing.T, b []byte) {
	t.Helper()
	for _, s := range []string{gpsSecret, xmpSecret} {
		if bytes.Contains(b, []byte(s)) {
			t.Errorf("output still holds %q", s)
		}
	}
}

func TestCheckPicture_JPEGExifAndXMPStrippedStillDecodes(t *testing.T) {
	plain := encodeJPEG(t)
	in := append([]byte{0xFF, 0xD8}, jpegAPP1([]byte("Exif\x00\x00MM\x00*"+gpsSecret))...)
	in = append(in, jpegAPP1([]byte("http://ns.adobe.com/xap/1.0/\x00<x>"+xmpSecret+"</x>"))...)
	// An APP1 of another kind is kept.
	keep := jpegAPP1([]byte("OTHER\x00keep-me"))
	in = append(in, keep...)
	in = append(in, plain[2:]...)

	info, out, err := CheckPicture(in, lim)
	if err != nil {
		t.Fatal(err)
	}
	if info != (Info{MediaType: TypeJPEG, Width: 8, Height: 6, Frames: 1}) {
		t.Errorf("info %+v", info)
	}
	assertNoSecrets(t, out)
	if !bytes.Contains(out, keep) {
		t.Error("an unrelated APP1 segment was dropped")
	}
	if len(out) != len(plain)+len(keep) {
		t.Errorf("output %d bytes, want the plain picture plus the kept segment (%d)", len(out), len(plain)+len(keep))
	}
	mustDecode(t, out)
	if !strings.Contains(string(in), gpsSecret) {
		t.Fatal("CheckPicture changed its input")
	}
}

func TestCheckPicture_PNGExifAndXMPChunksDropped(t *testing.T) {
	plain := encodePNG(t, 5, 4)
	in := insertAfterIHDR(plain,
		pngChunk("eXIf", []byte("MM\x00*"+gpsSecret)),
		pngChunk("iTXt", []byte("XML:com.adobe.xmp\x00\x00\x00\x00\x00<x>"+xmpSecret+"</x>")),
		pngChunk("tEXt", []byte("Comment\x00kept")),
	)
	info, out, err := CheckPicture(in, lim)
	if err != nil {
		t.Fatal(err)
	}
	if info != (Info{MediaType: TypePNG, Width: 5, Height: 4, Frames: 1}) {
		t.Errorf("info %+v", info)
	}
	assertNoSecrets(t, out)
	if !bytes.Contains(out, []byte("Comment\x00kept")) {
		t.Error("an unrelated text chunk was dropped")
	}
	// png.Decode checks every chunk's CRC: dropping whole chunks kept them.
	mustDecode(t, out)
}

func TestCheckPicture_PNGDecompressionBombRefusedFromHeader(t *testing.T) {
	b := encodePNG(t, 2, 2)
	// IHDR's width and height are at 16..24; rewrite them and the CRC.
	binary.BigEndian.PutUint32(b[16:], 20000)
	binary.BigEndian.PutUint32(b[20:], 20000)
	binary.BigEndian.PutUint32(b[29:], crc32.ChecksumIEEE(b[12:29]))
	_, _, err := CheckPicture(b, lim)
	if !errors.Is(err, ErrDimensions) || Code(err) != "media_dimensions" {
		t.Fatalf("20000x20000 header: %v, want media_dimensions", err)
	}
	// Within each side's bound but over 100 megapixels.
	binary.BigEndian.PutUint32(b[16:], 16000)
	binary.BigEndian.PutUint32(b[20:], 16000)
	binary.BigEndian.PutUint32(b[29:], crc32.ChecksumIEEE(b[12:29]))
	if _, _, err := CheckPicture(b, lim); !errors.Is(err, ErrDimensions) {
		t.Fatalf("256 megapixels: %v, want media_dimensions", err)
	}
}

func TestCheckPicture_APNGFramesFromACTL(t *testing.T) {
	plain := encodePNG(t, 3, 3)
	actl := func(n uint32) []byte {
		return pngChunk("acTL", binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, n), 0))
	}
	withFrames := func(n uint32) []byte {
		chunks := [][]byte{actl(n)}
		for range n {
			chunks = append(chunks, pngChunk("fcTL", make([]byte, 26)))
		}
		return insertAfterIHDR(plain, chunks...)
	}
	info, _, err := CheckPicture(withFrames(12), lim)
	if err != nil || info.Frames != 12 {
		t.Fatalf("12-frame APNG: %+v %v", info, err)
	}
	if _, _, err := CheckPicture(insertAfterIHDR(plain, actl(2001)), lim); !errors.Is(err, ErrFrames) {
		t.Fatalf("2001-frame APNG: %v, want media_frames", err)
	}
}

func encodeGIF(t *testing.T, frames int) []byte {
	t.Helper()
	pal := color.Palette{color.Black, color.White}
	g := &gif.GIF{}
	for range frames {
		g.Image = append(g.Image, image.NewPaletted(image.Rect(0, 0, 2, 2), pal))
		g.Delay = append(g.Delay, 1)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCheckPicture_GIFFramesCountedAndBounded(t *testing.T) {
	info, _, err := CheckPicture(encodeGIF(t, 3), lim)
	if err != nil || info != (Info{MediaType: TypeGIF, Width: 2, Height: 2, Frames: 3}) {
		t.Fatalf("3-frame GIF: %+v %v", info, err)
	}
	_, _, err = CheckPicture(encodeGIF(t, 2001), lim)
	if !errors.Is(err, ErrFrames) || Code(err) != "media_frames" {
		t.Fatalf("2001-frame GIF: %v, want media_frames", err)
	}
}

func TestCheckPicture_GIFXMPExtensionDropped(t *testing.T) {
	plain := encodeGIF(t, 1)
	// An XMP application extension: the identifier block, then the packet
	// as sub-blocks, then the terminator.
	ext := append([]byte{0x21, 0xFF, 11}, "XMP DataXMP"...)
	packet := "<x>" + xmpSecret + "</x>"
	ext = append(ext, byte(len(packet)))
	ext = append(ext, packet...)
	ext = append(ext, 0)
	// The extension goes before the first block, after the header and the
	// global color table when there is one.
	at := 13
	if plain[10]&0x80 != 0 {
		at += 3 << ((plain[10] & 7) + 1)
	}
	in := append(append(append([]byte{}, plain[:at]...), ext...), plain[at:]...)
	_, out, err := CheckPicture(in, lim)
	if err != nil {
		t.Fatal(err)
	}
	assertNoSecrets(t, out)
	if !bytes.Equal(out, plain) {
		t.Errorf("output is not the GIF without its extension")
	}
	mustDecode(t, out)
}

// webpChunk is one RIFF chunk, padded to an even size.
func webpChunk(fcc string, data []byte) []byte {
	out := append([]byte(fcc), binary.LittleEndian.AppendUint32(nil, uint32(len(data)))...)
	out = append(out, data...)
	if len(data)%2 == 1 {
		out = append(out, 0)
	}
	return out
}

func riff(chunks ...[]byte) []byte {
	body := []byte("WEBP")
	for _, c := range chunks {
		body = append(body, c...)
	}
	return append(append([]byte("RIFF"), binary.LittleEndian.AppendUint32(nil, uint32(len(body)))...), body...)
}

func vp8x(flags byte, w, h int) []byte {
	d := []byte{flags, 0, 0, 0}
	d = append(d, byte(w-1), byte((w-1)>>8), byte((w-1)>>16))
	d = append(d, byte(h-1), byte((h-1)>>8), byte((h-1)>>16))
	return webpChunk("VP8X", d)
}

func TestCheckPicture_WebPExifAndXMPChunksDropped(t *testing.T) {
	plain := readFixture(t, "plain.webp") // a lossless 8x6 VP8L picture
	vp8l := plain[12:]
	in := riff(vp8x(vp8xExif|vp8xXMP, 8, 6), vp8l,
		webpChunk("EXIF", []byte("MM\x00*"+gpsSecret)),
		webpChunk("XMP ", []byte("<x>"+xmpSecret+"</x>")))
	info, out, err := CheckPicture(in, lim)
	if err != nil {
		t.Fatal(err)
	}
	if info != (Info{MediaType: TypeWebP, Width: 8, Height: 6, Frames: 1}) {
		t.Errorf("info %+v", info)
	}
	assertNoSecrets(t, out)
	if !bytes.Equal(out, riff(vp8x(0, 8, 6), vp8l)) {
		t.Error("output is not the picture with its flags cleared and its RIFF size fixed")
	}
	mustDecode(t, out)
}

func TestCheckPicture_WebPAnimationFramesCounted(t *testing.T) {
	frame := webpChunk("ANMF", make([]byte, 16))
	build := func(n int) []byte {
		chunks := [][]byte{vp8x(1<<1, 4, 4), webpChunk("ANIM", make([]byte, 6))}
		for range n {
			chunks = append(chunks, frame)
		}
		return riff(chunks...)
	}
	info, _, err := CheckPicture(build(5), lim)
	if err != nil || info.Frames != 5 {
		t.Fatalf("5-frame WebP: %+v %v", info, err)
	}
	if _, _, err := CheckPicture(build(2001), lim); !errors.Is(err, ErrFrames) {
		t.Fatalf("2001-frame WebP: %v, want media_frames", err)
	}
}

func TestCheckPicture_AVIFExifAndXMPZeroedInPlace(t *testing.T) {
	in := readFixture(t, "meta.avif") // avifenc 8x6 with --exif and --xmp
	if !bytes.Contains(in, []byte(gpsSecret)) || !bytes.Contains(in, []byte(xmpSecret)) {
		t.Fatal("fixture lost its metadata")
	}
	info, out, err := CheckPicture(in, lim)
	if err != nil {
		t.Fatal(err)
	}
	if info != (Info{MediaType: TypeAVIF, Width: 8, Height: 6, Frames: 1}) {
		t.Errorf("info %+v", info)
	}
	assertNoSecrets(t, out)
	if len(out) != len(in) {
		t.Fatalf("output %d bytes, want %d: nothing may move", len(out), len(in))
	}
	// Only the metadata payloads changed: the boxes and the coded picture
	// are byte for byte the same.
	diff := 0
	for i := range in {
		if in[i] != out[i] {
			diff++
		}
	}
	if diff == 0 || diff > 58+62 { // at most the Exif and XMP payload sizes
		t.Errorf("%d bytes changed", diff)
	}
	if _, _, err := CheckPicture(out, lim); err != nil {
		t.Errorf("stripped output no longer checks: %v", err)
	}
}

func TestCheckPicture_AVIFSequenceFramesFromSampleTable(t *testing.T) {
	info, _, err := CheckPicture(readFixture(t, "seq.avif"), lim) // avifenc of 3 pictures
	if err != nil || info != (Info{MediaType: TypeAVIF, Width: 8, Height: 6, Frames: 3}) {
		t.Fatalf("sequence: %+v %v", info, err)
	}
}

func TestCheckPicture_AVIFMissingDimensionsRefused(t *testing.T) {
	// ftyp(avif) and an empty meta: no ispe to read.
	ftyp := append(binary.BigEndian.AppendUint32(nil, 16), "ftypavif\x00\x00\x00\x00"...)
	meta := append(binary.BigEndian.AppendUint32(nil, 12), "meta\x00\x00\x00\x00"...)
	if _, _, err := CheckPicture(append(ftyp, meta...), lim); !errors.Is(err, ErrMalformed) {
		t.Fatalf("no ispe: %v, want media_malformed", err)
	}
}

func TestCheckPicture_SVGIsRebuilt(t *testing.T) {
	want := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 12"><path></path></svg>`
	for name, in := range map[string]string{
		"hostile":    `<svg viewBox="0 0 24 12" onload="x()"><script>x()</script><path/></svg>`,
		"whole file": "\uFEFF<?xml version=\"1.0\"?>\n<!-- made by a tool -->\n<svg viewBox='0 0 24 12'><path/></svg>",
		"rebuilt":    want,
	} {
		info, out, err := CheckPicture([]byte(in), lim)
		if err != nil || string(out) != want || info != (Info{MediaType: TypeSVG, Width: 24, Height: 12, Frames: 1}) {
			t.Errorf("%s: %+v %s, %v", name, info, out, err)
		}
	}
	for in, want := range map[string]error{
		"<svg><path></svg>": ErrMalformed,
		"<svg>" + strings.Repeat("<path/>", 5000) + "</svg>": ErrTooLarge,
	} {
		if _, _, err := CheckPicture([]byte(in), lim); !errors.Is(err, want) {
			t.Errorf("%.20s: %v, want %v", in, err, want)
		}
	}
}

func TestCheckPicture_OtherTypesRefused(t *testing.T) {
	for name, b := range map[string][]byte{
		"svg":      []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		"svg-xml":  []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"/>`),
		"html":     []byte(`<!doctype html><img src=x onerror=alert(1)>`),
		"heic":     append(binary.BigEndian.AppendUint32(nil, 16), "ftypheic\x00\x00\x00\x00"...),
		"bmp":      []byte("BM\x00\x00\x00\x00"),
		"empty":    {},
		"riff-avi": []byte("RIFF\x04\x00\x00\x00AVI "),
	} {
		if _, _, err := CheckPicture(b, lim); !errors.Is(err, ErrTypeRefused) || Code(err) != "media_type_refused" {
			t.Errorf("%s: %v, want media_type_refused", name, err)
		}
	}
}

func TestCheckPicture_OverTheByteBoundRefused(t *testing.T) {
	b := encodePNG(t, 4, 4)
	if _, _, err := CheckPicture(b, PictureLimits(int64(len(b)-1))); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("one byte over: %v, want media_too_large", err)
	}
	if _, _, err := CheckPicture(b, Limits{}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("zero limits: %v, want a refusal", err)
	}
}

func TestCheckPicture_TruncatedPicturesRefusedAsMalformed(t *testing.T) {
	for name, b := range map[string][]byte{
		"png":  encodePNG(t, 4, 4),
		"jpeg": encodeJPEG(t),
		"gif":  encodeGIF(t, 2),
		"avif": readFixture(t, "meta.avif"),
	} {
		cut := b[:len(b)/2]
		if _, _, err := CheckPicture(cut, lim); Code(err) != "media_malformed" {
			t.Errorf("%s cut in half: %v, want media_malformed", name, err)
		}
	}
}

func TestCode_UnrelatedErrorHasNoCode(t *testing.T) {
	if c := Code(errors.New("x")); c != "" {
		t.Errorf("code %q", c)
	}
}

// isoBox is one ISO-BMFF box; fullBox prepends version 0 and no flags.
func isoBox(typ string, payload ...[]byte) []byte {
	var body []byte
	for _, p := range payload {
		body = append(body, p...)
	}
	return append(append(binary.BigEndian.AppendUint32(nil, uint32(8+len(body))), typ...), body...)
}

func isoFullBox(typ string, version byte, payload ...[]byte) []byte {
	return isoBox(typ, append([][]byte{{version, 0, 0, 0}}, payload...)...)
}

func u16(v uint16) []byte { return binary.BigEndian.AppendUint16(nil, v) }
func u32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }

// avifFile is ftyp(major) + meta (an Exif item 1, an 8x6 ispe, iloc) +
// the extra top-level boxes.
func avifFile(major string, iloc []byte, extra ...[]byte) []byte {
	return avifFileWith(major, true, iloc, extra...)
}

// avifFileWith is avifFile with or without its Exif item.
func avifFileWith(major string, exif bool, iloc []byte, extra ...[]byte) []byte {
	ftyp := isoBox("ftyp", []byte(major), u32(0), []byte("avifmif1"))
	iinf := isoFullBox("iinf", 0, u16(0))
	if exif {
		infe := isoFullBox("infe", 2, u16(1), u16(0), []byte("Exif"), []byte{0})
		iinf = isoFullBox("iinf", 0, u16(1), infe)
	}
	ispe := isoFullBox("ispe", 0, u32(8), u32(6))
	iprp := isoBox("iprp", isoBox("ipco", ispe))
	meta := isoFullBox("meta", 0, iinf, iprp, iloc)
	out := append(ftyp, meta...)
	for _, e := range extra {
		out = append(out, e...)
	}
	return out
}

// A tiny iloc that declares many items with many zero-byte extents must be
// refused, not walked extent by extent.
func TestCheckPicture_AVIFIlocZeroSizedExtentsRefused(t *testing.T) {
	const items = 100
	body := []byte{0x00, 0x00} // offset, length, base and index sizes all 0
	body = append(body, u16(items)...)
	for i := range items {
		body = append(body, u16(uint16(i+2))...) // never the Exif item
		body = append(body, u16(0)...)           // data_reference_index
		body = append(body, u16(0xFFFF)...)      // extent_count
	}
	_, _, err := CheckPicture(avifFile("avif", isoFullBox("iloc", 0, body)), lim)
	if !errors.Is(err, ErrMalformed) {
		t.Fatalf("zero-sized iloc fields: %v, want media_malformed", err)
	}
}

// A count larger than the bytes left to hold it is refused.
func TestCheckPicture_AVIFIlocCountPastItsBytesRefused(t *testing.T) {
	body := []byte{0x44, 0x00} // offset 4, length 4, base 0
	body = append(body, u16(0xFFFF)...)
	_, _, err := CheckPicture(avifFile("avif", isoFullBox("iloc", 0, body)), lim)
	if !errors.Is(err, ErrMalformed) {
		t.Fatalf("item count past the box: %v, want media_malformed", err)
	}
}

// av01Entry is an stsd holding one AV1 sample entry of w x h.
func av01Entry(w, h uint16) []byte {
	entry := isoBox("av01", make([]byte, 24), u16(w), u16(h), make([]byte, 50))
	return isoFullBox("stsd", 0, u32(1), entry)
}

// stts is a time-to-sample table of the given runs of samples.
func stts(runs ...uint32) []byte {
	body := [][]byte{u32(uint32(len(runs)))}
	for _, n := range runs {
		body = append(body, u32(n), u32(1))
	}
	return isoFullBox("stts", 0, body...)
}

// sequence is moov with one track of the given tkhd size whose sample
// table holds tables (an av01 sample entry of 8x6 unless one is given).
func sequence(w, h uint32, tables ...[]byte) []byte {
	tkhd := isoFullBox("tkhd", 0, make([]byte, 72), u32(w<<16), u32(h<<16))
	stbl := isoBox("stbl", tables...)
	return isoBox("moov", isoBox("trak", tkhd, isoBox("mdia", isoBox("minf", stbl))))
}

func TestCheckPicture_AVIFSequenceTrackBoundsChecked(t *testing.T) {
	iloc := isoFullBox("iloc", 0, []byte{0x44, 0x00}, u16(0))
	stsz := func(n uint32) []byte { return isoFullBox("stsz", 0, u32(0), u32(n)) }
	stz2 := func(n uint32) []byte { return isoFullBox("stz2", 0, []byte{0, 0, 0, 8}, u32(n)) }
	for name, c := range map[string]struct {
		file []byte
		want error
	}{
		"ok":              {avifFileWith("avis", false, iloc, sequence(8, 6, av01Entry(8, 6), stsz(3), stts(3))), nil},
		"stz2 ok":         {avifFileWith("avis", false, iloc, sequence(8, 6, av01Entry(8, 6), stz2(3), stts(1, 2))), nil},
		"wide track":      {avifFileWith("avis", false, iloc, sequence(20000, 6, av01Entry(8, 6), stsz(3), stts(3))), ErrDimensions},
		"wide entry":      {avifFileWith("avis", false, iloc, sequence(8, 6, av01Entry(8, 20000), stsz(3), stts(3))), ErrDimensions},
		"stsz frames":     {avifFileWith("avis", false, iloc, sequence(8, 6, av01Entry(8, 6), stsz(2001), stts(2001))), ErrFrames},
		"stz2 frames":     {avifFileWith("avis", false, iloc, sequence(8, 6, av01Entry(8, 6), stz2(1<<31+5), stts(1<<31+5))), ErrFrames},
		"stts frames":     {avifFileWith("avis", false, iloc, sequence(8, 6, av01Entry(8, 6), stsz(3), stts(3, 1<<31))), ErrMalformed},
		"stts disagrees":  {avifFileWith("avis", false, iloc, sequence(8, 6, av01Entry(8, 6), stsz(1), stts(3000))), ErrMalformed},
		"no stts":         {avifFileWith("avis", false, iloc, sequence(8, 6, av01Entry(8, 6), stsz(3))), ErrMalformed},
		"no stsz":         {avifFileWith("avis", false, iloc, sequence(8, 6, av01Entry(8, 6), stts(3))), ErrMalformed},
		"stts past bytes": {avifFileWith("avis", false, iloc, sequence(8, 6, av01Entry(8, 6), stsz(3), isoFullBox("stts", 0, u32(1<<30)))), ErrMalformed},
		"no av01 track":   {avifFileWith("avis", false, iloc, sequence(8, 6, stsz(3), stts(3))), ErrMalformed},
		"avis no moov":    {avifFileWith("avis", false, iloc), ErrMalformed},
	} {
		info, _, err := CheckPicture(c.file, lim)
		if c.want == nil {
			if err != nil || info.Frames != 3 {
				t.Errorf("%s: %+v %v", name, info, err)
			}
			continue
		}
		if !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}

// fcTL must agree with acTL: a file that declares one frame in acTL and
// carries thousands of fcTL chunks is refused.
func TestCheckPicture_APNGFrameControlsMustMatchACTL(t *testing.T) {
	plain := encodePNG(t, 3, 3)
	actl := pngChunk("acTL", append(u32(1), u32(0)...))
	fctl := pngChunk("fcTL", make([]byte, 26))
	chunks := [][]byte{actl}
	for range 3000 {
		chunks = append(chunks, fctl)
	}
	if _, _, err := CheckPicture(insertAfterIHDR(plain, chunks...), lim); !errors.Is(err, ErrFrames) {
		t.Fatalf("3000 fcTL: %v, want media_frames", err)
	}
	if _, _, err := CheckPicture(insertAfterIHDR(plain, actl, fctl, fctl), lim); !errors.Is(err, ErrMalformed) {
		t.Fatalf("acTL 1 with 2 fcTL: %v, want media_malformed", err)
	}
	if _, _, err := CheckPicture(insertAfterIHDR(plain, pngChunk("acTL", append(u32(2), u32(0)...)), fctl), lim); !errors.Is(err, ErrMalformed) {
		t.Fatalf("acTL 2 with 1 fcTL: %v, want media_malformed", err)
	}
}

// exifIloc is an iloc (version 0, 4-byte offsets and lengths) giving the
// Exif item 1 the given extents.
func exifIloc(entries ...[]byte) []byte {
	body := [][]byte{{0x44, 0x00}, u16(uint16(len(entries)))}
	return isoFullBox("iloc", 0, append(body, entries...)...)
}

// ilocEntry is item id with extents of (offset, length) pairs.
func ilocEntry(id uint16, extents ...uint32) []byte {
	out := append(u16(id), u16(0)...)
	out = append(out, u16(uint16(len(extents)/2))...)
	for _, e := range extents {
		out = append(out, u32(e)...)
	}
	return out
}

// avifWithExif is avifFile whose Exif item 1 is a canary payload at the
// file's end, located by the iloc entries entriesFor(offset, length) makes.
func avifWithExif(entriesFor func(off, n uint32) [][]byte) []byte {
	payload := []byte("\x00\x00\x00\x00MM\x00*" + gpsSecret)
	// The iloc's size does not depend on the offsets, so build once to
	// learn where the payload lands, then again with it.
	probe := avifFile("avif", exifIloc(entriesFor(0, 0)...))
	off, n := uint32(len(probe)), uint32(len(payload))
	return append(avifFile("avif", exifIloc(entriesFor(off, n)...)), payload...)
}

func TestCheckPicture_AVIFExifItemZeroed(t *testing.T) {
	in := avifWithExif(func(off, n uint32) [][]byte { return [][]byte{ilocEntry(1, off, n)} })
	_, out, err := CheckPicture(in, lim)
	if err != nil {
		t.Fatal(err)
	}
	assertNoSecrets(t, out)
}

// A metadata item located twice, with no extent, or not at all cannot be
// trusted to be zeroed: refused.
func TestCheckPicture_AVIFMetadataItemNotSurelyZeroedRefused(t *testing.T) {
	for name, entries := range map[string]func(off, n uint32) [][]byte{
		"listed twice, first empty": func(off, n uint32) [][]byte {
			return [][]byte{ilocEntry(1), ilocEntry(1, off, n)}
		},
		"listed twice": func(off, n uint32) [][]byte {
			return [][]byte{ilocEntry(1, off, n), ilocEntry(1, off, n)}
		},
		"no extents":  func(off, n uint32) [][]byte { return [][]byte{ilocEntry(1)} },
		"not located": func(off, n uint32) [][]byte { return [][]byte{ilocEntry(2, off, n)} },
		"another item twice": func(off, n uint32) [][]byte {
			return [][]byte{ilocEntry(1, off, n), ilocEntry(2, off, n), ilocEntry(2, off, n)}
		},
	} {
		if _, _, err := CheckPicture(avifWithExif(entries), lim); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %v, want media_malformed", name, err)
		}
	}
}

// tiff is a big-endian TIFF whose IFD0 holds Orientation (when not 0) and
// an ImageDescription pointing at the GPS canary.
func tiff(orientation uint16) []byte {
	entries := 1
	if orientation != 0 {
		entries++
	}
	dataAt := uint32(8 + 2 + 12*entries + 4)
	out := append([]byte("MM\x00*"), u32(8)...)
	out = append(out, u16(uint16(entries))...)
	if orientation != 0 {
		out = append(out, u16(0x0112)...)
		out = append(out, u16(3)...)
		out = append(out, u32(1)...)
		out = append(out, u16(orientation)...)
		out = append(out, 0, 0)
	}
	out = append(out, u16(0x010E)...)
	out = append(out, u16(2)...)
	out = append(out, u32(uint32(len(gpsSecret)+1))...)
	out = append(out, u32(dataAt)...)
	out = append(out, u32(0)...)
	return append(append(out, gpsSecret...), 0)
}

// orientationIn reads Orientation from the TIFF at b (big or little
// endian), 0 when there is none.
func orientationIn(t *testing.T, b []byte) int {
	t.Helper()
	if len(b) < 8 {
		return 0
	}
	var bo binary.ByteOrder = binary.BigEndian
	if string(b[:2]) == "II" {
		bo = binary.LittleEndian
	}
	ifd := int(bo.Uint32(b[4:]))
	n := int(bo.Uint16(b[ifd:]))
	for i := range n {
		e := b[ifd+2+12*i:]
		if bo.Uint16(e) == 0x0112 {
			return int(bo.Uint16(e[8:]))
		}
	}
	return 0
}

// jpegWith is the plain JPEG with segments put right after its SOI.
func jpegWith(t *testing.T, segments ...[]byte) []byte {
	plain := encodeJPEG(t)
	out := []byte{0xFF, 0xD8}
	for _, s := range segments {
		out = append(out, s...)
	}
	return append(out, plain[2:]...)
}

func jpegSegment(marker byte, data []byte) []byte {
	out := []byte{0xFF, marker}
	out = binary.BigEndian.AppendUint16(out, uint16(len(data)+2))
	return append(out, data...)
}

// A JPEG glued after the picture (MPF, motion photos, a second camera
// image) carries its own Exif: everything after EOI is dropped.
func TestCheckPicture_JPEGTrailerAfterEOIDropped(t *testing.T) {
	plain := encodeJPEG(t)
	in := append(append([]byte{}, plain...), jpegWith(t, jpegAPP1(append([]byte("Exif\x00\x00"), tiff(0)...)))...)
	in = append(in, "ftypmp42...moov...udta"+gpsSecret...)
	_, out, err := CheckPicture(in, lim)
	if err != nil {
		t.Fatal(err)
	}
	assertNoSecrets(t, out)
	if !bytes.Equal(out, plain) {
		t.Errorf("output %d bytes, want the first picture alone (%d)", len(out), len(plain))
	}
	mustDecode(t, out)
}

// Metadata segments after the first scan (between progressive scans, or
// before EOI) are dropped like those before it.
func TestCheckPicture_JPEGMetadataAfterAScanDropped(t *testing.T) {
	plain := encodeJPEG(t)
	eoi := len(plain) - 2
	in := append([]byte{}, plain[:eoi]...)
	in = append(in, jpegAPP1([]byte("http://ns.adobe.com/xap/1.0/\x00<x>"+xmpSecret+"</x>"))...)
	in = append(in, plain[eoi:]...)
	_, out, err := CheckPicture(in, lim)
	if err != nil {
		t.Fatal(err)
	}
	assertNoSecrets(t, out)
	if !bytes.Equal(out, plain) {
		t.Error("output is not the picture without the late segment")
	}
	mustDecode(t, out)
}

// MPF (APP2) indexes secondary images and Photoshop's APP13 carries IPTC
// and copies of Exif and XMP: both dropped.
func TestCheckPicture_JPEGMPFAndPhotoshopSegmentsDropped(t *testing.T) {
	in := jpegWith(t,
		jpegSegment(0xE2, []byte("MPF\x00MM\x00*"+gpsSecret)),
		jpegSegment(0xED, []byte("Photoshop 3.0\x008BIM"+xmpSecret)),
		jpegSegment(0xE2, []byte("ICC_PROFILE\x00keep")),
	)
	_, out, err := CheckPicture(in, lim)
	if err != nil {
		t.Fatal(err)
	}
	assertNoSecrets(t, out)
	if !bytes.Contains(out, []byte("ICC_PROFILE\x00keep")) {
		t.Error("the ICC profile was dropped")
	}
	mustDecode(t, out)
}

// A phone's portrait photo keeps its Orientation, and nothing else of its
// Exif, so it does not show on its side.
func TestCheckPicture_JPEGOrientationKeptAloneAfterSOIOrJFIF(t *testing.T) {
	exif := jpegAPP1(append([]byte("Exif\x00\x00"), tiff(6)...))
	jfif := jpegSegment(0xE0, []byte("JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00"))
	for name, in := range map[string][]byte{
		"exif first":    jpegWith(t, exif),
		"after jfif":    jpegWith(t, jfif, exif),
		"jfif kept 1st": jpegWith(t, jfif, exif),
	} {
		_, out, err := CheckPicture(in, lim)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		assertNoSecrets(t, out)
		i := bytes.Index(out, []byte("Exif\x00\x00"))
		if i < 0 || orientationIn(t, out[i+6:]) != 6 {
			t.Fatalf("%s: orientation not kept", name)
		}
		if bytes.HasPrefix(in[2:], jfif) && !bytes.HasPrefix(out[2:], jfif) {
			t.Errorf("%s: JFIF is no longer the first segment", name)
		}
		mustDecode(t, out)
	}
	// Orientation 1, or none, writes no Exif back.
	_, out, err := CheckPicture(jpegWith(t, jpegAPP1(append([]byte("Exif\x00\x00"), tiff(1)...))), lim)
	if err != nil || bytes.Contains(out, []byte("Exif")) {
		t.Errorf("orientation 1 wrote Exif back: %v", err)
	}
}

func TestCheckPicture_PNGRawProfileAndOrientation(t *testing.T) {
	plain := encodePNG(t, 5, 4)
	in := insertAfterIHDR(plain,
		pngChunk("zTXt", []byte("Raw profile type exif\x00\x00"+gpsSecret)),
		pngChunk("tEXt", []byte("raw profile type XMP\x00"+xmpSecret)),
		pngChunk("eXIf", tiff(8)),
	)
	_, out, err := CheckPicture(in, lim)
	if err != nil {
		t.Fatal(err)
	}
	assertNoSecrets(t, out)
	i := bytes.Index(out, []byte("eXIf"))
	if i < 0 || orientationIn(t, out[i+4:]) != 8 {
		t.Fatal("orientation not kept in a minimal eXIf")
	}
	mustDecode(t, out)
}

func TestCheckPicture_WebPOrientationKeptAlone(t *testing.T) {
	vp8l := readFixture(t, "plain.webp")[12:]
	in := riff(vp8x(vp8xExif, 8, 6), vp8l, webpChunk("EXIF", tiff(6)))
	_, out, err := CheckPicture(in, lim)
	if err != nil {
		t.Fatal(err)
	}
	assertNoSecrets(t, out)
	i := bytes.Index(out, []byte("EXIF"))
	if i < 0 || orientationIn(t, out[i+8:]) != 6 {
		t.Fatal("orientation not kept in a minimal EXIF chunk")
	}
	if out[20]&vp8xExif == 0 {
		t.Error("VP8X no longer announces the EXIF chunk it keeps")
	}
	mustDecode(t, out)
}

func TestCheckPicture_GIFWithoutAPictureRefused(t *testing.T) {
	b := []byte("GIF89a\x02\x00\x02\x00\x00\x00\x00\x3B")
	if _, _, err := CheckPicture(b, lim); !errors.Is(err, ErrMalformed) {
		t.Fatalf("a GIF of no frame: %v, want media_malformed", err)
	}
}

// A sequence's user data (udta, under moov or a track) and a track's meta
// can hold the place it was filmed (©xyz): emptied in place.
func TestCheckPicture_AVIFSequenceUserDataEmptied(t *testing.T) {
	iloc := isoFullBox("iloc", 0, []byte{0x44, 0x00}, u16(0))
	udta := isoBox("udta", isoBox("\xa9xyz", []byte(gpsSecret)))
	trakMeta := isoFullBox("meta", 0, isoBox("ilst", []byte(xmpSecret)))
	tkhd := isoFullBox("tkhd", 0, make([]byte, 72), u32(8<<16), u32(6<<16))
	stbl := isoBox("stbl", av01Entry(8, 6), isoBox("stsz", make([]byte, 8), u32(3)), stts(3))
	trak := isoBox("trak", tkhd, trakMeta, isoBox("mdia", isoBox("minf", stbl)), udta)
	moov := isoBox("moov", trak, udta)
	in := avifFileWith("avis", false, iloc, moov)
	info, out, err := CheckPicture(in, lim)
	if err != nil || info.Frames != 3 {
		t.Fatalf("%+v %v", info, err)
	}
	assertNoSecrets(t, out)
	if len(out) != len(in) {
		t.Fatalf("output %d bytes, want %d: nothing may move", len(out), len(in))
	}
	if _, _, err := CheckPicture(out, lim); err != nil {
		t.Errorf("emptied output no longer checks: %v", err)
	}
}

// An XMP item declared by an infe of version 0 or 1 (no item type, only a
// content type) is zeroed like one of version 2.
func TestCheckPicture_AVIFVersion0XMPItemZeroed(t *testing.T) {
	// A box of size 0 (to the end of the file) holds the payload.
	payload := []byte("\x00\x00\x00\x00mdat<x>" + xmpSecret + "</x>")
	build := func(off, n uint32) []byte {
		ftyp := isoBox("ftyp", []byte("avif"), u32(0), []byte("avifmif1"))
		infe := isoFullBox("infe", 0, u16(1), u16(0), []byte("XMP\x00application/rdf+xml\x00"))
		iinf := isoFullBox("iinf", 0, u16(1), infe)
		iprp := isoBox("iprp", isoBox("ipco", isoFullBox("ispe", 0, u32(8), u32(6))))
		iloc := isoFullBox("iloc", 0, []byte{0x44, 0x00}, u16(1), ilocEntry(1, off, n))
		return append(ftyp, isoFullBox("meta", 0, iinf, iprp, iloc)...)
	}
	off := uint32(len(build(0, 0)))
	in := append(build(off, uint32(len(payload))), payload...)
	_, out, err := CheckPicture(in, lim)
	if err != nil {
		t.Fatal(err)
	}
	assertNoSecrets(t, out)
}

// A box nested far deeper than any real track structure must be refused,
// not walked by recursion until the stack runs out (a Go stack overflow is
// fatal, not a recoverable panic).
func TestCheckPicture_AVIFDeeplyNestedMoovRefused(t *testing.T) {
	iloc := isoFullBox("iloc", 0, []byte{0x44, 0x00}, u16(0))
	stbl := isoBox("stbl", av01Entry(8, 6), isoBox("stsz", make([]byte, 8), u32(3)), stts(3))
	tkhd := isoFullBox("tkhd", 0, make([]byte, 72), u32(8<<16), u32(6<<16))
	trak := isoBox("trak", tkhd, isoBox("mdia", isoBox("minf", stbl)))
	nest := isoBox("edts")
	for range 200 {
		nest = isoBox("edts", nest)
	}
	moov := isoBox("moov", trak, isoBox("trak", nest))
	if _, _, err := CheckPicture(avifFileWith("avis", false, iloc, moov), lim); !errors.Is(err, ErrMalformed) {
		t.Errorf("%v, want media_malformed", err)
	}
}

// A meta box other than the picture's own that declares items (a second
// top-level meta, or one inside a track) could locate an Exif or XMP item
// in mdat, which emptying the meta box would leave in place: refused.
func TestCheckPicture_AVIFItemsInAnotherMetaRefused(t *testing.T) {
	iloc := isoFullBox("iloc", 0, []byte{0x44, 0x00}, u16(0))
	itemMeta := isoFullBox("meta", 0, isoFullBox("iinf", 0, u16(1),
		isoFullBox("infe", 2, u16(1), u16(0), []byte("Exif"), []byte{0})),
		isoFullBox("iloc", 0, []byte{0x44, 0x00}, u16(1), ilocEntry(1, 0, 4)))
	stbl := isoBox("stbl", av01Entry(8, 6), isoBox("stsz", make([]byte, 8), u32(3)), stts(3))
	tkhd := isoFullBox("tkhd", 0, make([]byte, 72), u32(8<<16), u32(6<<16))
	for name, in := range map[string][]byte{
		"second top-level meta": avifFileWith("avif", false, iloc, itemMeta),
		"meta in a track": avifFileWith("avis", false, iloc,
			isoBox("moov", isoBox("trak", tkhd, itemMeta, isoBox("mdia", isoBox("minf", stbl))))),
	} {
		if _, _, err := CheckPicture(in, lim); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %v, want media_malformed", name, err)
		}
	}
}
