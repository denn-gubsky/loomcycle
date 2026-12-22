package lottie

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/svg"
)

// maxNumber bounds every number read, so no sum of them leaves float64.
const maxNumber = 1e7

// The bounds on what many shapes may share, so that reading it again for each
// stays cheap: the length of a number or a paint, the calls of a transform and
// the entries of a dash list.
const (
	maxValue      = 200
	maxTransforms = 64
	maxDashes     = 64
)

// node is an element of the drawing.
type node struct {
	name     string
	attr     map[string]string
	children []*node
	// place is its transform attribute.
	place matrix
}

// drawing is the SVG as read.
type drawing struct {
	root *node
	// ids are all its elements by id. drawn are those that draw, which a track
	// may target: one with no id is named by its kind and its place among
	// those of that kind, as path-3.
	ids   map[string]*node
	drawn []string
	kinds map[string]int
	// shapes keeps the outlines read so far, stops each gradient's.
	shapes map[*node][]outline
	stops  map[*node][]gradientStop
	// view is the part of the drawing that is seen.
	view          box
	width, height int
}

// The elements by what is done with them. A definition draws only where
// something points at it.
var (
	groups      = map[string]bool{"svg": true, "g": true}
	leaves      = map[string]bool{"path": true, "rect": true, "circle": true, "ellipse": true, "line": true, "polyline": true, "polygon": true}
	definitions = map[string]bool{"defs": true, "title": true, "desc": true, "linearGradient": true, "radialGradient": true, "stop": true, "clipPath": true, "mask": true, "pattern": true, "symbol": true}
)

// readDrawing reads what svg.Rebuild wrote, so its XML is sound and bounded.
func readDrawing(d svg.Drawing) (*drawing, error) {
	out := &drawing{ids: map[string]*node{}, kinds: map[string]int{}, shapes: map[*node][]outline{}, stops: map[*node][]gradientStop{}}
	var open []*node
	dec := xml.NewDecoder(bytes.NewReader(d.SVG))
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			n := &node{name: t.Name.Local, attr: map[string]string{}}
			for _, a := range t.Attr {
				n.attr[a.Name.Local] = strings.TrimSpace(a.Value)
			}
			if id := n.attr["id"]; id != "" && out.ids[id] == nil {
				out.ids[id] = n
			}
			if len(open) == 0 {
				out.root = n
			} else {
				parent := open[len(open)-1]
				parent.children = append(parent.children, n)
			}
			open = append(open, n)
		case xml.EndElement:
			open = open[:len(open)-1]
		}
	}
	if out.root == nil {
		return nil, refuse(ErrDrawing, "it cannot be read")
	}
	delete(out.root.attr, "transform") // SVG 1.1 has none there, and viewers differ
	refused := map[string]bool{}
	if err := out.check(out.root, refused); err != nil {
		return nil, err
	}
	if len(refused) > 0 {
		var names []string
		for n := range refused {
			names = append(names, n)
		}
		slices.Sort(names)
		return nil, refuse(ErrDrawing, "it uses %s, which an animation cannot hold; draw it with paths and shapes in plain colours or gradients instead", strings.Join(names, ", "))
	}
	out.size(d)
	return out, nil
}

// check collects what cannot be turned into an animation, and names and places
// what draws.
func (d *drawing) check(n *node, refused map[string]bool) (err error) {
	switch {
	case definitions[n.name]:
		return nil
	case n != d.root && !groups[n.name] && !leaves[n.name], n != d.root && n.name == "svg":
		refused["<"+n.name+">"] = true
		return nil
	}
	if n.place, err = transform(n.attr["transform"]); err != nil {
		return err
	}
	for _, a := range []string{"clip-path", "mask"} {
		if v := n.attr[a]; v != "" && v != "none" {
			refused[a] = true
		}
	}
	for _, a := range []string{"fill", "stroke"} {
		if to := d.ids[localID(n.attr[a])]; to != nil && to.name == "pattern" {
			refused["<pattern>"] = true
		}
	}
	d.kinds[n.name]++
	id := n.attr["id"]
	if name := fmt.Sprintf("%s-%d", n.name, d.kinds[n.name]); id == "" && d.ids[name] == nil {
		id, d.ids[name] = name, n
	}
	if id != "" && d.ids[id] == n {
		d.drawn = append(d.drawn, id)
	}
	for _, c := range n.children {
		if err := d.check(c, refused); err != nil {
			return err
		}
	}
	return nil
}

func (d *drawing) size(s svg.Drawing) {
	w, h := float64(s.Width), float64(s.Height)
	d.view = box{max: point{w, h}, some: true}
	// A large drawing is scaled down, and s has the size after that.
	if rw, rh := pixels(d.root.attr["width"]), pixels(d.root.attr["height"]); rw > 0 && rh > 0 {
		d.view.max = point{rw, rh}
	}
	if v := numbers(d.root.attr["viewBox"]); len(v) == 4 && v[2] > 0 && v[3] > 0 {
		d.view = box{min: point{v[0], v[1]}, max: point{v[0] + v[2], v[1] + v[3]}, some: true}
		// The seen part decides the shape: an animation has no other way to
		// fit one into a frame of another shape.
		if v[2]/v[3] > w/h {
			h = w * v[3] / v[2]
		} else {
			w = h * v[2] / v[3]
		}
	}
	d.width, d.height = max(1, int(math.Round(w))), max(1, int(math.Round(h)))
}

// pixels reads a plain length, 0 for any other.
func pixels(v string) float64 {
	if f, ok := length(v, 0); ok {
		return f
	}
	return 0
}

var localURL = regexp.MustCompile(`(?i)^url\(\s*#([A-Za-z0-9_-]+)\s*\)$`)

func localID(v string) string {
	if m := localURL.FindStringSubmatch(v); m != nil {
		return m[1]
	}
	return ""
}

// length reads a length in the drawing's units; of is what 100% is.
func length(v string, of float64) (float64, bool) {
	if len(v) > maxValue {
		return 0, false
	}
	v = strings.TrimSpace(v)
	percent := strings.HasSuffix(v, "%")
	v = strings.TrimSuffix(strings.TrimSuffix(v, "%"), "px")
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(f) || math.Abs(f) > maxNumber {
		return 0, false
	}
	if percent {
		f *= of / 100
	}
	return f, true
}

// outlines is the shape a leaf draws, in its own coordinates.
func (d *drawing) outlines(n *node) ([]outline, error) {
	if out, done := d.shapes[n]; done {
		return out, nil
	}
	w, h := d.view.max.x-d.view.min.x, d.view.max.y-d.view.min.y
	bad := ""
	get := func(name string, of float64) float64 {
		v := n.attr[name]
		if v == "" || v == "auto" {
			return 0
		}
		f, ok := length(v, of)
		if !ok {
			bad = name
		}
		return f
	}
	diagonal := math.Hypot(w, h) / math.Sqrt2
	var out []outline
	switch n.name {
	case "path":
		out = path(n.attr["d"])
	case "polyline", "polygon":
		out = polygon(numbers(n.attr["points"]), n.name == "polygon")
	case "line":
		out = polygon([]float64{get("x1", w), get("y1", h), get("x2", w), get("y2", h)}, false)
	case "circle":
		if r := get("r", diagonal); r > 0 {
			out = ellipse(point{get("cx", w), get("cy", h)}, r, r)
		}
	case "ellipse":
		if rx, ry := get("rx", w), get("ry", h); rx > 0 && ry > 0 {
			out = ellipse(point{get("cx", w), get("cy", h)}, rx, ry)
		}
	case "rect":
		rx, ry := get("rx", w), get("ry", h)
		if n.attr["rx"] == "" {
			rx = ry
		} else if n.attr["ry"] == "" {
			ry = rx
		}
		if rw, rh := get("width", w), get("height", h); rw > 0 && rh > 0 {
			out = rectangle(get("x", w), get("y", h), rw, rh, rx, ry)
		}
	}
	if bad != "" {
		return nil, refuse(ErrDrawing, "the %s of a <%s> is not a plain number or a percentage", bad, n.name)
	}
	d.shapes[n] = out
	return out, nil
}

var transformCall = regexp.MustCompile(`^[\s,]*(matrix|translate|scale|rotate|skewX|skewY)\s*\(([^()]*)\)`)

func transform(v string) (matrix, error) {
	m := identity
	calls := 0
	for rest := v; strings.Trim(rest, " \t\r\n,") != ""; calls++ {
		if calls == maxTransforms || len(rest) > maxTransforms*maxValue {
			return m, errTransform
		}
		c := transformCall.FindStringSubmatch(rest)
		if c == nil {
			return m, errTransform
		}
		rest = rest[len(c[0]):]
		a := numbers(c[2])
		step, ok := oneTransform(c[1], a)
		if !ok {
			return m, errTransform
		}
		m = m.mul(step)
	}
	for _, x := range m {
		if math.IsNaN(x) || math.Abs(x) > maxNumber*maxNumber {
			return m, errTransform
		}
	}
	return m, nil
}

var errTransform = refuse(ErrDrawing, "it has a transform that cannot be read")

func oneTransform(name string, a []float64) (matrix, bool) {
	n := len(a)
	switch {
	case name == "matrix" && n == 6:
		return matrix(a), true
	case name == "translate" && n == 1:
		return matrix{1, 0, 0, 1, a[0], 0}, true
	case name == "translate" && n == 2:
		return matrix{1, 0, 0, 1, a[0], a[1]}, true
	case name == "scale" && n == 1:
		return matrix{a[0], 0, 0, a[0], 0, 0}, true
	case name == "scale" && n == 2:
		return matrix{a[0], 0, 0, a[1], 0, 0}, true
	case name == "rotate" && (n == 1 || n == 3):
		sin, cos := math.Sincos(a[0] * math.Pi / 180)
		m := matrix{cos, sin, -sin, cos, 0, 0}
		if n == 3 {
			m = matrix{1, 0, 0, 1, a[1], a[2]}.mul(m).mul(matrix{1, 0, 0, 1, -a[1], -a[2]})
		}
		return m, true
	case name == "skewX" && n == 1:
		return matrix{1, 0, math.Tan(a[0] * math.Pi / 180), 1, 0, 0}, true
	case name == "skewY" && n == 1:
		return matrix{1, math.Tan(a[0] * math.Pi / 180), 0, 1, 0, 0}, true
	}
	return identity, false
}

// bounds adds what n draws, seen through m, to b. Unpainted shapes count, as
// in a browser.
func (d *drawing) bounds(n *node, m matrix, b *box) error {
	m = m.mul(n.place)
	if leaves[n.name] {
		list, err := d.outlines(n)
		if err != nil {
			return err
		}
		for _, o := range list {
			o.moved(m).bounds(b)
		}
	}
	for _, c := range n.children {
		if groups[c.name] || leaves[c.name] {
			if err := d.bounds(c, m, b); err != nil {
				return err
			}
		}
	}
	return nil
}
