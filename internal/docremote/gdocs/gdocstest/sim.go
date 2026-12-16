// Package gdocstest is an in-memory Google Doc for tests of the gdocs package
// and of the document sync's Google Docs kind. It answers documents.get as the
// Google Docs MCP server's read_doc did on the RFC IC probe (2026-12-16: the
// Document wrapped in {"content": ...}, its body in its one tab), and applies
// documents.batchUpdate requests with the behaviour measured there:
//
//   - indexes are UTF-16 code units; the body starts with a section break at 0;
//   - a batch is atomic, and refused whole when writeControl.requiredRevisionId
//     is not the latest revision;
//   - inserting a newline splits a paragraph: the first half keeps its style
//     and headingId, the new paragraphs copy the style with a new headingId;
//   - deleting a paragraph's closing newline merges it with the next one,
//     which then takes the first one's style (the merge hazard);
//   - createParagraphBullets reads the nesting level from leading tabs and
//     removes them.
//
// It is a model, not Google: it holds paragraphs and tables, and refuses any
// request it does not model, so a writer that sends one fails its test.
package gdocstest

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"unicode/utf16"
)

// Style is a text run's style.
type Style struct {
	Bold, Italic, Strike, Underline bool
	Link, Font                      string
	Size                            float64
}

// PStyle is a paragraph's style, held by its newline.
type PStyle struct {
	Named                               string
	HeadingID                           string
	IndentStart, IndentFirst, IndentEnd float64
	ListID                              string
	Nesting                             int
}

type ch struct {
	r      rune
	st     Style
	sugIns bool
	sugDel bool
	ps     *PStyle // set on a paragraph's newline
	table  [][]string
}

func (c ch) width() int {
	if c.table != nil {
		return tableLen(c.table)
	}
	return utf16.RuneLen(c.r)
}

func tableLen(rows [][]string) int {
	n := 2
	for _, r := range rows {
		n++
		for _, c := range r {
			n += 1 + u16(c) + 1
		}
	}
	return n
}

func u16(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// Doc is one Google Doc.
type Doc struct {
	mu     sync.Mutex
	ID     string
	Title  string
	rev    int
	chars  []ch
	lists  map[string]bool // list id: numbered
	nextID int
	// Requests counts the batchUpdate requests applied, by kind.
	Requests map[string]int
}

// New is an empty doc: one empty paragraph.
func New(id, title string) *Doc {
	return &Doc{ID: id, Title: title, rev: 1, lists: map[string]bool{}, Requests: map[string]int{}}
}

func (d *Doc) newID(prefix string) string {
	d.nextID++
	return fmt.Sprintf("%s%04d", prefix, d.nextID)
}

// Revision is the doc's current revision id.
func (d *Doc) Revision() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.revID()
}

func (d *Doc) revID() string { return fmt.Sprintf("rev-%04d", d.rev) }

// ---- building a doc ----

// Run is a stretch of text for the builders.
type Run struct {
	Text  string
	Style Style
	// SuggestedInsertion / SuggestedDeletion mark the run as a suggestion.
	SuggestedInsertion, SuggestedDeletion bool
}

func (d *Doc) addPara(ps PStyle, runs ...Run) {
	for _, r := range runs {
		for _, c := range r.Text {
			d.chars = append(d.chars, ch{r: c, st: r.Style, sugIns: r.SuggestedInsertion, sugDel: r.SuggestedDeletion})
		}
	}
	var st Style
	if len(runs) > 0 {
		st = runs[len(runs)-1].Style
	}
	p := ps
	d.chars = append(d.chars, ch{r: '\n', st: st, ps: &p})
}

// Heading adds a heading paragraph and answers its headingId.
func (d *Doc) Heading(level int, text string) string {
	id := d.newID("h.")
	d.addPara(PStyle{Named: fmt.Sprintf("HEADING_%d", level), HeadingID: id}, Run{Text: text})
	return id
}

// Para adds a normal paragraph of runs.
func (d *Doc) Para(runs ...Run) { d.addPara(PStyle{Named: "NORMAL_TEXT"}, runs...) }

// Text adds a plain normal paragraph.
func (d *Doc) Text(s string) { d.Para(Run{Text: s}) }

// Bullet adds a list item, in the list before it when that is of the same
// kind.
func (d *Doc) Bullet(level int, numbered bool, text string) {
	id := ""
	if n := len(d.chars); n > 0 && d.chars[n-1].ps != nil && d.chars[n-1].ps.ListID != "" && d.lists[d.chars[n-1].ps.ListID] == numbered {
		id = d.chars[n-1].ps.ListID
	}
	if id == "" {
		id = d.newID("kix.")
		d.lists[id] = numbered
	}
	d.addPara(PStyle{Named: "NORMAL_TEXT", ListID: id, Nesting: level, IndentStart: 36}, Run{Text: text})
}

// Code adds a code block line, as Docs' Markdown import writes one.
func (d *Doc) Code(line string) {
	d.addPara(PStyle{Named: "NORMAL_TEXT"}, Run{Text: line, Style: Style{Font: "Roboto Mono", Size: 9}})
}

// Table adds a table of plain cells, and the empty paragraph Docs keeps after
// one.
func (d *Doc) Table(rows [][]string) {
	d.chars = append(d.chars, ch{table: rows})
	d.addPara(PStyle{Named: "NORMAL_TEXT"})
}

// ---- edits another writer makes ----

// ReplaceText changes the first occurrence of from, as another person would,
// and moves the revision on.
func (d *Doc) ReplaceText(from, to string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	text := d.plain()
	i := strings.Index(text, from)
	if i < 0 {
		return false
	}
	at := len([]rune(text[:i]))
	n := len([]rune(from))
	st := d.chars[at].st
	var ins []ch
	for _, c := range to {
		ins = append(ins, ch{r: c, st: st})
	}
	d.chars = append(d.chars[:at], append(ins, d.chars[at+n:]...)...)
	d.rev++
	return true
}

// Suggest adds a suggested insertion after the first occurrence of after: a
// suggestion is a new revision but not new text.
func (d *Doc) Suggest(after, text string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	pl := d.plain()
	i := strings.Index(pl, after)
	if i < 0 {
		return false
	}
	at := len([]rune(pl[:i])) + len([]rune(after))
	var ins []ch
	for _, c := range text {
		ins = append(ins, ch{r: c, sugIns: true})
	}
	d.chars = append(d.chars[:at], append(ins, d.chars[at:]...)...)
	d.rev++
	return true
}

// plain is the chars as one string, a table as one placeholder rune.
func (d *Doc) plain() string {
	var b strings.Builder
	for _, c := range d.chars {
		if c.table != nil {
			b.WriteRune('￼')
			continue
		}
		b.WriteRune(c.r)
	}
	return b.String()
}

// ---- reading it back for assertions ----

// Paragraph is one paragraph as a test reads it.
type Paragraph struct {
	Named, HeadingID, Text string
	ListID                 string
	Nesting                int
	Numbered               bool
	IndentStart            float64
	// Font is the font of the paragraph's text when one run carries it.
	Font string
	// Styles lists the styled stretches: "b:text", "i:text", "s:text",
	// "c:text", "l:url:text".
	Styles []string
	Table  bool
}

// Paragraphs is the doc's body, paragraph by paragraph.
func (d *Doc) Paragraphs() []Paragraph {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []Paragraph
	var cur []ch
	for _, c := range d.chars {
		if c.table != nil {
			out = append(out, Paragraph{Table: true})
			continue
		}
		if c.ps == nil {
			cur = append(cur, c)
			continue
		}
		p := Paragraph{Named: c.ps.Named, HeadingID: c.ps.HeadingID, ListID: c.ps.ListID, Nesting: c.ps.Nesting,
			Numbered: c.ps.ListID != "" && d.lists[c.ps.ListID], IndentStart: c.ps.IndentStart}
		var b strings.Builder
		for _, x := range cur {
			if x.sugIns {
				continue
			}
			b.WriteRune(x.r)
			if x.st.Font != "" {
				p.Font = x.st.Font
			}
		}
		p.Text = b.String()
		for _, rr := range runsOf(cur) {
			if rr.sugIns {
				continue
			}
			t := rr.text
			if rr.st.Bold {
				p.Styles = append(p.Styles, "b:"+t)
			}
			if rr.st.Italic {
				p.Styles = append(p.Styles, "i:"+t)
			}
			if rr.st.Strike {
				p.Styles = append(p.Styles, "s:"+t)
			}
			if rr.st.Font != "" && rr.st.Size == 0 {
				p.Styles = append(p.Styles, "c:"+t)
			}
			if rr.st.Link != "" {
				p.Styles = append(p.Styles, "l:"+rr.st.Link+":"+t)
			}
		}
		out = append(out, p)
		cur = nil
	}
	return out
}

type runOut struct {
	text           string
	st             Style
	sugIns, sugDel bool
	start, end     int
}

func runsOf(cs []ch) []runOut {
	var out []runOut
	for _, c := range cs {
		if n := len(out); n > 0 && out[n-1].st == c.st && out[n-1].sugIns == c.sugIns && out[n-1].sugDel == c.sugDel {
			out[n-1].text += string(c.r)
			continue
		}
		out = append(out, runOut{text: string(c.r), st: c.st, sugIns: c.sugIns, sugDel: c.sugDel})
	}
	return out
}

// ---- documents.get ----

// Get is read_doc's answer.
func (d *Doc) Get() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.chars) == 0 || d.chars[len(d.chars)-1].ps == nil {
		d.addPara(PStyle{Named: "NORMAL_TEXT"})
	}
	content := []any{map[string]any{"endIndex": 1, "sectionBreak": map[string]any{"sectionStyle": map[string]any{}}}}
	idx := 1
	var cur []ch
	curStart := 1
	for _, c := range d.chars {
		if c.table != nil {
			content = append(content, tableJSON(idx, c.table))
			idx += c.width()
			curStart = idx
			continue
		}
		cur = append(cur, c)
		if c.ps == nil {
			continue
		}
		var elems []any
		at := curStart
		for _, r := range runsOf(cur) {
			n := u16(r.text)
			tr := map[string]any{"content": r.text, "textStyle": styleJSON(r.st)}
			if r.sugIns {
				tr["suggestedInsertionIds"] = []string{"suggest.sim"}
			}
			if r.sugDel {
				tr["suggestedDeletionIds"] = []string{"suggest.sim"}
			}
			elems = append(elems, map[string]any{"startIndex": at, "endIndex": at + n, "textRun": tr})
			at += n
		}
		ps := map[string]any{"namedStyleType": c.ps.Named, "direction": "LEFT_TO_RIGHT"}
		if c.ps.HeadingID != "" {
			ps["headingId"] = c.ps.HeadingID
		}
		for k, v := range map[string]float64{"indentStart": c.ps.IndentStart, "indentFirstLine": c.ps.IndentFirst, "indentEnd": c.ps.IndentEnd} {
			if v != 0 {
				ps[k] = map[string]any{"magnitude": v, "unit": "PT"}
			}
		}
		para := map[string]any{"elements": elems, "paragraphStyle": ps}
		if c.ps.ListID != "" {
			b := map[string]any{"listId": c.ps.ListID, "textStyle": map[string]any{}}
			if c.ps.Nesting > 0 {
				b["nestingLevel"] = c.ps.Nesting
			}
			para["bullet"] = b
		}
		content = append(content, map[string]any{"startIndex": curStart, "endIndex": at, "paragraph": para})
		idx = at
		curStart = at
		cur = nil
	}
	lists := map[string]any{}
	for id, numbered := range d.lists {
		var levels []any
		for i := 0; i < 9; i++ {
			if numbered && i%3 == 0 {
				levels = append(levels, map[string]any{"glyphType": "DECIMAL", "glyphFormat": fmt.Sprintf("%%%d.", i)})
			} else if numbered {
				levels = append(levels, map[string]any{"glyphType": []string{"", "ALPHA", "ROMAN"}[i%3]})
			} else {
				levels = append(levels, map[string]any{"glyphSymbol": "●"})
			}
		}
		lists[id] = map[string]any{"listProperties": map[string]any{"nestingLevels": levels}}
	}
	doc := map[string]any{
		"documentId": d.ID, "title": d.Title, "revisionId": d.revID(), "suggestionsViewMode": "SUGGESTIONS_INLINE",
		"tabs": []any{map[string]any{
			"tabProperties": map[string]any{"tabId": "t.0", "title": "Tab 1", "index": 0},
			"documentTab":   map[string]any{"body": map[string]any{"content": content}, "lists": lists},
		}},
	}
	out, _ := json.Marshal(map[string]any{"content": doc})
	return string(out)
}

func styleJSON(s Style) map[string]any {
	m := map[string]any{}
	if s.Bold {
		m["bold"] = true
	}
	if s.Italic {
		m["italic"] = true
	}
	if s.Strike {
		m["strikethrough"] = true
	}
	if s.Underline {
		m["underline"] = true
	}
	if s.Link != "" {
		m["link"] = map[string]any{"url": s.Link}
	}
	if s.Font != "" {
		m["weightedFontFamily"] = map[string]any{"fontFamily": s.Font, "weight": 400}
	}
	if s.Size != 0 {
		m["fontSize"] = map[string]any{"magnitude": s.Size, "unit": "PT"}
	}
	return m
}

func tableJSON(start int, rows [][]string) map[string]any {
	at := start + 1
	var jr []any
	for _, r := range rows {
		rs := at
		at++
		var cells []any
		for _, c := range r {
			cs := at
			at++
			p := map[string]any{"startIndex": at, "endIndex": at + u16(c) + 1, "paragraph": map[string]any{
				"elements":       []any{map[string]any{"startIndex": at, "endIndex": at + u16(c) + 1, "textRun": map[string]any{"content": c + "\n", "textStyle": map[string]any{}}}},
				"paragraphStyle": map[string]any{"namedStyleType": "NORMAL_TEXT"}}}
			at += u16(c) + 1
			cells = append(cells, map[string]any{"startIndex": cs, "endIndex": at, "content": []any{p}})
		}
		jr = append(jr, map[string]any{"startIndex": rs, "endIndex": at, "tableCells": cells})
	}
	return map[string]any{"startIndex": start, "endIndex": at + 1, "table": map[string]any{"rows": len(rows), "tableRows": jr}}
}

// ---- documents.batchUpdate ----

// BatchUpdate applies update_doc's arguments. It answers the text the server
// would, and whether it is an error. Nothing changes on an error.
func (d *Doc) BatchUpdate(args json.RawMessage) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var in struct {
		DocumentID   string           `json:"documentId"`
		Requests     []map[string]any `json:"requests"`
		WriteControl *struct {
			RequiredRevisionID string `json:"requiredRevisionId"`
			TargetRevisionID   string `json:"targetRevisionId"`
			WriteMode          string `json:"writeMode"`
		} `json:"writeControl"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "Invalid JSON payload received.", true
	}
	if in.DocumentID != d.ID {
		return "Requested entity was not found.", true
	}
	if in.WriteControl == nil || in.WriteControl.RequiredRevisionID == "" {
		// A sync always writes under the revision it read; one without it is a
		// test failure, not a write.
		return "gdocstest: a write without writeControl.requiredRevisionId", true
	}
	if in.WriteControl.RequiredRevisionID != d.revID() {
		return fmt.Sprintf("The required revision ID '%s' does not match the latest revision.", in.WriteControl.RequiredRevisionID), true
	}
	if in.WriteControl.WriteMode == "SUGGEST" {
		return "gdocstest: suggest mode is not modelled", true
	}
	work := &Doc{ID: d.ID, Title: d.Title, rev: d.rev, chars: append([]ch(nil), d.chars...), lists: map[string]bool{}, nextID: d.nextID}
	for k, v := range d.lists {
		work.lists[k] = v
	}
	for i := range work.chars {
		if work.chars[i].ps != nil {
			p := *work.chars[i].ps
			work.chars[i].ps = &p
		}
	}
	counts := map[string]int{}
	for i, req := range in.Requests {
		if len(req) != 1 {
			return fmt.Sprintf("Invalid requests[%d]: exactly one request kind expected", i), true
		}
		for kind, body := range req {
			raw, _ := json.Marshal(body)
			if err := work.apply(kind, raw); err != nil {
				return fmt.Sprintf("Invalid requests[%d].%s: %v", i, kind, err), true
			}
			counts[kind]++
		}
	}
	d.chars, d.lists, d.nextID = work.chars, work.lists, work.nextID
	d.rev++
	for k, v := range counts {
		d.Requests[k] += v
	}
	out, _ := json.Marshal(map[string]any{"content": map[string]any{"documentId": d.ID, "replies": make([]any, len(in.Requests)),
		"writeControl": map[string]any{"requiredRevisionId": d.revID()}}})
	return string(out), false
}

type rangeArg struct {
	StartIndex int    `json:"startIndex"`
	EndIndex   int    `json:"endIndex"`
	SegmentID  string `json:"segmentId"`
	TabID      string `json:"tabId"`
}

// pos is the char slot an index names, or -1.
func (d *Doc) pos(index int) int {
	at := 1
	for i, c := range d.chars {
		if at == index {
			return i
		}
		at += c.width()
		if at > index {
			return -1 // inside a table
		}
	}
	if at == index {
		return len(d.chars)
	}
	return -1
}

func (d *Doc) slots(r rangeArg) (int, int, error) {
	if r.SegmentID != "" || (r.TabID != "" && r.TabID != "t.0") {
		return 0, 0, fmt.Errorf("only the body of tab t.0 is modelled")
	}
	if r.StartIndex < 1 || r.EndIndex < r.StartIndex {
		return 0, 0, fmt.Errorf("bad range %d..%d", r.StartIndex, r.EndIndex)
	}
	s, e := d.pos(r.StartIndex), d.pos(r.EndIndex)
	if s < 0 || e < 0 {
		return 0, 0, fmt.Errorf("the range %d..%d cuts into a table or runs past the end", r.StartIndex, r.EndIndex)
	}
	return s, e, nil
}

// paraOf is the slot of the newline that ends the paragraph holding slot i.
func (d *Doc) paraOf(i int) int {
	for j := i; j < len(d.chars); j++ {
		if d.chars[j].table != nil {
			return -1
		}
		if d.chars[j].ps != nil {
			return j
		}
	}
	return -1
}

// parasIn is the newline slots of the paragraphs a range [s, e) touches; an
// empty range touches the paragraph it is in.
func (d *Doc) parasIn(s, e int) ([]int, error) {
	var out []int
	if e == s {
		e = s + 1
	}
	for j := s; j < len(d.chars); j++ {
		if d.chars[j].table != nil {
			return nil, fmt.Errorf("the range covers a table")
		}
		if d.chars[j].ps != nil {
			out = append(out, j)
			if j >= e-1 {
				break
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("the range is in no paragraph")
	}
	return out, nil
}

func (d *Doc) apply(kind string, raw []byte) error {
	switch kind {
	case "insertText":
		var a struct {
			Text     string    `json:"text"`
			Location *rangeArg `json:"location"`
		}
		if err := json.Unmarshal(raw, &a); err != nil || a.Location == nil {
			return fmt.Errorf("a location is required")
		}
		return d.insertText(a.Location.StartIndexOr(), a.Text, *a.Location)
	case "deleteContentRange":
		var a struct {
			Range rangeArg `json:"range"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return err
		}
		return d.deleteRange(a.Range)
	case "updateParagraphStyle":
		var a struct {
			Range          rangeArg       `json:"range"`
			ParagraphStyle map[string]any `json:"paragraphStyle"`
			Fields         string         `json:"fields"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return err
		}
		return d.updateParagraphStyle(a.Range, a.ParagraphStyle, a.Fields)
	case "updateTextStyle":
		var a struct {
			Range     rangeArg       `json:"range"`
			TextStyle map[string]any `json:"textStyle"`
			Fields    string         `json:"fields"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return err
		}
		return d.updateTextStyle(a.Range, a.TextStyle, a.Fields)
	case "createParagraphBullets":
		var a struct {
			Range        rangeArg `json:"range"`
			BulletPreset string   `json:"bulletPreset"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return err
		}
		return d.createBullets(a.Range, a.BulletPreset)
	case "deleteParagraphBullets":
		var a struct {
			Range rangeArg `json:"range"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return err
		}
		s, e, err := d.slots(a.Range)
		if err != nil {
			return err
		}
		ps, err := d.parasIn(s, e)
		if err != nil {
			return err
		}
		for _, j := range ps {
			d.chars[j].ps.ListID, d.chars[j].ps.Nesting = "", 0
		}
		return nil
	}
	return fmt.Errorf("gdocstest does not model %s", kind)
}

// StartIndexOr reads a location's index (decoded into StartIndex).
func (r rangeArg) StartIndexOr() int { return r.StartIndex }

func (r *rangeArg) UnmarshalJSON(b []byte) error {
	var a struct {
		StartIndex *int   `json:"startIndex"`
		EndIndex   *int   `json:"endIndex"`
		Index      *int   `json:"index"`
		SegmentID  string `json:"segmentId"`
		TabID      string `json:"tabId"`
	}
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	switch {
	case a.Index != nil:
		r.StartIndex, r.EndIndex = *a.Index, *a.Index
	case a.StartIndex != nil && a.EndIndex != nil:
		r.StartIndex, r.EndIndex = *a.StartIndex, *a.EndIndex
	default:
		return fmt.Errorf("a range needs startIndex and endIndex")
	}
	r.SegmentID, r.TabID = a.SegmentID, a.TabID
	return nil
}

func (d *Doc) insertText(index int, text string, loc rangeArg) error {
	if loc.SegmentID != "" {
		return fmt.Errorf("only the body is modelled")
	}
	if text == "" {
		return fmt.Errorf("the text is empty")
	}
	i := d.pos(index)
	if i < 0 || i >= len(d.chars) || d.chars[i].table != nil {
		return fmt.Errorf("index %d is not inside a paragraph", index)
	}
	end := d.paraOf(i)
	if end < 0 {
		return fmt.Errorf("index %d is not inside a paragraph", index)
	}
	orig := d.chars[end].ps
	// Inserted text takes the style of the text before it in its paragraph,
	// else of the text at it.
	st := d.chars[i].st
	if i > 0 && d.chars[i-1].ps == nil && d.chars[i-1].table == nil {
		st = d.chars[i-1].st
	}
	var ins []ch
	firstNL := -1
	for _, r := range text {
		c := ch{r: r, st: st}
		if r == '\n' {
			p := *orig
			p.HeadingID = ""
			c.ps = &p
			if firstNL < 0 {
				firstNL = len(ins)
			}
		}
		ins = append(ins, c)
	}
	d.chars = append(d.chars[:i], append(ins, d.chars[i:]...)...)
	if firstNL >= 0 && orig.HeadingID != "" {
		// The split's first half keeps the headingId; the paragraph the
		// original newline now ends gets a new one.
		d.chars[i+firstNL].ps.HeadingID = orig.HeadingID
		orig.HeadingID = d.newID("h.")
	}
	return nil
}

func (d *Doc) deleteRange(r rangeArg) error {
	s, e, err := d.slots(r)
	if err != nil {
		return err
	}
	if e == s {
		return fmt.Errorf("the range is empty")
	}
	if e >= len(d.chars) {
		return fmt.Errorf("the range includes the body's last newline")
	}
	first := d.paraOf(s)
	var keep *PStyle
	if first >= 0 && first < e {
		// A paragraph's closing newline is deleted: what follows merges into
		// it and takes its style.
		p := *d.chars[first].ps
		keep = &p
	}
	d.chars = append(d.chars[:s], d.chars[e:]...)
	if keep != nil {
		if end := d.paraOf(s); end >= 0 {
			d.chars[end].ps = keep
		}
	}
	return nil
}

var headings = map[string]bool{"HEADING_1": true, "HEADING_2": true, "HEADING_3": true, "HEADING_4": true, "HEADING_5": true, "HEADING_6": true}

func (d *Doc) updateParagraphStyle(r rangeArg, st map[string]any, fields string) error {
	s, e, err := d.slots(r)
	if err != nil {
		return err
	}
	ps, err := d.parasIn(s, e)
	if err != nil {
		return err
	}
	dim := func(k string) float64 {
		if m, ok := st[k].(map[string]any); ok {
			if v, ok := m["magnitude"].(float64); ok {
				return v
			}
		}
		return 0
	}
	for _, f := range strings.Split(fields, ",") {
		for _, j := range ps {
			p := d.chars[j].ps
			switch f {
			case "namedStyleType":
				named, _ := st["namedStyleType"].(string)
				if named == "" {
					named = "NORMAL_TEXT"
				}
				if headings[named] && p.HeadingID == "" {
					p.HeadingID = d.newID("h.")
				}
				if !headings[named] {
					p.HeadingID = ""
				}
				p.Named = named
			case "indentStart":
				p.IndentStart = dim(f)
			case "indentFirstLine":
				p.IndentFirst = dim(f)
			case "indentEnd":
				p.IndentEnd = dim(f)
			default:
				return fmt.Errorf("gdocstest does not model paragraph field %q", f)
			}
		}
	}
	return nil
}

func (d *Doc) updateTextStyle(r rangeArg, st map[string]any, fields string) error {
	s, e, err := d.slots(r)
	if err != nil {
		return err
	}
	if e == s {
		return fmt.Errorf("the range is empty")
	}
	for _, f := range strings.Split(fields, ",") {
		for j := s; j < e; j++ {
			c := &d.chars[j]
			if c.table != nil {
				return fmt.Errorf("the range covers a table")
			}
			b, _ := st[f].(bool)
			switch f {
			case "bold":
				c.st.Bold = b
			case "italic":
				c.st.Italic = b
			case "strikethrough":
				c.st.Strike = b
			case "underline":
				c.st.Underline = b
			case "link":
				c.st.Link = ""
				if m, ok := st["link"].(map[string]any); ok {
					c.st.Link, _ = m["url"].(string)
				}
			case "weightedFontFamily":
				c.st.Font = ""
				if m, ok := st[f].(map[string]any); ok {
					c.st.Font, _ = m["fontFamily"].(string)
				}
			case "fontSize":
				c.st.Size = 0
				if m, ok := st[f].(map[string]any); ok {
					c.st.Size, _ = m["magnitude"].(float64)
				}
			case "smallCaps", "foregroundColor", "backgroundColor", "baselineOffset":
			default:
				return fmt.Errorf("gdocstest does not model text field %q", f)
			}
		}
	}
	return nil
}

func (d *Doc) createBullets(r rangeArg, preset string) error {
	numbered := strings.HasPrefix(preset, "NUMBERED_")
	if !numbered && !strings.HasPrefix(preset, "BULLET_") {
		return fmt.Errorf("unknown bullet preset %q", preset)
	}
	s, e, err := d.slots(r)
	if err != nil {
		return err
	}
	ps, err := d.parasIn(s, e)
	if err != nil {
		return err
	}
	id := d.newID("kix.")
	d.lists[id] = numbered
	// From the last paragraph back, so removing tabs leaves earlier slots be.
	for k := len(ps) - 1; k >= 0; k-- {
		nl := ps[k]
		start := 0
		if k > 0 {
			start = ps[k-1] + 1
		} else {
			for start = nl; start > 0 && d.chars[start-1].ps == nil && d.chars[start-1].table == nil; start-- {
			}
		}
		tabs := 0
		for start+tabs < nl && d.chars[start+tabs].r == '\t' {
			tabs++
		}
		d.chars = append(d.chars[:start], d.chars[start+tabs:]...)
		p := d.chars[nl-tabs].ps
		p.ListID, p.Nesting, p.IndentStart = id, tabs, 36*float64(tabs+1)
	}
	return nil
}
