// Package svg rebuilds an untrusted SVG drawing from an allowlist (RFC IT
// §4.5). It never edits the input: it reads the drawing and writes a new one
// that holds only elements and attributes that draw, and references only to
// the drawing itself. So no script, event handler, style sheet, embedded
// picture, foreign markup or address outside the file can come through.
//
// The page's shell keeps the same lists for a drawing in a surface's tree
// (cleanSVG in internal/fluid/shell/shell.js). One fixture set runs against
// both, and a test compares the lists.
package svg

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

// The bounds on a drawing. Elements and nesting count what is kept.
const (
	MaxBytes    = 1 << 20
	MaxElements = 5000
	MaxDepth    = 32
	// maxDrawn bounds the elements a viewer draws once every reference is
	// followed: ten <use> of ten <use>, ten levels deep, is a small file that
	// draws ten thousand million shapes.
	maxDrawn = 200_000
)

// The refusals. Every error Rebuild returns wraps exactly one of them.
var (
	ErrNotSVG   = errors.New("not an SVG drawing that can be read")
	ErrTooLarge = errors.New("the SVG drawing is too large")
	ErrEmpty    = errors.New("nothing visible is left of the SVG drawing")
)

const namespace = "http://www.w3.org/2000/svg"

// tags are the elements kept, spelled as SVG spells them: another case is
// another name, which draws nothing. A dropped element takes what is inside it
// along.
var tags = set("svg", "g", "path", "circle", "ellipse", "rect", "line", "polyline", "polygon", "text", "tspan",
	"defs", "linearGradient", "radialGradient", "stop", "title", "desc", "clipPath", "mask", "pattern", "use", "symbol",
	"animate", "set", "animateTransform", "animateMotion", "mpath")

// attrs are the attributes kept, by exact name too. Values are checked as well:
// see keepValue.
var attrs = set("viewBox", "width", "height", "x", "y", "x1", "y1", "x2", "y2", "cx", "cy", "r", "rx", "ry",
	"d", "points", "fill", "fill-opacity", "fill-rule", "stroke", "stroke-width", "stroke-opacity", "stroke-linecap",
	"stroke-linejoin", "stroke-dasharray", "opacity", "transform", "id", "class", "offset", "stop-color", "stop-opacity",
	"gradientUnits", "gradientTransform", "font-size", "font-family", "font-weight", "text-anchor", "dominant-baseline",
	"clip-path", "mask", "preserveAspectRatio", "href", "xlink:href", "xmlns", "xmlns:xlink", "role", "aria-label", "patternUnits",
	"stroke-dashoffset", "attributeName", "begin", "end", "dur", "from", "to", "by", "values", "type", "path", "repeatCount", "repeatDur",
	"calcMode", "keyTimes", "keySplines", "keyPoints", "rotate", "additive", "accumulate", "restart")

// animated are the attributes an animation may change: geometry, paint, opacity
// and transform. An address, a style and an event attribute are not among them.
var animated = set("x", "y", "x1", "y1", "x2", "y2", "cx", "cy", "r", "rx", "ry", "width", "height", "viewBox", "d", "points",
	"fill", "fill-opacity", "stroke", "stroke-width", "stroke-opacity", "stroke-dasharray", "stroke-dashoffset", "opacity",
	"transform", "gradientTransform", "offset", "stop-color", "stop-opacity", "font-size")

// animations are the elements that change another one and draw nothing.
var animations = set("animate", "set", "animateTransform", "animateMotion", "mpath")

// shapes draw by themselves; hidden elements draw only where something refers
// to them.
var (
	shapes = set("path", "circle", "ellipse", "rect", "line", "polyline", "polygon", "text", "use")
	hidden = set("defs", "linearGradient", "radialGradient", "clipPath", "mask", "pattern", "symbol")
)

// The names worth telling an author about when they are left out, besides those
// of the lists above.
var (
	leftOutTags  = set("script", "style", "foreignObject", "image", "a", "filter", "marker", "textPath", "switch", "metadata")
	leftOutAttrs = set("style", "filter", "marker-start", "marker-mid", "marker-end", "clip-rule", "stroke-miterlimit",
		"letter-spacing", "font-style", "display", "visibility", "color", "clipPathUnits", "maskUnits")
)

func set(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// Drawing is a rebuilt SVG.
type Drawing struct {
	// SVG is the new file, in UTF-8.
	SVG []byte
	// Width and Height are its natural size in pixels, at least 1 and at most
	// maxSide: its own width and height, or else its viewBox.
	Width, Height int
	// Dropped names what was left out, sorted: an element as <name>, an
	// attribute as name, any event attribute as on*, and "other" for a name
	// not on this package's lists. A model reads it, so it never holds a word
	// of the input's own.
	Dropped []string
}

const maxSide = 4096

// Rebuild writes src anew from the allowlist.
func Rebuild(src []byte) (Drawing, error) {
	if len(src) > MaxBytes {
		return Drawing{}, fmt.Errorf("%w: %d bytes, at most %d", ErrTooLarge, len(src), MaxBytes)
	}
	r := &rebuilder{ids: map[string]*element{}, dropped: map[string]bool{}}
	dec := xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(src, []byte("\xEF\xBB\xBF"))))
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return Drawing{}, unreadable(err)
		}
		if err := r.token(tok, dec); err != nil {
			return Drawing{}, err
		}
	}
	if r.root == nil {
		return Drawing{}, fmt.Errorf("%w: it has no <svg> element", ErrNotSVG)
	}
	if !r.visible {
		return Drawing{}, ErrEmpty
	}
	if _, err := r.drawn(r.root); err != nil {
		return Drawing{}, err
	}
	// Escaping can make the copy longer than its source.
	if r.out.Len() > MaxBytes {
		return Drawing{}, fmt.Errorf("%w: %d bytes once rebuilt, at most %d", ErrTooLarge, r.out.Len(), MaxBytes)
	}
	d := Drawing{SVG: r.out.Bytes(), Dropped: r.droppedNames()}
	d.Width, d.Height = r.size.natural()
	return d, nil
}

// unreadable says where the XML breaks. The decoder's own words quote the input,
// and a model reads this error.
func unreadable(err error) error {
	var syntax *xml.SyntaxError
	if errors.As(err, &syntax) {
		return fmt.Errorf("%w: its XML breaks at line %d", ErrNotSVG, syntax.Line)
	}
	return fmt.Errorf("%w: its XML cannot be read (it must be UTF-8)", ErrNotSVG)
}

// element is what the reference check needs of a kept element.
type element struct {
	name     string
	children []*element
	// refs are the parts drawn once with the element. fill and stroke are the
	// parts that paint it, inherited from its parent unless it names its own
	// (any other value may be one a browser ignores): they are drawn again for
	// every shape they paint.
	refs         []string
	fill, stroke string
	hidden       bool
	// drawn is the element's cost once known; busy marks it as being
	// counted, so one that reaches itself is seen.
	drawn int
	busy  bool
}

type rebuilder struct {
	out     bytes.Buffer
	root    *element
	open    []*element
	ids     map[string]*element
	count   int
	visible bool
	dropped map[string]bool
	size    size
}

func (r *rebuilder) token(tok xml.Token, dec *xml.Decoder) error {
	switch t := tok.(type) {
	case xml.StartElement:
		return r.start(t, dec)
	case xml.EndElement:
		r.out.WriteString("</" + t.Name.Local + ">")
		r.open = r.open[:len(r.open)-1]
	case xml.CharData:
		if len(r.open) == 0 {
			if len(bytes.TrimSpace(t)) > 0 {
				return fmt.Errorf("%w: it has text outside <svg>", ErrNotSVG)
			}
			return nil
		}
		textEscaper.WriteString(&r.out, string(t)) //nolint:errcheck // a bytes.Buffer takes every write
		if top := r.open[len(r.open)-1]; top.name == "text" || top.name == "tspan" {
			r.visible = r.visible || (!top.hidden && len(bytes.TrimSpace(t)) > 0)
		}
	}
	// Comments, processing instructions and the document type are left out.
	return nil
}

func (r *rebuilder) start(t xml.StartElement, dec *xml.Decoder) error {
	name := t.Name.Local
	if len(r.open) == 0 && (r.root != nil || name != "svg") {
		return fmt.Errorf("%w: its root is not a single <svg>", ErrNotSVG)
	}
	if !tags[name] {
		r.drop("<"+name+">", leftOutTags[name])
		if err := dec.Skip(); err != nil {
			return unreadable(err)
		}
		return nil
	}
	if r.count++; r.count > MaxElements {
		return fmt.Errorf("%w: over %d elements", ErrTooLarge, MaxElements)
	}
	if len(r.open) >= MaxDepth {
		return fmt.Errorf("%w: nested over %d deep", ErrTooLarge, MaxDepth)
	}
	el := &element{name: name, hidden: hidden[name]}
	if len(r.open) == 0 {
		r.root = el
	} else {
		parent := r.open[len(r.open)-1]
		parent.children = append(parent.children, el)
		el.hidden = el.hidden || parent.hidden
		el.fill, el.stroke = parent.fill, parent.stroke
	}
	r.open = append(r.open, el)
	// Text counts once it holds some.
	r.visible = r.visible || (shapes[name] && name != "text" && !el.hidden)

	r.out.WriteString("<" + name)
	if r.root == el {
		r.out.WriteString(` xmlns="` + namespace + `"`)
	}
	if err := r.attributes(el, t.Attr); err != nil {
		return err
	}
	r.out.WriteByte('>')
	return nil
}

func (r *rebuilder) attributes(el *element, list []xml.Attr) error {
	seen := map[string]bool{}
	href, follows := "", 0
	for _, a := range list {
		if a.Name.Space == "xmlns" || (a.Name.Space == "" && a.Name.Local == "xmlns") {
			continue // the root gets its own
		}
		// The decoder lets a repeated attribute through; no browser reads
		// such a file.
		if full := a.Name.Space + " " + a.Name.Local; seen[full] {
			return fmt.Errorf("%w: an attribute is given twice", ErrNotSVG)
		} else {
			seen[full] = true
		}
		name := a.Name.Local
		isLink := name == "href" && (a.Name.Space == "" || a.Name.Space == "http://www.w3.org/1999/xlink" || a.Name.Space == "xlink")
		if (a.Name.Space != "" && !isLink) || !attrs[name] || !keepValue(name, a.Value) {
			r.drop(name, attrs[name] || leftOutAttrs[name])
			continue
		}
		if name == "begin" || name == "end" {
			// Each may follow one other animation. Two that follow each other
			// twice over begin more often without end, and Chrome's tab dies.
			n := len(follow.FindAllString(a.Value, -1))
			if follows+n > 1 {
				r.drop(name, true)
				continue
			}
			follows += n
		}
		if isLink {
			href = a.Value // the last of href and xlink:href, as in the shell
			continue
		}
		if name == "id" && r.ids[a.Value] == nil {
			r.ids[a.Value] = el
		}
		to := ""
		if m := localURL.FindStringSubmatch(strings.TrimSpace(a.Value)); m != nil {
			to = m[1]
		}
		switch {
		case to == "":
		case name == "fill":
			el.fill = to
		case name == "stroke":
			el.stroke = to
		default:
			el.refs = append(el.refs, to)
		}
		if el == r.root {
			r.size.read(name, a.Value)
		}
		r.write(name, a.Value)
	}
	if href != "" {
		// An animation's link names what it changes, or the path it follows:
		// nothing more is drawn.
		if !animations[el.name] {
			el.refs = append(el.refs, href[1:])
		}
		r.write("href", href)
	}
	return nil
}

func (r *rebuilder) write(name, value string) {
	r.out.WriteString(" " + name + `="`)
	attrEscaper.WriteString(&r.out, value) //nolint:errcheck // a bytes.Buffer takes every write
	r.out.WriteByte('"')
}

var (
	// An id is matched as it is written, so a reference may not be in any
	// form a browser decodes first, such as #%61.
	localRef = regexp.MustCompile(`^#[A-Za-z0-9_-]+$`)
	localURL = regexp.MustCompile(`(?i)^url\(\s*#([A-Za-z0-9_-]+)\s*\)$`)
	anyURL   = regexp.MustCompile(`(?i)url\s*\(`)
	schemes  = regexp.MustCompile(`(?i)javascript:|data:`)
	inherits = regexp.MustCompile(`(?i)inherit|unset|revert`)
	follow   = regexp.MustCompile(`\.(?:begin|end)`)
	// moment is when an animation begins or ends: times, and the beginning,
	// end or click of a part of the drawing. A browser reads a hyphen in the
	// part's id as a minus.
	moment = regexp.MustCompile(`^` + space + momentItem + `(?:` + space + `;` + space + momentItem + `)*` + space + `(?:;` + space + `)?$`)
)

const (
	space      = `[ \t\r\n]*`
	clock      = `(?:(?:\d+:)?\d\d:\d\d(?:\.\d+)?|(?:\d+(?:\.\d*)?|\.\d+)(?:h|min|s|ms)?)`
	momentItem = `(?:indefinite|(?:[+-]` + space + `)?` + clock + `|[A-Za-z0-9_]+\.(?:begin|end|click)(?:` + space + `[+-]` + space + clock + `)?)`
)

// keepValue reports whether an allowed attribute's value is safe to keep. The
// shell's keepSVGValue is the same function.
func keepValue(name, v string) bool {
	switch {
	case (name == "href" || name == "xlink:href") && !localRef.MatchString(v):
		return false
	case name == "attributeName":
		return animated[v]
	case name == "begin" || name == "end":
		return moment.MatchString(v)
	case (name == "from" || name == "to" || name == "by" || name == "values") && (anyURL.MatchString(v) || inherits.MatchString(v)):
		// Not even a local one, nor the parent's: what an animation paints with
		// is not in the count of what is drawn.
		return false
	case strings.Contains(v, `\`):
		// These attributes are read as CSS, where \75rl( is url(.
		return false
	case anyURL.MatchString(v) && !localURL.MatchString(strings.TrimSpace(v)):
		return false
	case name == "mask" && !localURL.MatchString(strings.TrimSpace(v)) && !strings.EqualFold(strings.TrimSpace(v), "none"):
		// mask takes any CSS image, and image-set("https://…") needs no url().
		return false
	}
	return !schemes.MatchString(v)
}

// drawn is how many elements drawing el takes with every reference followed,
// or more: it never counts too few.
func (r *rebuilder) drawn(el *element) (int, error) {
	if el.drawn > 0 {
		return el.drawn, nil
	}
	if el.busy {
		return 0, fmt.Errorf("%w: a part of it refers to itself", ErrNotSVG)
	}
	el.busy = true
	n, err := r.sum(1, el.children)
	if err != nil {
		return 0, err
	}
	if n, err = r.sum(n, r.parts(el.refs...)); err != nil {
		return 0, err
	}
	if shapes[el.name] || el.name == "tspan" {
		paint, err := r.sum(1, r.parts(el.fill, el.stroke))
		if err != nil {
			return 0, err
		}
		if el.name == "use" {
			n *= paint // it hands its paint to every shape it draws
		} else {
			n += paint - 1
		}
		if n > maxDrawn {
			return 0, errDrawn
		}
	}
	el.busy, el.drawn = false, n
	return n, nil
}

var errDrawn = fmt.Errorf("%w: its references draw over %d elements", ErrTooLarge, maxDrawn)

func (r *rebuilder) sum(n int, list []*element) (int, error) {
	for _, el := range list {
		c, err := r.drawn(el)
		if err != nil {
			return 0, err
		}
		if n += c; n > maxDrawn {
			return 0, errDrawn
		}
	}
	return n, nil
}

// parts are the elements ids name; one that names none draws nothing.
func (r *rebuilder) parts(ids ...string) (list []*element) {
	for _, id := range ids {
		if el := r.ids[id]; el != nil {
			list = append(list, el)
		}
	}
	return list
}

func (r *rebuilder) drop(name string, known bool) {
	switch {
	case known:
	case strings.HasPrefix(name, "on"):
		name = "on*"
	default:
		name = "other"
	}
	r.dropped[name] = true
}

func (r *rebuilder) droppedNames() []string {
	var out []string
	for n := range r.dropped {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// A carriage return, and any white space in an attribute, is changed by the
// next reader unless it is written as a reference.
var (
	textEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\r", "&#xD;")
	attrEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "\r", "&#xD;", "\n", "&#xA;", "\t", "&#x9;")
)
