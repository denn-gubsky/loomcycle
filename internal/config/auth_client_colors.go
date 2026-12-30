package config

import (
	"fmt"
	"math"
	"strconv"
)

// A config client's colours for one theme of loomcycle's sign-in pages (RFC
// JJ). The operator gives four; the rest are derived here, once, when the
// config loads, so the page only has to paint what it is sent.

// minTextContrast is the WCAG AA contrast ratio for text.
const minTextContrast = 4.5

// AuthClientColors is a config client's `branding.light` or `branding.dark`.
type AuthClientColors struct {
	// Accent may be left out only when the client sets the single
	// branding.accent, which then serves this theme too.
	Accent     string `yaml:"accent,omitempty" json:"accent,omitempty"`
	Background string `yaml:"background,omitempty" json:"background,omitempty"`
	Surface    string `yaml:"surface,omitempty" json:"surface,omitempty"`
	Text       string `yaml:"text,omitempty" json:"text,omitempty"`
	// Link is optional: derived from the accent when it is not given.
	Link string `yaml:"link,omitempty" json:"link,omitempty"`
}

// AppThemeColors is one theme's colours as a sign-in page receives them, each
// #rrggbb: the given ones, and the derived ones, which always read.
type AppThemeColors struct {
	Accent     string `json:"accent"`
	AccentText string `json:"accent_text"`
	Background string `json:"background"`
	Surface    string `json:"surface"`
	Text       string `json:"text"`
	Muted      string `json:"muted"`
	Border     string `json:"border"`
	Link       string `json:"link"`
}

// AppColors is a client's colours per theme; nil for a theme without any.
type AppColors struct {
	Light *AppThemeColors `json:"light,omitempty"`
	Dark  *AppThemeColors `json:"dark,omitempty"`
}

// resolveAppThemeColors checks one theme's block and derives the rest. single
// is the client's branding.accent, "" when it has none.
func resolveAppThemeColors(where, single string, b *AuthClientColors) (*AppThemeColors, error) {
	if b == nil {
		return nil, nil
	}
	accent := b.Accent
	switch {
	case accent != "" && single != "":
		return nil, fmt.Errorf("%s.accent: branding.accent already sets the accent of both themes; keep one of the two", where)
	case accent == "":
		accent = single
	}
	for _, f := range []struct{ key, v string }{
		{"accent", accent}, {"background", b.Background}, {"surface", b.Surface}, {"text", b.Text}, {"link", b.Link},
	} {
		if f.v == "" {
			if f.key == "link" {
				continue
			}
			return nil, fmt.Errorf("%s.%s is required", where, f.key)
		}
		if !appAccentRE.MatchString(f.v) {
			return nil, fmt.Errorf("%s.%s: %q is not a colour of the form #rrggbb", where, f.key, f.v)
		}
	}
	// The button label needs no check: black or white reads on any accent
	// (labelOn).
	pairs := [][4]string{{"text", b.Text, "surface", b.Surface}, {"text", b.Text, "background", b.Background}}
	if b.Link != "" {
		pairs = append(pairs, [4]string{"link", b.Link, "surface", b.Surface}, [4]string{"link", b.Link, "background", b.Background})
	}
	for _, p := range pairs {
		if got := contrastRatio(p[1], p[3]); got < minTextContrast {
			return nil, fmt.Errorf("%s: %s %s on %s %s has a contrast of %.2f:1; it must be at least %.1f:1",
				where, p[0], p[1], p[2], p[3], got, minTextContrast)
		}
	}
	reads := func(c string) bool {
		return contrastRatio(c, b.Surface) >= minTextContrast && contrastRatio(c, b.Background) >= minTextContrast
	}
	out := &AppThemeColors{Accent: accent, AccentText: labelOn(accent), Background: b.Background, Surface: b.Surface,
		Text: b.Text, Border: mixColors(b.Surface, b.Text, 18), Link: b.Link}
	// Both searches end at the text itself, which was just checked.
	for p := 35; ; p-- {
		if out.Muted = mixColors(b.Text, b.Surface, p); p == 0 || reads(out.Muted) {
			break
		}
	}
	for p := 0; out.Link == ""; p++ {
		if c := mixColors(accent, b.Text, p); p == 100 || reads(c) {
			out.Link = c
		}
	}
	return out, nil
}

// labelOn is the button label for an accent: white or black, whichever reads
// better. One of them always reaches 4.58:1 (the square root of 21).
func labelOn(accent string) string {
	if contrastRatio("#ffffff", accent) >= contrastRatio("#000000", accent) {
		return "#ffffff"
	}
	return "#000000"
}

// contrastRatio is the WCAG 2 contrast ratio of two #rrggbb colours, 1 to 21.
func contrastRatio(a, b string) float64 {
	la, lb := luminance(a), luminance(b)
	return (max(la, lb) + 0.05) / (min(la, lb) + 0.05)
}

// luminance is the WCAG relative luminance of a #rrggbb colour.
func luminance(c string) float64 {
	var l float64
	for i, w := range []float64{0.2126, 0.7152, 0.0722} {
		v := float64(colorChannel(c, i)) / 255
		if v <= 0.04045 {
			v /= 12.92
		} else {
			v = math.Pow((v+0.055)/1.055, 2.4)
		}
		l += w * v
	}
	return l
}

// mixColors moves a toward b by percent, channel by channel.
func mixColors(a, b string, percent int) string {
	var ch [3]int
	for i := range ch {
		ch[i] = (colorChannel(a, i)*(100-percent) + colorChannel(b, i)*percent + 50) / 100
	}
	return fmt.Sprintf("#%02x%02x%02x", ch[0], ch[1], ch[2])
}

// colorChannel is channel i (red, green, blue) of a colour appAccentRE has
// matched.
func colorChannel(c string, i int) int {
	v, _ := strconv.ParseUint(c[1+2*i:3+2*i], 16, 8)
	return int(v)
}
