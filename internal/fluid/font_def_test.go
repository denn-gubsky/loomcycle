package fluid

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid/shell"
)

// bundledFace is one of the bundled OFL-1.1 faces (shell/fonts, licences
// beside them): a real WOFF2 from fontTools, the valid fixture.
func bundledFace(t *testing.T) []byte {
	t.Helper()
	for _, n := range shell.FontNames() {
		if strings.HasPrefix(n, "inter.") {
			b, _, ok := shell.Font(n)
			if !ok {
				t.Fatal("bundled Inter not readable")
			}
			return append([]byte(nil), b...)
		}
	}
	t.Fatal("no bundled Inter face")
	return nil
}

// tinyWOFF2 builds the smallest container CheckWOFF2 takes: a header, a
// one-table directory (head, untransformed), and compressed bytes. It is not
// a font a browser would draw; the core checks only the container.
func tinyWOFF2(mutate func(h []byte, dir []byte) []byte) []byte {
	h := make([]byte, woff2HeaderBytes)
	dir := []byte{1, 54} // flags: known tag 1 (head), version 0; origLength 54
	body := []byte{1, 2, 3, 4}
	be := binary.BigEndian
	be.PutUint32(h[0:], woff2Signature)
	be.PutUint32(h[4:], flavorTrueType)
	be.PutUint16(h[12:], 1)
	be.PutUint32(h[16:], 12+16+56)
	be.PutUint32(h[20:], uint32(len(body)))
	if mutate != nil {
		dir = mutate(h, dir)
	}
	out := append(append(h, dir...), body...)
	if be.Uint32(h[8:]) == 0 {
		be.PutUint32(out[8:], uint32(len(out)))
	}
	return out
}

func TestCheckWOFF2_TakesEveryBundledFaceAndTheTinyContainer(t *testing.T) {
	for _, n := range shell.FontNames() {
		b, _, _ := shell.Font(n)
		if err := CheckWOFF2(b); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
	if err := CheckWOFF2(tinyWOFF2(nil)); err != nil {
		t.Errorf("tiny container: %v", err)
	}
}

func TestCheckWOFF2_RefusesEveryMalformedContainer(t *testing.T) {
	be := binary.BigEndian
	inter := bundledFace(t)
	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"empty", nil, "shorter than a WOFF2 header"},
		{"over the cap", append(make([]byte, MaxFontFaceBytes), 0), "over"},
		{"woff1", func() []byte { b := tinyWOFF2(nil); copy(b, "wOFF"); return b }(), "not WOFF2"},
		{"ttf", func() []byte { b := tinyWOFF2(nil); be.PutUint32(b, 0x00010000); return b }(), "not WOFF2"},
		{"collection", tinyWOFF2(func(h, d []byte) []byte { be.PutUint32(h[4:], flavorTTC); return d }), "collection"},
		{"unknown flavour", tinyWOFF2(func(h, d []byte) []byte { be.PutUint32(h[4:], 0xdeadbeef); return d }), "flavour"},
		{"length disagrees", tinyWOFF2(func(h, d []byte) []byte { be.PutUint32(h[8:], 9999); return d }), "header says"},
		{"truncated real face", inter[:len(inter)-10], "header says"},
		{"zero tables", tinyWOFF2(func(h, d []byte) []byte { be.PutUint16(h[12:], 0); return d }), "declares 0 tables"},
		{"too many tables", tinyWOFF2(func(h, d []byte) []byte { be.PutUint16(h[12:], 65); return d }), "declares 65 tables"},
		{"reserved set", tinyWOFF2(func(h, d []byte) []byte { be.PutUint16(h[14:], 1); return d }), "reserved"},
		{"sfnt size zero", tinyWOFF2(func(h, d []byte) []byte { be.PutUint32(h[16:], 0); return d }), "decoded size"},
		{"sfnt size bomb", tinyWOFF2(func(h, d []byte) []byte { be.PutUint32(h[16:], maxSfntBytes+1); return d }), "decoded size"},
		{"directory past file", tinyWOFF2(func(h, d []byte) []byte { be.PutUint16(h[12:], 9); return d }), "table"},
		{"tag twice", tinyWOFF2(func(h, d []byte) []byte { be.PutUint16(h[12:], 2); return append(d, 1, 54) }), "twice"},
		{"leading zero base128", tinyWOFF2(func(h, d []byte) []byte { return []byte{1, 0x80, 0x36} }), "leading zero"},
		{"base128 over 32 bits", tinyWOFF2(func(h, d []byte) []byte { return []byte{1, 0x9f, 0xff, 0xff, 0xff, 0x7f} }), "over 32 bits"},
		{"tables decode too big", tinyWOFF2(func(h, d []byte) []byte { return []byte{1, 0x88, 0x80, 0x80, 0x01} }), "decode to"},
		{"compressed past file", tinyWOFF2(func(h, d []byte) []byte { be.PutUint32(h[20:], 1000); return d }), "compressed data"},
		{"metadata past file", tinyWOFF2(func(h, d []byte) []byte { be.PutUint32(h[28:], 50); be.PutUint32(h[32:], 1000); return d }), "metadata"},
		{"private inside header", tinyWOFF2(func(h, d []byte) []byte { be.PutUint32(h[40:], 4); be.PutUint32(h[44:], 4); return d }), "private"},
	}
	for _, c := range cases {
		err := CheckWOFF2(c.data)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error with %q", c.name, err, c.want)
		}
	}
}

// Every bundled font file's stem is a reserved name, so a new bundled family
// cannot be shipped without its name being refused too.
func TestValidateFontDefName_RefusesEveryBundledFileStem(t *testing.T) {
	for _, f := range shell.FontNames() {
		stem := strings.SplitN(f, ".", 2)[0]
		if err := ValidateFontDefName(stem); err == nil {
			t.Errorf("bundled %s: its stem %q was taken", f, stem)
		}
	}
}

func TestValidateFontDefName_RefusesBundledRolesAndFamilies(t *testing.T) {
	for _, ok := range []string{"acme-sans", "brand2", "a", strings.Repeat("x", 40)} {
		if err := ValidateFontDefName(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "Acme", "acme_sans", "acme sans", strings.Repeat("x", 41),
		"sans", "serif", "mono", "display", "readable", "rounded", "system-sans", "body", "heading", "numeric",
		"inter", "nunito", "fraunces", "source-serif-4", "sourceserif4", "jetbrains-mono", "jetbrainsmono",
		"atkinson-hyperlegible-next", "atkinsonhyperlegiblenext"} {
		if err := ValidateFontDefName(bad); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}

func TestCheckFontFace_HoldsWeightStyleAndUnicodeRange(t *testing.T) {
	for _, ur := range []string{"", "U+0000-00FF", "u+0131, U+0152-0153", "U+4??", "U+??????"[:8], "U+10FFFF", "U+0-10FFFF"} {
		if err := CheckFontFace(400, "normal", ur); err != nil {
			t.Errorf("%q: %v", ur, err)
		}
	}
	bad := []struct {
		w     int
		style string
		ur    string
	}{
		{99, "normal", ""}, {901, "normal", ""}, {400, "oblique", ""}, {400, "", ""},
		{400, "normal", "0000-00FF"}, {400, "normal", "U+"}, {400, "normal", "U+00FF-0000"},
		{400, "normal", "U+110000"}, {400, "normal", "U+1234567"}, {400, "normal", "U+4?4"},
		{400, "normal", "U+GG"}, {400, "normal", "U+0000,"}, {400, "normal", "U+0;}body{"},
		{400, "normal", strings.Repeat("U+0,", 65) + "U+0"},
	}
	for _, b := range bad {
		if err := CheckFontFace(b.w, b.style, b.ur); err == nil {
			t.Errorf("%d %q %q was taken", b.w, b.style, b.ur)
		}
	}
}

func TestCheckFontFamilyAndLicense_RefuseCSSSyntaxAndBlankLicense(t *testing.T) {
	for _, ok := range []string{"Acme Sans", "Acme_Sans 2.0", "Шрифт Акме"} {
		if err := CheckFontFamily(ok); err != nil {
			t.Errorf("family %q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", " Acme", "Acme ", `Acme"`, "Acme;}", "Acme\\", "a<b", strings.Repeat("a", 65)} {
		if err := CheckFontFamily(bad); err == nil {
			t.Errorf("family %q was taken", bad)
		}
	}
	if err := CheckFontLicense("OFL-1.1"); err != nil {
		t.Errorf("license: %v", err)
	}
	for _, bad := range []string{"", "   ", "line\nbreak", strings.Repeat("a", MaxFontLicenseBytes+1)} {
		if err := CheckFontLicense(bad); err == nil {
			t.Errorf("license %q was taken", bad)
		}
	}
}
