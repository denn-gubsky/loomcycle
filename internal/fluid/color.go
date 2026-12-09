package fluid

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Colours of a design (RFC HM Amendment 4 §A4.1). The agent writes a colour
// in one of a few CSS notations; the core parses it and keeps only the sRGB
// value it names, written back as #rrggbb or #rrggbbaa. So no text of the
// agent's ever reaches the page's stylesheet, and the contrast check reads
// the colour the page will draw.

// maxColorText bounds a colour as written.
const maxColorText = 64

// Color is an sRGB colour, each channel and alpha from 0 to 1.
type Color struct {
	R, G, B, A float64
}

// Hex is c as the page reads it: #rrggbb, or #rrggbbaa when not opaque.
func (c Color) Hex() string {
	b := func(v float64) int { return int(math.Round(clamp01(v) * 255)) }
	if b(c.A) == 255 {
		return fmt.Sprintf("#%02x%02x%02x", b(c.R), b(c.G), b(c.B))
	}
	return fmt.Sprintf("#%02x%02x%02x%02x", b(c.R), b(c.G), b(c.B), b(c.A))
}

// Over is c drawn over an opaque base: what a reader sees of a colour that
// is not opaque.
func (c Color) Over(base Color) Color {
	return Color{
		R: c.R*c.A + base.R*(1-c.A),
		G: c.G*c.A + base.G*(1-c.A),
		B: c.B*c.A + base.B*(1-c.A),
		A: 1,
	}
}

// luminance is the relative luminance of an opaque colour (WCAG 2.x).
func (c Color) luminance() float64 {
	lin := func(v float64) float64 {
		if v <= 0.04045 {
			return v / 12.92
		}
		return math.Pow((v+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(c.R) + 0.7152*lin(c.G) + 0.0722*lin(c.B)
}

// Contrast is the WCAG 2.x contrast ratio of two opaque colours, 1 to 21.
func Contrast(a, b Color) float64 {
	la, lb := a.luminance(), b.luminance()
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

// ParseColor reads a colour written #rgb, #rgba, #rrggbb, #rrggbbaa,
// rgb(), rgba(), hsl(), hsla() or oklch(), in the space-separated or the
// comma-separated form, with an optional alpha. Anything else, a named
// colour included, is refused: a name is a lookup the core would have to
// keep in step with every browser.
func ParseColor(s string) (Color, error) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > maxColorText {
		return Color{}, fmt.Errorf("a colour is #rrggbb, rgb(), hsl() or oklch(), at most %d characters", maxColorText)
	}
	if strings.HasPrefix(s, "#") {
		return parseHexColor(s[1:])
	}
	open := strings.IndexByte(s, '(')
	if open < 0 || !strings.HasSuffix(s, ")") {
		return Color{}, fmt.Errorf("%q is no colour: write #rrggbb, rgb(), hsl() or oklch()", s)
	}
	fn := strings.ToLower(s[:open])
	args, alpha, err := colorArgs(s[open+1 : len(s)-1])
	if err != nil {
		return Color{}, fmt.Errorf("%s: %v", s, err)
	}
	if len(args) != 3 {
		return Color{}, fmt.Errorf("%s: takes three values and an optional alpha", s)
	}
	var c Color
	switch fn {
	case "rgb", "rgba":
		var v [3]float64
		for i, a := range args {
			if v[i], err = channel(a, 255); err != nil {
				return Color{}, fmt.Errorf("%s: %v", s, err)
			}
		}
		c = Color{R: v[0], G: v[1], B: v[2]}
	case "hsl", "hsla":
		h, err := hue(args[0])
		if err != nil {
			return Color{}, fmt.Errorf("%s: %v", s, err)
		}
		sat, err1 := percent(args[1])
		l, err2 := percent(args[2])
		if err1 != nil || err2 != nil {
			return Color{}, fmt.Errorf("%s: saturation and lightness are percentages", s)
		}
		c = hslColor(h, sat, l)
	case "oklch":
		l, err := channel(args[0], 1)
		if err != nil {
			return Color{}, fmt.Errorf("%s: lightness: %v", s, err)
		}
		ch, err := number(args[1])
		if err != nil || ch < 0 || ch > 0.5 {
			return Color{}, fmt.Errorf("%s: chroma is a number from 0 to 0.5", s)
		}
		h, err := hue(args[2])
		if err != nil {
			return Color{}, fmt.Errorf("%s: %v", s, err)
		}
		c = oklchColor(l, ch, h)
	default:
		return Color{}, fmt.Errorf("%q is no colour function: use rgb(), hsl() or oklch()", fn)
	}
	c.A = 1
	if alpha != "" {
		if c.A, err = channel(alpha, 1); err != nil {
			return Color{}, fmt.Errorf("%s: alpha: %v", s, err)
		}
	}
	return c, nil
}

func parseHexColor(h string) (Color, error) {
	switch len(h) {
	case 3, 4:
		var long strings.Builder
		for _, r := range h {
			long.WriteRune(r)
			long.WriteRune(r)
		}
		h = long.String()
	case 6, 8:
	default:
		return Color{}, fmt.Errorf("#%s: a hex colour has 3, 4, 6 or 8 digits", h)
	}
	v, err := strconv.ParseUint(h, 16, 32)
	if err != nil {
		return Color{}, fmt.Errorf("#%s: not hex digits", h)
	}
	if len(h) == 6 {
		v = v<<8 | 0xff
	}
	return Color{
		R: float64(v>>24&0xff) / 255, G: float64(v>>16&0xff) / 255,
		B: float64(v>>8&0xff) / 255, A: float64(v&0xff) / 255,
	}, nil
}

// colorArgs splits a function's arguments: "a b c", "a b c / d", "a, b, c"
// or "a, b, c, d".
func colorArgs(in string) ([]string, string, error) {
	in = strings.TrimSpace(in)
	if strings.Contains(in, ",") {
		parts := strings.Split(in, ",")
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
			if parts[i] == "" {
				return nil, "", fmt.Errorf("an empty value")
			}
		}
		if len(parts) == 4 {
			return parts[:3], parts[3], nil
		}
		return parts, "", nil
	}
	main, alpha, hasAlpha := strings.Cut(in, "/")
	alpha = strings.TrimSpace(alpha)
	if hasAlpha && alpha == "" {
		return nil, "", fmt.Errorf("an empty alpha")
	}
	return strings.Fields(main), alpha, nil
}

func number(s string) (float64, error) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("%q is not a number", s)
	}
	return f, nil
}

// channel reads a number from 0 to max, or a percentage of max, as 0 to 1.
func channel(s string, max float64) (float64, error) {
	if strings.HasSuffix(s, "%") {
		p, err := percent(s)
		return p, err
	}
	f, err := number(s)
	if err != nil {
		return 0, err
	}
	if f < 0 || f > max {
		return 0, fmt.Errorf("%s is outside 0 to %g", s, max)
	}
	return f / max, nil
}

// percent reads "50%" as 0.5.
func percent(s string) (float64, error) {
	if !strings.HasSuffix(s, "%") {
		return 0, fmt.Errorf("%q is not a percentage", s)
	}
	f, err := number(strings.TrimSuffix(s, "%"))
	if err != nil || f < 0 || f > 100 {
		return 0, fmt.Errorf("%q is not a percentage from 0 to 100", s)
	}
	return f / 100, nil
}

// hue reads an angle in degrees, "deg" optional, as degrees from 0 to 360.
func hue(s string) (float64, error) {
	f, err := number(strings.TrimSuffix(s, "deg"))
	if err != nil {
		return 0, fmt.Errorf("hue %q is not a number of degrees", s)
	}
	f = math.Mod(f, 360)
	if f < 0 {
		f += 360
	}
	return f, nil
}

func hslColor(h, s, l float64) Color {
	k := func(n float64) float64 { return math.Mod(n+h/30, 12) }
	a := s * math.Min(l, 1-l)
	f := func(n float64) float64 {
		return l - a*math.Max(-1, math.Min(k(n)-3, math.Min(9-k(n), 1)))
	}
	return Color{R: f(0), G: f(8), B: f(4)}
}

// oklchColor converts OKLCH to sRGB, clipped into the sRGB gamut.
func oklchColor(l, c, h float64) Color {
	rad := h * math.Pi / 180
	a, b := c*math.Cos(rad), c*math.Sin(rad)
	l_ := l + 0.3963377774*a + 0.2158037573*b
	m_ := l - 0.1055613458*a - 0.0638541728*b
	s_ := l - 0.0894841775*a - 1.2914855480*b
	L, M, S := l_*l_*l_, m_*m_*m_, s_*s_*s_
	gamma := func(v float64) float64 {
		v = clamp01(v)
		if v <= 0.0031308 {
			return 12.92 * v
		}
		return 1.055*math.Pow(v, 1/2.4) - 0.055
	}
	return Color{
		R: gamma(4.0767416621*L - 3.3077115913*M + 0.2309699292*S),
		G: gamma(-1.2684380046*L + 2.6097574011*M - 0.3413193965*S),
		B: gamma(-0.0041960863*L - 0.7034186147*M + 1.7076147010*S),
	}
}

func clamp01(v float64) float64 {
	return math.Max(0, math.Min(1, v))
}
