// Package gdocs reads and writes the text of a Google Doc for a document sync
// binding (RFC IC 3.6, P5). It does no I/O: the sync engine calls the Google
// Docs MCP server's read_doc (documents.get) and update_doc
// (documents.batchUpdate) and hands this package what they answer.
//
// A Google Doc's body is a flat list of structural elements (paragraphs,
// tables, section breaks), each with UTF-16 start and end indexes. There is no
// section tree: a section is a heading paragraph (HEADING_1..6) and the
// elements up to the next heading. Each heading carries a stable headingId
// (measured 2026-12-16: it survives a rewrite of its text), the counterpart of
// a Skybits nodeId. Parse cuts the body at its headings and keeps, per section,
// its headingId, level and title, its body as Markdown, and the indexes a
// write needs.
//
// Reading:
//   - A suggested insertion is not the doc's text yet and is dropped; a
//     suggested deletion still is, and is kept. A suggestion alone is not an
//     edit. A section holding any suggestion is not written over (Opaque), so
//     a person's pending suggestion is never deleted by a sync.
//   - Code is recognised by its monospace font ("Roboto Mono"), a code block's
//     lines by that font at a small size; a quote by its indent. A code block's
//     language is lost (a Google Doc does not record one).
//   - Empty paragraphs (the spacers Docs adds around lists, tables and code)
//     are dropped.
//   - A table crosses in as a Markdown table of its cells' text; an image, a
//     footnote, a table of contents and other embedded objects do not cross.
//     A section holding one is Opaque: a write would lose it, so it is refused.
//
// Writing (Requests): a changed section's body is replaced strictly inside
// paragraph boundaries (never a heading's newline, never the body's last
// newline: deleting a paragraph's closing newline merges it into the next one,
// which takes the first one's style), each inserted paragraph's style is set
// explicitly, and the requests run from the end of the doc to its start so the
// indexes read stay valid. The whole sync is one batch under the revision it
// read (the caller's writeControl.requiredRevisionId).
package gdocs

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// MaxJSONBytes bounds the documents.get answer Parse reads.
const MaxJSONBytes = 9 << 20

// Section is one heading of a Google Doc and the elements under it up to the
// next heading.
type Section struct {
	HeadingID string
	// Level is the heading's level, 1 to 6.
	Level int
	// Title is the heading's text.
	Title string
	// Body is the elements after the heading, as Markdown.
	Body string
	// Opaque, when set, says why the section's text cannot be written over
	// without loss (a table, an image, a pending suggestion, ...).
	Opaque string

	start, headEnd, end int
	// lastPara: the element that ends at end is a paragraph, so text can be
	// inserted after it.
	lastPara bool
}

// Doc is a Google Doc's text.
type Doc struct {
	DocumentID string
	Title      string
	RevisionID string
	// PreBody is the text before the first heading, as Markdown; PreOpaque says
	// why it cannot be written over, when it cannot.
	PreBody   string
	PreOpaque string
	Sections  []Section

	preStart, preEnd int
	preLastPara      bool
	// bodyEnd is the end index of the body's last element.
	bodyEnd int
}

// ErrSeveralTabs is a doc with more than one tab: which tab a binding means is
// not said, so it is not synced.
var ErrSeveralTabs = errors.New("gdocs: the Google Doc has several tabs; a sync binds a doc with one tab only")

// ErrNotADoc is an answer that is not a documents.get Document.
var ErrNotADoc = errors.New("gdocs: the answer is not a Google Doc (documents.get)")

// ---- the documents.get JSON, as much of it as is read ----

type jDoc struct {
	DocumentID string           `json:"documentId"`
	Title      string           `json:"title"`
	RevisionID string           `json:"revisionId"`
	Body       *jBody           `json:"body"`
	Lists      map[string]jList `json:"lists"`
	Tabs       []jTab           `json:"tabs"`
}

type jTab struct {
	DocumentTab *struct {
		Body  *jBody           `json:"body"`
		Lists map[string]jList `json:"lists"`
	} `json:"documentTab"`
	ChildTabs []json.RawMessage `json:"childTabs"`
}

type jBody struct {
	Content []jElem `json:"content"`
}

type jElem struct {
	StartIndex      int             `json:"startIndex"`
	EndIndex        int             `json:"endIndex"`
	Paragraph       *jPara          `json:"paragraph"`
	Table           *jTable         `json:"table"`
	SectionBreak    json.RawMessage `json:"sectionBreak"`
	TableOfContents json.RawMessage `json:"tableOfContents"`
}

type jPara struct {
	Elements       []jPE           `json:"elements"`
	ParagraphStyle jParaStyle      `json:"paragraphStyle"`
	Bullet         *jBullet        `json:"bullet"`
	SuggestedStyle json.RawMessage `json:"suggestedParagraphStyleChanges"`
	SuggestedBul   json.RawMessage `json:"suggestedBulletChanges"`
	SuggestedPos   []string        `json:"suggestedPositionedObjectIds"`
}

type jParaStyle struct {
	NamedStyleType string `json:"namedStyleType"`
	HeadingID      string `json:"headingId"`
	IndentStart    *jDim  `json:"indentStart"`
}

type jDim struct {
	Magnitude float64 `json:"magnitude"`
}

type jBullet struct {
	ListID       string `json:"listId"`
	NestingLevel int    `json:"nestingLevel"`
}

type jPE struct {
	StartIndex int `json:"startIndex"`
	EndIndex   int `json:"endIndex"`
	TextRun    *struct {
		Content               string          `json:"content"`
		TextStyle             jTextStyle      `json:"textStyle"`
		SuggestedInsertionIDs []string        `json:"suggestedInsertionIds"`
		SuggestedDeletionIDs  []string        `json:"suggestedDeletionIds"`
		SuggestedStyle        json.RawMessage `json:"suggestedTextStyleChanges"`
	} `json:"textRun"`
	// Anything else in a paragraph (an inline image, a footnote reference, a
	// person or rich link chip, a page break, an equation) is an object
	// Markdown does not carry.
	InlineObjectElement json.RawMessage `json:"inlineObjectElement"`
	FootnoteReference   json.RawMessage `json:"footnoteReference"`
	Person              json.RawMessage `json:"person"`
	RichLink            json.RawMessage `json:"richLink"`
	PageBreak           json.RawMessage `json:"pageBreak"`
	ColumnBreak         json.RawMessage `json:"columnBreak"`
	HorizontalRule      json.RawMessage `json:"horizontalRule"`
	Equation            json.RawMessage `json:"equation"`
	AutoText            json.RawMessage `json:"autoText"`
}

type jTextStyle struct {
	Bold          bool `json:"bold"`
	Italic        bool `json:"italic"`
	Strikethrough bool `json:"strikethrough"`
	Link          *struct {
		URL string `json:"url"`
	} `json:"link"`
	WeightedFontFamily *struct {
		FontFamily string `json:"fontFamily"`
	} `json:"weightedFontFamily"`
	FontSize *jDim `json:"fontSize"`
}

type jList struct {
	ListProperties struct {
		NestingLevels []struct {
			GlyphType string `json:"glyphType"`
		} `json:"nestingLevels"`
	} `json:"listProperties"`
}

type jTable struct {
	TableRows []struct {
		TableCells []struct {
			Content []jElem `json:"content"`
		} `json:"tableCells"`
	} `json:"tableRows"`
}

// Parse reads read_doc's answer: a documents.get Document, alone or wrapped in
// {"content": ...} as the MCP server answers. Its body is the Document's own,
// or its one tab's.
func Parse(raw []byte) (Doc, error) {
	if len(raw) > MaxJSONBytes {
		return Doc{}, fmt.Errorf("gdocs: the Google Doc's JSON is over %d bytes", MaxJSONBytes)
	}
	var probe struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return Doc{}, ErrNotADoc
	}
	if len(probe.Content) > 0 && probe.Content[0] == '{' {
		raw = probe.Content
	}
	var jd jDoc
	if err := json.Unmarshal(raw, &jd); err != nil {
		return Doc{}, ErrNotADoc
	}
	body, lists := jd.Body, jd.Lists
	if len(jd.Tabs) > 1 || (len(jd.Tabs) == 1 && len(jd.Tabs[0].ChildTabs) > 0) {
		return Doc{}, ErrSeveralTabs
	}
	if len(jd.Tabs) == 1 && jd.Tabs[0].DocumentTab != nil && jd.Tabs[0].DocumentTab.Body != nil {
		body, lists = jd.Tabs[0].DocumentTab.Body, jd.Tabs[0].DocumentTab.Lists
	}
	if jd.RevisionID == "" || body == nil {
		return Doc{}, ErrNotADoc
	}
	return parseBody(jd, body.Content, lists)
}

// block is one stretch of a region's Markdown: paragraphs, or a table as
// Markdown text.
type block struct {
	paras []para
	table string
}

// region gathers what one section (or the text before the first one) holds.
type region struct {
	blocks   []block
	opaque   string
	lastPara bool
}

func (r *region) para(p para) {
	if n := len(r.blocks); n > 0 && r.blocks[n-1].table == "" {
		r.blocks[n-1].paras = append(r.blocks[n-1].paras, p)
		return
	}
	r.blocks = append(r.blocks, block{paras: []para{p}})
}

func (r *region) refuse(why string) {
	if r.opaque == "" {
		r.opaque = why
	}
}

func (r *region) markdown() string {
	var out []string
	hasTable := false
	for _, b := range r.blocks {
		if b.table != "" {
			out = append(out, b.table)
			hasTable = true
			continue
		}
		if md := fromModel(normalize(b.paras)); md != "" {
			out = append(out, md)
		}
	}
	md := strings.Join(out, "\n\n")
	if hasTable {
		return md
	}
	return Canonical(md)
}

func parseBody(jd jDoc, content []jElem, lists map[string]jList) (Doc, error) {
	d := Doc{DocumentID: jd.DocumentID, Title: CanonicalTitle(jd.Title), RevisionID: jd.RevisionID, preStart: 1, preEnd: 1}
	pre := &region{}
	cur := pre
	var regions []*region
	for i, e := range content {
		if e.EndIndex > d.bodyEnd {
			d.bodyEnd = e.EndIndex
		}
		switch {
		case e.SectionBreak != nil:
			if i > 0 {
				cur.refuse("a section break")
				cur.lastPara = false
			}
			continue
		case e.Table != nil:
			cur.blocks = append(cur.blocks, block{table: tableMD(e.Table)})
			cur.refuse("a table")
			cur.lastPara = false
			continue
		case e.TableOfContents != nil:
			cur.refuse("a table of contents")
			cur.lastPara = false
			continue
		case e.Paragraph == nil:
			cur.refuse("an element Markdown does not carry")
			cur.lastPara = false
			continue
		}
		p := e.Paragraph
		named := p.ParagraphStyle.NamedStyleType
		if lvl := headingLevel(named); lvl > 0 {
			title, issue := headingTitle(p)
			if title != "" {
				d.Sections = append(d.Sections, Section{HeadingID: p.ParagraphStyle.HeadingID, Level: lvl, Title: title,
					start: e.StartIndex, headEnd: e.EndIndex})
				cur = &region{lastPara: true}
				regions = append(regions, cur)
				if issue != "" {
					cur.refuse(issue)
				}
				continue
			}
		}
		pm, issue := paraModel(p, lists)
		if issue != "" {
			cur.refuse(issue)
		}
		if named == "TITLE" || named == "SUBTITLE" {
			cur.refuse("a title or subtitle paragraph")
		}
		cur.para(pm)
		cur.lastPara = true
	}
	// A section ends where the next one starts, the last where the body does.
	for i := range d.Sections {
		if i+1 < len(d.Sections) {
			d.Sections[i].end = d.Sections[i+1].start
		} else {
			d.Sections[i].end = d.bodyEnd
		}
	}
	if len(d.Sections) > 0 {
		d.preEnd = d.Sections[0].start
	} else {
		d.preEnd = d.bodyEnd
	}
	d.PreBody, d.PreOpaque, d.preLastPara = pre.markdown(), pre.opaque, pre.lastPara
	for i, r := range regions {
		d.Sections[i].Body, d.Sections[i].Opaque, d.Sections[i].lastPara = r.markdown(), r.opaque, r.lastPara
		if d.Sections[i].end == d.Sections[i].headEnd {
			d.Sections[i].lastPara = true
		}
	}
	return d, nil
}

func headingLevel(named string) int {
	if len(named) == len("HEADING_1") && strings.HasPrefix(named, "HEADING_") && named[8] >= '1' && named[8] <= '6' {
		return int(named[8] - '0')
	}
	return 0
}

// headingTitle is a heading's plain text, and why it cannot be rewritten when
// it cannot (a suggestion in it, an object in it).
func headingTitle(p *jPara) (string, string) {
	var b strings.Builder
	issue := ""
	if len(p.SuggestedStyle) > 0 || len(p.SuggestedBul) > 0 {
		issue = "suggestions not yet accepted or rejected"
	}
	for _, el := range p.Elements {
		if el.TextRun == nil {
			issue = "an object in the heading"
			continue
		}
		if len(el.TextRun.SuggestedInsertionIDs) > 0 || len(el.TextRun.SuggestedDeletionIDs) > 0 || len(el.TextRun.SuggestedStyle) > 0 {
			issue = "suggestions not yet accepted or rejected"
		}
		if len(el.TextRun.SuggestedInsertionIDs) > 0 {
			continue
		}
		b.WriteString(el.TextRun.Content)
	}
	return CanonicalTitle(b.String()), issue
}

// monospace are the font families a run is read as code in.
var monospace = map[string]bool{
	"roboto mono": true, "courier new": true, "courier": true, "consolas": true, "source code pro": true,
	"inconsolata": true, "fira code": true, "jetbrains mono": true, "ubuntu mono": true, "ibm plex mono": true,
	"space mono": true, "cousine": true, "noto sans mono": true, "pt mono": true, "menlo": true, "monaco": true,
}

func isMono(st jTextStyle) bool {
	return st.WeightedFontFamily != nil && monospace[strings.ToLower(st.WeightedFontFamily.FontFamily)]
}

// codeSize is the largest font size a code block's lines are read at: the
// writer writes them at 9pt, Docs' own Markdown import at 9pt.
const codeSize = 10

func isCodeLineStyle(st jTextStyle) bool {
	return isMono(st) && st.FontSize != nil && st.FontSize.Magnitude > 0 && st.FontSize.Magnitude <= codeSize
}

// paraModel reads one body paragraph, and why its section cannot be written
// over when it cannot.
func paraModel(p *jPara, lists map[string]jList) (para, string) {
	var pm para
	issue := ""
	if len(p.SuggestedStyle) > 0 || len(p.SuggestedBul) > 0 || len(p.SuggestedPos) > 0 {
		issue = "suggestions not yet accepted or rejected"
	}
	allCode, anyText := true, false
	var lastStyle *jTextStyle
	for _, el := range p.Elements {
		tr := el.TextRun
		if tr == nil {
			if issue == "" {
				issue = "an image or other embedded object"
			}
			continue
		}
		if len(tr.SuggestedInsertionIDs) > 0 || len(tr.SuggestedDeletionIDs) > 0 || len(tr.SuggestedStyle) > 0 {
			issue = "suggestions not yet accepted or rejected"
		}
		if len(tr.SuggestedInsertionIDs) > 0 {
			continue
		}
		st := tr.TextStyle
		lastStyle = &tr.TextStyle
		t := strings.TrimSuffix(tr.Content, "\n")
		if t == "" {
			continue
		}
		anyText = true
		if !isCodeLineStyle(st) {
			allCode = false
		}
		r := run{text: strings.ReplaceAll(t, "\n", "\v"), bold: st.Bold, italic: st.Italic, strike: st.Strikethrough, code: isMono(st)}
		if st.Link != nil {
			if linkable(st.Link.URL) {
				r.link = st.Link.URL
			} else if issue == "" {
				// A link to a heading, bookmark or tab of the doc itself.
				issue = "a link inside the document"
			}
		}
		pm.runs = append(pm.runs, r)
	}
	switch {
	case p.Bullet != nil:
		pm.list, pm.level = listBullet, p.Bullet.NestingLevel
		if l, ok := lists[p.Bullet.ListID]; ok && p.Bullet.NestingLevel < len(l.ListProperties.NestingLevels) {
			switch l.ListProperties.NestingLevels[p.Bullet.NestingLevel].GlyphType {
			case "DECIMAL", "ZERO_DECIMAL", "UPPER_ALPHA", "ALPHA", "UPPER_ROMAN", "ROMAN":
				pm.list = listOrdered
			}
		}
	case anyText && allCode, !anyText && lastStyle != nil && isCodeLineStyle(*lastStyle):
		pm.code = true
		for i := range pm.runs {
			pm.runs[i].bold, pm.runs[i].italic, pm.runs[i].strike, pm.runs[i].code, pm.runs[i].link = false, false, false, false, ""
		}
		if !anyText {
			pm.runs = []run{{text: ""}}
		}
	case p.ParagraphStyle.IndentStart != nil && p.ParagraphStyle.IndentStart.Magnitude > 0:
		pm.quote = true
	}
	return pm, issue
}

// tableMD is a table's cells' text as a Markdown table, its first row the
// header.
func tableMD(t *jTable) string {
	var rows [][]string
	width := 0
	for _, r := range t.TableRows {
		var row []string
		for _, c := range r.TableCells {
			var parts []string
			for _, e := range c.Content {
				if e.Paragraph == nil {
					continue
				}
				var b strings.Builder
				for _, el := range e.Paragraph.Elements {
					if el.TextRun != nil && len(el.TextRun.SuggestedInsertionIDs) == 0 {
						b.WriteString(el.TextRun.Content)
					}
				}
				if s := CanonicalTitle(b.String()); s != "" {
					parts = append(parts, s)
				}
			}
			row = append(row, escapeText(strings.Join(parts, " ")))
		}
		width = max(width, len(row))
		rows = append(rows, row)
	}
	if len(rows) == 0 || width == 0 {
		return ""
	}
	line := func(r []string) string {
		cells := make([]string, width)
		copy(cells, r)
		return "| " + strings.Join(cells, " | ") + " |"
	}
	out := []string{line(rows[0])}
	sep := make([]string, width)
	for i := range sep {
		sep[i] = "---"
	}
	out = append(out, "| "+strings.Join(sep, " | ")+" |")
	for _, r := range rows[1:] {
		out = append(out, line(r))
	}
	return strings.Join(out, "\n")
}

var docIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)

// DocID reads a binding's remote reference: a Google Doc's id, or its URL
// (https://docs.google.com/document/d/<id>/...). Only the id is kept: the
// binding's source names the MCP server, never the reference.
func DocID(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if strings.HasPrefix(ref, "https://") {
		rest := strings.TrimPrefix(ref, "https://")
		if i := strings.IndexAny(rest, "?#"); i >= 0 {
			rest = rest[:i]
		}
		segs := strings.Split(strings.TrimRight(rest, "/"), "/")
		id := ""
		if len(segs) >= 4 && segs[0] == "docs.google.com" && segs[1] == "document" {
			for i := 2; i+1 < len(segs); i++ {
				if segs[i] == "d" {
					id = segs[i+1]
					break
				}
			}
		}
		if id == "" {
			return "", fmt.Errorf("remote_ref %q is not a Google Doc URL (https://docs.google.com/document/d/<id>/...)", ref)
		}
		ref = id
	}
	if !docIDRe.MatchString(ref) {
		return "", fmt.Errorf("remote_ref %q is not a Google Doc id or URL", ref)
	}
	return ref, nil
}
