package gdocs

import (
	"fmt"
	"sort"
	"strings"
)

// Change is a new text for one section (Section, an index into Doc.Sections)
// or, with Section -1, for the text before the first heading (Title unused).
type Change struct {
	Section     int
	Title, Body string
}

// Part is a new section: its heading's level and text, and its body.
type Part struct {
	Level       int
	Title, Body string
}

// Insert adds new sections before the section at index Before, or at the end
// of the doc when Before is len(Doc.Sections).
type Insert struct {
	Before int
	Parts  []Part
}

// RefusedError names the parts a write would have to write lossily, and why.
// Nothing of the batch is sent.
type RefusedError struct {
	Parts []string
}

func (e *RefusedError) Error() string {
	return "the Google Doc cannot take these parts as written, so nothing was written there: " + strings.Join(e.Parts, "; ")
}

// Is matches ErrUnrenderable.
func (e *RefusedError) Is(target error) bool { return target == ErrUnrenderable }

// codeFont is the font a code span and a code block are written in, and what
// the reader reads as code; codePt is a code block line's size.
const (
	codeFont = "Roboto Mono"
	codePt   = 9
	quotePt  = 30
)

// textStyleFields are the text style fields an inserted text is reset on, so
// it takes nothing from the text it was inserted into.
const textStyleFields = "bold,italic,underline,strikethrough,smallCaps,link,weightedFontFamily,fontSize,foregroundColor,backgroundColor,baselineOffset"

// op is the requests that write at one index. Ops run from the end of the doc
// to its start (pos descending), and among ops at one index, the later one in
// the doc first (seq descending): each then leaves every index below it as
// read.
type op struct {
	pos, seq int
	reqs     []map[string]any
}

// insertMode is where an insertion block goes.
type insertMode int

const (
	// afterPara inserts "\n" + text before a paragraph's newline: the
	// paragraph keeps its text, style and headingId, and the new paragraphs
	// follow it.
	afterPara insertMode = iota
	// intoEmpty inserts text into an empty paragraph whose newline closes the
	// last new paragraph.
	intoEmpty
	// beforePara inserts text + "\n" at a paragraph's start; the paragraph
	// after it (a heading) has its style set again.
	beforePara
)

// Requests is the batchUpdate requests that write changes and inserts into the
// doc as Parse read it. A change whose title and body already read as the
// section's is left out. A part the writer cannot render, or a section whose
// text cannot be written over without loss (Section.Opaque), refuses the whole
// write (RefusedError).
func (d Doc) Requests(changes []Change, inserts []Insert) ([]map[string]any, error) {
	var ops []op
	var refused []string
	refuse := func(name, why string) { refused = append(refused, fmt.Sprintf("%q (%s)", name, why)) }

	var preParas []para
	preChanged := false
	for _, c := range changes {
		if c.Section == -1 {
			if Canonical(c.Body) == d.PreBody {
				continue
			}
			if d.PreOpaque != "" {
				refuse("the text before the first heading", d.PreOpaque)
				continue
			}
			ps, err := toModel(c.Body)
			if err != nil {
				refuse("the text before the first heading", whatOf(err))
				continue
			}
			preParas, preChanged = ps, true
			continue
		}
		if c.Section < 0 || c.Section >= len(d.Sections) {
			return nil, fmt.Errorf("gdocs: no section %d", c.Section)
		}
		s := d.Sections[c.Section]
		title := CanonicalTitle(c.Title)
		titleChanged := title != s.Title
		bodyChanged := Canonical(c.Body) != s.Body
		if !titleChanged && !bodyChanged {
			continue
		}
		if s.Opaque != "" {
			refuse(s.Title, s.Opaque)
			continue
		}
		if title == "" {
			refuse(s.Title, "an empty heading")
			continue
		}
		if bodyChanged {
			ps, err := toModel(c.Body)
			if err != nil {
				refuse(s.Title, whatOf(err))
				continue
			}
			if s.end > s.headEnd {
				ops = append(ops, op{pos: s.headEnd, seq: 3*c.Section + 2, reqs: replaceBody(s.headEnd, s.end, ps)})
			} else if len(ps) > 0 {
				ops = append(ops, op{pos: s.headEnd - 1, seq: 3*c.Section + 2, reqs: insertBlock(s.headEnd-1, afterPara, ps, "")})
			}
		}
		if titleChanged {
			ops = append(ops, op{pos: s.start, seq: 3*c.Section + 1, reqs: replaceTitle(s.start, s.headEnd, title)})
		}
	}

	// New sections, each as a heading paragraph and its body's paragraphs.
	var before0 []para
	for _, in := range inserts {
		var ps []para
		for _, p := range in.Parts {
			title := CanonicalTitle(p.Title)
			if title == "" {
				refuse(p.Title, "an empty heading")
				continue
			}
			body, err := toModel(p.Body)
			if err != nil {
				refuse(title, whatOf(err))
				continue
			}
			ps = append(ps, para{heading: min(max(p.Level, 1), 6), runs: []run{{text: title}}})
			ps = append(ps, body...)
		}
		if len(ps) == 0 {
			continue
		}
		switch {
		case in.Before < 0 || in.Before > len(d.Sections):
			return nil, fmt.Errorf("gdocs: no section %d to insert before", in.Before)
		case in.Before == len(d.Sections):
			last := d.preLastPara
			if n := len(d.Sections); n > 0 {
				last = d.Sections[n-1].lastPara
			}
			if !last {
				refuse(ps[0].text(), "a new part after a table or other object at the end of the doc")
				continue
			}
			ops = append(ops, op{pos: d.bodyEnd - 1, seq: 3 * len(d.Sections), reqs: insertBlock(d.bodyEnd-1, afterPara, ps, "")})
		case in.Before == 0 && d.preEnd <= d.preStart:
			// The doc starts with a heading: the new parts go in at its start,
			// with any new opening text.
			before0 = append(before0, ps...)
		default:
			prevLast := d.preLastPara
			if in.Before > 0 {
				prevLast = d.Sections[in.Before-1].lastPara
			}
			at := d.Sections[in.Before].start
			if !prevLast {
				refuse(ps[0].text(), "a new part right after a table or other object")
				continue
			}
			ops = append(ops, op{pos: at - 1, seq: 3 * in.Before, reqs: insertBlock(at-1, afterPara, ps, "")})
		}
	}

	switch {
	case d.preEnd > d.preStart:
		if preChanged {
			ops = append(ops, op{pos: d.preStart, seq: -1, reqs: replaceBody(d.preStart, d.preEnd, preParas)})
		}
	case preChanged || len(before0) > 0:
		// No text before the first heading: whatever goes there is inserted at
		// the heading's start, and the heading has its style set again.
		ps := append(append([]para(nil), preParas...), before0...)
		if len(ps) > 0 && len(d.Sections) > 0 {
			ops = append(ops, op{pos: d.preStart, seq: -1, reqs: insertBlock(d.preStart, beforePara, ps,
				fmt.Sprintf("HEADING_%d", d.Sections[0].Level))})
		}
	}

	if len(refused) > 0 {
		return nil, &RefusedError{Parts: refused}
	}
	sort.SliceStable(ops, func(i, j int) bool {
		if ops[i].pos != ops[j].pos {
			return ops[i].pos > ops[j].pos
		}
		return ops[i].seq > ops[j].seq
	})
	var out []map[string]any
	for _, o := range ops {
		out = append(out, o.reqs...)
	}
	return out, nil
}

func whatOf(err error) string {
	if u, ok := err.(*UnrenderableError); ok {
		return u.What
	}
	return err.Error()
}

func rng(start, end int) map[string]any {
	return map[string]any{"startIndex": start, "endIndex": end}
}

// replaceTitle rewrites a heading's text inside its paragraph: the paragraph,
// its style and its headingId stay.
func replaceTitle(start, headEnd int, title string) []map[string]any {
	var reqs []map[string]any
	if headEnd-1 > start {
		reqs = append(reqs, map[string]any{"deleteContentRange": map[string]any{"range": rng(start, headEnd-1)}})
	}
	reqs = append(reqs,
		map[string]any{"insertText": map[string]any{"text": title, "location": map[string]any{"index": start}}},
		map[string]any{"updateTextStyle": map[string]any{"range": rng(start, start+u16len(title)), "textStyle": map[string]any{}, "fields": textStyleFields}},
	)
	return reqs
}

// replaceBody rewrites the paragraphs in [from, to): their text is deleted up
// to the last one's newline, which is kept (so nothing merges into the next
// paragraph), and the new text goes into the one empty paragraph left.
func replaceBody(from, to int, ps []para) []map[string]any {
	var reqs []map[string]any
	if to-1 > from {
		reqs = append(reqs, map[string]any{"deleteContentRange": map[string]any{"range": rng(from, to-1)}})
	}
	return append(reqs, insertBlock(from, intoEmpty, ps, "")...)
}

// insertBlock inserts paragraphs at pos and sets every style they have, so
// they take nothing from the paragraph they were split from. restyleNext is
// the named style the paragraph after the block gets again (beforePara).
func insertBlock(pos int, mode insertMode, ps []para, restyleNext string) []map[string]any {
	texts := make([]string, len(ps))
	for i, p := range ps {
		t := p.text()
		if p.list != listNone {
			// createParagraphBullets reads a paragraph's nesting level from its
			// leading tabs, and removes them.
			t = strings.Repeat("\t", p.level) + t
		}
		texts[i] = t
	}
	joined := strings.Join(texts, "\n")
	first := pos
	text := joined
	switch mode {
	case afterPara:
		text, first = "\n"+joined, pos+1
	case beforePara:
		text = joined + "\n"
	}
	// Each new paragraph's [start, end), its newline included.
	starts := make([]int, len(ps))
	at := first
	for i, t := range texts {
		starts[i] = at
		at += u16len(t) + 1
	}
	end := at
	if len(ps) == 0 {
		end = first + 1
	}

	var reqs []map[string]any
	if text != "" {
		reqs = append(reqs, map[string]any{"insertText": map[string]any{"text": text, "location": map[string]any{"index": pos}}})
	}
	all := rng(first, end)
	reqs = append(reqs,
		map[string]any{"updateParagraphStyle": map[string]any{"range": all,
			"paragraphStyle": map[string]any{"namedStyleType": "NORMAL_TEXT"}, "fields": "namedStyleType,indentStart,indentFirstLine,indentEnd"}},
		map[string]any{"deleteParagraphBullets": map[string]any{"range": all}},
		map[string]any{"updateTextStyle": map[string]any{"range": all, "textStyle": map[string]any{}, "fields": textStyleFields}},
	)
	if restyleNext != "" {
		reqs = append(reqs, map[string]any{"updateParagraphStyle": map[string]any{"range": rng(end, end+1),
			"paragraphStyle": map[string]any{"namedStyleType": restyleNext}, "fields": "namedStyleType"}})
	}
	for i, p := range ps {
		s, e := starts[i], starts[i]+u16len(texts[i])+1
		switch {
		case p.heading > 0:
			reqs = append(reqs, map[string]any{"updateParagraphStyle": map[string]any{"range": rng(s, e),
				"paragraphStyle": map[string]any{"namedStyleType": fmt.Sprintf("HEADING_%d", p.heading)}, "fields": "namedStyleType"}})
		case p.quote:
			dim := map[string]any{"magnitude": quotePt, "unit": "PT"}
			reqs = append(reqs, map[string]any{"updateParagraphStyle": map[string]any{"range": rng(s, e),
				"paragraphStyle": map[string]any{"indentStart": dim, "indentFirstLine": dim, "indentEnd": dim},
				"fields":         "indentStart,indentFirstLine,indentEnd"}})
		case p.code:
			reqs = append(reqs, map[string]any{"updateTextStyle": map[string]any{"range": rng(s, e),
				"textStyle": map[string]any{"weightedFontFamily": map[string]any{"fontFamily": codeFont},
					"fontSize": map[string]any{"magnitude": codePt, "unit": "PT"}},
				"fields": "weightedFontFamily,fontSize"}})
			continue
		}
		off := s + (u16len(texts[i]) - u16len(p.text()))
		for _, r := range p.runs {
			n := u16len(r.text)
			if st, fields := runStyle(r); fields != "" && n > 0 {
				reqs = append(reqs, map[string]any{"updateTextStyle": map[string]any{"range": rng(off, off+n), "textStyle": st, "fields": fields}})
			}
			off += n
		}
	}
	// Bullets last, the last list first: removing a list's leading tabs moves
	// only the text after them.
	for i := len(ps) - 1; i >= 0; {
		if ps[i].list == listNone {
			i--
			continue
		}
		j := i
		for j > 0 && ps[j-1].list != listNone && !(ps[j].level == 0 && ps[j-1].list != ps[j].list) {
			j--
		}
		preset := "BULLET_DISC_CIRCLE_SQUARE"
		if ps[j].list == listOrdered {
			preset = "NUMBERED_DECIMAL_ALPHA_ROMAN"
		}
		reqs = append(reqs, map[string]any{"createParagraphBullets": map[string]any{
			"range": rng(starts[j], starts[i]+u16len(texts[i])+1), "bulletPreset": preset}})
		i = j - 1
	}
	return reqs
}

func runStyle(r run) (map[string]any, string) {
	st := map[string]any{}
	var fields []string
	if r.bold {
		st["bold"] = true
		fields = append(fields, "bold")
	}
	if r.italic {
		st["italic"] = true
		fields = append(fields, "italic")
	}
	if r.strike {
		st["strikethrough"] = true
		fields = append(fields, "strikethrough")
	}
	if r.code {
		st["weightedFontFamily"] = map[string]any{"fontFamily": codeFont}
		fields = append(fields, "weightedFontFamily")
	}
	if r.link != "" {
		st["link"] = map[string]any{"url": r.link}
		fields = append(fields, "link")
	}
	return st, strings.Join(fields, ",")
}
