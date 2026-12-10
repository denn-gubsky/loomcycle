package shell

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// fontBudget is the most the bundled fonts and their licences may add to
// the binary (RFC HM Amendment 4, §A4.4, D21: within 2 MiB). This test is
// the binary-size check CI runs (§A4.13 P2).
const fontBudget = 2 << 20

// The six families D21 ruled, by the family name the design's font stacks
// name first (fluid's fontStacks), and the file each is served from.
var ruledFamilies = map[string]string{
	"Inter":                      "inter",
	"Source Serif 4":             "sourceserif4",
	"JetBrains Mono":             "jetbrainsmono",
	"Nunito":                     "nunito",
	"Fraunces":                   "fraunces",
	"Atkinson Hyperlegible Next": "atkinsonhyperlegiblenext",
}

func fontNames(t *testing.T) []string {
	t.Helper()
	entries, err := fs.ReadDir(fonts, "fonts")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func TestFonts_StayWithinTheBinaryBudget(t *testing.T) {
	total := 0
	for _, n := range fontNames(t) {
		b, err := fonts.ReadFile("fonts/" + n)
		if err != nil {
			t.Fatal(err)
		}
		total += len(b)
	}
	if total == 0 || total > fontBudget {
		t.Errorf("the bundled fonts and licences are %d bytes, want 1 to %d", total, fontBudget)
	}
	t.Logf("bundled fonts: %d bytes of %d", total, fontBudget)
}

// Each family ships one woff2 whose name carries the first 12 hex digits of
// its content's SHA-256 (which is what lets the core cache it for a year),
// and its SIL OFL licence beside it.
func TestFonts_EachFamilyShipsAHashNamedFileAndItsLicence(t *testing.T) {
	named := regexp.MustCompile(`^([a-z0-9]+)\.([0-9a-f]{12})\.woff2$`)
	files := map[string]bool{}
	for _, n := range fontNames(t) {
		if strings.HasSuffix(n, "-OFL.txt") {
			b, _ := fonts.ReadFile("fonts/" + n)
			if !strings.Contains(string(b), "SIL Open Font License, Version 1.1") {
				t.Errorf("%s is not the SIL OFL 1.1", n)
			}
			continue
		}
		m := named.FindStringSubmatch(n)
		if m == nil {
			t.Errorf("%s: want <family>.<12 hex>.woff2", n)
			continue
		}
		b, _ := fonts.ReadFile("fonts/" + n)
		if sum := sha256.Sum256(b); hex.EncodeToString(sum[:])[:12] != m[2] {
			t.Errorf("%s: its name's hash is not its content's (%s)", n, hex.EncodeToString(sum[:])[:12])
		}
		if string(b[:4]) != "wOF2" {
			t.Errorf("%s is not a woff2 file", n)
		}
		files[m[1]] = true
	}
	for fam, file := range ruledFamilies {
		if !files[file] {
			t.Errorf("%s: no %s.<hash>.woff2", fam, file)
		}
		if _, _, ok := Font(file + "-OFL.txt"); !ok {
			t.Errorf("%s: no %s-OFL.txt", fam, file)
		}
	}
	if len(files) != len(ruledFamilies) {
		t.Errorf("%d font files, want the %d ruled families", len(files), len(ruledFamilies))
	}
}

// shell.css declares one face per ruled family, from a file that exists,
// with font-display: swap; and every bundled file is declared, so none is
// dead weight in the binary.
func TestShellCSS_DeclaresEachBundledFontOnce(t *testing.T) {
	css, _, _ := Asset("/shell.css")
	face := regexp.MustCompile(`@font-face \{ font-family: "([^"]+)";[^}]*?font-display: swap;[^}]*?src: url\("\./_fluid/fonts/([^"]+)"\) format\("woff2"\);[^}]*\}`)
	declared := map[string]string{}
	for _, m := range face.FindAllStringSubmatch(string(css), -1) {
		if _, dup := declared[m[1]]; dup {
			t.Errorf("%s is declared twice", m[1])
		}
		declared[m[1]] = m[2]
	}
	if n := strings.Count(string(css), "@font-face"); n != len(declared) {
		t.Errorf("%d @font-face rules, %d of them read", n, len(declared))
	}
	for fam, file := range ruledFamilies {
		got, ok := declared[fam]
		if !ok {
			t.Errorf("shell.css declares no %q", fam)
			continue
		}
		if !strings.HasPrefix(got, file+".") {
			t.Errorf("%q is served from %s, want %s.<hash>.woff2", fam, got, file)
		}
		if _, ct, ok := Font(got); !ok || ct != "font/woff2" {
			t.Errorf("%q names %s, which is not bundled", fam, got)
		}
	}
	if len(declared) != len(ruledFamilies) {
		t.Errorf("shell.css declares %d families, want %d", len(declared), len(ruledFamilies))
	}
}

// Font serves only the bundled files, by their bare names.
func TestFont_ServesTheBundledFilesAndNothingElse(t *testing.T) {
	for _, n := range fontNames(t) {
		if b, _, ok := Font(n); !ok || len(b) == 0 {
			t.Errorf("Font(%q) refused a bundled file", n)
		}
	}
	for _, n := range []string{"", ".", "..", "../shell.js", "fonts/inter.129128c3830a.woff2", "x.woff2", "shell.css", "README.md", "inter.woff", `..\shell.go`} {
		if _, _, ok := Font(n); ok {
			t.Errorf("Font(%q) served something", n)
		}
	}
}
