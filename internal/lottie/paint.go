package lottie

import (
	"math"
	"strconv"
	"strings"

	"golang.org/x/image/colornames"
)

// color is red, green, blue and alpha, each 0 to 1.
type color [4]float64

// parseColor reads a CSS colour. ok is false for one it does not know.
func parseColor(v string) (c color, ok bool) {
	if len(v) > maxValue {
		return c, false
	}
	v = strings.ToLower(strings.TrimSpace(v))
	switch {
	case v == "currentcolor":
		return color{0, 0, 0, 1}, true
	case v == "transparent":
		return color{}, true
	case strings.HasPrefix(v, "#"):
		return hexColor(v[1:])
	case strings.HasPrefix(v, "rgb"), strings.HasPrefix(v, "hsl"):
		return colorCall(v)
	}
	if n, ok := colornames.Map[v]; ok {
		return color{float64(n.R) / 255, float64(n.G) / 255, float64(n.B) / 255, 1}, true
	}
	return c, false
}

func hexColor(h string) (color, bool) {
	if len(h) == 3 || len(h) == 4 {
		var b strings.Builder
		for _, r := range h {
			b.WriteString(strings.Repeat(string(r), 2))
		}
		h = b.String()
	}
	if len(h) == 6 {
		h += "ff"
	}
	n, err := strconv.ParseUint(h, 16, 32)
	if err != nil || len(h) != 8 {
		return color{}, false
	}
	return color{float64(n>>24) / 255, float64(n>>16&255) / 255, float64(n>>8&255) / 255, float64(n&255) / 255}, true
}

// colorCall reads rgb(), rgba(), hsl() and hsla(), with commas or spaces.
func colorCall(v string) (c color, ok bool) {
	name, rest, found := strings.Cut(v, "(")
	body, tail, closed := strings.Cut(rest, ")")
	if !found || !closed || strings.TrimSpace(tail) != "" {
		return c, false
	}
	f := strings.FieldsFunc(body, func(r rune) bool { return r == ',' || r == '/' || r == ' ' })
	if len(f) != 3 && len(f) != 4 {
		return c, false
	}
	c[3] = 1
	if len(f) == 4 {
		if c[3], ok = length(f[3], 1); !ok {
			return c, false
		}
	}
	switch name {
	case "rgb", "rgba":
		for i := range 3 {
			if c[i], ok = length(f[i], 255); !ok {
				return c, false
			}
			c[i] /= 255
		}
	case "hsl", "hsla":
		hue, ok1 := length(strings.TrimSuffix(f[0], "deg"), 360)
		sat, ok2 := length(f[1], 1)
		light, ok3 := length(f[2], 1)
		if !ok1 || !ok2 || !ok3 {
			return c, false
		}
		sat, light = unit(sat), unit(light)
		for i, shift := range []float64{0, 8, 4} {
			k := math.Mod(math.Mod(shift+hue/30, 12)+12, 12)
			c[i] = light - sat*math.Min(light, 1-light)*math.Max(-1, math.Min(math.Min(k-3, 9-k), 1))
		}
	default:
		return c, false
	}
	for i := range c {
		c[i] = unit(c[i])
	}
	return c, true
}

func unit(v float64) float64 { return math.Max(0, math.Min(1, v)) }

type gradientStop struct {
	at    float64
	color color
}

// gradient is a paint that changes over the shape. onto maps the gradient's
// own coordinates to the shape's.
type gradient struct {
	radial     bool
	start, end point // of a radial one: its centre, and a point on its edge
	onto       matrix
	stops      []gradientStop
}

// gradient reads the element id names for a shape with the bounds b. nil with
// no error is a gradient that paints nothing.
func (d *drawing) gradient(n *node, b box) (*gradient, error) {
	bad := refuse(ErrDrawing, "it has a gradient that cannot be read")
	// A gradient may take what it does not say from another.
	attr, stopsOf := map[string]string{}, (*node)(nil)
	for from, hops := n, 0; from != nil && hops < 8; hops++ {
		for k, v := range from.attr {
			if _, has := attr[k]; !has && (from == n || from.name == n.name || strings.HasPrefix(k, "gradient")) {
				attr[k] = v
			}
		}
		if stopsOf == nil && len(from.children) > 0 {
			stopsOf = from
		}
		next := d.ids[strings.TrimPrefix(from.attr["href"], "#")]
		if next != nil && next.name != "linearGradient" && next.name != "radialGradient" {
			break
		}
		from = next
	}
	g := &gradient{radial: n.name == "radialGradient"}
	if stopsOf == nil {
		return nil, nil
	}
	var done bool
	if g.stops, done = d.stops[stopsOf]; !done {
		for _, s := range stopsOf.children {
			if s.name != "stop" {
				continue
			}
			stop, ok := readStop(s)
			if !ok {
				return nil, bad
			}
			if k := len(g.stops); k > 0 {
				stop.at = math.Max(stop.at, g.stops[k-1].at)
			}
			g.stops = append(g.stops, stop)
		}
		d.stops[stopsOf] = g.stops
	}
	if len(g.stops) == 0 {
		return nil, nil
	}
	w, h := d.view.max.x-d.view.min.x, d.view.max.y-d.view.min.y
	onto := identity
	if attr["gradientUnits"] != "userSpaceOnUse" {
		if b.max.x-b.min.x < 1e-9 || b.max.y-b.min.y < 1e-9 {
			return nil, nil // as SVG has it: no box, no paint
		}
		onto = matrix{b.max.x - b.min.x, 0, 0, b.max.y - b.min.y, b.min.x, b.min.y}
		w, h = 1, 1
	}
	t, err := transform(attr["gradientTransform"])
	if err != nil {
		return nil, err
	}
	if g.onto = onto.mul(t); g.onto.flat() {
		return nil, bad
	}
	get := func(name, def string, of float64) float64 {
		v := attr[name]
		if v == "" {
			v = def
		}
		f, ok := length(v, of)
		if !ok {
			err = bad
		}
		return f
	}
	if g.radial {
		g.start = point{get("cx", "50%", w), get("cy", "50%", h)}
		g.end = g.start.add(point{get("r", "50%", math.Hypot(w, h)/math.Sqrt2), 0})
	} else {
		g.start = point{get("x1", "0%", w), get("y1", "0%", h)}
		g.end = point{get("x2", "100%", w), get("y2", "0%", h)}
	}
	if g.start == g.end { // the last colour alone
		g.stops = g.stops[len(g.stops)-1:]
	}
	return g, err
}

func readStop(n *node) (gradientStop, bool) {
	s := gradientStop{color: color{0, 0, 0, 1}}
	ok := true
	if v := n.attr["offset"]; v != "" {
		s.at, ok = length(v, 1)
		s.at = unit(s.at)
	}
	if v := n.attr["stop-color"]; v != "" && ok {
		s.color, ok = parseColor(v)
	}
	if v := n.attr["stop-opacity"]; v != "" && ok {
		var o float64
		o, ok = length(v, 1)
		s.color[3] *= unit(o)
	}
	return s, ok
}

// style is how a leaf is painted: what SVG hands down from element to element.
type style struct {
	fill, stroke               string
	fillOpacity, strokeOpacity float64
	width                      float64
	dash                       []float64
	cap, join, rule            string
	// The tracks that move the paint. An element that names its own paint is
	// not moved by its parent's track.
	fillTrack, strokeTrack, drawTrack *curve
}

var plainStyle = style{fill: "black", stroke: "none", fillOpacity: 1, strokeOpacity: 1, width: 1, cap: "butt", join: "miter", rule: "nonzero"}

func (d *drawing) style(s style, n *node, moves map[string]*curve) (style, error) {
	bad := ""
	number := func(name string, to *float64, of float64) {
		if v := n.attr[name]; v != "" && v != "inherit" {
			f, ok := length(v, of)
			if !ok {
				bad = name
				return
			}
			*to = f
		}
	}
	word := func(name string, to *string) bool {
		v := n.attr[name]
		if v == "" || v == "inherit" {
			return false
		}
		*to = v
		return true
	}
	if word("fill", &s.fill) {
		s.fillTrack = nil
	}
	if word("stroke", &s.stroke) {
		s.strokeTrack = nil
	}
	if len(s.fill) > maxValue || len(s.stroke) > maxValue {
		return s, errPaint
	}
	word("stroke-linecap", &s.cap)
	word("stroke-linejoin", &s.join)
	word("fill-rule", &s.rule)
	number("fill-opacity", &s.fillOpacity, 1)
	number("stroke-opacity", &s.strokeOpacity, 1)
	number("stroke-width", &s.width, math.Hypot(d.view.max.x-d.view.min.x, d.view.max.y-d.view.min.y)/math.Sqrt2)
	if v := n.attr["stroke-dasharray"]; v != "" && v != "inherit" {
		if s.dash = dashes(v); len(s.dash) > maxDashes {
			return s, refuse(ErrDrawing, "a stroke-dasharray has over %d numbers", maxDashes)
		}
		if len(s.dash)%2 == 1 {
			s.dash = append(s.dash, s.dash...)
		}
	}
	if c := moves["fill"]; c != nil {
		s.fillTrack = c
	}
	if c := moves["stroke"]; c != nil {
		s.strokeTrack = c
	}
	if c := moves["draw"]; c != nil {
		s.drawTrack = c
	}
	if bad != "" {
		return s, refuse(ErrDrawing, "a %s is not a plain number", bad)
	}
	return s, nil
}

func dashes(v string) []float64 {
	list := numbers(v)
	sum := 0.0
	for _, n := range list {
		if n < 0 {
			return nil
		}
		sum += n
	}
	if sum == 0 {
		return nil
	}
	return list
}
