// Package lottie builds a Lottie animation from an SVG drawing and a list of
// motions (RFC IT §4.6). It is a small compiler: a model says which part moves
// and how, and never writes the animation's own JSON, which models write badly.
//
// The drawing goes through internal/svg first, so it holds only what draws.
// The output holds no expression, no picture, no text and none of the
// drawing's own words, only shapes and numbers.
//
// It is one shape layer of nested groups, one per element of the drawing.
// Lottie draws the first of a list on top, SVG the last, so every list is
// written backwards.
package lottie

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/denn-gubsky/loomcycle/internal/svg"
)

// MaxBytes bounds the animation.
const MaxBytes = 2 << 20

const frameRate = 60

// The refusals. Every error Build returns wraps one of them, one of
// internal/svg's, or is a *TargetError. None quotes the drawing.
var (
	ErrDrawing = errors.New("this drawing cannot be animated")
	ErrMotion  = errors.New("the motion cannot be built")
)

func refuse(kind error, format string, args ...any) error {
	return fmt.Errorf("%w: %s", kind, fmt.Sprintf(format, args...))
}

// TargetError is a track whose target is no element that draws. IDs are those
// there are: the drawing's own words, so untrusted.
type TargetError struct {
	Track int
	IDs   []string
}

func (e *TargetError) Error() string {
	return fmt.Sprintf("the motion cannot be built: track %d names no element of the drawing by its id", e.Track)
}

// Animation is a finished Lottie file.
type Animation struct {
	JSON          []byte
	Width, Height int
	// Drawing is the rebuilt SVG it was made from.
	Drawing svg.Drawing
	Notes   []string
}

// Build makes the animation. The same input gives the same bytes.
func Build(src []byte, m Motion) (Animation, error) {
	rebuilt, err := svg.Rebuild(src)
	if err != nil {
		return Animation{}, err
	}
	d, err := readDrawing(rebuilt)
	if err != nil {
		return Animation{}, err
	}
	moves, list, err := readMotion(d, m)
	if err != nil {
		return Animation{}, err
	}
	b := builder{d: d, moves: moves}
	shapes, err := b.element(d.root, plainStyle)
	if err != nil {
		return Animation{}, err
	}
	out := Animation{Width: d.width, Height: d.height, Drawing: rebuilt}
	for _, c := range list {
		if !c.used {
			return Animation{}, refuse(ErrMotion, "track %d changes nothing: %s", c.number, unusedWhy[c.property])
		}
		if m.Loop && !c.returns() {
			out.Notes = append(out.Notes, fmt.Sprintf("track %d ends at another value than it starts with, so the picture jumps when the animation starts over", c.number))
		}
	}
	if out.JSON, err = json.Marshal(d.document(shapes, m)); err != nil {
		return Animation{}, refuse(ErrDrawing, "a number in it is too large")
	}
	if len(out.JSON) > MaxBytes {
		return Animation{}, errTooLong
	}
	return out, nil
}

// unusedWhy is why a track can move nothing, by its property.
var unusedWhy = map[string]string{
	"opacity": drawsNothing, "x": drawsNothing, "y": drawsNothing, "scale": drawsNothing, "rotate": drawsNothing,
	"draw":   "nothing in its element has a stroke",
	"fill":   "every part of its element names a fill of its own; target those parts",
	"stroke": "every part of its element names a stroke of its own, or has no width; target those parts",
}

const drawsNothing = "its element draws nothing"

func (d *drawing) document(shapes []object, m Motion) object {
	// A player shows whole frames. One that repeats goes from the last to the
	// first, where the values meet; one that stops needs a frame more, to stop
	// on the values its tracks end with.
	length := math.Ceil(float64(m.DurationMS) * frameRate / 1000)
	if !m.Loop {
		length++
	}
	vw, vh := d.view.max.x-d.view.min.x, d.view.max.y-d.view.min.y
	k := math.Min(float64(d.width)/vw, float64(d.height)/vh)
	layer := object{"ddd": 0, "ind": 1, "ty": 4, "nm": "drawing", "sr": 1, "ao": 0, "bm": 0, "ip": 0, "op": length, "st": 0, "shapes": shapes,
		"ks": object{"o": still(100), "r": still(0), "a": still(d.view.min.x, d.view.min.y, 0), "s": still(k*100, k*100, 100),
			"p": still((float64(d.width)-vw*k)/2, (float64(d.height)-vh*k)/2, 0)}}
	return object{"v": "5.7.0", "nm": "animation", "ddd": 0, "fr": frameRate, "ip": 0, "op": length, "w": d.width, "h": d.height,
		"assets": []object{}, "layers": []object{layer}}
}

type builder struct {
	d     *drawing
	moves map[*node]map[string]*curve
	// size is at least how many bytes the shapes so far will take. Shapes
	// share what they inherit, so the file can be far longer than its source.
	size int
}

// The least a painted shape takes in the file besides what is counted apart,
// and what a shape's own group adds.
const (
	paintedSize = 250
	shapeSize   = 120
)

// grow counts n parts of the file, of at least each bytes, before they are
// built.
func (b *builder) grow(n, each int) error {
	if b.size += n * each; b.size > MaxBytes {
		return errTooLong
	}
	return nil
}

var (
	errTooLong = refuse(ErrDrawing, "the animation would be over %d bytes; use a simpler drawing", MaxBytes)
	errPaint   = refuse(ErrDrawing, "it has a colour that cannot be read; write colours as #rrggbb")
)

// element is a group or shape of the drawing as Lottie shapes, none for one
// that draws nothing.
func (b *builder) element(n *node, from style) ([]object, error) {
	if definitions[n.name] {
		return nil, nil
	}
	moves := b.moves[n]
	s, err := b.d.style(from, n, moves)
	if err != nil {
		return nil, err
	}
	place := n.place
	var items []object
	if leaves[n.name] {
		if items, err = b.leaf(n, s); err != nil {
			return nil, err
		}
	}
	for _, c := range n.children {
		list, err := b.element(c, s)
		if err != nil {
			return nil, err
		}
		items = append(list, items...)
	}
	if len(items) == 0 || place.flat() {
		return nil, nil
	}
	opacity := 1.0
	if v := n.attr["opacity"]; v != "" {
		o, ok := length(v, 1)
		if !ok {
			return nil, refuse(ErrDrawing, "an opacity is not a plain number")
		}
		opacity = unit(o)
	}
	if c := moves["opacity"]; c != nil {
		opacity = 1 // the track says all of it
	}
	if place != identity || opacity != 1 || n.name != "g" {
		items = []object{group(items, placed(place, opacity))}
	}
	return b.moved(n, moves, items)
}

// moved wraps items in the element's own motion, about the centre of what it
// draws.
func (b *builder) moved(n *node, moves map[string]*curve, items []object) ([]object, error) {
	motion := false
	for _, p := range []string{"opacity", "x", "y", "scale", "rotate"} {
		if c := moves[p]; c != nil {
			motion, c.used = true, true
		}
	}
	if !motion {
		return items, nil
	}
	var c point
	if moves["scale"] != nil || moves["rotate"] != nil {
		var bounds box
		if err := b.d.bounds(n, identity, &bounds); err != nil {
			return nil, err
		}
		c = bounds.center()
	}
	tr := object{"ty": "tr", "a": still(c.x, c.y), "p": still(c.x, c.y), "s": still(100, 100), "r": still(0), "o": still(100)}
	if x, y := moves["x"], moves["y"]; x != nil || y != nil {
		p := object{"s": true, "x": still(c.x), "y": still(c.y)}
		if x != nil {
			p["x"] = x.moving(func(v []float64) []float64 { return []float64{c.x + v[0]} })
		}
		if y != nil {
			p["y"] = y.moving(func(v []float64) []float64 { return []float64{c.y + v[0]} })
		}
		tr["p"] = p
	}
	if m := moves["scale"]; m != nil {
		tr["s"] = m.moving(func(v []float64) []float64 { return []float64{v[0] * 100, v[0] * 100} })
	}
	if m := moves["rotate"]; m != nil {
		tr["r"] = m.moving(times(1))
	}
	if m := moves["opacity"]; m != nil {
		tr["o"] = m.moving(times(100))
	}
	return []object{group(items, tr)}, nil
}

func group(items []object, transform object) object {
	return object{"ty": "gr", "it": append(slices.Clone(items), transform)}
}

func placed(m matrix, opacity float64) object {
	sx, sy, skew, turn := m.parts()
	tr := object{"ty": "tr", "a": still(0, 0), "p": still(m[4], m[5]), "s": still(sx*100, sy*100), "r": still(turn), "o": still(opacity * 100)}
	if math.Abs(skew) > 1e-9 {
		tr["sk"], tr["sa"] = still(skew), still(0)
	}
	return tr
}

// leaf paints a shape: its stroke above its fill, as SVG does.
func (b *builder) leaf(n *node, s style) ([]object, error) {
	lines, err := b.d.outlines(n)
	if err != nil || len(lines) == 0 {
		return nil, err
	}
	var bounds box
	points := 0
	for _, o := range lines {
		o.bounds(&bounds)
		points += len(o.points)
	}
	if err := b.grow(1, shapeSize+points*len("[0,0],[0,0],[0,0],")); err != nil {
		return nil, err
	}
	var out []object
	if s.width > 0 {
		paint, onto, err := b.paint(s.stroke, s.strokeOpacity, s.strokeTrack, bounds, true)
		if err != nil {
			return nil, err
		}
		if paint != nil {
			size := paintedSize + len(s.dash)*len(`{"n":"d","nm":"gap","v":{"a":0,"k":1}},`)
			if s.drawTrack != nil {
				size += len(s.drawTrack.moving(times(100)))
			}
			if err := b.grow(1, size); err != nil {
				return nil, err
			}
			out = append(out, b.stroke(paint, onto, s, lines))
		}
	}
	if n.name == "line" {
		return out, nil // it has no inside
	}
	paint, onto, err := b.paint(s.fill, s.fillOpacity, s.fillTrack, bounds, false)
	if err != nil {
		return nil, err
	}
	if paint != nil {
		if err := b.grow(1, paintedSize); err != nil {
			return nil, err
		}
		paint["r"] = 1
		if s.rule == "evenodd" {
			paint["r"] = 2
		}
		out = append(out, group(append(paths(lines, onto.inverse()), paint), placed(onto, 1)))
	}
	return out, nil
}

func (b *builder) stroke(paint object, onto matrix, s style, lines []outline) object {
	paint["w"] = still(s.width / math.Sqrt(math.Abs(onto.det())))
	paint["lc"] = map[string]int{"round": 2, "square": 3}[s.cap]
	if paint["lc"] == 0 {
		paint["lc"] = 1
	}
	switch s.join {
	case "round":
		paint["lj"] = 2
	case "bevel":
		paint["lj"] = 3
	default:
		paint["lj"], paint["ml"] = 1, 4
	}
	if len(s.dash) > 0 {
		var list []object
		for i, v := range s.dash {
			list = append(list, object{"n": []string{"d", "g"}[i%2], "nm": []string{"dash", "gap"}[i%2], "v": still(v / math.Sqrt(math.Abs(onto.det())))})
		}
		paint["d"] = append(list, object{"n": "o", "nm": "offset", "v": still(0)})
	}
	items := paths(lines, onto.inverse())
	if t := s.drawTrack; t != nil {
		t.used = true
		items = append(items, object{"ty": "tm", "s": still(0), "e": t.moving(times(100)), "o": still(0), "m": 1})
	}
	return group(append(items, paint), placed(onto, 1))
}

func paths(lines []outline, m matrix) (list []object) {
	for _, l := range lines {
		l = l.moved(m)
		in, out, at := [][]number{}, [][]number{}, [][]number{}
		for _, v := range l.points {
			i, o := v.in.sub(v.at), v.out.sub(v.at)
			in, out, at = append(in, array(i.x, i.y)), append(out, array(o.x, o.y)), append(at, array(v.at.x, v.at.y))
		}
		list = append(list, object{"ty": "sh", "ks": object{"a": 0, "k": object{"i": in, "o": out, "v": at, "c": l.closed}}})
	}
	return list
}

// paint is the fill or stroke of a shape, nil for none. A gradient is written
// in its own coordinates, where a stretched circle is round again: onto maps
// them to the shape's.
func (b *builder) paint(value string, opacity float64, track *curve, bounds box, stroke bool) (object, matrix, error) {
	solid, blend := "fl", "gf"
	if stroke {
		solid, blend = "st", "gs"
	}
	if track != nil {
		track.used = true
		c := track.moving(func(v []float64) []float64 { return v })
		return object{"ty": solid, "c": c, "o": still(unit(opacity) * 100)}, identity, b.grow(1, len(c))
	}
	if value == "none" {
		return nil, identity, nil
	}
	id := localID(value)
	if id == "" {
		c, ok := parseColor(value)
		if !ok {
			return nil, identity, errPaint
		}
		return object{"ty": solid, "c": still(c[0], c[1], c[2], 1), "o": still(unit(opacity) * c[3] * 100)}, identity, nil
	}
	n := b.d.ids[id]
	if n == nil || (n.name != "linearGradient" && n.name != "radialGradient") {
		return nil, identity, nil
	}
	g, err := b.d.gradient(n, bounds)
	if g != nil && err == nil {
		err = b.grow(len(g.numbers()), len("0,"))
	}
	if err != nil || g == nil {
		return nil, identity, err
	}
	if len(g.stops) == 1 {
		c := g.stops[0].color
		return object{"ty": solid, "c": still(c[0], c[1], c[2], 1), "o": still(unit(opacity) * c[3] * 100)}, identity, nil
	}
	if stroke {
		// Drawing a line in stretched coordinates would stretch its width.
		if !g.round() {
			if g.radial {
				return nil, identity, refuse(ErrDrawing, "a stroke has a stretched radial gradient; give that gradient gradientUnits=\"userSpaceOnUse\", or the stroke a plain colour")
			}
			g.straighten()
		}
	}
	kind := 1
	if g.radial {
		kind = 2
	}
	return object{"ty": blend, "t": kind, "o": still(unit(opacity) * 100), "s": still(g.start.x, g.start.y), "e": still(g.end.x, g.end.y),
		"g": object{"p": len(g.stops), "k": still(g.numbers()...)}}, g.onto, nil
}

// round reports whether the gradient's coordinates keep a circle round.
func (g *gradient) round() bool {
	m := g.onto
	size := math.Hypot(m[0], m[1])
	return math.Abs(m[0]*m[2]+m[1]*m[3]) < 1e-6*size*size && math.Abs(math.Hypot(m[2], m[3])-size) < 1e-6*size
}

// straighten writes a linear gradient in the shape's own coordinates. Its
// colours run at a right angle to their bands, which stretching tilts, so the
// end is found from the bands and not by moving the old one.
func (g *gradient) straighten() {
	inv, along := g.onto.inverse(), g.end.sub(g.start)
	size := along.x*along.x + along.y*along.y
	grow := point{(along.x*inv[0] + along.y*inv[1]) / size, (along.x*inv[2] + along.y*inv[3]) / size}
	g.start = g.onto.apply(g.start)
	k := grow.x*grow.x + grow.y*grow.y
	g.end, g.onto = g.start.add(point{grow.x / k, grow.y / k}), identity
}

// numbers are the stops as Lottie lists them: every colour with its place,
// then, when one is see-through, every opacity with its place.
func (g *gradient) numbers() (list []float64) {
	clear := false
	for _, s := range g.stops {
		list = append(list, s.at, s.color[0], s.color[1], s.color[2])
		clear = clear || s.color[3] < 1
	}
	if clear {
		for _, s := range g.stops {
			list = append(list, s.at, s.color[3])
		}
	}
	return list
}
