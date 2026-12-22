package builtin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox/inboxtest"
)

// memProvenance is an in-memory FileProvenanceStore; the store contract is
// tested against both backends in internal/store/storetest.
type memProvenance struct {
	mu   sync.Mutex
	rows map[[3]string]store.FileProvenanceRow
}

func newMemProvenance() *memProvenance {
	return &memProvenance{rows: map[[3]string]store.FileProvenanceRow{}}
}

func (m *memProvenance) FileProvenancePut(_ context.Context, row store.FileProvenanceRow) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	row.CreatedAt = time.Now().UTC()
	m.rows[[3]string{row.TenantID, row.Volume, row.Path}] = row
	return nil
}

func (m *memProvenance) FileProvenanceGet(_ context.Context, tenant, volume, p string) (store.FileProvenanceRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[[3]string{tenant, volume, p}]
	if !ok {
		return store.FileProvenanceRow{}, &store.ErrNotFound{Kind: "file_provenance", ID: p}
	}
	return r, nil
}

func (m *memProvenance) FileProvenanceDelete(_ context.Context, tenant, volume, p string, under bool) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for k := range m.rows {
		if k[0] != tenant || k[1] != volume {
			continue
		}
		if k[2] == p || (under && (p == "" || len(k[2]) > len(p) && k[2][:len(p)+1] == p+"/")) {
			delete(m.rows, k)
			n++
		}
	}
	return n, nil
}

func (m *memProvenance) get(tenant, volume, p string) (store.FileProvenanceRow, bool) {
	r, err := m.FileProvenanceGet(context.Background(), tenant, volume, p)
	return r, err == nil
}

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// provRun is fileRun with a provenance store and an agent name; the run
// identity is inboxtest's: tenant t1, user u1, root and run root-1.
func provRun(t *testing.T) (*File, *memProvenance, context.Context, string) {
	t.Helper()
	_, ctx, docs := fileRun(t, inbox.Service{}, false)
	ctx = tools.WithAgentName(ctx, "chat")
	m := newMemProvenance()
	return &File{Provenance: m}, m, ctx, docs
}

// putUpload keeps b in the inbox as a person's put does and writes its row
// the way the put route does (internal/api/http/inbox_put.go).
func putUpload(t *testing.T, ctx context.Context, m *memProvenance, name string, b []byte) inbox.Record {
	t.Helper()
	kept := inbox.Capture(ctx, inbox.Item{Name: name, Origin: "client", UploadedBy: "alice"}, b)
	if !kept.Kept {
		t.Fatalf("capture: %s", kept.Stub)
	}
	at := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	if err := m.FileProvenancePut(ctx, store.FileProvenanceRow{TenantID: "t1", Volume: store.FileProvenanceInboxVolume("root-1"),
		Path: kept.Record.Path, SHA256: kept.Record.SHA256, Source: store.FileProvenanceSourceClient,
		UploadedBy: "alice", UploadedAt: &at, MediaType: kept.Record.MediaType, RunID: "root-1"}); err != nil {
		t.Fatal(err)
	}
	return kept.Record
}

func provenanceOut(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	p, _ := out["provenance"].(map[string]any)
	return p
}

func TestFileProvenance_StatOfAnUploadReportsItsSource(t *testing.T) {
	f, m, ctx, _ := provRun(t)
	rec := putUpload(t, ctx, m, "passport.pdf", filePDF)
	out, res := fileOp(t, f, ctx, map[string]any{"op": "stat", "path": rec.Ref})
	if res.IsError {
		t.Fatal(res.Text)
	}
	p := provenanceOut(t, out)
	if p["source"] != "client" || p["uploaded_by"] != "alice" || p["sha256"] != rec.SHA256 || p["uploaded_at"] == nil {
		t.Errorf("provenance = %v", out["provenance"])
	}
}

func TestFileProvenance_KeepOfAnUploadCarriesItAndNamesTheWriter(t *testing.T) {
	f, m, ctx, docs := provRun(t)
	rec := putUpload(t, ctx, m, "passport.pdf", filePDF)
	if _, res := fileOp(t, f, ctx, map[string]any{"op": "keep", "from": rec.Ref, "to": "volume:docs:kept.pdf"}); res.IsError {
		t.Fatal(res.Text)
	}
	row, ok := m.get("t1", "docs", "kept.pdf")
	if !ok {
		t.Fatal("keep wrote no row")
	}
	if row.Source != "client" || row.UploadedBy != "alice" || row.UploadedAt == nil || row.SHA256 != shaHex(filePDF) ||
		row.WrittenBy != "u1" || row.WrittenByRun != "root-1" || row.WrittenByAgent != "chat" || row.MediaType != "application/pdf" {
		t.Errorf("row = %+v", row)
	}
	out, res := fileOp(t, f, ctx, map[string]any{"op": "stat", "path": "volume:docs:kept.pdf"})
	if res.IsError {
		t.Fatal(res.Text)
	}
	if p := provenanceOut(t, out); p["uploaded_by"] != "alice" || p["written_by"] != "u1" || p["written_by_agent"] != "chat" {
		t.Errorf("stat provenance = %v", out["provenance"])
	}
	_ = docs
}

// A row describes the bytes it was written for: once the file changes by
// another path, stat reports no provenance, and a keep of a changed upload
// carries nothing of it.
func TestFileProvenance_StatReportsNoneOnceTheBytesChange(t *testing.T) {
	f, m, ctx, docs := provRun(t)
	rec := putUpload(t, ctx, m, "passport.pdf", filePDF)
	if _, res := fileOp(t, f, ctx, map[string]any{"op": "keep", "from": rec.Ref, "to": "volume:docs:kept.pdf"}); res.IsError {
		t.Fatal(res.Text)
	}
	if err := os.WriteFile(filepath.Join(docs, "kept.pdf"), append(append([]byte{}, filePDF...), 'x'), 0o600); err != nil {
		t.Fatal(err)
	}
	out, res := fileOp(t, f, ctx, map[string]any{"op": "stat", "path": "volume:docs:kept.pdf"})
	if res.IsError {
		t.Fatal(res.Text)
	}
	if _, has := out["provenance"]; has {
		t.Errorf("stat of a changed file reports provenance %v", out["provenance"])
	}

	// The upload changed in the inbox before it was kept: not carried.
	ref, _ := tools.EphemeralVolumes(ctx).Get(inbox.Name)
	if err := os.WriteFile(filepath.Join(ref.Root, filepath.FromSlash(rec.Path)), []byte("%PDF-1.7\nother"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, res := fileOp(t, f, ctx, map[string]any{"op": "keep", "from": rec.Ref, "to": "volume:docs:changed.pdf"}); res.IsError {
		t.Fatal(res.Text)
	}
	row, ok := m.get("t1", "docs", "changed.pdf")
	if !ok || row.Source != "run" || row.UploadedBy != "" || row.UploadedAt != nil || row.WrittenBy != "u1" {
		t.Errorf("keep of a changed upload: row %+v ok %v; want source run, no uploader", row, ok)
	}
}

// No call argument reaches a provenance column: the writer is the run, and
// an upload is claimed only by a put's own row.
func TestFileProvenance_CallArgumentsCannotSetIt(t *testing.T) {
	f, m, ctx, _ := provRun(t)
	kept := inbox.Capture(ctx, inbox.Item{Name: "tool.pdf", Origin: "mcp:s/t"}, filePDF)
	// (source is import's own object field, so it is not forged here either.)
	forged := map[string]any{"uploaded_by": "mallory", "uploaded_at": "2020-01-01T00:00:00Z",
		"written_by": "mallory", "written_by_run": "run-x", "written_by_agent": "forger"}
	// (provenance is render's own on/off flag, so it is not forged here.)
	in := map[string]any{"op": "keep", "from": kept.Record.Ref, "to": "volume:docs:tool.pdf"}
	for k, v := range forged {
		in[k] = v
	}
	if _, res := fileOp(t, f, ctx, in); res.IsError {
		t.Fatal(res.Text)
	}
	row, ok := m.get("t1", "docs", "tool.pdf")
	if !ok {
		t.Fatal("keep wrote no row")
	}
	if row.Source != "run" || row.UploadedBy != "" || row.UploadedAt != nil ||
		row.WrittenBy != "u1" || row.WrittenByRun != "root-1" || row.WrittenByAgent != "chat" {
		t.Errorf("row = %+v; want the run's identity and no upload", row)
	}
}

func TestFileProvenance_CopyRecordsEachFileAndCarriesAnUpload(t *testing.T) {
	f, m, ctx, docs := provRun(t)
	if err := os.Mkdir(filepath.Join(docs, "in"), 0o700); err != nil {
		t.Fatal(err)
	}
	rec := putUpload(t, ctx, m, "a.pdf", filePDF)
	other := []byte("%PDF-1.7\nsecond")
	putUpload(t, ctx, m, "b.pdf", other)

	// A folder of the inbox into a volume: a row per file, uploads carried.
	if _, res := fileOp(t, f, ctx, map[string]any{"op": "copy", "from": "volume:inbox:documents", "to": "volume:docs:in/"}); res.IsError {
		t.Fatal(res.Text)
	}
	for name, b := range map[string][]byte{"in/documents/a.pdf": filePDF, "in/documents/b.pdf": other} {
		row, ok := m.get("t1", "docs", name)
		if !ok || row.SHA256 != shaHex(b) || row.Source != "client" || row.UploadedBy != "alice" || row.WrittenBy != "u1" {
			t.Errorf("%s: row %+v ok %v", name, row, ok)
		}
	}
	// One file, volume to volume: carried from the first copy's row.
	if _, res := fileOp(t, f, ctx, map[string]any{"op": "copy", "from": "volume:docs:in/documents/a.pdf", "to": "volume:docs:again.pdf"}); res.IsError {
		t.Fatal(res.Text)
	}
	if row, ok := m.get("t1", "docs", "again.pdf"); !ok || row.UploadedBy != "alice" || row.SHA256 != rec.SHA256 {
		t.Errorf("again.pdf: row %+v ok %v", row, ok)
	}
	// Into the inbox: no row; the inbox's rows come from a put only.
	if _, res := fileOp(t, f, ctx, map[string]any{"op": "copy", "from": "volume:docs:again.pdf", "to": "volume:inbox:back/"}); res.IsError {
		t.Fatal(res.Text)
	}
	if _, ok := m.get("t1", store.FileProvenanceInboxVolume("root-1"), "back/again.pdf"); ok {
		t.Error("a copy into the inbox wrote a row")
	}
}

// An overwrite replaces the row: the new writer, not the earlier upload.
func TestFileProvenance_OverwriteReplacesTheRow(t *testing.T) {
	f, m, ctx, _ := provRun(t)
	rec := putUpload(t, ctx, m, "a.pdf", filePDF)
	if _, res := fileOp(t, f, ctx, map[string]any{"op": "keep", "from": rec.Ref, "to": "volume:docs:a.pdf"}); res.IsError {
		t.Fatal(res.Text)
	}
	tool := inbox.Capture(ctx, inbox.Item{Name: "c.pdf", Origin: "mcp:s/t"}, []byte("%PDF-1.7\ntool"))
	if _, res := fileOp(t, f, ctx, map[string]any{"op": "keep", "from": tool.Record.Ref, "to": "volume:docs:a.pdf", "overwrite": true}); res.IsError {
		t.Fatal(res.Text)
	}
	if row, _ := m.get("t1", "docs", "a.pdf"); row.Source != "run" || row.UploadedBy != "" || row.SHA256 != tool.Record.SHA256 {
		t.Errorf("after overwrite: %+v", row)
	}
}

func TestFileProvenance_RmAndClearDropTheInboxRows(t *testing.T) {
	f, m, ctx, _ := provRun(t)
	a := putUpload(t, ctx, m, "a.pdf", filePDF)
	b := putUpload(t, ctx, m, "b.pdf", []byte("%PDF-1.7\nb"))
	vol := store.FileProvenanceInboxVolume("root-1")
	if _, res := fileOp(t, f, ctx, map[string]any{"op": "rm", "path": a.Ref}); res.IsError {
		t.Fatal(res.Text)
	}
	if _, ok := m.get("t1", vol, a.Path); ok {
		t.Error("rm left the row")
	}
	if _, ok := m.get("t1", vol, b.Path); !ok {
		t.Fatal("rm took another file's row")
	}
	if _, res := fileOp(t, f, ctx, map[string]any{"op": "clear"}); res.IsError {
		t.Fatal(res.Text)
	}
	if _, ok := m.get("t1", vol, b.Path); ok {
		t.Error("clear left the row")
	}
}

// Two run trees of one tenant may each have an ephemeral volume of the same
// name; keyed by name, one run would read the other's writer. Ephemeral
// volumes have no rows: a keep into one writes none, and a row under the
// name (as another run of the tenant would have left it) is never read.
func TestFileProvenance_SameNamedEphemeralVolumesNeverShareARow(t *testing.T) {
	m := newMemProvenance()
	f := &File{Provenance: m}
	scratchRun := func(root string) (context.Context, string) {
		r := inboxtest.New(t, root, inbox.Service{})
		dir := t.TempDir()
		r.Set.Add("scratch", tools.EphemeralVolumeRef{Root: dir})
		ctx := tools.UpdateRunPolicy(r.Ctx, func(p *tools.RunPolicy) {
			p.Tools = []string{"File", "Read", "Write"}
			p.EphemeralWritable = true
		})
		return tools.WithAgentName(ctx, "chat"), dir
	}
	ctxA, _ := scratchRun("root-a")
	ctxB, dirB := scratchRun("root-b")

	kept := inbox.Capture(ctxA, inbox.Item{Name: "x.pdf", Origin: "mcp:s/t"}, filePDF)
	if _, res := fileOp(t, f, ctxA, map[string]any{"op": "keep", "from": kept.Record.Ref, "to": "volume:scratch:x.pdf"}); res.IsError {
		t.Fatal(res.Text)
	}
	if len(m.rows) != 0 {
		t.Fatalf("a keep into an ephemeral volume wrote rows %v", m.rows)
	}

	// Run B holds the same bytes at the same path; a row under the name,
	// naming run A, must not be read as B's.
	if err := os.WriteFile(filepath.Join(dirB, "x.pdf"), filePDF, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.FileProvenancePut(context.Background(), store.FileProvenanceRow{TenantID: "t1", Volume: "scratch", Path: "x.pdf",
		SHA256: shaHex(filePDF), Source: store.FileProvenanceSourceRun, WrittenBy: "u1", WrittenByRun: "root-a"}); err != nil {
		t.Fatal(err)
	}
	out, res := fileOp(t, f, ctxB, map[string]any{"op": "stat", "path": "volume:scratch:x.pdf"})
	if res.IsError {
		t.Fatal(res.Text)
	}
	if _, has := out["provenance"]; has {
		t.Errorf("run B's stat read run A's row: %v", out["provenance"])
	}
}

func TestFileProvenance_RenderToAVolumeNamesTheWriter(t *testing.T) {
	f, ctx, d, _ := fileDocRun(t)
	m := newMemProvenance()
	f.Provenance = m
	ctx = tools.WithAgentName(ctx, "chat")
	docID, _ := renderFixtureDoc(t, d, ctx)
	out, res := fileOp(t, f, ctx, map[string]any{"op": "render", "document": docID, "format": "html", "to": "volume:docs:minutes.html"})
	if res.IsError {
		t.Fatal(res.Text)
	}
	row, ok := m.get("t1", "docs", "minutes.html")
	if !ok || row.SHA256 != asStr(out["sha256"]) || row.Source != "run" || row.WrittenBy != "u1" ||
		row.WrittenByAgent != "chat" || row.MediaType != "text/html" {
		t.Errorf("row %+v ok %v", row, ok)
	}
	// Without to, the render lands in the inbox: no row.
	if _, res := fileOp(t, f, ctx, map[string]any{"op": "render", "document": docID, "format": "md"}); res.IsError {
		t.Fatal(res.Text)
	}
	for k := range m.rows {
		if k[1] != "docs" {
			t.Errorf("a render into the inbox wrote a row %v", k)
		}
	}
}

// TestFileProvenance_KeepOfAGeneratedFileCarriesItsRecord — a kept copy of a
// generated file says what made it, names the run that kept it as its writer,
// and stat shows the record; once the bytes change nothing of it is reported.
func TestFileProvenance_KeepOfAGeneratedFileCarriesItsRecord(t *testing.T) {
	f, m, ctx, _ := provRun(t)
	kept := inbox.Capture(ctx, inbox.Item{Name: "art.pdf", Origin: "Media"}, filePDF)
	if !kept.Kept {
		t.Fatalf("capture: %s", kept.Stub)
	}
	rec := &store.GeneratedRecord{Profile: "photo", Model: "z-image", Prompt: "a lighthouse", By: "alice", RunID: "child-1"}
	if err := m.FileProvenancePut(ctx, store.FileProvenanceRow{TenantID: "t1", Volume: store.FileProvenanceInboxVolume("root-1"),
		Path: kept.Record.Path, SHA256: kept.Record.SHA256, Source: store.FileProvenanceSourceGenerated, RunID: "child-1", Generated: rec}); err != nil {
		t.Fatal(err)
	}
	if _, res := fileOp(t, f, ctx, map[string]any{"op": "keep", "from": kept.Record.Ref, "to": "volume:docs:art.pdf"}); res.IsError {
		t.Fatal(res.Text)
	}
	row, ok := m.get("t1", "docs", "art.pdf")
	if !ok || row.Source != store.FileProvenanceSourceGenerated || !reflect.DeepEqual(row.Generated, rec) || row.WrittenBy != "u1" || row.RunID != "child-1" {
		t.Errorf("kept row = %+v (%v), want the record carried and u1 its writer", row, ok)
	}
	out, _ := fileOp(t, f, ctx, map[string]any{"op": "stat", "path": "volume:docs:art.pdf"})
	g, _ := provenanceOut(t, out)["generated"].(map[string]any)
	if g["prompt"] != "a lighthouse" || g["profile"] != "photo" {
		t.Errorf("stat generated = %v", g)
	}
}
