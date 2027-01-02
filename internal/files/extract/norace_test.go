//go:build !race

// Not under the race detector: each is one goroutine working through a large
// input, which costs five to fifteen times as much there. CI runs them plain
// (scripts/ci/race-excluded-tests.sh).

package extract

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// One text node of most of the file is refused while it streams in, before
// the decoder has built it into a token. The decoder hands over the text it
// read before the refusal, at most maxFB2Span of it, and that is rendered
// (in maxFB2Para pieces, each costing some times its size in garbage): the
// ceilings are a few times the span, where 40 MiB built whole would cost
// hundreds.
func TestFB2_LongTextRunIsRefusedWhileItStreams(t *testing.T) {
	for name, c := range map[string]struct {
		book    []byte
		ceiling uint64
	}{
		"text":      {[]byte(`<FictionBook><body><p>` + strings.Repeat("слово ", 40<<20/11) + `</p></body></FictionBook>`), 96 << 20},
		"comment":   {[]byte(`<FictionBook><!--` + strings.Repeat("c", 40<<20) + `--></FictionBook>`), 32 << 20},
		"attribute": {[]byte(`<FictionBook><body><p id="` + strings.Repeat("v", 40<<20) + `">x</p></body></FictionBook>`), 32 << 20},
	} {
		book := c.book
		wantRefusedUnder(t, name, c.ceiling, func() error {
			_, err := extractBytes(FB2{}, "long.fb2", book)
			return err
		})
	}
}

func TestHTML_AttributeFloodRefusedBeforeParse(t *testing.T) {
	// One element with as many distinct attributes as the page cap allows
	// (repeated names are dropped by the tokenizer, so they cost nothing).
	// The count holds one tag's attributes while it reads them; what it
	// refuses is the parse, which would keep them all as nodes' attributes.
	var b strings.Builder
	b.WriteString("<p ")
	for i := 0; b.Len() < 8<<20-16; i++ {
		b.WriteString("a")
		b.WriteString(strconv.FormatInt(int64(i), 36))
		b.WriteString(" ")
	}
	b.WriteString(">")
	page := []byte(b.String())
	var err error
	peak := peakHeap(func() { _, err = extractBytes(HTML{}, "attrs.html", page) })
	if !IsRefused(err) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if c := ceiling(256 << 20); peak > c {
		t.Fatalf("refusing it held %d MiB at its peak, want at most %d MiB", peak>>20, c>>20)
	}
	t.Logf("attribute flood: refused (%v) at a peak of %d MiB", err, peak>>20)
}

func TestDOCX_AttributeFloodRefused(t *testing.T) {
	doc := docxWith(t, `<w:document `+nsW+`><w:body>`+attrFlood(2_000_000)+`</w:body></w:document>`)
	// The ceiling is the archive layer reading the 20 MiB part out of the zip
	// (about 64 MiB; ceiling doubles it under -race); the count adds nothing.
	wantRefusedUnder(t, "DOCX attribute flood", 96<<20, func() error {
		_, err := extractBytes(DOCX{}, "flood.docx", doc)
		return err
	})
}

func TestHTML_StrayEndTagsThatCreateElementsCounted(t *testing.T) {
	// In <body>, a stray </p> makes the parser create an empty <p> and a </br>
	// a <br>: end tags that build nodes count as nodes.
	for _, tag := range []string{"</p>", "</br>", "</P>"} {
		page := []byte("<body>" + strings.Repeat(tag, (8<<20-16)/len(tag)))
		wantRefusedUnder(t, tag+" flood", 32<<20, func() error {
			_, err := extractBytes(HTML{}, "stray.html", page)
			return err
		})
	}
}

func TestHTML_PeakAtTheNodeCapIsBounded(t *testing.T) {
	// The documented per-file HTML peak (SECURITY.md, limit.go: about 280
	// MiB): a page just under the node cap, built and walked.
	page := []byte(strings.Repeat("<i>x</i>", maxXMLNodes/2-1000))
	var err error
	peak := peakHeap(func() { _, err = extractBytes(HTML{}, "cap.html", page) })
	if err != nil {
		t.Fatalf("a page under the caps: %v", err)
	}
	if c := ceiling(320 << 20); peak > c {
		t.Fatalf("a page at the node cap held %d MiB at its peak, want at most %d MiB", peak>>20, c>>20)
	}
	t.Logf("peak %d MiB", peak>>20)
}

// An RTF paragraph of tens of megabytes, plain, in runs of alternating
// bold or in hard-broken lines, is written in pieces as it grows: the
// reader holds at most a piece, never the paragraph, whatever the output
// limit. No write is larger than a piece; the heap peak, which counts
// garbage not yet collected and so varies run to run, stays well under
// the paragraph's own size (holding it would cost twice that).
func TestRTF_LongParagraphIsHeldInPiecesOnly(t *testing.T) {
	const size = 48 << 20
	for name, unit := range map[string]string{"plain": "word ", "runs": `\b a\b0 b`, "lines": `a\line `} {
		doc := &repeatReaderAt{head: `{\rtf1 `, unit: unit, size: size}
		s := &rtfDiscardSink{}
		var err error
		peak := peakHeap(func() {
			_, err = RTF{}.Extract(context.Background(), doc, size, s, Options{Name: "p.rtf"})
		})
		if err != nil || s.n < size/4 {
			t.Fatalf("%s: err %v, wrote %d bytes", name, err, s.n)
		}
		if s.most > maxRTFPara+8<<10 { // a piece ends after the text that reached the cap
			t.Errorf("%s: one write of %d bytes, want pieces of at most %d", name, s.most, maxRTFPara)
		}
		if c := ceiling(48 << 20); peak > c {
			t.Errorf("%s: a 48 MiB paragraph peaked at %d MiB, want at most %d MiB", name, peak>>20, c>>20)
		}
	}
}

// A MOBI book's text is held a block at a time: 60 MiB of text, read to
// the end, peaks far under its own size.
func TestMOBI_TextIsHeldABlockAtATime(t *testing.T) {
	const records = 15 << 8 // 3,840 records of 16 KiB: 60 MiB
	unit := []byte(strings.Repeat("<p>"+strings.Repeat("word ", 800)+"</p>", 4))
	unit = append(unit, bytes.Repeat([]byte(" "), 16<<10-len(unit))...)
	book := newStoredMOBI(unit, records)
	s := &rtfDiscardSink{}
	var err error
	peak := peakHeap(func() {
		_, err = MOBI{}.Extract(context.Background(), book, book.size, s, Options{Name: "big.mobi"})
	})
	if err != nil || s.n < 50<<20 {
		t.Fatalf("err %v, wrote %d bytes", err, s.n)
	}
	if c := ceiling(32 << 20); peak > c {
		t.Errorf("60 MiB of text peaked at %d MiB, want at most %d MiB", peak>>20, c>>20)
	}
}

// A piece table may point every piece at the same bytes: 2,000 pieces of
// 64 KiB each would decode 128 MiB out of a file of 64 KiB of text. The
// text decoded in one pass is capped (maxDOCText), and the reader holds a
// paragraph piece at a time, not the text.
func TestDOC_OverlappingPiecesAreBounded(t *testing.T) {
	text := strings.Repeat("слово ", 32<<10/6)
	pieces := make([]docTestPiece, 2000)
	for i := range pieces {
		pieces[i] = docTestPiece{text: text}
	}
	data := docTestSpec{pieces: pieces, samePlace: true}.build(t)
	s := &rtfDiscardSink{}
	var err error
	peak := peakHeap(func() {
		_, err = DOC{}.Extract(context.Background(), bytes.NewReader(data), int64(len(data)), s, Options{Name: "o.doc"})
	})
	if !IsRefused(err) || !strings.Contains(err.Error(), "text is over") {
		t.Fatalf("err = %v, want the decoded text refused at its cap", err)
	}
	if s.most > maxDOCPara+8<<10 {
		t.Errorf("one write of %d bytes, want paragraph pieces of at most %d", s.most, maxDOCPara)
	}
	if c := ceiling(32 << 20); peak > c {
		t.Errorf("peaked at %d MiB, want at most %d MiB", peak>>20, c>>20)
	}
}

// A book cut at the output limit decompresses no text record past the
// block that filled it (RFC GV §4.4, early stop): of 200 records, a sink
// that takes a few pages reads the records of one block (64 KiB of text),
// not the book.
func TestMOBI_MaxCharsStopsDecompression(t *testing.T) {
	var text strings.Builder
	text.WriteString("<html><body>")
	for i := 0; i < 200; i++ {
		page := "<mbp:pagebreak/><p>Page " + strings.Repeat("text ", 50) + "</p>"
		text.WriteString(page)
		text.WriteString(strings.Repeat(" ", 4096-len(page)%4096))
	}
	book := mobiSpec{text: []byte(text.String()), extraFlags: 3}.build()
	db, err := openPalmDB(context.Background(), bytes.NewReader(book), int64(len(book)))
	if err != nil {
		t.Fatal(err)
	}
	if db.records() < 200 {
		t.Fatalf("%d records", db.records())
	}
	cr := &offsetReaderAt{r: bytes.NewReader(book)}
	s := &memSink{limit: 2000}
	_, err = MOBI{}.Extract(context.Background(), cr, int64(len(book)), s, Options{Name: "b.mobi"})
	if !errors.Is(err, ErrSinkFull) {
		t.Fatalf("err = %v, want ErrSinkFull", err)
	}
	read := 0
	for _, off := range cr.offs {
		for i := 1; i <= 200; i++ {
			if off == db.offs[i] {
				read++
			}
		}
	}
	if want := mobiMinBlock/4096 + 2; read == 0 || read > want {
		t.Errorf("%d of 200 text records were read for a 2000-byte cut, want at most %d", read, want)
	}
}

// TestExtract_MaxRowsIsClamped: a caller's max_rows is honoured up to the
// ceiling and no further, and a wide sheet stops at the cell ceiling first.
func TestExtract_MaxRowsIsClamped(t *testing.T) {
	t.Run("csv", func(t *testing.T) {
		var b strings.Builder
		for i := range maxRowsCeiling + 50 {
			fmt.Fprintf(&b, "%d,x\n", i)
		}
		s, rep := run(t, CSV{}, []byte(b.String()), Options{Name: "t.csv", MaxRows: 1_000_000})
		// Every table line starts a line: the header, the separator, and the
		// rows after the header.
		if got := strings.Count(s.md.String(), "\n|"); got != maxRowsCeiling+1 {
			t.Errorf("wrote %d table lines, want %d", got, maxRowsCeiling+1)
		}
		if !hasNote(rep, fmt.Sprintf("%d of %d rows shown", maxRowsCeiling, maxRowsCeiling+50)) {
			t.Errorf("notes = %v", rep.Notes)
		}
	})
	t.Run("xlsx cell ceiling", func(t *testing.T) {
		// 200 columns: the cell ceiling allows maxTableCells/200 rows, fewer
		// than the 2,000 asked for.
		rows := maxTableCells/maxSheetColumns + 10
		var sb strings.Builder
		sb.WriteString(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`)
		for range rows {
			sb.WriteString("<row>")
			for range maxSheetColumns {
				sb.WriteString(`<c><v>1</v></c>`)
			}
			sb.WriteString("</row>")
		}
		sb.WriteString(`</sheetData></worksheet>`)
		data := storedSheetXLSX(t, sb.String(), `<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"/>`)
		s, rep := run(t, XLSX{}, data, Options{Name: "w.xlsx", MaxRows: rows})
		want := maxTableCells / maxSheetColumns
		if got := strings.Count(s.md.String(), "\n| 1 |"); got != want { // the header row included
			t.Errorf("wrote %d rows, want %d", got, want)
		}
		if !hasNote(rep, fmt.Sprintf("%d of %d rows shown", want, rows)) {
			t.Errorf("notes = %v", rep.Notes)
		}
	})
}

// Three million empty shared strings, 15 MB of part, held a 16-byte string
// header each: the table must cost little more per entry than its text.
func TestExtractXLSX_ManySharedStringsAreHeldCompactly(t *testing.T) {
	const n = 3_000_000
	data := []byte(`<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">` + strings.Repeat(`<si/>`, n) + `</sst>`)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	sst, err := sharedStrings(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	live := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	runtime.KeepAlive(sst)
	runtime.KeepAlive(data)
	t.Logf("%d entries hold %d MiB", n, live>>20)
	if live > 6*n {
		t.Errorf("%d empty shared strings hold %d MiB; want at most 6 bytes each", n, live>>20)
	}
}
