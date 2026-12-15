package fluid

import (
	"encoding/binary"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Tenant fonts (RFC HM Amendment 5 §A5.1, P4): a tenant operator uploads
// WOFF2 faces as a FontDef. The core checks each file's container (the WOFF2
// header and table directory) and never runs the font: the browser's own
// sanitiser (OTS in Chrome and Firefox, WebKit's) is the second check before a
// glyph is drawn. The bounds are D27's.

const (
	// MaxFontFaceBytes bounds one face file (D27).
	MaxFontFaceBytes = 1 << 20
	// MaxFontFaces bounds the faces of one family (D27).
	MaxFontFaces = 8
	// MaxTenantFontBytes bounds the font files one tenant stores (D27).
	MaxTenantFontBytes = 32 << 20
	// MaxFontLicenseBytes bounds a FontDef's license text: a short line such
	// as "OFL-1.1" or "proprietary: licensed to <org>".
	MaxFontLicenseBytes = 256
	// MaxFontFamilyBytes bounds a FontDef's family display name.
	MaxFontFamilyBytes = 64
	// maxFontTables bounds a face's table count. Real fonts carry 10 to 40
	// tables; a count far above that is a malformed or hostile directory.
	maxFontTables = 64
	// maxSfntBytes bounds the decoded font a face declares (totalSfntSize and
	// the sum of its tables' original lengths): a 1 MiB WOFF2 of a large CJK
	// font decodes to a few MiB, so 16 MiB is generous and still refuses a
	// header announcing a decompression bomb.
	maxSfntBytes = 16 << 20
	// maxUnicodeRanges bounds the ranges of one face's unicode_range.
	maxUnicodeRanges = 64
	// maxUnicodeRangeBytes bounds a face's unicode_range text.
	maxUnicodeRangeBytes = 1024
)

// woff2Header is the fixed 48-byte WOFF2 header (W3C WOFF2 §3).
const woff2HeaderBytes = 48

const (
	woff2Signature = 0x774F4632 // "wOF2"
	flavorTrueType = 0x00010000
	flavorCFF      = 0x4F54544F // "OTTO"
	flavorApple    = 0x74727565 // "true"
	flavorTTC      = 0x74746366 // "ttcf"
)

// woff2KnownTags is the WOFF2 known-table list (§4.1), by flag index 0..62;
// index 63 means the tag follows the flags byte.
var woff2KnownTags = [63]string{
	"cmap", "head", "hhea", "hmtx", "maxp", "name", "OS/2", "post", "cvt ", "fpgm",
	"glyf", "loca", "prep", "CFF ", "VORG", "EBDT", "EBLC", "gasp", "hdmx", "kern",
	"LTSH", "PCLT", "VDMX", "vhea", "vmtx", "BASE", "GDEF", "GPOS", "GSUB", "EBSC",
	"JSTF", "MATH", "CBDT", "CBLC", "COLR", "CPAL", "SVG ", "sbix", "acnt", "avar",
	"bdat", "bloc", "bsln", "cvar", "fdsc", "feat", "fmtx", "fvar", "gvar", "hsty",
	"just", "lcar", "mort", "morx", "opbd", "prop", "trak", "Zapf", "Silf", "Glat",
	"Gloc", "Feat", "Sill",
}

// CheckWOFF2 checks data as a WOFF2 face a tenant may store: within
// MaxFontFaceBytes, the "wOF2" signature, a single-font flavour (a collection
// is refused), a header length equal to the file's, a reserved field of zero,
// a table count from 1 to 64, a table directory that parses inside the file
// with no tag twice, compressed data and the metadata and private blocks inside
// the file, and decoded sizes within 16 MiB. It reads the container only; the
// font's tables are never decoded or run.
func CheckWOFF2(data []byte) error {
	if len(data) > MaxFontFaceBytes {
		return invalidf("the face is %d bytes, over %d", len(data), MaxFontFaceBytes)
	}
	if len(data) < woff2HeaderBytes {
		return invalidf("the face is %d bytes, shorter than a WOFF2 header", len(data))
	}
	be := binary.BigEndian
	if be.Uint32(data[0:4]) != woff2Signature {
		return invalidf("the face is not WOFF2 (no wOF2 signature); only WOFF2 is taken")
	}
	switch be.Uint32(data[4:8]) {
	case flavorTrueType, flavorCFF, flavorApple:
	case flavorTTC:
		return invalidf("the face is a font collection; upload each font as its own face")
	default:
		return invalidf("the face's flavour %#08x is not a TrueType or CFF font", be.Uint32(data[4:8]))
	}
	if n := be.Uint32(data[8:12]); int64(n) != int64(len(data)) {
		return invalidf("the face's header says %d bytes, the file is %d", n, len(data))
	}
	numTables := int(be.Uint16(data[12:14]))
	if numTables < 1 || numTables > maxFontTables {
		return invalidf("the face declares %d tables; a font has 1 to %d", numTables, maxFontTables)
	}
	if be.Uint16(data[14:16]) != 0 {
		return invalidf("the face's reserved header field is not zero")
	}
	totalSfnt := be.Uint32(data[16:20])
	totalCompressed := be.Uint32(data[20:24])
	if totalSfnt == 0 || totalSfnt > maxSfntBytes {
		return invalidf("the face declares a decoded size of %d bytes; at most %d", totalSfnt, maxSfntBytes)
	}
	end, err := woff2Directory(data, numTables)
	if err != nil {
		return err
	}
	if totalCompressed == 0 || uint64(end)+uint64(totalCompressed) > uint64(len(data)) {
		return invalidf("the face's compressed data (%d bytes after the directory) runs past the file", totalCompressed)
	}
	for _, blk := range []struct {
		name        string
		off, length uint32
	}{
		{"metadata", be.Uint32(data[28:32]), be.Uint32(data[32:36])},
		{"private data", be.Uint32(data[40:44]), be.Uint32(data[44:48])},
	} {
		if blk.off == 0 && blk.length == 0 {
			continue
		}
		if blk.off < uint32(end) || uint64(blk.off)+uint64(blk.length) > uint64(len(data)) {
			return invalidf("the face's %s block lies outside the file", blk.name)
		}
	}
	return nil
}

// woff2Directory parses the table directory that starts after the header and
// returns the offset just past it.
func woff2Directory(data []byte, numTables int) (int, error) {
	off := woff2HeaderBytes
	seen := make(map[string]bool, numTables)
	var sumOrig uint64
	for i := 0; i < numTables; i++ {
		if off >= len(data) {
			return 0, invalidf("the face's table directory runs past the file (table %d of %d)", i+1, numTables)
		}
		flags := data[off]
		off++
		var tag string
		if idx := flags & 0x3f; idx == 63 {
			if off+4 > len(data) {
				return 0, invalidf("the face's table directory runs past the file (table %d's tag)", i+1)
			}
			tag = string(data[off : off+4])
			off += 4
		} else {
			tag = woff2KnownTags[idx]
		}
		if seen[tag] {
			return 0, invalidf("the face's table directory names %q twice", tag)
		}
		seen[tag] = true
		orig, n, err := readUIntBase128(data[off:])
		if err != nil {
			return 0, invalidf("table %q's length: %v", tag, err)
		}
		off += n
		sumOrig += uint64(orig)
		// A glyf or loca table is transformed under version 0, every other
		// table under a non-zero version (§4.1); a transformed table carries
		// its transformed length too.
		version := flags >> 6
		transformed := version != 0
		if tag == "glyf" || tag == "loca" {
			transformed = version != 3
		}
		if transformed {
			if _, n, err = readUIntBase128(data[off:]); err != nil {
				return 0, invalidf("table %q's transformed length: %v", tag, err)
			}
			off += n
		}
	}
	if sumOrig > maxSfntBytes {
		return 0, invalidf("the face's tables decode to %d bytes; at most %d", sumOrig, maxSfntBytes)
	}
	return off, nil
}

// readUIntBase128 reads a WOFF2 UIntBase128 (§3.1): at most five bytes, no
// leading zero byte, a value within 32 bits.
func readUIntBase128(b []byte) (uint32, int, error) {
	var acc uint32
	for i := 0; i < 5; i++ {
		if i >= len(b) {
			return 0, 0, fmt.Errorf("runs past the file")
		}
		c := b[i]
		if i == 0 && c == 0x80 {
			return 0, 0, fmt.Errorf("a leading zero byte")
		}
		if acc&0xFE000000 != 0 {
			return 0, 0, fmt.Errorf("over 32 bits")
		}
		acc = acc<<7 | uint32(c&0x7f)
		if c&0x80 == 0 {
			return acc, i + 1, nil
		}
	}
	return 0, 0, fmt.Errorf("longer than five bytes")
}

var fontDefNamePattern = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)

// reservedFontNames is every name a FontDef may not take: the design's font
// roles and token names, and each bundled family's name in its hyphenated and
// plain forms (the plain form is the bundled file's stem, as in
// shell/fonts/inter.<hash>.woff2), so a design's font role never reads two
// ways. Derived from fontStacks, whose first family of each role is the
// bundled one; fluid cannot import shell (shell's tests import fluid).
func reservedFontNames() map[string]bool {
	out := map[string]bool{"body": true, "heading": true, "numeric": true}
	for role, stack := range fontStacks {
		out[role] = true
		first := strings.Trim(strings.SplitN(stack, ",", 2)[0], `" `)
		slug := strings.ToLower(strings.ReplaceAll(first, " ", "-"))
		out[slug] = true
		out[strings.ReplaceAll(slug, "-", "")] = true
	}
	return out
}

// ValidateFontDefName refuses a name a FontDef may not take: [a-z0-9-]{1,40},
// and never a bundled font role's or family's name.
func ValidateFontDefName(name string) error {
	if !fontDefNamePattern.MatchString(name) {
		return invalidf("font name %q: lower-case letters, digits and -, 1 to 40", name)
	}
	if reservedFontNames()[name] {
		return invalidf("font name %q is a bundled font role's or family's: choose another name", name)
	}
	return nil
}

// CheckFontFamily checks a FontDef's family display name: 1 to 64 bytes of
// letters, digits, spaces, '-', '_' and '.', starting and ending with a letter
// or digit. It is written into a stylesheet later (P5), so it never carries a
// quote, a backslash or anything else CSS reads as syntax.
func CheckFontFamily(family string) error {
	if family == "" || len(family) > MaxFontFamilyBytes || !utf8.ValidString(family) {
		return invalidf("family: 1 to %d bytes", MaxFontFamilyBytes)
	}
	for i, r := range family {
		ok := unicode.IsLetter(r) || unicode.IsDigit(r)
		edge := i == 0 || i+utf8.RuneLen(r) == len(family)
		if !ok && (edge || !strings.ContainsRune(" -_.", r)) {
			return invalidf("family %q: letters, digits, spaces, - _ and ., starting and ending with a letter or digit", family)
		}
	}
	return nil
}

// CheckFontLicense checks a FontDef's license: required, one line of at most
// MaxFontLicenseBytes printable characters. The core records it and does not
// judge it.
func CheckFontLicense(license string) error {
	if strings.TrimSpace(license) == "" {
		return invalidf("license is required: a short text such as OFL-1.1 or \"proprietary: licensed to <org>\"")
	}
	if len(license) > MaxFontLicenseBytes || !utf8.ValidString(license) {
		return invalidf("license: at most %d bytes", MaxFontLicenseBytes)
	}
	for _, r := range license {
		if !unicode.IsPrint(r) {
			return invalidf("license: one line of printable text")
		}
	}
	return nil
}

// CheckFontFace checks a face's descriptors: weight 100 to 900, style normal
// or italic, and an optional CSS unicode-range.
func CheckFontFace(weight int, style, unicodeRange string) error {
	if weight < 100 || weight > 900 {
		return invalidf("weight %d: 100 to 900", weight)
	}
	if style != "normal" && style != "italic" {
		return invalidf("style %q: normal or italic", style)
	}
	if unicodeRange != "" {
		return checkUnicodeRange(unicodeRange)
	}
	return nil
}

// checkUnicodeRange checks a CSS unicode-range value: comma-separated
// U+<hex>, U+<hex>-<hex> or U+<hex>? (trailing wildcards), each code point at
// most U+10FFFF and every range ascending.
func checkUnicodeRange(s string) error {
	if len(s) > maxUnicodeRangeBytes {
		return invalidf("unicode_range: at most %d bytes", maxUnicodeRangeBytes)
	}
	parts := strings.Split(s, ",")
	if len(parts) > maxUnicodeRanges {
		return invalidf("unicode_range: at most %d ranges", maxUnicodeRanges)
	}
	for _, p := range parts {
		if err := checkUnicodeRangeItem(strings.TrimSpace(p)); err != nil {
			return invalidf("unicode_range %q: %v", strings.TrimSpace(p), err)
		}
	}
	return nil
}

func checkUnicodeRangeItem(p string) error {
	if len(p) < 3 || (p[0] != 'U' && p[0] != 'u') || p[1] != '+' {
		return fmt.Errorf("each range is U+ then hex digits")
	}
	body := p[2:]
	lo, hi, dash := strings.Cut(body, "-")
	if dash {
		a, err := parseCodePoint(lo)
		if err != nil {
			return err
		}
		b, err := parseCodePoint(hi)
		if err != nil {
			return err
		}
		if a > b {
			return fmt.Errorf("the range is descending")
		}
		return nil
	}
	// A single point, or a wildcard range: hex digits then only '?', 1 to 6
	// in all; its lowest point (each ? as 0) must be a code point.
	digits := strings.TrimRight(body, "?")
	if len(body) > 6 || strings.Contains(digits, "?") {
		return fmt.Errorf("1 to 6 hex digits, with ? only at the end")
	}
	_, err := parseCodePoint(digits + strings.Repeat("0", len(body)-len(digits)))
	return err
}

func parseCodePoint(s string) (uint64, error) {
	if s == "" || len(s) > 6 {
		return 0, fmt.Errorf("1 to 6 hex digits")
	}
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("%q is not hex", s)
	}
	if v > 0x10FFFF {
		return 0, fmt.Errorf("U+%s is past U+10FFFF", strings.ToUpper(s))
	}
	return v, nil
}
