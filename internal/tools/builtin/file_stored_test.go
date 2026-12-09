package builtin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox/inboxtest"
)

// storedLog collects the file_stored events a run's emitter receives.
type storedLog struct {
	mu  sync.Mutex
	evs []providers.Event
}

func (l *storedLog) stored() []providers.FileCapturedInfo {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []providers.FileCapturedInfo
	for _, ev := range l.evs {
		if ev.Type == providers.EventFileStored && ev.File != nil {
			out = append(out, *ev.File)
		}
	}
	return out
}

// withStoredLog replaces ctx's emitter with one that records every event.
func withStoredLog(ctx context.Context) (context.Context, *storedLog) {
	l := &storedLog{}
	return tools.WithEventEmitter(ctx, func(ev providers.Event) {
		l.mu.Lock()
		l.evs = append(l.evs, ev)
		l.mu.Unlock()
	}), l
}

// The event does not depend on the provenance store: a File with none still
// tells the run where the copy went.
func TestFileStored_KeepIntoAVolumeEmitsOneEventNamingTheCopy(t *testing.T) {
	_, ctx, docs := fileRun(t, inbox.Service{}, false)
	if err := os.Mkdir(filepath.Join(docs, "board"), 0o700); err != nil {
		t.Fatal(err)
	}
	kept := inbox.Capture(ctx, inbox.Item{Name: "minutes.pdf", Origin: "render"}, filePDF)
	ctx, log := withStoredLog(ctx)
	if _, res := fileOp(t, &File{}, ctx, map[string]any{"op": "keep", "from": kept.Record.Ref, "to": "volume:docs:board/minutes.pdf"}); res.IsError {
		t.Fatal(res.Text)
	}
	got := log.stored()
	if len(got) != 1 {
		t.Fatalf("file_stored events = %d, want 1: %+v", len(got), got)
	}
	want := providers.FileCapturedInfo{Ref: "volume:docs:board/minutes.pdf", MediaType: "application/pdf",
		Size: int64(len(filePDF)), SHA256: shaHex(filePDF), RunID: "root-1", Volume: "docs", Path: "board/minutes.pdf",
		From: kept.Record.Ref, Op: "keep", DownloadPath: "/v1/volumes/docs/files/board/minutes.pdf"}
	if got[0] != want {
		t.Errorf("file_stored = %+v\nwant          %+v", got[0], want)
	}
}

func TestFileStored_CopyOfAFolderEmitsOneEventPerFile(t *testing.T) {
	_, ctx, docs := fileRun(t, inbox.Service{}, false)
	if err := os.Mkdir(filepath.Join(docs, "in"), 0o700); err != nil {
		t.Fatal(err)
	}
	other := []byte("%PDF-1.7\nsecond")
	inbox.Capture(ctx, inbox.Item{Name: "a.pdf", Origin: "mcp:s/t"}, filePDF)
	inbox.Capture(ctx, inbox.Item{Name: "b.pdf", Origin: "mcp:s/t"}, other)
	ctx, log := withStoredLog(ctx)
	if _, res := fileOp(t, &File{}, ctx, map[string]any{"op": "copy", "from": "volume:inbox:documents", "to": "volume:docs:in/"}); res.IsError {
		t.Fatal(res.Text)
	}
	got := map[string]providers.FileCapturedInfo{}
	for _, s := range log.stored() {
		got[s.Path] = s
	}
	if len(got) != 2 || len(log.stored()) != 2 {
		t.Fatalf("file_stored = %+v, want one per file", log.stored())
	}
	for p, b := range map[string][]byte{"in/documents/a.pdf": filePDF, "in/documents/b.pdf": other} {
		s := got[p]
		if s.Op != "copy" || s.Volume != "docs" || s.Ref != "volume:docs:"+p || s.SHA256 != shaHex(b) || s.Size != int64(len(b)) ||
			s.From != "volume:inbox:documents/"+filepath.Base(p) || s.DownloadPath != "/v1/volumes/docs/files/"+p {
			t.Errorf("%s: %+v", p, s)
		}
	}
	// A single file, volume to volume: from is the file itself.
	ctx2, log2 := withStoredLog(ctx)
	if _, res := fileOp(t, &File{}, ctx2, map[string]any{"op": "copy", "from": "volume:docs:in/documents/a.pdf", "to": "volume:docs:again.pdf"}); res.IsError {
		t.Fatal(res.Text)
	}
	if s := log2.stored(); len(s) != 1 || s[0].From != "volume:docs:in/documents/a.pdf" || s[0].Path != "again.pdf" {
		t.Errorf("single copy: %+v", s)
	}
}

// The inbox is file_captured's, and an ephemeral volume goes with its run
// tree: neither is a lasting copy.
func TestFileStored_NoneForTheInboxOrAnEphemeralVolume(t *testing.T) {
	_, ctx, docs := fileRun(t, inbox.Service{}, false)
	if err := os.WriteFile(filepath.Join(docs, "a.pdf"), filePDF, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, log := withStoredLog(ctx)
	if _, res := fileOp(t, &File{}, ctx, map[string]any{"op": "copy", "from": "volume:docs:a.pdf", "to": "volume:inbox:back/"}); res.IsError {
		t.Fatal(res.Text)
	}
	if s := log.stored(); len(s) != 0 {
		t.Errorf("a copy into the inbox emitted file_stored: %+v", s)
	}

	r := inboxtest.New(t, "root-e", inbox.Service{})
	r.Set.Add("scratch", tools.EphemeralVolumeRef{Root: t.TempDir()})
	ectx := tools.UpdateRunPolicy(r.Ctx, func(p *tools.RunPolicy) {
		p.Tools = []string{"File", "Read", "Write"}
		p.EphemeralWritable = true
	})
	kept := inbox.Capture(ectx, inbox.Item{Name: "x.pdf", Origin: "mcp:s/t"}, filePDF)
	ectx, elog := withStoredLog(ectx)
	if _, res := fileOp(t, &File{}, ectx, map[string]any{"op": "keep", "from": kept.Record.Ref, "to": "volume:scratch:x.pdf"}); res.IsError {
		t.Fatal(res.Text)
	}
	if s := elog.stored(); len(s) != 0 {
		t.Errorf("a keep into an ephemeral volume emitted file_stored: %+v", s)
	}
}

func TestFileStored_NoneWhenTheWriteFails(t *testing.T) {
	_, ctx, docs := fileRun(t, inbox.Service{}, false)
	if err := os.WriteFile(filepath.Join(docs, "taken.pdf"), []byte("earlier"), 0o600); err != nil {
		t.Fatal(err)
	}
	kept := inbox.Capture(ctx, inbox.Item{Name: "a.pdf", Origin: "mcp:s/t"}, filePDF)
	ctx, log := withStoredLog(ctx)
	for _, in := range []map[string]any{
		{"op": "keep", "from": kept.Record.Ref, "to": "volume:docs:taken.pdf"},     // exists, no overwrite
		{"op": "keep", "from": kept.Record.Ref, "to": "volume:ref:a.pdf"},          // read-only volume
		{"op": "copy", "from": kept.Record.Ref, "to": "volume:docs:taken.pdf"},     // exists, no overwrite
		{"op": "keep", "from": kept.Record.Ref, "to": "volume:docs:nowhere/a.pdf"}, // no such folder
	} {
		if _, res := fileOp(t, &File{}, ctx, in); !res.IsError {
			t.Errorf("%v: want a refusal, got %s", in, res.Text)
		}
	}
	if s := log.stored(); len(s) != 0 {
		t.Errorf("a failed write emitted file_stored: %+v", s)
	}
}

func TestFileStored_RenderToAVolumeEmitsTheRenderedFile(t *testing.T) {
	f, ctx, d, _ := fileDocRun(t)
	docID, _ := renderFixtureDoc(t, d, ctx)
	ctx, log := withStoredLog(ctx)
	out, res := fileOp(t, f, ctx, map[string]any{"op": "render", "document": docID, "format": "html", "to": "volume:docs:minutes.html"})
	if res.IsError {
		t.Fatal(res.Text)
	}
	got := log.stored()
	if len(got) != 1 {
		t.Fatalf("file_stored events = %+v, want 1", got)
	}
	s := got[0]
	if s.Op != "render" || s.Ref != "volume:docs:minutes.html" || s.SHA256 != asStr(out["sha256"]) || s.MediaType != "text/html" ||
		s.Size <= 0 || s.From != "" || s.DownloadPath != "/v1/volumes/docs/files/minutes.html" {
		t.Errorf("file_stored = %+v (render out %v)", s, out)
	}
	// Without to, the render lands in the inbox: file_captured, not file_stored.
	ctx2, log2 := withStoredLog(ctx)
	if _, res := fileOp(t, f, ctx2, map[string]any{"op": "render", "document": docID, "format": "md"}); res.IsError {
		t.Fatal(res.Text)
	}
	if s := log2.stored(); len(s) != 0 {
		t.Errorf("a render into the inbox emitted file_stored: %+v", s)
	}
}

// RFC HS ruling 2026-12-09: a static volume the route does not serve (no
// downloads: true) still gets the event, without a download_path that would
// answer 404; a volume the route serves keeps it.
func TestFileStored_AVolumeClosedToDownloadsGetsNoDownloadPath(t *testing.T) {
	_, ctx, _ := fileRun(t, inbox.Service{}, false)
	kept := inbox.Capture(ctx, inbox.Item{Name: "minutes.pdf", Origin: "render"}, filePDF)
	f := &File{DownloadsClosed: func(v string) bool { return v == "docs" }}
	ctx, log := withStoredLog(ctx)
	if _, res := fileOp(t, f, ctx, map[string]any{"op": "keep", "from": kept.Record.Ref, "to": "volume:docs:minutes.pdf"}); res.IsError {
		t.Fatal(res.Text)
	}
	got := log.stored()
	if len(got) != 1 {
		t.Fatalf("file_stored events = %d, want 1: %+v", len(got), got)
	}
	want := providers.FileCapturedInfo{Ref: "volume:docs:minutes.pdf", MediaType: "application/pdf",
		Size: int64(len(filePDF)), SHA256: shaHex(filePDF), RunID: "root-1", Volume: "docs", Path: "minutes.pdf",
		From: kept.Record.Ref, Op: "keep"}
	if got[0] != want {
		t.Errorf("file_stored = %+v\nwant          %+v", got[0], want)
	}

	open := &File{DownloadsClosed: func(string) bool { return false }}
	ctx2, log2 := withStoredLog(ctx)
	if _, res := fileOp(t, open, ctx2, map[string]any{"op": "keep", "from": kept.Record.Ref, "to": "volume:docs:again.pdf"}); res.IsError {
		t.Fatal(res.Text)
	}
	if s := log2.stored(); len(s) != 1 || s[0].DownloadPath != "/v1/volumes/docs/files/again.pdf" {
		t.Errorf("a served volume's event: %+v, want the download_path", s)
	}
}

// copyNFiles copies a folder of n one-byte-per-index files within the docs
// volume and returns the file_stored events the copy emitted and the
// provenance rows it wrote.
func copyNFiles(t *testing.T, n int) ([]providers.FileCapturedInfo, *memProvenance) {
	t.Helper()
	f, m, ctx, docs := provRun(t)
	src := filepath.Join(docs, "src")
	if err := os.Mkdir(filepath.Join(docs, "dst"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(src, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if err := os.WriteFile(filepath.Join(src, fmt.Sprintf("f%03d.txt", i)), make([]byte, i+1), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, log := withStoredLog(ctx)
	out, res := fileOp(t, f, ctx, map[string]any{"op": "copy", "from": "volume:docs:src", "to": "volume:docs:dst/"})
	if res.IsError {
		t.Fatal(res.Text)
	}
	if got := out["files"]; got != float64(n) {
		t.Fatalf("copy placed %v files, want %d", got, n)
	}
	return log.stored(), m
}

// RFC HS ruling 2026-12-09: a folder copy reports its first 100 files one by
// one and the rest in ONE summary event naming the folders and the count.
func TestFileStored_FolderCopyPastTheCapEmitsOneSummaryOfTheRest(t *testing.T) {
	const n = fileStoredPerCopy + 3
	got, m := copyNFiles(t, n)
	if len(got) != fileStoredPerCopy+1 {
		t.Fatalf("file_stored events = %d, want %d per file + 1 summary", len(got), fileStoredPerCopy)
	}
	for _, s := range got[:fileStoredPerCopy] {
		if s.MoreFiles != 0 || s.SHA256 == "" || s.DownloadPath == "" || !strings.HasPrefix(s.Path, "dst/src/f") {
			t.Fatalf("a per-file event: %+v", s)
		}
	}
	// The files are placed in listing order, so the unreported ones are the
	// last three: sizes n-2, n-1 and n.
	want := providers.FileCapturedInfo{Ref: "volume:docs:dst/src/", Size: int64((n - 2) + (n - 1) + n), RunID: "root-1",
		Volume: "docs", Path: "dst/src", From: "volume:docs:src/", Op: "copy", MoreFiles: 3}
	if sum := got[fileStoredPerCopy]; sum != want {
		t.Errorf("summary = %+v\nwant      %+v", sum, want)
	}
	// The cap is on the events: an unreported file still has its row.
	last := fmt.Sprintf("dst/src/f%03d.txt", n-1)
	if row, ok := m.get("t1", "docs", last); !ok || row.SHA256 != shaHex(make([]byte, n)) {
		t.Errorf("%s: provenance row %+v (found %v), want one for its bytes", last, row, ok)
	}
}

func TestFileStored_FolderCopyAtTheCapEmitsNoSummary(t *testing.T) {
	got, _ := copyNFiles(t, fileStoredPerCopy)
	if len(got) != fileStoredPerCopy {
		t.Fatalf("file_stored events = %d, want %d", len(got), fileStoredPerCopy)
	}
	for _, s := range got {
		if s.MoreFiles != 0 {
			t.Errorf("a copy of exactly the cap emitted a summary: %+v", s)
		}
	}
}

func TestVolumeDownloadPath_EscapesEachSegmentAndKeepsTheSlashes(t *testing.T) {
	got := volumeDownloadPath("docs", "board 2026/a#b?c.pdf")
	if want := "/v1/volumes/docs/files/board%202026/a%23b%3Fc.pdf"; got != want {
		t.Errorf("volumeDownloadPath = %q, want %q", got, want)
	}
}
