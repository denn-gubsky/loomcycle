// Package skybits reads and writes the text of a Skybits doc for a document
// sync binding (RFC IC 3.6, P5). It does no I/O: the sync engine calls the
// Skybits MCP server's tools and hands this package what they answered.
//
// A Skybits doc is HTML split into sections. read_document puts a
// `<!-- @nodeId -->` marker before each section's heading; the doc's title is
// not part of that HTML. Parse cuts the HTML at the markers and keeps, per
// section, its nodeId, heading level and title, the section's own HTML exactly
// as served (Raw: the heading and the blocks up to the next marker, never the
// subsections), and that body as Markdown.
//
// Raw is what a write replaces. A write to a section is an exact `replace` of
// its Raw inside the section's scope, which is both the write and its
// precondition: if the section changed since it was read the pattern no longer
// matches and the whole batch is rolled back (measured in P0 and P5). A
// `replace` of a parent's own blocks leaves its subsections and their nodeIds
// alone, where a `write` of a parent would replace its whole subtree.
//
// Text crosses as Markdown. ToMarkdown reads Skybits HTML into the Markdown a
// loomcycle chunk holds; ToHTML renders a chunk's Markdown as the HTML Skybits
// takes (it takes no Markdown). The two are not exact inverses: Markdown has
// several spellings of one thing, and Skybits keeps formatting Markdown does
// not carry. Canonical is a text's form after one trip out and back. A sync
// compares both sides in that form, so a spelling difference never reads as an
// edit, and the comparison is stable: Canonical(Canonical(x)) == Canonical(x).
//
// What does not cross (listed in the guide): underline, superscript,
// subscript, colour and other inline formatting Markdown has no syntax for
// (the text stays, the formatting goes); inline formatting in a heading (the
// heading crosses as plain text); an image whose source is not an http(s)
// URL, such as a loomcycle chunk image (its alt text crosses); a heading
// inside a section's body that Skybits did not mark as a section (it crosses
// as bold text).
package skybits

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Section is one section of a Skybits doc as read_document served it.
type Section struct {
	NodeID string
	// Level is the heading's level, 1 to 6.
	Level int
	// Title is the heading's text.
	Title string
	// Raw is the section's own HTML exactly as served: its heading and the
	// blocks before the next marker, surrounding whitespace trimmed.
	Raw string
	// Body is the blocks after the heading, as Markdown.
	Body string
}

// Doc is a Skybits doc's text.
type Doc struct {
	// Pre is the HTML before the first section, as served and trimmed; PreBody
	// is it as Markdown.
	Pre     string
	PreBody string
	// Sections, in document order.
	Sections []Section
}

// MaxHTMLBytes bounds the HTML Parse reads: the HTML parser builds the whole
// tree in memory.
const MaxHTMLBytes = 8 << 20

var markerRe = regexp.MustCompile(`<!-- @([A-Za-z0-9_-]{1,64}) -->`)

// ErrNotSections is a section whose HTML does not start with a heading.
var ErrNotSections = errors.New("skybits: a section does not start with a heading")

// Parse reads read_document's HTML.
func Parse(src string) (Doc, error) {
	if len(src) > MaxHTMLBytes {
		return Doc{}, fmt.Errorf("skybits: the document's HTML is over %d bytes", MaxHTMLBytes)
	}
	locs := markerRe.FindAllStringSubmatchIndex(src, -1)
	var d Doc
	end := len(src)
	if len(locs) > 0 {
		end = locs[0][0]
	}
	d.Pre = strings.TrimSpace(src[:end])
	if d.Pre != "" {
		md, err := ToMarkdown(d.Pre)
		if err != nil {
			return Doc{}, err
		}
		d.PreBody = md
	}
	seen := map[string]bool{}
	for i, loc := range locs {
		id := src[loc[2]:loc[3]]
		if seen[id] {
			return Doc{}, fmt.Errorf("skybits: section %s is marked twice", id)
		}
		seen[id] = true
		stop := len(src)
		if i+1 < len(locs) {
			stop = locs[i+1][0]
		}
		raw := strings.TrimSpace(src[loc[1]:stop])
		level, title, body, err := splitSection(raw)
		if err != nil {
			return Doc{}, fmt.Errorf("%w (section %s)", err, id)
		}
		md, err := ToMarkdown(body)
		if err != nil {
			return Doc{}, err
		}
		d.Sections = append(d.Sections, Section{NodeID: id, Level: level, Title: title, Raw: raw, Body: md})
	}
	return d, nil
}

var docIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// DocID reads a binding's remote reference: a Skybits doc's id, or its URL
// (https://<host>/documents/<id>), whose last path segment is the id. Only the
// id is kept: the binding's source names the server, never the reference.
func DocID(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if strings.HasPrefix(ref, "https://") {
		rest := strings.TrimPrefix(ref, "https://")
		if i := strings.IndexAny(rest, "?#"); i >= 0 {
			rest = rest[:i]
		}
		segs := strings.Split(strings.TrimRight(rest, "/"), "/")
		if len(segs) < 3 || segs[len(segs)-2] != "documents" {
			return "", fmt.Errorf("remote_ref %q is not a Skybits document URL (https://<host>/documents/<id>)", ref)
		}
		ref = segs[len(segs)-1]
	}
	if !docIDRe.MatchString(ref) {
		return "", fmt.Errorf("remote_ref %q is not a Skybits document id or URL", ref)
	}
	return ref, nil
}
