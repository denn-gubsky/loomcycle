package config

import (
	"fmt"
	"math"
	"strings"
	"testing"
)

const (
	lightColors = `        light: { accent: "#0f0e9f", background: "#eff2f4", surface: "#ffffff", text: "#282828" }
`
	darkColors = `        dark: { accent: "#4c60d8", background: "#0e1120", surface: "#181c2f", text: "#e4e7f0" }
`
)

func brandingOf(t *testing.T, branding string) AppBranding {
	t.Helper()
	c, err := loadBrandedClient(t, "", nil, branding)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	cl, ok := c.ResolvedAuth.Client("loomboard")
	if !ok {
		t.Fatal("client not resolved")
	}
	return cl.Branding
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

func TestAuthClientColors_LoadsBothThemesWithTheirDerivedColours(t *testing.T) {
	b := brandingOf(t, lightColors+darkColors)
	if b.Accent != "" || b.Light == nil || b.Dark == nil {
		t.Fatalf("branding = %+v", b)
	}
	if l := *b.Light; l.Accent != "#0f0e9f" || l.Background != "#eff2f4" || l.Surface != "#ffffff" || l.Text != "#282828" || l.AccentText != "#ffffff" {
		t.Fatalf("light = %+v", l)
	}
	// The light accent already reads as a link; the dark one (3.2:1) does not.
	if b.Light.Link != "#0f0e9f" || b.Dark.Link == "#4c60d8" {
		t.Fatalf("links = %s, %s", b.Light.Link, b.Dark.Link)
	}
	for name, c := range map[string]*AppThemeColors{"light": b.Light, "dark": b.Dark} {
		for what, fg := range map[string]string{"link": c.Link, "muted": c.Muted} {
			for _, ground := range []string{c.Surface, c.Background} {
				if got := contrastRatio(fg, ground); got < minTextContrast {
					t.Errorf("%s: derived %s %s on %s = %.2f", name, what, fg, ground, got)
				}
			}
		}
		if !appAccentRE.MatchString(c.Border) || c.Border == c.Surface || c.Muted == c.Text {
			t.Errorf("%s: border %q, muted %q", name, c.Border, c.Muted)
		}
	}
}

// Text only just above the minimum still leaves the derived colours readable.
func TestAuthClientColors_DerivedColoursReadWhenTheTextBarelyDoes(t *testing.T) {
	c := brandingOf(t, `        light: { accent: "#ffff00", background: "#ffffff", surface: "#ffffff", text: "#767676" }
`).Light
	if contrastRatio(c.Link, "#ffffff") < minTextContrast || contrastRatio(c.Muted, "#ffffff") < minTextContrast || c.AccentText != "#000000" {
		t.Fatalf("colours = %+v", c)
	}
}

func TestAuthClientColors_AGivenLinkIsKept(t *testing.T) {
	b := brandingOf(t, strings.Replace(darkColors, " }", `, link: "#a3b2ff" }`, 1))
	if b.Dark.Link != "#a3b2ff" {
		t.Fatalf("link = %s", b.Dark.Link)
	}
}

func TestAuthClientColors_OneThemeOnlyLeavesTheOtherToLoomcycle(t *testing.T) {
	if b := brandingOf(t, darkColors); b.Light != nil || b.Dark == nil {
		t.Fatalf("branding = %+v", b)
	}
	// The single accent serves both the block without one and the other theme.
	b := brandingOf(t, "        accent: \"#1f6feb\"\n"+strings.Replace(lightColors, `accent: "#0f0e9f", `, "", 1))
	if b.Accent != "#1f6feb" || b.Dark != nil || b.Light == nil || b.Light.Accent != "#1f6feb" {
		t.Fatalf("branding = %+v", b)
	}
}

func TestAuthClientColors_ALoadRefusesWhatDoesNotRead(t *testing.T) {
	for name, tc := range map[string]struct {
		branding string
		want     []string
	}{
		"text on surface": {`        dark: { accent: "#4c60d8", background: "#0e1120", surface: "#e4e7f0", text: "#e4e7f0" }
`, []string{"branding.dark", "text #e4e7f0 on surface #e4e7f0", "1.00:1", "4.5:1"}},
		"text on background": {`        light: { accent: "#0f0e9f", background: "#333333", surface: "#ffffff", text: "#282828" }
`, []string{"branding.light", "text #282828 on background #333333", "1.17:1"}},
		"link on surface": {strings.Replace(darkColors, " }", `, link: "#4c60d8" }`, 1),
			[]string{"branding.dark", "link #4c60d8 on surface #181c2f", "3.19:1"}},
		"link on background": {`        light: { accent: "#0f0e9f", background: "#cccccc", surface: "#ffffff", text: "#000000", link: "#767676" }
`, []string{"branding.light", "link #767676 on background #cccccc"}},
		"both accents":       {"        accent: \"#1f6feb\"\n" + lightColors, []string{"branding.light.accent", "branding.accent"}},
		"no accent anywhere": {strings.Replace(lightColors, `accent: "#0f0e9f", `, "", 1), []string{"branding.light.accent", "required"}},
		"missing surface":    {strings.Replace(lightColors, `surface: "#ffffff", `, "", 1), []string{"branding.light.surface", "required"}},
		"empty block":        {"        dark: {}\n", []string{"branding.dark", "required"}},
		"css injection":      {strings.Replace(lightColors, "#ffffff", "#ffffff; background: url(x)", 1), []string{"branding.light.surface", "#rrggbb"}},
		"bad link":           {strings.Replace(lightColors, " }", `, link: blue }`, 1), []string{"branding.light.link", "#rrggbb"}},
	} {
		_, err := loadBrandedClient(t, "", nil, tc.branding)
		if err == nil {
			t.Errorf("%s: the load accepted it", name)
			continue
		}
		for _, w := range append(tc.want, "auth.clients.loomboard") {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: err = %v, want it to name %q", name, err, w)
			}
		}
	}
}
