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

// tags are the elements kept, in lower case. A dropped element takes what is
// inside it along.
var tags = set("svg", "g", "path", "circle", "ellipse", "rect", "line", "polyline", "polygon", "text", "tspan",
	"defs", "lineargradient", "radialgradient", "stop", "title", "desc", "clippath", "mask", "pattern", "use", "symbol")

// attrs are the attributes kept, in lower case. Values are checked too: see
// keepValue.
var attrs = set("viewbox", "width", "height", "x", "y", "x1", "y1", "x2", "y2", "cx", "cy", "r", "rx", "ry",
	"d", "points", "fill", "fill-opacity", "fill-rule", "stroke", "stroke-width", "stroke-opacity", "stroke-linecap",
	"stroke-linejoin", "stroke-dasharray", "opacity", "transform", "id", "class", "offset", "stop-color", "stop-opacity",
	"gradientunits", "gradienttransform", "font-size", "font-family", "font-weight", "text-anchor", "dominant-baseline",
	"clip-path", "mask", "preserveaspectratio", "href", "xlink:href", "xmlns", "xmlns:xlink", "role", "aria-label", "patternunits")

// shapes draw by themselves; hidden elements draw only where something refers
// to them.
var (
	shapes = set("path", "circle", "ellipse", "rect", "line", "polyline", "polygon", "text", "use")
	hidden = set("defs", "lineargradient", "radialgradient", "clippath", "mask", "pattern", "symbol")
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
	// Dropped names what was left out, sorted, at most maxDropped of them:
	// an element as <name>, an attribute as name. The names are the input's.
	Dropped []string
}

const (
	maxDropped     = 20
	maxDroppedName = 40
)

// Rebuild writes src anew from the allowlist.
func Rebuild(src []byte) (Drawing, error) {
	if len(src) > MaxBytes {
		return Drawing{}, fmt.Errorf("%w: %d bytes, at most %d", ErrTooLarge, len(src), MaxBytes)
	}
	r := &rebuilder{ids: map[string]*element{}, dropped: map[string]bool{}}
	dec := xml.NewDecoder(bytes.NewReader(src))
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return Drawing{}, fmt.Errorf("%w: %w", ErrNotSVG, err)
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
	return Drawing{SVG: r.out.Bytes(), Dropped: r.droppedNames()}, nil
}

// element is what the reference check needs of a kept element.
type element struct {
	name     string
	children []*element
	refs     []string
	hidden   bool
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
	name := strings.ToLower(t.Name.Local)
	if len(r.open) == 0 && (r.root != nil || t.Name.Local != "svg") {
		return fmt.Errorf("%w: its root is not a single <svg>", ErrNotSVG)
	}
	if !tags[name] {
		r.drop("<" + t.Name.Local + ">")
		if err := dec.Skip(); err != nil {
			return fmt.Errorf("%w: %w", ErrNotSVG, err)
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
	}
	r.open = append(r.open, el)
	// Text counts once it holds some.
	r.visible = r.visible || (shapes[name] && name != "text" && !el.hidden)

	r.out.WriteString("<" + t.Name.Local)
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
	href := ""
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
		name := strings.ToLower(a.Name.Local)
		isLink := name == "href" && (a.Name.Space == "" || a.Name.Space == "http://www.w3.org/1999/xlink" || a.Name.Space == "xlink")
		if (a.Name.Space != "" && !isLink) || !attrs[name] || !keepValue(name, a.Value) {
			r.drop(a.Name.Local)
			continue
		}
		if isLink {
			href = a.Value // the last of href and xlink:href, as in the shell
			continue
		}
		if name == "id" && r.ids[a.Value] == nil {
			r.ids[a.Value] = el
		}
		if m := localURL.FindStringSubmatch(strings.TrimSpace(a.Value)); m != nil {
			el.refs = append(el.refs, m[1])
		}
		r.write(a.Name.Local, a.Value)
	}
	if href != "" {
		el.refs = append(el.refs, href[1:])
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
	localURL = regexp.MustCompile(`(?i)^url\(\s*#([A-Za-z0-9_-]+)\s*\)$`)
	anyURL   = regexp.MustCompile(`(?i)url\s*\(`)
	schemes  = regexp.MustCompile(`(?i)javascript:|data:`)
)

// keepValue reports whether an allowed attribute's value is safe to keep. The
// shell's keepSVGValue is the same function.
func keepValue(name, v string) bool {
	switch {
	case (name == "href" || name == "xlink:href") && !strings.HasPrefix(v, "#"):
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

// drawn is how many elements drawing el takes with every reference followed.
func (r *rebuilder) drawn(el *element) (int, error) {
	if el.drawn > 0 {
		return el.drawn, nil
	}
	if el.busy {
		return 0, fmt.Errorf("%w: a part of it refers to itself", ErrNotSVG)
	}
	el.busy = true
	n := 1
	next := slices.Clone(el.children)
	for _, id := range el.refs {
		if to := r.ids[id]; to != nil {
			next = append(next, to)
		}
	}
	for _, to := range next {
		c, err := r.drawn(to)
		if err != nil {
			return 0, err
		}
		if n += c; n > maxDrawn {
			return 0, fmt.Errorf("%w: its references draw over %d elements", ErrTooLarge, maxDrawn)
		}
	}
	el.busy, el.drawn = false, n
	return n, nil
}

func (r *rebuilder) drop(name string) {
	if len(name) > maxDroppedName {
		name = strings.ToValidUTF8(name[:maxDroppedName], "") + "…"
	}
	if len(r.dropped) < maxDropped {
		r.dropped[name] = true
	}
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
