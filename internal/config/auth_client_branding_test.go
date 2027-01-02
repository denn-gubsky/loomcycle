package config

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pngLogo is a PNG signature followed by filler: the type is decided by the
// magic bytes alone.
var pngLogo = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0}, 32)...)

// loadBranding loads a client with the given branding block from a directory
// that holds logo (nil: none) as branding/logo.png.
func loadBranding(t *testing.T, logo []byte, branding string) (AppBranding, error) {
	t.Helper()
	dir := t.TempDir()
	if logo != nil {
		if err := os.MkdirAll(filepath.Join(dir, "branding"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeYAML(t, dir, "branding/logo.png", string(logo))
	}
	c, err := Load(writeYAML(t, dir, "c.yaml", clientYAML("kind: public, branding: { "+branding+" }")))
	if err != nil {
		return AppBranding{}, err
	}
	cl, _ := c.ResolvedAuth.Client("forge")
	return cl.Branding, nil
}

func mustBranding(t *testing.T, logo []byte, branding string) AppBranding {
	t.Helper()
	b, err := loadBranding(t, logo, branding)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// theme is a light or dark block whose colours read; change replaces or adds
// keys, an empty value leaves one out.
func theme(name string, change map[string]string) string {
	keys := map[string]string{"accent": "#0f0e9f", "background": "#eff2f4", "surface": "#ffffff", "text": "#282828"}
	if name == "dark" {
		keys = map[string]string{"accent": "#4c60d8", "background": "#0e1120", "surface": "#181c2f", "text": "#e4e7f0"}
	}
	for k, v := range change {
		keys[k] = v
	}
	var b strings.Builder
	for k, v := range keys {
		if v != "" {
			fmt.Fprintf(&b, "%s: %q, ", k, v)
		}
	}
	return name + ": { " + b.String() + " }"
}

func TestAuthClientBranding_LoadsALogo(t *testing.T) {
	// Relative to the config's directory.
	b := mustBranding(t, pngLogo, `logo_file: branding/logo.png, accent: "#1f6feb"`)
	if !bytes.Equal(b.Logo, pngLogo) || b.LogoType != "image/png" || b.Accent != "#1f6feb" || !strings.HasPrefix(b.LogoETag, `"`) || len(b.LogoETag) != 34 {
		t.Errorf("branding = %+v", b)
	}
	abs := writeYAML(t, t.TempDir(), "logo.svg", `<?xml version="1.0"?><!-- logo --><svg xmlns="http://www.w3.org/2000/svg"/>`)
	if b := mustBranding(t, nil, "logo_file: '"+abs+"'"); b.LogoType != "image/svg+xml" || b.Accent != "" {
		t.Errorf("branding = %+v", b)
	}
}

func TestAppLogoType_DecidesByContentNotName(t *testing.T) {
	for want, data := range map[string][]byte{
		"image/png":     pngLogo,
		"image/jpeg":    {0xff, 0xd8, 0xff, 0xe0, 0, 0x10},
		"image/webp":    []byte("RIFF\x10\x00\x00\x00WEBPVP8 "),
		"image/svg+xml": []byte("\xef\xbb\xbf\n<!DOCTYPE svg><svg viewBox='0 0 1 1'><rect/></svg>"),
		"":              []byte("RIFF\x10\x00\x00\x00WAVEfmt "),
	} {
		if got := appLogoType(data); got != want {
			t.Errorf("appLogoType(%q) = %q, want %q", data[:min(len(data), 12)], got, want)
		}
	}
}

func TestAuthClientBranding_ALoadRefuses(t *testing.T) {
	const logo, notAnImage = "logo_file: branding/logo.png", "not a PNG, JPEG, WebP or SVG"
	type m = map[string]string
	for _, tc := range []struct {
		name     string
		logo     []byte
		branding string
		wants    []string
	}{
		{"colour name", nil, "accent: blue", []string{"accent"}},
		{"short hex", nil, `accent: "#fff"`, []string{"accent"}},
		{"css injection", nil, `accent: "#1f6feb; background: url(x)"`, []string{"accent"}},
		{"missing logo", nil, logo, []string{"logo_file"}},
		{"oversized logo", append(bytes.Clone(pngLogo), make([]byte, maxAppLogoBytes)...), logo, []string{"larger than 256 KiB"}},
		{"gif named png", []byte("GIF89a\x01\x00\x01\x00"), logo, []string{notAnImage}},
		{"html", []byte("<html><script>alert(1)</script></html>"), logo, []string{notAnImage}},
		{"text before the svg root", []byte("hello <svg/>"), logo, []string{notAnImage}},
		{"empty logo", []byte{}, logo, []string{"logo.png is empty"}},

		// Theme colours that do not read.
		{"text on surface", nil, theme("dark", m{"surface": "#e4e7f0"}), []string{"branding.dark", "text #e4e7f0 on surface #e4e7f0", "1.00:1", "4.5:1"}},
		{"text on background", nil, theme("light", m{"background": "#333333"}), []string{"branding.light", "text #282828 on background #333333", "1.17:1"}},
		{"link on surface", nil, theme("dark", m{"link": "#4c60d8"}), []string{"branding.dark", "link #4c60d8 on surface #181c2f", "3.19:1"}},
		{"link on background", nil, theme("light", m{"background": "#cccccc", "text": "#000000", "link": "#767676"}), []string{"branding.light", "link #767676 on background #cccccc"}},

		{"both accents", nil, `accent: "#1f6feb", ` + theme("light", nil), []string{"branding.light.accent", "branding.accent"}},
		{"no accent anywhere", nil, theme("light", m{"accent": ""}), []string{"branding.light.accent", "required"}},
		{"missing surface", nil, theme("light", m{"surface": ""}), []string{"branding.light.surface", "required"}},
		{"empty block", nil, "dark: {}", []string{"branding.dark", "required"}},
		{"css injection in a theme", nil, theme("light", m{"surface": "#ffffff; background: url(x)"}), []string{"branding.light.surface", "#rrggbb"}},
		{"bad link", nil, theme("light", m{"link": "blue"}), []string{"branding.light.link", "#rrggbb"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadBranding(t, tc.logo, tc.branding)
			wantError(t, err, append(tc.wants, "auth.clients.forge.branding")...)
		})
	}
}

func TestContrastRatio_MatchesKnownValues(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want float64
	}{
		{"#000000", "#ffffff", 21},
		{"#ffffff", "#ffffff", 1},
		{"#282828", "#ffffff", 14.7},
		{"#282828", "#eff2f4", 13.1},
		{"#ffffff", "#0f0e9f", 13.3},
		{"#e4e7f0", "#181c2f", 13.6},
		{"#e4e7f0", "#0e1120", 15.2},
		{"#ffffff", "#4c60d8", 5.3},
		{"#4c60d8", "#181c2f", 3.2},
	} {
		ab, ba := contrastRatio(tc.a, tc.b), contrastRatio(tc.b, tc.a)
		if math.Abs(ab-tc.want) > 0.06 || ab != ba {
			t.Errorf("contrast(%s, %s) = %.2f / %.2f, want %.1f both ways", tc.a, tc.b, ab, ba, tc.want)
		}
	}
}

// Black or white always reads on an accent, which is why the config check has
// no refusal for the button label.
func TestLabelOn_ReadsOnEveryAccent(t *testing.T) {
	for r := 0; r < 256; r += 5 {
		for g := 0; g < 256; g += 5 {
			for b := 0; b < 256; b += 5 {
				accent := fmt.Sprintf("#%02x%02x%02x", r, g, b)
				if got := contrastRatio(labelOn(accent), accent); got < minTextContrast {
					t.Fatalf("label on %s = %.2f", accent, got)
				}
			}
		}
	}
}

func TestAuthClientBranding_ThemesCarryTheirDerivedColours(t *testing.T) {
	b := mustBranding(t, nil, theme("light", nil)+", "+theme("dark", nil))
	if b.Accent != "" || b.Light == nil || b.Dark == nil {
		t.Fatalf("branding = %+v", b)
	}
	if l := *b.Light; l.Accent != "#0f0e9f" || l.Background != "#eff2f4" || l.Surface != "#ffffff" || l.Text != "#282828" || l.AccentText != "#ffffff" {
		t.Errorf("light = %+v", l)
	}
	// The light accent already reads as a link; the dark one (3.2:1) does not.
	if b.Light.Link != "#0f0e9f" || b.Dark.Link == "#4c60d8" {
		t.Errorf("links = %s, %s", b.Light.Link, b.Dark.Link)
	}
	// Text only just above the minimum still leaves the derived ones readable.
	faint := mustBranding(t, nil, theme("light", map[string]string{"accent": "#ffff00", "background": "#ffffff", "text": "#767676"})).Light
	if faint.AccentText != "#000000" {
		t.Errorf("label on yellow = %s", faint.AccentText)
	}
	for name, c := range map[string]*AppThemeColors{"light": b.Light, "dark": b.Dark, "faint": faint} {
		for what, fg := range map[string]string{"link": c.Link, "muted": c.Muted} {
			for _, ground := range []string{c.Surface, c.Background} {
				if got := contrastRatio(fg, ground); got < minTextContrast {
					t.Errorf("%s: derived %s %s on %s = %.2f", name, what, fg, ground, got)
				}
			}
		}
		if name != "faint" && (!appAccentRE.MatchString(c.Border) || c.Border == c.Surface || c.Muted == c.Text) {
			t.Errorf("%s: border %q, muted %q", name, c.Border, c.Muted)
		}
	}
}

func TestAuthClientBranding_ThemesTakeWhatIsWritten(t *testing.T) {
	if b := mustBranding(t, nil, theme("dark", map[string]string{"link": "#a3b2ff"})); b.Light != nil || b.Dark == nil || b.Dark.Link != "#a3b2ff" {
		t.Errorf("dark alone, with its link = %+v", b)
	}
	// The single accent serves both the block without one and the other theme.
	b := mustBranding(t, nil, `accent: "#1f6feb", `+theme("light", map[string]string{"accent": ""}))
	if b.Accent != "#1f6feb" || b.Dark != nil || b.Light == nil || b.Light.Accent != "#1f6feb" {
		t.Errorf("one accent = %+v", b)
	}
}
