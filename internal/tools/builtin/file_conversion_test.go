package builtin

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/conversion/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/conversion/worker"
	"github.com/denn-gubsky/loomcycle/internal/convert"
	"github.com/denn-gubsky/loomcycle/internal/files/extract"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
	"golang.org/x/text/encoding/charmap"
)

// refusingPool is a worker pool that refuses every extraction with err.
type refusingPool struct {
	convert.InProcess
	err error
}

func (p *refusingPool) Extract(context.Context, string, io.ReaderAt, int64, extract.Sink, extract.Options) (extract.Report, error) {
	return extract.Report{}, p.err
}

// The pool's two refusals reach the model as what they are: a file that
// crashed the converter is not to be retried as it is, and a missing worker is
// a fault of the server that may pass.
func TestFileExtract_PoolRefusalsAreWorded(t *testing.T) {
	r, ctx, _ := fileRun(t, inbox.Service{}, false)
	kept := inbox.Capture(r.Ctx, inbox.Item{Name: "notes.txt", Origin: "http"}, []byte("text"))
	for _, c := range []struct {
		err  error
		want string
	}{
		{convert.ErrQuarantined, "crashed the file converter"},
		{convert.ErrNoWorkers, "no file conversion worker is running"},
		// A tenant refused for crashing workers is told why and that it ends.
		{fmt.Errorf("%w (until 2026-12-01T12:10:00Z)", convert.ErrTenantQuarantined), "extract: this tenant's conversions killed a conversion worker"},
	} {
		f := &File{Convert: &refusingPool{err: c.err}}
		res, err := execFile(f, ctx, map[string]any{"op": "extract", "path": kept.Record.Ref})
		if err != nil || !res.IsError || !strings.Contains(res.Text, c.want) {
			t.Errorf("%v: %+v %v, want an error saying %q", c.err, res, err, c.want)
		}
	}
}

// With a pool, every conversion the File tool makes goes to it: the
// extraction, the OCR page cuts and renders, and a recording's conversion for
// speech-to-text. None is left in this process (RFC GO P2).
func TestFile_EveryConversionGoesToThePool(t *testing.T) {
	pool := &refusingPool{}
	f := &File{Convert: pool, STT: &FileSTT{}}
	if got := f.converter(); got != convert.Client(pool) {
		t.Errorf("converter() = %T, want the pool", got)
	}
	if got := f.sttDeps().Convert; got != convert.Client(pool) {
		t.Errorf("sttDeps().Convert = %T, want the pool", got)
	}
}

// tinyEPUB is a one-chapter EPUB 3 book with Dublin Core metadata.
func tinyEPUB(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	add := func(name, body string, method uint16) {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: method})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	add("mimetype", "application/epub+zip", zip.Store)
	add("META-INF/container.xml", `<container xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="c.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`, zip.Deflate)
	add("c.opf", `<package xmlns="http://www.idpf.org/2007/opf" version="3.0"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>Лісова пісня</dc:title><dc:creator>Леся Українка</dc:creator><dc:language>uk</dc:language><dc:date>1911</dc:date><dc:identifier>urn:isbn:9780000000002</dc:identifier></metadata><manifest><item id="a" href="a.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="a"/></spine></package>`, zip.Deflate)
	add("a.xhtml", `<html xmlns="http://www.w3.org/1999/xhtml"><body><h1>Пролог</h1><p>Старий праліс на Волині.</p></body></html>`, zip.Deflate)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// startConversionWorker runs a dispatcher with one worker attached, and returns
// it once the worker takes jobs.
func startConversionWorker(t *testing.T) *dispatch.Dispatcher {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	d := dispatch.New(dispatch.Options{Token: "tok"})
	go func() { _ = d.Serve(l) }()
	t.Cleanup(d.Stop)
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	scratch := t.TempDir()
	go func() {
		_ = worker.Run(ctx, worker.Options{Target: l.Addr().String(), Token: "tok", ID: "w", Scratch: scratch})
	}()
	for deadline := time.Now().Add(10 * time.Second); d.Stats().Idle == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the worker did not attach")
		}
	}
	return d
}

// fb2Book is an FB2 book in windows-1251 with a note.
func fb2Book(t *testing.T) []byte {
	t.Helper()
	book, err := charmap.Windows1251.NewEncoder().Bytes([]byte(`<?xml version="1.0" encoding="windows-1251"?>
<FictionBook xmlns="http://www.gribuser.ru/xml/fictionbook/2.0" xmlns:l="http://www.w3.org/1999/xlink">
<description><title-info><author><first-name>Лев</first-name><last-name>Толстой</last-name></author><book-title>Война и мир</book-title><lang>ru</lang><date value="1869-01-01"/></title-info>
<publish-info><isbn>9780000000002</isbn></publish-info></description>
<body><section><title><p>Часть первая</p></title><p>Eh bien, mon prince<a l:href="#n1" type="note">1</a>.</p></section></body>
<body name="notes"><section id="n1"><p>Итак, князь.</p></section></body>
</FictionBook>`))
	must(t, err)
	return book
}

// rtfDocument is an RTF document in windows-1251 with a footnote and a table.
func rtfDocument(t *testing.T) []byte {
	t.Helper()
	cp1251 := func(s string) string {
		b, err := charmap.Windows1251.NewEncoder().Bytes([]byte(s))
		must(t, err)
		var out strings.Builder
		for _, c := range b {
			if c < 0x80 {
				out.WriteByte(c)
			} else {
				fmt.Fprintf(&out, `\'%02x`, c)
			}
		}
		return out.String()
	}
	return []byte(`{\rtf1\ansi\ansicpg1251\deff0{\fonttbl{\f0\fcharset204 Times;}}` +
		`{\info{\title ` + cp1251("Война и мир") + `}{\author ` + cp1251("Лев Толстой") + `}{\creatim\yr1869\mo1\dy1}}` +
		`\pard\outlinelevel0 ` + cp1251("Часть первая") + `\par` +
		`\pard Eh bien, {\b mon prince}{\footnote ` + cp1251("Итак, князь.") + `}.\par` +
		`\trowd\pard\intbl a\cell b\cell\row\pard\par}`)
}

// legacyHTML is a windows-1251 page that names no encoding.
func legacyHTML(t *testing.T) []byte {
	t.Helper()
	text, err := charmap.Windows1251.NewEncoder().String("Б.П.Никитин. Развивающие игры. Глава первая о том, как играть с детьми.")
	must(t, err)
	return []byte("<html><head><title>" + text[:24] + "</title></head><body><pre>" + text + "</pre></body></html>")
}

// extractFixture is a file of the extract package's testdata.
func extractFixture(t *testing.T, path ...string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{"..", "..", "files", "extract", "testdata"}, path...)...))
	must(t, err)
	return b
}

// op=extract through the conversion worker pool gives what it gives in this
// process: the same text, and the same metadata beside the report (RFC GV D10),
// which crosses the worker protocol whole.
func TestFileExtract_WorkerAndInProcessAgree(t *testing.T) {
	d := startConversionWorker(t)
	for _, tc := range []struct {
		rule string
		item inbox.Item
		data []byte
		kept string         // the type it is kept as
		want map[string]any // by dotted path of the answer
		text []string
	}{
		{"CSV", inbox.Item{Name: "budget.csv"}, []byte("item,amount\nroof,1200\nwindows,800\n"), "text/csv", nil, []string{"roof"}},
		{"EPUB", inbox.Item{Name: "lisova"}, tinyEPUB(t), "application/epub+zip", map[string]any{
			"format": "epub", "metadata.title": "Лісова пісня", "metadata.year": 1911.0,
		}, []string{"Леся Українка", "9780000000002", "Пролог"}},
		{"FB2 with no name, typed by its root element", inbox.Item{Fallback: "book"}, fb2Book(t), "application/x-fictionbook+xml", map[string]any{
			"format": "fb2", "metadata.title": "Война и мир", "metadata.year": 1869.0,
		}, []string{"Лев Толстой", "9780000000002", "Часть первая", "Итак, князь."}},
		{"RTF named .doc, typed by its header", inbox.Item{Name: "war.doc", MediaType: "application/msword"}, rtfDocument(t), "application/rtf", map[string]any{
			"format": "rtf", "tables": 1.0, "metadata.title": "Война и мир", "metadata.year": 1869.0, "metadata.source_format": "rtf",
		}, []string{"Лев Толстой", "## Часть первая", "**mon prince**[1]", "Итак, князь."}},
		// A hybrid book: its KF8 part is read (RFC GV §4.4).
		{"MOBI with no name, typed by its header", inbox.Item{Fallback: "book", MediaType: "application/octet-stream"}, extractFixture(t, "mobi", "book-hybrid.mobi"), "application/x-mobipocket-ebook", map[string]any{
			"format": "azw3", "images": 1.0, "metadata.title": "The Lantern Ledger", "metadata.year": 2021.0, "metadata.source_format": "azw3",
		}, []string{"Ben Rowe", "Chapter 2: Part Two"}},
		// Word 97–2003: headings, table, notes and properties (RFC GX §4.2).
		{"DOC", inbox.Item{Name: "report.doc", MediaType: "application/octet-stream"}, extractFixture(t, "doc", "report.doc"), "application/msword", map[string]any{
			"format": "doc", "tables": 1.0, "metadata.title": "The Lantern Ledger", "metadata.year": 2021.0, "metadata.source_format": "doc",
		}, []string{"Ada Quill", "## Opening the books", "lanterns[1]", "Dusk was at six."}},
		// Compiled help: its topics in contents order (RFC GX §4.3); one page
		// is windows-1251.
		{"CHM with no name, typed by its ITSF header", inbox.Item{Fallback: "help", MediaType: "application/octet-stream"}, extractFixture(t, "chm", "book.chm"), "application/vnd.ms-htmlhelp", map[string]any{
			"format": "chm", "images": 2.0, "metadata.title": "The Lantern Help", "metadata.language": "en", "metadata.source_format": "chm",
		}, []string{"Страница на кириллице"}},
		// Such a page under a .txt name, as old Russian books often are, killed
		// its worker: the text reached the wire as invalid UTF-8, which a
		// protobuf string cannot hold, and the dispatcher quarantined a
		// readable file as a crasher (three books of a field sample).
		{"HTML of an unnamed old encoding", inbox.Item{Name: "nikitindev.txt", MediaType: "application/octet-stream"}, legacyHTML(t), "text/html", nil, []string{"Развивающие игры"}},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			extracted := func(f *File) string {
				t.Helper()
				r, ctx, _ := fileRun(t, inbox.Service{}, false)
				tc.item.Origin = "http"
				kept := inbox.Capture(r.Ctx, tc.item, tc.data)
				if kept.Record.MediaType != tc.kept {
					t.Fatalf("kept as %q, want %q", kept.Record.MediaType, tc.kept)
				}
				res, err := execFile(f, ctx, map[string]any{"op": "extract", "path": kept.Record.Ref})
				if err != nil || res.IsError {
					t.Fatalf("extract: %+v %v", res, err)
				}
				return res.Text
			}
			jobs := d.Stats().Jobs["extract/ok"]
			here, there := extracted(&File{}), extracted(&File{Convert: d.Client()})
			if here != there {
				t.Fatalf("through the worker:\n%s\nin process:\n%s", there, here)
			}
			// One extract, which did not kill its worker.
			if got := d.Stats().Jobs["extract/ok"]; got != jobs+1 {
				t.Errorf("the pool ran %d extracts more, want 1: %v", got-jobs, d.Stats().Jobs)
			}
			out := decodeResult(t, there)
			for path, want := range tc.want {
				if got := atPath(out, path); got != want {
					t.Errorf("%s = %v, want %v", path, got, want)
				}
			}
			for _, want := range tc.text {
				if !strings.Contains(there, want) {
					t.Errorf("the answer has no %q:\n%s", want, there)
				}
			}
		})
	}
}
